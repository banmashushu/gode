package deps

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type stubProvider struct {
	id          string
	displayName string
	detectFn    func(root string) ([]ModuleDescriptor, bool)
	loadGraphFn func(ctx context.Context, mod ModuleDescriptor) (*DependencyGraph, error)
	extLibsFn   func(ctx context.Context, mod ModuleDescriptor) ([]ExternalLibRoot, error)
	actions     []BuildAction
	runActionFn func(ctx context.Context, mod ModuleDescriptor, actionID string, opts ActionOpts, out io.Writer) error
	updatesFn   func(ctx context.Context, mod ModuleDescriptor) ([]OutdatedDep, error)
}

func (s *stubProvider) ID() string          { return s.id }
func (s *stubProvider) DisplayName() string { return s.displayName }

func (s *stubProvider) Detect(root string) ([]ModuleDescriptor, bool) {
	if s.detectFn != nil {
		return s.detectFn(root)
	}
	return nil, false
}

func (s *stubProvider) LoadGraph(ctx context.Context, mod ModuleDescriptor) (*DependencyGraph, error) {
	if s.loadGraphFn != nil {
		return s.loadGraphFn(ctx, mod)
	}
	return &DependencyGraph{Module: mod}, nil
}

func (s *stubProvider) ExternalLibraries(ctx context.Context, mod ModuleDescriptor) ([]ExternalLibRoot, error) {
	if s.extLibsFn != nil {
		return s.extLibsFn(ctx, mod)
	}
	return nil, nil
}

func (s *stubProvider) Actions(_ ModuleDescriptor) []BuildAction {
	return s.actions
}

func (s *stubProvider) RunAction(ctx context.Context, mod ModuleDescriptor, actionID string, opts ActionOpts, out io.Writer) error {
	if s.runActionFn != nil {
		return s.runActionFn(ctx, mod, actionID, opts, out)
	}
	return nil
}

func (s *stubProvider) CheckUpdates(ctx context.Context, mod ModuleDescriptor) ([]OutdatedDep, error) {
	if s.updatesFn != nil {
		return s.updatesFn(ctx, mod)
	}
	return nil, nil
}

type fullStubProvider struct {
	stubProvider
	vulnsFn   func(ctx context.Context, mod ModuleDescriptor) ([]VulnAlert, error)
	upgradeFn func(ctx context.Context, mod ModuleDescriptor, depID, version string, out io.Writer) error
}

func (f *fullStubProvider) CheckVulns(ctx context.Context, mod ModuleDescriptor) ([]VulnAlert, error) {
	if f.vulnsFn != nil {
		return f.vulnsFn(ctx, mod)
	}
	return nil, nil
}

func (f *fullStubProvider) UpgradeDep(ctx context.Context, mod ModuleDescriptor, depID, version string, out io.Writer) error {
	if f.upgradeFn != nil {
		return f.upgradeFn(ctx, mod, depID, version, out)
	}
	return nil
}

func TestIsManifestFile(t *testing.T) {
	cases := []struct {
		path     string
		wantID   string
		wantOkay bool
	}{
		{"go.mod", "go", true},
		{"/workspace/app/go.work", "go", true},
		{`C:\Users\dev\proj\pom.xml`, "maven", true},
		{"/repo/build.gradle", "gradle", true},
		{"/repo/build.gradle.kts", "gradle", true},
		{"/repo/settings.gradle", "gradle", true},
		{"/repo/settings.gradle.kts", "gradle", true},
		{"/repo/Cargo.toml", "cargo", true},
		{"/repo/package.json", "node", true},
		{"/repo/pnpm-workspace.yaml", "node", true},
		{"/repo/pyproject.toml", "python", true},
		{"/repo/requirements.txt", "python", true},
		{"/repo/main.go", "", false},
		{"/repo/README.md", "", false},
		{"", "", false},
	}

	for _, tc := range cases {
		gotID, gotOK := IsManifestFile(tc.path)
		if gotID != tc.wantID || gotOK != tc.wantOkay {
			t.Errorf("IsManifestFile(%q) = (%q, %v), want (%q, %v)", tc.path, gotID, gotOK, tc.wantID, tc.wantOkay)
		}
	}
}

