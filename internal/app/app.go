// Package app 负责装配:config → store / llm / prompt / tools → chat / aftersales → api。
// main 和 eval 两个入口共用这一份装配,避免"服务里能跑、评估时走的是另一套"。
package app

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/cloudwego/eino/components/model"

	"github.com/yinxiangpingfan/eihelp/internal/aftersales"
	"github.com/yinxiangpingfan/eihelp/internal/api"
	"github.com/yinxiangpingfan/eihelp/internal/chat"
	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/flywheel"
	"github.com/yinxiangpingfan/eihelp/internal/graph"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/observability"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/session"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

// App 是装配好的整棵依赖树。Router 是 HTTP 入口,Chat / Extract 供评估脚本直接调用。
type App struct {
	Config      *config.Config
	Chat        *chat.Service
	Extract     *aftersales.Service
	Router      http.Handler
	ctxMgr      *session.ContextManager
	mcpProvider *tools.MCPClientProvider
	obs         *observability.Tracker
	index       *kb.Milvus
	sqlDB       *sql.DB
}

// New 按配置装配。会连接 MySQL 并 ping 一次;模型构造不触网,密钥是否有效要到第一次调用才知道。
func New(ctx context.Context, cfg *config.Config) (*App, error) {
	tpl, err := prompt.Load()
	if err != nil {
		return nil, err
	}
	db, err := store.OpenMySQL(ctx, cfg.MySQLDSN)
	if err != nil {
		return nil, err
	}
	sqlDB, _ := db.DB()
	closeAll := func(idx *kb.Milvus) {
		if idx != nil {
			_ = idx.Close(context.Background())
		}
		if sqlDB != nil {
			_ = sqlDB.Close()
		}
	}
	repo := store.NewRepo(db)

	factory := llm.NewFactory(cfg)
	chatModel, err := factory.Chat(ctx)
	if err != nil {
		closeAll(nil)
		return nil, err
	}
	toolCalling, ok := chatModel.(model.ToolCallingChatModel)
	if !ok {
		closeAll(nil)
		return nil, fmt.Errorf("对话模型不支持工具调用(需要 ToolCallingChatModel)")
	}
	extractModel, err := factory.Extract(ctx)
	if err != nil {
		closeAll(nil)
		return nil, err
	}
	intentModel, err := factory.Intent(ctx)
	if err != nil {
		closeAll(nil)
		return nil, err
	}
	rewriteModel, err := factory.Rewrite(ctx)
	if err != nil {
		closeAll(nil)
		return nil, err
	}
	summaryModel, err := factory.Summary(ctx)
	if err != nil {
		closeAll(nil)
		return nil, err
	}

	budget := session.ComputeBudget(session.BudgetParams{
		ModelName:             cfg.Model,
		ModelContextWindow:    cfg.ModelContextWindow,
		MaxOutputTokens:       cfg.MaxOutputTokens,
		MaxUserInputTokens:    cfg.MaxUserInputTokens,
		MaxAgentSteps:         cfg.MaxAgentSteps,
		ToolResultMaxTokens:   cfg.ToolResultMaxTokens,
		RerankTopK:            cfg.RerankTopK,
		ContextTargetTurns:    cfg.ContextTargetTurns,
		Layer1Ratio:           float64(cfg.Layer1Ratio),
		SummaryInjectSegments: cfg.SummaryInjectSegments,
	})
	if !budget.Healthy {
		slog.Error("上下文预算不足，请调大 MODEL_CONTEXT_WINDOW 或调小单轮输入/输出/工具步数配置",
			"model", cfg.Model,
			"budget", budget.SummaryString(),
		)
	} else {
		slog.Info("上下文预算自检通过",
			"model", cfg.Model,
			"window_matched", budget.WindowMatched,
			"budget", budget.SummaryString(),
		)
	}
	ctxMgr := session.NewContextManager(repo, session.NewLLMSummarizer(summaryModel, tpl), session.ContextManagerOptions{
		Budget: budget,
		Layer2: session.Layer2Options{
			ReplyMaxChars: cfg.Layer2ReplyMaxChars,
			ToolMaxChars:  cfg.Layer2ToolMaxChars,
		},
		InjectSegments: cfg.SummaryInjectSegments,
	})

	var index *kb.Milvus
	var reranker *kb.Reranker
	embedder, setupErr := kb.NewEmbedder(cfg.EmbedBaseURL, cfg.EmbedAPIKey, nil)
	if setupErr == nil {
		reranker, setupErr = kb.NewReranker(cfg.RerankBaseURL, cfg.RerankAPIKey, cfg.RerankModel, nil)
	}
	if setupErr == nil {
		index, setupErr = kb.NewMilvus(ctx, cfg.MilvusAddress, kb.KnowledgeCollection)
	}
	if setupErr != nil {
		slog.Warn("知识检索初始化失败,query_faq 将返回工具错误", "err", setupErr)
	}
	registry := tools.NewRegistry()
	if err := tools.RegisterBusiness(registry, &tools.Deps{
		Repo:            repo,
		Now:             time.Now,
		FAQTimeout:      cfg.FAQToolTimeout,
		QueryFAQ:        faqPipelineLookup(cfg, repo, extractModel, embedder, reranker, index, setupErr),
		DemoTicketDelay: cfg.DemoTicketDelay,
	}); err != nil {
		closeAll(index)
		return nil, err
	}
	mcpProvider := tools.NewMCPClientProvider([]tools.MCPServerEndpoint{
		{Name: "logistics", URL: cfg.MCPLogisticsURL},
		{Name: "aftersales", URL: cfg.MCPAftersalesURL},
	}, cfg.MCPToolTimeout)
	registry.SetMCPProvider(mcpProvider)
	executor := tools.NewExecutor(registry, cfg.ToolDefaultTimeout, cfg.ToolMaxParallel, cfg.ToolMaxParallel)
	toolEngine := tools.NewEngine(tools.EngineConfig{
		DefaultTimeout: cfg.ToolDefaultTimeout,
		MCPTimeout:     cfg.MCPToolTimeout,
		MaxRetries:     cfg.ToolMaxRetries,
		MaxParallel:    cfg.ToolMaxParallel,
		MaxCalls:       cfg.ToolMaxParallel * 2,
		Audit:          repo,
	})
	obs := observability.New(observability.Config{
		PublicKey: cfg.LangfusePublicKey,
		SecretKey: cfg.LangfuseSecretKey,
		BaseURL:   cfg.LangfuseBaseURL,
	})
	if obs.Enabled() {
		slog.Info("Langfuse 可观测已启用", "base_url", cfg.LangfuseBaseURL)
	} else {
		slog.Info("Langfuse 未配置,观测回调跳过(no-op)")
	}
	var graphKnowledge graph.KnowledgeSearcher
	var graphPolicy graph.PolicySearcher
	var publisher flywheel.ChunkPublisher
	if setupErr == nil {
		// Recorder 置 nil: 强制 RAG 路的低置信度写库由图内 fallback_reply 节点统一落库,避免重复写入。
		pipe := newFAQPipeline(cfg, nil, extractModel, embedder, reranker, index)
		graphKnowledge = pipe
		graphPolicy = policyRetrieverAdapter{retriever: pipe.Retriever}
		publisher = &kb.Publisher{Repo: repo, Embedder: embedder, Index: index}
	}
	chatSvc, err := chat.New(chat.Deps{
		Model:           toolCalling,
		Templates:       tpl,
		Repo:            repo,
		Tools:           registry,
		Executor:        executor,
		ToolEngine:      toolEngine,
		// 注意: Coref 输出纯文本而非 JSON,使用低温度无 json_object 的 rewriteModel 避免 400 且降低改写漂移。
		Coref:           graph.LLMCorefResolver{Model: rewriteModel, Templates: tpl},
		Classifier:      graph.LLMIntentClassifier{Model: intentModel, Templates: tpl},
		Expander:        graph.LLMQueryExpander{Model: extractModel, Templates: tpl},
		Knowledge:       graphKnowledge,
		Policy:          graphPolicy,
		CheckpointStore: repo.CheckpointStore(),
		ContextManager:  ctxMgr,
		Observability:   obs,
	}, chat.Options{
		ShopName:      cfg.ShopName,
		AgentName:     cfg.AgentName,
		TokenBudget:   budget.WindowBudget,
		MaxAgentSteps: cfg.MaxAgentSteps,
	})
	if err != nil {
		obs.Flush()
		closeAll(index)
		return nil, err
	}
	extractSvc := aftersales.New(extractModel, tpl)
	fwPipe := &flywheel.Pipeline{
		Store:      repo,
		Normalizer: flywheel.LLMNormalizer{Model: extractModel, Templates: tpl},
	}
	reviewSvc := &flywheel.ReviewService{
		Store:     repo,
		Publisher: publisher,
		Pipeline:  fwPipe,
	}
	return &App{
		Config:      cfg,
		ctxMgr:      ctxMgr,
		mcpProvider: mcpProvider,
		obs:         obs,
		index:       index,
		sqlDB:       sqlDB,
		Chat:        chatSvc,
		Extract:     extractSvc,
		Router: api.NewRouter(
			api.NewChatHandler(chatSvc, cfg.Model),
			api.NewExtractHandler(extractSvc),
			api.NewActionsHandler(repo, time.Now).WithChat(chatSvc, cfg.Model),
			api.NewConversationsHandler(repo),
			api.NewFeedbackHandler(repo, repo.CheckpointStore()),
			api.NewReviewHandler(reviewSvc),
			api.NewObservabilityHandler(repo, api.ObservabilityOptions{
				ActiveThreshold: float64(cfg.EvidenceConfidenceThreshold),
				LangfuseEnabled: obs.Enabled(),
				LangfuseURL:     cfg.LangfuseBaseURL,
			}),
		),
	}, nil
}

