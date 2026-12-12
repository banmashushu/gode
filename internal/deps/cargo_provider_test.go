package deps

import (
	"bytes"
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCargoProviderEnvOverrides(t *testing.T) {
	customHome := filepath.Join(t.TempDir(), "custom-cargo-home")
	p := NewCargoProvider()
	p.EnvOverrides = func() map[string]string {
		return map[string]string{
			"CARGO_HOME": customHome,
			"RUSTFLAGS":  "-C opt-level=2",
		}
	}

	if got := p.cargoHomeDir(); got != filepath.Clean(customHome) {
		t.Errorf("cargoHomeDir() = %q, want %q", got, filepath.Clean(customHome))
	}

	if runtime.GOOS == "windows" {
		return
	}

	ws := t.TempDir()
	multiWriteFile(t, filepath.Join(ws, "Cargo.toml"), "[package]\nname = \"env-crate\"\nversion = \"0.1.0\"\n")

	mockCargo := filepath.Join(t.TempDir(), "mock-cargo")
	multiWriteExecScript(t, mockCargo, `#!/bin/sh
if [ "$1" = "metadata" ]; then
  if [ "$CARGO_HOME" = "`+customHome+`" ] && [ "$RUSTFLAGS" = "-C opt-level=2" ]; then
    echo '{"packages":[{"name":"env-crate","version":"0.1.0","id":"app","source":null,"manifest_path":"`+filepath.Join(ws, "Cargo.toml")+`"}],"workspace_members":["app"],"resolve":{"root":"app","nodes":[{"id":"app","deps":[]}]}}'
    exit 0
  fi
  echo "missing env overrides" >&2
  exit 1
fi
if [ "$1" = "--version" ]; then
  echo "cargo 1.82.0"
  exit 0
fi
echo "CARGO_HOME=$CARGO_HOME"
echo "RUSTFLAGS=$RUSTFLAGS"
`)
	p.CargoBin = mockCargo

	mod := ModuleDescriptor{ProviderID: "cargo", Name: "env-crate", RootDir: ws}
	ctx := context.Background()

	// LoadGraph forwards EnvOverrides to `cargo metadata`.
	graph, err := p.LoadGraph(ctx, mod)
	if err != nil {
		t.Fatalf("LoadGraph with EnvOverrides: %v", err)
	}
	if graph.Env.Home != filepath.Clean(customHome) || graph.Env.Version != "1.82.0" {
		t.Errorf("unexpected Cargo ToolchainEnv: %+v", graph.Env)
	}

	// RunAction merges EnvOverrides and lets ActionOpts.Env override colliding keys.
	var out bytes.Buffer
	if err := p.RunAction(ctx, mod, "check", ActionOpts{
		Env: map[string]string{"RUSTFLAGS": "-C opt-level=3"},
	}, &out); err != nil {
		t.Fatalf("RunAction(check): %v", err)
	}
	text := out.String()
	if !strings.Contains(text, "CARGO_HOME="+customHome) {
		t.Errorf("missing CARGO_HOME in RunAction output:\n%s", text)
	}
	if !strings.Contains(text, "RUSTFLAGS=-C opt-level=3") {
		t.Errorf("expected ActionOpts.Env to override EnvOverrides:\n%s", text)
	}
}
