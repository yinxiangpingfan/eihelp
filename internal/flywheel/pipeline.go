// Package flywheel 实现 ch09 数据飞轮闭环:
//   1. 飞轮批处理流水线(Pipeline): 扫 low_confidence_questions(matched_review_id IS NULL) →
//      单次 LLM 结构化调用完成标准化+查重+示例答案 → 串行写入/归并 review_queue 并回写游标;
//   2. 审核写回服务(ReviewService): 列表/详情/驳回/通过(通过时同步走 ch03 落库与 Milvus 向量化,失败回滚)。
package flywheel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/cloudwego/eino/components/model"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const (
	defaultBatchLimit   = 50
	maxCandidateWindow  = 200
)

// NormalizeResult 是模型单次调用输出的标准化 + 查重 + 示例答案结果。
type NormalizeResult struct {
	NormalizedQuestion string `json:"normalized_question"`
	MatchedQuestionID  *int64 `json:"matched_question_id"`
	AISuggestedAnswer  string `json:"ai_suggested_answer"`
}

// Normalizer 抽象飞轮单次标准化+查重模型调用,便于单测注入 stub。
type Normalizer interface {
	NormalizeAndMatch(ctx context.Context, rawQuestion string, candidates []store.ReviewCandidate) (NormalizeResult, error)
}

// LLMNormalizer 使用 Eino ChatModel + flywheel.md 模板完成单次结构化标准化与查重。
type LLMNormalizer struct {
	Model     model.BaseChatModel
	Templates *prompt.Templates
}

// NormalizeAndMatch 调一次模型同时完成问题标准化、语义查重与示例答案生成。
func (n LLMNormalizer) NormalizeAndMatch(ctx context.Context, rawQuestion string, candidates []store.ReviewCandidate) (NormalizeResult, error) {
	if n.Model == nil || n.Templates == nil {
		return NormalizeResult{}, errors.New("LLMNormalizer 缺少 Model 或 Templates")
	}
	var cb strings.Builder
	for i, c := range candidates {
		if i > 0 {
			cb.WriteByte('\n')
		}
		fmt.Fprintf(&cb, "- id=%d: %s", c.ID, c.NormalizedQuestion)
	}
	msgs, err := n.Templates.Flywheel.Format(ctx, n.Templates.FlywheelVars(rawQuestion, cb.String()))
	if err != nil {
		return NormalizeResult{}, fmt.Errorf("渲染飞轮模板失败: %w", err)
	}
	resp, err := n.Model.Generate(ctx, msgs)
	if err != nil {
		return NormalizeResult{}, fmt.Errorf("调用飞轮标准化模型失败: %w", err)
	}
	if resp == nil {
		return NormalizeResult{}, errors.New("飞轮标准化模型返回空响应")
	}
	return parseNormalizeJSON(resp.Content)
}

func parseNormalizeJSON(raw string) (NormalizeResult, error) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "```") {
		text = strings.TrimPrefix(text, "```json")
		text = strings.TrimPrefix(text, "```")
		text = strings.TrimSuffix(text, "```")
		text = strings.TrimSpace(text)
	}
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start >= 0 && end > start {
		text = text[start : end+1]
	}
	var res NormalizeResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		return NormalizeResult{}, fmt.Errorf("解析飞轮 JSON 失败: %w", err)
	}
	res.NormalizedQuestion = strings.TrimSpace(res.NormalizedQuestion)
	res.AISuggestedAnswer = strings.TrimSpace(res.AISuggestedAnswer)
	if res.NormalizedQuestion == "" && res.MatchedQuestionID == nil {
		return NormalizeResult{}, errors.New("normalized_question 与 matched_question_id 不能同时为空")
	}
	return res, nil
}

// PipelineStore 抽象飞轮批处理所需的最小仓储契约(*store.Repo 天然满足)。
type PipelineStore interface {
	AcquireFlywheelLock(ctx context.Context) (func(), error)
	FetchUnmatchedLowConf(ctx context.Context, limit int) ([]store.LowConfidenceQuestion, error)
	ListReviewCandidates(ctx context.Context, limit int) ([]store.ReviewCandidate, error)
	ApplyFlywheelMatch(ctx context.Context, lowConfID int64, matchedReviewID *int64, normalizedQ string, aiSuggested *string) (int64, bool, error)
}

