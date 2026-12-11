package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gode/internal/dap"
	"gode/internal/dap/daptest"
)

// newDebugWorkspace writes rel-path -> content files into a temp module and opens a
// headless engine on it.
func newDebugWorkspace(t *testing.T, files map[string]string) (*Engine, string) {
	t.Helper()
	root := t.TempDir()
	for rel, body := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	eng, err := New(root, "headless")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng, root
}

// withDebugBuild keeps the real target build in flight while the test inspects or changes the engine.
func withDebugBuild(t *testing.T, eng *Engine, root, module string, during func()) {
	t.Helper()
	err := daptest.DuringBuild(t, root, module, func(ctx context.Context, flags string) error {
		_, err := eng.DebugLaunch(ctx, dap.LaunchConfig{Mode: "debug", Program: ".", BuildFlags: flags})
		return err
	}, func(context.CancelFunc) { during() })
	if errors.Is(err, dap.ErrDelveNotFound) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatalf("launch Delve: %v", err)
	}
}

// waitDebugState polls DebugState until pred holds or the timeout elapses.
func waitDebugState(t *testing.T, eng *Engine, timeout time.Duration, pred func(*dap.Snapshot) bool) *dap.Snapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		snap, _ := eng.DebugState(context.Background())
		if snap != nil && pred(snap) {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for debug state; last=%+v", snap)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDebugStateStaysStartingWhileBuilding(t *testing.T) {
	const module = "example.com/starting"
	eng, root := newDebugWorkspace(t, map[string]string{
		"go.mod":  "module " + module + "\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	withDebugBuild(t, eng, root, module, func() {
		snap, err := eng.DebugState(t.Context())
		if err != nil || snap == nil || snap.State != "starting" {
			t.Fatalf("DebugState while compiling: %+v, %v", snap, err)
		}
	})
	snap, err := eng.DebugState(t.Context())
	if err != nil || snap == nil || snap.State == "starting" {
		t.Fatalf("DebugState after launch: %+v, %v", snap, err)
	}
}

// TestBreakpointsChangedDuringBuildTakeEffect: breakpoints toggled while Delve is still
// compiling (the session is not installed yet) must reach the debuggee, including a
// file whose breakpoints were all removed.
func TestBreakpointsChangedDuringBuildTakeEffect(t *testing.T) {
	const module = "example.com/bpbuild"
	eng, root := newDebugWorkspace(t, map[string]string{
		"go.mod":    "module " + module + "\n\ngo 1.24\n",
		"main.go":   "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tx := compute(41)\n\tfmt.Println(\"result:\", x)\n}\n",
		"helper.go": "package main\n\nfunc compute(v int) int {\n\tr := v + 1\n\treturn r\n}\n",
	})
	ctx := context.Background()
	mainPath := filepath.Join(root, "main.go")
	helperPath := filepath.Join(root, "helper.go")
	if _, err := eng.ToggleBreakpoint(ctx, mainPath, 6, "", "user"); err != nil {
		t.Fatal(err)
	}

	withDebugBuild(t, eng, root, module, func() {
		if added, err := eng.ToggleBreakpoint(ctx, mainPath, 6, "", "user"); err != nil || added {
			t.Fatalf("remove main breakpoint: added=%t, err=%v", added, err)
		}
		if added, err := eng.ToggleBreakpoint(ctx, helperPath, 4, "", "user"); err != nil || !added {
			t.Fatalf("add helper breakpoint: added=%t, err=%v", added, err)
		}
	})

	snap := waitDebugState(t, eng, 30*time.Second, func(s *dap.Snapshot) bool {
		return s.State == "paused" || s.State == "exited"
	})
	if snap.State != "paused" || filepath.Base(snap.CurrentPath) != "helper.go" || snap.CurrentLine != 4 {
		t.Fatalf("expected to stop at the breakpoint added during the build (helper.go:4), got state=%s at %s:%d",
			snap.State, filepath.Base(snap.CurrentPath), snap.CurrentLine)
	}
}

