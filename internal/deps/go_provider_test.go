package deps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeFileForTest(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestGoProviderDetectGoMod(t *testing.T) {
	dir := t.TempDir()
	goModContent := `
// Header comment
module "example.com/acme/service" // inline comment

go 1.27.3

replace example.com/old v1.0.0 => ../local/old

replace (
	example.com/a => example.com/b v1.2.0 // block comment
)
`
	writeFileForTest(t, filepath.Join(dir, "go.mod"), goModContent)

	p := NewGoProvider()
	mods, ok := p.Detect(dir)
	if !ok || len(mods) != 1 {
		t.Fatalf("Detect = (%+v, %v), want 1 module", mods, ok)
	}
	m := mods[0]
	if m.ProviderID != "go" || m.DisplayName != "Go Modules" {
		t.Errorf("unexpected provider metadata: %+v", m)
	}
	if m.Name != "example.com/acme/service" {
		t.Errorf("Name = %q, want example.com/acme/service", m.Name)
	}
	if m.Version != "1.27.3" {
		t.Errorf("Version = %q, want 1.27.3", m.Version)
	}
	if m.ManifestPath != filepath.Join(dir, "go.mod") {
		t.Errorf("ManifestPath = %q", m.ManifestPath)
	}

	parsed, err := parseGoModFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatalf("parseGoModFile: %v", err)
	}
	if len(parsed.Replaces) != 2 {
		t.Fatalf("Replaces len = %d, want 2: %+v", len(parsed.Replaces), parsed.Replaces)
	}
	if parsed.Replaces[0].OldPath != "example.com/old" || parsed.Replaces[0].NewPath != "../local/old" {
		t.Errorf("unexpected first replace: %+v", parsed.Replaces[0])
	}
	if parsed.Replaces[1].OldPath != "example.com/a" || parsed.Replaces[1].NewVersion != "v1.2.0" {
		t.Errorf("unexpected second replace: %+v", parsed.Replaces[1])
	}
}

func TestGoProviderDetectGoWorkAndSubdirs(t *testing.T) {
	// 1. go.work with block & single-line use directives.
	wsDir := t.TempDir()
	writeFileForTest(t, filepath.Join(wsDir, "go.work"), `
go 1.27.3

use ./alpha // single-line use

use (
	./beta
	"./gamma svc"
)
`)
	writeFileForTest(t, filepath.Join(wsDir, "alpha", "go.mod"), "module example.com/alpha\ngo 1.27\n")
	writeFileForTest(t, filepath.Join(wsDir, "beta", "go.mod"), "module example.com/beta\ngo 1.27\n")
	writeFileForTest(t, filepath.Join(wsDir, "gamma svc", "go.mod"), "module example.com/gamma\ngo 1.27\n")

	p := NewGoProvider()
	mods, ok := p.Detect(wsDir)
	if !ok || len(mods) != 1 {
		t.Fatalf("Detect go.work = (%+v, %v), want 1 workspace descriptor", mods, ok)
	}
	ws := mods[0]
	if ws.Version != "1.27.3" || ws.ManifestPath != filepath.Join(wsDir, "go.work") {
		t.Errorf("unexpected workspace descriptor: %+v", ws)
	}
	if len(ws.Children) != 3 {
		t.Fatalf("expected 3 go.work children, got %d: %+v", len(ws.Children), ws.Children)
	}
	if ws.Children[0].Name != "example.com/alpha" || ws.Children[1].Name != "example.com/beta" || ws.Children[2].Name != "example.com/gamma" {
		t.Errorf("unexpected workspace children: %+v", ws.Children)
	}

	// 2. go.work with no valid use entries falls back to root go.mod.
	fallbackDir := t.TempDir()
	writeFileForTest(t, filepath.Join(fallbackDir, "go.work"), "go 1.27\n")
	writeFileForTest(t, filepath.Join(fallbackDir, "go.mod"), "module example.com/rootfallback\ngo 1.27.1\n")
	fbMods, ok := p.Detect(fallbackDir)
	if !ok || len(fbMods) != 1 || len(fbMods[0].Children) != 1 || fbMods[0].Children[0].Name != "example.com/rootfallback" {
		t.Fatalf("expected root go.mod fallback child, got %+v (ok=%v)", fbMods, ok)
	}

	// 3. Monorepo without root go.mod/go.work scans 1 level of subdirs and skips vendor/.git/node_modules.
	monoDir := t.TempDir()
	writeFileForTest(t, filepath.Join(monoDir, "svc-a", "go.mod"), "module example.com/svc-a\ngo 1.27\n")
	writeFileForTest(t, filepath.Join(monoDir, "svc-b", "go.mod"), "module example.com/svc-b\ngo 1.27\n")
	writeFileForTest(t, filepath.Join(monoDir, ".git", "go.mod"), "module ignored/git\n")
	writeFileForTest(t, filepath.Join(monoDir, "vendor", "go.mod"), "module ignored/vendor\n")
	writeFileForTest(t, filepath.Join(monoDir, "node_modules", "go.mod"), "module ignored/node\n")

	monoMods, ok := p.Detect(monoDir)
	if !ok || len(monoMods) != 2 {
		t.Fatalf("Detect monoDir = (%+v, %v), want 2", monoMods, ok)
	}
	if monoMods[0].Name != "example.com/svc-a" || monoMods[1].Name != "example.com/svc-b" {
		t.Errorf("unexpected monoMods: %+v", monoMods)
	}

	// 4. Non-Go directory returns false.
	emptyDir := t.TempDir()
	if got, ok := p.Detect(emptyDir); ok || len(got) != 0 {
		t.Fatalf("expected Detect(empty) = (nil, false), got (%+v, %v)", got, ok)
	}
}

