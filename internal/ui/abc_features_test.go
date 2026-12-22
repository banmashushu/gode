package ui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
)

// TestBatchABCFeaturesEndToEnd verifies key Batch A/B/C workflows:
//   - Provisional (preview) tab replacement & promotion on edit
//   - Split Editor pane toggle & right-pane rendering
//   - Dirty tab close confirmation modal (Save / Discard / Cancel)
//   - Go-to-Line modal (⌘L)
//   - MyGo native SetBlocks Test CodeLens rendering on *_test.go
//   - Passenger MCP per-tool permission approval ("allow_tool") & Diff preview
func TestBatchABCFeaturesEndToEnd(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("go.mod", "module example.com/abc\n\ngo 1.24\n")
	mustWrite("alpha.go", "package abc\n\nfunc Alpha() int {\n\treturn 1\n}\n")
	mustWrite("beta.go", "package abc\n\nfunc Beta() int {\n\treturn 2\n}\n")
	mustWrite("alpha_test.go", "package abc\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {\n\tif Alpha() != 1 {\n\t\tt.Fail()\n\t}\n}\n")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	tt := ui.NewTester(app.view, 1360, 840)
	tt.Frame()

	// 1. Provisional preview tab replaces unmodified preview slot in-place.
	alphaAbs := filepath.Clean(filepath.Join(ws, "alpha.go"))
	betaAbs := filepath.Clean(filepath.Join(ws, "beta.go"))
	testAbs := filepath.Clean(filepath.Join(ws, "alpha_test.go"))

	app.openFilePreview(betaAbs)
	tt.Frame()
	if app.provisionalAbs != betaAbs {
		t.Fatalf("expected provisionalAbs=%s, got %s", betaAbs, app.provisionalAbs)
	}
	countBefore := len(app.openOrder)
	app.openFilePreview(testAbs)
	tt.Frame()
	if app.provisionalAbs != testAbs || len(app.openOrder) != countBefore {
		t.Fatalf("expected provisional tab to replace in-place (count %d -> %d, prov=%s)", countBefore, len(app.openOrder), app.provisionalAbs)
	}
	// Verify GoLand-style gutter runnable entry detected on alpha_test.go!
	if tab := app.currentTab(); tab == nil || len(app.collectGutterRunnables(tab)) == 0 {
		t.Fatalf("expected GoLand gutter runnable entry on alpha_test.go")
	}

	// 2. Split Editor toggle (⌘\) opens right pane cleanly!
	app.openFileTab(alphaAbs)
	tt.Frame()
	app.toggleSplitPane()
	tt.Frame()
	if !app.splitOpen || app.splitAbs != testAbs {
		t.Fatalf("expected Split Editor to auto-pair alpha.go with alpha_test.go, got open=%v abs=%s", app.splitOpen, app.splitAbs)
	}

	// 3. Go-to-Line modal (⌘L) jumps to line 4.
	tt.Key(ui.Cmd, ui.KeyL)
	tt.Frame()
	if !app.gotoLineOpen {
		t.Fatalf("expected Cmd+L to open Go-to-Line modal")
	}
	app.gotoLineInput = "4"
	tt.Frame()
	if err := tt.Click("跳转"); err != nil {
		t.Fatalf("Click Go-to-Line 跳转: %v", err)
	}
	tt.Frame()
	if app.gotoLineOpen || app.currentTab().editor.CursorPos().Line != 3 {
		t.Fatalf("expected jump to line 4 (0-based 3), got open=%v line=%d", app.gotoLineOpen, app.currentTab().editor.CursorPos().Line)
	}

	// 4. Dirty tab close confirmation modal protects unsaved edits!
	tab := app.currentTab()
	tab.doc.Buffer.EditRemote(editor.Edit{Start: 0, End: 0, Text: "// dirty\n"})
	tt.Frame()
	app.requestCloseTab(tab.doc.AbsPath)
	tt.Frame()
	if !app.dirtyCloseOpen {
		t.Fatalf("expected dirty close confirmation modal for modified tab")
	}
	if err := tt.Click("放弃修改"); err != nil {
		t.Fatalf("Click 放弃修改: %v", err)
	}
	tt.Frame()
	if app.dirtyCloseOpen {
		t.Fatalf("expected dirty close modal to dismiss after discard")
	}

	// 5. Passenger MCP per-tool permission ("allow_tool") & Diff Preview!
	eng.SetMCPPolicy("Ask", false)
	errCh := make(chan error, 1)
	go func() {
		errCh <- eng.RequestMCPPermission(context.Background(), "editor_edit", "write",
			`{"path":"alpha.go","old_text":"return 1","new_text":"return 42"}`)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for eng.PendingPermission() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	tt.Frame()
	if !tt.HasText("代码改动预览") || !tt.HasText("允许此类工具") {
		t.Fatalf("expected Diff Preview and Per-Tool Allow button in MCP permission modal")
	}
	if err := tt.Click("允许此类工具"); err != nil {
		t.Fatalf("Click 允许此类工具: %v", err)
	}
	tt.Frame()
	if permErr := <-errCh; permErr != nil {
		t.Fatalf("expected allow_tool to approve first request, got: %v", permErr)
	}
	// Second call to same tool must pass immediately without prompting!
	if err := eng.RequestMCPPermission(context.Background(), "editor_edit", "write", `{}`); err != nil {
		t.Fatalf("expected second editor_edit call to be auto-approved for session: %v", err)
	}
	// Different risky tool must still require approval!
	ctxShort, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if err := eng.RequestMCPPermission(ctxShort, "git_commit", "write", `{"message":"hi"}`); err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("expected git_commit to still block for approval after allowing only editor_edit, got: %v", err)
	}
}
