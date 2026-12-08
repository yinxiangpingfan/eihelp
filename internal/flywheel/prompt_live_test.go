package flywheel

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// TestFlywheelPrompt_LiveSamples 用真实模型验证 flywheel.md 的问题标准化与语义查重准确率。
// 仅在 EIHELP_LIVE_PROMPT=1 时运行(对应 Spec 工作要求 1: 纯 Prompt 产出拿标注样例跑一遍验证)。
func TestFlywheelPrompt_LiveSamples(t *testing.T) {
	if os.Getenv("EIHELP_LIVE_PROMPT") != "1" {
		t.Skip("set EIHELP_LIVE_PROMPT=1 to run live flywheel prompt evaluation")
	}
	cfg, err := config.Load("../../.env")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatalf("load prompt: %v", err)
	}
	extractModel, err := llm.NewFactory(cfg).Extract(context.Background())
	if err != nil {
		t.Fatalf("create extract model: %v", err)
	}
	norm := LLMNormalizer{Model: extractModel, Templates: tpl}

	candidates := []store.ReviewCandidate{
		{ID: 101, NormalizedQuestion: "支持货到付款吗？", ReviewStatus: store.ReviewStatusPending},
		{ID: 102, NormalizedQuestion: "支持寄送到海外或港澳台地区吗？", ReviewStatus: store.ReviewStatusPending},
		{ID: 103, NormalizedQuestion: "可以开具增值税专用发票吗？", ReviewStatus: store.ReviewStatusPending},
	}

	type sample struct {
		raw       string
		wantMatch *int64
	}
	id101, id102, id103 := int64(101), int64(102), int64(103)
	cases := []sample{
		{raw: "喂，我收到货再给快递员现金行不行啊", wantMatch: &id101},
		{raw: "你们家能不能寄到香港或者日本呀？", wantMatch: &id102},
		{raw: "公司报销要开专票，你们能开增值税专用发票不", wantMatch: &id103},
		{raw: "你们家猫粮有没有给糖尿病猫吃的处方粮啊", wantMatch: nil},
		{raw: "买猫爬架可以预约师傅上门安装吗", wantMatch: nil},
		{raw: "货到付款到底支不支持，别绕弯子", wantMatch: &id101},
	}

	passed := 0
	for i, tc := range cases {
		res, err := norm.NormalizeAndMatch(context.Background(), tc.raw, candidates)
		if err != nil {
			t.Errorf("case %d (%q) error: %v", i, tc.raw, err)
			continue
		}
		okMatch := (tc.wantMatch == nil && res.MatchedQuestionID == nil) ||
			(tc.wantMatch != nil && res.MatchedQuestionID != nil && *tc.wantMatch == *res.MatchedQuestionID)
		okNorm := strings.TrimSpace(res.NormalizedQuestion) != "" && len([]rune(res.NormalizedQuestion)) <= 60
		t.Logf("case %d: raw=%q -> norm=%q match=%v (want %v) ans=%q",
			i, tc.raw, res.NormalizedQuestion, res.MatchedQuestionID, tc.wantMatch, res.AISuggestedAnswer)
		if okMatch && okNorm {
			passed++
		}
	}
	t.Logf("live flywheel prompt score: %d/%d", passed, len(cases))
	if passed < len(cases)-1 {
		t.Fatalf("flywheel prompt accuracy too low: %d/%d", passed, len(cases))
	}
}
