package ui

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/theme"
)

func TestGlobalCmdZAndShiftCmdZUndoRedoFolderMove(t *testing.T) {
	t.Parallel()
	runUndoRedoFolderMoveTest(t)
}

func runUndoRedoFolderMoveTest(t *testing.T) {
	t.Helper()
	ws := t.TempDir()
	srcFile := filepath.Join(ws, "pkg", "sub", "a.go")
	otherFile := filepath.Join(ws, "other", "b.go")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(otherFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("package sub\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherFile, []byte("package other\nfunc B() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.openFileTab(srcFile)

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// Simulate accidentally dragging folder `pkg` into `other`.
	app.moveTreeItemToDir(treeDragItem{RelPath: "pkg", IsDir: true}, "other")
	tt.Frame()

	movedFile := filepath.Join(ws, "other", "pkg", "sub", "a.go")
	if _, err := os.Stat(movedFile); err != nil {
		t.Fatalf("expected moved file %s to exist: %v", movedFile, err)
	}
	if app.activeAbs != filepath.Clean(movedFile) {
		t.Fatalf("expected activeAbs remapped to %s, got %s", movedFile, app.activeAbs)
	}

	// Press ⌘Z immediately -> must move `other/pkg` back to `pkg` and remap open tab.
	tt.Key(ui.Cmd, ui.KeyZ)
	tt.Frame()
	if _, err := os.Stat(srcFile); err != nil {
		t.Fatalf("expected ⌘Z to restore %s: %v", srcFile, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "other", "pkg")); !os.IsNotExist(err) {
		t.Fatalf("expected other/pkg to be moved back on ⌘Z")
	}
	if app.activeAbs != filepath.Clean(srcFile) {
		t.Fatalf("expected activeAbs remapped back to %s, got %s", srcFile, app.activeAbs)
	}

	// Press ⇧⌘Z -> must redo the move back to `other/pkg`.
	tt.Key(ui.Cmd|ui.Shift, ui.KeyZ)
	tt.Frame()
	if _, err := os.Stat(movedFile); err != nil {
		t.Fatalf("expected ⇧⌘Z to redo move to %s: %v", movedFile, err)
	}
	if app.activeAbs != filepath.Clean(movedFile) {
		t.Fatalf("expected activeAbs remapped on ⇧⌘Z to %s, got %s", movedFile, app.activeAbs)
	}
}

func TestEditorFallbackCmdZAndShiftCmdZRespectsTextUndoFirst(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	dirFile := filepath.Join(ws, "alpha", "x.go")
	targetDir := filepath.Join(ws, "beta")
	editFile := filepath.Join(ws, "main.go")
	if err := os.MkdirAll(filepath.Dir(dirFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dirFile, []byte("package alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(editFile, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.openFileTab(editFile)

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// Move `alpha` into `beta`, then focus the clean editor `main.go` and press ⌘Z / ⇧⌘Z.
	app.moveTreeItemToDir(treeDragItem{RelPath: "alpha", IsDir: true}, "beta")
	app.pendingFocusTree = false
	app.pendingFocusEditorAbs = filepath.Clean(editFile)
	tt.Frame()

	tt.Key(ui.Cmd, ui.KeyZ)
	tt.Frame()
	if _, err := os.Stat(dirFile); err != nil {
		t.Fatalf("expected clean focused editor ⌘Z fallback to undo recent folder move: %v", err)
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyZ)
	tt.Frame()
	movedFile := filepath.Join(ws, "beta", "alpha", "x.go")
	if _, err := os.Stat(movedFile); err != nil {
		t.Fatalf("expected clean focused editor ⇧⌘Z fallback to redo folder move: %v", err)
	}

	// Now edit `main.go` in the buffer -> ⌘Z MUST undo the buffer text, NOT the folder move!
	tab := app.tabs[filepath.Clean(editFile)]
	tab.doc.Buffer.Edit(editor.Edit{Start: 0, End: 0, Text: "// edited\n"})
	tt.Frame()

	tt.Key(ui.Cmd, ui.KeyZ)
	tt.Frame()
	if tab.doc.Buffer.String() != "package main\nfunc main() {}\n" {
		t.Fatalf("expected ⌘Z to undo editor text first, got %q", tab.doc.Buffer.String())
	}
	if _, err := os.Stat(movedFile); err != nil {
		t.Fatalf("expected folder move to remain intact when editor had text to undo")
	}
}

func TestFileTreeClipboardDuplicateSaveAllAndReopenClosedTab(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	f1 := filepath.Join(ws, "src", "one.go")
	dstDir := filepath.Join(ws, "dst")
	if err := os.MkdirAll(filepath.Dir(f1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f1, []byte("package src\nvar One = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	// 1. Copy `src` folder -> Paste into `dst`, then Undo & Redo losslessly!
	app.copyTreeSelection(nil, []string{"src"})
	app.pasteTreeClipboard("dst")
	copiedFile := filepath.Join(ws, "dst", "src", "one.go")
	if _, err := os.Stat(copiedFile); err != nil {
		t.Fatalf("expected pasted folder file %s: %v", copiedFile, err)
	}
	if !app.undoWorkspaceFS() {
		t.Fatalf("expected undoWorkspaceFS to undo folder paste")
	}
	if _, err := os.Stat(filepath.Join(ws, "dst", "src")); !os.IsNotExist(err) {
		t.Fatalf("expected dst/src removed on Undo")
	}
	if !app.redoWorkspaceFS() {
		t.Fatalf("expected redoWorkspaceFS to restore full folder paste")
	}
	if _, err := os.Stat(copiedFile); err != nil {
		t.Fatalf("expected redo to restore nested file %s: %v", copiedFile, err)
	}

	// 2. Duplicate file & undo.
	app.duplicateTreePath("src/one.go")
	dupPath := filepath.Join(ws, "src", "one_copy.go")
	if _, err := os.Stat(dupPath); err != nil {
		t.Fatalf("expected duplicated file %s: %v", dupPath, err)
	}
	if !app.undoWorkspaceFS() {
		t.Fatalf("expected Undo to remove duplicated file")
	}
	if _, err := os.Stat(dupPath); !os.IsNotExist(err) {
		t.Fatalf("expected %s deleted after Undo", dupPath)
	}

	// 3. Save All (⇧⌘S) & Reopen Closed Tab (⌥⇧⌘T).
	app.openFileTab(f1)
	tab := app.tabs[filepath.Clean(f1)]
	tab.doc.Buffer.Edit(editor.Edit{Start: 0, End: 0, Text: "// saved\n"})
	app.saveAllTabs()
	if tab.doc.Buffer.Modified() {
		t.Fatalf("expected saveAllTabs to flush modified buffer")
	}
	app.closeTab(filepath.Clean(f1))
	if app.activeAbs == filepath.Clean(f1) {
		t.Fatalf("expected tab closed")
	}
	if !app.reopenLastClosedTab() || app.activeAbs != filepath.Clean(f1) {
		t.Fatalf("expected reopenLastClosedTab to restore %s, got %s", f1, app.activeAbs)
	}
}

func TestPanelTransitionBottomSlideMotion(t *testing.T) {
	t.Parallel()
	tr := theme.PanelTransition()
	if tr.Enter == nil || tr.Exit == nil {
		t.Fatalf("expected PanelTransition to define Enter and Exit motions")
	}
	if tr.Enter.YPercent != 100 || tr.Exit.YPercent != 100 {
		t.Fatalf("expected bottom drawer slide YPercent=100, got enter=%v exit=%v", tr.Enter.YPercent, tr.Exit.YPercent)
	}
}

func TestPCKeysCtrlZAndCtrlShiftZUndoRedoFolderMove(t *testing.T) {
	simulatePCKeys(t)
	runUndoRedoFolderMoveTest(t)
}
