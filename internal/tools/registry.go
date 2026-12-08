// Package tools 是 ch08 的即插即用工具系统:
// 统一工具注册中心(内置 + MCP 现问现拿)、JSON Schema 校验、我侧权限门、统一执行引擎与旁路审计。
//
// 工具只做"拿到参数 → 查库 / 算一下 / 调远程 → 返回结果",不知道模型、HTTP 和会话编排;
// 敏感身份(conversation_id / user_id)只在校验后经 ctx 注入,绝不暴露进模型可见的 JSON Schema。
package tools

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// 工具权限与来源常量。
const (
	PermissionRead  = "read"
	PermissionWrite = "write"

	SourceBuiltin = store.ToolSourceBuiltin
	SourceMCP     = store.ToolSourceMCP
)

// writeTools 是我侧独裁的写操作清单(未导出防并发改写):外部 MCP Server 自报的注解不可信,
// 能不能调、要不要用户确认只认我们这侧规则。
// 生产环境接不受信第三方 Server 时应默认拒绝未知写操作;本章自建两台 MCP Server 均为只读查询。
var writeTools = map[string]bool{
	"create_ticket": true,
}

// PermissionFor 返回工具在我侧权限规则下的权限级别("read" | "write")。
func PermissionFor(name string) string {
	if writeTools[name] {
		return PermissionWrite
	}
	return PermissionRead
}

// Policy 保留为 ch02 兼容结构:使用 Register(t, Policy) 时会被转换成 ToolSpec。
type Policy struct {
	Retry   int           // 首发之外再试几次
	Write   bool          // 是否写操作
	Timeout time.Duration // 可选:单工具超时覆盖,<=0 使用执行器默认超时
}

// FormatFunc 是结果格式化钩子:挑出回答用得上的字段、把内部枚举码翻成人话;返回新 map,不修改入参。
type FormatFunc func(map[string]any) map[string]any

// ToolSpec 是注册中心里一个工具的完整定义:
// 模型可见三要素(Name / Description / Schema) + 我侧治理策略(Permission / Timeout / Retries / 注入 / 格式化)。
type ToolSpec struct {
	Name               string
	Description        string
	Schema             *jsonschema.Schema // 模型可见口径 JSON Schema(不含注入参数)
	Info               *schema.ToolInfo   // 给 Eino WithTools 绑定用
	Tool               tool.InvokableTool
	Permission         string        // "read" | "write"
	Source             string        // "builtin" | "mcp"
	MCPServer          string        // 来源 MCP Server 名,内置为空
	Timeout            time.Duration // <=0 时由引擎按来源取默认
	MaxRetries         *int          // nil 时由引擎取默认;0 表示不重试(如 query_faq)
	InjectConversation bool          // 校验后向 ctx 注入 conversation_id
	InjectUserID       bool          // 校验后向 ctx 注入 user_id
	FormatResult       FormatFunc    // 可选结果格式化钩子;nil 原样透传
}

// MCPProvider 抽象 MCP 动态工具发现源:每轮现问现拿,Server 热加工具无需重启主服务。
type MCPProvider interface {
	FetchSpecs(ctx context.Context) ([]*ToolSpec, error)
}

// BuiltinModuleFactory 是即插即用内置工具模块的工厂函数。
type BuiltinModuleFactory func(d *Deps) ([]*ToolSpec, error)

type builtinModuleEntry struct {
	name    string
	factory BuiltinModuleFactory
}

var (
	builtinModulesMu sync.RWMutex
	builtinModules   []builtinModuleEntry
)

// RegisterBuiltinModule 供内置工具文件在 init() 中登记模块;新增内置工具只需加文件并调用本方法,
// 核心编排/执行代码一行不动。
func RegisterBuiltinModule(name string, factory BuiltinModuleFactory) {
	if name == "" || factory == nil {
		return
	}
	builtinModulesMu.Lock()
	defer builtinModulesMu.Unlock()
	for _, existing := range builtinModules {
		if existing.name == name {
			slog.Warn("内置工具模块重名,保留先注册者", "module", name)
			return
		}
	}
	builtinModules = append(builtinModules, builtinModuleEntry{name: name, factory: factory})
}

