#!/usr/bin/env bash
# ch08 端到端验收脚本:覆盖 6 条验收标准
# 1) 即插即用工具注册(单测验证零核心改动)
# 2) 双独立 MCP Server(Streamable HTTP) + 物流轨迹走 MCP(中文翻译 + 审计 mcp/logistics)
# 3) MCP Server 侧热增工具、仅重启该 Server、客服不重启立刻发现并调用
# 4) 建工单追问(缺描述不弹卡不落单) → 补齐弹预览卡 → 确认提交落 tickets + 审计成功 + 回复带工单号
# 5) 建工单预览点取消 → 不落单 + 审计「权限拒绝」
# 6) 读工具(物流 MCP)超时重试(retry_count>0, status=超时) + 写操作(create_ticket)超时恒不重试(retry_count=0, status=超时)
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

MYSQL_CMD=(docker exec -i eihelp-mysql mysql --default-character-set=utf8mb4 -uroot -peihelp eihelp -N -s)
LOG_DIR="$ROOT/log"
mkdir -p "$LOG_DIR"

PIDS=()
cleanup() {
  for pid in "${PIDS[@]:-}"; do
    if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
      kill "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
    fi
  done
}
trap cleanup EXIT

wait_http() {
  local url="$1"
  for _ in $(seq 1 40); do
    if curl --noproxy '*' -fsS "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.25
  done
  echo "❌ 等待服务就绪超时: $url" >&2
  return 1
}

db_scalar() {
  "${MYSQL_CMD[@]}" -e "$1"
}

echo "=== [0/6] 编译二进制并应用 ch08 DDL ==="
go build -o bin/eihelp ./cmd/eihelp
go build -o bin/mcp-logistics ./cmd/mcp-logistics
go build -o bin/mcp-aftersales ./cmd/mcp-aftersales
"${MYSQL_CMD[@]}" < sql/ch08-ddl.sql

echo "=== [1/6] 验收 1: 即插即用新工具注册(不改核心代码) + 售后 MCP 集成测试 ==="
go test ./internal/tools -run 'TestRegistry_PlugAndPlayNewToolWithoutTouchingCore|TestMCPClient_' -count=1

echo "=== [2/6] 启动两台独立 MCP Server 与主服务(不重启测试基线) ==="
LOGI_PORT=18101
AFTER_PORT=18102
APP_PORT=18094
APP_LOG="$LOG_DIR/accept_ch08.log"
rm -f "$APP_LOG"

PORT=$LOGI_PORT ./bin/mcp-logistics >"$LOG_DIR/accept_mcp_logistics.log" 2>&1 &
LOGI_PID=$!
PIDS+=("$LOGI_PID")

PORT=$AFTER_PORT ./bin/mcp-aftersales >"$LOG_DIR/accept_mcp_aftersales.log" 2>&1 &
AFTER_PID=$!
PIDS+=("$AFTER_PID")

wait_http "http://127.0.0.1:${LOGI_PORT}/healthz"
wait_http "http://127.0.0.1:${AFTER_PORT}/healthz"

PORT=$APP_PORT \
MCP_LOGISTICS_URL="http://127.0.0.1:${LOGI_PORT}/mcp" \
MCP_AFTERSALES_URL="http://127.0.0.1:${AFTER_PORT}/mcp" \
LOG_FILE="$APP_LOG" \
./bin/eihelp >"$LOG_DIR/accept_eihelp.log" 2>&1 &
APP_PID=$!
PIDS+=("$APP_PID")

wait_http "http://127.0.0.1:${APP_PORT}/healthz"
BASE="http://127.0.0.1:${APP_PORT}"

echo "=== [2/6] 验收 2: 物流轨迹走物流 MCP Server(中文状态 + 审计 mcp/logistics) ==="
RESP2=$(curl --noproxy '*' -fsS -X POST "$BASE/api/agent" \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"eval-ch08","message":"订单1001的物流到哪了"}')
echo "$RESP2" | python3 -c '
import json, sys
d = json.load(sys.stdin)
names = [tc["name"] for tc in d.get("tool_calls", [])]
assert "query_logistics" in names, f"未调用 query_logistics: {d}"
results = [r for r in d.get("tool_results", []) if r["name"] == "query_logistics"]
assert results and any(w in results[0].get("result", "") for w in ("已揽件","运输中","派送中","已签收")), f"未翻译中文状态: {results}"
print("✅ 验收 2 通过: tools=", names, "answer=", d.get("answer", "")[:80])
'
SRC2=$(db_scalar "SELECT CONCAT(tool_source,'/',IFNULL(mcp_server,'')) FROM tool_audit_logs WHERE tool_name='query_logistics' ORDER BY id DESC LIMIT 1")
test "$SRC2" = "mcp/logistics" || { echo "❌ 审计来源错误: $SRC2"; exit 1; }
echo "   审计来源核实: $SRC2"

