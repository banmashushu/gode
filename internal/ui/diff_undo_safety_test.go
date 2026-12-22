package ui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
)

const (
	diffSafetyOrig = "package demo\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B() int {\n\treturn 2\n}\n"
	diffSafetyDisk = "package demo\n\nfunc A() int {\n\treturn 10\n}\n\nfunc B() int {\n\treturn 2\n}\n"
)

type diffSafetyRepo struct {
	ws  string
	app *App
}

// newDiffSafetyRepo commits files, then writes edits as unstaged worktree changes.
func newDiffSafetyRepo(t *testing.T, committed, edits map[string]string) *diffSafetyRepo {
	t.Helper()
	SetUILocale("zh-Hans")
	ws := t.TempDir()
	runGitIn(t, ws, "init", "-b", "main")
	if err := appendTestGitConfig(ws, "\n[core]\n\tautocrlf = false\n[user]\n\tname = tester\n\temail = tester@gode.dev\n"); err != nil {
		t.Fatal(err)
	}
	for rel, body := range committed {
		writeWS(t, ws, rel, body)
	}
	runGitIn(t, ws, "add", "-A")
	runGitIn(t, ws, "commit", "-m", "init")
	for rel, body := range edits {
		writeWS(t, ws, rel, body)
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	return &diffSafetyRepo{ws: ws, app: app}
}

func runGitIn(t *testing.T, ws string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", ws}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func writeWS(t *testing.T, ws, rel, body string) {
	t.Helper()
	abs := filepath.Join(ws, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readWS(t *testing.T, ws, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (r *diffSafetyRepo) openDirtyBuffer(t *testing.T, rel, appended string) *editorTab {
	t.Helper()
	abs := filepath.Join(r.ws, filepath.FromSlash(rel))
	r.app.openFileTab(abs)
	tab := r.app.tabs[abs]
	if tab == nil || tab.doc == nil {
		t.Fatalf("no editor tab for %s", rel)
	}
	tab.doc.Buffer.Edit(editor.Edit{Start: tab.doc.Buffer.Len(), End: tab.doc.Buffer.Len(), Text: appended})
	if !tab.doc.Buffer.Modified() {
		t.Fatal("expected modified buffer")
	}
	return tab
}

func (r *diffSafetyRepo) diffTabFor(t *testing.T, rel string) *diffTab {
	t.Helper()
	r.app.openDiffTab(rel, false)
	dt := r.app.activeDiffTab()
	if dt == nil || dt.Result == nil || len(dt.Result.Hunks) == 0 {
		t.Fatalf("no hunks for %s: %+v", rel, dt)
	}
	return dt
}

func (r *diffSafetyRepo) stageHunk(dt *diffTab, rel string) {
	h := dt.Result.Hunks[0]
	r.app.runDiffGitOp(dt, rel, "暂存改动块", func(ctx context.Context) error {
		return r.app.gitRepo.StageHunk(ctx, rel, h)
	})
}

func (r *diffSafetyRepo) revertHunk(dt *diffTab, rel string) {
	h := dt.Result.Hunks[0]
	r.app.runDiffGitOp(dt, rel, "还原改动块", func(ctx context.Context) error {
		return r.app.gitRepo.RevertHunk(ctx, rel, h)
	})
}

func (r *diffSafetyRepo) stagedNames(t *testing.T) string {
	t.Helper()
	return strings.TrimSpace(runGitIn(t, r.ws, "diff", "--cached", "--name-only"))
}

// Issue 1: index-only ops must never clobber an open buffer with unsaved edits.
func TestDiffStageHunkKeepsUnsavedBufferEdits(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t, map[string]string{"demo.go": diffSafetyOrig}, map[string]string{"demo.go": diffSafetyDisk})
	tab := r.openDirtyBuffer(t, "demo.go", "// UNSAVED WORK\n")
	dt := r.diffTabFor(t, "demo.go")

	r.stageHunk(dt, "demo.go")

	if r.stagedNames(t) != "demo.go" {
		t.Fatalf("stage hunk did not stage demo.go")
	}
	if !strings.Contains(tab.doc.Buffer.String(), "UNSAVED WORK") || !tab.doc.Buffer.Modified() {
		t.Fatalf("unsaved buffer edits discarded by Stage hunk: modified=%v", tab.doc.Buffer.Modified())
	}
}

// Issue 1: worktree-rewriting ops are refused up front while the buffer is dirty.
func TestDiffRevertRefusedWhileBufferHasUnsavedEdits(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t, map[string]string{"demo.go": diffSafetyOrig}, map[string]string{"demo.go": diffSafetyDisk})
	tab := r.openDirtyBuffer(t, "demo.go", "// UNSAVED WORK\n")
	dt := r.diffTabFor(t, "demo.go")

	r.revertHunk(dt, "demo.go")

	if got := readWS(t, r.ws, "demo.go"); got != diffSafetyDisk {
		t.Fatalf("revert ran despite unsaved buffer; disk=%q", got)
	}
	if !strings.Contains(tab.doc.Buffer.String(), "UNSAVED WORK") {
		t.Fatalf("buffer lost unsaved edits")
	}
	if len(r.app.diffUndoStack) != 0 {
		t.Fatalf("refused op must not create undo records")
	}
	if !strings.Contains(r.app.statusMsg, "未保存") {
		t.Fatalf("expected unsaved-changes status, got %q", r.app.statusMsg)
	}
}

// Issue 2: undoing a stage restores only the index and keeps edits saved later.
func TestDiffUndoStageRestoresIndexOnlyAndKeepsLaterEdits(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t, map[string]string{"demo.go": diffSafetyOrig}, map[string]string{"demo.go": diffSafetyDisk})
	dt := r.diffTabFor(t, "demo.go")
	r.stageHunk(dt, "demo.go")

	later := diffSafetyDisk + "\nfunc C() int { return 3 }\n"
	writeWS(t, r.ws, "demo.go", later)
	r.app.undoDiffOp(dt)

	if got := readWS(t, r.ws, "demo.go"); got != later {
		t.Fatalf("undo of stage rewrote the worktree; disk=%q", got)
	}
	if staged := r.stagedNames(t); staged != "" {
		t.Fatalf("undo of stage did not restore the index; staged=%q", staged)
	}
	if len(r.app.diffUndoStack) != 0 || len(r.app.diffRedoStack) != 1 {
		t.Fatalf("expected record moved to redo stack, undo=%d redo=%d", len(r.app.diffUndoStack), len(r.app.diffRedoStack))
	}
}

// Issue 2: undo of a worktree op refuses when the file changed after the op.
func TestDiffUndoRevertRefusedWhenFileChangedAfterOp(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t, map[string]string{"demo.go": diffSafetyOrig}, map[string]string{"demo.go": diffSafetyDisk})
	dt := r.diffTabFor(t, "demo.go")
	r.revertHunk(dt, "demo.go")
	if got := readWS(t, r.ws, "demo.go"); got != diffSafetyOrig {
		t.Fatalf("revert failed, disk=%q", got)
	}

	later := diffSafetyOrig + "// later edit\n"
	writeWS(t, r.ws, "demo.go", later)
	r.app.undoDiffOp(dt)

	if got := readWS(t, r.ws, "demo.go"); got != later {
		t.Fatalf("undo clobbered later edits; disk=%q", got)
	}
	if len(r.app.diffUndoStack) != 1 {
		t.Fatalf("refused undo must keep the record, got %d", len(r.app.diffUndoStack))
	}
	if !strings.Contains(r.app.statusMsg, "无法撤回") {
		t.Fatalf("expected refusal status, got %q", r.app.statusMsg)
	}
}

