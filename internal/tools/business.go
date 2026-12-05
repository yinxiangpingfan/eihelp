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
		"按订单号查询订单的状态、金额、商品明细和下单时间。用户问订单进度、订单状态、买了什么、花了多少钱、什么时候下的单时调用",
		func(ctx context.Context, in OrderInput) (OrderOutput, error) {
			if strings.TrimSpace(in.OrderID) == "" {
				return OrderOutput{}, errors.New("order_id 不能为空")
			}
			return newMock("order:" + in.OrderID).order(in.OrderID), nil
		})
	if err != nil {
		return err
	}

	queryProduct, err := utils.InferTool("query_product",
		"按商品名查询商品的价格、库存、规格和评分。用户问某个商品多少钱、有没有货、什么规格时调用",
		func(ctx context.Context, in ProductInput) (ProductOutput, error) {
			if strings.TrimSpace(in.ProductName) == "" {
				return ProductOutput{}, errors.New("product_name 不能为空")
			}
			return newMock("product:" + in.ProductName).product(in.ProductName), nil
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
		"按关键词检索常见问题(退换货、运费、发票、发货时效等平台政策)。用户问平台规则、政策、怎么操作时调用;查不到就如实说没查到,不要编造",
		func(ctx context.Context, in FAQInput) (FAQOutput, error) {
			kw := strings.TrimSpace(in.Keyword)
			if kw == "" {
				return FAQOutput{}, errors.New("keyword 不能为空")
			}
			hits, err := d.Repo.SearchFAQ(ctx, kw, 3)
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
		"为用户创建一张人工工单,由人工客服跟进。只有在用户明确要求转人工 / 找人处理 / 投诉,或问题超出自助能力时才调用;description 用一句话概括用户的问题与诉求",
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
			return TicketOutput{TicketNo: ticketNo, Status: store.TicketStatusPending, TicketType: in.TicketType, ConversationID: convID}, nil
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

type OrderInput struct {
	OrderID string `json:"order_id" jsonschema:"required" jsonschema_description:"订单号,例如 1001"`
}

type ProductInput struct {
	ProductName string `json:"product_name" jsonschema:"required" jsonschema_description:"商品名或关键词,例如 蓝牙耳机"`
}

type FAQInput struct {
	Keyword string `json:"keyword" jsonschema:"required" jsonschema_description:"检索关键词,尽量用书面语,例如 退货政策、运费"`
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
}
