package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	omcp "github.com/cloudwego/eino-ext/components/tool/mcp/officialmcp"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const (
	defaultAuditSummaryRunes = 500
	auditWriteTimeout        = 3 * time.Second
)

// ErrTransient 标记暂时性故障(如网络抖动),仅用于只读工具触发自动重试。
var ErrTransient = errors.New("transient tool error")

// AuditWriter 抽象审计落库依赖(store.Repo 直接实现),便于单测注入故障验证旁路容错。
type AuditWriter interface {
	InsertToolAudit(ctx context.Context, in store.ToolAuditInput) (*store.ToolAuditLog, error)
}

// EngineConfig 是统一执行引擎的运行时参数。
type EngineConfig struct {
	DefaultTimeout time.Duration // 内置工具默认超时(<=0 取 5s)
	MCPTimeout     time.Duration // MCP 工具默认超时(<=0 取 10s)
	MaxRetries     int           // 只读工具暂时性故障最大重试次数(<0 取 0)
	RetryBaseDelay time.Duration // 重试基础退避(<=0 取 200ms)
	MaxParallel    int           // 单轮并发上限(<=0 取 3)
	MaxCalls       int           // 单轮最大工具调用数(<=0 取 6)
	Audit          AuditWriter   // 可选:审计落库实现;为空时只写 tool_run 日志
}

// ExecOptions 是单次工具调用的可信上下文与确认令牌。
type ExecOptions struct {
	ConversationID int64
	UserID         string
	Confirmed      bool   // 写操作确认令牌:只能由 agent_tools 在 interrupt 确认后置 true,模型无法伪造
	DenyNote       string // 权限拒绝时给模型的定制说明(如用户在预览卡片点了取消)
}

// ToolRun 是统一执行引擎的返回结果(never-raises 契约:永不抛异常中断对话)。
type ToolRun struct {
	ToolCallID string
	Name       string
	OK         bool
	Output     string // 成功为格式化后的 JSON/文本;失败/拦截为回灌给模型的说明
	Status     string // 成功 / 失败 / 超时 / 校验拦下 / 权限拒绝
	Source     string // builtin / mcp / unknown
	MCPServer  string
	RetryCount int
	Duration   time.Duration
	Message    *schema.Message
	Skipped    string
}

// Engine 是 ch08 统一工具执行引擎:所有内置与 MCP 工具调用的唯一通道。
// 六步管道: 查工具 → JSON Schema 校验 → 权限门 → 执行(校验后注入/超时/重试) → 三类分诊 → 格式化 + 旁路审计。
type Engine struct {
	cfg EngineConfig
}

func NewEngine(cfg EngineConfig) *Engine {
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = 5 * time.Second
	}
	if cfg.MCPTimeout <= 0 {
		cfg.MCPTimeout = 10 * time.Second
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.RetryBaseDelay <= 0 {
		cfg.RetryBaseDelay = 200 * time.Millisecond
	}
	if cfg.MaxParallel <= 0 {
		cfg.MaxParallel = 3
	}
	if cfg.MaxCalls <= 0 {
		cfg.MaxCalls = 6
	}
	return &Engine{cfg: cfg}
}

// ExecuteBatch 按原顺序并发执行一批工具调用(受 MaxParallel 与 MaxCalls 约束)。
func (e *Engine) ExecuteBatch(ctx context.Context, calls []schema.ToolCall, specs map[string]*ToolSpec, opts ExecOptions) []ToolRun {
	runs := make([]ToolRun, len(calls))
	sem := make(chan struct{}, e.cfg.MaxParallel)
	var wg sync.WaitGroup
	for i, call := range calls {
		if i >= e.cfg.MaxCalls {
			msg := fmt.Sprintf("已跳过: 超过单轮工具数上限 %d", e.cfg.MaxCalls)
			name := strings.TrimSpace(call.Function.Name)
			if name == "" {
				name = "unknown"
			}
			runs[i] = ToolRun{
				ToolCallID: call.ID,
				Name:       name,
				OK:         false,
				Output:     msg,
				Status:     store.ToolAuditStatusFailed,
				Skipped:    msg,
				Message:    schema.ToolMessage(msg, call.ID, schema.WithToolName(name)),
			}
			e.audit(ctx, opts.ConversationID, call.ID, name, specs[name], call.Function.Arguments, "", store.ToolAuditStatusFailed, msg, 0, 0)
			continue
		}
		wg.Add(1)
		go func(idx int, tc schema.ToolCall) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			runs[idx] = e.ExecuteOne(ctx, tc, specs, opts)
		}(i, call)
	}
	wg.Wait()
	return runs
}

