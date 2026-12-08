package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// ErrDocumentChanged indicates that a proposed document does not match its stored version.
var ErrDocumentChanged = errors.New("knowledge document changed; replacement is not supported")

func (r *Repo) knowledgeDB(ctx context.Context) *gorm.DB {
	// Both rendered SQL and driver errors may contain authoritative knowledge text.
	return r.db.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).WithContext(ctx)
}

// AddDocuments inserts complete documents atomically and returns the number of new
// chunks. Each document must be passed in reading order with stable source keys.
// Stored documents are immutable, including their neighbor links.
func (r *Repo) AddDocuments(ctx context.Context, docs [][]KnowledgeChunk) (int, error) {
	ordered := make([][]KnowledgeChunk, 0, len(docs))
	seen := make(map[string]struct{})
	for _, doc := range docs {
		if len(doc) == 0 {
			continue
		}
		for _, chunk := range doc {
			key := chunk.SourceKey
			if len(key) == 0 || len(key) > 191 || slices.ContainsFunc([]byte(key), func(b byte) bool { return b < '!' || b > '~' }) {
				return 0, errors.New("invalid knowledge document source key")
			}
			if _, ok := seen[key]; ok {
				return 0, errors.New("duplicate knowledge document source key")
			}
			seen[key] = struct{}{}
		}
		ordered = append(ordered, doc)
	}
	if len(ordered) == 0 {
		return 0, nil
	}
	slices.SortFunc(ordered, func(a, b []KnowledgeChunk) int { return cmp.Compare(a[0].SourceKey, b[0].SourceKey) })

	db := r.knowledgeDB(ctx)
	var err error
	for range 3 {
		added := 0
		err = db.Transaction(func(tx *gorm.DB) error {
			for _, doc := range ordered {
				n, err := addKnowledgeDocument(tx, doc)
				if err != nil {
					return err
				}
				added += n
			}
			return nil
		})
		if err == nil {
			return added, nil
		}
		if errors.Is(err, ErrDocumentChanged) {
			return 0, err
		}
		// Concurrent imports may race to insert the same key. On a fresh
		// transaction, compare the winner's committed document with this input.
		var mysqlErr *mysql.MySQLError
		if !errors.As(err, &mysqlErr) || (mysqlErr.Number != 1062 && mysqlErr.Number != 1213) {
			break
		}
	}
	return 0, knowledgeDBError(ctx, "persist knowledge documents", err)
}

func addKnowledgeDocument(tx *gorm.DB, doc []KnowledgeChunk) (int, error) {
	keys := make([]string, len(doc))
	for i, chunk := range doc {
		keys[i] = chunk.SourceKey
	}
	var saved []KnowledgeChunk
	// Snapshot reads avoid locking gaps on source keys that are not present yet.
	for batch := range slices.Chunk(keys, 256) {
		var rows []KnowledgeChunk
		if err := tx.Where("source_key IN ?", batch).Find(&rows).Error; err != nil {
			return 0, err
		}
		saved = append(saved, rows...)
	}
	if len(saved) > 0 {
		if len(saved) != len(doc) {
			return 0, ErrDocumentChanged
		}
		byKey := make(map[string]KnowledgeChunk, len(saved))
		for _, chunk := range saved {
			byKey[chunk.SourceKey] = chunk
		}
		for i, chunk := range doc {
			row := byKey[chunk.SourceKey]
			prev, next := int64(0), int64(0)
			if i > 0 {
				prev = byKey[doc[i-1].SourceKey].ID
			}
			if i+1 < len(doc) {
				next = byKey[doc[i+1].SourceKey].ID
			}
			if row.Category != chunk.Category || row.Questions != chunk.Questions || row.Answer != chunk.Answer ||
				!equalKnowledgeValue(row.SectionPath, chunk.SectionPath) || !equalKnowledgeValue(row.ContentType, chunk.ContentType) ||
				row.IsKeyClause != chunk.IsKeyClause || !matchesKnowledgeLink(row.PrevChunkID, prev) || !matchesKnowledgeLink(row.NextChunkID, next) {
				return 0, ErrDocumentChanged
			}
		}
		return 0, nil
	}

	var prev *int64
	for _, chunk := range doc {
		row := KnowledgeChunk{
			SourceKey: chunk.SourceKey, Category: chunk.Category, Questions: chunk.Questions, Answer: chunk.Answer,
			SectionPath: chunk.SectionPath, ContentType: chunk.ContentType, IsKeyClause: chunk.IsKeyClause,
			PrevChunkID: prev, VectorizeStatus: VectorPending,
		}
		if err := tx.Create(&row).Error; err != nil {
			return 0, err
		}
		if prev != nil {
			if err := tx.Model(&KnowledgeChunk{}).Where("id = ?", *prev).UpdateColumn("next_chunk_id", row.ID).Error; err != nil {
				return 0, err
			}
		}
		prev = &row.ID
	}
	return len(doc), nil
}

