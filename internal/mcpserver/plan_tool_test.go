package mcpserver_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gode/internal/engine"
	"gode/internal/mcpserver"
)

type failOnPermPromptService struct {
	engine.Service
	t *testing.T
}

func (s failOnPermPromptService) RequestMCPPermission(_ context.Context, tool, risk, _ string) error {
	s.t.Fatalf("unexpected permission prompt for read-only tool %q (risk=%q)", tool, risk)
	return nil
}

func TestMCPUpdatePlanTool(t *testing.T) {
	eng, err := engine.New(t.TempDir(), "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// External caller policy wrapped with a service that fails if RequestMCPPermission
	// is ever invoked: update_plan must remain read-only (risk == "") with zero friction.
	srv := mcpserver.New(failOnPermPromptService{Service: eng, t: t})
	t1, t2 := mcp.NewInMemoryTransports()
	srvSession, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("srv.Connect: %v", err)
	}
	defer srvSession.Close()

	cli := mcp.NewClient(&mcp.Implementation{Name: "plan-test", Version: "0.1.0"}, nil)
	cliSession, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("cli.Connect: %v", err)
	}
	defer cliSession.Close()

	listed, err := cliSession.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	found := false
	sawDeferredOther := false
	for _, tool := range listed.Tools {
		switch tool.Name {
		case "update_plan":
			found = true
			if v, ok := tool.Meta["anthropic/alwaysLoad"].(bool); !ok || !v {
				t.Fatalf("update_plan must opt in to _meta[\"anthropic/alwaysLoad\"]=true, got %#v", tool.Meta)
			}
			if strings.Contains(tool.Description, "Never spend a message on this tool alone") {
				t.Fatalf("update_plan description must not forbid a closing completion call: %q", tool.Description)
			}
			if !strings.Contains(tool.Description, "BEFORE writing your final response") {
				t.Fatalf("update_plan description missing closing completion instruction: %q", tool.Description)
			}
		case "workspace_roots", "editor_read":
			sawDeferredOther = true
			if v, ok := tool.Meta["anthropic/alwaysLoad"].(bool); !ok || v {
				t.Fatalf("%s must remain deferred (_meta[\"anthropic/alwaysLoad\"]=false), got %#v", tool.Name, tool.Meta)
			}
		}
	}
	if !found {
		t.Fatalf("update_plan tool not registered in ListTools")
	}
	if !sawDeferredOther {
		t.Fatalf("expected standard Gode tools alongside update_plan")
	}

	res, err := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "update_plan",
		Arguments: map[string]any{
			"intro": "先读消息列表，再核对日志。",
			"items": []map[string]any{
				{"content": "读取消息列表", "status": "in_progress"},
				{"content": "核对写入日志", "status": "pending"},
			},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("CallTool update_plan init failed: res=%+v err=%v", res, err)
	}

	res2, err := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "update_plan",
		Arguments: map[string]any{"advance": true},
	})
	if err != nil || res2.IsError {
		t.Fatalf("CallTool update_plan advance failed: res=%+v err=%v", res2, err)
	}

	resEmpty, err := cliSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "update_plan",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool empty unexpected transport err: %v", err)
	}
	if !resEmpty.IsError {
		t.Fatalf("expected error result on empty update_plan call, got %+v", resEmpty)
	}
}
