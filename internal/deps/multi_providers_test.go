package deps

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func multiWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func multiWriteExecScript(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write script %s: %v", path, err)
	}
}

// ============================================================================
// 1. Cargo Provider Tests
// ============================================================================

func TestCargoProviderDetectSingleAndWorkspace(t *testing.T) {
	p := NewCargoProvider()
	if p.ID() != "cargo" || p.DisplayName() != "Cargo" {
		t.Fatalf("unexpected identity: id=%q display=%q", p.ID(), p.DisplayName())
	}

	// Single crate
	singleDir := t.TempDir()
	multiWriteFile(t, filepath.Join(singleDir, "Cargo.toml"), `
# Single crate manifest
[package]
name = "hello-rust"
version = "0.2.5" # inline comment
edition = "2021"

[dependencies]
serde = "1.0.210"
`)
	mods, ok := p.Detect(singleDir)
	if !ok || len(mods) != 1 {
		t.Fatalf("Detect single = (%+v, %v), want 1 module", mods, ok)
	}
	if mods[0].ProviderID != "cargo" || mods[0].Name != "hello-rust" || mods[0].Version != "0.2.5" {
		t.Errorf("unexpected single crate descriptor: %+v", mods[0])
	}

	// Workspace with glob pattern and exclude + workspace version inheritance
	wsDir := t.TempDir()
	multiWriteFile(t, filepath.Join(wsDir, "Cargo.toml"), `
[workspace]
members = [
    "crates/*", # glob member
    "apps/cli",
]
exclude = [
    "crates/ignored",
]

[workspace.package]
version = "1.4.0"
`)
	multiWriteFile(t, filepath.Join(wsDir, "crates", "alpha", "Cargo.toml"), `
[package]
name = "ws-alpha"
version.workspace = true
`)
	multiWriteFile(t, filepath.Join(wsDir, "crates", "beta", "Cargo.toml"), `
[package]
name = "ws-beta"
version = "0.9.1"
`)
	multiWriteFile(t, filepath.Join(wsDir, "crates", "ignored", "Cargo.toml"), `
[package]
name = "ws-ignored"
version = "0.0.1"
`)
	multiWriteFile(t, filepath.Join(wsDir, "apps", "cli", "Cargo.toml"), `
[package]
name = "ws-cli"
version = { workspace = true }
`)

	wsMods, ok := p.Detect(wsDir)
	if !ok || len(wsMods) != 1 {
		t.Fatalf("Detect workspace = (%+v, %v), want 1 root descriptor", wsMods, ok)
	}
	ws := wsMods[0]
	if ws.Version != "1.4.0" {
		t.Errorf("workspace Version = %q, want 1.4.0", ws.Version)
	}
	if len(ws.Children) != 3 {
		t.Fatalf("workspace Children len = %d, want 3: %+v", len(ws.Children), ws.Children)
	}
	if ws.Children[0].Name != "ws-alpha" || ws.Children[0].Version != "1.4.0" {
		t.Errorf("child 0 = %+v, want ws-alpha@1.4.0", ws.Children[0])
	}
	if ws.Children[1].Name != "ws-beta" || ws.Children[1].Version != "0.9.1" {
		t.Errorf("child 1 = %+v, want ws-beta@0.9.1", ws.Children[1])
	}
	if ws.Children[2].Name != "ws-cli" || ws.Children[2].Version != "1.4.0" {
		t.Errorf("child 2 = %+v, want ws-cli@1.4.0", ws.Children[2])
	}
}

