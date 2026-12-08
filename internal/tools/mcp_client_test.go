package tools_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/mcpserver"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

func TestMCPClient_StreamableHTTPDiscoveryFormatAndAudit(t *testing.T) {
	logiSrv := mcpserver.NewLogisticsServer(mcpserver.Options{})
	logiHTTP := httptest.NewServer(mcpserver.NewHTTPHandler(logiSrv))
	defer logiHTTP.Close()

	afterSrv := mcpserver.NewAftersalesServer(mcpserver.Options{})
	afterHTTP := httptest.NewServer(mcpserver.NewHTTPHandler(afterSrv))
	defer afterHTTP.Close()

	db := storetest.NewDB(t)
	repo := store.NewRepo(db)

	reg := tools.NewRegistry()
	if err := tools.RegisterBusiness(reg, &tools.Deps{Repo: repo}); err != nil {
		t.Fatal(err)
	}
	reg.SetMCPProvider(tools.NewMCPClientProvider([]tools.MCPServerEndpoint{
		{Name: "logistics", URL: logiHTTP.URL + "/mcp"},
		{Name: "aftersales", URL: afterHTTP.URL + "/mcp"},
	}, 5*time.Second))

	ctx := context.Background()
	specs := tools.SpecMap(reg.AllSpecs(ctx))
	for _, want := range []string{"query_logistics", "query_warranty", "query_return_status"} {
		if specs[want] == nil {
			t.Fatalf("expected MCP tool %s discovered, got specs=%v", want, specs)
		}
		if specs[want].Source != tools.SourceMCP {
			t.Fatalf("tool %s expected source=mcp, got %s", want, specs[want].Source)
		}
	}

	eng := tools.NewEngine(tools.EngineConfig{
		DefaultTimeout: 5 * time.Second,
		MCPTimeout:     5 * time.Second,
		MaxRetries:     1,
		RetryBaseDelay: 5 * time.Millisecond,
		Audit:          repo,
	})

	// 1. 物流 MCP: 枚举码翻中文 + 剔除 carrier_code + 审计落 mcp/logistics
	rLogi := eng.ExecuteOne(ctx, schema.ToolCall{
		ID:       "mcp_1",
		Function: schema.FunctionCall{Name: "query_logistics", Arguments: `{"tracking_no":"SF123456789012"}`},
	}, specs, tools.ExecOptions{ConversationID: 101})
	if !rLogi.OK || rLogi.Status != store.ToolAuditStatusSuccess {
		t.Fatalf("query_logistics failed: %+v", rLogi)
	}
	if strings.Contains(rLogi.Output, "carrier_code") {
		t.Fatalf("internal field carrier_code must be stripped: %s", rLogi.Output)
	}
	var logiOut map[string]any
	if err := json.Unmarshal([]byte(rLogi.Output), &logiOut); err != nil {
		t.Fatalf("invalid json output: %s", rLogi.Output)
	}
	statusStr, _ := logiOut["status"].(string)
	if !strings.Contains("已揽件|运输中|派送中|已签收", statusStr) || statusStr == "" {
		t.Fatalf("expected Chinese translated status, got %q (%s)", statusStr, rLogi.Output)
	}
	auditLogi, err := repo.LatestToolAudit(ctx, "query_logistics")
	if err != nil || auditLogi.ToolSource != store.ToolSourceMCP || auditLogi.MCPServer == nil || *auditLogi.MCPServer != "logistics" {
		t.Fatalf("unexpected logistics audit: %+v err=%v", auditLogi, err)
	}

	// 2. 售后 MCP query_warranty: 翻译在保/已过保 + 剔除 policy_ref
	rWarr := eng.ExecuteOne(ctx, schema.ToolCall{
		ID:       "mcp_2",
		Function: schema.FunctionCall{Name: "query_warranty", Arguments: `{"order_id":"1001"}`},
	}, specs, tools.ExecOptions{ConversationID: 101})
	if !rWarr.OK || strings.Contains(rWarr.Output, "policy_ref") {
		t.Fatalf("query_warranty failed or leaked policy_ref: %+v", rWarr)
	}
	if !strings.Contains(rWarr.Output, "在保") && !strings.Contains(rWarr.Output, "已过保") {
		t.Fatalf("expected Chinese warranty status, got %s", rWarr.Output)
	}

	// 3. 售后 MCP query_return_status: 翻译中文状态
	rRet := eng.ExecuteOne(ctx, schema.ToolCall{
		ID:       "mcp_3",
		Function: schema.FunctionCall{Name: "query_return_status", Arguments: `{"order_id":"1001"}`},
	}, specs, tools.ExecOptions{ConversationID: 101, UserID: "u-mcp"})
	if !rRet.OK {
		t.Fatalf("query_return_status failed: %+v", rRet)
	}
	var retOut map[string]any
	_ = json.Unmarshal([]byte(rRet.Output), &retOut)
	retStatus, _ := retOut["return_status"].(string)
	if !strings.Contains("审核中|退货中|已退款|无退货记录", retStatus) || retStatus == "" {
		t.Fatalf("expected Chinese return_status, got %q (%s)", retStatus, rRet.Output)
	}

	// 4. M1 归属守卫: 售后 MCP 查非本人订单 9999 必须拦下返回统一空语义(防跨用户 IDOR)
	rOther := eng.ExecuteOne(ctx, schema.ToolCall{
		ID:       "mcp_4",
		Function: schema.FunctionCall{Name: "query_warranty", Arguments: `{"order_id":"9999"}`},
	}, specs, tools.ExecOptions{ConversationID: 101, UserID: "u-mcp"})
	if !rOther.OK || !strings.Contains(rOther.Output, "没有找到") {
		t.Fatalf("expected ownership guard on aftersales MCP, got %+v", rOther)
	}
}

