package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/keymap"
	"gode/internal/lsp"
	"gode/internal/theme"
)

func newHierarchyTestApp(t *testing.T) (*App, string, string, string) {
	t.Helper()
	prevLocale := UILocale()
	SetUILocale("zh-Hans")
	t.Cleanup(func() { SetUILocale(prevLocale) })

	ws := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws, "service"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)

	mainFile := filepath.Join(ws, "main.go")
	mainSrc := strings.Join([]string{
		"package main",
		"",
		"import \"demo/service\"",
		"",
		"func main() {",
		"\tservice.HandleRequest()",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(mainFile, []byte(mainSrc), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	svcFile := filepath.Join(ws, "service", "handler.go")
	svcSrc := strings.Join([]string{
		"package service",
		"",
		"type Store interface {",
		"\tSave(v string) error",
		"}",
		"",
		"type FileStore struct{}",
		"",
		"func (FileStore) Save(v string) error { return nil }",
		"",
		"func HandleRequest() {",
		"\tProcess()",
		"}",
		"",
		"func Process() {",
		"\tProcess()",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(svcFile, []byte(svcSrc), 0o644); err != nil {
		t.Fatalf("write service/handler.go: %v", err)
	}

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.openFileTab(mainFile)
	return app, cfgPath, mainFile, svcFile
}

func TestHierarchyPanelViewCallAndType(t *testing.T) {
	app, _, mainFile, svcFile := newHierarchyTestApp(t)

	rootProc := engine.HierarchyNode{
		Key:     "call:Process",
		Name:    "Process",
		Detail:  "demo/service",
		Kind:    "Function",
		Path:    svcFile,
		RelPath: "service/handler.go",
		Line:    15,
		Col:     6,
	}
	childHandle := engine.HierarchyNode{
		Key:     "call:HandleRequest",
		Name:    "HandleRequest",
		Detail:  "demo/service",
		Kind:    "Function",
		Path:    svcFile,
		RelPath: "service/handler.go",
		Line:    11,
		Col:     6,
		CallSites: []engine.LocationInfo{
			{Path: svcFile, RelPath: "service/handler.go", Line: 12, Col: 2, Preview: "Process()"},
		},
	}
	cyclicSelf := engine.HierarchyNode{
		Key:     "call:Process",
		Name:    "Process",
		Detail:  "demo/service",
		Kind:    "Function",
		Path:    svcFile,
		RelPath: "service/handler.go",
		Line:    15,
		Col:     6,
		Cyclic:  true,
	}
	grandchildMain := engine.HierarchyNode{
		Key:     "call:main",
		Name:    "main",
		Detail:  "demo",
		Kind:    "Function",
		Path:    mainFile,
		RelPath: "main.go",
		Line:    5,
		Col:     6,
	}

	app.hierMode = "call"
	app.hierDirection = "incoming"
	app.hierSymbol = "Process"
	app.hierRoots = []engine.HierarchyNode{rootProc}
	app.hierExpanded = map[string]bool{
		rootProc.Key:    true,
		childHandle.Key: true,
	}
	app.hierChildren = map[string][]engine.HierarchyNode{
		rootProc.Key:    {childHandle, cyclicSelf},
		childHandle.Key: {grandchildMain},
	}
	app.hierSelectedKey = rootProc.Key
	rootCopy := rootProc
	app.hierSelectedNode = &rootCopy

	tester := ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		c.SetTheme(p.BuildUITheme())
		ui.Column(c).Fill().Children(func() {
			app.hierarchyPanelView(c, p)
		})
	}, 1040, 420)
	tester.Frame()

	joined := strings.Join(tester.Texts(), "\n")
	for _, want := range []string{
		"Call Hierarchy",
		"Process",
		"HandleRequest",
		"main",
		"↻",
		"被调用 (Incoming)",
		"调用了 (Outgoing)",
		"service/handler.go:15",
		"service/handler.go:11",
		"main.go:5",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected call hierarchy panel to contain %q; texts=%q", want, joined)
		}
	}

	// Attempting to expand a cyclic node must be ignored (no infinite recursion).
	app.expandHierarchyNode(cyclicSelf, map[string]bool{rootProc.Key: true})
	rows := app.flattenHierarchyRows()
	if len(rows) != 4 {
		t.Fatalf("expected 4 flattened hierarchy rows (root, HandleRequest, main, cyclic Process), got %d", len(rows))
	}

	// Single-click a child row to select it and update the right preview pane.
	if err := tester.Click("HandleRequest"); err != nil {
		t.Fatalf("click HandleRequest row: %v", err)
	}
	tester.Frame()
	if app.hierSelectedKey != childHandle.Key || app.hierSelectedNode == nil || app.hierSelectedNode.Name != "HandleRequest" {
		t.Fatalf("expected selected node HandleRequest, got key=%q node=%+v", app.hierSelectedKey, app.hierSelectedNode)
	}
	previewJoined := strings.Join(tester.Texts(), "\n")
	if !strings.Contains(previewJoined, "service/handler.go · 第 11 行") {
		t.Fatalf("expected preview header for HandleRequest line 11; texts=%q", previewJoined)
	}

	// Clicking Jump navigates to the selected node's file and line.
	if err := tester.Click("跳转"); err != nil {
		t.Fatalf("click Jump button: %v", err)
	}
	tester.Frame()
	if cur := app.currentTab(); cur == nil || cur.doc.AbsPath != svcFile || cur.editor.CursorPos().Line != 10 {
		t.Fatalf("expected jump to %s line 11 (0-based 10), got tab=%v", svcFile, cur)
	}

	// Switch direction pills: incoming -> outgoing -> incoming.
	if err := tester.Click("调用了 (Outgoing)"); err != nil {
		t.Fatalf("click Outgoing pill: %v", err)
	}
	tester.Frame()
	if app.hierDirection != "outgoing" {
		t.Fatalf("expected hierDirection=outgoing, got %q", app.hierDirection)
	}
	if len(app.hierChildren) != 0 {
		t.Fatalf("expected cached children cleared on direction switch, got %d entries", len(app.hierChildren))
	}
	if !app.hierExpanded[rootProc.Key] {
		t.Fatalf("expected root 0 auto-expanded after direction switch")
	}

	if err := tester.Click("被调用 (Incoming)"); err != nil {
		t.Fatalf("click Incoming pill: %v", err)
	}
	tester.Frame()
	if app.hierDirection != "incoming" {
		t.Fatalf("expected hierDirection=incoming, got %q", app.hierDirection)
	}

	// Switch to Type Hierarchy mode and verify supertypes <-> subtypes + cyclic badge.
	typeRoot := engine.HierarchyNode{
		Key:     "type:FileStore",
		Name:    "FileStore",
		Kind:    "Struct",
		Path:    svcFile,
		RelPath: "service/handler.go",
		Line:    7,
		Col:     6,
	}
	typeSuper := engine.HierarchyNode{
		Key:     "type:Store",
		Name:    "Store",
		Kind:    "Interface",
		Path:    svcFile,
		RelPath: "service/handler.go",
		Line:    3,
		Col:     6,
	}
	typeCyclic := engine.HierarchyNode{
		Key:     "type:FileStore",
		Name:    "FileStore",
		Kind:    "Struct",
		Path:    svcFile,
		RelPath: "service/handler.go",
		Line:    7,
		Col:     6,
		Cyclic:  true,
	}
	app.hierMode = "type"
	app.hierDirection = "supertypes"
	app.hierSymbol = "FileStore"
	app.hierRoots = []engine.HierarchyNode{typeRoot}
	app.hierExpanded = map[string]bool{typeRoot.Key: true}
	app.hierChildren = map[string][]engine.HierarchyNode{typeRoot.Key: {typeSuper, typeCyclic}}
	app.hierSelectedKey = typeRoot.Key
	trCopy := typeRoot
	app.hierSelectedNode = &trCopy
	app.cfg.Theme = theme.Light
	tester.Frame()

	typeJoined := strings.Join(tester.Texts(), "\n")
	for _, want := range []string{"Type Hierarchy", "FileStore", "Store", "↻", "父类型 (Supertypes)", "子类型 (Subtypes)"} {
		if !strings.Contains(typeJoined, want) {
			t.Fatalf("expected type hierarchy panel to contain %q; texts=%q", want, typeJoined)
		}
	}

	if err := tester.Click("子类型 (Subtypes)"); err != nil {
		t.Fatalf("click Subtypes pill: %v", err)
	}
	tester.Frame()
	if app.hierDirection != "subtypes" {
		t.Fatalf("expected hierDirection=subtypes, got %q", app.hierDirection)
	}

	if err := tester.Click("父类型 (Supertypes)"); err != nil {
		t.Fatalf("click Supertypes pill: %v", err)
	}
	tester.Frame()
	if app.hierDirection != "supertypes" {
		t.Fatalf("expected hierDirection=supertypes, got %q", app.hierDirection)
	}

	// Render loading, error, and empty states cleanly without panicking.
	app.hierLoading = true
	tester.Frame()
	app.hierLoading = false
	app.hierErr = "gopls is still indexing"
	tester.Frame()
	app.hierErr = ""
	app.hierRoots = nil
	app.hierSelectedNode = nil
	tester.Frame()
}

func TestLSPMessageRequestModalActionsAndCancel(t *testing.T) {
	app, _, mainFile, _ := newHierarchyTestApp(t)

	tester := ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		c.SetTheme(p.BuildUITheme())
		ui.Box(c).Fill().Children(func() {
			if app.lspMsgReqOpen {
				app.lspMessageRequestModal(c, p)
			}
		})
	}, 900, 600)

	// 1. Clicking an action button sends (action, true) and closes the modal.
	ch1 := make(chan lspMsgReqReply, 1)
	app.lspMsgReqTitle = "go.mod needs tidying before building"
	app.lspMsgReqType = 2 // Warning
	app.lspMsgReqActions = []string{"Run go mod tidy", "Ignore"}
	app.lspMsgReqReplyCh = ch1
	app.lspMsgReqOpen = true
	tester.Frame()

	joined := strings.Join(tester.Texts(), "\n")
	if !strings.Contains(joined, "go.mod needs tidying before building") || !strings.Contains(joined, "Run go mod tidy") {
		t.Fatalf("expected message request modal text & action; texts=%q", joined)
	}

	if err := tester.Click("Run go mod tidy"); err != nil {
		t.Fatalf("click action button: %v", err)
	}
	tester.Frame()

	select {
	case reply := <-ch1:
		if !reply.ok || reply.action != "Run go mod tidy" {
			t.Fatalf("got reply %+v, want {action:\"Run go mod tidy\", ok:true}", reply)
		}
	default:
		t.Fatalf("expected reply on lspMsgReqReplyCh after clicking action button")
	}
	if app.lspMsgReqOpen || app.lspMsgReqReplyCh != nil {
		t.Fatalf("expected modal closed and reply channel cleared after action")
	}

	// 2. Clicking Cancel sends ("", false) and never deadlocks.
	ch2 := make(chan lspMsgReqReply, 1)
	app.lspMsgReqTitle = "LSP fatal error occurred"
	app.lspMsgReqType = 1 // Error
	app.lspMsgReqActions = []string{"Restart"}
	app.lspMsgReqReplyCh = ch2
	app.lspMsgReqOpen = true
	tester.Frame()

	if err := tester.Click("取消"); err != nil {
		t.Fatalf("click Cancel button: %v", err)
	}
	tester.Frame()

	select {
	case reply := <-ch2:
		if reply.ok || reply.action != "" {
			t.Fatalf("got cancel reply %+v, want {action:\"\", ok:false}", reply)
		}
	default:
		t.Fatalf("expected reply on lspMsgReqReplyCh after clicking Cancel")
	}

	// 3. Pressing Escape dismisses the modal and sends ("", false) so gopls never blocks.
	ch3 := make(chan lspMsgReqReply, 1)
	app.lspMsgReqTitle = "Enable telemetry?"
	app.lspMsgReqType = 3 // Info
	app.lspMsgReqActions = []string{"Yes", "No"}
	app.lspMsgReqReplyCh = ch3
	app.lspMsgReqOpen = true
	tester.Frame()

	tester.Key(0, ui.KeyEscape)
	tester.Frame()

	select {
	case reply := <-ch3:
		if reply.ok || reply.action != "" {
			t.Fatalf("got Esc reply %+v, want {action:\"\", ok:false}", reply)
		}
	default:
		t.Fatalf("expected reply on lspMsgReqReplyCh after pressing Esc")
	}
	if app.lspMsgReqOpen || app.lspMsgReqReplyCh != nil {
		t.Fatalf("expected modal closed after Esc")
	}

	// 4. Clicking backdrop dismisses the modal and sends ("", false).
	ch4 := make(chan lspMsgReqReply, 1)
	app.lspMsgReqTitle = "Backdrop dismiss test"
	app.lspMsgReqType = 3
	app.lspMsgReqActions = []string{"OK"}
	app.lspMsgReqReplyCh = ch4
	app.lspMsgReqOpen = true
	tester.Frame()

	tester.ClickAt(12, 12)
	tester.Frame()

	select {
	case reply := <-ch4:
		if reply.ok || reply.action != "" {
			t.Fatalf("got backdrop reply %+v, want {action:\"\", ok:false}", reply)
		}
	default:
		t.Fatalf("expected reply on lspMsgReqReplyCh after backdrop click")
	}

	// Calling resolveLSPMessageRequest redundantly never blocks or panics.
	app.resolveLSPMessageRequest("late", true)

	// Verify registerLSPWindowHandlers wires cleanly and selectLSPRangeInTab selects exact range.
	app.registerLSPWindowHandlers(app.eng)
	app.selectLSPRangeInTab(mainFile, lsp.Range{
		Start: lsp.Position{Line: 4, Character: 5},
		End:   lsp.Position{Line: 4, Character: 9},
	})
	tab := app.tabs[mainFile]
	if tab == nil {
		t.Fatalf("expected main.go tab open")
	}
	sel := tab.editor.Selection()
	start, end := min(sel.Anchor, sel.Head), max(sel.Anchor, sel.Head)
	if sel.Empty() || tab.doc.Buffer.Slice(start, end) != "main" {
		t.Fatalf("expected selected text %q, got %q", "main", tab.doc.Buffer.Slice(start, end))
	}
}

