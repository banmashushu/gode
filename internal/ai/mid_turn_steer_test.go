package ai

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

func TestClaudeStreamParserSteerReplayAndHoldResult(t *testing.T) {
	var events []Event
	p := newClaudeStreamParser(func(ev Event) { events = append(events, ev) })
	p.initialUserUUID = "u-init-1"

	// 1. Initial user replay confirms --replay-user-messages support and must NOT emit EventUserInjected.
	p.FeedLine(`{"type":"user","uuid":"u-init-1","isReplay":true,"message":{"role":"user","content":[{"type":"text","text":"initial"}]}}`)
	if !p.replayConfirmed || !p.initialReplaySeen {
		t.Fatalf("expected initial replay to confirm replay support: %+v", p)
	}
	if len(events) != 0 {
		t.Fatalf("initial replay must not emit EventUserInjected: %+v", events)
	}

	// 2. Register a pending steer; an interim end_turn result must be held without emitting EventDone.
	p.pendingSteers = append(p.pendingSteers, claudePendingSteer{
		uuid:        "u-steer-2",
		items:       []QueuedPrompt{{ID: "q-1", Text: "补一句总结"}},
		text:        "补一句总结",
		attachments: []ContextAttachment{{Kind: "file", Label: "main.go", Path: "main.go"}},
	})
	p.FeedLine(`{"type":"stream_event","event":{"type":"message_start"}}`)
	p.FeedLine(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`)
	p.FeedLine(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"第一段"}}}`)
	p.FeedLine(`{"type":"result","session_id":"cli-1","is_error":false,"stop_reason":"end_turn","result":"第一段"}`)
	if p.sawDone || !p.steerHolding {
		t.Fatalf("expected interim result to be held while pendingSteers non-empty: sawDone=%v steerHolding=%v", p.sawDone, p.steerHolding)
	}
	for _, ev := range events {
		if ev.Kind == EventDone {
			t.Fatalf("must not emit EventDone on held interim result: %+v", events)
		}
	}

	// 3. Replayed steer UUID emits EventUserInjected with clean text/attachments and clears steerHolding.
	p.FeedLine(`{"type":"user","uuid":"u-steer-2","isReplay":true,"message":{"role":"user","content":[{"type":"text","text":"<gode_context>...</gode_context>\n\n补一句总结"}]}}`)
	if p.steerHolding || len(p.pendingSteers) != 0 {
		t.Fatalf("expected steer replay to clear holding and pendingSteers: holding=%v pending=%d", p.steerHolding, len(p.pendingSteers))
	}
	var injected *Event
	for i := range events {
		if events[i].Kind == EventUserInjected {
			injected = &events[i]
		}
	}
	if injected == nil || injected.Text != "补一句总结" || len(injected.Attachments) != 1 || !slices.Equal(injected.injectedPromptIDs, []string{"q-1"}) {
		t.Fatalf("unexpected EventUserInjected: %+v", injected)
	}

	// 4. Final result after steered reply completes the turn cleanly.
	p.FeedLine(`{"type":"stream_event","event":{"type":"message_start"}}`)
	p.FeedLine(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`)
	p.FeedLine(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"第二段总结"}}}`)
	p.FeedLine(`{"type":"result","session_id":"cli-1","is_error":false,"stop_reason":"end_turn","result":"第二段总结"}`)
	if !p.sawDone {
		t.Fatal("expected final result to finish turn once pendingSteers is empty")
	}
}

