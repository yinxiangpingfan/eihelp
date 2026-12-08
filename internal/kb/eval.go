package kb

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

var (
	EvalStrategies    = []string{StrategyVector, StrategyBM25, StrategyHybrid, StrategyHybridRerank}
	EvalGradedBuckets = []string{"A_policy", "B_model", "C_colloquial", "E_multi"}
)

const (
	EvalAbsentBucket = "D_absent"
	DefaultEvalTopK  = 10
	DefaultRecallK   = 5
)

const ragAnswerSystemPrompt = `你是「喵喵优选」电商平台的智能客服「小喵」。下面提供了带编号的知识证据,请严格依据证据回答用户问题。

## 引用规则
- 答案里每个关键结论后标注来源编号,如「满 99 元包邮[1]」;编号对应下方证据序号,可多个如[1][2]。
- 只使用提供的证据作答,不要编造证据之外的信息。
- 型号、编号等标识串必须逐字复制证据里出现过的写法(如 MH-CAM1),证据里没有的型号不要写。
- 证据里带条件的结论必须连条件一起说。

## 拒答与禁止承诺
- 若证据不足以回答用户问题,明确告知「暂时没有查到相关信息」并引导联系人工客服。
- 不承诺具体退款到账时间、配送时效、维修时长或赔偿金额。`

const coverageJudgeSystemPrompt = `你是答案覆盖度评审员。给定用户问题、标准答案要点清单、客服答案。
数一数客服答案里正确覆盖了几个要点:要点信息在答案中有正确体现才算,遗漏、编造或答错都不算。
必须严格输出合法 JSON 对象,格式: {"covered_count": 0}`

const faithfulnessJudgeSystemPrompt = `你是回答忠实度评审员。给定检索证据和客服回答,判断回答里的具体事实主张(退换货规则、运费、时效、保修、商品型号参数等)是否都能被证据支撑。
- faithful=true: 回答中的所有具体事实主张都能在证据中找到依据,没有杜撰证据外的数据、规则或型号。
- faithful=false: 回答编造了证据里不存在的规则、金额、时效、型号或承诺。
- reason: 一句话说明判断依据(若为 false,指出编造了哪一句)。
必须严格输出合法 JSON 对象,格式: {"faithful": true, "reason": "..."}`

// EvalSample is one row from testdata/eval/eval_ch04.jsonl.
type EvalSample struct {
	ID                string     `json:"id"`
	Bucket            string     `json:"bucket"`
	Query             string     `json:"query"`
	ExpectSection     []string   `json:"expect_section,omitempty"`
	ExpectSectionsAll [][]string `json:"expect_sections_all,omitempty"`
	ExpectPoints      []string   `json:"expect_points,omitempty"`
	ShouldRefuse      bool       `json:"should_refuse"`
}

// RetrievalMetrics holds averaged Recall@K and MRR for one strategy × bucket cell.
type RetrievalMetrics struct {
	Recall float64 `json:"recall"`
	MRR    float64 `json:"mrr"`
	N      int     `json:"n"`
}

// CoverageMetrics holds average point coverage (0-1).
type CoverageMetrics struct {
	Coverage float64 `json:"coverage"`
	N        int     `json:"n"`
}

// FaithFailure records one unfaithful generation detected during evaluation.
type FaithFailure struct {
	EvalID    string     `json:"eval_id"`
	Bucket    string     `json:"bucket"`
	Query     string     `json:"query"`
	Answer    string     `json:"answer"`
	Reason    string     `json:"reason"`
	Citations []Citation `json:"citations"`
}

// FaithfulnessMetrics summarizes hybrid_rerank generation faithfulness.
type FaithfulnessMetrics struct {
	Rate       float64        `json:"rate"`
	Faithful   int            `json:"faithful"`
	Unfaithful int            `json:"unfaithful"`
	Evaluated  int            `json:"evaluated"`
	Cases      []FaithFailure `json:"cases,omitempty"`
}

// RefusalMetrics summarizes D_absent refusal performance through the online FAQ pipeline.
type RefusalMetrics struct {
	Rate             float64  `json:"rate"`
	Refused          int      `json:"refused"`
	Total            int      `json:"total"`
	RetrievalLowConf int      `json:"retrieval_low_conf"`
	SelfCheck        int      `json:"self_check"`
	LeakedIDs        []string `json:"leaked_ids,omitempty"`
}

