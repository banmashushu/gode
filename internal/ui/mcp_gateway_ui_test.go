package ui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/mcpserver"
)

func TestMCPControlCenterGlobalGatewayFourClientsAndSourceFilter(t *testing.T) {
	t.Parallel()
	wsA := t.TempDir()
	wsB := t.TempDir()
	engA, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatalf("engine A: %v", err)
	}
	t.Cleanup(func() { _ = engA.Close() })
	engB, err := engine.New(wsB, "gui")
	if err != nil {
		t.Fatalf("engine B: %v", err)
	}
	t.Cleanup(func() { _ = engB.Close() })

	reg := mcpserver.NewWindowRegistry()
	reg.Register(engA)
	reg.Register(engB)
	reg.MarkFocused(engA)

	// Record one external call and one built-in AI call to verify source badges & filtering.
	_ = engA.RecordMCPCall(context.Background(), engine.MCPCallRecord{
		Tool:       "lsp_references",
		Args:       `{"path":"main.go"}`,
		DurationMs: 12,
		Status:     "ok",
		Source:     "external",
	})
	_ = engA.RecordMCPCall(context.Background(), engine.MCPCallRecord{
		Tool:       "editor_edit",
		Args:       `{"path":"service.go"}`,
		DurationMs: 8,
		Status:     "ok",
		Source:     "builtin-claude",
	})

	homeDir := t.TempDir()
	app := NewApp(engA, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.mcpHomeDirOverride = homeDir
	app.showBottom = true
	app.bottomTab = bottomMCP
	app.bottomHeight = 420

	// Use the default gateway URL (without binding a real socket so CGO_ENABLED=0 sandbox tests run cleanly).
	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	for _, want := range []string{
		"全局 MCP 入口（多项目自动路由）",
		"http://127.0.0.1:64345/mcp",
		"Claude Code",
		"Codex",
		"Cursor",
		"Antigravity",
		"外部 MCP",
		"内置·Claude",
		"lsp_references",
		"editor_edit",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected %q in MCP Control Center; texts=%q", want, strings.Join(tt.Texts(), " | "))
		}
	}

	// Click "内置" filter -> shows only built-in call, hides external call.
	if err := tt.Click("内置"); err != nil {
		t.Fatalf("click 内置 filter: %v", err)
	}
	tt.Frame()
	if !tt.HasText("editor_edit") || tt.HasText("lsp_references") {
		t.Fatalf("expected 内置 filter to show only editor_edit and hide lsp_references")
	}

	// Click "外部" filter -> shows only external call, hides built-in call.
	if err := tt.Click("外部"); err != nil {
		t.Fatalf("click 外部 filter: %v", err)
	}
	tt.Frame()
	if !tt.HasText("lsp_references") || tt.HasText("editor_edit") {
		t.Fatalf("expected 外部 filter to show only lsp_references and hide editor_edit")
	}

	// Test 1-click install & uninstall across all 4 clients through App methods.
	for _, cid := range []string{"claude", "codex", "cursor", "antigravity"} {
		if _, err := app.installMCPConfig(cid); err != nil {
			t.Fatalf("installMCPConfig(%s): %v", cid, err)
		}
	}
	tt.Frame()
	if !tt.HasText("已接入") || !tt.HasText("移除") {
		t.Fatalf("expected 已接入 and 移除 after installing MCP clients")
	}

	for _, cid := range []string{"claude", "codex", "cursor", "antigravity"} {
		if _, err := app.uninstallMCPConfig(cid); err != nil {
			t.Fatalf("uninstallMCPConfig(%s): %v", cid, err)
		}
	}
	statuses := app.mcpClientStatuses(true)
	for _, st := range statuses {
		if st.Registered {
			t.Fatalf("expected %s unregistered after uninstallMCPConfig", st.ID)
		}
	}
}
