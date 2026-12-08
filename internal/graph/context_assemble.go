package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/session"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// AddMessages 是 ConversationState.Messages 的纯追加归约器(等效 LangGraph add_messages):
// 仅并入对话事实消息(过滤 System 与 turn_ctx 哨兵),返回新切片,不修改原切片。
func AddMessages(existing, incoming []*schema.Message) []*schema.Message {
	if len(incoming) == 0 {
		return existing
	}
	out := make([]*schema.Message, len(existing), len(existing)+len(incoming))
	copy(out, existing)
	for _, m := range incoming {
		if m == nil || m.Role == schema.System || session.IsTurnContext(m) {
			continue
		}
		out = append(out, session.CloneMessage(m))
	}
	return out
}

// addMessagesPostHandler 作为 Eino compose.WithStatePostHandler 挂在产出消息的节点上:
// 各节点只管在 TurnSignal.NewMessages 里吐新增消息,框架在此加锁自动按顺序并入 State.Messages。
func addMessagesPostHandler(_ context.Context, out *TurnSignal, s *ConversationState) (*TurnSignal, error) {
	if out == nil || len(out.NewMessages) == 0 {
		return out, nil
	}
	s.Messages = AddMessages(s.Messages, out.NewMessages)
	return &TurnSignal{Seq: out.Seq}, nil
}

func cloneMessages(msgs []*schema.Message) []*schema.Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]*schema.Message, 0, len(msgs))
	for _, m := range msgs {
		if m != nil {
			out = append(out, session.CloneMessage(m))
		}
	}
	return out
}

// stripReasoningForPersist 清理跨轮持久化的思考链内容,避免推理模型历史思考文本膨胀 checkpoint、
// 逃逸 token 预算或在禁止历史 reasoning_content 的上游触发 400。
func stripReasoningForPersist(msgs []*schema.Message) []*schema.Message {
	out := cloneMessages(msgs)
	for _, m := range out {
		if m != nil {
			m.ReasoningContent = ""
		}
	}
	return out
}

// buildHistoryText 生成 coref 与 classify_intent 共用的历史文本:
// 摘要行(若存在) + 滑窗内最近 maxMsgs 条对话原文(跳过 tool 与纯 tool_calls 行)。
func buildHistoryText(
	msgs []*schema.Message,
	summary string,
	summaryUpto, layer1From int64,
	windowBudget int,
	l2Opts session.Layer2Options,
	excludeLastUser bool,
	maxMsgs int,
) string {
	if maxMsgs <= 0 {
		maxMsgs = 6
	}
	window := session.BuildWindow(msgs, summaryUpto, layer1From, windowBudget, l2Opts)
	if excludeLastUser && len(window) > 0 && window[len(window)-1].Role == schema.User {
		window = window[:len(window)-1]
	}

	dialogLines := make([]string, 0, len(window))
	for _, m := range window {
		if m == nil || (m.Role != schema.User && m.Role != schema.Assistant) {
			continue
		}
		text := strings.TrimSpace(m.Content)
		if text == "" {
			continue
		}
		role := "用户"
		if m.Role == schema.Assistant {
			role = "客服"
		}
		dialogLines = append(dialogLines, role+": "+text)
	}
	if len(dialogLines) > maxMsgs {
		dialogLines = dialogLines[len(dialogLines)-maxMsgs:]
	}
	body := strings.Join(dialogLines, "\n")
	head := session.SummaryLine(summary)
	if head != "" && body != "" {
		return head + "\n" + body
	}
	if head != "" {
		return head
	}
	return body
}

// logHistoryContext 每轮 resolve_reference 必打(含闲聊/兜底等不进 Agent 的路由),
// 便于 grep history_ctx 直接核查 coref 与意图识别看到的摘要行与滑窗。
func logHistoryContext(convID int64, historyText string) {
	body := strings.TrimSpace(historyText)
	if body == "" {
		body = "(无历史)"
	}
	slog.Info("history_ctx",
		"conv", convID,
		"history", body,
	)
}

