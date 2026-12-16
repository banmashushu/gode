package ai

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestClaudeSilentRecoveryProducesLocalReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		req := TurnRequest{Mode: ModeAgent, SessionID: "s", Prompt: "check", interactiveAt: time.Now()}
		proc := &claudeSessionProc{stdin: backgroundTestInput{io.Discard}, linesCh: make(chan string, 8), doneCh: make(chan struct{}), stopCh: make(chan struct{}), configSig: claudePersistentConfigSig("test", req, "", "", "")}
		cb := &ClaudeCLIBackend{procs: map[string]*claudeSessionProc{"s": proc}}
		var msg Message
		retries := 0
		done := make(chan error, 1)
		go func() {
			done <- cb.runPersistentTurn(ctx, "test", req, func(e Event) {
				if e.Kind == EventAgentRecovery {
					retries++
				}
				if e.Kind == EventTextDelta {
					msg.applyTextDelta(e)
				}
			})
		}()
		synctest.Wait()
		proc.linesCh <- `{"type":"system","subtype":"init","session_id":"original"}`
		proc.linesCh <- `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Agent","id":"u","input":{"description":"Inspect UI"}}]}}`
		proc.linesCh <- `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","content":"interrupted"}]},"tool_use_result":{"status":"interrupted"}}`
		proc.linesCh <- `{"type":"result","result":"Checking."}`
		synctest.Wait()
		// Initializing the session alone is not a model response.
		proc.linesCh <- `{"type":"system","subtype":"init","session_id":"original"}`
		err := <-done
		if err == nil || ctx.Err() != nil || retries != 1 || !strings.Contains(msg.PlainText(), "Inspect UI") {
			t.Fatalf("retries=%d, reply=%q, error=%v", retries, msg.PlainText(), err)
		}
	})
}

func TestClaudeInterruptedAgentSignals(t *testing.T) {
	for _, last := range []string{
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"review","content":"stopped early"}]},"tool_use_result":{"status":"interrupted"}}`,
		`{"type":"system","subtype":"task_notification","task_id":"task","tool_use_id":"review","status":"interrupted"}`,
		`{"type":"system","subtype":"task_updated","task_id":"task","patch":{"status":"interrupted"}}`,
	} {
		var m Message
		p := newClaudeStreamParser(func(e Event) {
			if e.Subagent != nil {
				m.updateSubagent(*e.Subagent)
			}
		})
		p.background = &claudeBackground{}
		p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"review","name":"Agent","input":{"description":"Review UI"}}]}}`)
		p.FeedLine(`{"type":"system","subtype":"task_started","task_type":"local_agent","task_id":"task","tool_use_id":"review","is_backgrounded":true}`)
		p.FeedLine(last)
		if len(m.Subagents) != 1 || m.Subagents[0].Status != "interrupted" || p.background.running() {
			t.Errorf("interruption became success or stayed live: %+v %+v", m.Subagents, p.background.tasks)
		}
	}
}

