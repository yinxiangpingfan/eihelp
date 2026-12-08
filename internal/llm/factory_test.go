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

func TestJudgeConfig_ForcesZeroTemperatureAndJSONObject(t *testing.T) {
	got := judgeConfig(testConfig())
	if got.ResponseFormat == nil || got.ResponseFormat.Type != openai.ChatCompletionResponseFormatTypeJSONObject {
		t.Errorf("judge model must use response_format=json_object, got %+v", got.ResponseFormat)
	}
	if got.Temperature == nil || *got.Temperature != 0 {
		t.Errorf("judge Temperature = %v, want 0", got.Temperature)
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
	judge, err := f.Judge(ctx)
	if err != nil {
		t.Fatalf("Judge: %v", err)
	}
	if chat == nil || extract == nil || judge == nil || chat == extract || extract == judge {
		t.Fatalf("want three distinct model instances, got %v %v %v", chat, extract, judge)
	}
	intent, err := f.Intent(ctx)
	if err != nil || intent == nil {
		t.Fatalf("Intent: %v", err)
	}
	rewrite, err := f.Rewrite(ctx)
	if err != nil || rewrite == nil {
		t.Fatalf("Rewrite: %v", err)
	}
	summary, err := f.Summary(ctx)
	if err != nil || summary == nil {
		t.Fatalf("Summary: %v", err)
	}
}

func TestIntentAndRewriteConfig(t *testing.T) {
	cfg := testConfig()
	if got := intentConfig(cfg); got.Model != "deepseek-chat" || got.ResponseFormat == nil || got.ResponseFormat.Type != openai.ChatCompletionResponseFormatTypeJSONObject {
		t.Fatalf("intentConfig fallback mismatch: %+v", got)
	}
	cfg.IntentModel = "deepseek-v4-pro"
	if got := intentConfig(cfg); got.Model != "deepseek-v4-pro" {
		t.Fatalf("intentConfig override mismatch: %q", got.Model)
	}
	rw := rewriteConfig(cfg)
	if rw.ResponseFormat != nil || rw.Temperature == nil || *rw.Temperature != 0.1 {
		t.Fatalf("rewriteConfig must be plain text + low temperature, got %+v", rw)
	}
	sumDefault := summaryConfig(cfg)
	if sumDefault.Model != "deepseek-chat" || sumDefault.ResponseFormat == nil || sumDefault.ResponseFormat.Type != openai.ChatCompletionResponseFormatTypeJSONObject {
		t.Fatalf("summaryConfig fallback mismatch: %+v", sumDefault)
	}
	cfg.SummaryModel = "deepseek-v4-flash"
	if got := summaryConfig(cfg); got.Model != "deepseek-v4-flash" {
		t.Fatalf("summaryConfig override mismatch: %q", got.Model)
	}
}
