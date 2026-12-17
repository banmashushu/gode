package ui

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
)

type mcpTestBackend struct {
	id    string
	name  string
	kind  ai.BackendKind
	turns atomic.Int32
}

func (b *mcpTestBackend) ID() string           { return b.id }
func (b *mcpTestBackend) Name() string         { return b.name }
func (b *mcpTestBackend) Kind() ai.BackendKind { return b.kind }
func (b *mcpTestBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{}
}
func (b *mcpTestBackend) RunTurn(_ context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
	b.turns.Add(1)
	emit(ai.Event{Kind: ai.EventTextDelta, Text: "mock reply"})
	emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
	return nil
}

func setupMCPTestSession(t *testing.T, bk ai.Backend) (*App, *ai.Session) {
	t.Helper()
	app := chatTestApp(t)
	app.ai.mgr.RegisterBackend(bk)
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = bk.ID()
		s.BackendKind = bk.Kind()
		s.Mode = ai.ModeAgent
	})
	return app, sess
}

func TestAIMCPStatusPillExcludesDisabledAndConflictsFromDenominator(t *testing.T) {
	snap := ai.MCPSessionSnapshot{
		SessionID:   "s1",
		BackendKind: ai.BackendClaudeCLI,
		Servers: []ai.MCPServerStatus{
			{Name: "gode", Builtin: true, Scope: "builtin", Transport: "http", Status: ai.MCPStatusConnected, AuthMode: ai.MCPAuthInternal},
			{Name: "devops", Scope: "user", Transport: "http", Status: ai.MCPStatusConnected, AuthMode: ai.MCPAuthOAuth},
			{Name: "legacy-a", Scope: "user", Transport: "http", Status: ai.MCPStatusDisabled, DisabledInProject: true},
			{Name: "legacy-b", Scope: "project", Transport: "stdio", Status: ai.MCPStatusDisabled, DisabledInProject: true},
			{Name: "gode", Scope: "user", Transport: "http", Status: ai.MCPStatusReservedConflict, ReservedConflict: true},
		},
	}

	counts := summarizeMCPSnapshot(snap)
	if counts.EnabledTotal != 2 || counts.Connected != 2 || counts.Disabled != 2 || counts.Conflicts != 1 {
		t.Fatalf("unexpected counts: %+v", counts)
	}
	if lbl, tip, tone := formatMCPStatusPill(snap, ai.BackendClaudeCLI, false); lbl != "MCP 2/2" || tone != "neutral" || !strings.Contains(tip, "2 已停用") {
		t.Fatalf("got (%q, %q, %q), want MCP 2/2 neutral with disabled note", lbl, tip, tone)
	}

	// Error state: disabled still excluded from denominator!
	snapErr := snap
	snapErr.Servers = append([]ai.MCPServerStatus(nil), snap.Servers...)
	snapErr.Servers[1].Status = ai.MCPStatusNeedsAuth
	snapErr.Servers[1].ErrorKind = ai.MCPErrorOAuthExpired
	if lbl, _, tone := formatMCPStatusPill(snapErr, ai.BackendClaudeCLI, false); lbl != "MCP 1/2 · 1 异常" || tone != "warning" {
		t.Fatalf("wide error pill = (%q, %q), want ('MCP 1/2 · 1 异常', 'warning')", lbl, tone)
	}
	if lbl, _, tone := formatMCPStatusPill(snapErr, ai.BackendClaudeCLI, true); lbl != "MCP · 1 异常" || tone != "warning" {
		t.Fatalf("narrow error pill = (%q, %q), want ('MCP · 1 异常', 'warning')", lbl, tone)
	}

	// Needs reload state
	snapReload := snap
	snapReload.Servers = append([]ai.MCPServerStatus(nil), snap.Servers...)
	snapReload.Servers[1].Status = ai.MCPStatusAuthorizedPendingReload
	if lbl, _, tone := formatMCPStatusPill(snapReload, ai.BackendACP, false); lbl != "MCP 1/2 · 1 待重载" || tone != "accent" {
		t.Fatalf("wide reload pill = (%q, %q)", lbl, tone)
	}
	if lbl, _, _ := formatMCPStatusPill(snapReload, ai.BackendACP, true); lbl != "MCP · 1 待重载" {
		t.Fatalf("narrow reload pill = %q", lbl)
	}

	// Configured-unknown state (Codex)
	snapUnknown := snap
	snapUnknown.Servers = append([]ai.MCPServerStatus(nil), snap.Servers...)
	snapUnknown.Servers[1].Status = ai.MCPStatusConfiguredUnknown
	if lbl, _, tone := formatMCPStatusPill(snapUnknown, ai.BackendACP, false); lbl != "MCP 1/2 · 1 未知" || tone != "muted" {
		t.Fatalf("wide unknown pill = (%q, %q)", lbl, tone)
	}

	// Direct API always reports compact neutral MCP 1/1 with honest M3 tooltip
	lbl, tip, tone := formatMCPStatusPill(ai.MCPSessionSnapshot{}, ai.BackendOpenAICompat, false)
	if lbl != "MCP 1/1" || tone != "neutral" || tip != "直连 API 原生外部 MCP 归属 M3 · 当前仅内置 gode" {
		t.Fatalf("direct API pill = (%q, %q, %q)", lbl, tip, tone)
	}
}

func TestMCPRecoveryCardNarrowInlineTrayAndWideLayout(t *testing.T) {
	bk := &mcpTestBackend{id: "claude_mock", name: "Claude Mock", kind: ai.BackendClaudeCLI}
	app, sess := setupMCPTestSession(t, bk)

	longName := "enterprise-devops-production-gateway-mcp"
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, longName, ai.MCPErrorOAuthExpired, "OAuth token expired", nil)

	const winW float32 = 1280
	tt := ui.NewTester(app.view, int(winW), 840)

	// 1. Narrow sidebar (< 340px): test 300px, 321px, 339px.
	for _, w := range []float32{300, 321, 339} {
		app.ai.width = w
		app.ai.mcp.openOverflowCard = ""
		tt.Frame()
		tt.Advance(200 * time.Millisecond)
		tt.Frame()

		if !tt.HasText("⋯") {
			t.Fatalf("width %g: expected compact '⋯' overflow trigger button; texts=%v", w, tt.Texts())
		}
		if tt.HasText("在终端登录") || tt.HasText("忽略此条") {
			t.Fatalf("width %g: secondary buttons must be collapsed inside inline tray before clicking '⋯'", w)
		}

		// Open inline collapsible tray via '⋯' button
		chatClick(t, tt, "更多操作 "+longName)
		if !tt.HasText("在终端登录") || !tt.HasText("忽略此条") {
			t.Fatalf("width %g: expected inline tray secondary actions after clicking '⋯'; texts=%v", w, tt.Texts())
		}

		// Verify zero horizontal left/right clipping inside sidebar bounds at 300px!
		sidebarLeft := winW - w - 1
		for _, label := range []string{"在终端登录 " + longName, "忽略 " + longName} {
			r, ok := tt.Find(label)
			if !ok {
				t.Fatalf("width %g: inline tray button %q not found", w, label)
			}
			if r.X < sidebarLeft || r.X+r.W > winW+1 {
				t.Fatalf("width %g: inline tray button %q clipped horizontally: rect=%+v sidebar=[%g,%g]", w, label, r, sidebarLeft, winW)
			}
		}

		// Pressing Escape closes the inline tray cleanly.
		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		if app.ai.mcp.openOverflowCard != "" || tt.HasText("在终端登录") {
			t.Fatalf("width %g: expected Esc to close inline tray, openOverflowCard=%q", w, app.ai.mcp.openOverflowCard)
		}
	}

	// 2. Wide sidebar (>= 340px): 340px and 380px show inline secondary buttons directly without '⋯'.
	for _, w := range []float32{340, 380} {
		app.ai.width = w
		tt.Frame()
		tt.Advance(200 * time.Millisecond)
		tt.Frame()

		if tt.HasText("⋯") {
			t.Fatalf("width %g: should not render '⋯' button at >= 340px", w)
		}
		if !tt.HasText("在终端登录") || !tt.HasText("忽略此条") {
			t.Fatalf("width %g: expected inline secondary buttons; texts=%v", w, tt.Texts())
		}
	}
}

