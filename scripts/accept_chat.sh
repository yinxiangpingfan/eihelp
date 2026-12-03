#!/usr/bin/env bash
# 三条验收,对着正在运行的 eihelp 服务(默认 http://localhost:8080)。
#   1. curl 调对话接口看到流式回复(逐帧 data: … ,末尾 [DONE])
#   2. 同一 session_id 连续两轮,第二轮能答出第一轮给的订单号
#   3. 发一段售后描述,拿到结构化 JSON
# 用法:make accept   或   BASE_URL=http://localhost:9000 bash scripts/accept_chat.sh
set -euo pipefail

BASE_URL="${BASE_URL:-http://localhost:8080}"
ORDER_ID="20261203123456"

echo "== 1. 流式回复(逐帧)=="
HEADERS="$(mktemp)"
curl -sN -D "$HEADERS" -X POST "$BASE_URL/api/chat" \
  -H 'Content-Type: application/json' \
  -d "{\"message\":\"我订单号是 $ORDER_ID,买的蓝牙耳机一只没声音,想退款\"}" \
  | tee /tmp/accept_round1.txt
SESSION_ID="$(awk 'tolower($1)=="x-session-id:" {print $2}' "$HEADERS" | tr -d '\r')"
echo "session_id = $SESSION_ID"
grep -q '^data: \[DONE\]' /tmp/accept_round1.txt || { echo "✗ 没有看到 [DONE]"; exit 1; }
[ -n "$SESSION_ID" ] || { echo "✗ 响应头里没有 X-Session-Id"; exit 1; }

echo
echo "== 2. 第二轮接上下文 =="
curl -sN -X POST "$BASE_URL/api/chat" \
  -H 'Content-Type: application/json' \
  -d "{\"session_id\":\"$SESSION_ID\",\"message\":\"我刚才说的订单号是多少?\"}" \
  | tee /tmp/accept_round2.txt
grep -q "$ORDER_ID" /tmp/accept_round2.txt || { echo "✗ 第二轮没有接住第一轮的订单号"; exit 1; }

echo
echo "== 3. 售后描述 → 结构化 JSON =="
curl -s -X POST "$BASE_URL/api/extract" \
  -H 'Content-Type: application/json' \
  -d "{\"text\":\"我上周买的蓝牙耳机,订单号 $ORDER_ID,到货就一只没声音,我要退款\"}" \
  | tee /tmp/accept_extract.json
echo
grep -q "\"order_id\":\"$ORDER_ID\"" /tmp/accept_extract.json || { echo "✗ 没有提取到订单号"; exit 1; }
grep -q '"request_type":"退款"' /tmp/accept_extract.json || { echo "✗ 没有提取到诉求类型"; exit 1; }

echo
echo "✓ 三条验收全部通过"