func TestBuildGoDependencyNodesAndCycleGuard(t *testing.T) {
	rawList := `
{"Path":"example.com/app","Main":true,"Dir":"/repo"}
{"Path":"example.com/directA","Version":"v1.0.0","Indirect":false,"Dir":"/cache/directA"}
{"Path":"example.com/replaced","Version":"v0.1.0","Indirect":false,"Dir":"/cache/replaced","Replace":{"Path":"../localrep","Dir":"/repo/localrep"}}
{"Path":"example.com/transB","Version":"v2.0.0","Indirect":true,"Dir":"/cache/transB"}
{"Path":"example.com/transC","Version":"v3.0.0","Indirect":true,"Dir":"/cache/transC"}
{"Path":"example.com/orphan","Version":"v0.9.0","Indirect":true,"Dir":"/cache/orphan"}
`
	listMods, err := parseGoListModules(strings.NewReader(rawList))
	if err != nil {
		t.Fatalf("parseGoListModules: %v", err)
	}
	if len(listMods) != 6 {
		t.Fatalf("len(listMods) = %d, want 6", len(listMods))
	}

	// Include an intentional cycle: directA -> transB -> transC -> directA & transB -> transB.
	rawGraph := `
example.com/app example.com/directA@v1.0.0
example.com/app example.com/replaced@v0.1.0
example.com/directA@v1.0.0 example.com/transB@v2.0.0
example.com/transB@v2.0.0 example.com/transC@v3.0.0
example.com/transC@v3.0.0 example.com/directA@v1.0.0
example.com/transB@v2.0.0 example.com/transB@v2.0.0
`
	edges := parseGoModGraph(strings.NewReader(rawGraph))
	nodes := buildGoDependencyNodes(listMods, edges)

	// Top-level: 2 direct (directA, replaced) + 1 unreached orphan indirect (orphan).
	if len(nodes) != 3 {
		t.Fatalf("top-level nodes len = %d, want 3: %+v", len(nodes), nodes)
	}
	if nodes[0].ID != "example.com/directA" || !nodes[0].Direct || nodes[0].Scope != "direct" {
		t.Errorf("nodes[0] = %+v, want directA", nodes[0])
	}
	if len(nodes[0].Children) != 1 || nodes[0].Children[0].ID != "example.com/transB" {
		t.Fatalf("expected directA -> transB, got %+v", nodes[0].Children)
	}
	if len(nodes[0].Children[0].Children) != 1 || nodes[0].Children[0].Children[0].ID != "example.com/transC" {
		t.Fatalf("expected transB -> transC, got %+v", nodes[0].Children[0].Children)
	}
	if len(nodes[0].Children[0].Children[0].Children) != 0 {
		t.Fatalf("cycle back-edge to directA must be pruned, got %+v", nodes[0].Children[0].Children[0].Children)
	}

	// Replace node must point LocalPath to Replace.Dir and mark Scope="replace".
	if nodes[1].ID != "example.com/replaced" || nodes[1].Scope != "replace" || nodes[1].LocalPath != "/repo/localrep" || nodes[1].Replace != "../localrep" {
		t.Errorf("unexpected replaced node: %+v", nodes[1])
	}

	// Orphan indirect module must still appear.
	if nodes[2].ID != "example.com/orphan" || nodes[2].Direct || nodes[2].Scope != "indirect" {
		t.Errorf("unexpected orphan node: %+v", nodes[2])
	}

	// Graph must marshal cleanly to JSON (confirms zero pointer cycles).
	if _, err := json.Marshal(nodes); err != nil {
		t.Fatalf("json.Marshal(nodes) failed: %v", err)
	}
}

