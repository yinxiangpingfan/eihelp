package session_test

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/session"
)

var digitsRe = regexp.MustCompile(`\d{4,}`)

// TestSummaryPrompt_LiveSamples 以标注样例实测验证纯 Prompt（替代 TDD）。
// 运行：EIHELP_LIVE_PROMPT=1 go test -v ./internal/session -run TestSummaryPrompt_LiveSamples
func TestSummaryPrompt_LiveSamples(t *testing.T) {
	if os.Getenv("EIHELP_LIVE_PROMPT") != "1" {
		t.Skip("set EIHELP_LIVE_PROMPT=1 to run live summary prompt evaluation")
	}
	cfg, err := config.Load("../../.env")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	m, err := llm.NewFactory(cfg).Summary(context.Background())
	if err != nil {
		t.Fatalf("build summary model: %v", err)
	}
	sum := session.NewLLMSummarizer(m, tpl)

	cases := []struct {
		name       string
		background string
		dialog     string
		must       []string
		ban        []string
	}{
		{
			name: "样例1_事实保留且寒暄不留",
			dialog: strings.Join([]string{
				"用户: 你好在吗",
				"客服: 您好，我是小喵，请问有什么能帮您？",
				"用户: 我买的猫爬架订单1001一直没到，什么时候发货",
				"客服: 订单1001已从杭州仓发出，预计后天到。",
				"用户: 太慢了，我手机13800138000，到了让快递提前打电话",
				"客服: 好的，已备注让快递员派送前致电13800138000。",
				"用户: 对了这个猫爬架承重多少",
				"客服: 这款猫爬架最大承重15公斤。",
			}, "\n"),
			must: []string{"1001", "13800138000", "猫爬架"},
			ban:  []string{"在吗", "请问有什么能帮您"},
		},
		{
			name: "样例2_零编造数字实体",
			dialog: strings.Join([]string{
				"用户: 订单2002能退吗",
				"客服: 订单2002是猫粮，已签收3天，符合7天无理由，可以退。",
				"用户: 那我要退，原因是猫不爱吃",
				"客服: 好的，已为您记录退款诉求：订单2002，原因「猫不爱吃」。",
			}, "\n"),
			must: []string{"2002", "退"},
		},
		{
			name:       "样例3_分段只总结新增不重复搬运旧段",
			background: "用户问过订单1001(猫爬架)物流，留了手机13800138000要求快递先打电话；问过承重(15公斤)。",
			dialog: strings.Join([]string{
				"用户: 猫爬架到了，但是少了一根立柱",
				"客服: 非常抱歉！可为您补发立柱，或整单退货，您选哪种？",
				"用户: 补发吧",
				"客服: 好的，已登记订单1001补发立柱，3天内发出。",
			}, "\n"),
			must: []string{"1001", "立柱", "补发"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := sum.Summarize(context.Background(), tc.background, tc.dialog)
			if err != nil {
				t.Fatalf("Summarize error: %v", err)
			}
			t.Logf("摘要(len=%d): %s", len([]rune(out)), out)

			rlen := len([]rune(out))
			if rlen < 15 || rlen > 250 {
				t.Errorf("长度 %d 出界 [15,250]: %s", rlen, out)
			}
			for _, kw := range tc.must {
				if !strings.Contains(out, kw) {
					t.Errorf("缺少关键事实 %q: %s", kw, out)
				}
			}
			for _, kw := range tc.ban {
				if strings.Contains(out, kw) {
					t.Errorf("包含不应保留的寒暄 %q: %s", kw, out)
				}
			}
			allowedNums := map[string]bool{}
			for _, n := range digitsRe.FindAllString(tc.background+"\n"+tc.dialog, -1) {
				allowedNums[n] = true
			}
			for _, n := range digitsRe.FindAllString(out, -1) {
				if !allowedNums[n] {
					t.Errorf("编造数字实体 %q: %s", n, out)
				}
			}
		})
	}
}
