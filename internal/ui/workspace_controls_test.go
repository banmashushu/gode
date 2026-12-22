package ui

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
)

func workspacePair(t *testing.T) (*App, string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	left, right := filepath.Join(dir, "harbor"), filepath.Join(dir, "dashboard")
	for _, root := range []string{left, right} {
		if err := os.Mkdir(root, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, filepath.Base(root)+".txt"), []byte("sample project\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if !initTestGitRepo(t, root) {
			t.Fatal("could not initialize temporary repositories")
		}
	}
	eng, err := engine.New(left, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	eng.SetAutoStartLSP(false)
	cfg := config.Default()
	cfg.DisabledModules = map[string]bool{"lsp": true, "mcp": true}
	if err := config.Save(config.DefaultPath(), cfg); err != nil {
		t.Fatal(err)
	}
	a := NewApp(eng, "", config.DefaultPath())
	cleanupTestApp(t, a)
	t.Cleanup(func() {
		a.stopAllTimers()
		a.cleanupPerAppCaches()
		a.closePlugins()
		a.ai.mgr.Close()
	})
	a.addFolderToWorkspace(right)
	a.openFileTab(filepath.Join(left, "harbor.txt"))
	return a, left, right
}

func TestWorkspaceGitConfirmationAndDrafts(t *testing.T) {
	a, left, right := workspacePair(t)
	a.gitCommitMsg, a.gitAmend = "harbor draft", true
	a.chooseGitRoot(right)
	if a.gitCommitMsg != "" || a.gitAmend {
		t.Fatal("amend mode or message followed a repository switch")
	}
	a.chooseGitRoot(left)
	if a.gitCommitMsg != "harbor draft" || !a.gitAmend {
		t.Fatal("lost per-repo commit draft")
	}
	if err := exec.Command("git", "-C", left, "branch", "alternate").Run(); err != nil {
		t.Fatal(err)
	}
	original := a.gitStatus.Branch
	a.checkoutBranch("alternate", false)
	if !a.gitConfirmOpen || !strings.Contains(a.gitConfirmBody, "harbor") || !strings.Contains(a.gitConfirmBody, original) ||
		!strings.Contains(a.gitConfirmBody, "alternate") || a.gitRepo.Status(context.Background()).Branch != original {
		t.Fatal("missing repository-bound checkout confirmation")
	}
	tt := ui.NewTester(a.view, 1440, 900)
	chatClick(t, tt, "取消")
	if a.gitRepo.Status(context.Background()).Branch != original {
		t.Fatal("cancel switched branches")
	}
	a.checkoutBranch("alternate", false)
	tt.Frame()
	chatClick(t, tt, "切换分支")
	if a.gitRepo.Status(context.Background()).Branch != "alternate" {
		t.Fatal("confirmation did not switch the target branch")
	}
	a.openFileHistory(filepath.Join(right, "dashboard.txt"))
	if a.activeGitRootDir() != left || !a.gitConfirmOpen {
		t.Fatal("cross-project history silently overrode pin")
	}
}

func TestWorkspacePinAndFollowScopePersist(t *testing.T) {
	a, left, right := workspacePair(t)
	a.chooseGitRoot(right)
	a.saveSession()
	saved := config.LoadSession(left)
	if saved == nil || saved.PinnedGitRoot != right {
		t.Fatal("pin missing from workspace session")
	}
	a.chooseGitRoot("")
	a.restoreSession(saved)
	if a.pinnedGitRoot != right || a.activeGitRootDir() != right || a.activeProjectRoot() != left {
		t.Fatal("restoring the workspace conflated Git and editor")
	}
	s := a.ensureActiveAISession()
	seen := make(chan ai.TurnRequest, 2)
	b := &scriptedCapBackend{id: "capture", onTurn: func(r ai.TurnRequest, emit func(ai.Event)) {
		seen <- r
		emit(ai.Event{Kind: ai.EventDone})
	}}
	a.ai.mgr.RegisterBackend(b)
	a.ai.mgr.UpdateSession(s.ID, func(s *ai.Session) { s.BackendID = b.id; s.FollowActiveFile = true })
	for i, root := range []string{left, right} {
		a.openFileTab(filepath.Join(root, filepath.Base(root)+".txt"))
		a.sendRawAIPrompt(s, "inspect project")
		waitForSavedChat(t, a, s, (i+1)*2)
		select {
		case req := <-seen:
			if req.ScopeRoot != filepath.Base(root) {
				t.Fatalf("expected %q scope, got %q", filepath.Base(root), req.ScopeRoot)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("turn was not sent")
		}
	}
}

func TestWorkspaceProjectPickerAndPinnedGit(t *testing.T) {
	a, left, right := workspacePair(t)
	tt := ui.NewTester(a.view, 1450, 900)
	tt.Frame()
	if !tt.HasText("2 个项目") || !tt.HasText("跟随文件") {
		t.Fatal("missing workspace count or Git follow mode")
	}
	if tt.HasText("Git 仓库  2") {
		t.Fatal("redundant bottom Git repository tray should not be rendered")
	}
	chatClick(t, tt, "工作区")
	chatClick(t, tt, "切换到项目 dashboard")
	if a.activeProjectRoot() != right || a.activeGitRootDir() != right || a.eng.RootDir() != left {
		t.Fatal("switching an attached project should follow the file without replacing the workspace")
	}

	// Clicking a repository row in the status bar picker switches active Git repo
	// WITHOUT pinning it, so subsequent file tab changes keep auto-following.
	chatClick(t, tt, "Git 操作仓库 dashboard")
	chatClick(t, tt, "切换到仓库 harbor")
	tt.Frame()
	if a.activeProjectRoot() != right || a.activeGitRootDir() != left || a.pinnedGitRoot != "" || tt.HasText("已固定") {
		t.Fatalf("clicking repo row should switch without pinning: project=%s git=%s pin=%s", a.activeProjectRoot(), a.activeGitRootDir(), a.pinnedGitRoot)
	}
	a.openFileTab(filepath.Join(left, "harbor.txt"))
	a.openFileTab(filepath.Join(right, "dashboard.txt"))
	tt.Frame()
	if a.activeGitRootDir() != right {
		t.Fatal("unpinned Git repository should resume following editor tab switches")
	}

	// Only clicking the dedicated pin button pins the repository across file switches.
	chatClick(t, tt, "Git 操作仓库 dashboard")
	chatClick(t, tt, "固定 Git 到 harbor")
	a.openFileTab(filepath.Join(right, "dashboard.txt"))
	tt.Frame()
	if a.activeProjectRoot() != right || a.activeGitRootDir() != left || a.pinnedGitRoot != left || !tt.HasText("已固定") {
		t.Fatal("pin button should hold Git on harbor while editing dashboard")
	}

	// Clicking the pin button again unpins and restores auto-following.
	chatClick(t, tt, "Git 操作仓库 harbor")
	chatClick(t, tt, "取消固定 harbor")
	tt.Frame()
	if a.pinnedGitRoot != "" || a.activeGitRootDir() != right || tt.HasText("已固定") {
		t.Fatal("clicking pin button again should unpin and follow current file")
	}

	// Clicking a different repo row while pinned clears the old pin and switches unpinned.
	chatClick(t, tt, "Git 操作仓库 dashboard")
	chatClick(t, tt, "固定 Git 到 harbor")
	chatClick(t, tt, "Git 操作仓库 harbor")
	chatClick(t, tt, "切换到仓库 dashboard")
	tt.Frame()
	if a.pinnedGitRoot != "" || a.activeGitRootDir() != right || tt.HasText("已固定") {
		t.Fatal("clicking another repo row while pinned should switch unpinned")
	}

	// Explicit "自动跟随当前文件" restores auto-following from a pinned state.
	chatClick(t, tt, "Git 操作仓库 dashboard")
	chatClick(t, tt, "固定 Git 到 harbor")
	chatClick(t, tt, "Git 操作仓库 harbor")
	chatClick(t, tt, "自动跟随当前文件")
	if a.pinnedGitRoot != "" || a.activeGitRootDir() != right {
		t.Fatal("clearing the pin did not restore the editor's repository")
	}
	a.closeTab(a.activeAbs)
	if a.activeGitRootDir() != left {
		t.Fatal("closing the selected tab did not follow the remaining file")
	}
	tt.Frame()
	chatClick(t, tt, "Git 操作仓库 harbor")
	chatClick(t, tt, "固定 Git 到 dashboard")
	a.removeFolderFromWorkspace(right)
	tt.Frame()
	if a.activeGitRootDir() != left || tt.HasText("已固定") || tt.HasText("2 个项目") {
		t.Fatal("detaching the pinned project left a stale target or multi-project chrome")
	}
}

func TestWorkspaceSplitFocusAndAIScope(t *testing.T) {
	a, left, right := workspacePair(t)
	a.ai.show = true
	a.ai.width = 390
	a.openInSplit(filepath.Join(right, "dashboard.txt"))
	tt := ui.NewTester(a.view, 1600, 900)
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	chatClick(t, tt, "AI 范围 · 全部项目")
	chatClick(t, tt, "AI 跟随当前文件")
	r := a.lastSplitEditorRect
	if r.W == 0 {
		t.Fatal("split not visible")
	}
	tt.ClickAt(r.X+r.W/2, r.Y+20)
	tt.Frame()
	if a.activeProjectRoot() != right || a.activeGitRootDir() != right || !tt.HasText("跟随文件 · dashboard") {
		t.Fatalf("split did not select dashboard: %s %s", a.activeProjectRoot(), a.activeGitRootDir())
	}
	chatClick(t, tt, "Git 操作仓库 dashboard")
	chatClick(t, tt, "固定 Git 到 harbor")
	chatClick(t, tt, "对话输入框")
	if a.activeProjectRoot() != right || a.activeGitRootDir() != left || !tt.HasText("跟随文件 · dashboard") {
		t.Fatal("AI focus or pin changed the last focused editor")
	}
	chatClick(t, tt, "Git 操作仓库 harbor")
	chatClick(t, tt, "自动跟随当前文件")
	if a.activeGitRootDir() != right {
		t.Fatal("did not follow the last focused split")
	}
	a.closeSplitTab(a.splitAbs)
	tt.Frame()
	if a.activeGitRootDir() != left {
		t.Fatal("closing the right pane should restore the primary file's Git root")
	}
}

func TestWorkspaceNarrowRepositoryOverviewAndPicker(t *testing.T) {
	a, left, right := workspacePair(t)
	a.ai.show = true
	a.ai.width = 384
	a.gitStatus.Branch = "YAAS-23497_stream_dsp_disconnect"
	a.cfg.RecentWorkspaces = []string{left, right, t.TempDir()}
	tt := ui.NewTester(a.view, 1024, 690)
	tt.Frame()
	tt.Advance(250 * time.Millisecond)
	tt.Frame()
	if tt.HasText("Git 仓库  2") {
		t.Errorf("redundant bottom repository tray should not be visible")
	}
	if !tt.HasText(shortWorkspaceBranch(a.gitStatus.Branch, 26)) {
		t.Errorf("status bar hid branch identifier at 1024px")
	}
	chatClick(t, tt, "Git 操作仓库 harbor")
	sw, okSw := tt.Find("切换到仓库 harbor")
	pin, okPin := tt.Find("固定 Git 到 harbor")
	if !okSw || !okPin || pin.X < sw.X+sw.W {
		t.Errorf("picker switch and pin buttons should be distinct siblings: sw=%+v(%v) pin=%+v(%v)", sw, okSw, pin, okPin)
	}
	a.gitRepoPickerOpen = false
	tt.Frame()
	chatClick(t, tt, "工作区")
	if tt.HasText("✓ 已挂载") || !tt.HasText("最近的其他工作区") {
		t.Errorf("attached roots duplicated as recent workspace targets")
	}
	chatClick(t, tt, "切换到项目 dashboard")
	if a.eng.RootDir() != left || a.activeProjectRoot() != right {
		t.Fatal("attached root replaced primary workspace")
	}
}

func TestWorkspaceGitDiffAndUndoBelongToRepository(t *testing.T) {
	a, left, right := workspacePair(t)
	for _, root := range []string{left, right} {
		if err := os.WriteFile(filepath.Join(root, "same.txt"), []byte(filepath.Base(root)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a.openDiffTabPinned("same.txt", false)
	lhs := a.activeDiffTab()
	if lhs == nil {
		t.Fatal("no initial diff")
	}
	a.diffUndoStack = []diffUndoEntry{{Seq: 1, RelPath: "same.txt"}}
	a.diffRedoStack = []diffUndoEntry{{Seq: 2, RelPath: "same.txt"}}
	a.chooseGitRoot(right)
	if len(a.diffTabs) != 0 || a.activeDiffKey != "" || len(a.diffUndoStack)+len(a.diffRedoStack) != 0 {
		t.Fatal("Git diff or history leaked into a different repository")
	}
	a.openDiffTabPinned("same.txt", false)
	rhs := a.activeDiffTab()
	if rhs == nil || rhs == lhs {
		t.Fatal("same relative path reused an unrelated document")
	}
	a.finishDiffGitOp(lhs, "same.txt", "stage", left, &diffUndoEntry{Seq: 3, RelPath: "same.txt"}, nil)
	if len(a.diffUndoStack) != 0 {
		t.Fatal("late result mutated the active repository")
	}
	a.chooseGitRoot(left)
	if len(a.diffTabs) != 1 || a.diffTabs[0] != lhs || len(a.diffUndoStack) == 0 || a.diffUndoStack[0].Seq != 1 {
		t.Fatal("repository history lost on return")
	}
	a.chooseGitRoot(right)
	if len(a.diffTabs) != 1 || a.diffTabs[0] != rhs {
		t.Fatal("other repository history lost on return")
	}
}

func TestWorkspaceFollowAfterClosingLastTab(t *testing.T) {
	a, left, right := workspacePair(t)
	a.openFileTab(filepath.Join(right, "dashboard.txt"))
	a.closeTab(a.activeAbs)
	check := func(dir string) {
		t.Helper()
		ac, err := a.eng.ActiveContext(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if a.activeProjectRoot() != dir || a.activeGitRootDir() != dir || ac.ActiveFile != "" && !strings.HasPrefix(ac.ActiveFile, filepath.Base(dir)+"/") {
			t.Errorf("different editor/AI/Git targets: %s, %s, %s", a.activeProjectRoot(), ac.ActiveFile, a.activeGitRootDir())
		}
	}
	check(left)
	a.openFileTab(filepath.Join(right, "dashboard.txt"))
	a.closeTab(filepath.Join(left, "harbor.txt"))
	a.closeTab(a.activeAbs)
	check(left)
}

func TestWorkspaceGitRetryDoesNotUnlockAnotherRepo(t *testing.T) {
	a, _, right := workspacePair(t)
	retried := false
	a.notifyGitOpError("harbor", errors.New("index.lock: file exists"), func() { retried = true })
	toast := a.pendingToasts[len(a.pendingToasts)-1]
	if toast.OnAction == nil {
		t.Fatal("missing Git retry action")
	}
	a.chooseGitRoot(right)
	lock := filepath.Join(right, ".git", "index.lock")
	if err := os.WriteFile(lock, []byte("owned by another repo"), 0600); err != nil {
		t.Fatal(err)
	}
	toast.OnAction()
	if _, err := os.Stat(lock); err != nil || retried {
		t.Fatal("stale Git notification affected another project")
	}
}

func TestWorkspaceDetachedProjectKeepsUnsavedWork(t *testing.T) {
	a, left, right := workspacePair(t)
	file := filepath.Join(right, "dashboard.txt")
	a.openFileTab(file)
	buf := a.tabs[file].doc.Buffer
	buf.Edit(editor.Edit{Start: 0, End: 0, Text: "unsaved"})
	a.openFileTab(filepath.Join(left, "harbor.txt"))
	a.removeFolderFromWorkspace(right)
	if !a.eng.IsMultiRoot() || a.tabs[file] == nil || !a.tabs[file].doc.Buffer.Modified() {
		t.Fatal("detach discarded unsaved edits")
	}
	if err := a.eng.SaveFile(t.Context(), file); err != nil {
		t.Fatal(err)
	}
	a.removeFolderFromWorkspace(right)
	if a.eng.IsMultiRoot() {
		t.Fatal("unable to detach a saved project")
	}
}

func TestWorkspaceSwitchRestoresMountedProjectsAndPin(t *testing.T) {
	a, left, right := workspacePair(t)
	a.openFileTab(filepath.Join(right, "dashboard.txt"))
	a.chooseGitRoot(left)
	other := t.TempDir()
	a.switchWorkspace(other)
	t.Cleanup(func() { a.eng.Close() })
	if a.eng.IsMultiRoot() || a.pinnedGitRoot != "" || a.activeGitRootDir() != other {
		t.Fatalf("old project state leaked into a new window: %+v", a.eng.WorkspaceRoots())
	}
	a.switchWorkspace(left)
	if !a.eng.IsMultiRoot() || a.pinnedGitRoot != left || a.activeGitRootDir() != left || a.activeProjectRoot() != right {
		t.Fatalf("lost attached files or Git pin after switching back: %v pin=%s Git=%s file=%s", a.eng.WorkspaceRoots(), a.pinnedGitRoot, a.activeGitRootDir(), a.activeProjectRoot())
	}
}

func TestWorkspaceAIScopeDoesNotFallBackAfterDetach(t *testing.T) {
	a, _, right := workspacePair(t)
	s := a.ensureActiveAISession()
	b := &scriptedCapBackend{id: "capture-scope", onTurn: func(r ai.TurnRequest, emit func(ai.Event)) {
		t.Error("provider was called with stale scope")
		emit(ai.Event{Kind: ai.EventDone})
	}}
	a.ai.mgr.RegisterBackend(b)
	a.ai.mgr.UpdateSession(s.ID, func(s *ai.Session) { s.ScopeRoot = "dashboard"; s.BackendID = b.id })
	a.removeFolderFromWorkspace(right)
	a.ai.input = "只处理指定项目"
	a.sendRawAIPrompt(s, a.ai.input)
	if a.ai.input != "只处理指定项目" || a.ai.mgr.AnyRunning() || !strings.Contains(a.statusMsg, "dashboard") {
		t.Fatalf("stale scope must preserve the draft: %q %q", a.ai.input, a.statusMsg)
	}
}

func TestWorkspaceEmptyProjectScopeAndNonGit(t *testing.T) {
	a, left, _ := workspacePair(t)
	empty := filepath.Join(t.TempDir(), "notes")
	if err := os.Mkdir(empty, 0755); err != nil {
		t.Fatal(err)
	}
	a.addFolderToWorkspace(empty)
	a.ai.show = true
	s := a.ensureActiveAISession()
	seen := make(chan ai.TurnRequest, 1)
	mock := &scriptedCapBackend{id: "empty", onTurn: func(r ai.TurnRequest, emit func(ai.Event)) { seen <- r; emit(ai.Event{Kind: ai.EventDone}) }}
	a.ai.mgr.RegisterBackend(mock)
	a.ai.mgr.UpdateSession(s.ID, func(s *ai.Session) { s.BackendID = mock.id; s.FollowActiveFile = true })
	tt := ui.NewTester(a.view, 1350, 860)
	tt.Frame()
	chatClick(t, tt, "工作区")
	chatClick(t, tt, "切换到项目 notes")
	if a.activeProjectRoot() != empty || a.activeAbs != "" || a.gitStatus.IsRepo || a.tabs[filepath.Join(left, "harbor.txt")] == nil {
		t.Fatal("empty folder did not retain other tabs")
	}
	if tt.HasText("Git 仓库  2") {
		t.Error("redundant bottom Git repository tray should not be rendered")
	}
	chatClick(t, tt, "Git 操作仓库 notes")
	if tt.HasText("固定 Git 到 notes") || tt.HasText("切换到仓库 notes") {
		t.Error("non-Git folder offered as a repository")
	}
	if !tt.HasText("切换到仓库 harbor") || !tt.HasText("切换到仓库 dashboard") {
		t.Error("Git repositories missing from status bar picker")
	}
	a.gitRepoPickerOpen = false
	tt.Frame()
	a.sendRawAIPrompt(s, "inspect selected project")
	waitForSavedChat(t, a, s, 2)
	select {
	case r := <-seen:
		if r.ScopeRoot != "notes" || r.ActiveFile != "" {
			t.Fatalf("empty folder followed stale context: scope=%q, active=%q", r.ScopeRoot, r.ActiveFile)
		}
	case <-time.After(time.Second):
		t.Fatal("missing turn")
	}
}

func TestWorkspaceNarrowBranchPreservesTicket(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"feature/YAAS-24389-stream-disconnect", "YAAS-24389_stream_dsp_disconnect", "修复/YAAS-24389-整理门店页面的数据加载"} {
		got := shortWorkspaceBranch(s, 26)
		if len([]rune(got)) > 26 || !strings.Contains(got, "YAAS-24389") || !strings.HasSuffix(got, string([]rune(s)[len([]rune(s))-4:])) {
			t.Errorf("lost branch identity: %q", got)
		}
	}
}
