package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// Deps 是内置业务工具的依赖:仓库、时钟、知识检索回调与验收延迟开关。
type Deps struct {
	Repo            *store.Repo
	Now             func() time.Time
	SearchFAQ       func(context.Context, string, int) ([]FAQItem, error)
	QueryFAQ        func(ctx context.Context, question, category string) (FAQOutput, error)
	FAQTimeout      time.Duration
	DemoTicketDelay time.Duration // ch08 验收 6: >0 时 create_ticket 人为延迟(演示写操作超时不重试)
}

func init() {
	RegisterBuiltinModule("orders", buildOrderSpecs)
	RegisterBuiltinModule("faq", buildFAQSpecs)
	RegisterBuiltinModule("tickets", buildTicketSpecs)
	RegisterBuiltinModule("refunds", buildRefundSpecs)
}

// RegisterBusiness 登记全部内置业务工具(经 RegisterAllBuiltins 自动扫描已登记模块)。
// ch08 起内置 query_logistics 已下线,物流查询由物流 MCP Server 接管,避免重名。
func RegisterBusiness(reg *Registry, d *Deps) error {
	return RegisterAllBuiltins(reg, d)
}

func buildOrderSpecs(_ *Deps) ([]*ToolSpec, error) {
	queryOrder, err := utils.InferTool("query_order",
		"按订单号或下单手机号查询订单列表(状态、金额、商品明细、物流单号 tracking_no、下单时间)。用户问订单进度、订单状态、买了什么、花了多少钱、什么时候下的单,或需要先拿物流单号再查物流轨迹时调用。两个参数至少给一个;要查物流轨迹时先用本工具拿到 tracking_no,再传给 query_logistics;返回多条时请和用户确认是哪一单;返回空列表就如实说没查到,不要编",
		func(ctx context.Context, in OrderInput) (OrderListOutput, error) {
			orderID, phone := strings.TrimSpace(in.OrderID), strings.TrimSpace(in.Phone)
			if orderID == "" && phone == "" {
				return OrderListOutput{}, errors.New("order_id 与 phone 至少给一个:都没有就先向用户要")
			}
			// 若通过可信通道注入了 user_id,按订单号查必须校验归属,防越权枚举;查不到和不是本人单回同一句话。
			if orderID != "" {
				if uid, ok := UserFromContext(ctx); ok && !OwnsOrder(uid, orderID) {
					return OrderListOutput{
						Orders:  []OrderOutput{},
						Count:   0,
						Message: "没有找到您的这笔订单",
					}, nil
				}
			}
			return orders(orderID, phone), nil
		})
	if err != nil {
		return nil, err
	}
	orderSpec, err := SpecFromInvokableTool(queryOrder, SourceBuiltin, "")
	if err != nil {
		return nil, err
	}
	orderSpec.InjectUserID = true

	queryProduct, err := utils.InferTool("query_product",
		"按商品名关键词或分类查询商品列表(名称、价格、库存、规格、评分),最多返回 10 条。用户问某个商品多少钱、有没有货、什么规格时传 name;按品类逛(如 \"运动鞋都有什么\")时传 category。两个参数至少给一个;结果标注 has_more 时引导用户缩小范围,不要硬编一份全店总结",
		func(ctx context.Context, in ProductInput) (ProductListOutput, error) {
			name, category := strings.TrimSpace(in.Name), strings.TrimSpace(in.Category)
			if name == "" && category == "" {
				return ProductListOutput{}, errors.New("name 与 category 至少给一个")
			}
			return products(name, category), nil
		})
	if err != nil {
		return nil, err
	}
	productSpec, err := SpecFromInvokableTool(queryProduct, SourceBuiltin, "")
	if err != nil {
		return nil, err
	}

	return []*ToolSpec{orderSpec, productSpec}, nil
}

