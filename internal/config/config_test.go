package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var allKeys = []string{
	"LLM_BASE_URL", "LLM_API_KEY", "LLM_MODEL", "LLM_EXTRA_JSON",
	"LLM_TIMEOUT_SECONDS", "CHAT_TEMPERATURE", "EXTRACT_TEMPERATURE",
	"MAX_TOKENS", "HISTORY_TOKEN_BUDGET", "SHOP_NAME", "AGENT_NAME", "PORT",
	"MYSQL_DSN", "TOOL_TIMEOUT_SECONDS", "TOOL_MAX_PARALLEL",
	"EMBED_BASE_URL", "EMBED_API_KEY", "MILVUS_ADDRESS", "FAQ_MIN_SCORE",
	"RERANK_BASE_URL", "RERANK_API_KEY", "RERANK_MODEL",
	"RECALL_TOP_K", "RERANK_TOP_K", "RERANK_MIN_SCORE", "SUBQUERY_SPLIT", "FAQ_TOOL_TIMEOUT_SECONDS",
	"MAX_AGENT_STEPS",
	"INTENT_MODEL", "INTENT_SMALL_MODEL", "INTENT_MODE", "INTENT_CONF_THRESHOLD",
	"MODEL_CONTEXT_WINDOW", "MAX_OUTPUT_TOKENS", "MAX_USER_INPUT_TOKENS",
	"TOOL_RESULT_MAX_TOKENS", "CONTEXT_TARGET_TURNS", "LAYER1_RATIO",
	"LAYER2_REPLY_MAX_CHARS", "LAYER2_TOOL_MAX_CHARS", "SUMMARY_INJECT_SEGMENTS",
	"SUMMARY_MODEL", "LOG_FILE",
	"MCP_LOGISTICS_URL", "MCP_AFTERSALES_URL", "TOOL_DEFAULT_TIMEOUT",
	"MCP_TOOL_TIMEOUT", "TOOL_MAX_RETRIES", "DEMO_TICKET_DELAY_SECONDS",
	"LANGFUSE_PUBLIC_KEY", "LANGFUSE_SECRET_KEY", "LANGFUSE_BASE_URL",
	"EVIDENCE_CONFIDENCE_THRESHOLD",
}

// clearEnv 把所有相关变量置空(空串等价于未设置),避免开发机上的真实 .env / shell 变量串进测试。
func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range allKeys {
		t.Setenv(k, "")
	}
}

func setRequired(t *testing.T) {
	t.Helper()
	t.Setenv("LLM_BASE_URL", "https://api.deepseek.com/v1")
	t.Setenv("LLM_API_KEY", "sk-test")
	t.Setenv("LLM_MODEL", "deepseek-chat")
}

func TestLoad_MissingRequiredNamesEveryVar(t *testing.T) {
	clearEnv(t)
	_, err := Load("")
	if err == nil {
		t.Fatal("want error when required vars are missing")
	}
	for _, k := range []string{"LLM_BASE_URL", "LLM_API_KEY", "LLM_MODEL"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("error should name %s, got: %v", k, err)
		}
	}
}

func TestLoad_Defaults(t *testing.T) {
	clearEnv(t)
	setRequired(t)
	got, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	want := &Config{
		BaseURL:            "https://api.deepseek.com/v1",
		APIKey:             "sk-test",
		Model:              "deepseek-chat",
		ExtraFields:        map[string]any{},
		Timeout:            120 * time.Second,
		ChatTemperature:    0.7,
		ExtractTemperature: 0.1,
		MaxTokens:             4000,
		HistoryTokenBudget:    2000,
		ShopName:              "喵喵优选",
		AgentName:             "小喵",
		Port:                  "8080",
		MySQLDSN:              "root:eihelp@tcp(127.0.0.1:3307)/eihelp?charset=utf8mb4&parseTime=True&loc=Local",
		ToolTimeout:           5 * time.Second,
		ToolMaxParallel:       3,
		EmbedBaseURL:          "https://api.siliconflow.cn/v1",
		MilvusAddress:         "127.0.0.1:19530",
		FAQMinScore:           0.46,
		RerankBaseURL:         "https://api.siliconflow.cn/v1",
		RerankModel:           "BAAI/bge-reranker-v2-m3",
		RecallTopK:            50,
		RerankTopK:            10,
		RerankMinScore:        0.3,
		SubquerySplit:         true,
		FAQToolTimeout:        30 * time.Second,
		MaxAgentSteps:         6,
		IntentMode:            "accuracy",
		IntentConfThreshold:   0.6,
		ModelContextWindow:    0,
		MaxOutputTokens:       4000,
		MaxUserInputTokens:    4000,
		ToolResultMaxTokens:   2000,
		ContextTargetTurns:    30,
		Layer1Ratio:           0.7,
		Layer2ReplyMaxChars:   80,
		Layer2ToolMaxChars:    200,
		SummaryInjectSegments: 3,
		SummaryModel:          "",
		LogFile:               "log/app.log",
		MCPLogisticsURL:       "http://127.0.0.1:8101/mcp",
		MCPAftersalesURL:      "http://127.0.0.1:8102/mcp",
		ToolDefaultTimeout:          5 * time.Second,
		MCPToolTimeout:              10 * time.Second,
		ToolMaxRetries:              2,
		DemoTicketDelay:             0,
		EvidenceConfidenceThreshold: 0.25,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("defaults mismatch\n got: %+v\nwant: %+v", got, want)
	}
}

