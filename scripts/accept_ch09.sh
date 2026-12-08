#!/usr/bin/env bash
# =============================================================
# ch09 端到端自动化验收脚本（覆盖验收 1 ~ 5；验收 6 由两轮全量 300 题 make eval-flywheel 单独跑）
# 前提:
#   1. make db-up && make kb-up && make langfuse-up 已跑起
#   2. .env 已配置 LLM / EMBED / RERANK / LANGFUSE 三变量
#   3. make schema-ch09 && make build 已执行
# =============================================================
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

PORT="${CH09_ACCEPT_PORT:-18099}"
BASE="http://127.0.0.1:${PORT}"
LF_URL="${LANGFUSE_BASE_URL:-http://127.0.0.1:3000}"
LF_PK="${LANGFUSE_PUBLIC_KEY:-pk-lf-eihelp-local}"
LF_SK="${LANGFUSE_SECRET_KEY:-sk-lf-eihelp-local}"
UID_TEST="u-ch09-accept-$(date +%s)"
TAG_UNIQ="$(date +%H%M%S)"
TMP_DIR="$(mktemp -d)"
SERVER_PID=""

cleanup() {
  if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

pass() { echo "✅ $*"; }
fail() { echo "❌ $*" >&2; exit 1; }

echo "=== [预检] Langfuse 健康检查 ==="
curl -sf --noproxy '*' "${LF_URL}/api/public/health" | grep -q '"status":"OK"' || fail "Langfuse 未就绪 (${LF_URL})"
pass "Langfuse 健康"

echo "=== [预检] 启动主服务 eihelp (:${PORT}) ==="
PORT="$PORT" ./bin/eihelp >"${TMP_DIR}/eihelp.log" 2>&1 &
SERVER_PID=$!
for _ in $(seq 1 30); do
  if curl -sf --noproxy '*' "${BASE}/healthz" >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done
curl -sf --noproxy '*' "${BASE}/healthz" >/dev/null 2>&1 || { cat "${TMP_DIR}/eihelp.log"; fail "eihelp 启动失败"; }
pass "eihelp 已就绪 (${BASE})"

chat_sse() {
  local msg="$1"
  local cid="${2:-0}"
  local out_file="$3"
  curl -sS --noproxy '*' -N -X POST "${BASE}/api/chat" \
    -H 'Content-Type: application/json' \
    -d "$(python3 -c 'import json,sys; print(json.dumps({"user_id":sys.argv[1],"conversation_id":int(sys.argv[2]),"message":sys.argv[3]}, ensure_ascii=False))' "$UID_TEST" "$cid" "$msg")" \
    > "$out_file"
}

extract_text() {
  python3 - "$1" <<'PY'
import json, sys
text = []
cid = 0
cits = 0
with open(sys.argv[1], encoding="utf-8") as f:
    for line in f:
        if not line.startswith("data: "): continue
        raw = line[6:].strip()
        if raw == "[DONE]": continue
        try: obj = json.loads(raw)
        except Exception: continue
        if obj.get("conversation_id"): cid = obj["conversation_id"]
        if obj.get("citations"): cits = len(obj["citations"])
        for ch in obj.get("choices") or []:
            c = (ch.get("delta") or {}).get("content")
            if c: text.append(c)
print(json.dumps({"cid": cid, "citations": cits, "answer": "".join(text)}, ensure_ascii=False))
PY
}

echo ""
echo "=== [验收 1] 发多类意图对话，验证 Langfuse 完整 trace 树与 intent 标签 ==="
chat_sse "订单满多少钱包邮？" 0 "${TMP_DIR}/c1.sse"
C1_JSON="$(extract_text "${TMP_DIR}/c1.sse")"
echo "商品咨询回复: ${C1_JSON}"
C1_CID="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["cid"])' "$C1_JSON")"
chat_sse "你好呀" 0 "${TMP_DIR}/c_hi.sse"
chat_sse "你们态度太差了我要投诉" 0 "${TMP_DIR}/c_cmp.sse"

# 等待 Langfuse 后台 flush 与 worker 入库 ClickHouse
sleep 4
LF_TRACES="$(curl -sf --noproxy '*' -u "${LF_PK}:${LF_SK}" "${LF_URL}/api/public/traces?limit=10")"
python3 - "$LF_TRACES" "$C1_CID" <<'PY'
import json, sys
data = json.loads(sys.argv[1]).get("data") or []
target_sess = f"conv-{sys.argv[2]}"
found = [t for t in data if t.get("sessionId") == target_sess]
if not found:
    print("未找到目标 trace, 最近 sessions:", [t.get("sessionId") for t in data[:5]], file=sys.stderr)
    sys.exit(1)
t = found[0]
tags = t.get("tags") or []
if not any(str(x).startswith("intent:") for x in tags):
    print("trace 缺少 intent: tag:", tags, file=sys.stderr)
    sys.exit(1)
print(f"Langfuse trace_id={t['id']} session={t['sessionId']} tags={tags} obs={len(t.get('observations') or [])}")
PY
pass "验收 1 通过：Langfuse 已记录完整 trace 及 intent tag"

echo ""
echo "=== [验收 2] 问库外问题 -> 兜底 -> 飞轮归并进待审队列且带召回快照 ==="
OOB_Q="请问你们的星际猫粮代号XJ-${TAG_UNIQ}支持空间站冷链空投吗？"
chat_sse "$OOB_Q" 0 "${TMP_DIR}/c2.sse"
C2_JSON="$(extract_text "${TMP_DIR}/c2.sse")"
echo "库外问题回复: ${C2_JSON}"
echo "$C2_JSON" | grep -q "人工客服" || fail "库外问题未返回兜底话术"

RUN_RESP="$(curl -sf --noproxy '*' -X POST "${BASE}/api/review/run")"
echo "飞轮归并结果: ${RUN_RESP}"
QUEUE_RESP="$(curl -sf --noproxy '*' "${BASE}/api/review/queue?status=%E5%BE%85%E5%AE%A1")"
REVIEW_ID="$(python3 - "$QUEUE_RESP" "$TAG_UNIQ" <<'PY'
import json, sys
items = json.loads(sys.argv[1]).get("items") or []
tag = sys.argv[2]
for it in items:
    if tag in it.get("normalized_question", "") or "星际猫粮" in it.get("normalized_question", "") or "空间站" in it.get("normalized_question", ""):
        print(it["id"])
        sys.exit(0)
print("待审队列未找到库外缺口:", [i.get("normalized_question") for i in items[:5]], file=sys.stderr)
sys.exit(1)
PY
)"
DETAIL_RESP="$(curl -sf --noproxy '*' "${BASE}/api/review/${REVIEW_ID}")"
python3 - "$DETAIL_RESP" "$TAG_UNIQ" <<'PY'
import json, sys
d = json.loads(sys.argv[1])
raws = d.get("raws") or []
if not raws:
    print("详情无归并原话", file=sys.stderr); sys.exit(1)
