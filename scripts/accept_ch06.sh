#!/usr/bin/env bash
set -euo pipefail

BASE="${EIHELP_BASE_URL:-http://127.0.0.1:8080}"
MYSQL_CMD=(docker exec -i eihelp-mysql mysql --default-character-set=utf8mb4 -uroot -peihelp -N -s eihelp)

need() { command -v "$1" >/dev/null || { echo "missing command: $1" >&2; exit 1; }; }
need curl
need jq

echo "==> 检查服务健康状态: $BASE/healthz"
curl -fsS "$BASE/healthz" | jq -e '.status == "ok"' >/dev/null

echo "==> [验收 1 & 3] 多轮切换意图(物流 → 指代退款子流程 → 指代聊回物流)"
T1=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d '{"user_id":"accept-ch06-multi","message":"订单 1001 的物流到哪了"}')
echo "Turn 1 (物流):"
echo "$T1" | jq '{conversation_id, resolved_query, intent, route, steps, tool_calls: [.tool_calls[].name], answer: (.answer[0:90])}'
echo "$T1" | jq -e '.intent == "物流" and .route == "business" and ([.tool_calls[].name] | index("query_logistics") != null)' >/dev/null
CONV_MULTI=$(echo "$T1" | jq -r '.conversation_id')

BEFORE_TK=$("${MYSQL_CMD[@]}" -e "SELECT COUNT(*) FROM tickets;")
T2=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"accept-ch06-multi\",\"conversation_id\":$CONV_MULTI,\"message\":\"那它能退吗\"}")
echo "Turn 2 (指代切退款子流程):"
echo "$T2" | jq '{conversation_id, resolved_query, intent, route, steps, trace, citations_count: (.citations|length), suggested_actions, answer: (.answer[0:100])}'
echo "$T2" | jq -e '
  (.resolved_query | contains("1001"))
  and .trace.coref == "rewrite"
  and .intent == "退款退货"
  and .route == "refund_flow"
  and .trace.fetch_order.order_id == "1001"
  and (.trace.retrieve_policy.queries | length) == 3
  and (.citations | length) > 0
' >/dev/null
AFTER_T2_TK=$("${MYSQL_CMD[@]}" -e "SELECT COUNT(*) FROM tickets;")
if [[ "$AFTER_T2_TK" != "$BEFORE_TK" ]]; then
  echo "FAIL: submit_refund 拦截阶段不应自动写 tickets 表 ($BEFORE_TK -> $AFTER_T2_TK)" >&2
  exit 1
fi

T3=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"accept-ch06-multi\",\"conversation_id\":$CONV_MULTI,\"message\":\"它的快递单号是多少\"}")
echo "Turn 3 (指代聊回物流):"
echo "$T3" | jq '{conversation_id, resolved_query, intent, route, steps, tool_calls: [.tool_calls[].name], answer: (.answer[0:90])}'
echo "$T3" | jq -e '(.resolved_query | contains("1001")) and .intent == "物流" and .route == "business"' >/dev/null

echo "==> [验收 2] 拿不准的怪问题落「其他」且零模型返回引导话术"
R_OTHER=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d '{"user_id":"accept-ch06-other","message":"帮我写一首关于春天的七言绝句"}')
echo "$R_OTHER" | jq '{conversation_id, intent, route, steps, trace, answer}'
echo "$R_OTHER" | jq -e '.intent == "其他" and .route == "script_reply" and .steps == 0 and .trace.deterministic_reply == "other"' >/dev/null

echo "==> [验收 4] 缺订单号问退款 → SSE interrupt(select_order) → /api/actions/resume 续跑 → /api/actions/create-refund 写 tickets(退款)"
SSE_INTR=$(curl -fsSN -X POST "$BASE/api/chat" -H 'Content-Type: application/json' \
  -d '{"user_id":"accept-ch06-refund","message":"我想申请退款"}')
INTR_JSON=$(echo "$SSE_INTR" | awk '/^data: / {sub(/^data: /,""); if ($0 ~ /"interrupt"/) print}' | tail -n 1)
if [[ -z "$INTR_JSON" ]]; then
  echo "FAIL: 缺订单号退款未返回 SSE interrupt 帧" >&2
  echo "$SSE_INTR" >&2
  exit 1
fi
echo "Interrupt frame:"
echo "$INTR_JSON" | jq '{kind: .interrupt.kind, conversation_id: .interrupt.conversation_id, orders_count: (.interrupt.orders|length), first_order: .interrupt.orders[0]}'
echo "$INTR_JSON" | jq -e '.interrupt.kind == "select_order" and .interrupt.conversation_id > 0 and (.interrupt.orders | map(.order_id) | index("1001") != null)' >/dev/null
CONV_RF=$(echo "$INTR_JSON" | jq -r '.interrupt.conversation_id')

SSE_RESUME_FILE=$(mktemp)
trap 'rm -f "$SSE_RESUME_FILE"' EXIT
curl -fsSN -X POST "$BASE/api/actions/resume" -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"accept-ch06-refund\",\"conversation_id\":$CONV_RF,\"order_id\":\"1001\"}" >"$SSE_RESUME_FILE"
grep -q '"citations":' "$SSE_RESUME_FILE" || { echo "FAIL: resume SSE 未返回政策引用 citations 帧" >&2; head -c 2000 "$SSE_RESUME_FILE" >&2; exit 1; }
grep -q '"refund_form"' "$SSE_RESUME_FILE" || { echo "FAIL: resume SSE 未返回 refund_form 退款表单动作帧" >&2; tail -c 2000 "$SSE_RESUME_FILE" >&2; exit 1; }
echo "Resume SSE verified (citations + refund_form present)."

BEFORE_RF_TK=$("${MYSQL_CMD[@]}" -e "SELECT COUNT(*) FROM tickets WHERE ticket_type='退款';")
RF_RESP=$(curl -fsS -X POST "$BASE/api/actions/create-refund" -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"accept-ch06-refund\",\"conversation_id\":$CONV_RF,\"order_id\":\"1001\",\"reason\":\"七天无理由\"}")
echo "CreateRefund response:"
echo "$RF_RESP" | jq '.'
echo "$RF_RESP" | jq -e '.ticket_no != "" and .ticket_type == "退款" and .order_id == "1001" and .reason == "七天无理由"' >/dev/null
AFTER_RF_TK=$("${MYSQL_CMD[@]}" -e "SELECT COUNT(*) FROM tickets WHERE ticket_type='退款';")
if [[ "$AFTER_RF_TK" -le "$BEFORE_RF_TK" ]]; then
  echo "FAIL: /api/actions/create-refund 后 tickets(退款) 未增加 ($BEFORE_RF_TK -> $AFTER_RF_TK)" >&2
  exit 1
fi

echo "ALL CH06 ACCEPTANCE CHECKS PASSED!"
