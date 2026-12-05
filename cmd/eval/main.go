// Command eval 用标注样例给 Prompt 产出打分(真调模型,需要 .env 里有密钥)。
//
// 没有密钥时直接跳过并返回 0,让 make eval 在任何机器上都能跑;有密钥时打印每条样例的结果和通过率,
// 任一不过返回 1,方便接进 CI 或改 Prompt 后回归。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/app"
	"github.com/yinxiangpingfan/eihelp/internal/chat"
	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/eval"
)

func main() {
	envPath := flag.String("env", ".env", ".env 文件路径")
	dir := flag.String("dir", "testdata/eval", "标注样例目录")
	timeout := flag.Duration("timeout", 10*time.Minute, "整个评估的最长时间")
	flag.Parse()

	cfg, err := config.Load(*envPath)
	if err != nil {
		fmt.Printf("跳过 eval:%v\n", err)
		os.Exit(0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	gin.SetMode(gin.ReleaseMode) // 评估不走 HTTP,不必打印 gin 的路由表
	a, err := app.New(ctx, cfg)
	if err != nil {
		fmt.Println("装配失败:", err)
		os.Exit(1)
	}
	fmt.Printf("模型 %s @ %s\n\n", cfg.Model, cfg.BaseURL)

	var results []eval.Result
	results = append(results, runExtract(ctx, a, *dir)...)
	results = append(results, runChat(ctx, a, *dir)...)

	passed := 0
	for _, r := range results {
		if r.Pass {
			passed++
		}
	}
	fmt.Printf("\n通过 %d/%d\n", passed, len(results))
	if passed != len(results) {
		os.Exit(1)
	}
}

func runExtract(ctx context.Context, a *app.App, dir string) []eval.Result {
	samples, err := eval.LoadExtractSamples(filepath.Join(dir, "extract_samples.json"))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("== 提取样例 ==")
	var out []eval.Result
	for i, s := range samples {
		ticket, err := a.Extract.Extract(ctx, s.Text)
		r := eval.CheckExtract(s, ticket)
		if err != nil && ticket == nil {
			r.Problems = append(r.Problems, "调用错误: "+err.Error())
		}
		printResult(i+1, r)
		out = append(out, r)
	}
	return out
}

func runChat(ctx context.Context, a *app.App, dir string) []eval.Result {
	scenarios, err := eval.LoadChatScenarios(filepath.Join(dir, "chat_scenarios.json"))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("\n== 对话场景 ==")
	var out []eval.Result
	for i, sc := range scenarios {
		var replies []string
		var conversationID int64
		for _, turn := range sc.Turns {
			id, reply, err := ask(ctx, a.Chat, conversationID, turn)
			conversationID = id
			if err != nil {
				replies = append(replies, "[失败] "+err.Error())
				break
			}
			replies = append(replies, reply)
		}
		r := eval.CheckChat(sc, replies)
		printResult(i+1, r)
		out = append(out, r)
	}
	return out
}

// ask 跑一轮对话,返回会话 id 和完整回复(工具调用的那几轮只收最终回答正文)。
func ask(ctx context.Context, svc *chat.Service, conversationID int64, message string) (int64, string, error) {
	id, events, err := svc.Stream(ctx, "eval", conversationID, message)
	if err != nil {
		return id, "", err
	}
	var sb strings.Builder
	for ev := range events {
		switch ev.Kind {
		case chat.EventContent:
			sb.WriteString(ev.Text)
		case chat.EventFailed:
			return id, sb.String(), ev.Err
		}
	}
	return id, sb.String(), nil
}

func printResult(n int, r eval.Result) {
	status := "PASS"
	if !r.Pass {
		status = "FAIL"
	}
	fmt.Printf("[%s] #%d %s\n", status, n, r.Name)
	for _, p := range r.Problems {
		fmt.Printf("       - %s\n", p)
	}
	if r.Detail != "" {
		fmt.Printf("       %s\n", r.Detail)
	}
}
