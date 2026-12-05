package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// Deps 是业务工具的依赖:仓库和一个可注入的时钟(测试定工单流水号用)。
type Deps struct {
	Repo *store.Repo
	Now  func() time.Time
}

// RegisterBusiness 登记五个业务工具。描述是给模型看的"什么时候调我",要写清触发场景;
// 参数 struct 上的 tag 决定模型看到的 JSON Schema(required / description / enum)。
func RegisterBusiness(reg *Registry, d *Deps) error {
	now := d.Now
	if now == nil {
		now = time.Now
	}
	read := Policy{Retry: 1}
	write := Policy{Write: true}

	queryOrder, err := utils.InferTool("query_order",
		"按订单号或下单手机号查询订单列表(状态、金额、商品明细、下单时间)。用户问订单进度、订单状态、买了什么、花了多少钱、什么时候下的单,或只报得出手机号时调用。两个参数至少给一个;返回多条时请和用户确认是哪一单;返回空列表就如实说没查到,不要编",
		func(ctx context.Context, in OrderInput) (OrderListOutput, error) {
			orderID, phone := strings.TrimSpace(in.OrderID), strings.TrimSpace(in.Phone)
			if orderID == "" && phone == "" {
				return OrderListOutput{}, errors.New("order_id 与 phone 至少给一个:都没有就先向用户要")
			}
			return orders(orderID, phone), nil
		})
	if err != nil {
		return err
	}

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
		return err
	}

	queryLogistics, err := utils.InferTool("query_logistics",
		"按订单号查询物流:快递公司、运单号、当前状态、当前位置、预计送达和运输时间线。用户问快递到哪了、什么时候到、谁在送时调用",
		func(ctx context.Context, in OrderInput) (LogisticsOutput, error) {
			if strings.TrimSpace(in.OrderID) == "" {
				return LogisticsOutput{}, errors.New("order_id 不能为空")
			}
			return newMock("logistics:" + in.OrderID).logistics(in.OrderID), nil
		})
	if err != nil {
		return err
	}

	queryFAQ, err := utils.InferTool("query_faq",
		"检索平台政策与常见问题(退换货、运费、发票、发货时效、优惠券等)。用户问平台规则、政策、怎么操作时调用;question 传用户的原话,不要改写关键词(工具内部会自己抽关键词逐级放宽);found 为 false 就如实说没查到并建议人工客服,不要编政策",
		func(ctx context.Context, in FAQInput) (FAQOutput, error) {
			q := strings.TrimSpace(in.Question)
			if q == "" {
				return FAQOutput{}, errors.New("question 不能为空:请传用户的问题原话")
			}
			hits, err := d.Repo.SearchFAQ(ctx, q, 3)
			if err != nil {
				return FAQOutput{}, fmt.Errorf("查询 FAQ 失败: %w", err)
			}
			out := FAQOutput{Found: len(hits) > 0}
			for _, h := range hits {
				out.Results = append(out.Results, FAQItem{Question: h.Question, Answer: h.Answer, Category: h.Category})
			}
			if !out.Found {
				out.Message = "未找到相关问题"
			}
			return out, nil
		})
	if err != nil {
		return err
	}

	createTicket, err := utils.InferTool("create_ticket",
		"为用户创建一张人工工单,由人工客服跟进——搞不定就体面交接,不要死扛硬答。只有在用户明确要求转人工 / 找人处理 / 投诉,或问题超出自助能力、反复查不到时才调用;description 用一句话概括用户的问题与诉求;创建后把 message 原话告诉用户",
		func(ctx context.Context, in TicketInput) (TicketOutput, error) {
			desc := strings.TrimSpace(in.Description)
			if desc == "" {
				return TicketOutput{}, errors.New("description 不能为空")
			}
			if !validTicketType(in.TicketType) {
				return TicketOutput{}, fmt.Errorf("ticket_type 必须是 %s 之一", strings.Join(store.TicketTypes, " / "))
			}
			convID, ok := ConversationFromContext(ctx)
			if !ok {
				return TicketOutput{}, errors.New("当前没有会话,无法创建工单")
			}
			t := now()
			n, err := d.Repo.CountTicketsSince(ctx, time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location()))
			if err != nil {
				return TicketOutput{}, fmt.Errorf("生成工单号失败: %w", err)
			}
			ticketNo := fmt.Sprintf("TK%s%03d", t.Format("20060102"), n+1)
			if err := d.Repo.CreateTicket(ctx, &store.Ticket{
				TicketNo:       ticketNo,
				ConversationID: convID,
				Description:    desc,
				TicketType:     in.TicketType,
			}); err != nil {
				return TicketOutput{}, fmt.Errorf("写入工单失败: %w", err)
			}
			if err := d.Repo.SetConversationStatus(ctx, convID, store.ConversationStatusHandedOff); err != nil {
				return TicketOutput{}, fmt.Errorf("更新会话状态失败: %w", err)
			}
			return TicketOutput{
				TicketNo: ticketNo, Status: store.TicketStatusPending, TicketType: in.TicketType, ConversationID: convID,
				Message: fmt.Sprintf("已为您创建工单 %s(%s,%s),人工客服会尽快联系您,请保持电话畅通。", ticketNo, in.TicketType, store.TicketStatusPending),
			}, nil
		})
	if err != nil {
		return err
	}

	for _, r := range []struct {
		name string
		reg  func() error
	}{
		{"query_order", func() error { return reg.Register(queryOrder, read) }},
		{"query_product", func() error { return reg.Register(queryProduct, read) }},
		{"query_logistics", func() error { return reg.Register(queryLogistics, read) }},
		{"query_faq", func() error { return reg.Register(queryFAQ, read) }},
		{"create_ticket", func() error { return reg.Register(createTicket, write) }},
	} {
		if err := r.reg(); err != nil {
			return fmt.Errorf("注册 %s: %w", r.name, err)
		}
	}
	return nil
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
// 可选靠 json tag 的 omitempty 表达——eino 的 Schema 推导把没有 omitempty 的字段一律标 required。
type OrderInput struct {
	OrderID string `json:"order_id,omitempty" jsonschema_description:"订单号,例如 1001;与 phone 至少给一个,都没给就先向用户要"`
	Phone   string `json:"phone,omitempty" jsonschema_description:"下单手机号;用户记不清单号时用"`
}

// ProductInput 接住两种问法:奔着具体商品(name)或按品类逛(category)。
type ProductInput struct {
	Name     string `json:"name,omitempty" jsonschema_description:"商品名关键词,例如 降噪耳机;与 category 至少给一个"`
	Category string `json:"category,omitempty" jsonschema_description:"商品分类,例如 运动鞋、数码;用户按品类逛时用"`
}

// FAQInput 只收用户的问题原话,关键词由工具内部抽取。
type FAQInput struct {
	Question string `json:"question" jsonschema:"required" jsonschema_description:"用户的问题原话,不要改写"`
}

type TicketInput struct {
	Description string `json:"description" jsonschema:"required" jsonschema_description:"一句话概括用户的问题与诉求"`
	TicketType  string `json:"ticket_type" jsonschema:"required,enum=售后,enum=投诉,enum=咨询" jsonschema_description:"工单类型"`
}

type FAQItem struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Category string `json:"category"`
}

type FAQOutput struct {
	Found   bool      `json:"found"`
	Results []FAQItem `json:"results,omitempty"`
	Message string    `json:"message,omitempty"`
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
