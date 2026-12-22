package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
)

func savedMultiRootWorkspace(t testing.TB) (string, string, bool) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	parent := t.TempDir()
	first, second := filepath.Join(parent, "one"), filepath.Join(parent, "two")
	hasGit := true
	var files []string
	for _, dir := range []string{first, second} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for i := range 15 {
			name := fmt.Sprintf("%02d.txt", i)
			files = append(files, filepath.Base(dir)+"/"+name)
			if err := os.WriteFile(filepath.Join(dir, name), []byte(filepath.Base(dir)+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		hasGit = initTestGitRepo(t, dir) && hasGit
		if err := os.WriteFile(filepath.Join(dir, "00.txt"), []byte("disk\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const active = "two/00.txt"
	if err := config.SaveSession(first, config.WorkspaceSession{
		ExtraRoots: []string{second}, OpenFiles: files, ActiveFile: active,
		SplitRightTabs: []string{"one/00.txt"}, ActiveSplitTab: "one/00.txt",
		Cursors:        map[string]config.CursorPos{active: {Line: 1, Col: 2}},
		UnsavedBuffers: map[string]string{active: "pending\nedit\n"},
	}); err != nil {
		t.Fatal(err)
	}
	return first, second, hasGit
}

func newRestoredTestApp(t testing.TB, root string) (*App, func()) {
	t.Helper()
	eng, err := engine.New(root, "gui")
	if err != nil {
		t.Fatal(err)
	}
	app := newAppWithOptions(eng, "", config.DefaultPath(), true, false)
	return app, func() {
		app.stopAllTimers()
		app.cleanupPerAppCaches()
		app.closePlugins()
		app.ai.mgr.Close()
		eng.Close()
	}
}

func TestAsyncMultiRootRestore(t *testing.T) {
	first, second, hasGit := savedMultiRootWorkspace(t)
	app, closeApp := newRestoredTestApp(t, first)
	defer closeApp()
	if len(app.files) != 0 || len(app.workspaceDirs) != 0 || len(app.gitStatusByRoot) != 0 {
		t.Error("restoring tabs ran file or Git scans before the window was attached")
	}
	tab := app.currentTab()
	if len(app.openOrder) != 30 || app.activeAbs != filepath.Join(second, "00.txt") || app.activeGitRoot != second ||
		!app.splitOpen || app.splitAbs != filepath.Join(first, "00.txt") {
		t.Fatalf("restored tabs %v, active %q, Git %q, split %q", app.openOrder, app.activeAbs, app.activeGitRoot, app.splitAbs)
	}
	if pos := tab.editor.CursorPos(); pos.Line != 1 || pos.Col != 2 || tab.doc.Buffer.String() != "pending\nedit\n" {
		t.Fatalf("restored caret %+v, text %q", pos, tab.doc.Buffer.String())
	}
	app.openInitialFile(filepath.Join(first, "00.txt"), 0, 0)
	if len(app.gitStatusByRoot) != 0 || app.activeGitRoot != first {
		t.Error("opening an initial file must switch roots without a synchronous refresh")
	}
	if !hasGit {
		return
	}
	app.openInitialFile(filepath.Join(second, "00.txt"), 0, 0)
	// Drive the same visible panes synchronously after publishing Git status.
	app.deferWorkspaceInit = false
	tt := ui.NewTester(app.view, 1440, 920)
	tt.Frame()
	if tab.headLoaded || tab.editor.DiffBase.String() != "disk\n" {
		t.Fatal("expected a disk baseline until Git status arrives")
	}
	app.refreshGitStatusOnly()
	tt.Frame()
	if tab.editor.DiffBase.String() != "two\n" || app.splitEditor.DiffBase.String() != "one\n" {
		t.Fatal("visible panes did not load HEAD from their respective roots")
	}
	cold := app.tabs[filepath.Join(second, "01.txt")]
	if cold.headLoaded {
		t.Fatal("loaded HEAD for a hidden tab")
	}
	app.openFileTab(cold.doc.AbsPath)
	tt.Frame()
	if !cold.headLoaded || cold.editor.DiffBase == cold.doc.Original {
		t.Fatal("missing HEAD after selecting a restored tab")
	}
}

// Measures the synchronous work before the desktop window is created.
func BenchmarkAsyncMultiRootRestore(b *testing.B) {
	root, _, hasGit := savedMultiRootWorkspace(b)
	if !hasGit {
		b.Skip("requires Git repositories")
	}
	b.ReportAllocs()
	for b.Loop() {
		app, closeApp := newRestoredTestApp(b, root)
		b.StopTimer()
		if len(app.openOrder) != 30 || !app.splitOpen {
			closeApp()
			b.Fatal("incomplete session restore")
		}
		closeApp()
		b.StartTimer()
	}
}

func TestRestoreWindowSizeWithoutTabs(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, tc := range []struct {
		name          string
		remember      bool
		width, height float32
		want          mygo.Size
	}{
		{"saved", true, 1300, 750, mygo.Size{Width: 1300, Height: 750}},
		{"ignore invalid width", true, 800, 750, mygo.Size{Width: 1420, Height: 750}},
		{"ignore invalid height", true, 1200, 2800, mygo.Size{Width: 1200, Height: 900}},
		{"disabled", false, 1300, 750, mygo.Size{Width: 1420, Height: 900}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.RememberWindowBounds = tc.remember
			if err := config.Save(config.DefaultPath(), cfg); err != nil {
				t.Fatal(err)
			}
			if err := config.SaveSession(root, config.WorkspaceSession{WindowWidth: tc.width, WindowHeight: tc.height}); err != nil {
				t.Fatal(err)
			}
			app, closeApp := newRestoredTestApp(t, root)
			defer closeApp()
			if app.initialWindowSize != tc.want {
				t.Errorf("window size = %+v, want %+v", app.initialWindowSize, tc.want)
			}
		})
	}
}

func TestRestoreSavedAISessionBeforeListingHistory(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store := ai.NewSessionStore("")
	save := func(pinned bool) string {
		s := ai.NewDraftSession(root, "claude_cli", ai.BackendClaudeCLI, "", ai.ModeAsk, ai.ApprovalReadOnly)
		s.Pinned = pinned
		s.Messages = []ai.Message{{Role: "user", Text: "hello", Done: true}}
		if err := store.Save(s); err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	saved, pinned := save(false), save(true)
	for _, tc := range []struct{ id, want string }{{saved, saved}, {"missing", pinned}} {
		if err := config.SaveSession(root, config.WorkspaceSession{ActiveAISessionID: tc.id}); err != nil {
			t.Fatal(err)
		}
		app, closeApp := newRestoredTestApp(t, root)
		defer closeApp()
		if app.ai.activeID != tc.want {
			t.Errorf("saved %q: restored %q, want %q", tc.id, app.ai.activeID, tc.want)
		}
		if _, _, _, ok := app.ai.mgr.SnapshotSession(pinned); tc.id == saved && ok {
			t.Error("loaded an unrelated pinned session before restoring the saved session")
		}
	}
}

func TestOpenWindowSnapshotOrderAndQuitProtection(t *testing.T) {
	wsA := t.TempDir()
	wsB := t.TempDir()

	engA, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatalf("engineA: %v", err)
	}
	t.Cleanup(func() { engA.Close() })
	engB, err := engine.New(wsB, "gui")
	if err != nil {
		t.Fatalf("engineB: %v", err)
	}
	t.Cleanup(func() { engB.Close() })

	appA := NewApp(engA, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, appA)
	appB := NewApp(engB, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, appB)

	// Isolate global window registry state for this test.
	winRegMu.Lock()
	savedApps := windowApps
	savedOrder := windowOrder
	savedFocused := lastFocusedWin
	savedPrimary := primaryApp
	windowApps = map[*mygo.Window]*App{}
	windowOrder = nil
	lastFocusedWin = nil
	primaryApp = nil
	winRegMu.Unlock()
	sessFile := filepath.Join(t.TempDir(), "open_windows.json")
	prevSave := saveOpenWindowsFunc
	saveOpenWindowsFunc = func(ws []string) error {
		return config.SaveOpenWindowsTo(sessFile, ws)
	}
	prevQuitting := appQuitting.Swap(false)
	prevRestoring := restoringWindows.Swap(false)
	prevRestoringBg := restoringBackgroundWindows.Swap(false)
	prevDisabled := windowSessionDisabled.Swap(false)
	prevFocus := focusWindowFunc
	focusWindowFunc = func(*mygo.Window) {}
	t.Cleanup(func() {
		winRegMu.Lock()
		windowApps = savedApps
		windowOrder = savedOrder
		lastFocusedWin = savedFocused
		primaryApp = savedPrimary
		winRegMu.Unlock()
		saveOpenWindowsFunc = prevSave
		focusWindowFunc = prevFocus
		appQuitting.Store(prevQuitting)
		restoringWindows.Store(prevRestoring)
		restoringBackgroundWindows.Store(prevRestoringBg)
		windowSessionDisabled.Store(prevDisabled)
		stopGoplsMemLoop()
	})

	winA := &mygo.Window{}
	winB := &mygo.Window{}
	registerWindowApp(winA, appA)
	registerWindowApp(winB, appB)

	// Focus B -> B is saved at index 0 (primary restored window), A follows.
	markWindowFocused(winB)
	wantBA := []string{filepath.Clean(wsB), filepath.Clean(wsA)}
	if got := config.LoadOpenWindowsFrom(sessFile); !slices.Equal(got, wantBA) {
		t.Fatalf("saved open windows after focus B = %v, want %v", got, wantBA)
	}

	// Manually closing B (not quitting) shrinks saved list to [wsA].
	unregisterWindowApp(winB)
	wantA := []string{filepath.Clean(wsA)}
	if got := config.LoadOpenWindowsFrom(sessFile); !slices.Equal(got, wantA) {
		t.Fatalf("saved open windows after closing B manually = %v, want %v", got, wantA)
	}

	// Reopen B, focus A -> saved list is [wsA, wsB].
	registerWindowApp(winB, appB)
	markWindowFocused(winA)
	wantAB := []string{filepath.Clean(wsA), filepath.Clean(wsB)}
	if got := config.LoadOpenWindowsFrom(sessFile); !slices.Equal(got, wantAB) {
		t.Fatalf("saved open windows after focus A = %v, want %v", got, wantAB)
	}

	// Simulate Cmd+Q: MarkAppQuitting preserves BOTH [wsA, wsB] even as windows close sequentially!
	MarkAppQuitting()
	unregisterWindowApp(winB)
	unregisterWindowApp(winA)
	clearAppQuitting()
	if got := config.LoadOpenWindowsFrom(sessFile); !slices.Equal(got, wantAB) {
		t.Fatalf("saved open windows after Cmd+Q = %v, want preserved %v", got, wantAB)
	}
}

func TestFocusExistingWindowDeduplicatesAndSkipSessionPersistProtectsSnapshot(t *testing.T) {
	wsA := t.TempDir()
	wsB := t.TempDir()
	wsTemp := t.TempDir()

	engA, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatalf("engineA: %v", err)
	}
	t.Cleanup(func() { engA.Close() })
	engB, err := engine.New(wsB, "gui")
	if err != nil {
		t.Fatalf("engineB: %v", err)
	}
	t.Cleanup(func() { engB.Close() })
	engTemp, err := engine.New(wsTemp, "gui")
	if err != nil {
		t.Fatalf("engineTemp: %v", err)
	}
	t.Cleanup(func() { engTemp.Close() })

	appA := NewApp(engA, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, appA)
	appB := NewApp(engB, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, appB)
	appTemp := NewApp(engTemp, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, appTemp)

	winRegMu.Lock()
	savedApps := windowApps
	savedOrder := windowOrder
	savedFocused := lastFocusedWin
	savedPrimary := primaryApp
	windowApps = map[*mygo.Window]*App{}
	windowOrder = nil
	lastFocusedWin = nil
	primaryApp = nil
	winRegMu.Unlock()
	sessFile := filepath.Join(t.TempDir(), "open_windows.json")
	prevSave := saveOpenWindowsFunc
	saveOpenWindowsFunc = func(ws []string) error {
		return config.SaveOpenWindowsTo(sessFile, ws)
	}
	var focusedWins []*mygo.Window
	prevFocus := focusWindowFunc
	focusWindowFunc = func(w *mygo.Window) {
		focusedWins = append(focusedWins, w)
	}
	prevQuitting := appQuitting.Swap(false)
	prevRestoring := restoringWindows.Swap(false)
	prevRestoringBg := restoringBackgroundWindows.Swap(false)
	prevDisabled := windowSessionDisabled.Swap(false)
	t.Cleanup(func() {
		winRegMu.Lock()
		windowApps = savedApps
		windowOrder = savedOrder
		lastFocusedWin = savedFocused
		primaryApp = savedPrimary
		winRegMu.Unlock()
		saveOpenWindowsFunc = prevSave
		focusWindowFunc = prevFocus
		appQuitting.Store(prevQuitting)
		restoringWindows.Store(prevRestoring)
		restoringBackgroundWindows.Store(prevRestoringBg)
		windowSessionDisabled.Store(prevDisabled)
		stopGoplsMemLoop()
	})

	winA := &mygo.Window{}
	winB := &mygo.Window{}
	appA.win, appB.win = winA, winB
	registerWindowApp(winA, appA)
	registerWindowApp(winB, appB)

	// 1. Opening an already-open workspace via openWorkspaceInNewWindow focuses winA instead of spawning a duplicate.
	spawnedNew := false
	appB.onOpenNewWindow = func(string) { spawnedNew = true }
	appB.openWorkspaceInNewWindow(wsA)
	if spawnedNew {
		t.Fatalf("expected openWorkspaceInNewWindow(%q) to focus existing window instead of spawning duplicate", wsA)
	}
	if len(focusedWins) != 1 || focusedWins[0] != winA {
		t.Fatalf("expected winA focused, got %v", focusedWins)
	}

	// 2. When windowSessionDisabled is true (e.g. --diff or ephemeral CLI target), registering/closing
	// temporary windows must NEVER overwrite the previously saved [wsA, wsB] snapshot!
	wantSaved := []string{filepath.Clean(wsA), filepath.Clean(wsB)}
	if got := config.LoadOpenWindowsFrom(sessFile); !slices.Equal(got, wantSaved) {
		t.Fatalf("baseline saved open windows = %v, want %v", got, wantSaved)
	}
	windowSessionDisabled.Store(true)
	winTemp := &mygo.Window{}
	registerWindowApp(winTemp, appTemp)
	markWindowFocused(winTemp)
	unregisterWindowApp(winTemp)
	if got := config.LoadOpenWindowsFrom(sessFile); !slices.Equal(got, wantSaved) {
		t.Fatalf("ephemeral window overwrote saved open_windows.json: got %v, want preserved %v", got, wantSaved)
	}
}

func TestRestoredBackgroundWindowDefersGoplsUntilFocused(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mainPath := filepath.Join(ws, "main.go")
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/bgrestore\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	// Construct a restored background window app: must start unfocused and defer LSP startup!
	app := newAppWithOptions(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"), true, true)
	cleanupTestApp(t, app)

	if app.winFocused {
		t.Fatalf("expected restored background window to start with winFocused=false")
	}
	if !app.isDeferringLSPUntilFocus() {
		t.Fatalf("expected restored background window to start with deferLSPUntilFocus=true")
	}

	// Open files as background session restore & split restore do -> activeInLSP must remain 0!
	app.openFileTabDeferredLSP(mainPath)
	app.openInSplit(mainPath)
	totalOpen, activeLSP, _, _ := eng.ActiveLSPDocStats()
	if totalOpen != 1 || activeLSP != 0 {
		t.Fatalf("expected 1 open doc with 0 active LSP docs while deferred in background, got total=%d active=%d", totalOpen, activeLSP)
	}

	// Status bar reflects hibernated/standby state (0 MB) while deferred in background.
	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	if !tt.HasText("· 已休眠") {
		t.Fatalf("expected status bar to display '· 已休眠' while restored background window defers gopls")
	}

	// Focusing the window clears deferLSPUntilFocus and allows on-demand LSP wake.
	app.onWindowFocus()
	if !app.winFocused || app.isDeferringLSPUntilFocus() {
		t.Fatalf("expected onWindowFocus to mark winFocused=true and deferLSPUntilFocus=false")
	}
}

func TestInitialDocumentHonorsRestoredCaretUnlessPositionIsExplicit(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, name := range []string{"notes.txt", "other.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("line one\nline two\nline three\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	err := config.SaveSession(root, config.WorkspaceSession{
		OpenFiles: []string{"notes.txt", "other.txt"}, ActiveFile: "other.txt",
		Cursors: map[string]config.CursorPos{"notes.txt": {Line: 2, Col: 4}},
	})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(root, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := newAppWithOptions(eng, "MCP", config.DefaultPath(), true, false)
	cleanupTestApp(t, app)
	if app.activeAbs != filepath.Join(root, "other.txt") {
		t.Fatal("fixture did not restore the previously active file")
	}

	target := filepath.Join(root, "notes.txt")
	for _, tc := range []struct {
		name                         string
		line, col, wantLine, wantCol int
	}{
		{"Finder document", 0, 0, 2, 4},
		{"CLI line and column", 2, 3, 1, 2},
		{"CLI first position", 1, 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app.openInitialFile(target, tc.line, tc.col)
			if app.activeAbs != target {
				t.Fatalf("opened %q, want %q", app.activeAbs, target)
			}
			pos := app.currentTab().editor.CursorPos()
			if pos.Line != tc.wantLine || pos.Col != tc.wantCol {
				t.Fatalf("caret at %+v, want (%d,%d)", pos, tc.wantLine, tc.wantCol)
			}
		})
	}
}