func TestExtractOutdatedDeps(t *testing.T) {
	raw := `
{"Path":"example.com/main","Main":true}
{"Path":"example.com/uptodate","Version":"v1.0.0","Indirect":false}
{"Path":"example.com/indirect-old","Version":"v0.1.0","Indirect":true,"Update":{"Path":"example.com/indirect-old","Version":"v0.2.0"}}
{"Path":"example.com/direct-old","Version":"v1.2.0","Indirect":false,"Update":{"Path":"example.com/direct-old","Version":"v1.5.0"}}
`
	mods, err := parseGoListModules(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parseGoListModules: %v", err)
	}
	outdated := extractOutdatedDeps(mods)
	if len(outdated) != 2 {
		t.Fatalf("len(outdated) = %d, want 2: %+v", len(outdated), outdated)
	}
	// Direct deps sorted first.
	if outdated[0].ID != "example.com/direct-old" || !outdated[0].Direct || outdated[0].Current != "v1.2.0" || outdated[0].Latest != "v1.5.0" {
		t.Errorf("outdated[0] = %+v", outdated[0])
	}
	if outdated[1].ID != "example.com/indirect-old" || outdated[1].Direct || outdated[1].Latest != "v0.2.0" {
		t.Errorf("outdated[1] = %+v", outdated[1])
	}
}

