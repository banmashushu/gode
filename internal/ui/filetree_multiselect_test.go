package ui

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestDedupeNestedRelPaths(t *testing.T) {
	t.Parallel()
	got := dedupeNestedRelPaths([]string{
		"pkg/sub/c.go",
		"pkg/a.go",
		"pkg",
		"pkg2/other.go",
		"main.go",
		"pkg/a.go",
		"./",
		"",
	})
	want := []string{"pkg", "main.go", "pkg2/other.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("dedupeNestedRelPaths = %v, want %v", got, want)
	}
}

func TestFileTreeMultiSelectShortcutsAndBatchDelete(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	app, ws := newMediaTestApp(t, map[string][]byte{
		"alpha.go":       []byte("package main\nfunc alpha() {}\n"),
		"beta.go":        []byte("package main\nfunc beta() {}\n"),
		"gamma.go":       []byte("package main\nfunc gamma() {}\n"),
		"delta.go":       []byte("package main\nfunc delta() {}\n"),
		"pkg/nested.go":  []byte("package pkg\nfunc Nested() {}\n"),
		"pkg/another.go": []byte("package pkg\nfunc Another() {}\n"),
	})
	// Expand pkg so folder + child rows are all visible in the flat tree.
	app.expandedDirs["pkg"] = true

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// 1. Plain click on alpha.go selects it, previews it, AND keeps focus in the file tree
	// (so keyboard shortcuts immediately target the file tree, not the code editor).
	clickSidebarItem(t, tt, "alpha.go")
	tt.Frame()
	if !app.treeSelected["alpha.go"] || len(app.treeSelected) != 1 {
		t.Fatalf("expected only alpha.go selected after plain click, got %+v", app.treeSelected)
	}
	if tab := app.currentTab(); tab == nil || filepath.Base(tab.doc.AbsPath) != "alpha.go" {
		t.Fatalf("expected alpha.go preview opened, got %+v", tab)
	} else if tab.editor.Focused() {
		t.Fatalf("single click in file tree must keep focus in file tree, not steal to editor")
	}

	// 2. Cmd+Click toggles additional non-contiguous items (gamma.go) without switching the active editor tab.
	clickSidebarItemWith(t, tt, ui.Cmd, "gamma.go")
	tt.Frame()
	if !app.treeSelected["alpha.go"] || !app.treeSelected["gamma.go"] || len(app.treeSelected) != 2 {
		t.Fatalf("expected alpha.go + gamma.go selected after Cmd+Click, got %+v", app.treeSelected)
	}
	if !tt.HasText("已选 2 项") {
		t.Fatalf("expected multi-select bar '已选 2 项', texts=%q", tt.Texts())
	}
	if tab := app.currentTab(); tab == nil || filepath.Base(tab.doc.AbsPath) != "alpha.go" {
		t.Fatalf("Cmd+Click must not switch active editor tab, got %+v", tab)
	}

	// Cmd+Click again (after double-click window) toggles gamma.go back off.
	tt.Advance(time.Second)
	clickSidebarItemWith(t, tt, ui.Cmd, "gamma.go")
	tt.Frame()
	if app.treeSelected["gamma.go"] || !app.treeSelected["alpha.go"] || len(app.treeSelected) != 1 {
		t.Fatalf("expected gamma.go toggled off, got %+v", app.treeSelected)
	}

	// 3. Shift+Click selects contiguous range from alpha.go to gamma.go (alpha.go, beta.go, delta.go, gamma.go).
	// Alphabetical order: pkg, pkg/another.go, pkg/nested.go, alpha.go, beta.go, delta.go, gamma.go.
	tt.Advance(time.Second)
	clickSidebarItem(t, tt, "alpha.go")
	tt.Frame()
	clickSidebarItemWith(t, tt, ui.Shift, "gamma.go")
	tt.Frame()
	for _, want := range []string{"alpha.go", "beta.go", "delta.go", "gamma.go"} {
		if !app.treeSelected[want] {
			t.Fatalf("expected %q in Shift+Click range, got %+v", want, app.treeSelected)
		}
	}
	if !tt.HasText("已选 4 项") {
		t.Fatalf("expected '已选 4 项', texts=%q", tt.Texts())
	}

	// 4. Esc clears multi-selection while tree is focused.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if len(app.treeSelected) != 0 {
		t.Fatalf("expected Esc to clear tree selection, got %+v", app.treeSelected)
	}

	// 5. Keyboard navigation + Shift+Down multi-selection + Cmd+Backspace batch delete!
	// Open beta.go first so we also verify batch delete closes open tabs of deleted files.
	betaAbs := filepath.Clean(filepath.Join(ws, "beta.go"))
	app.openFileTab(betaAbs)
	tt.Frame()

	tt.Advance(time.Second)
	rectBefore := findSidebarItemRect(t, tt, "alpha.go")
	clickSidebarItem(t, tt, "alpha.go")
	tt.Frame()
	if tab := app.currentTab(); tab != nil && tab.editor != nil && tab.editor.Focused() {
		t.Fatalf("after single-clicking alpha.go (rect=%+v), editor stole focus! active=%q suppress=%q pending=%q sel=%+v",
			rectBefore, app.activeAbs, app.suppressAutoFocusAbs, app.pendingFocusEditorAbs, app.treeSelected)
	}
	tt.Key(ui.Shift, ui.KeyDown) // alpha.go + beta.go
	tt.Frame()
	tt.Key(ui.Shift, ui.KeyDown) // alpha.go + beta.go + delta.go
	tt.Frame()
	for _, want := range []string{"alpha.go", "beta.go", "delta.go"} {
		if !app.treeSelected[want] {
			t.Fatalf("expected %q selected via Shift+Down, got %+v", want, app.treeSelected)
		}
	}
	if len(app.treeSelected) != 3 {
		t.Fatalf("expected 3 items selected via Shift+Down, got %+v", app.treeSelected)
	}

	// Press Cmd+Backspace -> opens confirmation modal (does not delete before confirming!).
	tt.Key(ui.Cmd, ui.KeyBackspace)
	tt.Frame()
	if !app.treeDeleteConfirm || len(app.treeDeleteTargets) != 3 {
		t.Fatalf("expected delete confirm modal for 3 items, open=%v targets=%v", app.treeDeleteConfirm, app.treeDeleteTargets)
	}
	if _, err := os.Stat(filepath.Join(ws, "alpha.go")); err != nil {
		t.Fatalf("alpha.go must still exist before confirming delete: %v", err)
	}

	// Press Escape -> cancels without deleting anything.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.treeDeleteConfirm {
		t.Fatalf("expected Escape to cancel delete confirmation modal")
	}
	if _, err := os.Stat(filepath.Join(ws, "alpha.go")); err != nil {
		t.Fatalf("alpha.go must still exist after cancelling delete: %v", err)
	}

	// Re-focus tree & trigger with plain Delete key, then press Enter to confirm batch delete.
	tt.Advance(time.Second)
	clickSidebarItem(t, tt, "alpha.go")
	tt.Frame()
	tt.Key(ui.Shift, ui.KeyDown)
	tt.Frame()
	tt.Key(ui.Shift, ui.KeyDown)
	tt.Frame()
	tt.Key(0, ui.KeyDelete)
	tt.Frame()
	if !app.treeDeleteConfirm || len(app.treeDeleteTargets) != 3 {
		t.Fatalf("expected Delete key to open confirm modal for 3 items, open=%v targets=%v", app.treeDeleteConfirm, app.treeDeleteTargets)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if app.treeDeleteConfirm {
		t.Fatalf("expected delete confirm modal closed after Enter")
	}
	for _, gone := range []string{"alpha.go", "beta.go", "delta.go"} {
		if _, err := os.Stat(filepath.Join(ws, gone)); !os.IsNotExist(err) {
			t.Fatalf("expected %q deleted from disk, stat err=%v", gone, err)
		}
	}
	if _, stillOpen := app.tabs[betaAbs]; stillOpen {
		t.Fatalf("expected deleted file tab beta.go to be closed")
	}
	if _, err := os.Stat(filepath.Join(ws, "gamma.go")); err != nil {
		t.Fatalf("gamma.go must remain untouched: %v", err)
	}

	// 6. Cmd+A selects all remaining visible items (pkg, pkg/another.go, pkg/nested.go, gamma.go);
	// right-clicking a selected item shows multi-select menu and deduplicates pkg + its children to 2 targets!
	tt.Advance(time.Second)
	clickSidebarItem(t, tt, "gamma.go")
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Frame()
	if len(app.treeSelected) != 4 {
		t.Fatalf("expected Cmd+A to select all 4 remaining visible rows, got %+v", app.treeSelected)
	}

	// Open pkg/nested.go in a tab so we verify deleting parent dir pkg closes child tabs too!
	nestedAbs := filepath.Clean(filepath.Join(ws, "pkg", "nested.go"))
	app.openFileTab(nestedAbs)
	tt.Frame()

	// Right-click gamma.go (which is inside the multi-selection) -> multi-select context menu.
	rightClickSidebarItem(t, tt, "gamma.go")
	tt.Frame()
	if err := tt.ChooseMenuItem("删除选中的 2 项"); err != nil {
		t.Fatalf("ChooseMenuItem 删除选中的 2 项 (menu=%v): %v", tt.Menu(), err)
	}
	tt.Frame()
	if !app.treeDeleteConfirm || !slices.Equal(app.treeDeleteTargets, []string{"pkg", "gamma.go"}) {
		t.Fatalf("expected deduplicated targets [pkg gamma.go], open=%v got=%v", app.treeDeleteConfirm, app.treeDeleteTargets)
	}

	// Confirm via danger button click.
	if err := tt.Click("删除 2 项"); err != nil {
		t.Fatalf("Click 删除 2 项: %v", err)
	}
	tt.Frame()
	for _, gone := range []string{"pkg", "gamma.go"} {
		if _, err := os.Stat(filepath.Join(ws, gone)); !os.IsNotExist(err) {
			t.Fatalf("expected %q removed from disk, err=%v", gone, err)
		}
	}
	if _, stillOpen := app.tabs[nestedAbs]; stillOpen {
		t.Fatalf("expected nested tab pkg/nested.go closed when parent folder pkg was deleted")
	}
}

