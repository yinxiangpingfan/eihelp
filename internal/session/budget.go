package session

import (
	"fmt"
	"strings"
)

const (
	defaultFallbackWindow = 32000
	systemToolsFixedCost  = 2000
	evidenceTokensPerHit  = 250
	summaryTokensPerSeg   = 200
	safetyMarginRatio     = 0.05
)

// BudgetParams 是计算上下文预算表的全部输入旋钮(纯计算、零 IO)。
type BudgetParams struct {
	ModelName             string
	ModelContextWindow    int     // <=0 时按 ModelName 自动查表
	MaxOutputTokens       int     // Y: 单次回复输出预留
	MaxUserInputTokens    int     // X: 用户单轮输入上限
	MaxAgentSteps         int     // ReAct 单轮最多推理步数
	ToolResultMaxTokens   int     // 单步工具结果上限
	RerankTopK            int     // 检索证据条数
	ContextTargetTurns    int     // 窗口充裕时希望保留的目标历史轮数
	Layer1Ratio           float64 // 历史预算分给层 1(原文)的比例,默认 0.7
	SummaryInjectSegments int     // 注入上下文的最近摘要段数,默认 3
}

// Budget 是倒推得到的上下文预算快照,供启动自检、滑窗裁剪与分层阈值共用。
type Budget struct {
	ModelWindow        int
	WindowMatched      bool
	FixedOverhead      int
	SystemToolsTokens  int
	EvidenceTokens     int
	SummaryTokens      int
	OutputTokens       int
	SafetyMarginTokens int
	TurnPeakTokens     int
	HistoryPerTurn     int
	Room               int
	TurnsCap           int
	WindowBudget       int
	Layer1Budget       int
	Layer2Budget       int
	Healthy            bool
}

// SummaryString 返回适合启动日志打印的一行预算摘要。
func (b Budget) SummaryString() string {
	return fmt.Sprintf(
		"window=%d fixed=%d(sys=%d,ev=%d,sum=%d,out=%d,margin=%d) peak=%d room=%d history=%d layer1=%d layer2=%d healthy=%v",
		b.ModelWindow, b.FixedOverhead,
		b.SystemToolsTokens, b.EvidenceTokens, b.SummaryTokens, b.OutputTokens, b.SafetyMarginTokens,
		b.TurnPeakTokens, b.Room, b.WindowBudget, b.Layer1Budget, b.Layer2Budget, b.Healthy,
	)
}

type modelWindowRule struct {
	prefix string
	window int
}

// modelWindowTable 本地维护常见模型家族的上下文窗口大小(剥离 provider 前缀后按前缀匹配)。
var modelWindowTable = []modelWindowRule{
	{"gemini", 1000000},
	{"claude", 200000},
	{"deepseek", 128000},
	{"qwen", 128000},
	{"gpt-4.1", 128000},
	{"gpt-4o", 128000},
	{"gpt-4-turbo", 128000},
	{"o1", 128000},
	{"o3", 128000},
	{"o4", 128000},
	{"minimax", 128000},
	{"glm", 128000},
	{"kimi", 128000},
	{"moonshot", 128000},
	{"doubao", 128000},
}

// LookupModelWindow 根据模型名查窗口大小:先剥离 provider 前缀(如 deepseek-ai/DeepSeek-V3),
// 查不到时返回保守默认值 32000(matched=false),宁可估小也别撞墙。
func LookupModelWindow(modelName string) (int, bool) {
	name := strings.TrimSpace(modelName)
	if idx := strings.LastIndex(name, "/"); idx >= 0 && idx+1 < len(name) {
		name = name[idx+1:]
	}
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, r := range modelWindowTable {
		if strings.HasPrefix(lower, r.prefix) {
			return r.window, true
		}
	}
	return defaultFallbackWindow, false
}

// ComputeBudget 从模型上下文窗口倒推滑窗与层 1/层 2 预算(纯计算、无副作用)。
func ComputeBudget(p BudgetParams) Budget {
	if p.MaxOutputTokens <= 0 {
		p.MaxOutputTokens = 4000
	}
	if p.MaxUserInputTokens <= 0 {
		p.MaxUserInputTokens = 4000
	}
	if p.MaxAgentSteps <= 0 {
		p.MaxAgentSteps = 6
	}
	if p.ToolResultMaxTokens <= 0 {
		p.ToolResultMaxTokens = 2000
	}
	if p.RerankTopK <= 0 {
		p.RerankTopK = 10
	}
	if p.ContextTargetTurns <= 0 {
		p.ContextTargetTurns = 30
	}
	if p.Layer1Ratio <= 0 || p.Layer1Ratio >= 1 {
		p.Layer1Ratio = 0.7
	}
	if p.SummaryInjectSegments <= 0 {
		p.SummaryInjectSegments = 3
	}

	w := p.ModelContextWindow
	matched := true
	if w <= 0 {
		w, matched = LookupModelWindow(p.ModelName)
	}

	sysTools := systemToolsFixedCost
	evTokens := p.RerankTopK * evidenceTokensPerHit
	sumTokens := p.SummaryInjectSegments * summaryTokensPerSeg
	outTokens := p.MaxOutputTokens
	margin := int(float64(w) * safetyMarginRatio)
	fixed := sysTools + evTokens + sumTokens + outTokens + margin

	turnPeak := p.MaxUserInputTokens + p.MaxAgentSteps*p.ToolResultMaxTokens
	room := w - fixed - turnPeak

	historyPerTurn := p.MaxUserInputTokens + p.MaxOutputTokens
	turnsCap := p.ContextTargetTurns * historyPerTurn

	windowBudget := room
	if turnsCap < windowBudget {
		windowBudget = turnsCap
	}
	if windowBudget < 0 {
		windowBudget = 0
	}

	// 注意: 与 IEEE-754 浮点截断一致,5650 * 0.7 → 3954, 5650 * 0.3 → 1695。
	layer1 := int(float64(windowBudget) * p.Layer1Ratio)
	layer2 := int(float64(windowBudget) * (1.0 - p.Layer1Ratio))
	healthy := room > 0 && windowBudget >= historyPerTurn

	return Budget{
		ModelWindow:        w,
		WindowMatched:      matched,
		FixedOverhead:      fixed,
		SystemToolsTokens:  sysTools,
		EvidenceTokens:     evTokens,
		SummaryTokens:      sumTokens,
		OutputTokens:       outTokens,
		SafetyMarginTokens: margin,
		TurnPeakTokens:     turnPeak,
		HistoryPerTurn:     historyPerTurn,
		Room:               room,
		TurnsCap:           turnsCap,
		WindowBudget:       windowBudget,
		Layer1Budget:       layer1,
		Layer2Budget:       layer2,
		Healthy:            healthy,
	}
}
