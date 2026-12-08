package graph_test

import (
	"context"
	"testing"

	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

type smokeState struct {
	UserID   string
	OrderID  string
	StepLog  []string
}

type smokeInterruptInfo struct {
	Kind   string
	Orders []string
}

type smokeInterruptLocalState struct {
	Attempts int
}

func init() {
	schema.RegisterName[*smokeState]("eihelp_ch06_smoke_state_v1")
	schema.RegisterName[*smokeInterruptInfo]("eihelp_ch06_smoke_interrupt_info_v1")
	schema.RegisterName[*smokeInterruptLocalState]("eihelp_ch06_smoke_interrupt_local_v1")
}

// TestEinoInterruptResumeSmoke 是 ch06 的框架红线冒烟(类比 MewHelp smoke_interrupt.py):
// 零模型调用,使用真实 SQLite CheckpointStore 钉死 Eino v0.9.23 的 4 项行为:
//  1. 节点返回 StatefulInterrupt 后,Invoke 返回中断错,ExtractInterruptInfo 可提取 InterruptContexts[0].ID/Info;
//  2. ResumeWithData(ctx, interruptID, value) + WithCheckPointID 可从断点重跑该节点,并恢复 LocalState;
//  3. 续跑回填非法值时节点可再次 StatefulInterrupt(重中断循环),直到回填合法值才继续往下游跑;
//  4. 带 WithForceNewRun() 发起新轮时忽略旧中断检查点,从 START 全新执行。
func TestEinoInterruptResumeSmoke(t *testing.T) {
	ctx := context.Background()
	cpStore := store.NewCheckpointStore(storetest.NewDB(t))

	g := compose.NewGraph[string, string](
		compose.WithGenLocalState(func(_ context.Context) *smokeState {
			return &smokeState{}
		}),
	)

	if err := g.AddLambdaNode("prep", compose.InvokableLambda(func(ctx context.Context, uid string) (string, error) {
		if err := compose.ProcessState[*smokeState](ctx, func(_ context.Context, s *smokeState) error {
			s.UserID = uid
			s.StepLog = append(s.StepLog, "prep")
			return nil
		}); err != nil {
			return "", err
		}
		return uid, nil
	})); err != nil {
		t.Fatalf("add prep: %v", err)
	}

	if err := g.AddLambdaNode("pick_order", compose.InvokableLambda(func(ctx context.Context, _ string) (string, error) {
		wasInterrupted, hasState, local := compose.GetInterruptState[*smokeInterruptLocalState](ctx)
		attempts := 0
		if wasInterrupted && hasState && local != nil {
			attempts = local.Attempts
		}
		isResume, hasData, chosen := compose.GetResumeContext[string](ctx)
		if isResume && hasData && chosen == "1001" {
			if err := compose.ProcessState[*smokeState](ctx, func(_ context.Context, s *smokeState) error {
				s.OrderID = chosen
				s.StepLog = append(s.StepLog, "pick_order_ok")
				return nil
			}); err != nil {
				return "", err
			}
			return chosen, nil
		}
		return "", compose.StatefulInterrupt(ctx,
			&smokeInterruptInfo{Kind: "select_order", Orders: []string{"1001", "2002"}},
			&smokeInterruptLocalState{Attempts: attempts + 1},
		)
	})); err != nil {
		t.Fatalf("add pick_order: %v", err)
	}

	if err := g.AddLambdaNode("finish", compose.InvokableLambda(func(ctx context.Context, orderID string) (string, error) {
		var out string
		if err := compose.ProcessState[*smokeState](ctx, func(_ context.Context, s *smokeState) error {
			out = s.UserID + ":" + s.OrderID + ":" + orderID
			return nil
		}); err != nil {
			return "", err
		}
		return out, nil
	})); err != nil {
		t.Fatalf("add finish: %v", err)
	}

	_ = g.AddEdge(compose.START, "prep")
	_ = g.AddEdge("prep", "pick_order")
	_ = g.AddEdge("pick_order", "finish")
	_ = g.AddEdge("finish", compose.END)

	runnable, err := g.Compile(ctx,
		compose.WithGraphName("smoke_interrupt"),
		compose.WithCheckPointStore(cpStore),
	)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	cpID := "eino:conv:smoke-1"

	// 1. 首次运行触发中断
	_, err = runnable.Invoke(ctx, "u_demo", compose.WithCheckPointID(cpID), compose.WithForceNewRun())
	info1, ok := compose.ExtractInterruptInfo(err)
	if !ok || info1 == nil || len(info1.InterruptContexts) != 1 {
		t.Fatalf("expected 1 interrupt context, ok=%v err=%v", ok, err)
	}
	payload1, ok := info1.InterruptContexts[0].Info.(*smokeInterruptInfo)
	if !ok || payload1.Kind != "select_order" {
		t.Fatalf("unexpected interrupt info: %#v", info1.InterruptContexts[0].Info)
	}

	// 2. 回填非法订单号 → 应再次触发重中断
	resumeBadCtx := compose.ResumeWithData(ctx, info1.InterruptContexts[0].ID, "9999")
	_, err = runnable.Invoke(resumeBadCtx, "", compose.WithCheckPointID(cpID))
	info2, ok := compose.ExtractInterruptInfo(err)
	if !ok || info2 == nil || len(info2.InterruptContexts) != 1 {
		t.Fatalf("expected re-interrupt on invalid order, ok=%v err=%v", ok, err)
	}

	// 3. 回填合法订单号 → 续跑完成并保留原 LocalState(UserID)
	resumeGoodCtx := compose.ResumeWithData(ctx, info2.InterruptContexts[0].ID, "1001")
	res, err := runnable.Invoke(resumeGoodCtx, "", compose.WithCheckPointID(cpID))
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if res != "u_demo:1001:1001" {
		t.Fatalf("unexpected resume output: %q", res)
	}

	// 4. 新一轮中断后,用户直接发新消息(WithForceNewRun)应忽略旧断点并从头执行
	_, err = runnable.Invoke(ctx, "u_old", compose.WithCheckPointID(cpID), compose.WithForceNewRun())
	if _, ok := compose.ExtractInterruptInfo(err); !ok {
		t.Fatalf("expected interrupt for u_old, got %v", err)
	}
	_, err = runnable.Invoke(ctx, "u_new", compose.WithCheckPointID(cpID), compose.WithForceNewRun())
	info3, ok := compose.ExtractInterruptInfo(err)
	if !ok || len(info3.InterruptContexts) != 1 {
		t.Fatalf("expected fresh interrupt for u_new, got %v", err)
	}
	resNew, err := runnable.Invoke(compose.ResumeWithData(ctx, info3.InterruptContexts[0].ID, "1001"), "", compose.WithCheckPointID(cpID))
	if err != nil {
		t.Fatalf("resume u_new failed: %v", err)
	}
	if resNew != "u_new:1001:1001" {
		t.Fatalf("expected u_new state after WithForceNewRun, got %q", resNew)
	}
}
