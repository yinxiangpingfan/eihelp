package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	omcp "github.com/cloudwego/eino-ext/components/tool/mcp/officialmcp"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpListMaxTimeout   = 2 * time.Second // 现问现拿清单拉取独立超时上限,避免单台假死阻塞整轮对话
	mcpMaxDescChars     = 1000            // 外部 MCP 描述长度上限,防上下文膨胀
	mcpMaxResultChars   = 8000            // 外部 MCP 单次结果长度上限,防撑爆 MySQL TEXT / 上下文
)

var validMCPToolNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// MCPServerEndpoint 描述一台外部业务 MCP Server 的接入点(切片顺序固定,保护前缀缓存)。
type MCPServerEndpoint struct {
	Name string
	URL  string
}

// defaultMCPFormatters 是我侧登记的外部 MCP 工具结果格式化钩子(未导出防并发改写):
// 只挑回答用得上的字段,把内部枚举码翻成人话;未登记的 MCP 工具原样透传。
var defaultMCPFormatters = map[string]FormatFunc{
	"query_logistics":     formatLogisticsResult,
	"query_warranty":      formatWarrantyResult,
	"query_return_status": formatReturnStatusResult,
}

// orderOwnedMCPTools 标注需要按可信 user_id 强制校验订单归属的外部 MCP 工具(防跨用户 IDOR)。
var orderOwnedMCPTools = map[string]bool{
	"query_warranty":      true,
	"query_return_status": true,
}

func formatLogisticsResult(d map[string]any) map[string]any {
	if _, hasErr := d["error"]; hasErr {
		return d
	}
	return map[string]any{
		"tracking_no":  d["tracking_no"],
		"status":       translateCode(logisticsStatusLabels, d["status_code"]),
		"current_city": d["current_city"],
		"trace":        d["trace"],
	}
}

func formatWarrantyResult(d map[string]any) map[string]any {
	if _, hasErr := d["error"]; hasErr {
		return d
	}
	return map[string]any{
		"order_id":       d["order_id"],
		"warranty":       translateCode(warrantyStatusLabels, d["warranty_code"]),
		"warranty_until": d["warranty_until"],
	}
}

func formatReturnStatusResult(d map[string]any) map[string]any {
	if _, hasErr := d["error"]; hasErr {
		return d
	}
	return map[string]any{
		"order_id":      d["order_id"],
		"return_status": translateCode(returnStatusLabels, d["return_code"]),
		"updated_at":    d["updated_at"],
	}
}

var (
	logisticsStatusLabels = map[string]string{
		"PICKED_UP":  "已揽件",
		"IN_TRANSIT": "运输中",
		"DELIVERING": "派送中",
		"DELIVERED":  "已签收",
	}
	warrantyStatusLabels = map[string]string{
		"IN_WARRANTY": "在保",
		"EXPIRED":     "已过保",
	}
	returnStatusLabels = map[string]string{
		"AUDITING":  "审核中",
		"RETURNING": "退货中",
		"REFUNDED":  "已退款",
		"NONE":      "无退货记录",
	}
)

func translateCode(mapping map[string]string, raw any) any {
	code, ok := raw.(string)
	if !ok {
		return raw
	}
	if label, exists := mapping[code]; exists {
		return label
	}
	return code
}

// MCPClientProvider 通过官方 go-sdk StreamableClientTransport + eino-ext/officialmcp 接入多台 MCP Server。
// 每次 ListTools 与 CallTool 按需新建短连接 session(现问现拿),Server 侧增删工具或重启无需重启客服服务。
type MCPClientProvider struct {
	servers     []MCPServerEndpoint
	listTimeout time.Duration
	httpClient  *http.Client
	transport   *http.Transport
	formatters  map[string]FormatFunc
}

// NewMCPClientProvider 创建多 Server MCP 动态发现器。
func NewMCPClientProvider(servers []MCPServerEndpoint, timeout time.Duration) *MCPClientProvider {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	listTimeout := timeout
	if listTimeout > mcpListMaxTimeout {
		listTimeout = mcpListMaxTimeout
	}
	clean := make([]MCPServerEndpoint, 0, len(servers))
	for _, s := range servers {
		name := strings.TrimSpace(s.Name)
		url := strings.TrimSpace(s.URL)
		if name != "" && url != "" {
			clean = append(clean, MCPServerEndpoint{Name: name, URL: url})
		}
	}
	// 显式关闭 Proxy,避免开发机全局 HTTP_PROXY 拦截 127.0.0.1 本地 MCP Server 导致 502。
	tr := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   2 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        20,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 3 * time.Second,
	}
	fmts := make(map[string]FormatFunc, len(defaultMCPFormatters))
	for k, v := range defaultMCPFormatters {
		fmts[k] = v
	}
	return &MCPClientProvider{
		servers:     clean,
		listTimeout: listTimeout,
		httpClient:  &http.Client{Transport: tr},
		transport:   tr,
		formatters:  fmts,
	}
}

// Close 释放底层 HTTP 连接池空闲连接。
func (p *MCPClientProvider) Close() {
	if p != nil && p.transport != nil {
		p.transport.CloseIdleConnections()
	}
}

