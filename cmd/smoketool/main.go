// Command smoketool 是 ch02 的 go/no-go 冒烟:用 eino 的 WithTools 在真实上游上确认
// ① 模型会返回结构化 tool_calls;② 流式下分片的 arguments 能用 ConcatMessages 合并。
// 两条都不通就停下来找用户,不自行换方案。用法:go run ./cmd/smoketool
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
)

type weatherInput struct {
	City string `json:"city" jsonschema:"required" jsonschema_description:"城市名"`
}

func main() {
	envPath := flag.String("env", ".env", ".env 文件路径")
	flag.Parse()

	cfg, err := config.Load(*envPath)
	if err != nil {
		fmt.Println("跳过冒烟:", err)
		os.Exit(0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	base, err := llm.NewFactory(cfg).Chat(ctx)
	if err != nil {
		fail("构建模型", err)
	}
	tcm, ok := base.(model.ToolCallingChatModel)
	if !ok {
		fail("类型断言", errors.New("模型不实现 ToolCallingChatModel"))
	}
	weather, err := utils.InferTool("get_weather", "查询某个城市当前的天气", func(ctx context.Context, in weatherInput) (string, error) {
		return in.City + " 晴 25°C", nil
	})
	if err != nil {
		fail("InferTool", err)
	}
	info, err := weather.Info(ctx)
	if err != nil {
		fail("tool.Info", err)
	}
	if js, err := info.ParamsOneOf.ToJSONSchema(); err == nil {
		b, _ := json.MarshalIndent(js, "", "  ")
		fmt.Printf("工具 schema(由 Go struct 推出):\n%s\n\n", b)
	} else {
		fail("ToJSONSchema", err)
	}

	withTools, err := tcm.WithTools([]*schema.ToolInfo{info})
	if err != nil {
		fail("WithTools", err)
	}
	msgs := []*schema.Message{
		schema.SystemMessage("你是助手,需要时调用工具。"),
		schema.UserMessage("上海现在天气怎么样?"),
	}

	// ① 非流式:必须拿到完整 tool_calls
	resp, err := withTools.Generate(ctx, msgs)
	if err != nil {
		fail("Generate", err)
	}
	fmt.Printf("① Generate: finish_reason=%s content=%q tool_calls=%d\n", finishReason(resp), resp.Content, len(resp.ToolCalls))
	for _, tc := range resp.ToolCalls {
		fmt.Printf("   id=%s name=%s arguments=%s\n", tc.ID, tc.Function.Name, tc.Function.Arguments)
	}
	if len(resp.ToolCalls) == 0 {
		fail("Generate", errors.New("模型没有返回 tool_calls(可能不支持 function calling)"))
	}

	// ② 流式:分片的 tool_calls 要能合并
	sr, err := withTools.Stream(ctx, msgs)
	if err != nil {
		fail("Stream", err)
	}
	var chunks []*schema.Message
	for {
		ch, err := sr.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fail("Recv", err)
		}
		chunks = append(chunks, ch)
	}
	sr.Close()
	merged, err := schema.ConcatMessages(chunks)
	if err != nil {
		fail("ConcatMessages", err)
	}
	fmt.Printf("② Stream: %d 个分片 → content=%q tool_calls=%d\n", len(chunks), merged.Content, len(merged.ToolCalls))
	for _, tc := range merged.ToolCalls {
		fmt.Printf("   id=%s name=%s arguments=%s\n", tc.ID, tc.Function.Name, tc.Function.Arguments)
		var in weatherInput
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &in); err != nil {
			fail("合并后的 arguments 不是合法 JSON", err)
		}
		fmt.Printf("   arguments 解析: city=%q ✓\n", in.City)
	}
	if len(merged.ToolCalls) == 0 {
		fail("Stream", errors.New("流式合并后没有 tool_calls"))
	}
	fmt.Println("\n✓ 工具调用冒烟通过:模型支持 function calling,流式分片可合并")
}

func finishReason(m *schema.Message) string {
	if m == nil || m.ResponseMeta == nil {
		return ""
	}
	return m.ResponseMeta.FinishReason
}

func fail(step string, err error) {
	fmt.Printf("✗ %s 失败: %v\n", step, err)
	os.Exit(1)
}
