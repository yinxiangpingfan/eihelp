package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// UpdateLayer1Anchor 推进会话的层 1 起点锚点(只向前挪数字,不搬消息数据)。
func (r *Repo) UpdateLayer1Anchor(ctx context.Context, conversationID, layer1FromMsgID int64) error {
	if conversationID <= 0 || layer1FromMsgID <= 0 {
		return nil
	}
	res := r.db.WithContext(ctx).
		Model(&Conversation{}).
		Where("id = ? AND (layer1_from_msg_id IS NULL OR layer1_from_msg_id < ?)", conversationID, layer1FromMsgID).
		Update("layer1_from_msg_id", layer1FromMsgID)
	if res.Error != nil {
		return fmt.Errorf("%w: 更新 layer1_from_msg_id: %w", ErrDB, res.Error)
	}
	return nil
}

// AppendSummarySegment 在单个事务内锁定会话行、校验边界单调递增、追加一段新摘要,
// 并用最近 injectSegments 段拼接投影,原子更新 conversations.summary 与 conversations.summary_upto_msg_id。
func (r *Repo) AppendSummarySegment(
	ctx context.Context,
	conversationID, fromMsgID, uptoMsgID int64,
	content string,
	injectSegments int,
) (*ConversationSummary, error) {
	if conversationID <= 0 || fromMsgID <= 0 || uptoMsgID < fromMsgID {
		return nil, errors.New("摘要区间参数不合法")
	}
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return nil, errors.New("摘要内容不能为空")
	}
	if injectSegments <= 0 {
		injectSegments = 3
	}

	var created *ConversationSummary
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var conv Conversation
		q := tx
		if tx.Dialector.Name() == "mysql" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.First(&conv, "id = ?", conversationID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if conv.SummaryUptoMsgID != nil && *conv.SummaryUptoMsgID >= uptoMsgID {
			return fmt.Errorf("摘要边界已推进至 %d,忽略过期写入 %d", *conv.SummaryUptoMsgID, uptoMsgID)
		}

		var last ConversationSummary
		seq := 1
		err := tx.Where("conversation_id = ?", conversationID).
			Order("seq DESC").Limit(1).First(&last).Error
		if err == nil {
			seq = last.Seq + 1
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		// 先读已有的最近 injectSegments-1 段(在插入新段之前读,避免重复拼接同一段)。
		var existing []*ConversationSummary
		if injectSegments > 1 {
			if err := tx.Where("conversation_id = ?", conversationID).
				Order("seq DESC").Limit(injectSegments - 1).
				Find(&existing).Error; err != nil {
				return err
			}
			for i, j := 0, len(existing)-1; i < j; i, j = i+1, j-1 {
				existing[i], existing[j] = existing[j], existing[i]
			}
		}

		seg := &ConversationSummary{
			ConversationID: conversationID,
			Seq:            seq,
			FromMsgID:      fromMsgID,
			UptoMsgID:      uptoMsgID,
			Content:        trimmed,
		}
		if err := tx.Create(seg).Error; err != nil {
			return err
		}

		parts := make([]string, 0, len(existing)+1)
		for _, prev := range existing {
			if s := strings.TrimSpace(prev.Content); s != "" {
				parts = append(parts, s)
			}
		}
		parts = append(parts, trimmed)
		projection := strings.Join(parts, "\n")

		res := tx.Model(&Conversation{}).
			Where("id = ?", conversationID).
			Updates(map[string]any{
				"summary":             projection,
				"summary_upto_msg_id": uptoMsgID,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		created = seg
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: 追加分段摘要: %w", ErrDB, err)
	}
	return created, nil
}

// ListRecentSummaries 返回会话最近 limit 段摘要,按 seq 升序排列(旧→新)。
func (r *Repo) ListRecentSummaries(ctx context.Context, conversationID int64, limit int) ([]*ConversationSummary, error) {
	if limit <= 0 {
		limit = 3
	}
	var rows []*ConversationSummary
	err := r.db.WithContext(ctx).
		Where("conversation_id = ?", conversationID).
		Order("seq DESC").Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("%w: 读取最近分段摘要: %w", ErrDB, err)
	}
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, nil
}

// ListConversationsByUser 列出用户全部会话(按最新在前),附带首问预览与已摘要标记。
func (r *Repo) ListConversationsByUser(ctx context.Context, userID string, limit int) ([]ConversationListItem, error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return []ConversationListItem{}, nil
	}
	if limit <= 0 {
		limit = 100
	}
	var convs []*Conversation
	if err := r.db.WithContext(ctx).
		Where("user_id = ?", uid).
		Order("updated_at DESC, id DESC").
		Limit(limit).
		Find(&convs).Error; err != nil {
		return nil, fmt.Errorf("%w: 查询会话列表: %w", ErrDB, err)
	}
	if len(convs) == 0 {
		return []ConversationListItem{}, nil
	}

	ids := make([]int64, len(convs))
	for i, c := range convs {
		ids[i] = c.ID
	}

	// 仅查每个会话第一条 user 消息(MIN(id) GROUP BY),最多返回 len(ids) 行,不扫全表。
	sub := r.db.WithContext(ctx).
		Model(&Message{}).
		Select("MIN(id)").
		Where("conversation_id IN ? AND role = ?", ids, RoleUser).
		Group("conversation_id")
	var userMsgs []*Message
	if err := r.db.WithContext(ctx).
		Select("id, conversation_id, content").
		Where("id IN (?)", sub).
		Find(&userMsgs).Error; err != nil {
		return nil, fmt.Errorf("%w: 查询首问预览: %w", ErrDB, err)
	}
	firstPreview := make(map[int64]string, len(userMsgs))
	for _, m := range userMsgs {
		firstPreview[m.ConversationID] = truncateRunes(strings.TrimSpace(m.Content), 40)
	}

	items := make([]ConversationListItem, len(convs))
	for i, c := range convs {
		hasSummary := c.Summary != nil && strings.TrimSpace(*c.Summary) != ""
		var upto int64
		if c.SummaryUptoMsgID != nil {
			upto = *c.SummaryUptoMsgID
		}
		items[i] = ConversationListItem{
			ID:               c.ID,
			Status:           c.Status,
			Preview:          firstPreview[c.ID],
			HasSummary:       hasSummary,
			SummaryUptoMsgID: upto,
			CreatedAt:        c.CreatedAt,
			UpdatedAt:        c.UpdatedAt,
		}
	}
	return items, nil
}

// ListDialogMessages 按 id 升序返回会话的全部 user 与最终 assistant 原文消息(供侧栏回载与分段摘要使用)。
func (r *Repo) ListDialogMessages(ctx context.Context, conversationID int64) ([]*Message, error) {
	var out []*Message
	err := r.db.WithContext(ctx).
		Where("conversation_id = ?", conversationID).
		Where("role = ? OR (role = ? AND tool_calls IS NULL AND content <> '')", RoleUser, RoleAssistant).
		Order("id ASC").
		Find(&out).Error
	if err != nil {
		return nil, fmt.Errorf("%w: 查询对话历史: %w", ErrDB, err)
	}
	return out, nil
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
