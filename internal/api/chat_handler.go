package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/chat"
)

// ChatHandler 把 chat.Service 的领域事件翻译成 OpenAI 兼容的 SSE 帧。
type ChatHandler struct {
	svc   *chat.Service
	model string
}

func NewChatHandler(svc *chat.Service, modelName string) *ChatHandler {
	return &ChatHandler{svc: svc, model: modelName}
}

// Handle 是 POST /api/chat。
//
// 错误契约:请求非法 → 400 JSON;首个事件之前上游失败 → 502 JSON(还没开流,可以回普通响应);
// 开流之后失败 → 错误帧 + [DONE]。客户端断开时写帧会失败,直接返回并取消上游调用。
func (h *ChatHandler) Handle(c *gin.Context) {
	var req ChatRequest
	if !bindJSON(c, &req) {
		return
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()

	start := time.Now()
	sessionID, events, err := h.svc.Stream(ctx, req.SessionID, req.Message)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_message", err.Error())
		return
	}

	first, ok := <-events
	if !ok {
		writeError(c, http.StatusBadGateway, ErrorTypeUpstream, "upstream_empty", "上游没有返回任何内容,请稍后重试")
		return
	}
	if first.Kind == chat.EventFailed {
		slog.Warn("chat 首事件前失败", "session", sessionID, "err", first.Err, "elapsed", time.Since(start))
		writeError(c, http.StatusBadGateway, ErrorTypeUpstream, "upstream_unavailable", "上游模型暂时不可用,请稍后重试")
		return
	}

	w := NewSSEWriter(c.Writer, NewChunkID(), h.model)
	if err := w.Start(sessionID); err != nil {
		return
	}
	if err := h.forward(w, sessionID, first); err != nil {
		return
	}
	for ev := range events {
		if err := h.forward(w, sessionID, ev); err != nil {
			return
		}
	}
	slog.Info("chat 完成", "session", sessionID, "elapsed", time.Since(start))
}

func (h *ChatHandler) forward(w *SSEWriter, sessionID string, ev chat.Event) error {
	switch ev.Kind {
	case chat.EventReasoning:
		return w.Reasoning(ev.Text)
	case chat.EventContent:
		return w.Content(ev.Text)
	case chat.EventDone:
		return w.Done(sessionID, toAPIUsage(ev.Usage))
	case chat.EventFailed:
		slog.Warn("chat 流中途失败", "session", sessionID, "err", ev.Err)
		return w.Fail("上游模型中途出错,请稍后重试", ErrorTypeUpstream)
	default:
		return nil
	}
}

func toAPIUsage(u *chat.Usage) *Usage {
	if u == nil {
		return nil
	}
	return &Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.TotalTokens}
}
