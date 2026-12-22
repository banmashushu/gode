package ui

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func filterDeleteFixture(t *testing.T) (*App, string) {
	t.Helper()
	return newMediaTestApp(t, map[string][]byte{
		"pkg/a_test.go": []byte("package pkg\n"),
		"pkg/keep.go":   []byte("package pkg\n"),
		"main.go":       []byte("package main\n"),
		"main_test.go":  []byte("package main\n"),
	})
}

func sortedSelection(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// TestFileTreeFilterSelectAllNeverTargetsContainerDirs reproduces the filter-mode
// data-loss bug: with filter `_test`, ⌘A used to also select the force-expanded
// `pkg` container row, so batch delete removed the whole folder including the
// non-matching pkg/keep.go while the confirmation only listed "pkg".
func TestFileTreeFilterSelectAllNeverTargetsContainerDirs(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	app, ws := filterDeleteFixture(t)
	app.treeFilterOpen = true
	app.treeFilter = "_test"

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()
	if err := tt.Click("main_test.go"); err != nil {
		t.Fatalf("Click main_test.go: %v", err)
	}
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Frame()

	want := []string{"main_test.go", "pkg/a_test.go"}
	if got := sortedSelection(app.treeSelected); !slices.Equal(got, want) {
		t.Fatalf("⌘A in filter mode must select only matching files, got %v want %v", got, want)
	}

	tt.Key(0, ui.KeyDelete)
	tt.Frame()
	targets := append([]string(nil), app.treeDeleteTargets...)
	sort.Strings(targets)
	if !app.treeDeleteConfirm || !slices.Equal(targets, want) {
		t.Fatalf("confirmation must list exactly the matching files, open=%v targets=%v", app.treeDeleteConfirm, app.treeDeleteTargets)
	}
	for _, rel := range want {
		if !tt.HasText(rel) {
			t.Fatalf("confirmation should list %q, texts=%q", rel, tt.Texts())
		}
	}

	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	for _, keep := range []string{"pkg/keep.go", "main.go"} {
		if _, err := os.Stat(filepath.Join(ws, filepath.FromSlash(keep))); err != nil {
			t.Fatalf("non-matching %s must survive filter select-all delete: %v", keep, err)
		}
	}
	for _, gone := range want {
		if _, err := os.Stat(filepath.Join(ws, filepath.FromSlash(gone))); !os.IsNotExist(err) {
			t.Fatalf("matching %s should be deleted, err=%v", gone, err)
		}
	}
}

// TestFileTreeFilterShiftRangeSkipsContainerDirs ensures Shift-range selection in
// filter mode never pulls in directory rows that are only shown as containers.
func TestFileTreeFilterShiftRangeSkipsContainerDirs(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	app, _ := filterDeleteFixture(t)
	app.treeFilterOpen = true
	app.treeFilter = "_test"

	// Mouse Shift+Click range from main_test.go up to the pkg container row.
	_, flat, _ := app.cachedVisibleFileTree()
	app.setSingleTreeSelection("main_test.go", false)
	app.selectTreeRange(flat, "pkg", false)
	if got, want := sortedSelection(app.treeSelected), []string{"main_test.go", "pkg/a_test.go"}; !slices.Equal(got, want) {
		t.Fatalf("Shift-range in filter mode selected %v, want %v", got, want)
	}

	// Keyboard Shift+Up from pkg/a_test.go onto the pkg container row.
	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()
	tt.Advance(time.Second)
	if err := tt.Click("a_test.go"); err != nil {
		t.Fatalf("Click a_test.go: %v", err)
	}
	tt.Frame()
	tt.Key(ui.Shift, ui.KeyUp)
	tt.Frame()
	if app.treeFocusedRel != "pkg" {
		t.Fatalf("Shift+Up should move focus to pkg, got %q", app.treeFocusedRel)
	}
	if got, want := sortedSelection(app.treeSelected), []string{"pkg/a_test.go"}; !slices.Equal(got, want) {
		t.Fatalf("Shift+Up in filter mode selected %v, want %v", got, want)
	}

	// Without a filter, folders remain selectable by range as before.
	app.treeFilter = ""
	app.treeFilterOpen = false
	app.expandedDirs["pkg"] = true
	_, flat, _ = app.cachedVisibleFileTree()
	app.setSingleTreeSelection("pkg/keep.go", false)
	app.selectTreeRange(flat, "pkg", false)
	if !app.treeSelected["pkg"] {
		t.Fatalf("outside filter mode Shift-range should still include folder rows, got %v", sortedSelection(app.treeSelected))
	}
}

// TestFileTreeDeleteConfirmWarnsAboutUnsavedTabs makes the delete confirmation state
// how many affected open files have unsaved edits that will be discarded.
func TestFileTreeDeleteConfirmWarnsAboutUnsavedTabs(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	app, ws := newMediaTestApp(t, map[string][]byte{
		"pkg/dirty.go": []byte("package pkg\n"),
		"pkg/clean.go": []byte("package pkg\n"),
		"other.go":     []byte("package main\n"),
	})
	dirtyAbs := filepath.Join(ws, "pkg", "dirty.go")
	otherAbs := filepath.Join(ws, "other.go")
	app.openFileTab(filepath.Join(ws, "pkg", "clean.go"))
	app.openFileTab(dirtyAbs)
	app.openFileTab(otherAbs)
	for _, abs := range []string{dirtyAbs, otherAbs} {
		tab := app.tabs[abs]
		if tab == nil {
			t.Fatalf("tab for %s not open", abs)
		}
		tab.doc.Buffer.Edit(editor.Edit{Start: tab.doc.Buffer.Len(), End: tab.doc.Buffer.Len(), Text: "// unsaved\n"})
		if !tab.doc.Buffer.Modified() {
			t.Fatalf("expected %s buffer to be modified", abs)
		}
	}

	tt := ui.NewTester(app.view, 1360, 860)
	app.requestDeleteTreePaths([]string{"pkg"})
	tt.Frame()
	const warn = "1 个受影响的已打开文件有未保存的更改"
	if !tt.HasText(warn) {
		t.Fatalf("delete confirmation must warn about 1 unsaved affected file, texts=%q", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()

	app.requestDeleteTreePaths([]string{"pkg", "other.go"})
	tt.Frame()
	if !tt.HasText("2 个受影响的已打开文件有未保存的更改") {
		t.Fatalf("delete confirmation must count 2 unsaved affected files, texts=%q", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()

	app.requestDeleteTreePaths([]string{"pkg/clean.go"})
	tt.Frame()
	if !app.treeDeleteConfirm {
		t.Fatalf("expected confirmation for pkg/clean.go")
	}
	if tt.HasText("未保存的更改") {
		t.Fatalf("no unsaved warning expected when affected tabs are clean, texts=%q", tt.Texts())
	}
}
