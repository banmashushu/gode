package ui

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
)

// TestBreakpointsDialogSelectionFollowsBreakpoint: when MCP or the editor adds an earlier
// breakpoint while the dialog is open, the selection (and the condition being typed)
// must stay on the same breakpoint instead of sliding to whatever now sits at its index.
func TestBreakpointsDialogSelectionFollowsBreakpoint(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/bpdialog\n\ngo 1.22\n",
		"main.go": "package main\n\nfunc main() {\n\ta := 1\n\tb := a + 1\n\tc := b + 1\n\td := c + 1\n\te := d + 1\n\t_ = e\n}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()
	mainPath := filepath.Join(ws, "main.go")
	ctx := context.Background()
	for _, line := range []int{5, 9} {
		if _, err := eng.ToggleBreakpoint(ctx, mainPath, line, "", "user"); err != nil {
			t.Fatal(err)
		}
	}

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	tt := ui.NewTester(app.view, 1280, 820)
	app.openBreakpointsModal()
	tt.Frame()
	if err := tt.Click("main.go:9"); err != nil {
		t.Fatalf("Click main.go:9 row: %v (texts=%v)", err, tt.Texts())
	}
	tt.Frame()
	app.bpCondInput = "e > 3" // the user is typing a condition for line 9

	// MCP adds a breakpoint above the selected one.
	if _, err := eng.ToggleBreakpoint(ctx, mainPath, 4, "", "ai"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if app.bpCondInput != "e > 3" {
		t.Fatalf("condition being typed was replaced with %q after an earlier breakpoint was added", app.bpCondInput)
	}
	if err := tt.Click("保存条件"); err != nil {
		t.Fatalf("Click 保存条件: %v", err)
	}
	tt.Frame()

	bps, _ := eng.ListBreakpoints(ctx)
	conds := map[int]string{}
	for _, bp := range bps {
		conds[bp.Line] = bp.Condition
	}
	if conds[9] != "e > 3" || conds[5] != "" || conds[4] != "" {
		t.Fatalf("condition must land on line 9 only, got %v", conds)
	}

	// Removing the selected breakpoint elsewhere falls back to a neighbor and loads its
	// condition instead of keeping stale input for a breakpoint that no longer exists.
	if _, err := eng.ToggleBreakpoint(ctx, mainPath, 9, "", "user"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if app.bpCondInput != "" || !tt.HasText("main.go:5") {
		t.Fatalf("after removing the selected breakpoint, expected a neighbor with an empty condition, input=%q", app.bpCondInput)
	}
}