func TestParseGovulncheckJSON(t *testing.T) {
	// Synthetic govulncheck -json stream containing:
	// - config & progress noise
	// - GO-2025-1234 with both module-level and richer symbol-level finding (deduplicated)
	// - GO-2025-5678 where finding arrives BEFORE its osv entry and uses details/affected fallback
	fixture := `
{
  "config": {
    "protocol_version": "v1.0.0",
    "scanner_name": "govulncheck",
    "scanner_version": "v1.1.3"
  }
}
{
  "progress": {
    "message": "Scanning your code and packages across dependencies..."
  }
}
{
  "osv": {
    "id": "GO-2025-1234",
    "aliases": ["CVE-2025-11111", "GHSA-abcd-efgh-ijkl"],
    "summary": "HTTP/2 rapid reset denial of service in golang.org/x/net"
  }
}
{
  "finding": {
    "osv": "GO-2025-1234",
    "fixed_version": "v0.33.0",
    "trace": [
      {
        "module": "golang.org/x/net",
        "version": "v0.20.0"
      }
    ]
  }
}
{
  "finding": {
    "osv": "GO-2025-1234",
    "fixed_version": "v0.33.0",
    "trace": [
      {
        "module": "golang.org/x/net",
        "version": "v0.20.0",
        "package": "golang.org/x/net/http2",
        "receiver": "*Server",
        "function": "ServeConn",
        "position": {"filename": "server.go", "line": 412, "column": 6}
      },
      {
        "module": "example.com/app",
        "package": "example.com/app/cmd",
        "function": "main",
        "position": {"filename": "main.go", "line": 28, "column": 14}
      }
    ]
  }
}
{
  "finding": {
    "osv": "GO-2025-5678",
    "trace": [
      {
        "module": "example.com/crypto",
        "version": "v1.0.1",
        "package": "example.com/crypto/cipher",
        "function": "Decrypt"
      }
    ]
  }
}
{
  "osv": {
    "id": "GO-2025-5678",
    "aliases": ["CVE-2025-22222"],
    "details": "Weak nonce handling allows forgery.\nMore details on second line.",
    "affected": [
      {
        "package": {"name": "example.com/crypto"},
        "ranges": [
          {"events": [{"introduced": "0"}, {"fixed": "v1.0.2"}]}
        ]
      }
    ]
  }
}
`

	alerts, err := ParseGovulncheckJSON(strings.NewReader(fixture))
	if err != nil {
		t.Fatalf("ParseGovulncheckJSON: %v", err)
	}
	if len(alerts) != 2 {
		t.Fatalf("len(alerts) = %d, want 2: %+v", len(alerts), alerts)
	}

	a0 := alerts[0]
	if a0.ID != "GO-2025-1234" || a0.Module != "golang.org/x/net" || a0.FoundVersion != "v0.20.0" || a0.FixedVersion != "v0.33.0" {
		t.Errorf("unexpected alerts[0]: %+v", a0)
	}
	if len(a0.Aliases) != 2 || a0.Aliases[0] != "CVE-2025-11111" {
		t.Errorf("unexpected alerts[0] aliases: %+v", a0.Aliases)
	}
	if len(a0.CallStack) != 2 || !strings.Contains(a0.CallStack[0], "golang.org/x/net/http2.*Server.ServeConn (server.go:412)") {
		t.Errorf("expected richest symbol call stack, got %+v", a0.CallStack)
	}

	a1 := alerts[1]
	if a1.ID != "GO-2025-5678" || a1.Summary != "Weak nonce handling allows forgery." || a1.FixedVersion != "v1.0.2" {
		t.Errorf("unexpected alerts[1]: %+v", a1)
	}
}

func TestGoProviderValidationAndMissingGovulncheck(t *testing.T) {
	p := NewGoProvider()
	p.GovulncheckBin = "nonexistent-govulncheck-binary-for-gode-test"

	mod := ModuleDescriptor{ProviderID: "go", RootDir: t.TempDir()}
	_, err := p.CheckVulns(context.Background(), mod)
	if err == nil || !strings.Contains(err.Error(), "go install golang.org/x/vuln/cmd/govulncheck@latest") {
		t.Fatalf("expected helpful govulncheck install hint, got: %v", err)
	}

	// Actions contract check.
	actions := p.Actions(mod)
	if len(actions) != 5 {
		t.Fatalf("len(Actions) = %d, want 5", len(actions))
	}
	wantIDs := []string{"tidy", "download", "verify", "vendor", "vulncheck"}
	for i, want := range wantIDs {
		if actions[i].ID != want {
			t.Errorf("actions[%d].ID = %q, want %q", i, actions[i].ID, want)
		}
	}

	// Unknown action must return ErrInvalidAction.
	if err := p.RunAction(context.Background(), mod, "bogus", ActionOpts{}, nil); !errors.Is(err, ErrInvalidAction) {
		t.Fatalf("expected ErrInvalidAction, got %v", err)
	}

	// UpgradeDep input validation (flag injection protection).
	badIDs := []string{"", "-u", "--flag", "example.com/a@v1.0.0", "example.com/a b"}
	for _, bad := range badIDs {
		if err := p.UpgradeDep(context.Background(), mod, bad, "v1.0.0", nil); err == nil {
			t.Errorf("UpgradeDep(%q) unexpectedly succeeded", bad)
		}
	}
	if err := p.UpgradeDep(context.Background(), mod, "example.com/ok", "-badver", nil); err == nil {
		t.Error("UpgradeDep with leading '-' version unexpectedly succeeded")
	}
}

