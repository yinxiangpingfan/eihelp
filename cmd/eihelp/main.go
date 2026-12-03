// Command eihelp 启动 ch01 的纯对话客服服务。
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/aftersales"
	"github.com/yinxiangpingfan/eihelp/internal/api"
	"github.com/yinxiangpingfan/eihelp/internal/chat"
	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/session"
)

func main() {
	envPath := flag.String("env", ".env", ".env 文件路径;文件不存在则只读进程环境变量")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	cfg, err := config.Load(*envPath)
	if err != nil {
		logger.Error("配置加载失败", "err", err)
		os.Exit(1)
	}

	router, err := buildRouter(context.Background(), cfg)
	if err != nil {
		logger.Error("装配服务失败", "err", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		logger.Info("eihelp 已启动", "addr", srv.Addr, "model", cfg.Model, "base_url", cfg.BaseURL)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP 服务异常退出", "err", err)
			os.Exit(1)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	logger.Info("收到退出信号,正在关闭")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("关闭 HTTP 服务失败", "err", err)
	}
}

// buildRouter 按依赖方向装配:config → llm / prompt / session → chat / aftersales → api。
func buildRouter(ctx context.Context, cfg *config.Config) (http.Handler, error) {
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
	return api.NewRouter(api.NewChatHandler(chatSvc, cfg.Model), api.NewExtractHandler(extractSvc)), nil
}
