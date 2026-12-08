package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const maxTicketDescriptionRunes = 2000

var (
	ErrInvalidTicketInput = errors.New("工单参数不合法")
	ErrTicketConvNotFound = errors.New("会话不存在,无法创建工单")
	ErrTicketForbidden    = errors.New("无权操作该会话")
	ErrOrderNotOwned      = errors.New("订单不属于当前用户或不存在")
)

// RefundReasons 是退款表单的固定 5 类原因枚举(对齐 MewHelp,前端下拉与后端校验共用)。
var RefundReasons = []string{"七天无理由", "质量问题", "发错货", "不想要了", "其他"}

// RefundInput 是退款表单提交的入参。
type RefundInput struct {
	OrderID string `json:"order_id"`
	Reason  string `json:"reason"`
}

// RefundOutput 是退款单提交的返回结果。
type RefundOutput struct {
	TicketNo       string `json:"ticket_no"`
	Status         string `json:"status"`
	TicketType     string `json:"ticket_type"`
	ConversationID int64  `json:"conversation_id"`
	OrderID        string `json:"order_id"`
	Reason         string `json:"reason"`
	Message        string `json:"message"`
}

// CreateTicketDirect 是 POST /api/actions/create-ticket 的显式建单入口(fail-closed: 强制要求非空 expectedUserID 校验会话归属,
// 杜绝空白 user_id 绕过 IDOR 检查)。
func CreateTicketDirect(ctx context.Context, repo *store.Repo, now func() time.Time, convID int64, expectedUserID string, in TicketInput) (TicketOutput, error) {
	return createTicketInternal(ctx, repo, now, convID, expectedUserID, true, in)
}

func createTicketInternal(ctx context.Context, repo *store.Repo, now func() time.Time, convID int64, expectedUserID string, requireOwner bool, in TicketInput) (TicketOutput, error) {
	if repo == nil {
		return TicketOutput{}, errors.New("工单存储未初始化")
	}
	if convID <= 0 {
		return TicketOutput{}, fmt.Errorf("%w: conversation_id 必须为正整数", ErrInvalidTicketInput)
	}
	uid := strings.TrimSpace(expectedUserID)
	if requireOwner && uid == "" {
		return TicketOutput{}, fmt.Errorf("%w: user_id 不能为空", ErrInvalidTicketInput)
	}
	desc := strings.TrimSpace(in.Description)
	if desc == "" {
		return TicketOutput{}, fmt.Errorf("%w: description 不能为空", ErrInvalidTicketInput)
	}
	if utf8.RuneCountInString(desc) > maxTicketDescriptionRunes {
		return TicketOutput{}, fmt.Errorf("%w: description 不能超过 %d 字", ErrInvalidTicketInput, maxTicketDescriptionRunes)
	}
	if !validTicketType(in.TicketType) {
		return TicketOutput{}, fmt.Errorf("%w: ticket_type 必须是 %s 之一", ErrInvalidTicketInput, strings.Join(store.TicketTypes, " / "))
	}
	conv, err := repo.GetConversation(ctx, convID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return TicketOutput{}, ErrTicketConvNotFound
		}
		return TicketOutput{}, fmt.Errorf("%w: 校验会话失败: %w", store.ErrDB, err)
	}
	if uid != "" && strings.TrimSpace(conv.UserID) != uid {
		return TicketOutput{}, ErrTicketForbidden
	}
	if now == nil {
		now = time.Now
	}
	created, err := repo.CreateTicketAtomic(ctx, convID, desc, in.TicketType, now().Format("20060102"))
	if err != nil {
		return TicketOutput{}, fmt.Errorf("%w: 写入工单失败: %w", store.ErrDB, err)
	}
	return TicketOutput{
		TicketNo:       created.TicketNo,
		Status:         created.Status,
		TicketType:     created.TicketType,
		ConversationID: created.ConversationID,
		Message:        fmt.Sprintf("已为您创建工单 %s(%s,%s),人工客服会尽快联系您,请保持电话畅通。", created.TicketNo, created.TicketType, created.Status),
	}, nil
}

// CreateRefundDirect 是 POST /api/actions/create-refund 的领域落库实现:
// 校验会话归属(user_id)、订单归属(OwnsOrder)以及固定 5 类退款原因枚举,
// 复用 CreateTicketAtomic 写入 tickets 表(ticket_type='退款')。
func CreateRefundDirect(ctx context.Context, repo *store.Repo, now func() time.Time, convID int64, userID string, in RefundInput) (RefundOutput, error) {
	if repo == nil {
		return RefundOutput{}, errors.New("工单存储未初始化")
	}
	if convID <= 0 {
		return RefundOutput{}, fmt.Errorf("%w: conversation_id 必须为正整数", ErrInvalidTicketInput)
	}
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return RefundOutput{}, fmt.Errorf("%w: user_id 不能为空", ErrInvalidTicketInput)
	}
	orderID := strings.TrimSpace(in.OrderID)
	if orderID == "" {
		return RefundOutput{}, fmt.Errorf("%w: order_id 不能为空", ErrInvalidTicketInput)
	}
	reason := strings.TrimSpace(in.Reason)
	if !slices.Contains(RefundReasons, reason) {
		return RefundOutput{}, fmt.Errorf("%w: reason 必须是 %s 之一", ErrInvalidTicketInput, strings.Join(RefundReasons, " / "))
	}
	conv, err := repo.GetConversation(ctx, convID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return RefundOutput{}, ErrTicketConvNotFound
		}
		return RefundOutput{}, fmt.Errorf("%w: 校验会话失败: %w", store.ErrDB, err)
	}
	if strings.TrimSpace(conv.UserID) != uid {
		return RefundOutput{}, ErrTicketForbidden
	}
	if !OwnsOrder(uid, orderID) {
		return RefundOutput{}, ErrOrderNotOwned
	}
	if snap := OrderSnapshot(orderID); snap.Status == "已取消" {
		return RefundOutput{}, fmt.Errorf("%w: 订单 %s 已取消,无法提交退款申请", ErrInvalidTicketInput, orderID)
	}
	if now == nil {
		now = time.Now
	}
	desc := fmt.Sprintf("退款申请 订单号=%s 原因=%s", orderID, reason)
	created, err := repo.CreateTicketAtomic(ctx, convID, desc, store.TicketTypeRefund, now().Format("20060102"))
	if err != nil {
		return RefundOutput{}, fmt.Errorf("%w: 写入退款工单失败: %w", store.ErrDB, err)
	}
	return RefundOutput{
		TicketNo:       created.TicketNo,
		Status:         "退款申请已提交",
		TicketType:     created.TicketType,
		ConversationID: created.ConversationID,
		OrderID:        orderID,
		Reason:         reason,
		Message:        fmt.Sprintf("已为您提交订单 %s 的退款申请(工单号 %s,原因:%s),审核结果以平台售后规则为准。", orderID, created.TicketNo, reason),
	}, nil
}