func equalKnowledgeValue[T comparable](a, b *T) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

func matchesKnowledgeLink(link *int64, id int64) bool {
	if id == 0 {
		return link == nil
	}
	return link != nil && *link == id
}

// PendingKnowledge returns up to limit eligible pending chunks in ascending ID
// order. A nil scope selects any ID; a non-nil empty scope selects none.
func (r *Repo) PendingKnowledge(ctx context.Context, onlyIDs []int64, limit int) ([]KnowledgeChunk, error) {
	if onlyIDs != nil && len(onlyIDs) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		return nil, errors.New("pending knowledge limit must be positive")
	}
	db := r.knowledgeDB(ctx)
	blocked := db.Model(&QAExtraction{}).Select("1").Where("knowledge_chunk_id = knowledge_chunks.id AND status NOT IN ?", []string{QAKept, QAApproved})
	query := db.Where("vectorize_status = ? AND NOT EXISTS (?)", VectorPending, blocked)
	if onlyIDs != nil {
		query = query.Where("id IN ?", onlyIDs)
	}
	var rows []KnowledgeChunk
	if err := query.Order("id").Limit(limit).Find(&rows).Error; err != nil {
		return nil, knowledgeDBError(ctx, "list pending knowledge", err)
	}
	return rows, nil
}

// FinalizeKnowledge atomically marks one flushed chunk done and its linked
// staging row approved. It reports whether the chunk transitioned in this call.
func (r *Repo) FinalizeKnowledge(ctx context.Context, id int64) (bool, error) {
	db := r.knowledgeDB(ctx)
	var opts []*sql.TxOptions
	if db.Dialector.Name() == "mysql" {
		// Do not gap-lock the association index for document chunks with no staging row.
		opts = append(opts, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	}
	finalized := false
	err := db.Transaction(func(tx *gorm.DB) error {
		lock := clause.Locking{Strength: "UPDATE"}
		// Review takes the same staging-before-knowledge lock order. Keep each
		// chunk in its own transaction so finalization cannot span staging locks.
		var stage QAExtraction
		if err := tx.Clauses(lock).Select("id", "status").Where("knowledge_chunk_id = ?", id).Limit(1).Find(&stage).Error; err != nil {
			return err
		}
		if stage.ID != 0 && stage.Status != QAKept && stage.Status != QAApproved {
			return errors.New("staged knowledge is not eligible for publication")
		}
		vectorID := strconv.FormatInt(id, 10)
		update := tx.Model(&KnowledgeChunk{}).Where("id = ? AND vectorize_status = ?", id, VectorPending).
			Updates(map[string]any{"vectorize_status": VectorDone, "vector_id": vectorID})
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected == 0 {
			return nil
		}
		if stage.ID != 0 && stage.Status == QAKept {
			if err := tx.Model(&QAExtraction{}).Where("id = ?", stage.ID).Update("status", QAApproved).Error; err != nil {
				return err
			}
		}
		finalized = true
		return nil
	}, opts...)
	if err != nil {
		return false, knowledgeDBError(ctx, "finalize knowledge", err)
	}
	return finalized, nil
}

// ListPublishedKnowledge returns all finalized (done) knowledge chunks in
// ascending ID order for full index rebuilds.
func (r *Repo) ListPublishedKnowledge(ctx context.Context) ([]KnowledgeChunk, error) {
	db := r.knowledgeDB(ctx)
	var rows []KnowledgeChunk
	if err := db.Where("vectorize_status = ?", VectorDone).Order("id").Find(&rows).Error; err != nil {
		return nil, knowledgeDBError(ctx, "list published knowledge", err)
	}
	return rows, nil
}

func knowledgeDBError(ctx context.Context, op string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", op, ctx.Err())
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return fmt.Errorf("%s: %w (MySQL error %d)", op, ErrDB, mysqlErr.Number)
	}
	return fmt.Errorf("%s: %w", op, ErrDB)
}
