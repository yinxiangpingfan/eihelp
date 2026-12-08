package session_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/session"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

type stubSummarizer struct {
	delay   time.Duration
	reply   string
	err     error
	calls   atomic.Int32
	lastBg  string
	lastDlg string
}

func (s *stubSummarizer) Summarize(ctx context.Context, background, dialog string) (string, error) {
	s.calls.Add(1)
	s.lastBg = background
	s.lastDlg = dialog
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return s.reply, s.err
}

func TestParseSummaryJSON(t *testing.T) {
	got, err := session.ParseSummaryJSON("```json\n{\"summary\":\"用户查询订单1001物流。\"}\n```")
	if err != nil || got != "用户查询订单1001物流。" {
		t.Fatalf("ParseSummaryJSON failed: got=%q err=%v", got, err)
	}
	if _, err := session.ParseSummaryJSON(`{"summary":"   "}`); err == nil {
		t.Fatal("empty summary must return error")
	}
	if _, err := session.ParseSummaryJSON(`not json`); err == nil {
		t.Fatal("invalid json must return error")
	}
}

func TestContextManager_DegradeAndAsyncSummaryNonBlockingAndDedup(t *testing.T) {
	ctx := context.Background()
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)

	conv, err := repo.CreateConversation(ctx, "u-sum")
	if err != nil {
		t.Fatal(err)
	}

	// 写入 6 轮较长对话，触发层 1 降级 + 层 2 超预算后台摘要
	longReply := strings.Repeat("关于订单1001的详细政策说明", 20) // ~260 tokens
	var fullMsgs []*schema.Message
	for i := 1; i <= 6; i++ {
		u := &store.Message{ConversationID: conv.ID, Role: store.RoleUser, Content: "第" + string(rune('0'+i)) + "轮：订单1001进度如何？"}
		if err := repo.AppendMessage(ctx, u); err != nil {
			t.Fatal(err)
		}
		a := &store.Message{ConversationID: conv.ID, Role: store.RoleAssistant, Content: longReply}
		if err := repo.AppendMessage(ctx, a); err != nil {
			t.Fatal(err)
		}
		fullMsgs = append(fullMsgs,
			session.AttachDBMsgID(schema.UserMessage(u.Content), u.ID),
			schema.AssistantMessage(a.Content, nil),
		)
	}

	sum := &stubSummarizer{
		delay: 120 * time.Millisecond,
		reply: "用户多次询问订单1001物流与政策进度，尚未完结。",
	}
	mgr := session.NewContextManager(repo, sum, session.ContextManagerOptions{
		Budget: session.Budget{
			WindowBudget: 900,
			Layer1Budget: 600,
			Layer2Budget: 120,
			Healthy:      true,
		},
		Layer2:         session.Layer2Options{ReplyMaxChars: 80, ToolMaxChars: 200},
		InjectSegments: 3,
	})

	// 1. SettleTurn 必须立即返回（不阻塞等待 120ms 的后台摘要）
	t0 := time.Now()
	mgr.SettleTurn(ctx, conv.ID, fullMsgs)
	if elapsed := time.Since(t0); elapsed >= 100*time.Millisecond {
		t.Fatalf("SettleTurn blocked caller for %v; summary must be async", elapsed)
	}

	// 2. 正在跑时再次触发同一会话应被防抖忽略，不会并发双起
	mgr.SettleTurn(ctx, conv.ID, fullMsgs)
	mgr.Wait()

	if sum.calls.Load() != 1 {
		t.Fatalf("want exactly 1 summary call due to dedup, got %d", sum.calls.Load())
	}

	// 3. 验证分段表与 conversations 投影/边界已原子落库，且区间包含被降级轮次的客服回复
	updated, err := repo.GetConversation(ctx, conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Layer1FromMsgID == nil || updated.SummaryUptoMsgID == nil {
		t.Fatalf("expected both anchors set, got %+v", updated)
	}
	if *updated.SummaryUptoMsgID != *updated.Layer1FromMsgID {
		t.Fatalf("summary_upto (%d) should catch up to layer1_from (%d)", *updated.SummaryUptoMsgID, *updated.Layer1FromMsgID)
	}
	if updated.Summary == nil || !strings.Contains(*updated.Summary, "订单1001") {
		t.Fatalf("unexpected summary projection: %v", updated.Summary)
	}
	if !strings.Contains(sum.lastDlg, "客服:") {
		t.Fatalf("summary dialog should include assistant replies of degraded turns, got:\n%s", sum.lastDlg)
	}
}

func TestContextManager_EmptyOrFailedSummaryDoesNotAdvanceBoundary(t *testing.T) {
	ctx := context.Background()
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)

	conv, err := repo.CreateConversation(ctx, "u-fail")
	if err != nil {
		t.Fatal(err)
	}
	longReply := strings.Repeat("详细说明文本", 40)
	var fullMsgs []*schema.Message
	for i := 1; i <= 5; i++ {
		u := &store.Message{ConversationID: conv.ID, Role: store.RoleUser, Content: "订单2002第" + string(rune('0'+i)) + "问"}
		if err := repo.AppendMessage(ctx, u); err != nil {
			t.Fatal(err)
		}
		a := &store.Message{ConversationID: conv.ID, Role: store.RoleAssistant, Content: longReply}
		if err := repo.AppendMessage(ctx, a); err != nil {
			t.Fatal(err)
		}
		fullMsgs = append(fullMsgs,
			session.AttachDBMsgID(schema.UserMessage(u.Content), u.ID),
			schema.AssistantMessage(a.Content, nil),
		)
	}

	sum := &stubSummarizer{err: errors.New("upstream timeout")}
	mgr := session.NewContextManager(repo, sum, session.ContextManagerOptions{
		Budget: session.Budget{WindowBudget: 800, Layer1Budget: 500, Layer2Budget: 80, Healthy: true},
	})
	mgr.SettleTurn(ctx, conv.ID, fullMsgs)
	mgr.Wait()

	updated, err := repo.GetConversation(ctx, conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Layer1FromMsgID == nil {
		t.Fatal("layer1 anchor should have moved")
	}
	if updated.SummaryUptoMsgID != nil || updated.Summary != nil {
		t.Fatalf("failed summary must NOT advance summary_upto_msg_id or write empty summary, got %+v", updated)
	}
}