// Issue 2: redo verifies the current state equals entry.Before.
func TestDiffRedoRefusedWhenFileChangedAfterUndo(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t, map[string]string{"demo.go": diffSafetyOrig}, map[string]string{"demo.go": diffSafetyDisk})
	dt := r.diffTabFor(t, "demo.go")
	r.revertHunk(dt, "demo.go")
	r.app.undoDiffOp(dt)
	if got := readWS(t, r.ws, "demo.go"); got != diffSafetyDisk {
		t.Fatalf("undo failed, disk=%q", got)
	}

	later := diffSafetyDisk + "// later edit\n"
	writeWS(t, r.ws, "demo.go", later)
	r.app.redoDiffOp(dt)

	if got := readWS(t, r.ws, "demo.go"); got != later {
		t.Fatalf("redo clobbered later edits; disk=%q", got)
	}
	if len(r.app.diffRedoStack) != 1 {
		t.Fatalf("refused redo must keep the record, got %d", len(r.app.diffRedoStack))
	}
	if !strings.Contains(r.app.statusMsg, "无法重做") {
		t.Fatalf("expected refusal status, got %q", r.app.statusMsg)
	}
}

// Issue 1+2: undo of a worktree op is refused while the buffer has unsaved edits.
func TestDiffUndoRevertRefusedWhileBufferHasUnsavedEdits(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t, map[string]string{"demo.go": diffSafetyOrig}, map[string]string{"demo.go": diffSafetyDisk})
	abs := filepath.Join(r.ws, "demo.go")
	r.app.openFileTab(abs)
	dt := r.diffTabFor(t, "demo.go")
	r.revertHunk(dt, "demo.go")

	tab := r.app.tabs[abs]
	tab.doc.Buffer.Edit(editor.Edit{Start: tab.doc.Buffer.Len(), End: tab.doc.Buffer.Len(), Text: "// UNSAVED WORK\n"})
	r.app.undoDiffOp(dt)

	if got := readWS(t, r.ws, "demo.go"); got != diffSafetyOrig {
		t.Fatalf("undo rewrote worktree despite unsaved buffer; disk=%q", got)
	}
	if !strings.Contains(tab.doc.Buffer.String(), "UNSAVED WORK") || !tab.doc.Buffer.Modified() {
		t.Fatalf("buffer lost unsaved edits")
	}
	if len(r.app.diffUndoStack) != 1 {
		t.Fatalf("refused undo must keep the record")
	}
	if !strings.Contains(r.app.statusMsg, "未保存") {
		t.Fatalf("expected unsaved-changes status, got %q", r.app.statusMsg)
	}
}