func TestClaudeRecoveryBoundaries(t *testing.T) {
	const start = `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Agent","id":"u","input":{"description":"Check database"}}]}}`
	const early = `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","content":"stopped"}]},"tool_use_result":{"status":"interrupted"}}`
	const done = `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","content":"checked"}]}}`
	const result = `{"type":"result","result":"Report."}`
	for _, tc := range []struct {
		name    string
		events  []string
		recover bool
	}{
		{"missing tool result", []string{start, result}, true},
		{"snapshot only", []string{`{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"a","task_type":"local_agent","description":"Check UI"}]}`}, true},
		{"child limit with parent failure", []string{start, `{"type":"result","subtype":"error_max_turns","is_error":true}`}, true},
		{"unrelated budget error", []string{start, `{"type":"result","subtype":"error_max_budget_usd","is_error":true}`}, false},
		{"no summary", []string{start, done, `{"type":"result","result":""}`}, true},
		{"child limit", []string{start, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","content":"limit"}]},"tool_use_result":{"status":"max_turns"}}`, result}, true},
		{"user killed", []string{start, early, `{"type":"result","subagent_stats":{"killed":{"user":1}}}`}, false},
		{"system killed", []string{start, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","content":"stopped"}]},"tool_use_result":{"status":"killed"}}`, `{"type":"result","subagent_stats":{"killed":{"system":1}}}`}, true},
		{"user stop takes priority", []string{start, early, `{"type":"result","subagent_stats":{"killed":{"system":1,"user":1}}}`}, false},
		{"permission blocked", []string{start, early, `{"type":"result","permission_denials":[{}]}`}, false},
		{"denied operation", []string{start, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","is_error":true,"content":"denied"}]},"tool_use_result":{"status":"denied"}}`, `{"type":"result"}`}, false},
		{"cancelled", []string{start, early, `{"type":"result","stop_reason":"cancelled"}`}, false},
		{"authentication error", []string{start, `{"type":"result","is_error":true,"subtype":"error_during_execution"}`}, false},
		{"plain text only", []string{`{"type":"result","result":"Agent interrupted"}`}, false},
		{"already resumed", []string{
			start,
			`{"type":"system","subtype":"task_started","task_id":"a","tool_use_id":"u","run_id":"original","task_type":"local_agent"}`,
			`{"type":"system","subtype":"task_updated","task_id":"a","run_id":"original","patch":{"status":"interrupted"}}`,
			`{"type":"system","subtype":"task_started","task_id":"a","tool_use_id":"v","run_id":"retry","task_type":"local_agent"}`,
			`{"type":"system","subtype":"task_notification","task_id":"a","run_id":"retry","status":"completed"}`,
			result}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newClaudeAttempt(func(Event) {})
			a.parser.permissions = &claudePermissions{}
			a.parser.background = &claudeBackground{}
			for _, line := range tc.events {
				a.parser.FeedLine(line)
			}
			got := !a.stopped() && a.interruption(nil) != ""
			if got != tc.recover {
				t.Fatalf("automatic recovery=%t, want %t", got, tc.recover)
			}
		})
	}
	if got := cleanClaudeUserText(claudeRecoveryPrompt); got != "" {
		t.Fatal("synthetic prompt appeared in history")
	}
}

func TestClaudeAgentLateCompletionAvoidsRecovery(t *testing.T) {
	a := newClaudeAttempt(func(Event) {})
	a.parser.background = &claudeBackground{}
	for _, line := range []string{
		`{"type":"system","subtype":"task_started","task_type":"local_agent","task_id":"job","tool_use_id":"id","run_id":"run","is_backgrounded":true}`,
		`{"type":"result","result":"Waiting."}`,
		`{"type":"system","subtype":"task_updated","task_id":"job","run_id":"run","patch":{"status":"interrupted"}}`,
		`{"type":"system","subtype":"task_notification","task_id":"job","run_id":"run","status":"completed","summary":"Done"}`,
		`{"type":"system","subtype":"init","session_id":"s"}`,
		`{"type":"result","result":"Final answer."}`,
	} {
		a.parser.FeedLine(line)
	}
	if reason := a.interruption(nil); reason != "" || a.parser.progress.agents["id"].Status != "done" || !a.parser.sawDone {
		t.Fatalf("late completion was lost: %s", reason)
	}
}

func TestClaudeRecoveryMaintainsApprovalAndQueuedInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "claude")
	script := `#!/bin/sh
IFS= read -r prompt || exit 1
echo '{"type":"system","subtype":"init","session_id":"original"}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Agent","id":"u","input":{"description":"Verify code"}}]}}'
echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","content":"limit"}]},"tool_use_result":{"status":"max_turns"}}'
echo '{"type":"result","result":"Checking."}'
IFS= read -r retry || exit 1
echo '{"type":"control_request","request_id":"retry-approval","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"cmd","input":{"command":"example"}}}'
IFS= read -r response || exit 1
echo '{"type":"result","result":"Resumed."}'
IFS= read -r next || exit 1
echo '{"type":"result","result":"Second turn."}'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()
	cb := &ClaudeCLIBackend{PersistentStream: true, BinaryPath: bin, Broker: mgr.Broker()}
	mgr.RegisterBackend(cb)
	s := NewDraftSession(root, cb.ID(), cb.Kind(), "opus", ModeAgent, ApprovalReview)
	if err := mgr.SendPrompt(s, cb.ID(), "check", nil, false); err != nil {
		t.Fatal(err)
	}
	defer mgr.Cancel(s.ID)
	pending := pendingCommand(t, mgr.Broker(), s.ID)
	snap, running, _, _ := mgr.SnapshotSession(s.ID)
	if !running || len(snap.Messages) != 2 || snap.Messages[1].Done || !strings.Contains(snap.Messages[1].RecoveryReason, "轮数上限") {
		t.Fatal("recovery did not stay in the original turn")
	}
	if !mgr.QueueFollowUp(s.ID, "after recovery") || !mgr.ResolveApprovalRequest(pending, DecisionAllowOnce) {
		t.Fatal("queue or approval lost")
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		saved, err := mgr.Store().Load(root, s.ID)
		if err == nil && len(saved.Messages) == 4 && saved.Messages[3].Done {
			if saved.Messages[1].PlainText() != "Checking.\nResumed." || saved.Messages[2].Text != "after recovery" || saved.Messages[3].PlainText() != "Second turn." || saved.Messages[3].RecoveryReason != "" {
				t.Fatalf("unexpected persisted transcript: %+v", saved.Messages)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("recovery and follow-up did not finish")
}

// The fake process speaks only local NDJSON. It accepts one recovery line,
// and fails explicitly if Gode starts a third attempt or sends the prompt twice.
func TestClaudeAgentAutomaticRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	for _, choice := range []string{"interrupted", "disconnect", "twice", "denied", "stop", "completed", "no-session"} {
		t.Run(choice, func(t *testing.T) {
			dir := t.TempDir()
			fake := filepath.Join(dir, "claude")
			t.Setenv("GODE_TEST_OUTCOME", choice)
			script := `#!/bin/sh
IFS= read -r line || exit 1
if [ ! -e first ]; then
  echo yes > first
  if [ "$GODE_TEST_OUTCOME" != no-session ]; then
    echo '{"type":"system","subtype":"init","session_id":"original-session"}'
  fi
  echo '{"type":"assistant","message":{"content":[{"type":"text","text":"Checking."},{"type":"tool_use","name":"Agent","id":"one","input":{"description":"Inspect API"}}]}}'
  echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"one","content":"API checked"}]}}'
  echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Agent","id":"two","input":{"description":"Inspect UI"}}]}}'
  case "$GODE_TEST_OUTCOME" in
    disconnect|no-session) exit 2 ;;
    denied)
       echo '{"type":"control_request","request_id":"r","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"command","input":{"command":"example"}}}'
       IFS= read -r decision || exit 1 ;;
    stop)
       echo '{"type":"system","subtype":"task_started","task_type":"local_agent","task_id":"a","is_backgrounded":true,"tool_use_id":"two"}'
       echo '{"type":"result","result":"Still working."}'
       IFS= read -r line
       exit 0 ;;
    completed)
       echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"two","content":"UI checked"}]}}'
       echo '{"type":"result","result":"Everything checked."}'
       exit 0 ;;
  esac
  echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"two","content":"interrupted"}]},"tool_use_result":{"status":"interrupted"}}'
  echo '{"type":"result","result":"Partial answer."}'
  IFS= read -r line || exit 0