hit = [r for r in raws if sys.argv[2] in r.get("raw_question", "")]
if not hit:
    print("未匹配到本次原话", file=sys.stderr); sys.exit(1)
if hit[0].get("retrieved_chunks") is None:
    print("库外检索落池 retrieved_chunks 不应为 null", file=sys.stderr); sys.exit(1)
print(f"review_id={d['item']['id']} source={hit[0]['source']} snapshot_len={len(hit[0]['retrieved_chunks'])}")
PY
pass "验收 2 通过：库外问题进入待审队列 #${REVIEW_ID} 且保留召回快照"

echo ""
echo "=== [验收 3] 审核通过写回知识库 -> 同问题再问直接答对 ==="
APPROVE_ANS="星际猫粮 XJ-${TAG_UNIQ} 仅支持中国大陆冷链配送，暂不支持空间站空投，预售发货周期为 7 个工作日。"
APP_RESP="$(curl -sf --noproxy '*' -X POST "${BASE}/api/review/${REVIEW_ID}/approve" \
  -H 'Content-Type: application/json' \
  -d "$(python3 -c 'import json,sys; print(json.dumps({"approved_answer":sys.argv[1]}, ensure_ascii=False))' "$APPROVE_ANS")")"
echo "审核通过响应: ${APP_RESP}"
echo "$APP_RESP" | grep -q '"ok":true' || fail "审核通过失败"

chat_sse "$OOB_Q" 0 "${TMP_DIR}/c3.sse"
C3_JSON="$(extract_text "${TMP_DIR}/c3.sse")"
echo "写回后再问回复: ${C3_JSON}"
python3 - "$C3_JSON" <<'PY'
import json, sys
d = json.loads(sys.argv[1])
ans = d.get("answer", "")
if "7" not in ans or "大陆" not in ans or d.get("citations", 0) < 1:
    print("写回知识库后再问未答对或缺少引用:", d, file=sys.stderr)
    sys.exit(1)
PY
pass "验收 3 通过：审核通过写回知识库后，同一问题立即可检索命中并答对"

echo ""
echo "=== [验收 4] 聊天页点 👎 -> 落池带快照 -> 标准化查重进待审队列 ==="
FB_RESP="$(curl -sf --noproxy '*' -X POST "${BASE}/api/feedback" \
  -H 'Content-Type: application/json' \
  -d "$(python3 -c 'import json,sys; print(json.dumps({"conversation_id":int(sys.argv[1]),"user_id":sys.argv[2],"question":"订单满多少钱包邮？","rating":"down"}, ensure_ascii=False))' "$C1_CID" "$UID_TEST")")"
echo "点 👎 响应: ${FB_RESP}"
echo "$FB_RESP" | grep -q '"pooled":true' || fail "点 👎 未落池"
echo "$FB_RESP" | grep -q '"has_snapshot":true' || fail "点 👎 未回捞当轮召回快照"

go run ./cmd/kb flywheel
QUEUE_AFTER_FB="$(curl -sf --noproxy '*' "${BASE}/api/review/queue?status=%E5%BE%85%E5%AE%A1")"
echo "$QUEUE_AFTER_FB" | grep -q "包邮" || fail "点 👎 归并后未出现在待审队列"
pass "验收 4 通过：点 👎 落池并经飞轮归并进入待审队列"

echo ""
echo "=== [验收 5] 按意图汇总 token 花销 (Langfuse Metrics API) ==="
sleep 3
make cost-report DAYS=7
test -s data/ch09/reports/cost_by_intent.json || fail "cost_by_intent.json 未生成"
OV_RESP="$(curl -sf --noproxy '*' "${BASE}/api/observability/overview")"
python3 - "$OV_RESP" <<'PY'
import json, sys
d = json.loads(sys.argv[1])
cost = d.get("cost_by_intent") or {}
rows = ((cost.get("data") or {}).get("rows")) or []
if not cost.get("present") or not rows:
    print("observability/overview 缺少按意图花销数据:", cost, file=sys.stderr)
    sys.exit(1)
print("按意图花销 Top:", rows[0])
PY
pass "验收 5 通过：按意图 token 花销报表生成且 /api/observability/overview 可查"

echo ""
echo "🎉 ch09 验收 1 ~ 5 全部通过！"
