package session

import (
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestEstimateTokens(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"abc", 1},      // 3 个拉丁字符 → 向上取整 1
		{"abcd", 1},     // 4 → 1
		{"abcdefgh", 2}, // 8 → 2
		{"你好", 2},       // 中日韩 1 字 1 token
		{"你好世界", 4},     //
		{"你好abc", 3},    // 混排:2 + 1
		{"a b,c!", 2},   // 标点、空格算拉丁
		{"カタカナ", 4},     // 日文假名
		{"한국어", 3},      // 谚文
		{"，。！", 3},      // 全角标点按 1 字 1 token
	}
	for _, tc := range cases {
		if got := EstimateTokens(tc.in); got != tc.want {
			t.Errorf("EstimateTokens(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestEstimateMessageTokensAddsOverhead(t *testing.T) {
	if got := EstimateMessageTokens(schema.UserMessage("你好世界")); got != 4+messageOverhead {
		t.Errorf("got %d, want %d", got, 4+messageOverhead)
	}
}

func u(c string) *schema.Message { return schema.UserMessage(c) }
func a(c string) *schema.Message { return schema.AssistantMessage(c, nil) }

// 用 10 token 一条的消息便于算预算(内容 6 个中文字 + 4 开销)
func msg10(role schema.RoleType) *schema.Message {
	content := "一二三四五六"
	m := &schema.Message{Role: role, Content: content}
	if EstimateMessageTokens(m) != 10 {
		panic("test helper: expected 10 tokens")
	}
	return m
}

func ids(msgs []*schema.Message) string {
	s := ""
	for _, m := range msgs {
		s += string(m.Role[0]) + "(" + m.Content + ") "
	}
	return s
}

func TestTrimHistory(t *testing.T) {
	u1, a1 := msg10(schema.User), msg10(schema.Assistant)
	u2, a2 := msg10(schema.User), msg10(schema.Assistant)
	u3 := msg10(schema.User)
	huge := u("这是一条特别特别特别长的用户消息,它自己就超过了预算,哪怕如此也必须保留,因为它是本轮要回答的那条")

	cases := []struct {
		name   string
		in     []*schema.Message
		budget int
		want   []*schema.Message
	}{
		{"empty", nil, 100, nil},
		{"budget covers everything", []*schema.Message{u1, a1, u2, a2, u3}, 1000, []*schema.Message{u1, a1, u2, a2, u3}},
		{"cuts to whole turns from the newest", []*schema.Message{u1, a1, u2, a2, u3}, 30, []*schema.Message{u2, a2, u3}},
		{"window never starts with assistant", []*schema.Message{u1, a1, u2, a2, u3}, 25, []*schema.Message{u3}},
		{"history that starts with assistant is trimmed at first user", []*schema.Message{a1, u1, a2, u2}, 1000, []*schema.Message{u1, a2, u2}},
		{"latest user message always kept even if over budget", []*schema.Message{u1, a1, huge}, 20, []*schema.Message{huge}},
		{"zero budget keeps only latest", []*schema.Message{u1, a1, u2}, 0, []*schema.Message{u2}},
		{"exact fit at a pair boundary keeps the whole turn", []*schema.Message{u1, a1, u2}, 30, []*schema.Message{u1, a1, u2}},
		{"latest turn kept intact even when ending with assistant", []*schema.Message{u1, a1}, 5, []*schema.Message{u1, a1}},
		{"assistant-only defensive fallback still keeps it", []*schema.Message{a1}, 5, []*schema.Message{a1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TrimHistory(tc.in, tc.budget)
			if len(got) != len(tc.want) {
				t.Fatalf("got %s(%d), want %s(%d)", ids(got), len(got), ids(tc.want), len(tc.want))
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %s, want %s", ids(got), ids(tc.want))
				}
			}
		})
	}
}