func buildFAQSpecs(d *Deps) ([]*ToolSpec, error) {
	queryFAQ, err := utils.InferTool("query_faq",
		"检索平台政策、操作流程与商品规格手册(混合检索+精排)。用户问平台规则、退换货、运费、发票、发货时效、会员权益、商品型号参数等通用问题时调用;question 传用户的原话,不要改写;category 可选按品类过滤;返回 sufficient=true 时严格依据带编号证据作答并在每个关键结论后标注[编号];返回 sufficient=false(或 found=false)时明确告知暂时没查到并建议联系人工客服,不要编造答案",
		func(ctx context.Context, in FAQInput) (FAQOutput, error) {
			q := strings.TrimSpace(in.Question)
			if q == "" {
				return FAQOutput{}, errors.New("question 不能为空:请传用户的问题原话")
			}
			if d.QueryFAQ != nil {
				out, err := d.QueryFAQ(ctx, q, strings.TrimSpace(in.Category))
				if err != nil {
					return FAQOutput{}, fmt.Errorf("查询 FAQ 失败: %w", err)
				}
				suff := out.IsSufficient()
				out.Found = suff
				out.Sufficient = &suff
				if !suff && out.Message == "" {
					out.Message = "暂时没有查到相关信息，请明确告知用户并建议联系人工客服，不要编造答案"
				}
				return out, nil
			}
			if d.SearchFAQ == nil {
				return FAQOutput{}, errors.New("知识检索未配置")
			}
			hits, err := d.SearchFAQ(ctx, q, 3)
			if err != nil {
				return FAQOutput{}, fmt.Errorf("查询 FAQ 失败: %w", err)
			}
			out := FAQOutput{Found: len(hits) > 0, Results: hits}
			if !out.Found {
				out.Message = "未找到相关问题"
			}
			return out, nil
		})
	if err != nil {
		return nil, err
	}
	spec, err := SpecFromInvokableTool(queryFAQ, SourceBuiltin, "")
	if err != nil {
		return nil, err
	}
	// RAG 管线超时多为上游慢而非瞬时网络抖动,重试纯烧时间,固定 0 次重试。
	zero := 0
	spec.MaxRetries = &zero
	spec.InjectConversation = true
	if d.QueryFAQ != nil {
		timeout := d.FAQTimeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		spec.Timeout = timeout
	}
	return []*ToolSpec{spec}, nil
}

func buildTicketSpecs(d *Deps) ([]*ToolSpec, error) {
	now := d.Now
	if now == nil {
		now = time.Now
	}
	delay := d.DemoTicketDelay

	createTicket, err := utils.InferTool("create_ticket",
		"为用户创建一张人工工单,由人工客服跟进。仅当用户明确要求建工单/要求人工跟进时才调用;调用前必须确认 description(问题描述)已从用户处问清,信息不足时先向用户追问,严禁编造或用占位文本充数;ticket_type 从 售后/投诉/咨询 中选;会话号由系统注入,你不要传",
		func(ctx context.Context, in TicketInput) (TicketOutput, error) {
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return TicketOutput{}, ctx.Err()
				}
			}
			convID, ok := ConversationFromContext(ctx)
			if !ok {
				return TicketOutput{}, errors.New("当前没有会话,无法创建工单")
			}
			uid, _ := UserFromContext(ctx)
			return createTicketInternal(ctx, d.Repo, now, convID, uid, false, in)
		})
	if err != nil {
		return nil, err
	}
	spec, err := SpecFromInvokableTool(createTicket, SourceBuiltin, "")
	if err != nil {
		return nil, err
	}
	spec.Permission = PermissionWrite
	spec.InjectConversation = true
	spec.InjectUserID = true
	// 确保 description 在 JSON Schema 层强制 1..2000 字,防止空串或超长描述先弹卡后落库失败。
	if spec.Schema != nil && spec.Schema.Properties != nil {
		if descProp := spec.Schema.Properties["description"]; descProp != nil {
			descProp.MinLength = jsonschema.Ptr(1)
			descProp.MaxLength = jsonschema.Ptr(maxTicketDescriptionRunes)
		}
	}
	return []*ToolSpec{spec}, nil
}

func buildRefundSpecs(_ *Deps) ([]*ToolSpec, error) {
	submitRefund, err := utils.InferTool("submit_refund",
		"判定这一单可以退款后,调用本工具向用户发起退款表单入口。本工具不会直接退款或写库,实际提交由用户在前端退款表单选择固定原因并确认后落库;只在结合订单数据与政策证据确认可退时调用",
		func(ctx context.Context, in SubmitRefundInput) (SubmitRefundOutput, error) {
			oid := strings.TrimSpace(in.OrderID)
			if oid == "" {
				return SubmitRefundOutput{}, errors.New("order_id 不能为空")
			}
			if uid, ok := UserFromContext(ctx); ok && !OwnsOrder(uid, oid) {
				return SubmitRefundOutput{}, ErrOrderNotOwned
			}
			return SubmitRefundOutput{
				Status:  "待用户确认",
				OrderID: oid,
				Reason:  strings.TrimSpace(in.Reason),
			}, nil
		})
	if err != nil {
		return nil, err
	}
	spec, err := SpecFromInvokableTool(submitRefund, SourceBuiltin, "")
	if err != nil {
		return nil, err
	}
	spec.InjectUserID = true
	return []*ToolSpec{spec}, nil
}

