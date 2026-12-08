#!/usr/bin/env bash
set -euo pipefail

# =============================================================
# ch07 端到端验收脚本（覆盖全部 5 条验收标准）
# 用法：make build && bash scripts/accept_ch07.sh
# 自行在临时端口 18082/18083 起停 bin/eihelp，不干扰开发机 8080。
# =============================================================

BIN="${BIN:-./bin/eihelp}"
if [[ ! -x "$BIN" ]]; then
  echo "未找到可执行文件 $BIN，请先执行 make build" >&2
  exit 1
fi

TMPDIR_ACC="$(mktemp -d)"
PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do
    kill "$p" 2>/dev/null || true
    wait "$p" 2>/dev/null || true
  done
  rm -rf "$TMPDIR_ACC"
}
trap cleanup EXIT

wait_health() {
  local port="$1"
  for _ in $(seq 1 100); do
    if curl --noproxy '*' -sf "http://127.0.0.1:${port}/healthz" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.25
  done
  echo "服务未能在端口 ${port} 就绪" >&2
  return 1
}

post_agent() {
  local port="$1" uid="$2" cid="$3" msg="$4"
  local payload
  payload=$(python3 -c 'import json,sys; d={"user_id":sys.argv[1],"message":sys.argv[3]}; cid=int(sys.argv[2]); (d.update({"conversation_id":cid}) if cid>0 else None); print(json.dumps(d,ensure_ascii=False))' "$uid" "$cid" "$msg")
  curl --noproxy '*' -sf -X POST "http://127.0.0.1:${port}/api/agent" \
    -H "Content-Type: application/json" \
    -d "$payload"
}

echo "=== [1/4] 启动自检：仅压窗口至 20000（其余默认）应报「上下文预算不足」==="
LOG_UNHEALTHY="${TMPDIR_ACC}/unhealthy.log"
PORT=18091 MODEL_CONTEXT_WINDOW=20000 LOG_FILE="$LOG_UNHEALTHY" "$BIN" >"${TMPDIR_ACC}/u.out" 2>&1 &
PID_U=$!
PIDS+=("$PID_U")
wait_health 18091
grep -q "上下文预算不足" "$LOG_UNHEALTHY" || { echo "FAIL: 未检测到「上下文预算不足」告警"; cat "$LOG_UNHEALTHY"; exit 1; }
kill "$PID_U" 2>/dev/null || true
wait "$PID_U" 2>/dev/null || true
echo "PASS: 窗口 20000 + 默认参数触发「上下文预算不足」自检报警"

echo ""
echo "=== [2/4] 验收 #1 & #3：默认大窗口下连续聊 20 轮，零降级、零摘要、不崩 ==="
LOG_DEFAULT="${TMPDIR_ACC}/default.log"
PORT=18092 MODEL_CONTEXT_WINDOW=0 LOG_FILE="$LOG_DEFAULT" "$BIN" >"${TMPDIR_ACC}/d.out" 2>&1 &
PID_D=$!
PIDS+=("$PID_D")
wait_health 18092
grep -q "上下文预算自检通过" "$LOG_DEFAULT" || { echo "FAIL: 默认窗口未通过预算自检"; cat "$LOG_DEFAULT"; exit 1; }

UID_DEF="u-ch07-def-$(date +%s)"
CID_DEF=0
for i in $(seq 1 20); do
  if (( i == 1 )); then
    Q="订单 1001 的物流现在到哪了？"
  elif (( i % 5 == 0 )); then
    Q="运费怎么算？第 ${i} 轮顺便再确认一下"
  else
    Q="你好，这是第 ${i} 轮测试消息"
  fi
  RESP=$(post_agent 18092 "$UID_DEF" "$CID_DEF" "$Q")
  CID_DEF=$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); assert d.get("answer"), "empty answer"; print(d["conversation_id"])' "$RESP")
