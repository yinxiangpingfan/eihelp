#!/usr/bin/env bash
# 四条验收,对着正在运行的 eihelp 服务(默认 http://localhost:8080)。
#   1. curl 调对话接口看到流式回复(逐帧 data: … ,末尾 [DONE],响应头 X-Conversation-Id)
#   2. 同一 conversation_id 连续两轮,第二轮能答出第一轮给的订单号
#   3. 发一段售后描述,拿到结构化 JSON
#   4. (ch02)问一句物流,流里出现工具调用帧和 tool_status ok,回答基于工具结果
# 用法:make accept   或   BASE_URL=http://localhost:9000 bash scripts/accept_chat.sh
set -euo pipefail

BASE_URL="${BASE_URL:-http://localhost:8080}"
ORDER_ID="20261203123456"
USER_ID="accept-$(date +%s)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# 把 SSE 原文里的 delta.content 拼成完整回复:订单号这类长数字常被切成多帧,不能对着原始帧 grep。
join_content() {
  python3 - "$1" <<'PY'
import json, sys
out = []
for line in open(sys.argv[1], encoding="utf-8"):
    if not line.startswith("data: "):
        continue
    d = line[6:].strip()
    if d == "[DONE]":
        continue
    for c in json.loads(d).get("choices", []):
        out.append(c.get("delta", {}).get("content", ""))
print("".join(out))
PY
}

echo "== 1. 流式回复(逐帧)=="
curl -sN -D "$TMP/headers" -X POST "$BASE_URL/api/chat" \
  -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"$USER_ID\",\"message\":\"我订单号是 $ORDER_ID,买的蓝牙耳机一只没声音,想退款\"}" \
  | tee "$TMP/round1.sse"
join_content "$TMP/round1.sse" > "$TMP/round1.txt"
CONVERSATION_ID="$(awk 'tolower($1)=="x-conversation-id:" {print $2}' "$TMP/headers" | tr -d '\r')"
FRAMES="$(grep -c '^data: ' "$TMP/round1.sse")"
echo "conversation_id = $CONVERSATION_ID,frames = $FRAMES"
grep -q '^data: \[DONE\]' "$TMP/round1.sse" || { echo "✗ 没有看到 [DONE]"; exit 1; }
[ -n "$CONVERSATION_ID" ] || { echo "✗ 响应头里没有 X-Conversation-Id"; exit 1; }
[ "$FRAMES" -gt 2 ] || { echo "✗ 帧数太少,不像逐 token 推送"; exit 1; }
[ -s "$TMP/round1.txt" ] || { echo "✗ 没有拼出正文"; exit 1; }

echo
echo "== 2. 第二轮接上下文 =="
curl -sN -X POST "$BASE_URL/api/chat" \
  -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"$USER_ID\",\"conversation_id\":$CONVERSATION_ID,\"message\":\"我刚才说的订单号是多少?\"}" \
  | tee "$TMP/round2.sse"
join_content "$TMP/round2.sse" > "$TMP/round2.txt"
echo
echo "第二轮回复:$(cat "$TMP/round2.txt")"
grep -q "$ORDER_ID" "$TMP/round2.txt" || { echo "✗ 第二轮没有接住第一轮的订单号"; exit 1; }

echo
echo "== 3. 售后描述 → 结构化 JSON =="
curl -s -X POST "$BASE_URL/api/extract" \
  -H 'Content-Type: application/json' \
  -d "{\"text\":\"我上周买的蓝牙耳机,订单号 $ORDER_ID,到货就一只没声音,我要退款\"}" \
  | tee "$TMP/extract.json"
echo
grep -q "\"order_id\":\"$ORDER_ID\"" "$TMP/extract.json" || { echo "✗ 没有提取到订单号"; exit 1; }
grep -q '"request_type":"退款"' "$TMP/extract.json" || { echo "✗ 没有提取到诉求类型"; exit 1; }

echo
echo "== 4. 工具链:问物流 → 工具帧 + 基于结果作答 =="
curl -sN -X POST "$BASE_URL/api/chat" \
  -H 'Content-Type: application/json' \
  -d "{\"user_id\":\"$USER_ID\",\"message\":\"订单 1001 的物流到哪了\"}" \
  > "$TMP/round3.sse"
join_content "$TMP/round3.sse" > "$TMP/round3.txt"
echo "工具帧: $(grep -c '"tool_calls"' "$TMP/round3.sse") 个 tool_calls,$(grep -o '"tool_status":{[^}]*}' "$TMP/round3.sse" | tr '\n' ' ')"
grep -q '"name":"query_logistics"' "$TMP/round3.sse" || { echo "✗ 没有看到 query_logistics 的工具调用帧"; exit 1; }
grep -q '"status":"ok"' "$TMP/round3.sse" || { echo "✗ 工具没有执行成功"; exit 1; }
[ -s "$TMP/round3.txt" ] || { echo "✗ 没有最终回答"; exit 1; }
echo "回答:$(head -c 200 "$TMP/round3.txt")"

echo
echo "✓ 四条验收全部通过"
