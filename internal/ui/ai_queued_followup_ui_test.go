package ui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
)

type runningFakeAIBackend struct {
	id          string
	started     chan struct{}
	release     chan struct{}
	interrupted atomic.Bool
}

func (b *runningFakeAIBackend) ID() string           { return b.id }
func (b *runningFakeAIBackend) Name() string         { return "FakeRunning" }
func (b *runningFakeAIBackend) Kind() ai.BackendKind { return ai.BackendOpenAICompat }
func (b *runningFakeAIBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{}
}
func (b *runningFakeAIBackend) RunTurn(ctx context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
	emit(ai.Event{Kind: ai.EventTextDelta, Text: "正在执行当前任务…"})
	select {
	case <-b.started:
	default:
		close(b.started)
	}
	select {
	case <-ctx.Done():
		b.interrupted.Store(true)
		emit(ai.Event{Kind: ai.EventDone, StopReason: "cancelled"})
		return ctx.Err()
	case <-b.release:
		emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
		return nil
	}
}

func TestAIChatPendingFollowUpAddEditRecallRemoveAndStopRestore(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.initAI()
	sessStore := ai.NewSessionStore(t.TempDir())
	app.ai.mgr = ai.NewManager(eng, sessStore, nil)
	bk := &runningFakeAIBackend{
		id:      "fake-running",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	defer close(bk.release)
	app.ai.mgr.RegisterBackend(bk)

	sess := ai.NewDraftSession(ws, bk.ID(), bk.Kind(), "test", ai.ModeAgent, ai.ApprovalReview)
	app.ai.mgr.PutSession(sess)
	app.ai.activeID = sess.ID
	app.ai.show = true

	if err := app.ai.mgr.SendPrompt(sess, bk.ID(), "先分析主流程", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	select {
	case <-bk.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for running turn to start")
	}

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()

	// 1. Add two follow-up messages while running via "加入对话" button without interrupting Turn 1.
	app.ai.input = "顺便把超时改成 30s"
	tt.Frame()
	if err := tt.Click("加入对话"); err != nil {
		t.Fatalf("click '加入对话' #1: %v", err)
	}
	app.ai.input = "别忘了补单测"
	app.ai.attachments = []ai.ContextAttachment{{Kind: "file", Label: "main.go", Path: "main.go"}}
	tt.Frame()
	if err := tt.Click("加入对话"); err != nil {
		t.Fatalf("click '加入对话' #2: %v", err)
	}
	tt.Frame()

	if bk.interrupted.Load() || !app.ai.mgr.IsRunning(sess.ID) {
		t.Fatalf("adding follow-ups must NOT interrupt the running turn")
	}
	if !tt.HasText("待加入对话 (2)") || !tt.HasText("顺便把超时改成 30s") || !tt.HasText("别忘了补单测") {
		t.Fatalf("expected both pending follow-ups rendered in strip; texts=%v", tt.Texts())
	}

	// 2. Click "撤回编辑" on the first pending item -> recalls it to composer.
	if err := tt.Click("撤回编辑"); err != nil {
		t.Fatalf("click '撤回编辑': %v", err)
	}
	tt.Frame()
	if app.ai.input != "顺便把超时改成 30s" {
		t.Fatalf("recalled input = %q, want %q", app.ai.input, "顺便把超时改成 30s")
	}
	if got := len(app.ai.mgr.QueuedPrompts(sess.ID)); got != 1 {
		t.Fatalf("remaining pending after recall = %d, want 1", got)
	}

	// 3. Re-add edited text, then remove the first remaining item via "移除待发消息".
	app.ai.input = "顺便把超时改成 45s"
	tt.Frame()
	if err := tt.Click("加入对话"); err != nil {
		t.Fatalf("re-add edited follow-up: %v", err)
	}
	tt.Frame()
	if err := tt.Click("移除待发消息"); err != nil {
		t.Fatalf("click '移除待发消息': %v", err)
	}
	tt.Frame()
	rem := app.ai.mgr.QueuedPrompts(sess.ID)
	if len(rem) != 1 || rem[0].Text != "顺便把超时改成 45s" {
		t.Fatalf("expected only '顺便把超时改成 45s' remaining, got %+v", rem)
	}

	// 4. Empty composer + Up arrow recalls the last pending message (Claude Code TUI behavior).
	if err := tt.Click("对话输入框"); err != nil {
		t.Fatalf("focus composer: %v", err)
	}
	tt.Key(0, ui.KeyUp)
	tt.Frame()
	if app.ai.input != "顺便把超时改成 45s" || len(app.ai.mgr.QueuedPrompts(sess.ID)) != 0 {
		t.Fatalf("Up arrow did not recall pending follow-up: input=%q queued=%v", app.ai.input, app.ai.mgr.QueuedPrompts(sess.ID))
	}

	// 5. Queue one more follow-up, then click Stop -> running turn stops AND pending text is preserved in composer!
	app.ai.input = "停止后也不能丢掉这条补充"
	tt.Frame()
	if err := tt.Click("加入对话"); err != nil {
		t.Fatalf("queue before stop: %v", err)
	}
	tt.Frame()
	if err := tt.Click("停止当前任务"); err != nil {
		t.Fatalf("click stop icon: %v", err)
	}
	tt.Frame()
	if !strings.Contains(app.ai.input, "停止后也不能丢掉这条补充") {
		t.Fatalf("Stop should preserve unconsumed pending follow-up in composer; got input=%q", app.ai.input)
	}
	// Wait for the cancelled turn's defer to finish persisting to sessStore before t.TempDir() cleanup.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !app.ai.mgr.IsRunning(sess.ID) {
			if loaded, err := sessStore.Load(ws, sess.ID); err == nil && len(loaded.Messages) == 2 && loaded.Messages[1].Done {
				if !bk.interrupted.Load() || len(app.ai.mgr.QueuedPrompts(sess.ID)) != 0 {
					t.Fatal("stop did not cancel the active turn and drain the queue")
				}
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("stopped turn did not finish persisting before test exit")
}

type liveSteeringFakeBackend struct {
	id        string
	started   chan struct{}
	drainNow  chan struct{}
	drained   chan struct{}
	injectNow chan struct{}
	release   chan struct{}
}

func (b *liveSteeringFakeBackend) ID() string           { return b.id }
func (b *liveSteeringFakeBackend) Name() string         { return "FakeLiveSteer" }
func (b *liveSteeringFakeBackend) Kind() ai.BackendKind { return ai.BackendClaudeCLI }
func (b *liveSteeringFakeBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{}
}
func (b *liveSteeringFakeBackend) RunTurn(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	emit(ai.Event{Kind: ai.EventTextDelta, Text: "正在运行工具…"})
	close(b.started)
	select {
	case <-ctx.Done():
		emit(ai.Event{Kind: ai.EventDone, StopReason: "cancelled"})
		return ctx.Err()
	case <-b.drainNow:
	}
	steered := req.DrainSteer()
	close(b.drained)
	select {
	case <-ctx.Done():
		emit(ai.Event{Kind: ai.EventDone, StopReason: "cancelled"})
		return ctx.Err()
	case <-b.injectNow:
	}
	text, atts := ai.MergeQueuedPrompts(steered)
	emit(ai.Event{Kind: ai.EventUserInjected, Text: text, Attachments: atts})
	emit(ai.Event{Kind: ai.EventTextDelta, Text: "已实时收到补充。"})
	<-b.release
	emit(ai.Event{Kind: ai.EventDone, StopReason: "end_turn"})
	return nil
}

func TestAIChatDeliveringSteerShowsInjectingStateThenJoinsTranscript(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.initAI()
	sessStore := ai.NewSessionStore(t.TempDir())
	app.ai.mgr = ai.NewManager(eng, sessStore, nil)
	bk := &liveSteeringFakeBackend{
		id:        "fake-live-steer",
		started:   make(chan struct{}),
		drainNow:  make(chan struct{}),
		drained:   make(chan struct{}),
		injectNow: make(chan struct{}),
		release:   make(chan struct{}),
	}
	app.ai.mgr.RegisterBackend(bk)

	sess := ai.NewDraftSession(ws, bk.ID(), bk.Kind(), "sonnet", ai.ModeAgent, ai.ApprovalReview)
	app.ai.mgr.PutSession(sess)
	app.ai.activeID = sess.ID
	app.ai.show = true

	if err := app.ai.mgr.SendPrompt(sess, bk.ID(), "先执行检查", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	<-bk.started

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()

	app.ai.input = "这两个一个是成功一个是失败"
	tt.Frame()
	if err := tt.Click("加入对话"); err != nil {
		t.Fatalf("click '加入对话': %v", err)
	}
	tt.Frame()
	if !tt.HasText("待加入对话 (1)") {
		t.Fatalf("expected pending strip before drain; texts=%v", tt.Texts())
	}

	// Backend drains steer into live stdin; UI should show delivering state instead of vanishing.
	close(bk.drainNow)
	<-bk.drained
	tt.Frame()
	if !tt.HasText("已送达本轮 (1)") || !tt.HasText("注入中") || !tt.HasText("这两个一个是成功一个是失败") {
		t.Fatalf("expected delivering steer strip while awaiting boundary ack; texts=%v", tt.Texts())
	}
	if err := tt.Click("撤回编辑"); err == nil {
		t.Fatal("delivering steer must not expose editable recall button")
	}

	// Backend emits EventUserInjected; strip clears and message lands in chat transcript.
	close(bk.injectNow)
	close(bk.release)
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !app.ai.mgr.IsRunning(sess.ID) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	tt.Frame()
	if tt.HasText("已送达本轮 (1)") || tt.HasText("待加入对话 (1)") {
		t.Fatalf("expected queued strip cleared after injection; texts=%v", tt.Texts())
	}
	if !tt.HasText("这两个一个是成功一个是失败") || !tt.HasText("已实时收到补充。") {
		t.Fatalf("expected injected user message and continuation reply rendered; texts=%v", tt.Texts())
	}
}
