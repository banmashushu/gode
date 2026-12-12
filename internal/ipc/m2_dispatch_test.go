package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gode/internal/dap"
	"gode/internal/engine"
)

type m2MockService struct {
	engine.Service

	mu             sync.Mutex
	selectThreadID int
	selectSnap     *dap.Snapshot
	selectErr      error

	dumpText string
	dumpErr  error

	procs    []dap.ProcessInfo
	procsErr error

	lastLaunch dap.LaunchConfig
	launchSnap *dap.Snapshot
}

var _ engine.DebugM2Controller = (*m2MockService)(nil)

func (m *m2MockService) DebugLaunch(_ context.Context, cfg dap.LaunchConfig) (*dap.Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastLaunch = cfg
	if m.launchSnap != nil {
		cp := *m.launchSnap
		return &cp, nil
	}
	return &dap.Snapshot{State: "running", Mode: cfg.Mode}, nil
}

func (m *m2MockService) DebugSelectThread(_ context.Context, threadID int) (*dap.Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.selectThreadID = threadID
	if m.selectErr != nil {
		return nil, m.selectErr
	}
	if m.selectSnap != nil {
		cp := *m.selectSnap
		cp.StoppedThreadID = threadID
		return &cp, nil
	}
	return &dap.Snapshot{
		State:           "paused",
		StoppedThreadID: threadID,
		CurrentRelPath:  "worker.go",
		CurrentLine:     42,
	}, nil
}

func (m *m2MockService) DebugDumpGoroutines(_ context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dumpErr != nil {
		return "", m.dumpErr
	}
	return m.dumpText, nil
}

func (m *m2MockService) DiscoverDebugProcesses(_ context.Context) ([]dap.ProcessInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.procsErr != nil {
		return nil, m.procsErr
	}
	return append([]dap.ProcessInfo(nil), m.procs...), nil
}

func TestM2RPCDispatchAndClientRoundTrip(t *testing.T) {
	mock := &m2MockService{
		selectSnap: &dap.Snapshot{
			State:          "paused",
			ActiveFrameID:  101,
			CurrentPath:    "/ws/worker.go",
			CurrentRelPath: "worker.go",
			CurrentLine:    42,
			Stack: []dap.StackFrame{
				{ID: 101, Name: "main.worker", Path: "/ws/worker.go", RelPath: "worker.go", Line: 42, Col: 1},
			},
		},
		dumpText: "goroutine 1 [running]:\nmain.main()\n\t/ws/main.go:10\n\ngoroutine 7 [chan receive]:\nmain.worker()\n\t/ws/worker.go:42\n",
		procs: []dap.ProcessInfo{
			{PID: 4242, PPID: 100, Name: "myserver", Cmdline: "/ws/bin/myserver -port=8080", IsGo: true, InWorkspace: true},
			{PID: 3100, PPID: 1, Name: "dlv", Cmdline: "dlv dap --listen=127.0.0.1:2345", IsGo: true, InWorkspace: false},
		},
	}

	srv, cli := newInMemoryIPCClient(mock)
	var _ engine.DebugM2Controller = cli
	ctx := context.Background()

	// 1. DebugSelectThread
	snap, err := cli.DebugSelectThread(ctx, 7)
	if err != nil {
		t.Fatalf("DebugSelectThread: %v", err)
	}
	if mock.selectThreadID != 7 {
		t.Fatalf("DebugSelectThread threadID = %d, want 7", mock.selectThreadID)
	}
	if snap == nil || snap.StoppedThreadID != 7 || snap.ActiveFrameID != 101 || snap.CurrentLine != 42 || len(snap.Stack) != 1 {
		t.Fatalf("DebugSelectThread snapshot mismatch: %+v", snap)
	}

	// 2. DebugDumpGoroutines
	dump, err := cli.DebugDumpGoroutines(ctx)
	if err != nil {
		t.Fatalf("DebugDumpGoroutines: %v", err)
	}
	if dump != mock.dumpText {
		t.Fatalf("DebugDumpGoroutines mismatch:\ngot:  %q\nwant: %q", dump, mock.dumpText)
	}

	// 3. DiscoverDebugProcesses
	procs, err := cli.DiscoverDebugProcesses(ctx)
	if err != nil {
		t.Fatalf("DiscoverDebugProcesses: %v", err)
	}
	if !reflect.DeepEqual(procs, mock.procs) {
		t.Fatalf("DiscoverDebugProcesses mismatch:\ngot:  %+v\nwant: %+v", procs, mock.procs)
	}

	// 4. DebugLaunch remote attach config round-trip over IPC
	hideSys := false
	remoteCfg := dap.LaunchConfig{
		Mode:                 "remote",
		RemoteAddr:           "127.0.0.1:2345",
		SubstitutePath:       []dap.PathMapping{{From: "/local/src", To: "/app/src"}},
		HideSystemGoroutines: &hideSys,
	}
	if _, err := cli.DebugLaunch(ctx, remoteCfg); err != nil {
		t.Fatalf("DebugLaunch(remote): %v", err)
	}
	if mock.lastLaunch.Mode != "remote" || mock.lastLaunch.RemoteAddr != "127.0.0.1:2345" ||
		!reflect.DeepEqual(mock.lastLaunch.SubstitutePath, remoteCfg.SubstitutePath) ||
		mock.lastLaunch.HideSystemGoroutines == nil || *mock.lastLaunch.HideSystemGoroutines != false {
		t.Fatalf("DebugLaunch(remote) round-trip mismatch: %+v", mock.lastLaunch)
	}

	// 5. Backend errors propagate cleanly with nil snapshot
	mock.selectErr = errors.New("no active debug session")
	if gotSnap, err := cli.DebugSelectThread(ctx, 7); err == nil || gotSnap != nil || !strings.Contains(err.Error(), "no active debug session") {
		t.Fatalf("DebugSelectThread error propagation = (%+v, %v)", gotSnap, err)
	}
	mock.dumpErr = errors.New("debug session closed")
	if gotDump, err := cli.DebugDumpGoroutines(ctx); err == nil || gotDump != "" || !strings.Contains(err.Error(), "debug session closed") {
		t.Fatalf("DebugDumpGoroutines error propagation = (%q, %v)", gotDump, err)
	}
	mock.procsErr = errors.New("ps failed")
	if gotProcs, err := cli.DiscoverDebugProcesses(ctx); err == nil || gotProcs != nil || !strings.Contains(err.Error(), "ps failed") {
		t.Fatalf("DiscoverDebugProcesses error propagation = (%+v, %v)", gotProcs, err)
	}

	// 6. Direct dispatch rejects malformed JSON cleanly
	if _, err := srv.dispatch(ctx, "debug_select_thread", json.RawMessage(`{invalid`)); err == nil {
		t.Fatalf("expected error on malformed JSON in debug_select_thread dispatch")
	}
}

