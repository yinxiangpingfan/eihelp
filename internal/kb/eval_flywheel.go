package kb

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// FlywheelEvalResult 是 ch09 自动化评估流水线单轮结果(仅跑线上主策略 hybrid_rerank)。
type FlywheelEvalResult struct {
	DatasetSize int                `json:"dataset_size"`
	Metrics     map[string]float64 `json:"metrics"`
	Errors      []string           `json:"errors,omitempty"`
}

// RunFlywheel 复用 ch04 评估集与同口径指标函数,只跑线上策略 hybrid_rerank:
// 产出 recall_at_5、mrr、faithfulness、refusal_rate(D 桶拒答率)。
func (r EvalRunner) RunFlywheel(ctx context.Context, samples []EvalSample) (FlywheelEvalResult, error) {
	recallK := r.RecallK
	if recallK <= 0 {
		recallK = DefaultRecallK
	}
	topK := r.TopK
	if topK <= 0 {
		topK = DefaultEvalTopK
	}
	retrConc := r.RetrConcurrency
	if retrConc <= 0 {
		retrConc = 6
	}
	genConc := r.GenConcurrency
	if genConc <= 0 {
		genConc = 8
	}
	callTimeout := r.CallTimeout
	if callTimeout <= 0 {
		callTimeout = 45 * time.Second
	}

	var graded, absent []EvalSample
	for _, s := range samples {
		if s.ShouldRefuse || s.Bucket == EvalAbsentBucket {
			absent = append(absent, s)
		} else {
			graded = append(graded, s)
		}
	}

	// Stage 1: hybrid_rerank 检索可答桶,算 Recall@K 与 MRR
	hitsByID := make(map[string][]VectorHit, len(graded))
	var hitsMu sync.Mutex
	var firstErr error
	var errOnce sync.Once
	sem := make(chan struct{}, retrConc)
	var wg sync.WaitGroup
	var retrDone atomic.Int64

	for _, s := range graded {
		wg.Add(1)
		go func(s EvalSample) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() {
					<-sem
					if n := retrDone.Add(1); len(graded) >= 50 && (n%50 == 0 || int(n) == len(graded)) {
						fmt.Fprintf(os.Stderr, "[eval-flywheel] retrieval progress: %d/%d\n", n, len(graded))
					}
				}()
			case <-ctx.Done():
				return
			}
			var hits []VectorHit
			var err error
			for attempt := 0; attempt < 5; attempt++ {
				if attempt > 0 {
					backoff := time.Duration(1<<uint(attempt)) * time.Second
					if backoff > 16*time.Second {
						backoff = 16 * time.Second
					}
					select {
					case <-time.After(backoff):
					case <-ctx.Done():
						return
					}
				}
				tctx, cancel := context.WithTimeout(ctx, callTimeout)
				hits, err = r.Retriever.Search(tctx, SearchRequest{
					Query:    s.Query,
					BM25Text: s.Query,
					Strategy: StrategyHybridRerank,
					TopK:     topK,
				})
				cancel()
				if err == nil || ctx.Err() != nil {
					break
				}
			}
			if err != nil {
				errOnce.Do(func() { firstErr = fmt.Errorf("hybrid_rerank search %s: %w", s.ID, err) })
				return
			}
			hitsMu.Lock()
			hitsByID[s.ID] = hits
			hitsMu.Unlock()
		}(s)
	}
	wg.Wait()
	if firstErr != nil {
		return FlywheelEvalResult{}, firstErr
	}
	if ctx.Err() != nil {
		return FlywheelEvalResult{}, ctx.Err()
	}

	var recallSum, mrrSum float64
	for _, s := range graded {
		rec, mrr := ScoreRetrieval(hitsByID[s.ID], s, recallK)
		recallSum += rec
		mrrSum += mrr
	}
	var recallRate, mrrRate float64
	if len(graded) > 0 {
		recallRate = recallSum / float64(len(graded))
		mrrRate = mrrSum / float64(len(graded))
	}

	// Stage 2: 生成 + 忠实度裁判(可答桶) 与 线上拒答率(D_absent)
	var mu sync.Mutex
	var faithfulCount, faithEvaluated int
	var refusedCount, refusalEvaluated int
	var errs []string
	var genDone atomic.Int64
	totalGen := int64(len(graded) + len(absent))
	gsem := make(chan struct{}, genConc)

	if r.AnswerModel != nil && r.JudgeModel != nil {
		for _, s := range graded {
			wg.Add(1)
			go func(s EvalSample) {
				defer wg.Done()
				select {
				case gsem <- struct{}{}:
					defer func() {
						<-gsem
						if n := genDone.Add(1); totalGen >= 50 && (n%50 == 0 || n == totalGen) {
							fmt.Fprintf(os.Stderr, "[eval-flywheel] generation/refusal progress: %d/%d\n", n, totalGen)
						}
					}()
				case <-ctx.Done():
					return
				}
				arranged := ArrangeHeadTail(hitsByID[s.ID])
				_, evidence := formatEvidenceForEval(arranged)
				ans, err := r.generateAnswer(ctx, callTimeout, s.Query, evidence)
				if err != nil {
					mu.Lock()
					errs = append(errs, fmt.Sprintf("gen [%s]: %v", s.ID, err))
					mu.Unlock()
					return
				}
				ok, _, err := r.judgeFaithfulness(ctx, callTimeout, evidence, ans)
				if err != nil {
					mu.Lock()
					errs = append(errs, fmt.Sprintf("faith [%s]: %v", s.ID, err))
					mu.Unlock()
					return
				}
				mu.Lock()
				faithEvaluated++
				if ok {
					faithfulCount++
				}
				mu.Unlock()
			}(s)
		}
	}

	evalPipe := r.Pipeline
	evalPipe.Recorder = nil
	for _, s := range absent {
		wg.Add(1)
		go func(s EvalSample) {
			defer wg.Done()
			select {
			case gsem <- struct{}{}:
				defer func() {
					<-gsem
					if n := genDone.Add(1); totalGen >= 50 && (n%50 == 0 || n == totalGen) {
						fmt.Fprintf(os.Stderr, "[eval-flywheel] generation/refusal progress: %d/%d\n", n, totalGen)
					}
				}()
			case <-ctx.Done():
				return
			}
			var res FAQPipelineResult
			var err error
			for attempt := 0; attempt < 5; attempt++ {
				if attempt > 0 {
					backoff := time.Duration(1<<uint(attempt)) * time.Second
					if backoff > 16*time.Second {
						backoff = 16 * time.Second
					}
					select {
					case <-time.After(backoff):
					case <-ctx.Done():
						return
					}
				}
				tctx, cancel := context.WithTimeout(ctx, callTimeout)
				res, err = evalPipe.Query(tctx, s.Query, "", nil)
				cancel()
				if err == nil || ctx.Err() != nil {
					break
				}
			}
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Sprintf("refusal [%s]: %v", s.ID, err))
				mu.Unlock()
				return
			}
			mu.Lock()
			refusalEvaluated++
			if !res.Sufficient {
				refusedCount++
			}
			mu.Unlock()
		}(s)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return FlywheelEvalResult{}, ctx.Err()
	}
	if r.AnswerModel != nil && r.JudgeModel != nil && len(graded) > 0 && faithEvaluated == 0 {
		return FlywheelEvalResult{}, fmt.Errorf("所有可答样本(%d)的忠实度评估均失败,拒绝写入残缺 eval_runs(errs=%d)", len(graded), len(errs))
	}
	if len(absent) > 0 && refusalEvaluated == 0 {
		return FlywheelEvalResult{}, fmt.Errorf("所有库外样本(%d)的拒答评估均失败,拒绝写入残缺 eval_runs(errs=%d)", len(absent), len(errs))
	}

	var faithRate, refusalRate float64
	if faithEvaluated > 0 {
		faithRate = float64(faithfulCount) / float64(faithEvaluated)
	}
	if refusalEvaluated > 0 {
		refusalRate = float64(refusedCount) / float64(refusalEvaluated)
	}

	return FlywheelEvalResult{
		DatasetSize: len(samples),
		Metrics: map[string]float64{
			"recall_at_5":  round3(recallRate),
			"mrr":          round3(mrrRate),
			"faithfulness": round3(faithRate),
			"refusal_rate": round3(refusalRate),
		},
		Errors: errs,
	}, nil
}

