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

type backgroundTestInput struct{ io.Writer }

func (backgroundTestInput) Close() error { return nil }

func TestClaudeBackgroundMissingSummary(t *testing.T) {
	// Use the real persistent reader with a simulated process clock. Do not
	// apply an idle timeout to a running task or a slow model response.
	for _, resumes := range []bool{false, true} {
		t.Run(map[bool]string{false: "silent", true: "slow summary"}[resumes], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()
				req := TurnRequest{Mode: ModeAgent, SessionID: "s", Prompt: "test", interactiveAt: time.Now()}
				proc := &claudeSessionProc{
					stdin: backgroundTestInput{io.Discard}, linesCh: make(chan string, 8),
					doneCh: make(chan struct{}), stopCh: make(chan struct{}),
					configSig: claudePersistentConfigSig("test", req, "", "", ""),
				}
				cb := &ClaudeCLIBackend{procs: map[string]*claudeSessionProc{"s": proc}}
				done := make(chan error, 1)
				go func() { done <- cb.runPersistentTurn(ctx, "test", req, func(Event) {}) }()
				synctest.Wait()
				proc.linesCh <- `{"type":"system","subtype":"task_started","task_id":"job","task_type":"local_bash","is_backgrounded":true}`
				proc.linesCh <- `{"type":"result","result":"Working."}`
				time.Sleep(time.Minute)
				select {
				case <-done:
					t.Fatal("abandoned an active task")
				default:
				}
				proc.linesCh <- `{"type":"system","subtype":"task_notification","task_id":"job","status":"completed"}`
				if resumes {
					proc.linesCh <- `{"type":"system","subtype":"status","status":"requesting"}`
				}
				time.Sleep(time.Minute)
				if resumes {
					select {
					case <-done:
						t.Fatal("abandoned the summary")
					default:
					}
					proc.linesCh <- `{"type":"result","result":"Finished."}`
				}
				err := <-done
				if resumes && err != nil || !resumes && (err == nil || !strings.Contains(err.Error(), "汇总")) {
					t.Fatalf("wrong continuation outcome: %v", err)
				}
			})
		})
	}
}