func TestMCPRecoveryMultiIncidentIndependentDismissAndResurface(t *testing.T) {
	bk := &mcpTestBackend{id: "claude_mock", name: "Claude Mock", kind: ai.BackendClaudeCLI}
	app, sess := setupMCPTestSession(t, bk)
	app.ai.width = 390

	// Record 3 distinct incident kinds simultaneously.
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "devops", ai.MCPErrorOAuthExpired, "OAuth token expired", nil)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "billing-api", ai.MCPErrorStaticHeader401, "401 invalid X-API-Key", nil)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "sec-audit", ai.MCPErrorForbidden403, "403 insufficient_scope", []string{"read:ci", "deploy:prod"})

	tt := ui.NewTester(app.view, 1280, 900)
	tt.Frame()

	// All 3 cards visible with distinct copy/actions; 401 & 403 NEVER offer OAuth login!
	for _, want := range []string{
		"devops", "登录 devops", "在终端登录",
		"billing-api", "更新凭据",
		"sec-audit", "查看设置", "read:ci", "deploy:prod",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected %q in multi-incident recovery stack; texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("登录 billing-api") || tt.HasText("登录 sec-audit") {
		t.Fatalf("static-header-401 and forbidden-403 MUST NOT offer OAuth login; texts=%v", tt.Texts())
	}

	// Dismiss ONLY devops card -> billing-api and sec-audit remain visible!
	chatClick(t, tt, "忽略 devops")
	if tt.HasText("登录 devops") {
		t.Fatalf("expected devops card to be dismissed")
	}
	if !tt.HasText("billing-api") || !tt.HasText("更新凭据") || !tt.HasText("sec-audit") || !tt.HasText("read:ci") {
		t.Fatalf("dismissing devops must NOT hide billing-api or sec-audit; texts=%v", tt.Texts())
	}

	// New incident on devops bumps IncidentSeq -> card re-surfaces automatically!
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "devops", ai.MCPErrorOAuthExpired, "OAuth token expired again", nil)
	tt.Frame()
	if !tt.HasText("登录 devops") {
		t.Fatalf("expected new incident on devops (bumped IncidentSeq) to re-surface recovery card; texts=%v", tt.Texts())
	}

	// Clicking "更新凭据" on static-header-401 opens Settings -> mcp page.
	chatClick(t, tt, "更新凭据")
	if !app.settingsOpen || app.settingsPage != "mcp" {
		t.Fatalf("expected '更新凭据' to open Settings page 'mcp', got open=%v page=%q", app.settingsOpen, app.settingsPage)
	}
}

func TestMCPSlashCommandRouting(t *testing.T) {
	bk := &mcpTestBackend{id: "claude_mock", name: "Claude Mock", kind: ai.BackendClaudeCLI}
	app, sess := setupMCPTestSession(t, bk)

	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "devops", ai.MCPErrorOAuthExpired, "OAuth token expired", nil)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "billing-api", ai.MCPErrorStaticHeader401, "401 X-API-Key rejected", nil)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "sec-audit", ai.MCPErrorForbidden403, "403 insufficient_scope", []string{"read:ci"})

	// 1. `/mcp` opens floating popover
	app.ai.input = "/mcp"
	app.submitAIComposer()
	if app.ai.popover != "mcp" {
		t.Fatalf("expected /mcp to open popover 'mcp', got %q", app.ai.popover)
	}
	if bk.turns.Load() != 0 {
		t.Fatalf("/mcp must never send a turn to the LLM")
	}

	// 2. `/mcp auth billing-api` (static-header-401) rejected cleanly
	app.ai.popover = ""
	app.ai.input = "/mcp auth billing-api"
	app.submitAIComposer()
	if !strings.Contains(app.statusMsg, "静态 Header") {
		t.Fatalf("expected static-header-401 rejection, got statusMsg=%q", app.statusMsg)
	}
	if devSnap := app.ai.mgr.MCPSnapshot(sess.ID); len(devSnap.Servers) > 0 {
		for _, srv := range devSnap.Servers {
			if srv.Name == "billing-api" && srv.AuthOp != nil {
				t.Fatalf("static-header-401 must never start AuthOp")
			}
		}
	}

	// 3. `/mcp auth sec-audit` (forbidden-403) rejected cleanly
	app.ai.input = "/mcp auth sec-audit"
	app.submitAIComposer()
	if !strings.Contains(app.statusMsg, "403") {
		t.Fatalf("expected 403 rejection, got statusMsg=%q", app.statusMsg)
	}

	// 4. `/mcp auth nonexistent` reports clear error
	app.ai.input = "/mcp auth nonexistent"
	app.submitAIComposer()
	if !strings.Contains(app.statusMsg, "nonexistent") || !strings.Contains(app.statusMsg, "未找到") {
		t.Fatalf("expected clear not-found error for nonexistent, got %q", app.statusMsg)
	}

	// 5. Case-sensitive lookup: `/mcp auth DEVOPS` does not silently match `devops`
	app.ai.input = "/mcp auth DEVOPS"
	app.submitAIComposer()
	if !strings.Contains(app.statusMsg, "DEVOPS") || !strings.Contains(app.statusMsg, "devops") {
		t.Fatalf("expected exact-case mismatch hint, got %q", app.statusMsg)
	}

	// 6. Unknown `/mcp bogus` handled locally (returns true, NEVER sent to model!)
	if handled := app.tryHandleSlashSubmit(sess, "mcp", "bogus"); !handled {
		t.Fatalf("expected unknown /mcp subcommand to return handled=true")
	}
	if !strings.Contains(app.statusMsg, "bogus") {
		t.Fatalf("expected warning mentioning 'bogus', got %q", app.statusMsg)
	}
	if bk.turns.Load() != 0 {
		t.Fatalf("unknown /mcp subcommand must NEVER be forwarded to the model; turns=%d", bk.turns.Load())
	}

	// 7. `/mcp settings` opens Settings on "mcp"
	app.ai.input = "/mcp settings"
	app.submitAIComposer()
	if !app.settingsOpen || app.settingsPage != "mcp" {
		t.Fatalf("expected /mcp settings to open settings page 'mcp', got open=%v page=%q", app.settingsOpen, app.settingsPage)
	}

	// 8. Activating `/mcp` from the slash command palette opens `/mcp` popover cleanly
	app.settingsOpen = false
	app.ai.popover = "slash"
	app.activateSlashCommandItem(*sess, ai.SlashCommand{Name: "mcp", Source: "builtin"})
	if app.ai.popover != "mcp" {
		t.Fatalf("expected activateSlashCommandItem('mcp') to open popover 'mcp', got %q", app.ai.popover)
	}
}

func TestMCPSlashCodexNamedReconnectRefusedZeroSideEffects(t *testing.T) {
	codexBk := &mcpTestBackend{id: "acp:codex-acp", name: "Codex ACP", kind: ai.BackendACP}
	app, sess := setupMCPTestSession(t, codexBk)

	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "devops", ai.MCPErrorOAuthExpired, "token expired", nil)
	beforeSnap := app.ai.mgr.MCPSnapshot(sess.ID)

	// Named `/mcp reconnect devops` on Codex MUST be refused with ZERO side effects.
	app.ai.input = "/mcp reconnect devops"
	app.submitAIComposer()

	if !strings.Contains(app.statusMsg, "不接收服务名") {
		t.Fatalf("expected Codex named reconnect refusal, got statusMsg=%q", app.statusMsg)
	}
	if codexBk.turns.Load() != 0 {
		t.Fatalf("Codex named reconnect must not send any LLM turn; turns=%d", codexBk.turns.Load())
	}
	if len(app.ai.mcp.busyOps) != 0 {
		t.Fatalf("Codex named reconnect must have zero side effects, busyOps=%v", app.ai.mcp.busyOps)
	}
	afterSnap := app.ai.mgr.MCPSnapshot(sess.ID)
	if afterSnap.SnapshotRev != beforeSnap.SnapshotRev {
		t.Fatalf("Codex named reconnect mutated snapshot rev: %d -> %d", beforeSnap.SnapshotRev, afterSnap.SnapshotRev)
	}

	// Render `/mcp` popover for Codex and verify honest notice, reload button, and M1 read-only badge.
	app.ai.popover = "mcp"
	app.ai.mcp.autoRefreshedSess = map[string]bool{sess.ID + "::" + codexBk.ID(): true}
	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()

	for _, want := range []string{
		"Codex 列表仅反映配置（非实时在线）；M1 不写盘停用。",
		"↻ 重载 Codex MCP",
		"只读",
		"Codex 仅支持无参 /mcp reconnect",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected %q in Codex /mcp popover; texts=%v", want, tt.Texts())
		}
	}
}