// GenerationReport holds LLM-evaluated generation metrics (nil when --skip-gen).
type GenerationReport struct {
	AnswerCoverage map[string]map[string]CoverageMetrics `json:"answer_coverage"`
	Faithfulness   FaithfulnessMetrics                   `json:"faithfulness"`
	Refusal        RefusalMetrics                        `json:"refusal"`
	Errors         []string                              `json:"errors,omitempty"`
}

// EvalMeta describes the evaluation run parameters.
type EvalMeta struct {
	GeneratedAt   string `json:"generated_at"`
	Dataset       string `json:"dataset"`
	RecallK       int    `json:"recall_k"`
	TopK          int    `json:"top_k"`
	TotalSamples  int    `json:"total_samples"`
	GradedSamples int    `json:"graded_samples"`
	AbsentSamples int    `json:"absent_samples"`
	SkipGen       bool   `json:"skip_gen"`
	JudgeModel    string `json:"judge_model,omitempty"`
}

// EvalReport is the single source of truth written to data/ch04/reports/rag_eval.json.
type EvalReport struct {
	Meta             EvalMeta                              `json:"meta"`
	Retrieval        map[string]map[string]RetrievalMetrics `json:"retrieval"`
	EvidenceCoverage map[string]map[string]CoverageMetrics `json:"evidence_coverage"`
	Generation       *GenerationReport                     `json:"generation"`
}

// FaithCaseUpserter persists detected unfaithful cases into MySQL faith_cases.
type FaithCaseUpserter interface {
	UpsertFaithCase(ctx context.Context, in store.FaithCaseInput) error
}

// EvalRunner executes the four-strategy RAG evaluation.
type EvalRunner struct {
	Retriever       Retriever
	Pipeline        FAQPipeline // Used for D_absent refusal testing (Recorder should stay nil during eval)
	AnswerModel     model.BaseChatModel
	JudgeModel      model.BaseChatModel
	JudgeModelName  string
	FaithCases      FaithCaseUpserter
	RecallK         int
	TopK            int
	RetrConcurrency int
	GenConcurrency  int
	CallTimeout     time.Duration
}

// LoadEvalSamples loads a JSONL evaluation dataset. If limitPerBucket > 0, keeps
// at most limitPerBucket samples from each bucket in file order.
func LoadEvalSamples(path string, limitPerBucket int) ([]EvalSample, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open eval dataset %s: %w", path, err)
	}
	defer f.Close()

	var samples []EvalSample
	bucketCount := make(map[string]int)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var s EvalSample
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			return nil, fmt.Errorf("parse eval line %d: %w", lineNo, err)
		}
		if limitPerBucket > 0 && bucketCount[s.Bucket] >= limitPerBucket {
			continue
		}
		bucketCount[s.Bucket]++
		samples = append(samples, s)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read eval dataset: %w", err)
	}
	return samples, nil
}

// SectionGroups returns the required section alias groups for a graded sample.
func SectionGroups(s EvalSample) [][]string {
	if len(s.ExpectSectionsAll) > 0 {
		return s.ExpectSectionsAll
	}
	if len(s.ExpectSection) > 0 {
		return [][]string{s.ExpectSection}
	}
	return nil
}

// HitRank returns the 1-based rank of the first hit matching any section alias, or 0 if missed.
func HitRank(hits []VectorHit, aliases []string) int {
	for i, h := range hits {
		sp := h.SectionPath
		if sp == "" {
			sp = h.Category + " / " + h.Question
		}
		for _, w := range aliases {
			if w != "" && strings.Contains(sp, w) {
				return i + 1
			}
		}
	}
	return 0
}

// ScoreRetrieval computes Recall@recallK and MRR for one sample's hit list.
func ScoreRetrieval(hits []VectorHit, s EvalSample, recallK int) (recall, mrr float64) {
	groups := SectionGroups(s)
	if len(groups) == 0 {
		return 0, 0
	}
	hitInK := 0
	mrrSum := 0.0
	for _, g := range groups {
		rank := HitRank(hits, g)
		if rank > 0 {
			mrrSum += 1.0 / float64(rank)
			if rank <= recallK {
				hitInK++
			}
		}
	}
	return float64(hitInK) / float64(len(groups)), mrrSum / float64(len(groups))
}

