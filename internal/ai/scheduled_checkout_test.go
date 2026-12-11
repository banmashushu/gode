package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/ipc"
)

func TestScheduledCheckoutEditsIsolatedHEAD(t *testing.T) {
	root := t.TempDir()
	gitCmd := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %s (%v)", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	gitCmd("init", "-q")
	file := filepath.Join(root, "report.txt")
	if err := os.WriteFile(file, []byte("committed"), 0600); err != nil {
		t.Fatal(err)
	}
	gitCmd("add", "report.txt")
	gitCmd("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "base")
	head := gitCmd("rev-parse", "HEAD")
	if err := os.WriteFile(file, []byte("local unsaved-to-git changes"), 0600); err != nil {
		t.Fatal(err)
	}
	host, err := engine.New(root, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	host.SetMCPPolicy("Auto", false)
	manager := NewManager(host, NewSessionStore(t.TempDir()), nil)
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if calls == 1 {
			var messages struct {
				Messages []struct {
					Role    string
					Content any
				}
			}
			if err = json.Unmarshal(body, &messages); err != nil {
				return nil, err
			}
			if strings.Contains(fmt.Sprint(messages.Messages), root) {
				return nil, fmt.Errorf("main checkout leaked into request")
			}
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"edit","function":{"name":"editor_edit","arguments":"{\"path\":\"report.txt\",\"old_text\":\"committed\",\"new_text\":\"scheduled result\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		}
		return sseResponse(`{"choices":[{"delta":{"content":"Completed"},"finish_reason":"stop"}]}`), nil
	})}
	manager.RegisterBackend(&OpenAICompatBackend{Preset: config.AIProviderPreset{ID: "isolated", BaseURL: "http://example.invalid", Model: "test"}, Service: host, Broker: manager.Broker(), HTTPClient: client})
	store := NewScheduledStore(t.TempDir(), root)
	_, err = store.SaveTask(ScheduledTask{Name: "Isolated task", Prompt: "Update report.txt", BackendID: "isolated", Mode: ModeAgent, Approval: ApprovalAuto, Frequency: ScheduleOnce, FirstAt: time.Now().Add(-time.Minute), Enabled: true, ExecutionTarget: ScheduleWorktree})
	if err != nil {
		t.Fatal(err)
	}
	runner := StartScheduledRunner(manager, store, root, nil)
	t.Cleanup(runner.Close)
	run := awaitScheduledRun(t, store, RunSucceeded)
	if run.ExecutionRoot == "" {
		t.Fatal("run has no worktree")
	}
	for p, want := range map[string]string{file: "local unsaved-to-git changes", filepath.Join(run.ExecutionRoot, "report.txt"): "scheduled result"} {
		data, err := os.ReadFile(p)
		if err != nil || string(data) != want {
			t.Fatalf("%s: got %q %v; want %q", p, data, err, want)
		}
	}
	got := gitCmd("-C", run.ExecutionRoot, "rev-parse", "HEAD")
	if got != head || gitCmd("rev-parse", "HEAD") != head {
		t.Fatal("checkout or source HEAD moved")
	}
	if !strings.Contains(gitCmd("worktree", "list", "--porcelain"), "detached") {
		t.Fatal("expected an independent detached checkout")
	}
	historical, err := manager.Store().Load(run.ExecutionRoot, run.SessionID)
	if err != nil {
		t.Fatalf("missing checkout history: %v", err)
	}
	// Windows keeps a case-folded schedule-store path, while Git may return
	// the same worktree using the on-disk spelling.
	claimedRoot, err := os.Stat(run.ExecutionRoot)
	if err != nil {
		t.Fatal(err)
	}
	historyRoot, err := os.Stat(historical.WorkspaceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(claimedRoot, historyRoot) || historical.ID != run.SessionID {
		t.Fatalf("run %s in %q loaded session %s in %q", run.SessionID, run.ExecutionRoot, historical.ID, historical.WorkspaceRoot)
	}
	if len(historical.Messages) != 2 || historical.Messages[0].Text != "Update report.txt" ||
		!historical.Messages[1].Done || historical.Messages[1].PlainText() != "Completed" {
		t.Fatalf("incomplete checkout transcript: %+v", historical.Messages)
	}
	if _, err := manager.Store().Load(root, run.SessionID); !os.IsNotExist(err) {
		t.Fatalf("checkout session must be absent from the original workspace, got %v", err)
	}
	if ac, _ := host.ActiveContext(context.Background()); len(ac.OpenFiles) != 0 {
		t.Fatalf("scheduled edits opened a document in the foreground: %+v", ac)
	}
}

func TestScheduledWorktreeFailureNeverRunsInOriginal(t *testing.T) {
	root := t.TempDir()
	manager := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	called := make(chan struct{}, 1)
	b := &scheduledBackend{run: func(context.Context, TurnRequest, func(Event)) error { called <- struct{}{}; return nil }}
	manager.RegisterBackend(b)
	store := NewScheduledStore(t.TempDir(), root)
	_, err := store.SaveTask(ScheduledTask{Name: "Task", Prompt: "Report", BackendID: b.ID(), Frequency: ScheduleOnce, FirstAt: time.Now().Add(-time.Minute), Enabled: true, ExecutionTarget: ScheduleWorktree})
	if err != nil {
		t.Fatal(err)
	}
	runner := StartScheduledRunner(manager, store, root, nil)
	defer runner.Close()
	run := awaitScheduledRun(t, store, RunFailed)
	if len(called) > 0 || !strings.Contains(run.Error, "Git") {
		t.Fatalf("unexpected fallback or missing reason: %+v", run)
	}
}

func TestV1RunnerCannotClaimV2WorktreeTasks(t *testing.T) {
	store := NewScheduledStore(t.TempDir(), t.TempDir())
	oldOwner, err := store.lock("runner.lock", false)
	if err != nil {
		t.Fatal(err)
	}
	defer oldOwner.Close()
	path := filepath.Join(store.dir, "tasks.json")
	legacy := scheduleState{Version: 1, Tasks: []ScheduledTask{{ID: "one", Name: "Old task"}}, Runs: []ScheduledRun{{ID: "old-run", TaskID: "one", Status: RunRunning}}}
	writeLegacy := func() {
		t.Helper()
		data, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeLegacy()
	now := time.Now()
	if ok, err := store.AcquireRunner(now); ok || err == nil {
		t.Fatal("new runner interrupted an active v1 run")
	}
	legacy.Runs[0].Status = RunSucceeded
	writeLegacy()
	if ok, err := store.AcquireRunner(now); !ok || err != nil {
		t.Fatalf("old idle window should not block migration: %v", err)
	}
	defer store.ReleaseRunner()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var migrated scheduleState
	if err := json.Unmarshal(data, &migrated); err != nil {
		t.Fatal(err)
	}
	if migrated.Version != scheduleStoreVersion || len(migrated.Tasks) != 1 || migrated.Runs[0].Status != RunSucceeded {
		t.Fatalf("unsafe migration %+v", migrated)
	}
}

func TestScheduledCheckoutRejectsSubdirectoryAndRollsBackFailedIPC(t *testing.T) {
	root := t.TempDir()
	gitCmd := func(args ...string) string {
		c := exec.Command("git", args...)
		c.Dir = root
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return string(out)
	}
	gitCmd("init", "-q")
	gitCmd("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "init")
	sub := filepath.Join(root, "module")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(sub, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	m := NewManager(e, NewSessionStore(t.TempDir()), nil)
	m.RegisterBackend(&ClaudeCLIBackend{})
	store := NewScheduledStore(t.TempDir(), sub)
	r := ScheduledRunner{manager: m, store: store, root: sub}
	ctx := context.Background()
	run := ScheduledRun{ID: "fixture-run", SessionID: "fixture-session", ExecutionRoot: filepath.Join(store.dir, "worktrees", "fixture-run")}
	task := ScheduledTask{BackendID: "claude_cli", Permission: ScheduleRequireApproval, Mode: ModeAgent, ExecutionTarget: ScheduleWorktree}
	if _, err := r.prepareEnvironment(ctx, task, run); err == nil || !strings.Contains(err.Error(), "repository root") {
		t.Fatalf("subdirectory was expanded: %v", err)
	}
	r.root = root
	// Occupy this run's endpoint so the failure occurs after git worktree add.
	occupied, err := ipc.Listen(filepath.Join(store.dir, "tools", run.ID), e)
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	if _, err := r.prepareEnvironment(ctx, task, run); err == nil || !strings.Contains(err.Error(), "tool server") {
		t.Fatalf("expected post-checkout initialization failure: %v", err)
	}
	if _, err := os.Stat(run.ExecutionRoot); !os.IsNotExist(err) {
		t.Fatalf("checkout left behind: %v", err)
	}
	if n := strings.Count(gitCmd("worktree", "list", "--porcelain"), "worktree "); n != 1 {
		t.Fatalf("%d worktrees remain", n)
	}
}
