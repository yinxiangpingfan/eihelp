#!/usr/bin/env bash
# 一键启动 EiHelp 主业务服务：
#   Docker: MySQL + Milvus（Langfuse 由用户自行按需 docker 启动）
#   Go:     mcp-logistics(:8101) + mcp-aftersales(:8102) + eihelp(:8080)
#           主服务自带：/（聊天页）、/review（飞轮审核）、/observability（成本与评估看板）
# 按 Ctrl+C 优雅停止全部 Go 服务进程（Docker 容器保持运行）。
#
# 可选环境变量：
#   SKIP_DOCKER=1  跳过 MySQL / Milvus Docker 检查
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

LOG_DIR="$ROOT/log"
mkdir -p "$LOG_DIR" "$ROOT/bin"

# 安全读取 .env 中的 PORT（默认 8080）
APP_PORT="8080"
if [[ -f "$ROOT/.env" ]]; then
  env_port="$(grep -E '^[[:space:]]*PORT=' "$ROOT/.env" | tail -n 1 | sed -E 's/^[[:space:]]*PORT=//; s/[[:space:]]*$//; s/^["'\'']//; s/["'\'']$//' || true)"
  if [[ -n "$env_port" ]]; then
    APP_PORT="$env_port"
  fi
fi

PIDS=()
NAMES=()

cleanup() {
  local exit_code=$?
  trap - INT TERM EXIT
  if [[ ${#PIDS[@]} -gt 0 ]]; then
    echo ""
    echo "[up] 正在停止所有 Go 服务..."
    for pid in "${PIDS[@]}"; do
      if kill -0 "$pid" 2>/dev/null; then
        kill -TERM "$pid" 2>/dev/null || true
      fi
    done
    local deadline=$((SECONDS + 8))
    while [[ $SECONDS -lt $deadline ]]; do
      local alive=0
      for pid in "${PIDS[@]}"; do
        if kill -0 "$pid" 2>/dev/null; then
          alive=1
          break
        fi
      done
      [[ $alive -eq 0 ]] && break
      sleep 0.2
    done
    for pid in "${PIDS[@]}"; do
      if kill -0 "$pid" 2>/dev/null; then
        kill -KILL "$pid" 2>/dev/null || true
      fi
    done
    wait 2>/dev/null || true
    echo "[up] Go 服务已全部停止（Docker 容器保持运行；如需关闭请运行 make down）。"
  fi
  exit "$exit_code"
}
trap cleanup INT TERM EXIT

check_port_free() {
  local port="$1"
  local label="$2"
  if lsof -nP -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1; then
    echo "[up] 错误：端口 $port ($label) 已被占用，请先停止占用进程再重试。" >&2
    lsof -nP -iTCP:"$port" -sTCP:LISTEN >&2 || true
    exit 1
  fi
}

wait_http() {
  local url="$1"
  local label="$2"
  local timeout="${3:-25}"
  local pid="${4:-}"
  local deadline=$((SECONDS + timeout))
  while [[ $SECONDS -lt $deadline ]]; do
    if [[ -n "$pid" ]] && ! kill -0 "$pid" 2>/dev/null; then
      echo "[up] 错误：$label 进程已提前退出，请查看 log/${label}.log。" >&2
      return 1
    fi
    if curl -fsS --noproxy '*' --max-time 2 "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.4
  done
  echo "[up] 超时：$label ($url) 在 ${timeout}s 内未就绪。" >&2
  return 1
}

start_bg() {
  local name="$1"
  local logfile="$LOG_DIR/${name}.log"
  shift
  : > "$logfile"
  "$@" >>"$logfile" 2>&1 &
  local pid=$!
  PIDS+=("$pid")
  NAMES+=("$name")
  LAST_PID="$pid"
}

echo "[up] 1/4 检查本地监听端口..."
check_port_free 8101 "mcp-logistics"
check_port_free 8102 "mcp-aftersales"
check_port_free "$APP_PORT" "eihelp"

if [[ "${SKIP_DOCKER:-0}" != "1" ]]; then
  echo "[up] 2/4 确保 MySQL + Milvus Docker 容器已运行..."
  docker compose -f deploy/docker-compose.yml up -d --wait
  docker compose -f deploy/kb-compose.yml up -d --wait
else
  echo "[up] 2/4 已跳过 Docker 检查（SKIP_DOCKER=1）"
fi

echo "[up] 3/4 编译服务二进制到 bin/..."
go build -o bin/mcp-logistics ./cmd/mcp-logistics
go build -o bin/mcp-aftersales ./cmd/mcp-aftersales
go build -o bin/eihelp ./cmd/eihelp

echo "[up] 4/4 按依赖顺序启动 MCP 与主服务..."
start_bg "mcp-logistics" "$ROOT/bin/mcp-logistics"
LOGISTICS_PID="$LAST_PID"
start_bg "mcp-aftersales" "$ROOT/bin/mcp-aftersales"
AFTERSALES_PID="$LAST_PID"

wait_http "http://127.0.0.1:8101/healthz" "mcp-logistics" 15 "$LOGISTICS_PID"
wait_http "http://127.0.0.1:8102/healthz" "mcp-aftersales" 15 "$AFTERSALES_PID"

start_bg "eihelp" "$ROOT/bin/eihelp"
EIHELP_PID="$LAST_PID"
wait_http "http://127.0.0.1:${APP_PORT}/healthz" "eihelp" 25 "$EIHELP_PID"

echo ""
echo "================================================================"
echo "  EiHelp 主服务已就绪（按 Ctrl+C 停止所有 Go 服务）"
echo "----------------------------------------------------------------"
echo "  智能客服聊天页   : http://127.0.0.1:${APP_PORT}/"
echo "  飞轮审核页       : http://127.0.0.1:${APP_PORT}/review"
echo "  可观测与评估看板 : http://127.0.0.1:${APP_PORT}/observability"
echo "  物流 MCP Server  : http://127.0.0.1:8101/mcp"
echo "  售后 MCP Server  : http://127.0.0.1:8102/mcp"
echo "----------------------------------------------------------------"
echo "  实时查看主日志   : tail -f log/eihelp.log"
echo "  离线挖掘/评估台  : 另开终端执行 make kb-review (127.0.0.1:8081)"
echo "================================================================"
echo ""

# 监控所有 Go 子进程，任一意外退出即提示并清理
while true; do
  for i in "${!PIDS[@]}"; do
    pid="${PIDS[$i]}"
    if ! kill -0 "$pid" 2>/dev/null; then
      echo "[up] 进程 ${NAMES[$i]} (PID $pid) 意外退出，最后 20 行日志：" >&2
      tail -n 20 "$LOG_DIR/${NAMES[$i]}.log" >&2 || true
      exit 1
    fi
  done
  sleep 1
done
