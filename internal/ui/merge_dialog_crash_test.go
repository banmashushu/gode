package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
)

// TestIdeaMergeDialogInlineEditBackspaceShiftEnterAndFileSwitchNoPanic guards against
// the crash vectors in the 3-Way Conflict Resolution modal:
//  1. Pressing Backspace on an empty line inside a multi-line Result hunk used to mutate
//     h.ResultLines in-place mid-loop and panic with index out of range.
//  2. Pressing Shift+Enter to insert a line mid-loop used to reallocate h.ResultLines
//     while TextInput held &h.ResultLines[lineI].
//  3. Cmd+Z / Shift+Cmd+Z cycling while rendering Bezier ribbons & overview markers.
//  4. Rapidly switching between two conflicted files via openIdeaMergeModal.
func TestIdeaMergeDialogInlineEditBackspaceShiftEnterAndFileSwitchNoPanic(t *testing.T) {
	t.Parallel()
	_, ws, _ := setupBareAndLocalClones(t)

	// Prepare two files that will both conflict on merge, with multi-line conflict hunks.
	if err := os.WriteFile(filepath.Join(ws, "second.go"), []byte("package main\n\nfunc second() {\n\tprintln(\"base-a\")\n\tprintln(\"base-b\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "second.go")
	runGitForUI(t, ws, "commit", "-m", "add second.go")

	runGitForUI(t, ws, "checkout", "-b", "feat/multi-conflict")
	if err := os.WriteFile(filepath.Join(ws, "base.go"), []byte("package main\n\nfunc base() {\n\tprintln(\"theirs-1\")\n\tprintln(\"theirs-2\")\n\tprintln(\"theirs-3\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "second.go"), []byte("package main\n\nfunc second() {\n\tprintln(\"theirs-second\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "commit", "-am", "theirs multi-line edits")

	runGitForUI(t, ws, "checkout", "main")
	if err := os.WriteFile(filepath.Join(ws, "base.go"), []byte("package main\n\nfunc base() {\n\tprintln(\"ours-1\")\n\tprintln(\"ours-2\")\n\tprintln(\"ours-3\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "second.go"), []byte("package main\n\nfunc second() {\n\tprintln(\"ours-second\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "commit", "-am", "ours multi-line edits")

	// Trigger real merge conflicts in both base.go and second.go.
	_ = exec.Command("git", "-C", ws, "merge", "feat/multi-conflict").Run()

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.refreshGit()
	app.openIdeaMergeModal("base.go")

	tt := ui.NewTester(app.view, 1380, 860)
	tt.Frame()

	if !app.ideaMergeOpen || app.ideaMergeFile == nil || len(app.ideaMergeFile.Hunks) == 0 {
		t.Fatalf("expected 3-Way Merge modal loaded for base.go")
	}

	// Accept Left so hunk 0 has multiple ResultLines.
	tt.Key(ui.Alt, ui.KeyRight)
	tt.Frame()
	beforeLines := len(app.ideaMergeFile.Hunks[0].ResultLines)
	if beforeLines < 3 {
		t.Fatalf("expected >= 3 ResultLines after Accept Left, got %d (%v)", beforeLines, app.ideaMergeFile.Hunks[0].ResultLines)
	}

	// 1. Insert a new line after line 0 via Shift+Enter — must NOT panic and must expand by 1 line.
	st := app.ideaMergeState()
	st.startInlineEdit(app.ideaMergeFile, 0, 0, false)
	tt.Frame()
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Frame()
	if got := len(app.ideaMergeFile.Hunks[0].ResultLines); got != beforeLines+1 {
		t.Fatalf("expected %d ResultLines after Shift+Enter, got %d", beforeLines+1, got)
	}
	if st.editHunk != 0 || st.editLine != 1 {
		t.Fatalf("expected inline edit cursor on inserted line (0,1), got (%d,%d)", st.editHunk, st.editLine)
	}

	// 2. Press Backspace on the newly inserted empty line 1 (which is NOT the last line!) —
	// previously this shrunk h.ResultLines mid-loop and panicked on remaining iterations!
	tt.Key(0, ui.KeyBackspace)
	tt.Frame()
	if got := len(app.ideaMergeFile.Hunks[0].ResultLines); got != beforeLines {
		t.Fatalf("expected %d ResultLines after Backspace on empty line, got %d", beforeLines, got)
	}
	if st.editHunk != 0 || st.editLine != 0 {
		t.Fatalf("expected inline edit cursor to move back to (0,0), got (%d,%d)", st.editHunk, st.editLine)
	}

	// 3. Exit inline edit and rapidly Undo / Redo across multiple frames (painting ribbons & overview bar).
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	for range 3 {
		tt.Key(ui.Cmd, ui.KeyZ)
		tt.Frame()
	}
	for range 3 {
		tt.Key(ui.Cmd|ui.Shift, ui.KeyZ)
		tt.Frame()
	}

	// 4. Rapidly switch to second conflicted file while editing — must reset cleanly without panic.
	st.startInlineEdit(app.ideaMergeFile, 0, 0, false)
	tt.Frame()
	app.openIdeaMergeModal("second.go")
	tt.Frame()
	if !app.ideaMergeOpen || app.ideaMergeFile == nil || app.ideaMergeRelPath != "second.go" {
		t.Fatalf("expected second.go loaded cleanly, rel=%q mf=%v", app.ideaMergeRelPath, app.ideaMergeFile)
	}
	if st.editHunk != -1 || st.editLine != -1 {
		t.Fatalf("expected inline edit cleared on file switch, got (%d,%d)", st.editHunk, st.editLine)
	}
	if !strings.Contains(strings.Join(app.ideaMergeFile.Hunks[0].Left, "\n"), "ours-second") {
		t.Fatalf("expected second.go ours content, got %v", app.ideaMergeFile.Hunks[0].Left)
	}
}
