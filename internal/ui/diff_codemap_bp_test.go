package ui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/keymap"
	"gode/internal/theme"
)

func TestDiffViewUndoAfterRevertToZeroDiff(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "core.autocrlf", "false")
	runGit("config", "user.name", "tester")
	runGit("config", "user.email", "tester@gode.dev")
	demoAbs := filepath.Join(ws, "demo.go")
	orig := "package demo\n\nfunc Hello() string {\n\treturn \"v1\"\n}\n"
	if err := os.WriteFile(demoAbs, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "demo.go")
	runGit("commit", "-m", "init")

	edited := "package demo\n\nfunc Hello() string {\n\treturn \"v2\"\n}\n"
	if err := os.WriteFile(demoAbs, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	app.cfg.Locale = "zh-Hans"
	app.openFileTab(demoAbs)
	app.openDiffTab("demo.go", false)
	dt := app.activeDiffTab()
	if dt == nil || dt.Result == nil || len(dt.Result.Hunks) != 1 {
		t.Fatalf("expected 1 hunk in diff tab, got dt=%+v", dt)
	}

	// Simulate clicking » Revert hunk
	hCopy := dt.Result.Hunks[0]
	app.runDiffGitOp(dt, "demo.go", "还原改动块", func(ctx context.Context) error {
		return app.gitRepo.RevertHunk(ctx, "demo.go", hCopy)
	})
	if dt.Result != nil && len(dt.Result.Hunks) != 0 {
		t.Fatalf("expected 0 hunks after revert, got %d", len(dt.Result.Hunks))
	}

	// Render the empty diff screen and verify Undo button is visible!
	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.diffTabView(c, p, dt)
		})
	}, 1100, 520)
	tt.Frame()
	if !tt.HasText("与 HEAD 相比无差异") {
		t.Fatalf("expected zero-diff screen after reverting last hunk")
	}
	wantUndo := fmt.Sprintf("↩ 撤回「还原改动块」(%s)", keymap.DisplayStroke("⌘Z"))
	if !tt.HasText(wantUndo) {
		t.Fatalf("expected Undo CTA button %q on zero-diff screen", wantUndo)
	}

	// Trigger Undo -> diff and working file + open editor buffer must all be restored!
	app.undoDiffOp(dt)
	if dt.Result == nil || len(dt.Result.Hunks) != 1 {
		t.Fatalf("expected 1 hunk restored after undo, got %+v", dt.Result)
	}
	gotDisk, _ := os.ReadFile(demoAbs)
	if string(gotDisk) != edited {
		t.Fatalf("expected disk restored to %q, got %q", edited, string(gotDisk))
	}
	if gotBuf := app.tabs[demoAbs].doc.Buffer.String(); gotBuf != edited {
		t.Fatalf("expected open editor buffer synced to %q, got %q", edited, gotBuf)
	}

	// Trigger Redo -> back to zero diff!
	app.redoDiffOp(dt)
	if dt.Result != nil && len(dt.Result.Hunks) != 0 {
		t.Fatalf("expected 0 hunks after redo, got %d", len(dt.Result.Hunks))
	}
}

func TestBreakpointsModalAndCodeNavigationMap(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	codeAbs := filepath.Join(ws, "service.go")
	src := `package svc

type OrderService struct {
	ID string
}

func (s *OrderService) CreateOrder() int {
	x := 10
	y := x + 32
	return y
}

func ValidateOrder() bool {
	return true
}
`
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/svc\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codeAbs, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	_, err = eng.ToggleBreakpoint(context.Background(), codeAbs, 8, "", "user")
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.ToggleBreakpoint(context.Background(), codeAbs, 14, "x > 0", "ai")
	if err != nil {
		t.Fatal(err)
	}

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	app.cfg.Locale = "zh-Hans"
	app.cfg.Minimap = true
	app.openFileTab(codeAbs)

	// 1. Render Editor with Code Navigation Map enabled and verify symbol landmarks appear
	ttEd := ui.NewTester(app.view, 1320, 780)
	ttEd.Frame()
	if !ttEd.HasText("OrderService") || !ttEd.HasText("CreateOrder") {
		t.Fatalf("expected symbol landmarks in Code Navigation Map")
	}

	// 2. Open View Breakpoints modal (⇧⌘F8) and verify breakpoints + preview + condition update
	app.openBreakpointsModal()
	ttEd.Frame()
	wantBPTitle := fmt.Sprintf("全部断点 (Breakpoints · %s)", app.shortcutHint(keymap.ActionViewBreakpoints))
	if !ttEd.HasText(wantBPTitle) || !ttEd.HasText("service.go:8") || !ttEd.HasText("service.go:14") {
		t.Fatalf("expected View Breakpoints modal %q listing both breakpoints", wantBPTitle)
	}

	if err := eng.SetBreakpointCondition(codeAbs, 8, "x == 10"); err != nil {
		t.Fatalf("SetBreakpointCondition: %v", err)
	}
	bps, _ := eng.ListBreakpoints(context.Background())
	if len(bps) != 2 || !strings.EqualFold(bps[0].Condition, "x == 10") {
		t.Fatalf("expected updated breakpoint condition, got %+v", bps)
	}

	eng.ClearBreakpoints()
	ttEd.Frame()
	if !ttEd.HasText("当前没有设置断点") {
		t.Fatalf("expected empty breakpoints state after ClearBreakpoints")
	}
}

