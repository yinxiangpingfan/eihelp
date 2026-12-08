package graph

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

type ticketTestClassifier struct {
	intent string
}

func (f ticketTestClassifier) Classify(_ context.Context, _, _ string) IntentResult {
	return IntentResult{Intent: f.intent, Confidence: 0.99}
}

func buildTicketConfirmTestEngine(t *testing.T, fm *fakemodel.Model) (*Engine, *store.Repo, *tools.Registry) {
	t.Helper()
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	reg := tools.NewRegistry()
	fixedNow := func() time.Time { return time.Date(2026, 12, 7, 19, 30, 0, 0, time.Local) }
	if err := tools.RegisterBusiness(reg, &tools.Deps{Repo: repo, Now: fixedNow}); err != nil {
		t.Fatal(err)
	}
	toolEng := tools.NewEngine(tools.EngineConfig{
		DefaultTimeout: 2 * time.Second,
		MCPTimeout:     2 * time.Second,
		MaxRetries:     1,
		RetryBaseDelay: 5 * time.Millisecond,
		Audit:          repo,
	})
	eng, err := Build(context.Background(), Deps{
		PlainModel:      fm,
		ToolModel:       fm,
		ToolBinder:      fm,
		Registry:        reg,
		ToolEngine:      toolEng,
		Classifier:      ticketTestClassifier{intent: IntentHuman},
		Recorder:        repo,
		HistoryLoader:   repo,
		CheckpointStore: repo.CheckpointStore(),
	}, Options{ShopName: "喵喵优选", AgentName: "小易", MaxAgentSteps: 4})
	if err != nil {
		t.Fatal(err)
	}
	return eng, repo, reg
}

func TestTicketConfirmFlow_MissingDescValidatesWithoutInterrupt(t *testing.T) {
	fm := fakemodel.New()
	idx0 := 0
	fm.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call_missing_desc",
			Type:     "function",
			Function: schema.FunctionCall{Name: "create_ticket", Arguments: `{"ticket_type":"售后"}`},
		}},
	})
	fm.AddStreamScript(fakemodel.Chunk{
		Content: "请问您具体遇到了什么问题？补充清楚后我马上为您建工单。",
	})

	eng, repo, _ := buildTicketConfirmTestEngine(t, fm)
	conv, err := repo.CreateConversation(context.Background(), "u-tc1")
	if err != nil {
		t.Fatal(err)
	}
	out, err := eng.Run(context.Background(), &TurnInput{
		ConversationID: conv.ID,
		UserID:         "u-tc1",
		RawQuery:       "帮我建个工单",
		SystemPrompt:   "你是智能客服",
		Messages:       []*schema.Message{schema.SystemMessage("你是智能客服"), schema.UserMessage("帮我建个工单")},
	}, TurnCallbacks{})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out.Interrupt != nil {
		t.Fatalf("missing description must NOT trigger confirm_ticket interrupt, got %+v", out.Interrupt)
	}
	if !strings.Contains(out.Answer, "具体") {
		t.Fatalf("expected follow-up question, got %q", out.Answer)
	}
	audit, err := repo.LatestToolAudit(context.Background(), "create_ticket")
	if err != nil || audit.Status != store.ToolAuditStatusValidationError {
		t.Fatalf("expected audited 校验拦下, got %+v err=%v", audit, err)
	}
}