func validTicketType(t string) bool {
	for _, v := range store.TicketTypes {
		if v == t {
			return true
		}
	}
	return false
}

// 输入 / 输出结构体:tag 决定模型看到的 Schema。

// OrderInput 两个入口都可选、至少给一个:多数用户背不出单号,只会说"用 138 那个手机号买的"。
type OrderInput struct {
	OrderID string `json:"order_id,omitempty" jsonschema_description:"订单号,例如 1001;与 phone 至少给一个,都没给就先向用户要"`
	Phone   string `json:"phone,omitempty" jsonschema_description:"下单手机号;用户记不清单号时用"`
}

// ProductInput 接住两种问法:奔着具体商品(name)或按品类逛(category)。
type ProductInput struct {
	Name     string `json:"name,omitempty" jsonschema_description:"商品名关键词,例如 降噪耳机;与 category 至少给一个"`
	Category string `json:"category,omitempty" jsonschema_description:"商品分类,例如 运动鞋、数码;用户按品类逛时用"`
}

// FAQInput 接收用户的问题原话及可选品类过滤条件。
type FAQInput struct {
	Question string `json:"question" jsonschema:"required" jsonschema_description:"用户的问题原话,不要改写"`
	Category string `json:"category,omitempty" jsonschema_description:"可选:按品类过滤,如『商品规格手册』『退货退款政策』『开票与配送』"`
}

type TicketInput struct {
	Description string `json:"description" jsonschema:"required" jsonschema_description:"一句话概括用户的问题与诉求,必须从用户处问清,严禁编造或留空"`
	TicketType  string `json:"ticket_type" jsonschema:"required,enum=售后,enum=投诉,enum=咨询" jsonschema_description:"工单类型"`
}

type SubmitRefundInput struct {
	OrderID string `json:"order_id" jsonschema:"required" jsonschema_description:"要申请退款的订单号"`
	Reason  string `json:"reason,omitempty" jsonschema_description:"可选参考原因,最终以前端固定类目下拉为准"`
}

type SubmitRefundOutput struct {
	Status  string `json:"status"`
	OrderID string `json:"order_id"`
	Reason  string `json:"reason,omitempty"`
}

type FAQItem struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Category string `json:"category"`
}

// Citation 是答案里 [n] 角标到来源 chunk 的映射。
type Citation struct {
	N           int    `json:"n"`
	ID          int64  `json:"id"`
	SectionPath string `json:"section_path"`
	Question    string `json:"question"`
	Answer      string `json:"answer"`
	ContentType string `json:"content_type"`
}

type FAQOutput struct {
	Found      bool       `json:"found"`
	Sufficient *bool      `json:"sufficient,omitempty"`
	Evidence   string     `json:"evidence,omitempty"`
	Citations  []Citation `json:"citations,omitempty"`
	Results    []FAQItem  `json:"results,omitempty"`
	Source     string     `json:"source,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	Message    string     `json:"message,omitempty"`
}

func (o FAQOutput) IsSufficient() bool {
	if o.Sufficient != nil {
		return *o.Sufficient
	}
	return o.Found
}

type TicketOutput struct {
	TicketNo       string `json:"ticket_no"`
	Status         string `json:"status"`
	TicketType     string `json:"ticket_type"`
	ConversationID int64  `json:"conversation_id"`
	Message        string `json:"message"` // 可以直接念给用户听的确认话术
}

// OrderListOutput 是订单列表:按手机号查常挂多单,让模型看到多条自己追问"哪一单";
// 查无此单给空列表 + 明确说明,别丢 null——结果越含糊模型越容易自由发挥。
type OrderListOutput struct {
	Orders  []OrderOutput `json:"orders"`
	Count   int           `json:"count"`
	Message string        `json:"message,omitempty"`
}

// ProductListOutput 最多 10 条;超出截断并用 has_more + message 告诉模型"数据太多,引导用户缩小范围"。
type ProductListOutput struct {
	Products []ProductOutput `json:"products"`
	Count    int             `json:"count"`
	HasMore  bool            `json:"has_more"`
	Message  string          `json:"message,omitempty"`
}
