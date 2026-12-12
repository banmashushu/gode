package dap

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRemoteAttachHandshakeAndDisconnect(t *testing.T) {
	// Verify nil HideSystemGoroutines defaults to true.
	if !(LaunchConfig{}).ShouldHideSystemGoroutines() {
		t.Fatalf("nil HideSystemGoroutines must default to true")
	}
	if !(LaunchConfig{HideSystemGoroutines: boolPtr(true)}).ShouldHideSystemGoroutines() {
		t.Fatalf("HideSystemGoroutines=true must report true")
	}
	if (LaunchConfig{HideSystemGoroutines: boolPtr(false)}).ShouldHideSystemGoroutines() {
		t.Fatalf("HideSystemGoroutines=false must report false")
	}

	// Empty RemoteAddr must fail fast without trying to launch local dlv.
	t.Run("empty remote_addr rejected", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := StartWithBreakpoints(ctx, t.TempDir(), LaunchConfig{
			Mode:       "remote",
			RemoteAddr: "   ",
		}, nil, nil)
		if err == nil {
			t.Fatalf("expected error for empty remote_addr")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "remote_addr") {
			t.Fatalf("expected clear remote_addr error, got: %v", err)
		}
	})

	// Full remote handshake over in-memory pipe.
	t.Run("remote attach args and detach on close", func(t *testing.T) {
		cfg := LaunchConfig{
			Mode:       "remote",
			RemoteAddr: "127.0.0.1:2345",
			SubstitutePath: []PathMapping{
				{From: "/Users/me/proj", To: "/app"},
			},
		}
		c, f := newFakeClient(t, cfg, false, nil, nil)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.handshake(ctx, cfg, nil, nil); err != nil {
			t.Fatalf("handshake failed: %v", err)
		}

		attachReqs := f.requests("attach")
		if len(attachReqs) != 1 {
			t.Fatalf("expected 1 attach request, got %d (all commands: %v)", len(attachReqs), f.allCommands())
		}
		var attachArgs struct {
			Request              string              `json:"request"`
			Mode                 string              `json:"mode"`
			HideSystemGoroutines *bool               `json:"hideSystemGoroutines"`
			SubstitutePath       []map[string]string `json:"substitutePath"`
		}
		if err := json.Unmarshal(attachReqs[0].Arguments, &attachArgs); err != nil {
			t.Fatalf("unmarshal attach args: %v", err)
		}
		if attachArgs.Mode != "remote" {
			t.Fatalf("attach mode = %q, want \"remote\"", attachArgs.Mode)
		}
		if attachArgs.HideSystemGoroutines == nil || !*attachArgs.HideSystemGoroutines {
			t.Fatalf("hideSystemGoroutines = %v, want true", attachArgs.HideSystemGoroutines)
		}
		if len(attachArgs.SubstitutePath) != 1 ||
			attachArgs.SubstitutePath[0]["from"] != "/Users/me/proj" ||
			attachArgs.SubstitutePath[0]["to"] != "/app" {
			t.Fatalf("substitutePath = %+v, want [{from:/Users/me/proj to:/app}]", attachArgs.SubstitutePath)
		}

		// Close must send disconnect with terminateDebuggee: false so remote server stays alive.
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		discReqs := f.requests("disconnect")
		if len(discReqs) != 1 {
			t.Fatalf("expected 1 disconnect request, got %d", len(discReqs))
		}
		var discArgs struct {
			TerminateDebuggee *bool `json:"terminateDebuggee"`
		}
		if err := json.Unmarshal(discReqs[0].Arguments, &discArgs); err != nil || discArgs.TerminateDebuggee == nil {
			t.Fatalf("disconnect args %s missing terminateDebuggee (err=%v)", discReqs[0].Arguments, err)
		}
		if *discArgs.TerminateDebuggee {
			t.Fatalf("remote attach Close sent terminateDebuggee=true, want false")
		}
	})

	// Verify hideSystemGoroutines is forwarded in local debug, test, and attach modes as well.
	t.Run("hideSystemGoroutines forwarded across modes", func(t *testing.T) {
		cases := []struct {
			name     string
			cfg      LaunchConfig
			wantCmd  string
			wantHide bool
		}{
			{"debug default true", LaunchConfig{Mode: "debug", Program: "."}, "launch", true},
			{"test explicit false", LaunchConfig{Mode: "test", Program: ".", HideSystemGoroutines: boolPtr(false)}, "launch", false},
			{"local attach default true", LaunchConfig{Mode: "attach", ProcessID: 1234}, "attach", true},
			{"remote explicit false", LaunchConfig{Mode: "remote", RemoteAddr: "127.0.0.1:2345", HideSystemGoroutines: boolPtr(false)}, "attach", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c, f := newFakeClient(t, tc.cfg, false, nil, nil)
				defer func() { _ = c.Close() }()

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := c.handshake(ctx, tc.cfg, nil, nil); err != nil {
					t.Fatalf("handshake: %v", err)
				}
				reqs := f.requests(tc.wantCmd)
				if len(reqs) != 1 {
					t.Fatalf("expected 1 %q request, got %d", tc.wantCmd, len(reqs))
				}
				var args struct {
					HideSystemGoroutines *bool `json:"hideSystemGoroutines"`
				}
				if err := json.Unmarshal(reqs[0].Arguments, &args); err != nil || args.HideSystemGoroutines == nil {
					t.Fatalf("%s args %s missing hideSystemGoroutines (err=%v)", tc.wantCmd, reqs[0].Arguments, err)
				}
				if *args.HideSystemGoroutines != tc.wantHide {
					t.Fatalf("hideSystemGoroutines = %v, want %v", *args.HideSystemGoroutines, tc.wantHide)
				}
			})
		}
	})
}

