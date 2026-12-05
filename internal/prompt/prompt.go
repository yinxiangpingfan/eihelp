// Package prompt 用 eino 的 ChatTemplate 管理 System Prompt:模板放在 templates/ 下的文件里
// (go:embed 打进二进制),变量名在代码里定死,渲染交给 eino。
//
// 模板语法是 eino 的 FString(pyfmt,PEP 3101 风格):{var} 是变量,{{ 和 }} 转义成字面花括号——
// 所以 extract 模板里的 JSON 示例要写成 {{ "order_id": … }}。
package prompt

import (
	"embed"
	"fmt"
	"strings"

	einoprompt "github.com/cloudwego/eino/components/prompt"
	"github.com/cloudwego/eino/schema"
)

//go:embed templates/customer_service.md templates/extract.md templates/agent.md
var templateFS embed.FS

// 模板变量名。改这里要同步改模板文件。
const (
	VarShopName  = "shop_name"  // 客服模板:店铺名
	VarAgentName = "agent_name" // 客服模板:客服名
	VarHistory   = "history"    // 客服模板:已裁剪的历史消息(含本轮用户消息)
	VarText      = "text"       // 提取模板:用户售后描述原文
)

// Templates 是加载好的两套模板,进程生命周期内只加载一次。
type Templates struct {
	Chat    einoprompt.ChatTemplate // ch01 的纯对话人设(不带工具);ch02 起 /api/chat 改用 Agent,弃用保留
	Agent   einoprompt.ChatTemplate // ch02:客服人设 + 工具使用原则 + history 占位
	Extract einoprompt.ChatTemplate // system(字段定义 + JSON 示例) + 用户原文
}

// Load 读取内嵌模板并构建 eino ChatTemplate。
func Load() (*Templates, error) {
	chatSystem, err := readTemplate("templates/customer_service.md")
	if err != nil {
		return nil, err
	}
	extractSystem, err := readTemplate("templates/extract.md")
	if err != nil {
		return nil, err
	}
	agentSystem, err := readTemplate("templates/agent.md")
	if err != nil {
		return nil, err
	}
	return &Templates{
		Chat: einoprompt.FromMessages(schema.FString,
			schema.SystemMessage(chatSystem),
			schema.MessagesPlaceholder(VarHistory, false),
		),
		Agent: einoprompt.FromMessages(schema.FString,
			schema.SystemMessage(agentSystem),
			schema.MessagesPlaceholder(VarHistory, false),
		),
		Extract: einoprompt.FromMessages(schema.FString,
			schema.SystemMessage(extractSystem),
			schema.UserMessage("{"+VarText+"}"),
		),
	}, nil
}

// ChatVars 是客服对话模板的变量。
func (t *Templates) ChatVars(shopName, agentName string, history []*schema.Message) map[string]any {
	return map[string]any{
		VarShopName:  shopName,
		VarAgentName: agentName,
		VarHistory:   history,
	}
}

// ExtractVars 是提取模板的变量。用户原文是变量的值,不会被当成模板语法解析。
func (t *Templates) ExtractVars(text string) map[string]any {
	return map[string]any{VarText: text}
}

func readTemplate(name string) (string, error) {
	b, err := templateFS.ReadFile(name)
	if err != nil {
		return "", fmt.Errorf("读取模板 %s: %w", name, err)
	}
	content := strings.TrimSpace(string(b))
	if content == "" {
		return "", fmt.Errorf("模板 %s 为空", name)
	}
	return content, nil
}
