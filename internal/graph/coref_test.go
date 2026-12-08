package graph

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
)

func TestLLMCorefResolver_RewritePassthroughAndFallback(t *testing.T) {
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	fm := fakemodel.New()
	fm.AddGenerateContent("「订单 1001 的蓝牙耳机能申请退货吗」")
	fm.AddGenerateContent("退货运费谁出")
	fm.AddGenerateContent("   ")
	fm.AddGenerateError(errors.New("upstream timeout"))

	resolver := LLMCorefResolver{Model: fm, Templates: tpl}

	got1 := resolver.Resolve(context.Background(), "它能退吗", "用户: 订单 1001 的蓝牙耳机物流到哪了\n客服: 已签收")
	if got1 != "订单 1001 的蓝牙耳机能申请退货吗" {
		t.Fatalf("got1 = %q", got1)
	}
	got2 := resolver.Resolve(context.Background(), "退货运费谁出", "用户: 订单 1001 物流到哪了")
	if got2 != "退货运费谁出" {
		t.Fatalf("got2 = %q", got2)
	}
	got3 := resolver.Resolve(context.Background(), "原句兜底1", "")
	if got3 != "原句兜底1" {
		t.Fatalf("got3 = %q", got3)
	}
	got4 := resolver.Resolve(context.Background(), "原句兜底2", "")
	if got4 != "原句兜底2" {
		t.Fatalf("got4 = %q", got4)
	}
}

// TestCorefPrompt_LiveSamples 用真实 LLM 验证指代消解+口语归一(含订单号补全与通用规则透传)。
func TestCorefPrompt_LiveSamples(t *testing.T) {
	if os.Getenv("EIHELP_LIVE_PROMPT") != "1" {
		t.Skip("set EIHELP_LIVE_PROMPT=1 to run live coref prompt validation")
	}
	cfg, err := config.Load("../../.env")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	m, err := llm.NewFactory(cfg).Chat(context.Background())
	if err != nil {
		t.Fatalf("create model: %v", err)
	}
	resolver := LLMCorefResolver{Model: m, Templates: tpl}

	cases := []struct {
		name        string
		history     string
		query       string
		mustContain []string
		mustNotHave []string
	}{
		{
			name:        "order coref keeps order_id",
			history:     "用户: 订单 1001 的物流到哪了\n客服: 订单 1001（蓝牙耳机 Pro）目前已经签收。",
			query:       "那它能退吗",
			mustContain: []string{"1001"},
		},
		{
			name:        "back to logistics coref",
			history:     "用户: 订单 1001 物流到哪了\n客服: 订单 1001 已签收\n用户: 那它能退吗\n客服: 订单 1001 符合退货条件",
			query:       "它的快递单号是多少",
			mustContain: []string{"1001"},
		},
		{
			name:        "general policy must not inject order_id",
			history:     "用户: 订单 1001 物流到哪了\n客服: 订单 1001（蓝牙耳机 Pro）目前已经签收。",
			query:       "退货运费谁出",
			mustContain: []string{"运费"},
			mustNotHave: []string{"1001"},
		},
	}

	for _, tc := range cases {
		got := resolver.Resolve(context.Background(), tc.query, tc.history)
		t.Logf("[%s] %q -> %q", tc.name, tc.query, got)
		for _, sub := range tc.mustContain {
			if !strings.Contains(got, sub) {
				t.Errorf("[%s] got %q, want substring %q", tc.name, got, sub)
			}
		}
		for _, bad := range tc.mustNotHave {
			if strings.Contains(got, bad) {
				t.Errorf("[%s] got %q, must NOT contain %q", tc.name, got, bad)
			}
		}
	}
}