func TestClaudePersistentBackgroundContinuation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test CLI uses a shell")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	script := `#!/bin/sh
IFS= read -r first
echo '{"type":"system","subtype":"init","session_id":"session"}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"shell","name":"Bash","input":{"command":"example","run_in_background":true,"description":"Check build"}}]}}'
echo '{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"b","run_id":"run","task_type":"local_bash","description":"Check build"}]}'
echo '{"type":"system","subtype":"task_started","task_id":"b","run_id":"run","tool_use_id":"shell","task_type":"local_bash","description":"Check build","is_backgrounded":true}'
echo '{"type":"user","tool_use_result":{"backgroundTaskId":"b"},"message":{"content":[{"type":"tool_result","tool_use_id":"shell","content":"started"}]}}'
echo '{"type":"result","subtype":"success","result_index":0,"result":"Still working.","total_cost_usd":0.01,"usage":{"output_tokens":1}}'
while [ ! -f finish ]; do sleep 0.02; done
echo '{"type":"system","subtype":"task_updated","task_id":"b","run_id":"run","patch":{"status":"completed"}}'
echo '{"type":"system","subtype":"task_notification","task_id":"b","run_id":"run","tool_use_id":"shell","status":"completed","summary":"Build completed"}'
echo '{"type":"system","subtype":"background_tasks_changed","tasks":[]}'
echo '{"type":"system","subtype":"init","session_id":"session"}'
echo '{"type":"result","subtype":"success","result_index":1,"result":"Final report.","total_cost_usd":0.03,"usage":{"output_tokens":2}}'
IFS= read -r second
echo '{"type":"result","subtype":"success","result_index":2,"result":"Next answer."}'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()
	cb := &ClaudeCLIBackend{BinaryPath: bin, PersistentStream: true}
	mgr.RegisterBackend(cb)
	s := NewDraftSession(dir, cb.ID(), cb.Kind(), "opus", ModeAgent, ApprovalReview)
	if err := mgr.SendPrompt(s, cb.ID(), "check", nil, false); err != nil {
		t.Fatal(err)
	}
	defer mgr.Cancel(s.ID)
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap, running, _, _ := mgr.SnapshotSession(s.ID)
		if snap.Messages[1].PlainText() == "Still working." || !running {
			if !running || snap.Messages[1].Done || !snap.Messages[1].Blocks[0].Tool.Running || len(snap.Messages[1].BackgroundTasks) != 1 {
				t.Fatalf("first result ended an active background task: running=%t, reply=%+v", running, snap.Messages[1])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no interim result")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !mgr.QueueFollowUp(s.ID, "next question") {
		t.Fatal("follow-up rejected")
	}
	if err := os.WriteFile(filepath.Join(dir, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		saved, err := mgr.Store().Load(dir, s.ID)
		if err == nil && len(saved.Messages) == 4 && saved.Messages[3].Done {
			first := saved.Messages[1]
			if first.PlainText() != "Still working.\nFinal report." || !first.Done || saved.Messages[3].PlainText() != "Next answer." || first.Blocks[0].Tool.Running || saved.OutputTokens != 3 || saved.CostUSD != 0.03 {
				t.Fatalf("lost continuation, mixed turns or double-billed: %+v", saved)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no final transcript")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestClaudeBackgroundLifecycle(t *testing.T) {
	var tasks []BackgroundTask
	var message Message
	done := 0
	p := newClaudeStreamParser(func(ev Event) {
		switch ev.Kind {
		case EventBackgroundUpdate:
			tasks = ev.BackgroundTasks
		case EventSubagentUpdate:
			message.updateSubagent(*ev.Subagent)
		case EventTextDelta:
			message.applyTextDelta(ev)
		case EventDone:
			done++
		}
	})
	p.background = &claudeBackground{}
	p.FeedLine(`{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_type":"local_agent","task_id":"a","run_id":"one","description":"Check service"},{"task_type":"local_bash","task_id":"b","description":"Run tests"}]}`)
	p.FeedLine(`{"type":"system","subtype":"task_started","task_type":"local_agent","task_id":"a","run_id":"one","tool_use_id":"call","is_backgrounded":true}`)
	p.FeedLine(`{"type":"result","result":"Checking."}`)
	if done != 0 || len(tasks) != 2 || tasks[0].ToolID != "call" || tasks[0].Title != "Check service" {
		t.Fatalf("wrong launch: %v", tasks)
	}
	launch := tasks
	p.FeedLine(`{"type":"system","subtype":"task_notification","task_id":"a","run_id":"old","status":"failed"}`)
	p.FeedLine(`{"type":"system","subtype":"task_progress","task_id":"a","run_id":"one","last_tool_name":"Read"}`)
	if tasks[0].Status != "in_progress" || tasks[0].Detail != "Read" || len(message.Subagents) != 1 || message.Subagents[0].Status != "in_progress" {
		t.Fatal("stale run masked live progress")
	}
	p.FeedLine(`{"type":"system","subtype":"task_notification","task_id":"a","run_id":"one","status":"completed","summary":"Checked"}`)
	p.FeedLine(`{"type":"system","subtype":"task_progress","task_id":"a","last_tool_name":"Late"}`)
	p.FeedLine(`{"type":"system","subtype":"init","session_id":"s"}`)
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"text","text":"One finished."}]}}`)
	p.FeedLine(`{"type":"result","result":"One finished."}`)
	if done != 0 || tasks[0].Status != "done" || tasks[0].Detail != "Checked" || launch[0].Status != "in_progress" || len(message.Subagents) != 1 || message.Subagents[0].Status != "done" {
		t.Fatalf("lost intermediate state: %v", tasks)
	}
	p.FeedLine(`{"type":"system","subtype":"task_updated","task_id":"b","patch":{"status":"failed","error":"test failed"}}`)
	p.FeedLine(`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`)
	p.FeedLine(`{"type":"system","subtype":"init","session_id":"s"}`)
	p.FeedLine(`{"type":"result","result":"Report."}`)
	if done != 1 || tasks[1].Status != "failed" || message.PlainText() != "Checking.\nOne finished.\nReport." {
		t.Fatalf("incorrect final state: %v, %q, done=%d", tasks, message.PlainText(), done)
	}
}

func TestClaudeBackgroundResultBoundaries(t *testing.T) {
	const start = `{"type":"system","subtype":"task_started","task_id":"b","task_type":"local_bash","is_backgrounded":true}`
	const result = `{"type":"result","stop_reason":"end_turn","result":"Still working."}`
	for _, tc := range []struct {
		name     string
		lines    []string
		wantDone bool
	}{
		{"prose alone", []string{result}, true},
		{"foreground", []string{`{"type":"system","subtype":"task_started","task_id":"b","task_type":"local_bash"}`, result}, true},
		{"ambient", []string{`{"type":"system","subtype":"task_started","task_id":"a","task_type":"local_agent","ambient":true,"is_backgrounded":true}`, result}, true},
		{"nested", []string{`{"type":"system","subtype":"task_started","task_id":"a","task_type":"local_agent","parent_tool_use_id":"child","is_backgrounded":true}`, result}, true},
		{"early completion", []string{start, `{"type":"system","subtype":"task_notification","task_id":"b","status":"completed"}`, result}, false},
		{"agent launch", []string{`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"agent","name":"Agent","input":{"description":"Check service"}}]}}`, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"agent","content":"started"}]},"tool_use_result":{"status":"async_launched","agentId":"task-a"}}`, result}, false},
		{"error", []string{start, `{"type":"result","is_error":true,"result":"Failure"}`}, true},
		{"cancelled", []string{start, `{"type":"result","stop_reason":"cancelled"}`}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newClaudeStreamParser(func(Event) {})
			p.background = &claudeBackground{}
			for _, line := range tc.lines {
				p.FeedLine(line)
			}
			if p.sawDone != tc.wantDone {
				t.Fatalf("ended=%v, want %v", p.sawDone, tc.wantDone)
			}
		})
	}
}