// RunStats 汇报一轮飞轮批处理的统计结果。
type RunStats struct {
	Processed int  `json:"processed"`
	Created   int  `json:"created"`
	Merged    int  `json:"merged"`
	Skipped   int  `json:"skipped"`
	Truncated bool `json:"truncated,omitempty"`
}

// Pipeline 负责将低置信度问题池中未归并记录串行标准化、查重并落入待审队列。
// 内置互斥锁保证同一进程内不会并发执行 ProcessPending(保护串行查重语义)。
type Pipeline struct {
	Store      PipelineStore
	Normalizer Normalizer

	mu sync.Mutex
}

// ProcessPending 扫未归并条目(matched_review_id IS NULL),严格串行逐条标准化与查重。
// 游标幂等: 每处理完一条立刻回写 matched_review_id; 解析失败或模型返回幻觉 ID 时跳过并留待下轮重试。
func (p *Pipeline) ProcessPending(ctx context.Context, limit int) (RunStats, error) {
	if p == nil || p.Store == nil || p.Normalizer == nil {
		return RunStats{}, errors.New("飞轮流水线未配置 Store 或 Normalizer")
	}
	if limit <= 0 {
		limit = defaultBatchLimit
	}
	if !p.mu.TryLock() {
		return RunStats{}, store.ErrFlywheelBusy
	}
	defer p.mu.Unlock()

	releaseLock, err := p.Store.AcquireFlywheelLock(ctx)
	if err != nil {
		return RunStats{}, err
	}
	defer releaseLock()

	rows, err := p.Store.FetchUnmatchedLowConf(ctx, limit)
	if err != nil {
		return RunStats{}, err
	}
	var stats RunStats
	for _, row := range rows {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		// 每条现拉 200+1 条全状态候选: 同批刚新建的缺口下一条立刻可见; >200 才判定截断不误报。
		fetched, err := p.Store.ListReviewCandidates(ctx, maxCandidateWindow+1)
		if err != nil {
			return stats, err
		}
		truncated := len(fetched) > maxCandidateWindow
		if truncated {
			stats.Truncated = true
			fetched = fetched[:maxCandidateWindow]
		}
		candSet := make(map[int64]struct{}, len(fetched))
		for _, c := range fetched {
			candSet[c.ID] = struct{}{}
		}

		res, err := p.Normalizer.NormalizeAndMatch(ctx, row.RawQuestion, fetched)
		if err != nil {
			slog.Warn("flywheel 标准化/查重失败(跳过,下轮重试)", "lcq_id", row.ID, "err", err)
			stats.Skipped++
			continue
		}

		if res.MatchedQuestionID != nil {
			mid := *res.MatchedQuestionID
			if _, ok := candSet[mid]; !ok {
				// 防结构化输出幻觉 ID: 候选里不存在时绝不误加计数,跳过保留游标待重试。
				slog.Warn("flywheel 命中幻觉候选 id(跳过,下轮重试)", "lcq_id", row.ID, "matched_id", mid)
				stats.Skipped++
				continue
			}
		} else if strings.TrimSpace(res.NormalizedQuestion) == "" {
			slog.Warn("flywheel 标准化结果为空(跳过,下轮重试)", "lcq_id", row.ID)
			stats.Skipped++
			continue
		}

		var suggested *string
		if s := strings.TrimSpace(res.AISuggestedAnswer); s != "" {
			suggested = &s
		}
		// 单事务原子写入/累加 review_queue 并条件回写 matched_review_id IS NULL,事务提交后再记统计。
		reviewID, created, err := p.Store.ApplyFlywheelMatch(ctx, row.ID, res.MatchedQuestionID, res.NormalizedQuestion, suggested)
		if err != nil {
			if errors.Is(err, store.ErrLowConfAlreadyMatch) {
				slog.Info("flywheel 该条已被并发任务抢先归并,跳过", "lcq_id", row.ID)
				continue
			}
			slog.Warn("flywheel 原子落库失败(跳过,下轮重试)", "lcq_id", row.ID, "err", err)
			stats.Skipped++
			continue
		}

		stats.Processed++
		action := "归并"
		if created {
			stats.Created++
			action = "新建"
		} else {
			stats.Merged++
		}
		slog.Info("flywheel_processed",
			"lcq_id", row.ID,
			"review_id", reviewID,
			"action", action,
			"candidates_truncated", truncated,
		)
	}
	return stats, nil
}