func TestLoad_ReadsDotenvFileWithoutTouchingProcessEnv(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	content := "LLM_BASE_URL=http://localhost:11434/v1\nLLM_API_KEY=ollama\nLLM_MODEL=qwen2.5:7b\nPORT=9000\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "qwen2.5:7b" || got.Port != "9000" || got.BaseURL != "http://localhost:11434/v1" {
		t.Errorf("values from .env not applied: %+v", got)
	}
	if os.Getenv("LLM_MODEL") != "" {
		t.Error("Load must not mutate the process environment")
	}
}

func TestLoad_ProcessEnvOverridesDotenv(t *testing.T) {
	clearEnv(t)
	t.Setenv("LLM_BASE_URL", "https://api.deepseek.com/v1")
	t.Setenv("LLM_API_KEY", "sk-test")
	t.Setenv("LLM_MODEL", "deepseek-chat")
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("LLM_MODEL=qwen2.5:7b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "deepseek-chat" {
		t.Errorf("process env should win over .env, got model %q", got.Model)
	}
}

func TestLoad_MissingDotenvFileIsFine(t *testing.T) {
	clearEnv(t)
	setRequired(t)
	if _, err := Load(filepath.Join(t.TempDir(), ".env")); err != nil {
		t.Fatalf("missing .env must not be an error: %v", err)
	}
}

func TestLoad_InvalidValues(t *testing.T) {
	cases := []struct{ key, value, wantInErr string }{
		{"LLM_TIMEOUT_SECONDS", "abc", "LLM_TIMEOUT_SECONDS"},
		{"LLM_TIMEOUT_SECONDS", "9223372037", "LLM_TIMEOUT_SECONDS"}, // 超过 time.Duration 能表示的秒数,换算会溢出
		{"CHAT_TEMPERATURE", "2.5", "CHAT_TEMPERATURE"},
		{"CHAT_TEMPERATURE", "NaN", "CHAT_TEMPERATURE"}, // NaN 不参与越界比较,必须显式拒绝
		{"EXTRACT_TEMPERATURE", "-0.1", "EXTRACT_TEMPERATURE"},
		{"EXTRACT_TEMPERATURE", "Inf", "EXTRACT_TEMPERATURE"},
		{"MAX_TOKENS", "0", "MAX_TOKENS"},
		{"HISTORY_TOKEN_BUDGET", "-1", "HISTORY_TOKEN_BUDGET"},
		{"LLM_EXTRA_JSON", `["not","an","object"]`, "LLM_EXTRA_JSON"},
		{"LLM_EXTRA_JSON", `{broken`, "LLM_EXTRA_JSON"},
		{"TOOL_TIMEOUT_SECONDS", "0", "TOOL_TIMEOUT_SECONDS"},
		{"TOOL_MAX_PARALLEL", "0", "TOOL_MAX_PARALLEL"},
		{"RECALL_TOP_K", "0", "RECALL_TOP_K"},
		{"RERANK_TOP_K", "0", "RERANK_TOP_K"},
		{"RERANK_MIN_SCORE", "1.5", "RERANK_MIN_SCORE"},
		{"SUBQUERY_SPLIT", "maybe", "SUBQUERY_SPLIT"},
		{"FAQ_TOOL_TIMEOUT_SECONDS", "0", "FAQ_TOOL_TIMEOUT_SECONDS"},
		{"MAX_AGENT_STEPS", "0", "MAX_AGENT_STEPS"},
		{"MAX_AGENT_STEPS", "21", "MAX_AGENT_STEPS"},
		{"INTENT_MODE", "fast", "INTENT_MODE"},
		{"INTENT_CONF_THRESHOLD", "1.2", "INTENT_CONF_THRESHOLD"},
		{"INTENT_CONF_THRESHOLD", "-0.1", "INTENT_CONF_THRESHOLD"},
		{"MODEL_CONTEXT_WINDOW", "-1", "MODEL_CONTEXT_WINDOW"},
		{"MAX_OUTPUT_TOKENS", "0", "MAX_OUTPUT_TOKENS"},
		{"MAX_USER_INPUT_TOKENS", "0", "MAX_USER_INPUT_TOKENS"},
		{"TOOL_RESULT_MAX_TOKENS", "0", "TOOL_RESULT_MAX_TOKENS"},
		{"CONTEXT_TARGET_TURNS", "0", "CONTEXT_TARGET_TURNS"},
		{"LAYER1_RATIO", "0.99", "LAYER1_RATIO"},
		{"LAYER2_REPLY_MAX_CHARS", "5", "LAYER2_REPLY_MAX_CHARS"},
		{"LAYER2_TOOL_MAX_CHARS", "10", "LAYER2_TOOL_MAX_CHARS"},
		{"SUMMARY_INJECT_SEGMENTS", "0", "SUMMARY_INJECT_SEGMENTS"},
		{"TOOL_DEFAULT_TIMEOUT", "0", "TOOL_DEFAULT_TIMEOUT"},
		{"MCP_TOOL_TIMEOUT", "0", "MCP_TOOL_TIMEOUT"},
		{"TOOL_MAX_RETRIES", "-1", "TOOL_MAX_RETRIES"},
		{"TOOL_MAX_RETRIES", "11", "TOOL_MAX_RETRIES"},
		{"DEMO_TICKET_DELAY_SECONDS", "-1", "DEMO_TICKET_DELAY_SECONDS"},
	}
	for _, tc := range cases {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			clearEnv(t)
			setRequired(t)
			t.Setenv(tc.key, tc.value)
			_, err := Load("")
			if err == nil || !strings.Contains(err.Error(), tc.wantInErr) {
				t.Errorf("want error naming %s, got: %v", tc.wantInErr, err)
			}
		})
	}
}