done
if grep -E "conv=${CID_DEF}.*(层1 降级|summary trigger)" "$LOG_DEFAULT" >/dev/null 2>&1 || grep -E "(层1 降级|summary trigger).*conv=${CID_DEF}\b" "$LOG_DEFAULT" >/dev/null 2>&1; then
  echo "FAIL: 默认大窗口下 20 轮不应触发任何降级或摘要"
  grep -E "层1 降级|summary" "$LOG_DEFAULT" || true
  exit 1
fi
kill "$PID_D" 2>/dev/null || true
wait "$PID_D" 2>/dev/null || true
echo "PASS: 默认大窗口连续 20 轮全部成功（conv=${CID_DEF}），零降级、零摘要"

echo ""
echo "=== [3/4] 验收 #2 & #4：演示预算（5650 / 3954 / 1695）完整级联降级 → 异步摘要 → 回忆首轮订单 ==="
LOG_DEMO="${TMPDIR_ACC}/demo.log"
PORT=18093 \
  MODEL_CONTEXT_WINDOW=18000 \
  MAX_OUTPUT_TOKENS=2000 \
  MAX_USER_INPUT_TOKENS=2000 \
  MAX_AGENT_STEPS=3 \
  TOOL_RESULT_MAX_TOKENS=1200 \
  RERANK_TOP_K=5 \
  LOG_FILE="$LOG_DEMO" \
  "$BIN" >"${TMPDIR_ACC}/demo.out" 2>&1 &
PID_M=$!
PIDS+=("$PID_M")
wait_health 18093

grep -q "history=5650 layer1=3954 layer2=1695 healthy=true" "$LOG_DEMO" || {
  echo "FAIL: 演示参数未算出 history=5650 layer1=3954 layer2=1695"
  cat "$LOG_DEMO"
  exit 1
}
echo "PASS: 演示配置预算精确匹配 history=5650 / layer1=3954 / layer2=1695"

UID_DEMO="u-ch07-demo-$(date +%s)"
CID_DEMO=0
# 第 1 轮：埋入关键事实（订单 1001 + 手机 13800138000 + 诉求）
R1=$(post_agent 18093 "$UID_DEMO" 0 "我买了智能猫砂盆订单 1001，我的手机号是 13800138000，麻烦先帮我查一下订单 1001 的状态和物流，如果配送有延误或者不满意我打算后续申请退货。")
CID_DEMO=$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d["conversation_id"])' "$R1")
echo "  Turn 1 done (conv=${CID_DEMO})"

# 构造多轮高信息量对话，推动层 1 > 3954 触发降级，再推动层 2 > 1695 触发异步分段摘要
TOPICS=(
  "退换货政策具体怎么规定的？请把无理由退货、质量问题退货、换货条件、运费承担规则都详细讲清楚，方便我逐条核对。"
  "价格保护怎么申请？下单几天内有效？哪些活动商品不参与价保？差价怎么退？请全部详细说明一下。"
  "运费是怎么计算的？满多少包邮？偏远地区收费标准和退货运费险怎么赔付？请把平台全部运费相关规则展开说明。"
  "订单提交之后还能修改收货地址或者取消订单吗？不同发货阶段分别怎么处理？请详细列一下每一步规则。"
  "预售商品和定金有什么特殊规则？付了定金不想要能退吗？尾款超时没付会怎样？请把预售相关条款讲全。"
  "如果收到快递外包装破损或者商品运输途中压坏了，应该在签收后多长时间内提供什么凭证？怎么申请赔付或补发？"
  "猫粮和宠物零食这类拆封过的商品支持七天无理由退货吗？哪些类目的商品不支持无理由退换？请逐项列出来。"
  "会员有哪些专属权益？积分怎么兑换？发票怎么开具，个人和企业增值税专用发票分别多久开出？"
)

PAD="（背景补充：我是家里养了三只猫的老客户，平时经常在你们店里买猫粮、猫砂、智能猫砂盆和猫爬架，所以想把每项售后政策、运费标准、时效条件、特殊例外情形都提前问清楚记在备忘录里，麻烦客服尽量答得全面细致一些，谢谢！）"

