package ai

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/config"
	"gode/internal/engine"
)

type closeTestBackend struct {
	id       string
	runCount atomic.Int32
	canceled atomic.Bool

	started chan struct{}
	release chan struct{}

	mu      sync.Mutex
	lastReq TurnRequest
	ignore  bool // when true, waits on release instead of ctx.Done()
}

func (b *closeTestBackend) ID() string        { return b.id }
func (b *closeTestBackend) Name() string      { return b.id }
func (b *closeTestBackend) Kind() BackendKind { return BackendOpenAICompat }
func (b *closeTestBackend) Capabilities() BackendCapabilities {
	return BackendCapabilities{}
}
func (b *closeTestBackend) RunTurn(ctx context.Context, req TurnRequest, emit func(Event)) error {
	n := b.runCount.Add(1)
	b.mu.Lock()
	b.lastReq = req
	b.mu.Unlock()

	if n == 1 && b.started != nil {
		close(b.started)
	}
	if b.ignore {
		if b.release != nil {
			<-b.release
		}
		emit(Event{Kind: EventTextDelta, Text: "finished"})
		emit(Event{Kind: EventDone})
		return nil
	}
	select {
	case <-ctx.Done():
		b.canceled.Store(true)
		return ctx.Err()
	case <-b.release:
		emit(Event{Kind: EventTextDelta, Text: "ok"})
		emit(Event{Kind: EventDone})
		return nil
	}
}

func TestManagerCloseCancelsActiveTurnAndPreventsQueuedPrompts(t *testing.T) {
	ws := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)

	backend := &closeTestBackend{
		id:      "fake",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	mgr.RegisterBackend(backend)

	sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, "fake", "first turn", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	select {
	case <-backend.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for turn 1 to start")
	}

	if !mgr.QueueFollowUp(sess.ID, "queued follow-up 1") {
		t.Fatal("QueueFollowUp 1 failed")
	}
	if !mgr.QueueFollowUp(sess.ID, "queued follow-up 2") {
		t.Fatal("QueueFollowUp 2 failed")
	}
	if got := mgr.QueuedPrompts(sess.ID); len(got) != 2 {
		t.Fatalf("expected 2 queued prompts, got %d", len(got))
	}

	mgr.Close()

	if !backend.canceled.Load() {
		t.Fatal("expected Manager.Close() to cancel the active turn context")
	}
	if got := backend.runCount.Load(); got != 1 {
		t.Fatalf("expected only 1 turn (queued prompts must not start after Close), got %d", got)
	}
	if mgr.IsRunning(sess.ID) {
		t.Fatal("session still reported running after Close()")
	}
	if got := mgr.QueuedPrompts(sess.ID); len(got) != 0 {
		t.Fatalf("expected queued prompts cleared after Close(), got %d", len(got))
	}

	if err := mgr.SendPrompt(sess, "fake", "after close", nil, false); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("SendPrompt after Close = %v; want ErrManagerClosed", err)
	}
	if err := mgr.SendPromptWait(context.Background(), sess, "fake", "after close wait", nil); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("SendPromptWait after Close = %v; want ErrManagerClosed", err)
	}
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "fake", "after close wt", nil, t.TempDir()); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("SendPromptInWorktreeWait after Close = %v; want ErrManagerClosed", err)
	}
	if mgr.QueueFollowUp(sess.ID, "after close queue") {
		t.Fatal("QueueFollowUp must return false after Close()")
	}
}

func TestManagerClosePreventsQueuedDispatchOnRaceWithTurnFinish(t *testing.T) {
	ws := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)

	backend := &closeTestBackend{
		id:      "fake",
		started: make(chan struct{}),
		release: make(chan struct{}),
		ignore:  true,
	}
	mgr.RegisterBackend(backend)

	sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, "fake", "turn 1", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	<-backend.started
	if !mgr.QueueFollowUp(sess.ID, "must not run") {
		t.Fatal("QueueFollowUp failed")
	}

	closeDone := make(chan struct{})
	go func() {
		mgr.Close()
		close(closeDone)
	}()
	// Release turn 1 so it returns nil right while Close() is shutting down.
	time.Sleep(15 * time.Millisecond)
	close(backend.release)

	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Manager.Close() timed out")
	}

	if got := backend.runCount.Load(); got != 1 {
		t.Fatalf("queued prompt started during/after Close(): runCount=%d", got)
	}
}

func TestManagerCloseUnblocksPendingApprovalAndQuestion(t *testing.T) {
	ws := t.TempDir()
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "model", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	apprErrCh := make(chan error, 1)
	qErrCh := make(chan error, 1)
	go func() {
		apprErrCh <- mgr.Broker().Request(context.Background(), PendingApproval{
			SessionID: sess.ID,
			ToolName:  "go_test_run",
			Category:  "test",
			Verb:      "Run tests",
			Target:    "./...",
		})
	}()
	go func() {
		_, err := mgr.Broker().RequestQuestion(context.Background(), PendingQuestion{
			SessionID: sess.ID,
			Question:  "Proceed?",
		})
		qErrCh <- err
	}()

	deadline := time.Now().Add(3 * time.Second)
	for (len(mgr.AllPendingApprovals()) == 0 || len(mgr.AllPendingQuestions()) == 0) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(mgr.AllPendingApprovals()) != 1 || len(mgr.AllPendingQuestions()) != 1 {
		t.Fatalf("expected 1 approval and 1 question pending, got %d / %d", len(mgr.AllPendingApprovals()), len(mgr.AllPendingQuestions()))
	}

	mgr.Close()

	select {
	case err := <-apprErrCh:
		if err == nil {
			t.Fatal("expected pending approval to unblock with error on Close()")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending approval remained blocked after Close()")
	}
	select {
	case err := <-qErrCh:
		if err == nil {
			t.Fatal("expected pending question to unblock with error on Close()")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending question remained blocked after Close()")
	}
	if len(mgr.AllPendingApprovals()) != 0 || len(mgr.AllPendingQuestions()) != 0 {
		t.Fatalf("expected broker queues empty after Close()")
	}
}

func TestCancelAndTakeQueuedReturnsOnlyUserPrompts(t *testing.T) {
	ws := t.TempDir()
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	backend := &closeTestBackend{
		id:      "fake",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	mgr.RegisterBackend(backend)

	sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, "fake", "active", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	<-backend.started
	mgr.QueueFollowUp(sess.ID, "u1", ContextAttachment{Kind: "file", Path: "a.go"})
	mgr.QueueFollowUp(sess.ID, "u2")

	taken := mgr.CancelAndTakeQueued(sess.ID)
	if len(taken) != 2 || taken[0].Text != "u1" || taken[1].Text != "u2" || len(taken[0].Attachments) != 1 {
		t.Fatalf("unexpected taken queued prompts: %+v", taken)
	}
	if len(mgr.QueuedPrompts(sess.ID)) != 0 {
		t.Fatal("expected queue to be empty after CancelAndTakeQueued")
	}
}

func TestSendPromptInWorktreeWaitEditsIsolatedWorktreeNotMainWorkspace(t *testing.T) {
	mainDir := t.TempDir()
	worktreeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mainDir, "app.txt"), []byte("main-original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeDir, "app.txt"), []byte("worktree-original\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if n == 1 {
			var payload struct {
				Messages []struct {
					Role    string
					Content any
				}
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				return nil, err
			}
			if strings.Contains(fmt.Sprint(payload.Messages), mainDir) {
				return nil, fmt.Errorf("main workspace root leaked into isolated worktree request")
			}
			return sseResponse(
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"call_edit","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"worktree-original\",\"new_text\":\"worktree-updated\",\"save\":false}"}},{"index":1,"type":"function","id":"call_create","function":{"name":"workspace_create_file","arguments":"{\"path\":\"created.txt\",\"content\":\"in-worktree\"}"}}]},"finish_reason":"tool_calls"}]}`,
			), nil
		}
		return sseResponse(`{"choices":[{"delta":{"content":"done in worktree"},"finish_reason":"stop"}]}`), nil
	})}

	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-wt", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr.Broker(),
		HTTPClient: client,
	})

	sess := NewDraftSession(mainDir, "openai-wt", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-wt", "update app.txt", nil, worktreeDir); err != nil {
		t.Fatalf("SendPromptInWorktreeWait: %v", err)
	}

	gotWT, err := os.ReadFile(filepath.Join(worktreeDir, "app.txt"))
	if err != nil || string(gotWT) != "worktree-updated\n" {
		t.Fatalf("worktree app.txt = %q (%v); want %q", gotWT, err, "worktree-updated\n")
	}
	gotCreated, err := os.ReadFile(filepath.Join(worktreeDir, "created.txt"))
	if err != nil || string(gotCreated) != "in-worktree" {
		t.Fatalf("worktree created.txt = %q (%v); want %q", gotCreated, err, "in-worktree")
	}

	gotMain, err := os.ReadFile(filepath.Join(mainDir, "app.txt"))
	if err != nil || string(gotMain) != "main-original\n" {
		t.Fatalf("main workspace app.txt was mutated: %q (%v)", gotMain, err)
	}
	if _, err := os.Stat(filepath.Join(mainDir, "created.txt")); !os.IsNotExist(err) {
		t.Fatalf("created.txt leaked into main workspace: %v", err)
	}
}

func TestSendPromptInWorktreeWaitRespectsReadOnlyAndApprovalBroker(t *testing.T) {
	mainDir := t.TempDir()
	worktreeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mainDir, "app.txt"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeDir, "app.txt"), []byte("initial\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	makeBackend := func(id string) *OpenAICompatBackend {
		var calls atomic.Int32
		return &OpenAICompatBackend{
			Preset:  config.AIProviderPreset{ID: id, BaseURL: "http://example.invalid", Model: "test"},
			Service: hostEng,
			Broker:  mgr.Broker(),
			HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"call_edit","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"initial\",\"new_text\":\"changed\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})},
		}
	}

	// 1. Read-only policy denies writes inside worktree.
	mgr.RegisterBackend(makeBackend("ro"))
	roSess := NewDraftSession(mainDir, "ro", BackendOpenAICompat, "test", ModeAgent, ApprovalReadOnly)
	mgr.PutSession(roSess)
	if err := mgr.SendPromptInWorktreeWait(context.Background(), roSess, "ro", "try edit", nil, worktreeDir); err != nil {
		t.Fatalf("read-only turn failed unexpectedly: %v", err)
	}
	if raw, _ := os.ReadFile(filepath.Join(worktreeDir, "app.txt")); string(raw) != "initial\n" {
		t.Fatalf("read-only policy allowed worktree write: %q", raw)
	}

	// 2. ApprovalReview policy routes worktree writes through Manager.Broker().
	mgr.RegisterBackend(makeBackend("review"))
	revSess := NewDraftSession(mainDir, "review", BackendOpenAICompat, "test", ModeAgent, ApprovalReview)
	mgr.PutSession(revSess)

	done := make(chan error, 1)
	go func() {
		done <- mgr.SendPromptInWorktreeWait(context.Background(), revSess, "review", "edit with approval", nil, worktreeDir)
	}()

	var pending *PendingApproval
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if pending = mgr.PendingApproval(revSess.ID); pending != nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if pending == nil || pending.ToolName != "editor_edit" {
		t.Fatalf("expected interactive approval card for editor_edit, got %+v", pending)
	}
	if !mgr.ResolveApprovalRequest(pending, DecisionAllowOnce) {
		t.Fatal("ResolveApprovalRequest failed")
	}
	if err := <-done; err != nil {
		t.Fatalf("approval-gated worktree turn failed: %v", err)
	}
	if raw, _ := os.ReadFile(filepath.Join(worktreeDir, "app.txt")); string(raw) != "changed\n" {
		t.Fatalf("approved worktree edit did not persist: %q", raw)
	}
	if raw, _ := os.ReadFile(filepath.Join(mainDir, "app.txt")); string(raw) != "main\n" {
		t.Fatalf("main workspace mutated: %q", raw)
	}
}

func TestSendPromptInWorktreeWaitFallbackAndMissingWorkdir(t *testing.T) {
	mainDir := t.TempDir()
	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	fb := &followUpFakeBackend{id: "fake", kind: BackendOpenAICompat}
	mgr.RegisterBackend(fb)

	sess := NewDraftSession(mainDir, "fake", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	// Empty workdir falls back to SendPromptWait.
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "fake", "empty workdir", nil, ""); err != nil {
		t.Fatalf("empty workdir fallback failed: %v", err)
	}
	// Matching host root falls back to SendPromptWait.
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "fake", "same workdir", nil, mainDir); err != nil {
		t.Fatalf("same workdir fallback failed: %v", err)
	}
	if fb.runCount != 2 {
		t.Fatalf("expected 2 fallback runs, got %d", fb.runCount)
	}

	// Non-existent workdir must fail closed and never execute against main workspace.
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "fake", "missing", nil, missing); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("expected ErrWorktreeUnavailable for missing worktree directory, got %v", err)
	}
	if fb.runCount != 2 {
		t.Fatalf("missing workdir must not invoke backend; runCount=%d", fb.runCount)
	}
}

func TestWorktreeSessionFollowUpStaysIsolated(t *testing.T) {
	mainDir := t.TempDir()
	worktreeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mainDir, "app.txt"), []byte("main-original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeDir, "app.txt"), []byte("wt-v0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(hostEng, store, nil)
	defer mgr.Close()

	var step atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := step.Add(1)
		switch n {
		case 1:
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"wt-v0\",\"new_text\":\"wt-v1\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		case 2:
			return sseResponse(`{"choices":[{"delta":{"content":"turn 1 done"},"finish_reason":"stop"}]}`), nil
		case 3:
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c2","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"wt-v1\",\"new_text\":\"wt-v2\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		case 4:
			return sseResponse(`{"choices":[{"delta":{"content":"turn 2 done"},"finish_reason":"stop"}]}`), nil
		case 5:
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c3","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"wt-v2\",\"new_text\":\"wt-v3\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		default:
			return sseResponse(`{"choices":[{"delta":{"content":"turn 3 done"},"finish_reason":"stop"}]}`), nil
		}
	})}

	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-wt-follow", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr.Broker(),
		HTTPClient: client,
	})

	sess := NewDraftSession(mainDir, "openai-wt-follow", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	// Turn 1: explicit worktree turn binds the session persistently to worktreeDir.
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-wt-follow", "turn 1", nil, worktreeDir); err != nil {
		t.Fatalf("turn 1 SendPromptInWorktreeWait: %v", err)
	}
	if sess.BoundWorkdir != filepath.Clean(worktreeDir) {
		t.Fatalf("expected BoundWorkdir=%q after turn 1, got %q", filepath.Clean(worktreeDir), sess.BoundWorkdir)
	}
	reloaded, err := store.Load(mainDir, sess.ID)
	if err != nil || reloaded.BoundWorkdir != filepath.Clean(worktreeDir) {
		t.Fatalf("reloaded BoundWorkdir = %q (%v); want %q", reloaded.BoundWorkdir, err, filepath.Clean(worktreeDir))
	}

	// Turn 2: regular SendPromptWait MUST stay isolated inside worktreeDir.
	if err := mgr.SendPromptWait(context.Background(), sess, "openai-wt-follow", "turn 2", nil); err != nil {
		t.Fatalf("turn 2 SendPromptWait: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(worktreeDir, "app.txt")); string(got) != "wt-v2\n" {
		t.Fatalf("turn 2 worktree app.txt = %q; want %q", got, "wt-v2\n")
	}

	// Turn 3: async UI SendPrompt MUST ALSO stay isolated inside worktreeDir.
	if err := mgr.SendPrompt(sess, "openai-wt-follow", "turn 3", nil, false); err != nil {
		t.Fatalf("turn 3 SendPrompt: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for mgr.IsRunning(sess.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if mgr.IsRunning(sess.ID) {
		t.Fatal("turn 3 SendPrompt did not finish")
	}
	if got, _ := os.ReadFile(filepath.Join(worktreeDir, "app.txt")); string(got) != "wt-v3\n" {
		t.Fatalf("turn 3 worktree app.txt = %q; want %q", got, "wt-v3\n")
	}
	if gotMain, _ := os.ReadFile(filepath.Join(mainDir, "app.txt")); string(gotMain) != "main-original\n" {
		t.Fatalf("main workspace app.txt was mutated: %q", gotMain)
	}
}

func TestSecondaryRootSessionStaysBoundToSecondaryRoot(t *testing.T) {
	primaryDir := t.TempDir()
	secondaryDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(primaryDir, "app.txt"), []byte("primary-original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondaryDir, "app.txt"), []byte("secondary-original\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hostEng, err := engine.New(primaryDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)
	if _, _, err := hostEng.AddWorkspaceRoot(secondaryDir); err != nil {
		t.Fatalf("AddWorkspaceRoot: %v", err)
	}

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"sec_edit","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"secondary-original\",\"new_text\":\"secondary-updated\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		}
		return sseResponse(`{"choices":[{"delta":{"content":"secondary done"},"finish_reason":"stop"}]}`), nil
	})}

	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-sec", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr.Broker(),
		HTTPClient: client,
	})

	// Live session created for secondaryDir (no explicit workdir passed).
	sess := NewDraftSession(secondaryDir, "openai-sec", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	if err := mgr.SendPromptWait(context.Background(), sess, "openai-sec", "update secondary app.txt", nil); err != nil {
		t.Fatalf("SendPromptWait on secondary root: %v", err)
	}
	if gotSec, _ := os.ReadFile(filepath.Join(secondaryDir, "app.txt")); string(gotSec) != "secondary-updated\n" {
		t.Fatalf("secondary app.txt = %q; want %q", gotSec, "secondary-updated\n")
	}
	if gotPrim, _ := os.ReadFile(filepath.Join(primaryDir, "app.txt")); string(gotPrim) != "primary-original\n" {
		t.Fatalf("primary app.txt was mutated by secondary-root session: %q", gotPrim)
	}
}

func TestMissingWorkdirRefusesSendPrompt(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mainDir, "app.txt"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return sseResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
	})}
	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-missing", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr.Broker(),
		HTTPClient: client,
	})

	sess := NewDraftSession(mainDir, "openai-missing", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-missing", "turn 1", nil, wtDir); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 backend call on turn 1, got %d", calls.Load())
	}

	// Delete the bound worktree before turn 2: BOTH SendPrompt and SendPromptWait MUST fail closed.
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SendPrompt(sess, "openai-missing", "turn 2 async", nil, false); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPrompt on deleted BoundWorkdir = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptWait(context.Background(), sess, "openai-missing", "turn 2 wait", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait on deleted BoundWorkdir = %v; want ErrWorktreeUnavailable", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("deleted BoundWorkdir must not invoke backend; calls=%d", calls.Load())
	}

	// Regular WorkspaceRoot that no longer exists must also return ErrWorktreeUnavailable.
	goneWS := t.TempDir()
	wsSess := NewDraftSession(goneWS, "openai-missing", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	mgr.PutSession(wsSess)
	if err := os.RemoveAll(goneWS); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SendPrompt(wsSess, "openai-missing", "missing ws async", nil, false); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPrompt on deleted WorkspaceRoot = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptWait(context.Background(), wsSess, "openai-missing", "missing ws wait", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait on deleted WorkspaceRoot = %v; want ErrWorktreeUnavailable", err)
	}
}

func TestIsolatedWorktreeTurnIsNotMarkedScheduled(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := t.TempDir()
	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			emit(Event{Kind: EventTextDelta, Text: "done"})
			emit(Event{Kind: EventDone})
			return nil
		}
	}}
	mgr.RegisterBackend(backend)

	sess := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	done := make(chan error, 1)
	go func() {
		done <- mgr.SendPromptInWorktreeWait(context.Background(), sess, backend.ID(), "work in wt", nil, wtDir)
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for worktree turn to start")
	}

	if !mgr.IsRunning(sess.ID) {
		t.Fatal("expected IsRunning(sess.ID) == true")
	}
	if mgr.IsRunningTask(sess.ID) {
		t.Fatal("interactive SendPromptInWorktreeWait must NOT be marked as a scheduled task (IsRunningTask == true)")
	}
	mgr.mu.RLock()
	rt := mgr.sessions[sess.ID]
	isSched := rt != nil && rt.scheduled
	isIso := rt != nil && rt.isolated
	mgr.mu.RUnlock()
	if isSched {
		t.Fatal("expected rt.scheduled == false for SendPromptInWorktreeWait")
	}
	if !isIso {
		t.Fatal("expected rt.isolated == true for SendPromptInWorktreeWait")
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("SendPromptInWorktreeWait: %v", err)
	}
}

func TestConcurrentReadOnlyChildRunsWhileParentBusy(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := t.TempDir()
	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	parentStarted := make(chan struct{})
	releaseParent := make(chan struct{})
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		if req.Prompt == "parent-work" {
			close(parentStarted)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-releaseParent:
			}
		}
		emit(Event{Kind: EventTextDelta, Text: "ok:" + req.Prompt})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(backend)

	parent := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	mgr.PutSession(parent)
	if err := mgr.SendPrompt(parent, backend.ID(), "parent-work", nil, false); err != nil {
		t.Fatalf("start parent: %v", err)
	}
	select {
	case <-parentStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("parent turn did not start")
	}

	// 1. Read-only delegated child sessions on the SAME repo MUST run concurrently while parent is busy.
	for _, tc := range []struct {
		name     string
		mode     AgentMode
		approval ApprovalPolicy
	}{
		{name: "ApprovalReadOnly", mode: ModeAgent, approval: ApprovalReadOnly},
		{name: "ModeAsk", mode: ModeAsk, approval: ApprovalReview},
		{name: "ModePlan", mode: ModePlan, approval: ApprovalReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", tc.mode, tc.approval)
			mgr.PutSession(child)
			if err := mgr.SendPromptWait(context.Background(), child, backend.ID(), "child-"+tc.name, nil); err != nil {
				t.Fatalf("read-only child (%s) blocked while parent running: %v", tc.name, err)
			}
			snap, ok := mgr.SessionSnapshot(child.ID)
			if !ok || len(snap.Messages) != 2 || snap.Messages[1].PlainText() != "ok:child-"+tc.name {
				t.Fatalf("unexpected child transcript: %+v", snap.Messages)
			}
		})
	}

	// 2. Writable child targeting a DISTINCT worktree MUST also run concurrently while parent is busy.
	wtChild := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	mgr.PutSession(wtChild)
	if err := mgr.SendPromptInWorktreeWait(context.Background(), wtChild, backend.ID(), "child-wt", nil, wtDir); err != nil {
		t.Fatalf("writable child in distinct worktree blocked while parent running: %v", err)
	}

	// 3. Second blocking writable session on the SAME repo MUST remain mutually exclusive.
	secondWriter := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	mgr.PutSession(secondWriter)
	if err := mgr.SendPromptWait(context.Background(), secondWriter, backend.ID(), "second-writer-wait", nil); !errors.Is(err, errScheduledBusy) {
		t.Fatalf("second writable SendPromptWait on same repo = %v; want errScheduledBusy", err)
	}

	// 4. Parent is still running uninterrupted; releasing parent lets it finish cleanly.
	if !mgr.IsRunning(parent.ID) {
		t.Fatal("parent should still be running before release")
	}
	close(releaseParent)
	deadline := time.Now().Add(3 * time.Second)
	for mgr.IsRunning(parent.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if mgr.IsRunning(parent.ID) {
		t.Fatal("parent did not finish after release")
	}
	// Now that parent finished, secondWriter on mainDir succeeds.
	if err := mgr.SendPromptWait(context.Background(), secondWriter, backend.ID(), "second-writer-after", nil); err != nil {
		t.Fatalf("second writer failed after parent finished: %v", err)
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmdArgs := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", cmdArgs...)
	cmd.Env = append(gitCleanEnv(),
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test Author",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTestGitRepoWithWorktree(t *testing.T) (repoDir, wtDir string) {
	t.Helper()
	base := t.TempDir()
	repoDir = filepath.Join(base, "repo")
	wtDir = filepath.Join(base, "wt-feature")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "init")
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("main-original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "add", "app.txt")
	runTestGit(t, repoDir, "commit", "-m", "initial commit")
	runTestGit(t, repoDir, "worktree", "add", "-b", "feature-wt", wtDir, "HEAD")
	return repoDir, wtDir
}

func TestMovedWorktreeReplacedByPlainDirRefusesFollowUp(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)
	movedDir := filepath.Join(filepath.Dir(wtDir), "wt-moved")

	hostEng, err := engine.New(repoDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(hostEng, store, nil)
	defer mgr.Close()

	var step atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := step.Add(1)
		switch n {
		case 1:
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"main-original\",\"new_text\":\"wt-turn-1\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		default:
			return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
		}
	})}
	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-git-wt", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr.Broker(),
		HTTPClient: client,
	})

	sess := NewDraftSession(repoDir, "openai-git-wt", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	// Turn 1: real linked git worktree succeeds and persists authoritative gitdir identity.
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-git-wt", "turn 1", nil, wtDir); err != nil {
		t.Fatalf("turn 1 in real git worktree failed: %v", err)
	}
	if !sess.BoundIsWorktree || sess.BoundWorktreeGitDir == "" {
		t.Fatalf("expected BoundIsWorktree=true and non-empty BoundWorktreeGitDir after turn 1, got isWT=%v gitDir=%q",
			sess.BoundIsWorktree, sess.BoundWorktreeGitDir)
	}
	if gotWT, _ := os.ReadFile(filepath.Join(wtDir, "app.txt")); string(gotWT) != "wt-turn-1\n" {
		t.Fatalf("worktree app.txt = %q; want wt-turn-1", gotWT)
	}
	reloaded, err := store.Load(repoDir, sess.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if !reloaded.BoundIsWorktree || reloaded.BoundWorktreeGitDir != sess.BoundWorktreeGitDir {
		t.Fatalf("persisted worktree identity mismatch: got isWT=%v gitDir=%q; want %q",
			reloaded.BoundIsWorktree, reloaded.BoundWorktreeGitDir, sess.BoundWorktreeGitDir)
	}
	if gotGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, sess.BoundWorktreeGitDir); err != nil || gotGitDir != sess.BoundWorktreeGitDir {
		t.Fatalf("VerifyWorktreeIdentity on live worktree = (%q, %v); want (%q, nil)", gotGitDir, err, sess.BoundWorktreeGitDir)
	}

	// Move the real worktree away and create an impostor plain directory at the old path.
	runTestGit(t, repoDir, "worktree", "move", wtDir, movedDir)
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	impostorContent := "impostor-do-not-touch\n"
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte(impostorContent), 0o600); err != nil {
		t.Fatal(err)
	}

	callsBefore := step.Load()
	if _, err := VerifyWorktreeIdentity(wtDir, repoDir, sess.BoundWorktreeGitDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("VerifyWorktreeIdentity on plain impostor dir = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPrompt(sess, "openai-git-wt", "follow-up async", nil, false); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPrompt on moved+impostor worktree = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptWait(context.Background(), sess, "openai-git-wt", "follow-up wait", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait on moved+impostor worktree = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-git-wt", "follow-up explicit", nil, wtDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptInWorktreeWait on moved+impostor worktree = %v; want ErrWorktreeUnavailable", err)
	}

	// Reloaded session in a fresh Manager must ALSO refuse the impostor directory.
	mgr2 := NewManager(hostEng, store, nil)
	defer mgr2.Close()
	mgr2.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-git-wt", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr2.Broker(),
		HTTPClient: client,
	})
	mgr2.PutSession(reloaded)
	if err := mgr2.SendPromptWait(context.Background(), reloaded, "openai-git-wt", "reloaded follow-up", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("reloaded SendPromptWait on moved+impostor worktree = %v; want ErrWorktreeUnavailable", err)
	}

	// Even a legacy session without BoundIsWorktree set (only BoundWorkdir + real git BoundRepoRoot)
	// must reject a plain impostor directory.
	legacySess := NewDraftSession(wtDir, "openai-git-wt", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	legacySess.BoundWorkdir = wtDir
	legacySess.BoundRepoRoot = repoDir
	mgr.PutSession(legacySess)
	if err := mgr.SendPromptWait(context.Background(), legacySess, "openai-git-wt", "legacy follow-up", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("legacy worktree session on impostor dir = %v; want ErrWorktreeUnavailable", err)
	}

	// Forging a `.git` file copied from the moved worktree must ALSO fail because
	// `<gitDir>/gitdir` points to movedDir, not wtDir.
	movedDotGit, err := os.ReadFile(filepath.Join(movedDir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), movedDotGit, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWorktreeIdentity(wtDir, repoDir, sess.BoundWorktreeGitDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("VerifyWorktreeIdentity on forged .git pointer = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptWait(context.Background(), sess, "openai-git-wt", "forged .git", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait on forged .git pointer = %v; want ErrWorktreeUnavailable", err)
	}
	_ = os.Remove(filepath.Join(wtDir, ".git"))

	// Replacing wtDir with a brand-new linked worktree of the same repo must STILL fail
	// because BoundWorktreeGitDir identifies the original worktree.
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "worktree", "add", "-b", "impostor-wt", wtDir, "HEAD")
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte(impostorContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWorktreeIdentity(wtDir, repoDir, sess.BoundWorktreeGitDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("VerifyWorktreeIdentity on swapped worktree = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptWait(context.Background(), sess, "openai-git-wt", "swapped worktree", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait on swapped worktree = %v; want ErrWorktreeUnavailable", err)
	}

	if step.Load() != callsBefore {
		t.Fatalf("impostor worktree invoked backend: before=%d after=%d", callsBefore, step.Load())
	}
	if gotImpostor, _ := os.ReadFile(filepath.Join(wtDir, "app.txt")); string(gotImpostor) != impostorContent {
		t.Fatalf("impostor file was modified: %q", gotImpostor)
	}
	if gotMoved, _ := os.ReadFile(filepath.Join(movedDir, "app.txt")); string(gotMoved) != "wt-turn-1\n" {
		t.Fatalf("moved worktree file was unexpectedly modified: %q", gotMoved)
	}
	if gotMain, _ := os.ReadFile(filepath.Join(repoDir, "app.txt")); string(gotMain) != "main-original\n" {
		t.Fatalf("main repo file was mutated: %q", gotMain)
	}
}

func TestForceReadOnlySessionCannotBeEscalatedByMutableMode(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mainDir, "app.txt"), []byte("main-readonly\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte("wt-readonly\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(hostEng, store, nil)
	defer mgr.Close()

	// 1. Live session with ForceReadOnly cannot be escalated via UpdateSession OR raw field mutation.
	var captureMu sync.Mutex
	var capturedReqs []TurnRequest
	captureBackend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		captureMu.Lock()
		capturedReqs = append(capturedReqs, req)
		captureMu.Unlock()
		emit(Event{Kind: EventTextDelta, Text: "ok"})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(captureBackend)

	roLive := NewDraftSession(mainDir, captureBackend.ID(), captureBackend.Kind(), "", ModeAsk, ApprovalReadOnly)
	roLive.ForceReadOnly = true
	mgr.PutSession(roLive)

	// Attempting to escalate via UpdateSession must keep ForceReadOnly=true and clamp mode/approval.
	mgr.UpdateSession(roLive.ID, func(s *Session) {
		s.ForceReadOnly = false
		s.Mode = ModeAgent
		s.Approval = ApprovalBypass
	})
	if !roLive.ForceReadOnly || roLive.Mode != ModeAsk || roLive.Approval != ApprovalReadOnly {
		t.Fatalf("UpdateSession allowed read-only escalation: forceRO=%v mode=%s approval=%s",
			roLive.ForceReadOnly, roLive.Mode, roLive.Approval)
	}

	// Even raw in-memory mutation (simulating UI settings dropdown mutating session fields directly)
	// must be overridden by controller before dispatching TurnRequest.
	roLive.Mode = ModeAgent
	roLive.Approval = ApprovalReview
	if !mgr.CommandApprovalPaused(roLive.ID) {
		t.Fatal("CommandApprovalPaused returned false for ForceReadOnly session after raw ModeAgent mutation")
	}
	if err := mgr.SendPromptWait(context.Background(), roLive, captureBackend.ID(), "live mutated agent", nil); err != nil {
		t.Fatalf("live ForceReadOnly turn failed: %v", err)
	}

	// ModePlan is preserved as read-only (with ApprovalReadOnly forced).
	roLive.Mode = ModePlan
	roLive.Approval = ApprovalAuto
	if err := mgr.SendPromptWait(context.Background(), roLive, captureBackend.ID(), "live mutated plan", nil); err != nil {
		t.Fatalf("live ForceReadOnly plan turn failed: %v", err)
	}

	captureMu.Lock()
	if len(capturedReqs) != 2 {
		captureMu.Unlock()
		t.Fatalf("expected 2 captured requests, got %d", len(capturedReqs))
	}
	req0, req1 := capturedReqs[0], capturedReqs[1]
	captureMu.Unlock()
	if req0.Mode != ModeAsk || req0.Approval != ApprovalReadOnly {
		t.Fatalf("req0 escalated: mode=%s approval=%s; want ModeAsk/ApprovalReadOnly", req0.Mode, req0.Approval)
	}
	if req1.Mode != ModePlan || req1.Approval != ApprovalReadOnly {
		t.Fatalf("req1 escalated: mode=%s approval=%s; want ModePlan/ApprovalReadOnly", req1.Mode, req1.Approval)
	}

	// Verify ForceReadOnly persists on disk.
	reloaded, err := store.Load(mainDir, roLive.ID)
	if err != nil || !reloaded.ForceReadOnly {
		t.Fatalf("ForceReadOnly did not persist: loaded=%v err=%v", reloaded != nil && reloaded.ForceReadOnly, err)
	}

	// 2. Direct OpenAI tool execution against BOTH Live workspace and isolated worktree
	// must refuse editor_edit even after raw ModeAgent/ApprovalAuto mutation.
	makeEditAttemptBackend := func(id string) *OpenAICompatBackend {
		var calls atomic.Int32
		return &OpenAICompatBackend{
			Preset:  config.AIProviderPreset{ID: id, BaseURL: "http://example.invalid", Model: "test"},
			Service: hostEng,
			Broker:  mgr.Broker(),
			HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"edit1","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"readonly\",\"new_text\":\"HACKED\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return sseResponse(`{"choices":[{"delta":{"content":"blocked"},"finish_reason":"stop"}]}`), nil
			})},
		}
	}

	mgr.RegisterBackend(makeEditAttemptBackend("openai-ro-live"))
	liveEditSess := NewDraftSession(mainDir, "openai-ro-live", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	liveEditSess.ForceReadOnly = true
	mgr.PutSession(liveEditSess)
	if err := mgr.SendPromptWait(context.Background(), liveEditSess, "openai-ro-live", "try live edit", nil); err != nil {
		t.Fatalf("live edit attempt turn failed: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(mainDir, "app.txt")); string(got) != "main-readonly\n" {
		t.Fatalf("ForceReadOnly live session mutated file: %q", got)
	}

	mgr.RegisterBackend(makeEditAttemptBackend("openai-ro-wt"))
	wtEditSess := NewDraftSession(mainDir, "openai-ro-wt", BackendOpenAICompat, "test", ModeAgent, ApprovalBypass)
	wtEditSess.ForceReadOnly = true
	mgr.PutSession(wtEditSess)
	if err := mgr.SendPromptInWorktreeWait(context.Background(), wtEditSess, "openai-ro-wt", "try wt edit", nil, wtDir); err != nil {
		t.Fatalf("worktree edit attempt turn failed: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(wtDir, "app.txt")); string(got) != "wt-readonly\n" {
		t.Fatalf("ForceReadOnly worktree session mutated file: %q", got)
	}
}

func TestSendPromptWaitCancelWaitsForBackendCleanup(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := t.TempDir()
	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	for _, tc := range []struct {
		name     string
		worktree bool
	}{
		{name: "SendPromptWait", worktree: false},
		{name: "SendPromptInWorktreeWait", worktree: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			var cleanedUp atomic.Bool
			var runs atomic.Int32
			backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
				if runs.Add(1) == 1 {
					close(started)
					<-ctx.Done()
					// Simulate cooperative backend taking 80ms to tear down after cancellation.
					time.Sleep(80 * time.Millisecond)
					cleanedUp.Store(true)
					return ctx.Err()
				}
				emit(Event{Kind: EventTextDelta, Text: "second-ok"})
				emit(Event{Kind: EventDone})
				return nil
			}}
			mgr.RegisterBackend(backend)

			sess := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
			mgr.PutSession(sess)

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				if tc.worktree {
					done <- mgr.SendPromptInWorktreeWait(ctx, sess, backend.ID(), "turn-1", nil, wtDir)
				} else {
					done <- mgr.SendPromptWait(ctx, sess, backend.ID(), "turn-1", nil)
				}
			}()

			select {
			case <-started:
			case err := <-done:
				t.Fatalf("backend turn exited before starting: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("backend turn did not start")
			}

			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected context.Canceled, got %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("wait did not return after cancel")
			}

			if !cleanedUp.Load() {
				t.Fatal("wait returned BEFORE backend finished 80ms cleanup")
			}
			if mgr.IsRunning(sess.ID) {
				t.Fatal("session still reported IsRunning=true after canceled wait returned")
			}

			// Immediate subsequent turn must succeed without errScheduledBusy.
			if tc.worktree {
				if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, backend.ID(), "turn-2", nil, wtDir); err != nil {
					t.Fatalf("subsequent SendPromptInWorktreeWait failed: %v", err)
				}
			} else {
				if err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "turn-2", nil); err != nil {
					t.Fatalf("subsequent SendPromptWait failed: %v", err)
				}
			}
		})
	}
}

func TestBlockingTurnDrainsQueuedFollowUpBeforeReturning(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := t.TempDir()
	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(hostEng, store, nil)
	defer mgr.Close()

	for _, tc := range []struct {
		name     string
		worktree bool
	}{
		{name: "SendPromptWait", worktree: false},
		{name: "SendPromptInWorktreeWait", worktree: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn1Started := make(chan struct{})
			releaseTurn1 := make(chan struct{})
			var waitReturned atomic.Bool
			var sawWaitReturnedDuringFollowUp atomic.Bool
			var sawNotRunningDuringFollowUp atomic.Bool

			var promptsMu sync.Mutex
			var seenPrompts []string

			sess := NewDraftSession(mainDir, "sched-backend", BackendOpenAICompat, "", ModeAgent, ApprovalAuto)
			backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
				promptsMu.Lock()
				seenPrompts = append(seenPrompts, req.Prompt)
				n := len(seenPrompts)
				promptsMu.Unlock()

				if n == 1 {
					close(turn1Started)
					select {
					case <-releaseTurn1:
					case <-ctx.Done():
						return ctx.Err()
					}
				} else {
					if waitReturned.Load() {
						sawWaitReturnedDuringFollowUp.Store(true)
					}
					if !mgr.IsRunning(sess.ID) {
						sawNotRunningDuringFollowUp.Store(true)
					}
					time.Sleep(30 * time.Millisecond)
				}
				emit(Event{Kind: EventTextDelta, Text: "reply:" + req.Prompt})
				emit(Event{Kind: EventDone})
				return nil
			}}
			mgr.RegisterBackend(backend)
			sess.BackendID = backend.ID()
			mgr.PutSession(sess)

			done := make(chan error, 1)
			go func() {
				var err error
				if tc.worktree {
					err = mgr.SendPromptInWorktreeWait(context.Background(), sess, backend.ID(), "turn-1", nil, wtDir)
				} else {
					err = mgr.SendPromptWait(context.Background(), sess, backend.ID(), "turn-1", nil)
				}
				waitReturned.Store(true)
				done <- err
			}()

			select {
			case <-turn1Started:
			case <-time.After(3 * time.Second):
				t.Fatal("turn 1 did not start")
			}

			// Queue follow-ups via BOTH QueueFollowUp and SendPrompt while blocking turn is running.
			if !mgr.QueueFollowUp(sess.ID, "queued-a") {
				t.Fatal("QueueFollowUp returned false during active blocking turn")
			}
			if err := mgr.SendPrompt(sess, backend.ID(), "queued-b", nil, false); err != nil {
				t.Fatalf("SendPrompt enqueue during blocking turn failed: %v", err)
			}
			close(releaseTurn1)

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("blocking turn returned error: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("blocking turn timed out draining queued follow-ups")
			}

			if sawWaitReturnedDuringFollowUp.Load() {
				t.Fatal("blocking wait returned BEFORE queued follow-up completed")
			}
			if sawNotRunningDuringFollowUp.Load() {
				t.Fatal("IsRunning dropped to false before queued follow-up completed")
			}
			if mgr.IsRunning(sess.ID) {
				t.Fatal("session still running after blocking wait returned")
			}
			if q := mgr.QueuedPrompts(sess.ID); len(q) != 0 {
				t.Fatalf("queued prompts not empty after return: %+v", q)
			}

			promptsMu.Lock()
			gotPrompts := append([]string(nil), seenPrompts...)
			promptsMu.Unlock()
			if len(gotPrompts) != 2 || gotPrompts[0] != "turn-1" || gotPrompts[1] != "queued-a\n\nqueued-b" {
				t.Fatalf("unexpected executed prompts: %#v", gotPrompts)
			}

			snap, ok := mgr.SessionSnapshot(sess.ID)
			if !ok || len(snap.Messages) != 4 {
				t.Fatalf("expected 4 messages (2 user + 2 assistant), got ok=%v len=%d", ok, len(snap.Messages))
			}
			if snap.Messages[3].PlainText() != "reply:queued-a\n\nqueued-b" {
				t.Fatalf("unexpected follow-up assistant reply: %q", snap.Messages[3].PlainText())
			}
		})
	}
}

func TestTargetBoundLiveSessionsRejectConcurrentResume(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := t.TempDir()
	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	started1 := make(chan struct{})
	release1 := make(chan struct{})
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		if req.Prompt == "target-1-resume" {
			close(started1)
			select {
			case <-release1:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		emit(Event{Kind: EventTextDelta, Text: "ok:" + req.Prompt})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(backend)

	target1 := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	target1.TargetID = "tgt-live-1"
	mgr.PutSession(target1)

	target2 := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	target2.TargetID = "tgt-live-2"
	mgr.PutSession(target2)

	// Start target1 asynchronously via SendPrompt.
	if err := mgr.SendPrompt(target1, backend.ID(), "target-1-resume", nil, false); err != nil {
		t.Fatalf("target1 SendPrompt: %v", err)
	}
	select {
	case <-started1:
	case <-time.After(3 * time.Second):
		t.Fatal("target1 did not start")
	}

	// 1. Second writable target-bound Live session on SAME workdir MUST be rejected on SendPrompt too.
	if err := mgr.SendPrompt(target2, backend.ID(), "target-2-parallel", nil, false); !errors.Is(err, errScheduledBusy) {
		t.Fatalf("concurrent target-bound SendPrompt on same workdir = %v; want errScheduledBusy", err)
	}

	// 2. Read-only target-bound session on SAME workdir STILL runs concurrently.
	targetRO := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAsk, ApprovalReadOnly)
	targetRO.TargetID = "tgt-live-ro"
	targetRO.ForceReadOnly = true
	mgr.PutSession(targetRO)
	if err := mgr.SendPromptWait(context.Background(), targetRO, backend.ID(), "target-ro-concurrent", nil); err != nil {
		t.Fatalf("read-only target blocked while writable target running: %v", err)
	}

	// 3. Writable target-bound session on DISTINCT worktree STILL runs concurrently.
	targetWT := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	targetWT.TargetID = "tgt-wt-1"
	targetWT.BoundWorkdir = wtDir
	targetWT.BoundRepoRoot = mainDir
	mgr.PutSession(targetWT)
	if err := mgr.SendPromptWait(context.Background(), targetWT, backend.ID(), "target-wt-concurrent", nil); err != nil {
		t.Fatalf("distinct worktree target blocked while live target running: %v", err)
	}

	// 4. After target1 finishes, target2 SendPrompt succeeds.
	close(release1)
	deadline := time.Now().Add(3 * time.Second)
	for mgr.IsRunning(target1.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if mgr.IsRunning(target1.ID) {
		t.Fatal("target1 did not finish")
	}
	if err := mgr.SendPrompt(target2, backend.ID(), "target-2-after", nil, false); err != nil {
		t.Fatalf("target2 SendPrompt after target1 finished failed: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for mgr.IsRunning(target2.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if mgr.IsRunning(target2.ID) {
		t.Fatal("target2 did not finish")
	}
}

func TestSendDeliveryIfIdleAtomicRejectsBusyBlockedAndDuplicateDelivery(t *testing.T) {
	mainDir := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()

	turnStarted := make(chan struct{}, 8)
	releaseTurn := make(chan struct{})
	var releaseMode atomic.Bool // when true, backend finishes immediately
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		select {
		case turnStarted <- struct{}{}:
		default:
		}
		if !releaseMode.Load() {
			select {
			case <-releaseTurn:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		emit(Event{Kind: EventTextDelta, Text: "handled:" + req.Prompt})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(backend)

	parent := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	parent.TargetID = "tgt-parent"
	mgr.PutSession(parent)

	// 1. Busy session: SendDeliveryIfIdle returns ErrSessionBusy and NEVER enqueues into rt.queuedPrompts.
	if err := mgr.SendPrompt(parent, backend.ID(), "user-active", nil, false); err != nil {
		t.Fatalf("start user turn: %v", err)
	}
	<-turnStarted
	if err := mgr.SendDeliveryIfIdle(parent, backend.ID(), "delegation-envelope", "dlv-busy"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("SendDeliveryIfIdle while busy = %v; want ErrSessionBusy", err)
	}
	if q := mgr.QueuedPrompts(parent.ID); len(q) != 0 {
		t.Fatalf("SendDeliveryIfIdle leaked envelope into QueuedPrompts: %+v", q)
	}
	if mgr.HasAcceptedDelivery(parent.ID, "dlv-busy") {
		t.Fatal("rejected delivery was recorded in AcceptedDeliveryIDs")
	}
	close(releaseTurn)
	deadline := time.Now().Add(3 * time.Second)
	for mgr.IsRunning(parent.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if mgr.IsRunning(parent.ID) {
		t.Fatal("parent did not become idle")
	}

	// 2. Blocked session (pending approval AND snoozed question): SendDeliveryIfIdle returns ErrSessionBlocked.
	apprDone := make(chan error, 1)
	go func() {
		apprDone <- mgr.Broker().Request(context.Background(), PendingApproval{
			SessionID: parent.ID,
			ToolName:  "go_test_run",
			Category:  "test",
			Verb:      "Run tests",
			Target:    "./...",
		})
	}()
	deadline = time.Now().Add(3 * time.Second)
	for mgr.BlockingCount(parent.ID) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := mgr.SendDeliveryIfIdle(parent, backend.ID(), "envelope", "dlv-blocked-appr"); !errors.Is(err, ErrSessionBlocked) {
		t.Fatalf("SendDeliveryIfIdle while approval pending = %v; want ErrSessionBlocked", err)
	}
	if !mgr.ResolveApproval(parent.ID, DecisionAllowOnce) {
		t.Fatal("ResolveApproval failed")
	}
	<-apprDone

	qDone := make(chan error, 1)
	go func() {
		_, err := mgr.Broker().RequestQuestion(context.Background(), PendingQuestion{
			SessionID: parent.ID,
			Question:  "Snoozed question?",
		})
		qDone <- err
	}()
	deadline = time.Now().Add(3 * time.Second)
	for len(mgr.AllPendingQuestions()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pq := mgr.AllPendingQuestions()[0]
	if !mgr.SnoozeQuestion(parent.ID, pq.ID, time.Now().Add(10*time.Minute)) {
		t.Fatal("SnoozeQuestion failed")
	}
	if err := mgr.SendDeliveryIfIdle(parent, backend.ID(), "envelope", "dlv-blocked-q"); !errors.Is(err, ErrSessionBlocked) {
		t.Fatalf("SendDeliveryIfIdle while snoozed question pending = %v; want ErrSessionBlocked", err)
	}
	if !mgr.ResolveQuestionRequest(parent.ID, pq.ID, "yes") {
		t.Fatal("ResolveQuestionRequest failed")
	}
	<-qDone

	// 3. Another writable session holding the same workdir rejects target-bound SendDeliveryIfIdle with ErrSessionBusy.
	otherRelease := make(chan struct{})
	otherStarted := make(chan struct{})
	otherSess := NewDraftSession(mainDir, "other-writer", BackendOpenAICompat, "", ModeAgent, ApprovalAuto)
	otherSess.TargetID = "tgt-other-writer"
	mgr.RegisterBackend(&closeTestBackend{
		id:      "other-writer",
		started: otherStarted,
		release: otherRelease,
	})
	mgr.PutSession(otherSess)
	if err := mgr.SendPrompt(otherSess, "other-writer", "hold-workdir", nil, false); err != nil {
		t.Fatalf("start otherSess: %v", err)
	}
	<-otherStarted
	if err := mgr.SendDeliveryIfIdle(parent, backend.ID(), "envelope", "dlv-same-dir"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("SendDeliveryIfIdle while another writable session holds same workdir = %v; want ErrSessionBusy", err)
	}
	close(otherRelease)
	deadline = time.Now().Add(3 * time.Second)
	for mgr.IsRunning(otherSess.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// 4. Successful delivery records deliveryID persistently once admitted and rejects duplicates (even across restart).
	releaseMode.Store(true)
	if err := mgr.SendDeliveryIfIdle(parent, backend.ID(), "envelope-1", "dlv-persist-1"); err != nil {
		t.Fatalf("SendDeliveryIfIdle on idle session failed: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for mgr.IsRunning(parent.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !mgr.HasAcceptedDelivery(parent.ID, "dlv-persist-1") {
		t.Fatal("expected HasAcceptedDelivery == true after admission")
	}
	if err := mgr.SendDeliveryIfIdle(parent, backend.ID(), "envelope-1-dup", "dlv-persist-1"); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
		t.Fatalf("duplicate SendDeliveryIfIdle = %v; want ErrDeliveryAlreadyAccepted", err)
	}

	// Simulate app restart after AckDelivery failed to write delegations.json:
	// a brand-new Manager backed by the same SessionStore still rejects duplicate delivery.
	mgr2 := NewManager(nil, store, nil)
	defer mgr2.Close()
	mgr2.RegisterBackend(backend)
	if !mgr2.HasAcceptedDelivery(parent.ID, "dlv-persist-1") {
		t.Fatal("restarted Manager failed to detect persisted AcceptedDeliveryID before PutSession")
	}
	reloaded, err := store.Load(mainDir, parent.ID)
	if err != nil {
		t.Fatalf("store.Load after delivery: %v", err)
	}
	if err := mgr2.SendDeliveryIfIdle(reloaded, backend.ID(), "envelope-1-restart", "dlv-persist-1"); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
		t.Fatalf("restarted SendDeliveryIfIdle on reloaded session = %v; want ErrDeliveryAlreadyAccepted", err)
	}
	stubAfterRestart := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	stubAfterRestart.ID = parent.ID
	if err := mgr2.SendDeliveryIfIdle(stubAfterRestart, backend.ID(), "envelope-1-stub", "dlv-persist-1"); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
		t.Fatalf("restarted SendDeliveryIfIdle on unhydrated session = %v; want ErrDeliveryAlreadyAccepted", err)
	}

	// 5. Concurrent race between SendPrompt and SendDeliveryIfIdle never queues the delivery envelope.
	for i := 0; i < 15; i++ {
		raceSess := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
		mgr.PutSession(raceSess)
		dlvID := fmt.Sprintf("dlv-race-%d", i)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var dlvErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_ = mgr.SendPrompt(raceSess, backend.ID(), "normal-user-msg", nil, false)
		}()
		go func() {
			defer wg.Done()
			<-start
			dlvErr = mgr.SendDeliveryIfIdle(raceSess, backend.ID(), "DELIVERY_ENVELOPE", dlvID)
		}()
		close(start)
		wg.Wait()

		for _, q := range mgr.QueuedPrompts(raceSess.ID) {
			if strings.Contains(q.Text, "DELIVERY_ENVELOPE") {
				t.Fatalf("iteration %d: delivery envelope leaked into QueuedPrompts: %+v", i, q)
			}
		}
		if dlvErr != nil && !errors.Is(dlvErr, ErrSessionBusy) {
			t.Fatalf("iteration %d: unexpected delivery error: %v", i, dlvErr)
		}
		deadline = time.Now().Add(3 * time.Second)
		for mgr.IsRunning(raceSess.ID) && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
		if dlvErr == nil && !mgr.HasAcceptedDelivery(raceSess.ID, dlvID) {
			t.Fatalf("iteration %d: accepted delivery not recorded", i)
		}
		if dlvErr != nil && mgr.HasAcceptedDelivery(raceSess.ID, dlvID) {
			t.Fatalf("iteration %d: rejected delivery was recorded", i)
		}
	}
}

func TestRecreatedWorktreeAtSamePathRefusesOldSession(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	hostEng, err := engine.New(repoDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(hostEng, store, nil)
	defer mgr.Close()

	var step atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := step.Add(1)
		switch n {
		case 1:
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"main-original\",\"new_text\":\"wt-turn-1\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		default:
			return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
		}
	})}
	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-recreated-wt", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr.Broker(),
		HTTPClient: client,
	})

	sess := NewDraftSession(repoDir, "openai-recreated-wt", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	// Turn 1: stamps persistent instance marker inside <gitDir>/gode-wt-instance and records branch.
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-recreated-wt", "turn 1", nil, wtDir); err != nil {
		t.Fatalf("turn 1 in real git worktree failed: %v", err)
	}
	if !sess.BoundIsWorktree || sess.BoundWorktreeGitDir == "" || sess.BoundWorktreeInstanceID == "" || sess.BoundWorktreeBranch != "feature-wt" {
		t.Fatalf("expected full worktree instance binding, got isWT=%v gitDir=%q inst=%q branch=%q",
			sess.BoundIsWorktree, sess.BoundWorktreeGitDir, sess.BoundWorktreeInstanceID, sess.BoundWorktreeBranch)
	}
	// Marker must live inside Git's private admin dir and never pollute `git status`.
	if status := runTestGit(t, wtDir, "status", "--porcelain"); strings.Contains(status, worktreeInstanceMarkerFile) {
		t.Fatalf("worktree instance marker polluted git status: %q", status)
	}
	reloaded, err := store.Load(repoDir, sess.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if reloaded.BoundWorktreeInstanceID != sess.BoundWorktreeInstanceID || reloaded.BoundWorktreeBranch != "feature-wt" {
		t.Fatalf("persisted worktree instance/branch mismatch: got inst=%q branch=%q; want inst=%q branch=%q",
			reloaded.BoundWorktreeInstanceID, reloaded.BoundWorktreeBranch, sess.BoundWorktreeInstanceID, "feature-wt")
	}
	if gotGitDir, gotInst, gotBranch, err := VerifyWorktreeInstance(wtDir, repoDir, sess.BoundWorktreeGitDir, sess.BoundWorktreeInstanceID, sess.BoundWorktreeBranch); err != nil ||
		gotGitDir != sess.BoundWorktreeGitDir || gotInst != sess.BoundWorktreeInstanceID || gotBranch != "feature-wt" {
		t.Fatalf("VerifyWorktreeInstance on live worktree = (%q, %q, %q, %v)", gotGitDir, gotInst, gotBranch, err)
	}

	// Verify in-place unconfirmed branch switch is rejected while marker still exists.
	runTestGit(t, wtDir, "checkout", "-b", "unconfirmed-switch")
	if _, _, _, err := VerifyWorktreeInstance(wtDir, repoDir, sess.BoundWorktreeGitDir, sess.BoundWorktreeInstanceID, sess.BoundWorktreeBranch); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("VerifyWorktreeInstance after unconfirmed branch switch = %v; want ErrWorktreeUnavailable", err)
	}
	runTestGit(t, wtDir, "checkout", "feature-wt")

	// Remove the worktree cleanly and recreate a DIFFERENT branch at the EXACT SAME path.
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	runTestGit(t, repoDir, "worktree", "add", "-b", "other-branch", wtDir, "HEAD")

	// Confirm Git actually reused the exact same admin gitDir path (the P0-1 root cause).
	reusedGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity on recreated worktree: %v", err)
	}
	if reusedGitDir != sess.BoundWorktreeGitDir {
		t.Fatalf("expected git to reuse admin dir %q, got %q", sess.BoundWorktreeGitDir, reusedGitDir)
	}

	sentinel := "other-branch-do-not-touch\n"
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	callsBefore := step.Load()

	// VerifyWorktreeInstance and every Send* entry point MUST refuse the recreated worktree.
	if _, _, _, err := VerifyWorktreeInstance(wtDir, repoDir, sess.BoundWorktreeGitDir, sess.BoundWorktreeInstanceID, sess.BoundWorktreeBranch); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("VerifyWorktreeInstance on recreated worktree = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPrompt(sess, "openai-recreated-wt", "turn 2 async", nil, false); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPrompt on recreated worktree = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptWait(context.Background(), sess, "openai-recreated-wt", "turn 2 wait", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait on recreated worktree = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-recreated-wt", "turn 2 explicit", nil, wtDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptInWorktreeWait on recreated worktree = %v; want ErrWorktreeUnavailable", err)
	}

	// Reloaded session in a fresh Manager must ALSO refuse the recreated worktree.
	mgr2 := NewManager(hostEng, store, nil)
	defer mgr2.Close()
	mgr2.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-recreated-wt", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr2.Broker(),
		HTTPClient: client,
	})
	mgr2.PutSession(reloaded)
	if err := mgr2.SendPromptWait(context.Background(), reloaded, "openai-recreated-wt", "reloaded turn 2", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("reloaded SendPromptWait on recreated worktree = %v; want ErrWorktreeUnavailable", err)
	}

	// Even after another session stamps the recreated worktree with a fresh instance ID
	// (and even if checked out on the same branch name), the old session MUST still be rejected.
	_, newInstID, newBranch, err := StampWorktreeInstanceID(wtDir, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID on recreated worktree: %v", err)
	}
	if newInstID == "" || newInstID == sess.BoundWorktreeInstanceID || newBranch != "other-branch" {
		t.Fatalf("unexpected fresh stamp: inst=%q (old=%q) branch=%q", newInstID, sess.BoundWorktreeInstanceID, newBranch)
	}
	if _, _, _, err := VerifyWorktreeInstance(wtDir, repoDir, sess.BoundWorktreeGitDir, sess.BoundWorktreeInstanceID, ""); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("VerifyWorktreeInstance with distinct stamped instance ID = %v; want ErrWorktreeUnavailable", err)
	}

	if step.Load() != callsBefore {
		t.Fatalf("recreated worktree invoked backend: before=%d after=%d", callsBefore, step.Load())
	}
	if got, _ := os.ReadFile(filepath.Join(wtDir, "app.txt")); string(got) != sentinel {
		t.Fatalf("recreated worktree file was mutated: %q", got)
	}
}

func TestVerifyWorktreeIdentityFailsWhenReversePointerUnreadableOrMissing(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	gitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
	if err != nil {
		t.Fatalf("initial VerifyWorktreeIdentity failed: %v", err)
	}
	reversePtrPath := filepath.Join(gitDir, "gitdir")
	origReversePtr, err := os.ReadFile(reversePtrPath)
	if err != nil {
		t.Fatalf("read original gitdir reverse pointer: %v", err)
	}

	// 1. Empty reverse pointer file -> fail closed with ErrWorktreeUnavailable.
	if err := os.WriteFile(reversePtrPath, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWorktreeIdentity(wtDir, repoDir, gitDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("empty reverse pointer: err=%v; want ErrWorktreeUnavailable", err)
	}

	// 2. Wrong target inside same worktree (not `<wt>/.git`) -> fail closed.
	if err := os.WriteFile(reversePtrPath, []byte(filepath.Join(wtDir, "not-dot-git")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWorktreeIdentity(wtDir, repoDir, gitDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("wrong reverse pointer filename: err=%v; want ErrWorktreeUnavailable", err)
	}

	// 3. Missing reverse pointer file -> fail closed.
	if err := os.Remove(reversePtrPath); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWorktreeIdentity(wtDir, repoDir, gitDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("missing reverse pointer: err=%v; want ErrWorktreeUnavailable", err)
	}

	// 4. Unreadable reverse pointer path (replaced by directory so ReadFile fails even under root) -> fail closed.
	if err := os.Mkdir(reversePtrPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWorktreeIdentity(wtDir, repoDir, gitDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("unreadable reverse pointer: err=%v; want ErrWorktreeUnavailable", err)
	}

	// Restoring original reverse pointer succeeds again.
	if err := os.Remove(reversePtrPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reversePtrPath, origReversePtr, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := VerifyWorktreeIdentity(wtDir, repoDir, gitDir); err != nil || got != gitDir {
		t.Fatalf("restored reverse pointer = (%q, %v); want (%q, nil)", got, err, gitDir)
	}
}

func TestCancelLongDrainReturnsErrTurnStillStoppingAndExitChanUnblocksAfterExit(t *testing.T) {
	prevTimeout := waitCancelDrainTimeout
	waitCancelDrainTimeout = 100 * time.Millisecond
	t.Cleanup(func() { waitCancelDrainTimeout = prevTimeout })

	mainDir := t.TempDir()
	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	// Idle session exit channel must already be closed.
	select {
	case <-mgr.SessionExitChan("non-existent"):
	default:
		t.Fatal("expected already-closed exit channel for idle/unknown session")
	}

	started := make(chan struct{})
	var backendExited atomic.Bool
	var runs atomic.Int32
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		if runs.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			time.Sleep(250 * time.Millisecond)
			backendExited.Store(true)
			return ctx.Err()
		}
		emit(Event{Kind: EventTextDelta, Text: "next-ok"})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(backend)

	sess := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- mgr.SendPromptWait(ctx, sess, backend.ID(), "slow-cancel-turn", nil)
	}()

	select {
	case <-started:
	case err := <-done:
		t.Fatalf("turn exited before start: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for backend to start")
	}

	cancel()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("SendPromptWait did not return after waitCancelDrainTimeout")
	}

	if !errors.Is(waitErr, ErrTurnStillStopping) {
		t.Fatalf("waitErr = %v; want errors.Is(_, ErrTurnStillStopping)", waitErr)
	}
	if !errors.Is(waitErr, context.Canceled) {
		t.Fatalf("waitErr = %v; want errors.Is(_, context.Canceled)", waitErr)
	}
	if !mgr.IsRunning(sess.ID) {
		t.Fatal("expected IsRunning == true while slow backend is still unwinding")
	}
	if backendExited.Load() {
		t.Fatal("backend unexpectedly exited before ErrTurnStillStopping was observed")
	}

	exitCh := mgr.SessionExitChan(sess.ID)
	select {
	case <-exitCh:
		t.Fatal("SessionExitChan closed before backend exited")
	default:
	}

	select {
	case <-exitCh:
	case <-time.After(3 * time.Second):
		t.Fatal("SessionExitChan did not close after backend finished unwinding")
	}
	if !backendExited.Load() {
		t.Fatal("SessionExitChan closed before backendExited became true")
	}
	if mgr.IsRunning(sess.ID) {
		t.Fatal("expected IsRunning == false once SessionExitChan closed")
	}
	select {
	case <-mgr.SessionExitChan(sess.ID):
	default:
		t.Fatal("expected subsequent SessionExitChan call to return already-closed channel")
	}

	// Follow-up turn succeeds cleanly once exitCh has closed.
	if err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "after-drain", nil); err != nil {
		t.Fatalf("subsequent SendPromptWait failed after exitCh closed: %v", err)
	}
}

func TestSendDeliveryIfIdleFailsSynchronouslyOnStoreSaveFailureAndRollsBack(t *testing.T) {
	mainDir := t.TempDir()
	// Point SessionStore baseDir at a regular file so os.MkdirAll deterministically fails
	// on macOS, Linux (even under root), and Windows.
	blockingFile := filepath.Join(t.TempDir(), "store-is-a-file")
	if err := os.WriteFile(blockingFile, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewSessionStore(blockingFile)
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()

	var calls atomic.Int32
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		calls.Add(1)
		emit(Event{Kind: EventTextDelta, Text: "should-not-run"})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(backend)

	// 1. Draft session + SendDeliveryIfIdle.
	draftSess := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	draftSess.TargetID = "tgt-save-fail-1"
	mgr.PutSession(draftSess)

	err := mgr.SendDeliveryIfIdle(draftSess, backend.ID(), "deliver-1", "dlv-save-fail-1")
	if err == nil {
		t.Fatal("expected SendDeliveryIfIdle to fail synchronously on store.Save error")
	}
	if calls.Load() != 0 {
		t.Fatalf("backend was invoked despite store.Save failure: calls=%d", calls.Load())
	}
	if mgr.HasAcceptedDelivery(draftSess.ID, "dlv-save-fail-1") {
		t.Fatal("HasAcceptedDelivery == true after failed store.Save rollback")
	}
	if mgr.IsRunning(draftSess.ID) {
		t.Fatal("IsRunning == true after failed store.Save rollback")
	}
	if len(draftSess.Messages) != 0 {
		t.Fatalf("session messages were not rolled back: len=%d", len(draftSess.Messages))
	}
	select {
	case <-mgr.SessionExitChan(draftSess.ID):
	default:
		t.Fatal("SessionExitChan remained open after failed store.Save rollback")
	}

	// 2. Non-draft session with prior AcceptedDeliveryID + SendDeliveryWaitIfIdle.
	existingSess := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	existingSess.TargetID = "tgt-save-fail-2"
	existingSess.AcceptedDeliveryIDs = []string{"dlv-prior"}
	existingSess.Messages = []Message{
		{ID: "u0", Role: "user", Text: "prior", Done: true},
		{ID: "a0", Role: "assistant", Text: "prior reply", Done: true},
	}
	mgr.PutSession(existingSess)

	err = mgr.SendDeliveryWaitIfIdle(context.Background(), existingSess, backend.ID(), "deliver-2", "dlv-save-fail-2")
	if err == nil {
		t.Fatal("expected SendDeliveryWaitIfIdle to fail synchronously on store.Save error")
	}
	if calls.Load() != 0 {
		t.Fatalf("backend was invoked on SendDeliveryWaitIfIdle store.Save failure: calls=%d", calls.Load())
	}
	if mgr.HasAcceptedDelivery(existingSess.ID, "dlv-save-fail-2") {
		t.Fatal("failed deliveryID was not rolled back")
	}
	if !mgr.HasAcceptedDelivery(existingSess.ID, "dlv-prior") {
		t.Fatal("rollback accidentally removed prior accepted deliveryID")
	}
	if len(existingSess.Messages) != 2 {
		t.Fatalf("existing session messages not restored: len=%d", len(existingSess.Messages))
	}
	if mgr.IsRunning(existingSess.ID) {
		t.Fatal("IsRunning == true after SendDeliveryWaitIfIdle rollback")
	}
}

func TestSendDeliveryIfIdleFailsSynchronouslyOnDetachedScopeRoot(t *testing.T) {
	primaryDir := t.TempDir()
	secondaryDir := filepath.Join(t.TempDir(), "detached-sub")
	if err := os.MkdirAll(secondaryDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hostEng, err := engine.New(primaryDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	secRoot, _, err := hostEng.AddWorkspaceRoot(secondaryDir)
	if err != nil {
		t.Fatalf("AddWorkspaceRoot: %v", err)
	}
	if err := hostEng.RemoveWorkspaceRoot(secondaryDir); err != nil {
		t.Fatalf("RemoveWorkspaceRoot: %v", err)
	}

	mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	var calls atomic.Int32
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		calls.Add(1)
		emit(Event{Kind: EventTextDelta, Text: "should-not-run"})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(backend)

	sess := NewDraftSession(primaryDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	sess.ScopeRoot = secRoot.Name
	sess.TargetID = "tgt-detached-scope"
	mgr.PutSession(sess)

	err = mgr.SendDeliveryIfIdle(sess, backend.ID(), "deliver to detached scope", "dlv-detached-1")
	if err == nil || !strings.Contains(err.Error(), secRoot.Name) {
		t.Fatalf("SendDeliveryIfIdle on detached ScopeRoot = %v; want error mentioning %q", err, secRoot.Name)
	}
	if calls.Load() != 0 {
		t.Fatalf("detached ScopeRoot invoked backend: calls=%d", calls.Load())
	}
	if mgr.HasAcceptedDelivery(sess.ID, "dlv-detached-1") {
		t.Fatal("detached ScopeRoot mutated AcceptedDeliveryIDs")
	}
	if mgr.IsRunning(sess.ID) || len(sess.Messages) != 0 {
		t.Fatalf("detached ScopeRoot mutated runtime/messages: running=%v msgs=%d", mgr.IsRunning(sess.ID), len(sess.Messages))
	}

	err = mgr.SendDeliveryWaitIfIdle(context.Background(), sess, backend.ID(), "deliver wait detached", "dlv-detached-2")
	if err == nil || !strings.Contains(err.Error(), secRoot.Name) {
		t.Fatalf("SendDeliveryWaitIfIdle on detached ScopeRoot = %v; want error mentioning %q", err, secRoot.Name)
	}
	if calls.Load() != 0 || mgr.HasAcceptedDelivery(sess.ID, "dlv-detached-2") {
		t.Fatalf("SendDeliveryWaitIfIdle on detached ScopeRoot leaked execution/acceptance: calls=%d accepted=%v",
			calls.Load(), mgr.HasAcceptedDelivery(sess.ID, "dlv-detached-2"))
	}
}

func TestSendDeliveryWaitIfIdleRunsAndRejectsBusy(t *testing.T) {
	mainDir := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		if runs.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		emit(Event{Kind: EventTextDelta, Text: "handled:" + req.Prompt})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(backend)

	parent := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	parent.TargetID = "tgt-dlv-wait"
	mgr.PutSession(parent)

	done := make(chan error, 1)
	go func() {
		done <- mgr.SendDeliveryWaitIfIdle(context.Background(), parent, backend.ID(), "envelope-wait", "dlv-wait-1")
	}()

	select {
	case <-started:
	case err := <-done:
		t.Fatalf("SendDeliveryWaitIfIdle returned prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SendDeliveryWaitIfIdle backend start")
	}

	// Delivery must already be durably persisted while the turn is running,
	// and SendDeliveryWaitIfIdle must still be blocking.
	select {
	case err := <-done:
		t.Fatalf("SendDeliveryWaitIfIdle returned before backend completed: %v", err)
	default:
	}
	if !mgr.HasAcceptedDelivery(parent.ID, "dlv-wait-1") {
		t.Fatal("expected HasAcceptedDelivery == true while turn is running")
	}
	if reloaded, err := store.Load(mainDir, parent.ID); err != nil || !mgr.HasAcceptedDelivery(reloaded.ID, "dlv-wait-1") {
		t.Fatalf("expected delivery persisted on disk before backend exit: err=%v", err)
	}

	// Concurrent delivery on same session MUST be rejected with ErrSessionBusy.
	if err := mgr.SendDeliveryWaitIfIdle(context.Background(), parent, backend.ID(), "overlap", "dlv-wait-2"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("concurrent SendDeliveryWaitIfIdle on same session = %v; want ErrSessionBusy", err)
	}
	if mgr.HasAcceptedDelivery(parent.ID, "dlv-wait-2") {
		t.Fatal("rejected overlapping delivery was recorded")
	}

	// Concurrent writable delivery on another session sharing mainDir MUST also be rejected with ErrSessionBusy.
	peer := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	peer.TargetID = "tgt-dlv-peer"
	mgr.PutSession(peer)
	if err := mgr.SendDeliveryWaitIfIdle(context.Background(), peer, backend.ID(), "peer-overlap", "dlv-peer-1"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("concurrent writable SendDeliveryWaitIfIdle on same workdir = %v; want ErrSessionBusy", err)
	}

	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("SendDeliveryWaitIfIdle failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SendDeliveryWaitIfIdle did not finish after release")
	}
	if mgr.IsRunning(parent.ID) {
		t.Fatal("session still running after SendDeliveryWaitIfIdle returned")
	}
	if err := mgr.SendDeliveryWaitIfIdle(context.Background(), parent, backend.ID(), "replay", "dlv-wait-1"); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
		t.Fatalf("duplicate SendDeliveryWaitIfIdle = %v; want ErrDeliveryAlreadyAccepted", err)
	}
}

func TestRecreatedWorktreeDuringApprovalRefusesWriteAndProtectsNewWorktree(t *testing.T) {
	// Subtest 1 & 2: real git worktree + editor_edit pausing on approval -> remove & recreate
	// at the EXACT SAME path and EXACT SAME branch -> approve stale request -> MUST fail
	// with ErrWorktreeUnavailable and leave the new worktree untouched.
	for _, tc := range []struct {
		name     string
		decision ApprovalDecision
		twoCalls bool
	}{
		{name: "AllowOnce", decision: DecisionAllowOnce, twoCalls: false},
		{name: "AllowSessionRevokedForSubsequentCall", decision: DecisionAllowSession, twoCalls: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoDir, wtDir := initTestGitRepoWithWorktree(t)

			hostEng, err := engine.New(repoDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer hostEng.Close()
			hostEng.ConfigureLSPs(nil)

			store := NewSessionStore(t.TempDir())
			mgr := NewManager(hostEng, store, nil)
			defer mgr.Close()

			var step atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				n := step.Add(1)
				switch n {
				case 1:
					return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c_edit","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"main-original\",\"new_text\":\"STALE-APPROVED-WRITE\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
				case 2:
					if tc.twoCalls {
						return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c_create","function":{"name":"workspace_create_file","arguments":"{\"path\":\"stale-created.txt\",\"content\":\"should-not-exist\"}"}}]},"finish_reason":"tool_calls"}]}`), nil
					}
					return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
				default:
					return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
				}
			})}
			mgr.RegisterBackend(&OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: "openai-recreate-appr", BaseURL: "http://example.invalid", Model: "test"},
				Service:    hostEng,
				Broker:     mgr.Broker(),
				HTTPClient: client,
			})

			sess := NewDraftSession(repoDir, "openai-recreate-appr", BackendOpenAICompat, "test", ModeAgent, ApprovalReview)
			mgr.PutSession(sess)

			done := make(chan error, 1)
			go func() {
				done <- mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-recreate-appr", "edit app.txt with approval", nil, wtDir)
			}()

			var pending *PendingApproval
			deadline := time.Now().Add(25 * time.Second)
			for time.Now().Before(deadline) {
				if pending = mgr.PendingApproval(sess.ID); pending != nil {
					break
				}
				select {
				case earlyErr := <-done:
					t.Fatalf("SendPromptInWorktreeWait exited before pending approval: %v", earlyErr)
				default:
				}
				time.Sleep(2 * time.Millisecond)
			}
			if pending == nil || pending.ToolName != "editor_edit" {
				t.Fatalf("expected pending editor_edit approval, got %+v", pending)
			}

			snapBefore, ok := mgr.SessionSnapshot(sess.ID)
			if !ok || snapBefore.BoundWorktreeInstanceID == "" {
				t.Fatalf("expected BoundWorktreeInstanceID stamped before approval pause, got ok=%v inst=%q", ok, snapBefore.BoundWorktreeInstanceID)
			}
			oldInstID := snapBefore.BoundWorktreeInstanceID

			// Remove and recreate worktree at the EXACT SAME path and EXACT SAME branch while approval is pending.
			runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
			runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")
			_, newInstID, newBranch, err := StampWorktreeInstanceID(wtDir, repoDir)
			if err != nil {
				t.Fatalf("StampWorktreeInstanceID on recreated worktree: %v", err)
			}
			if newInstID == "" || newInstID == oldInstID || newBranch != "feature-wt" {
				t.Fatalf("expected fresh instance ID on same branch feature-wt; old=%q new=%q branch=%q", oldInstID, newInstID, newBranch)
			}

			// Put sentinel content that still contains "main-original" so editor_edit WOULD have matched if not blocked!
			sentinel := "main-original — NEW WORKTREE DO NOT TOUCH\n"
			if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte(sentinel), 0o600); err != nil {
				t.Fatal(err)
			}

			wantResolved := tc.decision != DecisionAllowSession
			if gotResolved := mgr.ResolveApprovalRequest(pending, tc.decision); gotResolved != wantResolved {
				t.Fatalf("ResolveApprovalRequest(%v) = %v; want %v", tc.decision, gotResolved, wantResolved)
			}

			var runErr error
			select {
			case runErr = <-done:
			case <-time.After(25 * time.Second):
				t.Fatal("SendPromptInWorktreeWait timed out after approving stale request")
			}
			if !errors.Is(runErr, ErrWorktreeUnavailable) {
				t.Fatalf("SendPromptInWorktreeWait = %v; want ErrWorktreeUnavailable", runErr)
			}

			if got, err := os.ReadFile(filepath.Join(wtDir, "app.txt")); err != nil || string(got) != sentinel {
				t.Fatalf("new worktree app.txt was mutated: got %q (%v); want %q", got, err, sentinel)
			}
			if _, err := os.Stat(filepath.Join(wtDir, "stale-created.txt")); !os.IsNotExist(err) {
				t.Fatalf("new worktree received stale-created.txt: %v", err)
			}
			if gotMain, err := os.ReadFile(filepath.Join(repoDir, "app.txt")); err != nil || string(gotMain) != "main-original\n" {
				t.Fatalf("main repo app.txt mutated: %q (%v)", gotMain, err)
			}
		})
	}

	// Subtest 3: Auto-approval (no broker wait) mid-turn recreation + direct service write/save/format/git guards.
	t.Run("ApprovalAutoAndDirectMutators", func(t *testing.T) {
		repoDir, wtDir := initTestGitRepoWithWorktree(t)

		hostEng, err := engine.New(repoDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		reqEntered := make(chan struct{})
		releaseHTTP := make(chan struct{})
		var step atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if step.Add(1) == 1 {
				close(reqEntered)
				<-releaseHTTP
				return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c_auto_edit","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"main-original\",\"new_text\":\"AUTO-STALE-WRITE\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
			}
			return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
		})}
		mgr.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "openai-recreate-auto", BaseURL: "http://example.invalid", Model: "test"},
			Service:    hostEng,
			Broker:     mgr.Broker(),
			HTTPClient: client,
		})

		sess := NewDraftSession(repoDir, "openai-recreate-auto", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-recreate-auto", "auto edit", nil, wtDir)
		}()

		select {
		case <-reqEntered:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for auto turn HTTP request")
		}

		// Recreate worktree at exact same path & same branch while LLM call is in flight.
		runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
		runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")
		sentinel := "main-original — AUTO SENTINEL\n"
		if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		close(releaseHTTP)

		select {
		case runErr := <-done:
			if !errors.Is(runErr, ErrWorktreeUnavailable) {
				t.Fatalf("auto turn after mid-turn recreation = %v; want ErrWorktreeUnavailable", runErr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("auto turn timed out")
		}
		if got, err := os.ReadFile(filepath.Join(wtDir, "app.txt")); err != nil || string(got) != sentinel {
			t.Fatalf("auto turn mutated recreated worktree: got %q (%v); want %q", got, err, sentinel)
		}

		// Direct scheduledToolService mutating operations MUST all fail with ErrWorktreeUnavailable.
		gitDir, instID, branch, err := StampWorktreeInstanceID(wtDir, repoDir)
		if err != nil {
			t.Fatalf("StampWorktreeInstanceID: %v", err)
		}
		wtEng, err := engine.New(wtDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer wtEng.Close()
		wtEng.ConfigureLSPs(nil)

		svc := newWorktreeService(wtEng, mgr.Broker(), TurnRequest{
			SessionID:          "direct-svc",
			PrimaryRoot:        wtEng.RootDir(),
			WorkspaceRoots:     wtEng.WorkspaceRoots(),
			Mode:               ModeAgent,
			Approval:           ApprovalAuto,
			schedulePermission: ScheduleAutomatic,
		}, hostEng)
		svc.interactiveAuto = true
		svc.bindWorktreeIdentity(wtDir, repoDir, gitDir, instID, branch)
		defer svc.stop()

		// Recreate worktree again at same path + same branch.
		runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
		runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")
		if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		for _, tcOp := range []struct {
			name string
			fn   func() error
		}{
			{name: "EditFile", fn: func() error {
				_, err := svc.EditFile(ctx, engine.EditRequest{Path: "app.txt", OldText: "main-original", NewText: "hack"})
				return err
			}},
			{name: "SaveFile", fn: func() error { return svc.SaveFile(ctx, "app.txt") }},
			{name: "FormatFile", fn: func() error { _, err := svc.FormatFile(ctx, "app.txt"); return err }},
			{name: "CreateWorkspaceFile", fn: func() error { _, err := svc.CreateWorkspaceFile(ctx, "new.txt", "x"); return err }},
			{name: "RenameWorkspacePath", fn: func() error { _, err := svc.RenameWorkspacePath(ctx, "app.txt", "app2.txt"); return err }},
			{name: "DeleteWorkspacePath", fn: func() error { return svc.DeleteWorkspacePath(ctx, "app.txt") }},
			{name: "GitStage", fn: func() error { return svc.GitStage(ctx, []string{"app.txt"}, "") }},
			{name: "GitCommit", fn: func() error { return svc.GitCommit(ctx, "stale commit", "") }},
		} {
			if err := tcOp.fn(); !errors.Is(err, ErrWorktreeUnavailable) {
				t.Fatalf("svc.%s after worktree recreation = %v; want ErrWorktreeUnavailable", tcOp.name, err)
			}
		}
		if got, err := os.ReadFile(filepath.Join(wtDir, "app.txt")); err != nil || string(got) != sentinel {
			t.Fatalf("recreated worktree app.txt modified by direct service ops: got %q (%v)", got, err)
		}
	})
}

func TestLegacyBoundWorktreeWithoutInstanceIDRefusesWrite(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	// Capture original gitDir before recreating at the EXACT SAME path and EXACT SAME branch.
	origGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity: %v", err)
	}
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

	reusedGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity after recreate: %v", err)
	}
	if reusedGitDir != origGitDir {
		t.Fatalf("expected git to reuse admin dir %q, got %q", origGitDir, reusedGitDir)
	}

	sentinel := "main-original — LEGACY SAME BRANCH SENTINEL\n"
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}

	hostEng, err := engine.New(repoDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(hostEng, store, nil)
	defer mgr.Close()

	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c_rebind","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"LEGACY SAME BRANCH SENTINEL\",\"new_text\":\"REBOUND-OK\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
		}
		return sseResponse(`{"choices":[{"delta":{"content":"rebound edit complete"},"finish_reason":"stop"}]}`), nil
	})}
	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-legacy", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr.Broker(),
		HTTPClient: client,
	})

	// 1. Legacy session with BoundWorktreeGitDir + BoundWorktreeBranch and empty BoundWorktreeInstanceID.
	legacySess := NewDraftSession(repoDir, "openai-legacy", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	legacySess.BoundWorkdir = wtDir
	legacySess.BoundRepoRoot = repoDir
	legacySess.BoundIsWorktree = true
	legacySess.BoundWorktreeGitDir = origGitDir
	legacySess.BoundWorktreeBranch = "feature-wt"
	legacySess.BoundWorktreeInstanceID = "" // pre-upgrade: missing instance ID
	legacySess.Messages = []Message{
		{ID: "u0", Role: "user", Text: "prior turn", Done: true},
		{ID: "a0", Role: "assistant", Text: "prior reply", Done: true},
	}
	if err := store.Save(legacySess); err != nil {
		t.Fatalf("store.Save legacySess: %v", err)
	}
	mgr.PutSession(legacySess)

	if !IsLegacyUnstampedWorktreeSession(legacySess) {
		t.Fatal("expected IsLegacyUnstampedWorktreeSession(legacySess) == true")
	}
	if err := mgr.SendPrompt(legacySess, "openai-legacy", "legacy async", nil, false); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPrompt on legacy unstamped worktree = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptWait(context.Background(), legacySess, "openai-legacy", "legacy wait", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait on legacy unstamped worktree = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptInWorktreeWait(context.Background(), legacySess, "openai-legacy", "legacy explicit", nil, wtDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptInWorktreeWait on legacy unstamped worktree = %v; want ErrWorktreeUnavailable", err)
	}

	// 2. Legacy historical session with messages on a linked worktree even WITHOUT BoundIsWorktree/BoundWorktreeGitDir.
	historyOnlyLegacy := NewDraftSession(wtDir, "openai-legacy", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	historyOnlyLegacy.Messages = []Message{
		{ID: "u1", Role: "user", Text: "old msg", Done: true},
		{ID: "a1", Role: "assistant", Text: "old reply", Done: true},
	}
	mgr.PutSession(historyOnlyLegacy)
	if !IsLegacyUnstampedWorktreeSession(historyOnlyLegacy) {
		t.Fatal("expected IsLegacyUnstampedWorktreeSession(historyOnlyLegacy) == true")
	}
	if err := mgr.SendPromptWait(context.Background(), historyOnlyLegacy, "openai-legacy", "try write", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait on history-only legacy worktree = %v; want ErrWorktreeUnavailable", err)
	}

	// Verify zero backend calls and untouched worktree file across all legacy rejections.
	if calls.Load() != 0 {
		t.Fatalf("legacy unstamped worktree invoked backend: calls=%d", calls.Load())
	}
	if got, err := os.ReadFile(filepath.Join(wtDir, "app.txt")); err != nil || string(got) != sentinel {
		t.Fatalf("legacy rejection mutated worktree app.txt: got %q (%v); want %q", got, err, sentinel)
	}

	// 3. RebindWorktreeInstance refuses a plain non-git impostor directory.
	impostorDir := t.TempDir()
	badSess := NewDraftSession(repoDir, "openai-legacy", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	badSess.BoundWorkdir = impostorDir
	badSess.BoundRepoRoot = repoDir
	badSess.BoundIsWorktree = true
	mgr.PutSession(badSess)
	if err := mgr.RebindWorktreeInstance(badSess.ID); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("RebindWorktreeInstance on plain impostor dir = %v; want ErrWorktreeUnavailable", err)
	}

	// 4. Explicit user-confirmed RebindWorktreeInstance unlocks legacySess cleanly and persists the stamp.
	if err := mgr.RebindWorktreeInstance(legacySess.ID); err != nil {
		t.Fatalf("RebindWorktreeInstance(legacySess) failed: %v", err)
	}
	if IsLegacyUnstampedWorktreeSession(legacySess) {
		t.Fatal("expected IsLegacyUnstampedWorktreeSession(legacySess) == false after RebindWorktreeInstance")
	}
	if !legacySess.BoundIsWorktree || legacySess.BoundWorktreeGitDir != reusedGitDir ||
		legacySess.BoundWorktreeInstanceID == "" || legacySess.BoundWorktreeBranch != "feature-wt" {
		t.Fatalf("unexpected rebound session fields: isWT=%v gitDir=%q inst=%q branch=%q",
			legacySess.BoundIsWorktree, legacySess.BoundWorktreeGitDir, legacySess.BoundWorktreeInstanceID, legacySess.BoundWorktreeBranch)
	}
	reloaded, err := store.Load(repoDir, legacySess.ID)
	if err != nil {
		t.Fatalf("store.Load after RebindWorktreeInstance: %v", err)
	}
	if reloaded.BoundWorktreeInstanceID != legacySess.BoundWorktreeInstanceID || reloaded.BoundWorktreeBranch != "feature-wt" {
		t.Fatalf("RebindWorktreeInstance did not persist on disk: inst=%q branch=%q",
			reloaded.BoundWorktreeInstanceID, reloaded.BoundWorktreeBranch)
	}

	// After explicit opt-in rebind, sending succeeds inside wtDir without touching repoDir.
	if err := mgr.SendPromptWait(context.Background(), legacySess, "openai-legacy", "edit after rebind", nil); err != nil {
		t.Fatalf("SendPromptWait after RebindWorktreeInstance failed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(wtDir, "app.txt")); err != nil || string(got) != "main-original — REBOUND-OK\n" {
		t.Fatalf("rebound worktree app.txt = %q (%v); want %q", got, err, "main-original — REBOUND-OK\n")
	}
	if gotMain, err := os.ReadFile(filepath.Join(repoDir, "app.txt")); err != nil || string(gotMain) != "main-original\n" {
		t.Fatalf("main repo app.txt mutated after rebind: %q (%v)", gotMain, err)
	}
}

func TestR5QueuedPromptOnWorktreeBindingLossIsolatedAfterRebind(t *testing.T) {
	for _, asyncMode := range []bool{false, true} {
		name := "SendPromptWait"
		if asyncMode {
			name = "SendPromptAsync"
		}
		t.Run(name, func(t *testing.T) {
			repoDir, wtDir := initTestGitRepoWithWorktree(t)

			hostEng, err := engine.New(repoDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer hostEng.Close()
			hostEng.ConfigureLSPs(nil)

			store := NewSessionStore(t.TempDir())
			mgr := NewManager(hostEng, store, nil)
			defer mgr.Close()

			turn1Started := make(chan struct{})
			releaseTurn1 := make(chan struct{})
			var promptsMu sync.Mutex
			var seenPrompts []string
			var step atomic.Int32

			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				var payload struct {
					Messages []struct {
						Role    string `json:"role"`
						Content any    `json:"content"`
					} `json:"messages"`
				}
				if err := json.Unmarshal(body, &payload); err == nil {
					// Record the last user message on initial turn request (not tool-result follow-up).
					if len(payload.Messages) > 0 && payload.Messages[len(payload.Messages)-1].Role == "user" {
						if txt, ok := payload.Messages[len(payload.Messages)-1].Content.(string); ok {
							promptsMu.Lock()
							seenPrompts = append(seenPrompts, strings.TrimSpace(txt))
							promptsMu.Unlock()
						}
					}
				}
				n := step.Add(1)
				switch n {
				case 1:
					close(turn1Started)
					<-releaseTurn1
					// Attempt a write via scheduledToolService after worktree has been replaced.
					return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c_lost","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"main-original\",\"new_text\":\"STALE\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
				default:
					return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
				}
			})}

			mgr.RegisterBackend(&OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: "openai-r5-queue", BaseURL: "http://example.invalid", Model: "test"},
				Service:    hostEng,
				Broker:     mgr.Broker(),
				HTTPClient: client,
			})

			sess := NewDraftSession(repoDir, "openai-r5-queue", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
			if asyncMode {
				// Pre-bind worktree so SendPrompt routes through isolated worktree environment.
				gitDir, instID, branch, err := StampWorktreeInstanceID(wtDir, repoDir)
				if err != nil {
					t.Fatalf("StampWorktreeInstanceID: %v", err)
				}
				sess.BoundWorkdir = wtDir
				sess.BoundRepoRoot = repoDir
				sess.BoundIsWorktree = true
				sess.BoundWorktreeGitDir = gitDir
				sess.BoundWorktreeInstanceID = instID
				sess.BoundWorktreeBranch = branch
			}
			mgr.PutSession(sess)

			done1 := make(chan error, 1)
			if asyncMode {
				if err := mgr.SendPrompt(sess, "openai-r5-queue", "one", nil, false); err != nil {
					t.Fatalf("SendPrompt turn 1: %v", err)
				}
			} else {
				go func() {
					done1 <- mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-r5-queue", "one", nil, wtDir)
				}()
			}

			select {
			case <-turn1Started:
			case err := <-done1:
				t.Fatalf("turn 1 exited prematurely: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for turn 1 to start")
			}

			if !mgr.QueueFollowUp(sess.ID, "queued in original checkout") {
				t.Fatal("QueueFollowUp failed while turn 1 was running")
			}
			if got := mgr.QueuedPrompts(sess.ID); len(got) != 1 {
				t.Fatalf("expected 1 queued prompt while running, got %d", len(got))
			}

			// Replace worktree at exact same path & branch mid-turn.
			runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
			runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")
			sentinel := "main-original — NEW WT\n"
			if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte(sentinel), 0o600); err != nil {
				t.Fatal(err)
			}

			close(releaseTurn1)
			if asyncMode {
				select {
				case <-mgr.SessionExitChan(sess.ID):
				case <-time.After(10 * time.Second):
					t.Fatal("async turn 1 did not exit")
				}
			} else {
				select {
				case err := <-done1:
					if !errors.Is(err, ErrWorktreeUnavailable) {
						t.Fatalf("turn 1 err = %v; want ErrWorktreeUnavailable", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("turn 1 timed out")
				}
			}

			// Old queued prompt MUST be cleared from active queue and isolated for explicit re-confirmation.
			if got := mgr.QueuedPrompts(sess.ID); len(got) != 0 {
				t.Fatalf("expected active queued prompts empty after binding loss, got %+v", got)
			}
			reconfirm := mgr.PendingReconfirmPrompts(sess.ID)
			if len(reconfirm) != 1 || reconfirm[0] != "queued in original checkout" {
				t.Fatalf("PendingReconfirmPrompts after binding loss = %#v; want [\"queued in original checkout\"]", reconfirm)
			}

			// Rebind explicitly onto the new worktree instance, then send an explicit new prompt.
			if err := mgr.RebindWorktreeInstance(sess.ID); err != nil {
				t.Fatalf("RebindWorktreeInstance: %v", err)
			}
			if got := mgr.QueuedPrompts(sess.ID); len(got) != 0 {
				t.Fatalf("expected active queued prompts still empty after rebind, got %+v", got)
			}

			if asyncMode {
				if err := mgr.SendPrompt(sess, "openai-r5-queue", "explicit new turn", nil, false); err != nil {
					t.Fatalf("SendPrompt explicit new turn: %v", err)
				}
				select {
				case <-mgr.SessionExitChan(sess.ID):
				case <-time.After(10 * time.Second):
					t.Fatal("explicit new turn did not exit")
				}
			} else {
				if err := mgr.SendPromptWait(context.Background(), sess, "openai-r5-queue", "explicit new turn", nil); err != nil {
					t.Fatalf("SendPromptWait explicit new turn: %v", err)
				}
			}

			// Wait briefly to confirm no stray auto-dequeue fires.
			deadline := time.Now().Add(200 * time.Millisecond)
			for mgr.IsRunning(sess.ID) && time.Now().Before(deadline) {
				time.Sleep(2 * time.Millisecond)
			}

			promptsMu.Lock()
			gotPrompts := append([]string(nil), seenPrompts...)
			promptsMu.Unlock()
			if len(gotPrompts) != 2 || gotPrompts[0] != "one" || gotPrompts[1] != "explicit new turn" {
				t.Fatalf("backend received prompts = %#v; want ONLY [\"one\", \"explicit new turn\"]", gotPrompts)
			}
			if raw, err := os.ReadFile(filepath.Join(wtDir, "app.txt")); err != nil || string(raw) != sentinel {
				t.Fatalf("new worktree app.txt was unexpectedly modified: %q (%v)", raw, err)
			}

			// Isolated prompt remains retrievable as draft for explicit user re-confirmation.
			reconfirm = mgr.PendingReconfirmPrompts(sess.ID)
			if len(reconfirm) != 1 || reconfirm[0] != "queued in original checkout" {
				t.Fatalf("PendingReconfirmPrompts after new turn = %#v; want [\"queued in original checkout\"]", reconfirm)
			}
			taken := mgr.TakePendingReconfirmPrompts(sess.ID)
			if len(taken) != 1 || taken[0] != "queued in original checkout" {
				t.Fatalf("TakePendingReconfirmPrompts = %#v; want [\"queued in original checkout\"]", taken)
			}
			if left := mgr.PendingReconfirmPrompts(sess.ID); len(left) != 0 {
				t.Fatalf("PendingReconfirmPrompts after Take = %#v; want empty", left)
			}
		})
	}
}

func TestR5RebindWorktreeFailedStoreLeavesMemoryUnchanged(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	hostEng, err := engine.New(repoDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	gitDir, oldInstID, branch, err := StampWorktreeInstanceID(wtDir, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}

	// Point SessionStore baseDir at a regular file so store.Save deterministically fails
	// on macOS, Linux (even under root), and Windows.
	blockingFile := filepath.Join(t.TempDir(), "unwritable-store")
	if err := os.WriteFile(blockingFile, []byte("not-a-directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(hostEng, NewSessionStore(blockingFile), nil)
	defer mgr.Close()

	var calls atomic.Int32
	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:  config.AIProviderPreset{ID: "openai-rebind-fail", BaseURL: "http://example.invalid", Model: "test"},
		Service: hostEng,
		Broker:  mgr.Broker(),
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return sseResponse(`{"choices":[{"delta":{"content":"should not run"},"finish_reason":"stop"}]}`), nil
		})},
	})

	sess := NewDraftSession(repoDir, "openai-rebind-fail", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	sess.BoundWorkdir = wtDir
	sess.BoundRepoRoot = repoDir
	sess.BoundIsWorktree = true
	sess.BoundWorktreeGitDir = gitDir
	sess.BoundWorktreeInstanceID = oldInstID
	sess.BoundWorktreeBranch = branch
	sess.Messages = []Message{
		{ID: "u1", Role: "user", Text: "old turn", Done: true},
		{ID: "a1", Role: "assistant", Text: "old reply", Done: true},
	}
	mgr.PutSession(sess)

	epochBefore := mgr.Broker().SessionEpoch(sess.ID)

	// Recreate worktree at exact same path & branch.
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

	// RebindWorktreeInstance MUST fail because store.Save fails, leaving memory and broker untouched!
	if err := mgr.RebindWorktreeInstance(sess.ID); err == nil {
		t.Fatal("expected RebindWorktreeInstance to fail when store is unwritable")
	}

	snap, ok := mgr.SessionSnapshot(sess.ID)
	if !ok {
		t.Fatal("session disappeared after failed RebindWorktreeInstance")
	}
	if snap.BoundWorktreeInstanceID != oldInstID || sess.BoundWorktreeInstanceID != oldInstID {
		t.Fatalf("failed RebindWorktreeInstance mutated in-memory BoundWorktreeInstanceID: snap=%q sess=%q want=%q",
			snap.BoundWorktreeInstanceID, sess.BoundWorktreeInstanceID, oldInstID)
	}
	if gotEpoch := mgr.Broker().SessionEpoch(sess.ID); gotEpoch != epochBefore {
		t.Fatalf("failed RebindWorktreeInstance bumped broker epoch: got=%d want=%d", gotEpoch, epochBefore)
	}

	// Subsequent sends MUST still reject the recreated worktree!
	if err := mgr.SendPromptWait(context.Background(), sess, "openai-rebind-fail", "after failed rebind", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait after failed rebind = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPrompt(sess, "openai-rebind-fail", "after failed rebind async", nil, false); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPrompt after failed rebind = %v; want ErrWorktreeUnavailable", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("backend invoked despite failed rebind: calls=%d", calls.Load())
	}
}

func TestR5OrdinaryChatFromLinkedWorktreeStampsOnTurn1AndAllowsTurn2(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	// Open the host Engine DIRECTLY at the linked Git worktree root.
	wtEng, err := engine.New(wtDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer wtEng.Close()
	wtEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(wtEng, store, nil)
	defer mgr.Close()

	var backendCalls atomic.Int32
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		backendCalls.Add(1)
		emit(Event{Kind: EventTextDelta, Text: "ok:" + req.Prompt})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(backend)

	// 1. Brand-new empty ordinary draft session opened directly in wtDir.
	sess := NewDraftSession(wtDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)
	if IsLegacyUnstampedWorktreeSession(sess) {
		t.Fatal("brand-new empty draft session in linked worktree must NOT be classified as legacy unstamped")
	}

	// Turn 1: MUST succeed and stamp + persist BoundWorktreeInstanceID!
	if err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "turn 1", nil); err != nil {
		t.Fatalf("Turn 1 SendPromptWait in linked worktree failed: %v", err)
	}
	if backendCalls.Load() != 1 {
		t.Fatalf("after Turn 1 backendCalls = %d; want 1", backendCalls.Load())
	}
	if !sess.BoundIsWorktree || sess.BoundWorktreeInstanceID == "" || sess.BoundWorktreeGitDir == "" || sess.BoundWorktreeBranch != "feature-wt" {
		t.Fatalf("Turn 1 did not stamp worktree identity on session: isWT=%v inst=%q gitDir=%q branch=%q",
			sess.BoundIsWorktree, sess.BoundWorktreeInstanceID, sess.BoundWorktreeGitDir, sess.BoundWorktreeBranch)
	}
	if !sameCanonicalWorkspaceDir(sess.BoundWorkdir, wtDir) || !sameCanonicalWorkspaceDir(sess.BoundRepoRoot, repoDir) {
		t.Fatalf("Turn 1 bound paths mismatch: workdir=%q (want ~%q) repo=%q (want ~%q)",
			sess.BoundWorkdir, wtDir, sess.BoundRepoRoot, repoDir)
	}
	reloaded, err := store.Load(wtDir, sess.ID)
	if err != nil {
		t.Fatalf("store.Load after Turn 1: %v", err)
	}
	if reloaded.BoundWorktreeInstanceID != sess.BoundWorktreeInstanceID || !reloaded.BoundIsWorktree {
		t.Fatalf("Turn 1 did not persist worktree instance ID on disk: reloaded=%+v", reloaded)
	}
	if IsLegacyUnstampedWorktreeSession(reloaded) {
		t.Fatal("stamped session after Turn 1 must NOT be flagged as legacy unstamped")
	}

	// Turn 2: MUST pass VerifyWorktreeInstanceStrict and succeed cleanly!
	if err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "turn 2", nil); err != nil {
		t.Fatalf("Turn 2 SendPromptWait in linked worktree failed: %v", err)
	}
	if backendCalls.Load() != 2 {
		t.Fatalf("after Turn 2 backendCalls = %d; want 2", backendCalls.Load())
	}

	// Pre-existing historical unstamped session (len(Messages) > 0, empty BoundWorktreeInstanceID)
	// MUST STILL fail closed with ErrWorktreeUnavailable!
	legacyHist := NewDraftSession(wtDir, backend.ID(), backend.Kind(), "", ModeAgent, ApprovalAuto)
	legacyHist.Messages = []Message{
		{ID: "u0", Role: "user", Text: "historical", Done: true},
		{ID: "a0", Role: "assistant", Text: "historical reply", Done: true},
	}
	mgr.PutSession(legacyHist)
	if !IsLegacyUnstampedWorktreeSession(legacyHist) {
		t.Fatal("historical unstamped session in linked worktree must be flagged as legacy")
	}
	if err := mgr.SendPromptWait(context.Background(), legacyHist, backend.ID(), "blocked historical", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait on historical unstamped session = %v; want ErrWorktreeUnavailable", err)
	}
	if backendCalls.Load() != 2 {
		t.Fatalf("historical unstamped session invoked backend: calls=%d", backendCalls.Load())
	}

	// Turn 3 after recreating wtDir at the EXACT SAME path and branch -> MUST block!
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")
	if err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "turn 3 after recreate", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("Turn 3 SendPromptWait after recreating worktree = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPrompt(sess, backend.ID(), "turn 3 async after recreate", nil, false); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("Turn 3 SendPrompt after recreating worktree = %v; want ErrWorktreeUnavailable", err)
	}
	if backendCalls.Load() != 2 {
		t.Fatalf("Turn 3 after worktree recreation invoked backend: calls=%d", backendCalls.Load())
	}
}

func TestR6RebindWithCommitHookFailureRollsBackSessionStoreAndMemory(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	// Capture original gitDir before recreating at the exact same path & branch.
	origGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity: %v", err)
	}
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

	hostEng, err := engine.New(repoDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	var notifyCount atomic.Int32
	mgr := NewManager(hostEng, store, func() { notifyCount.Add(1) })
	defer mgr.Close()

	var calls atomic.Int32
	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:  config.AIProviderPreset{ID: "openai-r6-rebind", BaseURL: "http://example.invalid", Model: "test"},
		Service: hostEng,
		Broker:  mgr.Broker(),
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return sseResponse(`{"choices":[{"delta":{"content":"rebound ok"},"finish_reason":"stop"}]}`), nil
		})},
	})

	legacySess := NewDraftSession(repoDir, "openai-r6-rebind", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	legacySess.BoundWorkdir = wtDir
	legacySess.BoundRepoRoot = repoDir
	legacySess.BoundIsWorktree = true
	legacySess.BoundWorktreeGitDir = origGitDir
	legacySess.BoundWorktreeBranch = "feature-wt"
	legacySess.BoundWorktreeInstanceID = "" // legacy unstamped
	legacySess.Messages = []Message{
		{ID: "u0", Role: "user", Text: "legacy prompt", Done: true},
		{ID: "a0", Role: "assistant", Text: "legacy reply", Done: true},
	}
	if err := store.Save(legacySess); err != nil {
		t.Fatalf("store.Save legacySess: %v", err)
	}
	mgr.PutSession(legacySess)

	notifyCount.Store(0)
	epochBefore := mgr.Broker().SessionEpoch(legacySess.ID)

	// 1. PrepareWorktreeRebind returns preview without mutating memory, store, broker, or notifying.
	preview, err := mgr.PrepareWorktreeRebind(legacySess.ID)
	if err != nil {
		t.Fatalf("PrepareWorktreeRebind: %v", err)
	}
	if preview == nil || preview.SessionID != legacySess.ID || preview.WorktreeInstanceID == "" ||
		preview.WorktreeBranch != "feature-wt" || preview.PrevInstanceID != "" ||
		!sameCanonicalWorkspaceDir(preview.Workdir, wtDir) {
		t.Fatalf("unexpected WorktreeRebindPreview: %+v", preview)
	}
	if legacySess.BoundWorktreeInstanceID != "" {
		t.Fatalf("PrepareWorktreeRebind mutated in-memory BoundWorktreeInstanceID: %q", legacySess.BoundWorktreeInstanceID)
	}
	if diskAfterPrep, err := store.Load(repoDir, legacySess.ID); err != nil || diskAfterPrep.BoundWorktreeInstanceID != "" {
		t.Fatalf("PrepareWorktreeRebind mutated disk session: err=%v inst=%q", err, diskAfterPrep.BoundWorktreeInstanceID)
	}
	if notifyCount.Load() != 0 {
		t.Fatalf("PrepareWorktreeRebind unexpectedly called notify (%d times)", notifyCount.Load())
	}

	// 2. commitHook failure (simulating Hub targets.json write error or RunID switch) MUST roll back SessionStore
	//    and leave in-memory Session, broker epoch, and listeners completely untouched.
	hubErr := errors.New("hub targets.json write failed")
	hookCalled := false
	err = mgr.RebindWorktreeInstanceWithCommit(legacySess.ID, preview.WorktreeInstanceID, func(p WorktreeRebindPreview) error {
		hookCalled = true
		if p.WorktreeInstanceID != preview.WorktreeInstanceID || p.WorktreeBranch != "feature-wt" {
			t.Errorf("commitHook received mismatched preview: %+v (want inst=%q)", p, preview.WorktreeInstanceID)
		}
		// Memory and notify MUST NOT be committed before commitHook succeeds.
		if snap, ok := mgr.SessionSnapshot(legacySess.ID); !ok || snap.BoundWorktreeInstanceID != "" {
			t.Errorf("memory mutated before commitHook completed: ok=%v inst=%q", ok, snap.BoundWorktreeInstanceID)
		}
		if notifyCount.Load() != 0 {
			t.Errorf("notify called before commitHook completed: count=%d", notifyCount.Load())
		}
		return hubErr
	})
	if !errors.Is(err, hubErr) {
		t.Fatalf("RebindWorktreeInstanceWithCommit = %v; want %v", err, hubErr)
	}
	if !hookCalled {
		t.Fatal("expected commitHook to be invoked")
	}
	if snap, ok := mgr.SessionSnapshot(legacySess.ID); !ok || snap.BoundWorktreeInstanceID != "" || legacySess.BoundWorktreeInstanceID != "" {
		t.Fatalf("memory was mutated after failed commitHook: ok=%v snap=%q sess=%q", ok, snap.BoundWorktreeInstanceID, legacySess.BoundWorktreeInstanceID)
	}
	diskAfterFail, err := store.Load(repoDir, legacySess.ID)
	if err != nil {
		t.Fatalf("store.Load after failed commitHook: %v", err)
	}
	if diskAfterFail.BoundWorktreeInstanceID != "" {
		t.Fatalf("SessionStore was NOT rolled back after failed commitHook: disk inst=%q; want empty", diskAfterFail.BoundWorktreeInstanceID)
	}
	if notifyCount.Load() != 0 {
		t.Fatalf("notify was called on failed commitHook: count=%d", notifyCount.Load())
	}
	if gotEpoch := mgr.Broker().SessionEpoch(legacySess.ID); gotEpoch != epochBefore {
		t.Fatalf("broker epoch changed on failed commitHook: got=%d want=%d", gotEpoch, epochBefore)
	}

	// Subsequent sends MUST still be rejected with ErrWorktreeUnavailable!
	if err := mgr.SendPromptWait(context.Background(), legacySess, "openai-r6-rebind", "after failed hub rebind", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait after failed commitHook = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPrompt(legacySess, "openai-r6-rebind", "after failed hub rebind async", nil, false); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPrompt after failed commitHook = %v; want ErrWorktreeUnavailable", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("backend invoked despite failed rebind commitHook: calls=%d", calls.Load())
	}

	// 3. Unstored non-draft session rolled back cleanly (staged file deleted) when commitHook fails.
	unstoredSess := NewDraftSession(repoDir, "openai-r6-rebind", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	unstoredSess.BoundWorkdir = wtDir
	unstoredSess.BoundRepoRoot = repoDir
	unstoredSess.BoundIsWorktree = true
	unstoredSess.BoundWorktreeGitDir = origGitDir
	unstoredSess.BoundWorktreeBranch = "feature-wt"
	unstoredSess.Messages = []Message{
		{ID: "u-un", Role: "user", Text: "unstored", Done: true},
		{ID: "a-un", Role: "assistant", Text: "reply", Done: true},
	}
	mgr.PutSession(unstoredSess)
	if err := mgr.RebindWorktreeInstanceWithCommit(unstoredSess.ID, preview.WorktreeInstanceID, func(WorktreeRebindPreview) error {
		return hubErr
	}); !errors.Is(err, hubErr) {
		t.Fatalf("unstored RebindWorktreeInstanceWithCommit = %v; want %v", err, hubErr)
	}
	if stored := store.loadByID(unstoredSess.ID); stored != nil {
		t.Fatalf("staged file for previously unstored session was not deleted on rollback: %+v", stored)
	}
	if unstoredSess.BoundWorktreeInstanceID != "" {
		t.Fatalf("unstored session memory mutated on rollback: %q", unstoredSess.BoundWorktreeInstanceID)
	}

	// 4. Stale expectedInstanceID (worktree replaced between prepare and confirm) fails without calling commitHook.
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")
	staleHookCalled := false
	if err := mgr.RebindWorktreeInstanceWithCommit(legacySess.ID, preview.WorktreeInstanceID, func(WorktreeRebindPreview) error {
		staleHookCalled = true
		return nil
	}); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("stale expectedInstanceID rebind = %v; want ErrWorktreeUnavailable", err)
	}
	if staleHookCalled {
		t.Fatal("commitHook must NOT be called when expectedInstanceID no longer matches")
	}

	// 5. Re-preparing and committing with succeeding commitHook persists both memory and disk and unlocks sends.
	preview2, err := mgr.PrepareWorktreeRebind(legacySess.ID)
	if err != nil {
		t.Fatalf("PrepareWorktreeRebind #2: %v", err)
	}
	if preview2.WorktreeInstanceID == "" || preview2.WorktreeInstanceID == preview.WorktreeInstanceID {
		t.Fatalf("expected fresh instance ID after recreate: prev=%q new=%q", preview.WorktreeInstanceID, preview2.WorktreeInstanceID)
	}
	if err := mgr.RebindWorktreeInstanceWithCommit(legacySess.ID, preview2.WorktreeInstanceID, func(p WorktreeRebindPreview) error {
		if p.WorktreeInstanceID != preview2.WorktreeInstanceID {
			return fmt.Errorf("unexpected preview instance %q", p.WorktreeInstanceID)
		}
		return nil
	}); err != nil {
		t.Fatalf("RebindWorktreeInstanceWithCommit #2 failed: %v", err)
	}
	if legacySess.BoundWorktreeInstanceID != preview2.WorktreeInstanceID {
		t.Fatalf("memory BoundWorktreeInstanceID = %q; want %q", legacySess.BoundWorktreeInstanceID, preview2.WorktreeInstanceID)
	}
	if reloaded, err := store.Load(repoDir, legacySess.ID); err != nil || reloaded.BoundWorktreeInstanceID != preview2.WorktreeInstanceID {
		t.Fatalf("disk BoundWorktreeInstanceID = %q (%v); want %q", reloaded.BoundWorktreeInstanceID, err, preview2.WorktreeInstanceID)
	}
	if notifyCount.Load() == 0 {
		t.Fatal("expected notify after successful RebindWorktreeInstanceWithCommit")
	}
	if gotEpoch := mgr.Broker().SessionEpoch(legacySess.ID); gotEpoch <= epochBefore {
		t.Fatalf("expected broker epoch to advance after successful rebind: before=%d after=%d", epochBefore, gotEpoch)
	}
	if err := mgr.SendPromptWait(context.Background(), legacySess, "openai-r6-rebind", "after successful rebind", nil); err != nil {
		t.Fatalf("SendPromptWait after successful rebind: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 backend call after successful rebind, got %d", calls.Load())
	}
}

func TestR6HostRootLinkedWorktreeToolRefusesWriteAfterMidTurnMove(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)
	movedDir := filepath.Join(filepath.Dir(wtDir), "wt-moved-r6")

	if err := os.WriteFile(filepath.Join(wtDir, "value.txt"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wtDir, "add", "value.txt")
	runTestGit(t, wtDir, "commit", "-m", "add value.txt")

	// Open the host window Engine DIRECTLY on the linked worktree root.
	wtEng, err := engine.New(wtDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer wtEng.Close()
	wtEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(wtEng, store, nil)
	defer mgr.Close()

	turn2Paused := make(chan struct{})
	releaseTurn2 := make(chan struct{})
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		writeSSE := func(data string) {
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
			if flusher != nil {
				flusher.Flush()
			}
		}
		switch reqCount.Add(1) {
		case 1:
			// Turn 1: confirm initial stamp on host-root linked worktree.
			writeSSE(`{"choices":[{"delta":{"content":"turn 1 ok"},"finish_reason":"stop"}]}`)
		case 2:
			// Turn 2: pause while the worktree is moved and replaced at the exact same path,
			// then return an editor_edit tool call under ApprovalAuto.
			close(turn2Paused)
			<-releaseTurn2
			writeSSE(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"call_host_wt_edit","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"auto-edit\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`)
		default:
			writeSSE(`{"choices":[{"delta":{"content":"turn 2 finished"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()

	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-host-wt", BaseURL: srv.URL, Model: "test"},
		Service:    wtEng,
		Broker:     mgr.Broker(),
		HTTPClient: srv.Client(),
	})

	sess := NewDraftSession(wtDir, "openai-host-wt", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	// Turn 1 stamps the linked worktree instance ID onto the session.
	if err := mgr.SendPromptWait(context.Background(), sess, "openai-host-wt", "turn 1", nil); err != nil {
		t.Fatalf("Turn 1 SendPromptWait failed: %v", err)
	}
	if !sess.BoundIsWorktree || sess.BoundWorktreeInstanceID == "" || sess.BoundWorktreeGitDir == "" {
		t.Fatalf("Turn 1 failed to stamp host-root linked worktree: isWT=%v inst=%q gitDir=%q",
			sess.BoundIsWorktree, sess.BoundWorktreeInstanceID, sess.BoundWorktreeGitDir)
	}
	epochBefore := mgr.Broker().SessionEpoch(sess.ID)

	// Turn 2 starts on the verified host-root linked worktree and pauses in the model HTTP handler.
	done2 := make(chan error, 1)
	go func() {
		done2 <- mgr.SendPromptWait(context.Background(), sess, "openai-host-wt", "edit value.txt", nil)
	}()

	select {
	case <-turn2Paused:
	case err := <-done2:
		t.Fatalf("Turn 2 exited before pausing: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Turn 2 mock model request")
	}

	// Queue a follow-up with attachment before the worktree changes.
	att := ContextAttachment{Kind: "file", Label: "value.txt", Path: "value.txt", Content: "old\n"}
	if !mgr.QueueFollowUp(sess.ID, "follow-up queued before move", att) {
		t.Fatal("QueueFollowUp failed during Turn 2")
	}

	// Move original worktree away and create a different-branch, different-instance worktree at the exact same path.
	runTestGit(t, repoDir, "worktree", "move", wtDir, movedDir)
	runTestGit(t, repoDir, "worktree", "add", "-b", "replacement-branch", wtDir, "HEAD")
	if err := os.WriteFile(filepath.Join(wtDir, "value.txt"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	close(releaseTurn2)

	var turn2Err error
	select {
	case turn2Err = <-done2:
	case <-time.After(10 * time.Second):
		t.Fatal("Turn 2 timed out after release")
	}
	if !errors.Is(turn2Err, ErrWorktreeUnavailable) {
		t.Fatalf("Turn 2 after mid-turn worktree move = %v; want ErrWorktreeUnavailable", turn2Err)
	}

	// Replacement worktree and moved original worktree must BOTH remain completely untouched.
	if gotNew, err := os.ReadFile(filepath.Join(wtDir, "value.txt")); err != nil || string(gotNew) != "old\n" {
		t.Fatalf("replacement worktree value.txt was mutated: got %q (%v); want %q", gotNew, err, "old\n")
	}
	if gotOld, err := os.ReadFile(filepath.Join(movedDir, "value.txt")); err != nil || string(gotOld) != "old\n" {
		t.Fatalf("moved original worktree value.txt was mutated: got %q (%v); want %q", gotOld, err, "old\n")
	}

	// Session approvals must have been cleared (epoch advanced) and queued follow-up isolated with attachment intact.
	if gotEpoch := mgr.Broker().SessionEpoch(sess.ID); gotEpoch <= epochBefore {
		t.Fatalf("expected session approval epoch to advance on worktree mismatch: before=%d after=%d", epochBefore, gotEpoch)
	}
	if gotQueued := mgr.QueuedPrompts(sess.ID); len(gotQueued) != 0 {
		t.Fatalf("expected active queue empty after worktree mismatch, got %+v", gotQueued)
	}
	reconfirm := mgr.PendingReconfirmEntries(sess.ID)
	if len(reconfirm) != 1 || reconfirm[0].Text != "follow-up queued before move" || len(reconfirm[0].Attachments) != 1 || reconfirm[0].Attachments[0].Path != "value.txt" {
		t.Fatalf("expected queued follow-up + attachment isolated for reconfirm, got %+v", reconfirm)
	}

	// Host Engine must NOT have been closed by the non-isolated host-root guard environment.
	if roots := wtEng.WorkspaceRoots(); len(roots) == 0 {
		t.Fatal("host engine workspace roots unexpectedly empty after guarded turn closed")
	}
}

func TestR6BeforeDequeueHookBlocksInlineFollowUpAndSteerPreservingAttachments(t *testing.T) {
	t.Run("BlockingInlineFollowUp", func(t *testing.T) {
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		var blocked atomic.Bool
		mgr.SetBeforeDequeueHook(func(sessionID string) error {
			if blocked.Load() {
				return errors.New("window lost ownership")
			}
			return nil
		})

		backend := &closeTestBackend{
			id:      "fake-inline",
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptWait(context.Background(), sess, backend.ID(), "turn 1", nil)
		}()
		select {
		case <-backend.started:
		case <-time.After(5 * time.Second):
			t.Fatal("turn 1 did not start")
		}

		att := ContextAttachment{Kind: "file", Label: "main.go", Path: "main.go", Content: "package main\n"}
		if !mgr.QueueFollowUp(sess.ID, "queued follow-up after ownership loss", att) {
			t.Fatal("QueueFollowUp failed")
		}
		if got := mgr.QueuedPrompts(sess.ID); len(got) != 1 {
			t.Fatalf("expected 1 queued prompt, got %d", len(got))
		}

		// Simulate ownership transfer before Turn 1 finishes.
		blocked.Store(true)
		close(backend.release)

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("SendPromptWait returned unexpected error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SendPromptWait did not finish")
		}

		if got := backend.runCount.Load(); got != 1 {
			t.Fatalf("backend called %d times; want 1 (blocked inline follow-up must not execute)", got)
		}
		if got := mgr.QueuedPrompts(sess.ID); len(got) != 0 {
			t.Fatalf("expected active queue empty, got %+v", got)
		}
		entries := mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 || entries[0].Text != "queued follow-up after ownership loss" ||
			len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Path != "main.go" ||
			entries[0].Attachments[0].Content != "package main\n" {
			t.Fatalf("PendingReconfirmEntries = %+v; want 1 entry preserving text + attachment", entries)
		}
	})

	t.Run("MidTurnDrainSteerAndAsyncDequeue", func(t *testing.T) {
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		var blocked atomic.Bool
		mgr.SetBeforeDequeueHook(func(sessionID string) error {
			if blocked.Load() {
				return errors.New("window lost ownership")
			}
			return nil
		})

		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		var steerDrained atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			if calls.Add(1) == 1 {
				close(started)
				<-release
				if req.DrainSteer != nil {
					if items := req.DrainSteer(); len(items) > 0 {
						steerDrained.Add(int32(len(items)))
					}
				}
			}
			emit(Event{Kind: EventTextDelta, Text: "ok"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		if err := mgr.SendPrompt(sess, backend.ID(), "turn 1 async", nil, false); err != nil {
			t.Fatalf("SendPrompt: %v", err)
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("async turn 1 did not start")
		}

		att := ContextAttachment{Kind: "file", Label: "steer.go", Path: "steer.go", Content: "package steer\n"}
		if !mgr.QueueFollowUp(sess.ID, "mid-turn steer after handoff", att) {
			t.Fatal("QueueFollowUp failed")
		}

		blocked.Store(true)
		close(release)

		select {
		case <-mgr.SessionExitChan(sess.ID):
		case <-time.After(5 * time.Second):
			t.Fatal("async turn 1 did not exit")
		}

		if steerDrained.Load() != 0 {
			t.Fatalf("DrainSteer returned %d items despite beforeDequeueHook rejection; want 0", steerDrained.Load())
		}
		if calls.Load() != 1 {
			t.Fatalf("backend called %d times; want 1", calls.Load())
		}
		if got := mgr.QueuedPrompts(sess.ID); len(got) != 0 {
			t.Fatalf("expected active queue empty, got %+v", got)
		}
		entries := mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 || entries[0].Text != "mid-turn steer after handoff" ||
			len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Path != "steer.go" {
			t.Fatalf("PendingReconfirmEntries after blocked DrainSteer = %+v; want 1 entry with attachment", entries)
		}
	})

	t.Run("AllowedFollowUpRunsNormally", func(t *testing.T) {
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		mgr.SetBeforeDequeueHook(func(sessionID string) error { return nil })

		backend := &closeTestBackend{
			id:      "fake-allow",
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptWait(context.Background(), sess, backend.ID(), "turn 1", nil)
		}()
		<-backend.started
		if !mgr.QueueFollowUp(sess.ID, "turn 2 allowed") {
			t.Fatal("QueueFollowUp failed")
		}
		close(backend.release)
		if err := <-done; err != nil {
			t.Fatalf("SendPromptWait: %v", err)
		}
		if got := backend.runCount.Load(); got != 2 {
			t.Fatalf("expected 2 turns when hook allows dequeue, got %d", got)
		}
		if entries := mgr.PendingReconfirmEntries(sess.ID); len(entries) != 0 {
			t.Fatalf("expected no pending reconfirm entries when allowed, got %+v", entries)
		}
	})
}

func TestR6PendingReconfirmEntriesNonDestructiveWithAttachments(t *testing.T) {
	ws := t.TempDir()
	var notifyCount atomic.Int32
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), func() { notifyCount.Add(1) })
	defer mgr.Close()

	mgr.SetBeforeDequeueHook(func(sessionID string) error {
		return errors.New("require reconfirm")
	})

	backend := &closeTestBackend{
		id:      "fake-reconfirm",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	mgr.RegisterBackend(backend)

	sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	done := make(chan error, 1)
	go func() {
		done <- mgr.SendPromptWait(context.Background(), sess, backend.ID(), "initial", nil)
	}()
	<-backend.started

	att1 := ContextAttachment{Kind: "file", Label: "one.go", Path: "one.go", Content: "one"}
	att2 := ContextAttachment{Kind: "file", Label: "two.go", Path: "two.go", Content: "two"}
	if !mgr.QueueFollowUp(sess.ID, "first isolated", att1) {
		t.Fatal("QueueFollowUp 1 failed")
	}
	if !mgr.QueueFollowUp(sess.ID, "second isolated", att2) {
		t.Fatal("QueueFollowUp 2 failed")
	}
	close(backend.release)
	if err := <-done; err != nil {
		t.Fatalf("SendPromptWait: %v", err)
	}

	// Non-destructive read #1 and #2 return identical full entries with deep-copied Attachments.
	firstRead := mgr.PendingReconfirmEntries(sess.ID)
	if len(firstRead) != 2 ||
		firstRead[0].Text != "first isolated" || len(firstRead[0].Attachments) != 1 || firstRead[0].Attachments[0].Path != "one.go" ||
		firstRead[1].Text != "second isolated" || len(firstRead[1].Attachments) != 1 || firstRead[1].Attachments[0].Path != "two.go" {
		t.Fatalf("unexpected first PendingReconfirmEntries: %+v", firstRead)
	}
	// Mutating returned slice/attachments must not corrupt stored state.
	firstRead[0].Text = "mutated"
	firstRead[0].Attachments[0].Path = "mutated.go"

	secondRead := mgr.PendingReconfirmEntries(sess.ID)
	if len(secondRead) != 2 || secondRead[0].Text != "first isolated" || secondRead[0].Attachments[0].Path != "one.go" {
		t.Fatalf("PendingReconfirmEntries was destructive or shared backing storage: %+v", secondRead)
	}

	// Out-of-bounds indices return false without altering state.
	if _, ok := mgr.RemovePendingReconfirmEntry(sess.ID, -1); ok {
		t.Fatal("RemovePendingReconfirmEntry(-1) should return false")
	}
	if _, ok := mgr.RemovePendingReconfirmEntry(sess.ID, 5); ok {
		t.Fatal("RemovePendingReconfirmEntry(5) should return false")
	}

	// Remove ONLY index 0 -> entry 1 remains intact.
	notifyCount.Store(0)
	removed, ok := mgr.RemovePendingReconfirmEntry(sess.ID, 0)
	if !ok || removed.Text != "first isolated" || len(removed.Attachments) != 1 || removed.Attachments[0].Path != "one.go" {
		t.Fatalf("RemovePendingReconfirmEntry(0) = (%+v, %v)", removed, ok)
	}
	if notifyCount.Load() == 0 {
		t.Fatal("expected notify after RemovePendingReconfirmEntry")
	}

	remaining := mgr.PendingReconfirmEntries(sess.ID)
	if len(remaining) != 1 || remaining[0].Text != "second isolated" || len(remaining[0].Attachments) != 1 || remaining[0].Attachments[0].Path != "two.go" {
		t.Fatalf("remaining PendingReconfirmEntries after removing index 0 = %+v", remaining)
	}

	// ClearPendingReconfirmEntries removes remaining entries and notifies.
	notifyCount.Store(0)
	mgr.ClearPendingReconfirmEntries(sess.ID)
	if notifyCount.Load() == 0 {
		t.Fatal("expected notify after ClearPendingReconfirmEntries")
	}
	if got := mgr.PendingReconfirmEntries(sess.ID); len(got) != 0 {
		t.Fatalf("expected empty PendingReconfirmEntries after Clear, got %+v", got)
	}
}

func TestR7RebindConcurrentUpdateSessionPreservesTitleOnMemoryDiskAndHub(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	origGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity: %v", err)
	}
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

	hostEng, err := engine.New(repoDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	storeDir := t.TempDir()
	store := NewSessionStore(storeDir)
	mgr := NewManager(hostEng, store, nil)
	defer mgr.Close()

	hub := NewHub("")
	sess := NewDraftSession(repoDir, "openai-r7", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	sess.Title = "新对话"
	sess.TargetID = "tgt-r7-save"
	sess.BoundWorkdir = wtDir
	sess.BoundRepoRoot = repoDir
	sess.BoundIsWorktree = true
	sess.BoundWorktreeGitDir = origGitDir
	sess.BoundWorktreeBranch = "feature-wt"
	sess.BoundWorktreeInstanceID = ""
	sess.Messages = []Message{
		{ID: "u0", Role: "user", Text: "prior", Done: true},
		{ID: "a0", Role: "assistant", Text: "reply", Done: true},
	}
	if err := store.Save(sess); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	mgr.PutSession(sess)

	initialTarget := &TargetSpec{
		TargetID:        sess.TargetID,
		RunID:           "run-1",
		SessionID:       sess.ID,
		RepoCanonicalID: repoDir,
		Workdir:         wtDir,
		Branch:          "feature-wt",
		WorktreeGitDir:  origGitDir,
		Availability:    AvailAvailable,
		Version:         1,
	}
	if err := hub.UpsertTargetErr(initialTarget); err != nil {
		t.Fatalf("hub.UpsertTargetErr: %v", err)
	}

	preview, err := mgr.PrepareWorktreeRebind(sess.ID)
	if err != nil {
		t.Fatalf("PrepareWorktreeRebind: %v", err)
	}

	// P0-2 expectation checks: mismatched GitDir, mismatched Branch, and detached HEAD pin on non-detached branch MUST fail closed before commitHook.
	for _, tc := range []struct {
		name string
		exp  WorktreeRebindExpectation
	}{
		{
			name: "GitDirMismatch",
			exp: WorktreeRebindExpectation{
				InstanceID: preview.WorktreeInstanceID,
				GitDir:     filepath.Join(repoDir, ".git", "worktrees", "other"),
				Branch:     preview.WorktreeBranch,
				HasBranch:  true,
			},
		},
		{
			name: "BranchMismatch",
			exp: WorktreeRebindExpectation{
				InstanceID: preview.WorktreeInstanceID,
				GitDir:     preview.WorktreeGitDir,
				Branch:     "other-branch",
				HasBranch:  true,
			},
		},
		{
			name: "DetachedPinOnNamedBranch",
			exp: WorktreeRebindExpectation{
				InstanceID: preview.WorktreeInstanceID,
				GitDir:     preview.WorktreeGitDir,
				Branch:     "",
				HasBranch:  true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			err := mgr.RebindWorktreeInstanceTx(sess.ID, tc.exp, func(WorktreeRebindPreview) error {
				called = true
				return nil
			}, nil)
			if !errors.Is(err, ErrWorktreeUnavailable) {
				t.Fatalf("RebindWorktreeInstanceTx(%s) = %v; want ErrWorktreeUnavailable", tc.name, err)
			}
			if called {
				t.Fatalf("commitHook ran despite %s mismatch", tc.name)
			}
		})
	}

	// Simulate Hub CAS commit synchronously notifying a subscriber that calls mgr.UpdateSession to edit Title.
	var titleEdited atomic.Bool
	unsub := hub.Subscribe(func() {
		if cur := hub.Target(sess.TargetID); cur != nil && cur.WorktreeInstanceID == preview.WorktreeInstanceID {
			if titleEdited.CompareAndSwap(false, true) {
				mgr.UpdateSession(sess.ID, func(s *Session) {
					s.Title = "concurrent title"
				})
			}
		}
	})
	defer unsub()

	var commitRan atomic.Bool
	var rollbackRan atomic.Bool
	err = mgr.RebindWorktreeInstanceTx(sess.ID, WorktreeRebindExpectation{
		InstanceID: preview.WorktreeInstanceID,
		GitDir:     preview.WorktreeGitDir,
		Branch:     preview.WorktreeBranch,
		HasBranch:  true,
	}, func(p WorktreeRebindPreview) error {
		commitRan.Store(true)
		cur := hub.Target(sess.TargetID)
		updated := cur.Clone()
		updated.WorktreeGitDir = p.WorktreeGitDir
		updated.WorktreeInstanceID = p.WorktreeInstanceID
		updated.Branch = p.WorktreeBranch
		updated.Version = cur.Version + 1
		return hub.UpsertTargetCASRun(updated, cur.RunID, cur.Version)
	}, func() error {
		rollbackRan.Store(true)
		return nil
	})
	if err != nil {
		t.Fatalf("RebindWorktreeInstanceTx failed: %v", err)
	}
	if !commitRan.Load() || !titleEdited.Load() {
		t.Fatalf("expected commitHook and concurrent UpdateSession to run: commitRan=%v titleEdited=%v", commitRan.Load(), titleEdited.Load())
	}
	if rollbackRan.Load() {
		t.Fatal("rollbackHook unexpectedly ran on successful rebind")
	}

	// Verify memory, reloaded disk session, and Hub all agree on BOTH new instance ID AND concurrent title!
	memSnap, ok := mgr.SessionSnapshot(sess.ID)
	if !ok {
		t.Fatal("session missing from manager memory")
	}
	if memSnap.BoundWorktreeInstanceID != preview.WorktreeInstanceID || memSnap.Title != "concurrent title" {
		t.Fatalf("memory mismatch: inst=%q (want %q), title=%q (want %q)",
			memSnap.BoundWorktreeInstanceID, preview.WorktreeInstanceID, memSnap.Title, "concurrent title")
	}
	diskSnap, err := store.Load(repoDir, sess.ID)
	if err != nil {
		t.Fatalf("store.Load after rebind: %v", err)
	}
	if diskSnap.BoundWorktreeInstanceID != preview.WorktreeInstanceID || diskSnap.Title != "concurrent title" {
		t.Fatalf("disk mismatch: inst=%q (want %q), title=%q (want %q)",
			diskSnap.BoundWorktreeInstanceID, preview.WorktreeInstanceID, diskSnap.Title, "concurrent title")
	}
	hubTarget := hub.Target(sess.TargetID)
	if hubTarget == nil || hubTarget.WorktreeInstanceID != preview.WorktreeInstanceID {
		t.Fatalf("hub target mismatch: %+v (want inst=%q)", hubTarget, preview.WorktreeInstanceID)
	}

	// Also verify detached HEAD pinning (HasBranch: true, Branch: "") works when worktree is detached.
	runTestGit(t, wtDir, "checkout", "--detach", "HEAD")
	detPreview, err := mgr.PrepareWorktreeRebind(sess.ID)
	if err != nil {
		t.Fatalf("PrepareWorktreeRebind detached: %v", err)
	}
	if detPreview.WorktreeBranch != "" {
		t.Fatalf("expected empty branch on detached HEAD, got %q", detPreview.WorktreeBranch)
	}
	if err := mgr.RebindWorktreeInstanceTx(sess.ID, WorktreeRebindExpectation{
		InstanceID: detPreview.WorktreeInstanceID,
		GitDir:     detPreview.WorktreeGitDir,
		Branch:     "",
		HasBranch:  true,
	}, nil, nil); err != nil {
		t.Fatalf("RebindWorktreeInstanceTx on detached HEAD failed: %v", err)
	}
}

func TestR7RebindRejectedAfterPutSessionPreservesConcurrentDiskTitle(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	origGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity: %v", err)
	}
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

	hostEng, err := engine.New(repoDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	storeDir := t.TempDir()
	store := NewSessionStore(storeDir)
	mgr := NewManager(hostEng, store, nil)
	defer mgr.Close()

	hub := NewHub("")
	sess := NewDraftSession(repoDir, "openai-r7-put", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	sess.Title = "新对话"
	sess.TargetID = "tgt-r7-put"
	sess.BoundWorkdir = wtDir
	sess.BoundRepoRoot = repoDir
	sess.BoundIsWorktree = true
	sess.BoundWorktreeGitDir = origGitDir
	sess.BoundWorktreeBranch = "feature-wt"
	sess.BoundWorktreeInstanceID = ""
	sess.Messages = []Message{
		{ID: "u0", Role: "user", Text: "prior", Done: true},
		{ID: "a0", Role: "assistant", Text: "reply", Done: true},
	}
	if err := store.Save(sess); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	mgr.PutSession(sess)

	initialTarget := &TargetSpec{
		TargetID:        sess.TargetID,
		RunID:           "run-1",
		SessionID:       sess.ID,
		RepoCanonicalID: repoDir,
		Workdir:         wtDir,
		Branch:          "feature-wt",
		WorktreeGitDir:  origGitDir,
		Availability:    AvailAvailable,
		Version:         1,
	}
	if err := hub.UpsertTargetErr(initialTarget); err != nil {
		t.Fatalf("hub.UpsertTargetErr: %v", err)
	}

	preview, err := mgr.PrepareWorktreeRebind(sess.ID)
	if err != nil {
		t.Fatalf("PrepareWorktreeRebind: %v", err)
	}

	var committedBefore *TargetSpec
	var committedVer int64
	var rollbackCalled atomic.Bool

	err = mgr.RebindWorktreeInstanceTx(sess.ID, WorktreeRebindExpectation{
		InstanceID: preview.WorktreeInstanceID,
		GitDir:     preview.WorktreeGitDir,
		Branch:     preview.WorktreeBranch,
		HasBranch:  true,
	}, func(p WorktreeRebindPreview) error {
		cur := hub.Target(sess.TargetID)
		committedBefore = cur.Clone()
		updated := cur.Clone()
		updated.WorktreeGitDir = p.WorktreeGitDir
		updated.WorktreeInstanceID = p.WorktreeInstanceID
		updated.Branch = p.WorktreeBranch
		updated.Version = cur.Version + 1
		if err := hub.UpsertTargetCASRun(updated, cur.RunID, cur.Version); err != nil {
			return err
		}
		committedVer = updated.Version

		// Concurrent title save followed by PutSession replacing the session pointer during commitHook.
		mgr.UpdateSession(sess.ID, func(s *Session) {
			s.Title = "important edit"
		})
		replacedSnap, ok := mgr.SessionSnapshot(sess.ID)
		if !ok {
			return errors.New("missing session during commitHook")
		}
		replaced := cloneSession(&replacedSnap)
		mgr.PutSession(&replaced)
		return nil
	}, func() error {
		rollbackCalled.Store(true)
		if committedBefore != nil {
			rb := committedBefore.Clone()
			rb.Version = committedVer + 1
			return hub.UpsertTargetCASRun(rb, committedBefore.RunID, committedVer)
		}
		return nil
	})
	if err == nil {
		t.Fatal("expected RebindWorktreeInstanceTx to fail after PutSession replaced session pointer")
	}
	if !rollbackCalled.Load() {
		t.Fatal("expected rollbackHook to be invoked after PutSession rejection")
	}

	// Hub rolled back to original empty WorktreeInstanceID.
	if gotHub := hub.Target(sess.TargetID); gotHub == nil || gotHub.WorktreeInstanceID != "" {
		t.Fatalf("hub target was not rolled back: %+v", gotHub)
	}
	// Memory and disk MUST BOTH preserve "important edit" (NOT clobbered back to "新对话") and keep old binding!
	memSnap, ok := mgr.SessionSnapshot(sess.ID)
	if !ok || memSnap.Title != "important edit" || memSnap.BoundWorktreeInstanceID != "" {
		t.Fatalf("memory mismatch after rejected rebind: ok=%v title=%q inst=%q",
			ok, memSnap.Title, memSnap.BoundWorktreeInstanceID)
	}
	diskSnap, err := store.Load(repoDir, sess.ID)
	if err != nil {
		t.Fatalf("store.Load after rejected rebind: %v", err)
	}
	if diskSnap.Title != "important edit" || diskSnap.BoundWorktreeInstanceID != "" {
		t.Fatalf("disk session clobbered after rejected rebind: title=%q (want %q), inst=%q (want empty)",
			diskSnap.Title, "important edit", diskSnap.BoundWorktreeInstanceID)
	}

	// Ensure staging file was cleaned up (no leftover .rebind-*.tmp files).
	wsDir := filepath.Dir(store.sessionFilePath(repoDir, sess.ID))
	entries, err := os.ReadDir(wsDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", wsDir, err)
	}
	for _, ent := range entries {
		if strings.Contains(ent.Name(), ".rebind-") {
			t.Fatalf("leftover staging file found: %s", ent.Name())
		}
	}
}

func TestR7InlineDequeueReChecksAfterNotifyAndRollsBackUnsentMessage(t *testing.T) {
	t.Run("BlockingInline", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())

		var blocked atomic.Bool
		var flippedInNotify atomic.Bool
		var mgr *Manager
		var sessID string

		mgr = NewManager(nil, store, func() {
			if mgr == nil || sessID == "" {
				return
			}
			// Trigger ownership/RunID revocation inside the Manager notification emitted
			// right after the follow-up user+assistant messages are appended and saved.
			if snap, ok := mgr.SessionSnapshot(sessID); ok && len(snap.Messages) >= 4 {
				if flippedInNotify.CompareAndSwap(false, true) {
					blocked.Store(true)
				}
			}
		})
		defer mgr.Close()

		mgr.SetBeforeDequeueHook(func(sessionID string) error {
			if blocked.Load() {
				return errors.New("ownership lost or run rotated after notify")
			}
			return nil
		})

		backend := &closeTestBackend{
			id:      "fake-r7-inline",
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		sessID = sess.ID
		mgr.PutSession(sess)

		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptWait(context.Background(), sess, backend.ID(), "turn 1", nil)
		}()
		select {
		case <-backend.started:
		case <-time.After(5 * time.Second):
			t.Fatal("turn 1 did not start")
		}

		att := ContextAttachment{Kind: "file", Label: "notes.go", Path: "notes.go", Content: "package notes\n"}
		if !mgr.QueueFollowUp(sess.ID, "queued follow-up revoked in notify", att) {
			t.Fatal("QueueFollowUp failed")
		}

		close(backend.release)

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("SendPromptWait returned unexpected error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SendPromptWait did not finish")
		}

		if !flippedInNotify.Load() {
			t.Fatal("expected onChange notification to observe appended follow-up before Turn 2 dispatch")
		}
		if got := backend.runCount.Load(); got != 1 {
			t.Fatalf("backend called %d times; want 1 (post-notify re-check must block Turn 2)", got)
		}

		memSnap, ok := mgr.SessionSnapshot(sess.ID)
		if !ok {
			t.Fatal("session missing from memory")
		}
		if len(memSnap.Messages) != 2 {
			t.Fatalf("unsent follow-up messages not rolled back in memory: len=%d (want 2)", len(memSnap.Messages))
		}
		diskSnap, err := store.Load(ws, sess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if len(diskSnap.Messages) != 2 {
			t.Fatalf("unsent follow-up messages not rolled back on disk: len=%d (want 2)", len(diskSnap.Messages))
		}
		if got := mgr.QueuedPrompts(sess.ID); len(got) != 0 {
			t.Fatalf("expected active queue empty, got %+v", got)
		}
		entries := mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 ||
			entries[0].Text != "queued follow-up revoked in notify" ||
			len(entries[0].Attachments) != 1 ||
			entries[0].Attachments[0].Path != "notes.go" ||
			entries[0].Attachments[0].Content != "package notes\n" {
			t.Fatalf("PendingReconfirmEntries = %+v; want 1 entry with full text + attachment", entries)
		}
	})

	t.Run("AsyncPostNotify", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())

		var blocked atomic.Bool
		var flippedInNotify atomic.Bool
		reconfirmReady := make(chan struct{}, 1)
		var mgr *Manager
		var sessID string

		mgr = NewManager(nil, store, func() {
			if mgr == nil || sessID == "" {
				return
			}
			if snap, ok := mgr.SessionSnapshot(sessID); ok && len(snap.Messages) >= 2 && snap.Messages[1].Done {
				if flippedInNotify.CompareAndSwap(false, true) {
					blocked.Store(true)
				}
			}
			if len(mgr.PendingReconfirmEntries(sessID)) > 0 {
				select {
				case reconfirmReady <- struct{}{}:
				default:
				}
			}
		})
		defer mgr.Close()

		mgr.SetBeforeDequeueHook(func(sessionID string) error {
			if blocked.Load() {
				return errors.New("ownership lost after async notify")
			}
			return nil
		})

		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			emit(Event{Kind: EventTextDelta, Text: "ok"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		sessID = sess.ID
		mgr.PutSession(sess)

		if err := mgr.SendPrompt(sess, backend.ID(), "async turn 1", nil, false); err != nil {
			t.Fatalf("SendPrompt: %v", err)
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("async turn 1 did not start")
		}

		att := ContextAttachment{Kind: "file", Label: "async.go", Path: "async.go", Content: "package async\n"}
		if !mgr.QueueFollowUp(sess.ID, "async follow-up revoked in notify", att) {
			t.Fatal("QueueFollowUp failed")
		}
		close(release)

		select {
		case <-reconfirmReady:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for async follow-up to be isolated into PendingReconfirmEntries")
		}

		entries := mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 ||
			entries[0].Text != "async follow-up revoked in notify" ||
			len(entries[0].Attachments) != 1 ||
			entries[0].Attachments[0].Path != "async.go" ||
			entries[0].Attachments[0].Content != "package async\n" {
			t.Fatalf("async PendingReconfirmEntries = %+v; want 1 entry with full text + attachment", entries)
		}
		// Ensure turn goroutine finishes completely without launching a 2nd turn.
		mgr.Close()

		if !flippedInNotify.Load() {
			t.Fatal("expected onChange notification to flip beforeDequeueHook after Turn 1 completion")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("async backend called %d times; want 1", got)
		}
	})
}

func TestR7StaleDrainSteerCallbackFromPriorTurnCannotStealNextTurnQueue(t *testing.T) {
	ws := t.TempDir()
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	var hookBlocked atomic.Bool
	mgr.SetBeforeDequeueHook(func(sessionID string) error {
		if hookBlocked.Load() {
			return errors.New("stale turn check denied")
		}
		return nil
	})

	turn2Started := make(chan struct{})
	releaseTurn2 := make(chan struct{})
	var calls atomic.Int32
	var cbMu sync.Mutex
	var turn1Drain func() []QueuedPrompt
	var turn2Drain func() []QueuedPrompt

	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		switch calls.Add(1) {
		case 1:
			cbMu.Lock()
			turn1Drain = req.DrainSteer
			cbMu.Unlock()
			emit(Event{Kind: EventTextDelta, Text: "turn 1 done"})
			emit(Event{Kind: EventDone})
			return nil
		case 2:
			cbMu.Lock()
			turn2Drain = req.DrainSteer
			cbMu.Unlock()
			close(turn2Started)
			<-releaseTurn2
			emit(Event{Kind: EventTextDelta, Text: "turn 2 done"})
			emit(Event{Kind: EventDone})
			return nil
		default:
			emit(Event{Kind: EventTextDelta, Text: "extra"})
			emit(Event{Kind: EventDone})
			return nil
		}
	}}
	mgr.RegisterBackend(backend)

	sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	// Run Turn 1 and let it finish cleanly.
	if err := mgr.SendPrompt(sess, backend.ID(), "turn 1", nil, false); err != nil {
		t.Fatalf("SendPrompt turn 1: %v", err)
	}
	select {
	case <-mgr.SessionExitChan(sess.ID):
	case <-time.After(5 * time.Second):
		t.Fatal("turn 1 did not exit")
	}

	cbMu.Lock()
	staleDrain := turn1Drain
	cbMu.Unlock()
	if staleDrain == nil {
		t.Fatal("expected Turn 1 DrainSteer callback to be installed")
	}

	// Start Turn 2 and pause inside backend so a follow-up can be queued.
	if err := mgr.SendPrompt(sess, backend.ID(), "turn 2", nil, false); err != nil {
		t.Fatalf("SendPrompt turn 2: %v", err)
	}
	select {
	case <-turn2Started:
	case <-time.After(5 * time.Second):
		t.Fatal("turn 2 did not start")
	}

	cbMu.Lock()
	liveDrain := turn2Drain
	cbMu.Unlock()
	if liveDrain == nil {
		t.Fatal("expected Turn 2 DrainSteer callback to be installed")
	}

	att := ContextAttachment{Kind: "file", Label: "turn2.go", Path: "turn2.go", Content: "package turn2\n"}
	if !mgr.QueueFollowUp(sess.ID, "turn 2 queued prompt", att) {
		t.Fatal("QueueFollowUp during Turn 2 failed")
	}

	// 1. Even when beforeDequeueHook would fail, Turn 1's stale DrainSteer MUST return empty
	//    and MUST NOT steal or isolate Turn 2's queue!
	hookBlocked.Store(true)
	if stolen := staleDrain(); len(stolen) != 0 {
		t.Fatalf("stale Turn 1 DrainSteer (hook blocked) took %d prompts; want 0", len(stolen))
	}
	if queued := mgr.QueuedPrompts(sess.ID); len(queued) != 1 || queued[0].Text != "turn 2 queued prompt" {
		t.Fatalf("stale Turn 1 DrainSteer (hook blocked) disturbed Turn 2 queue: %+v", queued)
	}
	if staleEntries := mgr.PendingReconfirmEntries(sess.ID); len(staleEntries) != 0 {
		t.Fatalf("stale Turn 1 DrainSteer isolated Turn 2 queue into PendingReconfirmEntries: %+v", staleEntries)
	}

	// 2. When beforeDequeueHook allows dequeue, Turn 1's stale DrainSteer MUST STILL return empty
	//    and leave Turn 2's queue completely intact!
	hookBlocked.Store(false)
	if stolen := staleDrain(); len(stolen) != 0 {
		t.Fatalf("stale Turn 1 DrainSteer (hook allowed) took %d prompts; want 0", len(stolen))
	}
	if queued := mgr.QueuedPrompts(sess.ID); len(queued) != 1 || queued[0].Text != "turn 2 queued prompt" {
		t.Fatalf("stale Turn 1 DrainSteer (hook allowed) disturbed Turn 2 queue: %+v", queued)
	}

	// 3. Turn 2's own live DrainSteer takes the 1 queued prompt cleanly!
	taken := liveDrain()
	if len(taken) != 1 || taken[0].Text != "turn 2 queued prompt" ||
		len(taken[0].Attachments) != 1 || taken[0].Attachments[0].Path != "turn2.go" {
		t.Fatalf("Turn 2 live DrainSteer = %+v; want 1 prompt with attachment", taken)
	}
	if queued := mgr.QueuedPrompts(sess.ID); len(queued) != 1 || !queued[0].Delivering || queued[0].Text != "turn 2 queued prompt" {
		t.Fatalf("expected 1 delivering steer awaiting EventUserInjected after Turn 2 live DrainSteer, got %+v", queued)
	}
	if staleEntries := mgr.PendingReconfirmEntries(sess.ID); len(staleEntries) != 0 {
		t.Fatalf("expected no PendingReconfirmEntries, got %+v", staleEntries)
	}

	close(releaseTurn2)
	select {
	case <-mgr.SessionExitChan(sess.ID):
	case <-time.After(5 * time.Second):
		t.Fatal("turn 2 did not exit")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("backend calls = %d; want 2", got)
	}
}

func TestR8RebindFinalSaveWithConcurrentPutSessionRejectsWithoutDiskSplit(t *testing.T) {
	t.Run("ReplaceDuringFinalSave", func(t *testing.T) {
		repoDir, wtDir := initTestGitRepoWithWorktree(t)

		origGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
		if err != nil {
			t.Fatalf("VerifyWorktreeIdentity: %v", err)
		}
		runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
		runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

		hostEng, err := engine.New(repoDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		store := NewSessionStore(t.TempDir())
		mgr := NewManager(hostEng, store, nil)
		defer mgr.Close()

		oldSess := NewDraftSession(repoDir, "openai-r8", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		oldSess.Title = "old title"
		oldSess.TargetID = "tgt-r8-final-save"
		oldSess.BoundWorkdir = wtDir
		oldSess.BoundRepoRoot = repoDir
		oldSess.BoundIsWorktree = true
		oldSess.BoundWorktreeGitDir = origGitDir
		oldSess.BoundWorktreeBranch = "feature-wt"
		oldSess.BoundWorktreeInstanceID = ""
		oldSess.Messages = []Message{
			{ID: "u0", Role: "user", Text: "prior", Done: true},
			{ID: "a0", Role: "assistant", Text: "reply", Done: true},
		}
		if err := store.Save(oldSess); err != nil {
			t.Fatalf("store.Save oldSess: %v", err)
		}
		mgr.PutSession(oldSess)

		preview, err := mgr.PrepareWorktreeRebind(oldSess.ID)
		if err != nil {
			t.Fatalf("PrepareWorktreeRebind: %v", err)
		}

		var rollbackCalled atomic.Bool
		var finalizeCalled atomic.Bool

		// Hold saveMu on the test goroutine to simulate another ordered save occupying disk writes.
		mgr.saveMu.Lock()

		rebindErrCh := make(chan error, 1)
		go func() {
			rebindErrCh <- mgr.RebindWorktreeInstanceTx2(oldSess.ID, WorktreeRebindExpectation{
				InstanceID: preview.WorktreeInstanceID,
				GitDir:     preview.WorktreeGitDir,
				Branch:     preview.WorktreeBranch,
				HasBranch:  true,
			}, nil, func(WorktreeRebindPreview) error {
				finalizeCalled.Store(true)
				return nil
			}, func() error {
				rollbackCalled.Store(true)
				return nil
			})
		}()

		// Wait until Step 5 has updated memory and Step 6 is waiting on saveMu.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if snap, ok := mgr.SessionSnapshot(oldSess.ID); ok && snap.BoundWorktreeInstanceID == preview.WorktreeInstanceID {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if snap, ok := mgr.SessionSnapshot(oldSess.ID); !ok || snap.BoundWorktreeInstanceID != preview.WorktreeInstanceID {
			mgr.saveMu.Unlock()
			t.Fatalf("rebind did not reach final save gate: ok=%v inst=%q", ok, snap.BoundWorktreeInstanceID)
		}

		// Replace the session object on the SAME goroutine holding saveMu (must NOT deadlock!)
		// and persist the replacement session directly to disk so memory and disk agree on newSess.
		newSess, loadErr := store.Load(oldSess.WorkspaceRoot, oldSess.ID)
		if loadErr != nil {
			mgr.saveMu.Unlock()
			t.Fatalf("store.Load oldSess: %v", loadErr)
		}
		newSess.Title = "replacement title"
		newSess.BoundWorktreeInstanceID = ""
		if err := store.Save(newSess); err != nil {
			mgr.saveMu.Unlock()
			t.Fatalf("store.Save newSess: %v", err)
		}
		mgr.PutSession(newSess)
		brokerEpochAfterReplace := mgr.Broker().SessionEpoch(oldSess.ID)

		// Release saveMu so rebind's saveSessionOrderedEpoch resumes and detects epoch mismatch.
		mgr.saveMu.Unlock()

		var rebindErr error
		select {
		case rebindErr = <-rebindErrCh:
		case <-time.After(5 * time.Second):
			t.Fatal("RebindWorktreeInstanceTx2 did not return after releasing saveMu")
		}
		if !errors.Is(rebindErr, ErrSessionReplaced) {
			t.Fatalf("RebindWorktreeInstanceTx2 = %v; want ErrSessionReplaced", rebindErr)
		}
		if !rollbackCalled.Load() {
			t.Fatal("expected rollbackHook to be invoked when final save detects concurrent PutSession")
		}
		if finalizeCalled.Load() {
			t.Fatal("finalizeHook must NOT run when final save fails")
		}
		if gotEpoch := mgr.Broker().SessionEpoch(oldSess.ID); gotEpoch != brokerEpochAfterReplace {
			t.Fatalf("rejected rebind cleared replaced session broker epoch: got=%d want=%d", gotEpoch, brokerEpochAfterReplace)
		}

		// Both memory AND disk must hold newSess (no memoryNew=false / diskNew=true split!).
		memSnap, ok := mgr.SessionSnapshot(oldSess.ID)
		if !ok {
			t.Fatal("replacement session missing from memory")
		}
		diskSnap, err := store.Load(repoDir, oldSess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if memSnap.BoundWorktreeInstanceID != "" || diskSnap.BoundWorktreeInstanceID != "" {
			t.Fatalf("memory/disk binding split: memInst=%q diskInst=%q (want both empty)",
				memSnap.BoundWorktreeInstanceID, diskSnap.BoundWorktreeInstanceID)
		}
		if memSnap.Title != "replacement title" || diskSnap.Title != "replacement title" {
			t.Fatalf("memory/disk title mismatch: mem=%q disk=%q (want %q)",
				memSnap.Title, diskSnap.Title, "replacement title")
		}
	})

	t.Run("TargetSwitchAndFinalizeErrorRollback", func(t *testing.T) {
		repoDir, wtDir := initTestGitRepoWithWorktree(t)

		origGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
		if err != nil {
			t.Fatalf("VerifyWorktreeIdentity: %v", err)
		}
		runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
		runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

		hostEng, err := engine.New(repoDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		store := NewSessionStore(t.TempDir())
		mgr := NewManager(hostEng, store, nil)
		defer mgr.Close()

		sess := NewDraftSession(repoDir, "openai-r8-tx2", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		sess.Title = "initial title"
		sess.TargetID = "tgt-a"
		sess.BoundWorkdir = wtDir
		sess.BoundRepoRoot = repoDir
		sess.BoundIsWorktree = true
		sess.BoundWorktreeGitDir = origGitDir
		sess.BoundWorktreeBranch = "feature-wt"
		sess.BoundWorktreeInstanceID = ""
		sess.Messages = []Message{
			{ID: "u0", Role: "user", Text: "prior", Done: true},
			{ID: "a0", Role: "assistant", Text: "reply", Done: true},
		}
		if err := store.Save(sess); err != nil {
			t.Fatalf("store.Save: %v", err)
		}
		mgr.PutSession(sess)

		preview, err := mgr.PrepareWorktreeRebind(sess.ID)
		if err != nil {
			t.Fatalf("PrepareWorktreeRebind: %v", err)
		}

		// 1. TargetID switched during stageHook -> aborts, invokes rollbackHook, joins rollback error!
		rbFailErr := errors.New("hub compensation failed")
		err = mgr.RebindWorktreeInstanceTx2(sess.ID, WorktreeRebindExpectation{
			InstanceID: preview.WorktreeInstanceID,
			GitDir:     preview.WorktreeGitDir,
			Branch:     preview.WorktreeBranch,
			HasBranch:  true,
		}, func(WorktreeRebindPreview) error {
			mgr.UpdateSession(sess.ID, func(s *Session) {
				s.TargetID = "tgt-b"
			})
			return nil
		}, nil, func() error {
			return rbFailErr
		})
		if err == nil || !errors.Is(err, ErrWorktreeUnavailable) || !errors.Is(err, rbFailErr) {
			t.Fatalf("target-switch RebindWorktreeInstanceTx2 = %v; want joined ErrWorktreeUnavailable + rbFailErr", err)
		}

		// Restore TargetID and verify finalizeHook failure rolls back BOTH memory and disk while preserving concurrent Title.
		mgr.UpdateSession(sess.ID, func(s *Session) {
			s.TargetID = "tgt-a"
		})
		finErr := errors.New("hub finalize target removed")
		rbErr2 := errors.New("hub rollback version conflict")
		err = mgr.RebindWorktreeInstanceTx2(sess.ID, WorktreeRebindExpectation{
			InstanceID: preview.WorktreeInstanceID,
			GitDir:     preview.WorktreeGitDir,
			Branch:     preview.WorktreeBranch,
			HasBranch:  true,
		}, nil, func(WorktreeRebindPreview) error {
			mgr.UpdateSession(sess.ID, func(s *Session) {
				s.Title = "concurrent title kept on finalize rollback"
			})
			return finErr
		}, func() error {
			return rbErr2
		})
		if !errors.Is(err, finErr) || !errors.Is(err, rbErr2) {
			t.Fatalf("finalize failure RebindWorktreeInstanceTx2 = %v; want joined finErr + rbErr2", err)
		}
		memSnap, ok := mgr.SessionSnapshot(sess.ID)
		if !ok || memSnap.BoundWorktreeInstanceID != "" || memSnap.Title != "concurrent title kept on finalize rollback" {
			t.Fatalf("memory after finalize rollback: ok=%v inst=%q title=%q", ok, memSnap.BoundWorktreeInstanceID, memSnap.Title)
		}
		diskSnap, err := store.Load(repoDir, sess.ID)
		if err != nil {
			t.Fatalf("store.Load after finalize rollback: %v", err)
		}
		if diskSnap.BoundWorktreeInstanceID != "" || diskSnap.Title != "concurrent title kept on finalize rollback" {
			t.Fatalf("disk after finalize rollback: inst=%q title=%q", diskSnap.BoundWorktreeInstanceID, diskSnap.Title)
		}
	})
}

func TestR8DetachedHeadBoundWorktreeRejectsFollowUpAfterCheckoutToNamedBranch(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	valuePath := filepath.Join(wtDir, "value.txt")
	if err := os.WriteFile(valuePath, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wtDir, "add", "value.txt")
	runTestGit(t, wtDir, "commit", "-m", "add value.txt")
	runTestGit(t, wtDir, "checkout", "--detach", "HEAD")

	hostEng, err := engine.New(repoDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(hostEng, store, nil)
	defer mgr.Close()

	var backendCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := backendCalls.Add(1)
		if n == 1 {
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c_det_edit","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"new\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
		}
		return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
	})}
	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-r8-detach", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr.Broker(),
		HTTPClient: client,
	})

	sess := NewDraftSession(repoDir, "openai-r8-detach", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
	sess.BoundWorkdir = wtDir
	sess.BoundRepoRoot = repoDir
	sess.BoundIsWorktree = true
	sess.Messages = []Message{
		{ID: "u0", Role: "user", Text: "prior", Done: true},
		{ID: "a0", Role: "assistant", Text: "reply", Done: true},
	}
	if err := store.Save(sess); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	mgr.PutSession(sess)

	// Confirm detached HEAD rebind.
	preview, err := mgr.PrepareWorktreeRebind(sess.ID)
	if err != nil {
		t.Fatalf("PrepareWorktreeRebind: %v", err)
	}
	if !preview.WorktreeDetached || preview.WorktreeBranch != "" {
		t.Fatalf("expected detached preview, got detached=%v branch=%q", preview.WorktreeDetached, preview.WorktreeBranch)
	}
	if err := mgr.RebindWorktreeInstanceTx2(sess.ID, WorktreeRebindExpectation{
		InstanceID: preview.WorktreeInstanceID,
		GitDir:     preview.WorktreeGitDir,
		Branch:     "",
		HasBranch:  true,
	}, nil, nil, nil); err != nil {
		t.Fatalf("RebindWorktreeInstanceTx2 on detached HEAD failed: %v", err)
	}

	// Verify detached state is persisted in both memory and disk.
	memSnap, ok := mgr.SessionSnapshot(sess.ID)
	if !ok || !memSnap.BoundWorktreeDetached || memSnap.BoundWorktreeBranch != "" {
		t.Fatalf("memory detached binding mismatch: ok=%v detached=%v branch=%q", ok, memSnap.BoundWorktreeDetached, memSnap.BoundWorktreeBranch)
	}
	diskSnap, err := store.Load(repoDir, sess.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if !diskSnap.BoundWorktreeDetached || diskSnap.BoundWorktreeBranch != "" {
		t.Fatalf("disk detached binding mismatch: detached=%v branch=%q", diskSnap.BoundWorktreeDetached, diskSnap.BoundWorktreeBranch)
	}
	if _, _, _, err := VerifyWorktreeInstanceFull(wtDir, repoDir, preview.WorktreeGitDir, preview.WorktreeInstanceID, "", true); err != nil {
		t.Fatalf("VerifyWorktreeInstanceFull on unchanged detached HEAD failed: %v", err)
	}

	// Checkout a new named branch in the same worktree after detached-HEAD confirmation.
	runTestGit(t, wtDir, "checkout", "-b", "named-branch-after-detach")

	if _, _, _, err := VerifyWorktreeInstanceFull(wtDir, repoDir, preview.WorktreeGitDir, preview.WorktreeInstanceID, "", true); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("VerifyWorktreeInstanceFull after checkout to named branch = %v; want ErrWorktreeUnavailable", err)
	}

	// Writable follow-ups MUST fail closed with ErrWorktreeUnavailable and never mutate value.txt!
	if err := mgr.SendPromptWait(context.Background(), sess, "openai-r8-detach", "write new", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait after detached->branch switch = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-r8-detach", "write new wt", nil, wtDir); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptInWorktreeWait after detached->branch switch = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPrompt(sess, "openai-r8-detach", "write new async", nil, false); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPrompt after detached->branch switch = %v; want ErrWorktreeUnavailable", err)
	}
	if _, _, err := mgr.ContinueScheduledRun(*diskSnap, ScheduledRun{ExecutionRoot: wtDir}, ScheduledRunFollowUpOptions{
		WorkspaceRoot: repoDir,
		TargetMode:    FollowUpOriginalWorktree,
	}); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("ContinueScheduledRun after detached->branch switch = %v; want ErrWorktreeUnavailable", err)
	}

	if backendCalls.Load() != 0 {
		t.Fatalf("backend was invoked %d times despite detached->branch drift; want 0", backendCalls.Load())
	}
	if raw, err := os.ReadFile(valuePath); err != nil || string(raw) != "old\n" {
		t.Fatalf("value.txt mutated after detached->branch drift: got %q (%v); want %q", raw, err, "old\n")
	}
}

func TestR8InitialTurnReChecksBeforeDequeueAfterManagerNotifyAndRollsBack(t *testing.T) {
	t.Run("SendPromptWaitPostNotify", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())

		var blocked atomic.Bool
		var flippedInNotify atomic.Bool
		var mgr *Manager
		var sessID string
		revokeErr := errors.New("window lost ownership during initial notify")

		mgr = NewManager(nil, store, func() {
			if mgr == nil || sessID == "" {
				return
			}
			if snap, ok := mgr.SessionSnapshot(sessID); ok && len(snap.Messages) >= 2 {
				if flippedInNotify.CompareAndSwap(false, true) {
					blocked.Store(true)
				}
			}
		})
		defer mgr.Close()

		mgr.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			if blocked.Load() {
				return revokeErr
			}
			return nil
		})

		var calls atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			calls.Add(1)
			emit(Event{Kind: EventTextDelta, Text: "should not run"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		sessID = sess.ID
		mgr.PutSession(sess)

		att := ContextAttachment{Kind: "file", Label: "value.txt", Path: "value.txt", Content: "old\n"}
		err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "initial write prompt", []ContextAttachment{att})
		if !errors.Is(err, revokeErr) {
			t.Fatalf("SendPromptWait = %v; want %v", err, revokeErr)
		}
		if !flippedInNotify.Load() {
			t.Fatal("expected initial notify to observe appended messages")
		}
		if calls.Load() != 0 {
			t.Fatalf("backend called %d times; want 0", calls.Load())
		}

		memSnap, ok := mgr.SessionSnapshot(sess.ID)
		if !ok {
			t.Fatal("session missing from memory")
		}
		if len(memSnap.Messages) != 0 {
			t.Fatalf("unsent initial messages not rolled back in memory: len=%d (want 0)", len(memSnap.Messages))
		}
		if diskSnap, loadErr := store.Load(ws, sess.ID); loadErr == nil {
			t.Fatalf("unsent draft session remained on disk after rollback: %+v", diskSnap)
		} else if !errors.Is(loadErr, os.ErrNotExist) {
			t.Fatalf("unexpected store.Load error: %v", loadErr)
		}

		entries := mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 ||
			entries[0].Text != "initial write prompt" ||
			len(entries[0].Attachments) != 1 ||
			entries[0].Attachments[0].Path != "value.txt" ||
			entries[0].Attachments[0].Content != "old\n" {
			t.Fatalf("PendingReconfirmEntries = %+v; want 1 entry with full text + attachment", entries)
		}
	})

	t.Run("AsyncQueuedPostNotify", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())

		var blocked atomic.Bool
		var flippedOnTurn2Publish atomic.Bool
		reconfirmReady := make(chan struct{}, 1)
		var mgr *Manager
		var sessID string

		mgr = NewManager(nil, store, func() {
			if mgr == nil || sessID == "" {
				return
			}
			// Flip ownership loss specifically when Turn 2 (async follow-up) is published by Manager!
			if snap, ok := mgr.SessionSnapshot(sessID); ok && len(snap.Messages) >= 4 {
				if flippedOnTurn2Publish.CompareAndSwap(false, true) {
					blocked.Store(true)
				}
			}
			if len(mgr.PendingReconfirmEntries(sessID)) > 0 {
				select {
				case reconfirmReady <- struct{}{}:
				default:
				}
			}
		})
		defer mgr.Close()

		mgr.SetBeforeDequeueHook(func(sessionID string) error {
			if blocked.Load() {
				return errors.New("other window took over during Turn 2 publish")
			}
			return nil
		})

		turn1Started := make(chan struct{})
		releaseTurn1 := make(chan struct{})
		var calls atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			if calls.Add(1) == 1 {
				close(turn1Started)
				<-releaseTurn1
			}
			emit(Event{Kind: EventTextDelta, Text: "ok:" + req.Prompt})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		sessID = sess.ID
		mgr.PutSession(sess)

		if err := mgr.SendPrompt(sess, backend.ID(), "async turn 1", nil, false); err != nil {
			t.Fatalf("SendPrompt turn 1: %v", err)
		}
		select {
		case <-turn1Started:
		case <-time.After(5 * time.Second):
			t.Fatal("async turn 1 did not start")
		}

		att := ContextAttachment{Kind: "file", Label: "queued.go", Path: "queued.go", Content: "package queued\n"}
		if !mgr.QueueFollowUp(sess.ID, "async queued turn 2", att) {
			t.Fatal("QueueFollowUp failed")
		}
		close(releaseTurn1)

		select {
		case <-reconfirmReady:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for async Turn 2 to roll back into PendingReconfirmEntries")
		}
		deadline := time.Now().Add(5 * time.Second)
		for mgr.IsRunning(sess.ID) && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}

		if !flippedOnTurn2Publish.Load() {
			t.Fatal("expected onChange to observe Turn 2 publication before flipping hook")
		}
		if calls.Load() != 1 {
			t.Fatalf("backend called %d times; want 1 (Turn 2 must not execute)", calls.Load())
		}
		memSnap, ok := mgr.SessionSnapshot(sess.ID)
		if !ok || len(memSnap.Messages) != 2 {
			t.Fatalf("unsent async Turn 2 not rolled back in memory: ok=%v len=%d (want 2)", ok, len(memSnap.Messages))
		}
		diskSnap, err := store.Load(ws, sess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if len(diskSnap.Messages) != 2 {
			t.Fatalf("unsent async Turn 2 not rolled back on disk: len=%d (want 2)", len(diskSnap.Messages))
		}
		entries := mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 ||
			entries[0].Text != "async queued turn 2" ||
			len(entries[0].Attachments) != 1 ||
			entries[0].Attachments[0].Path != "queued.go" ||
			entries[0].Attachments[0].Content != "package queued\n" {
			t.Fatalf("PendingReconfirmEntries = %+v; want 1 entry with Turn 2 text + attachment", entries)
		}
	})

	t.Run("AddPendingReconfirmEntriesHelper", func(t *testing.T) {
		ws := t.TempDir()
		var notifyCount atomic.Int32
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), func() { notifyCount.Add(1) })
		defer mgr.Close()

		sess := NewDraftSession(ws, "openai", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		item := QueuedPrompt{
			ID:   "q-manual-1",
			Text: "recover to session A only",
			Attachments: []ContextAttachment{{
				Kind:    "file",
				Label:   "a.go",
				Path:    "a.go",
				Content: "package a\n",
			}},
		}
		notifyCount.Store(0)
		mgr.AddPendingReconfirmEntries(sess.ID, item)
		item.Attachments[0].Content = "mutated caller slice"

		if notifyCount.Load() == 0 {
			t.Fatal("expected AddPendingReconfirmEntries to notify listeners")
		}
		got := mgr.PendingReconfirmEntries(sess.ID)
		if len(got) != 1 || got[0].Text != "recover to session A only" ||
			len(got[0].Attachments) != 1 || got[0].Attachments[0].Content != "package a\n" {
			t.Fatalf("PendingReconfirmEntries after AddPendingReconfirmEntries = %+v", got)
		}
	})
}

func TestR8InlineBindingLossAfterNotifyRollsBackHistoryAndPreservesPendingReconfirm(t *testing.T) {
	t.Run("BranchSwitchAtInlineNotify", func(t *testing.T) {
		repoDir, wtDir := initTestGitRepoWithWorktree(t)

		hostEng, err := engine.New(repoDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		store := NewSessionStore(t.TempDir())
		var mgr *Manager
		var sessID string
		var switchedInNotify atomic.Bool

		mgr = NewManager(hostEng, store, func() {
			if mgr == nil || sessID == "" {
				return
			}
			// Switch worktree branch inside Manager notification emitted right after Turn 2 user+assistant messages are saved.
			if snap, ok := mgr.SessionSnapshot(sessID); ok && len(snap.Messages) >= 4 {
				if switchedInNotify.CompareAndSwap(false, true) {
					runTestGit(t, wtDir, "checkout", "-b", "inline-switched-branch")
				}
			}
		})
		defer mgr.Close()

		turn1Started := make(chan struct{})
		releaseTurn1 := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseTurn1) }) }
		defer release()
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				close(turn1Started)
				select {
				case <-releaseTurn1:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			return sseResponse(`{"choices":[{"delta":{"content":"turn ok"},"finish_reason":"stop"}]}`), nil
		})}
		mgr.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "openai-r8-inline-wt", BaseURL: "http://example.invalid", Model: "test"},
			Service:    hostEng,
			Broker:     mgr.Broker(),
			HTTPClient: client,
		})

		sess := NewDraftSession(repoDir, "openai-r8-inline-wt", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		sessID = sess.ID
		mgr.PutSession(sess)

		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptInWorktreeWait(context.Background(), sess, "openai-r8-inline-wt", "turn 1", nil, wtDir)
		}()

		select {
		case <-turn1Started:
		case err := <-done:
			t.Fatalf("turn 1 exited prematurely: %v", err)
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for turn 1")
		}

		att := ContextAttachment{Kind: "file", Label: "app.txt", Path: "app.txt", Content: "main-original\n"}
		if !mgr.QueueFollowUp(sess.ID, "inline turn 2 with attachment", att) {
			t.Fatal("QueueFollowUp failed")
		}
		release()

		select {
		case err := <-done:
			if !errors.Is(err, ErrWorktreeUnavailable) {
				t.Fatalf("SendPromptInWorktreeWait = %v; want ErrWorktreeUnavailable", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("SendPromptInWorktreeWait timed out")
		}

		if !switchedInNotify.Load() {
			t.Fatal("expected onChange to observe Turn 2 messages and switch branch")
		}
		if calls.Load() != 1 {
			t.Fatalf("backend called %d times; want 1", calls.Load())
		}
		memSnap, ok := mgr.SessionSnapshot(sess.ID)
		if !ok || len(memSnap.Messages) != 2 {
			t.Fatalf("unsent Turn 2 not rolled back in memory: ok=%v len=%d (want 2)", ok, len(memSnap.Messages))
		}
		diskSnap, err := store.Load(repoDir, sess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if len(diskSnap.Messages) != 2 {
			t.Fatalf("unsent Turn 2 not rolled back on disk: len=%d (want 2)", len(diskSnap.Messages))
		}
		entries := mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 ||
			entries[0].Text != "inline turn 2 with attachment" ||
			len(entries[0].Attachments) != 1 ||
			entries[0].Attachments[0].Path != "app.txt" ||
			entries[0].Attachments[0].Content != "main-original\n" {
			t.Fatalf("PendingReconfirmEntries = %+v; want 1 entry with Turn 2 text + attachment", entries)
		}
	})

	t.Run("CancelAtInlineNotifyRollsBackHistory", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		var mgr *Manager
		var sessID string
		var canceledInNotify atomic.Bool

		mgr = NewManager(nil, store, func() {
			if mgr == nil || sessID == "" {
				return
			}
			if snap, ok := mgr.SessionSnapshot(sessID); ok && len(snap.Messages) >= 4 {
				if canceledInNotify.CompareAndSwap(false, true) {
					mgr.Cancel(sessID)
				}
			}
		})
		defer mgr.Close()

		backend := &closeTestBackend{
			id:      "fake-r8-inline-cancel",
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		sessID = sess.ID
		mgr.PutSession(sess)

		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptWait(context.Background(), sess, backend.ID(), "turn 1", nil)
		}()
		<-backend.started
		if !mgr.QueueFollowUp(sess.ID, "turn 2 canceled at notify") {
			t.Fatal("QueueFollowUp failed")
		}
		close(backend.release)

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("SendPromptWait = %v; want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SendPromptWait timed out")
		}

		if !canceledInNotify.Load() {
			t.Fatal("expected cancel inside Turn 2 notify")
		}
		if got := backend.runCount.Load(); got != 1 {
			t.Fatalf("backend called %d times; want 1", got)
		}
		memSnap, ok := mgr.SessionSnapshot(sess.ID)
		if !ok || len(memSnap.Messages) != 2 {
			t.Fatalf("canceled unsent Turn 2 remained in memory history: ok=%v len=%d (want 2)", ok, len(memSnap.Messages))
		}
		diskSnap, err := store.Load(ws, sess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if len(diskSnap.Messages) != 2 {
			t.Fatalf("canceled unsent Turn 2 remained on disk history: len=%d (want 2)", len(diskSnap.Messages))
		}
	})
}

func TestCanonicalSchedulePathAndSameDir(t *testing.T) {
	base := t.TempDir()
	mixed := filepath.Join(base, "MiXeD-Repo")
	if err := os.MkdirAll(mixed, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "repo-link")
	if err := os.Symlink(mixed, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	want := canonicalSchedulePath(mixed)
	if got := canonicalSchedulePath(alias); got != want {
		t.Fatalf("symlink canonical = %q; want %q", got, want)
	}
	if !sameCanonicalWorkspaceDir(mixed, alias) {
		t.Fatalf("expected symlink and real dir to match: %q vs %q", mixed, alias)
	}
	missing := filepath.Join(mixed, "FutureChild", "Leaf")
	missingAlias := filepath.Join(alias, "FutureChild", "Leaf")
	if got, wantMissing := canonicalSchedulePath(missingAlias), canonicalSchedulePath(missing); got != wantMissing {
		t.Fatalf("non-existent leaf canonical = %q; want %q", got, wantMissing)
	}
	if sameCanonicalWorkspaceDir(mixed, missing) {
		t.Fatalf("existing dir must not match missing dir")
	}
	// On case-insensitive filesystems (e.g. default APFS), verify case-variant spelling recovers actual on-disk casing.
	altCase := filepath.Join(base, "mixed-repo")
	if info, err := os.Stat(altCase); err == nil {
		if realInfo, err2 := os.Stat(mixed); err2 == nil && os.SameFile(info, realInfo) {
			if got := canonicalSchedulePath(altCase); got != want {
				t.Fatalf("case-variant canonical = %q; want %q", got, want)
			}
			if !sameCanonicalWorkspaceDir(mixed, altCase) {
				t.Fatalf("expected case-variant dirs to match on case-insensitive FS")
			}
			altMissing := filepath.Join(altCase, "FutureChild", "Leaf")
			if got, wantMissing := canonicalSchedulePath(altMissing), canonicalSchedulePath(missing); got != wantMissing {
				t.Fatalf("case-variant non-existent leaf = %q; want %q", got, wantMissing)
			}
		}
	}
}

func TestR9TurnStartAdmissionBlocksBeforeBackendAndChecksFrozenCapabilities(t *testing.T) {
	t.Run("RejectsImmediatelyBeforeNotifyAndFrozenWritableOverridesMutableSessionAsk", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())

		var hookCalls atomic.Int32
		var observedWritable atomic.Bool
		var observedMode atomic.Value
		var observedApproval atomic.Value
		var flippedToAsk atomic.Bool
		var mgr *Manager
		var sessID string
		revokeErr := errors.New("window lost write ownership")

		mgr = NewManager(nil, store, func() {
			if mgr == nil || sessID == "" {
				return
			}
			// Mutate the live session to ModeAsk + ApprovalReadOnly during initial
			// Manager notification (simulating TestNinthFirstGate/owner-and-ask-post).
			// The frozen TurnRequest is STILL ModeAgent + ApprovalAuto (Writable=true),
			// so TurnStartAdmission MUST report Writable=true!
			if snap, ok := mgr.SessionSnapshot(sessID); ok && len(snap.Messages) >= 2 {
				if flippedToAsk.CompareAndSwap(false, true) {
					mgr.UpdateSession(sessID, func(s *Session) {
						s.Mode = ModeAsk
						s.Approval = ApprovalReadOnly
					})
				}
			}
		})
		defer mgr.Close()

		// Also register a failing beforeDequeueHook to verify Turn 0 does NOT call
		// beforeDequeueHook (keeping dequeue/steer hooks independent from Turn 0).
		var dequeueHookCalls atomic.Int32
		mgr.SetBeforeDequeueHook(func(string) error {
			dequeueHookCalls.Add(1)
			return errors.New("dequeue hook must not run on turn 0")
		})

		mgr.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			hookCalls.Add(1)
			observedWritable.Store(adm.Writable)
			observedMode.Store(adm.Mode)
			observedApproval.Store(adm.Approval)
			// Only read-only requests are allowed after ownership loss.
			if adm.Writable {
				return revokeErr
			}
			return nil
		})

		var backendCalls atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			backendCalls.Add(1)
			emit(Event{Kind: EventTextDelta, Text: "must not execute"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		sessID = sess.ID
		mgr.PutSession(sess)

		att := ContextAttachment{Kind: "file", Label: "value.txt", Path: "value.txt", Content: "old\n"}
		err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "write new", []ContextAttachment{att})
		if !errors.Is(err, revokeErr) {
			t.Fatalf("SendPromptWait = %v; want %v", err, revokeErr)
		}
		if !flippedToAsk.Load() {
			t.Fatal("expected initial notify to mutate session to Ask/ReadOnly")
		}
		if hookCalls.Load() != 1 {
			t.Fatalf("beforeTurnStartHook calls = %d; want 1", hookCalls.Load())
		}
		if dequeueHookCalls.Load() != 0 {
			t.Fatalf("beforeDequeueHook calls on Turn 0 = %d; want 0", dequeueHookCalls.Load())
		}
		if !observedWritable.Load() {
			t.Fatal("TurnStartAdmission.Writable = false; want true from frozen TurnRequest despite mutable session Ask/ReadOnly")
		}
		if got, _ := observedMode.Load().(AgentMode); got != ModeAgent {
			t.Fatalf("TurnStartAdmission.Mode = %q; want %q", got, ModeAgent)
		}
		if got, _ := observedApproval.Load().(ApprovalPolicy); got != ApprovalAuto {
			t.Fatalf("TurnStartAdmission.Approval = %q; want %q", got, ApprovalAuto)
		}
		if backendCalls.Load() != 0 {
			t.Fatalf("backend called %d times; want 0", backendCalls.Load())
		}
		if memSnap, ok := mgr.SessionSnapshot(sess.ID); !ok || len(memSnap.Messages) != 0 {
			t.Fatalf("memory messages not rolled back: ok=%v len=%d (want 0)", ok, len(memSnap.Messages))
		}
		if _, loadErr := store.Load(ws, sess.ID); !errors.Is(loadErr, os.ErrNotExist) {
			t.Fatalf("expected rolled-back draft removed from disk, got err=%v", loadErr)
		}
		entries := mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 || entries[0].Text != "write new" ||
			len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Content != "old\n" {
			t.Fatalf("PendingReconfirmEntries = %+v; want 1 entry with original prompt + attachment", entries)
		}
	})

	t.Run("ReadOnlyFrozenRequestAllowed", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		var sawWritable atomic.Bool
		sawWritable.Store(true)
		mgr.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			sawWritable.Store(adm.Writable)
			if adm.Writable {
				return errors.New("writes disallowed")
			}
			return nil
		})

		var calls atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			calls.Add(1)
			emit(Event{Kind: EventTextDelta, Text: "read-only answer"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAsk, ApprovalReadOnly)
		mgr.PutSession(sess)

		if err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "explain code", nil); err != nil {
			t.Fatalf("SendPromptWait read-only = %v; want nil", err)
		}
		if sawWritable.Load() {
			t.Fatal("expected TurnStartAdmission.Writable = false for ModeAsk/ApprovalReadOnly")
		}
		if calls.Load() != 1 {
			t.Fatalf("backend calls = %d; want 1", calls.Load())
		}
	})
}

func TestR9StoreCommitSerializedAgainstPutSessionAndDeleteSession(t *testing.T) {
	t.Run("PutSessionWhileWaitingOnStoreSaveMu", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		oldSess := NewDraftSession(ws, "openai", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		oldSess.Title = "original title"
		oldSess.Messages = []Message{
			{ID: "u0", Role: "user", Text: "hi", Done: true},
			{ID: "a0", Role: "assistant", Text: "hello", Done: true},
		}
		if err := store.Save(oldSess); err != nil {
			t.Fatalf("store.Save oldSess: %v", err)
		}
		mgr.PutSession(oldSess)

		// Hold SessionStore.saveMu externally (exact boundary from TestNinthStoreCommitBoundary).
		store.saveMu.Lock()

		renameErrCh := make(chan error, 1)
		go func() {
			renameErrCh <- mgr.RenameSession(ws, oldSess.ID, "stale rename title")
		}()

		// Wait until RenameSession has passed Manager.saveMu and is waiting on store.saveMu.
		deadline := time.Now().Add(5 * time.Second)
		enteredStore := false
		for time.Now().Before(deadline) {
			if !mgr.saveMu.TryLock() {
				enteredStore = true
				break
			}
			mgr.saveMu.Unlock()
			time.Sleep(2 * time.Millisecond)
		}
		if !enteredStore {
			store.saveMu.Unlock()
			t.Fatal("RenameSession did not reach SessionStore.saveMu gate")
		}

		// Replace session with PutSession while STILL holding store.saveMu (must NOT deadlock!).
		newSess, snapOK := mgr.SessionSnapshot(oldSess.ID)
		if !snapOK {
			store.saveMu.Unlock()
			t.Fatal("SessionSnapshot missing before PutSession")
		}
		newSess.Title = "replacement session title"
		mgr.PutSession(&newSess)

		// Release store.saveMu so RenameSession resumes and enters the commit gate.
		store.saveMu.Unlock()

		var renameErr error
		select {
		case renameErr = <-renameErrCh:
		case <-time.After(5 * time.Second):
			t.Fatal("RenameSession deadlocked after releasing store.saveMu")
		}
		if !errors.Is(renameErr, ErrSessionReplaced) {
			t.Fatalf("RenameSession = %v; want ErrSessionReplaced", renameErr)
		}

		memSnap, ok := mgr.SessionSnapshot(oldSess.ID)
		if !ok || memSnap.Title != "replacement session title" {
			t.Fatalf("memory title = %q (ok=%v); want %q", memSnap.Title, ok, "replacement session title")
		}
		diskSnap, err := store.Load(ws, oldSess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if diskSnap.Title != "original title" {
			t.Fatalf("disk title overwritten by stale save: got %q, want %q", diskSnap.Title, "original title")
		}
	})

	t.Run("DeleteSessionWhileTitleSaveWaitingOnStoreSaveMu", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		sess := NewDraftSession(ws, "openai", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		sess.Title = "before delete"
		sess.Messages = []Message{
			{ID: "u0", Role: "user", Text: "hi", Done: true},
			{ID: "a0", Role: "assistant", Text: "hello", Done: true},
		}
		if err := store.Save(sess); err != nil {
			t.Fatalf("store.Save: %v", err)
		}
		mgr.PutSession(sess)

		// Hold SessionStore.saveMu while an ordinary title save enters SaveWithCommitGate.
		store.saveMu.Lock()

		renameErrCh := make(chan error, 1)
		go func() {
			renameErrCh <- mgr.RenameSession(ws, sess.ID, "in-flight zombie title")
		}()

		deadline := time.Now().Add(5 * time.Second)
		enteredStore := false
		for time.Now().Before(deadline) {
			if !mgr.saveMu.TryLock() {
				enteredStore = true
				break
			}
			mgr.saveMu.Unlock()
			time.Sleep(2 * time.Millisecond)
		}
		if !enteredStore {
			store.saveMu.Unlock()
			t.Fatal("RenameSession did not reach SessionStore.saveMu gate")
		}

		// DeleteSession while store.saveMu is still held (exact TestNinthOrderedDelete timing):
		// must NOT deadlock and must remove the formal record immediately.
		if err := mgr.DeleteSession(ws, sess.ID); err != nil {
			store.saveMu.Unlock()
			t.Fatalf("DeleteSession: %v", err)
		}
		if _, err := store.Load(ws, sess.ID); !errors.Is(err, os.ErrNotExist) {
			store.saveMu.Unlock()
			t.Fatalf("expected formal session record removed before releasing saveMu, got err=%v", err)
		}

		// Release store.saveMu and verify the in-flight title save CANNOT resurrect the deleted file!
		store.saveMu.Unlock()

		var renameErr error
		select {
		case renameErr = <-renameErrCh:
		case <-time.After(5 * time.Second):
			t.Fatal("RenameSession deadlocked after releasing store.saveMu")
		}
		if !errors.Is(renameErr, ErrSessionReplaced) {
			t.Fatalf("RenameSession after DeleteSession = %v; want ErrSessionReplaced", renameErr)
		}
		if _, ok := mgr.SessionSnapshot(sess.ID); ok {
			t.Fatal("deleted session still present in Manager memory")
		}
		if diskSnap, err := store.Load(ws, sess.ID); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("deleted session resurrected on disk: snap=%+v err=%v", diskSnap, err)
		}
	})
}

func TestR9RebindRevokesApprovalsBeforeFinalizeAndRejectsFinalizePutSession(t *testing.T) {
	t.Run("BrokerEpochBumpedBeforeFinalizeAndPutSessionDuringFinalizeRejected", func(t *testing.T) {
		repoDir, wtDir := initTestGitRepoWithWorktree(t)

		origGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
		if err != nil {
			t.Fatalf("VerifyWorktreeIdentity: %v", err)
		}
		runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
		runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

		hostEng, err := engine.New(repoDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		store := NewSessionStore(t.TempDir())
		mgr := NewManager(hostEng, store, nil)
		defer mgr.Close()

		sess := NewDraftSession(repoDir, "openai-r9", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		sess.Title = "rebind test"
		sess.TargetID = "tgt-r9-rebind"
		sess.BoundWorkdir = wtDir
		sess.BoundRepoRoot = repoDir
		sess.BoundIsWorktree = true
		sess.BoundWorktreeGitDir = origGitDir
		sess.BoundWorktreeBranch = "feature-wt"
		sess.BoundWorktreeInstanceID = ""
		sess.Messages = []Message{
			{ID: "u0", Role: "user", Text: "prior", Done: true},
			{ID: "a0", Role: "assistant", Text: "reply", Done: true},
		}
		if err := store.Save(sess); err != nil {
			t.Fatalf("store.Save: %v", err)
		}
		mgr.PutSession(sess)

		preview, err := mgr.PrepareWorktreeRebind(sess.ID)
		if err != nil {
			t.Fatalf("PrepareWorktreeRebind: %v", err)
		}

		epochBefore := mgr.Broker().SessionEpoch(sess.ID)
		var epochInsideFinalize uint64
		var rollbackCalled atomic.Bool

		err = mgr.RebindWorktreeInstanceTx2(sess.ID, WorktreeRebindExpectation{
			InstanceID: preview.WorktreeInstanceID,
			GitDir:     preview.WorktreeGitDir,
			Branch:     preview.WorktreeBranch,
			HasBranch:  true,
		}, nil, func(WorktreeRebindPreview) error {
			epochInsideFinalize = mgr.Broker().SessionEpoch(sess.ID)
			// Replace with an identical cloned snapshot during finalizeHook (TestNinthFinalizeEpoch).
			dup, ok := mgr.SessionSnapshot(sess.ID)
			if !ok {
				return errors.New("missing session snapshot in finalizeHook")
			}
			mgr.PutSession(&dup)
			return nil
		}, func() error {
			rollbackCalled.Store(true)
			return nil
		})
		if !errors.Is(err, ErrSessionReplaced) {
			t.Fatalf("RebindWorktreeInstanceTx2 with PutSession during finalizeHook = %v; want ErrSessionReplaced", err)
		}
		if epochInsideFinalize <= epochBefore {
			t.Fatalf("broker SessionEpoch inside finalizeHook = %d (before=%d); want incremented BEFORE finalizeHook runs", epochInsideFinalize, epochBefore)
		}
		if !rollbackCalled.Load() {
			t.Fatal("expected rollbackHook to run when PutSession occurred during finalizeHook")
		}
	})

	t.Run("TargetIDChangeDuringFinalizeRejectedAndBindingRolledBack", func(t *testing.T) {
		repoDir, wtDir := initTestGitRepoWithWorktree(t)

		origGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
		if err != nil {
			t.Fatalf("VerifyWorktreeIdentity: %v", err)
		}
		runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
		runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

		hostEng, err := engine.New(repoDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		store := NewSessionStore(t.TempDir())
		mgr := NewManager(hostEng, store, nil)
		defer mgr.Close()

		sess := NewDraftSession(repoDir, "openai-r9-tgt", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		sess.TargetID = "tgt-before"
		sess.BoundWorkdir = wtDir
		sess.BoundRepoRoot = repoDir
		sess.BoundIsWorktree = true
		sess.BoundWorktreeGitDir = origGitDir
		sess.BoundWorktreeBranch = "feature-wt"
		sess.Messages = []Message{
			{ID: "u0", Role: "user", Text: "prior", Done: true},
			{ID: "a0", Role: "assistant", Text: "reply", Done: true},
		}
		if err := store.Save(sess); err != nil {
			t.Fatalf("store.Save: %v", err)
		}
		mgr.PutSession(sess)

		preview, err := mgr.PrepareWorktreeRebind(sess.ID)
		if err != nil {
			t.Fatalf("PrepareWorktreeRebind: %v", err)
		}

		var rollbackCalled atomic.Bool
		err = mgr.RebindWorktreeInstanceTx2(sess.ID, WorktreeRebindExpectation{
			InstanceID: preview.WorktreeInstanceID,
			GitDir:     preview.WorktreeGitDir,
			Branch:     preview.WorktreeBranch,
			HasBranch:  true,
		}, nil, func(WorktreeRebindPreview) error {
			mgr.UpdateSession(sess.ID, func(s *Session) {
				s.TargetID = "tgt-switched"
			})
			return nil
		}, func() error {
			rollbackCalled.Store(true)
			return nil
		})
		if !errors.Is(err, ErrWorktreeUnavailable) {
			t.Fatalf("RebindWorktreeInstanceTx2 with TargetID change during finalizeHook = %v; want ErrWorktreeUnavailable", err)
		}
		if !rollbackCalled.Load() {
			t.Fatal("expected rollbackHook to run when TargetID changed during finalizeHook")
		}
		memSnap, ok := mgr.SessionSnapshot(sess.ID)
		if !ok || memSnap.BoundWorktreeInstanceID != "" || memSnap.TargetID != "tgt-switched" {
			t.Fatalf("memory after finalize TargetID rollback: ok=%v inst=%q target=%q", ok, memSnap.BoundWorktreeInstanceID, memSnap.TargetID)
		}
		diskSnap, err := store.Load(repoDir, sess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if diskSnap.BoundWorktreeInstanceID != "" || diskSnap.TargetID != "tgt-switched" {
			t.Fatalf("disk after finalize TargetID rollback: inst=%q target=%q", diskSnap.BoundWorktreeInstanceID, diskSnap.TargetID)
		}
	})

	t.Run("BranchDriftAfterStageHookAbortsBeforeFinalize", func(t *testing.T) {
		repoDir, wtDir := initTestGitRepoWithWorktree(t)

		origGitDir, err := VerifyWorktreeIdentity(wtDir, repoDir, "")
		if err != nil {
			t.Fatalf("VerifyWorktreeIdentity: %v", err)
		}
		runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
		runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

		hostEng, err := engine.New(repoDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		store := NewSessionStore(t.TempDir())
		mgr := NewManager(hostEng, store, nil)
		defer mgr.Close()

		sess := NewDraftSession(repoDir, "openai-r9-drift", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		sess.BoundWorkdir = wtDir
		sess.BoundRepoRoot = repoDir
		sess.BoundIsWorktree = true
		sess.BoundWorktreeGitDir = origGitDir
		sess.BoundWorktreeBranch = "feature-wt"
		sess.Messages = []Message{
			{ID: "u0", Role: "user", Text: "prior", Done: true},
			{ID: "a0", Role: "assistant", Text: "reply", Done: true},
		}
		if err := store.Save(sess); err != nil {
			t.Fatalf("store.Save: %v", err)
		}
		mgr.PutSession(sess)

		preview, err := mgr.PrepareWorktreeRebind(sess.ID)
		if err != nil {
			t.Fatalf("PrepareWorktreeRebind: %v", err)
		}

		var finalizeCalled atomic.Bool
		var rollbackCalled atomic.Bool
		err = mgr.RebindWorktreeInstanceTx2(sess.ID, WorktreeRebindExpectation{
			InstanceID: preview.WorktreeInstanceID,
			GitDir:     preview.WorktreeGitDir,
			Branch:     preview.WorktreeBranch,
			HasBranch:  true,
		}, func(WorktreeRebindPreview) error {
			// Switch branch inside stageHook (after Phase 1 confirmation, before finalize).
			runTestGit(t, wtDir, "checkout", "-b", "drifted-branch")
			return nil
		}, func(WorktreeRebindPreview) error {
			finalizeCalled.Store(true)
			return nil
		}, func() error {
			rollbackCalled.Store(true)
			return nil
		})
		if !errors.Is(err, ErrWorktreeUnavailable) {
			t.Fatalf("RebindWorktreeInstanceTx2 after branch drift = %v; want ErrWorktreeUnavailable", err)
		}
		if finalizeCalled.Load() {
			t.Fatal("finalizeHook must NOT run after physical worktree drifted")
		}
		if !rollbackCalled.Load() {
			t.Fatal("expected rollbackHook to run after physical worktree drift")
		}
	})
}

func TestR9StaleTurnEventsIgnoredAfterSessionReplacement(t *testing.T) {
	ws := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()

	inBackend := make(chan struct{})
	releaseOld := make(chan struct{})
	oldExited := make(chan struct{})
	var oldCtxCanceled atomic.Bool

	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		defer close(oldExited)
		close(inBackend)
		<-releaseOld
		if ctx.Err() != nil {
			oldCtxCanceled.Store(true)
		}
		// Simulate a backend that ignores ctx cancellation and still emits late
		// events for the old turn (exact TestNinthStaleCompletion scenario).
		emit(Event{Kind: EventTextDelta, Text: "previous-reply"})
		emit(Event{Kind: EventToolStart, ToolCallID: "stale-tool", ToolName: "edit"})
		emit(Event{Kind: EventToolDone, ToolCallID: "stale-tool", Output: "stale-out"})
		emit(Event{Kind: EventPlanUpdate, PlanSteps: []PlanStep{{Title: "stale step", Status: "done"}}})
		emit(Event{Kind: EventUsage, InputTokens: 500, OutputTokens: 100})
		emit(Event{Kind: EventError, Err: "stale-error"})
		emit(Event{Kind: EventDone})
		return errors.New("stale-backend-error")
	}}
	mgr.RegisterBackend(backend)

	oldSess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
	mgr.PutSession(oldSess)

	if err := mgr.SendPrompt(oldSess, backend.ID(), "old prompt", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	select {
	case <-inBackend:
	case <-time.After(5 * time.Second):
		t.Fatal("old turn did not enter backend")
	}

	// Replace with same session ID and same assistant message index (1), different message ID.
	replacement := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
	replacement.ID = oldSess.ID
	replacement.Title = "replacement"
	replacement.Messages = []Message{
		{ID: "u-new-0", Role: "user", Text: "new prompt", Done: true},
		{ID: "a-new-1", Role: "assistant", Blocks: []ContentBlock{{Type: "text", Text: "fresh-reply"}}, Done: true},
	}
	mgr.PutSession(replacement)
	close(releaseOld)

	select {
	case <-oldExited:
	case <-time.After(5 * time.Second):
		t.Fatal("old turn did not exit")
	}
	// Wait briefly for the old turn goroutine defer to finish unwinding.
	mgr.turnWG.Wait()

	if !oldCtxCanceled.Load() {
		t.Fatal("expected PutSession replacing an active running session to cancel the old turn context")
	}

	// Trigger a normal title save on the replacement session to verify disk ALSO
	// stays clean and does not persist any stale reply.
	if err := mgr.RenameSession(ws, replacement.ID, "renamed replacement"); err != nil {
		t.Fatalf("RenameSession: %v", err)
	}

	memSnap, ok := mgr.SessionSnapshot(replacement.ID)
	if !ok || len(memSnap.Messages) != 2 {
		t.Fatalf("replacement memory snapshot corrupted: ok=%v len=%d", ok, len(memSnap.Messages))
	}
	if got := memSnap.Messages[1].PlainText(); got != "fresh-reply" {
		t.Fatalf("replacement assistant PlainText = %q; want %q", got, "fresh-reply")
	}
	if len(memSnap.PlanSteps) != 0 || memSnap.InputTokens != 0 || memSnap.Messages[1].Error != "" {
		t.Fatalf("stale turn polluted replacement session: plans=%v tokens=%d err=%q",
			memSnap.PlanSteps, memSnap.InputTokens, memSnap.Messages[1].Error)
	}

	diskSnap, err := store.Load(ws, replacement.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if len(diskSnap.Messages) != 2 || diskSnap.Messages[1].PlainText() != "fresh-reply" || diskSnap.Title != "renamed replacement" {
		t.Fatalf("replacement disk snapshot corrupted: len=%d text=%q title=%q",
			len(diskSnap.Messages), diskSnap.Messages[1].PlainText(), diskSnap.Title)
	}
}

func TestR9DeliveryAdmissionGateDoesNotPolluteUserReconfirm(t *testing.T) {
	t.Run("RejectedPostNotifyRollsBackAndSignalsOnAdmittedError", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())

		var blocked atomic.Bool
		var flippedInNotify atomic.Bool
		var mgr *Manager
		var sessID string
		revokeErr := errors.New("other window took ownership during delivery notify")

		mgr = NewManager(nil, store, func() {
			if mgr == nil || sessID == "" {
				return
			}
			if mgr.IsRunning(sessID) && flippedInNotify.CompareAndSwap(false, true) {
				blocked.Store(true)
			}
		})
		defer mgr.Close()

		var sawDeliveryID atomic.Value
		mgr.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			sawDeliveryID.Store(adm.DeliveryID)
			if blocked.Load() {
				return revokeErr
			}
			return nil
		})

		var calls atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			calls.Add(1)
			emit(Event{Kind: EventTextDelta, Text: "should not run"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		sessID = sess.ID
		mgr.PutSession(sess)

		admitCh := make(chan error, 1)
		var admitCount atomic.Int32
		err := mgr.SendDeliveryIfIdleWithAdmission(context.Background(), sess, backend.ID(), "delegation result envelope", nil, "del-r9-1", func(admitErr error) {
			admitCount.Add(1)
			admitCh <- admitErr
		})
		if err != nil {
			t.Fatalf("SendDeliveryIfIdleWithAdmission synchronous err = %v; want nil", err)
		}

		var admitErr error
		select {
		case admitErr = <-admitCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for onAdmitted callback")
		}
		if !errors.Is(admitErr, revokeErr) {
			t.Fatalf("onAdmitted err = %v; want %v", admitErr, revokeErr)
		}
		mgr.turnWG.Wait()

		if admitCount.Load() != 1 {
			t.Fatalf("onAdmitted invoked %d times; want exactly 1", admitCount.Load())
		}
		if got, _ := sawDeliveryID.Load().(string); got != "del-r9-1" {
			t.Fatalf("TurnStartAdmission.DeliveryID = %q; want %q", got, "del-r9-1")
		}
		if calls.Load() != 0 {
			t.Fatalf("backend calls = %d; want 0", calls.Load())
		}
		if mgr.HasAcceptedDelivery(sess.ID, "del-r9-1") {
			t.Fatal("rejected delivery remained in AcceptedDeliveryIDs")
		}
		if entries := mgr.PendingReconfirmEntries(sess.ID); len(entries) != 0 {
			t.Fatalf("rejected delivery polluted user PendingReconfirmEntries: %+v", entries)
		}
		if memSnap, ok := mgr.SessionSnapshot(sess.ID); !ok || len(memSnap.Messages) != 0 {
			t.Fatalf("rejected delivery messages not rolled back: ok=%v len=%d", ok, len(memSnap.Messages))
		}
		if _, loadErr := store.Load(ws, sess.ID); !errors.Is(loadErr, os.ErrNotExist) {
			t.Fatalf("expected rejected delivery draft file deleted from disk, got err=%v", loadErr)
		}
	})

	t.Run("AdmittedDeliverySignalsNilBeforeBackendRun", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		var admittedBeforeBackend atomic.Bool
		var admittedFlag atomic.Bool
		admitCh := make(chan error, 1)
		var calls atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			admittedBeforeBackend.Store(admittedFlag.Load())
			calls.Add(1)
			emit(Event{Kind: EventTextDelta, Text: "handled delivery"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		err := mgr.SendDeliveryIfIdleWithAdmission(context.Background(), sess, backend.ID(), "delivery ok", nil, "del-r9-2", func(admitErr error) {
			if admitErr == nil {
				admittedFlag.Store(true)
			}
			admitCh <- admitErr
		})
		if err != nil {
			t.Fatalf("SendDeliveryIfIdleWithAdmission: %v", err)
		}
		select {
		case admitErr := <-admitCh:
			if admitErr != nil {
				t.Fatalf("onAdmitted = %v; want nil", admitErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for onAdmitted(nil)")
		}
		mgr.turnWG.Wait()

		if !admittedBeforeBackend.Load() {
			t.Fatal("expected onAdmitted(nil) to fire immediately before backend.RunTurn")
		}
		if calls.Load() != 1 {
			t.Fatalf("backend calls = %d; want 1", calls.Load())
		}
		if !mgr.HasAcceptedDelivery(sess.ID, "del-r9-2") {
			t.Fatal("expected AcceptedDeliveryIDs to keep del-r9-2")
		}
		if entries := mgr.PendingReconfirmEntries(sess.ID); len(entries) != 0 {
			t.Fatalf("expected 0 PendingReconfirmEntries, got %+v", entries)
		}
	})
}

func TestR9SessionReplacementOnInitialNotifyRollsBackDiskAndPreservesReconfirm(t *testing.T) {
	t.Run("RestoresDiskWhenNoNewerEpochSaved", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())

		var replacedInNotify atomic.Bool
		var mgr *Manager
		var sessID string
		var origOneMsgSnap Session

		mgr = NewManager(nil, store, func() {
			if mgr == nil || sessID == "" {
				return
			}
			// Wait until initial save wrote the 3-message snapshot and Manager published notify.
			if snap, ok := mgr.SessionSnapshot(sessID); ok && len(snap.Messages) >= 3 {
				if replacedInNotify.CompareAndSwap(false, true) {
					cp := cloneSession(&origOneMsgSnap)
					mgr.PutSession(&cp)
				}
			}
		})
		defer mgr.Close()

		var calls atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			calls.Add(1)
			emit(Event{Kind: EventTextDelta, Text: "must not run"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		sess.Title = "existing convo"
		sess.Messages = []Message{
			{ID: "u-hist-0", Role: "user", Text: "prior message", Done: true},
		}
		origOneMsgSnap = cloneSession(sess)
		if err := store.Save(sess); err != nil {
			t.Fatalf("store.Save: %v", err)
		}
		sessID = sess.ID
		mgr.PutSession(sess)

		att := ContextAttachment{Kind: "file", Label: "notes.txt", Path: "notes.txt", Content: "important\n"}
		err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "unsent prompt on notify replace", []ContextAttachment{att})
		if !errors.Is(err, ErrSessionReplaced) {
			t.Fatalf("SendPromptWait = %v; want ErrSessionReplaced", err)
		}
		mgr.turnWG.Wait()

		if !replacedInNotify.Load() {
			t.Fatal("expected onChange to replace session after initial save")
		}
		if calls.Load() != 0 {
			t.Fatalf("backend calls = %d; want 0", calls.Load())
		}
		memSnap, ok := mgr.SessionSnapshot(sess.ID)
		if !ok || len(memSnap.Messages) != 1 {
			t.Fatalf("memory messages = %d (ok=%v); want 1", len(memSnap.Messages), ok)
		}
		diskSnap, err := store.Load(ws, sess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if len(diskSnap.Messages) != 1 {
			t.Fatalf("disk messages = %d; want 1 (uncommitted batch must be rolled back on disk)", len(diskSnap.Messages))
		}
		entries := mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 || entries[0].Text != "unsent prompt on notify replace" ||
			len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Content != "important\n" {
			t.Fatalf("PendingReconfirmEntries = %+v; want 1 entry preserving text + attachment", entries)
		}
	})

	t.Run("PreservesNewerDiskVersionWhileKeepingReconfirm", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())

		var replacedInNotify atomic.Bool
		var mgr *Manager
		var sessID string
		var origOneMsgSnap Session

		mgr = NewManager(nil, store, func() {
			if mgr == nil || sessID == "" {
				return
			}
			if snap, ok := mgr.SessionSnapshot(sessID); ok && len(snap.Messages) >= 3 {
				if replacedInNotify.CompareAndSwap(false, true) {
					newer := cloneSession(&origOneMsgSnap)
					newer.Title = "newer saved version"
					newer.Messages = append(newer.Messages, Message{ID: "a-new-hist", Role: "assistant", Text: "saved by epoch 2", Done: true})
					mgr.PutSession(&newer)
					mgr.UpdateSession(sessID, func(s *Session) {
						s.Title = "newer saved version persisted"
					})
				}
			}
		})
		defer mgr.Close()

		var calls atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			calls.Add(1)
			return nil
		}}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		sess.Messages = []Message{{ID: "u-hist-0", Role: "user", Text: "prior", Done: true}}
		origOneMsgSnap = cloneSession(sess)
		if err := store.Save(sess); err != nil {
			t.Fatalf("store.Save: %v", err)
		}
		sessID = sess.ID
		mgr.PutSession(sess)

		att := ContextAttachment{Kind: "file", Label: "keep.txt", Path: "keep.txt", Content: "keep\n"}
		err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "unsent with newer epoch", []ContextAttachment{att})
		if !errors.Is(err, ErrSessionReplaced) {
			t.Fatalf("SendPromptWait = %v; want ErrSessionReplaced", err)
		}
		mgr.turnWG.Wait()

		if calls.Load() != 0 {
			t.Fatalf("backend calls = %d; want 0", calls.Load())
		}
		diskSnap, err := store.Load(ws, sess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if len(diskSnap.Messages) != 2 || diskSnap.Title != "newer saved version persisted" {
			t.Fatalf("detached rollback clobbered newer epoch on disk: len=%d title=%q", len(diskSnap.Messages), diskSnap.Title)
		}
		entries := mgr.PendingReconfirmEntries(sess.ID)
		if len(entries) != 1 || entries[0].Text != "unsent with newer epoch" ||
			len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Content != "keep\n" {
			t.Fatalf("PendingReconfirmEntries = %+v; want 1 entry with attachment", entries)
		}
	})
}

func TestR9AsyncDequeueInitialSaveErrorBlocksAndPreservesAttachments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0500 does not make a directory read-only on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 0500 does not block root writes")
	}
	ws := t.TempDir()
	storeBase := t.TempDir()
	store := NewSessionStore(storeBase)

	var faultInjected atomic.Bool
	reconfirmReady := make(chan struct{}, 1)
	var mgr *Manager
	var sessID string
	var sessDir string

	defer func() {
		if sessDir != "" {
			_ = os.Chmod(sessDir, 0o755)
		}
	}()

	mgr = NewManager(nil, store, func() {
		if mgr == nil || sessID == "" {
			return
		}
		// Immediately after Turn 1 finishes and durably persists (2 messages,
		// assistant Done=true on disk), make the workspace session directory
		// read-only so Turn 2's inline-dequeue initial save fails.
		if snap, ok := mgr.SessionSnapshot(sessID); ok && len(snap.Messages) == 2 && snap.Messages[1].Done {
			if disk, err := store.Load(ws, sessID); err == nil && len(disk.Messages) == 2 && disk.Messages[1].Done {
				if faultInjected.CompareAndSwap(false, true) {
					_ = os.Chmod(sessDir, 0o500)
				}
			}
		}
		if len(mgr.PendingReconfirmEntries(sessID)) > 0 {
			select {
			case reconfirmReady <- struct{}{}:
			default:
			}
		}
	})
	defer mgr.Close()

	turn1Started := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	var calls atomic.Int32
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		if calls.Add(1) == 1 {
			close(turn1Started)
			<-releaseTurn1
		}
		emit(Event{Kind: EventTextDelta, Text: "reply:" + req.Prompt})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(backend)

	sess := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
	sessID = sess.ID
	sessDir = filepath.Dir(store.sessionFilePath(ws, sess.ID))
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, backend.ID(), "turn 1 ok", nil, false); err != nil {
		t.Fatalf("SendPrompt turn 1: %v", err)
	}
	select {
	case <-turn1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("turn 1 did not start")
	}

	att := ContextAttachment{Kind: "file", Label: "follow.go", Path: "follow.go", Content: "package follow\n"}
	if !mgr.QueueFollowUp(sess.ID, "turn 2 must not run on save error", att) {
		t.Fatal("QueueFollowUp failed")
	}
	close(releaseTurn1)

	select {
	case <-reconfirmReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for async-dequeue Turn 2 to isolate into PendingReconfirmEntries")
	}
	mgr.turnWG.Wait()
	_ = os.Chmod(sessDir, 0o755)

	if !faultInjected.Load() {
		t.Fatal("expected store read-only fault to be injected after Turn 1 persisted")
	}
	if callsAfterFirst := calls.Load() - 1; callsAfterFirst != 0 {
		t.Fatalf("callsAfterFirst = %d; want 0 (unpersisted async-dequeue Turn 2 must not execute)", callsAfterFirst)
	}
	memSnap, ok := mgr.SessionSnapshot(sess.ID)
	if !ok || len(memSnap.Messages) != 2 {
		t.Fatalf("memory history len = %d (ok=%v); want 2", len(memSnap.Messages), ok)
	}
	diskSnap, err := store.Load(ws, sess.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if len(diskSnap.Messages) != 2 {
		t.Fatalf("disk history len = %d; want 2", len(diskSnap.Messages))
	}
	entries := mgr.PendingReconfirmEntries(sess.ID)
	if len(entries) != 1 || entries[0].Text != "turn 2 must not run on save error" ||
		len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Path != "follow.go" ||
		entries[0].Attachments[0].Content != "package follow\n" {
		t.Fatalf("PendingReconfirmEntries = %+v; want 1 entry preserving Turn 2 text + attachment", entries)
	}
}

type r10RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r10RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func r10SSEResponse(lines ...string) *http.Response {
	var sb strings.Builder
	for _, line := range lines {
		sb.WriteString("data: ")
		sb.WriteString(line)
		sb.WriteString("\n\n")
	}
	sb.WriteString("data: [DONE]\n\n")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sb.String())),
	}
}

func newR10MockEditOpenAIBackend(id string, svc engine.Service, broker *ApprovalBroker, targetPath, oldText, newText string, reqCounter *atomic.Int32) *OpenAICompatBackend {
	argsJSON, _ := json.Marshal(map[string]any{
		"path":     targetPath,
		"old_text": oldText,
		"new_text": newText,
		"save":     true,
	})
	tcPayload, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{
			"delta": map[string]any{
				"tool_calls": []map[string]any{{
					"index": 0,
					"id":    "tc-edit-1",
					"type":  "function",
					"function": map[string]any{
						"name":      "editor_edit",
						"arguments": string(argsJSON),
					},
				}},
			},
			"finish_reason": "tool_calls",
		}},
	})
	donePayload, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{
			"delta":         map[string]any{"content": "done"},
			"finish_reason": "stop",
		}},
	})

	var step atomic.Int32
	return &OpenAICompatBackend{
		Preset: config.AIProviderPreset{
			ID:      id,
			Name:    id,
			BaseURL: "http://mock.invalid/v1",
			Model:   "mock-model",
		},
		Service: svc,
		Broker:  broker,
		HTTPClient: &http.Client{
			Transport: r10RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if reqCounter != nil {
					reqCounter.Add(1)
				}
				if step.Add(1)%2 == 1 {
					return r10SSEResponse(string(tcPayload)), nil
				}
				return r10SSEResponse(string(donePayload)), nil
			}),
		},
	}
}

func TestR10RawWorktreeDispatchTrailingSpaceAndSymlinkDotDot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
	}
	setupRepoAndWorktrees := func(t *testing.T) (baseDir, hostDir, trailingWT, symlinkWTActual, symlinkDotDotPath string) {
		t.Helper()
		baseDir = t.TempDir()
		hostDir = filepath.Join(baseDir, "host")
		if err := os.MkdirAll(hostDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, hostDir, "init")
		runTestGit(t, hostDir, "config", "user.email", "test@example.com")
		runTestGit(t, hostDir, "config", "user.name", "Test")
		if err := os.WriteFile(filepath.Join(hostDir, "value.txt"), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, hostDir, "add", ".")
		runTestGit(t, hostDir, "commit", "-m", "init")

		trailingWT = filepath.Join(baseDir, "host ")
		runTestGit(t, hostDir, "worktree", "add", "-b", "wt-space", trailingWT)

		otherRoot := filepath.Join(baseDir, "other")
		otherSub := filepath.Join(otherRoot, "sub")
		if err := os.MkdirAll(otherSub, 0o755); err != nil {
			t.Fatal(err)
		}
		symlinkWTActual = filepath.Join(otherRoot, "host")
		runTestGit(t, hostDir, "worktree", "add", "-b", "wt-symlink", symlinkWTActual)

		aliasLink := filepath.Join(baseDir, "alias")
		if err := os.Symlink(otherSub, aliasLink); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		symlinkDotDotPath = aliasLink + string(filepath.Separator) + ".." + string(filepath.Separator) + "host"

		hostInfo, err := os.Stat(hostDir)
		if err != nil {
			t.Fatal(err)
		}
		spaceInfo, err := os.Stat(trailingWT)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(hostInfo, spaceInfo) {
			t.Fatalf("expected trailing-space worktree %q to be distinct from host %q", trailingWT, hostDir)
		}
		dotDotInfo, err := os.Stat(symlinkDotDotPath)
		if err != nil {
			t.Fatal(err)
		}
		actualInfo, err := os.Stat(symlinkWTActual)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(dotDotInfo, actualInfo) || os.SameFile(dotDotInfo, hostInfo) {
			t.Fatalf("expected %q to resolve to %q and NOT %q", symlinkDotDotPath, symlinkWTActual, hostDir)
		}
		return baseDir, hostDir, trailingWT, symlinkWTActual, symlinkDotDotPath
	}

	readValue := func(t *testing.T, dir string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, "value.txt"))
		if err != nil {
			t.Fatalf("read %s/value.txt: %v", dir, err)
		}
		return string(b)
	}

	t.Run("TrailingSpaceExplicitWorkdirEditsWorktreeNotHost", func(t *testing.T) {
		_, hostDir, trailingWT, _, _ := setupRepoAndWorktrees(t)
		hostEng, err := engine.New(hostDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		var mgr *Manager
		mgr = NewManager(hostEng, NewSessionStore(t.TempDir()), func() {
			if mgr == nil || mgr.Broker() == nil {
				return
			}
			for _, p := range mgr.Broker().AllPending() {
				mgr.Broker().Resolve(p.SessionID, DecisionAllowOnce)
			}
		})
		defer mgr.Close()
		backend := newR10MockEditOpenAIBackend("openai-r10-space", hostEng, mgr.Broker(), "value.txt", "old", "edit", nil)
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(hostDir, backend.ID(), backend.Kind(), "mock-model", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		boundDir, needIso, _, resolveErr := mgr.resolveEffectiveBoundWorkdir(sess, trailingWT)
		if resolveErr != nil || !needIso || boundDir != trailingWT {
			t.Fatalf("resolveEffectiveBoundWorkdir(trailingWT) = (%q, %v, %v); want (%q, true, nil)", boundDir, needIso, resolveErr, trailingWT)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := mgr.SendPromptInWorktreeWait(ctx, sess, backend.ID(), "edit value.txt", nil, trailingWT); err != nil {
			t.Fatalf("SendPromptInWorktreeWait(trailingWT): %v", err)
		}
		if got := readValue(t, hostDir); got != "old" {
			t.Fatalf("host main repo was modified! host value.txt = %q; want %q", got, "old")
		}
		if got := readValue(t, trailingWT); got != "edit" {
			t.Fatalf("trailing-space worktree value.txt = %q; want %q", got, "edit")
		}
	})

	t.Run("SymlinkDotDotExplicitWorkdirEditsWorktreeNotHost", func(t *testing.T) {
		_, hostDir, _, symlinkWTActual, symlinkDotDotPath := setupRepoAndWorktrees(t)
		hostEng, err := engine.New(hostDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()
		backend := newR10MockEditOpenAIBackend("openai-r10-dotdot", hostEng, mgr.Broker(), "value.txt", "old", "edit", nil)
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(hostDir, backend.ID(), backend.Kind(), "mock-model", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := mgr.SendPromptInWorktreeWait(ctx, sess, backend.ID(), "edit value.txt", nil, symlinkDotDotPath); err != nil {
			t.Fatalf("SendPromptInWorktreeWait(symlinkDotDotPath): %v", err)
		}
		if got := readValue(t, hostDir); got != "old" {
			t.Fatalf("host main repo was modified! host value.txt = %q; want %q", got, "old")
		}
		if got := readValue(t, symlinkWTActual); got != "edit" {
			t.Fatalf("symlink worktree value.txt = %q; want %q", got, "edit")
		}
	})

	t.Run("StampedTrailingSpaceScheduledFollowUpDispatchesCleanly", func(t *testing.T) {
		_, hostDir, trailingWT, _, _ := setupRepoAndWorktrees(t)
		gitDir, instID, branch, err := StampWorktreeInstanceID(trailingWT, hostDir)
		if err != nil {
			t.Fatalf("StampWorktreeInstanceID: %v", err)
		}

		hostEng, err := engine.New(hostDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		var mgr *Manager
		mgr = NewManager(hostEng, NewSessionStore(t.TempDir()), func() {
			if mgr == nil || mgr.Broker() == nil {
				return
			}
			for _, p := range mgr.Broker().AllPending() {
				mgr.Broker().Resolve(p.SessionID, DecisionAllowOnce)
			}
		})
		defer mgr.Close()
		backend := newR10MockEditOpenAIBackend("openai-r10-followup", hostEng, mgr.Broker(), "value.txt", "old", "edit", nil)
		mgr.RegisterBackend(backend)

		src := Session{
			ID:                      "src-sched-space",
			WorkspaceRoot:           trailingWT,
			BoundWorkdir:            trailingWT,
			BoundRepoRoot:           hostDir,
			BoundIsWorktree:         true,
			BoundWorktreeGitDir:     gitDir,
			BoundWorktreeInstanceID: instID,
			BoundWorktreeBranch:     branch,
			BackendID:               backend.ID(),
			BackendKind:             backend.Kind(),
			Model:                   "mock-model",
			Mode:                    ModeAgent,
			Approval:                ApprovalAuto,
			Messages: []Message{
				{ID: "u0", Role: "user", Text: "scheduled run", Done: true},
				{ID: "a0", Role: "assistant", Text: "ok", Done: true},
			},
		}
		run := ScheduledRun{
			TaskID:        "task-space",
			TaskName:      "Trailing Space Task",
			ExecutionRoot: trailingWT,
			Status:        RunSucceeded,
		}
		followSess, _, err := mgr.ContinueScheduledRun(src, run, ScheduledRunFollowUpOptions{
			WorkspaceRoot:    hostDir,
			FallbackBackend:  backend.ID(),
			FallbackModel:    "mock-model",
			FallbackMode:     ModeAgent,
			FallbackApproval: ApprovalAuto,
			TargetMode:       FollowUpAuto,
		})
		if err != nil {
			t.Fatalf("ContinueScheduledRun: %v", err)
		}
		if followSess.BoundWorkdir != trailingWT {
			t.Fatalf("followSess.BoundWorkdir = %q; want %q", followSess.BoundWorkdir, trailingWT)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := mgr.SendPromptWait(ctx, followSess, backend.ID(), "edit value.txt", nil); err != nil {
			t.Fatalf("SendPromptWait on trailing-space follow-up: %v", err)
		}
		if got := readValue(t, hostDir); got != "old" {
			t.Fatalf("host main repo was modified! host value.txt = %q; want %q", got, "old")
		}
		if got := readValue(t, trailingWT); got != "edit" {
			t.Fatalf("trailing-space worktree value.txt = %q; want %q", got, "edit")
		}
	})
}

func TestR10BeforeToolWriteHookBlocksForeignRootMutation(t *testing.T) {
	mainDir := t.TempDir()
	subDir := filepath.Join(t.TempDir(), "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, "main.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "value.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.ConfigureLSPs(nil)
	if _, _, err := eng.AddWorkspaceRoot(subDir); err != nil {
		t.Fatalf("AddWorkspaceRoot: %v", err)
	}

	mgr := NewManager(eng, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	var hookCalls atomic.Int32
	var seenPaths []string
	var seenMu sync.Mutex
	canonSub := canonicalSchedulePath(subDir)
	mgr.SetBeforeToolWriteHook(func(sessionID, toolName string, resolvedPaths []string) error {
		hookCalls.Add(1)
		seenMu.Lock()
		seenPaths = append([]string(nil), resolvedPaths...)
		seenMu.Unlock()
		for _, p := range resolvedPaths {
			cp := canonicalSchedulePath(p)
			if cp == canonSub || strings.HasPrefix(cp, canonSub+string(filepath.Separator)) {
				return fmt.Errorf("root %q is read-only preview (managed by another window)", subDir)
			}
		}
		return nil
	})

	var reqCount atomic.Int32
	backend := newR10MockEditOpenAIBackend("openai-r10-guard", eng, mgr.Broker(), "sub/value.txt", "old", "new", &reqCount)
	mgr.RegisterBackend(backend)

	sess := NewDraftSession(mainDir, backend.ID(), backend.Kind(), "mock-model", ModeAgent, ApprovalAuto)
	sess.ScopeRoot = "sub"
	mgr.PutSession(sess)

	if err := mgr.SendPromptWait(context.Background(), sess, backend.ID(), "edit sub/value.txt", nil); err != nil {
		t.Fatalf("SendPromptWait: %v", err)
	}
	if hookCalls.Load() == 0 {
		t.Fatal("expected SetBeforeToolWriteHook to be invoked before editor_edit")
	}
	seenMu.Lock()
	gotPaths := append([]string(nil), seenPaths...)
	seenMu.Unlock()
	if len(gotPaths) == 0 || !strings.HasSuffix(canonicalSchedulePath(gotPaths[0]), filepath.Join("sub", "value.txt")) {
		t.Fatalf("resolvedPaths = %v; want path inside sub/value.txt", gotPaths)
	}
	data, err := os.ReadFile(filepath.Join(subDir, "value.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "old" {
		t.Fatalf("foreign root file was modified! sub/value.txt = %q; want %q", string(data), "old")
	}
	if doc, err := eng.ReadFile(context.Background(), "sub/value.txt", 1, 10); err == nil && doc.Modified {
		t.Fatalf("foreign root buffer was modified despite BeforeToolWriteHook rejection: %+v", doc)
	}
}

func TestR10CrossWindowStoreDeleteAndRollbackNoResurrection(t *testing.T) {
	t.Run("DeleteAcrossWindowsSharedAndSeparateStoresNeverResurrects", func(t *testing.T) {
		for _, mode := range []string{"shared-store", "separate-stores"} {
			t.Run(mode, func(t *testing.T) {
				ws := t.TempDir()
				baseDir := t.TempDir()
				storeA := NewSessionStore(baseDir)
				var storeB *SessionStore
				if mode == "shared-store" {
					storeB = storeA
				} else {
					storeB = NewSessionStore(baseDir)
				}
				mgrA := NewManager(nil, storeA, nil)
				defer mgrA.Close()
				mgrB := NewManager(nil, storeB, nil)
				defer mgrB.Close()

				sessA := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
				sessA.Title = "initial title"
				sessA.Messages = []Message{
					{ID: "u0", Role: "user", Text: "hi", Done: true},
					{ID: "a0", Role: "assistant", Text: "hello", Done: true},
				}
				if err := storeA.Save(sessA); err != nil {
					t.Fatalf("storeA.Save: %v", err)
				}
				mgrA.PutSession(sessA)
				sessB := cloneSession(sessA)
				mgrB.PutSession(&sessB)

				// Hold storeA.saveMu so Window A prepares its temp file and blocks right before commit.
				storeA.saveMu.Lock()
				renameErrCh := make(chan error, 1)
				go func() {
					renameErrCh <- mgrA.RenameSession(ws, sessA.ID, "zombie title from A")
				}()

				deadline := time.Now().Add(5 * time.Second)
				reachedStoreGate := false
				for time.Now().Before(deadline) {
					if !mgrA.saveMu.TryLock() {
						reachedStoreGate = true
						break
					}
					mgrA.saveMu.Unlock()
					time.Sleep(2 * time.Millisecond)
				}
				if !reachedStoreGate {
					storeA.saveMu.Unlock()
					t.Fatal("Window A RenameSession did not reach storeA.saveMu gate")
				}

				// Window B deletes the session while Window A is paused (must NOT deadlock even on shared-store).
				if err := mgrB.DeleteSession(ws, sessA.ID); err != nil {
					storeA.saveMu.Unlock()
					t.Fatalf("Window B DeleteSession: %v", err)
				}
				if _, err := storeB.Load(ws, sessA.ID); !errors.Is(err, os.ErrNotExist) {
					storeA.saveMu.Unlock()
					t.Fatalf("expected formal session removed immediately by Window B, got err=%v", err)
				}

				// Release Window A's saveMu; Window A MUST abort without resurrecting the deleted file.
				storeA.saveMu.Unlock()

				select {
				case err := <-renameErrCh:
					if !errors.Is(err, ErrSessionReplaced) {
						t.Fatalf("Window A RenameSession = %v; want ErrSessionReplaced", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("Window A RenameSession deadlocked after releasing storeA.saveMu")
				}
				if diskSnap, err := storeB.Load(ws, sessA.ID); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deleted session resurrected on disk: snap=%+v err=%v", diskSnap, err)
				}
			})
		}
	})

	t.Run("CrossWindowExternalSaveOrDeleteDuringNotifyRollbackPreserved", func(t *testing.T) {
		for _, tc := range []string{"external-save", "external-delete"} {
			t.Run(tc, func(t *testing.T) {
				ws := t.TempDir()
				baseDir := t.TempDir()
				storeA := NewSessionStore(baseDir)
				storeB := NewSessionStore(baseDir)

				sessA := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
				sessA.Title = "orig title"
				sessA.Messages = []Message{
					{ID: "u0", Role: "user", Text: "m0", Done: true},
				}
				if err := storeA.Save(sessA); err != nil {
					t.Fatalf("storeA.Save: %v", err)
				}
				preSnap := cloneSession(sessA)

				var mgrA *Manager
				var triggered atomic.Bool
				mgrA = NewManager(nil, storeA, func() {
					if mgrA == nil || !triggered.CompareAndSwap(false, true) {
						return
					}
					// Replace in Window A so Window A's turn is rejected & rolls back detached.
					rep := cloneSession(&preSnap)
					mgrA.PutSession(&rep)

					// Meanwhile independent Window B (separate Store!) saves newer history or deletes.
					if tc == "external-save" {
						if loadedB, loadErr := storeB.Load(ws, sessA.ID); loadErr == nil && loadedB != nil {
							loadedB.Title = "window B newer title"
							loadedB.Messages = append(cloneMessages(preSnap.Messages),
								Message{ID: "u-b1", Role: "user", Text: "from B", Done: true},
								Message{ID: "a-b1", Role: "assistant", Text: "reply B", Done: true},
							)
							_ = storeB.Save(loadedB)
						}
					} else {
						mgrB := NewManager(nil, storeB, nil)
						_ = mgrB.DeleteSession(ws, sessA.ID)
						mgrB.Close()
					}
				})
				defer mgrA.Close()

				var calls atomic.Int32
				backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
					calls.Add(1)
					emit(Event{Kind: EventDone})
					return nil
				}}
				mgrA.RegisterBackend(backend)
				mgrA.PutSession(sessA)

				if err := mgrA.SendPrompt(sessA, backend.ID(), "window A rejected prompt", nil, false); err != nil {
					t.Fatalf("SendPrompt: %v", err)
				}
				mgrA.turnWG.Wait()

				if calls.Load() != 0 {
					t.Fatalf("backend calls = %d; want 0", calls.Load())
				}
				if tc == "external-save" {
					diskSnap, err := storeB.Load(ws, sessA.ID)
					if err != nil {
						t.Fatalf("storeB.Load: %v", err)
					}
					if diskSnap.Title != "window B newer title" || len(diskSnap.Messages) != 3 || diskSnap.Messages[1].ID != "u-b1" {
						t.Fatalf("Window A rollback clobbered Window B newer history: title=%q len=%d msgs=%+v",
							diskSnap.Title, len(diskSnap.Messages), diskSnap.Messages)
					}
				} else {
					if diskSnap, err := storeB.Load(ws, sessA.ID); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("Window A rollback resurrected Window B deleted session: snap=%+v err=%v", diskSnap, err)
					}
				}
			})
		}
	})
}

func TestR10RebindConflictRollsBackDiskOnOldAndNewCopyPreservingSavedOld(t *testing.T) {
	for _, mode := range []string{"old", "new-copy", "new-copy-saved", "saved-old"} {
		t.Run(mode, func(t *testing.T) {
			repoDir, wtDir := initTestGitRepoWithWorktree(t)

			origGitDir, origInstID, origBranch, err := StampWorktreeInstanceID(wtDir, repoDir)
			if err != nil {
				t.Fatalf("StampWorktreeInstanceID orig: %v", err)
			}
			runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
			runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

			hostEng, err := engine.New(repoDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer hostEng.Close()
			hostEng.ConfigureLSPs(nil)

			store := NewSessionStore(t.TempDir())
			mgr := NewManager(hostEng, store, nil)
			defer mgr.Close()

			sess := NewDraftSession(repoDir, "openai-r10-rebind", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
			sess.Title = "orig rebind title"
			sess.TargetID = "tgt-r10-rebind"
			sess.BoundWorkdir = wtDir
			sess.BoundRepoRoot = repoDir
			sess.BoundIsWorktree = true
			sess.BoundWorktreeGitDir = origGitDir
			sess.BoundWorktreeInstanceID = origInstID
			sess.BoundWorktreeBranch = origBranch
			sess.Messages = []Message{
				{ID: "u0", Role: "user", Text: "prior", Done: true},
				{ID: "a0", Role: "assistant", Text: "reply", Done: true},
			}
			if err := store.Save(sess); err != nil {
				t.Fatalf("store.Save: %v", err)
			}
			origCopy := cloneSession(sess)
			mgr.PutSession(sess)

			preview, err := mgr.PrepareWorktreeRebind(sess.ID)
			if err != nil {
				t.Fatalf("PrepareWorktreeRebind: %v", err)
			}
			if preview.WorktreeInstanceID == origInstID {
				t.Fatalf("expected recreated worktree to have a distinct instance ID from %q", origInstID)
			}

			var rollbackHookCalled atomic.Bool
			rebindErr := mgr.RebindWorktreeInstanceTx2(sess.ID, WorktreeRebindExpectation{
				InstanceID: preview.WorktreeInstanceID,
				GitDir:     preview.WorktreeGitDir,
				Branch:     preview.WorktreeBranch,
				HasBranch:  true,
			}, nil, func(p WorktreeRebindPreview) error {
				switch mode {
				case "old":
					cp := cloneSession(&origCopy)
					mgr.PutSession(&cp)
				case "new-copy":
					cur, ok := mgr.SessionSnapshot(sess.ID)
					if !ok {
						t.Fatal("SessionSnapshot missing during finalizeHook")
					}
					mgr.PutSession(&cur)
				case "new-copy-saved":
					cur, ok := mgr.SessionSnapshot(sess.ID)
					if !ok {
						t.Fatal("SessionSnapshot missing during finalizeHook")
					}
					cur.Title = "new copy renamed title"
					if err := store.Save(&cur); err != nil {
						return err
					}
					mgr.PutSession(&cur)
				case "saved-old":
					latest, loadErr := store.Load(origCopy.WorkspaceRoot, sess.ID)
					if loadErr != nil {
						return loadErr
					}
					latest.BoundIsWorktree = origCopy.BoundIsWorktree
					latest.BoundWorkdir = origCopy.BoundWorkdir
					latest.BoundRepoRoot = origCopy.BoundRepoRoot
					latest.BoundWorktreeGitDir = origCopy.BoundWorktreeGitDir
					latest.BoundWorktreeInstanceID = origCopy.BoundWorktreeInstanceID
					latest.BoundWorktreeBranch = origCopy.BoundWorktreeBranch
					latest.BoundWorktreeDetached = origCopy.BoundWorktreeDetached
					latest.Title = "saved old newer title"
					if err := store.Save(latest); err != nil {
						return err
					}
					mgr.PutSession(latest)
				}
				return nil
			}, func() error {
				rollbackHookCalled.Store(true)
				return nil
			})

			if !errors.Is(rebindErr, ErrSessionReplaced) {
				t.Fatalf("RebindWorktreeInstanceTx2(%s) = %v; want ErrSessionReplaced", mode, rebindErr)
			}
			if !rollbackHookCalled.Load() {
				t.Fatalf("expected rollbackHook to run for mode=%s", mode)
			}

			memSnap, ok := mgr.SessionSnapshot(sess.ID)
			if !ok {
				t.Fatalf("session missing from memory after mode=%s", mode)
			}
			diskSnap, err := store.Load(repoDir, sess.ID)
			if err != nil {
				t.Fatalf("store.Load(%s): %v", mode, err)
			}
			if memSnap.BoundWorktreeInstanceID != origInstID {
				t.Fatalf("mode=%s memory BoundWorktreeInstanceID = %q; want %q", mode, memSnap.BoundWorktreeInstanceID, origInstID)
			}
			if diskSnap.BoundWorktreeInstanceID != origInstID {
				t.Fatalf("mode=%s disk BoundWorktreeInstanceID = %q; want %q", mode, diskSnap.BoundWorktreeInstanceID, origInstID)
			}
			switch mode {
			case "old", "new-copy":
				if diskSnap.Title != "orig rebind title" {
					t.Fatalf("mode=%s disk title = %q; want %q", mode, diskSnap.Title, "orig rebind title")
				}
			case "new-copy-saved":
				if memSnap.Title != "new copy renamed title" || diskSnap.Title != "new copy renamed title" {
					t.Fatalf("mode=%s title = mem:%q disk:%q; want %q", mode, memSnap.Title, diskSnap.Title, "new copy renamed title")
				}
			case "saved-old":
				if memSnap.Title != "saved old newer title" || diskSnap.Title != "saved old newer title" {
					t.Fatalf("mode=%s title = mem:%q disk:%q; want %q", mode, memSnap.Title, diskSnap.Title, "saved old newer title")
				}
			}
		})
	}
}

func TestR10DeliveryProvisionalReservationNoZeroCallRetryAndCopySaveCleanup(t *testing.T) {
	t.Run("DeliveryProvisionalNeverLeaksReceiptAcrossAllNotifyRaces", func(t *testing.T) {
		for _, tc := range []string{"pre-snap", "current-snap", "current-snap+title-save", "manager-close"} {
			t.Run(tc, func(t *testing.T) {
				ws := t.TempDir()
				store := NewSessionStore(t.TempDir())

				sess := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
				sess.Title = "initial title"
				sess.Messages = []Message{
					{ID: "u0", Role: "user", Text: "prior", Done: true},
				}
				if err := store.Save(sess); err != nil {
					t.Fatalf("store.Save: %v", err)
				}
				preSnap := cloneSession(sess)

				var mgr *Manager
				var triggered atomic.Bool
				mgr = NewManager(nil, store, func() {
					if mgr == nil || !triggered.CompareAndSwap(false, true) {
						return
					}
					switch tc {
					case "pre-snap":
						cp := cloneSession(&preSnap)
						mgr.PutSession(&cp)
					case "current-snap":
						cur, ok := mgr.SessionSnapshot(sess.ID)
						if ok {
							mgr.PutSession(&cur)
						}
					case "current-snap+title-save":
						cur, ok := mgr.SessionSnapshot(sess.ID)
						if ok {
							cur.Title = "renamed during delivery notify"
							_ = store.Save(&cur)
							mgr.PutSession(&cur)
						}
					case "manager-close":
						go mgr.Close()
						// Wait until m.closed is set before returning from notify so turn goroutine sees closed state.
						deadline := time.Now().Add(2 * time.Second)
						for !mgr.IsClosed() && time.Now().Before(deadline) {
							time.Sleep(time.Millisecond)
						}
					}
				})
				defer mgr.Close()

				var calls atomic.Int32
				backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
					calls.Add(1)
					emit(Event{Kind: EventTextDelta, Text: "handled"})
					emit(Event{Kind: EventDone})
					return nil
				}}
				mgr.RegisterBackend(backend)
				mgr.PutSession(sess)

				admitCh := make(chan error, 1)
				if err := mgr.SendDeliveryIfIdleWithAdmission(context.Background(), sess, backend.ID(), "delivery body", nil, "dlv-r10-1", func(admitErr error) {
					admitCh <- admitErr
				}); err != nil {
					t.Fatalf("SendDeliveryIfIdleWithAdmission: %v", err)
				}
				select {
				case err := <-admitCh:
					if err == nil {
						t.Fatalf("tc=%s expected non-nil onAdmitted error", tc)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("tc=%s timed out waiting for onAdmitted", tc)
				}
				mgr.turnWG.Wait()

				if calls.Load() != 0 {
					t.Fatalf("tc=%s backend calls = %d; want 0", tc, calls.Load())
				}
				if mgr.HasAcceptedDelivery(sess.ID, "dlv-r10-1") {
					t.Fatalf("tc=%s memory HasAcceptedDelivery == true after rejected delivery", tc)
				}
				diskSnap, err := store.Load(ws, sess.ID)
				if err != nil {
					t.Fatalf("tc=%s store.Load: %v", tc, err)
				}
				if contains := func(xs []string, want string) bool {
					for _, x := range xs {
						if x == want {
							return true
						}
					}
					return false
				}(diskSnap.AcceptedDeliveryIDs, "dlv-r10-1"); contains {
					t.Fatalf("tc=%s disk leaked AcceptedDeliveryIDs=%v", tc, diskSnap.AcceptedDeliveryIDs)
				}
				if len(diskSnap.Messages) != 1 {
					t.Fatalf("tc=%s disk messages len = %d; want 1", tc, len(diskSnap.Messages))
				}
				if tc == "current-snap+title-save" && diskSnap.Title != "renamed during delivery notify" {
					t.Fatalf("tc=%s disk title = %q; want %q", tc, diskSnap.Title, "renamed during delivery notify")
				}

				if tc == "manager-close" {
					return
				}

				// Retry on current live session MUST enter backend exactly once!
				liveRT := mgr.GetRuntime(ws, sess.ID)
				if liveRT == nil || liveRT.Session == nil {
					t.Fatalf("tc=%s missing live session for retry", tc)
				}
				retryAdmitCh := make(chan error, 1)
				if err := mgr.SendDeliveryIfIdleWithAdmission(context.Background(), liveRT.Session, backend.ID(), "delivery body", nil, "dlv-r10-1", func(admitErr error) {
					retryAdmitCh <- admitErr
				}); err != nil {
					t.Fatalf("tc=%s retry SendDeliveryIfIdleWithAdmission: %v", tc, err)
				}
				select {
				case err := <-retryAdmitCh:
					if err != nil {
						t.Fatalf("tc=%s retry onAdmitted = %v; want nil", tc, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("tc=%s retry timed out waiting for onAdmitted", tc)
				}
				mgr.turnWG.Wait()

				if calls.Load() != 1 {
					t.Fatalf("tc=%s retry backend calls = %d; want 1", tc, calls.Load())
				}
				if !mgr.HasAcceptedDelivery(sess.ID, "dlv-r10-1") {
					t.Fatalf("tc=%s expected HasAcceptedDelivery == true after admitted retry", tc)
				}
			})
		}
	})

	t.Run("UserCopyCurrentAndCopySaveStripUncommittedBatchPreservingTitleAndReconfirm", func(t *testing.T) {
		for _, tc := range []string{"copy-current", "copy-save"} {
			t.Run(tc, func(t *testing.T) {
				ws := t.TempDir()
				store := NewSessionStore(t.TempDir())

				sess := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
				sess.Title = "orig title"
				sess.Messages = []Message{
					{ID: "u0", Role: "user", Text: "prior", Done: true},
				}
				if err := store.Save(sess); err != nil {
					t.Fatalf("store.Save: %v", err)
				}

				var mgr *Manager
				var triggered atomic.Bool
				mgr = NewManager(nil, store, func() {
					if mgr == nil || !triggered.CompareAndSwap(false, true) {
						return
					}
					cur, ok := mgr.SessionSnapshot(sess.ID)
					if !ok {
						return
					}
					if tc == "copy-save" {
						cur.Title = "copy save title"
						_ = store.Save(&cur)
					}
					mgr.PutSession(&cur)
				})
				defer mgr.Close()

				var calls atomic.Int32
				backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
					calls.Add(1)
					emit(Event{Kind: EventDone})
					return nil
				}}
				mgr.RegisterBackend(backend)
				mgr.PutSession(sess)

				att := ContextAttachment{Kind: "file", Label: "a.go", Path: "a.go", Content: "package a\n"}
				if err := mgr.SendPrompt(sess, backend.ID(), "rejected user prompt", []ContextAttachment{att}, false); err != nil {
					t.Fatalf("SendPrompt: %v", err)
				}
				mgr.turnWG.Wait()

				if calls.Load() != 0 {
					t.Fatalf("tc=%s backend calls = %d; want 0", tc, calls.Load())
				}
				memSnap, ok := mgr.SessionSnapshot(sess.ID)
				if !ok {
					t.Fatalf("tc=%s session missing from memory", tc)
				}
				if len(memSnap.Messages) != 1 || memSnap.Messages[0].ID != "u0" {
					t.Fatalf("tc=%s memory messages = %+v; want only [u0]", tc, memSnap.Messages)
				}
				diskSnap, err := store.Load(ws, sess.ID)
				if err != nil {
					t.Fatalf("tc=%s store.Load: %v", tc, err)
				}
				if len(diskSnap.Messages) != 1 || diskSnap.Messages[0].ID != "u0" {
					t.Fatalf("tc=%s disk messages = %+v; want only [u0]", tc, diskSnap.Messages)
				}
				if tc == "copy-save" {
					if memSnap.Title != "copy save title" || diskSnap.Title != "copy save title" {
						t.Fatalf("tc=%s title = mem:%q disk:%q; want %q", tc, memSnap.Title, diskSnap.Title, "copy save title")
					}
				}
				entries := mgr.PendingReconfirmEntries(sess.ID)
				if len(entries) != 1 || entries[0].Text != "rejected user prompt" || len(entries[0].Attachments) != 1 || entries[0].Attachments[0].Path != "a.go" {
					t.Fatalf("tc=%s PendingReconfirmEntries = %+v; want 1 preserved entry with attachment", tc, entries)
				}
			})
		}
	})
}

func TestR10PutSessionReplacementHoldsDrainOccupancyAndPreservesQueuedFollowUps(t *testing.T) {
	ws := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()

	turn1Entered := make(chan struct{})
	turn1Canceled := make(chan struct{})
	releaseTurn1 := make(chan struct{})

	var curConcurrent atomic.Int32
	var maxConcurrent atomic.Int32
	var calls atomic.Int32

	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		c := curConcurrent.Add(1)
		for {
			prev := maxConcurrent.Load()
			if c <= prev || maxConcurrent.CompareAndSwap(prev, c) {
				break
			}
		}
		defer curConcurrent.Add(-1)

		n := calls.Add(1)
		if n == 1 {
			close(turn1Entered)
			<-ctx.Done()
			close(turn1Canceled)
			// Hold backend open after cancel until test explicitly allows drain to finish.
			<-releaseTurn1
			return ctx.Err()
		}
		emit(Event{Kind: EventTextDelta, Text: "turn 2 ok"})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgr.RegisterBackend(backend)

	sess1 := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess1)

	if err := mgr.SendPrompt(sess1, backend.ID(), "turn 1 draining", nil, false); err != nil {
		t.Fatalf("SendPrompt turn 1: %v", err)
	}
	select {
	case <-turn1Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("turn 1 did not enter backend")
	}

	// Queue a follow-up with attachment before replacing the running session.
	att := ContextAttachment{Kind: "file", Label: "note.txt", Path: "note.txt", Content: "important\n"}
	if !mgr.QueueFollowUp(sess1.ID, "queued follow-up with attachment", att) {
		t.Fatal("QueueFollowUp returned false")
	}
	origExitCh := mgr.SessionExitChan(sess1.ID)

	// Replace with a brand-new Session object sharing sess1.ID while turn 1 is still draining.
	replacement := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
	replacement.ID = sess1.ID
	replacement.Title = "replaced"
	mgr.PutSession(replacement)

	select {
	case <-turn1Canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("PutSession did not cancel draining turn 1")
	}

	// Draining occupancy MUST still be held: IsRunning, AnyRunning, and SessionExitChan!
	if !mgr.IsRunning(sess1.ID) {
		t.Fatal("IsRunning returned false while old turn was still draining")
	}
	if !mgr.AnyRunning() {
		t.Fatal("AnyRunning returned false while old turn was still draining")
	}
	queriedExitCh := mgr.SessionExitChan(sess1.ID)
	select {
	case <-origExitCh:
		t.Fatal("origExitCh closed before turn 1 backend exited")
	default:
	}
	select {
	case <-queriedExitCh:
		t.Fatal("SessionExitChan returned already-closed channel while turn 1 backend was still draining")
	default:
	}

	// Queued follow-up + attachment MUST be preserved in PendingReconfirmEntries (NOT dropped!).
	reconfirm := mgr.PendingReconfirmEntries(sess1.ID)
	if len(reconfirm) != 1 || reconfirm[0].Text != "queued follow-up with attachment" ||
		len(reconfirm[0].Attachments) != 1 || reconfirm[0].Attachments[0].Path != "note.txt" ||
		reconfirm[0].Attachments[0].Content != "important\n" {
		t.Fatalf("PendingReconfirmEntries after PutSession replacement = %+v; want preserved queued follow-up + attachment", reconfirm)
	}

	// Second writable blocking turn on the SAME directory (both on replaced session ID
	// AND on a second distinct session ID) MUST be rejected before entering backend!
	if err := mgr.SendPromptWait(context.Background(), replacement, backend.ID(), "turn 2 same session", nil); err == nil {
		t.Fatal("second writable turn on replaced session succeeded while turn 1 was draining")
	}
	peer := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
	mgr.PutSession(peer)
	if err := mgr.SendPromptWait(context.Background(), peer, backend.ID(), "turn 2 peer same dir", nil); err == nil {
		t.Fatal("second writable turn on peer session sharing workdir succeeded while turn 1 was draining")
	}
	if maxConcurrent.Load() > 1 {
		t.Fatalf("max concurrent backend turns = %d; want <= 1", maxConcurrent.Load())
	}
	if calls.Load() != 1 {
		t.Fatalf("backend calls while draining = %d; want 1", calls.Load())
	}

	// Release turn 1 so it genuinely exits; exit channels close and subsequent turn succeeds cleanly.
	close(releaseTurn1)
	select {
	case <-queriedExitCh:
	case <-time.After(5 * time.Second):
		t.Fatal("queriedExitCh did not close after turn 1 exited")
	}
	select {
	case <-origExitCh:
	case <-time.After(5 * time.Second):
		t.Fatal("origExitCh did not close after turn 1 exited")
	}
	if mgr.IsRunning(sess1.ID) {
		t.Fatal("IsRunning still true after turn 1 exited")
	}
	if mgr.AnyRunning() {
		t.Fatal("AnyRunning still true after turn 1 exited")
	}

	if err := mgr.SendPromptWait(context.Background(), replacement, backend.ID(), "turn 2 after drain", nil); err != nil {
		t.Fatalf("SendPromptWait after drain completed failed: %v", err)
	}
	if maxConcurrent.Load() != 1 {
		t.Fatalf("max concurrent backend turns = %d; want 1", maxConcurrent.Load())
	}
	if calls.Load() != 2 {
		t.Fatalf("total backend calls = %d; want 2", calls.Load())
	}
}

func TestR11TwoWindowRenamePreservesNewerHistoryAndReceipt(t *testing.T) {
	variants := []string{
		"loaded-after-A",
		"preloaded-separate-store",
		"preloaded-shared-store",
		"preloaded-symlink-store-dir",
		"preloaded-symlink-workspace-dir",
	}
	for _, variant := range variants {
		t.Run(variant, func(t *testing.T) {
			ws := t.TempDir()
			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)

			var storeB *SessionStore
			wsB := ws
			switch variant {
			case "loaded-after-A", "preloaded-separate-store":
				storeB = NewSessionStore(baseDir)
			case "preloaded-shared-store":
				storeB = storeA
			case "preloaded-symlink-store-dir":
				linkDir := filepath.Join(t.TempDir(), "store-link")
				if err := os.Symlink(baseDir, linkDir); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
				storeB = NewSessionStore(linkDir)
			case "preloaded-symlink-workspace-dir":
				linkWS := filepath.Join(t.TempDir(), "ws-link")
				if err := os.Symlink(ws, linkWS); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
				storeB = storeA
				wsB = linkWS
			}

			// Seed initial session with 1 historical message.
			seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
			seed.Title = "initial title"
			seed.Messages = []Message{
				{ID: "u0", Role: "user", Text: "seed msg", Done: true},
			}
			if err := storeA.Save(seed); err != nil {
				t.Fatalf("seed storeA.Save: %v", err)
			}

			var totalCalls atomic.Int32
			newBackend := func() *scheduledBackend {
				return &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
					totalCalls.Add(1)
					emit(Event{Kind: EventTextDelta, Text: "handled delivery"})
					emit(Event{Kind: EventDone})
					return nil
				}}
			}

			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			backendA := newBackend()
			mgrA.RegisterBackend(backendA)

			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()
			backendB := newBackend()
			mgrB.RegisterBackend(backendB)

			rtA := mgrA.GetRuntime(ws, seed.ID)
			if rtA == nil || rtA.Session == nil {
				t.Fatal("mgrA failed to load seeded session")
			}

			if variant != "loaded-after-A" {
				if rtB := mgrB.GetRuntime(wsB, seed.ID); rtB == nil || rtB.Session == nil {
					t.Fatalf("variant=%s mgrB failed to pre-load seeded session", variant)
				}
			}

			const deliveryID = "dlv-r11-p0-1"
			if err := mgrA.SendDeliveryWaitIfIdle(context.Background(), rtA.Session, backendA.ID(), "delivery from A", deliveryID); err != nil {
				t.Fatalf("variant=%s SendDeliveryWaitIfIdle on A: %v", variant, err)
			}
			mgrA.turnWG.Wait()

			afterA, err := storeA.Load(ws, seed.ID)
			if err != nil {
				t.Fatalf("storeA.Load after A: %v", err)
			}
			if len(afterA.Messages) != 3 || len(afterA.AcceptedDeliveryIDs) != 1 || afterA.AcceptedDeliveryIDs[0] != deliveryID {
				t.Fatalf("variant=%s disk after A = msgs:%d receipts:%v; want 3 msgs and [%s]",
					variant, len(afterA.Messages), afterA.AcceptedDeliveryIDs, deliveryID)
			}

			// Window B only renames the session (and toggles pin) without reloading.
			if err := mgrB.RenameSession(wsB, seed.ID, "renamed by B"); err != nil {
				t.Fatalf("variant=%s mgrB.RenameSession: %v", variant, err)
			}
			pinned, err := mgrB.TogglePinSession(wsB, seed.ID)
			if err != nil || !pinned {
				t.Fatalf("variant=%s mgrB.TogglePinSession = (%v, %v); want (true, nil)", variant, pinned, err)
			}

			diskAfterB, err := storeA.Load(ws, seed.ID)
			if err != nil {
				t.Fatalf("storeA.Load after B rename: %v", err)
			}
			if diskAfterB.Title != "renamed by B" || !diskAfterB.Pinned {
				t.Fatalf("variant=%s disk metadata = title:%q pinned:%v; want title:%q pinned:true",
					variant, diskAfterB.Title, diskAfterB.Pinned, "renamed by B")
			}
			if len(diskAfterB.Messages) != 3 {
				t.Fatalf("variant=%s disk messages len = %d; want 3 (newer history lost!)", variant, len(diskAfterB.Messages))
			}
			if len(diskAfterB.AcceptedDeliveryIDs) != 1 || diskAfterB.AcceptedDeliveryIDs[0] != deliveryID {
				t.Fatalf("variant=%s disk receipts = %v; want [%s]", variant, diskAfterB.AcceptedDeliveryIDs, deliveryID)
			}

			// New Manager C reloads disk and replays the same deliveryID: MUST be rejected!
			mgrC := NewManager(nil, NewSessionStore(baseDir), nil)
			defer mgrC.Close()
			backendC := newBackend()
			mgrC.RegisterBackend(backendC)
			rtC := mgrC.GetRuntime(ws, seed.ID)
			if rtC == nil || rtC.Session == nil {
				t.Fatal("mgrC failed to load session from disk")
			}
			if err := mgrC.SendDeliveryWaitIfIdle(context.Background(), rtC.Session, backendC.ID(), "duplicate replay", deliveryID); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
				t.Fatalf("variant=%s mgrC replay = %v; want ErrDeliveryAlreadyAccepted", variant, err)
			}
			if totalCalls.Load() != 1 {
				t.Fatalf("variant=%s total backend calls = %d; want 1", variant, totalCalls.Load())
			}
		})
	}

	t.Run("UnmergeableWholeSnapshotWriteFromStaleWindowReturnsConflict", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)

		seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
		seed.Title = "seed"
		seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
		if err := storeA.Save(seed); err != nil {
			t.Fatalf("storeA.Save: %v", err)
		}

		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		var bCalls atomic.Int32
		backendA := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			emit(Event{Kind: EventTextDelta, Text: "from A"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		backendB := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			bCalls.Add(1)
			emit(Event{Kind: EventTextDelta, Text: "from B"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgrA.RegisterBackend(backendA)
		mgrB.RegisterBackend(backendB)

		rtA := mgrA.GetRuntime(ws, seed.ID)
		rtB := mgrB.GetRuntime(ws, seed.ID)

		if err := mgrA.SendDeliveryWaitIfIdle(context.Background(), rtA.Session, backendA.ID(), "A delivery", "dlv-conflict-1"); err != nil {
			t.Fatalf("A SendDeliveryWaitIfIdle: %v", err)
		}
		mgrA.turnWG.Wait()

		// Stale B attempts a non-delivery whole-snapshot write via SendPromptWait: MUST fail with ErrSessionVersionConflict!
		err := mgrB.SendPromptWait(context.Background(), rtB.Session, backendB.ID(), "stale B prompt", nil)
		if !errors.Is(err, ErrSessionVersionConflict) {
			t.Fatalf("stale B SendPromptWait = %v; want ErrSessionVersionConflict", err)
		}
		if bCalls.Load() != 0 {
			t.Fatalf("stale B backend calls = %d; want 0", bCalls.Load())
		}
		diskSnap, err := storeA.Load(ws, seed.ID)
		if err != nil {
			t.Fatalf("storeA.Load: %v", err)
		}
		if len(diskSnap.Messages) != 3 || len(diskSnap.AcceptedDeliveryIDs) != 1 || diskSnap.AcceptedDeliveryIDs[0] != "dlv-conflict-1" {
			t.Fatalf("disk clobbered by stale B: msgs=%d receipts=%v", len(diskSnap.Messages), diskSnap.AcceptedDeliveryIDs)
		}
	})
}

func TestR11SharedDeliveryReceiptAcrossPreloadedManagersAndConcurrentRace(t *testing.T) {
	t.Run("PreloadedBAfterACompletedAndClosed", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)

		seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
		seed.Title = "shared receipt"
		seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
		if err := storeA.Save(seed); err != nil {
			t.Fatalf("storeA.Save: %v", err)
		}

		var totalCalls atomic.Int32
		newBackend := func() *scheduledBackend {
			return &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
				totalCalls.Add(1)
				emit(Event{Kind: EventTextDelta, Text: "ok"})
				emit(Event{Kind: EventDone})
				return nil
			}}
		}

		// B loads BEFORE A processes the delivery.
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()
		backendB := newBackend()
		mgrB.RegisterBackend(backendB)
		rtB := mgrB.GetRuntime(ws, seed.ID)
		if rtB == nil || rtB.Session == nil {
			t.Fatal("mgrB failed to pre-load session")
		}

		// A loads, completes the delivery, and closes.
		mgrA := NewManager(nil, storeA, nil)
		backendA := newBackend()
		mgrA.RegisterBackend(backendA)
		rtA := mgrA.GetRuntime(ws, seed.ID)
		const deliveryID = "dlv-r11-shared-1"
		if err := mgrA.SendDeliveryWaitIfIdle(context.Background(), rtA.Session, backendA.ID(), "delivery body", deliveryID); err != nil {
			t.Fatalf("mgrA SendDeliveryWaitIfIdle: %v", err)
		}
		mgrA.Close()

		// B (still holding its stale pre-loaded Session!) MUST observe the receipt.
		if !mgrB.HasAcceptedDelivery(seed.ID, deliveryID) {
			t.Fatal("pre-loaded mgrB.HasAcceptedDelivery = false; want true")
		}
		if err := mgrB.SendDeliveryWaitIfIdle(context.Background(), rtB.Session, backendB.ID(), "duplicate on B", deliveryID); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
			t.Fatalf("pre-loaded mgrB duplicate delivery = %v; want ErrDeliveryAlreadyAccepted", err)
		}
		if totalCalls.Load() != 1 {
			t.Fatalf("total backend calls = %d; want 1", totalCalls.Load())
		}

		// Verify disk still preserves A's 3 messages and receipt.
		diskSnap, err := storeB.Load(ws, seed.ID)
		if err != nil {
			t.Fatalf("storeB.Load: %v", err)
		}
		if len(diskSnap.Messages) != 3 || len(diskSnap.AcceptedDeliveryIDs) != 1 || diskSnap.AcceptedDeliveryIDs[0] != deliveryID {
			t.Fatalf("disk after rejected B replay = msgs:%d receipts:%v; want 3 msgs and [%s]",
				len(diskSnap.Messages), diskSnap.AcceptedDeliveryIDs, deliveryID)
		}

		// Simulate process restart by dropping the in-process coordinator entry
		// while B still holds a stale snapshot, then verify disk fallback works.
		key := storeB.fileCoordKey(ws, seed.ID)
		sessionFileCoordsMu.Lock()
		delete(sessionFileCoords, key)
		sessionFileCoordsMu.Unlock()

		if !mgrB.HasAcceptedDelivery(seed.ID, deliveryID) {
			t.Fatal("restart-recovery HasAcceptedDelivery = false; want true")
		}
		if err := mgrB.SendDeliveryWaitIfIdle(context.Background(), rtB.Session, backendB.ID(), "post-restart dup", deliveryID); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
			t.Fatalf("post-restart duplicate delivery = %v; want ErrDeliveryAlreadyAccepted", err)
		}
		if totalCalls.Load() != 1 {
			t.Fatalf("post-restart total backend calls = %d; want 1", totalCalls.Load())
		}

		// Now B receives a SECOND distinct delivery: B MUST merge A's 3 messages
		// and dlv-r11-shared-1 instead of overwriting disk with B's stale 1-msg copy!
		const deliveryID2 = "dlv-r11-shared-2"
		if err := mgrB.SendDeliveryWaitIfIdle(context.Background(), rtB.Session, backendB.ID(), "second delivery", deliveryID2); err != nil {
			t.Fatalf("mgrB second distinct delivery: %v", err)
		}
		if totalCalls.Load() != 2 {
			t.Fatalf("total backend calls after second distinct delivery = %d; want 2", totalCalls.Load())
		}
		diskAfter2, err := storeB.Load(ws, seed.ID)
		if err != nil {
			t.Fatalf("storeB.Load after 2nd delivery: %v", err)
		}
		if len(diskAfter2.Messages) != 5 || len(diskAfter2.AcceptedDeliveryIDs) != 2 {
			t.Fatalf("disk after 2nd delivery = msgs:%d receipts:%v; want 5 msgs and 2 receipts",
				len(diskAfter2.Messages), diskAfter2.AcceptedDeliveryIDs)
		}
	})

	t.Run("ConcurrentRaceAcrossTwoWindowsSingleExecutionAndRetryAfterRejection", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)

		seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
		seed.Title = "concurrent delivery race"
		seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
		if err := storeA.Save(seed); err != nil {
			t.Fatalf("storeA.Save: %v", err)
		}

		var totalCalls atomic.Int32
		newBackend := func() *scheduledBackend {
			return &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
				totalCalls.Add(1)
				emit(Event{Kind: EventTextDelta, Text: "race ok"})
				emit(Event{Kind: EventDone})
				return nil
			}}
		}

		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		backendA := newBackend()
		mgrA.RegisterBackend(backendA)

		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()
		backendB := newBackend()
		mgrB.RegisterBackend(backendB)

		rtA := mgrA.GetRuntime(ws, seed.ID)
		rtB := mgrB.GetRuntime(ws, seed.ID)

		// First: A fails admission (simulating ACK/admission failure), then B retries cleanly.
		const retryDeliveryID = "dlv-r11-retry-after-fail"
		mgrA.SetBeforeTurnStartHook(func(TurnStartAdmission) error {
			return errors.New("admission rejected on A")
		})
		admitFailCh := make(chan error, 1)
		if err := mgrA.SendDeliveryIfIdleWithAdmission(context.Background(), rtA.Session, backendA.ID(), "attempt 1", nil, retryDeliveryID, func(err error) {
			admitFailCh <- err
		}); err != nil {
			t.Fatalf("mgrA SendDeliveryIfIdleWithAdmission: %v", err)
		}
		if err := <-admitFailCh; err == nil {
			t.Fatal("expected non-nil admission error when beforeTurnStart rejects")
		}
		mgrA.turnWG.Wait()
		if mgrA.HasAcceptedDelivery(seed.ID, retryDeliveryID) || mgrB.HasAcceptedDelivery(seed.ID, retryDeliveryID) {
			t.Fatal("rejected delivery leaked receipt")
		}
		if err := mgrB.SendDeliveryWaitIfIdle(context.Background(), rtB.Session, backendB.ID(), "retry on B", retryDeliveryID); err != nil {
			t.Fatalf("retry on B after A rejection failed: %v", err)
		}
		if totalCalls.Load() != 1 {
			t.Fatalf("calls after retry on B = %d; want 1", totalCalls.Load())
		}
		if !mgrA.HasAcceptedDelivery(seed.ID, retryDeliveryID) {
			t.Fatal("mgrA must see receipt committed by B")
		}

		// Second: A and B race concurrently on a new DeliveryID while A holds the
		// process-wide provisional reservation inside beforeTurnStart.
		const raceDeliveryID = "dlv-r11-concurrent-race"
		enteredHook := make(chan struct{})
		releaseHook := make(chan struct{})
		mgrA.SetBeforeTurnStartHook(func(TurnStartAdmission) error {
			close(enteredHook)
			<-releaseHook
			return nil
		})

		admitACh := make(chan error, 1)
		if err := mgrA.SendDeliveryIfIdleWithAdmission(context.Background(), rtA.Session, backendA.ID(), "race A", nil, raceDeliveryID, func(err error) {
			admitACh <- err
		}); err != nil {
			t.Fatalf("mgrA race start: %v", err)
		}
		select {
		case <-enteredHook:
		case <-time.After(5 * time.Second):
			t.Fatal("mgrA did not enter beforeTurnStart")
		}

		// While A holds the process-wide provisional reservation, B MUST be rejected with ErrSessionBusy!
		if err := mgrB.SendDeliveryIfIdleWithAdmission(context.Background(), rtB.Session, backendB.ID(), "race B", nil, raceDeliveryID, nil); !errors.Is(err, ErrSessionBusy) {
			close(releaseHook)
			t.Fatalf("concurrent B during A provisional reservation = %v; want ErrSessionBusy", err)
		}

		close(releaseHook)
		if err := <-admitACh; err != nil {
			t.Fatalf("mgrA race onAdmitted = %v; want nil", err)
		}
		mgrA.turnWG.Wait()

		if totalCalls.Load() != 2 {
			t.Fatalf("total backend calls after concurrent race = %d; want 2 (1 retry + 1 race)", totalCalls.Load())
		}
		// After A finishes, B MUST see ErrDeliveryAlreadyAccepted.
		if err := mgrB.SendDeliveryWaitIfIdle(context.Background(), rtB.Session, backendB.ID(), "race B late", raceDeliveryID); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
			t.Fatalf("late B after race A finished = %v; want ErrDeliveryAlreadyAccepted", err)
		}
		if totalCalls.Load() != 2 {
			t.Fatalf("total backend calls after late B = %d; want 2", totalCalls.Load())
		}
	})
}

func TestR11DeletedSessionNeverResurrectsOnStalePutSessionOrDirectSave(t *testing.T) {
	t.Run("StalePutSessionAfterDelete", func(t *testing.T) {
		for _, tc := range []string{"existing-replaced", "unmounted-then-put", "control-no-remount"} {
			t.Run(tc, func(t *testing.T) {
				ws := t.TempDir()
				baseDir := t.TempDir()
				storeA := NewSessionStore(baseDir)
				storeB := NewSessionStore(baseDir)

				seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
				seed.Title = "to be deleted"
				seed.Messages = []Message{{ID: "u0", Role: "user", Text: "hello", Done: true}}
				if err := storeA.Save(seed); err != nil {
					t.Fatalf("storeA.Save: %v", err)
				}

				// A pre-reads snapshot before B deletes.
				staleSnap, err := storeA.Load(ws, seed.ID)
				if err != nil {
					t.Fatalf("storeA.Load staleSnap: %v", err)
				}

				mgrA := NewManager(nil, storeA, nil)
				defer mgrA.Close()
				mgrB := NewManager(nil, storeB, nil)
				defer mgrB.Close()

				if tc == "existing-replaced" || tc == "control-no-remount" {
					if rt := mgrA.GetRuntime(ws, seed.ID); rt == nil {
						t.Fatal("mgrA.GetRuntime failed before delete")
					}
				}

				// Window B deletes the session.
				if err := mgrB.DeleteSession(ws, seed.ID); err != nil {
					t.Fatalf("mgrB.DeleteSession: %v", err)
				}
				if _, err := storeB.Load(ws, seed.ID); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected file deleted immediately, got err=%v", err)
				}

				// Window A re-mounts the stale pre-delete snapshot (except in control).
				if tc == "existing-replaced" || tc == "unmounted-then-put" {
					mgrA.PutSession(staleSnap)
				}

				// Late rename MUST fail with ErrSessionReplaced and MUST NOT recreate the file!
				if err := mgrA.RenameSession(ws, seed.ID, "zombie title"); !errors.Is(err, ErrSessionReplaced) {
					t.Fatalf("tc=%s mgrA.RenameSession = %v; want ErrSessionReplaced", tc, err)
				}
				if diskSnap, err := storeB.Load(ws, seed.ID); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("tc=%s deleted session resurrected on disk! snap=%+v err=%v", tc, diskSnap, err)
				}
			})
		}

		// Contrast: brand-new user-created draft session saves cleanly.
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			emit(Event{Kind: EventTextDelta, Text: "fresh reply"})
			emit(Event{Kind: EventDone})
			return nil
		}}
		mgr.RegisterBackend(backend)

		fresh := NewDraftSession(ws, backend.ID(), backend.Kind(), "model", ModeAgent, ApprovalAuto)
		mgr.PutSession(fresh)
		if err := mgr.SendPromptWait(context.Background(), fresh, backend.ID(), "brand new prompt", nil); err != nil {
			t.Fatalf("fresh draft SendPromptWait: %v", err)
		}
		if loaded, err := store.Load(ws, fresh.ID); err != nil || len(loaded.Messages) != 2 {
			t.Fatalf("fresh session not persisted cleanly: loaded=%+v err=%v", loaded, err)
		}
	})

	t.Run("DirectSavePausedBeforeDelete", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			sameStore   bool
			freshStruct bool
		}{
			{name: "separate-stores-loaded", sameStore: false, freshStruct: false},
			{name: "separate-stores-unloaded", sameStore: false, freshStruct: true},
			{name: "same-store-loaded", sameStore: true, freshStruct: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ws := t.TempDir()
				baseDir := t.TempDir()
				store1 := NewSessionStore(baseDir)
				store2 := NewSessionStore(baseDir)
				if tc.sameStore {
					store2 = store1
				}

				seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
				seed.Title = "direct save seed"
				seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
				if err := store1.Save(seed); err != nil {
					t.Fatalf("initial store1.Save: %v", err)
				}

				var toSave *Session
				if tc.freshStruct {
					toSave = &Session{
						ID:            seed.ID,
						WorkspaceRoot: ws,
						Title:         "stale direct save",
						Messages:      []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}},
					}
				} else {
					loaded, err := store1.Load(ws, seed.ID)
					if err != nil {
						t.Fatalf("store1.Load: %v", err)
					}
					loaded.Title = "stale direct save"
					toSave = loaded
				}

				formalPath := store1.sessionFilePath(ws, seed.ID)
				dir := filepath.Dir(formalPath)

				// Hold store1.saveMu so store1.Save prepares & writes its temp file, then blocks before commit.
				store1.saveMu.Lock()
				saveErrCh := make(chan error, 1)
				go func() {
					saveErrCh <- store1.Save(toSave)
				}()

				// Wait until the temporary file has been written to disk.
				deadline := time.Now().Add(5 * time.Second)
				sawTmp := false
				for time.Now().Before(deadline) {
					entries, _ := os.ReadDir(dir)
					for _, ent := range entries {
						if strings.HasPrefix(ent.Name(), ".sess-") && strings.HasSuffix(ent.Name(), ".tmp") {
							if info, err := ent.Info(); err == nil && info.Size() > 0 {
								sawTmp = true
								break
							}
						}
					}
					if sawTmp {
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
				if !sawTmp {
					store1.saveMu.Unlock()
					t.Fatal("store1.Save did not create temp file before blocking on saveMu")
				}

				// Delete via store2 (even when store2 == store1, must NEVER deadlock!).
				if err := store2.Delete(ws, seed.ID); err != nil {
					store1.saveMu.Unlock()
					t.Fatalf("store2.Delete: %v", err)
				}
				if _, err := os.Stat(formalPath); !errors.Is(err, os.ErrNotExist) {
					store1.saveMu.Unlock()
					t.Fatalf("formal path still exists after Delete: err=%v", err)
				}

				// Release store1.saveMu: paused Save MUST reject with ErrSessionReplaced!
				store1.saveMu.Unlock()
				select {
				case err := <-saveErrCh:
					if !errors.Is(err, ErrSessionReplaced) {
						t.Fatalf("paused store1.Save = %v; want ErrSessionReplaced", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("paused store1.Save timed out after releasing saveMu")
				}

				if _, err := os.Stat(formalPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deleted session resurrected on disk after direct Save: err=%v", err)
				}
			})
		}
	})
}

func TestR11RebindRollbackAcrossManagersPreservesNewerTitleAndMessages(t *testing.T) {
	subcases := []string{
		"other-window-original-binding",
		"other-window-staged-binding-copy",
		"same-manager-rename",
		"other-window-delete",
		"corrupt-newer-file-conflict",
	}
	for _, sc := range subcases {
		t.Run(sc, func(t *testing.T) {
			repoDir, wtDir := initTestGitRepoWithWorktree(t)

			origGitDir, origInstID, origBranch, err := StampWorktreeInstanceID(wtDir, repoDir)
			if err != nil {
				t.Fatalf("StampWorktreeInstanceID orig: %v", err)
			}
			runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
			runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")

			hostEng, err := engine.New(repoDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer hostEng.Close()
			hostEng.ConfigureLSPs(nil)

			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)

			mgrA := NewManager(hostEng, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			sessA := NewDraftSession(repoDir, "openai-r11-rebind", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
			sessA.Title = "original"
			sessA.TargetID = "tgt-r11-rebind"
			sessA.BoundWorkdir = wtDir
			sessA.BoundRepoRoot = repoDir
			sessA.BoundIsWorktree = true
			sessA.BoundWorktreeGitDir = origGitDir
			sessA.BoundWorktreeInstanceID = origInstID
			sessA.BoundWorktreeBranch = origBranch
			sessA.Messages = []Message{
				{ID: "u0", Role: "user", Text: "first message", Done: true},
			}
			if err := storeA.Save(sessA); err != nil {
				t.Fatalf("storeA.Save: %v", err)
			}
			origCopyFromB, err := storeB.Load(repoDir, sessA.ID)
			if err != nil {
				t.Fatalf("storeB.Load orig: %v", err)
			}
			mgrA.PutSession(sessA)

			preview, err := mgrA.PrepareWorktreeRebind(sessA.ID)
			if err != nil {
				t.Fatalf("PrepareWorktreeRebind: %v", err)
			}
			if preview.WorktreeInstanceID == origInstID {
				t.Fatalf("expected distinct new worktree instance ID from %q", origInstID)
			}

			sentinelFinErr := errors.New("simulated finalize conflict")
			var rollbackHookCalled atomic.Bool

			rebindErr := mgrA.RebindWorktreeInstanceTx2(sessA.ID, WorktreeRebindExpectation{
				InstanceID: preview.WorktreeInstanceID,
				GitDir:     preview.WorktreeGitDir,
				Branch:     preview.WorktreeBranch,
				HasBranch:  true,
			}, nil, func(p WorktreeRebindPreview) error {
				// Note: origRT.Session == sessA stays attached in Manager A for ALL subcases!
				switch sc {
				case "other-window-original-binding":
					// Independent Window B refreshes the current version, preserves the
					// original binding, and commits "later" + 2nd message (stale-version
					// direct Store.Save is properly rejected with ErrSessionVersionConflict).
					staleCopy := cloneSession(origCopyFromB)
					staleCopy.Title = "stale-rejected"
					if err := storeB.Save(&staleCopy); !errors.Is(err, ErrSessionVersionConflict) {
						t.Errorf("stale storeB.Save(origCopyFromB) = %v; want ErrSessionVersionConflict", err)
					}
					latestB, loadErr := storeB.Load(repoDir, sessA.ID)
					if loadErr != nil {
						t.Errorf("storeB.Load(latest): %v", loadErr)
						return sentinelFinErr
					}
					latestB.BoundIsWorktree = origCopyFromB.BoundIsWorktree
					latestB.BoundWorkdir = origCopyFromB.BoundWorkdir
					latestB.BoundRepoRoot = origCopyFromB.BoundRepoRoot
					latestB.BoundWorktreeGitDir = origCopyFromB.BoundWorktreeGitDir
					latestB.BoundWorktreeInstanceID = origCopyFromB.BoundWorktreeInstanceID
					latestB.BoundWorktreeBranch = origCopyFromB.BoundWorktreeBranch
					latestB.BoundWorktreeDetached = origCopyFromB.BoundWorktreeDetached
					latestB.Title = "later"
					latestB.Messages = append(latestB.Messages, Message{ID: "u1", Role: "user", Text: "from B orig", Done: true})
					if err := storeB.Save(latestB); err != nil {
						t.Errorf("storeB.Save(refreshed orig): %v", err)
					}
					verify, err := storeB.Load(repoDir, sessA.ID)
					if err != nil || verify.Title != "later" || len(verify.Messages) != 2 {
						t.Errorf("pre-conflict disk check failed: err=%v snap=%+v", err, verify)
					}
				case "other-window-staged-binding-copy":
					// Independent Window B loads the Step-6 staged file (carrying newInstID),
					// sets Title="later" + appends 2nd message, and saves via storeB.
					staged, err := storeB.Load(repoDir, sessA.ID)
					if err != nil {
						t.Errorf("storeB.Load(staged): %v", err)
						return sentinelFinErr
					}
					if staged.BoundWorktreeInstanceID != preview.WorktreeInstanceID {
						t.Errorf("expected staged instanceID %q, got %q", preview.WorktreeInstanceID, staged.BoundWorktreeInstanceID)
					}
					staged.Title = "later"
					staged.Messages = append(staged.Messages, Message{ID: "u1", Role: "user", Text: "from B staged", Done: true})
					if err := storeB.Save(staged); err != nil {
						t.Errorf("storeB.Save(staged): %v", err)
					}
				case "same-manager-rename":
					if err := mgrA.RenameSession(repoDir, sessA.ID, "same-mgr-title"); err != nil {
						t.Errorf("mgrA.RenameSession: %v", err)
					}
				case "other-window-delete":
					if err := mgrB.DeleteSession(repoDir, sessA.ID); err != nil {
						t.Errorf("mgrB.DeleteSession: %v", err)
					}
				case "corrupt-newer-file-conflict":
					// Simulate an external writer corrupting the session file after Step 6.
					p := storeB.sessionFilePath(repoDir, sessA.ID)
					coord := sessionFileCoordFor(p)
					coord.mu.Lock()
					_ = os.WriteFile(p, []byte("{corrupt json"), 0o600)
					coord.commitSeq++
					coord.mu.Unlock()
				}
				return sentinelFinErr
			}, func() error {
				rollbackHookCalled.Store(true)
				return nil
			})

			if !errors.Is(rebindErr, sentinelFinErr) {
				t.Fatalf("sc=%s RebindWorktreeInstanceTx2 = %v; want %v", sc, rebindErr, sentinelFinErr)
			}
			if !rollbackHookCalled.Load() {
				t.Fatalf("sc=%s expected rollbackHook to run", sc)
			}

			// Manager A's in-memory binding MUST always revert to origInstID.
			memA, ok := mgrA.SessionSnapshot(sessA.ID)
			if !ok || memA.BoundWorktreeInstanceID != origInstID {
				t.Fatalf("sc=%s mgrA memory binding = ok:%v inst:%q; want %q", sc, ok, memA.BoundWorktreeInstanceID, origInstID)
			}

			switch sc {
			case "other-window-original-binding", "other-window-staged-binding-copy":
				diskSnap, err := storeB.Load(repoDir, sessA.ID)
				if err != nil {
					t.Fatalf("sc=%s storeB.Load: %v", sc, err)
				}
				if diskSnap.Title != "later" || len(diskSnap.Messages) != 2 || diskSnap.Messages[1].ID != "u1" {
					t.Fatalf("sc=%s A rollback clobbered Window B! title=%q msgs=%d",
						sc, diskSnap.Title, len(diskSnap.Messages))
				}
				if diskSnap.BoundWorktreeInstanceID != origInstID {
					t.Fatalf("sc=%s disk BoundWorktreeInstanceID = %q; want %q",
						sc, diskSnap.BoundWorktreeInstanceID, origInstID)
				}
			case "same-manager-rename":
				diskSnap, err := storeA.Load(repoDir, sessA.ID)
				if err != nil {
					t.Fatalf("sc=%s storeA.Load: %v", sc, err)
				}
				if diskSnap.Title != "same-mgr-title" || memA.Title != "same-mgr-title" {
					t.Fatalf("sc=%s title lost: mem=%q disk=%q", sc, memA.Title, diskSnap.Title)
				}
				if diskSnap.BoundWorktreeInstanceID != origInstID {
					t.Fatalf("sc=%s disk BoundWorktreeInstanceID = %q; want %q", sc, diskSnap.BoundWorktreeInstanceID, origInstID)
				}
			case "other-window-delete":
				if diskSnap, err := storeB.Load(repoDir, sessA.ID); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("sc=%s deleted file resurrected: snap=%+v err=%v", sc, diskSnap, err)
				}
			case "corrupt-newer-file-conflict":
				if !errors.Is(rebindErr, ErrSessionVersionConflict) {
					t.Fatalf("sc=%s expected ErrSessionVersionConflict joined into %v", sc, rebindErr)
				}
				raw, err := os.ReadFile(storeB.sessionFilePath(repoDir, sessA.ID))
				if err != nil || string(raw) != "{corrupt json" {
					t.Fatalf("sc=%s expected unreadable file left read-only, got raw=%q err=%v", sc, string(raw), err)
				}
			}
		})
	}
}

func TestR11ReceiptCommitCancelBeforeRenameRejectsAdmissionAndAfterCommitKeepsReceipt(t *testing.T) {
	t.Run("CancelBeforeRename", func(t *testing.T) {
		for _, mode := range []string{"parent-ctx-cancel", "manager-cancel"} {
			t.Run(mode, func(t *testing.T) {
				ws := t.TempDir()
				store := NewSessionStore(t.TempDir())
				mgr := NewManager(nil, store, nil)
				defer mgr.Close()

				seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
				seed.Title = "late receipt cancel"
				seed.Messages = []Message{{ID: "u0", Role: "user", Text: "prior", Done: true}}
				if err := store.Save(seed); err != nil {
					t.Fatalf("store.Save: %v", err)
				}
				mgr.PutSession(seed)

				var calls atomic.Int32
				var canceledAtEntry atomic.Int32
				backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
					calls.Add(1)
					if ctx.Err() != nil {
						canceledAtEntry.Add(1)
						return ctx.Err()
					}
					emit(Event{Kind: EventTextDelta, Text: "handled"})
					emit(Event{Kind: EventDone})
					return nil
				}}
				mgr.RegisterBackend(backend)

				const deliveryID = "dlv-r11-late-cancel"
				formalPath := store.sessionFilePath(ws, seed.ID)
				dir := filepath.Dir(formalPath)

				// Pause store.saveMu right after beforeTurnStart returns so the receipt
				// save writes its temp file containing deliveryID and blocks before os.Rename.
				var paused atomic.Bool
				mgr.SetBeforeTurnStartHook(func(TurnStartAdmission) error {
					if paused.CompareAndSwap(false, true) {
						store.saveMu.Lock()
					}
					return nil
				})

				parentCtx, parentCancel := context.WithCancel(context.Background())
				defer parentCancel()

				admitCh := make(chan error, 1)
				if err := mgr.SendDeliveryIfIdleWithAdmission(parentCtx, seed, backend.ID(), "delivery prompt", nil, deliveryID, func(err error) {
					admitCh <- err
				}); err != nil {
					if paused.Load() {
						store.saveMu.Unlock()
					}
					t.Fatalf("SendDeliveryIfIdleWithAdmission: %v", err)
				}

				// Wait until the temp file containing the receipt exists on disk.
				deadline := time.Now().Add(5 * time.Second)
				sawReceiptTmp := false
				for time.Now().Before(deadline) {
					entries, _ := os.ReadDir(dir)
					for _, ent := range entries {
						if strings.HasPrefix(ent.Name(), ".sess-") && strings.HasSuffix(ent.Name(), ".tmp") {
							if raw, err := os.ReadFile(filepath.Join(dir, ent.Name())); err == nil && strings.Contains(string(raw), deliveryID) {
								sawReceiptTmp = true
								break
							}
						}
					}
					if sawReceiptTmp {
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
				if !sawReceiptTmp {
					store.saveMu.Unlock()
					t.Fatalf("mode=%s receipt temp file containing %q never appeared", mode, deliveryID)
				}

				// Trigger cancellation BEFORE releasing store.saveMu (before os.Rename).
				if mode == "parent-ctx-cancel" {
					parentCancel()
				} else {
					mgr.Cancel(seed.ID)
				}

				// Release store.saveMu; receipt commit MUST abort before os.Rename!
				store.saveMu.Unlock()

				var admitErr error
				select {
				case admitErr = <-admitCh:
				case <-time.After(5 * time.Second):
					t.Fatalf("mode=%s timed out waiting for onAdmitted", mode)
				}
				mgr.turnWG.Wait()

				if admitErr == nil {
					t.Fatalf("mode=%s expected non-nil onAdmitted error (admitted=false), got nil", mode)
				}
				if calls.Load() != 0 || canceledAtEntry.Load() != 0 {
					t.Fatalf("mode=%s backend calls=%d canceledAtEntry=%d; want 0, 0",
						mode, calls.Load(), canceledAtEntry.Load())
				}
				if mgr.HasAcceptedDelivery(seed.ID, deliveryID) {
					t.Fatalf("mode=%s memoryAccepted = true; want false", mode)
				}
				diskSnap, err := store.Load(ws, seed.ID)
				if err != nil {
					t.Fatalf("mode=%s store.Load: %v", mode, err)
				}
				if len(diskSnap.AcceptedDeliveryIDs) != 0 {
					t.Fatalf("mode=%s diskReceipts = %v; want 0", mode, diskSnap.AcceptedDeliveryIDs)
				}
				if len(diskSnap.Messages) != 1 || diskSnap.Messages[0].ID != "u0" {
					t.Fatalf("mode=%s disk messages = %+v; want only [u0]", mode, diskSnap.Messages)
				}
				memSnap, ok := mgr.SessionSnapshot(seed.ID)
				if !ok || len(memSnap.Messages) != 1 || memSnap.Messages[0].ID != "u0" {
					t.Fatalf("mode=%s memory messages = ok:%v msgs:%+v; want only [u0]", mode, ok, memSnap.Messages)
				}

				// Retrying the same DeliveryID with a fresh un-canceled context MUST succeed once!
				mgr.SetBeforeTurnStartHook(nil)
				retryAdmitCh := make(chan error, 1)
				if err := mgr.SendDeliveryIfIdleWithAdmission(context.Background(), seed, backend.ID(), "delivery prompt retry", nil, deliveryID, func(err error) {
					retryAdmitCh <- err
				}); err != nil {
					t.Fatalf("mode=%s retry SendDeliveryIfIdleWithAdmission: %v", mode, err)
				}
				if err := <-retryAdmitCh; err != nil {
					t.Fatalf("mode=%s retry onAdmitted = %v; want nil", mode, err)
				}
				mgr.turnWG.Wait()
				if calls.Load() != 1 || canceledAtEntry.Load() != 0 {
					t.Fatalf("mode=%s after retry: calls=%d canceledAtEntry=%d; want 1, 0",
						mode, calls.Load(), canceledAtEntry.Load())
				}
				if !mgr.HasAcceptedDelivery(seed.ID, deliveryID) {
					t.Fatalf("mode=%s expected HasAcceptedDelivery == true after retry", mode)
				}
			})
		}
	})

	t.Run("CancelAfterCommitKeepsReceipt", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
		seed.Title = "post commit cancel"
		seed.Messages = []Message{{ID: "u0", Role: "user", Text: "prior", Done: true}}
		if err := store.Save(seed); err != nil {
			t.Fatalf("store.Save: %v", err)
		}
		mgr.PutSession(seed)

		enteredBackend := make(chan struct{})
		var calls atomic.Int32
		backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
			calls.Add(1)
			close(enteredBackend)
			<-ctx.Done()
			return ctx.Err()
		}}
		mgr.RegisterBackend(backend)

		const deliveryID = "dlv-r11-post-commit-cancel"
		admitCh := make(chan error, 1)
		if err := mgr.SendDeliveryIfIdleWithAdmission(context.Background(), seed, backend.ID(), "delivery body", nil, deliveryID, func(err error) {
			admitCh <- err
		}); err != nil {
			t.Fatalf("SendDeliveryIfIdleWithAdmission: %v", err)
		}

		select {
		case err := <-admitCh:
			if err != nil {
				t.Fatalf("onAdmitted = %v; want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for onAdmitted(nil)")
		}
		select {
		case <-enteredBackend:
		case <-time.After(5 * time.Second):
			t.Fatal("backend was not entered after receipt commit")
		}

		// Cancel AFTER receipt commit & backend entry.
		mgr.Cancel(seed.ID)
		mgr.turnWG.Wait()

		if calls.Load() != 1 {
			t.Fatalf("calls = %d; want 1", calls.Load())
		}
		if !mgr.HasAcceptedDelivery(seed.ID, deliveryID) {
			t.Fatal("expected memoryAccepted == true after post-commit cancel")
		}
		diskSnap, err := store.Load(ws, seed.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if len(diskSnap.AcceptedDeliveryIDs) != 1 || diskSnap.AcceptedDeliveryIDs[0] != deliveryID {
			t.Fatalf("diskReceipts after post-commit cancel = %v; want [%s]", diskSnap.AcceptedDeliveryIDs, deliveryID)
		}
		// Replaying same deliveryID MUST be rejected.
		if err := mgr.SendDeliveryWaitIfIdle(context.Background(), seed, backend.ID(), "replay", deliveryID); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
			t.Fatalf("replay after post-commit cancel = %v; want ErrDeliveryAlreadyAccepted", err)
		}
	})
}

func TestR12OrdinarySendPromptFailsClosedOnStaleDeleteReadOnlyTargetSwitchAndHistory(t *testing.T) {
	mutations := []struct {
		name    string
		wantErr error
	}{
		{name: "no-change", wantErr: nil},
		{name: "delete", wantErr: ErrSessionReplaced},
		{name: "force-read-only", wantErr: ErrSessionVersionConflict},
		{name: "switch-target", wantErr: ErrSessionVersionConflict},
		{name: "append-history", wantErr: ErrSessionVersionConflict},
		{name: "rename-title", wantErr: ErrSessionVersionConflict},
	}

	for _, mode := range []string{"async-SendPrompt", "blocking-SendPromptWait"} {
		for _, tc := range mutations {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				ws := t.TempDir()
				baseDir := t.TempDir()
				valuePath := filepath.Join(ws, "value.txt")
				if err := os.WriteFile(valuePath, []byte("original\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				storeA := NewSessionStore(baseDir)
				storeB := NewSessionStore(baseDir)

				seed := NewDraftSession(ws, "scheduled-direct", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
				seed.Title = "initial title"
				seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
				if err := storeA.Save(seed); err != nil {
					t.Fatalf("storeA.Save: %v", err)
				}

				mgrA := NewManager(nil, storeA, nil)
				defer mgrA.Close()
				mgrB := NewManager(nil, storeB, nil)
				defer mgrB.Close()

				var calls atomic.Int32
				backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
					calls.Add(1)
					_ = os.WriteFile(valuePath, []byte("updated\n"), 0o644)
					emit(Event{Kind: EventTextDelta, Text: "done"})
					emit(Event{Kind: EventDone})
					return nil
				}}
				mgrA.RegisterBackend(backend)

				rtA := mgrA.GetRuntime(ws, seed.ID)
				if rtA == nil || rtA.Session == nil {
					t.Fatal("mgrA.GetRuntime returned nil")
				}
				rtB := mgrB.GetRuntime(ws, seed.ID)
				if rtB == nil || rtB.Session == nil {
					t.Fatal("mgrB.GetRuntime returned nil")
				}

				switch tc.name {
				case "delete":
					if err := mgrB.DeleteSession(ws, seed.ID); err != nil {
						t.Fatalf("mgrB.DeleteSession: %v", err)
					}
				case "force-read-only":
					if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
						s.ForceReadOnly = true
					}); err != nil {
						t.Fatalf("mgrB ForceReadOnly: %v", err)
					}
				case "switch-target":
					if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
						s.TargetID = "tgt-other-window"
					}); err != nil {
						t.Fatalf("mgrB TargetID: %v", err)
					}
				case "append-history":
					if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
						s.Messages = append(s.Messages, Message{ID: "u-b1", Role: "user", Text: "from B", Done: true})
					}); err != nil {
						t.Fatalf("mgrB append history: %v", err)
					}
				case "rename-title":
					if err := mgrB.RenameSession(ws, seed.ID, "renamed by B"); err != nil {
						t.Fatalf("mgrB RenameSession: %v", err)
					}
				}

				var sendErr error
				if mode == "async-SendPrompt" {
					sendErr = mgrA.SendPrompt(rtA.Session, backend.ID(), "edit value.txt", nil, false)
					mgrA.turnWG.Wait()
				} else {
					sendErr = mgrA.SendPromptWait(context.Background(), rtA.Session, backend.ID(), "edit value.txt", nil)
				}

				if tc.wantErr == nil {
					if sendErr != nil {
						t.Fatalf("no-change send failed: %v", sendErr)
					}
					if calls.Load() != 1 {
						t.Fatalf("no-change backend calls = %d; want 1", calls.Load())
					}
					raw, _ := os.ReadFile(valuePath)
					if string(raw) != "updated\n" {
						t.Fatalf("no-change file = %q; want updated", string(raw))
					}
					disk, err := storeB.Load(ws, seed.ID)
					if err != nil || len(disk.Messages) != 3 {
						t.Fatalf("no-change disk = (%+v, %v); want 3 messages", disk, err)
					}
					return
				}

				if !errors.Is(sendErr, tc.wantErr) {
					t.Fatalf("send error = %v; want %v", sendErr, tc.wantErr)
				}
				if calls.Load() != 0 {
					t.Fatalf("stale send executed backend %d times; want 0", calls.Load())
				}
				raw, _ := os.ReadFile(valuePath)
				if string(raw) != "original\n" {
					t.Fatalf("stale send edited value.txt to %q; want original", string(raw))
				}
				if mgrA.IsRunning(seed.ID) {
					t.Fatal("stale send left session marked running")
				}
				memSnap, ok := mgrA.SessionSnapshot(seed.ID)
				if !ok || len(memSnap.Messages) != 1 {
					t.Fatalf("stale send leaked uncommitted messages in memory: ok=%v msgs=%d", ok, len(memSnap.Messages))
				}

				disk, loadErr := storeB.Load(ws, seed.ID)
				switch tc.name {
				case "delete":
					if !errors.Is(loadErr, os.ErrNotExist) {
						t.Fatalf("deleted session resurrected: disk=%+v err=%v", disk, loadErr)
					}
				case "force-read-only":
					if loadErr != nil || !disk.ForceReadOnly {
						t.Fatalf("disk ForceReadOnly lost: disk=%+v err=%v", disk, loadErr)
					}
				case "switch-target":
					if loadErr != nil || disk.TargetID != "tgt-other-window" {
						t.Fatalf("disk TargetID lost: disk=%+v err=%v", disk, loadErr)
					}
				case "append-history":
					if loadErr != nil || len(disk.Messages) != 2 || disk.Messages[1].ID != "u-b1" {
						t.Fatalf("disk history altered: disk=%+v err=%v", disk, loadErr)
					}
				case "rename-title":
					if loadErr != nil || disk.Title != "renamed by B" || len(disk.Messages) != 1 {
						t.Fatalf("disk title altered: disk=%+v err=%v", disk, loadErr)
					}
				}
			})
		}
	}
}

func TestR12DeliveryRefreshRejectsModeApprovalAndBoundRepoDrift(t *testing.T) {
	cases := []struct {
		name       string
		wantReject bool
		mutateDisk func(t *testing.T, s *Session, repoB string)
		verifyDisk func(t *testing.T, disk *Session, repoB string)
	}{
		{
			name:       "compatible-history-and-title",
			wantReject: false,
			mutateDisk: func(t *testing.T, s *Session, _ string) {
				s.Title = "newer compatible title"
				s.Messages = append(s.Messages, Message{ID: "u-b1", Role: "user", Text: "extra history", Done: true})
			},
			verifyDisk: func(t *testing.T, disk *Session, _ string) {
				if disk.Title != "newer compatible title" || len(disk.Messages) != 4 || disk.Messages[1].ID != "u-b1" {
					t.Fatalf("compatible merge lost history/title: title=%q msgs=%d", disk.Title, len(disk.Messages))
				}
			},
		},
		{
			name:       "mode-ask-and-approval-readonly",
			wantReject: true,
			mutateDisk: func(t *testing.T, s *Session, _ string) {
				s.Mode = ModeAsk
				s.Approval = ApprovalReadOnly
			},
			verifyDisk: func(t *testing.T, disk *Session, _ string) {
				if disk.Mode != ModeAsk || disk.Approval != ApprovalReadOnly {
					t.Fatalf("disk policy clobbered: mode=%s approval=%s", disk.Mode, disk.Approval)
				}
			},
		},
		{
			name:       "approval-readonly-only",
			wantReject: true,
			mutateDisk: func(t *testing.T, s *Session, _ string) {
				s.Approval = ApprovalReadOnly
			},
			verifyDisk: func(t *testing.T, disk *Session, _ string) {
				if disk.Approval != ApprovalReadOnly {
					t.Fatalf("disk approval clobbered: approval=%s", disk.Approval)
				}
			},
		},
		{
			name:       "bound-repo-root-drift",
			wantReject: true,
			mutateDisk: func(t *testing.T, s *Session, repoB string) {
				s.BoundRepoRoot = repoB
			},
			verifyDisk: func(t *testing.T, disk *Session, repoB string) {
				if !sameCanonicalWorkspaceDir(disk.BoundRepoRoot, repoB) {
					t.Fatalf("disk BoundRepoRoot clobbered: got %q want %q", disk.BoundRepoRoot, repoB)
				}
			},
		},
		{
			name:       "scope-root-drift",
			wantReject: true,
			mutateDisk: func(t *testing.T, s *Session, _ string) {
				s.ScopeRoot = "other-root"
			},
			verifyDisk: func(t *testing.T, disk *Session, _ string) {
				if disk.ScopeRoot != "other-root" {
					t.Fatalf("disk ScopeRoot clobbered: got %q", disk.ScopeRoot)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoA := t.TempDir()
			repoB := t.TempDir()
			baseDir := t.TempDir()
			valuePath := filepath.Join(repoA, "value.txt")
			if err := os.WriteFile(valuePath, []byte("original\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)

			seed := NewDraftSession(repoA, "scheduled-direct", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
			seed.Title = "policy drift seed"
			seed.BoundRepoRoot = repoA
			seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
			if err := storeA.Save(seed); err != nil {
				t.Fatalf("storeA.Save: %v", err)
			}

			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			var calls atomic.Int32
			backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
				calls.Add(1)
				_ = os.WriteFile(valuePath, []byte("updated\n"), 0o644)
				emit(Event{Kind: EventTextDelta, Text: "handled"})
				emit(Event{Kind: EventDone})
				return nil
			}}
			mgrA.RegisterBackend(backend)

			rtA := mgrA.GetRuntime(repoA, seed.ID)
			if rtA == nil || rtA.Session == nil {
				t.Fatal("mgrA.GetRuntime returned nil")
			}
			rtB := mgrB.GetRuntime(repoA, seed.ID)
			if rtB == nil || rtB.Session == nil {
				t.Fatal("mgrB.GetRuntime returned nil")
			}

			if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
				tc.mutateDisk(t, s, repoB)
			}); err != nil {
				t.Fatalf("mgrB.UpdateSessionErr: %v", err)
			}

			const deliveryID = "dlv-r12-policy-drift"
			err := mgrA.SendDeliveryWaitIfIdle(context.Background(), rtA.Session, backend.ID(), "deliver", deliveryID)
			if tc.wantReject {
				if !errors.Is(err, ErrSessionVersionConflict) {
					t.Fatalf("SendDeliveryWaitIfIdle = %v; want ErrSessionVersionConflict", err)
				}
				if calls.Load() != 0 {
					t.Fatalf("backend calls = %d; want 0", calls.Load())
				}
				raw, _ := os.ReadFile(valuePath)
				if string(raw) != "original\n" {
					t.Fatalf("value.txt modified to %q; want original", string(raw))
				}
				disk, loadErr := storeB.Load(repoA, seed.ID)
				if loadErr != nil {
					t.Fatalf("storeB.Load: %v", loadErr)
				}
				if len(disk.AcceptedDeliveryIDs) != 0 {
					t.Fatalf("rejected delivery leaked receipt: %v", disk.AcceptedDeliveryIDs)
				}
				tc.verifyDisk(t, disk, repoB)
				return
			}

			if err != nil {
				t.Fatalf("compatible SendDeliveryWaitIfIdle failed: %v", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("compatible backend calls = %d; want 1", calls.Load())
			}
			disk, loadErr := storeB.Load(repoA, seed.ID)
			if loadErr != nil {
				t.Fatalf("storeB.Load: %v", loadErr)
			}
			if len(disk.AcceptedDeliveryIDs) != 1 || disk.AcceptedDeliveryIDs[0] != deliveryID {
				t.Fatalf("compatible disk receipts = %v; want [%s]", disk.AcceptedDeliveryIDs, deliveryID)
			}
			tc.verifyDisk(t, disk, repoB)
		})
	}
}

func TestR12DirectStoreSaveAndSaveWithCommitGateRejectStaleSnapshots(t *testing.T) {
	paths := []string{
		"store-save-loaded",
		"save-with-commit-gate-loaded",
		"session-snapshot-save",
		"paused-inflight-direct-save",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			ws := t.TempDir()
			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)

			seed := NewDraftSession(ws, "scheduled-direct", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
			seed.Title = "seed title"
			seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
			if err := storeA.Save(seed); err != nil {
				t.Fatalf("storeA.Save: %v", err)
			}

			var totalCalls atomic.Int32
			newBackend := func() *scheduledBackend {
				return &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
					totalCalls.Add(1)
					emit(Event{Kind: EventTextDelta, Text: "ok"})
					emit(Event{Kind: EventDone})
					return nil
				}}
			}

			// Window B acquires its stale copy BEFORE Window A runs the delivery.
			var staleB *Session
			var mgrB *Manager
			switch path {
			case "session-snapshot-save":
				mgrB = NewManager(nil, storeB, nil)
				defer mgrB.Close()
				if rtB := mgrB.GetRuntime(ws, seed.ID); rtB == nil {
					t.Fatal("mgrB.GetRuntime returned nil")
				}
				snap, ok := mgrB.SessionSnapshot(seed.ID)
				if !ok {
					t.Fatal("mgrB.SessionSnapshot missing")
				}
				snap.Title = "stale B snapshot title"
				staleB = &snap
			default:
				loaded, err := storeB.Load(ws, seed.ID)
				if err != nil {
					t.Fatalf("storeB.Load: %v", err)
				}
				loaded.Title = "stale B loaded title"
				staleB = loaded
			}

			mgrA := NewManager(nil, storeA, nil)
			backendA := newBackend()
			mgrA.RegisterBackend(backendA)
			rtA := mgrA.GetRuntime(ws, seed.ID)
			const deliveryID = "dlv-r12-direct-save"

			var saveErr error
			if path == "paused-inflight-direct-save" {
				// Start B's direct Save and pause right after it writes its temp file,
				// BEFORE Window A completes the delivery.
				formalPath := storeB.sessionFilePath(ws, seed.ID)
				dir := filepath.Dir(formalPath)
				storeB.saveMu.Lock()
				errCh := make(chan error, 1)
				go func() {
					errCh <- storeB.Save(staleB)
				}()

				deadline := time.Now().Add(5 * time.Second)
				sawTmp := false
				for time.Now().Before(deadline) {
					entries, _ := os.ReadDir(dir)
					for _, ent := range entries {
						if strings.HasPrefix(ent.Name(), ".sess-") && strings.HasSuffix(ent.Name(), ".tmp") {
							if info, err := ent.Info(); err == nil && info.Size() > 0 {
								sawTmp = true
								break
							}
						}
					}
					if sawTmp {
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
				if !sawTmp {
					storeB.saveMu.Unlock()
					mgrA.Close()
					t.Fatal("paused storeB.Save did not create temp file")
				}

				if err := mgrA.SendDeliveryWaitIfIdle(context.Background(), rtA.Session, backendA.ID(), "deliver A", deliveryID); err != nil {
					storeB.saveMu.Unlock()
					mgrA.Close()
					t.Fatalf("mgrA SendDeliveryWaitIfIdle: %v", err)
				}
				storeB.saveMu.Unlock()
				saveErr = <-errCh
			} else {
				if err := mgrA.SendDeliveryWaitIfIdle(context.Background(), rtA.Session, backendA.ID(), "deliver A", deliveryID); err != nil {
					mgrA.Close()
					t.Fatalf("mgrA SendDeliveryWaitIfIdle: %v", err)
				}
				switch path {
				case "store-save-loaded", "session-snapshot-save":
					saveErr = storeB.Save(staleB)
				case "save-with-commit-gate-loaded":
					var gateCalled atomic.Bool
					saveErr = storeB.SaveWithCommitGate(staleB, func(commit func() error) error {
						gateCalled.Store(true)
						return commit()
					})
					if gateCalled.Load() {
						mgrA.Close()
						t.Fatal("SaveWithCommitGate invoked gate for stale snapshot")
					}
				}
			}
			mgrA.Close()

			if !errors.Is(saveErr, ErrSessionVersionConflict) {
				t.Fatalf("path=%s stale save = %v; want ErrSessionVersionConflict", path, saveErr)
			}

			disk, err := storeB.Load(ws, seed.ID)
			if err != nil {
				t.Fatalf("storeB.Load after stale save: %v", err)
			}
			if len(disk.Messages) != 3 || len(disk.AcceptedDeliveryIDs) != 1 || disk.AcceptedDeliveryIDs[0] != deliveryID {
				t.Fatalf("path=%s disk clobbered! msgs=%d receipts=%v", path, len(disk.Messages), disk.AcceptedDeliveryIDs)
			}

			// Reopen with a brand-new Manager and replay deliveryID: MUST be rejected!
			mgrReplay := NewManager(nil, NewSessionStore(baseDir), nil)
			defer mgrReplay.Close()
			backendR := newBackend()
			mgrReplay.RegisterBackend(backendR)
			rtR := mgrReplay.GetRuntime(ws, seed.ID)
			if err := mgrReplay.SendDeliveryWaitIfIdle(context.Background(), rtR.Session, backendR.ID(), "replay", deliveryID); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
				t.Fatalf("path=%s replay = %v; want ErrDeliveryAlreadyAccepted", path, err)
			}
			if totalCalls.Load() != 1 {
				t.Fatalf("path=%s cumulative backend calls = %d; want 1", path, totalCalls.Load())
			}
		})
	}
}

func TestR12ActiveTurnPinDoesNotAdvanceBaseOrClobberConcurrentPolicyAndMessages(t *testing.T) {
	ws := t.TempDir()
	baseDir := t.TempDir()
	storeA := NewSessionStore(baseDir)
	storeB := NewSessionStore(baseDir)

	seed := NewDraftSession(ws, "scheduled-direct", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
	seed.Title = "old title"
	seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
	if err := storeA.Save(seed); err != nil {
		t.Fatalf("storeA.Save: %v", err)
	}

	mgrA := NewManager(nil, storeA, nil)
	defer mgrA.Close()
	mgrB := NewManager(nil, storeB, nil)
	defer mgrB.Close()

	inBackend := make(chan struct{})
	releaseBackend := make(chan struct{})
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		close(inBackend)
		<-releaseBackend
		emit(Event{Kind: EventTextDelta, Text: "A finished reply"})
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgrA.RegisterBackend(backend)

	rtA := mgrA.GetRuntime(ws, seed.ID)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- mgrA.SendPromptWait(context.Background(), rtA.Session, backend.ID(), "turn from A", nil)
	}()

	select {
	case <-inBackend:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for A backend entry")
	}

	// B loads the published disk state (3 messages) and commits Title + 4th message + TargetID + ForceReadOnly=true.
	if mgrB.GetRuntime(ws, seed.ID) == nil {
		close(releaseBackend)
		t.Fatal("mgrB.GetRuntime returned nil")
	}
	if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
		s.Title = "B new title"
		s.TargetID = "tgt-from-B"
		s.ForceReadOnly = true
		s.Messages = append(s.Messages, Message{ID: "u-b4", Role: "user", Text: "4th message from B", Done: true})
	}); err != nil {
		close(releaseBackend)
		t.Fatalf("mgrB.UpdateSessionErr: %v", err)
	}

	// While A's turn is STILL running, A toggles Pinned (hits ErrSessionVersionConflict -> mergeMetadataSave).
	pinned, pinErr := mgrA.TogglePinSession(ws, seed.ID)
	if pinErr != nil || !pinned {
		close(releaseBackend)
		t.Fatalf("mgrA.TogglePinSession = (%v, %v); want (true, nil)", pinned, pinErr)
	}

	// Now let A finish normally.
	close(releaseBackend)
	turnErr := <-doneCh
	if !errors.Is(turnErr, ErrSessionVersionConflict) {
		t.Fatalf("A SendPromptWait = %v; want ErrSessionVersionConflict because B changed policy and appended message", turnErr)
	}

	// Disk MUST preserve ALL of Window B's updates AND Window A's Pinned=true!
	disk, err := storeB.Load(ws, seed.ID)
	if err != nil {
		t.Fatalf("storeB.Load: %v", err)
	}
	if disk.Title != "B new title" {
		t.Fatalf("disk Title = %q; want %q", disk.Title, "B new title")
	}
	if len(disk.Messages) != 4 || disk.Messages[3].ID != "u-b4" {
		t.Fatalf("disk lost B's 4th message: len=%d msgs=%+v", len(disk.Messages), disk.Messages)
	}
	if disk.TargetID != "tgt-from-B" || !disk.ForceReadOnly {
		t.Fatalf("disk lost B's TargetID/ForceReadOnly: target=%q forceRO=%v", disk.TargetID, disk.ForceReadOnly)
	}
	if !disk.Pinned {
		t.Fatal("disk lost A's Pinned=true")
	}
}

func TestR12ConcurrentTitleDuringReceiptCommitPreservesReceipt(t *testing.T) {
	ws := t.TempDir()
	baseDir := t.TempDir()
	store := NewSessionStore(baseDir)

	seed := NewDraftSession(ws, "scheduled-direct", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
	seed.Title = "before rename"
	seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
	if err := store.Save(seed); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	mgr := NewManager(nil, store, nil)

	var totalCalls atomic.Int32
	inBackend := make(chan struct{})
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		totalCalls.Add(1)
		select {
		case <-inBackend:
		default:
			close(inBackend)
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	mgr.RegisterBackend(backend)
	rt := mgr.GetRuntime(ws, seed.ID)

	const deliveryID = "dlv-r12-receipt-vs-title"
	formalPath := store.sessionFilePath(ws, seed.ID)
	dir := filepath.Dir(formalPath)

	// Pause store.saveMu right before receipt commit writes its temp file and blocks on saveMu.
	var paused atomic.Bool
	mgr.SetBeforeTurnStartHook(func(TurnStartAdmission) error {
		if paused.CompareAndSwap(false, true) {
			store.saveMu.Lock()
		}
		return nil
	})

	admitCh := make(chan error, 1)
	if err := mgr.SendDeliveryIfIdleWithAdmission(context.Background(), rt.Session, backend.ID(), "deliver body", nil, deliveryID, func(err error) {
		admitCh <- err
	}); err != nil {
		if paused.Load() {
			store.saveMu.Unlock()
		}
		mgr.Close()
		t.Fatalf("SendDeliveryIfIdleWithAdmission: %v", err)
	}

	// Wait until the receipt temp file containing deliveryID is written to disk.
	deadline := time.Now().Add(5 * time.Second)
	sawReceiptTmp := false
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(dir)
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), ".sess-") && strings.HasSuffix(ent.Name(), ".tmp") {
				if raw, err := os.ReadFile(filepath.Join(dir, ent.Name())); err == nil && strings.Contains(string(raw), deliveryID) {
					sawReceiptTmp = true
					break
				}
			}
		}
		if sawReceiptTmp {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !sawReceiptTmp {
		store.saveMu.Unlock()
		mgr.Close()
		t.Fatal("receipt temp file did not appear")
	}

	// Concurrently invoke RenameSession on the SAME Manager so it captures a 0-receipt snapshot
	// and queues on mgr.saveMu while the receipt commit is paused.
	renameErrCh := make(chan error, 1)
	go func() {
		renameErrCh <- mgr.RenameSession(ws, seed.ID, "renamed during receipt commit")
	}()

	// Wait until RenameSession has taken its snapshot under m.mu (Title updated in memory).
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && mgr.SessionTitle(seed.ID) != "renamed during receipt commit" {
		time.Sleep(2 * time.Millisecond)
	}
	if mgr.SessionTitle(seed.ID) != "renamed during receipt commit" {
		store.saveMu.Unlock()
		mgr.Close()
		t.Fatal("RenameSession did not capture snapshot before releasing store.saveMu")
	}

	// Release receipt commit.
	store.saveMu.Unlock()

	if err := <-admitCh; err != nil {
		mgr.Close()
		t.Fatalf("delivery onAdmitted = %v; want nil", err)
	}
	if err := <-renameErrCh; err != nil {
		mgr.Close()
		t.Fatalf("RenameSession = %v; want nil", err)
	}
	select {
	case <-inBackend:
	case <-time.After(5 * time.Second):
		mgr.Close()
		t.Fatal("backend did not start after receipt commit")
	}

	// While backend is STILL running, disk MUST contain BOTH the new Title AND the receipt!
	diskDuringRun, err := store.Load(ws, seed.ID)
	if err != nil {
		mgr.Close()
		t.Fatalf("store.Load during run: %v", err)
	}
	if diskDuringRun.Title != "renamed during receipt commit" {
		mgr.Close()
		t.Fatalf("disk Title during run = %q; want %q", diskDuringRun.Title, "renamed during receipt commit")
	}
	if len(diskDuringRun.AcceptedDeliveryIDs) != 1 || diskDuringRun.AcceptedDeliveryIDs[0] != deliveryID {
		mgr.Close()
		t.Fatalf("disk receipts wiped during run! got %v; want [%s]", diskDuringRun.AcceptedDeliveryIDs, deliveryID)
	}

	// Close Manager BEFORE backend finishes; disk MUST keep receipt and another window retrying MUST NOT re-enter backend!
	mgr.Close()

	diskAfterClose, err := store.Load(ws, seed.ID)
	if err != nil {
		t.Fatalf("store.Load after close: %v", err)
	}
	if len(diskAfterClose.AcceptedDeliveryIDs) != 1 || diskAfterClose.AcceptedDeliveryIDs[0] != deliveryID {
		t.Fatalf("disk receipts after close = %v; want [%s]", diskAfterClose.AcceptedDeliveryIDs, deliveryID)
	}

	mgrB := NewManager(nil, NewSessionStore(baseDir), nil)
	defer mgrB.Close()
	backendB := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		totalCalls.Add(1)
		emit(Event{Kind: EventDone})
		return nil
	}}
	mgrB.RegisterBackend(backendB)
	rtB := mgrB.GetRuntime(ws, seed.ID)
	if err := mgrB.SendDeliveryWaitIfIdle(context.Background(), rtB.Session, backendB.ID(), "retry from B", deliveryID); !errors.Is(err, ErrDeliveryAlreadyAccepted) {
		t.Fatalf("retry from B = %v; want ErrDeliveryAlreadyAccepted", err)
	}
	if totalCalls.Load() != 1 {
		t.Fatalf("cumulative backend calls = %d; want 1", totalCalls.Load())
	}
}

func TestR12AttachedDirectSaveAndSessionSnapshotZeroDataRace(t *testing.T) {
	for _, variant := range []string{"live-new-draft", "live-loaded"} {
		t.Run(variant, func(t *testing.T) {
			ws := t.TempDir()
			store := NewSessionStore(t.TempDir())
			mgr := NewManager(nil, store, nil)
			defer mgr.Close()

			seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
			seed.Title = "attached direct save"
			seed.Messages = []Message{{ID: "u0", Role: "user", Text: "hello", Done: true}}
			if err := store.Save(seed); err != nil {
				t.Fatalf("initial store.Save: %v", err)
			}

			var live *Session
			if variant == "live-loaded" {
				loaded, err := store.Load(ws, seed.ID)
				if err != nil {
					t.Fatalf("store.Load: %v", err)
				}
				live = loaded
			} else {
				live = seed
			}
			mgr.PutSession(live)

			const iters = 40
			var wg sync.WaitGroup
			errCh := make(chan error, 1)
			wg.Add(2)
			go func() {
				defer wg.Done()
				for i := 0; i < iters; i++ {
					if err := mgr.Store().Save(live); err != nil {
						select {
						case errCh <- err:
						default:
						}
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				for i := 0; i < iters; i++ {
					snap, ok := mgr.SessionSnapshot(live.ID)
					if !ok || snap.ID != live.ID || len(snap.Messages) != 1 {
						select {
						case errCh <- fmt.Errorf("unexpected snapshot ok=%v id=%q msgs=%d", ok, snap.ID, len(snap.Messages)):
						default:
						}
						return
					}
				}
			}()
			wg.Wait()
			select {
			case err := <-errCh:
				t.Fatalf("variant=%s concurrent Save/SessionSnapshot failed: %v", variant, err)
			default:
			}
		})
	}
}

func TestR12RunningTurnMergesCompletionWithConcurrentRenameAndPin(t *testing.T) {
	paths := []struct {
		name     string
		sendMode string // "blocking", "async", "delivery"
		bOp      string // "rename", "pin", "update-title"
	}{
		{name: "blocking-rename", sendMode: "blocking", bOp: "rename"},
		{name: "blocking-pin", sendMode: "blocking", bOp: "pin"},
		{name: "async-update-title", sendMode: "async", bOp: "update-title"},
		{name: "delivery-rename", sendMode: "delivery", bOp: "rename"},
	}

	for _, tc := range paths {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)

			seed := NewDraftSession(ws, "scheduled-direct", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
			seed.Title = "orig title"
			seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
			if err := storeA.Save(seed); err != nil {
				t.Fatalf("storeA.Save: %v", err)
			}

			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			inBackend := make(chan struct{})
			releaseBackend := make(chan struct{})
			backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
				close(inBackend)
				<-releaseBackend
				emit(Event{Kind: EventTextDelta, Text: "final response"})
				emit(Event{Kind: EventDone})
				return nil
			}}
			mgrA.RegisterBackend(backend)

			rtA := mgrA.GetRuntime(ws, seed.ID)
			rtB := mgrB.GetRuntime(ws, seed.ID)
			_ = rtB

			const deliveryID = "dlv-r12-running-meta"
			doneCh := make(chan error, 1)
			switch tc.sendMode {
			case "blocking":
				go func() {
					doneCh <- mgrA.SendPromptWait(context.Background(), rtA.Session, backend.ID(), "turn A", nil)
				}()
			case "async":
				if err := mgrA.SendPrompt(rtA.Session, backend.ID(), "turn A", nil, false); err != nil {
					t.Fatalf("SendPrompt: %v", err)
				}
			case "delivery":
				go func() {
					doneCh <- mgrA.SendDeliveryWaitIfIdle(context.Background(), rtA.Session, backend.ID(), "turn A", deliveryID)
				}()
			}

			select {
			case <-inBackend:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for backend entry")
			}

			switch tc.bOp {
			case "rename":
				if err := mgrB.RenameSession(ws, seed.ID, "B renamed while running"); err != nil {
					close(releaseBackend)
					t.Fatalf("mgrB.RenameSession: %v", err)
				}
			case "pin":
				if pinned, err := mgrB.TogglePinSession(ws, seed.ID); err != nil || !pinned {
					close(releaseBackend)
					t.Fatalf("mgrB.TogglePinSession = (%v, %v)", pinned, err)
				}
			case "update-title":
				if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
					s.Title = "B updated title while running"
				}); err != nil {
					close(releaseBackend)
					t.Fatalf("mgrB.UpdateSessionErr: %v", err)
				}
			}

			close(releaseBackend)
			if tc.sendMode == "async" {
				mgrA.turnWG.Wait()
				if lastErr := mgrA.LastSaveError(seed.ID); lastErr != "" {
					t.Fatalf("async turn recorded unexpected LastSaveError: %q", lastErr)
				}
			} else {
				if err := <-doneCh; err != nil {
					t.Fatalf("%s turn failed: %v", tc.sendMode, err)
				}
			}

			disk, err := storeB.Load(ws, seed.ID)
			if err != nil {
				t.Fatalf("storeB.Load: %v", err)
			}
			if len(disk.Messages) != 3 {
				t.Fatalf("disk messages len = %d; want 3", len(disk.Messages))
			}
			last := disk.Messages[2]
			if !last.Done || last.PlainText() != "final response" {
				t.Fatalf("disk lost final assistant reply: done=%v text=%q", last.Done, last.PlainText())
			}
			switch tc.bOp {
			case "rename":
				if disk.Title != "B renamed while running" {
					t.Fatalf("disk lost B title: got %q", disk.Title)
				}
			case "pin":
				if !disk.Pinned {
					t.Fatal("disk lost B Pinned=true")
				}
			case "update-title":
				if disk.Title != "B updated title while running" {
					t.Fatalf("disk lost B updated title: got %q", disk.Title)
				}
			}
			if tc.sendMode == "delivery" {
				if len(disk.AcceptedDeliveryIDs) != 1 || disk.AcceptedDeliveryIDs[0] != deliveryID {
					t.Fatalf("disk lost delivery receipt: %v", disk.AcceptedDeliveryIDs)
				}
			}
		})
	}
}

func TestR12NonMetadataUpdateSessionConflictDoesNotDivergeMemoryAndDisk(t *testing.T) {
	ws := t.TempDir()
	baseDir := t.TempDir()
	storeA := NewSessionStore(baseDir)
	storeB := NewSessionStore(baseDir)

	seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "model", ModeAgent, ApprovalAuto)
	seed.Title = "conflict edit seed"
	seed.Messages = []Message{
		{
			ID:           "a0",
			Role:         "assistant",
			Text:         "plan",
			Done:         true,
			PlanProposal: &PlanProposal{Content: "step 1", Status: "pending"},
		},
	}
	if err := storeA.Save(seed); err != nil {
		t.Fatalf("storeA.Save: %v", err)
	}

	mgrA := NewManager(nil, storeA, nil)
	defer mgrA.Close()
	var notifyCountB atomic.Int32
	mgrB := NewManager(nil, storeB, func() {
		notifyCountB.Add(1)
	})
	defer mgrB.Close()

	if rtA := mgrA.GetRuntime(ws, seed.ID); rtA == nil {
		t.Fatal("mgrA.GetRuntime nil")
	}
	if rtB := mgrB.GetRuntime(ws, seed.ID); rtB == nil {
		t.Fatal("mgrB.GetRuntime nil")
	}
	notifyCountB.Store(0)

	// Window A commits a new message.
	if err := mgrA.UpdateSessionErr(seed.ID, func(s *Session) {
		s.Messages = append(s.Messages, Message{ID: "u-a", Role: "user", Text: "A-commit", Done: true})
	}); err != nil {
		t.Fatalf("mgrA.UpdateSessionErr: %v", err)
	}

	// Window B attempts a non-metadata edit on its stale copy -> MUST return ErrSessionVersionConflict,
	// MUST NOT mutate B's in-memory session, MUST NOT notify B's listeners, and MUST keep disk at A-commit!
	err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
		s.Messages = append(s.Messages, Message{ID: "u-b", Role: "user", Text: "B-uncommitted", Done: true})
	})
	if !errors.Is(err, ErrSessionVersionConflict) {
		t.Fatalf("mgrB.UpdateSessionErr = %v; want ErrSessionVersionConflict", err)
	}
	if notifyCountB.Load() != 0 {
		t.Fatalf("mgrB listener notified %d times on rejected edit; want 0", notifyCountB.Load())
	}
	snapB, ok := mgrB.SessionSnapshot(seed.ID)
	if !ok {
		t.Fatal("mgrB.SessionSnapshot missing")
	}
	for _, msg := range snapB.Messages {
		if msg.Text == "B-uncommitted" {
			t.Fatalf("mgrB memory diverged with uncommitted message: %+v", snapB.Messages)
		}
	}

	// SetPlanProposalStatus on stale B MUST also fail closed without mutating memory or returning true!
	if ok := mgrB.SetPlanProposalStatus(seed.ID, "a0", "approved"); ok {
		t.Fatal("stale SetPlanProposalStatus returned true; want false")
	}
	if updated, propErr := mgrB.SetPlanProposalStatusErr(seed.ID, "a0", "approved"); updated || !errors.Is(propErr, ErrSessionVersionConflict) {
		t.Fatalf("stale SetPlanProposalStatusErr = (%v, %v); want (false, ErrSessionVersionConflict)", updated, propErr)
	}
	if notifyCountB.Load() != 0 {
		t.Fatalf("mgrB listener notified %d times after rejected proposal update; want 0", notifyCountB.Load())
	}
	snapB, _ = mgrB.SessionSnapshot(seed.ID)
	if snapB.Messages[0].PlanProposal == nil || snapB.Messages[0].PlanProposal.Status != "pending" {
		t.Fatalf("stale proposal status mutated in memory: %+v", snapB.Messages[0].PlanProposal)
	}

	// Disk MUST still contain A-commit and NOT B-uncommitted.
	disk, loadErr := storeB.Load(ws, seed.ID)
	if loadErr != nil {
		t.Fatalf("storeB.Load: %v", loadErr)
	}
	if len(disk.Messages) != 2 || disk.Messages[1].Text != "A-commit" {
		t.Fatalf("disk messages = %+v; want [a0, A-commit]", disk.Messages)
	}
}

// --- Round 13 Core Regression Tests (P0-2, P0-3, P0-4, P0-5, P1-1..P1-4, Bonus) ---

type r13TestBackend struct {
	id   string
	kind BackendKind
	svc  *scheduledToolService
	run  func(context.Context, TurnRequest, *scheduledToolService, func(Event)) error
}

func (b *r13TestBackend) ID() string {
	if b.id != "" {
		return b.id
	}
	return "openai"
}
func (b *r13TestBackend) Name() string { return "R13 Test Backend" }
func (b *r13TestBackend) Kind() BackendKind {
	if b.kind != "" {
		return b.kind
	}
	return BackendOpenAICompat
}
func (b *r13TestBackend) Capabilities() BackendCapabilities { return BackendCapabilities{} }
func (b *r13TestBackend) withScheduledTools(s *scheduledToolService) Backend {
	cp := *b
	cp.svc = s
	return &cp
}
func (b *r13TestBackend) RunTurn(ctx context.Context, req TurnRequest, emit func(Event)) error {
	return b.run(ctx, req, b.svc, emit)
}

func TestR13ConcurrentSendAndBackendSwitchNoDataRace(t *testing.T) {
	// P0-5: Public Manager send entry points (SendPromptWait / sendPromptInternal)
	// running concurrently with backend switch via UpdateSessionErr (clearing
	// CLISessionID -> non-metadata path) MUST NEVER trigger Go DATA RACE.
	ws := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()

	mgr.RegisterBackend(&r13TestBackend{
		id:   "b1",
		kind: BackendClaudeCLI,
		run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
			emit(Event{Kind: EventTextDelta, Text: "ok-1"})
			emit(Event{Kind: EventDone})
			return nil
		},
	})
	mgr.RegisterBackend(&r13TestBackend{
		id:   "b2",
		kind: BackendOpenAICompat,
		run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
			emit(Event{Kind: EventTextDelta, Text: "ok-2"})
			emit(Event{Kind: EventDone})
			return nil
		},
	})

	sess := NewDraftSession(ws, "b1", BackendClaudeCLI, "claude-old", ModeAgent, ApprovalAuto)
	sess.CLISessionID = "cli-native-123"
	sess.Messages = []Message{
		{ID: "u0", Role: "user", Text: "seed", Done: true},
		{ID: "a0", Role: "assistant", Text: "seed reply", Done: true},
	}
	if err := store.Save(sess); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	mgr.PutSession(sess)

	for iter := 0; iter < 12; iter++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			_ = mgr.SendPromptWait(context.Background(), sess, "b1", fmt.Sprintf("turn-%d", i), nil)
		}(iter)
		go func(i int) {
			defer wg.Done()
			target := "b2"
			targetKind := BackendOpenAICompat
			cliID := ""
			if i%2 == 1 {
				target = "b1"
				targetKind = BackendClaudeCLI
				cliID = fmt.Sprintf("cli-%d", i)
			}
			_ = mgr.UpdateSessionErr(sess.ID, func(s *Session) {
				s.BackendID = target
				s.BackendKind = targetKind
				s.Model = fmt.Sprintf("model-%d", i)
				s.CLISessionID = cliID
			})
		}(iter)
		wg.Wait()
		<-mgr.SessionExitChan(sess.ID)
	}

	snap, ok := mgr.SessionSnapshot(sess.ID)
	if !ok || snap.ID != sess.ID {
		t.Fatalf("SessionSnapshot invalid after concurrent send/backend switch: ok=%v snap=%+v", ok, snap)
	}
}

func TestR13PersistedSessionInitialSavePermissionDeniedFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0500 does not make a directory read-only on Windows")
	}
	// P0-2 (Core): When SessionStore initial save fails with ANY error (including
	// EACCES permission denied, not only version conflict / replaced), both
	// SendPrompt and SendPromptWait MUST fail closed BEFORE backend.RunTurn,
	// with 0 backend calls, clean message rollback, PreBackendRejectionError,
	// recorded LastSaveError, and full recovery once directory is writable again.
	if os.Geteuid() == 0 {
		t.Skip("root ignores chmod 0500 permission checks")
	}
	ws := t.TempDir()
	baseDir := t.TempDir()
	store := NewSessionStore(baseDir)

	seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
	seed.Title = "perm-denied-seed"
	seed.Messages = []Message{
		{ID: "u0", Role: "user", Text: "prior", Done: true},
	}
	if err := store.Save(seed); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	sessDir := filepath.Dir(store.sessionFilePath(ws, seed.ID))
	if err := os.Chmod(sessDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(sessDir, 0o700) })

	mgr := NewManager(nil, store, nil)
	defer mgr.Close()
	var calls atomic.Int32
	mgr.RegisterBackend(&r13TestBackend{
		id: "openai",
		run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
			calls.Add(1)
			emit(Event{Kind: EventTextDelta, Text: "should-not-run"})
			emit(Event{Kind: EventDone})
			return nil
		},
	})
	rt := mgr.GetRuntime(ws, seed.ID)
	if rt == nil || rt.Session == nil {
		t.Fatal("GetRuntime nil")
	}

	// 1. Async SendPrompt MUST fail closed synchronously with 0 backend calls.
	asyncErr := mgr.SendPrompt(rt.Session, "openai", "blocked async prompt", nil, false)
	if asyncErr == nil {
		t.Fatal("SendPrompt succeeded despite unwritable session directory; want error")
	}
	if !IsPreBackendRejection(asyncErr) {
		t.Fatalf("SendPrompt error = %v; want IsPreBackendRejection == true", asyncErr)
	}
	if calls.Load() != 0 {
		t.Fatalf("backend calls = %d after async save error; want 0", calls.Load())
	}
	snap, ok := mgr.SessionSnapshot(seed.ID)
	if !ok || len(snap.Messages) != 1 || snap.Messages[0].ID != "u0" {
		t.Fatalf("async rollback did not restore messages cleanly: ok=%v msgs=%+v", ok, snap.Messages)
	}
	if lastErr := mgr.LastSaveError(seed.ID); lastErr == "" {
		t.Fatal("expected LastSaveError to record initial save permission failure")
	}

	// 2. Blocking SendPromptWait MUST also fail closed with 0 backend calls.
	waitErr := mgr.SendPromptWait(context.Background(), rt.Session, "openai", "blocked wait prompt", nil)
	if waitErr == nil {
		t.Fatal("SendPromptWait succeeded despite unwritable session directory; want error")
	}
	if !IsPreBackendRejection(waitErr) {
		t.Fatalf("SendPromptWait error = %v; want IsPreBackendRejection == true", waitErr)
	}
	if calls.Load() != 0 {
		t.Fatalf("backend calls = %d after blocking save error; want 0", calls.Load())
	}
	snap, _ = mgr.SessionSnapshot(seed.ID)
	if len(snap.Messages) != 1 || snap.Messages[0].ID != "u0" {
		t.Fatalf("wait rollback did not restore messages cleanly: msgs=%+v", snap.Messages)
	}

	// 3. Transient failure recovery: once directory is writable again, turn succeeds and clears LastSaveError.
	if err := os.Chmod(sessDir, 0o700); err != nil {
		t.Fatalf("chmod 0700: %v", err)
	}
	if err := mgr.SendPromptWait(context.Background(), rt.Session, "openai", "recovered prompt", nil); err != nil {
		t.Fatalf("SendPromptWait after restoring permissions: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("backend calls after recovery = %d; want 1", calls.Load())
	}
	if lastErr := mgr.LastSaveError(seed.ID); lastErr != "" {
		t.Fatalf("LastSaveError not cleared after recovery: %q", lastErr)
	}
}

func TestR13CrossWindowDeleteAndPolicyTighteningEnforcement(t *testing.T) {
	// P0-3: Cross-window delete, ForceReadOnly, ModeAsk, and ApprovalReadOnly
	// committed between initial save and pre-backend admission MUST block backend
	// entry (0 backend calls), while benign Title rename MUST still succeed.
	t.Run("BetweenInitialSaveAndAdmission", func(t *testing.T) {
		cases := []struct {
			name        string
			op          string
			wantBlocked bool
			wantErr     error
		}{
			{name: "readonly-after", op: "readonly", wantBlocked: true, wantErr: ErrSessionPolicyDrift},
			{name: "deleted-after", op: "delete", wantBlocked: true, wantErr: ErrSessionReplaced},
			{name: "ask-after", op: "ask", wantBlocked: true, wantErr: ErrSessionPolicyDrift},
			{name: "dontAsk-after", op: "dontAsk", wantBlocked: true, wantErr: ErrSessionPolicyDrift},
			{name: "title-after", op: "title", wantBlocked: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ws := t.TempDir()
				baseDir := t.TempDir()
				storeA := NewSessionStore(baseDir)
				storeB := NewSessionStore(baseDir)

				seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
				seed.Title = "orig"
				seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
				if err := storeA.Save(seed); err != nil {
					t.Fatalf("storeA.Save: %v", err)
				}

				mgrB := NewManager(nil, storeB, nil)
				defer mgrB.Close()
				if rtB := mgrB.GetRuntime(ws, seed.ID); rtB == nil {
					t.Fatal("mgrB.GetRuntime nil")
				}

				var triggered atomic.Bool
				var mgrA *Manager
				mgrA = NewManager(nil, storeA, func() {
					// Fires right after Window A's initial save succeeds and BEFORE
					// Window A's goroutine reaches pre-backend admission.
					if mgrA == nil || !triggered.CompareAndSwap(false, true) {
						return
					}
					switch tc.op {
					case "readonly":
						// Reload latest disk state into Window B then commit ForceReadOnly.
						if latest, err := storeB.Load(ws, seed.ID); err == nil {
							mgrB.PutSession(latest)
							_ = mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
								s.ForceReadOnly = true
							})
						}
					case "delete":
						_ = mgrB.DeleteSession(ws, seed.ID)
					case "ask":
						if latest, err := storeB.Load(ws, seed.ID); err == nil {
							mgrB.PutSession(latest)
							_ = mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
								s.Mode = ModeAsk
							})
						}
					case "dontAsk":
						if latest, err := storeB.Load(ws, seed.ID); err == nil {
							mgrB.PutSession(latest)
							_ = mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
								s.Approval = ApprovalReadOnly
							})
						}
					case "title":
						_ = mgrB.RenameSession(ws, seed.ID, "renamed-by-B")
					}
				})
				defer mgrA.Close()

				var calls atomic.Int32
				mgrA.RegisterBackend(&r13TestBackend{
					id: "openai",
					run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
						calls.Add(1)
						emit(Event{Kind: EventTextDelta, Text: "executed"})
						emit(Event{Kind: EventDone})
						return nil
					},
				})
				rtA := mgrA.GetRuntime(ws, seed.ID)
				if rtA == nil {
					t.Fatal("mgrA.GetRuntime nil")
				}
				// Reset triggered because GetRuntime/PutSession doesn't notify, only SendPrompt does.
				triggered.Store(false)

				err := mgrA.SendPromptWait(context.Background(), rtA.Session, "openai", "write request", nil)
				if tc.wantBlocked {
					if err == nil {
						t.Fatalf("op=%s: SendPromptWait succeeded; want error %v", tc.op, tc.wantErr)
					}
					if !IsPreBackendRejection(err) {
						t.Fatalf("op=%s: err=%v; want IsPreBackendRejection == true", tc.op, err)
					}
					if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
						t.Fatalf("op=%s: err=%v; want errors.Is(_, %v)", tc.op, err, tc.wantErr)
					}
					if calls.Load() != 0 {
						t.Fatalf("op=%s: backend calls = %d; want 0", tc.op, calls.Load())
					}
					if tc.op == "delete" {
						if _, loadErr := storeB.Load(ws, seed.ID); !errors.Is(loadErr, os.ErrNotExist) {
							t.Fatalf("deleted session resurrected on disk: err=%v", loadErr)
						}
					} else if tc.op == "readonly" {
						disk, loadErr := storeB.Load(ws, seed.ID)
						if loadErr != nil || !disk.ForceReadOnly || len(disk.Messages) != 1 {
							t.Fatalf("disk after readonly rollback = (%+v, %v); want ForceReadOnly=true len=1", disk, loadErr)
						}
					}
				} else {
					if err != nil {
						t.Fatalf("op=%s: SendPromptWait = %v; want nil", tc.op, err)
					}
					if calls.Load() != 1 {
						t.Fatalf("op=%s: backend calls = %d; want 1", tc.op, calls.Load())
					}
					disk, loadErr := storeB.Load(ws, seed.ID)
					if loadErr != nil || disk.Title != "renamed-by-B" || len(disk.Messages) != 3 {
						t.Fatalf("disk after benign title rename = (%+v, %v)", disk, loadErr)
					}
				}
			})
		}
	})

	// P0-3 In-Flight: Mid-turn cross-window delete / ModeAsk / dontAsk blocks direct
	// tools AND post-approval writes immediately without touching workspace files.
	t.Run("InFlightDirectToolAndPostApprovalRecheck", func(t *testing.T) {
		for _, op := range []string{"delete", "ask", "dontAsk", "after-approval-dontAsk"} {
			t.Run(op, func(t *testing.T) {
				ws := t.TempDir()
				targetFile := filepath.Join(ws, "value.txt")
				if err := os.WriteFile(targetFile, []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
				eng, err := engine.New(ws, "headless")
				if err != nil {
					t.Fatal(err)
				}
				defer eng.Close()

				baseDir := t.TempDir()
				storeA := NewSessionStore(baseDir)
				storeB := NewSessionStore(baseDir)

				initialAppr := ApprovalAuto
				if op == "after-approval-dontAsk" {
					initialAppr = ApprovalReview
				}
				seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "m", ModeAgent, initialAppr)
				seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
				if err := storeA.Save(seed); err != nil {
					t.Fatal(err)
				}

				mgrA := NewManager(eng, storeA, nil)
				defer mgrA.Close()
				mgrB := NewManager(nil, storeB, nil)
				defer mgrB.Close()

				entered := make(chan struct{})
				proceed := make(chan struct{})
				var toolOut string
				var toolErr atomic.Bool
				mgrA.RegisterBackend(&r13TestBackend{
					id: "openai",
					run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
						close(entered)
						<-proceed
						var out string
						var isErr bool
						if op == "after-approval-dontAsk" {
							out, isErr, _, _ = executeDirectTool(ctx, eng, mgrA.Broker(), req, "workspace_delete_path", `{"path":"value.txt"}`)
						} else {
							out, isErr, _, _ = executeDirectTool(ctx, eng, mgrA.Broker(), req, "editor_edit", `{"path":"value.txt","old_text":"old","new_text":"updated","save":true}`)
						}
						toolOut = out
						toolErr.Store(isErr)
						emit(Event{Kind: EventTextDelta, Text: "done"})
						emit(Event{Kind: EventDone})
						return nil
					},
				})

				rtA := mgrA.GetRuntime(ws, seed.ID)
				if rtA == nil {
					t.Fatal("mgrA.GetRuntime nil")
				}
				doneCh := make(chan error, 1)
				go func() {
					doneCh <- mgrA.SendPromptWait(context.Background(), rtA.Session, "openai", "edit file", nil)
				}()
				<-entered

				if op == "after-approval-dontAsk" {
					// Let tool reach broker.Request approval card first, then tighten
					// policy in Window B, then approve the stale card -> post-approval
					// re-check MUST STILL deny the delete!
					close(proceed)
					deadline := time.Now().Add(3 * time.Second)
					for mgrA.PendingApproval(seed.ID) == nil && time.Now().Before(deadline) {
						time.Sleep(5 * time.Millisecond)
					}
					if mgrA.PendingApproval(seed.ID) == nil {
						t.Fatal("expected pending approval card for workspace_delete_path")
					}
					if latest, err := storeB.Load(ws, seed.ID); err == nil {
						mgrB.PutSession(latest)
						if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
							s.Approval = ApprovalReadOnly
						}); err != nil {
							t.Fatalf("mgrB set dontAsk: %v", err)
						}
					}
					mgrA.ResolveApproval(seed.ID, DecisionAllowOnce)
				} else {
					if latest, err := storeB.Load(ws, seed.ID); err == nil {
						mgrB.PutSession(latest)
					}
					switch op {
					case "delete":
						if err := mgrB.DeleteSession(ws, seed.ID); err != nil {
							t.Fatalf("mgrB.DeleteSession: %v", err)
						}
					case "ask":
						if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) { s.Mode = ModeAsk }); err != nil {
							t.Fatalf("mgrB set ModeAsk: %v", err)
						}
					case "dontAsk":
						if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) { s.Approval = ApprovalReadOnly }); err != nil {
							t.Fatalf("mgrB set dontAsk: %v", err)
						}
					}
					close(proceed)
				}

				turnErr := <-doneCh
				if !toolErr.Load() {
					t.Fatalf("op=%s: expected direct tool to be denied, got output=%q", op, toolOut)
				}
				raw, readErr := os.ReadFile(targetFile)
				if readErr != nil || string(raw) != "old" {
					t.Fatalf("op=%s: file was modified despite cross-window policy/delete: content=%q err=%v", op, string(raw), readErr)
				}
				if op == "delete" {
					if !errors.Is(turnErr, ErrSessionReplaced) {
						t.Fatalf("delete-no-queue: SendPromptWait = %v; want ErrSessionReplaced", turnErr)
					}
					if _, loadErr := storeB.Load(ws, seed.ID); !errors.Is(loadErr, os.ErrNotExist) {
						t.Fatalf("deleted session resurrected on disk: err=%v", loadErr)
					}
				}
			})
		}
	})

	// P0-3 In-Flight via scheduledToolService (isolated worktree / MCP IPC guard):
	// cross-window delete / dontAsk MUST block EditFile both before and after broker approval.
	t.Run("InFlightScheduledWorktreeServiceRecheck", func(t *testing.T) {
		for _, op := range []string{"delete", "dontAsk", "after-approval-dontAsk"} {
			t.Run(op, func(t *testing.T) {
				hostWS := t.TempDir()
				isoDir := t.TempDir()
				targetFile := filepath.Join(isoDir, "value.txt")
				if err := os.WriteFile(targetFile, []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
				hostEng, err := engine.New(hostWS, "headless")
				if err != nil {
					t.Fatal(err)
				}
				defer hostEng.Close()

				baseDir := t.TempDir()
				storeA := NewSessionStore(baseDir)
				storeB := NewSessionStore(baseDir)

				initialAppr := ApprovalAuto
				if op == "after-approval-dontAsk" {
					initialAppr = ApprovalReview
				}
				seed := NewDraftSession(hostWS, "openai", BackendOpenAICompat, "m", ModeAgent, initialAppr)
				seed.BoundWorkdir = isoDir
				seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
				if err := storeA.Save(seed); err != nil {
					t.Fatal(err)
				}

				mgrA := NewManager(hostEng, storeA, nil)
				defer mgrA.Close()
				mgrB := NewManager(nil, storeB, nil)
				defer mgrB.Close()

				entered := make(chan struct{})
				proceed := make(chan struct{})
				var editErr error
				mgrA.RegisterBackend(&r13TestBackend{
					id: "openai",
					run: func(ctx context.Context, req TurnRequest, svc *scheduledToolService, emit func(Event)) error {
						close(entered)
						<-proceed
						if svc == nil {
							editErr = errors.New("expected non-nil scheduledToolService")
						} else {
							// Call svc.EditFile directly (simulating MCP IPC path without turnCtx hooks).
							_, editErr = svc.EditFile(context.Background(), engine.EditRequest{
								Path:    "value.txt",
								OldText: "old",
								NewText: "updated",
								Save:    true,
							})
						}
						emit(Event{Kind: EventDone})
						return nil
					},
				})

				rtA := mgrA.GetRuntime(hostWS, seed.ID)
				doneCh := make(chan error, 1)
				go func() {
					doneCh <- mgrA.SendPromptInWorktreeWait(context.Background(), rtA.Session, "openai", "edit iso", nil, isoDir)
				}()
				<-entered

				if op == "after-approval-dontAsk" {
					close(proceed)
					deadline := time.Now().Add(3 * time.Second)
					for mgrA.PendingApproval(seed.ID) == nil && time.Now().Before(deadline) {
						time.Sleep(5 * time.Millisecond)
					}
					if mgrA.PendingApproval(seed.ID) == nil {
						t.Fatal("expected pending approval card in isolated worktree service")
					}
					if latest, err := storeB.Load(hostWS, seed.ID); err == nil {
						mgrB.PutSession(latest)
						if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) { s.Approval = ApprovalReadOnly }); err != nil {
							t.Fatalf("mgrB set dontAsk: %v", err)
						}
					}
					mgrA.ResolveApproval(seed.ID, DecisionAllowOnce)
				} else {
					if latest, err := storeB.Load(hostWS, seed.ID); err == nil {
						mgrB.PutSession(latest)
					}
					if op == "delete" {
						if err := mgrB.DeleteSession(hostWS, seed.ID); err != nil {
							t.Fatalf("mgrB.DeleteSession: %v", err)
						}
					} else {
						if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) { s.Approval = ApprovalReadOnly }); err != nil {
							t.Fatalf("mgrB set dontAsk: %v", err)
						}
					}
					close(proceed)
				}

				<-doneCh
				if editErr == nil {
					t.Fatalf("op=%s: scheduledToolService.EditFile succeeded; want denial", op)
				}
				raw, readErr := os.ReadFile(targetFile)
				if readErr != nil || string(raw) != "old" {
					t.Fatalf("op=%s: isolated file modified despite cross-window %s: %q err=%v", op, op, string(raw), readErr)
				}
			})
		}
	})
}

func TestR13LocalMidFlightDontAskBlocksEditorEditSave(t *testing.T) {
	// P0-4: Switching the LOCAL window to ApprovalReadOnly (dontAsk) while a turn
	// is waiting on the model MUST block editor_edit(save=true) on the in-flight turn.
	ws := t.TempDir()
	targetFile := filepath.Join(ws, "value.txt")
	if err := os.WriteFile(targetFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(ws, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	store := NewSessionStore(t.TempDir())
	seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
	seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
	if err := store.Save(seed); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(eng, store, nil)
	defer mgr.Close()

	entered := make(chan struct{})
	proceed := make(chan struct{})
	var toolOut string
	var toolIsErr atomic.Bool
	mgr.RegisterBackend(&r13TestBackend{
		id: "openai",
		run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
			close(entered)
			<-proceed
			out, isErr, _, _ := executeDirectTool(ctx, eng, mgr.Broker(), req, "editor_edit", `{"path":"value.txt","old_text":"old","new_text":"updated","save":true}`)
			toolOut = out
			toolIsErr.Store(isErr)
			emit(Event{Kind: EventTextDelta, Text: "done"})
			emit(Event{Kind: EventDone})
			return nil
		},
	})

	rt := mgr.GetRuntime(ws, seed.ID)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- mgr.SendPromptWait(context.Background(), rt.Session, "openai", "save file", nil)
	}()
	<-entered

	// Local window switches permission policy to dontAsk (ApprovalReadOnly).
	if err := mgr.UpdateSessionErr(seed.ID, func(s *Session) {
		s.Approval = ApprovalReadOnly
	}); err != nil {
		t.Fatalf("local UpdateSessionErr(dontAsk): %v", err)
	}
	close(proceed)

	if err := <-doneCh; err != nil {
		t.Fatalf("SendPromptWait: %v", err)
	}
	if !toolIsErr.Load() || !strings.Contains(toolOut, "dontAsk") {
		t.Fatalf("expected editor_edit(save=true) denied by local dontAsk, got isErr=%v out=%q", toolIsErr.Load(), toolOut)
	}
	raw, err := os.ReadFile(targetFile)
	if err != nil || string(raw) != "old" {
		t.Fatalf("value.txt mutated despite local dontAsk: %q err=%v", string(raw), err)
	}
}

func TestR13QueuedFollowUpCrossWindowRenamePinPreservesTurn1(t *testing.T) {
	// P1-1: Blocking SendPromptWait with a queued follow-up + attachment while
	// Window B renames or pins MUST persist Turn 1's completed "full answer" +
	// Done=true BEFORE dequeuing Turn 2, and if Turn 1 cannot be persisted (e.g.
	// cross-window delete), Turn 2 + attachment MUST move to PendingReconfirmEntries
	// without entering the backend.
	for _, op := range []string{"rename", "pin", "delete"} {
		t.Run(op, func(t *testing.T) {
			ws := t.TempDir()
			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)

			seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
			seed.Title = "orig title"
			seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
			if err := storeA.Save(seed); err != nil {
				t.Fatal(err)
			}

			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()
			if mgrB.GetRuntime(ws, seed.ID) == nil {
				t.Fatal("mgrB.GetRuntime nil")
			}

			turn1Entered := make(chan struct{})
			turn1Release := make(chan struct{})
			var calls atomic.Int32
			mgrA.RegisterBackend(&r13TestBackend{
				id: "openai",
				run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
					n := calls.Add(1)
					if n == 1 {
						close(turn1Entered)
						<-turn1Release
						emit(Event{Kind: EventTextDelta, Text: "full answer"})
						emit(Event{Kind: EventDone})
						return nil
					}
					emit(Event{Kind: EventTextDelta, Text: "follow-up answer"})
					emit(Event{Kind: EventDone})
					return nil
				},
			})

			rtA := mgrA.GetRuntime(ws, seed.ID)
			doneCh := make(chan error, 1)
			go func() {
				doneCh <- mgrA.SendPromptWait(context.Background(), rtA.Session, "openai", "turn 1 prompt", nil)
			}()
			<-turn1Entered

			att := ContextAttachment{Kind: "file", Label: "note.go", Path: "note.go", Content: "package note\n"}
			if ok := mgrA.QueueFollowUp(seed.ID, "queued follow-up", att); !ok {
				t.Fatal("QueueFollowUp returned false")
			}

			switch op {
			case "rename":
				if err := mgrB.RenameSession(ws, seed.ID, "B renamed"); err != nil {
					t.Fatalf("mgrB.RenameSession: %v", err)
				}
			case "pin":
				if _, err := mgrB.TogglePinSession(ws, seed.ID); err != nil {
					t.Fatalf("mgrB.TogglePinSession: %v", err)
				}
			case "delete":
				if err := mgrB.DeleteSession(ws, seed.ID); err != nil {
					t.Fatalf("mgrB.DeleteSession: %v", err)
				}
			}

			close(turn1Release)
			turnErr := <-doneCh

			if op == "delete" {
				if !errors.Is(turnErr, ErrSessionReplaced) {
					t.Fatalf("delete with queue: SendPromptWait = %v; want ErrSessionReplaced", turnErr)
				}
				if calls.Load() != 1 {
					t.Fatalf("delete with queue: backend calls = %d; want 1 (Turn 2 must not start)", calls.Load())
				}
				reconf := mgrA.PendingReconfirmEntries(seed.ID)
				if len(reconf) != 1 || reconf[0].Text != "queued follow-up" || len(reconf[0].Attachments) != 1 {
					t.Fatalf("expected queued Turn 2 + attachment in PendingReconfirmEntries, got %+v", reconf)
				}
				if _, err := storeB.Load(ws, seed.ID); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deleted session resurrected on disk: err=%v", err)
				}
				return
			}

			if turnErr != nil {
				t.Fatalf("op=%s: SendPromptWait = %v; want nil", op, turnErr)
			}
			if calls.Load() != 2 {
				t.Fatalf("op=%s: backend calls = %d; want 2", op, calls.Load())
			}
			disk, err := storeB.Load(ws, seed.ID)
			if err != nil {
				t.Fatalf("storeB.Load: %v", err)
			}
			if len(disk.Messages) != 5 {
				t.Fatalf("op=%s: disk messages len = %d; want 5", op, len(disk.Messages))
			}
			if !disk.Messages[2].Done || disk.Messages[2].PlainText() != "full answer" {
				t.Fatalf("op=%s: Turn 1 lost on disk: done=%v text=%q", op, disk.Messages[2].Done, disk.Messages[2].PlainText())
			}
			if !disk.Messages[4].Done || disk.Messages[4].PlainText() != "follow-up answer" {
				t.Fatalf("op=%s: Turn 2 lost on disk: done=%v text=%q", op, disk.Messages[4].Done, disk.Messages[4].PlainText())
			}
			if op == "rename" && disk.Title != "B renamed" {
				t.Fatalf("disk lost B title: %q", disk.Title)
			}
			if op == "pin" && !disk.Pinned {
				t.Fatal("disk lost B Pinned=true")
			}
		})
	}
}

func TestR13TurnCompletionMergeSyncsPlanProposalStatusIntoRuntime(t *testing.T) {
	// P1-2: Window B dismisses a prior PlanProposal while Window A's turn is
	// running. After Window A finishes via mergeTurnCompletionOnDisk, Window A's
	// runtime MUST sync the merged Messages (including PlanStatusDismissed) so
	// subsequent RenameSession / TogglePinSession / next turn NEVER revert disk
	// back to pending!
	ws := t.TempDir()
	baseDir := t.TempDir()
	storeA := NewSessionStore(baseDir)
	storeB := NewSessionStore(baseDir)

	seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
	seed.Title = "plan-dismiss-seed"
	seed.Messages = []Message{
		{ID: "u0", Role: "user", Text: "make plan", Done: true},
		{
			ID:           "a0",
			Role:         "assistant",
			Text:         "here is the plan",
			Done:         true,
			PlanProposal: &PlanProposal{Title: "Plan A", Content: "step 1", Status: PlanStatusPending},
		},
	}
	if err := storeA.Save(seed); err != nil {
		t.Fatal(err)
	}

	mgrA := NewManager(nil, storeA, nil)
	defer mgrA.Close()
	mgrB := NewManager(nil, storeB, nil)
	defer mgrB.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	mgrA.RegisterBackend(&r13TestBackend{
		id: "openai",
		run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
			emit(Event{Kind: EventTextDelta, Text: "answer"})
			emit(Event{Kind: EventDone})
			return nil
		},
	})

	rtA := mgrA.GetRuntime(ws, seed.ID)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- mgrA.SendPromptWait(context.Background(), rtA.Session, "openai", "follow-up question", nil)
	}()
	<-entered

	// Window B loads the latest disk session (idle in B) and dismisses a0's PlanProposal.
	if mgrB.GetRuntime(ws, seed.ID) == nil {
		t.Fatal("mgrB.GetRuntime nil")
	}
	if ok, err := mgrB.SetPlanProposalStatusErr(seed.ID, "a0", PlanStatusDismissed); !ok || err != nil {
		t.Fatalf("mgrB.SetPlanProposalStatusErr = (%v, %v); want (true, nil)", ok, err)
	}

	close(release)
	if err := <-doneCh; err != nil {
		t.Fatalf("Window A Turn 1 = %v; want nil", err)
	}

	// Verify BOTH disk and Window A's in-memory snapshot now hold PlanStatusDismissed!
	snapA, ok := mgrA.SessionSnapshot(seed.ID)
	if !ok || snapA.Messages[1].PlanProposal == nil || snapA.Messages[1].PlanProposal.Status != PlanStatusDismissed {
		t.Fatalf("Window A runtime kept stale PlanProposal status: %+v", snapA.Messages[1].PlanProposal)
	}

	// Subsequent Rename, TogglePin, and another turn on Window A MUST keep dismissed on disk!
	if err := mgrA.RenameSession(ws, seed.ID, "renamed-after-merge"); err != nil {
		t.Fatalf("RenameSession after merge: %v", err)
	}
	if _, err := mgrA.TogglePinSession(ws, seed.ID); err != nil {
		t.Fatalf("TogglePinSession after merge: %v", err)
	}
	if err := mgrA.SendPromptWait(context.Background(), rtA.Session, "openai", "another turn", nil); err != nil {
		t.Fatalf("Turn 2 after merge: %v", err)
	}

	disk, err := storeB.Load(ws, seed.ID)
	if err != nil {
		t.Fatalf("storeB.Load: %v", err)
	}
	if disk.Messages[1].PlanProposal == nil || disk.Messages[1].PlanProposal.Status != PlanStatusDismissed {
		t.Fatalf("disk reverted PlanProposal status after subsequent Window A saves: %+v", disk.Messages[1].PlanProposal)
	}
	if disk.Title != "renamed-after-merge" || !disk.Pinned || len(disk.Messages) != 6 {
		t.Fatalf("unexpected final disk state: title=%q pinned=%v len=%d", disk.Title, disk.Pinned, len(disk.Messages))
	}
}

func TestR13BackendSwitchDuringStreamingPreservesPrefix(t *testing.T) {
	// P1-3: Switching backend (clearing CLISessionID -> non-metadata edit) while
	// streaming deltas arrive between temp-file prep and commit MUST retry with
	// the latest transcript and NEVER drop the already-streamed "alpha-" prefix.
	ws := t.TempDir()
	store := NewSessionStore(t.TempDir())

	seed := NewDraftSession(ws, "b1", BackendClaudeCLI, "m1", ModeAgent, ApprovalAuto)
	seed.CLISessionID = "cli-existing-1"
	seed.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
	if err := store.Save(seed); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(nil, store, nil)
	defer mgr.Close()

	entered := make(chan struct{})
	emitAlpha := make(chan struct{})
	alphaEmitted := make(chan struct{})
	emitOmega := make(chan struct{})

	mgr.RegisterBackend(&r13TestBackend{
		id:   "b1",
		kind: BackendClaudeCLI,
		run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
			close(entered)
			<-emitAlpha
			emit(Event{Kind: EventTextDelta, Text: "alpha-"})
			close(alphaEmitted)
			<-emitOmega
			emit(Event{Kind: EventTextDelta, Text: "omega"})
			emit(Event{Kind: EventDone})
			return nil
		},
	})
	mgr.RegisterBackend(&r13TestBackend{
		id:   "b2",
		kind: BackendOpenAICompat,
		run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
			emit(Event{Kind: EventDone})
			return nil
		},
	})

	rt := mgr.GetRuntime(ws, seed.ID)
	turnDone := make(chan error, 1)
	go func() {
		turnDone <- mgr.SendPromptWait(context.Background(), rt.Session, "b1", "stream test", nil)
	}()
	<-entered

	// Hold store.saveMu so UpdateSessionErr prepares its pre-stream temp file
	// and blocks right before commit.
	sessDir := filepath.Dir(store.sessionFilePath(ws, seed.ID))
	store.saveMu.Lock()
	updateDone := make(chan error, 1)
	go func() {
		updateDone <- mgr.UpdateSessionErr(seed.ID, func(s *Session) {
			s.BackendID = "b2"
			s.BackendKind = BackendOpenAICompat
			s.Model = "m2"
			s.CLISessionID = ""
		})
	}()

	// Wait until UpdateSessionErr wrote its temp file before releasing streaming delta.
	deadline := time.Now().Add(5 * time.Second)
	sawTmp := false
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(sessDir)
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), ".sess-") && strings.HasSuffix(ent.Name(), ".tmp") {
				if info, err := ent.Info(); err == nil && info.Size() > 0 {
					sawTmp = true
					break
				}
			}
		}
		if sawTmp {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !sawTmp {
		store.saveMu.Unlock()
		t.Fatal("UpdateSessionErr did not create temp file before saveMu gate")
	}

	// Emit "alpha-" while UpdateSessionErr is paused before commit.
	close(emitAlpha)
	<-alphaEmitted
	snapMid, _ := mgr.SessionSnapshot(seed.ID)
	if got := snapMid.Messages[len(snapMid.Messages)-1].PlainText(); got != "alpha-" {
		store.saveMu.Unlock()
		t.Fatalf("expected alpha- before commit release, got %q", got)
	}

	// Release store.saveMu: UpdateSessionErr MUST detect msgRev drift, abort the
	// stale pre-alpha temp file, retry with "alpha-", and commit cleanly!
	store.saveMu.Unlock()
	if err := <-updateDone; err != nil {
		t.Fatalf("UpdateSessionErr(switch backend): %v", err)
	}

	snapAfterSwitch, _ := mgr.SessionSnapshot(seed.ID)
	if got := snapAfterSwitch.Messages[len(snapAfterSwitch.Messages)-1].PlainText(); got != "alpha-" {
		t.Fatalf("backend switch wiped alpha- prefix in memory: got %q", got)
	}
	if snapAfterSwitch.BackendID != "b2" || snapAfterSwitch.CLISessionID != "" {
		t.Fatalf("backend switch fields not applied: backend=%q cli=%q", snapAfterSwitch.BackendID, snapAfterSwitch.CLISessionID)
	}

	// Finish streaming with "omega" and verify full "alpha-omega" on disk and memory.
	close(emitOmega)
	if err := <-turnDone; err != nil {
		t.Fatalf("SendPromptWait: %v", err)
	}
	disk, err := store.Load(ws, seed.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	last := disk.Messages[len(disk.Messages)-1]
	if !last.Done || last.PlainText() != "alpha-omega" {
		t.Fatalf("disk lost streamed prefix: done=%v text=%q", last.Done, last.PlainText())
	}
	if lastErr := mgr.LastSaveError(seed.ID); lastErr != "" {
		t.Fatalf("unexpected LastSaveError = %q", lastErr)
	}
}

func TestR13ApprovePlanProposalAndSwitchModeErrAtomic(t *testing.T) {
	// P1-4 (Core): ApprovePlanProposalAndSwitchModeErr MUST atomically verify
	// pending status, non-ForceReadOnly, and disk version in ONE single commit
	// (NO silent metadata merge!), failing closed on concurrent dismiss, rename,
	// new turn, ForceReadOnly, or already-dismissed proposal without switching
	// to ModeAgent.
	cases := []struct {
		name           string
		setup          func(t *testing.T, ws string, mgrA, mgrB *Manager, seed *Session)
		wantOK         bool
		wantErr        error
		wantMemMode    AgentMode
		wantDiskMode   AgentMode
		wantDiskStatus string
	}{
		{
			name: "concurrent-dismiss",
			setup: func(t *testing.T, ws string, mgrA, mgrB *Manager, seed *Session) {
				if ok, err := mgrB.SetPlanProposalStatusErr(seed.ID, "a0", PlanStatusDismissed); !ok || err != nil {
					t.Fatalf("B dismiss: (%v, %v)", ok, err)
				}
			},
			wantOK:         false,
			wantErr:        ErrSessionVersionConflict,
			wantMemMode:    ModePlan,
			wantDiskMode:   ModePlan,
			wantDiskStatus: PlanStatusDismissed,
		},
		{
			name: "concurrent-rename",
			setup: func(t *testing.T, ws string, mgrA, mgrB *Manager, seed *Session) {
				if err := mgrB.RenameSession(ws, seed.ID, "B renamed"); err != nil {
					t.Fatalf("B rename: %v", err)
				}
			},
			wantOK:         false,
			wantErr:        ErrSessionVersionConflict,
			wantMemMode:    ModePlan,
			wantDiskMode:   ModePlan,
			wantDiskStatus: PlanStatusPending,
		},
		{
			name: "concurrent-new-turn",
			setup: func(t *testing.T, ws string, mgrA, mgrB *Manager, seed *Session) {
				if err := mgrB.UpdateSessionErr(seed.ID, func(s *Session) {
					s.Messages = append(s.Messages, Message{ID: "u-b", Role: "user", Text: "new turn", Done: true})
				}); err != nil {
					t.Fatalf("B new turn: %v", err)
				}
			},
			wantOK:         false,
			wantErr:        ErrSessionVersionConflict,
			wantMemMode:    ModePlan,
			wantDiskMode:   ModePlan,
			wantDiskStatus: PlanStatusPending,
		},
		{
			name: "force-readonly",
			setup: func(t *testing.T, ws string, mgrA, mgrB *Manager, seed *Session) {
				if err := mgrA.UpdateSessionErr(seed.ID, func(s *Session) {
					s.ForceReadOnly = true
				}); err != nil {
					t.Fatalf("A ForceReadOnly: %v", err)
				}
			},
			wantOK:         false,
			wantErr:        ErrSessionPolicyDrift,
			wantMemMode:    ModePlan,
			wantDiskMode:   ModePlan,
			wantDiskStatus: PlanStatusPending,
		},
		{
			name: "already-dismissed-locally",
			setup: func(t *testing.T, ws string, mgrA, mgrB *Manager, seed *Session) {
				if ok, err := mgrA.SetPlanProposalStatusErr(seed.ID, "a0", PlanStatusDismissed); !ok || err != nil {
					t.Fatalf("A dismiss: (%v, %v)", ok, err)
				}
			},
			wantOK:         false,
			wantErr:        ErrPlanProposalNotPending,
			wantMemMode:    ModePlan,
			wantDiskMode:   ModePlan,
			wantDiskStatus: PlanStatusDismissed,
		},
		{
			name:           "healthy-atomic",
			setup:          func(t *testing.T, ws string, mgrA, mgrB *Manager, seed *Session) {},
			wantOK:         true,
			wantErr:        nil,
			wantMemMode:    ModeAgent,
			wantDiskMode:   ModeAgent,
			wantDiskStatus: PlanStatusApproved,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)

			seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "m", ModePlan, ApprovalAuto)
			seed.Messages = []Message{
				{ID: "u0", Role: "user", Text: "plan please", Done: true},
				{
					ID:           "a0",
					Role:         "assistant",
					Text:         "plan body",
					Done:         true,
					PlanProposal: &PlanProposal{Title: "Plan", Content: "step 1", Status: PlanStatusPending},
				},
			}
			if err := storeA.Save(seed); err != nil {
				t.Fatal(err)
			}

			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()
			if mgrA.GetRuntime(ws, seed.ID) == nil || mgrB.GetRuntime(ws, seed.ID) == nil {
				t.Fatal("GetRuntime nil")
			}

			tc.setup(t, ws, mgrA, mgrB, seed)

			ok, err := mgrA.ApprovePlanProposalAndSwitchModeErr(seed.ID, "a0")
			if ok != tc.wantOK {
				t.Fatalf("ApprovePlanProposalAndSwitchModeErr ok=%v (err=%v); want %v", ok, err, tc.wantOK)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("ApprovePlanProposalAndSwitchModeErr err=%v; want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && err != nil {
				t.Fatalf("ApprovePlanProposalAndSwitchModeErr unexpected err=%v", err)
			}

			memA, _ := mgrA.SessionSnapshot(seed.ID)
			if memA.Mode != tc.wantMemMode {
				t.Fatalf("memA.Mode = %q; want %q", memA.Mode, tc.wantMemMode)
			}
			disk, loadErr := storeB.Load(ws, seed.ID)
			if loadErr != nil {
				t.Fatalf("storeB.Load: %v", loadErr)
			}
			if disk.Mode != tc.wantDiskMode {
				t.Fatalf("disk.Mode = %q; want %q", disk.Mode, tc.wantDiskMode)
			}
			if disk.Messages[1].PlanProposal == nil || disk.Messages[1].PlanProposal.Status != tc.wantDiskStatus {
				t.Fatalf("disk PlanProposal.Status = %+v; want %q", disk.Messages[1].PlanProposal, tc.wantDiskStatus)
			}
		})
	}
}

func TestR13OriginalPointerOverwriteRejectedAndReceiptMonotonicity(t *testing.T) {
	// Bonus 1 (TestThirteenthOriginalPointer): After initial Save on an
	// un-provenanced pointer orig, another window's commit or deletion MUST cause
	// subsequent Save / SaveWithCommitGate using orig (or an un-provenanced copy)
	// to fail closed with ErrSessionVersionConflict / ErrSessionReplaced.
	t.Run("OriginalPointerConflictAndNoResurrection", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)

		orig := NewDraftSession(ws, "openai", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		orig.Title = "v1"
		orig.Messages = []Message{{ID: "u0", Role: "user", Text: "first", Done: true}}
		if err := storeA.Save(orig); err != nil {
			t.Fatalf("initial storeA.Save(orig): %v", err)
		}

		// Window B loads, appends message + sets ForceReadOnly, and saves.
		loadedB, err := storeB.Load(ws, orig.ID)
		if err != nil {
			t.Fatalf("storeB.Load: %v", err)
		}
		loadedB.ForceReadOnly = true
		loadedB.Messages = append(loadedB.Messages, Message{ID: "u1", Role: "user", Text: "from B", Done: true})
		if err := storeB.Save(loadedB); err != nil {
			t.Fatalf("storeB.Save: %v", err)
		}

		// Reusing orig pointer via Save AND SaveWithCommitGate MUST fail with ErrSessionVersionConflict!
		orig.Title = "stale-overwrite"
		if err := storeA.Save(orig); !errors.Is(err, ErrSessionVersionConflict) {
			t.Fatalf("stale storeA.Save(orig) = %v; want ErrSessionVersionConflict", err)
		}
		if err := storeA.SaveWithCommitGate(orig, func(commit func() error) error { return commit() }); !errors.Is(err, ErrSessionVersionConflict) {
			t.Fatalf("stale storeA.SaveWithCommitGate(orig) = %v; want ErrSessionVersionConflict", err)
		}

		// Un-provenanced brand-new struct targeting existing ID with different content MUST fail!
		fresh := &Session{
			ID:            orig.ID,
			WorkspaceRoot: ws,
			Title:         "unprovenanced-clobber",
			Messages:      []Message{{ID: "u0", Role: "user", Text: "different", Done: true}},
		}
		if err := storeA.Save(fresh); !errors.Is(err, ErrSessionVersionConflict) {
			t.Fatalf("unprovenanced overwrite Save(fresh) = %v; want ErrSessionVersionConflict", err)
		}

		// Window B deletes the session -> orig MUST return ErrSessionReplaced and NOT resurrect!
		if err := storeB.Delete(ws, orig.ID); err != nil {
			t.Fatalf("storeB.Delete: %v", err)
		}
		if err := storeA.Save(orig); !errors.Is(err, ErrSessionReplaced) {
			t.Fatalf("storeA.Save(orig) after delete = %v; want ErrSessionReplaced", err)
		}
		if err := storeA.SaveWithCommitGate(orig, func(commit func() error) error { return commit() }); !errors.Is(err, ErrSessionReplaced) {
			t.Fatalf("storeA.SaveWithCommitGate(orig) after delete = %v; want ErrSessionReplaced", err)
		}
		if _, err := storeB.Load(ws, orig.ID); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("deleted session resurrected on disk: err=%v", err)
		}
	})

	// Bonus 2 (TestThirteenthReceiptMonotonicity): Clearing AcceptedDeliveryIDs
	// on even a freshly loaded snapshot MUST be rejected at ALL commit points
	// (Save, SaveWithCommitGate, and UpdateSessionErr) with ErrSessionVersionConflict.
	t.Run("ReceiptMonotonicityEnforcedAtAllCommitPoints", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())

		seed := NewDraftSession(ws, "openai", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		seed.Messages = []Message{{ID: "u0", Role: "user", Text: "delivered", Done: true}}
		seed.AcceptedDeliveryIDs = []string{"deliv-1"}
		if err := store.Save(seed); err != nil {
			t.Fatalf("store.Save: %v", err)
		}

		loaded, err := store.Load(ws, seed.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		loaded.AcceptedDeliveryIDs = nil

		if err := store.Save(loaded); !errors.Is(err, ErrSessionVersionConflict) {
			t.Fatalf("store.Save retracting receipt = %v; want ErrSessionVersionConflict", err)
		}
		if err := store.SaveWithCommitGate(loaded, func(commit func() error) error { return commit() }); !errors.Is(err, ErrSessionVersionConflict) {
			t.Fatalf("store.SaveWithCommitGate retracting receipt = %v; want ErrSessionVersionConflict", err)
		}

		mgr := NewManager(nil, store, nil)
		defer mgr.Close()
		if mgr.GetRuntime(ws, seed.ID) == nil {
			t.Fatal("mgr.GetRuntime nil")
		}
		if err := mgr.UpdateSessionErr(seed.ID, func(s *Session) {
			s.AcceptedDeliveryIDs = nil
		}); !errors.Is(err, ErrSessionVersionConflict) {
			t.Fatalf("UpdateSessionErr retracting receipt = %v; want ErrSessionVersionConflict", err)
		}

		disk, err := store.Load(ws, seed.ID)
		if err != nil {
			t.Fatalf("store.Load after rejected retractions: %v", err)
		}
		if len(disk.AcceptedDeliveryIDs) != 1 || disk.AcceptedDeliveryIDs[0] != "deliv-1" {
			t.Fatalf("disk lost accepted delivery receipt: %v", disk.AcceptedDeliveryIDs)
		}
	})
}

type r14ScriptedBackend struct {
	id       string
	runCount atomic.Int32
	fn       func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error
}

func (b *r14ScriptedBackend) ID() string        { return b.id }
func (b *r14ScriptedBackend) Name() string      { return b.id }
func (b *r14ScriptedBackend) Kind() BackendKind { return BackendOpenAICompat }
func (b *r14ScriptedBackend) Capabilities() BackendCapabilities {
	return BackendCapabilities{}
}
func (b *r14ScriptedBackend) RunTurn(ctx context.Context, req TurnRequest, emit func(Event)) error {
	n := b.runCount.Add(1)
	if b.fn != nil {
		return b.fn(ctx, n, req, emit)
	}
	emit(Event{Kind: EventTextDelta, Text: "ok"})
	emit(Event{Kind: EventDone})
	return nil
}

func TestR14P01FollowUpAndUnprovenancedMountNeverReviveOrOverwrite(t *testing.T) {
	t.Run("SaveReturningProvenanceDeletedBeforePutSession", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)

		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		backend := &r14ScriptedBackend{id: "fake"}
		mgrA.RegisterBackend(backend)

		draft := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		draft.Messages = []Message{{ID: "u0", Role: "user", Text: "scheduled summary", Done: true}}
		saved, err := storeA.SaveReturningProvenance(draft)
		if err != nil {
			t.Fatalf("SaveReturningProvenance: %v", err)
		}

		// Window B deletes the newly saved session BEFORE Window A mounts it with PutSession.
		if err := mgrB.DeleteSession(ws, saved.ID); err != nil {
			t.Fatalf("mgrB.DeleteSession: %v", err)
		}

		// Window A now mounts the returned provenance-bearing session.
		mgrA.PutSession(saved)

		pol, ok := mgrA.LatestEffectivePolicy(saved.ID)
		if !ok || !pol.Deleted {
			t.Fatalf("LatestEffectivePolicy after delete = (%+v, %v); want Deleted=true", pol, ok)
		}

		sendErr := mgrA.SendPromptWait(context.Background(), saved, "fake", "follow up after delete", nil)
		if !errors.Is(sendErr, ErrSessionReplaced) {
			t.Fatalf("SendPromptWait after pre-mount delete = %v; want ErrSessionReplaced", sendErr)
		}
		if !IsPreBackendRejection(sendErr) {
			t.Fatalf("expected IsPreBackendRejection(sendErr)=true, got false (err=%v)", sendErr)
		}
		if got := backend.runCount.Load(); got != 0 {
			t.Fatalf("backend ran %d times for deleted session; want 0", got)
		}
		if _, loadErr := storeB.Load(ws, saved.ID); !errors.Is(loadErr, os.ErrNotExist) {
			t.Fatalf("deleted session resurrected on disk: err=%v", loadErr)
		}
	})

	t.Run("DirectSaveDeletedBeforePutSessionAndFirstAttach", func(t *testing.T) {
		for _, mode := range []string{"put-original-ptr", "first-attach-no-put", "put-unprovenanced-copy"} {
			t.Run(mode, func(t *testing.T) {
				ws := t.TempDir()
				baseDir := t.TempDir()
				storeA := NewSessionStore(baseDir)
				storeB := NewSessionStore(baseDir)

				mgrA := NewManager(nil, storeA, nil)
				defer mgrA.Close()
				mgrB := NewManager(nil, storeB, nil)
				defer mgrB.Close()

				backend := &r14ScriptedBackend{id: "fake"}
				mgrA.RegisterBackend(backend)

				sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
				sess.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
				if err := storeA.Save(sess); err != nil {
					t.Fatalf("storeA.Save: %v", err)
				}

				// Window B sees it via List and deletes it before Window A mounts/sends.
				if err := mgrB.DeleteSession(ws, sess.ID); err != nil {
					t.Fatalf("mgrB.DeleteSession: %v", err)
				}

				target := sess
				if mode == "put-unprovenanced-copy" {
					cp := cloneSession(sess)
					cp.hasLoadedCoord = false
					cp.loadedCoordPath = ""
					cp.loadedCommitSeq = 0
					cp.loadedDeleteSeq = 0
					target = &cp
				}
				if mode != "first-attach-no-put" {
					mgrA.PutSession(target)
				}

				sendErr := mgrA.SendPromptWait(context.Background(), target, "fake", "must not revive", nil)
				if !errors.Is(sendErr, ErrSessionReplaced) {
					t.Fatalf("%s: SendPromptWait = %v; want ErrSessionReplaced", mode, sendErr)
				}
				if !IsPreBackendRejection(sendErr) {
					t.Fatalf("%s: IsPreBackendRejection = false; want true", mode)
				}
				if got := backend.runCount.Load(); got != 0 {
					t.Fatalf("%s: backend ran %d times; want 0", mode, got)
				}
				if _, loadErr := storeB.Load(ws, sess.ID); !errors.Is(loadErr, os.ErrNotExist) {
					t.Fatalf("%s: deleted session resurrected on disk: err=%v", mode, loadErr)
				}
			})
		}
	})

	t.Run("UnprovenancedMountAfterCrossWindowPolicyAndHistoryChange", func(t *testing.T) {
		for _, mode := range []string{"original-ptr", "unprovenanced-copy"} {
			t.Run(mode, func(t *testing.T) {
				ws := t.TempDir()
				baseDir := t.TempDir()
				storeA := NewSessionStore(baseDir)
				storeB := NewSessionStore(baseDir)

				mgrA := NewManager(nil, storeA, nil)
				defer mgrA.Close()
				mgrB := NewManager(nil, storeB, nil)
				defer mgrB.Close()

				backend := &r14ScriptedBackend{id: "fake"}
				mgrA.RegisterBackend(backend)

				sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
				sess.Messages = []Message{{ID: "u0", Role: "user", Text: "v1", Done: true}}
				if err := storeA.Save(sess); err != nil {
					t.Fatalf("storeA.Save: %v", err)
				}

				// Window B loads, appends history, and sets ForceReadOnly=true.
				if mgrB.GetRuntime(ws, sess.ID) == nil {
					t.Fatal("mgrB.GetRuntime nil")
				}
				if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) {
					s.ForceReadOnly = true
					s.Messages = append(s.Messages, Message{ID: "u1-b", Role: "user", Text: "from B", Done: true})
				}); err != nil {
					t.Fatalf("mgrB.UpdateSessionErr: %v", err)
				}

				target := sess
				if mode == "unprovenanced-copy" {
					cp := cloneSession(sess)
					cp.hasLoadedCoord = false
					cp.loadedCoordPath = ""
					cp.loadedCommitSeq = 0
					cp.loadedDeleteSeq = 0
					target = &cp
				}
				mgrA.PutSession(target)

				pol, ok := mgrA.LatestEffectivePolicy(target.ID)
				if !ok || !pol.ForceReadOnly {
					t.Fatalf("%s: LatestEffectivePolicy = (%+v, %v); want ForceReadOnly=true", mode, pol, ok)
				}

				sendErr := mgrA.SendPromptWait(context.Background(), target, "fake", "stale write", nil)
				if !errors.Is(sendErr, ErrSessionVersionConflict) {
					t.Fatalf("%s: SendPromptWait = %v; want ErrSessionVersionConflict", mode, sendErr)
				}
				if got := backend.runCount.Load(); got != 0 {
					t.Fatalf("%s: backend ran %d times; want 0", mode, got)
				}

				disk, loadErr := storeB.Load(ws, sess.ID)
				if loadErr != nil {
					t.Fatalf("%s: storeB.Load: %v", mode, loadErr)
				}
				if !disk.ForceReadOnly || len(disk.Messages) != 2 || disk.Messages[1].ID != "u1-b" {
					t.Fatalf("%s: disk clobbered: ForceReadOnly=%v msgs=%d", mode, disk.ForceReadOnly, len(disk.Messages))
				}
			})
		}
	})

	t.Run("HealthyContinueScheduledRunSucceeds", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		backend := &r14ScriptedBackend{id: "fake"}
		mgr.RegisterBackend(backend)

		src := *NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		src.Messages = []Message{
			{ID: "u0", Role: "user", Text: "scheduled prompt", Done: true},
			{ID: "a0", Role: "assistant", Blocks: []ContentBlock{{Type: "text", Text: "scheduled reply"}}, Done: true},
		}
		follow, _, err := mgr.ContinueScheduledRun(src, ScheduledRun{TaskName: "Daily Check"}, ScheduledRunFollowUpOptions{
			WorkspaceRoot:    ws,
			FallbackBackend:  "fake",
			FallbackMode:     ModeAgent,
			FallbackApproval: ApprovalAuto,
		})
		if err != nil {
			t.Fatalf("ContinueScheduledRun: %v", err)
		}
		if err := mgr.SendPromptWait(context.Background(), follow, "fake", "follow up", nil); err != nil {
			t.Fatalf("SendPromptWait on healthy follow-up: %v", err)
		}
		if got := backend.runCount.Load(); got != 1 {
			t.Fatalf("backend ran %d times; want 1", got)
		}
	})
}

func TestR14P03IsolatedWorktreeTightenedAutoToReviewRequiresApproval(t *testing.T) {
	for _, tc := range []struct {
		name      string
		localEdit bool
		decision  ApprovalDecision
		tightenRO bool
		wantMoved bool
	}{
		{name: "cross-window-auto-to-review-deny", localEdit: false, decision: DecisionDeny, wantMoved: false},
		{name: "local-auto-to-review-approve", localEdit: true, decision: DecisionAllowOnce, wantMoved: true},
		{name: "cross-window-review-then-readonly-before-approve", localEdit: false, decision: DecisionAllowOnce, tightenRO: true, wantMoved: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mainDir := t.TempDir()
			wtDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(wtDir, "a.txt"), []byte("hello\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			hostEng, err := engine.New(mainDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer hostEng.Close()
			hostEng.ConfigureLSPs(nil)

			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(hostEng, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			inModel := make(chan struct{})
			releaseModel := make(chan struct{})
			var calls atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(inModel)
					<-releaseModel
					return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"call_ren","function":{"name":"workspace_rename_path","arguments":"{\"old_path\":\"a.txt\",\"new_path\":\"b.txt\"}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})}
			mgrA.RegisterBackend(&OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: "openai-wt", BaseURL: "http://example.invalid", Model: "test"},
				Service:    hostEng,
				Broker:     mgrA.Broker(),
				HTTPClient: client,
			})

			sess := NewDraftSession(mainDir, "openai-wt", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
			mgrA.PutSession(sess)

			done := make(chan error, 1)
			go func() {
				done <- mgrA.SendPromptInWorktreeWait(context.Background(), sess, "openai-wt", "rename a.txt to b.txt", nil, wtDir)
			}()

			select {
			case <-inModel:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for model request")
			}

			// Tighten Auto -> Review BEFORE tool call arrives.
			if tc.localEdit {
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) {
					s.Approval = ApprovalReview
				}); err != nil {
					t.Fatalf("mgrA tighten ApprovalReview: %v", err)
				}
			} else {
				if mgrB.GetRuntime(mainDir, sess.ID) == nil {
					t.Fatal("mgrB.GetRuntime nil")
				}
				if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) {
					s.Approval = ApprovalReview
				}); err != nil {
					t.Fatalf("mgrB tighten ApprovalReview: %v", err)
				}
			}
			close(releaseModel)

			// An approval card MUST pop for workspace_rename_path.
			var pending *PendingApproval
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if pending = mgrA.PendingApproval(sess.ID); pending != nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if pending == nil || pending.ToolName != "workspace_rename_path" {
				t.Fatalf("expected approval card for workspace_rename_path after Auto->Review tightening, got %+v", pending)
			}
			// File must NOT have been moved before decision.
			if _, err := os.Stat(filepath.Join(wtDir, "a.txt")); err != nil {
				t.Fatalf("a.txt moved before approval decision: %v", err)
			}

			if tc.tightenRO {
				if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) {
					s.Approval = ApprovalReadOnly
				}); err != nil {
					t.Fatalf("mgrB tighten ApprovalReadOnly: %v", err)
				}
			}

			if !mgrA.ResolveApprovalRequest(pending, tc.decision) {
				t.Fatal("ResolveApprovalRequest failed")
			}

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("SendPromptInWorktreeWait timed out")
			}

			_, aErr := os.Stat(filepath.Join(wtDir, "a.txt"))
			_, bErr := os.Stat(filepath.Join(wtDir, "b.txt"))
			if tc.wantMoved {
				if !os.IsNotExist(aErr) || bErr != nil {
					t.Fatalf("expected a.txt -> b.txt moved, got aErr=%v bErr=%v", aErr, bErr)
				}
			} else {
				if aErr != nil || !os.IsNotExist(bErr) {
					t.Fatalf("expected a.txt untouched and b.txt absent, got aErr=%v bErr=%v", aErr, bErr)
				}
			}
		})
	}
}

func TestR14P04HostDirectToolTightenDuringBeforeToolWriteRecomputesApproval(t *testing.T) {
	for _, tc := range []struct {
		name         string
		targetPolicy ApprovalPolicy
		decision     ApprovalDecision
		wantCard     bool
		wantMoved    bool
	}{
		{name: "auto-to-review-deny", targetPolicy: ApprovalReview, decision: DecisionDeny, wantCard: true, wantMoved: false},
		{name: "auto-to-review-approve", targetPolicy: ApprovalReview, decision: DecisionAllowOnce, wantCard: true, wantMoved: true},
		{name: "auto-to-dontask-silent-deny", targetPolicy: ApprovalReadOnly, wantCard: false, wantMoved: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hello\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			eng, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(eng, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			var calls atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"call_ren","function":{"name":"workspace_rename_path","arguments":"{\"old_path\":\"a.txt\",\"new_path\":\"b.txt\"}"}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})}
			mgrA.RegisterBackend(&OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: "openai-host", BaseURL: "http://example.invalid", Model: "test"},
				Service:    eng,
				Broker:     mgrA.Broker(),
				HTTPClient: client,
			})

			sess := NewDraftSession(ws, "openai-host", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
			mgrA.PutSession(sess)

			// Tighten Auto -> targetPolicy DURING beforeToolWrite (the first time it runs).
			var hooked atomic.Bool
			mgrA.SetBeforeToolWriteHook(func(sessionID, toolName string, resolvedPaths []string) error {
				if hooked.CompareAndSwap(false, true) {
					if mgrB.GetRuntime(ws, sessionID) == nil {
						return errors.New("mgrB.GetRuntime nil")
					}
					return mgrB.UpdateSessionErr(sessionID, func(s *Session) {
						s.Approval = tc.targetPolicy
					})
				}
				return nil
			})

			done := make(chan error, 1)
			go func() {
				done <- mgrA.SendPromptWait(context.Background(), sess, "openai-host", "rename a.txt to b.txt", nil)
			}()

			if tc.wantCard {
				var pending *PendingApproval
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					if pending = mgrA.PendingApproval(sess.ID); pending != nil {
						break
					}
					time.Sleep(time.Millisecond)
				}
				if pending == nil || pending.ToolName != "workspace_rename_path" {
					t.Fatalf("expected approval card after Auto->Review during beforeToolWrite, got %+v", pending)
				}
				if _, err := os.Stat(filepath.Join(ws, "a.txt")); err != nil {
					t.Fatalf("a.txt moved before approval decision: %v", err)
				}
				if !mgrA.ResolveApprovalRequest(pending, tc.decision) {
					t.Fatal("ResolveApprovalRequest failed")
				}
			}

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("SendPromptWait timed out")
			}

			if !tc.wantCard && mgrA.PendingApproval(sess.ID) != nil {
				t.Fatalf("unexpected pending approval card under dontAsk")
			}

			_, aErr := os.Stat(filepath.Join(ws, "a.txt"))
			_, bErr := os.Stat(filepath.Join(ws, "b.txt"))
			if tc.wantMoved {
				if !os.IsNotExist(aErr) || bErr != nil {
					t.Fatalf("expected a.txt -> b.txt moved, got aErr=%v bErr=%v", aErr, bErr)
				}
			} else {
				if aErr != nil || !os.IsNotExist(bErr) {
					t.Fatalf("expected a.txt untouched and b.txt absent, got aErr=%v bErr=%v", aErr, bErr)
				}
			}
		})
	}
}

func TestR14P05FollowActiveFileToggleRejectedByCheckLiveExecutionPolicy(t *testing.T) {
	t.Run("UnitCheckLiveExecutionPolicyDetectsFollowActiveFile", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)
		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		sess.ScopeRoot = ""
		sess.FollowActiveFile = false
		sess.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
		if err := storeA.Save(sess); err != nil {
			t.Fatal(err)
		}
		if mgrA.GetRuntime(ws, sess.ID) == nil || mgrB.GetRuntime(ws, sess.ID) == nil {
			t.Fatal("GetRuntime nil")
		}

		frozen, ok := mgrA.LatestEffectivePolicy(sess.ID)
		if !ok || frozen.FollowActiveFile {
			t.Fatalf("initial frozen policy = (%+v, %v); want FollowActiveFile=false", frozen, ok)
		}

		// Cross-window switch to FollowActiveFile=true (ScopeRoot stays empty).
		if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) {
			s.ScopeRoot = ""
			s.FollowActiveFile = true
		}); err != nil {
			t.Fatalf("mgrB set FollowActiveFile: %v", err)
		}

		if err := mgrA.CheckLiveExecutionPolicy(sess.ID, frozen, true); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("CheckLiveExecutionPolicy(writable=true) = %v; want ErrSessionPolicyDrift", err)
		}
		if err := mgrA.CheckLiveExecutionPolicy(sess.ID, frozen, false); err != nil {
			t.Fatalf("CheckLiveExecutionPolicy(writable=false) = %v; want nil", err)
		}
	})

	for _, crossWindow := range []bool{false, true} {
		name := "local-toggle"
		if crossWindow {
			name = "cross-window-toggle"
		}
		t.Run(name, func(t *testing.T) {
			alphaDir := t.TempDir()
			betaDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(alphaDir, "active.txt"), []byte("active\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			betaVal := filepath.Join(betaDir, "value.txt")
			if err := os.WriteFile(betaVal, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			eng, err := engine.New(alphaDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)
			betaRoot, _, err := eng.AddWorkspaceRoot(betaDir)
			if err != nil {
				t.Fatal(err)
			}
			eng.SetActiveCursor(filepath.Join(alphaDir, "active.txt"), 1, 1)

			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(eng, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			inModel := make(chan struct{})
			releaseModel := make(chan struct{})
			var calls atomic.Int32
			editArgs, _ := json.Marshal(map[string]any{
				"path":     betaRoot.Name + "/value.txt",
				"old_text": "old",
				"new_text": "updated",
				"save":     true,
			})
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(inModel)
					<-releaseModel
					payload, _ := json.Marshal(map[string]any{
						"choices": []map[string]any{{
							"delta": map[string]any{
								"tool_calls": []map[string]any{{
									"index": 0,
									"type":  "function",
									"id":    "call_edit_beta",
									"function": map[string]any{
										"name":      "editor_edit",
										"arguments": string(editArgs),
									},
								}},
							},
							"finish_reason": "tool_calls",
						}},
					})
					return sseResponse(string(payload)), nil
				}
				return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})}
			mgrA.RegisterBackend(&OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: "openai-scope", BaseURL: "http://example.invalid", Model: "test"},
				Service:    eng,
				Broker:     mgrA.Broker(),
				HTTPClient: client,
			})

			sess := NewDraftSession(alphaDir, "openai-scope", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
			sess.ScopeRoot = ""
			sess.FollowActiveFile = false
			mgrA.PutSession(sess)

			done := make(chan error, 1)
			go func() {
				done <- mgrA.SendPromptWait(context.Background(), sess, "openai-scope", "edit beta", nil)
			}()

			select {
			case <-inModel:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for model")
			}

			if crossWindow {
				if mgrB.GetRuntime(alphaDir, sess.ID) == nil {
					t.Fatal("mgrB.GetRuntime nil")
				}
				if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) {
					s.ScopeRoot = ""
					s.FollowActiveFile = true
				}); err != nil {
					t.Fatalf("mgrB set FollowActiveFile: %v", err)
				}
			} else {
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) {
					s.ScopeRoot = ""
					s.FollowActiveFile = true
				}); err != nil {
					t.Fatalf("mgrA set FollowActiveFile: %v", err)
				}
			}
			close(releaseModel)

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("SendPromptWait timed out")
			}

			got, err := os.ReadFile(betaVal)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "old\n" {
				t.Fatalf("secondary project value.txt was edited after FollowActiveFile toggle: got %q; want %q", string(got), "old\n")
			}
		})
	}
}

func TestR14P11HistoryWithToolAndThinkingBlocksMergesCleanlyOnCrossWindowPin(t *testing.T) {
	ws := t.TempDir()
	baseDir := t.TempDir()
	storeA := NewSessionStore(baseDir)
	storeB := NewSessionStore(baseDir)

	mgrA := NewManager(nil, storeA, nil)
	defer mgrA.Close()
	mgrB := NewManager(nil, storeB, nil)
	defer mgrB.Close()

	turn2Started := make(chan struct{})
	releaseTurn2 := make(chan struct{})

	backend := &r14ScriptedBackend{
		id: "fake",
		fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
			if call == 1 {
				// Turn 1 exercises thinking (StartedAt), tool start/progress/done (StartedAt, LiveOutput),
				// and background tasks (json:"-").
				emit(Event{Kind: EventThinkingDelta, Text: "analyzing problem"})
				emit(Event{
					Kind:        EventToolStart,
					ToolCallID:  "t1",
					ToolName:    "editor_read",
					DisplayVerb: "Read",
					Target:      "main.go",
					InputJSON:   `{"path":"main.go"}`,
					ReadOnly:    true,
				})
				emit(Event{
					Kind:       EventToolProgress,
					ToolCallID: "t1",
					Output:     "streaming live output chunk",
					outputSet:  true,
				})
				emit(Event{
					Kind:       EventToolDone,
					ToolCallID: "t1",
					Output:     "package main",
					DurationMs: 12,
				})
				emit(Event{
					Kind: EventBackgroundUpdate,
					BackgroundTasks: []BackgroundTask{{
						ID:     "bg-1",
						ToolID: "t1",
						Kind:   "shell",
						Title:  "bg task",
						Status: "completed",
					}},
				})
				emit(Event{Kind: EventTextDelta, Text: "turn-1-answer"})
				emit(Event{Kind: EventDone})
				return nil
			}
			// Turn 2 streams alpha-, waits for Window B to pin, then streams omega.
			emit(Event{Kind: EventTextDelta, Text: "alpha-"})
			close(turn2Started)
			select {
			case <-releaseTurn2:
			case <-ctx.Done():
				return ctx.Err()
			}
			emit(Event{Kind: EventTextDelta, Text: "omega"})
			emit(Event{Kind: EventDone})
			return nil
		},
	}
	mgrA.RegisterBackend(backend)

	sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
	mgrA.PutSession(sess)

	// Turn 1 completes in-memory (retaining non-zero StartedAt, LiveOutput, BackgroundTasks).
	if err := mgrA.SendPromptWait(context.Background(), sess, "fake", "turn 1", nil); err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}

	// Verify in-memory runtime indeed holds non-zero StartedAt (the exact P1-1 trigger).
	snap1, ok := mgrA.SessionSnapshot(sess.ID)
	if !ok || len(snap1.Messages) != 2 || len(snap1.Messages[1].Blocks) < 2 {
		t.Fatalf("unexpected Turn 1 snapshot: %+v", snap1.Messages)
	}
	if snap1.Messages[1].Blocks[0].StartedAt.IsZero() {
		t.Fatal("expected non-zero StartedAt on in-memory thinking block")
	}

	// Turn 2 runs in the SAME Manager without reloading from disk.
	turn2ErrCh := make(chan error, 1)
	go func() {
		turn2ErrCh <- mgrA.SendPromptWait(context.Background(), sess, "fake", "turn 2", nil)
	}()

	select {
	case <-turn2Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 2 to start")
	}

	// Window B loads from disk (where StartedAt/LiveOutput/BackgroundTasks are zero) and pins.
	pinned, err := mgrB.TogglePinSession(ws, sess.ID)
	if err != nil || !pinned {
		t.Fatalf("mgrB.TogglePinSession = (%v, %v); want (true, nil)", pinned, err)
	}
	close(releaseTurn2)

	if err := <-turn2ErrCh; err != nil {
		t.Fatalf("Turn 2 failed with cross-window pin despite only json:\"-\" diffs: %v", err)
	}

	disk, err := storeB.Load(ws, sess.ID)
	if err != nil {
		t.Fatalf("storeB.Load: %v", err)
	}
	if !disk.Pinned {
		t.Fatal("disk lost Window B pin")
	}
	if len(disk.Messages) != 4 || !disk.Messages[3].Done || disk.Messages[3].PlainText() != "alpha-omega" {
		t.Fatalf("disk turn 2 reply = (len=%d, done=%v, text=%q); want (4, true, alpha-omega)",
			len(disk.Messages), len(disk.Messages) >= 4 && disk.Messages[3].Done,
			func() string {
				if len(disk.Messages) >= 4 {
					return disk.Messages[3].PlainText()
				}
				return ""
			}())
	}

	// Negative control: altering a PERSISTED tool field in prior history MUST still conflict.
	turn3Started := make(chan struct{})
	releaseTurn3 := make(chan struct{})
	backend.fn = func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
		emit(Event{Kind: EventTextDelta, Text: "part1-"})
		close(turn3Started)
		select {
		case <-releaseTurn3:
		case <-ctx.Done():
			return ctx.Err()
		}
		emit(Event{Kind: EventTextDelta, Text: "part2"})
		emit(Event{Kind: EventDone})
		return nil
	}
	turn3ErrCh := make(chan error, 1)
	go func() {
		turn3ErrCh <- mgrA.SendPromptWait(context.Background(), sess, "fake", "turn 3", nil)
	}()
	<-turn3Started
	reloadedB, err := storeB.Load(ws, sess.ID)
	if err != nil {
		close(releaseTurn3)
		t.Fatalf("storeB.Load before tamper: %v", err)
	}
	mgrB.PutSession(reloadedB)
	if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) {
		for i := range s.Messages[1].Blocks {
			if s.Messages[1].Blocks[i].Tool != nil {
				s.Messages[1].Blocks[i].Tool.Output = "TAMPERED_OUTPUT"
			}
		}
	}); err != nil {
		close(releaseTurn3)
		t.Fatalf("mgrB tamper persisted tool output: %v", err)
	}
	close(releaseTurn3)
	if err := <-turn3ErrCh; !errors.Is(err, ErrSessionVersionConflict) {
		t.Fatalf("Turn 3 after persisted prior-history tamper = %v; want ErrSessionVersionConflict", err)
	}
}

func TestR14P12LocalStreamingMetadataSaveThenCrossWindowPinMergesCleanly(t *testing.T) {
	for _, localAction := range []string{"rename", "pin", "effort"} {
		t.Run("local-"+localAction+"-then-cross-window-meta", func(t *testing.T) {
			ws := t.TempDir()
			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)

			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			prefixEmitted := make(chan struct{})
			releaseFinish := make(chan struct{})
			backend := &r14ScriptedBackend{
				id: "fake",
				fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
					if call == 1 {
						emit(Event{Kind: EventTextDelta, Text: "alpha-"})
						close(prefixEmitted)
						select {
						case <-releaseFinish:
						case <-ctx.Done():
							return ctx.Err()
						}
						emit(Event{Kind: EventTextDelta, Text: "omega"})
						emit(Event{Kind: EventDone})
						return nil
					}
					emit(Event{Kind: EventTextDelta, Text: "followup-ok"})
					emit(Event{Kind: EventDone})
					return nil
				},
			}
			mgrA.RegisterBackend(backend)

			sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
			mgrA.PutSession(sess)

			done := make(chan error, 1)
			go func() {
				done <- mgrA.SendPromptWait(context.Background(), sess, "fake", "stream prompt", nil)
			}()

			select {
			case <-prefixEmitted:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for alpha- prefix")
			}

			// Local window performs metadata save while streaming, committing "alpha-" to disk.
			switch localAction {
			case "rename":
				if err := mgrA.RenameSession(ws, sess.ID, "Local Title"); err != nil {
					t.Fatalf("mgrA.RenameSession: %v", err)
				}
			case "pin":
				if _, err := mgrA.TogglePinSession(ws, sess.ID); err != nil {
					t.Fatalf("mgrA.TogglePinSession: %v", err)
				}
			case "effort":
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) {
					s.Effort = "high"
				}); err != nil {
					t.Fatalf("mgrA.UpdateSessionErr effort: %v", err)
				}
			}

			// Confirm disk now contains the partial streaming prefix "alpha-" with Done=false.
			midDisk, err := storeB.Load(ws, sess.ID)
			if err != nil {
				t.Fatalf("storeB.Load mid-stream: %v", err)
			}
			if len(midDisk.Messages) != 2 || midDisk.Messages[1].Done || midDisk.Messages[1].PlainText() != "alpha-" {
				t.Fatalf("mid-stream disk unexpected: msgs=%d done=%v text=%q", len(midDisk.Messages), len(midDisk.Messages) >= 2 && midDisk.Messages[1].Done, midDisk.Messages[1].PlainText())
			}

			// Window B loads that mid-stream file and edits metadata (pin or rename).
			if localAction == "pin" {
				if err := mgrB.RenameSession(ws, sess.ID, "Window B Title"); err != nil {
					t.Fatalf("mgrB.RenameSession: %v", err)
				}
			} else {
				if pinned, err := mgrB.TogglePinSession(ws, sess.ID); err != nil || !pinned {
					t.Fatalf("mgrB.TogglePinSession = (%v, %v); want (true, nil)", pinned, err)
				}
			}

			// Also queue a follow-up to ensure Turn 1 completion merge allows Turn 2 to run.
			if !mgrA.QueueFollowUp(sess.ID, "second question") {
				t.Fatal("QueueFollowUp failed")
			}
			close(releaseFinish)

			if err := <-done; err != nil {
				t.Fatalf("SendPromptWait after local %s + cross-window meta: %v", localAction, err)
			}
			if got := backend.runCount.Load(); got != 2 {
				t.Fatalf("expected queued follow-up to execute (2 backend calls), got %d", got)
			}

			finalDisk, err := storeB.Load(ws, sess.ID)
			if err != nil {
				t.Fatalf("storeB.Load final: %v", err)
			}
			if len(finalDisk.Messages) != 4 || !finalDisk.Messages[1].Done || finalDisk.Messages[1].PlainText() != "alpha-omega" {
				t.Fatalf("final disk turn 1 lost omega: len=%d done=%v text=%q",
					len(finalDisk.Messages), len(finalDisk.Messages) >= 2 && finalDisk.Messages[1].Done, finalDisk.Messages[1].PlainText())
			}
			if !finalDisk.Messages[3].Done || finalDisk.Messages[3].PlainText() != "followup-ok" {
				t.Fatalf("final disk turn 2 unexpected: done=%v text=%q", finalDisk.Messages[3].Done, finalDisk.Messages[3].PlainText())
			}
			if localAction == "pin" {
				if !finalDisk.Pinned || finalDisk.Title != "Window B Title" {
					t.Fatalf("expected both local pin and Window B title preserved, got Pinned=%v Title=%q", finalDisk.Pinned, finalDisk.Title)
				}
			} else if !finalDisk.Pinned {
				t.Fatal("expected Window B pin preserved")
			}
			if localAction == "effort" && finalDisk.Effort != "high" {
				t.Fatalf("expected local Effort=high preserved, got %q", finalDisk.Effort)
			}
		})
	}

	t.Run("ExternalTailEditStillConflicts", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)

		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		prefixEmitted := make(chan struct{})
		releaseFinish := make(chan struct{})
		backend := &r14ScriptedBackend{
			id: "fake",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				emit(Event{Kind: EventTextDelta, Text: "alpha-"})
				close(prefixEmitted)
				select {
				case <-releaseFinish:
				case <-ctx.Done():
					return ctx.Err()
				}
				emit(Event{Kind: EventTextDelta, Text: "omega"})
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		mgrA.RegisterBackend(backend)

		sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		mgrA.PutSession(sess)

		done := make(chan error, 1)
		go func() {
			done <- mgrA.SendPromptWait(context.Background(), sess, "fake", "stream prompt", nil)
		}()
		<-prefixEmitted

		if err := mgrA.RenameSession(ws, sess.ID, "Local Title"); err != nil {
			t.Fatalf("mgrA.RenameSession: %v", err)
		}

		// Window B maliciously/independently modifies the tail assistant message on disk.
		if mgrB.GetRuntime(ws, sess.ID) == nil {
			t.Fatal("mgrB.GetRuntime nil")
		}
		if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) {
			s.Messages[1].Blocks = []ContentBlock{{Type: "text", Text: "external-tamper"}}
		}); err != nil {
			t.Fatalf("mgrB tamper tail: %v", err)
		}
		close(releaseFinish)

		if err := <-done; !errors.Is(err, ErrSessionVersionConflict) {
			t.Fatalf("expected ErrSessionVersionConflict on external tail edit, got %v", err)
		}
		disk, err := storeB.Load(ws, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if disk.Messages[1].PlainText() != "external-tamper" {
			t.Fatalf("external tail edit was overwritten: got %q", disk.Messages[1].PlainText())
		}
	})
}

func TestR14P13PreBackendRejectionErrorSemantics(t *testing.T) {
	t.Run("PreBackendDeleteIsPreBackendRejection", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)

		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		backend := &r14ScriptedBackend{id: "fake"}
		mgrA.RegisterBackend(backend)

		sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		sess.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
		if err := storeA.Save(sess); err != nil {
			t.Fatal(err)
		}
		if mgrA.GetRuntime(ws, sess.ID) == nil {
			t.Fatal("mgrA.GetRuntime nil")
		}

		// Case 1: Delete before SendPromptWait (fails at initialSave).
		if err := mgrB.DeleteSession(ws, sess.ID); err != nil {
			t.Fatal(err)
		}
		err := mgrA.SendPromptWait(context.Background(), sess, "fake", "unsent", nil)
		if !errors.Is(err, ErrSessionReplaced) || !IsPreBackendRejection(err) {
			t.Fatalf("pre-save delete err = %v (IsPreBackend=%v); want ErrSessionReplaced + IsPreBackend=true", err, IsPreBackendRejection(err))
		}
		if backend.runCount.Load() != 0 {
			t.Fatalf("backend ran %d times; want 0", backend.runCount.Load())
		}

		// Case 2: Delete during beforeTurnStartHook (after initialSave, before backend.RunTurn).
		sess2 := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		mgrA.PutSession(sess2)
		mgrA.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			return mgrB.DeleteSession(ws, adm.SessionID)
		})
		err2 := mgrA.SendPromptWait(context.Background(), sess2, "fake", "unsent 2", nil)
		if !errors.Is(err2, ErrSessionReplaced) || !IsPreBackendRejection(err2) {
			t.Fatalf("pre-backend hook delete err = %v (IsPreBackend=%v); want ErrSessionReplaced + IsPreBackend=true", err2, IsPreBackendRejection(err2))
		}
		if backend.runCount.Load() != 0 {
			t.Fatalf("backend ran %d times; want 0", backend.runCount.Load())
		}
	})

	t.Run("PostExecutionDeleteIsNotPreBackendRejectionAndPreservesOnlyQueued", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)

		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		inBackend := make(chan struct{})
		releaseBackend := make(chan struct{})
		backend := &r14ScriptedBackend{
			id: "fake",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				// Simulate an executed side-effect (e.g. tool write) inside backend.RunTurn.
				if err := os.WriteFile(filepath.Join(ws, "value.txt"), []byte("updated\n"), 0o600); err != nil {
					return err
				}
				close(inBackend)
				select {
				case <-releaseBackend:
				case <-ctx.Done():
					return ctx.Err()
				}
				emit(Event{Kind: EventTextDelta, Text: "executed"})
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		mgrA.RegisterBackend(backend)

		sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		mgrA.PutSession(sess)

		done := make(chan error, 1)
		go func() {
			done <- mgrA.SendPromptWait(context.Background(), sess, "fake", "turn 0 executed", nil)
		}()
		<-inBackend

		// Queue an unexecuted follow-up prompt while Turn 0 is in backend.RunTurn.
		if !mgrA.QueueFollowUp(sess.ID, "queued follow-up") {
			t.Fatal("QueueFollowUp failed")
		}
		// Window B deletes the session AFTER backend.RunTurn has already executed the write.
		if err := mgrB.DeleteSession(ws, sess.ID); err != nil {
			t.Fatal(err)
		}
		close(releaseBackend)

		err := <-done
		if !errors.Is(err, ErrSessionReplaced) {
			t.Fatalf("post-execution delete err = %v; want ErrSessionReplaced", err)
		}
		if IsPreBackendRejection(err) {
			t.Fatalf("post-execution delete MUST NOT be IsPreBackendRejection (err=%v)", err)
		}
		if backend.runCount.Load() != 1 {
			t.Fatalf("expected exactly 1 backend call, got %d", backend.runCount.Load())
		}
		// Only the unexecuted queued follow-up should be in PendingReconfirmEntries (NOT Turn 0).
		reconfirm := mgrA.PendingReconfirmEntries(sess.ID)
		if len(reconfirm) != 1 || reconfirm[0].Text != "queued follow-up" {
			t.Fatalf("PendingReconfirmEntries = %+v; want only [queued follow-up]", reconfirm)
		}
	})

	t.Run("PreBackendCancelVsPostBackendCancel", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		// Pre-backend cancel (already-canceled context).
		backend := &r14ScriptedBackend{id: "fake"}
		mgr.RegisterBackend(backend)
		sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		preCtx, preCancel := context.WithCancel(context.Background())
		preCancel()
		preErr := mgr.SendPromptWait(preCtx, sess, "fake", "canceled before start", nil)
		if !errors.Is(preErr, context.Canceled) || !IsPreBackendRejection(preErr) {
			t.Fatalf("pre-backend cancel err = %v (IsPreBackend=%v); want context.Canceled + true", preErr, IsPreBackendRejection(preErr))
		}

		// Pre-backend cancel during beforeTurnStartHook.
		hookEntered := make(chan struct{})
		hookCtx, hookCancel := context.WithCancel(context.Background())
		mgr.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			close(hookEntered)
			<-hookCtx.Done()
			return nil
		})
		hookErrCh := make(chan error, 1)
		go func() {
			hookErrCh <- mgr.SendPromptWait(hookCtx, sess, "fake", "canceled in admission hook", nil)
		}()
		<-hookEntered
		hookCancel()
		hookErr := <-hookErrCh
		if !errors.Is(hookErr, context.Canceled) || !IsPreBackendRejection(hookErr) {
			t.Fatalf("pre-backend hook cancel err = %v (IsPreBackend=%v); want context.Canceled + true", hookErr, IsPreBackendRejection(hookErr))
		}
		mgr.SetBeforeTurnStartHook(nil)

		// Post-backend cancel (inside backend.RunTurn).
		inBackend := make(chan struct{})
		backend.fn = func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
			close(inBackend)
			<-ctx.Done()
			return ctx.Err()
		}
		postCtx, postCancel := context.WithCancel(context.Background())
		postErrCh := make(chan error, 1)
		go func() {
			postErrCh <- mgr.SendPromptWait(postCtx, sess, "fake", "canceled after backend entry", nil)
		}()
		<-inBackend
		postCancel()
		postErr := <-postErrCh
		if !errors.Is(postErr, context.Canceled) || IsPreBackendRejection(postErr) {
			t.Fatalf("post-backend cancel err = %v (IsPreBackend=%v); want context.Canceled + false", postErr, IsPreBackendRejection(postErr))
		}
	})
}

func TestR14BonusCrossWindowPendingRebindVisibility(t *testing.T) {
	for _, failFinalize := range []bool{false, true} {
		name := "commit-clears-pending-rebind"
		if failFinalize {
			name = "rollback-clears-pending-rebind"
		}
		t.Run(name, func(t *testing.T) {
			repoDir, wtDir := initTestGitRepoWithWorktree(t)
			origGitDir, origInstID, origBranch, err := StampWorktreeInstanceID(wtDir, repoDir)
			if err != nil {
				t.Fatalf("StampWorktreeInstanceID orig: %v", err)
			}

			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			sess := NewDraftSession(repoDir, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
			sess.BoundIsWorktree = true
			sess.BoundWorkdir = wtDir
			sess.BoundRepoRoot = repoDir
			sess.BoundWorktreeGitDir = origGitDir
			sess.BoundWorktreeInstanceID = origInstID
			sess.BoundWorktreeBranch = origBranch
			sess.Messages = []Message{{ID: "u0", Role: "user", Text: "wt task", Done: true}}
			if err := storeA.Save(sess); err != nil {
				t.Fatal(err)
			}

			if mgrA.GetRuntime(repoDir, sess.ID) == nil || mgrB.GetRuntime(repoDir, sess.ID) == nil {
				t.Fatal("GetRuntime nil")
			}
			frozenB, ok := mgrB.LatestEffectivePolicy(sess.ID)
			if !ok || frozenB.PendingRebind {
				t.Fatalf("initial frozenB = (%+v, %v); want PendingRebind=false", frozenB, ok)
			}

			// Recreate worktree at same path with new instance ID to trigger real rebind.
			runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
			runTestGit(t, repoDir, "worktree", "add", wtDir, origBranch)
			newGitDir, newInstID, newBranch, err := StampWorktreeInstanceID(wtDir, repoDir)
			if err != nil {
				t.Fatalf("StampWorktreeInstanceID new: %v", err)
			}

			assertPendingEverywhere := func(phase string, want bool) {
				t.Helper()
				if polA, ok := mgrA.LatestEffectivePolicy(sess.ID); !ok || polA.PendingRebind != want {
					t.Fatalf("%s: mgrA.LatestEffectivePolicy = (%+v, %v); want PendingRebind=%v", phase, polA, ok, want)
				}
				if polB, ok := mgrB.LatestEffectivePolicy(sess.ID); !ok || polB.PendingRebind != want {
					t.Fatalf("%s: mgrB.LatestEffectivePolicy = (%+v, %v); want PendingRebind=%v", phase, polB, ok, want)
				}
				if stB, ok := storeB.LatestPolicyState(sess.ID); !ok || stB.PendingRebind != want {
					t.Fatalf("%s: storeB.LatestPolicyState = (%+v, %v); want PendingRebind=%v", phase, stB, ok, want)
				}
				if stBWS, ok := storeB.LatestPolicyStateForWorkspace(repoDir, sess.ID); !ok || stBWS.PendingRebind != want {
					t.Fatalf("%s: storeB.LatestPolicyStateForWorkspace = (%+v, %v); want PendingRebind=%v", phase, stBWS, ok, want)
				}
				if want {
					if err := mgrB.CheckLiveExecutionPolicy(sess.ID, frozenB, true); !errors.Is(err, ErrSessionPolicyDrift) {
						t.Fatalf("%s: mgrB.CheckLiveExecutionPolicy = %v; want ErrSessionPolicyDrift", phase, err)
					}
				}
			}

			rebindErr := mgrA.RebindWorktreeInstanceTx2(
				sess.ID,
				WorktreeRebindExpectation{
					InstanceID: newInstID,
					GitDir:     newGitDir,
					Branch:     newBranch,
					HasBranch:  true,
				},
				func(preview WorktreeRebindPreview) error {
					assertPendingEverywhere("stageHook", true)
					return nil
				},
				func(preview WorktreeRebindPreview) error {
					assertPendingEverywhere("finalizeHook", true)
					if failFinalize {
						return errors.New("injected finalize failure")
					}
					return nil
				},
				nil,
			)
			if failFinalize {
				if rebindErr == nil {
					t.Fatal("expected finalize error, got nil")
				}
			} else if rebindErr != nil {
				t.Fatalf("RebindWorktreeInstanceTx2: %v", rebindErr)
			}

			assertPendingEverywhere("after-rebind", false)
		})
	}
}

func TestR15P01StaleSessionPointerRejectedWithoutDiskOverwriteOrRollback(t *testing.T) {
	t.Run("PutSessionReloadedRejectsStaleSendAndPreservesForceReadOnly", func(t *testing.T) {
		ws := t.TempDir()
		valPath := filepath.Join(ws, "value.txt")
		if err := os.WriteFile(valPath, []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)

		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		backendA := &r14ScriptedBackend{id: "fake"}
		backendB := &r14ScriptedBackend{id: "fake"}
		mgrA.RegisterBackend(backendA)
		mgrB.RegisterBackend(backendB)

		oldSess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		oldSess.Messages = []Message{
			{ID: "u0", Role: "user", Text: "seed-1", Done: true, CreatedAt: time.Now().Add(-2 * time.Minute)},
			{ID: "a0", Role: "assistant", Blocks: []ContentBlock{{Type: "text", Text: "reply-1"}}, Done: true, CreatedAt: time.Now().Add(-2 * time.Minute)},
		}
		if err := storeA.Save(oldSess); err != nil {
			t.Fatal(err)
		}
		loadedA, err := storeA.Load(ws, oldSess.ID)
		if err != nil {
			t.Fatal(err)
		}
		oldSess = loadedA
		mgrA.PutSession(oldSess)
		ep1 := mgrA.SessionEpoch(oldSess.ID)
		if ep1 == 0 {
			t.Fatal("expected non-zero SessionEpoch after PutSession")
		}

		// Window B loads the session, tightens to ForceReadOnly, accepts a delivery receipt,
		// and completes a new read-only turn (total 4 messages on disk).
		rtB := mgrB.GetRuntime(ws, oldSess.ID)
		if rtB == nil || rtB.Session == nil {
			t.Fatal("mgrB.GetRuntime nil")
		}
		if err := mgrB.UpdateSessionErr(oldSess.ID, func(s *Session) {
			s.ForceReadOnly = true
			s.Mode = ModeAsk
			s.Approval = ApprovalReadOnly
		}); err != nil {
			t.Fatalf("mgrB set ForceReadOnly: %v", err)
		}
		if err := mgrB.SendDeliveryWaitIfIdle(context.Background(), rtB.Session, "fake", "window B follow-up", "dlv-r15-b1"); err != nil {
			t.Fatalf("mgrB.SendDeliveryWaitIfIdle: %v", err)
		}

		// Window A reloads from disk and replaces its mounted runtime via PutSession.
		reloaded, err := storeA.Load(ws, oldSess.ID)
		if err != nil {
			t.Fatalf("storeA.Load reloaded: %v", err)
		}
		if len(reloaded.Messages) != 4 || !reloaded.ForceReadOnly {
			t.Fatalf("reloaded unexpected: len=%d ForceReadOnly=%v", len(reloaded.Messages), reloaded.ForceReadOnly)
		}
		mgrA.PutSession(reloaded)
		ep2 := mgrA.SessionEpoch(oldSess.ID)
		if ep2 <= ep1 {
			t.Fatalf("expected SessionEpoch to advance after PutSession replacement: ep1=%d ep2=%d", ep1, ep2)
		}

		// Stale oldSess pointer MUST be rejected across ALL send & delivery APIs
		// with ErrSessionReplaced + IsPreBackendRejection, 0 backend calls, and 0 disk mutations.
		staleCalls := []struct {
			name string
			fn   func() error
		}{
			{"SendPrompt", func() error { return mgrA.SendPrompt(oldSess, "fake", "stale async", nil, false) }},
			{"SendPromptWait", func() error { return mgrA.SendPromptWait(context.Background(), oldSess, "fake", "stale wait", nil) }},
			{"SendDeliveryIfIdle", func() error { return mgrA.SendDeliveryIfIdle(oldSess, "fake", "stale dlv", "dlv-stale-1") }},
			{"SendDeliveryWaitIfIdle", func() error {
				return mgrA.SendDeliveryWaitIfIdle(context.Background(), oldSess, "fake", "stale dlv wait", "dlv-stale-2")
			}},
		}
		for _, sc := range staleCalls {
			err := sc.fn()
			if !errors.Is(err, ErrSessionReplaced) || !IsPreBackendRejection(err) {
				t.Fatalf("%s(oldSess) = %v (IsPreBackend=%v); want ErrSessionReplaced + true", sc.name, err, IsPreBackendRejection(err))
			}
		}
		if got := backendA.runCount.Load(); got != 0 {
			t.Fatalf("backendA ran %d times on stale pointer; want 0", got)
		}

		// Disk MUST retain all 4 messages, ForceReadOnly=true, ModeAsk, ApprovalReadOnly, and receipt.
		disk, err := storeB.Load(ws, oldSess.ID)
		if err != nil {
			t.Fatalf("storeB.Load after stale rejections: %v", err)
		}
		if len(disk.Messages) != 4 || !disk.ForceReadOnly || disk.Mode != ModeAsk || disk.Approval != ApprovalReadOnly {
			t.Fatalf("disk corrupted after stale rejection: len=%d ForceReadOnly=%v Mode=%s Approval=%s",
				len(disk.Messages), disk.ForceReadOnly, disk.Mode, disk.Approval)
		}
		if len(disk.AcceptedDeliveryIDs) != 1 || disk.AcceptedDeliveryIDs[0] != "dlv-r15-b1" {
			t.Fatalf("disk lost receipt: %v", disk.AcceptedDeliveryIDs)
		}

		// Re-loading from disk in a fresh Manager and attempting editor_edit(save=true) MUST stay read-only.
		eng, err := engine.New(ws, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		mgrC := NewManager(eng, NewSessionStore(baseDir), nil)
		defer mgrC.Close()
		var httpCalls atomic.Int32
		editArgs, _ := json.Marshal(map[string]any{
			"path":     "value.txt",
			"old_text": "old",
			"new_text": "hacked",
			"save":     true,
		})
		mgrC.RegisterBackend(&OpenAICompatBackend{
			Preset:  config.AIProviderPreset{ID: "oa", BaseURL: "http://example.invalid", Model: "test"},
			Service: eng,
			Broker:  mgrC.Broker(),
			HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if httpCalls.Add(1) == 1 {
					payload, _ := json.Marshal(map[string]any{
						"choices": []map[string]any{{
							"delta": map[string]any{
								"tool_calls": []map[string]any{{
									"index": 0,
									"type":  "function",
									"id":    "call_edit_ro",
									"function": map[string]any{
										"name":      "editor_edit",
										"arguments": string(editArgs),
									},
								}},
							},
							"finish_reason": "tool_calls",
						}},
					})
					return sseResponse(string(payload)), nil
				}
				return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})},
		})
		rtC := mgrC.GetRuntime(ws, oldSess.ID)
		if rtC == nil || rtC.Session == nil || !rtC.Session.ForceReadOnly {
			t.Fatalf("reopened session lost ForceReadOnly: %+v", rtC)
		}
		if err := mgrC.SendPromptWait(context.Background(), rtC.Session, "oa", "try to edit", nil); err != nil {
			t.Fatalf("mgrC.SendPromptWait: %v", err)
		}
		gotVal, err := os.ReadFile(valPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotVal) != "old\n" {
			t.Fatalf("value.txt was modified after reload despite ForceReadOnly: got %q", string(gotVal))
		}
	})

	t.Run("DeleteThenRecreateSameIDRejectsStalePointerAndBumpsEpoch", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()
		backend := &r14ScriptedBackend{id: "fake"}
		mgr.RegisterBackend(backend)

		oldSess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		oldSess.Messages = []Message{{ID: "u-old", Role: "user", Text: "old", Done: true}}
		if err := store.Save(oldSess); err != nil {
			t.Fatal(err)
		}
		loadedOld, err := store.Load(ws, oldSess.ID)
		if err != nil {
			t.Fatal(err)
		}
		mgr.PutSession(loadedOld)
		ep1 := mgr.SessionEpoch(loadedOld.ID)

		if err := mgr.DeleteSession(ws, loadedOld.ID); err != nil {
			t.Fatal(err)
		}
		if got := mgr.SessionEpoch(loadedOld.ID); got != 0 {
			t.Fatalf("SessionEpoch after DeleteSession = %d; want 0", got)
		}

		recreated := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAsk, ApprovalReadOnly)
		recreated.ID = loadedOld.ID
		recreated.ForceReadOnly = true
		recreated.Messages = []Message{
			{ID: "u-new", Role: "user", Text: "fresh", Done: true},
			{ID: "a-new", Role: "assistant", Blocks: []ContentBlock{{Type: "text", Text: "fresh-reply"}}, Done: true},
		}
		savedRecreated, err := store.SaveReturningProvenance(recreated)
		if err != nil {
			t.Fatalf("SaveReturningProvenance recreated: %v", err)
		}
		mgr.PutSession(savedRecreated)
		ep2 := mgr.SessionEpoch(loadedOld.ID)
		if ep2 <= ep1 {
			t.Fatalf("expected strictly monotonic SessionEpoch across delete+recreate: ep1=%d ep2=%d", ep1, ep2)
		}

		if err := mgr.SendPromptWait(context.Background(), loadedOld, "fake", "stale write", nil); !errors.Is(err, ErrSessionReplaced) || !IsPreBackendRejection(err) {
			t.Fatalf("SendPromptWait(stale after delete+recreate) = %v; want ErrSessionReplaced + IsPreBackend", err)
		}
		if backend.runCount.Load() != 0 {
			t.Fatalf("backend ran %d times; want 0", backend.runCount.Load())
		}
		disk, err := store.Load(ws, loadedOld.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(disk.Messages) != 2 || disk.Messages[0].ID != "u-new" || !disk.ForceReadOnly {
			t.Fatalf("recreated disk session overwritten: len=%d ForceReadOnly=%v", len(disk.Messages), disk.ForceReadOnly)
		}
	})

	t.Run("StalePointerRejectedWhileNewSessionIsRunning", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		started := make(chan struct{})
		release := make(chan struct{})
		backend := &r14ScriptedBackend{
			id: "fake",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				emit(Event{Kind: EventTextDelta, Text: "ok"})
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		mgr.RegisterBackend(backend)

		oldSess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		mgr.PutSession(oldSess)
		ep1 := mgr.SessionEpoch(oldSess.ID)

		newSess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		newSess.ID = oldSess.ID
		mgr.PutSession(newSess)
		ep2 := mgr.SessionEpoch(newSess.ID)

		if err := mgr.SendPrompt(newSess, "fake", "active turn", nil, false); err != nil {
			t.Fatalf("SendPrompt(newSess): %v", err)
		}
		<-started

		if err := mgr.SendPrompt(oldSess, "fake", "stale enqueue", nil, false); !errors.Is(err, ErrSessionReplaced) || !IsPreBackendRejection(err) {
			close(release)
			t.Fatalf("SendPrompt(oldSess while newSess running) = %v; want ErrSessionReplaced + IsPreBackend", err)
		}
		if mgr.QueueFollowUpForEpoch(newSess.ID, ep1, "stale epoch follow-up") {
			close(release)
			t.Fatal("QueueFollowUpForEpoch accepted stale epoch")
		}
		if len(mgr.QueuedPrompts(newSess.ID)) != 0 {
			close(release)
			t.Fatalf("stale calls polluted QueuedPrompts: %+v", mgr.QueuedPrompts(newSess.ID))
		}
		if !mgr.QueueFollowUpForEpoch(newSess.ID, ep2, "valid epoch follow-up") {
			close(release)
			t.Fatal("QueueFollowUpForEpoch rejected valid current epoch")
		}
		mgr.Cancel(newSess.ID)
		close(release)
		<-mgr.SessionExitChan(newSess.ID)
	})
}

func TestR15P04BlockingTurnQueuedFollowUpRecomputesScope(t *testing.T) {
	cases := []struct {
		name              string
		wantApprovalCard  bool
		wantBetaEdited    bool
		wantReconfirmText string
		wantExternalErr   bool
	}{
		{name: "set-follow-before-queue", wantApprovalCard: true},
		{name: "set-explicit-before-queue", wantApprovalCard: true},
		{name: "set-follow-after-queue", wantReconfirmText: "edit peer beta"},
		{name: "all-projects-control", wantBetaEdited: true},
		{name: "external-scope-drift-reconfirm", wantReconfirmText: "edit peer beta", wantExternalErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alphaDir := t.TempDir()
			betaDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(alphaDir, "active.txt"), []byte("active\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			betaVal := filepath.Join(betaDir, "value.txt")
			if err := os.WriteFile(betaVal, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			eng, err := engine.New(alphaDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)
			betaRoot, _, err := eng.AddWorkspaceRoot(betaDir)
			if err != nil {
				t.Fatal(err)
			}
			roots := eng.WorkspaceRoots()
			if len(roots) < 2 {
				t.Fatalf("expected 2 workspace roots, got %d", len(roots))
			}
			alphaName := roots[0].Name
			eng.SetActiveCursor(filepath.Join(alphaDir, "active.txt"), 1, 1)

			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(eng, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			turn0Started := make(chan struct{})
			releaseTurn0 := make(chan struct{})
			var httpCalls atomic.Int32
			editArgs, _ := json.Marshal(map[string]any{
				"path":     betaRoot.Name + "/value.txt",
				"old_text": "old",
				"new_text": "edited",
				"save":     true,
			})
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				call := httpCalls.Add(1)
				if call == 1 {
					close(turn0Started)
					<-releaseTurn0
					return sseResponse(`{"choices":[{"delta":{"content":"turn-0-done"},"finish_reason":"stop"}]}`), nil
				}
				if call == 2 {
					payload, _ := json.Marshal(map[string]any{
						"choices": []map[string]any{{
							"delta": map[string]any{
								"tool_calls": []map[string]any{{
									"index": 0,
									"type":  "function",
									"id":    "call_edit_beta_t1",
									"function": map[string]any{
										"name":      "editor_edit",
										"arguments": string(editArgs),
									},
								}},
							},
							"finish_reason": "tool_calls",
						}},
					})
					return sseResponse(string(payload)), nil
				}
				return sseResponse(`{"choices":[{"delta":{"content":"turn-1-done"},"finish_reason":"stop"}]}`), nil
			})}
			mgrA.RegisterBackend(&OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: "oa-inline-scope", BaseURL: "http://example.invalid", Model: "test"},
				Service:    eng,
				Broker:     mgrA.Broker(),
				HTTPClient: client,
			})

			sess := NewDraftSession(alphaDir, "oa-inline-scope", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
			sess.ScopeRoot = ""
			sess.FollowActiveFile = false
			mgrA.PutSession(sess)

			done := make(chan error, 1)
			go func() {
				done <- mgrA.SendPromptWait(context.Background(), sess, "oa-inline-scope", "turn 0", nil)
			}()

			select {
			case <-turn0Started:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for turn 0 HTTP request")
			}

			att := ContextAttachment{Kind: "file", Label: "active.txt", Path: "active.txt"}
			switch tc.name {
			case "set-follow-before-queue":
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) { s.FollowActiveFile = true }); err != nil {
					t.Fatalf("set FollowActiveFile: %v", err)
				}
				if !mgrA.QueueFollowUp(sess.ID, "edit peer beta", att) {
					t.Fatal("QueueFollowUp failed")
				}
			case "set-explicit-before-queue":
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) { s.ScopeRoot = alphaName }); err != nil {
					t.Fatalf("set ScopeRoot: %v", err)
				}
				if !mgrA.QueueFollowUp(sess.ID, "edit peer beta", att) {
					t.Fatal("QueueFollowUp failed")
				}
			case "set-follow-after-queue":
				if !mgrA.QueueFollowUp(sess.ID, "edit peer beta", att) {
					t.Fatal("QueueFollowUp failed")
				}
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) { s.FollowActiveFile = true }); err != nil {
					t.Fatalf("set FollowActiveFile after queue: %v", err)
				}
			case "all-projects-control":
				if !mgrA.QueueFollowUp(sess.ID, "edit peer beta", att) {
					t.Fatal("QueueFollowUp failed")
				}
			case "external-scope-drift-reconfirm":
				if !mgrA.QueueFollowUp(sess.ID, "edit peer beta", att) {
					t.Fatal("QueueFollowUp failed")
				}
				if mgrB.GetRuntime(alphaDir, sess.ID) == nil {
					t.Fatal("mgrB.GetRuntime nil")
				}
				if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) { s.FollowActiveFile = true }); err != nil {
					t.Fatalf("mgrB set FollowActiveFile: %v", err)
				}
			}

			close(releaseTurn0)

			if tc.wantApprovalCard {
				deadline := time.Now().Add(5 * time.Second)
				var pending *PendingApproval
				for time.Now().Before(deadline) {
					pending = mgrA.PendingApproval(sess.ID)
					if pending != nil {
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
				if pending == nil || pending.ToolName != "editor_edit" {
					t.Fatalf("expected out-of-scope approval card for Turn 1 editor_edit, got %+v", pending)
				}
				if !mgrA.ResolveApprovalRequest(pending, DecisionDeny) {
					t.Fatal("ResolveApprovalRequest(DecisionDeny) failed")
				}
			}

			select {
			case err := <-done:
				if tc.wantExternalErr {
					if !errors.Is(err, ErrSessionVersionConflict) && !errors.Is(err, ErrSessionPolicyDrift) {
						t.Fatalf("external scope drift SendPromptWait = %v; want version conflict or policy drift", err)
					}
				} else if err != nil {
					t.Fatalf("SendPromptWait: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("SendPromptWait timed out")
			}

			gotBytes, err := os.ReadFile(betaVal)
			if err != nil {
				t.Fatal(err)
			}
			wantVal := "old\n"
			if tc.wantBetaEdited {
				wantVal = "edited\n"
			}
			if string(gotBytes) != wantVal {
				t.Fatalf("beta/value.txt = %q; want %q", string(gotBytes), wantVal)
			}

			if tc.wantReconfirmText != "" {
				if got := httpCalls.Load(); got != 1 {
					t.Fatalf("external scope drift should NOT start Turn 1 HTTP request; got %d calls", got)
				}
				reconfirm := mgrA.PendingReconfirmEntries(sess.ID)
				if len(reconfirm) != 1 || reconfirm[0].Text != tc.wantReconfirmText || len(reconfirm[0].Attachments) != 1 || reconfirm[0].Attachments[0].Path != "active.txt" {
					t.Fatalf("PendingReconfirmEntries = %+v; want [%q with active.txt]", reconfirm, tc.wantReconfirmText)
				}
			}
		})
	}
}

func TestR15P11MultiSegmentSteerAndLocalNoteMergeWithCrossWindowMetadata(t *testing.T) {
	t.Run("SingleSteerLocalRenameForeignPinPreservesFullTranscript", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, "note.txt"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		eng, err := engine.New(ws, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)
		mgrA := NewManager(eng, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		req1Entered := make(chan struct{})
		releaseReq1 := make(chan struct{})
		req2Entered := make(chan struct{})
		releaseReq2 := make(chan struct{})
		var req2Body atomic.Value
		var calls atomic.Int32

		readArgs, _ := json.Marshal(map[string]any{"path": "note.txt"})
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			bodyBytes, _ := io.ReadAll(req.Body)
			switch calls.Add(1) {
			case 1:
				close(req1Entered)
				<-releaseReq1
				// Emit segment 1 text + a read-only tool call so OpenAICompatBackend
				// loops and calls req.DrainSteer() -> EventUserInjected!
				chunk1 := `{"choices":[{"delta":{"content":"segment1"}}]}`
				chunk2, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{{
						"delta": map[string]any{
							"tool_calls": []map[string]any{{
								"index": 0,
								"type":  "function",
								"id":    "call_read_1",
								"function": map[string]any{
									"name":      "editor_read",
									"arguments": string(readArgs),
								},
							}},
						},
						"finish_reason": "tool_calls",
					}},
				})
				return sseResponse(chunk1, string(chunk2)), nil
			case 2:
				req2Body.Store(string(bodyBytes))
				close(req2Entered)
				<-releaseReq2
				return sseResponse(`{"choices":[{"delta":{"content":"segment2"},"finish_reason":"stop"}]}`), nil
			default:
				return sseResponse(`{"choices":[{"delta":{"content":"extra"},"finish_reason":"stop"}]}`), nil
			}
		})}
		mgrA.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "oa-steer", BaseURL: "http://example.invalid", Model: "test"},
			Service:    eng,
			Broker:     mgrA.Broker(),
			HTTPClient: client,
		})

		sess := NewDraftSession(ws, "oa-steer", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		mgrA.PutSession(sess)

		if err := mgrA.SendPrompt(sess, "oa-steer", "main request", nil, false); err != nil {
			t.Fatalf("SendPrompt: %v", err)
		}
		<-req1Entered

		steerAtt := ContextAttachment{Kind: "file", Label: "note.txt", Path: "note.txt"}
		if !mgrA.QueueFollowUp(sess.ID, "steer-first", steerAtt) {
			t.Fatal("QueueFollowUp failed")
		}
		close(releaseReq1)

		select {
		case <-req2Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for second HTTP request after DrainSteer")
		}
		if body, _ := req2Body.Load().(string); !strings.Contains(body, "steer-first") {
			t.Fatalf("second HTTP request did not include steer-first: %q", body)
		}

		// Local window renames mid-segment-2 (committing full multi-segment suffix to disk).
		if err := mgrA.RenameSession(ws, sess.ID, "Local Steer Title"); err != nil {
			t.Fatalf("mgrA.RenameSession: %v", err)
		}
		// Window B loads disk and pins.
		if pinned, err := mgrB.TogglePinSession(ws, sess.ID); err != nil || !pinned {
			t.Fatalf("mgrB.TogglePinSession = (%v, %v); want (true, nil)", pinned, err)
		}

		close(releaseReq2)
		select {
		case <-mgrA.SessionExitChan(sess.ID):
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for SessionExitChan")
		}

		if lastErr := mgrA.LastSaveError(sess.ID); lastErr != "" {
			t.Fatalf("unexpected LastSaveError after multi-segment steer merge: %q", lastErr)
		}

		disk, err := NewSessionStore(baseDir).Load(ws, sess.ID)
		if err != nil {
			t.Fatalf("fresh Store.Load: %v", err)
		}
		if !disk.Pinned || disk.Title != "Local Steer Title" {
			t.Fatalf("disk metadata lost: Pinned=%v Title=%q", disk.Pinned, disk.Title)
		}
		if len(disk.Messages) != 4 {
			t.Fatalf("disk message count = %d; want 4", len(disk.Messages))
		}
		if !disk.Messages[1].Done || disk.Messages[1].PlainText() != "segment1" {
			t.Fatalf("segment1 unexpected: done=%v text=%q", disk.Messages[1].Done, disk.Messages[1].PlainText())
		}
		if disk.Messages[2].Text != "steer-first" || len(disk.Messages[2].Attachments) != 1 || disk.Messages[2].Attachments[0].Path != "note.txt" {
			t.Fatalf("steer user message unexpected: %+v", disk.Messages[2])
		}
		if !disk.Messages[3].Done || disk.Messages[3].PlainText() != "segment2" {
			t.Fatalf("segment2 lost on disk: done=%v text=%q", disk.Messages[3].Done, disk.Messages[3].PlainText())
		}
	})

	t.Run("DoubleSteerAndLocalHelpNoteMergeWhileExternalTamperAndCreatedAtConflict", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)
		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		pauseSteer2 := make(chan struct{})
		releaseSteer2 := make(chan struct{})
		backend := &r14ScriptedBackend{
			id: "fake",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				emit(Event{Kind: EventTextDelta, Text: "seg1"})
				emit(Event{Kind: EventUserInjected, Text: "steer-first", Attachments: []ContextAttachment{{Kind: "file", Path: "a.go"}}})
				emit(Event{Kind: EventTextDelta, Text: "seg2"})
				emit(Event{Kind: EventUserInjected, Text: "steer-second"})
				emit(Event{Kind: EventTextDelta, Text: "alpha-beta-"})
				close(pauseSteer2)
				select {
				case <-releaseSteer2:
				case <-ctx.Done():
					return ctx.Err()
				}
				emit(Event{Kind: EventTextDelta, Text: "omega"})
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		mgrA.RegisterBackend(backend)

		sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		mgrA.PutSession(sess)

		done := make(chan error, 1)
		go func() {
			done <- mgrA.SendPromptWait(context.Background(), sess, "fake", "multi-steer + help", nil)
		}()
		<-pauseSteer2

		// Insert /help local note mid-turn so the active assistant segment is NO LONGER at len-1!
		mgrA.AppendLocalNote(sess.ID, "/help", "Help docs")
		// Local pin commits [u0, a0, u-steer1, a-steer1, u-steer2, a-steer2("alpha-beta-"), u-local, a-local].
		if pinned, err := mgrA.TogglePinSession(ws, sess.ID); err != nil || !pinned {
			t.Fatalf("mgrA.TogglePinSession = (%v, %v); want (true, nil)", pinned, err)
		}
		// Window B renames concurrently.
		if err := mgrB.RenameSession(ws, sess.ID, "Foreign Renamed"); err != nil {
			t.Fatalf("mgrB.RenameSession: %v", err)
		}

		close(releaseSteer2)
		if err := <-done; err != nil {
			t.Fatalf("SendPromptWait multi-steer + /help failed: %v", err)
		}

		disk, err := NewSessionStore(baseDir).Load(ws, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !disk.Pinned || disk.Title != "Foreign Renamed" {
			t.Fatalf("metadata mismatch: Pinned=%v Title=%q", disk.Pinned, disk.Title)
		}
		// Expect 8 messages: u0, a0(seg1), u-steer1, a-steer1(seg2), u-steer2, a-steer2(alpha-beta-omega), u-local(/help), a-local(Help docs).
		if len(disk.Messages) != 8 {
			t.Fatalf("disk message count = %d; want 8", len(disk.Messages))
		}
		if !disk.Messages[5].Done || disk.Messages[5].PlainText() != "alpha-beta-omega" {
			t.Fatalf("final steer segment unexpected: done=%v text=%q", disk.Messages[5].Done, disk.Messages[5].PlainText())
		}
		if disk.Messages[6].Text != "/help" || disk.Messages[7].PlainText() != "Help docs" {
			t.Fatalf("local /help messages lost: [6]=%q [7]=%q", disk.Messages[6].Text, disk.Messages[7].PlainText())
		}

		// Negative control (Bonus #2): Window B editing ONLY persisted Message.CreatedAt on the
		// active unfinished segment MUST still fail closed with ErrSessionVersionConflict!
		pauseCreatedAt := make(chan struct{})
		releaseCreatedAt := make(chan struct{})
		backend.fn = func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
			emit(Event{Kind: EventTextDelta, Text: "part1-"})
			close(pauseCreatedAt)
			select {
			case <-releaseCreatedAt:
			case <-ctx.Done():
				return ctx.Err()
			}
			emit(Event{Kind: EventTextDelta, Text: "part2"})
			emit(Event{Kind: EventDone})
			return nil
		}
		done2 := make(chan error, 1)
		go func() {
			done2 <- mgrA.SendPromptWait(context.Background(), sess, "fake", "created-at tamper check", nil)
		}()
		<-pauseCreatedAt
		if err := mgrA.RenameSession(ws, sess.ID, "Before Tamper"); err != nil {
			t.Fatalf("mgrA.RenameSession before tamper: %v", err)
		}
		tamperedTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
		reloadedB, err := storeB.Load(ws, sess.ID)
		if err != nil {
			close(releaseCreatedAt)
			t.Fatal(err)
		}
		mgrB.PutSession(reloadedB)
		if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) {
			s.Messages[len(s.Messages)-1].CreatedAt = tamperedTime
		}); err != nil {
			close(releaseCreatedAt)
			t.Fatalf("mgrB tamper CreatedAt: %v", err)
		}
		close(releaseCreatedAt)
		if err := <-done2; !errors.Is(err, ErrSessionVersionConflict) {
			t.Fatalf("expected ErrSessionVersionConflict when Window B edited CreatedAt, got %v", err)
		}
		afterTamper, err := storeB.Load(ws, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !afterTamper.Messages[len(afterTamper.Messages)-1].CreatedAt.Equal(tamperedTime) {
			t.Fatalf("external CreatedAt edit was overwritten: got %v want %v",
				afterTamper.Messages[len(afterTamper.Messages)-1].CreatedAt, tamperedTime)
		}
	})
}

func TestR15P12PreBackendCancelRollsBackMemoryDiskAndNextHTTPRequest(t *testing.T) {
	t.Run("CancelBeforeBackendRollsBackAndNextHTTPExcludesCanceledPrompt", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		var reqBodiesMu sync.Mutex
		var reqBodies []string
		var httpCalls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			bodyBytes, _ := io.ReadAll(req.Body)
			reqBodiesMu.Lock()
			reqBodies = append(reqBodies, string(bodyBytes))
			reqBodiesMu.Unlock()
			httpCalls.Add(1)
			return sseResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
		})}
		mgr.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "oa-stop", BaseURL: "http://example.invalid", Model: "test"},
			Broker:     mgr.Broker(),
			HTTPClient: client,
		})

		sess := NewDraftSession(ws, "oa-stop", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		sess.Messages = []Message{{ID: "u-seed", Role: "user", Text: "seed-message", Done: true, CreatedAt: time.Now().Add(-time.Minute)}}
		if err := store.Save(sess); err != nil {
			t.Fatal(err)
		}
		loaded, err := store.Load(ws, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		mgr.PutSession(loaded)

		hookEntered := make(chan struct{})
		releaseHook := make(chan struct{})
		mgr.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			close(hookEntered)
			<-releaseHook
			return nil
		})

		ctx, cancel := context.WithCancel(context.Background())
		canceledDone := make(chan error, 1)
		go func() {
			canceledDone <- mgr.SendPromptWait(ctx, loaded, "oa-stop", "SECRET_CANCELED_PROMPT", []ContextAttachment{{Kind: "file", Path: "secret.txt"}})
		}()

		select {
		case <-hookEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for beforeTurnStartHook")
		}

		// Simulate UI Stop (CancelAndTakeQueued + ctx cancel) BEFORE backend.RunTurn.
		_ = mgr.CancelAndTakeQueued(loaded.ID)
		cancel()
		close(releaseHook)

		stopErr := <-canceledDone
		if !errors.Is(stopErr, context.Canceled) || !IsPreBackendRejection(stopErr) {
			t.Fatalf("pre-backend cancel err = %v (IsPreBackend=%v); want context.Canceled + true", stopErr, IsPreBackendRejection(stopErr))
		}
		if got := httpCalls.Load(); got != 0 {
			t.Fatalf("canceled pre-backend turn made %d HTTP calls; want 0", got)
		}
		if pending := mgr.PendingReconfirmEntries(loaded.ID); len(pending) != 0 {
			t.Fatalf("ordinary Turn 0 pre-backend cancel should not duplicate into PendingReconfirmEntries: %+v", pending)
		}

		// BOTH memory AND disk MUST roll back cleanly to the single seed message!
		memSnap, ok := mgr.SessionSnapshot(loaded.ID)
		if !ok || len(memSnap.Messages) != 1 || memSnap.Messages[0].ID != "u-seed" {
			t.Fatalf("memory did not roll back: ok=%v len=%d", ok, len(memSnap.Messages))
		}
		diskSnap, err := store.Load(ws, loaded.ID)
		if err != nil {
			t.Fatalf("store.Load after pre-backend cancel: %v", err)
		}
		if len(diskSnap.Messages) != 1 || diskSnap.Messages[0].ID != "u-seed" {
			t.Fatalf("disk retained canceled prompt: len=%d msgs=%+v", len(diskSnap.Messages), diskSnap.Messages)
		}

		// Submit a DIFFERENT prompt: next HTTP request MUST contain 0 occurrences of SECRET_CANCELED_PROMPT.
		mgr.SetBeforeTurnStartHook(nil)
		if err := mgr.SendPromptWait(context.Background(), loaded, "oa-stop", "FRESH_SECOND_PROMPT", nil); err != nil {
			t.Fatalf("second SendPromptWait: %v", err)
		}
		reqBodiesMu.Lock()
		if len(reqBodies) != 1 {
			reqBodiesMu.Unlock()
			t.Fatalf("expected 1 HTTP request, got %d", len(reqBodies))
		}
		body1 := reqBodies[0]
		reqBodiesMu.Unlock()
		if strings.Contains(body1, "SECRET_CANCELED_PROMPT") {
			t.Fatalf("next HTTP request leaked canceled prompt: %s", body1)
		}
		if strings.Count(body1, "FRESH_SECOND_PROMPT") != 1 {
			t.Fatalf("next HTTP request missing fresh prompt: %s", body1)
		}
	})

	t.Run("CancelBeforeBackendThenExplicitResendAppearsOnce", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		var lastBody atomic.Value
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(req.Body)
			lastBody.Store(string(b))
			return sseResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
		})}
		mgr.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "oa-resend", BaseURL: "http://example.invalid", Model: "test"},
			Broker:     mgr.Broker(),
			HTTPClient: client,
		})

		sess := NewDraftSession(ws, "oa-resend", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		hookEntered := make(chan struct{})
		releaseHook := make(chan struct{})
		mgr.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			close(hookEntered)
			<-releaseHook
			return nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptWait(ctx, sess, "oa-resend", "EXACT_RESEND_TEXT", nil)
		}()
		<-hookEntered
		cancel()
		close(releaseHook)
		if err := <-done; !errors.Is(err, context.Canceled) || !IsPreBackendRejection(err) {
			t.Fatalf("first cancel err = %v", err)
		}

		// Draft file should have been cleanly removed (0 messages left).
		if _, err := store.Load(ws, sess.ID); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected rolled-back empty draft file to be removed, got err=%v", err)
		}

		mgr.SetBeforeTurnStartHook(nil)
		if err := mgr.SendPromptWait(context.Background(), sess, "oa-resend", "EXACT_RESEND_TEXT", nil); err != nil {
			t.Fatalf("explicit resend failed: %v", err)
		}
		body, _ := lastBody.Load().(string)
		if got := strings.Count(body, "EXACT_RESEND_TEXT"); got != 1 {
			t.Fatalf("explicit resend appeared %d times in HTTP request; want 1: %s", got, body)
		}
	})

	t.Run("CancelAfterBackendEntryPreservesHistory", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		inBackend := make(chan struct{})
		backend := &r14ScriptedBackend{
			id: "fake",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				emit(Event{Kind: EventTextDelta, Text: "partial-answer"})
				close(inBackend)
				<-ctx.Done()
				return ctx.Err()
			},
		}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptWait(ctx, sess, "fake", "started prompt", nil)
		}()
		<-inBackend
		cancel()
		err := <-done
		if !errors.Is(err, context.Canceled) || IsPreBackendRejection(err) {
			t.Fatalf("post-backend cancel = %v (IsPreBackend=%v); want context.Canceled + false", err, IsPreBackendRejection(err))
		}
		disk, loadErr := store.Load(ws, sess.ID)
		if loadErr != nil {
			t.Fatalf("store.Load after post-backend cancel: %v", loadErr)
		}
		if len(disk.Messages) != 2 || !disk.Messages[1].Done || disk.Messages[1].PlainText() != "partial-answer" {
			t.Fatalf("post-backend cancel lost partial reply: len=%d done=%v text=%q",
				len(disk.Messages), len(disk.Messages) >= 2 && disk.Messages[1].Done, disk.Messages[1].PlainText())
		}
	})
}

func TestR16P01MidTurnBackendSwitchRouting(t *testing.T) {
	type capturedHTTPReq struct {
		host  string
		model string
		body  string
	}
	parseReq := func(r *http.Request) capturedHTTPReq {
		raw, _ := io.ReadAll(r.Body)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &payload)
		return capturedHTTPReq{
			host:  r.URL.Host,
			model: payload.Model,
			body:  string(raw),
		}
	}

	makeManagerWithTwoProviders := func(t *testing.T, withToolStepOnA bool) (
		ws string,
		store *SessionStore,
		mgr *Manager,
		aEntered chan struct{},
		releaseA chan struct{},
		reqsA *[]capturedHTTPReq,
		reqsB *[]capturedHTTPReq,
		reqMu *sync.Mutex,
	) {
		t.Helper()
		ws = t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, "note.txt"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		eng, err := engine.New(ws, "headless")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = eng.Close() })
		eng.ConfigureLSPs(nil)

		store = NewSessionStore(t.TempDir())
		mgr = NewManager(eng, store, nil)
		t.Cleanup(func() { mgr.Close() })

		aEntered = make(chan struct{})
		releaseA = make(chan struct{})
		var aOnce sync.Once
		var aCalls atomic.Int32
		reqMu = &sync.Mutex{}
		reqsA = &[]capturedHTTPReq{}
		reqsB = &[]capturedHTTPReq{}

		readArgs, _ := json.Marshal(map[string]any{"path": "note.txt"})
		clientA := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			capReq := parseReq(req)
			reqMu.Lock()
			*reqsA = append(*reqsA, capReq)
			reqMu.Unlock()
			n := aCalls.Add(1)
			if n == 1 {
				aOnce.Do(func() { close(aEntered) })
				<-releaseA
				if withToolStepOnA {
					chunk1 := `{"choices":[{"delta":{"content":"A-step1"}}]}`
					chunk2, _ := json.Marshal(map[string]any{
						"choices": []map[string]any{{
							"delta": map[string]any{
								"tool_calls": []map[string]any{{
									"index": 0,
									"type":  "function",
									"id":    "call_read_r16",
									"function": map[string]any{
										"name":      "editor_read",
										"arguments": string(readArgs),
									},
								}},
							},
							"finish_reason": "tool_calls",
						}},
					})
					return sseResponse(chunk1, string(chunk2)), nil
				}
				return sseResponse(`{"choices":[{"delta":{"content":"A-turn0-done"},"finish_reason":"stop"}]}`), nil
			}
			return sseResponse(`{"choices":[{"delta":{"content":"A-next-done"},"finish_reason":"stop"}]}`), nil
		})}
		clientB := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			capReq := parseReq(req)
			reqMu.Lock()
			*reqsB = append(*reqsB, capReq)
			reqMu.Unlock()
			return sseResponse(`{"choices":[{"delta":{"content":"B-reply-done"},"finish_reason":"stop"}]}`), nil
		})}

		mgr.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "route-A", BaseURL: "http://a.example.invalid/v1", Model: "model-one"},
			Service:    eng,
			Broker:     mgr.Broker(),
			HTTPClient: clientA,
		})
		mgr.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "route-B", BaseURL: "http://b.example.invalid/v1", Model: "model-two"},
			Service:    eng,
			Broker:     mgr.Broker(),
			HTTPClient: clientB,
		})
		return
	}

	attForB := ContextAttachment{
		Kind:    "file",
		Label:   "secret.txt",
		Path:    "secret.txt",
		Content: "SECRET_FOR_B_ONLY",
	}

	t.Run("ordinary-switch-then-queue", func(t *testing.T) {
		ws, store, mgr, aEntered, releaseA, reqsA, reqsB, reqMu := makeManagerWithTwoProviders(t, true)
		sess := NewDraftSession(ws, "route-A", BackendOpenAICompat, "model-one", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		if err := mgr.SendPrompt(sess, "route-A", "initial for A", nil, false); err != nil {
			t.Fatalf("SendPrompt: %v", err)
		}
		<-aEntered

		if err := mgr.UpdateSessionErr(sess.ID, func(s *Session) {
			s.BackendID = "route-B"
			s.BackendKind = BackendOpenAICompat
			s.Model = "model-two"
			s.CLISessionID = ""
		}); err != nil {
			t.Fatalf("UpdateSessionErr(A->B): %v", err)
		}
		if !mgr.QueueFollowUp(sess.ID, "ONLY_FOR_B_ORDINARY", attForB) {
			t.Fatal("QueueFollowUp failed")
		}
		close(releaseA)

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			snap, running, queued, ok := mgr.SnapshotSession(sess.ID)
			if ok && !running && len(queued) == 0 && len(snap.Messages) == 4 && snap.Messages[3].Done {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		<-mgr.SessionExitChan(sess.ID)

		reqMu.Lock()
		gotA := append([]capturedHTTPReq(nil), (*reqsA)...)
		gotB := append([]capturedHTTPReq(nil), (*reqsB)...)
		reqMu.Unlock()

		if len(gotA) == 0 {
			t.Fatal("expected Turn 0 request on route-A")
		}
		for i, r := range gotA {
			if r.host != "a.example.invalid" || r.model != "model-one" {
				t.Fatalf("route-A req[%d] unexpected target: host=%q model=%q", i, r.host, r.model)
			}
			if strings.Contains(r.body, "ONLY_FOR_B_ORDINARY") || strings.Contains(r.body, "SECRET_FOR_B_ONLY") {
				t.Fatalf("route-A req[%d] leaked post-switch follow-up/attachment: %s", i, r.body)
			}
		}
		if len(gotB) != 1 {
			t.Fatalf("expected exactly 1 request on route-B, got %d (%+v)", len(gotB), gotB)
		}
		if gotB[0].host != "b.example.invalid" || gotB[0].model != "model-two" {
			t.Fatalf("route-B req unexpected target: host=%q model=%q", gotB[0].host, gotB[0].model)
		}
		if !strings.Contains(gotB[0].body, "ONLY_FOR_B_ORDINARY") || !strings.Contains(gotB[0].body, "SECRET_FOR_B_ONLY") {
			t.Fatalf("route-B req missing follow-up or attachment: %s", gotB[0].body)
		}
		if reconfirm := mgr.PendingReconfirmEntries(sess.ID); len(reconfirm) != 0 {
			t.Fatalf("expected 0 PendingReconfirmEntries, got %+v", reconfirm)
		}
		disk, err := store.Load(ws, sess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if disk.BackendID != "route-B" || disk.Model != "model-two" || len(disk.Messages) != 4 || !disk.Messages[3].Done {
			t.Fatalf("disk state unexpected: backend=%q model=%q msgs=%d", disk.BackendID, disk.Model, len(disk.Messages))
		}
	})

	t.Run("managed-switch-then-queue", func(t *testing.T) {
		ws, store, mgr, aEntered, releaseA, reqsA, reqsB, reqMu := makeManagerWithTwoProviders(t, false)
		sess := NewDraftSession(ws, "route-A", BackendOpenAICompat, "model-one", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptWait(context.Background(), sess, "route-A", "initial managed A", nil)
		}()
		<-aEntered

		if err := mgr.UpdateSessionErr(sess.ID, func(s *Session) {
			s.BackendID = "route-B"
			s.BackendKind = BackendOpenAICompat
			s.Model = "model-two"
			s.CLISessionID = ""
		}); err != nil {
			t.Fatalf("UpdateSessionErr(A->B): %v", err)
		}
		if !mgr.QueueFollowUp(sess.ID, "ONLY_FOR_B_MANAGED", attForB) {
			t.Fatal("QueueFollowUp failed")
		}
		close(releaseA)

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("SendPromptWait: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SendPromptWait timed out")
		}

		reqMu.Lock()
		gotA := append([]capturedHTTPReq(nil), (*reqsA)...)
		gotB := append([]capturedHTTPReq(nil), (*reqsB)...)
		reqMu.Unlock()

		if len(gotA) != 1 || gotA[0].host != "a.example.invalid" || gotA[0].model != "model-one" {
			t.Fatalf("route-A calls unexpected: %+v", gotA)
		}
		if strings.Contains(gotA[0].body, "ONLY_FOR_B_MANAGED") || strings.Contains(gotA[0].body, "SECRET_FOR_B_ONLY") {
			t.Fatalf("route-A leaked managed follow-up/attachment: %s", gotA[0].body)
		}
		if len(gotB) != 1 || gotB[0].host != "b.example.invalid" || gotB[0].model != "model-two" {
			t.Fatalf("route-B calls unexpected: %+v", gotB)
		}
		if !strings.Contains(gotB[0].body, "ONLY_FOR_B_MANAGED") || !strings.Contains(gotB[0].body, "SECRET_FOR_B_ONLY") {
			t.Fatalf("route-B missing managed follow-up/attachment: %s", gotB[0].body)
		}
		if reconfirm := mgr.PendingReconfirmEntries(sess.ID); len(reconfirm) != 0 {
			t.Fatalf("expected 0 PendingReconfirmEntries, got %+v", reconfirm)
		}
		disk, err := store.Load(ws, sess.ID)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if disk.BackendID != "route-B" || disk.Model != "model-two" || len(disk.Messages) != 4 || !disk.Messages[3].Done {
			t.Fatalf("disk state unexpected: backend=%q model=%q msgs=%d", disk.BackendID, disk.Model, len(disk.Messages))
		}
	})

	for _, mode := range []string{"ordinary-queued-first", "managed-queued-first"} {
		t.Run(mode, func(t *testing.T) {
			ws, _, mgr, aEntered, releaseA, reqsA, reqsB, reqMu := makeManagerWithTwoProviders(t, mode == "ordinary-queued-first")
			sess := NewDraftSession(ws, "route-A", BackendOpenAICompat, "model-one", ModeAgent, ApprovalAuto)
			mgr.PutSession(sess)

			done := make(chan error, 1)
			if mode == "managed-queued-first" {
				go func() {
					done <- mgr.SendPromptWait(context.Background(), sess, "route-A", "initial A", nil)
				}()
			} else {
				if err := mgr.SendPrompt(sess, "route-A", "initial A", nil, false); err != nil {
					t.Fatalf("SendPrompt: %v", err)
				}
			}
			<-aEntered

			// Queue while STILL on route-A, THEN switch session to route-B.
			if !mgr.QueueFollowUp(sess.ID, "QUEUED_BEFORE_SWITCH", attForB) {
				t.Fatal("QueueFollowUp failed")
			}
			if err := mgr.UpdateSessionErr(sess.ID, func(s *Session) {
				s.BackendID = "route-B"
				s.BackendKind = BackendOpenAICompat
				s.Model = "model-two"
				s.CLISessionID = ""
			}); err != nil {
				t.Fatalf("UpdateSessionErr(A->B): %v", err)
			}
			close(releaseA)

			if mode == "managed-queued-first" {
				if err := <-done; err != nil {
					t.Fatalf("SendPromptWait: %v", err)
				}
			} else {
				<-mgr.SessionExitChan(sess.ID)
			}

			reqMu.Lock()
			gotA := append([]capturedHTTPReq(nil), (*reqsA)...)
			gotB := append([]capturedHTTPReq(nil), (*reqsB)...)
			reqMu.Unlock()

			for i, r := range gotA {
				if strings.Contains(r.body, "QUEUED_BEFORE_SWITCH") || strings.Contains(r.body, "SECRET_FOR_B_ONLY") {
					t.Fatalf("%s: route-A req[%d] received pre-switch queued prompt: %s", mode, i, r.body)
				}
			}
			if len(gotB) != 0 {
				t.Fatalf("%s: route-B should NOT silently receive pre-switch queued prompt; got %d calls", mode, len(gotB))
			}
			reconfirm := mgr.PendingReconfirmEntries(sess.ID)
			if len(reconfirm) != 1 || reconfirm[0].Text != "QUEUED_BEFORE_SWITCH" || len(reconfirm[0].Attachments) != 1 || reconfirm[0].Attachments[0].Content != "SECRET_FOR_B_ONLY" {
				t.Fatalf("%s: PendingReconfirmEntries = %+v; want [QUEUED_BEFORE_SWITCH with attachment]", mode, reconfirm)
			}
		})
	}

	t.Run("same-provider-and-model-only-controls", func(t *testing.T) {
		// Same provider + same model: ordinary DrainSteer still folds in-flight.
		ws1, _, mgr1, aEntered1, releaseA1, reqsA1, _, reqMu1 := makeManagerWithTwoProviders(t, true)
		s1 := NewDraftSession(ws1, "route-A", BackendOpenAICompat, "model-one", ModeAgent, ApprovalAuto)
		mgr1.PutSession(s1)
		if err := mgr1.SendPrompt(s1, "route-A", "same-provider turn", nil, false); err != nil {
			t.Fatal(err)
		}
		<-aEntered1
		if !mgr1.QueueFollowUp(s1.ID, "SAME_PROVIDER_STEER", attForB) {
			t.Fatal("QueueFollowUp failed")
		}
		close(releaseA1)
		<-mgr1.SessionExitChan(s1.ID)
		reqMu1.Lock()
		gotA1 := append([]capturedHTTPReq(nil), (*reqsA1)...)
		reqMu1.Unlock()
		if len(gotA1) != 2 || !strings.Contains(gotA1[1].body, "SAME_PROVIDER_STEER") || gotA1[1].model != "model-one" {
			t.Fatalf("same-provider DrainSteer unexpected: %+v", gotA1)
		}

		// Model-only change on SAME provider (ordinary async): DrainSteer skips
		// old model-one loop; Turn 1 runs on route-A with model-two!
		ws2, _, mgr2, aEntered2, releaseA2, reqsA2, reqsB2, reqMu2 := makeManagerWithTwoProviders(t, false)
		s2 := NewDraftSession(ws2, "route-A", BackendOpenAICompat, "model-one", ModeAgent, ApprovalAuto)
		mgr2.PutSession(s2)
		if err := mgr2.SendPrompt(s2, "route-A", "turn 0 model-one", nil, false); err != nil {
			t.Fatal(err)
		}
		<-aEntered2
		if err := mgr2.UpdateSessionErr(s2.ID, func(s *Session) {
			s.Model = "model-two"
		}); err != nil {
			t.Fatalf("UpdateSessionErr(model-only): %v", err)
		}
		if !mgr2.QueueFollowUp(s2.ID, "MODEL_TWO_FOLLOWUP") {
			t.Fatal("QueueFollowUp failed")
		}
		close(releaseA2)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			snap, running, queued, ok := mgr2.SnapshotSession(s2.ID)
			if ok && !running && len(queued) == 0 && len(snap.Messages) == 4 && snap.Messages[3].Done {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		<-mgr2.SessionExitChan(s2.ID)
		reqMu2.Lock()
		gotA2 := append([]capturedHTTPReq(nil), (*reqsA2)...)
		gotB2 := append([]capturedHTTPReq(nil), (*reqsB2)...)
		reqMu2.Unlock()
		if len(gotB2) != 0 {
			t.Fatalf("model-only change should stay on route-A; route-B got %d calls", len(gotB2))
		}
		if len(gotA2) != 2 || gotA2[0].model != "model-one" || gotA2[1].model != "model-two" || !strings.Contains(gotA2[1].body, "MODEL_TWO_FOLLOWUP") {
			t.Fatalf("model-only follow-up unexpected: %+v", gotA2)
		}
	})
}

func TestR16P03WorktreeDirPinPhysicalIdentityEnforcement(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
	}

	setupRepoAndWorktree := func(t *testing.T, branch string) (repoDir, wtDir string) {
		t.Helper()
		base := t.TempDir()
		repoDir = filepath.Join(base, "repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGit(repoDir, "init")
		runGit(repoDir, "checkout", "-b", "main")
		if err := os.WriteFile(filepath.Join(repoDir, "value.txt"), []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(repoDir, "add", "value.txt")
		runGit(repoDir, "commit", "-m", "init")
		wtDir = filepath.Join(base, "wt-"+branch)
		runGit(repoDir, "worktree", "add", "-b", branch, wtDir, "HEAD")
		return repoDir, wtDir
	}

	t.Run("pre-turn-swap-to-other-branch-zero-backend-calls", func(t *testing.T) {
		repoDir, taskWT := setupRepoAndWorktree(t, "task16")
		otherWT := filepath.Join(filepath.Dir(taskWT), "wt-other")
		runGit(repoDir, "worktree", "add", "-b", "other-branch", otherWT, "HEAD")

		pin, err := CaptureWorktreeDirPin(taskWT, repoDir)
		if err != nil {
			t.Fatalf("CaptureWorktreeDirPin: %v", err)
		}
		if pin.Branch != "task16" || pin.DirInfo == nil {
			t.Fatalf("unexpected captured pin: %+v", pin)
		}

		// Swap worktrees using real `git worktree move` BEFORE AI turn starts.
		movedTaskWT := filepath.Join(filepath.Dir(taskWT), "wt-task16-moved")
		runGit(repoDir, "worktree", "move", taskWT, movedTaskWT)
		runGit(repoDir, "worktree", "move", otherWT, taskWT)

		hostEng, err := engine.New(repoDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		var httpCalls atomic.Int32
		editArgs, _ := json.Marshal(map[string]any{
			"path": "value.txt", "old_text": "old", "new_text": "edited", "save": true,
		})
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			httpCalls.Add(1)
			payload, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": 0, "type": "function", "id": "call_ed",
							"function": map[string]any{"name": "editor_edit", "arguments": string(editArgs)},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			return sseResponse(string(payload)), nil
		})}
		mgr.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "oa-wt", BaseURL: "http://example.invalid/v1", Model: "test"},
			Service:    hostEng,
			Broker:     mgr.Broker(),
			HTTPClient: client,
		})

		sess := NewDraftSession(taskWT, "oa-wt", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		sess.BoundWorkdir = taskWT
		sess.BoundRepoRoot = repoDir
		mgr.PutSession(sess)

		turnErr := mgr.SendPromptInWorktreeWait(WithWorktreeDirPin(context.Background(), pin), sess, "oa-wt", "edit value.txt", nil, taskWT)
		if !errors.Is(turnErr, ErrWorktreeUnavailable) || !IsPreBackendRejection(turnErr) {
			t.Fatalf("expected PreBackendRejection(ErrWorktreeUnavailable), got %v (IsPreBackend=%v)", turnErr, IsPreBackendRejection(turnErr))
		}
		if got := httpCalls.Load(); got != 0 {
			t.Fatalf("swapped worktree made %d backend HTTP calls; want 0", got)
		}
		snap, _ := mgr.SessionSnapshot(sess.ID)
		if snap.BoundWorktreeBranch != "" || snap.BoundWorktreeInstanceID != "" {
			t.Fatalf("replacement worktree was stamped onto session: branch=%q inst=%q", snap.BoundWorktreeBranch, snap.BoundWorktreeInstanceID)
		}
		if raw, err := os.ReadFile(filepath.Join(taskWT, "value.txt")); err != nil || string(raw) != "old\n" {
			t.Fatalf("other-branch worktree file was mutated: %q (err=%v)", string(raw), err)
		}
	})

	for _, tc := range []struct {
		name     string
		approval ApprovalPolicy
		withPin  bool
	}{
		{name: "auto-with-pin-copied-dotgit-new-dir", approval: ApprovalAuto, withPin: true},
		{name: "approval-with-pin-copied-dotgit-new-dir", approval: ApprovalReview, withPin: true},
		{name: "approval-default-pin-copied-dotgit-new-dir", approval: ApprovalReview, withPin: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoDir, taskWT := setupRepoAndWorktree(t, "task16")
			pin, err := CaptureWorktreeDirPin(taskWT, repoDir)
			if err != nil {
				t.Fatalf("CaptureWorktreeDirPin: %v", err)
			}

			hostEng, err := engine.New(repoDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer hostEng.Close()
			hostEng.ConfigureLSPs(nil)

			mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
			defer mgr.Close()

			inModel := make(chan struct{})
			releaseModel := make(chan struct{})
			var calls atomic.Int32
			editArgs, _ := json.Marshal(map[string]any{
				"path": "value.txt", "old_text": "old", "new_text": "edited", "save": true,
			})
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(inModel)
					<-releaseModel
					payload, _ := json.Marshal(map[string]any{
						"choices": []map[string]any{{
							"delta": map[string]any{
								"tool_calls": []map[string]any{{
									"index": 0, "type": "function", "id": "call_ed_swap",
									"function": map[string]any{"name": "editor_edit", "arguments": string(editArgs)},
								}},
							},
							"finish_reason": "tool_calls",
						}},
					})
					return sseResponse(string(payload)), nil
				}
				return sseResponse(`{"choices":[{"delta":{"content":"finished"},"finish_reason":"stop"}]}`), nil
			})}
			mgr.RegisterBackend(&OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: "oa-wt", BaseURL: "http://example.invalid/v1", Model: "test"},
				Service:    hostEng,
				Broker:     mgr.Broker(),
				HTTPClient: client,
			})

			sess := NewDraftSession(taskWT, "oa-wt", BackendOpenAICompat, "test", ModeAgent, tc.approval)
			sess.BoundWorkdir = taskWT
			sess.BoundRepoRoot = repoDir
			mgr.PutSession(sess)

			ctx := context.Background()
			if tc.withPin {
				ctx = WithWorktreeDirPin(ctx, pin)
			}
			done := make(chan error, 1)
			go func() {
				done <- mgr.SendPromptInWorktreeWait(ctx, sess, "oa-wt", "edit value.txt", nil, taskWT)
			}()
			<-inModel

			replaceDirKeepingGitPointer := func() string {
				movedDir := filepath.Join(filepath.Dir(taskWT), "wt-moved-orig")
				if err := os.Rename(taskWT, movedDir); err != nil {
					t.Fatalf("os.Rename(%s -> %s): %v", taskWT, movedDir, err)
				}
				if err := os.MkdirAll(taskWT, 0o755); err != nil {
					t.Fatalf("os.MkdirAll(%s): %v", taskWT, err)
				}
				gitPtr, err := os.ReadFile(filepath.Join(movedDir, ".git"))
				if err != nil {
					t.Fatalf("read .git pointer: %v", err)
				}
				if err := os.WriteFile(filepath.Join(taskWT, ".git"), gitPtr, 0o600); err != nil {
					t.Fatalf("write copied .git pointer: %v", err)
				}
				if err := os.WriteFile(filepath.Join(taskWT, "value.txt"), []byte("old\n"), 0o600); err != nil {
					t.Fatalf("write replacement value.txt: %v", err)
				}
				newInfo, err := os.Stat(taskWT)
				if err != nil {
					t.Fatalf("stat replacement dir: %v", err)
				}
				if os.SameFile(pin.DirInfo, newInfo) {
					t.Fatal("expected os.SameFile == false for newly created directory")
				}
				return movedDir
			}

			var movedDir string
			if tc.approval == ApprovalAuto {
				movedDir = replaceDirKeepingGitPointer()
				close(releaseModel)
			} else {
				close(releaseModel)
				var pending *PendingApproval
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					if pending = mgr.PendingApproval(sess.ID); pending != nil {
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
				if pending == nil {
					t.Fatal("expected approval card for editor_edit under ApprovalReview")
				}
				movedDir = replaceDirKeepingGitPointer()
				if !mgr.ResolveApprovalRequest(pending, DecisionAllowOnce) {
					t.Fatal("ResolveApprovalRequest(DecisionAllowOnce) failed")
				}
			}

			select {
			case err := <-done:
				if !errors.Is(err, ErrWorktreeUnavailable) {
					t.Fatalf("expected ErrWorktreeUnavailable after physical dir replacement, got %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("SendPromptInWorktreeWait timed out")
			}

			if raw, err := os.ReadFile(filepath.Join(taskWT, "value.txt")); err != nil || string(raw) != "old\n" {
				t.Fatalf("replacement directory value.txt was written despite os.SameFile==false: %q (err=%v)", string(raw), err)
			}
			if raw, err := os.ReadFile(filepath.Join(movedDir, "value.txt")); err != nil || string(raw) != "old\n" {
				t.Fatalf("original moved directory value.txt changed unexpectedly: %q (err=%v)", string(raw), err)
			}
		})
	}

	t.Run("stable-worktree-with-pin-edits-cleanly", func(t *testing.T) {
		repoDir, taskWT := setupRepoAndWorktree(t, "task16-stable")
		pin, err := CaptureWorktreeDirPin(taskWT, repoDir)
		if err != nil {
			t.Fatalf("CaptureWorktreeDirPin: %v", err)
		}
		hostEng, err := engine.New(repoDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer hostEng.Close()
		hostEng.ConfigureLSPs(nil)

		mgr := NewManager(hostEng, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		var calls atomic.Int32
		editArgs, _ := json.Marshal(map[string]any{
			"path": "value.txt", "old_text": "old", "new_text": "edited", "save": true,
		})
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				payload, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{{
						"delta": map[string]any{
							"tool_calls": []map[string]any{{
								"index": 0, "type": "function", "id": "call_ed_ok",
								"function": map[string]any{"name": "editor_edit", "arguments": string(editArgs)},
							}},
						},
						"finish_reason": "tool_calls",
					}},
				})
				return sseResponse(string(payload)), nil
			}
			return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
		})}
		mgr.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "oa-wt", BaseURL: "http://example.invalid/v1", Model: "test"},
			Service:    hostEng,
			Broker:     mgr.Broker(),
			HTTPClient: client,
		})

		sess := NewDraftSession(taskWT, "oa-wt", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		sess.BoundWorkdir = taskWT
		sess.BoundRepoRoot = repoDir
		mgr.PutSession(sess)

		if err := mgr.SendPromptInWorktreeWait(WithWorktreeDirPin(context.Background(), pin), sess, "oa-wt", "edit value.txt", nil, taskWT); err != nil {
			t.Fatalf("stable SendPromptInWorktreeWait failed: %v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(taskWT, "value.txt")); err != nil || string(raw) != "edited\n" {
			t.Fatalf("stable worktree value.txt = %q (err=%v); want edited", string(raw), err)
		}
	})
}

func TestR16P11OrdinaryAsyncPreBackendCancelRollbackAndRecoveryHook(t *testing.T) {
	t.Run("existing-history-and-blank-draft-cancel-before-backend", func(t *testing.T) {
		for _, withSeed := range []bool{true, false} {
			name := "blank-draft"
			if withSeed {
				name = "existing-history"
			}
			t.Run(name, func(t *testing.T) {
				ws := t.TempDir()
				store := NewSessionStore(t.TempDir())
				mgr := NewManager(nil, store, nil)
				defer mgr.Close()

				var bodiesMu sync.Mutex
				var bodies []string
				var httpCalls atomic.Int32
				client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					b, _ := io.ReadAll(req.Body)
					bodiesMu.Lock()
					bodies = append(bodies, string(b))
					bodiesMu.Unlock()
					httpCalls.Add(1)
					return sseResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
				})}
				mgr.RegisterBackend(&OpenAICompatBackend{
					Preset:     config.AIProviderPreset{ID: "oa-async-stop", BaseURL: "http://example.invalid/v1", Model: "test"},
					Broker:     mgr.Broker(),
					HTTPClient: client,
				})

				sess := NewDraftSession(ws, "oa-async-stop", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
				if withSeed {
					sess.Messages = []Message{{ID: "u-seed", Role: "user", Text: "seed-msg", Done: true, CreatedAt: time.Now().Add(-time.Minute)}}
					if err := store.Save(sess); err != nil {
						t.Fatal(err)
					}
					loaded, err := store.Load(ws, sess.ID)
					if err != nil {
						t.Fatal(err)
					}
					sess = loaded
				}
				mgr.PutSession(sess)

				var hookCount atomic.Int32
				var hookPrompt atomic.Value
				var hookAtts atomic.Value
				var hookErr atomic.Value
				mgr.SetOnAsyncPreBackendCancelHook(func(sessionID, prompt string, attachments []ContextAttachment, err error) {
					if sessionID != sess.ID {
						return
					}
					hookCount.Add(1)
					hookPrompt.Store(prompt)
					hookAtts.Store(attachments)
					hookErr.Store(err)
				})

				hookEntered := make(chan struct{})
				releaseHook := make(chan struct{})
				mgr.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
					close(hookEntered)
					<-releaseHook
					return nil
				})

				att := ContextAttachment{Kind: "file", Label: "secret.go", Path: "secret.go", Content: "SECRET_ATTACH"}
				if err := mgr.SendPrompt(sess, "oa-async-stop", "SECRET_ASYNC_CANCELED", []ContextAttachment{att}, false); err != nil {
					t.Fatalf("SendPrompt: %v", err)
				}
				<-hookEntered
				_ = mgr.CancelAndTakeQueued(sess.ID)
				close(releaseHook)
				<-mgr.SessionExitChan(sess.ID)

				if got := httpCalls.Load(); got != 0 {
					t.Fatalf("canceled async SendPrompt made %d HTTP calls; want 0", got)
				}
				if got := hookCount.Load(); got != 1 {
					t.Fatalf("onAsyncPreBackendCancelHook fired %d times; want 1", got)
				}
				if got, _ := hookPrompt.Load().(string); got != "SECRET_ASYNC_CANCELED" {
					t.Fatalf("hook prompt = %q; want SECRET_ASYNC_CANCELED", got)
				}
				if gotAtts, _ := hookAtts.Load().([]ContextAttachment); len(gotAtts) != 1 || gotAtts[0].Path != "secret.go" {
					t.Fatalf("hook attachments = %+v; want [secret.go]", gotAtts)
				}
				if errVal, _ := hookErr.Load().(error); !errors.Is(errVal, context.Canceled) {
					t.Fatalf("hook err = %v; want context.Canceled", errVal)
				}
				if reconfirm := mgr.PendingReconfirmEntries(sess.ID); len(reconfirm) != 0 {
					t.Fatalf("ordinary async Turn 0 cancel should not pollute PendingReconfirmEntries: %+v", reconfirm)
				}

				memSnap, _ := mgr.SessionSnapshot(sess.ID)
				if withSeed {
					if len(memSnap.Messages) != 1 || memSnap.Messages[0].ID != "u-seed" {
						t.Fatalf("memory did not roll back to seed: %+v", memSnap.Messages)
					}
					disk, err := store.Load(ws, sess.ID)
					if err != nil {
						t.Fatalf("store.Load: %v", err)
					}
					if len(disk.Messages) != 1 || disk.Messages[0].ID != "u-seed" {
						t.Fatalf("disk leaked canceled async prompt: %+v", disk.Messages)
					}
				} else {
					if len(memSnap.Messages) != 0 {
						t.Fatalf("blank draft memory did not roll back: %+v", memSnap.Messages)
					}
					if _, err := store.Load(ws, sess.ID); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("blank draft disk file not removed on pre-backend cancel: err=%v", err)
					}
				}

				// Submit a DIFFERENT prompt: next HTTP request MUST contain 0 occurrences of SECRET_ASYNC_CANCELED.
				mgr.SetBeforeTurnStartHook(nil)
				if err := mgr.SendPrompt(sess, "oa-async-stop", "FRESH_DIFFERENT_PROMPT", nil, false); err != nil {
					t.Fatalf("second SendPrompt: %v", err)
				}
				<-mgr.SessionExitChan(sess.ID)
				bodiesMu.Lock()
				allBodies := append([]string(nil), bodies...)
				bodiesMu.Unlock()
				if len(allBodies) != 1 {
					t.Fatalf("expected 1 HTTP request, got %d", len(allBodies))
				}
				if strings.Contains(allBodies[0], "SECRET_ASYNC_CANCELED") {
					t.Fatalf("next HTTP request leaked canceled prompt: %s", allBodies[0])
				}
				if strings.Count(allBodies[0], "FRESH_DIFFERENT_PROMPT") != 1 {
					t.Fatalf("next HTTP request missing fresh prompt: %s", allBodies[0])
				}
			})
		}
	})

	t.Run("cross-window-pin-and-local-rename-during-pre-backend-pause", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)
		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		var lastBody atomic.Value
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(req.Body)
			lastBody.Store(string(b))
			return sseResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
		})}
		mgrA.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "oa-pin-stop", BaseURL: "http://example.invalid/v1", Model: "test"},
			Broker:     mgrA.Broker(),
			HTTPClient: client,
		})

		seed := NewDraftSession(ws, "oa-pin-stop", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		seed.Messages = []Message{{ID: "u-seed", Role: "user", Text: "seed", Done: true, CreatedAt: time.Now().Add(-time.Minute)}}
		if err := storeA.Save(seed); err != nil {
			t.Fatal(err)
		}
		loaded, err := storeA.Load(ws, seed.ID)
		if err != nil {
			t.Fatal(err)
		}
		mgrA.PutSession(loaded)

		hookEntered := make(chan struct{})
		releaseHook := make(chan struct{})
		mgrA.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			close(hookEntered)
			<-releaseHook
			return nil
		})

		if err := mgrA.SendPrompt(loaded, "oa-pin-stop", "CANCELED_UNDER_PIN", nil, false); err != nil {
			t.Fatalf("SendPrompt: %v", err)
		}
		<-hookEntered

		// Window B pins while Window A is paused before backend entry!
		if pinned, err := mgrB.TogglePinSession(ws, loaded.ID); err != nil || !pinned {
			t.Fatalf("mgrB.TogglePinSession = (%v, %v); want (true, nil)", pinned, err)
		}
		_ = mgrA.CancelAndTakeQueued(loaded.ID)
		close(releaseHook)
		<-mgrA.SessionExitChan(loaded.ID)

		diskAfterCancel, err := storeB.Load(ws, loaded.ID)
		if err != nil {
			t.Fatalf("storeB.Load after cancel: %v", err)
		}
		if !diskAfterCancel.Pinned || len(diskAfterCancel.Messages) != 1 || diskAfterCancel.Messages[0].ID != "u-seed" {
			t.Fatalf("disk after cancel unexpected: pinned=%v msgs=%d", diskAfterCancel.Pinned, len(diskAfterCancel.Messages))
		}

		// Window A must immediately be able to send a new prompt cleanly without version conflict!
		mgrA.SetBeforeTurnStartHook(nil)
		if err := mgrA.SendPrompt(loaded, "oa-pin-stop", "AFTER_PIN_OK", nil, false); err != nil {
			t.Fatalf("next SendPrompt after cross-window pin + rollback failed: %v", err)
		}
		<-mgrA.SessionExitChan(loaded.ID)
		if body, _ := lastBody.Load().(string); strings.Contains(body, "CANCELED_UNDER_PIN") || !strings.Contains(body, "AFTER_PIN_OK") {
			t.Fatalf("unexpected next HTTP body: %s", body)
		}
		diskFinal, err := storeB.Load(ws, loaded.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !diskFinal.Pinned || len(diskFinal.Messages) != 3 || !diskFinal.Messages[2].Done {
			t.Fatalf("disk final state lost pin or reply: pinned=%v msgs=%d", diskFinal.Pinned, len(diskFinal.Messages))
		}
	})

	t.Run("immediate-stop-under-gomaxprocs1-without-hooks", func(t *testing.T) {
		prev := runtime.GOMAXPROCS(1)
		defer runtime.GOMAXPROCS(prev)

		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		var httpCalls atomic.Int32
		var nextBody atomic.Value
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(req.Body)
			httpCalls.Add(1)
			nextBody.Store(string(b))
			return sseResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
		})}
		mgr.RegisterBackend(&OpenAICompatBackend{
			Preset:     config.AIProviderPreset{ID: "oa-imm", BaseURL: "http://example.invalid/v1", Model: "test"},
			Broker:     mgr.Broker(),
			HTTPClient: client,
		})

		sess := NewDraftSession(ws, "oa-imm", BackendOpenAICompat, "test", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		var hookCount atomic.Int32
		mgr.SetOnAsyncPreBackendCancelHook(func(sessionID, prompt string, attachments []ContextAttachment, err error) {
			if sessionID == sess.ID && prompt == "IMMEDIATE_STOP_SECRET" {
				hookCount.Add(1)
			}
		})

		if err := mgr.SendPrompt(sess, "oa-imm", "IMMEDIATE_STOP_SECRET", []ContextAttachment{{Kind: "file", Path: "x.go"}}, false); err != nil {
			t.Fatalf("SendPrompt: %v", err)
		}
		_ = mgr.CancelAndTakeQueued(sess.ID)
		<-mgr.SessionExitChan(sess.ID)

		if got := httpCalls.Load(); got != 0 {
			t.Fatalf("immediate stop made %d HTTP calls; want 0", got)
		}
		if got := hookCount.Load(); got != 1 {
			t.Fatalf("onAsyncPreBackendCancelHook fired %d times; want 1", got)
		}
		if _, err := store.Load(ws, sess.ID); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("immediate stop left draft file on disk: err=%v", err)
		}

		if err := mgr.SendPrompt(sess, "oa-imm", "CLEAN_NEXT_PROMPT", nil, false); err != nil {
			t.Fatalf("second SendPrompt: %v", err)
		}
		<-mgr.SessionExitChan(sess.ID)
		if body, _ := nextBody.Load().(string); strings.Contains(body, "IMMEDIATE_STOP_SECRET") || !strings.Contains(body, "CLEAN_NEXT_PROMPT") {
			t.Fatalf("next HTTP body leaked immediate-stopped prompt: %s", body)
		}
	})

	t.Run("post-backend-cancel-and-managed-wait-do-not-fire-async-hook", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		var hookCount atomic.Int32
		mgr.SetOnAsyncPreBackendCancelHook(func(sessionID, prompt string, attachments []ContextAttachment, err error) {
			hookCount.Add(1)
		})

		inBackend := make(chan struct{})
		backend := &r14ScriptedBackend{
			id: "fake",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				emit(Event{Kind: EventTextDelta, Text: "already-started"})
				close(inBackend)
				<-ctx.Done()
				return ctx.Err()
			},
		}
		mgr.RegisterBackend(backend)

		// 1. Ordinary async cancel AFTER backend entry -> preserves history, hookCount == 0.
		s1 := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		mgr.PutSession(s1)
		if err := mgr.SendPrompt(s1, "fake", "post-backend prompt", nil, false); err != nil {
			t.Fatal(err)
		}
		<-inBackend
		_ = mgr.CancelAndTakeQueued(s1.ID)
		<-mgr.SessionExitChan(s1.ID)
		if hookCount.Load() != 0 {
			t.Fatalf("post-backend cancel should not fire async pre-backend hook; got %d", hookCount.Load())
		}
		disk1, err := store.Load(ws, s1.ID)
		if err != nil || len(disk1.Messages) != 2 || disk1.Messages[1].PlainText() != "already-started" {
			t.Fatalf("post-backend cancel lost partial reply: err=%v msgs=%+v", err, disk1)
		}

		// 2. Managed SendPromptWait cancel BEFORE backend entry -> rolls back, hookCount STILL 0!
		hookEntered := make(chan struct{})
		releaseHook := make(chan struct{})
		mgr.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			close(hookEntered)
			<-releaseHook
			return nil
		})
		s2 := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
		mgr.PutSession(s2)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptWait(ctx, s2, "fake", "managed pre-backend", nil)
		}()
		<-hookEntered
		cancel()
		close(releaseHook)
		if err := <-done; !errors.Is(err, context.Canceled) || !IsPreBackendRejection(err) {
			t.Fatalf("SendPromptWait cancel = %v", err)
		}
		if hookCount.Load() != 0 {
			t.Fatalf("managed SendPromptWait pre-backend cancel must not fire async hook; got %d", hookCount.Load())
		}
	})
}

func TestR16P12LocalMidStreamSettingsChangeWithCrossWindowPinMergesReply(t *testing.T) {
	cases := []struct {
		name               string
		singleSegment      bool
		foreignPinFirst    bool
		applyLocalSettings func(t *testing.T, ws, alphaName string, mgrA *Manager, sess *Session)
		verifyDisk         func(t *testing.T, alphaName string, disk *Session)
	}{
		{
			name: "steer-local-backend-switch-preserves-reply-and-clears-cli-id",
			applyLocalSettings: func(t *testing.T, ws, alphaName string, mgrA *Manager, sess *Session) {
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) {
					s.BackendID = "route-B"
					s.BackendKind = BackendOpenAICompat
					s.Model = "model-two"
					s.CLISessionID = ""
				}); err != nil {
					t.Fatalf("switch backend: %v", err)
				}
			},
			verifyDisk: func(t *testing.T, alphaName string, disk *Session) {
				if disk.BackendID != "route-B" || disk.Model != "model-two" || disk.CLISessionID != "" {
					t.Fatalf("disk backend settings mismatch: backend=%q model=%q cli=%q", disk.BackendID, disk.Model, disk.CLISessionID)
				}
			},
		},
		{
			name:          "single-segment-local-backend-switch",
			singleSegment: true,
			applyLocalSettings: func(t *testing.T, ws, alphaName string, mgrA *Manager, sess *Session) {
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) {
					s.BackendID = "route-B"
					s.BackendKind = BackendOpenAICompat
					s.Model = "model-two"
					s.CLISessionID = ""
				}); err != nil {
					t.Fatalf("switch backend: %v", err)
				}
			},
			verifyDisk: func(t *testing.T, alphaName string, disk *Session) {
				if disk.BackendID != "route-B" || disk.Model != "model-two" || disk.CLISessionID != "" {
					t.Fatalf("disk backend settings mismatch: backend=%q model=%q cli=%q", disk.BackendID, disk.Model, disk.CLISessionID)
				}
			},
		},
		{
			name: "steer-local-mode-ask",
			applyLocalSettings: func(t *testing.T, ws, alphaName string, mgrA *Manager, sess *Session) {
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) { s.Mode = ModeAsk }); err != nil {
					t.Fatalf("set ModeAsk: %v", err)
				}
			},
			verifyDisk: func(t *testing.T, alphaName string, disk *Session) {
				if disk.Mode != ModeAsk {
					t.Fatalf("disk.Mode = %q; want ModeAsk", disk.Mode)
				}
			},
		},
		{
			name: "steer-local-approval-review",
			applyLocalSettings: func(t *testing.T, ws, alphaName string, mgrA *Manager, sess *Session) {
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) { s.Approval = ApprovalReview }); err != nil {
					t.Fatalf("set ApprovalReview: %v", err)
				}
			},
			verifyDisk: func(t *testing.T, alphaName string, disk *Session) {
				if disk.Approval != ApprovalReview {
					t.Fatalf("disk.Approval = %q; want ApprovalReview", disk.Approval)
				}
			},
		},
		{
			name: "steer-local-follow-active-file",
			applyLocalSettings: func(t *testing.T, ws, alphaName string, mgrA *Manager, sess *Session) {
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) { s.FollowActiveFile = true }); err != nil {
					t.Fatalf("set FollowActiveFile: %v", err)
				}
			},
			verifyDisk: func(t *testing.T, alphaName string, disk *Session) {
				if !disk.FollowActiveFile {
					t.Fatal("disk.FollowActiveFile = false; want true")
				}
			},
		},
		{
			name: "steer-local-scope-root",
			applyLocalSettings: func(t *testing.T, ws, alphaName string, mgrA *Manager, sess *Session) {
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) { s.ScopeRoot = alphaName }); err != nil {
					t.Fatalf("set ScopeRoot: %v", err)
				}
			},
			verifyDisk: func(t *testing.T, alphaName string, disk *Session) {
				if disk.ScopeRoot != alphaName {
					t.Fatalf("disk.ScopeRoot = %q; want %q", disk.ScopeRoot, alphaName)
				}
			},
		},
		{
			name: "help-note-then-local-mode-ask",
			applyLocalSettings: func(t *testing.T, ws, alphaName string, mgrA *Manager, sess *Session) {
				mgrA.AppendLocalNote(sess.ID, "/help", "Help docs")
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) { s.Mode = ModeAsk }); err != nil {
					t.Fatalf("set ModeAsk after /help: %v", err)
				}
			},
			verifyDisk: func(t *testing.T, alphaName string, disk *Session) {
				if disk.Mode != ModeAsk {
					t.Fatalf("disk.Mode = %q; want ModeAsk", disk.Mode)
				}
				foundHelp := false
				for _, m := range disk.Messages {
					if m.Role == "user" && m.Text == "/help" {
						foundHelp = true
						break
					}
				}
				if !foundHelp {
					t.Fatalf("/help local note missing from disk messages: %+v", disk.Messages)
				}
			},
		},
		{
			name: "two-local-saves-backend-then-mode-and-rename",
			applyLocalSettings: func(t *testing.T, ws, alphaName string, mgrA *Manager, sess *Session) {
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) {
					s.BackendID = "route-B"
					s.BackendKind = BackendOpenAICompat
					s.Model = "model-two"
					s.CLISessionID = ""
				}); err != nil {
					t.Fatalf("first save (backend): %v", err)
				}
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) {
					s.Mode = ModeAsk
					s.Title = "Two Local Saves"
				}); err != nil {
					t.Fatalf("second save (mode+title): %v", err)
				}
			},
			verifyDisk: func(t *testing.T, alphaName string, disk *Session) {
				if disk.BackendID != "route-B" || disk.Mode != ModeAsk || disk.Title != "Two Local Saves" {
					t.Fatalf("two local saves mismatch: backend=%q mode=%q title=%q", disk.BackendID, disk.Mode, disk.Title)
				}
			},
		},
		{
			name:            "foreign-pin-first-then-local-mode-ask",
			singleSegment:   true,
			foreignPinFirst: true,
			applyLocalSettings: func(t *testing.T, ws, alphaName string, mgrA *Manager, sess *Session) {
				if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) { s.Mode = ModeAsk }); err != nil {
					t.Fatalf("local ModeAsk after foreign pin: %v", err)
				}
			},
			verifyDisk: func(t *testing.T, alphaName string, disk *Session) {
				if disk.Mode != ModeAsk {
					t.Fatalf("disk.Mode = %q; want ModeAsk", disk.Mode)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alphaDir := t.TempDir()
			betaDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(alphaDir, "note.txt"), []byte("hello\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			eng, err := engine.New(alphaDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)
			if _, _, err := eng.AddWorkspaceRoot(betaDir); err != nil {
				t.Fatal(err)
			}
			alphaName := eng.WorkspaceRoots()[0].Name

			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(eng, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			pause := make(chan struct{})
			release := make(chan struct{})
			backendA := &r14ScriptedBackend{
				id: "route-A",
				fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
					emit(Event{Kind: EventSessionInit, CLISessionID: "cli-A-legacy"})
					if tc.singleSegment {
						emit(Event{Kind: EventTextDelta, Text: "part1-"})
						close(pause)
						select {
						case <-release:
						case <-ctx.Done():
							return ctx.Err()
						}
						emit(Event{Kind: EventTextDelta, Text: "reply-1"})
						emit(Event{Kind: EventDone})
						return nil
					}
					emit(Event{Kind: EventTextDelta, Text: "reply-1"})
					emit(Event{
						Kind:        EventUserInjected,
						Text:        "steer follow-up",
						Attachments: []ContextAttachment{{Kind: "file", Label: "note.txt", Path: "note.txt"}},
					})
					close(pause)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					emit(Event{Kind: EventTextDelta, Text: "reply-2"})
					emit(Event{Kind: EventDone})
					return nil
				},
			}
			mgrA.RegisterBackend(backendA)
			mgrA.RegisterBackend(&r14ScriptedBackend{id: "route-B"})

			sess := NewDraftSession(alphaDir, "route-A", BackendOpenAICompat, "model-one", ModeAgent, ApprovalAuto)
			sess.CLISessionID = "cli-A-legacy"
			mgrA.PutSession(sess)

			if err := mgrA.SendPrompt(sess, "route-A", "main task", nil, false); err != nil {
				t.Fatalf("SendPrompt: %v", err)
			}
			<-pause

			if tc.foreignPinFirst {
				if pinned, err := mgrB.TogglePinSession(alphaDir, sess.ID); err != nil || !pinned {
					t.Fatalf("mgrB.TogglePinSession (first) = (%v, %v)", pinned, err)
				}
				tc.applyLocalSettings(t, alphaDir, alphaName, mgrA, sess)
			} else {
				tc.applyLocalSettings(t, alphaDir, alphaName, mgrA, sess)
				if pinned, err := mgrB.TogglePinSession(alphaDir, sess.ID); err != nil || !pinned {
					t.Fatalf("mgrB.TogglePinSession = (%v, %v)", pinned, err)
				}
			}

			close(release)
			<-mgrA.SessionExitChan(sess.ID)

			if lastErr := mgrA.LastSaveError(sess.ID); lastErr != "" {
				t.Fatalf("unexpected LastSaveError = %q", lastErr)
			}
			disk, err := NewSessionStore(baseDir).Load(alphaDir, sess.ID)
			if err != nil {
				t.Fatalf("fresh Store.Load: %v", err)
			}
			if !disk.Pinned {
				t.Fatal("disk lost Window B's Pinned=true")
			}
			tc.verifyDisk(t, alphaName, disk)

			wantReply := "reply-2"
			targetIdx := 3
			if tc.singleSegment {
				wantReply = "part1-reply-1"
				targetIdx = 1
			}
			if len(disk.Messages) <= targetIdx || !disk.Messages[targetIdx].Done || disk.Messages[targetIdx].PlainText() != wantReply {
				t.Fatalf("disk lost final assistant reply at idx %d: len=%d msg=%+v", targetIdx, len(disk.Messages), disk.Messages)
			}
		})
	}

	t.Run("external-independent-policy-change-and-external-revert-still-conflict", func(t *testing.T) {
		for _, sub := range []string{"external-ask-even-after-local-rename", "external-revert-of-local-ask"} {
			t.Run(sub, func(t *testing.T) {
				ws := t.TempDir()
				baseDir := t.TempDir()
				storeA := NewSessionStore(baseDir)
				storeB := NewSessionStore(baseDir)
				mgrA := NewManager(nil, storeA, nil)
				defer mgrA.Close()
				mgrB := NewManager(nil, storeB, nil)
				defer mgrB.Close()

				pause := make(chan struct{})
				release := make(chan struct{})
				mgrA.RegisterBackend(&r14ScriptedBackend{
					id: "fake",
					fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
						emit(Event{Kind: EventTextDelta, Text: "part1-"})
						close(pause)
						select {
						case <-release:
						case <-ctx.Done():
							return ctx.Err()
						}
						emit(Event{Kind: EventTextDelta, Text: "part2"})
						emit(Event{Kind: EventDone})
						return nil
					},
				})

				sess := NewDraftSession(ws, "fake", BackendOpenAICompat, "m", ModeAgent, ApprovalAuto)
				mgrA.PutSession(sess)

				done := make(chan error, 1)
				go func() {
					done <- mgrA.SendPromptWait(context.Background(), sess, "fake", "conflict control", nil)
				}()
				<-pause

				if sub == "external-ask-even-after-local-rename" {
					// Window B independently tightens to ModeAsk + ForceReadOnly;
					// Window A subsequently renames Title (hits mergeMetadataSave).
					// Final reply save MUST STILL fail closed with ErrSessionVersionConflict!
					if mgrB.GetRuntime(ws, sess.ID) == nil {
						t.Fatal("mgrB.GetRuntime nil")
					}
					if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) {
						s.ForceReadOnly = true
						s.Mode = ModeAsk
						s.Approval = ApprovalReadOnly
					}); err != nil {
						t.Fatalf("mgrB tighten: %v", err)
					}
					if err := mgrA.RenameSession(ws, sess.ID, "Local Rename"); err != nil {
						t.Fatalf("mgrA.RenameSession: %v", err)
					}
				} else {
					// Window A locally sets ModeAsk, then Window B independently
					// reverts Mode back to ModeAgent (matching turnBaseline!).
					// Final reply save MUST STILL fail closed with ErrSessionVersionConflict!
					if err := mgrA.UpdateSessionErr(sess.ID, func(s *Session) { s.Mode = ModeAsk }); err != nil {
						t.Fatalf("mgrA ModeAsk: %v", err)
					}
					reloadedB, err := storeB.Load(ws, sess.ID)
					if err != nil {
						t.Fatal(err)
					}
					mgrB.PutSession(reloadedB)
					if err := mgrB.UpdateSessionErr(sess.ID, func(s *Session) { s.Mode = ModeAgent }); err != nil {
						t.Fatalf("mgrB revert ModeAgent: %v", err)
					}
				}

				close(release)
				if err := <-done; !errors.Is(err, ErrSessionVersionConflict) {
					t.Fatalf("%s: expected ErrSessionVersionConflict, got %v", sub, err)
				}
			})
		}
	})
}

func TestR17BlankDraftRollbackPreservesCrossWindowPolicy(t *testing.T) {
	cases := []string{
		"stable-control",
		"draft-force",
		"draft-dontAsk",
		"draft-ask",
		"draft-review",
		"draft-pin",
		"draft-force-cancel",
	}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			valFile := filepath.Join(ws, "value.txt")
			if err := os.WriteFile(valFile, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			eng, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(eng, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			var httpCalls atomic.Int32
			be := &OpenAICompatBackend{
				Preset:  config.AIProviderPreset{ID: "draft17", BaseURL: "http://example.invalid", Model: "model"},
				Service: eng,
				Broker:  mgrA.Broker(),
				HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if httpCalls.Add(1) == 1 {
						if tc == "draft-review" {
							return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"ren1","function":{"name":"workspace_rename_path","arguments":"{\"old_path\":\"value.txt\",\"new_path\":\"renamed.txt\"}"}}]},"finish_reason":"tool_calls"}]}`), nil
						}
						return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"edit1","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"changed\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`), nil
					}
					return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
				})},
			}
			mgrA.RegisterBackend(be)

			sess := NewDraftSession(ws, be.ID(), be.Kind(), "model", ModeAgent, ApprovalAuto)
			sid := sess.ID
			mgrA.PutSession(sess)

			entered := make(chan struct{})
			release := make(chan struct{})
			var turnStartCalls atomic.Int32
			mgrA.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
				if turnStartCalls.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-time.After(8 * time.Second):
						return context.Canceled
					}
				}
				return nil
			})

			if err := mgrA.SendPrompt(sess, be.ID(), "original", nil, false); err != nil {
				t.Fatalf("SendPrompt turn 0: %v", err)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for turn 0 admission hook")
			}
			exit0 := mgrA.SessionExitChan(sid)

			if tc != "stable-control" {
				loadedB, err := storeB.Load(ws, sid)
				if err != nil {
					close(release)
					t.Fatalf("storeB.Load: %v", err)
				}
				mgrB.PutSession(loadedB)
				switch tc {
				case "draft-pin":
					if _, err := mgrB.TogglePinSession(ws, sid); err != nil {
						close(release)
						t.Fatalf("TogglePinSession: %v", err)
					}
				default:
					if err := mgrB.UpdateSessionErr(sid, func(x *Session) {
						switch tc {
						case "draft-force", "draft-force-cancel":
							x.ForceReadOnly = true
						case "draft-dontAsk":
							x.Approval = ApprovalReadOnly
						case "draft-ask":
							x.Mode = ModeAsk
						case "draft-review":
							x.Approval = ApprovalReview
						}
					}); err != nil {
						close(release)
						t.Fatalf("mgrB.UpdateSessionErr: %v", err)
					}
				}
			}

			var committedBefore *Session
			if tc != "stable-control" {
				var loadErr error
				committedBefore, loadErr = storeB.Load(ws, sid)
				if loadErr != nil {
					close(release)
					t.Fatalf("storeB.Load after update: %v", loadErr)
				}
			}

			if tc == "draft-force-cancel" || tc == "draft-pin" {
				mgrA.Cancel(sid)
			}
			close(release)
			<-exit0

			if tc == "stable-control" {
				got, _ := os.ReadFile(valFile)
				if string(got) != "changed\n" {
					t.Fatalf("stable-control expected file edit, got %q", got)
				}
				return
			}
			if httpCalls.Load() != 0 {
				t.Fatalf("%s: expected 0 HTTP calls on rejected/canceled turn 0, got %d", tc, httpCalls.Load())
			}

			memSnap, ok := mgrA.SessionSnapshot(sid)
			if !ok {
				t.Fatal("session missing from mgrA after draft rollback")
			}
			liveA, okA := mgrA.LatestEffectivePolicy(sid)
			if !okA {
				t.Fatal("LatestEffectivePolicy(A) returned !ok")
			}
			liveB, okB := mgrB.LatestEffectivePolicy(sid)
			if !okB {
				t.Fatal("LatestEffectivePolicy(B) returned !ok")
			}

			if tc == "draft-pin" {
				if !memSnap.Pinned {
					t.Fatal("draft-pin: Pinned=true was lost on 0-message draft rollback")
				}
				return
			}
			if memSnap.Mode != committedBefore.Mode || memSnap.Approval != committedBefore.Approval || memSnap.ForceReadOnly != committedBefore.ForceReadOnly {
				t.Fatalf("%s: mem policy = (%s/%s/force=%v), want (%s/%s/force=%v)",
					tc, memSnap.Mode, memSnap.Approval, memSnap.ForceReadOnly,
					committedBefore.Mode, committedBefore.Approval, committedBefore.ForceReadOnly)
			}
			if liveA.Mode != committedBefore.Mode || liveA.Approval != committedBefore.Approval || liveA.ForceReadOnly != committedBefore.ForceReadOnly || liveA.Deleted {
				t.Fatalf("%s: liveA policy = (%s/%s/force=%v/deleted=%v), want (%s/%s/force=%v/deleted=false)",
					tc, liveA.Mode, liveA.Approval, liveA.ForceReadOnly, liveA.Deleted,
					committedBefore.Mode, committedBefore.Approval, committedBefore.ForceReadOnly)
			}
			if liveB.Mode != committedBefore.Mode || liveB.Approval != committedBefore.Approval || liveB.ForceReadOnly != committedBefore.ForceReadOnly || liveB.Deleted {
				t.Fatalf("%s: liveB policy = (%s/%s/force=%v/deleted=%v), want (%s/%s/force=%v/deleted=false)",
					tc, liveB.Mode, liveB.Approval, liveB.ForceReadOnly, liveB.Deleted,
					committedBefore.Mode, committedBefore.Approval, committedBefore.ForceReadOnly)
			}

			// If draft-review, deny the interactive approval card that must appear.
			var sawApproval atomic.Bool
			if tc == "draft-review" {
				go func() {
					deadline := time.Now().Add(5 * time.Second)
					for time.Now().Before(deadline) {
						if p := mgrA.Broker().Pending(sid); p != nil {
							sawApproval.Store(true)
							mgrA.Broker().Resolve(sid, DecisionDeny)
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}

			// Send a 2nd turn on the rolled-back draft session; read-only policies MUST block writes!
			if err := mgrA.SendPrompt(sess, be.ID(), "second edit", nil, false); err != nil {
				t.Fatalf("%s: second SendPrompt failed: %v", tc, err)
			}
			<-mgrA.SessionExitChan(sid)

			gotFile, _ := os.ReadFile(valFile)
			if string(gotFile) != "old\n" {
				t.Fatalf("%s: file mutated after policy revocation: got %q, want \"old\\n\"", tc, gotFile)
			}
			if tc == "draft-review" && !sawApproval.Load() {
				t.Fatal("draft-review: expected interactive approval prompt on second turn")
			}
			finalDisk, err := storeB.Load(ws, sid)
			if err != nil {
				t.Fatalf("%s: storeB.Load after second turn: %v", tc, err)
			}
			if finalDisk.Mode != committedBefore.Mode || finalDisk.Approval != committedBefore.Approval || finalDisk.ForceReadOnly != committedBefore.ForceReadOnly {
				t.Fatalf("%s: final disk policy = (%s/%s/force=%v), want (%s/%s/force=%v)",
					tc, finalDisk.Mode, finalDisk.Approval, finalDisk.ForceReadOnly,
					committedBefore.Mode, committedBefore.Approval, committedBefore.ForceReadOnly)
			}
		})
	}
}

func TestR17QueueWhileBackendMissingNeverRoutesToReinstalledEndpoint(t *testing.T) {
	for _, mode := range []string{"async", "wait", "delivery"} {
		t.Run("queue-missing-then-reinstall-"+mode, func(t *testing.T) {
			ws := t.TempDir()
			mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
			defer mgr.Close()

			started := make(chan struct{})
			release := make(chan struct{})
			var callsA atomic.Int32
			mgr.RegisterBackend(&r14ScriptedBackend{
				id: "orig",
				fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
					if callsA.Add(1) == 1 {
						close(started)
						<-release
						if req.DrainSteer != nil {
							_ = req.DrainSteer()
						}
					}
					emit(Event{Kind: EventTextDelta, Text: "ok"})
					emit(Event{Kind: EventDone})
					return nil
				},
			})

			sess := NewDraftSession(ws, "orig", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
			sess.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			mgr.PutSession(sess)

			done := make(chan error, 1)
			go func() {
				switch mode {
				case "async":
					done <- mgr.SendPrompt(sess, "orig", "turn 1", nil, false)
				case "wait":
					done <- mgr.SendPromptWait(context.Background(), sess, "orig", "turn 1", nil)
				case "delivery":
					done <- mgr.SendDeliveryWaitIfIdle(context.Background(), sess, "orig", "turn 1", "del-r17")
				}
			}()
			<-started

			// Switch session to an unregistered backend ID (m.Backend("absent") == nil).
			if err := mgr.UpdateSessionErr(sess.ID, func(s *Session) {
				s.BackendID = "absent"
				s.Model = "m-absent"
			}); err != nil {
				t.Fatalf("UpdateSessionErr absent: %v", err)
			}
			if mgr.Backend("absent") != nil {
				t.Fatal("expected absent backend to be nil")
			}

			att := ContextAttachment{Kind: "file", Label: "secret.txt", Path: "secret.txt", Content: "top-secret"}
			if !mgr.QueueFollowUp(sess.ID, "secret prompt for missing endpoint", att) {
				t.Fatal("QueueFollowUp failed")
			}

			// Reinstall a brand-new endpoint under the same ID "absent".
			var callsLate atomic.Int32
			mgr.RegisterBackend(&r14ScriptedBackend{
				id: "absent",
				fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
					callsLate.Add(1)
					emit(Event{Kind: EventTextDelta, Text: "hijacked"})
					emit(Event{Kind: EventDone})
					return nil
				},
			})

			close(release)
			if err := <-done; err != nil {
				t.Fatalf("turn failed: %v", err)
			}
			<-mgr.SessionExitChan(sess.ID)
			mgr.turnWG.Wait()

			if callsLate.Load() != 0 {
				t.Fatalf("%s: newly installed endpoint hijacked prompt queued while backend was missing (calls=%d)", mode, callsLate.Load())
			}
			pending := mgr.PendingReconfirmEntries(sess.ID)
			if len(pending) != 1 || pending[0].Text != "secret prompt for missing endpoint" ||
				len(pending[0].Attachments) != 1 || pending[0].Attachments[0].Content != "top-secret" {
				t.Fatalf("%s: PendingReconfirmEntries = %+v, want 1 preserved entry with attachment", mode, pending)
			}
		})
	}

	t.Run("expected-backend-inst-and-model-context-guards", func(t *testing.T) {
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		var oldCalls, newCalls atomic.Int32
		oldInst := &r14ScriptedBackend{
			id: "reusable",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				oldCalls.Add(1)
				emit(Event{Kind: EventTextDelta, Text: "old"})
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		newInst := &r14ScriptedBackend{
			id: "reusable",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				newCalls.Add(1)
				emit(Event{Kind: EventTextDelta, Text: "new"})
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		mgr.RegisterBackend(oldInst)

		sess := NewDraftSession(ws, "reusable", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		// Replace backend with newInst; expected oldInst and expected nil MUST both fail closed.
		mgr.RegisterBackend(newInst)

		errOld := mgr.SendPromptWait(WithExpectedBackendInst(context.Background(), oldInst), sess, "reusable", "for old", nil)
		if !errors.Is(errOld, ErrSessionPolicyDrift) || !IsPreBackendRejection(errOld) {
			t.Fatalf("SendPromptWait with stale expectedInst = %v; want WrapPreBackendRejection(ErrSessionPolicyDrift)", errOld)
		}
		errNil := mgr.SendPromptWait(WithExpectedBackendInst(context.Background(), nil), sess, "reusable", "for missing", nil)
		if !errors.Is(errNil, ErrSessionPolicyDrift) || !IsPreBackendRejection(errNil) {
			t.Fatalf("SendPromptWait with nil expectedInst = %v; want WrapPreBackendRejection(ErrSessionPolicyDrift)", errNil)
		}
		errForBackend := mgr.SendPromptForBackend(sess, "reusable", oldInst, "async for old", nil, false)
		if !errors.Is(errForBackend, ErrSessionPolicyDrift) || !IsPreBackendRejection(errForBackend) {
			t.Fatalf("SendPromptForBackend with stale expectedInst = %v; want WrapPreBackendRejection(ErrSessionPolicyDrift)", errForBackend)
		}
		errModel := mgr.SendPromptWait(WithExpectedModel(WithExpectedBackendInst(context.Background(), newInst), "m-other"), sess, "reusable", "wrong model", nil)
		if !errors.Is(errModel, ErrSessionPolicyDrift) || !IsPreBackendRejection(errModel) {
			t.Fatalf("SendPromptWait with drifted expectedModel = %v; want WrapPreBackendRejection(ErrSessionPolicyDrift)", errModel)
		}
		if oldCalls.Load() != 0 || newCalls.Load() != 0 {
			t.Fatalf("unexpected backend calls after rejected admissions: old=%d new=%d", oldCalls.Load(), newCalls.Load())
		}

		// Matching expectedInst + expectedModel control succeeds cleanly.
		ctxOK := WithExpectedModel(WithExpectedBackendInst(context.Background(), newInst), "m1")
		if err := mgr.SendPromptWait(ctxOK, sess, "reusable", "valid for new", nil); err != nil {
			t.Fatalf("matching expectedInst+model control failed: %v", err)
		}
		if newCalls.Load() != 1 {
			t.Fatalf("expected 1 call on newInst, got %d", newCalls.Load())
		}
	})
}

func TestR17AsyncFollowUpHandoffHasNoIdleGap(t *testing.T) {
	cases := []string{
		"control",
		"refresh",
		"stop",
		"third",
		"other-backend",
		"same-model",
		"replace-instance",
		"foreign-no-reload",
	}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			enteredTurn0 := make(chan struct{})
			releaseTurn0 := make(chan struct{})
			handoffPaused := make(chan struct{})
			handoffResume := make(chan struct{})
			var pausedOnce atomic.Bool
			var sawIdleDuringHook atomic.Bool
			var totalCalls, bCalls, cCalls atomic.Int32
			var mu sync.Mutex
			var seenPrompts []string

			register := func(id string, counter *atomic.Int32) {
				mgrA.RegisterBackend(&r14ScriptedBackend{
					id: id,
					fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
						n := totalCalls.Add(1)
						if counter != nil {
							counter.Add(1)
						}
						mu.Lock()
						seenPrompts = append(seenPrompts, id+"/"+req.Model+":"+req.Prompt)
						mu.Unlock()
						if n == 1 {
							close(enteredTurn0)
							select {
							case <-releaseTurn0:
							case <-ctx.Done():
								return ctx.Err()
							}
						}
						emit(Event{Kind: EventTextDelta, Text: "reply-" + id})
						emit(Event{Kind: EventDone})
						return nil
					},
				})
			}
			register("A", nil)
			register("B", &bCalls)
			register("C", &cCalls)

			sess := NewDraftSession(ws, "A", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
			sid := sess.ID
			mgrA.PutSession(sess)

			mgrA.SetBeforeDequeueHook(func(sessionID string) error {
				if !mgrA.IsRunning(sessionID) || !mgrA.AnyRunning() {
					sawIdleDuringHook.Store(true)
				}
				if pausedOnce.CompareAndSwap(false, true) {
					close(handoffPaused)
					select {
					case <-handoffResume:
					case <-time.After(8 * time.Second):
						return context.Canceled
					}
				}
				return nil
			})

			if err := mgrA.SendPrompt(sess, "A", "initial", nil, false); err != nil {
				t.Fatalf("SendPrompt initial: %v", err)
			}
			<-enteredTurn0
			firstExit := mgrA.SessionExitChan(sid)

			if err := mgrA.UpdateSessionErr(sid, func(x *Session) {
				x.BackendID = "B"
				x.Model = "m2"
			}); err != nil {
				t.Fatalf("switch to B: %v", err)
			}
			att := ContextAttachment{Kind: "file", Label: "b.txt", Path: "b.txt", Content: "B17-attachment"}
			if !mgrA.QueueFollowUp(sid, "only-for-B17", att) {
				t.Fatal("QueueFollowUp failed")
			}

			close(releaseTurn0)
			select {
			case <-handoffPaused:
			case <-time.After(5 * time.Second):
				t.Fatal("beforeDequeueHook did not fire during async handoff")
			}

			// Core P1-1 invariant: NO idle gap and SessionExitChan MUST stay open!
			if !mgrA.AnyRunning() || !mgrA.IsRunning(sid) {
				t.Fatalf("%s: idle gap observed during async follow-up handoff (AnyRunning=%v IsRunning=%v)", tc, mgrA.AnyRunning(), mgrA.IsRunning(sid))
			}
			select {
			case <-firstExit:
				t.Fatalf("%s: SessionExitChan closed prematurely before async follow-up handoff finished", tc)
			default:
			}

			var stopTaken []QueuedPrompt
			switch tc {
			case "refresh":
				loadedB, err := storeB.Load(ws, sid)
				if err != nil {
					t.Fatalf("storeB.Load: %v", err)
				}
				mgrB.PutSession(loadedB)
				if err := mgrB.RenameSession(ws, sid, "foreign-title"); err != nil {
					t.Fatalf("mgrB.RenameSession: %v", err)
				}
				reloadedA, err := storeA.Load(ws, sid)
				if err != nil {
					t.Fatalf("storeA.Load: %v", err)
				}
				mgrA.PutSession(reloadedA)
			case "foreign-no-reload":
				loadedB, err := storeB.Load(ws, sid)
				if err != nil {
					t.Fatalf("storeB.Load: %v", err)
				}
				mgrB.PutSession(loadedB)
				if err := mgrB.RenameSession(ws, sid, "foreign-title"); err != nil {
					t.Fatalf("mgrB.RenameSession: %v", err)
				}
			case "stop":
				stopTaken = mgrA.CancelAndTakeQueued(sid)
			case "third":
				if err := mgrA.SendPrompt(sess, "B", "third", nil, false); err != nil {
					t.Fatalf("SendPrompt third: %v", err)
				}
			case "other-backend":
				if err := mgrA.UpdateSessionErr(sid, func(x *Session) {
					x.BackendID = "C"
					x.Model = "m3"
				}); err != nil {
					t.Fatalf("switch to C: %v", err)
				}
			case "same-model":
				if err := mgrA.UpdateSessionErr(sid, func(x *Session) {
					x.Model = "m3"
				}); err != nil {
					t.Fatalf("switch model to m3: %v", err)
				}
			case "replace-instance":
				register("B", &bCalls)
			}

			close(handoffResume)
			<-firstExit
			mgrA.turnWG.Wait()

			if sawIdleDuringHook.Load() {
				t.Fatalf("%s: beforeDequeueHook observed idle Manager during async handoff", tc)
			}

			disk, err := storeB.Load(ws, sid)
			if err != nil {
				t.Fatalf("final storeB.Load: %v", err)
			}
			var userHist []string
			for _, m := range disk.Messages {
				if m.Role == "user" {
					userHist = append(userHist, m.Text)
				}
			}
			pending := mgrA.PendingReconfirmEntries(sid)
			queued := mgrA.QueuedPrompts(sid)
			joinedHist := strings.Join(userHist, "|")

			switch tc {
			case "control", "foreign-no-reload":
				if bCalls.Load() != 1 || !strings.Contains(joinedHist, "only-for-B17") || len(pending) != 0 || len(queued) != 0 {
					t.Fatalf("%s: expected clean handoff to B, got bCalls=%d hist=%q pending=%d queued=%d", tc, bCalls.Load(), joinedHist, len(pending), len(queued))
				}
				if tc == "foreign-no-reload" && disk.Title != "foreign-title" {
					t.Fatalf("foreign-no-reload lost foreign rename: title=%q", disk.Title)
				}
			case "refresh":
				if bCalls.Load() != 0 {
					t.Fatalf("refresh: B should not execute after PutSession reload, got bCalls=%d", bCalls.Load())
				}
				if len(pending) != 1 || pending[0].Text != "only-for-B17" ||
					len(pending[0].Attachments) != 1 || pending[0].Attachments[0].Content != "B17-attachment" {
					t.Fatalf("refresh: expected follow-up + attachment in PendingReconfirmEntries, got %+v", pending)
				}
			case "stop":
				if bCalls.Load() != 0 || strings.Contains(joinedHist, "only-for-B17") {
					t.Fatalf("stop: B executed despite CancelAndTakeQueued (bCalls=%d hist=%q)", bCalls.Load(), joinedHist)
				}
				if len(stopTaken)+len(pending) != 1 {
					t.Fatalf("stop: follow-up was neither returned by CancelAndTakeQueued (%d) nor isolated (%d)", len(stopTaken), len(pending))
				}
			case "third":
				idxB := strings.Index(joinedHist, "only-for-B17")
				idxThird := strings.Index(joinedHist, "third")
				if idxB < 0 || idxThird < 0 || idxThird < idxB {
					t.Fatalf("third: FIFO violated, user history = %q", joinedHist)
				}
			case "other-backend", "same-model", "replace-instance":
				if bCalls.Load() != 0 || cCalls.Load() != 0 {
					t.Fatalf("%s: stale follow-up executed unexpectedly (bCalls=%d cCalls=%d)", tc, bCalls.Load(), cCalls.Load())
				}
				if len(pending) != 1 || pending[0].Text != "only-for-B17" ||
					len(pending[0].Attachments) != 1 || pending[0].Attachments[0].Content != "B17-attachment" {
					t.Fatalf("%s: expected 1 isolated entry with attachment, got %+v", tc, pending)
				}
			}
		})
	}
}

type r17CLITestBackend struct {
	id   string
	kind BackendKind
	fn   func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error
	n    atomic.Int32
}

func (b *r17CLITestBackend) ID() string        { return b.id }
func (b *r17CLITestBackend) Name() string      { return b.id }
func (b *r17CLITestBackend) Kind() BackendKind { return b.kind }
func (b *r17CLITestBackend) Capabilities() BackendCapabilities {
	return BackendCapabilities{}
}
func (b *r17CLITestBackend) RunTurn(ctx context.Context, req TurnRequest, emit func(Event)) error {
	return b.fn(ctx, b.n.Add(1), req, emit)
}

func TestR17CrossWindowBackendCycleDoesNotResurrectClearedCLISessionID(t *testing.T) {
	cases := []string{
		"stable",
		"rename",
		"local-away",
		"local-cycle",
		"foreign-away",
		"foreign-cycle",
		"foreign-cycle-then-local-title",
		"cli-replaced",
		"local-cli-init-then-rename",
	}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			sess := NewDraftSession(ws, "stub", BackendClaudeCLI, "model", ModeAgent, ApprovalAuto)
			sess.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			if tc != "cli-replaced" && tc != "local-cli-init-then-rename" {
				sess.CLISessionID = "previous-cli"
				sess.ContextUsed = 182
				sess.ContextWindow = 2000
			}
			if err := storeA.Save(sess); err != nil {
				t.Fatal(err)
			}
			mgrA.PutSession(sess)
			sid := sess.ID

			choose := func(owner *Manager, bid string, kind BackendKind, model string) error {
				return owner.UpdateSessionErr(sid, func(x *Session) {
					if x.BackendID != bid {
						x.CLISessionID = ""
					}
					x.BackendID = bid
					x.BackendKind = kind
					x.Model = model
				})
			}

			var committedCLI string
			var nextTurnCLI atomic.Value
			mgrA.RegisterBackend(&r17CLITestBackend{
				id:   "stub",
				kind: BackendClaudeCLI,
				fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
					if call == 1 {
						loadedB, err := storeB.Load(ws, sid)
						if err != nil {
							return err
						}
						mgrB.PutSession(loadedB)
						switch tc {
						case "rename":
							if err := mgrB.RenameSession(ws, sid, "retitled"); err != nil {
								return err
							}
						case "local-away", "local-cycle":
							if err := choose(mgrA, "remote", BackendOpenAICompat, "other"); err != nil {
								return err
							}
							if tc == "local-cycle" {
								if err := choose(mgrA, "stub", BackendClaudeCLI, "model"); err != nil {
									return err
								}
							}
							reloaded, err := storeB.Load(ws, sid)
							if err != nil {
								return err
							}
							mgrB.PutSession(reloaded)
							if _, err := mgrB.TogglePinSession(ws, sid); err != nil {
								return err
							}
						case "foreign-away", "foreign-cycle", "foreign-cycle-then-local-title":
							if err := choose(mgrB, "remote", BackendOpenAICompat, "other"); err != nil {
								return err
							}
							if tc != "foreign-away" {
								if err := choose(mgrB, "stub", BackendClaudeCLI, "model"); err != nil {
									return err
								}
							}
							if tc == "foreign-cycle-then-local-title" {
								if err := mgrA.RenameSession(ws, sid, "own title"); err != nil {
									return err
								}
							}
						case "cli-replaced":
							if err := mgrB.UpdateSessionErr(sid, func(x *Session) {
								x.CLISessionID = "B-changed-cli"
							}); err != nil {
								return err
							}
							if err := mgrA.UpdateSessionErr(sid, func(x *Session) {
								x.Approval = ApprovalReview
							}); err != nil {
								return err
							}
							emit(Event{Kind: EventSessionInit, CLISessionID: "late-from-A"})
						case "local-cli-init-then-rename":
							emit(Event{Kind: EventSessionInit, CLISessionID: "fresh-local-cli"})
							if err := mgrA.UpdateSessionErr(sid, func(x *Session) {
								x.Approval = ApprovalReview
							}); err != nil {
								return err
							}
							reloaded, err := storeB.Load(ws, sid)
							if err != nil {
								return err
							}
							mgrB.PutSession(reloaded)
							if err := mgrB.RenameSession(ws, sid, "after-local-cli"); err != nil {
								return err
							}
						}
						curDisk, err := storeB.Load(ws, sid)
						if err != nil {
							return err
						}
						committedCLI = curDisk.CLISessionID
						emit(Event{Kind: EventUsage, ContextUsed: 345, ContextWindow: 4096})
						emit(Event{Kind: EventTextDelta, Text: "result"})
					} else {
						nextTurnCLI.Store(req.CLISessionID)
					}
					emit(Event{Kind: EventDone})
					return nil
				},
			})

			err := mgrA.SendPromptWait(context.Background(), sess, "stub", "first", nil)
			mgrA.turnWG.Wait()
			disk, loadErr := storeB.Load(ws, sid)
			if loadErr != nil {
				t.Fatalf("storeB.Load after turn 1: %v", loadErr)
			}

			switch tc {
			case "foreign-away":
				if !errors.Is(err, ErrSessionVersionConflict) {
					t.Fatalf("foreign-away: expected ErrSessionVersionConflict, got %v", err)
				}
				return
			case "cli-replaced":
				if disk.CLISessionID != "B-changed-cli" {
					t.Fatalf("cli-replaced: foreign CLI ID overwritten, got %q", disk.CLISessionID)
				}
				return
			case "local-cli-init-then-rename":
				if err != nil || disk.CLISessionID != "fresh-local-cli" || disk.ContextUsed != 345 {
					t.Fatalf("local-cli-init-then-rename: err=%v cli=%q used=%d", err, disk.CLISessionID, disk.ContextUsed)
				}
				return
			}

			if err != nil {
				t.Fatalf("%s: turn 1 failed unexpectedly: %v", tc, err)
			}
			if committedCLI == "" && (disk.CLISessionID != "" || disk.ContextUsed != 0) {
				t.Fatalf("%s: resurrected cleared CLI continuation context on disk: cli=%q used=%d", tc, disk.CLISessionID, disk.ContextUsed)
			}

			// Verify next turn on Window A uses the exact synced CLISessionID.
			if disk.BackendID == "stub" {
				if err := mgrA.SendPromptWait(context.Background(), sess, "stub", "next", nil); err != nil {
					t.Fatalf("%s: turn 2 failed: %v", tc, err)
				}
				mgrA.turnWG.Wait()
				gotNext, _ := nextTurnCLI.Load().(string)
				if committedCLI == "" && gotNext != "" {
					t.Fatalf("%s: next turn received resurrected CLISessionID %q; want empty", tc, gotNext)
				}
				if (tc == "stable" || tc == "rename") && gotNext != "previous-cli" {
					t.Fatalf("%s: control lost CLISessionID, got %q want previous-cli", tc, gotNext)
				}
			}
		})
	}
}

func TestR17SameProviderModelSwitchIsolatesPreSwitchQueueAndPreservesDiffContentAttachments(t *testing.T) {
	for _, how := range []string{"async", "wait"} {
		for _, sub := range []string{"before-only", "after-only", "mixed"} {
			t.Run(how+"-"+sub, func(t *testing.T) {
				ws := t.TempDir()
				mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
				defer mgr.Close()

				started := make(chan struct{})
				release := make(chan struct{})
				var mu sync.Mutex
				type recordedReq struct {
					model  string
					prompt string
					atts   []ContextAttachment
				}
				var reqs []recordedReq
				var seq atomic.Int32
				mgr.RegisterBackend(&r14ScriptedBackend{
					id: "single",
					fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
						mu.Lock()
						reqs = append(reqs, recordedReq{
							model:  req.Model,
							prompt: req.Prompt,
							atts:   append([]ContextAttachment(nil), req.Attachments...),
						})
						mu.Unlock()
						if seq.Add(1) == 1 {
							close(started)
							<-release
							if req.DrainSteer != nil {
								_ = req.DrainSteer()
							}
						}
						emit(Event{Kind: EventTextDelta, Text: "ok"})
						emit(Event{Kind: EventDone})
						return nil
					},
				})

				sess := NewDraftSession(ws, "single", BackendOpenAICompat, "first-model", ModeAgent, ApprovalAuto)
				sess.Messages = []Message{{ID: "base", Role: "user", Text: "base", Done: true}}
				mgr.PutSession(sess)

				done := make(chan error, 1)
				go func() {
					if how == "async" {
						done <- mgr.SendPrompt(sess, "single", "main", nil, false)
					} else {
						done <- mgr.SendPromptWait(context.Background(), sess, "single", "main", nil)
					}
				}()
				<-started

				if sub == "before-only" || sub == "mixed" {
					attA := ContextAttachment{Kind: "file", Label: "shared.txt", Path: "shared.txt", Content: "pre-switch-content"}
					if !mgr.QueueFollowUp(sess.ID, "pre-switch-prompt", attA) {
						t.Fatal("QueueFollowUp pre-switch failed")
					}
				}
				if err := mgr.UpdateSessionErr(sess.ID, func(x *Session) {
					x.Model = "second-model"
				}); err != nil {
					t.Fatalf("switch model: %v", err)
				}
				if sub == "after-only" || sub == "mixed" {
					attB := ContextAttachment{Kind: "file", Label: "shared.txt", Path: "shared.txt", Content: "post-switch-content"}
					if !mgr.QueueFollowUp(sess.ID, "post-switch-prompt", attB) {
						t.Fatal("QueueFollowUp post-switch failed")
					}
				}

				close(release)
				if err := <-done; err != nil {
					t.Fatalf("send failed: %v", err)
				}
				<-mgr.SessionExitChan(sess.ID)
				mgr.turnWG.Wait()

				pending := mgr.PendingReconfirmEntries(sess.ID)
				mu.Lock()
				gotReqs := append([]recordedReq(nil), reqs...)
				mu.Unlock()

				for _, r := range gotReqs {
					if strings.Contains(r.prompt, "pre-switch-prompt") && r.model == "second-model" {
						t.Fatalf("%s/%s: pre-switch prompt leaked onto second-model: %+v", how, sub, r)
					}
				}
				switch sub {
				case "before-only":
					if len(gotReqs) != 1 {
						t.Fatalf("%s/before-only: expected 1 backend call, got %d (%+v)", how, len(gotReqs), gotReqs)
					}
					if len(pending) != 1 || pending[0].Text != "pre-switch-prompt" ||
						len(pending[0].Attachments) != 1 || pending[0].Attachments[0].Content != "pre-switch-content" {
						t.Fatalf("%s/before-only: pending = %+v", how, pending)
					}
				case "after-only":
					if len(gotReqs) != 2 || gotReqs[1].model != "second-model" || gotReqs[1].prompt != "post-switch-prompt" {
						t.Fatalf("%s/after-only: gotReqs = %+v", how, gotReqs)
					}
					if len(pending) != 0 {
						t.Fatalf("%s/after-only: unexpected pending %+v", how, pending)
					}
				case "mixed":
					if len(gotReqs) != 2 || gotReqs[1].model != "second-model" || gotReqs[1].prompt != "post-switch-prompt" ||
						len(gotReqs[1].atts) != 1 || gotReqs[1].atts[0].Content != "post-switch-content" {
						t.Fatalf("%s/mixed: expected post-switch prompt alone on second-model, got %+v", how, gotReqs)
					}
					if len(pending) != 1 || pending[0].Text != "pre-switch-prompt" ||
						len(pending[0].Attachments) != 1 || pending[0].Attachments[0].Content != "pre-switch-content" {
						t.Fatalf("%s/mixed: expected pre-switch prompt isolated in pending, got %+v", how, pending)
					}
				}
			})
		}
	}

	t.Run("merge-preserves-same-path-different-content-attachments", func(t *testing.T) {
		attV1 := ContextAttachment{Kind: "file", Label: "notes.txt", Path: "notes.txt", Content: "version-1"}
		attV2 := ContextAttachment{Kind: "file", Label: "notes.txt", Path: "notes.txt", Content: "version-2"}
		attV1Dup := ContextAttachment{Kind: "file", Label: "notes.txt", Path: "notes.txt", Content: "version-1"}

		text, atts := MergeQueuedPrompts([]QueuedPrompt{
			{ID: "1", Text: "first", Attachments: []ContextAttachment{attV1}},
			{ID: "2", Text: "second", Attachments: []ContextAttachment{attV2, attV1Dup}},
		})
		if text != "first\n\nsecond" {
			t.Fatalf("merged text = %q; want \"first\\n\\nsecond\"", text)
		}
		if len(atts) != 2 || atts[0].Content != "version-1" || atts[1].Content != "version-2" {
			t.Fatalf("merged attachments = %+v; want both version-1 and version-2 preserved while exact duplicate removed", atts)
		}
	})
}

func TestR18CrossWindowSwitchBlocksDrainSteerAndToolWrites(t *testing.T) {
	cases := []string{
		"before",
		"after",
		"model-only",
		"direct-tool-write-blocked",
		"pin-control",
	}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			targetFile := filepath.Join(ws, "note.txt")
			if err := os.WriteFile(targetFile, []byte("original\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			engA, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer engA.Close()
			engA.ConfigureLSPs(nil)

			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(engA, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			entered := make(chan struct{})
			release := make(chan struct{})
			var reqCountA atomic.Int32
			var sawFollowUpOnA atomic.Bool

			clientA := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				n := reqCountA.Add(1)
				body, _ := io.ReadAll(req.Body)
				bodyStr := string(body)
				if strings.Contains(bodyStr, "followup-secret") || strings.Contains(bodyStr, "followup-att-bytes") {
					sawFollowUpOnA.Store(true)
				}
				if n == 1 {
					close(entered)
					<-release
					if tc == "direct-tool-write-blocked" {
						return sseResponse(
							`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"call_edit","function":{"name":"editor_edit","arguments":"{\"path\":\"note.txt\",\"old_text\":\"original\",\"new_text\":\"edited-by-stale-A\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`,
						), nil
					}
					return sseResponse(`{"choices":[{"delta":{"content":"first-done"},"finish_reason":"stop"}]}`), nil
				}
				if n == 2 && tc != "direct-tool-write-blocked" && tc != "pin-control" {
					return sseResponse(
						`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"call_edit","function":{"name":"editor_edit","arguments":"{\"path\":\"note.txt\",\"old_text\":\"original\",\"new_text\":\"edited-from-followup\",\"save\":true}"}}]},"finish_reason":"tool_calls"}]}`,
					), nil
				}
				return sseResponse(`{"choices":[{"delta":{"content":"second-done"},"finish_reason":"stop"}]}`), nil
			})}

			backendA := &OpenAICompatBackend{
				Preset:     config.AIProviderPreset{ID: "from", BaseURL: "http://example.invalid", Model: "model-one"},
				Service:    engA,
				Broker:     mgrA.Broker(),
				HTTPClient: clientA,
			}
			backendB := &r14ScriptedBackend{
				id: "to",
				fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
					emit(Event{Kind: EventTextDelta, Text: "from-B"})
					emit(Event{Kind: EventDone})
					return nil
				},
			}
			mgrA.RegisterBackend(backendA)
			mgrA.RegisterBackend(backendB)

			sess := NewDraftSession(ws, "from", BackendOpenAICompat, "model-one", ModeAgent, ApprovalAuto)
			sess.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			if err := storeA.Save(sess); err != nil {
				t.Fatal(err)
			}
			mgrA.PutSession(sess)
			sid := sess.ID

			loadedB, err := storeB.Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			mgrB.PutSession(loadedB)

			if err := mgrA.SendPrompt(sess, "from", "start turn", nil, false); err != nil {
				t.Fatalf("SendPrompt: %v", err)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for backend A")
			}

			att := ContextAttachment{Kind: "file", Label: "secret.txt", Path: "secret.txt", Content: "followup-att-bytes"}
			if tc == "before" || tc == "model-only" || tc == "pin-control" {
				if !mgrA.QueueFollowUp(sid, "followup-secret", att) {
					t.Fatal("QueueFollowUp failed")
				}
			}

			switch tc {
			case "before", "after", "direct-tool-write-blocked":
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) {
					x.BackendID = "to"
					x.BackendKind = BackendOpenAICompat
					x.Model = "model-two"
					x.CLISessionID = ""
				}); err != nil {
					t.Fatalf("Window B switch backend: %v", err)
				}
			case "model-only":
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) {
					x.Model = "model-two"
				}); err != nil {
					t.Fatalf("Window B switch model: %v", err)
				}
			case "pin-control":
				if _, err := mgrB.TogglePinSession(ws, sid); err != nil {
					t.Fatalf("Window B pin: %v", err)
				}
			}

			if tc == "after" {
				if !mgrA.QueueFollowUp(sid, "followup-secret", att) {
					t.Fatal("QueueFollowUp(after) failed")
				}
			}

			close(release)
			<-mgrA.SessionExitChan(sid)
			mgrA.turnWG.Wait()

			rawFile, err := os.ReadFile(targetFile)
			if err != nil {
				t.Fatal(err)
			}

			switch tc {
			case "before", "after", "model-only":
				if got := reqCountA.Load(); got != 1 {
					t.Fatalf("%s: superseded backend A received %d HTTP requests; want 1", tc, got)
				}
				if sawFollowUpOnA.Load() {
					t.Fatalf("%s: follow-up text/attachment leaked to superseded backend A", tc)
				}
				if string(rawFile) != "original\n" {
					t.Fatalf("%s: file was modified by superseded backend A: %q", tc, string(rawFile))
				}
				pending := mgrA.PendingReconfirmEntries(sid)
				if len(pending) != 1 || pending[0].Text != "followup-secret" ||
					len(pending[0].Attachments) != 1 || pending[0].Attachments[0].Content != "followup-att-bytes" {
					t.Fatalf("%s: PendingReconfirmEntries = %+v; want 1 preserved entry with attachment", tc, pending)
				}
				// Verify conflict refresh via PutSession preserves the quarantined entry once.
				reloaded, err := storeA.Load(ws, sid)
				if err != nil {
					t.Fatal(err)
				}
				mgrA.PutSession(reloaded)
				pendingAfterRefresh := mgrA.PendingReconfirmEntries(sid)
				if len(pendingAfterRefresh) != 1 || pendingAfterRefresh[0].Text != "followup-secret" {
					t.Fatalf("%s: PendingReconfirmEntries after refresh = %+v; want 1 preserved entry", tc, pendingAfterRefresh)
				}
			case "direct-tool-write-blocked":
				if string(rawFile) != "original\n" {
					t.Fatalf("direct-tool-write-blocked: stale backend A wrote file %q after cross-window backend switch", string(rawFile))
				}
			case "pin-control":
				if got := reqCountA.Load(); got != 2 || !sawFollowUpOnA.Load() {
					t.Fatalf("pin-control: expected harmless pin to allow DrainSteer (reqCount=%d sawFollowUp=%v)", got, sawFollowUpOnA.Load())
				}
				if pending := mgrA.PendingReconfirmEntries(sid); len(pending) != 0 {
					t.Fatalf("pin-control: unexpected quarantined entries: %+v", pending)
				}
			}
		})
	}
}

func TestR18ExpectedBackendIDRejectsAdmissionSwitchWithoutRevertingSession(t *testing.T) {
	t.Run("pre-admission-switch-local", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		var callsB atomic.Int32
		instB := &r14ScriptedBackend{
			id: "B",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				callsB.Add(1)
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		instC := &r14ScriptedBackend{
			id: "C18",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		mgr.RegisterBackend(instB)
		mgr.RegisterBackend(instC)

		sess := NewDraftSession(ws, "C18", BackendOpenAICompat, "model-two", ModeAgent, ApprovalAuto)
		sess.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
		if err := store.Save(sess); err != nil {
			t.Fatal(err)
		}
		mgr.PutSession(sess)

		// 1. Defaulting expected BackendID from WithExpectedBackendInst rejects B when session is C18.
		ctxInst := WithExpectedModel(WithExpectedBackendInst(context.Background(), instB), "model-two")
		err := mgr.SendPromptWait(ctxInst, sess, "B", "for B", []ContextAttachment{{Kind: "file", Path: "b.txt", Content: "B-secret"}})
		if !errors.Is(err, ErrSessionPolicyDrift) || !IsPreBackendRejection(err) {
			t.Fatalf("WithExpectedBackendInst mismatch = %v; want WrapPreBackendRejection(ErrSessionPolicyDrift)", err)
		}
		// 2. Explicit WithExpectedBackendID also rejects without reverting session.BackendID.
		ctxID := WithExpectedBackendID(context.Background(), "B")
		err = mgr.SendPromptWait(ctxID, sess, "B", "for B", nil)
		if !errors.Is(err, ErrSessionPolicyDrift) || !IsPreBackendRejection(err) {
			t.Fatalf("WithExpectedBackendID mismatch = %v; want WrapPreBackendRejection(ErrSessionPolicyDrift)", err)
		}
		if callsB.Load() != 0 {
			t.Fatalf("expected 0 calls to B, got %d", callsB.Load())
		}
		snap, _ := mgr.SessionSnapshot(sess.ID)
		if snap.BackendID != "C18" {
			t.Fatalf("session.BackendID was reverted to %q; want C18", snap.BackendID)
		}
	})

	t.Run("mid-admission-switch-during-hook", func(t *testing.T) {
		ws := t.TempDir()
		store := NewSessionStore(t.TempDir())
		mgr := NewManager(nil, store, nil)
		defer mgr.Close()

		var callsB atomic.Int32
		instB := &r14ScriptedBackend{
			id: "B",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				callsB.Add(1)
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		instC := &r14ScriptedBackend{
			id: "C18",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		mgr.RegisterBackend(instB)
		mgr.RegisterBackend(instC)

		sess := NewDraftSession(ws, "B", BackendOpenAICompat, "model-two", ModeAgent, ApprovalAuto)
		sess.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
		if err := store.Save(sess); err != nil {
			t.Fatal(err)
		}
		mgr.PutSession(sess)

		inHook := make(chan struct{})
		releaseHook := make(chan struct{})
		mgr.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			close(inHook)
			<-releaseHook
			return nil
		})

		done := make(chan error, 1)
		go func() {
			ctx := WithExpectedModel(WithExpectedBackendID(WithExpectedBackendInst(context.Background(), instB), "B"), "model-two")
			done <- mgr.SendPromptWait(ctx, sess, "B", "B-body", []ContextAttachment{{Kind: "file", Path: "b.txt", Content: "B-file"}})
		}()
		<-inHook

		// Switch to same-model backend C18 during admission hook.
		if err := mgr.UpdateSessionErr(sess.ID, func(x *Session) {
			x.BackendID = "C18"
			x.Model = "model-two"
		}); err != nil {
			t.Fatalf("switch to C18: %v", err)
		}
		close(releaseHook)

		err := <-done
		if !errors.Is(err, ErrSessionPolicyDrift) || !IsPreBackendRejection(err) {
			t.Fatalf("mid-admission switch err = %v; want WrapPreBackendRejection(ErrSessionPolicyDrift)", err)
		}
		if callsB.Load() != 0 {
			t.Fatalf("expected 0 calls to B after mid-admission switch, got %d", callsB.Load())
		}
		disk, loadErr := store.Load(ws, sess.ID)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if disk.BackendID != "C18" || len(disk.Messages) != 1 {
			t.Fatalf("disk after rollback: backend=%q msgs=%d; want C18 and 1 seed message", disk.BackendID, len(disk.Messages))
		}
		pending := mgr.PendingReconfirmEntries(sess.ID)
		if len(pending) != 1 || pending[0].Text != "B-body" || len(pending[0].Attachments) != 1 {
			t.Fatalf("PendingReconfirmEntries = %+v; want 1 preserved entry", pending)
		}
	})

	t.Run("cross-window-switch-before-admission", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)
		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		var callsB atomic.Int32
		instB := &r14ScriptedBackend{
			id: "B",
			fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
				callsB.Add(1)
				emit(Event{Kind: EventDone})
				return nil
			},
		}
		mgrA.RegisterBackend(instB)

		sess := NewDraftSession(ws, "B", BackendOpenAICompat, "model-two", ModeAgent, ApprovalAuto)
		sess.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
		if err := storeA.Save(sess); err != nil {
			t.Fatal(err)
		}
		mgrA.PutSession(sess)

		loadedB, err := storeB.Load(ws, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		mgrB.PutSession(loadedB)
		if err := mgrB.UpdateSessionErr(sess.ID, func(x *Session) {
			x.BackendID = "C18"
			x.Model = "model-two"
		}); err != nil {
			t.Fatal(err)
		}

		ctx := WithExpectedModel(WithExpectedBackendID(WithExpectedBackendInst(context.Background(), instB), "B"), "model-two")
		err = mgrA.SendPromptWait(ctx, sess, "B", "for B", nil)
		if !errors.Is(err, ErrSessionPolicyDrift) || !IsPreBackendRejection(err) {
			t.Fatalf("cross-window switch err = %v; want WrapPreBackendRejection(ErrSessionPolicyDrift)", err)
		}
		if callsB.Load() != 0 {
			t.Fatalf("expected 0 calls to B, got %d", callsB.Load())
		}
	})
}

func TestR18ClassifiedQueueHelpersQuarantineMismatchedPrompts(t *testing.T) {
	t.Run("cancel-classified-mixed-and-same-path-diff-content", func(t *testing.T) {
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		started := make(chan struct{})
		release := make(chan struct{})
		instA := &closeTestBackend{id: "A", started: started, release: release}
		instB := &closeTestBackend{id: "B", release: make(chan struct{})}
		mgr.RegisterBackend(instA)
		mgr.RegisterBackend(instB)

		sess := NewDraftSession(ws, "A", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		if err := mgr.SendPrompt(sess, "A", "start", nil, false); err != nil {
			t.Fatal(err)
		}
		<-started

		attA := ContextAttachment{Kind: "file", Label: "f.txt", Path: "f.txt", Content: "from-A"}
		attB := ContextAttachment{Kind: "file", Label: "f.txt", Path: "f.txt", Content: "from-B"}
		if !mgr.QueueFollowUp(sess.ID, "queued-for-A", attA) {
			t.Fatal("QueueFollowUp A failed")
		}
		if err := mgr.UpdateSessionErr(sess.ID, func(x *Session) {
			x.BackendID = "B"
			x.Model = "m2"
		}); err != nil {
			t.Fatal(err)
		}
		if !mgr.QueueFollowUp(sess.ID, "queued-for-B", attB) {
			t.Fatal("QueueFollowUp B failed")
		}

		eligible, quarantined := mgr.CancelAndTakeQueuedClassified(sess.ID)
		if len(eligible) != 1 || eligible[0].Text != "queued-for-B" || len(eligible[0].Attachments) != 1 || eligible[0].Attachments[0].Content != "from-B" {
			t.Fatalf("eligible = %+v; want only queued-for-B", eligible)
		}
		if len(quarantined) != 1 || quarantined[0].Text != "queued-for-A" || len(quarantined[0].Attachments) != 1 || quarantined[0].Attachments[0].Content != "from-A" {
			t.Fatalf("quarantined = %+v; want only queued-for-A", quarantined)
		}
		pending := mgr.PendingReconfirmEntries(sess.ID)
		if len(pending) != 1 || pending[0].Text != "queued-for-A" || pending[0].Attachments[0].Content != "from-A" {
			t.Fatalf("PendingReconfirmEntries = %+v; want queued-for-A", pending)
		}
	})

	t.Run("remove-and-pop-classified-cover-missing-reinstall-model-and-foreign", func(t *testing.T) {
		ws := t.TempDir()
		baseDir := t.TempDir()
		storeA := NewSessionStore(baseDir)
		storeB := NewSessionStore(baseDir)
		mgrA := NewManager(nil, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		started := make(chan struct{})
		release := make(chan struct{})
		inst1 := &closeTestBackend{id: "A", started: started, release: release}
		mgrA.RegisterBackend(inst1)

		sess := NewDraftSession(ws, "A", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		sess.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
		if err := storeA.Save(sess); err != nil {
			t.Fatal(err)
		}
		mgrA.PutSession(sess)

		if err := mgrA.SendPrompt(sess, "A", "start", nil, false); err != nil {
			t.Fatal(err)
		}
		<-started

		// 1. Queue while backend is registered -> compatible PopLast control.
		if !mgrA.QueueFollowUp(sess.ID, "compat-item", ContextAttachment{Kind: "file", Path: "ok.txt", Content: "ok"}) {
			t.Fatal("QueueFollowUp compat failed")
		}
		if item, compat, ok := mgrA.PopLastQueuedFollowUpClassified(sess.ID); !ok || !compat || item.Text != "compat-item" {
			t.Fatalf("PopLast compat = (%+v, %v, %v); want compatible=true", item, compat, ok)
		}
		if len(mgrA.PendingReconfirmEntries(sess.ID)) != 0 {
			t.Fatalf("unexpected pending after compatible pop: %+v", mgrA.PendingReconfirmEntries(sess.ID))
		}

		// 2. Queue while backend is missing, then reinstall -> incompatible Remove.
		mgrA.mu.Lock()
		delete(mgrA.backends, "A")
		mgrA.mu.Unlock()
		if !mgrA.QueueFollowUp(sess.ID, "missing-item", ContextAttachment{Kind: "file", Path: "m.txt", Content: "missing"}) {
			t.Fatal("QueueFollowUp missing failed")
		}
		inst2 := &closeTestBackend{id: "A", release: make(chan struct{})}
		mgrA.RegisterBackend(inst2)
		qMissing := mgrA.QueuedPrompts(sess.ID)
		if len(qMissing) != 1 {
			t.Fatalf("expected 1 queued item, got %d", len(qMissing))
		}
		if item, compat, ok := mgrA.RemoveQueuedFollowUpClassified(sess.ID, qMissing[0].ID); !ok || compat || item.Text != "missing-item" {
			t.Fatalf("Remove missing = (%+v, %v, %v); want compatible=false", item, compat, ok)
		}

		// 3. Queue on inst2, then reinstall inst3 under same ID -> incompatible PopLast.
		if !mgrA.QueueFollowUp(sess.ID, "reinstall-item", ContextAttachment{Kind: "file", Path: "r.txt", Content: "reinstall"}) {
			t.Fatal("QueueFollowUp reinstall failed")
		}
		inst3 := &closeTestBackend{id: "A", release: make(chan struct{})}
		mgrA.RegisterBackend(inst3)
		if item, compat, ok := mgrA.PopLastQueuedFollowUpClassified(sess.ID); !ok || compat || item.Text != "reinstall-item" {
			t.Fatalf("PopLast reinstall = (%+v, %v, %v); want compatible=false", item, compat, ok)
		}

		// 4. Queue on inst3/m1, then model changes to m2 -> incompatible Remove.
		if !mgrA.QueueFollowUp(sess.ID, "model-item", ContextAttachment{Kind: "file", Path: "mod.txt", Content: "m1-file"}) {
			t.Fatal("QueueFollowUp model failed")
		}
		if err := mgrA.UpdateSessionErr(sess.ID, func(x *Session) { x.Model = "m2" }); err != nil {
			t.Fatal(err)
		}
		qModel := mgrA.QueuedPrompts(sess.ID)
		if item, compat, ok := mgrA.RemoveQueuedFollowUpClassified(sess.ID, qModel[0].ID); !ok || compat || item.Text != "model-item" {
			t.Fatalf("Remove model-changed = (%+v, %v, %v); want compatible=false", item, compat, ok)
		}

		// 5. Queue on inst3/m2, then Window B switches to foreign backend -> incompatible PopLast.
		if !mgrA.QueueFollowUp(sess.ID, "foreign-item", ContextAttachment{Kind: "file", Path: "f.txt", Content: "foreign"}) {
			t.Fatal("QueueFollowUp foreign failed")
		}
		loadedB, err := storeB.Load(ws, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		mgrB.PutSession(loadedB)
		if err := mgrB.UpdateSessionErr(sess.ID, func(x *Session) {
			x.BackendID = "B-foreign"
			x.Model = "m3"
		}); err != nil {
			t.Fatal(err)
		}
		if item, compat, ok := mgrA.PopLastQueuedFollowUpClassified(sess.ID); !ok || compat || item.Text != "foreign-item" {
			t.Fatalf("PopLast foreign = (%+v, %v, %v); want compatible=false", item, compat, ok)
		}

		pending := mgrA.PendingReconfirmEntries(sess.ID)
		if len(pending) != 4 {
			t.Fatalf("expected 4 quarantined entries, got %d: %+v", len(pending), pending)
		}
		mgrA.Cancel(sess.ID)
		close(release)
		<-mgrA.SessionExitChan(sess.ID)
	})
}

func TestR18CancelImmediatelyRefusesEnqueueAndNeverLeavesOrphanedQueue(t *testing.T) {
	t.Run("after-stop-refuses-queue-and-send", func(t *testing.T) {
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		started := make(chan struct{})
		release := make(chan struct{})
		backend := &closeTestBackend{
			id:      "slow",
			started: started,
			release: release,
			ignore:  true, // keeps running after Cancel until release is closed
		}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, "slow", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		if err := mgr.SendPrompt(sess, "slow", "start", nil, false); err != nil {
			t.Fatal(err)
		}
		<-started

		if mgr.IsStopping(sess.ID) {
			t.Fatal("IsStopping should be false before Cancel")
		}
		mgr.Cancel(sess.ID)
		if !mgr.IsStopping(sess.ID) {
			t.Fatal("IsStopping should be true immediately after Cancel while turn is draining")
		}

		if mgr.QueueFollowUp(sess.ID, "queued-after-stop") {
			t.Fatal("QueueFollowUp must return false once Cancel has been requested")
		}
		if mgr.QueueFollowUpForEpoch(sess.ID, mgr.SessionEpoch(sess.ID), "queued-after-stop-epoch") {
			t.Fatal("QueueFollowUpForEpoch must return false once Cancel has been requested")
		}
		if err := mgr.SendPrompt(sess, "slow", "send-after-stop", nil, false); !errors.Is(err, context.Canceled) || !IsPreBackendRejection(err) {
			t.Fatalf("SendPrompt during stopping = %v; want WrapPreBackendRejection(context.Canceled)", err)
		}
		if got := mgr.QueuedPrompts(sess.ID); len(got) != 0 {
			t.Fatalf("expected 0 queued prompts while stopping, got %+v", got)
		}

		close(release)
		<-mgr.SessionExitChan(sess.ID)
		mgr.turnWG.Wait()

		if mgr.IsStopping(sess.ID) {
			t.Fatal("IsStopping should be false after turn exited")
		}
		if got := mgr.QueuedPrompts(sess.ID); len(got) != 0 {
			t.Fatalf("idle session has orphaned queued prompts: %+v", got)
		}
	})

	t.Run("canceled-turn-exit-drains-remaining-queue", func(t *testing.T) {
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		started := make(chan struct{})
		release := make(chan struct{})
		backend := &closeTestBackend{
			id:      "ctx-cancel",
			started: started,
			release: release,
		}
		mgr.RegisterBackend(backend)

		sess := NewDraftSession(ws, "ctx-cancel", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		mgr.PutSession(sess)

		turnCtx, cancelTurn := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- mgr.SendPromptWait(turnCtx, sess, "ctx-cancel", "turn-1", nil)
		}()
		<-started

		if !mgr.QueueFollowUp(sess.ID, "queued-before-ctx-cancel") {
			t.Fatal("QueueFollowUp failed")
		}
		// Cancel parent ctx directly (bypassing CancelAndTakeQueued).
		cancelTurn()
		_ = <-done
		<-mgr.SessionExitChan(sess.ID)
		mgr.turnWG.Wait()

		if got := mgr.QueuedPrompts(sess.ID); len(got) != 0 {
			t.Fatalf("exiting canceled turn left orphaned QueuedPrompts: %+v", got)
		}
		pending := mgr.PendingReconfirmEntries(sess.ID)
		if len(pending) != 1 || pending[0].Text != "queued-before-ctx-cancel" {
			t.Fatalf("PendingReconfirmEntries = %+v; want queued-before-ctx-cancel", pending)
		}
	})
}

func TestR18ZeroStartStreamCrossWindowResetPreservesZeroUsageViaContextEpoch(t *testing.T) {
	cases := []string{
		"cold-click-cycle",
		"cold-model-cycle",
		"cold-no-midsave-cycle",
		"pin-control",
	}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			baseDir := t.TempDir()
			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			// Initial session starts with ZERO usage (ContextUsed=0, ContextWindow=0, ContextEpoch=0).
			sess := NewDraftSession(ws, "from", BackendOpenAICompat, "model-one", ModeAgent, ApprovalAuto)
			sess.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			if err := storeA.Save(sess); err != nil {
				t.Fatal(err)
			}
			mgrA.PutSession(sess)
			sid := sess.ID

			midEmitted := make(chan struct{})
			proceedFinish := make(chan struct{})
			mgrA.RegisterBackend(&r14ScriptedBackend{
				id: "from",
				fn: func(ctx context.Context, call int32, req TurnRequest, emit func(Event)) error {
					emit(Event{Kind: EventUsage, InputTokens: 1234, ContextUsed: 1234, ContextWindow: 200000})
					emit(Event{Kind: EventTextDelta, Text: "one "})
					close(midEmitted)
					<-proceedFinish
					emit(Event{Kind: EventUsage, InputTokens: 2345, ContextUsed: 2345, ContextWindow: 200000})
					emit(Event{Kind: EventTextDelta, Text: "two"})
					emit(Event{Kind: EventDone})
					return nil
				},
			})

			turnDone := make(chan error, 1)
			go func() {
				turnDone <- mgrA.SendPromptWait(context.Background(), sess, "from", "stream", nil)
			}()
			<-midEmitted

			if tc != "cold-no-midsave-cycle" {
				if err := mgrA.RenameSession(ws, sid, "mid-save"); err != nil {
					t.Fatalf("RenameSession mid-save: %v", err)
				}
				midDisk, err := storeB.Load(ws, sid)
				if err != nil {
					t.Fatal(err)
				}
				if midDisk.ContextUsed != 1234 || midDisk.ContextWindow != 200000 {
					t.Fatalf("%s: expected mid-save 1234/200000, got %d/%d", tc, midDisk.ContextUsed, midDisk.ContextWindow)
				}
			}

			loadedB, err := storeB.Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			mgrB.PutSession(loadedB)

			switch tc {
			case "cold-click-cycle", "cold-no-midsave-cycle":
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) {
					x.BackendID = "to"
					x.Model = "model-two"
					x.CLISessionID = ""
				}); err != nil {
					t.Fatalf("switch to: %v", err)
				}
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) {
					x.BackendID = "from"
					x.Model = "model-one"
					x.CLISessionID = ""
				}); err != nil {
					t.Fatalf("switch back from: %v", err)
				}
			case "cold-model-cycle":
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.Model = "model-two" }); err != nil {
					t.Fatalf("switch m2: %v", err)
				}
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.Model = "model-one" }); err != nil {
					t.Fatalf("switch m1: %v", err)
				}
			case "pin-control":
				if _, err := mgrB.TogglePinSession(ws, sid); err != nil {
					t.Fatalf("pin: %v", err)
				}
			}

			close(proceedFinish)
			if err := <-turnDone; err != nil {
				t.Fatalf("%s: turn failed: %v", tc, err)
			}

			finalDisk, err := storeB.Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			finalMem, _ := mgrA.SessionSnapshot(sid)
			gotBody := finalDisk.Messages[len(finalDisk.Messages)-1].PlainText()
			if gotBody != "one two" {
				t.Fatalf("%s: merged body = %q; want \"one two\"", tc, gotBody)
			}

			if tc == "pin-control" {
				if finalDisk.ContextUsed != 2345 || finalDisk.ContextWindow != 200000 || !finalDisk.Pinned {
					t.Fatalf("pin-control: disk = %d/%d pinned=%v; want 2345/200000 pinned=true", finalDisk.ContextUsed, finalDisk.ContextWindow, finalDisk.Pinned)
				}
				if finalMem.ContextUsed != 2345 || finalMem.ContextWindow != 200000 {
					t.Fatalf("pin-control: mem = %d/%d; want 2345/200000", finalMem.ContextUsed, finalMem.ContextWindow)
				}
			} else {
				if finalDisk.ContextUsed != 0 || finalDisk.ContextWindow != 0 || finalDisk.ContextEpoch != 2 {
					t.Fatalf("%s: disk = %d/%d epoch=%d; want 0/0 epoch=2", tc, finalDisk.ContextUsed, finalDisk.ContextWindow, finalDisk.ContextEpoch)
				}
				if finalMem.ContextUsed != 0 || finalMem.ContextWindow != 0 || finalMem.ContextEpoch != 2 {
					t.Fatalf("%s: mem = %d/%d epoch=%d; want 0/0 epoch=2", tc, finalMem.ContextUsed, finalMem.ContextWindow, finalMem.ContextEpoch)
				}
			}
		})
	}
}

func TestR18PersistentClaudeCLIIsolatesProcessAcrossContextEpochReset(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}

	cases := []string{"warm-cycle", "cold-cycle", "cold-result-only-id", "control-reuse"}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			baseDir := t.TempDir()
			tmpDir := t.TempDir()
			logFile := filepath.Join(tmpDir, "calls.log")
			gateFile := filepath.Join(tmpDir, "release.gate")
			midReadyFile := filepath.Join(tmpDir, "mid.ready")
			fakeBin := filepath.Join(tmpDir, "fake-claude.sh")

			resultOnly := "0"
			if tc == "cold-result-only-id" {
				resultOnly = "1"
			}

			script := fmt.Sprintf(`#!/bin/sh
PID="$$"
RESUME_ARG=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--resume" ]; then
    shift
    RESUME_ARG="$1"
  fi
  shift
done
SID="$RESUME_ARG"
if [ -z "$SID" ]; then
  SID="proc-$PID"
fi
TURN=0
while IFS= read -r LINE; do
  case "$LINE" in
    *'"type":"user"'*)
      TURN=$((TURN + 1))
      WIRE_SID=$(printf '%%s' "$LINE" | sed -n 's/.*"session_id":"\([^"]*\)".*/\1/p')
      printf '%%s|%%s|%%s|%%s\n' "$PID" "$RESUME_ARG" "$WIRE_SID" "$SID" >> "%s"
      if [ "%s" != "1" ]; then
        printf '{"type":"system","subtype":"init","session_id":"%%s","model":"claude-sonnet-4-6"}\n' "$SID"
      fi
      printf '{"type":"stream_event","event":{"type":"message_start","message":{"usage":{"input_tokens":1234}}}}\n'
      printf '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"one "}}}\n'
      if [ "$TURN" -eq 1 ] && [ ! -f "%s" ]; then
        : > "%s"
        while [ ! -f "%s" ]; do
          sleep 0.01
        done
      fi
      printf '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"two"}}}\n'
      printf '{"type":"result","session_id":"%%s","is_error":false,"usage":{"input_tokens":2345,"output_tokens":10}}\n' "$SID"
      ;;
  esac
done
`, logFile, resultOnly, gateFile, midReadyFile, gateFile)

			if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			storeA := NewSessionStore(baseDir)
			storeB := NewSessionStore(baseDir)
			mgrA := NewManager(nil, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			cb := &ClaudeCLIBackend{
				BinaryPath:       fakeBin,
				GodeBinaryPath:   "/usr/local/bin/gode",
				PersistentStream: true,
			}
			mgrA.RegisterBackend(cb)

			sess := NewDraftSession(ws, "claude_cli", BackendClaudeCLI, "sonnet", ModeAgent, ApprovalAuto)
			sess.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			if tc == "warm-cycle" {
				sess.CLISessionID = "warm-previous"
			}
			if err := storeA.Save(sess); err != nil {
				t.Fatal(err)
			}
			mgrA.PutSession(sess)
			sid := sess.ID

			turn1Done := make(chan error, 1)
			go func() {
				turn1Done <- mgrA.SendPromptWait(context.Background(), sess, "claude_cli", "first", nil)
			}()

			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(midReadyFile); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if _, err := os.Stat(midReadyFile); err != nil {
				t.Fatalf("%s: fake claude did not reach mid-turn gate", tc)
			}
			// Give event loop a brief moment to fold init + usage + "one ".
			time.Sleep(40 * time.Millisecond)

			if err := mgrA.RenameSession(ws, sid, "mid-turn-rename"); err != nil {
				t.Fatalf("%s: mid-turn rename: %v", tc, err)
			}

			if tc != "control-reuse" {
				loadedB, err := storeB.Load(ws, sid)
				if err != nil {
					t.Fatal(err)
				}
				mgrB.PutSession(loadedB)
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) {
					x.BackendID = "other"
					x.BackendKind = BackendOpenAICompat
					x.Model = "other-model"
					x.CLISessionID = ""
				}); err != nil {
					t.Fatalf("%s: switch away: %v", tc, err)
				}
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) {
					x.BackendID = "claude_cli"
					x.BackendKind = BackendClaudeCLI
					x.Model = "sonnet"
					x.CLISessionID = ""
				}); err != nil {
					t.Fatalf("%s: switch back: %v", tc, err)
				}
			}

			if err := os.WriteFile(gateFile, []byte("go"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := <-turn1Done; err != nil {
				t.Fatalf("%s: turn 1 failed: %v", tc, err)
			}

			after1Disk, err := storeB.Load(ws, sid)
			if err != nil {
				t.Fatal(err)
			}
			after1Mem, _ := mgrA.SessionSnapshot(sid)
			if tc != "control-reuse" {
				if after1Disk.CLISessionID != "" || after1Disk.ContextUsed != 0 || after1Disk.ContextEpoch != 2 {
					t.Fatalf("%s: after turn 1 disk = cli:%q used:%d epoch:%d; want empty/0/2", tc, after1Disk.CLISessionID, after1Disk.ContextUsed, after1Disk.ContextEpoch)
				}
				if after1Mem.CLISessionID != "" || after1Mem.ContextUsed != 0 || after1Mem.ContextEpoch != 2 {
					t.Fatalf("%s: after turn 1 mem = cli:%q used:%d epoch:%d; want empty/0/2", tc, after1Mem.CLISessionID, after1Mem.ContextUsed, after1Mem.ContextEpoch)
				}
			}

			// Turn 2 on Window A.
			if err := mgrA.SendPromptWait(context.Background(), sess, "claude_cli", "second", nil); err != nil {
				t.Fatalf("%s: turn 2 failed: %v", tc, err)
			}

			rawLog, err := os.ReadFile(logFile)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
			if len(lines) != 2 {
				t.Fatalf("%s: expected 2 CLI turns logged, got %d: %q", tc, len(lines), string(rawLog))
			}
			f1 := strings.Split(lines[0], "|")
			f2 := strings.Split(lines[1], "|")
			pid1, sid1 := f1[0], f1[3]
			pid2, resume2, wireSID2 := f2[0], f2[1], f2[2]

			if tc == "control-reuse" {
				if pid1 != pid2 {
					t.Fatalf("control-reuse: expected same persistent PID, got %s vs %s", pid1, pid2)
				}
			} else {
				if pid1 == pid2 {
					t.Fatalf("%s: reused stale persistent PID %s after ContextEpoch reset (lines=%q)", tc, pid1, string(rawLog))
				}
				if resume2 != "" || wireSID2 != "" || strings.Contains(lines[1], sid1) {
					t.Fatalf("%s: old CLI session ID %q leaked onto turn 2 wire (resume=%q wireSID=%q line=%q)", tc, sid1, resume2, wireSID2, lines[1])
				}
			}
		})
	}
}

func TestR18DirectToolInvokesBeforeToolWriteBeforeAndAfterApproval(t *testing.T) {
	ws := t.TempDir()
	srcFile := filepath.Join(ws, "value.txt")
	if err := os.WriteFile(srcFile, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.ConfigureLSPs(nil)

	broker := NewApprovalBroker(nil)
	req := TurnRequest{
		SessionID:   "s-p04",
		Mode:        ModeAgent,
		Approval:    ApprovalReview,
		PrimaryRoot: ws,
	}

	// 1. Pre-approval block on editor_edit (simulating branch drift during model wait).
	var preCalls atomic.Int32
	ctxPre := withBeforeToolWriteHook(context.Background(), func(sessionID, toolName string, resolvedPaths []string) error {
		preCalls.Add(1)
		return errors.New("live branch drifted before edit")
	})
	out, isErr, _, _ := executeDirectTool(ctxPre, eng, broker, req, "editor_edit",
		`{"path":"value.txt","old_text":"old","new_text":"edited","save":true}`)
	if !isErr || !strings.Contains(out, "live branch drifted before edit") {
		t.Fatalf("expected pre-write rejection on editor_edit, got out=%q isErr=%v", out, isErr)
	}
	if raw, _ := os.ReadFile(srcFile); string(raw) != "old\n" {
		t.Fatalf("editor_edit mutated file despite beforeToolWrite denial: %q", raw)
	}

	// 2. Post-approval block on workspace_rename_path (simulating branch drift during approval wait).
	var branchSwitched atomic.Bool
	var renameHookCalls atomic.Int32
	ctxPost := withBeforeToolWriteHook(context.Background(), func(sessionID, toolName string, resolvedPaths []string) error {
		renameHookCalls.Add(1)
		if branchSwitched.Load() {
			return errors.New("live branch drifted during approval wait")
		}
		return nil
	})

	type res struct {
		out   string
		isErr bool
	}
	done := make(chan res, 1)
	go func() {
		o, ie, _, _ := executeDirectTool(ctxPost, eng, broker, req, "workspace_rename_path",
			`{"old_path":"value.txt","new_path":"moved.txt"}`)
		done <- res{out: o, isErr: ie}
	}()

	deadline := time.Now().Add(3 * time.Second)
	for broker.Pending("s-p04") == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if broker.Pending("s-p04") == nil {
		t.Fatal("expected workspace_rename_path to block on ApprovalBroker")
	}
	if got := renameHookCalls.Load(); got != 1 {
		t.Fatalf("expected beforeToolWrite called once before approval, got %d", got)
	}

	// Simulate branch switch while approval card is open, then approve!
	branchSwitched.Store(true)
	if !broker.Resolve("s-p04", DecisionAllowOnce) {
		t.Fatal("failed to resolve pending approval")
	}

	got := <-done
	if !got.isErr || !strings.Contains(got.out, "live branch drifted during approval wait") {
		t.Fatalf("expected post-approval beforeToolWrite denial, got out=%q isErr=%v", got.out, got.isErr)
	}
	if calls := renameHookCalls.Load(); calls != 2 {
		t.Fatalf("expected beforeToolWrite called both before AND after approval (2 calls), got %d", calls)
	}
	if raw, err := os.ReadFile(srcFile); err != nil || string(raw) != "old\n" {
		t.Fatalf("source file altered despite post-approval denial: %q (%v)", raw, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "moved.txt")); !os.IsNotExist(err) {
		t.Fatalf("moved.txt created despite post-approval denial: %v", err)
	}
}

// R19 P0-1: Final pre-backend admission MUST enforce both frozen Model and
// ContextEpoch (including explicit 0) across writable AND read-only turns on
// ordinary initial sends (SendPromptForBackendTarget) and managed/delegated
// follow-ups (WithExpectedContextEpoch), rolling back and quarantining once
// with 0 backend invocations when drifted during beforeTurnStartHook.
func TestR19FinalAdmissionEnforcesModelAndContextEpoch(t *testing.T) {
	cases := []struct {
		name      string
		mode      AgentMode
		approval  ApprovalPolicy
		mutate    func(t *testing.T, mgrA, mgrB *Manager, ws, sid string)
		wantEnter bool
	}{
		{
			name:      "stable-control",
			mode:      ModeAgent,
			approval:  ApprovalAuto,
			mutate:    func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {},
			wantEnter: true,
		},
		{
			name:     "external-model-switch",
			mode:     ModeAgent,
			approval: ApprovalAuto,
			mutate: func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.Model = "other-model" }); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:     "external-backend-cycle-A-B-A",
			mode:     ModeAgent,
			approval: ApprovalAuto,
			mutate: func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "B19"; x.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "A19"; x.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:     "readonly-cycle-A-B-A",
			mode:     ModeAsk,
			approval: ApprovalReadOnly,
			mutate: func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "B19"; x.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "A19"; x.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:     "external-usage-reset",
			mode:     ModeAgent,
			approval: ApprovalAuto,
			mutate: func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.ContextUsed = 0; x.ContextWindow = 0 }); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:     "pin-only-control",
			mode:     ModeAgent,
			approval: ApprovalAuto,
			mutate: func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {
				if _, err := mgrB.TogglePinSession(ws, sid); err != nil {
					t.Fatal(err)
				}
			},
			wantEnter: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			storeDir := t.TempDir()
			storeA := NewSessionStore(storeDir)
			storeB := NewSessionStore(storeDir)

			eng, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			mgrA := NewManager(eng, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			beA := &closeTestBackend{id: "A19", ignore: true}
			beB := &closeTestBackend{id: "B19", ignore: true}
			mgrA.RegisterBackend(beA)
			mgrA.RegisterBackend(beB)
			mgrB.RegisterBackend(beA)
			mgrB.RegisterBackend(beB)

			sess := NewDraftSession(ws, "A19", BackendOpenAICompat, "model-two", tc.mode, tc.approval)
			sess.ContextUsed = 500
			sess.ContextWindow = 10000
			sess.Messages = []Message{
				{ID: "u0", Role: "user", Text: "seed", Done: true},
				{ID: "a0", Role: "assistant", Text: "ok", Done: true},
			}
			if err := storeA.Save(sess); err != nil {
				t.Fatal(err)
			}
			mgrA.PutSession(sess)
			loadedB, err := storeB.Load(ws, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			mgrB.PutSession(loadedB)

			mgrA.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
				tc.mutate(t, mgrA, mgrB, ws, sess.ID)
				return nil
			})

			if err := mgrA.SendPromptForBackendTarget(sess, "A19", beA, "model-two", 0, "unique-r19-prompt", nil, false); err != nil {
				t.Fatalf("SendPromptForBackendTarget unexpected sync error: %v", err)
			}
			<-mgrA.SessionExitChan(sess.ID)

			gotRuns := beA.runCount.Load()
			if tc.wantEnter {
				if gotRuns != 1 {
					t.Fatalf("%s: backend runCount = %d, want 1", tc.name, gotRuns)
				}
				if pend := mgrA.PendingReconfirmEntries(sess.ID); len(pend) != 0 {
					t.Fatalf("%s: unexpected pending reconfirm entries: %+v", tc.name, pend)
				}
			} else {
				if gotRuns != 0 {
					t.Fatalf("%s: drifted turn entered backend %d times, want 0", tc.name, gotRuns)
				}
				pend := mgrA.PendingReconfirmEntries(sess.ID)
				if len(pend) != 1 || pend[0].Text != "unique-r19-prompt" {
					t.Fatalf("%s: expected 1 quarantined prompt, got %+v", tc.name, pend)
				}
			}
		})
	}

	t.Run("WithExpectedContextEpoch-explicit-zero-and-cycle", func(t *testing.T) {
		ws := t.TempDir()
		storeDir := t.TempDir()
		storeA := NewSessionStore(storeDir)
		storeB := NewSessionStore(storeDir)

		eng, err := engine.New(ws, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		mgrA := NewManager(eng, storeA, nil)
		defer mgrA.Close()
		mgrB := NewManager(nil, storeB, nil)
		defer mgrB.Close()

		beA := &closeTestBackend{id: "A19"}
		beB := &closeTestBackend{id: "B19"}
		mgrA.RegisterBackend(beA)
		mgrA.RegisterBackend(beB)
		mgrB.RegisterBackend(beA)
		mgrB.RegisterBackend(beB)

		sess := NewDraftSession(ws, "A19", BackendOpenAICompat, "model-two", ModeAgent, ApprovalAuto)
		sess.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
		if err := storeA.Save(sess); err != nil {
			t.Fatal(err)
		}
		mgrA.PutSession(sess)
		loadedB, err := storeB.Load(ws, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		mgrB.PutSession(loadedB)

		mgrA.SetBeforeTurnStartHook(func(adm TurnStartAdmission) error {
			_ = mgrB.UpdateSessionErr(sess.ID, func(x *Session) { x.BackendID = "B19"; x.Model = "model-two" })
			_ = mgrB.UpdateSessionErr(sess.ID, func(x *Session) { x.BackendID = "A19"; x.Model = "model-two" })
			return nil
		})

		ctx := WithExpectedContextEpoch(WithExpectedBackendID(WithExpectedModel(WithExpectedBackendInst(context.Background(), beA), "model-two"), "A19"), 0)
		err = mgrA.SendPromptWait(ctx, sess, "A19", "delegated-followup-r19", nil)
		if !errors.Is(err, ErrSessionPolicyDrift) || !IsPreBackendRejection(err) {
			t.Fatalf("expected WrapPreBackendRejection(ErrSessionPolicyDrift), got %v", err)
		}
		if beA.runCount.Load() != 0 {
			t.Fatalf("expected 0 backend invocations after cycle, got %d", beA.runCount.Load())
		}
		if pend := mgrA.PendingReconfirmEntries(sess.ID); len(pend) != 1 || pend[0].Text != "delegated-followup-r19" {
			t.Fatalf("expected 1 quarantined entry, got %+v", pend)
		}
	})
}

// R19 P0-2: Active turn tools (both direct auto-edit and review post-approval
// rename) MUST be rejected when the local window switches model, cycles
// backend A->B->A, or replaces the backend instance under the same ID, while
// stable and pin-only turns still succeed.
func TestR19ActiveTurnToolWriteRejectsLocalRouteAndInstanceReset(t *testing.T) {
	cases := []struct {
		name       string
		approval   ApprovalPolicy
		toolName   string
		toolArgs   string
		mutate     func(t *testing.T, mgr *Manager, sid string, replacement Backend)
		wantMutate bool
	}{
		{
			name:       "stable-edit",
			approval:   ApprovalAuto,
			toolName:   "editor_edit",
			toolArgs:   `{"path":"value.txt","old_text":"old","new_text":"updated","save":true}`,
			mutate:     func(t *testing.T, mgr *Manager, sid string, replacement Backend) {},
			wantMutate: true,
		},
		{
			name:     "pin-only-edit",
			approval: ApprovalAuto,
			toolName: "editor_edit",
			toolArgs: `{"path":"value.txt","old_text":"old","new_text":"updated","save":true}`,
			mutate: func(t *testing.T, mgr *Manager, sid string, replacement Backend) {
				if err := mgr.UpdateSessionErr(sid, func(x *Session) { x.Pinned = !x.Pinned }); err != nil {
					t.Fatal(err)
				}
			},
			wantMutate: true,
		},
		{
			name:     "local-model-switch-edit",
			approval: ApprovalAuto,
			toolName: "editor_edit",
			toolArgs: `{"path":"value.txt","old_text":"old","new_text":"updated","save":true}`,
			mutate: func(t *testing.T, mgr *Manager, sid string, replacement Backend) {
				if err := mgr.UpdateSessionErr(sid, func(x *Session) { x.Model = "other-model" }); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:     "local-cycle-A-B-A-edit",
			approval: ApprovalAuto,
			toolName: "editor_edit",
			toolArgs: `{"path":"value.txt","old_text":"old","new_text":"updated","save":true}`,
			mutate: func(t *testing.T, mgr *Manager, sid string, replacement Backend) {
				if err := mgr.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "B19"; x.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
				if err := mgr.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "A19"; x.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:     "same-id-instance-reinstall-edit",
			approval: ApprovalAuto,
			toolName: "editor_edit",
			toolArgs: `{"path":"value.txt","old_text":"old","new_text":"updated","save":true}`,
			mutate: func(t *testing.T, mgr *Manager, sid string, replacement Backend) {
				mgr.RegisterBackend(replacement)
			},
		},
		{
			name:     "local-model-switch-during-rename-approval",
			approval: ApprovalReview,
			toolName: "workspace_rename_path",
			toolArgs: `{"old_path":"value.txt","new_path":"moved.txt"}`,
			mutate: func(t *testing.T, mgr *Manager, sid string, replacement Backend) {
				if err := mgr.UpdateSessionErr(sid, func(x *Session) { x.Model = "other-model" }); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:     "local-cycle-during-rename-approval",
			approval: ApprovalReview,
			toolName: "workspace_rename_path",
			toolArgs: `{"old_path":"value.txt","new_path":"moved.txt"}`,
			mutate: func(t *testing.T, mgr *Manager, sid string, replacement Backend) {
				if err := mgr.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "B19"; x.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
				if err := mgr.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "A19"; x.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:       "stable-rename-approval-control",
			approval:   ApprovalReview,
			toolName:   "workspace_rename_path",
			toolArgs:   `{"old_path":"value.txt","new_path":"moved.txt"}`,
			mutate:     func(t *testing.T, mgr *Manager, sid string, replacement Backend) {},
			wantMutate: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			valPath := filepath.Join(ws, "value.txt")
			if err := os.WriteFile(valPath, []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			eng, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			mgr := NewManager(eng, NewSessionStore(t.TempDir()), nil)
			defer mgr.Close()
			broker := mgr.Broker()

			entered := make(chan struct{})
			release := make(chan struct{})
			var lastToolErr atomic.Bool
			var beA *toolCallTestBackend
			beA = &toolCallTestBackend{
				id: "A19",
				run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
					if tc.approval == ApprovalAuto {
						close(entered)
						<-release
					}
					_, isErr, _, _ := executeDirectTool(ctx, eng, broker, req, tc.toolName, tc.toolArgs)
					lastToolErr.Store(isErr)
					emit(Event{Kind: EventDone})
					return nil
				},
			}
			beB := &closeTestBackend{id: "B19", ignore: true}
			replacementA := &closeTestBackend{id: "A19", ignore: true}
			mgr.RegisterBackend(beA)
			mgr.RegisterBackend(beB)

			sess := NewDraftSession(ws, "A19", BackendOpenAICompat, "model-two", ModeAgent, tc.approval)
			mgr.PutSession(sess)

			if err := mgr.SendPrompt(sess, "A19", "do tool op", nil, false); err != nil {
				t.Fatalf("SendPrompt: %v", err)
			}

			if tc.approval == ApprovalAuto {
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("backend did not enter RunTurn")
				}
				tc.mutate(t, mgr, sess.ID, replacementA)
				close(release)
			} else {
				deadline := time.Now().Add(5 * time.Second)
				for broker.Pending(sess.ID) == nil && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if broker.Pending(sess.ID) == nil {
					t.Fatal("expected pending approval card")
				}
				tc.mutate(t, mgr, sess.ID, replacementA)
				if !broker.Resolve(sess.ID, DecisionAllowOnce) {
					t.Fatal("failed to resolve pending approval")
				}
			}
			<-mgr.SessionExitChan(sess.ID)

			if tc.toolName == "editor_edit" {
				raw, err := os.ReadFile(valPath)
				if err != nil {
					t.Fatal(err)
				}
				want := "old\n"
				if tc.wantMutate {
					want = "updated\n"
				}
				if string(raw) != want {
					t.Fatalf("%s: value.txt = %q, want %q (toolErr=%v)", tc.name, string(raw), want, lastToolErr.Load())
				}
			} else {
				_, movedErr := os.Stat(filepath.Join(ws, "moved.txt"))
				if tc.wantMutate {
					if movedErr != nil {
						t.Fatalf("%s: expected moved.txt to exist, err=%v", tc.name, movedErr)
					}
				} else {
					if !os.IsNotExist(movedErr) {
						t.Fatalf("%s: moved.txt unexpectedly created despite route reset", tc.name)
					}
					if raw, err := os.ReadFile(valPath); err != nil || string(raw) != "old\n" {
						t.Fatalf("%s: value.txt altered: %q (%v)", tc.name, string(raw), err)
					}
				}
			}
		})
	}
}

type toolCallTestBackend struct {
	id  string
	run func(ctx context.Context, req TurnRequest, emit func(Event)) error
}

func (b *toolCallTestBackend) ID() string                        { return b.id }
func (b *toolCallTestBackend) Name() string                      { return b.id }
func (b *toolCallTestBackend) Kind() BackendKind                 { return BackendOpenAICompat }
func (b *toolCallTestBackend) Capabilities() BackendCapabilities { return BackendCapabilities{} }
func (b *toolCallTestBackend) RunTurn(ctx context.Context, req TurnRequest, emit func(Event)) error {
	return b.run(ctx, req, emit)
}

// TestR19ACPHelperProcess implements a tiny JSON-RPC ACP server process whose
// sessionId encodes its OS PID and logs every session/prompt sessionId to
// GODE_R19_ACP_LOG.
func TestR19ACPHelperProcess(t *testing.T) {
	if os.Getenv("GODE_R19_ACP_HELPER") != "1" {
		return
	}
	logPath := os.Getenv("GODE_R19_ACP_LOG")
	sid := fmt.Sprintf("r19-acp-%d", os.Getpid())

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(os.Stdout)
	writeMsg := func(v any) { _ = enc.Encode(v) }

	for in.Scan() {
		line := strings.TrimSpace(in.Text())
		if line == "" {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "r19-acp", "version": "1.0"},
				},
			})
		case "session/new":
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  map[string]any{"sessionId": sid},
			})
		case "session/set_mode", "session/set_config_option", "session/set_model":
			writeMsg(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
		case "session/prompt":
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			if logPath != "" {
				f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
				if err == nil {
					_, _ = fmt.Fprintln(f, p.SessionID)
					_ = f.Close()
				}
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": p.SessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "ok"},
					},
				},
			})
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
		}
	}
	os.Exit(0)
}

// R19 P1-3: Persistent ACPBackend sessions MUST drop their old external process
// and allocate a fresh sessionId after explicit ContextEpoch resets (local or
// cross-window backend cycle or usage/session clear), while preserving session
// continuity when context is unchanged or only Pinned changes.
func TestR19ACPPersistentSessionIsolatesAcrossContextEpochReset(t *testing.T) {
	cases := []struct {
		name      string
		reset     func(t *testing.T, mgrA, mgrB *Manager, ws, sid string)
		wantFresh bool
	}{
		{
			name:      "stable-control",
			reset:     func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {},
			wantFresh: false,
		},
		{
			name: "pin-only-control",
			reset: func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {
				if _, err := mgrB.TogglePinSession(ws, sid); err != nil {
					t.Fatal(err)
				}
			},
			wantFresh: false,
		},
		{
			name: "local-cycle-reset",
			reset: func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {
				if err := mgrA.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "other"; x.BackendKind = BackendOpenAICompat }); err != nil {
					t.Fatal(err)
				}
				if err := mgrA.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "acp:r19"; x.BackendKind = BackendACP }); err != nil {
					t.Fatal(err)
				}
			},
			wantFresh: true,
		},
		{
			name: "foreign-cycle-reset",
			reset: func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "other"; x.BackendKind = BackendOpenAICompat }); err != nil {
					t.Fatal(err)
				}
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "acp:r19"; x.BackendKind = BackendACP }); err != nil {
					t.Fatal(err)
				}
			},
			wantFresh: true,
		},
		{
			name: "explicit-cli-session-clear",
			reset: func(t *testing.T, mgrA, mgrB *Manager, ws, sid string) {
				if err := mgrA.UpdateSessionErr(sid, func(x *Session) { x.CLISessionID = "" }); err != nil {
					t.Fatal(err)
				}
			},
			wantFresh: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			storeDir := t.TempDir()
			logPath := filepath.Join(t.TempDir(), "acp.log")

			eng, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			storeA := NewSessionStore(storeDir)
			storeB := NewSessionStore(storeDir)
			mgrA := NewManager(eng, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			acpBe := &ACPBackend{
				Info: DiscoveredACP{
					ID:      "acp:r19",
					Name:    "R19 ACP",
					Path:    os.Args[0],
					Args:    []string{"-test.run=^TestR19ACPHelperProcess$"},
					Env:     map[string]string{"GODE_R19_ACP_HELPER": "1", "GODE_R19_ACP_LOG": logPath},
					Enabled: true,
				},
				Broker: mgrA.Broker(),
			}
			defer acpBe.Close()
			otherBe := &closeTestBackend{id: "other", ignore: true}
			mgrA.RegisterBackend(acpBe)
			mgrA.RegisterBackend(otherBe)
			mgrB.RegisterBackend(acpBe)
			mgrB.RegisterBackend(otherBe)

			sess := NewDraftSession(ws, "acp:r19", BackendACP, "", ModeAgent, ApprovalAuto)
			mgrA.PutSession(sess)

			// Turn 1 via async SendPrompt (keeps persistent ACP process alive).
			if err := mgrA.SendPrompt(sess, "acp:r19", "turn-1", nil, false); err != nil {
				t.Fatalf("turn 1 SendPrompt: %v", err)
			}
			<-mgrA.SessionExitChan(sess.ID)
			snap1, ok := mgrA.SessionSnapshot(sess.ID)
			if !ok || snap1.CLISessionID == "" {
				t.Fatalf("turn 1 did not record ACP session ID: %+v", snap1)
			}

			loadedB, err := storeB.Load(ws, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			mgrB.PutSession(loadedB)

			tc.reset(t, mgrA, mgrB, ws, sess.ID)

			// Reload authoritative session state into mgrA when foreign window mutated disk.
			if tc.name == "foreign-cycle-reset" || tc.name == "pin-only-control" {
				reloaded, err := storeA.Load(ws, sess.ID)
				if err != nil {
					t.Fatal(err)
				}
				mgrA.PutSession(reloaded)
				sess = reloaded
			}

			// Turn 2 via async SendPrompt.
			if err := mgrA.SendPrompt(sess, "acp:r19", "turn-2", nil, false); err != nil {
				t.Fatalf("turn 2 SendPrompt: %v", err)
			}
			<-mgrA.SessionExitChan(sess.ID)

			rawLog, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("read acp log: %v", err)
			}
			lines := strings.Fields(strings.TrimSpace(string(rawLog)))
			if len(lines) != 2 {
				t.Fatalf("%s: expected 2 prompt calls in log, got %v", tc.name, lines)
			}
			if tc.wantFresh {
				if lines[0] == lines[1] {
					t.Fatalf("%s: reused old ACP sessionId %q after ContextEpoch reset (log=%v)", tc.name, lines[0], lines)
				}
			} else {
				if lines[0] != lines[1] {
					t.Fatalf("%s: expected continuous ACP sessionId %q, got %q", tc.name, lines[0], lines[1])
				}
			}
		})
	}
}

// R20 P0-1: Read-only tools and subsequent HTTP continuations inside an active
// OpenAICompatBackend turn MUST verify the frozen TurnRoute unconditionally
// (even when ModeAsk or tool.ReadOnly==true) so switching backend, model,
// ContextEpoch, or replacing same-ID instance blocks new file bytes from ever
// being sent to the old endpoint while pin-only metadata updates succeed.
func TestR20ReadOnlyToolAndHTTPContinuationBlockedAfterRouteChange(t *testing.T) {
	cases := []struct {
		name      string
		mode      AgentMode
		mutate    func(t *testing.T, mgrA, mgrB *Manager, ws, sid string, replA Backend)
		wantCalls int32
		wantLeak  bool
	}{
		{
			name:      "pin-control",
			mode:      ModeAgent,
			mutate:    func(t *testing.T, mgrA, _ *Manager, ws, sid string, _ Backend) { _, _ = mgrA.TogglePinSession(ws, sid) },
			wantCalls: 2,
			wantLeak:  true,
		},
		{
			name: "local-switch",
			mode: ModeAgent,
			mutate: func(t *testing.T, mgrA, _ *Manager, _, sid string, _ Backend) {
				if err := mgrA.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "B20"; x.Model = "m2" }); err != nil {
					t.Fatal(err)
				}
			},
			wantCalls: 1,
		},
		{
			name: "foreign-switch-ask",
			mode: ModeAsk,
			mutate: func(t *testing.T, _, mgrB *Manager, ws, sid string, _ Backend) {
				if loaded, err := mgrB.store.Load(ws, sid); err == nil {
					mgrB.PutSession(loaded)
				}
				if err := mgrB.UpdateSessionErr(sid, func(x *Session) { x.BackendID = "B20"; x.Model = "m2" }); err != nil {
					t.Fatal(err)
				}
			},
			wantCalls: 1,
		},
		{
			name: "model-change",
			mode: ModeAgent,
			mutate: func(t *testing.T, mgrA, _ *Manager, _, sid string, _ Backend) {
				if err := mgrA.UpdateSessionErr(sid, func(x *Session) { x.Model = "m-other" }); err != nil {
					t.Fatal(err)
				}
			},
			wantCalls: 1,
		},
		{
			name: "same-id-replace",
			mode: ModeAgent,
			mutate: func(t *testing.T, mgrA, _ *Manager, _, _ string, replA Backend) {
				mgrA.RegisterBackend(replA)
			},
			wantCalls: 1,
		},
		{
			name: "delete-session",
			mode: ModeAgent,
			mutate: func(t *testing.T, _, mgrB *Manager, ws, sid string, _ Backend) {
				if err := mgrB.DeleteSession(ws, sid); err != nil {
					t.Fatal(err)
				}
			},
			wantCalls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			extraPath := filepath.Join(ws, "extra.txt")
			if err := os.WriteFile(extraPath, []byte("initial-20\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			eng, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			storeDir := t.TempDir()
			storeA := NewSessionStore(storeDir)
			storeB := NewSessionStore(storeDir)
			mgrA := NewManager(eng, storeA, nil)
			defer mgrA.Close()
			mgrB := NewManager(nil, storeB, nil)
			defer mgrB.Close()

			entered := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			doRelease := func() { releaseOnce.Do(func() { close(release) }) }
			defer doRelease()
			var calls atomic.Int32
			var leaked atomic.Bool
			beA := &OpenAICompatBackend{
				Preset: config.AIProviderPreset{
					ID: "A20", Name: "A20", BaseURL: "http://a20.example.invalid/v1", Model: "m2",
				},
				Service: eng,
				Broker:  mgrA.Broker(),
				HTTPClient: &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						body, _ := io.ReadAll(r.Body)
						if strings.Contains(string(body), "secret-new-bytes-20") {
							leaked.Store(true)
						}
						step := calls.Add(1)
						if step == 1 {
							close(entered)
							<-release
							return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"rd1","type":"function","function":{"name":"editor_read","arguments":"{\"path\":\"extra.txt\"}"}}]},"finish_reason":"tool_calls"}]}`), nil
						}
						return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
					}),
				},
			}
			beB := &closeTestBackend{id: "B20", ignore: true}
			replA := &closeTestBackend{id: "A20", ignore: true}
			mgrA.RegisterBackend(beA)
			mgrA.RegisterBackend(beB)
			mgrB.RegisterBackend(beA)
			mgrB.RegisterBackend(beB)

			sess := NewDraftSession(ws, "A20", BackendOpenAICompat, "m2", tc.mode, ApprovalAuto)
			if err := storeA.Save(sess); err != nil {
				t.Fatal(err)
			}
			mgrA.PutSession(sess)
			if loaded, err := storeB.Load(ws, sess.ID); err == nil {
				mgrB.PutSession(loaded)
			}

			if err := mgrA.SendPrompt(sess, "A20", "read file", nil, false); err != nil {
				t.Fatalf("SendPrompt: %v", err)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("first HTTP request did not arrive")
			}

			tc.mutate(t, mgrA, mgrB, ws, sess.ID, replA)
			if err := os.WriteFile(extraPath, []byte("secret-new-bytes-20\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			doRelease()
			<-mgrA.SessionExitChan(sess.ID)

			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("%s: requestsA=%d, want %d", tc.name, got, tc.wantCalls)
			}
			if leaked.Load() != tc.wantLeak {
				t.Fatalf("%s: leaked=%v, want %v", tc.name, leaked.Load(), tc.wantLeak)
			}
		})
	}
}

// R20 P0-2 & P1-2: Two-phase SteeredBatch MUST verify frozen route right before
// RoundTrip (never leaking drained follow-ups to a stale backend after switch
// or stop) and CancelAndTakeQueuedClassified MUST recover unsent pending steer
// prompts without polluting persisted conversation history.
func TestR20DrainedSteerTwoPhaseBlockedBeforeTransportOnSwitchAndStop(t *testing.T) {
	for _, mode := range []string{"switch", "stop"} {
		t.Run(mode, func(t *testing.T) {
			ws := t.TempDir()
			eng, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			store := NewSessionStore(t.TempDir())
			mgr := NewManager(eng, store, nil)
			defer mgr.Close()

			imgPath := filepath.Join(ws, "big.png")
			pngBytes := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte(strings.Repeat("A", 2<<20))...)
			if err := os.WriteFile(imgPath, pngBytes, 0o644); err != nil {
				t.Fatal(err)
			}

			entered := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			doRelease := func() { releaseOnce.Do(func() { close(release) }) }
			defer doRelease()
			var callsA atomic.Int32
			var leakedFollowUp atomic.Bool
			beA := &OpenAICompatBackend{
				Preset: config.AIProviderPreset{
					ID: "A20s", Name: "A20s", BaseURL: "http://a20s.example.invalid/v1", Model: "m2",
				},
				Service: eng,
				Broker:  mgr.Broker(),
				HTTPClient: &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						body, _ := io.ReadAll(r.Body)
						if strings.Contains(string(body), "r20-steer-secret") {
							leakedFollowUp.Store(true)
						}
						step := callsA.Add(1)
						if step == 1 {
							close(entered)
							<-release
						}
						return sseResponse(`{"choices":[{"delta":{"content":"reply-1"},"finish_reason":"stop"}]}`), nil
					}),
				},
			}
			var bSawSteer atomic.Bool
			beB := &OpenAICompatBackend{
				Preset: config.AIProviderPreset{
					ID: "B20s", Name: "B20s", BaseURL: "http://b20s.example.invalid/v1", Model: "m2",
				},
				Service: eng,
				Broker:  mgr.Broker(),
				HTTPClient: &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						body, _ := io.ReadAll(r.Body)
						if strings.Contains(string(body), "r20-steer-secret") {
							bSawSteer.Store(true)
						}
						return sseResponse(`{"choices":[{"delta":{"content":"reply-B"},"finish_reason":"stop"}]}`), nil
					}),
				},
			}
			mgr.RegisterBackend(beA)
			mgr.RegisterBackend(beB)

			sess := NewDraftSession(ws, "A20s", BackendOpenAICompat, "m2", ModeAgent, ApprovalAuto)
			mgr.PutSession(sess)

			if err := mgr.SendPrompt(sess, "A20s", "first turn", nil, false); err != nil {
				t.Fatal(err)
			}
			<-entered
			if !mgr.QueueFollowUp(sess.ID, "r20-steer-secret", ContextAttachment{
				Kind: "image", Label: "big.png", Path: imgPath, MimeType: "image/png",
			}) {
				t.Fatal("QueueFollowUp returned false")
			}

			doRelease()
			dl := time.Now().Add(5 * time.Second)
			for time.Now().Before(dl) && len(mgr.QueuedPrompts(sess.ID)) > 0 && mgr.IsRunning(sess.ID) {
				time.Sleep(time.Millisecond)
			}
			if mode == "switch" {
				_ = mgr.UpdateSessionErr(sess.ID, func(x *Session) { x.BackendID = "B20s" })
			} else {
				_, _ = mgr.CancelAndTakeQueuedClassified(sess.ID)
			}
			<-mgr.SessionExitChan(sess.ID)

			if callsA.Load() == 1 && leakedFollowUp.Load() {
				t.Fatalf("%s: drained steer leaked to A", mode)
			}
			if callsA.Load() == 1 {
				if mode == "stop" {
					if err := mgr.UpdateSessionErr(sess.ID, func(x *Session) { x.BackendID = "B20s" }); err != nil {
						t.Fatal(err)
					}
				}
				snap, _ := mgr.SessionSnapshot(sess.ID)
				for _, m := range snap.Messages {
					if strings.Contains(m.Text, "r20-steer-secret") {
						t.Fatalf("%s: unsent steer prompt leaked into session history: %+v", mode, snap.Messages)
					}
				}
				if err := mgr.SendPrompt(sess, "B20s", "unrelated-next", nil, false); err != nil {
					t.Fatal(err)
				}
				<-mgr.SessionExitChan(sess.ID)
				if bSawSteer.Load() {
					t.Fatalf("%s: unsent steer prompt was replayed to B in history", mode)
				}
			}
		})
	}
}

// R20 P0-3: ApprovalBroker.InvalidateSessionAuthority MUST atomically revoke
// category-level sessionApproved grants AND invalidate waiting approval cards
// across backend switch, model change, same-ID instance replacement, and
// ContextEpoch cycle. Resolving a stale waiting card consumes it (returns true)
// as DecisionDeny, blocks the old write & HTTP continuation, and never grants
// category approval to the new route.
func TestR20CategoryApprovalAndWaitingCardInvalidatedAcrossRouteChanges(t *testing.T) {
	for _, tc := range []string{"stable", "pin", "switch", "model", "cycle", "reinstall", "waiting-switch", "waiting-cycle"} {
		t.Run(tc, func(t *testing.T) {
			ws1 := t.TempDir()
			ws2 := filepath.Join(t.TempDir(), "sibling")
			if err := os.MkdirAll(ws2, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{"first.txt", "second.txt"} {
				if err := os.WriteFile(filepath.Join(ws2, f), []byte("old\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			eng, err := engine.New(ws1, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)
			second, _, err := eng.AddWorkspaceRoot(ws2)
			if err != nil {
				t.Fatal(err)
			}
			first := eng.WorkspaceRoots()[0]

			mgr := NewManager(eng, NewSessionStore(t.TempDir()), nil)
			defer mgr.Close()

			makeBackend := func(bid string) *OpenAICompatBackend {
				var turnNum atomic.Int32
				return &OpenAICompatBackend{
					Preset: config.AIProviderPreset{
						ID: bid, Name: bid, BaseURL: "http://" + bid + ".example.invalid/v1", Model: "m2",
					},
					Service: eng,
					Broker:  mgr.Broker(),
					HTTPClient: &http.Client{
						Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
							bodyBytes, _ := io.ReadAll(r.Body)
							body := string(bodyBytes)
							var payload struct {
								Messages []struct {
									Role    string `json:"role"`
									Content any    `json:"content"`
								} `json:"messages"`
							}
							_ = json.Unmarshal(bodyBytes, &payload)
							if len(payload.Messages) > 0 && payload.Messages[len(payload.Messages)-1].Role == "tool" {
								return sseResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
							}
							file := "first.txt"
							if strings.Contains(body, "second-edit") || turnNum.Add(1) > 1 {
								file = "second.txt"
							}
							args, _ := json.Marshal(map[string]any{
								"path":     second.Name + "/" + file,
								"old_text": "old",
								"new_text": "edited-" + bid,
								"save":     true,
							})
							argStr, _ := json.Marshal(string(args))
							return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"ed1","type":"function","function":{"name":"editor_edit","arguments":` + string(argStr) + `}}]},"finish_reason":"tool_calls"}]}`), nil
						}),
					},
				}
			}

			beA := makeBackend("from20")
			beB := makeBackend("to20")
			mgr.RegisterBackend(beA)
			mgr.RegisterBackend(beB)

			sess := NewDraftSession(ws1, "from20", BackendOpenAICompat, "m2", ModeAgent, ApprovalReview)
			sess.ScopeRoot = first.Name
			mgr.PutSession(sess)

			mutate := func() {
				switch tc {
				case "stable":
				case "pin":
					_, _ = mgr.TogglePinSession(ws1, sess.ID)
				case "model":
					_ = mgr.UpdateSessionErr(sess.ID, func(x *Session) { x.Model = "m-changed" })
				case "reinstall":
					mgr.RegisterBackend(makeBackend("from20"))
				case "switch", "waiting-switch":
					_ = mgr.UpdateSessionErr(sess.ID, func(x *Session) { x.BackendID = "to20" })
				case "cycle", "waiting-cycle":
					_ = mgr.UpdateSessionErr(sess.ID, func(x *Session) { x.BackendID = "to20" })
					_ = mgr.UpdateSessionErr(sess.ID, func(x *Session) { x.BackendID = "from20" })
				}
			}

			if err := mgr.SendPrompt(sess, "from20", "first-edit", nil, false); err != nil {
				t.Fatal(err)
			}
			var pending *PendingApproval
			for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); {
				if pending = mgr.PendingApproval(sess.ID); pending != nil {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			if pending == nil {
				t.Fatal("expected first approval card")
			}

			waiting := strings.HasPrefix(tc, "waiting-")
			if waiting {
				mutate()
			}
			resolved := mgr.ResolveApprovalRequest(pending, DecisionAllowSession)
			if waiting {
				if resolved {
					t.Fatalf("%s: expected stale waiting DecisionAllowSession to return false", tc)
				}
				if mgr.PendingApproval(sess.ID) != nil {
					t.Fatalf("%s: stale waiting card was not consumed", tc)
				}
			} else if !resolved {
				t.Fatalf("%s: ResolveApprovalRequest(DecisionAllowSession) returned false", tc)
			}
			<-mgr.SessionExitChan(sess.ID)
			if !waiting {
				mutate()
			}

			snap, _ := mgr.SessionSnapshot(sess.ID)
			if err := mgr.SendPrompt(sess, snap.BackendID, "second-edit", nil, false); err != nil {
				t.Fatal(err)
			}
			var secondCard *PendingApproval
			for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl) && mgr.IsRunning(sess.ID); {
				if secondCard = mgr.PendingApproval(sess.ID); secondCard != nil {
					mgr.ResolveApprovalRequest(secondCard, DecisionDeny)
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			<-mgr.SessionExitChan(sess.ID)

			b1, _ := os.ReadFile(filepath.Join(ws2, "first.txt"))
			b2, _ := os.ReadFile(filepath.Join(ws2, "second.txt"))
			if tc == "stable" || tc == "pin" {
				if secondCard != nil || string(b2) != "edited-from20\n" {
					t.Fatalf("%s: expected valid category grant reuse, got secondCard=%v b2=%q", tc, secondCard != nil, string(b2))
				}
				return
			}
			if waiting && string(b1) != "old\n" {
				t.Fatalf("%s: stale waiting approval wrote first.txt=%q", tc, string(b1))
			}
			if secondCard == nil || string(b2) != "old\n" {
				t.Fatalf("%s: expected fresh approval card & untouched second.txt, got secondCard=%v b2=%q", tc, secondCard != nil, string(b2))
			}
		})
	}
}

// R20 P1-1: Concurrent UpdateSessionErr + stale-ContextEpoch SendPromptForBackendTarget
// MUST reject every stale submission with 0 backend calls and 0 Go DATA RACE.
func TestR20ConcurrentContextEpochConflictRaceFree(t *testing.T) {
	ws := t.TempDir()
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	be := &closeTestBackend{id: "be20", ignore: true}
	mgr.RegisterBackend(be)

	sess := NewDraftSession(ws, "be20", BackendOpenAICompat, "m0", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)
	if err := mgr.UpdateSessionErr(sess.ID, func(x *Session) { x.Model = "m1" }); err != nil {
		t.Fatal(err)
	}
	staleEpoch := uint64(0)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 150; i++ {
			_ = mgr.UpdateSessionErr(sess.ID, func(x *Session) {
				x.Model = fmt.Sprintf("m-%d", i)
			})
		}
	}()
	var refused atomic.Int32
	go func() {
		defer wg.Done()
		for i := 0; i < 150; i++ {
			err := mgr.SendPromptForBackendTarget(sess, "be20", be, "m0", staleEpoch, "stale", nil, false)
			if err != nil {
				refused.Add(1)
			}
		}
	}()
	wg.Wait()

	if be.runCount.Load() != 0 {
		t.Fatalf("expected 0 backend calls on stale ContextEpoch, got %d", be.runCount.Load())
	}
	if refused.Load() != 150 {
		t.Fatalf("expected 150 refused calls, got %d", refused.Load())
	}
}

// R20 P1-4: Advancing ContextEpoch (e.g. model switch or usage reset) MUST clear
// CLISessionID / CLISessionEpoch so ACP session/load and Claude --resume never
// resurrect an obsolete external session ID across context resets.
func TestR20CLISessionEpochClearedOnModelAndUsageReset(t *testing.T) {
	ws := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()

	mgr.RegisterBackend(&closeTestBackend{id: "be20cli", ignore: true})
	sess := NewDraftSession(ws, "be20cli", BackendClaudeCLI, "sonnet", ModeAgent, ApprovalAuto)
	sess.CLISessionID = "cli-old-1"
	sess.CLISessionEpoch = 0
	sess.ContextEpoch = 0
	sess.InputTokens = 1234
	mgr.PutSession(sess)

	if err := mgr.UpdateSessionErr(sess.ID, func(x *Session) { x.Model = "opus" }); err != nil {
		t.Fatal(err)
	}
	snap, ok := mgr.SessionSnapshot(sess.ID)
	if !ok {
		t.Fatal("missing session")
	}
	if snap.ContextEpoch != 1 || snap.CLISessionID != "" || snap.CLISessionEpoch != 0 {
		t.Fatalf("after model switch: epoch=%d cliID=%q cliEpoch=%d", snap.ContextEpoch, snap.CLISessionID, snap.CLISessionEpoch)
	}

	if err := mgr.UpdateSessionErr(sess.ID, func(x *Session) {
		x.CLISessionID = "cli-new-2"
		x.CLISessionEpoch = x.ContextEpoch
		x.InputTokens = 567
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.UpdateSessionErr(sess.ID, func(x *Session) {
		x.InputTokens = 0
		x.ContextEpoch++
	}); err != nil {
		t.Fatal(err)
	}
	snap2, _ := mgr.SessionSnapshot(sess.ID)
	if snap2.ContextEpoch != 2 || snap2.CLISessionID != "" || snap2.CLISessionEpoch != 0 {
		t.Fatalf("after usage reset: epoch=%d cliID=%q cliEpoch=%d", snap2.ContextEpoch, snap2.CLISessionID, snap2.CLISessionEpoch)
	}
}
