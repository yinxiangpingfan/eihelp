// Package app 负责装配:config → llm / prompt / session → chat / aftersales → api。
// main 和 eval 两个入口共用这一份装配,避免"服务里能跑、评估时走的是另一套"。
package app

import (
	"context"
	"net/http"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/aftersales"
	"github.com/yinxiangpingfan/eihelp/internal/api"
	"github.com/yinxiangpingfan/eihelp/internal/chat"
	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/session"
)

// App 是装配好的整棵依赖树。Router 是 HTTP 入口,Chat / Extract 供评估脚本直接调用。
type App struct {
	Config  *config.Config
	Chat    *chat.Service
	Extract *aftersales.Service
	Router  http.Handler
}

// New 按配置装配。构造模型不触网,密钥是否有效要到第一次调用才知道。
func New(ctx context.Context, cfg *config.Config) (*App, error) {
	tpl, err := prompt.Load()
	if err != nil {
		return nil, err
	}
	factory := llm.NewFactory(cfg)
	chatModel, err := factory.Chat(ctx)
	if err != nil {
		return nil, err
	}
	extractModel, err := factory.Extract(ctx)
	if err != nil {
		return nil, err
	}
	store := session.NewStore(1000, 2*time.Hour)
	chatSvc := chat.New(chatModel, tpl, store, chat.Options{
		ShopName:    cfg.ShopName,
		AgentName:   cfg.AgentName,
		TokenBudget: cfg.HistoryTokenBudget,
	})
	extractSvc := aftersales.New(extractModel, tpl)
	return &App{
		Config:  cfg,
		Chat:    chatSvc,
		Extract: extractSvc,
		Router:  api.NewRouter(api.NewChatHandler(chatSvc, cfg.Model), api.NewExtractHandler(extractSvc)),
	}, nil
}