func TestGoProviderIntegrationLocalModule(t *testing.T) {
	// Self-contained offline multi-module fixture using local replace (zero network access required).
	base := t.TempDir()
	libDir := filepath.Join(base, "localdep")
	appDir := filepath.Join(base, "app")

	writeFileForTest(t, filepath.Join(libDir, "go.mod"), "module example.com/localdep\n\ngo 1.21\n")
	writeFileForTest(t, filepath.Join(libDir, "lib.go"), "package localdep\n\nfunc Hello() string { return \"hi\" }\n")

	writeFileForTest(t, filepath.Join(appDir, "go.mod"), `module example.com/localapp

go 1.21

require example.com/localdep v0.0.0

replace example.com/localdep => ../localdep
`)
	writeFileForTest(t, filepath.Join(appDir, "main.go"), `package main

import (
	"fmt"
	"example.com/localdep"
)

func main() { fmt.Println(localdep.Hello()) }
`)

	p := NewGoProvider()
	p.EnvOverrides = func() map[string]string {
		return map[string]string{"GOPROXY": "off", "GOWORK": "off"}
	}
	m := NewManager(t.TempDir(), p)

	mods := m.DetectAll(appDir)
	if len(mods) != 1 || mods[0].Name != "example.com/localapp" {
		t.Fatalf("DetectAll(appDir) = %+v", mods)
	}
	mod := mods[0]

	ctx := context.Background()

	// LoadGraph
	graph, err := m.LoadGraph(ctx, mod)
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	if graph.FromCache {
		t.Error("expected live LoadGraph FromCache=false")
	}
	if graph.Env.Tool != "go" || graph.Env.Home == "" || graph.Env.Version == "" {
		t.Errorf("incomplete ToolchainEnv: %+v", graph.Env)
	}
	if graph.Env.Vars["GOPROXY"] != "off" {
		t.Errorf("expected EnvOverrides GOPROXY=off to take effect, got %+v", graph.Env.Vars)
	}
	if len(graph.Nodes) != 1 {
		t.Fatalf("expected 1 dependency node, got %d: %+v", len(graph.Nodes), graph.Nodes)
	}
	dep := graph.Nodes[0]
	if dep.ID != "example.com/localdep" || !dep.Direct || dep.Scope != "replace" {
		t.Errorf("unexpected dep node: %+v", dep)
	}
	if filepath.Clean(dep.LocalPath) == "" {
		t.Errorf("expected non-empty LocalPath for replaced dep: %+v", dep)
	}

	// Cached snapshot should now hit with FromCache=true.
	cached, ok := m.LoadCachedGraph(mod)
	if !ok || !cached.FromCache || len(cached.Nodes) != 1 {
		t.Fatalf("LoadCachedGraph = (%+v, %v)", cached, ok)
	}

	// ExternalLibraries
	libs, err := m.ExternalLibraries(ctx, mods)
	if err != nil {
		t.Fatalf("ExternalLibraries: %v", err)
	}
	if len(libs) < 2 {
		t.Fatalf("expected Go SDK + Go Modules roots, got %+v", libs)
	}
	if libs[0].Group != "Go SDK" || !strings.HasSuffix(filepath.ToSlash(libs[0].Path), "/src") || !libs[0].ReadOnly {
		t.Errorf("unexpected Go SDK root: %+v", libs[0])
	}
	if libs[1].Group != "Go Modules" || libs[1].Label != "Go Modules (1)" || len(libs[1].SubItems) != 1 {
		t.Errorf("unexpected Go Modules root: %+v", libs[1])
	}
	if libs[1].SubItems[0].Label != "example.com/localdep@v0.0.0" {
		t.Errorf("unexpected sub-item label: %+v", libs[1].SubItems[0])
	}

	// RunAction("tidy") & RunAction("verify")
	var out bytes.Buffer
	if err := m.RunAction(ctx, mod, "tidy", ActionOpts{Offline: true}, &out); err != nil {
		t.Fatalf("RunAction(tidy) failed: %v (output=%q)", err, out.String())
	}
	out.Reset()
	if err := m.RunAction(ctx, mod, "verify", ActionOpts{Offline: true}, &out); err != nil {
		t.Fatalf("RunAction(verify) failed: %v (output=%q)", err, out.String())
	}
}