// Issue 2: ⌘Z in X's diff tab must never undo an operation on file Y.
func TestDiffUndoScopedToCurrentFile(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t,
		map[string]string{"x.go": diffSafetyOrig, "y.go": diffSafetyOrig},
		map[string]string{"x.go": diffSafetyDisk, "y.go": diffSafetyDisk})
	dtY := r.diffTabFor(t, "y.go")
	r.stageHunk(dtY, "y.go")
	dtX := r.diffTabFor(t, "x.go")

	if _, ok := r.app.latestDiffUndoFor("x.go"); ok {
		t.Fatalf("latestDiffUndoFor(x.go) fell back to y.go's record")
	}
	r.app.undoDiffOp(dtX)
	r.app.undoDiffOpKey(dtX, false)

	if staged := r.stagedNames(t); staged != "y.go" {
		t.Fatalf("undo in x.go tab touched y.go; staged=%q", staged)
	}
	if len(r.app.diffUndoStack) != 1 {
		t.Fatalf("y.go record must be kept, got %d", len(r.app.diffUndoStack))
	}
}

// Issue 3: discarding an untracked directory needs explicit confirmation and is never undoable.
func TestDiscardUntrackedDirRequiresConfirmationAndHasNoUndo(t *testing.T) {
	r := newDiffSafetyRepo(t, map[string]string{"keep.go": "x\n"}, nil)
	writeWS(t, r.ws, "newdir/a.go", "precious A\n")
	writeWS(t, r.ws, "newdir/b.go", "precious B\n")

	answer, asked := false, 0
	prev := diffDirDiscardConfirm
	diffDirDiscardConfirm = func(a *App, relPath string, done func(bool)) {
		asked++
		done(answer)
	}
	t.Cleanup(func() { diffDirDiscardConfirm = prev })

	discard := func() {
		r.app.runDiffGitOp(nil, "newdir", "放弃更改 newdir", func(ctx context.Context) error {
			return r.app.gitRepo.DiscardFile(ctx, "newdir")
		})
	}
	discard()
	if asked != 1 {
		t.Fatalf("expected one confirmation prompt, got %d", asked)
	}
	if _, err := os.Stat(filepath.Join(r.ws, "newdir", "a.go")); err != nil {
		t.Fatalf("directory deleted without confirmation: %v", err)
	}

	answer = true
	discard()
	if _, err := os.Stat(filepath.Join(r.ws, "newdir")); !os.IsNotExist(err) {
		t.Fatalf("confirmed discard did not delete directory: %v", err)
	}
	if len(r.app.diffUndoStack) != 0 {
		t.Fatalf("directory discard must not create an undo record")
	}
	for _, toast := range r.app.pendingToasts {
		if strings.Contains(toast.Description, "⌘Z") || strings.Contains(toast.Description, "恢复") {
			t.Fatalf("misleading recoverable toast for directory discard: %+v", toast)
		}
	}
}