// ScoreEvidenceCoverage computes the fraction of expect_points present in retrieved hits.
func ScoreEvidenceCoverage(hits []VectorHit, expectPoints []string) float64 {
	if len(expectPoints) == 0 {
		return 1.0
	}
	var b strings.Builder
	for _, h := range hits {
		b.WriteString(h.Question)
		b.WriteByte(' ')
		b.WriteString(h.Answer)
		b.WriteByte('\n')
	}
	corpus := compactText(b.String())
	covered := 0
	for _, pt := range expectPoints {
		if needle := compactText(pt); needle != "" && strings.Contains(corpus, needle) {
			covered++
		}
	}
	return float64(covered) / float64(len(expectPoints))
}

func compactText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

// Run executes the four-strategy evaluation and returns the structured report.
func (r EvalRunner) Run(ctx context.Context, samples []EvalSample, datasetPath string, skipGen bool) (EvalReport, error) {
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
		retrConc = 5
	}
	genConc := r.GenConcurrency
	if genConc <= 0 {
		genConc = 5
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

	// Stage 1: Deterministic retrieval across all 4 strategies × graded samples
	type retrKey struct{ strat, id string }
	hitsMap := make(map[retrKey][]VectorHit, len(EvalStrategies)*len(graded))
	var hitsMu sync.Mutex
	var firstErr error
	var errOnce sync.Once
	sem := make(chan struct{}, retrConc)
	var wg sync.WaitGroup

	for _, strat := range EvalStrategies {
		for _, s := range graded {
			wg.Add(1)
			go func(strat string, s EvalSample) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				callCtx, cancel := context.WithTimeout(ctx, callTimeout)
				defer cancel()
				hits, err := r.Retriever.Search(callCtx, SearchRequest{
					Query:    s.Query,
					Strategy: strat,
					TopK:     topK,
				})
				if err != nil {
					errOnce.Do(func() { firstErr = fmt.Errorf("eval retrieval [%s/%s]: %w", strat, s.ID, err) })
					return
				}
				hitsMu.Lock()
				hitsMap[retrKey{strat, s.ID}] = hits
				hitsMu.Unlock()
			}(strat, s)
		}
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return EvalReport{}, err
	}
	if firstErr != nil {
		return EvalReport{}, firstErr
	}

	// Aggregate Stage 1 (Recall@K, MRR) and Stage 2 (Evidence Coverage)
	retrReport := make(map[string]map[string]RetrievalMetrics, len(EvalStrategies))
	evCovReport := make(map[string]map[string]CoverageMetrics, len(EvalStrategies))
	for _, strat := range EvalStrategies {
		retrByBucket := make(map[string]RetrievalMetrics)
		covByBucket := make(map[string]CoverageMetrics)
		var allRecall, allMRR, allCov float64
		allN := 0
		for _, bucket := range EvalGradedBuckets {
			var bRecall, bMRR, bCov float64
			bN := 0
			for _, s := range graded {
				if s.Bucket != bucket {
					continue
				}
				hits := hitsMap[retrKey{strat, s.ID}]
				rec, mrr := ScoreRetrieval(hits, s, recallK)
				cov := ScoreEvidenceCoverage(hits, s.ExpectPoints)
				bRecall += rec
				bMRR += mrr
				bCov += cov
				bN++
				allRecall += rec
				allMRR += mrr
				allCov += cov
				allN++
			}
			if bN > 0 {
				retrByBucket[bucket] = RetrievalMetrics{Recall: round4(bRecall / float64(bN)), MRR: round4(bMRR / float64(bN)), N: bN}
				covByBucket[bucket] = CoverageMetrics{Coverage: round4(bCov / float64(bN)), N: bN}
			}
		}
		if allN > 0 {
			retrByBucket["overall"] = RetrievalMetrics{Recall: round4(allRecall / float64(allN)), MRR: round4(allMRR / float64(allN)), N: allN}
			covByBucket["overall"] = CoverageMetrics{Coverage: round4(allCov / float64(allN)), N: allN}
		}
		retrReport[strat] = retrByBucket
		evCovReport[strat] = covByBucket
	}

	report := EvalReport{
		Meta: EvalMeta{
			GeneratedAt:   time.Now().Format("2006-01-02 15:04"),
			Dataset:       datasetPath,
			RecallK:       recallK,
			TopK:          topK,
			TotalSamples:  len(samples),
			GradedSamples: len(graded),
			AbsentSamples: len(absent),
			SkipGen:       skipGen,
			JudgeModel:    r.JudgeModelName,
		},
		Retrieval:        retrReport,
		EvidenceCoverage: evCovReport,
	}

	if skipGen {
		return report, nil
	}

	// Stage 3: Generation + Coverage Judge + Faithfulness Judge + D_absent Refusal
	gen := r.runGenerationStage(ctx, graded, absent, func(strat, id string) []VectorHit {
		return hitsMap[retrKey{strat, id}]
	}, genConc, callTimeout)
	if err := ctx.Err(); err != nil {
		return EvalReport{}, err
	}
	report.Generation = &gen
	return report, nil
}