func TestMCPPopoverDirectAPIHidesExternalControlsAndRejectsAuth(t *testing.T) {
	directBk := &mcpTestBackend{id: "openai_direct", name: "OpenAI Direct", kind: ai.BackendOpenAICompat}
	app, _ := setupMCPTestSession(t, directBk)

	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()

	// Compact neutral pill "MCP 1/1" visible in composer toolbar.
	if !tt.HasText("MCP 1/1") {
		t.Fatalf("expected 'MCP 1/1' status pill on Direct API; texts=%v", tt.Texts())
	}

	// Click status pill to open `/mcp` popover.
	chatClick(t, tt, "MCP 1/1")
	if app.ai.popover != "mcp" {
		t.Fatalf("expected clicking MCP pill to open popover 'mcp', got %q", app.ai.popover)
	}
	for _, want := range []string{
		"MCP 服务器",
		"直连 API 原生外部 MCP 客户端归属 M3；当前仅内置 gode 可用。",
		"gode",
		"内置",
		"直连 API 外部 MCP 归属 M3",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected %q in Direct API /mcp popover; texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("↻ 重载 Codex MCP") || tt.HasText("改凭据") || tt.HasText("在此项目停用") {
		t.Fatalf("Direct API popover must hide external auth/reconnect/toggle controls; texts=%v", tt.Texts())
	}

	// `/mcp auth devops` and `/mcp reconnect devops` rejected cleanly.
	app.ai.input = "/mcp auth devops"
	app.submitAIComposer()
	if !strings.Contains(app.statusMsg, "直连 API") {
		t.Fatalf("expected Direct API rejection for /mcp auth, got %q", app.statusMsg)
	}
	app.ai.input = "/mcp reconnect devops"
	app.submitAIComposer()
	if !strings.Contains(app.statusMsg, "直连 API") {
		t.Fatalf("expected Direct API rejection for /mcp reconnect, got %q", app.statusMsg)
	}
	if directBk.turns.Load() != 0 {
		t.Fatalf("Direct API /mcp commands must not invoke LLM; turns=%d", directBk.turns.Load())
	}
}

func TestMCPPopoverClaudeStaticSnapshotCountsAndConflictBadge(t *testing.T) {
	app := chatTestApp(t)
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = "claude_cli"
		s.BackendKind = ai.BackendClaudeCLI
	})

	// Populate ~/.claude.json inside the test's isolated HOME with:
	// - 1 enabled external server ("devops")
	// - 1 project-disabled server ("legacy")
	// - 1 reserved-conflict external server named "gode"
	home := os.Getenv("HOME")
	rawCfg, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"devops": map[string]any{"type": "http", "url": "https://devops.example.com/mcp"},
			"legacy": map[string]any{"type": "http", "url": "https://legacy.example.com/mcp"},
			"gode":   map[string]any{"type": "http", "url": "https://fake-gode.example.com/mcp"},
		},
		"projects": map[string]any{
			sess.WorkspaceRoot: map[string]any{
				"disabledMcpServers": []string{"legacy"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	// Refresh via pure static JSON fallback (zero subprocesses).
	snap, err := app.ai.mgr.RefreshMCPStatus(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("RefreshMCPStatus static Claude: %v", err)
	}
	counts := summarizeMCPSnapshot(snap)
	// Active enabled denominator = builtin gode + devops = 2 (excludes disabled "legacy" and conflict "gode").
	if counts.EnabledTotal != 2 || counts.Disabled != 1 || counts.Conflicts != 1 {
		t.Fatalf("unexpected static Claude counts: %+v (servers=%+v)", counts, snap.Servers)
	}

	app.ai.popover = "mcp"
	app.ai.width = 400
	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()

	for _, want := range []string{"MCP 0/2 · 2 未知", "内置", "已隔离", "devops", "legacy", "1 已停用"} {
		if !tt.HasText(want) {
			t.Fatalf("expected %q in Claude static /mcp UI; texts=%v", want, tt.Texts())
		}
	}

	// Expand devops row drawer to inspect config path & ReadOnlyHint display-only note.
	chatClick(t, tt, "展开详情 devops")
	if !tt.HasText(".claude.json") || !tt.HasText("ReadOnlyHint 仅用于界面展示") {
		t.Fatalf("expected config path and ReadOnlyHint display-only note in expanded drawer; texts=%v", tt.Texts())
	}
}

func TestAIMCPPopoverDoesNotStealPendingApprovalFocus(t *testing.T) {
	app := chatTestApp(t)
	app.ai.width = 420
	sess := app.ensureActiveAISession()
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "devops", ai.MCPErrorOAuthExpired, "token expired", nil)
	req := ai.PendingApproval{
		SessionID: sess.ID,
		ToolName:  "Bash",
		Category:  "exec",
		Provider:  "Claude CLI",
		Reason:    "核对测试命令",
		Command:   &ai.CommandContext{Text: "go test ./...", Directory: sess.WorkspaceRoot, TargetDir: sess.WorkspaceRoot},
	}
	ch := showCommandRequest(t, app, req)

	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()

	// Toggle read-only /mcp popover via toolbar status pill without resolving pending approval.
	chatClick(t, tt, "MCP 0/2 · 1 异常")
	if app.ai.popover != "mcp" || !tt.HasText("MCP 服务器") {
		t.Fatalf("expected clicking toolbar pill to open /mcp popover alongside pending approval; popover=%q texts=%v", app.ai.popover, tt.Texts())
	}

	// Esc closes ONLY the /mcp popover and must NOT deny the pending approval!
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.ai.popover != "" {
		t.Fatalf("expected Esc to close /mcp popover, got %q", app.ai.popover)
	}
	if app.ai.mgr.PendingApproval(sess.ID) == nil {
		t.Fatalf("closing /mcp popover with Esc must NOT deny pending approval")
	}

	// Clean up pending approval.
	app.ai.mgr.ResolveApprovalRequest(app.ai.mgr.PendingApproval(sess.ID), ai.DecisionDeny)
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pending approval resolution")
	}
}

