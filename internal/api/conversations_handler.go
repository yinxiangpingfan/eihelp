package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// ConversationsHandler 提供 ch07 侧栏多会话只读接口:
//   - GET /api/conversations?user_id=...
//   - GET /api/conversations/:id/messages
type ConversationsHandler struct {
	repo *store.Repo
}

func NewConversationsHandler(repo *store.Repo) *ConversationsHandler {
	return &ConversationsHandler{repo: repo}
}

type ConversationMessageItem struct {
	ID        int64     `json:"id"`
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

func (h *ConversationsHandler) List(c *gin.Context) {
	uid := strings.TrimSpace(c.Query("user_id"))
	if uid == "" {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "missing_user_id", "user_id 不能为空")
		return
	}
	if len(uid) > 64 {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_user_id", "user_id 长度不能超过 64")
		return
	}
	items, err := h.repo.ListConversationsByUser(c.Request.Context(), uid, 100)
	if err != nil {
		slog.Warn("读取会话列表失败", "user_id", uid, "err", err)
		writeError(c, http.StatusServiceUnavailable, ErrorTypeDatabase, "db_error", "读取会话列表失败")
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (h *ConversationsHandler) ListMessages(c *gin.Context) {
	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id <= 0 {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_conversation_id", "conversation_id 必须为正整数")
		return
	}
	// 对齐 MewHelp 与 D3 决策:仅校验会话存在(404),不强制要求 user_id。
	if _, err := h.repo.GetConversation(c.Request.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(c, http.StatusNotFound, ErrorTypeNotFound, "conversation_not_found", "会话不存在")
			return
		}
		slog.Warn("查询会话失败", "conversation_id", id, "err", err)
		writeError(c, http.StatusServiceUnavailable, ErrorTypeDatabase, "db_error", "查询会话失败")
		return
	}
	rows, err := h.repo.ListDialogMessages(c.Request.Context(), id)
	if err != nil {
		slog.Warn("读取会话历史失败", "conversation_id", id, "err", err)
		writeError(c, http.StatusServiceUnavailable, ErrorTypeDatabase, "db_error", "读取会话历史失败")
		return
	}
	items := make([]ConversationMessageItem, 0, len(rows))
	for _, m := range rows {
		items = append(items, ConversationMessageItem{
			ID:        m.ID,
			Role:      m.Role,
			Content:   m.Content,
			CreatedAt: m.CreatedAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}
