package ui

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/git"
)

func TestTreeVisibleRowRangeAndOffsetsMixedHeights(t *testing.T) {
	t.Parallel()
	flat := []flatTreeRow{
		{node: &treeNode{relPath: "repo-a", isDir: true, isWorkspaceRoot: true}, depth: 0, open: true},
		{node: &treeNode{relPath: "repo-a/a.go", isDir: false}, depth: 1},
		{node: &treeNode{relPath: "repo-a/b.go", isDir: false}, depth: 1},
		{node: &treeNode{relPath: "repo-b", isDir: true, isWorkspaceRoot: true}, depth: 0, open: true},
		{node: &treeNode{relPath: "repo-b/c.go", isDir: false}, depth: 1},
	}
	offsets := buildTreeRowOffsets(flat)
	want := []float32{0, 26, 50, 74, 100, 124}
	if !slices.Equal(offsets, want) {
		t.Fatalf("buildTreeRowOffsets = %v, want %v", offsets, want)
	}

	// Empty list returns (0, 0).
	if f, l := treeVisibleRowRange([]float32{0}, 0, 400, treePadTop, 4); f != 0 || l != 0 {
		t.Fatalf("empty range = (%d,%d), want (0,0)", f, l)
	}

	// Stale scrollY past the end of a freshly collapsed tree falls back to a non-empty top window.
	f, l := treeVisibleRowRange(offsets, 9999, 100, treePadTop, 2)
	if f != 0 || l == 0 || l > len(flat) {
		t.Fatalf("stale scrollY range = (%d,%d), want valid top window within [0,%d]", f, l, len(flat))
	}

	// ensureTreeOffsetVisible scrolls down when target is below viewport and up when above.
	var st ui.ScrollState
	st.Y = 0
	if got := ensureTreeOffsetVisible(&st, 100, 124, treePadTop, 80); got <= 0 || st.Y != got {
		t.Fatalf("expected scroll down for row [100,124) in viewH=80, got Y=%v", got)
	}
	st.Y = 90
	if got := ensureTreeOffsetVisible(&st, 26, 50, treePadTop, 80); got != 26 || st.Y != 26 {
		t.Fatalf("expected scroll up to 26 for row [26,50) from Y=90, got Y=%v", got)
	}
}

func TestFileTreeVirtualizationRendersOnlyViewportWindow(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	files := make(map[string]string, 400)
	for i := 0; i < 400; i++ {
		files[filepath.Join("pkg", fmt.Sprintf("file_%03d.go", i))] = "package pkg\n"
	}
	ws := writeWorkspace(t, files)
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.expandedDirs["pkg"] = true

	tt := ui.NewTester(app.view, 1280, 720)
	tt.Frame()
	tt.Frame()

	// At scroll top: early files are rendered, far-bottom files are virtualized out,
	// and full virtual scroll height is preserved via bottom spacer.
	// Use file_002.go (not auto-opened in the top tab bar / breadcrumb) to verify tree row culling.
	if !tt.HasText("file_002.go") {
		t.Fatalf("expected file_002.go visible at scroll top")
	}
	if tt.HasText("file_399.go") || tt.HasText("file_350.go") {
		t.Fatalf("expected far off-screen files to be virtualized out at scroll top")
	}
	if app.treeScroll.MaxY < 8000 {
		t.Fatalf("expected full virtualized scroll MaxY > 8000 for 400 files, got %v", app.treeScroll.MaxY)
	}

	// Scroll to bottom: file_399.go becomes visible and file_002.go is virtualized out.
	app.treeScroll.Y = app.treeScroll.MaxY
	tt.Frame()
	if !tt.HasText("file_399.go") {
		t.Fatalf("expected file_399.go visible after scrolling to bottom (Y=%v MaxY=%v)", app.treeScroll.Y, app.treeScroll.MaxY)
	}
	if tt.HasText("file_002.go") {
		t.Fatalf("expected file_002.go virtualized out at scroll bottom")
	}

	// Keyboard focus jump back to top brings file_002.go immediately into view on the same frame.
	app.pendingTreeFocusScroll = "pkg/file_002.go"
	tt.Frame()
	if !tt.HasText("file_002.go") {
		t.Fatalf("expected pendingTreeFocusScroll to scroll file_002.go back into virtual window (Y=%v)", app.treeScroll.Y)
	}
}

func TestMergedTreeGitStatusCacheAndInvalidation(t *testing.T) {
	t.Parallel()
	wsA := writeWorkspace(t, map[string]string{"a.go": "package a\n"})
	wsB := writeWorkspace(t, map[string]string{"b.go": "package b\n"})

	eng, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	if _, _, err := eng.AddWorkspaceRoot(wsB); err != nil {
		t.Fatalf("AddWorkspaceRoot: %v", err)
	}
	roots := eng.WorkspaceRoots()
	if len(roots) != 2 {
		t.Fatalf("expected 2 workspace roots, got %d", len(roots))
	}

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	cleanA := filepath.Clean(roots[0].Dir)
	cleanB := filepath.Clean(roots[1].Dir)
	app.gitStatusByRoot[cleanA] = git.StatusSnapshot{
		IsRepo:   true,
		Branch:   "main",
		HeadSHA:  "aaa111",
		Unstaged: []git.FileStatus{{RelPath: "a.go", Code: "M", Unstaged: true}},
		Ignored:  map[string]bool{"vendor": true},
	}
	app.gitStatusByRoot[cleanB] = git.StatusSnapshot{
		IsRepo:  true,
		Branch:  "feat",
		HeadSHA: "bbb222",
		Staged:  []git.FileStatus{{RelPath: "b.go", Code: "A"}},
		Ignored: map[string]bool{"dist": true},
	}

	first := app.mergedTreeGitStatus()
	second := app.mergedTreeGitStatus()
	if !first.IsRepo || len(first.Unstaged) != 1 || len(first.Staged) != 1 {
		t.Fatalf("unexpected first merged status: %+v", first)
	}
	if !first.Ignored[roots[0].Name+"/vendor"] || !first.Ignored[roots[1].Name+"/dist"] {
		t.Fatalf("expected prefixed ignored entries in merged status, got %+v", first.Ignored)
	}
	if len(second.Unstaged) != 1 || second.Unstaged[0].RelPath != first.Unstaged[0].RelPath {
		t.Fatalf("expected cached mergedTreeGitStatus to match first snapshot, got %+v", second)
	}

	// Mutating root B must invalidate the cache immediately.
	app.gitStatusByRoot[cleanB] = git.StatusSnapshot{
		IsRepo:   true,
		Branch:   "feat",
		HeadSHA:  "bbb333",
		Staged:   []git.FileStatus{{RelPath: "b.go", Code: "A"}},
		Unstaged: []git.FileStatus{{RelPath: "b2.go", Code: "M", Unstaged: true}},
		Ignored:  map[string]bool{"dist": true, "build": true},
	}
	updated := app.mergedTreeGitStatus()
	if len(updated.Unstaged) != 2 {
		t.Fatalf("expected cache invalidation after root B update (want 2 unstaged), got %+v", updated.Unstaged)
	}
	if !updated.Ignored[roots[1].Name+"/build"] {
		t.Fatalf("expected new ignored entry after cache invalidation, got %+v", updated.Ignored)
	}
}
