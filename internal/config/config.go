// Package config 把 .env 文件和进程环境变量装成一份运行时配置。
//
// 取值顺序:进程环境变量优先,其次 .env 文件,最后默认值;空串一律视为未设置。
// 必填:LLM_BASE_URL / LLM_API_KEY / LLM_MODEL,缺哪个报哪个,一次报全。
// 可选项都有默认值;LLM_EXTRA_JSON 是原样并入上游请求体的厂商私有参数(如 DeepSeek 的
// {"thinking":{"type":"disabled"}}),让四家换着接时不用改代码。
//
// 错误信息永远不回显输入原文:.env 里躺着密钥,解析失败的原文和数值字段的非法值都可能是密钥。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

const (
	EnvBaseURL            = "LLM_BASE_URL"
	EnvAPIKey             = "LLM_API_KEY"
	EnvModel              = "LLM_MODEL"
	EnvExtraJSON          = "LLM_EXTRA_JSON"
	EnvTimeoutSeconds     = "LLM_TIMEOUT_SECONDS"
	EnvChatTemperature    = "CHAT_TEMPERATURE"
	EnvExtractTemperature = "EXTRACT_TEMPERATURE"
	EnvMaxTokens          = "MAX_TOKENS"
	EnvHistoryBudget      = "HISTORY_TOKEN_BUDGET"
	EnvShopName           = "SHOP_NAME"
	EnvAgentName          = "AGENT_NAME"
	EnvPort               = "PORT"
	EnvMySQLDSN           = "MYSQL_DSN"
	EnvToolTimeoutSeconds = "TOOL_TIMEOUT_SECONDS"
	EnvToolMaxParallel    = "TOOL_MAX_PARALLEL"
)

// Config 是 ch01 运行所需的全部配置。APIKey 只在这里出现,日志里永远不打它。
type Config struct {
	BaseURL            string         // OpenAI 兼容端点,如 https://api.deepseek.com/v1
	APIKey             string         // 上游密钥
	Model              string         // 上游认的真实模型名
	ExtraFields        map[string]any // 原样并入请求体的厂商私有参数
	Timeout            time.Duration  // 单次上游调用超时
	ChatTemperature    float32        // 对话采样温度
	ExtractTemperature float32        // 结构化提取采样温度
	MaxTokens          int            // 单次回复的最大生成 token 数
	HistoryTokenBudget int            // 历史消息裁剪的 token 预算
	ShopName           string         // System Prompt 模板变量 {shop_name}
	AgentName          string         // System Prompt 模板变量 {agent_name}
	Port               string         // HTTP 监听端口
	MySQLDSN           string         // ch02:conversations / messages / faq / tickets 所在库
	ToolTimeout        time.Duration  // ch02:单个工具执行的超时
	ToolMaxParallel    int            // ch02:单轮内并行执行的工具数上限
}

// Load 读取 envPath 指向的 .env(为空或不存在时跳过),再叠加进程环境变量,返回校验过的配置。
func Load(envPath string) (*Config, error) {
	fileVars, err := readDotenv(envPath)
	if err != nil {
		return nil, err
	}
	get := func(key string) string {
		if v := os.Getenv(key); v != "" {
			return v
		}
		return fileVars[key]
	}

	cfg := &Config{ExtraFields: map[string]any{}}
	cfg.BaseURL = get(EnvBaseURL)
	cfg.APIKey = get(EnvAPIKey)
	cfg.Model = get(EnvModel)

	var missing []string
	for key, val := range map[string]string{EnvBaseURL: cfg.BaseURL, EnvAPIKey: cfg.APIKey, EnvModel: cfg.Model} {
		if val == "" {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("缺少必填配置: %s", strings.Join(missing, ", "))
	}

	var errs []error
	// 先按秒校验上限再换算,避免 time.Duration 乘法溢出成负数。
	cfg.Timeout = time.Duration(envInt(get, EnvTimeoutSeconds, 120, 1, int(time.Duration(math.MaxInt64)/time.Second), &errs)) * time.Second
	cfg.ChatTemperature = envFloat(get, EnvChatTemperature, 0.7, 0, 2, &errs)
	cfg.ExtractTemperature = envFloat(get, EnvExtractTemperature, 0.1, 0, 2, &errs)
	cfg.MaxTokens = envInt(get, EnvMaxTokens, 1024, 1, math.MaxInt32, &errs)
	cfg.HistoryTokenBudget = envInt(get, EnvHistoryBudget, 2000, 1, math.MaxInt32, &errs)
	cfg.ExtraFields = envJSONObject(get, EnvExtraJSON, &errs)
	cfg.ShopName = envString(get, EnvShopName, "喵喵优选")
	cfg.AgentName = envString(get, EnvAgentName, "小喵")
	cfg.Port = envString(get, EnvPort, "8080")
	cfg.MySQLDSN = envString(get, EnvMySQLDSN, "root:eihelp@tcp(127.0.0.1:3307)/eihelp?charset=utf8mb4&parseTime=True&loc=Local")
	cfg.ToolTimeout = time.Duration(envInt(get, EnvToolTimeoutSeconds, 5, 1, 3600, &errs)) * time.Second
	cfg.ToolMaxParallel = envInt(get, EnvToolMaxParallel, 3, 1, 16, &errs)

	if len(errs) > 0 {
		msgs := make([]string, len(errs))
		for i, e := range errs {
			msgs[i] = e.Error()
		}
		return nil, fmt.Errorf("配置不合法: %s", strings.Join(msgs, "; "))
	}
	return cfg, nil
}

// readDotenv 只把"路径不存在"当作没有 .env;路径是目录、读不了、格式不合法都让启动失败。
func readDotenv(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取 %s 失败: %w", path, err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s 是目录,请指向 .env 文件", path)
	}
	vars, err := godotenv.Read(path)
	if err != nil {
		// godotenv 的错误文本会回显出错的那一行,里面可能就是密钥;只报格式不合法,不透传原文。
		return nil, fmt.Errorf("解析 %s 失败:.env 格式不合法(检查引号、等号、换行;原始错误已隐藏以免泄露密钥)", path)
	}
	return vars, nil
}

func envString(get func(string) string, key, def string) string {
	if v := strings.TrimSpace(get(key)); v != "" {
		return v
	}
	return def
}

func envInt(get func(string) string, key string, def, min, max int, errs *[]error) int {
	raw := get(key)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < min || v > max {
		*errs = append(*errs, fmt.Errorf("%s 不合法,需要 [%d, %d] 内的整数", key, min, max))
		return def
	}
	return v
}

func envFloat(get func(string) string, key string, def, min, max float32, errs *[]error) float32 {
	raw := get(key)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 32)
	// NaN 不满足任何越界比较,必须单独拒绝;否则会一路带进请求体,JSON 序列化时才炸。
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < float64(min) || v > float64(max) {
		*errs = append(*errs, fmt.Errorf("%s 不合法,需要在 [%g, %g] 之间的有限数", key, min, max))
		return def
	}
	return float32(v)
}

// envJSONObject 要求值是一个 JSON 对象;空串表示不传任何私有参数。
func envJSONObject(get func(string) string, key string, errs *[]error) map[string]any {
	raw := strings.TrimSpace(get(key))
	if raw == "" {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		*errs = append(*errs, fmt.Errorf("%s 不合法,需要是一个 JSON 对象", key))
		return map[string]any{}
	}
	return m
}
