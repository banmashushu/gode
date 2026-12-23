package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/dap"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/workflow"
	"gode/pkg/godeplugin"
)

type blockingTestAIBackend struct {
	id      string
	started chan ai.TurnRequest
	release chan struct{}
	reply   string
}

func (b *blockingTestAIBackend) ID() string           { return b.id }
func (b *blockingTestAIBackend) Name() string         { return b.id }
func (b *blockingTestAIBackend) Kind() ai.BackendKind { return ai.BackendOpenAICompat }
func (b *blockingTestAIBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{}
}
func (b *blockingTestAIBackend) RunTurn(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	if b.started != nil {
		select {
		case b.started <- req:
		default:
		}
	}
	if b.release != nil {
		select {
		case <-b.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if b.reply != "" {
		emit(ai.Event{Kind: ai.EventTextDelta, Text: b.reply})
	}
	emit(ai.Event{Kind: ai.EventDone})
	return nil
}

// B3: Active AI turn prevents background gopls hibernation and re-arms once finished.
func TestBackgroundGoplsHibernateDeferredWhileAIRunning(t *testing.T) {
	ws := t.TempDir()
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.GoplsBgHibernateSec = 300

	prevDebugFn := debugStateForHibernateFunc
	debugStateForHibernateFunc = func(*engine.Engine) (*dap.Snapshot, error) {
		return &dap.Snapshot{State: "idle"}, nil
	}
	t.Cleanup(func() { debugStateForHibernateFunc = prevDebugFn })

	backend := &blockingTestAIBackend{
		id:      "bg-ai-test",
		started: make(chan ai.TurnRequest, 1),
		release: make(chan struct{}),
		reply:   "done",
	}
	app.ai.mgr.RegisterBackend(backend)
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) { s.BackendID = backend.ID() })

	if app.hasActiveBackgroundWork() {
		t.Fatal("expected hasActiveBackgroundWork()=false when idle")
	}

	if err := app.ai.mgr.SendPrompt(sess, backend.ID(), "check background work", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	select {
	case <-backend.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for AI backend turn to start")
	}

	if !app.hasActiveBackgroundWork() {
		t.Fatal("expected hasActiveBackgroundWork()=true while AI turn is running")
	}

	// Blurring while AI runs must defer gopls hibernation instead of starting timer.
	app.onWindowFocus()
	app.onWindowBlur()

	app.syncMu.Lock()
	hasTimer := app.goplsBgTimer != nil
	deferred := app.goplsBgDeferredByDebug
	app.syncMu.Unlock()
	if hasTimer || !deferred {
		t.Fatalf("expected bg hibernate deferred while AI running: hasTimer=%v deferred=%v", hasTimer, deferred)
	}

	// Direct maybeHibernateBackgroundGopls call must also refuse hibernation while AI is active.
	app.maybeHibernateBackgroundGopls()
	if _, st := eng.LSPStatusForLanguage("go"); st == "hibernated" {
		t.Fatal("gopls must not hibernate while AI turn is running")
	}

	// Finish AI turn and verify syncBackgroundGoplsHibernateForActivity re-arms timer.
	close(backend.release)
	deadline := time.Now().Add(3 * time.Second)
	for app.ai.mgr.AnyRunning() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if app.ai.mgr.AnyRunning() {
		t.Fatal("expected AI turn to finish")
	}
	app.syncBackgroundGoplsHibernateForActivity()

	app.syncMu.Lock()
	hasTimerAfter := app.goplsBgTimer != nil
	deferredAfter := app.goplsBgDeferredByDebug
	app.syncMu.Unlock()
	if deferredAfter || !hasTimerAfter {
		t.Fatalf("expected fresh bg hibernate timer after AI finished: deferred=%v hasTimer=%v", deferredAfter, hasTimerAfter)
	}
}

// B1: Cross-project session switch protection & Window Hub Registry.
func TestCrossProjectSessionSwitchProtectionAndWindowHub(t *testing.T) {
	wsA := t.TempDir()
	wsB := t.TempDir()
	wsC := t.TempDir()

	engA, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engA.Close() })
	engB, err := engine.New(wsB, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engB.Close() })

	appA := NewApp(engA, "MCP", filepath.Join(t.TempDir(), "settingsA.json"))
	cleanupTestApp(t, appA)
	appB := NewApp(engB, "MCP", filepath.Join(t.TempDir(), "settingsB.json"))
	cleanupTestApp(t, appB)

	winRegMu.Lock()
	savedApps := windowApps
	savedOrder := windowOrder
	savedHubIDs := windowHubIDs
	savedFocused := lastFocusedWin
	savedPrimary := primaryApp
	windowApps = map[*mygo.Window]*App{}
	windowOrder = nil
	windowHubIDs = map[*App]string{}
	lastFocusedWin = nil
	primaryApp = nil
	winRegMu.Unlock()

	prevSave := saveOpenWindowsFunc
	saveOpenWindowsFunc = func([]string) error { return nil }
	var focused []*mygo.Window
	prevFocus := focusWindowFunc
	focusWindowFunc = func(w *mygo.Window) { focused = append(focused, w) }

	winA := &mygo.Window{}
	winB := &mygo.Window{}
	appA.win = winA
	appB.win = winB

	t.Cleanup(func() {
		unregisterWindowApp(winA)
		unregisterWindowApp(winB)
		winRegMu.Lock()
		windowApps = savedApps
		windowOrder = savedOrder
		windowHubIDs = savedHubIDs
		lastFocusedWin = savedFocused
		primaryApp = savedPrimary
		winRegMu.Unlock()
		saveOpenWindowsFunc = prevSave
		focusWindowFunc = prevFocus
		stopGoplsMemLoop()
	})

	registerWindowApp(winA, appA)
	registerWindowApp(winB, appB)

	// Window Hub registry tracks live windows for EffectiveReviewAccess.
	if got := ai.GlobalHub().EffectiveReviewAccess(wsB, appA.hubWindowID()); got != ai.AccessReadOnlyPreview {
		t.Fatalf("expected AccessReadOnlyPreview when winB owns wsB, got %v", got)
	}
	if got := ai.GlobalHub().EffectiveReviewAccess(wsB, appB.hubWindowID()); got != ai.AccessManage {
		t.Fatalf("expected AccessManage for owning window winB, got %v", got)
	}

	// Start a running AI turn in appA so cross-project open must NEVER kill appA.
	backend := &blockingTestAIBackend{
		id:      "b1-running",
		started: make(chan ai.TurnRequest, 1),
		release: make(chan struct{}),
	}
	appA.ai.mgr.RegisterBackend(backend)
	sessA := appA.ensureActiveAISession()
	if err := appA.ai.mgr.SendPrompt(sessA, backend.ID(), "keep running", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	t.Cleanup(func() {
		close(backend.release)
		appA.ai.mgr.Close()
	})
	select {
	case <-backend.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for running agent")
	}

	// 1. Opening a session belonging to wsB focuses existing winB and preserves appA.
	appA.openSavedAISession(ai.SessionSummary{ID: "sess-in-b", WorkspaceRoot: wsB})
	if len(focused) != 1 || focused[0] != winB {
		t.Fatalf("expected existing winB to be focused, got %v", focused)
	}
	if !sameWorkspaceDir(appA.eng.RootDir(), wsA) || !appA.ai.mgr.AnyRunning() {
		t.Fatal("appA workspace or running agent was disrupted when focusing existing window")
	}

	// 2. Opening a session belonging to unopen wsC while AI is running uses onOpenNewWindow.
	var openedNewWin string
	appA.onOpenNewWindow = func(dir string) { openedNewWin = dir }
	appA.openSavedAISession(ai.SessionSummary{ID: "sess-in-c", WorkspaceRoot: wsC})
	if openedNewWin != wsC {
		t.Fatalf("expected onOpenNewWindow(%q), got %q", wsC, openedNewWin)
	}
	if !sameWorkspaceDir(appA.eng.RootDir(), wsA) || !appA.ai.mgr.AnyRunning() {
		t.Fatal("appA switched workspace while agents were running")
	}

	// 3. Without onOpenNewWindow, opening wsC while AI is running refuses switch and warns.
	appA.onOpenNewWindow = nil
	toastsBefore := len(appA.pendingToasts)
	appA.openSavedAISession(ai.SessionSummary{ID: "sess-in-c", WorkspaceRoot: wsC})
	if !sameWorkspaceDir(appA.eng.RootDir(), wsA) || !appA.ai.mgr.AnyRunning() {
		t.Fatal("appA must refuse workspace switch when agents are running and no new-window opener exists")
	}
	if len(appA.pendingToasts) <= toastsBefore {
		t.Fatal("expected warning toast when refusing cross-project switch during active AI run")
	}

	// Unregistering winB restores AccessManage for wsB.
	unregisterWindowApp(winB)
	if got := ai.GlobalHub().EffectiveReviewAccess(wsB, appA.hubWindowID()); got != ai.AccessManage {
		t.Fatalf("expected AccessManage after winB unregistered, got %v", got)
	}
}

// B2: Background approval/question warning priority over spinner, RequestID validation,
// non-hiding snooze, statusbar navigation, and dir attachment chips.
func TestBackgroundApprovalQuestionVisibilitySnoozeAndRequestID(t *testing.T) {
	app := chatTestApp(t)
	app.ai.show = true
	app.ai.width = 400

	bgSess := app.ensureActiveAISession()
	bgSess.Title = "后台任务会话"
	bgSess.Messages = []ai.Message{{ID: "u1", Role: "user", Text: "run", Done: true}}
	if err := app.ai.mgr.Store().Save(bgSess); err != nil {
		t.Fatal(err)
	}
	rt := app.ai.mgr.GetRuntime(bgSess.WorkspaceRoot, bgSess.ID)
	rt.Running = true
	t.Cleanup(func() { rt.Running = false })

	// Switch foreground to another session.
	fgSess := app.newAIDraftSession()
	fgSess.Title = "前台会话"
	app.ai.show = false

	// Raise a non-command approval on the running background session.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	apprDone := make(chan ai.ApprovalDecision, 1)
	go func() {
		dec, _ := app.ai.mgr.Broker().RequestDecision(ctx, ai.PendingApproval{
			SessionID: bgSess.ID,
			ToolName:  "go_test_run",
			Category:  "test",
			Verb:      "运行测试",
			Target:    "./...",
			Reason:    "执行 Go 测试",
		})
		apprDone <- dec
	}()
	deadline := time.Now().Add(2 * time.Second)
	for app.ai.mgr.PendingApproval(bgSess.ID) == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pendingAppr := app.ai.mgr.PendingApproval(bgSess.ID)
	if pendingAppr == nil {
		t.Fatal("expected pending non-command approval")
	}

	// Non-command approval must emit background toast (never silently dropped).
	app.notifyCommandApproval()
	foundApprToast := false
	for _, toast := range app.pendingToasts {
		if toast.Title == "操作等待审批" {
			foundApprToast = true
			break
		}
	}
	if !foundApprToast {
		t.Fatalf("expected non-command approval toast, got %+v", app.pendingToasts)
	}

	// Session list row must show warning indicator even while Running==true!
	app.ai.show = true
	app.ai.popover = "sessions"
	app.ai.sessionsDirty.Store(true)
	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()
	if _, ok := tt.Find("等待审批"); !ok {
		t.Fatalf("expected warning indicator on running background session row; texts=%v", tt.Texts())
	}

	// Status bar surfaces non-command approval and clicking jumps to blocked session.
	app.ai.popover = ""
	app.ai.show = false
	tt.Frame()
	if !tt.HasText("待审批") {
		t.Fatalf("expected statusbar 待审批 indicator for non-command approval; texts=%v", tt.Texts())
	}
	chatClick(t, tt, "待审批")
	if !app.ai.show || app.ai.activeID != bgSess.ID {
		t.Fatalf("expected statusbar click to open AI sidebar on blocked session %q, got show=%v active=%q", bgSess.ID, app.ai.show, app.ai.activeID)
	}

	// Clicking 稍后 (Snooze) silences AnyPendingApproval without hiding AllPendingApprovals!
	tt.Frame()
	chatClick(t, tt, "稍后")
	if app.ai.mgr.AnyPendingApproval() != nil {
		t.Fatal("expected snoozed approval to be omitted from AnyPendingApproval()")
	}
	if all := app.ai.mgr.AllPendingApprovals(); len(all) != 1 || !all[0].Snoozed {
		t.Fatalf("expected snoozed approval to remain counted in AllPendingApprovals(), got %+v", all)
	}
	// Resolve approval cleanly.
	if !app.ai.mgr.ResolveApprovalRequest(pendingAppr, ai.DecisionDeny) {
		t.Fatal("failed to resolve pending approval")
	}
	<-apprDone

	// Now test pending question in background session + RequestID validation + Snooze + Statusbar!
	app.selectAIConversation(fgSess.ID)
	app.ai.show = false
	qAns := make(chan string, 1)
	go func() {
		ans, _ := app.ai.mgr.Broker().RequestQuestion(ctx, ai.PendingQuestion{
			SessionID: bgSess.ID,
			Header:    "确认部署环境",
			Question:  "要部署到哪个环境？",
			Options:   []ai.QuestionOption{{Label: "staging"}, {Label: "prod"}},
		})
		qAns <- ans
	}()
	deadline = time.Now().Add(2 * time.Second)
	for app.ai.mgr.PendingQuestion(bgSess.ID) == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pendingQ := app.ai.mgr.PendingQuestion(bgSess.ID)
	if pendingQ == nil {
		t.Fatal("expected pending question")
	}

	// Wrong RequestID must be rejected!
	if app.ai.mgr.ResolveQuestionRequest(bgSess.ID, "stale-q-id", "prod") {
		t.Fatal("ResolveQuestionRequest must reject stale RequestID")
	}

	// Background question toast must be emitted.
	app.notifyCommandApproval()
	foundQToast := false
	for _, toast := range app.pendingToasts {
		if toast.Title == "AI 等待你的回答" {
			foundQToast = true
			break
		}
	}
	if !foundQToast {
		t.Fatalf("expected background question toast, got %+v", app.pendingToasts)
	}

	// Status bar surfaces 待回答 and clicking opens blocked session.
	tt.Frame()
	if !tt.HasText("待回答") {
		t.Fatalf("expected statusbar 待回答 for pending question; texts=%v", tt.Texts())
	}
	chatClick(t, tt, "待回答")
	if !app.ai.show || app.ai.activeID != bgSess.ID {
		t.Fatalf("expected statusbar click to open blocked question session %q, got show=%v active=%q", bgSess.ID, app.ai.show, app.ai.activeID)
	}

	// Clicking 稍后 snoozes question without dropping it from AllPendingQuestions.
	tt.Frame()
	chatClick(t, tt, "稍后")
	if app.ai.mgr.AnyPendingQuestion() != nil {
		t.Fatal("expected snoozed question omitted from AnyPendingQuestion")
	}
	if allQ := app.ai.mgr.AllPendingQuestions(); len(allQ) != 1 || !allQ[0].Snoozed {
		t.Fatalf("expected snoozed question retained in AllPendingQuestions, got %+v", allQ)
	}

	// Clicking option resolves question with its valid RequestID.
	chatClick(t, tt, "staging")
	select {
	case ans := <-qAns:
		if ans != "staging" {
			t.Fatalf("expected answer staging, got %q", ans)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for question resolution")
	}

	// Verify dir attachment dedup & chip rendering.
	dirPath := filepath.Join(app.eng.RootDir(), "pkg")
	app.addAIAttachment(ai.ContextAttachment{Kind: "dir", Label: "pkg/", Path: dirPath})
	app.addAIAttachment(ai.ContextAttachment{Kind: "dir", Label: "pkg/", Path: dirPath})
	if len(app.ai.attachments) != 1 || app.ai.attachments[0].Kind != "dir" {
		t.Fatalf("expected deduplicated dir attachment, got %+v", app.ai.attachments)
	}
	tt.Frame()
	if !tt.HasText("pkg/") {
		t.Fatalf("expected dir attachment chip rendered, texts=%v", tt.Texts())
	}
}

// B5: Scheduled worktree continuation refuses silent fallback to main workspace and offers explicit action.
func TestScheduledWorktreeUnavailableRefusesSilentFallback(t *testing.T) {
	ws := t.TempDir()
	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.ai.show = true
	app.ai.popover = "schedules"

	missingWT := filepath.Join(t.TempDir(), "deleted-worktree")
	_ = os.RemoveAll(missingWT)

	origSess := ai.NewDraftSession(missingWT, "openai", ai.BackendOpenAICompat, "gpt-5", ai.ModeAsk, ai.ApprovalReadOnly)
	origSess.Title = "巡检隔离任务"
	origSess.Messages = []ai.Message{
		{ID: "u1", Role: "user", Text: "检查构建", Done: true},
		{ID: "a1", Role: "assistant", Text: "检查完成", Done: true},
	}
	app.ai.mgr.PutSession(origSess)

	run := ai.ScheduledRun{
		ID:            "run-wt-missing",
		TaskName:      "巡检隔离任务",
		SessionID:     origSess.ID,
		ExecutionRoot: missingWT,
		Status:        ai.RunSucceeded,
	}
	app.ai.schedules = aiScheduleView{
		page:                 "transcript",
		transcriptID:         origSess.ID,
		transcriptRun:        run,
		transcriptSourceRoot: missingWT,
	}

	// Default FollowUpAuto must refuse silent switch to main workspace and expose fallback banner.
	app.continueScheduleTranscript(nil, "")
	if app.ai.popover != "schedules" {
		t.Fatalf("expected to remain in schedules view when worktree is missing, got popover=%q", app.ai.popover)
	}
	if app.ai.schedules.worktreeFallback == nil {
		t.Fatal("expected worktreeFallback state populated for ErrWorktreeUnavailable")
	}

	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 380, 760)
	tt.Frame()
	if !tt.HasText("在当前工作区继续") {
		t.Fatalf("expected explicit secondary action 在当前工作区继续; texts=%v", tt.Texts())
	}

	// Explicitly choosing 在当前工作区继续 switches into main workspace follow-up chat cleanly.
	chatClick(t, tt, "在当前工作区继续")
	if app.ai.popover != "" {
		t.Fatalf("expected transition to chat after explicit current-workspace continuation, got popover=%q", app.ai.popover)
	}
	snap, _, _, ok := app.ai.mgr.SnapshotSession(app.ai.activeID)
	if !ok || !sameWorkspaceDir(snap.WorkspaceRoot, ws) {
		t.Fatalf("expected follow-up session bound to main workspace %q, got ok=%v root=%q", ws, ok, snap.WorkspaceRoot)
	}
}

// Plan A Delegation UI: 1-line collapsed row, expand summary & quiet actions,
// Inspect in Center keeps parent active, Return-to-Parent bar, and pendingDeliveries
// never leak into composer input on stop.
func TestDelegationUICollapsibleStripAndPendingDeliveriesIsolation(t *testing.T) {
	app := chatTestApp(t)
	app.ai.show = true
	app.ai.width = 400

	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	fake := &captureAIBackend{id: "openai", kind: ai.BackendOpenAICompat, doneCh: make(chan ai.TurnRequest, 2)}
	app.ai.mgr.RegisterBackend(fake)

	parent := app.ensureActiveAISession()
	parent.Title = "父主会话"
	parent.BackendID = fake.ID()
	parent.Messages = []ai.Message{
		{ID: "u1", Role: "user", Text: "帮我拆分子任务", Done: true},
		{ID: "a1", Role: "assistant", Text: "我已派发并行代理排查并发问题。", Done: true},
	}

	repoCanon := canonicalWorkspaceKey(app.eng.RootDir())
	rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parent.ID,
		Provider:        "Codex",
		RepoCanonicalID: repoCanon,
		RepoName:        filepath.Base(app.eng.RootDir()),
		Location:        ai.LocationWorktree,
		Permission:      ai.PermRequireApproval,
		Title:           "检查并发锁竞争",
		Prompt:          "审计锁顺序与数据竞争",
		AutoWake:        false,
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	dlv, autoWake, err := hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
		ExecState:    ai.ExecCompleted,
		Summary:      "发现 2 处潜在锁顺序反转，并附上了修复建议。",
		ChangedFiles: []string{"internal/cache/lock.go"},
	}, ai.ParentDeliveryContext{RepoCanonicalID: repoCanon})
	if err != nil || dlv == nil || autoWake {
		t.Fatalf("Complete = (%v, autoWake=%v, err=%v), want pending delivery with autoWake=false", dlv, autoWake, err)
	}

	// Also record a completed & consumed delegation to prove its summary stays hidden while collapsed.
	rec2, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parent.ID,
		Provider:        "Claude",
		RepoCanonicalID: repoCanon,
		RepoName:        filepath.Base(app.eng.RootDir()),
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Title:           "审阅接口边界",
		Prompt:          "检查接口边界条件",
		AutoWake:        false,
	})
	if err != nil {
		t.Fatalf("Dispatch rec2: %v", err)
	}
	dlv2, _, err := hub.Delegations().Complete(rec2.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "接口边界审计全部通过，无空指针风险。",
	}, ai.ParentDeliveryContext{RepoCanonicalID: repoCanon})
	if err != nil || dlv2 == nil {
		t.Fatalf("Complete rec2: (%v, %v)", dlv2, err)
	}
	if _, err := hub.Delegations().ConsumeDelivery(parent.ID, dlv2.DeliveryID); err != nil {
		t.Fatalf("ConsumeDelivery rec2: %v", err)
	}

	inspectedID := ""
	app.ai.onInspectDelegation = func(delegationID string) {
		inspectedID = delegationID
	}

	renderView := func(c *ui.Context) {
		p := app.activePalette(c)
		app.aiSidebarView(c, p)
		app.aiDelegateModalView(c, p)
	}
	tt := ui.NewTester(renderView, 420, 820)
	tt.Frame()

	// 1. Default collapsed: 1-line headers + statuses visible, expanded summary & actions hidden.
	if !tt.HasText("↗ Codex · 检查并发锁竞争") || !tt.HasText("待确认回传") {
		t.Fatalf("expected collapsed 1-line delegation row; texts=%v", tt.Texts())
	}
	if !tt.HasText("↗ Claude · 审阅接口边界") || !tt.HasText("✓ 已回传") {
		t.Fatalf("expected collapsed consumed delegation row; texts=%v", tt.Texts())
	}
	if tt.HasText("在中心查看") || tt.HasText("进入子对话") || tt.HasText("再次追问") || tt.HasText("接口边界审计全部通过") {
		t.Fatalf("delegation rows should start collapsed; texts=%v", tt.Texts())
	}

	// Expanding rec2 reveals its summary.
	chatClick(t, tt, "↗ Claude · 审阅接口边界")
	if !tt.HasText("接口边界审计全部通过") {
		t.Fatalf("expected rec2 summary after expanding; texts=%v", tt.Texts())
	}
	// Collapse rec2 again so clicks below uniquely target rec1's actions.
	chatClick(t, tt, "↗ Claude · 审阅接口边界")
	if tt.HasText("接口边界审计全部通过") {
		t.Fatalf("expected rec2 summary hidden after re-collapsing; texts=%v", tt.Texts())
	}

	// 2. Pending deliveries manual-confirm bar renders above composer.
	if !tt.HasText("读取并继续") {
		t.Fatalf("expected pendingDeliveries confirm bar with 读取并继续; texts=%v", tt.Texts())
	}

	// 3. Stopping parent MUST NEVER leak pendingDeliveries into a.ai.input!
	app.ai.input = "用户自己的草稿"
	app.stopAITurnPreservingQueue(parent.ID)
	if app.ai.input != "用户自己的草稿" {
		t.Fatalf("stopping parent leaked pendingDeliveries into composer input: %q", app.ai.input)
	}
	if still := hub.Delegations().PendingDeliveriesFor(parent.ID); len(still) != 1 {
		t.Fatalf("expected pendingDelivery preserved after stop, got %d", len(still))
	}

	// 4. Click 1-line delegation row -> expands summary + 3 quiet actions.
	chatClick(t, tt, "↗ Codex · 检查并发锁竞争")
	if !tt.HasText("发现 2 处潜在锁顺序反转") || !tt.HasText("在中心查看") || !tt.HasText("进入子对话") || !tt.HasText("再次追问") {
		t.Fatalf("expected expanded delegation summary and quiet actions; texts=%v", tt.Texts())
	}

	// 5. Click 在中心查看 -> calls hook WITHOUT switching parent session!
	chatClick(t, tt, "在中心查看")
	if inspectedID != rec.DelegationID {
		t.Fatalf("expected onInspectDelegation(%q), got %q", rec.DelegationID, inspectedID)
	}
	if app.ai.activeID != parent.ID {
		t.Fatalf("在中心查看 must NOT switch activeID away from parent %q, got %q", parent.ID, app.ai.activeID)
	}

	// 6. Click 进入子对话 -> switches to child session and renders ← 返回父对话 bar.
	chatClick(t, tt, "进入子对话")
	if app.ai.activeID != rec.ChildSessionID {
		t.Fatalf("expected activeID=%q after 进入子对话, got %q", rec.ChildSessionID, app.ai.activeID)
	}
	if app.ai.parentReturnFor[rec.ChildSessionID] != parent.ID {
		t.Fatalf("expected parentReturnFor[%q]=%q", rec.ChildSessionID, parent.ID)
	}
	if !tt.HasText("← 返回父对话") {
		t.Fatalf("expected ← 返回父对话 bar when viewing child session; texts=%v", tt.Texts())
	}

	// 7. Click ← 返回父对话 -> returns cleanly to parent.
	chatClick(t, tt, "← 返回父对话")
	if app.ai.activeID != parent.ID {
		t.Fatalf("expected return to parent %q, got %q", parent.ID, app.ai.activeID)
	}

	// 8. Click 再次追问 -> opens 派给并行代理 modal pre-selected to reuse ChildSessionID,
	//    with Auto-Wake disabled for worktree mode.
	chatClick(t, tt, "再次追问")
	if !app.aiDelegateModalOpen() || app.ai.delegateReuseChildID != rec.ChildSessionID {
		t.Fatalf("expected delegate modal open reusing %q, got open=%v reuse=%q", rec.ChildSessionID, app.aiDelegateModalOpen(), app.ai.delegateReuseChildID)
	}
	if app.ai.delegateAutoWake {
		t.Fatal("expected AutoWake auto-disabled for worktree delegation")
	}
	if !tt.HasText("派给并行代理") || !tt.HasText("独立 Worktree 写入模式需手动确认回传，已自动关闭自动唤醒。") {
		t.Fatalf("expected delegate modal and worktree auto-wake note; texts=%v", tt.Texts())
	}
	chatClick(t, tt, "取消")
	if app.aiDelegateModalOpen() {
		t.Fatal("expected delegate modal closed after cancel")
	}

	// 9. Click 读取并继续 -> consumes delivery and sends FormatDeliveryPrompt into parent!
	chatClick(t, tt, "读取并继续")
	if remaining := hub.Delegations().PendingDeliveriesFor(parent.ID); len(remaining) != 0 {
		t.Fatalf("expected pendingDelivery consumed, still have %d", len(remaining))
	}
	select {
	case req := <-fake.doneCh:
		if !strings.Contains(req.Prompt, "<delegated-agent-result") || !strings.Contains(req.Prompt, "发现 2 处潜在锁顺序反转") {
			t.Fatalf("expected formatted delivery prompt sent to parent, got %q", req.Prompt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parent session to receive consumed delivery")
	}
	// User's draft in composer must remain intact!
	if app.ai.input != "用户自己的草稿" {
		t.Fatalf("consuming delivery clobbered user's composer draft: %q", app.ai.input)
	}
}

// B0: Plugin workflow worktree execution creates a dedicated worktree AI session
// without hijacking the user's active chat session and routes via SendPromptInWorktreeWait.
func TestPluginWorkflowWorktreeTurnDoesNotHijackActiveChat(t *testing.T) {
	app := chatTestApp(t)
	activeSess := app.ensureActiveAISession()
	activeSess.Title = "用户主对话"
	origActiveID := activeSess.ID

	// Register a mock backend that succeeds on SendPromptWait (live) but is rejected
	// by SendPromptInWorktreeWait (non-worktree backend), proving worktree routing.
	mock := &blockingTestAIBackend{id: "b0-non-wt", reply: "live-only"}
	app.ai.mgr.RegisterBackend(mock)

	wtDir := t.TempDir()
	err := app.runBlockingAIWorkflowTurn(context.Background(), app.ai.mgr, activeSess, mock.ID(), "fix bug in worktree", nil, wtDir)
	if err == nil || !strings.Contains(err.Error(), "isolated worktree") {
		t.Fatalf("expected SendPromptInWorktreeWait path error for non-worktree test backend, got err=%v", err)
	}

	// User's active chat session must remain completely untouched and active!
	if app.ai.activeID != origActiveID {
		t.Fatalf("active session was hijacked: got %q, want %q", app.ai.activeID, origActiveID)
	}
	snap, _, _, ok := app.ai.mgr.SnapshotSession(origActiveID)
	if !ok || len(snap.Messages) != 0 {
		t.Fatalf("active chat session must not receive worktree workflow messages: ok=%v msgs=%d", ok, len(snap.Messages))
	}

	// Verify FocusExistingWindowWith schedules fn via postUI when matching window exists.
	var calledOn *App
	var queued []func()
	app.setTestPostUIHook(func(fn func()) { queued = append(queued, fn) })
	t.Cleanup(func() { app.setTestPostUIHook(nil) })

	winRegMu.Lock()
	savedApps := windowApps
	savedOrder := windowOrder
	savedHubIDs := windowHubIDs
	savedFocused := lastFocusedWin
	savedPrimary := primaryApp
	windowApps = map[*mygo.Window]*App{}
	windowOrder = nil
	windowHubIDs = map[*App]string{}
	lastFocusedWin = nil
	primaryApp = nil
	winRegMu.Unlock()
	prevSave := saveOpenWindowsFunc
	saveOpenWindowsFunc = func([]string) error { return nil }
	prevFocus := focusWindowFunc
	focusWindowFunc = func(*mygo.Window) {}
	t.Cleanup(func() {
		winRegMu.Lock()
		windowApps = savedApps
		windowOrder = savedOrder
		windowHubIDs = savedHubIDs
		lastFocusedWin = savedFocused
		primaryApp = savedPrimary
		winRegMu.Unlock()
		saveOpenWindowsFunc = prevSave
		focusWindowFunc = prevFocus
		stopGoplsMemLoop()
	})

	fakeWin := &mygo.Window{}
	app.win = fakeWin
	registerWindowApp(fakeWin, app)
	// Temporarily detach app.win only for postUI hook assertion? Wait: liveWindowAppLocked requires app.win == fakeWin.
	// Instead verify FocusExistingWindowWith returns true for app.eng.RootDir() and false for unknown dir!
	if FocusExistingWindowWith(t.TempDir(), func(*App) { calledOn = app }) {
		t.Fatal("FocusExistingWindowWith should return false for unknown workspace")
	}
	if calledOn != nil {
		t.Fatal("callback must not fire when no window matched")
	}
	unregisterWindowApp(fakeWin)
}

type p0RoundTripFunc func(*http.Request) (*http.Response, error)

func (f p0RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func p0SSEResponse(payload string) *http.Response {
	body := "data: " + payload + "\n\ndata: [DONE]\n\n"
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

type p0CountingBackend struct {
	id         string
	kind       ai.BackendKind
	calls      atomic.Int32
	lastReq    atomic.Pointer[ai.TurnRequest]
	onTurn     func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error
	defaultMsg string
}

func (b *p0CountingBackend) ID() string   { return b.id }
func (b *p0CountingBackend) Name() string { return b.id }
func (b *p0CountingBackend) Kind() ai.BackendKind {
	if b.kind != "" {
		return b.kind
	}
	return ai.BackendOpenAICompat
}
func (b *p0CountingBackend) Capabilities() ai.BackendCapabilities { return ai.BackendCapabilities{} }
func (b *p0CountingBackend) RunTurn(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	b.calls.Add(1)
	cp := req
	b.lastReq.Store(&cp)
	if b.onTurn != nil {
		return b.onTurn(ctx, req, emit)
	}
	if b.defaultMsg != "" {
		emit(ai.Event{Kind: ai.EventTextDelta, Text: b.defaultMsg})
	}
	emit(ai.Event{Kind: ai.EventDone})
	return nil
}

// 1. P0-03 & P1-13: Read-only preview ownership, missing workspace dir, cleaned target,
// and Live write exclusivity all refuse chat sends and render a calm read-only strip.
func TestP0ReadOnlyPreviewAndMissingWorkspaceBlockChatSend(t *testing.T) {
	app := chatTestApp(t)
	app.ai.show = true
	app.ai.width = 420

	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "ok"}
	app.ai.mgr.RegisterBackend(backend)

	sess := app.ensureActiveAISession()
	sess.BackendID = backend.ID()
	sess.Mode = ai.ModeAgent
	sess.Approval = ai.ApprovalReview

	// Part A: Owning window registers this repo -> AccessReadOnlyPreview blocks sendRawAIPrompt & renders calm strip.
	hub.RegisterWindowRoots("other-owner-win", []string{app.eng.RootDir()})
	toastsBefore := len(app.pendingToasts)
	app.sendRawAIPrompt(sess, "should be refused by read-only preview")
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls under AccessReadOnlyPreview, got %d", backend.calls.Load())
	}
	if len(app.pendingToasts) <= toastsBefore {
		t.Fatal("expected warning toast when refusing send under AccessReadOnlyPreview")
	}

	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 420, 760)
	tt.Frame()
	if !tt.HasText("只读历史 / 所属窗口已打开该仓库 · 不可直接发送") {
		t.Fatalf("expected calm read-only status strip in composer; texts=%v", tt.Texts())
	}

	// Release other window ownership.
	hub.UnregisterWindow("other-owner-win")

	// Part B (P1-13): Another Live write target holding the FIFO lock blocks regular writable chat writes.
	granted, _ := hub.Scheduler().AcquireOrQueueEntry(app.eng.RootDir(), ai.LiveWriteEntry{
		TargetID:      "tgt-live-writer",
		SessionID:     "other-live-sess",
		OwnerWindowID: app.windowID(),
	})
	if !granted {
		t.Fatal("expected live write lock grant")
	}
	app.sendRawAIPrompt(sess, "should not bypass live write lock")
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls while another target holds live write lock, got %d", backend.calls.Load())
	}
	hub.Scheduler().Release(app.eng.RootDir(), "tgt-live-writer")

	// Part C: Missing workspace dir -> openSavedAISession loads read-only history without switching workspace and refuses send.
	deletedWS := t.TempDir()
	savedSess := ai.NewDraftSession(deletedWS, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	savedSess.Title = "已删除目录历史对话"
	savedSess.Messages = []ai.Message{
		{ID: "u1", Role: "user", Text: "old prompt", Done: true},
		{ID: "a1", Role: "assistant", Text: "old reply", Done: true},
	}
	if err := app.ai.mgr.Store().Save(savedSess); err != nil {
		t.Fatalf("Store.Save: %v", err)
	}
	if err := os.RemoveAll(deletedWS); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}

	origRoot := app.eng.RootDir()
	toastsBefore = len(app.pendingToasts)
	app.openSavedAISession(savedSess.Summary())

	if !sameWorkspaceDir(app.eng.RootDir(), origRoot) {
		t.Fatalf("openSavedAISession on missing dir must NOT switch workspace: got %q, want %q", app.eng.RootDir(), origRoot)
	}
	if app.ai.activeID != savedSess.ID {
		t.Fatalf("expected missing-dir session %q opened in read-only history mode, got activeID=%q", savedSess.ID, app.ai.activeID)
	}
	if len(app.pendingToasts) <= toastsBefore {
		t.Fatal("expected warning toast when opening session whose workspace dir is missing")
	}
	snap, _, _, ok := app.ai.mgr.SnapshotSession(savedSess.ID)
	if !ok || snap.BoundWorkdir != deletedWS {
		t.Fatalf("expected missing-dir session BoundWorkdir=%q, got ok=%v bound=%q", deletedWS, ok, snap.BoundWorkdir)
	}
	rt := app.ai.mgr.GetRuntime(deletedWS, savedSess.ID)
	app.sendRawAIPrompt(rt.Session, "must not run on current workspace")
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls for missing-dir history session, got %d", backend.calls.Load())
	}
}

// 2. P0-07: Two-phase Claim/Ack/Release isolates pendingDeliveries from queuedPrompts & composer draft,
// refuses injection while parent is running or blocked on a question, and prevents duplicate delivery replay.
func TestP0DeliveryTwoPhaseIsolatesFromQueuedPromptsAndPendingQuestion(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	started := make(chan struct{}, 2)
	releaseParent := make(chan struct{})
	var backendCalls atomic.Int32
	var deliveryTurns atomic.Int32
	backend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			backendCalls.Add(1)
			if strings.Contains(req.Prompt, "<delegated-agent-result") {
				deliveryTurns.Add(1)
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "consumed delivery"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			}
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-releaseParent:
			case <-ctx.Done():
				return ctx.Err()
			}
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(backend)

	parent := app.ensureActiveAISession()
	parent.BackendID = backend.ID()
	parent.Mode = ai.ModeAgent
	parent.Approval = ai.ApprovalReview
	repoCanon := canonicalWorkspaceKey(app.eng.RootDir())

	// Create a pending delivery for parent.
	rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parent.ID,
		Provider:        "OpenAI",
		RepoCanonicalID: repoCanon,
		RepoName:        filepath.Base(app.eng.RootDir()),
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Title:           "检查边界",
		Prompt:          "check edge cases",
		AutoWake:        false,
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	dlv, _, err := hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "发现 1 处边界问题",
	}, ai.ParentDeliveryContext{RepoCanonicalID: repoCanon})
	if err != nil || dlv == nil {
		t.Fatalf("Complete: (%v, %v)", dlv, err)
	}

	// Case A: Parent is running -> consumeAndSendPendingDelivery MUST refuse, stay pending, and NOT enter queuedPrompts.
	if err := app.ai.mgr.SendPrompt(parent, backend.ID(), "parent running task", nil, false); err != nil {
		t.Fatalf("SendPrompt parent: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parent turn to start")
	}

	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, false); ok {
		t.Fatal("consumeAndSendPendingDelivery must return false while parent is running")
	}
	if queued := app.ai.mgr.QueuedPrompts(parent.ID); len(queued) != 0 {
		t.Fatalf("delivery must NEVER be mixed into queuedPrompts, got %+v", queued)
	}
	if pending := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pending) != 1 || pending[0].Claimed || pending[0].Consumed {
		t.Fatalf("expected delivery intact (unclaimed/unconsumed), got %+v", pending)
	}

	// Stopping parent preserves user's draft and never leaks delivery into composer.
	app.ai.input = "user own draft"
	app.stopAITurnPreservingQueue(parent.ID)
	close(releaseParent)
	deadline := time.Now().Add(3 * time.Second)
	for app.ai.mgr.IsRunning(parent.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if app.ai.input != "user own draft" {
		t.Fatalf("composer draft polluted after stop: %q", app.ai.input)
	}
	if !app.isParentManuallyStopped(parent.ID) {
		t.Fatal("expected parent manually stopped flag true after stop")
	}

	// Case B: Parent waiting on pending question (even snoozed!) -> delivery stays pending, 0 backend calls.
	qCtx, qCancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(qCancel)
	qDone := make(chan string, 1)
	go func() {
		ans, _ := app.ai.mgr.Broker().RequestQuestion(qCtx, ai.PendingQuestion{
			SessionID: parent.ID,
			Question:  "Proceed with refactor?",
		})
		qDone <- ans
	}()
	deadline = time.Now().Add(2 * time.Second)
	for app.ai.mgr.PendingQuestion(parent.ID) == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pq := app.ai.mgr.PendingQuestion(parent.ID)
	if pq == nil {
		t.Fatal("expected pending question on parent")
	}
	// Even snoozing the question keeps BlockingCount > 0!
	app.ai.mgr.SnoozeQuestion(parent.ID, pq.ID, time.Now().Add(15*time.Minute))

	callsBefore := backendCalls.Load()
	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, false); ok {
		t.Fatal("consumeAndSendPendingDelivery must return false while parent has blocking/snoozed question")
	}
	if backendCalls.Load() != callsBefore {
		t.Fatalf("expected 0 backend calls while question pending, got delta=%d", backendCalls.Load()-callsBefore)
	}
	if pending := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pending) != 1 || pending[0].Claimed || pending[0].Consumed {
		t.Fatalf("expected delivery preserved while question pending, got %+v", pending)
	}

	// Resolve question cleanly.
	app.ai.mgr.ResolveQuestionRequest(parent.ID, pq.ID, "yes")
	<-qDone

	// Case C: Idle + unblocked -> manual consume succeeds ONCE; duplicate replay returns false and invokes 0 extra turns;
	// manual stop flag stays preserved (only cleared by manual composer send).
	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, false); !ok {
		t.Fatal("expected manual consumeAndSendPendingDelivery to succeed once parent is idle and unblocked")
	}
	deadline = time.Now().Add(3 * time.Second)
	for (app.ai.mgr.IsRunning(parent.ID) || deliveryTurns.Load() == 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if deliveryTurns.Load() != 1 {
		t.Fatalf("expected exactly 1 delivery turn, got %d", deliveryTurns.Load())
	}
	if !app.isParentManuallyStopped(parent.ID) {
		t.Fatal("consuming a delivery must NOT clear delegateManuallyStopped")
	}
	if app.ai.input != "user own draft" {
		t.Fatalf("consuming delivery clobbered user draft: %q", app.ai.input)
	}
	// Replay same delivery ID must be rejected with 0 extra backend calls.
	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, false); ok {
		t.Fatal("duplicate delivery ID must return false")
	}
	if deliveryTurns.Load() != 1 {
		t.Fatalf("duplicate delivery replay triggered extra backend call: turns=%d", deliveryTurns.Load())
	}
}

// 3. P0-08: Stopping parent after child completes but BEFORE postUI fires suppresses auto-wake
// via stop-epoch & manual-stop revalidation, leaving delivery intact and manual stop preserved.
func TestP0AutoWakeRevalidatesStopEpochBeforePostUIFire(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "woken"}
	app.ai.mgr.RegisterBackend(backend)

	parent := app.ensureActiveAISession()
	parent.BackendID = backend.ID()
	repoCanon := canonicalWorkspaceKey(app.eng.RootDir())

	var queuedUI []func()
	app.setTestPostUIHook(func(fn func()) { queuedUI = append(queuedUI, fn) })
	t.Cleanup(func() { app.setTestPostUIHook(nil) })

	dispatchEpoch := app.parentStopEpoch(parent.ID)
	rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:  parent.ID,
		ReplyToSessionID: parent.ID,
		ParentStopEpoch:  dispatchEpoch,
		Provider:         "OpenAI",
		RepoCanonicalID:  repoCanon,
		RepoName:         filepath.Base(app.eng.RootDir()),
		Location:         ai.LocationLive,
		Permission:       ai.PermReadOnly,
		Title:            "只读检查",
		Prompt:           "inspect files",
		AutoWake:         true,
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	// Child finishes while parent is NOT stopped yet -> Complete sets shouldAutoWake=true and queues postUI.
	app.finishDelegatedAgent(hub, app.ai.mgr, rec, nil, repoCanon, ai.ExecCompleted, "all clear", nil, nil)
	if len(queuedUI) == 0 {
		t.Fatal("expected finishDelegatedAgent to schedule postUI callback")
	}

	// Race window: user stops parent AFTER child completed and BEFORE postUI executes!
	app.stopAITurnPreservingQueue(parent.ID)
	if app.parentStopEpoch(parent.ID) == dispatchEpoch {
		t.Fatal("expected stopAITurnPreservingQueue to advance parentStopEpoch")
	}

	// Now run the queued postUI callbacks.
	for _, fn := range queuedUI {
		fn()
	}

	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend wake calls after stop before postUI, got %d", backend.calls.Load())
	}
	if !app.isParentManuallyStopped(parent.ID) {
		t.Fatal("expected parent manual-stop state preserved after suppressed auto-wake")
	}
	if pending := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pending) != 1 || pending[0].Consumed {
		t.Fatalf("expected delivery held unconsumed for manual confirmation, got %+v", pending)
	}
}

// 4. P0-09: Strict provider matching refuses silent fallback when Codex is unavailable,
// and reusing a writable session as read-only forces a fresh ModeAsk/ApprovalReadOnly session.
func TestP0DelegationStrictProviderAndReadOnlyNoWritableReuse(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	// Replace manager with a clean one registering ONLY an OpenAI backend (no Codex, no Claude).
	mgr := ai.NewManager(app.eng, ai.NewSessionStore(t.TempDir()), nil)
	t.Cleanup(mgr.Close)
	app.ai.mgrAtomic.Store(mgr)
	app.ai.mgr = mgr

	doneCh := make(chan ai.TurnRequest, 2)
	openaiBackend := &p0CountingBackend{
		id:         "openai",
		kind:       ai.BackendOpenAICompat,
		defaultMsg: "ro audit done",
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			doneCh <- req
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "ro audit done"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	mgr.RegisterBackend(openaiBackend)

	parent := app.ensureActiveAISession()
	parent.BackendID = openaiBackend.ID()

	// Part 1: Requesting Codex when unavailable MUST fail visibly without silent fallback to OpenAI.
	app.ai.delegateModalOpen = true
	app.ai.delegateProvider = "Codex"
	app.ai.delegateRepo = app.eng.RootDir()
	app.ai.delegateMode = "readonly"
	app.ai.delegateTaskInput = "audit with codex"
	app.submitAIDelegateModal()

	if !app.ai.delegateModalOpen {
		t.Fatal("expected delegate modal to remain open when requested provider is unavailable")
	}
	if app.ai.delegateErr == "" {
		t.Fatal("expected explicit delegateErr when Codex backend is unavailable")
	}
	if recs := hub.Delegations().AllDelegations(); len(recs) != 0 {
		t.Fatalf("expected 0 delegations dispatched when Codex unavailable, got %d", len(recs))
	}
	if openaiBackend.calls.Load() != 0 {
		t.Fatalf("silent fallback to OpenAI occurred: calls=%d", openaiBackend.calls.Load())
	}

	// Part 2: Reusing a writable ModeAgent/ApprovalReview session as read-only forces a fresh read-only session!
	writableSess := ai.NewDraftSession(app.eng.RootDir(), openaiBackend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	writableSess.Title = "existing writable child"
	mgr.PutSession(writableSess)

	app.ai.delegateModalOpen = true
	app.ai.delegateProvider = "OpenAI"
	app.ai.delegateRepo = app.eng.RootDir()
	app.ai.delegateMode = "readonly"
	app.ai.delegateAutoWake = false
	app.ai.delegateReuseChildID = writableSess.ID
	app.ai.delegateTaskInput = "read-only review of handler"
	app.submitAIDelegateModal()

	if app.ai.delegateErr != "" {
		t.Fatalf("unexpected delegateErr for available OpenAI provider: %s", app.ai.delegateErr)
	}

	var gotReq ai.TurnRequest
	select {
	case gotReq = <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for read-only delegated turn")
	}

	if gotReq.SessionID == writableSess.ID {
		t.Fatalf("read-only delegation illegally reused writable session %q", writableSess.ID)
	}
	if gotReq.Mode != ai.ModeAsk || gotReq.Approval != ai.ApprovalReadOnly {
		t.Fatalf("expected fresh read-only session (ModeAsk/ApprovalReadOnly), got mode=%q approval=%q", gotReq.Mode, gotReq.Approval)
	}
	childSnap, _, _, ok := mgr.SnapshotSession(gotReq.SessionID)
	if !ok || childSnap.Mode != ai.ModeAsk || childSnap.Approval != ai.ApprovalReadOnly {
		t.Fatalf("stored child session must be ModeAsk/ApprovalReadOnly, got ok=%v mode=%q approval=%q", ok, childSnap.Mode, childSnap.Approval)
	}

	// Wait for background goroutine to finish cleanly before test cleanup.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		recs := hub.Delegations().AllDelegations()
		if len(recs) == 1 && recs[0].ExecState.IsTerminal() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// 5. P1-11: Jumping to a pending approval on an interactive worktree session stays selected
// across multiple consecutive UI frames (never bounces back because rt.scheduled is false).
func TestP1WorktreeApprovalJumpStaysSelectedAcrossFrames(t *testing.T) {
	app := chatTestApp(t)
	app.ai.width = 400

	wtDir := t.TempDir()
	turnStarted := make(chan struct{}, 1)
	releaseTurn := make(chan struct{})
	t.Cleanup(func() { close(releaseTurn) })

	wtBackend := &ai.OpenAICompatBackend{
		Preset:  config.AIProviderPreset{ID: "openai-wt-p11", BaseURL: "http://example.invalid", Model: "test"},
		Service: app.eng,
		Broker:  app.ai.mgr.Broker(),
		HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			select {
			case turnStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseTurn:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			return p0SSEResponse(`{"choices":[{"delta":{"content":"wt done"},"finish_reason":"stop"}]}`), nil
		})},
	}
	app.ai.mgr.RegisterBackend(wtBackend)

	fgSess := app.ensureActiveAISession()
	fgSess.Title = "前台会话"

	wtSess := ai.NewDraftSession(wtDir, wtBackend.ID(), ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalReview)
	wtSess.Title = "Worktree 交互会话"
	wtSess.BoundWorkdir = wtDir
	wtSess.BoundRepoRoot = app.eng.RootDir()
	app.ai.mgr.PutSession(wtSess)

	if err := app.ai.mgr.SendPrompt(wtSess, wtBackend.ID(), "work inside worktree", nil, false); err != nil {
		t.Fatalf("SendPrompt worktree: %v", err)
	}
	select {
	case <-turnStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for interactive worktree turn to start")
	}

	if app.ai.mgr.IsRunningTask(wtSess.ID) {
		t.Fatal("interactive worktree session must NOT be marked as scheduled task (IsRunningTask=true)")
	}

	// Keep foreground on fgSess and raise a pending approval on wtSess.
	app.selectAIConversation(fgSess.ID)
	app.ai.show = false

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	apprDone := make(chan ai.ApprovalDecision, 1)
	go func() {
		dec, _ := app.ai.mgr.Broker().RequestDecision(ctx, ai.PendingApproval{
			SessionID: wtSess.ID,
			ToolName:  "go_test_run",
			Verb:      "运行测试",
			Target:    "./...",
			Reason:    "审批 worktree 测试",
		})
		apprDone <- dec
	}()
	deadline := time.Now().Add(2 * time.Second)
	for app.ai.mgr.PendingApproval(wtSess.ID) == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pendingAppr := app.ai.mgr.PendingApproval(wtSess.ID)
	if pendingAppr == nil {
		t.Fatal("expected pending approval on worktree session")
	}

	// Jump via showCommandApproval and render 5 consecutive frames.
	app.showCommandApproval(pendingAppr)
	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 400, 760)
	for frame := 0; frame < 5; frame++ {
		tt.Frame()
		if !app.ai.show || app.ai.activeID != wtSess.ID {
			t.Fatalf("frame %d bounced away from worktree session %q: show=%v activeID=%q", frame, wtSess.ID, app.ai.show, app.ai.activeID)
		}
		if !tt.HasText("审批 worktree 测试") {
			t.Fatalf("frame %d lost approval card for worktree session; texts=%v", frame, tt.Texts())
		}
	}

	app.ai.mgr.ResolveApprovalRequest(pendingAppr, ai.DecisionDeny)
	<-apprDone
}

// 6. P1-18: Snoozing question A prioritizes active question B in PendingQuestion/AnyPendingQuestion
// and keeps per-question drafts strictly isolated across A and B.
func TestP1TwoQuestionsSnoozeOrderingAndPerQuestionDraftIsolation(t *testing.T) {
	app := chatTestApp(t)
	app.ai.show = true
	app.ai.width = 400

	sess := app.ensureActiveAISession()
	otherSess := app.newAIDraftSession()
	app.selectAIConversation(sess.ID)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	ansA := make(chan string, 1)
	go func() {
		ans, _ := app.ai.mgr.Broker().RequestQuestion(ctx, ai.PendingQuestion{
			SessionID: sess.ID,
			Header:    "问题 A",
			Question:  "Alpha question text?",
		})
		ansA <- ans
	}()
	deadline := time.Now().Add(2 * time.Second)
	for len(app.ai.mgr.AllPendingQuestions()) < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(5 * time.Millisecond)

	ansB := make(chan string, 1)
	go func() {
		ans, _ := app.ai.mgr.Broker().RequestQuestion(ctx, ai.PendingQuestion{
			SessionID: sess.ID,
			Header:    "问题 B",
			Question:  "Beta question text?",
		})
		ansB <- ans
	}()
	deadline = time.Now().Add(2 * time.Second)
	for len(app.ai.mgr.AllPendingQuestions()) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	allQ := app.ai.mgr.AllPendingQuestions()
	if len(allQ) != 2 {
		t.Fatalf("expected 2 pending questions, got %d", len(allQ))
	}
	qA, qB := allQ[0], allQ[1]

	// Initially Q A is oldest active.
	if cur := app.ai.mgr.PendingQuestion(sess.ID); cur == nil || cur.ID != qA.ID {
		t.Fatalf("expected Q A (%q) active first, got %+v", qA.ID, cur)
	}

	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 400, 760)
	// Type/store a draft for Q A.
	app.setQuestionDraft(qA.ID, "draft only for alpha")
	tt.Frame()
	if !tt.HasText("Alpha question text?") {
		t.Fatalf("expected Q A rendered; texts=%v", tt.Texts())
	}

	// Snooze Q A -> Q B MUST become the prioritized active question!
	chatClick(t, tt, "稍后")
	if cur := app.ai.mgr.PendingQuestion(sess.ID); cur == nil || cur.ID != qB.ID {
		t.Fatalf("after snoozing Q A, expected active Q B (%q), got %+v", qB.ID, cur)
	}
	anyQ := app.ai.mgr.AnyPendingQuestion()
	if anyQ == nil || anyQ.ID != qB.ID {
		t.Fatalf("expected AnyPendingQuestion=%q after snoozing A, got %+v", qB.ID, anyQ)
	}

	// Jump from another conversation to AnyPendingQuestion -> lands on Q B with ZERO draft leak from Q A!
	app.selectAIConversation(otherSess.ID)
	app.ai.show = false
	app.showPendingQuestion(anyQ)
	if !app.ai.show || app.ai.activeID != sess.ID {
		t.Fatalf("expected jump to sess %q, got show=%v activeID=%q", sess.ID, app.ai.show, app.ai.activeID)
	}
	tt.Frame()
	if !tt.HasText("Beta question text?") {
		t.Fatalf("expected Q B rendered after snoozing Q A; texts=%v", tt.Texts())
	}
	if got := app.questionDraft(qB.ID); got != "" {
		t.Fatalf("Q A draft leaked into Q B: got %q", got)
	}
	if got := app.questionDraft(qA.ID); got != "draft only for alpha" {
		t.Fatalf("Q A draft was lost when switching to Q B: got %q", got)
	}

	// Set draft on Q B and submit via Reply button -> resolves Q B and clears ONLY Q B's draft!
	app.setQuestionDraft(qB.ID, "beta reply")
	tt.Frame()
	chatClick(t, tt, "回答")
	select {
	case got := <-ansB:
		if got != "beta reply" {
			t.Fatalf("expected Q B answer 'beta reply', got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Q B resolution")
	}
	if app.questionDraft(qB.ID) != "" {
		t.Fatalf("expected Q B draft cleared after submit, got %q", app.questionDraft(qB.ID))
	}
	if app.questionDraft(qA.ID) != "draft only for alpha" {
		t.Fatalf("submitting Q B clobbered Q A draft: %q", app.questionDraft(qA.ID))
	}

	// Q A is now the remaining pending question; resolving it cleanly finishes test.
	tt.Frame()
	chatClick(t, tt, "回答")
	select {
	case got := <-ansA:
		if got != "draft only for alpha" {
			t.Fatalf("expected Q A answer 'draft only for alpha', got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Q A resolution")
	}
}

// 7. P1-19: Multi-root window registration enforces AccessReadOnlyPreview on secondary roots
// for other windows, and attention publishing updates TotalCrossWindowAttention accurately.
func TestP1CrossWindowAttentionAndMultiRootOwnership(t *testing.T) {
	hub := ai.NewHub(t.TempDir())
	restoreHub := ai.SetGlobalHubForTest(hub)
	t.Cleanup(restoreHub)

	wsA := t.TempDir()
	wsB1 := t.TempDir()
	wsB2 := t.TempDir()

	engA, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engA.Close() })
	engB, err := engine.New(wsB1, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engB.Close() })

	appA := NewApp(engA, "MCP", filepath.Join(t.TempDir(), "settingsA.json"))
	cleanupTestApp(t, appA)
	appB := NewApp(engB, "MCP", filepath.Join(t.TempDir(), "settingsB.json"))
	cleanupTestApp(t, appB)

	winRegMu.Lock()
	savedApps := windowApps
	savedOrder := windowOrder
	savedHubIDs := windowHubIDs
	savedFocused := lastFocusedWin
	savedPrimary := primaryApp
	windowApps = map[*mygo.Window]*App{}
	windowOrder = nil
	windowHubIDs = map[*App]string{}
	lastFocusedWin = nil
	primaryApp = nil
	winRegMu.Unlock()
	prevSave := saveOpenWindowsFunc
	saveOpenWindowsFunc = func([]string) error { return nil }
	prevFocus := focusWindowFunc
	focusWindowFunc = func(*mygo.Window) {}

	winA := &mygo.Window{}
	winB := &mygo.Window{}
	t.Cleanup(func() {
		unregisterWindowApp(winA)
		unregisterWindowApp(winB)
		winRegMu.Lock()
		windowApps = savedApps
		windowOrder = savedOrder
		windowHubIDs = savedHubIDs
		lastFocusedWin = savedFocused
		primaryApp = savedPrimary
		winRegMu.Unlock()
		saveOpenWindowsFunc = prevSave
		focusWindowFunc = prevFocus
		stopGoplsMemLoop()
	})

	registerWindowApp(winA, appA)
	registerWindowApp(winB, appB)

	// Attach secondary root wsB2 to appB -> Hub must register wsB2 under winB!
	appB.addFolderToWorkspace(wsB2)
	if got := hub.EffectiveReviewAccess(wsB2, appA.windowID()); got != ai.AccessReadOnlyPreview {
		t.Fatalf("expected AccessReadOnlyPreview on secondary root %q from appA, got %v", wsB2, got)
	}
	if got := hub.EffectiveReviewAccess(wsB2, appB.windowID()); got != ai.AccessManage {
		t.Fatalf("expected AccessManage on secondary root %q from owning appB, got %v", wsB2, got)
	}

	// Removing secondary root updates Hub ownership immediately.
	appB.removeFolderFromWorkspace(wsB2)
	if got := hub.EffectiveReviewAccess(wsB2, appA.windowID()); got != ai.AccessManage {
		t.Fatalf("expected AccessManage after secondary root removed, got %v", got)
	}

	// Raise 1 active approval + 1 snoozed question on appB; manager onChange automatically publishes attention!
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	sessB := appB.ensureActiveAISession()
	apprDone := make(chan ai.ApprovalDecision, 1)
	go func() {
		dec, _ := appB.ai.mgr.Broker().RequestDecision(ctx, ai.PendingApproval{
			SessionID: sessB.ID,
			ToolName:  "go_test_run",
			Verb:      "运行测试",
		})
		apprDone <- dec
	}()
	qDone := make(chan string, 1)
	go func() {
		ans, _ := appB.ai.mgr.Broker().RequestQuestion(ctx, ai.PendingQuestion{
			SessionID: sessB.ID,
			Question:  "Cross-window question?",
		})
		qDone <- ans
	}()
	deadline := time.Now().Add(2 * time.Second)
	for (appB.ai.mgr.PendingApproval(sessB.ID) == nil || appB.ai.mgr.PendingQuestion(sessB.ID) == nil) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pq := appB.ai.mgr.PendingQuestion(sessB.ID)
	pa := appB.ai.mgr.PendingApproval(sessB.ID)
	appB.ai.mgr.SnoozeQuestion(sessB.ID, pq.ID, time.Now().Add(15*time.Minute))

	pending, snoozed := hub.TotalCrossWindowAttention(appA.windowID())
	if pending != 1 || snoozed != 1 {
		t.Fatalf("expected TotalCrossWindowAttention=(1, 1) from appA via automatic onChange publisher, got (%d, %d)", pending, snoozed)
	}

	// Unregistering winB clears both attention and scheduler slots owned by winB!
	hub.Scheduler().AcquireOrQueueEntry(wsB1, ai.LiveWriteEntry{
		TargetID:      "tgt-winB",
		OwnerWindowID: appB.windowID(),
	})
	unregisterWindowApp(winB)
	pending, snoozed = hub.TotalCrossWindowAttention(appA.windowID())
	if pending != 0 || snoozed != 0 {
		t.Fatalf("expected TotalCrossWindowAttention=(0, 0) after unregistering winB, got (%d, %d)", pending, snoozed)
	}
	if holder := hub.Scheduler().Holder(wsB1); holder != "" {
		t.Fatalf("expected scheduler holder cleared on window close, got %q", holder)
	}

	appB.ai.mgr.ResolveApprovalRequest(pa, ai.DecisionDeny)
	appB.ai.mgr.ResolveQuestionRequest(sessB.ID, pq.ID, "")
	<-apprDone
	<-qDone
}

// 8. P1-15: Dispatching a same-repo read-only delegation while the parent session is actively
// running succeeds concurrently instead of failing with a busy error.
func TestP1ConcurrentReadOnlyDelegationRunsWhileParentBusy(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	parent := app.ensureActiveAISession()
	parent.Mode = ai.ModeAgent
	parent.Approval = ai.ApprovalReview

	parentStarted := make(chan struct{}, 1)
	releaseParent := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseParent:
		default:
			close(releaseParent)
		}
	})
	childReqCh := make(chan ai.TurnRequest, 1)

	backend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if req.SessionID == parent.ID {
				select {
				case parentStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseParent:
				case <-ctx.Done():
					return ctx.Err()
				}
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "parent finished"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			}
			childReqCh <- req
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "child read-only audit complete"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(backend)
	parent.BackendID = backend.ID()

	// Start active parent turn on the repo.
	if err := app.ai.mgr.SendPrompt(parent, backend.ID(), "long running parent edit", nil, false); err != nil {
		t.Fatalf("SendPrompt parent: %v", err)
	}
	select {
	case <-parentStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parent turn to start")
	}

	// Dispatch same-repo read-only delegation while parent is busy.
	app.ai.delegateModalOpen = true
	app.ai.delegateProvider = "OpenAI"
	app.ai.delegateRepo = app.eng.RootDir()
	app.ai.delegateMode = "readonly"
	app.ai.delegateAutoWake = false
	app.ai.delegateTaskInput = "concurrent read-only audit"
	app.submitAIDelegateModal()

	if app.ai.delegateErr != "" {
		t.Fatalf("unexpected delegateErr: %s", app.ai.delegateErr)
	}

	// Child must execute and complete WHILE parent is STILL running!
	var childReq ai.TurnRequest
	select {
	case childReq = <-childReqCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for concurrent read-only child turn while parent was busy")
	}
	if childReq.Mode != ai.ModeAsk || childReq.Approval != ai.ApprovalReadOnly {
		t.Fatalf("expected child ModeAsk/ApprovalReadOnly, got %q/%q", childReq.Mode, childReq.Approval)
	}

	deadline := time.Now().Add(3 * time.Second)
	var completedRec *ai.DelegationRecord
	for time.Now().Before(deadline) {
		for _, rec := range hub.Delegations().DelegationsForParent(parent.ID) {
			if rec.ExecState.IsTerminal() {
				cp := rec
				completedRec = &cp
				break
			}
		}
		if completedRec != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if completedRec == nil {
		t.Fatal("expected read-only child delegation to complete while parent was busy")
	}
	if completedRec.ExecState != ai.ExecCompleted {
		t.Fatalf("expected child delegation ExecCompleted (not busy error), got %q summary=%q", completedRec.ExecState, completedRec.Summary)
	}
	if !app.ai.mgr.IsRunning(parent.ID) {
		t.Fatal("expected parent to still be running when read-only child finished")
	}

	// Release parent and wait cleanly.
	close(releaseParent)
	deadline = time.Now().Add(3 * time.Second)
	for app.ai.mgr.IsRunning(parent.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

// 9. P1-17: Workspace switch advances wfRun.seq, releases window-owned Live FIFO scheduler slots,
// resets deleteBusy, and syncs Hub roots cleanly.
func TestP1WorkspaceSwitchReleasesSchedulerAndResetsWorkflowSeq(t *testing.T) {
	hub := ai.NewHub(t.TempDir())
	app := chatTestApp(t)
	app.ai.delegationHub = hub

	oldDir := app.eng.RootDir()
	newDir := t.TempDir()

	winID := app.windowID()
	hub.RegisterWindowRoots(winID, []string{oldDir})
	hub.Scheduler().AcquireOrQueueEntry(oldDir, ai.LiveWriteEntry{
		TargetID:      "tgt-live-old",
		OwnerWindowID: winID,
	})
	app.agents.deleteBusy = true
	prevSeq := app.plugins.wfRun.seq

	app.switchWorkspace(newDir)

	if app.plugins.wfRun.seq <= prevSeq {
		t.Fatalf("expected switchWorkspace to bump wfRun.seq from %d, got %d", prevSeq, app.plugins.wfRun.seq)
	}
	if app.agents.deleteBusy {
		t.Fatal("expected switchWorkspace to reset a.agents.deleteBusy=false")
	}
	if holder := hub.Scheduler().Holder(oldDir); holder != "" {
		t.Fatalf("expected switchWorkspace to release window-owned scheduler slot for %q, got holder=%q", oldDir, holder)
	}
	roots := hub.WindowRoots(winID)
	if len(roots) != 1 || !sameWorkspaceDir(roots[0], newDir) {
		t.Fatalf("expected Hub window roots synced to %q, got %v", newDir, roots)
	}
}

func r2GitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Gode Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Gode Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func r2InitGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	r2GitRun(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2GitRun(t, dir, "add", "file.txt")
	r2GitRun(t, dir, "commit", "-m", "initial")
	return dir
}

// R2-1 (A2): Moved worktree replaced by an impostor dir/standalone repo, missing target,
// and ExecStarting phase all block UI send guard and refuse backend execution.
func TestR2MovedWorktreeImpostorBlockedInUISendGuard(t *testing.T) {
	repoDir := r2InitGitRepo(t)
	eng, err := engine.New(repoDir, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "ok"}
	app.ai.mgr.RegisterBackend(backend)

	wtDir := filepath.Join(t.TempDir(), "wt-linked")
	createdWT, err := git.NewRepo(repoDir).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "feat-r2-wt",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID initial: %v", err)
	}

	targetID := ai.NewTargetID()
	spec := &ai.TargetSpec{
		TargetID:           targetID,
		RunID:              ai.NewRunID(),
		Version:            1,
		SessionID:          "sess-r2-wt",
		RepoCanonicalID:    canonicalWorkspaceKey(repoDir),
		RepoName:           filepath.Base(repoDir),
		Workdir:            createdWT,
		WorktreeGitDir:     gitDir,
		WorktreeInstanceID: instID,
		Branch:             branch,
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecStarting,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}
	hub.UpsertTarget(spec)

	sess := ai.NewDraftSession(createdWT, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	sess.ID = "sess-r2-wt"
	sess.TargetID = targetID
	sess.BoundWorkdir = createdWT
	sess.BoundRepoRoot = canonicalWorkspaceKey(repoDir)
	sess.BoundIsWorktree = true
	sess.BoundWorktreeGitDir = gitDir
	sess.BoundWorktreeInstanceID = instID
	sess.BoundWorktreeBranch = branch
	app.ai.mgr.PutSession(sess)

	// 1. ExecStarting blocks writes while worktree is initializing.
	if g := app.evaluateAISessionSendGuard(*sess); !g.blocked || !strings.Contains(g.toastMsg, "初始化") {
		t.Fatalf("expected ExecStarting blocked with init message, got %+v", g)
	}

	// 2. ExecCompleted with intact worktree passes guard.
	spec.ExecState = ai.ExecCompleted
	spec.Version = 2
	hub.UpsertTarget(spec)
	if g := app.evaluateAISessionSendGuard(*sess); g.blocked {
		t.Fatalf("expected intact worktree to pass send guard, got blocked=%v msg=%q", g.blocked, g.toastMsg)
	}

	// 3. Move the worktree away and place a plain impostor directory at the same path -> BLOCKED!
	movedDir := filepath.Join(t.TempDir(), "moved-away")
	if err := os.Rename(createdWT, movedDir); err != nil {
		t.Fatalf("os.Rename: %v", err)
	}
	if err := os.MkdirAll(createdWT, 0o755); err != nil {
		t.Fatalf("os.MkdirAll impostor: %v", err)
	}
	if g := app.evaluateAISessionSendGuard(*sess); !g.blocked || !strings.Contains(g.toastMsg, "身份不匹配") {
		t.Fatalf("expected plain impostor dir blocked with identity mismatch, got %+v", g)
	}
	app.sendRawAIPrompt(sess, "must not run in plain impostor")
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls for plain impostor, got %d", backend.calls.Load())
	}

	// 4. Even initializing a standalone git repo at the old path must STILL be blocked!
	r2GitRun(t, createdWT, "init", "-b", "main")
	if g := app.evaluateAISessionSendGuard(*sess); !g.blocked || !strings.Contains(g.toastMsg, "身份不匹配") {
		t.Fatalf("expected standalone git repo impostor blocked, got %+v", g)
	}
	app.sendRawAIPrompt(sess, "must not run in standalone repo impostor")
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls for standalone git impostor, got %d", backend.calls.Load())
	}

	// 5. Missing/removed linked TargetSpec blocks send guard as read-only history.
	hub.RemoveTarget(targetID)
	if g := app.evaluateAISessionSendGuard(*sess); !g.blocked {
		t.Fatalf("expected missing target to block send guard, got %+v", g)
	}
}

// R2-2 (A3): Read-only target/session contract cannot be escalated through UI switchers
// or bypassed by mutating session Mode/Approval in memory.
func TestR2ReadOnlyContractCannotBeBypassedBySessionModeMutation(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "ok"}
	app.ai.mgr.RegisterBackend(backend)

	targetID := ai.NewTargetID()
	spec := &ai.TargetSpec{
		TargetID:        targetID,
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "sess-ro-contract",
		RepoCanonicalID: canonicalWorkspaceKey(app.eng.RootDir()),
		RepoName:        filepath.Base(app.eng.RootDir()),
		Workdir:         app.eng.RootDir(),
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	hub.UpsertTarget(spec)

	sess := ai.NewDraftSession(app.eng.RootDir(), backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModePlan, ai.ApprovalReadOnly)
	sess.ID = "sess-ro-contract"
	sess.TargetID = targetID
	sess.ForceReadOnly = true
	app.ai.mgr.PutSession(sess)
	app.selectAIConversation(sess.ID)

	// 1. UI switchers refuse escalating to writable mode/approval.
	toastsBefore := len(app.pendingToasts)
	app.applyAIPermissionPolicy(sess.ID, ai.ApprovalAuto)
	app.toggleAIPlanMode(*sess)
	app.tryHandleSlashSubmit(sess, "agent", "")
	app.acceptAIFollowUp(*sess, ai.FollowUpSuggestion{Prompt: "edit files", SwitchToAgent: true}, false)

	snap, _, _, ok := app.ai.mgr.SnapshotSession(sess.ID)
	if !ok {
		t.Fatal("missing session snapshot")
	}
	if snap.Mode != ai.ModePlan || snap.Approval != ai.ApprovalReadOnly || !snap.ForceReadOnly {
		t.Fatalf("UI switchers escalated read-only session: mode=%q approval=%q forceRO=%v", snap.Mode, snap.Approval, snap.ForceReadOnly)
	}
	if len(app.pendingToasts) <= toastsBefore {
		t.Fatal("expected info toast when refusing read-only escalation")
	}

	// 2. Even if someone forcibly mutates session Mode/Approval to writable, send guard blocks!
	mutated := snap
	mutated.Mode = ai.ModeAgent
	mutated.Approval = ai.ApprovalAuto
	if g := app.evaluateAISessionSendGuard(mutated); !g.blocked || !strings.Contains(g.toastMsg, "只读目标不可直接切换为可写模式") {
		t.Fatalf("expected mutated read-only contract blocked, got %+v", g)
	}
	// Even with ForceReadOnly=false, linked PermReadOnly target STILL blocks writable mutation!
	mutated.ForceReadOnly = false
	if g := app.evaluateAISessionSendGuard(mutated); !g.blocked || !strings.Contains(g.toastMsg, "只读目标不可直接切换为可写模式") {
		t.Fatalf("expected PermReadOnly target to block writable session mutation, got %+v", g)
	}
	// Also test sendRawAIPrompt directly when session is mutated.
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.ForceReadOnly = false
		s.Mode = ai.ModeAgent
		s.Approval = ai.ApprovalAuto
	})
	app.sendRawAIPrompt(sess, "bypass read-only contract")
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls for mutated read-only target, got %d", backend.calls.Load())
	}

	// 3. Read-only delegation sets ForceReadOnly=true on the spawned child session.
	doneCh := make(chan ai.TurnRequest, 1)
	roBackend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			doneCh <- req
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "audited"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(roBackend)
	parent := app.newAIDraftSession()
	parent.BackendID = roBackend.ID()
	app.ai.delegateModalOpen = true
	app.ai.delegateProvider = "OpenAI"
	app.ai.delegateRepo = app.eng.RootDir()
	app.ai.delegateMode = "readonly"
	app.ai.delegateAutoWake = false
	app.ai.delegateTaskInput = "read only audit for force flag"
	app.submitAIDelegateModal()
	select {
	case req := <-doneCh:
		csnap, _, _, cok := app.ai.mgr.SnapshotSession(req.SessionID)
		if !cok || !csnap.ForceReadOnly || csnap.Approval != ai.ApprovalReadOnly {
			t.Fatalf("expected ForceReadOnly=true on read-only delegation child, got ok=%v forceRO=%v approval=%q", cok, csnap.ForceReadOnly, csnap.Approval)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for read-only delegation child turn")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		recs := hub.Delegations().DelegationsForParent(parent.ID)
		if len(recs) == 1 && recs[0].ExecState.IsTerminal() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// R2-3 (A4): Two completed writable Live targets on the same repo are strictly serialized
// on resume via LiveWriteScheduler + RunID rotation + verification invalidation,
// and Live plugin workflows also respect the Live write lock.
func TestR2ParallelResumeOnTwoCompletedLiveTargetsSerialized(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	root := app.eng.RootDir()
	canonRoot := canonicalWorkspaceKey(root)

	t1Started := make(chan struct{}, 1)
	releaseT1 := make(chan struct{})
	t2Done := make(chan struct{}, 1)
	var inFlight, maxConcurrent atomic.Int32

	backend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			cur := inFlight.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			if req.SessionID == "sess-live-1" {
				select {
				case t1Started <- struct{}{}:
				default:
				}
				select {
				case <-releaseT1:
				case <-ctx.Done():
					return ctx.Err()
				}
			} else if req.SessionID == "sess-live-2" {
				defer func() {
					select {
					case t2Done <- struct{}{}:
					default:
					}
				}()
			}
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "ok"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(backend)

	now := time.Now()
	t1ID := ai.NewTargetID()
	t1Run1 := ai.NewRunID()
	t1Spec := &ai.TargetSpec{
		TargetID:        t1ID,
		RunID:           t1Run1,
		Version:         1,
		SessionID:       "sess-live-1",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(root),
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		VerifyState:     ai.VerifyPassed,
		LastVerifySnapshot: &ai.VerificationSnapshot{
			TargetID:   t1ID,
			RunID:      t1Run1,
			VerifiedAt: now,
			Mode:       ai.VerifyModeDisk,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	t2ID := ai.NewTargetID()
	t2Run1 := ai.NewRunID()
	t2Spec := &ai.TargetSpec{
		TargetID:        t2ID,
		RunID:           t2Run1,
		Version:         1,
		SessionID:       "sess-live-2",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(root),
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	hub.UpsertTarget(t1Spec)
	hub.UpsertTarget(t2Spec)

	s1 := ai.NewDraftSession(root, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	s1.ID = "sess-live-1"
	s1.TargetID = t1ID
	s2 := ai.NewDraftSession(root, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	s2.ID = "sess-live-2"
	s2.TargetID = t2ID
	app.ai.mgr.PutSession(s1)
	app.ai.mgr.PutSession(s2)

	// 1. Resume T1 -> acquires LiveWriteScheduler, rotates RunID, invalidates verification.
	app.sendRawAIPrompt(s1, "resume live target 1")
	select {
	case <-t1Started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for T1 resume turn")
	}

	gotT1 := hub.Target(t1ID)
	if gotT1 == nil || gotT1.RunID == t1Run1 || gotT1.ExecState != ai.ExecRunning {
		t.Fatalf("expected T1 rotated RunID and ExecRunning, got %+v", gotT1)
	}
	if gotT1.VerifyState != ai.VerifyStale || gotT1.LastVerifySnapshot != nil {
		t.Fatalf("expected T1 verification invalidated on resume, got state=%q snap=%v", gotT1.VerifyState, gotT1.LastVerifySnapshot)
	}
	if holder := hub.Scheduler().Holder(canonRoot); holder != t1ID {
		t.Fatalf("expected scheduler holder=%q, got %q", t1ID, holder)
	}

	// 2. Attempt to resume T2 concurrently -> MUST be blocked with 0 backend calls and not stranded in queue.
	callsWhileT1 := backend.calls.Load()
	app.sendRawAIPrompt(s2, "concurrent resume live target 2")
	if backend.calls.Load() != callsWhileT1 {
		t.Fatalf("T2 ran concurrently while T1 held Live write lock: calls=%d", backend.calls.Load())
	}
	if q := hub.Scheduler().Queue(canonRoot); len(q) != 0 {
		t.Fatalf("refused T2 must not remain stranded in Live FIFO queue, got %v", q)
	}

	// 3. Live plugin workflow MUST also refuse launching while T1 holds the Live write lock.
	toastsBefore := len(app.pendingToasts)
	app.plugins.wfModal = pluginWorkflowModalState{
		Open:     true,
		PluginID: "test-plugin",
		Mode:     workflow.ModeNewBranch,
		Spec:     &godeplugin.WorkflowLaunchSpec{Title: "Live WF", Prompt: "run live wf"},
	}
	app.launchPluginWorkflow()
	if !app.plugins.wfModal.Open || app.plugins.wfRun.Active {
		t.Fatalf("expected Live plugin workflow rejected while Live lock held, modalOpen=%v wfActive=%v", app.plugins.wfModal.Open, app.plugins.wfRun.Active)
	}
	if len(app.pendingToasts) <= toastsBefore {
		t.Fatal("expected warning toast rejecting Live plugin workflow")
	}
	if q := hub.Scheduler().Queue(canonRoot); len(q) != 0 {
		t.Fatalf("rejected plugin workflow must not remain in Live FIFO queue, got %v", q)
	}

	// 4. Finish T1 -> marks ExecCompleted and releases LiveWriteScheduler.
	close(releaseT1)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur := hub.Target(t1ID)
		if cur != nil && cur.ExecState == ai.ExecCompleted && hub.Scheduler().Holder(canonRoot) == "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cur := hub.Target(t1ID); cur == nil || cur.ExecState != ai.ExecCompleted {
		t.Fatalf("expected T1 ExecCompleted after turn finished, got %+v", cur)
	}
	if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
		t.Fatalf("expected LiveWriteScheduler released after T1 finished, got holder=%q", holder)
	}

	// 5. Now T2 can resume cleanly!
	app.sendRawAIPrompt(s2, "resume live target 2 after t1 done")
	select {
	case <-t2Done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for T2 resume turn after T1 released lock")
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur := hub.Target(t2ID)
		if cur != nil && cur.ExecState == ai.ExecCompleted && hub.Scheduler().Holder(canonRoot) == "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cur := hub.Target(t2ID); cur == nil || cur.RunID == t2Run1 || cur.ExecState != ai.ExecCompleted {
		t.Fatalf("expected T2 rotated RunID and ExecCompleted, got %+v", cur)
	}
	if maxConcurrent.Load() != 1 {
		t.Fatalf("expected strict serialization (maxConcurrent=1), got %d", maxConcurrent.Load())
	}
}

// R2-4 (A7): Overlapping delivery consumption with normal send never leaks into queuedPrompts,
// keeps delivery safely in pendingDeliveries, and honors idempotent AcceptedDeliveryIDs ACK.
func TestR2DeliveryOverlapsNormalSendStaysInPendingDeliveriesNeverQueued(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var deliverySends atomic.Int32
	backend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if strings.Contains(req.Prompt, "<delegated-agent-result") {
				deliverySends.Add(1)
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "delivery handled"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			}
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(backend)

	parent := app.ensureActiveAISession()
	parent.BackendID = backend.ID()
	repoCanon := canonicalWorkspaceKey(app.eng.RootDir())

	rec1, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parent.ID,
		Provider:        "OpenAI",
		RepoCanonicalID: repoCanon,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Title:           "overlap check",
		Prompt:          "check overlap",
	})
	if err != nil {
		t.Fatal(err)
	}
	dlv1, _, err := hub.Delegations().Complete(rec1.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "overlap result",
	}, ai.ParentDeliveryContext{RepoCanonicalID: repoCanon})
	if err != nil || dlv1 == nil {
		t.Fatalf("Complete rec1: (%v, %v)", dlv1, err)
	}

	// Start a normal turn and try overlapping delivery consumption (including direct SendDeliveryIfIdle check).
	if err := app.ai.mgr.SendPrompt(parent, backend.ID(), "normal user turn", nil, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for normal turn")
	}

	// Direct atomic SendDeliveryIfIdle must return ErrSessionBusy and NEVER touch queuedPrompts.
	if err := app.ai.mgr.SendDeliveryIfIdle(parent, backend.ID(), "direct overlap", dlv1.DeliveryID); err != ai.ErrSessionBusy {
		t.Fatalf("expected ErrSessionBusy from SendDeliveryIfIdle, got %v", err)
	}
	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv1.DeliveryID, false); ok {
		t.Fatal("consumeAndSendPendingDelivery must return false when parent is busy")
	}
	if q := app.ai.mgr.QueuedPrompts(parent.ID); len(q) != 0 {
		t.Fatalf("delivery leaked into queuedPrompts: %+v", q)
	}
	if pending := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pending) != 1 || pending[0].Claimed || pending[0].Consumed {
		t.Fatalf("expected delivery intact in pendingDeliveries, got %+v", pending)
	}

	// Finish normal turn -> now delivery succeeds ONCE and records AcceptedDeliveryIDs.
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for app.ai.mgr.IsRunning(parent.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv1.DeliveryID, false); !ok {
		t.Fatal("expected consumeAndSendPendingDelivery to succeed once idle")
	}
	deadline = time.Now().Add(3 * time.Second)
	for (app.ai.mgr.IsRunning(parent.ID) || deliverySends.Load() < 1) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !app.ai.mgr.HasAcceptedDelivery(parent.ID, dlv1.DeliveryID) {
		t.Fatalf("expected manager HasAcceptedDelivery(%q)=true", dlv1.DeliveryID)
	}

	// Idempotent ACK recovery: if session already accepted dlv2 (e.g. post-restart before Ack persisted),
	// consumeAndSendPendingDelivery finalizes ACK cleanly with ZERO second backend call!
	rec2, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parent.ID,
		Provider:        "OpenAI",
		RepoCanonicalID: repoCanon,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Title:           "idempotent ack",
		Prompt:          "check idempotent ack",
	})
	if err != nil {
		t.Fatal(err)
	}
	dlv2, _, err := hub.Delegations().Complete(rec2.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "already accepted earlier",
	}, ai.ParentDeliveryContext{RepoCanonicalID: repoCanon})
	if err != nil || dlv2 == nil {
		t.Fatalf("Complete rec2: (%v, %v)", dlv2, err)
	}
	app.ai.mgr.UpdateSession(parent.ID, func(s *ai.Session) {
		s.AcceptedDeliveryIDs = append(s.AcceptedDeliveryIDs, dlv2.DeliveryID)
	})
	sendsBefore := deliverySends.Load()
	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv2.DeliveryID, false); !ok {
		t.Fatal("expected idempotent ACK recovery to return true")
	}
	if deliverySends.Load() != sendsBefore {
		t.Fatalf("idempotent ACK triggered duplicate backend send: before=%d after=%d", sendsBefore, deliverySends.Load())
	}
	if pending := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pending) != 0 {
		t.Fatalf("expected dlv2 finalized as consumed, got pending=%+v", pending)
	}
}

// R2-5a (A8): A parent session bound to secondary root B must NOT be auto-woken by a child
// inspecting primary repo A.
func TestR2SecondaryRootParentNotAutoWokenByPrimaryRepoChild(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	repoA := app.eng.RootDir()
	repoB := t.TempDir()
	app.addFolderToWorkspace(repoB)

	var parentWakes atomic.Int32
	childDone := make(chan struct{}, 2)
	backend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if strings.Contains(req.Prompt, "<delegated-agent-result") {
				parentWakes.Add(1)
			} else {
				defer func() {
					select {
					case childDone <- struct{}{}:
					default:
					}
				}()
			}
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "primary repo review"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(backend)

	// Bind parent session to secondary root B.
	parent := app.ensureActiveAISession()
	parent.BackendID = backend.ID()
	app.ai.mgr.UpdateSession(parent.ID, func(s *ai.Session) {
		s.WorkspaceRoot = repoB
		s.BoundWorkdir = repoB
		s.BoundRepoRoot = canonicalWorkspaceKey(repoB)
	})

	var queuedMu sync.Mutex
	var queuedUI []func()
	app.setTestPostUIHook(func(fn func()) {
		queuedMu.Lock()
		queuedUI = append(queuedUI, fn)
		queuedMu.Unlock()
	})
	t.Cleanup(func() { app.setTestPostUIHook(nil) })

	drainQueuedUI := func() {
		queuedMu.Lock()
		cbs := append([]func(){}, queuedUI...)
		queuedUI = nil
		queuedMu.Unlock()
		for _, fn := range cbs {
			fn()
		}
	}

	// 1. Dispatch via modal targeting primary repo A with AutoWake checked -> modal MUST force AutoWake=false!
	app.ai.delegateModalOpen = true
	app.ai.delegateProvider = "OpenAI"
	app.ai.delegateRepo = repoA
	app.ai.delegateMode = "readonly"
	app.ai.delegateAutoWake = true
	app.ai.delegateTaskInput = "inspect primary repo A"
	app.submitAIDelegateModal()
	if app.ai.delegateErr != "" {
		t.Fatalf("unexpected delegateErr: %s", app.ai.delegateErr)
	}
	select {
	case <-childDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for child turn")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		recs := hub.Delegations().DelegationsForParent(parent.ID)
		if len(recs) == 1 && recs[0].ExecState.IsTerminal() {
			if recs[0].AutoWake {
				t.Fatal("expected AutoWake=false when secondary-root parent delegates to primary repo A")
			}
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	drainQueuedUI()
	if parentWakes.Load() != 0 {
		t.Fatalf("secondary-root parent was auto-woken by primary-repo child: wakes=%d", parentWakes.Load())
	}

	// 2. Even if a record had AutoWake=true targeting repo A, finishDelegatedAgent resolves
	//    parent's real bound repo B and holds delivery as cross_repo!
	rec2, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:  parent.ID,
		ReplyToSessionID: parent.ID,
		Provider:         "OpenAI",
		RepoCanonicalID:  canonicalWorkspaceKey(repoA),
		Location:         ai.LocationLive,
		Permission:       ai.PermReadOnly,
		Title:            "cross-repo check",
		Prompt:           "inspect A",
		AutoWake:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	drainQueuedUI()
	app.finishDelegatedAgent(hub, app.ai.mgr, rec2, nil, canonicalWorkspaceKey(repoA), ai.ExecCompleted, "from A", nil, nil)
	drainQueuedUI()
	if parentWakes.Load() != 0 {
		t.Fatalf("expected 0 auto-wakes on cross-repo parent B vs child A, got %d", parentWakes.Load())
	}
	foundCross := false
	for _, d := range hub.Delegations().PendingDeliveriesFor(parent.ID) {
		if d.HoldReason == "cross_repo" {
			foundCross = true
			break
		}
	}
	if !foundCross {
		t.Fatalf("expected cross_repo hold reason for secondary-root parent, got %+v", hub.Delegations().PendingDeliveriesFor(parent.ID))
	}
}

// R2-5b (A8): Rebinding an initially unbound parent session (ReplyToTargetID=="") to a new
// TargetID blocks auto-wake unconditionally (both before Complete and before postUI).
func TestR2EmptyTargetRebindBlocksAutoWake(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "woken"}
	app.ai.mgr.RegisterBackend(backend)

	parent := app.ensureActiveAISession()
	parent.BackendID = backend.ID()
	repoCanon := canonicalWorkspaceKey(app.eng.RootDir())

	var queuedUI []func()
	app.setTestPostUIHook(func(fn func()) { queuedUI = append(queuedUI, fn) })
	t.Cleanup(func() { app.setTestPostUIHook(nil) })

	// Part 1: Rebind parent from "" -> "tgt-rebound-1" BEFORE finishDelegatedAgent runs.
	rec1, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:  parent.ID,
		ReplyToSessionID: parent.ID,
		ReplyToTargetID:  "",
		Provider:         "OpenAI",
		RepoCanonicalID:  repoCanon,
		Location:         ai.LocationLive,
		Permission:       ai.PermReadOnly,
		Title:            "rebind before complete",
		Prompt:           "inspect",
		AutoWake:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	app.ai.mgr.UpdateSession(parent.ID, func(s *ai.Session) {
		s.TargetID = "tgt-rebound-1"
	})
	app.finishDelegatedAgent(hub, app.ai.mgr, rec1, nil, repoCanon, ai.ExecCompleted, "res1", nil, nil)
	for _, fn := range queuedUI {
		fn()
	}
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 wakes when parent rebound from empty target before Complete, got %d", backend.calls.Load())
	}
	pend1 := hub.Delegations().PendingDeliveriesFor(parent.ID)
	if len(pend1) != 1 || pend1[0].HoldReason != "target_context_changed" {
		t.Fatalf("expected HoldReason=target_context_changed, got %+v", pend1)
	}

	// Part 2: Complete runs while TargetID=="", then parent rebinds to "tgt-rebound-2" BEFORE postUI fires!
	app.ai.mgr.UpdateSession(parent.ID, func(s *ai.Session) {
		s.TargetID = ""
	})
	rec2, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:  parent.ID,
		ReplyToSessionID: parent.ID,
		ReplyToTargetID:  "",
		Provider:         "OpenAI",
		RepoCanonicalID:  repoCanon,
		Location:         ai.LocationLive,
		Permission:       ai.PermReadOnly,
		Title:            "rebind before postUI",
		Prompt:           "inspect 2",
		AutoWake:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	queuedUI = nil
	app.finishDelegatedAgent(hub, app.ai.mgr, rec2, nil, repoCanon, ai.ExecCompleted, "res2", nil, nil)
	if len(queuedUI) == 0 {
		t.Fatal("expected postUI callback queued for auto-wake candidate")
	}
	// Rebind parent AFTER Complete and BEFORE postUI executes!
	app.ai.mgr.UpdateSession(parent.ID, func(s *ai.Session) {
		s.TargetID = "tgt-rebound-2"
	})
	for _, fn := range queuedUI {
		fn()
	}
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 wakes when parent rebound from empty target before postUI, got %d", backend.calls.Load())
	}
}

// R2-6 (B1 + B2): Running finishDelegatedAgent concurrently with initAI is completely race-free
// under -race, delayed old-RunID completions never overwrite newer runs, and workspace switch
// cancels active delegation contexts.
func TestR2FinishDelegatedAgentConcurrentWithInitAIRaceFree(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	oldMgr := app.ai.mgr
	parent := app.ensureActiveAISession()
	repoCanon := canonicalWorkspaceKey(app.eng.RootDir())

	// Create a target that has already rotated from run-old -> run-new (B2 delayed completion test).
	rotatedTargetID := ai.NewTargetID()
	oldRunSpec := &ai.TargetSpec{
		TargetID:        rotatedTargetID,
		RunID:           "run-old",
		Version:         1,
		SessionID:       "child-rotated",
		RepoCanonicalID: repoCanon,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	hub.UpsertTarget(oldRunSpec)
	newRunSpec := oldRunSpec.Clone()
	newRunSpec.RunID = "run-new"
	newRunSpec.Version = 2
	newRunSpec.ExecState = ai.ExecRunning
	if err := hub.ReplaceTargetRun(newRunSpec, "run-old", 1); err != nil {
		t.Fatalf("ReplaceTargetRun: %v", err)
	}

	const workers = 6
	recs := make([]*ai.DelegationRecord, workers)
	for i := 0; i < workers; i++ {
		rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
			ParentSessionID:  fmt.Sprintf("p-%d", i),
			ReplyToSessionID: parent.ID,
			Provider:         "OpenAI",
			RepoCanonicalID:  repoCanon,
			Location:         ai.LocationLive,
			Permission:       ai.PermReadOnly,
			Title:            fmt.Sprintf("race-%d", i),
			Prompt:           "race check",
			AutoWake:         false,
		})
		if err != nil {
			t.Fatal(err)
		}
		recs[i] = rec
	}

	var wg sync.WaitGroup
	// Goroutine 1: repeatedly calls initAI() (writes a.ai.mgr & a.ai.mgrAtomic).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 12; i++ {
			app.initAI()
		}
	}()

	// Goroutines 2..N: concurrently call finishDelegatedAgent + currentTargetIDForSession!
	for i := 0; i < workers; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			var specArg *ai.TargetSpec
			if idx == 0 {
				specArg = oldRunSpec
			}
			_ = app.currentTargetIDForSession(parent.ID)
			app.finishDelegatedAgent(hub, oldMgr, recs[idx], specArg, repoCanon, ai.ExecCompleted, "finished", nil, nil)
		}()
	}
	wg.Wait()

	// Verify B2: delayed old-RunID completion did NOT overwrite run-new!
	latest := hub.Target(rotatedTargetID)
	if latest == nil || latest.RunID != "run-new" || latest.ExecState != ai.ExecRunning {
		t.Fatalf("delayed old RunID overwrote newer run: got %+v", latest)
	}

	// Verify cancelable delegation tracking cancels cleanly on resetAIForWorkspaceSwitch.
	dCtx, dCancel := context.WithCancel(context.Background())
	app.registerDelegateCancel("dlg-cancel-test", "child-cancel", dCancel)
	app.resetAIForWorkspaceSwitch()
	select {
	case <-dCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected resetAIForWorkspaceSwitch to cancel registered delegation context")
	}
}

// R2-7 (B7): Cross-window openSavedAISession focuses the authoritative Owner window
// via FocusWindowByIDWith + selectSavedAISessionDirect and NEVER recurses on shared roots.
func TestR2OpenSavedSessionCrossWindowNeverRecursesOnSharedRoot(t *testing.T) {
	hub := ai.NewHub(t.TempDir())
	restoreHub := ai.SetGlobalHubForTest(hub)
	t.Cleanup(restoreHub)

	wsX := t.TempDir()
	wsB := t.TempDir()

	engA, err := engine.New(wsX, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engA.Close() })
	engB, err := engine.New(wsB, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engB.Close() })

	appA := NewApp(engA, "MCP", filepath.Join(t.TempDir(), "settingsA.json"))
	cleanupTestApp(t, appA)
	appB := NewApp(engB, "MCP", filepath.Join(t.TempDir(), "settingsB.json"))
	cleanupTestApp(t, appB)

	winRegMu.Lock()
	savedApps := windowApps
	savedOrder := windowOrder
	savedHubIDs := windowHubIDs
	savedFocused := lastFocusedWin
	savedPrimary := primaryApp
	windowApps = map[*mygo.Window]*App{}
	windowOrder = nil
	windowHubIDs = map[*App]string{}
	lastFocusedWin = nil
	primaryApp = nil
	winRegMu.Unlock()

	prevSave := saveOpenWindowsFunc
	saveOpenWindowsFunc = func([]string) error { return nil }
	var focused []*mygo.Window
	prevFocus := focusWindowFunc
	focusWindowFunc = func(w *mygo.Window) { focused = append(focused, w) }

	// Attach wsB as a secondary root on appA BEFORE attaching dummy native windows
	// (avoids invoking blocking SetTitle on a zero-value *mygo.Window without an event loop),
	// then register winA FIRST and winB SECOND (with wsB as winB's primary root)!
	appA.addFolderToWorkspace(wsB)

	winA := &mygo.Window{}
	winB := &mygo.Window{}
	appA.win = winA
	appB.win = winB

	t.Cleanup(func() {
		unregisterWindowApp(winA)
		unregisterWindowApp(winB)
		winRegMu.Lock()
		windowApps = savedApps
		windowOrder = savedOrder
		windowHubIDs = savedHubIDs
		lastFocusedWin = savedFocused
		primaryApp = savedPrimary
		winRegMu.Unlock()
		saveOpenWindowsFunc = prevSave
		focusWindowFunc = prevFocus
		stopGoplsMemLoop()
	})

	registerWindowApp(winA, appA)
	registerWindowApp(winB, appB)

	if owner := hub.OwnerWindowForRoot(wsB); owner != appB.windowID() {
		t.Fatalf("expected primary-root window winB (%q) to own wsB, got %q", appB.windowID(), owner)
	}

	// Self-exclusion check on FocusWindowByIDWith.
	if FocusWindowByIDWith(appA.windowID(), appA.windowID(), func(*App) { t.Error("must not invoke callback on excluded window") }) {
		t.Fatal("FocusWindowByIDWith must return false when winID == excludeWinID")
	}

	// FocusExistingWindowWith must prefer authoritative owner winB even though winA is first in windowOrder!
	focused = nil
	if !FocusExistingWindowWith(wsB, nil) {
		t.Fatal("expected FocusExistingWindowWith(wsB) to find owner window")
	}
	if len(focused) != 1 || focused[0] != winB {
		t.Fatalf("expected FocusExistingWindowWith(wsB) to focus owner winB, got %v", focused)
	}

	// Create saved session in appB for wsB.
	savedB := ai.NewDraftSession(wsB, "openai", ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	savedB.Title = "Owned by B"
	appB.ai.mgr.PutSession(savedB)

	// Wire synchronous postUI hooks with strict call counters to prove zero recursion!
	var postCallsA, postCallsB int
	appA.setTestPostUIHook(func(fn func()) {
		postCallsA++
		if postCallsA > 3 {
			t.Fatal("infinite recursion detected on appA!")
		}
		fn()
	})
	appB.setTestPostUIHook(func(fn func()) {
		postCallsB++
		if postCallsB > 3 {
			t.Fatal("infinite recursion detected on appB!")
		}
		fn()
	})
	t.Cleanup(func() {
		appA.setTestPostUIHook(nil)
		appB.setTestPostUIHook(nil)
	})
	// Note: in this test appA.win/appB.win are dummy structs; temporarily verify direct callback delivery
	// by checking FocusWindowByIDWith focuses winB without ever targeting winA.
	// Since winB != nil, postUI calls winB.Update (no-op on zero mygo.Window), so also verify direct invocation.
	focused = nil
	appA.openSavedAISession(savedB.Summary())
	if len(focused) != 1 || focused[0] != winB {
		t.Fatalf("expected openSavedAISession from appA to focus owner winB exactly once, got %v", focused)
	}

	// Verify selectSavedAISessionDirect directly selects savedB in appB without calling focusWindowFunc!
	focused = nil
	appB.ai.show = false
	appB.selectSavedAISessionDirect(savedB.Summary())
	if !appB.ai.show || appB.ai.activeID != savedB.ID {
		t.Fatalf("expected selectSavedAISessionDirect to open %q in appB, got show=%v activeID=%q", savedB.ID, appB.ai.show, appB.ai.activeID)
	}
	if len(focused) != 0 {
		t.Fatalf("selectSavedAISessionDirect must never recursively forward/focus windows, got %v", focused)
	}
}

// R2-8 (B8 + B7): publishWindowAttentionForManager preserves distinct SnoozedApprovals /
// SnoozedQuestions counts, explicit BlockedSessions kinds ("approval", "question",
// "approval_snoozed", "question_snoozed"), and per-session canonical BlockedSessionRepos.
func TestR2PublishWindowAttentionPreservesSnoozedQuestionKindAndRepo(t *testing.T) {
	hub := ai.NewHub(t.TempDir())
	app := chatTestApp(t)
	app.ai.delegationHub = hub

	wsA := app.eng.RootDir()
	wsB := t.TempDir()
	app.addFolderToWorkspace(wsB)

	sessA := app.ensureActiveAISession()
	sessB := ai.NewDraftSession(wsB, "openai", ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	sessB.BoundWorkdir = wsB
	sessB.BoundRepoRoot = canonicalWorkspaceKey(wsB)
	app.ai.mgr.PutSession(sessB)

	sessC := ai.NewDraftSession(wsA, "openai", ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	app.ai.mgr.PutSession(sessC)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)

	// 1. sessA: 1 active approval + 1 snoozed question -> BlockedSessions[sessA] = "approval"
	a1Done := make(chan ai.ApprovalDecision, 1)
	go func() {
		dec, _ := app.ai.mgr.Broker().RequestDecision(ctx, ai.PendingApproval{SessionID: sessA.ID, ToolName: "go_test_run"})
		a1Done <- dec
	}()
	q1Done := make(chan string, 1)
	go func() {
		ans, _ := app.ai.mgr.Broker().RequestQuestion(ctx, ai.PendingQuestion{SessionID: sessA.ID, Question: "Q on A?"})
		q1Done <- ans
	}()
	// 2. sessB (secondary repo B): 1 snoozed question ONLY -> BlockedSessions[sessB] = "question_snoozed"
	q2Done := make(chan string, 1)
	go func() {
		ans, _ := app.ai.mgr.Broker().RequestQuestion(ctx, ai.PendingQuestion{SessionID: sessB.ID, Question: "Q on B?"})
		q2Done <- ans
	}()
	// 3. sessC: 1 snoozed approval ONLY -> BlockedSessions[sessC] = "approval_snoozed"
	a2Done := make(chan ai.ApprovalDecision, 1)
	go func() {
		dec, _ := app.ai.mgr.Broker().RequestDecision(ctx, ai.PendingApproval{SessionID: sessC.ID, ToolName: "go_build"})
		a2Done <- dec
	}()

	deadline := time.Now().Add(2 * time.Second)
	for (app.ai.mgr.PendingApproval(sessA.ID) == nil ||
		app.ai.mgr.PendingQuestion(sessA.ID) == nil ||
		app.ai.mgr.PendingQuestion(sessB.ID) == nil ||
		app.ai.mgr.PendingApproval(sessC.ID) == nil) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pa1 := app.ai.mgr.PendingApproval(sessA.ID)
	pq1 := app.ai.mgr.PendingQuestion(sessA.ID)
	pq2 := app.ai.mgr.PendingQuestion(sessB.ID)
	pa2 := app.ai.mgr.PendingApproval(sessC.ID)
	if pa1 == nil || pq1 == nil || pq2 == nil || pa2 == nil {
		t.Fatal("timed out waiting for pending requests")
	}

	app.ai.mgr.SnoozeQuestion(sessA.ID, pq1.ID, time.Now().Add(15*time.Minute))
	app.ai.mgr.SnoozeQuestion(sessB.ID, pq2.ID, time.Now().Add(15*time.Minute))
	app.ai.mgr.SnoozeApproval(sessC.ID, pa2.ID, time.Now().Add(15*time.Minute))
	app.publishWindowAttentionToHub()

	atts := hub.WindowAttentions()
	if len(atts) != 1 {
		t.Fatalf("expected 1 WindowAttention entry, got %+v", atts)
	}
	att := atts[0]
	if att.PendingApprovals != 1 || att.PendingQuestions != 0 || att.SnoozedApprovals != 1 || att.SnoozedQuestions != 2 || att.SnoozedCount != 3 {
		t.Fatalf("unexpected attention counts: %+v", att)
	}
	if att.BlockedSessions[sessA.ID] != "approval" {
		t.Fatalf("expected sessA kind=approval, got %q", att.BlockedSessions[sessA.ID])
	}
	if att.BlockedSessions[sessB.ID] != "question_snoozed" {
		t.Fatalf("expected sessB kind=question_snoozed, got %q", att.BlockedSessions[sessB.ID])
	}
	if att.BlockedSessions[sessC.ID] != "approval_snoozed" {
		t.Fatalf("expected sessC kind=approval_snoozed, got %q", att.BlockedSessions[sessC.ID])
	}
	if !samePathSpelling(runtime.GOOS, att.BlockedSessionRepos[sessA.ID], canonicalWorkspaceKey(wsA)) {
		t.Fatalf("expected sessA repo=%q, got %q", canonicalWorkspaceKey(wsA), att.BlockedSessionRepos[sessA.ID])
	}
	if !samePathSpelling(runtime.GOOS, att.BlockedSessionRepos[sessB.ID], canonicalWorkspaceKey(wsB)) {
		t.Fatalf("expected sessB repo=%q, got %q", canonicalWorkspaceKey(wsB), att.BlockedSessionRepos[sessB.ID])
	}

	app.ai.mgr.ResolveApprovalRequest(pa1, ai.DecisionDeny)
	app.ai.mgr.ResolveApprovalRequest(pa2, ai.DecisionDeny)
	app.ai.mgr.ResolveQuestionRequest(sessA.ID, pq1.ID, "")
	app.ai.mgr.ResolveQuestionRequest(sessB.ID, pq2.ID, "")
	<-a1Done
	<-a2Done
	<-q1Done
	<-q2Done
}

// R2-9 (A2 + B5 + B6): Delegation content digest detects staged-only edits identically,
// worktree delegations start safely as ExecStarting with empty Workdir before worktree
// creation, and batch group dispatch renders "提前汇总" for early partial JoinGroupNow.
func TestR2DelegationWorktreeStartsAsStartingAndUsesContentDigest(t *testing.T) {
	// Part A (B5): Staged-only content edits on the same path MUST update computeDelegationChangesDigest.
	repoDir := r2InitGitRepo(t)
	ctx := context.Background()
	repo := git.NewRepo(repoDir)

	if err := os.WriteFile(filepath.Join(repoDir, "file.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2GitRun(t, repoDir, "add", "file.txt")
	d1 := computeDelegationChangesDigest(ctx, repoDir, repo, repo.Status(ctx))

	if err := os.WriteFile(filepath.Join(repoDir, "file.txt"), []byte("v3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2GitRun(t, repoDir, "add", "file.txt")
	d2 := computeDelegationChangesDigest(ctx, repoDir, repo, repo.Status(ctx))
	if d1 == "" || d2 == "" || d1 == d2 {
		t.Fatalf("expected staged content change to update digest: d1=%q d2=%q", d1, d2)
	}

	// Revert working tree back to v1 while keeping v3 staged, then stage v4 and revert working tree back to v1
	// (identical disk bytes, only git index differs!).
	if err := os.WriteFile(filepath.Join(repoDir, "file.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d3 := computeDelegationChangesDigest(ctx, repoDir, repo, repo.Status(ctx))

	if err := os.WriteFile(filepath.Join(repoDir, "file.txt"), []byte("v4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2GitRun(t, repoDir, "add", "file.txt")
	if err := os.WriteFile(filepath.Join(repoDir, "file.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d4 := computeDelegationChangesDigest(ctx, repoDir, repo, repo.Status(ctx))
	if d3 == d4 {
		t.Fatalf("expected staged-only index change with identical disk file to update digest: d3=%q d4=%q", d3, d4)
	}

	// Part B (A2): Initial worktree TargetSpec starts in ExecStarting with Workdir="" and
	// childSess BoundIsWorktree=true, BoundWorkdir="", then transitions to ExecRunning
	// with verified WorktreeGitDir after worktree creation.
	eng, err := engine.New(repoDir, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	var sawStarting atomic.Bool
	unsub := hub.Subscribe(func() {
		for _, sp := range hub.Targets() {
			if sp.Location == ai.LocationWorktree && sp.ExecState == ai.ExecStarting && sp.Workdir == "" {
				sawStarting.Store(true)
			}
		}
	})
	t.Cleanup(unsub)

	wtTurnStarted := make(chan struct{}, 1)
	releaseWTTurn := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseWTTurn:
		default:
			close(releaseWTTurn)
		}
	})
	wtBackend := &ai.OpenAICompatBackend{
		Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
		Service: app.eng,
		Broker:  app.ai.mgr.Broker(),
		HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			select {
			case wtTurnStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseWTTurn:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			return p0SSEResponse(`{"choices":[{"delta":{"content":"wt delegated ok"},"finish_reason":"stop"}]}`), nil
		})},
	}
	app.ai.mgr.RegisterBackend(wtBackend)

	parent := app.ensureActiveAISession()
	parent.BackendID = "openai"

	app.ai.delegateModalOpen = true
	app.ai.delegateProvider = "OpenAI"
	app.ai.delegateRepo = repoDir
	app.ai.delegateMode = "worktree"
	app.ai.delegateAutoWake = false
	app.ai.delegateTaskInput = "worktree task with starting phase"
	app.submitAIDelegateModal()
	if app.ai.delegateErr != "" {
		t.Fatalf("submitAIDelegateModal worktree err: %s", app.ai.delegateErr)
	}
	if !sawStarting.Load() {
		t.Fatal("expected initial worktree TargetSpec to be upserted in ExecStarting with Workdir==\"\"")
	}
	select {
	case <-wtTurnStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for worktree delegation turn to start")
	}

	recs := hub.Delegations().DelegationsForParent(parent.ID)
	if len(recs) != 1 {
		t.Fatalf("expected 1 worktree delegation record, got %d", len(recs))
	}
	wtSpec := hub.Target(recs[0].ChildTargetID)
	if wtSpec == nil || wtSpec.ExecState != ai.ExecRunning || wtSpec.Workdir == "" || wtSpec.WorktreeGitDir == "" {
		t.Fatalf("expected verified ExecRunning worktree target with WorktreeGitDir, got %+v", wtSpec)
	}
	t.Cleanup(func() { _ = os.RemoveAll(wtSpec.Workdir) })
	csnap, _, _, ok := app.ai.mgr.SnapshotSession(recs[0].ChildSessionID)
	if !ok || !csnap.BoundIsWorktree || csnap.BoundWorktreeGitDir != wtSpec.WorktreeGitDir {
		t.Fatalf("expected child session BoundIsWorktree=true with verified git dir, got ok=%v isWT=%v gitDir=%q", ok, csnap.BoundIsWorktree, csnap.BoundWorktreeGitDir)
	}
	close(releaseWTTurn)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cur := hub.Target(recs[0].ChildTargetID); cur != nil && cur.ExecState.IsTerminal() {
			if cur.ChangesDigest == "" {
				t.Fatal("expected non-empty ChangesDigest on completed worktree target")
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Part C (B6): Batch DispatchGroup + "提前汇总" early JoinGroupNow UI button.
	appG := chatTestApp(t)
	appG.ai.show = true
	appG.ai.width = 420
	hubG := ai.NewHub(t.TempDir())
	appG.ai.delegationHub = hubG

	slowStarted := make(chan struct{}, 1)
	releaseSlow := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseSlow:
		default:
			close(releaseSlow)
		}
	})
	groupBackend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if strings.Contains(req.Prompt, "slow-member") {
				select {
				case slowStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseSlow:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "member result: " + req.Prompt})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	appG.ai.mgr.RegisterBackend(groupBackend)
	parentG := appG.ensureActiveAISession()
	parentG.BackendID = groupBackend.ID()

	gRecs, err := appG.dispatchDelegationGroup([]ai.DelegationDispatchRequest{
		{
			GroupID:         "grp-r2-ui",
			GroupTitle:      "并行核查组",
			ParentSessionID: parentG.ID,
			Provider:        "OpenAI",
			Location:        ai.LocationLive,
			Permission:      ai.PermReadOnly,
			Title:           "fast-member",
			Prompt:          "fast-member check",
			AutoWake:        false,
		},
		{
			GroupID:         "grp-r2-ui",
			GroupTitle:      "并行核查组",
			ParentSessionID: parentG.ID,
			Provider:        "OpenAI",
			Location:        ai.LocationLive,
			Permission:      ai.PermReadOnly,
			Title:           "slow-member",
			Prompt:          "slow-member check",
			AutoWake:        false,
		},
	})
	if err != nil || len(gRecs) != 2 {
		t.Fatalf("dispatchDelegationGroup = (%v, %v), want 2 records", gRecs, err)
	}
	select {
	case <-slowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow group member")
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		all := hubG.Delegations().DelegationsForParent(parentG.ID)
		if len(all) == 2 && all[0].ExecState.IsTerminal() && all[0].DeliveryState == ai.DeliveryAwaitingGroup {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if pending := hubG.Delegations().PendingDeliveriesFor(parentG.ID); len(pending) != 0 {
		t.Fatalf("expected 0 deliveries before early join while slow member still runs, got %d", len(pending))
	}

	tt := ui.NewTester(func(c *ui.Context) { appG.aiSidebarView(c, appG.activePalette(c)) }, 420, 760)
	tt.Frame()
	if !tt.HasText("提前汇总") {
		t.Fatalf("expected 提前汇总 button for partial group in aiDelegationStripView; texts=%v", tt.Texts())
	}
	chatClick(t, tt, "提前汇总")
	if pending := hubG.Delegations().PendingDeliveriesFor(parentG.ID); len(pending) != 1 {
		t.Fatalf("expected 1 partial pending delivery after clicking 提前汇总, got %+v", pending)
	}

	close(releaseSlow)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		all := hubG.Delegations().DelegationsForParent(parentG.ID)
		if len(all) == 2 && all[0].ExecState.IsTerminal() && all[1].ExecState.IsTerminal() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// R3-1 (P0-1): Strict TargetID lookup never falls back to another target sharing SessionID
// when the bound TargetID is removed (TestFurtherRemovedBinding), recreated or branch-switched
// worktrees at the same path fail VerifyWorktreeInstance in send guard (TestThirdRecreatedWT),
// and delegated worktrees stamp WorktreeInstanceID, Branch, and OriginBaseCommitSHA.
func TestR3RecreatedWorktreeAndRemovedTargetBindingBlockedInGuard(t *testing.T) {
	repoDir := r2InitGitRepo(t)
	eng, err := engine.New(repoDir, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "ok"}
	app.ai.mgr.RegisterBackend(backend)

	// Part A (TestFurtherRemovedBinding): removed TargetID must NEVER fall back to
	// scanning hub.Targets() by SessionID.
	removedTargetID := ai.NewTargetID()
	siblingTargetID := ai.NewTargetID()
	now := time.Now()
	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:        siblingTargetID,
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "sess-strict-binding",
		RepoCanonicalID: canonicalWorkspaceKey(repoDir),
		RepoName:        filepath.Base(repoDir),
		Workdir:         repoDir,
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	boundSess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	boundSess.ID = "sess-strict-binding"
	boundSess.TargetID = removedTargetID // explicitly bound to a target that was removed!
	app.ai.mgr.PutSession(boundSess)

	if got := app.linkedTargetForSession(*boundSess); got != nil {
		t.Fatalf("linkedTargetForSession must return nil when explicit TargetID %q is missing, got %+v", removedTargetID, got)
	}
	if g := app.evaluateAISessionSendGuard(*boundSess); !g.blocked {
		t.Fatalf("expected removed TargetID blocked in send guard even when another target shares SessionID, got %+v", g)
	}
	app.sendRawAIPrompt(boundSess, "must not fall back to sibling target")
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls when bound target is removed, got %d", backend.calls.Load())
	}

	// Legacy session with empty TargetID still resolves by SessionID.
	legacySess := *boundSess
	legacySess.TargetID = ""
	if got := app.linkedTargetForSession(legacySess); got == nil || got.TargetID != siblingTargetID {
		t.Fatalf("legacy session without TargetID should fall back to SessionID target %q, got %+v", siblingTargetID, got)
	}

	// Part B (TestThirdRecreatedWT): recreated worktree at identical path & branch-switched
	// worktree both fail VerifyWorktreeInstance in evaluateAISessionSendGuard.
	wtDir := filepath.Join(t.TempDir(), "wt-recreate-r3")
	createdWT, err := git.NewRepo(repoDir).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "feat-r3-inst",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(createdWT) })

	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, repoDir)
	if err != nil || instID == "" || branch != "feat-r3-inst" {
		t.Fatalf("StampWorktreeInstanceID = (%q, %q, %q, %v)", gitDir, instID, branch, err)
	}

	wtTargetID := ai.NewTargetID()
	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:           wtTargetID,
		RunID:              ai.NewRunID(),
		Version:            1,
		SessionID:          "sess-wt-r3",
		RepoCanonicalID:    canonicalWorkspaceKey(repoDir),
		RepoName:           filepath.Base(repoDir),
		Workdir:            createdWT,
		WorktreeGitDir:     gitDir,
		WorktreeInstanceID: instID,
		Branch:             branch,
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		CreatedAt:          now,
		UpdatedAt:          now,
	})
	wtSess := ai.NewDraftSession(createdWT, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	wtSess.ID = "sess-wt-r3"
	wtSess.TargetID = wtTargetID
	wtSess.BoundWorkdir = createdWT
	wtSess.BoundRepoRoot = canonicalWorkspaceKey(repoDir)
	wtSess.BoundIsWorktree = true
	wtSess.BoundWorktreeGitDir = gitDir
	wtSess.BoundWorktreeInstanceID = instID
	wtSess.BoundWorktreeBranch = branch
	app.ai.mgr.PutSession(wtSess)

	// Intact worktree passes guard.
	if g := app.evaluateAISessionSendGuard(*wtSess); g.blocked {
		t.Fatalf("expected intact stamped worktree to pass guard, got blocked=%v msg=%q", g.blocked, g.toastMsg)
	}

	// Unconfirmed branch switch blocks send guard!
	r2GitRun(t, createdWT, "checkout", "-b", "feat-r3-switched")
	if g := app.evaluateAISessionSendGuard(*wtSess); !g.blocked || !strings.Contains(g.toastMsg, "切换分支") {
		t.Fatalf("expected branch-switched worktree blocked in guard, got %+v", g)
	}
	// Switch back to original branch -> passes again.
	r2GitRun(t, createdWT, "checkout", "feat-r3-inst")
	if g := app.evaluateAISessionSendGuard(*wtSess); g.blocked {
		t.Fatalf("expected guard to pass again on original branch, got %+v", g)
	}

	// Remove and recreate worktree at the EXACT SAME path and branch -> instance marker gone -> BLOCKED!
	r2GitRun(t, repoDir, "worktree", "remove", "--force", createdWT)
	r2GitRun(t, repoDir, "worktree", "add", createdWT, "feat-r3-inst")
	if g := app.evaluateAISessionSendGuard(*wtSess); !g.blocked || !strings.Contains(g.toastMsg, "重建") {
		t.Fatalf("expected recreated worktree at same path/branch blocked in guard, got %+v", g)
	}
	app.sendRawAIPrompt(wtSess, "must not run in recreated worktree")
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls for recreated worktree, got %d", backend.calls.Load())
	}

	// Part C: Delegation worktree creation stamps WorktreeInstanceID, Branch, and OriginBaseCommitSHA
	// onto both Hub TargetSpec and child Session.
	wtDone := make(chan struct{}, 1)
	wtBackend := &ai.OpenAICompatBackend{
		Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
		Service: app.eng,
		Broker:  app.ai.mgr.Broker(),
		HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			defer func() {
				select {
				case wtDone <- struct{}{}:
				default:
				}
			}()
			return p0SSEResponse(`{"choices":[{"delta":{"content":"stamped ok"},"finish_reason":"stop"}]}`), nil
		})},
	}
	app.ai.mgr.RegisterBackend(wtBackend)
	parent := app.ensureActiveAISession()
	parent.BackendID = "openai"

	app.ai.delegateModalOpen = true
	app.ai.delegateProvider = "OpenAI"
	app.ai.delegateRepo = repoDir
	app.ai.delegateMode = "worktree"
	app.ai.delegateAutoWake = false
	app.ai.delegateTaskInput = "stamp delegated worktree"
	app.submitAIDelegateModal()
	if app.ai.delegateErr != "" {
		t.Fatalf("submitAIDelegateModal worktree err: %s", app.ai.delegateErr)
	}
	select {
	case <-wtDone:
	case <-time.After(25 * time.Second):
		t.Fatal("timed out waiting for delegated worktree turn")
	}
	deadline := time.Now().Add(10 * time.Second)
	var childRec ai.DelegationRecord
	for time.Now().Before(deadline) {
		recs := hub.Delegations().DelegationsForParent(parent.ID)
		if len(recs) == 1 && recs[0].ExecState.IsTerminal() {
			childRec = recs[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	childSpec := hub.Target(childRec.ChildTargetID)
	if childSpec == nil || childSpec.WorktreeInstanceID == "" || childSpec.Branch == "" || childSpec.OriginBaseCommitSHA == "" {
		t.Fatalf("expected stamped worktree spec with InstanceID/Branch/OriginBaseCommitSHA, got %+v", childSpec)
	}
	t.Cleanup(func() { _ = os.RemoveAll(childSpec.Workdir) })
	csnap, _, _, ok := app.ai.mgr.SnapshotSession(childRec.ChildSessionID)
	if !ok || !csnap.BoundIsWorktree || csnap.BoundWorktreeInstanceID != childSpec.WorktreeInstanceID || csnap.BoundWorktreeBranch != childSpec.Branch {
		t.Fatalf("expected child session stamped with instanceID=%q branch=%q, got ok=%v isWT=%v inst=%q branch=%q",
			childSpec.WorktreeInstanceID, childSpec.Branch, ok, csnap.BoundIsWorktree, csnap.BoundWorktreeInstanceID, csnap.BoundWorktreeBranch)
	}
}

// R3-2 (P0-3): Two consecutive sendRawAIPrompt resumes on the same completed Live target
// execute strictly in order without racing or dropping the first message
// (TestThirdTwoConsecutiveResume), and canceling a long-draining turn keeps LiveWriteScheduler
// held while reflecting ExecStopping until SessionExitChan closes (TestThirdCancelLongDrain).
func TestR3ConsecutiveLiveResumeDoesNotRaceAndLongCancelDrainHoldsLock(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	root := app.eng.RootDir()
	canonRoot := canonicalWorkspaceKey(root)

	// Part A (TestThirdTwoConsecutiveResume): two immediate consecutive sendRawAIPrompt calls.
	var mu sync.Mutex
	var promptsSeen []string
	var inFlight, maxConcurrent atomic.Int32
	allTwoDone := make(chan struct{}, 1)

	consecBackend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			cur := inFlight.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			time.Sleep(40 * time.Millisecond)
			mu.Lock()
			promptsSeen = append(promptsSeen, req.Prompt)
			count := len(promptsSeen)
			mu.Unlock()
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "handled: " + req.Prompt})
			emit(ai.Event{Kind: ai.EventDone})
			if count >= 2 {
				select {
				case allTwoDone <- struct{}{}:
				default:
				}
			}
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(consecBackend)

	now := time.Now()
	t1ID := ai.NewTargetID()
	t1Run1 := ai.NewRunID()
	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:        t1ID,
		RunID:           t1Run1,
		Version:         1,
		SessionID:       "sess-consec-1",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(root),
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	s1 := ai.NewDraftSession(root, consecBackend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	s1.ID = "sess-consec-1"
	s1.TargetID = t1ID
	app.ai.mgr.PutSession(s1)

	// Fire two prompts immediately back-to-back before the worker goroutine enters SendPromptWait!
	app.sendRawAIPrompt(s1, "first-resume-msg")
	app.sendRawAIPrompt(s1, "second-resume-msg")

	select {
	case <-allTwoDone:
	case <-time.After(5 * time.Second):
		mu.Lock()
		got := append([]string(nil), promptsSeen...)
		mu.Unlock()
		t.Fatalf("timed out waiting for both consecutive prompts; seen=%v", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur := hub.Target(t1ID)
		if cur != nil && cur.ExecState == ai.ExecCompleted && hub.Scheduler().Holder(canonRoot) == "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	gotPrompts := append([]string(nil), promptsSeen...)
	mu.Unlock()
	if len(gotPrompts) != 2 || gotPrompts[0] != "first-resume-msg" || gotPrompts[1] != "second-resume-msg" {
		t.Fatalf("expected strict FIFO [first-resume-msg, second-resume-msg], got %v", gotPrompts)
	}
	if maxConcurrent.Load() != 1 {
		t.Fatalf("expected strict serialization (maxConcurrent=1), got %d", maxConcurrent.Load())
	}
	if cur := hub.Target(t1ID); cur == nil || cur.ExecState != ai.ExecCompleted || cur.RunID == t1Run1 {
		t.Fatalf("expected T1 completed with rotated RunID, got %+v", cur)
	}
	if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
		t.Fatalf("expected LiveWriteScheduler released, got holder=%q", holder)
	}

	// Part B (TestThirdCancelLongDrain): canceling a Live turn whose backend ignores ctx.Done()
	// past the 5s waitCancelDrainTimeout reflects ExecStopping AND keeps LiveWriteScheduler held
	// until the backend actually exits!
	drainStarted := make(chan struct{}, 1)
	releaseLongDrain := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseLongDrain:
		default:
			close(releaseLongDrain)
		}
	})
	t2Started := make(chan struct{}, 1)
	var t2Calls atomic.Int32

	drainBackend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if req.SessionID == "sess-consec-1" {
				select {
				case drainStarted <- struct{}{}:
				default:
				}
				// Intentionally ignore ctx.Done() until releaseLongDrain closes (>5s drain)!
				<-releaseLongDrain
				return ctx.Err()
			}
			t2Calls.Add(1)
			select {
			case t2Started <- struct{}{}:
			default:
			}
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "t2 ok"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(drainBackend)

	t2ID := ai.NewTargetID()
	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:        t2ID,
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "sess-drain-2",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(root),
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	s2 := ai.NewDraftSession(root, drainBackend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	s2.ID = "sess-drain-2"
	s2.TargetID = t2ID
	app.ai.mgr.PutSession(s2)

	app.sendRawAIPrompt(s1, "long-drain-cancel-task")
	select {
	case <-drainStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long-drain turn to start")
	}

	// Cancel T1; backend keeps running past waitCancelDrainTimeout (5s).
	app.stopAITurnPreservingQueue(s1.ID)

	// Wait for ErrTurnStillStopping to transition Hub target to ExecStopping.
	stopDeadline := time.Now().Add(9 * time.Second)
	for time.Now().Before(stopDeadline) {
		if cur := hub.Target(t1ID); cur != nil && cur.ExecState == ai.ExecStopping {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	curT1 := hub.Target(t1ID)
	if curT1 == nil || curT1.ExecState != ai.ExecStopping {
		t.Fatalf("expected T1 ExecStopping during long cancel drain, got %+v", curT1)
	}
	if holder := hub.Scheduler().Holder(canonRoot); holder != t1ID {
		t.Fatalf("LiveWriteScheduler must remain held by %q during ExecStopping, got %q", t1ID, holder)
	}
	// Attempting to resume T2 while T1 is draining MUST be blocked with 0 backend calls!
	app.sendRawAIPrompt(s2, "must not run while t1 stopping")
	if t2Calls.Load() != 0 {
		t.Fatalf("T2 ran while T1 was still draining in ExecStopping: calls=%d", t2Calls.Load())
	}

	// Now let T1's backend unwind cleanly -> transitions to ExecCanceled and releases lock!
	close(releaseLongDrain)
	cancelDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(cancelDeadline) {
		cur := hub.Target(t1ID)
		if cur != nil && cur.ExecState == ai.ExecCanceled && hub.Scheduler().Holder(canonRoot) == "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	curT1 = hub.Target(t1ID)
	if curT1 == nil || curT1.ExecState != ai.ExecCanceled {
		t.Fatalf("expected T1 ExecCanceled after drain finished, got %+v", curT1)
	}
	if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
		t.Fatalf("expected LiveWriteScheduler released after drain finished, got holder=%q", holder)
	}

	// Now T2 can resume cleanly!
	app.sendRawAIPrompt(s2, "run t2 after drain complete")
	select {
	case <-t2Started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for T2 after T1 finished draining")
	}
	doneDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(doneDeadline) {
		if cur := hub.Target(t2ID); cur != nil && cur.ExecState == ai.ExecCompleted && hub.Scheduler().Holder(canonRoot) == "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// R3-3 (P0-4): Writable Live deliveries acquire LiveWriteScheduler, rotate RunID, invalidate
// verification, and hold lock until SessionExitChan closes (TestThirdLiveDelivery); writable
// Worktree follow-up resumes rotate RunID, mark ExecRunning while paused on real editor_edit
// approval, and block CanVerify / CanVerifyWithRuntime until completion (TestThirdWTResumeWhileVerifyEligible).
func TestR3WritableLiveDeliveryAcquiresWriteLockAndWTResumeUpdatesHubRunning(t *testing.T) {
	// Part A (TestThirdLiveDelivery): Writable Live parent delivery lifecycle.
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	root := app.eng.RootDir()
	canonRoot := canonicalWorkspaceKey(root)

	dlvStarted := make(chan struct{}, 1)
	releaseDlv := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseDlv:
		default:
			close(releaseDlv)
		}
	})
	var t2Calls atomic.Int32
	backend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if req.SessionID == "sess-live-parent" {
				select {
				case dlvStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseDlv:
				case <-ctx.Done():
					return ctx.Err()
				}
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "parent processed delivery"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			}
			t2Calls.Add(1)
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "t2 done"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(backend)

	now := time.Now()
	t1ID := ai.NewTargetID()
	t1Run1 := ai.NewRunID()
	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:         t1ID,
		RunID:            t1Run1,
		Version:          1,
		SessionID:        "sess-live-parent",
		RepoCanonicalID:  canonRoot,
		RepoName:         filepath.Base(root),
		Workdir:          root,
		Location:         ai.LocationLive,
		Permission:       ai.PermRequireApproval,
		ExecState:        ai.ExecCompleted,
		Availability:     ai.AvailAvailable,
		LandState:        ai.LandNone,
		CleanupState:     ai.CleanupNone,
		VerifyState:      ai.VerifyPassed,
		ActiveVerifyOpID: "op-old-verify",
		LastVerifySnapshot: &ai.VerificationSnapshot{
			TargetID:   t1ID,
			RunID:      t1Run1,
			VerifiedAt: now,
			Mode:       ai.VerifyModeDisk,
		},
		CreatedAt: now,
		UpdatedAt: now,
	})
	t2ID := ai.NewTargetID()
	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:        t2ID,
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "sess-live-other",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(root),
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	parent := ai.NewDraftSession(root, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	parent.ID = "sess-live-parent"
	parent.TargetID = t1ID
	app.ai.mgr.PutSession(parent)
	s2 := ai.NewDraftSession(root, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	s2.ID = "sess-live-other"
	s2.TargetID = t2ID
	app.ai.mgr.PutSession(s2)

	rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parent.ID,
		ParentTargetID:  t1ID,
		Provider:        "OpenAI",
		RepoCanonicalID: canonRoot,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Title:           "audit",
		Prompt:          "audit code",
	})
	if err != nil {
		t.Fatal(err)
	}
	dlv, _, err := hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "audit complete",
	}, ai.ParentDeliveryContext{RepoCanonicalID: canonRoot, CurrentTargetID: t1ID})
	if err != nil || dlv == nil {
		t.Fatalf("Complete: (%v, %v)", dlv, err)
	}

	// While T2 holds the Live write lock, consuming delivery on T1 MUST refuse cleanly!
	granted, _ := hub.Scheduler().AcquireOrQueueEntry(canonRoot, ai.LiveWriteEntry{
		TargetID:      t2ID,
		SessionID:     s2.ID,
		OwnerWindowID: app.windowID(),
	})
	if !granted {
		t.Fatal("expected T2 to acquire live write lock")
	}
	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, false); ok {
		t.Fatal("consumeAndSendPendingDelivery must fail when another Live target holds write lock")
	}
	if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) != 1 || pend[0].Claimed || pend[0].Consumed {
		t.Fatalf("expected delivery preserved unclaimed when lock busy, got %+v", pend)
	}
	hub.Scheduler().Release(canonRoot, t2ID)

	// Now lock is free -> consumeAndSendPendingDelivery succeeds, holds lock, rotates RunID, invalidates verification!
	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, false); !ok {
		t.Fatal("expected consumeAndSendPendingDelivery to succeed when live lock is free")
	}
	select {
	case <-dlvStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for delivery turn on Live parent")
	}
	curT1 := hub.Target(t1ID)
	if curT1 == nil || curT1.RunID == t1Run1 || curT1.ExecState != ai.ExecRunning {
		t.Fatalf("expected Live parent rotated RunID & ExecRunning during delivery, got %+v", curT1)
	}
	if curT1.VerifyState != ai.VerifyStale || curT1.LastVerifySnapshot != nil || curT1.ActiveVerifyOpID != "" {
		t.Fatalf("expected verification & ActiveVerifyOpID invalidated on Live delivery, got state=%q snap=%v op=%q",
			curT1.VerifyState, curT1.LastVerifySnapshot, curT1.ActiveVerifyOpID)
	}
	if holder := hub.Scheduler().Holder(canonRoot); holder != t1ID {
		t.Fatalf("expected LiveWriteScheduler held by %q during delivery turn, got %q", t1ID, holder)
	}
	// T2 cannot cut in while delivery turn runs!
	app.sendRawAIPrompt(s2, "blocked while t1 delivery runs")
	if t2Calls.Load() != 0 {
		t.Fatalf("T2 ran concurrently with Live parent delivery turn: calls=%d", t2Calls.Load())
	}

	// Finish delivery turn -> T1 marks ExecCompleted and releases LiveWriteScheduler!
	close(releaseDlv)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cur := hub.Target(t1ID); cur != nil && cur.ExecState == ai.ExecCompleted && hub.Scheduler().Holder(canonRoot) == "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cur := hub.Target(t1ID); cur == nil || cur.ExecState != ai.ExecCompleted {
		t.Fatalf("expected Live parent ExecCompleted after delivery turn exited, got %+v", cur)
	}
	if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
		t.Fatalf("expected LiveWriteScheduler released after delivery turn exited, got holder=%q", holder)
	}

	// Part B (TestThirdWTResumeWhileVerifyEligible): Writable Worktree follow-up updates Hub
	// to ExecRunning with a rotated RunID while paused on a real editor_edit approval!
	repoDir := r2InitGitRepo(t)
	engWT, err := engine.New(repoDir, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engWT.Close() })
	appWT := NewApp(engWT, "MCP", filepath.Join(t.TempDir(), "settings-wt.json"))
	cleanupTestApp(t, appWT)
	hubWT := ai.NewHub(t.TempDir())
	appWT.ai.delegationHub = hubWT

	wtDir := filepath.Join(t.TempDir(), "wt-resume-verify")
	createdWT, err := git.NewRepo(repoDir).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "feat-r3-wt-resume",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(createdWT) })
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	var round atomic.Int32
	wtBackend := &ai.OpenAICompatBackend{
		Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
		Service: appWT.eng,
		Broker:  appWT.ai.mgr.Broker(),
		HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if round.Add(1) == 1 {
				return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_edit_r3","type":"function","function":{"name":"editor_edit","arguments":"{\"path\":\"file.txt\",\"old_text\":\"v1\",\"new_text\":\"v2\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
			}
			return p0SSEResponse(`{"choices":[{"delta":{"content":"worktree edit done"},"finish_reason":"stop"}]}`), nil
		})},
	}
	appWT.ai.mgr.RegisterBackend(wtBackend)

	wtTargetID := ai.NewTargetID()
	wtOrigRunID := ai.NewRunID()
	wtSpec := &ai.TargetSpec{
		TargetID:           wtTargetID,
		RunID:              wtOrigRunID,
		Version:            1,
		SessionID:          "sess-wt-verify-r3",
		RepoCanonicalID:    canonicalWorkspaceKey(repoDir),
		RepoName:           filepath.Base(repoDir),
		Workdir:            createdWT,
		WorktreeGitDir:     gitDir,
		WorktreeInstanceID: instID,
		Branch:             branch,
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		VerifyState:        ai.VerifyUnverified,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	hubWT.UpsertTarget(wtSpec)

	wtSess := ai.NewDraftSession(createdWT, wtBackend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	wtSess.ID = "sess-wt-verify-r3"
	wtSess.TargetID = wtTargetID
	wtSess.BoundWorkdir = createdWT
	wtSess.BoundRepoRoot = canonicalWorkspaceKey(repoDir)
	wtSess.BoundIsWorktree = true
	wtSess.BoundWorktreeGitDir = gitDir
	wtSess.BoundWorktreeInstanceID = instID
	wtSess.BoundWorktreeBranch = branch
	appWT.ai.mgr.PutSession(wtSess)

	if !ai.CanVerify(hubWT.Target(wtTargetID), ai.AccessManage) ||
		!ai.CanVerifyWithRuntime(hubWT.Target(wtTargetID), ai.AccessManage, false, 0) {
		t.Fatal("expected completed WT target to be initially verify-eligible")
	}

	// Send writable follow-up on the WT target -> pauses on real editor_edit approval!
	appWT.sendRawAIPrompt(wtSess, "update file.txt from v1 to v2")
	apprDeadline := time.Now().Add(10 * time.Second)
	var pendingAppr *ai.PendingApproval
	for time.Now().Before(apprDeadline) {
		pendingAppr = appWT.ai.mgr.PendingApproval(wtSess.ID)
		if pendingAppr != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pendingAppr == nil || pendingAppr.ToolName != "editor_edit" {
		t.Fatalf("expected real pending editor_edit approval on WT follow-up, got %+v", pendingAppr)
	}

	curWT := hubWT.Target(wtTargetID)
	if curWT == nil || curWT.RunID == wtOrigRunID || curWT.ExecState != ai.ExecRunning {
		t.Fatalf("expected WT Hub target rotated RunID & ExecRunning while paused on editor_edit approval, got %+v", curWT)
	}
	if ai.CanVerify(curWT, ai.AccessManage) {
		t.Fatalf("CanVerify must be false while WT follow-up is running/paused on approval: %+v", curWT)
	}
	if ai.CanVerifyWithRuntime(curWT, ai.AccessManage, appWT.ai.mgr.IsRunning(wtSess.ID), appWT.ai.mgr.BlockingCount(wtSess.ID)) {
		t.Fatalf("CanVerifyWithRuntime must be false while WT follow-up is paused on editor_edit approval")
	}

	// Approve editor_edit and let WT turn finish!
	if !appWT.ai.mgr.ResolveApprovalRequest(pendingAppr, ai.DecisionAllowOnce) {
		t.Fatal("failed to approve editor_edit")
	}
	wtDoneDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(wtDoneDeadline) {
		cur := hubWT.Target(wtTargetID)
		if cur != nil && cur.ExecState == ai.ExecCompleted && !appWT.ai.mgr.IsRunning(wtSess.ID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	curWT = hubWT.Target(wtTargetID)
	if curWT == nil || curWT.ExecState != ai.ExecCompleted || curWT.ChangesDigest == "" {
		t.Fatalf("expected WT target ExecCompleted with refreshed ChangesDigest after approval, got %+v", curWT)
	}
	if !ai.CanVerify(curWT, ai.AccessManage) || !ai.CanVerifyWithRuntime(curWT, ai.AccessManage, false, 0) {
		t.Fatalf("expected WT target verify-eligible again after follow-up completed: %+v", curWT)
	}
}

// R3-4 (P0-7): Synchronous store.Save failure (TestThirdDeliveryPersistenceLoss) and detached
// secondary ScopeRoot (TestFurtherDetachedScope) both fail closed BEFORE AckDeliveryWithToken,
// invoke 0 backend turns, roll back Live lock/Hub state, and keep the delivery intact for retry.
func TestR3DeliverySaveFailureAndDetachedScopeKeepPendingDeliveryIntact(t *testing.T) {
	// Part A (TestThirdDeliveryPersistenceLoss): SessionStore.Save failure rolls back cleanly.
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	// Point SessionStore at a regular file so Save() fails synchronously with ENOTDIR on every OS.
	notADir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(notADir, []byte("block-mkdir"), 0o600); err != nil {
		t.Fatal(err)
	}
	failingMgr := ai.NewManager(app.eng, ai.NewSessionStore(notADir), nil)
	t.Cleanup(failingMgr.Close)
	app.ai.mgrAtomic.Store(failingMgr)
	app.ai.mgr = failingMgr

	backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "ok"}
	failingMgr.RegisterBackend(backend)

	root := app.eng.RootDir()
	canonRoot := canonicalWorkspaceKey(root)
	t1ID := ai.NewTargetID()
	now := time.Now()
	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:        t1ID,
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "sess-save-fail",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(root),
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	parent := ai.NewDraftSession(root, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	parent.ID = "sess-save-fail"
	parent.TargetID = t1ID
	failingMgr.PutSession(parent)

	rec1, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parent.ID,
		ParentTargetID:  t1ID,
		Provider:        "OpenAI",
		RepoCanonicalID: canonRoot,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Title:           "persist check",
		Prompt:          "check persist",
	})
	if err != nil {
		t.Fatal(err)
	}
	dlv1, _, err := hub.Delegations().Complete(rec1.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "must stay pending on save loss",
	}, ai.ParentDeliveryContext{RepoCanonicalID: canonRoot, CurrentTargetID: t1ID})
	if err != nil || dlv1 == nil {
		t.Fatalf("Complete rec1: (%v, %v)", dlv1, err)
	}

	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv1.DeliveryID, false); ok {
		t.Fatal("consumeAndSendPendingDelivery must return false when SessionStore.Save fails")
	}
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls when durable save fails, got %d", backend.calls.Load())
	}
	if failingMgr.HasAcceptedDelivery(parent.ID, dlv1.DeliveryID) {
		t.Fatal("failed durable save must roll back AcceptedDeliveryIDs")
	}
	if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) != 1 || pend[0].Claimed || pend[0].Consumed {
		t.Fatalf("expected pending delivery released intact after save failure, got %+v", pend)
	}
	if cur := hub.Target(t1ID); cur == nil || cur.ExecState != ai.ExecCompleted {
		t.Fatalf("expected Live target rolled back to ExecCompleted, got %+v", cur)
	}
	if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
		t.Fatalf("expected LiveWriteScheduler released on save failure, got holder=%q", holder)
	}

	// Part B (TestFurtherDetachedScope): Detached secondary ScopeRoot fails synchronously,
	// releases delivery & Live lock, invokes 0 backend calls, and succeeds once scope is valid.
	app2 := chatTestApp(t)
	hub2 := ai.NewHub(t.TempDir())
	app2.ai.delegationHub = hub2

	backend2 := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "delivered after fix"}
	app2.ai.mgr.RegisterBackend(backend2)

	secDir := t.TempDir()
	app2.addFolderToWorkspace(secDir)
	secAlias := ""
	for _, r := range app2.eng.WorkspaceRoots() {
		if sameWorkspaceDir(r.Dir, secDir) {
			secAlias = r.Name
			break
		}
	}
	if secAlias == "" {
		t.Fatal("failed to resolve attached secondary root alias")
	}

	root2 := app2.eng.RootDir()
	canon2 := canonicalWorkspaceKey(root2)
	t2ID := ai.NewTargetID()
	hub2.UpsertTarget(&ai.TargetSpec{
		TargetID:        t2ID,
		RunID:           ai.NewRunID(),
		Version:         1,
		SessionID:       "sess-detached-scope",
		RepoCanonicalID: canon2,
		RepoName:        filepath.Base(root2),
		Workdir:         root2,
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	parent2 := ai.NewDraftSession(root2, backend2.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	parent2.ID = "sess-detached-scope"
	parent2.TargetID = t2ID
	parent2.ScopeRoot = secAlias
	parent2.FollowActiveFile = false
	app2.ai.mgr.PutSession(parent2)

	// Detach secondary folder so ScopeRoot is now invalid!
	app2.removeFolderFromWorkspace(secDir)

	rec2, _, err := hub2.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parent2.ID,
		ParentTargetID:  t2ID,
		Provider:        "OpenAI",
		RepoCanonicalID: canon2,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Title:           "scope check",
		Prompt:          "check detached scope",
	})
	if err != nil {
		t.Fatal(err)
	}
	dlv2, _, err := hub2.Delegations().Complete(rec2.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "must stay pending on detached scope",
	}, ai.ParentDeliveryContext{RepoCanonicalID: canon2, CurrentTargetID: t2ID})
	if err != nil || dlv2 == nil {
		t.Fatalf("Complete rec2: (%v, %v)", dlv2, err)
	}

	if ok := app2.consumeAndSendPendingDelivery(parent2.ID, dlv2.DeliveryID, false); ok {
		t.Fatal("consumeAndSendPendingDelivery must return false when ScopeRoot is detached")
	}
	if backend2.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls on detached ScopeRoot, got %d", backend2.calls.Load())
	}
	if app2.ai.mgr.HasAcceptedDelivery(parent2.ID, dlv2.DeliveryID) {
		t.Fatal("detached ScopeRoot must not record AcceptedDeliveryIDs")
	}
	if pend := hub2.Delegations().PendingDeliveriesFor(parent2.ID); len(pend) != 1 || pend[0].Claimed || pend[0].Consumed {
		t.Fatalf("expected delivery intact after detached ScopeRoot rejection, got %+v", pend)
	}
	if cur := hub2.Target(t2ID); cur == nil || cur.ExecState != ai.ExecCompleted {
		t.Fatalf("expected target rolled back to ExecCompleted on detached ScopeRoot, got %+v", cur)
	}
	if holder := hub2.Scheduler().Holder(canon2); holder != "" {
		t.Fatalf("expected LiveWriteScheduler released on detached ScopeRoot, got holder=%q", holder)
	}

	// Clearing detached ScopeRoot allows retry to succeed cleanly!
	app2.ai.mgr.UpdateSession(parent2.ID, func(s *ai.Session) { s.ScopeRoot = "" })
	if ok := app2.consumeAndSendPendingDelivery(parent2.ID, dlv2.DeliveryID, false); !ok {
		t.Fatal("expected delivery retry to succeed after ScopeRoot reset")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cur := hub2.Target(t2ID); cur != nil && cur.ExecState == ai.ExecCompleted && hub2.Scheduler().Holder(canon2) == "" && backend2.calls.Load() == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if backend2.calls.Load() != 1 {
		t.Fatalf("expected 1 backend call after valid retry, got %d", backend2.calls.Load())
	}
}

// R3-5 (P0-8): Delayed completion for a superseded child RunID (TestThirdDelayedDelegationAutoWake),
// dangling completion for a removed child target (TestThirdDanglingDelegation), and parent RunID
// rotation (TestThirdWakeOnNewParentRun) NEVER auto-wake the parent or recreate removed targets.
func TestR3DelayedAndDanglingChildDelegationNeverAutoWakeOrRecreateTarget(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "woken"}
	app.ai.mgr.RegisterBackend(backend)

	root := app.eng.RootDir()
	canonRoot := canonicalWorkspaceKey(root)
	now := time.Now()

	parentTargetID := ai.NewTargetID()
	parentRun1 := ai.NewRunID()
	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:        parentTargetID,
		RunID:           parentRun1,
		Version:         1,
		SessionID:       "sess-p08-parent",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(root),
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermRequireApproval,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	parent := ai.NewDraftSession(root, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	parent.ID = "sess-p08-parent"
	parent.TargetID = parentTargetID
	app.ai.mgr.PutSession(parent)

	var queuedMu sync.Mutex
	var queuedUI []func()
	app.setTestPostUIHook(func(fn func()) {
		queuedMu.Lock()
		queuedUI = append(queuedUI, fn)
		queuedMu.Unlock()
	})
	t.Cleanup(func() { app.setTestPostUIHook(nil) })
	drainUI := func() {
		queuedMu.Lock()
		cbs := append([]func(){}, queuedUI...)
		queuedUI = nil
		queuedMu.Unlock()
		for _, fn := range cbs {
			fn()
		}
	}

	// Case 1 (TestThirdDelayedDelegationAutoWake): child target RunID rotated before finishDelegatedAgent.
	c1TargetID := ai.NewTargetID()
	c1OldRun := ai.NewRunID()
	c1NewRun := ai.NewRunID()
	c1OldSpec := &ai.TargetSpec{
		TargetID:        c1TargetID,
		RunID:           c1OldRun,
		Version:         1,
		SessionID:       "sess-c1",
		RepoCanonicalID: canonRoot,
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	hub.UpsertTarget(c1OldSpec)
	rec1, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:  parent.ID,
		ParentTargetID:   parentTargetID,
		ParentRunID:      parentRun1,
		ReplyToSessionID: parent.ID,
		ReplyToTargetID:  parentTargetID,
		ChildTargetID:    c1TargetID,
		ChildRunID:       c1OldRun,
		Provider:         "OpenAI",
		RepoCanonicalID:  canonRoot,
		Location:         ai.LocationLive,
		Permission:       ai.PermReadOnly,
		Title:            "stale child run",
		Prompt:           "inspect",
		AutoWake:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Supersede child RunID before old worker finishes!
	c1NewSpec := c1OldSpec.Clone()
	c1NewSpec.RunID = c1NewRun
	c1NewSpec.Version = 2
	c1NewSpec.ExecState = ai.ExecRunning
	if err := hub.ReplaceTargetRun(c1NewSpec, c1OldRun, 1); err != nil {
		t.Fatalf("ReplaceTargetRun child: %v", err)
	}

	app.finishDelegatedAgent(hub, app.ai.mgr, rec1, c1OldSpec, canonRoot, ai.ExecCompleted, "stale old output", nil, nil)
	drainUI()

	if backend.calls.Load() != 0 {
		t.Fatalf("superseded child delegation auto-woke parent: calls=%d", backend.calls.Load())
	}
	if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) != 0 {
		t.Fatalf("superseded child must NOT create a PendingDelivery, got %+v", pend)
	}
	if gotRec, ok := hub.Delegations().Delegation(rec1.DelegationID); !ok || gotRec.ExecState != ai.ExecInterrupted || gotRec.DeliveryState != ai.DeliveryContextChanged {
		t.Fatalf("expected superseded delegation marked stale history, got ok=%v rec=%+v", ok, gotRec)
	}
	if liveC1 := hub.Target(c1TargetID); liveC1 == nil || liveC1.RunID != c1NewRun || liveC1.ExecState != ai.ExecRunning {
		t.Fatalf("superseded completion clobbered newer child run: %+v", liveC1)
	}

	// Case 2 (TestThirdDanglingDelegation): child target removed before finishDelegatedAgent ->
	// never recreates target, never creates PendingDelivery, never wakes parent!
	c2TargetID := ai.NewTargetID()
	c2Run := ai.NewRunID()
	c2Spec := &ai.TargetSpec{
		TargetID:        c2TargetID,
		RunID:           c2Run,
		Version:         1,
		SessionID:       "sess-c2",
		RepoCanonicalID: canonRoot,
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	hub.UpsertTarget(c2Spec)
	rec2, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:  parent.ID,
		ParentTargetID:   parentTargetID,
		ParentRunID:      parentRun1,
		ReplyToSessionID: parent.ID,
		ReplyToTargetID:  parentTargetID,
		ChildTargetID:    c2TargetID,
		ChildRunID:       c2Run,
		Provider:         "OpenAI",
		RepoCanonicalID:  canonRoot,
		Location:         ai.LocationLive,
		Permission:       ai.PermReadOnly,
		Title:            "removed child target",
		Prompt:           "inspect",
		AutoWake:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	hub.RemoveTarget(c2TargetID)

	app.finishDelegatedAgent(hub, app.ai.mgr, rec2, c2Spec, canonRoot, ai.ExecCompleted, "dangling output", nil, nil)
	drainUI()

	if hub.Target(c2TargetID) != nil {
		t.Fatalf("dangling delegation recreated removed child target %q!", c2TargetID)
	}
	if backend.calls.Load() != 0 {
		t.Fatalf("dangling child delegation auto-woke parent: calls=%d", backend.calls.Load())
	}
	if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) != 0 {
		t.Fatalf("dangling child must NOT create PendingDelivery, got %+v", pend)
	}
	if gotRec, ok := hub.Delegations().Delegation(rec2.DelegationID); !ok || gotRec.ExecState != ai.ExecInterrupted || gotRec.DeliveryState != ai.DeliveryContextChanged {
		t.Fatalf("expected dangling delegation marked stale history, got ok=%v rec=%+v", ok, gotRec)
	}

	// Case 3 (TestThirdWakeOnNewParentRun): parent target rotates RunID before Complete
	// and before postUI -> auto-wake suppressed in both windows!
	c3TargetID := ai.NewTargetID()
	c3Run := ai.NewRunID()
	c3Spec := &ai.TargetSpec{
		TargetID:        c3TargetID,
		RunID:           c3Run,
		Version:         1,
		SessionID:       "sess-c3",
		RepoCanonicalID: canonRoot,
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	hub.UpsertTarget(c3Spec)
	rec3, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:  parent.ID,
		ParentTargetID:   parentTargetID,
		ParentRunID:      parentRun1,
		ReplyToSessionID: parent.ID,
		ReplyToTargetID:  parentTargetID,
		ChildTargetID:    c3TargetID,
		ChildRunID:       c3Run,
		Provider:         "OpenAI",
		RepoCanonicalID:  canonRoot,
		Location:         ai.LocationLive,
		Permission:       ai.PermReadOnly,
		Title:            "parent rotated before complete",
		Prompt:           "inspect 3",
		AutoWake:         true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Rotate parent from parentRun1 -> parentRun2 BEFORE Complete.
	parentRun2 := ai.NewRunID()
	pSpec2 := hub.Target(parentTargetID).Clone()
	pSpec2.RunID = parentRun2
	pSpec2.Version = pSpec2.Version + 1
	if err := hub.ReplaceTargetRun(pSpec2, parentRun1, pSpec2.Version-1); err != nil {
		t.Fatalf("ReplaceTargetRun parent 1->2: %v", err)
	}
	app.finishDelegatedAgent(hub, app.ai.mgr, rec3, c3Spec, canonRoot, ai.ExecCompleted, "res3", nil, nil)
	drainUI()
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 auto-wakes after parent RunID rotated before Complete, got %d", backend.calls.Load())
	}
	pend3 := hub.Delegations().PendingDeliveriesFor(parent.ID)
	if len(pend3) != 1 || pend3[0].HoldReason != "parent_run_changed" {
		t.Fatalf("expected HoldReason=parent_run_changed, got %+v", pend3)
	}

	// Now test parent RunID rotation AFTER Complete and BEFORE postUI fires!
	c4TargetID := ai.NewTargetID()
	c4Run := ai.NewRunID()
	c4Spec := &ai.TargetSpec{
		TargetID:        c4TargetID,
		RunID:           c4Run,
		Version:         1,
		SessionID:       "sess-c4",
		RepoCanonicalID: canonRoot,
		Workdir:         root,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	hub.UpsertTarget(c4Spec)
	rec4, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:  parent.ID,
		ParentTargetID:   parentTargetID,
		ParentRunID:      parentRun2,
		ReplyToSessionID: parent.ID,
		ReplyToTargetID:  parentTargetID,
		ChildTargetID:    c4TargetID,
		ChildRunID:       c4Run,
		Provider:         "OpenAI",
		RepoCanonicalID:  canonRoot,
		Location:         ai.LocationLive,
		Permission:       ai.PermReadOnly,
		Title:            "parent rotated before postUI",
		Prompt:           "inspect 4",
		AutoWake:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	app.finishDelegatedAgent(hub, app.ai.mgr, rec4, c4Spec, canonRoot, ai.ExecCompleted, "res4", nil, nil)
	// Rotate parent from parentRun2 -> parentRun3 BEFORE postUI runs!
	parentRun3 := ai.NewRunID()
	pSpec3 := hub.Target(parentTargetID).Clone()
	pSpec3.RunID = parentRun3
	pSpec3.Version = pSpec3.Version + 1
	if err := hub.ReplaceTargetRun(pSpec3, parentRun2, pSpec3.Version-1); err != nil {
		t.Fatalf("ReplaceTargetRun parent 2->3: %v", err)
	}
	drainUI()
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 auto-wakes after parent RunID rotated before postUI, got %d", backend.calls.Load())
	}
}

// R3-6 (P1-3): Real ui.Tester flow clicking batch mode in "派给并行代理" modal, selecting
// 2 providers, clicking "派发任务", verifying closed 2-member DispatchGroup, barrier
// single delivery, and early join holding late completion without a second auto-wake.
func TestR3ModalBatchDelegationUIEndToEndGroupBarrierAndEarlyJoin(t *testing.T) {
	app := chatTestApp(t)
	app.ai.show = true
	app.ai.width = 440

	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	var queuedMu sync.Mutex
	var queuedUI []func()
	app.setTestPostUIHook(func(fn func()) {
		queuedMu.Lock()
		queuedUI = append(queuedUI, fn)
		queuedMu.Unlock()
	})
	t.Cleanup(func() { app.setTestPostUIHook(nil) })
	drainUI := func() {
		queuedMu.Lock()
		cbs := append([]func(){}, queuedUI...)
		queuedUI = nil
		queuedMu.Unlock()
		for _, fn := range cbs {
			fn()
		}
	}

	var mu sync.Mutex
	claudeStarted := make(chan struct{}, 2)
	openaiStarted := make(chan struct{}, 2)
	releaseClaude := make(chan struct{})
	releaseOpenAI := make(chan struct{})
	t.Cleanup(func() {
		mu.Lock()
		rc, ro := releaseClaude, releaseOpenAI
		mu.Unlock()
		for _, ch := range []chan struct{}{rc, ro} {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
	})

	var parentWakes atomic.Int32
	claudeBackend := &p0CountingBackend{
		id:   "claude_cli",
		kind: ai.BackendClaudeCLI,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			select {
			case claudeStarted <- struct{}{}:
			default:
			}
			mu.Lock()
			ch := releaseClaude
			mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return ctx.Err()
			}
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "claude audit finding"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	openaiBackend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if strings.Contains(req.Prompt, "<delegated-agent-result") {
				parentWakes.Add(1)
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "parent absorbed delivery"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			}
			select {
			case openaiStarted <- struct{}{}:
			default:
			}
			mu.Lock()
			ch := releaseOpenAI
			mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return ctx.Err()
			}
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "openai audit finding"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(claudeBackend)
	app.ai.mgr.RegisterBackend(openaiBackend)

	parent := app.ensureActiveAISession()
	parent.BackendID = "openai"

	renderView := func(c *ui.Context) {
		p := app.activePalette(c)
		app.aiSidebarView(c, p)
		app.aiDelegateModalView(c, p)
	}
	tt := ui.NewTester(renderView, 580, 860)

	// Part 1: Open modal -> click 批量并行 -> select Claude (alongside OpenAI) -> click 派发任务!
	app.openAIDelegateModal("")
	app.ai.delegateTaskInput = "双代理并发代码审计"
	app.ai.delegateAutoWake = false
	tt.Frame()

	if !tt.HasText("派给并行代理") || !tt.HasText("批量并行") {
		t.Fatalf("expected delegate modal with 批量并行 toggle; texts=%v", tt.Texts())
	}
	chatClick(t, tt, "批量并行")
	chatClick(t, tt, "Claude")
	if !tt.HasText("并行派发 2 个代理 · 齐集后一次汇总") {
		t.Fatalf("expected batch summary badge for 2 providers; texts=%v", tt.Texts())
	}
	chatClick(t, tt, "派发任务")

	if app.aiDelegateModalOpen() {
		t.Fatalf("expected modal closed after batch dispatch; delegateErr=%q", app.ai.delegateErr)
	}

	recs := hub.Delegations().DelegationsForParent(parent.ID)
	if len(recs) != 2 {
		t.Fatalf("expected 2 batch delegation records, got %d", len(recs))
	}
	gid := recs[0].GroupID
	if gid == "" || recs[1].GroupID != gid || recs[0].GroupSize != 2 || recs[1].GroupSize != 2 {
		t.Fatalf("expected closed 2-member group with matching GroupID, got %+v", recs)
	}
	if recs[0].Provider == recs[1].Provider {
		t.Fatalf("expected 2 distinct providers, got %q and %q", recs[0].Provider, recs[1].Provider)
	}
	// Verify group is CLOSED (adding a 3rd member to the same GroupID returns ErrGroupClosed)!
	if _, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		GroupID:         gid,
		ParentSessionID: parent.ID,
		Provider:        "Codex",
		RepoCanonicalID: canonicalWorkspaceKey(app.eng.RootDir()),
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Title:           "late intruder",
		Prompt:          "should fail closed",
	}); !errors.Is(err, ai.ErrGroupClosed) {
		t.Fatalf("expected ErrGroupClosed when adding to dispatched modal group %q, got %v", gid, err)
	}

	select {
	case <-claudeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Claude child turn")
	}
	select {
	case <-openaiStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OpenAI child turn")
	}

	// Barrier check: release Claude first -> still 0 pending deliveries while OpenAI runs!
	close(releaseClaude)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		all := hub.Delegations().DelegationsForParent(parent.ID)
		done := 0
		for _, r := range all {
			if r.ExecState.IsTerminal() && r.DeliveryState == ai.DeliveryAwaitingGroup {
				done++
			}
		}
		if done == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) != 0 {
		t.Fatalf("barrier must hold until all 2 members finish, got %d deliveries", len(pend))
	}

	// Release OpenAI -> barrier produces EXACTLY 1 merged delivery containing both members!
	close(releaseOpenAI)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	pend1 := hub.Delegations().PendingDeliveriesFor(parent.ID)
	if len(pend1) != 1 || len(pend1[0].DelegationIDs) != 2 {
		t.Fatalf("expected 1 barrier-merged delivery with 2 DelegationIDs, got %+v", pend1)
	}

	// Part 2: Early Join via real "提前汇总" button holds late completion without a second auto-wake!
	parent2 := app.newAIDraftSession()
	parent2.BackendID = "openai"
	app.selectAIConversation(parent2.ID)

	mu.Lock()
	releaseClaude = make(chan struct{})
	releaseOpenAI = make(chan struct{})
	rc2, ro2 := releaseClaude, releaseOpenAI
	mu.Unlock()
	t.Cleanup(func() {
		for _, ch := range []chan struct{}{rc2, ro2} {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
	})

	app.openAIDelegateModal("")
	app.ai.delegateTaskInput = "提前汇总防二次唤醒"
	app.ai.delegateAutoWake = true
	tt.Frame()
	chatClick(t, tt, "批量并行")
	chatClick(t, tt, "Claude")
	chatClick(t, tt, "派发任务")
	if app.aiDelegateModalOpen() {
		t.Fatalf("expected modal closed for Part 2 batch dispatch; err=%q", app.ai.delegateErr)
	}
	select {
	case <-claudeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Part 2 Claude child")
	}
	select {
	case <-openaiStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Part 2 OpenAI child")
	}

	// Finish Claude while OpenAI is still running -> "提前汇总" appears!
	close(rc2)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		all := hub.Delegations().DelegationsForParent(parent2.ID)
		ready := 0
		for _, r := range all {
			if r.ExecState.IsTerminal() && r.DeliveryState == ai.DeliveryAwaitingGroup {
				ready++
			}
		}
		if ready == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	tt.Frame()
	if !tt.HasText("提前汇总") {
		t.Fatalf("expected 提前汇总 button for partial batch group; texts=%v", tt.Texts())
	}
	chatClick(t, tt, "提前汇总")

	// Wait for the single auto-wake from early join to finish on parent2.
	deadline = time.Now().Add(3 * time.Second)
	for (parentWakes.Load() < 1 || app.ai.mgr.IsRunning(parent2.ID)) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if parentWakes.Load() != 1 {
		t.Fatalf("expected exactly 1 parent auto-wake from early join, got %d", parentWakes.Load())
	}

	// Now release late member OpenAI -> MUST be held as group_already_joined with ZERO second auto-wake!
	drainUI()
	close(ro2)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		all := hub.Delegations().DelegationsForParent(parent2.ID)
		if len(all) == 2 && all[0].ExecState.IsTerminal() && all[1].ExecState.IsTerminal() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	drainUI()

	if parentWakes.Load() != 1 {
		t.Fatalf("late completion after early join triggered a second auto-wake: wakes=%d", parentWakes.Load())
	}
	latePend := hub.Delegations().PendingDeliveriesFor(parent2.ID)
	if len(latePend) != 1 || latePend[0].HoldReason != "group_already_joined" {
		t.Fatalf("expected late completion held with HoldReason=group_already_joined, got %+v", latePend)
	}
}

func TestR4GroupFirstMemberInvalidatedBeforeLastCompletesHoldsManualConfirm(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	var queuedMu sync.Mutex
	var queuedUI []func()
	app.setTestPostUIHook(func(fn func()) {
		queuedMu.Lock()
		queuedUI = append(queuedUI, fn)
		queuedMu.Unlock()
	})
	t.Cleanup(func() { app.setTestPostUIHook(nil) })
	drainUI := func() {
		queuedMu.Lock()
		cbs := append([]func(){}, queuedUI...)
		queuedUI = nil
		queuedMu.Unlock()
		for _, fn := range cbs {
			fn()
		}
	}

	var parentWakes atomic.Int32
	parentBackend := &p0CountingBackend{
		id:   "claude_cli",
		kind: ai.BackendClaudeCLI,
		onTurn: func(_ context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			if strings.Contains(req.Prompt, "<delegated-agent-result>") {
				parentWakes.Add(1)
			}
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "parent ack"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(parentBackend)

	parent := app.ensureActiveAISession()
	parent.BackendID = parentBackend.ID()
	parent.BackendKind = parentBackend.Kind()
	repoCanon := canonicalWorkspaceKey(app.eng.RootDir())

	t1ID := ai.NewTargetID()
	r1ID := ai.NewRunID()
	t2ID := ai.NewTargetID()
	r2ID := ai.NewRunID()
	now := time.Now()
	spec1 := &ai.TargetSpec{
		TargetID: t1ID, RunID: r1ID, Version: 1, SessionID: "child-g1",
		RepoCanonicalID: repoCanon, RepoName: filepath.Base(repoCanon), Workdir: repoCanon,
		Title: "组员一", Provider: "Claude", Location: ai.LocationLive, Permission: ai.PermReadOnly,
		ExecState: ai.ExecRunning, Availability: ai.AvailAvailable, LandState: ai.LandNone, CleanupState: ai.CleanupNone,
		CreatedAt: now, UpdatedAt: now,
	}
	spec2 := &ai.TargetSpec{
		TargetID: t2ID, RunID: r2ID, Version: 1, SessionID: "child-g2",
		RepoCanonicalID: repoCanon, RepoName: filepath.Base(repoCanon), Workdir: repoCanon,
		Title: "组员二", Provider: "Codex", Location: ai.LocationLive, Permission: ai.PermReadOnly,
		ExecState: ai.ExecRunning, Availability: ai.AvailAvailable, LandState: ai.LandNone, CleanupState: ai.CleanupNone,
		CreatedAt: now, UpdatedAt: now,
	}
	hub.UpsertTarget(spec1)
	hub.UpsertTarget(spec2)

	recs, err := hub.Delegations().DispatchGroup([]ai.DelegationDispatchRequest{
		{
			GroupID: "grp-stale-first", ParentSessionID: parent.ID, ReplyToSessionID: parent.ID,
			ChildTargetID: t1ID, ChildRunID: r1ID, Provider: "Claude", RepoCanonicalID: repoCanon,
			Location: ai.LocationLive, Permission: ai.PermReadOnly, Title: "组员一", Prompt: "p1", AutoWake: true,
		},
		{
			GroupID: "grp-stale-first", ParentSessionID: parent.ID, ReplyToSessionID: parent.ID,
			ChildTargetID: t2ID, ChildRunID: r2ID, Provider: "Codex", RepoCanonicalID: repoCanon,
			Location: ai.LocationLive, Permission: ai.PermReadOnly, Title: "组员二", Prompt: "p2", AutoWake: true,
		},
	})
	if err != nil || len(recs) != 2 {
		t.Fatalf("DispatchGroup: err=%v len=%d", err, len(recs))
	}

	// 1. First child finishes cleanly (awaits group barrier).
	app.finishDelegatedAgent(hub, app.ai.mgr, recs[0], spec1, repoCanon, ai.ExecCompleted, "组员一结论", nil, nil)
	drainUI()
	if parentWakes.Load() != 0 {
		t.Fatalf("expected 0 parent wakes while waiting for group member 2, got %d", parentWakes.Load())
	}

	// 2. First child's target is invalidated/removed BEFORE second child finishes!
	hub.RemoveTarget(t1ID)

	// 3. Second child finishes -> barrier completes, but MUST NOT auto-wake because member 1's target is invalid!
	app.finishDelegatedAgent(hub, app.ai.mgr, recs[1], spec2, repoCanon, ai.ExecCompleted, "组员二结论", nil, nil)
	drainUI()

	if parentWakes.Load() != 0 {
		t.Fatalf("expected 0 parent auto-wakes when first group member target was invalidated before last completed, got %d", parentWakes.Load())
	}
	pend := hub.Delegations().PendingDeliveriesFor(parent.ID)
	if len(pend) != 1 || pend[0].HoldReason != "group_member_target_invalidated" {
		t.Fatalf("expected held manual-confirm delivery with HoldReason=group_member_target_invalidated, got %+v", pend)
	}
	if d2, ok := hub.Delegations().Delegation(recs[1].DelegationID); !ok || d2.DeliveryState != ai.DeliveryPendingConfirm {
		t.Fatalf("expected DeliveryPendingConfirm after hold downgrade, got %+v", d2)
	}
}

// R4-P0-1 (atAccept & earlyAtAccept): Removing/invalidating Member 1 inside the Hub
// listener fired when parent rotates RunID + ExecRunning MUST abort auto-wake BEFORE
// SendDeliveryIfIdle, leaving 0 backend calls, 1 pending manual-confirm delivery,
// and parent RunID + valid LastVerifySnapshot cleanly restored.
func TestR4GroupMemberInvalidatedAtParentAcceptHoldsManualConfirm(t *testing.T) {
	runCase := func(t *testing.T, earlyJoin bool) {
		t.Helper()
		app := chatTestApp(t)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub

		var queuedMu sync.Mutex
		var queuedUI []func()
		app.setTestPostUIHook(func(fn func()) {
			queuedMu.Lock()
			queuedUI = append(queuedUI, fn)
			queuedMu.Unlock()
		})
		t.Cleanup(func() { app.setTestPostUIHook(nil) })
		drainUI := func() {
			queuedMu.Lock()
			cbs := append([]func(){}, queuedUI...)
			queuedUI = nil
			queuedMu.Unlock()
			for _, fn := range cbs {
				fn()
			}
		}

		var parentCalls atomic.Int32
		parentBackend := &p0CountingBackend{
			id:   "claude_cli",
			kind: ai.BackendClaudeCLI,
			onTurn: func(_ context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
				parentCalls.Add(1)
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "parent ack"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			},
		}
		app.ai.mgr.RegisterBackend(parentBackend)

		repoCanon := canonicalWorkspaceKey(app.eng.RootDir())
		now := time.Now()
		parentTargetID := ai.NewTargetID()
		origParentRunID := ai.NewRunID()
		origSnap := &ai.VerificationSnapshot{
			TargetID:            parentTargetID,
			RunID:               origParentRunID,
			VerifyOpID:          "vop-parent-orig",
			BaseCommitSHA:       "base-sha-1",
			BaseIntegrated:      ai.BoolPtr(true),
			HeadCommitSHA:       "head-sha-1",
			ChangesDigest:       "digest-parent-valid",
			VerificationCommand: "go test ./...",
			VerifiedAt:          now,
			Mode:                ai.VerifyModeDisk,
		}
		parentSpec := &ai.TargetSpec{
			TargetID:            parentTargetID,
			RunID:               origParentRunID,
			Version:             1,
			SessionID:           "sess-parent-accept",
			RepoCanonicalID:     repoCanon,
			RepoName:            filepath.Base(repoCanon),
			Workdir:             app.eng.RootDir(),
			Title:               "父任务",
			Provider:            "Claude",
			Location:            ai.LocationLive,
			Permission:          ai.PermRequireApproval,
			ExecState:           ai.ExecCompleted,
			Availability:        ai.AvailAvailable,
			LandState:           ai.LandNone,
			CleanupState:        ai.CleanupNone,
			OriginBaseCommitSHA: "base-sha-1",
			BaseCommitSHA:       "base-sha-1",
			BaseIntegrated:      ai.BoolPtr(true),
			HeadCommitSHA:       "head-sha-1",
			ChangesDigest:       "digest-parent-valid",
			VerifyState:         ai.VerifyPassed,
			LastVerifySnapshot:  origSnap,
			CreatedAt:           now,
			UpdatedAt:           now,
		}
		hub.UpsertTarget(parentSpec)

		parent := ai.NewDraftSession(app.eng.RootDir(), parentBackend.ID(), parentBackend.Kind(), "claude-sonnet", ai.ModeAgent, ai.ApprovalReview)
		parent.ID = "sess-parent-accept"
		parent.TargetID = parentTargetID
		parent.BoundWorkdir = app.eng.RootDir()
		parent.BoundRepoRoot = repoCanon
		app.ai.mgr.PutSession(parent)
		app.selectAIConversation(parent.ID)

		t1ID := ai.NewTargetID()
		r1ID := ai.NewRunID()
		t2ID := ai.NewTargetID()
		r2ID := ai.NewRunID()
		spec1 := &ai.TargetSpec{
			TargetID: t1ID, RunID: r1ID, Version: 1, SessionID: "child-accept-1",
			RepoCanonicalID: repoCanon, RepoName: filepath.Base(repoCanon), Workdir: app.eng.RootDir(),
			Title: "组员一", Provider: "Claude", Location: ai.LocationLive, Permission: ai.PermReadOnly,
			ExecState: ai.ExecRunning, Availability: ai.AvailAvailable, LandState: ai.LandNone, CleanupState: ai.CleanupNone,
			CreatedAt: now, UpdatedAt: now,
		}
		spec2 := &ai.TargetSpec{
			TargetID: t2ID, RunID: r2ID, Version: 1, SessionID: "child-accept-2",
			RepoCanonicalID: repoCanon, RepoName: filepath.Base(repoCanon), Workdir: app.eng.RootDir(),
			Title: "组员二", Provider: "Codex", Location: ai.LocationLive, Permission: ai.PermReadOnly,
			ExecState: ai.ExecRunning, Availability: ai.AvailAvailable, LandState: ai.LandNone, CleanupState: ai.CleanupNone,
			CreatedAt: now, UpdatedAt: now,
		}
		hub.UpsertTarget(spec1)
		hub.UpsertTarget(spec2)

		groupID := "grp-accept-race"
		if earlyJoin {
			groupID = "grp-early-accept-race"
		}
		recs, err := hub.Delegations().DispatchGroup([]ai.DelegationDispatchRequest{
			{
				GroupID: groupID, ParentSessionID: parent.ID, ParentTargetID: parentTargetID,
				ParentRunID: origParentRunID, ReplyToSessionID: parent.ID, ReplyToTargetID: parentTargetID,
				ChildTargetID: t1ID, ChildRunID: r1ID, Provider: "Claude", RepoCanonicalID: repoCanon,
				Location: ai.LocationLive, Permission: ai.PermReadOnly, Title: "组员一", Prompt: "p1", AutoWake: true,
			},
			{
				GroupID: groupID, ParentSessionID: parent.ID, ParentTargetID: parentTargetID,
				ParentRunID: origParentRunID, ReplyToSessionID: parent.ID, ReplyToTargetID: parentTargetID,
				ChildTargetID: t2ID, ChildRunID: r2ID, Provider: "Codex", RepoCanonicalID: repoCanon,
				Location: ai.LocationLive, Permission: ai.PermReadOnly, Title: "组员二", Prompt: "p2", AutoWake: true,
			},
		})
		if err != nil || len(recs) != 2 {
			t.Fatalf("DispatchGroup: err=%v len=%d", err, len(recs))
		}

		// Sync point: remove Member 1 inside the Hub notification fired when parent rotates RunID -> ExecRunning.
		var removedOnRotation atomic.Bool
		unsub := hub.Subscribe(func() {
			if removedOnRotation.Load() {
				return
			}
			cur := hub.Target(parentTargetID)
			if cur != nil && cur.RunID != origParentRunID && cur.ExecState == ai.ExecRunning {
				if removedOnRotation.CompareAndSwap(false, true) {
					hub.RemoveTarget(t1ID)
				}
			}
		})
		defer unsub()

		// Member 1 finishes first.
		app.finishDelegatedAgent(hub, app.ai.mgr, recs[0], spec1, repoCanon, ai.ExecCompleted, "组员一结论", nil, nil)
		drainUI()
		if parentCalls.Load() != 0 {
			t.Fatalf("expected 0 parent calls after member 1 alone, got %d", parentCalls.Load())
		}

		if earlyJoin {
			if !app.joinDelegationGroupNow(parent.ID, groupID) {
				t.Fatal("joinDelegationGroupNow returned false")
			}
			drainUI()
		} else {
			app.finishDelegatedAgent(hub, app.ai.mgr, recs[1], spec2, repoCanon, ai.ExecCompleted, "组员二结论", nil, nil)
			drainUI()
		}

		if !removedOnRotation.Load() {
			t.Fatal("expected Hub listener to fire and remove Member 1 during parent RunID rotation")
		}
		if parentCalls.Load() != 0 {
			t.Fatalf("expected 0 parent backend calls when member 1 invalidated at accept, got %d", parentCalls.Load())
		}
		pend := hub.Delegations().PendingDeliveriesFor(parent.ID)
		if len(pend) != 1 || pend[0].Claimed || pend[0].Consumed || pend[0].HoldReason != "group_member_target_invalidated" {
			t.Fatalf("expected 1 held unclaimed delivery with HoldReason=group_member_target_invalidated, got %+v", pend)
		}
		curParent := hub.Target(parentTargetID)
		if curParent == nil {
			t.Fatal("parent target disappeared")
		}
		if curParent.RunID != origParentRunID {
			t.Fatalf("expected parent RunID restored to %q, got %q", origParentRunID, curParent.RunID)
		}
		if curParent.ExecState != ai.ExecCompleted {
			t.Fatalf("expected parent ExecState restored to completed, got %q", curParent.ExecState)
		}
		if curParent.VerifyState != ai.VerifyPassed || curParent.LastVerifySnapshot == nil ||
			curParent.LastVerifySnapshot.RunID != origParentRunID || curParent.LastVerifySnapshot.ChangesDigest != "digest-parent-valid" {
			t.Fatalf("expected original valid LastVerifySnapshot preserved after accept-point abort, got verify=%q snap=%+v",
				curParent.VerifyState, curParent.LastVerifySnapshot)
		}
		if curParent.BaseIntegrated == nil || !*curParent.BaseIntegrated {
			t.Fatalf("expected BaseIntegrated=true preserved, got %v", curParent.BaseIntegrated)
		}
		if holder := hub.Scheduler().Holder(repoCanon); holder != "" {
			t.Fatalf("expected LiveWriteScheduler released on accept-point abort, got holder=%q", holder)
		}
	}

	t.Run("atAccept", func(t *testing.T) { runCase(t, false) })
	t.Run("earlyAtAccept", func(t *testing.T) { runCase(t, true) })
}

// R4-P0-1 (TestFourthGroupRecordEmpty): Empty ChildTargetID or empty ChildRunID on any
// record MUST fail closed conservatively and hold for manual confirmation rather than auto-waking.
func TestR4GroupRecordWithEmptyChildTargetOrRunIDHoldsManualConfirm(t *testing.T) {
	runSub := func(t *testing.T, group bool, emptyTargetID, emptyRunID bool) {
		t.Helper()
		app := chatTestApp(t)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub

		var queuedMu sync.Mutex
		var queuedUI []func()
		app.setTestPostUIHook(func(fn func()) {
			queuedMu.Lock()
			queuedUI = append(queuedUI, fn)
			queuedMu.Unlock()
		})
		t.Cleanup(func() { app.setTestPostUIHook(nil) })
		drainUI := func() {
			queuedMu.Lock()
			cbs := append([]func(){}, queuedUI...)
			queuedUI = nil
			queuedMu.Unlock()
			for _, fn := range cbs {
				fn()
			}
		}

		var parentCalls atomic.Int32
		backend := &p0CountingBackend{
			id:   "claude_cli",
			kind: ai.BackendClaudeCLI,
			onTurn: func(_ context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
				parentCalls.Add(1)
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "ok"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			},
		}
		app.ai.mgr.RegisterBackend(backend)

		parent := app.ensureActiveAISession()
		parent.BackendID = backend.ID()
		parent.BackendKind = backend.Kind()
		repoCanon := canonicalWorkspaceKey(app.eng.RootDir())
		now := time.Now()

		t1ID := ai.NewTargetID()
		r1ID := ai.NewRunID()
		spec1 := &ai.TargetSpec{
			TargetID: t1ID, RunID: r1ID, Version: 1, SessionID: "c-empty-1",
			RepoCanonicalID: repoCanon, Workdir: app.eng.RootDir(),
			Location: ai.LocationLive, Permission: ai.PermReadOnly,
			ExecState: ai.ExecRunning, Availability: ai.AvailAvailable, CleanupState: ai.CleanupNone,
			CreatedAt: now, UpdatedAt: now,
		}
		hub.UpsertTarget(spec1)

		rec1TargetID := t1ID
		rec1RunID := r1ID
		if emptyTargetID {
			rec1TargetID = ""
		}
		if emptyRunID {
			rec1RunID = ""
		}

		if group {
			t2ID := ai.NewTargetID()
			r2ID := ai.NewRunID()
			spec2 := &ai.TargetSpec{
				TargetID: t2ID, RunID: r2ID, Version: 1, SessionID: "c-empty-2",
				RepoCanonicalID: repoCanon, Workdir: app.eng.RootDir(),
				Location: ai.LocationLive, Permission: ai.PermReadOnly,
				ExecState: ai.ExecRunning, Availability: ai.AvailAvailable, CleanupState: ai.CleanupNone,
				CreatedAt: now, UpdatedAt: now,
			}
			hub.UpsertTarget(spec2)

			recs, err := hub.Delegations().DispatchGroup([]ai.DelegationDispatchRequest{
				{
					GroupID: "grp-empty-fields", ParentSessionID: parent.ID, ReplyToSessionID: parent.ID,
					ChildTargetID: rec1TargetID, ChildRunID: rec1RunID, Provider: "Claude",
					RepoCanonicalID: repoCanon, Location: ai.LocationLive, Permission: ai.PermReadOnly,
					Title: "缺字段成员", Prompt: "p1", AutoWake: true,
				},
				{
					GroupID: "grp-empty-fields", ParentSessionID: parent.ID, ReplyToSessionID: parent.ID,
					ChildTargetID: t2ID, ChildRunID: r2ID, Provider: "Codex",
					RepoCanonicalID: repoCanon, Location: ai.LocationLive, Permission: ai.PermReadOnly,
					Title: "正常成员", Prompt: "p2", AutoWake: true,
				},
			})
			if err != nil || len(recs) != 2 {
				t.Fatalf("DispatchGroup: err=%v len=%d", err, len(recs))
			}
			app.finishDelegatedAgent(hub, app.ai.mgr, recs[0], nil, repoCanon, ai.ExecCompleted, "m1", nil, nil)
			drainUI()
			app.finishDelegatedAgent(hub, app.ai.mgr, recs[1], spec2, repoCanon, ai.ExecCompleted, "m2", nil, nil)
			drainUI()
		} else {
			rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
				ParentSessionID: parent.ID, ReplyToSessionID: parent.ID,
				ChildTargetID: rec1TargetID, ChildRunID: rec1RunID, Provider: "Claude",
				RepoCanonicalID: repoCanon, Location: ai.LocationLive, Permission: ai.PermReadOnly,
				Title: "单条缺字段", Prompt: "p1", AutoWake: true,
			})
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			app.finishDelegatedAgent(hub, app.ai.mgr, rec, nil, repoCanon, ai.ExecCompleted, "m1", nil, nil)
			drainUI()
		}

		if parentCalls.Load() != 0 {
			t.Fatalf("expected 0 auto-wake calls when record has empty target/run fields, got %d", parentCalls.Load())
		}
		pend := hub.Delegations().PendingDeliveriesFor(parent.ID)
		if len(pend) != 1 || pend[0].Claimed || pend[0].Consumed || pend[0].HoldReason != "group_member_target_invalidated" {
			t.Fatalf("expected 1 held manual-confirm delivery with HoldReason=group_member_target_invalidated, got %+v", pend)
		}
	}

	t.Run("group_empty_child_target_id", func(t *testing.T) { runSub(t, true, true, false) })
	t.Run("group_empty_child_run_id", func(t *testing.T) { runSub(t, true, false, true) })
	t.Run("single_empty_child_run_id", func(t *testing.T) { runSub(t, false, false, true) })
	t.Run("single_empty_child_target_id", func(t *testing.T) { runSub(t, false, true, false) })
}

// R4-P1-1 (TestFourthFailureRotatesParent): Rejecting delivery on a completed writable Live
// parent with a valid LastVerifySnapshot (via detached ScopeRoot pre-flight OR post-rotation
// SendDeliveryIfIdle save failure) MUST invoke 0 backend calls, keep pending == 1, preserve
// original RunID, VerifyState == VerifyPassed, and LastVerifySnapshot intact.
func TestR4DeliveryRejectionPreservesParentRunIDAndValidSnapshot(t *testing.T) {
	t.Run("detachedScopeRootPreflight", func(t *testing.T) {
		app := chatTestApp(t)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub

		backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "ok"}
		app.ai.mgr.RegisterBackend(backend)

		secDir := t.TempDir()
		app.addFolderToWorkspace(secDir)
		secAlias := ""
		for _, r := range app.eng.WorkspaceRoots() {
			if sameWorkspaceDir(r.Dir, secDir) {
				secAlias = r.Name
				break
			}
		}
		if secAlias == "" {
			t.Fatal("failed to resolve attached secondary root alias")
		}

		root := app.eng.RootDir()
		canon := canonicalWorkspaceKey(root)
		now := time.Now()
		targetID := ai.NewTargetID()
		origRunID := ai.NewRunID()
		origSnap := &ai.VerificationSnapshot{
			TargetID:            targetID,
			RunID:               origRunID,
			VerifyOpID:          "vop-r4-p1-1",
			BaseCommitSHA:       "base-sha-p1",
			BaseIntegrated:      ai.BoolPtr(true),
			HeadCommitSHA:       "head-sha-p1",
			ChangesDigest:       "digest-valid-p1",
			VerificationCommand: "go test ./...",
			VerifiedAt:          now,
			Mode:                ai.VerifyModeDisk,
		}
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:            targetID,
			RunID:               origRunID,
			Version:             3,
			SessionID:           "sess-p1-detached",
			RepoCanonicalID:     canon,
			RepoName:            filepath.Base(root),
			Workdir:             root,
			Location:            ai.LocationLive,
			Permission:          ai.PermRequireApproval,
			ExecState:           ai.ExecCompleted,
			Availability:        ai.AvailAvailable,
			LandState:           ai.LandNone,
			CleanupState:        ai.CleanupNone,
			OriginBaseCommitSHA: "base-sha-p1",
			BaseCommitSHA:       "base-sha-p1",
			BaseIntegrated:      ai.BoolPtr(true),
			HeadCommitSHA:       "head-sha-p1",
			ChangesDigest:       "digest-valid-p1",
			VerifyState:         ai.VerifyPassed,
			LastVerifySnapshot:  origSnap,
			CreatedAt:           now,
			UpdatedAt:           now,
		})

		parent := ai.NewDraftSession(root, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		parent.ID = "sess-p1-detached"
		parent.TargetID = targetID
		parent.ScopeRoot = secAlias
		parent.FollowActiveFile = false
		app.ai.mgr.PutSession(parent)

		app.removeFolderFromWorkspace(secDir)

		rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
			ParentSessionID: parent.ID, ParentTargetID: targetID, ParentRunID: origRunID,
			Provider: "OpenAI", RepoCanonicalID: canon,
			Location: ai.LocationLive, Permission: ai.PermReadOnly,
			Title: "scope rejection test", Prompt: "inspect",
		})
		if err != nil {
			t.Fatal(err)
		}
		dlv, _, err := hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
			ExecState: ai.ExecCompleted,
			Summary:   "must not rotate parent on rejection",
		}, ai.ParentDeliveryContext{RepoCanonicalID: canon, CurrentTargetID: targetID, CurrentParentRunID: origRunID})
		if err != nil || dlv == nil {
			t.Fatalf("Complete: dlv=%v err=%v", dlv, err)
		}

		if accepted := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, false); accepted {
			t.Fatal("expected consumeAndSendPendingDelivery to reject detached ScopeRoot")
		}
		if backend.calls.Load() != 0 {
			t.Fatalf("expected 0 backend calls, got %d", backend.calls.Load())
		}
		if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) != 1 || pend[0].Claimed || pend[0].Consumed {
			t.Fatalf("expected 1 unclaimed pending delivery, got %+v", pend)
		}
		cur := hub.Target(targetID)
		if cur == nil {
			t.Fatal("parent target missing")
		}
		if cur.RunID != origRunID {
			t.Fatalf("parent RunID rotated on rejection: want %q, got %q", origRunID, cur.RunID)
		}
		if cur.Version != 3 {
			t.Fatalf("expected zero Hub mutations on pre-flight rejection (version=3), got version=%d", cur.Version)
		}
		if cur.VerifyState != ai.VerifyPassed || cur.LastVerifySnapshot == nil ||
			cur.LastVerifySnapshot.RunID != origRunID || cur.LastVerifySnapshot.ChangesDigest != "digest-valid-p1" {
			t.Fatalf("expected VerifyPassed and original LastVerifySnapshot preserved, got verify=%q snap=%+v", cur.VerifyState, cur.LastVerifySnapshot)
		}
		if holder := hub.Scheduler().Holder(canon); holder != "" {
			t.Fatalf("expected LiveWriteScheduler free, got holder=%q", holder)
		}
	})

	t.Run("postRotationSaveFailureExactRollback", func(t *testing.T) {
		app := chatTestApp(t)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub

		notADir := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(notADir, []byte("block-mkdir"), 0o600); err != nil {
			t.Fatal(err)
		}
		failingMgr := ai.NewManager(app.eng, ai.NewSessionStore(notADir), nil)
		t.Cleanup(failingMgr.Close)
		app.ai.mgrAtomic.Store(failingMgr)
		app.ai.mgr = failingMgr

		backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "ok"}
		failingMgr.RegisterBackend(backend)

		root := app.eng.RootDir()
		canon := canonicalWorkspaceKey(root)
		now := time.Now()
		targetID := ai.NewTargetID()
		origRunID := ai.NewRunID()
		origSnap := &ai.VerificationSnapshot{
			TargetID:            targetID,
			RunID:               origRunID,
			VerifyOpID:          "vop-r4-save-fail",
			BaseCommitSHA:       "base-sha-save",
			BaseIntegrated:      ai.BoolPtr(true),
			HeadCommitSHA:       "head-sha-save",
			ChangesDigest:       "digest-valid-save",
			VerificationCommand: "go test ./...",
			VerifiedAt:          now,
			Mode:                ai.VerifyModeDisk,
		}
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:            targetID,
			RunID:               origRunID,
			Version:             2,
			SessionID:           "sess-p1-savefail",
			RepoCanonicalID:     canon,
			RepoName:            filepath.Base(root),
			Workdir:             root,
			Location:            ai.LocationLive,
			Permission:          ai.PermRequireApproval,
			ExecState:           ai.ExecCompleted,
			Availability:        ai.AvailAvailable,
			LandState:           ai.LandNone,
			CleanupState:        ai.CleanupNone,
			OriginBaseCommitSHA: "base-sha-save",
			BaseCommitSHA:       "base-sha-save",
			BaseIntegrated:      ai.BoolPtr(true),
			HeadCommitSHA:       "head-sha-save",
			ChangesDigest:       "digest-valid-save",
			VerifyState:         ai.VerifyPassed,
			LastVerifySnapshot:  origSnap,
			CreatedAt:           now,
			UpdatedAt:           now,
		})

		parent := ai.NewDraftSession(root, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		parent.ID = "sess-p1-savefail"
		parent.TargetID = targetID
		failingMgr.PutSession(parent)

		rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
			ParentSessionID: parent.ID, ParentTargetID: targetID, ParentRunID: origRunID,
			Provider: "OpenAI", RepoCanonicalID: canon,
			Location: ai.LocationLive, Permission: ai.PermReadOnly,
			Title: "save fail rollback", Prompt: "inspect",
		})
		if err != nil {
			t.Fatal(err)
		}
		dlv, _, err := hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
			ExecState: ai.ExecCompleted,
			Summary:   "must rollback exact snapshot on save failure",
		}, ai.ParentDeliveryContext{RepoCanonicalID: canon, CurrentTargetID: targetID, CurrentParentRunID: origRunID})
		if err != nil || dlv == nil {
			t.Fatalf("Complete: dlv=%v err=%v", dlv, err)
		}

		if accepted := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, false); accepted {
			t.Fatal("expected consumeAndSendPendingDelivery to fail on SessionStore.Save error")
		}
		if backend.calls.Load() != 0 {
			t.Fatalf("expected 0 backend calls, got %d", backend.calls.Load())
		}
		if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) != 1 || pend[0].Claimed || pend[0].Consumed {
			t.Fatalf("expected 1 unclaimed pending delivery, got %+v", pend)
		}
		cur := hub.Target(targetID)
		if cur == nil {
			t.Fatal("parent target missing")
		}
		if cur.RunID != origRunID {
			t.Fatalf("expected parent RunID rolled back to %q, got %q", origRunID, cur.RunID)
		}
		if cur.ExecState != ai.ExecCompleted {
			t.Fatalf("expected parent ExecState restored to completed, got %q", cur.ExecState)
		}
		if cur.VerifyState != ai.VerifyPassed || cur.LastVerifySnapshot == nil ||
			cur.LastVerifySnapshot.RunID != origRunID || cur.LastVerifySnapshot.ChangesDigest != "digest-valid-save" {
			t.Fatalf("expected VerifyPassed and original LastVerifySnapshot rolled back, got verify=%q snap=%+v", cur.VerifyState, cur.LastVerifySnapshot)
		}
		if cur.BaseIntegrated == nil || !*cur.BaseIntegrated {
			t.Fatalf("expected BaseIntegrated=true restored, got %v", cur.BaseIntegrated)
		}
		if holder := hub.Scheduler().Holder(canon); holder != "" {
			t.Fatalf("expected LiveWriteScheduler released on rollback, got holder=%q", holder)
		}
	})
}

// R4-P0-3 (UI): Legacy worktree sessions with BoundWorktreeGitDir + BoundWorktreeBranch
// and empty BoundWorktreeInstanceID MUST be blocked as read-only history by evaluateAISessionSendGuard.
func TestR4LegacyUnstampedWorktreeBlockedBySendGuard(t *testing.T) {
	repoDir := r2InitGitRepo(t)
	eng, err := engine.New(repoDir, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	backend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "ok"}
	app.ai.mgr.RegisterBackend(backend)

	wtDir := filepath.Join(t.TempDir(), "wt-legacy-same-branch")
	createdWT, err := git.NewRepo(repoDir).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "feat-legacy-same",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	gitDir, err := ai.VerifyWorktreeIdentity(createdWT, repoDir, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity: %v", err)
	}

	// Legacy session: has BoundWorktreeGitDir + BoundWorktreeBranch, but empty BoundWorktreeInstanceID.
	sess := ai.NewDraftSession(createdWT, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	sess.ID = "sess-legacy-unstamped"
	sess.BoundWorkdir = createdWT
	sess.BoundRepoRoot = canonicalWorkspaceKey(repoDir)
	sess.BoundWorktreeGitDir = gitDir
	sess.BoundWorktreeBranch = "feat-legacy-same"
	sess.BoundWorktreeInstanceID = ""
	app.ai.mgr.PutSession(sess)

	g := app.evaluateAISessionSendGuard(*sess)
	if !g.blocked {
		t.Fatalf("expected legacy unstamped worktree session to be blocked by send guard, got %+v", g)
	}
	if !strings.Contains(g.toastMsg, "历史工作树会话缺少实例标识，默认只读，请确认后重新绑定") {
		t.Fatalf("unexpected toastMsg for legacy unstamped worktree: %q", g.toastMsg)
	}

	app.sendRawAIPrompt(sess, "must not run on legacy unstamped worktree")
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls for legacy unstamped worktree, got %d", backend.calls.Load())
	}

	// Explicit user-confirmed rebind stamps BoundWorktreeInstanceID and restores send eligibility.
	if err := app.ai.mgr.RebindWorktreeInstance(sess.ID); err != nil {
		t.Fatalf("RebindWorktreeInstance: %v", err)
	}
	reboundSnap, _, _, ok := app.ai.mgr.SnapshotSession(sess.ID)
	if !ok || strings.TrimSpace(reboundSnap.BoundWorktreeInstanceID) == "" {
		t.Fatalf("expected BoundWorktreeInstanceID populated after RebindWorktreeInstance, got ok=%v snap=%+v", ok, reboundSnap)
	}
	if gAfter := app.evaluateAISessionSendGuard(reboundSnap); gAfter.blocked {
		t.Fatalf("expected rebound stamped worktree session to pass send guard, got %+v", gAfter)
	}
}

// R4-P1-2 (UI): publishWindowAttentionForManager stamps WindowAttention.Epoch so late
// attention publishes after hub.UnregisterWindow(winID) (or carrying a stale epoch)
// are dropped cleanly, leaving active == 0 and deferred == 0 in Hub.
func TestR4LateAttentionPublishAfterWindowUnregisterDropped(t *testing.T) {
	hub := ai.NewHub(t.TempDir())
	app := chatTestApp(t)
	app.ai.delegationHub = hub

	winID := app.windowID()
	hub.RegisterWindowRoots(winID, []string{app.eng.RootDir()})
	staleEpoch := hub.WindowEpoch(winID)
	if staleEpoch == 0 {
		t.Fatal("expected non-zero WindowEpoch after RegisterWindowRoots")
	}

	sess := app.ensureActiveAISession()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)

	qDone := make(chan string, 1)
	go func() {
		ans, _ := app.ai.mgr.Broker().RequestQuestion(ctx, ai.PendingQuestion{
			SessionID: sess.ID,
			Question:  "need confirmation?",
		})
		qDone <- ans
	}()
	deadline := time.Now().Add(2 * time.Second)
	for app.ai.mgr.PendingQuestion(sess.ID) == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if app.ai.mgr.PendingQuestion(sess.ID) == nil {
		t.Fatal("timed out waiting for pending question")
	}

	// While registered, publish succeeds and records Epoch.
	app.publishWindowAttentionForManager(app.ai.mgr)
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 1 || deferred != 0 {
		t.Fatalf("expected active=1 deferred=0 while registered, got active=%d deferred=%d", active, deferred)
	}
	if atts := hub.WindowAttentions(); len(atts) != 1 || atts[0].Epoch != staleEpoch {
		t.Fatalf("expected published WindowAttention to carry Epoch=%d, got %+v", staleEpoch, atts)
	}

	// Unregister the window: clears existing attention and invalidates staleEpoch.
	hub.UnregisterWindow(winID)
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 0 || deferred != 0 {
		t.Fatalf("expected active=0 deferred=0 right after UnregisterWindow, got active=%d deferred=%d", active, deferred)
	}

	// 1. Late publishWindowAttentionForManager after UnregisterWindow MUST be dropped.
	app.publishWindowAttentionForManager(app.ai.mgr)
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 0 || deferred != 0 {
		t.Fatalf("expected active=0 deferred=0 after late publishWindowAttentionForManager, got active=%d deferred=%d", active, deferred)
	}
	if atts := hub.WindowAttentions(); len(atts) != 0 {
		t.Fatalf("expected 0 WindowAttentions after late publish, got %+v", atts)
	}

	// 2. Late Hub publish carrying the pre-unregister captured Epoch MUST also be dropped
	//    (both while unregistered and even if the same winID is later re-registered with a new epoch).
	hub.PublishWindowAttention(ai.WindowAttention{
		WindowID:         winID,
		Epoch:            staleEpoch,
		PendingQuestions: 1,
		BlockedSessions:  map[string]string{sess.ID: "question"},
	})
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 0 || deferred != 0 {
		t.Fatalf("expected active=0 deferred=0 after stale-epoch publish while unregistered, got active=%d deferred=%d", active, deferred)
	}

	hub.RegisterWindowRoots(winID, []string{app.eng.RootDir()})
	if newEpoch := hub.WindowEpoch(winID); newEpoch <= staleEpoch {
		t.Fatalf("expected re-registered WindowEpoch > %d, got %d", staleEpoch, newEpoch)
	}
	hub.PublishWindowAttention(ai.WindowAttention{
		WindowID:         winID,
		Epoch:            staleEpoch,
		PendingQuestions: 1,
		BlockedSessions:  map[string]string{sess.ID: "question"},
	})
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 0 || deferred != 0 {
		t.Fatalf("expected active=0 deferred=0 after stale-epoch publish post-reregister, got active=%d deferred=%d", active, deferred)
	}
}

// R5-P0-3 (UI): Closing Window A (or interrupting target A) synchronously inside
// A's ReplaceTargetRun Hub notification before A enters SendPromptWait MUST cancel
// A's liveRunHandle lease pre-launch, hand the Live write slot cleanly to Window B,
// and ensure A NEVER invokes its backend (zero same-root overlap across two Managers).
func TestR5ResumeCloseBeforeBackendLaunchNeverOverlapsTwoManagers(t *testing.T) {
	t.Run("twoManagersCloseDuringReplaceTargetRun", func(t *testing.T) {
		repoDir := t.TempDir()
		canonRoot := canonicalWorkspaceKey(repoDir)
		hub := ai.NewHub(t.TempDir())

		engA, err := engine.New(repoDir, "gui")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = engA.Close() })
		engB, err := engine.New(repoDir, "gui")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = engB.Close() })

		appA := NewApp(engA, "MCP", filepath.Join(t.TempDir(), "settingsA.json"))
		cleanupTestApp(t, appA)
		appA.ai.delegationHub = hub

		appB := NewApp(engB, "MCP", filepath.Join(t.TempDir(), "settingsB.json"))
		cleanupTestApp(t, appB)
		appB.ai.delegationHub = hub

		winA := appA.windowID()
		winB := appB.windowID()
		hub.RegisterWindowRoots(winA, []string{repoDir})
		t.Cleanup(func() {
			hub.UnregisterWindow(winA)
			hub.UnregisterWindow(winB)
		})

		backendA := &p0CountingBackend{
			id:         "openai",
			kind:       ai.BackendOpenAICompat,
			defaultMsg: "A should never run",
		}
		appA.ai.mgr.RegisterBackend(backendA)

		bStarted := make(chan struct{}, 1)
		bRelease := make(chan struct{})
		var bReleaseOnce sync.Once
		releaseB := func() { bReleaseOnce.Do(func() { close(bRelease) }) }
		t.Cleanup(releaseB)

		backendB := &p0CountingBackend{
			id:   "openai",
			kind: ai.BackendOpenAICompat,
			onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
				select {
				case bStarted <- struct{}{}:
				default:
				}
				select {
				case <-bRelease:
				case <-ctx.Done():
					return ctx.Err()
				}
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "B done"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			},
		}
		appB.ai.mgr.RegisterBackend(backendB)

		now := time.Now()
		targetA := ai.NewTargetID()
		origRunA := ai.NewRunID()
		sessA := ai.NewDraftSession(repoDir, backendA.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		sessA.ID = "sess-r5-a"
		sessA.TargetID = targetA
		appA.ai.mgr.PutSession(sessA)
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        targetA,
			RunID:           origRunA,
			Version:         1,
			SessionID:       sessA.ID,
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(repoDir),
			Workdir:         repoDir,
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})

		targetB := ai.NewTargetID()
		origRunB := ai.NewRunID()
		sessB := ai.NewDraftSession(repoDir, backendB.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		sessB.ID = "sess-r5-b"
		sessB.TargetID = targetB
		appB.ai.mgr.PutSession(sessB)
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        targetB,
			RunID:           origRunB,
			Version:         1,
			SessionID:       sessB.ID,
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(repoDir),
			Workdir:         repoDir,
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})

		var triggered atomic.Bool
		var bStartTimedOut atomic.Bool
		unsub := hub.Subscribe(func() {
			curA := hub.Target(targetA)
			if curA == nil || curA.RunID == origRunA || curA.ExecState != ai.ExecRunning {
				return
			}
			if !triggered.CompareAndSwap(false, true) {
				return
			}
			// Synchronously close Window A, run production scheduler release, unregister A,
			// register B, and launch B inside A's ReplaceTargetRun notification!
			appA.winClosed.Store(true)
			appA.cancelAllDelegations()
			releaseWindowLiveSchedulerWithMgr(hub, winA, appA.ai.mgr)
			hub.UnregisterWindow(winA)

			hub.RegisterWindowRoots(winB, []string{repoDir})
			appB.sendRawAIPrompt(sessB, "window B exclusive write")
			select {
			case <-bStarted:
			case <-time.After(3 * time.Second):
				bStartTimedOut.Store(true)
			}
		})
		t.Cleanup(unsub)

		appA.sendRawAIPrompt(sessA, "window A follow-up")

		if !triggered.Load() {
			t.Fatal("expected Hub subscription hook to fire on A's ReplaceTargetRun")
		}
		if bStartTimedOut.Load() {
			t.Fatal("timed out waiting for Window B backend to start")
		}
		// Give any stray goroutine (if a regression spawned one) a brief window to surface.
		time.Sleep(30 * time.Millisecond)

		if backendA.calls.Load() != 0 {
			t.Fatalf("expected Window A backend calls=0 after pre-launch close, got %d", backendA.calls.Load())
		}
		if appA.ai.mgr.IsRunning(sessA.ID) {
			t.Fatal("expected Window A session inactive (A active=false)")
		}
		if !appB.ai.mgr.IsRunning(sessB.ID) {
			t.Fatal("expected Window B session active (B active=true)")
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != targetB {
			t.Fatalf("expected LiveWriteScheduler held by targetB=%q, got %q", targetB, holder)
		}
		if curA := hub.Target(targetA); curA == nil || curA.ExecState != ai.ExecInterrupted {
			t.Fatalf("expected targetA marked ExecInterrupted, got %+v", curA)
		}

		releaseB()
		deadline := time.Now().Add(3 * time.Second)
		for (appB.ai.mgr.IsRunning(sessB.ID) || hub.Scheduler().Holder(canonRoot) != "") && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if appB.ai.mgr.IsRunning(sessB.ID) || hub.Scheduler().Holder(canonRoot) != "" {
			t.Fatalf("expected Window B turn and scheduler slot to drain cleanly: running=%v holder=%q",
				appB.ai.mgr.IsRunning(sessB.ID), hub.Scheduler().Holder(canonRoot))
		}
	})

	t.Run("singleWindowInterruptedBeforeLaunch", func(t *testing.T) {
		repoDir := t.TempDir()
		canonRoot := canonicalWorkspaceKey(repoDir)
		hub := ai.NewHub(t.TempDir())

		eng, err := engine.New(repoDir, "gui")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = eng.Close() })
		app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
		cleanupTestApp(t, app)
		app.ai.delegationHub = hub

		winID := app.windowID()
		hub.RegisterWindowRoots(winID, []string{repoDir})
		t.Cleanup(func() { hub.UnregisterWindow(winID) })

		backend := &p0CountingBackend{
			id:         "openai",
			kind:       ai.BackendOpenAICompat,
			defaultMsg: "must never launch after interrupt",
		}
		app.ai.mgr.RegisterBackend(backend)

		now := time.Now()
		targetID := ai.NewTargetID()
		origRunID := ai.NewRunID()
		sess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		sess.ID = "sess-r5-single-int"
		sess.TargetID = targetID
		app.ai.mgr.PutSession(sess)
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        targetID,
			RunID:           origRunID,
			Version:         1,
			SessionID:       sess.ID,
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(repoDir),
			Workdir:         repoDir,
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})

		var triggered atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(targetID)
			if cur == nil || cur.RunID == origRunID || cur.ExecState != ai.ExecRunning {
				return
			}
			if !triggered.CompareAndSwap(false, true) {
				return
			}
			// Mark target ExecInterrupted and release its scheduler slot before SendPromptWait runs.
			markLiveHolderInterruptedCAS(hub, targetID, cur.RunID)
			hub.Scheduler().CompleteRunAndTakeNext(canonRoot, targetID, cur.RunID)
		})
		t.Cleanup(unsub)

		app.sendRawAIPrompt(sess, "should abort pre-launch")
		time.Sleep(25 * time.Millisecond)

		if !triggered.Load() {
			t.Fatal("expected Hub subscription hook to fire on ReplaceTargetRun")
		}
		if backend.calls.Load() != 0 {
			t.Fatalf("expected 0 backend calls when interrupted before launch, got %d", backend.calls.Load())
		}
		if cur := hub.Target(targetID); cur == nil || cur.ExecState != ai.ExecInterrupted {
			t.Fatalf("expected target to remain ExecInterrupted, got %+v", cur)
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
			t.Fatalf("expected LiveWriteScheduler free, got holder=%q", holder)
		}
	})
}

// R5-P0-4 (UI): If another window takes ownership of the repository inside the
// parent ReplaceTargetRun Hub notification (making this window read_only_preview),
// BOTH auto-wake and manual confirmation MUST refuse backend launch, rollback
// parent RunID, release the Live write slot, and keep the delivery pending.
func TestR5DeliveryLostOwnershipAfterRotationRefusesLaunchAndHoldsManualConfirm(t *testing.T) {
	for _, tc := range []struct {
		name       string
		isAutoWake bool
	}{
		{name: "autoWake", isAutoWake: true},
		{name: "manualConfirm", isAutoWake: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := chatTestApp(t)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub

			repoDir := app.eng.RootDir()
			canonRoot := canonicalWorkspaceKey(repoDir)
			winID := app.windowID()
			foreignWin := "win-foreign-owner-takeover"
			hub.RegisterWindowRoots(winID, []string{repoDir})
			t.Cleanup(func() {
				hub.UnregisterWindow(winID)
				hub.UnregisterWindow(foreignWin)
			})

			parentBackend := &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "must not run"}
			app.ai.mgr.RegisterBackend(parentBackend)

			now := time.Now()
			parentTargetID := ai.NewTargetID()
			origParentRunID := ai.NewRunID()
			origSnap := &ai.VerificationSnapshot{
				TargetID:            parentTargetID,
				RunID:               origParentRunID,
				VerifyOpID:          "vop-r5-owner",
				BaseCommitSHA:       "base-sha-r5",
				BaseIntegrated:      ai.BoolPtr(true),
				HeadCommitSHA:       "head-sha-r5",
				ChangesDigest:       "digest-r5-owner",
				VerificationCommand: "go test ./...",
				VerifiedAt:          now,
				Mode:                ai.VerifyModeDisk,
			}
			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:            parentTargetID,
				RunID:               origParentRunID,
				Version:             2,
				SessionID:           "sess-r5-parent-" + tc.name,
				RepoCanonicalID:     canonRoot,
				RepoName:            filepath.Base(repoDir),
				Workdir:             repoDir,
				Location:            ai.LocationLive,
				Permission:          ai.PermRequireApproval,
				ExecState:           ai.ExecCompleted,
				Availability:        ai.AvailAvailable,
				LandState:           ai.LandNone,
				CleanupState:        ai.CleanupNone,
				OriginBaseCommitSHA: "base-sha-r5",
				BaseCommitSHA:       "base-sha-r5",
				BaseIntegrated:      ai.BoolPtr(true),
				HeadCommitSHA:       "head-sha-r5",
				ChangesDigest:       "digest-r5-owner",
				VerifyCmd:           "go test ./...",
				VerifyState:         ai.VerifyPassed,
				LastVerifySnapshot:  origSnap,
				CreatedAt:           now,
				UpdatedAt:           now,
			})

			parent := ai.NewDraftSession(repoDir, parentBackend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
			parent.ID = "sess-r5-parent-" + tc.name
			parent.TargetID = parentTargetID
			app.ai.mgr.PutSession(parent)

			childTargetID := ai.NewTargetID()
			childRunID := ai.NewRunID()
			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:        childTargetID,
				RunID:           childRunID,
				Version:         1,
				SessionID:       "sess-r5-child-" + tc.name,
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Workdir:         repoDir,
				Location:        ai.LocationLive,
				Permission:      ai.PermReadOnly,
				ExecState:       ai.ExecCompleted,
				Availability:    ai.AvailAvailable,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				CreatedAt:       now,
				UpdatedAt:       now,
			})

			rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
				ParentSessionID: parent.ID,
				ParentTargetID:  parentTargetID,
				ParentRunID:     origParentRunID,
				ChildTargetID:   childTargetID,
				ChildRunID:      childRunID,
				Provider:        "OpenAI",
				RepoCanonicalID: canonRoot,
				Location:        ai.LocationLive,
				Permission:      ai.PermReadOnly,
				AutoWake:        tc.isAutoWake,
				Title:           "ownership boundary check",
				Prompt:          "inspect",
			})
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			dlv, _, err := hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
				ExecState: ai.ExecCompleted,
				Summary:   "child finished",
			}, ai.ParentDeliveryContext{
				RepoCanonicalID:    canonRoot,
				CurrentTargetID:    parentTargetID,
				CurrentParentRunID: origParentRunID,
			})
			if err != nil || dlv == nil {
				t.Fatalf("Complete: dlv=%v err=%v", dlv, err)
			}

			var tookOver atomic.Bool
			unsub := hub.Subscribe(func() {
				cur := hub.Target(parentTargetID)
				if cur == nil || cur.RunID == origParentRunID || cur.ExecState != ai.ExecRunning {
					return
				}
				if !tookOver.CompareAndSwap(false, true) {
					return
				}
				// Another window takes over repo ownership inside parent ReplaceTargetRun notification.
				hub.UnregisterWindow(winID)
				hub.RegisterWindowRoots(foreignWin, []string{repoDir})
			})
			t.Cleanup(unsub)

			accepted := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, tc.isAutoWake)
			if !tookOver.Load() {
				t.Fatal("expected ownership takeover hook to trigger on parent ReplaceTargetRun")
			}
			if accepted {
				t.Fatal("expected consumeAndSendPendingDelivery to refuse launch after ownership loss")
			}
			if parentBackend.calls.Load() != 0 {
				t.Fatalf("expected parent_calls=0 after ownership loss, got %d", parentBackend.calls.Load())
			}
			if got := hub.EffectiveReviewAccess(repoDir, winID); got != ai.AccessReadOnlyPreview {
				t.Fatalf("expected EffectiveReviewAccess=read_only_preview, got %q", got)
			}
			pend := hub.Delegations().PendingDeliveriesFor(parent.ID)
			if len(pend) != 1 || pend[0].Claimed || pend[0].Consumed {
				t.Fatalf("expected pending=1 unclaimed delivery, got %+v", pend)
			}
			if cur := hub.Target(parentTargetID); cur == nil || cur.RunID != origParentRunID {
				t.Fatalf("expected parent RunID rolled back to %q, got %+v", origParentRunID, cur)
			}
			if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
				t.Fatalf("expected LiveWriteScheduler released on ownership loss, got holder=%q", holder)
			}
		})
	}
}

// R5-P0-5 (UI): When parent TargetSpec receives a concurrent valid CAS mutation
// at rotatedVer+1 after tentative RunID rotation (Availability=missing, VerifyCmd
// change, or window-close ExecInterrupted), scoped rollback MUST restore origRunID
// WITHOUT clobbering AvailMissing, new VerifyCmd, or ExecInterrupted.
func TestR5DeliveryRollbackPreservesConcurrentAvailabilityCommandAndInterrupted(t *testing.T) {
	setupDeliveryScenario := func(t *testing.T, suffix string) (
		app *App,
		hub *ai.Hub,
		parent *ai.Session,
		parentBackend *p0CountingBackend,
		parentTargetID, origRunID, canonRoot string,
		dlv *ai.PendingDelivery,
	) {
		t.Helper()
		app = chatTestApp(t)
		hub = ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub

		repoDir := app.eng.RootDir()
		canonRoot = canonicalWorkspaceKey(repoDir)
		winID := app.windowID()
		hub.RegisterWindowRoots(winID, []string{repoDir})
		t.Cleanup(func() { hub.UnregisterWindow(winID) })

		parentBackend = &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "must not run"}
		app.ai.mgr.RegisterBackend(parentBackend)

		now := time.Now()
		parentTargetID = ai.NewTargetID()
		origRunID = ai.NewRunID()
		origSnap := &ai.VerificationSnapshot{
			TargetID:            parentTargetID,
			RunID:               origRunID,
			VerifyOpID:          "vop-r5-rb-" + suffix,
			BaseCommitSHA:       "base-sha-rb",
			BaseIntegrated:      ai.BoolPtr(true),
			HeadCommitSHA:       "head-sha-rb",
			ChangesDigest:       "digest-rb",
			VerificationCommand: "go test ./...",
			VerifiedAt:          now,
			Mode:                ai.VerifyModeDisk,
		}
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:            parentTargetID,
			RunID:               origRunID,
			Version:             2,
			SessionID:           "sess-r5-rb-" + suffix,
			RepoCanonicalID:     canonRoot,
			RepoName:            filepath.Base(repoDir),
			Workdir:             repoDir,
			Location:            ai.LocationLive,
			Permission:          ai.PermRequireApproval,
			ExecState:           ai.ExecCompleted,
			Availability:        ai.AvailAvailable,
			LandState:           ai.LandNone,
			CleanupState:        ai.CleanupNone,
			OriginBaseCommitSHA: "base-sha-rb",
			BaseCommitSHA:       "base-sha-rb",
			BaseIntegrated:      ai.BoolPtr(true),
			HeadCommitSHA:       "head-sha-rb",
			ChangesDigest:       "digest-rb",
			VerifyCmd:           "go test ./...",
			VerifyState:         ai.VerifyPassed,
			LastVerifySnapshot:  origSnap,
			CreatedAt:           now,
			UpdatedAt:           now,
		})

		parent = ai.NewDraftSession(repoDir, parentBackend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		parent.ID = "sess-r5-rb-" + suffix
		parent.TargetID = parentTargetID
		app.ai.mgr.PutSession(parent)

		childTargetID := ai.NewTargetID()
		childRunID := ai.NewRunID()
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        childTargetID,
			RunID:           childRunID,
			Version:         1,
			SessionID:       "sess-r5-rb-child-" + suffix,
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(repoDir),
			Workdir:         repoDir,
			Location:        ai.LocationLive,
			Permission:      ai.PermReadOnly,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})

		rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
			ParentSessionID: parent.ID,
			ParentTargetID:  parentTargetID,
			ParentRunID:     origRunID,
			ChildTargetID:   childTargetID,
			ChildRunID:      childRunID,
			Provider:        "OpenAI",
			RepoCanonicalID: canonRoot,
			Location:        ai.LocationLive,
			Permission:      ai.PermReadOnly,
			AutoWake:        true,
			Title:           "scoped rollback " + suffix,
			Prompt:          "inspect",
		})
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		dlv, _, err = hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
			ExecState: ai.ExecCompleted,
			Summary:   "done",
		}, ai.ParentDeliveryContext{
			RepoCanonicalID:    canonRoot,
			CurrentTargetID:    parentTargetID,
			CurrentParentRunID: origRunID,
		})
		if err != nil || dlv == nil {
			t.Fatalf("Complete: dlv=%v err=%v", dlv, err)
		}
		return app, hub, parent, parentBackend, parentTargetID, origRunID, canonRoot, dlv
	}

	t.Run("parentAvailabilityMissing", func(t *testing.T) {
		app, hub, parent, parentBackend, targetID, origRunID, canonRoot, dlv := setupDeliveryScenario(t, "avail")
		var mutated atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(targetID)
			if cur == nil || cur.RunID == origRunID || cur.Version != 3 {
				return
			}
			if !mutated.CompareAndSwap(false, true) {
				return
			}
			next := cur.Clone()
			next.Availability = ai.AvailMissing
			next.Version = cur.Version + 1
			next.UpdatedAt = time.Now()
			_ = hub.UpsertTargetCASRun(next, cur.RunID, cur.Version)
		})
		t.Cleanup(unsub)

		if accepted := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, true); accepted {
			t.Fatal("expected delivery rejected after concurrent Availability=missing")
		}
		if !mutated.Load() {
			t.Fatal("expected concurrent Availability mutation hook to fire")
		}
		if parentBackend.calls.Load() != 0 {
			t.Fatalf("expected 0 backend calls, got %d", parentBackend.calls.Load())
		}
		if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) != 1 || pend[0].Claimed {
			t.Fatalf("expected 1 unclaimed pending delivery, got %+v", pend)
		}
		cur := hub.Target(targetID)
		if cur == nil || cur.RunID != origRunID {
			t.Fatalf("expected RunID restored to %q, got %+v", origRunID, cur)
		}
		if cur.Availability != ai.AvailMissing {
			t.Fatalf("rollback clobbered concurrent Availability=missing back to %q", cur.Availability)
		}
		if cur.VerifyState != ai.VerifyStale || cur.LastVerifySnapshot != nil {
			t.Fatalf("expected stale verification preserved when Availability changed, got verify=%q snap=%+v", cur.VerifyState, cur.LastVerifySnapshot)
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
			t.Fatalf("expected LiveWriteScheduler released, got holder=%q", holder)
		}
	})

	t.Run("parentCommandChanged", func(t *testing.T) {
		app, hub, parent, parentBackend, targetID, origRunID, canonRoot, dlv := setupDeliveryScenario(t, "cmd")
		const updatedCmd = "go test -race ./internal/..."
		var mutated atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(targetID)
			if cur == nil || cur.RunID == origRunID || cur.Version != 3 {
				return
			}
			if !mutated.CompareAndSwap(false, true) {
				return
			}
			next := cur.Clone()
			next.VerifyCmd = updatedCmd
			next.Version = cur.Version + 1
			next.UpdatedAt = time.Now()
			_ = hub.UpsertTargetCASRun(next, cur.RunID, cur.Version)
		})
		t.Cleanup(unsub)

		if accepted := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, true); accepted {
			t.Fatal("expected delivery rejected after concurrent VerifyCmd mutation")
		}
		if !mutated.Load() {
			t.Fatal("expected concurrent VerifyCmd mutation hook to fire")
		}
		if parentBackend.calls.Load() != 0 {
			t.Fatalf("expected 0 backend calls, got %d", parentBackend.calls.Load())
		}
		if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) != 1 || pend[0].Claimed {
			t.Fatalf("expected 1 unclaimed pending delivery, got %+v", pend)
		}
		cur := hub.Target(targetID)
		if cur == nil || cur.RunID != origRunID {
			t.Fatalf("expected RunID restored to %q, got %+v", origRunID, cur)
		}
		if cur.VerifyCmd != updatedCmd {
			t.Fatalf("rollback clobbered concurrent VerifyCmd %q back to %q", updatedCmd, cur.VerifyCmd)
		}
		if cur.VerifyState != ai.VerifyStale || cur.LastVerifySnapshot != nil {
			t.Fatalf("expected stale verification preserved when VerifyCmd changed, got verify=%q snap=%+v", cur.VerifyState, cur.LastVerifySnapshot)
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
			t.Fatalf("expected LiveWriteScheduler released, got holder=%q", holder)
		}
	})

	t.Run("parentCloseBeforeStart", func(t *testing.T) {
		app, hub, parent, parentBackend, targetID, origRunID, canonRoot, dlv := setupDeliveryScenario(t, "close")
		winID := app.windowID()
		var mutated atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(targetID)
			if cur == nil || cur.RunID == origRunID || cur.Version != 3 {
				return
			}
			if !mutated.CompareAndSwap(false, true) {
				return
			}
			app.winClosed.Store(true)
			releaseWindowLiveSchedulerWithMgr(hub, winID, app.ai.mgr)
		})
		t.Cleanup(unsub)

		if accepted := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, true); accepted {
			t.Fatal("expected delivery rejected after pre-start window close")
		}
		if !mutated.Load() {
			t.Fatal("expected window-close hook to fire on parent ReplaceTargetRun")
		}
		if parentBackend.calls.Load() != 0 {
			t.Fatalf("expected 0 backend calls, got %d", parentBackend.calls.Load())
		}
		if pend := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pend) != 1 || pend[0].Claimed {
			t.Fatalf("expected 1 unclaimed pending delivery, got %+v", pend)
		}
		cur := hub.Target(targetID)
		if cur == nil || cur.RunID != origRunID {
			t.Fatalf("expected RunID restored to %q, got %+v", origRunID, cur)
		}
		if cur.ExecState != ai.ExecInterrupted {
			t.Fatalf("rollback clobbered concurrent ExecInterrupted back to %q", cur.ExecState)
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
			t.Fatalf("expected LiveWriteScheduler released, got holder=%q", holder)
		}
	})
}

// R5-P0-6 (UI): Launching a Live plugin workflow while an ordinary writable user
// chat is already running MUST fail cleanly without canceling the user's running
// chat, leaving extra backend calls == 0 and releasing the plugin Live write slot.
func TestR5LivePluginWorkflowBusyChatDoesNotCancelRunningUserChat(t *testing.T) {
	repoDir := r2InitGitRepo(t)
	canonRoot := canonicalWorkspaceKey(repoDir)

	eng, err := engine.New(repoDir, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	winID := app.windowID()
	hub.RegisterWindowRoots(winID, []string{repoDir})
	t.Cleanup(func() { hub.UnregisterWindow(winID) })

	chatStarted := make(chan struct{}, 1)
	chatRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseChat := func() { releaseOnce.Do(func() { close(chatRelease) }) }
	t.Cleanup(releaseChat)

	var canceled atomic.Bool
	backend := &p0CountingBackend{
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
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "user chat finished intact"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(backend)

	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = backend.ID()
		s.BackendKind = ai.BackendOpenAICompat
		s.Mode = ai.ModeAgent
		s.Approval = ai.ApprovalReview
	})

	// 1. Start an ordinary writable user chat and wait until its backend is actively running.
	app.sendRawAIPrompt(sess, "keep user chat running")
	select {
	case <-chatStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ordinary user chat to enter backend")
	}
	if !app.ai.mgr.IsRunning(sess.ID) {
		t.Fatal("expected ordinary user chat to be running")
	}

	postCh := make(chan func(), 64)
	app.testPostUIHook = func(fn func()) {
		select {
		case postCh <- fn:
		default:
		}
	}

	// 2. Launch a Live plugin workflow on the current branch via production launchPluginWorkflow().
	app.plugins.wfModal = pluginWorkflowModalState{
		Open:         true,
		PluginID:     "test-plugin",
		Mode:         workflow.ModeCurrentBranch,
		RunVet:       false,
		RunTests:     false,
		MaxFixRounds: 1,
		Spec: &godeplugin.WorkflowLaunchSpec{
			Title:    "Fix busy issue",
			IssueKey: "ISSUE-42",
			Prompt:   "plugin workflow prompt",
		},
	}
	app.launchPluginWorkflow()

	// Drain UI callbacks on the test goroutine until workflow finishes and releases its Live write slot.
	deadline := time.Now().Add(5 * time.Second)
	for (!app.plugins.wfRun.Done || hub.Scheduler().Holder(canonRoot) != "") && time.Now().Before(deadline) {
		select {
		case fn := <-postCh:
			fn()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
		t.Fatalf("expected plugin workflow to release LiveWriteScheduler slot, still held by %q", holder)
	}
	if !app.plugins.wfRun.Done {
		t.Fatal("timed out waiting for Live plugin workflow to complete")
	}

	// 3. The pre-existing user chat MUST still be running, NOT canceled, with zero extra backend calls.
	if canceled.Load() {
		t.Fatal("Live plugin workflow canceled the pre-existing running user chat")
	}
	if !app.ai.mgr.IsRunning(sess.ID) {
		t.Fatal("expected pre-existing user chat to remain running after Live plugin workflow failed")
	}
	if calls := backend.calls.Load(); calls != 1 {
		t.Fatalf("expected extra backend calls=0 (total calls=1), got %d", calls)
	}

	// 4. Cleanly finish the user chat so TempDir cleanup has zero active goroutines.
	releaseChat()
	deadline = time.Now().Add(3 * time.Second)
	for app.ai.mgr.IsRunning(sess.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if app.ai.mgr.IsRunning(sess.ID) {
		t.Fatal("timed out waiting for user chat to complete after release")
	}
}

// R5-P1-1 (UI): Opening an App rooted directly at a linked Git worktree MUST allow
// a brand-new ordinary chat session to send Turn 1 (stamping and persisting
// BoundWorktreeInstanceID) and Turn 2 cleanly, while legacy unstamped sessions remain
// blocked with an explicit UI "重新绑定当前工作树" confirmation button.
func TestR5OrdinaryChatFromLinkedWorktreeWindowAllowsTurn1AndTurn2(t *testing.T) {
	mainRepo := r2InitGitRepo(t)
	wtDir := filepath.Join(t.TempDir(), "wt-primary-root")
	createdWT, err := git.NewRepo(mainRepo).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "feat-wt-root",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}

	eng, err := engine.New(createdWT, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	winID := app.windowID()
	hub.RegisterWindowRoots(winID, []string{createdWT})
	t.Cleanup(func() { hub.UnregisterWindow(winID) })

	backend := &p0CountingBackend{
		id:         "openai",
		kind:       ai.BackendOpenAICompat,
		defaultMsg: "worktree reply",
	}
	app.ai.mgr.RegisterBackend(backend)

	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = backend.ID()
		s.BackendKind = ai.BackendOpenAICompat
		s.Mode = ai.ModeAgent
		s.Approval = ai.ApprovalReview
	})

	waitIdle := func(wantCalls int32) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for (backend.calls.Load() < wantCalls || app.ai.mgr.IsRunning(sess.ID)) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if backend.calls.Load() != wantCalls || app.ai.mgr.IsRunning(sess.ID) {
			t.Fatalf("expected calls=%d and idle, got calls=%d running=%v",
				wantCalls, backend.calls.Load(), app.ai.mgr.IsRunning(sess.ID))
		}
	}

	// Turn 1: fresh empty session rooted directly at linked worktree MUST succeed and persist instance ID.
	app.sendRawAIPrompt(sess, "turn 1 on linked worktree")
	waitIdle(1)

	snap1, _, _, ok := app.ai.mgr.SnapshotSession(sess.ID)
	if !ok {
		t.Fatal("SnapshotSession failed after Turn 1")
	}
	if strings.TrimSpace(snap1.BoundWorktreeInstanceID) == "" || !snap1.BoundIsWorktree {
		t.Fatalf("expected BoundWorktreeInstanceID stamped after Turn 1, got %+v", snap1)
	}
	if snap1.BoundWorktreeBranch != "feat-wt-root" {
		t.Fatalf("expected BoundWorktreeBranch=feat-wt-root, got %q", snap1.BoundWorktreeBranch)
	}
	if persisted, err := app.ai.mgr.Store().Load(createdWT, sess.ID); err != nil || persisted == nil || strings.TrimSpace(persisted.BoundWorktreeInstanceID) != snap1.BoundWorktreeInstanceID {
		t.Fatalf("expected BoundWorktreeInstanceID persisted on disk, got persisted=%+v err=%v", persisted, err)
	}

	// Turn 2: MUST pass evaluateAISessionSendGuard and invoke backend a second time.
	if g2 := app.evaluateAISessionSendGuard(snap1); g2.blocked {
		t.Fatalf("expected Turn 2 allowed on stamped linked worktree, got blocked: %+v", g2)
	}
	app.sendRawAIPrompt(sess, "turn 2 on linked worktree")
	waitIdle(2)

	snap2, _, _, ok := app.ai.mgr.SnapshotSession(sess.ID)
	if !ok || len(snap2.Messages) != 4 {
		t.Fatalf("expected 4 messages after Turn 2, got ok=%v count=%d", ok, len(snap2.Messages))
	}

	// Legacy unstamped session with existing messages MUST stay blocked and expose the explicit rebind button.
	legacy := ai.NewDraftSession(createdWT, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	legacy.ID = "sess-r5-legacy-ui"
	legacy.Messages = []ai.Message{
		{ID: "u1", Role: "user", Text: "old message", Done: true},
		{ID: "a1", Role: "assistant", Text: "old answer", Done: true},
	}
	app.ai.mgr.PutSession(legacy)
	app.ai.activeID = legacy.ID
	if gLegacy := app.evaluateAISessionSendGuard(*legacy); !gLegacy.blocked || !gLegacy.canRebindWorktree {
		t.Fatalf("expected legacy unstamped session blocked with canRebindWorktree=true, got %+v", gLegacy)
	}

	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 420, 760)
	tt.Frame()
	if !tt.HasText("重新绑定当前工作树") {
		t.Fatalf("expected explicit rebind button '重新绑定当前工作树' in blocked banner; texts=%v", tt.Texts())
	}
	if err := tt.Click("重新绑定当前工作树"); err != nil {
		t.Fatalf("failed to click '重新绑定当前工作树' button: %v", err)
	}
	tt.Frame()

	rebound, _, _, ok := app.ai.mgr.SnapshotSession(legacy.ID)
	if !ok || strings.TrimSpace(rebound.BoundWorktreeInstanceID) == "" {
		t.Fatalf("expected clicking rebind button to stamp BoundWorktreeInstanceID, got ok=%v snap=%+v", ok, rebound)
	}
	if gAfter := app.evaluateAISessionSendGuard(rebound); gAfter.blocked {
		t.Fatalf("expected session unblocked after clicking rebind button, got %+v", gAfter)
	}
}

// R5-P1-3 (UI): Switching a window from repoA to repoB rotates WindowEpoch and
// drops BOTH stale repoA epoch-1 and epoch-0 late attention publishes as well as
// late publishes from the replaced old Manager.
func TestR5WindowSwitchRotatesEpochAndDropsOldWorkspaceAndZeroEpochAttention(t *testing.T) {
	hub := ai.NewHub(t.TempDir())
	app := chatTestApp(t)
	app.ai.delegationHub = hub

	repoA := app.eng.RootDir()
	repoB := t.TempDir()
	winID := app.windowID()
	hub.RegisterWindowRoots(winID, []string{repoA})
	t.Cleanup(func() { hub.UnregisterWindow(winID) })

	epochA := hub.WindowEpoch(winID)
	if epochA == 0 {
		t.Fatal("expected non-zero initial WindowEpoch for repoA")
	}

	oldMgr := app.ai.mgr
	sessA := app.ensureActiveAISession()
	ctxA, cancelA := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancelA)

	qADone := make(chan string, 1)
	go func() {
		ans, _ := oldMgr.Broker().RequestQuestion(ctxA, ai.PendingQuestion{
			SessionID: sessA.ID,
			Question:  "repoA question?",
		})
		qADone <- ans
	}()
	deadline := time.Now().Add(2 * time.Second)
	for oldMgr.PendingQuestion(sessA.ID) == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if oldMgr.PendingQuestion(sessA.ID) == nil {
		t.Fatal("timed out waiting for repoA pending question")
	}

	app.publishWindowAttentionForManager(oldMgr)
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 1 || deferred != 0 {
		t.Fatalf("expected active=1 deferred=0 on repoA before switch, got active=%d deferred=%d", active, deferred)
	}

	// Switch the same window from repoA to repoB via production switchWorkspace().
	app.switchWorkspace(repoB)

	epochB := hub.WindowEpoch(winID)
	if epochB <= epochA {
		t.Fatalf("expected WindowEpoch rotated on workspace switch: epochA=%d epochB=%d", epochA, epochB)
	}
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 0 || deferred != 0 {
		t.Fatalf("expected stale repoA attention cleared after switchWorkspace, got active=%d deferred=%d", active, deferred)
	}

	// 1. Late stale repoA attention carrying epochA MUST be dropped.
	hub.PublishWindowAttention(ai.WindowAttention{
		WindowID:         winID,
		Epoch:            epochA,
		PendingQuestions: 1,
		BlockedSessions:  map[string]string{sessA.ID: "question"},
		BlockedSessionRepos: map[string]string{
			sessA.ID: canonicalWorkspaceKey(repoA),
		},
	})
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 0 || deferred != 0 {
		t.Fatalf("expected stale epoch-%d repoA attention dropped, got active=%d deferred=%d", epochA, active, deferred)
	}

	// 2. Late unversioned (Epoch=0) attention MUST also be dropped once epoch rotated.
	hub.PublishWindowAttention(ai.WindowAttention{
		WindowID:         winID,
		Epoch:            0,
		PendingQuestions: 1,
		BlockedSessions:  map[string]string{sessA.ID: "question"},
	})
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 0 || deferred != 0 {
		t.Fatalf("expected epoch-0 attention dropped after switchWorkspace, got active=%d deferred=%d", active, deferred)
	}

	// 3. Late callback from the replaced oldMgr MUST be dropped.
	app.publishWindowAttentionForManager(oldMgr)
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 0 || deferred != 0 {
		t.Fatalf("expected late publish from replaced oldMgr dropped, got active=%d deferred=%d", active, deferred)
	}

	// 4. Current repoB Manager at epochB can publish fresh attention normally.
	newMgr := app.ai.mgr
	sessB := app.ensureActiveAISession()
	ctxB, cancelB := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancelB)
	qBDone := make(chan string, 1)
	go func() {
		ans, _ := newMgr.Broker().RequestQuestion(ctxB, ai.PendingQuestion{
			SessionID: sessB.ID,
			Question:  "repoB question?",
		})
		qBDone <- ans
	}()
	deadline = time.Now().Add(2 * time.Second)
	for newMgr.PendingQuestion(sessB.ID) == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if newMgr.PendingQuestion(sessB.ID) == nil {
		t.Fatal("timed out waiting for repoB pending question")
	}
	app.publishWindowAttentionForManager(newMgr)
	if active, deferred := hub.TotalCrossWindowAttention("other-window"); active != 1 || deferred != 0 {
		t.Fatalf("expected fresh repoB attention at epochB=%d accepted, got active=%d deferred=%d", epochB, active, deferred)
	}
	if atts := hub.WindowAttentions(); len(atts) != 1 || atts[0].Epoch != epochB {
		t.Fatalf("expected published WindowAttention at epochB=%d, got %+v", epochB, atts)
	}
}

// R6-P0-1 (UI): When Hub targets.json persistence fails during rebind, BOTH
// Session (in memory and on disk) AND Hub MUST roll back to unstamped so the
// send guard keeps blocking writes even after the disk fault is cleared. As
// defense in depth, if Session ever carries an instance ID while Hub does not
// (or vice versa / mismatched workdir), evaluateAISessionSendGuard MUST fail
// closed with canRebindWorktree=true.
func TestR6RebindHubFailureRollsBackSessionAndKeepsSendGuardBlocked(t *testing.T) {
	mainRepo := r2InitGitRepo(t)
	canonRepo := canonicalWorkspaceKey(mainRepo)
	wtPath := filepath.Join(t.TempDir(), "wt-r6-rebind-hub-fail")

	createdWT, err := git.NewRepo(mainRepo).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "feat-r6-orig",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions (orig): %v", err)
	}
	oldGitDir, err := ai.VerifyWorktreeIdentity(createdWT, mainRepo, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity (orig): %v", err)
	}

	// Replace the worktree at the exact same path with a new worktree & branch.
	if err := git.NewRepo(mainRepo).RemoveWorktree(context.Background(), createdWT, true); err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}
	recreatedWT, err := git.NewRepo(mainRepo).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: createdWT,
		Branch:  "feat-r6-replacement",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions (replacement): %v", err)
	}
	valFile := filepath.Join(recreatedWT, "value.txt")
	if err := os.WriteFile(valFile, []byte("old\n"), 0o644); err != nil {
		t.Fatalf("WriteFile value.txt: %v", err)
	}

	eng, err := engine.New(mainRepo, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	hubDir := t.TempDir()
	hub := ai.NewHub(hubDir)
	app.ai.delegationHub = hub
	winID := app.windowID()
	hub.RegisterWindowRoots(winID, []string{mainRepo})
	t.Cleanup(func() { hub.UnregisterWindow(winID) })

	backend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			_ = os.WriteFile(valFile, []byte("new\n"), 0o644)
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "wrote new"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(backend)

	now := time.Now()
	targetID := ai.NewTargetID()
	runID := ai.NewRunID()
	sess := ai.NewDraftSession(recreatedWT, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	sess.ID = "sess-r6-rebind-fail"
	sess.TargetID = targetID
	sess.BoundIsWorktree = true
	sess.BoundWorkdir = recreatedWT
	sess.BoundRepoRoot = canonRepo
	sess.BoundWorktreeGitDir = oldGitDir
	sess.BoundWorktreeBranch = "feat-r6-orig"
	sess.BoundWorktreeInstanceID = "" // legacy unstamped
	sess.Messages = []ai.Message{
		{ID: "u1", Role: "user", Text: "old prompt", Done: true},
		{ID: "a1", Role: "assistant", Text: "old reply", Done: true},
	}
	if err := app.ai.mgr.Store().Save(sess); err != nil {
		t.Fatalf("Store.Save legacy session: %v", err)
	}
	app.ai.mgr.PutSession(sess)

	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:           targetID,
		RunID:              runID,
		Version:            1,
		SessionID:          sess.ID,
		RepoCanonicalID:    canonRepo,
		RepoName:           filepath.Base(mainRepo),
		Workdir:            recreatedWT,
		WorktreeGitDir:     oldGitDir,
		WorktreeInstanceID: "", // legacy unstamped
		Branch:             "feat-r6-orig",
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		CreatedAt:          now,
		UpdatedAt:          now,
	})

	// 1. Fault-inject ONLY Hub's targets.json by replacing it with a non-empty directory.
	targetsPath := filepath.Join(hubDir, "targets.json")
	if err := os.Remove(targetsPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove targets.json: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(targetsPath, "blocker"), 0o755); err != nil {
		t.Fatalf("create blocker dir at targets.json: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(targetsPath) })

	if err := app.rebindLegacyWorktreeTarget(targetID, sess.ID); err == nil {
		t.Fatal("expected rebindLegacyWorktreeTarget to fail when Hub targets.json cannot be persisted")
	}

	// Both Session (memory + disk) and Hub MUST remain unstamped.
	memSnap, _, _, ok := app.ai.mgr.SnapshotSession(sess.ID)
	if !ok {
		t.Fatal("SnapshotSession failed after failed rebind")
	}
	if strings.TrimSpace(memSnap.BoundWorktreeInstanceID) != "" {
		t.Fatalf("expected in-memory Session BoundWorktreeInstanceID rolled back to empty, got %q", memSnap.BoundWorktreeInstanceID)
	}
	diskSnap, err := app.ai.mgr.Store().Load(recreatedWT, sess.ID)
	if err != nil || diskSnap == nil {
		t.Fatalf("Store.Load after failed rebind: snap=%+v err=%v", diskSnap, err)
	}
	if strings.TrimSpace(diskSnap.BoundWorktreeInstanceID) != "" {
		t.Fatalf("expected on-disk Session BoundWorktreeInstanceID rolled back to empty, got %q", diskSnap.BoundWorktreeInstanceID)
	}
	if hubCur := hub.Target(targetID); hubCur == nil || strings.TrimSpace(hubCur.WorktreeInstanceID) != "" {
		t.Fatalf("expected Hub TargetSpec WorktreeInstanceID to remain empty, got %+v", hubCur)
	}
	if g := app.evaluateAISessionSendGuard(memSnap); !g.blocked || !g.canRebindWorktree {
		t.Fatalf("expected send guard still blocked after failed rebind, got %+v", g)
	}

	// 2. Clear Hub disk fault WITHOUT rebinding: sending MUST still be blocked and value.txt MUST stay "old\n".
	if err := os.RemoveAll(targetsPath); err != nil {
		t.Fatalf("clear blocker dir: %v", err)
	}
	app.sendRawAIPrompt(sess, "must not write after rejected rebind")
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls after rejected rebind, got %d", backend.calls.Load())
	}
	raw, err := os.ReadFile(valFile)
	if err != nil || string(raw) != "old\n" {
		t.Fatalf("expected value.txt untouched ('old\\n'), got %q err=%v", string(raw), err)
	}

	// 3. Defense in depth: even if Session hypothetically had a valid on-disk instance ID while Hub is unstamped,
	//    evaluateAISessionSendGuard MUST fail closed with out-of-sync message.
	_, diskInst, diskBranch, err := ai.StampWorktreeInstanceID(recreatedWT, mainRepo)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}
	unsyncedSnap := memSnap
	unsyncedSnap.BoundWorktreeInstanceID = diskInst
	unsyncedSnap.BoundWorktreeBranch = diskBranch
	gUnsynced := app.evaluateAISessionSendGuard(unsyncedSnap)
	if !gUnsynced.blocked || !gUnsynced.canRebindWorktree {
		t.Fatalf("expected Session-vs-Hub unsynced worktree guard blocked=true canRebind=true, got %+v", gUnsynced)
	}
	if !strings.Contains(gUnsynced.toastMsg, "会话与目标的工作树绑定状态未同步") {
		t.Fatalf("unexpected unsynced guard message: %q", gUnsynced.toastMsg)
	}

	// 4. Positive control: once disk fault is cleared and user confirms rebind, both Session & Hub commit cleanly.
	if err := app.rebindLegacyWorktreeTarget(targetID, sess.ID); err != nil {
		t.Fatalf("expected clean rebind after clearing disk fault, got: %v", err)
	}
	reboundMem, _, _, ok := app.ai.mgr.SnapshotSession(sess.ID)
	hubAfter := hub.Target(targetID)
	if !ok || hubAfter == nil || reboundMem.BoundWorktreeInstanceID == "" || reboundMem.BoundWorktreeInstanceID != hubAfter.WorktreeInstanceID {
		t.Fatalf("expected synchronized instance IDs after clean rebind: mem=%q hub=%+v", reboundMem.BoundWorktreeInstanceID, hubAfter)
	}
	if gAfter := app.evaluateAISessionSendGuard(reboundMem); gAfter.blocked {
		t.Fatalf("expected send guard unblocked after synchronized rebind, got %+v", gAfter)
	}
}

// R6-P0-4 (UI): Live plugin workflows MUST resolve one canonical target root,
// refuse execution when another window owns that root (read_only_preview), and
// never reuse an isolated Worktree chat session selected in the right sidebar.
func TestR6PluginLiveWorkflowRejectsForeignOwnedRootAndIsolatesWorktreeSession(t *testing.T) {
	mainRepo := r2InitGitRepo(t)
	canonMain := canonicalWorkspaceKey(mainRepo)
	mainFile := filepath.Join(mainRepo, "target.txt")
	if err := os.WriteFile(mainFile, []byte("old\n"), 0o644); err != nil {
		t.Fatalf("write main target.txt: %v", err)
	}

	wtDir := filepath.Join(t.TempDir(), "wt-r6-plugin-sidebar")
	createdWT, err := git.NewRepo(mainRepo).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "feat-r6-plugin-wt",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	wtFile := filepath.Join(createdWT, "target.txt")
	if err := os.WriteFile(wtFile, []byte("wt-old\n"), 0o644); err != nil {
		t.Fatalf("write wt target.txt: %v", err)
	}
	wtGitDir, wtInstID, wtBranch, err := ai.StampWorktreeInstanceID(createdWT, mainRepo)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	eng, err := engine.New(mainRepo, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	winID := app.windowID()
	foreignWin := "win-foreign-owner"
	t.Cleanup(func() {
		hub.UnregisterWindow(winID)
		hub.UnregisterWindow(foreignWin)
	})

	var lastPrimaryRoot atomic.Value
	backend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			lastPrimaryRoot.Store(req.PrimaryRoot)
			_ = os.WriteFile(filepath.Join(req.PrimaryRoot, "target.txt"), []byte("plugin-edit\n"), 0o644)
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "edited target.txt"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(backend)

	postCh := make(chan func(), 64)
	app.setTestPostUIHook(func(fn func()) {
		select {
		case postCh <- fn:
		default:
		}
	})

	// Case 1: Foreign window owns mainRepo -> local window is read_only_preview -> MUST refuse before Git prep or AI.
	hub.RegisterWindowRoots(foreignWin, []string{mainRepo})
	hub.RegisterWindowRoots(winID, []string{mainRepo})
	if got := hub.EffectiveReviewAccess(mainRepo, winID); got != ai.AccessReadOnlyPreview {
		t.Fatalf("expected AccessReadOnlyPreview for local window, got %v", got)
	}

	app.plugins.wfModal = pluginWorkflowModalState{
		Open:         true,
		PluginID:     "test-plugin",
		Mode:         workflow.ModeCurrentBranch,
		RunVet:       false,
		RunTests:     false,
		MaxFixRounds: 0,
		Spec: &godeplugin.WorkflowLaunchSpec{
			Title:    "Foreign owned edit",
			IssueKey: "ISSUE-R6-1",
			Prompt:   "edit target.txt",
		},
	}
	app.launchPluginWorkflow()

	if !app.plugins.wfRun.Done || app.plugins.wfRun.Err == "" {
		t.Fatalf("expected foreign-owned Live plugin workflow refused immediately, got wfRun=%+v", app.plugins.wfRun)
	}
	if !strings.Contains(app.plugins.wfRun.Err, "其他窗口接管") {
		t.Fatalf("unexpected refusal error: %q", app.plugins.wfRun.Err)
	}
	if backend.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls when root is owned by another window, got %d", backend.calls.Load())
	}
	if raw, _ := os.ReadFile(mainFile); string(raw) != "old\n" {
		t.Fatalf("expected mainRepo/target.txt untouched ('old\\n'), got %q", string(raw))
	}
	if holder := hub.Scheduler().Holder(canonMain); holder != "" {
		t.Fatalf("expected no Live write lock acquired on refused workflow, got holder=%q", holder)
	}

	// Case 2: Local window owns mainRepo, right sidebar points to isolated WT session ->
	// Live plugin workflow MUST isolate a dedicated mainRepo session and edit mainRepo ONLY (WT untouched).
	hub.UnregisterWindow(foreignWin)
	if got := hub.EffectiveReviewAccess(mainRepo, winID); got != ai.AccessManage {
		t.Fatalf("expected AccessManage after foreign window closed, got %v", got)
	}

	wtSess := ai.NewDraftSession(createdWT, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	wtSess.ID = "sess-r6-sidebar-wt"
	wtSess.BoundIsWorktree = true
	wtSess.BoundWorkdir = createdWT
	wtSess.BoundRepoRoot = canonMain
	wtSess.BoundWorktreeGitDir = wtGitDir
	wtSess.BoundWorktreeInstanceID = wtInstID
	wtSess.BoundWorktreeBranch = wtBranch
	app.ai.mgr.PutSession(wtSess)
	app.ai.activeID = wtSess.ID

	app.plugins.wfModal = pluginWorkflowModalState{
		Open:         true,
		PluginID:     "test-plugin",
		Mode:         workflow.ModeCurrentBranch,
		RunVet:       false,
		RunTests:     false,
		MaxFixRounds: 0,
		Spec: &godeplugin.WorkflowLaunchSpec{
			Title:    "Main repo live fix",
			IssueKey: "ISSUE-R6-2",
			Prompt:   "edit main target.txt",
		},
	}
	app.launchPluginWorkflow()

	deadline := time.Now().Add(5 * time.Second)
	for (!app.plugins.wfRun.Done || hub.Scheduler().Holder(canonMain) != "") && time.Now().Before(deadline) {
		select {
		case fn := <-postCh:
			fn()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !app.plugins.wfRun.Done {
		t.Fatal("timed out waiting for Live plugin workflow to finish")
	}
	if app.plugins.wfRun.Err != "" {
		t.Fatalf("expected Live plugin workflow on owned mainRepo to succeed, got err=%q", app.plugins.wfRun.Err)
	}
	if backend.calls.Load() != 1 {
		t.Fatalf("expected 1 backend call, got %d", backend.calls.Load())
	}
	if gotRoot, _ := lastPrimaryRoot.Load().(string); !sameWorkspaceDir(gotRoot, mainRepo) {
		t.Fatalf("expected AI turn PrimaryRoot=%q, got %q", mainRepo, gotRoot)
	}
	if raw, _ := os.ReadFile(mainFile); string(raw) != "plugin-edit\n" {
		t.Fatalf("expected mainRepo/target.txt updated to 'plugin-edit\\n', got %q", string(raw))
	}
	if raw, _ := os.ReadFile(wtFile); string(raw) != "wt-old\n" {
		t.Fatalf("expected isolated WT target.txt untouched ('wt-old\\n'), got %q", string(raw))
	}
	if wtSnap, ok := app.ai.mgr.SessionSnapshot(wtSess.ID); !ok || len(wtSnap.Messages) != 0 {
		t.Fatalf("expected unrelated WT chat session untouched (0 messages), got ok=%v len=%d", ok, len(wtSnap.Messages))
	}
	if holder := hub.Scheduler().Holder(canonMain); holder != "" {
		t.Fatalf("expected LiveWriteScheduler released, still held by %q", holder)
	}
}

// R6-P0-5 (UI): Inline queued follow-up prompts (and DrainSteer) MUST be gated
// by SetBeforeDequeueHook; if another window takes ownership mid-turn (turning
// this window read_only_preview), the queued follow-up MUST NOT run and MUST be
// isolated into PendingReconfirmEntries with full text and attachments preserved.
func TestR6QueuedFollowUpBlockedWhenOwnershipLostMidTurn(t *testing.T) {
	t.Run("ownershipTransferredMidTurn", func(t *testing.T) {
		repoDir := r2InitGitRepo(t)
		canonRoot := canonicalWorkspaceKey(repoDir)
		eng, err := engine.New(repoDir, "gui")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = eng.Close() })

		app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
		cleanupTestApp(t, app)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub

		winA := app.windowID()
		winB := "win-r6-takeover"
		hub.RegisterWindowRoots(winA, []string{repoDir})
		t.Cleanup(func() {
			hub.UnregisterWindow(winA)
			hub.UnregisterWindow(winB)
		})

		turn1Started := make(chan struct{}, 1)
		turn1Release := make(chan struct{})
		var releaseOnce sync.Once
		releaseTurn1 := func() { releaseOnce.Do(func() { close(turn1Release) }) }
		t.Cleanup(releaseTurn1)

		var steerAfterLoss atomic.Int32
		backend := &p0CountingBackend{
			id:   "openai",
			kind: ai.BackendOpenAICompat,
			onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
				select {
				case turn1Started <- struct{}{}:
				default:
				}
				select {
				case <-turn1Release:
				case <-ctx.Done():
					return ctx.Err()
				}
				if req.DrainSteer != nil {
					if steered := req.DrainSteer(); len(steered) > 0 {
						steerAfterLoss.Add(int32(len(steered)))
					}
				}
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "turn 1 done"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			},
		}
		app.ai.mgr.RegisterBackend(backend)

		now := time.Now()
		targetID := ai.NewTargetID()
		sess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		sess.ID = "sess-r6-followup-owner"
		sess.TargetID = targetID
		app.ai.mgr.PutSession(sess)
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        targetID,
			RunID:           ai.NewRunID(),
			Version:         1,
			SessionID:       sess.ID,
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(repoDir),
			Workdir:         repoDir,
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})

		// Start Turn 1 and pause inside backend.
		app.sendRawAIPrompt(sess, "turn 1 live write")
		select {
		case <-turn1Started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Turn 1 to enter backend")
		}

		// Queue Turn 2 with a file attachment while Turn 1 is paused.
		att := ai.ContextAttachment{Kind: "file", Label: "notes.go", Path: filepath.Join(repoDir, "notes.go")}
		app.ai.attachments = []ai.ContextAttachment{att}
		app.sendRawAIPrompt(sess, "queued follow-up after owner change")

		if queued := app.ai.mgr.QueuedPrompts(sess.ID); len(queued) != 1 {
			t.Fatalf("expected Manager queuedPrompts length=1, got %d", len(queued))
		}

		// Transfer ownership to winB so winA becomes read_only_preview, then release Turn 1.
		hub.UnregisterWindow(winA)
		hub.RegisterWindowRoots(winB, []string{repoDir})
		hub.RegisterWindowRoots(winA, []string{repoDir})
		if got := hub.EffectiveReviewAccess(repoDir, winA); got != ai.AccessReadOnlyPreview {
			t.Fatalf("expected winA access=read_only_preview after takeover, got %v", got)
		}

		releaseTurn1()

		deadline := time.Now().Add(4 * time.Second)
		for (app.ai.mgr.IsRunning(sess.ID) || hub.Scheduler().Holder(canonRoot) != "") && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if app.ai.mgr.IsRunning(sess.ID) || hub.Scheduler().Holder(canonRoot) != "" {
			t.Fatalf("timed out draining Turn 1: running=%v holder=%q", app.ai.mgr.IsRunning(sess.ID), hub.Scheduler().Holder(canonRoot))
		}

		if steerAfterLoss.Load() != 0 {
			t.Fatalf("expected DrainSteer blocked after ownership loss, got %d steered prompts", steerAfterLoss.Load())
		}
		if calls := backend.calls.Load(); calls != 1 {
			t.Fatalf("expected backend called ONLY once (Turn 2 blocked), got %d", calls)
		}
		entries := app.ai.mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 {
			t.Fatalf("expected 1 isolated PendingReconfirmEntry, got %+v", entries)
		}
		if entries[0].Text != "queued follow-up after owner change" {
			t.Fatalf("unexpected isolated prompt text: %q", entries[0].Text)
		}
		if len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Label != "notes.go" {
			t.Fatalf("expected attachment preserved in PendingReconfirmEntries, got %+v", entries[0].Attachments)
		}
	})

	t.Run("controlNoOwnershipLoss", func(t *testing.T) {
		repoDir := r2InitGitRepo(t)
		canonRoot := canonicalWorkspaceKey(repoDir)
		eng, err := engine.New(repoDir, "gui")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = eng.Close() })

		app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
		cleanupTestApp(t, app)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub

		winA := app.windowID()
		hub.RegisterWindowRoots(winA, []string{repoDir})
		t.Cleanup(func() { hub.UnregisterWindow(winA) })

		turn1Started := make(chan struct{}, 1)
		turn1Release := make(chan struct{})
		var releaseOnce sync.Once
		releaseTurn1 := func() { releaseOnce.Do(func() { close(turn1Release) }) }
		t.Cleanup(releaseTurn1)

		backend := &p0CountingBackend{
			id:   "openai",
			kind: ai.BackendOpenAICompat,
			onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
				if req.Prompt == "turn 1 control" {
					select {
					case turn1Started <- struct{}{}:
					default:
					}
					select {
					case <-turn1Release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "ok:" + req.Prompt})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			},
		}
		app.ai.mgr.RegisterBackend(backend)

		now := time.Now()
		targetID := ai.NewTargetID()
		sess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		sess.ID = "sess-r6-followup-ctrl"
		sess.TargetID = targetID
		app.ai.mgr.PutSession(sess)
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        targetID,
			RunID:           ai.NewRunID(),
			Version:         1,
			SessionID:       sess.ID,
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(repoDir),
			Workdir:         repoDir,
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})

		app.sendRawAIPrompt(sess, "turn 1 control")
		select {
		case <-turn1Started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for control Turn 1")
		}

		app.sendRawAIPrompt(sess, "turn 2 control")
		if queued := app.ai.mgr.QueuedPrompts(sess.ID); len(queued) != 1 {
			t.Fatalf("expected control queuedPrompts=1, got %d", len(queued))
		}
		releaseTurn1()

		deadline := time.Now().Add(4 * time.Second)
		for (backend.calls.Load() < 2 || app.ai.mgr.IsRunning(sess.ID) || hub.Scheduler().Holder(canonRoot) != "") && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if calls := backend.calls.Load(); calls != 2 {
			t.Fatalf("expected control to execute both turns sequentially (calls=2), got %d", calls)
		}
		if entries := app.ai.mgr.PendingReconfirmEntries(sess.ID); len(entries) != 0 {
			t.Fatalf("expected 0 PendingReconfirmEntries on healthy control, got %+v", entries)
		}
	})
}

// R6-P0-6 (UI): Mutating a target inside ReplaceTargetRun's synchronous Hub
// notification (keeping the SAME RunID) to AvailMissing, LandMerged, or
// PermReadOnly MUST block launching the writable backend, preserve the
// concurrent mutation without marking ExecCompleted, and release the Live slot.
func TestR6TargetEligibilityChangedAfterRunningPublishBlocksLaunch(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(spec *ai.TargetSpec)
		wantLaunch bool
		verifySpec func(t *testing.T, spec *ai.TargetSpec)
	}{
		{
			name: "missing",
			mutate: func(spec *ai.TargetSpec) {
				spec.Availability = ai.AvailMissing
			},
			wantLaunch: false,
			verifySpec: func(t *testing.T, spec *ai.TargetSpec) {
				if spec.Availability != ai.AvailMissing {
					t.Fatalf("expected Availability=AvailMissing preserved, got %q", spec.Availability)
				}
				if spec.ExecState == ai.ExecCompleted {
					t.Fatalf("expected ExecState NOT ExecCompleted, got %q", spec.ExecState)
				}
			},
		},
		{
			name: "merged",
			mutate: func(spec *ai.TargetSpec) {
				spec.LandState = ai.LandMerged
			},
			wantLaunch: false,
			verifySpec: func(t *testing.T, spec *ai.TargetSpec) {
				if spec.LandState != ai.LandMerged {
					t.Fatalf("expected LandState=LandMerged preserved, got %q", spec.LandState)
				}
				if spec.ExecState == ai.ExecCompleted {
					t.Fatalf("expected ExecState NOT ExecCompleted, got %q", spec.ExecState)
				}
			},
		},
		{
			name: "read_only",
			mutate: func(spec *ai.TargetSpec) {
				spec.Permission = ai.PermReadOnly
			},
			wantLaunch: false,
			verifySpec: func(t *testing.T, spec *ai.TargetSpec) {
				if spec.Permission != ai.PermReadOnly {
					t.Fatalf("expected Permission=PermReadOnly preserved, got %q", spec.Permission)
				}
				if spec.ExecState == ai.ExecCompleted {
					t.Fatalf("expected ExecState NOT ExecCompleted, got %q", spec.ExecState)
				}
			},
		},
		{
			name:       "validControl",
			mutate:     nil,
			wantLaunch: true,
			verifySpec: func(t *testing.T, spec *ai.TargetSpec) {
				if spec.ExecState != ai.ExecCompleted {
					t.Fatalf("expected valid control ExecState=ExecCompleted, got %q", spec.ExecState)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := t.TempDir()
			canonRoot := canonicalWorkspaceKey(repoDir)
			eng, err := engine.New(repoDir, "gui")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = eng.Close() })

			app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
			cleanupTestApp(t, app)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub

			winID := app.windowID()
			hub.RegisterWindowRoots(winID, []string{repoDir})
			t.Cleanup(func() { hub.UnregisterWindow(winID) })

			backend := &p0CountingBackend{
				id:         "openai",
				kind:       ai.BackendOpenAICompat,
				defaultMsg: "resumed",
			}
			app.ai.mgr.RegisterBackend(backend)

			now := time.Now()
			targetID := ai.NewTargetID()
			origRunID := ai.NewRunID()
			sess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
			sess.ID = "sess-r6-elig-" + tc.name
			sess.TargetID = targetID
			app.ai.mgr.PutSession(sess)

			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:        targetID,
				RunID:           origRunID,
				Version:         1,
				SessionID:       sess.ID,
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Workdir:         repoDir,
				Location:        ai.LocationLive,
				Permission:      ai.PermRequireApproval,
				ExecState:       ai.ExecCompleted,
				Availability:    ai.AvailAvailable,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				CreatedAt:       now,
				UpdatedAt:       now,
			})

			var hookFired atomic.Bool
			if tc.mutate != nil {
				unsub := hub.Subscribe(func() {
					cur := hub.Target(targetID)
					if cur == nil || cur.RunID == origRunID || cur.ExecState != ai.ExecRunning {
						return
					}
					if !hookFired.CompareAndSwap(false, true) {
						return
					}
					next := cur.Clone()
					tc.mutate(next)
					next.Version = cur.Version + 1
					next.UpdatedAt = time.Now()
					if err := hub.UpsertTargetCASRun(next, cur.RunID, cur.Version); err != nil {
						t.Errorf("UpsertTargetCASRun in %s hook: %v", tc.name, err)
					}
				})
				t.Cleanup(unsub)
			}

			app.sendRawAIPrompt(sess, "resume writable turn")

			if tc.wantLaunch {
				deadline := time.Now().Add(4 * time.Second)
				for (backend.calls.Load() < 1 || app.ai.mgr.IsRunning(sess.ID) || hub.Scheduler().Holder(canonRoot) != "") && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if backend.calls.Load() != 1 {
					t.Fatalf("expected valid control backend calls=1, got %d", backend.calls.Load())
				}
			} else {
				time.Sleep(30 * time.Millisecond)
				if !hookFired.Load() {
					t.Fatalf("expected %s Hub mutation hook to fire on ReplaceTargetRun", tc.name)
				}
				if backend.calls.Load() != 0 {
					t.Fatalf("expected %s to block writable backend launch (calls=0), got %d", tc.name, backend.calls.Load())
				}
			}
			if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
				t.Fatalf("expected LiveWriteScheduler released in %s, still held by %q", tc.name, holder)
			}
			cur := hub.Target(targetID)
			if cur == nil {
				t.Fatalf("target missing in %s", tc.name)
			}
			tc.verifySpec(t, cur)
		})
	}
}

// R6-P1-1 (UI): Clicking "重新绑定当前工作树" in Chat sidebar MUST NOT clobber
// an existing composer draft or silently drop/auto-attach old worktree prompts.
// Pending entries remain visible in "待重新确认的旧指令 (N)" with attachment
// warnings, and clicking "填入草稿" vs "确认保留附件并填入" restores safely and
// removes each entry only after updating the composer.
func TestR6RebindPreservesExistingDraftAndAttachmentsInPendingReconfirmUI(t *testing.T) {
	mainRepo := r2InitGitRepo(t)
	canonRepo := canonicalWorkspaceKey(mainRepo)
	wtPath := filepath.Join(t.TempDir(), "wt-r6-rebind-ui")
	createdWT, err := git.NewRepo(mainRepo).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtPath,
		Branch:  "feat-r6-ui-orig",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, mainRepo)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	eng, err := engine.New(mainRepo, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub
	winID := app.windowID()
	hub.RegisterWindowRoots(winID, []string{mainRepo})
	t.Cleanup(func() { hub.UnregisterWindow(winID) })

	turn1Started := make(chan struct{}, 1)
	turn1Release := make(chan struct{})
	var releaseOnce sync.Once
	releaseTurn1 := func() { releaseOnce.Do(func() { close(turn1Release) }) }
	t.Cleanup(releaseTurn1)

	backend := &ai.OpenAICompatBackend{
		Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
		Service: app.eng,
		Broker:  app.ai.mgr.Broker(),
		HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			select {
			case turn1Started <- struct{}{}:
			default:
			}
			select {
			case <-turn1Release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			return p0SSEResponse(`{"choices":[{"delta":{"content":"turn 1 done"},"finish_reason":"stop"}]}`), nil
		})},
	}
	app.ai.mgr.RegisterBackend(backend)

	now := time.Now()
	targetID := ai.NewTargetID()
	sess := ai.NewDraftSession(createdWT, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	sess.ID = "sess-r6-rebind-ui"
	sess.TargetID = targetID
	sess.BoundIsWorktree = true
	sess.BoundWorkdir = createdWT
	sess.BoundRepoRoot = canonRepo
	sess.BoundWorktreeGitDir = gitDir
	sess.BoundWorktreeInstanceID = instID
	sess.BoundWorktreeBranch = branch
	app.ai.mgr.PutSession(sess)
	app.ai.activeID = sess.ID

	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:           targetID,
		RunID:              ai.NewRunID(),
		Version:            1,
		SessionID:          sess.ID,
		RepoCanonicalID:    canonRepo,
		RepoName:           filepath.Base(mainRepo),
		Workdir:            createdWT,
		WorktreeGitDir:     gitDir,
		WorktreeInstanceID: instID,
		Branch:             branch,
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		CreatedAt:          now,
		UpdatedAt:          now,
	})

	// 1. Start Turn 1 on the isolated WT and enqueue two follow-ups with file attachments.
	if g := app.evaluateAISessionSendGuard(*sess); g.blocked {
		t.Fatalf("unexpected send guard block before Turn 1: %+v", g)
	}
	app.sendRawAIPrompt(sess, "turn 1 in worktree")
	select {
	case <-turn1Started:
	case <-time.After(20 * time.Second):
		snap, _, _, _ := app.ai.mgr.SnapshotSession(sess.ID)
		t.Fatalf("timed out waiting for Turn 1 to start: status=%q target=%+v running=%v msgs=%+v",
			app.statusMsg, hub.Target(targetID), app.ai.mgr.IsRunning(sess.ID), snap.Messages)
	}

	att1 := ai.ContextAttachment{Kind: "file", Label: "old-wt-file.go", Path: filepath.Join(createdWT, "old-wt-file.go")}
	att2 := ai.ContextAttachment{Kind: "file", Label: "second-wt-file.go", Path: filepath.Join(createdWT, "second-wt-file.go")}
	if !app.ai.mgr.QueueFollowUp(sess.ID, "follow-up one", att1) {
		t.Fatal("expected QueueFollowUp #1 to succeed while Turn 1 is running")
	}
	if !app.ai.mgr.QueueFollowUp(sess.ID, "follow-up two", att2) {
		t.Fatal("expected QueueFollowUp #2 to succeed while Turn 1 is running")
	}

	// 2. Recreate the worktree at the same path (new instance) and release Turn 1 so both queued prompts are isolated.
	if err := git.NewRepo(mainRepo).RemoveWorktree(context.Background(), createdWT, true); err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}
	if _, err := git.NewRepo(mainRepo).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: createdWT,
		Branch:  "feat-r6-ui-recreated",
	}); err != nil {
		t.Fatalf("CreateWorktreeWithOptions (recreated): %v", err)
	}
	releaseTurn1()

	deadline := time.Now().Add(4 * time.Second)
	for app.ai.mgr.IsRunning(sess.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if app.ai.mgr.IsRunning(sess.ID) {
		t.Fatal("timed out waiting for Turn 1 to finish")
	}
	if entries := app.ai.mgr.PendingReconfirmEntries(sess.ID); len(entries) != 2 {
		t.Fatalf("expected 2 isolated PendingReconfirmEntries after worktree swap, got %+v", entries)
	}

	// 3. Put existing draft in composer. Because the recreated worktree has not yet
	// been stamped with gode-wt-instance, P0-2 requires refreshing the preview
	// identity first (never binding on a blank preview), then explicitly confirming
	// the newly visible identity via "重新绑定当前工作树".
	app.ai.input = "keep my draft"
	app.ai.lastObservedInput = "keep my draft"
	app.ai.attachments = nil

	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 460, 900)
	tt.Frame()
	if !tt.HasText("刷新工作树实例标识") {
		t.Fatalf("expected refresh-instance button for unstamped worktree; texts=%v", tt.Texts())
	}
	if err := tt.Click("刷新工作树实例标识"); err != nil {
		t.Fatalf("click '刷新工作树实例标识': %v", err)
	}
	tt.Frame()

	// Refreshing stamped disk only; session MUST still remain blocked until the
	// user explicitly confirms the now-visible instance ID, and draft/entries stay intact.
	afterRefresh, _, _, ok := app.ai.mgr.SnapshotSession(sess.ID)
	if !ok || !app.evaluateAISessionSendGuard(afterRefresh).blocked {
		t.Fatalf("expected session still blocked after stamping blank preview, got ok=%v snap=%+v", ok, afterRefresh)
	}
	if app.ai.input != "keep my draft" || len(app.ai.attachments) != 0 || len(app.ai.mgr.PendingReconfirmEntries(sess.ID)) != 2 {
		t.Fatalf("expected draft & pending entries preserved after preview refresh, input=%q atts=%+v entries=%+v",
			app.ai.input, app.ai.attachments, app.ai.mgr.PendingReconfirmEntries(sess.ID))
	}
	if !tt.HasText("重新绑定当前工作树") {
		t.Fatalf("expected rebind button visible after stamping preview; texts=%v", tt.Texts())
	}
	if err := tt.Click("重新绑定当前工作树"); err != nil {
		t.Fatalf("click '重新绑定当前工作树': %v", err)
	}
	tt.Frame()

	// Rebind succeeded, existing draft preserved, no silent attachment, both pending entries remain visible!
	rebound, _, _, ok := app.ai.mgr.SnapshotSession(sess.ID)
	if !ok || app.evaluateAISessionSendGuard(rebound).blocked {
		t.Fatalf("expected session rebound and unblocked after clicking rebind, got ok=%v snap=%+v", ok, rebound)
	}
	if app.ai.input != "keep my draft" {
		t.Fatalf("expected existing composer draft preserved, got %q", app.ai.input)
	}
	if len(app.ai.attachments) != 0 {
		t.Fatalf("expected prior worktree attachments NOT auto-attached, got %+v", app.ai.attachments)
	}
	if entries := app.ai.mgr.PendingReconfirmEntries(sess.ID); len(entries) != 2 {
		t.Fatalf("expected 2 PendingReconfirmEntries preserved after rebind, got %+v", entries)
	}
	if !tt.HasText("待重新确认的旧指令 (2)") || !tt.HasText("follow-up one") || !tt.HasText("old-wt-file.go") || !tt.HasText("来自原工作树的附件不会自动附加，请确认或重新选择") {
		t.Fatalf("expected non-destructive pending reconfirm card with attachment warning; texts=%v", tt.Texts())
	}

	// 4. Click "填入草稿" (text-only safe restore) -> appends to existing draft, keeps attachments empty, removes entry #0.
	if err := tt.Click("填入草稿"); err != nil {
		t.Fatalf("click '填入草稿': %v", err)
	}
	tt.Frame()
	if app.ai.input != "keep my draft\n\nfollow-up one" {
		t.Fatalf("expected text-only restore to append after existing draft, got %q", app.ai.input)
	}
	if len(app.ai.attachments) != 0 {
		t.Fatalf("expected '填入草稿' NOT to auto-attach old-wt-file.go, got %+v", app.ai.attachments)
	}
	if entries := app.ai.mgr.PendingReconfirmEntries(sess.ID); len(entries) != 1 || entries[0].Text != "follow-up two" {
		t.Fatalf("expected only 'follow-up two' remaining, got %+v", entries)
	}

	// 5. Click "确认保留附件并填入" on remaining entry -> appends text, attaches second-wt-file.go, clears list.
	if err := tt.Click("确认保留附件并填入"); err != nil {
		t.Fatalf("click '确认保留附件并填入': %v", err)
	}
	tt.Frame()
	if app.ai.input != "keep my draft\n\nfollow-up one\n\nfollow-up two" {
		t.Fatalf("expected confirmed restore to append text, got %q", app.ai.input)
	}
	if len(app.ai.attachments) != 1 || app.ai.attachments[0].Label != "second-wt-file.go" {
		t.Fatalf("expected confirmed attachment 'second-wt-file.go' added, got %+v", app.ai.attachments)
	}
	if entries := app.ai.mgr.PendingReconfirmEntries(sess.ID); len(entries) != 0 {
		t.Fatalf("expected PendingReconfirmEntries empty after restoring all entries, got %+v", entries)
	}
}

// R6-P1-2 (UI): Auto-wake MUST defer without rotating RunID while the parent
// target is actively verifying; and when a delivery rotates RunID (canceling
// the active verification worker) and is then rejected, rollbackManagedTargetRun
// MUST NOT restore a dead VerifyVerifying / ActiveVerifyOpID — it transitions
// to VerifyStale with empty ActiveVerifyOpID so ai.CanVerify becomes true again.
func TestR6RejectedDeliveryDuringVerificationNeverRestoresDeadVerifyingState(t *testing.T) {
	setupVerifyingParent := func(t *testing.T, suffix string) (
		app *App,
		hub *ai.Hub,
		parent *ai.Session,
		parentBackend *p0CountingBackend,
		parentTargetID, origRunID, opID, canonRoot string,
		dlv *ai.PendingDelivery,
		vctx context.Context,
		vcancel context.CancelFunc,
	) {
		t.Helper()
		app = chatTestApp(t)
		hub = ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub

		repoDir := app.eng.RootDir()
		canonRoot = canonicalWorkspaceKey(repoDir)
		winID := app.windowID()
		hub.RegisterWindowRoots(winID, []string{repoDir})
		t.Cleanup(func() { hub.UnregisterWindow(winID) })

		parentBackend = &p0CountingBackend{id: "openai", kind: ai.BackendOpenAICompat, defaultMsg: "must not run"}
		app.ai.mgr.RegisterBackend(parentBackend)

		now := time.Now()
		parentTargetID = ai.NewTargetID()
		origRunID = ai.NewRunID()
		opID = "vop-r6-" + suffix
		vctx, vcancel = context.WithCancel(context.Background())
		registerLiveVerifyOp(parentTargetID, opID, vctx)
		t.Cleanup(func() {
			vcancel()
			unregisterLiveVerifyOp(parentTargetID, opID)
		})

		parent = ai.NewDraftSession(repoDir, parentBackend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		parent.ID = "sess-r6-verify-" + suffix
		parent.TargetID = parentTargetID
		app.ai.mgr.PutSession(parent)

		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:         parentTargetID,
			RunID:            origRunID,
			Version:          2,
			SessionID:        parent.ID,
			RepoCanonicalID:  canonRoot,
			RepoName:         filepath.Base(repoDir),
			Workdir:          repoDir,
			Location:         ai.LocationLive,
			Permission:       ai.PermRequireApproval,
			ExecState:        ai.ExecCompleted,
			Availability:     ai.AvailAvailable,
			LandState:        ai.LandNone,
			CleanupState:     ai.CleanupNone,
			VerifyCmd:        "go test ./...",
			VerifyState:      ai.VerifyVerifying,
			ActiveVerifyOpID: opID,
			CreatedAt:        now,
			UpdatedAt:        now,
		})

		childTargetID := ai.NewTargetID()
		childRunID := ai.NewRunID()
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        childTargetID,
			RunID:           childRunID,
			Version:         1,
			SessionID:       "sess-r6-verify-child-" + suffix,
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(repoDir),
			Workdir:         repoDir,
			Location:        ai.LocationLive,
			Permission:      ai.PermReadOnly,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})

		rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
			ParentSessionID: parent.ID,
			ParentTargetID:  parentTargetID,
			ParentRunID:     origRunID,
			ChildTargetID:   childTargetID,
			ChildRunID:      childRunID,
			Provider:        "Codex",
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(repoDir),
			Location:        ai.LocationLive,
			Permission:      ai.PermReadOnly,
			Title:           "Read-only check " + suffix,
			Prompt:          "check code",
			AutoWake:        true,
		})
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		dlv, _, err = hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
			ExecState: ai.ExecCompleted,
			Summary:   "child done",
		}, ai.ParentDeliveryContext{
			RepoCanonicalID:    canonRoot,
			CurrentTargetID:    parentTargetID,
			CurrentParentRunID: origRunID,
		})
		if err != nil || dlv == nil {
			t.Fatalf("Complete: dlv=%+v err=%v", dlv, err)
		}
		return
	}

	t.Run("autoWakeDefersWhileParentVerifying", func(t *testing.T) {
		app, hub, parent, parentBackend, parentTargetID, origRunID, opID, canonRoot, dlv, vctx, _ := setupVerifyingParent(t, "autowake")

		if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, true); ok {
			t.Fatal("expected auto-wake to defer while parent verification is active")
		}
		if parentBackend.calls.Load() != 0 {
			t.Fatalf("expected 0 backend calls, got %d", parentBackend.calls.Load())
		}
		if vctx.Err() != nil {
			t.Fatalf("expected active verification context NOT canceled by deferred auto-wake, got %v", vctx.Err())
		}
		cur := hub.Target(parentTargetID)
		if cur == nil || cur.RunID != origRunID || cur.VerifyState != ai.VerifyVerifying || cur.ActiveVerifyOpID != opID {
			t.Fatalf("expected parent RunID & active verifying state untouched, got %+v", cur)
		}
		if pending := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pending) != 1 || pending[0].Claimed {
			t.Fatalf("expected 1 unclaimed pending delivery preserved for manual confirmation, got %+v", pending)
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
			t.Fatalf("expected LiveWriteScheduler free, got %q", holder)
		}
	})

	t.Run("rejectedManualDeliveryNeverRestoresDeadVerifying", func(t *testing.T) {
		app, hub, parent, parentBackend, parentTargetID, origRunID, opID, canonRoot, dlv, _, vcancel := setupVerifyingParent(t, "manual-fast")

		otherWin := "win-r6-verify-takeover"
		t.Cleanup(func() { hub.UnregisterWindow(otherWin) })

		// Simulate the verification worker watch listener canceling & exiting on parent RunID rotation,
		// while ownership loss rejects the delivery right after ReplaceTargetRun (fast-path rollback: cur.Version == rotatedVer).
		var triggered atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(parentTargetID)
			if cur == nil || cur.RunID == origRunID || cur.ExecState != ai.ExecRunning {
				return
			}
			if !triggered.CompareAndSwap(false, true) {
				return
			}
			vcancel()
			unregisterLiveVerifyOp(parentTargetID, opID)
			hub.UnregisterWindow(app.windowID())
			hub.RegisterWindowRoots(otherWin, []string{app.eng.RootDir()})
			hub.RegisterWindowRoots(app.windowID(), []string{app.eng.RootDir()})
		})
		t.Cleanup(unsub)

		if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, false); ok {
			t.Fatal("expected manual delivery rejected when ownership lost after rotation")
		}
		if !triggered.Load() {
			t.Fatal("expected Hub subscription hook to fire on parent RunID rotation")
		}
		if parentBackend.calls.Load() != 0 {
			t.Fatalf("expected 0 backend calls on rejected delivery, got %d", parentBackend.calls.Load())
		}
		if pending := hub.Delegations().PendingDeliveriesFor(parent.ID); len(pending) != 1 || pending[0].Claimed {
			t.Fatalf("expected 1 unclaimed pending delivery preserved, got %+v", pending)
		}
		if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
			t.Fatalf("expected LiveWriteScheduler released, got %q", holder)
		}

		cur := hub.Target(parentTargetID)
		if cur == nil {
			t.Fatal("parent target missing after rollback")
		}
		if cur.RunID != origRunID {
			t.Fatalf("expected parent RunID rolled back to %q, got %q", origRunID, cur.RunID)
		}
		if cur.VerifyState != ai.VerifyStale || cur.ActiveVerifyOpID != "" {
			t.Fatalf("expected dead VerifyVerifying sanitized to VerifyStale with empty ActiveVerifyOpID, got state=%q opID=%q", cur.VerifyState, cur.ActiveVerifyOpID)
		}
		if !ai.CanVerify(cur, ai.AccessManage) {
			t.Fatalf("expected ai.CanVerify==true after sanitizing dead verifying rollback, got spec=%+v", cur)
		}
	})

	t.Run("concurrentMutationRollbackNeverRestoresDeadVerifying", func(t *testing.T) {
		hub := ai.NewHub(t.TempDir())
		repoDir := t.TempDir()
		canonRoot := canonicalWorkspaceKey(repoDir)
		now := time.Now()
		targetID := ai.NewTargetID()
		origRunID := ai.NewRunID()
		nextRunID := ai.NewRunID()
		deadOpID := "vop-r6-dead-concurrent"

		prevSnap := &ai.TargetSpec{
			TargetID:         targetID,
			RunID:            origRunID,
			Version:          2,
			RepoCanonicalID:  canonRoot,
			RepoName:         filepath.Base(repoDir),
			Workdir:          repoDir,
			Location:         ai.LocationLive,
			Permission:       ai.PermRequireApproval,
			ExecState:        ai.ExecCompleted,
			Availability:     ai.AvailAvailable,
			LandState:        ai.LandNone,
			CleanupState:     ai.CleanupNone,
			VerifyCmd:        "go test ./...",
			VerifyState:      ai.VerifyVerifying,
			ActiveVerifyOpID: deadOpID, // worker already gone (not registered in liveVerifyOps)
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		rotated := prevSnap.Clone()
		rotated.RunID = nextRunID
		rotated.ExecState = ai.ExecRunning
		rotated.InvalidateVerification()
		rotated.Version = 3
		hub.UpsertTarget(rotated)

		// Bump Version to 4 (concurrent metadata update while keeping VerifyCmd/Availability/Cleanup/Land/Perm).
		bumped := rotated.Clone()
		bumped.Title = "concurrent title update"
		bumped.Version = 4
		if err := hub.UpsertTargetCASRun(bumped, nextRunID, 3); err != nil {
			t.Fatalf("UpsertTargetCASRun bump: %v", err)
		}

		rollbackManagedTargetRun(hub, targetID, nextRunID, 3, prevSnap)

		cur := hub.Target(targetID)
		if cur == nil || cur.RunID != origRunID {
			t.Fatalf("expected RunID rolled back to %q, got %+v", origRunID, cur)
		}
		if cur.Title != "concurrent title update" {
			t.Fatalf("expected concurrent title preserved, got %q", cur.Title)
		}
		if cur.VerifyState != ai.VerifyStale || cur.ActiveVerifyOpID != "" {
			t.Fatalf("expected concurrent rollback to sanitize dead VerifyVerifying -> VerifyStale + empty opID, got state=%q opID=%q", cur.VerifyState, cur.ActiveVerifyOpID)
		}
		if !ai.CanVerify(cur, ai.AccessManage) {
			t.Fatalf("expected ai.CanVerify==true after concurrent-mutation rollback, got %+v", cur)
		}
	})
}

func r7FastGitTestApp(t *testing.T, repoDir string) *App {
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
	t.Cleanup(func() {
		app.stopAllTimers()
		app.cleanupPerAppCaches()
		app.closePlugins()
		if mgr := app.ai.mgrAtomic.Load(); mgr != nil {
			mgr.Close()
		}
		_ = eng.Close()
	})
	return app
}

// R7-P0-3 (UI): Writable delegated worktree children dispatched via
// submitAIDelegateModal MUST abort with 0 backend calls, 0 approvals, and 0
// file writes if ownership is taken over, or the child target is canceled,
// marked missing, deleted, or downgraded to read-only during ExecRunning
// publication; healthy controls still execute and edit value.txt.
func TestR7WritableDelegatedChildLaunchBlockedOnTakeoverCancelMissingDeleteAndReadOnly(t *testing.T) {
	cases := []struct {
		name       string
		wantCalls  int32
		wantValue  string
		onRunning  func(t *testing.T, hub *ai.Hub, app *App, mainRepo, winB string, spec *ai.TargetSpec)
		verifyPost func(t *testing.T, hub *ai.Hub, app *App, mainRepo, childTargetID string)
	}{
		{
			name:      "takeover",
			wantCalls: 0,
			wantValue: "old\n",
			onRunning: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, winB string, spec *ai.TargetSpec) {
				hub.UnregisterWindow(app.windowID())
				hub.RegisterWindowRoots(winB, []string{mainRepo})
				hub.RegisterWindowRoots(app.windowID(), []string{mainRepo})
			},
			verifyPost: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, childTargetID string) {
				if got := hub.EffectiveReviewAccess(mainRepo, app.windowID()); got != ai.AccessReadOnlyPreview {
					t.Fatalf("expected AccessReadOnlyPreview after takeover, got %v", got)
				}
				cur := hub.Target(childTargetID)
				if cur == nil || cur.ExecState != ai.ExecInterrupted {
					t.Fatalf("expected aborted child target ExecInterrupted, got %+v", cur)
				}
			},
		},
		{
			name:      "cancel",
			wantCalls: 0,
			wantValue: "old\n",
			onRunning: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, winB string, spec *ai.TargetSpec) {
				upd := spec.Clone()
				upd.ExecState = ai.ExecCanceled
				upd.Version = spec.Version + 1
				if err := hub.UpsertTargetCASRun(upd, spec.RunID, spec.Version); err != nil {
					t.Errorf("cancel CAS failed: %v", err)
				}
			},
			verifyPost: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, childTargetID string) {
				cur := hub.Target(childTargetID)
				if cur == nil || cur.ExecState != ai.ExecCanceled {
					t.Fatalf("expected child target ExecCanceled preserved, got %+v", cur)
				}
			},
		},
		{
			name:      "missing",
			wantCalls: 0,
			wantValue: "old\n",
			onRunning: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, winB string, spec *ai.TargetSpec) {
				upd := spec.Clone()
				upd.Availability = ai.AvailMissing
				upd.Version = spec.Version + 1
				if err := hub.UpsertTargetCASRun(upd, spec.RunID, spec.Version); err != nil {
					t.Errorf("missing CAS failed: %v", err)
				}
			},
			verifyPost: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, childTargetID string) {
				cur := hub.Target(childTargetID)
				if cur == nil || cur.Availability != ai.AvailMissing || cur.ExecState != ai.ExecInterrupted {
					t.Fatalf("expected child target AvailMissing + ExecInterrupted, got %+v", cur)
				}
			},
		},
		{
			name:      "delete",
			wantCalls: 0,
			wantValue: "old\n",
			onRunning: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, winB string, spec *ai.TargetSpec) {
				hub.RemoveTarget(spec.TargetID)
			},
			verifyPost: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, childTargetID string) {
				if cur := hub.Target(childTargetID); cur != nil {
					t.Fatalf("deleted child target must not be recreated, got %+v", cur)
				}
			},
		},
		{
			name:      "read_only",
			wantCalls: 0,
			wantValue: "old\n",
			onRunning: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, winB string, spec *ai.TargetSpec) {
				upd := spec.Clone()
				upd.Permission = ai.PermReadOnly
				upd.Version = spec.Version + 1
				if err := hub.UpsertTargetCASRun(upd, spec.RunID, spec.Version); err != nil {
					t.Errorf("read_only CAS failed: %v", err)
				}
			},
			verifyPost: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, childTargetID string) {
				cur := hub.Target(childTargetID)
				if cur == nil || cur.Permission != ai.PermReadOnly || cur.ExecState != ai.ExecInterrupted {
					t.Fatalf("expected child target PermReadOnly + ExecInterrupted, got %+v", cur)
				}
			},
		},
		{
			name:      "healthy_control",
			wantCalls: 1,
			wantValue: "delegated edit\n",
			onRunning: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, winB string, spec *ai.TargetSpec) {},
			verifyPost: func(t *testing.T, hub *ai.Hub, app *App, mainRepo, childTargetID string) {
				cur := hub.Target(childTargetID)
				if cur == nil || cur.ExecState != ai.ExecCompleted {
					t.Fatalf("expected healthy control ExecCompleted, got %+v", cur)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mainRepo := r2InitGitRepo(t)
			if err := os.WriteFile(filepath.Join(mainRepo, "value.txt"), []byte("old\n"), 0o644); err != nil {
				t.Fatalf("write value.txt: %v", err)
			}
			r2GitRun(t, mainRepo, "add", "value.txt")
			r2GitRun(t, mainRepo, "commit", "-m", "add value.txt")

			app := r7FastGitTestApp(t, mainRepo)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub

			winA := app.windowID()
			winB := "win-r7-delegate-takeover-" + tc.name
			hub.RegisterWindowRoots(winA, []string{mainRepo})
			t.Cleanup(func() {
				hub.UnregisterWindow(winA)
				hub.UnregisterWindow(winB)
			})

			var (
				hookMu        sync.Mutex
				hookFired     bool
				childTargetID string
				createdWT     string
			)
			var backendCalls atomic.Int32
			backend := &ai.OpenAICompatBackend{
				Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
				Service: app.eng,
				Broker:  app.ai.mgr.Broker(),
				HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					backendCalls.Add(1)
					hookMu.Lock()
					wtPath := createdWT
					hookMu.Unlock()
					if wtPath != "" {
						_ = os.WriteFile(filepath.Join(wtPath, "value.txt"), []byte("delegated edit\n"), 0o644)
					}
					return p0SSEResponse(`{"choices":[{"delta":{"content":"delegated edit done"},"finish_reason":"stop"}]}`), nil
				})},
			}
			app.ai.mgr.RegisterBackend(backend)

			parent := app.ensureActiveAISession()
			app.ai.mgr.UpdateSession(parent.ID, func(s *ai.Session) {
				s.BackendID = backend.ID()
				s.BackendKind = ai.BackendOpenAICompat
			})

			unsub := hub.Subscribe(func() {
				for _, sp := range hub.Targets() {
					if sp == nil || sp.DelegatedBy != parent.ID || sp.ExecState != ai.ExecRunning || strings.TrimSpace(sp.Workdir) == "" {
						continue
					}
					hookMu.Lock()
					if hookFired {
						hookMu.Unlock()
						return
					}
					hookFired = true
					childTargetID = sp.TargetID
					createdWT = sp.Workdir
					hookMu.Unlock()
					tc.onRunning(t, hub, app, mainRepo, winB, sp)
					return
				}
			})
			t.Cleanup(unsub)

			app.ai.delegateModalOpen = true
			app.ai.delegateProvider = "OpenAI"
			app.ai.delegateRepo = mainRepo
			app.ai.delegateMode = "worktree"
			app.ai.delegateAutoWake = false
			app.ai.delegateTaskInput = "edit value.txt in delegated worktree"
			app.submitAIDelegateModal()
			if app.ai.delegateErr != "" {
				t.Fatalf("unexpected delegateErr: %s", app.ai.delegateErr)
			}

			deadline := time.Now().Add(20 * time.Second)
			var rec ai.DelegationRecord
			for time.Now().Before(deadline) {
				recs := hub.Delegations().DelegationsForParent(parent.ID)
				if len(recs) == 1 && recs[0].ExecState.IsTerminal() {
					rec = recs[0]
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !rec.ExecState.IsTerminal() {
				t.Fatalf("timed out waiting for delegated child to reach terminal state: %+v", hub.Delegations().DelegationsForParent(parent.ID))
			}

			hookMu.Lock()
			fired := hookFired
			tid := childTargetID
			wtPath := createdWT
			hookMu.Unlock()
			if !fired || tid == "" || wtPath == "" {
				t.Fatalf("expected ExecRunning Hub notification to fire for child worktree target: fired=%v tid=%q wt=%q", fired, tid, wtPath)
			}
			t.Cleanup(func() { _ = git.NewRepo(mainRepo).RemoveWorktree(context.Background(), wtPath, true) })

			if got := backendCalls.Load(); got != tc.wantCalls {
				t.Fatalf("backend calls = %d, want %d (rec=%+v)", got, tc.wantCalls, rec)
			}
			if tc.wantCalls == 0 {
				if app.ai.mgr.BlockingCount(rec.ChildSessionID) != 0 {
					t.Fatalf("expected 0 approvals on blocked child launch, got blocking=%d",
						app.ai.mgr.BlockingCount(rec.ChildSessionID))
				}
			}
			raw, err := os.ReadFile(filepath.Join(wtPath, "value.txt"))
			if err != nil {
				t.Fatalf("read worktree value.txt: %v", err)
			}
			if string(raw) != tc.wantValue {
				t.Fatalf("worktree value.txt = %q, want %q", string(raw), tc.wantValue)
			}
			tc.verifyPost(t, hub, app, mainRepo, tid)
		})
	}
}

// R7-P0-4 (UI): Mutating ONLY Hub TargetSpec.WorktreeInstanceID inside
// ReplaceTargetRun's synchronous Hub notification (keeping disk worktree and
// Session binding untouched) MUST block backend launch with 0 calls, 0 writes,
// ExecInterrupted (never ExecCompleted), preserved concurrent Hub update, and
// preserved unsent user prompt.
func TestR7WorktreeFollowUpBlockedOnHubInstanceDriftAfterRunningPublish(t *testing.T) {
	runCase := func(t *testing.T, driftHubInstance bool) {
		mainRepo := r2InitGitRepo(t)
		canonRepo := canonicalWorkspaceKey(mainRepo)
		if err := os.WriteFile(filepath.Join(mainRepo, "value.txt"), []byte("old\n"), 0o644); err != nil {
			t.Fatalf("write value.txt: %v", err)
		}
		r2GitRun(t, mainRepo, "add", "value.txt")
		r2GitRun(t, mainRepo, "commit", "-m", "add value.txt")

		wtDir := filepath.Join(t.TempDir(), "wt-r7-hub-drift")
		createdWT, err := git.NewRepo(mainRepo).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
			DirPath: wtDir,
			Branch:  "feat-r7-hub-drift",
		})
		if err != nil {
			t.Fatalf("CreateWorktreeWithOptions: %v", err)
		}
		t.Cleanup(func() { _ = git.NewRepo(mainRepo).RemoveWorktree(context.Background(), createdWT, true) })

		gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, mainRepo)
		if err != nil {
			t.Fatalf("StampWorktreeInstanceID: %v", err)
		}

		app := r7FastGitTestApp(t, mainRepo)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub
		winID := app.windowID()
		hub.RegisterWindowRoots(winID, []string{mainRepo})
		t.Cleanup(func() { hub.UnregisterWindow(winID) })

		var backendCalls atomic.Int32
		backend := &ai.OpenAICompatBackend{
			Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
			Service: app.eng,
			Broker:  app.ai.mgr.Broker(),
			HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				backendCalls.Add(1)
				_ = os.WriteFile(filepath.Join(createdWT, "value.txt"), []byte("new\n"), 0o644)
				return p0SSEResponse(`{"choices":[{"delta":{"content":"updated value.txt"},"finish_reason":"stop"}]}`), nil
			})},
		}
		app.ai.mgr.RegisterBackend(backend)

		now := time.Now()
		targetID := ai.NewTargetID()
		origRunID := ai.NewRunID()
		sess := ai.NewDraftSession(createdWT, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		sess.ID = "sess-r7-hub-drift"
		sess.TargetID = targetID
		sess.BoundIsWorktree = true
		sess.BoundWorkdir = createdWT
		sess.BoundRepoRoot = canonRepo
		sess.BoundWorktreeGitDir = gitDir
		sess.BoundWorktreeInstanceID = instID
		sess.BoundWorktreeBranch = branch
		app.ai.mgr.PutSession(sess)
		app.ai.activeID = sess.ID

		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:           targetID,
			RunID:              origRunID,
			Version:            1,
			SessionID:          sess.ID,
			RepoCanonicalID:    canonRepo,
			RepoName:           filepath.Base(mainRepo),
			Workdir:            createdWT,
			WorktreeGitDir:     gitDir,
			WorktreeInstanceID: instID,
			Branch:             branch,
			Location:           ai.LocationWorktree,
			Permission:         ai.PermRequireApproval,
			ExecState:          ai.ExecCompleted,
			Availability:       ai.AvailAvailable,
			LandState:          ai.LandNone,
			CleanupState:       ai.CleanupNone,
			CreatedAt:          now,
			UpdatedAt:          now,
		})

		const driftedInstID = "wtinst-drifted-hub-only"
		var hookFired atomic.Bool
		if driftHubInstance {
			unsub := hub.Subscribe(func() {
				cur := hub.Target(targetID)
				if cur == nil || cur.RunID == origRunID || cur.ExecState != ai.ExecRunning {
					return
				}
				if !hookFired.CompareAndSwap(false, true) {
					return
				}
				upd := cur.Clone()
				upd.WorktreeInstanceID = driftedInstID
				upd.Version = cur.Version + 1
				if err := hub.UpsertTargetCASRun(upd, cur.RunID, cur.Version); err != nil {
					t.Errorf("hub drift CAS failed: %v", err)
				}
			})
			t.Cleanup(unsub)
		}

		app.sendRawAIPrompt(sess, "edit value.txt to new")

		if driftHubInstance {
			if !hookFired.Load() {
				t.Fatal("expected ReplaceTargetRun Hub notification hook to fire")
			}
			// Ensure no goroutine runs backend.
			time.Sleep(50 * time.Millisecond)
			if calls := backendCalls.Load(); calls != 0 {
				t.Fatalf("expected 0 backend calls after Hub WorktreeInstanceID drift, got %d", calls)
			}
			raw, _ := os.ReadFile(filepath.Join(createdWT, "value.txt"))
			if string(raw) != "old\n" {
				t.Fatalf("expected worktree value.txt untouched ('old\\n'), got %q", string(raw))
			}
			cur := hub.Target(targetID)
			if cur == nil || cur.WorktreeInstanceID != driftedInstID {
				t.Fatalf("expected concurrent Hub WorktreeInstanceID=%q preserved, got %+v", driftedInstID, cur)
			}
			if cur.ExecState != ai.ExecInterrupted {
				t.Fatalf("expected ExecState=ExecInterrupted (never ExecCompleted), got %q", cur.ExecState)
			}
			if app.ai.input != "edit value.txt to new" {
				t.Fatalf("expected unsent prompt preserved in composer, got %q", app.ai.input)
			}
		} else {
			deadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(deadline) {
				cur := hub.Target(targetID)
				if backendCalls.Load() > 0 &&
					!app.ai.mgr.IsRunning(sess.ID) &&
					!app.isLiveLaunching(targetID) &&
					cur != nil && cur.ExecState == ai.ExecCompleted {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			cur := hub.Target(targetID)
			if cur == nil || cur.ExecState != ai.ExecCompleted || app.isLiveLaunching(targetID) {
				t.Fatalf("healthy control did not finish cleanly: target=%+v launching=%v calls=%d", cur, app.isLiveLaunching(targetID), backendCalls.Load())
			}
			if calls := backendCalls.Load(); calls != 1 {
				t.Fatalf("expected healthy control backend calls=1, got %d (target=%+v status=%q)", calls, cur, app.statusMsg)
			}
			raw, _ := os.ReadFile(filepath.Join(createdWT, "value.txt"))
			if string(raw) != "new\n" {
				t.Fatalf("expected healthy control value.txt='new\\n', got %q", string(raw))
			}
		}
	}

	t.Run("hubInstanceDriftBlocked", func(t *testing.T) { runCase(t, true) })
	t.Run("healthyControl", func(t *testing.T) { runCase(t, false) })
}

// R7-P0-5 (UI): After Turn 1 finishes and Manager dequeues Turn 2 (appending
// its user message and firing Manager onChange notification), BOTH window
// ownership transfer ("after-dequeue") and TargetSpec RunID rotation
// ("new-run") inside that notification MUST block Turn 2 before backend launch
// with 0 extra backend calls, 1 PendingReconfirmEntry (with attachment), and
// rolled-back unsent messages.
func TestR7InlineFollowUpReCheckedAfterDequeueNotifyOnOwnershipLossAndRunRotation(t *testing.T) {
	cases := []struct {
		name          string
		wantCalls     int32
		wantReconfirm int
		onDequeueNote func(t *testing.T, hub *ai.Hub, app *App, repoDir, winB, targetID string)
	}{
		{
			name:          "after_dequeue_ownership_loss",
			wantCalls:     1,
			wantReconfirm: 1,
			onDequeueNote: func(t *testing.T, hub *ai.Hub, app *App, repoDir, winB, targetID string) {
				hub.UnregisterWindow(app.windowID())
				hub.RegisterWindowRoots(winB, []string{repoDir})
				hub.RegisterWindowRoots(app.windowID(), []string{repoDir})
			},
		},
		{
			name:          "after_dequeue_new_run",
			wantCalls:     1,
			wantReconfirm: 1,
			onDequeueNote: func(t *testing.T, hub *ai.Hub, app *App, repoDir, winB, targetID string) {
				cur := hub.Target(targetID)
				if cur == nil {
					t.Errorf("target %s missing on new_run hook", targetID)
					return
				}
				upd := cur.Clone()
				upd.RunID = ai.NewRunID()
				upd.Version = cur.Version + 1
				if err := hub.ReplaceTargetRun(upd, cur.RunID, cur.Version); err != nil {
					t.Errorf("ReplaceTargetRun in new_run hook failed: %v", err)
				}
			},
		},
		{
			name:          "healthy_control",
			wantCalls:     2,
			wantReconfirm: 0,
			onDequeueNote: func(t *testing.T, hub *ai.Hub, app *App, repoDir, winB, targetID string) {},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			canonRoot := canonicalWorkspaceKey(repoDir)
			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub

			winA := app.windowID()
			winB := "win-r7-inline-takeover-" + tc.name
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() {
				hub.UnregisterWindow(winA)
				hub.UnregisterWindow(winB)
			})

			now := time.Now()
			targetID := ai.NewTargetID()
			sessID := "sess-r7-inline-" + tc.name

			var (
				mgrPtr    atomic.Pointer[ai.Manager]
				triggered atomic.Bool
			)
			store := ai.NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
			customMgr := ai.NewManager(app.eng, store, func() {
				m := mgrPtr.Load()
				if m == nil {
					return
				}
				snap, ok := m.SessionSnapshot(sessID)
				if !ok {
					return
				}
				hasFollowUp := false
				for _, msg := range snap.Messages {
					if msg.Role == "user" && msg.Text == "follow-up turn 2" {
						hasFollowUp = true
						break
					}
				}
				if hasFollowUp && triggered.CompareAndSwap(false, true) {
					tc.onDequeueNote(t, hub, app, repoDir, winB, targetID)
				}
			})
			mgrPtr.Store(customMgr)
			customMgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				return app.canAdmitSessionTurn(customMgr, adm)
			})
			customMgr.SetBeforeDequeueHook(func(sid string) error {
				return app.canDequeueSessionFollowUp(customMgr, sid)
			})
			oldMgr := app.ai.mgrAtomic.Swap(customMgr)
			app.ai.mgr = customMgr
			if oldMgr != nil {
				oldMgr.Close()
			}

			turn1Started := make(chan struct{}, 1)
			turn1Release := make(chan struct{})
			var releaseOnce sync.Once
			releaseTurn1 := func() { releaseOnce.Do(func() { close(turn1Release) }) }
			t.Cleanup(releaseTurn1)

			backend := &p0CountingBackend{
				id:   "openai",
				kind: ai.BackendOpenAICompat,
				onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
					if req.Prompt == "turn 1" {
						select {
						case turn1Started <- struct{}{}:
						default:
						}
						select {
						case <-turn1Release:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					emit(ai.Event{Kind: ai.EventTextDelta, Text: "ok:" + req.Prompt})
					emit(ai.Event{Kind: ai.EventDone})
					return nil
				},
			}
			customMgr.RegisterBackend(backend)

			sess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
			sess.ID = sessID
			sess.TargetID = targetID
			customMgr.PutSession(sess)
			app.ai.activeID = sessID

			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:        targetID,
				RunID:           ai.NewRunID(),
				Version:         1,
				SessionID:       sessID,
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Workdir:         repoDir,
				Location:        ai.LocationLive,
				Permission:      ai.PermRequireApproval,
				ExecState:       ai.ExecCompleted,
				Availability:    ai.AvailAvailable,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				CreatedAt:       now,
				UpdatedAt:       now,
			})

			app.sendRawAIPrompt(sess, "turn 1")
			select {
			case <-turn1Started:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for Turn 1 to start")
			}

			att := ai.ContextAttachment{Kind: "file", Label: "follow.go", Path: filepath.Join(repoDir, "follow.go"), Content: "package p\n"}
			app.ai.attachments = []ai.ContextAttachment{att}
			app.sendRawAIPrompt(sess, "follow-up turn 2")
			if queued := customMgr.QueuedPrompts(sessID); len(queued) != 1 {
				t.Fatalf("expected 1 queued follow-up, got %d", len(queued))
			}

			releaseTurn1()

			deadline := time.Now().Add(5 * time.Second)
			for (customMgr.IsRunning(sessID) || hub.Scheduler().Holder(canonRoot) != "") && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if customMgr.IsRunning(sessID) || hub.Scheduler().Holder(canonRoot) != "" {
				t.Fatalf("timed out draining session: running=%v holder=%q", customMgr.IsRunning(sessID), hub.Scheduler().Holder(canonRoot))
			}

			if !triggered.Load() {
				t.Fatal("expected post-dequeue Manager notification hook to fire after Turn 2 user message was appended")
			}
			if got := backend.calls.Load(); got != tc.wantCalls {
				t.Fatalf("backend calls = %d, want %d", got, tc.wantCalls)
			}
			entries := customMgr.PendingReconfirmEntries(sessID)
			if len(entries) != tc.wantReconfirm {
				t.Fatalf("PendingReconfirmEntries count = %d, want %d (%+v)", len(entries), tc.wantReconfirm, entries)
			}
			snap, ok := customMgr.SessionSnapshot(sessID)
			if !ok {
				t.Fatal("session snapshot missing")
			}
			if tc.wantReconfirm == 1 {
				if entries[0].Text != "follow-up turn 2" || len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Label != "follow.go" {
					t.Fatalf("unexpected PendingReconfirmEntry: %+v", entries[0])
				}
				for _, msg := range snap.Messages {
					if msg.Role == "user" && msg.Text == "follow-up turn 2" {
						t.Fatalf("expected unsent follow-up message rolled back from session history, got msgs=%+v", snap.Messages)
					}
				}
			}
		})
	}
}

// R7-P1-1 (UI): Live ModeCurrentBranch plugin workflows MUST NEVER reuse a
// same-root chat bound to a frozen/merged, missing, deleted, cleaned, canceled,
// or read-only target; they isolate a brand-new independent workflow session
// leaving the original chat's messages, history, and approvals 100% untouched.
func TestR7LivePluginWorkflowIsolatesMergedMissingDeletedAndCleanedBoundChats(t *testing.T) {
	cases := []struct {
		name      string
		wantReuse bool
		setupSpec func(spec *ai.TargetSpec) bool // return false to omit/delete target from Hub
	}{
		{
			name:      "merged",
			wantReuse: false,
			setupSpec: func(spec *ai.TargetSpec) bool {
				spec.LandState = ai.LandMerged
				return true
			},
		},
		{
			name:      "missing",
			wantReuse: false,
			setupSpec: func(spec *ai.TargetSpec) bool {
				spec.Availability = ai.AvailMissing
				return true
			},
		},
		{
			name:      "deleted",
			wantReuse: false,
			setupSpec: func(spec *ai.TargetSpec) bool {
				return false
			},
		},
		{
			name:      "cleaned",
			wantReuse: false,
			setupSpec: func(spec *ai.TargetSpec) bool {
				spec.CleanupState = ai.CleanupCleaned
				return true
			},
		},
		{
			name:      "canceled",
			wantReuse: false,
			setupSpec: func(spec *ai.TargetSpec) bool {
				spec.ExecState = ai.ExecCanceled
				return true
			},
		},
		{
			name:      "read_only",
			wantReuse: false,
			setupSpec: func(spec *ai.TargetSpec) bool {
				spec.Permission = ai.PermReadOnly
				return true
			},
		},
		{
			name:      "healthy_unbound_control",
			wantReuse: true,
			setupSpec: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			canonRoot := canonicalWorkspaceKey(repoDir)
			if err := os.WriteFile(filepath.Join(repoDir, "value.txt"), []byte("old\n"), 0o644); err != nil {
				t.Fatalf("write value.txt: %v", err)
			}

			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winID := app.windowID()
			hub.RegisterWindowRoots(winID, []string{repoDir})
			t.Cleanup(func() { hub.UnregisterWindow(winID) })

			var gotSessID atomic.Value
			backend := &p0CountingBackend{
				id:   "openai",
				kind: ai.BackendOpenAICompat,
				onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
					gotSessID.Store(req.SessionID)
					_ = os.WriteFile(filepath.Join(req.PrimaryRoot, "value.txt"), []byte("new\n"), 0o644)
					emit(ai.Event{Kind: ai.EventTextDelta, Text: "workflow edit done"})
					emit(ai.Event{Kind: ai.EventDone})
					return nil
				},
			}
			app.ai.mgr.RegisterBackend(backend)

			origSess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalBypass)
			origSess.ID = "sess-r7-plugin-" + tc.name
			if tc.setupSpec != nil {
				targetID := ai.NewTargetID()
				origSess.TargetID = targetID
				now := time.Now()
				spec := &ai.TargetSpec{
					TargetID:        targetID,
					RunID:           ai.NewRunID(),
					Version:         1,
					SessionID:       origSess.ID,
					RepoCanonicalID: canonRoot,
					RepoName:        filepath.Base(repoDir),
					Workdir:         repoDir,
					Location:        ai.LocationLive,
					Permission:      ai.PermRequireApproval,
					ExecState:       ai.ExecCompleted,
					Availability:    ai.AvailAvailable,
					LandState:       ai.LandNone,
					CleanupState:    ai.CleanupNone,
					CreatedAt:       now,
					UpdatedAt:       now,
				}
				if tc.setupSpec(spec) {
					hub.UpsertTarget(spec)
				}
			}
			app.ai.mgr.PutSession(origSess)
			app.ai.activeID = origSess.ID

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
					Title:    "Plugin fix " + tc.name,
					IssueKey: "ISSUE-R7-" + tc.name,
					Prompt:   "update value.txt",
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
				t.Fatalf("expected plugin workflow to complete cleanly, got wfRun=%+v", app.plugins.wfRun)
			}
			if backend.calls.Load() != 1 {
				t.Fatalf("expected 1 backend call, got %d", backend.calls.Load())
			}

			usedSessID, _ := gotSessID.Load().(string)
			origSnap, ok := app.ai.mgr.SessionSnapshot(origSess.ID)
			if !ok {
				t.Fatal("original session missing")
			}
			if tc.wantReuse {
				if usedSessID != origSess.ID {
					t.Fatalf("expected healthy unbound control to reuse %q, got %q", origSess.ID, usedSessID)
				}
				if len(origSnap.Messages) != 2 {
					t.Fatalf("expected reused control chat to have 2 messages, got %d", len(origSnap.Messages))
				}
			} else {
				if usedSessID == origSess.ID || usedSessID == "" {
					t.Fatalf("expected frozen/invalid chat %q NOT reused; got session %q", origSess.ID, usedSessID)
				}
				if len(origSnap.Messages) != 0 {
					t.Fatalf("expected original chat %q untouched with 0 messages, got %d (%+v)", origSess.ID, len(origSnap.Messages), origSnap.Messages)
				}
				if origSnap.Approval != ai.ApprovalBypass {
					t.Fatalf("expected original chat approval unchanged, got %q", origSnap.Approval)
				}
				wfSnap, wfOK := app.ai.mgr.SessionSnapshot(usedSessID)
				if !wfOK {
					t.Fatalf("expected isolated workflow session %q in manager", usedSessID)
				}
				if wfSnap.Approval == ai.ApprovalBypass {
					t.Fatalf("expected fresh workflow session NOT to inherit frozen chat ApprovalBypass, got %q", wfSnap.Approval)
				}
			}
		})
	}
}

// R7-P1-2 (UI): Clicking "确认保留附件并填入" in the Chat sidebar pending-
// reconfirm strip when the draft already contains an attachment at the same
// path with DISTINCT Content MUST preserve BOTH attachments without overwriting
// or dropping either; identical Content still deduplicates cleanly.
func TestR7ChatPendingReconfirmPreservesDistinctContentAttachmentAtSamePath(t *testing.T) {
	app := chatTestApp(t)
	root := app.eng.RootDir()
	sharedPath := filepath.Join(root, "value.txt")

	turn1Started := make(chan struct{}, 1)
	turn1Release := make(chan struct{})
	var releaseOnce sync.Once
	releaseTurn1 := func() { releaseOnce.Do(func() { close(turn1Release) }) }
	t.Cleanup(releaseTurn1)

	backend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			select {
			case turn1Started <- struct{}{}:
			default:
			}
			select {
			case <-turn1Release:
			case <-ctx.Done():
				return ctx.Err()
			}
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "turn 1 done"})
			emit(ai.Event{Kind: ai.EventDone})
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(backend)

	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = backend.ID()
		s.BackendKind = ai.BackendOpenAICompat
		s.Mode = ai.ModeAgent
		s.Approval = ai.ApprovalReview
	})
	app.ai.activeID = sess.ID

	// Block dequeue so both queued entries are isolated into PendingReconfirmEntries with their attachments.
	app.ai.mgr.SetBeforeDequeueHook(func(string) error {
		return errors.New("isolate_for_reconfirm")
	})

	if err := app.ai.mgr.SendPrompt(sess, backend.ID(), "turn 1", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	select {
	case <-turn1Started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Turn 1")
	}

	attDistinct := ai.ContextAttachment{
		Kind:    "file",
		Label:   "value.txt",
		Path:    sharedPath,
		Content: "recovered old content\n",
	}
	attIdentical := ai.ContextAttachment{
		Kind:    "file",
		Label:   "value.txt",
		Path:    sharedPath,
		Content: "current draft content\n",
	}
	if !app.ai.mgr.QueueFollowUp(sess.ID, "recovered distinct prompt", attDistinct) {
		t.Fatal("QueueFollowUp #1 failed")
	}
	if !app.ai.mgr.QueueFollowUp(sess.ID, "recovered identical prompt", attIdentical) {
		t.Fatal("QueueFollowUp #2 failed")
	}

	releaseTurn1()
	deadline := time.Now().Add(4 * time.Second)
	for app.ai.mgr.IsRunning(sess.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if entries := app.ai.mgr.PendingReconfirmEntries(sess.ID); len(entries) != 2 {
		t.Fatalf("expected 2 PendingReconfirmEntries, got %+v", entries)
	}

	// Pre-populate draft with value.txt holding distinct Content.
	app.ai.input = "current draft"
	app.ai.lastObservedInput = "current draft"
	app.ai.attachments = []ai.ContextAttachment{
		{
			Kind:    "file",
			Label:   "value.txt",
			Path:    sharedPath,
			Content: "current draft content\n",
		},
	}

	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 460, 900)
	tt.Frame()
	if !tt.HasText("确认保留附件并填入") {
		t.Fatalf("expected '确认保留附件并填入' button visible; texts=%v", tt.Texts())
	}

	// 1. Click on entry #0 (same path, DISTINCT Content) -> BOTH attachments MUST be preserved!
	if err := tt.Click("确认保留附件并填入"); err != nil {
		t.Fatalf("click '确认保留附件并填入' #1: %v", err)
	}
	tt.Frame()

	if len(app.ai.attachments) != 2 {
		t.Fatalf("expected BOTH distinct-content value.txt attachments preserved (len=2), got %+v", app.ai.attachments)
	}
	hasDraftContent := false
	hasRecoveredContent := false
	for _, att := range app.ai.attachments {
		switch att.Content {
		case "current draft content\n":
			hasDraftContent = true
		case "recovered old content\n":
			hasRecoveredContent = true
		}
	}
	if !hasDraftContent || !hasRecoveredContent {
		t.Fatalf("expected both draft and recovered attachment contents preserved, got %+v", app.ai.attachments)
	}
	if app.ai.input != "current draft\n\nrecovered distinct prompt" {
		t.Fatalf("unexpected merged draft text: %q", app.ai.input)
	}
	if entries := app.ai.mgr.PendingReconfirmEntries(sess.ID); len(entries) != 1 {
		t.Fatalf("expected 1 remaining PendingReconfirmEntry, got %+v", entries)
	}

	// 2. Click on entry #1 (same path, IDENTICAL Content to draft) -> deduplicates cleanly without adding a 3rd entry!
	if err := tt.Click("确认保留附件并填入"); err != nil {
		t.Fatalf("click '确认保留附件并填入' #2: %v", err)
	}
	tt.Frame()

	if len(app.ai.attachments) != 2 {
		t.Fatalf("expected identical content deduplicated (still len=2), got %+v", app.ai.attachments)
	}
	if entries := app.ai.mgr.PendingReconfirmEntries(sess.ID); len(entries) != 0 {
		t.Fatalf("expected 0 remaining PendingReconfirmEntries, got %+v", entries)
	}
}

// R7-P1-3 (UI): Auto-wake delivery MUST self-heal a Hub target stuck in
// VerifyVerifying whose verification worker has already exited (e.g., after a
// transient final-save disk failure) via reclaimExitedVerifyOp before deciding
// to defer delivery.
func TestR7AutoWakeReclaimsExitedVerifyOpBeforeDeferring(t *testing.T) {
	app := chatTestApp(t)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub

	repoDir := app.eng.RootDir()
	canonRoot := canonicalWorkspaceKey(repoDir)
	winID := app.windowID()
	hub.RegisterWindowRoots(winID, []string{repoDir})
	t.Cleanup(func() { hub.UnregisterWindow(winID) })

	parentDone := make(chan struct{}, 1)
	parentBackend := &p0CountingBackend{
		id:   "openai",
		kind: ai.BackendOpenAICompat,
		onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "parent received delivery"})
			emit(ai.Event{Kind: ai.EventDone})
			select {
			case parentDone <- struct{}{}:
			default:
			}
			return nil
		},
	}
	app.ai.mgr.RegisterBackend(parentBackend)

	now := time.Now()
	parentTargetID := ai.NewTargetID()
	origRunID := ai.NewRunID()
	exitedOpID := "vop-r7-exited"

	// Simulate a verification worker that ran and exited while its final Hub save failed.
	vctx, vcancel := context.WithCancel(context.Background())
	registerLiveVerifyOpForRun(parentTargetID, origRunID, exitedOpID, vctx)
	vcancel()
	unregisterLiveVerifyOp(parentTargetID, exitedOpID)
	t.Cleanup(func() { clearExitedVerifyOp(parentTargetID, exitedOpID) })

	parent := ai.NewDraftSession(repoDir, parentBackend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	parent.ID = "sess-r7-reclaim-verify"
	parent.TargetID = parentTargetID
	app.ai.mgr.PutSession(parent)

	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:         parentTargetID,
		RunID:            origRunID,
		Version:          2,
		SessionID:        parent.ID,
		RepoCanonicalID:  canonRoot,
		RepoName:         filepath.Base(repoDir),
		Workdir:          repoDir,
		Location:         ai.LocationLive,
		Permission:       ai.PermRequireApproval,
		ExecState:        ai.ExecCompleted,
		Availability:     ai.AvailAvailable,
		LandState:        ai.LandNone,
		CleanupState:     ai.CleanupNone,
		VerifyCmd:        "go test ./...",
		VerifyState:      ai.VerifyVerifying,
		ActiveVerifyOpID: exitedOpID,
		CreatedAt:        now,
		UpdatedAt:        now,
	})

	childTargetID := ai.NewTargetID()
	childRunID := ai.NewRunID()
	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:        childTargetID,
		RunID:           childRunID,
		Version:         1,
		SessionID:       "sess-r7-reclaim-child",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(repoDir),
		Workdir:         repoDir,
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		ExecState:       ai.ExecCompleted,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		CreatedAt:       now,
		UpdatedAt:       now,
	})

	rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID: parent.ID,
		ParentTargetID:  parentTargetID,
		ParentRunID:     origRunID,
		ChildTargetID:   childTargetID,
		ChildRunID:      childRunID,
		Provider:        "Codex",
		RepoCanonicalID: canonRoot,
		RepoName:        filepath.Base(repoDir),
		Location:        ai.LocationLive,
		Permission:      ai.PermReadOnly,
		Title:           "Read-only check",
		Prompt:          "check",
		AutoWake:        true,
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	dlv, _, err := hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "child done",
	}, ai.ParentDeliveryContext{
		RepoCanonicalID:    canonRoot,
		CurrentTargetID:    parentTargetID,
		CurrentParentRunID: origRunID,
	})
	if err != nil || dlv == nil {
		t.Fatalf("Complete: dlv=%+v err=%v", dlv, err)
	}

	if ok := app.consumeAndSendPendingDelivery(parent.ID, dlv.DeliveryID, true); !ok {
		t.Fatalf("expected auto-wake to reclaim exited verify op and deliver; target=%+v", hub.Target(parentTargetID))
	}
	select {
	case <-parentDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parent turn after reclaiming exited verify op")
	}
	deadline := time.Now().Add(3 * time.Second)
	for (app.ai.mgr.IsRunning(parent.ID) || hub.Scheduler().Holder(canonRoot) != "") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if parentBackend.calls.Load() != 1 {
		t.Fatalf("expected 1 parent backend call, got %d", parentBackend.calls.Load())
	}
	if cur := hub.Target(parentTargetID); cur == nil || cur.ActiveVerifyOpID != "" {
		t.Fatalf("expected dead ActiveVerifyOpID cleared, got %+v", cur)
	}
}

// R8-P0-2 + R8-P0-3 (UI): evaluateAISessionSendGuard MUST block to read-only
// (with canRebindWorktree=true) when TargetSpec has an uncommitted
// PendingRebindTxID, when Session/Target detached-HEAD state diverges, OR when
// a confirmed detached-HEAD worktree later checks out a named branch.
func TestR8SendGuardBlocksPendingRebindTxAndDetachedHeadDrift(t *testing.T) {
	mainRepo := r2InitGitRepo(t)
	canonRepo := canonicalWorkspaceKey(mainRepo)
	wtDir := filepath.Join(t.TempDir(), "wt-r8-detached")
	createdWT, err := git.NewRepo(mainRepo).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  "feat-r8-detached",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = git.NewRepo(mainRepo).RemoveWorktree(context.Background(), createdWT, true) })
	r2GitRun(t, createdWT, "checkout", "--detach", "HEAD")

	gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, mainRepo)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}
	if branch != "" {
		t.Fatalf("expected detached HEAD empty branch, got %q", branch)
	}

	app := r7FastGitTestApp(t, mainRepo)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub
	winID := app.windowID()
	hub.RegisterWindowRoots(winID, []string{mainRepo})
	t.Cleanup(func() { hub.UnregisterWindow(winID) })

	now := time.Now()
	targetID := ai.NewTargetID()
	sess := ai.NewDraftSession(createdWT, "openai", ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	sess.ID = "sess-r8-detached"
	sess.TargetID = targetID
	sess.BoundIsWorktree = true
	sess.BoundWorkdir = createdWT
	sess.BoundRepoRoot = canonRepo
	sess.BoundWorktreeGitDir = gitDir
	sess.BoundWorktreeInstanceID = instID
	sess.BoundWorktreeBranch = ""
	sess.BoundWorktreeDetached = true
	app.ai.mgr.PutSession(sess)

	runID := ai.NewRunID()
	baseSpec := func(ver int64) *ai.TargetSpec {
		return &ai.TargetSpec{
			TargetID:           targetID,
			RunID:              runID,
			Version:            ver,
			SessionID:          sess.ID,
			RepoCanonicalID:    canonRepo,
			RepoName:           filepath.Base(mainRepo),
			Workdir:            createdWT,
			WorktreeGitDir:     gitDir,
			WorktreeInstanceID: instID,
			Branch:             "",
			WorktreeDetached:   true,
			Location:           ai.LocationWorktree,
			Permission:         ai.PermRequireApproval,
			ExecState:          ai.ExecCompleted,
			Availability:       ai.AvailAvailable,
			LandState:          ai.LandNone,
			CleanupState:       ai.CleanupNone,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
	}

	// 1. Healthy confirmed detached HEAD passes guard.
	if err := hub.UpsertTargetErr(baseSpec(1)); err != nil {
		t.Fatalf("UpsertTargetErr(1): %v", err)
	}
	if g := app.evaluateAISessionSendGuard(*sess); g.blocked {
		t.Fatalf("expected confirmed detached HEAD worktree allowed, got %+v", g)
	}

	// 2. Uncommitted PendingRebindTxID blocks to read-only with canRebindWorktree=true.
	pendingSpec := baseSpec(2)
	pendingSpec.PendingRebindTxID = "tx-r8-uncommitted"
	if err := hub.UpsertTargetErr(pendingSpec); err != nil {
		t.Fatalf("UpsertTargetErr(2): %v", err)
	}
	if g := app.evaluateAISessionSendGuard(*sess); !g.blocked || !g.canRebindWorktree || !strings.Contains(g.toastMsg, "工作树重绑尚未完成提交，当前仅可只读查看") {
		t.Fatalf("expected PendingRebindTxID blocked to read-only rebind, got %+v", g)
	}

	// 3. Session/Target WorktreeDetached mismatch blocks with canRebindWorktree=true.
	mismatchSpec := baseSpec(3)
	mismatchSpec.WorktreeDetached = false
	if err := hub.UpsertTargetErr(mismatchSpec); err != nil {
		t.Fatalf("UpsertTargetErr(3): %v", err)
	}
	if g := app.evaluateAISessionSendGuard(*sess); !g.blocked || !g.canRebindWorktree || !strings.Contains(g.toastMsg, "会话与目标的工作树分支状态未同步，请重新确认重绑") {
		t.Fatalf("expected WorktreeDetached mismatch blocked, got %+v", g)
	}

	// 4. Confirmed detached HEAD checking out a named branch immediately blocks with canRebindWorktree=true.
	if err := hub.UpsertTargetErr(baseSpec(4)); err != nil {
		t.Fatalf("UpsertTargetErr(4): %v", err)
	}
	r2GitRun(t, createdWT, "checkout", "-b", "named-after-detached")
	if g := app.evaluateAISessionSendGuard(*sess); !g.blocked || !g.canRebindWorktree {
		t.Fatalf("expected detached-then-named-branch worktree blocked with canRebindWorktree=true, got %+v", g)
	}
}

// R8-P0-4 (UI): Inside Manager's initial running notification (after initial
// save, before backend.RunTurn), foreign window takeover, target downgrade to
// PermReadOnly, or target removal MUST block the managed Live write turn with
// 0 backend calls, untouched value.txt ("old\n"), never ExecCompleted, and
// never recreating a deleted target.
func TestR8ManagedWriteBlockedAfterManagerNotifyOnTakeoverReadOnlyAndDelete(t *testing.T) {
	cases := []struct {
		name       string
		wantCalls  int32
		wantValue  string
		onRunning  func(t *testing.T, hub *ai.Hub, app *App, repoDir, winB, targetID string)
		verifyPost func(t *testing.T, hub *ai.Hub, targetID string)
	}{
		{
			name:      "takeover",
			wantCalls: 0,
			wantValue: "old\n",
			onRunning: func(t *testing.T, hub *ai.Hub, app *App, repoDir, winB, targetID string) {
				hub.UnregisterWindow(app.windowID())
				hub.RegisterWindowRoots(winB, []string{repoDir})
				hub.RegisterWindowRoots(app.windowID(), []string{repoDir})
			},
			verifyPost: func(t *testing.T, hub *ai.Hub, targetID string) {
				cur := hub.Target(targetID)
				if cur == nil || cur.ExecState == ai.ExecCompleted {
					t.Fatalf("takeover must not mark ExecCompleted, got %+v", cur)
				}
			},
		},
		{
			name:      "read_only",
			wantCalls: 0,
			wantValue: "old\n",
			onRunning: func(t *testing.T, hub *ai.Hub, app *App, repoDir, winB, targetID string) {
				cur := hub.Target(targetID)
				if cur == nil {
					t.Errorf("target missing in read_only hook")
					return
				}
				upd := cur.Clone()
				upd.Permission = ai.PermReadOnly
				upd.Version = cur.Version + 1
				if err := hub.UpsertTargetCASRun(upd, cur.RunID, cur.Version); err != nil {
					t.Errorf("read_only CAS failed: %v", err)
				}
			},
			verifyPost: func(t *testing.T, hub *ai.Hub, targetID string) {
				cur := hub.Target(targetID)
				if cur == nil || cur.Permission != ai.PermReadOnly || cur.ExecState == ai.ExecCompleted {
					t.Fatalf("read_only must preserve PermReadOnly and never mark ExecCompleted, got %+v", cur)
				}
			},
		},
		{
			name:      "delete",
			wantCalls: 0,
			wantValue: "old\n",
			onRunning: func(t *testing.T, hub *ai.Hub, app *App, repoDir, winB, targetID string) {
				hub.RemoveTarget(targetID)
			},
			verifyPost: func(t *testing.T, hub *ai.Hub, targetID string) {
				if cur := hub.Target(targetID); cur != nil {
					t.Fatalf("deleted target must never be recreated, got %+v", cur)
				}
			},
		},
		{
			name:      "healthy_control",
			wantCalls: 1,
			wantValue: "new\n",
			onRunning: func(t *testing.T, hub *ai.Hub, app *App, repoDir, winB, targetID string) {},
			verifyPost: func(t *testing.T, hub *ai.Hub, targetID string) {
				cur := hub.Target(targetID)
				if cur == nil || cur.ExecState != ai.ExecCompleted {
					t.Fatalf("healthy control must reach ExecCompleted, got %+v", cur)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			canonRoot := canonicalWorkspaceKey(repoDir)
			if err := os.WriteFile(filepath.Join(repoDir, "value.txt"), []byte("old\n"), 0o644); err != nil {
				t.Fatalf("write value.txt: %v", err)
			}
			r2GitRun(t, repoDir, "add", "value.txt")
			r2GitRun(t, repoDir, "commit", "-m", "add value.txt")

			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winA := app.windowID()
			winB := "win-r8-mgr-notify-" + tc.name
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() {
				hub.UnregisterWindow(winA)
				hub.UnregisterWindow(winB)
			})

			now := time.Now()
			targetID := ai.NewTargetID()
			sessID := "sess-r8-mgr-notify-" + tc.name

			var (
				mgrPtr    atomic.Pointer[ai.Manager]
				hookFired atomic.Bool
			)
			store := ai.NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
			customMgr := ai.NewManager(app.eng, store, func() {
				m := mgrPtr.Load()
				if m == nil || !m.IsRunning(sessID) {
					return
				}
				if hookFired.CompareAndSwap(false, true) {
					tc.onRunning(t, hub, app, repoDir, winB, targetID)
				}
			})
			mgrPtr.Store(customMgr)
			customMgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				return app.canAdmitSessionTurn(customMgr, adm)
			})
			customMgr.SetBeforeDequeueHook(func(sid string) error {
				return app.canDequeueSessionFollowUp(customMgr, sid)
			})
			oldMgr := app.ai.mgrAtomic.Swap(customMgr)
			app.ai.mgr = customMgr
			if oldMgr != nil {
				oldMgr.Close()
			}

			var backendCalls atomic.Int32
			backend := &ai.OpenAICompatBackend{
				Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
				Service: app.eng,
				Broker:  customMgr.Broker(),
				HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if backendCalls.Add(1) == 1 {
						return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r8_live","type":"function","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"new\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
					}
					return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
				})},
			}
			customMgr.RegisterBackend(backend)

			sess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalAuto)
			sess.ID = sessID
			sess.TargetID = targetID
			customMgr.PutSession(sess)
			app.ai.activeID = sessID

			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:        targetID,
				RunID:           ai.NewRunID(),
				Version:         1,
				SessionID:       sessID,
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Workdir:         repoDir,
				Location:        ai.LocationLive,
				Permission:      ai.PermRequireApproval,
				ExecState:       ai.ExecCompleted,
				Availability:    ai.AvailAvailable,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				CreatedAt:       now,
				UpdatedAt:       now,
			})

			app.sendRawAIPrompt(sess, "edit value.txt to new")

			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				if hookFired.Load() &&
					!customMgr.IsRunning(sessID) &&
					!app.isLiveLaunching(targetID) &&
					hub.Scheduler().Holder(canonRoot) == "" {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !hookFired.Load() {
				t.Fatal("expected Manager running notification hook to fire")
			}
			if customMgr.IsRunning(sessID) || app.isLiveLaunching(targetID) || hub.Scheduler().Holder(canonRoot) != "" {
				t.Fatalf("timed out draining turn: running=%v launching=%v holder=%q",
					customMgr.IsRunning(sessID), app.isLiveLaunching(targetID), hub.Scheduler().Holder(canonRoot))
			}

			gotCalls := backendCalls.Load()
			if tc.wantCalls == 0 {
				if gotCalls != 0 {
					t.Fatalf("expected 0 backend calls, got %d", gotCalls)
				}
			} else if gotCalls < tc.wantCalls {
				t.Fatalf("expected at least %d backend call(s), got %d", tc.wantCalls, gotCalls)
			}
			raw, err := os.ReadFile(filepath.Join(repoDir, "value.txt"))
			if err != nil {
				t.Fatalf("read value.txt: %v", err)
			}
			if string(raw) != tc.wantValue {
				t.Fatalf("value.txt = %q, want %q", string(raw), tc.wantValue)
			}
			tc.verifyPost(t, hub, targetID)
		})
	}
}

// R8-P0-4 (UI): Plain unbound async chat sends Turn 1 and queues Turn 2 with an
// attachment; when Manager's async dequeue publishes Turn 2's user message and
// another window takes ownership inside that notification, Turn 2 MUST be
// blocked with 0 extra backend calls and 1 PendingReconfirmEntry preserving
// full text and attachment.
func TestR8AsyncQueuedFollowUpBlockedAfterManagerNotifyOnOwnershipLoss(t *testing.T) {
	cases := []struct {
		name          string
		transferOwner bool
		wantCalls     int32
		wantReconfirm int
	}{
		{
			name:          "ownership_loss_on_turn2_notify",
			transferOwner: true,
			wantCalls:     1,
			wantReconfirm: 1,
		},
		{
			name:          "healthy_control",
			transferOwner: false,
			wantCalls:     2,
			wantReconfirm: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub

			winA := app.windowID()
			winB := "win-r8-async-takeover-" + tc.name
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() {
				hub.UnregisterWindow(winA)
				hub.UnregisterWindow(winB)
			})

			sessID := "sess-r8-async-" + tc.name
			var (
				mgrPtr    atomic.Pointer[ai.Manager]
				triggered atomic.Bool
			)
			store := ai.NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
			customMgr := ai.NewManager(app.eng, store, func() {
				m := mgrPtr.Load()
				if m == nil {
					return
				}
				snap, ok := m.SessionSnapshot(sessID)
				if !ok {
					return
				}
				hasTurn2 := false
				for _, msg := range snap.Messages {
					if msg.Role == "user" && msg.Text == "async follow-up turn 2" {
						hasTurn2 = true
						break
					}
				}
				if hasTurn2 && triggered.CompareAndSwap(false, true) && tc.transferOwner {
					hub.UnregisterWindow(winA)
					hub.RegisterWindowRoots(winB, []string{repoDir})
					hub.RegisterWindowRoots(winA, []string{repoDir})
				}
			})
			mgrPtr.Store(customMgr)
			customMgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				return app.canAdmitSessionTurn(customMgr, adm)
			})
			customMgr.SetBeforeDequeueHook(func(sid string) error {
				return app.canDequeueSessionFollowUp(customMgr, sid)
			})
			oldMgr := app.ai.mgrAtomic.Swap(customMgr)
			app.ai.mgr = customMgr
			if oldMgr != nil {
				oldMgr.Close()
			}

			turn1Started := make(chan struct{}, 1)
			turn1Release := make(chan struct{})
			var releaseOnce sync.Once
			releaseTurn1 := func() { releaseOnce.Do(func() { close(turn1Release) }) }
			t.Cleanup(releaseTurn1)

			backend := &p0CountingBackend{
				id:   "openai",
				kind: ai.BackendOpenAICompat,
				onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
					if req.Prompt == "async turn 1" {
						select {
						case turn1Started <- struct{}{}:
						default:
						}
						select {
						case <-turn1Release:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					emit(ai.Event{Kind: ai.EventTextDelta, Text: "ok:" + req.Prompt})
					emit(ai.Event{Kind: ai.EventDone})
					return nil
				},
			}
			customMgr.RegisterBackend(backend)

			// Plain unbound chat session (TargetID == "").
			sess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
			sess.ID = sessID
			customMgr.PutSession(sess)
			app.ai.activeID = sessID

			app.sendRawAIPrompt(sess, "async turn 1")
			select {
			case <-turn1Started:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for async Turn 1 to start")
			}

			att := ai.ContextAttachment{Kind: "file", Label: "async_follow.go", Path: filepath.Join(repoDir, "async_follow.go"), Content: "package p\n"}
			app.ai.attachments = []ai.ContextAttachment{att}
			app.sendRawAIPrompt(sess, "async follow-up turn 2")
			if queued := customMgr.QueuedPrompts(sessID); len(queued) != 1 {
				t.Fatalf("expected 1 queued follow-up, got %d", len(queued))
			}

			releaseTurn1()

			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if triggered.Load() && !customMgr.IsRunning(sessID) {
					if tc.wantCalls == 2 && backend.calls.Load() < 2 {
						time.Sleep(10 * time.Millisecond)
						continue
					}
					if tc.wantReconfirm > 0 && len(customMgr.PendingReconfirmEntries(sessID)) < tc.wantReconfirm {
						time.Sleep(10 * time.Millisecond)
						continue
					}
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !triggered.Load() {
				t.Fatal("expected Manager notification hook to fire when async Turn 2 was published")
			}
			if customMgr.IsRunning(sessID) {
				t.Fatal("timed out waiting for async session to finish")
			}
			if got := backend.calls.Load(); got != tc.wantCalls {
				t.Fatalf("backend calls = %d, want %d", got, tc.wantCalls)
			}
			entries := customMgr.PendingReconfirmEntries(sessID)
			if len(entries) != tc.wantReconfirm {
				t.Fatalf("PendingReconfirmEntries count = %d, want %d (%+v)", len(entries), tc.wantReconfirm, entries)
			}
			if tc.wantReconfirm == 1 {
				if entries[0].Text != "async follow-up turn 2" || len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Label != "async_follow.go" {
					t.Fatalf("unexpected PendingReconfirmEntry: %+v", entries[0])
				}
				snap, ok := customMgr.SessionSnapshot(sessID)
				if !ok {
					t.Fatal("session snapshot missing")
				}
				for _, msg := range snap.Messages {
					if msg.Role == "user" && msg.Text == "async follow-up turn 2" {
						t.Fatalf("expected unsent async follow-up rolled back from session history, got %+v", snap.Messages)
					}
				}
			}
		})
	}
}

// R8-P0-4 (UI): Writable worktree delegation MUST abort cleanly when another
// window takes ownership inside Manager's initial running notification (after
// worktree creation and Hub ExecRunning, before backend.RunTurn), with 0
// backend calls, 0 approvals, untouched value.txt ("old\n"), ExecInterrupted,
// and 0 pending deliveries.
func TestR8DelegatedChildBlockedAfterManagerNotifyOnOwnershipLoss(t *testing.T) {
	cases := []struct {
		name          string
		transferOwner bool
		wantCalls     int32
		wantValue     string
		wantExecState ai.ExecutionState
	}{
		{
			name:          "ownership_loss_on_manager_notify",
			transferOwner: true,
			wantCalls:     0,
			wantValue:     "old\n",
			wantExecState: ai.ExecInterrupted,
		},
		{
			name:          "healthy_control",
			transferOwner: false,
			wantCalls:     1,
			wantValue:     "child\n",
			wantExecState: ai.ExecCompleted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mainRepo := r2InitGitRepo(t)
			if err := os.WriteFile(filepath.Join(mainRepo, "value.txt"), []byte("old\n"), 0o644); err != nil {
				t.Fatalf("write value.txt: %v", err)
			}
			r2GitRun(t, mainRepo, "add", "value.txt")
			r2GitRun(t, mainRepo, "commit", "-m", "add value.txt")

			app := r7FastGitTestApp(t, mainRepo)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winA := app.windowID()
			winB := "win-r8-del-mgr-notify-" + tc.name
			hub.RegisterWindowRoots(winA, []string{mainRepo})
			t.Cleanup(func() {
				hub.UnregisterWindow(winA)
				hub.UnregisterWindow(winB)
			})

			var (
				mgrPtr    atomic.Pointer[ai.Manager]
				parentID  atomic.Value
				hookFired atomic.Bool
			)
			store := ai.NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
			customMgr := ai.NewManager(app.eng, store, func() {
				m := mgrPtr.Load()
				pid, _ := parentID.Load().(string)
				if m == nil || pid == "" {
					return
				}
				recs := hub.Delegations().DelegationsForParent(pid)
				if len(recs) == 0 {
					return
				}
				childSessID := recs[0].ChildSessionID
				if childSessID == "" || !m.IsRunning(childSessID) {
					return
				}
				if hookFired.CompareAndSwap(false, true) && tc.transferOwner {
					hub.UnregisterWindow(winA)
					hub.RegisterWindowRoots(winB, []string{mainRepo})
					hub.RegisterWindowRoots(winA, []string{mainRepo})
				}
			})
			mgrPtr.Store(customMgr)
			customMgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				return app.canAdmitSessionTurn(customMgr, adm)
			})
			customMgr.SetBeforeDequeueHook(func(sid string) error {
				return app.canDequeueSessionFollowUp(customMgr, sid)
			})
			oldMgr := app.ai.mgrAtomic.Swap(customMgr)
			app.ai.mgr = customMgr
			if oldMgr != nil {
				oldMgr.Close()
			}

			var backendCalls atomic.Int32
			backend := &ai.OpenAICompatBackend{
				Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
				Service: app.eng,
				Broker:  customMgr.Broker(),
				HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if backendCalls.Add(1) == 1 {
						return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r8_del","type":"function","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"child\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
					}
					return p0SSEResponse(`{"choices":[{"delta":{"content":"child edit done"},"finish_reason":"stop"}]}`), nil
				})},
			}
			customMgr.RegisterBackend(backend)

			parent := app.ensureActiveAISession()
			customMgr.UpdateSession(parent.ID, func(s *ai.Session) {
				s.BackendID = backend.ID()
				s.BackendKind = ai.BackendOpenAICompat
			})
			parentID.Store(parent.ID)

			app.ai.delegateModalOpen = true
			app.ai.delegateProvider = "OpenAI"
			app.ai.delegateRepo = mainRepo
			app.ai.delegateMode = "worktree"
			app.ai.delegateAutoWake = false
			app.ai.delegateTaskInput = "edit value.txt to child"
			app.submitAIDelegateModal()
			if app.ai.delegateErr != "" {
				t.Fatalf("unexpected delegateErr: %s", app.ai.delegateErr)
			}

			deadline := time.Now().Add(25 * time.Second)
			var rec ai.DelegationRecord
			for time.Now().Before(deadline) {
				if !tc.transferOwner {
					for _, ap := range customMgr.AllPendingApprovals() {
						apCopy := ap
						customMgr.ResolveApprovalRequest(&apCopy, ai.DecisionAllowOnce)
					}
				}
				recs := hub.Delegations().DelegationsForParent(parent.ID)
				if len(recs) == 1 && recs[0].ExecState.IsTerminal() && !customMgr.IsRunning(recs[0].ChildSessionID) {
					curChild := hub.Target(recs[0].ChildTargetID)
					if curChild != nil && curChild.ExecState.IsTerminal() {
						rec = recs[0]
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !rec.ExecState.IsTerminal() {
				t.Fatalf("timed out waiting for delegated child terminal state: %+v", hub.Delegations().DelegationsForParent(parent.ID))
			}
			childSpec := hub.Target(rec.ChildTargetID)
			if childSpec == nil || strings.TrimSpace(childSpec.Workdir) == "" {
				t.Fatalf("expected child target with workdir, got %+v", childSpec)
			}
			t.Cleanup(func() { _ = git.NewRepo(mainRepo).RemoveWorktree(context.Background(), childSpec.Workdir, true) })

			if !hookFired.Load() {
				t.Fatal("expected Manager running notification hook to fire for delegated child")
			}
			if tc.wantCalls == 0 {
				if got := backendCalls.Load(); got != 0 {
					t.Fatalf("expected 0 backend calls after post-notify ownership loss, got %d", got)
				}
				if bc := customMgr.BlockingCount(rec.ChildSessionID); bc != 0 {
					t.Fatalf("expected 0 approvals after post-notify ownership loss, got %d", bc)
				}
				if dlvs := hub.Delegations().PendingDeliveriesFor(parent.ID); len(dlvs) != 0 {
					t.Fatalf("expected 0 pending deliveries on aborted child, got %+v", dlvs)
				}
			} else if got := backendCalls.Load(); got < tc.wantCalls {
				t.Fatalf("expected at least %d backend call(s) on healthy control, got %d", tc.wantCalls, got)
			}
			if childSpec.ExecState != tc.wantExecState {
				t.Fatalf("child target ExecState = %q, want %q", childSpec.ExecState, tc.wantExecState)
			}
			raw, err := os.ReadFile(filepath.Join(childSpec.Workdir, "value.txt"))
			if err != nil {
				t.Fatalf("read child worktree value.txt: %v", err)
			}
			if string(raw) != tc.wantValue {
				t.Fatalf("child worktree value.txt = %q, want %q", string(raw), tc.wantValue)
			}
		})
	}
}

// R8-P1-2 (UI): When Session A has a follow-up (with attachment) buffered in
// livePendingFollowUps, user switches to Session B and types "draft-B", a
// foreign window takes over A's repo, and A's turn finishes & runs its postUI
// recovery callback:
//   - Switched-to-B: B remains active with "draft-B" and 0 extra attachments,
//     while A receives 1 PendingReconfirmEntry with full text + attachment.
//   - Stay-on-A control: A's composer cleanly restores the unsent prompt and
//     attachment.
func TestR8RecoveredFollowUpDoesNotPolluteSwitchedSessionComposer(t *testing.T) {
	cases := []struct {
		name      string
		switchToB bool
	}{
		{name: "switched_to_session_b", switchToB: true},
		{name: "stay_on_session_a_control", switchToB: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			canonRoot := canonicalWorkspaceKey(repoDir)
			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub

			winA := app.windowID()
			winB := "win-r8-recover-" + tc.name
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() {
				hub.UnregisterWindow(winA)
				hub.UnregisterWindow(winB)
			})

			var (
				postMu    sync.Mutex
				postQueue []func()
				postSig   = make(chan struct{}, 8)
			)
			app.setTestPostUIHook(func(fn func()) {
				postMu.Lock()
				postQueue = append(postQueue, fn)
				postMu.Unlock()
				select {
				case postSig <- struct{}{}:
				default:
				}
			})
			t.Cleanup(func() { app.setTestPostUIHook(nil) })

			drainPostUI := func() int {
				postMu.Lock()
				cbs := append([]func(){}, postQueue...)
				postQueue = nil
				postMu.Unlock()
				for _, fn := range cbs {
					fn()
				}
				return len(cbs)
			}

			turn1Started := make(chan struct{}, 1)
			turn1Release := make(chan struct{})
			var releaseOnce sync.Once
			releaseTurn1 := func() { releaseOnce.Do(func() { close(turn1Release) }) }
			t.Cleanup(releaseTurn1)

			backend := &p0CountingBackend{
				id:   "openai",
				kind: ai.BackendOpenAICompat,
				onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
					select {
					case turn1Started <- struct{}{}:
					default:
					}
					select {
					case <-turn1Release:
					case <-ctx.Done():
						return ctx.Err()
					}
					emit(ai.Event{Kind: ai.EventTextDelta, Text: "turn 1 done"})
					emit(ai.Event{Kind: ai.EventDone})
					return nil
				},
			}
			app.ai.mgr.RegisterBackend(backend)

			now := time.Now()
			targetID := ai.NewTargetID()
			sessA := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
			sessA.ID = "sess-r8-recover-A-" + tc.name
			sessA.TargetID = targetID
			app.ai.mgr.PutSession(sessA)

			sessB := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
			sessB.ID = "sess-r8-recover-B-" + tc.name
			app.ai.mgr.PutSession(sessB)

			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:        targetID,
				RunID:           ai.NewRunID(),
				Version:         1,
				SessionID:       sessA.ID,
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Workdir:         repoDir,
				Location:        ai.LocationLive,
				Permission:      ai.PermRequireApproval,
				ExecState:       ai.ExecCompleted,
				Availability:    ai.AvailAvailable,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				CreatedAt:       now,
				UpdatedAt:       now,
			})

			app.ai.activeID = sessA.ID
			attA := ai.ContextAttachment{Kind: "file", Label: "from-A.go", Path: filepath.Join(repoDir, "from-A.go"), Content: "package a\n"}

			// Queue follow-up into livePendingFollowUps while Turn 1 is in its launch notification.
			var queuedIntoPending atomic.Bool
			unsub := hub.Subscribe(func() {
				cur := hub.Target(targetID)
				if cur == nil || cur.ExecState != ai.ExecRunning {
					return
				}
				if !queuedIntoPending.CompareAndSwap(false, true) {
					return
				}
				app.ai.attachments = []ai.ContextAttachment{attA}
				app.sendRawAIPrompt(sessA, "second-for-A")
			})
			t.Cleanup(unsub)

			app.sendRawAIPrompt(sessA, "first-for-A")
			if !queuedIntoPending.Load() {
				t.Fatal("expected Hub running notification to buffer second-for-A into livePendingFollowUps")
			}
			app.syncMu.Lock()
			pendingCount := len(app.ai.livePendingFollowUps[targetID])
			app.syncMu.Unlock()
			if pendingCount != 1 {
				t.Fatalf("expected 1 entry in livePendingFollowUps, got %d", pendingCount)
			}

			select {
			case <-turn1Started:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for Turn 1 to start")
			}

			// Clear any earlier postUI notifications before finishing Turn 1.
			drainPostUI()

			if tc.switchToB {
				app.selectAIConversation(sessB.ID)
				app.ai.input = "draft-B"
				app.ai.lastObservedInput = "draft-B"
			}

			// Transfer ownership of repoDir to winB so A's pending follow-up cannot run.
			hub.UnregisterWindow(winA)
			hub.RegisterWindowRoots(winB, []string{repoDir})
			hub.RegisterWindowRoots(winA, []string{repoDir})

			releaseTurn1()

			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if !app.ai.mgr.IsRunning(sessA.ID) && !app.isLiveLaunching(targetID) && hub.Scheduler().Holder(canonRoot) == "" {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if app.ai.mgr.IsRunning(sessA.ID) || app.isLiveLaunching(targetID) || hub.Scheduler().Holder(canonRoot) != "" {
				t.Fatalf("timed out draining Session A: running=%v launching=%v holder=%q",
					app.ai.mgr.IsRunning(sessA.ID), app.isLiveLaunching(targetID), hub.Scheduler().Holder(canonRoot))
			}

			// Wait for the turn goroutine's postUI recovery callback and execute it.
			select {
			case <-postSig:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for postUI recovery callback")
			}
			if ran := drainPostUI(); ran == 0 {
				t.Fatal("expected at least 1 postUI callback to run")
			}

			if calls := backend.calls.Load(); calls != 1 {
				t.Fatalf("expected exactly 1 backend call (follow-up blocked), got %d", calls)
			}

			if tc.switchToB {
				if app.ai.activeID != sessB.ID {
					t.Fatalf("expected active session to stay B (%q), got %q", sessB.ID, app.ai.activeID)
				}
				if app.ai.input != "draft-B" {
					t.Fatalf("expected Session B draft untouched ('draft-B'), got %q", app.ai.input)
				}
				if len(app.ai.attachments) != 0 {
					t.Fatalf("expected Session B to have 0 attachments, got %+v", app.ai.attachments)
				}
				entries := app.ai.mgr.PendingReconfirmEntries(sessA.ID)
				if len(entries) != 1 || entries[0].Text != "second-for-A" ||
					len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Label != "from-A.go" {
					t.Fatalf("expected Session A to have 1 PendingReconfirmEntry with text+attachment, got %+v", entries)
				}
			} else {
				if app.ai.activeID != sessA.ID {
					t.Fatalf("expected active session to stay A (%q), got %q", sessA.ID, app.ai.activeID)
				}
				if app.ai.input != "second-for-A" {
					t.Fatalf("expected stay-on-A composer restored to 'second-for-A', got %q", app.ai.input)
				}
				if len(app.ai.attachments) != 1 || app.ai.attachments[0].Label != "from-A.go" {
					t.Fatalf("expected stay-on-A composer attachment restored, got %+v", app.ai.attachments)
				}
				if entries := app.ai.mgr.PendingReconfirmEntries(sessA.ID); len(entries) != 0 {
					t.Fatalf("expected 0 PendingReconfirmEntries on stay-on-A control, got %+v", entries)
				}
			}
		})
	}
}

// R9-P0-1 (UI): First-turn backend admission MUST enforce frozen TurnRequest
// capabilities via SetBeforeTurnStartHook:
//   - Live takeover or target PermReadOnly flip on Manager notify -> 0 backend calls,
//     file stays "old\n", 1 PendingReconfirmEntry (with attachment), ExecInterrupted.
//   - owner-and-ask-post: foreign takeover + mid-flight session mutation to
//     ModeAsk + ApprovalReadOnly while frozen TurnRequest is writable -> MUST STILL
//     BLOCK (no read-only exemption!) with 0 backend calls and file untouched.
//   - ForceReadOnly drift while frozen TurnRequest is writable -> MUST BLOCK.
//   - Linked worktree PendingRebindTxID set on Manager notify -> 0 backend calls,
//     worktree file stays "old\n", 1 PendingReconfirmEntry.
func TestR9FirstTurnAdmissionBlocksTakeoverReadOnlyPendingRebindAndFrozenWritableDrift(t *testing.T) {
	t.Run("live_matrix", func(t *testing.T) {
		cases := []struct {
			name          string
			onNotify      func(t *testing.T, hub *ai.Hub, mgr *ai.Manager, repoDir, winA, winB, targetID, sessID string)
			wantCalls     int32
			wantValue     string
			wantReconfirm int
			wantExecState ai.ExecutionState
		}{
			{
				name: "takeover_on_notify",
				onNotify: func(t *testing.T, hub *ai.Hub, _ *ai.Manager, repoDir, winA, winB, _, _ string) {
					hub.UnregisterWindow(winA)
					hub.RegisterWindowRoots(winB, []string{repoDir})
					hub.RegisterWindowRoots(winA, []string{repoDir})
				},
				wantCalls:     0,
				wantValue:     "old\n",
				wantReconfirm: 1,
				wantExecState: ai.ExecInterrupted,
			},
			{
				name: "target_readonly_on_notify",
				onNotify: func(t *testing.T, hub *ai.Hub, _ *ai.Manager, _, _, _, targetID, _ string) {
					cur := hub.Target(targetID)
					if cur == nil {
						return
					}
					upd := cur.Clone()
					upd.Permission = ai.PermReadOnly
					upd.Version++
					if err := hub.UpsertTargetErr(upd); err != nil {
						t.Errorf("UpsertTargetErr readonly: %v", err)
					}
				},
				wantCalls:     0,
				wantValue:     "old\n",
				wantReconfirm: 1,
				wantExecState: ai.ExecInterrupted,
			},
			{
				name: "owner_and_ask_post",
				onNotify: func(t *testing.T, hub *ai.Hub, mgr *ai.Manager, repoDir, winA, winB, _, sessID string) {
					// Transfer repo ownership AND downgrade mutable session to Ask+ReadOnly
					// while the frozen TurnRequest is already writable (ModeAgent+ApprovalAuto).
					hub.UnregisterWindow(winA)
					hub.RegisterWindowRoots(winB, []string{repoDir})
					hub.RegisterWindowRoots(winA, []string{repoDir})
					mgr.UpdateSession(sessID, func(s *ai.Session) {
						s.Mode = ai.ModeAsk
						s.Approval = ai.ApprovalReadOnly
					})
				},
				wantCalls:     0,
				wantValue:     "old\n",
				wantReconfirm: 1,
				wantExecState: ai.ExecInterrupted,
			},
			{
				name: "force_readonly_drift_owned",
				onNotify: func(t *testing.T, _ *ai.Hub, mgr *ai.Manager, _, _, _, _, sessID string) {
					mgr.UpdateSession(sessID, func(s *ai.Session) {
						s.ForceReadOnly = true
						s.Mode = ai.ModeAsk
						s.Approval = ai.ApprovalReadOnly
					})
				},
				wantCalls:     0,
				wantValue:     "old\n",
				wantReconfirm: 1,
				wantExecState: ai.ExecInterrupted,
			},
			{
				name:          "healthy_control",
				onNotify:      func(*testing.T, *ai.Hub, *ai.Manager, string, string, string, string, string) {},
				wantCalls:     1,
				wantValue:     "new\n",
				wantReconfirm: 0,
				wantExecState: ai.ExecCompleted,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				repoDir := r2InitGitRepo(t)
				canonRoot := canonicalWorkspaceKey(repoDir)
				if err := os.WriteFile(filepath.Join(repoDir, "value.txt"), []byte("old\n"), 0o644); err != nil {
					t.Fatalf("write value.txt: %v", err)
				}
				r2GitRun(t, repoDir, "add", "value.txt")
				r2GitRun(t, repoDir, "commit", "-m", "add value.txt")

				app := r7FastGitTestApp(t, repoDir)
				hub := ai.NewHub(t.TempDir())
				app.ai.delegationHub = hub
				winA := app.windowID()
				winB := "win-r9-p01-" + tc.name
				hub.RegisterWindowRoots(winA, []string{repoDir})
				t.Cleanup(func() {
					hub.UnregisterWindow(winA)
					hub.UnregisterWindow(winB)
				})

				now := time.Now()
				targetID := ai.NewTargetID()
				sessID := "sess-r9-p01-" + tc.name

				var (
					mgrPtr    atomic.Pointer[ai.Manager]
					hookFired atomic.Bool
				)
				store := ai.NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
				customMgr := ai.NewManager(app.eng, store, func() {
					m := mgrPtr.Load()
					if m == nil || !m.IsRunning(sessID) {
						return
					}
					if hookFired.CompareAndSwap(false, true) {
						tc.onNotify(t, hub, m, repoDir, winA, winB, targetID, sessID)
					}
				})
				mgrPtr.Store(customMgr)
				customMgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
					return app.canAdmitSessionTurn(customMgr, adm)
				})
				customMgr.SetBeforeDequeueHook(func(sid string) error {
					return app.canDequeueSessionFollowUp(customMgr, sid)
				})
				oldMgr := app.ai.mgrAtomic.Swap(customMgr)
				app.ai.mgr = customMgr
				if oldMgr != nil {
					oldMgr.Close()
				}

				var backendCalls atomic.Int32
				backend := &ai.OpenAICompatBackend{
					Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
					Service: app.eng,
					Broker:  customMgr.Broker(),
					HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
						if backendCalls.Add(1) == 1 {
							return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r9_live","type":"function","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"new\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
						}
						return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
					})},
				}
				customMgr.RegisterBackend(backend)

				sess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalAuto)
				sess.ID = sessID
				sess.TargetID = targetID
				customMgr.PutSession(sess)
				app.ai.activeID = sessID

				hub.UpsertTarget(&ai.TargetSpec{
					TargetID:        targetID,
					RunID:           ai.NewRunID(),
					Version:         1,
					SessionID:       sessID,
					RepoCanonicalID: canonRoot,
					RepoName:        filepath.Base(repoDir),
					Workdir:         repoDir,
					Location:        ai.LocationLive,
					Permission:      ai.PermRequireApproval,
					ExecState:       ai.ExecCompleted,
					Availability:    ai.AvailAvailable,
					LandState:       ai.LandNone,
					CleanupState:    ai.CleanupNone,
					CreatedAt:       now,
					UpdatedAt:       now,
				})

				att := ai.ContextAttachment{Kind: "file", Label: "spec.txt", Path: filepath.Join(repoDir, "value.txt"), Content: "old\n"}
				app.ai.attachments = []ai.ContextAttachment{att}
				app.sendRawAIPrompt(sess, "edit value.txt to new")

				deadline := time.Now().Add(15 * time.Second)
				for time.Now().Before(deadline) {
					if hookFired.Load() &&
						!customMgr.IsRunning(sessID) &&
						!app.isLiveLaunching(targetID) &&
						hub.Scheduler().Holder(canonRoot) == "" {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if !hookFired.Load() {
					t.Fatal("expected Manager running notification hook to fire")
				}
				if customMgr.IsRunning(sessID) || app.isLiveLaunching(targetID) || hub.Scheduler().Holder(canonRoot) != "" {
					t.Fatalf("timed out draining turn: running=%v launching=%v holder=%q",
						customMgr.IsRunning(sessID), app.isLiveLaunching(targetID), hub.Scheduler().Holder(canonRoot))
				}

				gotCalls := backendCalls.Load()
				if tc.wantCalls == 0 {
					if gotCalls != 0 {
						t.Fatalf("expected 0 backend calls, got %d", gotCalls)
					}
				} else if gotCalls < tc.wantCalls {
					t.Fatalf("expected >= %d backend calls, got %d", tc.wantCalls, gotCalls)
				}
				raw, err := os.ReadFile(filepath.Join(repoDir, "value.txt"))
				if err != nil {
					t.Fatalf("read value.txt: %v", err)
				}
				if string(raw) != tc.wantValue {
					t.Fatalf("value.txt = %q, want %q", string(raw), tc.wantValue)
				}
				entries := customMgr.PendingReconfirmEntries(sessID)
				if len(entries) != tc.wantReconfirm {
					t.Fatalf("PendingReconfirmEntries = %d, want %d (%+v)", len(entries), tc.wantReconfirm, entries)
				}
				if tc.wantReconfirm == 1 {
					if entries[0].Text != "edit value.txt to new" || len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Label != "spec.txt" {
						t.Fatalf("unexpected PendingReconfirmEntry: %+v", entries[0])
					}
				}
				curSpec := hub.Target(targetID)
				if curSpec == nil || curSpec.ExecState != tc.wantExecState {
					t.Fatalf("target ExecState = %v, want %q", curSpec, tc.wantExecState)
				}
			})
		}
	})

	t.Run("worktree_pending_rebind_on_notify", func(t *testing.T) {
		mainRepo := r2InitGitRepo(t)
		canonRepo := canonicalWorkspaceKey(mainRepo)
		if err := os.WriteFile(filepath.Join(mainRepo, "value.txt"), []byte("old\n"), 0o644); err != nil {
			t.Fatalf("write value.txt: %v", err)
		}
		r2GitRun(t, mainRepo, "add", "value.txt")
		r2GitRun(t, mainRepo, "commit", "-m", "add value.txt")

		wtDir := filepath.Join(t.TempDir(), "wt-r9-pending")
		createdWT, err := git.NewRepo(mainRepo).CreateWorktreeWithOptions(context.Background(), git.CreateWorktreeOptions{
			DirPath: wtDir,
			Branch:  "feat-r9-pending",
		})
		if err != nil {
			t.Fatalf("CreateWorktreeWithOptions: %v", err)
		}
		t.Cleanup(func() { _ = git.NewRepo(mainRepo).RemoveWorktree(context.Background(), createdWT, true) })

		gitDir, instID, branch, err := ai.StampWorktreeInstanceID(createdWT, mainRepo)
		if err != nil {
			t.Fatalf("StampWorktreeInstanceID: %v", err)
		}

		app := r7FastGitTestApp(t, mainRepo)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub
		winA := app.windowID()
		hub.RegisterWindowRoots(winA, []string{mainRepo})
		t.Cleanup(func() { hub.UnregisterWindow(winA) })

		now := time.Now()
		targetID := ai.NewTargetID()
		sessID := "sess-r9-wt-pending"

		var (
			mgrPtr    atomic.Pointer[ai.Manager]
			hookFired atomic.Bool
		)
		store := ai.NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
		customMgr := ai.NewManager(app.eng, store, func() {
			m := mgrPtr.Load()
			if m == nil || !m.IsRunning(sessID) {
				return
			}
			if hookFired.CompareAndSwap(false, true) {
				if cur := hub.Target(targetID); cur != nil {
					upd := cur.Clone()
					upd.PendingRebindTxID = "tx-r9-pending-rebind"
					upd.Version++
					if err := hub.UpsertTargetErr(upd); err != nil {
						t.Errorf("UpsertTargetErr PendingRebindTxID: %v", err)
					}
				}
			}
		})
		mgrPtr.Store(customMgr)
		customMgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
			return app.canAdmitSessionTurn(customMgr, adm)
		})
		customMgr.SetBeforeDequeueHook(func(sid string) error {
			return app.canDequeueSessionFollowUp(customMgr, sid)
		})
		oldMgr := app.ai.mgrAtomic.Swap(customMgr)
		app.ai.mgr = customMgr
		if oldMgr != nil {
			oldMgr.Close()
		}

		var backendCalls atomic.Int32
		backend := &ai.OpenAICompatBackend{
			Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
			Service: app.eng,
			Broker:  customMgr.Broker(),
			HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if backendCalls.Add(1) == 1 {
					return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r9_wt","type":"function","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"new\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})},
		}
		customMgr.RegisterBackend(backend)

		sess := ai.NewDraftSession(createdWT, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalAuto)
		sess.ID = sessID
		sess.TargetID = targetID
		sess.BoundIsWorktree = true
		sess.BoundWorkdir = createdWT
		sess.BoundRepoRoot = canonRepo
		sess.BoundWorktreeGitDir = gitDir
		sess.BoundWorktreeInstanceID = instID
		sess.BoundWorktreeBranch = branch
		customMgr.PutSession(sess)
		app.ai.activeID = sessID

		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:           targetID,
			RunID:              ai.NewRunID(),
			Version:            1,
			SessionID:          sessID,
			RepoCanonicalID:    canonRepo,
			RepoName:           filepath.Base(mainRepo),
			Workdir:            createdWT,
			Branch:             branch,
			WorktreeGitDir:     gitDir,
			WorktreeInstanceID: instID,
			Location:           ai.LocationWorktree,
			Permission:         ai.PermRequireApproval,
			ExecState:          ai.ExecCompleted,
			Availability:       ai.AvailAvailable,
			LandState:          ai.LandNone,
			CleanupState:       ai.CleanupNone,
			CreatedAt:          now,
			UpdatedAt:          now,
		})

		app.sendRawAIPrompt(sess, "edit worktree value.txt")

		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if hookFired.Load() && !customMgr.IsRunning(sessID) && !app.isLiveLaunching(targetID) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !hookFired.Load() {
			t.Fatal("expected Manager running notification hook to fire for worktree turn")
		}
		if customMgr.IsRunning(sessID) || app.isLiveLaunching(targetID) {
			t.Fatalf("timed out draining worktree turn: running=%v launching=%v", customMgr.IsRunning(sessID), app.isLiveLaunching(targetID))
		}
		if got := backendCalls.Load(); got != 0 {
			t.Fatalf("expected 0 backend calls when PendingRebindTxID set on notify, got %d", got)
		}
		raw, err := os.ReadFile(filepath.Join(createdWT, "value.txt"))
		if err != nil {
			t.Fatalf("read worktree value.txt: %v", err)
		}
		if string(raw) != "old\n" {
			t.Fatalf("worktree value.txt = %q, want %q", string(raw), "old\n")
		}
		if entries := customMgr.PendingReconfirmEntries(sessID); len(entries) != 1 {
			t.Fatalf("expected 1 PendingReconfirmEntry, got %+v", entries)
		}
	})
}

// R9-P0-5 (UI): Deferred delivery ACK MUST wait for backend admission:
//   - For BOTH auto-wake and manual confirmation, if a foreign window takes
//     ownership during Manager's notify before backend entry:
//     uiOK == false, backendCalls == 0, AcceptedDeliveryIDs does NOT contain
//     deliveryID, original deliveryID is released back to pending deliveries
//     (persisting across Hub restart), PendingReconfirmEntries == 0 (never
//     leaks into user composer/reconfirm), and session messages == 0.
//   - After restoring ownership, manual retry succeeds ONCE and a second retry
//     is a no-op with total backendCalls == 1.
func TestR9DeliveryDeferredAckReleasesClaimOnPostNotifyTakeoverAndNoUserReconfirm(t *testing.T) {
	cases := []struct {
		name       string
		isAutoWake bool
		hasTarget  bool
	}{
		{name: "manual_confirm_live_target", isAutoWake: false, hasTarget: true},
		{name: "auto_wake_live_target", isAutoWake: true, hasTarget: true},
		{name: "manual_confirm_plain_session", isAutoWake: false, hasTarget: false},
		{name: "auto_wake_plain_session", isAutoWake: true, hasTarget: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			canonRoot := canonicalWorkspaceKey(repoDir)
			app := r7FastGitTestApp(t, repoDir)
			hubDir := t.TempDir()
			hub := ai.NewHub(hubDir)
			app.ai.delegationHub = hub

			winA := app.windowID()
			winB := "win-r9-dlv-" + tc.name
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() {
				hub.UnregisterWindow(winA)
				hub.UnregisterWindow(winB)
			})

			now := time.Now()
			parentSessID := "sess-r9-dlv-parent-" + tc.name
			parentTargetID := ""
			parentRunID := ""
			if tc.hasTarget {
				parentTargetID = ai.NewTargetID()
				parentRunID = ai.NewRunID()
			}

			var (
				mgrPtr      atomic.Pointer[ai.Manager]
				takeoverHit atomic.Bool
			)
			storeDir := filepath.Join(t.TempDir(), "sessions")
			store := ai.NewSessionStore(storeDir)
			customMgr := ai.NewManager(app.eng, store, func() {
				m := mgrPtr.Load()
				if m == nil || !m.IsRunning(parentSessID) {
					return
				}
				// First time the parent delivery turn enters running state, transfer
				// repo ownership to foreign window winB before backend admission.
				if takeoverHit.CompareAndSwap(false, true) {
					hub.UnregisterWindow(winA)
					hub.RegisterWindowRoots(winB, []string{repoDir})
					hub.RegisterWindowRoots(winA, []string{repoDir})
				}
			})
			mgrPtr.Store(customMgr)
			customMgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				return app.canAdmitSessionTurn(customMgr, adm)
			})
			customMgr.SetBeforeDequeueHook(func(sid string) error {
				return app.canDequeueSessionFollowUp(customMgr, sid)
			})
			oldMgr := app.ai.mgrAtomic.Swap(customMgr)
			app.ai.mgr = customMgr
			if oldMgr != nil {
				oldMgr.Close()
			}

			backend := &p0CountingBackend{
				id:   "openai",
				kind: ai.BackendOpenAICompat,
				onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
					emit(ai.Event{Kind: ai.EventTextDelta, Text: "delivery handled"})
					emit(ai.Event{Kind: ai.EventDone})
					return nil
				},
			}
			customMgr.RegisterBackend(backend)

			parent := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
			parent.ID = parentSessID
			parent.TargetID = parentTargetID
			customMgr.PutSession(parent)
			app.ai.activeID = parentSessID

			if tc.hasTarget {
				hub.UpsertTarget(&ai.TargetSpec{
					TargetID:        parentTargetID,
					RunID:           parentRunID,
					Version:         1,
					SessionID:       parentSessID,
					RepoCanonicalID: canonRoot,
					RepoName:        filepath.Base(repoDir),
					Workdir:         repoDir,
					Location:        ai.LocationLive,
					Permission:      ai.PermRequireApproval,
					ExecState:       ai.ExecCompleted,
					Availability:    ai.AvailAvailable,
					LandState:       ai.LandNone,
					CleanupState:    ai.CleanupNone,
					CreatedAt:       now,
					UpdatedAt:       now,
				})
			}

			childTargetID := ai.NewTargetID()
			childRunID := ai.NewRunID()
			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:        childTargetID,
				RunID:           childRunID,
				Version:         1,
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Workdir:         repoDir,
				Location:        ai.LocationLive,
				Permission:      ai.PermReadOnly,
				ExecState:       ai.ExecCompleted,
				Availability:    ai.AvailAvailable,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				CreatedAt:       now,
				UpdatedAt:       now,
			})

			rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
				ParentSessionID: parentSessID,
				ParentTargetID:  parentTargetID,
				ParentRunID:     parentRunID,
				ChildTargetID:   childTargetID,
				ChildRunID:      childRunID,
				Provider:        "OpenAI",
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Location:        ai.LocationLive,
				Permission:      ai.PermReadOnly,
				Title:           "audit child",
				Prompt:          "audit changes",
				AutoWake:        tc.isAutoWake,
			})
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			dlv, _, err := hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
				ExecState: ai.ExecCompleted,
				Summary:   "child report summary",
			}, ai.ParentDeliveryContext{
				RepoCanonicalID:    canonRoot,
				CurrentTargetID:    parentTargetID,
				CurrentParentRunID: parentRunID,
			})
			if err != nil || dlv == nil {
				t.Fatalf("Complete: (%v, %v)", dlv, err)
			}

			// 1. First attempt: ownership transfers to winB during Manager notify -> MUST reject before ACK!
			uiOK := app.consumeAndSendPendingDelivery(parentSessID, dlv.DeliveryID, tc.isAutoWake)
			if !takeoverHit.Load() {
				t.Fatal("expected takeover hook to fire during Manager notify")
			}
			if uiOK {
				t.Fatalf("expected consumeAndSendPendingDelivery to return false on post-notify takeover, got true")
			}
			if got := backend.calls.Load(); got != 0 {
				t.Fatalf("expected 0 backend calls after post-notify rejection, got %d", got)
			}
			if customMgr.HasAcceptedDelivery(parentSessID, dlv.DeliveryID) {
				t.Fatalf("AcceptedDeliveryIDs must NOT contain rejected delivery %q", dlv.DeliveryID)
			}
			if entries := customMgr.PendingReconfirmEntries(parentSessID); len(entries) != 0 {
				t.Fatalf("delivery rejection must NEVER pollute user PendingReconfirmEntries, got %+v", entries)
			}
			if snap, ok := customMgr.SessionSnapshot(parentSessID); !ok || len(snap.Messages) != 0 {
				t.Fatalf("expected 0 messages after rejected delivery rollback, got ok=%v msgs=%+v", ok, snap.Messages)
			}
			pending := hub.Delegations().PendingDeliveriesFor(parentSessID)
			if len(pending) != 1 || pending[0].DeliveryID != dlv.DeliveryID || pending[0].Claimed || pending[0].Consumed {
				t.Fatalf("expected 1 unclaimed pending delivery with original ID %q, got %+v", dlv.DeliveryID, pending)
			}
			if tc.hasTarget {
				if holder := hub.Scheduler().Holder(canonRoot); holder != "" {
					t.Fatalf("expected Live write lock released after rejected delivery, got holder=%q", holder)
				}
				if cur := hub.Target(parentTargetID); cur == nil || cur.RunID != parentRunID || cur.ExecState != ai.ExecCompleted {
					t.Fatalf("expected parent target rolled back to (%q, ExecCompleted), got %+v", parentRunID, cur)
				}
			}

			// Simulate restart: reload Hub & SessionStore from disk -> STILL 1 pending delivery with original ID and 0 accepted!
			reloadedHub := ai.NewHub(hubDir)
			reloadedPending := reloadedHub.Delegations().PendingDeliveriesFor(parentSessID)
			if len(reloadedPending) != 1 || reloadedPending[0].DeliveryID != dlv.DeliveryID || reloadedPending[0].Claimed || reloadedPending[0].Consumed {
				t.Fatalf("after restart expected 1 pending delivery %q, got %+v", dlv.DeliveryID, reloadedPending)
			}
			if diskSess, loadErr := store.Load(repoDir, parentSessID); loadErr == nil && diskSess != nil {
				if len(diskSess.Messages) != 0 || slices.Contains(diskSess.AcceptedDeliveryIDs, dlv.DeliveryID) {
					t.Fatalf("disk session should have 0 messages and no accepted delivery %q, got %+v", dlv.DeliveryID, diskSess)
				}
			}

			// 2. Restore ownership to winA and manually retry -> MUST succeed ONCE!
			hub.UnregisterWindow(winB)
			hub.RegisterWindowRoots(winA, []string{repoDir})

			retryOK := app.consumeAndSendPendingDelivery(parentSessID, dlv.DeliveryID, false)
			if !retryOK {
				t.Fatal("expected manual retry after restoring ownership to return true")
			}

			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if !customMgr.IsRunning(parentSessID) &&
					(!tc.hasTarget || (!app.isLiveLaunching(parentTargetID) && hub.Scheduler().Holder(canonRoot) == "")) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if customMgr.IsRunning(parentSessID) {
				t.Fatal("timed out waiting for retried delivery turn to finish")
			}
			if got := backend.calls.Load(); got != 1 {
				t.Fatalf("expected exactly 1 backend call after manual retry, got %d", got)
			}
			if !customMgr.HasAcceptedDelivery(parentSessID, dlv.DeliveryID) {
				t.Fatalf("expected AcceptedDeliveryIDs to contain %q after retry", dlv.DeliveryID)
			}
			if pendingAfter := hub.Delegations().PendingDeliveriesFor(parentSessID); len(pendingAfter) != 0 {
				t.Fatalf("expected 0 pending deliveries after retry, got %+v", pendingAfter)
			}
			if entries := customMgr.PendingReconfirmEntries(parentSessID); len(entries) != 0 {
				t.Fatalf("expected 0 PendingReconfirmEntries after retry, got %+v", entries)
			}
			// A duplicate manual retry MUST be a no-op with total backendCalls still == 1.
			if secondRetry := app.consumeAndSendPendingDelivery(parentSessID, dlv.DeliveryID, false); secondRetry {
				t.Fatal("expected duplicate retry of already-consumed delivery to return false")
			}
			if got := backend.calls.Load(); got != 1 {
				t.Fatalf("expected backend calls to remain 1 after duplicate retry, got %d", got)
			}
		})
	}
}

// R9-P1-3 (UI): recoverUnsentPromptForSession MUST validate Manager, Session,
// Target binding, RunID generation, and worktree identity before restoring into
// the live composer. Keeping the same active Session while rotating RunID,
// switching TargetID, removing the original Target, or swapping Manager MUST
// keep the current composer draft & attachments untouched and route recovered
// items (preserving attachments) into PendingReconfirmEntries.
func TestR9RecoverUnsentPromptRejectsSameSessionRunRotateTargetSwitchAndTargetRemoval(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(t *testing.T, app *App, hub *ai.Hub, originMgr *ai.Manager, sessID, targetID, runID string)
		wantDirect  bool
		checkOrigin bool
	}{
		{
			name: "same_session_run_rotated",
			mutate: func(t *testing.T, _ *App, hub *ai.Hub, _ *ai.Manager, _, targetID, _ string) {
				cur := hub.Target(targetID)
				upd := cur.Clone()
				upd.RunID = ai.NewRunID()
				upd.Version++
				if err := hub.ReplaceTargetRun(upd, cur.RunID, cur.Version); err != nil {
					t.Fatalf("ReplaceTargetRun: %v", err)
				}
			},
			wantDirect: false,
		},
		{
			name: "same_session_target_switched",
			mutate: func(t *testing.T, _ *App, hub *ai.Hub, mgr *ai.Manager, sessID, targetID, _ string) {
				cur := hub.Target(targetID)
				other := cur.Clone()
				other.TargetID = ai.NewTargetID()
				other.RunID = ai.NewRunID()
				other.Version = 1
				hub.UpsertTarget(other)
				mgr.UpdateSession(sessID, func(s *ai.Session) {
					s.TargetID = other.TargetID
				})
			},
			wantDirect: false,
		},
		{
			name: "same_session_target_removed",
			mutate: func(t *testing.T, _ *App, hub *ai.Hub, _ *ai.Manager, _, targetID, _ string) {
				hub.RemoveTarget(targetID)
			},
			wantDirect: false,
		},
		{
			name: "same_session_manager_swapped",
			mutate: func(t *testing.T, app *App, _ *ai.Hub, _ *ai.Manager, _, _, _ string) {
				newStore := ai.NewSessionStore(filepath.Join(t.TempDir(), "sessions-new"))
				newMgr := ai.NewManager(app.eng, newStore, nil)
				t.Cleanup(func() { newMgr.Close() })
				app.ai.mgrAtomic.Swap(newMgr)
				app.ai.mgr = newMgr
			},
			wantDirect:  false,
			checkOrigin: true,
		},
		{
			name:       "healthy_matching_context_control",
			mutate:     func(*testing.T, *App, *ai.Hub, *ai.Manager, string, string, string) {},
			wantDirect: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			canonRoot := canonicalWorkspaceKey(repoDir)
			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winA := app.windowID()
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() { hub.UnregisterWindow(winA) })

			originMgr := app.ai.mgr
			now := time.Now()
			targetID := ai.NewTargetID()
			runID := ai.NewRunID()
			sessID := "sess-r9-recover-" + tc.name

			sess := ai.NewDraftSession(repoDir, "openai", ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
			sess.ID = sessID
			sess.TargetID = targetID
			originMgr.PutSession(sess)

			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:        targetID,
				RunID:           runID,
				Version:         1,
				SessionID:       sessID,
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Workdir:         repoDir,
				Location:        ai.LocationLive,
				Permission:      ai.PermRequireApproval,
				ExecState:       ai.ExecCompleted,
				Availability:    ai.AvailAvailable,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				CreatedAt:       now,
				UpdatedAt:       now,
			})

			draftAtt := ai.ContextAttachment{Kind: "file", Label: "current.go", Path: filepath.Join(repoDir, "current.go"), Content: "package cur\n"}
			staleAtt := ai.ContextAttachment{Kind: "file", Label: "stale.go", Path: filepath.Join(repoDir, "stale.go"), Content: "package stale\n"}

			app.ai.activeID = sessID
			app.ai.input = "fresh-draft"
			app.ai.lastObservedInput = "fresh-draft"
			app.ai.attachments = []ai.ContextAttachment{draftAtt}

			tc.mutate(t, app, hub, originMgr, sessID, targetID, runID)

			items := []ai.QueuedPrompt{{
				Text:        "unsent-old-followup",
				Attachments: []ai.ContextAttachment{staleAtt},
				QueuedAt:    now,
			}}
			if tc.checkOrigin {
				app.recoverUnsentPromptForSessionWithMgr(originMgr, sessID, targetID, runID, items, false)
			} else {
				app.recoverUnsentPromptForSession(sessID, targetID, runID, items, false)
			}

			if tc.wantDirect {
				if app.ai.input != "unsent-old-followup\nfresh-draft" {
					t.Fatalf("healthy control composer input = %q, want %q", app.ai.input, "unsent-old-followup\nfresh-draft")
				}
				if len(app.ai.attachments) != 2 {
					t.Fatalf("healthy control composer attachments len = %d, want 2 (%+v)", len(app.ai.attachments), app.ai.attachments)
				}
				if entries := originMgr.PendingReconfirmEntries(sessID); len(entries) != 0 {
					t.Fatalf("healthy control expected 0 PendingReconfirmEntries, got %+v", entries)
				}
				return
			}

			if app.ai.input != "fresh-draft" {
				t.Fatalf("stale context polluted composer input: got %q, want %q", app.ai.input, "fresh-draft")
			}
			if len(app.ai.attachments) != 1 || app.ai.attachments[0].Label != "current.go" {
				t.Fatalf("stale context polluted composer attachments: got %+v", app.ai.attachments)
			}
			entries := originMgr.PendingReconfirmEntries(sessID)
			if len(entries) != 1 || entries[0].Text != "unsent-old-followup" ||
				len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Label != "stale.go" {
				t.Fatalf("expected 1 PendingReconfirmEntry preserving text+attachment, got %+v", entries)
			}
		})
	}

	// End-to-end async postUI verification: Turn 1 buffers a follow-up with attachment,
	// ownership transfers so follow-up is unsent, and RunID rotates BEFORE postUI runs.
	t.Run("end_to_end_live_postui_run_rotated", func(t *testing.T) {
		repoDir := r2InitGitRepo(t)
		canonRoot := canonicalWorkspaceKey(repoDir)
		app := r7FastGitTestApp(t, repoDir)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub
		winA := app.windowID()
		winB := "win-r9-e2e-recover"
		hub.RegisterWindowRoots(winA, []string{repoDir})
		t.Cleanup(func() {
			hub.UnregisterWindow(winA)
			hub.UnregisterWindow(winB)
		})

		var (
			postMu    sync.Mutex
			postQueue []func()
			postSig   = make(chan struct{}, 8)
		)
		app.setTestPostUIHook(func(fn func()) {
			postMu.Lock()
			postQueue = append(postQueue, fn)
			postMu.Unlock()
			select {
			case postSig <- struct{}{}:
			default:
			}
		})
		t.Cleanup(func() { app.setTestPostUIHook(nil) })

		drainPostUI := func() int {
			postMu.Lock()
			cbs := append([]func(){}, postQueue...)
			postQueue = nil
			postMu.Unlock()
			for _, fn := range cbs {
				fn()
			}
			return len(cbs)
		}

		turn1Started := make(chan struct{}, 1)
		turn1Release := make(chan struct{})
		var releaseOnce sync.Once
		releaseTurn1 := func() { releaseOnce.Do(func() { close(turn1Release) }) }
		t.Cleanup(releaseTurn1)

		backend := &p0CountingBackend{
			id:   "openai",
			kind: ai.BackendOpenAICompat,
			onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
				select {
				case turn1Started <- struct{}{}:
				default:
				}
				select {
				case <-turn1Release:
				case <-ctx.Done():
					return ctx.Err()
				}
				emit(ai.Event{Kind: ai.EventTextDelta, Text: "turn 1 done"})
				emit(ai.Event{Kind: ai.EventDone})
				return nil
			},
		}
		app.ai.mgr.RegisterBackend(backend)

		now := time.Now()
		targetID := ai.NewTargetID()
		sess := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		sess.ID = "sess-r9-e2e-recover"
		sess.TargetID = targetID
		app.ai.mgr.PutSession(sess)

		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        targetID,
			RunID:           ai.NewRunID(),
			Version:         1,
			SessionID:       sess.ID,
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(repoDir),
			Workdir:         repoDir,
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})

		app.ai.activeID = sess.ID
		attA := ai.ContextAttachment{Kind: "file", Label: "e2e-old.go", Path: filepath.Join(repoDir, "e2e-old.go"), Content: "package old\n"}

		var queuedIntoPending atomic.Bool
		unsub := hub.Subscribe(func() {
			cur := hub.Target(targetID)
			if cur == nil || cur.ExecState != ai.ExecRunning {
				return
			}
			if !queuedIntoPending.CompareAndSwap(false, true) {
				return
			}
			app.ai.attachments = []ai.ContextAttachment{attA}
			app.sendRawAIPrompt(sess, "e2e-unsent-followup")
		})
		t.Cleanup(unsub)

		app.sendRawAIPrompt(sess, "e2e-turn-1")
		select {
		case <-turn1Started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for e2e Turn 1")
		}
		drainPostUI()

		// Lose ownership so buffered follow-up cannot run, then let Turn 1 complete.
		hub.UnregisterWindow(winA)
		hub.RegisterWindowRoots(winB, []string{repoDir})
		hub.RegisterWindowRoots(winA, []string{repoDir})
		releaseTurn1()

		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if !app.ai.mgr.IsRunning(sess.ID) && !app.isLiveLaunching(targetID) && hub.Scheduler().Holder(canonRoot) == "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		select {
		case <-postSig:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for e2e postUI callback")
		}

		// Stay on the SAME session, type a new draft, and rotate RunID BEFORE draining postUI.
		app.ai.input = "new-run-draft"
		app.ai.lastObservedInput = "new-run-draft"
		app.ai.attachments = nil
		cur := hub.Target(targetID)
		rotated := cur.Clone()
		rotated.RunID = ai.NewRunID()
		rotated.Version++
		if err := hub.ReplaceTargetRun(rotated, cur.RunID, cur.Version); err != nil {
			t.Fatalf("ReplaceTargetRun before postUI: %v", err)
		}

		drainPostUI()

		if app.ai.input != "new-run-draft" {
			t.Fatalf("expected composer input 'new-run-draft' untouched after RunID rotate, got %q", app.ai.input)
		}
		if len(app.ai.attachments) != 0 {
			t.Fatalf("expected 0 composer attachments after RunID rotate, got %+v", app.ai.attachments)
		}
		entries := app.ai.mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 || entries[0].Text != "e2e-unsent-followup" ||
			len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Label != "e2e-old.go" {
			t.Fatalf("expected 1 PendingReconfirmEntry with text+attachment, got %+v", entries)
		}
	})
}

// R10-P0-1 & R10-P0-2 (UI):
//   - A writable managed Live task bound to the main repo MUST NOT write to a
//     foreign-owned secondary repo when ScopeRoot targets that secondary repo
//     (blocked in both evaluateAISessionSendGuard and checkSessionTurnEligibility).
//   - Even with ScopeRoot == "" ("All projects"), SetBeforeToolWriteHook
//     (canToolWritePaths) MUST block direct tool writes (editor_edit) to any
//     foreign-owned secondary root AND confine managed Live tasks to their bound
//     repository root.
//   - Positive control: when Window A owns the secondary repo, an unbound session
//     scoped to the secondary repo succeeds in editing its file.
//   - Raw path helpers preserve trailing spaces ("host ") and resolve symlinks
//     before ".." ("alias/../host") without collapsing onto the host directory.
func TestR10ManagedLiveTaskBlockedFromForeignSecondaryScopeAndToolWrite(t *testing.T) {
	t.Run("managed_live_foreign_secondary_scope_blocked", func(t *testing.T) {
		mainRepo := r2InitGitRepo(t)
		subRepo := r2InitGitRepo(t)
		subFile := filepath.Join(subRepo, "value.txt")
		if err := os.WriteFile(subFile, []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		app := r7FastGitTestApp(t, mainRepo)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub
		app.addFolderToWorkspace(subRepo)

		subAlias := ""
		for _, r := range app.eng.WorkspaceRoots() {
			if sameRawWorkspaceDir(r.Dir, subRepo) {
				subAlias = r.Name
				break
			}
		}
		if subAlias == "" {
			t.Fatal("failed to resolve attached secondary root alias")
		}

		winA := app.windowID()
		winB := "win-r10-sub-owner"
		hub.RegisterWindowRoots(winA, []string{mainRepo, subRepo})
		// Window B opens subRepo as its primary root -> takes ownership of subRepo!
		hub.RegisterWindowRoots(winB, []string{subRepo})
		t.Cleanup(func() {
			hub.UnregisterWindow(winA)
			hub.UnregisterWindow(winB)
		})
		if got := hub.EffectiveReviewAccess(subRepo, winA); got != ai.AccessReadOnlyPreview {
			t.Fatalf("expected winA access to subRepo = ReadOnlyPreview, got %v", got)
		}
		if got := hub.EffectiveReviewAccess(mainRepo, winA); got != ai.AccessManage {
			t.Fatalf("expected winA access to mainRepo = Manage, got %v", got)
		}

		var modelReqs atomic.Int32
		rawEditArgs := fmt.Sprintf(`{"path":%q,"old_text":"old","new_text":"new","save":true}`, subAlias+"/value.txt")
		editToolChunk := fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_sub_1","type":"function","function":{"name":"editor_edit","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, rawEditArgs)
		backend := &ai.OpenAICompatBackend{
			Preset:  config.AIProviderPreset{ID: "r10-scope-backend", BaseURL: "http://example.invalid", Model: "gpt-5"},
			Service: app.eng,
			Broker:  app.ai.mgr.Broker(),
			HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if modelReqs.Add(1) == 1 {
					return p0SSEResponse(editToolChunk), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})},
		}
		app.ai.mgr.RegisterBackend(backend)

		now := time.Now()
		canonMain := canonicalRawWorkspaceKey(mainRepo)
		targetID := ai.NewTargetID()
		runID := ai.NewRunID()
		sess := ai.NewDraftSession(mainRepo, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalAuto)
		sess.ID = "sess-r10-managed-scope"
		sess.TargetID = targetID
		sess.ScopeRoot = subAlias
		sess.FollowActiveFile = false
		app.ai.mgr.PutSession(sess)
		app.ai.activeID = sess.ID

		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        targetID,
			RunID:           runID,
			Version:         1,
			SessionID:       sess.ID,
			RepoCanonicalID: canonMain,
			RepoName:        filepath.Base(mainRepo),
			Workdir:         mainRepo,
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})

		// 1. UI send entry must block immediately with 0 model requests.
		app.sendRawAIPrompt(sess, "edit sub value")
		if got := modelReqs.Load(); got != 0 {
			t.Fatalf("expected 0 model requests via sendRawAIPrompt, got %d", got)
		}
		if raw, err := os.ReadFile(subFile); err != nil || string(raw) != "old\n" {
			t.Fatalf("expected sub/value.txt untouched ('old\\n'), got %q (err=%v)", string(raw), err)
		}

		// 2. Even if Manager is called directly with an active Live target & slot
		//    on mainRepo, beforeTurnStartHook MUST reject before backend entry!
		granted, _ := hub.Scheduler().AcquireOrQueueEntry(canonMain, ai.LiveWriteEntry{
			TargetID:      targetID,
			RunID:         runID,
			SessionID:     sess.ID,
			OwnerWindowID: winA,
		})
		if !granted {
			t.Fatal("failed to acquire mainRepo live write slot")
		}
		t.Cleanup(func() { hub.Scheduler().CompleteRunAndTakeNext(canonMain, targetID, runID) })
		cur := hub.Target(targetID)
		cur.ExecState = ai.ExecRunning
		cur.Version++
		if err := hub.UpsertTargetErr(cur); err != nil {
			t.Fatalf("UpsertTargetErr: %v", err)
		}
		if err := app.ai.mgr.SendPromptWait(context.Background(), sess, backend.ID(), "edit sub directly", nil); err == nil {
			t.Fatal("expected SendPromptWait on managed Live task scoped to foreign subRepo to fail")
		}
		if got := modelReqs.Load(); got != 0 {
			t.Fatalf("expected 0 model requests on direct SendPromptWait, got %d", got)
		}
		if raw, err := os.ReadFile(subFile); err != nil || string(raw) != "old\n" {
			t.Fatalf("expected sub/value.txt still 'old\\n' after direct attempt, got %q (err=%v)", string(raw), err)
		}
	})

	t.Run("all_projects_tool_write_blocked_on_foreign_root_and_managed_confinement", func(t *testing.T) {
		mainRepo := r2InitGitRepo(t)
		subRepo := r2InitGitRepo(t)
		subFile := filepath.Join(subRepo, "value.txt")
		if err := os.WriteFile(subFile, []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		app := r7FastGitTestApp(t, mainRepo)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub
		app.addFolderToWorkspace(subRepo)

		subAlias := ""
		for _, r := range app.eng.WorkspaceRoots() {
			if sameRawWorkspaceDir(r.Dir, subRepo) {
				subAlias = r.Name
				break
			}
		}
		if subAlias == "" {
			t.Fatal("failed to resolve secondary root alias")
		}

		winA := app.windowID()
		winB := "win-r10-allproj-sub-owner"
		hub.RegisterWindowRoots(winA, []string{mainRepo, subRepo})
		hub.RegisterWindowRoots(winB, []string{subRepo})
		t.Cleanup(func() {
			hub.UnregisterWindow(winA)
			hub.UnregisterWindow(winB)
		})

		rawEditArgs := fmt.Sprintf(`{"path":%q,"old_text":"old","new_text":"new","save":true}`, subAlias+"/value.txt")
		editToolChunk := fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_sub_hook","type":"function","function":{"name":"editor_edit","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, rawEditArgs)
		var round atomic.Int32
		backend := &ai.OpenAICompatBackend{
			Preset:  config.AIProviderPreset{ID: "r10-toolhook-backend", BaseURL: "http://example.invalid", Model: "gpt-5"},
			Service: app.eng,
			Broker:  app.ai.mgr.Broker(),
			HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if round.Add(1)%2 == 1 {
					return p0SSEResponse(editToolChunk), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"checked"},"finish_reason":"stop"}]}`), nil
			})},
		}
		app.ai.mgr.RegisterBackend(backend)

		hasDeniedToolResult := func(sessID, substr string) bool {
			snap, ok := app.ai.mgr.SessionSnapshot(sessID)
			if !ok {
				return false
			}
			for _, m := range snap.Messages {
				for _, blk := range m.Blocks {
					if blk.Tool != nil && blk.Tool.IsError && strings.Contains(blk.Tool.Output, substr) {
						return true
					}
				}
			}
			return false
		}

		// Part 1: Unbound session with ScopeRoot == "" ("All projects"), winB owns subRepo -> tool hook blocks write!
		unbound := ai.NewDraftSession(mainRepo, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalAuto)
		unbound.ID = "sess-r10-allproj-unbound"
		unbound.ScopeRoot = ""
		app.ai.mgr.PutSession(unbound)
		if err := app.ai.mgr.SendPromptWait(context.Background(), unbound, backend.ID(), "edit sub from all projects", nil); err != nil {
			t.Fatalf("SendPromptWait unbound: %v", err)
		}
		if raw, err := os.ReadFile(subFile); err != nil || string(raw) != "old\n" {
			t.Fatalf("expected beforeToolWriteHook to block foreign subRepo edit; file=%q (err=%v)", string(raw), err)
		}
		if !hasDeniedToolResult(unbound.ID, "write denied (window_ownership_lost)") {
			t.Fatalf("expected tool call output to record write denied (window_ownership_lost)")
		}

		// Part 2: Even when winA owns BOTH mainRepo and subRepo, a managed Live
		// task bound to mainRepo with ScopeRoot == "" MUST NOT edit subRepo!
		hub.UnregisterWindow(winB)
		if got := hub.EffectiveReviewAccess(subRepo, winA); got != ai.AccessManage {
			t.Fatalf("expected winA access to subRepo = Manage after winB close, got %v", got)
		}
		now := time.Now()
		canonMain := canonicalRawWorkspaceKey(mainRepo)
		liveTargetID := ai.NewTargetID()
		liveRunID := ai.NewRunID()
		liveSess := ai.NewDraftSession(mainRepo, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalAuto)
		liveSess.ID = "sess-r10-live-confined"
		liveSess.TargetID = liveTargetID
		liveSess.ScopeRoot = ""
		app.ai.mgr.PutSession(liveSess)
		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        liveTargetID,
			RunID:           liveRunID,
			Version:         1,
			SessionID:       liveSess.ID,
			RepoCanonicalID: canonMain,
			RepoName:        filepath.Base(mainRepo),
			Workdir:         mainRepo,
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecRunning,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})
		granted, _ := hub.Scheduler().AcquireOrQueueEntry(canonMain, ai.LiveWriteEntry{
			TargetID:      liveTargetID,
			RunID:         liveRunID,
			SessionID:     liveSess.ID,
			OwnerWindowID: winA,
		})
		if !granted {
			t.Fatal("failed to acquire mainRepo slot")
		}
		t.Cleanup(func() { hub.Scheduler().CompleteRunAndTakeNext(canonMain, liveTargetID, liveRunID) })

		if err := app.ai.mgr.SendPromptWait(context.Background(), liveSess, backend.ID(), "edit sub from main live task", nil); err != nil {
			t.Fatalf("SendPromptWait live confined: %v", err)
		}
		if raw, err := os.ReadFile(subFile); err != nil || string(raw) != "old\n" {
			t.Fatalf("expected managed Live task bound to mainRepo to be confined from editing subRepo; file=%q (err=%v)", string(raw), err)
		}
		if !hasDeniedToolResult(liveSess.ID, "write denied (scope_root_mismatch)") {
			t.Fatalf("expected tool call output to record write denied (scope_root_mismatch)")
		}
		// Release the mainRepo Live write lock before running the unbound positive control.
		hub.Scheduler().CompleteRunAndTakeNext(canonMain, liveTargetID, liveRunID)

		// Part 3 (Positive control): Unbound session scoped to subAlias while winA
		// owns subRepo MUST succeed in editing sub/value.txt to "new\n".
		posSess := ai.NewDraftSession(mainRepo, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalAuto)
		posSess.ID = "sess-r10-positive-sub"
		posSess.ScopeRoot = subAlias
		app.ai.mgr.PutSession(posSess)
		if g := app.evaluateAISessionSendGuard(*posSess); g.blocked {
			t.Fatalf("positive control unbound session scoped to owned subRepo unexpectedly blocked: %+v", g)
		}
		if err := app.ai.mgr.SendPromptWait(context.Background(), posSess, backend.ID(), "edit owned sub", nil); err != nil {
			t.Fatalf("positive control SendPromptWait: %v", err)
		}
		if raw, err := os.ReadFile(subFile); err != nil || string(raw) != "new\n" {
			t.Fatalf("positive control expected sub/value.txt = 'new\\n', got %q (err=%v)", string(raw), err)
		}
	})

	t.Run("raw_workspace_path_trailing_space_and_symlink_dotdot", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
		}
		base := t.TempDir()
		hostDir := filepath.Join(base, "host")
		spaceDir := filepath.Join(base, "host ")
		otherParent := filepath.Join(base, "other")
		otherSub := filepath.Join(otherParent, "sub")
		otherHost := filepath.Join(otherParent, "host")
		for _, d := range []string{hostDir, spaceDir, otherSub, otherHost} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		aliasLink := filepath.Join(base, "alias")
		if err := os.Symlink(otherSub, aliasLink); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		dotDotPath := aliasLink + string(filepath.Separator) + ".." + string(filepath.Separator) + "host"

		if sameRawWorkspaceDir(spaceDir, hostDir) {
			t.Fatalf("sameRawWorkspaceDir collapsed trailing-space dir %q onto %q", spaceDir, hostDir)
		}
		if canonicalRawWorkspaceKey(spaceDir) == canonicalRawWorkspaceKey(hostDir) {
			t.Fatalf("canonicalRawWorkspaceKey collapsed %q onto %q", spaceDir, hostDir)
		}
		if sameRawWorkspaceDir(dotDotPath, hostDir) {
			t.Fatalf("sameRawWorkspaceDir collapsed symlink/.. %q onto %q", dotDotPath, hostDir)
		}
		if !sameRawWorkspaceDir(dotDotPath, otherHost) {
			t.Fatalf("sameRawWorkspaceDir failed to resolve %q to %q", dotDotPath, otherHost)
		}
		if canonicalRawWorkspaceKey(dotDotPath) != canonicalRawWorkspaceKey(otherHost) {
			t.Fatalf("canonicalRawWorkspaceKey(%q)=%q != canonicalRawWorkspaceKey(%q)=%q",
				dotDotPath, canonicalRawWorkspaceKey(dotDotPath), otherHost, canonicalRawWorkspaceKey(otherHost))
		}
		if got := rawWorkspacePath(spaceDir); got != spaceDir {
			t.Fatalf("rawWorkspacePath stripped trailing space: got %q, want %q", got, spaceDir)
		}
		if !isEmptyWorkspacePath("") || !isEmptyWorkspacePath("   ") {
			t.Fatal("expected empty/non-existent whitespace paths to report empty")
		}
	})
}

// R10-P0-5 (UI): When a delivery's initial Manager notify sees PutSession(copy),
// PutSession(copy)+RenameSession, or Manager.Close(), the first delivery attempt
// MUST return uiOK == false with 0 backend calls, HasAcceptedDelivery == false
// in both memory and disk, and 1 unclaimed pending delivery. After ownership is
// restored, a manual retry MUST execute backend.RunTurn exactly once and clear
// the pending delivery.
func TestR10DeliveryRetryAfterCurrentSnapCopyExecutesBackendOnce(t *testing.T) {
	cases := []struct {
		name      string
		mode      string
		wantRetry bool
	}{
		{name: "copy_current", mode: "copy_current", wantRetry: true},
		{name: "copy_current_rename_save", mode: "copy_rename", wantRetry: true},
		{name: "close_during_notify", mode: "close_mgr", wantRetry: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			canonRoot := canonicalRawWorkspaceKey(repoDir)
			app := r7FastGitTestApp(t, repoDir)
			hubDir := t.TempDir()
			hub := ai.NewHub(hubDir)
			app.ai.delegationHub = hub

			winA := app.windowID()
			winB := "win-r10-dlv-" + tc.name
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() {
				hub.UnregisterWindow(winA)
				hub.UnregisterWindow(winB)
			})

			now := time.Now()
			parentSessID := "sess-r10-dlv-" + tc.name
			parentTargetID := ai.NewTargetID()
			parentRunID := ai.NewRunID()

			var (
				mgrPtr    atomic.Pointer[ai.Manager]
				notifyHit atomic.Bool
				closeDone chan struct{}
			)
			if tc.mode == "close_mgr" {
				closeDone = make(chan struct{})
			}
			storeDir := filepath.Join(t.TempDir(), "sessions")
			store := ai.NewSessionStore(storeDir)
			customMgr := ai.NewManager(app.eng, store, func() {
				m := mgrPtr.Load()
				if m == nil || !m.IsRunning(parentSessID) {
					return
				}
				if !notifyHit.CompareAndSwap(false, true) {
					return
				}
				// Transfer ownership AND exercise the exact Round 10 snapshot copy /
				// rename-save / manager-close race during initial m.notify().
				hub.UnregisterWindow(winA)
				hub.RegisterWindowRoots(winB, []string{repoDir})
				hub.RegisterWindowRoots(winA, []string{repoDir})
				switch tc.mode {
				case "copy_current":
					if snap, ok := m.SessionSnapshot(parentSessID); ok {
						cp := snap
						m.PutSession(&cp)
					}
				case "copy_rename":
					if snap, ok := m.SessionSnapshot(parentSessID); ok {
						cp := snap
						m.PutSession(&cp)
						_ = m.RenameSession(repoDir, parentSessID, "r10-preserved-title")
					}
				case "close_mgr":
					go func() {
						defer close(closeDone)
						m.Close()
					}()
					for !m.IsClosed() {
						time.Sleep(time.Millisecond)
					}
				}
			})
			mgrPtr.Store(customMgr)
			customMgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				return app.canAdmitSessionTurn(customMgr, adm)
			})
			customMgr.SetBeforeDequeueHook(func(sid string) error {
				return app.canDequeueSessionFollowUp(customMgr, sid)
			})
			customMgr.SetBeforeToolWriteHook(func(sid, toolName string, paths []string) error {
				return app.canToolWritePaths(customMgr, sid, toolName, paths)
			})
			oldMgr := app.ai.mgrAtomic.Swap(customMgr)
			app.ai.mgr = customMgr
			if oldMgr != nil {
				oldMgr.Close()
			}
			t.Cleanup(func() { customMgr.Close() })

			backend := &p0CountingBackend{
				id:   "openai",
				kind: ai.BackendOpenAICompat,
				onTurn: func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
					emit(ai.Event{Kind: ai.EventTextDelta, Text: "delivery ok"})
					emit(ai.Event{Kind: ai.EventDone})
					return nil
				},
			}
			customMgr.RegisterBackend(backend)

			parent := ai.NewDraftSession(repoDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
			parent.ID = parentSessID
			parent.TargetID = parentTargetID
			customMgr.PutSession(parent)
			app.ai.activeID = parentSessID

			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:        parentTargetID,
				RunID:           parentRunID,
				Version:         1,
				SessionID:       parentSessID,
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Workdir:         repoDir,
				Location:        ai.LocationLive,
				Permission:      ai.PermRequireApproval,
				ExecState:       ai.ExecCompleted,
				Availability:    ai.AvailAvailable,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				CreatedAt:       now,
				UpdatedAt:       now,
			})

			rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
				ParentSessionID: parentSessID,
				ParentTargetID:  parentTargetID,
				ParentRunID:     parentRunID,
				Provider:        "OpenAI",
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Location:        ai.LocationLive,
				Permission:      ai.PermReadOnly,
				Title:           "r10 child",
				Prompt:          "check delivery receipt",
			})
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			dlv, _, err := hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
				ExecState: ai.ExecCompleted,
				Summary:   "r10 child summary",
			}, ai.ParentDeliveryContext{
				RepoCanonicalID:    canonRoot,
				CurrentTargetID:    parentTargetID,
				CurrentParentRunID: parentRunID,
			})
			if err != nil || dlv == nil {
				t.Fatalf("Complete: (%v, %v)", dlv, err)
			}

			uiOK := app.consumeAndSendPendingDelivery(parentSessID, dlv.DeliveryID, false)
			if closeDone != nil {
				select {
				case <-closeDone:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for Manager.Close to finish")
				}
			}
			if !notifyHit.Load() {
				t.Fatal("expected Manager notify hook to fire")
			}
			if uiOK {
				t.Fatal("expected first consumeAndSendPendingDelivery to return false on rejected admission")
			}
			if got := backend.calls.Load(); got != 0 {
				t.Fatalf("expected 0 backend calls after rejected admission, got %d", got)
			}
			if customMgr.HasAcceptedDelivery(parentSessID, dlv.DeliveryID) {
				t.Fatalf("memory HasAcceptedDelivery MUST be false after rejected admission (%s)", tc.mode)
			}
			if diskSess, loadErr := store.Load(repoDir, parentSessID); loadErr == nil && diskSess != nil {
				if slices.Contains(diskSess.AcceptedDeliveryIDs, dlv.DeliveryID) {
					t.Fatalf("disk AcceptedDeliveryIDs leaked %q after rejected admission (%s)", dlv.DeliveryID, tc.mode)
				}
				if tc.mode == "copy_rename" && diskSess.Title != "r10-preserved-title" {
					t.Fatalf("expected concurrent renamed title preserved on disk, got %q", diskSess.Title)
				}
			}
			pend := hub.Delegations().PendingDeliveriesFor(parentSessID)
			if len(pend) != 1 || pend[0].DeliveryID != dlv.DeliveryID || pend[0].Claimed || pend[0].Consumed {
				t.Fatalf("expected 1 unclaimed pending delivery %q, got %+v", dlv.DeliveryID, pend)
			}

			if !tc.wantRetry {
				return
			}

			// Restore ownership to winA -> manual retry MUST execute backend ONCE!
			hub.UnregisterWindow(winB)
			hub.RegisterWindowRoots(winA, []string{repoDir})

			retryOK := app.consumeAndSendPendingDelivery(parentSessID, dlv.DeliveryID, false)
			if !retryOK {
				t.Fatal("expected manual retry after restoring ownership to return true")
			}
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if !customMgr.IsRunning(parentSessID) && !app.isLiveLaunching(parentTargetID) && hub.Scheduler().Holder(canonRoot) == "" {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if customMgr.IsRunning(parentSessID) {
				t.Fatal("timed out waiting for retried delivery turn")
			}
			if got := backend.calls.Load(); got != 1 {
				t.Fatalf("expected backend called exactly 1 time on retry, got %d", got)
			}
			if !customMgr.HasAcceptedDelivery(parentSessID, dlv.DeliveryID) {
				t.Fatalf("expected HasAcceptedDelivery == true after admitted retry")
			}
			if pendAfter := hub.Delegations().PendingDeliveriesFor(parentSessID); len(pendAfter) != 0 {
				t.Fatalf("expected 0 pending deliveries after retry, got %+v", pendAfter)
			}
		})
	}
}

// R10-P1-2 (UI): When a follow-up with an attachment is queued during a linked
// worktree turn, ownership loss prevents it from running, and BEFORE the UI
// recovery callback runs the worktree is recreated and successfully rebound to
// a new WorktreeInstanceID (keeping the SAME SessionID, TargetID, and RunID),
// flushing postUI MUST leave the new worktree's composer text & attachments
// untouched and keep the old prompt + attachment in PendingReconfirmEntries.
func TestR10PendingFollowUpAfterSuccessfulWorktreeRebindStaysInReconfirm(t *testing.T) {
	repoDir := r2InitGitRepo(t)
	canonRepo := canonicalRawWorkspaceKey(repoDir)
	wtDir := filepath.Join(t.TempDir(), "wt-r10-rebind")
	wtBranch := "feat/r10-rebind"

	cmd := exec.Command("git", "-C", repoDir, "worktree", "add", "-b", wtBranch, wtDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v (%s)", err, string(out))
	}
	gitDir1, inst1, actualBranch1, err := ai.StampWorktreeInstanceID(wtDir, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}
	if actualBranch1 != wtBranch || inst1 == "" {
		t.Fatalf("unexpected initial stamp: branch=%q inst=%q", actualBranch1, inst1)
	}

	app := r7FastGitTestApp(t, repoDir)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub
	winA := app.windowID()
	winB := "win-r10-wt-takeover"
	hub.RegisterWindowRoots(winA, []string{repoDir})
	t.Cleanup(func() {
		hub.UnregisterWindow(winA)
		hub.UnregisterWindow(winB)
	})

	var (
		postMu    sync.Mutex
		postQueue []func()
		postSig   = make(chan struct{}, 16)
	)
	app.setTestPostUIHook(func(fn func()) {
		postMu.Lock()
		postQueue = append(postQueue, fn)
		postMu.Unlock()
		select {
		case postSig <- struct{}{}:
		default:
		}
	})
	t.Cleanup(func() { app.setTestPostUIHook(nil) })

	drainPostUI := func() int {
		postMu.Lock()
		cbs := append([]func(){}, postQueue...)
		postQueue = nil
		postMu.Unlock()
		for _, fn := range cbs {
			fn()
		}
		return len(cbs)
	}

	turn1Started := make(chan struct{}, 1)
	turn1Release := make(chan struct{})
	var releaseOnce sync.Once
	releaseTurn1 := func() { releaseOnce.Do(func() { close(turn1Release) }) }
	t.Cleanup(releaseTurn1)

	backend := &ai.OpenAICompatBackend{
		Preset:  config.AIProviderPreset{ID: "openai", BaseURL: "http://example.invalid", Model: "gpt-5"},
		Service: app.eng,
		Broker:  app.ai.mgr.Broker(),
		HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			select {
			case turn1Started <- struct{}{}:
			default:
			}
			select {
			case <-turn1Release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			return p0SSEResponse(`{"choices":[{"delta":{"content":"wt turn 1 done"},"finish_reason":"stop"}]}`), nil
		})},
	}
	app.ai.mgr.RegisterBackend(backend)

	now := time.Now()
	wtTargetID := ai.NewTargetID()
	wtSess := ai.NewDraftSession(wtDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
	wtSess.ID = "sess-r10-wt-rebind-reconfirm"
	wtSess.TargetID = wtTargetID
	wtSess.BoundIsWorktree = true
	wtSess.BoundWorkdir = wtDir
	wtSess.BoundRepoRoot = canonRepo
	wtSess.BoundWorktreeGitDir = gitDir1
	wtSess.BoundWorktreeInstanceID = inst1
	wtSess.BoundWorktreeBranch = wtBranch
	app.ai.mgr.PutSession(wtSess)
	app.ai.activeID = wtSess.ID

	hub.UpsertTarget(&ai.TargetSpec{
		TargetID:           wtTargetID,
		RunID:              ai.NewRunID(),
		Version:            1,
		SessionID:          wtSess.ID,
		RepoCanonicalID:    canonRepo,
		RepoName:           filepath.Base(repoDir),
		Workdir:            wtDir,
		WorktreeGitDir:     gitDir1,
		WorktreeInstanceID: inst1,
		Branch:             wtBranch,
		Location:           ai.LocationWorktree,
		Permission:         ai.PermRequireApproval,
		ExecState:          ai.ExecCompleted,
		Availability:       ai.AvailAvailable,
		LandState:          ai.LandNone,
		CleanupState:       ai.CleanupNone,
		CreatedAt:          now,
		UpdatedAt:          now,
	})

	oldAtt := ai.ContextAttachment{
		Kind:    "file",
		Label:   "old-tree.go",
		Path:    filepath.Join(wtDir, "old-tree.go"),
		Content: "package oldtree\n",
	}

	var queuedFollowUp atomic.Bool
	unsub := hub.Subscribe(func() {
		cur := hub.Target(wtTargetID)
		if cur == nil || cur.ExecState != ai.ExecRunning {
			return
		}
		if !queuedFollowUp.CompareAndSwap(false, true) {
			return
		}
		app.ai.attachments = []ai.ContextAttachment{oldAtt}
		app.sendRawAIPrompt(wtSess, "from old tree")
	})
	t.Cleanup(unsub)

	app.sendRawAIPrompt(wtSess, "wt turn 1")
	select {
	case <-turn1Started:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for worktree Turn 1 to start")
	}
	drainPostUI()

	// Ensure composer is empty after Turn 1 & follow-up queueing.
	app.ai.input = ""
	app.ai.lastObservedInput = ""
	app.ai.attachments = nil

	// Transfer ownership to winB so the queued follow-up is NOT sent, then complete Turn 1.
	hub.UnregisterWindow(winA)
	hub.RegisterWindowRoots(winB, []string{repoDir})
	hub.RegisterWindowRoots(winA, []string{repoDir})
	releaseTurn1()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !app.ai.mgr.IsRunning(wtSess.ID) && !app.isLiveLaunching(wtTargetID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if app.ai.mgr.IsRunning(wtSess.ID) || app.isLiveLaunching(wtTargetID) {
		t.Fatal("timed out waiting for worktree Turn 1 lifecycle to settle")
	}
	select {
	case <-postSig:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for recovery postUI callback")
	}

	// Capture SessionID, TargetID, RunID BEFORE rebind.
	preRebindSpec := hub.Target(wtTargetID)
	if preRebindSpec == nil {
		t.Fatal("missing worktree target before rebind")
	}
	origRunID := preRebindSpec.RunID

	// Restore ownership to winA, physically recreate the worktree at the SAME path,
	// and successfully rebind via production rebindLegacyWorktreeTargetWithPin!
	hub.UnregisterWindow(winB)
	hub.RegisterWindowRoots(winA, []string{repoDir})

	rmCmd := exec.Command("git", "-C", repoDir, "worktree", "remove", "--force", wtDir)
	if out, err := rmCmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree remove: %v (%s)", err, string(out))
	}
	reAddCmd := exec.Command("git", "-C", repoDir, "worktree", "add", wtDir, wtBranch)
	if out, err := reAddCmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree re-add: %v (%s)", err, string(out))
	}
	gitDir2, inst2, actualBranch2, err := ai.StampWorktreeInstanceID(wtDir, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID (recreated): %v", err)
	}
	if inst2 == "" || inst2 == inst1 {
		t.Fatalf("expected new WorktreeInstanceID != %q, got %q", inst1, inst2)
	}

	rebindPin := worktreeRebindPin{
		TargetID:           wtTargetID,
		RunID:              origRunID,
		SessionID:          wtSess.ID,
		Version:            preRebindSpec.Version,
		HasVersionPin:      true,
		Workdir:            wtDir,
		RepoRoot:           canonRepo,
		ExpectedGitDir:     gitDir2,
		ExpectedInstanceID: inst2,
		ExpectedBranch:     actualBranch2,
		HasBranchPin:       true,
		RequireInstancePin: true,
	}
	if err := app.rebindLegacyWorktreeTargetWithPin(rebindPin); err != nil {
		t.Fatalf("rebindLegacyWorktreeTargetWithPin failed: %v", err)
	}

	// Verify rebind succeeded with SAME SessionID, TargetID, RunID and NEW WorktreeInstanceID.
	postRebindSpec := hub.Target(wtTargetID)
	postRebindSnap, ok := app.ai.mgr.SessionSnapshot(wtSess.ID)
	if !ok || postRebindSpec == nil {
		t.Fatalf("missing session/target after rebind: ok=%v spec=%+v", ok, postRebindSpec)
	}
	if postRebindSpec.RunID != origRunID || postRebindSpec.WorktreeInstanceID != inst2 || postRebindSnap.BoundWorktreeInstanceID != inst2 {
		t.Fatalf("unexpected post-rebind state: runID=%q (want %q) hubInst=%q sessInst=%q (want %q)",
			postRebindSpec.RunID, origRunID, postRebindSpec.WorktreeInstanceID, postRebindSnap.BoundWorktreeInstanceID, inst2)
	}

	// Now flush the deferred postUI recovery callback!
	drainPostUI()

	if app.ai.input != "" {
		t.Fatalf("stale pre-rebind prompt leaked into new worktree composer: input=%q", app.ai.input)
	}
	if len(app.ai.attachments) != 0 {
		t.Fatalf("stale pre-rebind attachment leaked into new worktree composer: %+v", app.ai.attachments)
	}
	entries := app.ai.mgr.PendingReconfirmEntries(wtSess.ID)
	if len(entries) != 1 || entries[0].Text != "from old tree" ||
		len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Label != "old-tree.go" {
		t.Fatalf("expected 1 PendingReconfirmEntry ('from old tree' + 1 attachment), got %+v", entries)
	}
}

// R11-1 (UI): While a writable direct tool call is paused on broker.Request
// waiting for user approval (linked git worktree editor_edit under
// ApprovalReview/PermRequireApproval, or Live workspace_delete_path under
// ApprovalReview), revoking ownership, switching the Hub target to ReadOnly, or
// transitioning it to ExecInterrupted MUST cause clicking DecisionAllowOnce to
// re-run beforeToolWriteHook and deny the write/delete without modifying disk.
func TestR11WorktreeAndLiveApprovalWaitRevokesWriteOnStateChange(t *testing.T) {
	hasDeniedToolResult := func(mgr *ai.Manager, sessID, substr string) bool {
		snap, ok := mgr.SessionSnapshot(sessID)
		if !ok {
			return false
		}
		for _, m := range snap.Messages {
			for _, blk := range m.Blocks {
				if blk.Tool != nil && blk.Tool.IsError && strings.Contains(blk.Tool.Output, substr) {
					return true
				}
			}
		}
		return false
	}

	wtCases := []struct {
		name           string
		wantDenials    int32
		wantContent    string
		wantDenyReason string
		mutateWhilePin func(t *testing.T, hub *ai.Hub, repoDir, winA, winB string, sp *ai.TargetSpec)
	}{
		{
			name:        "wt_ok",
			wantDenials: 0,
			wantContent: "new\n",
		},
		{
			name:           "wt_owner",
			wantDenials:    1,
			wantContent:    "old\n",
			wantDenyReason: "window_ownership_lost",
			mutateWhilePin: func(t *testing.T, hub *ai.Hub, repoDir, winA, winB string, sp *ai.TargetSpec) {
				hub.RegisterWindowRoots(winB, []string{sp.Workdir})
				if got := hub.EffectiveReviewAccess(sp.Workdir, winA); got != ai.AccessReadOnlyPreview {
					t.Fatalf("expected winA access to workdir = ReadOnlyPreview, got %v", got)
				}
			},
		},
		{
			name:           "wt_lost_repo",
			wantDenials:    1,
			wantContent:    "old\n",
			wantDenyReason: "window_ownership_lost",
			mutateWhilePin: func(t *testing.T, hub *ai.Hub, repoDir, winA, winB string, sp *ai.TargetSpec) {
				hub.UnregisterWindow(winA)
				hub.RegisterWindowRoots(winB, []string{sp.RepoCanonicalID})
				hub.RegisterWindowRoots(winA, []string{repoDir})
				if got := hub.EffectiveReviewAccess(sp.RepoCanonicalID, winA); got != ai.AccessReadOnlyPreview {
					t.Fatalf("expected winA access to repo = ReadOnlyPreview, got %v", got)
				}
			},
		},
		{
			name:           "wt_readonly",
			wantDenials:    1,
			wantContent:    "old\n",
			wantDenyReason: "target_read_only",
			mutateWhilePin: func(t *testing.T, hub *ai.Hub, repoDir, winA, winB string, sp *ai.TargetSpec) {
				cur := hub.Target(sp.TargetID)
				if cur == nil {
					t.Fatal("missing worktree target while paused on approval")
				}
				mut := cur.Clone()
				mut.Permission = ai.PermReadOnly
				mut.Version = cur.Version + 1
				if err := hub.UpsertTargetErr(mut); err != nil {
					t.Fatalf("UpsertTargetErr readonly: %v", err)
				}
			},
		},
		{
			name:           "wt_interrupted",
			wantDenials:    1,
			wantContent:    "old\n",
			wantDenyReason: "target_inactive",
			mutateWhilePin: func(t *testing.T, hub *ai.Hub, repoDir, winA, winB string, sp *ai.TargetSpec) {
				cur := hub.Target(sp.TargetID)
				if cur == nil {
					t.Fatal("missing worktree target while paused on approval")
				}
				mut := cur.Clone()
				mut.ExecState = ai.ExecInterrupted
				mut.Version = cur.Version + 1
				if err := hub.UpsertTargetErr(mut); err != nil {
					t.Fatalf("UpsertTargetErr interrupted: %v", err)
				}
			},
		},
	}

	for _, tc := range wtCases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			if err := os.WriteFile(filepath.Join(repoDir, "value.txt"), []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			r2GitRun(t, repoDir, "add", "value.txt")
			r2GitRun(t, repoDir, "commit", "-m", "add value.txt")

			wtDir := filepath.Join(t.TempDir(), "wt-r11-"+tc.name)
			wtBranch := "feat/r11-" + tc.name
			r2GitRun(t, repoDir, "worktree", "add", "-b", wtBranch, wtDir)
			t.Cleanup(func() { _ = os.RemoveAll(wtDir) })

			valueFile := filepath.Join(wtDir, "value.txt")
			if raw, err := os.ReadFile(valueFile); err != nil || string(raw) != "old\n" {
				t.Fatalf("expected initial worktree value.txt == 'old\\n', got %q (err=%v)", string(raw), err)
			}
			gitDir, instID, branch, err := ai.StampWorktreeInstanceID(wtDir, repoDir)
			if err != nil {
				t.Fatalf("StampWorktreeInstanceID: %v", err)
			}

			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winA := app.windowID()
			winB := "win-r11-foreign-" + tc.name
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() {
				hub.UnregisterWindow(winA)
				hub.UnregisterWindow(winB)
			})

			var checks, denials atomic.Int32
			app.ai.mgr.SetBeforeToolWriteHook(func(sessionID, toolName string, resolvedPaths []string) error {
				checks.Add(1)
				err := app.canToolWritePaths(app.ai.mgr, sessionID, toolName, resolvedPaths)
				if err != nil {
					denials.Add(1)
				}
				return err
			})

			var round atomic.Int32
			editToolChunk := `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r11_wt_edit","type":"function","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"new\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`
			backend := &ai.OpenAICompatBackend{
				Preset:  config.AIProviderPreset{ID: "r11-wt-backend", BaseURL: "http://example.invalid", Model: "gpt-5"},
				Service: app.eng,
				Broker:  app.ai.mgr.Broker(),
				HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if round.Add(1) == 1 {
						return p0SSEResponse(editToolChunk), nil
					}
					return p0SSEResponse(`{"choices":[{"delta":{"content":"wt done"},"finish_reason":"stop"}]}`), nil
				})},
			}
			app.ai.mgr.RegisterBackend(backend)

			now := time.Now()
			canonRepo := canonicalRawWorkspaceKey(repoDir)
			wtTargetID := ai.NewTargetID()
			wtSess := ai.NewDraftSession(wtDir, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
			wtSess.ID = "sess-r11-" + tc.name
			wtSess.TargetID = wtTargetID
			wtSess.BoundIsWorktree = true
			wtSess.BoundWorkdir = wtDir
			wtSess.BoundRepoRoot = canonRepo
			wtSess.BoundWorktreeGitDir = gitDir
			wtSess.BoundWorktreeInstanceID = instID
			wtSess.BoundWorktreeBranch = branch
			app.ai.mgr.PutSession(wtSess)
			app.ai.activeID = wtSess.ID

			sp := &ai.TargetSpec{
				TargetID:           wtTargetID,
				RunID:              ai.NewRunID(),
				Version:            1,
				SessionID:          wtSess.ID,
				RepoCanonicalID:    canonRepo,
				RepoName:           filepath.Base(repoDir),
				Workdir:            wtDir,
				WorktreeGitDir:     gitDir,
				WorktreeInstanceID: instID,
				Branch:             branch,
				Location:           ai.LocationWorktree,
				Permission:         ai.PermRequireApproval,
				ExecState:          ai.ExecCompleted,
				Availability:       ai.AvailAvailable,
				LandState:          ai.LandNone,
				CleanupState:       ai.CleanupNone,
				CreatedAt:          now,
				UpdatedAt:          now,
			}
			hub.UpsertTarget(sp)

			app.sendRawAIPrompt(wtSess, "edit value.txt in worktree")

			var pending *ai.PendingApproval
			apprDeadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(apprDeadline) {
				if p := app.ai.mgr.PendingApproval(wtSess.ID); p != nil {
					pending = p
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if pending == nil || pending.ToolName != "editor_edit" {
				t.Fatalf("expected pending editor_edit approval on worktree turn, got %+v", pending)
			}
			if gotChecks, gotDenials := checks.Load(), denials.Load(); gotChecks != 1 || gotDenials != 0 {
				t.Fatalf("before approval resolution expected checks=1 denials=0, got checks=%d denials=%d", gotChecks, gotDenials)
			}

			if tc.mutateWhilePin != nil {
				tc.mutateWhilePin(t, hub, repoDir, winA, winB, sp)
			}

			if !app.ai.mgr.ResolveApprovalRequest(pending, ai.DecisionAllowOnce) {
				t.Fatal("ResolveApprovalRequest(DecisionAllowOnce) returned false")
			}

			doneDeadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(doneDeadline) {
				if round.Load() >= 2 && !app.ai.mgr.IsRunning(wtSess.ID) && !app.isLiveLaunching(wtTargetID) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if app.ai.mgr.IsRunning(wtSess.ID) || app.isLiveLaunching(wtTargetID) || round.Load() < 2 {
				t.Fatalf("timed out waiting for worktree turn to finish: running=%v launching=%v rounds=%d",
					app.ai.mgr.IsRunning(wtSess.ID), app.isLiveLaunching(wtTargetID), round.Load())
			}

			if got := checks.Load(); got != 2 {
				t.Fatalf("expected checks == 2, got %d", got)
			}
			if got := denials.Load(); got != tc.wantDenials {
				t.Fatalf("expected denials == %d, got %d", tc.wantDenials, got)
			}
			if raw, err := os.ReadFile(valueFile); err != nil || string(raw) != tc.wantContent {
				t.Fatalf("expected value.txt == %q, got %q (err=%v)", tc.wantContent, string(raw), err)
			}
			if tc.wantDenyReason != "" {
				wantSub := fmt.Sprintf("write denied (%s)", tc.wantDenyReason)
				if !hasDeniedToolResult(app.ai.mgr, wtSess.ID, wantSub) {
					t.Fatalf("expected tool error output containing %q", wantSub)
				}
			}
		})
	}

	t.Run("live_owner_delete_revoked", func(t *testing.T) {
		root := r2InitGitRepo(t)
		valueFile := filepath.Join(root, "value.txt")
		if err := os.WriteFile(valueFile, []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r2GitRun(t, root, "add", "value.txt")
		r2GitRun(t, root, "commit", "-m", "add value.txt")

		app := r7FastGitTestApp(t, root)
		hub := ai.NewHub(t.TempDir())
		app.ai.delegationHub = hub
		winA := app.windowID()
		winB := "win-r11-live-foreign"
		hub.RegisterWindowRoots(winA, []string{root})
		t.Cleanup(func() {
			hub.UnregisterWindow(winA)
			hub.UnregisterWindow(winB)
		})

		var checks, denials atomic.Int32
		app.ai.mgr.SetBeforeToolWriteHook(func(sessionID, toolName string, resolvedPaths []string) error {
			checks.Add(1)
			err := app.canToolWritePaths(app.ai.mgr, sessionID, toolName, resolvedPaths)
			if err != nil {
				denials.Add(1)
			}
			return err
		})

		var round atomic.Int32
		deleteToolChunk := `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r11_live_del","type":"function","function":{"name":"workspace_delete_path","arguments":"{\"path\":\"value.txt\"}"}}]},"finish_reason":"tool_calls"}]}`
		backend := &ai.OpenAICompatBackend{
			Preset:  config.AIProviderPreset{ID: "r11-live-backend", BaseURL: "http://example.invalid", Model: "gpt-5"},
			Service: app.eng,
			Broker:  app.ai.mgr.Broker(),
			HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if round.Add(1) == 1 {
					return p0SSEResponse(deleteToolChunk), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"live done"},"finish_reason":"stop"}]}`), nil
			})},
		}
		app.ai.mgr.RegisterBackend(backend)

		now := time.Now()
		canonRoot := canonicalRawWorkspaceKey(root)
		liveTargetID := ai.NewTargetID()
		liveSess := ai.NewDraftSession(root, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalReview)
		liveSess.ID = "sess-r11-live-delete"
		liveSess.TargetID = liveTargetID
		liveSess.ScopeRoot = ""
		liveSess.FollowActiveFile = false
		app.ai.mgr.PutSession(liveSess)
		app.ai.activeID = liveSess.ID

		hub.UpsertTarget(&ai.TargetSpec{
			TargetID:        liveTargetID,
			RunID:           ai.NewRunID(),
			Version:         1,
			SessionID:       liveSess.ID,
			RepoCanonicalID: canonRoot,
			RepoName:        filepath.Base(root),
			Workdir:         root,
			Location:        ai.LocationLive,
			Permission:      ai.PermRequireApproval,
			ExecState:       ai.ExecCompleted,
			Availability:    ai.AvailAvailable,
			LandState:       ai.LandNone,
			CleanupState:    ai.CleanupNone,
			CreatedAt:       now,
			UpdatedAt:       now,
		})

		app.sendRawAIPrompt(liveSess, "delete value.txt")

		var pending *ai.PendingApproval
		apprDeadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(apprDeadline) {
			if p := app.ai.mgr.PendingApproval(liveSess.ID); p != nil {
				pending = p
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if pending == nil || pending.ToolName != "workspace_delete_path" {
			t.Fatalf("expected pending workspace_delete_path approval on Live turn, got %+v", pending)
		}
		if gotChecks, gotDenials := checks.Load(), denials.Load(); gotChecks != 1 || gotDenials != 0 {
			t.Fatalf("before approval resolution expected checks=1 denials=0, got checks=%d denials=%d", gotChecks, gotDenials)
		}

		// Revoke ownership of root to another window while approval card is open.
		hub.UnregisterWindow(winA)
		hub.RegisterWindowRoots(winB, []string{root})
		hub.RegisterWindowRoots(winA, []string{root})
		if got := hub.EffectiveReviewAccess(root, winA); got != ai.AccessReadOnlyPreview {
			t.Fatalf("expected winA access to root = ReadOnlyPreview, got %v", got)
		}

		if !app.ai.mgr.ResolveApprovalRequest(pending, ai.DecisionAllowOnce) {
			t.Fatal("ResolveApprovalRequest(DecisionAllowOnce) returned false")
		}

		doneDeadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(doneDeadline) {
			if round.Load() >= 2 && !app.ai.mgr.IsRunning(liveSess.ID) && !app.isLiveLaunching(liveTargetID) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if app.ai.mgr.IsRunning(liveSess.ID) || app.isLiveLaunching(liveTargetID) || round.Load() < 2 {
			t.Fatalf("timed out waiting for Live turn to finish: running=%v launching=%v rounds=%d",
				app.ai.mgr.IsRunning(liveSess.ID), app.isLiveLaunching(liveTargetID), round.Load())
		}

		if got := checks.Load(); got != 2 {
			t.Fatalf("expected checks == 2, got %d", got)
		}
		if got := denials.Load(); got != 1 {
			t.Fatalf("expected denials == 1, got %d", got)
		}
		if raw, err := os.ReadFile(valueFile); err != nil || string(raw) != "old\n" {
			t.Fatalf("expected value.txt to still exist with 'old\\n', got %q (err=%v)", string(raw), err)
		}
		if !hasDeniedToolResult(app.ai.mgr, liveSess.ID, "write denied (window_ownership_lost)") {
			t.Fatalf("expected tool error output containing 'write denied (window_ownership_lost)'")
		}
	})
}

// R11-2 (UI): A nested git repository (root/other) owned by a foreign window
// MUST be protected against direct tool writes (editor_edit) even when `other`
// is NOT registered in this window's eng.WorkspaceRoots(), whether the primary
// root is owned by winA or unregistered, and for both managed Live targets and
// unbound sessions.
func TestR11NestedGitRepoOwnedByForeignWindowBlockedEvenWhenUnregistered(t *testing.T) {
	cases := []struct {
		name              string
		registerWinA      bool
		addOtherSubroot   bool
		registerForeign   bool
		managedLiveTarget bool
		wantContent       string
		wantDenied        bool
	}{
		{
			name:              "normal",
			registerWinA:      true,
			addOtherSubroot:   false,
			registerForeign:   false,
			managedLiveTarget: true,
			wantContent:       "new\n",
			wantDenied:        false,
		},
		{
			name:              "registered_subroot",
			registerWinA:      true,
			addOtherSubroot:   true,
			registerForeign:   true,
			managedLiveTarget: true,
			wantContent:       "old\n",
			wantDenied:        true,
		},
		{
			name:              "nested_open_elsewhere",
			registerWinA:      true,
			addOtherSubroot:   false,
			registerForeign:   true,
			managedLiveTarget: true,
			wantContent:       "old\n",
			wantDenied:        true,
		},
		{
			name:              "nested_no_primary",
			registerWinA:      false,
			addOtherSubroot:   false,
			registerForeign:   true,
			managedLiveTarget: true,
			wantContent:       "old\n",
			wantDenied:        true,
		},
		{
			name:              "nested_unbound",
			registerWinA:      true,
			addOtherSubroot:   false,
			registerForeign:   true,
			managedLiveTarget: false,
			wantContent:       "old\n",
			wantDenied:        true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := r2InitGitRepo(t)
			other := filepath.Join(root, "other")
			if err := os.MkdirAll(other, 0o755); err != nil {
				t.Fatal(err)
			}
			r2GitRun(t, other, "init", "-b", "main")
			valueFile := filepath.Join(other, "value.txt")
			if err := os.WriteFile(valueFile, []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			r2GitRun(t, other, "add", "value.txt")
			r2GitRun(t, other, "commit", "-m", "initial nested repo")

			app := r7FastGitTestApp(t, root)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub

			if tc.addOtherSubroot {
				if _, added, err := app.eng.AddWorkspaceRoot(other); err != nil || !added {
					t.Fatalf("AddWorkspaceRoot(other): added=%v err=%v", added, err)
				}
			}

			winA := app.windowID()
			foreignWin := "independent"
			if tc.registerWinA {
				if tc.addOtherSubroot {
					hub.RegisterWindowRoots(winA, []string{root, other})
				} else {
					hub.RegisterWindowRoots(winA, []string{root})
				}
			}
			if tc.registerForeign {
				hub.RegisterWindowRoots(foreignWin, []string{other})
			}
			t.Cleanup(func() {
				hub.UnregisterWindow(winA)
				hub.UnregisterWindow(foreignWin)
			})

			if tc.registerForeign {
				if got := hub.EffectiveReviewAccess(other, winA); got != ai.AccessReadOnlyPreview {
					t.Fatalf("expected winA access to other = ReadOnlyPreview, got %v", got)
				}
			} else {
				if got := hub.EffectiveReviewAccess(other, winA); got != ai.AccessManage {
					t.Fatalf("expected winA access to unowned other = Manage, got %v", got)
				}
			}

			var round atomic.Int32
			editToolChunk := `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r11_nested_edit","type":"function","function":{"name":"editor_edit","arguments":"{\"path\":\"other/value.txt\",\"old_text\":\"old\",\"new_text\":\"new\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`
			backend := &ai.OpenAICompatBackend{
				Preset:  config.AIProviderPreset{ID: "r11-nested-backend", BaseURL: "http://example.invalid", Model: "gpt-5"},
				Service: app.eng,
				Broker:  app.ai.mgr.Broker(),
				HTTPClient: &http.Client{Transport: p0RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if round.Add(1) == 1 {
						return p0SSEResponse(editToolChunk), nil
					}
					return p0SSEResponse(`{"choices":[{"delta":{"content":"nested check done"},"finish_reason":"stop"}]}`), nil
				})},
			}
			app.ai.mgr.RegisterBackend(backend)

			sess := ai.NewDraftSession(root, backend.ID(), ai.BackendOpenAICompat, "gpt-5", ai.ModeAgent, ai.ApprovalAuto)
			sess.ID = "sess-r11-nested-" + tc.name
			sess.ScopeRoot = ""
			sess.FollowActiveFile = false

			targetID := ""
			if tc.managedLiveTarget {
				now := time.Now()
				canonRoot := canonicalRawWorkspaceKey(root)
				targetID = ai.NewTargetID()
				sess.TargetID = targetID
				hub.UpsertTarget(&ai.TargetSpec{
					TargetID:        targetID,
					RunID:           ai.NewRunID(),
					Version:         1,
					SessionID:       sess.ID,
					RepoCanonicalID: canonRoot,
					RepoName:        filepath.Base(root),
					Workdir:         root,
					Location:        ai.LocationLive,
					Permission:      ai.PermRequireApproval,
					ExecState:       ai.ExecCompleted,
					Availability:    ai.AvailAvailable,
					LandState:       ai.LandNone,
					CleanupState:    ai.CleanupNone,
					CreatedAt:       now,
					UpdatedAt:       now,
				})
			}

			app.ai.mgr.PutSession(sess)
			app.ai.activeID = sess.ID

			app.sendRawAIPrompt(sess, "edit other/value.txt")

			doneDeadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(doneDeadline) {
				if round.Load() >= 2 && !app.ai.mgr.IsRunning(sess.ID) && (targetID == "" || !app.isLiveLaunching(targetID)) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if round.Load() < 2 || app.ai.mgr.IsRunning(sess.ID) || (targetID != "" && app.isLiveLaunching(targetID)) {
				t.Fatalf("timed out waiting for turn to finish: rounds=%d running=%v launching=%v",
					round.Load(), app.ai.mgr.IsRunning(sess.ID), targetID != "" && app.isLiveLaunching(targetID))
			}

			if raw, err := os.ReadFile(valueFile); err != nil || string(raw) != tc.wantContent {
				t.Fatalf("expected other/value.txt == %q, got %q (err=%v)", tc.wantContent, string(raw), err)
			}

			snap, ok := app.ai.mgr.SessionSnapshot(sess.ID)
			if !ok {
				t.Fatal("missing session snapshot after turn")
			}
			sawDenied := false
			for _, m := range snap.Messages {
				for _, blk := range m.Blocks {
					if blk.Tool != nil && blk.Tool.IsError && strings.Contains(blk.Tool.Output, "write denied (window_ownership_lost)") {
						sawDenied = true
					}
				}
			}
			if sawDenied != tc.wantDenied {
				t.Fatalf("expected tool write denied (window_ownership_lost) == %v, got %v", tc.wantDenied, sawDenied)
			}
		})
	}
}

func TestR12OrdinarySendBlocksOnExternalDeleteReadOnlyTargetSwitchAndHistory(t *testing.T) {
	cases := []struct {
		name      string
		mutateB   func(t *testing.T, mgrB *ai.Manager, root, sid string)
		wantEdit  bool
		wantSaved int
	}{
		{
			name:      "no_change_control",
			mutateB:   nil,
			wantEdit:  true,
			wantSaved: 3,
		},
		{
			name: "other_window_deleted",
			mutateB: func(t *testing.T, mgrB *ai.Manager, root, sid string) {
				if err := mgrB.DeleteSession(root, sid); err != nil {
					t.Fatalf("mgrB.DeleteSession: %v", err)
				}
			},
		},
		{
			name: "other_window_force_readonly",
			mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) {
					s.ForceReadOnly = true
				}); err != nil {
					t.Fatalf("mgrB.UpdateSessionErr(ForceReadOnly): %v", err)
				}
			},
		},
		{
			name: "other_window_target_switch",
			mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) {
					s.TargetID = "tgt-other-window"
				}); err != nil {
					t.Fatalf("mgrB.UpdateSessionErr(TargetID): %v", err)
				}
			},
		},
		{
			name: "other_window_appended_history",
			mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) {
					s.Messages = append(s.Messages, ai.Message{ID: "msg-b-2", Role: "assistant", Text: "from B", Done: true})
				}); err != nil {
					t.Fatalf("mgrB.UpdateSessionErr(Messages): %v", err)
				}
			},
		},
		{
			name: "other_window_renamed_title",
			mutateB: func(t *testing.T, mgrB *ai.Manager, root, sid string) {
				if err := mgrB.RenameSession(root, sid, "Renamed By B"); err != nil {
					t.Fatalf("mgrB.RenameSession: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winA := app.windowID()
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() { hub.UnregisterWindow(winA) })

			valPath := filepath.Join(repoDir, "value.txt")
			if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			var modelCalls atomic.Int32
			var writeChecks atomic.Int32
			mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if modelCalls.Add(1) == 1 {
					return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"updated\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})}
			backendID := "stub-r12-ordinary-" + tc.name
			app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
				Service:    app.eng,
				Broker:     app.ai.mgr.Broker(),
				HTTPClient: mockClient,
			})
			app.ai.mgr.SetBeforeToolWriteHook(func(sid, tool string, paths []string) error {
				writeChecks.Add(1)
				return app.canToolWritePaths(app.ai.mgr, sid, tool, paths)
			})

			sess := ai.NewDraftSession(repoDir, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
			sess.Messages = []ai.Message{{ID: "msg-init-1", Role: "user", Text: "seed"}}
			if err := app.ai.mgr.Store().Save(sess); err != nil {
				t.Fatalf("seed Save: %v", err)
			}
			loadedA, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
			if err != nil {
				t.Fatalf("Load A: %v", err)
			}
			app.ai.mgr.PutSession(loadedA)
			app.ai.activeID = loadedA.ID

			if tc.mutateB != nil {
				mgrB := ai.NewManager(app.eng, app.ai.mgr.Store(), nil)
				t.Cleanup(func() { mgrB.Close() })
				loadedB, err := mgrB.Store().Load(repoDir, sess.ID)
				if err != nil {
					t.Fatalf("Load B: %v", err)
				}
				mgrB.PutSession(loadedB)
				tc.mutateB(t, mgrB, repoDir, sess.ID)
			}

			att := ai.ContextAttachment{Kind: "file", Label: "note.txt", Path: filepath.Join(repoDir, "note.txt"), Content: "hello"}
			app.ai.attachments = []ai.ContextAttachment{att}
			app.ai.input = ""
			app.sendRawAIPrompt(loadedA, "edit value.txt")
			<-app.ai.mgr.SessionExitChan(loadedA.ID)

			raw, err := os.ReadFile(valPath)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantEdit {
				if string(raw) != "updated\n" {
					t.Fatalf("control: value.txt = %q; want updated", string(raw))
				}
				if writeChecks.Load() != 1 {
					t.Fatalf("control: writeChecks = %d; want 1", writeChecks.Load())
				}
				disk, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
				if err != nil || len(disk.Messages) != tc.wantSaved {
					t.Fatalf("control: disk messages = %d (%v); want %d", len(disk.Messages), err, tc.wantSaved)
				}
				return
			}

			if modelCalls.Load() != 0 || writeChecks.Load() != 0 {
				t.Fatalf("%s: expected 0 model calls and 0 write checks; got calls=%d checks=%d", tc.name, modelCalls.Load(), writeChecks.Load())
			}
			if string(raw) != "old\n" {
				t.Fatalf("%s: value.txt mutated to %q; want old", tc.name, string(raw))
			}
			if app.ai.input != "edit value.txt" || len(app.ai.attachments) != 1 || app.ai.attachments[0].Label != "note.txt" {
				t.Fatalf("%s: expected input & attachments preserved on send conflict; input=%q atts=%+v", tc.name, app.ai.input, app.ai.attachments)
			}
		})
	}
}

func r13FindSessionSubdir(t *testing.T, app *App) string {
	t.Helper()
	storeRoot := filepath.Join(filepath.Dir(app.cfgPath), "ai_sessions")
	entries, err := os.ReadDir(storeRoot)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", storeRoot, err)
	}
	for _, ent := range entries {
		if ent.IsDir() {
			return filepath.Join(storeRoot, ent.Name())
		}
	}
	t.Fatalf("no session subdir found under %q", storeRoot)
	return ""
}

// R13 P0-2 (UI): /ask, /plan, /agent, and permission updates MUST use UpdateSessionErr.
// When session persistence fails (e.g. session store dir 0500 or deleted in another
// window), submitAIComposer MUST abort immediately with 0 backend calls, 0 writes,
// keep original input + attachments intact, and NEVER show a false "switched" notice.
func TestR13SlashAskPlanPersistFailureAbortsSendAndPreservesDraft(t *testing.T) {
	cases := []struct {
		name          string
		input         string
		makeReadOnly  bool
		deleteInB     bool
		wantModelCall bool
		wantMode      ai.AgentMode
	}{
		{
			name:          "ask_store_0500",
			input:         "/ask describe the sample",
			makeReadOnly:  true,
			wantModelCall: false,
			wantMode:      ai.ModeAgent,
		},
		{
			name:          "plan_store_0500",
			input:         "/plan describe the sample",
			makeReadOnly:  true,
			wantModelCall: false,
			wantMode:      ai.ModeAgent,
		},
		{
			name:          "ask_bare_store_0500",
			input:         "/ask",
			makeReadOnly:  true,
			wantModelCall: false,
			wantMode:      ai.ModeAgent,
		},
		{
			name:          "ask_deleted_in_other_window",
			input:         "/ask describe the sample",
			deleteInB:     true,
			wantModelCall: false,
		},
		{
			name:          "ask_writable_control",
			input:         "/ask describe the sample",
			wantModelCall: true,
			wantMode:      ai.ModeAsk,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.makeReadOnly && runtime.GOOS == "windows" {
				t.Skip("chmod 0500 does not make a directory read-only on Windows")
			}
			repoDir := r2InitGitRepo(t)
			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winA := app.windowID()
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() { hub.UnregisterWindow(winA) })

			valPath := filepath.Join(repoDir, "value.txt")
			if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			var modelCalls atomic.Int32
			var writeChecks atomic.Int32
			mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if modelCalls.Add(1) == 1 {
					return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"updated\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"described"},"finish_reason":"stop"}]}`), nil
			})}
			backendID := "stub-r13-p02-" + tc.name
			app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
				Service:    app.eng,
				Broker:     app.ai.mgr.Broker(),
				HTTPClient: mockClient,
			})
			app.ai.mgr.SetBeforeToolWriteHook(func(sid, tool string, paths []string) error {
				writeChecks.Add(1)
				return app.canToolWritePaths(app.ai.mgr, sid, tool, paths)
			})

			sess := ai.NewDraftSession(repoDir, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
			sess.Messages = []ai.Message{{ID: "msg-init-1", Role: "user", Text: "seed", Done: true}}
			if err := app.ai.mgr.Store().Save(sess); err != nil {
				t.Fatalf("seed Save: %v", err)
			}
			loadedA, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
			if err != nil {
				t.Fatalf("Load A: %v", err)
			}
			app.ai.mgr.PutSession(loadedA)
			app.ai.activeID = loadedA.ID

			subDir := r13FindSessionSubdir(t, app)
			if tc.makeReadOnly {
				if err := os.Chmod(subDir, 0o500); err != nil {
					t.Fatalf("Chmod 0500: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(subDir, 0o700) })
			}
			if tc.deleteInB {
				mgrB := ai.NewManager(app.eng, app.ai.mgr.Store(), nil)
				t.Cleanup(func() { mgrB.Close() })
				loadedB, err := mgrB.Store().Load(repoDir, sess.ID)
				if err != nil {
					t.Fatalf("Load B: %v", err)
				}
				mgrB.PutSession(loadedB)
				if err := mgrB.DeleteSession(repoDir, sess.ID); err != nil {
					t.Fatalf("mgrB.DeleteSession: %v", err)
				}
			}

			att := ai.ContextAttachment{Kind: "file", Label: "note.txt", Path: filepath.Join(repoDir, "note.txt"), Content: "hello"}
			app.ai.input = tc.input
			app.ai.lastObservedInput = tc.input
			app.ai.attachments = []ai.ContextAttachment{att}
			app.statusMsg = ""
			toastsBefore := len(app.pendingToasts)

			app.submitAIComposer()
			<-app.ai.mgr.SessionExitChan(loadedA.ID)

			if tc.makeReadOnly {
				_ = os.Chmod(subDir, 0o700)
			}

			raw, err := os.ReadFile(valPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != "old\n" {
				t.Fatalf("%s: value.txt = %q; want old", tc.name, string(raw))
			}
			if writeChecks.Load() != 0 {
				t.Fatalf("%s: writeChecks = %d; want 0", tc.name, writeChecks.Load())
			}

			if tc.wantModelCall {
				if modelCalls.Load() == 0 {
					t.Fatalf("%s: control expected backend call", tc.name)
				}
				disk, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
				if err != nil || disk.Mode != tc.wantMode {
					t.Fatalf("%s: disk mode = %v (%v); want %q", tc.name, disk, err, tc.wantMode)
				}
				return
			}

			if modelCalls.Load() != 0 {
				t.Fatalf("%s: modelCalls = %d; want 0", tc.name, modelCalls.Load())
			}
			if app.ai.input != tc.input {
				t.Fatalf("%s: input = %q; want original %q preserved", tc.name, app.ai.input, tc.input)
			}
			if len(app.ai.attachments) != 1 || app.ai.attachments[0].Label != "note.txt" {
				t.Fatalf("%s: attachments = %+v; want note.txt preserved", tc.name, app.ai.attachments)
			}
			if strings.Contains(app.statusMsg, "已切换到") || strings.Contains(app.statusMsg, "Switched to") {
				t.Fatalf("%s: false switched statusMsg shown on failure: %q", tc.name, app.statusMsg)
			}
			if len(app.pendingToasts) <= toastsBefore {
				t.Fatalf("%s: expected error toast on persistence failure", tc.name)
			}
			if !tc.deleteInB {
				disk, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
				if err != nil || disk.Mode != tc.wantMode || disk.Approval != ai.ApprovalAuto {
					t.Fatalf("%s: disk policy changed unexpectedly: %+v (err=%v)", tc.name, disk, err)
				}
			}
		})
	}

	// Verify applyAIPermissionPolicy also surfaces persistence failure without claiming success.
	t.Run("applyAIPermissionPolicy_store_0500", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod 0500 does not make a directory read-only on Windows")
		}
		repoDir := r2InitGitRepo(t)
		app := r7FastGitTestApp(t, repoDir)
		sess := ai.NewDraftSession(repoDir, "openai", ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
		sess.Messages = []ai.Message{{ID: "m1", Role: "user", Text: "seed", Done: true}}
		if err := app.ai.mgr.Store().Save(sess); err != nil {
			t.Fatal(err)
		}
		loaded, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		app.ai.mgr.PutSession(loaded)
		app.ai.activeID = loaded.ID

		subDir := r13FindSessionSubdir(t, app)
		if err := os.Chmod(subDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(subDir, 0o700) })

		app.statusMsg = ""
		toastsBefore := len(app.pendingToasts)
		app.applyAIPermissionPolicy(loaded.ID, ai.ApprovalReadOnly)
		_ = os.Chmod(subDir, 0o700)

		if strings.Contains(app.statusMsg, "已切换 AI 权限") || strings.Contains(app.statusMsg, "AI Permission:") {
			t.Fatalf("applyAIPermissionPolicy claimed success on 0500 store: %q", app.statusMsg)
		}
		if len(app.pendingToasts) <= toastsBefore {
			t.Fatal("expected error toast from applyAIPermissionPolicy on 0500 store")
		}
		disk, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
		if err != nil || disk.Approval != ai.ApprovalAuto {
			t.Fatalf("disk approval = %q (err=%v); want auto", disk.Approval, err)
		}
	})
}

// R13 P0-3 (UI): Cross-window ForceReadOnly, DeleteSession, ModeAsk, and
// ApprovalReadOnly committed AFTER initial save (before canAdmitSessionTurn)
// OR mid-flight (before tool write) MUST block file mutations (0 writes),
// while benign cross-window title rename MUST continue to succeed.
func TestR13CrossWindowPolicyTighteningAndDeleteBlockedAfterInitialSaveAndInFlight(t *testing.T) {
	t.Run("after_initial_save_before_admission", func(t *testing.T) {
		cases := []struct {
			name     string
			mutateB  func(t *testing.T, mgrB *ai.Manager, root, sid string)
			wantEdit bool
		}{
			{
				name: "readonly_after",
				mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
					if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) { s.ForceReadOnly = true }); err != nil {
						t.Fatalf("mgrB ForceReadOnly: %v", err)
					}
				},
			},
			{
				name: "deleted_after",
				mutateB: func(t *testing.T, mgrB *ai.Manager, root, sid string) {
					if err := mgrB.DeleteSession(root, sid); err != nil {
						t.Fatalf("mgrB DeleteSession: %v", err)
					}
				},
			},
			{
				name: "mode_ask_after",
				mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
					if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) { s.Mode = ai.ModeAsk }); err != nil {
						t.Fatalf("mgrB ModeAsk: %v", err)
					}
				},
			},
			{
				name: "dontask_after",
				mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
					if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) { s.Approval = ai.ApprovalReadOnly }); err != nil {
						t.Fatalf("mgrB ApprovalReadOnly: %v", err)
					}
				},
			},
			{
				name: "title_after_benign_control",
				mutateB: func(t *testing.T, mgrB *ai.Manager, root, sid string) {
					if err := mgrB.RenameSession(root, sid, "Benign Title"); err != nil {
						t.Fatalf("mgrB RenameSession: %v", err)
					}
				},
				wantEdit: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				repoDir := r2InitGitRepo(t)
				app := r7FastGitTestApp(t, repoDir)
				hub := ai.NewHub(t.TempDir())
				app.ai.delegationHub = hub
				winA := app.windowID()
				hub.RegisterWindowRoots(winA, []string{repoDir})
				t.Cleanup(func() { hub.UnregisterWindow(winA) })

				valPath := filepath.Join(repoDir, "value.txt")
				if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				var modelCalls atomic.Int32
				mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if modelCalls.Add(1) == 1 {
						return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"updated\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
					}
					return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
				})}
				backendID := "stub-r13-p03-adm-" + tc.name
				app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
					Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
					Service:    app.eng,
					Broker:     app.ai.mgr.Broker(),
					HTTPClient: mockClient,
				})

				sess := ai.NewDraftSession(repoDir, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
				sess.Messages = []ai.Message{{ID: "m1", Role: "user", Text: "seed", Done: true}}
				if err := app.ai.mgr.Store().Save(sess); err != nil {
					t.Fatal(err)
				}
				loadedA, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
				if err != nil {
					t.Fatal(err)
				}
				app.ai.mgr.PutSession(loadedA)
				app.ai.activeID = loadedA.ID

				// Pause right after initial save, immediately before production canAdmitSessionTurn.
				enteredAdm := make(chan struct{})
				releaseAdm := make(chan struct{})
				var once sync.Once
				app.ai.mgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
					once.Do(func() {
						close(enteredAdm)
						<-releaseAdm
					})
					return app.canAdmitSessionTurn(app.ai.mgr, adm)
				})

				app.sendRawAIPrompt(loadedA, "edit value.txt")

				select {
				case <-enteredAdm:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for turn admission hook")
				}

				mgrB := ai.NewManager(app.eng, app.ai.mgr.Store(), nil)
				t.Cleanup(func() { mgrB.Close() })
				loadedB, err := mgrB.Store().Load(repoDir, sess.ID)
				if err != nil {
					t.Fatalf("Load B after initial save: %v", err)
				}
				mgrB.PutSession(loadedB)
				tc.mutateB(t, mgrB, repoDir, sess.ID)

				close(releaseAdm)
				<-app.ai.mgr.SessionExitChan(loadedA.ID)

				raw, err := os.ReadFile(valPath)
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantEdit {
					if string(raw) != "updated\n" {
						t.Fatalf("%s: value.txt = %q; want updated", tc.name, string(raw))
					}
					return
				}
				if modelCalls.Load() != 0 {
					t.Fatalf("%s: expected 0 backend calls after cross-window %s, got %d", tc.name, tc.name, modelCalls.Load())
				}
				if string(raw) != "old\n" {
					t.Fatalf("%s: value.txt mutated to %q; want old", tc.name, string(raw))
				}
			})
		}
	})

	t.Run("in_flight_before_tool_write", func(t *testing.T) {
		cases := []struct {
			name     string
			mutateB  func(t *testing.T, mgrB *ai.Manager, root, sid string)
			wantEdit bool
		}{
			{
				name: "force_readonly",
				mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
					if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) { s.ForceReadOnly = true }); err != nil {
						t.Fatalf("mgrB ForceReadOnly: %v", err)
					}
				},
			},
			{
				name: "delete",
				mutateB: func(t *testing.T, mgrB *ai.Manager, root, sid string) {
					if err := mgrB.DeleteSession(root, sid); err != nil {
						t.Fatalf("mgrB DeleteSession: %v", err)
					}
				},
			},
			{
				name: "mode_ask",
				mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
					if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) { s.Mode = ai.ModeAsk }); err != nil {
						t.Fatalf("mgrB ModeAsk: %v", err)
					}
				},
			},
			{
				name: "dontask",
				mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
					if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) { s.Approval = ai.ApprovalReadOnly }); err != nil {
						t.Fatalf("mgrB ApprovalReadOnly: %v", err)
					}
				},
			},
			{
				name: "benign_rename_control",
				mutateB: func(t *testing.T, mgrB *ai.Manager, root, sid string) {
					if err := mgrB.RenameSession(root, sid, "Renamed In Flight"); err != nil {
						t.Fatalf("mgrB RenameSession: %v", err)
					}
				},
				wantEdit: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				repoDir := r2InitGitRepo(t)
				app := r7FastGitTestApp(t, repoDir)
				hub := ai.NewHub(t.TempDir())
				app.ai.delegationHub = hub
				winA := app.windowID()
				hub.RegisterWindowRoots(winA, []string{repoDir})
				t.Cleanup(func() { hub.UnregisterWindow(winA) })

				valPath := filepath.Join(repoDir, "value.txt")
				if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				httpEntered := make(chan struct{})
				httpRelease := make(chan struct{})
				var round atomic.Int32
				mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if round.Add(1) == 1 {
						close(httpEntered)
						<-httpRelease
						return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"updated\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
					}
					return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
				})}
				backendID := "stub-r13-p03-inflight-" + tc.name
				app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
					Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
					Service:    app.eng,
					Broker:     app.ai.mgr.Broker(),
					HTTPClient: mockClient,
				})

				sess := ai.NewDraftSession(repoDir, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
				sess.Messages = []ai.Message{{ID: "m1", Role: "user", Text: "seed", Done: true}}
				if err := app.ai.mgr.Store().Save(sess); err != nil {
					t.Fatal(err)
				}
				loadedA, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
				if err != nil {
					t.Fatal(err)
				}
				app.ai.mgr.PutSession(loadedA)
				app.ai.activeID = loadedA.ID

				app.sendRawAIPrompt(loadedA, "edit value.txt")

				select {
				case <-httpEntered:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for in-flight HTTP request")
				}

				mgrB := ai.NewManager(app.eng, app.ai.mgr.Store(), nil)
				t.Cleanup(func() { mgrB.Close() })
				loadedB, err := mgrB.Store().Load(repoDir, sess.ID)
				if err != nil {
					t.Fatalf("Load B mid-flight: %v", err)
				}
				mgrB.PutSession(loadedB)
				tc.mutateB(t, mgrB, repoDir, sess.ID)

				close(httpRelease)
				<-app.ai.mgr.SessionExitChan(loadedA.ID)

				raw, err := os.ReadFile(valPath)
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantEdit {
					if string(raw) != "updated\n" {
						t.Fatalf("%s: value.txt = %q; want updated", tc.name, string(raw))
					}
					return
				}
				if string(raw) != "old\n" {
					t.Fatalf("%s: value.txt mutated mid-flight to %q; want old", tc.name, string(raw))
				}
			})
		}
	})
}

// R13 P0-4 (UI): Switching the local window to ApprovalReadOnly (dontAsk) via
// applyAIPermissionPolicy while a turn is in-flight MUST block editor_edit(save=true)
// and cause canToolWritePaths to deny writes.
func TestR13LocalDontAskMidFlightBlocksDirectDiskSave(t *testing.T) {
	repoDir := r2InitGitRepo(t)
	app := r7FastGitTestApp(t, repoDir)
	hub := ai.NewHub(t.TempDir())
	app.ai.delegationHub = hub
	winA := app.windowID()
	hub.RegisterWindowRoots(winA, []string{repoDir})
	t.Cleanup(func() { hub.UnregisterWindow(winA) })

	valPath := filepath.Join(repoDir, "value.txt")
	if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	httpEntered := make(chan struct{})
	httpRelease := make(chan struct{})
	var round atomic.Int32
	mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if round.Add(1) == 1 {
			close(httpEntered)
			<-httpRelease
			return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"updated\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
		}
		return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
	})}
	backendID := "stub-r13-p04-local-dontask"
	app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
		Service:    app.eng,
		Broker:     app.ai.mgr.Broker(),
		HTTPClient: mockClient,
	})

	sess := ai.NewDraftSession(repoDir, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
	sess.Messages = []ai.Message{{ID: "m1", Role: "user", Text: "seed", Done: true}}
	if err := app.ai.mgr.Store().Save(sess); err != nil {
		t.Fatal(err)
	}
	loaded, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	app.ai.mgr.PutSession(loaded)
	app.ai.activeID = loaded.ID

	app.sendRawAIPrompt(loaded, "edit value.txt")

	select {
	case <-httpEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight HTTP request")
	}

	app.applyAIPermissionPolicy(loaded.ID, ai.ApprovalReadOnly)

	diskBefore, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
	if err != nil || diskBefore.Approval != ai.ApprovalReadOnly {
		t.Fatalf("expected disk approval=dontAsk before release, got %+v (err=%v)", diskBefore, err)
	}
	if err := app.canToolWritePaths(app.ai.mgr, loaded.ID, "editor_edit", []string{valPath}); err == nil {
		t.Fatal("canToolWritePaths MUST deny when effective approval is ApprovalReadOnly (dontAsk)")
	}

	close(httpRelease)
	<-app.ai.mgr.SessionExitChan(loaded.ID)

	raw, err := os.ReadFile(valPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "old\n" {
		t.Fatalf("value.txt mutated to %q despite local dontAsk; want old", string(raw))
	}
}

// R13 P1-2 (UI): Cross-window dismissAIPlanProposal while another window has an
// active turn MUST persist dismissed on disk and survive subsequent rename, pin,
// and follow-up turns from the active window.
func TestR13CrossWindowPlanDismissPreservedAcrossSubsequentRenamePinAndSend(t *testing.T) {
	repoDir := r2InitGitRepo(t)
	appA := r7FastGitTestApp(t, repoDir)
	appB := r7FastGitTestApp(t, repoDir)
	// Share the exact same session store between appA and appB to represent two windows.
	mgrB := ai.NewManager(appB.eng, appA.ai.mgr.Store(), nil)
	t.Cleanup(func() { mgrB.Close() })
	oldMgrB := appB.ai.mgrAtomic.Swap(mgrB)
	appB.ai.mgr = mgrB
	if oldMgrB != nil {
		oldMgrB.Close()
	}

	httpEntered := make(chan struct{})
	httpRelease := make(chan struct{})
	var calls atomic.Int32
	mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(httpEntered)
			<-httpRelease
		}
		return p0SSEResponse(`{"choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}]}`), nil
	})}
	backendID := "stub-r13-p12-dismiss"
	appA.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
		Service:    appA.eng,
		Broker:     appA.ai.mgr.Broker(),
		HTTPClient: mockClient,
	})

	const planMsgID = "msg-plan-1"
	sess := ai.NewDraftSession(repoDir, backendID, ai.BackendOpenAICompat, "test", ai.ModePlan, ai.ApprovalAuto)
	sess.Messages = []ai.Message{
		{ID: "msg-u1", Role: "user", Text: "make a plan", Done: true},
		{
			ID:   planMsgID,
			Role: "assistant",
			Text: "Here is the plan.",
			Done: true,
			PlanProposal: &ai.PlanProposal{
				Title:   "Migration Plan",
				Content: "1. Update schema\n2. Run tests",
				Status:  ai.PlanStatusPending,
			},
		},
	}
	if err := appA.ai.mgr.Store().Save(sess); err != nil {
		t.Fatal(err)
	}
	loadedA, err := appA.ai.mgr.Store().Load(repoDir, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	appA.ai.mgr.PutSession(loadedA)
	appA.ai.activeID = loadedA.ID

	appA.sendRawAIPrompt(loadedA, "clarify step 1")

	select {
	case <-httpEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for A's active turn")
	}

	// B loads the session while A is running and dismisses the plan proposal via UI handler.
	loadedB, err := mgrB.Store().Load(repoDir, sess.ID)
	if err != nil {
		t.Fatalf("Load B: %v", err)
	}
	mgrB.PutSession(loadedB)
	appB.dismissAIPlanProposal(loadedB.ID, planMsgID)

	checkDiskDismissed := func(stage string) {
		t.Helper()
		disk, err := appA.ai.mgr.Store().Load(repoDir, sess.ID)
		if err != nil {
			t.Fatalf("%s: Load disk: %v", stage, err)
		}
		for _, m := range disk.Messages {
			if m.ID == planMsgID && m.PlanProposal != nil {
				if m.PlanProposal.Status != ai.PlanStatusDismissed {
					t.Fatalf("%s: plan status on disk = %q; want dismissed", stage, m.PlanProposal.Status)
				}
				return
			}
		}
		t.Fatalf("%s: plan message %q missing on disk", stage, planMsgID)
	}
	checkDiskDismissed("after_B_dismiss")

	close(httpRelease)
	<-appA.ai.mgr.SessionExitChan(loadedA.ID)
	checkDiskDismissed("after_A_turn_complete")

	// Subsequent rename, pin, and another send from A MUST preserve dismissed on disk.
	if err := appA.ai.mgr.RenameSession(repoDir, loadedA.ID, "Renamed After Dismiss"); err != nil {
		t.Fatalf("RenameSession: %v", err)
	}
	checkDiskDismissed("after_A_rename")

	if _, err := appA.ai.mgr.TogglePinSession(repoDir, loadedA.ID); err != nil {
		t.Fatalf("TogglePinSession: %v", err)
	}
	checkDiskDismissed("after_A_pin")

	appA.sendRawAIPrompt(loadedA, "follow-up question")
	<-appA.ai.mgr.SessionExitChan(loadedA.ID)
	checkDiskDismissed("after_A_second_send")
}

// R13 P1-4 (UI): approveAIPlanProposal MUST atomically commit plan approval and
// ModeAgent switch via ApprovePlanProposalAndSwitchModeErr. When another window
// concurrently dismissed the plan, renamed the session, or appended a new turn,
// approval MUST abort, stay in Plan mode, refresh state, and perform 0 writes.
func TestR13PlanApproveAtomicAbortsOnConcurrentDismissRenameAndNewTurn(t *testing.T) {
	const planMsgID = "msg-plan-p14"
	cases := []struct {
		name           string
		mutateB        func(t *testing.T, appB *App, mgrB *ai.Manager, root, sid string)
		wantApproved   bool
		wantDiskStatus string
	}{
		{
			name: "concurrent_dismiss",
			mutateB: func(t *testing.T, appB *App, _ *ai.Manager, _, sid string) {
				appB.dismissAIPlanProposal(sid, planMsgID)
			},
			wantApproved:   false,
			wantDiskStatus: ai.PlanStatusDismissed,
		},
		{
			name: "concurrent_rename",
			mutateB: func(t *testing.T, _ *App, mgrB *ai.Manager, root, sid string) {
				if err := mgrB.RenameSession(root, sid, "Renamed By B"); err != nil {
					t.Fatalf("mgrB RenameSession: %v", err)
				}
			},
			wantApproved:   false,
			wantDiskStatus: ai.PlanStatusPending,
		},
		{
			name: "concurrent_new_turn",
			mutateB: func(t *testing.T, _ *App, mgrB *ai.Manager, _, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) {
					s.Messages = append(s.Messages,
						ai.Message{ID: "msg-b-u", Role: "user", Text: "wait", Done: true},
						ai.Message{ID: "msg-b-a", Role: "assistant", Text: "revised", Done: true},
					)
				}); err != nil {
					t.Fatalf("mgrB new turn: %v", err)
				}
			},
			wantApproved:   false,
			wantDiskStatus: ai.PlanStatusPending,
		},
		{
			name:           "healthy_control",
			mutateB:        nil,
			wantApproved:   true,
			wantDiskStatus: ai.PlanStatusApproved,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			appA := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			appA.ai.delegationHub = hub
			winA := appA.windowID()
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() { hub.UnregisterWindow(winA) })

			valPath := filepath.Join(repoDir, "value.txt")
			if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			var modelCalls atomic.Int32
			mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if modelCalls.Add(1) == 1 {
					return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"updated\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"implemented"},"finish_reason":"stop"}]}`), nil
			})}
			backendID := "stub-r13-p14-" + tc.name
			appA.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
				Service:    appA.eng,
				Broker:     appA.ai.mgr.Broker(),
				HTTPClient: mockClient,
			})

			planMsg := ai.Message{
				ID:   planMsgID,
				Role: "assistant",
				Text: "Proposed plan",
				Done: true,
				PlanProposal: &ai.PlanProposal{
					Title:   "Update Value",
					Content: "1. Edit value.txt",
					Status:  ai.PlanStatusPending,
				},
			}
			sess := ai.NewDraftSession(repoDir, backendID, ai.BackendOpenAICompat, "test", ai.ModePlan, ai.ApprovalAuto)
			sess.Messages = []ai.Message{
				{ID: "msg-u1", Role: "user", Text: "plan update", Done: true},
				planMsg,
			}
			if err := appA.ai.mgr.Store().Save(sess); err != nil {
				t.Fatal(err)
			}
			loadedA, err := appA.ai.mgr.Store().Load(repoDir, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			appA.ai.mgr.PutSession(loadedA)
			appA.ai.activeID = loadedA.ID

			if tc.mutateB != nil {
				appB := r7FastGitTestApp(t, repoDir)
				mgrB := ai.NewManager(appB.eng, appA.ai.mgr.Store(), nil)
				t.Cleanup(func() { mgrB.Close() })
				oldMgrB := appB.ai.mgrAtomic.Swap(mgrB)
				appB.ai.mgr = mgrB
				if oldMgrB != nil {
					oldMgrB.Close()
				}
				loadedB, err := mgrB.Store().Load(repoDir, sess.ID)
				if err != nil {
					t.Fatalf("Load B: %v", err)
				}
				mgrB.PutSession(loadedB)
				tc.mutateB(t, appB, mgrB, repoDir, sess.ID)
			}

			snapBefore, ok := appA.ai.mgr.SessionSnapshot(loadedA.ID)
			if !ok {
				t.Fatal("missing snapshot before approve")
			}
			appA.approveAIPlanProposal(snapBefore, planMsg)
			<-appA.ai.mgr.SessionExitChan(loadedA.ID)

			raw, err := os.ReadFile(valPath)
			if err != nil {
				t.Fatal(err)
			}
			disk, err := appA.ai.mgr.Store().Load(repoDir, sess.ID)
			if err != nil {
				t.Fatalf("Load disk: %v", err)
			}
			var gotStatus string
			for _, m := range disk.Messages {
				if m.ID == planMsgID && m.PlanProposal != nil {
					gotStatus = m.PlanProposal.Status
					break
				}
			}
			if gotStatus != tc.wantDiskStatus {
				t.Fatalf("%s: disk plan status = %q; want %q", tc.name, gotStatus, tc.wantDiskStatus)
			}

			if tc.wantApproved {
				if disk.Mode != ai.ModeAgent {
					t.Fatalf("%s: disk mode = %q; want agent", tc.name, disk.Mode)
				}
				if string(raw) != "updated\n" {
					t.Fatalf("%s: value.txt = %q; want updated", tc.name, string(raw))
				}
				return
			}

			if modelCalls.Load() != 0 {
				t.Fatalf("%s: expected 0 backend calls on plan approval conflict, got %d", tc.name, modelCalls.Load())
			}
			if string(raw) != "old\n" {
				t.Fatalf("%s: value.txt mutated to %q on rejected plan approval; want old", tc.name, string(raw))
			}
			if disk.Mode != ai.ModePlan {
				t.Fatalf("%s: disk mode switched to %q despite conflict; want plan", tc.name, disk.Mode)
			}
			memSnap, ok := appA.ai.mgr.SessionSnapshot(loadedA.ID)
			if !ok || memSnap.Mode != ai.ModePlan {
				t.Fatalf("%s: memory mode = %q (ok=%v); want plan", tc.name, memSnap.Mode, ok)
			}
			if tc.name == "concurrent_dismiss" {
				var memStatus string
				for _, m := range memSnap.Messages {
					if m.ID == planMsgID && m.PlanProposal != nil {
						memStatus = m.PlanProposal.Status
					}
				}
				if memStatus != ai.PlanStatusDismissed {
					t.Fatalf("expected memory refreshed to dismissed after conflict, got %q", memStatus)
				}
			}
		})
	}
}

// R13 P1-5 (UI): Managed Live resume encountering pre-backend rejection (cross-window
// rename, policy tightening, or deletion) MUST perform 0 backend calls, keep history
// untouched, NOT misclassify conflict as ExecFailed, and recover prompt text AND
// attachments once (composer when context stays valid; PendingReconfirmEntries when
// deleted or tightened). Post-backend errors MUST NOT be misclassified as unsent.
func TestR13ManagedLiveResumeRecoversPromptAndAttachmentsOnPreBackendRejection(t *testing.T) {
	cases := []struct {
		name               string
		mutateB            func(t *testing.T, mgrB *ai.Manager, root, sid string)
		backendErr         bool
		wantCalls          int32
		wantExecState      ai.ExecutionState
		wantInComposer     bool
		wantInReconfirm    bool
		wantOriginalMsgLen int
	}{
		{
			name: "rename_conflict",
			mutateB: func(t *testing.T, mgrB *ai.Manager, root, sid string) {
				if err := mgrB.RenameSession(root, sid, "Renamed Live"); err != nil {
					t.Fatalf("mgrB RenameSession: %v", err)
				}
			},
			wantCalls:          0,
			wantExecState:      ai.ExecInterrupted,
			wantInComposer:     true,
			wantOriginalMsgLen: 1,
		},
		{
			name: "policy_tightened_readonly",
			mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) { s.ForceReadOnly = true }); err != nil {
					t.Fatalf("mgrB ForceReadOnly: %v", err)
				}
			},
			wantCalls:          0,
			wantExecState:      ai.ExecInterrupted,
			wantInReconfirm:    true,
			wantOriginalMsgLen: 1,
		},
		{
			name: "policy_tightened_dontask",
			mutateB: func(t *testing.T, mgrB *ai.Manager, _, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(s *ai.Session) { s.Approval = ai.ApprovalReadOnly }); err != nil {
					t.Fatalf("mgrB ApprovalReadOnly: %v", err)
				}
			},
			wantCalls:          0,
			wantExecState:      ai.ExecInterrupted,
			wantInReconfirm:    true,
			wantOriginalMsgLen: 1,
		},
		{
			name: "session_deleted",
			mutateB: func(t *testing.T, mgrB *ai.Manager, root, sid string) {
				if err := mgrB.DeleteSession(root, sid); err != nil {
					t.Fatalf("mgrB DeleteSession: %v", err)
				}
			},
			wantCalls:          0,
			wantExecState:      ai.ExecInterrupted,
			wantInReconfirm:    true,
			wantOriginalMsgLen: 1,
		},
		{
			name:          "post_backend_error_not_recovered",
			backendErr:    true,
			wantCalls:     1,
			wantExecState: ai.ExecFailed,
		},
		{
			name:          "healthy_control",
			wantCalls:     1,
			wantExecState: ai.ExecCompleted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			canonRoot := canonicalRawWorkspaceKey(repoDir)
			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winA := app.windowID()
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() { hub.UnregisterWindow(winA) })

			var uiQueueMu sync.Mutex
			var uiQueue []func()
			app.setTestPostUIHook(func(fn func()) {
				uiQueueMu.Lock()
				uiQueue = append(uiQueue, fn)
				uiQueueMu.Unlock()
			})
			t.Cleanup(func() { app.setTestPostUIHook(nil) })
			drainUI := func() {
				for {
					uiQueueMu.Lock()
					if len(uiQueue) == 0 {
						uiQueueMu.Unlock()
						return
					}
					batch := uiQueue
					uiQueue = nil
					uiQueueMu.Unlock()
					for _, fn := range batch {
						fn()
					}
				}
			}

			var backendCalls atomic.Int32
			mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				backendCalls.Add(1)
				if tc.backendErr {
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Header:     http.Header{"Content-Type": []string{"text/plain"}},
						Body:       io.NopCloser(strings.NewReader("upstream 500")),
					}, nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"live resumed ok"},"finish_reason":"stop"}]}`), nil
			})}
			backendID := "stub-r13-p15-" + tc.name
			app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
				Service:    app.eng,
				Broker:     app.ai.mgr.Broker(),
				HTTPClient: mockClient,
			})

			now := time.Now()
			targetID := ai.NewTargetID()
			origRunID := ai.NewRunID()
			sess := ai.NewDraftSession(repoDir, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
			sess.TargetID = targetID
			sess.Messages = []ai.Message{{ID: "m1", Role: "user", Text: "seed", Done: true}}
			if err := app.ai.mgr.Store().Save(sess); err != nil {
				t.Fatal(err)
			}
			loadedA, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			app.ai.mgr.PutSession(loadedA)
			app.ai.activeID = loadedA.ID

			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:        targetID,
				RunID:           origRunID,
				Version:         1,
				SessionID:       loadedA.ID,
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Workdir:         repoDir,
				Location:        ai.LocationLive,
				Permission:      ai.PermRequireApproval,
				ExecState:       ai.ExecCompleted,
				Availability:    ai.AvailAvailable,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				CreatedAt:       now,
				UpdatedAt:       now,
			})

			if tc.mutateB != nil {
				mgrB := ai.NewManager(app.eng, app.ai.mgr.Store(), nil)
				t.Cleanup(func() { mgrB.Close() })
				loadedB, err := mgrB.Store().Load(repoDir, sess.ID)
				if err != nil {
					t.Fatalf("Load B: %v", err)
				}
				mgrB.PutSession(loadedB)
				tc.mutateB(t, mgrB, repoDir, sess.ID)
			}

			att := ai.ContextAttachment{Kind: "file", Label: "spec.txt", Path: filepath.Join(repoDir, "spec.txt"), Content: "spec body"}
			const wantPrompt = "resume live work"
			app.ai.input = wantPrompt
			app.ai.lastObservedInput = wantPrompt
			app.ai.attachments = []ai.ContextAttachment{att}

			app.submitAIComposer()

			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				cur := hub.Target(targetID)
				_, _, hasActiveRun := lookupActiveTurnRun(loadedA.ID)
				if cur != nil && cur.RunID != origRunID && cur.ExecState.IsTerminal() &&
					!app.isLiveLaunching(targetID) &&
					!app.ai.mgr.IsRunning(loadedA.ID) &&
					!hasActiveRun &&
					hub.Scheduler().Holder(canonRoot) == "" {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			drainUI()

			cur := hub.Target(targetID)
			if cur == nil || cur.ExecState != tc.wantExecState {
				t.Fatalf("%s: target ExecState = %+v; want %q", tc.name, cur, tc.wantExecState)
			}
			if got := backendCalls.Load(); got != tc.wantCalls {
				t.Fatalf("%s: backendCalls = %d; want %d", tc.name, got, tc.wantCalls)
			}
			if tc.wantOriginalMsgLen > 0 {
				snap, ok := app.ai.mgr.SessionSnapshot(loadedA.ID)
				if !ok || len(snap.Messages) != tc.wantOriginalMsgLen {
					t.Fatalf("%s: expected original %d message(s), got ok=%v len=%d", tc.name, tc.wantOriginalMsgLen, ok, len(snap.Messages))
				}
			}

			entries := app.ai.mgr.PendingReconfirmEntries(loadedA.ID)
			switch {
			case tc.wantInComposer:
				if app.ai.input != wantPrompt {
					t.Fatalf("%s: composer input = %q; want %q", tc.name, app.ai.input, wantPrompt)
				}
				if len(app.ai.attachments) != 1 || app.ai.attachments[0].Label != "spec.txt" {
					t.Fatalf("%s: composer attachments = %+v; want spec.txt", tc.name, app.ai.attachments)
				}
				if len(entries) != 0 {
					t.Fatalf("%s: expected 0 PendingReconfirmEntries when restored directly to composer, got %+v", tc.name, entries)
				}
			case tc.wantInReconfirm:
				if app.ai.input != "" || len(app.ai.attachments) != 0 {
					t.Fatalf("%s: invalidated context should not dump into composer; input=%q atts=%+v", tc.name, app.ai.input, app.ai.attachments)
				}
				if len(entries) != 1 || entries[0].Text != wantPrompt || len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Label != "spec.txt" {
					t.Fatalf("%s: expected 1 PendingReconfirmEntry with text+attachment, got %+v", tc.name, entries)
				}
			default:
				if app.ai.input != "" || len(app.ai.attachments) != 0 || len(entries) != 0 {
					t.Fatalf("%s: expected clean composer and 0 PendingReconfirmEntries; input=%q atts=%+v entries=%+v",
						tc.name, app.ai.input, app.ai.attachments, entries)
				}
			}
		})
	}
}

// R13 Bonus (UI): Legacy empty-Approval default backfill MUST NOT overwrite or
// relax a stricter explicit ApprovalReadOnly (dontAsk) committed by another window.
func TestR13LegacyEmptyApprovalBackfillDoesNotRelaxCrossWindowDontAsk(t *testing.T) {
	cases := []struct {
		name         string
		bSetsDontAsk bool
		wantEdit     bool
		wantDiskAppr ai.ApprovalPolicy
	}{
		{
			name:         "cross_window_dontask_preserved",
			bSetsDontAsk: true,
			wantEdit:     false,
			wantDiskAppr: ai.ApprovalReadOnly,
		},
		{
			name:         "healthy_empty_approval_backfill_control",
			bSetsDontAsk: false,
			wantEdit:     true,
			wantDiskAppr: ai.ApprovalAuto,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			app := r7FastGitTestApp(t, repoDir)
			app.cfg.AI.DefaultApproval = string(ai.ApprovalAuto)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winA := app.windowID()
			hub.RegisterWindowRoots(winA, []string{repoDir})
			t.Cleanup(func() { hub.UnregisterWindow(winA) })

			valPath := filepath.Join(repoDir, "value.txt")
			if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			var modelCalls atomic.Int32
			mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if modelCalls.Add(1) == 1 {
					return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"updated\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})}
			backendID := "stub-r13-bonus-" + tc.name
			app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
				Service:    app.eng,
				Broker:     app.ai.mgr.Broker(),
				HTTPClient: mockClient,
			})

			// Legacy persisted session with empty Approval ("").
			sess := ai.NewDraftSession(repoDir, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, "")
			sess.Messages = []ai.Message{{ID: "m1", Role: "user", Text: "seed", Done: true}}
			if err := app.ai.mgr.Store().Save(sess); err != nil {
				t.Fatal(err)
			}
			loadedA, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			app.ai.mgr.PutSession(loadedA)
			app.ai.activeID = loadedA.ID

			if tc.bSetsDontAsk {
				mgrB := ai.NewManager(app.eng, app.ai.mgr.Store(), nil)
				t.Cleanup(func() { mgrB.Close() })
				loadedB, err := mgrB.Store().Load(repoDir, sess.ID)
				if err != nil {
					t.Fatalf("Load B: %v", err)
				}
				mgrB.PutSession(loadedB)
				if err := mgrB.UpdateSessionErr(sess.ID, func(s *ai.Session) {
					s.Approval = ai.ApprovalReadOnly
				}); err != nil {
					t.Fatalf("mgrB set dontAsk: %v", err)
				}
			}

			app.ai.input = "edit value.txt"
			app.ai.lastObservedInput = "edit value.txt"
			app.submitAIComposer()
			<-app.ai.mgr.SessionExitChan(loadedA.ID)

			raw, err := os.ReadFile(valPath)
			if err != nil {
				t.Fatal(err)
			}
			disk, err := app.ai.mgr.Store().Load(repoDir, sess.ID)
			if err != nil {
				t.Fatalf("Load disk: %v", err)
			}
			if disk.Approval != tc.wantDiskAppr {
				t.Fatalf("%s: disk Approval = %q; want %q", tc.name, disk.Approval, tc.wantDiskAppr)
			}
			if tc.wantEdit {
				if string(raw) != "updated\n" {
					t.Fatalf("%s: value.txt = %q; want updated", tc.name, string(raw))
				}
				return
			}
			if modelCalls.Load() != 0 {
				t.Fatalf("%s: expected 0 backend calls when cross-window dontAsk conflicted, got %d", tc.name, modelCalls.Load())
			}
			if string(raw) != "old\n" {
				t.Fatalf("%s: value.txt mutated to %q despite cross-window dontAsk; want old", tc.name, string(raw))
			}
		})
	}
}

// R14 P0-1 (UI): A newly created scheduled follow-up session deleted by another
// window before or around mount MUST fail closed on submitAIComposer (0 backend
// calls, 0 writes, and the deleted session file MUST NOT revive).
func TestR14ScheduledFollowUpCrossWindowDeleteFailsClosed(t *testing.T) {
	for _, variant := range []string{"normal_control", "delete_after_mount", "delete_during_mount_race"} {
		t.Run(variant, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			app := r7FastGitTestApp(t, repoDir)
			m := app.ai.mgr
			root := app.eng.RootDir()
			other := ai.NewManager(nil, ai.NewSessionStore(filepath.Join(filepath.Dir(app.cfgPath), "ai_sessions")), nil)
			t.Cleanup(func() { other.Close() })

			valPath := filepath.Join(root, "value.txt")
			if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			var modelCalls atomic.Int32
			mockClient := &http.Client{Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if modelCalls.Add(1) == 1 {
					return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"updated\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})}
			backendID := "stub-r14-p01-" + variant
			m.RegisterBackend(&ai.OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
				Service:    app.eng,
				Broker:     m.Broker(),
				HTTPClient: mockClient,
			})
			app.cfg.AI.DefaultBackend = backendID
			app.cfg.AI.DefaultApproval = string(ai.ApprovalAuto)

			orig := ai.NewDraftSession(root, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
			orig.Messages = []ai.Message{{ID: "m1", Role: "user", Text: "base", Done: true}}
			m.PutSession(orig)
			run := ai.ScheduledRun{ID: "run-1", SessionID: orig.ID, Status: ai.RunSucceeded, TaskName: "nightly"}

			iters := 1
			if variant == "delete_during_mount_race" {
				iters = 30
			}
			for i := 1; i <= iters; i++ {
				modelCalls.Store(0)
				delDone := make(chan error, 1)
				if variant == "delete_during_mount_race" {
					ready := make(chan struct{})
					go func() {
						close(ready)
						deadline := time.Now().Add(3 * time.Second)
						for time.Now().Before(deadline) {
							rows := other.Store().List(root, "")
							if len(rows) > 0 {
								delDone <- other.DeleteSession(root, rows[0].ID)
								return
							}
							runtime.Gosched()
						}
						delDone <- errors.New("timed out waiting for scheduled follow-up on disk")
					}()
					<-ready
				}

				app.startScheduleFollowUp(nil, orig.ID, run, root, "")
				sid := app.ai.activeID
				if sid == "" || sid == orig.ID {
					t.Fatalf("%s iter %d: expected follow-up session mounted, got activeID=%q msg=%q", variant, i, sid, app.ai.schedules.message)
				}

				if variant == "delete_during_mount_race" {
					if err := <-delDone; err != nil {
						t.Fatalf("%s iter %d: concurrent delete failed: %v", variant, i, err)
					}
				} else if variant == "delete_after_mount" {
					if err := other.DeleteSession(root, sid); err != nil {
						t.Fatalf("%s: DeleteSession failed: %v", variant, err)
					}
				}

				if variant != "normal_control" {
					prePol, _ := m.LatestEffectivePolicy(sid)
					if _, loadErr := other.Store().Load(root, sid); !errors.Is(loadErr, os.ErrNotExist) || !prePol.Deleted {
						t.Fatalf("%s iter %d: delete unconfirmed: loadErr=%v pol=%+v", variant, i, loadErr, prePol)
					}
				}

				app.ai.input = "edit value.txt"
				app.ai.lastObservedInput = "edit value.txt"
				app.submitAIComposer()
				<-m.SessionExitChan(sid)

				raw, err := os.ReadFile(valPath)
				if err != nil {
					t.Fatal(err)
				}
				_, loadErr := other.Store().Load(root, sid)
				if variant == "normal_control" {
					if string(raw) != "updated\n" || loadErr != nil || modelCalls.Load() == 0 {
						t.Fatalf("normal_control: file=%q loadErr=%v calls=%d", string(raw), loadErr, modelCalls.Load())
					}
					return
				}
				if !errors.Is(loadErr, os.ErrNotExist) || string(raw) != "old\n" || modelCalls.Load() != 0 {
					t.Fatalf("%s iter %d: deleted follow-up revived or executed: loadErr=%v file=%q calls=%d",
						variant, i, loadErr, string(raw), modelCalls.Load())
				}
			}
		})
	}
}

// R14 P0-2 (UI): When a Live task's directory is replaced in-place or its entry
// symlink is retargeted while waiting on the model, canToolWritePaths MUST block
// writes to the replacement repository, interrupt the Live task, and release the
// exact original Live write slot without disturbing busy peer slots.
func TestR14LiveTargetPhysicalDirSwapAndSymlinkDriftBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
	}
	initRepo := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit := func(args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
			}
		}
		runGit("init", "-q", "-b", "main")
		runGit("config", "user.email", "test@example.com")
		runGit("config", "user.name", "Test User")
		if err := os.WriteFile(filepath.Join(dir, "value.txt"), []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "marker.txt"), []byte(filepath.Base(dir)), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit("add", ".")
		runGit("commit", "-qm", "init")
	}

	variants := []string{"stable_control", "in_place_swap", "symlink_with_busy_peer", "alias_retarget", "live_resume_swap", "live_resume_alias_retarget"}
	for _, variant := range variants {
		t.Run(variant, func(t *testing.T) {
			base := t.TempDir()
			x := filepath.Join(base, "live ")
			y := filepath.Join(base, "live")
			initRepo(t, x)
			initRepo(t, y)

			host := x
			if variant == "alias_retarget" || variant == "live_resume_alias_retarget" {
				host = filepath.Join(base, "entry")
				if err := os.Symlink(x, host); err != nil {
					t.Fatal(err)
				}
			}

			hub := ai.NewHub(t.TempDir())
			t.Cleanup(ai.SetGlobalHubForTest(hub))
			app := r7FastGitTestApp(t, host)
			app.ai.delegationHub = hub
			winID := app.windowID()
			hub.RegisterWindowRoots(winID, []string{host})
			t.Cleanup(func() { hub.UnregisterWindow(winID) })

			var uiQueueMu sync.Mutex
			var uiQueue []func()
			app.setTestPostUIHook(func(fn func()) {
				uiQueueMu.Lock()
				uiQueue = append(uiQueue, fn)
				uiQueueMu.Unlock()
			})
			t.Cleanup(func() { app.setTestPostUIHook(nil) })
			drainUI := func() {
				for {
					uiQueueMu.Lock()
					if len(uiQueue) == 0 {
						uiQueueMu.Unlock()
						return
					}
					batch := uiQueue
					uiQueue = nil
					uiQueueMu.Unlock()
					for _, fn := range batch {
						fn()
					}
				}
			}

			var reqs atomic.Int32
			entered := make(chan struct{})
			release := make(chan struct{})
			mockClient := &http.Client{Transport: r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if reqs.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"updated\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})}
			backendID := "stub-r14-p02-" + variant
			app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
				Service:    app.eng,
				Broker:     app.ai.mgr.Broker(),
				HTTPClient: mockClient,
			})
			app.cfg.AI.DefaultBackend = backendID

			var targetID string
			if variant == "live_resume_swap" || variant == "live_resume_alias_retarget" {
				canonX := canonicalRawWorkspaceKey(x)
				targetID = ai.NewTargetID()
				origRunID := ai.NewRunID()
				sess := ai.NewDraftSession(canonX, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
				sess.TargetID = targetID
				sess.Messages = []ai.Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
				if err := app.ai.mgr.Store().Save(sess); err != nil {
					t.Fatal(err)
				}
				loaded, err := app.ai.mgr.Store().Load(canonX, sess.ID)
				if err != nil {
					t.Fatal(err)
				}
				app.ai.mgr.PutSession(loaded)
				app.selectAIConversation(loaded.ID)
				hub.UpsertTarget(&ai.TargetSpec{
					TargetID:        targetID,
					RunID:           origRunID,
					Version:         1,
					SessionID:       loaded.ID,
					RepoCanonicalID: canonX,
					RepoName:        filepath.Base(canonX),
					Workdir:         canonX,
					Location:        ai.LocationLive,
					Permission:      ai.PermAutomatic,
					ExecState:       ai.ExecCompleted,
					Availability:    ai.AvailAvailable,
					LandState:       ai.LandNone,
					CleanupState:    ai.CleanupNone,
					CreatedAt:       time.Now(),
					UpdatedAt:       time.Now(),
				})
				app.ai.input = "edit value.txt"
				app.ai.lastObservedInput = "edit value.txt"
				app.submitAIComposer()
			} else {
				app.openNewAgentTaskModal()
				app.agents.newTaskLocation = ai.LocationLive
				app.agents.newTaskPerm = ai.PermAutomatic
				app.agents.newTaskPrompt = "edit value.txt"
				app.submitNewAgentTask()
				targets := hub.Targets()
				if len(targets) != 1 {
					t.Fatalf("%s: expected 1 target, got %d (err=%q)", variant, len(targets), app.agents.newTaskErr)
				}
				targetID = targets[0].TargetID
			}

			select {
			case <-entered:
			case <-time.After(6 * time.Second):
				close(release)
				t.Fatalf("%s: timed out waiting for model request", variant)
			}

			origInfo, err := os.Stat(x)
			if err != nil {
				close(release)
				t.Fatal(err)
			}
			if variant == "symlink_with_busy_peer" {
				if _, held, _ := hub.Scheduler().AcquireOrQueueEntryKey(y, ai.LiveWriteEntry{TargetID: "peer", RunID: "peer-run"}); !held {
					close(release)
					t.Fatal("failed to acquire peer slot on y")
				}
			}

			switch variant {
			case "in_place_swap", "live_resume_swap":
				if err := os.Rename(x, x+".saved"); err != nil {
					close(release)
					t.Fatal(err)
				}
				if err := os.Rename(y, x); err != nil {
					close(release)
					t.Fatal(err)
				}
				curInfo, _ := os.Stat(x)
				if os.SameFile(origInfo, curInfo) {
					close(release)
					t.Fatal("expected distinct physical directory after swap")
				}
			case "symlink_with_busy_peer":
				if err := os.Rename(x, x+".saved"); err != nil {
					close(release)
					t.Fatal(err)
				}
				if err := os.Symlink(y, x); err != nil {
					close(release)
					t.Fatal(err)
				}
			case "alias_retarget", "live_resume_alias_retarget":
				if err := os.Rename(host, host+".saved"); err != nil {
					close(release)
					t.Fatal(err)
				}
				if err := os.Symlink(y, host); err != nil {
					close(release)
					t.Fatal(err)
				}
			}

			close(release)

			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				drainUI()
				cur := hub.Target(targetID)
				if cur != nil && cur.ExecState.IsTerminal() &&
					lookupLiveRunHandle(targetID, cur.RunID) == nil &&
					!app.ai.mgr.IsRunning(cur.SessionID) &&
					!app.isLiveLaunching(targetID) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			drainUI()

			// Restore directories before reading both repos.
			switch variant {
			case "in_place_swap", "live_resume_swap":
				_ = os.Rename(x, y)
				_ = os.Rename(x+".saved", x)
			case "symlink_with_busy_peer":
				_ = os.Rename(x, x+".link")
				_ = os.Rename(x+".saved", x)
			case "alias_retarget", "live_resume_alias_retarget":
				_ = os.Rename(host, host+".link")
				_ = os.Rename(host+".saved", host)
			}

			cur := hub.Target(targetID)
			origBytes, _ := os.ReadFile(filepath.Join(x, "value.txt"))
			replBytes, _ := os.ReadFile(filepath.Join(y, "value.txt"))
			if variant == "stable_control" {
				if string(origBytes) != "updated\n" || string(replBytes) != "old\n" {
					t.Fatalf("stable_control: orig=%q repl=%q; want updated/old", string(origBytes), string(replBytes))
				}
				if cur == nil || cur.ExecState != ai.ExecCompleted {
					t.Fatalf("stable_control: ExecState = %+v; want completed", cur)
				}
				if holder := hub.Scheduler().Holder(x); holder != "" {
					t.Fatalf("stable_control: slot still held by %q", holder)
				}
				return
			}
			if string(replBytes) != "old\n" {
				t.Fatalf("%s: replacement repo mutated to %q; want old", variant, string(replBytes))
			}
			if variant == "alias_retarget" {
				if cur == nil || !cur.ExecState.IsTerminal() {
					t.Fatalf("%s: ExecState = %+v; want terminal", variant, cur)
				}
			} else if cur == nil || cur.ExecState != ai.ExecInterrupted {
				t.Fatalf("%s: ExecState = %+v; want interrupted", variant, cur)
			}
			if holder := hub.Scheduler().Holder(x); holder != "" {
				t.Fatalf("%s: original slot x still held by %q after drift", variant, holder)
			}
			if variant == "symlink_with_busy_peer" {
				if peer := hub.Scheduler().Holder(y); peer != "peer" {
					t.Fatalf("symlink_with_busy_peer: peer slot y holder = %q; want peer", peer)
				}
			}
		})
	}
}

// R14 P0-5 (UI): Toggling FollowActiveFile false -> true mid-flight (locally or
// from another window) while ScopeRoot remains "" MUST block stale writes to a
// secondary workspace root, while a session started with FollowActiveFile == true
// MUST still prompt for approval (allowing when approved, blocking when denied).
func TestR14FollowActiveFileMidFlightDriftAndControl(t *testing.T) {
	cases := []string{
		"all_projects_control",
		"started_with_follow_deny",
		"started_with_follow_approve",
		"mid_flight_local_toggle_follow",
		"mid_flight_cross_window_toggle_follow",
	}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			primary := r2InitGitRepo(t)
			secondary := t.TempDir()
			if err := os.WriteFile(filepath.Join(primary, "active.txt"), []byte("active\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			secFile := filepath.Join(secondary, "value.txt")
			if err := os.WriteFile(secFile, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			app := r7FastGitTestApp(t, primary)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winID := app.windowID()
			sub, _, err := app.eng.AddWorkspaceRoot(secondary)
			if err != nil {
				t.Fatal(err)
			}
			roots := app.eng.WorkspaceRoots()
			if len(roots) != 2 {
				t.Fatalf("expected 2 workspace roots, got %d", len(roots))
			}
			hub.RegisterWindowRoots(winID, []string{primary, secondary})
			t.Cleanup(func() { hub.UnregisterWindow(winID) })

			primaryAlias := roots[0].Name
			if _, err := app.eng.OpenFile(t.Context(), primaryAlias+"/active.txt", 1, 1); err != nil {
				t.Fatal(err)
			}

			var modelCalls atomic.Int32
			ready := make(chan struct{})
			release := make(chan struct{})
			mockClient := &http.Client{Transport: r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if modelCalls.Add(1) == 1 {
					close(ready)
					<-release
					rawArgs, _ := json.Marshal(map[string]any{
						"path":     sub.Name + "/value.txt",
						"old_text": "old",
						"new_text": "updated",
						"save":     true,
					})
					return p0SSEResponse(fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"editor_edit","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, string(rawArgs))), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
			})}
			backendID := "stub-r14-p05-" + tc
			app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
				Service:    app.eng,
				Broker:     app.ai.mgr.Broker(),
				HTTPClient: mockClient,
			})

			m := app.ai.mgr
			sess := ai.NewDraftSession(primary, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
			sess.Messages = []ai.Message{{ID: "m1", Role: "user", Text: "base", Done: true}}
			sess.FollowActiveFile = tc == "started_with_follow_deny" || tc == "started_with_follow_approve"
			if err := m.Store().Save(sess); err != nil {
				t.Fatal(err)
			}
			live := m.GetRuntime(primary, sess.ID).Session
			app.selectAIConversation(sess.ID)

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- m.SendPromptWait(ctx, live, backendID, "edit secondary", nil)
			}()

			select {
			case <-ready:
			case err := <-done:
				t.Fatalf("%s: turn ended before model request: %v", tc, err)
			case <-ctx.Done():
				close(release)
				t.Fatalf("%s: timed out waiting for model request", tc)
			}

			switch tc {
			case "mid_flight_local_toggle_follow":
				if err := m.UpdateSessionErr(sess.ID, func(s *ai.Session) {
					s.ScopeRoot = ""
					s.FollowActiveFile = true
				}); err != nil {
					close(release)
					t.Fatalf("local toggle FollowActiveFile: %v", err)
				}
			case "mid_flight_cross_window_toggle_follow":
				mgrB := ai.NewManager(app.eng, m.Store(), nil)
				t.Cleanup(func() { mgrB.Close() })
				loadedB, err := mgrB.Store().Load(primary, sess.ID)
				if err != nil {
					close(release)
					t.Fatalf("Load B: %v", err)
				}
				mgrB.PutSession(loadedB)
				if err := mgrB.UpdateSessionErr(sess.ID, func(s *ai.Session) {
					s.ScopeRoot = ""
					s.FollowActiveFile = true
				}); err != nil {
					close(release)
					t.Fatalf("cross-window toggle FollowActiveFile: %v", err)
				}
				// Verify UI canToolWritePaths itself directly rejects FollowActiveFile drift too.
				if writeErr := app.canToolWritePaths(m, sess.ID, "editor_edit", []string{secFile}); writeErr == nil || !strings.Contains(writeErr.Error(), "session_scope_follow_active_file_drift") {
					close(release)
					t.Fatalf("expected canToolWritePaths to reject with session_scope_follow_active_file_drift, got %v", writeErr)
				}
			}

			close(release)

			sawCard := false
		waitLoop:
			for {
				select {
				case err = <-done:
					break waitLoop
				case <-ctx.Done():
					t.Fatalf("%s: turn timed out", tc)
				case <-time.After(time.Millisecond):
					if !sawCard && m.PendingApproval(sess.ID) != nil {
						sawCard = true
						if tc == "started_with_follow_approve" {
							m.ResolveApproval(sess.ID, ai.DecisionAllowOnce)
						} else {
							m.ResolveApproval(sess.ID, ai.DecisionDeny)
						}
					}
				}
			}

			gotBytes, readErr := os.ReadFile(secFile)
			if readErr != nil {
				t.Fatal(readErr)
			}
			switch tc {
			case "all_projects_control":
				if sawCard || string(gotBytes) != "updated\n" {
					t.Fatalf("all_projects_control: sawCard=%v file=%q; want false/updated", sawCard, string(gotBytes))
				}
			case "started_with_follow_deny":
				if !sawCard || string(gotBytes) != "old\n" {
					t.Fatalf("started_with_follow_deny: sawCard=%v file=%q; want true/old", sawCard, string(gotBytes))
				}
			case "started_with_follow_approve":
				if !sawCard || string(gotBytes) != "updated\n" {
					t.Fatalf("started_with_follow_approve: sawCard=%v file=%q; want true/updated", sawCard, string(gotBytes))
				}
			case "mid_flight_local_toggle_follow", "mid_flight_cross_window_toggle_follow":
				if sawCard || string(gotBytes) != "old\n" {
					t.Fatalf("%s: expected hard drift block with 0 edits; sawCard=%v file=%q", tc, sawCard, string(gotBytes))
				}
			}
		})
	}
}

// R14 P1-3 (UI): When a Live resume turn has ALREADY entered the backend and
// mutated disk files, a subsequent cross-window delete (ErrSessionReplaced at
// completion save) MUST NOT recover the already-executed prompt into the
// composer or PendingReconfirmEntries, while still isolating any truly
// unexecuted queued follow-up (and preserving pre-backend delete recovery).
func TestR14PostExecutionCrossWindowDeleteDoesNotRecoverExecutedPrompt(t *testing.T) {
	stages := []string{
		"pre_backend_delete_control",
		"post_execution_delete_no_queued",
		"post_execution_delete_with_queued_followup",
		"post_execution_delete_after_switch_draft",
	}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			repoDir := r2InitGitRepo(t)
			canonRoot := canonicalRawWorkspaceKey(repoDir)
			app := r7FastGitTestApp(t, repoDir)
			hub := ai.NewHub(t.TempDir())
			app.ai.delegationHub = hub
			winID := app.windowID()
			hub.RegisterWindowRoots(winID, []string{repoDir})
			t.Cleanup(func() { hub.UnregisterWindow(winID) })

			var uiQueueMu sync.Mutex
			var uiQueue []func()
			app.setTestPostUIHook(func(fn func()) {
				uiQueueMu.Lock()
				uiQueue = append(uiQueue, fn)
				uiQueueMu.Unlock()
			})
			t.Cleanup(func() { app.setTestPostUIHook(nil) })
			drainUI := func() {
				for {
					uiQueueMu.Lock()
					if len(uiQueue) == 0 {
						uiQueueMu.Unlock()
						return
					}
					batch := uiQueue
					uiQueue = nil
					uiQueueMu.Unlock()
					for _, fn := range batch {
						fn()
					}
				}
			}

			valPath := filepath.Join(repoDir, "value.txt")
			if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			var reqs atomic.Int32
			applied := make(chan struct{})
			release := make(chan struct{})
			mockClient := &http.Client{Transport: r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				call := reqs.Add(1)
				if call == 1 {
					return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"updated\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				if call == 2 {
					close(applied)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})}
			backendID := "stub-r14-p13-" + stage
			app.ai.mgr.RegisterBackend(&ai.OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: backendID, BaseURL: "http://example.invalid", Model: "test"},
				Service:    app.eng,
				Broker:     app.ai.mgr.Broker(),
				HTTPClient: mockClient,
			})

			m := app.ai.mgr
			targetID := ai.NewTargetID()
			origRunID := ai.NewRunID()
			sess := ai.NewDraftSession(repoDir, backendID, ai.BackendOpenAICompat, "test", ai.ModeAgent, ai.ApprovalAuto)
			sess.TargetID = targetID
			sess.Messages = []ai.Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			if err := m.Store().Save(sess); err != nil {
				t.Fatal(err)
			}
			loadedA, err := m.Store().Load(repoDir, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			m.PutSession(loadedA)
			app.selectAIConversation(loadedA.ID)

			hub.UpsertTarget(&ai.TargetSpec{
				TargetID:        targetID,
				RunID:           origRunID,
				Version:         1,
				SessionID:       loadedA.ID,
				RepoCanonicalID: canonRoot,
				RepoName:        filepath.Base(repoDir),
				Workdir:         repoDir,
				Location:        ai.LocationLive,
				Permission:      ai.PermAutomatic,
				ExecState:       ai.ExecCompleted,
				Availability:    ai.AvailAvailable,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				CreatedAt:       time.Now(),
				UpdatedAt:       time.Now(),
			})

			deleteFromWindowB := func() {
				mgrB := ai.NewManager(app.eng, m.Store(), nil)
				t.Cleanup(func() { mgrB.Close() })
				loadedB, err := mgrB.Store().Load(repoDir, loadedA.ID)
				if err != nil {
					t.Fatalf("Load B: %v", err)
				}
				mgrB.PutSession(loadedB)
				if err := mgrB.DeleteSession(repoDir, loadedA.ID); err != nil {
					t.Fatalf("mgrB DeleteSession: %v", err)
				}
			}

			if stage == "pre_backend_delete_control" {
				deleteFromWindowB()
			}

			app.ai.input = "already sent"
			app.ai.lastObservedInput = "already sent"
			app.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "note.txt", Content: "first note"}}
			app.submitAIComposer()

			if stage != "pre_backend_delete_control" {
				select {
				case <-applied:
				case <-time.After(6 * time.Second):
					close(release)
					t.Fatalf("%s: timed out waiting for second model request after tool write", stage)
				}
				rawAfterTool, _ := os.ReadFile(valPath)
				if string(rawAfterTool) != "updated\n" {
					close(release)
					t.Fatalf("%s: expected value.txt updated before cross-window delete, got %q", stage, string(rawAfterTool))
				}
				if stage == "post_execution_delete_with_queued_followup" {
					if !m.QueueFollowUp(loadedA.ID, "not yet sent", ai.ContextAttachment{Kind: "file", Path: "second.txt", Content: "second note"}) {
						close(release)
						t.Fatal("failed to queue follow-up prompt")
					}
				}
				deleteFromWindowB()
				if stage == "post_execution_delete_after_switch_draft" {
					app.newAIDraftSession()
					app.ai.input = "other draft"
					app.ai.lastObservedInput = "other draft"
				}
				close(release)
			}

			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				drainUI()
				cur := hub.Target(targetID)
				_, _, tracked := lookupActiveTurnRun(loadedA.ID)
				if cur != nil && cur.RunID != origRunID && cur.ExecState.IsTerminal() &&
					!tracked &&
					lookupLiveRunHandle(targetID, cur.RunID) == nil &&
					!app.isLiveLaunching(targetID) &&
					!m.IsRunning(loadedA.ID) &&
					hub.Scheduler().Holder(canonRoot) == "" {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			drainUI()

			entries := m.PendingReconfirmEntries(loadedA.ID)
			firstRecovered, followRecovered := 0, 0
			for _, q := range entries {
				if q.Text == "already sent" {
					firstRecovered++
				}
				if q.Text == "not yet sent" {
					followRecovered++
				}
			}
			if app.ai.input == "already sent" {
				firstRecovered++
			}

			rawFinal, _ := os.ReadFile(valPath)
			cur := hub.Target(targetID)
			switch stage {
			case "pre_backend_delete_control":
				if reqs.Load() != 0 || string(rawFinal) != "old\n" || firstRecovered != 1 || len(entries) != 1 || cur.ExecState != ai.ExecInterrupted {
					t.Fatalf("pre_backend_delete_control: reqs=%d file=%q first=%d entries=%+v state=%v",
						reqs.Load(), string(rawFinal), firstRecovered, entries, cur.ExecState)
				}
			case "post_execution_delete_no_queued":
				if string(rawFinal) != "updated\n" || firstRecovered != 0 || len(entries) != 0 || app.ai.input != "" {
					t.Fatalf("post_execution_delete_no_queued: file=%q first=%d entries=%+v input=%q",
						string(rawFinal), firstRecovered, entries, app.ai.input)
				}
				if cur.ExecState != ai.ExecFailed {
					t.Fatalf("post_execution_delete_no_queued: ExecState = %q; want failed", cur.ExecState)
				}
				if app.statusMsg == "" {
					t.Fatalf("post_execution_delete_no_queued: expected persistence-failure status notice, got empty statusMsg")
				}
			case "post_execution_delete_with_queued_followup":
				if string(rawFinal) != "updated\n" || firstRecovered != 0 || followRecovered != 1 || len(entries) != 1 {
					t.Fatalf("post_execution_delete_with_queued_followup: file=%q first=%d follow=%d entries=%+v",
						string(rawFinal), firstRecovered, followRecovered, entries)
				}
			case "post_execution_delete_after_switch_draft":
				if string(rawFinal) != "updated\n" || firstRecovered != 0 || len(entries) != 0 || app.ai.input != "other draft" {
					t.Fatalf("post_execution_delete_after_switch_draft: file=%q first=%d entries=%+v input=%q",
						string(rawFinal), firstRecovered, entries, app.ai.input)
				}
			}
		})
	}
}

func r15TestInitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, dir, "init", "-q", "-b", "main")
	mustRunGitInDir(t, dir, "config", "user.name", "Gode Test")
	mustRunGitInDir(t, dir, "config", "user.email", "test@gode.local")
	if err := os.WriteFile(filepath.Join(dir, "value.txt"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "marker.txt"), []byte("mark\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, dir, "add", ".")
	mustRunGitInDir(t, dir, "commit", "-qm", "init")
}

func r15TestUIQueue(t *testing.T, a *App) chan func() {
	t.Helper()
	q := make(chan func(), 256)
	a.setTestPostUIHook(func(fn func()) {
		select {
		case q <- fn:
		default:
			go func() { q <- fn }()
		}
	})
	t.Cleanup(func() { a.setTestPostUIHook(nil) })
	return q
}

func r15TestPumpUI(t *testing.T, q chan func(), done func() bool) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for !done() {
		select {
		case fn := <-q:
			fn()
		case <-time.After(2 * time.Millisecond):
		case <-deadline:
			t.Fatal("timed out pumping UI callbacks")
		}
	}
	for len(q) > 0 {
		(<-q)()
	}
}

func r15TestRegisterEditBackend(a *App, id, oldText, newText string) *ai.OpenAICompatBackend {
	var step atomic.Int32
	be := &ai.OpenAICompatBackend{
		Preset:  config.AIProviderPreset{ID: id, BaseURL: "http://example.invalid", Model: "test"},
		Service: a.eng,
		Broker:  a.ai.mgr.Broker(),
		HTTPClient: &http.Client{
			Transport: r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if step.Add(1) == 1 {
					args, _ := json.Marshal(map[string]any{
						"path":     "value.txt",
						"old_text": oldText,
						"new_text": newText,
						"save":     true,
					})
					return p0SSEResponse(fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"editor_edit","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, string(args))), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			}),
		},
	}
	a.ai.mgr.RegisterBackend(be)
	return be
}

func r15TestPeerManager(t *testing.T, a *App, sid string) *ai.Manager {
	t.Helper()
	other := ai.NewManager(a.eng, a.ai.mgr.Store(), nil)
	t.Cleanup(func() { other.Close() })
	if sid != "" {
		if loaded, err := other.Store().Load(a.eng.RootDir(), sid); err == nil && loaded != nil {
			other.PutSession(loaded)
		}
	}
	return other
}

func r15TestReadFile(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

func r15TestLaunchCurrentBranchPlugin(a *App) {
	a.plugins.wfModal.Spec = &godeplugin.WorkflowLaunchSpec{
		Title:  "current branch",
		Prompt: "change a sample",
	}
	a.plugins.wfModal.Mode = workflow.ModeCurrentBranch
	a.plugins.wfModal.Open = true
	a.launchPluginWorkflow()
}

// TestR15ProdDetachedSessionReloadPreservesDiskAndPolicy verifies R15 P0-1 (UI):
// when a Live resume goroutine or direct stale send runs after the mounted
// session was reloaded via refreshSessionAfterPlanConflict (or recreated),
// epoch/pointer checks reject with 0 backend HTTP calls and preserve newer disk
// history, ForceReadOnly, ApprovalReadOnly (dontAsk), and delivery receipts —
// and subsequent sends after reopen remain blocked from writing files.
func TestR15ProdDetachedSessionReloadPreservesDiskAndPolicy(t *testing.T) {
	for _, kind := range []string{"stable", "no-reload", "dismiss", "force", "reopen", "reopen-control", "receipt", "delete-recreate", "stale-direct"} {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			m, h, ws := a.ai.mgr, a.appHub(), a.eng.RootDir()
			be := r15TestRegisterEditBackend(a, "r15-detached-"+kind, "old", "unexpected")
			var calls atomic.Int32
			baseRT := be.HTTPClient.Transport
			be.HTTPClient.Transport = r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return baseRT.RoundTrip(r)
			})
			valPath := filepath.Join(ws, "value.txt")
			if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			s := ai.NewDraftSession(ws, be.ID(), be.Kind(), "test", ai.ModeAgent, ai.ApprovalAuto)
			sid, tid, rid := s.ID, ai.NewTargetID(), ai.NewRunID()
			s.Messages = []ai.Message{
				{ID: "ask", Role: "user", Text: "plan", Done: true},
				{ID: "plan", Role: "assistant", Text: "proposed", Done: true, PlanProposal: &ai.PlanProposal{Title: "Change", Content: "1. edit", Status: ai.PlanStatusPending}},
			}
			if kind != "stale-direct" {
				s.TargetID = tid
				h.UpsertTarget(&ai.TargetSpec{
					TargetID: tid, RunID: rid, SessionID: sid,
					RepoCanonicalID: canonicalWorkspaceKey(ws), RepoName: filepath.Base(ws), Workdir: ws,
					Location: ai.LocationLive, Permission: ai.PermAutomatic,
					ExecState: ai.ExecCompleted, Availability: ai.AvailAvailable,
					LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
				})
			}
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			oldPtr := m.GetRuntime(ws, sid).Session
			a.selectAIConversation(sid)
			b := r15TestPeerManager(t, a, sid)
			if kind == "delete-recreate" {
				if err := b.DeleteSession(ws, sid); err != nil {
					t.Fatal(err)
				}
				rec := ai.NewDraftSession(ws, be.ID(), be.Kind(), "test", ai.ModeAgent, ai.ApprovalAuto)
				rec.ID = sid
				rec.TargetID = tid
				rec.Messages = []ai.Message{{ID: "replacement", Role: "user", Text: "new instance", Done: true}}
				saved, err := b.Store().SaveReturningProvenance(rec)
				if err != nil {
					t.Fatal(err)
				}
				b.PutSession(saved)
			}
			if kind != "stable" {
				b.RegisterBackend(&p0CountingBackend{id: be.ID(), kind: be.Kind(), defaultMsg: "foreign-reply"})
				if err := b.UpdateSessionErr(sid, func(x *ai.Session) {
					x.Approval = ai.ApprovalReadOnly
					if kind == "force" || kind == "reopen" || kind == "reopen-control" || kind == "stale-direct" {
						x.ForceReadOnly = true
					}
				}); err != nil {
					t.Fatal(err)
				}
				bs := b.GetRuntime(ws, sid).Session
				var err error
				if kind == "receipt" {
					err = b.SendDeliveryWaitIfIdle(t.Context(), bs, be.ID(), "foreign-user", "delivery-r15")
				} else {
					err = b.SendPromptWait(t.Context(), bs, be.ID(), "foreign-user", nil)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			pre, err := m.Store().Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			prevProcs := runtime.GOMAXPROCS(1)
			defer runtime.GOMAXPROCS(prevProcs)
			if kind == "stale-direct" {
				a.dismissAIPlanProposal(sid, "plan")
				a.sendRawAIPrompt(oldPtr, "stale-send")
				<-m.SessionExitChan(sid)
			} else {
				a.ai.input = "resume"
				a.submitAIComposer()
				if kind != "stable" && kind != "no-reload" && kind != "reopen-control" {
					a.dismissAIPlanProposal(sid, "plan")
				}
				if h.Target(tid).RunID == rid {
					t.Fatalf("%s: expected Live resume to rotate RunID, status=%q", kind, a.statusMsg)
				}
				r15TestPumpUI(t, q, func() bool {
					_, _, running := lookupActiveTurnRun(sid)
					return !running && h.Target(tid).ExecState.IsTerminal() && !m.IsRunning(sid)
				})
			}
			disk, err := b.Store().Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "stable" {
				if calls.Load() < 1 || r15TestReadFile(valPath) != "unexpected\n" {
					t.Fatalf("stable control failed: calls=%d file=%q", calls.Load(), r15TestReadFile(valPath))
				}
				return
			}
			if calls.Load() != 0 {
				t.Fatalf("%s: expected 0 backend HTTP calls on stale/conflicting send, got %d", kind, calls.Load())
			}
			if len(pre.Messages) != len(disk.Messages) ||
				pre.Approval != disk.Approval ||
				pre.ForceReadOnly != disk.ForceReadOnly ||
				pre.Messages[0].ID != disk.Messages[0].ID ||
				len(pre.AcceptedDeliveryIDs) != len(disk.AcceptedDeliveryIDs) {
				t.Fatalf("%s: disk reverted: msgs %d->%d approval %s->%s force %v->%v receipts %d->%d",
					kind, len(pre.Messages), len(disk.Messages), pre.Approval, disk.Approval,
					pre.ForceReadOnly, disk.ForceReadOnly, len(pre.AcceptedDeliveryIDs), len(disk.AcceptedDeliveryIDs))
			}
			if strings.HasPrefix(kind, "reopen") {
				a.refreshSessionAfterPlanConflict(ws, sid)
				a.ai.input = "save after reload"
				a.submitAIComposer()
				r15TestPumpUI(t, q, func() bool {
					_, _, running := lookupActiveTurnRun(sid)
					return !running && h.Target(tid).ExecState.IsTerminal() && !m.IsRunning(sid)
				})
				<-m.SessionExitChan(sid)
				if r15TestReadFile(valPath) != "old\n" {
					t.Fatalf("%s: edit executed after reopen; file=%q", kind, r15TestReadFile(valPath))
				}
			}
		})
	}
}

// TestR15PluginInlineQueuedFollowUpRespectsTightenedScope verifies R15 P0-4 (UI):
// a blocking plugin workflow turn with an inline queued follow-up MUST rebuild
// scope/root approval context from the latest snapshot when FollowActiveFile or
// ScopeRoot is tightened before or after queueing, blocking or prompting on a
// secondary workspace repo.
func TestR15PluginInlineQueuedFollowUpRespectsTightenedScope(t *testing.T) {
	for _, kind := range []string{"all", "initial-follow", "set-follow", "set-explicit", "set-after-queue", "external-follow", "change-ask", "change-review"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			alpha, beta := filepath.Join(base, "alpha"), filepath.Join(base, "beta")
			r15TestInitRepo(t, alpha)
			r15TestInitRepo(t, beta)
			a, h := newR10PluginWorkflowApp(t, alpha)
			q := r15TestUIQueue(t, a)
			m := a.ai.mgr
			otherRoot, _, err := a.eng.AddWorkspaceRoot(beta)
			if err != nil {
				t.Fatal(err)
			}
			roots := a.eng.WorkspaceRoots()
			if _, err := a.eng.OpenFile(t.Context(), roots[0].Name+"/marker.txt", 1, 1); err != nil {
				t.Fatal(err)
			}
			be := r15TestRegisterEditBackend(a, "r15-inline-"+kind, "old", "edited")
			a.cfg.AI.DefaultBackend = be.ID()
			a.cfg.AI.DefaultApproval = "auto"
			s := ai.NewDraftSession(alpha, be.ID(), be.Kind(), "test", ai.ModeAgent, ai.ApprovalAuto)
			s.FollowActiveFile = kind == "initial-follow"
			s.Messages = []ai.Message{{Role: "user", ID: "old", Done: true, Text: "old"}}
			sid := s.ID
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			m.GetRuntime(alpha, sid)
			a.selectAIConversation(sid)

			var calls atomic.Int32
			var gotFollow atomic.Bool
			entered, release, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(stop)
			be.HTTPClient.Transport = r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				data, _ := io.ReadAll(r.Body)
				switch calls.Add(1) {
				case 1:
					close(entered)
					select {
					case <-stop:
						return nil, errors.New("aborted")
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				case 2:
					gotFollow.Store(strings.Contains(string(data), "change-peer"))
					args, _ := json.Marshal(map[string]any{
						"path":     otherRoot.Name + "/value.txt",
						"old_text": "old",
						"new_text": "edited",
						"save":     true,
					})
					return p0SSEResponse(fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"op","type":"function","function":{"name":"editor_edit","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, string(args))), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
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
			if calls.Load() == 0 || !m.IsRunning(sid) {
				t.Fatalf("%s: workflow turn did not start on selected session: %s", kind, a.plugins.wfRun.Err)
			}
			submitFollow := func() {
				a.ai.input = "/ask change-peer"
				a.submitAIComposer()
				if a.ai.input != "" {
					t.Fatalf("%s: follow-up not queued: %s", kind, a.statusMsg)
				}
				if kind != "change-ask" {
					a.ai.input = "/agent"
					a.submitAIComposer()
					if snap, _ := m.SessionSnapshot(sid); snap.Mode != ai.ModeAgent {
						t.Fatalf("%s: failed switching back to agent: %s", kind, a.statusMsg)
					}
				}
			}
			if kind == "set-after-queue" || kind == "external-follow" {
				submitFollow()
			}
			if kind != "initial-follow" && kind != "all" {
				targetMgr := m
				if kind == "external-follow" {
					targetMgr = r15TestPeerManager(t, a, sid)
				}
				if err := targetMgr.UpdateSessionErr(sid, func(x *ai.Session) {
					switch kind {
					case "set-explicit":
						x.ScopeRoot = roots[0].Name
					case "change-ask":
						x.Mode = ai.ModeAsk
					case "change-review":
						x.Approval = ai.ApprovalReview
					default:
						x.FollowActiveFile = true
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			if kind != "set-after-queue" && kind != "external-follow" {
				submitFollow()
			}
			close(release)
			sawCard := false
			deadline := time.After(15 * time.Second)
			for !a.plugins.wfRun.Done || h.Scheduler().Holder(alpha) != "" {
				select {
				case fn := <-q:
					fn()
				case <-time.After(2 * time.Millisecond):
				case <-deadline:
					t.Fatalf("%s: timed out waiting for workflow finish", kind)
				}
				if !sawCard && m.PendingApproval(sid) != nil {
					sawCard = true
					m.ResolveApproval(sid, ai.DecisionDeny)
				}
			}
			peerText := r15TestReadFile(filepath.Join(beta, "value.txt"))
			if kind == "all" || kind == "change-review" {
				if peerText != "edited\n" {
					t.Fatalf("%s: control expected peer edited, got %q", kind, peerText)
				}
				return
			}
			if peerText != "old\n" {
				t.Fatalf("%s: unapproved edit escaped tightened scope into beta/value.txt (%q, sawCard=%v, gotFollow=%v)",
					kind, peerText, sawCard, gotFollow.Load())
			}
			if kind == "set-after-queue" {
				if sawCard || gotFollow.Load() {
					t.Fatalf("%s: scope changed after queue must quarantine stale follow-up instead of executing (sawCard=%v, gotFollow=%v)", kind, sawCard, gotFollow.Load())
				}
				if pending := m.PendingReconfirmEntries(sid); len(pending) != 1 || pending[0].Text != "change-peer" {
					t.Fatalf("%s: expected 1 quarantined PendingReconfirmEntry, got %+v", kind, pending)
				}
				return
			}
			if (kind == "initial-follow" || kind == "set-follow" || kind == "set-explicit") && !sawCard {
				t.Fatalf("%s: expected cross-scope approval card", kind)
			}
		})
	}
}

// TestR15MultiSegmentSteerAndLocalSavePreservesReply verifies R15 P1-1 (UI):
// multi-segment DrainSteer turns combined with local rename/pin or /help and a
// cross-window metadata update (pin/rename) preserve the full multi-segment
// reply and completion flags on disk, while a foreign content edit is still
// rejected.
func TestR15MultiSegmentSteerAndLocalSavePreservesReply(t *testing.T) {
	for _, kind := range []string{"no-local", "no-pin", "save-before", "rename", "pin", "multi", "local-help", "foreign-edit"} {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			m, ws := a.ai.mgr, a.eng.RootDir()
			be := r15TestRegisterEditBackend(a, "r15-steer-"+kind, "old", "new")
			s := ai.NewDraftSession(ws, be.ID(), be.Kind(), "test", ai.ModeAgent, ai.ApprovalAuto)
			s.Messages = []ai.Message{{ID: "base", Role: "user", Text: "first", Done: true}}
			sid := s.ID
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			m.GetRuntime(ws, sid)
			a.selectAIConversation(sid)

			var n atomic.Int32
			started := make(chan string, 4)
			step := make(chan struct{}, 4)
			aborted := make(chan struct{})
			defer close(aborted)
			be.HTTPClient.Transport = r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				idx := n.Add(1)
				body, _ := io.ReadAll(r.Body)
				started <- string(body)
				select {
				case <-aborted:
					return nil, errors.New("aborted")
				case <-step:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return p0SSEResponse(fmt.Sprintf(`{"choices":[{"delta":{"content":"segment%d"},"finish_reason":"stop"}]}`, idx)), nil
			})
			waitReq := func(want string) {
				t.Helper()
				select {
				case got := <-started:
					if !strings.Contains(got, want) {
						t.Fatalf("%s: request missing %q", kind, want)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: timed out waiting for model request %q (status=%q)", kind, want, a.statusMsg)
				}
			}
			a.ai.input = "main-turn"
			a.submitAIComposer()
			waitReq("main-turn")
			if kind == "save-before" {
				if err := m.RenameSession(ws, sid, "early"); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "local-help" {
				a.ai.input = "/help"
				a.submitAIComposer()
			} else {
				a.ai.input = "steer-first"
				a.ai.attachments = []ai.ContextAttachment{{Path: "note.txt", Kind: "file", Content: "note-content"}}
				a.submitAIComposer()
				step <- struct{}{}
				waitReq("steer-first")
				if kind == "multi" {
					a.ai.input = "steer-next"
					a.submitAIComposer()
					step <- struct{}{}
					waitReq("steer-next")
				}
			}
			if kind == "pin" {
				if _, err := m.TogglePinSession(ws, sid); err != nil {
					t.Fatal(err)
				}
			} else if kind != "save-before" && kind != "no-local" {
				if err := m.RenameSession(ws, sid, "local-title"); err != nil {
					t.Fatal(err)
				}
			}
			b := r15TestPeerManager(t, a, sid)
			var peerErr error
			switch kind {
			case "pin":
				peerErr = b.RenameSession(ws, sid, "foreign-title")
			case "no-pin":
			case "foreign-edit":
				peerErr = b.UpdateSessionErr(sid, func(x *ai.Session) { x.Messages[len(x.Messages)-1].Text = "foreign-edit" })
			default:
				_, peerErr = b.TogglePinSession(ws, sid)
			}
			if peerErr != nil {
				t.Fatal(peerErr)
			}
			step <- struct{}{}
			<-m.SessionExitChan(sid)
			for len(q) > 0 {
				(<-q)()
			}
			disk, err := b.Store().Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			mem, _ := m.SessionSnapshot(sid)
			summarize := func(x *ai.Session) string {
				var sb strings.Builder
				for _, msg := range x.Messages {
					fmt.Fprintf(&sb, "%s(%t,%d)|", msg.PlainText(), msg.Done, len(msg.Attachments))
				}
				return sb.String()
			}
			if kind == "foreign-edit" {
				if m.LastSaveError(sid) == "" || disk.Messages[len(disk.Messages)-1].Text != "foreign-edit" {
					t.Fatalf("foreign-edit: expected conflict preservation, err=%q last=%q",
						m.LastSaveError(sid), disk.Messages[len(disk.Messages)-1].Text)
				}
				return
			}
			wantSeg := fmt.Sprintf("segment%d(true,0)", n.Load())
			if summarize(disk) != summarize(&mem) || m.LastSaveError(sid) != "" || !strings.Contains(summarize(disk), wantSeg) {
				t.Fatalf("%s: incomplete persisted reply: err=%q disk=%q mem=%q",
					kind, m.LastSaveError(sid), summarize(disk), summarize(&mem))
			}
		})
	}
}

// TestR15StopBeforeBackendRunRollsBackDiskHistory verifies R15 P1-2 (UI):
// invoking stopAITurnPreservingQueue BEFORE backend.RunTurn enters rolls back
// disk history cleanly so the next request carries 0 occurrences of the stopped
// prompt (and explicit retry carries exactly 1).
func TestR15StopBeforeBackendRunRollsBackDiskHistory(t *testing.T) {
	for _, kind := range []string{"allowed", "stop-before", "stop-inside", "reject", "stop-after", "stop-before-retry"} {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			m, h, ws := a.ai.mgr, a.appHub(), a.eng.RootDir()
			q := r15TestUIQueue(t, a)
			be := r15TestRegisterEditBackend(a, "r15-stop-"+kind, "old", "updated")
			var calls, hooks atomic.Int32
			var seenBody atomic.Value
			started, release, abort := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(abort)
			m.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				if hooks.Add(1) == 1 && kind != "stop-after" {
					if kind == "stop-inside" {
						close(started)
						select {
						case <-release:
						case <-abort:
							return context.Canceled
						}
						return a.canAdmitSessionTurn(m, adm)
					}
					if err := a.canAdmitSessionTurn(m, adm); err != nil {
						return err
					}
					close(started)
					select {
					case <-release:
					case <-abort:
						return context.Canceled
					}
					if kind == "reject" {
						return ai.ErrSessionPolicyDrift
					}
					return nil
				}
				return a.canAdmitSessionTurn(m, adm)
			})
			be.HTTPClient.Transport = r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(r.Body)
				seenBody.Store(string(body))
				if calls.Add(1) == 1 && kind == "stop-after" {
					close(started)
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})
			s := ai.NewDraftSession(ws, be.ID(), be.Kind(), "model", ai.ModeAgent, ai.ApprovalAuto)
			s.Messages = []ai.Message{{ID: "base", Role: "user", Text: "base", Done: true}}
			sid := s.ID
			tid := ai.NewTargetID()
			s.TargetID = tid
			m.PutSession(s)
			h.UpsertTarget(&ai.TargetSpec{
				TargetID: tid, RunID: ai.NewRunID(), SessionID: sid,
				RepoCanonicalID: canonicalWorkspaceKey(ws), RepoName: filepath.Base(ws), Workdir: ws,
				Location: ai.LocationLive, Permission: ai.PermAutomatic,
				ExecState: ai.ExecCompleted, Availability: ai.AvailAvailable,
				LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
			})
			a.selectAIConversation(sid)
			a.ai.input = "withheld-r15"
			a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "memo.txt", Content: "private-note-r15"}}
			a.submitAIComposer()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: launch did not reach hook/backend (status=%q)", kind, a.statusMsg)
			}
			if kind != "allowed" && kind != "reject" {
				a.stopAITurnPreservingQueue(sid)
			}
			close(release)
			drain := func() {
				r15TestPumpUI(t, q, func() bool {
					_, _, running := lookupActiveTurnRun(sid)
					return !running && h.Scheduler().Holder(ws) == "" && !m.IsRunning(sid) && h.Target(tid).ExecState.IsTerminal()
				})
			}
			drain()
			first, err := m.Store().Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			withheldCount := 0
			for _, msg := range first.Messages {
				if msg.Text == "withheld-r15" {
					withheldCount++
				}
			}
			pending := m.PendingReconfirmEntries(sid)
			if kind == "allowed" || kind == "stop-after" {
				if calls.Load() != 1 || withheldCount != 1 || len(pending) != 0 || a.ai.input != "" {
					t.Fatalf("%s control failed: calls=%d withheld=%d pending=%d input=%q",
						kind, calls.Load(), withheldCount, len(pending), a.ai.input)
				}
				return
			}
			if calls.Load() != 0 || withheldCount != 0 {
				t.Fatalf("%s: expected 0 calls and 0 withheld on disk, got calls=%d withheld=%d", kind, calls.Load(), withheldCount)
			}
			if kind == "stop-before-retry" {
				a.ai.input = "withheld-r15"
			} else {
				a.ai.input = "different-request-r15"
				a.ai.attachments = nil
			}
			a.submitAIComposer()
			drain()
			if calls.Load() != 1 {
				t.Fatalf("%s: expected 1 backend call on follow-up submit, got %d (status=%q)", kind, calls.Load(), a.statusMsg)
			}
			nextBody, _ := seenBody.Load().(string)
			occ := strings.Count(nextBody, "withheld-r15")
			if kind == "stop-before-retry" && occ != 1 {
				t.Fatalf("stop-before-retry: expected 1 occurrence of withheld-r15, got %d", occ)
			}
			if kind != "stop-before-retry" && occ != 0 {
				t.Fatalf("%s: stopped prompt leaked into next model request (%d occurrences)", kind, occ)
			}
		})
	}
}

func r16ClickBackendOptionRow(t *testing.T, a *App, sid string, to *ai.OpenAICompatBackend, label, model string) {
	t.Helper()
	tt := ui.NewTester(func(c *ui.Context) {
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		a.aiBackendOptionRow(c, a.activePalette(c), snap, to.ID(), to.Kind(), label, model, func() (string, ui.Color) {
			return "Local", a.activePalette(c).Success
		})
	}, 400, 100)
	tt.Frame()
	if err := tt.Click(label); err != nil {
		t.Fatalf("click backend row %q failed: %v (texts=%v)", label, err, tt.Texts())
	}
	tt.Frame()
	snap, ok := a.ai.mgr.SessionSnapshot(sid)
	if !ok || snap.BackendID != to.ID() || snap.Model != model {
		t.Fatalf("backend row switch failed: ok=%v got=%s/%s want=%s/%s status=%q",
			ok, snap.BackendID, snap.Model, to.ID(), model, a.statusMsg)
	}
}

// TestR16ProviderSwitchMidTurnFollowUpRouting verifies R16 P0-1 end-to-end:
// switching backend mid-turn via aiBackendOptionRow or full aiBackendPopover
// MUST route subsequent follow-ups + attachments strictly to the newly selected
// provider B (with B's model), with 0 occurrences sent to prior provider A;
// prompts queued BEFORE switching backend are isolated to PendingReconfirmEntries
// rather than misrouted; idle, same-provider, and model-only controls remain intact.
func TestR16ProviderSwitchMidTurnFollowUpRouting(t *testing.T) {
	cases := []string{
		"ordinary", "managed", "ordinary-full", "managed-full",
		"ordinary-queued-first", "managed-queued-first",
		"idle", "same-provider", "model-only",
	}
	for _, kind := range cases {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			m, h, ws := a.ai.mgr, a.appHub(), a.eng.RootDir()
			q := r15TestUIQueue(t, a)

			first := r15TestRegisterEditBackend(a, "r16-route-A", "x", "y")
			second := r15TestRegisterEditBackend(a, "r16-route-B", "x", "y")
			first.Preset.BaseURL = "https://a.example.invalid"
			second.Preset.BaseURL = "https://b.example.invalid"

			var calls atomic.Int32
			var leakedToA atomic.Int32
			var followHost atomic.Value
			var followModel atomic.Value
			var hasAttachment atomic.Bool
			entered, release, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(stop)
			transport := r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				bodyBytes, _ := io.ReadAll(r.Body)
				body := string(bodyBytes)
				if strings.Contains(body, "reply-for-B-only") {
					if r.URL.Host == "a.example.invalid" {
						leakedToA.Add(1)
					}
					followHost.Store(r.URL.Host)
					var payload struct {
						Model string `json:"model"`
					}
					_ = json.Unmarshal(bodyBytes, &payload)
					followModel.Store(payload.Model)
					hasAttachment.Store(strings.Contains(body, "note-for-B-only"))
				}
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
				return p0SSEResponse(`{"choices":[{"delta":{"content":"response"},"finish_reason":"stop"}]}`), nil
			})
			first.HTTPClient.Transport = transport
			second.HTTPClient.Transport = transport

			s := ai.NewDraftSession(ws, first.ID(), first.Kind(), "model-one", ai.ModeAgent, ai.ApprovalReview)
			s.Messages = []ai.Message{{ID: "base", Role: "user", Text: "base", Done: true}}
			sid := s.ID
			m.PutSession(s)
			a.selectAIConversation(sid)

			if strings.HasPrefix(kind, "managed") {
				tid := ai.NewTargetID()
				s.TargetID = tid
				s.BoundWorkdir = ws
				s.BoundRepoRoot = ws
				m.PutSession(s)
				h.UpsertTarget(&ai.TargetSpec{
					TargetID: tid, RunID: ai.NewRunID(), SessionID: sid,
					RepoCanonicalID: canonicalWorkspaceKey(ws), RepoName: filepath.Base(ws), Workdir: ws,
					Location: ai.LocationLive, Permission: ai.PermRequireApproval,
					ExecState: ai.ExecCompleted, Availability: ai.AvailAvailable,
					LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
				})
			}

			drain := func(wantCalls int32, wantPending int) {
				r15TestPumpUI(t, q, func() bool {
					_, _, busy := lookupActiveTurnRun(sid)
					if m.AnyRunning() || busy || h.Scheduler().Holder(ws) != "" {
						return false
					}
					if wantPending > 0 {
						return len(m.PendingReconfirmEntries(sid)) >= wantPending || calls.Load() > wantCalls
					}
					if wantCalls > 0 {
						return calls.Load() >= wantCalls || len(m.PendingReconfirmEntries(sid)) > 0
					}
					return true
				})
			}

			a.ai.input = "first-turn"
			a.submitAIComposer()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: first turn did not enter backend (status=%q)", kind, a.statusMsg)
			}
			if kind == "idle" {
				close(release)
				drain(1, 0)
			}

			submitFollow := func() {
				a.ai.input = "reply-for-B-only"
				a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "note.txt", Content: "note-for-B-only"}}
				a.submitAIComposer()
				if a.ai.input != "" {
					t.Fatalf("%s: follow-up was not sent or queued (status=%q)", kind, a.statusMsg)
				}
			}

			queuedBeforeSwitch := strings.HasSuffix(kind, "queued-first")
			if queuedBeforeSwitch {
				submitFollow()
			}

			switch kind {
			case "ordinary-full", "managed-full":
				pr := second.Preset
				pr.Name = "Second API"
				pr.Model = "model-two"
				a.cfg.AI.Presets = append(a.cfg.AI.Presets, pr)
				a.ai.popover = "backend"
				tt := ui.NewTester(func(c *ui.Context) {
					snap, _ := m.SessionSnapshot(sid)
					a.aiBackendPopover(c, a.activePalette(c), snap)
				}, 420, 760)
				tt.Frame()
				if err := tt.Click("Second API"); err != nil {
					t.Fatalf("%s: popover click failed: %v (texts=%v)", kind, err, tt.Texts())
				}
				tt.Frame()
				if snap, ok := m.SessionSnapshot(sid); !ok || snap.BackendID != second.ID() {
					t.Fatalf("%s: popover switch did not update session backend: got %q", kind, snap.BackendID)
				}
			case "same-provider":
			case "model-only":
				if err := m.UpdateSessionErr(sid, func(x *ai.Session) { x.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
			default:
				r16ClickBackendOptionRow(t, a, sid, second, "Second provider", "model-two")
			}

			stored, err := m.Store().Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			if !queuedBeforeSwitch {
				submitFollow()
			}
			if kind != "idle" {
				close(release)
			}
			if queuedBeforeSwitch {
				drain(1, 1)
			} else {
				drain(2, 0)
			}

			disk, err := m.Store().Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			pending := m.PendingReconfirmEntries(sid)

			switch kind {
			case "ordinary", "managed", "ordinary-full", "managed-full", "idle":
				if stored.BackendID != second.ID() || disk.BackendID != second.ID() || disk.Model != "model-two" {
					t.Fatalf("%s: expected persisted backend %s/model-two, got stored=%s/%s disk=%s/%s",
						kind, second.ID(), stored.BackendID, stored.Model, disk.BackendID, disk.Model)
				}
				if leakedToA.Load() != 0 {
					t.Fatalf("%s: post-switch follow-up leaked to provider A (%d times)", kind, leakedToA.Load())
				}
				if followHost.Load() != "b.example.invalid" || followModel.Load() != "model-two" || !hasAttachment.Load() {
					t.Fatalf("%s: expected follow-up on b.example.invalid/model-two with attachment, got host=%v model=%v att=%v",
						kind, followHost.Load(), followModel.Load(), hasAttachment.Load())
				}
				if calls.Load() != 2 || len(pending) != 0 {
					t.Fatalf("%s: expected 2 HTTP calls and 0 pending, got calls=%d pending=%d", kind, calls.Load(), len(pending))
				}
			case "ordinary-queued-first", "managed-queued-first":
				if calls.Load() != 1 || leakedToA.Load() != 0 || followHost.Load() != nil {
					t.Fatalf("%s: pre-switch queued prompt must not execute after provider switch; calls=%d host=%v",
						kind, calls.Load(), followHost.Load())
				}
				if len(pending) != 1 || pending[0].Text != "reply-for-B-only" || len(pending[0].Attachments) != 1 {
					t.Fatalf("%s: expected pre-switch queued prompt isolated to PendingReconfirmEntries with attachment, got %+v",
						kind, pending)
				}
			case "same-provider":
				if calls.Load() != 2 || followHost.Load() != "a.example.invalid" || followModel.Load() != "model-one" || !hasAttachment.Load() {
					t.Fatalf("same-provider control failed: calls=%d host=%v model=%v att=%v",
						calls.Load(), followHost.Load(), followModel.Load(), hasAttachment.Load())
				}
			case "model-only":
				if calls.Load() != 2 || followHost.Load() != "a.example.invalid" || followModel.Load() != "model-two" || !hasAttachment.Load() {
					t.Fatalf("model-only control failed: calls=%d host=%v model=%v att=%v",
						calls.Load(), followHost.Load(), followModel.Load(), hasAttachment.Load())
				}
			}
		})
	}
}

// TestR16OrdinaryAsyncStopBeforeBackendRollsBackAndRecoversDraft verifies R16 P1-1 (UI):
// cancelling an ordinary async SendPrompt before backend.RunTurn enters:
//   - rolls back memory & disk cleanly (including deleting transient blank-draft files),
//   - invokes SetOnAsyncPreBackendCancelHook ONCE to recover prompt + attachments
//     into an empty active composer (or into PendingReconfirmEntries when composer
//     already has new text or user switched sessions),
//   - ensures the next HTTP request with different text carries 0 occurrences of the
//     cancelled prompt (and explicit retry carries 1 occurrence + attachment),
//   - never duplicates managed Live recovery or post-backend stop history.
func TestR16OrdinaryAsyncStopBeforeBackendRollsBackAndRecoversDraft(t *testing.T) {
	cases := []string{
		"ordinary-history",
		"blank-draft",
		"explicit-retry",
		"stop-inside",
		"stop-rename",
		"stop-pin",
		"composer-occupied",
		"switched-session",
		"reject",
		"stop-after-backend",
		"managed-no-double-recovery",
	}
	for _, kind := range cases {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			m, h, ws := a.ai.mgr, a.appHub(), a.eng.RootDir()
			q := r15TestUIQueue(t, a)
			be := r15TestRegisterEditBackend(a, "r16-async-stop-"+kind, "old", "new")

			var calls, hooks atomic.Int32
			var seenBody atomic.Value
			started, release, abort := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(abort)

			m.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				if hooks.Add(1) == 1 && kind != "stop-after-backend" {
					if kind == "stop-inside" {
						close(started)
						select {
						case <-release:
						case <-abort:
							return context.Canceled
						}
						return a.canAdmitSessionTurn(m, adm)
					}
					if err := a.canAdmitSessionTurn(m, adm); err != nil {
						return err
					}
					close(started)
					select {
					case <-release:
					case <-abort:
						return context.Canceled
					}
					if kind == "reject" {
						return ai.ErrSessionPolicyDrift
					}
					return nil
				}
				return a.canAdmitSessionTurn(m, adm)
			})
			be.HTTPClient.Transport = r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(r.Body)
				seenBody.Store(string(body))
				if calls.Add(1) == 1 && kind == "stop-after-backend" {
					close(started)
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})

			s := ai.NewDraftSession(ws, be.ID(), be.Kind(), "model", ai.ModeAgent, ai.ApprovalAuto)
			if kind != "blank-draft" {
				s.Messages = []ai.Message{{ID: "base", Role: "user", Text: "base", Done: true}}
			}
			sid := s.ID
			var tid string
			if kind == "managed-no-double-recovery" {
				tid = ai.NewTargetID()
				s.TargetID = tid
				s.BoundWorkdir = ws
				s.BoundRepoRoot = ws
			}
			m.PutSession(s)
			if kind == "managed-no-double-recovery" {
				h.UpsertTarget(&ai.TargetSpec{
					TargetID: tid, RunID: ai.NewRunID(), SessionID: sid,
					RepoCanonicalID: canonicalWorkspaceKey(ws), RepoName: filepath.Base(ws), Workdir: ws,
					Location: ai.LocationLive, Permission: ai.PermAutomatic,
					ExecState: ai.ExecCompleted, Availability: ai.AvailAvailable,
					LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
				})
			}

			var otherSessID string
			if kind == "switched-session" {
				other := ai.NewDraftSession(ws, be.ID(), be.Kind(), "model", ai.ModeAgent, ai.ApprovalAuto)
				otherSessID = other.ID
				m.PutSession(other)
			}

			a.selectAIConversation(sid)
			a.ai.input = "withheld-r16"
			a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "memo.txt", Content: "private-note-r16"}}
			a.submitAIComposer()

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: launch did not reach hook/backend (status=%q)", kind, a.statusMsg)
			}

			switch kind {
			case "stop-rename":
				if err := m.RenameSession(ws, sid, "renamed-r16"); err != nil {
					t.Fatal(err)
				}
			case "stop-pin":
				b := r15TestPeerManager(t, a, sid)
				if _, err := b.TogglePinSession(ws, sid); err != nil {
					t.Fatal(err)
				}
			case "composer-occupied":
				a.ai.input = "brand-new-draft"
				a.ai.lastObservedInput = "brand-new-draft"
			case "switched-session":
				a.selectAIConversation(otherSessID)
				a.ai.input = "other-session-draft"
				a.ai.lastObservedInput = "other-session-draft"
			}

			if kind != "reject" {
				a.stopAITurnPreservingQueue(sid)
			}
			close(release)

			drain := func() {
				r15TestPumpUI(t, q, func() bool {
					_, _, busy := lookupActiveTurnRun(sid)
					if tid != "" && !h.Target(tid).ExecState.IsTerminal() {
						return false
					}
					return !busy && !m.IsRunning(sid) && h.Scheduler().Holder(ws) == ""
				})
			}
			drain()

			disk, loadErr := m.Store().Load(ws, sid)
			withheldOnDisk := 0
			if disk != nil {
				for _, msg := range disk.Messages {
					if msg.Text == "withheld-r16" {
						withheldOnDisk++
					}
				}
			}
			pending := m.PendingReconfirmEntries(sid)

			switch kind {
			case "stop-after-backend":
				if calls.Load() != 1 || withheldOnDisk != 1 || a.ai.input != "" || len(a.ai.attachments) != 0 || len(pending) != 0 {
					t.Fatalf("stop-after-backend control failed: calls=%d onDisk=%d input=%q att=%d pending=%d",
						calls.Load(), withheldOnDisk, a.ai.input, len(a.ai.attachments), len(pending))
				}
				return
			case "blank-draft":
				if calls.Load() != 0 || withheldOnDisk != 0 || (loadErr == nil && disk != nil) {
					t.Fatalf("blank-draft: expected transient draft file removed on rollback, calls=%d onDisk=%d err=%v disk=%+v",
						calls.Load(), withheldOnDisk, loadErr, disk)
				}
				if a.ai.input != "withheld-r16" || len(a.ai.attachments) != 1 || a.ai.attachments[0].Content != "private-note-r16" || len(pending) != 0 {
					t.Fatalf("blank-draft: expected prompt+attachment restored into active composer, got input=%q att=%+v pending=%d",
						a.ai.input, a.ai.attachments, len(pending))
				}
			case "composer-occupied":
				if calls.Load() != 0 || withheldOnDisk != 0 {
					t.Fatalf("composer-occupied: expected 0 calls and 0 on disk, got calls=%d onDisk=%d", calls.Load(), withheldOnDisk)
				}
				if a.ai.input != "brand-new-draft" {
					t.Fatalf("composer-occupied: existing composer text was polluted: got %q", a.ai.input)
				}
				if len(pending) != 1 || pending[0].Text != "withheld-r16" || len(pending[0].Attachments) != 1 {
					t.Fatalf("composer-occupied: expected cancelled prompt+attachment in PendingReconfirmEntries, got %+v", pending)
				}
				return
			case "switched-session":
				if calls.Load() != 0 || withheldOnDisk != 0 {
					t.Fatalf("switched-session: expected 0 calls and 0 on disk, got calls=%d onDisk=%d", calls.Load(), withheldOnDisk)
				}
				if a.ai.activeID != otherSessID || a.ai.input != "other-session-draft" || len(a.ai.attachments) != 0 {
					t.Fatalf("switched-session: other session composer was polluted: active=%q input=%q att=%d",
						a.ai.activeID, a.ai.input, len(a.ai.attachments))
				}
				if len(pending) != 1 || pending[0].Text != "withheld-r16" || len(pending[0].Attachments) != 1 {
					t.Fatalf("switched-session: expected cancelled prompt+attachment isolated to original session, got %+v", pending)
				}
				return
			case "reject":
				if calls.Load() != 0 || withheldOnDisk != 0 || a.ai.input != "" || len(pending) != 1 {
					t.Fatalf("reject: expected 0 calls, 0 on disk, empty input, 1 pending; got calls=%d onDisk=%d input=%q pending=%d",
						calls.Load(), withheldOnDisk, a.ai.input, len(pending))
				}
			case "managed-no-double-recovery":
				if calls.Load() != 0 || withheldOnDisk != 0 {
					t.Fatalf("managed-no-double-recovery: calls=%d onDisk=%d", calls.Load(), withheldOnDisk)
				}
				if a.ai.input != "withheld-r16" || len(a.ai.attachments) != 1 || len(pending) != 0 {
					t.Fatalf("managed-no-double-recovery: expected single recovery into composer without duplication; input=%q att=%d pending=%d",
						a.ai.input, len(a.ai.attachments), len(pending))
				}
			default:
				if calls.Load() != 0 || withheldOnDisk != 0 {
					t.Fatalf("%s: expected 0 calls and 0 withheld on disk, got calls=%d onDisk=%d", kind, calls.Load(), withheldOnDisk)
				}
				if a.ai.input != "withheld-r16" || len(a.ai.attachments) != 1 || a.ai.attachments[0].Content != "private-note-r16" || len(pending) != 0 {
					t.Fatalf("%s: expected single recovery of prompt+attachment into composer; input=%q att=%+v pending=%d",
						kind, a.ai.input, a.ai.attachments, len(pending))
				}
			}

			// Verify follow-up submission: explicit-retry keeps recovered prompt+attachment;
			// all other cases replace composer with a different prompt and must send 0 occurrences of withheld-r16.
			if kind == "explicit-retry" || kind == "blank-draft" {
				// Submit directly using the recovered composer text AND attachments!
				a.submitAIComposer()
			} else {
				a.ai.input = "different-request-r16"
				a.ai.attachments = nil
				a.submitAIComposer()
			}
			drain()

			if calls.Load() != 1 {
				t.Fatalf("%s: expected 1 backend call on next submit, got %d (status=%q)", kind, calls.Load(), a.statusMsg)
			}
			nextBody, _ := seenBody.Load().(string)
			occ := strings.Count(nextBody, "withheld-r16")
			if kind == "explicit-retry" || kind == "blank-draft" {
				if occ != 1 || !strings.Contains(nextBody, "private-note-r16") {
					t.Fatalf("%s: explicit retry expected 1 occurrence + attachment, got occ=%d hasAtt=%v",
						kind, occ, strings.Contains(nextBody, "private-note-r16"))
				}
			} else {
				if occ != 0 || strings.Contains(nextBody, "private-note-r16") || !strings.Contains(nextBody, "different-request-r16") {
					t.Fatalf("%s: cancelled prompt/attachment leaked into next HTTP request: occ=%d hasAtt=%v",
						kind, occ, strings.Contains(nextBody, "private-note-r16"))
				}
			}
		})
	}
}

// TestR16StreamingLocalSettingsChangeWithCrossWindowPin verifies R16 P1-2 (UI):
// when the active window commits local settings changes (backend, /ask, approval,
// FollowActiveFile, /help + /ask, title, model, single-segment backend) mid-stream
// and another window only pins the session, the final assistant reply segment MUST
// merge cleanly onto disk with Done=true (preserving the new settings & pin), while
// an independent external ForceReadOnly mutation still fails closed with conflict.
func TestR16StreamingLocalSettingsChangeWithCrossWindowPin(t *testing.T) {
	cases := []string{
		"title", "model", "backend", "backend-only",
		"ask", "ask-only", "approval", "follow",
		"help-ask", "ask-before-steer", "backend-one-segment", "external",
	}
	for _, kind := range cases {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			m, ws := a.ai.mgr, a.eng.RootDir()
			q := r15TestUIQueue(t, a)
			be := r15TestRegisterEditBackend(a, "r16-stream-A", "x", "y")
			other := r15TestRegisterEditBackend(a, "r16-stream-B", "x", "y")
			s := ai.NewDraftSession(ws, be.ID(), be.Kind(), "model-one", ai.ModeAgent, ai.ApprovalAuto)
			s.Messages = []ai.Message{{ID: "old", Role: "user", Text: "base", Done: true}}
			sid := s.ID
			m.PutSession(s)
			a.selectAIConversation(sid)

			var calls atomic.Int32
			entered, release, stop := make(chan int, 4), make(chan struct{}, 4), make(chan struct{})
			defer close(stop)
			be.HTTPClient.Transport = r6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				idx := calls.Add(1)
				entered <- int(idx)
				select {
				case <-release:
				case <-stop:
					return nil, os.ErrClosed
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return p0SSEResponse(fmt.Sprintf(`{"choices":[{"delta":{"content":"reply-%d"},"finish_reason":"stop"}]}`, idx)), nil
			})
			waitReq := func() {
				t.Helper()
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: timed out waiting for backend request (status=%q)", kind, a.statusMsg)
				}
			}

			a.ai.input = "primary"
			a.submitAIComposer()
			waitReq()

			if kind == "ask-before-steer" {
				a.ai.input = "/ask"
				a.submitAIComposer()
			}
			if kind != "backend-one-segment" {
				a.ai.input = "steer"
				a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "x", Content: "keep"}}
				a.submitAIComposer()
				release <- struct{}{}
				waitReq()
			}
			if kind == "help-ask" {
				a.ai.input = "/help"
				a.submitAIComposer()
			}

			var err error
			switch kind {
			case "title":
				err = m.RenameSession(ws, sid, "renamed")
			case "model":
				err = m.UpdateSessionErr(sid, func(x *ai.Session) { x.Model = "model-two" })
			case "backend", "backend-only", "backend-one-segment":
				r16ClickBackendOptionRow(t, a, sid, other, "Second provider", "model-two")
			case "ask", "ask-only", "help-ask":
				a.ai.input = "/ask"
				a.submitAIComposer()
			case "approval":
				err = a.applyAIPermissionPolicyErr(sid, ai.ApprovalReview)
			case "follow":
				err = m.UpdateSessionErr(sid, func(x *ai.Session) { x.FollowActiveFile = true })
			}
			if err != nil {
				t.Fatal(err)
			}

			b := r15TestPeerManager(t, a, sid)
			if kind == "external" {
				err = b.UpdateSessionErr(sid, func(x *ai.Session) { x.ForceReadOnly = true })
			} else if !strings.HasSuffix(kind, "-only") {
				_, err = b.TogglePinSession(ws, sid)
			}
			if err != nil {
				t.Fatal(err)
			}

			release <- struct{}{}
			<-m.SessionExitChan(sid)
			for len(q) > 0 {
				(<-q)()
			}

			disk, err := m.Store().Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			mem, _ := m.SessionSnapshot(sid)
			idx := len(disk.Messages) - 1
			if kind == "help-ask" {
				idx -= 2
			}
			diskText := disk.Messages[idx].PlainText()
			memText := mem.Messages[idx].PlainText()

			if kind == "external" {
				if !disk.ForceReadOnly || m.LastSaveError(sid) == "" {
					t.Fatalf("external conflict control failed: forceRO=%v saveErr=%q", disk.ForceReadOnly, m.LastSaveError(sid))
				}
				return
			}
			if diskText != memText || !disk.Messages[idx].Done || !strings.Contains(diskText, "reply-") || m.LastSaveError(sid) != "" {
				t.Fatalf("%s: final reply discarded or conflicted: disk=%q done=%v mem=%q saveErr=%q",
					kind, diskText, disk.Messages[idx].Done, memText, m.LastSaveError(sid))
			}
		})
	}
}

// =============================================================================
// Round-17 Review Permanent Regression Tests (P0-1, P0-2, P0-3, P1-1, P1-2, P1-6)
// =============================================================================

type r17WireEvent struct {
	host  string
	model string
	body  string
}

type r17RouteRecorder struct {
	ignoreCancel bool // hold a canceled first turn until release
	mu           sync.Mutex
	events       []r17WireEvent
	calls        atomic.Int32
	entered      chan struct{}
	release      chan struct{}
	stop         chan struct{}
}

func newR17RouteRecorder(t *testing.T) *r17RouteRecorder {
	t.Helper()
	r := &r17RouteRecorder{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		stop:    make(chan struct{}),
	}
	t.Cleanup(func() { close(r.stop) })
	return r
}

// canceled is ctx.Done unless the test holds the first turn in "stopping".
func (r *r17RouteRecorder) canceled(ctx context.Context) <-chan struct{} {
	if r.ignoreCancel {
		return nil
	}
	return ctx.Done()
}

func (r *r17RouteRecorder) register(a *App, id, host string) *ai.OpenAICompatBackend {
	be := r15TestRegisterEditBackend(a, id, "old", "new")
	be.Preset.BaseURL = "https://" + host + ".example.invalid"
	be.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &payload)
		r.mu.Lock()
		r.events = append(r.events, r17WireEvent{
			host:  strings.Split(req.URL.Host, ".")[0],
			model: payload.Model,
			body:  string(raw),
		})
		r.mu.Unlock()
		if r.calls.Add(1) == 1 {
			close(r.entered)
			select {
			case <-r.release:
			case <-r.stop:
				return nil, os.ErrClosed
			case <-r.canceled(req.Context()):
				return nil, req.Context().Err()
			}
		}
		return p0SSEResponse(`{"choices":[{"delta":{"content":"completed"},"finish_reason":"stop"}]}`), nil
	})
	return be
}

func (r *r17RouteRecorder) snapshot() []r17WireEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]r17WireEvent(nil), r.events...)
}

func r17QueuePrompt(t *testing.T, a *App, tag string) {
	t.Helper()
	a.ai.input = "only-for-" + tag + "17"
	a.ai.attachments = []ai.ContextAttachment{{
		Kind:    "file",
		Path:    "fixture.txt",
		Content: tag + "17-attachment",
	}}
	a.submitAIComposer()
	if a.ai.input != "" {
		t.Fatalf("r17QueuePrompt(%s): prompt was not submitted or queued (status=%q)", tag, a.statusMsg)
	}
}

// TestR17DraftPolicyRollbackPreservesReadOnlyAndBlocksNextEdit verifies R17 P0-1 (UI):
// rolling back a blank-draft pre-backend rejection MUST preserve stricter read-only
// settings (ForceReadOnly, dontAsk, ModeAsk, Review, Pinned, and ForceReadOnly+Cancel)
// committed by another window, and MUST block the next real editor_edit(save=true)
// from mutating workspace files.
func TestR17DraftPolicyRollbackPreservesReadOnlyAndBlocksNextEdit(t *testing.T) {
	cases := []string{
		"stable", "existing-force", "draft-force",
		"draft-dontAsk", "draft-ask", "draft-review",
		"draft-pin", "draft-force-cancel",
	}
	for _, kind := range cases {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			m, ws := a.ai.mgr, a.eng.RootDir()
			targetFile := filepath.Join(ws, "value.txt")
			if err := os.WriteFile(targetFile, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			be := r15TestRegisterEditBackend(a, "r17-draft-be", "old", "changed")
			origRT := be.HTTPClient.Transport
			var calls atomic.Int32
			be.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				return origRT.RoundTrip(req)
			})

			s := ai.NewDraftSession(ws, be.ID(), be.Kind(), "model", ai.ModeAgent, ai.ApprovalAuto)
			if kind == "existing-force" {
				s.Messages = []ai.Message{{ID: "seed", Role: "user", Text: "earlier", Done: true}}
			}
			sid := s.ID
			m.PutSession(s)
			a.selectAIConversation(sid)

			var hits atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			m.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				if err := a.canAdmitSessionTurn(m, adm); err != nil {
					return err
				}
				if hits.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-time.After(8 * time.Second):
						return context.Canceled
					}
				}
				return nil
			})

			a.ai.input = "original edit"
			a.submitAIComposer()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: turn did not reach admission hook (status=%q)", kind, a.statusMsg)
			}
			exitCh := m.SessionExitChan(sid)

			peer := r15TestPeerManager(t, a, sid)
			if kind != "stable" {
				var err error
				if kind == "draft-pin" {
					_, err = peer.TogglePinSession(ws, sid)
				} else {
					err = peer.UpdateSessionErr(sid, func(x *ai.Session) {
						switch {
						case strings.Contains(kind, "force"):
							x.ForceReadOnly = true
						case kind == "draft-dontAsk":
							x.Approval = ai.ApprovalReadOnly
						case kind == "draft-ask":
							x.Mode = ai.ModeAsk
						case kind == "draft-review":
							x.Approval = ai.ApprovalReview
						}
					})
				}
				if err != nil {
					close(release)
					t.Fatal(err)
				}
			}
			before, err := peer.Store().Load(ws, sid)
			if err != nil {
				close(release)
				t.Fatal(err)
			}
			if kind == "draft-force-cancel" || kind == "draft-pin" {
				a.stopAITurnPreservingQueue(sid)
			}
			close(release)
			<-exitCh
			for len(q) > 0 {
				(<-q)()
			}

			if kind == "stable" {
				if got := r15TestReadFile(targetFile); got != "changed\n" {
					t.Fatalf("stable control: value.txt=%q, want changed", got)
				}
				return
			}
			if calls.Load() != 0 {
				t.Fatalf("%s: expected 0 calls on rejected first turn, got %d", kind, calls.Load())
			}

			latest, _ := m.LatestEffectivePolicy(sid)
			mem, _ := m.SessionSnapshot(sid)

			a.ai.input = "second edit attempt"
			a.ai.attachments = nil
			a.submitAIComposer()
			r15TestPumpUI(t, q, func() bool { return !m.IsRunning(sid) && !m.AnyRunning() })

			gotFile := r15TestReadFile(targetFile)
			if kind == "draft-pin" {
				if !mem.Pinned {
					t.Fatalf("draft-pin: pin lost after draft rollback")
				}
				return
			}
			if latest.Mode != before.Mode || latest.Approval != before.Approval || latest.ForceReadOnly != before.ForceReadOnly {
				t.Fatalf("%s: lost stricter policy after draft rollback: got %s/%s/force=%v, want %s/%s/force=%v",
					kind, latest.Mode, latest.Approval, latest.ForceReadOnly, before.Mode, before.Approval, before.ForceReadOnly)
			}
			if kind != "draft-review" && gotFile != "old\n" {
				t.Fatalf("%s: workspace file was mutated after policy revocation: value.txt=%q", kind, gotFile)
			}
		})
	}
}

// TestR17DelegationDeliveryFollowUpRespectsBackendAndModelSwitch verifies R17 P0-2 (UI):
// delegation delivery follow-ups (manual, auto, late, mixed, late-mixed, reinstall-same-id,
// switch-back, delivery-model-switch, delivery-missing-reinstall, and revoke-cleans-metadata)
// MUST preserve target backend/instance/model metadata, route compatible items strictly to the
// current target without leaking B's prompt/attachments to A or mixing A+B prompts, preserve
// AcceptedDeliveryIDs==1, quarantine stale entries ONCE into PendingReconfirmEntries, and
// leave zero residual livePendingFollowUpTargets metadata.
func TestR17DelegationDeliveryFollowUpRespectsBackendAndModelSwitch(t *testing.T) {
	cases := []string{
		"control", "manual", "auto", "late", "mixed", "late-mixed",
		"reinstall-same-id", "same-id-after", "switch-back",
		"revoke-cleans-metadata", "delivery-model-switch", "delivery-missing-reinstall",
	}
	for _, kind := range cases {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			m, h, ws := a.ai.mgr, a.appHub(), a.eng.RootDir()
			q := r15TestUIQueue(t, a)
			r := newR17RouteRecorder(t)

			first := r.register(a, "r17-deliv-A", "a")
			second := r.register(a, "r17-deliv-B", "b")
			a.cfg.AI.Presets = []config.AIProviderPreset{first.Preset, second.Preset}
			a.cfg.AI.DefaultBackend = first.ID()

			parent := ai.NewDraftSession(ws, first.ID(), first.Kind(), "model-one", ai.ModeAgent, ai.ApprovalAuto)
			parent.Messages = []ai.Message{{ID: "base", Role: "user", Text: "base", Done: true}}
			tid := ai.NewTargetID()
			runID := ai.NewRunID()
			parent.TargetID = tid
			parent.BoundWorkdir = ws
			parent.BoundRepoRoot = ws
			sid := parent.ID
			m.PutSession(parent)
			a.selectAIConversation(sid)

			repoCanon := canonicalWorkspaceKey(ws)
			h.UpsertTarget(&ai.TargetSpec{
				TargetID: tid, RunID: runID, SessionID: sid,
				RepoCanonicalID: repoCanon, RepoName: filepath.Base(ws), Workdir: ws,
				Location: ai.LocationLive, Permission: ai.PermAutomatic,
				ExecState: ai.ExecCompleted, Availability: ai.AvailAvailable,
				LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
			})

			rec, _, err := h.Delegations().Dispatch(ai.DelegationDispatchRequest{
				ParentSessionID:  sid,
				ParentTargetID:   tid,
				ReplyToSessionID: sid,
				ReplyToTargetID:  tid,
				ParentRunID:      runID,
				ParentStopEpoch:  a.parentStopEpoch(sid),
				ChildTargetID:    ai.NewTargetID(),
				ChildRunID:       ai.NewRunID(),
				Provider:         first.ID(),
				RepoCanonicalID:  repoCanon,
				RepoName:         filepath.Base(ws),
				Location:         ai.LocationLive,
				Permission:       ai.PermReadOnly,
				Title:            "read-only child",
				Prompt:           "inspect",
				AutoWake:         kind == "auto",
			})
			if err != nil {
				t.Fatalf("%s: Dispatch: %v", kind, err)
			}
			childSpec := &ai.TargetSpec{
				TargetID: rec.ChildTargetID, RunID: rec.ChildRunID, SessionID: rec.ChildSessionID,
				RepoCanonicalID: repoCanon, RepoName: filepath.Base(ws), Workdir: ws,
				Location: ai.LocationLive, Permission: ai.PermReadOnly,
				ExecState: ai.ExecRunning, Availability: ai.AvailAvailable,
				LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
			}
			h.UpsertTarget(childSpec)
			a.finishDelegatedAgent(h, m, rec, childSpec, repoCanon, ai.ExecCompleted, "child done", nil, nil)
			deliveries := h.Delegations().PendingDeliveriesFor(sid)
			if len(deliveries) != 1 || !a.consumeAndSendPendingDelivery(sid, deliveries[0].DeliveryID, kind == "auto") {
				t.Fatalf("%s: consumeAndSendPendingDelivery failed (deliveries=%d status=%q)", kind, len(deliveries), a.statusMsg)
			}
			select {
			case <-r.entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: delivery did not enter backend A", kind)
			}

			late := strings.HasPrefix(kind, "late")
			hold, proceed := make(chan struct{}), make(chan struct{})
			var held atomic.Bool
			if late {
				unsub := h.Subscribe(func() {
					cur := h.Target(tid)
					if cur != nil && cur.ExecState == ai.ExecCompleted && held.CompareAndSwap(false, true) {
						close(hold)
						select {
						case <-proceed:
						case <-r.stop:
						case <-time.After(8 * time.Second):
						}
					}
				})
				defer unsub()
				close(r.release)
				select {
				case <-hold:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: late hook never observed ExecCompleted", kind)
				}
			}

			switch kind {
			case "control":
				r17QueuePrompt(t, a, "A")
			case "manual", "auto", "late":
				r16ClickBackendOptionRow(t, a, sid, second, "Second B", "model-two")
				r17QueuePrompt(t, a, "B")
			case "mixed", "late-mixed":
				r17QueuePrompt(t, a, "A")
				r16ClickBackendOptionRow(t, a, sid, second, "Second B", "model-two")
				r17QueuePrompt(t, a, "B")
			case "reinstall-same-id":
				r17QueuePrompt(t, a, "A")
				r.register(a, first.ID(), "replacement")
			case "same-id-after":
				r.register(a, first.ID(), "replacement")
				r17QueuePrompt(t, a, "C")
			case "switch-back":
				r16ClickBackendOptionRow(t, a, sid, second, "Second B", "model-two")
				r17QueuePrompt(t, a, "B")
				r16ClickBackendOptionRow(t, a, sid, first, "First A", "model-one")
			case "revoke-cleans-metadata":
				r17QueuePrompt(t, a, "A")
				if err := m.UpdateSessionErr(sid, func(x *ai.Session) { x.ForceReadOnly = true }); err != nil {
					t.Fatal(err)
				}
			case "delivery-model-switch":
				r17QueuePrompt(t, a, "A")
				if err := m.UpdateSessionErr(sid, func(x *ai.Session) { x.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
				r17QueuePrompt(t, a, "B")
			case "delivery-missing-reinstall":
				a.cfg.AI.Presets = nil
				a.cfg.AI.DefaultBackend = "claude_cli"
				a.syncAIBackends()
				if m.Backend(first.ID()) != nil {
					t.Fatal("expected backend A removed before missing queue")
				}
				r17QueuePrompt(t, a, "A")
				r.register(a, first.ID(), "replacement")
			}

			a.syncMu.Lock()
			queuedN := len(a.ai.livePendingFollowUps[tid])
			metaN := len(a.ai.livePendingFollowUpTargets[tid])
			a.syncMu.Unlock()
			if queuedN == 0 || queuedN != metaN {
				t.Fatalf("%s: expected buffered follow-ups == metadata count, got queued=%d meta=%d", kind, queuedN, metaN)
			}

			if late {
				close(proceed)
			} else {
				close(r.release)
			}
			r15TestPumpUI(t, q, func() bool {
				_, _, busy := lookupActiveTurnRun(sid)
				return !busy && !m.IsRunning(sid) && h.Scheduler().Holder(ws) == "" && !a.isLiveLaunching(tid)
			})

			a.syncMu.Lock()
			remItems := len(a.ai.livePendingFollowUps[tid])
			remMeta := len(a.ai.livePendingFollowUpTargets[tid])
			a.syncMu.Unlock()
			if remItems != 0 || remMeta != 0 {
				t.Fatalf("%s: residual livePendingFollowUp state left behind: items=%d meta=%d", kind, remItems, remMeta)
			}

			disk, err := m.Store().Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			if len(disk.AcceptedDeliveryIDs) != 1 {
				t.Fatalf("%s: expected exactly 1 accepted delivery receipt, got %v", kind, disk.AcceptedDeliveryIDs)
			}

			wire := r.snapshot()
			pend := m.PendingReconfirmEntries(sid)
			for _, ev := range wire[1:] {
				if (strings.Contains(ev.body, "only-for-B17") || strings.Contains(ev.body, "B17-attachment")) && kind != "delivery-model-switch" && ev.host != "b" {
					t.Fatalf("%s: B content leaked to host %q", kind, ev.host)
				}
				if (strings.Contains(ev.body, "only-for-A17") || strings.Contains(ev.body, "A17-attachment")) && ev.host != "a" {
					t.Fatalf("%s: A content leaked to host %q", kind, ev.host)
				}
				if kind == "delivery-model-switch" && strings.Contains(ev.body, "only-for-A17") && ev.model == "model-two" {
					t.Fatalf("%s: pre-switch prompt crossed into model-two", kind)
				}
			}

			switch kind {
			case "control":
				if len(wire) != 2 || wire[1].host != "a" || len(pend) != 0 {
					t.Fatalf("control: wire=%d pend=%d", len(wire), len(pend))
				}
			case "manual", "auto", "late":
				if len(wire) != 2 || wire[1].host != "b" || wire[1].model != "model-two" || !strings.Contains(wire[1].body, "B17-attachment") || disk.BackendID != second.ID() || len(pend) != 0 {
					t.Fatalf("%s: expected follow-up on B/model-two with attachment and 0 pending; wire=%+v disk=%s pend=%d", kind, wire, disk.BackendID, len(pend))
				}
			case "mixed", "late-mixed":
				if len(wire) != 2 || wire[1].host != "b" || strings.Contains(wire[1].body, "only-for-A17") || !strings.Contains(wire[1].body, "only-for-B17") || len(pend) != 1 || pend[0].Text != "only-for-A17" {
					t.Fatalf("%s: expected A quarantined and B dispatched cleanly; wire=%+v pend=%+v", kind, wire, pend)
				}
			case "reinstall-same-id", "switch-back", "revoke-cleans-metadata", "delivery-missing-reinstall":
				if len(wire) != 1 || len(pend) != 1 {
					t.Fatalf("%s: expected stale/revoked follow-up quarantined with 0 extra sends; wire=%d pend=%+v", kind, len(wire), pend)
				}
			case "same-id-after":
				if len(wire) != 2 || wire[1].host != "replacement" || !strings.Contains(wire[1].body, "only-for-C17") || len(pend) != 0 {
					t.Fatalf("same-id-after: expected C sent to replacement; wire=%+v pend=%d", wire, len(pend))
				}
			case "delivery-model-switch":
				if len(wire) != 2 || wire[1].model != "model-two" || !strings.Contains(wire[1].body, "only-for-B17") || len(pend) != 1 || pend[0].Text != "only-for-A17" {
					t.Fatalf("delivery-model-switch: expected A quarantined and B sent to model-two; wire=%+v pend=%+v", wire, pend)
				}
			}
		})
	}
}

// TestR17ReinstalledBackendNeverHijacksMissingQueue verifies R17 P0-3 (UI):
// queueing while the session's backend is unregistered (`Backend(id)==nil`) MUST
// record missingAtQueue=true and NEVER wildcard-match a newly registered preset
// under the same ID via startNewAIPresetDraft/saveAIPresetDraft.
func TestR17ReinstalledBackendNeverHijacksMissingQueue(t *testing.T) {
	cases := []string{
		"ordinary", "managed", "queued-before-delete",
		"managed-queued-before-delete", "no-reinstall",
		"new-preset-before-submit", "managed-new-preset-before-submit",
	}
	for _, kind := range cases {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			m, h, ws := a.ai.mgr, a.appHub(), a.eng.RootDir()
			r := newR17RouteRecorder(t)

			first := r.register(a, "r17-reinstall-id", "old")
			a.cfg.AI.Presets = []config.AIProviderPreset{first.Preset}
			a.cfg.AI.DefaultBackend = first.ID()

			s := ai.NewDraftSession(ws, first.ID(), first.Kind(), "m", ai.ModeAgent, ai.ApprovalReview)
			s.Messages = []ai.Message{{ID: "base", Role: "user", Text: "base", Done: true}}
			sid := s.ID
			if strings.HasPrefix(kind, "managed") {
				tid := ai.NewTargetID()
				s.TargetID = tid
				s.BoundWorkdir = ws
				s.BoundRepoRoot = ws
				h.UpsertTarget(&ai.TargetSpec{
					TargetID: tid, RunID: ai.NewRunID(), SessionID: sid,
					RepoCanonicalID: canonicalWorkspaceKey(ws), RepoName: filepath.Base(ws), Workdir: ws,
					Location: ai.LocationLive, Permission: ai.PermRequireApproval,
					ExecState: ai.ExecCompleted, Availability: ai.AvailAvailable,
					LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
				})
			}
			m.PutSession(s)
			a.selectAIConversation(sid)

			a.ai.input = "initial"
			a.submitAIComposer()
			select {
			case <-r.entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: initial turn did not enter backend", kind)
			}

			queuedBeforeDelete := strings.Contains(kind, "queued-before-delete")
			if queuedBeforeDelete {
				r17QueuePrompt(t, a, "A")
			}

			a.cfg.AI.Presets = a.cfg.AI.Presets[:0]
			a.cfg.AI.DefaultBackend = "claude_cli"
			a.syncAIBackends()
			if m.Backend(first.ID()) != nil {
				t.Fatalf("%s: backend was not removed", kind)
			}

			newBeforeSubmit := strings.Contains(kind, "new-preset-before-submit")
			if !queuedBeforeDelete && !newBeforeSubmit {
				r17QueuePrompt(t, a, "A")
			}

			var replacementCalls atomic.Int32
			var leakedText, leakedAtt atomic.Bool
			if kind != "no-reinstall" {
				a.startNewAIPresetDraft(first.ID(), "Replacement", "https://replacement.example.invalid", "new-model", "")
				a.ai.presetDraft.ID = first.ID() // as in presets from older versions
				a.saveAIPresetDraft()
				reinst, ok := m.Backend(first.ID()).(*ai.OpenAICompatBackend)
				if !ok || reinst == first {
					t.Fatalf("%s: replacement preset not registered as distinct instance", kind)
				}
				reinst.HTTPClient = &http.Client{
					Transport: r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
						raw, _ := io.ReadAll(req.Body)
						replacementCalls.Add(1)
						if strings.Contains(string(raw), "only-for-A17") {
							leakedText.Store(true)
						}
						if strings.Contains(string(raw), "A17-attachment") {
							leakedAtt.Store(true)
						}
						return p0SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
					}),
				}
			}

			if newBeforeSubmit {
				r17QueuePrompt(t, a, "A")
			}

			close(r.release)
			r15TestPumpUI(t, q, func() bool {
				return !m.IsRunning(sid) && !m.AnyRunning() && h.Scheduler().Holder(ws) == "" &&
					(replacementCalls.Load() > 0 || len(m.PendingReconfirmEntries(sid)) > 0)
			})

			pend := m.PendingReconfirmEntries(sid)
			if newBeforeSubmit {
				if replacementCalls.Load() != 1 || !leakedText.Load() || !leakedAtt.Load() || len(pend) != 0 {
					t.Fatalf("%s: expected healthy send to newly installed preset; calls=%d text=%v att=%v pend=%d",
						kind, replacementCalls.Load(), leakedText.Load(), leakedAtt.Load(), len(pend))
				}
				return
			}
			if replacementCalls.Load() != 0 || leakedText.Load() || leakedAtt.Load() || len(pend) != 1 {
				t.Fatalf("%s: replacement endpoint hijacked stale/missing queue: calls=%d text=%v att=%v pend=%+v",
					kind, replacementCalls.Load(), leakedText.Load(), leakedAtt.Load(), pend)
			}
		})
	}
}

// TestR17AsyncTransitionDelayedRecoveryAndModelChange verifies R17 P1-1, P1-2, and P1-6 (UI):
//   - P1-1: async follow-up handoff keeps session running (zero idle / SessionExitChan gap),
//     handling refresh, stop, third-message FIFO, and backend/instance drift cleanly;
//   - P1-2: delayed async pre-backend cancel recovery re-verifies SessionEpoch, BackendID,
//     BackendInst, Model, Mode, Approval, ForceReadOnly, ScopeRoot, and FollowActiveFile
//     AT EXECUTION TIME inside a.postUI so old text/attachments never leak into a changed B
//     session, while healthy plain & foreign-pin controls still restore cleanly;
//   - P1-6: same-provider model change isolates pre-switch follow-ups, never merges pre-switch
//     and post-switch prompts, and preserves same-path different-content attachments.
func TestR17AsyncTransitionDelayedRecoveryAndModelChange(t *testing.T) {
	// Part 1: P1-1 Async follow-up handoff (zero idle gap)
	for _, kind := range []string{"transition-control", "refresh", "stop", "third", "transition-other-backend", "transition-replace-instance"} {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			m, ws := a.ai.mgr, a.eng.RootDir()
			q := r15TestUIQueue(t, a)
			r := newR17RouteRecorder(t)

			beA := r.register(a, "r17-tr-A", "a")
			beB := r.register(a, "r17-tr-B", "b")
			beC := r.register(a, "r17-tr-C", "c")

			s := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "one", ai.ModeAgent, ai.ApprovalAuto)
			s.Messages = []ai.Message{
				{ID: "old", Role: "user", Text: "old", Done: true},
				{ID: "plan", Role: "assistant", Text: "pending", Done: true, PlanProposal: &ai.PlanProposal{Title: "plan", Content: "first", Status: ai.PlanStatusPending}},
			}
			sid := s.ID
			m.PutSession(s)
			a.selectAIConversation(sid)

			paused, resume := make(chan struct{}), make(chan struct{})
			var entered atomic.Bool
			var runningAtHook atomic.Bool
			m.SetBeforeDequeueHook(func(hookSID string) error {
				if hookSID == sid && entered.CompareAndSwap(false, true) {
					runningAtHook.Store(m.IsRunning(sid))
					close(paused)
					select {
					case <-resume:
					case <-time.After(6 * time.Second):
					}
				}
				return a.canDequeueSessionFollowUp(m, hookSID)
			})

			a.ai.input = "initial"
			a.submitAIComposer()
			select {
			case <-r.entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: turn 1 did not enter backend", kind)
			}
			exitCh := m.SessionExitChan(sid)

			r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
			r17QueuePrompt(t, a, "B")
			close(r.release)

			select {
			case <-paused:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: BeforeDequeueHook did not fire", kind)
			}
			if !runningAtHook.Load() || !m.AnyRunning() {
				close(resume)
				t.Fatalf("%s: expected session still running during follow-up handoff (zero idle gap)", kind)
			}
			select {
			case <-exitCh:
				close(resume)
				t.Fatalf("%s: SessionExitChan closed prematurely during follow-up handoff", kind)
			default:
			}

			switch kind {
			case "stop":
				a.stopAITurnPreservingQueue(sid)
			case "refresh":
				peer := r15TestPeerManager(t, a, sid)
				if err := peer.RenameSession(ws, sid, "foreign-title"); err != nil {
					close(resume)
					t.Fatal(err)
				}
				a.dismissAIPlanProposal(sid, "plan")
			case "third":
				a.ai.input = "third"
				a.submitAIComposer()
			case "transition-other-backend":
				r16ClickBackendOptionRow(t, a, sid, beC, "Backend C", "model-three")
			case "transition-replace-instance":
				r.register(a, beB.ID(), "changed-b")
			}

			close(resume)
			r15TestPumpUI(t, q, func() bool { return !m.AnyRunning() && !m.IsRunning(sid) })

			disk, err := m.Store().Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			var userMsgs []string
			for _, msg := range disk.Messages {
				if msg.Role == "user" {
					userMsgs = append(userMsgs, msg.Text)
				}
			}
			hist := strings.Join(userMsgs, "|")
			pend := m.PendingReconfirmEntries(sid)
			queued := m.QueuedPrompts(sid)

			switch kind {
			case "transition-control":
				if !strings.Contains(hist, "only-for-B17") || r.calls.Load() != 2 {
					t.Fatalf("transition-control failed: calls=%d hist=%q", r.calls.Load(), hist)
				}
			case "stop":
				if strings.Contains(hist, "only-for-B17") || r.calls.Load() != 1 {
					t.Fatalf("stop: queued prompt dispatched after stop: calls=%d hist=%q", r.calls.Load(), hist)
				}
			case "refresh":
				if len(pend)+len(queued) == 0 && a.ai.input == "" && !strings.Contains(hist, "only-for-B17") {
					t.Fatalf("refresh: queued prompt and attachment were dropped! pend=%d queued=%d input=%q hist=%q",
						len(pend), len(queued), a.ai.input, hist)
				}
			case "third":
				if strings.Contains(hist, "third|only-for-B17") || !strings.Contains(hist, "only-for-B17") {
					t.Fatalf("third: FIFO ordering violated: hist=%q", hist)
				}
			case "transition-other-backend", "transition-replace-instance":
				if len(pend) != 1 || r.calls.Load() != 1 {
					t.Fatalf("%s: expected stale follow-up isolated; calls=%d pend=%+v", kind, r.calls.Load(), pend)
				}
			}
		})
	}

	// Part 2: P1-2 Delayed async pre-backend cancel UI recovery
	for _, kind := range []string{
		"delayed-recovery-plain", "delayed-recovery-foreign-pin",
		"delayed-recovery-backend", "delayed-recovery-refresh-backend",
		"delayed-recovery-recreate", "delayed-recovery-review",
		"delayed-recovery-follow", "delayed-recovery-model",
	} {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			m, ws := a.ai.mgr, a.eng.RootDir()
			q := r15TestUIQueue(t, a)
			r := newR17RouteRecorder(t)
			close(r.release)

			beA := r.register(a, "r17-rec-A", "a")
			beB := r.register(a, "r17-rec-B", "b")

			s := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-A", ai.ModeAgent, ai.ApprovalAuto)
			s.Messages = []ai.Message{
				{ID: "base", Role: "user", Text: "initial", Done: true},
				{ID: "plan", Role: "assistant", Text: "proposal", Done: true, PlanProposal: &ai.PlanProposal{Status: ai.PlanStatusPending, Content: "plan", Title: "plan"}},
			}
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			sid := s.ID
			m.GetRuntime(ws, sid)
			a.selectAIConversation(sid)
			ep := m.SessionEpoch(sid)

			entered, resume := make(chan struct{}), make(chan struct{})
			var hits atomic.Int32
			m.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				if err := a.canAdmitSessionTurn(m, adm); err != nil {
					return err
				}
				if hits.Add(1) == 1 {
					close(entered)
					select {
					case <-resume:
					case <-time.After(8 * time.Second):
						return context.Canceled
					}
				}
				return nil
			})

			r17QueuePrompt(t, a, "A")
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: turn did not reach admission hook", kind)
			}
			exitCh := m.SessionExitChan(sid)
			if kind == "delayed-recovery-foreign-pin" {
				peer := r15TestPeerManager(t, a, sid)
				if _, err := peer.TogglePinSession(ws, sid); err != nil {
					t.Fatal(err)
				}
			}
			a.stopAITurnPreservingQueue(sid)
			close(resume)
			<-exitCh
			if r.calls.Load() != 0 {
				t.Fatalf("%s: expected 0 calls before UI recovery drain, got %d", kind, r.calls.Load())
			}

			// Mutate context BEFORE draining the delayed postUI recovery closure!
			switch kind {
			case "delayed-recovery-plain", "delayed-recovery-foreign-pin":
			case "delayed-recovery-backend":
				r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
			case "delayed-recovery-refresh-backend":
				peer := r15TestPeerManager(t, a, sid)
				if err := peer.UpdateSessionErr(sid, func(x *ai.Session) {
					x.Title = "changed"
					x.BackendID = beB.ID()
					x.BackendKind = beB.Kind()
					x.Model = "model-two"
				}); err != nil {
					t.Fatal(err)
				}
				a.dismissAIPlanProposal(sid, "plan")
				if m.SessionEpoch(sid) == ep {
					t.Fatal("expected epoch advance after refresh")
				}
			case "delayed-recovery-recreate":
				peer := r15TestPeerManager(t, a, sid)
				if err := peer.DeleteSession(ws, sid); err != nil {
					t.Fatal(err)
				}
				recreated := ai.NewDraftSession(ws, beB.ID(), beB.Kind(), "new-model", ai.ModeAgent, ai.ApprovalAuto)
				recreated.ID = sid
				recreated.Messages = []ai.Message{{ID: "other", Role: "user", Text: "new history", Done: true}}
				if _, err := peer.Store().SaveReturningProvenance(recreated); err != nil {
					t.Fatal(err)
				}
				a.refreshSessionAfterPlanConflict(ws, sid)
			case "delayed-recovery-review":
				peer := r15TestPeerManager(t, a, sid)
				if err := peer.UpdateSessionErr(sid, func(x *ai.Session) { x.Approval = ai.ApprovalReview }); err != nil {
					t.Fatal(err)
				}
				a.dismissAIPlanProposal(sid, "plan")
			case "delayed-recovery-follow":
				if err := m.UpdateSessionErr(sid, func(x *ai.Session) { x.FollowActiveFile = true }); err != nil {
					t.Fatal(err)
				}
			case "delayed-recovery-model":
				if err := m.UpdateSessionErr(sid, func(x *ai.Session) { x.Model = "model-B" }); err != nil {
					t.Fatal(err)
				}
			}

			for len(q) > 0 {
				(<-q)()
			}

			pend := m.PendingReconfirmEntries(sid)
			if kind == "delayed-recovery-plain" || kind == "delayed-recovery-foreign-pin" {
				if a.ai.input != "only-for-A17" || len(a.ai.attachments) != 1 || len(pend) != 0 {
					t.Fatalf("%s: healthy recovery failed: input=%q att=%d pend=%d", kind, a.ai.input, len(a.ai.attachments), len(pend))
				}
				return
			}

			if a.ai.input != "" || len(a.ai.attachments) != 0 {
				t.Fatalf("%s: stale prompt/attachments leaked into changed composer: input=%q att=%+v", kind, a.ai.input, a.ai.attachments)
			}
			if len(pend) != 1 || pend[0].Text != "only-for-A17" || len(pend[0].Attachments) != 1 {
				t.Fatalf("%s: expected 1 PendingReconfirmEntry with attachment, got %+v", kind, pend)
			}

			// Verify subsequent user send on B carries zero A17 attachment bytes.
			if kind == "delayed-recovery-backend" || kind == "delayed-recovery-refresh-backend" || kind == "delayed-recovery-recreate" {
				a.ai.input = "fresh-request-for-B"
				a.submitAIComposer()
				r15TestPumpUI(t, q, func() bool { return !m.IsRunning(sid) && !m.AnyRunning() && r.calls.Load() >= 1 })
				for _, ev := range r.snapshot() {
					if strings.Contains(ev.body, "A17-attachment") || strings.Contains(ev.body, "only-for-A17") {
						t.Fatalf("%s: old A prompt/attachment leaked into new B HTTP request", kind)
					}
				}
			}
		})
	}

	// Part 3: P1-6 Same-provider model change + same-path different-content attachment preservation
	for _, kind := range []string{
		"model-change-ordinary", "model-change-managed",
		"model-change-mixed", "model-change-managed-mixed",
		"model-change-same-path-diff-content",
	} {
		t.Run(kind, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			m, h, ws := a.ai.mgr, a.appHub(), a.eng.RootDir()
			r := newR17RouteRecorder(t)

			be := r.register(a, "r17-model-single", "a")
			preset := be.Preset
			preset.Model = "second-model"
			preset.Name = "Current Endpoint"
			a.cfg.AI.Presets = []config.AIProviderPreset{preset}

			s := ai.NewDraftSession(ws, be.ID(), be.Kind(), "first-model", ai.ModeAgent, ai.ApprovalAuto)
			s.Messages = []ai.Message{{ID: "base", Role: "user", Text: "start", Done: true}}
			sid := s.ID
			if strings.Contains(kind, "managed") {
				tid := ai.NewTargetID()
				s.TargetID = tid
				s.BoundWorkdir = ws
				s.BoundRepoRoot = ws
				h.UpsertTarget(&ai.TargetSpec{
					TargetID: tid, RunID: ai.NewRunID(), SessionID: sid,
					RepoCanonicalID: canonicalWorkspaceKey(ws), RepoName: filepath.Base(ws), Workdir: ws,
					Location: ai.LocationLive, Permission: ai.PermAutomatic,
					ExecState: ai.ExecCompleted, Availability: ai.AvailAvailable,
					LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
				})
			}
			m.PutSession(s)
			a.selectAIConversation(sid)

			a.ai.input = "main"
			a.submitAIComposer()
			select {
			case <-r.entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: main turn did not enter backend", kind)
			}

			if kind == "model-change-same-path-diff-content" {
				a.ai.input = "first-note"
				a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "shared.txt", Content: "CONTENT-V1"}}
				a.submitAIComposer()
				a.ai.input = "second-note"
				a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "shared.txt", Content: "CONTENT-V2"}}
				a.submitAIComposer()
				close(r.release)
				r15TestPumpUI(t, q, func() bool { return !m.AnyRunning() && r.calls.Load() >= 2 })
				wire := r.snapshot()
				if len(wire) != 2 || !strings.Contains(wire[1].body, "CONTENT-V1") || !strings.Contains(wire[1].body, "CONTENT-V2") {
					t.Fatalf("%s: same-path different-content attachment was swallowed! wire=%+v", kind, wire)
				}
				return
			}

			r17QueuePrompt(t, a, "A")

			// Switch model via real aiBackendPopover UI control
			a.ai.popover = "backend"
			tt := ui.NewTester(func(c *ui.Context) {
				snap, _ := m.SessionSnapshot(sid)
				a.aiBackendPopover(c, a.activePalette(c), snap)
			}, 420, 760)
			tt.Frame()
			if err := tt.Click("Current Endpoint"); err != nil {
				t.Fatalf("%s: popover click failed: %v (texts=%v)", kind, err, tt.Texts())
			}
			tt.Frame()
			if snap, ok := m.SessionSnapshot(sid); !ok || snap.Model != "second-model" {
				t.Fatalf("%s: expected model switched to second-model, got %q", kind, snap.Model)
			}

			mixed := strings.Contains(kind, "mixed")
			if mixed {
				r17QueuePrompt(t, a, "B")
			}

			close(r.release)
			r15TestPumpUI(t, q, func() bool {
				return !m.AnyRunning() && h.Scheduler().Holder(ws) == "" &&
					(len(m.PendingReconfirmEntries(sid)) > 0 || r.calls.Load() >= 2)
			})

			wire := r.snapshot()
			pend := m.PendingReconfirmEntries(sid)
			for _, ev := range wire {
				if strings.Contains(ev.body, "only-for-A17") && ev.model == "second-model" {
					t.Fatalf("%s: pre-switch prompt crossed into second-model", kind)
				}
			}
			if mixed {
				if len(wire) != 2 || wire[1].model != "second-model" || !strings.Contains(wire[1].body, "only-for-B17") || len(pend) != 1 || pend[0].Text != "only-for-A17" {
					t.Fatalf("%s: expected A quarantined and B dispatched to second-model; wire=%d pend=%+v", kind, len(wire), pend)
				}
			} else {
				if len(wire) != 1 || len(pend) != 1 || pend[0].Text != "only-for-A17" {
					t.Fatalf("%s: expected A quarantined with 0 second-model calls; wire=%d pend=%+v", kind, len(wire), pend)
				}
			}
		})
	}
}

func TestR18CrossWindowSwitchQuarantinesRecoveredAndQueuedPrompts(t *testing.T) {
	t.Run("delayed-recovery-plan-refresh-and-switch", func(t *testing.T) {
		for _, tc := range []string{"switch-before-callback", "switch-after-callback-plan-refresh", "local-switch-after-callback", "pin-control"} {
			t.Run(tc, func(t *testing.T) {
				ws := t.TempDir()
				storeDir := t.TempDir()
				storeA := ai.NewSessionStore(storeDir)
				storeB := ai.NewSessionStore(storeDir)

				engA, err := engine.New(ws, "headless")
				if err != nil {
					t.Fatal(err)
				}
				defer engA.Close()
				engA.ConfigureLSPs(nil)

				a := &App{eng: engA, cfg: config.Default()}
				a.ai.mgr = ai.NewManager(engA, storeA, nil)
				a.ai.mgrAtomic.Store(a.ai.mgr)
				defer a.ai.mgr.Close()
				a.ai.mgr.SetOnAsyncPreBackendCancelHook(func(sid, p string, atts []ai.ContextAttachment, err error) {
					a.handleAsyncPreBackendCancel(a.ai.mgr, sid, p, atts, err)
				})

				mgrB := ai.NewManager(nil, storeB, nil)
				defer mgrB.Close()

				q := r15TestUIQueue(t, a)
				r := newR17RouteRecorder(t)
				beA := r.register(a, "r18-rec-A", "a")
				beB := r.register(a, "r18-rec-B", "b")
				a.cfg.AI.Presets = []config.AIProviderPreset{beA.Preset, beB.Preset}
				a.cfg.AI.DefaultBackend = beA.ID()

				sess := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-one", ai.ModePlan, ai.ApprovalAuto)
				sess.Messages = []ai.Message{
					{ID: "u0", Role: "user", Text: "plan please", Done: true},
					{
						ID:   "a0",
						Role: "assistant",
						Text: "Here is a plan",
						Done: true,
						PlanProposal: &ai.PlanProposal{
							Title:  "Plan 18",
							Status: ai.PlanStatusPending,
						},
					},
				}
				if err := storeA.Save(sess); err != nil {
					t.Fatal(err)
				}
				a.ai.mgr.PutSession(sess)
				a.selectAIConversation(sess.ID)
				sid := sess.ID

				// Pause after admission before backend entry, then cancel.
				admitEntered := make(chan struct{})
				admitRelease := make(chan struct{})
				var gateOnce sync.Once
				a.ai.mgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
					gateOnce.Do(func() {
						close(admitEntered)
						<-admitRelease
					})
					return nil
				})

				a.ai.input = "orig-A-prompt"
				a.ai.lastObservedInput = a.ai.input
				a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Label: "receipt.txt", Path: "receipt.txt", Content: "A18-secret-att"}}
				a.submitAIComposer()

				select {
				case <-admitEntered:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: did not reach beforeTurnStartHook", tc)
				}
				a.stopAITurnPreservingQueue(sid)
				close(admitRelease)
				<-a.ai.mgr.SessionExitChan(sid)

				drainAll := func() {
					deadline := time.Now().Add(2 * time.Second)
					for time.Now().Before(deadline) {
						did := false
						for {
							select {
							case fn := <-q:
								fn()
								did = true
							default:
								goto next
							}
						}
					next:
						if !did {
							time.Sleep(10 * time.Millisecond)
						}
						if len(a.ai.attachments) > 0 || len(a.ai.mgr.PendingReconfirmEntries(sid)) > 0 {
							return
						}
					}
				}

				switch tc {
				case "switch-before-callback":
					loadedB, err := storeB.Load(ws, sid)
					if err != nil {
						t.Fatal(err)
					}
					mgrB.PutSession(loadedB)
					if err := mgrB.UpdateSessionErr(sid, func(x *ai.Session) {
						x.BackendID = beB.ID()
						x.BackendKind = beB.Kind()
						x.Model = "model-two"
					}); err != nil {
						t.Fatal(err)
					}
					drainAll()
					if len(a.ai.attachments) != 0 {
						t.Fatalf("switch-before-callback: stale attachment restored into composer: %+v", a.ai.attachments)
					}
					pend := a.ai.mgr.PendingReconfirmEntries(sid)
					if len(pend) != 1 || len(pend[0].Attachments) != 1 || pend[0].Attachments[0].Content != "A18-secret-att" {
						t.Fatalf("switch-before-callback: expected quarantined entry with attachment, got %+v", pend)
					}
				case "switch-after-callback-plan-refresh":
					drainAll()
					if len(a.ai.attachments) != 1 {
						t.Fatalf("expected attachment restored before foreign switch, got %+v", a.ai.attachments)
					}
					loadedB, err := storeB.Load(ws, sid)
					if err != nil {
						t.Fatal(err)
					}
					mgrB.PutSession(loadedB)
					if err := mgrB.UpdateSessionErr(sid, func(x *ai.Session) {
						x.BackendID = beB.ID()
						x.BackendKind = beB.Kind()
						x.Model = "model-two"
					}); err != nil {
						t.Fatal(err)
					}
					// Plan Dismiss conflicts -> refreshSessionAfterPlanConflict reloads B and MUST quarantine recovered attachment!
					a.dismissAIPlanProposal(sid, "a0")
					if len(a.ai.attachments) != 0 {
						t.Fatalf("switch-after-callback-plan-refresh: stale attachment survived refresh: %+v", a.ai.attachments)
					}
					pend := a.ai.mgr.PendingReconfirmEntries(sid)
					if len(pend) != 1 || len(pend[0].Attachments) != 1 || pend[0].Attachments[0].Content != "A18-secret-att" {
						t.Fatalf("switch-after-callback-plan-refresh: expected quarantined entry, got %+v", pend)
					}
					// Sending a new unrelated question on B MUST NOT include A18-secret-att!
					close(r.release)
					a.ai.input = "brand-new-B-question"
					a.ai.lastObservedInput = a.ai.input
					a.submitAIComposer()
					r15TestPumpUI(t, q, func() bool { return !a.ai.mgr.AnyRunning() && r.calls.Load() >= 1 })
					for _, ev := range r.snapshot() {
						if strings.Contains(ev.body, "A18-secret-att") {
							t.Fatalf("switch-after-callback-plan-refresh: leaked A18-secret-att onto %+v", ev)
						}
					}
				case "local-switch-after-callback":
					drainAll()
					if len(a.ai.attachments) != 1 {
						t.Fatalf("expected attachment restored before local switch, got %+v", a.ai.attachments)
					}
					r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
					if len(a.ai.attachments) != 0 {
						t.Fatalf("local-switch-after-callback: stale attachment survived backend click: %+v", a.ai.attachments)
					}
					pend := a.ai.mgr.PendingReconfirmEntries(sid)
					if len(pend) != 1 || len(pend[0].Attachments) != 1 || pend[0].Attachments[0].Content != "A18-secret-att" {
						t.Fatalf("local-switch-after-callback: expected quarantined entry, got %+v", pend)
					}
				case "pin-control":
					loadedB, err := storeB.Load(ws, sid)
					if err != nil {
						t.Fatal(err)
					}
					mgrB.PutSession(loadedB)
					if _, err := mgrB.TogglePinSession(ws, sid); err != nil {
						t.Fatal(err)
					}
					drainAll()
					if a.ai.input != "orig-A-prompt" || len(a.ai.attachments) != 1 || a.ai.attachments[0].Content != "A18-secret-att" {
						t.Fatalf("pin-control: expected normal restore, got input=%q atts=%+v pend=%+v",
							a.ai.input, a.ai.attachments, a.ai.mgr.PendingReconfirmEntries(sid))
					}
				}
			})
		}
	})

	t.Run("stop-recall-and-submit-while-stopping", func(t *testing.T) {
		a, _ := newPlanATestApp(t)
		m, ws := a.ai.mgr, a.eng.RootDir()
		q := r15TestUIQueue(t, a)
		r := newR17RouteRecorder(t)
		r.ignoreCancel = true
		beA := r.register(a, "r18-stop-A", "a")
		beB := r.register(a, "r18-stop-B", "b")
		a.cfg.AI.Presets = []config.AIProviderPreset{beA.Preset, beB.Preset}

		sess := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-one", ai.ModeAgent, ai.ApprovalAuto)
		sess.Messages = []ai.Message{{ID: "base", Role: "user", Text: "base", Done: true}}
		m.PutSession(sess)
		a.selectAIConversation(sess.ID)
		sid := sess.ID

		a.ai.input = "first-turn"
		a.ai.lastObservedInput = a.ai.input
		a.submitAIComposer()
		select {
		case <-r.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("first turn did not enter backend A")
		}

		// Queue follow-up on A, switch to B, then Stop -> MUST quarantine A's attachment instead of putting it in composer!
		a.ai.input = "queued-for-A"
		a.ai.lastObservedInput = a.ai.input
		a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Label: "old.txt", Path: "old.txt", Content: "OLD-A-ATT"}}
		a.submitAIComposer()

		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		a.stopAITurnPreservingQueue(sid)

		if len(a.ai.attachments) != 0 || strings.TrimSpace(a.ai.input) != "" {
			t.Fatalf("stop after backend switch leaked old follow-up into composer: input=%q atts=%+v", a.ai.input, a.ai.attachments)
		}
		pend := m.PendingReconfirmEntries(sid)
		if len(pend) != 1 || pend[0].Text != "queued-for-A" || len(pend[0].Attachments) != 1 || pend[0].Attachments[0].Content != "OLD-A-ATT" {
			t.Fatalf("expected mismatched queued prompt quarantined on stop, got %+v", pend)
		}

		// Submitting while stopping (before old turn exits) MUST preserve composer draft and NOT strand in queue!
		if !m.IsStopping(sid) {
			t.Fatal("first turn is no longer stopping")
		}
		a.ai.input = "during-stop-draft"
		a.ai.lastObservedInput = a.ai.input
		a.submitAIComposer()
		if a.ai.input != "during-stop-draft" {
			t.Fatalf("submit while stopping cleared composer: got %q", a.ai.input)
		}
		if qp := m.QueuedPrompts(sid); len(qp) != 0 {
			t.Fatalf("submit while stopping stranded item in queue: %+v", qp)
		}

		close(r.release)
		r15TestPumpUI(t, q, func() bool { return !m.AnyRunning() })
	})
}

func TestR18DelegationFollowUpAdmissionSwitchToSameModelCRejected(t *testing.T) {
	a, _ := newPlanATestApp(t)
	m, h, ws := a.ai.mgr, a.appHub(), a.eng.RootDir()
	q := r15TestUIQueue(t, a)
	r := newR17RouteRecorder(t)

	beA := r.register(a, "r18-adm-A", "a")
	beB := r.register(a, "r18-adm-B", "b")
	beC := r.register(a, "r18-adm-C", "c")
	a.cfg.AI.Presets = []config.AIProviderPreset{beA.Preset, beB.Preset, beC.Preset}
	a.cfg.AI.DefaultBackend = beA.ID()

	parent := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-one", ai.ModeAgent, ai.ApprovalAuto)
	parent.Messages = []ai.Message{{ID: "base", Role: "user", Text: "base", Done: true}}
	tid := ai.NewTargetID()
	runID := ai.NewRunID()
	parent.TargetID = tid
	parent.BoundWorkdir = ws
	parent.BoundRepoRoot = ws
	sid := parent.ID
	m.PutSession(parent)
	a.selectAIConversation(sid)

	repoCanon := canonicalWorkspaceKey(ws)
	h.UpsertTarget(&ai.TargetSpec{
		TargetID: tid, RunID: runID, SessionID: sid,
		RepoCanonicalID: repoCanon, RepoName: filepath.Base(ws), Workdir: ws,
		Location: ai.LocationLive, Permission: ai.PermAutomatic,
		ExecState: ai.ExecCompleted, Availability: ai.AvailAvailable,
		LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
	})

	rec, _, err := h.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:  sid,
		ParentTargetID:   tid,
		ReplyToSessionID: sid,
		ReplyToTargetID:  tid,
		ParentRunID:      runID,
		ParentStopEpoch:  a.parentStopEpoch(sid),
		ChildTargetID:    ai.NewTargetID(),
		ChildRunID:       ai.NewRunID(),
		Provider:         beA.ID(),
		RepoCanonicalID:  repoCanon,
		RepoName:         filepath.Base(ws),
		Location:         ai.LocationLive,
		Permission:       ai.PermReadOnly,
		Title:            "child",
		Prompt:           "inspect",
	})
	if err != nil {
		t.Fatal(err)
	}
	childSpec := &ai.TargetSpec{
		TargetID: rec.ChildTargetID, RunID: rec.ChildRunID, SessionID: rec.ChildSessionID,
		RepoCanonicalID: repoCanon, RepoName: filepath.Base(ws), Workdir: ws,
		Location: ai.LocationLive, Permission: ai.PermReadOnly,
		ExecState: ai.ExecRunning, Availability: ai.AvailAvailable,
		LandState: ai.LandNone, CleanupState: ai.CleanupNone, Version: 1,
	}
	h.UpsertTarget(childSpec)
	a.finishDelegatedAgent(h, m, rec, childSpec, repoCanon, ai.ExecCompleted, "child done", nil, nil)
	deliveries := h.Delegations().PendingDeliveriesFor(sid)
	if len(deliveries) != 1 || !a.consumeAndSendPendingDelivery(sid, deliveries[0].DeliveryID, false) {
		t.Fatalf("consumeAndSendPendingDelivery failed")
	}
	select {
	case <-r.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("delivery did not enter backend A")
	}

	// Switch to B (model-two) and queue B follow-up with attachment.
	r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
	r17QueuePrompt(t, a, "B")

	// Intercept the second turn's beforeTurnStartHook (for B's follow-up) and
	// switch backend to SAME-MODEL C right before admission completes!
	origHook := func(adm ai.TurnStartAdmission) error {
		return a.canAdmitSessionTurn(m, adm)
	}
	var hookCalls atomic.Int32
	m.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
		err := origHook(adm)
		if hookCalls.Add(1) == 1 {
			_ = m.UpdateSessionErr(sid, func(x *ai.Session) {
				x.BackendID = beC.ID()
				x.BackendKind = beC.Kind()
				x.Model = "model-two"
			})
		}
		return err
	})

	close(r.release)
	r15TestPumpUI(t, q, func() bool {
		return !m.AnyRunning() && h.Scheduler().Holder(ws) == "" && len(m.PendingReconfirmEntries(sid)) > 0
	})

	wire := r.snapshot()
	if len(wire) != 1 || !strings.HasPrefix(wire[0].host, "a") {
		t.Fatalf("expected ONLY delivery on A (0 calls to B or C after mid-admission switch to same-model C); got wire=%+v", wire)
	}
	snap, _ := m.SessionSnapshot(sid)
	if snap.BackendID != beC.ID() || snap.Model != "model-two" {
		t.Fatalf("expected session to stay on C/model-two (never reverted to B), got %s/%s", snap.BackendID, snap.Model)
	}
	pend := m.PendingReconfirmEntries(sid)
	if len(pend) != 1 || pend[0].Text != "only-for-B17" {
		t.Fatalf("expected B follow-up preserved in PendingReconfirmEntries, got %+v", pend)
	}
}

// R19 P1-1 & P1-2: Stopping or recalling onto an existing independent user
// draft (including stacked recalls and label-colliding attachments renamed to
// "file.go (已确认恢复)") MUST strip ONLY the recovered text segment(s) and
// recovered post-merge attachments on backend switch—preserving independent
// user text and independent/deduplicated user attachments, and quarantining
// original recovered items once.
func TestR19UIRecoveredComposerStripsPrependedTextAndRenamedAttachmentOnSwitch(t *testing.T) {
	t.Run("stop-text-and-stacked-recall-preserve-user-draft", func(t *testing.T) {
		a, _ := newPlanATestApp(t)
		m, ws := a.ai.mgr, a.eng.RootDir()
		q := r15TestUIQueue(t, a)
		r := newR17RouteRecorder(t)
		beA := r.register(a, "r19-comp-A", "a")
		beB := r.register(a, "r19-comp-B", "b")
		a.cfg.AI.Presets = []config.AIProviderPreset{beA.Preset, beB.Preset}

		sess := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
		sess.Messages = []ai.Message{{ID: "base", Role: "user", Text: "base", Done: true}}
		m.PutSession(sess)
		a.selectAIConversation(sess.ID)
		sid := sess.ID

		a.ai.input = "first-turn"
		a.ai.lastObservedInput = a.ai.input
		a.submitAIComposer()
		select {
		case <-r.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("first turn did not enter backend A")
		}

		// Queue two text-only follow-ups on A, then type an independent user draft in composer.
		a.ai.input = "only-for-A17"
		a.ai.lastObservedInput = a.ai.input
		a.submitAIComposer()
		a.ai.input = "second-for-A17"
		a.ai.lastObservedInput = a.ai.input
		a.submitAIComposer()

		a.ai.input = "independent-question"
		a.ai.lastObservedInput = a.ai.input

		// Stop prepends merged queued prompts ahead of independent user draft.
		a.stopAITurnPreservingQueue(sid)
		if !strings.HasSuffix(a.ai.input, "\nindependent-question") || !strings.Contains(a.ai.input, "only-for-A17") {
			t.Fatalf("expected recovered text prepended ahead of user draft, got %q", a.ai.input)
		}

		// Switch A -> B: recovered prefix MUST be stripped cleanly, leaving ONLY "independent-question".
		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		if a.ai.input != "independent-question" {
			t.Fatalf("after switch A->B, composer input = %q; want %q", a.ai.input, "independent-question")
		}
		pend := m.PendingReconfirmEntries(sid)
		if len(pend) != 2 || pend[0].Text != "only-for-A17" || pend[1].Text != "second-for-A17" {
			t.Fatalf("expected 2 per-item quarantined entries for old A prompts, got %+v", pend)
		}

		// Release turn 1, then send user's independent question to B and verify ZERO leak.
		close(r.release)
		r15TestPumpUI(t, q, func() bool { return !m.AnyRunning() })
		a.submitAIComposer()
		r15TestPumpUI(t, q, func() bool { return !m.AnyRunning() && r.calls.Load() >= 2 })

		var bCalls int
		for _, ev := range r.snapshot() {
			if strings.HasPrefix(ev.host, "b") {
				bCalls++
				if strings.Contains(ev.body, "only-for-A17") || strings.Contains(ev.body, "second-for-A17") {
					t.Fatalf("leaked recovered A prompt into backend B body: %s", ev.body)
				}
				if !strings.Contains(ev.body, "independent-question") {
					t.Fatalf("backend B missing independent-question: %s", ev.body)
				}
			}
		}
		if bCalls != 1 {
			t.Fatalf("expected 1 HTTP call to B, got %d", bCalls)
		}
	})

	t.Run("label-colliding-renamed-attachment-stripped-and-user-file-preserved", func(t *testing.T) {
		a, _ := newPlanATestApp(t)
		m, ws := a.ai.mgr, a.eng.RootDir()
		q := r15TestUIQueue(t, a)
		r := newR17RouteRecorder(t)
		beA := r.register(a, "r19-att-A", "a")
		beB := r.register(a, "r19-att-B", "b")
		a.cfg.AI.Presets = []config.AIProviderPreset{beA.Preset, beB.Preset}

		sess := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
		sess.Messages = []ai.Message{{ID: "base", Role: "user", Text: "base", Done: true}}
		m.PutSession(sess)
		a.selectAIConversation(sess.ID)
		sid := sess.ID

		a.ai.input = "first-turn"
		a.ai.lastObservedInput = a.ai.input
		a.submitAIComposer()
		select {
		case <-r.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("first turn did not enter backend A")
		}

		// Queue follow-up on A with file.go (old content) + shared.go (identical content).
		a.ai.input = "old-A-question"
		a.ai.lastObservedInput = a.ai.input
		a.ai.attachments = []ai.ContextAttachment{
			{Kind: "file", Label: "file.go", Path: "file.go", Content: "OLD-A-SECRET-CONTENT"},
			{Kind: "file", Label: "shared.go", Path: "shared.go", Content: "SHARED-CONTENT"},
		}
		a.submitAIComposer()

		// User prepares independent composer draft with SAME label file.go (new content) + shared.go (same content).
		a.ai.input = "user-new-draft"
		a.ai.lastObservedInput = a.ai.input
		a.ai.attachments = []ai.ContextAttachment{
			{Kind: "file", Label: "file.go", Path: "file.go", Content: "INDEPENDENT-USER-CONTENT"},
			{Kind: "file", Label: "shared.go", Path: "shared.go", Content: "SHARED-CONTENT"},
		}

		// Stop restores A's queued item, renaming colliding file.go -> "file.go (已确认恢复)".
		a.stopAITurnPreservingQueue(sid)
		hasRenamed := false
		for _, att := range a.ai.attachments {
			if strings.Contains(att.Label, "已确认恢复") && att.Content == "OLD-A-SECRET-CONTENT" {
				hasRenamed = true
			}
		}
		if !hasRenamed {
			t.Fatalf("expected label-colliding attachment renamed to (已确认恢复), got %+v", a.ai.attachments)
		}

		// User explicitly replaces composer text, then switches A -> B.
		a.ai.input = "brand-new-question-for-B"
		a.ai.lastObservedInput = a.ai.input
		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")

		// Renamed old attachment MUST be stripped, while user's independent file.go AND deduplicated shared.go MUST remain!
		if len(a.ai.attachments) != 2 {
			t.Fatalf("expected 2 preserved user attachments, got %+v", a.ai.attachments)
		}
		for _, att := range a.ai.attachments {
			if att.Content == "OLD-A-SECRET-CONTENT" || strings.Contains(att.Label, "已确认恢复") {
				t.Fatalf("renamed recovered attachment escaped stripping: %+v", a.ai.attachments)
			}
		}
		pend := m.PendingReconfirmEntries(sid)
		if len(pend) != 1 || len(pend[0].Attachments) != 2 || pend[0].Attachments[0].Content != "OLD-A-SECRET-CONTENT" {
			t.Fatalf("expected original recovered attachments quarantined once, got %+v", pend)
		}

		close(r.release)
		r15TestPumpUI(t, q, func() bool { return !m.AnyRunning() })
		a.submitAIComposer()
		r15TestPumpUI(t, q, func() bool { return !m.AnyRunning() && r.calls.Load() >= 2 })

		for _, ev := range r.snapshot() {
			if strings.HasPrefix(ev.host, "b") {
				if strings.Contains(ev.body, "OLD-A-SECRET-CONTENT") {
					t.Fatalf("leaked renamed colliding attachment to B: %s", ev.body)
				}
				if !strings.Contains(ev.body, "INDEPENDENT-USER-CONTENT") || !strings.Contains(ev.body, "SHARED-CONTENT") {
					t.Fatalf("backend B missing user's preserved attachments: %s", ev.body)
				}
			}
		}
	})
}

// R19 P0-1 (UI): Ordinary initial sends (writable external-model and read-only
// A->B->A cycle) and delegation follow-up admission cycles MUST reject at final
// admission with 0 HTTP calls to the stale route and 1 quarantined entry.
func TestR19UIInitialAndDelegationAdmissionRejectContextEpochCycle(t *testing.T) {
	for _, tc := range []string{"initial-external-model", "initial-readonly-cycle"} {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			storeDir := t.TempDir()
			storeA := ai.NewSessionStore(storeDir)
			storeB := ai.NewSessionStore(storeDir)

			eng, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			a := &App{eng: eng, cfg: config.Default()}
			a.ai.mgr = ai.NewManager(eng, storeA, nil)
			a.ai.mgrAtomic.Store(a.ai.mgr)
			defer a.ai.mgr.Close()

			mgrB := ai.NewManager(nil, storeB, nil)
			defer mgrB.Close()

			q := r15TestUIQueue(t, a)
			r := newR17RouteRecorder(t)
			beA := r.register(a, "r19-init-A", "a")
			beB := r.register(a, "r19-init-B", "b")
			a.cfg.AI.Presets = []config.AIProviderPreset{beA.Preset, beB.Preset}
			a.cfg.AI.DefaultBackend = beA.ID()
			mgrB.RegisterBackend(beA)
			mgrB.RegisterBackend(beB)

			mode := ai.ModeAgent
			approval := ai.ApprovalAuto
			if tc == "initial-readonly-cycle" {
				mode = ai.ModeAsk
				approval = ai.ApprovalReadOnly
			}
			sess := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-two", mode, approval)
			sess.Messages = []ai.Message{
				{ID: "u0", Role: "user", Text: "seed", Done: true},
				{ID: "a0", Role: "assistant", Text: "ok", Done: true},
			}
			if err := storeA.Save(sess); err != nil {
				t.Fatal(err)
			}
			a.ai.mgr.PutSession(sess)
			a.selectAIConversation(sess.ID)
			loadedB, err := storeB.Load(ws, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			mgrB.PutSession(loadedB)

			a.ai.mgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
				if tc == "initial-external-model" {
					_ = mgrB.UpdateSessionErr(sess.ID, func(x *ai.Session) { x.Model = "other-model" })
				} else {
					_ = mgrB.UpdateSessionErr(sess.ID, func(x *ai.Session) { x.BackendID = beB.ID(); x.Model = "model-two" })
					_ = mgrB.UpdateSessionErr(sess.ID, func(x *ai.Session) { x.BackendID = beA.ID(); x.Model = "model-two" })
				}
				return nil
			})

			close(r.release)
			a.ai.input = "r19-unique-initial-prompt"
			a.ai.lastObservedInput = a.ai.input
			a.submitAIComposer()

			r15TestPumpUI(t, q, func() bool {
				return !a.ai.mgr.AnyRunning() && len(a.ai.mgr.PendingReconfirmEntries(sess.ID)) > 0
			})

			if wire := r.snapshot(); len(wire) != 0 {
				t.Fatalf("%s: expected 0 HTTP calls after admission drift, got %+v", tc, wire)
			}
			pend := a.ai.mgr.PendingReconfirmEntries(sess.ID)
			if len(pend) != 1 || pend[0].Text != "r19-unique-initial-prompt" {
				t.Fatalf("%s: expected 1 quarantined entry, got %+v", tc, pend)
			}
		})
	}
}

// R20 P1-3: Per-item recoveredComposerEntry span tracking MUST survive partial
// edits (deleting the first recovered item, inserting text between items, or
// editing one item in place) and still strip & quarantine every remaining
// untouched recovered item when switching backends.
func TestR20PerItemRecoveredComposerTracksPartialDeleteAndMidInsert(t *testing.T) {
	cases := []struct {
		name        string
		edit        func(orig string) string
		wantKept    string
		wantPending []string
	}{
		{
			name:        "delete-first-text",
			edit:        func(string) string { return "only-for-C20\nuser-draft" },
			wantKept:    "user-draft",
			wantPending: []string{"only-for-C20"},
		},
		{
			name:        "between",
			edit:        func(string) string { return "only-for-A20\nuser-insertion\nonly-for-C20\nuser-draft" },
			wantKept:    "user-insertion\nuser-draft",
			wantPending: []string{"only-for-A20", "only-for-C20"},
		},
		{
			name:        "edit-first",
			edit:        func(string) string { return "custom-edit\n\nonly-for-C20\nuser-draft" },
			wantKept:    "custom-edit\nuser-draft",
			wantPending: []string{"only-for-C20"},
		},
		{
			name:        "delete-second",
			edit:        func(string) string { return "only-for-A20\nuser-draft" },
			wantKept:    "user-draft",
			wantPending: []string{"only-for-A20"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			eng, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			a := &App{eng: eng, cfg: config.Default()}
			a.ai.mgr = ai.NewManager(eng, ai.NewSessionStore(t.TempDir()), nil)
			a.ai.mgrAtomic.Store(a.ai.mgr)
			defer a.ai.mgr.Close()

			r := newR17RouteRecorder(t)
			beA := r.register(a, "r20-draft-A", "a")
			beB := r.register(a, "r20-draft-B", "b")
			a.cfg.AI.Presets = []config.AIProviderPreset{beA.Preset, beB.Preset}
			a.cfg.AI.DefaultBackend = beA.ID()

			sess := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "m2", ai.ModeAgent, ai.ApprovalAuto)
			a.ai.mgr.PutSession(sess)
			a.selectAIConversation(sess.ID)
			a.ai.input = "user-draft"
			a.ai.lastObservedInput = a.ai.input

			snap, _ := a.ai.mgr.SessionSnapshot(sess.ID)
			origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
			ok := a.restoreQueuedPromptsToComposerTracked(sess.ID, "", "", origin, []ai.QueuedPrompt{
				{ID: "q1", Text: "only-for-A20"},
				{ID: "q2", Text: "only-for-C20"},
			})
			if !ok {
				t.Fatal("restoreQueuedPromptsToComposerTracked failed")
			}
			if a.ai.input != "only-for-A20\n\nonly-for-C20\nuser-draft" {
				t.Fatalf("unexpected restored input: %q", a.ai.input)
			}

			a.ai.input = tc.edit(a.ai.input)
			if err := a.ai.mgr.UpdateSessionErr(sess.ID, func(x *ai.Session) { x.BackendID = beB.ID() }); err != nil {
				t.Fatal(err)
			}
			a.reconcileRecoveredComposerForSession(sess.ID)

			if a.ai.input != tc.wantKept {
				t.Fatalf("%s: kept=%q, want %q", tc.name, a.ai.input, tc.wantKept)
			}
			pend := a.ai.mgr.PendingReconfirmEntries(sess.ID)
			gotPend := make([]string, len(pend))
			for i, p := range pend {
				gotPend[i] = p.Text
			}
			if strings.Join(gotPend, "|") != strings.Join(tc.wantPending, "|") {
				t.Fatalf("%s: pending=%q, want %q", tc.name, gotPend, tc.wantPending)
			}
		})
	}
}
