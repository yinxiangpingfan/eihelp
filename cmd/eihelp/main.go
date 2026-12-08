// Command eihelp 启动客服服务。
package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/app"
	"github.com/yinxiangpingfan/eihelp/internal/config"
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

	var logFile *os.File
	if path := strings.TrimSpace(cfg.LogFile); path != "" {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			_ = os.MkdirAll(dir, 0o755)
		}
		f, fErr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if fErr != nil {
			logger.Warn("打开日志文件失败,仅输出到终端", "path", path, "err", fErr)
		} else {
			logFile = f
			defer logFile.Close()
			logger = slog.New(slog.NewTextHandler(io.MultiWriter(os.Stdout, logFile), nil))
			slog.SetDefault(logger)
		}
	}

	a, err := app.New(context.Background(), cfg)
	if err != nil {
		logger.Error("装配服务失败", "err", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           a.Router,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		logger.Info("eihelp 已启动", "addr", srv.Addr, "model", cfg.Model, "base_url", cfg.BaseURL, "log_file", cfg.LogFile)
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
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	if err := a.Close(closeCtx); err != nil {
		logger.Error("关闭服务资源失败", "err", err)
	}
}
