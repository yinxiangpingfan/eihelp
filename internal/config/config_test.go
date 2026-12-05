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
		MaxTokens:          1024,
		HistoryTokenBudget: 2000,
		ShopName:           "喵喵优选",
		AgentName:          "小喵",
		Port:               "8080",
		MySQLDSN:           "root:eihelp@tcp(127.0.0.1:3307)/eihelp?charset=utf8mb4&parseTime=True&loc=Local",
		ToolTimeout:        5 * time.Second,
		ToolMaxParallel:    3,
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
