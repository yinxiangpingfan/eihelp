package tools_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

func TestCreateTicketDirect_SuccessAndValidation(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, err := repo.CreateConversation(ctx, "u-ticket")
	if err != nil {
		t.Fatal(err)
	}
	fixedNow := func() time.Time { return time.Date(2026, 12, 6, 10, 0, 0, 0, time.Local) }

	out, err := tools.CreateTicketDirect(ctx, repo, fixedNow, conv.ID, "u-ticket", tools.TicketInput{
		Description: "快递超时未送达,我要投诉",
		TicketType:  store.TicketTypeComplaint,
	})
	if err != nil {
		t.Fatalf("create ticket: %v", err)
	}
	if out.TicketNo != "TK20261206001" || out.TicketType != store.TicketTypeComplaint || out.ConversationID != conv.ID {
		t.Fatalf("unexpected output: %+v", out)
	}
	saved, err := repo.GetTicket(ctx, out.TicketNo)
	if err != nil {
		t.Fatalf("get saved ticket: %v", err)
	}
	if saved.Description != "快递超时未送达,我要投诉" {
		t.Fatalf("saved description mismatch: %q", saved.Description)
	}
	gotConv, err := repo.GetConversation(ctx, conv.ID)
	if err != nil || gotConv.Status != store.ConversationStatusHandedOff {
		t.Fatalf("want handed-off conversation status, got %+v err=%v", gotConv, err)
	}

	// IDOR 越权校验
	if _, err := tools.CreateTicketDirect(ctx, repo, fixedNow, conv.ID, "other-user", tools.TicketInput{
		Description: "尝试越权建单",
		TicketType:  store.TicketTypeComplaint,
	}); !errors.Is(err, tools.ErrTicketForbidden) {
		t.Fatalf("want ErrTicketForbidden on mismatched user_id, got %v", err)
	}

	// 过长描述拦截
	if _, err := tools.CreateTicketDirect(ctx, repo, fixedNow, conv.ID, "u-ticket", tools.TicketInput{
		Description: strings.Repeat("长", 2001),
		TicketType:  store.TicketTypeComplaint,
	}); !errors.Is(err, tools.ErrInvalidTicketInput) {
		t.Fatalf("want ErrInvalidTicketInput on oversized description, got %v", err)
	}

	if _, err := tools.CreateTicketDirect(ctx, repo, fixedNow, conv.ID, "u-ticket", tools.TicketInput{
		Description: "   ",
		TicketType:  store.TicketTypeComplaint,
	}); !errors.Is(err, tools.ErrInvalidTicketInput) {
		t.Fatalf("want ErrInvalidTicketInput on empty description, got %v", err)
	}
	if _, err := tools.CreateTicketDirect(ctx, repo, fixedNow, conv.ID, "u-ticket", tools.TicketInput{
		Description: "有效描述",
		TicketType:  "无效类型",
	}); !errors.Is(err, tools.ErrInvalidTicketInput) {
		t.Fatalf("want ErrInvalidTicketInput on bad type, got %v", err)
	}
	if _, err := tools.CreateTicketDirect(ctx, repo, fixedNow, 999999, "u-ticket", tools.TicketInput{
		Description: "有效描述",
		TicketType:  store.TicketTypeAfterSale,
	}); !errors.Is(err, tools.ErrTicketConvNotFound) {
		t.Fatalf("want ErrTicketConvNotFound, got %v", err)
	}
}

func TestCreateRefundDirect_SuccessAndValidation(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, err := repo.CreateConversation(ctx, "u-refund")
	if err != nil {
		t.Fatal(err)
	}
	fixedNow := func() time.Time { return time.Date(2026, 12, 7, 10, 0, 0, 0, time.Local) }

	out, err := tools.CreateRefundDirect(ctx, repo, fixedNow, conv.ID, "u-refund", tools.RefundInput{
		OrderID: "1001",
		Reason:  "七天无理由",
	})
	if err != nil {
		t.Fatalf("create refund: %v", err)
	}
	if out.TicketNo != "TK20261207001" || out.TicketType != store.TicketTypeRefund || out.Status != "退款申请已提交" {
		t.Fatalf("unexpected refund output: %+v", out)
	}
	saved, err := repo.GetTicket(ctx, out.TicketNo)
	if err != nil {
		t.Fatalf("get saved refund ticket: %v", err)
	}
	if saved.TicketType != store.TicketTypeRefund || !strings.Contains(saved.Description, "1001") || !strings.Contains(saved.Description, "七天无理由") {
		t.Fatalf("unexpected saved refund row: %+v", saved)
	}

	// 非法原因拦截
	if _, err := tools.CreateRefundDirect(ctx, repo, fixedNow, conv.ID, "u-refund", tools.RefundInput{
		OrderID: "1001",
		Reason:  "随便写的原因",
	}); !errors.Is(err, tools.ErrInvalidTicketInput) {
		t.Fatalf("want ErrInvalidTicketInput on bad reason, got %v", err)
	}

	// 会话归属校验
	if _, err := tools.CreateRefundDirect(ctx, repo, fixedNow, conv.ID, "other-user", tools.RefundInput{
		OrderID: "1001",
		Reason:  "质量问题",
	}); !errors.Is(err, tools.ErrTicketForbidden) {
		t.Fatalf("want ErrTicketForbidden on mismatched user_id, got %v", err)
	}

	// 订单归属校验
	unowned := "9999"
	if tools.OwnsOrder("u-refund", unowned) {
		unowned = "9998"
	}
	if _, err := tools.CreateRefundDirect(ctx, repo, fixedNow, conv.ID, "u-refund", tools.RefundInput{
		OrderID: unowned,
		Reason:  "质量问题",
	}); !errors.Is(err, tools.ErrOrderNotOwned) {
		t.Fatalf("want ErrOrderNotOwned on unowned order %s, got %v", unowned, err)
	}
}
