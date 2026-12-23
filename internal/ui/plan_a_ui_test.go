package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/fsident"
	"gode/internal/git"
	"gode/internal/gotools"
	"gode/internal/theme"
	"gode/internal/workflow"
	"gode/pkg/godeplugin"
)

func mustRunGitInDir(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Gode Test",
		"GIT_AUTHOR_EMAIL=test@gode.local",
		"GIT_COMMITTER_NAME=Gode Test",
		"GIT_COMMITTER_EMAIL=test@gode.local",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTempGitRepoAt(t *testing.T, dir string) string {
	t.Helper()
	mustRunGitInDir(t, dir, "init", "-b", "main")
	mustRunGitInDir(t, dir, "config", "user.name", "Gode Test")
	mustRunGitInDir(t, dir, "config", "user.email", "test@gode.local")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, dir, "add", "README.md")
	mustRunGitInDir(t, dir, "commit", "-m", "initial commit")
	return git.NewRepo(dir).Status(context.Background()).HeadSHA
}

func newPlanATestApp(t *testing.T) (*App, *ui.Tester) {
	t.Helper()
	t.Cleanup(ai.SetGlobalHubForTest(ai.NewHub(t.TempDir())))
	return newRailTestApp(t)
}

func hasTextContaining(texts []string, sub string) bool {
	for _, txt := range texts {
		if strings.Contains(txt, sub) {
			return true
		}
	}
	return false
}

func TestPlanARailAgentsAndFilesSwapOnlyLeftDrawerKeepingRightAI(t *testing.T) {
	a, tt := newPlanATestApp(t)
	a.sidebarWidth = 248
	a.showSidebar = true
	a.sidebarTab = sidebarFiles
	a.ai.show = true

	root := a.eng.RootDir()
	mainGo := filepath.Join(root, "main.go")
	if err := os.WriteFile(mainGo, []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.refreshFiles()
	a.openFileTab(mainGo)

	tt.Frame()
	tt.Advance(250 * time.Millisecond)
	tt.Frame()

	// Capture Center tab bounds while Files drawer is shown alongside Right AI.
	mainTabBefore, ok := tt.Find("main.go")
	if !ok {
		t.Fatalf("missing main.go tab before switching drawer; texts=%v", tt.Texts())
	}
	if !a.ai.show {
		t.Fatal("expected Right AI sidebar to remain visible initially")
	}

	// Click rail-agents ("并行任务") -> swaps ONLY left drawer to Agents, keeps Right AI visible, 0px center reflow.
	if err := tt.Click("并行任务"); err != nil {
		t.Fatalf("click rail-agents: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	tt.Frame()

	if !a.showSidebar || a.sidebarTab != sidebarAgents {
		t.Fatalf("expected sidebarTab=sidebarAgents and showSidebar=true, got tab=%d show=%v", a.sidebarTab, a.showSidebar)
	}
	if !a.ai.show {
		t.Fatal("switching to rail-agents must NEVER hide Right AI sidebar")
	}
	if !hasTextContaining(tt.Texts(), "+ 新建") {
		t.Fatalf("expected Agents drawer '+ 新建' button; texts=%v", tt.Texts())
	}
	mainTabAgents, ok := tt.Find("main.go")
	if !ok {
		t.Fatalf("missing main.go tab after switching to Agents drawer")
	}
	if diff := mainTabAgents.X - mainTabBefore.X; diff < -1 || diff > 1 {
		t.Fatalf("center tab X reflowed on rail-agents switch: before=%+v after=%+v", mainTabBefore, mainTabAgents)
	}

	// Switch back to rail-files ("文件资源管理器") -> restores native File Tree, Right AI still visible.
	if err := tt.Click("文件资源管理器"); err != nil {
		t.Fatalf("click rail-files: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	tt.Frame()

	if !a.showSidebar || a.sidebarTab != sidebarFiles {
		t.Fatalf("expected sidebarTab=sidebarFiles and showSidebar=true, got tab=%d show=%v", a.sidebarTab, a.showSidebar)
	}
	if !a.ai.show {
		t.Fatal("switching back to rail-files must NEVER hide Right AI sidebar")
	}
	mainTabFiles, ok := tt.Find("main.go")
	if !ok {
		t.Fatalf("missing main.go tab after switching back to Files")
	}
	if diff := mainTabFiles.X - mainTabBefore.X; diff < -1 || diff > 1 {
		t.Fatalf("center tab X reflowed on rail-files switch: before=%+v after=%+v", mainTabBefore, mainTabFiles)
	}
}

func TestPlanAQuietTopBarPendingPillHidesWhenAgentsDrawerOpen(t *testing.T) {
	a, tt := newPlanATestApp(t)
	a.sidebarWidth = 248
	a.showSidebar = true
	a.sidebarTab = sidebarFiles

	sess := a.ensureActiveAISession()
	if sess == nil {
		t.Fatal("expected active AI session")
	}

	// Enqueue one real blocking approval on the manager's ApprovalBroker.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.ai.mgr.Broker().Request(ctx, ai.PendingApproval{
			SessionID: sess.ID,
			ToolName:  "git_commit",
			Category:  "git_write",
			Verb:      "Commit",
			Target:    "main",
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	deadline := time.Now().Add(2 * time.Second)
	for len(a.ai.mgr.AllPendingApprovals()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(a.ai.mgr.AllPendingApprovals()) == 0 {
		t.Fatal("timed out waiting for pending approval")
	}

	// 1. When Left Drawer is Files (NOT Agents), quiet topbar pill MUST appear.
	tt.Frame()
	if _, ok := tt.Find("1 待处理"); !ok {
		t.Fatalf("expected quiet topbar pending pill '1 待处理' when sidebarFiles is active; texts=%v", tt.Texts())
	}

	// 2. Clicking the topbar pill jumps straight to Agents drawer AND hides the pill!
	if err := tt.Click("1 待处理"); err != nil {
		t.Fatalf("click topbar pending pill: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	tt.Frame()

	if a.sidebarTab != sidebarAgents || !a.showSidebar {
		t.Fatalf("expected clicking pending pill to focus sidebarAgents, got tab=%d show=%v", a.sidebarTab, a.showSidebar)
	}
	if _, ok := tt.Find("1 待处理"); ok {
		t.Fatalf("quiet topbar pending pill MUST hide when Left Agents drawer is open; texts=%v", tt.Texts())
	}

	// 3. Snoozing moves item into '稍后处理' with 1-click '恢复' calling UnsnoozeSession.
	ap := a.ai.mgr.AllPendingApprovals()[0]
	if !a.ai.mgr.SnoozeApproval(sess.ID, ap.ID, time.Time{}) {
		t.Fatal("expected SnoozeApproval to succeed")
	}
	tt.Frame()
	if !hasTextContaining(tt.Texts(), "稍后处理") || !hasTextContaining(tt.Texts(), "恢复") {
		t.Fatalf("expected snoozed section '稍后处理' and '恢复' action; texts=%v", tt.Texts())
	}
	if err := tt.Click("恢复"); err != nil {
		t.Fatalf("click '恢复': %v", err)
	}
	tt.Frame()
	if cur := a.ai.mgr.AllPendingApprovals(); len(cur) != 1 || cur[0].Snoozed {
		t.Fatalf("expected UnsnoozeSession to clear snooze flag, got %+v", cur)
	}
}

func TestPlanANativeFileTreeIntactAndAtAttachDoesNotToggleFolder(t *testing.T) {
	a, tt := newPlanATestApp(t)
	a.sidebarWidth = 248
	a.showSidebar = true
	a.sidebarTab = sidebarFiles
	a.ai.show = true

	root := a.eng.RootDir()
	pkgDir := filepath.Join(root, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	helloFile := filepath.Join(pkgDir, "hello.go")
	if err := os.WriteFile(helloFile, []byte("package pkg\nfunc Hello() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	topFile := filepath.Join(root, "README.md")
	if err := os.WriteFile(topFile, []byte("# Demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.refreshFiles()
	// Start with pkg collapsed so we can verify clicking '@' does NOT expand it!
	a.expandedDirs["pkg"] = false

	tt.Frame()
	tt.Advance(250 * time.Millisecond)
	tt.Frame()

	// Verify native Directory Tree has folders + files and ZERO Worktree switcher chrome inside tree.
	texts := tt.Texts()
	if !hasTextContaining(texts, "pkg") || !hasTextContaining(texts, "README.md") {
		t.Fatalf("native file tree missing expected entries; texts=%v", texts)
	}
	if hasTextContaining(texts, "切换 Worktree") || hasTextContaining(texts, "独立 Worktree") {
		t.Fatalf("native file tree must NOT contain any Worktree switcher; texts=%v", texts)
	}

	// Hover the collapsed 'pkg' folder row so its subtle '@' button appears.
	pkgRect := findSidebarItemRect(t, tt, "pkg")
	tt.Move(pkgRect.X+pkgRect.W/2, pkgRect.Y+pkgRect.H/2)
	tt.Frame()

	atDirRect, ok := tt.Find("@ pkg")
	if !ok {
		t.Fatalf("expected hover '@' attach button on folder row 'pkg'; access=%+v", tt.AccessAll())
	}
	tt.ClickAt(atDirRect.X+atDirRect.W/2, atDirRect.Y+atDirRect.H/2)
	tt.Frame()

	if a.expandedDirs["pkg"] {
		t.Fatal("clicking '@' attach button on a collapsed folder MUST NOT toggle folder expand")
	}
	foundDirAttach := false
	for _, att := range a.ai.attachments {
		if att.Path == "pkg" && att.Label == "pkg" {
			foundDirAttach = true
			break
		}
	}
	if !foundDirAttach {
		t.Fatalf("expected 'pkg' folder attached to AI composer, got attachments=%+v", a.ai.attachments)
	}

	// Now hover file row 'README.md' and click its '@' button; verify attachment without stealing editor focus.
	readmeRect := findSidebarItemRect(t, tt, "README.md")
	tt.Move(readmeRect.X+readmeRect.W/2, readmeRect.Y+readmeRect.H/2)
	tt.Frame()

	atFileRect, ok := tt.Find("@ README.md")
	if !ok {
		t.Fatalf("expected hover '@' attach button on file row 'README.md'")
	}
	tt.ClickAt(atFileRect.X+atFileRect.W/2, atFileRect.Y+atFileRect.H/2)
	tt.Frame()

	foundFileAttach := false
	for _, att := range a.ai.attachments {
		if att.Kind == "file" && att.Path == "README.md" {
			foundFileAttach = true
			break
		}
	}
	if !foundFileAttach {
		t.Fatalf("expected 'README.md' attached to AI composer, got attachments=%+v", a.ai.attachments)
	}
}

func TestPlanAOpenDelegationChildCenterTabKeepsRightParentLocked(t *testing.T) {
	a, tt := newPlanATestApp(t)
	a.ai.show = true
	parent := a.ensureActiveAISession()
	if parent == nil {
		t.Fatal("expected active parent session")
	}
	parentID := parent.ID

	rec, _, err := ai.GlobalHub().Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parentID,
		RepoCanonicalID: a.eng.RootDir(),
		RepoName:        "demo-repo",
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Title:           "安全审计子任务",
		Prompt:          "审计权限边界",
	})
	if err != nil {
		t.Fatalf("Dispatch delegation: %v", err)
	}
	_, _, err = ai.GlobalHub().Delegations().Complete(rec.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "发现 1 处越权路径需要修复。",
		Findings: []ai.DelegationFinding{
			{
				Severity: "high",
				Repo:     "demo-repo",
				File:     "auth/guard.go",
				Line:     42,
				Detail:   "缺少租户边界校验",
			},
		},
	}, ai.ParentDeliveryContext{RepoCanonicalID: a.eng.RootDir()})
	if err != nil {
		t.Fatalf("Complete delegation: %v", err)
	}

	a.openDelegationChildCenterTab(rec.DelegationID)
	tt.Frame()

	rt := a.activeAgentReviewTab()
	if rt == nil || rt.delegationID != rec.DelegationID {
		t.Fatalf("expected active Center Review Tab for delegation %s, got %+v", rec.DelegationID, rt)
	}
	if a.ai.activeID != parentID {
		t.Fatalf("openDelegationChildCenterTab must keep Right AI locked on parent %q, got %q", parentID, a.ai.activeID)
	}
	texts := tt.Texts()
	if !hasTextContaining(texts, "发现 1 处越权路径需要修复。") || !hasTextContaining(texts, "auth/guard.go:42") || !hasTextContaining(texts, "缺少租户边界校验") {
		t.Fatalf("expected structured delegation findings in Center tab; texts=%v", texts)
	}
}

func TestPlanADeleteWorktreeModalOmitsBranchCheckboxWhenMissing(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()

	missingSpec := &ai.TargetSpec{
		TargetID:         ai.NewTargetID(),
		RunID:            ai.NewRunID(),
		Version:          1,
		RepoCanonicalID:  root,
		RepoName:         filepath.Base(root),
		Workdir:          filepath.Join(t.TempDir(), "vanished-wt"),
		Title:            "已丢失的 Worktree 任务",
		Location:         ai.LocationWorktree,
		Permission:       ai.PermRequireApproval,
		ExecState:        ai.ExecCompleted,
		Availability:     ai.AvailMissing,
		LandState:        ai.LandNone,
		CleanupState:     ai.CleanupNone,
		Branch:           "agent/vanished-branch",
		UncommittedCount: 2,
		UntrackedCount:   1,
		UnmergedCommits:  1,
		CreatedAt:        time.Now(),
		UpdatedAt:        time.Now(),
	}
	ai.GlobalHub().UpsertTarget(missingSpec)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(missingSpec.TargetID) })

	a.openDeleteWorktreeModal(missingSpec.TargetID)
	tt.Frame()
	tt.Advance(250 * time.Millisecond)
	tt.Frame()

	if !a.agents.deleteModalOpen {
		t.Fatal("expected deleteWorktreeModal to open for AvailMissing target")
	}
	texts := tt.Texts()
	if !hasTextContaining(texts, "仅清理任务元数据") {
		t.Fatalf("expected metadata-only cleanup warning for AvailMissing; texts=%v", texts)
	}
	if hasTextContaining(texts, "同时删除关联分支") {
		t.Fatalf("AvailMissing delete modal MUST OMIT branch deletion checkbox; texts=%v", texts)
	}

	// Confirming validates via ai.ValidateDeleteWorktree and calls ai.MarkAbandonedCleaned!
	if err := tt.Click("确认清理元数据"); err != nil {
		t.Fatalf("click confirm cleanup: %v", err)
	}
	tt.Frame()
	updated := ai.GlobalHub().Target(missingSpec.TargetID)
	if updated == nil || updated.LandState != ai.LandAbandoned || updated.CleanupState != ai.CleanupCleaned {
		t.Fatalf("expected MarkAbandonedCleaned after confirm, got %+v", updated)
	}

	// Contrast with AvailAvailable: real git worktree shows freshly probed counts + optional deleteBranch checkbox (default false).
	baseSHA := initTempGitRepoAt(t, root)
	wtDir := filepath.Join(t.TempDir(), "wt-avail")
	createdWT, wtErr := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "agent/avail-branch",
		Base:    "HEAD",
	})
	if wtErr != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", wtErr)
	}
	availGitDir, availInstID, _, stampErr := ai.StampWorktreeInstanceID(createdWT, root)
	if stampErr != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", stampErr)
	}
	// Create 1 unmerged commit, 3 tracked uncommitted modifications, and 2 untracked files.
	for _, f := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(createdWT, f), []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustRunGitInDir(t, createdWT, "add", "a.txt", "b.txt", "c.txt")
	mustRunGitInDir(t, createdWT, "commit", "-m", "worktree commit")
	for _, f := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(createdWT, f), []byte("v2-modified\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"u1.txt", "u2.txt"} {
		if err := os.WriteFile(filepath.Join(createdWT, f), []byte("untracked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	availSpec := &ai.TargetSpec{
		TargetID:           ai.NewTargetID(),
		RunID:              ai.NewRunID(),
		Version:            1,
		RepoCanonicalID:    git.CanonicalPath(root),
		RepoName:           filepath.Base(root),
		Workdir:            createdWT,
		WorktreeGitDir:     availGitDir,
		WorktreeInstanceID: availInstID,
		Title:              "可用 Worktree 任务",
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		Branch:             "agent/avail-branch",
		BaseCommitSHA:      baseSHA,
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}
	ai.GlobalHub().UpsertTarget(availSpec)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(availSpec.TargetID) })

	a.openDeleteWorktreeModal(availSpec.TargetID)
	tt.Frame()
	if a.agents.deleteBranch {
		t.Fatal("expected deleteBranch default to be false")
	}
	availTexts := tt.Texts()
	if !hasTextContaining(availTexts, "同时删除关联分支") || !hasTextContaining(availTexts, "未提交修改: 3") || !hasTextContaining(availTexts, "未跟踪文件: 2") || !hasTextContaining(availTexts, "未合并提交: 1") {
		t.Fatalf("expected branch checkbox and live git counts for AvailAvailable; texts=%v", availTexts)
	}
}

func TestPlanAReadOnlyPreviewHidesMergeAndDeleteOnCenterReviewTab(t *testing.T) {
	a, tt := newPlanATestApp(t)
	otherRepo := t.TempDir()
	origGitRoot := a.activeGitRoot
	origGitRepo := a.gitRepo
	origSessionID := a.ai.activeID

	// Register ANOTHER window as owner of otherRepo so this window gets AccessReadOnlyPreview.
	otherWinID := "other-window-plan-a-test"
	ai.GlobalHub().RegisterWindow(otherWinID, otherRepo)
	t.Cleanup(func() { ai.GlobalHub().UnregisterWindow(otherWinID) })

	now := time.Now()
	spec := &ai.TargetSpec{
		TargetID:           ai.NewTargetID(),
		RunID:              ai.NewRunID(),
		Version:            1,
		SessionID:          "sess-other-window",
		RepoCanonicalID:    otherRepo,
		RepoName:           "payments-api",
		Workdir:            t.TempDir(),
		WorktreeInstanceID: "wt-inst-test",
		Title:              "已验证可合并任务",
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		Branch:             "agent/payments-fix",
		BaseCommitSHA:      "abc123",
		BaseIntegrated:     ai.BoolPtr(true),
		HeadCommitSHA:      "def456",
		ChangesDigest:      "dig-1",
		UnmergedCommits:    1,
		VerifyCmd:          "go test ./...",
		VerifyState:        ai.VerifyPassed,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	spec.LastVerifySnapshot = &ai.VerificationSnapshot{
		TargetID:            spec.TargetID,
		RunID:               spec.RunID,
		Branch:              spec.Branch,
		BaseCommitSHA:       spec.BaseCommitSHA,
		BaseIntegrated:      ai.BoolPtr(true),
		HeadCommitSHA:       spec.HeadCommitSHA,
		ChangesDigest:       spec.ChangesDigest,
		VerificationCommand: spec.VerifyCmd,
		VerifiedAt:          now,
		Mode:                ai.VerifyModeDisk,
	}
	ai.GlobalHub().UpsertTarget(spec)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(spec.TargetID) })

	// Sanity check: under AccessManage this spec WOULD satisfy both CanMerge and CanDeleteWorktree!
	if !ai.CanMerge(spec, ai.AccessManage, spec.BaseCommitSHA, 0) || !ai.CanDeleteWorktree(spec, ai.AccessManage) {
		t.Fatal("fixture spec must be mergeable and deletable under AccessManage")
	}

	a.openAgentReviewTab(spec.TargetID, false)
	tt.Frame()

	rt := a.activeAgentReviewTab()
	if rt == nil || rt.access != ai.AccessReadOnlyPreview {
		t.Fatalf("expected AccessReadOnlyPreview on review tab, got %+v", rt)
	}
	if a.ai.activeID != origSessionID {
		t.Fatalf("ReadOnlyPreview must NOT switch a.ai.activeID: before=%q after=%q", origSessionID, a.ai.activeID)
	}
	if a.activeGitRoot != origGitRoot || a.gitRepo != origGitRepo {
		t.Fatal("opening Center Review Tab MUST NEVER mutate a.gitRepo or a.activeGitRoot")
	}

	texts := tt.Texts()
	if !hasTextContaining(texts, "当前为只读预览 · 前往所属窗口处理") {
		t.Fatalf("expected ReadOnlyPreview banner; texts=%v", texts)
	}
	for _, forbidden := range []string{"合并改动", "分支已就绪", "运行验证", "更多 ▾", "删除工作树"} {
		if hasTextContaining(texts, forbidden) {
			t.Fatalf("ReadOnlyPreview MUST hide action %q; texts=%v", forbidden, texts)
		}
	}
}

func TestPlanAQueuedLivePromoteAndDirtyLiveVerifyChoices(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()
	baseSHA := initTempGitRepoAt(t, root)
	now := time.Now()

	// 1. Live FIFO queued task -> Promote to Isolated Worktree creates brand-new TargetID, RunID, SessionID & real worktree.
	holderID := ai.NewTargetID()
	queuedID := ai.NewTargetID()
	sched := ai.GlobalHub().Scheduler()
	if granted, _ := sched.AcquireOrQueue(root, holderID); !granted {
		t.Fatal("expected holder to acquire live lock")
	}
	if granted, pos := sched.AcquireOrQueueEntry(root, ai.LiveWriteEntry{
		TargetID:  queuedID,
		SessionID: "old-live-sess",
	}); granted || pos != 1 {
		t.Fatalf("expected queued target at FIFO #1, got granted=%v pos=%d", granted, pos)
	}
	t.Cleanup(func() {
		sched.RemoveFromQueue(root, queuedID)
		sched.Release(root, holderID)
		ai.GlobalHub().RemoveTarget(queuedID)
	})

	queuedSpec := &ai.TargetSpec{
		TargetID:        queuedID,
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "old-live-sess",
		RepoCanonicalID: git.CanonicalPath(root),
		RepoName:        filepath.Base(root),
		Workdir:         git.CanonicalPath(root),
		Title:           "排队等待的 Live 任务",
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecQueued,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		BaseCommitSHA:   baseSHA,
		ChangesDigest:   "stale-digest",
		BufferDirty:     true,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	ai.GlobalHub().UpsertTarget(queuedSpec)

	a.openAgentReviewTab(queuedID, false)
	tt.Frame()
	if !hasTextContaining(tt.Texts(), "改用独立 Worktree 并行") {
		t.Fatalf("expected promote-to-worktree button on queued Live review tab; texts=%v", tt.Texts())
	}
	if err := tt.Click("改用独立 Worktree 并行"); err != nil {
		t.Fatalf("click promote button: %v", err)
	}
	tt.Frame()

	rt := a.activeAgentReviewTab()
	if rt == nil || rt.targetID == queuedID || rt.runID == queuedSpec.RunID || rt.sessionID == queuedSpec.SessionID {
		t.Fatalf("promoted review tab must have brand-new TargetID, RunID, and SessionID, got %+v", rt)
	}
	promoted := ai.GlobalHub().Target(rt.targetID)
	t.Cleanup(func() {
		if promoted != nil && promoted.Workdir != "" {
			_ = git.NewRepo(root).RemoveWorktree(context.Background(), promoted.Workdir, true)
		}
		ai.GlobalHub().RemoveTarget(rt.targetID)
	})
	if promoted == nil || promoted.Location != ai.LocationWorktree || promoted.ChangesDigest != "" || promoted.BufferDirty || promoted.DerivedFrom != queuedID {
		t.Fatalf("promoted TargetSpec did not isolate state properly: %+v", promoted)
	}

	// 2. Live target with unsaved dirty editor buffer shows explicit '保存后验证' vs '基于临时快照验证'.
	dirtyFile := filepath.Join(root, "dirty.go")
	if err := os.WriteFile(dirtyFile, []byte("package main\nvar v = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.openFileTab(dirtyFile)
	if tab := a.tabs[filepath.Clean(dirtyFile)]; tab != nil && tab.doc != nil {
		tab.doc.Buffer.Edit(editor.Edit{Start: 0, End: tab.doc.Buffer.Len(), Text: "package main\nvar v = 2\n"})
	} else {
		t.Fatal("expected dirty.go tab opened")
	}

	liveSpec := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		RepoCanonicalID: root,
		RepoName:        filepath.Base(root),
		Workdir:         root,
		Title:           "Live 未保存缓冲任务",
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	ai.GlobalHub().UpsertTarget(liveSpec)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(liveSpec.TargetID) })

	a.openAgentReviewTab(liveSpec.TargetID, false)
	tt.Frame()

	dirtyTexts := tt.Texts()
	if !hasTextContaining(dirtyTexts, "保存后验证") || !hasTextContaining(dirtyTexts, "基于临时快照验证") {
		t.Fatalf("expected explicit '保存后验证' and '基于临时快照验证' options for dirty Live target; texts=%v", dirtyTexts)
	}
}

func TestPlanARunningZeroDiffShowsPlanStepsNeverBlank(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()
	sess := a.ensureActiveAISession()
	a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.Title = "重构计划任务"
		s.PlanSteps = []ai.PlanStep{
			{Title: "扫描现有接口", Status: "done"},
			{Title: "生成迁移代码", Status: "in_progress"},
		}
	})

	spec := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       sess.ID,
		RepoCanonicalID: root,
		RepoName:        filepath.Base(root),
		Workdir:         t.TempDir(),
		Title:           "重构计划任务",
		Location:        ai.LocationWorktree,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	ai.GlobalHub().UpsertTarget(spec)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(spec.TargetID) })

	a.openAgentReviewTab(spec.TargetID, false)
	tt.Frame()

	texts := tt.Texts()
	if !hasTextContaining(texts, "扫描现有接口") || !hasTextContaining(texts, "生成迁移代码") {
		t.Fatalf("expected 0-diff running review tab to render PlanSteps checklist; texts=%v", texts)
	}
	// Also make sure topbar height / theme import used cleanly.
	_ = theme.TopBarHeight
	_ = ui.KeyEscape
}

func TestPlanAEndToEndDelegationWiringAndModalHook(t *testing.T) {
	a, tt := newPlanATestApp(t)
	a.ai.show = true
	parent := a.ensureActiveAISession()
	if parent == nil {
		t.Fatal("expected active parent session")
	}
	if a.ai.onInspectDelegation == nil {
		t.Fatal("expected NewApp to wire a.ai.onInspectDelegation")
	}

	// Opening the parallel-agent modal must mark hasBlockingModal() and render the dialog.
	a.openAIDelegateModal("")
	if !a.aiDelegateModalOpen() || !a.hasBlockingModal() {
		t.Fatalf("expected aiDelegateModalOpen && hasBlockingModal, got open=%v blocking=%v", a.aiDelegateModalOpen(), a.hasBlockingModal())
	}
	tt.Frame()
	if !hasTextContaining(tt.Texts(), "派给并行代理") {
		t.Fatalf("expected delegation modal title rendered in App frame; texts=%v", tt.Texts())
	}
	a.ai.delegateModalOpen = false

	// Clicking "在中心查看" via onInspectDelegation opens Center Review Tab without switching Right AI parent.
	rec, _, err := a.appHub().Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parent.ID,
		RepoCanonicalID: a.eng.RootDir(),
		RepoName:        filepath.Base(a.eng.RootDir()),
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Provider:        "Codex",
		Title:           "联调安全审阅",
		Prompt:          "检查权限",
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	_, _, err = a.appHub().Delegations().Complete(rec.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "联调完成，无越权路径。",
	}, ai.ParentDeliveryContext{RepoCanonicalID: a.eng.RootDir()})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	a.ai.onInspectDelegation(rec.DelegationID)
	tt.Frame()
	if rt := a.activeAgentReviewTab(); rt == nil || rt.delegationID != rec.DelegationID {
		t.Fatalf("expected active Center Review Tab for delegation %s, got %+v", rec.DelegationID, rt)
	}
	if a.ai.activeID != parent.ID {
		t.Fatalf("expected Right AI to remain on parent %q, got %q", parent.ID, a.ai.activeID)
	}
	a.cleanupPerAppCaches()
}

func TestPlanADeleteWorktreeAbortsWhenNewUntrackedFileAddedAfterModalOpen(t *testing.T) {
	a, tt := newPlanATestApp(t)
	repoRoot := a.eng.RootDir()
	baseSHA := initTempGitRepoAt(t, repoRoot)

	wtDir := filepath.Join(t.TempDir(), "wt-drift")
	createdWT, err := git.NewRepo(repoRoot).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "agent/drift-guard",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(repoRoot).RemoveWorktree(context.Background(), createdWT, true)
	})
	driftGitDir, driftInstID, _, stampErr := ai.StampWorktreeInstanceID(createdWT, repoRoot)
	if stampErr != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", stampErr)
	}

	spec := &ai.TargetSpec{
		TargetID:           ai.NewTargetID(),
		RunID:              ai.NewRunID(),
		Version:            1,
		RepoCanonicalID:    git.CanonicalPath(repoRoot),
		RepoName:           filepath.Base(repoRoot),
		Workdir:            createdWT,
		WorktreeGitDir:     driftGitDir,
		WorktreeInstanceID: driftInstID,
		Title:              "Drift Guard Worktree",
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		Branch:             "agent/drift-guard",
		BaseCommitSHA:      baseSHA,
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}
	ai.GlobalHub().UpsertTarget(spec)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(spec.TargetID) })

	// 1. Open delete modal while worktree is clean.
	a.openDeleteWorktreeModal(spec.TargetID)
	tt.Frame()
	if !a.agents.deleteModalOpen {
		t.Fatal("expected delete modal to open for clean worktree")
	}
	if a.agents.deleteConfirm.UntrackedCount != 0 {
		t.Fatalf("expected initial UntrackedCount=0, got %d", a.agents.deleteConfirm.UntrackedCount)
	}

	// 2. Add a brand-new untracked file AFTER opening the delete modal.
	preciousFile := filepath.Join(createdWT, "precious_notes.txt")
	if err := os.WriteFile(preciousFile, []byte("must survive deletion"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Confirm delete -> MUST abort due to live drift, refresh confirmation snapshot, and NEVER touch disk!
	if err := tt.Click("确认删除工作树"); err != nil {
		t.Fatalf("click confirm delete: %v", err)
	}
	tt.Frame()

	if !a.agents.deleteModalOpen {
		t.Fatal("delete modal must remain open when live drift aborts deletion")
	}
	if !strings.Contains(a.agents.deleteErr, "工作树内容或状态在确认后已变化") {
		t.Fatalf("expected drift error message, got %q", a.agents.deleteErr)
	}
	if a.agents.deleteConfirm.UntrackedCount != 1 {
		t.Fatalf("expected refreshed deleteConfirm.UntrackedCount=1, got %d", a.agents.deleteConfirm.UntrackedCount)
	}
	if data, rErr := os.ReadFile(preciousFile); rErr != nil || string(data) != "must survive deletion" {
		t.Fatalf("untracked file must survive aborted deletion, err=%v data=%q", rErr, string(data))
	}

	// 4. Even if the user clicks confirm AGAIN after seeing the refreshed snapshot,
	// ZERO auto-force means `git worktree remove` (without --force) MUST fail safely
	// and preserve the dirty worktree and file!
	if err := tt.Click("确认删除工作树"); err != nil {
		t.Fatalf("second click confirm delete: %v", err)
	}
	tt.Frame()

	if data, rErr := os.ReadFile(preciousFile); rErr != nil || string(data) != "must survive deletion" {
		t.Fatalf("dirty worktree must NOT be auto-force-deleted! err=%v data=%q", rErr, string(data))
	}
	after := ai.GlobalHub().Target(spec.TargetID)
	if after == nil || after.CleanupState != ai.CleanupFailed || after.Availability != ai.AvailAvailable || after.CleanupErr == "" {
		t.Fatalf("expected CleanupFailed with preserved AvailAvailable and CleanupErr, got %+v", after)
	}
}

func TestPlanADeleteWorktreePreservesLandMergedAndMissingDoesNotPrune(t *testing.T) {
	a, tt := newPlanATestApp(t)
	repoRoot := a.eng.RootDir()
	baseSHA := initTempGitRepoAt(t, repoRoot)

	// Part A: Deleting a clean, already-merged worktree preserves LandMerged.
	wtMergedDir := filepath.Join(t.TempDir(), "wt-merged")
	createdMerged, err := git.NewRepo(repoRoot).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtMergedDir,
		Branch:  "agent/already-merged",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create wt-merged: %v", err)
	}
	mergedGitDir, mergedInstID, _, stampErr := ai.StampWorktreeInstanceID(createdMerged, repoRoot)
	if stampErr != nil {
		t.Fatalf("StampWorktreeInstanceID(wt-merged): %v", stampErr)
	}
	mergedSpec := &ai.TargetSpec{
		TargetID:           ai.NewTargetID(),
		RunID:              ai.NewRunID(),
		Version:            1,
		RepoCanonicalID:    git.CanonicalPath(repoRoot),
		RepoName:           filepath.Base(repoRoot),
		Workdir:            createdMerged,
		WorktreeGitDir:     mergedGitDir,
		WorktreeInstanceID: mergedInstID,
		Title:              "已合并工作树",
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandMerged,
		CleanupState:       ai.CleanupNone,
		Branch:             "agent/already-merged",
		BaseCommitSHA:      baseSHA,
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}
	ai.GlobalHub().UpsertTarget(mergedSpec)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(mergedSpec.TargetID) })

	a.openDeleteWorktreeModal(mergedSpec.TargetID)
	tt.Frame()
	if err := tt.Click("确认删除工作树"); err != nil {
		t.Fatalf("confirm clean merged worktree delete: %v", err)
	}
	tt.Frame()

	gotMerged := ai.GlobalHub().Target(mergedSpec.TargetID)
	if gotMerged == nil || gotMerged.CleanupState != ai.CleanupCleaned || gotMerged.LandState != ai.LandMerged {
		t.Fatalf("expected CleanupCleaned with preserved LandMerged, got %+v", gotMerged)
	}
	if _, statErr := os.Stat(createdMerged); !os.IsNotExist(statErr) {
		t.Fatalf("expected clean worktree directory removed, statErr=%v", statErr)
	}

	// Part B: Missing worktree cleanup updates ONLY this target's metadata (preserving LandMerged)
	// and NEVER runs repo-wide `git worktree prune` (sibling prunable worktree admin dir survives).
	wtMiss1, err := git.NewRepo(repoRoot).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: filepath.Join(t.TempDir(), "wt-miss-1"),
		Branch:  "agent/miss-1",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create wt-miss-1: %v", err)
	}
	wtMiss2, err := git.NewRepo(repoRoot).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: filepath.Join(t.TempDir(), "wt-miss-2"),
		Branch:  "agent/miss-2",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create wt-miss-2: %v", err)
	}
	// Remove both worktree directories out-of-band so git considers both prunable.
	if err := os.RemoveAll(wtMiss1); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(wtMiss2); err != nil {
		t.Fatal(err)
	}
	siblingAdminDir := filepath.Join(repoRoot, ".git", "worktrees", filepath.Base(wtMiss2))
	if _, err := os.Stat(siblingAdminDir); err != nil {
		t.Fatalf("expected sibling worktree admin dir %s before cleanup: %v", siblingAdminDir, err)
	}

	missSpec := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		RepoCanonicalID: git.CanonicalPath(repoRoot),
		RepoName:        filepath.Base(repoRoot),
		Workdir:         wtMiss1,
		Title:           "已合并但目录缺失",
		Location:        ai.LocationWorktree,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable, // live probe must detect AvailMissing!
		LandState:       ai.LandMerged,
		CleanupState:    ai.CleanupNone,
		Branch:          "agent/miss-1",
		BaseCommitSHA:   baseSHA,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	ai.GlobalHub().UpsertTarget(missSpec)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(missSpec.TargetID) })

	a.openDeleteWorktreeModal(missSpec.TargetID)
	tt.Frame()
	if !a.agents.deleteModalOpen || a.agents.deleteConfirm.Availability != ai.AvailMissing {
		t.Fatalf("expected modal to detect AvailMissing, open=%v confirm=%+v", a.agents.deleteModalOpen, a.agents.deleteConfirm)
	}
	if err := tt.Click("确认清理元数据"); err != nil {
		t.Fatalf("confirm missing metadata cleanup: %v", err)
	}
	tt.Frame()

	gotMiss := ai.GlobalHub().Target(missSpec.TargetID)
	if gotMiss == nil || gotMiss.CleanupState != ai.CleanupCleaned || gotMiss.LandState != ai.LandMerged {
		t.Fatalf("expected CleanupCleaned with preserved LandMerged for missing worktree, got %+v", gotMiss)
	}
	if _, err := os.Stat(siblingAdminDir); err != nil {
		t.Fatalf("missing worktree cleanup MUST NOT call repo-wide PruneWorktrees; sibling admin dir vanished: %v", err)
	}
}

func TestPlanAVerificationFreezesSnapshotDetectsMidRunDriftAndExecutesConfiguredCmd(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()

	// Wire synchronous-drainable postUI hook so async verification UI callbacks run cleanly.
	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	// Build a real git-backed Go module with mathx (passing), notests (0 tests), and slowpkg (synchronized mid-run).
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/verifydemo\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"mathx", "notests", "slowpkg"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	addGoPath := filepath.Join(root, "mathx", "add.go")
	if err := os.WriteFile(addGoPath, []byte("package mathx\nfunc Add(a, b int) int { return a + b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mathx", "add_test.go"), []byte("package mathx\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(1,2) != 3 { t.Fatal() } }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notests", "empty.go"), []byte("package notests\nvar X = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(t.TempDir(), "started.flag")
	continuePath := filepath.Join(t.TempDir(), "continue.flag")
	slowGoPath := filepath.Join(root, "slowpkg", "val.go")
	if err := os.WriteFile(slowGoPath, []byte("package slowpkg\nvar V = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	slowTestSrc := `package slowpkg
import (
	"os"
	"testing"
	"time"
)
func TestControlled(t *testing.T) {
	if m := os.Getenv("GODE_TEST_MARKER"); m != "" {
		_ = os.WriteFile(m, []byte("started"), 0o600)
	}
	if c := os.Getenv("GODE_TEST_CONTINUE"); c != "" {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(c); err == nil {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("timed out waiting for continue signal")
	}
}
`
	if err := os.WriteFile(filepath.Join(root, "slowpkg", "val_test.go"), []byte(slowTestSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	mustRunGitInDir(t, root, "init", "-b", "main")
	mustRunGitInDir(t, root, "config", "user.name", "Gode Test")
	mustRunGitInDir(t, root, "config", "user.email", "test@gode.local")
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init go module")
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	// A. Content-based ChangesDigest: two different edits to the SAME 'M' file MUST produce different digests!
	if err := os.WriteFile(addGoPath, []byte("package mathx\nfunc Add(a, b int) int { return a + b + 0 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d1 := computeChangesDigest(context.Background(), root)
	if err := os.WriteFile(addGoPath, []byte("package mathx\nfunc Add(a, b int) int { return a + b + 1 - 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d2 := computeChangesDigest(context.Background(), root)
	if d1 == "" || d2 == "" || d1 == d2 {
		t.Fatalf("two different edits to the same modified file MUST produce different digests: d1=%q d2=%q", d1, d2)
	}

	waitVerifyDone := func(rt *agentReviewTab, targetID string, expectedRunID string, wantNotVerifying bool) *ai.TargetSpec {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			drainUI()
			cur := ai.GlobalHub().Target(targetID)
			if cur != nil && (!wantNotVerifying || (cur.VerifyState != ai.VerifyVerifying && (rt == nil || !rt.verifying))) {
				if expectedRunID == "" || cur.RunID == expectedRunID {
					drainUI()
					return cur
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for verification completion on %s", targetID)
		return nil
	}

	// B. Custom bogus command ("go test ./does_not_exist") MUST fail instead of silently running "./..."!
	specBogus := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		RepoCanonicalID: git.CanonicalPath(root),
		RepoName:        filepath.Base(root),
		Workdir:         git.CanonicalPath(root),
		Title:           "Verify Custom Package",
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		Branch:          "main",
		BaseCommitSHA:   baseSHA,
		HeadCommitSHA:   baseSHA,
		VerifyCmd:       "go test ./does_not_exist",
		VerifyState:     ai.VerifyUnverified,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	ai.GlobalHub().UpsertTarget(specBogus)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(specBogus.TargetID) })
	a.openAgentReviewTab(specBogus.TargetID, false)
	rtBogus := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rtBogus, specBogus)
	afterBogus := waitVerifyDone(rtBogus, specBogus.TargetID, specBogus.RunID, true)
	if afterBogus.VerifyState != ai.VerifyFailed || afterBogus.LastVerifySnapshot != nil {
		t.Fatalf("expected 'go test ./does_not_exist' to fail verification, got %+v", afterBogus)
	}

	// Arbitrary shell command must be rejected synchronously before spawning tests.
	if _, _, err := parseVerifyCommand("bash -c 'echo ok'"); err == nil {
		t.Fatal("expected parseVerifyCommand to reject arbitrary shell command")
	}

	// C. Zero-test package ("go test ./notests") MUST fail gate with NoTests=true and surface UI label.
	specNoTests := specBogus.Clone()
	specNoTests.TargetID = ai.NewTargetID()
	specNoTests.RunID = ai.NewRunID()
	specNoTests.Version = 1
	specNoTests.VerifyCmd = "go test ./notests"
	specNoTests.VerifyState = ai.VerifyUnverified
	specNoTests.LastVerifySnapshot = nil
	ai.GlobalHub().UpsertTarget(specNoTests)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(specNoTests.TargetID) })
	a.openAgentReviewTab(specNoTests.TargetID, false)
	rtNoTests := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rtNoTests, specNoTests)
	afterNoTests := waitVerifyDone(rtNoTests, specNoTests.TargetID, specNoTests.RunID, true)
	if afterNoTests.VerifyState != ai.VerifyFailed || afterNoTests.LastVerifySnapshot != nil {
		t.Fatalf("zero-test package must NOT pass verification gate, got %+v", afterNoTests)
	}
	tt.Frame()
	if !hasTextContaining(tt.Texts(), "未执行有效测试") {
		t.Fatalf("expected UI report bar to display '未执行有效测试'; texts=%v", tt.Texts())
	}

	// D. Mid-run file edit drift MUST mark result VerifyStale (never VerifyPassed!).
	t.Setenv("GODE_TEST_MARKER", markerPath)
	t.Setenv("GODE_TEST_CONTINUE", continuePath)
	_ = os.Remove(markerPath)
	_ = os.Remove(continuePath)

	specDrift := specBogus.Clone()
	specDrift.TargetID = ai.NewTargetID()
	specDrift.RunID = ai.NewRunID()
	specDrift.Version = 1
	specDrift.VerifyCmd = "go test ./slowpkg"
	specDrift.VerifyState = ai.VerifyUnverified
	specDrift.LastVerifySnapshot = nil
	ai.GlobalHub().UpsertTarget(specDrift)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(specDrift.TargetID) })
	a.openAgentReviewTab(specDrift.TargetID, false)
	rtDrift := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rtDrift, specDrift)

	// Wait for TestControlled to actually start inside go test (after pre-verify freeze).
	startDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(startDeadline) {
		if _, err := os.Stat(markerPath); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("timed out waiting for slowpkg test to start: %v", err)
	}
	// Mutate slowpkg/val.go mid-run, then release the test so it exits 0!
	if err := os.WriteFile(slowGoPath, []byte("package slowpkg\nvar V = 2 // mid-run edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(continuePath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	afterDrift := waitVerifyDone(rtDrift, specDrift.TargetID, specDrift.RunID, true)
	if afterDrift.VerifyState != ai.VerifyStale || afterDrift.LastVerifySnapshot != nil {
		t.Fatalf("mid-run edit MUST mark target VerifyStale with nil snapshot, got %+v", afterDrift)
	}

	// E. Replacing RunID mid-verify MUST discard the stale verification result completely!
	_ = os.Remove(markerPath)
	_ = os.Remove(continuePath)
	specEpoch := specDrift.Clone()
	specEpoch.TargetID = ai.NewTargetID()
	specEpoch.RunID = ai.NewRunID()
	specEpoch.Version = 1
	specEpoch.VerifyState = ai.VerifyUnverified
	specEpoch.LastVerifySnapshot = nil
	ai.GlobalHub().UpsertTarget(specEpoch)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(specEpoch.TargetID) })
	a.openAgentReviewTab(specEpoch.TargetID, false)
	rtEpoch := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rtEpoch, specEpoch)

	startDeadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(startDeadline) {
		if _, err := os.Stat(markerPath); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("timed out waiting for RunID test to start: %v", err)
	}
	newRunID := ai.NewRunID()
	curEpoch := ai.GlobalHub().Target(specEpoch.TargetID)
	prevEpochRun := curEpoch.RunID
	prevEpochVer := curEpoch.Version
	curEpoch.RunID = newRunID
	curEpoch.VerifyState = ai.VerifyUnverified
	curEpoch.LastVerifySnapshot = nil
	curEpoch.Version = prevEpochVer + 1
	if err := ai.GlobalHub().ReplaceTargetRun(curEpoch, prevEpochRun, prevEpochVer); err != nil {
		t.Fatalf("ReplaceTargetRun: %v", err)
	}
	if err := os.WriteFile(continuePath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Wait for the verify goroutine's postUI callback to complete before continuing.
	epochDeadline := time.Now().Add(10 * time.Second)
	for rtEpoch.verifying && time.Now().Before(epochDeadline) {
		drainUI()
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if rtEpoch.verifying {
		t.Fatal("timed out waiting for rtEpoch verify postUI completion")
	}
	afterEpoch := ai.GlobalHub().Target(specEpoch.TargetID)
	if afterEpoch == nil || afterEpoch.RunID != newRunID || afterEpoch.VerifyState != ai.VerifyUnverified || afterEpoch.LastVerifySnapshot != nil {
		t.Fatalf("stale verification result MUST be discarded when RunID changed mid-run, got %+v", afterEpoch)
	}

	// F. Clean passing run on ./mathx records EffectiveCommand, Branch, and passes IsDiskVerified!
	specPass := specBogus.Clone()
	specPass.TargetID = ai.NewTargetID()
	specPass.RunID = ai.NewRunID()
	specPass.Version = 1
	specPass.VerifyCmd = "go test ./mathx"
	specPass.VerifyState = ai.VerifyUnverified
	specPass.LastVerifySnapshot = nil
	ai.GlobalHub().UpsertTarget(specPass)
	t.Cleanup(func() { ai.GlobalHub().RemoveTarget(specPass.TargetID) })
	a.openAgentReviewTab(specPass.TargetID, false)
	rtPass := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rtPass, specPass)
	afterPass := waitVerifyDone(rtPass, specPass.TargetID, specPass.RunID, true)
	if afterPass.VerifyState != ai.VerifyPassed || !afterPass.IsDiskVerified(baseSHA) {
		t.Fatalf("expected clean ./mathx verify to pass disk gate, got %+v", afterPass)
	}
	if afterPass.LastVerifySnapshot == nil || afterPass.LastVerifySnapshot.Branch != "main" || !strings.Contains(afterPass.LastVerifySnapshot.VerificationCommand, "./mathx") {
		t.Fatalf("expected snapshot with branch 'main' and effective './mathx' command, got %+v", afterPass.LastVerifySnapshot)
	}

	// G. Snoozed pending question STILL counts as blocking in blockingRequestsForSession!
	sess := a.ensureActiveAISession()
	qCtx, qCancel := context.WithCancel(context.Background())
	qDone := make(chan struct{})
	go func() {
		defer close(qDone)
		_, _ = a.ai.mgr.Broker().RequestQuestion(qCtx, ai.PendingQuestion{
			SessionID: sess.ID,
			Header:    "Confirm",
			Question:  "Proceed?",
		})
	}()
	t.Cleanup(func() {
		qCancel()
		<-qDone
	})
	qDeadline := time.Now().Add(2 * time.Second)
	for len(a.ai.mgr.AllPendingQuestions()) == 0 && time.Now().Before(qDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(a.ai.mgr.AllPendingQuestions()) == 0 {
		t.Fatal("timed out waiting for pending question")
	}
	q := a.ai.mgr.AllPendingQuestions()[0]
	if !a.ai.mgr.SnoozeQuestion(sess.ID, q.ID, time.Time{}) {
		t.Fatal("expected SnoozeQuestion to succeed")
	}
	if n := a.blockingRequestsForSession(sess.ID); n == 0 {
		t.Fatalf("snoozed question MUST still count as blocking, got %d", n)
	}
}

func TestPlanALiveBlockedQueuedTaskHidesVerifyButtonsAndCanCancel(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()
	now := time.Now()

	// Create a dirty editor buffer in root so dirty-buffer banner would appear if un-gated.
	dirtyFile := filepath.Join(root, "queued_dirty.go")
	if err := os.WriteFile(dirtyFile, []byte("package main\nvar x = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.openFileTab(dirtyFile)
	if tab := a.tabs[filepath.Clean(dirtyFile)]; tab != nil && tab.doc != nil {
		tab.doc.Buffer.Edit(editor.Edit{Start: 0, End: tab.doc.Buffer.Len(), Text: "package main\nvar x = 2\n"})
	} else {
		t.Fatal("expected dirty file tab opened")
	}

	holderID := ai.NewTargetID()
	queuedID := ai.NewTargetID()
	sched := ai.GlobalHub().Scheduler()
	if granted, _ := sched.AcquireOrQueue(root, holderID); !granted {
		t.Fatal("expected holder to acquire live lock")
	}
	if granted, pos := sched.AcquireOrQueueEntry(root, ai.LiveWriteEntry{
		TargetID: queuedID,
		Prompt:   "edit while queued",
	}); granted || pos != 1 {
		t.Fatalf("expected queued at #1, got granted=%v pos=%d", granted, pos)
	}
	t.Cleanup(func() {
		sched.CancelQueued(root, queuedID)
		sched.Release(root, holderID)
		ai.GlobalHub().RemoveTarget(queuedID)
	})

	queuedSpec := &ai.TargetSpec{
		TargetID:        queuedID,
		RunID:           ai.NewRunID(),
		Version:         1,
		RepoCanonicalID: git.CanonicalPath(root),
		RepoName:        filepath.Base(root),
		Workdir:         git.CanonicalPath(root),
		Title:           "排队中的 Live 写入",
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecQueued,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	ai.GlobalHub().UpsertTarget(queuedSpec)

	a.openAgentReviewTab(queuedID, false)
	tt.Frame()
	texts := tt.Texts()

	// Queued Live target MUST hide BOTH '保存后验证' and '基于临时快照验证' and '运行验证'!
	for _, forbidden := range []string{"保存后验证", "基于临时快照验证", "运行验证"} {
		if hasTextContaining(texts, forbidden) {
			t.Fatalf("queued Live task MUST hide %q; texts=%v", forbidden, texts)
		}
	}
	if !hasTextContaining(texts, "取消排队") {
		t.Fatalf("queued Live task MUST show '取消排队' button; texts=%v", texts)
	}

	// Clicking '取消排队' cancels queue entry and marks ExecCanceled in Hub!
	if err := tt.Click("取消排队"); err != nil {
		t.Fatalf("click '取消排队': %v", err)
	}
	tt.Frame()

	if q := sched.Queue(root); len(q) != 0 {
		t.Fatalf("expected queued target removed from FIFO scheduler after cancel, got %v", q)
	}
	updated := ai.GlobalHub().Target(queuedID)
	if updated == nil || updated.ExecState != ai.ExecCanceled {
		t.Fatalf("expected ExecCanceled in Hub after cancel, got %+v", updated)
	}

	// Also verify distinct terminal labels in Agents drawer (失败 / 已取消 / 已中断).
	failedSpec := queuedSpec.Clone()
	failedSpec.TargetID = ai.NewTargetID()
	failedSpec.Title = "失败任务"
	failedSpec.ExecState = ai.ExecFailed
	interruptedSpec := queuedSpec.Clone()
	interruptedSpec.TargetID = ai.NewTargetID()
	interruptedSpec.Title = "中断任务"
	interruptedSpec.ExecState = ai.ExecInterrupted
	ai.GlobalHub().UpsertTarget(failedSpec)
	ai.GlobalHub().UpsertTarget(interruptedSpec)
	t.Cleanup(func() {
		ai.GlobalHub().RemoveTarget(failedSpec.TargetID)
		ai.GlobalHub().RemoveTarget(interruptedSpec.TargetID)
	})
	a.focusSidebar(sidebarAgents)
	tt.Frame()
	drawerTexts := tt.Texts()
	for _, want := range []string{"失败", "已取消", "已中断"} {
		if !hasTextContaining(drawerTexts, want) {
			t.Fatalf("expected distinct terminal label %q in Agents drawer; texts=%v", want, drawerTexts)
		}
	}
}

func TestPlanAReadOnlyPreviewRaceFreeAndPreservesNormalOpenDocWritable(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()
	mainGo := filepath.Join(root, "main.go")
	if err := os.WriteFile(mainGo, []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Open main.go as a normal writable workspace document.
	a.openFileTab(mainGo)
	cleanMain := filepath.Clean(mainGo)
	origTab := a.tabs[cleanMain]
	if origTab == nil || origTab.doc == nil {
		t.Fatal("expected normal workspace tab for main.go")
	}
	if origTab.doc.ExternalReadOnly {
		t.Fatal("expected normal workspace tab ExternalReadOnly == false initially")
	}

	// Concurrently poll Engine.BufferVersionsInDir & DirtyFilesInDir from background goroutines
	// while repeatedly calling openWorktreeReadOnlyFile on the UI thread (must be 100% race-free!).
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = a.eng.BufferVersionsInDir(root)
					_ = a.eng.DirtyFilesInDir(root)
				}
			}
		}()
	}

	for i := 0; i < 40; i++ {
		a.openWorktreeReadOnlyFile(mainGo)
	}
	close(stop)
	wg.Wait()

	previewKey := reviewReadOnlyURIPrefix + cleanMain
	previewTab := a.tabs[previewKey]
	if previewTab == nil || previewTab.doc == nil {
		t.Fatalf("expected detached preview tab keyed by %q", previewKey)
	}
	if !previewTab.doc.ExternalReadOnly {
		t.Fatal("expected preview tab ExternalReadOnly == true")
	}
	if origTab.doc.ExternalReadOnly {
		t.Fatal("openWorktreeReadOnlyFile MUST NOT mutate already-open workspace document to ExternalReadOnly")
	}
	if origTab.doc == previewTab.doc {
		t.Fatal("preview tab MUST use a detached *engine.Document, never aliasing the workspace document")
	}

	// Render a full frame with the read-only preview tab active.
	tt.Frame()
	if a.activeAbs != previewKey {
		t.Fatalf("expected activeAbs=%q, got %q", previewKey, a.activeAbs)
	}
}

func TestPlanAHubSubscriptionTriggersPostUIAndShowsCrossWindowAttention(t *testing.T) {
	a, tt := newPlanATestApp(t)
	a.sidebarWidth = 248
	a.showSidebar = true
	a.sidebarTab = sidebarFiles

	var postUICount atomic.Int32
	a.setTestPostUIHook(func(fn func()) {
		postUICount.Add(1)
		if fn != nil {
			fn()
		}
	})
	t.Cleanup(func() { a.setTestPostUIHook(nil) })

	// 1. Hub.UpsertTarget MUST invoke postUI hook (> 0 times) so Hub changes actually trigger redraws!
	otherRepo := t.TempDir()
	otherWinID := "other-window-attention-test"
	a.appHub().RegisterWindow(otherWinID, otherRepo)
	t.Cleanup(func() { a.appHub().UnregisterWindow(otherWinID) })

	otherSpec := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "sess-other-win-attn",
		RepoCanonicalID: otherRepo,
		RepoName:        "billing-svc",
		Workdir:         otherRepo,
		Title:           "跨窗口待审批任务",
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	a.appHub().UpsertTarget(otherSpec)
	t.Cleanup(func() { a.appHub().RemoveTarget(otherSpec.TargetID) })

	if got := postUICount.Load(); got == 0 {
		t.Fatalf("expected Hub.UpsertTarget to invoke postUI hook > 0 times, got %d", got)
	}

	// 2. Publish cross-window attention -> triggers postUI, surfaces pending pill in topbar,
	// and classifies target as '待审批' in Agents drawer!
	beforeAttn := postUICount.Load()
	a.appHub().PublishWindowAttention(ai.WindowAttention{
		WindowID:         otherWinID,
		PendingApprovals: 1,
		BlockedSessions: map[string]string{
			otherSpec.SessionID: "approval",
		},
	})
	if postUICount.Load() <= beforeAttn {
		t.Fatalf("expected PublishWindowAttention to trigger postUI redraw")
	}

	// Topbar pill MUST appear when sidebarFiles is active.
	tt.Frame()
	if _, ok := tt.Find("1 待处理"); !ok {
		t.Fatalf("expected cross-window pending pill '1 待处理' in topbar; texts=%v", tt.Texts())
	}

	// Refined Quiet Topbar Rule: even when sidebarTab == sidebarAgents, if gitLogMax is true
	// (hiding the drawer), the topbar pending pill MUST still appear!
	a.sidebarTab = sidebarAgents
	a.gitLogMax = true
	tt.Frame()
	if _, ok := tt.Find("1 待处理"); !ok {
		t.Fatalf("expected pending pill when Agents drawer is occluded by gitLogMax; texts=%v", tt.Texts())
	}

	// When Agents drawer is actually visible, topbar pill hides and the cross-window task
	// appears under '待处理' with '待审批' status!
	a.focusSidebar(sidebarAgents)
	tt.Frame()
	if _, ok := tt.Find("1 待处理"); ok {
		t.Fatalf("expected pending pill hidden when Agents drawer is visible")
	}
	items := a.collectAgentTaskItems()
	foundCrossWin := false
	for _, it := range items {
		if it.targetID == otherSpec.TargetID {
			foundCrossWin = true
			if it.group != agentGroupPending || it.statusWord != "待审批" {
				t.Fatalf("expected cross-window blocked target in agentGroupPending with '待审批', got group=%d status=%q", it.group, it.statusWord)
			}
		}
	}
	if !foundCrossWin {
		t.Fatalf("expected cross-window target %s in collectAgentTaskItems", otherSpec.TargetID)
	}
}

func TestPlanAPromoteQueuedToWorktreeAtomicAllocatesFreshSessionAndClearsStaleState(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()
	baseSHA := initTempGitRepoAt(t, root)
	canonRoot := git.CanonicalPath(root)
	sched := a.appHub().Scheduler()

	// Part A: Atomic PromoteQueued rejects a target that was ALREADY handed off as holder!
	holderID := ai.NewTargetID()
	targetAID := ai.NewTargetID()
	targetBID := ai.NewTargetID()

	if granted, _ := sched.AcquireOrQueueEntry(canonRoot, ai.LiveWriteEntry{TargetID: holderID}); !granted {
		t.Fatal("expected holder to acquire live lock")
	}
	if granted, pos := sched.AcquireOrQueueEntry(canonRoot, ai.LiveWriteEntry{
		TargetID:  targetAID,
		SessionID: "live-sess-a",
		Prompt:    "fix race",
	}); granted || pos != 1 {
		t.Fatalf("expected targetA queued #1, got granted=%v pos=%d", granted, pos)
	}
	if granted, pos := sched.AcquireOrQueueEntry(canonRoot, ai.LiveWriteEntry{
		TargetID:  targetBID,
		SessionID: "live-sess-b",
		Prompt:    "refactor auth",
	}); granted || pos != 2 {
		t.Fatalf("expected targetB queued #2, got granted=%v pos=%d", granted, pos)
	}
	t.Cleanup(func() {
		sched.CancelQueued(canonRoot, targetBID)
		sched.CancelQueued(canonRoot, targetAID)
		sched.Release(canonRoot, targetAID)
		sched.Release(canonRoot, holderID)
		a.appHub().RemoveTarget(targetAID)
		a.appHub().RemoveTarget(targetBID)
	})

	specA := &ai.TargetSpec{
		TargetID:        targetAID,
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "live-sess-a",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(canonRoot),
		Workdir:         canonRoot,
		Title:           "Target A",
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecQueued,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		BaseCommitSHA:   baseSHA,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	specB := &ai.TargetSpec{
		TargetID:        targetBID,
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "live-sess-b",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(canonRoot),
		Workdir:         canonRoot,
		Title:           "Target B",
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecQueued,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		BaseCommitSHA:   baseSHA,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	a.appHub().UpsertTarget(specA)
	a.appHub().UpsertTarget(specB)

	// Simulate concurrent handoff: holder finishes and hands lock directly to targetA.
	next, ok := sched.CompleteAndTakeNext(canonRoot, holderID)
	if !ok || next == nil || next.TargetID != targetAID {
		t.Fatalf("expected atomic handoff to targetA, got next=%+v ok=%v", next, ok)
	}

	// Now attempting to promote targetA MUST abort cleanly because it already became holder!
	a.openAgentReviewTab(targetAID, false)
	rtA := a.activeAgentReviewTab()
	a.promoteQueuedLiveReviewTab(rtA, specA)
	if rtA.targetID != targetAID {
		t.Fatalf("already-handed-off targetA MUST NOT be promoted to worktree; rtA.targetID=%q", rtA.targetID)
	}
	if curA := a.appHub().Target(targetAID); curA == nil || curA.ExecState == ai.ExecCanceled {
		t.Fatalf("already-handed-off targetA must NOT be canceled by rejected promotion: %+v", curA)
	}

	// Part B: targetB IS still queued (#1 now) -> valid promotion allocates fresh TargetID, RunID,
	// fresh bound ai.Session, creates real worktree, cancels old targetB, and clears stale tab state!
	a.openAgentReviewTab(targetBID, false)
	rtB := a.activeAgentReviewTab()
	rtB.diffLoadSeq = 7
	rtB.diffLoaded = true
	rtB.diffFiles = []git.FileStatus{{RelPath: "stale.go", Code: "M"}}
	rtB.lastReport = &gotools.TestReport{Passed: 1}
	rtB.selectedDiff = &git.FileDiffResult{RelPath: "stale.go"}

	a.promoteQueuedLiveReviewTab(rtB, specB)
	tt.Frame()

	if rtB.targetID == targetBID || rtB.runID == specB.RunID || rtB.sessionID == specB.SessionID || rtB.sessionID == "" {
		t.Fatalf("expected fresh TargetID/RunID/SessionID on promoted tab, got %+v", rtB)
	}
	if rtB.diffLoadSeq <= 7 || rtB.diffLoaded || len(rtB.diffFiles) != 0 || rtB.lastReport != nil || rtB.selectedDiff != nil {
		t.Fatalf("expected stale diff/report fields cleared on promoted tab, got seq=%d loaded=%v files=%v rep=%v sel=%v",
			rtB.diffLoadSeq, rtB.diffLoaded, rtB.diffFiles, rtB.lastReport, rtB.selectedDiff)
	}

	oldB := a.appHub().Target(targetBID)
	if oldB == nil || oldB.ExecState != ai.ExecCanceled {
		t.Fatalf("expected old queued targetB marked ExecCanceled in Hub, got %+v", oldB)
	}
	promotedB := a.appHub().Target(rtB.targetID)
	t.Cleanup(func() {
		if promotedB != nil && promotedB.Workdir != "" {
			_ = git.NewRepo(root).RemoveWorktree(context.Background(), promotedB.Workdir, true)
		}
		a.appHub().RemoveTarget(rtB.targetID)
	})
	if promotedB == nil || promotedB.Location != ai.LocationWorktree || promotedB.BaseCommitSHA != baseSHA || promotedB.DerivedFrom != targetBID {
		t.Fatalf("unexpected promoted TargetSpec: %+v", promotedB)
	}
	if _, err := os.Stat(filepath.Join(promotedB.Workdir, ".git")); err != nil {
		t.Fatalf("expected real git worktree created on disk at %s: %v", promotedB.Workdir, err)
	}
	snapSess, _, _, foundSess := a.ai.mgr.SnapshotSession(promotedB.SessionID)
	if !foundSess {
		t.Fatalf("expected fresh ai.Session %q registered in ai.Manager", promotedB.SessionID)
	}
	if snapSess.TargetID != promotedB.TargetID || !git.SamePath(snapSess.BoundWorkdir, promotedB.Workdir) || !git.SamePath(snapSess.BoundRepoRoot, promotedB.RepoCanonicalID) {
		t.Fatalf("fresh promoted session not bound properly: %+v", snapSess)
	}
}

type planAR2StubBackend struct {
	id     string
	calls  atomic.Int32
	onTurn func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error
}

func (b *planAR2StubBackend) ID() string                           { return b.id }
func (b *planAR2StubBackend) Name() string                         { return b.id }
func (b *planAR2StubBackend) Kind() ai.BackendKind                 { return ai.BackendOpenAICompat }
func (b *planAR2StubBackend) Capabilities() ai.BackendCapabilities { return ai.BackendCapabilities{} }
func (b *planAR2StubBackend) RunTurn(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	b.calls.Add(1)
	if b.onTurn != nil {
		return b.onTurn(ctx, req, emit)
	}
	emit(ai.Event{Kind: ai.EventTextDelta, Text: "done"})
	emit(ai.Event{Kind: ai.EventDone})
	return nil
}

// 1. A1: Ignored files warning & drift block, scan incomplete block, other-window
// worktree ownership block, and post-CAS takeover/drift abort without touching disk.
func TestPlanAR2DeleteBlocksNewIgnoredFileAndOtherWindowWorktreeAndPostCASTakeover(t *testing.T) {
	a, tt := newPlanATestApp(t)
	repoRoot := a.eng.RootDir()
	baseSHA := initTempGitRepoAt(t, repoRoot)
	if err := os.WriteFile(filepath.Join(repoRoot, ".gitignore"), []byte("*.local\nignored_dir/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, repoRoot, "add", ".gitignore")
	mustRunGitInDir(t, repoRoot, "commit", "-m", "add gitignore")
	baseSHA = git.NewRepo(repoRoot).Status(context.Background()).HeadSHA

	wtDir := filepath.Join(t.TempDir(), "wt-r2-a1")
	createdWT, err := git.NewRepo(repoRoot).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "agent/r2-a1",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(repoRoot).RemoveWorktree(context.Background(), createdWT, true)
	})
	gitDir, instID, _, err := ai.StampWorktreeInstanceID(createdWT, repoRoot)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	// Create 1 initial ignored file before opening the delete modal.
	preIgnored := filepath.Join(createdWT, "pre.local")
	if err := os.WriteFile(preIgnored, []byte("initial-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	spec := &ai.TargetSpec{
		TargetID:           ai.NewTargetID(),
		RunID:              ai.NewRunID(),
		Version:            1,
		RepoCanonicalID:    git.CanonicalPath(repoRoot),
		RepoName:           filepath.Base(repoRoot),
		Workdir:            createdWT,
		WorktreeGitDir:     gitDir,
		WorktreeInstanceID: instID,
		Title:              "R2 Safe Delete WT",
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		Branch:             "agent/r2-a1",
		BaseCommitSHA:      baseSHA,
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}
	hub := a.appHub()
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatalf("UpsertTargetCASRun: %v", err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	// Part 1: Ignored file warning + post-modal new/modified ignored file drift.
	a.openDeleteWorktreeModal(spec.TargetID)
	tt.Frame()
	if !a.agents.deleteModalOpen {
		t.Fatal("expected delete modal open")
	}
	if a.agents.deleteConfirm.IgnoredCount != 1 || a.agents.deleteConfirm.IgnoredDigest == "" {
		t.Fatalf("expected IgnoredCount=1 and non-empty IgnoredDigest, got %+v", a.agents.deleteConfirm)
	}
	if !hasTextContaining(tt.Texts(), "包含 1 个被 Git 忽略的本地文件，删除工作树将一并移除") {
		t.Fatalf("expected ignored file warning in delete modal; texts=%v", tt.Texts())
	}

	// Add a brand-new ignored file AFTER opening the delete modal -> MUST abort!
	newIgnored := filepath.Join(createdWT, "secret.local")
	if err := os.WriteFile(newIgnored, []byte("precious-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("确认删除工作树"); err != nil {
		t.Fatalf("click confirm delete: %v", err)
	}
	tt.Frame()
	if !a.agents.deleteModalOpen {
		t.Fatal("delete modal must remain open when new ignored file drifts confirmation")
	}
	if a.agents.deleteConfirm.IgnoredCount != 2 {
		t.Fatalf("expected refreshed IgnoredCount=2, got %d", a.agents.deleteConfirm.IgnoredCount)
	}
	if data, rErr := os.ReadFile(newIgnored); rErr != nil || string(data) != "precious-v1" {
		t.Fatalf("new ignored file must survive aborted delete, err=%v data=%q", rErr, string(data))
	}

	// Modify content of existing ignored file without changing count -> digest mismatch MUST abort!
	if err := os.WriteFile(newIgnored, []byte("precious-v2-changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The new error text grows the dialog. Let its transition settle first:
	// until then the clip still hides the buttons.
	tt.Advance(theme.DurDialogIn + 50*time.Millisecond)
	if err := tt.Click("确认删除工作树"); err != nil {
		t.Fatalf("click confirm delete after ignored content change: %v", err)
	}
	tt.Frame()
	if !a.agents.deleteModalOpen || !strings.Contains(a.agents.deleteErr, "工作树内容或状态在确认后已变化") {
		t.Fatalf("expected ignored content drift abort, open=%v err=%q", a.agents.deleteModalOpen, a.agents.deleteErr)
	}
	if _, err := os.Stat(createdWT); err != nil {
		t.Fatalf("worktree must survive ignored content drift: %v", err)
	}

	// ScanIncomplete MUST hide confirm button and block direct confirmDeleteAgentWorktree!
	a.agents.deleteConfirm.ScanIncomplete = true
	tt.Frame()
	if hasTextContaining(tt.Texts(), "确认删除工作树") {
		t.Fatalf("ScanIncomplete modal must hide confirm button; texts=%v", tt.Texts())
	}
	if !hasTextContaining(tt.Texts(), "工作树文件扫描不完整，禁止删除") {
		t.Fatalf("ScanIncomplete modal must show incomplete scan warning; texts=%v", tt.Texts())
	}
	a.confirmDeleteAgentWorktree()
	if _, err := os.Stat(createdWT); err != nil {
		t.Fatalf("ScanIncomplete must abort delete without touching disk: %v", err)
	}
	a.agents.deleteModalOpen = false

	// Part 2: Another window opens spec.Workdir directly -> EffectiveDeleteAccess blocks deletion!
	otherWTWin := "win-other-owns-wt"
	hub.RegisterWindow(otherWTWin, createdWT)
	a.openDeleteWorktreeModal(spec.TargetID)
	if a.agents.deleteModalOpen {
		t.Fatal("openDeleteWorktreeModal MUST refuse when another window owns spec.Workdir")
	}
	hub.UnregisterWindow(otherWTWin)

	// Part 3: Post-CAS takeover (TestEdgePostDeleteCAS) -> another window claims worktree
	// during CleanupPending notification -> MUST finalize CleanupFailed WITHOUT touching disk!
	_ = os.Remove(preIgnored)
	_ = os.Remove(newIgnored)

	a.openDeleteWorktreeModal(spec.TargetID)
	tt.Frame()
	if !a.agents.deleteModalOpen || a.agents.deleteConfirm.IgnoredCount != 0 {
		t.Fatalf("expected clean modal before post-CAS test, open=%v confirm=%+v", a.agents.deleteModalOpen, a.agents.deleteConfirm)
	}

	hijackWin := "win-post-cas-hijack"
	var hijacked atomic.Bool
	unsub := hub.Subscribe(func() {
		if hijacked.Load() {
			return
		}
		if cur := hub.Target(spec.TargetID); cur != nil && cur.CleanupState == ai.CleanupPending {
			if hijacked.CompareAndSwap(false, true) {
				hub.RegisterWindow(hijackWin, createdWT)
			}
		}
	})
	t.Cleanup(func() {
		unsub()
		hub.UnregisterWindow(hijackWin)
	})

	if err := tt.Click("确认删除工作树"); err != nil {
		t.Fatalf("click confirm delete for post-CAS takeover: %v", err)
	}
	tt.Frame()

	if !hijacked.Load() {
		t.Fatal("expected Hub listener to fire on CleanupPending transition")
	}
	if _, err := os.Stat(createdWT); err != nil {
		t.Fatalf("worktree MUST survive post-CAS ownership takeover untouched on disk: %v", err)
	}
	after := hub.Target(spec.TargetID)
	if after == nil || after.CleanupState != ai.CleanupFailed || after.CleanupErr == "" {
		t.Fatalf("expected CleanupFailed after post-CAS takeover, got %+v", after)
	}
}

// 2. A3: Foreign repo owner blocks creating Live write & Worktree tasks, and
// PermReadOnly enforces ForceReadOnly=true + ModeAsk + ApprovalReadOnly.
func TestPlanAR2CreateLiveTaskBlockedWhenForeignWindowOwnsRepo(t *testing.T) {
	a, _ := newPlanATestApp(t)
	hub := a.appHub()

	foreignRepo := t.TempDir()
	initTempGitRepoAt(t, foreignRepo)
	canonForeign := git.CanonicalPath(foreignRepo)

	foreignWin := "foreign-repo-owner-win"
	hub.RegisterWindow(foreignWin, canonForeign)
	t.Cleanup(func() { hub.UnregisterWindow(foreignWin) })

	// 1. Live write task against foreign-owned repo MUST be refused before touching Hub or Scheduler.
	a.openNewAgentTaskModal()
	a.agents.newTaskRepo = canonForeign
	a.agents.newTaskPrompt = "modify foreign repo"
	a.agents.newTaskLocation = ai.LocationLive
	a.agents.newTaskPerm = ai.PermRequireApproval
	a.submitNewAgentTask()

	if !a.agents.newTaskModalOpen {
		t.Fatal("modal must stay open when foreign owner blocks task creation")
	}
	if !strings.Contains(a.agents.newTaskErr, "该仓库已由其他窗口管理") {
		t.Fatalf("expected foreign-owner error message, got %q", a.agents.newTaskErr)
	}
	if len(hub.Targets()) != 0 {
		t.Fatalf("blocked write task must not create Hub TargetSpec, got %+v", hub.Targets())
	}
	if holder := hub.Scheduler().Holder(canonForeign); holder != "" || len(hub.Scheduler().Queue(canonForeign)) != 0 {
		t.Fatalf("blocked write task must not touch LiveWriteScheduler: holder=%q queue=%v", holder, hub.Scheduler().Queue(canonForeign))
	}

	// 2. Worktree task against foreign-owned repo MUST ALSO be refused.
	a.agents.newTaskErr = ""
	a.agents.newTaskLocation = ai.LocationWorktree
	a.agents.newTaskPerm = ai.PermRequireApproval
	a.submitNewAgentTask()
	if !strings.Contains(a.agents.newTaskErr, "该仓库已由其他窗口管理") || len(hub.Targets()) != 0 {
		t.Fatalf("blocked worktree task failed: err=%q targets=%v", a.agents.newTaskErr, hub.Targets())
	}

	// 3. PermReadOnly on owned repo MUST set ForceReadOnly=true, ModeAsk, ApprovalReadOnly.
	// Use a controllable stub backend and wait for both SessionExitChan and the
	// async Hub completion worker before t.TempDir() cleanup runs (P1-4).
	const roStubID = "stub-r2-ro"
	a.ai.mgr.RegisterBackend(&planAR2StubBackend{
		id: roStubID,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	})
	a.cfg.AI.DefaultBackend = roStubID

	workerDone := make(chan struct{}, 8)
	a.setTestPostUIHook(func(fn func()) {
		select {
		case workerDone <- struct{}{}:
		default:
		}
	})
	t.Cleanup(func() { a.setTestPostUIHook(nil) })

	ownedRepo := a.eng.RootDir()
	initTempGitRepoAt(t, ownedRepo)
	a.openNewAgentTaskModal()
	a.agents.newTaskRepo = ownedRepo
	a.agents.newTaskPrompt = "inspect architecture"
	a.agents.newTaskLocation = ai.LocationLive
	a.agents.newTaskPerm = ai.PermReadOnly
	a.submitNewAgentTask()

	if a.agents.newTaskModalOpen || a.agents.newTaskErr != "" {
		t.Fatalf("expected read-only task creation to succeed, open=%v err=%q", a.agents.newTaskModalOpen, a.agents.newTaskErr)
	}
	targets := hub.Targets()
	if len(targets) != 1 {
		t.Fatalf("expected 1 target for read-only task, got %d", len(targets))
	}
	roTargetID := targets[0].TargetID
	roSessID := targets[0].SessionID
	t.Cleanup(func() {
		a.cancelAgentOp("live:" + roTargetID)
		a.ai.mgr.Cancel(roSessID)
		<-a.ai.mgr.SessionExitChan(roSessID)
		dl := time.Now().Add(5 * time.Second)
		for time.Now().Before(dl) {
			if cur := hub.Target(roTargetID); cur == nil || cur.ExecState.IsTerminal() {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		a.ai.mgr.Close()
		hub.RemoveTarget(roTargetID)
	})

	snap, _, _, ok := a.ai.mgr.SnapshotSession(roSessID)
	if !ok {
		t.Fatalf("expected session %q in ai.Manager", roSessID)
	}
	if !snap.ForceReadOnly || snap.Mode != ai.ModeAsk || snap.Approval != ai.ApprovalReadOnly {
		t.Fatalf("PermReadOnly must enforce ForceReadOnly=true, ModeAsk, ApprovalReadOnly; got ForceReadOnly=%v Mode=%q Approval=%q",
			snap.ForceReadOnly, snap.Mode, snap.Approval)
	}

	// Wait for the spawned read-only task goroutine (backend turn + Hub persistence
	// + postUI) to exit completely so TempDir cleanup never races with Hub writes.
	select {
	case <-workerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for read-only live task worker to finish")
	}
	<-a.ai.mgr.SessionExitChan(roSessID)
	if cur := hub.Target(roTargetID); cur == nil || !cur.ExecState.IsTerminal() {
		t.Fatalf("expected read-only live target terminal after worker exit, got %+v", cur)
	}
}

// 3. A5: Live verification invalidates immediately on dirty buffer edit, save/refresh,
// and worktree verification marks VerifyStale if main repo base HEAD advances mid-run.
func TestPlanAR2VerifyInvalidatesOnDirtySaveRefreshAndBaseHeadAdvance(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r2a5\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"mathx", "slowpkg"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	addPath := filepath.Join(root, "mathx", "add.go")
	if err := os.WriteFile(addPath, []byte("package mathx\nfunc Add(a, b int) int { return a + b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mathx", "add_test.go"), []byte("package mathx\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(1,2) != 3 { t.Fatal() } }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(t.TempDir(), "base_marker.flag")
	continuePath := filepath.Join(t.TempDir(), "base_continue.flag")
	slowTestSrc := `package slowpkg
import (
	"os"
	"testing"
	"time"
)
func TestWaitBase(t *testing.T) {
	if m := os.Getenv("GODE_R2_BASE_MARKER"); m != "" {
		_ = os.WriteFile(m, []byte("started"), 0o600)
	}
	if c := os.Getenv("GODE_R2_BASE_CONTINUE"); c != "" {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(c); err == nil {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("timed out waiting for continue signal")
	}
}
`
	if err := os.WriteFile(filepath.Join(root, "slowpkg", "slow_test.go"), []byte(slowTestSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, root, "init", "-b", "main")
	mustRunGitInDir(t, root, "config", "user.name", "Gode Test")
	mustRunGitInDir(t, root, "config", "user.email", "test@gode.local")
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init module")
	baseSHA1 := git.NewRepo(root).Status(context.Background()).HeadSHA

	waitVerifyDone := func(rt *agentReviewTab, targetID string) *ai.TargetSpec {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			drainUI()
			cur := a.appHub().Target(targetID)
			if cur != nil && cur.VerifyState != ai.VerifyVerifying && (rt == nil || !rt.verifying) {
				drainUI()
				return cur
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for verification on %s", targetID)
		return nil
	}

	// Part 1 (TestRound2AfterPass): Pass -> dirty edit -> NEVER show '磁盘已验证' alongside '保存后验证' ->
	// re-verify -> external disk save + Refresh -> invalidates to VerifyStale!
	liveSpec := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		RepoCanonicalID: git.CanonicalPath(root),
		RepoName:        filepath.Base(root),
		Workdir:         git.CanonicalPath(root),
		Title:           "Live Verify Invalidation",
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		Branch:          "main",
		BaseCommitSHA:   baseSHA1,
		HeadCommitSHA:   baseSHA1,
		VerifyCmd:       "go test ./mathx",
		VerifyState:     ai.VerifyUnverified,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	if err := a.appHub().UpsertTargetCASRun(liveSpec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.appHub().RemoveTarget(liveSpec.TargetID) })

	a.openAgentReviewTab(liveSpec.TargetID, false)
	rtLive := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rtLive, liveSpec)
	afterPass := waitVerifyDone(rtLive, liveSpec.TargetID)
	drainUI()
	if afterPass.VerifyState != ai.VerifyPassed || !afterPass.IsDiskVerified(baseSHA1) {
		t.Fatalf("expected initial live verify pass, got %+v", afterPass)
	}
	tt.Frame()
	if !hasTextContaining(tt.Texts(), "磁盘已验证") {
		t.Fatalf("expected '磁盘已验证' after clean pass; texts=%v", tt.Texts())
	}

	// Edit buffer after pass -> render frame -> MUST NOT show '磁盘已验证' alongside '保存后验证'!
	a.openFileTab(addPath)
	tab := a.tabs[filepath.Clean(addPath)]
	if tab == nil || tab.doc == nil {
		t.Fatal("expected add.go tab opened")
	}
	tab.doc.Buffer.Edit(editor.Edit{Start: 0, End: tab.doc.Buffer.Len(), Text: "package mathx\nfunc Add(a, b int) int { return a + b + 0 }\n"})
	a.activateAgentReviewTab(rtLive.key)
	tt.Frame()

	dirtyTexts := tt.Texts()
	if !hasTextContaining(dirtyTexts, "保存后验证") {
		t.Fatalf("expected '保存后验证' when buffer is dirty; texts=%v", dirtyTexts)
	}
	if hasTextContaining(dirtyTexts, "磁盘已验证") {
		t.Fatalf("'磁盘已验证' and '保存后验证' MUST NEVER appear on the same frame! texts=%v", dirtyTexts)
	}
	if cur := a.appHub().Target(liveSpec.TargetID); cur == nil || cur.VerifyState != ai.VerifyStale || cur.LastVerifySnapshot != nil {
		t.Fatalf("expected Hub target invalidated to VerifyStale on dirty edit, got %+v", cur)
	}

	// Save & re-verify -> passes again!
	a.saveDirtyAndVerifyLiveTarget(rtLive, a.appHub().Target(liveSpec.TargetID), []engineDirtyInfo{{abs: addPath, rel: "mathx/add.go"}})
	afterRepass := waitVerifyDone(rtLive, liveSpec.TargetID)
	drainUI()
	if afterRepass.VerifyState != ai.VerifyPassed {
		t.Fatalf("expected re-verify pass after save, got %+v", afterRepass)
	}

	// Mutate file on disk directly & refresh -> MUST invalidate VerifyPassed!
	if err := os.WriteFile(addPath, []byte("package mathx\nfunc Add(a, b int) int { return b + a }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.refreshAgentReviewContext(rtLive)
	tt.Frame()
	if cur := a.appHub().Target(liveSpec.TargetID); cur == nil || cur.VerifyState != ai.VerifyStale || cur.LastVerifySnapshot != nil {
		t.Fatalf("expected refresh after disk edit to invalidate VerifyPassed to VerifyStale, got %+v", cur)
	}
	if hasTextContaining(tt.Texts(), "磁盘已验证") {
		t.Fatalf("stale disk edit after refresh must not show '磁盘已验证'; texts=%v", tt.Texts())
	}

	// Part 2 (TestRound2BaseWhileRunning): Main repo HEAD advances while worktree verify runs -> VerifyStale!
	wtDir := filepath.Join(t.TempDir(), "wt-r2-base-advance")
	createdWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "agent/r2-base-advance",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true)
	})
	wtGitDir, wtInstID, _, stampErr := ai.StampWorktreeInstanceID(createdWT, root)
	if stampErr != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", stampErr)
	}

	t.Setenv("GODE_R2_BASE_MARKER", markerPath)
	t.Setenv("GODE_R2_BASE_CONTINUE", continuePath)
	_ = os.Remove(markerPath)
	_ = os.Remove(continuePath)

	wtSpec := &ai.TargetSpec{
		TargetID:           ai.NewTargetID(),
		RunID:              ai.NewRunID(),
		Version:            1,
		RepoCanonicalID:    git.CanonicalPath(root),
		RepoName:           filepath.Base(root),
		Workdir:            createdWT,
		WorktreeGitDir:     wtGitDir,
		WorktreeInstanceID: wtInstID,
		Title:              "WT Base Advance Verify",
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		Branch:             "agent/r2-base-advance",
		BaseCommitSHA:      baseSHA1,
		HeadCommitSHA:      baseSHA1,
		VerifyCmd:          "go test ./slowpkg",
		VerifyState:        ai.VerifyUnverified,
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}
	if err := a.appHub().UpsertTargetCASRun(wtSpec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.appHub().RemoveTarget(wtSpec.TargetID) })

	a.openAgentReviewTab(wtSpec.TargetID, false)
	rtWT := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rtWT, wtSpec)

	startDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(startDeadline) {
		if _, err := os.Stat(markerPath); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("timed out waiting for slowpkg test to start: %v", err)
	}

	// Advance main repo HEAD while worktree tests are running!
	if err := os.WriteFile(filepath.Join(root, "main_advanced.txt"), []byte("new base commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, root, "add", "main_advanced.txt")
	mustRunGitInDir(t, root, "commit", "-m", "advance main base")
	baseSHA2 := git.NewRepo(root).Status(context.Background()).HeadSHA
	if baseSHA2 == "" || baseSHA2 == baseSHA1 {
		t.Fatalf("expected main repo HEAD to advance: %q -> %q", baseSHA1, baseSHA2)
	}

	// Release worktree test so it passes exit code 0!
	if err := os.WriteFile(continuePath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	afterWT := waitVerifyDone(rtWT, wtSpec.TargetID)
	drainUI()

	if afterWT.VerifyState != ai.VerifyStale || afterWT.LastVerifySnapshot != nil {
		t.Fatalf("advancing main base HEAD mid-verify MUST mark VerifyStale with nil snapshot, got %+v", afterWT)
	}
	if rtWT.repoBaseSHA != baseSHA2 {
		t.Fatalf("expected rtWT.repoBaseSHA updated to new base %q, got %q", baseSHA2, rtWT.repoBaseSHA)
	}
	if !strings.Contains(rtWT.actionErr, "主仓基线已前移") {
		t.Fatalf("expected base-advance error reason, got %q", rtWT.actionErr)
	}
}

// 4. B3: Normal FIFO handoff routes woken LiveWriteEntry to its owning window,
// and CancelQueuedAtomic rolls back queue position on Hub persist failure.
func TestPlanAR2NormalFIFOHandoffRoutesToOwningWindowAndCancelRollbackOnPersistErr(t *testing.T) {
	persistDir := t.TempDir()
	sharedHub := ai.NewHub(persistDir)
	t.Cleanup(ai.SetGlobalHubForTest(sharedHub))

	winA, _ := newRailTestApp(t)
	repoDir := winA.eng.RootDir()
	initTempGitRepoAt(t, repoDir)
	canonRepo := git.CanonicalPath(repoDir)

	engB, err := engine.New(repoDir, "test")
	if err != nil {
		t.Fatal(err)
	}
	winB := NewApp(engB, "", filepath.Join(t.TempDir(), "settings.json"))
	t.Cleanup(func() {
		winB.stopAllTimers()
		winB.closePlugins()
		winB.ai.mgr.Close()
		winB.cleanupPerAppCaches()
		engB.Close()
	})
	winA.ai.delegationHub = sharedHub
	winB.ai.delegationHub = sharedHub

	var ranOnA, ranOnB atomic.Int32
	winADoneCh := make(chan struct{})
	winAStartedCh := make(chan struct{})
	winBDoneCh := make(chan struct{})

	backendA := &planAR2StubBackend{
		id: "stub-r2-fifo",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			ranOnA.Add(1)
			select {
			case <-winAStartedCh:
			default:
				close(winAStartedCh)
			}
			<-winADoneCh
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	backendB := &planAR2StubBackend{
		id: "stub-r2-fifo",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			ranOnB.Add(1)
			emit(ai.Event{Kind: ai.EventDone})
			select {
			case <-winBDoneCh:
			default:
				close(winBDoneCh)
			}
			return nil
		},
	}
	winA.ai.mgr.RegisterBackend(backendA)
	winB.ai.mgr.RegisterBackend(backendB)

	prevHook := findWindowAppByIDHook
	findWindowAppByIDHook = func(winID string) *App {
		switch winID {
		case winA.windowID():
			return winA
		case winB.windowID():
			return winB
		default:
			return nil
		}
	}
	t.Cleanup(func() { findWindowAppByIDHook = prevHook })

	sessA := ai.NewDraftSession(canonRepo, "stub-r2-fifo", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sessA.BoundRepoRoot = canonRepo
	sessA.BoundWorkdir = canonRepo
	winA.ai.mgr.PutSession(sessA)

	// Session B lives ONLY in winB's ai.Manager!
	sessB := ai.NewDraftSession(canonRepo, "stub-r2-fifo", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sessB.BoundRepoRoot = canonRepo
	sessB.BoundWorkdir = canonRepo
	winB.ai.mgr.PutSession(sessB)

	now := time.Now()
	specA := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       sessA.ID,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         canonRepo,
		Title:           "WinA Live Holder",
		Provider:        "stub-r2-fifo",
		Location:        ai.LocationLive,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	specB := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       sessB.ID,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         canonRepo,
		Title:           "WinB Queued Waiter",
		Provider:        "stub-r2-fifo",
		Location:        ai.LocationLive,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecQueued,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := sharedHub.UpsertTargetCASRun(specA, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := sharedHub.UpsertTargetCASRun(specB, "", 0); err != nil {
		t.Fatal(err)
	}

	sched := sharedHub.Scheduler()
	if granted, _ := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID:      specA.TargetID,
		RunID:         specA.RunID,
		SessionID:     sessA.ID,
		Prompt:        "run A",
		OwnerWindowID: winA.windowID(),
	}); !granted {
		t.Fatal("expected specA to hold live write lock")
	}
	if granted, pos := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID:      specB.TargetID,
		RunID:         specB.RunID,
		SessionID:     sessB.ID,
		Prompt:        "run B on winB",
		OwnerWindowID: winB.windowID(),
	}); granted || pos != 1 {
		t.Fatalf("expected specB queued at #1, got granted=%v pos=%d", granted, pos)
	}

	// Start holder on winA, wait until running, then complete normally -> MUST wake specB on winB!
	winA.launchLiveTargetAsync(specA, sessA, "stub-r2-fifo", "run A", true)
	select {
	case <-winAStartedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for winA turn to start")
	}
	close(winADoneCh)

	select {
	case <-winBDoneCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("normal FIFO handoff did NOT route woken entry to winB! ranOnA=%d ranOnB=%d specB=%+v",
			ranOnA.Load(), ranOnB.Load(), sharedHub.Target(specB.TargetID))
	}
	if ranOnA.Load() != 1 || ranOnB.Load() != 1 {
		t.Fatalf("expected 1 run on winA and 1 run on winB, got A=%d B=%d", ranOnA.Load(), ranOnB.Load())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		curB := sharedHub.Target(specB.TargetID)
		if curB != nil && curB.ExecState == ai.ExecCompleted {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if curB := sharedHub.Target(specB.TargetID); curB == nil || curB.ExecState != ai.ExecCompleted {
		t.Fatalf("expected specB ExecCompleted after winB run, got %+v", curB)
	}

	// Part 2 (TestEdgeLosingCancel): CancelQueuedAtomic rolls back exact queue order on persist error!
	cancelDir := git.CanonicalPath(t.TempDir())
	holderID := ai.NewTargetID()
	w1ID := ai.NewTargetID()
	w2ID := ai.NewTargetID()
	if granted, _ := sched.AcquireOrQueueEntry(cancelDir, ai.LiveWriteEntry{TargetID: holderID}); !granted {
		t.Fatal("expected holder acquired")
	}
	_, _ = sched.AcquireOrQueueEntry(cancelDir, ai.LiveWriteEntry{TargetID: w1ID, Prompt: "w1"})
	_, _ = sched.AcquireOrQueueEntry(cancelDir, ai.LiveWriteEntry{TargetID: w2ID, Prompt: "w2"})
	t.Cleanup(func() {
		sched.CancelQueued(cancelDir, w1ID)
		sched.CancelQueued(cancelDir, w2ID)
		sched.Release(cancelDir, holderID)
	})

	specW1 := &ai.TargetSpec{
		TargetID:        w1ID,
		RunID:           ai.NewRunID(),
		Version:         1,
		RepoCanonicalID: cancelDir,
		RepoName:        filepath.Base(cancelDir),
		Workdir:         cancelDir,
		Title:           "Waiter 1",
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecQueued,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := sharedHub.UpsertTargetCASRun(specW1, "", 0); err != nil {
		t.Fatal(err)
	}
	winA.openAgentReviewTab(w1ID, false)
	rtW1 := winA.activeAgentReviewTab()

	// Force Hub persistence failure by replacing targets.json with a directory.
	targetsFile := filepath.Join(persistDir, "targets.json")
	if err := os.Remove(targetsFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(targetsFile, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(targetsFile) })

	winA.cancelQueuedLiveTarget(rtW1, specW1)
	if rtW1.actionErr == "" {
		t.Fatal("expected cancelQueuedLiveTarget to surface persist error")
	}
	gotQ := sched.Queue(cancelDir)
	if len(gotQ) != 2 || gotQ[0] != w1ID || gotQ[1] != w2ID {
		t.Fatalf("CancelQueuedAtomic MUST restore w1 at exact index 0 on persist error; got queue=%v", gotQ)
	}
	if curW1 := sharedHub.Target(w1ID); curW1 == nil || curW1.ExecState != ai.ExecQueued {
		t.Fatalf("expected w1 to remain ExecQueued after persist rollback, got %+v", curW1)
	}
}

// 5. B4: Stale review tab refuses save+verify on rotated RunID, guarantees
// verifying flag cleanup on mid-run RunID replacement, preserves -mod=readonly,
// and rejects unsupported flags like -exec.
func TestPlanAR2StaleReviewTabRefusesVerifyOnNewRunIDAndPreservesModReadonly(t *testing.T) {
	a, _ := newPlanATestApp(t)
	root := a.eng.RootDir()

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r2b4\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "mathx"), 0o755); err != nil {
		t.Fatal(err)
	}
	addPath := filepath.Join(root, "mathx", "add.go")
	origDiskSrc := "package mathx\nfunc Add(a, b int) int { return a + b }\n"
	if err := os.WriteFile(addPath, []byte(origDiskSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mathx", "add_test.go"), []byte("package mathx\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(1,2) != 3 { t.Fatal() } }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, root, "init", "-b", "main")
	mustRunGitInDir(t, root, "config", "user.name", "Gode Test")
	mustRunGitInDir(t, root, "config", "user.email", "test@gode.local")
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init b4 module")
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	// Part 1 (TestEdgeTabRunReplacement): Tab bound to run1 MUST refuse Save&Verify after run2 replacement!
	run1 := ai.NewRunID()
	spec := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           run1,
		Version:         1,
		RepoCanonicalID: git.CanonicalPath(root),
		RepoName:        filepath.Base(root),
		Workdir:         git.CanonicalPath(root),
		Title:           "B4 RunID Guard",
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		Branch:          "main",
		BaseCommitSHA:   baseSHA,
		HeadCommitSHA:   baseSHA,
		VerifyCmd:       "go test -mod=readonly ./mathx",
		VerifyState:     ai.VerifyUnverified,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	hub := a.appHub()
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	a.openAgentReviewTab(spec.TargetID, false)
	rt := a.activeAgentReviewTab()
	if rt.runID != run1 {
		t.Fatalf("expected tab bound to %q, got %q", run1, rt.runID)
	}

	// Open dirty buffer in mathx/add.go.
	a.openFileTab(addPath)
	tab := a.tabs[filepath.Clean(addPath)]
	tab.doc.Buffer.Edit(editor.Edit{Start: 0, End: tab.doc.Buffer.Len(), Text: "package mathx\nfunc Add(a, b int) int { return 999 }\n"})

	// Rotate Hub target RunID to run2 while tab still points at run1!
	run2 := ai.NewRunID()
	rotated := hub.Target(spec.TargetID)
	prevRotVer := rotated.Version
	rotated.RunID = run2
	rotated.Version = prevRotVer + 1
	if err := hub.ReplaceTargetRun(rotated, run1, prevRotVer); err != nil {
		t.Fatalf("ReplaceTargetRun: %v", err)
	}

	// Attempt Save & Verify on stale tab -> MUST abort BEFORE saving buffer or starting tests!
	a.saveDirtyAndVerifyLiveTarget(rt, rotated, []engineDirtyInfo{{abs: addPath, rel: "mathx/add.go"}})
	if !strings.Contains(rt.actionErr, "旧运行") {
		t.Fatalf("expected stale-run refusal error, got %q", rt.actionErr)
	}
	if !tab.doc.Buffer.Modified() {
		t.Fatal("stale review tab MUST NOT save dirty editor buffer before aborting")
	}
	if diskBytes, err := os.ReadFile(addPath); err != nil || string(diskBytes) != origDiskSrc {
		t.Fatalf("disk file must remain untouched by stale tab save+verify, got %q err=%v", string(diskBytes), err)
	}
	if cur := hub.Target(spec.TargetID); cur == nil || cur.VerifyState != ai.VerifyUnverified || rt.verifying {
		t.Fatalf("stale tab must not start verification: cur=%+v verifying=%v", cur, rt.verifying)
	}

	// Also refuse direct runAgentDiskVerifyAsync on stale tab.
	rt.actionErr = ""
	a.runAgentDiskVerifyAsync(rt, rotated)
	if !strings.Contains(rt.actionErr, "旧运行") || rt.verifying {
		t.Fatalf("direct verify on stale tab must abort immediately, err=%q verifying=%v", rt.actionErr, rt.verifying)
	}

	// Part 2: Re-bind tab to run2, restore clean buffer, run verification with -mod=readonly preserved!
	tab.doc.Buffer.Edit(editor.Edit{Start: 0, End: tab.doc.Buffer.Len(), Text: origDiskSrc})
	if err := a.eng.SaveFile(context.Background(), addPath); err != nil {
		t.Fatal(err)
	}
	rt.runID = run2
	rt.actionErr = ""
	a.runAgentDiskVerifyAsync(rt, hub.Target(spec.TargetID))

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		drainUI()
		cur := hub.Target(spec.TargetID)
		if cur != nil && cur.VerifyState != ai.VerifyVerifying && !rt.verifying {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	afterPass := hub.Target(spec.TargetID)
	if afterPass == nil || afterPass.VerifyState != ai.VerifyPassed || !afterPass.IsDiskVerified(baseSHA) {
		t.Fatalf("expected -mod=readonly verification to pass, got %+v", afterPass)
	}
	if afterPass.VerifyCmd != "go test -mod=readonly ./mathx" {
		t.Fatalf("VerifyCmd must preserve user's configured command, got %q", afterPass.VerifyCmd)
	}
	if afterPass.LastVerifySnapshot == nil || afterPass.LastVerifySnapshot.VerificationCommand != "go test -mod=readonly ./mathx" {
		t.Fatalf("snapshot VerificationCommand mismatch: %+v", afterPass.LastVerifySnapshot)
	}
	if rt.lastReport == nil || !strings.Contains(rt.lastReport.EffectiveCommand, "-mod=readonly") {
		t.Fatalf("expected EffectiveCommand to include -mod=readonly, got %+v", rt.lastReport)
	}

	// Unsupported flag (-exec=sh) MUST be refused synchronously before entering VerifyVerifying!
	badSpec := afterPass.Clone()
	badSpec.VerifyCmd = "go test -exec=sh ./mathx"
	badSpec.VerifyState = ai.VerifyUnverified
	badSpec.LastVerifySnapshot = nil
	badSpec.Version = afterPass.Version + 1
	if err := hub.UpsertTargetCASRun(badSpec, run2, afterPass.Version); err != nil {
		t.Fatal(err)
	}
	rt.actionErr = ""
	a.runAgentDiskVerifyAsync(rt, badSpec)
	if rt.actionErr == "" || rt.verifying {
		t.Fatalf("expected -exec=sh to be refused synchronously, err=%q verifying=%v", rt.actionErr, rt.verifying)
	}
	if cur := hub.Target(spec.TargetID); cur == nil || cur.VerifyState != ai.VerifyUnverified {
		t.Fatalf("rejected command must not enter VerifyVerifying, got %+v", cur)
	}
}

// 6. B5: Review tab lists and diffs ALL 4 change sources (committed + staged +
// unstaged + untracked), combines staged+unstaged on the same file, and renders
// explicit loading/error states instead of falsely showing "no changes".
func TestPlanAR2CommittedAndMixedStagedUnstagedDiffShownInReviewTab(t *testing.T) {
	a, tt := newPlanATestApp(t)
	repoRoot := a.eng.RootDir()
	initTempGitRepoAt(t, repoRoot)

	mixedInit := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\nline9\nline10\n"
	if err := os.WriteFile(filepath.Join(repoRoot, "mixed.go"), []byte(mixedInit), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, repoRoot, "add", "mixed.go")
	mustRunGitInDir(t, repoRoot, "commit", "-m", "add mixed.go")
	baseSHA := git.NewRepo(repoRoot).Status(context.Background()).HeadSHA

	wtDir := filepath.Join(t.TempDir(), "wt-r2-b5")
	createdWT, err := git.NewRepo(repoRoot).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "agent/r2-b5",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(repoRoot).RemoveWorktree(context.Background(), createdWT, true)
	})

	// 1. Committed-only change in worktree.
	if err := os.WriteFile(filepath.Join(createdWT, "committed.go"), []byte("package main\nvar committedMarker = \"from_commit\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, createdWT, "add", "committed.go")
	mustRunGitInDir(t, createdWT, "commit", "-m", "add committed.go in worktree")

	// 2. Mixed staged + unstaged changes on the SAME file (mixed.go).
	stagedBody := "staged_change\nline2\nline3\nline4\nline5\nline6\nline7\nline8\nline9\nline10\n"
	if err := os.WriteFile(filepath.Join(createdWT, "mixed.go"), []byte(stagedBody), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, createdWT, "add", "mixed.go")
	mixedBody := "staged_change\nline2\nline3\nline4\nline5\nline6\nline7\nline8\nline9\nunstaged_change\n"
	if err := os.WriteFile(filepath.Join(createdWT, "mixed.go"), []byte(mixedBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Untracked file in worktree.
	if err := os.WriteFile(filepath.Join(createdWT, "untracked.go"), []byte("package main\nvar untrackedMarker = \"brand_new\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	spec := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		RepoCanonicalID: git.CanonicalPath(repoRoot),
		RepoName:        filepath.Base(repoRoot),
		Workdir:         createdWT,
		Title:           "B5 Complete Diff Review",
		Location:        ai.LocationWorktree,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		Branch:          "agent/r2-b5",
		BaseCommitSHA:   baseSHA,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	if err := a.appHub().UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.appHub().RemoveTarget(spec.TargetID) })

	a.openAgentReviewTab(spec.TargetID, false)
	rt := a.activeAgentReviewTab()
	if rt == nil {
		t.Fatal("expected active review tab")
	}

	foundFiles := map[string]bool{}
	for _, f := range rt.diffFiles {
		foundFiles[f.RelPath] = true
	}
	for _, want := range []string{"committed.go", "mixed.go", "untracked.go"} {
		if !foundFiles[want] {
			t.Fatalf("expected %q in rt.diffFiles, got %+v", want, rt.diffFiles)
		}
	}

	hunksContain := func(res *git.FileDiffResult, sub string) bool {
		if res == nil {
			return false
		}
		for _, h := range res.Hunks {
			for _, l := range h.RightLines {
				if strings.Contains(l.Text, sub) {
					return true
				}
			}
			for _, l := range h.LeftLines {
				if strings.Contains(l.Text, sub) {
					return true
				}
			}
		}
		return false
	}

	a.loadAgentReviewSelectedFileDiff(rt, "committed.go")
	if !hunksContain(rt.selectedDiff, "from_commit") {
		t.Fatalf("expected committed.go diff to include committed content, got %+v", rt.selectedDiff)
	}

	a.loadAgentReviewSelectedFileDiff(rt, "mixed.go")
	if !hunksContain(rt.selectedDiff, "staged_change") || !hunksContain(rt.selectedDiff, "unstaged_change") {
		t.Fatalf("expected mixed.go cumulative diff to contain BOTH staged and unstaged changes, got %+v", rt.selectedDiff)
	}

	a.loadAgentReviewSelectedFileDiff(rt, "untracked.go")
	if !hunksContain(rt.selectedDiff, "brand_new") {
		t.Fatalf("expected untracked.go diff to contain added content, got %+v", rt.selectedDiff)
	}

	// Verify loading and error UI states NEVER display "当前无未合并的文件变更".
	rt.diffFiles = nil
	if cur := a.appHub().Target(spec.TargetID); cur != nil {
		cur.TouchedFiles = nil
		cur.Version++
		_ = a.appHub().UpsertTargetCASRun(cur, cur.RunID, cur.Version-1)
	}
	rt.diffLoaded = false
	rt.diffLoading = true
	rt.diffErr = ""
	tt.Frame()
	loadingTexts := tt.Texts()
	if !hasTextContaining(loadingTexts, "正在加载变更差异…") || hasTextContaining(loadingTexts, "当前无未合并的文件变更") {
		t.Fatalf("loading state must show '正在加载变更差异…' and never empty state; texts=%v", loadingTexts)
	}

	rt.diffLoading = false
	rt.diffLoaded = true
	rt.diffErr = "git diff failed"
	tt.Frame()
	errTexts := tt.Texts()
	if !hasTextContaining(errTexts, "git diff failed") || !hasTextContaining(errTexts, "重试") || hasTextContaining(errTexts, "当前无未合并的文件变更") {
		t.Fatalf("error state must show error + Retry and never empty state; texts=%v", errTexts)
	}
}

// 7. B8: Snoozed-only question keeps quiet muted topbar entry when Agents drawer
// is hidden, and cross-window question_snoozed preserves '待回答' + BlockedSessionRepos.
func TestPlanAR2SnoozedOnlyQuestionKeepsQuietTopbarEntryAndPreservesCrossWindowKind(t *testing.T) {
	a, tt := newPlanATestApp(t)
	a.sidebarWidth = 248
	a.showSidebar = true
	a.sidebarTab = sidebarFiles

	sess := a.ensureActiveAISession()
	if sess == nil {
		t.Fatal("expected active AI session")
	}

	qCtx, qCancel := context.WithCancel(context.Background())
	qDone := make(chan struct{})
	go func() {
		defer close(qDone)
		_, _ = a.ai.mgr.Broker().RequestQuestion(qCtx, ai.PendingQuestion{
			SessionID: sess.ID,
			Header:    "Deploy",
			Question:  "Proceed with canary?",
		})
	}()
	t.Cleanup(func() {
		qCancel()
		<-qDone
	})

	deadline := time.Now().Add(2 * time.Second)
	for len(a.ai.mgr.AllPendingQuestions()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(a.ai.mgr.AllPendingQuestions()) == 0 {
		t.Fatal("timed out waiting for pending question")
	}

	// Active question shows warm "1 待处理" pill while Files drawer is shown.
	tt.Frame()
	if _, ok := tt.Find("1 待处理"); !ok {
		t.Fatalf("expected '1 待处理' pill for active question; texts=%v", tt.Texts())
	}

	// Snooze the only pending question while staying in Files drawer -> quiet muted "1 已延后" pill appears!
	q := a.ai.mgr.AllPendingQuestions()[0]
	if !a.ai.mgr.SnoozeQuestion(sess.ID, q.ID, time.Time{}) {
		t.Fatal("expected SnoozeQuestion to succeed")
	}
	tt.Frame()
	if _, ok := tt.Find("1 待处理"); ok {
		t.Fatalf("snoozed-only question should not show urgent '1 待处理' pill; texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("1 已延后"); !ok {
		t.Fatalf("snoozed-only question MUST keep quiet muted '1 已延后' topbar entry; texts=%v", tt.Texts())
	}

	// Clicking the quiet snoozed pill opens Agents drawer and hides the topbar pill (Quiet Topbar Rule).
	if err := tt.Click("1 已延后"); err != nil {
		t.Fatalf("click '1 已延后' pill: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	tt.Frame()
	if !a.showSidebar || a.sidebarTab != sidebarAgents {
		t.Fatalf("expected clicking '1 已延后' to focus sidebarAgents, got tab=%d show=%v", a.sidebarTab, a.showSidebar)
	}
	if _, ok := tt.Find("1 已延后"); ok {
		t.Fatalf("topbar snoozed pill must hide when Agents drawer is open; texts=%v", tt.Texts())
	}

	// Cross-window question_snoozed preserves '待回答' (NEVER '待审批') and uses BlockedSessionRepos!
	repoA := t.TempDir()
	repoB := t.TempDir()
	otherWin := "win-cross-snoozed-q"
	a.appHub().RegisterWindowRoots(otherWin, []string{repoA, repoB})
	t.Cleanup(func() { a.appHub().UnregisterWindow(otherWin) })

	a.appHub().PublishWindowAttention(ai.WindowAttention{
		WindowID:         otherWin,
		SnoozedQuestions: 1,
		BlockedSessions: map[string]string{
			"sess-cw-snoozed-q": "question_snoozed",
		},
		BlockedSessionRepos: map[string]string{
			"sess-cw-snoozed-q": repoB,
		},
	})

	urgentN, snoozedN, _ := a.agentPendingSummary()
	if urgentN != 0 || snoozedN != 2 {
		t.Fatalf("expected urgent=0 snoozed=2 (1 local + 1 cross-window), got urgent=%d snoozed=%d", urgentN, snoozedN)
	}

	items := a.collectAgentTaskItems()
	foundCW := false
	for _, it := range items {
		if it.sessionID == "sess-cw-snoozed-q" {
			foundCW = true
			if it.group != agentGroupSnoozed || it.statusWord != "待回答" || it.dotKind != "dim" {
				t.Fatalf("cross-window question_snoozed misclassified: group=%d status=%q dot=%q", it.group, it.statusWord, it.dotKind)
			}
			if !git.SamePath(it.repoRoot, repoB) {
				t.Fatalf("cross-window fallback must use BlockedSessionRepos (%q), got %q", repoB, it.repoRoot)
			}
		}
	}
	if !foundCW {
		t.Fatalf("expected cross-window snoozed question in collectAgentTaskItems; items=%+v", items)
	}
}

// =============================================================================
// Round 3 Regression Tests (P0-1, P0-2, P0-3, P0-4, P0-5, P1-1, P1-2, NB-2)
// =============================================================================

// R3-1 (P0-1): Recreating a worktree at the same path on another branch
// (separate-checkout) marks AvailIdentityMismatch, preserves original spec.Branch,
// and blocks deletion without touching disk. Also verifies launchWorktreeTargetAsync
// stamps WorktreeInstanceID, OriginBaseCommitSHA, BoundWorktreeInstanceID, and BoundWorktreeBranch.
func TestPlanAR3RecreatedWorktreeBlocksDeleteAndPreservesOriginalBranch(t *testing.T) {
	a, _ := newPlanATestApp(t)
	repoRoot := a.eng.RootDir()
	baseSHA := initTempGitRepoAt(t, repoRoot)
	canonRepo := git.CanonicalPath(repoRoot)
	hub := a.appHub()

	wtPath := filepath.Join(t.TempDir(), "wt-r3-recreate")
	createdWT, err := git.NewRepo(repoRoot).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent-test",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(repoRoot).RemoveWorktree(context.Background(), createdWT, true)
	})

	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, repoRoot)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}
	if instID == "" || branch != "agent-test" {
		t.Fatalf("unexpected stamp result: gitDir=%q instID=%q branch=%q", gitDir, instID, branch)
	}

	now := time.Now()
	spec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		RepoCanonicalID:     canonRepo,
		RepoName:            filepath.Base(canonRepo),
		Workdir:             createdWT,
		WorktreeGitDir:      gitDir,
		WorktreeInstanceID:  instID,
		Title:               "Recreated WT Guard",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              "agent-test",
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       baseSHA,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatalf("UpsertTargetCASRun: %v", err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	// Remove original worktree and recreate a brand-new worktree at the EXACT same
	// path on a different branch ("separate-checkout")!
	mustRunGitInDir(t, repoRoot, "worktree", "remove", "--force", createdWT)
	mustRunGitInDir(t, repoRoot, "worktree", "add", "-b", "separate-checkout", createdWT, "HEAD")
	precious := filepath.Join(createdWT, "separate_data.txt")
	if err := os.WriteFile(precious, []byte("do-not-delete"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Opening delete modal MUST fail closed, mark AvailIdentityMismatch, and NEVER mutate spec.Branch!
	a.openDeleteWorktreeModal(spec.TargetID)
	if a.agents.deleteModalOpen {
		t.Fatal("openDeleteWorktreeModal MUST NOT open for a recreated/replaced worktree")
	}
	after := hub.Target(spec.TargetID)
	if after == nil || after.Availability != ai.AvailIdentityMismatch {
		t.Fatalf("expected Availability=AvailIdentityMismatch, got %+v", after)
	}
	if after.Branch != "agent-test" {
		t.Fatalf("openDeleteWorktreeModal MUST NOT mutate spec.Branch from 'agent-test' to %q", after.Branch)
	}

	// Direct confirmDeleteAgentWorktree must also refuse and preserve disk!
	a.agents.deleteTargetID = spec.TargetID
	a.agents.deleteConfirm = ai.NewDeleteWorktreeConfirmation(after, true)
	a.confirmDeleteAgentWorktree()
	if data, rErr := os.ReadFile(precious); rErr != nil || string(data) != "do-not-delete" {
		t.Fatalf("recreated worktree content must survive blocked deletion, err=%v data=%q", rErr, string(data))
	}

	// Part 2: Verify launchWorktreeTargetAsync stamps WorktreeInstanceID, OriginBaseCommitSHA,
	// BoundWorktreeInstanceID, and BoundWorktreeBranch on both Hub TargetSpec and ai.Session!
	wtLaunchDir := filepath.Join(t.TempDir(), "wt-r3-launch-stamp")
	sess := ai.NewDraftSession(canonRepo, "stub-r3-stamp", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	a.ai.mgr.PutSession(sess)
	launchSpec := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       sess.ID,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         wtLaunchDir,
		Branch:          "agent/r3-launch-stamp",
		Title:           "Launch Stamp Check",
		Provider:        "stub-r3-stamp",
		Location:        ai.LocationWorktree,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecStarting,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	if err := hub.UpsertTargetCASRun(launchSpec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		hub.RemoveTarget(launchSpec.TargetID)
		_ = git.NewRepo(repoRoot).RemoveWorktree(context.Background(), wtLaunchDir, true)
	})

	a.launchWorktreeTargetAsync(launchSpec, sess, "stub-r3-stamp", "", canonRepo, "agent/r3-launch-stamp", wtLaunchDir)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cur := hub.Target(launchSpec.TargetID); cur != nil && cur.ExecState == ai.ExecCompleted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	gotLaunched := hub.Target(launchSpec.TargetID)
	if gotLaunched == nil || gotLaunched.ExecState != ai.ExecCompleted {
		t.Fatalf("expected launched worktree target ExecCompleted, got %+v", gotLaunched)
	}
	if gotLaunched.WorktreeGitDir == "" || gotLaunched.WorktreeInstanceID == "" || gotLaunched.OriginBaseCommitSHA != baseSHA || gotLaunched.Branch != "agent/r3-launch-stamp" {
		t.Fatalf("launchWorktreeTargetAsync missing stamped identity/origin metadata: %+v", gotLaunched)
	}
	snapSess, _, _, ok := a.ai.mgr.SnapshotSession(sess.ID)
	if !ok {
		t.Fatalf("expected session %q in manager", sess.ID)
	}
	if !snapSess.BoundIsWorktree || snapSess.BoundWorktreeGitDir == "" || snapSess.BoundWorktreeInstanceID != gotLaunched.WorktreeInstanceID || snapSess.BoundWorktreeBranch != "agent/r3-launch-stamp" {
		t.Fatalf("session missing stamped worktree binding: %+v", snapSess)
	}
}

// R3-2 (P0-2 + P0-4): Review verification checks BOTH RepoCanonicalID and Workdir
// ownership (EffectiveDeleteAccess), enforces CanVerifyWithRuntime (blocking requests /
// running session), and fails closed BEFORE running `go test` when a worktree was moved
// and replaced by a plain Go module.
func TestPlanAR3VerifyBlocksMovedWorktreeAndForeignWorktreeOwner(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()
	hub := a.appHub()

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	ranMarker := filepath.Join(t.TempDir(), "verify_ran.flag")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r3verify\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	testSrc := fmt.Sprintf(`package pkg
import (
	"os"
	"testing"
)
func TestMarkRan(t *testing.T) {
	_ = os.WriteFile(%q, []byte("ran"), 0o600)
}
`, ranMarker)
	if err := os.WriteFile(filepath.Join(root, "pkg", "p_test.go"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	baseSHA := initTempGitRepoAt(t, root)
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "add go pkg")
	baseSHA = git.NewRepo(root).Status(context.Background()).HeadSHA

	wtPath := filepath.Join(t.TempDir(), "wt-r3-moved")
	createdWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r3-moved",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true)
		_ = os.RemoveAll(createdWT)
	})
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	sess := a.ensureActiveAISession()
	now := time.Now()
	spec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		SessionID:           sess.ID,
		RepoCanonicalID:     git.CanonicalPath(root),
		RepoName:            filepath.Base(root),
		Workdir:             createdWT,
		WorktreeGitDir:      gitDir,
		WorktreeInstanceID:  instID,
		Title:               "R3 Verify Identity & Ownership",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              branch,
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       baseSHA,
		VerifyCmd:           "go test ./pkg",
		VerifyState:         ai.VerifyUnverified,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	// A. Foreign window owns spec.Workdir directly (TestThirdVerifyOtherOwner) -> MUST refuse verify!
	foreignWin := "win-foreign-wt-owner"
	hub.RegisterWindow(foreignWin, createdWT)
	t.Cleanup(func() { hub.UnregisterWindow(foreignWin) })

	a.openAgentReviewTab(spec.TargetID, false)
	rt := a.activeAgentReviewTab()
	tt.Frame()
	if rt.access != ai.AccessReadOnlyPreview {
		t.Fatalf("expected AccessReadOnlyPreview when foreign window owns workdir, got %q", rt.access)
	}
	if hasTextContaining(tt.Texts(), "运行验证") {
		t.Fatalf("Verify button must be hidden when foreign window owns workdir; texts=%v", tt.Texts())
	}
	a.runAgentDiskVerifyAsync(rt, spec)
	if rt.verifying || rt.actionErr == "" {
		t.Fatalf("runAgentDiskVerifyAsync must refuse synchronously for foreign workdir owner: verifying=%v err=%q", rt.verifying, rt.actionErr)
	}
	if _, statErr := os.Stat(ranMarker); !os.IsNotExist(statErr) {
		t.Fatalf("go test MUST NOT run when foreign window owns workdir")
	}
	hub.UnregisterWindow(foreignWin)

	// B. P0-4 CanVerifyWithRuntime: blocking approval/question on session MUST block verification!
	qCtx, qCancel := context.WithCancel(context.Background())
	qDone := make(chan struct{})
	go func() {
		defer close(qDone)
		_, _ = a.ai.mgr.Broker().RequestQuestion(qCtx, ai.PendingQuestion{
			SessionID: sess.ID,
			Header:    "Block Verify",
			Question:  "Approve first?",
		})
	}()
	qDeadline := time.Now().Add(2 * time.Second)
	for a.blockingRequestsForSession(sess.ID) == 0 && time.Now().Before(qDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if a.blockingRequestsForSession(sess.ID) == 0 {
		qCancel()
		<-qDone
		t.Fatal("timed out waiting for blocking question")
	}
	rt.actionErr = ""
	tt.Frame()
	if hasTextContaining(tt.Texts(), "运行验证") {
		qCancel()
		<-qDone
		t.Fatalf("Verify button must hide while session has blocking requests; texts=%v", tt.Texts())
	}
	a.runAgentDiskVerifyAsync(rt, hub.Target(spec.TargetID))
	if rt.verifying || rt.actionErr == "" {
		qCancel()
		<-qDone
		t.Fatalf("runAgentDiskVerifyAsync must refuse while session has blocking requests: verifying=%v err=%q", rt.verifying, rt.actionErr)
	}
	qCancel()
	<-qDone
	qClearDeadline := time.Now().Add(2 * time.Second)
	for a.blockingRequestsForSession(sess.ID) > 0 && time.Now().Before(qClearDeadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// C. Moved worktree replaced by a plain non-git Go module (TestThirdVerifyMovedWT) ->
	// MUST fail closed with AvailIdentityMismatch WITHOUT running go test!
	mustRunGitInDir(t, root, "worktree", "remove", "--force", createdWT)
	if err := os.MkdirAll(filepath.Join(createdWT, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(createdWT, "go.mod"), []byte("module example.com/fakeplain\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(createdWT, "pkg", "p_test.go"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	rt.actionErr = ""
	a.runAgentDiskVerifyAsync(rt, hub.Target(spec.TargetID))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		drainUI()
		cur := hub.Target(spec.TargetID)
		if cur != nil && cur.VerifyState != ai.VerifyVerifying && !rt.verifying {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if _, statErr := os.Stat(ranMarker); !os.IsNotExist(statErr) {
		t.Fatal("go test MUST NOT execute on a moved/replaced plain Go module directory")
	}
	afterMoved := hub.Target(spec.TargetID)
	if afterMoved == nil || afterMoved.Availability != ai.AvailIdentityMismatch || afterMoved.VerifyState != ai.VerifyStale || afterMoved.LastVerifySnapshot != nil || afterMoved.ActiveVerifyOpID != "" {
		t.Fatalf("expected AvailIdentityMismatch + VerifyStale + cleared ActiveVerifyOpID, got %+v", afterMoved)
	}
	if rt.actionErr == "" {
		t.Fatal("expected rt.actionErr explaining worktree identity failure")
	}
}

// R3-3 (P0-3): FIFO wake re-validates window ownership (rejecting lost owner with
// ExecInterrupted and advancing to next valid owner) AND long cancel drain returning
// ErrTurnStillStopping marks ExecStopping and keeps the Live write lock held until
// SessionExitChan unblocks before marking ExecCanceled and waking the next waiter.
func TestPlanAR3FIFOWakeRejectsLostOwnerAndLongCancelDrainHoldsWriteLock(t *testing.T) {
	persistDir := t.TempDir()
	sharedHub := ai.NewHub(persistDir)
	t.Cleanup(ai.SetGlobalHubForTest(sharedHub))

	winA, _ := newRailTestApp(t)
	repoDir := winA.eng.RootDir()
	initTempGitRepoAt(t, repoDir)
	canonRepo := git.CanonicalPath(repoDir)

	engB, err := engine.New(repoDir, "test")
	if err != nil {
		t.Fatal(err)
	}
	winB := NewApp(engB, "", filepath.Join(t.TempDir(), "settings.json"))
	t.Cleanup(func() {
		winB.stopAllTimers()
		winB.closePlugins()
		winB.ai.mgr.Close()
		winB.cleanupPerAppCaches()
		engB.Close()
	})
	winA.ai.delegationHub = sharedHub
	winB.ai.delegationHub = sharedHub

	prevHook := findWindowAppByIDHook
	findWindowAppByIDHook = func(winID string) *App {
		switch winID {
		case winA.windowID():
			return winA
		case winB.windowID():
			return winB
		default:
			return nil
		}
	}
	t.Cleanup(func() { findWindowAppByIDHook = prevHook })

	// Part 1 (TestThirdWakeAfterOwnerChange): winA owns canonRepo initially; task1 runs on winA,
	// task2 (winA) and task3 (winB) queue behind it. While task1 runs, winB becomes owner of canonRepo.
	// When task1 completes, task2 MUST NOT run on winA (marked ExecInterrupted) and task3 runs on winB!
	sharedHub.RegisterWindow(winA.windowID(), canonRepo)
	t.Cleanup(func() {
		sharedHub.UnregisterWindow(winA.windowID())
		sharedHub.UnregisterWindow(winB.windowID())
	})

	task1Started := make(chan struct{})
	task1Release := make(chan struct{})
	task3Done := make(chan struct{})
	var ranTask2OnA, ranTask3OnB atomic.Int32

	winA.ai.mgr.RegisterBackend(&planAR2StubBackend{
		id: "stub-r3-owner",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if strings.Contains(req.Prompt, "task2") {
				ranTask2OnA.Add(1)
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			}
			select {
			case <-task1Started:
			default:
				close(task1Started)
			}
			<-task1Release
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	})
	winB.ai.mgr.RegisterBackend(&planAR2StubBackend{
		id: "stub-r3-owner",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			ranTask3OnB.Add(1)
			emit(ai.Event{Kind: ai.EventDone})
			select {
			case <-task3Done:
			default:
				close(task3Done)
			}
			return nil
		},
	})

	sess1 := ai.NewDraftSession(canonRepo, "stub-r3-owner", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sess1.BoundRepoRoot, sess1.BoundWorkdir = canonRepo, canonRepo
	winA.ai.mgr.PutSession(sess1)

	sess2 := ai.NewDraftSession(canonRepo, "stub-r3-owner", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sess2.BoundRepoRoot, sess2.BoundWorkdir = canonRepo, canonRepo
	winA.ai.mgr.PutSession(sess2)

	sess3 := ai.NewDraftSession(canonRepo, "stub-r3-owner", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sess3.BoundRepoRoot, sess3.BoundWorkdir = canonRepo, canonRepo
	winB.ai.mgr.PutSession(sess3)

	mkLiveSpec := func(sessID, title string, state ai.ExecutionState, provider, dir string) *ai.TargetSpec {
		now := time.Now()
		return &ai.TargetSpec{
			TargetID:        ai.NewTargetID(),
			RunID:           ai.NewRunID(),
			Version:         1,
			SessionID:       sessID,
			RepoCanonicalID: dir,
			RepoName:        filepath.Base(dir),
			Workdir:         dir,
			Title:           title,
			Provider:        provider,
			Location:        ai.LocationLive,
			Permission:      ai.PermAutomatic,
			ExecState:       state,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
	}

	spec1 := mkLiveSpec(sess1.ID, "Task 1 Holder", ai.ExecRunning, "stub-r3-owner", canonRepo)
	spec2 := mkLiveSpec(sess2.ID, "Task 2 Lost Owner", ai.ExecQueued, "stub-r3-owner", canonRepo)
	spec3 := mkLiveSpec(sess3.ID, "Task 3 New Owner", ai.ExecQueued, "stub-r3-owner", canonRepo)
	for _, s := range []*ai.TargetSpec{spec1, spec2, spec3} {
		if err := sharedHub.UpsertTargetCASRun(s, "", 0); err != nil {
			t.Fatal(err)
		}
	}

	sched := sharedHub.Scheduler()
	if granted, _ := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: spec1.TargetID, RunID: spec1.RunID, SessionID: sess1.ID, Prompt: "run task1", OwnerWindowID: winA.windowID(),
	}); !granted {
		t.Fatal("expected spec1 to acquire live lock")
	}
	if granted, pos := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: spec2.TargetID, RunID: spec2.RunID, SessionID: sess2.ID, Prompt: "run task2", OwnerWindowID: winA.windowID(),
	}); granted || pos != 1 {
		t.Fatalf("expected spec2 queued #1, got granted=%v pos=%d", granted, pos)
	}
	if granted, pos := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: spec3.TargetID, RunID: spec3.RunID, SessionID: sess3.ID, Prompt: "run task3", OwnerWindowID: winB.windowID(),
	}); granted || pos != 2 {
		t.Fatalf("expected spec3 queued #2, got granted=%v pos=%d", granted, pos)
	}

	winA.launchLiveTargetAsync(spec1, sess1, "stub-r3-owner", "run task1", true)
	select {
	case <-task1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for task1 start")
	}

	// Ownership changes while task2 is queued: winB now owns canonRepo, winA is AccessReadOnlyPreview!
	sharedHub.UnregisterWindow(winA.windowID())
	sharedHub.RegisterWindow(winB.windowID(), canonRepo)
	if got := sharedHub.EffectiveReviewAccess(canonRepo, winA.windowID()); got != ai.AccessReadOnlyPreview {
		t.Fatalf("expected winA downgraded to AccessReadOnlyPreview, got %q", got)
	}

	close(task1Release)
	select {
	case <-task3Done:
	case <-time.After(5 * time.Second):
		t.Fatalf("expected FIFO to skip lost-owner task2 and wake task3 on winB; spec2=%+v spec3=%+v",
			sharedHub.Target(spec2.TargetID), sharedHub.Target(spec3.TargetID))
	}
	if ranTask2OnA.Load() != 0 {
		t.Fatalf("lost-owner task2 MUST NOT execute on winA, ran=%d", ranTask2OnA.Load())
	}
	if ranTask3OnB.Load() != 1 {
		t.Fatalf("expected task3 to run once on winB, got %d", ranTask3OnB.Load())
	}
	if cur2 := sharedHub.Target(spec2.TargetID); cur2 == nil || cur2.ExecState != ai.ExecInterrupted {
		t.Fatalf("expected lost-owner task2 marked ExecInterrupted, got %+v", cur2)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cur3 := sharedHub.Target(spec3.TargetID); cur3 != nil && cur3.ExecState == ai.ExecCompleted {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if cur3 := sharedHub.Target(spec3.TargetID); cur3 == nil || cur3.ExecState != ai.ExecCompleted {
		t.Fatalf("expected task3 ExecCompleted, got %+v", cur3)
	}

	// Part 2 (TestThirdCancelLongDrain): Canceled turn whose backend drains past
	// waitCancelDrainTimeout (~5s) returns ErrTurnStillStopping -> MUST mark ExecStopping
	// and HOLD the Live write lock until SessionExitChan closes, THEN mark ExecCanceled
	// and wake the queued waiter!
	winDrain, _ := newRailTestApp(t)
	winDrain.ai.delegationHub = sharedHub
	drainDir := winDrain.eng.RootDir()
	initTempGitRepoAt(t, drainDir)
	canonDrain := git.CanonicalPath(drainDir)
	sharedHub.RegisterWindow(winDrain.windowID(), canonDrain)
	t.Cleanup(func() { sharedHub.UnregisterWindow(winDrain.windowID()) })
	findWindowAppByIDHook = func(winID string) *App {
		switch winID {
		case winA.windowID():
			return winA
		case winB.windowID():
			return winB
		case winDrain.windowID():
			return winDrain
		default:
			return nil
		}
	}

	drainAStarted := make(chan struct{})
	releaseSlowBackend := make(chan struct{})
	drainBDone := make(chan struct{})
	var ranDrainB atomic.Int32

	winDrain.ai.mgr.RegisterBackend(&planAR2StubBackend{
		id: "stub-r3-drain",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if strings.Contains(req.Prompt, "drain-A") {
				select {
				case <-drainAStarted:
				default:
					close(drainAStarted)
				}
				// Intentionally ignore ctx.Done() until test releases the slow backend!
				<-releaseSlowBackend
				return ctx.Err()
			}
			ranDrainB.Add(1)
			emit(ai.Event{Kind: ai.EventDone})
			select {
			case <-drainBDone:
			default:
				close(drainBDone)
			}
			return nil
		},
	})

	sessDrainA := ai.NewDraftSession(canonDrain, "stub-r3-drain", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sessDrainA.BoundRepoRoot, sessDrainA.BoundWorkdir = canonDrain, canonDrain
	winDrain.ai.mgr.PutSession(sessDrainA)

	sessDrainB := ai.NewDraftSession(canonDrain, "stub-r3-drain", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sessDrainB.BoundRepoRoot, sessDrainB.BoundWorkdir = canonDrain, canonDrain
	winDrain.ai.mgr.PutSession(sessDrainB)

	specDrainA := mkLiveSpec(sessDrainA.ID, "Long Drain A", ai.ExecRunning, "stub-r3-drain", canonDrain)
	specDrainB := mkLiveSpec(sessDrainB.ID, "Queued Waiter B", ai.ExecQueued, "stub-r3-drain", canonDrain)
	for _, s := range []*ai.TargetSpec{specDrainA, specDrainB} {
		if err := sharedHub.UpsertTargetCASRun(s, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	if granted, _ := sched.AcquireOrQueueEntry(canonDrain, ai.LiveWriteEntry{
		TargetID: specDrainA.TargetID, RunID: specDrainA.RunID, SessionID: sessDrainA.ID, Prompt: "run drain-A", OwnerWindowID: winDrain.windowID(),
	}); !granted {
		t.Fatal("expected specDrainA to hold drain lock")
	}
	if granted, pos := sched.AcquireOrQueueEntry(canonDrain, ai.LiveWriteEntry{
		TargetID: specDrainB.TargetID, RunID: specDrainB.RunID, SessionID: sessDrainB.ID, Prompt: "run drain-B", OwnerWindowID: winDrain.windowID(),
	}); granted || pos != 1 {
		t.Fatalf("expected specDrainB queued #1, got granted=%v pos=%d", granted, pos)
	}

	winDrain.launchLiveTargetAsync(specDrainA, sessDrainA, "stub-r3-drain", "run drain-A", true)
	select {
	case <-drainAStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for drain-A start")
	}

	// Cancel drain-A; waitCancelDrainTimeout (~5s) returns ErrTurnStillStopping while backend stays blocked.
	if !winDrain.cancelAgentOp("live:" + specDrainA.TargetID) {
		t.Fatal("expected cancelAgentOp to find live op")
	}

	stopDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(stopDeadline) {
		if cur := sharedHub.Target(specDrainA.TargetID); cur != nil && cur.ExecState == ai.ExecStopping {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if cur := sharedHub.Target(specDrainA.TargetID); cur == nil || cur.ExecState != ai.ExecStopping {
		close(releaseSlowBackend)
		t.Fatalf("expected specDrainA ExecStopping on ErrTurnStillStopping, got %+v", cur)
	}
	if holder := sched.Holder(canonDrain); holder != specDrainA.TargetID {
		close(releaseSlowBackend)
		t.Fatalf("LiveWriteScheduler MUST keep lock held by %q during ExecStopping drain, got %q", specDrainA.TargetID, holder)
	}
	if ranDrainB.Load() != 0 {
		close(releaseSlowBackend)
		t.Fatalf("queued waiter drain-B MUST NOT start while drain-A is still stopping")
	}

	// Now allow the slow backend to finish unwinding -> SessionExitChan closes -> ExecCanceled + wake drain-B!
	close(releaseSlowBackend)
	select {
	case <-drainBDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("expected drain-B to wake once drain-A exited; specDrainA=%+v specDrainB=%+v",
			sharedHub.Target(specDrainA.TargetID), sharedHub.Target(specDrainB.TargetID))
	}
	if curA := sharedHub.Target(specDrainA.TargetID); curA == nil || curA.ExecState != ai.ExecCanceled {
		t.Fatalf("expected specDrainA ExecCanceled after exit, got %+v", curA)
	}
	drainBDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(drainBDeadline) {
		if curB := sharedHub.Target(specDrainB.TargetID); curB != nil && curB.ExecState == ai.ExecCompleted && sched.Holder(canonDrain) == "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if curB := sharedHub.Target(specDrainB.TargetID); curB == nil || curB.ExecState != ai.ExecCompleted {
		t.Fatalf("expected specDrainB ExecCompleted, got %+v", curB)
	}
	if holder := sched.Holder(canonDrain); holder != "" {
		t.Fatalf("expected scheduler unlocked after drain-B completed, got %q", holder)
	}
}

// R3-4 (P0-5 + Non-blocking #2): Mid-run invalidation (ActiveVerifyOpID cleared)
// discards late passing verification result; main HEAD advancing BEFORE worktree
// verification preserves OriginBaseCommitSHA, keeps CanMerge == false, and excludes
// unrelated main-only files from the worktree Diff (plus guards async diff by seq/runID).
func TestPlanAR3VerifyInvalidatedMidRunDiscardedAndUnintegratedMainHeadBlocksMerge(t *testing.T) {
	a, _ := newPlanATestApp(t)
	root := a.eng.RootDir()
	hub := a.appHub()

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r3p05\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"mathx", "slowpkg"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "mathx", "add.go"), []byte("package mathx\nfunc Add(a, b int) int { return a + b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mathx", "add_test.go"), []byte("package mathx\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(2,3) != 5 { t.Fatal() } }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	invMarker := filepath.Join(t.TempDir(), "inv_started.flag")
	invContinue := filepath.Join(t.TempDir(), "inv_continue.flag")
	slowSrc := fmt.Sprintf(`package slowpkg
import (
	"os"
	"testing"
	"time"
)
func TestWaitInvalidate(t *testing.T) {
	_ = os.WriteFile(%q, []byte("started"), 0o600)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(%q); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for invContinue")
}
`, invMarker, invContinue)
	if err := os.WriteFile(filepath.Join(root, "slowpkg", "wait_test.go"), []byte(slowSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	initTempGitRepoAt(t, root)
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init p05 module")
	baseSHA1 := git.NewRepo(root).Status(context.Background()).HeadSHA

	// Part 1 (TestFurtherInvalidatedWhileRunning): invalidateTargetVerificationCAS mid-run
	// clears ActiveVerifyOpID and sets VerifyStale; late exit-0 verification MUST be discarded!
	specInv := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		RepoCanonicalID:     git.CanonicalPath(root),
		RepoName:            filepath.Base(root),
		Workdir:             git.CanonicalPath(root),
		Title:               "Mid-Run Invalidate Guard",
		Location:            ai.LocationLive,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              "main",
		OriginBaseCommitSHA: baseSHA1,
		BaseCommitSHA:       baseSHA1,
		HeadCommitSHA:       baseSHA1,
		VerifyCmd:           "go test ./slowpkg",
		VerifyState:         ai.VerifyUnverified,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := hub.UpsertTargetCASRun(specInv, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(specInv.TargetID) })

	a.openAgentReviewTab(specInv.TargetID, false)
	rtInv := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rtInv, specInv)

	startDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(startDeadline) {
		if _, err := os.Stat(invMarker); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(invMarker); err != nil {
		t.Fatalf("timed out waiting for slowpkg test to start: %v", err)
	}
	mid := hub.Target(specInv.TargetID)
	if mid == nil || mid.VerifyState != ai.VerifyVerifying || mid.ActiveVerifyOpID == "" {
		t.Fatalf("expected active verifying target with non-empty ActiveVerifyOpID, got %+v", mid)
	}

	// Invalidate mid-run (same RunID!), clearing ActiveVerifyOpID and marking VerifyStale.
	invalidateTargetVerificationCAS(hub, specInv.TargetID)
	afterInv := hub.Target(specInv.TargetID)
	if afterInv == nil || afterInv.VerifyState != ai.VerifyStale || afterInv.ActiveVerifyOpID != "" {
		t.Fatalf("expected VerifyStale + empty ActiveVerifyOpID after mid-run invalidation, got %+v", afterInv)
	}

	// Let go test exit 0 -> late completion MUST be discarded completely!
	if err := os.WriteFile(invContinue, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	invDeadline := time.Now().Add(10 * time.Second)
	for rtInv.verifying && time.Now().Before(invDeadline) {
		drainUI()
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if rtInv.verifying {
		t.Fatal("timed out waiting for invalidated verify goroutine postUI")
	}
	finalInv := hub.Target(specInv.TargetID)
	if finalInv == nil || finalInv.VerifyState != ai.VerifyStale || finalInv.LastVerifySnapshot != nil || finalInv.ActiveVerifyOpID != "" {
		t.Fatalf("late verification pass after mid-run invalidation MUST be discarded, got %+v", finalInv)
	}

	// Part 2 (TestThirdBaseAlreadyAdvanced + Diff Base Separation):
	// Create worktree at baseSHA1, make a worktree commit W1, then advance main repo to baseSHA2
	// with an unrelated file BEFORE running verification!
	wtPath := filepath.Join(t.TempDir(), "wt-r3-base-adv")
	createdWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r3-base-adv",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true)
	})
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}
	if err := os.WriteFile(filepath.Join(createdWT, "wt_feature.go"), []byte("package main\nvar wtOnly = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, createdWT, "add", "wt_feature.go")
	mustRunGitInDir(t, createdWT, "commit", "-m", "worktree feature commit")
	wtHeadSHA := git.NewRepo(createdWT).Status(context.Background()).HeadSHA

	// Advance main repo BEFORE verification with an unrelated commit (main_only.go)!
	if err := os.WriteFile(filepath.Join(root, "main_only.go"), []byte("package main\nvar mainOnly = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, root, "add", "main_only.go")
	mustRunGitInDir(t, root, "commit", "-m", "unrelated main commit")
	baseSHA2 := git.NewRepo(root).Status(context.Background()).HeadSHA
	if baseSHA2 == "" || baseSHA2 == baseSHA1 {
		t.Fatalf("expected main repo HEAD to advance: %q -> %q", baseSHA1, baseSHA2)
	}

	wtSpec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		RepoCanonicalID:     git.CanonicalPath(root),
		RepoName:            filepath.Base(root),
		Workdir:             createdWT,
		WorktreeGitDir:      gitDir,
		WorktreeInstanceID:  instID,
		Title:               "Unintegrated Main Base WT",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              branch,
		OriginBaseCommitSHA: baseSHA1,
		BaseCommitSHA:       baseSHA1,
		HeadCommitSHA:       wtHeadSHA,
		VerifyCmd:           "go test ./mathx",
		VerifyState:         ai.VerifyUnverified,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := hub.UpsertTargetCASRun(wtSpec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(wtSpec.TargetID) })

	a.openAgentReviewTab(wtSpec.TargetID, false)
	rtWT := a.activeAgentReviewTab()
	if rtWT.diffBaseSHA != baseSHA1 {
		t.Fatalf("expected rtWT.diffBaseSHA == OriginBaseCommitSHA (%q), got %q", baseSHA1, rtWT.diffBaseSHA)
	}
	hasFile := func(files []git.FileStatus, name string) bool {
		for _, f := range files {
			if f.RelPath == name {
				return true
			}
		}
		return false
	}
	if !hasFile(rtWT.diffFiles, "wt_feature.go") || hasFile(rtWT.diffFiles, "main_only.go") {
		t.Fatalf("worktree diff MUST include wt_feature.go and EXCLUDE unrelated main_only.go; got %+v", rtWT.diffFiles)
	}

	// Run verification on the unintegrated worktree -> tests pass on worktree, BUT
	// BaseCommitSHA & OriginBaseCommitSHA MUST stay baseSHA1 so CanMerge(baseSHA2) is FALSE!
	a.runAgentDiskVerifyAsync(rtWT, hub.Target(wtSpec.TargetID))
	wtDeadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(wtDeadline) {
		drainUI()
		cur := hub.Target(wtSpec.TargetID)
		if cur != nil && cur.VerifyState != ai.VerifyVerifying && !rtWT.verifying {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()

	afterWT := hub.Target(wtSpec.TargetID)
	if afterWT == nil || afterWT.VerifyState != ai.VerifyPassed {
		t.Fatalf("expected worktree verify to complete as VerifyPassed against originBase, got %+v", afterWT)
	}
	if afterWT.OriginBaseCommitSHA != baseSHA1 || afterWT.BaseCommitSHA != baseSHA1 {
		t.Fatalf("unintegrated main HEAD MUST NOT overwrite OriginBaseCommitSHA or BaseCommitSHA: origin=%q base=%q want=%q",
			afterWT.OriginBaseCommitSHA, afterWT.BaseCommitSHA, baseSHA1)
	}
	if afterWT.LastVerifySnapshot == nil || afterWT.LastVerifySnapshot.BaseCommitSHA != baseSHA1 || afterWT.LastVerifySnapshot.VerifyOpID == "" {
		t.Fatalf("expected snapshot bound to originBase=%q with VerifyOpID, got %+v", baseSHA1, afterWT.LastVerifySnapshot)
	}
	if afterWT.HasValidVerifySnapshot(baseSHA2) {
		t.Fatalf("HasValidVerifySnapshot(baseSHA2) MUST be false when main HEAD is unintegrated")
	}
	if ai.CanMerge(afterWT, ai.AccessManage, baseSHA2, 0) {
		t.Fatalf("CanMerge(..., baseSHA2, 0) MUST be false when main HEAD is unintegrated")
	}
	if rtWT.repoBaseSHA != baseSHA2 {
		t.Fatalf("expected rtWT.repoBaseSHA updated to live main HEAD %q, got %q", baseSHA2, rtWT.repoBaseSHA)
	}
	if !strings.Contains(rtWT.actionErr, "主仓基线已前移") {
		t.Fatalf("expected unintegrated main HEAD notice in rtWT.actionErr, got %q", rtWT.actionErr)
	}

	// Re-refresh diff after verification: worktree diff MUST STILL exclude main_only.go!
	a.refreshAgentReviewContext(rtWT)
	if !hasFile(rtWT.diffFiles, "wt_feature.go") || hasFile(rtWT.diffFiles, "main_only.go") {
		t.Fatalf("post-verify worktree diff MUST STILL exclude main_only.go; got %+v", rtWT.diffFiles)
	}

	// Non-blocking #2: async refreshAgentReviewContext & loadAgentReviewSelectedFileDiff
	// MUST drop stale postUI callbacks if diffLoadSeq or runID changed before callback ran!
	a.hasLiveWindow.Store(true)
	t.Cleanup(func() { a.hasLiveWindow.Store(false) })
	rtWT.diffFiles = nil
	rtWT.selectedDiff = nil
	rtWT.repoBaseSHA = "keep-me"
	a.refreshAgentReviewContext(rtWT)
	// Rotate runID before draining queued postUI callback so the async result is stale!
	rtWT.runID = ai.NewRunID()
	staleDeadline := time.Now().Add(5 * time.Second)
	for rtWT.diffLoading && time.Now().Before(staleDeadline) {
		drainUI()
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if rtWT.diffFiles != nil || rtWT.repoBaseSHA != "keep-me" {
		t.Fatalf("stale async diff refresh callback MUST be dropped when runID changed: files=%+v repoBase=%q", rtWT.diffFiles, rtWT.repoBaseSHA)
	}
}

// R3-5 (P1-1): Running delete occupancy inspection concurrently with initAI()
// (which replaces a.ai.mgr and a.ai.mgrAtomic) MUST be completely race-free under -race!
func TestPlanAR3DeleteOccupancyConcurrentWithInitAIRaceFree(t *testing.T) {
	a, _ := newPlanATestApp(t)
	root := a.eng.RootDir()
	baseSHA := initTempGitRepoAt(t, root)

	wtPath := filepath.Join(t.TempDir(), "wt-r3-race")
	createdWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r3-race",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true)
	})
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	spec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		RepoCanonicalID:     git.CanonicalPath(root),
		RepoName:            filepath.Base(root),
		Workdir:             createdWT,
		WorktreeGitDir:      gitDir,
		WorktreeInstanceID:  instID,
		Title:               "Race-Free Occupancy",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              branch,
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       baseSHA,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			a.initAI()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			_ = a.isWorktreeOccupiedInMode(spec, false)
		}
	}()
	wg.Wait()
}

// R3-6 (P1-2): Two Review tabs verifying simultaneously on the same window register
// distinct window-global verifyOpID occupancy keys without overwriting each other,
// and finishing one tab keeps the second worktree occupied until its own verify finishes.
func TestPlanAR3TwoReviewTabsConcurrentVerifyHaveDistinctOccupancyKeys(t *testing.T) {
	a, _ := newPlanATestApp(t)
	root := a.eng.RootDir()
	hub := a.appHub()

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r3dual\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "slowpkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "slowpkg", "placeholder.go"), []byte("package slowpkg\nvar P = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTempGitRepoAt(t, root)
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init dual verify repo")
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	mkSlowWT := func(name, branchName string) (wtDir string, spec *ai.TargetSpec, markerFile, continueFile string) {
		markerFile = filepath.Join(t.TempDir(), name+"_started.flag")
		continueFile = filepath.Join(t.TempDir(), name+"_continue.flag")
		created, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
			DirPath: filepath.Join(t.TempDir(), name),
			Branch:  branchName,
			Base:    "HEAD",
		})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		t.Cleanup(func() {
			_ = os.WriteFile(continueFile, []byte("cleanup"), 0o600)
			_ = git.NewRepo(root).RemoveWorktree(context.Background(), created, true)
		})
		gitDir, instID, br, err := ai.StampWorktreeInstanceID(created, root)
		if err != nil {
			t.Fatalf("stamp %s: %v", name, err)
		}
		src := fmt.Sprintf(`package slowpkg
import (
	"os"
	"testing"
	"time"
)
func TestDualVerify(t *testing.T) {
	_ = os.WriteFile(%q, []byte("started"), 0o600)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(%q); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for continue")
}
`, markerFile, continueFile)
		if err := os.WriteFile(filepath.Join(created, "slowpkg", "dual_test.go"), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		sp := &ai.TargetSpec{
			TargetID:            ai.NewTargetID(),
			RunID:               ai.NewRunID(),
			Version:             1,
			RepoCanonicalID:     git.CanonicalPath(root),
			RepoName:            filepath.Base(root),
			Workdir:             created,
			WorktreeGitDir:      gitDir,
			WorktreeInstanceID:  instID,
			Title:               "Dual Verify " + name,
			Location:            ai.LocationWorktree,
			Permission:          ai.PermRequireApproval,
			ExecState:           ai.ExecCompleted,
			Availability:        ai.AvailAvailable,
			LandState:           ai.LandNone,
			CleanupState:        ai.CleanupNone,
			Branch:              br,
			OriginBaseCommitSHA: baseSHA,
			BaseCommitSHA:       baseSHA,
			HeadCommitSHA:       baseSHA,
			VerifyCmd:           "go test ./slowpkg",
			VerifyState:         ai.VerifyUnverified,
			CreatedAt:           time.Now(),
			UpdatedAt:           time.Now(),
		}
		if err := hub.UpsertTargetCASRun(sp, "", 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hub.RemoveTarget(sp.TargetID) })
		return created, sp, markerFile, continueFile
	}

	wt1, spec1, marker1, continue1 := mkSlowWT("wt-dual-1", "agent/dual-1")
	wt2, spec2, marker2, continue2 := mkSlowWT("wt-dual-2", "agent/dual-2")

	a.openAgentReviewTab(spec1.TargetID, false)
	rt1 := a.activeAgentReviewTab()
	a.openAgentReviewTab(spec2.TargetID, false)
	rt2 := a.activeAgentReviewTab()

	// Start BOTH verifications simultaneously on the same window!
	a.runAgentDiskVerifyAsync(rt1, spec1)
	a.runAgentDiskVerifyAsync(rt2, spec2)

	// Wait until BOTH go test subprocesses have started.
	waitFile := func(path string) {
		dl := time.Now().Add(25 * time.Second)
		for time.Now().Before(dl) {
			if _, err := os.Stat(path); err == nil {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for marker %s", path)
	}
	waitFile(marker1)
	waitFile(marker2)

	if rt1.verifySeq != 1 || rt2.verifySeq != 1 {
		t.Fatalf("expected both tabs to have local verifySeq=1, got rt1=%d rt2=%d", rt1.verifySeq, rt2.verifySeq)
	}
	if rt1.activeVerifyOpID == "" || rt2.activeVerifyOpID == "" || rt1.activeVerifyOpID == rt2.activeVerifyOpID {
		t.Fatalf("expected distinct non-empty activeVerifyOpIDs, got rt1=%q rt2=%q", rt1.activeVerifyOpID, rt2.activeVerifyOpID)
	}
	a.syncMu.Lock()
	activeCount := len(a.agents.activeVerifies)
	a.syncMu.Unlock()
	if activeCount != 2 {
		t.Fatalf("expected 2 distinct activeVerifies entries (no key collision!), got %d", activeCount)
	}
	if !a.hasActiveVerifyTarget(spec1.TargetID, wt1) || !a.hasActiveVerifyTarget(spec2.TargetID, wt2) {
		t.Fatalf("expected BOTH targets occupied in activeVerifies")
	}

	// Release ONLY tab 1 -> tab 1 finishes & unregisters its key, while tab 2 MUST remain occupied!
	if err := os.WriteFile(continue1, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	dl1 := time.Now().Add(10 * time.Second)
	for time.Now().Before(dl1) {
		drainUI()
		if !rt1.verifying && !a.hasActiveVerifyTarget(spec1.TargetID, wt1) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if a.hasActiveVerifyTarget(spec1.TargetID, wt1) {
		t.Fatal("expected tab 1 active verify unregistered after completion")
	}
	if !a.hasActiveVerifyTarget(spec2.TargetID, wt2) {
		t.Fatal("finishing tab 1 MUST NOT unregister tab 2's active verify occupancy!")
	}
	if !a.isWorktreeOccupiedInMode(spec2, false) {
		t.Fatal("expected wt2 still reported occupied while tab 2 verify is running")
	}

	// Now release tab 2 and verify clean unregistration of the second key as well.
	if err := os.WriteFile(continue2, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	dl2 := time.Now().Add(10 * time.Second)
	for time.Now().Before(dl2) {
		drainUI()
		if !rt2.verifying && !a.hasActiveVerifyTarget(spec2.TargetID, wt2) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	a.syncMu.Lock()
	remCount := len(a.agents.activeVerifies)
	a.syncMu.Unlock()
	if remCount != 0 {
		t.Fatalf("expected 0 activeVerifies after both verify runs finished, got %d", remCount)
	}
}

// R4 P0-4 (TestFourthWindowDrain): When an active Live write holder's backend
// receives cancellation and pauses during teardown/cleanup, calling
// releaseWindowLiveScheduler MUST keep the Live write slot held (so Window B
// stays queued and cannot acquire the slot) until the old backend actually exits.
func TestR4WindowDrainHoldsLiveSlotUntilOldBackendExits(t *testing.T) {
	sharedHub := ai.NewHub(t.TempDir())
	t.Cleanup(ai.SetGlobalHubForTest(sharedHub))

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	repoDir := t.TempDir()
	initTempGitRepoAt(t, repoDir)
	canonRepo := git.CanonicalPath(repoDir)

	newWin := func() *App {
		eng, err := engine.New(repoDir, "test")
		if err != nil {
			t.Fatal(err)
		}
		app := NewApp(eng, "", filepath.Join(t.TempDir(), "settings.json"))
		app.closePlugins()
		app.ai.delegationHub = sharedHub
		t.Cleanup(func() {
			app.stopAllTimers()
			app.closePlugins()
			if m := app.ai.mgrAtomic.Load(); m != nil {
				m.Close()
			}
			app.cleanupPerAppCaches()
			eng.Close()
		})
		return app
	}

	winA := newWin()
	winB := newWin()

	sharedHub.RegisterWindow(winA.windowID(), canonRepo)
	sharedHub.RegisterWindow(winB.windowID(), canonRepo)
	t.Cleanup(func() {
		sharedHub.UnregisterWindow(winA.windowID())
		sharedHub.UnregisterWindow(winB.windowID())
	})

	aStarted := make(chan struct{})
	aCanceled := make(chan struct{})
	releaseACleanup := make(chan struct{})
	var aExited atomic.Bool
	var bRan atomic.Int32
	bDone := make(chan struct{})

	winA.ai.mgr.RegisterBackend(&planAR2StubBackend{
		id: "stub-r4-drain",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			select {
			case <-aStarted:
			default:
				close(aStarted)
			}
			<-ctx.Done()
			select {
			case <-aCanceled:
			default:
				close(aCanceled)
			}
			// Simulate slow teardown/cleanup after cancel before backend actually exits.
			<-releaseACleanup
			aExited.Store(true)
			return ctx.Err()
		},
	})
	winB.ai.mgr.RegisterBackend(&planAR2StubBackend{
		id: "stub-r4-drain",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if !aExited.Load() {
				t.Errorf("Window B backend started BEFORE Window A backend exited!")
			}
			bRan.Add(1)
			emit(ai.Event{Kind: ai.EventDone})
			select {
			case <-bDone:
			default:
				close(bDone)
			}
			return nil
		},
	})

	sessA := ai.NewDraftSession(canonRepo, "stub-r4-drain", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sessA.BoundRepoRoot, sessA.BoundWorkdir = canonRepo, canonRepo
	winA.ai.mgr.PutSession(sessA)

	sessB := ai.NewDraftSession(canonRepo, "stub-r4-drain", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sessB.BoundRepoRoot, sessB.BoundWorkdir = canonRepo, canonRepo
	winB.ai.mgr.PutSession(sessB)

	now := time.Now()
	specA := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       sessA.ID,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         canonRepo,
		Title:           "R4 Drain Holder A",
		Provider:        "stub-r4-drain",
		Location:        ai.LocationLive,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	specB := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       sessB.ID,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         canonRepo,
		Title:           "R4 Drain Waiter B",
		Provider:        "stub-r4-drain",
		Location:        ai.LocationLive,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecQueued,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	specAQueued := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "sess-a-queued-only",
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         canonRepo,
		Title:           "R4 Queued On A",
		Provider:        "stub-r4-drain",
		Location:        ai.LocationLive,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecQueued,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	for _, s := range []*ai.TargetSpec{specA, specAQueued, specB} {
		if err := sharedHub.UpsertTargetCASRun(s, "", 0); err != nil {
			t.Fatal(err)
		}
	}

	sched := sharedHub.Scheduler()
	if granted, _ := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: specA.TargetID, RunID: specA.RunID, SessionID: sessA.ID, Prompt: "run A", OwnerWindowID: winA.windowID(),
	}); !granted {
		t.Fatal("expected specA to acquire Live write slot")
	}
	if granted, pos := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: specAQueued.TargetID, RunID: specAQueued.RunID, SessionID: specAQueued.SessionID, Prompt: "queued on A", OwnerWindowID: winA.windowID(),
	}); granted || pos != 1 {
		t.Fatalf("expected specAQueued at #1, got granted=%v pos=%d", granted, pos)
	}
	if granted, pos := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: specB.TargetID, RunID: specB.RunID, SessionID: sessB.ID, Prompt: "run B", OwnerWindowID: winB.windowID(),
	}); granted || pos != 2 {
		t.Fatalf("expected specB at #2, got granted=%v pos=%d", granted, pos)
	}

	winA.launchLiveTargetAsync(specA, sessA, "stub-r4-drain", "run A", true)
	select {
	case <-aStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for A backend to start")
	}

	// Backend A receives cancel and pauses in cleanup.
	winA.ai.mgr.Cancel(sessA.ID)
	select {
	case <-aCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for A backend to receive cancel")
	}

	// Releasing Window A's scheduler MUST cancel A's queued entry ONLY and KEEP
	// specA holding the Live write slot (ExecStopping) until A's backend exits!
	releaseWindowLiveScheduler(sharedHub, winA.windowID())
	sharedHub.UnregisterWindow(winA.windowID())

	time.Sleep(120 * time.Millisecond)

	if curAQ := sharedHub.Target(specAQueued.TargetID); curAQ == nil || curAQ.ExecState != ai.ExecCanceled {
		t.Fatalf("expected queued entry on closing window A to be ExecCanceled, got %+v", curAQ)
	}
	if holder := sched.Holder(canonRepo); holder != specA.TargetID {
		close(releaseACleanup)
		t.Fatalf("Live write slot MUST stay held by %q until A's backend exits, got %q", specA.TargetID, holder)
	}
	if q := sched.Queue(canonRepo); len(q) != 1 || q[0] != specB.TargetID {
		close(releaseACleanup)
		t.Fatalf("expected Window B (%q) still queued while A drains, got queue=%v", specB.TargetID, q)
	}
	if granted, _ := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: "probe-cut-in", OwnerWindowID: winB.windowID(),
	}); granted {
		close(releaseACleanup)
		t.Fatal("newcomer MUST NOT acquire Live write slot while old backend is still draining")
	}
	sched.RemoveFromQueue(canonRepo, "probe-cut-in")
	if curA := sharedHub.Target(specA.TargetID); curA == nil || curA.ExecState != ai.ExecStopping {
		close(releaseACleanup)
		t.Fatalf("expected specA ExecStopping while draining, got %+v", curA)
	}
	if bRan.Load() != 0 {
		close(releaseACleanup)
		t.Fatalf("Window B MUST NOT run before Window A backend exits, bRan=%d", bRan.Load())
	}

	// Now allow A's backend cleanup to finish and exit -> drain goroutine marks A
	// ExecInterrupted and hands the slot to Window B!
	close(releaseACleanup)
	select {
	case <-bDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for Window B to run after A exited; specA=%+v specB=%+v",
			sharedHub.Target(specA.TargetID), sharedHub.Target(specB.TargetID))
	}
	if curA := sharedHub.Target(specA.TargetID); curA == nil || curA.ExecState != ai.ExecInterrupted {
		t.Fatalf("expected specA ExecInterrupted after drain exit, got %+v", curA)
	}
	if bRan.Load() != 1 {
		t.Fatalf("expected Window B to run exactly once, got %d", bRan.Load())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if curB := sharedHub.Target(specB.TargetID); curB != nil && curB.ExecState == ai.ExecCompleted && sched.Holder(canonRepo) == "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if curB := sharedHub.Target(specB.TargetID); curB == nil || curB.ExecState != ai.ExecCompleted {
		t.Fatalf("expected specB ExecCompleted, got %+v", curB)
	}
}

// R4 P0-4 (TestFourthActualHandoff): Two independent App, Engine, and Manager
// instances on the same repo (A holds Live write slot, B queued). Following the
// real close sequence (releaseWindowLiveScheduler then UnregisterWindow), A and
// B MUST NEVER overlap, B starts ONLY after A exits, and Hub reflects
// A=interrupted and B=running with B having received the turn.
func TestR4TwoWindowCloseHandoffNeverOverlapsBackends(t *testing.T) {
	sharedHub := ai.NewHub(t.TempDir())
	t.Cleanup(ai.SetGlobalHubForTest(sharedHub))

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	repoDir := t.TempDir()
	initTempGitRepoAt(t, repoDir)
	canonRepo := git.CanonicalPath(repoDir)

	newIsolatedWindow := func() *App {
		eng, err := engine.New(repoDir, "test")
		if err != nil {
			t.Fatal(err)
		}
		app := NewApp(eng, "", filepath.Join(t.TempDir(), "settings.json"))
		app.closePlugins()
		app.ai.delegationHub = sharedHub
		t.Cleanup(func() {
			app.stopAllTimers()
			app.closePlugins()
			if m := app.ai.mgrAtomic.Load(); m != nil {
				m.Close()
			}
			app.cleanupPerAppCaches()
			eng.Close()
		})
		return app
	}

	winA := newIsolatedWindow()
	winB := newIsolatedWindow()
	if winA == winB || winA.eng == winB.eng || winA.ai.mgr == winB.ai.mgr {
		t.Fatal("expected two completely independent App, Engine, and Manager instances")
	}

	sharedHub.RegisterWindow(winA.windowID(), canonRepo)
	sharedHub.RegisterWindow(winB.windowID(), canonRepo)
	t.Cleanup(func() {
		sharedHub.UnregisterWindow(winA.windowID())
		sharedHub.UnregisterWindow(winB.windowID())
	})

	aStarted := make(chan struct{})
	aGotCancel := make(chan struct{})
	releaseA := make(chan struct{})
	bStarted := make(chan struct{})
	releaseB := make(chan struct{})

	var aRunning atomic.Bool
	var bRunning atomic.Bool
	var overlap atomic.Bool
	var bReceived atomic.Bool

	winA.ai.mgr.RegisterBackend(&planAR2StubBackend{
		id: "stub-r4-handoff",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			aRunning.Store(true)
			defer aRunning.Store(false)
			if bRunning.Load() {
				overlap.Store(true)
			}
			select {
			case <-aStarted:
			default:
				close(aStarted)
			}
			<-ctx.Done()
			select {
			case <-aGotCancel:
			default:
				close(aGotCancel)
			}
			<-releaseA
			if bRunning.Load() {
				overlap.Store(true)
			}
			return ctx.Err()
		},
	})
	winB.ai.mgr.RegisterBackend(&planAR2StubBackend{
		id: "stub-r4-handoff",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if aRunning.Load() {
				overlap.Store(true)
			}
			bRunning.Store(true)
			defer bRunning.Store(false)
			bReceived.Store(true)
			select {
			case <-bStarted:
			default:
				close(bStarted)
			}
			<-releaseB
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	})

	sessA := ai.NewDraftSession(canonRepo, "stub-r4-handoff", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sessA.BoundRepoRoot, sessA.BoundWorkdir = canonRepo, canonRepo
	winA.ai.mgr.PutSession(sessA)

	sessB := ai.NewDraftSession(canonRepo, "stub-r4-handoff", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	sessB.BoundRepoRoot, sessB.BoundWorkdir = canonRepo, canonRepo
	winB.ai.mgr.PutSession(sessB)

	now := time.Now()
	specA := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       sessA.ID,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         canonRepo,
		Title:           "Handoff A",
		Provider:        "stub-r4-handoff",
		Location:        ai.LocationLive,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	specB := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       sessB.ID,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         canonRepo,
		Title:           "Handoff B",
		Provider:        "stub-r4-handoff",
		Location:        ai.LocationLive,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecQueued,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	for _, s := range []*ai.TargetSpec{specA, specB} {
		if err := sharedHub.UpsertTargetCASRun(s, "", 0); err != nil {
			t.Fatal(err)
		}
	}

	sched := sharedHub.Scheduler()
	if granted, _ := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: specA.TargetID, RunID: specA.RunID, SessionID: sessA.ID, Prompt: "run A", OwnerWindowID: winA.windowID(),
	}); !granted {
		t.Fatal("expected A to acquire Live write slot")
	}
	if granted, pos := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: specB.TargetID, RunID: specB.RunID, SessionID: sessB.ID, Prompt: "run B", OwnerWindowID: winB.windowID(),
	}); granted || pos != 1 {
		t.Fatalf("expected B queued at #1, got granted=%v pos=%d", granted, pos)
	}

	winA.launchLiveTargetAsync(specA, sessA, "stub-r4-handoff", "run A", true)
	select {
	case <-aStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for A start")
	}

	// Execute exact window-close sequence: release scheduler FIRST, then unregister window A.
	releaseWindowLiveScheduler(sharedHub, winA.windowID())
	sharedHub.UnregisterWindow(winA.windowID())

	select {
	case <-aGotCancel:
	case <-time.After(5 * time.Second):
		close(releaseA)
		close(releaseB)
		t.Fatal("expected releaseWindowLiveScheduler to cancel running backend A")
	}

	// While A has not yet exited, B MUST stay queued and MUST NOT overlap with A!
	time.Sleep(120 * time.Millisecond)
	if !aRunning.Load() || bRunning.Load() || bReceived.Load() || overlap.Load() {
		close(releaseA)
		close(releaseB)
		t.Fatalf("backends overlapped or B started early: aRunning=%v bRunning=%v bReceived=%v overlap=%v",
			aRunning.Load(), bRunning.Load(), bReceived.Load(), overlap.Load())
	}
	if curA := sharedHub.Target(specA.TargetID); curA == nil || curA.ExecState != ai.ExecStopping {
		close(releaseA)
		close(releaseB)
		t.Fatalf("expected A ExecStopping before backend exit, got %+v", curA)
	}
	if curB := sharedHub.Target(specB.TargetID); curB == nil || curB.ExecState != ai.ExecQueued {
		close(releaseA)
		close(releaseB)
		t.Fatalf("expected B still ExecQueued before A exits, got %+v", curB)
	}

	// Now let A finish exiting -> B MUST wake and run ONLY after A exited.
	close(releaseA)
	select {
	case <-bStarted:
	case <-time.After(5 * time.Second):
		close(releaseB)
		t.Fatalf("timed out waiting for B to start after A exited; specA=%+v specB=%+v",
			sharedHub.Target(specA.TargetID), sharedHub.Target(specB.TargetID))
	}

	if overlap.Load() {
		close(releaseB)
		t.Fatal("A and B backends overlapped!")
	}
	if aRunning.Load() {
		close(releaseB)
		t.Fatal("A must have fully exited before B started")
	}
	if !bReceived.Load() {
		close(releaseB)
		t.Fatal("expected B received=true")
	}
	if curA := sharedHub.Target(specA.TargetID); curA == nil || curA.ExecState != ai.ExecInterrupted {
		close(releaseB)
		t.Fatalf("expected A hub=interrupted, got %+v", curA)
	}
	if curB := sharedHub.Target(specB.TargetID); curB == nil || curB.ExecState != ai.ExecRunning {
		close(releaseB)
		t.Fatalf("expected B hub=running, got %+v", curB)
	}

	// Release B so background goroutines terminate cleanly before t.Cleanup.
	close(releaseB)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if curB := sharedHub.Target(specB.TargetID); curB != nil && curB.ExecState == ai.ExecCompleted && sched.Holder(canonRepo) == "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if curB := sharedHub.Target(specB.TargetID); curB == nil || curB.ExecState != ai.ExecCompleted {
		t.Fatalf("expected B to complete cleanly after release, got %+v", curB)
	}
}

// R4 P0-5 (TestFourthReverifyOwnership): Taking over dual-root worktree ownership
// synchronously inside the VerifyVerifying CAS notification MUST abort before
// launching go test and NEVER produce VerifyPassed or a valid snapshot; mid-run
// ownership takeover MUST also cancel go test and discard the result.
func TestR4VerificationAbortedWhenOwnershipTakenDuringVerifyingCAS(t *testing.T) {
	a, _ := newPlanATestApp(t)
	root := a.eng.RootDir()
	hub := a.appHub()
	hub.RegisterWindow(a.windowID(), root)
	t.Cleanup(func() { hub.UnregisterWindow(a.windowID()) })

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r4p05\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "wtpkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "wtpkg", "pkg.go"), []byte("package wtpkg\nvar X = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTempGitRepoAt(t, root)
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init r4 p05 repo")
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	wtPath := filepath.Join(t.TempDir(), "wt-r4-ownership")
	createdWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r4-ownership",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true)
	})
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	ranMarker := filepath.Join(t.TempDir(), "go_test_ran.flag")
	testSrc := fmt.Sprintf(`package wtpkg
import (
	"os"
	"testing"
)
func TestShouldNotRunAfterTakeover(t *testing.T) {
	_ = os.WriteFile(%q, []byte("ran"), 0o600)
}
`, ranMarker)
	if err := os.WriteFile(filepath.Join(createdWT, "wtpkg", "takeover_test.go"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, createdWT, "add", "wtpkg/takeover_test.go")
	mustRunGitInDir(t, createdWT, "commit", "-m", "add takeover test")
	wtHeadSHA := git.NewRepo(createdWT).Status(context.Background()).HeadSHA

	spec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		RepoCanonicalID:     git.CanonicalPath(root),
		RepoName:            filepath.Base(root),
		Workdir:             createdWT,
		WorktreeGitDir:      gitDir,
		WorktreeInstanceID:  instID,
		Title:               "Ownership Takeover During CAS",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              branch,
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       wtHeadSHA,
		VerifyCmd:           "go test ./wtpkg",
		VerifyState:         ai.VerifyUnverified,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	a.openAgentReviewTab(spec.TargetID, false)
	rt := a.activeAgentReviewTab()

	// Synchronously register the WT in another window inside the VerifyVerifying
	// CAS Hub notification BEFORE the verification worker launches go test!
	otherWinID := "win-r4-takeover"
	t.Cleanup(func() { hub.UnregisterWindow(otherWinID) })
	var ownerChanged atomic.Bool
	unsub := hub.Subscribe(func() {
		cur := hub.Target(spec.TargetID)
		if cur != nil && cur.VerifyState == ai.VerifyVerifying && ownerChanged.CompareAndSwap(false, true) {
			hub.RegisterWindow(otherWinID, createdWT)
		}
	})
	defer unsub()

	a.runAgentDiskVerifyAsync(rt, hub.Target(spec.TargetID))

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		drainUI()
		cur := hub.Target(spec.TargetID)
		if !rt.verifying && cur != nil && cur.VerifyState != ai.VerifyVerifying && !a.hasActiveVerifyTarget(spec.TargetID, createdWT) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()

	if !ownerChanged.Load() {
		t.Fatal("expected Hub subscriber to observe VerifyVerifying CAS and transfer WT ownership")
	}
	after := hub.Target(spec.TargetID)
	if gotAccess := ai.EffectiveDeleteAccess(hub, after, a.windowID()); gotAccess != ai.AccessReadOnlyPreview {
		t.Fatalf("expected original window downgraded to AccessReadOnlyPreview, got %q", gotAccess)
	}
	if _, statErr := os.Stat(ranMarker); statErr == nil {
		t.Fatal("go test MUST NOT execute after worktree ownership was taken over during VerifyVerifying CAS")
	}
	if after == nil || after.VerifyState != ai.VerifyStale || after.ActiveVerifyOpID != "" || after.LastVerifySnapshot != nil || after.HasValidVerifySnapshot(baseSHA) {
		t.Fatalf("expected aborted verification (VerifyStale, empty opID, nil/invalid snapshot), got %+v", after)
	}
	if a.hasActiveVerifyTarget(spec.TargetID, createdWT) {
		t.Fatal("expected active verify occupancy released after ownership abort")
	}

	// Part 2: Mid-run takeover while go test is already running MUST cancel go test
	// via the temporary Hub watcher and discard results (never VerifyPassed).
	hub.UnregisterWindow(otherWinID)
	startedMarker := filepath.Join(t.TempDir(), "mid_takeover_started.flag")
	continueMarker := filepath.Join(t.TempDir(), "mid_takeover_continue.flag")
	midTestSrc := fmt.Sprintf(`package wtpkg
import (
	"os"
	"testing"
	"time"
)
func TestWaitMidTakeover(t *testing.T) {
	_ = os.WriteFile(%q, []byte("started"), 0o600)
	dl := time.Now().Add(10 * time.Second)
	for time.Now().Before(dl) {
		if _, err := os.Stat(%q); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out")
}
`, startedMarker, continueMarker)
	if err := os.WriteFile(filepath.Join(createdWT, "wtpkg", "takeover_test.go"), []byte(midTestSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, createdWT, "add", "wtpkg/takeover_test.go")
	mustRunGitInDir(t, createdWT, "commit", "-m", "add mid takeover test")
	t.Cleanup(func() { _ = os.WriteFile(continueMarker, []byte("cleanup"), 0o600) })

	a.runAgentDiskVerifyAsync(rt, hub.Target(spec.TargetID))
	startDL := time.Now().Add(25 * time.Second)
	for time.Now().Before(startDL) {
		if _, err := os.Stat(startedMarker); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(startedMarker); err != nil {
		t.Fatalf("timed out waiting for mid-run go test to start: %v", err)
	}

	// Take over WT ownership mid-run -> watcher cancels in-flight go test immediately!
	otherWinMid := "win-r4-takeover-mid"
	hub.RegisterWindow(otherWinMid, createdWT)
	t.Cleanup(func() { hub.UnregisterWindow(otherWinMid) })

	midDL := time.Now().Add(10 * time.Second)
	for time.Now().Before(midDL) {
		drainUI()
		cur := hub.Target(spec.TargetID)
		if !rt.verifying && cur != nil && cur.VerifyState != ai.VerifyVerifying {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	afterMid := hub.Target(spec.TargetID)
	if afterMid == nil || afterMid.VerifyState != ai.VerifyStale || afterMid.ActiveVerifyOpID != "" || afterMid.LastVerifySnapshot != nil {
		t.Fatalf("mid-run ownership takeover MUST cancel and discard verification, got %+v", afterMid)
	}
}

// R4 P0-6 (TestFourthAmendedOrigin): Amending the initial commit in a linked
// worktree leaves main repo HEAD unchanged while making main HEAD NOT an ancestor
// of the worktree HEAD. Verification MUST check git ancestry without short-circuiting
// on postMainHead == originBase, allow WT VerifyPassed, stamp BaseIntegrated=false,
// keep ai.CanMerge == false, and surface the unintegrated warning in the Review Tab.
func TestR4AmendedWorktreeOriginBlocksCanMergeEvenWhenMainUnchanged(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()
	hub := a.appHub()

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r4p06\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "mathx"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mathx", "add.go"), []byte("package mathx\nfunc Add(a, b int) int { return a + b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mathx", "add_test.go"), []byte("package mathx\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(1,2) != 3 { t.Fatal() } }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, root, "init", "-b", "main")
	mustRunGitInDir(t, root, "config", "user.name", "Gode Test")
	mustRunGitInDir(t, root, "config", "user.email", "test@gode.local")
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "initial commit")
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	wtPath := filepath.Join(t.TempDir(), "wt-r4-amended")
	createdWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r4-amended",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true)
	})
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	// Amend the initial commit inside the worktree while main repo HEAD stays unchanged!
	if err := os.WriteFile(filepath.Join(createdWT, "amended.txt"), []byte("rewritten root history\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, createdWT, "add", "amended.txt")
	mustRunGitInDir(t, createdWT, "commit", "--amend", "-m", "amended initial commit")

	mainHeadNow := git.NewRepo(root).Status(context.Background()).HeadSHA
	wtHeadSHA := git.NewRepo(createdWT).Status(context.Background()).HeadSHA
	if mainHeadNow != baseSHA {
		t.Fatalf("expected main repo HEAD unchanged: got %q want %q", mainHeadNow, baseSHA)
	}
	if wtHeadSHA == "" || wtHeadSHA == baseSHA {
		t.Fatalf("expected amended worktree HEAD to differ from baseSHA: wt=%q base=%q", wtHeadSHA, baseSHA)
	}
	if isGitAncestor(context.Background(), createdWT, mainHeadNow, wtHeadSHA) {
		t.Fatalf("expected git merge-base --is-ancestor(%q, %q) == false after amend", mainHeadNow, wtHeadSHA)
	}

	wtSpec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		RepoCanonicalID:     git.CanonicalPath(root),
		RepoName:            filepath.Base(root),
		Workdir:             createdWT,
		WorktreeGitDir:      gitDir,
		WorktreeInstanceID:  instID,
		Title:               "Amended Origin WT",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              branch,
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       wtHeadSHA,
		VerifyCmd:           "go test ./mathx",
		VerifyState:         ai.VerifyUnverified,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := hub.UpsertTargetCASRun(wtSpec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(wtSpec.TargetID) })

	a.openAgentReviewTab(wtSpec.TargetID, false)
	rt := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rt, hub.Target(wtSpec.TargetID))

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		drainUI()
		cur := hub.Target(wtSpec.TargetID)
		if cur != nil && cur.VerifyState != ai.VerifyVerifying && !rt.verifying {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()

	after := hub.Target(wtSpec.TargetID)
	if after == nil {
		t.Fatal("expected target in hub after verify")
	}
	if after.VerifyState != ai.VerifyPassed {
		t.Fatalf("expected worktree tests to pass as VerifyPassed, got %+v (actionErr=%q)", after, rt.actionErr)
	}
	if after.BaseIntegrated == nil || *after.BaseIntegrated {
		t.Fatalf("expected TargetSpec.BaseIntegrated == false after amended origin, got %v", after.BaseIntegrated)
	}
	if after.LastVerifySnapshot == nil || after.LastVerifySnapshot.BaseIntegrated == nil || *after.LastVerifySnapshot.BaseIntegrated {
		t.Fatalf("expected LastVerifySnapshot.BaseIntegrated == false, got %+v", after.LastVerifySnapshot)
	}
	if after.UnmergedCommits <= 0 {
		t.Fatalf("expected UnmergedCommits > 0 on amended worktree so CanMerge is gated by BaseIntegrated, got %d", after.UnmergedCommits)
	}
	if ai.CanMerge(after, ai.AccessManage, mainHeadNow, 0) {
		t.Fatalf("ai.CanMerge MUST be false when main HEAD is not an ancestor of worktree HEAD, even when main HEAD == originBase! spec=%+v", after)
	}

	// Render Review Tab UI and confirm merge-ready pill is hidden while unintegrated warning is shown.
	tt.Frame()
	texts := tt.Texts()
	if hasTextContaining(texts, "分支已就绪") {
		t.Fatalf("Review Tab MUST NOT show '分支已就绪' when BaseIntegrated is false; texts=%v", texts)
	}
	if !hasTextContaining(texts, "未整合") {
		t.Fatalf("expected Review Tab to show unintegrated base warning; texts=%v", texts)
	}
}

// =============================================================================
// Round-5 Review Regression Tests (P0-1, P0-3, P0-4, P1-2)
// =============================================================================

// R5 P0-1 (TestFifthLegacyTargetActions): Legacy unstamped worktree targets
// (empty WorktreeInstanceID) MUST remain strictly read-only in Review & Delete:
//   - Cannot run go test verification on a replacement worktree at the same path/branch
//   - Cannot open delete modal or delete a replacement worktree on disk
//   - Missing-dir metadata-only cleanup IS still allowed
//   - Explicit user rebind ("确认重绑当前工作树" / rebindLegacyWorktreeTarget) stamps
//     both Session and TargetSpec and restores verify & delete!
func TestR5LegacyUnstampedWorktreeTargetCannotVerifyOrDeleteReplacementWorktree(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()
	hub := a.appHub()
	canonRoot := git.CanonicalPath(root)

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r5p01\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "wtpkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "wtpkg", "pkg.go"), []byte("package wtpkg\nvar X = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTempGitRepoAt(t, root)
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init r5 p01 repo")
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	// 1. Create original pre-upgrade linked worktree WITHOUT stamping WorktreeInstanceID.
	wtPath := filepath.Join(t.TempDir(), "wt-r5-legacy")
	origWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r5-legacy",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create orig worktree: %v", err)
	}
	oldGitDir, err := ai.VerifyWorktreeIdentity(origWT, root, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity(orig): %v", err)
	}

	sess := ai.NewDraftSession(origWT, "stub-r5", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
	sess.BoundIsWorktree = true
	sess.BoundRepoRoot = canonRoot
	sess.BoundWorkdir = origWT
	sess.BoundWorktreeGitDir = oldGitDir
	sess.BoundWorktreeBranch = "agent/r5-legacy"
	sess.BoundWorktreeInstanceID = "" // pre-upgrade legacy unstamped!
	sess.Messages = []ai.Message{{Role: "user", Text: "legacy turn"}}
	a.ai.mgr.PutSession(sess)

	legacySpec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		SessionID:           sess.ID,
		RepoCanonicalID:     canonRoot,
		RepoName:            filepath.Base(canonRoot),
		Workdir:             origWT,
		WorktreeGitDir:      oldGitDir,
		WorktreeInstanceID:  "", // legacy unstamped!
		Title:               "Legacy Unstamped WT",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              "agent/r5-legacy",
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       baseSHA,
		VerifyCmd:           "go test ./wtpkg",
		VerifyState:         ai.VerifyUnverified,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := hub.UpsertTargetCASRun(legacySpec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(legacySpec.TargetID) })

	// 2. Remove original worktree and create a REPLACEMENT worktree at the EXACT SAME
	// path & branch, stamped with a brand-new instance ID and containing a test file.
	if err := git.NewRepo(root).RemoveWorktree(context.Background(), origWT, true); err != nil {
		t.Fatalf("remove orig worktree: %v", err)
	}
	mustRunGitInDir(t, root, "worktree", "add", origWT, "agent/r5-legacy")
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), origWT, true)
	})
	_, replacementInstID, _, err := ai.StampWorktreeInstanceID(origWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID(replacement): %v", err)
	}
	ranMarker := filepath.Join(t.TempDir(), "legacy_verify_ran.flag")
	testSrc := fmt.Sprintf(`package wtpkg
import (
	"os"
	"testing"
)
func TestReplacementMarker(t *testing.T) {
	_ = os.WriteFile(%q, []byte("ran"), 0o600)
}
`, ranMarker)
	testFile := filepath.Join(origWT, "wtpkg", "replace_test.go")
	if err := os.WriteFile(testFile, []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, origWT, "add", "wtpkg/replace_test.go")
	mustRunGitInDir(t, origWT, "commit", "-m", "commit test in replacement worktree")

	// 3. Review Tab shows read-only legacy warning & explicit rebind button, hides Verify,
	// and never backfills WorktreeInstanceID during refresh.
	a.openAgentReviewTab(legacySpec.TargetID, true)
	rt := a.activeAgentReviewTab()
	tt.Frame()
	if cur := hub.Target(legacySpec.TargetID); cur == nil || cur.WorktreeInstanceID != "" {
		t.Fatalf("refreshAgentReviewContext MUST NOT backfill empty WorktreeInstanceID, got %+v", cur)
	}
	texts := tt.Texts()
	if !hasTextContaining(texts, "历史工作树目标缺少原实例标识") || !hasTextContaining(texts, "确认重绑当前工作树") {
		t.Fatalf("expected legacy read-only banner and explicit rebind button; texts=%v", texts)
	}
	if hasTextContaining(texts, "运行验证") {
		t.Fatalf("legacy unstamped worktree MUST hide Verify action; texts=%v", texts)
	}

	// 4. Attempting verification directly MUST fail closed WITHOUT running go test!
	a.runAgentDiskVerifyAsync(rt, hub.Target(legacySpec.TargetID))
	drainUI()
	if !strings.Contains(rt.actionErr, "历史工作树目标缺少原实例标识") {
		t.Fatalf("expected legacy unstamped verify error, got %q", rt.actionErr)
	}
	if _, statErr := os.Stat(ranMarker); statErr == nil {
		t.Fatal("go test MUST NOT execute for legacy unstamped worktree target")
	}
	if cur := hub.Target(legacySpec.TargetID); cur == nil || cur.VerifyState == ai.VerifyPassed || cur.LastVerifySnapshot != nil {
		t.Fatalf("legacy target must not gain verification snapshot, got %+v", cur)
	}

	// 5. Attempting deletion (modal AND direct confirm) MUST fail closed, NEVER populate
	// deleteConfirm.WorktreeInstanceID from disk, and leave replacement worktree intact!
	a.agents.deleteConfirm = ai.DeleteWorktreeConfirmation{}
	a.openDeleteWorktreeModal(legacySpec.TargetID)
	if a.agents.deleteModalOpen {
		t.Fatal("openDeleteWorktreeModal MUST refuse to open for legacy unstamped worktree when directory exists")
	}
	if a.agents.deleteConfirm.WorktreeInstanceID != "" {
		t.Fatalf("deleteConfirm.WorktreeInstanceID MUST NOT be populated from disk, got %q", a.agents.deleteConfirm.WorktreeInstanceID)
	}
	a.agents.deleteTargetID = legacySpec.TargetID
	a.agents.deleteConfirm = ai.NewDeleteWorktreeConfirmation(hub.Target(legacySpec.TargetID), false)
	a.confirmDeleteAgentWorktree()
	if !strings.Contains(a.agents.deleteErr, "历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑") {
		t.Fatalf("expected legacy delete refusal error, got %q", a.agents.deleteErr)
	}
	if _, statErr := os.Stat(testFile); statErr != nil {
		t.Fatalf("replacement worktree MUST survive blocked legacy deletion intact: %v", statErr)
	}

	// 6. Missing-dir metadata-only cleanup IS still allowed for legacy unstamped targets.
	missingLegacy := &ai.TargetSpec{
		TargetID:           ai.NewTargetID(),
		RunID:              ai.NewRunID(),
		Version:            1,
		RepoCanonicalID:    canonRoot,
		RepoName:           filepath.Base(canonRoot),
		Workdir:            filepath.Join(t.TempDir(), "already-gone-legacy-wt"),
		WorktreeInstanceID: "",
		Title:              "Missing Legacy WT",
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailMissing,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		Branch:             "agent/r5-legacy-missing",
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}
	if err := hub.UpsertTargetCASRun(missingLegacy, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(missingLegacy.TargetID) })
	a.openDeleteWorktreeModal(missingLegacy.TargetID)
	if !a.agents.deleteModalOpen || a.agents.deleteConfirm.Availability != ai.AvailMissing || a.agents.deleteConfirm.WorktreeInstanceID != "" {
		t.Fatalf("expected missing legacy target to allow metadata-only modal, open=%v confirm=%+v", a.agents.deleteModalOpen, a.agents.deleteConfirm)
	}
	a.confirmDeleteAgentWorktree()
	if gotMissing := hub.Target(missingLegacy.TargetID); gotMissing == nil || gotMissing.CleanupState != ai.CleanupCleaned || gotMissing.LandState != ai.LandAbandoned {
		t.Fatalf("expected missing legacy metadata cleanup to succeed, got %+v", gotMissing)
	}

	// 7. Explicit user rebind ("确认重绑当前工作树") syncs Session + TargetSpec and restores verify & delete!
	if err := tt.Click("确认重绑当前工作树"); err != nil {
		t.Fatalf("click rebind button: %v", err)
	}
	tt.Frame()
	rebound := hub.Target(legacySpec.TargetID)
	if rebound == nil || rebound.WorktreeInstanceID != replacementInstID || ai.IsLegacyUnstampedWorktreeTarget(rebound) {
		t.Fatalf("expected target rebound to %q, got %+v", replacementInstID, rebound)
	}
	reboundSess, ok := a.ai.mgr.SessionSnapshot(sess.ID)
	if !ok || reboundSess.BoundWorktreeInstanceID != replacementInstID {
		t.Fatalf("expected session rebound to %q, got ok=%v snap=%+v", replacementInstID, ok, reboundSess)
	}

	// Verification now executes and passes on the rebound worktree!
	a.runAgentDiskVerifyAsync(rt, rebound)
	verifyDL := time.Now().Add(15 * time.Second)
	for time.Now().Before(verifyDL) {
		drainUI()
		cur := hub.Target(legacySpec.TargetID)
		if !rt.verifying && cur != nil && cur.VerifyState != ai.VerifyVerifying {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if _, statErr := os.Stat(ranMarker); statErr != nil {
		t.Fatalf("expected go test to run after explicit rebind: %v", statErr)
	}
	if cur := hub.Target(legacySpec.TargetID); cur == nil || cur.VerifyState != ai.VerifyPassed {
		t.Fatalf("expected VerifyPassed after explicit rebind, got %+v (actionErr=%q)", cur, rt.actionErr)
	}

	// Delete modal now opens and safely deletes the clean rebound worktree!
	a.openDeleteWorktreeModal(legacySpec.TargetID)
	if !a.agents.deleteModalOpen || a.agents.deleteConfirm.WorktreeInstanceID != replacementInstID {
		t.Fatalf("expected delete modal open with rebound instance ID %q, open=%v confirm=%+v", replacementInstID, a.agents.deleteModalOpen, a.agents.deleteConfirm)
	}
	a.confirmDeleteAgentWorktree()
	if gotDeleted := hub.Target(legacySpec.TargetID); gotDeleted == nil || gotDeleted.CleanupState != ai.CleanupCleaned {
		t.Fatalf("expected CleanupCleaned after deleting rebound worktree, got %+v (err=%q)", gotDeleted, a.agents.deleteErr)
	}
	if _, statErr := os.Stat(origWT); !os.IsNotExist(statErr) {
		t.Fatalf("expected rebound worktree directory removed on disk, statErr=%v", statErr)
	}
}

// R5 P0-3 + P0-4 (TestFifthWakeLostAfterCAS + Pre-Launch Handle Cancel):
//  1. When another window takes over repo ownership synchronously inside the
//     ExecQueued -> ExecRunning Hub notification of a woken FIFO head, the old
//     window MUST NOT start its backend, MUST transition the woken target to
//     ExecInterrupted, and MUST release the Live write slot cleanly.
//  2. When a window closes while its liveRunHandle is still in liveRunReserved
//     (after publishing ExecRunning, before entering SendPromptWait),
//     releaseWindowLiveSchedulerWithMgr cancels the handle pre-launch, releases
//     the slot for Window B, and Window A NEVER starts its backend.
func TestR5WokenLiveHeadLostOwnershipAfterCASRefusesLaunch(t *testing.T) {
	sharedHub := ai.NewHub(t.TempDir())
	t.Cleanup(ai.SetGlobalHubForTest(sharedHub))

	winA, _ := newRailTestApp(t)
	repoDir := winA.eng.RootDir()
	initTempGitRepoAt(t, repoDir)
	canonRepo := git.CanonicalPath(repoDir)

	engB, err := engine.New(repoDir, "test")
	if err != nil {
		t.Fatal(err)
	}
	winB := NewApp(engB, "", filepath.Join(t.TempDir(), "settings.json"))
	t.Cleanup(func() {
		winB.stopAllTimers()
		winB.closePlugins()
		winB.ai.mgr.Close()
		winB.cleanupPerAppCaches()
		engB.Close()
	})
	winA.ai.delegationHub = sharedHub
	winB.ai.delegationHub = sharedHub
	otherDir := t.TempDir()

	// Ensure winA starts as sole owner of canonRepo.
	sharedHub.UnregisterWindow(winB.windowID())
	sharedHub.RegisterWindow(winA.windowID(), canonRepo)
	t.Cleanup(func() {
		sharedHub.UnregisterWindow(winA.windowID())
		sharedHub.UnregisterWindow(winB.windowID())
	})

	prevHook := findWindowAppByIDHook
	findWindowAppByIDHook = func(winID string) *App {
		switch winID {
		case winA.windowID():
			return winA
		case winB.windowID():
			return winB
		default:
			return nil
		}
	}
	t.Cleanup(func() { findWindowAppByIDHook = prevHook })

	var wokenARan atomic.Int32
	var winBRan atomic.Int32
	winA.ai.mgr.RegisterBackend(&planAR2StubBackend{
		id: "stub-r5-wake",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			wokenARan.Add(1)
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	})
	winB.ai.mgr.RegisterBackend(&planAR2StubBackend{
		id: "stub-r5-wake",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			winBRan.Add(1)
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	})

	sessWake := ai.NewDraftSession(canonRepo, "stub-r5-wake", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	winA.ai.mgr.PutSession(sessWake)

	now := time.Now()
	specHold := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         canonRepo,
		Title:           "Initial Holder",
		Provider:        "stub-r5-wake",
		Location:        ai.LocationLive,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	specWake := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       sessWake.ID,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         canonRepo,
		Title:           "Queued Wake Head",
		Provider:        "stub-r5-wake",
		Location:        ai.LocationLive,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecQueued,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := sharedHub.UpsertTargetCASRun(specHold, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := sharedHub.UpsertTargetCASRun(specWake, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sharedHub.RemoveTarget(specHold.TargetID)
		sharedHub.RemoveTarget(specWake.TargetID)
	})

	sched := sharedHub.Scheduler()
	if granted, _ := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: specHold.TargetID, RunID: specHold.RunID, OwnerWindowID: winA.windowID(),
	}); !granted {
		t.Fatal("expected specHold to acquire Live write slot")
	}
	if granted, pos := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: specWake.TargetID, RunID: specWake.RunID, SessionID: sessWake.ID, Prompt: "woken after CAS takeover", OwnerWindowID: winA.windowID(),
	}); granted || pos != 1 {
		t.Fatalf("expected specWake queued at #1, got granted=%v pos=%d", granted, pos)
	}

	// Synchronously transfer ownership of canonRepo from winA to winB INSIDE
	// the ExecQueued -> ExecRunning Hub notification!
	var tookOver atomic.Bool
	unsub := sharedHub.Subscribe(func() {
		cur := sharedHub.Target(specWake.TargetID)
		if cur != nil && cur.ExecState == ai.ExecRunning && tookOver.CompareAndSwap(false, true) {
			sharedHub.RegisterWindow(winA.windowID(), otherDir)
			sharedHub.RegisterWindow(winB.windowID(), canonRepo)
		}
	})
	defer unsub()

	nextEntry, ok := sched.CompleteRunAndTakeNext(canonRepo, specHold.TargetID, specHold.RunID)
	if !ok || nextEntry == nil || nextEntry.TargetID != specWake.TargetID {
		t.Fatalf("expected specWake woken as next entry, got (%+v, %v)", nextEntry, ok)
	}
	dispatchWokenLiveWriteEntry(sharedHub, winA, canonRepo, nextEntry)

	if !tookOver.Load() {
		t.Fatal("expected Hub subscriber to observe ExecQueued -> ExecRunning CAS and transfer ownership")
	}
	time.Sleep(100 * time.Millisecond)
	if wokenARan.Load() != 0 {
		t.Fatalf("old window MUST NEVER start backend after losing ownership during ExecQueued -> ExecRunning CAS; got %d calls", wokenARan.Load())
	}
	afterWake := sharedHub.Target(specWake.TargetID)
	if afterWake == nil || afterWake.ExecState != ai.ExecInterrupted {
		t.Fatalf("expected woken target transitioned to ExecInterrupted after post-CAS ownership loss, got %+v", afterWake)
	}
	if holder := sched.Holder(canonRepo); holder != "" {
		t.Fatalf("expected Live write slot released after post-CAS ownership abort, got holder=%q", holder)
	}

	// Part 2 (P0-3 pre-launch close): Reserve a liveRunHandle on winB, publish
	// ExecRunning, and close winB + releaseWindowLiveSchedulerWithMgr inside the
	// synchronous Hub notification BEFORE launchLiveTargetAsyncWithMgr runs!
	// Window A reclaims the repo and acquires the write slot; Window B MUST NEVER
	// start its backend and MUST NOT release Window A's newly acquired slot.
	sessPreClose := ai.NewDraftSession(canonRepo, "stub-r5-wake", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
	winB.ai.mgr.PutSession(sessPreClose)
	specPreClose := &ai.TargetSpec{
		TargetID:        ai.NewTargetID(),
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       sessPreClose.ID,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         canonRepo,
		Title:           "Pre-Launch Close Target",
		Provider:        "stub-r5-wake",
		Location:        ai.LocationLive,
		Permission:      ai.PermAutomatic,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	t.Cleanup(func() { sharedHub.RemoveTarget(specPreClose.TargetID) })

	if granted, _ := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
		TargetID: specPreClose.TargetID, RunID: specPreClose.RunID, SessionID: sessPreClose.ID, OwnerWindowID: winB.windowID(),
	}); !granted {
		t.Fatal("expected winB to acquire Live write slot for pre-launch close test")
	}
	preHandle := reserveLiveRunHandle(canonRepo, specPreClose.TargetID, specPreClose.RunID, winB.windowID(), winB.ai.mgr, sessPreClose.ID, nil)

	var preCloseTriggered atomic.Bool
	var winAAcquiredAfterClose atomic.Bool
	unsubPre := sharedHub.Subscribe(func() {
		cur := sharedHub.Target(specPreClose.TargetID)
		if cur != nil && cur.ExecState == ai.ExecRunning && preCloseTriggered.CompareAndSwap(false, true) {
			winB.winClosed.Store(true)
			releaseWindowLiveSchedulerWithMgr(sharedHub, winB.windowID(), winB.ai.mgr)
			sharedHub.UnregisterWindow(winB.windowID())
			sharedHub.RegisterWindow(winA.windowID(), canonRepo)
			if grantedA, _ := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
				TargetID: "winA-new-holder", RunID: "run-a-new", OwnerWindowID: winA.windowID(),
			}); grantedA {
				winAAcquiredAfterClose.Store(true)
			}
		}
	})
	defer unsubPre()

	if err := sharedHub.UpsertTargetCASRun(specPreClose, "", 0); err != nil {
		t.Fatal(err)
	}
	// Even if winB now enters launchLiveTargetAsyncWithMgr after returning from Hub CAS,
	// its pre-launch-canceled handle MUST refuse to start SendPromptWait and MUST NOT
	// release winA-new-holder's Live write slot!
	winB.launchLiveTargetAsyncWithMgr(winB.ai.mgr, specPreClose, sessPreClose, "stub-r5-wake", "must not run", true)
	time.Sleep(150 * time.Millisecond)

	if !preCloseTriggered.Load() || !winAAcquiredAfterClose.Load() {
		t.Fatalf("expected pre-launch close & winA slot acquisition, triggered=%v acquired=%v", preCloseTriggered.Load(), winAAcquiredAfterClose.Load())
	}
	if !preHandle.isCancelRequested() {
		t.Fatal("expected preHandle marked canceled before launch")
	}
	if winBRan.Load() != 0 {
		t.Fatalf("closed window B MUST NEVER launch backend after pre-launch handle cancel, got %d calls", winBRan.Load())
	}
	if afterPre := sharedHub.Target(specPreClose.TargetID); afterPre == nil || afterPre.ExecState != ai.ExecInterrupted {
		t.Fatalf("expected specPreClose ExecInterrupted, got %+v", afterPre)
	}
	if !sched.IsActiveHolder(canonRepo, "winA-new-holder", "run-a-new") {
		t.Fatalf("winB stale cleanup MUST NOT disturb winA's newly acquired slot; holder=%+v", sched.HolderEntry(canonRepo))
	}
	sched.CompleteRunAndTakeNext(canonRepo, "winA-new-holder", "run-a-new")
}

// R5 P1-2 (TestFifthUnrelatedOwnership): Opening and closing an unrelated
// project window MUST NOT cancel or invalidate an in-flight verification on a
// different repository/worktree, while registering another window on the tested
// worktree MUST still cancel verification and mark VerifyStale.
func TestR5UnrelatedProjectWindowDoesNotCancelInFlightVerification(t *testing.T) {
	a, _ := newPlanATestApp(t)
	root := a.eng.RootDir()
	hub := a.appHub()

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r5p12\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "slowpkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "slowpkg", "pkg.go"), []byte("package slowpkg\nvar V = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTempGitRepoAt(t, root)
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init r5 p12 repo")
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	wtPath := filepath.Join(t.TempDir(), "wt-r5-unrelated")
	createdWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r5-unrelated",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true)
	})
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	startedMarker := filepath.Join(t.TempDir(), "r5_verify_started.flag")
	continueMarker := filepath.Join(t.TempDir(), "r5_verify_continue.flag")
	slowTestSrc := `package slowpkg
import (
	"os"
	"testing"
	"time"
)
func TestWaitForMarker(t *testing.T) {
	if m := os.Getenv("GODE_R5_START_MARKER"); m != "" {
		_ = os.WriteFile(m, []byte("started"), 0o600)
	}
	cont := os.Getenv("GODE_R5_CONT_MARKER")
	dl := time.Now().Add(15 * time.Second)
	for time.Now().Before(dl) {
		if cont != "" {
			if _, err := os.Stat(cont); err == nil {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for continue marker")
}
`
	if err := os.WriteFile(filepath.Join(createdWT, "slowpkg", "wait_test.go"), []byte(slowTestSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, createdWT, "add", "slowpkg/wait_test.go")
	mustRunGitInDir(t, createdWT, "commit", "-m", "add synchronized verification test")
	wtHeadSHA := git.NewRepo(createdWT).Status(context.Background()).HeadSHA

	spec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		RepoCanonicalID:     git.CanonicalPath(root),
		RepoName:            filepath.Base(root),
		Workdir:             createdWT,
		WorktreeGitDir:      gitDir,
		WorktreeInstanceID:  instID,
		Title:               "R5 Per-Root Epoch Verify",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              branch,
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       wtHeadSHA,
		VerifyCmd:           "go test ./slowpkg",
		VerifyState:         ai.VerifyUnverified,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	a.openAgentReviewTab(spec.TargetID, false)
	rt := a.activeAgentReviewTab()

	// 1. Experimental group: opening & closing an UNRELATED project window mid-run
	// MUST NOT cancel or invalidate verification -> VerifyPassed!
	t.Setenv("GODE_R5_START_MARKER", startedMarker)
	t.Setenv("GODE_R5_CONT_MARKER", continueMarker)
	t.Cleanup(func() { _ = os.WriteFile(continueMarker, []byte("cleanup"), 0o600) })

	a.runAgentDiskVerifyAsync(rt, hub.Target(spec.TargetID))
	startDL := time.Now().Add(25 * time.Second)
	for time.Now().Before(startDL) {
		if _, err := os.Stat(startedMarker); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(startedMarker); err != nil {
		t.Fatalf("timed out waiting for go test start marker: %v", err)
	}

	unrelatedDir := t.TempDir()
	unrelatedWin := "win-r5-unrelated-project"
	hub.RegisterWindow(unrelatedWin, unrelatedDir)
	time.Sleep(50 * time.Millisecond)
	hub.UnregisterWindow(unrelatedWin)

	if err := os.WriteFile(continueMarker, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	doneDL := time.Now().Add(15 * time.Second)
	for time.Now().Before(doneDL) {
		drainUI()
		cur := hub.Target(spec.TargetID)
		if !rt.verifying && cur != nil && cur.VerifyState != ai.VerifyVerifying {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	afterUnrelated := hub.Target(spec.TargetID)
	if afterUnrelated == nil || afterUnrelated.VerifyState != ai.VerifyPassed || afterUnrelated.LastVerifySnapshot == nil {
		t.Fatalf("unrelated project window MUST NOT cancel verification; got %+v (actionErr=%q)", afterUnrelated, rt.actionErr)
	}

	// 2. Control group: registering another window on the tested worktree mid-run
	// MUST still cancel go test immediately and mark VerifyStale!
	_ = os.Remove(startedMarker)
	_ = os.Remove(continueMarker)
	a.runAgentDiskVerifyAsync(rt, hub.Target(spec.TargetID))
	startDL2 := time.Now().Add(25 * time.Second)
	for time.Now().Before(startDL2) {
		if _, err := os.Stat(startedMarker); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(startedMarker); err != nil {
		t.Fatalf("timed out waiting for control-group go test start marker: %v", err)
	}

	takeoverWin := "win-r5-wt-takeover"
	hub.RegisterWindow(takeoverWin, createdWT)
	t.Cleanup(func() { hub.UnregisterWindow(takeoverWin) })

	doneDL2 := time.Now().Add(10 * time.Second)
	for time.Now().Before(doneDL2) {
		drainUI()
		cur := hub.Target(spec.TargetID)
		if !rt.verifying && cur != nil && cur.VerifyState != ai.VerifyVerifying {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	afterTakeover := hub.Target(spec.TargetID)
	if afterTakeover == nil || afterTakeover.VerifyState != ai.VerifyStale || afterTakeover.ActiveVerifyOpID != "" || afterTakeover.LastVerifySnapshot != nil {
		t.Fatalf("taking over tested worktree mid-run MUST cancel and mark VerifyStale; got %+v", afterTakeover)
	}
}

// =============================================================================
// Round-6 Review Regression Tests (P0-1, P0-2, P0-6, P1-1, P1-2)
// =============================================================================

// R6 P0-1 + P0-2 (TestSixthRebindAfterTargetSwitch & TestSixthRebindHubFailure):
//  1. Switching a Hub target via ReplaceTargetRun to a new RunID, new SessionID,
//     and a second real worktree before Hub commit causes the old pinned (and
//     unpinned) rebind request to return an error, leaves the new run's RunID,
//     SessionID, and Workdir 100% untouched, and leaves the old session unstamped.
//  2. A Hub persistence failure during rebind rolls back SessionStore and leaves
//     both in-memory Session and Hub unstamped.
func TestR6RebindAfterTargetSwitchRefusesOverwriteOfNewRunWorkdir(t *testing.T) {
	a, _ := newPlanATestApp(t)
	root := a.eng.RootDir()
	hub := a.appHub()
	canonRoot := git.CanonicalPath(root)
	initTempGitRepoAt(t, root)
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	// 1. Create worktree #1 (legacy unstamped) and replace it at the same path/branch.
	wt1Path := filepath.Join(t.TempDir(), "wt-r6-old")
	wt1, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wt1Path,
		Branch:  "agent/r6-old",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create wt1: %v", err)
	}
	oldGitDir, err := ai.VerifyWorktreeIdentity(wt1, root, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity(wt1): %v", err)
	}
	if err := git.NewRepo(root).RemoveWorktree(context.Background(), wt1, true); err != nil {
		t.Fatalf("remove orig wt1: %v", err)
	}
	mustRunGitInDir(t, root, "worktree", "add", wt1, "agent/r6-old")
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), wt1, true)
	})
	_, wt1ReplacementInst, _, err := ai.StampWorktreeInstanceID(wt1, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID(wt1): %v", err)
	}

	// 2. Create a second real worktree #2 for the switched run.
	wt2Path := filepath.Join(t.TempDir(), "wt-r6-new")
	wt2, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wt2Path,
		Branch:  "agent/r6-new",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create wt2: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), wt2, true)
	})
	wt2GitDir, wt2Inst, wt2Branch, err := ai.StampWorktreeInstanceID(wt2, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID(wt2): %v", err)
	}

	sessOld := ai.NewDraftSession(wt1, "stub-r6", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
	sessOld.BoundIsWorktree = true
	sessOld.BoundRepoRoot = canonRoot
	sessOld.BoundWorkdir = wt1
	sessOld.BoundWorktreeGitDir = oldGitDir
	sessOld.BoundWorktreeBranch = "agent/r6-old"
	sessOld.BoundWorktreeInstanceID = "" // legacy unstamped
	sessOld.Messages = []ai.Message{{Role: "user", Text: "legacy turn"}}
	a.ai.mgr.PutSession(sessOld)

	sessNew := ai.NewDraftSession(wt2, "stub-r6", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
	sessNew.BoundIsWorktree = true
	sessNew.BoundRepoRoot = canonRoot
	sessNew.BoundWorkdir = wt2
	sessNew.BoundWorktreeGitDir = wt2GitDir
	sessNew.BoundWorktreeBranch = wt2Branch
	sessNew.BoundWorktreeInstanceID = wt2Inst
	sessNew.Messages = []ai.Message{{Role: "user", Text: "new run turn"}}
	a.ai.mgr.PutSession(sessNew)

	targetID := ai.NewTargetID()
	runOld := ai.NewRunID()
	runNew := ai.NewRunID()
	specOld := &ai.TargetSpec{
		TargetID:            targetID,
		RunID:               runOld,
		Version:             1,
		SessionID:           sessOld.ID,
		RepoCanonicalID:     canonRoot,
		RepoName:            filepath.Base(canonRoot),
		Workdir:             wt1,
		WorktreeGitDir:      oldGitDir,
		WorktreeInstanceID:  "",
		Title:               "R6 Target Switch",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              "agent/r6-old",
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       baseSHA,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := hub.UpsertTargetCASRun(specOld, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(targetID) })

	// Capture old UI pin BEFORE target switches.
	oldPin := worktreeRebindPin{
		TargetID:           targetID,
		RunID:              runOld,
		SessionID:          sessOld.ID,
		Version:            specOld.Version,
		HasVersionPin:      true,
		Workdir:            wt1,
		RepoRoot:           canonRoot,
		ExpectedInstanceID: wt1ReplacementInst,
	}

	// Legitimately switch targetID via ReplaceTargetRun to runNew, sessNew, and wt2.
	specNew := specOld.Clone()
	specNew.RunID = runNew
	specNew.Version = specOld.Version + 1
	specNew.SessionID = sessNew.ID
	specNew.Workdir = wt2
	specNew.WorktreeGitDir = wt2GitDir
	specNew.WorktreeInstanceID = wt2Inst
	specNew.Branch = wt2Branch
	specNew.UpdatedAt = time.Now()
	if err := hub.ReplaceTargetRun(specNew, runOld, specOld.Version); err != nil {
		t.Fatalf("ReplaceTargetRun: %v", err)
	}

	// Old pinned rebind MUST fail, leave new run's RunID/SessionID/Workdir untouched,
	// and leave old session unstamped.
	if err := a.rebindLegacyWorktreeTargetWithPin(oldPin); err == nil {
		t.Fatal("expected old pinned rebind to fail after ReplaceTargetRun")
	}
	afterPin := hub.Target(targetID)
	if afterPin == nil || afterPin.RunID != runNew || afterPin.SessionID != sessNew.ID || !sameWorkspaceDir(afterPin.Workdir, wt2) || afterPin.WorktreeInstanceID != wt2Inst || afterPin.Version != specNew.Version {
		t.Fatalf("new run in Hub MUST remain 100%% untouched after stale pinned rebind; got %+v", afterPin)
	}
	if oldSnap, ok := a.ai.mgr.SessionSnapshot(sessOld.ID); !ok || oldSnap.BoundWorktreeInstanceID != "" {
		t.Fatalf("old session MUST remain unstamped after rejected pinned rebind; ok=%v snap=%+v", ok, oldSnap)
	}

	// Unpinned rebind for old session MUST ALSO fail and leave new run + old session untouched.
	if err := a.rebindLegacyWorktreeTarget(targetID, sessOld.ID); err == nil {
		t.Fatal("expected unpinned rebind for old session to fail after ReplaceTargetRun")
	}
	afterUnpinned := hub.Target(targetID)
	if afterUnpinned == nil || afterUnpinned.RunID != runNew || afterUnpinned.SessionID != sessNew.ID || !sameWorkspaceDir(afterUnpinned.Workdir, wt2) || afterUnpinned.Version != specNew.Version {
		t.Fatalf("new run in Hub MUST remain untouched after unpinned stale rebind; got %+v", afterUnpinned)
	}
	if oldSnap, ok := a.ai.mgr.SessionSnapshot(sessOld.ID); !ok || oldSnap.BoundWorktreeInstanceID != "" {
		t.Fatalf("old session MUST remain unstamped after unpinned stale rebind; ok=%v snap=%+v", ok, oldSnap)
	}

	// 3. Verify Hub persistence failure rolls back SessionStore & in-memory Session (P0-1).
	failHubDir := t.TempDir()
	failHub := ai.NewHub(failHubDir)
	failHub.RegisterWindow(a.windowID(), canonRoot)
	prevDelHub := a.ai.delegationHub
	a.ai.delegationHub = failHub
	t.Cleanup(func() {
		a.ai.delegationHub = prevDelHub
		failHub.UnregisterWindow(a.windowID())
	})

	sessFail := ai.NewDraftSession(wt1, "stub-r6", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
	sessFail.BoundIsWorktree = true
	sessFail.BoundRepoRoot = canonRoot
	sessFail.BoundWorkdir = wt1
	sessFail.BoundWorktreeGitDir = oldGitDir
	sessFail.BoundWorktreeBranch = "agent/r6-old"
	sessFail.BoundWorktreeInstanceID = ""
	sessFail.Messages = []ai.Message{{Role: "user", Text: "persisted legacy turn"}}
	a.ai.mgr.PutSession(sessFail)
	if err := a.ai.mgr.Store().Save(sessFail); err != nil {
		t.Fatalf("Store().Save(sessFail): %v", err)
	}

	failSpec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		SessionID:           sessFail.ID,
		RepoCanonicalID:     canonRoot,
		RepoName:            filepath.Base(canonRoot),
		Workdir:             wt1,
		WorktreeGitDir:      oldGitDir,
		WorktreeInstanceID:  "",
		Title:               "R6 Hub Failure Rollback",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              "agent/r6-old",
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       baseSHA,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := failHub.UpsertTargetCASRun(failSpec, "", 0); err != nil {
		t.Fatal(err)
	}

	// Inject Hub targets.json persistence failure by replacing targets.json with a directory.
	targetsPath := filepath.Join(failHubDir, "targets.json")
	if err := os.Remove(targetsPath); err != nil {
		t.Fatalf("remove targets.json: %v", err)
	}
	if err := os.Mkdir(targetsPath, 0o755); err != nil {
		t.Fatalf("mkdir targets.json blocker: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(targetsPath) })

	if err := a.rebindLegacyWorktreeTarget(failSpec.TargetID, sessFail.ID); err == nil {
		t.Fatal("expected rebind to fail when Hub targets.json persistence fails")
	}
	if gotHub := failHub.Target(failSpec.TargetID); gotHub == nil || gotHub.WorktreeInstanceID != "" {
		t.Fatalf("Hub target MUST remain unstamped after failed persist; got %+v", gotHub)
	}
	if gotMem, ok := a.ai.mgr.SessionSnapshot(sessFail.ID); !ok || gotMem.BoundWorktreeInstanceID != "" {
		t.Fatalf("in-memory session MUST remain unstamped after Hub commit failure; ok=%v snap=%+v", ok, gotMem)
	}
	// Reload directly from SessionStore on disk to verify on-disk rollback!
	if loaded, loadErr := a.ai.mgr.Store().Load(wt1, sessFail.ID); loadErr != nil {
		t.Fatalf("Store().Load(sessFail): %v", loadErr)
	} else if loaded == nil || loaded.BoundWorktreeInstanceID != "" {
		t.Fatalf("on-disk SessionStore MUST be rolled back to unstamped after Hub failure; got %+v", loaded)
	}
}

type r6RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r6RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// R6 P1-1 (TestSixthRebindUI): Queue follow-up prompts with attachments while
// running in an isolated worktree -> rebuild the worktree to invalidate binding
// -> click "确认重绑当前工作树" in the 1600x1000 headless Review Tab -> assert
// "待重新确认的旧指令" card remains visible in Review Tab AFTER rebind succeeded
// with attachment source notice, preserves existing composer draft, restores
// text-only via "恢复到输入框" and text+attachments via "确认保留附件并恢复",
// and removes each entry only after composer update succeeds.
func TestR6ReviewTabShowsPendingReconfirmEntriesAfterRebindAndRecoversWithoutLosingDraft(t *testing.T) {
	a, _ := newPlanATestApp(t)
	a.eng.ConfigureLSPs(nil)
	tt := ui.NewTester(a.view, 1600, 1000)

	root := a.eng.RootDir()
	hub := a.appHub()
	canonRoot := git.CanonicalPath(root)
	initTempGitRepoAt(t, root)
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	wtPath := filepath.Join(t.TempDir(), "wt-r6-rebind-ui")
	origWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r6-rebind-ui",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create orig worktree: %v", err)
	}
	oldGitDir, oldInstID, oldBranch, err := ai.StampWorktreeInstanceID(origWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID(orig): %v", err)
	}
	oldNotePath := filepath.Join(origWT, "old_note.txt")
	if err := os.WriteFile(oldNotePath, []byte("from old worktree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keepAttPath := filepath.Join(origWT, "keep_att.go")
	if err := os.WriteFile(keepAttPath, []byte("package keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	turnStarted := make(chan struct{})
	turnRelease := make(chan struct{})
	var turnCalls atomic.Int32
	mockClient := &http.Client{
		Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if turnCalls.Add(1) == 1 {
				close(turnStarted)
				select {
				case <-turnRelease:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			body := "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
	}
	a.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "stub-r6-rebind-ui", BaseURL: "http://example.invalid", Model: "test"},
		Service:    a.eng,
		Broker:     a.ai.mgr.Broker(),
		HTTPClient: mockClient,
	})

	sess := ai.NewDraftSession(origWT, "stub-r6-rebind-ui", ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalReview)
	sess.BoundIsWorktree = true
	sess.BoundRepoRoot = canonRoot
	sess.BoundWorkdir = origWT
	sess.BoundWorktreeGitDir = oldGitDir
	sess.BoundWorktreeInstanceID = oldInstID
	sess.BoundWorktreeBranch = oldBranch
	a.ai.mgr.PutSession(sess)

	spec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		SessionID:           sess.ID,
		RepoCanonicalID:     canonRoot,
		RepoName:            filepath.Base(canonRoot),
		Workdir:             origWT,
		WorktreeGitDir:      oldGitDir,
		WorktreeInstanceID:  oldInstID,
		Title:               "R6 Pending Reconfirm UI",
		Provider:            "stub-r6-rebind-ui",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecRunning,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              oldBranch,
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       baseSHA,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	// 1. Start a worktree turn and enqueue 2 follow-up prompts with file attachments while running.
	turnDone := make(chan error, 1)
	go func() {
		turnDone <- a.ai.mgr.SendPromptInWorktreeWait(context.Background(), sess, "stub-r6-rebind-ui", "initial turn", nil, origWT)
	}()
	select {
	case <-turnStarted:
	case err := <-turnDone:
		t.Fatalf("initial worktree turn exited before starting: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for initial worktree turn to start")
	}

	if !a.ai.mgr.QueueFollowUp(sess.ID, "queued follow-up text only", ai.ContextAttachment{
		Kind:  "file",
		Label: "old_note.txt",
		Path:  oldNotePath,
	}) {
		t.Fatal("expected first QueueFollowUp to succeed while turn is active")
	}
	if !a.ai.mgr.QueueFollowUp(sess.ID, "queued follow-up with confirmed attachment", ai.ContextAttachment{
		Kind:  "file",
		Label: "keep_att.go",
		Path:  keepAttPath,
	}) {
		t.Fatal("expected second QueueFollowUp to succeed while turn is active")
	}

	// 2. Rebuild the worktree on disk at the exact same path & branch so binding becomes invalid.
	if err := git.NewRepo(root).RemoveWorktree(context.Background(), origWT, true); err != nil {
		t.Fatalf("remove orig worktree: %v", err)
	}
	mustRunGitInDir(t, root, "worktree", "add", origWT, oldBranch)
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), origWT, true)
	})
	_, newInstID, _, err := ai.StampWorktreeInstanceID(origWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID(replacement): %v", err)
	}
	if newInstID == oldInstID {
		t.Fatalf("expected replacement worktree to get a new instance ID, got same %q", newInstID)
	}

	// Release initial turn -> queued prompts must be isolated into PendingReconfirmEntries (never auto-run).
	close(turnRelease)
	select {
	case <-turnDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for initial turn to exit")
	}
	<-a.ai.mgr.SessionExitChan(sess.ID)
	if cur := hub.Target(spec.TargetID); cur != nil {
		doneSpec := cur.Clone()
		doneSpec.ExecState = ai.ExecCompleted
		doneSpec.Version = cur.Version + 1
		if err := hub.UpsertTargetCASRun(doneSpec, cur.RunID, cur.Version); err != nil {
			t.Fatalf("mark target completed after initial turn: %v", err)
		}
	}
	if turnCalls.Load() != 1 {
		t.Fatalf("queued prompts MUST NOT auto-run after worktree replacement; got %d turn calls", turnCalls.Load())
	}
	if pending := a.ai.mgr.PendingReconfirmEntries(sess.ID); len(pending) != 2 {
		t.Fatalf("expected 2 isolated pending reconfirm entries, got %+v", pending)
	}

	// 3. Seed existing composer draft and open Review Tab at 1600x1000.
	a.selectAIConversation(sess.ID)
	a.ai.input = "keep my draft"
	a.ai.lastObservedInput = "keep my draft"
	a.ai.attachments = nil
	a.ai.show = false
	a.openAgentReviewTab(spec.TargetID, true)
	tt.Frame()

	textsBefore := tt.Texts()
	if !hasTextContaining(textsBefore, "确认重绑当前工作树") {
		t.Fatalf("expected Review Tab to show '确认重绑当前工作树' for rebuilt worktree; texts=%v", textsBefore)
	}

	// 4. Click "确认重绑当前工作树" in Review Tab.
	if err := tt.Click("确认重绑当前工作树"); err != nil {
		t.Fatalf("click '确认重绑当前工作树': %v", err)
	}
	tt.Frame()

	rebound := hub.Target(spec.TargetID)
	if rebound == nil || rebound.WorktreeInstanceID != newInstID {
		t.Fatalf("expected target rebound to %q, got %+v", newInstID, rebound)
	}
	if snap, ok := a.ai.mgr.SessionSnapshot(sess.ID); !ok || snap.BoundWorktreeInstanceID != newInstID {
		t.Fatalf("expected session rebound to %q, got ok=%v snap=%+v", newInstID, ok, snap)
	}

	// AFTER rebind succeeded, "待重新确认的旧指令" card MUST remain visible in Review Tab
	// with attachment names/paths and explicit non-auto-attach warning, and composer draft untouched!
	textsAfterRebind := tt.Texts()
	if !hasTextContaining(textsAfterRebind, "待重新确认的旧指令") {
		t.Fatalf("expected '待重新确认的旧指令' card visible in Review Tab after rebind; texts=%v", textsAfterRebind)
	}
	if !hasTextContaining(textsAfterRebind, "queued follow-up text only") || !hasTextContaining(textsAfterRebind, "old_note.txt") {
		t.Fatalf("expected entry prompt & attachment label visible in Review Tab; texts=%v", textsAfterRebind)
	}
	if !hasTextContaining(textsAfterRebind, "来自原工作树的附件不会自动附加，请确认或重新选择") {
		t.Fatalf("expected attachment source notice visible in Review Tab; texts=%v", textsAfterRebind)
	}
	if a.ai.input != "keep my draft" || len(a.ai.attachments) != 0 {
		t.Fatalf("rebind MUST preserve existing composer draft and NOT auto-attach old files; input=%q atts=%+v", a.ai.input, a.ai.attachments)
	}
	if pending := a.ai.mgr.PendingReconfirmEntries(sess.ID); len(pending) != 2 {
		t.Fatalf("rebind MUST NOT drop pending reconfirm entries; got %d", len(pending))
	}

	// 5. Click "恢复到输入框" (text-only safe restore): preserves draft, does NOT attach old_note.txt, removes entry #0.
	if err := tt.Click("恢复到输入框"); err != nil {
		t.Fatalf("click '恢复到输入框': %v", err)
	}
	tt.Frame()

	wantInput1 := "keep my draft\n\nqueued follow-up text only"
	if a.ai.input != wantInput1 {
		t.Fatalf("expected text-only restore preserving draft %q, got %q", wantInput1, a.ai.input)
	}
	if len(a.ai.attachments) != 0 {
		t.Fatalf("text-only restore MUST NOT auto-attach old worktree attachments; got %+v", a.ai.attachments)
	}
	if !a.ai.show || a.ai.activeID != sess.ID {
		t.Fatalf("expected AI sidebar shown and session %q selected, show=%v activeID=%q", sess.ID, a.ai.show, a.ai.activeID)
	}
	if pending := a.ai.mgr.PendingReconfirmEntries(sess.ID); len(pending) != 1 {
		t.Fatalf("expected 1 remaining pending reconfirm entry after restoring first, got %+v", pending)
	}

	// 6. Click "确认保留附件并恢复" in Review Tab for the remaining entry: preserves draft, restores attachment, removes entry.
	a.ai.show = false
	tt.Frame()
	if err := tt.Click("确认保留附件并恢复"); err != nil {
		t.Fatalf("click '确认保留附件并恢复': %v", err)
	}
	tt.Frame()

	wantInput2 := wantInput1 + "\n\nqueued follow-up with confirmed attachment"
	if a.ai.input != wantInput2 {
		t.Fatalf("expected attachment-confirmed restore preserving draft %q, got %q", wantInput2, a.ai.input)
	}
	if len(a.ai.attachments) != 1 || a.ai.attachments[0].Label != "keep_att.go" || a.ai.attachments[0].Path != keepAttPath {
		t.Fatalf("expected confirmed attachment keep_att.go restored, got %+v", a.ai.attachments)
	}
	if pending := a.ai.mgr.PendingReconfirmEntries(sess.ID); len(pending) != 0 {
		t.Fatalf("expected 0 pending reconfirm entries after restoring all, got %+v", pending)
	}
}

// R6 P0-6 (TestSixthTargetEligibilityAtLaunch): When a woken Live FIFO head is
// mutated to AvailMissing, LandMerged, or PermReadOnly synchronously inside its
// ExecQueued -> ExecRunning CAS notification (keeping the SAME RunID), the
// owning window MUST refuse to launch a writable backend, MUST NOT overwrite the
// state with ExecCompleted, MUST release the Live write slot, and MUST dispatch
// the next eligible FIFO waiter.
func TestR6WokenLiveTargetEligibilityChangedAfterCASBlocksLaunch(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(cur *ai.TargetSpec)
		verify func(t *testing.T, after *ai.TargetSpec)
	}{
		{
			name: "missing",
			mutate: func(cur *ai.TargetSpec) {
				cur.Availability = ai.AvailMissing
			},
			verify: func(t *testing.T, after *ai.TargetSpec) {
				if after.Availability != ai.AvailMissing {
					t.Fatalf("expected Availability=AvailMissing preserved, got %+v", after)
				}
			},
		},
		{
			name: "merged",
			mutate: func(cur *ai.TargetSpec) {
				cur.LandState = ai.LandMerged
			},
			verify: func(t *testing.T, after *ai.TargetSpec) {
				if after.LandState != ai.LandMerged {
					t.Fatalf("expected LandState=LandMerged preserved, got %+v", after)
				}
			},
		},
		{
			name: "read_only",
			mutate: func(cur *ai.TargetSpec) {
				cur.Permission = ai.PermReadOnly
			},
			verify: func(t *testing.T, after *ai.TargetSpec) {
				if after.Permission != ai.PermReadOnly {
					t.Fatalf("expected Permission=PermReadOnly preserved, got %+v", after)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sharedHub := ai.NewHub(t.TempDir())
			t.Cleanup(ai.SetGlobalHubForTest(sharedHub))

			winA, _ := newRailTestApp(t)
			repoDir := winA.eng.RootDir()
			initTempGitRepoAt(t, repoDir)
			canonRepo := git.CanonicalPath(repoDir)
			winA.ai.delegationHub = sharedHub
			sharedHub.RegisterWindow(winA.windowID(), canonRepo)
			t.Cleanup(func() { sharedHub.UnregisterWindow(winA.windowID()) })

			prevHook := findWindowAppByIDHook
			findWindowAppByIDHook = func(winID string) *App {
				if winID == winA.windowID() {
					return winA
				}
				return nil
			}
			t.Cleanup(func() { findWindowAppByIDHook = prevHook })

			var blockedRan atomic.Int32
			var nextRan atomic.Int32
			nextDone := make(chan struct{}, 1)
			winA.ai.mgr.RegisterBackend(&planAR2StubBackend{
				id: "stub-r6-elig",
				onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
					if strings.Contains(req.Prompt, "must-not-run") {
						blockedRan.Add(1)
					} else {
						nextRan.Add(1)
						select {
						case nextDone <- struct{}{}:
						default:
						}
					}
					emit(ai.Event{Kind: ai.EventDone})
					return nil
				},
			})

			sessBlocked := ai.NewDraftSession(canonRepo, "stub-r6-elig", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
			winA.ai.mgr.PutSession(sessBlocked)
			sessNext := ai.NewDraftSession(canonRepo, "stub-r6-elig", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalAuto)
			winA.ai.mgr.PutSession(sessNext)

			now := time.Now()
			specHold := &ai.TargetSpec{
				TargetID: ai.NewTargetID(), RunID: ai.NewRunID(), Version: 1,
				RepoCanonicalID: canonRepo, RepoName: filepath.Base(canonRepo), Workdir: canonRepo,
				Title: "Holder", Provider: "stub-r6-elig", Location: ai.LocationLive, Permission: ai.PermAutomatic,
				ExecState: ai.ExecRunning, Availability: ai.AvailAvailable, LandState: ai.LandNone, CleanupState: ai.CleanupNone,
				CreatedAt: now, UpdatedAt: now,
			}
			specWake := &ai.TargetSpec{
				TargetID: ai.NewTargetID(), RunID: ai.NewRunID(), Version: 1, SessionID: sessBlocked.ID,
				RepoCanonicalID: canonRepo, RepoName: filepath.Base(canonRepo), Workdir: canonRepo,
				Title: "Blocked Woken Head", Provider: "stub-r6-elig", Location: ai.LocationLive, Permission: ai.PermAutomatic,
				ExecState: ai.ExecQueued, Availability: ai.AvailAvailable, LandState: ai.LandNone, CleanupState: ai.CleanupNone,
				CreatedAt: now, UpdatedAt: now,
			}
			specNext := &ai.TargetSpec{
				TargetID: ai.NewTargetID(), RunID: ai.NewRunID(), Version: 1, SessionID: sessNext.ID,
				RepoCanonicalID: canonRepo, RepoName: filepath.Base(canonRepo), Workdir: canonRepo,
				Title: "Next Eligible Waiter", Provider: "stub-r6-elig", Location: ai.LocationLive, Permission: ai.PermAutomatic,
				ExecState: ai.ExecQueued, Availability: ai.AvailAvailable, LandState: ai.LandNone, CleanupState: ai.CleanupNone,
				CreatedAt: now, UpdatedAt: now,
			}
			for _, sp := range []*ai.TargetSpec{specHold, specWake, specNext} {
				if err := sharedHub.UpsertTargetCASRun(sp, "", 0); err != nil {
					t.Fatal(err)
				}
				id := sp.TargetID
				t.Cleanup(func() { sharedHub.RemoveTarget(id) })
			}

			sched := sharedHub.Scheduler()
			if granted, _ := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
				TargetID: specHold.TargetID, RunID: specHold.RunID, OwnerWindowID: winA.windowID(),
			}); !granted {
				t.Fatal("expected specHold to acquire Live slot")
			}
			if granted, pos := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
				TargetID: specWake.TargetID, RunID: specWake.RunID, SessionID: sessBlocked.ID,
				Prompt: "must-not-run-" + tc.name, OwnerWindowID: winA.windowID(),
			}); granted || pos != 1 {
				t.Fatalf("expected specWake queued at #1, got granted=%v pos=%d", granted, pos)
			}
			if granted, pos := sched.AcquireOrQueueEntry(canonRepo, ai.LiveWriteEntry{
				TargetID: specNext.TargetID, RunID: specNext.RunID, SessionID: sessNext.ID,
				Prompt: "eligible-successor", OwnerWindowID: winA.windowID(),
			}); granted || pos != 2 {
				t.Fatalf("expected specNext queued at #2, got granted=%v pos=%d", granted, pos)
			}

			var mutated atomic.Bool
			unsub := sharedHub.Subscribe(func() {
				cur := sharedHub.Target(specWake.TargetID)
				if cur != nil && cur.ExecState == ai.ExecRunning && mutated.CompareAndSwap(false, true) {
					prevVer := cur.Version
					tc.mutate(cur)
					cur.Version = prevVer + 1
					cur.UpdatedAt = time.Now()
					_ = sharedHub.UpsertTargetCASRun(cur, cur.RunID, prevVer)
				}
			})
			defer unsub()

			nextEntry, ok := sched.CompleteRunAndTakeNext(canonRepo, specHold.TargetID, specHold.RunID)
			if !ok || nextEntry == nil || nextEntry.TargetID != specWake.TargetID {
				t.Fatalf("expected specWake woken first, got (%+v, %v)", nextEntry, ok)
			}
			dispatchWokenLiveWriteEntry(sharedHub, winA, canonRepo, nextEntry)

			if !mutated.Load() {
				t.Fatal("expected subscriber to observe ExecRunning CAS and mutate target")
			}
			select {
			case <-nextDone:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for eligible successor waiter to run after blocked head released slot")
			}
			<-winA.ai.mgr.SessionExitChan(sessNext.ID)
			// Wait for successor worker to finish Hub completion and release slot.
			dl := time.Now().Add(5 * time.Second)
			for time.Now().Before(dl) {
				if cur := sharedHub.Target(specNext.TargetID); cur != nil && cur.ExecState == ai.ExecCompleted && sched.Holder(canonRepo) == "" {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}

			if blockedRan.Load() != 0 {
				t.Fatalf("ineligible woken target (%s) MUST NEVER launch writable backend; got %d calls", tc.name, blockedRan.Load())
			}
			if nextRan.Load() != 1 {
				t.Fatalf("expected eligible successor waiter to run once, got %d", nextRan.Load())
			}
			afterWake := sharedHub.Target(specWake.TargetID)
			if afterWake == nil || afterWake.ExecState == ai.ExecCompleted || afterWake.ExecState != ai.ExecInterrupted {
				t.Fatalf("expected blocked target ExecInterrupted (never ExecCompleted), got %+v", afterWake)
			}
			tc.verify(t, afterWake)
			if holder := sched.Holder(canonRepo); holder != "" {
				t.Fatalf("expected Live write slot cleanly released, got holder=%q", holder)
			}
		})
	}
}

// R6 P1-2 (TestSixthVerificationInterruptedByRejectedDelivery op liveness):
// Verify registerLiveVerifyOp / unregisterLiveVerifyOp / isLiveVerifyOpAlive
// reflects exact ground truth: true while worker is alive, false IMMEDIATELY
// when verifyCancel() fires (e.g., on RunID rotation), and false after the
// verification worker exits normally.
func TestR6LiveVerifyOpRegistryReflectsCancellationAndExit(t *testing.T) {
	// 1. Direct unit check of registry semantics.
	unitCtx, unitCancel := context.WithCancel(context.Background())
	registerLiveVerifyOp("r6-unit-target", "r6-unit-op", unitCtx)
	t.Cleanup(func() {
		unitCancel()
		unregisterLiveVerifyOp("r6-unit-target", "r6-unit-op")
	})
	if !isLiveVerifyOpAlive("r6-unit-target", "r6-unit-op") {
		t.Fatal("expected registered uncanceled verify op to be alive")
	}
	unitCancel()
	if isLiveVerifyOpAlive("r6-unit-target", "r6-unit-op") {
		t.Fatal("expected isLiveVerifyOpAlive to return false immediately after cancel()")
	}
	unregisterLiveVerifyOp("r6-unit-target", "r6-unit-op")
	if isLiveVerifyOpAlive("r6-unit-target", "r6-unit-op") {
		t.Fatal("expected unregistered verify op to report false")
	}

	// 2. Real runAgentVerifyAsync integration: RunID rotation cancels verifyCtx
	// synchronously so isLiveVerifyOpAlive turns false immediately; normal exit
	// also unregisters the op cleanly.
	a, _ := newPlanATestApp(t)
	root := a.eng.RootDir()
	hub := a.appHub()

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r6p12\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "vpkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "vpkg", "pkg.go"), []byte("package vpkg\nvar V = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTempGitRepoAt(t, root)
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init r6 p12 repo")
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	wtPath := filepath.Join(t.TempDir(), "wt-r6-verify-op")
	createdWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r6-verify-op",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true)
	})
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	startedMarker := filepath.Join(t.TempDir(), "r6_verify_started.flag")
	continueMarker := filepath.Join(t.TempDir(), "r6_verify_continue.flag")
	testSrc := `package vpkg
import (
	"os"
	"testing"
	"time"
)
func TestWaitVerifyOp(t *testing.T) {
	if m := os.Getenv("GODE_R6_START_MARKER"); m != "" {
		_ = os.WriteFile(m, []byte("started"), 0o600)
	}
	cont := os.Getenv("GODE_R6_CONT_MARKER")
	dl := time.Now().Add(15 * time.Second)
	for time.Now().Before(dl) {
		if cont != "" {
			if _, err := os.Stat(cont); err == nil {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for continue marker")
}
`
	if err := os.WriteFile(filepath.Join(createdWT, "vpkg", "wait_test.go"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, createdWT, "add", "vpkg/wait_test.go")
	mustRunGitInDir(t, createdWT, "commit", "-m", "add r6 verify test")
	wtHeadSHA := git.NewRepo(createdWT).Status(context.Background()).HeadSHA

	spec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		RepoCanonicalID:     git.CanonicalPath(root),
		RepoName:            filepath.Base(root),
		Workdir:             createdWT,
		WorktreeGitDir:      gitDir,
		WorktreeInstanceID:  instID,
		Title:               "R6 Live Verify Op Registry",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              branch,
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       wtHeadSHA,
		VerifyCmd:           "go test ./vpkg",
		VerifyState:         ai.VerifyUnverified,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	t.Setenv("GODE_R6_START_MARKER", startedMarker)
	t.Setenv("GODE_R6_CONT_MARKER", continueMarker)
	t.Cleanup(func() { _ = os.WriteFile(continueMarker, []byte("cleanup"), 0o600) })

	a.openAgentReviewTab(spec.TargetID, false)
	rt := a.activeAgentReviewTab()

	// 2a. Start verification, wait until go test is running, assert op is alive.
	a.runAgentDiskVerifyAsync(rt, hub.Target(spec.TargetID))
	startDL := time.Now().Add(25 * time.Second)
	for time.Now().Before(startDL) {
		if _, err := os.Stat(startedMarker); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(startedMarker); err != nil {
		t.Fatalf("timed out waiting for go test start marker: %v", err)
	}
	curVerifying := hub.Target(spec.TargetID)
	if curVerifying == nil || curVerifying.VerifyState != ai.VerifyVerifying || curVerifying.ActiveVerifyOpID == "" {
		t.Fatalf("expected active VerifyVerifying with ActiveVerifyOpID, got %+v", curVerifying)
	}
	opID1 := curVerifying.ActiveVerifyOpID
	if !isLiveVerifyOpAlive(spec.TargetID, opID1) {
		t.Fatalf("expected isLiveVerifyOpAlive(%q, %q) == true while verify worker is active", spec.TargetID, opID1)
	}

	// Rotate RunID via ReplaceTargetRun -> Hub watcher MUST fire verifyCancel()
	// synchronously so isLiveVerifyOpAlive returns false immediately!
	rotated := curVerifying.Clone()
	rotated.RunID = ai.NewRunID()
	rotated.InvalidateVerification()
	rotated.Version = curVerifying.Version + 1
	rotated.UpdatedAt = time.Now()
	if err := hub.ReplaceTargetRun(rotated, curVerifying.RunID, curVerifying.Version); err != nil {
		t.Fatalf("ReplaceTargetRun: %v", err)
	}
	if isLiveVerifyOpAlive(spec.TargetID, opID1) {
		t.Fatalf("expected isLiveVerifyOpAlive(%q, %q) == false IMMEDIATELY after RunID rotation triggered verifyCancel()", spec.TargetID, opID1)
	}

	// Wait for the canceled verify worker to exit cleanly.
	exitDL := time.Now().Add(15 * time.Second)
	for time.Now().Before(exitDL) {
		drainUI()
		if !rt.verifying {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if rt.verifying {
		t.Fatal("timed out waiting for canceled verify worker to exit")
	}

	// 2b. Normal verification completion: op is alive while running and turns false on worker exit.
	rt.runID = rotated.RunID
	if err := os.WriteFile(continueMarker, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.runAgentDiskVerifyAsync(rt, hub.Target(spec.TargetID))
	opID2 := rt.activeVerifyOpID
	if opID2 == "" {
		t.Fatal("expected non-empty activeVerifyOpID for second verification run")
	}
	doneDL := time.Now().Add(25 * time.Second)
	for time.Now().Before(doneDL) {
		drainUI()
		cur := hub.Target(spec.TargetID)
		if !rt.verifying && cur != nil && cur.VerifyState == ai.VerifyPassed {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if cur := hub.Target(spec.TargetID); cur == nil || cur.VerifyState != ai.VerifyPassed {
		t.Fatalf("expected VerifyPassed on second run, got %+v (actionErr=%q)", cur, rt.actionErr)
	}
	unregDL := time.Now().Add(3 * time.Second)
	for time.Now().Before(unregDL) && isLiveVerifyOpAlive(spec.TargetID, opID2) {
		time.Sleep(10 * time.Millisecond)
	}
	if isLiveVerifyOpAlive(spec.TargetID, opID2) {
		t.Fatalf("expected isLiveVerifyOpAlive(%q, %q) == false after verify worker exited", spec.TargetID, opID2)
	}
}

// R7 P0-1 (TestSeventhRebindPublication/plain, save & TestSeventhRebindRejectedAfterConcurrentSave):
// Verifies staged transactional worktree rebind across Hub, Manager memory, and
// SessionStore on disk when a Hub subscriber runs concurrent Manager.UpdateSession
// (title edit) or UpdateSession + PutSession during rebind commit.
func TestR7RebindPublicationConcurrentUpdateSessionAndPutSessionRollback(t *testing.T) {
	setupFixture := func(t *testing.T, name string) (a *App, hub *ai.Hub, wtDir, newGitDir, newInstID, branch string, sess *ai.Session, spec *ai.TargetSpec, pin worktreeRebindPin) {
		t.Helper()
		a, _ = newPlanATestApp(t)
		root := a.eng.RootDir()
		canonRoot := git.CanonicalPath(root)
		hub = a.appHub()
		baseSHA := initTempGitRepoAt(t, root)

		wtPath := filepath.Join(t.TempDir(), "wt-r7-"+name)
		branch = "agent/r7-" + name
		createdWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
			DirPath: wtPath,
			Branch:  branch,
			Base:    "HEAD",
		})
		if err != nil {
			t.Fatalf("create worktree: %v", err)
		}
		oldGitDir, err := ai.VerifyWorktreeIdentity(createdWT, root, "")
		if err != nil {
			t.Fatalf("VerifyWorktreeIdentity(orig): %v", err)
		}
		// Rebuild worktree at the same path/branch and stamp its new instance ID.
		if err := git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true); err != nil {
			t.Fatalf("remove orig worktree: %v", err)
		}
		mustRunGitInDir(t, root, "worktree", "add", createdWT, branch)
		t.Cleanup(func() {
			_ = git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true)
		})
		newGitDir, newInstID, actualBranch, err := ai.StampWorktreeInstanceID(createdWT, root)
		if err != nil {
			t.Fatalf("StampWorktreeInstanceID: %v", err)
		}
		branch = actualBranch
		wtDir = createdWT

		sess = ai.NewDraftSession(wtDir, "stub-r7", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
		sess.Title = "新对话"
		sess.BoundIsWorktree = true
		sess.BoundRepoRoot = canonRoot
		sess.BoundWorkdir = wtDir
		sess.BoundWorktreeGitDir = oldGitDir
		sess.BoundWorktreeBranch = branch
		sess.BoundWorktreeInstanceID = "" // legacy unstamped
		sess.Messages = []ai.Message{{Role: "user", Text: "persisted turn"}}
		a.ai.mgr.PutSession(sess)
		if err := a.ai.mgr.Store().Save(sess); err != nil {
			t.Fatalf("Store().Save(initial): %v", err)
		}

		spec = &ai.TargetSpec{
			TargetID:            ai.NewTargetID(),
			RunID:               ai.NewRunID(),
			Version:             1,
			SessionID:           sess.ID,
			RepoCanonicalID:     canonRoot,
			RepoName:            filepath.Base(canonRoot),
			Workdir:             wtDir,
			WorktreeGitDir:      oldGitDir,
			WorktreeInstanceID:  "",
			Title:               "R7 Rebind Publication " + name,
			Location:            ai.LocationWorktree,
			Permission:          ai.PermRequireApproval,
			ExecState:           ai.ExecCompleted,
			Availability:        ai.AvailAvailable,
			LandState:           ai.LandNone,
			CleanupState:        ai.CleanupNone,
			Branch:              branch,
			OriginBaseCommitSHA: baseSHA,
			BaseCommitSHA:       baseSHA,
			HeadCommitSHA:       baseSHA,
			CreatedAt:           time.Now(),
			UpdatedAt:           time.Now(),
		}
		if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

		pin = worktreeRebindPin{
			TargetID:           spec.TargetID,
			RunID:              spec.RunID,
			SessionID:          sess.ID,
			Version:            spec.Version,
			HasVersionPin:      true,
			Workdir:            wtDir,
			RepoRoot:           canonRoot,
			ExpectedGitDir:     newGitDir,
			ExpectedInstanceID: newInstID,
			ExpectedBranch:     branch,
			HasBranchPin:       true,
			RequireInstancePin: true,
		}
		return
	}

	t.Run("plain", func(t *testing.T) {
		a, hub, wtDir, newGitDir, newInstID, branch, sess, spec, pin := setupFixture(t, "plain")
		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err != nil {
			t.Fatalf("rebind plain failed: %v", err)
		}
		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.WorktreeInstanceID != newInstID || !sameWorkspaceDir(gotHub.WorktreeGitDir, newGitDir) || gotHub.Branch != branch {
			t.Fatalf("Hub mismatch after plain rebind: %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != newInstID || !sameWorkspaceDir(gotMem.BoundWorktreeGitDir, newGitDir) {
			t.Fatalf("memory session mismatch after plain rebind: ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != newInstID || !sameWorkspaceDir(gotDisk.BoundWorktreeGitDir, newGitDir) {
			t.Fatalf("disk session mismatch after plain rebind: err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("save", func(t *testing.T) {
		a, hub, wtDir, _, newInstID, _, sess, spec, pin := setupFixture(t, "save")
		var fired atomic.Bool
		unsub := hub.Subscribe(func() {
			if cur := hub.Target(spec.TargetID); cur != nil && cur.WorktreeInstanceID == newInstID {
				if fired.CompareAndSwap(false, true) {
					a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
						s.Title = "important edit"
					})
				}
			}
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err != nil {
			t.Fatalf("rebind with concurrent UpdateSession failed: %v", err)
		}
		if !fired.Load() {
			t.Fatal("expected Hub subscriber to fire during rebind commit")
		}
		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.WorktreeInstanceID != newInstID {
			t.Fatalf("Hub MUST have new instance ID %q, got %+v", newInstID, gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != newInstID || gotMem.Title != "important edit" {
			t.Fatalf("memory session MUST have BOTH new instance %q and preserved title 'important edit'; ok=%v snap=%+v", newInstID, ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != newInstID || gotDisk.Title != "important edit" {
			t.Fatalf("reloaded disk session MUST have BOTH new instance %q and preserved title 'important edit'; err=%v loaded=%+v", newInstID, err, gotDisk)
		}
	})

	t.Run("rejected_after_concurrent_save_and_put", func(t *testing.T) {
		a, hub, wtDir, _, newInstID, _, sess, spec, pin := setupFixture(t, "put")
		var fired atomic.Bool
		unsub := hub.Subscribe(func() {
			if cur := hub.Target(spec.TargetID); cur != nil && cur.WorktreeInstanceID == newInstID {
				if fired.CompareAndSwap(false, true) {
					a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
						s.Title = "important edit"
					})
					if snap, ok := a.ai.mgr.SessionSnapshot(sess.ID); ok {
						replacement := snap
						replacement.Messages = append([]ai.Message(nil), snap.Messages...)
						a.ai.mgr.PutSession(&replacement)
					}
				}
			}
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to be rejected when session object was replaced via PutSession during commit")
		}
		if !fired.Load() {
			t.Fatal("expected Hub subscriber to fire during rebind commit")
		}
		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.WorktreeInstanceID != "" {
			t.Fatalf("Hub MUST be rolled back to previous unstamped target after PutSession rejection; got %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.Title != "important edit" || gotMem.BoundWorktreeInstanceID != "" {
			t.Fatalf("memory session MUST keep 'important edit' and old unstamped binding; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.Title != "important edit" || gotDisk.BoundWorktreeInstanceID != "" {
			t.Fatalf("disk session MUST preserve 'important edit' (NEVER clobbered back to '新对话') and stay unstamped; err=%v loaded=%+v", err, gotDisk)
		}
	})
}

// R7 P0-2 (TestSeventhConfirmedIdentity): Verifies complete worktree identity
// preview in Review Tab and strict pinning in rebindLegacyWorktreeTargetWithPin:
//   - blank-replaced: unstamped preview shows "登记并刷新工作树预览" and refuses
//     to silently bind a replacement worktree until refreshed and confirmed;
//   - branch: switching branch from agent-test to after-confirmation rejects old pin;
//   - detached HEAD: detached pin displays "分离 HEAD", rejects checkout to named
//     branch, and succeeds only while still detached.
func TestR7ConfirmedIdentityPinRejectsBlankPreviewAndBranchChange(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()
	canonRoot := git.CanonicalPath(root)
	hub := a.appHub()
	baseSHA := initTempGitRepoAt(t, root)

	// 1. blank-replaced: create an UNSTAMPED worktree on branch agent-test.
	wtPath := filepath.Join(t.TempDir(), "wt-r7-ident")
	wtDir, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent-test",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), wtDir, true)
	})

	gd1, br1, inst1, hasBr1 := readWorktreeIdentityPreview(wtDir)
	if gd1 == "" || br1 != "agent-test" || inst1 != "" || !hasBr1 {
		t.Fatalf("expected unstamped preview (gitDir!=empty, branch=agent-test, inst='', hasBranch=true); got (%q, %q, %q, %v)", gd1, br1, inst1, hasBr1)
	}

	sess := ai.NewDraftSession(wtDir, "stub-r7", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
	sess.BoundIsWorktree = true
	sess.BoundRepoRoot = canonRoot
	sess.BoundWorkdir = wtDir
	sess.BoundWorktreeGitDir = gd1
	sess.BoundWorktreeBranch = "agent-test"
	sess.BoundWorktreeInstanceID = "" // legacy unstamped
	sess.Messages = []ai.Message{{Role: "user", Text: "legacy turn"}}
	a.ai.mgr.PutSession(sess)

	spec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		SessionID:           sess.ID,
		RepoCanonicalID:     canonRoot,
		RepoName:            filepath.Base(canonRoot),
		Workdir:             wtDir,
		WorktreeGitDir:      gd1,
		WorktreeInstanceID:  "",
		Title:               "R7 Identity Pin",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              "agent-test",
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       baseSHA,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	// Review Tab renders preview with branch/gitdir/unstamped notice and "登记并刷新工作树预览".
	a.openAgentReviewTab(spec.TargetID, true)
	tt.Frame()
	textsUnstamped := tt.Texts()
	if !hasTextContaining(textsUnstamped, "登记并刷新工作树预览") || !hasTextContaining(textsUnstamped, "agent-test") || !hasTextContaining(textsUnstamped, "未登记") {
		t.Fatalf("expected unstamped preview banner and '登记并刷新工作树预览'; texts=%v", textsUnstamped)
	}

	// Replace the unstamped worktree at the same path & branch BEFORE clicking.
	if err := git.NewRepo(root).RemoveWorktree(context.Background(), wtDir, true); err != nil {
		t.Fatalf("remove orig worktree: %v", err)
	}
	mustRunGitInDir(t, root, "worktree", "add", wtDir, "agent-test")

	blankPin := worktreeRebindPin{
		TargetID:           spec.TargetID,
		RunID:              spec.RunID,
		SessionID:          sess.ID,
		Version:            spec.Version,
		HasVersionPin:      true,
		Workdir:            wtDir,
		RepoRoot:           canonRoot,
		ExpectedGitDir:     gd1,
		ExpectedInstanceID: "",
		ExpectedBranch:     "agent-test",
		HasBranchPin:       true,
		RequireInstancePin: true,
	}
	if err := a.rebindLegacyWorktreeTargetWithPin(blankPin); err == nil {
		t.Fatal("blank-replaced: expected empty ExpectedInstanceID pin to be REJECTED (stamp preview only)")
	}
	if got := hub.Target(spec.TargetID); got == nil || got.WorktreeInstanceID != "" {
		t.Fatalf("blank-replaced: Hub MUST remain unbound after blank preview pin; got %+v", got)
	}
	if snap, ok := a.ai.mgr.SessionSnapshot(sess.ID); !ok || snap.BoundWorktreeInstanceID != "" {
		t.Fatalf("blank-replaced: Session MUST remain unbound after blank preview pin; ok=%v snap=%+v", ok, snap)
	}

	// Disk preview is now stamped; Review Tab shows the real instance ID and "确认重绑当前工作树".
	gd2, br2, inst2, hasBr2 := readWorktreeIdentityPreview(wtDir)
	if gd2 == "" || br2 != "agent-test" || inst2 == "" || !hasBr2 {
		t.Fatalf("expected stamped preview after refresh; got (%q, %q, %q, %v)", gd2, br2, inst2, hasBr2)
	}
	tt.Frame()
	textsStamped := tt.Texts()
	if !hasTextContaining(textsStamped, inst2) || !hasTextContaining(textsStamped, "确认重绑当前工作树") {
		t.Fatalf("expected Review Tab to display stamped instance %q and '确认重绑当前工作树'; texts=%v", inst2, textsStamped)
	}

	// 2. branch-changed: capture pin for agent-test, then switch to after-confirmation.
	branchPin := worktreeRebindPin{
		TargetID:           spec.TargetID,
		RunID:              spec.RunID,
		SessionID:          sess.ID,
		Version:            spec.Version,
		HasVersionPin:      true,
		Workdir:            wtDir,
		RepoRoot:           canonRoot,
		ExpectedGitDir:     gd2,
		ExpectedInstanceID: inst2,
		ExpectedBranch:     "agent-test",
		HasBranchPin:       true,
		RequireInstancePin: true,
	}
	mustRunGitInDir(t, wtDir, "checkout", "-b", "after-confirmation")
	if err := a.rebindLegacyWorktreeTargetWithPin(branchPin); err == nil {
		t.Fatal("branch: expected rebind with ExpectedBranch=agent-test to be REJECTED after checkout to after-confirmation")
	}
	if got := hub.Target(spec.TargetID); got == nil || got.WorktreeInstanceID != "" {
		t.Fatalf("branch: Hub MUST remain unbound after branch mismatch; got %+v", got)
	}

	// 3. detached HEAD pin: detach HEAD, capture preview, verify UI shows "分离 HEAD",
	// checkout a branch -> detached pin MUST be rejected!
	mustRunGitInDir(t, wtDir, "checkout", "--detach", "HEAD")
	gdDet, brDet, instDet, hasBrDet := readWorktreeIdentityPreview(wtDir)
	if gdDet == "" || brDet != "" || instDet != inst2 || !hasBrDet {
		t.Fatalf("expected detached HEAD preview (branch='', hasBranch=true, inst=%q); got (%q, %q, %q, %v)", inst2, gdDet, brDet, instDet, hasBrDet)
	}
	tt.Frame()
	if !hasTextContaining(tt.Texts(), "分离 HEAD") {
		t.Fatalf("expected Review Tab banner to show '分离 HEAD'; texts=%v", tt.Texts())
	}

	detachedPin := worktreeRebindPin{
		TargetID:           spec.TargetID,
		RunID:              spec.RunID,
		SessionID:          sess.ID,
		Version:            spec.Version,
		HasVersionPin:      true,
		Workdir:            wtDir,
		RepoRoot:           canonRoot,
		ExpectedGitDir:     gdDet,
		ExpectedInstanceID: instDet,
		ExpectedBranch:     "",
		HasBranchPin:       true,
		RequireInstancePin: true,
	}
	mustRunGitInDir(t, wtDir, "checkout", "-b", "after-detach")
	if err := a.rebindLegacyWorktreeTargetWithPin(detachedPin); err == nil {
		t.Fatal("detached-head: expected detached HEAD pin to be REJECTED after checking out named branch")
	}
	if got := hub.Target(spec.TargetID); got == nil || got.WorktreeInstanceID != "" {
		t.Fatalf("detached-head: Hub MUST remain unbound after branch checkout; got %+v", got)
	}

	// Control: detach again and submit the exact detached HEAD pin -> succeeds cleanly!
	mustRunGitInDir(t, wtDir, "checkout", "--detach", "HEAD")
	if err := a.rebindLegacyWorktreeTargetWithPin(detachedPin); err != nil {
		t.Fatalf("detached-head control: expected matching detached HEAD pin to succeed, got %v", err)
	}
	if got := hub.Target(spec.TargetID); got == nil || got.WorktreeInstanceID != instDet || got.Branch != "" {
		t.Fatalf("detached-head control: expected rebound detached HEAD target (inst=%q, branch=''), got %+v", instDet, got)
	}
}

// R7 P1-2 (TestSeventhRecoveryAttachments): Verifies content-aware attachment
// merge when recovering confirmed PendingReconfirmEntry attachments in Review Tab:
// distinct content at the same path/label preserves BOTH attachments (count=2),
// while identical content deduplicates cleanly (count=1).
func TestR7ReviewRecoveryPreservesDistinctContentAttachmentsAtSamePath(t *testing.T) {
	a, _ := newPlanATestApp(t)
	root := a.eng.RootDir()
	sess := a.ensureActiveAISession()
	if sess == nil {
		t.Fatal("expected active AI session")
	}

	// 1. Distinct content at the exact same Path & Label MUST preserve BOTH.
	a.ai.input = "draft message"
	a.ai.lastObservedInput = "draft message"
	a.ai.attachments = []ai.ContextAttachment{
		{
			Kind:    "file",
			Path:    "value.txt",
			Label:   "value.txt",
			Content: "draft content",
		},
	}
	entryDistinct := ai.QueuedPrompt{
		ID:   "reconfirm-distinct",
		Text: "reconfirm prompt",
		Attachments: []ai.ContextAttachment{
			{
				Kind:    "file",
				Path:    "value.txt",
				Label:   "value.txt",
				Content: "old reconfirm content",
			},
		},
	}
	accepted := a.restorePendingReconfirmEntryToComposer(sess.ID, root, entryDistinct, true)
	if !accepted {
		t.Fatal("expected restorePendingReconfirmEntryToComposer to accept distinct-content attachment")
	}
	if len(a.ai.attachments) != 2 {
		t.Fatalf("expected 2 attachments (both draft & recovered distinct content), got %d: %+v", len(a.ai.attachments), a.ai.attachments)
	}
	foundDraft, foundRecovered, hasRecoveredSourceLabel := false, false, false
	for _, att := range a.ai.attachments {
		switch att.Content {
		case "draft content":
			foundDraft = true
		case "old reconfirm content":
			foundRecovered = true
			if strings.Contains(att.Label, "已确认恢复") {
				hasRecoveredSourceLabel = true
			}
		}
	}
	if !foundDraft || !foundRecovered {
		t.Fatalf("both attachment contents MUST be present (draft=%v, recovered=%v); atts=%+v", foundDraft, foundRecovered, a.ai.attachments)
	}
	if !hasRecoveredSourceLabel {
		t.Fatalf("expected recovered colliding attachment to carry source label annotation; atts=%+v", a.ai.attachments)
	}
	if !strings.Contains(a.ai.input, "draft message") || !strings.Contains(a.ai.input, "reconfirm prompt") {
		t.Fatalf("expected merged composer text, got %q", a.ai.input)
	}

	// 2. Identical content deduplicates cleanly to count == 1.
	a.ai.input = "draft same"
	a.ai.lastObservedInput = "draft same"
	a.ai.attachments = []ai.ContextAttachment{
		{
			Kind:    "file",
			Path:    "value.txt",
			Label:   "value.txt",
			Content: "same content",
		},
	}
	entrySame := ai.QueuedPrompt{
		ID:   "reconfirm-same",
		Text: "reconfirm same",
		Attachments: []ai.ContextAttachment{
			{
				Kind:    "file",
				Path:    "value.txt",
				Label:   "value.txt",
				Content: "same content",
			},
		},
	}
	if !a.restorePendingReconfirmEntryToComposer(sess.ID, root, entrySame, true) {
		t.Fatal("expected restorePendingReconfirmEntryToComposer to accept identical-content attachment")
	}
	if len(a.ai.attachments) != 1 || a.ai.attachments[0].Content != "same content" {
		t.Fatalf("expected identical content to deduplicate to count=1, got %+v", a.ai.attachments)
	}

	// 3. Same path with different reference mode (PathOnly=true vs inline Content) preserves BOTH.
	a.ai.attachments = []ai.ContextAttachment{
		{
			Kind:     "file",
			Path:     "value.txt",
			Label:    "value.txt",
			PathOnly: true,
		},
	}
	entryInline := ai.QueuedPrompt{
		ID:   "reconfirm-inline",
		Text: "inline snapshot",
		Attachments: []ai.ContextAttachment{
			{
				Kind:    "file",
				Path:    "value.txt",
				Label:   "value.txt",
				Content: "inline snapshot bytes",
			},
		},
	}
	if !a.restorePendingReconfirmEntryToComposer(sess.ID, root, entryInline, true) {
		t.Fatal("expected restorePendingReconfirmEntryToComposer to preserve PathOnly vs inline attachment")
	}
	if len(a.ai.attachments) != 2 {
		t.Fatalf("expected count=2 for PathOnly vs inline content at same path, got %+v", a.ai.attachments)
	}
}

// R7 P1-3 (TestSeventhVerifyFinalPersistence): Runs real `go test` in a temp Go
// module worktree; verifies healthy control passes, and when Hub targets.json
// write fails ONLY on final commit after VerifyVerifying is published, the
// exited verify op self-heals once disk recovers (both after a Hub CAS probe
// and on direct retry) and reaches VerifyPassed on retry.
func TestR7VerifyFinalHubPersistFailureSelfHealsOnRetry(t *testing.T) {
	a, _ := newPlanATestApp(t)
	root := a.eng.RootDir()
	canonRoot := git.CanonicalPath(root)

	hubDir := t.TempDir()
	hub := ai.NewHub(hubDir)
	hub.RegisterWindow(a.windowID(), canonRoot)
	prevDelHub := a.ai.delegationHub
	a.ai.delegationHub = hub
	t.Cleanup(func() {
		a.ai.delegationHub = prevDelHub
		hub.UnregisterWindow(a.windowID())
	})

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r7p13\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "vpkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "vpkg", "pkg.go"), []byte("package vpkg\nvar V = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTempGitRepoAt(t, root)
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init r7 p13 repo")
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	wtPath := filepath.Join(t.TempDir(), "wt-r7-verify")
	createdWT, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r7-verify",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), createdWT, true)
	})
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	testSrc := `package vpkg
import (
	"os"
	"testing"
	"time"
)
func TestR7VerifyGate(t *testing.T) {
	if m := os.Getenv("GODE_R7_START_MARKER"); m != "" {
		_ = os.WriteFile(m, []byte("started"), 0o600)
	}
	cont := os.Getenv("GODE_R7_CONT_MARKER")
	if cont == "" {
		return
	}
	dl := time.Now().Add(15 * time.Second)
	for time.Now().Before(dl) {
		if _, err := os.Stat(cont); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for continue marker")
}
`
	if err := os.WriteFile(filepath.Join(createdWT, "vpkg", "gate_test.go"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, createdWT, "add", "vpkg/gate_test.go")
	mustRunGitInDir(t, createdWT, "commit", "-m", "add r7 verify test")
	wtHeadSHA := git.NewRepo(createdWT).Status(context.Background()).HeadSHA

	newTarget := func(title string) *ai.TargetSpec {
		sp := &ai.TargetSpec{
			TargetID:            ai.NewTargetID(),
			RunID:               ai.NewRunID(),
			Version:             1,
			RepoCanonicalID:     canonRoot,
			RepoName:            filepath.Base(canonRoot),
			Workdir:             createdWT,
			WorktreeGitDir:      gitDir,
			WorktreeInstanceID:  instID,
			Title:               title,
			Location:            ai.LocationWorktree,
			Permission:          ai.PermRequireApproval,
			ExecState:           ai.ExecCompleted,
			Availability:        ai.AvailAvailable,
			LandState:           ai.LandNone,
			CleanupState:        ai.CleanupNone,
			Branch:              branch,
			OriginBaseCommitSHA: baseSHA,
			BaseCommitSHA:       baseSHA,
			HeadCommitSHA:       wtHeadSHA,
			VerifyCmd:           "go test ./vpkg",
			VerifyState:         ai.VerifyUnverified,
			CreatedAt:           time.Now(),
			UpdatedAt:           time.Now(),
		}
		if err := hub.UpsertTargetCASRun(sp, "", 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hub.RemoveTarget(sp.TargetID) })
		return sp
	}

	// 1. Healthy control passes cleanly.
	t.Setenv("GODE_R7_START_MARKER", "")
	t.Setenv("GODE_R7_CONT_MARKER", "")
	ctrlSpec := newTarget("R7 Verify Control")
	a.openAgentReviewTab(ctrlSpec.TargetID, true)
	rtCtrl := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rtCtrl, hub.Target(ctrlSpec.TargetID))
	ctrlDL := time.Now().Add(25 * time.Second)
	for time.Now().Before(ctrlDL) {
		drainUI()
		if cur := hub.Target(ctrlSpec.TargetID); !rtCtrl.verifying && cur != nil && cur.VerifyState == ai.VerifyPassed {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if cur := hub.Target(ctrlSpec.TargetID); cur == nil || cur.VerifyState != ai.VerifyPassed {
		t.Fatalf("healthy control MUST reach VerifyPassed, got %+v (actionErr=%q)", cur, rtCtrl.actionErr)
	}

	// 2. Failure + self-heal: break Hub targets.json ONLY after VerifyVerifying is published!
	startMarker := filepath.Join(t.TempDir(), "r7_start.flag")
	contMarker := filepath.Join(t.TempDir(), "r7_cont.flag")
	t.Setenv("GODE_R7_START_MARKER", startMarker)
	t.Setenv("GODE_R7_CONT_MARKER", contMarker)
	t.Cleanup(func() { _ = os.WriteFile(contMarker, []byte("cleanup"), 0o600) })

	failSpec := newTarget("R7 Verify Persist Failure")
	a.openAgentReviewTab(failSpec.TargetID, true)
	rt := a.activeAgentReviewTab()

	a.runAgentDiskVerifyAsync(rt, hub.Target(failSpec.TargetID))
	startDL := time.Now().Add(25 * time.Second)
	for time.Now().Before(startDL) {
		if _, statErr := os.Stat(startMarker); statErr == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, statErr := os.Stat(startMarker); statErr != nil {
		t.Fatalf("timed out waiting for go test start marker: %v", statErr)
	}

	verifyingCur := hub.Target(failSpec.TargetID)
	if verifyingCur == nil || verifyingCur.VerifyState != ai.VerifyVerifying || verifyingCur.ActiveVerifyOpID == "" {
		t.Fatalf("expected active VerifyVerifying with opID before injecting failure, got %+v", verifyingCur)
	}
	opID1 := verifyingCur.ActiveVerifyOpID

	// Inject final-save persistence failure by replacing targets.json with a directory.
	targetsPath := filepath.Join(hubDir, "targets.json")
	if err := os.Remove(targetsPath); err != nil {
		t.Fatalf("remove targets.json: %v", err)
	}
	if err := os.Mkdir(targetsPath, 0o755); err != nil {
		t.Fatalf("mkdir targets.json blocker: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(targetsPath) })

	// Release go test so final commit hits the persistence failure and worker exits.
	if err := os.WriteFile(contMarker, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	failExitDL := time.Now().Add(25 * time.Second)
	for time.Now().Before(failExitDL) {
		drainUI()
		if !rt.verifying {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if rt.verifying || rt.activeVerifyOpID != "" {
		t.Fatalf("expected UI verifying cleared after final persist failure, got verifying=%v op=%q", rt.verifying, rt.activeVerifyOpID)
	}
	if !strings.Contains(rt.actionErr, "验证结果写盘失败") {
		t.Fatalf("expected clear disk persistence error in rt.actionErr, got %q", rt.actionErr)
	}
	if isLiveVerifyOpAlive(failSpec.TargetID, opID1) {
		t.Fatalf("expected opID1 %q to be dead after worker exited", opID1)
	}
	if !isVerifyOpExited(failSpec.TargetID, failSpec.RunID, opID1) {
		t.Fatalf("expected opID1 %q to be recorded in exitedVerifyOps", opID1)
	}

	// Restore disk writability and confirm Hub can persist again via an unrelated CAS.
	if err := os.RemoveAll(targetsPath); err != nil {
		t.Fatalf("restore targets.json path: %v", err)
	}
	probe := hub.Target(failSpec.TargetID).Clone()
	probePrevVer := probe.Version
	probe.Title = "R7 Verify Disk Restored"
	probe.Version = probePrevVer + 1
	probe.UpdatedAt = time.Now()
	if err := hub.UpsertTargetCASRun(probe, probe.RunID, probePrevVer); err != nil {
		t.Fatalf("probe Hub CAS after disk restore failed: %v", err)
	}

	// After Hub persistence recovered, the exited verify op MUST already be reclaimed
	// (VerifyStale, empty ActiveVerifyOpID, eligible for retry, NOT mergeable)!
	healed := hub.Target(failSpec.TargetID)
	if healed == nil || healed.VerifyState != ai.VerifyStale || healed.ActiveVerifyOpID != "" || healed.LastVerifySnapshot != nil {
		t.Fatalf("expected stuck VerifyVerifying to self-heal to VerifyStale with empty opID; got %+v", healed)
	}
	if !ai.CanVerify(healed, ai.AccessManage) {
		t.Fatalf("expected CanVerify == true after self-heal, got false for %+v", healed)
	}
	if ai.CanMerge(healed, ai.AccessManage, baseSHA, 0) {
		t.Fatalf("expected reclaimed stale verification NOT to be mergeable; got %+v", healed)
	}

	// Retry verification now succeeds cleanly and reaches VerifyPassed!
	a.runAgentDiskVerifyAsync(rt, healed)
	if rt.activeVerifyOpID == "" || rt.activeVerifyOpID == opID1 {
		t.Fatalf("expected fresh activeVerifyOpID != %q on retry, got %q (actionErr=%q)", opID1, rt.activeVerifyOpID, rt.actionErr)
	}
	retryDL := time.Now().Add(25 * time.Second)
	for time.Now().Before(retryDL) {
		drainUI()
		if cur := hub.Target(failSpec.TargetID); !rt.verifying && cur != nil && cur.VerifyState == ai.VerifyPassed {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	if cur := hub.Target(failSpec.TargetID); cur == nil || cur.VerifyState != ai.VerifyPassed || cur.ActiveVerifyOpID != "" {
		t.Fatalf("expected retry verification to reach VerifyPassed, got %+v (actionErr=%q)", cur, rt.actionErr)
	}
}

// =============================================================================
// Round-8 Review Regression Tests (P0-2, P0-3, P2-1)
// =============================================================================

// R8 P0-2 (TestEighthRebindCommit): Verifies two-phase Hub rebind with
// PendingRebindTxID, scoped compensation preserving concurrent Hub Title edits,
// and strict rejection of concurrent RunID rotation, target removal, session
// target switches, and incomplete confirmation pins.
func TestR8RebindCommitConcurrentTitleAndReplaceCompensatesAndRejectsRotateDeleteSwitch(t *testing.T) {
	setupFixture := func(t *testing.T, name string) (
		a *App,
		hub *ai.Hub,
		wtDir string,
		newGitDir string,
		newInstID string,
		branch string,
		sess *ai.Session,
		spec *ai.TargetSpec,
		pin worktreeRebindPin,
	) {
		t.Helper()
		a, _ = newPlanATestApp(t)
		root := a.eng.RootDir()
		canonRoot := git.CanonicalPath(root)
		hub = a.appHub()
		baseSHA := initTempGitRepoAt(t, root)

		branch = "agent/r8-rebind-" + name
		wtPath := filepath.Join(t.TempDir(), "wt-r8-"+name)
		var err error
		wtDir, err = git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
			DirPath: wtPath,
			Branch:  branch,
			Base:    "HEAD",
		})
		if err != nil {
			t.Fatalf("create worktree: %v", err)
		}
		t.Cleanup(func() {
			_ = git.NewRepo(root).RemoveWorktree(context.Background(), wtDir, true)
		})
		newGitDir, newInstID, _, err = ai.StampWorktreeInstanceID(wtDir, root)
		if err != nil {
			t.Fatalf("StampWorktreeInstanceID: %v", err)
		}

		oldGitDir := filepath.Join(canonRoot, ".git", "worktrees", "legacy-"+name)
		sess = ai.NewDraftSession(wtDir, "stub-r8", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
		sess.Title = "Old Session Title"
		sess.BoundIsWorktree = true
		sess.BoundRepoRoot = canonRoot
		sess.BoundWorkdir = wtDir
		sess.BoundWorktreeGitDir = oldGitDir
		sess.BoundWorktreeBranch = branch
		sess.BoundWorktreeInstanceID = "" // legacy unstamped
		sess.Messages = []ai.Message{{Role: "user", Text: "persisted turn"}}

		spec = &ai.TargetSpec{
			TargetID:            ai.NewTargetID(),
			RunID:               ai.NewRunID(),
			Version:             1,
			SessionID:           sess.ID,
			RepoCanonicalID:     canonRoot,
			RepoName:            filepath.Base(canonRoot),
			Workdir:             wtDir,
			WorktreeGitDir:      oldGitDir,
			WorktreeInstanceID:  "",
			Title:               "Original Hub Title " + name,
			Location:            ai.LocationWorktree,
			Permission:          ai.PermRequireApproval,
			ExecState:           ai.ExecCompleted,
			Availability:        ai.AvailAvailable,
			LandState:           ai.LandNone,
			CleanupState:        ai.CleanupNone,
			Branch:              branch,
			OriginBaseCommitSHA: baseSHA,
			BaseCommitSHA:       baseSHA,
			HeadCommitSHA:       baseSHA,
			CreatedAt:           time.Now(),
			UpdatedAt:           time.Now(),
		}
		sess.TargetID = spec.TargetID
		a.ai.mgr.PutSession(sess)
		if err := a.ai.mgr.Store().Save(sess); err != nil {
			t.Fatalf("Store().Save(initial): %v", err)
		}
		if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

		pin = worktreeRebindPin{
			TargetID:           spec.TargetID,
			RunID:              spec.RunID,
			SessionID:          sess.ID,
			Version:            spec.Version,
			HasVersionPin:      true,
			Workdir:            wtDir,
			RepoRoot:           canonRoot,
			ExpectedGitDir:     newGitDir,
			ExpectedInstanceID: newInstID,
			ExpectedBranch:     branch,
			HasBranchPin:       true,
			RequireInstancePin: true,
		}
		return
	}

	t.Run("replace_and_title", func(t *testing.T) {
		a, hub, wtDir, _, newInstID, _, sess, spec, pin := setupFixture(t, "replace-title")
		var fired atomic.Bool
		var sawPendingReadOnly atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(spec.TargetID)
			if cur == nil || cur.WorktreeInstanceID != newInstID || cur.PendingRebindTxID == "" {
				return
			}
			if !fired.CompareAndSwap(false, true) {
				return
			}
			// While staged with PendingRebindTxID, Hub MUST fail closed across all gates.
			launchOK, launchReason := a.canLaunchManagedTargetWithPolicy(hub, cur, sess.ID, wtDir, true)
			if ai.HasPendingRebindTx(cur) &&
				!ai.CanVerify(cur, ai.AccessManage) &&
				!ai.CanDeleteWorktree(cur, ai.AccessManage) &&
				!ai.CanSend(cur, ai.AccessManage) &&
				!launchOK && launchReason == "rebind_in_progress" {
				sawPendingReadOnly.Store(true)
			}
			// 1) Replace Session object via PutSession (same ID, still unstamped).
			if snap, ok := a.ai.mgr.SessionSnapshot(sess.ID); ok {
				replacement := snap
				replacement.Messages = append([]ai.Message(nil), snap.Messages...)
				a.ai.mgr.PutSession(&replacement)
			}
			// 2) Legitimately edit Hub Title via CAS on the same RunID.
			edited := cur.Clone()
			edited.Title = "Concurrent Hub Title Edit"
			edited.Version = cur.Version + 1
			edited.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(edited, cur.RunID, cur.Version); err != nil {
				t.Errorf("concurrent Hub title CAS failed: %v", err)
			}
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to fail when Session was replaced during staging")
		}
		if !fired.Load() {
			t.Fatal("expected Hub staging subscriber to fire")
		}
		if !sawPendingReadOnly.Load() {
			t.Fatal("expected staged Hub target with PendingRebindTxID to fail closed on CanVerify/CanDelete/CanSend/canLaunch")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil {
			t.Fatal("expected Hub target to remain present after compensation")
		}
		if gotHub.Title != "Concurrent Hub Title Edit" {
			t.Fatalf("Hub MUST preserve concurrent Title edit after compensation; got %q", gotHub.Title)
		}
		if gotHub.WorktreeInstanceID != "" {
			t.Fatalf("Hub MUST revert to old unstamped WorktreeInstanceID=''; got %q", gotHub.WorktreeInstanceID)
		}
		if gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST clear PendingRebindTxID after compensation; got %q", gotHub.PendingRebindTxID)
		}
		if ai.CanVerify(gotHub, ai.AccessManage) {
			t.Fatalf("Hub CanVerify MUST be false after reverting to unstamped binding; spec=%+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" {
			t.Fatalf("memory session MUST stay unstamped; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" {
			t.Fatalf("disk session MUST stay unstamped; err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("title_only", func(t *testing.T) {
		a, hub, wtDir, _, newInstID, _, sess, spec, pin := setupFixture(t, "title-only")
		var fired atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(spec.TargetID)
			if cur == nil || cur.WorktreeInstanceID != newInstID || cur.PendingRebindTxID == "" {
				return
			}
			if !fired.CompareAndSwap(false, true) {
				return
			}
			edited := cur.Clone()
			edited.Title = "Concurrent Hub Title Kept"
			edited.Version = cur.Version + 1
			edited.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(edited, cur.RunID, cur.Version); err != nil {
				t.Errorf("concurrent Hub title CAS failed: %v", err)
			}
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err != nil {
			t.Fatalf("expected rebind with concurrent Hub title edit to succeed; got %v", err)
		}
		if !fired.Load() {
			t.Fatal("expected Hub staging subscriber to fire")
		}
		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.Title != "Concurrent Hub Title Kept" || gotHub.WorktreeInstanceID != newInstID || gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST preserve new Title, keep new instance %q, and clear PendingRebindTxID; got %+v", newInstID, gotHub)
		}
		if !ai.CanVerify(gotHub, ai.AccessManage) {
			t.Fatalf("Hub CanVerify MUST be true after finalized rebind; spec=%+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != newInstID {
			t.Fatalf("memory session MUST have new instance %q; ok=%v snap=%+v", newInstID, ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != newInstID {
			t.Fatalf("disk session MUST have new instance %q; err=%v loaded=%+v", newInstID, err, gotDisk)
		}
	})

	t.Run("rotate", func(t *testing.T) {
		a, hub, wtDir, _, newInstID, _, sess, spec, pin := setupFixture(t, "rotate")
		newRunID := ai.NewRunID()
		var fired atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(spec.TargetID)
			if cur == nil || cur.WorktreeInstanceID != newInstID || cur.PendingRebindTxID == "" {
				return
			}
			if !fired.CompareAndSwap(false, true) {
				return
			}
			rotated := cur.Clone()
			rotated.RunID = newRunID
			rotated.Version = cur.Version + 1
			rotated.Title = "New Rotated Run"
			rotated.SessionID = "sess-new-run"
			rotated.WorktreeInstanceID = ""
			rotated.PendingRebindTxID = ""
			rotated.UpdatedAt = time.Now()
			if err := hub.ReplaceTargetRun(rotated, cur.RunID, cur.Version); err != nil {
				t.Errorf("ReplaceTargetRun failed: %v", err)
			}
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to be rejected when target rotated to a new RunID during staging")
		}
		if !fired.Load() {
			t.Fatal("expected Hub staging subscriber to fire")
		}
		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.RunID != newRunID || gotHub.Title != "New Rotated Run" || gotHub.SessionID != "sess-new-run" || gotHub.WorktreeInstanceID != "" || gotHub.PendingRebindTxID != "" {
			t.Fatalf("rotated new run in Hub MUST remain completely untouched; got %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" {
			t.Fatalf("memory session MUST roll back to unstamped after rotate rejection; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" {
			t.Fatalf("disk session MUST roll back to unstamped after rotate rejection; err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("target_removed", func(t *testing.T) {
		a, hub, wtDir, _, newInstID, _, sess, spec, pin := setupFixture(t, "removed")
		var fired atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(spec.TargetID)
			if cur == nil || cur.WorktreeInstanceID != newInstID || cur.PendingRebindTxID == "" {
				return
			}
			if !fired.CompareAndSwap(false, true) {
				return
			}
			hub.RemoveTarget(spec.TargetID)
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to be rejected when Hub target was removed during staging")
		}
		if !fired.Load() {
			t.Fatal("expected Hub staging subscriber to fire")
		}
		if gotHub := hub.Target(spec.TargetID); gotHub != nil {
			t.Fatalf("removed Hub target MUST stay absent; got %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" {
			t.Fatalf("memory session MUST roll back to unstamped after target removal; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" {
			t.Fatalf("disk session MUST roll back to unstamped after target removal; err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("target_switch", func(t *testing.T) {
		a, hub, wtDir, _, newInstID, _, sess, spec, pin := setupFixture(t, "switch")
		var fired atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(spec.TargetID)
			if cur == nil || cur.WorktreeInstanceID != newInstID || cur.PendingRebindTxID == "" {
				return
			}
			if !fired.CompareAndSwap(false, true) {
				return
			}
			a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
				s.TargetID = "tgt-switched-other"
			})
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to be rejected when Session.TargetID switched during staging")
		}
		if !fired.Load() {
			t.Fatal("expected Hub staging subscriber to fire")
		}
		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.WorktreeInstanceID != "" || gotHub.PendingRebindTxID != "" || ai.CanVerify(gotHub, ai.AccessManage) {
			t.Fatalf("Hub MUST compensate back to unstamped read-only target after target_switch; got %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.TargetID != "tgt-switched-other" {
			t.Fatalf("memory session MUST remain unstamped with new TargetID; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.TargetID != "tgt-switched-other" {
			t.Fatalf("disk session MUST remain unstamped with new TargetID; err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("incomplete_pin_rejected", func(t *testing.T) {
		a, hub, _, _, _, _, _, spec, pin := setupFixture(t, "incomplete")
		noGitDirPin := pin
		noGitDirPin.ExpectedGitDir = ""
		if err := a.rebindLegacyWorktreeTargetWithPin(noGitDirPin); err == nil {
			t.Fatal("expected RequireInstancePin with empty ExpectedGitDir to be rejected")
		}
		noBranchPin := pin
		noBranchPin.ExpectedBranch = ""
		noBranchPin.HasBranchPin = false
		if err := a.rebindLegacyWorktreeTargetWithPin(noBranchPin); err == nil {
			t.Fatal("expected RequireInstancePin with missing branch pin to be rejected")
		}
		if got := hub.Target(spec.TargetID); got == nil || got.WorktreeInstanceID != "" {
			t.Fatalf("Hub target MUST remain unstamped after incomplete pin rejections; got %+v", got)
		}
	})
}

// R8 P0-3 (TestEighthFullPin/detached-then-follow): Confirms a detached HEAD
// worktree rebind persists WorktreeDetached=true across Hub and Session, and
// switching that worktree to a named branch afterwards blocks send guard,
// launch eligibility, verification, and worktree deletion identity checks.
func TestR8DetachedHeadRebindThenSwitchToNamedBranchBlocksFollowUpVerifyAndDelete(t *testing.T) {
	a, tt := newPlanATestApp(t)
	root := a.eng.RootDir()
	canonRoot := git.CanonicalPath(root)
	hub := a.appHub()

	uiEvents := make(chan func(), 64)
	a.setTestPostUIHook(func(fn func()) { uiEvents <- fn })
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	drainUI := func() {
		for {
			select {
			case fn := <-uiEvents:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r8detached\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "vpkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "vpkg", "ok_test.go"), []byte("package vpkg\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTempGitRepoAt(t, root)
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-m", "init r8 detached repo")
	baseSHA := git.NewRepo(root).Status(context.Background()).HeadSHA

	wtPath := filepath.Join(t.TempDir(), "wt-r8-detached")
	wtDir, err := git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "agent/r8-detached-init",
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), wtDir, true)
	})
	mustRunGitInDir(t, wtDir, "checkout", "--detach", "HEAD")

	gdDet, instDet, brDet, err := ai.StampWorktreeInstanceID(wtDir, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}
	if brDet != "" {
		t.Fatalf("expected detached branch=='', got %q", brDet)
	}

	sess := ai.NewDraftSession(wtDir, "stub-r8-det", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
	sess.BoundIsWorktree = true
	sess.BoundRepoRoot = canonRoot
	sess.BoundWorkdir = wtDir
	sess.BoundWorktreeGitDir = gdDet
	sess.BoundWorktreeBranch = "agent/r8-detached-init"
	sess.BoundWorktreeInstanceID = "" // legacy unstamped
	sess.Messages = []ai.Message{{Role: "user", Text: "legacy turn"}}

	spec := &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		SessionID:           sess.ID,
		RepoCanonicalID:     canonRoot,
		RepoName:            filepath.Base(canonRoot),
		Workdir:             wtDir,
		WorktreeGitDir:      gdDet,
		WorktreeInstanceID:  "",
		Title:               "R8 Detached Rebind",
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              "agent/r8-detached-init",
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       baseSHA,
		VerifyCmd:           "go test ./vpkg",
		VerifyState:         ai.VerifyUnverified,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	sess.TargetID = spec.TargetID
	a.ai.mgr.PutSession(sess)
	if err := a.ai.mgr.Store().Save(sess); err != nil {
		t.Fatalf("Store().Save: %v", err)
	}
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	prevGD, prevBr, prevInst, prevHasBr := readWorktreeIdentityPreview(wtDir)
	if prevGD == "" || prevBr != "" || prevInst != instDet || !prevHasBr {
		t.Fatalf("unexpected detached preview: (%q, %q, %q, %v)", prevGD, prevBr, prevInst, prevHasBr)
	}

	detachedPin := worktreeRebindPin{
		TargetID:           spec.TargetID,
		RunID:              spec.RunID,
		SessionID:          sess.ID,
		Version:            spec.Version,
		HasVersionPin:      true,
		Workdir:            wtDir,
		RepoRoot:           canonRoot,
		ExpectedGitDir:     prevGD,
		ExpectedInstanceID: prevInst,
		ExpectedBranch:     "",
		HasBranchPin:       true,
		RequireInstancePin: true,
	}
	if err := a.rebindLegacyWorktreeTargetWithPin(detachedPin); err != nil {
		t.Fatalf("detached HEAD rebind failed: %v", err)
	}

	reboundHub := hub.Target(spec.TargetID)
	if reboundHub == nil || !reboundHub.WorktreeDetached || reboundHub.Branch != "" || reboundHub.WorktreeInstanceID != instDet || reboundHub.PendingRebindTxID != "" {
		t.Fatalf("Hub MUST persist WorktreeDetached=true and Branch=''; got %+v", reboundHub)
	}
	reboundSess, ok := a.ai.mgr.SessionSnapshot(sess.ID)
	if !ok || !reboundSess.BoundWorktreeDetached || reboundSess.BoundWorktreeBranch != "" || reboundSess.BoundWorktreeInstanceID != instDet {
		t.Fatalf("Session MUST persist BoundWorktreeDetached=true and BoundWorktreeBranch=''; ok=%v snap=%+v", ok, reboundSess)
	}
	reboundDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
	if err != nil || reboundDisk == nil || !reboundDisk.BoundWorktreeDetached || reboundDisk.BoundWorktreeBranch != "" {
		t.Fatalf("Disk session MUST persist BoundWorktreeDetached=true; err=%v loaded=%+v", err, reboundDisk)
	}

	// Control while still detached: launch & delete identity checks succeed.
	if okLaunch, reason := a.canLaunchManagedTargetWithPolicy(hub, reboundHub, sess.ID, wtDir, true); !okLaunch {
		t.Fatalf("expected canLaunchManagedTargetWithPolicy to allow unchanged detached HEAD; got reason=%q", reason)
	}
	if _, _, _, _, err := verifyWorktreeIdentityForDelete(context.Background(), canonRoot, wtDir, reboundHub.WorktreeGitDir, reboundHub.WorktreeInstanceID, reboundHub.Branch, reboundHub.WorktreeDetached); err != nil {
		t.Fatalf("expected verifyWorktreeIdentityForDelete to allow unchanged detached HEAD; got %v", err)
	}

	// Switch the confirmed detached worktree to a new named branch.
	mustRunGitInDir(t, wtDir, "checkout", "-b", "switched-named-branch")

	// 1. Send guard MUST block follow-up and offer rebind.
	reboundSess, _ = a.ai.mgr.SessionSnapshot(sess.ID)
	guard := a.evaluateAISessionSendGuard(reboundSess)
	if !guard.blocked {
		t.Fatalf("evaluateAISessionSendGuard MUST block after detached worktree switched to named branch; guard=%+v", guard)
	}

	// 2. Unified launch policy MUST block writable launch.
	if okLaunch, reason := a.canLaunchManagedTargetWithPolicy(hub, hub.Target(spec.TargetID), sess.ID, wtDir, true); okLaunch {
		t.Fatal("canLaunchManagedTargetWithPolicy MUST block after detached worktree switched to named branch")
	} else if reason != "worktree_identity_mismatch" {
		t.Fatalf("expected reason='worktree_identity_mismatch', got %q", reason)
	}

	// 3. Delete identity verification MUST refuse.
	curForDel := hub.Target(spec.TargetID)
	if _, _, _, _, delErr := verifyWorktreeIdentityForDelete(context.Background(), canonRoot, wtDir, curForDel.WorktreeGitDir, curForDel.WorktreeInstanceID, curForDel.Branch, curForDel.WorktreeDetached); delErr == nil {
		t.Fatal("verifyWorktreeIdentityForDelete MUST refuse after detached worktree switched to named branch")
	}

	// 4. Review Tab UI MUST detect mismatch banner and show rebind action.
	a.openAgentReviewTab(spec.TargetID, true)
	tt.Frame()
	if !hasTextContaining(tt.Texts(), "确认重绑当前工作树") {
		t.Fatalf("Review Tab MUST flag detached->named branch mismatch with rebind action; texts=%v", tt.Texts())
	}

	// 5. runAgentVerifyAsync MUST refuse/abort verification and mark AvailIdentityMismatch.
	rt := a.activeAgentReviewTab()
	a.runAgentDiskVerifyAsync(rt, hub.Target(spec.TargetID))
	dl := time.Now().Add(15 * time.Second)
	for time.Now().Before(dl) {
		drainUI()
		cur := hub.Target(spec.TargetID)
		if !rt.verifying && cur != nil && cur.VerifyState != ai.VerifyVerifying {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainUI()
	afterVerify := hub.Target(spec.TargetID)
	if afterVerify == nil || afterVerify.VerifyState == ai.VerifyPassed || afterVerify.Availability != ai.AvailIdentityMismatch {
		t.Fatalf("runAgentVerifyAsync MUST refuse detached->named branch drift and mark AvailIdentityMismatch; got spec=%+v err=%q", afterVerify, rt.actionErr)
	}
	if strings.TrimSpace(rt.actionErr) == "" {
		t.Fatal("expected non-empty rt.actionErr after refused detached->named branch verify")
	}
}

// R8 P2-1 (TestEighthVerifySupersession): Verifies that when an exited verify
// op's self-heal listener observes supersession (new op, RunID rotation, or
// target deletion), it leaves the new op untouched and clears ONLY the matching
// stale exitedVerifyOps marker before unsubscribing.
func TestR8SupersededVerifyOpClearsStaleExitedMarker(t *testing.T) {
	newVerifyingSpec := func(hub *ai.Hub, tid, runID, opID string) *ai.TargetSpec {
		sp := &ai.TargetSpec{
			TargetID:         tid,
			RunID:            runID,
			Version:          1,
			RepoCanonicalID:  t.TempDir(),
			Workdir:          t.TempDir(),
			Title:            "R8 Verify Supersession",
			Location:         ai.LocationLive,
			Permission:       ai.PermRequireApproval,
			ExecState:        ai.ExecCompleted,
			Availability:     ai.AvailAvailable,
			LandState:        ai.LandNone,
			CleanupState:     ai.CleanupNone,
			VerifyState:      ai.VerifyVerifying,
			ActiveVerifyOpID: opID,
			CreatedAt:        time.Now(),
			UpdatedAt:        time.Now(),
		}
		if err := hub.UpsertTargetCASRun(sp, "", 0); err != nil {
			t.Fatalf("UpsertTargetCASRun(initial): %v", err)
		}
		return sp
	}

	t.Run("superseded_by_new_op", func(t *testing.T) {
		hub := ai.NewHub(t.TempDir())
		tid := ai.NewTargetID()
		runID := ai.NewRunID()
		op1 := ai.NewVerifyOpID()
		op2 := ai.NewVerifyOpID()
		t.Cleanup(func() {
			clearExitedVerifyOp(tid, op1)
			clearExitedVerifyOp(tid, op2)
			unregisterLiveVerifyOp(tid, op2)
		})

		spec := newVerifyingSpec(hub, tid, runID, op1)
		markVerifyOpExited(tid, runID, op1)
		if !isVerifyOpExited(tid, runID, op1) {
			t.Fatal("expected op1 to be marked exited")
		}
		armExitedVerifyOpReclaim(hub, tid, runID, op1)

		// Supersede op1 with a live op2 on the same RunID.
		op2Ctx, op2Cancel := context.WithCancel(context.Background())
		defer op2Cancel()
		registerLiveVerifyOpForRun(tid, runID, op2, op2Ctx)

		superseded := spec.Clone()
		superseded.ActiveVerifyOpID = op2
		superseded.VerifyState = ai.VerifyVerifying
		superseded.Version = spec.Version + 1
		superseded.UpdatedAt = time.Now()
		if err := hub.UpsertTargetCASRun(superseded, runID, spec.Version); err != nil {
			t.Fatalf("supersede with op2: %v", err)
		}

		cur := hub.Target(tid)
		if cur == nil || cur.VerifyState != ai.VerifyVerifying || cur.ActiveVerifyOpID != op2 {
			t.Fatalf("op2 MUST remain untouched after superseding op1; got %+v", cur)
		}
		if isVerifyOpExited(tid, runID, op1) {
			t.Fatalf("stale exitedVerifyOps marker for superseded op1 MUST be cleared on unsubscribe")
		}
	})

	t.Run("superseded_by_run_rotation", func(t *testing.T) {
		hub := ai.NewHub(t.TempDir())
		tid := ai.NewTargetID()
		run1 := ai.NewRunID()
		run2 := ai.NewRunID()
		op1 := ai.NewVerifyOpID()
		op2 := ai.NewVerifyOpID()
		t.Cleanup(func() {
			clearExitedVerifyOp(tid, op1)
			clearExitedVerifyOp(tid, op2)
			unregisterLiveVerifyOp(tid, op2)
		})

		spec := newVerifyingSpec(hub, tid, run1, op1)
		markVerifyOpExited(tid, run1, op1)
		armExitedVerifyOpReclaim(hub, tid, run1, op1)

		op2Ctx, op2Cancel := context.WithCancel(context.Background())
		defer op2Cancel()
		registerLiveVerifyOpForRun(tid, run2, op2, op2Ctx)

		rotated := spec.Clone()
		rotated.RunID = run2
		rotated.ActiveVerifyOpID = op2
		rotated.VerifyState = ai.VerifyVerifying
		rotated.Version = spec.Version + 1
		rotated.UpdatedAt = time.Now()
		if err := hub.ReplaceTargetRun(rotated, run1, spec.Version); err != nil {
			t.Fatalf("ReplaceTargetRun: %v", err)
		}

		cur := hub.Target(tid)
		if cur == nil || cur.RunID != run2 || cur.VerifyState != ai.VerifyVerifying || cur.ActiveVerifyOpID != op2 {
			t.Fatalf("rotated run2/op2 MUST remain untouched; got %+v", cur)
		}
		if isVerifyOpExited(tid, run1, op1) {
			t.Fatalf("stale exitedVerifyOps marker for rotated run1/op1 MUST be cleared on unsubscribe")
		}
	})

	t.Run("target_deleted", func(t *testing.T) {
		hub := ai.NewHub(t.TempDir())
		tid := ai.NewTargetID()
		run1 := ai.NewRunID()
		op1 := ai.NewVerifyOpID()
		t.Cleanup(func() { clearExitedVerifyOp(tid, op1) })

		_ = newVerifyingSpec(hub, tid, run1, op1)
		markVerifyOpExited(tid, run1, op1)
		armExitedVerifyOpReclaim(hub, tid, run1, op1)

		hub.RemoveTarget(tid)
		if hub.Target(tid) != nil {
			t.Fatal("expected target to be removed")
		}
		if isVerifyOpExited(tid, run1, op1) {
			t.Fatalf("stale exitedVerifyOps marker for deleted target MUST be cleared on unsubscribe")
		}
	})

	t.Run("clear_if_run_scoped", func(t *testing.T) {
		tid := ai.NewTargetID()
		opID := ai.NewVerifyOpID()
		t.Cleanup(func() { clearExitedVerifyOp(tid, opID) })

		markVerifyOpExited(tid, "run-new", opID)
		clearExitedVerifyOpIfRun(tid, "run-old", opID)
		if !isVerifyOpExited(tid, "run-new", opID) {
			t.Fatal("clearExitedVerifyOpIfRun with mismatched runID MUST NOT clear newer run's marker")
		}
		clearExitedVerifyOpIfRun(tid, "run-new", opID)
		if isVerifyOpExited(tid, "run-new", opID) {
			t.Fatal("clearExitedVerifyOpIfRun with matching runID MUST clear the marker")
		}
	})
}

func setupR9RebindFixture(t *testing.T, name string) (
	a *App,
	hub *ai.Hub,
	root string,
	wtDir string,
	oldGitDir string,
	newGitDir string,
	newInstID string,
	branch string,
	sess *ai.Session,
	spec *ai.TargetSpec,
	pin worktreeRebindPin,
) {
	t.Helper()
	a, _ = newPlanATestApp(t)
	root = a.eng.RootDir()
	canonRoot := git.CanonicalPath(root)
	hub = a.appHub()
	baseSHA := initTempGitRepoAt(t, root)

	branch = "agent/r9-rebind-" + name
	wtPath := filepath.Join(t.TempDir(), "wt-r9-"+name)
	var err error
	wtDir, err = git.NewRepo(root).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  branch,
		Base:    "HEAD",
	})
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = git.NewRepo(root).RemoveWorktree(context.Background(), wtDir, true)
	})
	newGitDir, newInstID, _, err = ai.StampWorktreeInstanceID(wtDir, root)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	oldGitDir = filepath.Join(canonRoot, ".git", "worktrees", "legacy-"+name)
	sess = ai.NewDraftSession(wtDir, "stub-r9", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
	sess.Title = "Old Session Title " + name
	sess.BoundIsWorktree = true
	sess.BoundRepoRoot = canonRoot
	sess.BoundWorkdir = wtDir
	sess.BoundWorktreeGitDir = oldGitDir
	sess.BoundWorktreeBranch = branch
	sess.BoundWorktreeInstanceID = "" // legacy unstamped
	sess.Messages = []ai.Message{{Role: "user", Text: "persisted turn"}}

	spec = &ai.TargetSpec{
		TargetID:            ai.NewTargetID(),
		RunID:               ai.NewRunID(),
		Version:             1,
		SessionID:           sess.ID,
		RepoCanonicalID:     canonRoot,
		RepoName:            filepath.Base(canonRoot),
		Workdir:             wtDir,
		WorktreeGitDir:      oldGitDir,
		WorktreeInstanceID:  "",
		Title:               "Original Hub Title " + name,
		Location:            ai.LocationWorktree,
		Permission:          ai.PermRequireApproval,
		ExecState:           ai.ExecCompleted,
		Availability:        ai.AvailAvailable,
		LandState:           ai.LandNone,
		CleanupState:        ai.CleanupNone,
		Branch:              branch,
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		HeadCommitSHA:       baseSHA,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	sess.TargetID = spec.TargetID
	a.ai.mgr.PutSession(sess)
	if err := a.ai.mgr.Store().Save(sess); err != nil {
		t.Fatalf("Store().Save(initial): %v", err)
	}
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

	pin = worktreeRebindPin{
		TargetID:           spec.TargetID,
		RunID:              spec.RunID,
		SessionID:          sess.ID,
		Version:            spec.Version,
		HasVersionPin:      true,
		Workdir:            wtDir,
		RepoRoot:           canonRoot,
		ExpectedGitDir:     newGitDir,
		ExpectedInstanceID: newInstID,
		ExpectedBranch:     branch,
		HasBranchPin:       true,
		RequireInstancePin: true,
	}
	return
}

// R9 P0-3 (TestNinthRebindFinalPhase physical drift): Observing Phase 1
// (PendingRebindTxID != "") and switching branches or removing+recreating the
// worktree at the same path MUST fail rebind, compensate Hub back to prior
// unstamped binding (preserving concurrent Title edits), and leave Session and
// guards requiring rebind rather than publishing a writable finalized target.
func TestR9RebindPhase2RejectsBranchSwitchAndRecreatedWorktree(t *testing.T) {
	t.Run("branch_switch", func(t *testing.T) {
		a, hub, _, wtDir, oldGitDir, _, newInstID, branch, sess, spec, pin := setupR9RebindFixture(t, "branch-switch")
		var fired atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(spec.TargetID)
			if cur == nil || cur.WorktreeInstanceID != newInstID || cur.PendingRebindTxID == "" {
				return
			}
			if !fired.CompareAndSwap(false, true) {
				return
			}
			// Concurrent legitimate Hub Title edit + branch switch during Phase 1.
			edited := cur.Clone()
			edited.Title = "Concurrent Title During Branch Drift"
			edited.Version = cur.Version + 1
			edited.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(edited, cur.RunID, cur.Version); err != nil {
				t.Errorf("concurrent Hub title CAS failed: %v", err)
			}
			mustRunGitInDir(t, wtDir, "checkout", "-b", "r9-drifted-branch")
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to fail when worktree branch switched after Phase 1 staging")
		}
		if !fired.Load() {
			t.Fatal("expected Phase 1 Hub subscriber to fire")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil {
			t.Fatal("expected Hub target to remain present after compensation")
		}
		if gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST clear PendingRebindTxID after compensation; got %q", gotHub.PendingRebindTxID)
		}
		if gotHub.WorktreeInstanceID != "" || gotHub.WorktreeGitDir != oldGitDir || gotHub.Branch != branch {
			t.Fatalf("Hub MUST restore prior unstamped binding; got inst=%q gitDir=%q branch=%q",
				gotHub.WorktreeInstanceID, gotHub.WorktreeGitDir, gotHub.Branch)
		}
		if gotHub.Title != "Concurrent Title During Branch Drift" {
			t.Fatalf("Hub MUST preserve concurrent Title edit after compensation; got %q", gotHub.Title)
		}
		if !ai.IsLegacyUnstampedWorktreeTarget(gotHub) || ai.CanVerify(gotHub, ai.AccessManage) || ai.CanDeleteWorktree(gotHub, ai.AccessManage) {
			t.Fatalf("Hub MUST fail closed as legacy unstamped after branch-switch compensation; spec=%+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("memory session MUST stay unstamped; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("disk session MUST stay unstamped; err=%v loaded=%+v", err, gotDisk)
		}
		if guard := a.evaluateAISessionSendGuard(gotMem); !guard.blocked {
			t.Fatalf("send guard MUST remain blocked requiring rebind; guard=%+v", guard)
		}
		if okLaunch, _ := a.canLaunchManagedTargetWithPolicy(hub, gotHub, sess.ID, wtDir, true); okLaunch {
			t.Fatal("canLaunchManagedTargetWithPolicy MUST fail closed after compensated branch drift")
		}
	})

	t.Run("recreated_worktree", func(t *testing.T) {
		a, hub, root, wtDir, oldGitDir, _, newInstID, branch, sess, spec, pin := setupR9RebindFixture(t, "recreate")
		var fired atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(spec.TargetID)
			if cur == nil || cur.WorktreeInstanceID != newInstID || cur.PendingRebindTxID == "" {
				return
			}
			if !fired.CompareAndSwap(false, true) {
				return
			}
			edited := cur.Clone()
			edited.Title = "Concurrent Title During Recreate"
			edited.Version = cur.Version + 1
			edited.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(edited, cur.RunID, cur.Version); err != nil {
				t.Errorf("concurrent Hub title CAS failed: %v", err)
			}
			mustRunGitInDir(t, root, "worktree", "remove", "--force", wtDir)
			mustRunGitInDir(t, root, "worktree", "add", wtDir, branch)
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to fail when worktree was removed and recreated at same path after Phase 1 staging")
		}
		if !fired.Load() {
			t.Fatal("expected Phase 1 Hub subscriber to fire")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil {
			t.Fatal("expected Hub target to remain present after compensation")
		}
		if gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST clear PendingRebindTxID after compensation; got %q", gotHub.PendingRebindTxID)
		}
		if gotHub.WorktreeInstanceID != "" || gotHub.WorktreeGitDir != oldGitDir || gotHub.Branch != branch {
			t.Fatalf("Hub MUST restore prior unstamped binding; got inst=%q gitDir=%q branch=%q",
				gotHub.WorktreeInstanceID, gotHub.WorktreeGitDir, gotHub.Branch)
		}
		if gotHub.Title != "Concurrent Title During Recreate" {
			t.Fatalf("Hub MUST preserve concurrent Title edit after compensation; got %q", gotHub.Title)
		}
		if !ai.IsLegacyUnstampedWorktreeTarget(gotHub) || ai.CanVerify(gotHub, ai.AccessManage) || ai.CanDeleteWorktree(gotHub, ai.AccessManage) {
			t.Fatalf("Hub MUST fail closed as legacy unstamped after recreated-worktree compensation; spec=%+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("memory session MUST stay unstamped; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("disk session MUST stay unstamped; err=%v loaded=%+v", err, gotDisk)
		}
		if guard := a.evaluateAISessionSendGuard(gotMem); !guard.blocked {
			t.Fatalf("send guard MUST remain blocked requiring rebind; guard=%+v", guard)
		}
		if okLaunch, _ := a.canLaunchManagedTargetWithPolicy(hub, gotHub, sess.ID, wtDir, true); okLaunch {
			t.Fatal("canLaunchManagedTargetWithPolicy MUST fail closed after compensated worktree recreation")
		}
	})
}

// R9 P0-3 (TestNinthRebindFinalPhase/final-put, final-target, final-run &
// TestNinthFinalizeEpoch): In the second Hub notification (when
// PendingRebindTxID transitions from txID to ""), concurrent PutSession,
// Session.TargetID mutation, and Hub RunID rotation MUST all return conflict
// errors; final-put and final-target MUST compensate Hub back to prior binding
// while preserving concurrent Title edits; final-run MUST leave the new run
// untouched; and broker SessionEpoch MUST already be bumped from 0 to 1 BEFORE
// the Phase 2 Hub notification fires.
func TestR9RebindPhase2RejectsConcurrentPutSessionTargetSwitchAndRunRotation(t *testing.T) {
	subscribeOnFinalize := func(hub *ai.Hub, targetID, newInstID string, onFinalize func(cur *ai.TargetSpec)) (unsub func(), fired *atomic.Bool) {
		var stagedTxID atomic.Value
		fired = &atomic.Bool{}
		unsub = hub.Subscribe(func() {
			cur := hub.Target(targetID)
			if cur == nil {
				return
			}
			if cur.WorktreeInstanceID == newInstID && cur.PendingRebindTxID != "" {
				stagedTxID.Store(cur.PendingRebindTxID)
				return
			}
			prevTx, _ := stagedTxID.Load().(string)
			if prevTx == "" || cur.PendingRebindTxID != "" || cur.WorktreeInstanceID != newInstID {
				return
			}
			if !fired.CompareAndSwap(false, true) {
				return
			}
			onFinalize(cur)
		})
		return unsub, fired
	}

	t.Run("final-put", func(t *testing.T) {
		a, hub, _, wtDir, oldGitDir, _, newInstID, branch, sess, spec, pin := setupR9RebindFixture(t, "final-put")
		if ep0 := a.ai.mgr.Broker().SessionEpoch(sess.ID); ep0 != 0 {
			t.Fatalf("expected initial broker SessionEpoch=0, got %d", ep0)
		}

		var epochAtPhase2 atomic.Uint64
		unsub, fired := subscribeOnFinalize(hub, spec.TargetID, newInstID, func(cur *ai.TargetSpec) {
			// Broker SessionEpoch MUST already be bumped from 0 to 1 BEFORE Phase 2 notification!
			epochAtPhase2.Store(a.ai.mgr.Broker().SessionEpoch(sess.ID))

			// Replace Session with an identical cloned snapshot via PutSession (TestNinthFinalizeEpoch).
			if snap, ok := a.ai.mgr.SessionSnapshot(sess.ID); ok {
				replacement := snap
				replacement.Messages = append([]ai.Message(nil), snap.Messages...)
				a.ai.mgr.PutSession(&replacement)
			}

			// Concurrent Hub Title edit on the same RunID must be preserved during compensation.
			edited := cur.Clone()
			edited.Title = "Phase2 Concurrent Hub Title Put"
			edited.Version = cur.Version + 1
			edited.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(edited, cur.RunID, cur.Version); err != nil {
				t.Errorf("concurrent Hub title CAS failed: %v", err)
			}
		})
		defer unsub()

		err := a.rebindLegacyWorktreeTargetWithPin(pin)
		if !errors.Is(err, ai.ErrSessionReplaced) {
			t.Fatalf("rebind with PutSession during Phase 2 notification = %v; want ErrSessionReplaced", err)
		}
		if !fired.Load() {
			t.Fatal("expected Phase 2 Hub subscriber to fire")
		}
		if gotEpoch := epochAtPhase2.Load(); gotEpoch != 1 {
			t.Fatalf("broker SessionEpoch at Phase 2 notification = %d; want 1 (bumped BEFORE Phase 2 publish)", gotEpoch)
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil {
			t.Fatal("expected Hub target to remain present after post-finalize compensation")
		}
		if gotHub.RunID != spec.RunID {
			t.Fatalf("Hub RunID changed unexpectedly: got %q, want %q", gotHub.RunID, spec.RunID)
		}
		if gotHub.Title != "Phase2 Concurrent Hub Title Put" {
			t.Fatalf("Hub MUST preserve concurrent Title edit after post-finalize compensation; got %q", gotHub.Title)
		}
		if gotHub.WorktreeInstanceID != "" || gotHub.WorktreeGitDir != oldGitDir || gotHub.Branch != branch || gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST compensate back to prior unstamped binding; got %+v", gotHub)
		}
		if !ai.IsLegacyUnstampedWorktreeTarget(gotHub) || ai.CanVerify(gotHub, ai.AccessManage) || ai.CanDeleteWorktree(gotHub, ai.AccessManage) {
			t.Fatalf("Hub MUST fail closed as legacy unstamped after final-put compensation; spec=%+v", gotHub)
		}
		if okLaunch, _ := a.canLaunchManagedTargetWithPolicy(hub, gotHub, sess.ID, wtDir, true); okLaunch {
			t.Fatal("canLaunchManagedTargetWithPolicy MUST fail closed after final-put compensation")
		}
		if gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID); ok {
			if guard := a.evaluateAISessionSendGuard(gotMem); !guard.blocked {
				t.Fatalf("send guard MUST fail closed after final-put compensation; guard=%+v", guard)
			}
		}
	})

	t.Run("final-target", func(t *testing.T) {
		a, hub, _, wtDir, oldGitDir, _, newInstID, branch, sess, spec, pin := setupR9RebindFixture(t, "final-target")
		unsub, fired := subscribeOnFinalize(hub, spec.TargetID, newInstID, func(cur *ai.TargetSpec) {
			a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
				s.TargetID = "tgt-switched-phase2"
			})
			edited := cur.Clone()
			edited.Title = "Phase2 Concurrent Hub Title Target"
			edited.Version = cur.Version + 1
			edited.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(edited, cur.RunID, cur.Version); err != nil {
				t.Errorf("concurrent Hub title CAS failed: %v", err)
			}
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to fail when Session.TargetID changed during Phase 2 notification")
		}
		if !fired.Load() {
			t.Fatal("expected Phase 2 Hub subscriber to fire")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil {
			t.Fatal("expected Hub target to remain present after post-finalize compensation")
		}
		if gotHub.Title != "Phase2 Concurrent Hub Title Target" {
			t.Fatalf("Hub MUST preserve concurrent Title edit after post-finalize compensation; got %q", gotHub.Title)
		}
		if gotHub.WorktreeInstanceID != "" || gotHub.WorktreeGitDir != oldGitDir || gotHub.Branch != branch || gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST compensate back to prior unstamped binding; got %+v", gotHub)
		}
		if !ai.IsLegacyUnstampedWorktreeTarget(gotHub) || ai.CanVerify(gotHub, ai.AccessManage) || ai.CanDeleteWorktree(gotHub, ai.AccessManage) {
			t.Fatalf("Hub MUST fail closed as legacy unstamped after final-target compensation; spec=%+v", gotHub)
		}
		if okLaunch, _ := a.canLaunchManagedTargetWithPolicy(hub, gotHub, sess.ID, wtDir, true); okLaunch {
			t.Fatal("canLaunchManagedTargetWithPolicy MUST fail closed after final-target compensation")
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.BoundWorktreeGitDir != oldGitDir || gotMem.TargetID != "tgt-switched-phase2" {
			t.Fatalf("memory session MUST roll back binding while preserving new TargetID; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.BoundWorktreeGitDir != oldGitDir || gotDisk.TargetID != "tgt-switched-phase2" {
			t.Fatalf("disk session MUST roll back binding while preserving new TargetID; err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("final-run", func(t *testing.T) {
		a, hub, _, wtDir, oldGitDir, _, newInstID, _, sess, spec, pin := setupR9RebindFixture(t, "final-run")
		newRunID := ai.NewRunID()
		unsub, fired := subscribeOnFinalize(hub, spec.TargetID, newInstID, func(cur *ai.TargetSpec) {
			rotated := cur.Clone()
			rotated.RunID = newRunID
			rotated.Version = cur.Version + 1
			rotated.Title = "Phase2 Rotated New Run"
			rotated.SessionID = "sess-phase2-new-run"
			rotated.WorktreeInstanceID = ""
			rotated.PendingRebindTxID = ""
			rotated.UpdatedAt = time.Now()
			if err := hub.ReplaceTargetRun(rotated, cur.RunID, cur.Version); err != nil {
				t.Errorf("ReplaceTargetRun failed: %v", err)
			}
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to return conflict error when Hub RunID rotated during Phase 2 notification")
		}
		if !fired.Load() {
			t.Fatal("expected Phase 2 Hub subscriber to fire")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.RunID != newRunID || gotHub.Title != "Phase2 Rotated New Run" || gotHub.SessionID != "sess-phase2-new-run" || gotHub.WorktreeInstanceID != "" || gotHub.PendingRebindTxID != "" {
			t.Fatalf("rotated new run in Hub MUST remain completely untouched; got %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("memory session MUST roll back to prior unstamped binding after final-run conflict; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("disk session MUST roll back to prior unstamped binding after final-run conflict; err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("final-title-only-control", func(t *testing.T) {
		a, hub, _, wtDir, _, _, newInstID, _, sess, spec, pin := setupR9RebindFixture(t, "final-title-ok")
		var epochAtPhase2 atomic.Uint64
		unsub, fired := subscribeOnFinalize(hub, spec.TargetID, newInstID, func(cur *ai.TargetSpec) {
			epochAtPhase2.Store(a.ai.mgr.Broker().SessionEpoch(sess.ID))
			edited := cur.Clone()
			edited.Title = "Phase2 Concurrent Hub Title Kept"
			edited.Version = cur.Version + 1
			edited.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(edited, cur.RunID, cur.Version); err != nil {
				t.Errorf("concurrent Hub title CAS failed: %v", err)
			}
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err != nil {
			t.Fatalf("expected rebind with benign Phase 2 Title edit to succeed; got %v", err)
		}
		if !fired.Load() {
			t.Fatal("expected Phase 2 Hub subscriber to fire")
		}
		if gotEpoch := epochAtPhase2.Load(); gotEpoch != 1 {
			t.Fatalf("broker SessionEpoch at Phase 2 notification = %d; want 1", gotEpoch)
		}
		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.Title != "Phase2 Concurrent Hub Title Kept" || gotHub.WorktreeInstanceID != newInstID || gotHub.PendingRebindTxID != "" || !ai.CanVerify(gotHub, ai.AccessManage) {
			t.Fatalf("Hub MUST preserve Phase 2 Title and finalized binding; got %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != newInstID {
			t.Fatalf("memory session MUST hold new instance %q; ok=%v snap=%+v", newInstID, ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != newInstID {
			t.Fatalf("disk session MUST hold new instance %q; err=%v loaded=%+v", newInstID, err, gotDisk)
		}
	})
}

type r10PluginTestBackend struct {
	id     string
	kind   ai.BackendKind
	calls  atomic.Int32
	onTurn func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error
}

func (b *r10PluginTestBackend) ID() string           { return b.id }
func (b *r10PluginTestBackend) Name() string         { return b.id }
func (b *r10PluginTestBackend) Kind() ai.BackendKind { return b.kind }
func (b *r10PluginTestBackend) Available() bool      { return true }
func (b *r10PluginTestBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{SupportsDirectTools: true}
}
func (b *r10PluginTestBackend) RunTurn(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	b.calls.Add(1)
	if b.onTurn != nil {
		return b.onTurn(ctx, req, emit)
	}
	emit(ai.Event{Kind: ai.EventDone})
	return nil
}

func newR10PluginWorkflowApp(t *testing.T, repoDir string) (*App, *ai.Hub) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	eng, err := engine.New(repoDir, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	eng.SetAutoStartLSP(false)
	app := newAppWithOptions(eng, "", filepath.Join(home, "settings.json"), true, false)
	app.ai.show = true
	app.ai.width = 470
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub
	winID := app.windowID()
	hub.RegisterWindowRoots(winID, []string{repoDir})
	t.Cleanup(func() {
		hub.UnregisterWindow(winID)
		app.stopAllTimers()
		app.cleanupPerAppCaches()
		app.closePlugins()
		if mgr := app.ai.mgrAtomic.Load(); mgr != nil {
			mgr.Close()
		}
		_ = eng.Close()
	})
	return app, hub
}

// R10-P1-3 (TestSeventhPluginBoundTask/healthy): Launching a current-branch
// (Live) plugin workflow while viewing a healthy ExecCompleted writable Live
// task bound to the same root MUST create an isolated workflow session (never
// reusing the task-bound session), succeed with the workflow's own Live write
// lease, edit the target file from "old" to "new", and add 0 messages to the
// original bound task session — while keeping target_inactive, Live write slot
// validation, and busy-chat protections strictly intact.
func TestR10PluginWorkflowOnHealthyCompletedLiveTaskUsesIsolatedSession(t *testing.T) {
	runBoundHealthyCase := func(t *testing.T, linkBySessionIDOnly bool) {
		t.Helper()
		repoDir := t.TempDir()
		initTempGitRepoAt(t, repoDir)
		canonRoot := canonicalWorkspaceKey(repoDir)
		valPath := filepath.Join(repoDir, "value.txt")
		if err := os.WriteFile(valPath, []byte("old\n"), 0o644); err != nil {
			t.Fatalf("write value.txt: %v", err)
		}

		app, hub := newR10PluginWorkflowApp(t, repoDir)

		var gotSessID atomic.Value
		backend := &r10PluginTestBackend{
			id:   "openai",
			kind: ai.BackendOpenAICompat,
			onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
				gotSessID.Store(req.SessionID)
				if err := os.WriteFile(filepath.Join(req.PrimaryRoot, "value.txt"), []byte("new\n"), 0o644); err != nil {
					return err
				}
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "workflow updated value.txt"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			},
		}
		app.ai.mgr.RegisterBackend(backend)

		origSess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalBypass)
		origSess.ID = "sess-r10-healthy-live-task"
		origSess.BoundWorkdir = repoDir
		origSess.BoundRepoRoot = canonRoot

		targetID := ai.NewTargetID()
		if !linkBySessionIDOnly {
			origSess.TargetID = targetID
		}
		now := time.Now()
		spec := &ai.TargetSpec{
			TargetID:        targetID,
			RunID:           ai.NewRunID(),
			Version:         1,
			SessionID:       origSess.ID,
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(repoDir),
			Workdir:         repoDir,
			Title:           "Completed Healthy Live Task",
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		hub.UpsertTarget(spec)
		app.ai.mgr.PutSession(origSess)
		app.ai.activeID = origSess.ID

		// Confirm preconditions: UI send guard sees a healthy completed Live task,
		// while direct admission on the completed bound task STILL rejects with target_inactive.
		origSnap, ok := app.ai.mgr.SessionSnapshot(origSess.ID)
		if !ok {
			t.Fatal("missing original bound session snapshot")
		}
		if guard := app.evaluateAISessionSendGuard(origSnap); guard.blocked {
			t.Fatalf("expected healthy completed Live task send guard unblocked, got %+v", guard)
		}
		if err := app.canAdmitSessionTurn(app.ai.mgr, ai.TurnStartAdmission{
			SessionID:   origSess.ID,
			PrimaryRoot: repoDir,
			Writable:    true,
		}); err == nil || !strings.Contains(err.Error(), "target_inactive") {
			t.Fatalf("target_inactive validation MUST remain intact for completed bound task, got err=%v", err)
		}

		postCh := make(chan func(), 64)
		app.setTestPostUIHook(func(fn func()) {
			select {
			case postCh <- fn:
			default:
			}
		})

		app.plugins.wfModal = pluginWorkflowModalState{
			Open:         true,
			PluginID:     "test-plugin",
			Mode:         workflow.ModeCurrentBranch,
			RunVet:       false,
			RunTests:     false,
			MaxFixRounds: 0,
			Spec: &godeplugin.WorkflowLaunchSpec{
				Title:    "R10 Healthy Bound Live Fix",
				IssueKey: "ISSUE-R10-1",
				Prompt:   "update value.txt from old to new",
			},
		}
		app.launchPluginWorkflow()

		deadline := time.Now().Add(5 * time.Second)
		for (!app.plugins.wfRun.Done || hub.Scheduler().Holder(canonRoot) != "") && time.Now().Before(deadline) {
			select {
			case fn := <-postCh:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		if !app.plugins.wfRun.Done || app.plugins.wfRun.Err != "" {
			t.Fatalf("expected current-branch plugin workflow to succeed on healthy completed Live task, got wfRun=%+v", app.plugins.wfRun)
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
			t.Fatalf("expected LiveWriteScheduler released after workflow completion, still held by %q", holder)
		}
		if backend.calls.Load() != 1 {
			t.Fatalf("expected exactly 1 backend call, got %d", backend.calls.Load())
		}
		raw, err := os.ReadFile(valPath)
		if err != nil {
			t.Fatalf("read value.txt: %v", err)
		}
		if string(raw) != "new\n" {
			t.Fatalf("expected value.txt updated from 'old\\n' to 'new\\n', got %q", string(raw))
		}

		usedSessID, _ := gotSessID.Load().(string)
		if usedSessID == "" || usedSessID == origSess.ID {
			t.Fatalf("expected isolated workflow session distinct from bound task session %q, got %q", origSess.ID, usedSessID)
		}
		wfSnap, wfOK := app.ai.mgr.SessionSnapshot(usedSessID)
		if !wfOK {
			t.Fatalf("expected isolated workflow session %q in manager", usedSessID)
		}
		if strings.TrimSpace(wfSnap.TargetID) != "" {
			t.Fatalf("isolated workflow session MUST NOT carry a conflicting TargetID, got %q", wfSnap.TargetID)
		}
		if wfSnap.Approval == ai.ApprovalBypass {
			t.Fatalf("isolated workflow session MUST NOT inherit ApprovalBypass from task session, got %q", wfSnap.Approval)
		}

		afterOrig, ok := app.ai.mgr.SessionSnapshot(origSess.ID)
		if !ok {
			t.Fatal("original bound task session disappeared")
		}
		if len(afterOrig.Messages) != 0 {
			t.Fatalf("original bound task session MUST receive 0 messages, got %d (%+v)", len(afterOrig.Messages), afterOrig.Messages)
		}
		if afterOrig.Approval != ai.ApprovalBypass {
			t.Fatalf("original bound task session approval mutated: got %q", afterOrig.Approval)
		}
	}

	t.Run("healthy_completed_live_task", func(t *testing.T) {
		runBoundHealthyCase(t, false)
	})

	t.Run("healthy_completed_live_task_session_id_link_only", func(t *testing.T) {
		runBoundHealthyCase(t, true)
	})

	t.Run("busy_live_chat_still_blocked_without_canceling", func(t *testing.T) {
		repoDir := t.TempDir()
		initTempGitRepoAt(t, repoDir)
		canonRoot := canonicalWorkspaceKey(repoDir)
		valPath := filepath.Join(repoDir, "value.txt")
		if err := os.WriteFile(valPath, []byte("old\n"), 0o644); err != nil {
			t.Fatalf("write value.txt: %v", err)
		}
		mustRunGitInDir(t, repoDir, "add", "value.txt")
		mustRunGitInDir(t, repoDir, "commit", "-m", "add value.txt")

		app, hub := newR10PluginWorkflowApp(t, repoDir)

		chatStarted := make(chan struct{}, 1)
		chatRelease := make(chan struct{})
		var releaseOnce sync.Once
		releaseChat := func() { releaseOnce.Do(func() { close(chatRelease) }) }
		t.Cleanup(releaseChat)

		var canceled atomic.Bool
		backend := &r10PluginTestBackend{
			id:   "openai",
			kind: ai.BackendOpenAICompat,
			onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
				select {
				case chatStarted <- struct{}{}:
				default:
				}
				select {
				case <-chatRelease:
				case <-ctx.Done():
					canceled.Store(true)
					return ctx.Err()
				}
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "busy chat done intact"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			},
		}
		app.ai.mgr.RegisterBackend(backend)

		busySess := app.ensureActiveAISession()
		app.ai.mgr.UpdateSession(busySess.ID, func(s *ai.Session) {
			s.BackendID = backend.ID()
			s.BackendKind = ai.BackendOpenAICompat
			s.Mode = ai.ModeAgent
			s.Approval = ai.ApprovalReview
		})
		app.sendRawAIPrompt(busySess, "keep busy chat active")
		select {
		case <-chatStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for busy live chat to start")
		}
		if !app.ai.mgr.IsRunning(busySess.ID) {
			t.Fatal("expected busy live chat to be running")
		}

		postCh := make(chan func(), 64)
		app.setTestPostUIHook(func(fn func()) {
			select {
			case postCh <- fn:
			default:
			}
		})

		// 1. Active session IS the busy Live chat -> launching ModeNewBranch plugin workflow
		// MUST block cleanly without switching branches, canceling, or stomping busySess.
		app.plugins.wfModal = pluginWorkflowModalState{
			Open:         true,
			PluginID:     "test-plugin",
			Mode:         workflow.ModeNewBranch,
			BranchName:   "feat/should-not-checkout",
			RunVet:       false,
			RunTests:     false,
			MaxFixRounds: 0,
			Spec: &godeplugin.WorkflowLaunchSpec{
				Title:    "Blocked while busy chat active",
				IssueKey: "ISSUE-R10-BUSY-1",
				Prompt:   "should not run",
			},
		}
		app.launchPluginWorkflow()

		deadline := time.Now().Add(5 * time.Second)
		for (!app.plugins.wfRun.Done || hub.Scheduler().Holder(canonRoot) != "") && time.Now().Before(deadline) {
			select {
			case fn := <-postCh:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		if !app.plugins.wfRun.Done || app.plugins.wfRun.Err == "" {
			t.Fatalf("expected plugin workflow blocked while busy live chat active, got wfRun=%+v", app.plugins.wfRun)
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
			t.Fatalf("expected LiveWriteScheduler released after busy-chat block, still held by %q", holder)
		}
		if canceled.Load() || !app.ai.mgr.IsRunning(busySess.ID) {
			t.Fatalf("busy live chat MUST remain running and uncanceled; canceled=%v running=%v", canceled.Load(), app.ai.mgr.IsRunning(busySess.ID))
		}
		if backend.calls.Load() != 1 {
			t.Fatalf("expected 0 extra backend calls while busy chat running, got total=%d", backend.calls.Load())
		}
		if br := mustRunGitInDir(t, repoDir, "rev-parse", "--abbrev-ref", "HEAD"); br != "main" {
			t.Fatalf("ModeNewBranch workflow MUST NOT switch git branch while busy chat is running; got branch %q", br)
		}

		// 2. Switch UI to a healthy completed bound Live task on the SAME root while
		// busySess is still running -> isolated wfSess MUST ALSO be blocked cleanly
		// without canceling or stomping busySess!
		completedSess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		completedSess.ID = "sess-r10-completed-while-busy"
		completedTID := ai.NewTargetID()
		completedSess.TargetID = completedTID
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        completedTID,
			RunID:           ai.NewRunID(),
			Version:         1,
			SessionID:       completedSess.ID,
			RepoCanonicalID: canonRoot,
			Workdir:         repoDir,
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		})
		app.ai.mgr.PutSession(completedSess)
		app.ai.activeID = completedSess.ID

		app.plugins.wfModal = pluginWorkflowModalState{
			Open:         true,
			PluginID:     "test-plugin",
			Mode:         workflow.ModeCurrentBranch,
			RunVet:       false,
			RunTests:     false,
			MaxFixRounds: 0,
			Spec: &godeplugin.WorkflowLaunchSpec{
				Title:    "Blocked while background busy chat active",
				IssueKey: "ISSUE-R10-BUSY-2",
				Prompt:   "should not run concurrently with busy chat",
			},
		}
		app.launchPluginWorkflow()

		deadline = time.Now().Add(5 * time.Second)
		for (!app.plugins.wfRun.Done || hub.Scheduler().Holder(canonRoot) != "") && time.Now().Before(deadline) {
			select {
			case fn := <-postCh:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		if !app.plugins.wfRun.Done || app.plugins.wfRun.Err == "" {
			t.Fatalf("expected isolated workflow session blocked while background busy chat active, got wfRun=%+v", app.plugins.wfRun)
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
			t.Fatalf("expected LiveWriteScheduler released, still held by %q", holder)
		}
		if canceled.Load() || !app.ai.mgr.IsRunning(busySess.ID) {
			t.Fatalf("background busy chat MUST remain running and uncanceled; canceled=%v running=%v", canceled.Load(), app.ai.mgr.IsRunning(busySess.ID))
		}
		if backend.calls.Load() != 1 {
			t.Fatalf("expected 0 extra backend calls, got total=%d", backend.calls.Load())
		}
		if snap, ok := app.ai.mgr.SessionSnapshot(completedSess.ID); !ok || len(snap.Messages) != 0 {
			t.Fatalf("completed bound task session MUST remain untouched with 0 messages; ok=%v len=%d", ok, len(snap.Messages))
		}
		if raw, _ := os.ReadFile(valPath); string(raw) != "old\n" {
			t.Fatalf("expected value.txt untouched ('old\\n'), got %q", string(raw))
		}

		releaseChat()
		deadline = time.Now().Add(3 * time.Second)
		for app.ai.mgr.IsRunning(busySess.ID) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if app.ai.mgr.IsRunning(busySess.ID) {
			t.Fatal("timed out waiting for busy live chat to exit after release")
		}
	})

	t.Run("busy_managed_live_task_holding_scheduler_blocked", func(t *testing.T) {
		repoDir := t.TempDir()
		initTempGitRepoAt(t, repoDir)
		canonRoot := canonicalWorkspaceKey(repoDir)
		valPath := filepath.Join(repoDir, "value.txt")
		if err := os.WriteFile(valPath, []byte("old\n"), 0o644); err != nil {
			t.Fatalf("write value.txt: %v", err)
		}

		app, hub := newR10PluginWorkflowApp(t, repoDir)
		holderTID := ai.NewTargetID()
		holderRunID := ai.NewRunID()
		granted, _ := hub.Scheduler().AcquireOrQueueEntry(canonRoot, ai.LiveWriteEntry{
			TargetID:      holderTID,
			RunID:         holderRunID,
			OwnerWindowID: app.windowID(),
		})
		if !granted {
			t.Fatal("expected initial LiveWriteScheduler acquire to succeed")
		}
		t.Cleanup(func() {
			hub.Scheduler().CompleteRunAndTakeNext(canonRoot, holderTID, holderRunID)
		})

		app.plugins.wfModal = pluginWorkflowModalState{
			Open:         true,
			PluginID:     "test-plugin",
			Mode:         workflow.ModeCurrentBranch,
			RunVet:       false,
			RunTests:     false,
			MaxFixRounds: 0,
			Spec: &godeplugin.WorkflowLaunchSpec{
				Title:    "Blocked while managed Live task holds slot",
				IssueKey: "ISSUE-R10-LOCK",
				Prompt:   "should not launch",
			},
		}
		app.launchPluginWorkflow()

		if !app.plugins.wfModal.Open || app.plugins.wfRun.Active {
			t.Fatalf("expected Live plugin workflow blocked while LiveWriteScheduler held; modalOpen=%v wfActive=%v", app.plugins.wfModal.Open, app.plugins.wfRun.Active)
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != holderTID {
			t.Fatalf("existing LiveWriteScheduler holder MUST remain %q, got %q", holderTID, holder)
		}
		if q := hub.Scheduler().Queue(canonRoot); len(q) != 0 {
			t.Fatalf("rejected Live plugin workflow MUST NOT stay queued, got %v", q)
		}
		if raw, _ := os.ReadFile(valPath); string(raw) != "old\n" {
			t.Fatalf("expected value.txt untouched ('old\\n'), got %q", string(raw))
		}
	})

	t.Run("raw_fs_path_helpers_preserve_trailing_space_and_symlink_dotdot", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
		}
		base := t.TempDir()
		hostDir := filepath.Join(base, "host")
		trailingDir := filepath.Join(base, "host ")
		otherRoot := filepath.Join(base, "other")
		otherHost := filepath.Join(otherRoot, "host")
		otherSub := filepath.Join(otherRoot, "sub")
		for _, d := range []string{hostDir, trailingDir, otherHost, otherSub} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatalf("mkdir %q: %v", d, err)
			}
		}
		aliasLink := filepath.Join(base, "alias")
		if err := os.Symlink(otherSub, aliasLink); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		// Avoid filepath.Join here because Join calls Clean and lexically folds "alias/..".
		sep := string(filepath.Separator)
		dotdotPath := aliasLink + sep + ".." + sep + "host"

		if got := pluginRawFSPath(trailingDir); got != trailingDir {
			t.Fatalf("pluginRawFSPath stripped trailing space: got %q, want %q", got, trailingDir)
		}
		if got := pluginSafeCleanDir(trailingDir); got != trailingDir {
			t.Fatalf("pluginSafeCleanDir stripped trailing space: got %q, want %q", got, trailingDir)
		}
		if pluginSameDir(trailingDir, hostDir) {
			t.Fatalf("pluginSameDir MUST distinguish trailing-space dir %q from %q", trailingDir, hostDir)
		}
		if pluginSameDir(dotdotPath, hostDir) {
			t.Fatalf("pluginSameDir MUST distinguish symlink-dotdot %q from %q", dotdotPath, hostDir)
		}
		if !pluginSameDir(dotdotPath, otherHost) {
			t.Fatalf("pluginSameDir MUST recognize symlink-dotdot %q as same dir as %q", dotdotPath, otherHost)
		}
	})
}

// R10 P0-4 (TestTenthRebindRollback/newer-workdir, old, new-copy, saved-old,
// post-checkout + raw worktree path handling):
//   - Per-field Hub ownership compensation reverts ONLY the binding fields
//     staged by Phase 1 that still match stagedAfter, preserving concurrent
//     Workdir, RepoCanonicalID, Availability (e.g. AvailMissing), and Title.
//   - Concurrent PutSession during Phase 2 converges Hub, memory, AND disk
//     cleanly with zero split-brain while preserving independent newer saves.
//   - Rebind & launch path helpers preserve trailing-space paths and never
//     lexically collapse "<symlink>/..".
func TestR10RebindRollbackPerFieldAndDiskConvergence(t *testing.T) {
	subscribeOnFinalize := func(hub *ai.Hub, targetID, newInstID string, onFinalize func(cur *ai.TargetSpec)) (unsub func(), fired *atomic.Bool) {
		var stagedTxID atomic.Value
		fired = &atomic.Bool{}
		unsub = hub.Subscribe(func() {
			cur := hub.Target(targetID)
			if cur == nil {
				return
			}
			if cur.WorktreeInstanceID == newInstID && cur.PendingRebindTxID != "" {
				stagedTxID.Store(cur.PendingRebindTxID)
				return
			}
			prevTx, _ := stagedTxID.Load().(string)
			if prevTx == "" || cur.PendingRebindTxID != "" || cur.WorktreeInstanceID != newInstID {
				return
			}
			if !fired.CompareAndSwap(false, true) {
				return
			}
			onFinalize(cur)
		})
		return unsub, fired
	}

	t.Run("newer-workdir", func(t *testing.T) {
		a, hub, _, wtDir, oldGitDir, _, newInstID, _, sess, spec, pin := setupR9RebindFixture(t, "r10-newer-workdir")

		// Use a distinct prior branch so we verify Branch itself also reverts
		// while Workdir, Availability, and Title keep their concurrent values.
		const priorBranch = "agent/prior-branch-before-rebind"
		a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
			s.BoundWorktreeBranch = priorBranch
		})
		if snap, ok := a.ai.mgr.SessionSnapshot(sess.ID); ok {
			if err := a.ai.mgr.Store().Save(&snap); err != nil {
				t.Fatalf("save prior branch session: %v", err)
			}
		}
		preSpec := hub.Target(spec.TargetID).Clone()
		preSpec.Branch = priorBranch
		preSpec.Version = preSpec.Version + 1
		preSpec.UpdatedAt = time.Now()
		if err := hub.UpsertTargetCASRun(preSpec, preSpec.RunID, spec.Version); err != nil {
			t.Fatalf("seed prior branch in Hub: %v", err)
		}
		pin.Version = preSpec.Version

		newerDir := t.TempDir()
		newerRepo := t.TempDir()
		unsub, fired := subscribeOnFinalize(hub, spec.TargetID, newInstID, func(cur *ai.TargetSpec) {
			edited := cur.Clone()
			edited.Workdir = newerDir
			edited.RepoCanonicalID = newerRepo
			edited.Availability = ai.AvailMissing
			edited.Title = "Concurrent Title"
			edited.Version = cur.Version + 1
			edited.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(edited, cur.RunID, cur.Version); err != nil {
				t.Errorf("concurrent Hub newer-workdir CAS failed: %v", err)
			}
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to fail when Workdir and Availability mutated concurrently during Phase 2 notification")
		}
		if !fired.Load() {
			t.Fatal("expected Phase 2 Hub subscriber to fire")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil {
			t.Fatal("expected Hub target to remain present after compensation")
		}
		if gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST clear PendingRebindTxID; got %q", gotHub.PendingRebindTxID)
		}
		if gotHub.WorktreeInstanceID != "" || gotHub.WorktreeGitDir != oldGitDir || gotHub.Branch != priorBranch || gotHub.WorktreeDetached {
			t.Fatalf("Hub MUST revert staged worktree identity fields to prior unstamped values; got inst=%q gitDir=%q branch=%q detached=%v",
				gotHub.WorktreeInstanceID, gotHub.WorktreeGitDir, gotHub.Branch, gotHub.WorktreeDetached)
		}
		if gotHub.Workdir != newerDir {
			t.Fatalf("Hub compensation MUST preserve concurrent newer Workdir %q; got %q", newerDir, gotHub.Workdir)
		}
		if gotHub.RepoCanonicalID != newerRepo {
			t.Fatalf("Hub compensation MUST preserve concurrent newer RepoCanonicalID %q; got %q", newerRepo, gotHub.RepoCanonicalID)
		}
		if gotHub.Availability != ai.AvailMissing {
			t.Fatalf("Hub compensation MUST preserve concurrent Availability=AvailMissing; got %q", gotHub.Availability)
		}
		if gotHub.Title != "Concurrent Title" {
			t.Fatalf("Hub compensation MUST preserve concurrent Title; got %q", gotHub.Title)
		}
		if !ai.IsLegacyUnstampedWorktreeTarget(gotHub) || ai.CanVerify(gotHub, ai.AccessManage) || ai.CanSend(gotHub, ai.AccessManage) {
			t.Fatalf("Hub MUST fail closed as legacy unstamped after newer-workdir compensation; spec=%+v", gotHub)
		}
		if okLaunch, _ := a.canLaunchManagedTargetWithPolicy(hub, gotHub, sess.ID, newerDir, true); okLaunch {
			t.Fatal("canLaunchManagedTargetWithPolicy MUST fail closed after newer-workdir compensation")
		}

		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.BoundWorktreeGitDir != oldGitDir || gotMem.BoundWorktreeBranch != priorBranch {
			t.Fatalf("memory session MUST roll back to prior unstamped binding; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.BoundWorktreeGitDir != oldGitDir || gotDisk.BoundWorktreeBranch != priorBranch {
			t.Fatalf("disk session MUST roll back to prior unstamped binding; err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("old", func(t *testing.T) {
		a, hub, _, wtDir, oldGitDir, _, newInstID, branch, sess, spec, pin := setupR9RebindFixture(t, "r10-old")
		oldSnap, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok {
			t.Fatal("missing initial session snapshot")
		}

		unsub, fired := subscribeOnFinalize(hub, spec.TargetID, newInstID, func(cur *ai.TargetSpec) {
			restoredOld := oldSnap
			restoredOld.Messages = append([]ai.Message(nil), oldSnap.Messages...)
			a.ai.mgr.PutSession(&restoredOld)
		})
		defer unsub()

		err := a.rebindLegacyWorktreeTargetWithPin(pin)
		if !errors.Is(err, ai.ErrSessionReplaced) {
			t.Fatalf("rebind with PutSession(old) during Phase 2 = %v; want ErrSessionReplaced", err)
		}
		if !fired.Load() {
			t.Fatal("expected Phase 2 Hub subscriber to fire")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.WorktreeInstanceID != "" || gotHub.WorktreeGitDir != oldGitDir || gotHub.Branch != branch || gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST roll back to prior unstamped binding; got %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("memory session MUST hold prior unstamped binding; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("disk session MUST roll back to prior unstamped binding (no Hub/disk split-brain); err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("new-copy", func(t *testing.T) {
		a, hub, _, wtDir, oldGitDir, _, newInstID, branch, sess, spec, pin := setupR9RebindFixture(t, "r10-new-copy")

		unsub, fired := subscribeOnFinalize(hub, spec.TargetID, newInstID, func(cur *ai.TargetSpec) {
			if curSnap, ok := a.ai.mgr.SessionSnapshot(sess.ID); ok {
				copySnap := curSnap
				copySnap.Messages = append([]ai.Message(nil), curSnap.Messages...)
				a.ai.mgr.PutSession(&copySnap)
			}
		})
		defer unsub()

		err := a.rebindLegacyWorktreeTargetWithPin(pin)
		if !errors.Is(err, ai.ErrSessionReplaced) {
			t.Fatalf("rebind with PutSession(new-copy) during Phase 2 = %v; want ErrSessionReplaced", err)
		}
		if !fired.Load() {
			t.Fatal("expected Phase 2 Hub subscriber to fire")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.WorktreeInstanceID != "" || gotHub.WorktreeGitDir != oldGitDir || gotHub.Branch != branch || gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST roll back to prior unstamped binding; got %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("memory session MUST converge back to prior unstamped binding; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("disk session MUST converge back to prior unstamped binding (zero split-brain); err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("new-copy-saved", func(t *testing.T) {
		a, hub, _, wtDir, oldGitDir, _, newInstID, branch, sess, spec, pin := setupR9RebindFixture(t, "r10-new-copy-saved")

		// Seed prior Availability=AvailMissing so we also verify that when NO
		// concurrent writer mutates Availability, compensation reverts
		// Availability back to AvailMissing (contrast with newer-workdir).
		preSpec := hub.Target(spec.TargetID).Clone()
		preSpec.Availability = ai.AvailMissing
		preSpec.Version = preSpec.Version + 1
		preSpec.UpdatedAt = time.Now()
		if err := hub.UpsertTargetCASRun(preSpec, preSpec.RunID, spec.Version); err != nil {
			t.Fatalf("seed prior AvailMissing in Hub: %v", err)
		}
		pin.Version = preSpec.Version

		const concurrentTitle = "New Copy Concurrent Title"
		unsub, fired := subscribeOnFinalize(hub, spec.TargetID, newInstID, func(cur *ai.TargetSpec) {
			if curSnap, ok := a.ai.mgr.SessionSnapshot(sess.ID); ok {
				copySnap := curSnap
				copySnap.Title = concurrentTitle
				copySnap.Messages = append([]ai.Message(nil), curSnap.Messages...)
				a.ai.mgr.PutSession(&copySnap)
				if err := a.ai.mgr.Store().Save(&copySnap); err != nil {
					t.Errorf("Store().Save(new-copy) failed: %v", err)
				}
			}
		})
		defer unsub()

		err := a.rebindLegacyWorktreeTargetWithPin(pin)
		if !errors.Is(err, ai.ErrSessionReplaced) {
			t.Fatalf("rebind with PutSession+Save(new-copy) during Phase 2 = %v; want ErrSessionReplaced", err)
		}
		if !fired.Load() {
			t.Fatal("expected Phase 2 Hub subscriber to fire")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.WorktreeInstanceID != "" || gotHub.WorktreeGitDir != oldGitDir || gotHub.Branch != branch || gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST roll back to prior unstamped binding; got %+v", gotHub)
		}
		if gotHub.Availability != ai.AvailMissing {
			t.Fatalf("Hub MUST revert untouched Availability back to prior AvailMissing; got %q", gotHub.Availability)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.BoundWorktreeGitDir != oldGitDir || gotMem.Title != concurrentTitle {
			t.Fatalf("memory session MUST revert uncommitted binding while preserving concurrent Title %q; ok=%v snap=%+v", concurrentTitle, ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.BoundWorktreeGitDir != oldGitDir || gotDisk.Title != concurrentTitle {
			t.Fatalf("disk session MUST strip uncommitted binding while preserving concurrent Title %q; err=%v loaded=%+v", concurrentTitle, err, gotDisk)
		}
	})

	t.Run("saved-old", func(t *testing.T) {
		a, hub, _, wtDir, oldGitDir, _, newInstID, branch, sess, spec, pin := setupR9RebindFixture(t, "r10-saved-old")
		oldSnap, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok {
			t.Fatal("missing initial session snapshot")
		}

		const concurrentTitle = "Saved Old Concurrent Title"
		unsub, fired := subscribeOnFinalize(hub, spec.TargetID, newInstID, func(cur *ai.TargetSpec) {
			staleOld := oldSnap
			staleOld.Title = concurrentTitle
			staleOld.Messages = append([]ai.Message(nil), oldSnap.Messages...)
			if err := a.ai.mgr.Store().Save(&staleOld); !errors.Is(err, ai.ErrSessionVersionConflict) {
				t.Errorf("stale Store().Save(oldSnap) = %v; want ErrSessionVersionConflict", err)
			}
			latest, loadErr := a.ai.mgr.Store().Load(wtDir, sess.ID)
			if loadErr != nil || latest == nil {
				t.Errorf("Store().Load(latest) failed: %v", loadErr)
				return
			}
			latest.BoundWorktreeInstanceID = ""
			latest.BoundWorktreeGitDir = oldGitDir
			latest.BoundWorktreeBranch = branch
			latest.Title = concurrentTitle
			a.ai.mgr.PutSession(latest)
			if err := a.ai.mgr.Store().Save(latest); err != nil {
				t.Errorf("Store().Save(saved-old) failed: %v", err)
			}
		})
		defer unsub()

		err := a.rebindLegacyWorktreeTargetWithPin(pin)
		if !errors.Is(err, ai.ErrSessionReplaced) {
			t.Fatalf("rebind with PutSession+Save(saved-old) during Phase 2 = %v; want ErrSessionReplaced", err)
		}
		if !fired.Load() {
			t.Fatal("expected Phase 2 Hub subscriber to fire")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.WorktreeInstanceID != "" || gotHub.WorktreeGitDir != oldGitDir || gotHub.Branch != branch || gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST revert to prior unstamped binding; got %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.BoundWorktreeGitDir != oldGitDir || gotMem.Title != concurrentTitle {
			t.Fatalf("memory session MUST stay unstamped and preserve newer Title %q; ok=%v snap=%+v", concurrentTitle, ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.BoundWorktreeGitDir != oldGitDir || gotDisk.Title != concurrentTitle {
			t.Fatalf("disk session MUST stay unstamped and preserve newer saved Title %q; err=%v loaded=%+v", concurrentTitle, err, gotDisk)
		}
	})

	t.Run("post-checkout", func(t *testing.T) {
		a, hub, _, wtDir, oldGitDir, _, newInstID, branch, sess, spec, pin := setupR9RebindFixture(t, "r10-post-checkout")

		unsub, fired := subscribeOnFinalize(hub, spec.TargetID, newInstID, func(cur *ai.TargetSpec) {
			mustRunGitInDir(t, wtDir, "checkout", "-b", "r10-post-checkout-drift")
		})
		defer unsub()

		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err == nil {
			t.Fatal("expected rebind to fail when worktree branch switched during Phase 2 Hub notification")
		}
		if !fired.Load() {
			t.Fatal("expected Phase 2 Hub subscriber to fire")
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.WorktreeInstanceID != "" || gotHub.WorktreeGitDir != oldGitDir || gotHub.Branch != branch || gotHub.PendingRebindTxID != "" {
			t.Fatalf("Hub MUST revert to prior unstamped binding after post-checkout drift; got %+v", gotHub)
		}
		gotMem, ok := a.ai.mgr.SessionSnapshot(sess.ID)
		if !ok || gotMem.BoundWorktreeInstanceID != "" || gotMem.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("memory session MUST revert to prior unstamped binding; ok=%v snap=%+v", ok, gotMem)
		}
		gotDisk, err := a.ai.mgr.Store().Load(wtDir, sess.ID)
		if err != nil || gotDisk == nil || gotDisk.BoundWorktreeInstanceID != "" || gotDisk.BoundWorktreeGitDir != oldGitDir {
			t.Fatalf("disk session MUST revert to prior unstamped binding; err=%v loaded=%+v", err, gotDisk)
		}
	})

	t.Run("raw-path-trailing-space-and-symlink-dotdot", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
		}
		base := t.TempDir()
		hostDir := filepath.Join(base, "host")
		trailingDir := filepath.Join(base, "host ")
		otherRoot := filepath.Join(base, "other")
		otherHost := filepath.Join(otherRoot, "host")
		otherSub := filepath.Join(otherRoot, "sub")
		for _, d := range []string{hostDir, trailingDir, otherHost, otherSub} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatalf("mkdir %q: %v", d, err)
			}
		}
		aliasLink := filepath.Join(base, "alias")
		if err := os.Symlink(otherSub, aliasLink); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		sep := string(filepath.Separator)
		dotdotPath := aliasLink + sep + ".." + sep + "host"
		dotdotMissing := aliasLink + sep + ".." + sep + "missing"
		hostMissing := filepath.Join(base, "missing")

		if got := nonEmptyWorktreePath(trailingDir); got != trailingDir {
			t.Fatalf("nonEmptyWorktreePath stripped trailing space: got %q, want %q", got, trailingDir)
		}
		if got := safeCleanWorktreePath(trailingDir); got != trailingDir {
			t.Fatalf("safeCleanWorktreePath stripped trailing space: got %q, want %q", got, trailingDir)
		}
		if sameWorktreeDir(trailingDir, hostDir) {
			t.Fatalf("sameWorktreeDir MUST distinguish trailing-space dir %q from %q", trailingDir, hostDir)
		}
		if sameWorktreeDir(dotdotPath, hostDir) {
			t.Fatalf("sameWorktreeDir MUST distinguish symlink-dotdot %q from %q", dotdotPath, hostDir)
		}
		if !sameWorktreeDir(dotdotPath, otherHost) {
			t.Fatalf("sameWorktreeDir MUST recognize symlink-dotdot %q as same dir as %q", dotdotPath, otherHost)
		}
		if sameWorktreeDir(dotdotMissing, hostMissing) {
			t.Fatalf("sameWorktreeDir MUST NOT lexically collapse nonexistent symlink-dotdot %q onto %q", dotdotMissing, hostMissing)
		}
		if cleaned := safeCleanWorktreePath(dotdotPath); sameWorktreeDir(cleaned, hostDir) || !sameWorktreeDir(cleaned, otherHost) {
			t.Fatalf("safeCleanWorktreePath collapsed symlink-dotdot to wrong dir: got %q", cleaned)
		}

		// End-to-end rebind on a real trailing-space linked worktree dir (".../host ").
		a, _ := newPlanATestApp(t)
		root := a.eng.RootDir()
		canonRoot := git.CanonicalPath(root)
		hub := a.appHub()
		baseSHA := initTempGitRepoAt(t, root)

		wtParent := t.TempDir()
		siblingHost := filepath.Join(wtParent, "host")
		if err := os.MkdirAll(siblingHost, 0o755); err != nil {
			t.Fatal(err)
		}
		rawTrailingWT := filepath.Join(wtParent, "host ")
		branch := "agent/r10-trailing-space"
		mustRunGitInDir(t, root, "worktree", "add", "-b", branch, rawTrailingWT, "HEAD")
		t.Cleanup(func() {
			_ = git.NewRepo(root).RemoveWorktree(context.Background(), rawTrailingWT, true)
		})
		wtGitDir, wtInstID, _, err := ai.StampWorktreeInstanceID(rawTrailingWT, root)
		if err != nil {
			t.Fatalf("StampWorktreeInstanceID(trailing space): %v", err)
		}

		oldGitDir := filepath.Join(canonRoot, ".git", "worktrees", "legacy-trailing-space")
		sess := ai.NewDraftSession(rawTrailingWT, "stub-r10", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
		sess.BoundIsWorktree = true
		sess.BoundRepoRoot = canonRoot
		sess.BoundWorkdir = rawTrailingWT
		sess.BoundWorktreeGitDir = oldGitDir
		sess.BoundWorktreeBranch = branch
		sess.BoundWorktreeInstanceID = ""
		sess.Messages = []ai.Message{{Role: "user", Text: "trailing space turn"}}

		spec := &ai.TargetSpec{
			TargetID:            ai.NewTargetID(),
			RunID:               ai.NewRunID(),
			Version:             1,
			SessionID:           sess.ID,
			RepoCanonicalID:     canonRoot,
			RepoName:            filepath.Base(canonRoot),
			Workdir:             rawTrailingWT,
			WorktreeGitDir:      oldGitDir,
			WorktreeInstanceID:  "",
			Title:               "Trailing Space Worktree",
			Location:            ai.LocationWorktree,
			Permission:          ai.PermRequireApproval,
			ExecState:           ai.ExecCompleted,
			Availability:        ai.AvailAvailable,
			LandState:           ai.LandNone,
			CleanupState:        ai.CleanupNone,
			Branch:              branch,
			OriginBaseCommitSHA: baseSHA,
			BaseCommitSHA:       baseSHA,
			HeadCommitSHA:       baseSHA,
			CreatedAt:           time.Now(),
			UpdatedAt:           time.Now(),
		}
		sess.TargetID = spec.TargetID
		a.ai.mgr.PutSession(sess)
		if err := a.ai.mgr.Store().Save(sess); err != nil {
			t.Fatalf("Store().Save: %v", err)
		}
		if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hub.RemoveTarget(spec.TargetID) })

		pin := worktreeRebindPin{
			TargetID:           spec.TargetID,
			RunID:              spec.RunID,
			SessionID:          sess.ID,
			Version:            spec.Version,
			HasVersionPin:      true,
			Workdir:            rawTrailingWT,
			RepoRoot:           canonRoot,
			ExpectedGitDir:     wtGitDir,
			ExpectedInstanceID: wtInstID,
			ExpectedBranch:     branch,
			HasBranchPin:       true,
			RequireInstancePin: true,
		}
		if err := a.rebindLegacyWorktreeTargetWithPin(pin); err != nil {
			t.Fatalf("rebind on trailing-space worktree failed: %v", err)
		}

		gotHub := hub.Target(spec.TargetID)
		if gotHub == nil || gotHub.WorktreeInstanceID != wtInstID || !sameWorktreeDir(gotHub.Workdir, rawTrailingWT) || sameWorktreeDir(gotHub.Workdir, siblingHost) {
			t.Fatalf("Hub MUST preserve trailing-space Workdir and stamp instance; got %+v", gotHub)
		}
		if !strings.HasSuffix(gotHub.Workdir, "host ") {
			t.Fatalf("Hub Workdir lost trailing space: got %q", gotHub.Workdir)
		}
		if okLaunch, reason := a.canLaunchManagedTargetWithPolicy(hub, gotHub, sess.ID, rawTrailingWT, true); !okLaunch {
			t.Fatalf("canLaunchManagedTargetWithPolicy MUST accept exact trailing-space worktree dir; reason=%q", reason)
		}
		if okLaunch, _ := a.canLaunchManagedTargetWithPolicy(hub, gotHub, sess.ID, siblingHost, true); okLaunch {
			t.Fatal("canLaunchManagedTargetWithPolicy MUST reject trimmed sibling host dir")
		}
	})
}

// R13 P0-1: Regression coverage for trailing-space directory paths ("project ")
// beside a trimmed sibling ("project") and a no-space symlink ("alias" -> "project ").
// Verifies:
//  1. Direct open of "project " keeps the trailing space in modal candidates,
//     TargetSpec, session binding, LiveWriteScheduler, and edits "project /value.txt"
//     without touching sibling "project/value.txt".
//  2. Opening "project " via a no-space symlink reserves, checks, launches,
//     completes/interrupts, and releases the exact scheduler slot with zero slot
//     leaks, allowing subsequent Live tasks to immediately acquire and run.
//  3. Review Tab verification (disk & temp-snapshot) and Engine test runners
//     execute against "project " (never trimmed sibling "project"), record
//     "project "'s real HEAD/BaseCommitSHA, fail closed on physical directory
//     identity mismatch, and never publish a green snapshot for a failing target.
func TestR13LivePathTrailingSpaceAndSymlinkSchedulerAndVerify(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
	}
	setupSiblingFixture := func(t *testing.T) (parent, sibling, actual, alias, siblingSHA, trueSHA string) {
		t.Helper()
		parent = t.TempDir()
		sibling = filepath.Join(parent, "project")
		actual = sibling + " "
		for _, dir := range []string{sibling, actual} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir %q: %v", dir, err)
			}
			mustRunGitInDir(t, dir, "init", "-q", "-b", "main")
			if err := os.WriteFile(filepath.Join(dir, "value.txt"), []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module local/r13fixture\n\ngo 1.24\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			code := "package fixture\nimport \"testing\"\nfunc TestSiblingPass(t *testing.T) {}\n"
			commitMsg := "sibling fixture"
			if dir == actual {
				code = "package fixture\nimport \"testing\"\nfunc TestActualFail(t *testing.T) { t.Fatal(\"actual trailing-space repo must fail\") }\n"
				commitMsg = "actual trailing-space fixture"
			}
			if err := os.WriteFile(filepath.Join(dir, "value_test.go"), []byte(code), 0o600); err != nil {
				t.Fatal(err)
			}
			mustRunGitInDir(t, dir, "add", ".")
			mustRunGitInDir(t, dir, "commit", "-qm", commitMsg)
		}
		siblingSHA = mustRunGitInDir(t, sibling, "rev-parse", "HEAD")
		trueSHA = mustRunGitInDir(t, actual, "rev-parse", "HEAD")
		if siblingSHA == trueSHA {
			t.Fatalf("expected distinct HEAD SHAs for sibling vs actual; both=%s", siblingSHA)
		}
		alias = filepath.Join(parent, "alias")
		if err := os.Symlink(actual, alias); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		return parent, sibling, actual, alias, siblingSHA, trueSHA
	}

	hookPostUI := func(t *testing.T, app *App) chan func() {
		t.Helper()
		q := make(chan func(), 128)
		app.setTestPostUIHook(func(fn func()) {
			if fn != nil {
				q <- fn
			}
		})
		t.Cleanup(func() { app.setTestPostUIHook(nil) })
		return q
	}

	pumpUntil := func(t *testing.T, q chan func(), cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			for drained := false; !drained; {
				select {
				case fn := <-q:
					fn()
				default:
					drained = true
				}
			}
			if cond() {
				return
			}
			select {
			case fn := <-q:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatal("timed out waiting for async UI condition")
	}

	registerEditBackend := func(t *testing.T, app *App, backendID, oldText, newText string, onFirstCall func(ctx context.Context)) {
		t.Helper()
		var calls atomic.Int32
		argsJSON := fmt.Sprintf(`{"path":"value.txt","old_text":%q,"new_text":%q,"save":true}`, oldText, newText)
		editChunk := fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"call_r13_edit","function":{"name":"editor_edit","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, argsJSON)
		mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				if onFirstCall != nil {
					onFirstCall(req.Context())
					if err := req.Context().Err(); err != nil {
						return nil, err
					}
				}
				return p0SSEResponse(editChunk), nil
			}
			return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
		})}
		app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
			Service:    app.eng,
			Broker:     app.ai.mgr.Broker(),
			HTTPClient: mockClient,
		})
		app.cfg.AI.DefaultBackend = backendID
	}

	readFileStr := func(t *testing.T, p string) string {
		t.Helper()
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %q: %v", p, err)
		}
		return string(raw)
	}

	for _, tc := range []struct {
		name              string
		hostKind          string // "plain", "space", "alias"
		expectSpaceEdited bool
		expectVerifyPass  bool
	}{
		{name: "plain-control", hostKind: "plain", expectSpaceEdited: false, expectVerifyPass: true},
		{name: "direct-trailing-space", hostKind: "space", expectSpaceEdited: true, expectVerifyPass: false},
		{name: "symlink-to-trailing-space", hostKind: "alias", expectSpaceEdited: true, expectVerifyPass: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, sibling, actual, alias, siblingSHA, trueSHA := setupSiblingFixture(t)
			host := actual
			if tc.hostKind == "plain" {
				host = sibling
			} else if tc.hostKind == "alias" {
				host = alias
			}

			hub := ai.NewHub(t.TempDir())
			t.Cleanup(ai.SetGlobalHubForTest(hub))
			app := r7FastGitTestApp(t, host)
			app.ai.delegationHub = hub
			q := hookPostUI(t, app)

			registerEditBackend(t, app, "r13-live-be-1-"+tc.name, "old", "updated", nil)
			app.openNewAgentTaskModal()
			selectedRepo := app.agents.newTaskRepo
			if tc.expectSpaceEdited {
				if !samePhysicalDir(selectedRepo, actual) || samePhysicalDir(selectedRepo, sibling) {
					t.Fatalf("modal default repo %q MUST resolve to actual trailing-space dir %q, not sibling %q", selectedRepo, actual, sibling)
				}
				repos := app.availableAgentRepos()
				foundActual := false
				for _, r := range repos {
					if samePhysicalDir(r, sibling) {
						t.Fatalf("availableAgentRepos unexpectedly included trimmed sibling %q: %v", sibling, repos)
					}
					if samePhysicalDir(r, actual) {
						foundActual = true
					}
				}
				if !foundActual {
					t.Fatalf("availableAgentRepos %v missing actual trailing-space dir %q", repos, actual)
				}
			}

			app.agents.newTaskLocation = ai.LocationLive
			app.agents.newTaskPerm = ai.PermAutomatic
			app.agents.newTaskPrompt = "update value.txt"
			app.submitNewAgentTask()

			items := hub.Targets()
			if len(items) != 1 {
				t.Fatalf("expected 1 Hub target, got %d (err=%q)", len(items), app.agents.newTaskErr)
			}
			id := items[0].TargetID
			pumpUntil(t, q, func() bool {
				cur := hub.Target(id)
				return cur != nil && cur.ExecState.IsTerminal() && lookupLiveRunHandle(id, cur.RunID) == nil && !app.ai.mgr.IsRunning(cur.SessionID)
			})
			spec := hub.Target(id)
			if spec.ExecState != ai.ExecCompleted {
				t.Fatalf("expected ExecCompleted for %s, got %s (spec=%+v)", tc.name, spec.ExecState, spec)
			}

			// Verify scheduler slot is completely released across all aliases.
			for _, probeDir := range []string{spec.Workdir, host, actual, alias, sibling} {
				if holder := hub.Scheduler().Holder(probeDir); holder != "" {
					t.Fatalf("terminal target %s leaked LiveWriteScheduler slot for %q: holder=%q", id, probeDir, holder)
				}
			}

			gotActual := readFileStr(t, filepath.Join(actual, "value.txt"))
			gotSibling := readFileStr(t, filepath.Join(sibling, "value.txt"))
			if tc.expectSpaceEdited {
				if gotActual != "updated\n" {
					t.Fatalf("expected trailing-space repo value.txt=%q, got %q", "updated\n", gotActual)
				}
				if gotSibling != "old\n" {
					t.Fatalf("sibling repo value.txt was corrupted: got %q, want %q", gotSibling, "old\n")
				}
				if !samePhysicalDir(spec.Workdir, actual) || !strings.HasSuffix(spec.Workdir, "project ") {
					t.Fatalf("TargetSpec.Workdir lost trailing space or physical identity: %q", spec.Workdir)
				}
			} else {
				if gotSibling != "updated\n" || gotActual != "old\n" {
					t.Fatalf("plain control mismatch: sibling=%q actual=%q", gotSibling, gotActual)
				}
			}

			// Subsequent Live task MUST immediately acquire the slot (never stuck behind a leaked holder) and run cleanly.
			registerEditBackend(t, app, "r13-live-be-2-"+tc.name, "updated", "second", nil)
			app.openNewAgentTaskModal()
			app.agents.newTaskLocation = ai.LocationLive
			app.agents.newTaskPerm = ai.PermAutomatic
			app.agents.newTaskPrompt = "second edit on value.txt"
			app.submitNewAgentTask()

			var secondID string
			for _, tgt := range hub.Targets() {
				if tgt != nil && tgt.TargetID != id {
					secondID = tgt.TargetID
				}
			}
			if secondID == "" {
				t.Fatalf("expected second Live target to be created (err=%q)", app.agents.newTaskErr)
			}
			if cur2 := hub.Target(secondID); cur2 == nil || cur2.ExecState == ai.ExecQueued {
				t.Fatalf("second Live target MUST acquire slot immediately instead of queuing behind leaked slot; got %+v", cur2)
			}
			pumpUntil(t, q, func() bool {
				cur := hub.Target(secondID)
				return cur != nil && cur.ExecState.IsTerminal() && lookupLiveRunHandle(secondID, cur.RunID) == nil && !app.ai.mgr.IsRunning(cur.SessionID)
			})
			spec2 := hub.Target(secondID)
			if spec2.ExecState != ai.ExecCompleted {
				t.Fatalf("second Live target expected ExecCompleted, got %s", spec2.ExecState)
			}
			if holder := hub.Scheduler().Holder(spec2.Workdir); holder != "" {
				t.Fatalf("second Live target leaked scheduler holder %q", holder)
			}
			if tc.expectSpaceEdited {
				if got := readFileStr(t, filepath.Join(actual, "value.txt")); got != "second\n" {
					t.Fatalf("second task expected actual value.txt=%q, got %q", "second\n", got)
				}
				if got := readFileStr(t, filepath.Join(sibling, "value.txt")); got != "old\n" {
					t.Fatalf("second task corrupted sibling value.txt: got %q", got)
				}
			} else {
				if got := readFileStr(t, filepath.Join(sibling, "value.txt")); got != "second\n" {
					t.Fatalf("second plain control expected sibling value.txt=%q, got %q", "second\n", got)
				}
			}

			// Review Tab verification MUST match direct gotools.RunTests on spec.Workdir.
			directRep, err := gotools.RunTests(context.Background(), spec.Workdir, gotools.TestRequest{Package: "./...", ModReadonly: true})
			if err != nil || directRep == nil {
				t.Fatalf("direct gotools.RunTests(%q) failed: rep=%+v err=%v", spec.Workdir, directRep, err)
			}
			if directRep.PassedVerificationGate() != tc.expectVerifyPass {
				t.Fatalf("direct gotools.RunTests PassedVerificationGate=%v, want %v", directRep.PassedVerificationGate(), tc.expectVerifyPass)
			}

			rt := &agentReviewTab{
				targetID: id,
				runID:    spec.RunID,
				workdir:  spec.Workdir,
				repoRoot: spec.RepoCanonicalID,
			}
			app.runAgentDiskVerifyAsync(rt, spec)
			pumpUntil(t, q, func() bool { return !rt.verifying })

			verified := hub.Target(id)
			if verified == nil {
				t.Fatal("target missing after disk verify")
			}
			if tc.expectVerifyPass {
				if verified.VerifyState != ai.VerifyPassed || !verified.HasValidVerifySnapshot(siblingSHA[:7]) {
					t.Fatalf("plain control disk verify failed: state=%s base=%q head=%q err=%q", verified.VerifyState, verified.BaseCommitSHA, verified.HeadCommitSHA, rt.actionErr)
				}
			} else {
				if verified.VerifyState != ai.VerifyFailed {
					t.Fatalf("trailing-space repo disk verify MUST fail, got VerifyState=%s (err=%q)", verified.VerifyState, rt.actionErr)
				}
				if verified.BaseCommitSHA != trueSHA[:7] || verified.HeadCommitSHA != trueSHA[:7] {
					t.Fatalf("trailing-space repo recorded wrong Git SHA: base=%q head=%q; want trueSHA=%q (siblingSHA=%q)",
						verified.BaseCommitSHA, verified.HeadCommitSHA, trueSHA[:7], siblingSHA[:7])
				}
				if verified.HasValidVerifySnapshot(verified.BaseCommitSHA) || verified.LastVerifySnapshot != nil {
					t.Fatalf("failing trailing-space repo MUST NOT publish valid green verify snapshot: %+v", verified.LastVerifySnapshot)
				}

				// Also verify temp-snapshot mode runs against "project " (never "project") and fails closed!
				doc, openErr := app.eng.GetOrOpenDocument("value.txt")
				if openErr != nil {
					t.Fatalf("open value.txt for temp snapshot check: %v", openErr)
				}
				doc.Buffer.Edit(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: "dirty-buffer\n"})
				rtSnap := &agentReviewTab{
					targetID: id,
					runID:    verified.RunID,
					workdir:  verified.Workdir,
					repoRoot: verified.RepoCanonicalID,
				}
				app.runAgentTempSnapshotVerifyAsync(rtSnap, verified)
				pumpUntil(t, q, func() bool { return !rtSnap.verifying })
				afterSnap := hub.Target(id)
				if afterSnap.VerifyState != ai.VerifyFailed || afterSnap.HasValidVerifySnapshot(afterSnap.BaseCommitSHA) || afterSnap.LastVerifySnapshot != nil {
					t.Fatalf("temp-snapshot verify on failing trailing-space repo MUST fail without green snapshot: state=%s snap=%+v err=%q",
						afterSnap.VerifyState, afterSnap.LastVerifySnapshot, rtSnap.actionErr)
				}
				if afterSnap.BaseCommitSHA != trueSHA[:7] || afterSnap.HeadCommitSHA != trueSHA[:7] {
					t.Fatalf("temp-snapshot verify recorded wrong SHA: base=%q head=%q want %q", afterSnap.BaseCommitSHA, afterSnap.HeadCommitSHA, trueSHA[:7])
				}
			}
		})
	}

	t.Run("symlink-interrupt-releases-slot-and-next-task-runs", func(t *testing.T) {
		_, sibling, actual, alias, _, _ := setupSiblingFixture(t)
		hub := ai.NewHub(t.TempDir())
		t.Cleanup(ai.SetGlobalHubForTest(hub))
		app := r7FastGitTestApp(t, alias)
		app.ai.delegationHub = hub
		q := hookPostUI(t, app)

		started := make(chan struct{})
		release := make(chan struct{})
		registerEditBackend(t, app, "r13-interrupt-be-1", "old", "should-not-write", func(ctx context.Context) {
			close(started)
			select {
			case <-ctx.Done():
			case <-release:
			}
		})

		app.openNewAgentTaskModal()
		app.agents.newTaskLocation = ai.LocationLive
		app.agents.newTaskPerm = ai.PermAutomatic
		app.agents.newTaskPrompt = "blocked live turn via symlink"
		app.submitNewAgentTask()

		items := hub.Targets()
		if len(items) != 1 {
			t.Fatalf("expected 1 target, got %d (err=%q)", len(items), app.agents.newTaskErr)
		}
		firstID := items[0].TargetID
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for first turn to enter backend")
		}
		if holder := hub.Scheduler().Holder(actual); holder != firstID {
			t.Fatalf("expected %s to hold slot for %q while running, got %q", firstID, actual, holder)
		}
		if holder := hub.Scheduler().Holder(alias); holder != firstID {
			t.Fatalf("expected %s to hold slot via symlink %q while running, got %q", firstID, alias, holder)
		}

		// Simulate window-close / drain interruption.
		releaseWindowLiveSchedulerWithMgr(hub, app.windowID(), app.ai.mgr)
		close(release)

		pumpUntil(t, q, func() bool {
			cur := hub.Target(firstID)
			return cur != nil && cur.ExecState.IsTerminal() && lookupLiveRunHandle(firstID, cur.RunID) == nil && !app.ai.mgr.IsRunning(cur.SessionID) && hub.Scheduler().Holder(actual) == ""
		})
		firstAfter := hub.Target(firstID)
		if firstAfter.ExecState != ai.ExecInterrupted {
			t.Fatalf("expected ExecInterrupted after window drain, got %s", firstAfter.ExecState)
		}
		if holder := hub.Scheduler().Holder(alias); holder != "" {
			t.Fatalf("interrupted symlink task leaked slot: holder=%q", holder)
		}

		// Subsequent Live task on "project " immediately acquires slot and runs cleanly!
		registerEditBackend(t, app, "r13-interrupt-be-2", "old", "recovered", nil)
		app.openNewAgentTaskModal()
		app.agents.newTaskLocation = ai.LocationLive
		app.agents.newTaskPerm = ai.PermAutomatic
		app.agents.newTaskPrompt = "follow-up live turn after interrupt"
		app.submitNewAgentTask()

		var nextID string
		for _, tgt := range hub.Targets() {
			if tgt != nil && tgt.TargetID != firstID {
				nextID = tgt.TargetID
			}
		}
		if nextID == "" {
			t.Fatalf("expected follow-up target after interrupt (err=%q)", app.agents.newTaskErr)
		}
		if cur := hub.Target(nextID); cur == nil || cur.ExecState == ai.ExecQueued {
			t.Fatalf("follow-up task MUST immediately acquire released slot, got %+v", cur)
		}
		pumpUntil(t, q, func() bool {
			cur := hub.Target(nextID)
			return cur != nil && cur.ExecState.IsTerminal() && lookupLiveRunHandle(nextID, cur.RunID) == nil && !app.ai.mgr.IsRunning(cur.SessionID)
		})
		if cur := hub.Target(nextID); cur.ExecState != ai.ExecCompleted {
			t.Fatalf("follow-up task expected ExecCompleted, got %s", cur.ExecState)
		}
		if got := readFileStr(t, filepath.Join(actual, "value.txt")); got != "recovered\n" {
			t.Fatalf("expected actual value.txt=%q, got %q", "recovered\n", got)
		}
		if got := readFileStr(t, filepath.Join(sibling, "value.txt")); got != "old\n" {
			t.Fatalf("sibling value.txt must stay %q, got %q", "old\n", got)
		}
		if holder := hub.Scheduler().Holder(actual); holder != "" {
			t.Fatalf("follow-up task leaked slot: holder=%q", holder)
		}
	})

	t.Run("scheduler-exact-slot-key-and-engine-runners-preserve-trailing-space", func(t *testing.T) {
		_, sibling, actual, alias, _, _ := setupSiblingFixture(t)

		// LiveWriteScheduler: sibling and trailing-space actual are distinct slots;
		// alias shares actual's slot and exact slotKey still releases even if alias is removed.
		sched := ai.NewLiveWriteScheduler()
		slotKey, granted, pos := sched.AcquireOrQueueEntryKey(alias, ai.LiveWriteEntry{TargetID: "t-space", RunID: "r-1"})
		if !granted || pos != 0 || !strings.HasSuffix(slotKey, "project ") {
			t.Fatalf("AcquireOrQueueEntryKey(alias) = (%q, %v, %d), want trailing-space slotKey granted", slotKey, granted, pos)
		}
		if g, p := sched.AcquireOrQueueEntry(sibling, ai.LiveWriteEntry{TargetID: "t-sib", RunID: "r-sib"}); !g || p != 0 {
			t.Fatalf("sibling must acquire independent slot, got (%v, %d)", g, p)
		}
		if !sched.IsActiveHolder(actual, "t-space", "r-1") || !sched.IsActiveHolder(alias, "t-space", "r-1") || !sched.IsActiveHolder(slotKey, "t-space", "r-1") {
			t.Fatal("IsActiveHolder must match actual, alias, and exact slotKey")
		}
		if sched.IsActiveHolder(sibling, "t-space", "r-1") {
			t.Fatal("sibling must not match trailing-space holder")
		}
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if _, ok := sched.CompleteRunAndTakeNext(slotKey, "t-space", "r-1"); ok {
			t.Fatal("expected empty queue on final release")
		}
		if sched.Holder(actual) != "" || sched.Holder(slotKey) != "" {
			t.Fatalf("expected slot released via exact slotKey after alias removal; holder=%q", sched.Holder(actual))
		}
		if sched.Holder(sibling) != "t-sib" {
			t.Fatalf("releasing trailing-space slot disturbed sibling holder: %q", sched.Holder(sibling))
		}

		// Engine test runners preserve trailing space (never fall back to passing sibling).
		eng, err := engine.New(actual, "test")
		if err != nil {
			t.Fatalf("engine.New(%q): %v", actual, err)
		}
		defer eng.Close()
		diskRep, diskErr := eng.RunTestsInRoot(context.Background(), actual, gotools.TestRequest{Package: "./...", ModReadonly: true})
		if diskErr != nil {
			t.Fatalf("RunTestsInRoot(%q) error: %v", actual, diskErr)
		}
		if diskRep == nil || diskRep.PassedVerificationGate() || !diskRep.HasFailure() {
			t.Fatalf("Engine.RunTestsInRoot(%q) MUST fail (not run sibling); rep=%+v", actual, diskRep)
		}
		snapRep, snapErr := eng.RunTestsWithTempSnapshot(context.Background(), actual, gotools.TestRequest{Package: "./...", ModReadonly: true})
		if snapErr != nil {
			t.Fatalf("RunTestsWithTempSnapshot(%q) error: %v", actual, snapErr)
		}
		if snapRep == nil || snapRep.PassedVerificationGate() || !snapRep.HasFailure() {
			t.Fatalf("Engine.RunTestsWithTempSnapshot(%q) MUST fail (not run sibling); rep=%+v", actual, snapRep)
		}
	})

	t.Run("verify-fails-closed-when-target-physical-dir-swapped", func(t *testing.T) {
		_, sibling, actual, _, siblingSHA, _ := setupSiblingFixture(t)
		hub := ai.NewHub(t.TempDir())
		t.Cleanup(ai.SetGlobalHubForTest(hub))
		app := r7FastGitTestApp(t, sibling)
		app.ai.delegationHub = hub
		q := hookPostUI(t, app)

		spec := &ai.TargetSpec{
			TargetID:            ai.NewTargetID(),
			RunID:               ai.NewRunID(),
			Version:             1,
			RepoCanonicalID:     git.CanonicalPath(sibling),
			RepoName:            filepath.Base(sibling),
			Workdir:             git.CanonicalPath(sibling),
			Branch:              "main",
			OriginBaseCommitSHA: siblingSHA[:7],
			BaseCommitSHA:       siblingSHA[:7],
			HeadCommitSHA:       siblingSHA[:7],
			Title:               "Swap Identity Test",
			Location:            ai.LocationLive,
			Permission:          ai.PermAutomatic,
			ExecState:           ai.ExecCompleted,
			Availability:        ai.AvailAvailable,
			LandState:           ai.LandNone,
			CleanupState:        ai.CleanupNone,
			VerifyCmd:           "go test ./...",
			VerifyState:         ai.VerifyUnverified,
			CreatedAt:           time.Now(),
			UpdatedAt:           time.Now(),
		}
		if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
			t.Fatal(err)
		}

		// When the target enters VerifyVerifying, mutate Hub TargetSpec.Workdir to point
		// at a different physical directory (actual) before publication completes.
		var swapped atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(spec.TargetID)
			if cur == nil || cur.VerifyState != ai.VerifyVerifying {
				return
			}
			if !swapped.CompareAndSwap(false, true) {
				return
			}
			mut := cur.Clone()
			mut.Workdir = git.CanonicalPath(actual)
			mut.Version = cur.Version + 1
			mut.UpdatedAt = time.Now()
			_ = hub.UpsertTargetCASRun(mut, cur.RunID, cur.Version)
		})
		defer unsub()

		rt := &agentReviewTab{
			targetID: spec.TargetID,
			runID:    spec.RunID,
			workdir:  spec.Workdir,
			repoRoot: spec.RepoCanonicalID,
		}
		app.runAgentDiskVerifyAsync(rt, spec)
		pumpUntil(t, q, func() bool { return !rt.verifying })

		after := hub.Target(spec.TargetID)
		if after == nil {
			t.Fatal("target missing after swap test")
		}
		if after.VerifyState == ai.VerifyPassed || after.LastVerifySnapshot != nil || after.HasValidVerifySnapshot(after.BaseCommitSHA) {
			t.Fatalf("verification MUST fail closed when target physical directory identity changed; got state=%s snap=%+v err=%q",
				after.VerifyState, after.LastVerifySnapshot, rt.actionErr)
		}
	})
}

// TestR14LiveWriteSchedulerExactSlotReleaseWithBusyPeer verifies P1-4:
//  1. When slot X (held by "one", queued "two") and busy peer slot Y (held by
//     "peer") coexist, and directory X is moved away and replaced by a symlink
//     pointing to Y, CompleteRunAndTakeNext / IsActiveHolder / CancelQueued /
//     HolderEntry using the exact acquired slot key X operate strictly on slot X
//     without leaking X or disturbing busy peer Y.
//  2. When a queued Live entry wakes after its directory was swapped or
//     retargeted, dispatchWokenLiveWriteEntry / startWokenLiveWriteEntry fails
//     closed (ExecInterrupted, zero backend calls) and releases slot X cleanly.
func TestR14LiveWriteSchedulerExactSlotReleaseWithBusyPeer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
	}
	t.Run("retarget-with-busy-peer-and-exact-key", func(t *testing.T) {
		base := t.TempDir()
		x := filepath.Join(base, "work ")
		y := filepath.Join(base, "work")
		link := filepath.Join(base, "link")
		for _, d := range []string{x, y} {
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(x, link); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}

		sched := ai.NewLiveWriteScheduler()
		kX, held, pos := sched.AcquireOrQueueEntryKey(link, ai.LiveWriteEntry{TargetID: "one", RunID: "r1"})
		if !held || pos != 0 || kX != git.CanonicalPath(x) {
			t.Fatalf("AcquireOrQueueEntryKey(link) = (%q, %v, %d), want (%q, true, 0)", kX, held, pos, git.CanonicalPath(x))
		}
		if k2, g2, p2 := sched.AcquireOrQueueEntryKey(x, ai.LiveWriteEntry{TargetID: "two", RunID: "r2"}); g2 || p2 != 1 || k2 != kX {
			t.Fatalf("queue two = (%q, %v, %d), want (%q, false, 1)", k2, g2, p2, kX)
		}
		kY, gPeer, _ := sched.AcquireOrQueueEntryKey(y, ai.LiveWriteEntry{TargetID: "peer", RunID: "r3"})
		if !gPeer || kY != git.CanonicalPath(y) {
			t.Fatalf("acquire peer on y = (%q, %v), want (%q, true)", kY, gPeer, git.CanonicalPath(y))
		}

		// Sanity: IsActiveHolder must distinguish X vs Y.
		if !sched.IsActiveHolder(kX, "one", "r1") || sched.IsActiveHolder(kY, "one", "r1") {
			t.Fatal("IsActiveHolder must match X and reject Y for one/r1")
		}

		// Move X away and replace X with a symlink pointing to busy peer Y!
		movedX := x + ".moved"
		if err := os.Rename(x, movedX); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(y, x); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := os.Lstat(movedX); err == nil {
				_ = os.Remove(x)
				_ = os.Rename(movedX, x)
			}
		})

		// Literal slot key kX must still identify slot X ("one"), NOT Y ("peer").
		if !sched.IsActiveHolder(kX, "one", "r1") {
			t.Fatal("IsActiveHolder(kX, one, r1) MUST remain true after X is symlinked to busy Y")
		}
		if got := sched.Holder(kX); got != "one" {
			t.Fatalf("Holder(kX) = %q, want one (must not resolve to busy peer Y)", got)
		}
		if got := sched.Holder(kY); got != "peer" {
			t.Fatalf("Holder(kY) = %q, want peer", got)
		}

		// Releasing "one" via acquired slot key kX must promote "two" on X
		// without touching busy peer Y!
		next, woke := sched.CompleteRunAndTakeNext(kX, "one", "r1")
		if !woke || next == nil || next.TargetID != "two" || next.RunID != "r2" || next.SlotKey != kX {
			t.Fatalf("CompleteRunAndTakeNext(kX, one, r1) = (%+v, %v), want two/r2 with SlotKey=%q", next, woke, kX)
		}
		if sched.Holder(kY) != "peer" {
			t.Fatalf("peer on Y was disturbed: holder=%q", sched.Holder(kY))
		}

		// Final release of "two" clears slot X completely while Y remains held by "peer".
		if next2, woke2 := sched.CompleteRunAndTakeNext(kX, "two", "r2"); woke2 || next2 != nil {
			t.Fatalf("final release of two = (%+v, %v), want (nil, false)", next2, woke2)
		}

		// Restore X and verify X is completely idle while Y still belongs to "peer".
		if err := os.Remove(x); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(movedX, x); err != nil {
			t.Fatal(err)
		}
		if got := sched.Holder(x); got != "" {
			t.Fatalf("slot X leaked after release: holder=%q", got)
		}
		if got := sched.Holder(y); got != "peer" {
			t.Fatalf("slot Y peer disturbed after X restore: holder=%q", got)
		}
	})

	t.Run("retarget-cancel-queued-and-woken-entry-fails-closed-on-physical-drift", func(t *testing.T) {
		base := t.TempDir()
		x := filepath.Join(base, "live ")
		y := filepath.Join(base, "live")
		for _, d := range []string{x, y} {
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			initTempGitRepoAt(t, d)
		}

		hub := ai.NewHub(t.TempDir())
		t.Cleanup(ai.SetGlobalHubForTest(hub))
		app := r7FastGitTestApp(t, x)
		app.ai.delegationHub = hub

		var wokenBackendCalls atomic.Int32
		mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			wokenBackendCalls.Add(1)
			return p0SSEResponse(`{"choices":[{"delta":{"content":"should-not-run"},"finish_reason":"stop"}]}`), nil
		})}
		app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "r14-woken-stub", BaseURL: "http://example.invalid", Model: "test"},
			Service:    app.eng,
			Broker:     app.ai.mgr.Broker(),
			HTTPClient: mockClient,
		})
		app.cfg.AI.DefaultBackend = "r14-woken-stub"

		// Acquire busy peer on Y and active holder "holder-1" on X.
		sched := hub.Scheduler()
		kX, granted, _ := sched.AcquireOrQueueEntryKey(x, ai.LiveWriteEntry{
			TargetID: "holder-1", RunID: "run-h1", OwnerWindowID: app.windowID(),
		})
		if !granted {
			t.Fatal("expected holder-1 to acquire X")
		}
		if _, gPeer, _ := sched.AcquireOrQueueEntryKey(y, ai.LiveWriteEntry{
			TargetID: "peer-y", RunID: "run-py", OwnerWindowID: "other-win",
		}); !gPeer {
			t.Fatal("expected peer-y to acquire Y")
		}

		// Queue two real Live tasks via submitNewAgentTask so queue-time physical
		// dir identity is captured for both.
		app.openNewAgentTaskModal()
		app.agents.newTaskLocation = ai.LocationLive
		app.agents.newTaskPerm = ai.PermAutomatic
		app.agents.newTaskPrompt = "queued task 1"
		app.submitNewAgentTask()

		app.openNewAgentTaskModal()
		app.agents.newTaskLocation = ai.LocationLive
		app.agents.newTaskPerm = ai.PermAutomatic
		app.agents.newTaskPrompt = "queued task 2"
		app.submitNewAgentTask()

		targets := hub.Targets()
		if len(targets) != 2 {
			t.Fatalf("expected 2 queued targets, got %d (err=%q)", len(targets), app.agents.newTaskErr)
		}
		var q1, q2 *ai.TargetSpec
		for _, sp := range targets {
			if strings.Contains(sp.Title, "queued task 1") {
				q1 = sp
			} else {
				q2 = sp
			}
		}
		if q1 == nil || q2 == nil {
			t.Fatalf("could not identify q1/q2 in %+v", targets)
		}

		// Replace X with symlink to busy Y!
		movedX := x + ".saved"
		if err := os.Rename(x, movedX); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(y, x); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := os.Lstat(movedX); err == nil {
				_ = os.Remove(x)
				_ = os.Rename(movedX, x)
			}
		})

		// CancelQueued on q2 via acquired key kX MUST remove q2 without touching Y!
		if !sched.CancelQueued(kX, q2.TargetID) {
			t.Fatal("CancelQueued(kX, q2) MUST succeed even when X is symlinked to busy Y")
		}
		if sched.Holder(y) != "peer-y" {
			t.Fatalf("CancelQueued disturbed peer-y on Y: holder=%q", sched.Holder(y))
		}

		// Complete holder-1 -> wakes q1 on kX -> dispatchWokenLiveWriteEntry MUST
		// detect physical directory drift, mark q1 ExecInterrupted, make ZERO
		// backend calls, and release slot kX cleanly while leaving peer-y intact!
		next, ok := sched.CompleteRunAndTakeNext(kX, "holder-1", "run-h1")
		if !ok || next == nil || next.TargetID != q1.TargetID {
			t.Fatalf("expected q1 woken, got (%+v, %v)", next, ok)
		}
		dispatchWokenLiveWriteEntry(hub, app, kX, next)

		if wokenBackendCalls.Load() != 0 {
			t.Fatalf("woken Live entry MUST NOT call backend after physical dir drift; calls=%d", wokenBackendCalls.Load())
		}
		if cur := hub.Target(q1.TargetID); cur == nil || cur.ExecState != ai.ExecInterrupted {
			t.Fatalf("expected woken q1 ExecInterrupted on physical drift, got %+v", cur)
		}

		// Restore X and confirm slot X is idle and Y still belongs to peer-y.
		if err := os.Remove(x); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(movedX, x); err != nil {
			t.Fatal(err)
		}
		if got := sched.Holder(x); got != "" {
			t.Fatalf("expected slot X released after woken drift abort, got holder=%q", got)
		}
		if got := sched.Holder(y); got != "peer-y" {
			t.Fatalf("expected peer-y undisturbed on Y, got holder=%q", got)
		}
	})
}

// TestR14LivePhysicalDirIdentityCaptureVerifyAndInterrupt verifies P0-2:
//  1. captureLivePhysicalDirIdentity + bindLivePhysicalDirIdentity +
//     verifyLiveTargetPhysicalIdentity fail closed both when the canonical
//     directory "live " is swapped in-place with sibling repo "live" AND when
//     an entry alias symlink is repointed to another repo.
//  2. interruptLiveTargetOnPhysicalDrift cancels the active handle, marks the
//     Hub target ExecInterrupted, and releases the exact acquired slotKey
//     without touching a busy peer slot.
//  3. End-to-end Live task execution via submitNewAgentTask detects mid-run
//     in-place directory swap and busy-symlink replacement, never reports
//     ExecCompleted or writes replacement repo metadata, and always releases
//     the exact acquired slot key.
func TestR14LivePhysicalDirIdentityCaptureVerifyAndInterrupt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
	}
	t.Run("in-place-swap-and-alias-retarget-helpers", func(t *testing.T) {
		base := t.TempDir()
		x := filepath.Join(base, "live ")
		y := filepath.Join(base, "live")
		alias := filepath.Join(base, "entry")
		for _, d := range []string{x, y} {
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			initTempGitRepoAt(t, d)
		}
		if err := os.Symlink(x, alias); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}

		hub := ai.NewHub(t.TempDir())
		t.Cleanup(ai.SetGlobalHubForTest(hub))
		app := r7FastGitTestApp(t, x)
		app.ai.delegationHub = hub

		// Case 1: in-place directory swap ("live " -> saved, "live" -> "live ").
		tid1 := ai.NewTargetID()
		rid1 := ai.NewRunID()
		sid1 := ai.NewSessionID()
		slotKey, granted, _ := hub.Scheduler().AcquireOrQueueEntryKey(x, ai.LiveWriteEntry{
			TargetID: tid1, RunID: rid1, SessionID: sid1, OwnerWindowID: app.windowID(),
		})
		if !granted {
			t.Fatal("expected slot grant for tid1")
		}
		if err := hub.UpsertTargetCASRun(&ai.TargetSpec{
			TargetID: tid1, RunID: rid1, Version: 1, SessionID: sid1,
			RepoCanonicalID: slotKey, Workdir: slotKey, Location: ai.LocationLive,
			Permission: ai.PermAutomatic, ExecState: ai.ExecRunning, Availability: ai.AvailAvailable,
		}, "", 0); err != nil {
			t.Fatal(err)
		}
		physSwap := app.captureLivePhysicalDirIdentity(x, x)
		handle1 := reserveLiveRunHandle(slotKey, tid1, rid1, app.windowID(), app.ai.mgr, sid1, nil)
		app.bindLivePhysicalDirIdentity(sid1, tid1, rid1, physSwap)

		if err := app.verifyLiveTargetPhysicalIdentity(sid1); err != nil {
			t.Fatalf("expected healthy identity before swap, got: %v", err)
		}

		savedX := x + ".saved"
		if err := os.Rename(x, savedX); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(y, x); err != nil {
			t.Fatal(err)
		}
		if err := app.verifyLiveTargetPhysicalIdentity(sid1); err == nil {
			t.Fatal("verifyLiveTargetPhysicalIdentity MUST fail closed after in-place directory swap")
		}
		app.interruptLiveTargetOnPhysicalDrift(sid1, "directory swapped in-place")
		if lookupLiveRunHandle(tid1, rid1) != nil {
			t.Fatal("expected liveRunHandle cleaned up after pre-launch drift interrupt")
		}
		if cur := hub.Target(tid1); cur == nil || cur.ExecState != ai.ExecInterrupted {
			t.Fatalf("expected tid1 ExecInterrupted, got %+v", cur)
		}
		if got := hub.Scheduler().Holder(slotKey); got != "" {
			t.Fatalf("expected slotKey released after interrupt, got holder=%q", got)
		}
		_ = handle1

		// Restore directories for Case 2.
		if err := os.Rename(x, y); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(savedX, x); err != nil {
			t.Fatal(err)
		}

		// Case 2: entry alias symlink repointed (alias -> Y while X stays untouched, Y held by peer).
		tid2 := ai.NewTargetID()
		rid2 := ai.NewRunID()
		sid2 := ai.NewSessionID()
		k2, g2, _ := hub.Scheduler().AcquireOrQueueEntryKey(alias, ai.LiveWriteEntry{
			TargetID: tid2, RunID: rid2, SessionID: sid2, OwnerWindowID: app.windowID(),
		})
		if !g2 || k2 != slotKey {
			t.Fatalf("AcquireOrQueueEntryKey(alias) = (%q, %v), want (%q, true)", k2, g2, slotKey)
		}
		if _, gPeer, _ := hub.Scheduler().AcquireOrQueueEntryKey(y, ai.LiveWriteEntry{
			TargetID: "peer-y", RunID: "run-peer-y",
		}); !gPeer {
			t.Fatal("expected peer-y to hold Y")
		}
		if err := hub.UpsertTargetCASRun(&ai.TargetSpec{
			TargetID: tid2, RunID: rid2, Version: 1, SessionID: sid2,
			RepoCanonicalID: slotKey, Workdir: slotKey, Location: ai.LocationLive,
			Permission: ai.PermAutomatic, ExecState: ai.ExecRunning, Availability: ai.AvailAvailable,
		}, "", 0); err != nil {
			t.Fatal(err)
		}
		physAlias := app.captureLivePhysicalDirIdentity(alias, alias)
		_ = reserveLiveRunHandle(k2, tid2, rid2, app.windowID(), app.ai.mgr, sid2, nil)
		app.bindLivePhysicalDirIdentity(sid2, tid2, rid2, physAlias)
		if err := app.verifyLiveTargetPhysicalIdentity(sid2); err != nil {
			t.Fatalf("expected healthy alias identity before repoint, got: %v", err)
		}

		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(y, alias); err != nil {
			t.Fatal(err)
		}
		if err := app.verifyLiveTargetPhysicalIdentity(sid2); err == nil {
			t.Fatal("verifyLiveTargetPhysicalIdentity MUST fail closed when entry alias symlink is repointed")
		}
		app.interruptLiveTargetOnPhysicalDrift(sid2, "alias symlink repointed")
		if cur := hub.Target(tid2); cur == nil || cur.ExecState != ai.ExecInterrupted {
			t.Fatalf("expected tid2 ExecInterrupted after alias repoint, got %+v", cur)
		}
		if got := hub.Scheduler().Holder(k2); got != "" {
			t.Fatalf("expected k2 released after alias repoint interrupt, got holder=%q", got)
		}
		if got := hub.Scheduler().Holder(y); got != "peer-y" {
			t.Fatalf("expected peer-y on Y untouched, got holder=%q", got)
		}
	})

	for _, variant := range []string{"swap", "busy-symlink"} {
		t.Run("mid-run-"+variant, func(t *testing.T) {
			base := t.TempDir()
			x := filepath.Join(base, "live ")
			y := filepath.Join(base, "live")
			for _, d := range []string{x, y} {
				if err := os.Mkdir(d, 0o700); err != nil {
					t.Fatal(err)
				}
				mustRunGitInDir(t, d, "init", "-q", "-b", "main")
				if err := os.WriteFile(filepath.Join(d, "marker.txt"), []byte(filepath.Base(d)+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				mustRunGitInDir(t, d, "add", ".")
				mustRunGitInDir(t, d, "commit", "-qm", "init "+filepath.Base(d))
			}
			origXSHA := gitShortSHA(mustRunGitInDir(t, x, "rev-parse", "HEAD"))
			ySHA := gitShortSHA(mustRunGitInDir(t, y, "rev-parse", "HEAD"))
			if origXSHA == ySHA {
				t.Fatalf("expected distinct HEAD SHAs, both=%s", origXSHA)
			}

			hub := ai.NewHub(t.TempDir())
			t.Cleanup(ai.SetGlobalHubForTest(hub))
			app := r7FastGitTestApp(t, x)
			app.ai.delegationHub = hub
			q := make(chan func(), 64)
			app.setTestPostUIHook(func(fn func()) {
				if fn != nil {
					q <- fn
				}
			})
			t.Cleanup(func() { app.setTestPostUIHook(nil) })

			entered := make(chan struct{})
			release := make(chan struct{})
			var reqs atomic.Int32
			mockClient := &http.Client{Transport: r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if reqs.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})}
			app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: "r14-midrun-stub", BaseURL: "http://example.invalid", Model: "test"},
				Service:    app.eng,
				Broker:     app.ai.mgr.Broker(),
				HTTPClient: mockClient,
			})
			app.cfg.AI.DefaultBackend = "r14-midrun-stub"

			app.openNewAgentTaskModal()
			app.agents.newTaskLocation = ai.LocationLive
			app.agents.newTaskPerm = ai.PermAutomatic
			app.agents.newTaskPrompt = "check mid-run physical swap"
			app.submitNewAgentTask()

			items := hub.Targets()
			if len(items) != 1 {
				t.Fatalf("expected 1 target, got %d (err=%q)", len(items), app.agents.newTaskErr)
			}
			targetID := items[0].TargetID
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("timed out waiting for model request")
			}

			if variant == "busy-symlink" {
				if _, gPeer, _ := hub.Scheduler().AcquireOrQueueEntryKey(y, ai.LiveWriteEntry{TargetID: "peer", RunID: "peer-run"}); !gPeer {
					close(release)
					t.Fatal("expected peer to acquire Y")
				}
			}

			savedX := x + ".saved"
			if err := os.Rename(x, savedX); err != nil {
				close(release)
				t.Fatal(err)
			}
			if variant == "busy-symlink" {
				if err := os.Symlink(y, x); err != nil {
					close(release)
					t.Fatal(err)
				}
			} else {
				if err := os.Rename(y, x); err != nil {
					close(release)
					t.Fatal(err)
				}
			}
			close(release)

			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				for drained := false; !drained; {
					select {
					case fn := <-q:
						fn()
					default:
						drained = true
					}
				}
				cur := hub.Target(targetID)
				if cur != nil && cur.ExecState.IsTerminal() && lookupLiveRunHandle(targetID, cur.RunID) == nil && !app.ai.mgr.IsRunning(cur.SessionID) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}

			// Restore directories before assertions.
			if variant == "busy-symlink" {
				_ = os.Remove(x)
				_ = os.Rename(savedX, x)
			} else {
				_ = os.Rename(x, y)
				_ = os.Rename(savedX, x)
			}

			after := hub.Target(targetID)
			if after == nil {
				t.Fatal("target missing")
			}
			if after.ExecState != ai.ExecInterrupted {
				t.Fatalf("mid-run %s MUST end in ExecInterrupted (never ExecCompleted); got %s", variant, after.ExecState)
			}
			if after.HeadCommitSHA == ySHA {
				t.Fatalf("mid-run %s MUST NOT record replacement repo HEAD (%s) on original target", variant, ySHA)
			}
			if got := hub.Scheduler().Holder(x); got != "" {
				t.Fatalf("mid-run %s leaked slot X: holder=%q", variant, got)
			}
			if variant == "busy-symlink" && hub.Scheduler().Holder(y) != "peer" {
				t.Fatalf("mid-run busy-symlink disturbed peer on Y: holder=%q", hub.Scheduler().Holder(y))
			}
		})
	}
}

// TestR14EngineAndWorkflowPostTestPhysicalDirVerification verifies P1-5:
// Engine.RunTestsInRoot, Engine.RunTestsWithTempSnapshot, and workflow.RunChecks
// (both Engine-backed and direct WorktreeDir/gotools branches) all re-verify
// physical directory identity AFTER tests complete and fail closed when the
// entry symlink is repointed or the directory is replaced in-place mid-test.
func TestR14EngineAndWorkflowPostTestPhysicalDirVerification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
	}
	setupGateRepos := func(t *testing.T) (x, y, alias, ready, finish string) {
		t.Helper()
		base := t.TempDir()
		x = filepath.Join(base, "one ")
		y = filepath.Join(base, "one")
		alias = filepath.Join(base, "open")
		ready = filepath.Join(base, "ready")
		finish = filepath.Join(base, "finish")
		for _, wd := range []string{x, y} {
			if err := os.Mkdir(wd, 0o700); err != nil {
				t.Fatal(err)
			}
			mustRunGitInDir(t, wd, "init", "-q", "-b", "main")
			if err := os.WriteFile(filepath.Join(wd, "go.mod"), []byte("module test.local/r14verify\n\ngo 1.24\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			code := fmt.Sprintf("package sample\nimport(\"os\";\"testing\";\"time\")\nfunc TestGate(t *testing.T){_ = os.WriteFile(%q,[]byte(\"ready\"),0o600); stop:=time.Now().Add(15*time.Second); for time.Now().Before(stop){ if _,e:=os.Stat(%q); e==nil { return }; time.Sleep(2*time.Millisecond) }; t.Fatal(\"fixture timed out\")}\n", ready, finish)
			if wd == y {
				code = "package sample\nimport \"testing\"\nfunc TestPeer(t *testing.T){ t.Fatal(\"wrong dir\") }\n"
			}
			if err := os.WriteFile(filepath.Join(wd, "main_test.go"), []byte(code), 0o600); err != nil {
				t.Fatal(err)
			}
			mustRunGitInDir(t, wd, "add", ".")
			mustRunGitInDir(t, wd, "commit", "-qm", "init test")
		}
		if err := os.Symlink(x, alias); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		return x, y, alias, ready, finish
	}

	waitReady := func(t *testing.T, ready string) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(ready); err == nil {
				return
			}
			time.Sleep(3 * time.Millisecond)
		}
		t.Fatal("timed out waiting for TestGate ready signal")
	}

	repointAlias := func(t *testing.T, alias, target string) {
		t.Helper()
		if err := os.Rename(alias, alias+".before"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, alias); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name       string
		mode       string // "engine-disk", "engine-snapshot", "workflow-engine", "workflow-direct"
		mutate     string // "stable", "retarget", "swap"
		expectPass bool
	}{
		{name: "engine-disk-stable", mode: "engine-disk", mutate: "stable", expectPass: true},
		{name: "engine-disk-retarget", mode: "engine-disk", mutate: "retarget", expectPass: false},
		{name: "engine-disk-inplace-swap", mode: "engine-disk", mutate: "swap", expectPass: false},
		{name: "engine-snapshot-stable", mode: "engine-snapshot", mutate: "stable", expectPass: true},
		{name: "engine-snapshot-retarget", mode: "engine-snapshot", mutate: "retarget", expectPass: false},
		{name: "workflow-engine-stable", mode: "workflow-engine", mutate: "stable", expectPass: true},
		{name: "workflow-engine-retarget", mode: "workflow-engine", mutate: "retarget", expectPass: false},
		{name: "workflow-direct-retarget", mode: "workflow-direct", mutate: "retarget", expectPass: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x, y, alias, ready, finish := setupGateRepos(t)
			root := alias
			if tc.mutate == "swap" {
				root = x
			}
			eng, err := engine.New(root, "headless")
			if err != nil {
				t.Fatalf("engine.New(%q): %v", root, err)
			}
			defer eng.Close()

			type runOutcome struct {
				passed     bool
				incomplete bool
				err        error
			}
			outCh := make(chan runOutcome, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			go func() {
				switch tc.mode {
				case "engine-disk":
					rep, e := eng.RunTestsInRoot(ctx, root, gotools.TestRequest{Package: "./...", ModReadonly: true})
					outCh <- runOutcome{passed: e == nil && rep != nil && rep.PassedVerificationGate(), incomplete: rep != nil && rep.SnapshotIncomplete, err: e}
				case "engine-snapshot":
					rep, e := eng.RunTestsWithTempSnapshot(ctx, root, gotools.TestRequest{Package: "./...", ModReadonly: true})
					outCh <- runOutcome{passed: e == nil && rep != nil && rep.PassedVerificationGate(), incomplete: rep != nil && rep.SnapshotIncomplete, err: e}
				case "workflow-engine":
					res, e := workflow.RunChecks(ctx, eng, workflow.CheckRequest{Package: "./...", RunTests: true})
					outCh <- runOutcome{passed: e == nil && res.OK, incomplete: res.SnapshotIncomplete, err: e}
				case "workflow-direct":
					res, e := workflow.RunChecks(ctx, nil, workflow.CheckRequest{Package: "./...", RunTests: true, WorktreeDir: root})
					outCh <- runOutcome{passed: e == nil && res.OK, incomplete: res.SnapshotIncomplete, err: e}
				}
			}()

			waitReady(t, ready)
			switch tc.mutate {
			case "retarget":
				repointAlias(t, alias, y)
			case "swap":
				if err := os.Rename(x, x+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(y, x); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(finish, []byte("done"), 0o600); err != nil {
				t.Fatal(err)
			}

			out := <-outCh
			if out.passed != tc.expectPass {
				t.Fatalf("%s: passed=%v (incomplete=%v err=%v), want %v", tc.name, out.passed, out.incomplete, out.err, tc.expectPass)
			}
			if !tc.expectPass && !out.incomplete && out.err == nil {
				t.Fatalf("%s: expected SnapshotIncomplete=true or error on physical dir drift", tc.name)
			}
			if !tc.expectPass && (tc.mode == "engine-disk" || tc.mode == "engine-snapshot") {
				if cached := eng.LastTestReport(); cached != nil && cached.PassedVerificationGate() {
					t.Fatalf("%s: eng.LastTestReport() must not cache an invalidated passing report", tc.name)
				}
			}
		})
	}
}

// TestR15PluginLiveWorkflowPhysicalDirIdentityEnforced verifies R15 P0-2 (UI):
// current-branch plugin workflows keep scheduler SessionID empty for window-close
// chat isolation while binding physical directory identity to the active
// (mgr, sessionID) turn context so pre-write and post-approval hooks block
// writes/renames to replacement repos on swap, symlink, approval-swap, and
// fresh-swap, interrupting cleanly and releasing the exact scheduler slot.
func TestR15PluginLiveWorkflowPhysicalDirIdentityEnforced(t *testing.T) {
	for _, kind := range []string{"stable", "swap", "symlink", "approval-stable", "approval-swap", "fresh-swap"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			liveDir, peerDir := filepath.Join(base, "live"), filepath.Join(base, "peer")
			r15TestInitRepo(t, liveDir)
			r15TestInitRepo(t, peerDir)
			a, h := newR10PluginWorkflowApp(t, liveDir)
			q := r15TestUIQueue(t, a)
			m := a.ai.mgr
			be := r15TestRegisterEditBackend(a, "r15-phys-"+kind, "old", "edited")
			a.cfg.AI.DefaultBackend = be.ID()
			a.cfg.AI.DefaultApproval = "auto"
			pol := ai.ApprovalAuto
			approval := strings.HasPrefix(kind, "approval")
			if approval {
				pol = ai.ApprovalReview
			}
			s := ai.NewDraftSession(liveDir, be.ID(), be.Kind(), "test", ai.ModeAgent, pol)
			if kind == "fresh-swap" {
				s.ForceReadOnly = true
			}
			m.PutSession(s)
			a.selectAIConversation(s.ID)

			var count atomic.Int32
			entered, release, stop := make(chan struct{}), make(chan struct{}, 1), make(chan struct{})
			defer close(stop)
			baseRT := be.HTTPClient.Transport
			be.HTTPClient.Transport = r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if count.Add(1) == 1 {
					close(entered)
					select {
					case <-stop:
						return nil, errors.New("aborted")
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					if approval {
						return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r15","type":"function","function":{"name":"workspace_rename_path","arguments":"{\"old_path\":\"value.txt\",\"new_path\":\"moved.txt\"}"}}]},"finish_reason":"tool_calls"}]}`), nil
					}
				}
				if approval {
					return p0SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
				}
				return baseRT.RoundTrip(r)
			})
			r15TestLaunchCurrentBranchPlugin(a)
			r15TestPumpUI(t, q, func() bool {
				select {
				case <-entered:
					return true
				default:
					return a.plugins.wfRun.Done
				}
			})
			if count.Load() == 0 {
				t.Fatalf("%s: workflow failed to start: status=%q err=%q", kind, a.statusMsg, a.plugins.wfRun.Err)
			}
			lease := h.Scheduler().HolderEntry(liveDir)
			if lease == nil {
				t.Fatalf("%s: missing Live write lease", kind)
			}
			if lease.SessionID != "" {
				t.Fatalf("%s: expected plugin workflow lease SessionID to remain empty, got %q", kind, lease.SessionID)
			}
			hand := lookupLiveRunHandle(lease.TargetID, lease.RunID)
			if hand == nil {
				t.Fatalf("%s: missing liveRunHandle", kind)
			}
			if approval {
				release <- struct{}{}
				r15TestPumpUI(t, q, func() bool { return m.PendingApproval(s.ID) != nil || a.plugins.wfRun.Done })
				if m.PendingApproval(s.ID) == nil {
					t.Fatalf("%s: expected approval card before swap", kind)
				}
			}
			swapped := strings.HasSuffix(kind, "swap") || kind == "symlink"
			if swapped {
				if err := os.Rename(liveDir, liveDir+"-orig"); err != nil {
					t.Fatal(err)
				}
				if kind == "symlink" {
					if err := os.Symlink(peerDir, liveDir); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Rename(peerDir, liveDir); err != nil {
						t.Fatal(err)
					}
				}
			}
			if swapped && hand.verifyPhysicalDir() == nil {
				t.Fatalf("%s: expected handle physical drift error", kind)
			}
			if swapped && kind != "fresh-swap" && a.verifyLiveTargetPhysicalIdentity(s.ID) == nil {
				t.Fatalf("%s: expected session physical drift error via turn binding", kind)
			}
			if approval {
				if !m.ResolveApproval(s.ID, ai.DecisionAllowOnce) {
					t.Fatalf("%s: ResolveApproval failed", kind)
				}
			} else {
				release <- struct{}{}
			}
			r15TestPumpUI(t, q, func() bool { return a.plugins.wfRun.Done && h.Scheduler().HolderEntry(liveDir) == nil })
			if swapped {
				if kind == "symlink" {
					_ = os.Remove(liveDir)
				} else {
					_ = os.Rename(liveDir, peerDir)
				}
				_ = os.Rename(liveDir+"-orig", liveDir)
			}
			origVal := r15TestReadFile(filepath.Join(liveDir, "value.txt"))
			peerVal := r15TestReadFile(filepath.Join(peerDir, "value.txt"))
			hasMoved := func(d string) bool { _, err := os.Stat(filepath.Join(d, "moved.txt")); return err == nil }
			if !swapped && ((!approval && origVal != "edited\n") || (approval && !hasMoved(liveDir))) {
				t.Fatalf("%s: stable control failed (orig=%q moved=%v)", kind, origVal, hasMoved(liveDir))
			}
			if swapped {
				if a.plugins.wfRun.Stage != workflow.StageFailed {
					t.Fatalf("%s: expected StageFailed on drift, got %s", kind, a.plugins.wfRun.Stage)
				}
				if origVal != "old\n" || peerVal != "old\n" || hasMoved(liveDir) || hasMoved(peerDir) {
					t.Fatalf("%s: replacement or original mutated after drift: orig=%q peer=%q moved=%v/%v",
						kind, origVal, peerVal, hasMoved(liveDir), hasMoved(peerDir))
				}
			}
			if holder := h.Scheduler().Holder(liveDir); holder != "" {
				t.Fatalf("%s: Live slot leaked: holder=%q", kind, holder)
			}
		})
	}
}

// TestR15PluginRetryHaltsOnDirDriftAndPreservesRefreshedSession verifies R15 P0-1 & P0-3 (UI):
// (1) when a physical directory swap occurs during workflow tests with MaxFixRounds=1,
// the workflow halts immediately with 0 auto-fix AI turns and 0 replacement repo tests,
// while an ordinary failing test on a stable directory still runs auto-fix retry;
// (2) when the pinned session is refreshed via refreshSessionAfterPlanConflict between
// turn 1 and retry, SessionEpoch mismatch rejects immediately with 0 backend calls and
// preserves newer disk history, ForceReadOnly, ApprovalReadOnly, and receipts.
func TestR15PluginRetryHaltsOnDirDriftAndPreservesRefreshedSession(t *testing.T) {
	for _, kind := range []string{"pass", "retry", "swap-pass", "swap-text", "swap-budget-zero", "external", "refresh", "refresh-policy", "refresh-force", "refresh-receipt"} {
		t.Run(kind, func(t *testing.T) {
			if strings.HasPrefix(kind, "swap") {
				skipIfRunningTestLocksDir(t)
			}
			p := t.TempDir()
			origDir, peerDir := filepath.Join(p, "original"), filepath.Join(p, "other")
			r15TestInitRepo(t, origDir)
			r15TestInitRepo(t, peerDir)
			readyFile, finishFile := filepath.Join(p, "ready"), filepath.Join(p, "go")
			markerFile := filepath.Join(p, "peer-test-ran")
			swap := strings.HasPrefix(kind, "swap")
			failure := ""
			if !swap && kind != "pass" {
				failure = `t.Fatal("ordinary test failure")`
			}
			origTestCode := fmt.Sprintf(`package demo
import("os";"testing";"time")
func TestReady(t *testing.T){
	if err := os.WriteFile(%q, []byte("ready"), 0600); err != nil { t.Fatal(err) }
	for until := time.Now().Add(20*time.Second); time.Now().Before(until); {
		if _, err := os.Stat(%q); err == nil { %s; return }
		time.Sleep(2*time.Millisecond)
	}
	t.Fatal("timed out")
}
`, readyFile, finishFile, failure)
			peerTestCode := fmt.Sprintf(`package demo
import("os";"testing")
func TestReplacement(t *testing.T){
	if err := os.WriteFile(%q, []byte("ran"), 0600); err != nil { t.Fatal(err) }
}
`, markerFile)
			for _, d := range []string{origDir, peerDir} {
				if err := os.WriteFile(filepath.Join(d, "go.mod"), []byte("module example.org/r15sample\n\ngo 1.24\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				code := origTestCode
				if d == peerDir {
					code = peerTestCode
				}
				if err := os.WriteFile(filepath.Join(d, "demo_test.go"), []byte(code), 0o600); err != nil {
					t.Fatal(err)
				}
				mustRunGitInDir(t, d, "add", ".")
				mustRunGitInDir(t, d, "commit", "-qm", "fixture")
			}

			a, h := newR10PluginWorkflowApp(t, origDir)
			q := r15TestUIQueue(t, a)
			m := a.ai.mgr
			be := r15TestRegisterEditBackend(a, "r15-retry-"+kind, "old", "edited")
			a.cfg.AI.DefaultBackend = be.ID()
			a.cfg.AI.DefaultApproval = "auto"
			s := ai.NewDraftSession(origDir, be.ID(), be.Kind(), "test", ai.ModeAgent, ai.ApprovalAuto)
			s.Messages = []ai.Message{
				{Role: "user", ID: "base", Text: "base", Done: true},
				{ID: "plan", Role: "assistant", Text: "proposal", Done: true, PlanProposal: &ai.PlanProposal{Title: "task", Content: "1. plan", Status: ai.PlanStatusPending}},
			}
			sid := s.ID
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			pinned := m.GetRuntime(origDir, sid).Session
			a.selectAIConversation(sid)

			var calls atomic.Int32
			var autoFix atomic.Bool
			baseRT := be.HTTPClient.Transport
			be.HTTPClient.Transport = r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) == 2 {
					data, _ := io.ReadAll(r.Body)
					autoFix.Store(strings.Contains(string(data), "自动修复"))
					if kind != "swap-text" {
						return baseRT.RoundTrip(r)
					}
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"complete"},"finish_reason":"stop"}]}`), nil
			})
			a.plugins.wfModal.RunTests = true
			a.plugins.wfModal.TestPackage = "./..."
			a.plugins.wfModal.MaxFixRounds = 1
			if kind == "swap-budget-zero" {
				a.plugins.wfModal.MaxFixRounds = 0
			}
			r15TestLaunchCurrentBranchPlugin(a)
			r15TestPumpUI(t, q, func() bool {
				_, err := os.Stat(readyFile)
				return err == nil || a.plugins.wfRun.Done
			})
			if _, err := os.Stat(readyFile); err != nil || calls.Load() != 1 || m.IsRunning(sid) {
				t.Fatalf("%s: fixture did not enter checks (err=%v calls=%d wfErr=%q)", kind, err, calls.Load(), a.plugins.wfRun.Err)
			}
			if kind == "external" || strings.HasPrefix(kind, "refresh") {
				b := r15TestPeerManager(t, a, sid)
				if kind != "refresh" {
					if err := b.UpdateSessionErr(sid, func(x *ai.Session) {
						x.Approval = ai.ApprovalReadOnly
						if kind == "refresh-force" {
							x.ForceReadOnly = true
						}
					}); err != nil {
						t.Fatal(err)
					}
				}
				b.RegisterBackend(&p0CountingBackend{id: be.ID(), kind: be.Kind(), defaultMsg: "foreign answer"})
				bs := b.GetRuntime(origDir, sid).Session
				var err error
				if kind == "refresh-receipt" {
					err = b.SendDeliveryWaitIfIdle(t.Context(), bs, be.ID(), "foreign user", "d-r15")
				} else {
					err = b.SendPromptWait(t.Context(), bs, be.ID(), "foreign user", nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				if kind != "external" {
					a.dismissAIPlanProposal(sid, "plan")
					if m.GetRuntime(origDir, sid).Session == pinned {
						t.Fatalf("%s: refreshSessionAfterPlanConflict did not replace session", kind)
					}
				}
			}
			pre, err := m.Store().Load(origDir, sid)
			if err != nil {
				t.Fatal(err)
			}
			if swap {
				if err := os.Rename(origDir, origDir+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(peerDir, origDir); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(finishFile, []byte("done"), 0o600); err != nil {
				t.Fatal(err)
			}
			r15TestPumpUI(t, q, func() bool {
				return a.plugins.wfRun.Done && !m.AnyRunning() && h.Scheduler().Holder(origDir) == ""
			})
			if swap {
				_ = os.Rename(origDir, peerDir)
				_ = os.Rename(origDir+"-old", origDir)
			}
			post, err := m.Store().Load(origDir, sid)
			if err != nil {
				t.Fatal(err)
			}
			origVal := r15TestReadFile(filepath.Join(origDir, "value.txt"))
			peerVal := r15TestReadFile(filepath.Join(peerDir, "value.txt"))
			if kind == "retry" {
				if !autoFix.Load() || origVal != "edited\n" {
					t.Fatalf("retry control failed: autoFix=%v orig=%q", autoFix.Load(), origVal)
				}
				return
			}
			if kind == "pass" {
				if a.plugins.wfRun.Stage != workflow.StageReviewReady || !a.plugins.wfRun.CheckOK {
					t.Fatalf("pass control failed: stage=%s checkOK=%v err=%q",
						a.plugins.wfRun.Stage, a.plugins.wfRun.CheckOK, a.plugins.wfRun.Err)
				}
				return
			}
			if swap {
				if r15TestReadFile(markerFile) == "ran" {
					t.Fatalf("%s: ran tests inside replacement repo", kind)
				}
				if calls.Load() > 1 {
					t.Fatalf("%s: directory drift triggered auto-fix retry (calls=%d)", kind, calls.Load())
				}
				if a.plugins.wfRun.Stage != workflow.StageFailed || a.plugins.wfRun.CheckOK {
					t.Fatalf("%s: expected StageFailed & CheckOK=false, got stage=%s checkOK=%v",
						kind, a.plugins.wfRun.Stage, a.plugins.wfRun.CheckOK)
				}
			}
			if origVal != "old\n" || peerVal != "old\n" {
				t.Fatalf("%s: unexpected file mutation orig=%q peer=%q", kind, origVal, peerVal)
			}
			if len(post.Messages) < len(pre.Messages) ||
				post.Approval != pre.Approval ||
				post.ForceReadOnly != pre.ForceReadOnly ||
				len(post.AcceptedDeliveryIDs) != len(pre.AcceptedDeliveryIDs) {
				t.Fatalf("%s: disk reverted after rejected retry: msgs %d->%d approval %s->%s force %v->%v receipts %d->%d",
					kind, len(pre.Messages), len(post.Messages), pre.Approval, post.Approval,
					pre.ForceReadOnly, post.ForceReadOnly, len(pre.AcceptedDeliveryIDs), len(post.AcceptedDeliveryIDs))
			}
		})
	}
}

// TestR15DelegationDeliveryExitEnforcesPhysicalDirInterrupt verifies R15 P1-3 (UI):
// delegation delivery (manual, auto, queued follow-up, late tool, approval wait)
// under physical directory swap ALWAYS terminates in ExecInterrupted (never
// ExecCompleted or racing ExecCanceled), preserves the delivery receipt (1),
// recovers unexecuted queued follow-ups once, and releases the exact slot.
func TestR15DelegationDeliveryExitEnforcesPhysicalDirInterrupt(t *testing.T) {
	for _, variant := range []string{"stable", "resume-swap", "manual-swap", "auto-swap", "with-queued", "late-tool", "approval-swap", "approval-stable"} {
		t.Run(variant, func(t *testing.T) {
			base := t.TempDir()
			repoDir, peerDir := filepath.Join(base, "repo"), filepath.Join(base, "peer")
			r15TestInitRepo(t, repoDir)
			r15TestInitRepo(t, peerDir)
			a, h := newR10PluginWorkflowApp(t, repoDir)
			m := a.ai.mgr
			q := r15TestUIQueue(t, a)
			be := r15TestRegisterEditBackend(a, "r15-dlv-"+variant, "old", "changed")
			a.cfg.AI.DefaultBackend = be.ID()

			approval := variant == "approval-swap" || variant == "approval-stable"
			pol := ai.ApprovalAuto
			if approval {
				pol = ai.ApprovalReview
			}
			s := ai.NewDraftSession(repoDir, be.ID(), be.Kind(), "test", ai.ModeAgent, pol)
			sid, tid, parentRunID := s.ID, ai.NewTargetID(), ai.NewRunID()
			s.TargetID = tid
			s.BoundWorkdir = repoDir
			s.BoundRepoRoot = repoDir
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			m.PutSession(s)
			a.selectAIConversation(sid)
			repoCanon := canonicalWorkspaceKey(repoDir)
			h.UpsertTarget(&ai.TargetSpec{
				TargetID: tid, RunID: parentRunID, SessionID: sid,
				RepoCanonicalID: repoCanon, RepoName: filepath.Base(repoDir), Workdir: repoDir,
				Location: ai.LocationLive, Permission: ai.PermAutomatic,
				ExecState: ai.ExecCompleted, Availability: ai.AvailAvailable,
				LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
			})

			baseRT := be.HTTPClient.Transport
			var calls atomic.Int32
			entered, release, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(stop)
			be.HTTPClient.Transport = r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-stop:
						return nil, os.ErrClosed
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					if variant == "late-tool" {
						return baseRT.RoundTrip(r)
					}
					if approval {
						return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r15_dlv","type":"function","function":{"name":"workspace_rename_path","arguments":"{\"old_path\":\"value.txt\",\"new_path\":\"moved.txt\"}"}}]},"finish_reason":"tool_calls"}]}`), nil
					}
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"report"},"finish_reason":"stop"}]}`), nil
			})

			if variant == "resume-swap" {
				a.ai.input = "resume"
				a.submitAIComposer()
			} else {
				childSpec := &ai.TargetSpec{
					TargetID: ai.NewTargetID(), RunID: ai.NewRunID(),
					RepoCanonicalID: repoCanon, RepoName: filepath.Base(repoDir), Workdir: repoDir,
					Location: ai.LocationLive, Permission: ai.PermReadOnly,
					ExecState: ai.ExecRunning, Availability: ai.AvailAvailable,
					LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
				}
				h.UpsertTarget(childSpec)
				rec, _, err := h.Delegations().Dispatch(ai.DelegationDispatchRequest{
					ParentSessionID:  sid,
					ParentTargetID:   tid,
					ParentRunID:      parentRunID,
					ReplyToSessionID: sid,
					ReplyToTargetID:  tid,
					ChildTargetID:    childSpec.TargetID,
					ChildRunID:       childSpec.RunID,
					ParentStopEpoch:  a.parentStopEpoch(sid),
					Provider:         "OpenAI",
					RepoCanonicalID:  repoCanon,
					RepoName:         filepath.Base(repoDir),
					Location:         ai.LocationLive,
					Permission:       ai.PermReadOnly,
					Title:            "child check",
					Prompt:           "inspect",
					AutoWake:         false,
				})
				if err != nil {
					t.Fatal(err)
				}
				a.finishDelegatedAgent(h, m, rec, childSpec, repoCanon, ai.ExecCompleted, "child result", nil, nil)
				pending := h.Delegations().PendingDeliveriesFor(sid)
				if len(pending) != 1 {
					t.Fatalf("%s: expected 1 pending delivery, got %d", variant, len(pending))
				}
				if !a.consumeAndSendPendingDelivery(sid, pending[0].DeliveryID, variant == "auto-swap") {
					t.Fatalf("%s: consumeAndSendPendingDelivery failed: %q", variant, a.statusMsg)
				}
			}

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: model did not start", variant)
			}
			if variant == "with-queued" {
				a.ai.input = "follow"
				a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Content: "keep"}}
				a.submitAIComposer()
				if a.ai.input != "" {
					t.Fatalf("with-queued: follow-up was not queued: %q", a.statusMsg)
				}
			}
			if approval {
				close(release)
				r15TestPumpUI(t, q, func() bool { return m.PendingApproval(sid) != nil || !m.IsRunning(sid) })
				if m.PendingApproval(sid) == nil {
					t.Fatalf("%s: approval card did not appear", variant)
				}
			}
			changed := variant != "stable" && variant != "approval-stable"
			if changed {
				if err := os.Rename(repoDir, repoDir+"-bak"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(peerDir, repoDir); err != nil {
					t.Fatal(err)
				}
			}
			driftErr := a.verifyLiveTargetPhysicalIdentity(sid)
			if approval {
				if !m.ResolveApproval(sid, ai.DecisionAllowOnce) {
					t.Fatalf("%s: ResolveApproval failed", variant)
				}
			} else {
				close(release)
			}
			r15TestPumpUI(t, q, func() bool {
				_, _, running := lookupActiveTurnRun(sid)
				return !running && !m.IsRunning(sid) && h.Scheduler().Holder(repoDir) == ""
			})
			if changed {
				_ = os.Rename(repoDir, peerDir)
				_ = os.Rename(repoDir+"-bak", repoDir)
			}
			end := h.Target(tid)
			pending := m.PendingReconfirmEntries(sid)
			disk, err := m.Store().Load(repoDir, sid)
			if err != nil {
				t.Fatal(err)
			}
			if changed && driftErr == nil {
				t.Fatalf("%s: expected physical identity drift error", variant)
			}
			if changed && end.ExecState != ai.ExecInterrupted {
				t.Fatalf("%s: drifted delivery MUST terminate in ExecInterrupted, got %s", variant, end.ExecState)
			}
			if !changed && end.ExecState != ai.ExecCompleted {
				t.Fatalf("%s: stable control expected ExecCompleted, got %s", variant, end.ExecState)
			}
			if r15TestReadFile(filepath.Join(peerDir, "value.txt")) != "old\n" {
				t.Fatalf("%s: replacement repo was mutated", variant)
			}
			if variant != "resume-swap" && len(disk.AcceptedDeliveryIDs) != 1 {
				t.Fatalf("%s: expected 1 preserved delivery receipt, got %d", variant, len(disk.AcceptedDeliveryIDs))
			}
			if variant == "with-queued" {
				if len(pending) != 1 || pending[0].Text != "follow" || len(pending[0].Attachments) != 1 || calls.Load() != 1 {
					t.Fatalf("with-queued: pending=%+v calls=%d", pending, calls.Load())
				}
			}
			if holder := h.Scheduler().Holder(repoDir); holder != "" {
				t.Fatalf("%s: slot not released: holder=%q", variant, holder)
			}
		})
	}
}

func r16PluginTestApp(t *testing.T, root string) (*App, *ai.Hub, *p0CountingBackend, *ai.Session) {
	t.Helper()
	a, h := newR10PluginWorkflowApp(t, root)
	be := &p0CountingBackend{id: "r16-plugin-be", kind: ai.BackendOpenAICompat, defaultMsg: "done"}
	a.ai.mgr.RegisterBackend(be)
	a.cfg.AI.DefaultBackend = be.ID()
	a.cfg.AI.DefaultApproval = "auto"
	s := ai.NewDraftSession(root, be.ID(), be.Kind(), "test", ai.ModeAgent, ai.ApprovalAuto)
	s.Messages = []ai.Message{{ID: "base", Role: "user", Done: true, Text: "old"}}
	a.ai.mgr.PutSession(s)
	a.selectAIConversation(s.ID)
	return a, h, be, s
}

func r16StartPluginWorkflow(a *App, mode workflow.ExecutionMode, branch string, runTests bool) {
	a.plugins.wfModal.Spec = &godeplugin.WorkflowLaunchSpec{
		Title:  "r16 workflow",
		Prompt: "update value.txt",
	}
	a.plugins.wfModal.Mode = mode
	a.plugins.wfModal.BranchName = branch
	a.plugins.wfModal.RunTests = runTests
	a.plugins.wfModal.TestPackage = "./..."
	a.plugins.wfModal.Open = true
	a.launchPluginWorkflow()
}

func r16GateWorkflowStage(t *testing.T, a *App, seq int32) (chan func(), chan struct{}, chan struct{}) {
	t.Helper()
	q := make(chan func(), 1024)
	ready := make(chan struct{})
	resume := make(chan struct{}, 1)
	var n atomic.Int32
	a.setTestPostUIHook(func(fn func()) {
		var pcs [32]uintptr
		nf := runtime.Callers(1, pcs[:])
		frames := runtime.CallersFrames(pcs[:nf])
		for {
			f, more := frames.Next()
			if f.Function == "gode/internal/workflow.Run" {
				if n.Add(1) == seq {
					close(ready)
					select {
					case <-resume:
					case <-time.After(15 * time.Second):
					}
				}
				break
			}
			if !more {
				break
			}
		}
		q <- fn
	})
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	return q, ready, resume
}

// TestR16PluginGitPrepAbortsOnDirSwap verifies R16 P0-2 (UI):
// swapping the target repo or retargeting its symlink during StagePreparingGit
// MUST abort with 0 Git mutations (no branch creation, no stash, no worktree
// creation, no uncommitted file revert) in the replacement repo and 0 AI calls.
func TestR16PluginGitPrepAbortsOnDirSwap(t *testing.T) {
	for _, mode := range []string{"stable", "branch", "stash", "worktree", "current", "alias"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			x, y := filepath.Join(base, "one"), filepath.Join(base, "two")
			r15TestInitRepo(t, x)
			r15TestInitRepo(t, y)

			entry := x
			if mode == "alias" {
				entry = filepath.Join(base, "entry")
				if err := os.Symlink(x, entry); err != nil {
					t.Fatal(err)
				}
			}
			a, h, be, _ := r16PluginTestApp(t, entry)
			wfMode := workflow.ModeNewBranch
			if mode == "worktree" {
				wfMode = workflow.ModeWorktree
			}
			if mode == "current" {
				wfMode = workflow.ModeCurrentBranch
			}
			if mode == "stash" {
				a.plugins.wfModal.DirtyPolicy = workflow.DirtyPolicyStashAndBranch
				if err := os.WriteFile(filepath.Join(y, "value.txt"), []byte("uncommitted\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			q, hold, resume := r16GateWorkflowStage(t, a, 1)
			const branch = "r16-task"
			r16StartPluginWorkflow(a, wfMode, branch, false)

			select {
			case <-hold:
			case <-time.After(8 * time.Second):
				t.Fatalf("%s: missed StagePreparingGit callback (status=%q)", mode, a.statusMsg)
			}

			if mode != "stable" {
				if mode == "alias" {
					if err := os.Rename(entry, entry+".was"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(y, entry); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Rename(x, x+".was"); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(y, x); err != nil {
						t.Fatal(err)
					}
				}
			}
			resume <- struct{}{}
			r15TestPumpUI(t, q, func() bool { return a.plugins.wfRun.Done && h.Scheduler().Holder(x) == "" })

			if mode != "stable" {
				if mode == "alias" {
					_ = os.Remove(entry)
					_ = os.Rename(entry+".was", entry)
				} else {
					_ = os.Rename(x, y)
					_ = os.Rename(x+".was", x)
				}
			}

			origBranch := mustRunGitInDir(t, x, "branch", "--show-current")
			peerBranch := mustRunGitInDir(t, y, "branch", "--show-current")
			peerCreatedRef := mustRunGitInDir(t, y, "branch", "--list", branch)
			peerStash := mustRunGitInDir(t, y, "stash", "list")
			peerValue := r15TestReadFile(filepath.Join(y, "value.txt"))

			if mode == "stable" {
				if origBranch != branch || peerBranch != "main" || be.calls.Load() != 1 {
					t.Fatalf("stable control failed: orig=%q peer=%q calls=%d err=%q",
						origBranch, peerBranch, be.calls.Load(), a.plugins.wfRun.Err)
				}
				return
			}
			if a.plugins.wfRun.Stage != workflow.StageFailed || be.calls.Load() != 0 {
				t.Fatalf("%s: expected StageFailed and 0 AI calls, got stage=%s calls=%d err=%q",
					mode, a.plugins.wfRun.Stage, be.calls.Load(), a.plugins.wfRun.Err)
			}
			if peerBranch != "main" || peerCreatedRef != "" || peerStash != "" {
				t.Fatalf("%s: replacement repo Git state mutated: branch=%q ref=%q stash=%q",
					mode, peerBranch, peerCreatedRef, peerStash)
			}
			if mode == "stash" && peerValue != "uncommitted\n" {
				t.Fatalf("stash: replacement repo uncommitted file was reverted: got %q", peerValue)
			}
		})
	}
}

// TestR16PluginWorktreePhysicalDirEnforcement verifies R16 P0-3 (UI):
// plugin workflows in BOTH explicit ModeWorktree AND dirty auto-fallback to
// Worktree bind the immutable ExecDirPin + WorktreeDirPin + per-turn physical
// directory identity so:
//   - before-turn & fallback-before abort with 0 HTTP calls and 0 writes,
//   - automatic & approval (even when `.git` is copied into a brand-new dir at
//     the same path, and even after clicking AllowOnce) abort with 0 writes,
//   - other-branch & remove-original abort with 0 writes,
//   - stable & stable-approval controls edit the original worktree and reach StageReviewReady.
func TestR16PluginWorktreePhysicalDirEnforcement(t *testing.T) {
	cases := []string{
		"stable", "stable-approval",
		"before-turn", "fallback-before",
		"automatic", "approval",
		"other-branch", "remove-original",
	}
	for _, variant := range cases {
		t.Run(variant, func(t *testing.T) {
			base := t.TempDir()
			root, peer := filepath.Join(base, "root"), filepath.Join(base, "peer")
			r15TestInitRepo(t, root)
			mustRunGitInDir(t, root, "worktree", "add", "-q", "-b", "other-branch", peer, "HEAD")

			a, h, _, s := r16PluginTestApp(t, root)
			mgr := a.ai.mgr
			before := variant == "before-turn" || variant == "fallback-before"
			ask := variant == "approval" || variant == "stable-approval"
			if ask {
				a.cfg.AI.DefaultApproval = "review"
				if err := mgr.UpdateSessionErr(s.ID, func(x *ai.Session) { x.Approval = ai.ApprovalReview }); err != nil {
					t.Fatal(err)
				}
			}

			be := r15TestRegisterEditBackend(a, s.BackendID, "old", "edited")
			baseRT := be.HTTPClient.Transport
			var calls atomic.Int32
			entered, release, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(stop)
			be.HTTPClient.Transport = r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-stop:
						return nil, os.ErrClosed
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				return baseRT.RoundTrip(r)
			})

			q, start, proceed := r16GateWorkflowStage(t, a, 2)
			wfMode := workflow.ModeWorktree
			if variant == "fallback-before" {
				wfMode = workflow.ModeNewBranch
				a.plugins.wfModal.DirtyPolicy = workflow.DirtyPolicyUseWorktree
				if err := os.WriteFile(filepath.Join(root, "value.txt"), []byte("user-change\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r16StartPluginWorkflow(a, wfMode, "task16", false)

			select {
			case <-start:
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: missed StageRunningAI callback (status=%q)", variant, a.statusMsg)
			}

			wt := ""
			for _, part := range strings.Split(mustRunGitInDir(t, root, "worktree", "list", "--porcelain"), "\n\n") {
				if strings.Contains(part, "refs/heads/task16") {
					wt = strings.TrimPrefix(strings.Split(part, "\n")[0], "worktree ")
				}
			}
			if wt == "" {
				proceed <- struct{}{}
				t.Fatalf("%s: worktree checkout for task16 not found", variant)
			}
			origInfo, _ := fsident.Stat(wt)
			saved := wt + ".orig"
			exchange := func() {
				mustRunGitInDir(t, root, "worktree", "move", wt, saved)
				mustRunGitInDir(t, root, "worktree", "move", peer, wt)
			}
			if before {
				exchange()
			}
			proceed <- struct{}{}

			r15TestPumpUI(t, q, func() bool { return calls.Load() > 0 || a.plugins.wfRun.Done })
			if calls.Load() > 0 {
				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatalf("%s: backend did not enter", variant)
				}
				for len(q) > 0 {
					(<-q)()
				}
				rows := mgr.Store().List(wt, "")
				if len(rows) != 1 {
					t.Fatalf("%s: expected 1 worktree session, got %d", variant, len(rows))
				}
				wtSessID := rows[0].ID
				if ask {
					close(release)
					r15TestPumpUI(t, q, func() bool { return mgr.PendingApproval(wtSessID) != nil || a.plugins.wfRun.Done })
					if mgr.PendingApproval(wtSessID) == nil {
						t.Fatalf("%s: expected approval card for worktree edit (err=%q)", variant, a.plugins.wfRun.Err)
					}
				}
				switch variant {
				case "automatic", "approval", "remove-original":
					if err := os.Rename(wt, saved); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(wt, 0o700); err != nil {
						t.Fatal(err)
					}
					if variant != "remove-original" {
						if err := os.Rename(filepath.Join(saved, ".git"), filepath.Join(wt, ".git")); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(filepath.Join(wt, "marker.txt"), []byte("different-dir"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(wt, "value.txt"), []byte("old\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				case "other-branch":
					exchange()
				}
				if ask {
					if !mgr.ResolveApproval(wtSessID, ai.DecisionAllowOnce) {
						t.Fatalf("%s: ResolveApproval failed", variant)
					}
				} else {
					close(release)
				}
			}

			r15TestPumpUI(t, q, func() bool {
				return a.plugins.wfRun.Done && !mgr.AnyRunning() && h.Scheduler().Holder(root) == ""
			})

			newInfo, _ := os.Stat(wt)
			same := newInfo != nil && origInfo != nil && os.SameFile(origInfo, newInfo)
			edited := r15TestReadFile(filepath.Join(wt, "value.txt"))
			if strings.HasPrefix(variant, "stable") {
				if !same || edited != "edited\n" || a.plugins.wfRun.Stage != workflow.StageReviewReady {
					t.Fatalf("%s: stable control failed: same=%v edited=%q stage=%s err=%q",
						variant, same, edited, a.plugins.wfRun.Stage, a.plugins.wfRun.Err)
				}
				return
			}
			if same || a.plugins.wfRun.Stage != workflow.StageFailed {
				t.Fatalf("%s: expected StageFailed on drift, got same=%v stage=%s err=%q",
					variant, same, a.plugins.wfRun.Stage, a.plugins.wfRun.Err)
			}
			if edited != "old\n" {
				t.Fatalf("%s: replacement worktree was mutated: value.txt=%q", variant, edited)
			}
			if before && calls.Load() != 0 {
				t.Fatalf("%s: entered backend despite pre-turn worktree swap (calls=%d)", variant, calls.Load())
			}
		})
	}
}

// TestR16PluginDelayedUIPublishAndCacheRejectsDriftedDir verifies R16 P1-3 (UI):
// physical directory identity is re-verified INSIDE every postUI callback (both
// OnProgress and final completion) for both tested and no-test workflows, whether
// the directory swaps while the scheduler slot is still held OR after slot release
// while UI callbacks remain queued -> Stage != StageReviewReady, CheckOK == false,
// and Engine.LastTestReport() == nil, while stable and restored controls succeed.
func TestR16PluginDelayedUIPublishAndCacheRejectsDriftedDir(t *testing.T) {
	setupPair := func(t *testing.T) (base, x, y string) {
		t.Helper()
		base = t.TempDir()
		x, y = filepath.Join(base, "root"), filepath.Join(base, "peer")
		r15TestInitRepo(t, x)
		r15TestInitRepo(t, y)
		for i, dir := range []string{x, y} {
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module temp.example/r16pub\n\ngo 1.24\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			code := "package demo\nimport \"testing\"\nfunc TestGood(t *testing.T){}\n"
			if i == 1 {
				code = "package demo\nimport \"testing\"\nfunc TestDifferent(t *testing.T){t.Fatal(\"different project\")}\n"
			}
			if err := os.WriteFile(filepath.Join(dir, "demo_test.go"), []byte(code), 0o600); err != nil {
				t.Fatal(err)
			}
			mustRunGitInDir(t, dir, "add", ".")
			mustRunGitInDir(t, dir, "commit", "-qm", "sample")
		}
		return base, x, y
	}

	// Part 1: Swap while scheduler slot is still held right before final postUI.
	for _, kind := range []string{"stable", "swap", "alias", "swap-no-checks", "restore"} {
		t.Run("held/"+kind, func(t *testing.T) {
			base, x, y := setupPair(t)
			entry := x
			if kind == "alias" {
				entry = filepath.Join(base, "alias")
				if err := os.Symlink(x, entry); err != nil {
					t.Fatal(err)
				}
			}
			a, h, be, _ := r16PluginTestApp(t, entry)
			q := make(chan func(), 512)
			hold, release := make(chan struct{}), make(chan struct{})
			var hit atomic.Bool
			a.setTestPostUIHook(func(fn func()) {
				var pcs [32]uintptr
				n := runtime.Callers(1, pcs[:])
				frames := runtime.CallersFrames(pcs[:n])
				runner, plugin := false, false
				for {
					f, more := frames.Next()
					if f.Function == "gode/internal/workflow.Run" {
						runner = true
					}
					if strings.Contains(f.Function, "launchPluginWorkflow.func") {
						plugin = true
					}
					if !more {
						break
					}
				}
				if plugin && !runner && be.calls.Load() == 1 && hit.CompareAndSwap(false, true) {
					close(hold)
					select {
					case <-release:
					case <-time.After(15 * time.Second):
					}
				}
				q <- fn
			})
			t.Cleanup(func() { a.setTestPostUIHook(nil) })

			checks := kind != "swap-no-checks"
			r16StartPluginWorkflow(a, workflow.ModeCurrentBranch, "", checks)
			select {
			case <-hold:
			case <-time.After(15 * time.Second):
				t.Fatalf("held/%s: missed final postUI callback", kind)
			}

			if kind == "alias" {
				if err := os.Rename(entry, entry+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(y, entry); err != nil {
					t.Fatal(err)
				}
			} else if kind != "stable" {
				if err := os.Rename(x, x+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(y, x); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "restore" {
				if err := os.Rename(x, y); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(x+"-old", x); err != nil {
					t.Fatal(err)
				}
			}

			close(release)
			r15TestPumpUI(t, q, func() bool { return a.plugins.wfRun.Done && h.Scheduler().Holder(x) == "" })

			r := a.plugins.wfRun
			rep := a.eng.LastTestReport()
			if kind == "stable" || kind == "restore" {
				if r.Stage != workflow.StageReviewReady || !r.CheckOK || rep == nil || !rep.PassedVerificationGate() {
					t.Fatalf("held/%s control failed: stage=%s checkOK=%v rep=%v err=%q",
						kind, r.Stage, r.CheckOK, rep != nil, r.Err)
				}
				return
			}
			if r.Stage == workflow.StageReviewReady || r.CheckOK || rep != nil {
				t.Fatalf("held/%s: drifted run published passing state/cache: stage=%s checkOK=%v rep=%v",
					kind, r.Stage, r.CheckOK, rep != nil)
			}
		})
	}

	// Part 2: Hold ALL UI callbacks until scheduler slot is released, swap dir, then pump UI.
	for _, kind := range []string{"stable", "swap", "retarget", "swap-no-checks", "restore"} {
		t.Run("released/"+kind, func(t *testing.T) {
			base, x, y := setupPair(t)
			entry := x
			if kind == "retarget" {
				entry = filepath.Join(base, "alias")
				if err := os.Symlink(x, entry); err != nil {
					t.Fatal(err)
				}
			}
			a, h, be, _ := r16PluginTestApp(t, entry)
			q := r15TestUIQueue(t, a)
			checks := kind != "swap-no-checks"
			r16StartPluginWorkflow(a, workflow.ModeCurrentBranch, "", checks)

			deadline := time.After(20 * time.Second)
			for h.Scheduler().Holder(x) != "" || len(q) == 0 {
				select {
				case <-deadline:
					t.Fatalf("released/%s: timed out waiting for slot release (holder=%q q=%d)", kind, h.Scheduler().Holder(x), len(q))
				case <-time.After(5 * time.Millisecond):
				}
			}
			if be.calls.Load() != 1 {
				t.Fatalf("released/%s: expected 1 AI call, got %d", kind, be.calls.Load())
			}

			if kind == "retarget" {
				if err := os.Rename(entry, entry+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(y, entry); err != nil {
					t.Fatal(err)
				}
			} else if kind != "stable" {
				if err := os.Rename(x, x+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(y, x); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "restore" {
				if err := os.Rename(x, y); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(x+"-old", x); err != nil {
					t.Fatal(err)
				}
			}

			r15TestPumpUI(t, q, func() bool { return a.plugins.wfRun.Done })
			r := a.plugins.wfRun
			rep := a.eng.LastTestReport()
			if kind == "stable" || kind == "restore" {
				if r.Stage != workflow.StageReviewReady || !r.CheckOK || rep == nil || !rep.PassedVerificationGate() {
					t.Fatalf("released/%s control failed: stage=%s checkOK=%v rep=%v err=%q",
						kind, r.Stage, r.CheckOK, rep != nil, r.Err)
				}
				return
			}
			if r.Stage == workflow.StageReviewReady || r.CheckOK || rep != nil {
				t.Fatalf("released/%s: drifted delayed UI callback published passing state/cache: stage=%s checkOK=%v rep=%v",
					kind, r.Stage, r.CheckOK, rep != nil)
			}
		})
	}
}

// =============================================================================
// Round-17 Review Permanent Plugin Regression Tests (P0-4, P0-5, P1-4)
// =============================================================================

func r17FileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func r17WriteSignalModule(t *testing.T, root, started, finish, sideEffect string, fail bool) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module r17.local/fixture\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code := fmt.Sprintf(`package fixture
import ("os"; "testing"; "time")
func TestSignal(t *testing.T) {
	if err := os.WriteFile(%q, []byte("started"), 0o600); err != nil { t.Fatal(err) }
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		if %q == "" { break }
		if _, err := os.Stat(%q); err == nil { break }
		time.Sleep(time.Millisecond)
	}
	if %q != "" {
		if err := os.WriteFile(%q, []byte("child-wrote"), 0o600); err != nil { t.Error(err) }
	}
	if %t { t.Fatal("intended test fails") }
}
`, started, finish, finish, sideEffect, sideEffect, fail)
	if err := os.WriteFile(filepath.Join(root, "signal_test.go"), []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, root, "add", ".")
	mustRunGitInDir(t, root, "commit", "-qm", "signal fixture")
}

// skipIfRunningTestLocksDir skips cases that swap the project directory while
// `go test` runs in it. Windows refuses to rename a directory that is some
// process's working directory, so the swap under test cannot happen there.
func skipIfRunningTestLocksDir(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot rename a directory while a test process runs in it")
	}
}

func r17FindWorktreeForBranch(t *testing.T, root, branch string) string {
	t.Helper()
	for _, part := range strings.Split(mustRunGitInDir(t, root, "worktree", "list", "--porcelain"), "\n\n") {
		if strings.Contains(part, "refs/heads/"+branch) {
			return strings.TrimPrefix(strings.Split(part, "\n")[0], "worktree ")
		}
	}
	t.Fatalf("worktree for branch %q not found under %s", branch, root)
	return ""
}

// TestR17PluginOrphanBranchPinAndTrailingSpace verifies R17 P0-4, P0-5, and P1-4 (UI):
//   - P0-4 (PluginOrphan): Live write lock stays held until process-group test children exit,
//     so an aborted/swapped/retargeted workflow NEVER leaves a surviving child that writes
//     after workflow completion & lock release;
//   - P0-5 (PluginBranchAtCheck): Git-branch-pinned execDirPin is enforced across AI turns,
//     checks, and postUI callbacks so switching to alt or detached HEAD (even when restored
//     back to task-17) latches drift and never runs alt tests or publishes review_ready;
//   - P1-4 (PluginSpace): raw trailing-space project roots ("app " alongside "app") execute
//     cleanly across current branch, new branch, worktree, multi-root, and symlink alias modes
//     without touching the adjacent "app" repository.
func TestR17PluginOrphanBranchPinAndTrailingSpace(t *testing.T) {
	// Part 1: P0-4 PluginOrphan
	for _, kind := range []string{"orphan-stable", "orphan-swap", "orphan-retarget", "orphan-cancel"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "orphan-swap" {
				skipIfRunningTestLocksDir(t)
			}
			base := t.TempDir()
			x, y := filepath.Join(base, "root"), filepath.Join(base, "peer")
			r15TestInitRepo(t, x)
			r15TestInitRepo(t, y)
			startMark := filepath.Join(base, "ready")
			releaseMark := filepath.Join(base, "caller-done")
			peerMark := filepath.Join(base, "peer-ran")
			root := x
			if kind == "orphan-retarget" {
				root = filepath.Join(base, "entry")
				if err := os.Symlink(x, root); err != nil {
					t.Fatal(err)
				}
			}
			afterFile := filepath.Join(root, "after-release.txt")
			r17WriteSignalModule(t, x, startMark, releaseMark, afterFile, false)
			r17WriteSignalModule(t, y, peerMark, "", "", false)

			a, h, be, _ := r16PluginTestApp(t, root)
			q := r15TestUIQueue(t, a)
			a.plugins.wfModal.MaxFixRounds = 1
			r16StartPluginWorkflow(a, workflow.ModeCurrentBranch, "", true)
			r15TestPumpUI(t, q, func() bool { return a.plugins.wfRun.Done || r17FileExists(startMark) })
			if !r17FileExists(startMark) {
				t.Fatalf("%s: fixture test did not start (err=%q)", kind, a.plugins.wfRun.Err)
			}

			switch kind {
			case "orphan-stable":
				if err := os.WriteFile(releaseMark, []byte("ok"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "orphan-cancel":
				a.plugins.wfRun.cancel()
			case "orphan-retarget":
				if err := os.Rename(root, root+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(y, root); err != nil {
					t.Fatal(err)
				}
			case "orphan-swap":
				if err := os.Rename(x, x+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(y, x); err != nil {
					t.Fatal(err)
				}
			}

			r15TestPumpUI(t, q, func() bool {
				return a.plugins.wfRun.Done && h.Scheduler().Holder(x) == "" && !a.ai.mgr.AnyRunning()
			})
			beforeRelease := r17FileExists(afterFile)
			state := a.plugins.wfRun
			if kind == "orphan-stable" {
				if !beforeRelease || state.Stage != workflow.StageReviewReady || !state.CheckOK {
					t.Fatalf("orphan-stable control failed: before=%v stage=%s checkOK=%v err=%q",
						beforeRelease, state.Stage, state.CheckOK, state.Err)
				}
				return
			}
			if beforeRelease {
				t.Fatalf("%s: fixture failed to wait for release mark", kind)
			}
			if err := os.WriteFile(releaseMark, []byte("after-release"), 0o600); err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(400 * time.Millisecond); time.Now().Before(end) && !r17FileExists(afterFile); {
				time.Sleep(2 * time.Millisecond)
			}
			if got := r15TestReadFile(afterFile); got != "" {
				t.Fatalf("%s: orphaned test child mutated files after workflow release: %q", kind, got)
			}
			if state.CheckOK || r17FileExists(peerMark) || be.calls.Load() != 1 {
				t.Fatalf("%s: unexpected state/retry: checkOK=%v peerRan=%v calls=%d",
					kind, state.CheckOK, r17FileExists(peerMark), be.calls.Load())
			}
		})
	}

	// Part 2: P0-5 PluginBranchAtCheck
	for _, kind := range []string{"branch-stable", "branch-checkout-alt", "branch-detached", "branch-restore", "fallback-branch-restore"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "base")
			r15TestInitRepo(t, root)
			intendedMark := filepath.Join(base, "intended-test")
			altMark := filepath.Join(base, "alt-test")
			releaseMark := filepath.Join(base, "alt-release")

			r17WriteSignalModule(t, root, intendedMark, "", "", true)
			mustRunGitInDir(t, root, "checkout", "-qb", "alt")
			r17WriteSignalModule(t, root, altMark, releaseMark, "", false)
			altSHA := mustRunGitInDir(t, root, "rev-parse", "HEAD")
			mustRunGitInDir(t, root, "checkout", "-q", "main")

			a, _, _, s := r16PluginTestApp(t, root)
			r := newR17RouteRecorder(t)
			r.register(a, s.BackendID, "primary")
			close(r.release)

			q, gate, resume := r16GateWorkflowStage(t, a, 4)
			mode := workflow.ModeWorktree
			if kind == "fallback-branch-restore" {
				mode = workflow.ModeNewBranch
				a.plugins.wfModal.DirtyPolicy = workflow.DirtyPolicyUseWorktree
				if err := os.WriteFile(filepath.Join(root, "value.txt"), []byte("dirty\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r16StartPluginWorkflow(a, mode, "task-17", true)
			select {
			case <-gate:
			case <-time.After(12 * time.Second):
				t.Fatalf("%s: missed StageRunningChecks gate", kind)
			}
			wt := r17FindWorktreeForBranch(t, root, "task-17")

			switch kind {
			case "branch-detached":
				mustRunGitInDir(t, wt, "checkout", "-q", "--detach", altSHA)
			case "branch-checkout-alt", "branch-restore", "fallback-branch-restore":
				mustRunGitInDir(t, wt, "checkout", "-q", "alt")
			}
			resume <- struct{}{}

			if strings.Contains(kind, "restore") {
				// Restore branch back to task-17 once workflow observes drift or after short window.
				for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end) && !r17FileExists(altMark); {
					time.Sleep(5 * time.Millisecond)
				}
				mustRunGitInDir(t, wt, "checkout", "-q", "task-17")
				_ = os.WriteFile(releaseMark, []byte("done"), 0o600)
			} else if kind != "branch-stable" {
				_ = os.WriteFile(releaseMark, []byte("done"), 0o600)
			}

			r15TestPumpUI(t, q, func() bool { return a.plugins.wfRun.Done })
			state := a.plugins.wfRun
			rep := a.eng.LastTestReport()
			cachePass := rep != nil && rep.PassedVerificationGate()
			if kind == "branch-stable" {
				if !r17FileExists(intendedMark) || r17FileExists(altMark) || state.CheckOK {
					t.Fatalf("branch-stable control failed: intended=%v alt=%v checkOK=%v err=%q",
						r17FileExists(intendedMark), r17FileExists(altMark), state.CheckOK, state.Err)
				}
				return
			}
			if r17FileExists(altMark) {
				t.Fatalf("%s: non-target alt branch tests executed", kind)
			}
			if state.CheckOK || cachePass || state.Stage != workflow.StageFailed {
				t.Fatalf("%s: expected StageFailed with CheckOK=false and no passing cache; stage=%s checkOK=%v cachePass=%v err=%q",
					kind, state.Stage, state.CheckOK, cachePass, state.Err)
			}
		})
	}

	// Part 3: P1-4 PluginSpace (raw trailing-space directory "app " alongside "app")
	for _, kind := range []string{
		"trailing-space-current", "trailing-space-branch",
		"trailing-space-worktree", "trailing-space-multiroot",
		"trailing-space-raw-alias",
	} {
		t.Run(kind, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
			}
			base := t.TempDir()
			x := filepath.Join(base, "app ")
			y := filepath.Join(base, "app")
			r15TestInitRepo(t, x)
			r15TestInitRepo(t, y)
			intendedMark := filepath.Join(base, "intended")
			peerMark := filepath.Join(base, "peer")
			r17WriteSignalModule(t, x, intendedMark, "", "", false)
			r17WriteSignalModule(t, y, peerMark, "", "", true)

			entry := x
			if kind == "trailing-space-raw-alias" {
				entry = filepath.Join(base, "link ")
				if err := os.Symlink(x, entry); err != nil {
					t.Fatal(err)
				}
			}

			a, _, _, s := r16PluginTestApp(t, entry)
			r := newR17RouteRecorder(t)
			r.register(a, s.BackendID, "primary")
			close(r.release)
			q := r15TestUIQueue(t, a)

			if kind == "trailing-space-multiroot" {
				if _, _, err := a.eng.AddWorkspaceRoot(y); err != nil {
					t.Fatalf("AddWorkspaceRoot(y): %v", err)
				}
			}

			mode := workflow.ModeCurrentBranch
			switch kind {
			case "trailing-space-branch":
				mode = workflow.ModeNewBranch
			case "trailing-space-worktree":
				mode = workflow.ModeWorktree
			}

			r16StartPluginWorkflow(a, mode, "task17-space", true)
			r15TestPumpUI(t, q, func() bool { return a.plugins.wfRun.Done })

			state := a.plugins.wfRun
			if !r17FileExists(intendedMark) || r17FileExists(peerMark) || !state.CheckOK || state.Stage != workflow.StageReviewReady {
				t.Fatalf("%s: trailing-space workflow failed: intended=%v peer=%v stage=%s checkOK=%v err=%q",
					kind, r17FileExists(intendedMark), r17FileExists(peerMark), state.Stage, state.CheckOK, state.Err)
			}
		})
	}
}

func TestR18LiveWorkflowBranchPinDuringTurnAndApprovalWait(t *testing.T) {
	for _, tc := range []string{"auto-edit-on-branch-switch", "approval-rename-on-branch-switch"} {
		t.Run(tc, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "repo")
			r15TestInitRepo(t, root)
			mustRunGitInDir(t, root, "checkout", "-qb", "peer")
			if err := os.WriteFile(filepath.Join(root, "peer-marker.txt"), []byte("alternate\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			mustRunGitInDir(t, root, "add", "peer-marker.txt")
			mustRunGitInDir(t, root, "commit", "-m", "peer branch")
			mustRunGitInDir(t, root, "checkout", "-q", "main")

			a, h, _, s := r16PluginTestApp(t, root)
			q := r15TestUIQueue(t, a)
			if tc == "approval-rename-on-branch-switch" {
				if err := a.ai.mgr.UpdateSessionErr(s.ID, func(x *ai.Session) {
					x.Approval = ai.ApprovalReview
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := a.ai.mgr.UpdateSessionErr(s.ID, func(x *ai.Session) {
					x.Approval = ai.ApprovalAuto
				}); err != nil {
					t.Fatal(err)
				}
			}

			entered := make(chan struct{})
			release := make(chan struct{})
			var calls atomic.Int32
			client := &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				n := calls.Add(1)
				_, _ = io.ReadAll(req.Body)
				if n == 1 {
					close(entered)
					<-release
					if tc == "auto-edit-on-branch-switch" {
						return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"edited-by-task\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
					}
					return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c2","function":{"name":"workspace_rename_path","arguments":"{\"old_path\":\"value.txt\",\"new_path\":\"moved.txt\"}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})}
			a.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
				Preset: config.AIProviderPreset{
					ID:      s.BackendID,
					Name:    "R18 Live Branch Mock",
					BaseURL: "http://r18-live-branch.invalid/v1",
					Model:   "m1",
				},
				Service:    a.eng,
				Broker:     a.ai.mgr.Broker(),
				HTTPClient: client,
			})

			r16StartPluginWorkflow(a, workflow.ModeCurrentBranch, "", false)

			select {
			case <-entered:
			case <-time.After(8 * time.Second):
				t.Fatalf("%s: workflow AI turn did not reach mock model", tc)
			}

			if tc == "auto-edit-on-branch-switch" {
				// Switch to peer during model wait, then let tool call execute.
				mustRunGitInDir(t, root, "checkout", "-q", "peer")
				close(release)
			} else {
				// Let rename hit approval card first, THEN switch to peer, THEN approve once!
				close(release)
				deadline := time.Now().Add(8 * time.Second)
				for a.ai.mgr.Broker().Pending(s.ID) == nil && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if a.ai.mgr.Broker().Pending(s.ID) == nil {
					t.Fatal("expected workspace_rename_path to block on approval card")
				}
				mustRunGitInDir(t, root, "checkout", "-q", "peer")
				if !a.ai.mgr.Broker().Resolve(s.ID, ai.DecisionAllowOnce) {
					t.Fatal("failed to resolve approval card")
				}
			}

			r15TestPumpUI(t, q, func() bool {
				return a.plugins.wfRun.Done && h.Scheduler().Holder(root) == "" && !a.ai.mgr.AnyRunning()
			})

			if got := strings.TrimSpace(r15TestReadFile(filepath.Join(root, "value.txt"))); got != "old" {
				t.Fatalf("%s: value.txt was mutated on wrong branch: got %q, want old", tc, got)
			}
			if r17FileExists(filepath.Join(root, "moved.txt")) {
				t.Fatalf("%s: moved.txt was created on wrong branch!", tc)
			}
			if a.plugins.wfRun.Stage != workflow.StageFailed || a.plugins.wfRun.CheckOK {
				t.Fatalf("%s: expected StageFailed + CheckOK=false, got stage=%s checkOK=%v err=%q",
					tc, a.plugins.wfRun.Stage, a.plugins.wfRun.CheckOK, a.plugins.wfRun.Err)
			}
		})
	}
}

func TestR18PublishedTestReportPinAndCanceledVetBanner(t *testing.T) {
	t.Run("worktree-replaced-clears-last-test-report", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "repo")
		r15TestInitRepo(t, root)
		mark := filepath.Join(base, "wt-ran")
		r17WriteSignalModule(t, root, mark, "", "", false)

		a, _, _, s := r16PluginTestApp(t, root)
		q := r15TestUIQueue(t, a)
		r := newR17RouteRecorder(t)
		r.register(a, s.BackendID, "primary")
		close(r.release)

		r16StartPluginWorkflow(a, workflow.ModeWorktree, "task-r18-wt", true)
		r15TestPumpUI(t, q, func() bool { return a.plugins.wfRun.Done })
		if a.plugins.wfRun.Stage != workflow.StageReviewReady || !a.plugins.wfRun.CheckOK {
			t.Fatalf("worktree workflow failed: stage=%s checkOK=%v err=%q", a.plugins.wfRun.Stage, a.plugins.wfRun.CheckOK, a.plugins.wfRun.Err)
		}
		if rep := a.eng.LastTestReport(); rep == nil || !rep.PassedVerificationGate() {
			t.Fatalf("expected cached passing report immediately after worktree workflow, got %+v", rep)
		}

		wt := r17FindWorktreeForBranch(t, root, "task-r18-wt")
		if err := os.Rename(wt, wt+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(wt, 0o755); err != nil {
			t.Fatal(err)
		}
		if rep := a.eng.LastTestReport(); rep != nil {
			t.Fatalf("expected Engine.LastTestReport() == nil after worktree replaced, got %+v", rep)
		}
	})

	t.Run("cancel-vet-shows-canceled-banner-without-jira-button", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the vet gate is a shell script, which Windows cannot run as -toolexec")
		}
		base := t.TempDir()
		root := filepath.Join(base, "repo")
		r15TestInitRepo(t, root)
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/r18banner\n\ngo 1.22\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package r18banner\n\nfunc V() int { return 1 }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mustRunGitInDir(t, root, "add", "-A")
		mustRunGitInDir(t, root, "commit", "-m", "add module")

		startMark := filepath.Join(base, "vet.started")
		releaseGate := filepath.Join(base, "vet.release")
		toolexecBin := filepath.Join(base, "toolexec.sh")
		wrapper := fmt.Sprintf(`#!/bin/sh
TOOL="$1"
shift
"$TOOL" "$@"
RC=$?
case "$TOOL" in
  *vet)
    if [ ! -f "%s" ]; then
      : > "%s"
      while [ ! -f "%s" ]; do
        sleep 0.01
      done
    fi
    ;;
esac
exit $RC
`, startMark, startMark, releaseGate)
		if err := os.WriteFile(toolexecBin, []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GOFLAGS", "-toolexec="+toolexecBin)

		a, h, _, s := r16PluginTestApp(t, root)
		q := r15TestUIQueue(t, a)
		r := newR17RouteRecorder(t)
		r.register(a, s.BackendID, "primary")
		close(r.release)

		a.plugins.wfModal.Spec = &godeplugin.WorkflowLaunchSpec{
			Title:        "r18 vet banner",
			Prompt:       "noop",
			IssueKey:     "DEMO-18",
			PostActionID: "jira.comment",
		}
		a.plugins.wfModal.Mode = workflow.ModeCurrentBranch
		a.plugins.wfModal.RunVet = true
		a.plugins.wfModal.RunTests = false
		a.plugins.wfModal.TestPackage = "./..."
		a.plugins.wfModal.MaxFixRounds = 0
		a.plugins.wfModal.Open = true
		a.launchPluginWorkflow()
		r15TestPumpUI(t, q, func() bool { return a.plugins.wfRun.Done || r17FileExists(startMark) })
		if !r17FileExists(startMark) {
			_ = os.WriteFile(releaseGate, []byte("go"), 0o600)
			t.Fatalf("vet wrapper did not start (stage=%s err=%q)", a.plugins.wfRun.Stage, a.plugins.wfRun.Err)
		}

		// Cancel via the live progress banner cancel callback.
		a.plugins.wfRun.cancel()
		r15TestPumpUI(t, q, func() bool {
			return a.plugins.wfRun.Done && h.Scheduler().Holder(root) == "" && !a.ai.mgr.AnyRunning()
		})
		_ = os.WriteFile(releaseGate, []byte("go"), 0o600)

		if a.plugins.wfRun.Stage != workflow.StageCanceled || a.plugins.wfRun.Err == "" {
			t.Fatalf("expected StageCanceled + non-empty Err, got stage=%s checkOK=%v err=%q",
				a.plugins.wfRun.Stage, a.plugins.wfRun.CheckOK, a.plugins.wfRun.Err)
		}
		tt := ui.NewTester(func(c *ui.Context) {
			a.pluginWorkflowProgressBanner(c, a.activePalette(c))
		}, 900, 120)
		tt.Frame()
		texts := strings.Join(tt.Texts(), " | ")
		if strings.Contains(texts, "待审阅") || strings.Contains(texts, "Review Ready") {
			t.Fatalf("canceled vet banner must NOT show Review Ready: %q", texts)
		}
		if strings.Contains(texts, "回写 Jira 评论") || strings.Contains(texts, "Post to Jira") {
			t.Fatalf("canceled vet banner must NOT show Jira writeback button: %q", texts)
		}
		if !strings.Contains(texts, "已取消") && !strings.Contains(texts, "Canceled") {
			t.Fatalf("canceled vet banner must show Canceled badge: %q", texts)
		}
	})
}