func TestGoProviderVendoredModuleLoadGraphExternalLibsAndCheckUpdates(t *testing.T) {
	base := t.TempDir()
	libDir := filepath.Join(base, "localdep")
	appDir := filepath.Join(base, "app")

	writeFileForTest(t, filepath.Join(libDir, "go.mod"), "module example.com/localdep\n\ngo 1.21\n")
	writeFileForTest(t, filepath.Join(libDir, "lib.go"), "package localdep\n\nfunc Hello() string { return \"vendored-hi\" }\n")

	writeFileForTest(t, filepath.Join(appDir, "go.mod"), `module example.com/vendoredapp

go 1.21

require example.com/localdep v0.0.0

replace example.com/localdep => ../localdep
`)
	writeFileForTest(t, filepath.Join(appDir, "main.go"), `package main

import (
	"fmt"
	"example.com/localdep"
)

func main() { fmt.Println(localdep.Hello()) }
`)

	p := NewGoProvider()
	p.EnvOverrides = func() map[string]string {
		return map[string]string{"GOPROXY": "off", "GOWORK": "off"}
	}

	mods, ok := p.Detect(appDir)
	if !ok || len(mods) != 1 {
		t.Fatalf("Detect(appDir) = (%+v, %v)", mods, ok)
	}
	mod := mods[0]
	ctx := context.Background()

	// Create vendor/ directory via `go mod vendor`.
	var vendorOut bytes.Buffer
	if err := p.RunAction(ctx, mod, "vendor", ActionOpts{Offline: true}, &vendorOut); err != nil {
		t.Fatalf("RunAction(vendor) failed: %v (output=%q)", err, vendorOut.String())
	}
	if !fileExists(filepath.Join(appDir, "vendor", "modules.txt")) {
		t.Fatalf("expected vendor/modules.txt to exist after go mod vendor")
	}

	// 1. LoadGraph must succeed even when vendor/ exists.
	graph, err := p.LoadGraph(ctx, mod)
	if err != nil {
		t.Fatalf("LoadGraph on vendored repo failed: %v", err)
	}
	if len(graph.Nodes) != 1 || graph.Nodes[0].ID != "example.com/localdep" {
		t.Fatalf("unexpected vendored graph nodes: %+v", graph.Nodes)
	}

	// 2. ExternalLibraries must succeed and return Go SDK + Go Modules.
	libs, err := p.ExternalLibraries(ctx, mod)
	if err != nil {
		t.Fatalf("ExternalLibraries on vendored repo failed: %v", err)
	}
	if len(libs) < 2 || libs[0].Group != "Go SDK" || libs[1].Group != "Go Modules" || len(libs[1].SubItems) != 1 {
		t.Fatalf("unexpected vendored ExternalLibraries: %+v", libs)
	}

	// 3. CheckUpdates must succeed even when vendor/ exists.
	outdated, err := p.CheckUpdates(ctx, mod)
	if err != nil {
		t.Fatalf("CheckUpdates on vendored repo failed: %v", err)
	}
	if len(outdated) != 0 {
		t.Errorf("expected 0 outdated deps for local replaced module, got %+v", outdated)
	}
}

