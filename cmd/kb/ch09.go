package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/flywheel"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/observability"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const defaultCh09ReportDir = "data/ch09/reports"

// runCostReport 直查自部署 Langfuse v3 Metrics API 按意图统计 token 消耗并落盘 cost_by_intent.{txt,json}。
func runCostReport(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("cost-report", flag.ContinueOnError)
	flags.SetOutput(out)
	envPath := flags.String("env", ".env", "configuration file")
	days := flags.Int("days", 7, "lookback window in days")
	outDir := flags.String("out", defaultCh09ReportDir, "report output directory")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() != 0 || *days < 1 || *days > 365 {
		return errors.New("usage: kb cost-report [-env .env] [-days 7] [-out data/ch09/reports]")
	}
	cfg, err := config.Load(*envPath)
	if err != nil {
		return err
	}
	tracker := observability.New(observability.Config{
		PublicKey: cfg.LangfusePublicKey,
		SecretKey: cfg.LangfuseSecretKey,
		BaseURL:   cfg.LangfuseBaseURL,
	})
	defer tracker.Flush()
	if !tracker.Enabled() {
		return errors.New("Langfuse 未配置(请在 .env 中设置 LANGFUSE_PUBLIC_KEY / LANGFUSE_SECRET_KEY / LANGFUSE_BASE_URL)")
	}
	report, err := tracker.QueryCostByIntent(ctx, *days)
	if err != nil {
		return err
	}
	txt := observability.FormatCostReport(report)
	fmt.Fprint(out, txt)

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return fmt.Errorf("create report dir: %w", err)
	}
	txtPath := filepath.Join(*outDir, "cost_by_intent.txt")
	jsonPath := filepath.Join(*outDir, "cost_by_intent.json")
	if err := atomicWriteFile(txtPath, []byte(txt)); err != nil {
		return fmt.Errorf("write %s: %w", txtPath, err)
	}
	rawJSON, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWriteFile(jsonPath, append(rawJSON, '\n')); err != nil {
		return fmt.Errorf("write %s: %w", jsonPath, err)
	}
	fmt.Fprintf(out, "报告已落盘: %s, %s\n", txtPath, jsonPath)
	return nil
}