func TestHelperClaudeSteerCLI(t *testing.T) {
	if os.Getenv("GO_WANT_CLAUDE_STEER_HELPER") != "1" {
		return
	}
	mode := os.Getenv("CLAUDE_STEER_MODE")
	gateDir := os.Getenv("CLAUDE_STEER_GATE_DIR")
	hasReplayFlag := slices.Contains(os.Args, "--replay-user-messages")
	writeOut := func(v any) {
		raw, _ := json.Marshal(v)
		fmt.Fprintln(os.Stdout, string(raw))
	}
	touch := func(name string) {
		if gateDir != "" {
			_ = os.WriteFile(filepath.Join(gateDir, name), []byte("1"), 0o644)
		}
	}
	waitFile := func(name string, max time.Duration) bool {
		if gateDir == "" {
			return true
		}
		deadline := time.Now().Add(max)
		p := filepath.Join(gateDir, name)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(p); err == nil {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}

	type inMsg struct {
		Type    string `json:"type"`
		UUID    string `json:"uuid"`
		Message struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
		Request struct {
			Subtype string `json:"subtype"`
		} `json:"request"`
	}
	inCh := make(chan inMsg, 16)
	go func() {
		defer close(inCh)
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var m inMsg
			if json.Unmarshal(sc.Bytes(), &m) == nil && m.Type != "" {
				inCh <- m
			}
		}
	}()

	extractText := func(m inMsg) string {
		var parts []string
		for _, c := range m.Message.Content {
			if c.Type == "text" {
				parts = append(parts, c.Text)
			}
		}
		return strings.Join(parts, "\n")
	}

	first, ok := <-inCh
	if !ok {
		os.Exit(0)
	}
	writeOut(map[string]any{
		"type":       "system",
		"subtype":    "init",
		"session_id": "cli-steer-sess-1",
		"model":      "claude-sonnet-4-6",
	})
	if hasReplayFlag {
		writeOut(map[string]any{
			"type":     "user",
			"uuid":     first.UUID,
			"isReplay": true,
			"message":  map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": extractText(first)}}},
		})
	}

	switch mode {
	case "tool-boundary":
		// Emit tool_use start and hold until test queues a mid-turn steer and releases gate.
		writeOut(map[string]any{
			"type": "assistant",
			"uuid": "asst-tool-1",
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "text", "text": "先运行检查命令。"},
					{"type": "tool_use", "id": "tool_bash_1", "name": "Bash", "input": map[string]any{"command": "echo check"}},
				},
			},
		})
		touch("tool_started")

		// Wait for mid-turn steer message on stdin WHILE tool_bash_1 is still executing.
		steerMsg, ok := <-inCh
		if !ok || steerMsg.Type != "user" {
			os.Exit(0)
		}
		steerText := extractText(steerMsg)
		_ = os.WriteFile(filepath.Join(gateDir, "steer_payload.txt"), []byte(steerText), 0o644)
		touch("steer_received")
		waitFile("release_tool", 5*time.Second)

		// Finish tool_bash_1, replay steer UUID, then finish the SAME turn with ONE result!
		writeOut(map[string]any{
			"type": "user",
			"uuid": "tool-res-1",
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": "tool_bash_1", "content": "CHECK_OK", "is_error": false},
				},
			},
		})
		writeOut(map[string]any{
			"type":     "user",
			"uuid":     steerMsg.UUID,
			"isReplay": true,
			"message":  map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": steerText}}},
		})
		reply := "已按轮内补充处理：区分成功与失败（replayFlag=" + fmt.Sprintf("%v", hasReplayFlag) + "）"
		writeOut(map[string]any{
			"type": "assistant",
			"uuid": "asst-steer-2",
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": reply}},
			},
		})
		writeOut(map[string]any{
			"type":        "result",
			"session_id":  "cli-steer-sess-1",
			"is_error":    false,
			"stop_reason": "end_turn",
			"result":      reply,
		})
		// Keep stdin open briefly until parent closes or exits.
		for range inCh {
		}

	case "late-result-hold":
		writeOut(map[string]any{
			"type": "assistant",
			"uuid": "asst-late-1",
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": "第一段正文输出。"}},
			},
		})
		touch("turn1_streaming")

		steerMsg, ok := <-inCh
		if !ok || steerMsg.Type != "user" {
			os.Exit(0)
		}
		// Emit Turn 1 result BEFORE echoing steerMsg (simulating late steer race).
		writeOut(map[string]any{
			"type":        "result",
			"session_id":  "cli-steer-sess-1",
			"is_error":    false,
			"stop_reason": "end_turn",
			"result":      "第一段正文输出。",
		})
		time.Sleep(25 * time.Millisecond)
		writeOut(map[string]any{
			"type":       "system",
			"subtype":    "init",
			"session_id": "cli-steer-sess-1",
			"model":      "claude-sonnet-4-6",
		})
		writeOut(map[string]any{
			"type":     "user",
			"uuid":     steerMsg.UUID,
			"isReplay": true,
			"message":  map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": extractText(steerMsg)}}},
		})
		writeOut(map[string]any{
			"type": "assistant",
			"uuid": "asst-late-2",
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": "第二段衔接回复。"}},
			},
		})
		writeOut(map[string]any{
			"type":        "result",
			"session_id":  "cli-steer-sess-1",
			"is_error":    false,
			"stop_reason": "end_turn",
			"result":      "第二段衔接回复。",
		})
		for range inCh {
		}

	case "timeout-requeue":
		// First invocation receives a steer, emits Turn 1 result, and deliberately NEVER replays the steer.
		// Second invocation (after Gode drops proc and requeues via --resume) answers normally.
		isResume := slices.Contains(os.Args, "--resume")
		if !isResume {
			writeOut(map[string]any{
				"type": "assistant",
				"uuid": "asst-to-1",
				"message": map[string]any{
					"role":    "assistant",
					"content": []map[string]any{{"type": "text", "text": "第一轮完成。"}},
				},
			})
			touch("ready_for_steer")
			steerMsg, ok := <-inCh
			if !ok || steerMsg.Type != "user" {
				os.Exit(0)
			}
			writeOut(map[string]any{
				"type":        "result",
				"session_id":  "cli-steer-sess-1",
				"is_error":    false,
				"stop_reason": "end_turn",
				"result":      "第一轮完成。",
			})
			// Deliberately ignore steerMsg until parent drops process after grace timeout.
			for range inCh {
			}
		} else {
			reply := "超时回退后恢复送达：" + strings.TrimSpace(extractText(first))
			writeOut(map[string]any{
				"type": "assistant",
				"uuid": "asst-to-2",
				"message": map[string]any{
					"role":    "assistant",
					"content": []map[string]any{{"type": "text", "text": reply}},
				},
			})
			writeOut(map[string]any{
				"type":        "result",
				"session_id":  "cli-steer-sess-1",
				"is_error":    false,
				"stop_reason": "end_turn",
				"result":      reply,
			})
			for range inCh {
			}
		}

	case "cancel-delivering":
		writeOut(map[string]any{
			"type": "assistant",
			"uuid": "asst-cancel-1",
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "tool_use", "id": "tool_wait_1", "name": "Bash", "input": map[string]any{"command": "sleep 60"}},
				},
			},
		})
		touch("tool_started")
		steerMsg, ok := <-inCh
		if !ok || steerMsg.Type != "user" {
			os.Exit(0)
		}
		touch("steer_received")
		// Wait until interrupted by parent.
		for m := range inCh {
			if m.Type == "control_request" && m.Request.Subtype == "interrupt" {
				writeOut(map[string]any{
					"type":        "result",
					"session_id":  "cli-steer-sess-1",
					"is_error":    false,
					"stop_reason": "cancelled",
				})
				os.Exit(0)
			}
		}
	}
	os.Exit(0)
}

