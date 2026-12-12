package deps

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNodeResolveInstalledPkgDirTraversalProtection(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "app")
	secretDir := filepath.Join(base, "secret")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	multiWriteFile(t, filepath.Join(secretDir, "package.json"), `{"name":"secret","version":"9.9.9"}`)

	wsSecretDir := filepath.Join(ws, "secret")
	multiWriteFile(t, filepath.Join(wsSecretDir, "package.json"), `{"name":"ws-secret","version":"8.8.8"}`)

	reactDir := filepath.Join(ws, "node_modules", "react")
	multiWriteFile(t, filepath.Join(reactDir, "package.json"), `{"name":"react","version":"18.3.1"}`)

	typesNodeDir := filepath.Join(ws, "node_modules", "@types", "node")
	multiWriteFile(t, filepath.Join(typesNodeDir, "package.json"), `{"name":"@types/node","version":"22.5.0"}`)

	// Valid unscoped and scoped packages resolve strictly inside node_modules.
	if got := nodeResolveInstalledPkgDir(ws, "react"); got != reactDir {
		t.Errorf("nodeResolveInstalledPkgDir(react) = %q, want %q", got, reactDir)
	}
	if got := nodeResolveInstalledPkgDir(ws, "@types/node"); got != typesNodeDir {
		t.Errorf("nodeResolveInstalledPkgDir(@types/node) = %q, want %q", got, typesNodeDir)
	}

	// Traversal and malformed package names must all be rejected.
	payloads := []string{
		"",
		".",
		"..",
		"../secret",
		"../../secret",
		"../../etc/passwd",
		"@types/../../secret",
		"@types/..",
		"@types/.",
		"@/node",
		"/etc/passwd",
		secretDir,
		`..\secret`,
		`..\..\etc\passwd`,
		"foo/bar",
		"@a/b/c",
		"C:\\Windows",
		"react\x00evil",
		"react\n",
	}
	for _, payload := range payloads {
		if got := nodeResolveInstalledPkgDir(ws, payload); got != "" {
			t.Errorf("nodeResolveInstalledPkgDir(%q) = %q, want empty string", payload, got)
		}
	}

	// End-to-end LoadGraph ignores traversal entries when resolving LocalPath.
	multiWriteFile(t, filepath.Join(ws, "package.json"), `{
		"name": "demo",
		"dependencies": {
			"react": "^18.0.0",
			"../secret": "1.0.0",
			"../../secret": "1.0.0"
		}
	}`)
	p := NewNodeProvider()
	graph, err := p.LoadGraph(context.Background(), ModuleDescriptor{ProviderID: "node", RootDir: ws})
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	for _, n := range graph.Nodes {
		if strings.Contains(n.ID, "..") && n.LocalPath != "" {
			t.Errorf("traversal dependency %q unexpectedly resolved LocalPath=%q", n.ID, n.LocalPath)
		}
	}
}

func TestNodeProviderEnvOverrides(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock binary test")
	}

	ws := t.TempDir()
	multiWriteFile(t, filepath.Join(ws, "package.json"), `{"name":"env-app","scripts":{"check":"echo ok"}}`)

	mockNpm := filepath.Join(t.TempDir(), "mock-npm")
	multiWriteExecScript(t, mockNpm, `#!/bin/sh
if [ "$1" = "outdated" ]; then
  if [ "$NPM_CONFIG_REGISTRY" = "https://registry.internal.example" ]; then
    printf '{"lodash":{"current":"4.17.20","latest":"4.17.21"}}'
    exit 1
  fi
  echo "missing registry override" >&2
  exit 2
fi
echo "NPM_CONFIG_REGISTRY=$NPM_CONFIG_REGISTRY"
echo "EXTRA_TOKEN=$EXTRA_TOKEN"
`)

	p := NewNodeProvider()
	p.BinOverrides = map[string]string{"npm": mockNpm}
	p.EnvOverrides = func() map[string]string {
		return map[string]string{
			"NPM_CONFIG_REGISTRY": "https://registry.internal.example",
			"EXTRA_TOKEN":         "from-provider",
		}
	}

	mod := ModuleDescriptor{ProviderID: "node", Name: "env-app", RootDir: ws}
	ctx := context.Background()

	// CheckUpdates inherits EnvOverrides.
	outdated, err := p.CheckUpdates(ctx, mod)
	if err != nil || len(outdated) != 1 || outdated[0].ID != "lodash" {
		t.Fatalf("CheckUpdates with EnvOverrides = (%+v, %v)", outdated, err)
	}

	// RunAction merges EnvOverrides and lets ActionOpts.Env take precedence.
	var out bytes.Buffer
	if err := p.RunAction(ctx, mod, "install", ActionOpts{
		Env: map[string]string{"EXTRA_TOKEN": "from-action"},
	}, &out); err != nil {
		t.Fatalf("RunAction(install): %v", err)
	}
	text := out.String()
	if !strings.Contains(text, "NPM_CONFIG_REGISTRY=https://registry.internal.example") {
		t.Errorf("missing provider EnvOverrides in RunAction output:\n%s", text)
	}
	if !strings.Contains(text, "EXTRA_TOKEN=from-action") {
		t.Errorf("expected ActionOpts.Env to override EnvOverrides:\n%s", text)
	}
}