func TestDiffTabIDEAEditableLiveEditSaveRevertAndModeToggle(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "core.autocrlf", "false")
	runGit("config", "user.name", "tester")
	runGit("config", "user.email", "tester@gode.dev")

	demoAbs := filepath.Join(ws, "demo.go")
	otherAbs := filepath.Join(ws, "other.go")
	orig := "package demo\n\nfunc Hello() string {\n\treturn \"v1\"\n}\n"
	if err := os.WriteFile(demoAbs, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherAbs, []byte("package demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "demo.go", "other.go")
	runGit("commit", "-m", "init")

	edited := "package demo\n\nfunc Hello() string {\n\treturn \"v2\"\n}\n"
	if err := os.WriteFile(demoAbs, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	// Also create an untracked file like CLAUDE.md in the user's screenshot.
	claudeAbs := filepath.Join(ws, "CLAUDE.md")
	if err := os.WriteFile(claudeAbs, []byte("# CLAUDE.md\n\nInitial notes.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	app.openFileTab(otherAbs) // active code tab is other.go, NOT demo.go!
	app.openFileTab(demoAbs)
	app.activeAbs = filepath.Clean(otherAbs)

	// 1. Open working-tree Diff for demo.go -> defaults to IDEA live-editable editor.DiffView!
	app.openDiffTab("demo.go", false)
	dt := app.activeDiffTab()
	if dt == nil || !app.isDiffTabEditableActive(dt) {
		t.Fatalf("expected IDEA live-editable diff active for demo.go, got dt=%+v", dt)
	}
	if dt.EditDiff == nil || !dt.EditDiff.Editable || dt.EditDiff.New != app.tabs[filepath.Clean(demoAbs)].doc.Buffer {
		t.Fatalf("expected EditDiff.New to share live doc.Buffer with demo.go tab")
	}

	tt := ui.NewTester(app.view, 1320, 780)
	tt.Frame()
	if !tt.HasText("可编辑") || !tt.HasText("逐行勾选") {
		t.Fatalf("expected Editable label and Patch-mode toggle in diff sub-header")
	}

	// 2. Edit the right-hand diff buffer directly -> live stats + shared buffer + Save button update!
	liveAdded := "// edited right inside diff!\n"
	dt.EditDiff.New.Edit(editor.Edit{Start: dt.EditDiff.New.Len(), End: dt.EditDiff.New.Len(), Text: liveAdded})
	tt.Frame()
	if !strings.Contains(app.tabs[filepath.Clean(demoAbs)].doc.Buffer.String(), liveAdded) {
		t.Fatalf("expected diff edit to sync immediately to shared demo.go editor buffer")
	}
	if !tt.HasText("保存") {
		t.Fatalf("expected Save button visible when editable diff buffer is dirty")
	}
	if added, _ := dt.EditDiff.Stats(); added < 2 {
		t.Fatalf("expected live added line count >= 2 after typing in diff, got %d", added)
	}

	// 3. Press Cmd+S -> saves demo.go (the active editable diff tab, NOT background other.go)!
	tt.Key(ui.Cmd, ui.KeyS)
	tt.Frame()
	gotDisk, _ := os.ReadFile(demoAbs)
	if !strings.Contains(string(gotDisk), liveAdded) {
		t.Fatalf("expected Cmd+S in editable diff tab to save demo.go to disk; got %q", string(gotDisk))
	}
	if dt.EditDoc.Buffer.Modified() {
		t.Fatalf("expected demo.go buffer clean after Cmd+S")
	}

	// 4. Revert hunk in editable diff -> restores HEAD lines into live buffer (unsaved, undoable!).
	dt.EditDiff.Revert(0)
	tt.Frame()
	if !dt.EditDoc.Buffer.Modified() || !strings.Contains(dt.EditDoc.Buffer.String(), `"v1"`) {
		t.Fatalf("expected Revert(0) to restore v1 into live dirty buffer; got %q", dt.EditDoc.Buffer.String())
	}

	// 5. Toggle to PatchMode ("逐行勾选") and back to Edit mode ("编辑模式")!
	if err := tt.Click("逐行勾选"); err != nil {
		t.Fatalf("click PatchMode toggle: %v", err)
	}
	tt.Frame()
	if !dt.PatchMode || !tt.HasText("编辑模式") {
		t.Fatalf("expected PatchMode=true and Edit-mode toggle button")
	}
	if err := tt.Click("编辑模式"); err != nil {
		t.Fatalf("click EditMode toggle: %v", err)
	}
	tt.Frame()
	if dt.PatchMode {
		t.Fatalf("expected PatchMode=false after switching back to editable diff")
	}

	// 6. Untracked new file (CLAUDE.md) also opens in live-editable diff with empty Old buffer!
	app.openDiffTab("CLAUDE.md", false)
	tt.Frame()
	dtNew := app.activeDiffTab()
	if dtNew == nil || !app.isDiffTabEditableActive(dtNew) || dtNew.EditDiff.Old.String() != "" {
		t.Fatalf("expected untracked CLAUDE.md to open in editable diff with empty base; got dt=%+v", dtNew)
	}
	dtNew.EditDiff.New.Edit(editor.Edit{Start: dtNew.EditDiff.New.Len(), End: dtNew.EditDiff.New.Len(), Text: "More guidance.\n"})
	tt.Key(ui.Cmd, ui.KeyS)
	tt.Frame()
	gotClaude, _ := os.ReadFile(claudeAbs)
	if !strings.Contains(string(gotClaude), "More guidance.") {
		t.Fatalf("expected Cmd+S to save edited untracked CLAUDE.md, got %q", string(gotClaude))
	}
}

func TestEditableDiffRevertHunkPersistsAndClearsGitStatus(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = ws
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@gode.dev")
	runGit("config", "user.name", "Gode Test")

	singleAbs := filepath.Join(ws, "order.go")
	singleOrig := "package demo\n\nconst DeliveryStyleInUnit = \"in-unit\"\n\ntype OrderSource string\n"
	singleEdited := "package demo\n\nconst DeliveryStyleInUnit = \"in-unit\"\n\n// added comment\nconst DeliveryTypeSelf = \"self\"\n\ntype OrderSource string\n"

	multiAbs := filepath.Join(ws, "multi.go")
	multiOrig := "package demo\n\nfunc A() string {\n\treturn \"a1\"\n}\n\n\n\n\n\n\n\n\n\nfunc B() string {\n\treturn \"b1\"\n}\n"
	multiEdited := "package demo\n\nfunc A() string {\n\treturn \"a2\"\n}\n\n\n\n\n\n\n\n\n\nfunc B() string {\n\treturn \"b2\"\n}\n"

	if err := os.WriteFile(singleAbs, []byte(singleOrig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(multiAbs, []byte(multiOrig), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "order.go", "multi.go")
	runGit("commit", "-m", "init")

	if err := os.WriteFile(singleAbs, []byte(singleEdited), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(multiAbs, []byte(multiEdited), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	app.cfg.AutoSave = false
	app.cfg.AutoSaveMode = "off"
	app.refreshGit()

	hasUnstaged := func(rel string) bool {
		for _, f := range app.gitStatus.Unstaged {
			if filepath.ToSlash(f.RelPath) == rel {
				return true
			}
		}
		return false
	}
	if !hasUnstaged("order.go") || !hasUnstaged("multi.go") {
		t.Fatalf("expected order.go and multi.go in unstaged list initially, got %+v", app.gitStatus.Unstaged)
	}

	hoverAndClickRevert := func(tt *ui.Tester, desc string) {
		t.Helper()
		tt.Frame()
		found := false
		for y := float32(120); y <= 460; y += 16 {
			tt.Move(1000, y)
			tt.Frame()
			if tt.HasText("↩ 还原") {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s: expected hover over hunk to reveal \"↩ 还原\" action button", desc)
		}
		if err := tt.Click("↩ 还原"); err != nil {
			t.Fatalf("%s: click editable diff revert hunk button: %v", desc, err)
		}
		tt.Frame()
	}

	// 1. Open order.go ONLY in editable Diff (NOT opened in a.tabs) and click the hunk "↩ 还原" button.
	app.openDiffTab("order.go", false)
	dt := app.activeDiffTab()
	if dt == nil || !app.isDiffTabEditableActive(dt) {
		t.Fatalf("expected live-editable diff active for order.go")
	}
	tt := ui.NewTester(app.view, 1320, 780)
	hoverAndClickRevert(tt, "order.go single hunk")

	// Disk must be immediately reverted, buffer clean, and order.go removed from Git unstaged list!
	gotDisk, err := os.ReadFile(singleAbs)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotDisk) != singleOrig {
		t.Fatalf("expected order.go on disk reverted to HEAD; got %q", string(gotDisk))
	}
	if dt.EditDoc.Buffer.Modified() {
		t.Fatalf("expected order.go buffer clean after hunk revert save")
	}
	if hasUnstaged("order.go") {
		t.Fatalf("expected order.go to disappear from Git unstaged changes list after hunk revert; got %+v", app.gitStatus.Unstaged)
	}
	if app.isDiffTabEditableActive(dt) {
		t.Fatalf("expected order.go diff tab to transition to zero-diff view after reverting its only hunk")
	}

	// 2. Undo (⌘Z) on the zero-diff view must restore order.go on disk, sync EditDoc, and bring it back to Git changes!
	app.undoDiffOp(dt)
	tt.Frame()
	gotAfterUndo, err := os.ReadFile(singleAbs)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotAfterUndo) != singleEdited {
		t.Fatalf("expected undoDiffOp to restore order.go on disk; got %q", string(gotAfterUndo))
	}
	if dt.EditDoc.Buffer.String() != singleEdited {
		t.Fatalf("expected syncOpenBufferFromDisk to update diff EditDoc buffer even when not in a.tabs; got %q", dt.EditDoc.Buffer.String())
	}
	if !hasUnstaged("order.go") {
		t.Fatalf("expected order.go back in Git unstaged changes list after undo")
	}
	if !app.isDiffTabEditableActive(dt) || len(dt.EditDiff.Hunks()) != 1 {
		t.Fatalf("expected order.go editable diff back with 1 hunk after undo; active=%v hunks=%d", app.isDiffTabEditableActive(dt), len(dt.EditDiff.Hunks()))
	}

	// 3. Multi-hunk file: clicking "↩ 还原" persists hunk 0 to disk, keeps hunk 1 in Git status, and leaves Buffer.CanUndo() intact.
	app.openDiffTab("multi.go", false)
	dtMulti := app.activeDiffTab()
	if dtMulti == nil || !app.isDiffTabEditableActive(dtMulti) || len(dtMulti.EditDiff.Hunks()) != 2 {
		t.Fatalf("expected multi.go editable diff with 2 hunks; got active=%v", app.isDiffTabEditableActive(dtMulti))
	}
	hoverAndClickRevert(tt, "multi.go first hunk")

	gotMultiDisk, err := os.ReadFile(multiAbs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotMultiDisk), `"a1"`) || !strings.Contains(string(gotMultiDisk), `"b2"`) {
		t.Fatalf("expected multi.go disk to have hunk 0 reverted (a1) and hunk 1 kept (b2); got %q", string(gotMultiDisk))
	}
	if !hasUnstaged("multi.go") {
		t.Fatalf("expected multi.go still in Git unstaged changes while hunk 1 remains")
	}
	if !dtMulti.EditDoc.Buffer.CanUndo() {
		t.Fatalf("expected Buffer.CanUndo() to remain true after hunk revert save")
	}
	dtMulti.EditDoc.Buffer.Undo()
	if !strings.Contains(dtMulti.EditDoc.Buffer.String(), `"a2"`) {
		t.Fatalf("expected Buffer.Undo() to restore reverted hunk 0 (a2); got %q", dtMulti.EditDoc.Buffer.String())
	}
}