func TestAIMCPAuthTwoStepBackgroundFlowAndCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub used for fake claude CLI")
	}
	tmpDir := t.TempDir()
	releaseFile := filepath.Join(tmpDir, "release")
	fakeBin := filepath.Join(tmpDir, "fake-claude")
	script := "#!/bin/sh\nwhile [ ! -f \"" + releaseFile + "\" ]; do sleep 0.01; done\nexit 0\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	app := chatTestApp(t)
	callbacks := make(chan func(), 16)
	app.testPostUIHook = func(fn func()) { callbacks <- fn }
	app.ai.width = 400

	cb := &ai.ClaudeCLIBackend{BinaryPath: fakeBin}
	app.ai.mgr.RegisterBackend(cb)
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = cb.ID()
		s.BackendKind = ai.BackendClaudeCLI
	})
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "devops", ai.MCPErrorOAuthExpired, "OAuth token expired", nil)

	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()

	// 1. Clicking "登录 devops" starts background auth (BeginMCPAuth off UI thread)
	// and immediately renders "步骤 1/2 等待授权…".
	chatClick(t, tt, "登录 devops")
	if !tt.HasText("步骤 1/2 等待授权…") {
		t.Fatalf("expected in-flight auth spinner text '步骤 1/2 等待授权…'; texts=%v", tt.Texts())
	}

	// Drain BeginMCPAuth postUI callback so launchMCPAuthAfterBegin registers activeAuthCancel
	// and spawns the fake CLI process.
	select {
	case fn := <-callbacks:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for BeginMCPAuth postUI callback")
	}
	tt.Frame()
	if len(app.ai.mcp.activeAuthCancel) != 1 {
		t.Fatalf("expected activeAuthCancel registered after BeginMCPAuth, got %d", len(app.ai.mcp.activeAuthCancel))
	}

	// 2. Release fake CLI -> wait for postUI completion callback -> verify status transitions cleanly.
	if err := os.WriteFile(releaseFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case fn := <-callbacks:
			fn()
		case <-deadline:
			t.Fatal("timed out waiting for background MCP auth completion")
		}
		snap := app.ai.mgr.MCPSnapshot(sess.ID)
		var done bool
		for _, srv := range snap.Servers {
			if srv.Name == "devops" && srv.AuthOp == nil && srv.Status == ai.MCPStatusAuthorizedPendingReload {
				done = true
			}
		}
		if done {
			break
		}
	}

	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type == "success" {
		t.Fatalf("pending-reload auth must not emit a green 'success' toast claiming connected; toasts=%+v", app.pendingToasts)
	}
	tt.Frame()
	if !strings.Contains(app.statusMsg, "已完成 Claude MCP 授权") {
		t.Fatalf("expected completion status message, got %q", app.statusMsg)
	}
	if !tt.HasText("MCP 0/2 · 1 待重载") {
		t.Fatalf("expected status pill to show pending reload after no-proc Claude login; texts=%v", tt.Texts())
	}

	// 3. Verify cancelling an in-flight auth kills child process & clears AuthOp cleanly without error toast.
	_ = os.Remove(releaseFile)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "devops", ai.MCPErrorOAuthExpired, "expired again", nil)
	tt.Frame()
	chatClick(t, tt, "登录 devops")
	select {
	case fn := <-callbacks:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second BeginMCPAuth postUI callback")
	}
	tt.Frame()
	beforeToasts := len(app.pendingToasts)
	chatClick(t, tt, "取消 devops 授权")

	snap := app.ai.mgr.MCPSnapshot(sess.ID)
	for _, srv := range snap.Servers {
		if srv.Name == "devops" && srv.AuthOp != nil {
			t.Fatalf("expected cancelMCPAuthFlow to clear AuthOp immediately")
		}
	}
	if len(app.ai.mcp.activeAuthCancel) != 0 {
		t.Fatalf("expected activeAuthCancel cleared after cancel, got %d", len(app.ai.mcp.activeAuthCancel))
	}
	// Drain any late postUI callback from cancelled CLI goroutine and confirm zero error toasts added.
	drainDeadline := time.After(500 * time.Millisecond)
drainLoop:
	for {
		select {
		case fn := <-callbacks:
			fn()
		case <-drainDeadline:
			break drainLoop
		}
	}
	if len(app.pendingToasts) != beforeToasts {
		t.Fatalf("cancelled MCP auth must silently discard stale callback without error toast; toasts=%+v", app.pendingToasts[beforeToasts:])
	}
}

func TestMCPRecoveryNarrowEscReturnsFocusToOverflowTrigger(t *testing.T) {
	bk := &mcpTestBackend{id: "claude_mock", name: "Claude Mock", kind: ai.BackendClaudeCLI}
	app, sess := setupMCPTestSession(t, bk)
	app.ai.width = 300

	longName := "enterprise-devops-production-gateway-mcp"
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, longName, ai.MCPErrorOAuthExpired, "OAuth token expired", nil)

	var handleFocused bool
	view := func(c *ui.Context) {
		app.view(c)
		handleFocused = app.ai.mcp.overflowHandle.Focused(c)
	}

	tt := ui.NewTester(view, 1280, 840)
	tt.Frame()
	tt.Advance(200 * time.Millisecond)
	tt.Frame()

	moreLabel := "更多操作 " + longName
	chatClick(t, tt, moreLabel)
	if app.ai.mcp.openOverflowCard == "" || app.ai.mcp.lastOverflowCard != app.ai.mcp.openOverflowCard {
		t.Fatalf("expected openOverflowCard and lastOverflowCard set, got open=%q last=%q", app.ai.mcp.openOverflowCard, app.ai.mcp.lastOverflowCard)
	}

	// Move focus away from the '⋯' trigger into the composer before pressing Esc.
	chatClick(t, tt, "对话输入框")
	if tt.Focused(moreLabel) || handleFocused {
		t.Fatalf("expected focus to leave '⋯' after focusing composer")
	}

	// Esc closes the inline tray AND returns focus directly to the '⋯' trigger.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.ai.mcp.openOverflowCard != "" || tt.HasText("在终端登录") {
		t.Fatalf("expected Esc to close inline tray, openOverflowCard=%q", app.ai.mcp.openOverflowCard)
	}
	if !tt.Focused(moreLabel) || !handleFocused {
		t.Fatalf("expected Esc to return keyboard focus to '⋯' trigger (tt.Focused=%v handleFocused=%v)", tt.Focused(moreLabel), handleFocused)
	}

	// Extra frame with closed tray remains stable and keeps handle valid.
	tt.Frame()
	if !tt.Focused(moreLabel) || !handleFocused {
		t.Fatalf("expected focus on '⋯' trigger to persist on follow-up frame (tt.Focused=%v handleFocused=%v)", tt.Focused(moreLabel), handleFocused)
	}
}

