package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"gorm.io/gorm"
)

// 外部测试包避免与 storetest 的 import 环;下面把用到的名字拉近,让用例正文保持干净。
type (
	Conversation = store.Conversation
	Message      = store.Message
	FAQ          = store.FAQ
	Ticket       = store.Ticket
)

const (
	ConversationStatusOpen      = store.ConversationStatusOpen
	ConversationStatusHandedOff = store.ConversationStatusHandedOff
	RoleUser                    = store.RoleUser
	RoleAssistant               = store.RoleAssistant
	RoleTool                    = store.RoleTool
	TicketTypeAfterSale         = store.TicketTypeAfterSale
	TicketTypeComplaint         = store.TicketTypeComplaint
	TicketStatusPending         = store.TicketStatusPending
)

var (
	NewRepo     = store.NewRepo
	ErrNotFound = store.ErrNotFound
)

// runRepoTests 是 repository 的全部用例:sqlite 内存库跑单测,-tags mysql 时对 Docker MySQL 再跑一遍同一套。
func runRepoTests(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	r := NewRepo(db)

	t.Run("conversation create get status", func(t *testing.T) {
		c, err := r.CreateConversation(ctx, "u-1")
		if err != nil || c.ID == 0 || c.Status != ConversationStatusOpen || c.UserID != "u-1" {
			t.Fatalf("create: %+v %v", c, err)
		}
		got, err := r.GetConversation(ctx, c.ID)
		if err != nil || got.UserID != "u-1" {
			t.Fatalf("get: %+v %v", got, err)
		}
		if err := r.SetConversationStatus(ctx, c.ID, ConversationStatusHandedOff); err != nil {
			t.Fatal(err)
		}
		got, _ = r.GetConversation(ctx, c.ID)
		if got.Status != ConversationStatusHandedOff {
			t.Fatalf("status = %q", got.Status)
		}
		_, err = r.GetConversation(ctx, 999999)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing conversation: err = %v, want ErrNotFound", err)
		}
	})

	t.Run("messages append list replayable", func(t *testing.T) {
		c, _ := r.CreateConversation(ctx, "u-2")
		tc := `[{"id":"call_1","name":"query_order","arguments":"{}"}]`
		err := r.AppendMessage(ctx, &Message{ConversationID: c.ID, Role: RoleUser, Content: "1001 到哪了"})
		if err != nil {
			t.Fatal(err)
		}
		_ = r.AppendMessage(ctx, &Message{ConversationID: c.ID, Role: RoleAssistant, Content: "我帮您查一下", ToolCalls: &tc})
		_ = r.AppendMessage(ctx, &Message{ConversationID: c.ID, Role: RoleTool, Content: `{"status":"运输中"}`, ToolCallID: "call_1"})
		_ = r.AppendMessage(ctx, &Message{ConversationID: c.ID, Role: RoleAssistant, Content: "您的订单在运输中"})
		_ = r.AppendMessage(ctx, &Message{ConversationID: c.ID, Role: RoleUser, Content: "谢谢"})

		all, err := r.ListMessages(ctx, c.ID, 100)
		if err != nil || len(all) != 5 {
			t.Fatalf("list: %d %v", len(all), err)
		}
		for i := 1; i < len(all); i++ {
			if all[i].ID <= all[i-1].ID {
				t.Fatalf("ListMessages must be ascending by id: %v", all)
			}
		}
		// MySQL 的 JSON 列会规范化空格(如 `"id": "x"`),不能比字符串,按 JSON 语义比
		if all[1].ToolCalls == nil || !sameJSON(t, *all[1].ToolCalls, tc) || all[2].ToolCallID != "call_1" {
			t.Fatalf("tool_calls / tool_call_id not round-tripped: %+v %+v", all[1], all[2])
		}

		last3, _ := r.ListMessages(ctx, c.ID, 3)
		if len(last3) != 3 || last3[0].Role != RoleTool {
			t.Fatalf("limit must keep the newest N in asc order: %+v", last3)
		}

		replay, err := r.ListReplayable(ctx, c.ID, 100)
		if err != nil {
			t.Fatal(err)
		}
		var joined string
		for _, m := range replay {
			joined += m.Role + ":" + m.Content + "\n"
		}
		want := "user:1001 到哪了\nassistant:您的订单在运输中\nuser:谢谢\n"
		if joined != want {
			t.Fatalf("replayable must drop tool rows and assistant rows with tool_calls:\n got %q\nwant %q", joined, want)
		}
	})

	t.Run("faq like search", func(t *testing.T) {
		for _, f := range []*FAQ{
			{Question: "退货政策", Answer: "支持 7 天无理由退货", Category: "售后"},
			{Question: "运费怎么算", Answer: "满 99 包邮,未满 10 元", Category: "物流"},
			{Question: "发货时效", Answer: "48 小时内发货", Category: "物流"},
		} {
			if err := r.CreateFAQ(ctx, f); err != nil {
				t.Fatal(err)
			}
		}
		hit, err := r.SearchFAQ(ctx, "退货", 3)
		if err != nil || len(hit) != 1 || hit[0].Question != "退货政策" {
			t.Fatalf("hit: %+v %v", hit, err)
		}
		byAnswer, _ := r.SearchFAQ(ctx, "包邮", 3)
		if len(byAnswer) != 1 || byAnswer[0].Question != "运费怎么算" {
			t.Fatalf("answer LIKE should hit too: %+v", byAnswer)
		}
		miss, _ := r.SearchFAQ(ctx, "邮费", 3)
		if len(miss) != 0 {
			t.Fatalf("\"邮费\" must not match \"运费怎么算\"(验收 3 的预期漏召回): %+v", miss)
		}
		many, _ := r.SearchFAQ(ctx, "物流", 3)
		if len(many) != 0 { // category 不参与 LIKE
			t.Fatalf("category must not be searched: %+v", many)
		}
		// 逐级放宽:问题原话整句没命中时,按词段、再按两字切分
		_ = r.CreateFAQ(ctx, &FAQ{Question: "发票如何开具", Answer: "在订单页申请开票", Category: "账务"})
		whole, _ := r.SearchFAQ(ctx, "退货政策是什么", 3)
		if len(whole) != 1 || whole[0].Question != "退货政策" {
			t.Fatalf("question should hit via relaxation: %+v", whole)
		}
		segs, _ := r.SearchFAQ(ctx, "运费 怎么算", 3) // 整句没命中(多了空格),按词段 OR 命中
		if len(segs) != 1 || segs[0].Question != "运费怎么算" {
			t.Fatalf("segment level should hit 运费怎么算: %+v", segs)
		}
		bigram, _ := r.SearchFAQ(ctx, "发票怎么开", 3)
		if len(bigram) != 1 || bigram[0].Question != "发票如何开具" {
			t.Fatalf("bigram level should hit only 发票如何开具 (stopword 怎么 must not match 运费怎么算): %+v", bigram)
		}
		// 真正的同义漏召回在每一级都漏:"邮费" 永远碰不到 "运费怎么算"
		for _, q := range []string{"邮费", "邮费是多少"} {
			if miss, _ := r.SearchFAQ(ctx, q, 3); len(miss) != 0 {
				t.Fatalf("%q must stay a miss: %+v", q, miss)
			}
		}
		if blank, _ := r.SearchFAQ(ctx, "  ", 3); blank != nil {
			t.Fatalf("blank question: %+v", blank)
		}
	})

	t.Run("tickets create get count", func(t *testing.T) {
		c, _ := r.CreateConversation(ctx, "u-3")
		tk := &Ticket{TicketNo: "TK20261203001", ConversationID: c.ID, Description: "耳机单只无声", TicketType: TicketTypeAfterSale}
		if err := r.CreateTicket(ctx, tk); err != nil {
			t.Fatal(err)
		}
		if tk.Status != TicketStatusPending || tk.CreatedAt.IsZero() {
			t.Fatalf("defaults not applied: %+v", tk)
		}
		got, err := r.GetTicket(ctx, "TK20261203001")
		if err != nil || got.ConversationID != c.ID || got.TicketType != TicketTypeAfterSale {
			t.Fatalf("get: %+v %v", got, err)
		}
		n, err := r.CountTicketsSince(ctx, time.Now().Add(-time.Hour))
		if err != nil || n != 1 {
			t.Fatalf("count since: %d %v", n, err)
		}
		if err := r.CreateTicket(ctx, &Ticket{TicketNo: "TK20261203001", ConversationID: c.ID, Description: "dup", TicketType: TicketTypeComplaint}); err == nil {
			t.Fatal("duplicate ticket_no must fail (primary key)")
		}
	})
}

func TestRepo_SQLite(t *testing.T) {
	runRepoTests(t, storetest.NewDB(t))
}

func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var va, vb any
	if json.Unmarshal([]byte(a), &va) != nil || json.Unmarshal([]byte(b), &vb) != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}
