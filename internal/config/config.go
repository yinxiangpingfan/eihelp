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
	EnvMaxAgentSteps       = "MAX_AGENT_STEPS"
	EnvIntentModel           = "INTENT_MODEL"
	EnvIntentSmallModel      = "INTENT_SMALL_MODEL"
	EnvIntentMode            = "INTENT_MODE"
	EnvIntentConfThreshold   = "INTENT_CONF_THRESHOLD"
	EnvModelContextWindow    = "MODEL_CONTEXT_WINDOW"
	EnvMaxOutputTokens       = "MAX_OUTPUT_TOKENS"
	EnvMaxUserInputTokens    = "MAX_USER_INPUT_TOKENS"
	EnvToolResultMaxTokens   = "TOOL_RESULT_MAX_TOKENS"
	EnvContextTargetTurns    = "CONTEXT_TARGET_TURNS"
	EnvLayer1Ratio           = "LAYER1_RATIO"
	EnvLayer2ReplyMaxChars   = "LAYER2_REPLY_MAX_CHARS"
	EnvLayer2ToolMaxChars    = "LAYER2_TOOL_MAX_CHARS"
	EnvSummaryInjectSegments = "SUMMARY_INJECT_SEGMENTS"
	EnvSummaryModel          = "SUMMARY_MODEL"
	EnvLogFile               = "LOG_FILE"
	EnvMCPLogisticsURL       = "MCP_LOGISTICS_URL"
	EnvMCPAftersalesURL      = "MCP_AFTERSALES_URL"
	EnvToolDefaultTimeout    = "TOOL_DEFAULT_TIMEOUT"
	EnvMCPToolTimeout        = "MCP_TOOL_TIMEOUT"
	EnvToolMaxRetries             = "TOOL_MAX_RETRIES"
	EnvDemoTicketDelay            = "DEMO_TICKET_DELAY_SECONDS"
	EnvLangfusePublicKey          = "LANGFUSE_PUBLIC_KEY"
	EnvLangfuseSecretKey          = "LANGFUSE_SECRET_KEY"
	EnvLangfuseBaseURL            = "LANGFUSE_BASE_URL"
	EnvEvidenceConfidenceThresh   = "EVIDENCE_CONFIDENCE_THRESHOLD"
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
	EmbedBaseURL       string
	EmbedAPIKey        string
	MilvusAddress      string
	FAQMinScore        float32
	RerankBaseURL      string
	RerankAPIKey       string
	RerankModel        string
	RecallTopK         int
	RerankTopK         int
	RerankMinScore     float32
	SubquerySplit      bool
	FAQToolTimeout     time.Duration
	MaxAgentSteps       int     // ch05: ReAct 循环最大推理步数上限
	IntentModel           string  // ch06: 意图识别模型名;空=回落 Model
	IntentSmallModel      string  // ch06: 降级路小模型(预留配置种子,本章不启用运行时级联)
	IntentMode            string  // ch06: accuracy | cost(预留配置种子)
	IntentConfThreshold   float32 // ch06: cost 模式升级阈值(预留配置种子)
	ModelContextWindow    int     // ch07: 模型上下文总窗口;0=按 Model 自动查表
	MaxOutputTokens       int     // ch07: 单次回复最大输出 token(Y);未设时回落旧 MAX_TOKENS,默认 4000
	MaxUserInputTokens    int     // ch07: 用户单轮输入上限(X),默认 4000
	ToolResultMaxTokens   int     // ch07: 单步工具结果预估上限,默认 2000
	ContextTargetTurns    int     // ch07: 窗口充裕时希望保留的目标历史轮数,默认 30
	Layer1Ratio           float32 // ch07: 历史滑窗预算分给层 1(原文)的比例,默认 0.7
	Layer2ReplyMaxChars   int     // ch07: 层 2 客服回复保留开头字数,默认 80
	Layer2ToolMaxChars    int     // ch07: 层 2 工具结果超过此字数压成一行标识,默认 200
	SummaryInjectSegments int     // ch07: 注入上下文与投影拼接保留的最近摘要段数,默认 3
	SummaryModel          string  // ch07: 后台分段摘要专用模型;空=回落 Model
	LogFile               string  // ch07: 可观测日志文件路径(默认 log/app.log,同时写 stdout)
	MCPLogisticsURL       string        // ch08: 物流 MCP Server Streamable HTTP 地址
	MCPAftersalesURL      string        // ch08: 售后 MCP Server Streamable HTTP 地址
	ToolDefaultTimeout    time.Duration // ch08: 内置工具默认超时(秒),未配时回落 TOOL_TIMEOUT_SECONDS
	MCPToolTimeout        time.Duration // ch08: MCP 工具及清单拉取默认超时(秒)
	ToolMaxRetries              int           // ch08: 只读工具暂时性故障最大重试次数
	DemoTicketDelay             time.Duration // ch08 验收 6: >0 时 create_ticket 人为延迟(写超时演示)
	LangfusePublicKey           string        // ch09: Langfuse 公钥;三变量齐全才启用观测
	LangfuseSecretKey           string        // ch09: Langfuse 私钥;永不打日志
	LangfuseBaseURL             string        // ch09: 自部署 Langfuse 地址,如 http://localhost:3000
	EvidenceConfidenceThreshold float32       // ch09: 四信号证据置信度阈值(由 eval_ch04.jsonl 校准回填)
}