// runCalibrateConfidence 用 eval_ch04.jsonl 跑 hybrid_rerank 检索计算四信号分布并扫 Youden J 输出推荐阈值。
func runCalibrateConfidence(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("calibrate-confidence", flag.ContinueOnError)
	flags.SetOutput(out)
	envPath := flags.String("env", ".env", "configuration file")
	dataset := flags.String("dataset", "testdata/eval/eval_ch04.jsonl", "evaluation JSONL dataset")
	outDir := flags.String("out", defaultCh09ReportDir, "report output directory")
	limit := flags.Int("limit", 0, "max samples per bucket (0 = all)")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: kb calibrate-confidence [-env .env] [-dataset testdata/eval/eval_ch04.jsonl] [-out data/ch09/reports] [-limit 0]")
	}
	cfg, err := config.Load(*envPath)
	if err != nil {
		return err
	}
	samples, err := kb.LoadEvalSamples(*dataset, *limit)
	if err != nil {
		return err
	}
	embedder, err := kb.NewEmbedder(cfg.EmbedBaseURL, cfg.EmbedAPIKey, nil)
	if err != nil {
		return fmt.Errorf("configure embedder: %w", err)
	}
	reranker, err := kb.NewReranker(cfg.RerankBaseURL, cfg.RerankAPIKey, cfg.RerankModel, nil)
	if err != nil {
		return fmt.Errorf("configure reranker: %w", err)
	}
	milvus, err := kb.NewMilvus(ctx, cfg.MilvusAddress, kb.KnowledgeCollection)
	if err != nil {
		return err
	}
	defer milvus.Close(context.Background())

	retriever := kb.Retriever{
		Embedder:      embedder,
		Index:         milvus,
		Reranker:      reranker,
		RecallTopK:    cfg.RecallTopK,
		RerankTopK:    cfg.RerankTopK,
		SubquerySplit: cfg.SubquerySplit,
	}

	fmt.Fprintf(out, "正在校准四信号 evidence_confidence 阈值 (%d 题)...\n", len(samples))
	var answerable, absent []float64
	var mu sync.Mutex
	var firstErr error
	var errOnce sync.Once
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	var done atomic.Int64

	for _, s := range samples {
		wg.Add(1)
		go func(s kb.EvalSample) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() {
					<-sem
					if n := done.Add(1); len(samples) >= 50 && (n%50 == 0 || int(n) == len(samples)) {
						fmt.Fprintf(os.Stderr, "[calibrate-confidence] progress: %d/%d\n", n, len(samples))
					}
				}()
			case <-ctx.Done():
				return
			}
			tctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			hits, err := retriever.Search(tctx, kb.SearchRequest{
				Query:    s.Query,
				BM25Text: s.Query,
				Strategy: kb.StrategyHybridRerank,
				TopK:     cfg.RerankTopK,
			})
			if err != nil {
				errOnce.Do(func() { firstErr = fmt.Errorf("search %s: %w", s.ID, err) })
				return
			}
			score := kb.ComputeEvidenceConfidence(hits).Score
			mu.Lock()
			if s.ShouldRefuse || s.Bucket == kb.EvalAbsentBucket {
				absent = append(absent, score)
			} else {
				answerable = append(answerable, score)
			}
			mu.Unlock()
		}(s)
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	scan, best := kb.ScanYoudenJ(answerable, absent)
	report := &kb.CalibrationReport{
		Meta: kb.CalibrationReportMeta{
			GeneratedAt: time.Now().Format("2006-01-02 15:04"),
			Strategy:    kb.StrategyHybridRerank,
			Dataset:     *dataset,
			NAnswerable: len(answerable),
			NAbsent:     len(absent),
		},
		Distribution: map[string]*kb.DistributionStat{
			"answerable": kb.ComputeDistribution(answerable),
			"absent":     kb.ComputeDistribution(absent),
		},
		Scan:        scan,
		Recommended: best,
	}
	txt := kb.FormatCalibrationReport(report)
	fmt.Fprint(out, txt)

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}
	txtPath := filepath.Join(*outDir, "confidence_calibration.txt")
	jsonPath := filepath.Join(*outDir, "confidence_calibration.json")
	if err := atomicWriteFile(txtPath, []byte(txt)); err != nil {
		return err
	}
	rawJSON, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWriteFile(jsonPath, append(rawJSON, '\n')); err != nil {
		return err
	}
	fmt.Fprintf(out, "校准报告已落盘: %s, %s\n", txtPath, jsonPath)
	return nil
}

// runFlywheel 扫 low_confidence_questions(matched_review_id IS NULL),串行标准化+查重入 review_queue。
func runFlywheel(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("flywheel", flag.ContinueOnError)
	flags.SetOutput(out)
	envPath := flags.String("env", ".env", "configuration file")
	limit := flags.Int("limit", 200, "max unmatched rows per run")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() != 0 || *limit < 1 || *limit > 1000 {
		return errors.New("usage: kb flywheel [-env .env] [-limit 200]")
	}
	cfg, err := config.Load(*envPath)
	if err != nil {
		return err
	}
	tpl, err := prompt.Load()
	if err != nil {
		return err
	}
	db, err := openKnowledgeDB(ctx, cfg.MySQLDSN)
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	repo := store.NewRepo(db)

	extractModel, err := llm.NewFactory(cfg).Extract(ctx)
	if err != nil {
		return err
	}
	pipe := &flywheel.Pipeline{
		Store:      repo,
		Normalizer: flywheel.LLMNormalizer{Model: extractModel, Templates: tpl},
	}
	stats, err := pipe.ProcessPending(ctx, *limit)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "本轮飞轮处理 %d 条: 新建缺口 %d, 归并 %d, 跳过待重试 %d\n",
		stats.Processed, stats.Created, stats.Merged, stats.Skipped)
	if stats.Truncated {
		fmt.Fprintln(out, "注意: 候选集超过 200 条已截断,查重覆盖不全")
	}
	return nil
}

