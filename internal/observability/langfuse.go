// Package observability 封装自部署 Langfuse v3 的 Eino 回调挂载、意图元数据标注与按意图 Cost Control 查询。
// 纪律: 观测是旁路增强,不是强依赖——未配置时全量 no-op,任何上报失败只记 warn,绝不阻断或拖慢业务流。
package observability

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	einolangfuse "github.com/cloudwego/eino-ext/callbacks/langfuse"
	"github.com/cloudwego/eino/callbacks"
	"github.com/google/uuid"
)

const (
	defaultUpsertTimeout  = 3 * time.Second
	defaultMetricsTimeout = 15 * time.Second
	defaultQueueSize      = 256
	defaultMetricsLimit   = 1000
	intentTagPrefix       = "intent:"
)

// Config 描述自部署 Langfuse 连接参数;三项均非空才启用。
type Config struct {
	PublicKey   string
	SecretKey   string
	BaseURL     string
	Release     string
	Environment string
	HTTPClient  *http.Client // 可选,供单测注入 mock transport
}

// Enabled 当且仅当 PublicKey / SecretKey / BaseURL 全部非空时返回 true。
func (c Config) Enabled() bool {
	return strings.TrimSpace(c.PublicKey) != "" &&
		strings.TrimSpace(c.SecretKey) != "" &&
		strings.TrimSpace(c.BaseURL) != ""
}

type traceIDContextKey struct{}

// WithTraceID 将本轮 trace_id 写入 ctx,供图内节点(如 classify_intent)读取。
func WithTraceID(ctx context.Context, traceID string) context.Context {
	if strings.TrimSpace(traceID) == "" {
		return ctx
	}
	return context.WithValue(ctx, traceIDContextKey{}, strings.TrimSpace(traceID))
}

// TraceIDFromContext 从 ctx 读取本轮 trace_id。
func TraceIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(traceIDContextKey{}).(string)
	return v
}

// NewTraceID 生成一条新的 UUID trace_id。
func NewTraceID() string {
	return uuid.NewString()
}

type asyncUpsertTask struct {
	body traceUpsertBody
	kind string
}

// Tracker 持有 Eino Langfuse CallbackHandler、有界异步标注队列与旁路 HTTP 客户端。
type Tracker struct {
	enabled     bool
	publicKey   string
	secretKey   string
	baseURL     string
	release     string
	environment string
	handler     callbacks.Handler
	flusher     func()
	httpClient  *http.Client

	queue     chan asyncUpsertTask
	wg        sync.WaitGroup
	closeOnce sync.Once
	mu        sync.RWMutex
	closed    bool
}

// New 根据配置构造 Tracker;未配置三变量时返回安全 no-op 实例。
func New(cfg Config) *Tracker {
	if !cfg.Enabled() {
		return &Tracker{enabled: false}
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	pub := strings.TrimSpace(cfg.PublicKey)
	sec := strings.TrimSpace(cfg.SecretKey)
	release := strings.TrimSpace(cfg.Release)
	if release == "" {
		release = "eihelp-ch09"
	}
	env := strings.TrimSpace(cfg.Environment)
	if env == "" {
		env = "local"
	}

	warnLoopbackProxy(baseURL)

	cbh, flusher := einolangfuse.NewLangfuseHandler(&einolangfuse.Config{
		Host:          baseURL,
		PublicKey:     pub,
		SecretKey:     sec,
		Threads:       2,
		Timeout:       5 * time.Second,
		FlushAt:       10,
		FlushInterval: 500 * time.Millisecond,
		MaxRetry:      2,
		Release:       release,
	})

	hc := cfg.HTTPClient
	if hc == nil {
		// 直连传输绕开本机代理环境变量;Timeout 留 0,完全由各请求独立 context.WithTimeout 控制(避免 5s 截断 15s Metrics 查询)。
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		hc = &http.Client{Transport: tr}
	}

	t := &Tracker{
		enabled:     true,
		publicKey:   pub,
		secretKey:   sec,
		baseURL:     baseURL,
		release:     release,
		environment: env,
		handler:     cbh,
		flusher:     flusher,
		httpClient:  hc,
		queue:       make(chan asyncUpsertTask, defaultQueueSize),
	}
	t.wg.Add(1)
	go t.runWorker()
	return t
}

func warnLoopbackProxy(baseURL string) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return
	}
	host := strings.ToLower(u.Hostname())
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return
	}
	hasProxy := os.Getenv("HTTP_PROXY") != "" || os.Getenv("http_proxy") != "" || os.Getenv("ALL_PROXY") != "" || os.Getenv("all_proxy") != ""
	if !hasProxy {
		return
	}
	noProxy := strings.ToLower(os.Getenv("NO_PROXY") + "," + os.Getenv("no_proxy"))
	if !strings.Contains(noProxy, host) {
		slog.Warn("检测到代理环境变量但 NO_PROXY 未覆盖本机 Langfuse 地址,eino-ext 回调上报可能受代理影响", "host", host)
	}
}