echo "=== [3/6] 验收 3: 仅重启物流 MCP Server 新增 query_delivery_eta, 客服不重启即可用 ==="
kill "$LOGI_PID" 2>/dev/null || true
wait "$LOGI_PID" 2>/dev/null || true
PORT=$LOGI_PORT ENABLE_EXTRA_DEMO_TOOL=1 ./bin/mcp-logistics >"$LOG_DIR/accept_mcp_logistics_hot.log" 2>&1 &
LOGI_PID=$!
PIDS+=("$LOGI_PID")
wait_http "http://127.0.0.1:${LOGI_PORT}/healthz"

RESP3=$(curl --noproxy '*' -fsS -X POST "$BASE/api/agent" \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"eval-ch08","message":"帮我查一下物流单号 SF100188889999 的预计送达时间窗和派送站"}')
echo "$RESP3" | python3 -c '
import json, sys
d = json.load(sys.stdin)
names = [tc["name"] for tc in d.get("tool_calls", [])]
assert "query_delivery_eta" in names, f"客服不重启未发现新工具 query_delivery_eta: {d}"
print("✅ 验收 3 通过: 客服未重启即发现并调用", names)
'

echo "=== [4/6] 验收 4: 建工单缺描述先追问 → 补齐弹预览卡 → 确认提交落表 + 回答带工单号 ==="
TICKETS_BEFORE=$(db_scalar "SELECT COUNT(*) FROM tickets")
R4A=$(curl --noproxy '*' -fsS -X POST "$BASE/api/agent" \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"eval-ch08","message":"帮我建个工单"}')
CID4=$(echo "$R4A" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("interrupt") is None, f"缺描述不应弹预览卡: {d}"
print(d["conversation_id"])
')
TICKETS_NOW=$(db_scalar "SELECT COUNT(*) FROM tickets")
test "$TICKETS_NOW" = "$TICKETS_BEFORE" || { echo "❌ 缺描述阶段意外写单"; exit 1; }
echo "   4a 通过(追问不弹卡不落单, conv=$CID4)"

R4B=$(curl --noproxy '*' -fsS -X POST "$BASE/api/agent" \
  -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"eval-ch08\",\"conversation_id\":${CID4},\"message\":\"我的智能猫砂盆漏电了，一开机就跳闸，请建售后工单\"}")
INTR4=$(echo "$R4B" | python3 -c '
import json, sys
d = json.load(sys.stdin)
intr = d.get("interrupt") or {}
assert intr.get("kind") == "confirm_ticket", f"应弹出 confirm_ticket 预览卡: {d}"
assert (intr.get("preview") or {}).get("description"), f"预览缺少描述: {intr}"
print(intr.get("interrupt_id", ""))
')
echo "   4b 通过(弹出 confirm_ticket 预览卡)"

SSE4C=$(curl --noproxy '*' -fsS -N -X POST "$BASE/api/actions/resume" \
  -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"eval-ch08\",\"conversation_id\":${CID4},\"confirmed\":true,\"interrupt_id\":\"${INTR4}\"}")
TICKETS_AFTER=$(db_scalar "SELECT COUNT(*) FROM tickets")
TICKET_NO=$(db_scalar "SELECT ticket_no FROM tickets ORDER BY created_at DESC, ticket_no DESC LIMIT 1")
AUDIT4=$(db_scalar "SELECT status FROM tool_audit_logs WHERE tool_name='create_ticket' ORDER BY id DESC LIMIT 1")
test "$TICKETS_AFTER" = "$((TICKETS_BEFORE + 1))" || { echo "❌ 确认后未落 tickets 表"; exit 1; }
test "$AUDIT4" = "成功" || { echo "❌ 确认后审计状态应为 成功, 实际: $AUDIT4"; exit 1; }
ANSWER4C=$(echo "$SSE4C" | python3 -c '
import json, sys
out = []
for line in sys.stdin:
    if not line.startswith("data: "):
        continue
    raw = line[6:].strip()
    if raw == "[DONE]" or not raw:
        continue
    try:
        chunk = json.loads(raw)
    except Exception:
        continue
    for ch in chunk.get("choices") or []:
        delta = ch.get("delta") or {}
        if delta.get("content"):
            out.append(delta["content"])
print("".join(out))
')
echo "$ANSWER4C" | grep -q "$TICKET_NO" || { echo "❌ 续跑回复未带出工单号 $TICKET_NO: $ANSWER4C"; exit 1; }
echo "✅ 验收 4 通过: ticket_no=$TICKET_NO 审计=$AUDIT4 answer=${ANSWER4C:0:60}"

echo "=== [5/6] 验收 5: 工单预览点取消 → 不落单 + 审计「权限拒绝」 ==="
R5=$(curl --noproxy '*' -fsS -X POST "$BASE/api/agent" \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"eval-ch08","message":"帮我建个工单，我的猫爬架第三层塌了"}')
CID5=$(echo "$R5" | python3 -c 'import json,sys; d=json.load(sys.stdin); assert (d.get("interrupt") or {}).get("kind")=="confirm_ticket", d; print(d["conversation_id"])')
INTR5=$(echo "$R5" | python3 -c 'import json,sys; print((json.load(sys.stdin).get("interrupt") or {}).get("interrupt_id",""))')
curl --noproxy '*' -fsS -N -X POST "$BASE/api/actions/resume" \
  -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"eval-ch08\",\"conversation_id\":${CID5},\"confirmed\":false,\"interrupt_id\":\"${INTR5}\"}" >/dev/null
TICKETS_FINAL=$(db_scalar "SELECT COUNT(*) FROM tickets")
AUDIT5=$(db_scalar "SELECT status FROM tool_audit_logs WHERE tool_name='create_ticket' ORDER BY id DESC LIMIT 1")
test "$TICKETS_FINAL" = "$TICKETS_AFTER" || { echo "❌ 取消后不应落 tickets"; exit 1; }
test "$AUDIT5" = "权限拒绝" || { echo "❌ 取消后审计应为 权限拒绝, 实际: $AUDIT5"; exit 1; }
echo "✅ 验收 5 通过: 取消不建单, 审计=$AUDIT5"

echo "=== [6/6] 验收 6: 读超时重试(retry>0) + 写操作超时恒不重试(retry=0) ==="
kill "$LOGI_PID" "$APP_PID" 2>/dev/null || true
wait "$LOGI_PID" "$APP_PID" 2>/dev/null || true

PORT=$LOGI_PORT MOCK_DELAY_SECONDS=4 ./bin/mcp-logistics >"$LOG_DIR/accept_mcp_logistics_slow.log" 2>&1 &
LOGI_PID=$!
PIDS+=("$LOGI_PID")
wait_http "http://127.0.0.1:${LOGI_PORT}/healthz"

APP_PORT2=18095
PORT=$APP_PORT2 \
MCP_LOGISTICS_URL="http://127.0.0.1:${LOGI_PORT}/mcp" \
MCP_AFTERSALES_URL="http://127.0.0.1:${AFTER_PORT}/mcp" \
TOOL_DEFAULT_TIMEOUT=1 \
MCP_TOOL_TIMEOUT=1 \
TOOL_MAX_RETRIES=2 \
DEMO_TICKET_DELAY_SECONDS=3 \
LOG_FILE="$LOG_DIR/accept_ch08_timeout.log" \
./bin/eihelp >"$LOG_DIR/accept_eihelp_timeout.log" 2>&1 &
APP_PID=$!
PIDS+=("$APP_PID")
wait_http "http://127.0.0.1:${APP_PORT2}/healthz"
BASE2="http://127.0.0.1:${APP_PORT2}"

# 6a. 读工具(物流 MCP)超时重试
curl --noproxy '*' -fsS -X POST "$BASE2/api/agent" \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"eval-ch08","message":"帮我查一下物流单号 SF100199998888 的物流轨迹"}' >/dev/null
AUDIT6A=$(db_scalar "SELECT CONCAT(status,'/',retry_count) FROM tool_audit_logs WHERE tool_name='query_logistics' ORDER BY id DESC LIMIT 1")
test "$AUDIT6A" = "超时/2" || { echo "❌ 读超时审计应为 超时/2, 实际: $AUDIT6A"; exit 1; }

# 6b. 写操作(create_ticket)超时恒不重试(retry_count = 0)
R6B=$(curl --noproxy '*' -fsS -X POST "$BASE2/api/agent" \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"eval-ch08","message":"帮我建个售后工单：我订单1001的蓝牙耳机充电仓无法打开，请安排专员联系我换新处理"}')
CID6=$(echo "$R6B" | python3 -c 'import json,sys; d=json.load(sys.stdin); assert (d.get("interrupt") or {}).get("kind")=="confirm_ticket", d; print(d["conversation_id"])')
INTR6=$(echo "$R6B" | python3 -c 'import json,sys; print((json.load(sys.stdin).get("interrupt") or {}).get("interrupt_id",""))')
curl --noproxy '*' -fsS -N -X POST "$BASE2/api/actions/resume" \
  -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"eval-ch08\",\"conversation_id\":${CID6},\"confirmed\":true,\"interrupt_id\":\"${INTR6}\"}" >/dev/null
AUDIT6B=$(db_scalar "SELECT CONCAT(status,'/',retry_count) FROM tool_audit_logs WHERE tool_name='create_ticket' ORDER BY id DESC LIMIT 1")
test "$AUDIT6B" = "超时/0" || { echo "❌ 写操作超时审计应为 超时/0, 实际: $AUDIT6B"; exit 1; }
echo "✅ 验收 6 通过: 读超时=$AUDIT6A, 写超时=$AUDIT6B"

echo "🎉 ch08 全部 6 项验收标准通过！"
