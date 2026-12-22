package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gode/internal/config"
	"gode/internal/engine"
)

func TestOpenAIMidTurnToolBoundarySteeringWithoutInterrupt(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	var (
		mu             sync.Mutex
		stepCalls      int
		step2Messages  []map[string]any
		step1Entered   = make(chan struct{})
		releaseStep1Ch = make(chan struct{})
	)

	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rawBody, _ := io.ReadAll(r.Body)
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.Unmarshal(rawBody, &body)

		mu.Lock()
		stepCalls++
		callNo := stepCalls
		if callNo == 2 {
			step2Messages = body.Messages
		}
		mu.Unlock()

		if callNo == 1 {
			// Signal test that Turn 1 is actively executing, then wait until
			// the test submits mid-turn follow-up messages.
			close(step1Entered)
			<-releaseStep1Ch
			return sseResponse(
				`{"choices":[{"delta":{"content":"先查看目录结构。"}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"workspace_files","arguments":"{}"}}]}}]}`,
				`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			), nil
		}

		return sseResponse(
			`{"choices":[{"delta":{"content":"已收到补充要求，将超时改为 30s 并补齐单测。"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		), nil
	})

	store := NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
	mgr := NewManager(eng, store, nil)
	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset: config.AIProviderPreset{
			ID:       "openai",
			Name:     "Fake OpenAI",
			Protocol: "openai",
			BaseURL:  "http://fake.local/v1",
			Model:    "gpt-test",
		},
		Service:    eng,
		HTTPClient: &http.Client{Transport: transport},
	})

	sess := NewDraftSession(ws, "openai", BackendOpenAICompat, "gpt-test", ModeAgent, ApprovalAuto)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, "openai", "帮我重构 handler.go", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	// Wait until step 1 is actively running, then queue TWO follow-up messages mid-turn!
	select {
	case <-step1Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for step 1")
	}

	if !mgr.QueueFollowUp(sess.ID, "顺便把超时改成 30s", ContextAttachment{Kind: "file", Label: "main.go", Path: "main.go"}) {
		t.Fatal("QueueFollowUp 1 failed")
	}
	if !mgr.QueueFollowUp(sess.ID, "别忘了补单测") {
		t.Fatal("QueueFollowUp 2 failed")
	}
	if got := mgr.QueuedPrompts(sess.ID); len(got) != 2 {
		t.Fatalf("expected 2 queued prompts before tool boundary, got %d", len(got))
	}

	// Release step 1 so tool executes and mid-turn steering injects into step 2.
	close(releaseStep1Ch)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap, running, queued, ok := mgr.SnapshotSession(sess.ID)
		if ok && !running && len(queued) == 0 && len(snap.Messages) == 4 && snap.Messages[3].Done {
			if loaded, err := store.Load(ws, sess.ID); err == nil && len(loaded.Messages) == 4 && loaded.Messages[3].Done {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	snap, running, queued, _ := mgr.SnapshotSession(sess.ID)
	if running || len(queued) != 0 {
		t.Fatalf("expected completed run with empty queue: running=%v queued=%v", running, queued)
	}
	if len(snap.Messages) != 4 {
		t.Fatalf("expected 4 chronological messages [u1, a1, u_steer, a2], got %d: %+v", len(snap.Messages), snap.Messages)
	}
	if snap.Messages[1].Role != "assistant" || !snap.Messages[1].Done || !strings.Contains(snap.Messages[1].PlainText(), "先查看目录结构") {
		t.Fatalf("turn 1 assistant segment should remain intact and Done: %+v", snap.Messages[1])
	}
	if snap.Messages[2].Role != "user" || snap.Messages[2].Text != "顺便把超时改成 30s\n\n别忘了补单测" || len(snap.Messages[2].Attachments) != 1 {
		t.Fatalf("unexpected injected user message: %+v", snap.Messages[2])
	}
	if snap.Messages[3].Role != "assistant" || !snap.Messages[3].Done || !strings.Contains(snap.Messages[3].PlainText(), "30s") {
		t.Fatalf("unexpected continuation assistant message: %+v", snap.Messages[3])
	}

	mu.Lock()
	calls := stepCalls
	s2 := step2Messages
	mu.Unlock()
	if calls != 2 {
		t.Fatalf("expected exactly 2 LLM round-trips (no separate turn respawn), got %d", calls)
	}
	rawStep2, _ := json.Marshal(s2)
	if !strings.Contains(string(rawStep2), "顺便把超时改成 30s") || !strings.Contains(string(rawStep2), "别忘了补单测") {
		t.Fatalf("step 2 LLM request missing injected steering messages: %s", string(rawStep2))
	}
}

func TestClaudeCLIPersistentStreamReusesProcessForQueuedFollowUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake claude CLI test runs on Unix")
	}

	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644)

	// Fake persistent stream-json claude binary: reads one NDJSON user line per turn,
	// stays alive across turns, and echoes its PID, turn counter, and received text.
	fakeBin := filepath.Join(t.TempDir(), "fake-claude-persistent")
	script := `#!/bin/sh
MODEL=""
RESUME=""
while [ $# -gt 0 ]; do
  case "$1" in
    --model) MODEL="$2"; shift 2 ;;
    --resume) RESUME="$2"; shift 2 ;;
    *) shift ;;
  esac
done
TURN=0
while IFS= read -r line; do
  if [ -z "$line" ]; then
    continue
  fi
  if echo "$line" | grep -q '"subtype":"interrupt"'; then
    echo '{"type":"result","session_id":"cli-persist-1","is_error":false,"stop_reason":"cancelled"}'
    exit 0
  fi
  TURN=$((TURN + 1))
  if [ "$TURN" -eq 1 ]; then
    echo '{"type":"system","subtype":"init","session_id":"cli-persist-1","model":"claude-sonnet-4-6"}'
    sleep 0.2
  fi
  HAS_A="no"
  HAS_B="no"
  if echo "$line" | grep -q "FOLLOW_A"; then HAS_A="yes"; fi
  if echo "$line" | grep -q "FOLLOW_B"; then HAS_B="yes"; fi
  echo '{"type":"stream_event","event":{"type":"message_start"}}'
  echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"pid='$$':turn='$TURN':model='$MODEL':resume='$RESUME':a='$HAS_A':b='$HAS_B'"}}}'
  echo '{"type":"result","session_id":"cli-persist-1","is_error":false,"usage":{"input_tokens":50,"output_tokens":10}}'
done
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	store := NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
	mgr := NewManager(eng, store, nil)
	cb := &ClaudeCLIBackend{
		BinaryPath:       fakeBin,
		GodeBinaryPath:   "/usr/local/bin/gode",
		PersistentStream: true,
	}
	mgr.RegisterBackend(cb)
	defer mgr.Close()

	sess := NewDraftSession(ws, "claude_cli", BackendClaudeCLI, "sonnet", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	// Start Turn 1, then queue TWO follow-up messages while Turn 1 is still running.
	if err := mgr.SendPrompt(sess, "claude_cli", "Initial task", nil, false); err != nil {
		t.Fatalf("SendPrompt 1: %v", err)
	}
	if !mgr.QueueFollowUp(sess.ID, "FOLLOW_A") || !mgr.QueueFollowUp(sess.ID, "FOLLOW_B") {
		t.Fatal("failed to queue follow-up messages during Turn 1")
	}

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		snap, running, queued, ok := mgr.SnapshotSession(sess.ID)
		if ok && !running && len(queued) == 0 && len(snap.Messages) == 4 && snap.Messages[3].Done {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	snap, running, queued, _ := mgr.SnapshotSession(sess.ID)
	if running || len(queued) != 0 || len(snap.Messages) != 4 {
		t.Fatalf("unexpected state after Turn 1 + merged Turn 2: running=%v queued=%v msgs=%d", running, queued, len(snap.Messages))
	}
	reply1 := snap.Messages[1].PlainText()
	reply2 := snap.Messages[3].PlainText()
	pid1 := strings.Split(strings.TrimPrefix(reply1, "pid="), ":")[0]
	pid2 := strings.Split(strings.TrimPrefix(reply2, "pid="), ":")[0]
	if pid1 == "" || pid1 != pid2 {
		t.Fatalf("expected Turn 2 to reuse same warm Claude process PID; reply1=%q reply2=%q", reply1, reply2)
	}
	if !strings.Contains(reply2, ":turn=2:") || !strings.Contains(reply2, ":a=yes:b=yes") {
		t.Fatalf("expected merged FOLLOW_A + FOLLOW_B on turn 2 of same process, got %q", reply2)
	}

	// Changing model bumps ContextEpoch and must recycle the process with a
	// fresh CLI session (never leaking --resume <oldID> across a context reset).
	mgr.UpdateSession(sess.ID, func(s *Session) { s.Model = "opus" })
	if err := mgr.SendPrompt(sess, "claude_cli", "Third task on opus", nil, false); err != nil {
		t.Fatalf("SendPrompt 3: %v", err)
	}
	deadline = time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		snap, running, _, ok := mgr.SnapshotSession(sess.ID)
		if ok && !running && len(snap.Messages) == 6 && snap.Messages[5].Done {
			if loaded, err := store.Load(ws, sess.ID); err == nil && len(loaded.Messages) == 6 && loaded.Messages[5].Done {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	snap, _, _, _ = mgr.SnapshotSession(sess.ID)
	reply3 := snap.Messages[5].PlainText()
	pid3 := strings.Split(strings.TrimPrefix(reply3, "pid="), ":")[0]
	if pid3 == pid1 || !strings.Contains(reply3, ":model=opus:resume=:") || snap.ContextEpoch == 0 {
		t.Fatalf("expected model change to respawn fresh session without --resume; reply3=%q (prev pid=%s epoch=%d)", reply3, pid1, snap.ContextEpoch)
	}
}

func TestManagerQueuedPromptRemovePopAndCancelTake(t *testing.T) {
	ws := t.TempDir()
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	block := make(chan struct{})
	defer close(block)
	backend := &blockingTestBackend{id: "block", block: block, started: make(chan struct{})}

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(eng, store, nil)
	mgr.RegisterBackend(backend)
	sess := NewDraftSession(ws, "block", BackendOpenAICompat, "", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, "block", "Long task", nil, false); err != nil {
		t.Fatal(err)
	}
	<-backend.started
	mgr.QueueFollowUp(sess.ID, "first")
	mgr.QueueFollowUp(sess.ID, "second")
	mgr.QueueFollowUp(sess.ID, "third")

	items := mgr.QueuedPrompts(sess.ID)
	if len(items) != 3 {
		t.Fatalf("QueuedPrompts = %d, want 3", len(items))
	}
	if popped, ok := mgr.PopLastQueuedFollowUp(sess.ID); !ok || popped.Text != "third" {
		t.Fatalf("PopLastQueuedFollowUp = (%+v, %v), want third", popped, ok)
	}
	if removed, ok := mgr.RemoveQueuedFollowUp(sess.ID, items[0].ID); !ok || removed.Text != "first" {
		t.Fatalf("RemoveQueuedFollowUp = (%+v, %v), want first", removed, ok)
	}
	taken := mgr.CancelAndTakeQueued(sess.ID)
	if len(taken) != 1 || taken[0].Text != "second" {
		t.Fatalf("CancelAndTakeQueued = %+v, want [second]", taken)
	}
	if got := mgr.QueuedPrompts(sess.ID); len(got) != 0 {
		t.Fatalf("expected empty queue after CancelAndTakeQueued, got %+v", got)
	}
	// Wait for the cancelled turn's defer to finish persisting to store before
	// t.TempDir() cleanup removes the directory.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !mgr.IsRunning(sess.ID) {
			if loaded, err := store.Load(ws, sess.ID); err == nil && len(loaded.Messages) == 2 && loaded.Messages[1].Done {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("cancelled turn did not finish persisting before test exit")
}

type blockingTestBackend struct {
	id          string
	block       <-chan struct{}
	started     chan struct{}
	startedOnce sync.Once
}

func (b *blockingTestBackend) ID() string                        { return b.id }
func (b *blockingTestBackend) Name() string                      { return "Blocking" }
func (b *blockingTestBackend) Kind() BackendKind                 { return BackendOpenAICompat }
func (b *blockingTestBackend) Capabilities() BackendCapabilities { return BackendCapabilities{} }
func (b *blockingTestBackend) RunTurn(ctx context.Context, _ TurnRequest, emit func(Event)) error {
	if b.started != nil {
		b.startedOnce.Do(func() { close(b.started) })
	}
	select {
	case <-ctx.Done():
		emit(Event{Kind: EventDone, StopReason: "cancelled"})
		return ctx.Err()
	case <-b.block:
		emit(Event{Kind: EventDone, StopReason: "stop"})
		return nil
	}
}