// runEvalFlywheel 运行一轮 ch09 自动化评估(线上 hybrid_rerank 策略),结果落 eval_runs 表并输出趋势。
func runEvalFlywheel(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("eval-flywheel", flag.ContinueOnError)
	flags.SetOutput(out)
	envPath := flags.String("env", ".env", "configuration file")
	dataset := flags.String("dataset", "testdata/eval/eval_ch04.jsonl", "evaluation JSONL dataset")
	outDir := flags.String("out", defaultCh09ReportDir, "report output directory")
	trigger := flags.String("triggered-by", store.EvalTriggerManual, "trigger source: 手动 or 定时")
	limit := flags.Int("limit", 0, "max samples per bucket (0 = all 300 samples)")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: kb eval-flywheel [-env .env] [-dataset testdata/eval/eval_ch04.jsonl] [-triggered-by 手动|定时] [-limit 0]")
	}
	if *trigger != store.EvalTriggerManual && *trigger != store.EvalTriggerScheduled {
		return errors.New("-triggered-by 必须是 手动 或 定时")
	}

	cfg, err := config.Load(*envPath)
	if err != nil {
		return err
	}
	samples, err := kb.LoadEvalSamples(*dataset, *limit)
	if err != nil {
		return err
	}
	embedder, err := kb.NewEmbedder(cfg.EmbedBaseURL, cfg.EmbedAPIKey, nil)
	if err != nil {
		return fmt.Errorf("configure embedder: %w", err)
	}
	reranker, err := kb.NewReranker(cfg.RerankBaseURL, cfg.RerankAPIKey, cfg.RerankModel, nil)
	if err != nil {
		return fmt.Errorf("configure reranker: %w", err)
	}
	milvus, err := kb.NewMilvus(ctx, cfg.MilvusAddress, kb.KnowledgeCollection)
	if err != nil {
		return err
	}
	defer milvus.Close(context.Background())

	db, err := openKnowledgeDB(ctx, cfg.MySQLDSN)
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	repo := store.NewRepo(db)

	factory := llm.NewFactory(cfg)
	ansModel, err := factory.Chat(ctx)
	if err != nil {
		return err
	}
	extractModel, err := factory.Extract(ctx)
	if err != nil {
		return err
	}
	judgeModel, err := factory.Judge(ctx)
	if err != nil {
		return err
	}

	retriever := kb.Retriever{
		Embedder:      embedder,
		Index:         milvus,
		Reranker:      reranker,
		RecallTopK:    cfg.RecallTopK,
		RerankTopK:    cfg.RerankTopK,
		SubquerySplit: cfg.SubquerySplit,
	}
	runner := kb.EvalRunner{
		Retriever:       retriever,
		AnswerModel:     ansModel,
		JudgeModel:      judgeModel,
		JudgeModelName:  cfg.Model,
		RecallK:         kb.DefaultRecallK,
		TopK:            cfg.RerankTopK,
		RetrConcurrency: 2,
		GenConcurrency:  6,
		Pipeline: kb.FAQPipeline{
			Understander:        kb.LLMQueryUnderstander{Model: extractModel},
			Retriever:           retriever,
			SelfChecker:         kb.LLMSelfChecker{Model: extractModel},
			ConfidenceThreshold: cfg.EvidenceConfidenceThreshold,
			TopK:                cfg.RerankTopK,
		},
	}

	fmt.Fprintf(out, "=== ch09 自动化评估流水线 (触发:%s, 样本:%d) ===\n", *trigger, len(samples))
	res, err := runner.RunFlywheel(ctx, samples)
	if err != nil {
		return err
	}
	runID, err := repo.InsertEvalRun(ctx, *trigger, res.DatasetSize, res.Metrics)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "本轮 #%d: Recall@5=%.3f MRR=%.3f Faithfulness=%.3f Refusal=%.3f (errors=%d)\n\n",
		runID,
		res.Metrics["recall_at_5"],
		res.Metrics["mrr"],
		res.Metrics["faithfulness"],
		res.Metrics["refusal_rate"],
		len(res.Errors),
	)
	runs, err := repo.ListEvalRuns(ctx, 10)
	if err != nil {
		return err
	}
	trendTxt := kb.FormatEvalTrendText(runs)
	fmt.Fprint(out, trendTxt)

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}
	trendPath := filepath.Join(*outDir, "eval_trend.txt")
	if err := atomicWriteFile(trendPath, []byte(trendTxt)); err != nil {
		return err
	}
	fmt.Fprintf(out, "\n趋势报告已落盘: %s\n", trendPath)
	return nil
}

// atomicWriteFile 先写同目录临时文件再 rename,避免并发读取 /api/observability/overview 时读到半写 JSON。
func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	return nil
}
