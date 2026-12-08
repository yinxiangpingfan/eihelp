package flywheel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const (
	MaxNormalizedQuestionRunes = 512
	MaxApprovedAnswerRunes     = 4000
)

var (
	// ErrPublisherUnavailable 表示嵌入服务或 Milvus 未就绪,暂时无法审核写回知识库(对应 HTTP 503)。
	ErrPublisherUnavailable = errors.New("知识库发布器未就绪(请检查嵌入服务与 Milvus 连接)")
	// ErrInputTooLong 表示标准问题或核准答案超过允许长度(对应 HTTP 400)。
	ErrInputTooLong = errors.New("输入内容超过长度限制")
	// ErrPublishFailed 表示写入知识库或向量化入 Milvus 失败(已回滚 pending 行与幽灵向量,状态保持待审可安全重试)。
	ErrPublishFailed = errors.New("写回知识库失败(请检查嵌入上游或 Milvus),状态保持待审可重试")
	// ErrApprovedConcurrentConflict 表示知识库已写入但审核状态已被他人并发变更,需人工核对。
	ErrApprovedConcurrentConflict = errors.New("状态已被他人变更;知识已写入,请人工核对")
)

// ChunkPublisher 抽象 ch03 向量化发布器(*kb.Publisher 天然满足),便于单测注入失败场景。
type ChunkPublisher interface {
	Resume(ctx context.Context, onlyIDs []int64) (int, error)
}

// VectorDeleter 是可选的向量回滚接口(*kb.Publisher 天然满足),用于在发布半失败时清理 Milvus 幽灵向量。
type VectorDeleter interface {
	DeleteVectors(ctx context.Context, ids []int64) error
}

// ReviewStore 抽象审核后台所需的仓储能力(*store.Repo 天然满足)。
type ReviewStore interface {
	ListReviewQueue(ctx context.Context, status string) ([]store.ReviewQueueItem, error)
	CountUnmatchedLowConf(ctx context.Context) (int64, error)
	GetReviewDetail(ctx context.Context, reviewID int64) (*store.ReviewQueueItem, []store.LowConfidenceQuestion, error)
	UpdateReviewStatus(ctx context.Context, reviewID int64, status string, approvedAnswer *string, normalizedOverride ...string) (bool, error)
	InsertPendingFlywheelChunk(ctx context.Context, reviewID int64, question, answer string, isKeyClause bool) (int64, error)
	DeleteKnowledgeChunks(ctx context.Context, ids []int64) error
}

// ReviewDetail 是单个缺口详情及其归并原话流水。
type ReviewDetail struct {
	Item store.ReviewQueueItem         `json:"item"`
	Raws []store.LowConfidenceQuestion `json:"raws"`
}

// ApproveResult 汇报审核通过写回知识库的 chunk ID。
type ApproveResult struct {
	ReviewID int64   `json:"review_id"`
	ChunkIDs []int64 `json:"chunk_ids"`
}

// ReviewService 负责飞轮待审队列的查询、驳回与审核通过同步写回知识库(含失败整体回滚与并发防双击)。
type ReviewService struct {
	Store     ReviewStore
	Publisher ChunkPublisher
	Pipeline  *Pipeline // 可选: 供后台「立即归并」按钮触发

	approveMu     sync.Mutex
	activeApprove map[int64]struct{}
}

func (s *ReviewService) tryAcquireApprove(reviewID int64) (func(), bool) {
	s.approveMu.Lock()
	defer s.approveMu.Unlock()
	if s.activeApprove == nil {
		s.activeApprove = make(map[int64]struct{})
	}
	if _, busy := s.activeApprove[reviewID]; busy {
		return nil, false
	}
	s.activeApprove[reviewID] = struct{}{}
	return func() {
		s.approveMu.Lock()
		delete(s.activeApprove, reviewID)
		s.approveMu.Unlock()
	}, true
}

// ListQueue 返回待审队列列表与尚未归并的问题数。
func (s *ReviewService) ListQueue(ctx context.Context, status string) ([]store.ReviewQueueItem, int64, error) {
	if s == nil || s.Store == nil {
		return nil, 0, errors.New("审核服务未初始化")
	}
	items, err := s.Store.ListReviewQueue(ctx, status)
	if err != nil {
		return nil, 0, err
	}
	unmatched, err := s.Store.CountUnmatchedLowConf(ctx)
	if err != nil {
		slog.Warn("统计未归并低置信度问题数失败", "err", err)
	}
	return items, unmatched, nil
}

// Detail 返回指定缺口详情及归并进来的原话与召回快照。
func (s *ReviewService) Detail(ctx context.Context, reviewID int64) (*ReviewDetail, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("审核服务未初始化")
	}
	item, raws, err := s.Store.GetReviewDetail(ctx, reviewID)
	if err != nil {
		return nil, err
	}
	return &ReviewDetail{Item: *item, Raws: raws}, nil
}