func TestFileTreeKeyboardNavEnterAndMultiBarDelete(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	app, ws := newMediaTestApp(t, map[string][]byte{
		"dir1/sub.go": []byte("package dir1\n"),
		"one.go":      []byte("package main\n"),
		"two.go":      []byte("package main\n"),
	})
	app.expandedDirs["dir1"] = false

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// Click collapsed folder dir1 -> expands it and keeps tree focus.
	if err := tt.Click("dir1"); err != nil {
		t.Fatalf("Click dir1: %v", err)
	}
	tt.Frame()
	if !app.expandedDirs["dir1"] {
		t.Fatalf("expected dir1 expanded on click")
	}
	// Left arrow collapses dir1 while focused in tree.
	tt.Key(0, ui.KeyLeft)
	tt.Frame()
	if app.expandedDirs["dir1"] {
		t.Fatalf("expected Left arrow to collapse dir1")
	}
	// Right arrow expands dir1 again.
	tt.Key(0, ui.KeyRight)
	tt.Frame()
	if !app.expandedDirs["dir1"] {
		t.Fatalf("expected Right arrow to expand dir1")
	}
	// Right arrow on expanded dir1 moves focus to first child dir1/sub.go.
	tt.Key(0, ui.KeyRight)
	tt.Frame()
	if app.treeFocusedRel != "dir1/sub.go" {
		t.Fatalf("expected Right arrow to enter dir1/sub.go, got %q", app.treeFocusedRel)
	}
	// Left arrow on child file jumps focus back to parent folder dir1.
	tt.Key(0, ui.KeyLeft)
	tt.Frame()
	if app.treeFocusedRel != "dir1" {
		t.Fatalf("expected Left arrow on child to jump to parent dir1, got %q", app.treeFocusedRel)
	}

	// Down arrow navigates to one.go, Enter opens & focuses the editor!
	tt.Key(0, ui.KeyLeft) // collapse dir1
	tt.Frame()
	tt.Key(0, ui.KeyDown) // focus one.go
	tt.Frame()
	if app.treeFocusedRel != "one.go" {
		t.Fatalf("expected Down arrow to focus one.go, got %q", app.treeFocusedRel)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if tab := app.currentTab(); tab == nil || filepath.Base(tab.doc.AbsPath) != "one.go" || !tab.editor.Focused() {
		t.Fatalf("expected Enter in file tree to open and focus one.go in editor")
	}

	// Select one.go + two.go via Cmd+Click and click the multi-select bar '删除' button.
	tt.Advance(time.Second)
	if err := tt.Click("one.go"); err != nil {
		t.Fatalf("Click one.go: %v", err)
	}
	tt.Frame()
	if err := tt.ClickWith(ui.Cmd, "two.go"); err != nil {
		t.Fatalf("Cmd+Click two.go: %v", err)
	}
	tt.Frame()
	if err := tt.Click("删除"); err != nil {
		t.Fatalf("Click multi-select bar 删除 button: %v", err)
	}
	tt.Frame()
	if !app.treeDeleteConfirm || len(app.treeDeleteTargets) != 2 {
		t.Fatalf("expected confirm modal for 2 files, open=%v targets=%v", app.treeDeleteConfirm, app.treeDeleteTargets)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	for _, gone := range []string{"one.go", "two.go"} {
		if _, err := os.Stat(filepath.Join(ws, gone)); !os.IsNotExist(err) {
			t.Fatalf("expected %q deleted via multi-select bar, err=%v", gone, err)
		}
	}
}