func TestManagerRegistrationAndDetectAll(t *testing.T) {
	m := NewManager("")
	if m.cacheDir == "" {
		t.Fatal("expected default cacheDir to be populated")
	}

	p1 := &stubProvider{
		id:          "go",
		displayName: "Go Modules",
		detectFn: func(root string) ([]ModuleDescriptor, bool) {
			return []ModuleDescriptor{{Name: "example.com/app", RootDir: root, ManifestPath: filepath.Join(root, "go.mod")}}, true
		},
	}
	p2 := &stubProvider{
		id:          "maven",
		displayName: "Maven",
		detectFn: func(root string) ([]ModuleDescriptor, bool) {
			return []ModuleDescriptor{{ProviderID: "maven", Name: "demo", RootDir: root, ManifestPath: filepath.Join(root, "pom.xml")}}, true
		},
	}

	m.Register(nil)
	m.Register(&stubProvider{id: ""})
	m.Register(p1)
	m.Register(p2)

	providers := m.Providers()
	if len(providers) != 2 || providers[0].ID() != "go" || providers[1].ID() != "maven" {
		t.Fatalf("unexpected providers order: %+v", providers)
	}
	if got, ok := m.Provider("go"); !ok || got != p1 {
		t.Fatalf("Provider(go) = (%v, %v), want p1", got, ok)
	}
	if _, ok := m.Provider("unknown"); ok {
		t.Fatal("expected unknown provider lookup to return false")
	}

	mods := m.DetectAll("/tmp/demo-project")
	if len(mods) != 2 {
		t.Fatalf("DetectAll len = %d, want 2", len(mods))
	}
	if mods[0].ProviderID != "go" || mods[0].DisplayName != "Go Modules" {
		t.Errorf("expected normalized ProviderID/DisplayName on mods[0], got %+v", mods[0])
	}
	if mods[1].ProviderID != "maven" || mods[1].DisplayName != "Maven" {
		t.Errorf("expected normalized ProviderID/DisplayName on mods[1], got %+v", mods[1])
	}
}