// buildTurnContext 拼装本轮才有的可变材料(摘要投影 + 检索证据 + 退款判定指令与订单数据)。
// 绝不写进 SystemMessage,也不写回 State.Messages,只在调模型前现拼。
func buildTurnContext(s *ConversationState) string {
	var parts []string
	if sb := session.SummaryBlock(s.Summary); sb != "" {
		parts = append(parts, sb)
	}
	if s.Evidence != "" {
		parts = append(parts, strings.TrimSpace(knowledgeHint)+"\n"+s.Evidence)
	} else if s.Route == RouteRefundFlow {
		parts = append(parts, strings.TrimSpace(noPolicyEvidenceHint))
	}
	if s.Route == RouteRefundFlow && s.OrderData != nil {
		orderJSON := "{}"
		if b, err := json.Marshal(s.OrderData); err == nil {
			orderJSON = string(b)
		}
		parts = append(parts, fmt.Sprintf("%s\n当前日期：%s\n%s",
			strings.TrimSpace(refundJudgeHint),
			time.Now().Format("2006-01-02"),
			orderJSON,
		))
	}
	return strings.Join(parts, "\n\n")
}

// insertTurnContextAfterLastUser 把本轮材料插在滑窗里最后一条用户消息之后(而非列表末尾):
// 让 ReAct 多步循环中第 2 步 [Sys, ..., 问, 材料, AI, Tool] 完整包含第 1 步 [Sys, ..., 问, 材料] 作为精确前缀。
func insertTurnContextAfterLastUser(window []*schema.Message, turnCtx string) []*schema.Message {
	ctxMsg := session.MarkTurnContext(schema.UserMessage(turnCtx))
	for i := len(window) - 1; i >= 0; i-- {
		if window[i] != nil && window[i].Role == schema.User && !session.IsTurnContext(window[i]) {
			out := make([]*schema.Message, 0, len(window)+1)
			out = append(out, window[:i+1]...)
			out = append(out, ctxMsg)
			out = append(out, window[i+1:]...)
			return out
		}
	}
	out := make([]*schema.Message, 0, len(window)+1)
	out = append(out, window...)
	out = append(out, ctxMsg)
	return out
}

// assembleAgentMessages 按 ch07 固定顺序现拼发给主力 Agent 的消息列表:
//  1. 唯一一条静态 SystemMessage(人设 + 红线,每轮逐字节不变,保住前缀缓存);
//  2. 历史滑窗(仅对本轮之前的历史按双锚点切三层并用 WindowBudget 裁剪) + 本轮原文/ReAct 工具消息(归 TurnPeakTokens 管,不与历史预算重复扣减);
//  3. 早期梗概与本轮材料合成一条 User 消息(带 turn_ctx 哨兵),插在最后一条用户消息之后。
//
// 把「历史滑窗」与「本轮 ReAct 步」分开预算的关键价值:ReAct 第 2 步工具返回再长也不会挤掉最老的历史轮,
// 第 2 步消息列表严格以第 1 步完整列表为逐字节前缀,轮内 KV 缓存完整命中。
func assembleAgentMessages(
	s *ConversationState,
	windowBudget int,
	l2Opts session.Layer2Options,
	stripTrailingToolCall bool,
	extraNudge string,
) []*schema.Message {
	base := s.Messages
	if stripTrailingToolCall && len(base) > 0 {
		last := base[len(base)-1]
		if last != nil && last.Role == schema.Assistant && len(last.ToolCalls) > 0 {
			base = base[:len(base)-1]
		}
	}

	lastUserIdx := -1
	for i := len(base) - 1; i >= 0; i-- {
		if base[i] != nil && base[i].Role == schema.User {
			lastUserIdx = i
			break
		}
	}

	var window []*schema.Message
	if lastUserIdx > 0 {
		prior := session.BuildWindow(base[:lastUserIdx], s.SummaryUptoMsgID, s.Layer1FromMsgID, windowBudget, l2Opts)
		window = make([]*schema.Message, 0, len(prior)+len(base)-lastUserIdx)
		window = append(window, prior...)
		for _, m := range base[lastUserIdx:] {
			if m != nil {
				window = append(window, session.CloneMessage(m))
			}
		}
	} else if lastUserIdx == 0 {
		window = cloneMessages(base)
	} else {
		window = session.BuildWindow(base, s.SummaryUptoMsgID, s.Layer1FromMsgID, windowBudget, l2Opts)
	}

	if turnCtx := buildTurnContext(s); turnCtx != "" {
		window = insertTurnContextAfterLastUser(window, turnCtx)
	}
	if strings.TrimSpace(extraNudge) != "" {
		window = append(window, session.MarkTurnContext(schema.UserMessage(strings.TrimSpace(extraNudge))))
	}

	out := make([]*schema.Message, 0, len(window)+1)
	if strings.TrimSpace(s.SystemPrompt) != "" {
		out = append(out, schema.SystemMessage(s.SystemPrompt))
	}
	out = append(out, window...)
	return out
}

