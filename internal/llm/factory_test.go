package llm

import (
	"context"
	"testing"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/yinxiangpingfan/eihelp/internal/config"
)

func testConfig() *config.Config {
	return &config.Config{
		BaseURL:            "https://api.deepseek.com/v1",
		APIKey:             "sk-test",
		Model:              "deepseek-chat",
		ExtraFields:        map[string]any{},
		Timeout:            120 * time.Second,
		ChatTemperature:    0.7,
		ExtractTemperature: 0.1,
		MaxTokens:          1024,
	}
}

func TestChatConfig_MapsEverythingAndLeavesResponseFormatAlone(t *testing.T) {
	cfg := testConfig()
	got := chatConfig(cfg)
	if got.APIKey != "sk-test" || got.BaseURL != "https://api.deepseek.com/v1" || got.Model != "deepseek-chat" {
		t.Errorf("connection fields wrong: %+v", got)
	}
	if got.Timeout != 120*time.Second {
		t.Errorf("timeout = %v", got.Timeout)
	}
	if got.MaxTokens == nil || *got.MaxTokens != 1024 {
		t.Errorf("MaxTokens = %v, want 1024 (DeepSeek 只认 max_tokens)", got.MaxTokens)
	}
	if got.MaxCompletionTokens != nil {
		t.Errorf("MaxCompletionTokens should stay unset: DeepSeek 不认 max_completion_tokens")
	}
	if got.Temperature == nil || *got.Temperature != 0.7 {
		t.Errorf("Temperature = %v, want 0.7", got.Temperature)
	}
	if got.ResponseFormat != nil {
		t.Errorf("chat model must not force a response format, got %+v", got.ResponseFormat)
	}
	if got.ExtraFields != nil {
		t.Errorf("no extra fields configured, should pass nil, got %+v", got.ExtraFields)
	}
}

func TestExtractConfig_ForcesJSONObjectAndLowTemperature(t *testing.T) {
	got := extractConfig(testConfig())
	if got.ResponseFormat == nil || got.ResponseFormat.Type != openai.ChatCompletionResponseFormatTypeJSONObject {
		t.Errorf("extract model must use response_format=json_object, got %+v", got.ResponseFormat)
	}
	if got.Temperature == nil || *got.Temperature != 0.1 {
		t.Errorf("Temperature = %v, want 0.1", got.Temperature)
	}
	if got.APIKey != "sk-test" || got.Model != "deepseek-chat" {
		t.Errorf("connection fields wrong: %+v", got)
	}
}

func TestConfigs_PassExtraFieldsThrough(t *testing.T) {
	cfg := testConfig()
	cfg.ExtraFields = map[string]any{"thinking": map[string]any{"type": "disabled"}}
	for name, got := range map[string]*openai.ChatModelConfig{"chat": chatConfig(cfg), "extract": extractConfig(cfg)} {
		if got.ExtraFields["thinking"] == nil {
			t.Errorf("%s: ExtraFields not passed through: %+v", name, got.ExtraFields)
		}
	}
}

func TestFactory_BuildsWithoutNetwork(t *testing.T) {
	f := NewFactory(testConfig())
	ctx := context.Background()
	chat, err := f.Chat(ctx)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	extract, err := f.Extract(ctx)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if chat == nil || extract == nil || chat == extract {
		t.Fatalf("want two distinct model instances, got %v %v", chat, extract)
	}
}
