package plugins

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/secrets"
	"gode/pkg/godeplugin"
)

// TestHelperFakePluginProcess acts as a real out-of-process stdio-rpc plugin when
// invoked by Manager tests via os.Args[0] -test.run=TestHelperFakePluginProcess.
func TestHelperFakePluginProcess(t *testing.T) {
	if os.Getenv("GODE_FAKE_PLUGIN_MODE") == "" {
		return
	}
	mode := os.Getenv("GODE_FAKE_PLUGIN_MODE")
	if mode == "crash" {
		fmt.Fprintln(os.Stderr, "simulated immediate crash")
		os.Exit(2)
	}
	h := &fakePluginHandler{mode: mode}
	if err := godeplugin.ServeStdio(context.Background(), h); err != nil {
		fmt.Fprintln(os.Stderr, "serve error:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

type fakePluginHandler struct {
	godeplugin.BaseHandler
	mode         string
	mu           sync.Mutex
	cfg          map[string]string
	sec          map[string]string
	assetFetches atomic.Int32
}

func (f *fakePluginHandler) Initialize(_ context.Context, params godeplugin.InitParams) (godeplugin.InitResult, error) {
	f.mu.Lock()
	f.cfg = params.Config
	f.sec = params.Secrets
	f.mu.Unlock()
	fmt.Fprintln(os.Stderr, "fake plugin initialized")
	return godeplugin.InitResult{
		Name:            "Fake Plugin",
		Version:         "0.1.0",
		ProtocolVersion: godeplugin.ProtocolVersion,
		StatusText:      "Connected",
		Connected:       true,
	}, nil
}

func (f *fakePluginHandler) ConfigChanged(_ context.Context, params godeplugin.ConfigChangedParams) error {
	f.mu.Lock()
	f.cfg = params.Config
	f.sec = params.Secrets
	f.mu.Unlock()
	return nil
}

func (f *fakePluginHandler) QueryView(_ context.Context, params godeplugin.ViewQueryParams) (godeplugin.ViewQueryResult, error) {
	if f.mode == "slow" {
		time.Sleep(2 * time.Second)
	}
	f.mu.Lock()
	site := f.cfg["siteURL"]
	tok := f.sec["apiToken"]
	f.mu.Unlock()
	return godeplugin.ViewQueryResult{
		Items: []godeplugin.ViewItem{
			{
				ID:          "item-1",
				Title:       fmt.Sprintf("query=%s site=%s hasTok=%v", params.Query, site, tok != ""),
				DocumentURI: "gode-plugin://test.fake/doc/1",
			},
		},
	}, nil
}

func (f *fakePluginHandler) OpenDocument(_ context.Context, params godeplugin.DocumentOpenParams) (godeplugin.DocumentView, error) {
	return godeplugin.DocumentView{
		URI:          params.URI,
		TabTitle:     "DOC-1",
		Title:        "Fake Doc",
		MarkdownBody: "# Hello\n![img](gode-asset://test.fake/img/1)",
	}, nil
}

func (f *fakePluginHandler) ResolveAsset(_ context.Context, params godeplugin.AssetResolveParams) (godeplugin.AssetResolveResult, error) {
	n := f.assetFetches.Add(1)
	payload := fmt.Sprintf("PNGDATA-%d-%s", n, params.URL)
	return godeplugin.AssetResolveResult{
		MimeType:   "image/png",
		DataBase64: base64.StdEncoding.EncodeToString([]byte(payload)),
	}, nil
}

func (f *fakePluginHandler) ExecuteAction(_ context.Context, params godeplugin.ActionExecuteParams) (godeplugin.ActionExecuteResult, error) {
	return godeplugin.ActionExecuteResult{
		Toast: "executed:" + params.ActionID,
	}, nil
}

func (f *fakePluginHandler) ListMCPTools(context.Context) ([]godeplugin.MCPToolDef, error) {
	return []godeplugin.MCPToolDef{
		{
			Name:        "fake_echo",
			Description: "Echo test tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"msg":{"type":"string"}}}`),
		},
	}, nil
}

func (f *fakePluginHandler) CallMCPTool(_ context.Context, params godeplugin.MCPToolCallParams) (godeplugin.MCPToolCallResult, error) {
	return godeplugin.MCPToolCallResult{
		Content: []godeplugin.MCPContentBlock{{Type: "text", Text: "echo:" + string(params.Arguments)}},
	}, nil
}

type stubConfigProvider struct {
	mu      sync.Mutex
	enabled map[string]bool
	cfg     map[string]map[string]string
	secRefs map[string]map[string]string
}

func (s *stubConfigProvider) GodeVersion() string      { return "0.7.0" }
func (s *stubConfigProvider) Locale() string           { return "zh-Hans" }
func (s *stubConfigProvider) WorkspaceRoots() []string { return []string{"/tmp/ws"} }
func (s *stubConfigProvider) PluginEnabled(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.enabled[id]; ok {
		return v
	}
	return true
}
func (s *stubConfigProvider) PluginConfig(id string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for k, v := range s.cfg[id] {
		out[k] = v
	}
	return out
}
func (s *stubConfigProvider) PluginSecretRefs(id string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for k, v := range s.secRefs[id] {
		out[k] = v
	}
	return out
}

func writeFakePluginManifest(t *testing.T, rootDir, id string) string {
	t.Helper()
	dir := filepath.Join(rootDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Placeholder file for ResolveEntry when not overridden.
	if err := os.WriteFile(filepath.Join(dir, "dummy"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := godeplugin.Manifest{
		ID:          id,
		Name:        "Fake Plugin",
		Version:     "0.1.0",
		Runtime:     godeplugin.RuntimeSpec{Kind: "stdio-rpc", Entry: map[string]string{PlatformKey(runtime.GOOS, runtime.GOARCH): "dummy"}},
		Permissions: []string{"mcp:register", "network:https://*.atlassian.net"},
		Contributes: godeplugin.ContributesSpec{
			SidebarViews: []godeplugin.SidebarViewContribution{{ID: "fake.view", Title: "Fake"}},
			Commands:     []godeplugin.CommandContribution{{ID: "fake.cmd", Title: "Fake Cmd"}},
			StatusBar:    []godeplugin.StatusBarContribution{{ID: "fake.status", Label: "Fake"}},
			URLHosts:     []string{"*.atlassian.net"},
		},
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, ManifestFilename), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestManagerLifecycleRPCAssetCacheAndMCP(t *testing.T) {
	t.Setenv("GODE_TEST_FAKE_TOK", "super-secret-token")
	restore := secrets.SetBackendForTest(nil)
	defer restore()

	userDir := t.TempDir()
	cacheDir := t.TempDir()
	writeFakePluginManifest(t, userDir, "test.fake")

	cfg := &stubConfigProvider{
		enabled: map[string]bool{"test.fake": true},
		cfg:     map[string]map[string]string{"test.fake": {"siteURL": "https://acme.atlassian.net"}},
		secRefs: map[string]map[string]string{"test.fake": {"apiToken": "$GODE_TEST_FAKE_TOK"}},
	}
	mgr := NewManager(ManagerOptions{
		UserPluginsDir: userDir,
		AssetCacheDir:  cacheDir,
		ConfigProvider: cfg,
	})
	defer mgr.Close()

	inst, ok := mgr.Instance("test.fake")
	if !ok {
		t.Fatal("expected test.fake to be discovered")
	}
	inst.overrideCmd = os.Args[0]
	inst.overrideArgs = []string{"-test.run=TestHelperFakePluginProcess"}
	inst.extraEnv = []string{"GODE_FAKE_PLUGIN_MODE=normal"}

	ctx := context.Background()

	// 1. Lazy start + QueryView verifies config & secret injection.
	vr, err := mgr.QueryView(ctx, "test.fake", godeplugin.ViewQueryParams{ViewID: "fake.view", Query: "abc"})
	if err != nil {
		t.Fatalf("QueryView failed: %v", err)
	}
	if len(vr.Items) != 1 || !strings.Contains(vr.Items[0].Title, "hasTok=true") || !strings.Contains(vr.Items[0].Title, "acme.atlassian.net") {
		t.Fatalf("unexpected QueryView items: %+v", vr.Items)
	}

	// 2. ConfigChanged hot-update without restarting process.
	cfg.mu.Lock()
	cfg.cfg["test.fake"]["siteURL"] = "https://beta.atlassian.net"
	cfg.mu.Unlock()
	if err := mgr.PushConfig(ctx, "test.fake"); err != nil {
		t.Fatalf("PushConfig failed: %v", err)
	}
	vr2, err := mgr.QueryView(ctx, "test.fake", godeplugin.ViewQueryParams{ViewID: "fake.view", Query: "xyz"})
	if err != nil || !strings.Contains(vr2.Items[0].Title, "beta.atlassian.net") {
		t.Fatalf("expected updated config in QueryView, got (%+v, %v)", vr2, err)
	}

	// 3. OpenDocument routing.
	doc, err := mgr.OpenDocument(ctx, "gode-plugin://test.fake/doc/1", false)
	if err != nil || doc.TabTitle != "DOC-1" {
		t.Fatalf("OpenDocument failed: (%+v, %v)", doc, err)
	}

	// 4. ResolveAsset + disk cache hit (second call must return cached PNGDATA-1 without re-fetching).
	b1, err := mgr.ResolveAsset(ctx, "", "gode-asset://test.fake/img/1")
	if err != nil || !strings.HasPrefix(string(b1), "PNGDATA-1-") {
		t.Fatalf("ResolveAsset first call: got (%q, %v)", string(b1), err)
	}
	b2, err := mgr.ResolveAsset(ctx, "", "gode-asset://test.fake/img/1")
	if err != nil || string(b2) != string(b1) {
		t.Fatalf("ResolveAsset cached call mismatch: got (%q, %v)", string(b2), err)
	}

	// 5. ExecuteAction.
	act, err := mgr.ExecuteAction(ctx, "test.fake", godeplugin.ActionExecuteParams{ActionID: "run_task"})
	if err != nil || act.Toast != "executed:run_task" {
		t.Fatalf("ExecuteAction: got (%+v, %v)", act, err)
	}

	// 6. MCP tool discovery and invocation.
	tools := mgr.ListAllMCPTools(ctx)
	if len(tools) != 1 || tools[0].Name != "fake_echo" {
		t.Fatalf("ListAllMCPTools: got %+v", tools)
	}
	mcpRes, err := mgr.CallPluginMCPTool(ctx, "fake_echo", json.RawMessage(`{"msg":"hi"}`))
	if err != nil || len(mcpRes.Content) != 1 || !strings.Contains(mcpRes.Content[0].Text, "hi") {
		t.Fatalf("CallPluginMCPTool: got (%+v, %v)", mcpRes, err)
	}

	// 7. External URL matching.
	if pid, ok := mgr.MatchExternalURL("https://beta.atlassian.net/browse/PROJ-1"); !ok || pid != "test.fake" {
		t.Fatalf("MatchExternalURL failed: (%q, %v)", pid, ok)
	}

	// 8. Captured stderr logs.
	if logs := inst.Logs(); len(logs) == 0 {
		t.Fatal("expected captured stderr log lines")
	}
}

func TestInstanceTimeoutAndCircuitBreaker(t *testing.T) {
	userDir := t.TempDir()
	writeFakePluginManifest(t, userDir, "test.slow")
	writeFakePluginManifest(t, userDir, "test.crash")

	mgr := NewManager(ManagerOptions{UserPluginsDir: userDir, AssetCacheDir: t.TempDir()})
	defer mgr.Close()

	// Timeout test.
	slow, _ := mgr.Instance("test.slow")
	slow.overrideCmd = os.Args[0]
	slow.overrideArgs = []string{"-test.run=TestHelperFakePluginProcess"}
	slow.extraEnv = []string{"GODE_FAKE_PLUGIN_MODE=slow"}
	if err := slow.EnsureStarted(context.Background()); err != nil {
		t.Fatalf("slow start: %v", err)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := slow.QueryView(shortCtx, godeplugin.ViewQueryParams{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}

	// Circuit breaker after 3 rapid crashes.
	crash, _ := mgr.Instance("test.crash")
	crash.overrideCmd = os.Args[0]
	crash.overrideArgs = []string{"-test.run=TestHelperFakePluginProcess"}
	crash.extraEnv = []string{"GODE_FAKE_PLUGIN_MODE=crash"}
	for i := 0; i < maxCrashesInWindow; i++ {
		_ = crash.EnsureStarted(context.Background())
		// Wait briefly for readLoop to observe exit.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			st, _ := crash.State()
			if st == StateStopped || st == StateFaulted {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	if st, _ := crash.State(); st != StateFaulted {
		t.Fatalf("expected StateFaulted after %d crashes, got %s", maxCrashesInWindow, st)
	}
	if err := crash.EnsureStarted(context.Background()); err == nil || !strings.Contains(err.Error(), "熔断") {
		t.Fatalf("expected circuit breaker error, got %v", err)
	}
	crash.ResetCircuitBreaker()
	if st, _ := crash.State(); st != StateStopped {
		t.Fatalf("expected StateStopped after reset, got %s", st)
	}
}

func TestExpiredContextDoesNotTripCircuitBreaker(t *testing.T) {
	userDir := t.TempDir()
	writeFakePluginManifest(t, userDir, "test.expired")
	mgr := NewManager(ManagerOptions{UserPluginsDir: userDir, AssetCacheDir: t.TempDir()})
	defer mgr.Close()
	inst, ok := mgr.Instance("test.expired")
	if !ok {
		t.Fatal("missing test.expired instance")
	}
	inst.overrideCmd = os.Args[0]
	inst.overrideArgs = []string{"-test.run=TestHelperFakePluginProcess"}
	inst.extraEnv = []string{"GODE_FAKE_PLUGIN_MODE=crash"}

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	for i := 0; i < maxCrashesInWindow+2; i++ {
		err := inst.EnsureStarted(expired)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("call %d: expected DeadlineExceeded, got %v", i, err)
		}
	}
	if st, _ := inst.State(); st == StateFaulted {
		t.Fatalf("expired caller context must not trip circuit breaker, got %s", st)
	}
}
