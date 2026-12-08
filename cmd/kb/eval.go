package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

func runEval(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("eval", flag.ContinueOnError)
	flags.SetOutput(out)
	envPath := flags.String("env", ".env", "configuration file")
	dataset := flags.String("dataset", "testdata/eval/eval_ch04.jsonl", "evaluation JSONL dataset")
	outDir := flags.String("out", "data/ch04/reports", "report output directory")
	skipGen := flags.Bool("skip-gen", false, "skip LLM answer generation and judging (retrieval only)")
	limit := flags.Int("limit", 0, "max samples per bucket (0 = all)")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: kb eval [-env .env] [-dataset testdata/eval/eval_ch04.jsonl] [-out data/ch04/reports] [-skip-gen] [-limit 0]")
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

	runner := kb.EvalRunner{
		Retriever:       retriever,
		RecallK:         kb.DefaultRecallK,
		TopK:            cfg.RerankTopK,
		RetrConcurrency: 6,
		GenConcurrency:  8,
	}

	if !*skipGen {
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
		runner.AnswerModel = ansModel
		runner.JudgeModel = judgeModel
		runner.JudgeModelName = cfg.Model
		runner.FaithCases = repo
		runner.Pipeline = kb.FAQPipeline{
			Understander: kb.LLMQueryUnderstander{Model: extractModel},
			Retriever:    retriever,
			SelfChecker:  kb.LLMSelfChecker{Model: extractModel},
			MinScore:     cfg.RerankMinScore,
			TopK:         cfg.RerankTopK,
		}
	}

	fmt.Fprintf(out, "running ch04 RAG evaluation on %d samples (skip_gen=%v)...\n", len(samples), *skipGen)
	report, err := runner.Run(ctx, samples, *dataset, *skipGen)
	if err != nil {
		return err
	}
	txtPath, jsonPath, err := kb.WriteEvalReport(*outDir, report)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, kb.FormatEvalReportText(report))
	fmt.Fprintf(out, "reports written: %s, %s\n", txtPath, jsonPath)
	return nil
}
