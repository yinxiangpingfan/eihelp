// Package fakemodel 提供可脚本化的假 ChatModel:单测用它代替真上游,不花钱、不触网。
// ch02 起支持 WithTools:返回一个"绑定了工具"的包装,并记录每次调用是否带工具、带了哪些。
package fakemodel

import (
	"context"
	"errors"
	"sync"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// Chunk 是流式脚本里的一块:正文 / 思考 / usage / 工具调用分片 / 让流出错的 Err。
// ToolCalls 里的分片按 eino 的流式约定:同一次调用用相同的 Index,ID 与 Function.Name 在首个分片给,
// Function.Arguments 分片拼接,由 schema.ConcatMessages 合并。
// WaitForCancel 置位时,这一块会阻塞到调用方的 ctx 被取消,然后以 ctx.Err() 终止流。
type Chunk struct {
	Content       string
	Reasoning     string
	FinishReason  string
	Usage         *schema.TokenUsage
	Err           error
	WaitForCancel bool
	ToolCalls     []schema.ToolCall
}

// CallInfo 记录一次模型调用:输入消息,以及这次调用是否绑定了工具、绑了哪些。
type CallInfo struct {
	BoundTools []string
	Input      []*schema.Message
}

type Model struct {
	mu        sync.Mutex
	scripts   [][]Chunk        // 每次 Stream 消费一个脚本
	generates []generateScript // 每次 Generate 消费一条
	calls     []CallInfo
}

type generateScript struct {
	content string
	err     error
}

func New() *Model { return &Model{} }

func (m *Model) AddStreamScript(chunks ...Chunk) *Model {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scripts = append(m.scripts, chunks)
	return m
}

func (m *Model) AddGenerateContent(content string) *Model {
	return m.AddGenerate(generateScript{content: content})
}

func (m *Model) AddGenerateError(err error) *Model {
	return m.AddGenerate(generateScript{err: err})
}

func (m *Model) AddGenerate(gs generateScript) *Model {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.generates = append(m.generates, gs)
	return m
}

// Calls 返回每次调用的记录(含是否绑定工具),按调用顺序。
func (m *Model) Calls() []CallInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CallInfo, len(m.calls))
	copy(out, m.calls)
	return out
}

// Inputs 返回每次调用收到的消息副本(ch01 用法)。
func (m *Model) Inputs() [][]*schema.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]*schema.Message, len(m.calls))
	for i, c := range m.calls {
		out[i] = c.Input
	}
	return out
}

// WithTools 返回绑定工具的包装;名字记进后续调用的 CallInfo,脚本与底层模型共用。
func (m *Model) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	return &bound{m: m, names: names}, nil
}

type bound struct {
	m     *Model
	names []string
}

func (b *bound) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return b.m.stream(ctx, input, b.names, opts...)
}

func (b *bound) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return b.m.generate(ctx, input, b.names, opts...)
}

func (b *bound) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return b.m.WithTools(tools)
}

func (m *Model) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return m.stream(ctx, input, nil, opts...)
}

func (m *Model) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return m.generate(ctx, input, nil, opts...)
}

// Stream 按脚本产出一块块消息,形状模仿 eino-ext openai 的流:usage 单独一块、Err 终止流。
func (m *Model) stream(ctx context.Context, input []*schema.Message, bound []string, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.mu.Lock()
	m.calls = append(m.calls, CallInfo{BoundTools: bound, Input: input})
	if len(m.scripts) == 0 {
		m.mu.Unlock()
		return nil, errors.New("fakemodel: 没有 Stream 脚本了")
	}
	script := m.scripts[0]
	m.scripts = m.scripts[1:]
	m.mu.Unlock()

	sr, sw := schema.Pipe[*schema.Message](len(script) + 1)
	go func() {
		defer sw.Close()
		for _, ch := range script {
			if ch.WaitForCancel {
				<-ctx.Done()
				sw.Send(nil, ctx.Err())
				return
			}
			if ch.Err != nil {
				sw.Send(nil, ch.Err)
				return
			}
			msg := &schema.Message{
				Role:             schema.Assistant,
				Content:          ch.Content,
				ReasoningContent: ch.Reasoning,
				ToolCalls:        ch.ToolCalls,
				ResponseMeta: &schema.ResponseMeta{
					FinishReason: ch.FinishReason,
					Usage:        ch.Usage,
				},
			}
			if sw.Send(msg, nil) {
				return
			}
		}
	}()
	return sr, nil
}

// Generate 按脚本返回一条完整消息。
func (m *Model) generate(ctx context.Context, input []*schema.Message, bound []string, _ ...model.Option) (*schema.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, CallInfo{BoundTools: bound, Input: input})
	if len(m.generates) == 0 {
		return nil, errors.New("fakemodel: 没有 Generate 脚本了")
	}
	gs := m.generates[0]
	m.generates = m.generates[1:]
	if gs.err != nil {
		return nil, gs.err
	}
	return &schema.Message{Role: schema.Assistant, Content: gs.content}, nil
}
