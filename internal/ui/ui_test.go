package ui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gotools"
	"gode/internal/keymap"
	"gode/internal/theme"
)

func cleanupTestApp(t *testing.T, app *App) {
	t.Helper()
	t.Cleanup(func() {
		hadTerms := len(app.termSessions) > 0
		app.closeAllTerminals()
		if hadTerms && runtime.GOOS == "windows" {
			// Allow ConPTY/conhost child shell processes to exit and release TempDir handles on Windows.
			time.Sleep(500 * time.Millisecond)
		}
	})
}

func TestPhase1IslandShellSettingsAndIdeaImport(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	// Create two files with the same basename in different folders to test Winc duplicate-dir tab badges!
	_ = os.MkdirAll(filepath.Join(ws, "app", "v1"), 0o755)
	_ = os.MkdirAll(filepath.Join(ws, "app", "service"), 0o755)
	f1 := filepath.Join(ws, "app", "v1", "stream.go")
	f2 := filepath.Join(ws, "app", "service", "stream.go")
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(f1, []byte("package v1\n\nfunc Handle() {}\n"), 0o644)
	_ = os.WriteFile(f2, []byte("package service\n\nfunc Start() {}\n"), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.openFileTab(f1)
	app.openFileTab(f2)

	tester := ui.NewTester(app.view, 1280, 800)
	tester.Frame()

	// Exercise theme switching across all 4 Winc palettes.
	for _, id := range []theme.ID{theme.Light, theme.Ember, theme.Midnight, theme.Dark} {
		app.cfg.Theme = id
		app.persistSettings()
		tester.Frame()
	}

	// Open Settings -> Keymap and import a real JetBrains XML file.
	xmlPath := filepath.Join(t.TempDir(), "goland.xml")
	xmlBody := `<keymap version="1" name="GoLand Custom" parent="Mac OS X 10.5+">
  <action id="GotoDeclaration"><keyboard-shortcut first-keystroke="meta B"/></action>
  <action id="SearchEverywhere"><keyboard-shortcut first-keystroke="meta E"/></action>
</keymap>`
	if err := os.WriteFile(xmlPath, []byte(xmlBody), 0o644); err != nil {
		t.Fatalf("write xml: %v", err)
	}
	app.openSettings("keymap")
	tester.Frame()
	app.importIdeaXMLPath(xmlPath)
	tester.Frame()

	if app.ideaImportErr != "" {
		t.Fatalf("unexpected import error: %s", app.ideaImportErr)
	}
	wantSE := keymap.DisplayStroke("⌘E")
	if app.shortcutHint(keymap.ActionSearchEverywhere) != wantSE {
		t.Fatalf("expected SearchEverywhere shortcut %q after XML import, got %q", wantSE, app.shortcutHint(keymap.ActionSearchEverywhere))
	}

	// Verify persistence on disk.
	reloaded := config.Load(cfgPath)
	if reloaded.Theme != theme.Dark {
		t.Fatalf("reloaded.Theme = %q, want dark", reloaded.Theme)
	}
	if reloaded.KeymapOverrides[string(keymap.ActionSearchEverywhere)] != "⌘E" {
		t.Fatalf("reloaded keymap override missing: %+v", reloaded.KeymapOverrides)
	}

	// Exercise Tab Switcher & Sidebar collapse/reopen across frames.
	app.settingsOpen = false
	app.tabSwitcherOpen = true
	tester.Frame()
	app.tabSwitcherOpen = false
	app.showSidebar = false
	tester.Frame()
	app.showSidebar = true
	app.bottomTab = bottomProblems
	app.showBottom = true
	app.cfg.PanelDockRight = true
	tester.Frame()
}

func TestPhase2SearchDialogStickyScrollOutlineAndMultiTerminal(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws, "app", "service"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	goFile := filepath.Join(ws, "app", "service", "stream.go")
	src := `package service

type StreamSvc interface {
	StartOnboarding(id string) error
}

type StreamSvcImpl struct{}

func (s *StreamSvcImpl) StartOnboarding(id string) error {
	if id == "" {
		return nil
	}
	return nil
}
`
	_ = os.WriteFile(goFile, []byte(src), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.navigateTo(goFile, 11, 1) // Inside (*StreamSvcImpl).StartOnboarding -> triggers Sticky Scroll!

	tester := ui.NewTester(app.view, 1280, 800)
	tester.Frame()

	tab := app.currentTab()
	syms := app.ensureTabOutline(tab)
	if len(syms) != 3 {
		t.Fatalf("expected 3 outline symbols, got %d", len(syms))
	}

	// Open Floating Search Dialog (⌘⇧F) and verify live results + preview render cleanly.
	app.openSearchDialog("StartOnboarding")
	tester.Frame()
	if len(app.searchResults) != 2 {
		t.Fatalf("expected 2 search results for StartOnboarding, got %d", len(app.searchResults))
	}

	// Dock to sidebar search tab and render.
	app.searchDialogOpen = false
	app.sidebarTab = 1
	tester.Frame()

	// Exercise Multi-Session Terminal list rendering (stub sessions so headless test doesn't spawn PTYs).
	app.termSessions = []*termSession{
		{id: 1, name: "zsh · demo", err: "headless"},
		{id: 2, name: "go test -watch", err: "headless"},
	}
	app.activeTermID = 1
	app.showBottom = true
	app.bottomTab = bottomTerminal
	tester.Frame()
	app.closeTerminalSession(2)
	if len(app.termSessions) != 1 {
		t.Fatalf("expected 1 terminal session after close, got %d", len(app.termSessions))
	}
	tester.Frame()

	// Exercise GoLand Find Usages floating popup + docked bottom Usages panel.
	app.usagesSymbol = "StartOnboarding"
	app.usagesItems = []engine.UsageItem{
		{
			Kind: "call",
			Location: engine.LocationInfo{
				Path: goFile, RelPath: "app/controller/v1/stream.go", Line: 21, Col: 12,
				Preview: "resp, err := ctrl.streamSvc.StartOnboarding(ctx, id, req)",
			},
			Preview: []engine.SearchPreviewLine{{Line: 21, Text: "resp, err := ctrl.streamSvc.StartOnboarding(ctx, id, req)", IsHit: true}},
		},
		{
			Kind: "test",
			Location: engine.LocationInfo{
				Path: goFile, RelPath: "app/controller/v1/stream_test.go", Line: 15, Col: 8,
				Preview: "svc.StartOnboarding(ctx, \"rest-1\", req)",
			},
			Preview: []engine.SearchPreviewLine{{Line: 15, Text: "svc.StartOnboarding(ctx, \"rest-1\", req)", IsHit: true}},
		},
	}
	app.usagesOpen = true
	app.usagesFilter = "all"
	tester.Frame()
	if len(app.filteredUsages()) != 2 {
		t.Fatalf("expected 2 usages, got %d", len(app.filteredUsages()))
	}
	app.usagesFilter = "call"
	tester.Frame()
	if len(app.filteredUsages()) != 1 {
		t.Fatalf("expected 1 call usage, got %d", len(app.filteredUsages()))
	}
	app.usagesOpen = false
	app.bottomTab = bottomUsages
	tester.Frame()
}

func TestPhase3GitBezierDiffBranchTreeAndIdeaMergeUI(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	write := func(rel, s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ws, rel), []byte(s), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	runGit("init", "-b", "main")
	runGit("config", "user.name", "tester")
	runGit("config", "user.email", "tester@gode.dev")
	write("go.mod", "module demo\n\ngo 1.24\n")
	write("stream.go", "package demo\n\nfunc Start() string {\n\treturn baseCall()\n}\n")
	runGit("add", ".")
	runGit("commit", "-m", "init: base")

	runGit("checkout", "-b", "feat/stream")
	write("stream.go", "package demo\n\n// trace\nfunc Start() string {\n\treturn timeoutCall(15)\n}\n")
	runGit("add", "stream.go")
	runGit("commit", "-m", "feat: timeout")

	runGit("checkout", "main")
	write("stream.go", "package demo\n\nfunc Start() string {\n\treturn retryCall(3)\n}\n")
	runGit("add", "stream.go")
	runGit("commit", "-m", "main: retry")

	// Trigger real conflict by merging feat/stream into main
	mergeOut, mergeErr := exec.Command("git", "-C", ws, "merge", "feat/stream").CombinedOutput()
	unmerged, err := exec.Command("git", "-C", ws, "ls-files", "-u").CombinedOutput()
	if err != nil || !strings.Contains(string(unmerged), "stream.go") {
		t.Fatalf("merge left no conflict in stream.go: merge: %v\n%s\nls-files -u: %v\n%s", mergeErr, mergeOut, err, unmerged)
	}

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.openFileTab(filepath.Join(ws, "stream.go"))

	tester := ui.NewTester(app.view, 1360, 860)
	tester.Frame()

	// 1. Git Sidebar + Branch Picker + New Branch Form
	app.sidebarTab = 2
	tester.Frame()
	app.openBranchPickerModal()
	tester.Frame()
	app.openNewBranchForm(false)
	tester.Frame()
	app.newBranchOpen = false

	// 2. Git Log with Branch Tree + Commit Graph + Detail Card
	app.showBottom = true
	app.bottomTab = bottomGitLog
	tester.Frame()

	// 3. IDEA Conflicts Dialog + 3-Way Merge Revisions Modal (Magic Wand + Sequential Combine + Undo/Reset!)
	// Status drops the error of a git command that fails, as one may on a busy
	// machine, and the next refresh recovers. Record it, and what git says.
	for attempt := 1; len(app.gitStatus.Conflicts) != 1; attempt++ {
		out, statusErr := exec.Command("git", "-C", ws, "status", "--porcelain=v2", "--branch").CombinedOutput()
		msg := fmt.Sprintf("attempt %d: expected 1 conflict in gitStatus, got %+v; git status: %v\n%s", attempt, app.gitStatus, statusErr, out)
		if attempt == 3 {
			t.Fatal(msg)
		}
		t.Log(msg)
		app.refreshGit()
	}
	app.openConflictsDialog()
	tester.Frame()
	app.openIdeaMergeModal("stream.go")
	tester.Frame()
	if app.ideaMergeFile == nil || len(app.ideaMergeFile.Hunks) == 0 {
		t.Fatalf("expected loaded 3-way merge hunks")
	}

	app.ideaResolveSimpleConflicts()
	tester.Frame()
	for i := range app.ideaMergeFile.Hunks {
		if app.ideaMergeFile.Hunks[i].IsConflict() {
			app.ideaMergeApplySide(i, "left", "accept")
			app.ideaMergeApplySide(i, "right", "accept")
		}
	}
	tester.Frame()
	// Verify Undo & Reset work cleanly
	app.ideaMergeUndoStep()
	tester.Frame()
	app.ideaMergeResetAll()
	tester.Frame()
	app.ideaAcceptAll("left")
	tester.Frame()
	// Apply resolved result to real git repo!
	if err := app.gitRepo.SaveResolved(context.Background(), "stream.go", app.ideaMergeFile.RenderResult()); err != nil {
		t.Fatalf("SaveResolved: %v", err)
	}
	app.ideaMergeOpen = false

	// 4. Winc Side-by-Side Bezier Ribbon Diff + Blame
	write("stream.go", "package demo\n\nfunc Start() string {\n\treturn modifiedBezierDiff()\n}\n")
	app.page = 1
	app.cfg.GutterBlame = true
	app.loadGitDiff("stream.go", false)
	tester.Frame()
	if app.gitDiffResult == nil || len(app.gitDiffResult.Hunks) == 0 {
		t.Fatalf("expected Winc Bezier diff hunks, got %+v", app.gitDiffResult)
	}
	_ = git.SideAccepted
}

func TestPhase4PassengerMCPTestsProfilerAndDebugUI(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "calc.go"), []byte("package demo\n\nfunc Add(a, b int) int { return a + b }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "calc_test.go"), []byte(`package demo

import "testing"

func TestAdd(t *testing.T) {
	t.Parallel()
	t.Run("positive", func(t *testing.T) {
		if Add(2, 3) != 5 {
			t.Fatal("mismatch")
		}
	})
}

func BenchmarkAdd(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = Add(i, 1)
	}
}
`), 0o644)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	tester := ui.NewTester(app.view, 1360, 860)
	tester.Frame()

	// 1. Dedicated Tests Tree Panel (real `go test -json` with subtest)
	if _, err := eng.RunTests(context.Background(), gotools.TestRequest{Package: "."}); err != nil {
		t.Fatalf("RunTests: %v", err)
	}
	app.showBottom = true
	app.bottomTab = bottomTests
	tester.Frame()
	app.testFilter = "pass"
	tester.Frame()
	app.testFilter = "all"
	tester.Frame()

	// 2. Dedicated Profiler (pprof) Panel (real benchmark pprof)
	if _, err := eng.RunProfile(context.Background(), gotools.ProfileRequest{
		Kind: "cpu", Package: ".", Bench: "BenchmarkAdd", BenchTime: "100ms",
	}); err != nil {
		t.Fatalf("RunProfile: %v", err)
	}
	app.bottomTab = bottomProfiler
	tester.Frame()
	app.profileKind = "mem"
	tester.Frame()

	// 3. Passenger MCP Gateway Control Center + Live Activity Log + 120s Permission Modal
	_ = eng.RecordMCPCall(context.Background(), engine.MCPCallRecord{
		Tool: "workspace_search", Args: `{"query":"Add"}`, DurationMs: 4, Status: "ok",
	})
	_ = eng.RecordMCPCall(context.Background(), engine.MCPCallRecord{
		Tool: "git_status", Args: "", DurationMs: 9, Status: "ok",
	})
	app.bottomTab = bottomMCP
	tester.Frame()

	// Trigger live blocking Passenger permission request & render the modal
	permErrCh := make(chan error, 1)
	go func() {
		permErrCh <- eng.RequestMCPPermission(context.Background(), "editor_edit", "write", `{"path":"calc.go","old_text":"a + b","new_text":"a + b + 0"}`)
	}()
	deadline := time.Now().Add(2 * time.Second)
	var permID string
	for time.Now().Before(deadline) {
		if p := eng.PendingPermission(); p != nil {
			permID = p.ID
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if permID == "" {
		t.Fatalf("expected PendingPermission to become active")
	}
	// Render frame with Permission Modal + topbar审批 pill active!
	tester.Frame()

	eng.ResolvePermission(permID, "allow_session")
	if err := <-permErrCh; err != nil {
		t.Fatalf("expected allow_session to unblock permission request, got %v", err)
	}
	tester.Frame()

	// 4. Debug panel with Eval history
	app.bottomTab = bottomDebug
	app.evalHistory = []evalHistoryItem{{Expr: "Add(2,3)", Output: "5 (int)"}}
	tester.Frame()
}

func TestWincExplorerAutoFollowCompactFoldersAndOverlays(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	write := func(rel, s string) {
		t.Helper()
		full := filepath.Join(ws, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	runGit("init", "-b", "main")
	runGit("config", "user.name", "tester")
	runGit("config", "user.email", "tester@gode.dev")
	write(".gitignore", ".codegraph/\n")
	write("go.mod", "module harbor\n\ngo 1.24\n")
	write("app/consumer/handler/order.go", "package handler\n\nfunc HandleOrder() {}\nfunc ValidateOrder() {}\n")
	write("app/controller/v1/stream.go", "package v1\n\nfunc Stream() {}\n")
	write(".agents/rules.md", "# rules\n")
	runGit("add", ".")
	runGit("commit", "-m", "init")

	// Create modified, untracked, and ignored items matching Winc screenshot!
	write(".agents/rules.md", "# updated rules\n")
	write(".cursor/config.json", "{}\n")
	write(".codegraph/index.db", "ignored\n")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	tester := ui.NewTester(app.view, 1380, 880)
	tester.Frame()

	// 1. Verify Compact Middle Folders (`consumer / handler`), Git dots, and .codegraph ignored dimming
	nodes := buildFileTree(app.files, app.workspaceDirs, app.gitStatus, "")
	var foundCompact, foundIgnored, foundDotMod, foundDotUntracked bool
	var scan func([]*treeNode)
	scan = func(list []*treeNode) {
		for _, n := range list {
			if n.isDir && n.name == "consumer / handler" {
				foundCompact = true
			}
			if n.isDir && n.name == ".codegraph" && n.ignored {
				foundIgnored = true
			}
			if n.isDir && n.name == ".agents" && n.gitCode == "M" {
				foundDotMod = true
			}
			if n.isDir && n.name == ".cursor" && n.gitCode == "A" {
				foundDotUntracked = true
			}
			scan(n.children)
		}
	}
	scan(nodes)
	if !foundCompact {
		t.Fatalf("expected compacted folder `consumer / handler`")
	}
	if !foundIgnored {
		t.Fatalf("expected `.codegraph` marked gitignored")
	}
	if !foundDotMod || !foundDotUntracked {
		t.Fatalf("expected git status bubbling on .agents (M=%v) and .cursor (A=%v)", foundDotMod, foundDotUntracked)
	}

	// 2. Verify Auto-Follow expands deep ancestors & schedules scroll reveal when navigating to another file!
	app.collapseAllTreeDirs()
	if len(app.expandedDirs) != 0 {
		t.Fatalf("expected all dirs collapsed")
	}
	target := filepath.Join(ws, "app", "consumer", "handler", "order.go")
	app.navigateTo(target, 3, 1)
	if !app.expandedDirs["app"] || !app.expandedDirs["app/consumer/handler"] {
		t.Fatalf("expected auto-follow to expand ancestors of order.go, got %+v", app.expandedDirs)
	}
	if app.pendingTreeReveal != "app/consumer/handler/order.go" {
		t.Fatalf("expected pendingTreeReveal set, got %q", app.pendingTreeReveal)
	}
	tester.Frame()
	if app.pendingTreeReveal != "" {
		t.Fatalf("expected pendingTreeReveal consumed after frame")
	}

	// 3. Verify AI Edit Review Banner, In-File Find & Replace, Command Palette, Go-to-Symbol, and Inline Create
	eng.MarkAgentEdited(target)
	app.openFindBar(true)
	app.findQuery = "Order"
	tester.Frame()

	app.openCommandPalette()
	app.cmdPaletteQuery = "Blame"
	tester.Frame()
	app.cmdPaletteOpen = false

	app.openSymbolPicker()
	app.symbolPickerQuery = "Handle"
	tester.Frame()
	app.symbolPickerOpen = false

	app.beginTreeCreate("new_file", "app/consumer/handler")
	app.treeEditValue = "extra.go"
	tester.Frame()
	app.commitTreeEdit()
	tester.Frame()
	if _, err := os.Stat(filepath.Join(ws, "app/consumer/handler/extra.go")); err != nil {
		t.Fatalf("expected inline created file extra.go: %v", err)
	}
}

func TestLSPRenameQuickFixAndProjectSwitcherUI(t *testing.T) {
	t.Parallel()
	ws1 := t.TempDir()
	ws2 := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws1, "go.mod"), []byte("module alpha\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws1, "alpha.go"), []byte("package alpha\n\nfunc Foo() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws2, "go.mod"), []byte("module beta\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws2, "beta.go"), []byte("package beta\n\nfunc Bar() {}\n"), 0o644)

	eng, err := engine.New(ws1, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() {
		// App may switch engines; close whichever is active at the end.
		if eng != nil {
			_ = eng.Close()
		}
	}()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	var switchedTo string
	app.onWorkspaceSwitch = func(newEng *engine.Engine) {
		switchedTo = newEng.RootDir()
		eng = newEng
	}

	tester := ui.NewTester(app.view, 1360, 860)
	tester.Frame()

	// 1. Render Rename floating card
	app.renameOpen = true
	app.renameOldName = "Foo"
	app.renameNewName = "FooV2"
	tester.Frame()
	app.renameOpen = false

	// 2. Render Quick Fix floating card
	app.quickFixOpen = true
	app.quickFixItems = []engine.CodeActionInfo{
		{Title: `Add import "fmt"`, Kind: "quickfix", IsPreferred: true},
		{Title: "Organize Imports", Kind: "source.organizeImports"},
	}
	tester.Frame()
	app.quickFixOpen = false

	// 3. Render Project Switcher floating card & hot-switch from ws1 -> ws2!
	app.openProjectPicker()
	tester.Frame()
	app.switchWorkspace(ws2)
	tester.Frame()

	if filepath.Clean(app.eng.RootDir()) != filepath.Clean(ws2) || filepath.Clean(switchedTo) != filepath.Clean(ws2) {
		t.Fatalf("expected workspace switched to %s, got root=%s hook=%s", ws2, app.eng.RootDir(), switchedTo)
	}
	if len(app.cfg.RecentWorkspaces) < 2 {
		t.Fatalf("expected both workspaces recorded in RecentWorkspaces, got %+v", app.cfg.RecentWorkspaces)
	}
	if app.activeRelPath() != "beta.go" {
		t.Fatalf("expected beta.go auto-opened in ws2, got %q", app.activeRelPath())
	}
}

func TestRightClickContextMenusEndToEnd(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws, "pkg"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module rcdemo\n\ngo 1.24\n"), 0o644)
	mainGo := filepath.Join(ws, "pkg", "main.go")
	helperGo := filepath.Join(ws, "pkg", "helper.go")
	_ = os.WriteFile(mainGo, []byte("package pkg\n\nfunc HelloWorld() {}\n"), 0o644)
	_ = os.WriteFile(helperGo, []byte("package pkg\n\nfunc Helper() {}\n"), 0o644)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.openFileTab(helperGo)
	app.openFileTab(mainGo)

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// 1. Right-click file in explorer -> Duplicate creates main_copy.go on disk & opens it!
	rightClickSidebarItem(t, tt, "main.go")
	if !tt.HasText("创建副本 (Duplicate)") {
		t.Fatalf("expected file context menu with Duplicate item")
	}
	if err := tt.Click("创建副本 (Duplicate)"); err != nil {
		t.Fatalf("Click Duplicate: %v", err)
	}
	tt.Frame()
	if _, err := os.Stat(filepath.Join(ws, "pkg", "main_copy.go")); err != nil {
		t.Fatalf("expected main_copy.go created via right-click Duplicate: %v", err)
	}

	// 2. Expand Outline section (collapsed by default like Winc) & right-click symbol -> Copy Symbol Name updates clipboard!
	if err := tt.Click("大纲"); err != nil {
		t.Fatalf("Click expand Outline: %v", err)
	}
	tt.Frame()
	tt.Advance(220 * time.Millisecond)
	tt.Frame()
	if err := tt.RightClick("HelloWorld"); err != nil {
		t.Fatalf("RightClick Outline HelloWorld: %v", err)
	}
	if err := tt.Click("复制符号名称"); err != nil {
		t.Fatalf("Click 复制符号名称: %v", err)
	}
	tt.Frame()
	if tt.Clipboard() != "HelloWorld" {
		t.Fatalf("expected clipboard HelloWorld, got %q", tt.Clipboard())
	}

	// 3. Right-click folder -> verify folder context menu actions
	if err := tt.RightClick("pkg"); err != nil {
		t.Fatalf("RightClick folder pkg: %v", err)
	}
	if !tt.HasText("在此目录全局搜索") || !tt.HasText("在此目录打开新终端") || !tt.HasText("运行此包 Go 测试") {
		t.Fatalf("expected rich folder context menu items")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
}