func TestHierarchySettingsGoplsTogglesAndPalette(t *testing.T) {
	app, cfgPath, _, _ := newHierarchyTestApp(t)

	if app.cfg.GoplsStaticcheck || app.cfg.GoplsCompositeLiteralTypes {
		t.Fatalf("expected both gopls toggles false by default, got staticcheck=%v compLit=%v",
			app.cfg.GoplsStaticcheck, app.cfg.GoplsCompositeLiteralTypes)
	}

	// Open Settings on the LSP page and flip both toggles via UI interaction.
	app.openSettings("lsp")
	tester := ui.NewTester(app.view, 1280, 820)
	tester.Frame()

	joined := strings.Join(tester.Texts(), "\n")
	if !strings.Contains(joined, "启用 gopls staticcheck 静态分析") ||
		!strings.Contains(joined, "显示结构体字面量类型提示") {
		t.Fatalf("expected both gopls toggles on LSP settings page; texts=%q", joined)
	}

	if err := tester.Click("启用 gopls staticcheck 静态分析"); err != nil {
		t.Fatalf("click GoplsStaticcheck switch: %v", err)
	}
	tester.Frame()
	if !app.cfg.GoplsStaticcheck {
		t.Fatalf("expected GoplsStaticcheck to flip to true after click")
	}

	if err := tester.Click("显示结构体字面量类型提示"); err != nil {
		t.Fatalf("click GoplsCompositeLiteralTypes switch: %v", err)
	}
	tester.Frame()
	if !app.cfg.GoplsCompositeLiteralTypes {
		t.Fatalf("expected GoplsCompositeLiteralTypes to flip to true after click")
	}

	reloaded := config.Load(cfgPath)
	if !reloaded.GoplsStaticcheck || !reloaded.GoplsCompositeLiteralTypes {
		t.Fatalf("expected toggled settings persisted to disk, got staticcheck=%v compLit=%v",
			reloaded.GoplsStaticcheck, reloaded.GoplsCompositeLiteralTypes)
	}

	// Toggle GoplsStaticcheck back off by clicking the label row, and toggle
	// GoplsCompositeLiteralTypes back off by clicking the switch control itself
	// on the right edge of the row (verifying no double-toggle).
	if err := tester.Click("启用 gopls staticcheck 静态分析"); err != nil {
		t.Fatalf("click GoplsStaticcheck switch off: %v", err)
	}
	tester.Frame()
	if app.cfg.GoplsStaticcheck {
		t.Fatalf("expected GoplsStaticcheck to flip back to false")
	}
	if rect, ok := tester.Find("显示结构体字面量类型提示"); ok {
		// In a 1280px window with an 840px centered Settings dialog (x in [220, 1060]),
		// the right-aligned Switch control sits around x=1004 on the row's vertical centerline.
		tester.ClickAt(1004, rect.Y+rect.H/2)
		tester.Frame()
		if app.cfg.GoplsCompositeLiteralTypes {
			t.Fatalf("expected clicking the Switch control directly to flip GoplsCompositeLiteralTypes back to false (no double-toggle)")
		}
	}

	// Verify Command Palette includes all 3 new entries with expected shortcuts.
	cmds := app.buildPaletteCommands()
	found := make(map[string]paletteCommand, len(cmds))
	for _, cmd := range cmds {
		found[cmd.ID] = cmd
	}
	callCmd, ok := found["call-hierarchy"]
	if !ok || !strings.Contains(callCmd.Title, "调用层级 (Call Hierarchy)") {
		t.Fatalf("missing call-hierarchy palette item: %+v", callCmd)
	}
	if callCmd.Shortcut != app.shortcutHint(keymap.ActionCallHierarchy) {
		t.Fatalf("call-hierarchy shortcut = %q, want %q", callCmd.Shortcut, app.shortcutHint(keymap.ActionCallHierarchy))
	}

	typeCmd, ok := found["type-hierarchy"]
	if !ok || !strings.Contains(typeCmd.Title, "类型层级 (Type Hierarchy)") {
		t.Fatalf("missing type-hierarchy palette item: %+v", typeCmd)
	}
	if typeCmd.Shortcut != app.shortcutHint(keymap.ActionTypeHierarchy) {
		t.Fatalf("type-hierarchy shortcut = %q, want %q", typeCmd.Shortcut, app.shortcutHint(keymap.ActionTypeHierarchy))
	}

	modCmd, ok := found["modernize-fixes"]
	if !ok || !strings.Contains(modCmd.Title, "应用 modernize 现代 Go 修复") {
		t.Fatalf("missing modernize-fixes palette item: %+v", modCmd)
	}
}
