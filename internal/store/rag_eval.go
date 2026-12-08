package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	LowConfSourceRetrieval = "retrieval_low_conf"
	LowConfSourceSelfCheck = "self_check"
	LowConfSourceFeedback  = "user_feedback"

	FaithStatusUnresolved = "未解决"
	FaithStatusResolved   = "已解决"
	FaithStatusWontFix    = "无需解决"
)

var (
	ErrInvalidFaithStatus     = errors.New("status 必须是 未解决 / 已解决 / 无需解决 之一")
	ErrResolutionRequired     = errors.New("标为已解决或无需解决时必须填写处置说明")
	ErrResolutionTooLong      = errors.New("处置说明不能超过 300 字")
	ErrInvalidLowConfSource   = errors.New("source 必须是 retrieval_low_conf / self_check / user_feedback 之一")
	ErrEmptyLowConfQuestion   = errors.New("raw_question 不能为空")
	ErrEmptyFaithCaseRequired = errors.New("eval_id / bucket / query / answer / reason 均不能为空")
)

// LowConfidenceQuestion 对应 low_confidence_questions 表。
type LowConfidenceQuestion struct {
	ID              int64     `gorm:"primaryKey;autoIncrement"`
	ConversationID  *int64    `gorm:"index"`
	RawQuestion     string    `gorm:"type:text;not null"`
	Source          string    `gorm:"size:32;not null;index:idx_source"`
	Reason          *string   `gorm:"type:text"`
	RetrievedChunks *string   `gorm:"type:json"`
	MatchedReviewID *int64    `gorm:"index:idx_matched_review_id"`
	CreatedAt       time.Time `gorm:"index:idx_created_at"`
}

func (LowConfidenceQuestion) TableName() string { return "low_confidence_questions" }

// FaithCase 对应 faith_cases 表（忠实度编造个案台账）。
type FaithCase struct {
	ID          int64      `gorm:"primaryKey;autoIncrement" json:"id"`
	EvalID      string     `gorm:"size:16;not null;uniqueIndex:uk_eval_id" json:"eval_id"`
	Bucket      string     `gorm:"size:24;not null" json:"bucket"`
	Query       string     `gorm:"size:512;not null" json:"query"`
	Strategy    string     `gorm:"size:24;not null;default:hybrid_rerank" json:"strategy"`
	Answer      string     `gorm:"type:text;not null" json:"answer"`
	Reason      string     `gorm:"type:text;not null" json:"reason"`
	Citations   *string    `gorm:"type:json" json:"-"`
	JudgeModel  *string    `gorm:"size:64" json:"judge_model,omitempty"`
	Status      string     `gorm:"size:16;not null;default:未解决;index:idx_status" json:"status"`
	SeenCount   uint32     `gorm:"not null;default:1" json:"seen_count"`
	FirstSeenAt time.Time  `gorm:"not null" json:"first_seen_at"`
	LastSeenAt  time.Time  `gorm:"not null;index:idx_last_seen_at" json:"last_seen_at"`
	Resolution  *string    `gorm:"size:300" json:"resolution,omitempty"`
	ResolvedAt  *time.Time `json:"resolved_at,omitempty"`
}

func (FaithCase) TableName() string { return "faith_cases" }

// FaithCaseInput 是写入/更新编造个案台账的入参。
type FaithCaseInput struct {
	EvalID     string
	Bucket     string
	Query      string
	Strategy   string
	Answer     string
	Reason     string
	Citations  any // 可序列化为 JSON 数组或 nil
	JudgeModel string
}

// InsertLowConfidence 写入一条低置信度问题记录。
func (r *Repo) InsertLowConfidence(ctx context.Context, row *LowConfidenceQuestion) (int64, error) {
	if row == nil || strings.TrimSpace(row.RawQuestion) == "" {
		return 0, ErrEmptyLowConfQuestion
	}
	switch row.Source {
	case LowConfSourceRetrieval, LowConfSourceSelfCheck, LowConfSourceFeedback:
	default:
		return 0, ErrInvalidLowConfSource
	}
	copyRow := *row
	copyRow.RawQuestion = strings.TrimSpace(copyRow.RawQuestion)
	if copyRow.CreatedAt.IsZero() {
		copyRow.CreatedAt = time.Now()
	}
	if err := r.knowledgeDB(ctx).Create(&copyRow).Error; err != nil {
		return 0, knowledgeDBError(ctx, "insert low confidence question", err)
	}
	return copyRow.ID, nil
}

// ListLowConfidence 按倒序返回最近的低置信度问题。
func (r *Repo) ListLowConfidence(ctx context.Context, limit int) ([]LowConfidenceQuestion, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows []LowConfidenceQuestion
	if err := r.knowledgeDB(ctx).Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, knowledgeDBError(ctx, "list low confidence questions", err)
	}
	return rows, nil
}

