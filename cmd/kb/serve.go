package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/kbadmin"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

func runReview(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("review", flag.ContinueOnError)
	flags.SetOutput(out)
	env := flags.String("env", ".env", "configuration file")
	port := flags.Int("port", 8081, "local review port")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if *port < 1 || *port > 65535 || flags.NArg() != 0 {
		return errors.New("review requires a valid local port")
	}
	cfg, err := loadKBConfig(*env)
	if err != nil {
		return err
	}
	embedder, err := kb.NewEmbedder(cfg.embedURL, cfg.embedKey, nil)
	if err != nil {
		return err
	}
	db, err := openKnowledgeDB(ctx, cfg.mysqlDSN)
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	index, err := openKnowledgeIndex(ctx, cfg, kb.KnowledgeCollection)
	if err != nil {
		return err
	}
	defer index.Close(context.Background())
	repo := store.NewRepo(db)
	service := kb.ReviewService{Repo: repo, Publisher: &kb.Publisher{Repo: repo, Embedder: embedder, Index: index}}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(*port))
	listener, err := net.Listen("tcp4", addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	adminHandler := kbadmin.NewWithOptions(service, addr, kbadmin.Options{
		ReportPath: "data/ch04/reports/rag_eval.json",
		FaithCases: repo,
	})
	srv := &http.Server{Handler: adminHandler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	result := make(chan error, 1)
	go func() { result <- srv.Serve(listener) }()
	fmt.Fprintln(out, "review available at http://"+addr)
	fmt.Fprintln(out, "rag-eval available at http://"+addr+"/rag-eval")
	select {
	case err := <-result:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			return err
		}
	}
	return nil
}

func runSearch(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("search", flag.ContinueOnError)
	flags.SetOutput(out)
	env := flags.String("env", ".env", "configuration file")
	limit := flags.Int("limit", 10, "number of hits")
	strategy := flags.String("strategy", kb.StrategyHybridRerank, "retrieval strategy: vector|bm25|hybrid|hybrid_rerank")
	category := flags.String("category", "", "optional category filter")
	useThreshold := flags.Bool("use-threshold", false, "apply the customer service threshold")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() != 1 || strings.TrimSpace(flags.Arg(0)) == "" || *limit < 1 || *limit > 50 {
		return errors.New("usage: kb search [-env .env] [-strategy hybrid_rerank] [-category ...] [-limit 10] question")
	}
	cfg, err := loadKBConfig(*env)
	if err != nil {
		return err
	}
	index, err := openKnowledgeIndex(ctx, cfg, kb.KnowledgeCollection)
	if err != nil {
		return err
	}
	defer index.Close(context.Background())

	var embedder kb.TextEmbedder
	if *strategy != kb.StrategyBM25 {
		e, err := kb.NewEmbedder(cfg.embedURL, cfg.embedKey, nil)
		if err != nil {
			return err
		}
		embedder = e
	}
	var reranker kb.TextReranker
	if *strategy == kb.StrategyHybridRerank {
		rr, err := kb.NewReranker(cfg.rerankURL, cfg.rerankKey, cfg.rerankModel, nil)
		if err != nil {
			return err
		}
		reranker = rr
	}
	var minScore float32 = -1
	if *useThreshold {
		if *strategy == kb.StrategyHybridRerank {
			minScore = cfg.rerankMinScore
		} else {
			minScore = cfg.faqMinScore
		}
	}
	retriever := kb.Retriever{
		Embedder:      embedder,
		Index:         index,
		Reranker:      reranker,
		RecallTopK:    cfg.recallTopK,
		RerankTopK:    cfg.rerankTopK,
		SubquerySplit: cfg.subquerySplit,
	}
	hits, err := retriever.Search(ctx, kb.SearchRequest{
		Query:    flags.Arg(0),
		Strategy: *strategy,
		TopK:     *limit,
		Category: *category,
	})
	if err != nil {
		return err
	}
	if minScore >= 0 {
		filtered := make([]kb.VectorHit, 0, len(hits))
		for _, h := range hits {
			score := h.Score
			if *strategy == kb.StrategyHybridRerank {
				score = h.RerankScore
			}
			if score >= minScore {
				filtered = append(filtered, h)
			}
		}
		hits = filtered
	}
	return json.NewEncoder(out).Encode(hits)
}