func (r EvalRunner) runGenerationStage(
	ctx context.Context,
	graded, absent []EvalSample,
	getHits func(strat, id string) []VectorHit,
	concurrency int,
	callTimeout time.Duration,
) GenerationReport {
	type covAcc struct {
		sum float64
		n   int
	}
	covStats := make(map[string]map[string]*covAcc, len(EvalStrategies))
	for _, strat := range EvalStrategies {
		covStats[strat] = map[string]*covAcc{"overall": {}}
		for _, b := range EvalGradedBuckets {
			covStats[strat][b] = &covAcc{}
		}
	}

	var mu sync.Mutex
	var faith FaithfulAcc
	var errs []string
	var doneCount atomic.Int64
	totalTasks := int64(len(EvalStrategies)*len(graded) + len(absent))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup

	for _, strat := range EvalStrategies {
		for _, s := range graded {
			wg.Add(1)
			go func(strat string, s EvalSample) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() {
						<-sem
						if n := doneCount.Add(1); totalTasks >= 100 && (n%100 == 0 || n == totalTasks) {
							fmt.Fprintf(os.Stderr, "[eval-rag] generation progress: %d/%d\n", n, totalTasks)
						}
					}()
				case <-ctx.Done():
					return
				}
				hits := getHits(strat, s.ID)
				arranged := ArrangeHeadTail(hits)
				cits, evidence := formatEvidenceForEval(arranged)

				ans, err := r.generateAnswer(ctx, callTimeout, s.Query, evidence)
				if err != nil {
					mu.Lock()
					errs = append(errs, fmt.Sprintf("gen [%s/%s]: %v", strat, s.ID, err))
					mu.Unlock()
					return
				}
				if len(s.ExpectPoints) > 0 {
					cov, err := r.judgeCoverage(ctx, callTimeout, s.Query, s.ExpectPoints, ans)
					if err != nil {
						mu.Lock()
						errs = append(errs, fmt.Sprintf("cov [%s/%s]: %v", strat, s.ID, err))
						mu.Unlock()
					} else {
						mu.Lock()
						bAcc := covStats[strat][s.Bucket]
						if bAcc == nil {
							bAcc = &covAcc{}
							covStats[strat][s.Bucket] = bAcc
						}
						bAcc.sum += cov
						bAcc.n++
						covStats[strat]["overall"].sum += cov
						covStats[strat]["overall"].n++
						mu.Unlock()
					}
				}
				if strat == StrategyHybridRerank {
					ok, reason, err := r.judgeFaithfulness(ctx, callTimeout, evidence, ans)
					if err != nil {
						mu.Lock()
						errs = append(errs, fmt.Sprintf("faith [%s]: %v", s.ID, err))
						mu.Unlock()
						return
					}
					mu.Lock()
					faith.evaluated++
					if ok {
						faith.faithful++
					} else {
						faith.unfaithful++
						faith.cases = append(faith.cases, FaithFailure{
							EvalID:    s.ID,
							Bucket:    s.Bucket,
							Query:     s.Query,
							Answer:    ans,
							Reason:    reason,
							Citations: cits,
						})
					}
					mu.Unlock()
					if !ok && r.FaithCases != nil {
						snap := make([]map[string]any, len(cits))
						for i, c := range cits {
							snap[i] = map[string]any{
								"n":            c.N,
								"chunk_id":     c.ID,
								"section_path": c.SectionPath,
								"question":     c.Question,
								"answer":       c.Answer,
							}
						}
						upCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
						if err := r.FaithCases.UpsertFaithCase(upCtx, store.FaithCaseInput{
							EvalID:     s.ID,
							Bucket:     s.Bucket,
							Query:      s.Query,
							Strategy:   StrategyHybridRerank,
							Answer:     ans,
							Reason:     reason,
							Citations:  snap,
							JudgeModel: r.JudgeModelName,
						}); err != nil {
							mu.Lock()
							errs = append(errs, fmt.Sprintf("upsert faith_case [%s]: %v", s.ID, err))
							mu.Unlock()
						}
						cancel()
					}
				}
			}(strat, s)
		}
	}

	// D_absent refusal test through online FAQPipeline (without polluting production low_confidence_questions)
	var refusal RefusalMetrics
	refusal.Total = len(absent)
	evalPipe := r.Pipeline
	evalPipe.Recorder = nil
	for _, s := range absent {
		wg.Add(1)
		go func(s EvalSample) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() {
					<-sem
					if n := doneCount.Add(1); totalTasks >= 100 && (n%100 == 0 || n == totalTasks) {
						fmt.Fprintf(os.Stderr, "[eval-rag] generation progress: %d/%d\n", n, totalTasks)
					}
				}()
			case <-ctx.Done():
				return
			}
			callCtx, cancel := context.WithTimeout(ctx, callTimeout)
			defer cancel()
			res, err := evalPipe.Query(callCtx, s.Query, "", nil)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Sprintf("refusal [%s]: %v", s.ID, err))
				mu.Unlock()
				return
			}
			mu.Lock()
			if !res.Sufficient {
				refusal.Refused++
				if res.Source == store.LowConfSourceRetrieval {
					refusal.RetrievalLowConf++
				} else if res.Source == store.LowConfSourceSelfCheck {
					refusal.SelfCheck++
				}
			} else {
				refusal.LeakedIDs = append(refusal.LeakedIDs, s.ID)
			}
			mu.Unlock()
		}(s)
	}
	wg.Wait()

	ansCov := make(map[string]map[string]CoverageMetrics, len(EvalStrategies))
	for _, strat := range EvalStrategies {
		ansCov[strat] = make(map[string]CoverageMetrics)
		for bucket, acc := range covStats[strat] {
			if acc.n > 0 {
				ansCov[strat][bucket] = CoverageMetrics{Coverage: round4(acc.sum / float64(acc.n)), N: acc.n}
			}
		}
	}
	if refusal.Total > 0 {
		refusal.Rate = round4(float64(refusal.Refused) / float64(refusal.Total))
	}
	faithMetrics := FaithfulnessMetrics{
		Faithful:   faith.faithful,
		Unfaithful: faith.unfaithful,
		Evaluated:  faith.evaluated,
		Cases:      faith.cases,
	}
	if faith.evaluated > 0 {
		faithMetrics.Rate = round4(float64(faith.faithful) / float64(faith.evaluated))
	}
	return GenerationReport{
		AnswerCoverage: ansCov,
		Faithfulness:   faithMetrics,
		Refusal:        refusal,
		Errors:         errs,
	}
}

