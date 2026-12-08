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
	"github.com/yinxiangpingfan/eihelp/internal/graph"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

// ActionsHandler 处理前端独立动作与中断续跑请求(建工单 / 提交退款单 / 订单选择器续跑)。
type ActionsHandler struct {
	repo  *store.Repo
	now   func() time.Time
	chat  *chat.Service
	model string
}

func NewActionsHandler(repo *store.Repo, now func() time.Time) *ActionsHandler {
	if now == nil {
		now = time.Now
	}
	return &ActionsHandler{repo: repo, now: now}
}

// WithChat 绑定对话服务与模型名,启用 POST /api/actions/resume SSE 中断续跑。
func (h *ActionsHandler) WithChat(svc *chat.Service, modelName string) *ActionsHandler {
	h.chat = svc
	h.model = modelName
	return h
}

// CreateTicket 是 POST /api/actions/create-ticket:只有用户在前端显式点击「建工单」确认后才写 tickets 表。
func (h *ActionsHandler) CreateTicket(c *gin.Context) {
	var req CreateTicketRequest
	if !bindJSON(c, &req) {
		return
	}
	uid := strings.TrimSpace(req.UserID)
	if uid == "" {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_user_id", "user_id 不能为空")
		return
	}
	out, err := tools.CreateTicketDirect(c.Request.Context(), h.repo, h.now, req.ConversationID, uid, tools.TicketInput{
		Description: req.Description,
		TicketType:  req.TicketType,
	})
	if err != nil {
		writeActionTicketError(c, req.ConversationID, "建工单", err)
		return
	}
	slog.Info("前端建工单成功", "conversation", out.ConversationID, "ticket_no", out.TicketNo, "type", out.TicketType)
	c.JSON(http.StatusOK, CreateTicketResponse{
		TicketNo:       out.TicketNo,
		Status:         out.Status,
		TicketType:     out.TicketType,
		ConversationID: out.ConversationID,
		Message:        out.Message,
	})
}

// CreateRefund 是 POST /api/actions/create-refund:前端退款表单提交,校验固定 5 类原因与订单归属后写入 tickets(ticket_type='退款')。
func (h *ActionsHandler) CreateRefund(c *gin.Context) {
	var req CreateRefundRequest
	if !bindJSON(c, &req) {
		return
	}
	uid := strings.TrimSpace(req.UserID)
	if uid == "" {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_user_id", "user_id 不能为空")
		return
	}
	out, err := tools.CreateRefundDirect(c.Request.Context(), h.repo, h.now, req.ConversationID, uid, tools.RefundInput{
		OrderID: req.OrderID,
		Reason:  req.Reason,
	})
	if err != nil {
		writeActionTicketError(c, req.ConversationID, "提交退款单", err)
		return
	}
	slog.Info("前端提交退款单成功", "conversation", out.ConversationID, "ticket_no", out.TicketNo, "order_id", out.OrderID, "reason", out.Reason)
	c.JSON(http.StatusOK, CreateRefundResponse{
		TicketNo:       out.TicketNo,
		Status:         out.Status,
		TicketType:     out.TicketType,
		ConversationID: out.ConversationID,
		OrderID:        out.OrderID,
		Reason:         out.Reason,
		Message:        out.Message,
	})
}

