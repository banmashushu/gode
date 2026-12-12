package engine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gode/internal/deps"
)

func writeEngineTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestSelectDepsModulesAndSyncForGoWorkChildModules(t *testing.T) {
	ws := t.TempDir()
	writeEngineTestFile(t, filepath.Join(ws, "go.work"), "go 1.21\n\nuse (\n\t./submod-a\n\t./submod-b\n)\n")
	writeEngineTestFile(t, filepath.Join(ws, "submod-a", "go.mod"), "module example.com/submod-a\n\ngo 1.21\n")
	writeEngineTestFile(t, filepath.Join(ws, "submod-a", "a.go"), "package submoda\n\nfunc A() string { return \"a\" }\n")
	writeEngineTestFile(t, filepath.Join(ws, "submod-b", "go.mod"), "module example.com/submod-b\n\ngo 1.21\n")
	writeEngineTestFile(t, filepath.Join(ws, "submod-b", "b.go"), "package submodb\n\nfunc B() string { return \"b\" }\n")

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	eng.SetDepsEnvProvider(func(providerID string) map[string]string {
		if providerID == "go" {
			return map[string]string{"GOPROXY": "off"}
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Default empty filter returns only top-level go.work module (no root+child duplication).
	topGraphs, err := eng.DepsList(ctx, "", false)
	if err != nil {
		t.Fatalf("DepsList(empty): %v", err)
	}
	if len(topGraphs) != 1 || filepath.Base(topGraphs[0].Module.ManifestPath) != "go.work" {
		t.Fatalf("expected 1 top-level go.work graph, got %+v", topGraphs)
	}

	// 2. Targeting child submodule by absolute dir, relative dir, abs manifest, rel manifest, and module name.
	subADir := filepath.Join(ws, "submod-a")
	subAGoMod := filepath.Join(subADir, "go.mod")
	subBGoMod := filepath.Join(ws, "submod-b", "go.mod")

	cases := []struct {
		name         string
		filter       string
		wantModName  string
		wantManifest string
	}{
		{"abs child dir", subADir, "example.com/submod-a", subAGoMod},
		{"rel child dir", "submod-a", "example.com/submod-a", subAGoMod},
		{"abs child manifest", subAGoMod, "example.com/submod-a", subAGoMod},
		{"rel child manifest", "submod-a/go.mod", "example.com/submod-a", subAGoMod},
		{"child module name", "example.com/submod-a", "example.com/submod-a", subAGoMod},
		{"second child abs manifest", subBGoMod, "example.com/submod-b", subBGoMod},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			graphs, lErr := eng.DepsList(ctx, tc.filter, false)
			if lErr != nil {
				t.Fatalf("DepsList(%q): %v", tc.filter, lErr)
			}
			if len(graphs) != 1 {
				t.Fatalf("DepsList(%q) len = %d, want 1: %+v", tc.filter, len(graphs), graphs)
			}
			if graphs[0].Module.Name != tc.wantModName || filepath.Clean(graphs[0].Module.ManifestPath) != filepath.Clean(tc.wantManifest) {
				t.Errorf("DepsList(%q) module = %+v, want name=%q manifest=%q", tc.filter, graphs[0].Module, tc.wantModName, tc.wantManifest)
			}
		})
	}

	// 3. DepsSync targeting a child submodule runs `go mod tidy` on that child cleanly.
	if _, err := eng.DepsSync(ctx, subADir, "go", ""); err != nil {
		t.Fatalf("DepsSync(submod-a): %v", err)
	}
	if _, err := eng.DepsSync(ctx, "submod-b/go.mod", "go", ""); err != nil {
		t.Fatalf("DepsSync(submod-b/go.mod): %v", err)
	}

	// 4. DepsSync targeting the go.work-only root defaults to `work-sync` (`go work sync`) and succeeds.
	if _, err := eng.DepsSync(ctx, "", "go", ""); err != nil {
		t.Fatalf("DepsSync(go.work root): %v", err)
	}
}

type fakeMultiModuleMavenProvider struct {
	lastGraphMod deps.ModuleDescriptor
	lastSyncMod  deps.ModuleDescriptor
	lastSyncAct  string
	lastVulnMod  deps.ModuleDescriptor
}

func (f *fakeMultiModuleMavenProvider) ID() string          { return "maven" }
func (f *fakeMultiModuleMavenProvider) DisplayName() string { return "Maven" }

func (f *fakeMultiModuleMavenProvider) Detect(root string) ([]deps.ModuleDescriptor, bool) {
	return deps.NewMavenProvider().Detect(root)
}

func (f *fakeMultiModuleMavenProvider) LoadGraph(_ context.Context, mod deps.ModuleDescriptor) (*deps.DependencyGraph, error) {
	f.lastGraphMod = mod
	return &deps.DependencyGraph{
		ProviderID: "maven",
		Module:     mod,
		LoadedAt:   time.Now().UTC(),
	}, nil
}

func (f *fakeMultiModuleMavenProvider) ExternalLibraries(_ context.Context, _ deps.ModuleDescriptor) ([]deps.ExternalLibRoot, error) {
	return nil, nil
}

func (f *fakeMultiModuleMavenProvider) Actions(_ deps.ModuleDescriptor) []deps.BuildAction {
	return []deps.BuildAction{
		{ID: "reload", Label: "Reload", Group: "sync", NeedsLSPReload: true},
	}
}

func (f *fakeMultiModuleMavenProvider) RunAction(_ context.Context, mod deps.ModuleDescriptor, actionID string, _ deps.ActionOpts, out io.Writer) error {
	f.lastSyncMod = mod
	f.lastSyncAct = actionID
	if out != nil {
		_, _ = io.WriteString(out, "synced:"+mod.Name+":"+actionID)
	}
	return nil
}

func (f *fakeMultiModuleMavenProvider) CheckUpdates(_ context.Context, _ deps.ModuleDescriptor) ([]deps.OutdatedDep, error) {
	return nil, nil
}

func (f *fakeMultiModuleMavenProvider) CheckVulns(_ context.Context, mod deps.ModuleDescriptor) ([]deps.VulnAlert, error) {
	f.lastVulnMod = mod
	return []deps.VulnAlert{
		{ID: "CVE-2026-9999", Module: mod.Name, FoundVersion: "1.0.0"},
	}, nil
}

func TestSelectDepsModulesForMavenMultiModuleChildren(t *testing.T) {
	ws := t.TempDir()
	writeEngineTestFile(t, filepath.Join(ws, "pom.xml"), `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <groupId>com.acme</groupId>
  <artifactId>acme-parent</artifactId>
  <version>1.0.0</version>
  <packaging>pom</packaging>
  <modules>
    <module>sub</module>
    <module>nested</module>
  </modules>
</project>
`)
	writeEngineTestFile(t, filepath.Join(ws, "sub", "pom.xml"), `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <parent>
    <groupId>com.acme</groupId>
    <artifactId>acme-parent</artifactId>
    <version>1.0.0</version>
  </parent>
  <artifactId>acme-sub</artifactId>
</project>
`)
	writeEngineTestFile(t, filepath.Join(ws, "nested", "pom.xml"), `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <parent>
    <groupId>com.acme</groupId>
    <artifactId>acme-parent</artifactId>
    <version>1.0.0</version>
  </parent>
  <artifactId>acme-nested</artifactId>
  <packaging>pom</packaging>
  <modules>
    <module>leaf</module>
  </modules>
</project>
`)
	writeEngineTestFile(t, filepath.Join(ws, "nested", "leaf", "pom.xml"), `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <parent>
    <groupId>com.acme</groupId>
    <artifactId>acme-nested</artifactId>
    <version>1.0.0</version>
  </parent>
  <artifactId>acme-leaf</artifactId>
</project>
`)

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	fake := &fakeMultiModuleMavenProvider{}
	eng.RegisterDepsProvider(fake)

	ctx := context.Background()

	// 1. Default empty filter returns only parent root (not duplicated with children).
	rootMods, err := eng.selectDepsModules("", "maven")
	if err != nil {
		t.Fatalf("selectDepsModules(empty): %v", err)
	}
	if len(rootMods) != 1 || rootMods[0].Name != "acme-parent" {
		t.Fatalf("expected only root acme-parent for empty filter, got %+v", rootMods)
	}

	// 2. Workspace root directory filter also returns only parent root (not duplicated with children).
	wsMods, err := eng.selectDepsModules(ws, "maven")
	if err != nil || len(wsMods) != 1 || wsMods[0].Name != "acme-parent" {
		t.Fatalf("selectDepsModules(ws) = (%+v, %v), want [acme-parent]", wsMods, err)
	}

	// 3. Targeting direct child and nested grandchild by dir, manifest path, and artifact name.
	subDir := filepath.Join(ws, "sub")
	subPom := filepath.Join(subDir, "pom.xml")
	leafDir := filepath.Join(ws, "nested", "leaf")
	leafPom := filepath.Join(leafDir, "pom.xml")

	for _, tc := range []struct {
		filter   string
		wantName string
	}{
		{subDir, "acme-sub"},
		{subPom, "acme-sub"},
		{"sub", "acme-sub"},
		{"sub/pom.xml", "acme-sub"},
		{"acme-sub", "acme-sub"},
		{leafDir, "acme-leaf"},
		{leafPom, "acme-leaf"},
		{"nested/leaf", "acme-leaf"},
		{"nested/leaf/pom.xml", "acme-leaf"},
		{"acme-leaf", "acme-leaf"},
	} {
		graphs, gErr := eng.DepsList(ctx, tc.filter, false)
		if gErr != nil || len(graphs) != 1 || graphs[0].Module.Name != tc.wantName {
			t.Fatalf("DepsList(%q) = (%+v, %v), want single module %q", tc.filter, graphs, gErr, tc.wantName)
		}
		out, sErr := eng.DepsSync(ctx, tc.filter, "maven", "")
		if sErr != nil || !strings.Contains(out, "synced:"+tc.wantName+":reload") || fake.lastSyncMod.Name != tc.wantName {
			t.Fatalf("DepsSync(%q) = (%q, %v) mod=%+v, want %q", tc.filter, out, sErr, fake.lastSyncMod, tc.wantName)
		}
		alerts, vErr := eng.DepsVulnCheck(ctx, tc.filter, "maven")
		if vErr != nil || len(alerts) != 1 || alerts[0].Module != tc.wantName || fake.lastVulnMod.Name != tc.wantName {
			t.Fatalf("DepsVulnCheck(%q) = (%+v, %v) mod=%+v, want %q", tc.filter, alerts, vErr, fake.lastVulnMod, tc.wantName)
		}
	}
}
