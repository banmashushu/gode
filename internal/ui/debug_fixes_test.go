package ui

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/dap"
	"gode/internal/engine"
	"gode/internal/theme"
)

func newDebugFixesTestApp(t *testing.T) *App {
	t.Helper()
	eng, err := engine.New(t.TempDir(), "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
}

func TestDebugConsoleClearResetsScrollAndShowsNewOutput(t *testing.T) {
	t.Parallel()
	app := newDebugFixesTestApp(t)
	lines := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		lines = append(lines, fmt.Sprintf("old log line %d", i))
	}
	snap := &dap.Snapshot{
		State:     "running",
		Mode:      "debug",
		Program:   "./cmd/server",
		Output:    lines,
		OutputSeq: 1,
	}

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Box(c).Fill().Children(func() {
			app.debugConsoleView(c, p, snap)
		})
	}, 960, 320)
	tt.Frame()
	tt.Frame()

	if app.debugConsoleScroll.MaxY <= 0 {
		t.Fatalf("expected large MaxY before Clear, got %v", app.debugConsoleScroll.MaxY)
	}

	if err := tt.Click("清空"); err != nil {
		if err2 := tt.Click("Clear"); err2 != nil {
			t.Fatalf("click Clear button failed: %v / %v", err, err2)
		}
	}
	snap.Output = nil
	snap.OutputSeq++
	tt.Frame()

	if app.debugConsoleScroll.Y != 0 || app.debugConsoleScroll.MaxY != 0 {
		t.Fatalf("expected scroll state reset after Clear, got Y=%v MaxY=%v", app.debugConsoleScroll.Y, app.debugConsoleScroll.MaxY)
	}
	if app.debugConsoleMounted {
		t.Fatal("expected debugConsoleMounted=false while empty after Clear")
	}

	// New logs arrive after Clear: must appear immediately at Y=0 and keep Follow enabled.
	snap.Output = []string{"fresh log alpha", "fresh log beta"}
	snap.OutputSeq++
	tt.Frame()
	tt.Frame()

	if !tt.HasText("fresh log alpha") || !tt.HasText("fresh log beta") {
		t.Fatalf("new log lines after Clear should be visible; scroll Y=%v MaxY=%v follow=%v",
			app.debugConsoleScroll.Y, app.debugConsoleScroll.MaxY, app.debugConsoleFollow)
	}
	if !app.debugConsoleFollow {
		t.Fatal("debugConsoleFollow should stay true when new logs arrive after Clear")
	}
	if app.debugConsoleScroll.Y > 20 {
		t.Fatalf("scroll Y should not jump to stale pre-clear MaxY, got Y=%v", app.debugConsoleScroll.Y)
	}
}

func TestFormatDebugVarValueAndInspectorModal(t *testing.T) {
	t.Parallel()
	// Quoted JSON string auto-detects JSON pretty printing and supports Raw/Text switches.
	rawJSON := `"{\"user\":\"alice\",\"roles\":[\"admin\",\"dev\"]}"`
	disp, canUnq, canJSON, eff := formatDebugVarValue(rawJSON, "auto")
	if !canUnq || !canJSON || eff != "json" {
		t.Fatalf("formatDebugVarValue(json auto) = (canUnq=%v, canJSON=%v, eff=%q)", canUnq, canJSON, eff)
	}
	if !strings.Contains(disp, "\n  \"user\": \"alice\"") {
		t.Fatalf("expected indented JSON, got:\n%s", disp)
	}
	unq, _, _, effUnq := formatDebugVarValue(rawJSON, "unquote")
	if effUnq != "unquote" || unq != `{"user":"alice","roles":["admin","dev"]}` {
		t.Fatalf("unquote mode = (%q, %q)", effUnq, unq)
	}
	rawOut, _, _, effRaw := formatDebugVarValue(rawJSON, "raw")
	if effRaw != "raw" || rawOut != rawJSON {
		t.Fatalf("raw mode = (%q, %q)", effRaw, rawOut)
	}

	if !looksTruncatedDebugValue(`"very long string...+128 more"`) {
		t.Fatal("expected Delve ...+N more preview to be detected as truncated")
	}
	if looksTruncatedDebugValue(`"short"`) {
		t.Fatal("short literal should not be detected as truncated")
	}

	// Opening the inspector modal renders the full formatted value without truncation.
	app := newDebugFixesTestApp(t)
	longVal := `"` + strings.Repeat("token_segment_", 30) + `END_MARKER"`
	app.openDebugVarInspector(dap.Variable{
		Name:         "authToken",
		Value:        longVal,
		Type:         "string",
		EvaluateName: "req.AuthToken",
	})
	app.debugVarModal.loading = false

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Box(c).Fill().Children(func() {
			app.debugVarInspectorModal(c, p)
		})
	}, 960, 640)
	tt.Frame()

	if !tt.HasText("req.AuthToken") || !tt.HasText("END_MARKER") {
		t.Fatalf("inspector modal should render full expression and trailing text")
	}
}
