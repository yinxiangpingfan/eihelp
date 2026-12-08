// Package mcpserver 是 ch08 自建的两个业务 MCP Server(物流 / 售后),
// 使用 MCP 官方 Go SDK(github.com/modelcontextprotocol/go-sdk/mcp)并走 Streamable HTTP 传输。
// Server 内部按入参做确定性种子随机生成 mock 数据,不接真实系统、不建表;
// 内部枚举码与内部字段原样返回,由客服 Client 侧负责裁剪字段并翻译成中文。
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Options 控制 mock MCP Server 的运行参数。
type Options struct {
	Delay          time.Duration // MOCK_DELAY_SECONDS: >0 时每次工具调用人为延迟,用于验收 6 超时与重试演示
	EnableExtraETA bool          // ENABLE_EXTRA_DEMO_TOOL: 为 true 时额外注册 query_delivery_eta 工具(用于验收 3 热增工具演示)
}

// OptionsFromEnv 从环境变量读取 MCP Server 运行参数。
func OptionsFromEnv() Options {
	var opts Options
	if raw := strings.TrimSpace(os.Getenv("MOCK_DELAY_SECONDS")); raw != "" {
		if sec, err := strconv.ParseFloat(raw, 64); err == nil && sec > 0 {
			opts.Delay = time.Duration(sec * float64(time.Second))
		}
	}
	if raw := strings.TrimSpace(os.Getenv("ENABLE_EXTRA_DEMO_TOOL")); raw == "1" || strings.EqualFold(raw, "true") {
		opts.EnableExtraETA = true
	}
	return opts
}

var (
	logisticsStatusCodes = []string{"PICKED_UP", "IN_TRANSIT", "DELIVERING", "DELIVERED"}
	logisticsCities      = []string{"深圳", "广州", "杭州", "上海", "成都"}
	warrantyCodes        = []string{"IN_WARRANTY", "EXPIRED"}
	returnCodes          = []string{"AUDITING", "RETURNING", "REFUNDED", "NONE"}
)

type queryLogisticsArgs struct {
	TrackingNo string `json:"tracking_no" jsonschema:"物流单号(形如 SF 开头),需先用 query_order 查订单拿到该单号"`
}

type queryETAArgs struct {
	TrackingNo string `json:"tracking_no" jsonschema:"物流单号(形如 SF 开头)"`
}

type queryOrderIDArgs struct {
	OrderID string `json:"order_id" jsonschema:"订单号,例如 1001"`
}

// NewLogisticsServer 创建物流业务 MCP Server(默认提供 query_logistics)。
func NewLogisticsServer(opts Options) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "logistics",
		Version: "1.0.0",
	}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "query_logistics",
		Description: "用物流单号(tracking_no)查询物流状态、当前位置和轨迹。用于用户询问物流/快递到哪了时。" +
			"物流单号不是订单号,需先用 query_order 查订单拿到 tracking_no,再调用本工具。",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in queryLogisticsArgs) (*mcp.CallToolResult, any, error) {
		if err := sleepWithContext(ctx, opts.Delay); err != nil {
			return nil, nil, err
		}
		tn := strings.TrimSpace(in.TrackingNo)
		if tn == "" {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: "tracking_no 不能为空"}},
			}, nil, nil
		}
		rng := seededRand("logistics:" + tn)
		code := logisticsStatusCodes[rng.Intn(len(logisticsStatusCodes))]
		city := logisticsCities[rng.Intn(len(logisticsCities))]
		payload := map[string]any{
			"tracking_no":  tn,
			"status_code":  code, // 内部枚举码,交由 Client 侧翻译成中文
			"current_city": city,
			"trace":        []string{city + "分拨中心 已发出", "内部状态码:" + code},
			"carrier_code": "SF-EXP-01", // 内部承运商编码,Client 侧应剔除
		}
		return jsonTextResult(payload), nil, nil
	})

	if opts.EnableExtraETA {
		AddLogisticsETATool(srv, opts.Delay)
	}
	return srv
}

