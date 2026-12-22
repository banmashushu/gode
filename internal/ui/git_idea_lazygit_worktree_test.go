package ui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/theme"
)

func setupBareAndLocalClones(t *testing.T) (bareDir, localDir, peerDir string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	localDir = filepath.Join(root, "local")
	peerDir = filepath.Join(root, "peer")

	runGitForUI(t, root, "init", "--bare", "-b", "main", bareDir)
	runGitForUI(t, root, "clone", bareDir, localDir)
	if err := appendTestGitConfig(localDir, "\n[user]\n\tname = Tester\n\temail = test@example.com\n"); err != nil {
		t.Fatal(err)
	}
	// Explicitly unset pull.rebase / pull.ff so bare `git pull` fails on diverged branches.
	if err := os.WriteFile(filepath.Join(localDir, "base.go"), []byte("package main\n\nfunc base() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, localDir, "add", "base.go")
	runGitForUI(t, localDir, "commit", "-m", "initial commit")
	runGitForUI(t, localDir, "push", "-u", "origin", "main")

	runGitForUI(t, root, "clone", bareDir, peerDir)
	if err := appendTestGitConfig(peerDir, "\n[user]\n\tname = Peer\n\temail = peer@example.com\n"); err != nil {
		t.Fatal(err)
	}
	return bareDir, localDir, peerDir
}

func TestIDEAPullDivergentOpensStrategyModalAndReconciles(t *testing.T) {
	t.Parallel()
	_, localDir, peerDir := setupBareAndLocalClones(t)

	// Peer pushes a remote commit on main.
	if err := os.WriteFile(filepath.Join(peerDir, "remote_only.go"), []byte("package main\n\nfunc remoteOnly() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, peerDir, "add", "remote_only.go")
	runGitForUI(t, peerDir, "commit", "-m", "peer remote update")
	runGitForUI(t, peerDir, "push", "origin", "main")

	// Local makes a diverged commit on main.
	if err := os.WriteFile(filepath.Join(localDir, "local_only.go"), []byte("package main\n\nfunc localOnly() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, localDir, "add", "local_only.go")
	runGitForUI(t, localDir, "commit", "-m", "local diverged work")
	runGitForUI(t, localDir, "fetch", "--all", "--prune")

	eng, err := engine.New(localDir, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.refreshGit()

	if app.gitStatus.Ahead != 1 || app.gitStatus.Behind != 1 {
		t.Fatalf("expected diverged Ahead=1 Behind=1, got Ahead=%d Behind=%d", app.gitStatus.Ahead, app.gitStatus.Behind)
	}

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// Triggering Pull on a diverged branch with default "ask" strategy MUST open IDEA Pull Strategy modal!
	app.triggerGitPull("", git.PullStrategyAuto)
	tt.Frame()

	if !app.gitPullModalOpen {
		t.Fatalf("expected gitPullModalOpen=true on diverged pull")
	}
	if !tt.HasText("拉取更新策略 (Update / Pull)") || !tt.HasText("合并远程更改 (Merge)") || !tt.HasText("变基到远程之上 (Rebase)") {
		t.Fatalf("expected IDEA Pull Strategy modal options to be visible")
	}

	// Pick Rebase and remember as default, then click Pull Now.
	if err := tt.Click("变基到远程之上 (Rebase)"); err != nil {
		t.Fatalf("click Rebase card: %v", err)
	}
	app.gitPullModalRemember = true
	tt.Frame()
	if err := tt.Click("立即拉取 (Pull)"); err != nil {
		t.Fatalf("click Pull Now: %v", err)
	}
	tt.Frame()

	if app.gitPullModalOpen {
		t.Fatalf("expected gitPullModalOpen to close after Pull Now")
	}
	if app.cfg.EffectiveGitPullStrategy() != "rebase" {
		t.Fatalf("expected remembered GitPullStrategy=rebase, got %q", app.cfg.EffectiveGitPullStrategy())
	}
	if app.gitStatus.Behind != 0 {
		t.Fatalf("expected Behind=0 after rebase pull, got Behind=%d Ahead=%d", app.gitStatus.Behind, app.gitStatus.Ahead)
	}
	if _, err := os.Stat(filepath.Join(localDir, "remote_only.go")); err != nil {
		t.Fatalf("expected remote_only.go after pull: %v", err)
	}
}

func TestIDEAPushPreviewDialogOutgoingCommitsAndPush(t *testing.T) {
	t.Parallel()
	_, localDir, _ := setupBareAndLocalClones(t)

	for _, name := range []string{"push1.go", "push2.go"} {
		if err := os.WriteFile(filepath.Join(localDir, name), []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitForUI(t, localDir, "add", name)
		runGitForUI(t, localDir, "commit", "-m", "feat: add "+name)
	}

	eng, err := engine.New(localDir, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.refreshGit()

	tt := ui.NewTester(app.view, 1360, 860)
	app.openGitPushDialog("")
	tt.Frame()

	if !app.gitPushModalOpen || app.gitPushModalPreview == nil {
		t.Fatalf("expected Push Preview modal open with preview populated")
	}
	if !tt.HasText("推送提交预览 (Push Commits)") || !tt.HasText("feat: add push1.go") || !tt.HasText("feat: add push2.go") {
		t.Fatalf("expected Push Preview modal to list both outgoing commits")
	}

	if err := tt.Click("推送 (Push)"); err != nil {
		t.Fatalf("click Push: %v", err)
	}
	tt.Frame()

	if app.gitPushModalOpen {
		t.Fatalf("expected Push Preview modal to close after push")
	}
	if app.gitStatus.Ahead != 0 {
		t.Fatalf("expected Ahead=0 after push, got %d", app.gitStatus.Ahead)
	}
}

func TestGitLogSyncBadgesBranchCompareHighlightAndContainingBranches(t *testing.T) {
	t.Parallel()
	_, localDir, peerDir := setupBareAndLocalClones(t)

	// Create branch feat/other with 2 commits; cherry-pick one onto main so Compare detects '=' equivalence!
	runGitForUI(t, localDir, "checkout", "-b", "feat/other")
	if err := os.WriteFile(filepath.Join(localDir, "shared_pick.go"), []byte("package main\n\nfunc picked() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, localDir, "add", "shared_pick.go")
	runGitForUI(t, localDir, "commit", "-m", "feat: cherry-picked patch")

	if err := os.WriteFile(filepath.Join(localDir, "unmerged_other.go"), []byte("package main\n\nfunc unmergedOther() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, localDir, "add", "unmerged_other.go")
	runGitForUI(t, localDir, "commit", "-m", "feat: unmerged on other branch")

	// Back on main: add one main-only commit first so cherry-picking feat/other~1 creates a distinct SHA with identical patch-id!
	runGitForUI(t, localDir, "checkout", "main")
	if err := os.WriteFile(filepath.Join(localDir, "main_local.go"), []byte("package main\n\nfunc mainLocal() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, localDir, "add", "main_local.go")
	runGitForUI(t, localDir, "commit", "-m", "main: local unpushed work")
	runGitForUI(t, localDir, "cherry-pick", "feat/other~1")

	// Peer pushes a new commit on origin/main so main is also behind by 1!
	if err := os.WriteFile(filepath.Join(peerDir, "incoming_peer.go"), []byte("package main\n\nfunc incomingPeer() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, peerDir, "add", "incoming_peer.go")
	runGitForUI(t, peerDir, "commit", "-m", "peer: incoming remote commit")
	runGitForUI(t, peerDir, "push", "origin", "main")
	runGitForUI(t, localDir, "fetch", "--all", "--prune")

	eng, err := engine.New(localDir, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.showSidebar = false
	app.gitLogHeight = 460
	app.openGitLogPanel()

	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()

	// 1. Verify Git Log header & branch tree show HEAD shortcut, incoming ↓1 and outgoing ↑2, and commit rows show status pills.
	if !tt.HasText("HEAD (当前分支)") {
		t.Fatalf("expected HEAD (当前分支) shortcut at top of Git Log Branch Tree")
	}
	if !tt.HasText("↓1") || !tt.HasText("↑2") {
		t.Fatalf("expected Git Log header/branch tree to display ↓1 and ↑2 badges")
	}
	if !tt.HasText("↓ 远程") || !tt.HasText("↑ 待推送") {
		t.Fatalf("expected Git Log commit rows to render ↓ 远程 and ↑ 待推送 pills")
	}
	if !tt.HasText("包含于分支") {
		t.Fatalf("expected Commit Detail panel to render 包含于分支 (Contained in branches)")
	}

	// 2. Click another branch (feat/other): verify IDEA-style other-branch merge summary banner,
	//    cherry-pick patch equivalence detection, and aligned ✓ / ! merge status column!
	app.gitBranchFilter = "feat/other"
	app.refreshGit()
	tt.Frame()
	if !app.gitFilterRelValid || app.gitFilterRelBehind != 2 {
		t.Fatalf("expected gitFilterRelValid=true behind=2 for feat/other, got valid=%v behind=%d", app.gitFilterRelValid, app.gitFilterRelBehind)
	}
	if !tt.HasText("尚未合入当前分支") || !tt.HasText("只看未合入") || !tt.HasText("= 已拣选") {
		t.Fatalf("expected IDEA other-branch merge summary banner and cherry-pick '= 已拣选' detection when viewing feat/other")
	}
	foundCherryPicked, foundUnmerged := false, false
	for _, cm := range app.gitCommits {
		if cm.Subject == "feat: cherry-picked patch" && cm.CherryPicked && cm.IsMergedIntoHead() {
			foundCherryPicked = true
		}
		if cm.Subject == "feat: unmerged on other branch" && !cm.IsMergedIntoHead() {
			foundUnmerged = true
		}
	}
	if !foundCherryPicked || !foundUnmerged {
		t.Fatalf("expected cherry-picked commit merged and unmerged commit !IsMergedIntoHead; cherryPicked=%v unmerged=%v", foundCherryPicked, foundUnmerged)
	}
	app.gitBranchFilter = "ALL"
	app.refreshGit()
	tt.Frame()

	// 3. Verify all Highlight modes (Auto / not-in-head / in-head / off) render cleanly.
	for _, mode := range []string{"not-in-head", "in-head", "off", ""} {
		app.gitLogHighlight = mode
		tt.Frame()
	}

	// 3. Enter IDEA Branch Compare mode against feat/other (incoming side).
	app.openGitBranchCompare("feat/other", "incoming")
	tt.Frame()

	if app.gitCompareResult == nil {
		t.Fatalf("expected gitCompareResult to be populated")
	}
	if !tt.HasText("feat: unmerged on other branch") {
		t.Fatalf("expected unmerged commit from feat/other in Compare Incoming mode")
	}
	if !tt.HasText("= 1 已拣选") && !tt.HasText("= 已拣选") {
		t.Fatalf("expected cherry-pick equivalence badge (= 已拣选) in Compare mode")
	}

	// Switch Compare mode to Both and then Exit Compare.
	if err := tt.Click("双向全部"); err != nil {
		t.Fatalf("click 双向全部: %v", err)
	}
	tt.Frame()
	if app.gitCompareSide != "both" {
		t.Fatalf("expected gitCompareSide=both, got %q", app.gitCompareSide)
	}

	app.clearGitBranchCompare()
	tt.Frame()
	if app.gitCompareTarget != "" {
		t.Fatalf("expected gitCompareTarget cleared")
	}
}

func TestLazygitAmendPrefillUndoRewordStashReflogAndGitIgnore(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGitForUI(t, ws, "init", "-b", "main")
	runGitForUI(t, ws, "config", "user.name", "Tester")
	runGitForUI(t, ws, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(ws, "a.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "a.go")
	runGitForUI(t, ws, "commit", "-m", "init commit")

	if err := os.WriteFile(filepath.Join(ws, "b.go"), []byte("package main\n\nfunc b() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "b.go")
	runGitForUI(t, ws, "commit", "-m", "second commit message")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.refreshGit()
	tt := ui.NewTester(app.view, 1360, 860)

	// 1. Clicking Amend checkbox in Git Sidebar prefills HEAD commit message when box is empty.
	app.showSidebar = true
	app.sidebarTab = 2
	app.gitCommitMsg = ""
	app.gitAmend = false
	tt.Frame()
	if err := tt.Click("修改上次提交"); err != nil {
		t.Fatalf("click 修改上次提交: %v", err)
	}
	tt.Frame()
	if !app.gitAmend || strings.TrimSpace(app.gitCommitMsg) != "second commit message" {
		t.Fatalf("expected amend toggle + prefill 'second commit message', got amend=%v msg=%q", app.gitAmend, app.gitCommitMsg)
	}
	app.gitAmend = false

	// 2. Reword Modal rewords HEAD commit cleanly.
	head := app.gitCommits[0]
	app.openGitRewordModal(head.FullSHA, head.SHA, head.Subject, head.Body)
	app.gitRewordMsg = "reworded second commit"
	tt.Frame()
	if !tt.HasText("修改提交说明 (Reword)") {
		t.Fatalf("expected Reword modal title")
	}
	if err := tt.Click("保存修改 (Reword)"); err != nil {
		t.Fatalf("click Save Reword: %v", err)
	}
	tt.Frame()
	if app.gitCommits[0].Subject != "reworded second commit" {
		t.Fatalf("expected reworded subject, got %q", app.gitCommits[0].Subject)
	}

	// 3. Undo Last Commit soft-resets HEAD~1, keeps b.go staged, and restores message into gitCommitMsg.
	app.gitCommitMsg = ""
	app.undoLastCommitAction()
	tt.Frame()
	if strings.TrimSpace(app.gitCommitMsg) != "reworded second commit" {
		t.Fatalf("expected Undo Last Commit to restore commit message, got %q", app.gitCommitMsg)
	}
	if len(app.gitStatus.Staged) == 0 || app.gitStatus.Staged[0].RelPath != "b.go" {
		t.Fatalf("expected b.go to remain staged after Undo Last Commit, got %+v", app.gitStatus.Staged)
	}

	// 4. Named Stash Dialog stashes staged + untracked file with custom message.
	if err := os.WriteFile(filepath.Join(ws, "temp_wip.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	app.openGitStashDialog()
	app.gitStashMsg = "WIP custom named stash"
	app.gitStashUntracked = true
	tt.Frame()
	if !tt.HasText("命名储藏 (Stash Changes)") {
		t.Fatalf("expected Named Stash modal")
	}
	if err := tt.Click("创建储藏 (Stash)"); err != nil {
		t.Fatalf("click Stash: %v", err)
	}
	tt.Frame()
	if len(app.gitStatus.Stashes) == 0 || !strings.Contains(app.gitStatus.Stashes[0].Message, "WIP custom named stash") {
		t.Fatalf("expected custom named stash, got %+v", app.gitStatus.Stashes)
	}

	// 5. Reflog Modal loads and renders operation history.
	app.openGitReflogModal()
	tt.Frame()
	if !tt.HasText("Git 操作历史 / 后悔药 (Reflog)") || !tt.HasText("HEAD@{0}") {
		t.Fatalf("expected Reflog modal to render HEAD@{0} entries")
	}
	app.gitReflogOpen = false
	tt.Frame()

	// 6. AddToGitIgnore appends cleanly.
	if err := app.gitRepo.AddToGitIgnore("build/out.log"); err != nil {
		t.Fatalf("AddToGitIgnore: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(ws, ".gitignore"))
	if err != nil || !strings.Contains(string(data), "build/out.log") {
		t.Fatalf("expected .gitignore to contain build/out.log, got %q err=%v", string(data), err)
	}
}

func TestWorktreeBugFixesClickSwitchCleanupExistingBranchAndLockedModal(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	mainWS := filepath.Join(parent, "repo-main")
	if err := os.MkdirAll(mainWS, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, mainWS, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainWS, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, mainWS, "add", "main.go")
	runGitForUI(t, mainWS, "commit", "-m", "init")

	// Existing idle branch that we will later attach to a new worktree via ExistingBranch mode.
	runGitForUI(t, mainWS, "branch", "feat/existing-wt")

	// Linked worktree 1 (active, clean)
	wt1 := filepath.Join(parent, "repo-wt1")
	runGitForUI(t, mainWS, "worktree", "add", "-b", "feat/wt-active", wt1)

	// Linked worktree 2 (locked with reason)
	wt2 := filepath.Join(parent, "repo-wt2")
	runGitForUI(t, mainWS, "worktree", "add", "-b", "feat/wt-locked", wt2)
	runGitForUI(t, mainWS, "worktree", "lock", "--reason", "release freeze", wt2)

	// Linked worktree 3 (prunable: directory removed behind Git's back)
	wt3 := filepath.Join(parent, "repo-wt3-stale")
	runGitForUI(t, mainWS, "worktree", "add", "-b", "feat/wt-stale", wt3)
	if err := os.RemoveAll(wt3); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(mainWS, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.refreshGit()

	// Verify WorktreePath detection on feat/wt-active.
	foundWTBranch := false
	for _, b := range app.gitLocalBranches {
		if b.Name == "feat/wt-active" {
			if !git.SamePath(b.WorktreePath, wt1) {
				t.Fatalf("expected feat/wt-active WorktreePath=%q, got %q", wt1, b.WorktreePath)
			}
			foundWTBranch = true
		}
	}
	if !foundWTBranch {
		t.Fatalf("feat/wt-active not found in gitLocalBranches")
	}

	// Open a Diff tab and Compare state in mainWS so we verify switchWorkspace cleans ALL of them!
	if err := os.WriteFile(filepath.Join(mainWS, "main.go"), []byte("package main\n\nfunc main() { println(1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	app.openDiffTab("main.go", false)
	app.gitCompareTarget = "feat/existing-wt"
	app.gitLogHighlight = "not-in-head"

	tt := ui.NewTester(app.view, 1360, 860)
	app.openBranchPickerModal()
	tt.Frame()

	// Verify Prunable, Locked, and WT badges render in Branch Picker!
	if !tt.HasText("repo-wt1") || !tt.HasText("已失效") || !tt.HasText("锁定") || !tt.HasText("WT") {
		t.Fatalf("expected worktree rows with repo-wt1, 已失效, 锁定, and branch WT badges in Branch Picker")
	}

	// BUG #1 FIX + DEFAULT NEW WINDOW VERIFICATION: clicking repo-wt1 row in Branch Picker
	// MUST open the worktree in an independent new window via onOpenNewWindow!
	var openedNewWinDir string
	app.onOpenNewWindow = func(dir string) {
		openedNewWinDir = dir
	}
	if err := tt.Click("repo-wt1"); err != nil {
		t.Fatalf("click repo-wt1 in Branch Picker: %v", err)
	}
	tt.Frame()
	if !git.SamePath(openedNewWinDir, wt1) {
		t.Fatalf("expected clicking repo-wt1 to open independent new window at %q, got %q", wt1, openedNewWinDir)
	}
	if !git.SamePath(app.eng.RootDir(), mainWS) {
		t.Fatalf("expected original window to remain at %q when opening worktree in new window, got %q", mainWS, app.eng.RootDir())
	}

	// BUG #2 FIX VERIFICATION: explicit switchWorkspace (in-window switch) MUST clear diffTabs/compare/highlight state!
	app.onOpenNewWindow = nil
	app.switchWorkspace(wt1)
	tt.Frame()
	if !git.SamePath(app.eng.RootDir(), wt1) {
		t.Fatalf("expected switchWorkspace to move window to %q, got %q", wt1, app.eng.RootDir())
	}
	if len(app.diffTabs) != 0 || app.activeDiffKey != "" || app.gitCompareTarget != "" || app.gitLogHighlight != "" {
		t.Fatalf("expected worktree switch to clear diffTabs/compare/highlight state, got diffTabs=%d activeDiffKey=%q compare=%q highlight=%q",
			len(app.diffTabs), app.activeDiffKey, app.gitCompareTarget, app.gitLogHighlight)
	}

	// BUG #3 FIX VERIFICATION: Create Worktree from EXISTING branch via modal succeeds & switches!
	wtExistingDir := filepath.Join(parent, "repo-wt-existing")
	app.openNewWorktreeFormForBranch("feat/existing-wt", true)
	app.newBranchWTPath = wtExistingDir
	app.newBranchWTPathEdited = true
	app.newBranchWTPostAction = "switch"
	tt.Frame()
	if !tt.HasText("检出已有分支") {
		t.Fatalf("expected Existing Branch mode toggle in New Worktree modal")
	}
	if err := tt.Click("创建"); err != nil {
		t.Fatalf("click 创建: %v", err)
	}
	tt.Frame()
	if !git.SamePath(app.eng.RootDir(), wtExistingDir) {
		t.Fatalf("expected post-create switch to %q, got %q", wtExistingDir, app.eng.RootDir())
	}

	// Verify Locked Worktree Remove Modal displays locked warning & 1-click Unlock works!
	var lockedWT git.WorktreeInfo
	for _, w := range app.gitWorktrees {
		if git.SamePath(w.Path, wt2) {
			lockedWT = w
			break
		}
	}
	if !lockedWT.Locked {
		t.Fatalf("expected wt2 to be locked")
	}
	app.openWorktreeRemoveModal(lockedWT)
	tt.Frame()
	if !tt.HasText("立即解锁") {
		t.Fatalf("expected 立即解锁 button inside locked worktree remove modal")
	}
	if err := tt.Click("立即解锁"); err != nil {
		t.Fatalf("click 立即解锁: %v", err)
	}
	tt.Frame()

	// Verify wt2 is now unlocked and can be removed together with its branch!
	wts := app.gitRepo.Worktrees(context.Background())
	for _, w := range wts {
		if git.SamePath(w.Path, wt2) && w.Locked {
			t.Fatalf("expected wt2 to be unlocked after clicking 立即解锁")
		}
	}
}

func TestBottomDrawerUnifiedTabsStayVisibleOnTerminal(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/unified\n\ngo 1.22\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.termSessions = []*termSession{
		{id: 1, name: "zsh · main", err: "headless"},
	}
	app.activeTermID = 1
	app.showBottom = true
	app.bottomTab = bottomProblems

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// Click 终端 tab from Problems: all sibling tool tabs MUST stay visible!
	if err := tt.Click("终端"); err != nil {
		t.Fatalf("click 终端 tab: %v", err)
	}
	tt.Frame()
	if app.bottomTab != bottomTerminal {
		t.Fatalf("expected bottomTab=bottomTerminal, got %d", app.bottomTab)
	}
	for _, label := range []string{"终端", "调试", "问题", "测试", "性能", "MCP", "日志"} {
		if !tt.HasText(label) {
			t.Fatalf("expected tool tab %q to stay visible while Terminal tab is active", label)
		}
	}
	// Single-session mode must NOT show a redundant session pill strip (reclaims vertical height!).
	if tt.HasText("zsh · main") {
		t.Fatalf("expected single terminal session to omit redundant session strip")
	}
	if _, ok := tt.Find("选择运行配置"); !ok {
		t.Fatalf("expected Run Config picker integrated in unified header in single-session mode")
	}

	// Adding a 2nd session reveals the ultra-slim multi-session strip while keeping all tool tabs visible!
	app.termSessions = append(app.termSessions, &termSession{id: 2, name: "go test", err: "headless"})
	tt.Frame()
	if !tt.HasText("zsh · main") || !tt.HasText("go test") {
		t.Fatalf("expected multi-session strip to render both terminal session pills")
	}

	// Clicking 问题 directly from Terminal switches back in one click without any dropdown.
	if err := tt.Click("问题"); err != nil {
		t.Fatalf("click 问题 tab directly from Terminal: %v", err)
	}
	tt.Frame()
	if app.bottomTab != bottomProblems {
		t.Fatalf("expected bottomTab=bottomProblems after clicking 问题, got %d", app.bottomTab)
	}
}

func TestDeleteUnmergedBranchAutoPromptsForceDelete(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGitForUI(t, ws, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "main.go")
	runGitForUI(t, ws, "commit", "-m", "init")

	// Create an unmerged branch with a commit not on main.
	runGitForUI(t, ws, "checkout", "-b", "feat/unmerged-branch")
	if err := os.WriteFile(filepath.Join(ws, "unmerged.go"), []byte("package main\n\nfunc unmerged() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "unmerged.go")
	runGitForUI(t, ws, "commit", "-m", "unmerged work")
	runGitForUI(t, ws, "checkout", "main")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.refreshGit()

	tt := ui.NewTester(app.view, 1360, 860)
	// Safe delete (-d) on an unmerged branch must open the force-delete confirmation dialog!
	app.deleteLocalBranch("feat/unmerged-branch", false)
	tt.Frame()

	if !app.gitConfirmOpen {
		t.Fatalf("expected force-delete confirmation modal to open for unmerged branch")
	}
	if !tt.HasText("强制删除 (-D)") {
		t.Fatalf("expected Force Delete (-D) button in confirmation modal")
	}

	if err := tt.Click("强制删除 (-D)"); err != nil {
		t.Fatalf("click 强制删除 (-D): %v", err)
	}
	tt.Frame()

	for _, b := range app.gitLocalBranches {
		if b.Name == "feat/unmerged-branch" {
			t.Fatalf("expected feat/unmerged-branch to be deleted after confirming force delete")
		}
	}
}

func TestReviewBatch2UIAndSafetyRegressions(t *testing.T) {
	t.Parallel()
	// 1. theme.Resolve fallback in light mode must return light palette (not dark).
	if pal := theme.Resolve("nonexistent-custom-theme", false); pal.Dark {
		t.Fatalf("expected theme.Resolve unknown theme with systemDark=false to return light palette")
	}

	// 2. computeFindMatches must preserve exact UTF-8 byte offsets on chars whose
	// lowercase form has a different byte length (e.g. 'İ' 2B -> "i\u0307" 3B).
	text := "prefix İ suffix target"
	matches, errMsg := computeFindMatches(text, "TARGET", false, false)
	if errMsg != "" || len(matches) != 1 {
		t.Fatalf("expected 1 match, got %d (err=%q)", len(matches), errMsg)
	}
	if got := text[matches[0].Start:matches[0].End]; got != "target" {
		t.Fatalf("Unicode offset corruption: got %q, want %q", got, "target")
	}

	// 3. Quick Open fuzzy scoring ranks exact filename match far ahead of dot-folder files.
	dotScore, ok1 := fuzzyScorePath(".agents/skills/keys-guide/SKILL.md", "keys")
	keysScore, ok2 := fuzzyScorePath("app/context/keys.go", "keys")
	if !ok1 || !ok2 || keysScore <= dotScore {
		t.Fatalf("expected app/context/keys.go (%d) to outrank dot-folder path (%d)", keysScore, dotScore)
	}

	// 4. Bulk tab close preserves dirty tabs and releases clean tabs from app.tabs;
	// resolveAICodeLink ignores Go dotted identifiers like fmt.Println.
	ws := writeWorkspace(t, map[string]string{
		"go.mod": "module example.com/batch2\n\ngo 1.22\n",
		"a.go":   "package main\n\nfunc a() {}\n",
		"b.go":   "package main\n\nfunc b() {}\n",
		"c.go":   "package main\n\nfunc c() {}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.refreshFiles()

	if _, ok := app.resolveAICodeLink("fmt.Println"); ok {
		t.Fatalf("resolveAICodeLink must not treat Go identifier fmt.Println as a file link")
	}
	if _, ok := app.resolveAICodeLink("a.ai.show"); ok {
		t.Fatalf("resolveAICodeLink must not treat Go field chain a.ai.show as a file link")
	}
	if link, ok := app.resolveAICodeLink("a.go:3"); !ok || link != "gode-file://a.go:3" {
		t.Fatalf("expected valid workspace file link gode-file://a.go:3, got (%q, %v)", link, ok)
	}

	aAbs := filepath.Join(ws, "a.go")
	bAbs := filepath.Join(ws, "b.go")
	cAbs := filepath.Join(ws, "c.go")
	app.openFileTab(aAbs)
	app.openFileTab(bAbs)
	app.openFileTab(cAbs)

	// Make b.go dirty; closeOtherTabs(a.go) must close clean c.go from app.tabs while keeping dirty b.go!
	app.tabs[bAbs].doc.Buffer.Edit(editor.Edit{Start: 0, End: 0, Text: "// dirty\n"})
	app.closeOtherTabs(aAbs)
	if _, stillExists := app.tabs[cAbs]; stillExists {
		t.Fatalf("expected clean tab c.go to be removed from app.tabs on closeOtherTabs")
	}
	if _, dirtyKept := app.tabs[bAbs]; !dirtyKept {
		t.Fatalf("expected dirty tab b.go to be preserved on closeOtherTabs")
	}
	if !app.dirtyCloseOpen {
		t.Fatalf("expected dirtyCloseOpen confirmation prompt for skipped dirty tab b.go")
	}

	// 5. Dual bottom panels (Tools + Git Log) + AI sidebar toggle render cleanly with bounded layout.
	app.dirtyCloseOpen = false
	app.showBottom = true
	app.showGitLog = true
	app.ai.show = true
	tt := ui.NewTester(app.view, 1420, 900)
	tt.Frame()
	app.toggleAISidebar(nil)
	tt.Frame()

	// 6. cleanupPerAppCaches must evict all 7 package-level map entries for closed windows.
	_ = app.diffScrollState("k")
	_ = app.legacyDiffTabState("a.go", false)
	_ = app.gitLogState()
	_ = app.ideaMergeState()
	opID := app.beginGitOp("test")
	app.endGitOp(opID)
	searchTreeMu.Lock()
	searchTreeCollapsed[app] = map[string]bool{"a.go": true}
	searchTreeMu.Unlock()
	app.cleanupPerAppCaches()

	diffScrollMu.Lock()
	for k := range diffScrollMap {
		if k.app == app {
			diffScrollMu.Unlock()
			t.Fatalf("diffScrollMap entry leaked after cleanupPerAppCaches")
		}
	}
	diffScrollMu.Unlock()
	gitLogStateMu.Lock()
	if _, ok := gitLogStates[app]; ok {
		gitLogStateMu.Unlock()
		t.Fatalf("gitLogStates entry leaked after cleanupPerAppCaches")
	}
	gitLogStateMu.Unlock()
	ideaMergeStateMu.Lock()
	if _, ok := ideaMergeStates[app]; ok {
		ideaMergeStateMu.Unlock()
		t.Fatalf("ideaMergeStates entry leaked after cleanupPerAppCaches")
	}
	ideaMergeStateMu.Unlock()
	gitOpMu.Lock()
	if _, ok := gitOpTrackers[app]; ok {
		gitOpMu.Unlock()
		t.Fatalf("gitOpTrackers entry leaked after cleanupPerAppCaches")
	}
	gitOpMu.Unlock()
	branchPickerStateMu.Lock()
	if _, ok := branchPickerStates[app]; ok {
		branchPickerStateMu.Unlock()
		t.Fatalf("branchPickerStates entry leaked after cleanupPerAppCaches")
	}
	branchPickerStateMu.Unlock()
}

func TestIdeaMergeDialogCmdZRedoConflictNavAndEscapeInlineEdit(t *testing.T) {
	t.Parallel()
	_, ws, _ := setupBareAndLocalClones(t)
	runGitForUI(t, ws, "checkout", "-b", "feat/merge-keys")
	if err := os.WriteFile(filepath.Join(ws, "base.go"), []byte("package main\n\nfunc base() {\n\tprintln(\"theirs\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "commit", "-am", "theirs change")
	runGitForUI(t, ws, "checkout", "main")
	if err := os.WriteFile(filepath.Join(ws, "base.go"), []byte("package main\n\nfunc base() {\n\tprintln(\"ours\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "commit", "-am", "ours change")
	// Trigger a real merge conflict.
	cmd := exec.Command("git", "-C", ws, "merge", "feat/merge-keys")
	_ = cmd.Run()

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
		t.Fatalf("expected 3-Way Merge modal loaded with conflict hunks, open=%v mf=%v", app.ideaMergeOpen, app.ideaMergeFile)
	}
	if !app.ideaMergeFile.Hunks[0].IsConflict() {
		t.Fatalf("expected hunk 0 to be a conflict")
	}

	// 1. Alt+Right accepts Left (Yours) on focused conflict.
	tt.Key(ui.Alt, ui.KeyRight)
	tt.Frame()
	if app.ideaMergeFile.Hunks[0].LeftState != git.SideAccepted {
		t.Fatalf("expected Alt+Right to accept left side, got LeftState=%v", app.ideaMergeFile.Hunks[0].LeftState)
	}

	// 2. Cmd+Z undoes Accept Left back to SidePending and populates Redo stack.
	tt.Key(ui.Cmd, ui.KeyZ)
	tt.Frame()
	if app.ideaMergeFile.Hunks[0].LeftState != git.SidePending {
		t.Fatalf("expected Cmd+Z to undo accept left, got LeftState=%v", app.ideaMergeFile.Hunks[0].LeftState)
	}
	if len(app.ideaMergeState().redoStack) != 1 {
		t.Fatalf("expected redoStack len 1 after Cmd+Z, got %d", len(app.ideaMergeState().redoStack))
	}

	// 3. Shift+Cmd+Z redoes Accept Left cleanly.
	tt.Key(ui.Cmd|ui.Shift, ui.KeyZ)
	tt.Frame()
	if app.ideaMergeFile.Hunks[0].LeftState != git.SideAccepted {
		t.Fatalf("expected Shift+Cmd+Z to redo accept left, got LeftState=%v", app.ideaMergeFile.Hunks[0].LeftState)
	}

	// 4. Inline editing + Escape MUST exit inline edit first WITHOUT closing the Merge modal.
	st := app.ideaMergeState()
	st.editHunk = 0
	st.editLine = 0
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !app.ideaMergeOpen {
		t.Fatalf("expected first Escape during inline edit to keep merge modal open")
	}
	if st.editHunk != -1 {
		t.Fatalf("expected first Escape to exit inline edit, got editHunk=%d", st.editHunk)
	}

	// 5. Cmd+Z works immediately after exiting inline edit.
	tt.Key(ui.Cmd, ui.KeyZ)
	tt.Frame()
	if app.ideaMergeFile.Hunks[0].LeftState != git.SidePending {
		t.Fatalf("expected Cmd+Z immediately after exiting inline edit to undo, got LeftState=%v", app.ideaMergeFile.Hunks[0].LeftState)
	}

	// 6. Second Escape (when not inline-editing) closes the Merge modal.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.ideaMergeOpen {
		t.Fatalf("expected second Escape to close merge modal")
	}
}

func TestDiffPreviewTabReuseFileStepperAndTrueHeadSHA(t *testing.T) {
	t.Parallel()
	_, ws, _ := setupBareAndLocalClones(t)
	runGitForUI(t, ws, "checkout", "-b", "feat/other-tip")
	if err := os.WriteFile(filepath.Join(ws, "other.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "other.go")
	runGitForUI(t, ws, "commit", "-m", "other branch commit")
	otherOut, err := exec.Command("git", "-C", ws, "rev-parse", "--short=7", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	otherShort := strings.TrimSpace(string(otherOut))
	runGitForUI(t, ws, "checkout", "main")
	headOut, err := exec.Command("git", "-C", ws, "rev-parse", "--short=7", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	headShort := strings.TrimSpace(string(headOut))

	if err := os.WriteFile(filepath.Join(ws, "base.go"), []byte("package main\n\nfunc base() { println(1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "second.go"), []byte("package main\n\nfunc second() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.refreshGit()

	// Filtering Git Log to another branch must NEVER corrupt headShortSHA().
	app.gitBranchFilter = "feat/other-tip"
	app.refreshGitLogOnly()
	if got := app.headShortSHA(); got != headShort || got == otherShort {
		t.Fatalf("expected headShortSHA=%q even when filtering other branch (%q), got %q", headShort, otherShort, got)
	}

	// Opening multiple files via single-click reuses ONE preview diff tab (no tab explosion).
	app.openDiffTab("base.go", false)
	app.openDiffTab("second.go", false)
	if len(app.diffTabs) != 1 || app.activeDiffKey != previewDiffTabKey {
		t.Fatalf("expected single reused preview diff tab, got count=%d activeKey=%q", len(app.diffTabs), app.activeDiffKey)
	}
	if app.activeDiffTab().RelPath != "second.go" {
		t.Fatalf("expected preview tab updated to second.go, got %q", app.activeDiffTab().RelPath)
	}

	// Pinning promotes the preview tab so opening another file creates a fresh preview alongside it.
	app.pinPreviewDiffTab(app.activeDiffTab())
	app.openDiffTab("base.go", false)
	if len(app.diffTabs) != 2 {
		t.Fatalf("expected pinned tab + preview tab (2), got %d", len(app.diffTabs))
	}

	// Bottom dock mutual exclusion: opening Git Log hides bottom Terminal; opening Terminal hides Git Log.
	app.cfg.PanelDockRight = false
	app.openTerminalPanel()
	if !app.showBottom || app.showGitLog {
		t.Fatalf("expected Terminal open and Git Log hidden, got showBottom=%v showGitLog=%v", app.showBottom, app.showGitLog)
	}
	app.openGitLogPanel()
	if !app.showGitLog || app.showBottom {
		t.Fatalf("expected Git Log open and bottom drawer hidden, got showGitLog=%v showBottom=%v", app.showGitLog, app.showBottom)
	}
}

func TestPushCommitsPreviewTwoPaneFileInspectionKeyboardAndWorkspaceReset(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	bareDir := filepath.Join(parent, "origin.git")
	wsA := filepath.Join(parent, "proj-a")
	wsB := filepath.Join(parent, "proj-b")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsB, 0o755); err != nil {
		t.Fatal(err)
	}

	// Init bare remote + proj-a with upstream tracking and 2 outgoing commits.
	runGitForUI(t, bareDir, "init", "--bare", "-b", "main")
	runGitForUI(t, wsA, "init", "-b", "main")
	runGitForUI(t, wsA, "config", "user.name", "Tester")
	runGitForUI(t, wsA, "config", "user.email", "tester@example.com")
	if err := os.WriteFile(filepath.Join(wsA, "go.mod"), []byte("module example.com/proja\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsA, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, wsA, "add", ".")
	runGitForUI(t, wsA, "commit", "-m", "initial commit")
	runGitForUI(t, wsA, "remote", "add", "origin", bareDir)
	runGitForUI(t, wsA, "push", "-u", "origin", "main")

	if err := os.WriteFile(filepath.Join(wsA, "alpha.go"), []byte("package main\n\nfunc alpha() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, wsA, "add", "alpha.go")
	runGitForUI(t, wsA, "commit", "-m", "feat: add alpha")

	if err := os.WriteFile(filepath.Join(wsA, "beta.go"), []byte("package main\n\nfunc beta() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, wsA, "add", "beta.go")
	runGitForUI(t, wsA, "commit", "-m", "feat: add beta")

	// Init a distinct second project proj-b on branch "release/v2".
	runGitForUI(t, wsB, "init", "-b", "release/v2")
	runGitForUI(t, wsB, "config", "user.name", "Tester")
	runGitForUI(t, wsB, "config", "user.email", "tester@example.com")
	if err := os.WriteFile(filepath.Join(wsB, "service.go"), []byte("package main\n\nfunc svc() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, wsB, "add", ".")
	runGitForUI(t, wsB, "commit", "-m", "proj-b initial")

	eng, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.refreshGit()

	tt := ui.NewTester(app.view, 1360, 860)
	app.openGitPushDialog("")
	tt.Frame()

	// 1. Both outgoing commits render on left, and commit 0's changed file (beta.go) auto-loads on right.
	if !tt.HasText("feat: add beta") || !tt.HasText("feat: add alpha") {
		t.Fatalf("expected both outgoing commits visible in Push Preview")
	}
	if !tt.HasText("beta.go") || !tt.HasText("全部差异") {
		t.Fatalf("expected right-hand Changed Files pane with beta.go and 全部差异 for auto-selected commit 0")
	}

	// 2. Pressing KeyDown inside .Modal() selects commit 1 and loads alpha.go on right.
	tt.Key(0, ui.KeyDown)
	tt.Frame()
	if !tt.HasText("alpha.go") {
		t.Fatalf("expected KeyDown to switch selected outgoing commit and show alpha.go in right pane")
	}

	// 3. Single-clicking alpha.go selects it without closing the modal; double-clicking opens its Diff tab!
	if err := tt.Click("alpha.go"); err != nil {
		t.Fatalf("first click alpha.go in Push Preview right pane: %v", err)
	}
	tt.Frame()
	if !app.gitPushModalOpen {
		t.Fatalf("expected single click on changed file to select it while keeping Push Preview modal open")
	}
	if app.gitPushState().selectedFile != "alpha.go" {
		t.Fatalf("expected selectedFile=alpha.go after single click, got %q", app.gitPushState().selectedFile)
	}
	// Second click within the double-click window triggers DoubleClicked() and opens Diff directly.
	if err := tt.Click("alpha.go"); err != nil {
		t.Fatalf("second click (double-click) alpha.go in Push Preview right pane: %v", err)
	}
	tt.Frame()
	if app.gitPushModalOpen {
		t.Fatalf("expected double-clicking changed file in Push Preview to close modal and open diff")
	}
	dt := app.activeDiffTab()
	if dt == nil || dt.RelPath != "alpha.go" {
		t.Fatalf("expected commit-file Diff tab for alpha.go, got %+v", dt)
	}

	// 3b. Reopen Push Preview and press ⌘D: MUST open Diff for the auto-selected commit's changed file (beta.go).
	app.openGitPushDialog("")
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyD)
	tt.Frame()
	if app.gitPushModalOpen {
		t.Fatalf("expected Cmd+D inside Push Preview modal to close modal and open diff")
	}
	dt = app.activeDiffTab()
	if dt == nil || dt.RelPath != "beta.go" {
		t.Fatalf("expected Cmd+D to open commit-file Diff tab for beta.go, got %+v", dt)
	}

	// 4. Reopen Push Preview and press KeyEnter inside .Modal(): MUST execute Push and clear Ahead!
	app.openGitPushDialog("")
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if app.gitPushModalOpen {
		t.Fatalf("expected Enter inside Push Preview modal to submit Push and close dialog")
	}
	if app.gitStatus.Ahead != 0 {
		t.Fatalf("expected Ahead=0 after submitting Push via Enter, got %d", app.gitStatus.Ahead)
	}

	// 5. resetGitStateForRepoSwitch must immediately wipe stale Git fields before async load completes,
	//    and switchWorkspace(wsB) must cleanly replace all state with proj-b (release/v2).
	app.resetGitStateForRepoSwitch(wsB, false)
	if app.gitStatus.Branch != "" || len(app.gitLocalBranches) != 0 || len(app.gitCommits) != 0 || len(app.gitLogAuthors) != 0 {
		t.Fatalf("expected resetGitStateForRepoSwitch to clear all stale Git state immediately, got branch=%q local=%d commits=%d",
			app.gitStatus.Branch, len(app.gitLocalBranches), len(app.gitCommits))
	}
	app.switchWorkspace(wsB)
	tt.Frame()
	if app.gitStatus.Branch != "release/v2" {
		t.Fatalf("expected branch=release/v2 after switchWorkspace(proj-b), got %q", app.gitStatus.Branch)
	}
	for _, cm := range app.gitCommits {
		if strings.Contains(cm.Subject, "alpha") || strings.Contains(cm.Subject, "beta") {
			t.Fatalf("stale proj-a commit leaked into proj-b after switchWorkspace: %+v", cm)
		}
	}
}

func TestBranchTreeCacheClearsBehindBadgeImmediatelyOnBranchesPublish(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/btcache\n\ngo 1.22\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	runGitForUI(t, ws, "init", "-b", "PB-staging-02")
	runGitForUI(t, ws, "config", "user.name", "Tester")
	runGitForUI(t, ws, "config", "user.email", "tester@example.com")
	runGitForUI(t, ws, "add", ".")
	runGitForUI(t, ws, "commit", "-m", "init")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.refreshGit()
	app.showGitLog = true
	app.showBottom = false
	app.gitLocalBranches = []git.BranchInfo{
		{Name: "PB-staging-02", Current: true, MergedIntoHead: true, CheckoutOrder: 1},
		{Name: "PB-staging-01", Upstream: "origin/PB-staging-01", Behind: 7},
	}
	uiSt := app.gitLogState()
	uiSt.invalidateBranchCache()

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()
	if !tt.HasText("↓7") {
		t.Fatalf("expected initial branch tree to render ↓7 badge for PB-staging-01")
	}

	// Simulate an async refreshGit() starting: gitRefreshSeq increments AND a UI frame
	// renders (e.g. after Stage 1 status publishes) BEFORE Stage 2A publishes fresh branches.
	app.gitRefreshSeq++
	tt.Frame()
	if !tt.HasText("↓7") {
		t.Fatalf("expected ↓7 still visible prior to Stage 2A branches completion")
	}

	// Now Stage 2A completes with updated PB-staging-01 (Behind=0, same branch count)
	// and calls invalidateBranchCache(): the very next frame MUST drop ↓7 immediately!
	app.gitLocalBranches = []git.BranchInfo{
		{Name: "PB-staging-02", Current: true, MergedIntoHead: true, CheckoutOrder: 1},
		{Name: "PB-staging-01", Upstream: "origin/PB-staging-01", Behind: 0},
	}
	uiSt.invalidateBranchCache()
	tt.Frame()
	if tt.HasText("↓7") {
		t.Fatalf("stale ↓7 badge lingered after Stage 2A published updated branches!")
	}
}