SUMMARY_DONE=0
for turn in $(seq 2 30); do
  idx=$(( (turn - 2) % ${#TOPICS[@]} ))
  Q="第 ${turn} 轮咨询：${TOPICS[$idx]} ${PAD}"
  post_agent 18093 "$UID_DEMO" "$CID_DEMO" "$Q" >/dev/null
  if grep -q "summary done 第1段" "$LOG_DEMO" 2>/dev/null; then
    SUMMARY_DONE=1
    echo "  Turn ${turn}: 检测到 summary done 第1段！"
    break
  fi
  if (( turn % 5 == 0 )); then
    echo "  Turn ${turn} done..."
  fi
done

if (( SUMMARY_DONE == 0 )); then
  for _ in $(seq 1 20); do
    if grep -q "summary done 第1段" "$LOG_DEMO" 2>/dev/null; then
      SUMMARY_DONE=1
      break
    fi
    sleep 1
  done
fi

grep -q "层1 降级" "$LOG_DEMO" || { echo "FAIL: 未看到 层1 降级 日志"; exit 1; }
grep -q "summary trigger" "$LOG_DEMO" || { echo "FAIL: 未看到 summary trigger 日志"; exit 1; }
grep -q "summary done 第1段" "$LOG_DEMO" || { echo "FAIL: 未看到 summary done 第1段 日志"; tail -n 40 "$LOG_DEMO"; exit 1; }
echo "PASS: 完整级联验证通过（层1 降级 → summary trigger → summary start → summary done 第1段）"

# 追问首轮订单，验证靠分段摘要回忆订单 1001
RECALL=$(post_agent 18093 "$UID_DEMO" "$CID_DEMO" "最开始那个订单后来怎么说？麻烦确认一下当时我报的订单号和诉求。")
python3 -c '
import json, sys
d = json.loads(sys.argv[1])
ans = d.get("answer", "")
print("  回忆答复:", ans[:200])
assert "1001" in ans, f"答复未靠摘要回忆出订单 1001: {ans}"
' "$RECALL"
echo "PASS: 跨摘要回忆首轮订单 1001 成功"

# 验证 model_ctx / history_ctx 可观测日志
grep -q "history_ctx" "$LOG_DEMO" || { echo "FAIL: log 缺少 history_ctx"; exit 1; }
grep -q "model_ctx" "$LOG_DEMO" || { echo "FAIL: log 缺少 model_ctx"; exit 1; }
echo "PASS: log/app.log 可直接 grep model_ctx 与 history_ctx"

echo ""
echo "=== [4/4] 验收 #5 后端接口：只读会话列表（含 has_summary）与历史原文回载 ==="
CONV_LIST=$(curl --noproxy '*' -sf "http://127.0.0.1:18093/api/conversations?user_id=${UID_DEMO}")
python3 -c '
import json, sys
d = json.loads(sys.argv[1])
items = d.get("items") or []
assert len(items) == 1, f"want 1 conv, got {len(items)}"
assert items[0]["has_summary"] is True, f"want has_summary=true, got {items[0]}"
assert "1001" in items[0]["preview"], f"unexpected preview: {items[0]}"
print("  会话列表项:", items[0])
' "$CONV_LIST"

HIST=$(curl --noproxy '*' -sf "http://127.0.0.1:18093/api/conversations/${CID_DEMO}/messages")
python3 -c '
import json, sys
d = json.loads(sys.argv[1])
items = d.get("items") or []
assert len(items) >= 10, f"expected full dialog messages reloaded, got {len(items)}"
assert items[0]["role"] == "user" and "1001" in items[0]["content"]
print(f"  历史原文完整回载: {len(items)} 条")
' "$HIST"

echo ""
echo "ALL CH07 ACCEPTANCE CHECKS PASSED!"