func TestAIMCPPopoverEscDoesNotCancelPendingQuestion(t *testing.T) {
	bk := &mcpTestBackend{id: "claude_mock", name: "Claude Mock", kind: ai.BackendClaudeCLI}
	app, sess := setupMCPTestSession(t, bk)
	app.ai.width = 420

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	ansCh := make(chan string, 1)
	go func() {
		ans, _ := app.ai.mgr.Broker().RequestQuestion(ctx, ai.PendingQuestion{
			SessionID: sess.ID,
			Header:    "确认目标",
			Question:  "选择部署环境？",
			Options:   []ai.QuestionOption{{Label: "staging"}, {Label: "prod"}},
		})
		ansCh <- ans
	}()
	waitDeadline := time.Now().Add(2 * time.Second)
	for app.ai.mgr.PendingQuestion(sess.ID) == nil && time.Now().Before(waitDeadline) {
		time.Sleep(time.Millisecond)
	}
	if app.ai.mgr.PendingQuestion(sess.ID) == nil {
		t.Fatal("expected active pending question")
	}

	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()
	if !tt.HasText("选择部署环境？") {
		t.Fatalf("expected pending question card visible; texts=%v", tt.Texts())
	}

	// Open /mcp popover alongside the active pending question.
	app.ai.popover = "mcp"
	tt.Frame()
	if !tt.HasText("MCP 服务器") {
		t.Fatalf("expected /mcp popover visible; texts=%v", tt.Texts())
	}

	// Pressing Esc closes ONLY the /mcp popover and MUST NOT cancel pendingQ with "".
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.ai.popover != "" {
		t.Fatalf("expected Esc to close /mcp popover, got %q", app.ai.popover)
	}
	if app.ai.mgr.PendingQuestion(sess.ID) == nil {
		t.Fatal("Esc over /mcp popover MUST NOT resolve/cancel pending question")
	}
	select {
	case got := <-ansCh:
		t.Fatalf("pending question unexpectedly resolved with %q on Esc over /mcp popover", got)
	default:
	}

	// Cleanly resolve pending question.
	app.ai.mgr.ResolveQuestion(sess.ID, "staging")
	select {
	case got := <-ansCh:
		if got != "staging" {
			t.Fatalf("expected resolved answer 'staging', got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pending question resolution")
	}
}

func TestAIMCPCancelAllAuthOpsOnWindowClose(t *testing.T) {
	var cancel1Called, cancel2Called atomic.Bool
	var term101Code, term102Code, term99Calls atomic.Int32
	term101Code.Store(999)
	term102Code.Store(999)

	regular := &termSession{id: 1, name: "zsh", opID: 0}
	exited := &termSession{
		id:             2,
		name:           "MCP Auth Done",
		opID:           99,
		keepOpenOnExit: true,
		onExit:         func(int) { term99Calls.Add(1) },
	}
	exited.recordExit(0)

	running101 := &termSession{
		id:             3,
		name:           "MCP Auth 101",
		opID:           101,
		keepOpenOnExit: true,
		onExit:         func(code int) { term101Code.Store(int32(code)) },
	}
	running102 := &termSession{
		id:             4,
		name:           "MCP Auth 102",
		opID:           102,
		keepOpenOnExit: true,
		onExit:         func(code int) { term102Code.Store(int32(code)) },
	}

	app := &App{
		termSessions: []*termSession{regular, exited, running101, running102},
		activeTermID: 4,
	}
	app.ai.mcp.activeAuthCancel = map[uint64]context.CancelFunc{
		1: func() { cancel1Called.Store(true) },
		2: func() { cancel2Called.Store(true) },
	}

	app.cancelAllMCPAuthOps()

	if !cancel1Called.Load() || !cancel2Called.Load() {
		t.Fatalf("expected all background auth cancel funcs invoked, got c1=%v c2=%v", cancel1Called.Load(), cancel2Called.Load())
	}
	if len(app.ai.mcp.activeAuthCancel) != 0 {
		t.Fatalf("expected activeAuthCancel map cleared, got %d", len(app.ai.mcp.activeAuthCancel))
	}
	if !running101.exited.Load() || running101.exitCode.Load() != -1 || term101Code.Load() != -1 {
		t.Fatalf("expected running auth terminal 101 cancelled with -1, got exited=%v code=%d cb=%d",
			running101.exited.Load(), running101.exitCode.Load(), term101Code.Load())
	}
	if !running102.exited.Load() || running102.exitCode.Load() != -1 || term102Code.Load() != -1 {
		t.Fatalf("expected running auth terminal 102 cancelled with -1, got exited=%v code=%d cb=%d",
			running102.exited.Load(), running102.exitCode.Load(), term102Code.Load())
	}
	if app.hasRunningMCPAuthTerminal(101) || app.hasRunningMCPAuthTerminal(102) {
		t.Fatal("expected zero running MCP auth terminals after cancelAllMCPAuthOps")
	}
	if term99Calls.Load() != 0 || exited.exitCode.Load() != 0 {
		t.Fatalf("expected already-exited auth terminal untouched, calls=%d code=%d", term99Calls.Load(), exited.exitCode.Load())
	}
	if len(app.termSessions) != 2 || app.findTermSession(1) == nil || app.findTermSession(2) == nil {
		t.Fatalf("expected regular shell and already-exited terminal kept, remaining=%d", len(app.termSessions))
	}
}

func TestAIMCPWorkspaceSwitchIsolatesOpSeqAndCallbacks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub used for fake claude CLI")
	}
	tmpDir := t.TempDir()
	releaseA := filepath.Join(tmpDir, "release-a")
	releaseB := filepath.Join(tmpDir, "release-b")
	fakeBinA := filepath.Join(tmpDir, "fake-claude-a")
	fakeBinB := filepath.Join(tmpDir, "fake-claude-b")
	for _, pair := range [][2]string{{fakeBinA, releaseA}, {fakeBinB, releaseB}} {
		script := "#!/bin/sh\nwhile [ ! -f \"" + pair[1] + "\" ]; do sleep 0.01; done\nexit 0\n"
		if err := os.WriteFile(pair[0], []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	app := chatTestApp(t)
	callbacks := make(chan func(), 32)
	app.testPostUIHook = func(fn func()) { callbacks <- fn }

	// Workspace A: start background auth -> gets opSeq = 1.
	cbA := &ai.ClaudeCLIBackend{BinaryPath: fakeBinA}
	app.ai.mgr.RegisterBackend(cbA)
	sessA := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sessA.ID, func(s *ai.Session) {
		s.BackendID = cbA.ID()
		s.BackendKind = ai.BackendClaudeCLI
	})
	app.ai.mgr.RecordMCPAuthIncident(sessA.ID, "devops-a", ai.MCPErrorOAuthExpired, "token expired A", nil)

	origMgrA := app.ai.mgr
	origGenA := app.ai.mcp.workspaceGen
	origExtGenA := app.extMCP.workspaceGen
	app.startMCPAuthFlow(sessA.ID, "devops-a", false)

	// Drain Workspace A's BeginMCPAuth callback -> launches CLI A and registers opSeq=1.
	select {
	case fn := <-callbacks:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Workspace A BeginMCPAuth callback")
	}
	if _, ok := app.ai.mcp.activeAuthCancel[1]; !ok {
		t.Fatalf("expected Workspace A opSeq=1 registered in activeAuthCancel, got %v", app.ai.mcp.activeAuthCancel)
	}

	// Switch workspace -> cancels Workspace A ops, bumps workspaceGen, creates fresh Manager B.
	app.resetAIForWorkspaceSwitch()
	t.Cleanup(func() {
		if app.ai.mgr != nil && app.ai.mgr != origMgrA {
			app.ai.mgr.Close()
		}
	})
	if app.ai.mcp.workspaceGen != origGenA+1 {
		t.Fatalf("expected workspaceGen bumped %d -> %d, got %d", origGenA, origGenA+1, app.ai.mcp.workspaceGen)
	}
	if app.extMCP.workspaceGen != origExtGenA+1 {
		t.Fatalf("expected extMCP.workspaceGen bumped %d -> %d, got %d", origExtGenA, origExtGenA+1, app.extMCP.workspaceGen)
	}
	if len(app.ai.mcp.activeAuthCancel) != 0 {
		t.Fatalf("expected Workspace A activeAuthCancel cleared on switch, got %d", len(app.ai.mcp.activeAuthCancel))
	}

	// Workspace B: start background auth -> ALSO gets opSeq = 1 on fresh Manager B!
	cbB := &ai.ClaudeCLIBackend{BinaryPath: fakeBinB}
	app.ai.mgr.RegisterBackend(cbB)
	sessB := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sessB.ID, func(s *ai.Session) {
		s.BackendID = cbB.ID()
		s.BackendKind = ai.BackendClaudeCLI
	})
	app.ai.mgr.RecordMCPAuthIncident(sessB.ID, "devops-b", ai.MCPErrorOAuthExpired, "token expired B", nil)
	app.startMCPAuthFlow(sessB.ID, "devops-b", false)

	// Drain callbacks until Workspace B's opSeq=1 is active; any late Workspace A callbacks
	// arriving in the same queue MUST NOT delete Workspace B's opSeq=1 or emit Workspace A toasts!
	toastsBefore := len(app.pendingToasts)
	app.statusMsg = "workspace-b-clean"
	deadline := time.After(3 * time.Second)
	for len(app.ai.mcp.activeAuthCancel) == 0 {
		select {
		case fn := <-callbacks:
			fn()
		case <-deadline:
			t.Fatal("timed out waiting for Workspace B BeginMCPAuth callback")
		}
	}
	// Release Workspace A's file just in case and drain any late callbacks for 150ms.
	_ = os.WriteFile(releaseA, []byte("ok"), 0o644)
	drainUntil := time.After(150 * time.Millisecond)
