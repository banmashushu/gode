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

	"gode/internal/deps"
	"gode/internal/engine"
)

type m3DepsMockService struct {
	engine.Service

	mu sync.Mutex

	listRoot           string
	listIncludeUpdates bool
	listGraphs         []*deps.DependencyGraph
	listErr            error

	syncRoot       string
	syncProviderID string
	syncActionID   string
	syncOut        string
	syncErr        error

	vulnRoot       string
	vulnProviderID string
	vulnAlerts     []deps.VulnAlert
	vulnErr        error
}

var _ engine.DepsController = (*m3DepsMockService)(nil)

func (m *m3DepsMockService) DepsList(_ context.Context, root string, includeUpdates bool) ([]*deps.DependencyGraph, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listRoot = root
	m.listIncludeUpdates = includeUpdates
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.listGraphs, nil
}

func (m *m3DepsMockService) DepsSync(_ context.Context, root, providerID, actionID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncRoot = root
	m.syncProviderID = providerID
	m.syncActionID = actionID
	if m.syncErr != nil {
		return m.syncOut, m.syncErr
	}
	return m.syncOut, nil
}

func (m *m3DepsMockService) DepsVulnCheck(_ context.Context, root, providerID string) ([]deps.VulnAlert, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vulnRoot = root
	m.vulnProviderID = providerID
	if m.vulnErr != nil {
		return nil, m.vulnErr
	}
	if m.vulnAlerts == nil {
		return nil, nil
	}
	return append([]deps.VulnAlert(nil), m.vulnAlerts...), nil
}

