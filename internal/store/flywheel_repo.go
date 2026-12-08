package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

const (
	ReviewStatusPending  = "待审"
	ReviewStatusApproved = "通过"
	ReviewStatusRejected = "驳回"

	EvalTriggerScheduled = "定时"
	EvalTriggerManual    = "手动"
)

var (
	ErrInvalidReviewStatus = errors.New("review_status 必须是 待审 / 通过 / 驳回 之一")
	ErrReviewConflict      = errors.New("当前缺口状态已变更，不可重复审核")
	ErrEmptyNormalizedQ    = errors.New("normalized_question 不能为空")
	ErrEmptyApprovedAnswer = errors.New("approved_answer 不能为空")
	ErrInvalidEvalTrigger  = errors.New("triggered_by 必须是 定时 或 手动")
	ErrFlywheelBusy        = errors.New("另一轮飞轮归并正在执行，请稍后再试")
	ErrLowConfAlreadyMatch = errors.New("该低置信度问题已被其他任务归并")
)

// ReviewQueueItem 对应 review_queue 表（一行 = 一个标准化去重后的知识缺口）。
type ReviewQueueItem struct {
	ID                 int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	NormalizedQuestion string    `gorm:"size:512;not null" json:"normalized_question"`
	AISuggestedAnswer  *string   `gorm:"type:text" json:"ai_suggested_answer,omitempty"`
	OccurrenceCount    uint32    `gorm:"not null;default:1" json:"occurrence_count"`
	ReviewStatus       string    `gorm:"size:16;not null;default:待审;index:idx_review_status" json:"review_status"`
	ApprovedAnswer     *string   `gorm:"type:text" json:"approved_answer,omitempty"`
	CreatedAt          time.Time `gorm:"not null" json:"created_at"`
	UpdatedAt          time.Time `gorm:"not null" json:"updated_at"`
}

func (ReviewQueueItem) TableName() string { return "review_queue" }

// ReviewCandidate 是飞轮查重时喂给模型的轻量候选。
type ReviewCandidate struct {
	ID                 int64  `json:"id"`
	NormalizedQuestion string `json:"normalized_question"`
	ReviewStatus       string `json:"review_status"`
}

// EvalRun 对应 eval_runs 表（自动化评估流水线每轮分数）。
type EvalRun struct {
	ID          int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	TriggeredBy string    `gorm:"size:16;not null;default:定时" json:"triggered_by"`
	DatasetSize uint32    `gorm:"not null" json:"dataset_size"`
	Metrics     string    `gorm:"type:json;not null" json:"metrics"`
	CreatedAt   time.Time `gorm:"not null;index" json:"created_at"`
}

func (EvalRun) TableName() string { return "eval_runs" }

// FetchUnmatchedLowConf 按入池顺序拉取尚未归并(matched_review_id IS NULL)的低置信度问题。
func (r *Repo) FetchUnmatchedLowConf(ctx context.Context, limit int) ([]LowConfidenceQuestion, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows []LowConfidenceQuestion
	err := r.knowledgeDB(ctx).
		Where("matched_review_id IS NULL").
		Order("id ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, knowledgeDBError(ctx, "fetch unmatched low confidence questions", err)
	}
	return rows, nil
}

// CountUnmatchedLowConf 返回尚未归并的问题数（供后台展示与监测）。
func (r *Repo) CountUnmatchedLowConf(ctx context.Context) (int64, error) {
	var cnt int64
	if err := r.knowledgeDB(ctx).Model(&LowConfidenceQuestion{}).Where("matched_review_id IS NULL").Count(&cnt).Error; err != nil {
		return 0, knowledgeDBError(ctx, "count unmatched low confidence questions", err)
	}
	return cnt, nil
}

