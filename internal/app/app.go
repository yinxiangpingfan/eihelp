// Package app 负责装配:config → store / llm / prompt / tools → chat / aftersales → api。
// main 和 eval 两个入口共用这一份装配,避免"服务里能跑、评估时走的是另一套"。
package app

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/cloudwego/eino/components/model"

	"github.com/yinxiangpingfan/eihelp/internal/aftersales"
	"github.com/yinxiangpingfan/eihelp/internal/api"
	"github.com/yinxiangpingfan/eihelp/internal/chat"
	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

// App 是装配好的整棵依赖树。Router 是 HTTP 入口,Chat / Extract 供评估脚本直接调用。
type App struct {
	Config  *config.Config
	Chat    *chat.Service
	Extract *aftersales.Service
	Router  http.Handler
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
	repo := store.NewRepo(db)

	factory := llm.NewFactory(cfg)
	chatModel, err := factory.Chat(ctx)
	if err != nil {
		return nil, err
	}
	toolCalling, ok := chatModel.(model.ToolCallingChatModel)
	if !ok {
		return nil, fmt.Errorf("对话模型不支持工具调用(需要 ToolCallingChatModel)")
	}
	extractModel, err := factory.Extract(ctx)
	if err != nil {
		return nil, err
	}

	registry := tools.NewRegistry()
	if err := tools.RegisterBusiness(registry, &tools.Deps{Repo: repo, Now: time.Now}); err != nil {
		return nil, err
	}
	executor := tools.NewExecutor(registry, cfg.ToolTimeout, cfg.ToolMaxParallel, cfg.ToolMaxParallel)
	chatSvc, err := chat.New(chat.Deps{
		Model:     toolCalling,
		Templates: tpl,
		Repo:      repo,
		Tools:     registry,
		Executor:  executor,
	}, chat.Options{ShopName: cfg.ShopName, AgentName: cfg.AgentName, TokenBudget: cfg.HistoryTokenBudget})
	if err != nil {
		return nil, err
	}
	extractSvc := aftersales.New(extractModel, tpl)
	return &App{
		Config:  cfg,
		Chat:    chatSvc,
		Extract: extractSvc,
		Router:  api.NewRouter(api.NewChatHandler(chatSvc, cfg.Model), api.NewExtractHandler(extractSvc)),
	}, nil
}
