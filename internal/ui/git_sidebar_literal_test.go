package ui

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/git"
	"gode/internal/theme"
)

// Discarding "a[1].go" from the Git sidebar must never touch "a1.go", which the
// name matches as a glob pathspec, and its undo must restore only a[1].go.
func TestSidebarDiscardGlobLikeNameKeepsSibling(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t,
		map[string]string{"a1.go": "v1\n", "a[1].go": "v1\n"},
		map[string]string{"a1.go": "precious edit\n", "a[1].go": "discard me\n"})
	p := theme.Resolve(theme.Dark, true)
	f := git.FileStatus{RelPath: "a[1].go", Code: "M", Unstaged: true}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			r.app.gitFileRow(c, p, f, false)
		})
	}, 640, 120)
	tt.Frame()

	if err := tt.RightClick("a[1].go"); err != nil {
		t.Fatal(err)
	}
	if err := tt.ChooseMenuItem("放弃更改 (Discard)"); err != nil {
		t.Fatalf("choose discard: %v; menu=%v", err, tt.Menu())
	}
	tt.Frame()

	if got := readWS(t, r.ws, "a[1].go"); got != "v1\n" {
		t.Fatalf("a[1].go not discarded: %q", got)
	}
	if got := readWS(t, r.ws, "a1.go"); got != "precious edit\n" {
		t.Fatalf("sidebar discard of a[1].go destroyed a1.go edits: %q", got)
	}

	r.app.openDiffTab("a[1].go", false)
	r.app.undoDiffOp(r.app.activeDiffTab())
	if got := readWS(t, r.ws, "a[1].go"); got != "discard me\n" {
		t.Fatalf("undo did not restore a[1].go: %q", got)
	}
	if got := readWS(t, r.ws, "a1.go"); got != "precious edit\n" {
		t.Fatalf("undo touched a1.go: %q", got)
	}
}