func TestM3DepsRPCDispatchAndClientRoundTrip(t *testing.T) {
	loadedAt := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	wantGraphs := []*deps.DependencyGraph{
		{
			ProviderID: "go",
			Module: deps.ModuleDescriptor{
				ProviderID:   "go",
				DisplayName:  "Go Modules",
				Name:         "example.com/alpha",
				Version:      "1.24.0",
				RootDir:      "/ws/alpha",
				ManifestPath: "/ws/alpha/go.mod",
			},
			LoadedAt: loadedAt,
			Env: deps.ToolchainEnv{
				Tool:     "go",
				Version:  "go1.24.0",
				Home:     "/usr/local/go",
				CacheDir: "/go/pkg/mod",
			},
			Nodes: []*deps.DependencyNode{
				{
					ID:            "golang.org/x/net",
					Name:          "golang.org/x/net",
					Version:       "v0.30.0",
					LatestVersion: "v0.33.0",
					Direct:        true,
					Scope:         "direct",
					Children: []*deps.DependencyNode{
						{
							ID:      "golang.org/x/text",
							Name:    "golang.org/x/text",
							Version: "v0.19.0",
							Scope:   "indirect",
						},
					},
				},
			},
		},
	}
	wantAlerts := []deps.VulnAlert{
		{
			ID:           "GO-2026-0001",
			Aliases:      []string{"CVE-2026-9999"},
			Summary:      "HTTP header smuggling",
			Module:       "golang.org/x/net",
			FoundVersion: "v0.30.0",
			FixedVersion: "v0.33.0",
			CallStack:    []string{"main.main", "net/http.ListenAndServe"},
		},
	}

	mock := &m3DepsMockService{
		listGraphs: wantGraphs,
		syncOut:    "go: downloading golang.org/x/net v0.33.0\n",
		vulnAlerts: wantAlerts,
	}

	srv, cli := newInMemoryIPCClient(mock)
	var _ engine.DepsController = cli
	ctx := context.Background()

	// 1. DepsList
	graphs, err := cli.DepsList(ctx, "alpha", true)
	if err != nil {
		t.Fatalf("DepsList: %v", err)
	}
	if mock.listRoot != "alpha" || !mock.listIncludeUpdates {
		t.Fatalf("DepsList args mismatch: root=%q includeUpdates=%v", mock.listRoot, mock.listIncludeUpdates)
	}
	if !reflect.DeepEqual(graphs, wantGraphs) {
		t.Fatalf("DepsList result mismatch:\ngot:  %+v\nwant: %+v", graphs, wantGraphs)
	}

	// 2. DepsSync
	out, err := cli.DepsSync(ctx, "alpha", "go", "tidy")
	if err != nil {
		t.Fatalf("DepsSync: %v", err)
	}
	if mock.syncRoot != "alpha" || mock.syncProviderID != "go" || mock.syncActionID != "tidy" {
		t.Fatalf("DepsSync args mismatch: root=%q provider=%q action=%q", mock.syncRoot, mock.syncProviderID, mock.syncActionID)
	}
	if out != mock.syncOut {
		t.Fatalf("DepsSync output = %q, want %q", out, mock.syncOut)
	}

	// 3. DepsVulnCheck
	alerts, err := cli.DepsVulnCheck(ctx, "alpha", "go")
	if err != nil {
		t.Fatalf("DepsVulnCheck: %v", err)
	}
	if mock.vulnRoot != "alpha" || mock.vulnProviderID != "go" {
		t.Fatalf("DepsVulnCheck args mismatch: root=%q provider=%q", mock.vulnRoot, mock.vulnProviderID)
	}
	if !reflect.DeepEqual(alerts, wantAlerts) {
		t.Fatalf("DepsVulnCheck result mismatch:\ngot:  %+v\nwant: %+v", alerts, wantAlerts)
	}

	// 4. Empty params in direct dispatch succeed cleanly
	for _, method := range []string{"deps_list", "deps_sync", "deps_vulncheck"} {
		if _, err := srv.dispatch(ctx, method, nil); err != nil {
			t.Fatalf("dispatch(%s, nil) unexpected error: %v", method, err)
		}
	}

	// 5. Backend errors propagate cleanly
	mock.listErr = errors.New("load graph failed")
	if got, err := cli.DepsList(ctx, "", false); err == nil || got != nil || !strings.Contains(err.Error(), "load graph failed") {
		t.Fatalf("DepsList error propagation = (%+v, %v)", got, err)
	}
	mock.syncErr = errors.New("go mod tidy exited 1")
	if got, err := cli.DepsSync(ctx, "", "go", "tidy"); err == nil || got != "" || !strings.Contains(err.Error(), "go mod tidy exited 1") {
		t.Fatalf("DepsSync error propagation = (%q, %v)", got, err)
	}
	mock.vulnErr = errors.New("govulncheck not found")
	if got, err := cli.DepsVulnCheck(ctx, "", "go"); err == nil || got != nil || !strings.Contains(err.Error(), "govulncheck not found") {
		t.Fatalf("DepsVulnCheck error propagation = (%+v, %v)", got, err)
	}

	// 6. Malformed JSON rejected cleanly
	for _, method := range []string{"deps_list", "deps_sync", "deps_vulncheck"} {
		if _, err := srv.dispatch(ctx, method, json.RawMessage(`{invalid`)); err == nil {
			t.Fatalf("expected error on malformed JSON in %s dispatch", method)
		}
	}
}

func TestM3DepsRPCDispatchUnsupportedBackend(t *testing.T) {
	srv := &Server{svc: &basicMockService{}}
	ctx := context.Background()

	cases := []struct {
		method string
		params string
	}{
		{"deps_list", `{"Root":"alpha","IncludeUpdates":false}`},
		{"deps_sync", `{"Root":"alpha","ProviderID":"go","ActionID":"tidy"}`},
		{"deps_vulncheck", `{"Root":"alpha","ProviderID":"go"}`},
	}

	for _, tc := range cases {
		_, err := srv.dispatch(ctx, tc.method, json.RawMessage(tc.params))
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "not supported") {
			t.Errorf("dispatch(%s) on unsupported backend = %v, want 'not supported' error", tc.method, err)
		}
	}
}