func TestClaudeBackgroundRunOnlyAndLateNotification(t *testing.T) {
	p := newClaudeStreamParser(func(Event) {})
	p.background = &claudeBackground{}
	p.FeedLine(`{"type":"system","subtype":"task_started","task_type":"local_bash","task_id":"task","run_id":"r","is_backgrounded":true}`)
	p.FeedLine(`{"type":"system","subtype":"task_updated","run_id":"r","patch":{"status":"completed"}}`)
	if p.background.running() {
		t.Fatal("run-only completion left the task waiting")
	}
	p.FeedLine(`{"type":"system","subtype":"task_started","task_type":"local_bash","task_id":"task","run_id":"r2","is_backgrounded":true}`)
	p.FeedLine(`{"type":"system","subtype":"task_notification","task_id":"task","run_id":"r","status":"failed"}`)
	if !p.background.running() {
		t.Fatal("stale run finished a resumed job")
	}
	p.FeedLine(`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`)
	if p.background.tasks[0].Status != "interrupted" {
		t.Fatal("missing item should not imply success")
	}
	p.FeedLine(`{"type":"system","subtype":"task_notification","task_id":"task","run_id":"r2","status":"failed"}`)
	if p.background.tasks[0].Status != "failed" {
		t.Fatal("terminal notification must replace unknown status")
	}
}

func TestClaudeBackgroundStopAndExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test CLI uses a shell")
	}
	for _, cancelTurn := range []bool{true, false} {
		t.Run(map[bool]string{true: "stop", false: "unexpected exit"}[cancelTurn], func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "claude")
			script := `#!/bin/sh
IFS= read -r first
echo '{"type":"system","subtype":"task_started","task_id":"b","task_type":"local_bash","is_backgrounded":true}'
echo '{"type":"result","result":"Started."}'
`
			if cancelTurn {
				script += "IFS= read -r interrupt\n"
			}
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			cb := &ClaudeCLIBackend{BinaryPath: bin, PersistentStream: true}
			defer cb.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			err := cb.RunTurn(ctx, TurnRequest{SessionID: "test", Mode: ModeAgent, PrimaryRoot: dir, Prompt: "run", interactiveAt: time.Now()}, func(ev Event) {
				if cancelTurn && ev.Kind == EventTextDelta {
					cancel()
				}
			})
			if err == nil || errors.Is(err, context.DeadlineExceeded) || cancelTurn != errors.Is(err, context.Canceled) {
				t.Fatalf("incorrect terminal error: %v", err)
			}
		})
	}
}

func TestClaudeBackgroundOutOfOrder(t *testing.T) {
	const (
		start     = `{"type":"system","subtype":"task_started","task_type":"local_agent","task_id":"a","run_id":"r1","tool_use_id":"one","description":"Review","is_backgrounded":true}`
		restart   = `{"type":"system","subtype":"task_started","task_type":"local_agent","task_id":"a","run_id":"r2","tool_use_id":"two","description":"Review","is_backgrounded":true}`
		interrupt = `{"type":"system","subtype":"task_updated","task_id":"a","run_id":"r1","patch":{"status":"interrupted"}}`
		resumed   = `{"type":"system","subtype":"task_notification","task_id":"a","run_id":"r2","status":"completed","summary":"Checked"}`
		shell     = `{"type":"system","subtype":"task_started","task_type":"local_bash","task_id":"b","run_id":"rb","is_backgrounded":true}`
		shellDone = `{"type":"system","subtype":"task_notification","task_id":"b","run_id":"rb","status":"completed"}`
		empty     = `{"type":"system","subtype":"background_tasks_changed","tasks":[]}`
		assistant = `{"type":"assistant","uuid":"same","message":{"content":[{"type":"text","text":"Waiting."}]}}`
		partial   = `{"type":"result","result":"Waiting."}`
		final     = `{"type":"result","result":"Final answer."}`
	)
	for _, tc := range []struct {
		name        string
		lines       []string
		agentStatus string
		timeout     bool
	}{
		{"late cancellation", []string{start, partial, interrupt, `{"type":"system","subtype":"task_notification","task_id":"a","run_id":"r1","status":"cancelled"}`, final}, "cancelled", false},
		{"late denial", []string{start, partial, interrupt, `{"type":"system","subtype":"task_notification","task_id":"a","run_id":"r1","status":"denied"}`, final}, "cancelled", false},
		{"late failure", []string{start, partial, interrupt, `{"type":"system","subtype":"task_notification","task_id":"a","run_id":"r1","status":"failed"}`, final}, "failed", false},
		{"new run before old terminal", []string{start, partial, restart, interrupt, resumed, final}, "done", false},
		{"old launch reply after restart", []string{
			`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"one","name":"Agent","input":{"run_in_background":true}}]}}`,
			start, partial, restart,
			`{"type":"user","tool_use_result":{"status":"async_launched","agentId":"a"},"message":{"content":[{"type":"tool_result","tool_use_id":"one","content":"Started"}]}}`,
			`{"type":"system","subtype":"task_notification","task_id":"a","status":"completed"}`, final,
		}, "done", false},
		{"new launch reply before restart", []string{
			start, partial,
			`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"two","name":"Agent","input":{"description":"Resume","run_in_background":true}}]}}`,
			`{"type":"user","tool_use_result":{"status":"async_launched","agentId":"a"},"message":{"content":[{"type":"tool_result","tool_use_id":"two","content":"Started"}]}}`,
			// task_started may omit tool_use_id after the launch reply.
			strings.Replace(restart, `"tool_use_id":"two",`, "", 1), interrupt, partial, resumed, final,
		}, "done", false},
		{"restart without background flag", []string{start, partial, strings.Replace(restart, `,"is_backgrounded":true`, "", 1), interrupt, resumed, final}, "done", false},
		{"cancelled in snapshot", []string{start, partial, interrupt, `{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"a","task_type":"local_agent","run_id":"r1","status":"cancelled"}]}`, final}, "cancelled", false},
		{"old terminal before new run", []string{start, partial, interrupt, restart, resumed, final}, "done", false},
		{"same tool in new run", []string{start, partial, interrupt, strings.Replace(restart, "two", "one", 1), resumed, final}, "done", false},
		{"empty snapshot before first result", []string{shell, empty, partial, shellDone, final}, "", false},
		{"empty snapshot without summary", []string{shell, empty, partial}, "", true},
		{"replayed envelope", []string{shell, assistant, partial, shellDone, assistant}, "", true},
		{"empty envelope", []string{shell, partial, shellDone, `{"type":"assistant","message":{"content":[]}}`}, "", true},
		{"empty delta", []string{shell, partial, shellDone, `{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":""}}}`}, "", true},
		{"invalid control", []string{shell, partial, shellDone, `{"type":"control_request"}`}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				req := TurnRequest{SessionID: "s", CLISessionID: "existing", Mode: ModeAgent, interactiveAt: time.Now(), Prompt: "check"}
				proc := &claudeSessionProc{
					stdin: backgroundTestInput{io.Discard}, linesCh: make(chan string, 16),
					doneCh: make(chan struct{}), stopCh: make(chan struct{}),
					configSig: claudePersistentConfigSig("test", req, "", "", ""),
				}
				b := &ClaudeCLIBackend{procs: map[string]*claudeSessionProc{"s": proc}}
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				var msg Message
				var retries int
				done := make(chan error, 1)
				go func() {
					done <- b.runPersistentTurn(ctx, "test", req, func(ev Event) {
						switch ev.Kind {
						case EventAgentRecovery:
							retries++
						case EventSubagentUpdate:
							msg.updateSubagent(*ev.Subagent)
						case EventTextDelta:
							msg.applyTextDelta(ev)
						}
					})
				}()
				synctest.Wait()
				for _, line := range tc.lines {
					proc.linesCh <- line
					time.Sleep(100 * time.Millisecond)
				}
				err := <-done
				if retries != 0 {
					t.Fatalf("unexpected recovery attempts: %d", retries)
				}
				if tc.timeout {
					if !errors.Is(err, errClaudeNoSummary) {
						t.Fatalf("lost bounded wait for summary: %v", err)
					}
				} else if err != nil || !strings.HasSuffix(msg.PlainText(), "Final answer.") {
					t.Fatalf("final reply %q, err=%v", msg.PlainText(), err)
				}
				if tc.agentStatus != "" && (len(msg.Subagents) != 1 || msg.Subagents[0].Status != tc.agentStatus) {
					t.Fatalf("expected one %s agent, got %+v", tc.agentStatus, msg.Subagents)
				}
			})
		})
	}
}

func TestClaudeBackgroundCompletionBeforeLaunchReply(t *testing.T) {
	m := &Manager{}
	rt := &SessionRuntime{Session: &Session{Messages: []Message{{Role: "assistant"}}}}
	p := newClaudeStreamParser(func(e Event) { m.applyEvent(rt, 0, e, nil) })
	p.background = &claudeBackground{}
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"shell","name":"Bash","input":{"command":"example","run_in_background":true}}]}}`)
	p.FeedLine(`{"type":"system","subtype":"task_started","task_id":"job","tool_use_id":"shell","task_type":"local_bash","is_backgrounded":true}`)
	p.FeedLine(`{"type":"system","subtype":"task_notification","task_id":"job","tool_use_id":"shell","status":"failed","summary":"Compile failed"}`)
	p.FeedLine(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"shell","content":"Started job"}]},"tool_use_result":{"backgroundTaskId":"job"}}`)
	tbl := rt.Session.Messages[0].Blocks[0].Tool
	if !tbl.IsError || tbl.Running || tbl.Output != "Compile failed" {
		t.Fatalf("lost terminal result: %+v", tbl)
	}
}