// SpecFromInvokableTool 从 Eino InvokableTool 构建三要素齐全的 ToolSpec。
func SpecFromInvokableTool(t tool.InvokableTool, source, mcpServer string) (*ToolSpec, error) {
	if t == nil {
		return nil, fmt.Errorf("工具实例不能为空")
	}
	info, err := t.Info(context.Background())
	if err != nil {
		return nil, fmt.Errorf("读取工具 Info 失败: %w", err)
	}
	if info == nil || info.Name == "" {
		return nil, fmt.Errorf("工具名称不能为空")
	}
	js, err := SchemaFromToolInfo(info)
	if err != nil {
		return nil, err
	}
	if source == "" {
		source = SourceBuiltin
	}
	return &ToolSpec{
		Name:        info.Name,
		Description: info.Desc,
		Schema:      js,
		Info:        info,
		Tool:        t,
		Permission:  PermissionFor(info.Name),
		Source:      source,
		MCPServer:   mcpServer,
	}, nil
}

// Registry 是并发安全的统一工具注册中心:管理内置 ToolSpec 与 MCP 动态 Provider。
// 清单顺序严格稳定(先内置按注册序,后 MCP 按固定 Server 序),保护大模型前缀缓存。
type Registry struct {
	mu           sync.RWMutex
	order        []string
	specs        map[string]*ToolSpec
	legacyPolicy map[string]Policy
	mcpProvider  MCPProvider
}

func NewRegistry() *Registry {
	return &Registry{
		specs:        map[string]*ToolSpec{},
		legacyPolicy: map[string]Policy{},
	}
}

// SetMCPProvider 挂载 MCP 动态发现提供者(可为 nil,表示仅使用内置工具)。
func (r *Registry) SetMCPProvider(p MCPProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mcpProvider = p
}

// RegisterSpec 登记一个内置 ToolSpec;重名先到保留并告警(与 Register 不同:RegisterSpec 返回 bool 表示是否登记成功)。
func (r *Registry) RegisterSpec(spec *ToolSpec) bool {
	if spec == nil || spec.Name == "" || spec.Tool == nil {
		slog.Warn("忽略不完整的工具定义", "spec", spec)
		return false
	}
	cp := *spec
	if cp.Source == "" {
		cp.Source = SourceBuiltin
	}
	// 权限始终以我侧 WriteTools 为准(除非显式覆盖为 write)。
	if PermissionFor(cp.Name) == PermissionWrite {
		cp.Permission = PermissionWrite
	} else if cp.Permission == "" {
		cp.Permission = PermissionRead
	}
	if cp.Info == nil {
		info, err := cp.Tool.Info(context.Background())
		if err != nil || info == nil {
			slog.Warn("工具 Info 读取失败,拒绝注册(fail-closed)", "name", cp.Name, "err", err)
			return false
		}
		cp.Info = info
	}
	if cp.Schema == nil {
		js, err := SchemaFromToolInfo(cp.Info)
		if err != nil {
			slog.Warn("工具 JSON Schema 解析失败,拒绝注册(fail-closed)", "name", cp.Name, "err", err)
			return false
		}
		cp.Schema = js
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.specs[cp.Name]; dup {
		slog.Warn("工具重名,丢弃后注册者(先到者保留)", "name", cp.Name, "source", cp.Source)
		return false
	}
	r.specs[cp.Name] = &cp
	r.order = append(r.order, cp.Name)
	retry := 0
	if cp.MaxRetries != nil {
		retry = *cp.MaxRetries
	}
	r.legacyPolicy[cp.Name] = Policy{
		Retry:   retry,
		Write:   cp.Permission == PermissionWrite,
		Timeout: cp.Timeout,
	}
	return true
}

// Register 保留给 ch02 既有测试使用:登记一个工具并校验不重名。
func (r *Registry) Register(t tool.InvokableTool, p Policy) error {
	spec, err := SpecFromInvokableTool(t, SourceBuiltin, "")
	if err != nil {
		return err
	}
	if p.Write {
		spec.Permission = PermissionWrite
	}
	retry := p.Retry
	spec.MaxRetries = &retry
	spec.Timeout = p.Timeout

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.specs[spec.Name]; dup {
		return duplicateError(spec.Name)
	}
	r.specs[spec.Name] = spec
	r.legacyPolicy[spec.Name] = p
	r.order = append(r.order, spec.Name)
	return nil
}

// Get 按名字取内置工具与旧 Policy(兼容 ch02 Executor)。
func (r *Registry) Get(name string) (tool.InvokableTool, Policy, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	spec, ok := r.specs[name]
	if !ok {
		return nil, Policy{}, false
	}
	return spec.Tool, r.legacyPolicy[name], true
}

// GetBuiltinSpec 按名字取内置 ToolSpec(返回浅拷贝保护不可变性)。
func (r *Registry) GetBuiltinSpec(name string) (*ToolSpec, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	spec, ok := r.specs[name]
	if !ok {
		return nil, false
	}
	cp := *spec
	return &cp, true
}

// BuiltinSpecs 按稳定注册顺序返回全部内置 ToolSpec。
func (r *Registry) BuiltinSpecs() []*ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*ToolSpec, 0, len(r.order))
	for _, name := range r.order {
		cp := *r.specs[name]
		out = append(out, &cp)
	}
	return out
}

