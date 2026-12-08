#!/usr/bin/env bash
set -euo pipefail

BASE_URL="${EIHELP_URL:-http://127.0.0.1:8080}"
USER_ID="accept-ch04-$(date +%s)"

echo "=== 1) 型号精确检索 + 可溯源引用编号 (/api/agent) ==="
resp1=$(curl -fsS -X POST "${BASE_URL}/api/agent" \
  -H "Content-Type: application/json" \
  -d "{\"user_id\":\"${USER_ID}\",\"message\":\"MH-LP100 适用多重的猫？\"}")
echo "$resp1" | python3 -c '
import json, sys, re
d = json.load(sys.stdin)
ans = d.get("answer", "")
cits = d.get("citations") or []
print("conversation_id:", d.get("conversation_id"))
print("answer:", ans)
print("citations count:", len(cits))
if not cits:
    sys.exit("FAIL: expected non-empty citations")
paths = [c.get("section_path", "") for c in cits]
print("top citation path:", paths[0])
if not any("MH-LP100" in p for p in paths):
    sys.exit(f"FAIL: expected MH-LP100 in citations paths, got {paths}")
if not re.search(r"\[\d+\]", ans):
    sys.exit(f"FAIL: expected [n] citation marker in answer, got: {ans}")
print("PASS: model lookup + citation mapping verified")
'

echo ""
echo "=== 2) 库外政策问题明确拒答 + 落 low_confidence_questions (/api/agent) ==="
resp2=$(curl -fsS -X POST "${BASE_URL}/api/agent" \
  -H "Content-Type: application/json" \
  -d "{\"user_id\":\"${USER_ID}-out\",\"message\":\"你们平台跨境保税仓直邮的进口关税怎么算，退货时关税能退吗？\"}")
conv_out=$(echo "$resp2" | python3 -c '
import json, sys
d = json.load(sys.stdin)
ans = d.get("answer", "")
cits = d.get("citations") or []
print("answer:", ans, file=sys.stderr)
if cits:
    sys.exit(f"FAIL: out-of-KB question should not emit citations, got {len(cits)}")
print(d.get("conversation_id", 0))
')
echo "out-of-KB conversation_id=${conv_out}"
lcq_rows=$(docker exec eihelp-mysql mysql --default-character-set=utf8mb4 -uroot -peihelp -N eihelp \
  -e "SELECT COUNT(*) FROM low_confidence_questions WHERE conversation_id = ${conv_out};")
echo "low_confidence_questions rows for conv ${conv_out}: ${lcq_rows}"
if [ "${lcq_rows:-0}" -lt 1 ]; then
  echo "FAIL: expected >=1 row in low_confidence_questions for conv ${conv_out}" >&2
  exit 1
fi
docker exec eihelp-mysql mysql --default-character-set=utf8mb4 -uroot -peihelp eihelp \
  -e "SELECT id, conversation_id, source, LEFT(raw_question, 40) AS q, LEFT(reason, 60) AS reason FROM low_confidence_questions WHERE conversation_id = ${conv_out} ORDER BY id DESC LIMIT 3;"
echo "PASS: out-of-KB refusal + low_confidence_questions verified"

echo ""
echo "=== 3) SSE 流式包含 citations 扩展帧 (/api/chat) ==="
sse_out=$(curl -fsS -N -X POST "${BASE_URL}/api/chat" \
  -H "Content-Type: application/json" \
  -d "{\"user_id\":\"${USER_ID}-sse\",\"message\":\"满多少钱包邮，不满怎么收运费？\"}")
echo "$sse_out" | python3 -c '
import json, sys
raw = sys.stdin.read()
has_cits = False
for ln in raw.splitlines():
    if ln.startswith("data: ") and ln != "data: [DONE]":
        try:
            obj = json.loads(ln[6:])
            if obj.get("citations"):
                has_cits = True
                print("SSE citations frame count:", len(obj["citations"]), "first:", obj["citations"][0].get("section_path"))
        except Exception:
            pass
if not has_cits:
    sys.exit("FAIL: SSE stream did not emit citations extension frame")
print("PASS: SSE citations extension frame verified")
'
