package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/gotools"
	"gode/internal/keymap"
)

type fakeUIAIBackend struct {
	id   string
	name string
	eng  *engine.Engine
	brk  *ai.ApprovalBroker
	path string
}

func (f *fakeUIAIBackend) ID() string           { return f.id }
func (f *fakeUIAIBackend) Name() string         { return f.name }
func (f *fakeUIAIBackend) Kind() ai.BackendKind { return ai.BackendOpenAICompat }
func (f *fakeUIAIBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{
		SupportsTokenCount:  true,
		SupportsDirectTools: true,
		PermissionModeLabel: "缓冲审阅 · 直连引擎",
	}
}

func (f *fakeUIAIBackend) RunTurn(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	// 1. Two consecutive read-only tools -> should collapse into ONE grouped summary line!
	emit(ai.Event{
		Kind:        ai.EventToolStart,
		ToolCallID:  "ro-1",
		ToolName:    "editor_read",
		DisplayVerb: "读取文件",
		Target:      "main.go",
		FilePath:    "main.go",
		ReadOnly:    true,
	})
	emit(ai.Event{
		Kind:       ai.EventToolDone,
		ToolCallID: "ro-1",
		ToolName:   "editor_read",
		ReadOnly:   true,
		Output:     "package main",
	})
	emit(ai.Event{
		Kind:        ai.EventToolStart,
		ToolCallID:  "ro-2",
		ToolName:    "workspace_search",
		DisplayVerb: "搜索工作区",
		Target:      "value",
		ReadOnly:    true,
	})
	emit(ai.Event{
		Kind:       ai.EventToolDone,
		ToolCallID: "ro-2",
		ToolName:   "workspace_search",
		ReadOnly:   true,
		Output:     "main.go:4",
	})

	// 2. Edit live buffer (protected by Pre-Turn Checkpoint -> preserves user's unsaved edit!).
	emit(ai.Event{
		Kind:        ai.EventToolStart,
		ToolCallID:  "ed-1",
		ToolName:    "editor_edit",
		DisplayVerb: "修改文件",
		Target:      "main.go",
		FilePath:    "main.go",
		ReadOnly:    false,
	})
	_, err := f.eng.EditFile(ctx, engine.EditRequest{
		Path:    "main.go",
		OldText: "return 1",
		NewText: "return 99",
		Save:    false,
	})
	emit(ai.Event{
		Kind:         ai.EventToolDone,
		ToolCallID:   "ed-1",
		ToolName:     "editor_edit",
		FilePath:     "main.go",
		IsError:      err != nil,
		AddedLines:   1,
		DeletedLines: 1,
	})

	// 3. Pause on Sticky Approval Card for go_test_run!
	emit(ai.Event{
		Kind:        ai.EventToolStart,
		ToolCallID:  "tst-1",
		ToolName:    "go_test_run",
		DisplayVerb: "运行测试",
		Target:      "./...",
		ReadOnly:    false,
	})
	apprErr := f.brk.Request(ctx, ai.PendingApproval{
		SessionID: req.SessionID,
		ToolName:  "go_test_run",
		Category:  "test",
		Verb:      "运行测试",
		Target:    "go test ./...",
		Reason:    "执行 Go 工具链命令",
	})
	emit(ai.Event{
		Kind:       ai.EventToolDone,
		ToolCallID: "tst-1",
		ToolName:   "go_test_run",
		IsError:    apprErr != nil,
		Output:     "PASS",
	})

	emit(ai.Event{Kind: ai.EventTextDelta, Text: "已修复 `main.go:4` 的返回值并完成验证。"})
	emit(ai.Event{Kind: ai.EventUsage, InputTokens: 840, OutputTokens: 160})
	emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
	return nil
}