func TestManagerCacheSnapshotRoundTripAndConcurrency(t *testing.T) {
	cacheDir := t.TempDir()
	mod := ModuleDescriptor{
		ProviderID:   "go",
		DisplayName:  "Go Modules",
		Name:         "example.com/demo",
		Version:      "1.27.3",
		RootDir:      filepath.Join(cacheDir, "proj"),
		ManifestPath: filepath.Join(cacheDir, "proj", "go.mod"),
	}

	expectedGraph := &DependencyGraph{
		ProviderID: "go",
		Module:     mod,
		LoadedAt:   time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		Env: ToolchainEnv{
			Tool:     "go",
			Version:  "1.27.3",
			Home:     "/usr/local/go",
			CacheDir: "/tmp/gomodcache",
			Vars:     map[string]string{"GOPROXY": "https://proxy.golang.org,direct"},
		},
		Nodes: []*DependencyNode{
			{
				ID:        "example.com/dep",
				Name:      "example.com/dep",
				Version:   "v1.2.3",
				Direct:    true,
				Scope:     "direct",
				LocalPath: "/tmp/gomodcache/example.com/dep@v1.2.3",
				Children: []*DependencyNode{
					{
						ID:      "example.com/sub",
						Name:    "example.com/sub",
						Version: "v0.4.0",
						Direct:  false,
						Scope:   "indirect",
					},
				},
			},
		},
		Vulns: []VulnAlert{
			{ID: "GO-2026-0001", Summary: "example vuln", Module: "example.com/sub"},
		},
	}

	p := &stubProvider{
		id:          "go",
		displayName: "Go Modules",
		loadGraphFn: func(_ context.Context, _ ModuleDescriptor) (*DependencyGraph, error) {
			return expectedGraph, nil
		},
	}
	m := NewManager(cacheDir, p)

	if _, ok := m.LoadCachedGraph(mod); ok {
		t.Fatal("expected cache miss before LoadGraph")
	}

	fresh, err := m.LoadGraph(context.Background(), mod)
	if err != nil {
		t.Fatalf("LoadGraph failed: %v", err)
	}
	if fresh.FromCache {
		t.Error("fresh LoadGraph result must have FromCache=false")
	}

	cached, ok := m.LoadCachedGraph(mod)
	if !ok {
		t.Fatal("expected cache hit after LoadGraph")
	}
	if !cached.FromCache {
		t.Error("LoadCachedGraph result must have FromCache=true")
	}
	if cached.Env.Version != "1.27.3" || len(cached.Nodes) != 1 || len(cached.Nodes[0].Children) != 1 {
		t.Fatalf("unexpected cached graph content: %+v", cached)
	}
	if len(cached.Vulns) != 1 || cached.Vulns[0].ID != "GO-2026-0001" {
		t.Fatalf("unexpected cached vulns: %+v", cached.Vulns)
	}

	// Verify concurrent saves and loads are race-free and leave no temp files behind.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.SaveCachedGraph(expectedGraph); err != nil {
				t.Errorf("concurrent SaveCachedGraph failed: %v", err)
			}
			if g, ok := m.LoadCachedGraph(mod); !ok || !g.FromCache {
				t.Errorf("concurrent LoadCachedGraph failed: ok=%v", ok)
			}
		}()
	}
	wg.Wait()

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("ReadDir cacheDir: %v", err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".json" && e.Name()[0] == '.' {
			t.Errorf("found leaked temp file in cacheDir: %s", e.Name())
		}
	}

	// Corrupt cache file must cleanly return (_, false).
	if err := os.WriteFile(m.cachePath(mod), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.LoadCachedGraph(mod); ok {
		t.Fatal("expected corrupted cache file to return false")
	}
}

