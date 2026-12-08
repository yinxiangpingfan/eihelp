package session

import (
	"math"
	"unicode"

	"github.com/cloudwego/eino/schema"
)

// messageOverhead 是每条消息 role 标记、分隔符之类的固定开销,粗估即可。
const messageOverhead = 4

// isCJK 判定按 1 字 1 token 计的字符:汉字、假名、谚文、CJK 标点、全角形、CJK 兼容区。
// 其余(拉丁字母、数字、半角标点、空格)按 4 字符 1 token 计。
func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) ||
		(r >= 0x3000 && r <= 0x303F) || // CJK 标点
		(r >= 0xFF00 && r <= 0xFFEF) || // 全角形
		(r >= 0xF900 && r <= 0xFAFF) // CJK 兼容表意文字
}

// EstimateTokens 用字符启发式估算一段文本的 token 数。
// 不引 tiktoken:零依赖、无首次下载,精度足够做预算;真正的用量以上游返回的 usage 为准。
func EstimateTokens(s string) int {
	cjk, other := 0, 0
	for _, r := range s {
		if isCJK(r) {
			cjk++
		} else {
			other++
		}
	}
	return cjk + int(math.Ceil(float64(other)/4))
}

// EstimateMessageTokens 估算一条消息占用:正文 + 工具调用参数 + 工具名 + 固定开销。
// 全项目裁剪、分层结算、预算判断与日志统计统一收口到这一个入口,口径全局一致。
func EstimateMessageTokens(m *schema.Message) int {
	if m == nil {
		return 0
	}
	total := EstimateTokens(m.Content) + messageOverhead
	if m.ToolName != "" {
		total += EstimateTokens(m.ToolName)
	}
	for _, tc := range m.ToolCalls {
		total += EstimateTokens(tc.Function.Name) + EstimateTokens(tc.Function.Arguments) + 4
	}
	return total
}

// EstimateMessagesTokens 估算消息列表总 token 数。
func EstimateMessagesTokens(msgs []*schema.Message) int {
	total := 0
	for _, m := range msgs {
		total += EstimateMessageTokens(m)
	}
	return total
}