func TestM2RPCDispatchUnsupportedBackend(t *testing.T) {
	srv := &Server{svc: &basicMockService{}}
	ctx := context.Background()

	cases := []struct {
		method string
		params string
	}{
		{"debug_select_thread", `{"ThreadID":1}`},
		{"debug_dump_goroutines", `{}`},
		{"discover_debug_processes", `{}`},
	}

	for _, tc := range cases {
		_, err := srv.dispatch(ctx, tc.method, json.RawMessage(tc.params))
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "not supported") {
			t.Errorf("dispatch(%s) on unsupported backend = %v, want 'not supported' error", tc.method, err)
		}
	}
}

func TestAutoAttachDelegatesM2Interfaces(t *testing.T) {
	mock := &m2MockService{
		dumpText: "goroutine 1 [running]:\nmain.main()\n",
		procs: []dap.ProcessInfo{
			{PID: 9001, PPID: 1, Name: "demo", Cmdline: "/ws/demo", IsGo: true, InWorkspace: true},
		},
	}
	_, cli := newInMemoryIPCClient(mock)
	auto := &AutoAttachService{
		rootDir:  t.TempDir(),
		fallback: &basicMockService{},
		gui:      cli,
	}
	defer auto.Close()
	var _ engine.DebugM2Controller = auto

	ctx := context.Background()
	if snap, err := auto.DebugSelectThread(ctx, 9); err != nil || snap == nil || snap.StoppedThreadID != 9 {
		t.Fatalf("AutoAttach.DebugSelectThread = (%+v, %v)", snap, err)
	}
	if dump, err := auto.DebugDumpGoroutines(ctx); err != nil || !strings.Contains(dump, "goroutine 1") {
		t.Fatalf("AutoAttach.DebugDumpGoroutines = (%q, %v)", dump, err)
	}
	if procs, err := auto.DiscoverDebugProcesses(ctx); err != nil || len(procs) != 1 || procs[0].PID != 9001 {
		t.Fatalf("AutoAttach.DiscoverDebugProcesses = (%+v, %v)", procs, err)
	}

	// When detached onto a fallback lacking DebugM2Controller, return 'not supported' errors.
	detached := &AutoAttachService{
		rootDir:   t.TempDir(),
		fallback:  &basicMockService{},
		lastProbe: time.Now(),
	}
	if _, err := detached.DebugSelectThread(ctx, 1); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not supported") {
		t.Fatalf("detached DebugSelectThread = %v, want 'not supported'", err)
	}
	if _, err := detached.DebugDumpGoroutines(ctx); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not supported") {
		t.Fatalf("detached DebugDumpGoroutines = %v, want 'not supported'", err)
	}
	if _, err := detached.DiscoverDebugProcesses(ctx); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not supported") {
		t.Fatalf("detached DiscoverDebugProcesses = %v, want 'not supported'", err)
	}
}

func TestAutoAttachM2DomainVsTransportErrorDetach(t *testing.T) {
	var mode atomic.Int32 // 0=domain error, 1=transport error
	fakeGUI := &Client{
		sockPath: "/tmp/fake-m2-gode.sock",
		httpCli: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if mode.Load() == 0 {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"error":"no active debug session"}`)),
					}, nil
				}
				return nil, &net.OpError{Op: "read", Net: "unix", Err: syscall.ECONNRESET}
			}),
		},
	}

	auto := &AutoAttachService{
		rootDir:  t.TempDir(),
		fallback: &basicMockService{},
		gui:      fakeGUI,
	}
	defer auto.Close()

	// Domain error must NOT detach.
	mode.Store(0)
	if _, err := auto.DebugDumpGoroutines(context.Background()); err == nil || !strings.Contains(err.Error(), "no active debug session") {
		t.Fatalf("expected domain error, got %v", err)
	}
	if !auto.Attached() {
		t.Fatalf("AutoAttachService must stay attached on M2 domain error")
	}

	// Transport error MUST detach.
	mode.Store(1)
	if _, err := auto.DiscoverDebugProcesses(context.Background()); err == nil {
		t.Fatalf("expected transport error")
	}
	if auto.Attached() {
		t.Fatalf("AutoAttachService must detach on M2 transport error")
	}
}