// ExecuteOne 执行单个工具调用,严格遵守 never-raises 契约,并向 Eino 回调系统上报独立工具 span。
func (e *Engine) ExecuteOne(ctx context.Context, call schema.ToolCall, specs map[string]*ToolSpec, opts ExecOptions) (run ToolRun) {
	started := time.Now()
	name := strings.TrimSpace(call.Function.Name)
	tcID := strings.TrimSpace(call.ID)
	rawArgs := call.Function.Arguments

	spanName := "tool:" + name
	if sp := specs[name]; sp != nil && sp.Source == store.ToolSourceMCP && sp.MCPServer != "" {
		spanName = "tool:" + sp.MCPServer + "/" + name
	}
	cbCtx := callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
		Name:      spanName,
		Type:      "ToolEngine",
		Component: components.ComponentOfTool,
	})
	cbCtx = callbacks.OnStart(cbCtx, map[string]any{
		"tool_call_id": tcID,
		"tool_name":    name,
		"arguments":    rawArgs,
	})
	defer func() {
		callbacks.OnEnd(cbCtx, map[string]any{
			"status":      run.Status,
			"ok":          run.OK,
			"source":      run.Source,
			"mcp_server":  run.MCPServer,
			"retry_count": run.RetryCount,
			"output":      run.Output,
		})
	}()
	ctx = cbCtx

	makeRun := func(ok bool, content, status string, spec *ToolSpec, retries int) ToolRun {
		dur := time.Since(started)
		src, srv := "unknown", ""
		if spec != nil {
			src, srv = spec.Source, spec.MCPServer
		}
		msgName := name
		if msgName == "" {
			msgName = "unknown"
		}
		return ToolRun{
			ToolCallID: tcID,
			Name:       msgName,
			OK:         ok,
			Output:     content,
			Status:     status,
			Source:     src,
			MCPServer:  srv,
			RetryCount: retries,
			Duration:   dur,
			Message:    schema.ToolMessage(content, tcID, schema.WithToolName(msgName)),
		}
	}

	// ① 查工具
	spec := specs[name]
	if spec == nil {
		errMsg := fmt.Sprintf("未知工具 %s", name)
		run := makeRun(false, "工具执行失败: "+errMsg, store.ToolAuditStatusFailed, nil, 0)
		e.audit(ctx, opts.ConversationID, tcID, name, nil, rawArgs, "", store.ToolAuditStatusFailed, errMsg, 0, run.Duration)
		return run
	}

	// ② JSON Schema 参数校验(在权限门和注入之前执行;畸形外部 schema 兜底按失败回灌)
	valErr, schemaErr := ValidateArgs(spec.Schema, rawArgs)
	if schemaErr != nil {
		slog.Warn("工具参数校验器异常(多为外部 Server 畸形 schema)", "tool", name, "err", schemaErr)
		content := "工具暂时不可用: 参数定义异常,请如实告知用户,不要编造结果。"
		run := makeRun(false, content, store.ToolAuditStatusFailed, spec, 0)
		e.audit(ctx, opts.ConversationID, tcID, name, spec, rawArgs, "", store.ToolAuditStatusFailed, schemaErr.Error(), 0, run.Duration)
		return run
	}
	if valErr != "" {
		content := fmt.Sprintf("参数校验未通过: %s。请修正参数重新调用;缺少的信息请先向用户追问,不要编造。", valErr)
		run := makeRun(false, content, store.ToolAuditStatusValidationError, spec, 0)
		e.audit(ctx, opts.ConversationID, tcID, name, spec, rawArgs, "", store.ToolAuditStatusValidationError, valErr, 0, run.Duration)
		return run
	}

	// ③ 权限门:写操作必须持代码级 Confirmed=true 令牌,模型绕不过
	if spec.Permission == PermissionWrite && !opts.Confirmed {
		note := strings.TrimSpace(opts.DenyNote)
		if note == "" {
			note = "该写操作需要用户确认,未确认前拒绝执行。请勿再次发起,除非用户明确要求。"
		}
		content := fmt.Sprintf("%s 未执行: %s", name, note)
		run := makeRun(false, content, store.ToolAuditStatusPermissionDeny, spec, 0)
		e.audit(ctx, opts.ConversationID, tcID, name, spec, rawArgs, "", store.ToolAuditStatusPermissionDeny, note, 0, run.Duration)
		return run
	}

	// ④ 执行:校验之后从可信通道注入身份 + 超时 + 仅限读操作的暂时性故障重试
	execCtx := ctx
	if spec.InjectConversation && opts.ConversationID > 0 {
		execCtx = WithConversationID(execCtx, opts.ConversationID)
	}
	if spec.InjectUserID && strings.TrimSpace(opts.UserID) != "" {
		execCtx = WithUserID(execCtx, opts.UserID)
	}

	retries := e.retriesFor(spec)
	timeout := e.timeoutFor(spec)
	cleanArgs := strings.TrimSpace(rawArgs)
	if cleanArgs == "" {
		cleanArgs = "{}"
	}

	attempt := 0
	for {
		if ctx.Err() != nil {
			run := makeRun(false, "工具调用已取消", store.ToolAuditStatusFailed, spec, attempt)
			e.audit(ctx, opts.ConversationID, tcID, name, spec, cleanArgs, "", store.ToolAuditStatusFailed, ctx.Err().Error(), attempt, run.Duration)
			return run
		}

		runCtx, cancel := context.WithTimeout(execCtx, timeout)
		rawOut, err := safeInvokeTool(runCtx, spec.Tool, cleanArgs)
		timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()

		if err == nil {
			formatted := FormatToolOutput(spec, rawOut)
			run := makeRun(true, formatted, store.ToolAuditStatusSuccess, spec, attempt)
			e.audit(ctx, opts.ConversationID, tcID, name, spec, cleanArgs, summarizeAuditResult(formatted), store.ToolAuditStatusSuccess, "", attempt, run.Duration)
			return run
		}

		// 若父 ctx 已取消,不再重试。
		if ctx.Err() != nil {
			run := makeRun(false, "工具调用已取消", store.ToolAuditStatusFailed, spec, attempt)
			e.audit(ctx, opts.ConversationID, tcID, name, spec, cleanArgs, "", store.ToolAuditStatusFailed, ctx.Err().Error(), attempt, run.Duration)
			return run
		}

		isTimeout := timedOut || isTimeoutError(err)
		if (isTimeout || IsTransientError(err)) && attempt < retries {
			attempt++
			slog.Warn("工具暂时性故障,准备重试", "tool", name, "attempt", attempt, "max_retries", retries, "err", err)
			backoff := e.cfg.RetryBaseDelay * time.Duration(attempt)
			select {
			case <-time.After(backoff):
				continue
			case <-ctx.Done():
				run := makeRun(false, "工具调用已取消", store.ToolAuditStatusFailed, spec, attempt)
				e.audit(ctx, opts.ConversationID, tcID, name, spec, cleanArgs, "", store.ToolAuditStatusFailed, ctx.Err().Error(), attempt, run.Duration)
				return run
			}
		}

		// ⑤ 错误分诊:超时 vs 真故障(查询落空由工具正常返回语义表达,不进此路)
		if isTimeout {
			content := "工具暂时不可用: 执行超时,请稍后再试或如实告知用户,不要编造结果。"
			run := makeRun(false, content, store.ToolAuditStatusTimeout, spec, attempt)
			e.audit(ctx, opts.ConversationID, tcID, name, spec, cleanArgs, "", store.ToolAuditStatusTimeout, fmt.Sprintf("执行超时(>%s): %v", timeout, err), attempt, run.Duration)
			return run
		}

		slog.Warn("工具执行失败", "tool", name, "source", spec.Source, "server", spec.MCPServer, "retry", attempt, "err", err)
		content := fmt.Sprintf("工具暂时不可用: %v。请如实告知用户,不要编造结果。", err)
		run := makeRun(false, content, store.ToolAuditStatusFailed, spec, attempt)
		e.audit(ctx, opts.ConversationID, tcID, name, spec, cleanArgs, "", store.ToolAuditStatusFailed, err.Error(), attempt, run.Duration)
		return run
	}
}

