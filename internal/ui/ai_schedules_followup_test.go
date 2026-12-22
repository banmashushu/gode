package ui

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
)

type captureAIBackend struct {
	mu     sync.Mutex
	id     string
	kind   ai.BackendKind
	reqs   []ai.TurnRequest
	doneCh chan ai.TurnRequest
}

func (b *captureAIBackend) ID() string           { return b.id }
func (b *captureAIBackend) Name() string         { return b.id }
func (b *captureAIBackend) Kind() ai.BackendKind { return b.kind }
func (b *captureAIBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{SupportsNativeResume: b.kind == ai.BackendClaudeCLI}
}
func (b *captureAIBackend) RunTurn(_ context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	b.mu.Lock()
	b.reqs = append(b.reqs, req)
	b.mu.Unlock()
	emit(ai.Event{Kind: ai.EventTextDelta, Text: "已收到历史上下文并继续处理"})
	emit(ai.Event{Kind: ai.EventDone})
	if b.doneCh != nil {
		select {
		case b.doneCh <- req:
		default:
		}
	}
	return nil
}

func TestAIScheduleRunningListPageAndBackNavigation(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.ai.show = true
	app.ai.popover = "schedules"

	sess1 := ai.NewDraftSession(eng.RootDir(), "test", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
	sess1.Messages = []ai.Message{{ID: "u1", Role: "user", Text: "Live run 1 output", Done: true}}
	app.ai.mgr.PutSession(sess1)

	now := time.Now()
	run1 := ai.ScheduledRun{
		ID: "run-live-1", TaskID: "t1", TaskName: "每日推进巡检",
		Status: ai.RunRunning, SessionID: sess1.ID, StartedAt: now.Add(-2 * time.Minute),
	}
	run2 := ai.ScheduledRun{
		ID: "run-live-2", TaskID: "t2", TaskName: "Slack PR 审查",
		Source: ai.ExternalSourceClaude, Status: ai.RunRunning, StartedAt: now.Add(-30 * time.Second),
	}
	app.ai.schedules = aiScheduleView{
		tasks: []ai.ScheduledTask{
			{ID: "t1", Name: "每日推进巡检", Enabled: true, Frequency: ai.ScheduleDaily, NextAt: now.Add(time.Hour)},
			{ID: "t2", Name: "Slack PR 审查", Source: ai.ExternalSourceClaude, Enabled: true, Frequency: ai.ScheduleSource},
		},
		runs:    []ai.ScheduledRun{run1, run2},
		running: []ai.ScheduledRun{run1, run2},
	}

	tt := ui.NewTester(app.view, 1280, 840)
	tt.Frame()

	// Scheduled tasks list should show Running (2) toolbar button and inline running summary section.
	if !tt.HasText("运行中 (2)") {
		t.Fatalf("expected 运行中 (2) badge on Scheduled tasks page; visible: %v", tt.Texts())
	}
	if !tt.HasText("每日推进巡检") || !tt.HasText("Slack PR 审查") {
		t.Fatalf("expected both running tasks visible; visible: %v", tt.Texts())
	}

	// Clicking 运行中 (2) opens the dedicated Running tasks page.
	if err := tt.Click("运行中 (2)"); err != nil {
		t.Fatalf("click 运行中 (2): %v", err)
	}
	tt.Frame()
	if app.ai.schedules.page != "running" {
		t.Fatalf("expected running page, got %q", app.ai.schedules.page)
	}
	if !tt.HasText("运行中的任务") || !tt.HasText("2 个任务正在运行") {
		t.Fatalf("expected Running tasks header & count; visible: %v", tt.Texts())
	}

	// Clicking 查看执行对话 opens transcript and remembers returning to running page.
	if err := tt.Click("查看执行对话"); err != nil {
		t.Fatalf("click 查看执行对话: %v", err)
	}
	tt.Frame()
	if app.ai.schedules.page != "transcript" || !tt.HasText("Live run 1 output") {
		t.Fatalf("expected transcript for running task; page=%q visible=%v", app.ai.schedules.page, tt.Texts())
	}
	// Active running task should NOT show the finished-run follow-up composer.
	if tt.HasText("携带当前上下文") {
		t.Fatalf("running task transcript should not show follow-up composer while still active")
	}
	// Back button should return to running page.
	if err := tt.Click("返回运行中"); err != nil {
		t.Fatalf("click 返回运行中: %v", err)
	}
	tt.Frame()
	if app.ai.schedules.page != "running" {
		t.Fatalf("expected back to return to running page, got %q", app.ai.schedules.page)
	}

	// Empty running list renders clean empty state.
	app.ai.schedules.running = nil
	tt.Frame()
	if !tt.HasText("当前没有正在运行的定时任务。") {
		t.Fatalf("expected empty running state; visible: %v", tt.Texts())
	}
}

func TestAIScheduleRunConversationFollowUpCarriesContext(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	fake := &captureAIBackend{id: "openai", kind: ai.BackendOpenAICompat, doneCh: make(chan ai.TurnRequest, 1)}
	app.ai.mgr.RegisterBackend(fake)
	app.ai.show = true
	app.ai.popover = "schedules"

	origSess := ai.NewDraftSession(ws, "openai", ai.BackendOpenAICompat, "gpt-5", ai.ModeAsk, ai.ApprovalReadOnly)
	origSess.Title = "YAAS-21006 每日推进"
	origSess.Messages = []ai.Message{
		{ID: "u1", Role: "user", Text: "检查每日任务推进状态", Done: true},
		{ID: "a1", Role: "assistant", Text: "5. 逾期和阻塞：Jira 不可用，请手动补充 progress.md。", Done: true},
	}
	app.ai.mgr.PutSession(origSess)

	run := ai.ScheduledRun{
		ID:        "run-hist-1",
		TaskID:    "task-1",
		TaskName:  "YAAS-21006 每日推进",
		SessionID: origSess.ID,
		Status:    ai.RunSucceeded,
		Summary:   "Jira 不可用",
		StartedAt: time.Now().Add(-10 * time.Minute),
	}
	app.ai.schedules = aiScheduleView{
		page: "history",
		runs: []ai.ScheduledRun{run},
	}

	// Open the finished historical run conversation.
	app.viewScheduleRun(run)
	tt := ui.NewTester(app.view, 1280, 840)
	tt.Frame()

	if app.ai.schedules.page != "transcript" {
		t.Fatalf("expected transcript page, got %q", app.ai.schedules.page)
	}
	if !tt.HasText("继续对话") || !tt.HasText("携带当前上下文 · 2 条历史消息") {
		t.Fatalf("expected follow-up controls in Run conversation; visible: %v", tt.Texts())
	}

	// Type a follow-up in the inline composer and click 发送.
	app.ai.schedules.followUpInput = "请帮我把上面的日志直接写进 progress.md"
	tt.Frame()
	if err := tt.Click("发送"); err != nil {
		t.Fatalf("click 发送: %v; visible: %v", err, tt.Texts())
	}
	tt.Frame()

	// Should switch out of schedules into main AI chat with a NEW session ID (original preserved).
	if app.ai.popover != "" {
		t.Fatalf("expected main AI chat after sending follow-up, got popover=%q", app.ai.popover)
	}
	if app.ai.activeID == origSess.ID {
		t.Fatal("follow-up must not overwrite original scheduled run session")
	}

	select {
	case req := <-fake.doneCh:
		if len(req.History) != 2 {
			t.Fatalf("expected 2 prior historical messages carried into follow-up turn, got %d", len(req.History))
		}
		if !strings.Contains(req.History[1].PlainText(), "progress.md") {
			t.Fatalf("prior assistant context missing: %+v", req.History[1])
		}
		if req.Prompt != "请帮我把上面的日志直接写进 progress.md" {
			t.Fatalf("unexpected follow-up prompt: %q", req.Prompt)
		}
		hasRunAtt := false
		for _, att := range req.Attachments {
			if att.Kind == "scheduled_run" && strings.Contains(att.Content, "YAAS-21006 每日推进") {
				hasRunAtt = true
			}
		}
		if !hasRunAtt {
			t.Fatalf("expected scheduled_run context attachment on follow-up turn, got %+v", req.Attachments)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for follow-up turn to execute")
	}

	// Original archived session must still have exactly its original 2 messages.
	origSnap, _, _, ok := app.ai.mgr.SnapshotSession(origSess.ID)
	if !ok || len(origSnap.Messages) != 2 {
		t.Fatalf("original scheduled session was modified: ok=%v msgs=%d", ok, len(origSnap.Messages))
	}
}

func TestAIScheduleHistoryCardContinueInChatLoadsContextWithoutSending(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.ai.show = true
	app.ai.popover = "schedules"

	origSess := ai.NewDraftSession(ws, "claude_cli", ai.BackendClaudeCLI, "opus", ai.ModeAsk, ai.ApprovalReadOnly)
	origSess.CLISessionID = "claude-orig-123"
	origSess.Messages = []ai.Message{
		{ID: "u1", Role: "user", Text: "Daily scan", Done: true},
		{ID: "a1", Role: "assistant", Text: "All checks green", Done: true},
	}
	app.ai.mgr.PutSession(origSess)

	run := ai.ScheduledRun{
		ID:        "run-hist-2",
		TaskName:  "Daily scan",
		SessionID: origSess.ID,
		Status:    ai.RunSucceeded,
	}
	app.ai.schedules = aiScheduleView{
		page: "history",
		runs: []ai.ScheduledRun{run},
	}

	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 300, 760) // narrow sidebar test
	tt.Frame()
	if err := tt.Click("继续对话"); err != nil {
		t.Fatalf("click 继续对话 from history card: %v; visible: %v", err, tt.Texts())
	}
	tt.Frame()

	if app.ai.popover != "" {
		t.Fatalf("expected return to main chat after Continue, got popover=%q", app.ai.popover)
	}
	if !app.ai.forkNext {
		t.Fatal("expected same-workspace Claude follow-up to set forkNext=true")
	}
	if len(app.ai.attachments) != 1 || app.ai.attachments[0].Kind != "scheduled_run" {
		t.Fatalf("expected scheduled_run attachment preloaded in main composer, got %+v", app.ai.attachments)
	}
	snap, _, _, ok := app.ai.mgr.SnapshotSession(app.ai.activeID)
	if !ok || len(snap.Messages) != 2 || snap.ID == origSess.ID {
		t.Fatalf("expected cloned follow-up session active with 2 messages, got ok=%v id=%q msgs=%d", ok, snap.ID, len(snap.Messages))
	}
}
