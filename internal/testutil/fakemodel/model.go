// Package fakemodel 提供可脚本化的假 ChatModel:单测用它代替真上游,不花钱、不触网。
package fakemodel

import (
	"context"
	"errors"
	"sync"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// Chunk 是流式脚本里的一块:正文 / 思考 / usage / 让流出错的 Err。
// WaitForCancel 置位时,这一块会阻塞到调用方的 ctx 被取消,然后以 ctx.Err() 终止流——
// 用来确定性地模拟"客户端中途断开"。
type Chunk struct {
	Content       string
	Reasoning     string
	FinishReason  string
	Usage         *schema.TokenUsage
	Err           error
	WaitForCancel bool
}

type Model struct {
	mu        sync.Mutex
	scripts   [][]Chunk           // 每次 Stream 消费一个脚本
	generates []generateScript    // 每次 Generate 消费一条
	inputs    [][]*schema.Message // 每次调用收到的消息(含 system)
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

// Inputs 返回每次调用收到的消息副本。
func (m *Model) Inputs() [][]*schema.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]*schema.Message, len(m.inputs))
	copy(out, m.inputs)
	return out
}

func (m *Model) Calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.inputs)
}

// Stream 按脚本产出一块块消息,形状模仿 eino-ext openai 的流:usage 单独一块、Err 终止流。
func (m *Model) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.mu.Lock()
	m.inputs = append(m.inputs, input)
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
func (m *Model) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inputs = append(m.inputs, input)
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