// Issue 5: undo/redo/ops are ignored while another diff op is in flight.
func TestDiffOpsRejectedWhileAnotherIsInFlight(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t, map[string]string{"demo.go": diffSafetyOrig}, map[string]string{"demo.go": diffSafetyDisk})
	dt := r.diffTabFor(t, "demo.go")
	r.revertHunk(dt, "demo.go")

	if !r.app.beginDiffOp() {
		t.Fatal("beginDiffOp should succeed when idle")
	}
	r.app.undoDiffOp(dt)
	ran := false
	r.app.runDiffGitOp(dt, "demo.go", "暂存改动块", func(ctx context.Context) error {
		ran = true
		return nil
	})
	if got := readWS(t, r.ws, "demo.go"); got != diffSafetyOrig || ran {
		t.Fatalf("op ran while another was in flight; disk=%q ran=%v", got, ran)
	}
	if len(r.app.diffUndoStack) != 1 {
		t.Fatalf("busy undo must keep the record")
	}
	r.app.endDiffOp()

	r.app.undoDiffOp(dt)
	if got := readWS(t, r.ws, "demo.go"); got != diffSafetyDisk {
		t.Fatalf("undo after busy cleared failed; disk=%q", got)
	}
}

// Issue 5: auto-repeat of a held ⌘Z / ⇧⌘Z is ignored.
func TestDiffUndoRedoKeyRepeatIgnored(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t, map[string]string{"demo.go": diffSafetyOrig}, map[string]string{"demo.go": diffSafetyDisk})
	dt := r.diffTabFor(t, "demo.go")
	r.revertHunk(dt, "demo.go")

	r.app.undoDiffOpKey(dt, true)
	if got := readWS(t, r.ws, "demo.go"); got != diffSafetyOrig {
		t.Fatalf("key-repeat undo was not ignored; disk=%q", got)
	}
	r.app.undoDiffOpKey(dt, false)
	if got := readWS(t, r.ws, "demo.go"); got != diffSafetyDisk {
		t.Fatalf("undo key press failed; disk=%q", got)
	}
	r.app.redoDiffOpKey(dt, true)
	if got := readWS(t, r.ws, "demo.go"); got != diffSafetyDisk {
		t.Fatalf("key-repeat redo was not ignored; disk=%q", got)
	}
	r.app.redoDiffOpKey(dt, false)
	if got := readWS(t, r.ws, "demo.go"); got != diffSafetyOrig {
		t.Fatalf("redo key press failed; disk=%q", got)
	}
}
