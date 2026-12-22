package ui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gode/internal/dap"
	"gode/internal/engine"
)

// TestPausedDebuggerDoesNotHijackTerminalTab: a new debugger stop brings up the Debug
// panel once, but while it stays paused, unrelated engine changes (gopls diagnostics,
// debuggee output, breakpoint toggles) must not yank the user back from the Terminal tab.
func TestPausedDebuggerDoesNotHijackTerminalTab(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mainPath := filepath.Join(ws, "main.go")
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/hijack\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte("package main\n\nfunc main() {\n\tx := 1\n\t_ = x\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()
	defer func() { _, _ = eng.DebugControl(t.Context(), "stop") }()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	if _, err := eng.ToggleBreakpoint(t.Context(), mainPath, 4, "", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.DebugLaunch(t.Context(), dap.LaunchConfig{Mode: "debug", Program: "."}); err != nil {
		t.Skipf("Delve unavailable: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if s, _ := eng.DebugState(t.Context()); s != nil && s.State == "paused" && s.CurrentLine == 4 {
			break
		}
		if time.Now().After(deadline) {
			s, _ := eng.DebugState(t.Context())
			t.Fatalf("debugger never paused at line 4: %+v", s)
		}
		time.Sleep(50 * time.Millisecond)
	}

	app.showBottom = false
	app.bottomTab = bottomTerminal
	app.onEngineChanged()
	if !app.showBottom || app.bottomTab != bottomDebug {
		t.Fatalf("a new stop should reveal the Debug panel, got showBottom=%v tab=%d", app.showBottom, app.bottomTab)
	}

	app.bottomTab = bottomTerminal // user clicks 终端 while still paused
	if _, err := eng.ToggleBreakpoint(t.Context(), mainPath, 5, "", "user"); err != nil {
		t.Fatal(err)
	}
	app.onEngineChanged()
	app.onEngineChanged()
	if app.bottomTab != bottomTerminal {
		t.Fatalf("engine changes during the same pause must keep the Terminal tab, got tab=%d", app.bottomTab)
	}
}