func TestTicketConfirmFlow_ConfirmCreatesTicketAndCancelAuditsPermissionDenied(t *testing.T) {
	t.Run("confirm_true_writes_ticket", func(t *testing.T) {
		fm := fakemodel.New()
		idx0 := 0
		fm.AddStreamScript(fakemodel.Chunk{
			ToolCalls: []schema.ToolCall{{
				Index:    &idx0,
				ID:       "call_tk_ok",
				Type:     "function",
				Function: schema.FunctionCall{Name: "create_ticket", Arguments: `{"description":"智能猫砂盆漏电跳闸","ticket_type":"售后"}`},
			}},
		})
		fm.AddStreamScript(fakemodel.Chunk{
			Content: "工单已为您创建成功，工单号为 TK20261207001，请保持电话畅通。",
		})

		eng, repo, _ := buildTicketConfirmTestEngine(t, fm)
		conv, _ := repo.CreateConversation(context.Background(), "u-tc-ok")

		out1, err := eng.Run(context.Background(), &TurnInput{
			ConversationID: conv.ID,
			UserID:         "u-tc-ok",
			RawQuery:       "我的智能猫砂盆漏电跳闸了，帮我建个工单",
			SystemPrompt:   "你是智能客服",
			Messages:       []*schema.Message{schema.SystemMessage("你是智能客服"), schema.UserMessage("我的智能猫砂盆漏电跳闸了，帮我建个工单")},
		}, TurnCallbacks{})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if out1.Interrupt == nil || out1.Interrupt.Kind != InterruptKindConfirmTicket || out1.Interrupt.Preview == nil {
			t.Fatalf("expected confirm_ticket interrupt with preview, got %+v", out1.Interrupt)
		}
		if out1.Interrupt.Preview.TicketType != "售后" || out1.Interrupt.Preview.Description != "智能猫砂盆漏电跳闸" {
			t.Fatalf("unexpected preview: %+v", out1.Interrupt.Preview)
		}

		// 中断前 tickets 表必须还是 0 条
		if _, err := repo.GetTicket(context.Background(), "TK20261207001"); err == nil {
			t.Fatal("ticket must not be written before user confirms")
		}

		yes := true
		out2, err := eng.ResumeWithInput(context.Background(), conv.ID, "u-tc-ok", ResumeInput{Confirmed: &yes}, out1.Interrupt.InterruptID, TurnCallbacks{})
		if err != nil {
			t.Fatalf("Resume failed: %v", err)
		}
		if out2.Interrupt != nil || !strings.Contains(out2.Answer, "TK20261207001") {
			t.Fatalf("expected final answer with ticket_no, got %+v", out2)
		}
		saved, err := repo.GetTicket(context.Background(), "TK20261207001")
		if err != nil || saved.Description != "智能猫砂盆漏电跳闸" {
			t.Fatalf("expected saved ticket, got %+v err=%v", saved, err)
		}
		audit, err := repo.LatestToolAudit(context.Background(), "create_ticket")
		if err != nil || audit.Status != store.ToolAuditStatusSuccess || audit.RetryCount != 0 {
			t.Fatalf("expected audited 成功 retry=0, got %+v err=%v", audit, err)
		}
	})

	t.Run("confirm_false_audits_permission_denied", func(t *testing.T) {
		fm := fakemodel.New()
		idx0 := 0
		fm.AddStreamScript(fakemodel.Chunk{
			ToolCalls: []schema.ToolCall{{
				Index:    &idx0,
				ID:       "call_tk_cancel",
				Type:     "function",
				Function: schema.FunctionCall{Name: "create_ticket", Arguments: `{"description":"猫爬架塌了","ticket_type":"售后"}`},
			}},
		})
		fm.AddStreamScript(fakemodel.Chunk{
			Content: "好的，已为您取消本次工单提交，如有需要随时告诉我。",
		})

		eng, repo, _ := buildTicketConfirmTestEngine(t, fm)
		conv, _ := repo.CreateConversation(context.Background(), "u-tc-no")

		out1, err := eng.Run(context.Background(), &TurnInput{
			ConversationID: conv.ID,
			UserID:         "u-tc-no",
			RawQuery:       "帮我建个工单，猫爬架塌了",
			SystemPrompt:   "你是智能客服",
			Messages:       []*schema.Message{schema.SystemMessage("你是智能客服"), schema.UserMessage("帮我建个工单，猫爬架塌了")},
		}, TurnCallbacks{})
		if err != nil || out1.Interrupt == nil || out1.Interrupt.Kind != InterruptKindConfirmTicket {
			t.Fatalf("expected confirm_ticket interrupt, got out=%+v err=%v", out1, err)
		}

		// H3: 形状错配(传 order_id 给 confirm_ticket)直接报 ErrResumeShapeMismatch 且保留原断点
		if _, err := eng.ResumeWithInput(context.Background(), conv.ID, "u-tc-no", ResumeInput{OrderID: "1001"}, out1.Interrupt.InterruptID, TurnCallbacks{}); !errors.Is(err, ErrResumeShapeMismatch) {
			t.Fatalf("want ErrResumeShapeMismatch, got %v", err)
		}

		no := false
		out2, err := eng.ResumeWithInput(context.Background(), conv.ID, "u-tc-no", ResumeInput{Confirmed: &no}, out1.Interrupt.InterruptID, TurnCallbacks{})
		if err != nil {
			t.Fatalf("Resume after shape mismatch failed: %v", err)
		}
		if out2.Interrupt != nil || !strings.Contains(out2.Answer, "取消") {
			t.Fatalf("expected polite cancel reply, got %+v", out2)
		}
		if _, err := repo.GetTicket(context.Background(), "TK20261207001"); err == nil {
			t.Fatal("ticket must NOT be created when cancelled")
		}
		audit, err := repo.LatestToolAudit(context.Background(), "create_ticket")
		if err != nil || audit.Status != store.ToolAuditStatusPermissionDeny {
			t.Fatalf("expected audited 权限拒绝, got %+v err=%v", audit, err)
		}
	})

	t.Run("one_shot_confirm_prevents_duplicate_ticket_on_downstream_error", func(t *testing.T) {
		fm := fakemodel.New()
		idx0 := 0
		fm.AddStreamScript(fakemodel.Chunk{
			ToolCalls: []schema.ToolCall{{
				Index:    &idx0,
				ID:       "call_tk_once",
				Type:     "function",
				Function: schema.FunctionCall{Name: "create_ticket", Arguments: `{"description":"下游报错防重放","ticket_type":"售后"}`},
			}},
		})
		// 建工单成功后,第二轮回复模拟上游 LLM 502 失败
		fm.AddStreamScript(fakemodel.Chunk{Err: errors.New("upstream 502")})

		eng, repo, _ := buildTicketConfirmTestEngine(t, fm)
		conv, _ := repo.CreateConversation(context.Background(), "u-tc-once")

		out1, err := eng.Run(context.Background(), &TurnInput{
			ConversationID: conv.ID,
			UserID:         "u-tc-once",
			RawQuery:       "帮我建个工单，下游报错防重放",
			SystemPrompt:   "你是智能客服",
			Messages:       []*schema.Message{schema.SystemMessage("你是智能客服"), schema.UserMessage("帮我建个工单，下游报错防重放")},
		}, TurnCallbacks{})
		if err != nil || out1.Interrupt == nil {
			t.Fatalf("expected interrupt, got out=%+v err=%v", out1, err)
		}

		yes := true
		if _, err := eng.ResumeWithInput(context.Background(), conv.ID, "u-tc-once", ResumeInput{Confirmed: &yes}, out1.Interrupt.InterruptID, TurnCallbacks{}); err == nil {
			t.Fatal("expected downstream LLM error")
		}
		// 工单 TK20261207001 已落库
		if _, err := repo.GetTicket(context.Background(), "TK20261207001"); err != nil {
			t.Fatalf("expected first ticket persisted: %v", err)
		}
		// 重试同一断点必须返回 ErrNoPendingInterrupt,绝不建第二张工单
		if _, err := eng.ResumeWithInput(context.Background(), conv.ID, "u-tc-once", ResumeInput{Confirmed: &yes}, out1.Interrupt.InterruptID, TurnCallbacks{}); !errors.Is(err, ErrNoPendingInterrupt) {
			t.Fatalf("expected ErrNoPendingInterrupt on replay, got %v", err)
		}
		if _, err := repo.GetTicket(context.Background(), "TK20261207002"); err == nil {
			t.Fatal("duplicate ticket TK20261207002 must NEVER be created")
		}
	})
}