func TestLoad_ExtraFieldsObject(t *testing.T) {
	clearEnv(t)
	setRequired(t)
	t.Setenv("LLM_EXTRA_JSON", `{"thinking":{"type":"disabled"}}`)
	got, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"thinking": map[string]any{"type": "disabled"}}
	if !reflect.DeepEqual(got.ExtraFields, want) {
		t.Errorf("ExtraFields mismatch\n got: %#v\nwant: %#v", got.ExtraFields, want)
	}
}

// .env 里躺着密钥:解析失败时 godotenv 的原始错误会回显出错那一行,不能让它进日志。
func TestLoad_DotenvParseErrorDoesNotLeakSecret(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	// 引号未闭合,godotenv 会报错并在错误文本里带上这一行
	content := "LLM_BASE_URL=http://x\nLLM_API_KEY=\"sk-LEAK-ME-1234\nLLM_MODEL=m\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil {
		t.Fatal("want parse error")
	}
	if strings.Contains(err.Error(), "sk-LEAK-ME-1234") {
		t.Errorf("error leaks the API key: %v", err)
	}
	if !strings.Contains(err.Error(), ".env") {
		t.Errorf("error should still point at the .env file: %v", err)
	}
}

func TestLoad_DotenvPathIsDirectoryIsError(t *testing.T) {
	clearEnv(t)
	setRequired(t)
	if _, err := Load(t.TempDir()); err == nil {
		t.Fatal("a directory passed as env path must fail instead of being silently ignored")
	}
}

func TestLoad_TimeoutSecondsNearLimitIsAccepted(t *testing.T) {
	clearEnv(t)
	setRequired(t)
	t.Setenv("LLM_TIMEOUT_SECONDS", "9223372036") // time.Duration 能表示的最大秒数
	got, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got.Timeout <= 0 {
		t.Errorf("timeout overflowed to %v", got.Timeout)
	}
}

func TestLoad_RerankAPIKeyFallsBackToEmbedKey(t *testing.T) {
	clearEnv(t)
	setRequired(t)
	t.Setenv("EMBED_API_KEY", "sk-embed")
	got, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got.RerankAPIKey != "sk-embed" {
		t.Fatalf("want RerankAPIKey fallback to sk-embed, got %q", got.RerankAPIKey)
	}
	t.Setenv("RERANK_API_KEY", "sk-rerank")
	got, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got.RerankAPIKey != "sk-rerank" {
		t.Fatalf("want explicit RerankAPIKey sk-rerank, got %q", got.RerankAPIKey)
	}
}

func TestLoad_MaxOutputTokensFallbackAndOverride(t *testing.T) {
	clearEnv(t)
	setRequired(t)
	t.Setenv("MAX_TOKENS", "1500")
	got, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxOutputTokens != 1500 || got.MaxTokens != 1500 {
		t.Fatalf("expected MAX_TOKENS fallback to 1500, got output=%d max=%d", got.MaxOutputTokens, got.MaxTokens)
	}

	t.Setenv("MAX_OUTPUT_TOKENS", "2000")
	got, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxOutputTokens != 2000 || got.MaxTokens != 2000 {
		t.Fatalf("expected explicit MAX_OUTPUT_TOKENS=2000 to win, got output=%d max=%d", got.MaxOutputTokens, got.MaxTokens)
	}
}