func (e *Engine) retriesFor(spec *ToolSpec) int {
	if spec == nil || spec.Permission == PermissionWrite {
		// 写操作恒不自动重试:超时未必没执行,重复建单比失败更糟。
		return 0
	}
	if spec.MaxRetries != nil {
		if *spec.MaxRetries < 0 {
			return 0
		}
		return *spec.MaxRetries
	}
	return e.cfg.MaxRetries
}

func (e *Engine) timeoutFor(spec *ToolSpec) time.Duration {
	if spec != nil && spec.Timeout > 0 {
		return spec.Timeout
	}
	if spec != nil && spec.Source == SourceMCP {
		return e.cfg.MCPTimeout
	}
	return e.cfg.DefaultTimeout
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// IsTransientError 判定故障是否属于值得重试的暂时性网络/连接/超时问题。
// 业务错误或 MCP 服务端工具异常(ErrorKindServerToolError)一律返回 false,不重试。
func IsTransientError(err error) bool {
	if err == nil {
		return false
	}
	if omcp.IsErrorKind(err, omcp.ErrorKindServerToolError) {
		return false
	}
	if errors.Is(err, ErrTransient) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if omcp.IsConnectionError(err) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// FormatToolOutput 统一结果格式化:
//  1. 剥离 officialmcp 包装的 {"content":[{"type":"text","text":"..."}]} 内容块;
//  2. 若文本为 JSON 对象且挂有 FormatResult 钩子,执行字段裁剪与枚举翻译(钩子 panic 降级透传);
//  3. 序列化 JSON 时关闭 HTML 转义,保证中文不被转成 \uXXXX。
func FormatToolOutput(spec *ToolSpec, raw string) string {
	text := unwrapMCPContentBlocks(raw)
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return text
	}

	// 使用 dec.UseNumber() 精确保留 64 位整数(如 Milvus Citation.ID),避免 float64 科学计数法破坏反序列化。
	var parsed any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		// 纯文本结果原样回灌
		return text
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return text
	}

	if spec != nil && spec.FormatResult != nil {
		if obj, ok := parsed.(map[string]any); ok {
			if formatted, ferr := safeFormat(spec.FormatResult, obj); ferr == nil && formatted != nil {
				parsed = formatted
			} else if ferr != nil {
				slog.Warn("结果格式化钩子异常,降级透传原始结果", "tool", spec.Name, "err", ferr)
			}
		}
	}

	encoded, err := marshalUnescapedJSON(parsed)
	if err != nil {
		return text
	}
	return encoded
}

