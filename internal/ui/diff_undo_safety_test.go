package ui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/git"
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

func TestGitDiscardOptimisticRemovalBatchDirAndLiveAsyncRefresh(t *testing.T) {
	t.Parallel()
	r := newDiffSafetyRepo(t,
		map[string]string{
			"dir/tracked.go": "package dir\nfunc A() {}\n",
			"other.go":       "package main\nfunc B() {}\n",
		},
		map[string]string{
			"dir/tracked.go": "package dir\nfunc A() { println(1) }\n",
			"dir/new1.go":    "package dir\nfunc N1() {}\n",
			"dir/new2.go":    "package dir\nfunc N2() {}\n",
			"other.go":       "package main\nfunc B() { println(2) }\n",
		},
	)
	// Also stage a separate change on other.go so we confirm optimistic removal
	// only clears Unstaged and leaves Staged + sibling root cache intact.
	runGitIn(t, r.ws, "add", "other.go")
	writeWS(t, r.ws, "other.go", "package main\nfunc B() { println(3) }\n")
	r.app.refreshGit()

	siblingRoot := filepath.Join(t.TempDir(), "sibling")
	r.app.gitStatusByRoot[siblingRoot] = git.StatusSnapshot{IsRepo: true, Branch: "sib-branch"}

	// Open clean tracked buffer before batch discard so we verify disk sync.
	trackedAbs := filepath.Join(r.ws, "dir", "tracked.go")
	r.app.openFileTab(trackedAbs)
	if got := r.app.tabs[trackedAbs].doc.Buffer.String(); !strings.Contains(got, "println(1)") {
		t.Fatalf("expected dirty tracked.go loaded in tab, got %q", got)
	}

	// Simulate live desktop window with async postUI queue.
	// Isolate from GlobalHub() redraw broadcasts fired by sibling t.Parallel() tests.
	if r.app.agents.hubUnsub != nil {
		r.app.agents.hubUnsub()
		r.app.agents.hubUnsub = nil
	}
	callbacks := make(chan func(), 64)
	r.app.hasLiveWindow.Store(true)
	r.app.testPostUIHook = func(fn func()) { callbacks <- fn }
	t.Cleanup(func() {
		r.app.winClosed.Store(true)
		r.app.testPostUIHook = nil
	})

	// 1. Batch directory discard via runGitDiscardOp + DiscardFilesExact.
	dirPaths := []string{"dir/tracked.go", "dir/new1.go", "dir/new2.go"}
	repoRoot := r.app.gitRepo.Root()
	r.app.runGitDiscardOp(
		"放弃目录 dir",
		func() { r.app.optimisticallyRemoveUnstagedPaths(repoRoot, dirPaths...) },
		dirPaths,
		func(ctx context.Context) error {
			return r.app.gitRepo.DiscardFilesExact(ctx, dirPaths...)
		},
	)

	// Drain only the first callback (runGitDiscardOp completion): before
	// refreshGitStatusOnly even finishes, dir/* must already be gone from
	// a.gitStatus.Unstaged, other.go must remain in both Staged & Unstaged,
	// and siblingRoot must remain preserved in gitStatusByRoot!
	select {
	case fn := <-callbacks:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runGitDiscardOp completion callback")
	}

	for _, f := range r.app.gitStatus.Unstaged {
		if strings.HasPrefix(f.RelPath, "dir/") {
			t.Fatalf("expected optimistic removal of %q from Unstaged immediately, got %+v", f.RelPath, r.app.gitStatus.Unstaged)
		}
	}
	if len(r.app.gitStatus.Staged) != 1 || r.app.gitStatus.Staged[0].RelPath != "other.go" {
		t.Fatalf("expected Staged other.go preserved, got %+v", r.app.gitStatus.Staged)
	}
	if sib, ok := r.app.gitStatusByRoot[siblingRoot]; !ok || sib.Branch != "sib-branch" {
		t.Fatalf("expected sibling root status preserved, got %+v", r.app.gitStatusByRoot)
	}
	if got := r.app.tabs[trackedAbs].doc.Buffer.String(); got != "package dir\nfunc A() {}\n" {
		t.Fatalf("expected clean open buffer synced after batch discard, got %q", got)
	}
	for _, deleted := range []string{"dir/new1.go", "dir/new2.go"} {
		if _, err := os.Stat(filepath.Join(r.ws, filepath.FromSlash(deleted))); !os.IsNotExist(err) {
			t.Fatalf("expected untracked %s deleted, err=%v", deleted, err)
		}
	}

	// 2. Single-file discard via runDiffGitOp must also optimistically remove
	// other.go from Unstaged while keeping Staged other.go intact.
	r.app.runDiffGitOp(nil, "other.go", "放弃更改 other.go", func(ctx context.Context) error {
		return r.app.gitRepo.DiscardFileExact(ctx, "other.go")
	})
	deadline := time.After(5 * time.Second)
	for len(r.app.gitStatus.Unstaged) > 0 || r.app.isDiffOpBusy() {
		select {
		case fn := <-callbacks:
			fn()
		case <-deadline:
			t.Fatalf("timed out draining single-file discard callbacks; unstaged=%+v busy=%v", r.app.gitStatus.Unstaged, r.app.isDiffOpBusy())
		}
	}
	if len(r.app.gitStatus.Unstaged) != 0 {
		t.Fatalf("expected Unstaged empty after discarding other.go, got %+v", r.app.gitStatus.Unstaged)
	}
	if len(r.app.gitStatus.Staged) != 1 || r.app.gitStatus.Staged[0].RelPath != "other.go" {
		t.Fatalf("expected Staged other.go still intact after unstaged discard, got %+v", r.app.gitStatus.Staged)
	}
}
