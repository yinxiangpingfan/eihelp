package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/flywheel"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// ReviewHandler 提供 ch09 飞轮待审队列的后台管理 HTTP 接口。
type ReviewHandler struct {
	svc *flywheel.ReviewService
}

// NewReviewHandler 构造审核后台处理器。
func NewReviewHandler(svc *flywheel.ReviewService) *ReviewHandler {
	return &ReviewHandler{svc: svc}
}

type reviewItemDTO struct {
	ID                 int64     `json:"id"`
	NormalizedQuestion string    `json:"normalized_question"`
	AISuggestedAnswer  *string   `json:"ai_suggested_answer,omitempty"`
	OccurrenceCount    uint32    `json:"occurrence_count"`
	ReviewStatus       string    `json:"review_status"`
	ApprovedAnswer     *string   `json:"approved_answer,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

type reviewRawDTO struct {
	ID              int64           `json:"id"`
	ConversationID  *int64          `json:"conversation_id,omitempty"`
	RawQuestion     string          `json:"raw_question"`
	Source          string          `json:"source"`
	Reason          *string         `json:"reason,omitempty"`
	RetrievedChunks json.RawMessage `json:"retrieved_chunks"` // nil -> JSON null (未走检索); [] -> 检索为空; [...] -> TopN
	CreatedAt       time.Time       `json:"created_at"`
}

func toReviewItemDTO(r store.ReviewQueueItem) reviewItemDTO {
	return reviewItemDTO{
		ID:                 r.ID,
		NormalizedQuestion: r.NormalizedQuestion,
		AISuggestedAnswer:  r.AISuggestedAnswer,
		OccurrenceCount:    r.OccurrenceCount,
		ReviewStatus:       r.ReviewStatus,
		ApprovedAnswer:     r.ApprovedAnswer,
		CreatedAt:          r.CreatedAt,
		UpdatedAt:          r.UpdatedAt,
	}
}

// ListQueue 处理 GET /api/review/queue?status=待审|通过|驳回。
func (h *ReviewHandler) ListQueue(c *gin.Context) {
	if h.svc == nil {
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "review_not_configured", "审核服务未初始化")
		return
	}
	status := strings.TrimSpace(c.Query("status"))
	items, unmatched, err := h.svc.ListQueue(c.Request.Context(), status)
	if err != nil {
		if errors.Is(err, store.ErrInvalidReviewStatus) {
			writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_status", err.Error())
			return
		}
		writeError(c, http.StatusInternalServerError, ErrorTypeDatabase, "list_queue_failed", "读取待审队列失败")
		return
	}
	out := make([]reviewItemDTO, len(items))
	for i, it := range items {
		out[i] = toReviewItemDTO(it)
	}
	c.JSON(http.StatusOK, gin.H{
		"items":           out,
		"unmatched_count": unmatched,
	})
}

// Detail 处理 GET /api/review/:id。
func (h *ReviewHandler) Detail(c *gin.Context) {
	if h.svc == nil {
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "review_not_configured", "审核服务未初始化")
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_id", "缺口 ID 不合法")
		return
	}
	detail, err := h.svc.Detail(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(c, http.StatusNotFound, ErrorTypeNotFound, "not_found", "待审缺口不存在")
			return
		}
		writeError(c, http.StatusInternalServerError, ErrorTypeDatabase, "load_detail_failed", "读取缺口详情失败")
		return
	}
	raws := make([]reviewRawDTO, len(detail.Raws))
	for i, r := range detail.Raws {
		var chunks json.RawMessage
		if r.RetrievedChunks != nil && json.Valid([]byte(*r.RetrievedChunks)) {
			chunks = json.RawMessage(*r.RetrievedChunks)
		} else {
			chunks = json.RawMessage("null")
		}
		raws[i] = reviewRawDTO{
			ID:              r.ID,
			ConversationID:  r.ConversationID,
			RawQuestion:     r.RawQuestion,
			Source:          r.Source,
			Reason:          r.Reason,
			RetrievedChunks: chunks,
			CreatedAt:       r.CreatedAt,
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"item": toReviewItemDTO(detail.Item),
		"raws": raws,
	})
}

type approveReviewRequest struct {
	ApprovedAnswer     string `json:"approved_answer"`
	NormalizedQuestion string `json:"normalized_question,omitempty"`
}

// Approve 处理 POST /api/review/:id/approve。
func (h *ReviewHandler) Approve(c *gin.Context) {
	if h.svc == nil {
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "review_not_configured", "审核服务未初始化")
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_id", "缺口 ID 不合法")
		return
	}
	var req approveReviewRequest
	if !bindJSON(c, &req) {
		return
	}
	res, err := h.svc.Approve(c.Request.Context(), id, req.ApprovedAnswer, req.NormalizedQuestion)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrEmptyApprovedAnswer):
			writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_approved_answer", "核准答案不能为空")
		case errors.Is(err, flywheel.ErrInputTooLong):
			writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "input_too_long", err.Error())
		case errors.Is(err, store.ErrNotFound):
			writeError(c, http.StatusNotFound, ErrorTypeNotFound, "not_found", "待审缺口不存在")
		case errors.Is(err, store.ErrReviewConflict):
			writeError(c, http.StatusConflict, ErrorTypeInvalidRequest, "review_conflict", err.Error())
		case errors.Is(err, flywheel.ErrApprovedConcurrentConflict):
			writeError(c, http.StatusConflict, ErrorTypeInvalidRequest, "approved_concurrent_conflict", err.Error())
		case errors.Is(err, flywheel.ErrPublisherUnavailable):
			writeError(c, http.StatusServiceUnavailable, ErrorTypeUpstream, "publisher_unavailable", err.Error())
		case errors.Is(err, flywheel.ErrPublishFailed):
			writeError(c, http.StatusBadGateway, ErrorTypeUpstream, "publish_failed", "写回知识库失败(检查嵌入上游/Milvus),状态保持待审可重试")
		default:
			writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "approve_failed", "审核通过失败")
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":        true,
		"review_id": res.ReviewID,
		"chunk_ids": res.ChunkIDs,
	})
}

// Reject 处理 POST /api/review/:id/reject。
func (h *ReviewHandler) Reject(c *gin.Context) {
	if h.svc == nil {
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "review_not_configured", "审核服务未初始化")
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_id", "缺口 ID 不合法")
		return
	}
	if err := h.svc.Reject(c.Request.Context(), id); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeError(c, http.StatusNotFound, ErrorTypeNotFound, "not_found", "待审缺口不存在")
		case errors.Is(err, store.ErrReviewConflict):
			writeError(c, http.StatusConflict, ErrorTypeInvalidRequest, "review_conflict", "仅待审状态可驳回")
		default:
			writeError(c, http.StatusInternalServerError, ErrorTypeDatabase, "reject_failed", "驳回失败")
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// RunBatch 处理 POST /api/review/run(后台「立即归并」按钮触发一轮串行飞轮归并)。
func (h *ReviewHandler) RunBatch(c *gin.Context) {
	if h.svc == nil {
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "review_not_configured", "审核服务未初始化")
		return
	}
	stats, err := h.svc.TriggerBatch(c.Request.Context(), 100)
	if err != nil {
		if errors.Is(err, store.ErrFlywheelBusy) {
			writeError(c, http.StatusConflict, ErrorTypeInvalidRequest, "flywheel_busy", err.Error())
			return
		}
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "flywheel_run_failed", "执行飞轮归并失败")
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "stats": stats})
}
