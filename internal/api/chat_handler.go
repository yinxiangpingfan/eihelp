package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/chat"
	"github.com/yinxiangpingfan/eihelp/internal/store"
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
	if err := h.forward(w, conversationID, &toolIndex, first); err != nil {
		return
	}
	for ev := range events {
		if err := h.forward(w, conversationID, &toolIndex, ev); err != nil {
			return
		}
	}
	slog.Info("chat HTTP 完成", "conversation", conversationID, "elapsed", time.Since(start))
}

func (h *ChatHandler) forward(w *SSEWriter, conversationID int64, toolIndex *int, ev chat.Event) error {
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
	conversationID, events, err := h.svc.Stream(c.Request.Context(), req.UserID, req.ConversationID, req.Message)
	if err != nil {
		writeSyncError(c, err)
		return
	}
	resp := AgentResponse{ConversationID: conversationID, ToolCalls: []AgentToolCall{}, ToolResults: []AgentToolResult{}}
	var preamble, answer strings.Builder
	inTools := false
	for ev := range events {
		switch ev.Kind {
		case chat.EventFailed:
			writeStartError(c, ev.Err)
			return
		case chat.EventContent:
			if inTools {
				answer.WriteString(ev.Text)
			} else {
				preamble.WriteString(ev.Text)
			}
		case chat.EventToolCall:
			inTools = true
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
		case chat.EventDone:
			resp.Usage = toAPIUsage(ev.Usage)
		}
	}
	if inTools {
		resp.Preamble, resp.Answer = preamble.String(), answer.String()
	} else {
		resp.Answer = preamble.String()
	}
	c.JSON(http.StatusOK, resp)
}

func toAPIUsage(u *chat.Usage) *Usage {
	if u == nil {
		return nil
	}
	return &Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.TotalTokens}
}

// writeSyncError 把开流之前的服务错误翻译成状态码。
func writeSyncError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, chat.ErrEmptyUserID):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_user_id", err.Error())
	case errors.Is(err, chat.ErrEmptyMessage):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_message", err.Error())
	case errors.Is(err, chat.ErrConversationNotFound):
		writeError(c, http.StatusNotFound, ErrorTypeNotFound, "conversation_not_found", "会话不存在,请去掉 conversation_id 新建会话")
	case errors.Is(err, store.ErrDB):
		writeError(c, http.StatusServiceUnavailable, ErrorTypeDatabase, "database_unavailable", "数据库暂时不可用,请稍后重试")
	default:
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "", "内部错误")
	}
}

// writeStartError 处理"还没开流就失败"的第一事件。
func writeStartError(c *gin.Context, err error) {
	if errors.Is(err, store.ErrDB) {
		writeError(c, http.StatusServiceUnavailable, ErrorTypeDatabase, "database_unavailable", "数据库暂时不可用,请稍后重试")
		return
	}
	writeError(c, http.StatusBadGateway, ErrorTypeUpstream, "upstream_unavailable", "上游模型暂时不可用,请稍后重试")
}
