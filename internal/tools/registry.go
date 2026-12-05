// Package tools 是 ch02 的工具层:五个业务工具(eino InvokableTool)、注册表、执行器。
//
// 工具只做"拿到参数 → 查库 / 算一下 / 写一行 → 返回一段 JSON 文本",不知道模型、HTTP 和会话编排;
// 会话身份(当前 conversation_id)通过 ctx 注入,不暴露给模型。
package tools

import (
	"context"
	"sort"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// Policy 是每个工具的执行策略:读工具失败可以重试一次,写工具不重试(没有幂等设施,重试会产生重复工单)。
type Policy struct {
	Retry int  // 首发之外再试几次
	Write bool // 是否写操作
}

// Registry 按名字管理工具及其策略。并发安全:注册在启动期完成,之后只读。
type Registry struct {
	order  []string
	tools  map[string]tool.InvokableTool
	policy map[string]Policy
}

func NewRegistry() *Registry {
	return &Registry{tools: map[string]tool.InvokableTool{}, policy: map[string]Policy{}}
}

// Register 登记一个工具;名字以工具自己的 Info 为准,重复名字报错。
func (r *Registry) Register(t tool.InvokableTool, p Policy) error {
	info, err := t.Info(context.Background())
	if err != nil {
		return err
	}
	if _, dup := r.tools[info.Name]; dup {
		return duplicateError(info.Name)
	}
	r.tools[info.Name] = t
	r.policy[info.Name] = p
	r.order = append(r.order, info.Name)
	return nil
}

// Get 按名字取工具与策略。
func (r *Registry) Get(name string) (tool.InvokableTool, Policy, bool) {
	t, ok := r.tools[name]
	if !ok {
		return nil, Policy{}, false
	}
	return t, r.policy[name], true
}

// Names 按注册顺序列出工具名。
func (r *Registry) Names() []string {
	out := make([]string, len(r.order))
	copy(out, r.order)
	sort.Strings(out)
	return out
}

// Infos 返回给模型看的工具清单(WithTools 用),顺序稳定。
func (r *Registry) Infos(ctx context.Context) ([]*schema.ToolInfo, error) {
	out := make([]*schema.ToolInfo, 0, len(r.order))
	for _, name := range r.order {
		info, err := r.tools[name].Info(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, nil
}

type duplicateError string

func (d duplicateError) Error() string { return "工具重复注册: " + string(d) }