drainA:
	for {
		select {
		case fn := <-callbacks:
			fn()
		case <-drainUntil:
			break drainA
		}
	}

	// Simulate an even later stale Workspace A finishMCPAuthAsync callback targeting opSeq=1.
	staleBindingA := ai.MCPOpBinding{OpSeq: 1, SessionID: sessA.ID, BackendID: cbA.ID(), BackendKind: ai.BackendClaudeCLI}
	app.finishMCPAuthAsync(origMgrA, origGenA, staleBindingA, "devops-a", 0, nil)
	if app.ai.mcp.activeAuthCancel[1] == nil {
		t.Fatal("late Workspace A callback MUST NOT delete Workspace B's opSeq=1 cancel handle")
	}
	if len(app.pendingToasts) != toastsBefore {
		t.Fatalf("late Workspace A callback MUST NOT emit toasts in Workspace B; toasts=%+v", app.pendingToasts[toastsBefore:])
	}
	if strings.Contains(app.statusMsg, "devops-a") {
		t.Fatalf("late Workspace A callback polluted Workspace B statusMsg: %q", app.statusMsg)
	}

	// Now release Workspace B's CLI and verify Workspace B completes cleanly!
	if err := os.WriteFile(releaseB, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	doneDeadline := time.After(5 * time.Second)
	for {
		select {
		case fn := <-callbacks:
			fn()
		case <-doneDeadline:
			t.Fatal("timed out waiting for Workspace B auth completion")
		}
		snapB := app.ai.mgr.MCPSnapshot(sessB.ID)
		var finished bool
		for _, srv := range snapB.Servers {
			if srv.Name == "devops-b" && srv.AuthOp == nil && srv.Status == ai.MCPStatusAuthorizedPendingReload {
				finished = true
			}
		}
		if finished {
			break
		}
	}
	if len(app.ai.mcp.activeAuthCancel) != 0 {
		t.Fatalf("expected Workspace B cancel handle cleaned up on completion, got %d", len(app.ai.mcp.activeAuthCancel))
	}
}

func TestMCPRecoveryMultiIncidentBoundedHeightPreservesComposerInShortViewport(t *testing.T) {
	bk := &mcpTestBackend{id: "claude_mock", name: "Claude Mock", kind: ai.BackendClaudeCLI}
	app, sess := setupMCPTestSession(t, bk)
	app.ai.width = 300

	longDetail := strings.Repeat("upstream oauth2 gateway token expired and requires immediate re-authentication ", 4)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "devops-gateway", ai.MCPErrorOAuthExpired, longDetail, nil)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "billing-api", ai.MCPErrorStaticHeader401, longDetail, nil)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "sec-audit", ai.MCPErrorForbidden403, longDetail, []string{"read:ci", "deploy:prod", "audit:write"})
	app.addAIAttachment(ai.ContextAttachment{Kind: "file", Label: "main.go", Path: "main.go"})

	req := ai.PendingApproval{
		SessionID: sess.ID,
		ToolName:  "Bash",
		Category:  "exec",
		Provider:  "Claude CLI",
		Reason:    "核对测试命令",
		Command:   &ai.CommandContext{Text: "go test ./...", Directory: sess.WorkspaceRoot, TargetDir: sess.WorkspaceRoot},
	}
	ch := showCommandRequest(t, app, req)
	t.Cleanup(func() {
		if p := app.ai.mgr.PendingApproval(sess.ID); p != nil {
			app.ai.mgr.ResolveApprovalRequest(p, ai.DecisionDeny)
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
			}
		}
	})

	const winH float32 = 520
	tt := ui.NewTester(app.view, 900, int(winH))
	tt.Frame()
	tt.Advance(200 * time.Millisecond)
	tt.Frame()

	compRect, ok := tt.Find("对话输入框")
	if !ok {
		t.Fatalf("composer input not found in 300x520 viewport; texts=%v", tt.Texts())
	}
	if compRect.H < 40 || compRect.Y < 0 || compRect.Y+compRect.H > winH+1 {
		t.Fatalf("composer crushed or clipped out of short viewport (winH=%g): rect=%+v", winH, compRect)
	}
	pillRect, ok := tt.Find("MCP · 3 异常")
	if !ok {
		t.Fatalf("expected narrow MCP error pill visible in composer toolbar; texts=%v", tt.Texts())
	}
	if pillRect.Y+pillRect.H > winH+1 {
		t.Fatalf("composer toolbar clipped below short viewport (winH=%g): pill=%+v", winH, pillRect)
	}
	if app.ai.mcp.recoveryScroll.MaxY <= 0 {
		t.Fatalf("expected multi-incident recovery scroll container to cap height and enable vertical scroll, got MaxY=%g", app.ai.mcp.recoveryScroll.MaxY)
	}
}

func TestMCPPopoverViewBuildDoesNotTriggerUnsolicitedRefresh(t *testing.T) {
	bk := &mcpTestBackend{id: "claude_mock", name: "Claude Mock", kind: ai.BackendClaudeCLI}
	app, sess := setupMCPTestSession(t, bk)
	app.ai.width = 400
	app.ai.popover = "mcp"

	// SnapshotRev starts at 0 and autoRefreshedSess is nil: rendering aiMCPPopover
	// MUST remain 100% pure and NEVER start an unsolicited background refresh!
	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()
	tt.Frame()

	if app.ai.mcp.refreshingSession != "" {
		t.Fatalf("view build must NOT start background MCP refresh, got refreshingSession=%q", app.ai.mcp.refreshingSession)
	}
	if len(app.ai.mcp.autoRefreshedSess) != 0 {
		t.Fatalf("view build must NOT mutate autoRefreshedSess, got %v", app.ai.mcp.autoRefreshedSess)
	}
	if snap := app.ai.mgr.MCPSnapshot(sess.ID); snap.SnapshotRev != 0 {
		t.Fatalf("view build must NOT mutate MCP snapshot rev, got %d", snap.SnapshotRev)
	}
}

func TestMCPRecoveryUpdateCredsDeepLinksToServer(t *testing.T) {
	bk := &mcpTestBackend{id: "claude_mock", name: "Claude Mock", kind: ai.BackendClaudeCLI}
	app, sess := setupMCPTestSession(t, bk)
	app.ai.width = 400

	var openedServers []string
	app.ai.mcp.onOpenServerSettings = func(name string) {
		openedServers = append(openedServers, name)
	}

	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "billing-api", ai.MCPErrorStaticHeader401, "401 X-API-Key rejected", nil)
	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()

	chatClick(t, tt, "更新凭据")
	if !app.settingsOpen || app.settingsPage != "mcp" {
		t.Fatalf("expected Settings page 'mcp' open, got open=%v page=%q", app.settingsOpen, app.settingsPage)
	}
	if app.extMCP.focusedServerName != "billing-api" {
		t.Fatalf("expected extMCP.focusedServerName='billing-api', got %q", app.extMCP.focusedServerName)
	}
	if len(openedServers) != 1 || openedServers[0] != "billing-api" {
		t.Fatalf("expected '更新凭据' to deep-link to server 'billing-api', got %v", openedServers)
	}

	// `/mcp settings billing-api` also targets the named server directly.
	app.settingsOpen = false
	app.extMCP.focusedServerName = ""
	app.ai.input = "/mcp settings billing-api"
	app.submitAIComposer()
	if app.extMCP.focusedServerName != "billing-api" || len(openedServers) != 2 || openedServers[1] != "billing-api" {
		t.Fatalf("expected '/mcp settings billing-api' to target 'billing-api', got focused=%q opened=%v", app.extMCP.focusedServerName, openedServers)
	}
}