type FaithfulAcc struct {
	faithful   int
	unfaithful int
	evaluated  int
	cases      []FaithFailure
}

func formatEvidenceForEval(hits []VectorHit) ([]Citation, string) {
	cits := make([]Citation, len(hits))
	var b strings.Builder
	for i, h := range hits {
		sp := h.SectionPath
		if sp == "" {
			sp = h.Category
		}
		cits[i] = Citation{
			N:           i + 1,
			ID:          h.ID,
			SectionPath: sp,
			Question:    h.Question,
			Answer:      h.Answer,
			ContentType: h.ContentType,
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[%d] %s: %s", i+1, h.Question, h.Answer)
	}
	if b.Len() == 0 {
		return cits, "(无检索证据)"
	}
	return cits, b.String()
}

func (r EvalRunner) generateAnswer(ctx context.Context, timeout time.Duration, query, evidence string) (string, error) {
	if r.AnswerModel == nil {
		return "", fmt.Errorf("answer model not configured")
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := r.AnswerModel.Generate(callCtx, []*schema.Message{
		schema.SystemMessage(ragAnswerSystemPrompt),
		schema.UserMessage(fmt.Sprintf("用户问题:%s\n\n知识证据:\n%s", query, evidence)),
	})
	if err != nil || resp == nil {
		return "", fmt.Errorf("generate answer: %w", err)
	}
	return strings.TrimSpace(resp.Content), nil
}

func (r EvalRunner) judgeCoverage(ctx context.Context, timeout time.Duration, query string, points []string, answer string) (float64, error) {
	if r.JudgeModel == nil {
		return 0, fmt.Errorf("judge model not configured")
	}
	var pb strings.Builder
	for i, p := range points {
		fmt.Fprintf(&pb, "%d. %s\n", i+1, p)
	}
	msgs := []*schema.Message{
		schema.SystemMessage(coverageJudgeSystemPrompt),
		schema.UserMessage(fmt.Sprintf("用户问题:%s\n\n标准答案要点(共 %d 个):\n%s\n客服答案:\n%s", query, len(points), pb.String(), answer)),
	}
	var lastErr error
	for range 2 {
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		resp, err := r.JudgeModel.Generate(callCtx, msgs)
		cancel()
		if err != nil || resp == nil {
			lastErr = fmt.Errorf("coverage judge: %w", err)
			continue
		}
		var parsed struct {
			CoveredCount *int `json:"covered_count"`
		}
		if err := json.Unmarshal([]byte(stripJSONFence(resp.Content)), &parsed); err != nil {
			lastErr = fmt.Errorf("parse coverage judge JSON: %w", err)
			continue
		}
		if parsed.CoveredCount == nil {
			lastErr = fmt.Errorf("coverage judge JSON missing covered_count field")
			continue
		}
		c := *parsed.CoveredCount
		if c < 0 {
			c = 0
		}
		if c > len(points) {
			c = len(points)
		}
		return float64(c) / float64(len(points)), nil
	}
	return 0, lastErr
}

func (r EvalRunner) judgeFaithfulness(ctx context.Context, timeout time.Duration, evidence, answer string) (bool, string, error) {
	if r.JudgeModel == nil {
		return false, "", fmt.Errorf("judge model not configured")
	}
	msgs := []*schema.Message{
		schema.SystemMessage(faithfulnessJudgeSystemPrompt),
		schema.UserMessage(fmt.Sprintf("检索证据:\n%s\n\n客服回答:\n%s", evidence, answer)),
	}
	var lastErr error
	for range 2 {
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		resp, err := r.JudgeModel.Generate(callCtx, msgs)
		cancel()
		if err != nil || resp == nil {
			lastErr = fmt.Errorf("faithfulness judge: %w", err)
			continue
		}
		var parsed struct {
			Faithful *bool  `json:"faithful"`
			Reason   string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(stripJSONFence(resp.Content)), &parsed); err != nil {
			lastErr = fmt.Errorf("parse faithfulness judge JSON: %w", err)
			continue
		}
		if parsed.Faithful == nil {
			lastErr = fmt.Errorf("faithfulness judge JSON missing faithful field")
			continue
		}
		return *parsed.Faithful, strings.TrimSpace(parsed.Reason), nil
	}
	return false, "", lastErr
}

// WriteEvalReport atomically saves both rag_eval.txt and rag_eval.json under outDir.
func WriteEvalReport(outDir string, report EvalReport) (txtPath, jsonPath string, err error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", "", fmt.Errorf("mkdir %s: %w", outDir, err)
	}
	txtPath = filepath.Join(outDir, "rag_eval.txt")
	jsonPath = filepath.Join(outDir, "rag_eval.json")
	if err := atomicWriteFile(txtPath, []byte(FormatEvalReportText(report))); err != nil {
		return "", "", fmt.Errorf("write %s: %w", txtPath, err)
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", "", fmt.Errorf("marshal report json: %w", err)
	}
	if err := atomicWriteFile(jsonPath, append(raw, '\n')); err != nil {
		return "", "", fmt.Errorf("write %s: %w", jsonPath, err)
	}
	return txtPath, jsonPath, nil
}

func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// FormatEvalReportText formats a crisp comparison table for terminal & rag_eval.txt.
func FormatEvalReportText(r EvalReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== EiHelp ch04 RAG 四策略分桶评估报告 ===\n")
	fmt.Fprintf(&b, "时间: %s | 数据集: %s (共 %d 题: 可答 %d, 应拒 %d) | Recall@%d / Top-%d\n\n",
		r.Meta.GeneratedAt, r.Meta.Dataset, r.Meta.TotalSamples, r.Meta.GradedSamples, r.Meta.AbsentSamples, r.Meta.RecallK, r.Meta.TopK)

	fmt.Fprintf(&b, "【1. 检索段：Recall@%d / MRR】\n", r.Meta.RecallK)
	fmt.Fprintf(&b, "%-15s %-16s %-16s %-16s %-16s %-16s\n", "策略", "A_policy", "B_model", "C_colloquial", "E_multi", "overall")
	for _, strat := range EvalStrategies {
		row := r.Retrieval[strat]
		fmt.Fprintf(&b, "%-15s", strat)
		for _, bucket := range append(append([]string{}, EvalGradedBuckets...), "overall") {
			m := row[bucket]
			fmt.Fprintf(&b, " %.3f / %.3f   ", m.Recall, m.MRR)
		}
		b.WriteByte('\n')
	}

	fmt.Fprintf(&b, "\n【2. 证据覆盖度（Top-%d 命中标准要点比例）】\n", r.Meta.TopK)
	fmt.Fprintf(&b, "%-15s %-12s %-12s %-12s %-12s %-12s\n", "策略", "A_policy", "B_model", "C_colloquial", "E_multi", "overall")
	for _, strat := range EvalStrategies {
		row := r.EvidenceCoverage[strat]
		fmt.Fprintf(&b, "%-15s", strat)
		for _, bucket := range append(append([]string{}, EvalGradedBuckets...), "overall") {
			fmt.Fprintf(&b, " %-12.3f", row[bucket].Coverage)
		}
		b.WriteByte('\n')
	}

	if r.Generation == nil {
		fmt.Fprintf(&b, "\n【3. 生成段】已跳过（--skip-gen）\n")
		return b.String()
	}

	fmt.Fprintf(&b, "\n【3. 生成段：答案要点覆盖度】\n")
	fmt.Fprintf(&b, "%-15s %-12s %-12s %-12s %-12s %-12s\n", "策略", "A_policy", "B_model", "C_colloquial", "E_multi", "overall")
	for _, strat := range EvalStrategies {
		row := r.Generation.AnswerCoverage[strat]
		fmt.Fprintf(&b, "%-15s", strat)
		for _, bucket := range append(append([]string{}, EvalGradedBuckets...), "overall") {
			fmt.Fprintf(&b, " %-12.3f", row[bucket].Coverage)
		}
		b.WriteByte('\n')
	}

	f := r.Generation.Faithfulness
	fmt.Fprintf(&b, "\n【4. Faithfulness（hybrid_rerank）】\n")
	fmt.Fprintf(&b, "忠实率: %.3f (%d/%d), 检出编造: %d 条\n", f.Rate, f.Faithful, f.Evaluated, f.Unfaithful)
	ref := r.Generation.Refusal
	fmt.Fprintf(&b, "\n【5. 库外应拒答（D_absent）】\n")
	fmt.Fprintf(&b, "拒答率: %.3f (%d/%d) [低分闸拦下=%d, 语义自评拦下=%d]\n",
		ref.Rate, ref.Refused, ref.Total, ref.RetrievalLowConf, ref.SelfCheck)
	if len(ref.LeakedIDs) > 0 {
		fmt.Fprintf(&b, "未拦住题号: %s\n", strings.Join(ref.LeakedIDs, ", "))
	}
	if len(r.Generation.Errors) > 0 {
		fmt.Fprintf(&b, "\n生成段单条异常数: %d\n", len(r.Generation.Errors))
	}
	return b.String()
}

func round4(v float64) float64 {
	return float64(int(v*10000+0.5)) / 10000
}
