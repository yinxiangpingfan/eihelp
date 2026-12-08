package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/cloudwego/eino/schema"
)

// Result 是一次工具调用的完整结果:成功时 Output 是工具返回的 JSON 文本,
// 失败时 Err 是回灌给模型的错误说明(模型据此说"暂时查不到"),两者都会落库。
type Result struct {
	ToolCallID string
	Name       string
	OK         bool
	Output     string
	Err        string
	Elapsed    time.Duration
	Attempts   int
	Skipped    string // 非空表示这次调用被跳过(如超过单轮上限)
}

// Executor 负责执行一轮里的 tool_calls:参数校验、超时、按策略重试、并行、单轮上限。
type Executor struct {
	reg         *Registry
	timeout     time.Duration
	maxParallel int
	maxCalls    int
}

func NewExecutor(reg *Registry, timeout time.Duration, maxParallel, maxCalls int) *Executor {
	if maxParallel < 1 {
		maxParallel = 1
	}
	if maxCalls < 1 {
		maxCalls = 1
	}
	return &Executor{reg: reg, timeout: timeout, maxParallel: maxParallel, maxCalls: maxCalls}
}

// Run 按调用顺序返回每个 tool_call 的结果;超出 maxCalls 的调用标记 Skipped,不执行。
// 整体 ctx 取消时立刻返回已得结果,未完成的标记为取消。
func (e *Executor) Run(ctx context.Context, calls []schema.ToolCall) []Result {
	results := make([]Result, len(calls))
	sem := make(chan struct{}, e.maxParallel)
	var wg sync.WaitGroup
	for i, call := range calls {
		if i >= e.maxCalls {
			results[i] = Result{ToolCallID: call.ID, Name: call.Function.Name, Skipped: fmt.Sprintf("超过单轮工具数上限 %d", e.maxCalls)}
			continue
		}
		wg.Add(1)
		go func(i int, call schema.ToolCall) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = e.runOne(ctx, call)
		}(i, call)
	}
	wg.Wait()
	return results
}

func (e *Executor) runOne(ctx context.Context, call schema.ToolCall) Result {
	res := Result{ToolCallID: call.ID, Name: call.Function.Name}
	start := time.Now()
	defer func() { res.Elapsed = time.Since(start) }()

	t, policy, ok := e.reg.Get(call.Function.Name)
	if !ok {
		res.Err = fmt.Sprintf("未知工具 %q", call.Function.Name)
		return res
	}
	if !json.Valid([]byte(call.Function.Arguments)) {
		res.Err = "参数不是合法 JSON"
		res.Attempts = 1
		return res
	}

	timeout := e.timeout
	if policy.Timeout > 0 {
		timeout = policy.Timeout
	}
	for attempt := 0; ; attempt++ {
		res.Attempts = attempt + 1
		if ctx.Err() != nil {
			res.Err = "调用已取消"
			return res
		}
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		out, err := t.InvokableRun(runCtx, call.Function.Arguments)
		cancel()
		if err == nil {
			res.OK, res.Output = true, out
			return res
		}
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("执行超时(>%s): %w", timeout, context.DeadlineExceeded)
		}
		if ctx.Err() != nil {
			res.Err = "调用已取消"
			return res
		}
		slog.Warn("工具执行失败", "tool", call.Function.Name, "attempt", res.Attempts, "err", err)
		if attempt >= policy.Retry {
			res.Err = fmt.Sprintf("工具 %s 执行失败:%v", call.Function.Name, err)
			return res
		}
	}
}
