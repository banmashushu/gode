package dap

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNormalizeProgram(t *testing.T) {
	root := t.TempDir()
	cmdWeb := filepath.Join(root, "cmd", "web")
	if err := os.MkdirAll(cmdWeb, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdWeb, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdWeb, "wire_gen.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		in   string
		want string
	}{
		{"", "."},
		{".", "."},
		{"cmd/web", "./cmd/web"},
		{"./cmd/web", "./cmd/web"},
		{"cmd/web/main.go", "./cmd/web"},
		{"./cmd/web/main.go", "./cmd/web"},
		{filepath.Join(cmdWeb, "main.go"), cmdWeb},
	}
	for _, tc := range tests {
		if got := normalizeProgram(root, tc.in); got != tc.want {
			t.Errorf("normalizeProgram(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestEnsurePathInEnv(t *testing.T) {
	sep := string(filepath.ListSeparator)
	env := []string{"HOME=/tmp", "PATH=/usr/bin" + sep + "/bin"}
	out := ensurePathInEnv(env, "/opt/go/bin", "/usr/bin", "/opt/dlv/bin")
	var gotPath string
	for _, kv := range out {
		if strings.HasPrefix(kv, "PATH=") {
			gotPath = kv[len("PATH="):]
		}
	}
	parts := filepath.SplitList(gotPath)
	if len(parts) != 4 || parts[0] != "/opt/go/bin" || parts[1] != "/opt/dlv/bin" {
		t.Fatalf("unexpected PATH: %v", parts)
	}
}

func TestBuildErrorSummarySkipsNoise(t *testing.T) {
	c := &Client{
		snap: Snapshot{
			Output: []string{
				"WARNING: undefined behavior - version of Delve is too old",
				"Type 'dlv help' for list of commands.",
				"Build Error: go build ./cmd/web",
				"./cmd/web/main.go:12:5: undefined: foo",
			},
		},
	}
	got := c.buildErrorSummary()
	if strings.Contains(got, "WARNING: undefined behavior") || strings.Contains(got, "Type 'dlv help'") {
		t.Fatalf("expected noise filtered out, got %q", got)
	}
	if !strings.Contains(got, "undefined: foo") {
		t.Fatalf("expected compiler error retained, got %q", got)
	}
}

func TestStartDebugMainBreakpointStepEvalOutputAndCleanup(t *testing.T) {
	if _, err := findDlv(); err != nil {
		t.Skipf("dlv not installed: %v", err)
	}
	dir := t.TempDir()
	goMod := "module example.com/dbgdemo\n\ngo 1.24\n"
	mainGo := `package main

import "fmt"

func main() {
	x := 41
	y := x + 1
	fmt.Println("result:", y)
}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainPath, []byte(mainGo), 0o644); err != nil {
		t.Fatal(err)
	}

	pausedCh := make(chan Snapshot, 8)
	exitedCh := make(chan Snapshot, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client, err := Start(ctx, dir, LaunchConfig{
		Mode:    "debug",
		Program: ".",
	}, map[string][]BreakpointSpec{
		mainPath: {{Line: 7}},
	}, func(s Snapshot) {
		switch s.State {
		case "paused":
			select {
			case pausedCh <- s:
			default:
			}
		case "exited":
			select {
			case exitedCh <- s:
			default:
			}
		}
	})
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skipf("sandbox blocks loopback dlv dap TCP: %v", err)
		}
		t.Fatalf("Start failed: %v", err)
	}
	tempBin := client.tempBin
	defer client.Close()

	// Wait for breakpoint at line 7
	select {
	case snap := <-pausedCh:
		if snap.CurrentLine != 7 {
			t.Fatalf("expected pause at line 7, got %d", snap.CurrentLine)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for breakpoint; snap=%+v", client.Snapshot())
	}

	// Step over line 7 -> line 8 and evaluate y == 42
	if err := client.StepOver(ctx); err != nil {
		t.Fatalf("StepOver failed: %v", err)
	}
	select {
	case snap := <-pausedCh:
		if snap.CurrentLine != 8 {
			t.Fatalf("expected pause at line 8 after StepOver, got %d", snap.CurrentLine)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for StepOver pause")
	}

	val, typ, err := client.Evaluate(ctx, "y", 0)
	if err != nil {
		t.Fatalf("Evaluate(y) failed: %v", err)
	}
	if val != "42" || typ != "int" {
		t.Fatalf("Evaluate(y) = (%q, %q), want (\"42\", \"int\")", val, typ)
	}

	// Continue to exit and verify target stdout ("result: 42") was captured!
	if err := client.Continue(ctx); err != nil {
		t.Fatalf("Continue failed: %v", err)
	}
	select {
	case <-exitedCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for exit")
	}
	time.Sleep(150 * time.Millisecond)
	snap := client.Snapshot()
	if !slices.Contains(snap.Output, "result: 42") {
		t.Fatalf("expected target stdout 'result: 42' in Output, got %q", snap.Output)
	}

	// Ensure workspace was NOT littered with __debug_bin* files
	entries, _ := os.ReadDir(dir)
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "__debug_bin") {
			t.Fatalf("dlv littered workspace with %s", ent.Name())
		}
	}

	// Close cleans up tempBin
	_ = client.Close()
	if tempBin != "" {
		if _, err := os.Stat(tempBin); !os.IsNotExist(err) {
			t.Fatalf("expected tempBin %s to be removed on Close", tempBin)
		}
	}
}

func TestStartDebugTestModeAndBuildErrorDetail(t *testing.T) {
	if _, err := findDlv(); err != nil {
		t.Skipf("dlv not installed: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/testdbg\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(dir, "pkg", "mathx")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	testPath := filepath.Join(pkgDir, "add_test.go")
	testSrc := `package mathx

import "testing"

func TestAdd(t *testing.T) {
	a := 10
	b := 32
	if a+b != 42 {
		t.Fatalf("got %d", a+b)
	}
}
`
	if err := os.WriteFile(testPath, []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Test mode with relative path without "./" (should normalize cleanly to ./pkg/mathx)
	pausedCh := make(chan Snapshot, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := Start(ctx, dir, LaunchConfig{
		Mode:    "test",
		Program: "pkg/mathx",
		Args:    []string{"-test.run", "^TestAdd$"},
	}, map[string][]BreakpointSpec{
		testPath: {{Line: 8}},
	}, func(s Snapshot) {
		if s.State == "paused" {
			select {
			case pausedCh <- s:
			default:
			}
		}
	})
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skipf("sandbox blocks loopback dlv dap TCP: %v", err)
		}
		t.Fatalf("test mode Start failed: %v", err)
	}
	select {
	case snap := <-pausedCh:
		if snap.CurrentLine != 8 {
			t.Fatalf("expected pause at line 8, got %d", snap.CurrentLine)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for test breakpoint")
	}
	_ = c.Close()

	// 2. Build error on root "." (no Go files) must include real build detail in error
	ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel2()
	_, err = Start(ctx2, dir, LaunchConfig{
		Mode:    "debug",
		Program: ".",
	}, nil, nil)
	if err == nil {
		t.Fatalf("expected build error when debugging empty root dir")
	}
	if !strings.Contains(err.Error(), "no Go files") {
		t.Fatalf("expected enriched error containing 'no Go files', got: %v", err)
	}
}

func TestNormalizeExceptionFilters(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil", nil, nil},
		{"empty and whitespace", []string{"", "   ", "\t"}, nil},
		{"legacy alias mapped", []string{"runtime.fatalpanic"}, []string{"runtime-fatal-throw"}},
		{"legacy alias and canonical deduplicated", []string{" runtime.fatalpanic ", "unrecovered-panic", "runtime-fatal-throw", "unrecovered-panic"}, []string{"runtime-fatal-throw", "unrecovered-panic"}},
		{"canonical preserved in order", []string{"unrecovered-panic", "runtime-fatal-throw"}, []string{"unrecovered-panic", "runtime-fatal-throw"}},
		{"custom filters preserved and deduplicated", []string{" panic ", "fatal", "panic"}, []string{"panic", "fatal"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeExceptionFilters(tc.in)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("NormalizeExceptionFilters(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestHandshakeAlwaysSendsExceptionBreakpointsAndNormalizesAliases(t *testing.T) {
	t.Run("empty filters still sent during handshake to disable Delve defaults", func(t *testing.T) {
		cfg := LaunchConfig{
			Mode:             "debug",
			Program:          ".",
			ExceptionFilters: nil,
		}
		c, f := newFakeClient(t, cfg, false, nil, nil)
		defer func() { _ = c.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.handshake(ctx, cfg, nil, nil); err != nil {
			t.Fatalf("handshake failed: %v", err)
		}

		cmds := f.allCommands()
		excIdx := slices.Index(cmds, "setExceptionBreakpoints")
		cfgIdx := slices.Index(cmds, "configurationDone")
		if excIdx < 0 || cfgIdx < 0 || excIdx >= cfgIdx {
			t.Fatalf("expected setExceptionBreakpoints before configurationDone, got commands %v", cmds)
		}
		reqs := f.requests("setExceptionBreakpoints")
		if len(reqs) != 1 {
			t.Fatalf("expected 1 setExceptionBreakpoints request, got %d", len(reqs))
		}
		if !strings.Contains(string(reqs[0].Arguments), `"filters":[]`) {
			t.Fatalf("expected explicit empty filters array on wire, got %s", string(reqs[0].Arguments))
		}
		if len(c.Snapshot().ExceptionFilters) != 0 {
			t.Fatalf("expected empty Snapshot.ExceptionFilters, got %v", c.Snapshot().ExceptionFilters)
		}
	})

	t.Run("empty filters handshake ignores unsupported adapter error", func(t *testing.T) {
		cfg := LaunchConfig{
			Mode:             "debug",
			Program:          ".",
			ExceptionFilters: nil,
		}
		c, f := newFakeClient(t, cfg, false, nil, nil)
		defer func() { _ = c.Close() }()
		f.mu.Lock()
		f.exceptionFilterErr = "setExceptionBreakpoints not supported"
		f.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.handshake(ctx, cfg, nil, nil); err != nil {
			t.Fatalf("handshake should ignore non-fatal setExceptionBreakpoints error, got: %v", err)
		}
	})

	t.Run("legacy runtime.fatalpanic mapped to runtime-fatal-throw in handshake and dynamic calls", func(t *testing.T) {
		cfg := LaunchConfig{
			Mode:             "debug",
			Program:          ".",
			ExceptionFilters: []string{"runtime.fatalpanic", "unrecovered-panic", "runtime-fatal-throw"},
		}
		c, f := newFakeClient(t, cfg, false, nil, nil)
		defer func() { _ = c.Close() }()

		want := []string{"runtime-fatal-throw", "unrecovered-panic"}
		if got := c.Snapshot().ExceptionFilters; !slices.Equal(got, want) {
			t.Fatalf("pre-handshake ExceptionFilters = %v, want %v", got, want)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.handshake(ctx, cfg, nil, nil); err != nil {
			t.Fatalf("handshake failed: %v", err)
		}

		calls := f.allExceptionFilterCalls()
		if len(calls) != 1 || !slices.Equal(calls[0], want) {
			t.Fatalf("handshake exception filter calls = %v, want [%v]", calls, want)
		}

		if err := c.SetExceptionBreakpoints(ctx, []string{" runtime.fatalpanic ", "runtime.fatalpanic"}); err != nil {
			t.Fatalf("SetExceptionBreakpoints failed: %v", err)
		}
		calls = f.allExceptionFilterCalls()
		if len(calls) != 2 || !slices.Equal(calls[1], []string{"runtime-fatal-throw"}) {
			t.Fatalf("dynamic exception filter calls = %v, want second call [runtime-fatal-throw]", calls)
		}
		if got := c.Snapshot().ExceptionFilters; !slices.Equal(got, []string{"runtime-fatal-throw"}) {
			t.Fatalf("post-update Snapshot.ExceptionFilters = %v, want [runtime-fatal-throw]", got)
		}
	})
}

func TestBuildSubstitutePathArgsSymlinkExpansion(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real-workspace")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link-workspace")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlinks unavailable in this environment: %v", err)
	}
	resolvedDir, err := filepath.EvalSymlinks(linkDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", linkDir, err)
	}
	if resolvedDir == linkDir {
		t.Fatalf("expected EvalSymlinks(%q) to differ from symlink path", linkDir)
	}

	cfg := LaunchConfig{
		Mode:       "remote",
		RemoteAddr: "127.0.0.1:2345",
		SubstitutePath: []PathMapping{
			{From: linkDir, To: "/app"},
		},
	}
	c, f := newFakeClient(t, cfg, false, nil, nil)
	defer func() { _ = c.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.handshake(ctx, cfg, nil, nil); err != nil {
		t.Fatalf("remote handshake failed: %v", err)
	}

	attachReqs := f.requests("attach")
	if len(attachReqs) != 1 {
		t.Fatalf("expected 1 attach request, got %d", len(attachReqs))
	}
	var attachArgs struct {
		SubstitutePath []map[string]string `json:"substitutePath"`
	}
	if err := json.Unmarshal(attachReqs[0].Arguments, &attachArgs); err != nil {
		t.Fatalf("unmarshal attach args: %v", err)
	}
	if len(attachArgs.SubstitutePath) != 2 {
		t.Fatalf("expected 2 substitutePath entries (evaluated first, original second), got %+v", attachArgs.SubstitutePath)
	}
	if attachArgs.SubstitutePath[0]["from"] != resolvedDir || attachArgs.SubstitutePath[0]["to"] != "/app" {
		t.Fatalf("substitutePath[0] = %+v, want {from:%q to:/app}", attachArgs.SubstitutePath[0], resolvedDir)
	}
	if attachArgs.SubstitutePath[1]["from"] != linkDir || attachArgs.SubstitutePath[1]["to"] != "/app" {
		t.Fatalf("substitutePath[1] = %+v, want {from:%q to:/app}", attachArgs.SubstitutePath[1], linkDir)
	}

	// Non-symlink canonical path and duplicate explicit mappings must not emit duplicate entries.
	deduped := buildSubstitutePathArgs([]PathMapping{
		{From: resolvedDir, To: "/app"},
		{From: linkDir, To: "/app"},
	})
	if len(deduped) != 2 || deduped[0]["from"] != resolvedDir || deduped[1]["from"] != linkDir {
		t.Fatalf("deduped substitutePath = %+v, want [%q, %q]", deduped, resolvedDir, linkDir)
	}
}

func TestSetBreakpointsVerificationErrors(t *testing.T) {
	t.Run("unverified breakpoint with message returns descriptive error", func(t *testing.T) {
		c, _ := newFakeClient(t, LaunchConfig{Mode: "debug", Program: "."}, false, nil, func(f *fakeDAP, req dapMessage) {
			if req.Command == "setBreakpoints" {
				f.reply(req, true, map[string]any{
					"breakpoints": []map[string]any{
						{"verified": true, "line": 10},
						{"verified": false, "line": 0, "message": "Failed to set breakpoint: invalid condition syntax"},
					},
				})
				return
			}
			f.handleStandard(req)
		})
		defer func() { _ = c.Close() }()

		filePath := filepath.Join(c.rootDir, "service.go")
		err := c.SetBreakpoints(context.Background(), filePath, []BreakpointSpec{
			{Line: 10},
			{Line: 24, Condition: "x ==="},
		})
		if err == nil {
			t.Fatalf("expected SetBreakpoints to return error for unverified breakpoint with message")
		}
		msg := err.Error()
		for _, want := range []string{"service.go", "line 24", "invalid condition syntax"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("error %q missing %q", msg, want)
			}
		}
	})

	t.Run("unverified pending breakpoint with empty message returns nil", func(t *testing.T) {
		c, _ := newFakeClient(t, LaunchConfig{Mode: "debug", Program: "."}, false, nil, func(f *fakeDAP, req dapMessage) {
			if req.Command == "setBreakpoints" {
				f.reply(req, true, map[string]any{
					"breakpoints": []map[string]any{
						{"verified": false, "line": 15, "message": ""},
					},
				})
				return
			}
			f.handleStandard(req)
		})
		defer func() { _ = c.Close() }()

		filePath := filepath.Join(c.rootDir, "pending.go")
		if err := c.SetBreakpoints(context.Background(), filePath, []BreakpointSpec{{Line: 15}}); err != nil {
			t.Fatalf("expected nil for unverified breakpoint with empty message, got: %v", err)
		}
	})

	t.Run("muted breakpoints do not report verification errors", func(t *testing.T) {
		c, _ := newFakeClient(t, LaunchConfig{Mode: "debug", Program: ".", BreakpointsMuted: true}, false, nil, func(f *fakeDAP, req dapMessage) {
			if req.Command == "setBreakpoints" {
				f.reply(req, true, map[string]any{
					"breakpoints": []map[string]any{
						{"verified": false, "line": 15, "message": "should be ignored when muted"},
					},
				})
				return
			}
			f.handleStandard(req)
		})
		defer func() { _ = c.Close() }()

		filePath := filepath.Join(c.rootDir, "muted.go")
		if err := c.SetBreakpoints(context.Background(), filePath, []BreakpointSpec{{Line: 15}}); err != nil {
			t.Fatalf("expected nil while muted, got: %v", err)
		}
	})
}
