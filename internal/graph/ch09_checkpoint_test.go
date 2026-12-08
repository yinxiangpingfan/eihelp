package graph

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

type stubStrongKnowledge struct{}

func (stubStrongKnowledge) Query(_ context.Context, _ string, _ string, _ *int64) (kb.FAQPipelineResult, error) {
	return kb.FAQPipelineResult{
		Sufficient:         true,
		Evidence:           "[1] 猫爬架安装: 附带说明书与六角扳手",
		Citations:          []kb.Citation{{N: 1, ID: 10, SectionPath: "商品/猫爬架", Question: "猫爬架安装", Answer: "附带说明书与六角扳手"}},
		EvidenceConfidence: 0.78,
		ConfidenceSignals:  kb.ConfidenceSignals{Top1Score: 0.91, ValidCount: 2, Margin: 0.41, KeyClauseHit: false},
		RetrievedSnapshot:  []kb.ChunkSnapshot{{Question: "猫爬架安装", Answer: "附带说明书与六角扳手", RerankScore: 0.91, SectionPath: "商品/猫爬架"}},
		Searched:           true,
	}, nil
}

// TestKnowledgeRoute_ConfidenceSignalsCheckpointRoundTrip 回归验证 H1:
// retrieve_knowledge 写入 kb.ConfidenceSignals 与 kb.ChunkSnapshot 后,
// 同轮在 agent_tools 触发 StatefulInterrupt 并通过 ResumeWithInput 续跑时 Eino 断点序列化不报错。
func TestKnowledgeRoute_ConfidenceSignalsCheckpointRoundTrip(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	ctx := context.Background()
	conv, err := repo.CreateConversation(ctx, "u-h1")
	if err != nil {
		t.Fatal(err)
	}

	reg := tools.NewRegistry()
	if err := tools.RegisterBusiness(reg, &tools.Deps{Repo: repo, Now: time.Now}); err != nil {
		t.Fatal(err)
	}
	te := tools.NewEngine(tools.EngineConfig{DefaultTimeout: 3 * time.Second, Audit: repo})

	fm := fakemodel.New()
	idx0 := 0
	// Step 1: 知识路过闸进入 main_agent 后调用 create_ticket 触发 StatefulInterrupt
	fm.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call-h1",
			Type:     "function",
			Function: schema.FunctionCall{Name: "create_ticket", Arguments: `{"ticket_type":"售后","description":"猫爬架零件缺失需要补发"}`},
		}},
	})
	// Step 2: 确认建单后模型基于工具返回生成最终答复
	fm.AddStreamScript(fakemodel.Chunk{
		Content: "已为您登记售后工单，专员会尽快联系补发零件。",
	})

	engine, err := Build(ctx, Deps{
		PlainModel:      fm,
		ToolModel:       fm,
		ToolBinder:      fm,
		Registry:        reg,
		ToolEngine:      te,
		Classifier:      ticketTestClassifier{intent: IntentProduct},
		Knowledge:       stubStrongKnowledge{},
		Recorder:        repo,
		HistoryLoader:   repo,
		CheckpointStore: repo.CheckpointStore(),
	}, Options{MaxAgentSteps: 4})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	out1, err := engine.Run(ctx, &TurnInput{
		ConversationID: conv.ID,
		UserID:         "u-h1",
		RawQuery:       "猫爬架少了一颗螺丝，帮我建个售后工单",
		SystemPrompt:   "你是客服",
	}, TurnCallbacks{})
	if err != nil {
		t.Fatalf("Run failed (H1 serialization regression?): %v", err)
	}
	if out1.Interrupt == nil || out1.Interrupt.Kind != InterruptKindConfirmTicket {
		t.Fatalf("want confirm_ticket interrupt, got %+v", out1)
	}

	yes := true
	out2, err := engine.ResumeWithInput(ctx, conv.ID, "u-h1", ResumeInput{Confirmed: &yes}, out1.Interrupt.InterruptID, TurnCallbacks{})
	if err != nil {
		t.Fatalf("ResumeWithInput failed: %v", err)
	}
	if !strings.Contains(out2.Answer, "工单") {
		t.Fatalf("unexpected resumed answer: %q", out2.Answer)
	}
	_ = schema.Assistant
}
