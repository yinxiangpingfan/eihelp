package session

import "github.com/cloudwego/eino/schema"

// TrimHistory 返回发给模型的历史窗口。
//
// 规则:从最新往旧保留完整轮次,累计估算 token 不超过 budget;超预算的旧消息直接丢弃,不摘要。
// 窗口第一条必须是 user(不能以半轮开头);最新一条永远保留,哪怕它自己就超预算——
// 它是本轮要回答的消息,丢了模型就没法答。System Prompt 不在这里,不计入预算。
func TrimHistory(msgs []*schema.Message, budget int) []*schema.Message {
	if len(msgs) == 0 {
		return nil
	}
	start := len(msgs) - 1
	total := EstimateMessageTokens(msgs[start])
	for start > 0 {
		cost := EstimateMessageTokens(msgs[start-1])
		if total+cost > budget {
			break
		}
		start--
		total += cost
	}
	// 窗口若以 assistant 开头,往后推到第一条 user;最新那条无论如何保留。
	for start < len(msgs)-1 && msgs[start].Role != schema.User {
		start++
	}
	return msgs[start:]
}
