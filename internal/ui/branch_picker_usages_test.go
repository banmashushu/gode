package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/git"
)

func runGitForUI(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	// Ensure non-bare test repositories always carry explicit local user.name/email
	// so app-initiated git commit/amend/rebase/stash commands succeed on clean
	// Linux and Windows CI runners without global git config.
	if len(args) > 0 && args[0] == "init" {
		bare := false
		for _, a := range args[1:] {
			if a == "--bare" {
				bare = true
				break
			}
		}
		if !bare {
			if err := appendTestGitConfig(dir, "\n[user]\n\tname = Tester\n\temail = test@example.com\n"); err != nil {
				t.Fatalf("append test git config failed: %v", err)
			}
		}
	}
}

func TestBranchPickerTreeSelectsWithoutCheckoutAndOpensActions(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGitForUI(t, ws, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "main.go")
	runGitForUI(t, ws, "commit", "-m", "init")

	// Create a long branch name and a slash-grouped branch matching real repos.
	longName := "YAAS-22907-YAAS-24261-merge-transfer-events"
	runGitForUI(t, ws, "branch", longName)
	runGitForUI(t, ws, "checkout", "-b", "YAAS-6205/employees_expand")
	if err := os.WriteFile(filepath.Join(ws, "expand.go"), []byte("package main\n\nfunc expand() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "expand.go")
	runGitForUI(t, ws, "commit", "-m", "add expand")
	runGitForUI(t, ws, "checkout", "main")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.openFileTab(filepath.Join(ws, "main.go"))

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	app.openBranchPickerModal()
	tt.Frame()

	// Prefix folder YAAS-6205 and leaf employees_expand should be grouped in the tree.
	if !tt.HasText("YAAS-6205") || !tt.HasText("employees_expand") {
		t.Fatalf("expected prefix-grouped branch tree YAAS-6205 / employees_expand in branch picker")
	}

	// Clicking a branch MUST NOT directly switch branches — it opens the right-hand IDEA action pane.
	if err := tt.Click("employees_expand"); err != nil {
		t.Fatalf("click employees_expand: %v", err)
	}
	tt.Frame()
	if app.gitStatus.Branch != "main" {
		t.Fatalf("clicking a branch must not checkout directly; active branch became %q", app.gitStatus.Branch)
	}
	if app.branchPickerSelected != "YAAS-6205/employees_expand" {
		t.Fatalf("expected branchPickerSelected=YAAS-6205/employees_expand, got %q", app.branchPickerSelected)
	}
	for _, wantAction := range []string{"检出分支 (Checkout)", "重命名分支...", "与 'main' 对比差异", "删除本地分支 (Delete)"} {
		if !tt.HasText(wantAction) {
			t.Fatalf("expected IDEA branch action %q in action pane", wantAction)
		}
	}

	// Compare with Current opens a read-only diffTabCompareRefs tab showing expand.go.
	app.compareBranchWithCurrent("YAAS-6205/employees_expand")
	tt.Frame()
	if app.page != 1 || !strings.HasPrefix(app.activeDiffKey, "diff:cmpref:") {
		t.Fatalf("expected compare diff tab active, page=%d activeDiffKey=%q", app.page, app.activeDiffKey)
	}
	var foundExpand bool
	for _, dt := range app.diffTabs {
		if dt.Key == app.activeDiffKey {
			for _, f := range dt.MultiFiles {
				if f.RelPath == "expand.go" {
					foundExpand = true
				}
			}
		}
	}
	if !foundExpand {
		t.Fatalf("expected expand.go in branch compare diff tab")
	}

	// Global Rename Branch modal opens cleanly even when bottom Git Log is closed.
	app.showBottom = false
	app.openRenameBranchModal(longName)
	tt.Frame()
	if !tt.HasText("重命名分支") || !tt.HasText("原分支名: "+longName) {
		t.Fatalf("expected global Rename Branch modal to render cleanly")
	}
	app.branchRenameOpen = false
	tt.Frame()
}

func TestUsagesModalLongSnippetsRenderSingleLineCleanly(t *testing.T) {
	t.Parallel()
	if got := normalizeSingleLineSnippet("\tcontroller.ResponseJSON(c,\n\t\tresponse.OrderDetailResponseFrom(a, b))\n"); got != "controller.ResponseJSON(c, response.OrderDetailResponseFrom(a, b))" {
		t.Fatalf("normalizeSingleLineSnippet unexpected result: %q", got)
	}
	if got := trimSnippetPrefix("veryLongPrefixExpressionBeforeSymbolCall.", 12); !strings.HasPrefix(got, "…") || len([]rune(got)) != 13 {
		t.Fatalf("trimSnippetPrefix unexpected result: %q", got)
	}

	ws := t.TempDir()
	f := filepath.Join(ws, "order.go")
	if err := os.WriteFile(f, []byte("package v3\n\nfunc OrderDetailResponseFrom() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.usagesOpen = true
	app.usagesSymbol = "OrderDetailResponseFrom"
	app.usagesItems = []engine.UsageItem{
		{
			Kind: "call",
			Location: engine.LocationInfo{
				Path:    f,
				RelPath: "pkg/controller/v3/order.go",
				Line:    195,
				Preview: "\tcontroller.ResponseJSON(c, response.OrderDetailResponseFrom(orderDetail, refunds, depositNo, extraArg))",
			},
		},
		{
			Kind: "test",
			Location: engine.LocationInfo{
				Path:    f,
				RelPath: "pkg/controller/v3/order_test.go",
				Line:    102,
				Preview: "if got := OrderDetailResponseFrom(tt.args.order, tt.args.onlineOrderRefunds, \"\"); !reflect.DeepEqual(got, tt.want) {",
			},
		},
		{
			Kind: "decl",
			Location: engine.LocationInfo{
				Path:    f,
				RelPath: "pkg/controller/v3/order.go",
				Line:    211,
				Preview: "func OrderDetailResponseFrom(order *model.Order, refunds []model.OnlineOrderRefund, depositNo string)",
			},
		},
	}

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	if !tt.HasText("OrderDetailResponseFrom") || !tt.HasText("3 处用法") {
		t.Fatalf("expected usages modal header and symbol to render")
	}
	// Navigate down and toggle test filter
	tt.Key(0, ui.KeyDown)
	tt.Frame()
	if app.usagesSelIdx != 1 {
		t.Fatalf("expected Down key to advance usagesSelIdx to 1, got %d", app.usagesSelIdx)
	}
	app.usagesFilter = "test"
	tt.Frame()
	if !tt.HasText("order_test.go") {
		t.Fatalf("expected filtered test usage row")
	}
}

func TestIdeaMergeDialogLongLinesCollapseNavigationAndInlineEdit(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGitForUI(t, ws, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "init.go"), []byte("package worker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "init.go")
	runGitForUI(t, ws, "commit", "-m", "init")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	ctxLines := make([]string, 20)
	for i := range ctxLines {
		ctxLines[i] = "\tofflinePaymentWebhookMonitorHandler handler.OfflinePaymentWebhookMonitorHandler"
	}
	mf := &git.MergeFile{
		RelPath:     "cmd/worker/init.go",
		OursLabel:   "PB-staging-01",
		TheirsLabel: "YAAS-22907-YAAS-24261-merge-transfer-events",
		Hunks: []git.MergeHunk{
			{
				Kind:        "conflict",
				CtxBefore:   ctxLines,
				Left:        []string{"\tfailTimeCardPhotoUploadHandler handler.FailTimeCardPhotoUploadHandler"},
				Right:       []string{"\tdeactivateTextPaymentLinkHandler handler.DeactivateTextPaymentLinkHandler", "\tsettleTextPaymentSessionHandler handler.SettleTextPaymentSessionHandler"},
				LeftState:   git.SidePending,
				RightState:  git.SidePending,
				ResultLines: nil,
			},
			{
				Kind:        "left_add",
				CtxBefore:   []string{"\ta := 1", "\tb := 2"},
				Left:        []string{"\tc := 3"},
				LeftState:   git.SidePending,
				RightState:  git.SideNone,
				ResultLines: nil,
			},
		},
		CtxAfter: []string{"}"},
	}

	app.ideaMergeOpen = true
	app.ideaMergeRelPath = mf.RelPath
	app.ideaMergeFile = mf
	app.ideaMergeInitial = cloneMergeHunks(mf.Hunks)

	st := app.ideaMergeState()
	plan := buildMergeLayoutPlan(mf, st, 23, 7.5)
	if len(plan.ctxBefore[0].folded) == 0 {
		t.Fatalf("expected 20 unchanged context lines to fold by default")
	}
	if plan.lMinW <= 450 {
		t.Fatalf("expected horizontal min width > 450 for long Go lines, got %.1f", plan.lMinW)
	}

	tt := ui.NewTester(app.view, 1400, 860)
	tt.Frame()
	if !tt.HasText("1 处冲突 · 1 处非冲突变更") {
		t.Fatalf("expected merge header conflict/simple counts")
	}
	if !tt.HasText("冲突 1/1") {
		t.Fatalf("expected conflict navigation counter 冲突 1/1")
	}
	if !tt.HasText("↕ 展开") {
		t.Fatalf("expected collapsed unchanged-lines bar")
	}

	// Sequential accept both sides on the conflict + verify inline edit mode toggles cleanly.
	app.ideaMergeApplySide(0, "left", "accept")
	app.ideaMergeApplySide(0, "right", "accept")
	tt.Frame()
	if len(mf.Hunks[0].ResultLines) != 3 {
		t.Fatalf("expected 3 combined result lines, got %d", len(mf.Hunks[0].ResultLines))
	}
	st.editHunk = 0
	st.editLine = 0
	tt.Frame()
	st.editHunk = -1
	st.editLine = -1
	tt.Frame()
}

func TestGitOpProgressIndicatorAndCompletionToast(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGitForUI(t, ws, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "a.go")
	runGitForUI(t, ws, "commit", "-m", "init")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.showSidebar = true
	app.sidebarTab = 2

	// While an op is in flight, both Status Bar and Git Sidebar render the live progress indicator.
	opID := app.beginGitOp("Git Pull")
	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()
	if !tt.HasText("Git Pull...") {
		t.Fatalf("expected live progress indicator 'Git Pull...' in UI while Git op is active")
	}
	app.endGitOp(opID)
	tt.Frame()
	if tt.HasText("Git Pull...") {
		t.Fatalf("expected progress indicator to clear after Git op ends")
	}

	// Completing a Git op emits a success toast; failing emits an error toast.
	app.pendingToasts = nil
	app.runGitOp("Git Fetch", func(context.Context) error { return nil })
	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type != "success" {
		t.Fatalf("expected success toast after runGitOp succeeds, got %+v", app.pendingToasts)
	}
	app.pendingToasts = nil
	app.runGitOp("Git Push", func(context.Context) error { return errors.New("rejected") })
	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type != "error" {
		t.Fatalf("expected error toast after runGitOp fails, got %+v", app.pendingToasts)
	}
}

func TestGitAutoFetchDefaultsSilentRefreshAndSettingsUI(t *testing.T) {
	t.Parallel()
	// 1. Default settings enable Git auto-fetch every 3 minutes (180s).
	def := config.Default()
	if !def.GitAutoFetch || def.EffectiveGitAutoFetchIntervalSec() != 180 {
		t.Fatalf("expected default GitAutoFetch=true and interval=180s, got %v / %ds", def.GitAutoFetch, def.EffectiveGitAutoFetchIntervalSec())
	}

	// 2. Real bare remote + clone: silent auto-fetch picks up remote commits & updates Behind count with ZERO toasts.
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	work := filepath.Join(tmp, "work")

	runGitForUI(t, tmp, "init", "--bare", bare)
	runGitForUI(t, tmp, "clone", bare, seed)
	runGitForUI(t, seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, seed, "add", "a.txt")
	runGitForUI(t, seed, "commit", "-m", "v1")
	runGitForUI(t, seed, "push", "-u", "origin", "main")
	runGitForUI(t, tmp, "clone", "-b", "main", bare, work)

	// Advance remote with a new commit + a new remote branch.
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, seed, "add", "a.txt")
	runGitForUI(t, seed, "commit", "-m", "v2")
	runGitForUI(t, seed, "push", "origin", "main")
	runGitForUI(t, seed, "checkout", "-b", "feat/remote-auto")
	runGitForUI(t, seed, "push", "-u", "origin", "feat/remote-auto")

	eng, err := engine.New(work, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.refreshGit()
	if app.gitStatus.Behind != 0 {
		t.Fatalf("expected Behind=0 before fetch, got %d", app.gitStatus.Behind)
	}

	app.pendingToasts = nil
	fetched, err := app.runSilentAutoFetchOnce()
	if err != nil || !fetched {
		t.Fatalf("runSilentAutoFetchOnce failed: fetched=%v err=%v", fetched, err)
	}
	if len(app.pendingToasts) != 0 {
		t.Fatalf("silent auto-fetch must NOT emit any toast, got %+v", app.pendingToasts)
	}
	if app.gitStatus.Behind != 1 {
		t.Fatalf("expected Behind=1 after silent auto-fetch, got %d", app.gitStatus.Behind)
	}
	foundRemote := false
	for _, rb := range app.gitRemoteBranches {
		if rb.Name == "origin/feat/remote-auto" {
			foundRemote = true
		}
	}
	if !foundRemote {
		t.Fatalf("expected origin/feat/remote-auto in gitRemoteBranches after silent auto-fetch: %+v", app.gitRemoteBranches)
	}

	// 3. Settings -> Git page renders Auto-Fetch switch & interval controls, and changes persist.
	app.openSettings("git")
	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	if !tt.HasText("后台定时自动 Fetch") || !tt.HasText("3 分钟") || !tt.HasText("5 分钟") {
		t.Fatalf("expected Git Auto-Fetch switch and interval options in Settings -> Git")
	}
	if err := tt.Click("5 分钟"); err != nil {
		t.Fatalf("click 5 分钟: %v", err)
	}
	tt.Frame()
	if app.cfg.GitAutoFetchIntervalSec != 300 {
		t.Fatalf("expected interval updated to 300s, got %d", app.cfg.GitAutoFetchIntervalSec)
	}
	reloaded := config.Load(cfgPath)
	if !reloaded.GitAutoFetch || reloaded.GitAutoFetchIntervalSec != 300 {
		t.Fatalf("expected persisted GitAutoFetch=true/300s, got %v/%ds", reloaded.GitAutoFetch, reloaded.GitAutoFetchIntervalSec)
	}

	// 4. Repo with NO remote configured returns fetched=false, err=nil silently (zero toasts).
	noRemoteDir := t.TempDir()
	runGitForUI(t, noRemoteDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(noRemoteDir, "local.txt"), []byte("only local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, noRemoteDir, "add", "local.txt")
	runGitForUI(t, noRemoteDir, "commit", "-m", "local init")
	app.setActiveGitRoot(noRemoteDir)
	app.pendingToasts = nil
	fetched, err = app.runSilentAutoFetchOnce()
	if fetched || err != nil {
		t.Fatalf("expected no-remote repo to skip fetch cleanly, got fetched=%v err=%v", fetched, err)
	}
	if len(app.pendingToasts) != 0 {
		t.Fatalf("expected 0 toasts for no-remote repo, got %+v", app.pendingToasts)
	}

	// 5. Offline / unreachable remote fails silently without toasts, statusMsg noise, or active op spinner.
	runGitForUI(t, noRemoteDir, "remote", "add", "origin", filepath.Join(tmp, "does-not-exist.git"))
	app.statusMsg = "keep-clean"
	app.pendingToasts = nil
	fetched, err = app.runSilentAutoFetchOnce()
	if !fetched || err == nil {
		t.Fatalf("expected unreachable remote to return (true, err), got (%v, %v)", fetched, err)
	}
	if len(app.pendingToasts) != 0 {
		t.Fatalf("offline auto-fetch must NOT emit toasts, got %+v", app.pendingToasts)
	}
	if app.statusMsg != "keep-clean" {
		t.Fatalf("offline auto-fetch must NOT overwrite statusMsg, got %q", app.statusMsg)
	}
	if len(app.activeGitOps()) != 0 {
		t.Fatalf("offline auto-fetch must NOT leave activeGitOps, got %+v", app.activeGitOps())
	}

	// 6. Switching repo cancels any in-flight auto-fetch context and bumps generation cleanly.
	canceled := false
	gitAutoFetchMu.Lock()
	gitAutoFetchStates[app] = &gitAutoFetchState{
		gen:     42,
		running: true,
		cancel:  func() { canceled = true },
	}
	gitAutoFetchMu.Unlock()
	app.setActiveGitRoot(work)
	if !canceled {
		t.Fatalf("expected setActiveGitRoot to cancel prior repo's in-flight auto-fetch")
	}
	gitAutoFetchMu.Lock()
	gotGen := gitAutoFetchStates[app].gen
	gotRunning := gitAutoFetchStates[app].running
	gitAutoFetchMu.Unlock()
	if gotGen <= 42 || gotRunning {
		t.Fatalf("expected generation bumped (>42) and running=false after repo switch, got gen=%d running=%v", gotGen, gotRunning)
	}
}

func TestDiffViewLongLinesHorizontalScrollSplitAndInline(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	longLeft := "// resetStreamDspUnbound 处理某个渠道在 Stream 侧被解绑/删除：门店下的绑定信息失效且需要及时清理本地状态"
	longRight := "func (svc *StreamSvcImpl) markStreamDspPollingExpired(ctx context.Context, restaurantID int64, record *model.StreamDspRecord) (*model.StreamDspRecord, error) {"

	res := &git.FileDiffResult{
		RelPath: "pkg/service/stream.go",
		Added:   2,
		Deleted: 1,
		Hunks: []git.DiffHunk{
			{
				Header:   "@@ -492,3 +492,4 @@",
				OldStart: 493,
				OldCount: 1,
				NewStart: 492,
				NewCount: 2,
				Kind:     "mod",
				CtxBefore: []git.DiffLine{
					{Num: 491, Text: "}"},
				},
				LeftLines: []git.DiffLine{
					{Num: 493, Text: longLeft},
				},
				RightLines: []git.DiffLine{
					{Num: 492, Text: "// markStreamDspPollingExpired 处理 Stream 侧仍在激活中、但本地轮询已经超时的状态回滚逻辑"},
					{Num: 493, Text: longRight},
				},
				CtxAfter: []git.DiffLine{
					{Num: 494, Text: "\treturn record, nil"},
				},
			},
		},
	}

	dt := &diffTab{
		Key:           "file:pkg/service/stream.go",
		Kind:          diffTabFile,
		Title:         "stream.go",
		RelPath:       res.RelPath,
		Result:        res,
		ExpandedGaps:  make(map[string]bool),
		SelectedLines: map[string]map[int]bool{"0": {0: true}},
	}
	app.diffTabs = []*diffTab{dt}
	app.activeDiffKey = dt.Key
	app.page = 0

	plans, _, _ := app.planFileDiffLayout(dt, res, false, false)
	leftW, rightW := estimateDiffPaneWidths(res, plans, 8.0)
	if leftW < 650 {
		t.Fatalf("expected generous horizontal width for long CJK left line, got %.1f", leftW)
	}
	if rightW < 900 {
		t.Fatalf("expected generous horizontal width for long Go signature right line, got %.1f", rightW)
	}
	inlineW := estimateHunkInlineWidth(res.Hunks[0], 8.0)
	if inlineW < 900 {
		t.Fatalf("expected generous inline horizontal width for long Go signature, got %.1f", inlineW)
	}

	// Render Split view (with and without GutterBlame + active line selection bar) and Inline view.
	tt := ui.NewTester(app.view, 1280, 820)
	app.diffLayout = 0
	app.cfg.GutterBlame = false
	tt.Frame()
	tt.Frame() // second frame exercises Bounds().W stabilization

	app.cfg.GutterBlame = true
	tt.Frame()

	app.diffLayout = 1
	tt.Frame()
	tt.Frame()
}

func TestComputeAnchoredCardLayout(t *testing.T) {
	t.Parallel()
	// Normal position: cleanly below anchor.BottomY & slightly left of X
	x, y, cardW, maxH := computeAnchoredCardLayout(
		popupAnchor{X: 300, TopY: 162, BottomY: 180, Valid: true},
		700, 220, 1400, 900, 38, 36,
	)
	if x != 276 || y != 186 || cardW != 700 || maxH != 812 {
		t.Fatalf("normal layout = (x=%.1f, y=%.1f, w=%.1f, maxH=%.1f), want (276, 186, 700, 812)", x, y, cardW, maxH)
	}
	// Right-edge clamp: stays inside window with 12px margin
	x, _, cardW, _ = computeAnchoredCardLayout(
		popupAnchor{X: 1360, TopY: 200, BottomY: 218, Valid: true},
		700, 220, 1400, 900, 38, 36,
	)
	if x+cardW > 1400-12 {
		t.Fatalf("right edge clipped: x=%.1f w=%.1f (winW=1400)", x, cardW)
	}
	// Bottom-edge flip cleanly ABOVE anchor.TopY (does not cover caret line!)
	_, y, _, _ = computeAnchoredCardLayout(
		popupAnchor{X: 320, TopY: 762, BottomY: 780, Valid: true},
		700, 220, 1400, 900, 38, 36,
	)
	if y != 536 {
		t.Fatalf("bottom-flipped y = %.1f, want 536 (762-6-220)", y)
	}
	// Top-edge + narrow window clamp: card shrinks to fit width and stays below titlebar inset
	x, y, cardW, maxH = computeAnchoredCardLayout(
		popupAnchor{X: 10, TopY: 20, BottomY: 38, Valid: true},
		700, 320, 560, 400, 38, 36,
	)
	if x < 12 || x+cardW > 560-12 || y < 44 || y+min(320, maxH) > 400-44 {
		t.Fatalf("narrow/short viewport clipped: x=%.1f y=%.1f w=%.1f maxH=%.1f", x, y, cardW, maxH)
	}
}

func TestUsagesModalFollowsMouseAndKeyboardFollowsCaret(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	f := filepath.Join(ws, "main.go")
	if err := os.WriteFile(f, []byte("package main\n\nconst RequestIDKey = \"rid\"\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.openFileTab(f)

	tt := ui.NewTester(app.view, 1400, 900)
	tt.SetTitleBar(ui.TitleBar{Height: 38, Left: 76})
	tt.Frame()
	tt.Frame() // populate lastEditorRect from previous frame's Bounds()

	// 1. Mouse-triggered anchor follows pointer (180, 140)
	tt.Move(180, 140)
	tt.Frame()
	ptrAnc := app.capturePointerAnchor(app.currentTab().doc, 0)
	if !ptrAnc.Valid || ptrAnc.X != 180 {
		t.Fatalf("capturePointerAnchor = %+v, want X=180", ptrAnc)
	}
	app.usagesOpen = true
	app.usagesSymbol = "RequestIDKey"
	app.usagesAnchor = ptrAnc
	app.usagesItems = []engine.UsageItem{{
		Kind:     "call",
		Location: engine.LocationInfo{Path: f, RelPath: "main.go", Line: 3, Preview: `const RequestIDKey = "rid"`},
	}}
	tt.Frame()
	rect, found := tt.Find("RequestIDKey")
	if !found || rect.X > 260 || rect.Y > 240 {
		t.Fatalf("expected mouse-anchored usages modal near (180, 140), found=%v rect=%+v", found, rect)
	}

	// Clicking backdrop outside the anchored card dismisses cleanly!
	tt.ClickAt(1250, 760)
	tt.Frame()
	if app.usagesOpen {
		t.Fatal("expected clicking outside anchored usages modal to close it")
	}

	// 2. Keyboard-triggered anchor follows EDITOR CARET even when mouse is parked far away in bottom-right corner!
	tab := app.currentTab()
	tab.editor.GoTo(editor.Pos{Line: 2, Col: 6}) // line 3 (`const RequestIDKey`) near top of editor
	tt.Move(1350, 840)                           // park mouse far away at bottom-right!
	tt.Frame()

	caretAnc := app.captureCaretAnchor(tab.doc, tab.editor.Cursor())
	if !caretAnc.Valid {
		t.Fatalf("expected valid caret anchor, lastEditorRect=%+v", app.lastEditorRect)
	}
	if caretAnc.X > 900 || caretAnc.BottomY > 400 {
		t.Fatalf("expected keyboard caret anchor near top-left editor line (NOT mouse 1350,840), got %+v", caretAnc)
	}

	// 3. Even if anchored directly at bottom-right edge (1390, 880), the rendered card stays 100% inside window!
	app.usagesOpen = true
	app.usagesAnchor = popupAnchor{X: 1390, TopY: 860, BottomY: 880, Valid: true}
	app.usagesItems = make([]engine.UsageItem, 9)
	for i := range app.usagesItems {
		app.usagesItems[i] = engine.UsageItem{
			Kind:     "call",
			Location: engine.LocationInfo{Path: f, RelPath: "main.go", Line: 3, Preview: `const RequestIDKey = "rid"`},
		}
	}
	tt.Frame()
	hdrRect, ok := tt.Find("9 处用法")
	if !ok {
		t.Fatalf("expected 9 usages header; texts=%v", tt.Texts())
	}
	footerRect, ok2 := tt.Find("点击或 Enter 跳转")
	if !ok2 {
		t.Fatalf("expected footer visible; texts=%v", tt.Texts())
	}
	if hdrRect.Y < 44 || footerRect.X+footerRect.W > 1400-10 || footerRect.Y+footerRect.H > 900-36 {
		t.Fatalf("expected anchored card clamped inside viewport without clipping; hdr=%+v footer=%+v", hdrRect, footerRect)
	}
}

func TestNavChoicesModalImplementationsAndParentInterfaces(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	implFile := filepath.Join(ws, "store.go")
	testFile := filepath.Join(ws, "store_test.go")
	ifaceFile := filepath.Join(ws, "iface.go")
	_ = os.WriteFile(implFile, []byte("package demo\n\ntype SQLStore struct{}\nfunc (s *SQLStore) Save() error { return nil }\n"), 0o644)
	_ = os.WriteFile(testFile, []byte("package demo\n\ntype MockStore struct{}\nfunc (m *MockStore) Save() error { return nil }\n"), 0o644)
	_ = os.WriteFile(ifaceFile, []byte("package demo\n\ntype Saver interface {\n\tSave() error\n}\n"), 0o644)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.openFileTab(ifaceFile)

	tt := ui.NewTester(app.view, 1400, 900)
	tt.Frame()
	tt.Move(220, 190)
	tt.Frame()

	// 1. Multiple implementations modal (replaces old bottom navChoicesPane!)
	anchor := app.capturePointerAnchor(app.currentTab().doc, 0)
	app.openNavChoices("Save", false, []engine.NavChoice{
		{Kind: "impl", Location: engine.LocationInfo{Path: implFile, RelPath: "store.go", Line: 4, Col: 1, Preview: "func (s *SQLStore) Save() error { return nil }"}},
		{Kind: "test", Location: engine.LocationInfo{Path: testFile, RelPath: "store_test.go", Line: 4, Col: 1, Preview: "func (m *MockStore) Save() error { return nil }"}},
		{Kind: "interface", Location: engine.LocationInfo{Path: ifaceFile, RelPath: "iface.go", Line: 4, Col: 1, Preview: "Save() error"}},
	}, anchor)
	tt.Frame()

	if !tt.HasText("3 个接口实现") || !tt.HasText("生产 1") || !tt.HasText("测试 1") || !tt.HasText("接口 1") {
		t.Fatalf("expected unified floating implementations modal with filters; texts=%v", tt.Texts())
	}
	if tt.HasText("点击跳转，Esc 关闭") {
		t.Fatal("legacy bottom navChoicesPane should be completely removed")
	}
	// Verify anchored position near (220, 190), NOT centered!
	if rect, ok := tt.Find("3 个接口实现"); !ok || rect.X > 360 || rect.Y > 280 {
		t.Fatalf("expected navChoicesModal anchored near (220, 190), got ok=%v rect=%+v", ok, rect)
	}

	// Arrow Down selects 2nd row (store_test.go) and Enter jumps & closes!
	tt.Key(0, ui.KeyDown)
	tt.Frame()
	if app.navChoicesSelIdx != 1 {
		t.Fatalf("expected Down key to select index 1, got %d", app.navChoicesSelIdx)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if app.navChoicesOpen || len(app.navChoices) != 0 {
		t.Fatal("expected Enter to jump and close navChoicesModal")
	}
	if app.activeAbs != filepath.Clean(testFile) {
		t.Fatalf("expected active tab switched to %s, got %s", testFile, app.activeAbs)
	}

	// 2. Parent Interfaces mode (IsParentQuery == true -> "2 个父级接口" + IFACE badges + Esc dismiss)
	app.openNavChoices("Save", true, []engine.NavChoice{
		{Kind: "interface", Location: engine.LocationInfo{Path: ifaceFile, RelPath: "iface.go", Line: 4, Col: 1, Preview: "Save() error"}},
		{Kind: "interface", Location: engine.LocationInfo{Path: ifaceFile, RelPath: "iface.go", Line: 3, Col: 1, Preview: "type Saver interface {"}},
	}, popupAnchor{X: 260, TopY: 200, BottomY: 220, Valid: true})
	tt.Frame()
	if !tt.HasText("2 个父级接口") || !tt.HasText("IFACE") {
		t.Fatalf("expected parent interface header and IFACE badges; texts=%v", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.navChoicesOpen || len(app.navChoices) != 0 {
		t.Fatal("expected Esc to close parent-interface modal")
	}
}

func TestUsagesAndNavChoicesTypeFilterAndTabCycle(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	prodFile := filepath.Join(ws, "order.go")
	testFile := filepath.Join(ws, "order_test.go")
	ifaceFile := filepath.Join(ws, "iface.go")
	_ = os.WriteFile(prodFile, []byte("package demo\n\ntype OrderStore struct{}\nfunc (s *OrderStore) Save() error { return nil }\n"), 0o644)
	_ = os.WriteFile(testFile, []byte("package demo\n\ntype MockOrderStore struct{}\nfunc (m *MockOrderStore) Save() error { return nil }\n"), 0o644)
	_ = os.WriteFile(ifaceFile, []byte("package demo\n\ntype OrderSaver interface {\n\tSave() error\n}\n"), 0o644)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.openFileTab(ifaceFile)

	tt := ui.NewTester(app.view, 1400, 900)
	tt.Frame()

	// 1. usagesModal: direct typing filters immediately + Tab / Shift+Tab cycles category pills!
	app.usagesOpen = true
	app.usagesSymbol = "Save"
	app.usagesFilter = "all"
	app.usagesQuery = ""
	app.usagesAnchor = popupAnchor{X: 260, TopY: 160, BottomY: 180, Valid: true}
	app.usagesItems = []engine.UsageItem{
		{Kind: "call", Location: engine.LocationInfo{Path: prodFile, RelPath: "pkg/order.go", Line: 4, Col: 1, Preview: "OrderStore.Save(ctx)"}},
		{Kind: "test", Location: engine.LocationInfo{Path: testFile, RelPath: "pkg/order_test.go", Line: 4, Col: 1, Preview: "MockOrderStore.Save(t)"}},
		{Kind: "decl", Location: engine.LocationInfo{Path: ifaceFile, RelPath: "pkg/iface.go", Line: 4, Col: 1, Preview: "Save() error"}},
	}
	tt.Frame()

	// Direct typing without clicking the input filters immediately (auto-focused)!
	tt.Type("order")
	tt.Frame()
	if app.usagesQuery != "order" {
		t.Fatalf("expected auto-focused usages filter input to capture 'order', got %q", app.usagesQuery)
	}
	if len(app.filteredUsages()) != 2 || !tt.HasText("2/3 处用法") || tt.HasText("Save() error") {
		t.Fatalf("expected keyword 'order' to filter to 2/3 usages; count=%d texts=%v", len(app.filteredUsages()), tt.Texts())
	}

	// Tab cycles category pills: all -> call -> test -> all; Shift+Tab cycles backwards!
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if app.usagesFilter != "call" || len(app.filteredUsages()) != 1 {
		t.Fatalf("after 1st Tab: filter=%q count=%d, want call/1", app.usagesFilter, len(app.filteredUsages()))
	}
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if app.usagesFilter != "test" || len(app.filteredUsages()) != 1 {
		t.Fatalf("after 2nd Tab: filter=%q count=%d, want test/1", app.usagesFilter, len(app.filteredUsages()))
	}
	tt.Key(ui.Shift, ui.KeyTab)
	tt.Frame()
	if app.usagesFilter != "call" {
		t.Fatalf("after Shift+Tab: filter=%q, want call", app.usagesFilter)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if app.usagesOpen || app.activeAbs != filepath.Clean(prodFile) {
		t.Fatalf("expected Enter to jump to %s and close usagesModal; open=%v active=%s", prodFile, app.usagesOpen, app.activeAbs)
	}

	// 2. navChoicesModal: Tab cycles all -> impl -> test -> interface -> all + direct typing filters & Enter jumps!
	app.openNavChoices("Save", false, []engine.NavChoice{
		{Kind: "impl", Location: engine.LocationInfo{Path: prodFile, RelPath: "pkg/order.go", Line: 4, Col: 1, Preview: "func (s *OrderStore) Save() error"}},
		{Kind: "test", Location: engine.LocationInfo{Path: testFile, RelPath: "pkg/order_test.go", Line: 4, Col: 1, Preview: "func (m *MockOrderStore) Save() error"}},
		{Kind: "interface", Location: engine.LocationInfo{Path: ifaceFile, RelPath: "pkg/iface.go", Line: 4, Col: 1, Preview: "Save() error"}},
	}, popupAnchor{X: 280, TopY: 180, BottomY: 200, Valid: true})
	tt.Frame()

	for _, want := range []string{"impl", "test", "interface", "all"} {
		tt.Key(0, ui.KeyTab)
		tt.Frame()
		if app.navChoicesFilter != want {
			t.Fatalf("Tab cycle got filter=%q, want %q", app.navChoicesFilter, want)
		}
	}
	tt.Type("mock")
	tt.Frame()
	if app.navChoicesQuery != "mock" || len(app.filteredNavChoices()) != 1 || !tt.HasText("1/3 个接口实现") {
		t.Fatalf("expected direct typing 'mock' to filter to 1/3; query=%q count=%d texts=%v", app.navChoicesQuery, len(app.filteredNavChoices()), tt.Texts())
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if app.navChoicesOpen || app.activeAbs != filepath.Clean(testFile) {
		t.Fatalf("expected Enter after typing 'mock' to jump to %s and close; open=%v active=%s", testFile, app.navChoicesOpen, app.activeAbs)
	}
}

func TestGitLogHistoricalCommitFileDiffAndFullCommitDiff(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGitForUI(t, ws, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "a.go"), []byte("package main\n\nfunc A() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "b.go"), []byte("package main\n\n// B returns version.\nfunc B() string {\n\tv := \"v1\"\n\treturn v\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "a.go", "b.go")
	runGitForUI(t, ws, "commit", "-m", "initial commit")

	// Commit 2: modify a.go and b.go
	if err := os.WriteFile(filepath.Join(ws, "a.go"), []byte("package main\n\nfunc A() int { return 99 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "b.go"), []byte("package main\n\n// B returns version.\nfunc B() string {\n\tv := \"v2\"\n\treturn v\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "a.go", "b.go")
	runGitForUI(t, ws, "commit", "-m", "update a and b")

	// Commit 3: rename b.go -> b_renamed.go with 1-line edit (>80% similarity; working tree stays clean!)
	if err := os.Remove(filepath.Join(ws, "b.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "b_renamed.go"), []byte("package main\n\n// B returns version.\nfunc B() string {\n\tv := \"v3\"\n\treturn v\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "-A")
	runGitForUI(t, ws, "commit", "-m", "rename b to b_renamed")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.showSidebar = false
	app.showGitLog = true
	app.gitLogHeight = 420
	app.refreshGit()
	if len(app.gitCommits) < 3 {
		t.Fatalf("expected 3 commits in git log, got %d", len(app.gitCommits))
	}

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// Select commit 2 ("update a and b") and click b.go (which no longer exists on disk!)
	// in Changed Files -> opens read-only diffTabCommitFile!
	c2 := app.gitCommits[1]
	app.selectGitCommit(c2.SHA)
	tt.Frame()
	if len(app.gitSelectedFiles) != 2 {
		t.Fatalf("expected 2 changed files in c2, got %+v", app.gitSelectedFiles)
	}
	if err := tt.Click("b.go"); err != nil {
		t.Fatalf("click b.go in git log detail: %v", err)
	}
	tt.Frame()

	dt := app.activeDiffTab()
	if dt == nil || dt.Kind != diffTabCommitFile || dt.CommitSHA != c2.FullSHA || dt.RelPath != "b.go" {
		t.Fatalf("expected diffTabCommitFile for c2/b.go, got %+v", dt)
	}
	if dt.Result == nil || dt.Result.Added != 1 || dt.Result.Deleted != 1 {
		t.Fatalf("expected 1 added / 1 deleted line in historical commit file diff, got %+v", dt.Result)
	}
	if dt.ParentShort == "" {
		t.Fatalf("expected parent short SHA populated on commit file diff")
	}
	if tt.HasText("暂存") {
		t.Fatalf("historical commit file diff must be read-only (no Stage button)")
	}
	if !tt.HasText("整次提交") {
		t.Fatalf("expected Full Commit button in commit file diff header")
	}

	// Expanding context lines loads parent vs commit content (not HEAD vs working tree).
	app.requestDiffFileLinesForTab(dt, dt.Result)
	oldL, newL, loaded := app.peekDiffFileLinesForTab(dt, dt.Result)
	if !loaded || len(oldL) < 5 || len(newL) < 5 || !strings.Contains(strings.Join(oldL, "\n"), `"v1"`) || !strings.Contains(strings.Join(newL, "\n"), `"v2"`) {
		t.Fatalf("unexpected expanded commit lines: loaded=%v old=%v new=%v", loaded, oldL, newL)
	}

	// Click "整次提交" -> opens multi-file diffTabCommit with both a.go and b.go!
	if err := tt.Click("整次提交"); err != nil {
		t.Fatalf("click Full Commit button: %v", err)
	}
	tt.Frame()
	dtAll := app.activeDiffTab()
	if dtAll == nil || dtAll.Kind != diffTabCommit || len(dtAll.MultiFiles) != 2 {
		t.Fatalf("expected diffTabCommit with 2 files, got %+v", dtAll)
	}

	// Select commit 3 (rename commit) and click b_renamed.go in Git Log detail -> opens rename diff with OldPath="b.go"!
	c3 := app.gitCommits[0]
	app.selectGitCommit(c3.SHA)
	tt.Frame()
	if err := tt.Click("b_renamed.go"); err != nil {
		t.Fatalf("click b_renamed.go in git log detail: %v", err)
	}
	tt.Frame()
	dtRen := app.activeDiffTab()
	if dtRen == nil || dtRen.Kind != diffTabCommitFile || dtRen.OldPath != "b.go" || dtRen.RelPath != "b_renamed.go" {
		t.Fatalf("expected rename commit file diff b.go -> b_renamed.go, got %+v", dtRen)
	}
}

func TestBranchPickerSortToggleNaturalAndRecent(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGitForUI(t, ws, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForUI(t, ws, "add", "main.go")
	runGitForUI(t, ws, "commit", "-m", "init")
	runGitForUI(t, ws, "branch", "alpha")
	runGitForUI(t, ws, "branch", "hotfix/zeta")
	runGitForUI(t, ws, "branch", "YAAS-22907/z-item")
	runGitForUI(t, ws, "checkout", "-b", "YAAS-6205/a-item")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.openBranchPickerModal()

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// Default mode is "recent" (最近切换): checked-out branch YAAS-6205/a-item floats to the VERY TOP above main!
	if app.branchSortMode() != git.BranchSortRecent || !tt.HasText("最近切换") {
		t.Fatalf("expected default branch sort mode recent (最近切换), got %q", app.branchSortMode())
	}
	y6205Rect, ok1 := tt.Find("YAAS-6205")
	aItemRect, ok2 := tt.Find("a-item")
	mainRect, ok3 := tt.Find("main")
	y22907Rect, ok4 := tt.Find("YAAS-22907")
	if !ok1 || !ok2 || !ok3 || !ok4 {
		t.Fatalf("expected branch labels rendered: ok=%v,%v,%v,%v", ok1, ok2, ok3, ok4)
	}
	if y6205Rect.Y >= mainRect.Y || aItemRect.Y >= mainRect.Y {
		t.Fatalf("checked-out YAAS-6205/a-item (dirY=%.1f leafY=%.1f) should sit above main (y=%.1f)", y6205Rect.Y, aItemRect.Y, mainRect.Y)
	}
	if mainRect.Y >= y22907Rect.Y {
		t.Fatalf("previously checked-out main (y=%.1f) should sit above untouched YAAS-22907 (y=%.1f)", mainRect.Y, y22907Rect.Y)
	}

	// Switch to hotfix/zeta -> hotfix/zeta immediately jumps to the VERY TOP above YAAS-6205 and main!
	runGitForUI(t, ws, "checkout", "hotfix/zeta")
	app.refreshGit()
	tt.Frame()
	hotfixRect, okH := tt.Find("hotfix")
	zetaRect, okZ := tt.Find("zeta")
	y6205Rect, _ = tt.Find("YAAS-6205")
	mainRect, _ = tt.Find("main")
	if !okH || !okZ || hotfixRect.Y >= y6205Rect.Y || zetaRect.Y >= y6205Rect.Y || y6205Rect.Y >= mainRect.Y {
		t.Fatalf("expected recent checkout order hotfix/zeta (%.1f/%.1f) < YAAS-6205 (%.1f) < main (%.1f)", hotfixRect.Y, zetaRect.Y, y6205Rect.Y, mainRect.Y)
	}

	// Click sort toggle -> switches to "name" (名称 A-Z): current branch folder hotfix stays pinned at top,
	// main sits next, alpha before other dirs, and YAAS-6205 naturally before YAAS-22907!
	if err := tt.Click("最近切换"); err != nil {
		t.Fatalf("click sort toggle: %v", err)
	}
	tt.Frame()
	if app.branchSortMode() != git.BranchSortName || !tt.HasText("名称 A-Z") {
		t.Fatalf("expected branch sort mode name (名称 A-Z), got %q", app.branchSortMode())
	}
	hotfixRect, _ = tt.Find("hotfix")
	mainRect, _ = tt.Find("main")
	alphaRect, _ := tt.Find("alpha")
	y6205Rect, _ = tt.Find("YAAS-6205")
	y22907Rect, _ = tt.Find("YAAS-22907")
	if hotfixRect.Y >= mainRect.Y || mainRect.Y >= alphaRect.Y {
		t.Fatalf("in name sort, expected current hotfix (%.1f) < main (%.1f) < alpha (%.1f)", hotfixRect.Y, mainRect.Y, alphaRect.Y)
	}
	if y6205Rect.Y >= y22907Rect.Y {
		t.Fatalf("in natural name sort, expected YAAS-6205 (%.1f) above YAAS-22907 (%.1f)", y6205Rect.Y, y22907Rect.Y)
	}
}

func TestUsagesModalAndPanelVirtualizationAndLazyPreview(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	targetPath := filepath.Join(ws, "pkg", "caller_0000.go")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		t.Fatal(err)
	}
	targetSrc := "package pkg\n\nfunc run0() {\n\t// before-context-line\n\tProcessOrder(42)\n\t// after-context-line\n}\n"
	if err := os.WriteFile(targetPath, []byte(targetSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	const total = 2000
	items := make([]engine.UsageItem, total)
	for i := 0; i < total; i++ {
		kind := "call"
		name := fmt.Sprintf("caller_%04d.go", i)
		path := filepath.Join(ws, "pkg", name)
		line := 10 + (i % 50)
		if i == 0 {
			path = targetPath
			line = 5
		} else if i == total-1 {
			kind = "decl"
			name = fmt.Sprintf("decl_%04d.go", i)
			path = filepath.Join(ws, "pkg", name)
		} else if i >= 1500 {
			kind = "test"
			name = fmt.Sprintf("caller_%04d_test.go", i)
			path = filepath.Join(ws, "pkg", name)
		}
		items[i] = engine.UsageItem{
			Kind: kind,
			Location: engine.LocationInfo{
				Path:    path,
				RelPath: "pkg/" + name,
				Line:    line,
				Col:     2,
				Preview: fmt.Sprintf("ProcessOrder(%d)", i),
			},
			// Intentionally nil to verify lazy on-demand preview loading!
			Preview: nil,
		}
	}

	app.usagesOpen = true
	app.usagesSymbol = "ProcessOrder"
	app.usagesItems = items
	app.usagesDataSeq++
	app.usagesSelIdx = 0
	app.usagesFilter = "all"
	app.usagesQuery = ""
	app.usagesAnchor = popupAnchor{X: 300, TopY: 200, BottomY: 220, Valid: true}

	calls, tests, decls := app.cachedUsageCounts()
	if calls != 1500 || tests != 499 || decls != 1 {
		t.Fatalf("unexpected cachedUsageCounts: calls=%d tests=%d decls=%d", calls, tests, decls)
	}

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// Virtualization check: top rows are rendered, far-away row 1200 is culled.
	if !tt.HasText("caller_0001.go") {
		t.Fatalf("expected top usage row caller_0001.go to be rendered")
	}
	if tt.HasText("caller_1200.go") {
		t.Fatalf("expected off-screen usage row caller_1200.go to be virtualized (not rendered)")
	}

	// Keyboard Up from index 0 wraps to last item (1999) and scrolls it into the visible window immediately!
	tt.Key(0, ui.KeyUp)
	tt.Frame()
	if app.usagesSelIdx != total-1 {
		t.Fatalf("expected KeyUp from 0 to wrap to %d, got %d", total-1, app.usagesSelIdx)
	}
	if !tt.HasText("caller_1998_test.go") || !tt.HasText("decl_1999.go") {
		t.Fatalf("expected wrapped bottom items caller_1998_test.go / decl_1999.go to scroll into view (scrollY=%.1f)", app.usagesScroll.Y)
	}
	if tt.HasText("caller_0001.go") {
		t.Fatalf("expected top item caller_0001.go to be culled after scrolling to bottom")
	}
	// Verify the scroll position persists on the subsequent frame too!
	tt.Frame()
	if !tt.HasText("caller_1998_test.go") || tt.HasText("caller_0001.go") {
		t.Fatalf("expected caller_1998_test.go to stay visible and caller_0001.go culled on next frame (scrollY=%.1f)", app.usagesScroll.Y)
	}

	// Filtering narrows 2,000 items to 1 and resets scroll back to top.
	app.usagesQuery = "caller_0777"
	app.usagesSelIdx = 0
	app.usagesScroll.Y = 0
	tt.Frame()
	if len(app.filteredUsages()) != 1 {
		t.Fatalf("expected 1 filtered usage for caller_0777, got %d", len(app.filteredUsages()))
	}
	if !tt.HasText("caller_0777.go") {
		t.Fatalf("expected filtered row caller_0777.go to be rendered")
	}

	// Docked bottom usages panel: virtualizes 2,000 rows in BOTH directory-tree mode and flat mode,
	// AND lazily loads context preview for row 0.
	app.usagesOpen = false
	app.usagesQuery = ""
	app.usagesSelIdx = 0
	app.usagesPanelScroll.Y = 0
	app.showBottom = true
	app.bottomTab = bottomUsages
	app.cfg.UsagesGroupByDir = true
	tt.Frame()

	if !tt.HasText("pkg") || !tt.HasText("caller_0000.go") {
		t.Fatalf("expected docked usages panel in directory-tree mode to render compacted dir pkg and caller_0000.go")
	}
	if tt.HasText("caller_1200.go") {
		t.Fatalf("expected docked usages panel directory-tree mode to virtualize off-screen row caller_1200.go")
	}
	if !tt.HasText("// before-context-line") || !tt.HasText("// after-context-line") {
		t.Fatalf("expected usagePreviewPane to lazily load surrounding context lines from disk")
	}

	// Switch to flat mode via toggle and confirm flat virtualization works identically.
	app.cfg.UsagesGroupByDir = false
	app.usagesPanelScroll.Y = 0
	tt.Frame()
	if !tt.HasText("pkg/caller_0000.go:5") {
		t.Fatalf("expected docked usages panel in flat mode to render top row pkg/caller_0000.go:5")
	}
	if tt.HasText("pkg/caller_1200.go") {
		t.Fatalf("expected docked usages panel in flat mode to virtualize off-screen row caller_1200.go")
	}

	// navChoicesModal also virtualizes large implementation lists.
	app.showBottom = false
	choices := make([]engine.NavChoice, 1000)
	for i := range choices {
		choices[i] = engine.NavChoice{
			Kind: "impl",
			Location: engine.LocationInfo{
				Path:    filepath.Join(ws, fmt.Sprintf("impl_%04d.go", i)),
				RelPath: fmt.Sprintf("impl_%04d.go", i),
				Line:    i + 1,
				Col:     1,
				Preview: fmt.Sprintf("func (*Impl%04d) Do()", i),
			},
		}
	}
	app.openNavChoices("Do", false, choices, popupAnchor{X: 300, TopY: 200, BottomY: 220, Valid: true})
	tt.Frame()
	if !tt.HasText("impl_0000.go") {
		t.Fatalf("expected navChoicesModal to render impl_0000.go")
	}
	if tt.HasText("impl_0800.go") {
		t.Fatalf("expected navChoicesModal to virtualize off-screen impl_0800.go")
	}
}
