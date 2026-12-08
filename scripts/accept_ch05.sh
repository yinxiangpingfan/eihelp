#!/usr/bin/env bash
set -euo pipefail

BASE="${EIHELP_BASE_URL:-http://127.0.0.1:8080}"
MYSQL_CMD=(docker exec -i eihelp-mysql mysql --default-character-set=utf8mb4 -uroot -peihelp -N -s eihelp)

need() { command -v "$1" >/dev/null || { echo "missing command: $1" >&2; exit 1; }; }
need curl
need jq

echo "==> 检查服务健康状态: $BASE/healthz"
curl -fsS "$BASE/healthz" | jq -e '.status == "ok"' >/dev/null

echo "==> [验收 1] 政策类问题 → 强制 RAG 检索 + 置信度 strong + 带编号引用"
R1=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d '{"user_id":"accept-ch05-1","message":"你们的退换货政策是什么？"}')
echo "$R1" | jq '{conversation_id, intent, route, steps, trace, citations_count: (.citations|length), answer: (.answer[0:100])}'
echo "$R1" | jq -e '.route == "knowledge" and .trace.forced_rag == true and .trace.confidence == "strong" and (.citations | length) > 0' >/dev/null

echo "==> [验收 2] 查具体订单物流 → business 出口，不预检索，Agent 自主调 query_logistics"
R2=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d '{"user_id":"accept-ch05-2","message":"订单 1001 的物流到哪了"}')
echo "$R2" | jq '{conversation_id, intent, route, steps, tool_calls: [.tool_calls[].name], answer: (.answer[0:100])}'
echo "$R2" | jq -e '.route == "business" and (.trace.forced_rag // false) == false and ([.tool_calls[].name] | index("query_logistics") != null)' >/dev/null

echo "==> [验收 3] 投诉 → 安抚话术 + 转人工/建工单双独立按钮，不自动写 tickets；点建工单后才写 tickets；不点按钮继续对话正常"
BEFORE_TK=$("${MYSQL_CMD[@]}" -e "SELECT COUNT(*) FROM tickets;")
R3=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d '{"user_id":"accept-ch05-3","message":"我要投诉，你们服务太差了"}')
echo "$R3" | jq '{conversation_id, intent, route, steps, suggested_actions, answer}'
echo "$R3" | jq -e '.route == "complaint" and .steps == 0 and (.suggested_actions | map(.type) | index("transfer_human") != null and index("create_ticket") != null)' >/dev/null
AFTER_COMPLAINT_TK=$("${MYSQL_CMD[@]}" -e "SELECT COUNT(*) FROM tickets;")
if [[ "$AFTER_COMPLAINT_TK" != "$BEFORE_TK" ]]; then
  echo "FAIL: 投诉响应不应自动写 tickets 表 ($BEFORE_TK -> $AFTER_COMPLAINT_TK)" >&2
  exit 1
fi
CONV3=$(echo "$R3" | jq -r '.conversation_id')
# 验证不点按钮继续发普通消息正常对话
R3_NEXT=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"accept-ch05-3\",\"conversation_id\":$CONV3,\"message\":\"算了先帮我查一下订单 1001 的物流\"}")
echo "$R3_NEXT" | jq '{conversation_id, intent, route, steps, tool_calls: [.tool_calls[].name]}'
echo "$R3_NEXT" | jq -e '.route == "business" and ([.tool_calls[].name] | index("query_logistics") != null)' >/dev/null
# 验证显式调 /api/actions/create-ticket 才写 tickets 表(带 user_id 归属校验)
TK_RESP=$(curl -fsS -X POST "$BASE/api/actions/create-ticket" -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"accept-ch05-3\",\"conversation_id\":$CONV3,\"ticket_type\":\"投诉\",\"description\":\"验收测试：物流体验差投诉\"}")
echo "$TK_RESP" | jq '.'
echo "$TK_RESP" | jq -e '.ticket_no != "" and .ticket_type == "投诉"' >/dev/null
AFTER_ACTION_TK=$("${MYSQL_CMD[@]}" -e "SELECT COUNT(*) FROM tickets;")
if [[ "$AFTER_ACTION_TK" -le "$BEFORE_TK" ]]; then
  echo "FAIL: 调用 /api/actions/create-ticket 后 tickets 表未增加" >&2
  exit 1
fi

echo "==> [验收 4] 闲聊 → 零模型调用，直接返回固定话术"
R4=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d '{"user_id":"accept-ch05-4","message":"你好呀"}')
echo "$R4" | jq '{conversation_id, intent, route, steps, answer}'
echo "$R4" | jq -e '.route == "chitchat" and .steps == 0 and .trace.deterministic_reply == "chitchat"' >/dev/null

echo "==> [验收 5] 复杂多步 ReAct（先查订单再查物流）→ steps >= 2 且包含 query_order + query_logistics"
R5=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d '{"user_id":"accept-ch05-5","message":"帮我查一下手机号 13800138000 下的订单，然后把第一单的物流进度一起查给我"}')
echo "$R5" | jq '{conversation_id, intent, route, steps, tool_calls: [.tool_calls[].name], answer: (.answer[0:120])}'
echo "$R5" | jq -e '.route == "business" and .steps >= 2 and ([.tool_calls[].name] | index("query_order") != null and index("query_logistics") != null)' >/dev/null

echo "==> [验收 6] 知识库不存在的问题 → 置信度闸 weak 拦截，回兜底话术 + 转人工按钮 + 入 low_confidence_questions"
BEFORE_LC=$("${MYSQL_CMD[@]}" -e "SELECT COUNT(*) FROM low_confidence_questions;")
R6=$(curl -fsS -X POST "$BASE/api/agent" -H 'Content-Type: application/json' \
  -d '{"user_id":"accept-ch05-6","message":"请问你们的跨境保税仓清关关税补贴政策怎么算？"}')
echo "$R6" | jq '{conversation_id, intent, route, steps, trace, suggested_actions, answer}'
echo "$R6" | jq -e '.route == "knowledge" and .steps == 0 and .trace.confidence == "weak" and (.suggested_actions | map(.type) | index("transfer_human") != null)' >/dev/null
AFTER_LC=$("${MYSQL_CMD[@]}" -e "SELECT COUNT(*) FROM low_confidence_questions;")
if [[ "$AFTER_LC" -le "$BEFORE_LC" ]]; then
  echo "FAIL: 弱证据拦截后未写入 low_confidence_questions ($BEFORE_LC -> $AFTER_LC)" >&2
  exit 1
fi

echo "==> [加验] /api/chat SSE 流输出 actions 帧 + graph_checkpoints 表落库检查"
SSE_OUT=$(curl -fsSN -X POST "$BASE/api/chat" -H 'Content-Type: application/json' \
  -d '{"user_id":"accept-ch05-sse","message":"我要投诉"}')
echo "$SSE_OUT" | grep -q '"actions":' || { echo "FAIL: SSE 未输出 actions 帧" >&2; exit 1; }
CP_COUNT=$("${MYSQL_CMD[@]}" -e "SELECT COUNT(*) FROM graph_checkpoints;")
echo "graph_checkpoints 行数: $CP_COUNT"
if [[ "$CP_COUNT" -lt 1 ]]; then
  echo "FAIL: graph_checkpoints 未写入任何快照" >&2
  exit 1
fi

echo "ALL CH05 ACCEPTANCE CHECKS PASSED!"