// Approve 审核通过: 校验长度与待审状态 → 按 reviewID 互斥防双击 → 写 pending knowledge_chunks →
// 同步调用 ch03 Publisher 向量化入 Milvus(失败则同时回滚 Milvus 幽灵向量与 MySQL pending 行,保持待审可重试) →
// 使用脱离取消的短超时上下文原子更新 review_status='通过' 并同步回写改写后的标准问题。
func (s *ReviewService) Approve(ctx context.Context, reviewID int64, approvedAnswer string, normalizedOverride string) (*ApproveResult, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("审核服务未初始化")
	}
	if s.Publisher == nil {
		return nil, ErrPublisherUnavailable
	}
	ans := strings.TrimSpace(approvedAnswer)
	if ans == "" {
		return nil, store.ErrEmptyApprovedAnswer
	}
	if utf8.RuneCountInString(ans) > MaxApprovedAnswerRunes {
		return nil, fmt.Errorf("%w: 核准答案不能超过 %d 字", ErrInputTooLong, MaxApprovedAnswerRunes)
	}
	norm := strings.TrimSpace(normalizedOverride)
	if utf8.RuneCountInString(norm) > MaxNormalizedQuestionRunes {
		return nil, fmt.Errorf("%w: 标准问题不能超过 %d 字", ErrInputTooLong, MaxNormalizedQuestionRunes)
	}

	release, ok := s.tryAcquireApprove(reviewID)
	if !ok {
		return nil, fmt.Errorf("%w: 该条缺口正在审核发布中", store.ErrReviewConflict)
	}
	defer release()

	item, _, err := s.Store.GetReviewDetail(ctx, reviewID)
	if err != nil {
		return nil, err
	}
	if item.ReviewStatus != store.ReviewStatusPending {
		return nil, fmt.Errorf("%w: 当前状态为「%s」", store.ErrReviewConflict, item.ReviewStatus)
	}

	question := norm
	if question == "" {
		question = item.NormalizedQuestion
	}
	isKey := kb.IsKeyClauseText(question, ans)

	chunkID, err := s.Store.InsertPendingFlywheelChunk(ctx, reviewID, question, ans, isKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublishFailed, err)
	}
	chunkIDs := []int64{chunkID}

	if _, err := s.Publisher.Resume(ctx, chunkIDs); err != nil {
		slog.Error("审核写回知识库向量化失败,准备回滚 Milvus 向量与 MySQL pending 行", "review_id", reviewID, "chunk_id", chunkID, "err", err)
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if del, ok := s.Publisher.(VectorDeleter); ok {
			if delErr := del.DeleteVectors(rbCtx, chunkIDs); delErr != nil {
				slog.Error("回滚 Milvus 幽灵向量失败(需人工清理)", "review_id", reviewID, "chunk_id", chunkID, "err", delErr)
			}
		}
		if rbErr := s.Store.DeleteKnowledgeChunks(rbCtx, chunkIDs); rbErr != nil {
			slog.Error("回滚 pending chunk 失败(需人工清理)", "review_id", reviewID, "chunk_id", chunkID, "err", rbErr)
		}
		return nil, fmt.Errorf("%w: %v", ErrPublishFailed, err)
	}

	// 知识库已发布生效,状态更新脱离 HTTP 请求取消信号,避免客户端断连造成「已入库但卡待审」。
	updateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	updated, err := s.Store.UpdateReviewStatus(updateCtx, reviewID, store.ReviewStatusApproved, &ans, norm)
	if err != nil {
		return nil, err
	}
	if !updated {
		slog.Warn("审核状态更新落空(并发变更),知识已写入需人工核对", "review_id", reviewID, "chunk_ids", chunkIDs)
		return nil, ErrApprovedConcurrentConflict
	}

	slog.Info("review_approved_and_published", "review_id", reviewID, "chunk_ids", chunkIDs)
	return &ApproveResult{ReviewID: reviewID, ChunkIDs: chunkIDs}, nil
}

// Reject 审核驳回(仅待审状态可驳回,驳回即终审)。
func (s *ReviewService) Reject(ctx context.Context, reviewID int64) error {
	if s == nil || s.Store == nil {
		return errors.New("审核服务未初始化")
	}
	updated, err := s.Store.UpdateReviewStatus(ctx, reviewID, store.ReviewStatusRejected, nil)
	if err != nil {
		return err
	}
	if !updated {
		if _, _, err := s.Store.GetReviewDetail(ctx, reviewID); err != nil {
			return err
		}
		return store.ErrReviewConflict
	}
	return nil
}

// TriggerBatch 供审核后台「立即归并」按钮手动触发一轮飞轮批处理。
func (s *ReviewService) TriggerBatch(ctx context.Context, limit int) (RunStats, error) {
	if s == nil || s.Pipeline == nil {
		return RunStats{}, errors.New("飞轮批处理流水线未初始化")
	}
	return s.Pipeline.ProcessPending(ctx, limit)
}