func TestRemoteAttachSubstitutePathReverseTranslation(t *testing.T) {
	cfg := LaunchConfig{
		Mode:       "remote",
		RemoteAddr: "127.0.0.1:2345",
		SubstitutePath: []PathMapping{
			{From: "/Users/me/proj", To: "/app"},
			{From: "/Users/me/vendor", To: "/app/vendor"},
		},
	}

	updates := make(chan Snapshot, 16)
	c, f := newFakeClient(t, cfg, false, func(s Snapshot) {
		updates <- s
	}, nil)
	defer func() { _ = c.Close() }()

	// Pin rootDir to the local mapping root so RelPath computation is deterministic.
	c.rootDir = filepath.FromSlash("/Users/me/proj")

	f.mu.Lock()
	f.threads = []Goroutine{
		{ID: 1, Name: "* [Go 1] main.main (/app/main.go:42)"},
		{ID: 2, Name: "[Go 2] runtime.gopark (proc.go:402)"},
		{ID: 3, Name: "[Go 3] internal/poll.runtime_pollWait (netpoll.go:345)"},
		{ID: 4, Name: "[Go 4] syscall.Syscall6"},
	}
	f.framesByThread = map[int][]fakeFrame{
		1: {
			{ID: 101, Name: "main.main", Path: "/app/main.go", Line: 42, Column: 2},
			{ID: 102, Name: "main.handleReq", Path: "/app/sub/handler.go", Line: 18, Column: 1},
			{ID: 103, Name: "vendorpkg.Call", Path: "/app/vendor/lib.go", Line: 9, Column: 1},
			{ID: 104, Name: "other.Fn", Path: "/app2/other.go", Line: 7, Column: 1},
		},
	}
	f.mu.Unlock()

	f.event("stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
	snap := waitForSnapshot(t, updates, 5*time.Second, func(s Snapshot) bool {
		return s.State == "paused" && len(s.Stack) == 4
	})

	wantPaths := []string{
		filepath.FromSlash("/Users/me/proj/main.go"),
		filepath.FromSlash("/Users/me/proj/sub/handler.go"),
		filepath.FromSlash("/Users/me/vendor/lib.go"),
		filepath.FromSlash("/app2/other.go"),
	}
	for i, want := range wantPaths {
		if snap.Stack[i].Path != want {
			t.Fatalf("Stack[%d].Path = %q, want %q", i, snap.Stack[i].Path, want)
		}
	}
	if snap.Stack[0].RelPath != "main.go" {
		t.Fatalf("Stack[0].RelPath = %q, want \"main.go\"", snap.Stack[0].RelPath)
	}
	if snap.Stack[1].RelPath != "sub/handler.go" {
		t.Fatalf("Stack[1].RelPath = %q, want \"sub/handler.go\"", snap.Stack[1].RelPath)
	}
	if snap.CurrentPath != filepath.FromSlash("/Users/me/proj/main.go") {
		t.Fatalf("CurrentPath = %q, want %q", snap.CurrentPath, filepath.FromSlash("/Users/me/proj/main.go"))
	}
	if snap.CurrentRelPath != "main.go" {
		t.Fatalf("CurrentRelPath = %q, want \"main.go\"", snap.CurrentRelPath)
	}

	// Verify Goroutine system classification and location extraction.
	if len(snap.Goroutines) != 4 {
		t.Fatalf("len(Goroutines) = %d, want 4", len(snap.Goroutines))
	}
	if snap.Goroutines[0].IsSystem {
		t.Fatalf("main.main goroutine should not be marked IsSystem")
	}
	if snap.Goroutines[0].Location != "/app/main.go:42" {
		t.Fatalf("Goroutines[0].Location = %q, want \"/app/main.go:42\"", snap.Goroutines[0].Location)
	}
	for _, idx := range []int{1, 2, 3} {
		if !snap.Goroutines[idx].IsSystem {
			t.Fatalf("Goroutines[%d] (%q) should be marked IsSystem=true", idx, snap.Goroutines[idx].Name)
		}
	}

	// Direct IsRuntimeGoroutine unit checks.
	if !IsRuntimeGoroutine("runtime.gopark") ||
		!IsRuntimeGoroutine("[Go 7] internal/poll.(*pollDesc).wait (fd.go:84)") ||
		!IsRuntimeGoroutine("syscall.Syscall") {
		t.Fatalf("IsRuntimeGoroutine failed to match runtime/poll/syscall goroutine")
	}
	if IsRuntimeGoroutine("main.main") ||
		IsRuntimeGoroutine("example.com/app/runtime.Serve") ||
		IsRuntimeGoroutine("myruntime.Start") {
		t.Fatalf("IsRuntimeGoroutine falsely matched user goroutine")
	}
}

func TestDumpGoroutines(t *testing.T) {
	cfg := LaunchConfig{
		Mode:       "remote",
		RemoteAddr: "127.0.0.1:2345",
		SubstitutePath: []PathMapping{
			{From: "/Users/me/proj", To: "/app"},
		},
	}

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var sawNon64Levels atomic.Bool

	c, f := newFakeClient(t, cfg, false, nil, func(f *fakeDAP, req dapMessage) {
		if req.Command == "stackTrace" {
			var args struct {
				ThreadID int `json:"threadId"`
				Levels   int `json:"levels"`
			}
			_ = json.Unmarshal(req.Arguments, &args)
			if args.Levels != 64 {
				sawNon64Levels.Store(true)
			}
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			go func() {
				time.Sleep(10 * time.Millisecond)
				inFlight.Add(-1)
				f.handleStandard(req)
			}()
			return
		}
		f.handleStandard(req)
	})
	defer func() { _ = c.Close() }()

	f.mu.Lock()
	f.threads = []Goroutine{
		{ID: 1, Name: "main.main"},
		{ID: 2, Name: "main.worker"},
		{ID: 3, Name: "main.poller"},
		{ID: 4, Name: "main.writer"},
		{ID: 5, Name: "main.reader"},
		{ID: 6, Name: "main.metrics"},
	}
	f.framesByThread = map[int][]fakeFrame{
		1: {
			{ID: 10, Name: "main.main", Path: "/app/main.go", Line: 42},
			{ID: 11, Name: "runtime.main", Path: "/usr/local/go/src/runtime/proc.go", Line: 272},
		},
		2: {
			{ID: 20, Name: "main.worker", Path: "/app/worker.go", Line: 18},
			{ID: 21, Name: "main.runPool", Path: "/app/pool.go", Line: 99},
		},
		3: {{ID: 30, Name: "main.poller", Path: "/app/poller.go", Line: 12}},
		4: {{ID: 40, Name: "main.writer", Path: "/app/writer.go", Line: 25}},
		5: {{ID: 50, Name: "main.reader", Path: "/app/reader.go", Line: 33}},
		6: {{ID: 60, Name: "main.metrics", Path: "/app/metrics.go", Line: 7}},
	}
	f.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dump, err := c.DumpGoroutines(ctx)
	if err != nil {
		t.Fatalf("DumpGoroutines: %v", err)
	}

	if sawNon64Levels.Load() {
		t.Fatalf("expected all DumpGoroutines stackTrace requests to request levels=64")
	}
	if peak := maxInFlight.Load(); peak > 4 {
		t.Fatalf("max concurrent stackTrace requests = %d, want <= 4", peak)
	}

	mustContain := []string{
		"# Goroutine Dump (6 goroutines) — ",
		"goroutine 1 [main.main]:",
		"  main.main()",
		"    " + filepath.FromSlash("/Users/me/proj/main.go") + ":42",
		"  runtime.main()",
		"    " + filepath.FromSlash("/usr/local/go/src/runtime/proc.go") + ":272",
		"goroutine 2 [main.worker]:",
		"  main.worker()",
		"    " + filepath.FromSlash("/Users/me/proj/worker.go") + ":18",
		"  main.runPool()",
		"    " + filepath.FromSlash("/Users/me/proj/pool.go") + ":99",
		"goroutine 6 [main.metrics]:",
	}
	for _, sub := range mustContain {
		if !strings.Contains(dump, sub) {
			t.Fatalf("DumpGoroutines output missing %q:\n%s", sub, dump)
		}
	}

	// Verify ordering preserves thread order (goroutine 1 before goroutine 2 before goroutine 6).
	idx1 := strings.Index(dump, "goroutine 1 [main.main]:")
	idx2 := strings.Index(dump, "goroutine 2 [main.worker]:")
	idx6 := strings.Index(dump, "goroutine 6 [main.metrics]:")
	if !(idx1 >= 0 && idx1 < idx2 && idx2 < idx6) {
		t.Fatalf("unexpected goroutine ordering in dump:\n%s", dump)
	}

	t.Run("running error reported clearly", func(t *testing.T) {
		rc, _ := newFakeClient(t, LaunchConfig{Mode: "debug", Program: "."}, false, nil, func(f *fakeDAP, req dapMessage) {
			if req.Command == "threads" {
				f.replyError(req, "cannot list threads while process is running")
				return
			}
			f.handleStandard(req)
		})
		defer func() { _ = rc.Close() }()
		rc.markLaunched()

		_, err := rc.DumpGoroutines(context.Background())
		if err == nil {
			t.Fatalf("expected error when threads fails while running")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "pause") {
			t.Fatalf("expected clear pause guidance in error, got: %v", err)
		}
	})
}

func TestParseUnixPSOutput(t *testing.T) {
	wsDir := "/Users/me/projects/ordersvc"
	selfPID := 9000

	raw := strings.Join([]string{
		"    1     0 /sbin/launchd /sbin/launchd",
		"   42     2 kworker/0:1     [kworker/0:1]",
		"  500   100 -zsh            -zsh",
		"  510   100 /bin/bash       /bin/bash",
		" 9000   100 /Applications/Gode.app/Contents/MacOS/gode /Applications/Gode.app/Contents/MacOS/gode",
		" 9001  9000 ps              ps -axo pid=,ppid=,comm=,args=",
		" 1200     1 /usr/sbin/nginx /usr/sbin/nginx -g daemon off;",
		" 2500     1 node            node /opt/web/server.js",
		" 3050     1 /Users/me/projects/ordersvc-other/bin/app /Users/me/projects/ordersvc-other/bin/app",
		" 3100     1 other           /tmp/go-build123/b001/exe/other --listen=:9090",
		" 3200     1 __debug_bin99   /tmp/gode-dlv-1/__debug_bin99",
		" 3300     1 api.test        /tmp/go-build456/b001/api.test -test.v",
		" 3400     1 dlv             /Users/me/go/bin/dlv dap --listen=127.0.0.1:2345",
		" 3500     1 air             /Users/me/go/bin/air -c .air.toml",
		" 4000     1 python3         python3 /Users/me/projects/ordersvc/scripts/seed.py",
		" 2100     1 /Users/me/projects/ordersvc/bin/ordersvc /Users/me/projects/ordersvc/bin/ordersvc --port=8080",
		" 4800     1 /var/folders/aa/go-build999/b001/exe/ordersvc /var/folders/aa/go-build999/b001/exe/ordersvc",
	}, "\n")

	got := parseUnixPSOutput(raw, wsDir, selfPID)

	byPID := make(map[int]ProcessInfo, len(got))
	for _, p := range got {
		byPID[p.PID] = p
	}

	// Self, ps, kernel threads, and shells must be excluded.
	for _, excluded := range []int{1, 42, 500, 510, 9000, 9001} {
		if _, found := byPID[excluded]; found {
			t.Fatalf("PID %d should have been excluded, got %+v", excluded, byPID[excluded])
		}
	}

	// Verify classifications.
	if p := byPID[4800]; !p.InWorkspace || !p.IsGo || p.Name != "ordersvc" {
		t.Fatalf("PID 4800 classification wrong: %+v", p)
	}
	if p := byPID[2100]; !p.InWorkspace || !p.IsGo || p.Name != "ordersvc" {
		t.Fatalf("PID 2100 classification wrong: %+v", p)
	}
	if p := byPID[4000]; !p.InWorkspace || p.IsGo {
		t.Fatalf("PID 4000 (workspace python script) should be InWorkspace=true, IsGo=false: %+v", p)
	}
	if p := byPID[3050]; p.InWorkspace {
		t.Fatalf("PID 3050 (ordersvc-other) must NOT falsely match ordersvc workspace: %+v", p)
	}
	for _, goPID := range []int{3100, 3200, 3300, 3400, 3500} {
		if p := byPID[goPID]; p.InWorkspace || !p.IsGo {
			t.Fatalf("PID %d should be InWorkspace=false, IsGo=true: %+v", goPID, p)
		}
	}
	for _, otherPID := range []int{1200, 2500} {
		if p := byPID[otherPID]; p.InWorkspace || p.IsGo {
			t.Fatalf("PID %d should be InWorkspace=false, IsGo=false: %+v", otherPID, p)
		}
	}

	// Verify exact sorting: InWorkspace > IsGo > descending PID.
	wantOrder := []int{4800, 2100, 4000, 3500, 3400, 3300, 3200, 3100, 3050, 2500, 1200}
	if len(got) != len(wantOrder) {
		t.Fatalf("len(got) = %d, want %d: %+v", len(got), len(wantOrder), got)
	}
	for i, wantPID := range wantOrder {
		if got[i].PID != wantPID {
			t.Fatalf("position %d: PID = %d, want %d (full order: %+v)", i, got[i].PID, wantPID, got)
		}
	}

	// macOS ps outputs full paths with spaces in both comm and args.
	spaceWS := "/Users/me/My Workspace/ordersvc"
	spaceRaw := " 5500     1 /Users/me/My Workspace/ordersvc/bin/ordersvc /Users/me/My Workspace/ordersvc/bin/ordersvc --port=8080\n" +
		" 5400     1 /Users/me/My Workspace/ordersvc/run.sh /Users/me/My Workspace/ordersvc/run.sh\n"
	spaceGot := parseUnixPSOutput(spaceRaw, spaceWS, selfPID)
	if len(spaceGot) != 2 {
		t.Fatalf("space path parse got %d procs, want 2: %+v", len(spaceGot), spaceGot)
	}
	if spaceGot[0].PID != 5500 || spaceGot[0].Name != "ordersvc" || !spaceGot[0].InWorkspace || !spaceGot[0].IsGo {
		t.Fatalf("space path binary classification wrong: %+v", spaceGot[0])
	}
	if spaceGot[1].PID != 5400 || spaceGot[1].Name != "run.sh" || !spaceGot[1].InWorkspace || spaceGot[1].IsGo {
		t.Fatalf("space path shell script classification wrong: %+v", spaceGot[1])
	}
}

func TestParseWindowsProcessJSON(t *testing.T) {
	wsDir := `C:\Users\me\src\billing`
	selfPID := 7777

	raw := `[` +
		`{"ProcessId":0,"ParentProcessId":0,"Name":"System Idle Process","CommandLine":null},` +
		`{"ProcessId":4,"ParentProcessId":0,"Name":"System","CommandLine":null},` +
		`{"ProcessId":7777,"ParentProcessId":100,"Name":"gode.exe","CommandLine":"C:\\Program Files\\Gode\\gode.exe"},` +
		`{"ProcessId":8888,"ParentProcessId":7777,"Name":"powershell.exe","CommandLine":"powershell -NoProfile -Command Get-CimInstance Win32_Process"},` +
		`{"ProcessId":3000,"ParentProcessId":100,"Name":"chrome.exe","CommandLine":"\"C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe\""},` +
		`{"ProcessId":3900,"ParentProcessId":100,"Name":"node.exe","CommandLine":"node.exe C:\\Users\\me\\src\\billing\\web\\server.js"},` +
		`{"ProcessId":4100,"ParentProcessId":100,"Name":"api.test.exe","CommandLine":"C:\\Users\\me\\AppData\\Local\\Temp\\go-build123\\b001\\api.test.exe -test.v"},` +
		`{"ProcessId":4500,"ParentProcessId":100,"Name":"mytool.exe","CommandLine":"C:\\Users\\me\\go\\bin\\mytool.exe"},` +
		`{"ProcessId":2200,"ParentProcessId":100,"Name":"billing.exe","CommandLine":"C:\\Users\\me\\src\\billing\\billing.exe --serve"},` +
		`{"ProcessId":5200,"ParentProcessId":100,"Name":"billing.exe","CommandLine":"C:\\Users\\me\\AppData\\Local\\Temp\\go-build999\\b001\\exe\\billing.exe"}` +
		`]`

	got := parseWindowsProcessJSON(raw, wsDir, selfPID)

	wantOrder := []int{5200, 2200, 3900, 4500, 4100, 3000}
	if len(got) != len(wantOrder) {
		t.Fatalf("len(got) = %d, want %d: %+v", len(got), len(wantOrder), got)
	}
	for i, wantPID := range wantOrder {
		if got[i].PID != wantPID {
			t.Fatalf("position %d: PID = %d, want %d (full: %+v)", i, got[i].PID, wantPID, got)
		}
	}
	if !got[0].InWorkspace || !got[0].IsGo {
		t.Fatalf("PID 5200 should be InWorkspace=true, IsGo=true: %+v", got[0])
	}
	if !got[1].InWorkspace || !got[1].IsGo {
		t.Fatalf("PID 2200 should be InWorkspace=true, IsGo=true: %+v", got[1])
	}
	if !got[2].InWorkspace || got[2].IsGo {
		t.Fatalf("PID 3900 (node in workspace) should be InWorkspace=true, IsGo=false: %+v", got[2])
	}
	if got[3].InWorkspace || !got[3].IsGo {
		t.Fatalf("PID 4500 (GOPATH/bin) should be InWorkspace=false, IsGo=true: %+v", got[3])
	}
	if got[4].InWorkspace || !got[4].IsGo {
		t.Fatalf("PID 4100 (.test.exe) should be InWorkspace=false, IsGo=true: %+v", got[4])
	}
	if got[5].InWorkspace || got[5].IsGo {
		t.Fatalf("PID 3000 (chrome.exe) should be InWorkspace=false, IsGo=false: %+v", got[5])
	}

	// PowerShell returns a single JSON object (not array) when only 1 process matches.
	singleRaw := "\uFEFF" + `{"ProcessId":6100,"ParentProcessId":100,"Name":"billing.exe","CommandLine":"C:\\Users\\me\\src\\billing\\billing.exe"}`
	single := parseWindowsProcessJSON(singleRaw, wsDir, selfPID)
	if len(single) != 1 || single[0].PID != 6100 || !single[0].InWorkspace || !single[0].IsGo {
		t.Fatalf("single-object Windows JSON parse failed: %+v", single)
	}
}

func TestDiscoverProcesses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	procs, err := DiscoverProcesses(ctx, t.TempDir())
	if err != nil {
		// Sandboxed environments may deny executing `ps`.
		t.Skipf("DiscoverProcesses unavailable in this environment: %v", err)
	}
	self := os.Getpid()
	for _, p := range procs {
		if p.PID == self {
			t.Fatalf("DiscoverProcesses returned self PID %d", self)
		}
	}
}
