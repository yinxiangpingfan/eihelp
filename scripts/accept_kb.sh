#!/usr/bin/env bash
set -euo pipefail

base="${BASE_URL:-http://127.0.0.1:8080}"
user="kb-accept-$(date +%s)"
ask() {
  curl --fail --silent --show-error --max-time 90 "$base/api/agent" \
    -H 'Content-Type: application/json' \
    -d "$(jq -nc --arg u "$user" --arg q "$1" '{user_id:$u,message:$q}')"
}
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
answer_check="$script_dir/kb_shipping_answer.jq"
# Verify the checker accepts the reference and rejects each reversed rule.
check_answer() {
  jq -nc --arg answer "$1" '{answer:$answer}' | jq -e -f "$answer_check" >/dev/null
}
check_answer '满99元包邮，未满99元收取6元。偏远地区另加12元附加费，不参与包邮。'
check_answer '单笔实付满 99 元包邮,未满收取 6 元基础运费。偏远地区加收 12 元附加运费,该附加运费不参与包邮,需单独支付。'
for incorrect in \
  '满99元不包邮，未满99元收取6元。偏远地区另加12元附加费，不参与包邮。' \
  '满99元包邮，未满99元不收取6元。偏远地区另加12元附加费，不参与包邮。' \
  '满99元包邮，未满99元收取6元。偏远地区不另加12元附加费，不参与包邮。' \
  '满99元包邮，未满99元收取6元。偏远地区另加12元附加费，附加费参与包邮。'; do
  if check_answer "$incorrect"; then
    printf '失败：运费断言接受了反向政策：%s\n' "$incorrect" >&2
    exit 1
  fi
done
check_shipping() {
  local reply
  reply=$(ask "$1")
  jq -e '
    any(.tool_results[]?; .name == "query_faq" and .status == "ok" and (
      .result | fromjson | .found and any(.results[]?;
        .question == "运费与包邮" and (.answer | test("99 元包邮.*6 元基础运费")) and
        (.answer | test("12 元附加运费.*不参与包邮"; "s"))))
    )' <<< "$reply" >/dev/null
  if ! jq -e -f "$answer_check" <<< "$reply" >/dev/null; then
    printf '失败：客服未正确说明运费规则：%s\n' "$1" >&2
    jq -r '.answer' <<< "$reply" >&2
    exit 1
  fi
  printf '通过：%s\n' "$1"
}
check_shipping '邮费是多少'
# This paraphrase explicitly asks for both kinds of charge.
check_shipping '寄件费一般收多少，寄到偏远地区怎么算？'
if ! ask '请查一下你们平台购买小提琴的专属售后保修政策' | jq -e '
  any(.tool_results[]?; .name == "query_faq" and .status == "ok") and
  (.answer | test("(没有|未查到|没查到|未找到|没找到|暂无|未查询到|没有查到|没有找到).{0,45}(专属|专门|针对|明确)|小提琴.{0,25}(暂无|没有|未查到|没查到|未找到|没有查到)"))' >/dev/null; then
  printf '失败：客服把相近资料当成了专属条款，或没有成功调用 FAQ\n' >&2
  exit 1
fi
printf '通过：内容相近时，客服明确说明未查到小提琴专属条款\n'
# Go directly through the configured retriever for the low-score case. The
# customer model may appropriately decline to call any tool for this topic.
go run ./cmd/kb search -use-threshold '关于月球背面的陨石，知识库里有什么说明' | jq -e 'length == 0' >/dev/null
printf '通过：相似度不足时不返回证据\n'
status=$(curl --silent --show-error --max-time 10 --output /dev/null --write-out '%{http_code}' "$base/api/qa")
[ "$status" = 404 ]
printf '通过：客服端口不提供审核 API\n'
