package kb

import (
	"context"
	"errors"

	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// ReviewService persists the operator's decision before invoking the publisher.
type ReviewService struct {
	Repo      *store.Repo
	Publisher *Publisher
}

func (s ReviewService) List(ctx context.Context, status string, after int64, limit int) ([]store.QAExtraction, error) {
	if s.Repo == nil {
		return nil, errors.New("review requires a repository")
	}
	return s.Repo.ListQAExtractions(ctx, status, after, limit)
}

// Approve returns the number of newly finalized chunks. A publication error can
// leave approved-for-publication rows pending, and retrying their IDs is safe.
func (s ReviewService) Approve(ctx context.Context, ids []int64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	if s.Repo == nil || s.Publisher == nil {
		return 0, errors.New("approval requires a repository and publisher")
	}
	chunkIDs, err := s.Repo.StartQAApproval(ctx, ids)
	if err != nil || len(chunkIDs) == 0 {
		return 0, err
	}
	return s.Publisher.Resume(ctx, chunkIDs)
}

func (s ReviewService) Reject(ctx context.Context, ids []int64) (int, error) {
	if s.Repo == nil {
		return 0, errors.New("review requires a repository")
	}
	return s.Repo.RejectQA(ctx, ids)
}
