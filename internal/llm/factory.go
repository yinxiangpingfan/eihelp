// Package llm 用 eino-ext 的 OpenAI 协议实现构建 ChatModel:一套代码,靠 BaseURL 指向任意兼容上游
// (GPT / Claude / DeepSeek / Ollama),换上游只改 .env。
//
// 两份配置:对话模型不带 response_format;提取模型强制 response_format=json_object——
// DeepSeek 的 Chat Completions 只认 json_object,json_schema 会 400,所以不提供 json_schema 开关。
package llm

import (
	"context"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/yinxiangpingfan/eihelp/internal/config"
)

// Factory 从配置构建模型实例。它无状态,并发安全。
type Factory struct {
	cfg *config.Config
}

func NewFactory(cfg *config.Config) *Factory {
	return &Factory{cfg: cfg}
}

// Chat 构建对话用的模型。
func (f *Factory) Chat(ctx context.Context) (model.BaseChatModel, error) {
	return openai.NewChatModel(ctx, chatConfig(f.cfg))
}

// Extract 构建结构化提取用的模型(json_object 模式)。
func (f *Factory) Extract(ctx context.Context) (model.BaseChatModel, error) {
	return openai.NewChatModel(ctx, extractConfig(f.cfg))
}

func chatConfig(cfg *config.Config) *openai.ChatModelConfig {
	c := baseConfig(cfg)
	c.Temperature = ptr(cfg.ChatTemperature)
	return c
}

func extractConfig(cfg *config.Config) *openai.ChatModelConfig {
	c := baseConfig(cfg)
	c.Temperature = ptr(cfg.ExtractTemperature)
	c.ResponseFormat = &openai.ChatCompletionResponseFormat{
		Type: openai.ChatCompletionResponseFormatTypeJSONObject,
	}
	return c
}

func baseConfig(cfg *config.Config) *openai.ChatModelConfig {
	c := &openai.ChatModelConfig{
		APIKey:    cfg.APIKey,
		BaseURL:   cfg.BaseURL,
		Model:     cfg.Model,
		Timeout:   cfg.Timeout,
		MaxTokens: ptr(cfg.MaxTokens), // 用 MaxTokens 而不是 MaxCompletionTokens:DeepSeek 只认 max_tokens
	}
	if len(cfg.ExtraFields) > 0 {
		c.ExtraFields = cfg.ExtraFields
	}
	return c
}

func ptr[T any](v T) *T { return &v }
