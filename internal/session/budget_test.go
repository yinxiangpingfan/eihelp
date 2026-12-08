package session

import (
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestComputeBudget_AcceptanceDemoPreset(t *testing.T) {
	// 验收标准 #2 演示配置，必须精确算出 滑窗 5650、层 1 3954、层 2 1695。
	b := ComputeBudget(BudgetParams{
		ModelName:             "deepseek-chat",
		ModelContextWindow:    18000,
		MaxOutputTokens:       2000,
		MaxUserInputTokens:    2000,
		MaxAgentSteps:         3,
		ToolResultMaxTokens:   1200,
		RerankTopK:            5,
		ContextTargetTurns:    30,
		Layer1Ratio:           0.7,
		SummaryInjectSegments: 3,
	})
	if !b.Healthy {
		t.Fatalf("expected healthy budget, got %+v", b)
	}
	if b.WindowBudget != 5650 {
		t.Fatalf("want WindowBudget=5650, got %d (full=%+v)", b.WindowBudget, b)
	}
	if b.Layer1Budget != 3954 {
		t.Fatalf("want Layer1Budget=3954, got %d", b.Layer1Budget)
	}
	if b.Layer2Budget != 1695 {
		t.Fatalf("want Layer2Budget=1695, got %d", b.Layer2Budget)
	}
}

func TestComputeBudget_SmallWindowWithDefaultsIsUnhealthy(t *testing.T) {
	// 验收 #2 备注：光把窗口压到 20000、其余默认，room 变负，滑窗归零且报不健康。
	b := ComputeBudget(BudgetParams{
		ModelName:             "deepseek-chat",
		ModelContextWindow:    20000,
		MaxOutputTokens:       4000,
		MaxUserInputTokens:    4000,
		MaxAgentSteps:         6,
		ToolResultMaxTokens:   2000,
		RerankTopK:            10,
		ContextTargetTurns:    30,
		Layer1Ratio:           0.7,
		SummaryInjectSegments: 3,
	})
	if b.Healthy {
		t.Fatalf("expected unhealthy budget when only window=20000 with defaults, got %+v", b)
	}
	if b.WindowBudget != 0 || b.Layer1Budget != 0 || b.Layer2Budget != 0 {
		t.Fatalf("expected zeroed window budgets, got %+v", b)
	}
}

func TestComputeBudget_DefaultLargeWindowHasAmpleHeadroom(t *testing.T) {
	// 验收 #3：默认大窗口下聊 20 轮不该触发任何降级和摘要。
	b := ComputeBudget(BudgetParams{
		ModelName:             "deepseek-ai/DeepSeek-V3",
		ModelContextWindow:    0, // 自动查表，剥离 provider 前缀
		MaxOutputTokens:       4000,
		MaxUserInputTokens:    4000,
		MaxAgentSteps:         6,
		ToolResultMaxTokens:   2000,
		RerankTopK:            10,
		ContextTargetTurns:    30,
		Layer1Ratio:           0.7,
		SummaryInjectSegments: 3,
	})
	if !b.Healthy || b.ModelWindow != 128000 || !b.WindowMatched {
		t.Fatalf("expected deepseek 128000 matched & healthy, got %+v", b)
	}
	if b.Layer1Budget < 50000 {
		t.Fatalf("expected ample layer1 budget (>50000) for 20 turns without degrade, got %d", b.Layer1Budget)
	}
}

func TestLookupModelWindow_StripsProviderPrefixAndFallsBackConservatively(t *testing.T) {
	cases := []struct {
		model   string
		want    int
		matched bool
	}{
		{"deepseek-ai/DeepSeek-V4-Flash", 128000, true},
		{"Pro/deepseek-ai/DeepSeek-R1", 128000, true},
		{"google/gemini-2.5-flash", 1000000, true},
		{"anthropic/claude-sonnet-4", 200000, true},
		{"unknown-vendor/custom-tiny-llm", 32000, false},
	}
	for _, tc := range cases {
		got, ok := LookupModelWindow(tc.model)
		if got != tc.want || ok != tc.matched {
			t.Errorf("LookupModelWindow(%q) = (%d, %v), want (%d, %v)", tc.model, got, ok, tc.want, tc.matched)
		}
	}
}

func TestEstimateMessageTokens_IncludesToolCalls(t *testing.T) {
	plain := &schema.Message{Role: schema.Assistant, Content: ""}
	withTool := &schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{
			{ID: "c1", Function: schema.FunctionCall{Name: "query_order", Arguments: `{"order_id":"1001"}`}},
		},
	}
	if EstimateMessageTokens(withTool) <= EstimateMessageTokens(plain) {
		t.Fatalf("expected tool_calls to add estimated tokens: plain=%d withTool=%d",
			EstimateMessageTokens(plain), EstimateMessageTokens(withTool))
	}
}
