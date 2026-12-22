package ui

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/theme"
)

func TestVisibleRowRange(t *testing.T) {
	t.Parallel()
	// Fully below viewport.
	if s, e := visibleRowRange(2000, 20, 100, 0, 1000); s != 0 || e != 0 {
		t.Fatalf("below viewport: got [%d,%d), want [0,0)", s, e)
	}
	// Fully above viewport.
	if s, e := visibleRowRange(0, 20, 10, 500, 1500); s != 0 || e != 0 {
		t.Fatalf("above viewport: got [%d,%d), want [0,0)", s, e)
	}
	// Partial slice in the middle of a 1000-line hunk.
	s, e := visibleRowRange(100, 20, 1000, 500, 700)
	if s != 20 || e != 31 {
		t.Fatalf("middle overlap: got [%d,%d), want [20,31)", s, e)
	}
	// Fully contained block.
	s, e = visibleRowRange(200, 20, 5, 0, 1000)
	if s != 0 || e != 5 {
		t.Fatalf("fully contained: got [%d,%d), want [0,5)", s, e)
	}
}

func TestLookupBlameLine(t *testing.T) {
	t.Parallel()
	dense := []git.BlameLine{
		{Line: 1, Author: "alice"},
		{Line: 2, Author: "bob"},
		{Line: 3, Author: "carol"},
	}
	if b := lookupBlameLine(dense, 2); b == nil || b.Author != "bob" {
		t.Fatalf("dense lookup(2) = %+v, want bob", b)
	}
	sparse := []git.BlameLine{
		{Line: 10, Author: "dave"},
		{Line: 25, Author: "erin"},
		{Line: 99, Author: "frank"},
	}
	if b := lookupBlameLine(sparse, 25); b == nil || b.Author != "erin" {
		t.Fatalf("sparse lookup(25) = %+v, want erin", b)
	}
	if b := lookupBlameLine(sparse, 50); b != nil {
		t.Fatalf("sparse lookup(50) = %+v, want nil", b)
	}
}

func TestMultiFileDiffVirtualizationRender(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))

	// Build a large multi-file diff: 120 files x 80 changed lines = 9,600 lines.
	const numFiles = 120
	const linesPerFile = 80
	files := make([]git.FileDiffData, numFiles)
	for fi := 0; fi < numFiles; fi++ {
		rightLines := make([]git.DiffLine, linesPerFile)
		for li := 0; li < linesPerFile; li++ {
			txt := fmt.Sprintf("func File%03dLine%03d() int { return %d }", fi, li, fi*1000+li)
			rightLines[li] = git.DiffLine{
				Num:     li + 1,
				Text:    txt,
				Spans:   []git.WordSpan{{Text: txt, Changed: true}},
				Checked: true,
			}
		}
		files[fi] = git.FileDiffData{
			RelPath: fmt.Sprintf("pkg/file_%03d.go", fi),
			Status:  "A",
			Added:   linesPerFile,
			Hunks: []git.DiffHunk{{
				ID:         0,
				Kind:       "add",
				OldStart:   1,
				NewStart:   1,
				NewCount:   linesPerFile,
				RightLines: rightLines,
				Checked:    true,
			}},
		}
	}

	dt := &diffTab{
		Key:           "diff:all",
		Kind:          diffTabAllChanges,
		Title:         "所有更改",
		MultiFiles:    files,
		ExpandedGaps:  make(map[string]bool),
		SelectedLines: make(map[string]map[int]bool),
	}

	for _, layoutMode := range []int{0, 1} {
		app.diffLayout = layoutMode
		scrollSt := app.diffScrollState(dt.Key)
		scrollSt.Y = 0

		tt := ui.NewTester(func(c *ui.Context) {
			p := theme.Resolve(theme.Dark, true)
			ui.Column(c).Fill().Children(func() {
				app.diffTabView(c, p, dt)
			})
		}, 1200, 720)

		// Frame 1 & 2 at top of scroll: file_000 is visible, file_119 is virtualized out.
		tt.Frame()
		tt.Frame()
		if !tt.HasText("pkg/file_000.go") {
			t.Fatalf("layout=%d: expected top file pkg/file_000.go to be rendered", layoutMode)
		}
		if tt.HasText("pkg/file_119.go") {
			t.Fatalf("layout=%d: expected off-screen pkg/file_119.go to be virtualized out at scroll top", layoutMode)
		}
		if scrollSt.MaxY <= 10000 {
			t.Fatalf("layout=%d: expected full virtual scroll height MaxY > 10000, got %v", layoutMode, scrollSt.MaxY)
		}

		// Scroll to bottom: file_119 becomes visible and file_000 is virtualized out.
		scrollSt.Y = scrollSt.MaxY
		tt.Frame()
		tt.Frame()
		if !tt.HasText("pkg/file_119.go") {
			t.Fatalf("layout=%d: expected bottom file pkg/file_119.go to be rendered after scrolling to bottom", layoutMode)
		}
		if tt.HasText("pkg/file_000.go") {
			t.Fatalf("layout=%d: expected top file pkg/file_000.go to be virtualized out at scroll bottom", layoutMode)
		}
	}
}

func TestSingleHugeHunkLineVirtualization(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))

	const totalLines = 2000
	rightLines := make([]git.DiffLine, totalLines)
	for i := 0; i < totalLines; i++ {
		txt := fmt.Sprintf("var hugeLineMarker_%04d = %d", i+1, i+1)
		rightLines[i] = git.DiffLine{
			Num:     i + 1,
			Text:    txt,
			Spans:   []git.WordSpan{{Text: txt, Changed: true}},
			Checked: true,
		}
	}

	dt := &diffTab{
		Key:     "diff:huge.go",
		Kind:    diffTabFile,
		Title:   "huge.go",
		RelPath: "huge.go",
		Result: &git.FileDiffResult{
			RelPath: "huge.go",
			Status:  "A",
			Added:   totalLines,
			Hunks: []git.DiffHunk{{
				ID:         0,
				Kind:       "add",
				OldStart:   1,
				NewStart:   1,
				NewCount:   totalLines,
				RightLines: rightLines,
				Checked:    true,
			}},
		},
		ExpandedGaps:  make(map[string]bool),
		SelectedLines: make(map[string]map[int]bool),
	}

	scrollSt := app.diffScrollState(dt.Key)
	scrollSt.Y = 0
	tt := ui.NewTester(func(c *ui.Context) {
		p := theme.Resolve(theme.Dark, true)
		ui.Column(c).Fill().Children(func() {
			app.diffTabView(c, p, dt)
		})
	}, 1200, 720)

	tt.Frame()
	tt.Frame()
	if !tt.HasText("hugeLineMarker_0001") {
		t.Fatalf("expected first line marker to be rendered at scroll top")
	}
	if tt.HasText("hugeLineMarker_2000") {
		t.Fatalf("expected last line marker to be virtualized out at scroll top")
	}

	scrollSt.Y = scrollSt.MaxY
	tt.Frame()
	tt.Frame()
	if !tt.HasText("hugeLineMarker_2000") {
		t.Fatalf("expected last line marker to be rendered at scroll bottom")
	}
	if tt.HasText("hugeLineMarker_0001") {
		t.Fatalf("expected first line marker to be virtualized out at scroll bottom")
	}
}