func TestGoProviderGoWorkWorkspaceAndActions(t *testing.T) {
	wsDir := t.TempDir()
	writeFileForTest(t, filepath.Join(wsDir, "go.work"), "go 1.21\n\nuse (\n\t./alpha\n\t./beta\n)\n")
	writeFileForTest(t, filepath.Join(wsDir, "alpha", "go.mod"), "module example.com/alpha\n\ngo 1.21\n")
	writeFileForTest(t, filepath.Join(wsDir, "alpha", "a.go"), "package alpha\n\nfunc A() string { return \"a\" }\n")
	writeFileForTest(t, filepath.Join(wsDir, "beta", "go.mod"), "module example.com/beta\n\ngo 1.21\n")
	writeFileForTest(t, filepath.Join(wsDir, "beta", "b.go"), "package beta\n\nfunc B() string { return \"b\" }\n")

	p := NewGoProvider()
	p.EnvOverrides = func() map[string]string {
		return map[string]string{"GOPROXY": "off"}
	}

	mods, ok := p.Detect(wsDir)
	if !ok || len(mods) != 1 {
		t.Fatalf("Detect(wsDir) = (%+v, %v)", mods, ok)
	}
	wsMod := mods[0]

	// 1. Actions on go.work without root go.mod must offer work-sync and omit tidy/vendor.
	actions := p.Actions(wsMod)
	actionIDs := make(map[string]BuildAction, len(actions))
	for _, a := range actions {
		actionIDs[a.ID] = a
	}
	if _, hasTidy := actionIDs["tidy"]; hasTidy {
		t.Errorf("go.work-only workspace should not offer tidy action: %+v", actions)
	}
	if _, hasVendor := actionIDs["vendor"]; hasVendor {
		t.Errorf("go.work-only workspace should not offer vendor action: %+v", actions)
	}
	wsSync, hasWorkSync := actionIDs["work-sync"]
	if !hasWorkSync || wsSync.Group != "sync" || !wsSync.NeedsLSPReload {
		t.Errorf("go.work-only workspace should offer work-sync action, got: %+v", actions)
	}

	ctx := context.Background()

	// 2. RunAction("work-sync") executes `go work sync` cleanly.
	var syncOut bytes.Buffer
	if err := p.RunAction(ctx, wsMod, "work-sync", ActionOpts{Offline: true}, &syncOut); err != nil {
		t.Fatalf("RunAction(work-sync) failed: %v (output=%q)", err, syncOut.String())
	}

	// 3. LoadGraph, ExternalLibraries, and CheckUpdates succeed in go.work workspace.
	if _, err := p.LoadGraph(ctx, wsMod); err != nil {
		t.Fatalf("LoadGraph in go.work failed: %v", err)
	}
	libs, err := p.ExternalLibraries(ctx, wsMod)
	if err != nil {
		t.Fatalf("ExternalLibraries in go.work failed: %v", err)
	}
	if len(libs) == 0 || libs[0].Group != "Go SDK" {
		t.Fatalf("expected Go SDK root for go.work, got %+v", libs)
	}
	if _, err := p.CheckUpdates(ctx, wsMod); err != nil {
		t.Fatalf("CheckUpdates in go.work failed: %v", err)
	}

	// 4. Child module still gets standard go.mod actions (including tidy/vendor).
	childActions := p.Actions(wsMod.Children[0])
	foundChildTidy := false
	for _, a := range childActions {
		if a.ID == "tidy" {
			foundChildTidy = true
		}
	}
	if !foundChildTidy {
		t.Errorf("expected child go.mod module to offer tidy action, got %+v", childActions)
	}

	// 5. If a root go.mod also exists beside go.work, tidy/vendor remain available.
	writeFileForTest(t, filepath.Join(wsDir, "go.mod"), "module example.com/root\n\ngo 1.21\n")
	rootActions := p.Actions(wsMod)
	foundRootTidy := false
	for _, a := range rootActions {
		if a.ID == "tidy" {
			foundRootTidy = true
		}
	}
	if !foundRootTidy {
		t.Errorf("expected go.work + root go.mod to still offer tidy action, got %+v", rootActions)
	}
}

