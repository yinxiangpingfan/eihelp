package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cloudwego/eino/compose"
	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/graph"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const maxFeedbackQuestionRunes = 2000

// FeedbackRequest 是 POST /api/feedback 的请求体。
type FeedbackRequest struct {
	ConversationID int64  `json:"conversation_id"`
	UserID         string `json:"user_id,omitempty"`
	Question       string `json:"question"`
	Rating         string `json:"rating"` // up | down
}

// FeedbackResponse 是 POST /api/feedback 的响应体。
type FeedbackResponse struct {
	Pooled      bool `json:"pooled"`
	HasSnapshot bool `json:"has_snapshot,omitempty"`
}

// FeedbackStore 抽象反馈落池与会话归属校验所需的最小仓储能力(*store.Repo 天然满足)。
type FeedbackStore interface {
	InsertLowConfidence(ctx context.Context, row *store.LowConfidenceQuestion) (int64, error)
	GetConversation(ctx context.Context, id int64) (*store.Conversation, error)
}

// FeedbackHandler 处理前端 👍/👎 满意度反馈:
// 👍 只记日志不落库; 👎 落 low_confidence_questions(source=user_feedback),
// 并从 graph_checkpoints(audit:conv:<id>) 尽力回捞当轮召回快照(去空格原话严格一致才塞入,绝不错配)。
type FeedbackHandler struct {
	store      FeedbackStore
	checkpoint compose.CheckPointStore
}

// NewFeedbackHandler 构造反馈处理器。
func NewFeedbackHandler(st FeedbackStore, cp compose.CheckPointStore) *FeedbackHandler {
	return &FeedbackHandler{store: st, checkpoint: cp}
}

// Handle 处理 POST /api/feedback。
func (h *FeedbackHandler) Handle(c *gin.Context) {
	var req FeedbackRequest
	if !bindJSON(c, &req) {
		return
	}
	req.Question = strings.TrimSpace(req.Question)
	req.Rating = strings.ToLower(strings.TrimSpace(req.Rating))
	if req.Rating != "up" && req.Rating != "down" {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_rating", "rating 必须是 up 或 down")
		return
	}
	if req.Question == "" {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_question", "question 不能为空")
		return
	}
	if utf8.RuneCountInString(req.Question) > maxFeedbackQuestionRunes {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "question_too_long", fmt.Sprintf("question 不能超过 %d 字", maxFeedbackQuestionRunes))
		return
	}

	if req.Rating == "up" {
		slog.Info("feedback_up", "conversation", req.ConversationID, "question_len", utf8.RuneCountInString(req.Question))
		c.JSON(http.StatusOK, FeedbackResponse{Pooled: false})
		return
	}

	if h.store == nil {
		writeError(c, http.StatusInternalServerError, ErrorTypeInternal, "store_not_configured", "反馈存储未初始化")
		return
	}

	var convPtr *int64
	if req.ConversationID > 0 {
		conv, err := h.store.GetConversation(c.Request.Context(), req.ConversationID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(c, http.StatusNotFound, ErrorTypeNotFound, "conversation_not_found", "会话不存在")
				return
			}
			writeError(c, http.StatusInternalServerError, ErrorTypeDatabase, "db_error", "校验会话失败")
			return
		}
		if uid := strings.TrimSpace(req.UserID); uid != "" && strings.TrimSpace(conv.UserID) != "" && conv.UserID != uid {
			writeError(c, http.StatusForbidden, ErrorTypeInvalidRequest, "conversation_forbidden", "无权提交该会话的反馈")
			return
		}
		cid := req.ConversationID
		convPtr = &cid
	}

	snapshotJSON := h.recoverTurnSnapshot(c.Request.Context(), req.ConversationID, req.Question)
	reason := "用户反馈未解决"
	if _, err := h.store.InsertLowConfidence(c.Request.Context(), &store.LowConfidenceQuestion{
		ConversationID:  convPtr,
		RawQuestion:     req.Question,
		Source:          store.LowConfSourceFeedback,
		Reason:          &reason,
		RetrievedChunks: snapshotJSON,
	}); err != nil {
		slog.Error("feedback 落低置信度池失败", "conversation", req.ConversationID, "err", err)
		writeError(c, http.StatusInternalServerError, ErrorTypeDatabase, "db_error", "保存反馈失败，请稍后重试")
		return
	}

	slog.Info("feedback_down", "conversation", req.ConversationID, "has_snapshot", snapshotJSON != nil)
	c.JSON(http.StatusOK, FeedbackResponse{
		Pooled:      true,
		HasSnapshot: snapshotJSON != nil,
	})
}

// recoverTurnSnapshot 从最近一轮 audit:conv:<id> 回捞召回快照;
// 仅当该轮确实走了检索且去空格后的用户原话严格一致时返回 JSON,任何异常只记 warn 返 nil(绝不阻断落池)。
func (h *FeedbackHandler) recoverTurnSnapshot(ctx context.Context, convID int64, question string) *string {
	if h.checkpoint == nil || convID <= 0 {
		return nil
	}
	raw, ok, err := h.checkpoint.Get(ctx, fmt.Sprintf("audit:conv:%d", convID))
	if err != nil {
		slog.Warn("feedback 快照回捞读取 checkpoint 失败(照常落池)", "conversation", convID, "err", err)
		return nil
	}
	if !ok || len(raw) == 0 {
		return nil
	}
	var snap graph.CheckpointSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		slog.Warn("feedback 快照回捞反序列化失败(照常落池)", "conversation", convID, "err", err)
		return nil
	}
	if !snap.RetrievedSearched {
		return nil
	}
	if !sameQuestion(snap.RawQuery, question) {
		return nil
	}
	return kb.MarshalChunkSnapshot(true, snap.RetrievedSnapshot)
}

func sameQuestion(a, b string) bool {
	return stripSpaces(a) == stripSpaces(b)
}

func stripSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
