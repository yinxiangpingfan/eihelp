package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/chat"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

// ChatHandler 把 chat.Service 的领域事件翻译成 OpenAI 兼容的 SSE 帧;
// 同时提供非流式的 /api/agent,给评估脚本、单测、curl 一眼看完整工具轨迹。
type ChatHandler struct {
	svc   *chat.Service
	model string
}

func NewChatHandler(svc *chat.Service, modelName string) *ChatHandler {
	return &ChatHandler{svc: svc, model: modelName}
}

// Handle 是 POST /api/chat。
//
// 错误契约:请求非法 → 400;会话不存在 → 404;DB 不可用 → 503(都在开流之前);
// 首个事件之前上游失败 → 502 JSON(还没开流);开流之后失败 → 错误帧 + [DONE]。
// 客户端断开时写帧会失败,直接返回并取消上游调用。
func (h *ChatHandler) Handle(c *gin.Context) {
	var req ChatRequest
	if !bindJSON(c, &req) {
		return
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()

	start := time.Now()
	conversationID, events, err := h.svc.Stream(ctx, req.UserID, req.ConversationID, req.Message)
	if err != nil {
		writeSyncError(c, err)
		return
	}

	first, ok := <-events
	if !ok {
		writeError(c, http.StatusBadGateway, ErrorTypeUpstream, "upstream_empty", "上游没有返回任何内容,请稍后重试")
		return
	}
	if first.Kind == chat.EventFailed {
		slog.Warn("chat 首事件前失败", "conversation", conversationID, "err", first.Err, "elapsed", time.Since(start))
		writeStartError(c, first.Err)
		return
	}

	w := NewSSEWriter(c.Writer, NewChunkID(), h.model)
	if err := w.Start(conversationID); err != nil {
		return
	}
	toolIndex := 0
	if err := forwardSSEEvent(w, conversationID, &toolIndex, first); err != nil {
		return
	}
	for ev := range events {
		if err := forwardSSEEvent(w, conversationID, &toolIndex, ev); err != nil {
			return
		}
	}
	slog.Info("chat HTTP 完成", "conversation", conversationID, "elapsed", time.Since(start))
}

func forwardSSEEvent(w *SSEWriter, conversationID int64, toolIndex *int, ev chat.Event) error {
	switch ev.Kind {
	case chat.EventReasoning:
		return w.Reasoning(ev.Text)
	case chat.EventContent:
		return w.Content(ev.Text)
	case chat.EventToolCall:
		i := *toolIndex
		*toolIndex++
		return w.ToolCall(i, ev.ToolCall.ID, ev.ToolCall.Name, ev.ToolCall.Arguments)
	case chat.EventToolStatus:
		return w.ToolStatus(ToolStatus{
			Name:       ev.Name,
			ToolCallID: ev.ToolCallID,
			Status:     ev.Status,
			ElapsedMs:  ev.Elapsed.Milliseconds(),
			Message:    ev.Message,
		})
	case chat.EventCitations:
		return w.Citations(toAPICitations(ev.Citations))
	case chat.EventActions:
		return w.Actions(toAPIActions(ev.Actions))
	case chat.EventInterrupt:
		if ev.Interrupt == nil {
			return nil
		}
		return w.Interrupt(toAPIInterrupt(ev.Interrupt, conversationID))
	case chat.EventDone:
		return w.Done(conversationID, toAPIUsage(ev.Usage))
	case chat.EventFailed:
		slog.Warn("chat 流中途失败", "conversation", conversationID, "err", ev.Err)
		if errors.Is(ev.Err, store.ErrDB) {
			return w.Fail("数据库暂时不可用,请稍后重试", ErrorTypeDatabase)
		}
		return w.Fail("上游模型中途出错,请稍后重试", ErrorTypeUpstream)
	default:
		return nil
	}
}

// HandleAgent 是 POST /api/agent:同一套编排,非流式,一次返回完整轨迹。
func (h *ChatHandler) HandleAgent(c *gin.Context) {
	var req ChatRequest
	if !bindJSON(c, &req) {
		return
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()

	conversationID, events, err := h.svc.Stream(ctx, req.UserID, req.ConversationID, req.Message)
	if err != nil {
		writeSyncError(c, err)
		return
	}
	resp := AgentResponse{ConversationID: conversationID, ToolCalls: []AgentToolCall{}, ToolResults: []AgentToolResult{}}
	var preamble, stepBuf strings.Builder
	var doneAnswer string
	for ev := range events {
		switch ev.Kind {
		case chat.EventFailed:
			writeStartError(c, ev.Err)
			return
		case chat.EventContent:
			stepBuf.WriteString(ev.Text)
		case chat.EventToolCall:
			if stepBuf.Len() > 0 {
				if preamble.Len() > 0 {
					preamble.WriteByte('\n')
				}
				preamble.WriteString(stepBuf.String())
				stepBuf.Reset()
			}
			resp.ToolCalls = append(resp.ToolCalls, AgentToolCall{ID: ev.ToolCall.ID, Name: ev.ToolCall.Name, Arguments: ev.ToolCall.Arguments})
		case chat.EventToolStatus:
			if ev.Status == "running" {
				continue
			}
			r := AgentToolResult{ToolCallID: ev.ToolCallID, Name: ev.Name, Status: ev.Status, ElapsedMs: ev.Elapsed.Milliseconds()}
			if ev.Status == "ok" {
				r.Result = ev.Output
			} else {
				r.Error = ev.Message
			}
			resp.ToolResults = append(resp.ToolResults, r)
		case chat.EventCitations:
			resp.Citations = toAPICitations(ev.Citations)
		case chat.EventActions:
			resp.SuggestedActions = toAPIActions(ev.Actions)
		case chat.EventInterrupt:
			if ev.Interrupt != nil {
				ip := toAPIInterrupt(ev.Interrupt, conversationID)
				resp.Interrupt = &ip
			}
		case chat.EventDone:
			resp.Usage = toAPIUsage(ev.Usage)
			resp.ResolvedQuery = ev.ResolvedQuery
			resp.Intent = ev.Intent
			resp.Route = ev.Route
			resp.Steps = ev.Steps
			resp.Trace = ev.Trace
			doneAnswer = ev.Answer
		}
	}
	resp.Preamble = strings.TrimSpace(preamble.String())
	if doneAnswer != "" {
		resp.Answer = doneAnswer
	} else {
		resp.Answer = stepBuf.String()
	}
	c.JSON(http.StatusOK, resp)
}

func toAPIUsage(u *chat.Usage) *Usage {
	if u == nil {
		return nil
	}
	return &Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.TotalTokens}
}

func toAPICitations(items []tools.Citation) []Citation {
	if len(items) == 0 {
		return nil
	}
	out := make([]Citation, len(items))
	for i, c := range items {
		out[i] = Citation{
			N:           c.N,
			ID:          c.ID,
			SectionPath: c.SectionPath,
			Question:    c.Question,
			Answer:      c.Answer,
			ContentType: c.ContentType,
		}
	}
	return out
}

func toAPIActions(items []chat.SuggestedAction) []SuggestedAction {
	if len(items) == 0 {
		return nil
	}
	out := make([]SuggestedAction, len(items))
	for i, a := range items {
		item := SuggestedAction{Type: a.Type}
		if a.Draft != nil {
			item.Draft = &ActionDraft{
				Description: a.Draft.Description,
				TicketType:  a.Draft.TicketType,
			}
		}
		if a.RefundDraft != nil {
			item.RefundDraft = &RefundActionDraft{
				OrderID: a.RefundDraft.OrderID,
				Reason:  a.RefundDraft.Reason,
				Reasons: slices.Clone(a.RefundDraft.Reasons),
			}
		}
		if len(a.Orders) > 0 {
			item.Orders = toAPIOrders(a.Orders)
		}
		out[i] = item
	}
	return out
}

func toAPIOrders(items []tools.OrderSummary) []OrderSummary {
	if len(items) == 0 {
		return nil
	}
	out := make([]OrderSummary, len(items))
	for i, o := range items {
		out[i] = OrderSummary{
			OrderID: o.OrderID,
			Product: o.Product,
			Status:  o.Status,
			Amount:  o.Amount,
		}
	}
	return out
}

func toAPIInterrupt(p *chat.InterruptPayload, fallbackConvID int64) InterruptPayload {
	cid := p.ConversationID
	if cid == 0 {
		cid = fallbackConvID
	}
	out := InterruptPayload{
		Kind:           p.Kind,
		InterruptID:    p.InterruptID,
		ConversationID: cid,
		Orders:         toAPIOrders(p.Orders),
	}
	if p.Preview != nil {
		out.Preview = &TicketPreview{
			TicketType:  p.Preview.TicketType,
			Description: p.Preview.Description,
		}
	}
	return out
}

// writeSyncError 把开流之前的服务错误翻译成状态码。
func writeSyncError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, chat.ErrEmptyUserID):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_user_id", err.Error())
	case errors.Is(err, chat.ErrInvalidUserID):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_user_id", err.Error())
	case errors.Is(err, chat.ErrEmptyMessage):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_message", err.Error())
	case errors.Is(err, chat.ErrConversationNotFound):
		writeError(c, http.StatusNotFound, ErrorTypeNotFound, "conversation_not_found", "会话不存在,请去掉 conversation_id 新建会话")
	case errors.Is(err, chat.ErrConversationBusy):
		writeError(c, http.StatusConflict, ErrorTypeInvalidRequest, "conversation_busy", err.Error())
	case errors.Is(err, store.ErrDB):
		writeError(c, http.StatusServiceUnavailable, ErrorTypeDatabase, "database_unavailable", "数据库暂时不可用,请稍后重试")
	default:
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "", "内部错误")
	}
}

// writeStartError 处理"还没开流就失败"的第一事件。
func writeStartError(c *gin.Context, err error) {
	if errors.Is(err, chat.ErrConversationBusy) {
		writeError(c, http.StatusConflict, ErrorTypeInvalidRequest, "conversation_busy", err.Error())
		return
	}
	if errors.Is(err, store.ErrDB) {
		writeError(c, http.StatusServiceUnavailable, ErrorTypeDatabase, "database_unavailable", "数据库暂时不可用,请稍后重试")
		return
	}
	writeError(c, http.StatusBadGateway, ErrorTypeUpstream, "upstream_unavailable", "上游模型暂时不可用,请稍后重试")
}