func TestCargoParseMetadataJSONAndExternalLibs(t *testing.T) {
	cargoHome := filepath.Join(t.TempDir(), ".cargo")
	regIndex := filepath.Join(cargoHome, "registry", "src", "index.crates.io-6f17d22bba15001f")
	serdeDir := filepath.Join(regIndex, "serde-1.0.210")
	serdeDeriveDir := filepath.Join(regIndex, "serde_derive-1.0.210")
	instaDir := filepath.Join(regIndex, "insta-1.40.0")
	projDir := t.TempDir()

	metaJSON := `{
		"packages": [
			{
				"name": "demo-app",
				"version": "0.1.0",
				"id": "path+file:///demo-app#0.1.0",
				"source": null,
				"manifest_path": ` + quoteJSONPath(filepath.Join(projDir, "Cargo.toml")) + `
			},
			{
				"name": "serde",
				"version": "1.0.210",
				"id": "registry+https://github.com/rust-lang/crates.io-index#serde@1.0.210",
				"source": "registry+https://github.com/rust-lang/crates.io-index",
				"manifest_path": ` + quoteJSONPath(filepath.Join(serdeDir, "Cargo.toml")) + `
			},
			{
				"name": "serde_derive",
				"version": "1.0.210",
				"id": "registry+https://github.com/rust-lang/crates.io-index#serde_derive@1.0.210",
				"source": "registry+https://github.com/rust-lang/crates.io-index",
				"manifest_path": ` + quoteJSONPath(filepath.Join(serdeDeriveDir, "Cargo.toml")) + `
			},
			{
				"name": "insta",
				"version": "1.40.0",
				"id": "registry+https://github.com/rust-lang/crates.io-index#insta@1.40.0",
				"source": "registry+https://github.com/rust-lang/crates.io-index",
				"manifest_path": ` + quoteJSONPath(filepath.Join(instaDir, "Cargo.toml")) + `
			}
		],
		"workspace_members": [
			"path+file:///demo-app#0.1.0"
		],
		"resolve": {
			"root": "path+file:///demo-app#0.1.0",
			"nodes": [
				{
					"id": "path+file:///demo-app#0.1.0",
					"dependencies": [
						"registry+https://github.com/rust-lang/crates.io-index#serde@1.0.210",
						"registry+https://github.com/rust-lang/crates.io-index#insta@1.40.0"
					],
					"deps": [
						{
							"name": "serde",
							"pkg": "registry+https://github.com/rust-lang/crates.io-index#serde@1.0.210",
							"dep_kinds": [{"kind": null, "target": null}]
						},
						{
							"name": "insta",
							"pkg": "registry+https://github.com/rust-lang/crates.io-index#insta@1.40.0",
							"dep_kinds": [{"kind": "dev", "target": null}]
						}
					]
				},
				{
					"id": "registry+https://github.com/rust-lang/crates.io-index#serde@1.0.210",
					"dependencies": [
						"registry+https://github.com/rust-lang/crates.io-index#serde_derive@1.0.210"
					],
					"deps": [
						{
							"name": "serde_derive",
							"pkg": "registry+https://github.com/rust-lang/crates.io-index#serde_derive@1.0.210",
							"dep_kinds": [{"kind": null, "target": null}]
						}
					]
				},
				{
					"id": "registry+https://github.com/rust-lang/crates.io-index#serde_derive@1.0.210",
					"dependencies": [],
					"deps": []
				},
				{
					"id": "registry+https://github.com/rust-lang/crates.io-index#insta@1.40.0",
					"dependencies": [],
					"deps": []
				}
			]
		}
	}`

	mod := ModuleDescriptor{
		ProviderID:   "cargo",
		Name:         "demo-app",
		RootDir:      projDir,
		ManifestPath: filepath.Join(projDir, "Cargo.toml"),
	}
	graph, err := ParseCargoMetadataJSON([]byte(metaJSON), mod)
	if err != nil {
		t.Fatalf("ParseCargoMetadataJSON: %v", err)
	}
	if len(graph.Nodes) != 2 {
		t.Fatalf("expected 2 direct nodes (serde, insta), got %d: %+v", len(graph.Nodes), graph.Nodes)
	}
	serdeNode := graph.Nodes[0]
	if serdeNode.Name != "serde" || serdeNode.Version != "1.0.210" || !serdeNode.Direct || serdeNode.Scope != "direct" {
		t.Errorf("unexpected serde node: %+v", serdeNode)
	}
	if serdeNode.LocalPath != serdeDir {
		t.Errorf("serde LocalPath = %q, want %q", serdeNode.LocalPath, serdeDir)
	}
	if len(serdeNode.Children) != 1 || serdeNode.Children[0].Name != "serde_derive" || serdeNode.Children[0].Direct {
		t.Errorf("unexpected serde children: %+v", serdeNode.Children)
	}
	instaNode := graph.Nodes[1]
	if instaNode.Name != "insta" || !instaNode.Direct || instaNode.Scope != "dev" {
		t.Errorf("unexpected insta node: %+v", instaNode)
	}

	// Test CargoProvider.LoadGraph fallback when cargo binary is missing, plus registry dir & ExternalLibraries.
	if err := os.MkdirAll(serdeDir, 0o755); err != nil {
		t.Fatalf("mkdir serdeDir: %v", err)
	}
	multiWriteFile(t, filepath.Join(projDir, "Cargo.toml"), `
[package]
name = "demo-app"
version = "0.1.0"

[dependencies]
serde = { version = "1.0.210", features = ["derive"] }
local_util = { path = "./local_util" }

[dev-dependencies]
tokio-test = "0.4.4"
`)
	p := NewCargoProvider()
	p.CargoBin = filepath.Join(t.TempDir(), "nonexistent-cargo")
	p.CargoOutdatedBin = filepath.Join(t.TempDir(), "nonexistent-cargo-outdated")
	p.CargoHome = cargoHome

	fbGraph, err := p.LoadGraph(context.Background(), mod)
	if err != nil {
		t.Fatalf("fallback LoadGraph: %v", err)
	}
	if len(fbGraph.Nodes) != 3 {
		t.Fatalf("expected 3 fallback nodes, got %d: %+v", len(fbGraph.Nodes), fbGraph.Nodes)
	}

	libs, err := p.ExternalLibraries(context.Background(), mod)
	if err != nil {
		t.Fatalf("ExternalLibraries: %v", err)
	}
	if len(libs) != 1 {
		t.Fatalf("expected 1 ExternalLibRoot, got %+v", libs)
	}
	if libs[0].ProviderID != "cargo" || libs[0].Group != "Cargo" || libs[0].Label != "Cargo Crates (1)" || libs[0].Kind != "dir" {
		t.Errorf("unexpected Cargo ExternalLibRoot: %+v", libs[0])
	}
	if len(libs[0].SubItems) != 1 || libs[0].SubItems[0].Path != serdeDir {
		t.Errorf("unexpected Cargo SubItems: %+v", libs[0].SubItems)
	}

	// Actions check
	actions := p.Actions(mod)
	wantActions := map[string]struct {
		group  string
		reload bool
	}{
		"fetch":  {"sync", true},
		"check":  {"lifecycle", false},
		"build":  {"lifecycle", false},
		"test":   {"lifecycle", false},
		"clippy": {"audit", false},
		"update": {"sync", true},
	}
	if len(actions) != len(wantActions) {
		t.Fatalf("Cargo Actions len = %d, want %d", len(actions), len(wantActions))
	}
	for _, act := range actions {
		want, ok := wantActions[act.ID]
		if !ok {
			t.Errorf("unexpected cargo action %q", act.ID)
			continue
		}
		if act.Group != want.group || act.NeedsLSPReload != want.reload {
			t.Errorf("action %q = (group=%q, reload=%v), want (%q, %v)", act.ID, act.Group, act.NeedsLSPReload, want.group, want.reload)
		}
	}

	// CheckUpdates returns ErrNotSupported when cargo-outdated is absent
	if _, err := p.CheckUpdates(context.Background(), mod); !errors.Is(err, ErrNotSupported) {
		t.Errorf("CheckUpdates err = %v, want ErrNotSupported", err)
	}

	// RunAction rejects unknown action
	if err := p.RunAction(context.Background(), mod, "unknown-action", ActionOpts{}, nil); !errors.Is(err, ErrInvalidAction) {
		t.Errorf("RunAction invalid err = %v, want ErrInvalidAction", err)
	}

	// ParseCargoOutdatedJSON
	outdated, err := ParseCargoOutdatedJSON([]byte(`{"crate_name":"demo","dependencies":[{"name":"serde","project":"1.0.200","compat":"1.0.210","latest":"1.0.215","kind":"Normal"}]}`))
	if err != nil || len(outdated) != 1 || outdated[0].ID != "serde" || outdated[0].Latest != "1.0.215" {
		t.Errorf("ParseCargoOutdatedJSON = (%+v, %v)", outdated, err)
	}
}

