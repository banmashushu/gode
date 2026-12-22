package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/keymap"
)

func testActionStroke(t *testing.T, app *App, id keymap.ActionID) (ui.Modifiers, ui.Key) {
	t.Helper()
	for _, b := range app.bindings {
		if b.ID == id {
			mods, key, ok := keymap.ParseStroke(b.Stroke)
			if !ok {
				t.Fatalf("unparseable stroke %q for action %s", b.Stroke, id)
			}
			return mods, key
		}
	}
	t.Fatalf("missing keymap binding for action %s", id)
	return 0, ui.KeyUnknown
}

// TestCtrlRRunsConfigChosenInRunPicker ensures ⌃R ("Run current configuration") runs the
// configuration selected in the terminal header run picker — the same one the green ▶
// button runs — instead of whatever was last highlighted in the Run/Debug dialog, and
// that auto-detected project tasks chosen in the picker are honored too.
func TestCtrlRRunsConfigChosenInRunPicker(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "Makefile"), []byte("gode-hello:\n\t@echo gode-hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	defer app.closeAllTerminals()
	app.runConfigs.Configs = []config.RunConfig{
		{Name: "alpha", Kind: "command", Command: "echo", CommandArgs: []string{"gode-rc-alpha"}},
		{Name: "beta", Kind: "command", Command: "echo", CommandArgs: []string{"gode-rc-beta"}},
	}
	// The Run/Debug Configurations dialog last highlighted "alpha"...
	app.runConfigSelIdx = 0
	// ...then the user switched to "beta" in the run picker, which only sets Active.
	app.runConfigs.Active = "beta"

	runMods, runKey := testActionStroke(t, app, keymap.ActionRunProject)
	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	tt.Key(runMods, runKey)
	tt.Frame()
	if !strings.Contains(app.statusMsg, "gode-rc-beta") {
		t.Fatalf("Run shortcut should run the picker's active config \"beta\", status=%q", app.statusMsg)
	}

	var detected *config.RunConfig
	for _, rc := range app.mergedRunConfigs() {
		if rc.AutoDetected && strings.Contains(rc.ShellCommand(), "gode-hello") {
			rcCopy := rc
			detected = &rcCopy
			break
		}
	}
	if detected == nil {
		t.Fatalf("expected the Makefile target to be auto-detected, got %+v", app.mergedRunConfigs())
	}
	app.runConfigs.Active = detected.Name
	tt.Key(runMods, runKey)
	tt.Frame()
	if !strings.Contains(app.statusMsg, "gode-hello") {
		t.Fatalf("Run shortcut should run the auto-detected task chosen in the picker (%q), status=%q", detected.Name, app.statusMsg)
	}
}

// TestCtrlDDebugsConfigChosenInRunPicker ensures ⌃D debugs the run picker's active
// configuration even while a different `package main` file is open, and falls back to the
// current-file target (without clobbering the picker) when the chosen config can't be
// debugged by Delve, such as a multi-package `./...` test task.
func TestCtrlDDebugsConfigChosenInRunPicker(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	files := map[string]string{
		"go.mod":             "module example.com/pick\n\ngo 1.22\n",
		"cmd/web/main.go":    "package main\n\nfunc main() {}\n",
		"cmd/worker/main.go": "package main\n\nfunc main() {}\n",
	}
	for rel, body := range files {
		abs := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()
	stopDebug := func() { _, _ = eng.DebugControl(t.Context(), "stop") }
	defer stopDebug()
	// The shortcut launches Delve asynchronously; wait until the launch for program has
	// finished starting before stopping it, so no session (and its temp build dir)
	// outlives the test.
	settleAndStopDebug := func(program string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			s, _ := eng.DebugState(t.Context())
			if s != nil && s.Program == program && s.State != "starting" && s.State != "idle" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("debug launch of %s never finished starting: %+v", program, s)
			}
			time.Sleep(20 * time.Millisecond)
		}
		stopDebug()
	}

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	app.runConfigs.Configs = []config.RunConfig{
		{Name: "web", Mode: "debug", Package: "./cmd/web"},
		{Name: "worker", Mode: "debug", Package: "./cmd/worker"},
	}
	app.runConfigs.Active = "worker"
	app.openFileTab(filepath.Join(ws, "cmd/web/main.go"))

	dbgMods, dbgKey := testActionStroke(t, app, keymap.ActionDebugProject)
	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	tt.Key(dbgMods, dbgKey)
	tt.Frame()
	if app.lastDebugCfg == nil || app.lastDebugLabel != "worker" || app.lastDebugCfg.Program != "./cmd/worker" {
		t.Fatalf("Debug shortcut should debug the picker's active config \"worker\", got label=%q cfg=%+v", app.lastDebugLabel, app.lastDebugCfg)
	}
	settleAndStopDebug("./cmd/worker")

	const multiPkgTests = "Go Test (./...)"
	app.runConfigs.Active = multiPkgTests
	app.lastDebugCfg, app.lastDebugLabel = nil, ""
	tt.Key(dbgMods, dbgKey)
	tt.Frame()
	if app.lastDebugCfg == nil || app.lastDebugCfg.Program != "./cmd/web" {
		t.Fatalf("non-debuggable pick should fall back to the open main package ./cmd/web, got label=%q cfg=%+v", app.lastDebugLabel, app.lastDebugCfg)
	}
	if app.runConfigs.Active != multiPkgTests {
		t.Fatalf("Debug shortcut fallback must not change the picker selection, Active=%q", app.runConfigs.Active)
	}
	settleAndStopDebug("./cmd/web")
}
