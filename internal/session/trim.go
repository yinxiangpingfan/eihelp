package session

import "github.com/cloudwego/eino/schema"

// TrimHistory 返回发给模型的历史窗口。
//
// 规则:按原子轮次组(每组从 User 起,包含该轮全部 Assistant / ToolCalls / Tool 消息)从最新往旧保留,
// 累计估算 token 不超过 budget;超预算的最老整轮丢弃,绝不会在 Assistant(ToolCalls) 与 Tool 之间拦腰截断
// 导致上游 400(role 'tool' must follow 'tool_calls')。最新一组永远保留,哪怕它自己就超预算。
func TrimHistory(msgs []*schema.Message, budget int) []*schema.Message {
	// 过滤 nil 并按 User 边界切成原子轮次组。
	clean := make([]*schema.Message, 0, len(msgs))
	for _, m := range msgs {
		if m != nil {
			clean = append(clean, m)
		}
	}
	if len(clean) == 0 {
		return nil
	}

	type group struct {
		start, end int
		tokens     int
	}
	var groups []group
	i := 0
	// 跳过开头的非 User 孤立消息(除非整段都没有 User)
	firstUser := -1
	for idx, m := range clean {
		if m.Role == schema.User {
			firstUser = idx
			break
		}
	}
	if firstUser < 0 {
		// 防御性退化:整段不含 User 时仅保留最后一条非 Tool 消息(或最后一条)。
		for idx := len(clean) - 1; idx >= 0; idx-- {
			if clean[idx].Role != schema.Tool {
				return clean[idx : idx+1]
			}
		}
		return clean[len(clean)-1:]
	}
	i = firstUser
	for i < len(clean) {
		start := i
		i++
		for i < len(clean) && clean[i].Role != schema.User {
			i++
		}
		groups = append(groups, group{
			start:  start,
			end:    i,
			tokens: EstimateMessagesTokens(clean[start:i]),
		})
	}
	if len(groups) == 0 {
		return nil
	}

	keepFrom := len(groups) - 1
	total := groups[keepFrom].tokens
	for keepFrom > 0 {
		cost := groups[keepFrom-1].tokens
		if total+cost > budget {
			break
		}
		keepFrom--
		total += cost
	}
	return clean[groups[keepFrom].start:]
}
