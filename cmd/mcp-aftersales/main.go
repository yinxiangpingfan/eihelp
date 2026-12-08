// Command mcp-aftersales 是 ch08 自建的售后业务 MCP Server 独立进程(Streamable HTTP, 默认 127.0.0.1:8102/mcp)。
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/yinxiangpingfan/eihelp/internal/mcpserver"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8102"
	}
	opts := mcpserver.OptionsFromEnv()
	srv := mcpserver.NewAftersalesServer(opts)
	if err := mcpserver.ServeHTTP(ctx, "aftersales", "127.0.0.1:"+port, srv); err != nil {
		slog.Error("售后 MCP Server 退出异常", "err", err)
		os.Exit(1)
	}
}