func (a *App) Close(ctx context.Context) error {
	var firstErr error
	if a.ctxMgr != nil {
		if err := a.ctxMgr.WaitContext(ctx); err != nil {
			slog.Warn("等待后台摘要任务排空超时,已取消剩余任务", "err", err)
		}
	}
	if a.obs != nil {
		a.obs.FlushContext(ctx)
	}
	if a.mcpProvider != nil {
		a.mcpProvider.Close()
	}
	if a.index != nil {
		if err := a.index.Close(ctx); err != nil {
			firstErr = err
		}
	}
	if a.sqlDB != nil {
		if err := a.sqlDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func newFAQPipeline(
	cfg *config.Config,
	recorder kb.LowConfRecorder,
	auxModel model.BaseChatModel,
	embedder *kb.Embedder,
	reranker *kb.Reranker,
	index *kb.Milvus,
) kb.FAQPipeline {
	return kb.FAQPipeline{
		Understander: kb.LLMQueryUnderstander{Model: auxModel},
		Retriever: kb.Retriever{
			Embedder:      embedder,
			Index:         index,
			Reranker:      reranker,
			RecallTopK:    cfg.RecallTopK,
			RerankTopK:    cfg.RerankTopK,
			SubquerySplit: cfg.SubquerySplit,
		},
		SelfChecker:         kb.LLMSelfChecker{Model: auxModel},
		Recorder:            recorder,
		MinScore:            cfg.RerankMinScore,
		ConfidenceThreshold: cfg.EvidenceConfidenceThreshold,
		TopK:                cfg.RerankTopK,
	}
}

type policyRetrieverAdapter struct {
	retriever kb.Retriever
}

func (a policyRetrieverAdapter) SearchHybridRerank(ctx context.Context, query string) ([]kb.VectorHit, error) {
	return a.retriever.Search(ctx, kb.SearchRequest{
		Query:      query,
		BM25Text:   query,
		Strategy:   kb.StrategyHybridRerank,
		DisableSub: true,
	})
}

func faqPipelineLookup(
	cfg *config.Config,
	repo *store.Repo,
	auxModel model.BaseChatModel,
	embedder *kb.Embedder,
	reranker *kb.Reranker,
	index *kb.Milvus,
	setupErr error,
) func(context.Context, string, string) (tools.FAQOutput, error) {
	pipe := newFAQPipeline(cfg, repo, auxModel, embedder, reranker, index)
	return func(ctx context.Context, question, category string) (tools.FAQOutput, error) {
		if setupErr != nil {
			return tools.FAQOutput{}, fmt.Errorf("知识检索配置无效")
		}
		var convIDPtr *int64
		if cid, ok := tools.ConversationFromContext(ctx); ok && cid > 0 {
			convIDPtr = &cid
		}
		res, err := pipe.Query(ctx, question, category, convIDPtr)
		if err != nil {
			return tools.FAQOutput{}, fmt.Errorf("混合检索失败: %w", err)
		}
		cits := make([]tools.Citation, len(res.Citations))
		for i, c := range res.Citations {
			cits[i] = tools.Citation{
				N:           c.N,
				ID:          c.ID,
				SectionPath: c.SectionPath,
				Question:    c.Question,
				Answer:      c.Answer,
				ContentType: c.ContentType,
			}
		}
		suff := res.Sufficient
		return tools.FAQOutput{
			Found:      suff,
			Sufficient: &suff,
			Evidence:   res.Evidence,
			Citations:  cits,
			Source:     res.Source,
			Reason:     res.Reason,
		}, nil
	}
}
