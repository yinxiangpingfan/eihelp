// Command mcp-logistics 是 ch08 自建的物流业务 MCP Server 独立进程(Streamable HTTP, 默认 127.0.0.1:8101/mcp)。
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
		port = "8101"
	}
	opts := mcpserver.OptionsFromEnv()
	srv := mcpserver.NewLogisticsServer(opts)
	if err := mcpserver.ServeHTTP(ctx, "logistics", "127.0.0.1:"+port, srv); err != nil {
		slog.Error("物流 MCP Server 退出异常", "err", err)
		os.Exit(1)
	}
}