// Names 按字典序列出内置工具名。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	sort.Strings(out)
	return out
}

// AllSpecs 返回「内置 + MCP 现拉」合并后的完整工具清单。
// 重名规则:内置优先,后到的 MCP 重名工具告警丢弃;顺序稳定以保护前缀缓存。
func (r *Registry) AllSpecs(ctx context.Context) []*ToolSpec {
	builtins := r.BuiltinSpecs()
	merged := make([]*ToolSpec, 0, len(builtins)+4)
	seen := make(map[string]struct{}, len(builtins)+4)
	for _, s := range builtins {
		merged = append(merged, s)
		seen[s.Name] = struct{}{}
	}

	r.mu.RLock()
	provider := r.mcpProvider
	r.mu.RUnlock()
	if provider == nil {
		return merged
	}
	mcpSpecs, err := provider.FetchSpecs(ctx)
	if err != nil {
		slog.Warn("拉取 MCP 工具清单部分或全部失败,继续使用可用工具", "err", err)
	}
	for _, s := range mcpSpecs {
		if s == nil || s.Name == "" {
			continue
		}
		if _, dup := seen[s.Name]; dup {
			slog.Warn("MCP 工具与已注册工具重名,丢弃", "name", s.Name, "server", s.MCPServer)
			continue
		}
		cp := *s
		// 权限永远以我侧规则为准,绝不采信外部 MCP Server 的自我声明。
		cp.Permission = PermissionFor(cp.Name)
		merged = append(merged, &cp)
		seen[cp.Name] = struct{}{}
	}
	return merged
}

// SpecMap 把清单转成按名称索引的 map。
func SpecMap(specs []*ToolSpec) map[string]*ToolSpec {
	m := make(map[string]*ToolSpec, len(specs))
	for _, s := range specs {
		if s != nil && s.Name != "" {
			m[s.Name] = s
		}
	}
	return m
}

// InfosFromSpecs 从 ToolSpec 列表提取 Eino ToolInfo 列表(保持原稳定顺序)。
func InfosFromSpecs(ctx context.Context, specs []*ToolSpec) ([]*schema.ToolInfo, error) {
	out := make([]*schema.ToolInfo, 0, len(specs))
	for _, s := range specs {
		if s == nil {
			continue
		}
		if s.Info != nil {
			out = append(out, s.Info)
			continue
		}
		if s.Tool == nil {
			continue
		}
		info, err := s.Tool.Info(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, nil
}

// Infos 返回给模型看的工具清单(内置 + MCP 现拉合并,顺序稳定)。
func (r *Registry) Infos(ctx context.Context) ([]*schema.ToolInfo, error) {
	return InfosFromSpecs(ctx, r.AllSpecs(ctx))
}

// RegisterAllBuiltins 启动时扫描所有通过 RegisterBuiltinModule 登记的内置工具模块并注册进 reg。
// 单个模块失败只记日志跳过,不拖垮其余工具注册。
func RegisterAllBuiltins(reg *Registry, d *Deps) error {
	if reg == nil {
		return fmt.Errorf("registry 不能为空")
	}
	if d == nil {
		d = &Deps{}
	}
	builtinModulesMu.RLock()
	entries := append([]builtinModuleEntry(nil), builtinModules...)
	builtinModulesMu.RUnlock()

	for _, mod := range entries {
		specs, err := safeBuildModule(mod, d)
		if err != nil {
			slog.Error("内置工具模块构建失败,已跳过", "module", mod.name, "err", err)
			continue
		}
		for _, spec := range specs {
			reg.RegisterSpec(spec)
		}
	}
	slog.Info("内置工具注册完成", "tools", reg.Names())
	return nil
}

func safeBuildModule(mod builtinModuleEntry, d *Deps) (specs []*ToolSpec, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return mod.factory(d)
}

type duplicateError string

func (d duplicateError) Error() string { return "工具重复注册: " + string(d) }