func quoteJSONPath(p string) string {
	b := strings.ReplaceAll(p, `\`, `\\`)
	return `"` + b + `"`
}

// ============================================================================
// 2. Node / TypeScript Provider Tests
// ============================================================================

func TestNodeProviderDetectPMWorkspacesGraphLibsActions(t *testing.T) {
	p := NewNodeProvider()
	if p.ID() != "node" || p.DisplayName() != "Node" {
		t.Fatalf("unexpected identity: id=%q display=%q", p.ID(), p.DisplayName())
	}

	// Test package manager detection
	for _, tc := range []struct {
		name  string
		files []string
		want  string
	}{
		{"pnpm lock", []string{"package.json", "pnpm-lock.yaml"}, "pnpm"},
		{"pnpm workspace", []string{"package.json", "pnpm-workspace.yaml"}, "pnpm"},
		{"yarn", []string{"package.json", "yarn.lock"}, "yarn"},
		{"bun lockb", []string{"package.json", "bun.lockb"}, "bun"},
		{"bun lock", []string{"package.json", "bun.lock"}, "bun"},
		{"npm default", []string{"package.json"}, "npm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			for _, f := range tc.files {
				content := "{}"
				if f == "pnpm-workspace.yaml" {
					content = "packages:\n  - 'packages/*'\n"
				}
				multiWriteFile(t, filepath.Join(d, f), content)
			}
			if got := DetectNodePackageManager(d); got != tc.want {
				t.Errorf("DetectNodePackageManager = %q, want %q", got, tc.want)
			}
		})
	}

	// Test pnpm-workspace.yaml + package.json Detect, LoadGraph, ExternalLibraries, Actions
	wsDir := t.TempDir()
	multiWriteFile(t, filepath.Join(wsDir, "pnpm-workspace.yaml"), `
packages:
  - "packages/*"
  - "!packages/ignored"
`)
	multiWriteFile(t, filepath.Join(wsDir, "package.json"), `{
		"name": "acme-web",
		"version": "2.0.0",
		"scripts": {
			"test": "vitest",
			"build": "vite build",
			"dev": "vite"
		},
		"dependencies": {
			"react": "^18.2.0",
			"zod": "^3.23.0"
		},
		"devDependencies": {
			"@types/node": "^22.0.0",
			"typescript": "^5.5.0"
		}
	}`)
	multiWriteFile(t, filepath.Join(wsDir, "packages", "ui", "package.json"), `{"name": "@acme/ui", "version": "1.0.0"}`)
	multiWriteFile(t, filepath.Join(wsDir, "packages", "api", "package.json"), `{"name": "@acme/api", "version": "1.1.0"}`)
	multiWriteFile(t, filepath.Join(wsDir, "packages", "ignored", "package.json"), `{"name": "@acme/ignored", "version": "0.0.1"}`)

	// Create installed node_modules for react and @types/node (leaving zod & typescript uninstalled)
	reactDir := filepath.Join(wsDir, "node_modules", "react")
	multiWriteFile(t, filepath.Join(reactDir, "package.json"), `{"name": "react", "version": "18.3.1"}`)
	typesNodeDir := filepath.Join(wsDir, "node_modules", "@types", "node")
	multiWriteFile(t, filepath.Join(typesNodeDir, "package.json"), `{"name": "@types/node", "version": "22.5.0"}`)

	mods, ok := p.Detect(wsDir)
	if !ok || len(mods) != 1 {
		t.Fatalf("Detect = (%+v, %v), want 1 root module", mods, ok)
	}
	rootMod := mods[0]
	if rootMod.Name != "acme-web" || rootMod.Version != "2.0.0" {
		t.Errorf("unexpected rootMod: %+v", rootMod)
	}
	if len(rootMod.Children) != 2 {
		t.Fatalf("expected 2 workspace children, got %d: %+v", len(rootMod.Children), rootMod.Children)
	}
	if rootMod.Children[0].Name != "@acme/api" || rootMod.Children[1].Name != "@acme/ui" {
		t.Errorf("unexpected workspace children: %+v", rootMod.Children)
	}

	// Test package.json workspaces array detection
	npmWsDir := t.TempDir()
	multiWriteFile(t, filepath.Join(npmWsDir, "package.json"), `{"name": "npm-mono", "version": "1.0.0", "workspaces": ["libs/*"]}`)
	multiWriteFile(t, filepath.Join(npmWsDir, "libs", "shared", "package.json"), `{"name": "shared", "version": "0.1.0"}`)
	npmMods, npmOk := p.Detect(npmWsDir)
	if !npmOk || len(npmMods) != 1 || len(npmMods[0].Children) != 1 || npmMods[0].Children[0].Name != "shared" {
		t.Fatalf("package.json workspaces detect = (%+v, %v)", npmMods, npmOk)
	}

	// LoadGraph
	graph, err := p.LoadGraph(context.Background(), rootMod)
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	if graph.Env.Tool != "pnpm" {
		t.Errorf("Env.Tool = %q, want pnpm", graph.Env.Tool)
	}
	if len(graph.Nodes) != 4 {
		t.Fatalf("Nodes len = %d, want 4: %+v", len(graph.Nodes), graph.Nodes)
	}
	byID := make(map[string]*DependencyNode)
	for _, n := range graph.Nodes {
		byID[n.ID] = n
	}
	if n := byID["react"]; n == nil || !n.Direct || n.Scope != "prod" || n.LocalPath != reactDir || n.Version != "18.3.1" {
		t.Errorf("unexpected react node: %+v", n)
	}
	if n := byID["@types/node"]; n == nil || !n.Direct || n.Scope != "dev" || n.LocalPath != typesNodeDir || n.Version != "22.5.0" {
		t.Errorf("unexpected @types/node node: %+v", n)
	}
	if n := byID["zod"]; n == nil || !n.Direct || n.Scope != "prod" || n.LocalPath != "" {
		t.Errorf("unexpected zod node: %+v", n)
	}

	// ExternalLibraries
	libs, err := p.ExternalLibraries(context.Background(), rootMod)
	if err != nil {
		t.Fatalf("ExternalLibraries: %v", err)
	}
	if len(libs) != 1 {
		t.Fatalf("expected 1 ExternalLibRoot, got %+v", libs)
	}
	if libs[0].ProviderID != "node" || libs[0].Group != "Node" || libs[0].Label != "node_modules (2)" || libs[0].Kind != "dir" {
		t.Errorf("unexpected Node ExternalLibRoot: %+v", libs[0])
	}
	if libs[0].Path != filepath.Join(wsDir, "node_modules") {
		t.Errorf("Node ExternalLibRoot Path = %q", libs[0].Path)
	}
	if len(libs[0].SubItems) != 2 {
		t.Fatalf("expected 2 node_modules subitems, got %+v", libs[0].SubItems)
	}

	// Actions: install + sorted package.json scripts
	actions := p.Actions(rootMod)
	if len(actions) != 4 {
		t.Fatalf("expected 4 actions (install + 3 scripts), got %d: %+v", len(actions), actions)
	}
	if actions[0].ID != "install" || actions[0].Group != "sync" || !actions[0].NeedsLSPReload {
		t.Errorf("unexpected install action: %+v", actions[0])
	}
	wantScripts := []string{"build", "dev", "test"}
	for i, name := range wantScripts {
		act := actions[i+1]
		if act.ID != "script:"+name || act.Label != "run "+name || act.Group != "scripts" {
			t.Errorf("script action %d = %+v, want script:%s / run %s / scripts", i, act, name, name)
		}
	}

	// Unknown script returns ErrInvalidAction
	if err := p.RunAction(context.Background(), rootMod, "script:nonexistent", ActionOpts{}, nil); !errors.Is(err, ErrInvalidAction) {
		t.Errorf("RunAction unknown script err = %v, want ErrInvalidAction", err)
	}
}

func TestParseNpmOutdatedJSON(t *testing.T) {
	// 1. Standard npm / pnpm object format
	npmRaw := `{
		"typescript": {
			"current": "5.4.5",
			"wanted": "5.5.4",
			"latest": "5.6.2",
			"dependent": "acme-web",
			"location": "node_modules/typescript"
		},
		"react": {
			"current": "18.3.1",
			"wanted": "18.3.1",
			"latest": "18.3.1"
		},
		"lodash": {
			"current": "4.17.20",
			"wanted": "4.17.21",
			"latest": "4.17.21"
		}
	}`
	deps, err := ParseNpmOutdatedJSON([]byte(npmRaw))
	if err != nil {
		t.Fatalf("ParseNpmOutdatedJSON npm: %v", err)
	}
	if len(deps) != 2 {
		t.Fatalf("expected 2 outdated deps, got %d: %+v", len(deps), deps)
	}
	if deps[0].ID != "lodash" || deps[0].Current != "4.17.20" || deps[0].Latest != "4.17.21" {
		t.Errorf("deps[0] = %+v", deps[0])
	}
	if deps[1].ID != "typescript" || deps[1].Current != "5.4.5" || deps[1].Latest != "5.6.2" {
		t.Errorf("deps[1] = %+v", deps[1])
	}

	// 2. pnpm array format
	pnpmRaw := `[
		{"packageName": "vite", "current": "5.2.0", "latest": "5.4.0"}
	]`
	pnpmDeps, err := ParseNpmOutdatedJSON([]byte(pnpmRaw))
	if err != nil || len(pnpmDeps) != 1 || pnpmDeps[0].ID != "vite" || pnpmDeps[0].Latest != "5.4.0" {
		t.Errorf("ParseNpmOutdatedJSON pnpm array = (%+v, %v)", pnpmDeps, err)
	}

	// 3. yarn classic NDJSON table format
	yarnRaw := `{"type":"info","data":"Color legend"}
{"type":"table","data":{"head":["Package","Current","Wanted","Latest","Package Type","URL"],"body":[["axios","1.6.0","1.7.0","1.7.7","dependencies","https://axios-http.com"]]}}
`
	yarnDeps, err := ParseNpmOutdatedJSON([]byte(yarnRaw))
	if err != nil || len(yarnDeps) != 1 || yarnDeps[0].ID != "axios" || yarnDeps[0].Current != "1.6.0" || yarnDeps[0].Latest != "1.7.7" {
		t.Errorf("ParseNpmOutdatedJSON yarn = (%+v, %v)", yarnDeps, err)
	}

	// 4. Empty output
	emptyDeps, err := ParseNpmOutdatedJSON([]byte("{}"))
	if err != nil || len(emptyDeps) != 0 {
		t.Errorf("ParseNpmOutdatedJSON empty = (%+v, %v)", emptyDeps, err)
	}

	// 5. End-to-end CheckUpdates handling exit status 1 (Unix)
	if runtime.GOOS != "windows" {
		dir := t.TempDir()
		multiWriteFile(t, filepath.Join(dir, "package.json"), `{"name":"app","dependencies":{"lodash":"^4.17.20"}}`)
		mockNpm := filepath.Join(t.TempDir(), "mock-npm")
		multiWriteExecScript(t, mockNpm, "#!/bin/sh\nprintf '{\"lodash\":{\"current\":\"4.17.20\",\"latest\":\"4.17.21\"}}'\nexit 1\n")

		p := NewNodeProvider()
		p.BinOverrides = map[string]string{"npm": mockNpm}
		mod := ModuleDescriptor{ProviderID: "node", Name: "app", RootDir: dir}
		got, err := p.CheckUpdates(context.Background(), mod)
		if err != nil {
			t.Fatalf("CheckUpdates with exit code 1 failed: %v", err)
		}
		if len(got) != 1 || got[0].ID != "lodash" || got[0].Latest != "4.17.21" || !got[0].Direct {
			t.Errorf("CheckUpdates got %+v", got)
		}
	}
}

// ============================================================================
// 3. Gradle Provider Tests
// ============================================================================

func TestGradleProviderDetectWrapperTreeCacheAndExternalLibs(t *testing.T) {
	p := NewGradleProvider()
	if p.ID() != "gradle" || p.DisplayName() != "Gradle" {
		t.Fatalf("unexpected identity: id=%q display=%q", p.ID(), p.DisplayName())
	}

	// Detect multi-project Kotlin DSL Gradle workspace
	projDir := t.TempDir()
	multiWriteFile(t, filepath.Join(projDir, "settings.gradle.kts"), `
// Workspace settings
rootProject.name = "acme-platform"
include(
    ":api",
    ":services:billing"
)
include(":core")
`)
	multiWriteFile(t, filepath.Join(projDir, "build.gradle.kts"), `
plugins {
    java
}
version = "3.1.0"
dependencies {
    implementation("org.slf4j:slf4j-api:2.0.12")
    api("com.google.guava:guava:33.1.0-jre")
    testImplementation("org.junit.jupiter:junit-jupiter:5.10.2")
}
`)
	multiWriteFile(t, filepath.Join(projDir, "api", "build.gradle.kts"), `version = "3.1.0"`)
	multiWriteFile(t, filepath.Join(projDir, "core", "build.gradle"), `version '3.1.0'`)
	multiWriteFile(t, filepath.Join(projDir, "services", "billing", "build.gradle.kts"), `version = "3.1.0"`)

	mods, ok := p.Detect(projDir)
	if !ok || len(mods) != 1 {
		t.Fatalf("Detect = (%+v, %v), want 1 root module", mods, ok)
	}
	rootMod := mods[0]
	if rootMod.Name != "acme-platform" || rootMod.Version != "3.1.0" {
		t.Errorf("unexpected gradle rootMod: %+v", rootMod)
	}
	if len(rootMod.Children) != 3 {
		t.Fatalf("expected 3 subprojects, got %d: %+v", len(rootMod.Children), rootMod.Children)
	}
	if rootMod.Children[0].Name != "api" || rootMod.Children[1].Name != "services:billing" || rootMod.Children[2].Name != "core" {
		t.Errorf("unexpected subproject names: %+v", rootMod.Children)
	}

	// Wrapper preference (Unix gradlew & Windows gradlew.bat)
	multiWriteFile(t, filepath.Join(projDir, "gradlew"), "#!/bin/sh\n")
	multiWriteFile(t, filepath.Join(projDir, "gradlew.bat"), "@echo off\r\n")
	if w, ok := gradleFindWrapper(projDir, "darwin"); !ok || filepath.Base(w) != "gradlew" {
		t.Errorf("darwin wrapper = (%q, %v), want gradlew", w, ok)
	}
	if w, ok := gradleFindWrapper(projDir, "windows"); !ok || filepath.Base(w) != "gradlew.bat" {
		t.Errorf("windows wrapper = (%q, %v), want gradlew.bat", w, ok)
	}
	// Subproject finds parent wrapper
	if w, ok := gradleFindWrapper(filepath.Join(projDir, "api"), "linux"); !ok || w != filepath.Join(projDir, "gradlew") {
		t.Errorf("subproject parent wrapper = (%q, %v)", w, ok)
	}

	// Set up mock Gradle cache with .jar and -sources.jar
	gradleHome := t.TempDir()
	cacheFilesDir := filepath.Join(gradleHome, "caches", "modules-2", "files-2.1")

	slf4jJar := filepath.Join(cacheFilesDir, "org.slf4j", "slf4j-api", "2.0.12", "abc123", "slf4j-api-2.0.12.jar")
	slf4jSources := filepath.Join(cacheFilesDir, "org.slf4j", "slf4j-api", "2.0.12", "def456", "slf4j-api-2.0.12-sources.jar")
	guavaJar := filepath.Join(cacheFilesDir, "com.google.guava", "guava", "33.1.0-jre", "111222", "guava-33.1.0-jre.jar")
	failAccessJar := filepath.Join(cacheFilesDir, "com.google.guava", "failureaccess", "1.0.2", "333444", "failureaccess-1.0.2.jar")
	multiWriteFile(t, slf4jJar, "fake-jar")
	multiWriteFile(t, slf4jSources, "fake-sources-jar")
	multiWriteFile(t, guavaJar, "fake-jar")
	multiWriteFile(t, failAccessJar, "fake-jar")

	treeRaw := `
runtimeClasspath - Runtime classpath of source set 'main'.
+--- org.slf4j:slf4j-api:2.0.12
+--- com.google.guava:guava:32.0.0-jre -> 33.1.0-jre
|    \--- com.google.guava:failureaccess:1.0.2
+--- org.apache.commons:commons-lang3:3.14.0 (*)
\--- project :core
     \--- org.slf4j:slf4j-api:2.0.12 (*)
`
	nodes := ParseGradleDependencyTree(treeRaw, cacheFilesDir)
	if len(nodes) != 4 {
		t.Fatalf("ParseGradleDependencyTree len = %d, want 4: %+v", len(nodes), nodes)
	}
	if nodes[0].ID != "org.slf4j:slf4j-api" || nodes[0].Version != "2.0.12" || !nodes[0].Direct {
		t.Errorf("node 0 = %+v", nodes[0])
	}
	if nodes[0].LocalPath != slf4jJar || nodes[0].SourcesPath != slf4jSources {
		t.Errorf("slf4j cache paths = (local=%q, sources=%q), want (%q, %q)", nodes[0].LocalPath, nodes[0].SourcesPath, slf4jJar, slf4jSources)
	}
	if nodes[1].ID != "com.google.guava:guava" || nodes[1].Version != "33.1.0-jre" || nodes[1].LocalPath != guavaJar {
		t.Errorf("guava resolved node = %+v", nodes[1])
	}
	if len(nodes[1].Children) != 1 || nodes[1].Children[0].ID != "com.google.guava:failureaccess" || nodes[1].Children[0].Direct || nodes[1].Children[0].LocalPath != failAccessJar {
		t.Errorf("guava children = %+v", nodes[1].Children)
	}
	if nodes[3].ID != "project:core" || nodes[3].Scope != "project" || len(nodes[3].Children) != 1 {
		t.Errorf("project :core node = %+v", nodes[3])
	}

	// Fallback LoadGraph + ExternalLibraries (when gradlew cannot run)
	fallbackDir := t.TempDir()
	multiWriteFile(t, filepath.Join(fallbackDir, "build.gradle.kts"), `
dependencies {
    implementation("org.slf4j:slf4j-api:2.0.12")
    api("com.google.guava:guava:33.1.0-jre")
    testImplementation("org.junit.jupiter:junit-jupiter:5.10.2")
}
`)
	p.GradleBin = filepath.Join(t.TempDir(), "nonexistent-gradle")
	p.GradleUserHome = gradleHome
	fbMod := ModuleDescriptor{ProviderID: "gradle", Name: "fb", RootDir: fallbackDir}
	fbGraph, err := p.LoadGraph(context.Background(), fbMod)
	if err != nil {
		t.Fatalf("Gradle fallback LoadGraph: %v", err)
	}
	if len(fbGraph.Nodes) != 3 {
		t.Fatalf("expected 3 fallback gradle nodes, got %d: %+v", len(fbGraph.Nodes), fbGraph.Nodes)
	}

	libs, err := p.ExternalLibraries(context.Background(), fbMod)
	if err != nil {
		t.Fatalf("Gradle ExternalLibraries: %v", err)
	}
	if len(libs) != 1 {
		t.Fatalf("expected 1 Gradle ExternalLibRoot, got %+v", libs)
	}
	if libs[0].ProviderID != "gradle" || libs[0].Group != "Gradle" || libs[0].Label != "Gradle Libraries (2)" {
		t.Errorf("unexpected Gradle ExternalLibRoot: %+v", libs[0])
	}
	if len(libs[0].SubItems) != 2 {
		t.Fatalf("expected 2 Gradle zip subitems, got %+v", libs[0].SubItems)
	}
	for _, sub := range libs[0].SubItems {
		if sub.Kind != "zip" || !sub.ReadOnly {
			t.Errorf("expected read-only zip subitem, got %+v", sub)
		}
	}
	// Verify slf4j prefers -sources.jar over .jar
	if libs[0].SubItems[1].Path != slf4jSources {
		t.Errorf("slf4j subitem Path = %q, want sources jar %q", libs[0].SubItems[1].Path, slf4jSources)
	}

	// Actions check
	actions := p.Actions(fbMod)
	wantIDs := []string{"refresh", "clean", "compileJava", "test", "assemble", "build"}
	if len(actions) != len(wantIDs) {
		t.Fatalf("Gradle Actions len = %d, want %d", len(actions), len(wantIDs))
	}
	for i, id := range wantIDs {
		if actions[i].ID != id {
			t.Errorf("action %d ID = %q, want %q", i, actions[i].ID, id)
		}
	}
	if actions[0].Group != "sync" || !actions[0].NeedsLSPReload {
		t.Errorf("refresh action = %+v, want sync + NeedsLSPReload", actions[0])
	}

	// RunAction verifies --offline and -x test flags (Unix)
	if runtime.GOOS != "windows" {
		runDir := t.TempDir()
		mockWrapper := filepath.Join(runDir, "gradlew")
		multiWriteExecScript(t, mockWrapper, "#!/bin/sh\necho \"$@\"\n")

		var out bytes.Buffer
		runMod := ModuleDescriptor{ProviderID: "gradle", Name: "run", RootDir: runDir}
		err := p.RunAction(context.Background(), runMod, "build", ActionOpts{Offline: true, SkipTests: true}, &out)
		if err != nil {
			t.Fatalf("Gradle RunAction build: %v", err)
		}
		gotArgs := strings.TrimSpace(out.String())
		if gotArgs != "build --offline -x test" {
			t.Errorf("Gradle RunAction args = %q, want %q", gotArgs, "build --offline -x test")
		}
	}

	if _, err := p.CheckUpdates(context.Background(), fbMod); !errors.Is(err, ErrNotSupported) {
		t.Errorf("Gradle CheckUpdates err = %v, want ErrNotSupported", err)
	}
}

// ============================================================================
// 4. Python Provider Tests
// ============================================================================

func TestPythonProviderDetectVenvGraphExternalLibsAndActions(t *testing.T) {
	p := NewPythonProvider()
	if p.ID() != "python" || p.DisplayName() != "Python" {
		t.Fatalf("unexpected identity: id=%q display=%q", p.ID(), p.DisplayName())
	}

	// 1. pyproject.toml + uv.lock + Unix .venv/lib/python3.12/site-packages
	uvDir := t.TempDir()
	multiWriteFile(t, filepath.Join(uvDir, "pyproject.toml"), `
[project]
name = "acme-ml"
version = "0.5.0"
dependencies = [
    "fastapi>=0.111.0",
    "uvicorn[standard]==0.30.1", # pinned server
    "httpx>=0.27; python_version >= '3.10'",
]

[project.optional-dependencies]
dev = [
    "pytest>=8.0",
]
`)
	multiWriteFile(t, filepath.Join(uvDir, "uv.lock"), "version = 1\n")

	sp312 := filepath.Join(uvDir, ".venv", "lib", "python3.12", "site-packages")
	sp39 := filepath.Join(uvDir, ".venv", "lib", "python3.9", "site-packages")
	if err := os.MkdirAll(filepath.Join(sp312, "fastapi"), 0o755); err != nil {
		t.Fatalf("mkdir sp312: %v", err)
	}
	if err := os.MkdirAll(sp39, 0o755); err != nil {
		t.Fatalf("mkdir sp39: %v", err)
	}

	// On Unix, create a mock `.venv/bin/pip` to verify pip list --format=json version enrichment.
	if runtime.GOOS != "windows" {
		mockPip := filepath.Join(uvDir, ".venv", "bin", "pip")
		multiWriteExecScript(t, mockPip, `#!/bin/sh
if [ "$1" = "list" ] && [ "$2" = "--outdated" ]; then
  echo '[{"name":"fastapi","version":"0.111.0","latest_version":"0.115.0"}]'
  exit 0
fi
if [ "$1" = "list" ]; then
  echo '[{"name":"fastapi","version":"0.112.2"},{"name":"uvicorn","version":"0.30.1"},{"name":"starlette","version":"0.38.2"}]'
  exit 0
fi
exit 0
`)
	}

	mods, ok := p.Detect(uvDir)
	if !ok || len(mods) != 1 {
		t.Fatalf("Python Detect = (%+v, %v), want 1 module", mods, ok)
	}
	uvMod := mods[0]
	if uvMod.Name != "acme-ml" || uvMod.Version != "0.5.0" || uvMod.ManifestPath != filepath.Join(uvDir, "pyproject.toml") {
		t.Errorf("unexpected Python mod: %+v", uvMod)
	}

	// Verify DiscoverPythonVenv prefers python3.12 over python3.9
	venvDir, sitePackages := DiscoverPythonVenv(uvDir)
	if venvDir != filepath.Join(uvDir, ".venv") || sitePackages != sp312 {
		t.Errorf("DiscoverPythonVenv = (%q, %q), want (%q, %q)", venvDir, sitePackages, filepath.Join(uvDir, ".venv"), sp312)
	}

	// Verify Windows venv/Lib/site-packages layout discovery
	winVenvRoot := t.TempDir()
	winSP := filepath.Join(winVenvRoot, "venv", "Lib", "site-packages")
	if err := os.MkdirAll(winSP, 0o755); err != nil {
		t.Fatalf("mkdir winSP: %v", err)
	}
	gotWinVenv, gotWinSP := DiscoverPythonVenv(winVenvRoot)
	if gotWinVenv != filepath.Join(winVenvRoot, "venv") || gotWinSP != winSP {
		t.Errorf("Windows DiscoverPythonVenv = (%q, %q), want (%q, %q)", gotWinVenv, gotWinSP, filepath.Join(winVenvRoot, "venv"), winSP)
	}

	// LoadGraph
	graph, err := p.LoadGraph(context.Background(), uvMod)
	if err != nil {
		t.Fatalf("Python LoadGraph: %v", err)
	}
	if graph.Env.Tool != "uv" || graph.Env.Home != filepath.Join(uvDir, ".venv") || graph.Env.CacheDir != sp312 {
		t.Errorf("unexpected Python ToolchainEnv: %+v", graph.Env)
	}
	byName := make(map[string]*DependencyNode)
	for _, n := range graph.Nodes {
		byName[strings.ToLower(n.Name)] = n
	}
	if n := byName["fastapi"]; n == nil || !n.Direct || n.LocalPath != filepath.Join(sp312, "fastapi") {
		t.Errorf("unexpected fastapi node: %+v", n)
	} else if runtime.GOOS != "windows" && n.Version != "0.112.2" {
		t.Errorf("expected pip-enriched fastapi version 0.112.2, got %q", n.Version)
	}
	if n := byName["uvicorn"]; n == nil || !n.Direct || n.Version != "0.30.1" {
		t.Errorf("unexpected uvicorn node: %+v", n)
	}
	if n := byName["pytest"]; n == nil || !n.Direct || n.Scope != "dev" {
		t.Errorf("unexpected pytest node: %+v", n)
	}
	if runtime.GOOS != "windows" {
		if n := byName["starlette"]; n == nil || n.Direct || n.Scope != "indirect" || n.Version != "0.38.2" {
			t.Errorf("expected indirect starlette node from pip list, got %+v", n)
		}
		outdated, err := p.CheckUpdates(context.Background(), uvMod)
		if err != nil || len(outdated) != 1 || outdated[0].ID != "fastapi" || outdated[0].Latest != "0.115.0" {
			t.Errorf("Python CheckUpdates = (%+v, %v)", outdated, err)
		}
	}

	// ExternalLibraries mounts site-packages
	libs, err := p.ExternalLibraries(context.Background(), uvMod)
	if err != nil {
		t.Fatalf("Python ExternalLibraries: %v", err)
	}
	if len(libs) != 1 {
		t.Fatalf("expected 1 Python ExternalLibRoot, got %+v", libs)
	}
	if libs[0].ProviderID != "python" || libs[0].Group != "Python" || libs[0].Label != "Python site-packages" || libs[0].Kind != "dir" || libs[0].Path != sp312 || !libs[0].ReadOnly {
		t.Errorf("unexpected Python ExternalLibRoot: %+v", libs[0])
	}

	// Actions for uv project
	uvActions := p.Actions(uvMod)
	if len(uvActions) != 2 {
		t.Fatalf("expected 2 Python actions, got %+v", uvActions)
	}
	if uvActions[0].ID != "sync" || uvActions[0].Group != "sync" || !uvActions[0].NeedsLSPReload || !strings.Contains(uvActions[0].Label, "uv sync") {
		t.Errorf("unexpected uv sync action: %+v", uvActions[0])
	}
	if uvActions[1].ID != "pytest" {
		t.Errorf("unexpected second Python action: %+v", uvActions[1])
	}

	// 2. requirements.txt-only project (pip mode)
	reqDir := t.TempDir()
	multiWriteFile(t, filepath.Join(reqDir, "requirements.txt"), `
# Production deps
--index-url https://pypi.org/simple
Flask==3.0.3
requests[security]>=2.31.0 # HTTP client
-e ./local_pkg
`)
	pNoUV := NewPythonProvider()
	pNoUV.UVBin = filepath.Join(t.TempDir(), "nonexistent-uv")
	reqMods, reqOk := pNoUV.Detect(reqDir)
	if !reqOk || len(reqMods) != 1 || reqMods[0].ManifestPath != filepath.Join(reqDir, "requirements.txt") {
		t.Fatalf("Detect requirements.txt = (%+v, %v)", reqMods, reqOk)
	}
	reqGraph, err := pNoUV.LoadGraph(context.Background(), reqMods[0])
	if err != nil {
		t.Fatalf("LoadGraph requirements.txt: %v", err)
	}
	if reqGraph.Env.Tool != "pip" || len(reqGraph.Nodes) != 2 {
		t.Fatalf("unexpected requirements.txt graph: env=%+v nodes=%+v", reqGraph.Env, reqGraph.Nodes)
	}
	pipActions := pNoUV.Actions(reqMods[0])
	if !strings.Contains(pipActions[0].Label, "pip install -r requirements.txt") {
		t.Errorf("expected pip install -r requirements.txt label, got %q", pipActions[0].Label)
	}
	if _, err := pNoUV.CheckUpdates(context.Background(), reqMods[0]); !errors.Is(err, ErrNotSupported) {
		t.Errorf("CheckUpdates without venv err = %v, want ErrNotSupported", err)
	}
}

// ============================================================================
// 5. Polyglot Manager Integration Test
// ============================================================================

func TestManagerDetectAllMultiEcosystems(t *testing.T) {
	ws := t.TempDir()
	multiWriteFile(t, filepath.Join(ws, "rust-svc", "Cargo.toml"), "[package]\nname = \"rust-svc\"\nversion = \"0.1.0\"\n")
	multiWriteFile(t, filepath.Join(ws, "web-ui", "package.json"), `{"name":"web-ui","version":"1.0.0"}`)
	multiWriteFile(t, filepath.Join(ws, "jvm-core", "settings.gradle.kts"), `rootProject.name = "jvm-core"`)
	multiWriteFile(t, filepath.Join(ws, "ml-worker", "pyproject.toml"), "[project]\nname = \"ml-worker\"\nversion = \"0.2.0\"\n")

	mgr := NewManager(
		t.TempDir(),
		NewCargoProvider(),
		NewNodeProvider(),
		NewGradleProvider(),
		NewPythonProvider(),
	)

	detected := mgr.DetectAll(ws)
	if len(detected) != 4 {
		t.Fatalf("DetectAll len = %d, want 4: %+v", len(detected), detected)
	}
	found := make(map[string]string, 4)
	for _, m := range detected {
		found[m.ProviderID] = m.Name
	}
	want := map[string]string{
		"cargo":  "rust-svc",
		"node":   "web-ui",
		"gradle": "jvm-core",
		"python": "ml-worker",
	}
	for pid, name := range want {
		if found[pid] != name {
			t.Errorf("provider %q detected %q, want %q", pid, found[pid], name)
		}
	}
}

func TestMultiProvidersEdgeCases(t *testing.T) {
	// 1. Groovy Gradle settings.gradle + named map dependencies in build.gradle
	groovyDir := t.TempDir()
	multiWriteFile(t, filepath.Join(groovyDir, "settings.gradle"), `
/* block comment */
rootProject.name = 'groovy-demo'
include 'web', ':shared:util'
`)
	multiWriteFile(t, filepath.Join(groovyDir, "web", "build.gradle"), "version '1.0.0'\n")
	multiWriteFile(t, filepath.Join(groovyDir, "shared", "util", "build.gradle"), "version '1.0.0'\n")
	multiWriteFile(t, filepath.Join(groovyDir, "build.gradle"), `
dependencies {
    implementation group: 'org.slf4j', name: 'slf4j-api', version: '2.0.12'
    testImplementation 'junit:junit:4.13.2'
}
`)
	gp := NewGradleProvider()
	gp.GradleBin = filepath.Join(t.TempDir(), "nonexistent-gradle")
	gp.GradleUserHome = t.TempDir()
	gMods, gOk := gp.Detect(groovyDir)
	if !gOk || len(gMods) != 1 || gMods[0].Name != "groovy-demo" || len(gMods[0].Children) != 2 {
		t.Fatalf("Groovy Gradle Detect = (%+v, %v)", gMods, gOk)
	}
	gGraph, err := gp.LoadGraph(context.Background(), gMods[0])
	if err != nil || len(gGraph.Nodes) != 2 {
		t.Fatalf("Groovy Gradle LoadGraph = (%+v, %v)", gGraph, err)
	}

	// 2. Python pyproject.toml without uv uses `pip install -e .`
	pyDir := t.TempDir()
	multiWriteFile(t, filepath.Join(pyDir, "pyproject.toml"), `
[project]
name = "editable-pkg"
version = "0.1.0"
dependencies = ["click>=8.1"]
`)
	pp := NewPythonProvider()
	pp.UVBin = filepath.Join(t.TempDir(), "nonexistent-uv")
	pyMods, pyOk := pp.Detect(pyDir)
	if !pyOk || len(pyMods) != 1 {
		t.Fatalf("Python Detect = (%+v, %v)", pyMods, pyOk)
	}
	pyActions := pp.Actions(pyMods[0])
	if len(pyActions) < 1 || !strings.Contains(pyActions[0].Label, "pip install -e .") {
		t.Errorf("expected pip install -e . action, got %+v", pyActions)
	}

	// 3. Cargo LoadGraph offline retry & Node RunAction script execution (Unix)
	if runtime.GOOS != "windows" {
		cargoDir := t.TempDir()
		regDir := filepath.Join(t.TempDir(), ".cargo", "registry", "src", "index.crates.io-abc", "anyhow-1.0.86")
		multiWriteFile(t, filepath.Join(cargoDir, "Cargo.toml"), "[package]\nname = \"offline-app\"\nversion = \"0.1.0\"\n")

		mockCargo := filepath.Join(t.TempDir(), "mock-cargo")
		multiWriteExecScript(t, mockCargo, `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "cargo 1.81.0 (2dbb1af80 2024-08-20)"
  exit 0
fi
for arg in "$@"; do
  if [ "$arg" = "--offline" ]; then
    cat <<'EOF'
{"packages":[{"name":"offline-app","version":"0.1.0","id":"app","source":null,"manifest_path":"`+filepath.Join(cargoDir, "Cargo.toml")+`"},{"name":"anyhow","version":"1.0.86","id":"anyhow","source":"registry+crates.io","manifest_path":"`+filepath.Join(regDir, "Cargo.toml")+`"}],"workspace_members":["app"],"resolve":{"root":"app","nodes":[{"id":"app","deps":[{"name":"anyhow","pkg":"anyhow","dep_kinds":[{"kind":null}]}]},{"id":"anyhow","deps":[]}]}}
EOF
    exit 0
  fi
done
echo "network disabled" >&2
exit 1
`)
		cp := NewCargoProvider()
		cp.CargoBin = mockCargo
		cMod := ModuleDescriptor{ProviderID: "cargo", Name: "offline-app", RootDir: cargoDir}
		cGraph, err := cp.LoadGraph(context.Background(), cMod)
		if err != nil {
			t.Fatalf("Cargo offline retry LoadGraph: %v", err)
		}
		if cGraph.Env.Version != "1.81.0" || len(cGraph.Nodes) != 1 || cGraph.Nodes[0].Name != "anyhow" || cGraph.Nodes[0].LocalPath != regDir {
			t.Errorf("unexpected Cargo offline graph: env=%+v nodes=%+v", cGraph.Env, cGraph.Nodes)
		}

		// Node RunAction for script:build
		nodeDir := t.TempDir()
		multiWriteFile(t, filepath.Join(nodeDir, "package.json"), `{"name":"web","scripts":{"build":"vite build"}}`)
		mockNpm := filepath.Join(t.TempDir(), "mock-npm")
		multiWriteExecScript(t, mockNpm, "#!/bin/sh\necho \"$@\"\n")
		np := NewNodeProvider()
		np.BinOverrides = map[string]string{"npm": mockNpm}
		var out bytes.Buffer
		nMod := ModuleDescriptor{ProviderID: "node", Name: "web", RootDir: nodeDir}
		if err := np.RunAction(context.Background(), nMod, "script:build", ActionOpts{ExtraArgs: []string{"--mode=prod"}}, &out); err != nil {
			t.Fatalf("Node RunAction script:build: %v", err)
		}
		if got := strings.TrimSpace(out.String()); got != "run build -- --mode=prod" {
			t.Errorf("Node RunAction args = %q, want %q", got, "run build -- --mode=prod")
		}
	}
}
