package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/keymap"
)

// TestIdeaKeymapShortcutsWhenEditorFocused verifies that authentic JetBrains
// IDEA / GoLand macOS shortcuts (including ⌥⌘← / ⌥⌘→, ⌘D, ⌘⌫, ⌥↑/⌥↓, ⌥⇧↑/↓,
// ⇧Enter, ⌘/, ⇧⌘U, ⌘K, ⌘L, ⌘E, ⌘R, ⇧⌘T, ⌃↑/⌃↓, ⇧⌘F12, and ⇧⌘⌫) execute cleanly
// even while the code editor has keyboard focus (never hijacked by Zed defaults).
func TestIdeaKeymapShortcutsWhenEditorFocused(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	implPath := filepath.Join(ws, "calc.go")
	testPath := filepath.Join(ws, "calc_test.go")

	initialCode := "package calc\n\nfunc Alpha() int {\n\treturn 1\n}\n\nfunc Beta() int {\n\treturn 2\n}\n"
	_ = os.WriteFile(implPath, []byte(initialCode), 0o644)
	_ = os.WriteFile(testPath, []byte("package calc\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {}\n"), 0o644)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	app.openFileTab(implPath)
	app.openFileTab(testPath) // pushes implPath onto navBack!

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()

	// Focus the active editor by clicking inside the editor area.
	tt.ClickAt(620, 260)
	tt.Frame()
	if tab := app.currentTab(); tab == nil || !tab.editor.Focused() {
		t.Fatalf("expected active editor to have keyboard focus after click")
	}

	// 1. ⌥⌘← (IDEA Back) & ⌥⌘→ (IDEA Forward)
	tt.Key(ui.Alt|ui.Cmd, ui.KeyLeft)
	tt.Frame()
	if app.activeAbs != implPath {
		t.Fatalf("expected ⌥⌘← (Back) to jump to %s, got %s", implPath, app.activeAbs)
	}
	tt.Key(ui.Alt|ui.Cmd, ui.KeyRight)
	tt.Frame()
	if app.activeAbs != testPath {
		t.Fatalf("expected ⌥⌘→ (Forward) to jump to %s, got %s", testPath, app.activeAbs)
	}

	// 2. ⌘[ / ⌘] secondary IDEA Back / Forward aliases
	tt.Key(ui.Cmd, ui.KeyBracketLeft)
	tt.Frame()
	if app.activeAbs != implPath {
		t.Fatalf("expected ⌘[ (Back alias) to jump to %s, got %s", implPath, app.activeAbs)
	}

	// Focus implPath editor cleanly.
	tt.ClickAt(620, 260)
	tt.Frame()
	tab := app.currentTab()
	if tab == nil || !tab.editor.Focused() {
		t.Fatalf("expected calc.go editor focused")
	}

	// 3. ⌘D (IDEA Duplicate Line — NOT Zed SelectNext!)
	tab.editor.GoTo(editor.Pos{Line: 3, Col: 2}) // "\treturn 1"
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyD)
	tt.Frame()
	if strings.Count(tab.doc.Buffer.String(), "return 1") != 2 {
		t.Fatalf("expected ⌘D to duplicate 'return 1' line, got:\n%s", tab.doc.Buffer.String())
	}

	// 4. Delete Line (⌘⌫ on macOS, Ctrl+Shift+Delete on Linux/Windows)
	delMods, delKey := testActionStroke(t, app, keymap.ActionDeleteLine)
	tt.Key(delMods, delKey)
	tt.Frame()
	if strings.Count(tab.doc.Buffer.String(), "return 1") != 1 {
		t.Fatalf("expected Delete Line (%s) to delete duplicated 'return 1' line, got:\n%s", keymap.FormatStroke(delMods, delKey), tab.doc.Buffer.String())
	}

	// 5. ⌘/ (Toggle Line Comment — must toggle once, NOT double-toggle!)
	tab.editor.GoTo(editor.Pos{Line: 3, Col: 1})
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeySlash)
	tt.Frame()
	if !strings.Contains(tab.doc.Buffer.Line(3), "//") {
		t.Fatalf("expected ⌘/ to comment line 3, got %q", tab.doc.Buffer.Line(3))
	}
	tt.Key(ui.Cmd, ui.KeySlash)
	tt.Frame()
	if strings.Contains(tab.doc.Buffer.Line(3), "//") {
		t.Fatalf("expected second ⌘/ to uncomment line 3, got %q", tab.doc.Buffer.Line(3))
	}

	// 6. ⌥↑ / ⌥↓ (IDEA Extend / Shrink Selection — NOT Zed MoveLinesUp!)
	tab.editor.GoTo(editor.Pos{Line: 2, Col: 7}) // inside "Alpha"
	tt.Frame()
	tt.Key(ui.Alt, ui.KeyUp)
	tt.Frame()
	sel := tab.editor.Selection()
	if sel.Anchor == sel.Head {
		t.Fatalf("expected ⌥↑ to extend selection over word 'Alpha'")
	}
	tt.Key(ui.Alt, ui.KeyDown)
	tt.Frame()

	// 7. ⇧⌘U (IDEA Toggle Case)
	tab.editor.GoTo(editor.Pos{Line: 2, Col: 7})
	tt.Frame()
	tt.Key(ui.Cmd|ui.Shift, ui.KeyU)
	tt.Frame()
	if !strings.Contains(tab.doc.Buffer.Line(2), "ALPHA") {
		t.Fatalf("expected ⇧⌘U to uppercase Alpha -> ALPHA, got %q", tab.doc.Buffer.Line(2))
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyU)
	tt.Frame()
	if !strings.Contains(tab.doc.Buffer.Line(2), "alpha") {
		t.Fatalf("expected second ⇧⌘U to lowercase ALPHA -> alpha, got %q", tab.doc.Buffer.Line(2))
	}

	// 8. ⌥⇧↓ (IDEA Move Line Down — NOT Zed DuplicateLinesDown!)
	tab.editor.GoTo(editor.Pos{Line: 3, Col: 1}) // "\treturn 1"
	tt.Frame()
	linesBefore := tab.doc.Buffer.LineCount()
	tt.Key(ui.Alt|ui.Shift, ui.KeyDown)
	tt.Frame()
	if tab.doc.Buffer.LineCount() != linesBefore {
		t.Fatalf("expected ⌥⇧↓ to move line (not duplicate): before=%d after=%d", linesBefore, tab.doc.Buffer.LineCount())
	}
	tt.Key(ui.Alt|ui.Shift, ui.KeyUp)
	tt.Frame()

	// 9. ⇧Enter (IDEA Start New Line Below without splitting mid-line!)
	tab.editor.GoTo(editor.Pos{Line: 3, Col: 3}) // mid "\treturn 1"
	tt.Frame()
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Frame()
	if strings.TrimSpace(tab.doc.Buffer.Line(3)) != "return 1" {
		t.Fatalf("expected ⇧Enter to keep 'return 1' intact on line 3, got %q", tab.doc.Buffer.Line(3))
	}
	// Delete the blank line we inserted
	tt.Key(delMods, delKey)
	tt.Frame()

	// 10. ⌃↓ / ⌃↑ (IDEA Next / Previous Method)
	tab.editor.GoTo(editor.Pos{Line: 0, Col: 0})
	tt.Frame()
	tt.Key(ui.Ctrl, ui.KeyDown)
	tt.Frame()
	if tab.editor.CursorPos().Line != 2 {
		t.Fatalf("expected ⌃↓ to jump to Alpha (line 2), got line %d", tab.editor.CursorPos().Line)
	}
	tt.Key(ui.Ctrl, ui.KeyDown)
	tt.Frame()
	if tab.editor.CursorPos().Line != 6 {
		t.Fatalf("expected second ⌃↓ to jump to Beta (line 6), got line %d", tab.editor.CursorPos().Line)
	}

	// 11. ⇧⌘T (GoLand Switch Code <-> Test)
	tt.Key(ui.Cmd|ui.Shift, ui.KeyT)
	tt.Frame()
	if app.activeAbs != testPath {
		t.Fatalf("expected ⇧⌘T to jump from calc.go to calc_test.go, got %s", app.activeAbs)
	}

	// 12. ⇧⌘⌫ (IDEA Last Edit Location jumps back to calc.go!)
	tt.Key(ui.Cmd|ui.Shift, ui.KeyBackspace)
	tt.Frame()
	if app.activeAbs != implPath {
		t.Fatalf("expected ⇧⌘⌫ (Last Edit Location) to jump back to calc.go, got %s", app.activeAbs)
	}

	// 13. ⌘K (Git Commit Sidebar — NOT hijacked by Zed Cmd+K chord!)
	tt.ClickAt(620, 260)
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyK)
	tt.Frame()
	if !app.showSidebar || app.sidebarTab != 2 {
		t.Fatalf("expected ⌘K to open Git Commit sidebar (sidebarTab=2), got show=%v tab=%d", app.showSidebar, app.sidebarTab)
	}

	// 14. ⌘R (IDEA Replace in File)
	tt.Key(ui.Cmd, ui.KeyR)
	tt.Frame()
	if !app.findBarOpen || !app.findReplaceOpen {
		t.Fatalf("expected ⌘R to open Replace bar, got find=%v replace=%v", app.findBarOpen, app.findReplaceOpen)
	}
	app.findBarOpen = false
	app.findReplaceOpen = false

	// 15. ⌘L (IDEA Go to Line — NOT hijacked by Zed SelectLine!)
	tt.ClickAt(620, 260)
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyL)
	tt.Frame()
	if !app.gotoLineOpen {
		t.Fatalf("expected ⌘L to open Go to Line modal")
	}
	app.gotoLineOpen = false

	// 16. ⌘E (IDEA Recent Files — NOT hijacked by Zed UseSelectionForFind!)
	tt.ClickAt(620, 260)
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyE)
	tt.Frame()
	if !app.recentFilesOpen {
		t.Fatalf("expected ⌘E to open Recent Files modal")
	}
	app.recentFilesOpen = false

	// 17. ⇧⌘F12 (IDEA Hide All Tool Windows / restore)
	app.showSidebar = true
	app.showBottom = true
	tt.Frame()
	tt.Key(ui.Cmd|ui.Shift, ui.KeyF12)
	tt.Frame()
	if app.showSidebar || app.showBottom {
		t.Fatalf("expected ⇧⌘F12 to hide all tool windows, got sidebar=%v bottom=%v", app.showSidebar, app.showBottom)
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyF12)
	tt.Frame()
	if !app.showSidebar || !app.showBottom {
		t.Fatalf("expected second ⇧⌘F12 to restore tool windows, got sidebar=%v bottom=%v", app.showSidebar, app.showBottom)
	}
}

func TestCmdClickTriggersOnDefinitionWithIdeaBindings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	implPath := filepath.Join(dir, "main.go")
	src := "package main\n\nfunc targetFunc() {}\n\nfunc main() {\n\ttargetFunc()\n}\n"
	if err := os.WriteFile(implPath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	app.openFileTab(implPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatalf("expected active tab")
	}

	var gotOffset = -1
	tab.editor.OnDefinition = func(off int) {
		gotOffset = off
	}

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()

	// Cmd+Click inside the editor text area (line ~1..5, right of sidebar & gutter).
	tt.Move(420, 140)
	tt.HoldModifiers(ui.Cmd)
	tt.Frame()
	tt.ClickAtWith(ui.Cmd, 420, 140)
	tt.Frame()
	tt.HoldModifiers(0)

	if gotOffset < 0 {
		t.Fatalf("expected Cmd+Click in editor with IDEA st.Bindings to trigger OnDefinition, got offset=%d", gotOffset)
	}
}