func TestManagerDelegationAndOptionalInterfaces(t *testing.T) {
	ctx := context.Background()
	basic := &stubProvider{
		id:          "basic",
		displayName: "Basic",
		actions:     []BuildAction{{ID: "sync", Label: "Sync", Group: "sync", NeedsLSPReload: true}},
		extLibsFn: func(_ context.Context, mod ModuleDescriptor) ([]ExternalLibRoot, error) {
			return []ExternalLibRoot{
				{ProviderID: "basic", Group: "SDK", Label: "Shared SDK", Kind: "dir", Path: "/sdk/src", ReadOnly: true},
				{ProviderID: "basic", Group: "Deps", Label: "Deps (" + mod.Name + ")", Kind: "dir", Path: "/cache", ReadOnly: true, SubItems: []ExternalLibRoot{{Label: mod.Name + "-dep", Kind: "dir", Path: "/cache/dep", ReadOnly: true}}},
			}, nil
		},
		runActionFn: func(_ context.Context, _ ModuleDescriptor, actionID string, _ ActionOpts, out io.Writer) error {
			_, _ = io.WriteString(out, "ran:"+actionID)
			return nil
		},
		updatesFn: func(_ context.Context, _ ModuleDescriptor) ([]OutdatedDep, error) {
			return []OutdatedDep{{ID: "lib-a", Current: "1.0.0", Latest: "1.1.0", Direct: true}}, nil
		},
	}

	full := &fullStubProvider{
		stubProvider: stubProvider{id: "full", displayName: "Full"},
		vulnsFn: func(_ context.Context, _ ModuleDescriptor) ([]VulnAlert, error) {
			return []VulnAlert{{ID: "CVE-2026-9999", Summary: "test vuln"}}, nil
		},
		upgradeFn: func(_ context.Context, _ ModuleDescriptor, depID, version string, out io.Writer) error {
			_, _ = io.WriteString(out, depID+"@"+version)
			return nil
		},
	}

	m := NewManager(t.TempDir(), basic, full)

	basicModA := ModuleDescriptor{ProviderID: "basic", Name: "modA", RootDir: "/a"}
	basicModB := ModuleDescriptor{ProviderID: "basic", Name: "modB", RootDir: "/b"}
	fullMod := ModuleDescriptor{ProviderID: "full", Name: "modFull", RootDir: "/c"}
	missingMod := ModuleDescriptor{ProviderID: "missing", Name: "none", RootDir: "/d"}

	// Actions & RunAction
	if acts := m.Actions(basicModA); len(acts) != 1 || acts[0].ID != "sync" {
		t.Fatalf("unexpected Actions: %+v", acts)
	}
	if acts := m.Actions(missingMod); acts != nil {
		t.Fatalf("expected nil actions for missing provider, got %+v", acts)
	}
	var out bytes.Buffer
	if err := m.RunAction(ctx, basicModA, "sync", ActionOpts{}, &out); err != nil {
		t.Fatalf("RunAction failed: %v", err)
	}
	if out.String() != "ran:sync" {
		t.Fatalf("RunAction output = %q, want ran:sync", out.String())
	}

	// ExternalLibraries deduplicates identical leaf SDK roots across modules.
	libs, err := m.ExternalLibraries(ctx, []ModuleDescriptor{basicModA, basicModB})
	if err != nil {
		t.Fatalf("ExternalLibraries failed: %v", err)
	}
	if len(libs) != 3 { // 1 deduplicated Shared SDK + 2 distinct Deps groups
		t.Fatalf("ExternalLibraries len = %d, want 3: %+v", len(libs), libs)
	}

	// CheckUpdates
	updates, err := m.CheckUpdates(ctx, basicModA)
	if err != nil || len(updates) != 1 || updates[0].Latest != "1.1.0" {
		t.Fatalf("CheckUpdates = (%+v, %v)", updates, err)
	}

	// Optional VulnChecker & DepUpgrader
	if _, err := m.CheckVulns(ctx, basicModA); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("expected ErrNotSupported for basic CheckVulns, got %v", err)
	}
	if err := m.UpgradeDep(ctx, basicModA, "x", "1.0", io.Discard); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("expected ErrNotSupported for basic UpgradeDep, got %v", err)
	}

	vulns, err := m.CheckVulns(ctx, fullMod)
	if err != nil || len(vulns) != 1 || vulns[0].ID != "CVE-2026-9999" {
		t.Fatalf("CheckVulns(full) = (%+v, %v)", vulns, err)
	}
	out.Reset()
	if err := m.UpgradeDep(ctx, fullMod, "pkg/x", "v2.0.0", &out); err != nil || out.String() != "pkg/x@v2.0.0" {
		t.Fatalf("UpgradeDep(full) = (%v, %q)", err, out.String())
	}

	// Missing provider errors
	if _, err := m.LoadGraph(ctx, missingMod); !errors.Is(err, ErrProviderNotFound) {
		t.Fatalf("expected ErrProviderNotFound, got %v", err)
	}
	if err := m.RunAction(ctx, missingMod, "x", ActionOpts{}, io.Discard); !errors.Is(err, ErrProviderNotFound) {
		t.Fatalf("expected ErrProviderNotFound, got %v", err)
	}
	if _, err := m.CheckUpdates(ctx, missingMod); !errors.Is(err, ErrProviderNotFound) {
		t.Fatalf("expected ErrProviderNotFound, got %v", err)
	}
	if _, err := m.CheckVulns(ctx, missingMod); !errors.Is(err, ErrProviderNotFound) {
		t.Fatalf("expected ErrProviderNotFound, got %v", err)
	}
	if err := m.UpgradeDep(ctx, missingMod, "x", "1.0", io.Discard); !errors.Is(err, ErrProviderNotFound) {
		t.Fatalf("expected ErrProviderNotFound, got %v", err)
	}
}