// logModelContext 在主力 Agent 每次调模型前把实际发出的上下文打进日志(log/app.log):
// 摘要打全文,滑窗逐条打角色与前 40 字(把 turn_ctx 哨兵摘出单独计数,防止滑窗条数虚增),附统一口径 tokens 估算。
func logModelContext(convID int64, step int, summary string, assembled []*schema.Message) {
	var turnCtxRunes int
	var lines []string
	winCount := 0
	for _, m := range assembled {
		if m == nil || m.Role == schema.System {
			continue
		}
		if session.IsTurnContext(m) {
			turnCtxRunes += len([]rune(m.Content))
			continue
		}
		winCount++
		preview := truncatePreview(m.Content, 40)
		if len(m.ToolCalls) > 0 && preview == "" {
			preview = fmt.Sprintf("[tool_calls:%d]", len(m.ToolCalls))
		}
		lines = append(lines, fmt.Sprintf("[%s] %q", m.Role, preview))
	}
	sumText := strings.TrimSpace(summary)
	if sumText == "" {
		sumText = "(无)"
	}
	turnCtxDesc := "无"
	if turnCtxRunes > 0 {
		turnCtxDesc = fmt.Sprintf("%d字", turnCtxRunes)
	}
	slog.Info("model_ctx",
		"conv", convID,
		"step", step,
		"summary", sumText,
		"window_msgs", winCount,
		"turn_ctx", turnCtxDesc,
		"tokens_est", session.EstimateMessagesTokens(assembled),
		"window", strings.Join(lines, " | "),
	)
}

func truncatePreview(s string, maxRunes int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

// reconstructMessagesFromRows 把 MySQL messages 表全量行(含 tool_calls / tool)还原为带 db-<id> 锚点的消息列表,
// 用于老会话尚无 graph_checkpoints(state:conv:<id>) 时的冷启动回退。
func reconstructMessagesFromRows(rows []*store.Message, excludeMsgID int64) []*schema.Message {
	out := make([]*schema.Message, 0, len(rows))
	for _, r := range rows {
		if r == nil || (excludeMsgID > 0 && r.ID == excludeMsgID) {
			continue
		}
		switch r.Role {
		case store.RoleUser:
			out = append(out, session.AttachDBMsgID(schema.UserMessage(r.Content), r.ID))
		case store.RoleAssistant:
			var tcs []schema.ToolCall
			if r.ToolCalls != nil && strings.TrimSpace(*r.ToolCalls) != "" {
				_ = json.Unmarshal([]byte(*r.ToolCalls), &tcs)
			}
			if strings.TrimSpace(r.Content) == "" && len(tcs) == 0 {
				continue
			}
			out = append(out, schema.AssistantMessage(r.Content, tcs))
		case store.RoleTool:
			out = append(out, schema.ToolMessage(r.Content, r.ToolCallID))
		}
	}
	return out
}