// FormatEvalTrendText 将 eval_runs(新在上) 格式化成趋势对比表,相邻轮次降幅 > 0.005 标 ⚠↓。
func FormatEvalTrendText(runs []store.EvalRun) string {
	var b strings.Builder
	b.WriteString("=== 评估趋势 (新在上, 数据源 eval_runs 表) ===\n")
	names := []string{"recall_at_5", "mrr", "faithfulness", "refusal_rate"}
	fmt.Fprintf(&b, "%-5s %-14s %-6s %-6s", "轮次", "时间", "触发", "题数")
	for _, n := range names {
		fmt.Fprintf(&b, " %16s", n)
	}
	b.WriteByte('\n')

	parsed := make([]map[string]float64, len(runs))
	for i, r := range runs {
		m := make(map[string]float64)
		_ = json.Unmarshal([]byte(r.Metrics), &m)
		parsed[i] = m
	}

	for i, r := range runs {
		var prev map[string]float64
		if i+1 < len(parsed) {
			prev = parsed[i+1]
		}
		fmt.Fprintf(&b, "#%-4d %-14s %-6s %-6d", r.ID, r.CreatedAt.Format("01-02 15:04"), r.TriggeredBy, r.DatasetSize)
		for _, n := range names {
			v, ok := parsed[i][n]
			cell := "—"
			if ok {
				cell = fmt.Sprintf("%.3f", v)
				if prev != nil {
					if pv, pok := prev[n]; pok {
						d := round3(v - pv)
						switch {
						case d > 0.005:
							cell += " ↑"
						case d < -0.005:
							cell += " ⚠↓"
						default:
							cell += " →"
						}
					}
				}
			}
			fmt.Fprintf(&b, " %16s", cell)
		}
		b.WriteByte('\n')
	}

	if len(parsed) > 1 {
		var drops []string
		for _, n := range names {
			cur, cok := parsed[0][n]
			old, ook := parsed[1][n]
			if cok && ook && round3(cur-old) < -0.005 {
				drops = append(drops, fmt.Sprintf("%s(%.3f->%.3f)", n, old, cur))
			}
		}
		if len(drops) > 0 {
			fmt.Fprintf(&b, "\n⚠ 下滑指标: %s\n", strings.Join(drops, ", "))
		} else {
			b.WriteString("\n所有指标持平或上涨。\n")
		}
	}
	return b.String()
}