func TestMCPClient_DynamicToolAddedWithoutRestartingClient(t *testing.T) {
	logiSrv := mcpserver.NewLogisticsServer(mcpserver.Options{})
	logiHTTP := httptest.NewServer(mcpserver.NewHTTPHandler(logiSrv))
	defer logiHTTP.Close()

	reg := tools.NewRegistry()
	reg.SetMCPProvider(tools.NewMCPClientProvider([]tools.MCPServerEndpoint{
		{Name: "logistics", URL: logiHTTP.URL + "/mcp"},
	}, 5*time.Second))

	ctx := context.Background()
	before := tools.SpecMap(reg.AllSpecs(ctx))
	if before["query_delivery_eta"] != nil {
		t.Fatal("query_delivery_eta should not exist before server adds it")
	}

	// 验收 3: 仅在 Server 侧新增工具,客服侧 Registry/Provider 不重启不重配
	mcpserver.AddLogisticsETATool(logiSrv, 0)

	after := tools.SpecMap(reg.AllSpecs(ctx))
	if after["query_delivery_eta"] == nil {
		t.Fatal("expected query_delivery_eta discovered immediately on next AllSpecs")
	}
	eng := tools.NewEngine(tools.EngineConfig{MCPTimeout: 5 * time.Second})
	run := eng.ExecuteOne(ctx, schema.ToolCall{
		ID:       "eta_1",
		Function: schema.FunctionCall{Name: "query_delivery_eta", Arguments: `{"tracking_no":"SF1001"}`},
	}, after, tools.ExecOptions{ConversationID: 102})
	if !run.OK || !strings.Contains(run.Output, "派送站") {
		t.Fatalf("expected dynamic MCP tool callable with passthrough JSON, got %+v", run)
	}
}

func TestMCPClient_UnreachableServerSkippedAndSlowServerTimesOutWithRetries(t *testing.T) {
	// 1. 不可达 Server 跳过,不拖垮另一台正常 Server
	afterSrv := mcpserver.NewAftersalesServer(mcpserver.Options{})
	afterHTTP := httptest.NewServer(mcpserver.NewHTTPHandler(afterSrv))
	defer afterHTTP.Close()

	reg := tools.NewRegistry()
	reg.SetMCPProvider(tools.NewMCPClientProvider([]tools.MCPServerEndpoint{
		{Name: "dead", URL: "http://127.0.0.1:1/mcp"},
		{Name: "aftersales", URL: afterHTTP.URL + "/mcp"},
	}, 1*time.Second))
	specs := tools.SpecMap(reg.AllSpecs(context.Background()))
	if specs["query_warranty"] == nil {
		t.Fatal("healthy aftersales MCP server tools should still be available when dead server fails")
	}

	// 2. 慢 MCP Server 超时并按配置重试 + 审计落「超时」
	slowSrv := mcpserver.NewLogisticsServer(mcpserver.Options{Delay: 250 * time.Millisecond})
	slowHTTP := httptest.NewServer(mcpserver.NewHTTPHandler(slowSrv))
	defer slowHTTP.Close()

	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	slowReg := tools.NewRegistry()
	slowReg.SetMCPProvider(tools.NewMCPClientProvider([]tools.MCPServerEndpoint{
		{Name: "logistics", URL: slowHTTP.URL + "/mcp"},
	}, 2*time.Second))
	slowSpecs := tools.SpecMap(slowReg.AllSpecs(context.Background()))
	if slowSpecs["query_logistics"] == nil {
		t.Fatal("slow server should still list tools")
	}

	eng := tools.NewEngine(tools.EngineConfig{
		MCPTimeout:     60 * time.Millisecond,
		MaxRetries:     2,
		RetryBaseDelay: 5 * time.Millisecond,
		Audit:          repo,
	})
	run := eng.ExecuteOne(context.Background(), schema.ToolCall{
		ID:       "slow_mcp_1",
		Function: schema.FunctionCall{Name: "query_logistics", Arguments: `{"tracking_no":"SF1001"}`},
	}, slowSpecs, tools.ExecOptions{ConversationID: 103})

	if run.OK || run.Status != store.ToolAuditStatusTimeout || run.RetryCount != 2 {
		t.Fatalf("expected MCP timeout after 2 retries, got %+v", run)
	}
	audit, err := repo.LatestToolAudit(context.Background(), "query_logistics")
	if err != nil || audit.Status != store.ToolAuditStatusTimeout || audit.RetryCount != 2 {
		t.Fatalf("unexpected timeout audit: %+v err=%v", audit, err)
	}
}
