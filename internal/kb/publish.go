package kb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/milvus-io/milvus/pkg/v2/util/merr"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// A Milvus flush is collection-wide and rate-limited. Amortize it over several
// embedding batches while bounding the pending rows held in memory.
const maxPublishBatch = 8 * maxEmbedBatch

// TextEmbedder embeds a batch in input order, with one vector per text.
type TextEmbedder interface {
	Embed(ctx context.Context, inputs []string) ([][]float32, error)
}

// WriteIndex acknowledges an upsert of every supplied row, then confirms its
// durability on Flush. Upsert must replace a previous write with the same ID.
type WriteIndex interface {
	Upsert(ctx context.Context, rows []VectorRow) error
	Flush(ctx context.Context) error
}

// DeleteIndex is optionally implemented by vector indexes that support rollback deletion by ID.
type DeleteIndex interface {
	DeleteByIDs(ctx context.Context, ids []int64) error
}

// Publisher copies authoritative pending chunks to the vector index.
type Publisher struct {
	Repo     *store.Repo
	Embedder TextEmbedder
	Index    WriteIndex
	// AfterUpsert optionally interrupts the flow before the batch is flushed.
	AfterUpsert func() error
}

// DeleteVectors best-effort removes previously upserted chunk IDs from the vector index.
func (p Publisher) DeleteVectors(ctx context.Context, ids []int64) error {
	if len(ids) == 0 || p.Index == nil {
		return nil
	}
	del, ok := p.Index.(DeleteIndex)
	if !ok {
		return nil
	}
	return del.DeleteByIDs(ctx, ids)
}

// Resume publishes pending chunks and returns the number newly finalized by
// this call, including earlier successes on error. Nil selects any pending
// chunks; a non-nil empty slice deliberately does nothing.
func (p Publisher) Resume(ctx context.Context, onlyIDs []int64) (int, error) {
	if onlyIDs != nil && len(onlyIDs) == 0 {
		return 0, nil
	}
	if p.Repo == nil || p.Embedder == nil || p.Index == nil {
		return 0, errors.New("publisher requires a repository, embedder, and index")
	}
	if onlyIDs != nil {
		ids := slices.Clone(onlyIDs)
		slices.Sort(ids)
		var total int
		for batch := range slices.Chunk(slices.Compact(ids), maxPublishBatch) {
			_, done, err := p.publishPendingBatch(ctx, batch)
			total += done
			if err != nil {
				return total, err
			}
		}
		return total, nil
	}

	var total int
	for {
		found, done, err := p.publishPendingBatch(ctx, nil)
		total += done
		if err != nil || !found {
			return total, err
		}
	}
}

// RepublishAll re-embeds and upserts all already-published (done) MySQL chunks
// into Milvus without modifying MySQL rows or primary keys (used by kb rebuild).
func (p Publisher) RepublishAll(ctx context.Context) (int, error) {
	if p.Repo == nil || p.Embedder == nil || p.Index == nil {
		return 0, errors.New("publisher requires a repository, embedder, and index")
	}
	published, err := p.Repo.ListPublishedKnowledge(ctx)
	if err != nil || len(published) == 0 {
		return 0, err
	}
	total := 0
	for batch := range slices.Chunk(published, maxPublishBatch) {
		batchCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		for sub := range slices.Chunk(batch, maxEmbedBatch) {
			if err := p.upsertBatch(batchCtx, sub); err != nil {
				cancel()
				return total, err
			}
		}
		if err := flushKnowledge(batchCtx, p.Index); err != nil {
			cancel()
			return total, fmt.Errorf("flush rebuilt knowledge: %w", err)
		}
		cancel()
		total += len(batch)
	}
	return total, nil
}

func (p Publisher) publishPendingBatch(ctx context.Context, scope []int64) (found bool, done int, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	pending, err := p.Repo.PendingKnowledge(ctx, scope, maxPublishBatch)
	if err != nil || len(pending) == 0 {
		return false, 0, err
	}
	for batch := range slices.Chunk(pending, maxEmbedBatch) {
		if err := p.upsertBatch(ctx, batch); err != nil {
			return true, 0, err
		}
	}
	if err := flushKnowledge(ctx, p.Index); err != nil {
		return true, 0, fmt.Errorf("flush pending knowledge: %w", err)
	}
	for _, chunk := range pending {
		finalized, err := p.Repo.FinalizeKnowledge(ctx, chunk.ID)
		if err != nil {
			return true, done, fmt.Errorf("finalize chunk %d: %w", chunk.ID, err)
		}
		if finalized {
			done++
		}
	}
	return true, done, nil
}

func flushKnowledge(ctx context.Context, index WriteIndex) error {
	// Milvus can limit collection flushes to one per 10 seconds. Retry only
	// the explicit throttling response; other failures leave the batch pending.
	for delay := 2 * time.Second; ; delay *= 2 {
		err := index.Flush(ctx)
		if delay > 8*time.Second || !errors.Is(err, merr.ErrServiceRateLimit) {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (p Publisher) upsertBatch(ctx context.Context, pending []store.KnowledgeChunk) error {
	texts := make([]string, len(pending))
	for i, chunk := range pending {
		texts[i] = chunk.Category + "\n" + chunk.Questions + "\n" + chunk.Answer
	}
	vectors, err := p.Embedder.Embed(ctx, texts)
	if err != nil {
		return fmt.Errorf("embed pending knowledge: %w", err)
	}
	if len(vectors) != len(pending) {
		return errors.New("embedding count does not match pending knowledge batch")
	}
	rows := make([]VectorRow, len(pending))
	for i, chunk := range pending {
		if len(vectors[i]) != EmbeddingDimension {
			return fmt.Errorf("invalid embedding dimension for chunk %d", chunk.ID)
		}
		var sp, ct string
		if chunk.SectionPath != nil {
			sp = *chunk.SectionPath
		}
		if chunk.ContentType != nil {
			ct = *chunk.ContentType
		}
		rows[i] = VectorRow{
			ID:          chunk.ID,
			Vector:      vectors[i],
			Text:        texts[i],
			Question:    chunk.Questions,
			Answer:      chunk.Answer,
			Category:    chunk.Category,
			SectionPath: sp,
			ContentType: ct,
		}
	}
	if err := p.Index.Upsert(ctx, rows); err != nil {
		return fmt.Errorf("upsert pending knowledge: %w", err)
	}
	if p.AfterUpsert != nil {
		if err := p.AfterUpsert(); err != nil {
			return fmt.Errorf("after knowledge upsert: %w", err)
		}
	}
	return nil
}
