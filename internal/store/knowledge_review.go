package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// QAPending is a list filter, not a value in the staging table.
	QAPending                = "pending"
	MaxApprovedConversations = 500
	MaxMiningWindow          = 31 * 24 * time.Hour
	MaxQAReviewBatch         = 100
	maxSnapshotMessages      = 40
	maxSnapshotMessageBytes  = 4096
)

var (
	ErrQAReviewConflict = errors.New("staged QA is missing or not eligible for this action")
	ErrQAReviewInput    = errors.New("invalid QA review arguments")
)

type HistoryMessage struct {
	Role    string
	Content string
}

type ApprovedHistory struct {
	ConversationID int64
	UserID         string `json:"-"` // Only for local redaction; never part of the model request.
	Messages       []HistoryMessage
}

// ReadApprovedHistory freezes a bounded, half-open message window from explicitly approved conversations.
// Oversized transcripts are skipped rather than sending partial user/assistant turns.
func (r *Repo) ReadApprovedHistory(ctx context.Context, approvedIDs []int64, from, until time.Time) ([]ApprovedHistory, error) {
	if len(approvedIDs) == 0 {
		return nil, nil
	}
	if from.IsZero() || !from.Before(until) || until.Sub(from) > MaxMiningWindow {
		return nil, errors.New("mining requires a nonempty window of at most 31 days")
	}
	ids, err := checkedQAIDs(approvedIDs, MaxApprovedConversations)
	if err != nil {
		return nil, err
	}
	var result []ApprovedHistory
	err = r.knowledgeDB(ctx).Transaction(func(tx *gorm.DB) error {
		var approved []Conversation
		if err := tx.Select("id", "user_id").Where("id IN ?", ids).Order("id ASC").Find(&approved).Error; err != nil {
			return err
		}
		for _, c := range approved {
			var messages []HistoryMessage
			if err := tx.Model(&Message{}).
				Select("role, CASE WHEN LENGTH(content) <= ? THEN content ELSE NULL END AS content", maxSnapshotMessageBytes).
				Where("conversation_id = ? AND created_at >= ? AND created_at < ?", c.ID, from, until).
				Where("(role = ? OR role = ?) AND tool_calls IS NULL AND (tool_call_id IS NULL OR tool_call_id = '')", RoleUser, RoleAssistant).
				Where("TRIM(content) <> ''").Order("id ASC").Limit(maxSnapshotMessages + 1).Find(&messages).Error; err != nil {
				return err
			}
			if len(messages) == 0 || len(messages) > maxSnapshotMessages || slices.ContainsFunc(messages, func(m HistoryMessage) bool {
				return m.Content == "" || len(m.Content) > maxSnapshotMessageBytes
			}) {
				continue
			}
			result = append(result, ApprovedHistory{ConversationID: c.ID, UserID: c.UserID, Messages: messages})
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, knowledgeDBError(ctx, "read approved history", err)
	}
	return result, nil
}

// StageMinedQA commits only a complete run. Existing knowledge aliases and older
// kept rows take priority, then the first candidate in this run wins each key.
func (r *Repo) StageMinedQA(ctx context.Context, run string, candidates []QAExtraction) (int, error) {
	if len(candidates) == 0 {
		return 0, nil
	}
	if run == "" || len(run) > 64 {
		return 0, errors.New("invalid mining run key")
	}
	db := r.knowledgeDB(ctx)
	kept := 0
	stage := func(conn *gorm.DB) error {
		return conn.Transaction(func(tx *gorm.DB) error {
			var existing int64
			if err := tx.Model(&QAExtraction{}).Where("batch_no = ?", run).Count(&existing).Error; err != nil || existing > 0 {
				return err
			}
			rows := make([]QAExtraction, 0, len(candidates))
			for _, c := range candidates {
				rows = append(rows, QAExtraction{BatchNo: run, SourceRef: c.SourceRef, Question: c.Question, Answer: c.Answer, Status: QAExtracted})
			}
			if err := tx.CreateInBatches(&rows, 100).Error; err != nil {
				return err
			}
			seen := make(map[string]struct{})
			remember := func(question string) {
				if key := normalizedQuestion(question); key != "" {
					seen[key] = struct{}{}
				}
			}
			var chunks []KnowledgeChunk
			if err := tx.Select("id", "questions").FindInBatches(&chunks, 250, func(batch *gorm.DB, _ int) error {
				for _, chunk := range chunks {
					for q := range strings.SplitSeq(chunk.Questions, "\n") {
						remember(q)
					}
				}
				return nil
			}).Error; err != nil {
				return err
			}
			var previous []QAExtraction
			if err := tx.Select("id", "question").Where("status IN ?", []string{QAKept, QAApproved}).FindInBatches(&previous, 250, func(batch *gorm.DB, _ int) error {
				for _, row := range previous {
					remember(row.Question)
				}
				return nil
			}).Error; err != nil {
				return err
			}
			var winners []int64
			for _, row := range rows {
				key := normalizedQuestion(row.Question)
				if _, exists := seen[key]; key != "" && !exists {
					seen[key] = struct{}{}
					winners = append(winners, row.ID)
				}
			}
			for ids := range slices.Chunk(winners, 100) {
				if err := tx.Model(&QAExtraction{}).Where("id IN ?", ids).Update("status", QAKept).Error; err != nil {
					return err
				}
			}
			kept = len(winners)
			return tx.Model(&QAExtraction{}).Where("batch_no = ? AND status = ?", run, QAExtracted).Update("status", QADiscarded).Error
		})
	}
	var err error
	if db.Dialector.Name() == "mysql" {
		err = db.Connection(func(conn *gorm.DB) (err error) {
			const lock = "eihelp.kb.mining.dedup"
			var acquired sql.NullInt64
			if err := conn.Raw("SELECT GET_LOCK(?, 15)", lock).Row().Scan(&acquired); err != nil {
				return err
			}
			if !acquired.Valid || acquired.Int64 != 1 {
				return errors.New("another mining run is staging results")
			}
			defer func() {
				releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				var released sql.NullInt64
				releaseErr := conn.WithContext(releaseCtx).Raw("SELECT RELEASE_LOCK(?)", lock).Row().Scan(&released)
				if err == nil && (releaseErr != nil || !released.Valid || released.Int64 != 1) {
					err = errors.New("release mining lock")
				}
			}()
			return stage(conn)
		})
	} else {
		err = stage(db)
	}
	if err != nil {
		return 0, knowledgeDBError(ctx, "stage mined QA", err)
	}
	return kept, nil
}

func normalizedQuestion(q string) string {
	q = cases.Fold().String(norm.NFKC.String(q))
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, q)
}

func (r *Repo) ListQAExtractions(ctx context.Context, status string, after int64, limit int) ([]QAExtraction, error) {
	// The admin asks for a lookahead row beyond its maximum page size of 100.
	if after < 0 || limit < 1 || limit > 101 {
		return nil, ErrQAReviewInput
	}
	q := r.knowledgeDB(ctx).Where("id > ?", after)
	switch status {
	case "":
	case QAPending:
		q = q.Where("status = ? AND knowledge_chunk_id IS NOT NULL", QAKept)
	case QAKept:
		q = q.Where("status = ? AND knowledge_chunk_id IS NULL", QAKept)
	case QAExtracted, QADiscarded, QAApproved, QARejected:
		q = q.Where("status = ?", status)
	default:
		return nil, ErrQAReviewInput
	}
	rows := make([]QAExtraction, 0)
	if err := q.Order("id ASC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, knowledgeDBError(ctx, "list QA", err)
	}
	return rows, nil
}

// StartQAApproval locks staging rows and makes their stable knowledge chunks
// durable before publication. The staging state stays kept until finalization.
func (r *Repo) StartQAApproval(ctx context.Context, ids []int64) ([]int64, error) {
	var chunkIDs []int64
	err := r.updateQAReview(ctx, ids, func(tx *gorm.DB, row QAExtraction) error {
		switch row.Status {
		case QAApproved:
			return nil
		case QAKept:
		default:
			return fmt.Errorf("%w: staging ID %d", ErrQAReviewConflict, row.ID)
		}
		if row.KnowledgeChunkID != nil {
			chunkIDs = append(chunkIDs, *row.KnowledgeChunkID)
			return nil
		}
		source := "qa:" + strconv.FormatInt(row.ID, 10)
		var chunk KnowledgeChunk
		err := tx.Where("source_key = ?", source).Take(&chunk).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			kind := "qa"
			chunk = KnowledgeChunk{SourceKey: source, Category: "历史问答", Questions: row.Question, Answer: row.Answer, ContentType: &kind, VectorizeStatus: VectorPending}
			err = tx.Create(&chunk).Error
		}
		if err != nil {
			return err
		}
		if chunk.VectorizeStatus != VectorPending || chunk.Questions != row.Question || chunk.Answer != row.Answer {
			return fmt.Errorf("%w: conflicting knowledge chunk for staging ID %d", ErrQAReviewConflict, row.ID)
		}
		if err := tx.Model(&QAExtraction{}).Where("id = ?", row.ID).Update("knowledge_chunk_id", chunk.ID).Error; err != nil {
			return err
		}
		chunkIDs = append(chunkIDs, chunk.ID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return chunkIDs, nil
}

func (r *Repo) RejectQA(ctx context.Context, ids []int64) (int, error) {
	count := 0
	err := r.updateQAReview(ctx, ids, func(tx *gorm.DB, row QAExtraction) error {
		if row.Status == QARejected {
			return nil
		}
		if row.Status != QAKept || row.KnowledgeChunkID != nil {
			return fmt.Errorf("%w: staging ID %d", ErrQAReviewConflict, row.ID)
		}
		if err := tx.Model(&QAExtraction{}).Where("id = ?", row.ID).Update("status", QARejected).Error; err != nil {
			return err
		}
		count++
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (r *Repo) updateQAReview(ctx context.Context, ids []int64, update func(*gorm.DB, QAExtraction) error) error {
	ids, err := checkedQAIDs(ids, MaxQAReviewBatch)
	if err != nil || len(ids) == 0 {
		return err
	}
	err = r.knowledgeDB(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []QAExtraction
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", ids).Order("id ASC").Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) != len(ids) {
			return ErrQAReviewConflict
		}
		for _, row := range rows {
			if err := update(tx, row); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrQAReviewConflict) {
		return knowledgeDBError(ctx, "update QA review", err)
	}
	return err
}

func checkedQAIDs(ids []int64, max int) ([]int64, error) {
	if len(ids) > max {
		return nil, ErrQAReviewInput
	}
	out := slices.Clone(ids)
	slices.Sort(out)
	if len(out) > 0 && out[0] <= 0 {
		return nil, ErrQAReviewInput
	}
	return slices.Compact(out), nil
}