// UpsertFaithCase 按 eval_id 幂等写入或累加编造个案。
// 已解决或无需解决的个案再次被判编造时，状态自动退回「未解决」、清空 resolution，但保留 resolved_at 以标记复发。
func (r *Repo) UpsertFaithCase(ctx context.Context, in FaithCaseInput) error {
	evalID := strings.TrimSpace(in.EvalID)
	bucket := strings.TrimSpace(in.Bucket)
	query := strings.TrimSpace(in.Query)
	answer := strings.TrimSpace(in.Answer)
	reason := strings.TrimSpace(in.Reason)
	if evalID == "" || bucket == "" || query == "" || answer == "" || reason == "" {
		return ErrEmptyFaithCaseRequired
	}
	strategy := strings.TrimSpace(in.Strategy)
	if strategy == "" {
		strategy = "hybrid_rerank"
	}
	var citationsJSON *string
	if in.Citations != nil {
		raw, err := json.Marshal(in.Citations)
		if err != nil {
			return fmt.Errorf("marshal faith case citations: %w", err)
		}
		s := string(raw)
		citationsJSON = &s
	}
	var judgeModel *string
	if m := strings.TrimSpace(in.JudgeModel); m != "" {
		judgeModel = &m
	}
	now := time.Now()
	db := r.knowledgeDB(ctx)
	err := db.Transaction(func(tx *gorm.DB) error {
		var existing FaithCase
		q := tx.Where("eval_id = ?", evalID)
		if tx.Dialector.Name() == "mysql" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		err := q.First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			row := FaithCase{
				EvalID:      evalID,
				Bucket:      bucket,
				Query:       query,
				Strategy:    strategy,
				Answer:      answer,
				Reason:      reason,
				Citations:   citationsJSON,
				JudgeModel:  judgeModel,
				Status:      FaithStatusUnresolved,
				SeenCount:   1,
				FirstSeenAt: now,
				LastSeenAt:  now,
			}
			return tx.Create(&row).Error
		}
		if err != nil {
			return err
		}
		updates := map[string]any{
			"bucket":       bucket,
			"query":        query,
			"strategy":     strategy,
			"answer":       answer,
			"reason":       reason,
			"citations":    citationsJSON,
			"judge_model":  judgeModel,
			"seen_count":   existing.SeenCount + 1,
			"last_seen_at": now,
		}
		if existing.Status != FaithStatusUnresolved {
			updates["status"] = FaithStatusUnresolved
			updates["resolution"] = nil
		}
		return tx.Model(&FaithCase{}).Where("id = ?", existing.ID).Updates(updates).Error
	})
	if err != nil {
		return knowledgeDBError(ctx, "upsert faith case", err)
	}
	return nil
}

// ListFaithCases 分页查询编造个案台账，并返回各状态计数。
func (r *Repo) ListFaithCases(ctx context.Context, status string, page, size int) ([]FaithCase, int64, map[string]int64, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 100 {
		size = 20
	}
	db := r.knowledgeDB(ctx)
	counts := map[string]int64{
		FaithStatusUnresolved: 0,
		FaithStatusResolved:   0,
		FaithStatusWontFix:    0,
	}
	type statusCount struct {
		Status string
		Cnt    int64
	}
	var sc []statusCount
	if err := db.Model(&FaithCase{}).Select("status, COUNT(*) AS cnt").Group("status").Scan(&sc).Error; err != nil {
		return nil, 0, nil, knowledgeDBError(ctx, "count faith cases", err)
	}
	for _, row := range sc {
		counts[row.Status] = row.Cnt
	}

	q := db.Model(&FaithCase{})
	if s := strings.TrimSpace(status); s != "" {
		q = q.Where("status = ?", s)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, nil, knowledgeDBError(ctx, "count filtered faith cases", err)
	}
	var rows []FaithCase
	if err := q.Order("last_seen_at DESC, id DESC").Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		return nil, 0, nil, knowledgeDBError(ctx, "list faith cases", err)
	}
	return rows, total, counts, nil
}

// UpdateFaithCaseStatus 更新单条编造个案的处置状态与说明。
func (r *Repo) UpdateFaithCaseStatus(ctx context.Context, id int64, status, resolution string) (*FaithCase, error) {
	status = strings.TrimSpace(status)
	resolution = strings.TrimSpace(resolution)
	switch status {
	case FaithStatusUnresolved, FaithStatusResolved, FaithStatusWontFix:
	default:
		return nil, ErrInvalidFaithStatus
	}
	if status != FaithStatusUnresolved && resolution == "" {
		return nil, ErrResolutionRequired
	}
	if utf8.RuneCountInString(resolution) > 300 {
		return nil, ErrResolutionTooLong
	}

	db := r.knowledgeDB(ctx)
	var row FaithCase
	if err := db.First(&row, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, knowledgeDBError(ctx, "load faith case", err)
	}
	now := time.Now()
	updates := map[string]any{"status": status}
	if status == FaithStatusUnresolved {
		updates["resolution"] = nil
		updates["resolved_at"] = nil
	} else {
		updates["resolution"] = resolution
		updates["resolved_at"] = now
	}
	if err := db.Model(&FaithCase{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		return nil, knowledgeDBError(ctx, "update faith case status", err)
	}
	var reloaded FaithCase
	if err := db.First(&reloaded, id).Error; err != nil {
		return nil, knowledgeDBError(ctx, "reload faith case", err)
	}
	return &reloaded, nil
}