// LangfuseEnabled 仅当 Langfuse 三个连接变量都配置时返回 true。
func (c *Config) LangfuseEnabled() bool {
	return c != nil &&
		strings.TrimSpace(c.LangfusePublicKey) != "" &&
		strings.TrimSpace(c.LangfuseSecretKey) != "" &&
		strings.TrimSpace(c.LangfuseBaseURL) != ""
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
	// ch07: 以 MAX_OUTPUT_TOKENS 统一输出预留与上游 max_tokens 请求上限;
	// 若未配 MAX_OUTPUT_TOKENS 但配了旧 MAX_TOKENS,则自动兼容读取旧值;均未配时默认 4000。
	legacyMaxTokens := envInt(get, EnvMaxTokens, 4000, 1, math.MaxInt32, &errs)
	if strings.TrimSpace(get(EnvMaxOutputTokens)) != "" {
		cfg.MaxOutputTokens = envInt(get, EnvMaxOutputTokens, 4000, 1, math.MaxInt32, &errs)
	} else {
		cfg.MaxOutputTokens = legacyMaxTokens
	}
	cfg.MaxTokens = cfg.MaxOutputTokens
	cfg.HistoryTokenBudget = envInt(get, EnvHistoryBudget, 2000, 1, math.MaxInt32, &errs)
	cfg.ExtraFields = envJSONObject(get, EnvExtraJSON, &errs)
	cfg.ShopName = envString(get, EnvShopName, "喵喵优选")
	cfg.AgentName = envString(get, EnvAgentName, "小喵")
	cfg.Port = envString(get, EnvPort, "8080")
	cfg.MySQLDSN = envString(get, EnvMySQLDSN, "root:eihelp@tcp(127.0.0.1:3307)/eihelp?charset=utf8mb4&parseTime=True&loc=Local")
	cfg.ToolTimeout = time.Duration(envInt(get, EnvToolTimeoutSeconds, 5, 1, 3600, &errs)) * time.Second
	cfg.ToolMaxParallel = envInt(get, EnvToolMaxParallel, 3, 1, 16, &errs)
	cfg.EmbedBaseURL = envString(get, "EMBED_BASE_URL", "https://api.siliconflow.cn/v1")
	cfg.EmbedAPIKey = get("EMBED_API_KEY")
	cfg.MilvusAddress = envString(get, "MILVUS_ADDRESS", "127.0.0.1:19530")
	cfg.FAQMinScore = envFloat(get, "FAQ_MIN_SCORE", 0.46, -1, 1, &errs)
	cfg.RerankBaseURL = envString(get, "RERANK_BASE_URL", "https://api.siliconflow.cn/v1")
	cfg.RerankAPIKey = strings.TrimSpace(get("RERANK_API_KEY"))
	if cfg.RerankAPIKey == "" {
		cfg.RerankAPIKey = strings.TrimSpace(cfg.EmbedAPIKey)
	}
	cfg.RerankModel = envString(get, "RERANK_MODEL", "BAAI/bge-reranker-v2-m3")
	cfg.RecallTopK = envInt(get, "RECALL_TOP_K", 50, 1, 200, &errs)
	cfg.RerankTopK = envInt(get, "RERANK_TOP_K", 10, 1, 50, &errs)
	cfg.RerankMinScore = envFloat(get, "RERANK_MIN_SCORE", 0.3, 0, 1, &errs)
	cfg.SubquerySplit = envBool(get, "SUBQUERY_SPLIT", true, &errs)
	cfg.FAQToolTimeout = time.Duration(envInt(get, "FAQ_TOOL_TIMEOUT_SECONDS", 30, 1, 3600, &errs)) * time.Second
	cfg.MaxAgentSteps = envInt(get, EnvMaxAgentSteps, 6, 1, 20, &errs)
	cfg.IntentModel = strings.TrimSpace(get(EnvIntentModel))
	cfg.IntentSmallModel = strings.TrimSpace(get(EnvIntentSmallModel))
	cfg.IntentMode = envString(get, EnvIntentMode, "accuracy")
	if cfg.IntentMode != "accuracy" && cfg.IntentMode != "cost" {
		errs = append(errs, fmt.Errorf("%s 不合法,需要 accuracy 或 cost", EnvIntentMode))
	}
	cfg.IntentConfThreshold = envFloat(get, EnvIntentConfThreshold, 0.6, 0, 1, &errs)
	cfg.ModelContextWindow = envInt(get, EnvModelContextWindow, 0, 0, math.MaxInt32, &errs)
	cfg.MaxUserInputTokens = envInt(get, EnvMaxUserInputTokens, 4000, 1, math.MaxInt32, &errs)
	cfg.ToolResultMaxTokens = envInt(get, EnvToolResultMaxTokens, 2000, 1, math.MaxInt32, &errs)
	cfg.ContextTargetTurns = envInt(get, EnvContextTargetTurns, 30, 1, 1000, &errs)
	cfg.Layer1Ratio = envFloat(get, EnvLayer1Ratio, 0.7, 0.1, 0.95, &errs)
	cfg.Layer2ReplyMaxChars = envInt(get, EnvLayer2ReplyMaxChars, 80, 10, 2000, &errs)
	cfg.Layer2ToolMaxChars = envInt(get, EnvLayer2ToolMaxChars, 200, 20, 10000, &errs)
	cfg.SummaryInjectSegments = envInt(get, EnvSummaryInjectSegments, 3, 1, 20, &errs)
	cfg.SummaryModel = strings.TrimSpace(get(EnvSummaryModel))
	cfg.LogFile = envString(get, EnvLogFile, "log/app.log")
	cfg.MCPLogisticsURL = envString(get, EnvMCPLogisticsURL, "http://127.0.0.1:8101/mcp")
	cfg.MCPAftersalesURL = envString(get, EnvMCPAftersalesURL, "http://127.0.0.1:8102/mcp")
	if strings.TrimSpace(get(EnvToolDefaultTimeout)) != "" {
		sec := envFloat(get, EnvToolDefaultTimeout, 5, 0.1, 3600, &errs)
		cfg.ToolDefaultTimeout = time.Duration(float64(sec) * float64(time.Second))
		cfg.ToolTimeout = cfg.ToolDefaultTimeout
	} else {
		cfg.ToolDefaultTimeout = cfg.ToolTimeout
	}
	mcpSec := envFloat(get, EnvMCPToolTimeout, 10, 0.1, 3600, &errs)
	cfg.MCPToolTimeout = time.Duration(float64(mcpSec) * float64(time.Second))
	cfg.ToolMaxRetries = envInt(get, EnvToolMaxRetries, 2, 0, 10, &errs)
	demoDelaySec := envFloat(get, EnvDemoTicketDelay, 0, 0, 120, &errs)
	cfg.DemoTicketDelay = time.Duration(float64(demoDelaySec) * float64(time.Second))
	cfg.LangfusePublicKey = strings.TrimSpace(get(EnvLangfusePublicKey))
	cfg.LangfuseSecretKey = strings.TrimSpace(get(EnvLangfuseSecretKey))
	cfg.LangfuseBaseURL = strings.TrimRight(strings.TrimSpace(get(EnvLangfuseBaseURL)), "/")
	cfg.EvidenceConfidenceThreshold = envFloat(get, EnvEvidenceConfidenceThresh, 0.25, 0, 1, &errs)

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

func envBool(get func(string) string, key string, def bool, errs *[]error) bool {
	raw := strings.TrimSpace(get(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s 不合法,需要 true 或 false", key))
		return def
	}
	return v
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