// Resume 是 POST /api/actions/resume:支持订单选择器点选回填 order_id 与工单预览卡片回传 confirmed,
// 返回与 /api/chat 完全同构的 SSE 流。
func (h *ActionsHandler) Resume(c *gin.Context) {
	if h.chat == nil {
		writeError(c, http.StatusServiceUnavailable, ErrorTypeInternal, "resume_unavailable", "续跑服务未配置")
		return
	}
	var req ResumeRequest
	if !bindJSON(c, &req) {
		return
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()

	start := time.Now()
	events, err := h.chat.ResumeWithInput(ctx, req.UserID, req.ConversationID, graph.ResumeInput{
		OrderID:   req.OrderID,
		Confirmed: req.Confirmed,
	}, req.InterruptID)
	if err != nil {
		writeResumeSyncError(c, err)
		return
	}

	first, ok := <-events
	if !ok {
		writeError(c, http.StatusBadGateway, ErrorTypeUpstream, "upstream_empty", "续跑未返回任何事件,请稍后重试")
		return
	}
	if first.Kind == chat.EventFailed {
		slog.Warn("resume 首事件前失败", "conversation", req.ConversationID, "err", first.Err, "elapsed", time.Since(start))
		writeResumeStartError(c, first.Err)
		return
	}

	w := NewSSEWriter(c.Writer, NewChunkID(), h.model)
	if err := w.Start(req.ConversationID); err != nil {
		return
	}
	toolIndex := 0
	if err := forwardSSEEvent(w, req.ConversationID, &toolIndex, first); err != nil {
		return
	}
	for ev := range events {
		if err := forwardSSEEvent(w, req.ConversationID, &toolIndex, ev); err != nil {
			return
		}
	}
	slog.Info("resume HTTP 完成", "conversation", req.ConversationID, "order_id", req.OrderID, "confirmed", req.Confirmed, "elapsed", time.Since(start))
}

func writeActionTicketError(c *gin.Context, convID int64, op string, err error) {
	switch {
	case errors.Is(err, tools.ErrInvalidTicketInput):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_ticket_input", err.Error())
	case errors.Is(err, tools.ErrTicketForbidden), errors.Is(err, tools.ErrOrderNotOwned):
		writeError(c, http.StatusForbidden, ErrorTypeInvalidRequest, "forbidden", err.Error())
	case errors.Is(err, tools.ErrTicketConvNotFound):
		writeError(c, http.StatusNotFound, ErrorTypeNotFound, "conversation_not_found", err.Error())
	case errors.Is(err, store.ErrDB):
		slog.Warn(op+"写库失败", "conversation", convID, "err", err)
		writeError(c, http.StatusServiceUnavailable, ErrorTypeDatabase, "database_unavailable", "工单系统暂时不可用,请稍后重试")
	default:
		slog.Warn(op+"失败", "conversation", convID, "err", err)
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "ticket_create_failed", op+"失败,请稍后重试")
	}
}

func writeResumeSyncError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, chat.ErrEmptyUserID):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_user_id", err.Error())
	case errors.Is(err, chat.ErrInvalidUserID):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_user_id", err.Error())
	case errors.Is(err, chat.ErrEmptyOrderID):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_order_id", err.Error())
	case errors.Is(err, chat.ErrEmptyResumePayload):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_resume_payload", err.Error())
	case errors.Is(err, chat.ErrConversationNotFound):
		writeError(c, http.StatusNotFound, ErrorTypeNotFound, "conversation_not_found", "会话不存在")
	case errors.Is(err, chat.ErrInterruptForbidden):
		writeError(c, http.StatusForbidden, ErrorTypeInvalidRequest, "forbidden", err.Error())
	case errors.Is(err, chat.ErrConversationBusy):
		writeError(c, http.StatusConflict, ErrorTypeInvalidRequest, "conversation_busy", err.Error())
	case errors.Is(err, store.ErrDB):
		writeError(c, http.StatusServiceUnavailable, ErrorTypeDatabase, "database_unavailable", "数据库暂时不可用,请稍后重试")
	default:
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "resume_failed", "续跑失败,请稍后重试")
	}
}

func writeResumeStartError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, chat.ErrResumeShapeMismatch):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_resume_payload", err.Error())
	case errors.Is(err, chat.ErrNoPendingInterrupt):
		writeError(c, http.StatusConflict, ErrorTypeInvalidRequest, "no_pending_interrupt", err.Error())
	case errors.Is(err, chat.ErrConversationBusy):
		writeError(c, http.StatusConflict, ErrorTypeInvalidRequest, "conversation_busy", err.Error())
	case errors.Is(err, chat.ErrInterruptForbidden):
		writeError(c, http.StatusForbidden, ErrorTypeInvalidRequest, "forbidden", err.Error())
	default:
		writeStartError(c, err)
	}
}