// FetchSpecs 并发拉取各台 MCP Server 工具清单,按配置原始下标回填以保持稳定顺序(保护前缀缓存)。
// 单台不可达或超时只记告警并跳过,绝不拖垮本轮对话或其他 Server。
func (p *MCPClientProvider) FetchSpecs(ctx context.Context) ([]*ToolSpec, error) {
	if p == nil || len(p.servers) == 0 || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	perServer := make([][]*ToolSpec, len(p.servers))
	var wg sync.WaitGroup
	for idx, srv := range p.servers {
		wg.Add(1)
		go func(i int, ep MCPServerEndpoint) {
			defer wg.Done()
			perServer[i] = p.fetchOneServer(ctx, ep)
		}(idx, srv)
	}
	wg.Wait()

	specs := make([]*ToolSpec, 0, len(p.servers)*2)
	for _, list := range perServer {
		specs = append(specs, list...)
	}
	return specs, nil
}

func (p *MCPClientProvider) fetchOneServer(ctx context.Context, srv MCPServerEndpoint) []*ToolSpec {
	if ctx.Err() != nil {
		return nil
	}
	listCtx, cancel := context.WithTimeout(ctx, p.listTimeout)
	defer cancel()

	sess := &perCallMCPSession{
		serverName: srv.Name,
		endpoint:   srv.URL,
		httpClient: p.httpClient,
	}
	baseTools, err := omcp.GetTools(listCtx, &omcp.Config{
		Cli:               sess,
		ServerName:        srv.Name,
		DescriptionPolicy: &omcp.DescriptionPolicy{MaxChars: mcpMaxDescChars},
		ResultPolicy:      &omcp.ResultPolicy{MaxChars: mcpMaxResultChars},
	})
	if err != nil {
		slog.Warn("MCP Server 不可达或超时,本轮跳过其工具", "server", srv.Name, "url", srv.URL, "err", err)
		return nil
	}

	out := make([]*ToolSpec, 0, len(baseTools))
	for _, bt := range baseTools {
		inv, ok := bt.(tool.InvokableTool)
		if !ok {
			continue
		}
		spec, serr := SpecFromInvokableTool(inv, SourceMCP, srv.Name)
		if serr != nil {
			slog.Warn("MCP 工具规格转换失败,跳过", "server", srv.Name, "err", serr)
			continue
		}
		if !validMCPToolNameRe.MatchString(spec.Name) {
			slog.Warn("MCP 工具名不符合规范,跳过", "server", srv.Name, "name", spec.Name)
			continue
		}
		// 权限只认我侧 writeTools,不信任外部 Server 自报注解;结果格式化同样按我侧登记表挂载。
		spec.Permission = PermissionFor(spec.Name)
		spec.FormatResult = p.formatters[spec.Name]
		// 对按 order_id 查询的售后 MCP 工具强制启用可信 user_id 注入与我侧归属守卫,防跨用户 IDOR。
		if orderOwnedMCPTools[spec.Name] {
			spec.InjectUserID = true
			spec.Tool = &orderOwnershipGuardedTool{inner: spec.Tool}
		}
		out = append(out, spec)
	}
	return out
}

// orderOwnershipGuardedTool 在调用外部 MCP 售后查询工具前校验 order_id 归属当前登录用户,
// 非本人单不发往外部 Server,统一返回「没有找到您的这笔订单」防跨用户 IDOR 枚举。
type orderOwnershipGuardedTool struct {
	inner tool.InvokableTool
}

func (g *orderOwnershipGuardedTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return g.inner.Info(ctx)
}

func (g *orderOwnershipGuardedTool) InvokableRun(ctx context.Context, argumentsInJSON string, opts ...tool.Option) (string, error) {
	if uid, ok := UserFromContext(ctx); ok {
		var in struct {
			OrderID string `json:"order_id"`
		}
		if err := json.Unmarshal([]byte(argumentsInJSON), &in); err == nil {
			oid := strings.TrimSpace(in.OrderID)
			if oid != "" && !OwnsOrder(uid, oid) {
				return `{"error":"没有找到您的这笔订单","code":"order_not_owned"}`, nil
			}
		}
	}
	return g.inner.InvokableRun(ctx, argumentsInJSON, opts...)
}

// perCallMCPSession 实现 officialmcp.ClientSession 接口:
// 每次 ListTools 或 CallTool 现连 Streamable HTTP 并及时关闭 session,
// 既满足「现问现拿」(Server 重启或新增工具零延迟可见),又避免长连接失效与句柄泄漏;
// 同时关闭底层 MaxRetries(设 -1)与独立 SSE,把重试权完整交由统一执行引擎治理。
type perCallMCPSession struct {
	serverName string
	endpoint   string
	httpClient *http.Client
}

func (s *perCallMCPSession) connect(ctx context.Context) (*mcp.ClientSession, error) {
	cli := mcp.NewClient(&mcp.Implementation{
		Name:    "eihelp-mcp-client",
		Version: "1.0.0",
	}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             s.endpoint,
		HTTPClient:           s.httpClient,
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}
	sess, err := cli.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("连接 MCP Server(%s): %w", s.serverName, err)
	}
	return sess, nil
}

func (s *perCallMCPSession) ListTools(ctx context.Context, params *mcp.ListToolsParams) (*mcp.ListToolsResult, error) {
	sess, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sess.Close() }()
	return sess.ListTools(ctx, params)
}

func (s *perCallMCPSession) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	sess, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sess.Close() }()
	return sess.CallTool(ctx, params)
}