// TestChangedBreakpointFiles covers the diff DebugLaunch pushes after installing the
// client: every file whose breakpoints changed since they were sent, including files
// whose breakpoints were all removed (they must be sent as an empty list).
func TestChangedBreakpointFiles(t *testing.T) {
	bp := func(line int, cond string) dap.BreakpointSpec { return dap.BreakpointSpec{Line: line, Condition: cond} }
	cases := []struct {
		name          string
		sent, current map[string][]dap.BreakpointSpec
		want          []string
	}{
		{"unchanged", map[string][]dap.BreakpointSpec{"/a.go": {bp(1, "")}}, map[string][]dap.BreakpointSpec{"/a.go": {bp(1, "")}}, nil},
		{"all removed", map[string][]dap.BreakpointSpec{"/a.go": {bp(1, "")}}, map[string][]dap.BreakpointSpec{}, []string{"/a.go"}},
		{"new file", nil, map[string][]dap.BreakpointSpec{"/b.go": {bp(2, "")}}, []string{"/b.go"}},
		{"condition edited", map[string][]dap.BreakpointSpec{"/a.go": {bp(1, "")}}, map[string][]dap.BreakpointSpec{"/a.go": {bp(1, "x > 1")}}, []string{"/a.go"}},
		{"one of two removed", map[string][]dap.BreakpointSpec{"/a.go": {bp(1, ""), bp(2, "")}}, map[string][]dap.BreakpointSpec{"/a.go": {bp(1, "")}}, []string{"/a.go"}},
		{
			"mixed",
			map[string][]dap.BreakpointSpec{"/a.go": {bp(1, "")}, "/c.go": {bp(3, "")}},
			map[string][]dap.BreakpointSpec{"/b.go": {bp(2, "")}, "/c.go": {bp(3, "")}},
			[]string{"/a.go", "/b.go"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := changedBreakpointFiles(tc.sent, tc.current); !slices.Equal(got, tc.want) {
				t.Fatalf("changedBreakpointFiles = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestStopDropsLateSnapshotsFromStoppedSession: after Stop, a snapshot still emitted
// by the stopped client (e.g. a paused-state refresh that was in flight) must not
// reach the shared state; otherwise the UI sits on a fake "paused" whose buttons all
// fail with "no active debug session".
func TestStopDropsLateSnapshotsFromStoppedSession(t *testing.T) {
	eng, root := newDebugWorkspace(t, map[string]string{
		"go.mod":  "module example.com/stoplate\n\ngo 1.24\n",
		"main.go": "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tx := 41\n\ty := x + 1\n\tfmt.Println(\"result:\", y)\n}\n",
	})
	mainPath := filepath.Join(root, "main.go")
	if _, err := eng.ToggleBreakpoint(context.Background(), mainPath, 7, "", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.DebugLaunch(context.Background(), dap.LaunchConfig{Mode: "debug", Program: "."}); err != nil {
		t.Skipf("Delve unavailable: %v", err)
	}
	paused := waitDebugState(t, eng, 30*time.Second, func(s *dap.Snapshot) bool {
		return s.State == "paused" || s.State == "exited"
	})
	if paused.State != "paused" || paused.CurrentLine != 7 {
		t.Fatalf("expected pause at line 7, got %+v", paused)
	}

	eng.dapMu.RLock()
	sessionSeq := eng.dapLaunchSeq
	eng.dapMu.RUnlock()
	if _, err := eng.DebugControl(context.Background(), "stop"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	eng.applyDebugSnapshot(sessionSeq, *paused)

	snap, _ := eng.DebugState(context.Background())
	if snap.State != "exited" {
		t.Fatalf("DebugState after stop = %q, want \"exited\" (a late snapshot from the stopped session must be dropped)", snap.State)
	}
	if _, err := eng.DebugControl(context.Background(), "continue"); err == nil {
		t.Fatalf("expected continue after stop to report no active session")
	}
}
