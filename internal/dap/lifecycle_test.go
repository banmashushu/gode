package dap

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"gode/internal/dap/daptest"
)

func requireDlv(t *testing.T) {
	t.Helper()
	if _, err := findDlv(); err != nil {
		t.Skipf("dlv not installed: %v", err)
	}
}

// writeModule creates a temporary Go module from rel-path -> content pairs.
func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A successful Delve build need not produce any DAP output. Observe the real
// client while go build has reached the target compiler, before configurationDone.
func TestStartReportsStartingWhileBuilding(t *testing.T) {
	requireDlv(t)
	const module = "example.com/startingstate"
	dir := writeModule(t, map[string]string{
		"go.mod":  "module " + module + "\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	var adapter *connectedAdapter
	var client *Client
	connected := make(chan *connectedAdapter, 1)
	// The gate always joins launch before returning, including on a failed assertion.
	t.Cleanup(func() {
		if adapter != nil {
			_ = adapter.client.Close()
		}
	})
	err := daptest.DuringBuild(t, dir, module, func(ctx context.Context, flags string) error {
		var err error
		adapter, err = connectAdapter(ctx, dir, LaunchConfig{Mode: "debug", Program: ".", BuildFlags: flags}, nil)
		if err != nil {
			return err
		}
		connected <- adapter
		client, err = adapter.launch(ctx, nil)
		return err
	}, func(context.CancelFunc) {
		if st := (<-connected).client.Snapshot().State; st != "starting" {
			t.Errorf("client while compiling = %q, want starting", st)
		}
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if st := client.Snapshot().State; st == "starting" {
		t.Fatalf("launch returned but the session still reports %q", st)
	}
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer waitCancel()
	if snap := client.WaitUntilStopped(waitCtx); snap.State != "exited" {
		t.Fatalf("expected program to run to exit, got %q", snap.State)
	}
}

// TestCloseTerminatesOnlyLaunchedDebuggees: stopping (or restarting) an attach session
// must detach and leave the attached process alive; only processes Delve launched
// itself are terminated on disconnect.
func TestCloseTerminatesOnlyLaunchedDebuggees(t *testing.T) {
	cases := []struct {
		name          string
		cfg           LaunchConfig
		wantTerminate bool
	}{
		{"debug", LaunchConfig{Mode: "debug", Program: "."}, true},
		{"test", LaunchConfig{Mode: "test", Program: "./pkg"}, true},
		{"attach", LaunchConfig{Mode: "attach", ProcessID: 4242}, false},
		{"attach by pid", LaunchConfig{ProcessID: 4242}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newFakeClient(t, tc.cfg, false, nil, nil)
			if err := c.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			reqs := f.requests("disconnect")
			if len(reqs) != 1 {
				t.Fatalf("expected one disconnect request, got %d", len(reqs))
			}
			var args struct {
				TerminateDebuggee *bool `json:"terminateDebuggee"`
			}
			if err := json.Unmarshal(reqs[0].Arguments, &args); err != nil || args.TerminateDebuggee == nil {
				t.Fatalf("disconnect arguments %s lack terminateDebuggee (err=%v)", reqs[0].Arguments, err)
			}
			if *args.TerminateDebuggee != tc.wantTerminate {
				t.Fatalf("terminateDebuggee = %v, want %v", *args.TerminateDebuggee, tc.wantTerminate)
			}
		})
	}
}

// TestStopAttachSessionLeavesProcessRunning drives real Delve: after attaching to a
// running process and closing the session, the process must still be alive so the
// debug panel's Restart can attach to the same PID again.
func TestStopAttachSessionLeavesProcessRunning(t *testing.T) {
	requireDlv(t)
	dir := writeModule(t, map[string]string{
		"go.mod":  "module example.com/attachee\n\ngo 1.24\n",
		"main.go": "package main\n\nimport \"time\"\n\nfunc main() {\n\tfor {\n\t\ttime.Sleep(50 * time.Millisecond)\n\t}\n}\n",
	})
	bin := filepath.Join(dir, "attachee")
	build := exec.Command("go", "build", "-gcflags=all=-N -l", "-o", bin, ".")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	target := exec.Command(bin)
	if err := target.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = target.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = target.Process.Kill()
		<-exited
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := Start(ctx, dir, LaunchConfig{Mode: "attach", ProcessID: target.Process.Pid}, nil, nil)
	if err != nil {
		t.Skipf("cannot attach with Delve here: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-exited:
		t.Fatalf("closing an attach session killed the attached process")
	case <-time.After(700 * time.Millisecond):
	}
}

// TestWaitUntilStoppedKeepsWaitingWhileStarting: a session that has not started
// running yet has not stopped either, so WaitUntilStopped must keep waiting.
func TestWaitUntilStoppedKeepsWaitingWhileStarting(t *testing.T) {
	c, _ := newFakeClient(t, LaunchConfig{Mode: "debug", Program: "."}, false, nil, nil)
	if st := c.Snapshot().State; st != "starting" {
		t.Fatalf("a freshly connected client must report \"starting\", got %q", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	begin := time.Now()
	snap := c.WaitUntilStopped(ctx)
	if elapsed := time.Since(begin); elapsed < 100*time.Millisecond {
		t.Fatalf("WaitUntilStopped returned after %v with state %q; it must wait while starting", elapsed, snap.State)
	}
}

// stateRecorder collects every snapshot state a Client emits.
type stateRecorder struct {
	mu     sync.Mutex
	states []string
}

func (r *stateRecorder) record(s Snapshot) {
	r.mu.Lock()
	r.states = append(r.states, s.State)
	r.mu.Unlock()
}

// pausedSince reports whether a "paused" state was emitted after the first n states
// (the read loop's own teardown may still emit "exited" then, which is fine).
func (r *stateRecorder) pausedSince(n int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.states[n:], "paused")
}

func (r *stateRecorder) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.states)
}

// TestPausedRefreshInFlightDuringCloseIsDiscarded: a stop event's paused-state refresh
// that is still waiting on Delve when the user presses Stop must not land afterwards
// and flip the closed session back to "paused" (observed as exited → exited → paused).
func TestPausedRefreshInFlightDuringCloseIsDiscarded(t *testing.T) {
	gate := make(chan struct{})
	rec := &stateRecorder{}
	c, f := newFakeClient(t, LaunchConfig{Mode: "debug", Program: "."}, true, rec.record, func(f *fakeDAP, req dapMessage) {
		if req.Command == "threads" {
			go func() {
				<-gate
				f.reply(req, true, map[string]any{"threads": []map[string]any{{"id": 1, "name": "main"}}})
			}()
			return
		}
		f.reply(req, true, nil)
	})
	refreshed := make(chan struct{})
	go func() {
		c.refreshPausedState(1, "breakpoint")
		close(refreshed)
	}()
	f.waitRequest("threads", 2*time.Second)

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	afterClose := rec.len()
	close(gate)
	select {
	case <-refreshed:
	case <-time.After(5 * time.Second):
		t.Fatalf("paused-state refresh never finished")
	}
	if st := c.Snapshot().State; st != "exited" {
		t.Fatalf("state after Stop = %q, want \"exited\"", st)
	}
	if rec.pausedSince(afterClose) {
		t.Fatalf("closed session emitted a \"paused\" snapshot after Close returned")
	}
}

// TestStopEventAfterCloseIsIgnored: a "stopped" event processed after Close (the
// refresh starts once the session is already closing) must not resurrect it either.
func TestStopEventAfterCloseIsIgnored(t *testing.T) {
	rec := &stateRecorder{}
	c, _ := newFakeClient(t, LaunchConfig{Mode: "debug", Program: "."}, false, rec.record, nil)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	afterClose := rec.len()
	c.refreshPausedState(1, "breakpoint")
	if st := c.Snapshot().State; st != "exited" {
		t.Fatalf("state after a late stop event = %q, want \"exited\"", st)
	}
	if rec.pausedSince(afterClose) {
		t.Fatalf("closed session emitted a \"paused\" snapshot after Close returned")
	}
}