// AddLogisticsETATool 为物流 Server 动态添加一个预计签收时间查询工具(用于验收 3 热增工具演示)。
func AddLogisticsETATool(srv *mcp.Server, delay time.Duration) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "query_delivery_eta",
		Description: "根据物流单号(tracking_no)查询快递预计送达时间窗与派件网点。用户问快递大概什么时候送到/预计几天到时调用。",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in queryETAArgs) (*mcp.CallToolResult, any, error) {
		if err := sleepWithContext(ctx, delay); err != nil {
			return nil, nil, err
		}
		tn := strings.TrimSpace(in.TrackingNo)
		if tn == "" {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: "tracking_no 不能为空"}},
			}, nil, nil
		}
		rng := seededRand("eta:" + tn)
		city := logisticsCities[rng.Intn(len(logisticsCities))]
		hours := 12 + rng.Intn(48)
		payload := map[string]any{
			"tracking_no": tn,
			"eta_window":  fmt.Sprintf("预计 %d 小时内送达(以实际派送为准)", hours),
			"station":     city + "高新派送站",
		}
		return jsonTextResult(payload), nil, nil
	})
}

// NewAftersalesServer 创建售后业务 MCP Server(提供 query_warranty 与 query_return_status)。
func NewAftersalesServer(opts Options) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "aftersales",
		Version: "1.0.0",
	}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "query_warranty",
		Description: "查询某订单商品是否在保修期内(在保状态、到期日)。用于用户问保修/在保时。",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in queryOrderIDArgs) (*mcp.CallToolResult, any, error) {
		if err := sleepWithContext(ctx, opts.Delay); err != nil {
			return nil, nil, err
		}
		oid := strings.TrimSpace(in.OrderID)
		if oid == "" {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: "order_id 不能为空"}},
			}, nil, nil
		}
		rng := seededRand("warranty:" + oid)
		code := warrantyCodes[rng.Intn(len(warrantyCodes))]
		payload := map[string]any{
			"order_id":       oid,
			"warranty_code":  code, // 内部枚举码,Client 侧翻译
			"warranty_until": fmt.Sprintf("2026-%02d-%02d", 8+rng.Intn(5), 1+rng.Intn(28)),
			"policy_ref":     "AS-POLICY-07", // 内部政策编号,Client 侧应剔除
		}
		return jsonTextResult(payload), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "query_return_status",
		Description: "查询某订单的退货进度(审核中/退货中/已退款/无退货记录)。用于用户问退货到哪一步了。",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in queryOrderIDArgs) (*mcp.CallToolResult, any, error) {
		if err := sleepWithContext(ctx, opts.Delay); err != nil {
			return nil, nil, err
		}
		oid := strings.TrimSpace(in.OrderID)
		if oid == "" {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: "order_id 不能为空"}},
			}, nil, nil
		}
		rng := seededRand("return:" + oid)
		code := returnCodes[rng.Intn(len(returnCodes))]
		payload := map[string]any{
			"order_id":    oid,
			"return_code": code, // 内部枚举码,Client 侧翻译
			"updated_at":  fmt.Sprintf("2026-07-%02d 10:00", 1+rng.Intn(16)),
		}
		return jsonTextResult(payload), nil, nil
	})

	return srv
}

// NewHTTPHandler 返回挂载在 /mcp 的 Streamable HTTP Handler(无状态模式,重启后客户端无需重新握手旧会话)。
func NewHTTPHandler(srv *mcp.Server) http.Handler {
	mux := http.NewServeMux()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
	})
	mux.Handle("/mcp", h)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return mux
}

// ServeHTTP 启动独立 Streamable HTTP MCP Server 进程并监听 ctx 优雅退出。
func ServeHTTP(ctx context.Context, name, addr string, srv *mcp.Server) error {
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           NewHTTPHandler(srv),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("MCP Server 启动", "server", name, "addr", "http://"+addr+"/mcp")
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutCtx)
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func seededRand(key string) *rand.Rand {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return rand.New(rand.NewSource(int64(h.Sum64())))
}

func jsonTextResult(v any) *mcp.CallToolResult {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	text := strings.TrimSuffix(buf.String(), "\n")
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: text},
		},
	}
}