// unwrapMCPContentBlocks 解开 officialmcp 序列化的 MCP CallToolResult:
// {"content":[{"type":"text","text":"..."}]} 或内容块数组 [{"type":"text","text":"..."}]。
func unwrapMCPContentBlocks(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw
	}
	type contentBlock struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if strings.HasPrefix(trimmed, "{") {
		var envelope struct {
			Content []contentBlock `json:"content"`
		}
		if err := json.Unmarshal([]byte(trimmed), &envelope); err == nil && len(envelope.Content) > 0 {
			var texts []string
			for _, b := range envelope.Content {
				if b.Type == "text" && b.Text != "" {
					texts = append(texts, b.Text)
				}
			}
			if len(texts) > 0 {
				return strings.Join(texts, "\n")
			}
		}
	} else if strings.HasPrefix(trimmed, "[") {
		var blocks []contentBlock
		if err := json.Unmarshal([]byte(trimmed), &blocks); err == nil && len(blocks) > 0 {
			var texts []string
			for _, b := range blocks {
				if b.Type == "text" && b.Text != "" {
					texts = append(texts, b.Text)
				}
			}
			if len(texts) > 0 {
				return strings.Join(texts, "\n")
			}
		}
	}
	return raw
}

func safeInvokeTool(ctx context.Context, tl tool.InvokableTool, args string) (out string, err error) {
	if tl == nil {
		return "", errors.New("工具实现为空")
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return tl.InvokableRun(ctx, args)
}

func safeFormat(fn FormatFunc, in map[string]any) (out map[string]any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return fn(in), nil
}

func summarizeAuditResult(content string) string {
	if utf8.RuneCountInString(content) <= defaultAuditSummaryRunes {
		return content
	}
	rs := []rune(content)
	return string(rs[:defaultAuditSummaryRunes]) + "…(截断)"
}

func (e *Engine) audit(
	ctx context.Context,
	convID int64,
	toolCallID, name string,
	spec *ToolSpec,
	rawArgs, resultSummary, status, errMsg string,
	retryCount int,
	dur time.Duration,
) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("审计写入发生 panic(已隔离,不影响工具执行)", "tool", name, "panic", r)
		}
	}()
	source := "unknown"
	server := "-"
	storeSource := store.ToolSourceBuiltin
	storeServer := ""
	if spec != nil {
		source = spec.Source
		storeSource = spec.Source
		if spec.MCPServer != "" {
			server = spec.MCPServer
			storeServer = spec.MCPServer
		}
	}
	durMs := int(dur.Milliseconds())
	if errMsg != "" {
		slog.Info("tool_run",
			"conv", convID,
			"tool", name,
			"source", source,
			"server", server,
			"status", status,
			"retry", retryCount,
			"duration_ms", durMs,
			"err", truncateLogErr(errMsg, 100),
		)
	} else {
		slog.Info("tool_run",
			"conv", convID,
			"tool", name,
			"source", source,
			"server", server,
			"status", status,
			"retry", retryCount,
			"duration_ms", durMs,
		)
	}

	if e.cfg.Audit == nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWriteTimeout)
	defer cancel()
	if _, err := e.cfg.Audit.InsertToolAudit(writeCtx, store.ToolAuditInput{
		ConversationID: convID,
		ToolCallID:     toolCallID,
		ToolName:       name,
		ToolSource:     storeSource,
		MCPServer:      storeServer,
		Arguments:      rawArgs,
		ResultSummary:  resultSummary,
		Status:         status,
		ErrorMessage:   errMsg,
		RetryCount:     retryCount,
		DurationMs:     durMs,
	}); err != nil {
		// 审计是旁路:写审计失败绝不反过来拦截工具执行。
		slog.Warn("审计写入失败(不影响工具执行)", "tool", name, "status", status, "err", err)
	}
}

func truncateLogErr(s string, max int) string {
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	return string(rs[:max]) + "…"
}