func TestAutoAttachDelegatesM3DepsController(t *testing.T) {
	mock := &m3DepsMockService{
		listGraphs: []*deps.DependencyGraph{
			{ProviderID: "go", Module: deps.ModuleDescriptor{Name: "example.com/demo"}},
		},
		syncOut: "tidy ok",
		vulnAlerts: []deps.VulnAlert{
			{ID: "GO-2026-1111", Summary: "vuln summary", Module: "example.com/dep"},
		},
	}
	_, cli := newInMemoryIPCClient(mock)
	auto := &AutoAttachService{
		rootDir:  t.TempDir(),
		fallback: &basicMockService{},
		gui:      cli,
	}
	defer auto.Close()
	var _ engine.DepsController = auto

	ctx := context.Background()
	if graphs, err := auto.DepsList(ctx, "demo", true); err != nil || len(graphs) != 1 || graphs[0].Module.Name != "example.com/demo" {
		t.Fatalf("AutoAttach.DepsList = (%+v, %v)", graphs, err)
	}
	if out, err := auto.DepsSync(ctx, "demo", "go", "tidy"); err != nil || out != "tidy ok" {
		t.Fatalf("AutoAttach.DepsSync = (%q, %v)", out, err)
	}
	if alerts, err := auto.DepsVulnCheck(ctx, "demo", "go"); err != nil || len(alerts) != 1 || alerts[0].ID != "GO-2026-1111" {
		t.Fatalf("AutoAttach.DepsVulnCheck = (%+v, %v)", alerts, err)
	}

	// Detached with fallback lacking DepsController returns 'not supported' errors.
	detachedUnsupported := &AutoAttachService{
		rootDir:   t.TempDir(),
		fallback:  &basicMockService{},
		lastProbe: time.Now(),
	}
	if _, err := detachedUnsupported.DepsList(ctx, "", false); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not supported") {
		t.Fatalf("detached DepsList = %v, want 'not supported'", err)
	}
	if _, err := detachedUnsupported.DepsSync(ctx, "", "go", "tidy"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not supported") {
		t.Fatalf("detached DepsSync = %v, want 'not supported'", err)
	}
	if _, err := detachedUnsupported.DepsVulnCheck(ctx, "", "go"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not supported") {
		t.Fatalf("detached DepsVulnCheck = %v, want 'not supported'", err)
	}

	// Detached with fallback implementing DepsController delegates to fallback.
	detachedSupported := &AutoAttachService{
		rootDir:   t.TempDir(),
		fallback:  mock,
		lastProbe: time.Now(),
	}
	if out, err := detachedSupported.DepsSync(ctx, "fallback-root", "maven", "reload"); err != nil || out != "tidy ok" {
		t.Fatalf("detached supported DepsSync = (%q, %v)", out, err)
	}
	if mock.syncRoot != "fallback-root" || mock.syncProviderID != "maven" || mock.syncActionID != "reload" {
		t.Fatalf("detached supported DepsSync args mismatch: root=%q provider=%q action=%q", mock.syncRoot, mock.syncProviderID, mock.syncActionID)
	}
}

func TestAutoAttachM3DepsDomainVsTransportErrorDetach(t *testing.T) {
	var mode atomic.Int32 // 0=domain error, 1=transport error
	fakeGUI := &Client{
		sockPath: "/tmp/fake-m3-deps-gode.sock",
		httpCli: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if mode.Load() == 0 {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"error":"no build module found"}`)),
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
	if _, err := auto.DepsSync(context.Background(), "", "go", "tidy"); err == nil || !strings.Contains(err.Error(), "no build module found") {
		t.Fatalf("expected domain error, got %v", err)
	}
	if !auto.Attached() {
		t.Fatalf("AutoAttachService must stay attached on M3 deps domain error")
	}

	// Transport error MUST detach.
	mode.Store(1)
	if _, err := auto.DepsVulnCheck(context.Background(), "", "go"); err == nil {
		t.Fatalf("expected transport error")
	}
	if auto.Attached() {
		t.Fatalf("AutoAttachService must detach on M3 deps transport error")
	}
}