func TestMCPTerminalAuthSpawnFailureSurfacesTermErr(t *testing.T) {
	app := chatTestApp(t)
	callbacks := make(chan func(), 16)
	app.testPostUIHook = func(fn func()) { callbacks <- fn }

	cb := &ai.ClaudeCLIBackend{BinaryPath: filepath.Join(t.TempDir(), "missing-claude-cli")}
	app.ai.mgr.RegisterBackend(cb)
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = cb.ID()
		s.BackendKind = ai.BackendClaudeCLI
	})
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "devops", ai.MCPErrorOAuthExpired, "token expired", nil)

	// Anchor a binding directly and invoke launchMCPAuthAfterBegin with an unspawnable argv[0]
	// to test terminal.New immediate spawn failure surfacing termSess.err cleanly.
	binding := ai.MCPOpBinding{
		OpSeq:       77,
		BackendID:   cb.ID(),
		BackendKind: ai.BackendClaudeCLI,
		SessionID:   sess.ID,
		ViaTerminal: true,
	}
	// Create a real active AuthOp via BeginMCPAuth with an executable stub first, then swap argv[0]
	// to a missing binary so terminal.New fails with an explicit OS error string.
	stubBin := filepath.Join(t.TempDir(), "stub-claude")
	if err := os.WriteFile(stubBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cb.BinaryPath = stubBin
	realBinding, _, workDir, err := app.ai.mgr.BeginMCPAuth(sess.ID, "devops", true)
	if err != nil {
		t.Fatalf("BeginMCPAuth: %v", err)
	}
	binding = realBinding
	missingBin := filepath.Join(t.TempDir(), "definitely-missing-mcp-cli")
	app.launchMCPAuthAfterBegin(app.ai.mgr, app.ai.mcp.workspaceGen, binding, "devops", []string{missingBin, "mcp", "login", "devops"}, workDir, true)

	// Drain any queued terminal exit postUI callback and confirm it never overwrites with exit code -1.
	for len(callbacks) > 0 {
		(<-callbacks)()
	}

	if strings.TrimSpace(app.statusMsg) == "" || strings.Contains(app.statusMsg, "退出码 -1") || strings.Contains(app.statusMsg, "exit code -1") {
		t.Fatalf("expected statusMsg to surface actual terminal spawn error, got %q", app.statusMsg)
	}
	if len(app.pendingToasts) == 0 {
		t.Fatal("expected error toast for failed MCP auth terminal spawn")
	}
	lastToast := app.pendingToasts[len(app.pendingToasts)-1]
	if lastToast.Type != "error" || strings.Contains(lastToast.Description, "退出码 -1") || strings.TrimSpace(lastToast.Description) == "" {
		t.Fatalf("expected error toast surfacing termSess.err, got %+v", lastToast)
	}
	// AuthOp must be cancelled cleanly so UI is not stuck spinning.
	for _, srv := range app.ai.mgr.MCPSnapshot(sess.ID).Servers {
		if srv.Name == "devops" && srv.AuthOp != nil {
			t.Fatalf("expected AuthOp cleared after terminal spawn failure, got %+v", srv.AuthOp)
		}
	}
}

func TestMCPApprovalEnterGuardAllowsReadOnlyMCPAndBlocksPrompts(t *testing.T) {
	bk := &mcpTestBackend{id: "claude_mock", name: "Claude Mock", kind: ai.BackendClaudeCLI}
	app, sess := setupMCPTestSession(t, bk)
	app.ai.width = 420
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "devops", ai.MCPErrorOAuthExpired, "token expired", nil)

	req := ai.PendingApproval{
		SessionID: sess.ID,
		ToolName:  "Bash",
		Category:  "exec",
		Provider:  "Claude CLI",
		Reason:    "核对测试命令",
		Command:   &ai.CommandContext{Text: "go test ./...", Directory: sess.WorkspaceRoot, TargetDir: sess.WorkspaceRoot},
	}
	ch := showCommandRequest(t, app, req)
	t.Cleanup(func() {
		if p := app.ai.mgr.PendingApproval(sess.ID); p != nil {
			app.ai.mgr.ResolveApprovalRequest(p, ai.DecisionDeny)
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
			}
		}
	})

	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()

	// 1. Slash palette Enter on `/review` during pending approval MUST be blocked (no LLM turn).
	chatClick(t, tt, "对话输入框")
	tt.Type("/review")
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if bk.turns.Load() != 0 {
		t.Fatalf("slash palette Enter on /review during pending approval must not send LLM turn; turns=%d", bk.turns.Load())
	}
	if app.ai.mgr.PendingApproval(sess.ID) == nil {
		t.Fatal("slash palette Enter must not resolve pending approval")
	}

	// 2. Slash palette Enter on `/mcp` during pending approval opens read-only /mcp popover cleanly.
	app.ai.input = ""
	app.ai.lastObservedInput = ""
	app.ai.popover = ""
	tt.Frame()
	chatClick(t, tt, "对话输入框")
	tt.Type("/mcp")
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if app.ai.popover != "mcp" {
		t.Fatalf("expected slash palette Enter on /mcp during pending approval to open /mcp popover, got %q", app.ai.popover)
	}
	if app.ai.mgr.PendingApproval(sess.ID) == nil || bk.turns.Load() != 0 {
		t.Fatalf("read-only /mcp must preserve pending approval and send 0 turns")
	}

	// 3. Paste-then-Enter on `/mcp status` (popover == "") during pending approval opens /mcp popover.
	app.ai.popover = ""
	app.ai.input = "/mcp status"
	app.ai.lastObservedInput = "/mcp status"
	tt.Frame()
	chatClick(t, tt, "对话输入框")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if app.ai.popover != "mcp" {
		t.Fatalf("expected pasted '/mcp status' + Enter during pending approval to open /mcp popover, got %q", app.ai.popover)
	}
	if app.ai.mgr.PendingApproval(sess.ID) == nil || bk.turns.Load() != 0 {
		t.Fatalf("pasted '/mcp status' must preserve pending approval and send 0 turns")
	}

	// 4. Paste-then-Enter on plain prompt during pending approval MUST be blocked.
	app.ai.popover = ""
	app.ai.input = "please deploy now"
	app.ai.lastObservedInput = "please deploy now"
	tt.Frame()
	chatClick(t, tt, "对话输入框")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if bk.turns.Load() != 0 || app.ai.mgr.PendingApproval(sess.ID) == nil {
		t.Fatalf("pasted plain prompt + Enter during pending approval must be blocked; turns=%d", bk.turns.Load())
	}
}

func TestMCPHonestCompletionToastTonesAndBackendSlashHints(t *testing.T) {
	app := chatTestApp(t)

	// 1. Non-nil error -> warning toast, NEVER success.
	app.pendingToasts = nil
	app.reportMCPAuthResult("devops", ai.MCPSessionSnapshot{}, "reconnect failed", errors.New("boom"))
	if len(app.pendingToasts) != 1 || app.pendingToasts[0].Type != "warning" {
		t.Fatalf("expected warning toast on error, got %+v", app.pendingToasts)
	}

	// 2. Nil error with unverified/missing server -> warning toast, NEVER success.
	app.pendingToasts = nil
	app.reportMCPAuthResult("devops", ai.MCPSessionSnapshot{}, "", nil)
	if len(app.pendingToasts) != 1 || app.pendingToasts[0].Type != "warning" {
		t.Fatalf("expected warning toast when server not verified connected, got %+v", app.pendingToasts)
	}

	// 3. Nil error with authorized-pending-reload -> info toast, NEVER green success.
	app.pendingToasts = nil
	app.reportMCPAuthResult("devops", ai.MCPSessionSnapshot{
		Servers: []ai.MCPServerStatus{{Name: "devops", Status: ai.MCPStatusAuthorizedPendingReload}},
	}, "待重载", nil)
	if len(app.pendingToasts) != 1 || app.pendingToasts[0].Type != "info" {
		t.Fatalf("expected info toast for authorized-pending-reload, got %+v", app.pendingToasts)
	}

	// 4. Nil error with verified connected server -> green success toast.
	app.pendingToasts = nil
	app.reportMCPAuthResult("devops", ai.MCPSessionSnapshot{
		Servers: []ai.MCPServerStatus{{Name: "devops", Status: ai.MCPStatusConnected}},
	}, "已连接", nil)
	if len(app.pendingToasts) != 1 || app.pendingToasts[0].Type != "success" {
		t.Fatalf("expected success toast only when server verified connected, got %+v", app.pendingToasts)
	}

	// 5. Backend-specific /mcp slash hints include settings and match each backend's capabilities.
	directHint, _ := app.mcpSlashCommandHints(ai.Session{BackendID: "openai_direct", BackendKind: ai.BackendOpenAICompat})
	if !strings.Contains(directHint, "settings") || strings.Contains(directHint, "reconnect") {
		t.Fatalf("Direct API hint should list status|settings without reconnect, got %q", directHint)
	}
	codexHint, _ := app.mcpSlashCommandHints(ai.Session{BackendID: "acp:codex-acp", BackendKind: ai.BackendACP})
	if !strings.Contains(codexHint, "settings") || strings.Contains(codexHint, "disable") || strings.Contains(codexHint, "reconnect <") {
		t.Fatalf("Codex hint should list bare reconnect + settings without disable, got %q", codexHint)
	}
	claudeHint, _ := app.mcpSlashCommandHints(ai.Session{BackendID: "claude_cli", BackendKind: ai.BackendClaudeCLI})
	for _, want := range []string{"status", "auth", "reconnect", "disable", "enable", "logout", "settings"} {
		if !strings.Contains(claudeHint, want) {
			t.Fatalf("Claude hint missing %q: %q", want, claudeHint)
		}
	}
}

