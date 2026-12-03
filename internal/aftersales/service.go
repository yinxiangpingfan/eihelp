// Package aftersales 把一段口语化的售后描述提取成工单字段(订单号 / 诉求类型 / 期望方案)。
//
// 线上机制是 OpenAI 协议的 response_format=json_object:上游保证输出是合法 JSON,但不保证字段——
// 字段靠提示词约束,正确性靠这里解析后的归一化、枚举校验和订单号交叉核对。
// 失败策略:原样重试一次,再失败就把错误抛给调用方(→ 502),不静默降级成"其他"。
package aftersales

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
)

// RequestTypes 是诉求类型的封闭枚举,与参考项目 MewHelp 一致。
var RequestTypes = []string{"退款", "换货", "维修", "投诉", "其他"}

// Ticket 是提取出的工单字段。OrderID 为 nil 表示原文没有订单号(不编造)。
type Ticket struct {
	OrderID          *string `json:"order_id"`
	RequestType      string  `json:"request_type"`
	ExpectedSolution string  `json:"expected_solution"`
}

var (
	ErrEmptyText                 = errors.New("text 不能为空")
	ErrUpstream                  = errors.New("上游模型暂时不可用")
	ErrUnsupportedResponseFormat = errors.New("上游不支持 response_format=json_object")
	ErrInvalidOutput             = errors.New("上游模型返回的结构化结果不合法")
)

// attempts 是总尝试次数:首发 + 重试一次。
const attempts = 2

// Generator 是提取服务对模型的全部依赖:model.BaseChatModel 的非流式子集。
type Generator interface {
	Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error)
}

// Service 编排一次提取。
type Service struct {
	model Generator
	tpl   *prompt.Templates
}

func New(g Generator, tpl *prompt.Templates) *Service {
	return &Service{model: g, tpl: tpl}
}

// Extract 把 text 提取成工单。返回的错误都能用 errors.Is 对上面四个哨兵判断。
func (s *Service) Extract(ctx context.Context, text string) (*Ticket, error) {
	if strings.TrimSpace(text) == "" {
		return nil, ErrEmptyText
	}
	input, err := s.tpl.Extract.Format(ctx, s.tpl.ExtractVars(text))
	if err != nil {
		return nil, fmt.Errorf("渲染提取模板: %w", err)
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		resp, err := s.model.Generate(ctx, input)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err() // 调用方已离开,不重试
			}
			if isUnsupportedResponseFormat(err) {
				// 配置与上游不匹配,重试没意义:直接报,让调用方去检查 LLM_BASE_URL
				return nil, fmt.Errorf("%w: %v", ErrUnsupportedResponseFormat, err)
			}
			lastErr = fmt.Errorf("%w: %v", ErrUpstream, err)
			slog.Warn("结构化提取调用失败", "attempt", attempt, "err", err)
			continue
		}
		ticket, perr := parseTicket(resp.Content, text)
		if perr == nil {
			return ticket, nil
		}
		lastErr = fmt.Errorf("%w: %v", ErrInvalidOutput, perr)
		// 原文和模型原样输出不进日志,只记长度和结束原因
		slog.Warn("结构化输出不合法", "attempt", attempt, "err", perr,
			"content_len", len(resp.Content), "finish_reason", finishReason(resp))
	}
	return nil, lastErr
}

// parseTicket 走"去围栏 → 解析(失败则截第一个 { 到最后一个 } 再试一次)→ 归一化 → 校验 → 交叉核对"。
func parseTicket(raw, input string) (*Ticket, error) {
	s := stripFences(raw)
	if s == "" {
		return nil, errors.New("内容为空")
	}
	var t Ticket
	if err := json.Unmarshal([]byte(s), &t); err != nil {
		i, j := strings.Index(s, "{"), strings.LastIndex(s, "}")
		if i < 0 || j <= i {
			return nil, fmt.Errorf("不是 JSON: %v", err)
		}
		if err := json.Unmarshal([]byte(s[i:j+1]), &t); err != nil {
			return nil, fmt.Errorf("不是 JSON 对象: %v", err)
		}
	}
	t.normalize()
	if !validRequestType(t.RequestType) {
		return nil, fmt.Errorf("request_type %q 不在枚举内", t.RequestType)
	}
	if t.ExpectedSolution == "" {
		return nil, errors.New("expected_solution 为空")
	}
	// 订单号必须真的出现在原文里,否则视为编造,宁可置空
	if t.OrderID != nil && !strings.Contains(input, *t.OrderID) {
		t.OrderID = nil
	}
	return &t, nil
}

func (t *Ticket) normalize() {
	t.RequestType = strings.TrimSpace(t.RequestType)
	t.ExpectedSolution = strings.TrimSpace(t.ExpectedSolution)
	if t.OrderID == nil {
		return
	}
	v := strings.TrimSpace(*t.OrderID)
	switch strings.ToLower(v) {
	case "", "null", "none", "n/a", "无":
		t.OrderID = nil
	default:
		t.OrderID = &v
	}
}

func validRequestType(v string) bool {
	for _, r := range RequestTypes {
		if v == r {
			return true
		}
	}
	return false
}

// stripFences 去掉模型偶尔套上的 ```json 围栏和首尾空白。
func stripFences(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		s = strings.TrimPrefix(s, "```json")
		s = strings.TrimPrefix(s, "```")
		if i := strings.LastIndex(s, "```"); i >= 0 {
			s = s[:i]
		}
	}
	return strings.TrimSpace(s)
}

// isUnsupportedResponseFormat 识别上游对 response_format 的 400(DeepSeek 对 json_schema 的原话是
// "This response_format type is unavailable now",不支持 json_object 的上游措辞类似)。
func isUnsupportedResponseFormat(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "response_format") &&
		(strings.Contains(msg, "unavailable") || strings.Contains(msg, "not supported") || strings.Contains(msg, "unsupported"))
}

func finishReason(m *schema.Message) string {
	if m == nil || m.ResponseMeta == nil {
		return ""
	}
	return m.ResponseMeta.FinishReason
}