func (t *Tracker) runWorker() {
	defer t.wg.Done()
	for task := range t.queue {
		if err := t.upsertTrace(context.Background(), task.body); err != nil {
			slog.Warn("langfuse 异步补写 trace 失败(已忽略)", "kind", task.kind, "trace_id", task.body.ID, "err", err)
		}
	}
}

func (t *Tracker) enqueueUpsert(kind string, body traceUpsertBody) {
	if !t.Enabled() || strings.TrimSpace(body.ID) == "" {
		return
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.closed {
		return
	}
	select {
	case t.queue <- asyncUpsertTask{body: body, kind: kind}:
	default:
		slog.Warn("langfuse 异步队列已满,丢弃本次标注(不阻塞业务)", "kind", kind, "trace_id", body.ID)
	}
}

// Enabled 返回观测是否启用。
func (t *Tracker) Enabled() bool {
	return t != nil && t.enabled
}

// Handler 返回挂载到 Eino 图的 Langfuse callbacks.Handler;未启用时返回 nil。
func (t *Tracker) Handler() callbacks.Handler {
	if !t.Enabled() {
		return nil
	}
	return t.handler
}

// Flush 刷出后台队列与 Eino Langfuse 回调中剩余事件(无超时版本,兼容 defer 调用)。
func (t *Tracker) Flush() {
	t.FlushContext(context.Background())
}

// FlushContext 在 ctx 截止前排空异步标注队列与 Eino Langfuse 回调(超时即返回,不卡死进程退出)。
func (t *Tracker) FlushContext(ctx context.Context) {
	if !t.Enabled() {
		return
	}
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		close(t.queue)
		t.mu.Unlock()
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t.wg.Wait()
		if t.flusher != nil {
			t.flusher()
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
		slog.Warn("Langfuse Flush 超时,跳过剩余未刷出事件", "err", ctx.Err())
	}
}

// StartTurnTrace 为一轮对话绑定固定 trace_id 与会话元数据,返回新的 ctx 与 traceID。
func (t *Tracker) StartTurnTrace(ctx context.Context, name string, convID int64, userID, input string) (context.Context, string) {
	if !t.Enabled() {
		return ctx, ""
	}
	traceID := NewTraceID()
	if strings.TrimSpace(name) == "" {
		name = "chat_turn"
	}
	opts := []einolangfuse.TraceOption{
		einolangfuse.WithID(traceID),
		einolangfuse.WithName(name),
		einolangfuse.WithEnvironment(t.environment),
		einolangfuse.WithRelease(t.release),
	}
	if convID > 0 {
		opts = append(opts, einolangfuse.WithSessionID(fmt.Sprintf("conv-%d", convID)))
	}
	if uid := strings.TrimSpace(userID); uid != "" {
		opts = append(opts, einolangfuse.WithUserID(uid))
	}
	if in := strings.TrimSpace(input); in != "" {
		opts = append(opts, einolangfuse.WithInput(in))
	}
	ctx = einolangfuse.SetTrace(ctx, opts...)
	ctx = WithTraceID(ctx, traceID)
	return ctx, traceID
}

// TagIntent 将意图识别结果异步补写进当前 trace 的 metadata 与 tags(["intent:<意图>"])。
// 旁路降级: 零阻塞主链路,失败只记 warn。
func (t *Tracker) TagIntent(ctx context.Context, intent string, confidence float64, route string) {
	if !t.Enabled() {
		return
	}
	traceID := TraceIDFromContext(ctx)
	intent = strings.TrimSpace(intent)
	if traceID == "" || intent == "" {
		return
	}
	meta := map[string]any{
		"intent":            intent,
		"intent_confidence": fmt.Sprintf("%.2f", confidence),
	}
	if r := strings.TrimSpace(route); r != "" {
		meta["route"] = r
	}
	t.enqueueUpsert("tag_intent", traceUpsertBody{
		ID:       traceID,
		Metadata: meta,
		Tags:     []string{intentTagPrefix + intent},
	})
}

// FinishTrace 在回合收尾时异步回写最终 output(并保留 intent 元数据与 tag)。
func (t *Tracker) FinishTrace(_ context.Context, traceID, intent string, confidence float64, route, output string) {
	if !t.Enabled() || strings.TrimSpace(traceID) == "" {
		return
	}
	body := traceUpsertBody{
		ID:     strings.TrimSpace(traceID),
		Output: output,
	}
	if intent = strings.TrimSpace(intent); intent != "" {
		meta := map[string]any{
			"intent":            intent,
			"intent_confidence": fmt.Sprintf("%.2f", confidence),
		}
		if r := strings.TrimSpace(route); r != "" {
			meta["route"] = r
		}
		body.Metadata = meta
		body.Tags = []string{intentTagPrefix + intent}
	}
	t.enqueueUpsert("finish_trace", body)
}

type traceUpsertBody struct {
	ID       string         `json:"id"`
	Metadata map[string]any `json:"metadata,omitempty"`
	Tags     []string       `json:"tags,omitempty"`
	Output   any            `json:"output,omitempty"`
}

func (t *Tracker) upsertTrace(ctx context.Context, body traceUpsertBody) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	payload := map[string]any{
		"batch": []map[string]any{
			{
				"id":        uuid.NewString(),
				"type":      "trace-create",
				"timestamp": now,
				"body":      body,
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultUpsertTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, t.baseURL+"/api/public/ingestion", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	t.setAuth(req)
	resp, err := t.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusMultiStatus {
		var parsed struct {
			Errors []any `json:"errors"`
		}
		if json.Unmarshal(respBytes, &parsed) == nil && len(parsed.Errors) > 0 {
			return fmt.Errorf("langfuse ingestion 207 partial errors: %s", truncateBytes(respBytes, 512))
		}
		return nil
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("langfuse ingestion status=%d body=%s", resp.StatusCode, truncateBytes(respBytes, 512))
}

func truncateBytes(b []byte, max int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

func (t *Tracker) setAuth(req *http.Request) {
	token := base64.StdEncoding.EncodeToString([]byte(t.publicKey + ":" + t.secretKey))
	req.Header.Set("Authorization", "Basic "+token)
}

// IntentCostRow 表示某一意图的 token 消耗汇总。
type IntentCostRow struct {
	Intent    string  `json:"intent"`
	Count     int     `json:"count"`
	Tokens    int64   `json:"tokens"`
	AvgTokens int64   `json:"avg_tokens"`
	Share     float64 `json:"share"`
}

// CostReportMeta 记录按意图统计报表的窗口元信息。
type CostReportMeta struct {
	Days        int    `json:"days"`
	Source      string `json:"source"`
	GeneratedAt string `json:"generated_at"`
	WindowFrom  string `json:"window_from"`
	WindowTo    string `json:"window_to"`
	Truncated   bool   `json:"truncated,omitempty"`
}

// CostReport 是 data/ch09/reports/cost_by_intent.json 的唯一权威结构。
type CostReport struct {
	Meta          CostReportMeta  `json:"meta"`
	Rows          []IntentCostRow `json:"rows"`
	TotalTokens   int64           `json:"total_tokens"`
	TotalRequests int             `json:"total_requests"`
}

// QueryCostByIntent 直查自部署 Langfuse v3 Metrics API(observations 视图按 tags+traceId 分组)聚合各意图 token 消耗。
func (t *Tracker) QueryCostByIntent(ctx context.Context, days int) (*CostReport, error) {
	if !t.Enabled() {
		return nil, errors.New("Langfuse 未配置(需要 LANGFUSE_PUBLIC_KEY / LANGFUSE_SECRET_KEY / LANGFUSE_BASE_URL)")
	}
	if days <= 0 {
		days = 7
	}
	now := time.Now().UTC()
	fromTS := now.Add(-time.Duration(days) * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	toTS := now.Format("2006-01-02T15:04:05Z")

	queryObj := map[string]any{
		"view":          "observations",
		"metrics":       []map[string]string{{"measure": "totalTokens", "aggregation": "sum"}},
		"dimensions":    []map[string]string{{"field": "tags"}, {"field": "traceId"}},
		"filters":       []any{},
		"fromTimestamp": fromTS,
		"toTimestamp":   toTS,
		"config":        map[string]any{"row_limit": defaultMetricsLimit},
	}
	queryJSON, err := json.Marshal(queryObj)
	if err != nil {
		return nil, err
	}
	endpoint := t.baseURL + "/api/public/metrics?query=" + url.QueryEscape(string(queryJSON))

	reqCtx, cancel := context.WithTimeout(ctx, defaultMetricsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	t.setAuth(req)

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 Langfuse Metrics API 失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("读取 Langfuse Metrics API 响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Langfuse Metrics API 返回 HTTP %d: %s", resp.StatusCode, truncateBytes(body, 512))
	}

	var parsed struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("解析 Langfuse Metrics API 响应失败: %w", err)
	}

	truncated := len(parsed.Data) >= defaultMetricsLimit
	if truncated {
		slog.Warn("Langfuse Metrics API 返回行数达到上限,统计可能被截断", "rows", len(parsed.Data), "row_limit", defaultMetricsLimit)
	}

	rows := AggregateIntentCost(parsed.Data)
	var totalTokens int64
	var totalRequests int
	for _, r := range rows {
		totalTokens += r.Tokens
		totalRequests += r.Count
	}
	denom := float64(totalTokens)
	if denom <= 0 {
		denom = 1
	}
	for i := range rows {
		if rows[i].Count > 0 {
			rows[i].AvgTokens = rows[i].Tokens / int64(rows[i].Count)
		}
		rows[i].Share = math.Round((float64(rows[i].Tokens)/denom)*10000) / 10000
	}

	return &CostReport{
		Meta: CostReportMeta{
			Days:        days,
			Source:      "Langfuse",
			GeneratedAt: time.Now().Format("2006-01-02 15:04"),
			WindowFrom:  fromTS,
			WindowTo:    toTS,
			Truncated:   truncated,
		},
		Rows:          rows,
		TotalTokens:   totalTokens,
		TotalRequests: totalRequests,
	}, nil
}

// AggregateIntentCost 将 Langfuse Metrics API 返回的 (tags, traceId, sum_totalTokens) 明细按 intent 聚合排序。
func AggregateIntentCost(data []map[string]any) []IntentCostRow {
	type bucket struct {
		tokens      int64
		traces      map[string]struct{}
		orphanCount int
	}
	acc := make(map[string]*bucket)
	for _, row := range data {
		intent := extractIntentTag(row["tags"])
		if intent == "" {
			continue
		}
		traceID := strings.TrimSpace(fmt.Sprint(row["traceId"]))
		tokens := parseTokenCount(row["sum_totalTokens"])
		if tokens == 0 {
			tokens = parseTokenCount(row["totalTokens_sum"])
		}
		b, ok := acc[intent]
		if !ok {
			b = &bucket{traces: make(map[string]struct{})}
			acc[intent] = b
		}
		b.tokens += tokens
		if traceID != "" && traceID != "<nil>" {
			b.traces[traceID] = struct{}{}
		} else {
			b.orphanCount++
		}
	}

	rows := make([]IntentCostRow, 0, len(acc))
	for intent, b := range acc {
		cnt := len(b.traces) + b.orphanCount
		rows = append(rows, IntentCostRow{
			Intent: intent,
			Count:  cnt,
			Tokens: b.tokens,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Tokens != rows[j].Tokens {
			return rows[i].Tokens > rows[j].Tokens
		}
		return rows[i].Intent < rows[j].Intent
	})
	return rows
}

func extractIntentTag(raw any) string {
	switch v := raw.(type) {
	case string:
		if strings.HasPrefix(v, intentTagPrefix) {
			return strings.TrimSpace(strings.TrimPrefix(v, intentTagPrefix))
		}
	case []any:
		for _, item := range v {
			s := strings.TrimSpace(fmt.Sprint(item))
			if strings.HasPrefix(s, intentTagPrefix) {
				return strings.TrimSpace(strings.TrimPrefix(s, intentTagPrefix))
			}
		}
	case []string:
		for _, s := range v {
			s = strings.TrimSpace(s)
			if strings.HasPrefix(s, intentTagPrefix) {
				return strings.TrimSpace(strings.TrimPrefix(s, intentTagPrefix))
			}
		}
	}
	return ""
}

func parseTokenCount(raw any) int64 {
	switch v := raw.(type) {
	case float64:
		return int64(math.Round(v))
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return int64(math.Round(f))
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return int64(math.Round(f))
		}
	}
	return 0
}

// FormatCostReport 生成终端可读的按意图 token 花销文本表。
func FormatCostReport(r *CostReport) string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "=== 按意图 token 花销(近 %d 天,数据源 %s) ===\n", r.Meta.Days, r.Meta.Source)
	fmt.Fprintf(&b, "%-10s %8s %12s %12s %7s\n", "意图", "请求数", "总tokens", "平均tokens", "占比")
	if len(r.Rows) == 0 {
		b.WriteString("(窗口内没有带 intent tag 的 trace——先发几轮对话再来)\n")
		return b.String()
	}
	for i, row := range r.Rows {
		mark := ""
		if i == 0 {
			mark = "  <- 最烧钱"
		}
		fmt.Fprintf(&b, "%-10s %8d %12d %12d %6.1f%%%s\n",
			row.Intent, row.Count, row.Tokens, row.AvgTokens, row.Share*100, mark)
	}
	fmt.Fprintf(&b, "合计: 请求 %d 次, 总 tokens %d\n", r.TotalRequests, r.TotalTokens)
	if r.Meta.Truncated {
		b.WriteString("注意: Langfuse Metrics 明细达到行上限,建议缩小统计天数窗口。\n")
	}
	return b.String()
}