func TestAISidebarTogglePopoversAndSmallScreenAutoCollapse(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mainPath := filepath.Join(ws, "main.go")
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(mainPath, []byte("package main\n\nfunc value() int { return 1 }\n"), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.openFileTab(mainPath)

	// Narrow window (< 1360px): opening AI sidebar via ToggleAI shortcut should auto-collapse left file tree!
	tt := ui.NewTester(app.view, 1240, 820)
	tt.Frame()
	if !app.showSidebar {
		t.Fatal("expected file tree sidebar open initially")
	}

	aiMods, aiKey := testActionStroke(t, app, keymap.ActionToggleAI)
	tt.Key(aiMods, aiKey)
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	if !app.ai.show {
		t.Fatalf("expected %s to open AI Agent sidebar", keymap.FormatStroke(aiMods, aiKey))
	}
	if app.showSidebar {
		t.Fatal("expected narrow window (<1360px) to auto-collapse left file tree when opening AI sidebar")
	}
	if !tt.HasText("Gode 原生 AI Agent") {
		t.Fatalf("expected AI sidebar empty launchpad; texts=%v", tt.Texts())
	}

	// 1. Unified Session Settings Popover (Model + full Effort incl. xhigh + Fast Mode + Plan + Permission)
	if err := tt.Click("缓冲审阅"); err != nil {
		t.Fatalf("click unified session settings pill: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("Opus") || !tt.HasText("xhigh") || !tt.HasText("max") || !tt.HasText("Fast 模式") || !tt.HasText("Plan 模式") {
		t.Fatalf("expected unified session settings options; texts=%v", tt.Texts())
	}
	if err := tt.Click("Opus"); err != nil {
		t.Fatalf("select Opus model: %v", err)
	}
	tt.Frame()
	if err := tt.Click("xhigh"); err != nil {
		t.Fatalf("select xhigh effort: %v", err)
	}
	tt.Frame()
	if err := tt.Click("Fast 模式"); err != nil {
		t.Fatalf("toggle Fast Mode: %v", err)
	}
	tt.Frame()
	if snap := app.currentAISessionSnapshot(); snap == nil || snap.Model != "opus" || snap.Effort != "xhigh" || !ai.IsFastServiceTier(snap.ServiceTier) {
		t.Fatalf("expected model=opus effort=xhigh fast=on, got %+v", snap)
	}
	if app.cfg.AI.BackendModels["claude_cli"] != "opus" {
		t.Fatalf("expected BackendModels[claude_cli] persisted as opus, got %+v", app.cfg.AI.BackendModels)
	}

	// Dismiss settings popover, then use top-right compact Backend pill to switch to OpenAI preset!
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if err := tt.Click("Claude"); err != nil {
		t.Fatalf("click top-right Backend pill: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("OpenAI 兼容"); err != nil {
		t.Fatalf("select openai backend: %v", err)
	}
	tt.Frame()
	if app.cfg.AI.DefaultBackend != "openai" {
		t.Fatalf("DefaultBackend = %q, want openai", app.cfg.AI.DefaultBackend)
	}

	// Re-open unified Session Settings Popover on OpenAI backend -> verify gpt-5.4 & minimal/xhigh efforts!
	if err := tt.Click("缓冲审阅"); err != nil {
		t.Fatalf("open OpenAI session settings: %v", err)
	}
	tt.Frame()
	if !tt.HasText("gpt-5.4") || !tt.HasText("minimal") || !tt.HasText("xhigh") {
		t.Fatalf("expected OpenAI models & minimal..xhigh efforts; texts=%v", tt.Texts())
	}
	if err := tt.Click("gpt-5.4"); err != nil {
		t.Fatalf("select gpt-5.4: %v", err)
	}
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if snap := app.currentAISessionSnapshot(); snap == nil || snap.Model != "gpt-5.4" {
		t.Fatalf("expected model=gpt-5.4, got %+v", snap)
	}

	// Open Conversation List popover and verify workspace/all-projects tabs.
	if err := tt.Click("新对话"); err != nil {
		t.Fatalf("click sessions trigger: %v", err)
	}
	tt.Frame()
	if !tt.HasText("全部项目") {
		t.Fatalf("expected Conversation List popover scope tabs; texts=%v", tt.Texts())
	}
}

func TestAISidebarPermissionPickerAndSlashCommands(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mainPath := filepath.Join(ws, "main.go")
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(mainPath, []byte("package main\n\nfunc main() {}\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(ws, ".claude", "commands"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, ".claude", "commands", "deploy.md"), []byte("Deploy checklist\n"), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.openFileTab(mainPath)
	app.ai.show = true

	tt := ui.NewTester(app.view, 1480, 900)
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()

	// 1. 1-Click ⚡ Fast Mode button right in composer toolbar!
	if err := tt.Click("⚡"); err != nil {
		t.Fatalf("click composer Fast toggle: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if snap := app.currentAISessionSnapshot(); snap == nil || !ai.IsFastServiceTier(snap.ServiceTier) {
		t.Fatalf("expected Fast Mode ON after clicking ⚡, got %+v", snap)
	}

	// 2. Unified Session Settings Popover -> verify all 4 permission policies & select Auto!
	if err := tt.Click("缓冲审阅"); err != nil {
		t.Fatalf("click session settings pill: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("自动放行") || !tt.HasText("跳过确认 (YOLO)") || !tt.HasText("不询问（仅安全）") {
		t.Fatalf("expected all 4 permission policies in popover; texts=%v", tt.Texts())
	}
	if err := tt.Click("自动放行"); err != nil {
		t.Fatalf("select ApprovalAuto: %v", err)
	}
	tt.Frame()
	if snap := app.currentAISessionSnapshot(); snap == nil || snap.Approval != ai.ApprovalAuto {
		t.Fatalf("expected ApprovalAuto, got %+v", snap)
	}

	// 3. Typing `/` auto-opens Slash Command Palette (including /effort, /fast, and local .claude/commands/deploy.md)!
	app.ai.input = "/"
	tt.Frame()
	if app.ai.popover != "slash" {
		t.Fatalf("expected typing '/' to auto-open slash popover, got %q", app.ai.popover)
	}
	if !tt.HasText("/model") || !tt.HasText("/effort") || !tt.HasText("/fast") || !tt.HasText("/deploy") {
		t.Fatalf("expected built-in + local slash commands in palette; texts=%v", tt.Texts())
	}

	// Clicking `/plan` switches mode immediately to Plan!
	if err := tt.Click("/plan"); err != nil {
		t.Fatalf("click /plan: %v", err)
	}
	tt.Frame()
	if snap := app.currentAISessionSnapshot(); snap == nil || snap.Mode != ai.ModePlan {
		t.Fatalf("expected /plan to switch to ModePlan, got %+v", snap)
	}

	// Submitting `/model sonnet`, `/effort xhigh`, `/fast off`, `/perm bypass` directly updates session!
	app.ai.input = "/model sonnet"
	app.submitAIComposer()
	app.ai.input = "/effort xhigh"
	app.submitAIComposer()
	app.ai.input = "/fast off"
	app.submitAIComposer()
	app.ai.input = "/perm bypass"
	app.submitAIComposer()
	tt.Frame()
	if snap := app.currentAISessionSnapshot(); snap == nil || snap.Model != "sonnet" || snap.Effort != "xhigh" || ai.IsFastServiceTier(snap.ServiceTier) || snap.Approval != ai.ApprovalBypass || snap.Mode != ai.ModeAgent {
		t.Fatalf("expected model=sonnet effort=xhigh fast=off approval=bypass mode=agent, got %+v", snap)
	}

	// Submitting `/help` displays local help Markdown card in chat stream!
	app.ai.input = "/help"
	app.submitAIComposer()
	tt.Frame()
	if !tt.HasText("可用斜杠命令") {
		t.Fatalf("expected /help local Markdown note in chat stream; texts=%v", tt.Texts())
	}

	// 4. Typing `@main` auto-opens @ Context Picker, and clicking @main.go attaches chip & strips `@main`!
	app.ai.input = "看看 @main"
	tt.Frame()
	if app.ai.popover != "at" || app.ai.atQuery != "main" {
		t.Fatalf("expected typing '@main' to open at popover with query 'main', got pop=%q q=%q", app.ai.popover, app.ai.atQuery)
	}
	if err := tt.Click("@main.go"); err != nil {
		t.Fatalf("click @main.go in @ popover: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if len(app.ai.attachments) == 0 || app.ai.attachments[0].Path != "main.go" {
		t.Fatalf("expected main.go attached, got %+v", app.ai.attachments)
	}
	if strings.Contains(app.ai.input, "@main") {
		t.Fatalf("expected '@main' stripped from input after pick, got %q", app.ai.input)
	}
}

func TestAISidebarStreamingToolsApprovalCheckpointAndHunkReview(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mainPath := filepath.Join(ws, "main.go")
	diskSrc := "package main\n\nfunc value() int { return 1 }\n"
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(mainPath, []byte(diskSrc), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.openFileTab(mainPath)

	// User has an unsaved comment in the live buffer BEFORE the AI runs!
	tab := app.currentTab()
	userUnsaved := "package main\n\n// USER_UNSAVED_KEEP_ME\nfunc value() int { return 1 }\n"
	tab.doc.Buffer.Edit(editor.Edit{Start: 0, End: tab.doc.Buffer.Len(), Text: userUnsaved})

	fake := &fakeUIAIBackend{
		id:   "fake-ai",
		name: "Fake Direct AI",
		eng:  eng,
		brk:  app.ai.mgr.Broker(),
		path: mainPath,
	}
	app.ai.mgr.RegisterBackend(fake)
	app.ai.show = true
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = fake.ID()
		s.BackendKind = ai.BackendOpenAICompat
		s.Model = "fake-v1"
		s.Mode = ai.ModeAgent
		s.Approval = ai.ApprovalReview
	})

	tt := ui.NewTester(app.view, 1480, 900)
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()

	// Send prompt to fake backend.
	app.ai.input = "把 value 改成 99 并跑测试"
	app.submitAIComposer()

	// Wait for Sticky Approval Card to block on go_test_run!
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if app.ai.mgr.PendingApproval(sess.ID) != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	tt.Frame()
	if !tt.HasText("等待确认 · 运行测试") {
		t.Fatalf("expected Sticky Approval Card; texts=%v", tt.Texts())
	}
	if !tt.HasText("先处理确认") {
		t.Fatalf("expected composer Send button blocked while approval pending")
	}

	// Click Allow Once on Sticky Approval Card!
	allowLabel := "允许 (" + keymap.DisplayStroke("⌘↵") + ")"
	if err := tt.Click(allowLabel); err != nil {
		t.Fatalf("click allow approval (%q): %v; texts=%v", allowLabel, err, tt.Texts())
	}
	for time.Now().Before(deadline) {
		if !app.ai.mgr.IsRunning(sess.ID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	tt.Frame()
	tt.Frame()

	// Verify live buffer contains BOTH user's unsaved comment and AI's edit.
	if got := tab.doc.Buffer.String(); !strings.Contains(got, "return 99") || !strings.Contains(got, "USER_UNSAVED_KEEP_ME") {
		t.Fatalf("unexpected buffer after AI edit: %q", got)
	}
	// Verify Collapsible 1-Line Review Tray, token count, and Editor Inline Hunk Bar appeared!
	if !tt.HasText("1 文件待审阅") {
		t.Fatalf("expected collapsible 1-line Review Tray; texts=%v", tt.Texts())
	}
	if !tt.HasText("1.0k tok") {
		t.Fatalf("expected token count on direct API backend; texts=%v", tt.Texts())
	}
	if !tt.HasText("✓ 接受") || !tt.HasText("✕ 撤销") {
		t.Fatalf("expected inline per-hunk review controls in editor; texts=%v", tt.Texts())
	}
	if !tt.HasText("回到此处") {
		t.Fatalf("expected Pre-Turn Checkpoint Restore button on user message; texts=%v", tt.Texts())
	}

	// Click "回到此处" (Restore Checkpoint) and confirm user's unsaved edit is 100% preserved!
	if err := tt.Click("回到此处"); err != nil {
		t.Fatalf("click restore checkpoint: %v", err)
	}
	tt.Frame()
	if got := tab.doc.Buffer.String(); got != userUnsaved {
		t.Fatalf("after checkpoint restore got %q, want user's unsaved buffer %q", got, userUnsaved)
	}
}

func TestAIGodeEntriesSelectionTestsQuickFixAndSettings(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mainPath := filepath.Join(ws, "main.go")
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(mainPath, []byte("package main\n\nfunc Broken() int { return 0 }\n"), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.openFileTab(mainPath)

	tt := ui.NewTester(app.view, 1480, 900)
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()

	// 1. SendSelectionToAI sends active selection/line as @ chip to AI sidebar!
	selMods, selKey := testActionStroke(t, app, keymap.ActionSendSelectionToAI)
	tt.Key(selMods, selKey)
	tt.Frame()
	if !app.ai.show || len(app.ai.attachments) == 0 {
		t.Fatalf("expected %s to open AI sidebar and attach selection chip; show=%v att=%v", keymap.FormatStroke(selMods, selKey), app.ai.show, app.ai.attachments)
	}

	// 2. Failing test -> "AI 修复" button in Tests panel attaches failure context!
	app.ai.show = false
	app.ai.attachments = nil
	eng.SetLastTestReport(&gotools.TestReport{
		Failed: 1,
		Cases: []gotools.TestCaseResult{
			{Package: "demo", Name: "TestBroken", Status: "fail", Output: "main_test.go:12: want 42, got 0"},
		},
	})
	app.showBottom = true
	app.bottomTab = bottomTests
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("AI 修复") {
		t.Fatalf("expected AI 修复 button on failing test row; texts=%v", tt.Texts())
	}
	if err := tt.Click("AI 修复"); err != nil {
		t.Fatalf("click failing test AI 修复: %v", err)
	}
	tt.Frame()
	if !app.ai.show || len(app.ai.attachments) == 0 || !strings.Contains(app.ai.input, "TestBroken") {
		t.Fatalf("expected AI Fix to open AI sidebar with TestBroken context; show=%v input=%q att=%v", app.ai.show, app.ai.input, app.ai.attachments)
	}

	// 3. Quick Fix modal contains AI Quick Fix row!
	app.ai.show = false
	app.quickFixOpen = true
	app.quickFixItems = nil
	app.quickFixLoading = false
	tt.Frame()
	if err := tt.Click("使用 AI 修复当前位置代码"); err != nil {
		t.Fatalf("click quick fix AI row: %v", err)
	}
	tt.Frame()
	if !app.ai.show {
		t.Fatal("expected Quick Fix AI row to open AI sidebar")
	}

	// 4. Settings → AI & MCP page: verify all 4 independent sections & add DeepSeek preset!
	app.openSettings("mcp")
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("本机 Coding CLI（自动发现）") || !tt.HasText("Claude Code") || !tt.HasText("外部 Passenger MCP 网关（独立于内置 AI 侧栏）") {
		t.Fatalf("expected unified CLI & MCP settings sections; texts=%v", tt.Texts())
	}
	if err := tt.Click("+ DeepSeek"); err != nil {
		t.Fatalf("click DeepSeek template chip: %v", err)
	}
	tt.Frame()
	if err := tt.Click("保存预设"); err != nil {
		t.Fatalf("save DeepSeek preset: %v", err)
	}
	tt.Frame()
	added := app.cfg.AI.Presets[len(app.cfg.AI.Presets)-1]
	if !strings.HasPrefix(added.ID, "deepseek-") || app.ai.mgr.Backend(added.ID) == nil {
		t.Fatal("expected newly saved DeepSeek preset to register live backend immediately")
	}
}

func TestAISidebarACPBackendDiscoveryAndSettings(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.ai.show = true
	app.ai.mgr.SetDiscoveredACP([]ai.DiscoveredACP{
		{ID: "acp:antigravity", Name: "Antigravity", Binary: "agy", Path: "/usr/local/bin/agy", Args: []string{"acp", "--stdio"}, Source: "catalog", Enabled: true},
		{ID: "acp:cursor", Name: "Cursor Agent", Binary: "cursor-agent", Path: "/usr/local/bin/cursor-agent", Args: []string{"acp"}, Source: "catalog", Enabled: true},
	})

	tt := ui.NewTester(app.view, 1480, 900)
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()

	// 0. When ClaudeCLIBackend has probed live models, Session Settings shows exact versions & resolved IDs!
	if cb, ok := app.ai.mgr.Backend("claude_cli").(*ai.ClaudeCLIBackend); ok {
		cb.SetProbedModels([]ai.ModelOption{
			{ID: "opus", Label: "Opus 5.5", ResolvedID: "claude-opus-5-5", Badge: "默认", Efforts: []string{"low", "medium", "high", "xhigh", "max"}, FastTier: "fast"},
			{ID: "sonnet", Label: "Sonnet 5.5", ResolvedID: "claude-sonnet-5-5", Efforts: []string{"low", "medium", "high", "xhigh", "max"}},
		}, "claude-opus-5-5")
	}
	tt.Frame()
	if err := tt.Click("缓冲审阅"); err != nil {
		t.Fatalf("open Session Settings on probed Claude backend: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("Opus 5.5") || !tt.HasText("claude-opus-5-5") || !tt.HasText("Sonnet 5.5") || !tt.HasText("claude-sonnet-5-5") {
		t.Fatalf("expected exact Claude model versions & resolved IDs in Session Settings; texts=%v", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()

	// 1. Open top-right Backend Popover -> verify Claude Code, Antigravity & Cursor Agent appear in one unified CLI list!
	if err := tt.Click("Claude"); err != nil {
		t.Fatalf("click top-right Backend pill: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("本机 CLI（自动发现）") || !tt.HasText("Claude Code") || !tt.HasText("Antigravity") || !tt.HasText("Cursor Agent") || !tt.HasText("ACP") {
		t.Fatalf("expected unified local CLI list in backend popover; texts=%v", tt.Texts())
	}
	if err := tt.Click("Antigravity"); err != nil {
		t.Fatalf("select Antigravity ACP backend: %v", err)
	}
	tt.Frame()
	if app.cfg.AI.DefaultBackend != "acp:antigravity" {
		t.Fatalf("DefaultBackend = %q, want acp:antigravity", app.cfg.AI.DefaultBackend)
	}
	if snap := app.currentAISessionSnapshot(); snap == nil || snap.BackendKind != ai.BackendACP || snap.BackendID != "acp:antigravity" {
		t.Fatalf("expected active session switched to acp:antigravity, got %+v", snap)
	}

	// 2. Open Settings -> AI & MCP page -> verify Claude Code + ACP engines live in one unified list & Disable toggles work!
	app.openSettings("mcp")
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("本机 Coding CLI（自动发现）") || !tt.HasText("Claude Code") || !tt.HasText("Antigravity") || !tt.HasText("Cursor Agent") || !tt.HasText("测试连接") {
		t.Fatalf("expected unified local CLI list & Test Connection button in Settings; texts=%v", tt.Texts())
	}
	// First row is Claude Code: clicking Disable disables claude_cli!
	if err := tt.Click("禁用"); err != nil {
		t.Fatalf("click Disable on Claude Code row: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !app.cfg.AI.DisabledCLIs["claude_cli"] || app.ai.mgr.Backend("claude_cli") != nil {
		t.Fatalf("expected claude_cli disabled & unregistered, got disabled=%+v", app.cfg.AI.DisabledCLIs)
	}
	// Next remaining Disable button is Antigravity: clicking it disables acp:antigravity too!
	if err := tt.Click("禁用"); err != nil {
		t.Fatalf("click Disable on Antigravity row: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !app.cfg.AI.DisabledCLIs["acp:antigravity"] {
		t.Fatalf("expected acp:antigravity disabled in settings, got %+v", app.cfg.AI.DisabledCLIs)
	}
	if app.ai.mgr.Backend("acp:antigravity") != nil {
		t.Fatal("expected disabled ACP backend to be unregistered from Manager")
	}
}

func TestAISidebarImportProjectHistoryModal(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	otherWS := filepath.Join(t.TempDir(), "other-service")
	_ = os.MkdirAll(otherWS, 0o755)
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)

	// Prepare fake Claude + Codex local history directories.
	claudeDir := filepath.Join(t.TempDir(), "claude-proj")
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	_ = os.MkdirAll(filepath.Join(claudeDir, "-ws"), 0o755)
	_ = os.MkdirAll(filepath.Join(claudeDir, "-other"), 0o755)
	_ = os.MkdirAll(filepath.Join(codexHome, "sessions", "2026", "12", "08"), 0o755)

	uuidCur := "12345678-1234-1234-1234-1234567890ab"
	_ = os.WriteFile(filepath.Join(claudeDir, "-ws", uuidCur+".jsonl"), []byte(
		`{"type":"user","sessionId":"`+uuidCur+`","cwd":"`+filepath.ToSlash(ws)+`","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"优化当前项目缓存命中率"}}`+"\n"+
			`{"type":"assistant","sessionId":"`+uuidCur+`","cwd":"`+filepath.ToSlash(ws)+`","timestamp":"2026-12-08T10:00:02Z","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"建议增加 LRU 缓存层。"}]}}`+"\n",
	), 0o644)

	uuidOther := "abcdef12-3456-7890-abcd-ef1234567890"
	_ = os.WriteFile(filepath.Join(claudeDir, "-other", uuidOther+".jsonl"), []byte(
		`{"type":"user","sessionId":"`+uuidOther+`","cwd":"`+filepath.ToSlash(otherWS)+`","timestamp":"2026-12-07T10:00:00Z","message":{"role":"user","content":"排查其他项目 GRPC 超时"}}`+"\n",
	), 0o644)

	_ = os.WriteFile(filepath.Join(codexHome, "sessions", "2026", "12", "08", "rollout-1.jsonl"), []byte(
		`{"timestamp":"2026-12-08T11:00:00Z","type":"session_meta","payload":{"id":"codex-cur-1","cwd":"`+filepath.ToSlash(ws)+`","source":"cli"}}`+"\n"+
			`{"timestamp":"2026-12-08T11:00:01Z","type":"turn_context","payload":{"cwd":"`+filepath.ToSlash(ws)+`","model":"gpt-5.4"}}`+"\n"+
			`{"timestamp":"2026-12-08T11:00:02Z","type":"event_msg","payload":{"type":"user_message","message":"补充 Codex 集成测试"}}`+"\n"+
			`{"timestamp":"2026-12-08T11:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"已添加全部 Codex 测试。"}}`+"\n",
	), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.ai.show = true
	app.ai.importScanOpts = &ai.ScanHistoryOptions{
		ClaudeProjectsDir: claudeDir,
		CodexHomeDir:      codexHome,
	}

	tt := ui.NewTester(app.view, 1480, 900)
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()

	// 1. Trigger Import modal via `/import` slash command!
	app.ai.input = "/import"
	app.submitAIComposer()
	tt.Frame()
	if !app.ai.importOpen {
		t.Fatal("expected /import to open project history import modal")
	}
	if !tt.HasText("按项目导入本机历史对话") || !tt.HasText("当前项目 (2)") || !tt.HasText("优化当前项目缓存命中率") || !tt.HasText("补充 Codex 集成测试") {
		t.Fatalf("expected both current-project Claude & Codex histories; texts=%v", tt.Texts())
	}

	// 2. Switch to "全部项目" grouped view -> verify other-service group appears!
	if err := tt.Click("全部项目 · 按项目分组 (3)"); err != nil {
		t.Fatalf("click All Projects tab: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("other-service") || !tt.HasText("排查其他项目 GRPC 超时") {
		t.Fatalf("expected other-service group in All Projects tab; texts=%v", tt.Texts())
	}

	// 3. Switch back to Current Project and batch-import all 2 conversations!
	if err := tt.Click("当前项目 (2)"); err != nil {
		t.Fatalf("click Current Project tab: %v", err)
	}
	tt.Frame()
	if err := tt.Click("一键导入当前项目 (2)"); err != nil {
		t.Fatalf("click batch import current project: %v; texts=%v", err, tt.Texts())
	}
	tt.Frame()
	if app.ai.importOpen {
		t.Fatal("expected import modal to close after importing and opening current-project session")
	}

	saved := app.ai.mgr.Store().List(ws, "")
	if len(saved) != 2 {
		t.Fatalf("expected 2 persisted imported sessions for current workspace, got %d (%+v)", len(saved), saved)
	}
	if !tt.HasText("建议增加 LRU 缓存层") && !tt.HasText("已添加全部 Codex 测试") {
		t.Fatalf("expected imported conversation content rendered in AI sidebar; texts=%v", tt.Texts())
	}
}

type scriptedCapBackend struct {
	id         string
	prompts    []string
	onTurn     func(req ai.TurnRequest, emit func(ai.Event))
	staticText string
}

func (b *scriptedCapBackend) ID() string           { return b.id }
func (b *scriptedCapBackend) Name() string         { return "Scripted AI" }
func (b *scriptedCapBackend) Kind() ai.BackendKind { return ai.BackendOpenAICompat }
func (b *scriptedCapBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{SupportsTokenCount: true}
}
func (b *scriptedCapBackend) RunTurn(_ context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	b.prompts = append(b.prompts, req.Prompt)
	if b.onTurn != nil {
		b.onTurn(req, emit)
		return nil
	}
	emit(ai.Event{Kind: ai.EventTextDelta, Text: b.staticText})
	emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
	return nil
}

type uiRoundTripFunc func(*http.Request) (*http.Response, error)

func (f uiRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAISidebarSuggestionsPlanQuestionContextAndImage(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("Always run unit tests."), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.ai.show = true

	mock := &scriptedCapBackend{
		id: "cap-mock",
		onTurn: func(req ai.TurnRequest, emit func(ai.Event)) {
			emit(ai.Event{
				Kind: ai.EventPlanUpdate,
				PlanSteps: []ai.PlanStep{
					{Title: "Analyze module layout", Status: "done"},
					{Title: "Add caching layer", Status: "in_progress"},
				},
			})
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "Plan step 1 complete."})
			emit(ai.Event{
				Kind:          ai.EventUsage,
				InputTokens:   2000,
				OutputTokens:  500,
				ContextUsed:   160000,
				ContextWindow: 200000,
			})
			emit(ai.Event{Kind: ai.EventPromptSuggestion, Text: "Run race tests for cache"})
			emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
		},
	}
	app.ai.mgr.RegisterBackend(mock)
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = mock.id
		s.BackendKind = ai.BackendOpenAICompat
	})

	tt := ui.NewTester(app.view, 1480, 900)
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()

	// The compact meter exposes exact usage to accessibility and hover.
	if _, ok := tt.Find("上下文用量 0%"); !ok || slices.Contains(tt.Texts(), "0%") {
		t.Fatalf("expected an icon-only context meter on a fresh session; texts=%v", tt.Texts())
	}

	// 1. Send initial prompt -> emits PlanSteps, 80% Context Meter, and Native Next-Turn Suggestion!
	app.ai.input = "Audit cache"
	app.submitAIComposer()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !app.ai.mgr.IsRunning(sess.ID) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	tt.Frame()

	// Plan Steps checklist card starts expanded by default, collapses on click, and re-expands on second click.
	if !tt.HasText("计划 1/2") || !tt.HasText("Analyze module layout") || !tt.HasText("Add caching layer") {
		t.Fatalf("expected expanded PlanSteps card; texts=%v", tt.Texts())
	}
	if err := tt.Click("计划 1/2"); err != nil {
		t.Fatalf("click plan steps collapse toggle: %v", err)
	}
	tt.Frame()
	if tt.HasText("Analyze module layout") || !tt.HasText("Add caching layer") {
		t.Fatalf("expected collapsed PlanSteps summary bar; texts=%v", tt.Texts())
	}
	if err := tt.Click("计划 1/2"); err != nil {
		t.Fatalf("click plan steps re-expand toggle: %v", err)
	}
	tt.Frame()
	if !tt.HasText("Analyze module layout") {
		t.Fatalf("expected re-expanded PlanSteps list; texts=%v", tt.Texts())
	}

	// Context Window Usage Meter (80% >= 75% shows 1-click Compact pill, and clicking opens detail popover!)
	if _, ok := tt.Find("上下文用量 80%"); !ok || slices.Contains(tt.Texts(), "80%") {
		t.Fatalf("expected icon-only 80%% context meter; texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("压缩上下文"); !ok {
		t.Fatal("missing compact context action")
	}
	if err := tt.Click("上下文用量 80%"); err != nil {
		t.Fatalf("click context meter pill: %v", err)
	}
	tt.Frame()
	if !tt.HasText("上下文窗口") || !tt.HasText("已用 160.0k / 200.0k") || !tt.HasText("AGENTS.md") || !tt.HasText("压缩上下文 (/compact)") {
		t.Fatalf("expected context detail popover with token breakdown, rules & /compact; texts=%v", tt.Texts())
	}
	// Close context popover via Escape before continuing prompt tests.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.ai.popover != "" {
		t.Fatalf("expected Escape to dismiss context popover, got %q", app.ai.popover)
	}

	// Next-Turn Prompt Suggestion chip visible -> Tab fills composer input, and clicking sends immediately!
	if !tt.HasText("Run race tests for cache") {
		t.Fatalf("expected native follow-up suggestion chip; texts=%v", tt.Texts())
	}
	// Focus empty composer and press Tab -> fills suggestion without sending yet!
	app.ai.composer.Focus()
	tt.Frame()
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if app.ai.input != "Run race tests for cache" {
		t.Fatalf("expected Tab in empty composer to fill suggestion, got %q", app.ai.input)
	}
	// Shift+Enter inserts a newline without sending; plain Enter sends the message!
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Type("also check benchmarks")
	tt.Frame()
	if !strings.Contains(app.ai.input, "\n") || !strings.Contains(app.ai.input, "also check benchmarks") {
		t.Fatalf("expected Shift+Enter to insert newline without sending, got %q", app.ai.input)
	}
	prevPromptCount := len(mock.prompts)
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	enterDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(enterDeadline) {
		if !app.ai.mgr.IsRunning(sess.ID) && len(mock.prompts) > prevPromptCount {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(mock.prompts) <= prevPromptCount || !strings.Contains(mock.prompts[len(mock.prompts)-1], "also check benchmarks") {
		t.Fatalf("expected plain Enter to send multi-line prompt, got prompts=%v", mock.prompts)
	}
	if app.ai.input != "" {
		t.Fatalf("expected composer input cleared after Enter send, got %q", app.ai.input)
	}
	tt.Frame()
	prevPromptCount = len(mock.prompts)
	if err := tt.Click("Run race tests for cache"); err != nil {
		t.Fatalf("click follow-up suggestion chip: %v", err)
	}
	chipDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(chipDeadline) {
		if !app.ai.mgr.IsRunning(sess.ID) && len(mock.prompts) > prevPromptCount {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(mock.prompts) <= prevPromptCount || mock.prompts[len(mock.prompts)-1] != "Run race tests for cache" {
		t.Fatalf("expected clicking follow-up chip to send prompt, got prompts=%v", mock.prompts)
	}

	// 2. Interactive AskUserQuestion Card -> clicking option delivers answer to waiting goroutine!
	ansCh := make(chan string, 1)
	go func() {
		ans, _ := app.ai.mgr.Broker().RequestQuestion(context.Background(), ai.PendingQuestion{
			SessionID: sess.ID,
			Header:    "存储选型",
			Question:  "持久化层选用哪种数据库？",
			Options: []ai.QuestionOption{
				{Label: "SQLite", Description: "嵌入式单文件"},
				{Label: "Postgres", Description: "生产关系型"},
			},
		})
		ansCh <- ans
	}()
	qDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(qDeadline) {
		if app.ai.mgr.PendingQuestion(sess.ID) != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	tt.Frame()
	if !tt.HasText("存储选型") || !tt.HasText("持久化层选用哪种数据库？") || !tt.HasText("Postgres") {
		t.Fatalf("expected interactive question card with options; texts=%v", tt.Texts())
	}
	if err := tt.Click("Postgres"); err != nil {
		t.Fatalf("click question option Postgres: %v", err)
	}
	tt.Frame()
	select {
	case gotAns := <-ansCh:
		if gotAns != "Postgres" {
			t.Fatalf("got question answer %q, want Postgres", gotAns)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AskUserQuestion resolution")
	}

	// 3. Multimodal Image Attachment via clipboard screenshot reader -> renders image chip!
	tinyPNG := []byte{
		0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
	}
	app.ai.clipboardImageReader = func() ([]byte, string, error) {
		return tinyPNG, "image/png", nil
	}
	if !app.pasteAIImageFromClipboard() {
		t.Fatal("expected pasteAIImageFromClipboard to attach PNG")
	}
	defer func() {
		for _, att := range app.ai.attachments {
			if att.ImagePath != "" {
				_ = os.Remove(att.ImagePath)
			}
		}
	}()
	tt.Frame()
	if !tt.HasText("截图") {
		t.Fatalf("expected attached screenshot chip label starting with 截图; texts=%v", tt.Texts())
	}

	// 4. Settings -> AI & MCP displays FIM toggle & auto-loaded AGENTS.md project rules badge!
	app.openSettings("mcp")
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("编辑器 AI 幽灵补全 (FIM)") || !tt.HasText("项目 AI 规则自动加载") || !tt.HasText("AGENTS.md") {
		t.Fatalf("expected FIM toggle and AGENTS.md project rules badge in Settings; texts=%v", tt.Texts())
	}
}

func TestEditorInlineAIEditFIMAndGitAICommit(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	mainPath := filepath.Join(ws, "main.go")
	origSrc := "package main\n\nfunc greet() string {\n\treturn \"hi\"\n}\n"
	_ = os.WriteFile(mainPath, []byte(origSrc), 0o644)

	// Initialize a real temporary Git repository so Git Sidebar AI Commit Message has real diff!
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = ws
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.name", "Tester")
	runGit("config", "user.email", "test@example.com")
	runGit("add", "go.mod", "main.go")
	runGit("commit", "-m", "chore: init")

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.openFileTab(mainPath)

	mock := &scriptedCapBackend{
		id: "util-mock",
		onTurn: func(req ai.TurnRequest, emit func(ai.Event)) {
			if strings.Contains(req.Prompt, "<git_diff>") {
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "feat(main): improve greeting message"})
			} else {
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "```go\n\treturn \"hello, world!\"\n```"})
			}
			emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
		},
	}
	app.ai.mgr.RegisterBackend(mock)
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = mock.id
		s.BackendKind = ai.BackendOpenAICompat
	})

	tt := ui.NewTester(app.view, 1480, 900)
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()

	// 1. Editor Inline AI Edit via ActionInlineAIEdit shortcut (⌥⌘K / Ctrl+Alt+K / Ctrl+K)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}
	// Move cursor onto line 4 (`\treturn "hi"`).
	tab.editor.GoTo(editor.Pos{Line: 3, Col: 1})
	tt.Frame()

	ieMods, ieKey := testActionStroke(t, app, keymap.ActionInlineAIEdit)
	tt.Key(ieMods, ieKey)
	tt.Frame()
	if !app.inlineAI.open || !tt.HasText("AI 内联编辑") {
		t.Fatalf("expected ActionInlineAIEdit to open floating inline AI bar; open=%v texts=%v", app.inlineAI.open, tt.Texts())
	}

	app.inlineAI.input = "改成 hello, world!"
	if err := tt.Click("生成"); err != nil {
		t.Fatalf("click Generate on inline AI bar: %v", err)
	}
	tt.Frame()
	if app.inlineAI.open {
		t.Fatalf("expected inline AI bar to close after applying edit; err=%q", app.inlineAI.errMsg)
	}
	if !strings.Contains(tab.doc.Buffer.String(), `return "hello, world!"`) {
		t.Fatalf("expected buffer updated by inline AI edit, got:\n%s", tab.doc.Buffer.String())
	}
	if !app.eng.IsAgentEdited(mainPath) {
		t.Fatal("expected inline AI edit to mark file as AgentEdited for inline ✓/✕ hunk review")
	}

	// 2. Opt-in Editor FIM Ghost Code Completion (in-memory HTTP mock -> inlay + Tab/click accept!)
	app.cfg.AI.FIMEnabled = true
	app.cfg.AI.Presets = []config.AIProviderPreset{{
		ID:      "fim-test",
		Name:    "FIM Mock",
		BaseURL: "https://mock.local/v1",
		Model:   "qwen2.5-coder",
	}}
	app.fim.httpClient = &http.Client{
		Transport: uiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]string{"content": " // greeted"}},
				},
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}),
	}
	endOfReturnLine := tab.doc.Buffer.Offset(editor.Pos{Line: 3, Col: 1 << 20})
	tab.editor.GoTo(tab.doc.Buffer.Pos(endOfReturnLine))
	app.triggerAIFIMNow(tab)
	tt.Frame()
	if !app.hasActiveFIMGhost(tab) || app.activeFIMGhostInlay(tab) == nil {
		t.Fatalf("expected active FIM ghost completion inlay, got active=%v text=%q", app.fim.active, app.fim.text)
	}
	if !tt.HasText("AI 补全") || !tt.HasText("采纳") {
		t.Fatalf("expected FIM ghost hint pill; texts=%v", tt.Texts())
	}
	if err := tt.Click("采纳"); err != nil {
		t.Fatalf("click Accept FIM ghost completion: %v", err)
	}
	tt.Frame()
	if !strings.Contains(tab.doc.Buffer.String(), "// greeted") {
		t.Fatalf("expected FIM ghost text inserted into buffer, got:\n%s", tab.doc.Buffer.String())
	}
	if app.hasActiveFIMGhost(tab) {
		t.Fatal("expected FIM ghost state cleared after accept")
	}

	// 3. Git Sidebar "✨ AI 生成" Commit Message button!
	if err := eng.SaveFile(context.Background(), mainPath); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	app.showSidebar = true
	app.sidebarTab = 2 // Git sidebar
	if app.gitRepo != nil {
		app.gitStatus = app.gitRepo.Status(context.Background())
	}
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("AI 生成") {
		t.Fatalf("expected AI Commit Message generator button in Git sidebar; texts=%v", tt.Texts())
	}
	if err := tt.Click("AI 生成"); err != nil {
		t.Fatalf("click AI Generate commit message: %v", err)
	}
	tt.Frame()
	if app.gitCommitMsg != "feat(main): improve greeting message" {
		t.Fatalf("expected AI-generated commit message, got %q (status=%q)", app.gitCommitMsg, app.statusMsg)
	}
}

func TestAIDefaultApprovalUsedByNewSessionsAndSyncsEmptyDraft(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.ai.show = true

	// 1. Fresh empty draft starts with default ApprovalReview; changing Settings default
	// to "auto" immediately syncs the active empty draft and persists DefaultApproval.
	draft := app.ensureActiveAISession()
	if draft == nil {
		t.Fatal("expected initial empty draft session")
	}
	if draft.Approval != ai.ApprovalReview {
		t.Fatalf("initial draft Approval = %q, want %q", draft.Approval, ai.ApprovalReview)
	}

	app.setDefaultAIApproval("auto")
	if app.cfg.AI.DefaultApproval != "auto" {
		t.Fatalf("DefaultApproval = %q, want auto", app.cfg.AI.DefaultApproval)
	}
	snap := app.currentAISessionSnapshot()
	if snap == nil || snap.Approval != ai.ApprovalAuto {
		t.Fatalf("expected active empty draft synced to ApprovalAuto, got %+v", snap)
	}

	// 2. When viewing an existing historical conversation that had ApprovalReview,
	// changing the default or creating a new chat MUST NOT overwrite the historical chat,
	// and the new chat MUST use the configured DefaultApproval ("auto") rather than the
	// historical conversation's ApprovalReview.
	hist := ai.NewDraftSession(ws, "claude_cli", ai.BackendClaudeCLI, "opus", ai.ModeAgent, ai.ApprovalReview)
	hist.Effort = "high"
	hist.ServiceTier = "fast"
	hist.Messages = []ai.Message{
		{Role: "user", Text: "Old question", Done: true},
		{Role: "assistant", Text: "Old answer", Done: true},
	}
	app.ai.mgr.PutSession(hist)
	app.selectAIConversation(hist.ID)

	app.setDefaultAIApproval("auto")
	histSnap, _, _, ok := app.ai.mgr.SnapshotSession(hist.ID)
	if !ok || histSnap.Approval != ai.ApprovalReview {
		t.Fatalf("historical session approval must remain ApprovalReview, got %+v", histSnap)
	}

	next := app.newAIDraftSession()
	if next == nil {
		t.Fatal("expected new draft session")
	}
	if next.Approval != ai.ApprovalAuto {
		t.Fatalf("new session Approval = %q, want %q (must honor DefaultApproval, not historical cur.Approval)", next.Approval, ai.ApprovalAuto)
	}
	if next.Model != "opus" || next.Effort != "high" || next.ServiceTier != "fast" {
		t.Fatalf("expected new session to preserve model/effort/tier, got %+v", next)
	}

	// 3. A legacy/imported session with empty Approval displays the configured default ("自动放行")
	// and materializes DefaultApproval onto the TurnRequest when sending a prompt.
	var gotReqApproval ai.ApprovalPolicy
	capBackend := &scriptedCapBackend{
		id: "approval-check-mock",
		onTurn: func(req ai.TurnRequest, emit func(ai.Event)) {
			gotReqApproval = req.Approval
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "ok"})
			emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
		},
	}
	app.ai.mgr.RegisterBackend(capBackend)

	legacy := ai.NewDraftSession(ws, capBackend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, "")
	legacy.Approval = ""
	app.ai.mgr.PutSession(legacy)
	app.selectAIConversation(legacy.ID)

	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()
	if !tt.HasText("自动放行") {
		t.Fatalf("expected empty-approval legacy session to display configured default 自动放行; texts=%v", tt.Texts())
	}

	app.ai.input = "hello"
	app.submitAIComposer()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !app.ai.mgr.IsRunning(legacy.ID) && gotReqApproval != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if gotReqApproval != ai.ApprovalAuto {
		t.Fatalf("TurnRequest.Approval = %q, want %q", gotReqApproval, ai.ApprovalAuto)
	}

	// 4. applyAIPermissionPolicy(ApprovalReadOnly) normalizes DefaultApproval to "dontAsk"
	// so Settings segmented control highlights the matching option.
	app.applyAIPermissionPolicy(next.ID, ai.ApprovalReadOnly)
	if app.cfg.AI.DefaultApproval != "dontAsk" {
		t.Fatalf("DefaultApproval after ApprovalReadOnly = %q, want dontAsk", app.cfg.AI.DefaultApproval)
	}
}