func TestGoProviderExternalLibrariesReturnsGoSDKWhenGoListFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock binary test")
	}

	dir := t.TempDir()
	fakeGoroot := filepath.Join(dir, "fake-goroot")
	if err := os.MkdirAll(filepath.Join(fakeGoroot, "src"), 0o755); err != nil {
		t.Fatal(err)
	}

	mockGo := filepath.Join(dir, "mock-go")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"env\" ]; then\n" +
		"  printf '{\"GOROOT\":\"%s\",\"GOMODCACHE\":\"%s\",\"GOVERSION\":\"go1.24.1\"}'\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo 'simulated go list failure' >&2\n" +
		"exit 1\n"
	script = strings.Replace(script, "%s", fakeGoroot, 1)
	script = strings.Replace(script, "%s", filepath.Join(dir, "modcache"), 1)
	if err := os.WriteFile(mockGo, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock-go: %v", err)
	}

	p := NewGoProvider()
	p.GoBin = mockGo
	mod := ModuleDescriptor{ProviderID: "go", RootDir: dir, ManifestPath: filepath.Join(dir, "go.mod")}

	libs, err := p.ExternalLibraries(context.Background(), mod)
	if err != nil {
		t.Fatalf("ExternalLibraries should return Go SDK instead of failing when go list fails, got err=%v", err)
	}
	if len(libs) != 1 {
		t.Fatalf("expected 1 Go SDK root, got %+v", libs)
	}
	if libs[0].Group != "Go SDK" || libs[0].Label != "Go 1.24.1 SDK" || libs[0].Path != filepath.Join(fakeGoroot, "src") || !libs[0].ReadOnly {
		t.Errorf("unexpected Go SDK root: %+v", libs[0])
	}
}

func TestGoProviderGoBinUsesGOROOTOverride(t *testing.T) {
	goroot := t.TempDir()
	binName := "go"
	if runtime.GOOS == "windows" {
		binName = "go.exe"
	}
	goExe := filepath.Join(goroot, "bin", binName)
	if err := os.MkdirAll(filepath.Dir(goExe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goExe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	p := NewGoProvider()
	p.EnvOverrides = func() map[string]string {
		return map[string]string{"GOROOT": goroot}
	}
	if got := p.goBin(); got != goExe {
		t.Errorf("goBin() with GOROOT override = %q, want %q", got, goExe)
	}

	// Explicit GoBin takes precedence over GOROOT override.
	p.GoBin = "/custom/go"
	if got := p.goBin(); got != "/custom/go" {
		t.Errorf("goBin() with explicit GoBin = %q, want /custom/go", got)
	}

	// Non-existent GOROOT binary falls back to "go".
	p.GoBin = ""
	p.EnvOverrides = func() map[string]string {
		return map[string]string{"GOROOT": filepath.Join(t.TempDir(), "missing")}
	}
	if got := p.goBin(); got != "go" {
		t.Errorf("goBin() with missing GOROOT binary = %q, want go", got)
	}

	// On Unix, non-executable file at GOROOT/bin/go falls back to "go".
	if runtime.GOOS != "windows" {
		nonExecRoot := t.TempDir()
		nonExecGo := filepath.Join(nonExecRoot, "bin", "go")
		writeFileForTest(t, nonExecGo, "not executable")
		p.EnvOverrides = func() map[string]string {
			return map[string]string{"GOROOT": nonExecRoot}
		}
		if got := p.goBin(); got != "go" {
			t.Errorf("goBin() with non-executable GOROOT/bin/go = %q, want go", got)
		}
	}
}