// ListReviewCandidates 拉取全状态候选（用于查重，调用方可多拉 1 条判断是否截断）。
func (r *Repo) ListReviewCandidates(ctx context.Context, limit int) ([]ReviewCandidate, error) {
	if limit <= 0 {
		limit = 201
	}
	var rows []ReviewQueueItem
	err := r.knowledgeDB(ctx).
		Select("id, normalized_question, review_status").
		Order("occurrence_count DESC, id DESC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, knowledgeDBError(ctx, "list review candidates", err)
	}
	out := make([]ReviewCandidate, len(rows))
	for i, row := range rows {
		out[i] = ReviewCandidate{
			ID:                 row.ID,
			NormalizedQuestion: row.NormalizedQuestion,
			ReviewStatus:       row.ReviewStatus,
		}
	}
	return out, nil
}

// InsertReviewItem 新建一条待审缺口并返回其主键。
func (r *Repo) InsertReviewItem(ctx context.Context, normalizedQ string, aiSuggested *string) (int64, error) {
	q := strings.TrimSpace(normalizedQ)
	if q == "" {
		return 0, ErrEmptyNormalizedQ
	}
	q = capRunes(q, 512)
	var suggested *string
	if aiSuggested != nil && strings.TrimSpace(*aiSuggested) != "" {
		s := strings.TrimSpace(*aiSuggested)
		suggested = &s
	}
	now := time.Now()
	row := ReviewQueueItem{
		NormalizedQuestion: q,
		AISuggestedAnswer:  suggested,
		OccurrenceCount:    1,
		ReviewStatus:       ReviewStatusPending,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := r.knowledgeDB(ctx).Create(&row).Error; err != nil {
		return 0, knowledgeDBError(ctx, "insert review queue item", err)
	}
	return row.ID, nil
}

// IncrementReviewOccurrence 给命中的缺口原子累加 occurrence_count（不改变 review_status，驳回即终审不复活）。
func (r *Repo) IncrementReviewOccurrence(ctx context.Context, reviewID int64) error {
	res := r.knowledgeDB(ctx).
		Model(&ReviewQueueItem{}).
		Where("id = ?", reviewID).
		Updates(map[string]any{
			"occurrence_count": gorm.Expr("occurrence_count + 1"),
			"updated_at":       time.Now(),
		})
	if res.Error != nil {
		return knowledgeDBError(ctx, "increment review occurrence", res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// AcquireFlywheelLock 在 MySQL 上申请跨进程咨询锁(GET_LOCK),避免 HTTP 按钮与 cron 并发跑飞轮破坏串行查重。
// SQLite 单测库无咨询锁直接返回空释放函数(单进程由 Pipeline.mu 保护)。
func (r *Repo) AcquireFlywheelLock(ctx context.Context) (func(), error) {
	if r.db.Dialector.Name() != "mysql" {
		return func() {}, nil
	}
	sqlDB, err := r.db.DB()
	if err != nil {
		return nil, knowledgeDBError(ctx, "acquire flywheel lock db", err)
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return nil, knowledgeDBError(ctx, "acquire flywheel lock conn", err)
	}
	var got *int64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK('eihelp:flywheel:batch', 0)").Scan(&got); err != nil {
		_ = conn.Close()
		return nil, knowledgeDBError(ctx, "get flywheel advisory lock", err)
	}
	if got == nil || *got != 1 {
		_ = conn.Close()
		return nil, ErrFlywheelBusy
	}
	return func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var ignored *int64
		_ = conn.QueryRowContext(relCtx, "SELECT RELEASE_LOCK('eihelp:flywheel:batch')").Scan(&ignored)
		_ = conn.Close()
	}, nil
}

// ApplyFlywheelMatch 在单个数据库事务内原子完成:
//   - 若 matchedReviewID != nil: 给对应缺口累加 occurrence_count(不改 review_status);
//   - 若 matchedReviewID == nil: 新建一条「待审」缺口;
//   - 条件回写 low_confidence_questions.matched_review_id(WHERE id=? AND matched_review_id IS NULL)。
// 若该行已被其他进程抢先归并,回滚整个事务并返回 ErrLowConfAlreadyMatch,确保游标幂等且无孤儿缺口。
func (r *Repo) ApplyFlywheelMatch(ctx context.Context, lowConfID int64, matchedReviewID *int64, normalizedQ string, aiSuggested *string) (int64, bool, error) {
	var reviewID int64
	var created bool
	err := r.knowledgeDB(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		if matchedReviewID != nil {
			mid := *matchedReviewID
			res := tx.Model(&ReviewQueueItem{}).
				Where("id = ?", mid).
				Updates(map[string]any{
					"occurrence_count": gorm.Expr("occurrence_count + 1"),
					"updated_at":       now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return ErrNotFound
			}
			reviewID = mid
		} else {
			q := strings.TrimSpace(normalizedQ)
			if q == "" {
				return ErrEmptyNormalizedQ
			}
			q = capRunes(q, 512)
			var suggested *string
			if aiSuggested != nil && strings.TrimSpace(*aiSuggested) != "" {
				s := strings.TrimSpace(*aiSuggested)
				suggested = &s
			}
			row := ReviewQueueItem{
				NormalizedQuestion: q,
				AISuggestedAnswer:  suggested,
				OccurrenceCount:    1,
				ReviewStatus:       ReviewStatusPending,
				CreatedAt:          now,
				UpdatedAt:          now,
			}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			reviewID = row.ID
			created = true
		}

		res := tx.Model(&LowConfidenceQuestion{}).
			Where("id = ? AND matched_review_id IS NULL", lowConfID).
			Update("matched_review_id", reviewID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrLowConfAlreadyMatch
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrEmptyNormalizedQ) || errors.Is(err, ErrLowConfAlreadyMatch) {
			return 0, false, err
		}
		return 0, false, knowledgeDBError(ctx, "apply flywheel match", err)
	}
	return reviewID, created, nil
}

// SetLowConfMatchedReview 将原话的归并落点回写到 low_confidence_questions.matched_review_id。
func (r *Repo) SetLowConfMatchedReview(ctx context.Context, lowConfID, reviewID int64) error {
	res := r.knowledgeDB(ctx).
		Model(&LowConfidenceQuestion{}).
		Where("id = ? AND matched_review_id IS NULL", lowConfID).
		Update("matched_review_id", reviewID)
	if res.Error != nil {
		return knowledgeDBError(ctx, "set matched review id", res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// ListReviewQueue 列出待审队列（按出现次数降序、ID 降序，上限 500 条；status 为空则返回全部状态）。
func (r *Repo) ListReviewQueue(ctx context.Context, status string) ([]ReviewQueueItem, error) {
	status = strings.TrimSpace(status)
	if status != "" {
		switch status {
		case ReviewStatusPending, ReviewStatusApproved, ReviewStatusRejected:
		default:
			return nil, ErrInvalidReviewStatus
		}
	}
	q := r.knowledgeDB(ctx).Model(&ReviewQueueItem{})
	if status != "" {
		q = q.Where("review_status = ?", status)
	}
	var rows []ReviewQueueItem
	if err := q.Order("occurrence_count DESC, id DESC").Limit(500).Find(&rows).Error; err != nil {
		return nil, knowledgeDBError(ctx, "list review queue", err)
	}
	return rows, nil
}

// GetReviewDetail 获取单个缺口及其归并进来的全部用户原话（按时间倒序）。
func (r *Repo) GetReviewDetail(ctx context.Context, reviewID int64) (*ReviewQueueItem, []LowConfidenceQuestion, error) {
	db := r.knowledgeDB(ctx)
	var item ReviewQueueItem
	if err := db.First(&item, reviewID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, knowledgeDBError(ctx, "load review queue item", err)
	}
	var raws []LowConfidenceQuestion
	if err := db.Where("matched_review_id = ?", reviewID).Order("id DESC").Find(&raws).Error; err != nil {
		return nil, nil, knowledgeDBError(ctx, "load merged low confidence questions", err)
	}
	return &item, raws, nil
}

// UpdateReviewStatus 仅在当前状态为「待审」时原子更新为「通过」或「驳回」，返回是否真正命中更新（防并发双审）。
func (r *Repo) UpdateReviewStatus(ctx context.Context, reviewID int64, status string, approvedAnswer *string, normalizedOverride ...string) (bool, error) {
	status = strings.TrimSpace(status)
	switch status {
	case ReviewStatusApproved, ReviewStatusRejected:
	default:
		return false, ErrInvalidReviewStatus
	}
	updates := map[string]any{
		"review_status": status,
		"updated_at":    time.Now(),
	}
	if status == ReviewStatusApproved {
		if approvedAnswer == nil || strings.TrimSpace(*approvedAnswer) == "" {
			return false, ErrEmptyApprovedAnswer
		}
		ans := strings.TrimSpace(*approvedAnswer)
		updates["approved_answer"] = ans
		if len(normalizedOverride) > 0 {
			if nq := strings.TrimSpace(normalizedOverride[0]); nq != "" {
				updates["normalized_question"] = capRunes(nq, 512)
			}
		}
	}
	res := r.knowledgeDB(ctx).
		Model(&ReviewQueueItem{}).
		Where("id = ? AND review_status = ?", reviewID, ReviewStatusPending).
		Updates(updates)
	if res.Error != nil {
		return false, knowledgeDBError(ctx, "update review status", res.Error)
	}
	return res.RowsAffected > 0, nil
}

// InsertPendingFlywheelChunk 为审核通过的飞轮缺口写入一条 pending knowledge_chunks 行并返回其 ID。
func (r *Repo) InsertPendingFlywheelChunk(ctx context.Context, reviewID int64, question, answer string, isKeyClause bool) (int64, error) {
	q := strings.TrimSpace(question)
	a := strings.TrimSpace(answer)
	if q == "" || a == "" {
		return 0, errors.New("question 与 answer 均不能为空")
	}
	now := time.Now()
	sourceKey := fmt.Sprintf("flywheel:review:%d:%d", reviewID, now.UnixNano())
	sectionPath := capRunes("飞轮沉淀 / "+q, 512)
	contentType := "faq"
	chunk := KnowledgeChunk{
		SourceKey:       sourceKey,
		Category:        "飞轮沉淀",
		Questions:       q,
		Answer:          a,
		SectionPath:     &sectionPath,
		ContentType:     &contentType,
		IsKeyClause:     isKeyClause,
		VectorizeStatus: VectorPending,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := r.knowledgeDB(ctx).Create(&chunk).Error; err != nil {
		return 0, knowledgeDBError(ctx, "insert flywheel knowledge chunk", err)
	}
	return chunk.ID, nil
}

// DeleteKnowledgeChunks 删除指定 ID 的 knowledge_chunks 行（审核写回向量化失败时整体回滚 pending 行）。
func (r *Repo) DeleteKnowledgeChunks(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if err := r.knowledgeDB(ctx).Where("id IN ?", ids).Delete(&KnowledgeChunk{}).Error; err != nil {
		return knowledgeDBError(ctx, "delete knowledge chunks", err)
	}
	return nil
}

// InsertEvalRun 写入一轮自动化评估结果并返回主键。
func (r *Repo) InsertEvalRun(ctx context.Context, triggeredBy string, datasetSize int, metrics map[string]float64) (int64, error) {
	triggeredBy = strings.TrimSpace(triggeredBy)
	switch triggeredBy {
	case EvalTriggerScheduled, EvalTriggerManual:
	default:
		return 0, ErrInvalidEvalTrigger
	}
	if datasetSize < 0 {
		datasetSize = 0
	}
	raw, err := json.Marshal(metrics)
	if err != nil {
		return 0, fmt.Errorf("marshal eval run metrics: %w", err)
	}
	row := EvalRun{
		TriggeredBy: triggeredBy,
		DatasetSize: uint32(datasetSize),
		Metrics:     string(raw),
		CreatedAt:   time.Now(),
	}
	if err := r.knowledgeDB(ctx).Create(&row).Error; err != nil {
		return 0, knowledgeDBError(ctx, "insert eval run", err)
	}
	return row.ID, nil
}

// ListEvalRuns 按时间倒序（新在上）返回最近 limit 轮评估记录。
func (r *Repo) ListEvalRuns(ctx context.Context, limit int) ([]EvalRun, error) {
	if limit <= 0 {
		limit = 10
	}
	var rows []EvalRun
	if err := r.knowledgeDB(ctx).Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, knowledgeDBError(ctx, "list eval runs", err)
	}
	return rows, nil
}