func makeClaudeSteerWrapper(t *testing.T, mode, gateDir string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX wrapper script for fake Claude CLI helper runs on Unix")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	wrapper := filepath.Join(t.TempDir(), "fake-claude-steer")
	script := fmt.Sprintf("#!/bin/sh\nGO_WANT_CLAUDE_STEER_HELPER=1 CLAUDE_STEER_MODE=%q CLAUDE_STEER_GATE_DIR=%q exec %q -test.run=^TestHelperClaudeSteerCLI$ -- \"$@\"\n", mode, gateDir, exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	return wrapper
}

func waitForTestFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for signal file %s", path)
}

func TestClaudeCLIMidTurnSteeringToolBoundary(t *testing.T) {
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644)
	gateDir := t.TempDir()
	fakeBin := makeClaudeSteerWrapper(t, "tool-boundary", gateDir)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	store := NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
	mgr := NewManager(eng, store, nil)
	mgr.RegisterBackend(&ClaudeCLIBackend{
		BinaryPath:       fakeBin,
		GodeBinaryPath:   "/usr/local/bin/gode",
		PersistentStream: true,
	})
	defer mgr.Close()

	sess := NewDraftSession(ws, "claude_cli", BackendClaudeCLI, "sonnet", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, "claude_cli", "先跑一下检查", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	waitForTestFile(t, filepath.Join(gateDir, "tool_started"), 5*time.Second)

	if !mgr.QueueFollowUp(sess.ID, "这两个一个是成功一个是失败", ContextAttachment{
		Kind:    "file",
		Label:   "main.go",
		Path:    "main.go",
		Content: "package main\n",
	}) {
		t.Fatal("QueueFollowUp failed while Claude tool was running")
	}

	// Verify steer was written directly into live stdin BEFORE the running tool finished,
	// and remained visible as Delivering=true while awaiting Claude's boundary replay.
	waitForTestFile(t, filepath.Join(gateDir, "steer_received"), 5*time.Second)
	inFlight := mgr.QueuedPrompts(sess.ID)
	if len(inFlight) != 1 || !inFlight[0].Delivering || inFlight[0].Text != "这两个一个是成功一个是失败" {
		t.Fatalf("expected in-flight steer marked Delivering=true before replay, got %+v", inFlight)
	}
	payloadRaw, err := os.ReadFile(filepath.Join(gateDir, "steer_payload.txt"))
	if err != nil {
		t.Fatalf("read steer_payload.txt: %v", err)
	}
	payload := string(payloadRaw)
	if !strings.Contains(payload, "<gode_context>") || !strings.Contains(payload, "这两个一个是成功一个是失败") {
		t.Fatalf("steer stdin payload missing context or text: %q", payload)
	}
	if strings.Contains(payload, "<ide_instructions>") {
		t.Fatalf("mid-turn steer should not duplicate <ide_instructions>: %q", payload)
	}

	// Release the running tool so Claude echoes the steer UUID and finishes the same turn.
	if err := os.WriteFile(filepath.Join(gateDir, "release_tool"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(6 * time.Second)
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
	if running || len(queued) != 0 || len(snap.Messages) != 4 {
		t.Fatalf("unexpected final state: running=%v queued=%v msgs=%d", running, queued, len(snap.Messages))
	}
	if !snap.Messages[1].Done || !strings.Contains(snap.Messages[1].PlainText(), "先运行检查命令") {
		t.Fatalf("unexpected segment 1 assistant message: %+v", snap.Messages[1])
	}
	if snap.Messages[2].Role != "user" || snap.Messages[2].Text != "这两个一个是成功一个是失败" || len(snap.Messages[2].Attachments) != 1 {
		t.Fatalf("unexpected injected user bubble: %+v", snap.Messages[2])
	}
	if !snap.Messages[3].Done || !strings.Contains(snap.Messages[3].PlainText(), "replayFlag=true") {
		t.Fatalf("unexpected steered assistant continuation: %+v", snap.Messages[3])
	}
}

func TestClaudeCLILateSteerHeldAcrossInterimResult(t *testing.T) {
	ws := t.TempDir()
	gateDir := t.TempDir()
	fakeBin := makeClaudeSteerWrapper(t, "late-result-hold", gateDir)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	store := NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
	mgr := NewManager(eng, store, nil)
	mgr.RegisterBackend(&ClaudeCLIBackend{
		BinaryPath:       fakeBin,
		GodeBinaryPath:   "/usr/local/bin/gode",
		PersistentStream: true,
	})
	defer mgr.Close()

	sess := NewDraftSession(ws, "claude_cli", BackendClaudeCLI, "sonnet", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, "claude_cli", "开始回答", nil, false); err != nil {
		t.Fatal(err)
	}
	waitForTestFile(t, filepath.Join(gateDir, "turn1_streaming"), 5*time.Second)

	if !mgr.QueueFollowUp(sess.ID, "补一句总结") {
		t.Fatal("QueueFollowUp failed during late text streaming")
	}

	deadline := time.Now().Add(6 * time.Second)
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
	if running || len(queued) != 0 || len(snap.Messages) != 4 {
		t.Fatalf("unexpected late-steer state: running=%v queued=%v msgs=%d", running, queued, len(snap.Messages))
	}
	if !strings.Contains(snap.Messages[1].PlainText(), "第一段正文输出") {
		t.Fatalf("segment 1 lost text: %+v", snap.Messages[1])
	}
	if snap.Messages[2].Role != "user" || snap.Messages[2].Text != "补一句总结" {
		t.Fatalf("unexpected late-steer user bubble: %+v", snap.Messages[2])
	}
	if !strings.Contains(snap.Messages[3].PlainText(), "第二段衔接回复") {
		t.Fatalf("segment 2 missing continuation text: %+v", snap.Messages[3])
	}
}

func TestClaudeCLISteerGraceTimeoutRequeuesLosslessly(t *testing.T) {
	ws := t.TempDir()
	gateDir := t.TempDir()
	fakeBin := makeClaudeSteerWrapper(t, "timeout-requeue", gateDir)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	store := NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
	mgr := NewManager(eng, store, nil)
	mgr.RegisterBackend(&ClaudeCLIBackend{
		BinaryPath:       fakeBin,
		GodeBinaryPath:   "/usr/local/bin/gode",
		PersistentStream: true,
		steerGrace:       120 * time.Millisecond,
	})
	defer mgr.Close()

	sess := NewDraftSession(ws, "claude_cli", BackendClaudeCLI, "sonnet", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, "claude_cli", "第一轮任务", nil, false); err != nil {
		t.Fatal(err)
	}
	waitForTestFile(t, filepath.Join(gateDir, "ready_for_steer"), 5*time.Second)

	if !mgr.QueueFollowUp(sess.ID, "绝不能丢的补充") {
		t.Fatal("QueueFollowUp failed")
	}

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		snap, running, queued, ok := mgr.SnapshotSession(sess.ID)
		if ok && !running && len(queued) == 0 && len(snap.Messages) == 4 && snap.Messages[3].Done {
			if loaded, err := store.Load(ws, sess.ID); err == nil && len(loaded.Messages) == 4 && loaded.Messages[3].Done {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	snap, running, queued, _ := mgr.SnapshotSession(sess.ID)
	if running || len(queued) != 0 || len(snap.Messages) != 4 {
		t.Fatalf("expected requeued fallback turn after steer grace timeout: running=%v queued=%v msgs=%d", running, queued, len(snap.Messages))
	}
	if snap.Messages[2].Role != "user" || snap.Messages[2].Text != "绝不能丢的补充" {
		t.Fatalf("unexpected requeued user message: %+v", snap.Messages[2])
	}
	if !strings.Contains(snap.Messages[3].PlainText(), "超时回退后恢复送达") || !strings.Contains(snap.Messages[3].PlainText(), "绝不能丢的补充") {
		t.Fatalf("unexpected fallback reply: %+v", snap.Messages[3])
	}
}

func TestCancelAndTakeQueuedRestoresDeliveringSteer(t *testing.T) {
	ws := t.TempDir()
	gateDir := t.TempDir()
	fakeBin := makeClaudeSteerWrapper(t, "cancel-delivering", gateDir)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	store := NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
	mgr := NewManager(eng, store, nil)
	mgr.RegisterBackend(&ClaudeCLIBackend{
		BinaryPath:       fakeBin,
		GodeBinaryPath:   "/usr/local/bin/gode",
		PersistentStream: true,
	})
	defer mgr.Close()

	sess := NewDraftSession(ws, "claude_cli", BackendClaudeCLI, "sonnet", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, "claude_cli", "长命令任务", nil, false); err != nil {
		t.Fatal(err)
	}
	waitForTestFile(t, filepath.Join(gateDir, "tool_started"), 5*time.Second)

	if !mgr.QueueFollowUp(sess.ID, "还没落地就被取消的补充") {
		t.Fatal("QueueFollowUp failed")
	}
	waitForTestFile(t, filepath.Join(gateDir, "steer_received"), 5*time.Second)

	taken := mgr.CancelAndTakeQueued(sess.ID)
	if len(taken) != 1 || taken[0].Text != "还没落地就被取消的补充" || taken[0].Delivering {
		t.Fatalf("expected CancelAndTakeQueued to restore delivering steer cleanly, got %+v", taken)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !mgr.IsRunning(sess.ID) {
			if loaded, err := store.Load(ws, sess.ID); err == nil && len(loaded.Messages) == 2 && loaded.Messages[1].Done {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("cancelled Claude turn did not finish persisting")
}

func TestHelperACPSteerServer(t *testing.T) {
	if os.Getenv("GO_WANT_ACP_STEER_HELPER") != "1" {
		return
	}
	mode := os.Getenv("ACP_STEER_MODE")
	gateDir := os.Getenv("ACP_STEER_GATE_DIR")
	supported := mode != "unsupported"

	var writeMu sync.Mutex
	writeMsg := func(v any) {
		raw, _ := json.Marshal(v)
		writeMu.Lock()
		fmt.Fprintln(os.Stdout, string(raw))
		writeMu.Unlock()
	}
	touch := func(name string) {
		if gateDir != "" {
			_ = os.WriteFile(filepath.Join(gateDir, name), []byte("1"), 0o644)
		}
	}
	waitFile := func(name string, max time.Duration) bool {
		if gateDir == "" {
			return true
		}
		deadline := time.Now().Add(max)
		p := filepath.Join(gateDir, name)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(p); err == nil {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}

	reader := bufio.NewReader(os.Stdin)
	var (
		promptCount int
		steerCount  int
		activeMu    sync.Mutex
		steerTextCh = make(chan string, 4)
	)

	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			os.Exit(0)
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(line, &msg) != nil {
			continue
		}

		switch msg.Method {
		case "initialize":
			res := map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"loadSession": true,
				},
				"agentInfo": map[string]any{
					"name":    "@agentclientprotocol/codex-acp",
					"title":   "Codex",
					"version": "2.10.0",
				},
			}
			if supported {
				res["_meta"] = map[string]any{
					"steering": map[string]any{"supported": true},
				}
			}
			writeMsg(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": res})

		case "session/new":
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"sessionId": "acp-steer-sess-1",
				},
			})

		case "session/set_mode", "session/set_config_option", "session/set_model":
			writeMsg(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})

		case "_session/steering":
			activeMu.Lock()
			steerCount++
			sc := steerCount
			activeMu.Unlock()
			var p struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"prompt"`
				Meta struct {
					Steering struct {
						IdleBehavior string `json:"idleBehavior"`
					} `json:"steering"`
				} `json:"_meta"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			var txt string
			for _, blk := range p.Prompt {
				if blk.Type == "text" {
					txt += blk.Text
				}
			}
			if gateDir != "" {
				_ = os.WriteFile(filepath.Join(gateDir, fmt.Sprintf("steer_%d.json", sc)), msg.Params, 0o644)
			}
			switch mode {
			case "inject-during-tool":
				if p.SessionID != "acp-steer-sess-1" || p.Meta.Steering.IdleBehavior != "promptRequired" {
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      msg.ID,
						"error":   map[string]any{"code": -32602, "message": "invalid steering params"},
					})
					continue
				}
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result":  map[string]any{"outcome": "injected"},
				})
				steerTextCh <- txt
			case "prompt-required":
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result":  map[string]any{"outcome": "promptRequired", "reason": "noRunningTurn"},
				})
				touch("prompt_required_sent")
			default:
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"error":   map[string]any{"code": -32601, "message": "steering unsupported"},
				})
			}

		case "session/prompt":
			activeMu.Lock()
			promptCount++
			pc := promptCount
			activeMu.Unlock()
			reqID := append(json.RawMessage(nil), msg.ID...)
			rawParams := append(json.RawMessage(nil), msg.Params...)

			// Run session/prompt asynchronously so stdin reader keeps handling concurrent _session/steering!
			go func(id json.RawMessage, callNo int, params json.RawMessage) {
				var p struct {
					SessionID string `json:"sessionId"`
					Prompt    []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"prompt"`
				}
				_ = json.Unmarshal(params, &p)
				var promptText string
				for _, blk := range p.Prompt {
					if blk.Type == "text" {
						promptText += blk.Text
					}
				}

				switch mode {
				case "inject-during-tool":
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": "acp-steer-sess-1",
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "call_acp_1",
								"name":          "go_test_run",
								"title":         "go test ./...",
								"kind":          "execute",
								"status":        "in_progress",
							},
						},
					})
					touch("tool_started")

					steeredText := <-steerTextCh
					touch("steer_injected_ack")
					// Hold tool completion until test checks that call_acp_1 is STILL Running (not interrupted)!
					waitFile("release_tool", 5*time.Second)

					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": "acp-steer-sess-1",
							"update": map[string]any{
								"sessionUpdate": "tool_call_update",
								"toolCallId":    "call_acp_1",
								"status":        "completed",
								"rawOutput":     "ALL_TESTS_OK",
							},
						},
					})
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": "acp-steer-sess-1",
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": fmt.Sprintf("prompt#%d 已吸收轮内指令：%s", callNo, strings.TrimSpace(steeredText))},
							},
						},
					})
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"result":  map[string]any{"stopReason": "end_turn"},
					})

				case "prompt-required":
					if callNo == 1 {
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": "acp-steer-sess-1",
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "第一轮收尾完成。"},
								},
							},
						})
						touch("turn1_ready")
						waitFile("prompt_required_sent", 5*time.Second)
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					} else {
						activeMu.Lock()
						sc := steerCount
						activeMu.Unlock()
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": "acp-steer-sess-1",
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": fmt.Sprintf("第二轮兜底完成(steerCalls=%d)：%s", sc, strings.TrimSpace(promptText))},
								},
							},
						})
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					}

				case "unsupported":
					if callNo == 1 {
						touch("turn1_ready")
						waitFile("release_turn1", 5*time.Second)
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": "acp-steer-sess-1",
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "不支持 steering 的第一轮。"},
								},
							},
						})
					} else {
						activeMu.Lock()
						sc := steerCount
						activeMu.Unlock()
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": "acp-steer-sess-1",
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": fmt.Sprintf("顺延第二轮(steerCalls=%d)：%s", sc, strings.TrimSpace(promptText))},
								},
							},
						})
					}
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"result":  map[string]any{"stopReason": "end_turn"},
					})
				}
			}(reqID, pc, rawParams)
		}
	}
}

func newACPSteerTestBackend(t *testing.T, mode, gateDir string) *ACPBackend {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return &ACPBackend{
		Info: DiscoveredACP{
			ID:   "acp:codex-test",
			Name: "Codex Test",
			Path: exe,
			Args: []string{"-test.run=^TestHelperACPSteerServer$"},
			Env: map[string]string{
				"GO_WANT_ACP_STEER_HELPER": "1",
				"ACP_STEER_MODE":           mode,
				"ACP_STEER_GATE_DIR":       gateDir,
			},
		},
	}
}

func TestACPMidTurnSteeringInjectsWithoutInterruptingRunningTool(t *testing.T) {
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644)
	gateDir := t.TempDir()

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	store := NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
	mgr := NewManager(eng, store, nil)
	ab := newACPSteerTestBackend(t, "inject-during-tool", gateDir)
	mgr.RegisterBackend(ab)
	defer mgr.Close()

	sess := NewDraftSession(ws, ab.ID(), BackendACP, "", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, ab.ID(), "跑单测并修复问题", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	waitForTestFile(t, filepath.Join(gateDir, "tool_started"), 5*time.Second)

	if !mgr.QueueFollowUp(sess.ID, "顺便检查边界条件", ContextAttachment{
		Kind:    "file",
		Label:   "main.go",
		Path:    "main.go",
		Content: "package main\n",
	}) {
		t.Fatal("QueueFollowUp failed during ACP tool execution")
	}

	// Wait until _session/steering returns "injected" and EventUserInjected lands in the session.
	waitForTestFile(t, filepath.Join(gateDir, "steer_injected_ack"), 5*time.Second)
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		snap, running, queued, ok := mgr.SnapshotSession(sess.ID)
		if ok && running && len(queued) == 0 && len(snap.Messages) == 4 {
			// Verify the in-flight tool on segment 1 was NOT falsely marked interrupted!
			var tool *ToolCallBlock
			for _, blk := range snap.Messages[1].Blocks {
				if blk.Type == "tool" && blk.Tool != nil && blk.Tool.ID == "call_acp_1" {
					tool = blk.Tool
				}
			}
			if tool == nil || !tool.Running || tool.Outcome == "interrupted" {
				t.Fatalf("in-flight ACP tool should remain Running across mid-turn steer, got %+v", tool)
			}
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Release tool completion and wait for the single ACP turn to finish.
	if err := os.WriteFile(filepath.Join(gateDir, "release_tool"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(6 * time.Second)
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
	if running || len(queued) != 0 || len(snap.Messages) != 4 {
		t.Fatalf("unexpected final ACP state: running=%v queued=%v msgs=%d", running, queued, len(snap.Messages))
	}
	var tool *ToolCallBlock
	for _, blk := range snap.Messages[1].Blocks {
		if blk.Type == "tool" && blk.Tool != nil && blk.Tool.ID == "call_acp_1" {
			tool = blk.Tool
		}
	}
	if tool == nil || tool.Running || tool.Outcome != "done" || tool.IsError || !strings.Contains(tool.Output, "ALL_TESTS_OK") {
		t.Fatalf("expected earlier segment's tool to complete cleanly after steer, got %+v", tool)
	}
	if snap.Messages[2].Role != "user" || snap.Messages[2].Text != "顺便检查边界条件" || len(snap.Messages[2].Attachments) != 1 {
		t.Fatalf("unexpected ACP injected user bubble: %+v", snap.Messages[2])
	}
	if !strings.Contains(snap.Messages[3].PlainText(), "prompt#1") || !strings.Contains(snap.Messages[3].PlainText(), "顺便检查边界条件") {
		t.Fatalf("expected single session/prompt turn to carry steered continuation, got %+v", snap.Messages[3])
	}
}

func TestACPMidTurnSteeringPromptRequiredFallsBackToNextTurn(t *testing.T) {
	ws := t.TempDir()
	gateDir := t.TempDir()

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	store := NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
	mgr := NewManager(eng, store, nil)
	ab := newACPSteerTestBackend(t, "prompt-required", gateDir)
	mgr.RegisterBackend(ab)
	defer mgr.Close()

	sess := NewDraftSession(ws, ab.ID(), BackendACP, "", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, ab.ID(), "第一轮请求", nil, false); err != nil {
		t.Fatal(err)
	}
	waitForTestFile(t, filepath.Join(gateDir, "turn1_ready"), 5*time.Second)

	if !mgr.QueueFollowUp(sess.ID, "轮末兜底消息") {
		t.Fatal("QueueFollowUp failed")
	}

	deadline := time.Now().Add(6 * time.Second)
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
	if running || len(queued) != 0 || len(snap.Messages) != 4 {
		t.Fatalf("unexpected promptRequired fallback state: running=%v queued=%v msgs=%d", running, queued, len(snap.Messages))
	}
	if snap.Messages[2].Role != "user" || snap.Messages[2].Text != "轮末兜底消息" {
		t.Fatalf("unexpected fallback user message: %+v", snap.Messages[2])
	}
	reply2 := snap.Messages[3].PlainText()
	if !strings.Contains(reply2, "第二轮兜底完成(steerCalls=1)") || !strings.Contains(reply2, "轮末兜底消息") {
		t.Fatalf("expected single steer attempt + lossless Turn 2 fallback, got %q", reply2)
	}
}

func TestACPUnsupportedSteeringStaysQueuedUntilTurnEnd(t *testing.T) {
	ws := t.TempDir()
	gateDir := t.TempDir()

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	store := NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
	mgr := NewManager(eng, store, nil)
	ab := newACPSteerTestBackend(t, "unsupported", gateDir)
	mgr.RegisterBackend(ab)
	defer mgr.Close()

	sess := NewDraftSession(ws, ab.ID(), BackendACP, "", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, ab.ID(), "第一轮", nil, false); err != nil {
		t.Fatal(err)
	}
	waitForTestFile(t, filepath.Join(gateDir, "turn1_ready"), 5*time.Second)

	if !mgr.QueueFollowUp(sess.ID, "轮后顺延消息") {
		t.Fatal("QueueFollowUp failed")
	}
	time.Sleep(80 * time.Millisecond)
	pending := mgr.QueuedPrompts(sess.ID)
	if len(pending) != 1 || pending[0].Delivering || pending[0].Text != "轮后顺延消息" {
		t.Fatalf("unsupported ACP must leave queued item editable (Delivering=false), got %+v", pending)
	}

	if err := os.WriteFile(filepath.Join(gateDir, "release_turn1"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(6 * time.Second)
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
	if running || len(queued) != 0 || len(snap.Messages) != 4 {
		t.Fatalf("unexpected unsupported fallback state: running=%v queued=%v msgs=%d", running, queued, len(snap.Messages))
	}
	reply2 := snap.Messages[3].PlainText()
	if !strings.Contains(reply2, "顺延第二轮(steerCalls=0)") || !strings.Contains(reply2, "轮后顺延消息") {
		t.Fatalf("expected zero _session/steering calls and Turn 2 execution, got %q", reply2)
	}
}