else
  printf '%s\n' "$@" > args
fi
printf '%s\n' "$line" >> retries
case "$GODE_TEST_OUTCOME" in
  twice)
    echo '{"type":"result","is_error":true,"subtype":"error_during_execution","result":"could not resume"}' ;;
  *)
    echo '{"type":"assistant","message":{"content":[{"type":"text","text":"Recovered report."}]}}'
    echo '{"type":"result","result":"Recovered report."}' ;;
esac
`
			if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			cb := &ClaudeCLIBackend{BinaryPath: fake, PersistentStream: true, Broker: NewApprovalBroker(nil)}
			defer cb.Close()
			req := TurnRequest{SessionID: "session", TurnID: "turn", Mode: ModeAgent, Approval: ApprovalReview, Prompt: "ORIGINAL_USER_TEXT", Attachments: []ContextAttachment{{Kind: "file", Content: "PRIVATE_ATTACHMENT"}}, PrimaryRoot: dir, interactiveAt: time.Now()}
			var reviewSources []string
			req.bindReviewSource = func(source string) { reviewSources = append(reviewSources, source) }
			var m Message
			done := make(chan error, 1)
			finishes := 0
			go func() {
				done <- cb.RunTurn(ctx, req, func(ev Event) {
					if ev.Kind == EventTextDelta {
						m.applyTextDelta(ev)
					}
					if ev.Kind == EventDone {
						finishes++
					}
					if choice == "stop" && ev.Kind == EventTextDelta && ev.Text == "Still working." {
						cancel()
					}
				})
			}()
			if choice == "denied" {
				pending := pendingCommand(t, cb.Broker, req.SessionID)
				cb.Broker.ResolveRequest(req.SessionID, pending.ID, DecisionDeny)
			}
			err := <-done
			raw, _ := os.ReadFile(filepath.Join(dir, "retries"))
			retry := string(raw)
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("turn did not settle")
			}
			if choice == "stop" || choice == "denied" || choice == "completed" || choice == "no-session" {
				if retry != "" {
					t.Fatal("unexpected recovery")
				}
				if choice == "stop" && !errors.Is(err, context.Canceled) {
					t.Fatalf("stop: %v", err)
				}
				if choice == "no-session" && !strings.Contains(m.PlainText(), "Inspect UI") {
					t.Fatalf("missing local status: %q", m.PlainText())
				}
				return
			}
			if strings.Count(retry, "\n") != 1 || strings.Contains(retry, "PRIVATE_ATTACHMENT") || strings.Contains(retry, "ORIGINAL_USER_TEXT") {
				t.Fatalf("expected one fresh recovery request: %s", retry)
			}
			if finishes != 1 {
				t.Fatalf("terminal events %d", finishes)
			}
			if len(reviewSources) != 2 || reviewSources[0] == "" || reviewSources[1] == "" {
				t.Fatal("both the original and recovery requests must bind the chat review source")
			}
			if (reviewSources[0] != reviewSources[1]) != (choice == "disconnect") {
				t.Fatal("the review source should change only when the CLI process changes")
			}
			if choice == "disconnect" {
				args, _ := os.ReadFile(filepath.Join(dir, "args"))
				if !strings.Contains(string(args), "--resume\noriginal-session\n") || !strings.Contains(string(args), "--permission-prompt-tool\nstdio\n") {
					t.Fatalf("lost session or permissions on reconnect: %s", args)
				}
			}
			if choice == "twice" {
				if err == nil || !strings.Contains(m.PlainText(), "Inspect API") || !strings.Contains(m.PlainText(), "Inspect UI") || !strings.Contains(m.PlainText(), "恢复") {
					t.Fatalf("missing summary %q err=%v", m.PlainText(), err)
				}
			} else if err != nil || !strings.Contains(m.PlainText(), "Checking.") || !strings.HasSuffix(m.PlainText(), "Recovered report.") {
				t.Fatalf("did not preserve answer %q err=%v", m.PlainText(), err)
			}
		})
	}
}
