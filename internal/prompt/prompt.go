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

//go:embed templates/customer_service.md templates/extract.md templates/agent.md templates/intent.md templates/coref.md templates/expand_queries.md templates/summary.md templates/flywheel.md
var templateFS embed.FS

// 模板变量名。改这里要同步改模板文件。
const (
	VarShopName  = "shop_name"  // 客服模板:店铺名
	VarAgentName = "agent_name" // 客服模板:客服名
	VarHistory   = "history"    // 客服模板:已裁剪的历史消息(含本轮用户消息)
	VarText      = "text"       // 提取模板:用户售后描述原文
	VarQuery      = "query"      // 意图模板:当前用户问句
	VarContext    = "context"    // 意图模板:最近对话背景(可为空)
	VarOldSummary  = "old_summary"  // ch07 摘要模板:已有旧段落(仅作背景,不重写合并)
	VarDialog      = "dialog"       // ch07 摘要模板:本批待压缩的新增对话
	VarRawQuestion = "raw_question" // ch09 飞轮模板:用户原话
	VarCandidates  = "candidates"   // ch09 飞轮模板:待审队列已有候选列表
)

// Templates 是加载好的模板集合,进程生命周期内只加载一次。
type Templates struct {
	Chat          einoprompt.ChatTemplate // ch01 的纯对话人设(不带工具);ch02 起 /api/chat 改用 Agent,弃用保留
	Agent         einoprompt.ChatTemplate // ch02/ch05/ch06:客服人设 + 工具使用原则 + history 占位
	Extract       einoprompt.ChatTemplate // system(字段定义 + JSON 示例) + 用户原文
	Intent        einoprompt.ChatTemplate // ch06:8 类意图四件套 JSON 分类模板
	Coref         einoprompt.ChatTemplate // ch06:指代消解 + 口语归一模板
	ExpandQueries einoprompt.ChatTemplate // ch06:退款/售后检索侧 3 条 Query 扩写模板
	Summary       einoprompt.ChatTemplate // ch07:分段对话摘要模板(旧摘要仅作背景)
	Flywheel      einoprompt.ChatTemplate // ch09:低置信度问题标准化 + 语义查重 + 示例答案模板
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
	intentSystem, err := readTemplate("templates/intent.md")
	if err != nil {
		return nil, err
	}
	corefSystem, err := readTemplate("templates/coref.md")
	if err != nil {
		return nil, err
	}
	expandSystem, err := readTemplate("templates/expand_queries.md")
	if err != nil {
		return nil, err
	}
	summarySystem, err := readTemplate("templates/summary.md")
	if err != nil {
		return nil, err
	}
	flywheelSystem, err := readTemplate("templates/flywheel.md")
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
		Intent: einoprompt.FromMessages(schema.FString,
			schema.SystemMessage(intentSystem),
			schema.UserMessage("最近对话(可空):\n{"+VarContext+"}\n\n当前用户这句话:\n{"+VarQuery+"}"),
		),
		Coref: einoprompt.FromMessages(schema.FString,
			schema.SystemMessage(corefSystem),
			schema.UserMessage("最近对话(可空):\n{"+VarContext+"}\n\n用户这句话:{"+VarQuery+"}\n\n补全后的完整问题:"),
		),
		ExpandQueries: einoprompt.FromMessages(schema.FString,
			schema.SystemMessage(expandSystem),
			schema.UserMessage("用户问题:{"+VarQuery+"}"),
		),
		Summary: einoprompt.FromMessages(schema.FString,
			schema.SystemMessage(summarySystem),
			schema.UserMessage("已有早期梗概(仅作背景,不要重写合并):\n{"+VarOldSummary+"}\n\n本批新增对话:\n{"+VarDialog+"}"),
		),
		Flywheel: einoprompt.FromMessages(schema.FString,
			schema.SystemMessage(flywheelSystem),
			schema.UserMessage("已有候选标准问题:\n{"+VarCandidates+"}\n\n用户原话:\n{"+VarRawQuestion+"}"),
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

// IntentVars 是意图分类模板的变量。
func (t *Templates) IntentVars(query, history string) map[string]any {
	ctx := strings.TrimSpace(history)
	if ctx == "" {
		ctx = "(无)"
	}
	return map[string]any{
		VarQuery:   query,
		VarContext: ctx,
	}
}

// CorefVars 是指代消解+改写模板的变量。
func (t *Templates) CorefVars(query, history string) map[string]any {
	return t.IntentVars(query, history)
}

// ExpandQueriesVars 是 Query 扩写模板的变量。
func (t *Templates) ExpandQueriesVars(query string) map[string]any {
	return map[string]any{VarQuery: query}
}

// SummaryVars 是分段摘要模板的变量。
func (t *Templates) SummaryVars(oldSummary, dialog string) map[string]any {
	bg := strings.TrimSpace(oldSummary)
	if bg == "" {
		bg = "(无)"
	}
	return map[string]any{
		VarOldSummary: bg,
		VarDialog:     strings.TrimSpace(dialog),
	}
}

// FlywheelVars 是飞轮标准化+查重模板的变量。
func (t *Templates) FlywheelVars(rawQuestion, candidates string) map[string]any {
	cand := strings.TrimSpace(candidates)
	if cand == "" {
		cand = "(无候选)"
	}
	return map[string]any{
		VarRawQuestion: strings.TrimSpace(rawQuestion),
		VarCandidates:  cand,
	}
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