func TestMCPReloadTimeoutMatchesBackendContract(t *testing.T) {
	if mcpCodexReloadTimeout < 40*time.Second {
		t.Fatalf("expected mcpCodexReloadTimeout >= 40s (above codex-acp's 30s startup wait), got %v", mcpCodexReloadTimeout)
	}
	if got := mcpReloadTimeoutForBackend(ai.BackendACP, ""); got < 40*time.Second || got != mcpCodexReloadTimeout {
		t.Fatalf("expected BackendACP bare reload timeout >= 40s (mcpCodexReloadTimeout=%v), got %v", mcpCodexReloadTimeout, got)
	}
	if got := mcpReloadTimeoutForBackend(ai.BackendACP, "devops"); got != mcpCodexReloadTimeout {
		t.Fatalf("expected BackendACP timeout %v, got %v", mcpCodexReloadTimeout, got)
	}
	if got := mcpReloadTimeoutForBackend(ai.BackendClaudeCLI, "devops"); got != mcpControlOpTimeout {
		t.Fatalf("expected single-server Claude reconnect to keep mcpControlOpTimeout (%v), got %v", mcpControlOpTimeout, got)
	}
	if got := mcpReloadTimeoutForBackend(ai.BackendClaudeCLI, ""); got != mcpCodexReloadTimeout {
		t.Fatalf("expected bare reload timeout %v when serverName is empty, got %v", mcpCodexReloadTimeout, got)
	}
	if got := mcpReloadTimeoutForBackend("", ""); got != mcpCodexReloadTimeout {
		t.Fatalf("expected empty backend/server bare reload timeout %v, got %v", mcpCodexReloadTimeout, got)
	}
}

func TestMCPRecoveryAndPopoverDeepLinkPassesConfigPathAndScope(t *testing.T) {
	app := chatTestApp(t)
	app.ai.width = 400
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = "claude_cli"
		s.BackendKind = ai.BackendClaudeCLI
	})

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	userClaudePath := filepath.Join(home, ".claude.json")
	projectMCPPath := filepath.Join(sess.WorkspaceRoot, ".mcp.json")

	// Define same-name "billing-api" in BOTH user (~/.claude.json) and project (<root>/.mcp.json)
	// so project scope takes precedence, while "sec-audit" lives only in user scope.
	userCfg, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"billing-api": map[string]any{
				"type":    "http",
				"url":     "https://user-billing.example.com/mcp",
				"headers": map[string]string{"X-API-Key": "${USER_BILLING_KEY}"},
			},
			"sec-audit": map[string]any{
				"type": "http",
				"url":  "https://user-audit.example.com/mcp",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userClaudePath, userCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	projCfg, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"billing-api": map[string]any{
				"type":    "http",
				"url":     "https://project-billing.example.com/mcp",
				"headers": map[string]string{"X-API-Key": "${PROJECT_BILLING_KEY}"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectMCPPath, projCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	// Static JSON refresh populates ConfigPath & Scope on session snapshot (zero subprocesses).
	snap, err := app.ai.mgr.RefreshMCPStatus(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("RefreshMCPStatus: %v", err)
	}
	billingSrv, ok := mcpServerStatusInSnapshot(snap, "billing-api")
	if !ok || billingSrv.ConfigPath != projectMCPPath || billingSrv.Scope != "project" {
		t.Fatalf("expected billing-api resolved to project .mcp.json (%q, project), got ok=%v srv=%+v", projectMCPPath, ok, billingSrv)
	}
	auditSrv, ok := mcpServerStatusInSnapshot(snap, "sec-audit")
	if !ok || auditSrv.ConfigPath != userClaudePath || auditSrv.Scope != "user" {
		t.Fatalf("expected sec-audit resolved to user .claude.json (%q, user), got ok=%v srv=%+v", userClaudePath, ok, auditSrv)
	}

	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "billing-api", ai.MCPErrorStaticHeader401, "401 X-API-Key rejected", nil)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "sec-audit", ai.MCPErrorForbidden403, "403 insufficient_scope", []string{"read:audit"})

	type deepLinkCall struct {
		name       string
		configPath string
		scope      string
	}
	var calls []deepLinkCall
	app.ai.mcp.onOpenServerSettingsSource = func(name, configPath, scope string) {
		calls = append(calls, deepLinkCall{name: name, configPath: configPath, scope: scope})
	}

	tt := ui.NewTester(app.view, 1280, 900)
	tt.Frame()

	// 1. Recovery card "更新凭据" (static-header-401) passes exact project ConfigPath & Scope.
	chatClick(t, tt, "更新凭据")
	if !app.settingsOpen || app.settingsPage != "mcp" {
		t.Fatalf("expected Settings page 'mcp' open, got open=%v page=%q", app.settingsOpen, app.settingsPage)
	}
	wantBilling := deepLinkCall{name: "billing-api", configPath: projectMCPPath, scope: "project"}
	if len(calls) != 1 || calls[0] != wantBilling {
		t.Fatalf("static-header-401 recovery card deep-link = %+v, want [%+v]", calls, wantBilling)
	}

	// 2. Recovery card "查看设置" (forbidden-403) passes exact user ConfigPath & Scope.
	app.settingsOpen = false
	tt.Frame()
	chatClick(t, tt, "查看设置")
	wantAudit := deepLinkCall{name: "sec-audit", configPath: userClaudePath, scope: "user"}
	if len(calls) != 2 || calls[1] != wantAudit {
		t.Fatalf("forbidden-403 recovery card deep-link = %+v, want last=%+v", calls, wantAudit)
	}

	// Dismiss recovery cards so popover row buttons are clicked unambiguously.
	app.settingsOpen = false
	tt.Frame()
	chatClick(t, tt, "忽略 billing-api")
	chatClick(t, tt, "忽略 sec-audit")

	// 3. Popover row "改凭据" (static-header-401) passes exact project ConfigPath & Scope.
	app.ai.popover = "mcp"
	tt.Frame()
	chatClick(t, tt, "改凭据")
	if app.ai.popover != "" {
		t.Fatalf("expected popover closed after clicking '改凭据', got %q", app.ai.popover)
	}
	if len(calls) != 3 || calls[2] != wantBilling {
		t.Fatalf("popover row '改凭据' deep-link = %+v, want last=%+v", calls, wantBilling)
	}

	// 4. Popover row "查看设置" (forbidden-403) passes exact user ConfigPath & Scope.
	app.settingsOpen = false
	app.ai.popover = "mcp"
	tt.Frame()
	chatClick(t, tt, "查看设置")
	if app.ai.popover != "" {
		t.Fatalf("expected popover closed after clicking popover '查看设置', got %q", app.ai.popover)
	}
	if len(calls) != 4 || calls[3] != wantAudit {
		t.Fatalf("popover row '查看设置' deep-link = %+v, want last=%+v", calls, wantAudit)
	}

	// 5. `/mcp settings billing-api` resolves session snapshot ConfigPath & Scope cleanly.
	app.settingsOpen = false
	app.ai.input = "/mcp settings billing-api"
	app.submitAIComposer()
	if len(calls) != 5 || calls[4] != wantBilling {
		t.Fatalf("/mcp settings billing-api deep-link = %+v, want last=%+v", calls, wantBilling)
	}

	// 6. `/mcp settings unknown-srv` falls back cleanly with empty ConfigPath & Scope.
	app.settingsOpen = false
	app.ai.input = "/mcp settings unknown-srv"
	app.submitAIComposer()
	wantUnknown := deepLinkCall{name: "unknown-srv", configPath: "", scope: ""}
	if len(calls) != 6 || calls[5] != wantUnknown {
		t.Fatalf("/mcp settings unknown-srv deep-link = %+v, want last=%+v", calls, wantUnknown)
	}
}
