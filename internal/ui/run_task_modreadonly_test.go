package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gode/internal/config"
	"gode/internal/engine"
)

// writeWorkspace writes rel-path -> content files into a fresh temp workspace.
func writeWorkspace(t *testing.T, files map[string]string) string {
	t.Helper()
	ws := t.TempDir()
	for rel, body := range files {
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

// TestRunTaskAddsModReadonlyAlongsideBuildFlags: in a workspace whose vendor/ is out of
// sync, Run must add -mod=readonly even when the configuration has its own BuildFlags
// (the same rule DebugLaunch uses), but never override an explicit -mod= flag.
func TestRunTaskAddsModReadonlyAlongsideBuildFlags(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":             "module example.com/vendored\n\ngo 1.22\n\nrequire golang.org/x/text v0.3.0\n",
		"main.go":            "package main\n\nfunc main() {}\n",
		"vendor/modules.txt": "# golang.org/x/text v0.4.0\n## explicit\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()
	if !eng.UsesModReadonly() {
		t.Skip("go toolchain did not report inconsistent vendoring for the fixture")
	}
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	defer app.closeAllTerminals()

	app.runTaskInTerminal(config.RunConfig{Name: "dev", Kind: "go-run", Package: ".", BuildFlags: "-tags=dev"})
	if !strings.Contains(app.statusMsg, "go run -tags=dev -mod=readonly .") {
		t.Fatalf("Run with BuildFlags must also pass -mod=readonly, status=%q", app.statusMsg)
	}

	app.runTaskInTerminal(config.RunConfig{Name: "vendored", Kind: "go-run", Package: ".", BuildFlags: "-mod=vendor"})
	if strings.Contains(app.statusMsg, "-mod=readonly") || !strings.Contains(app.statusMsg, "go run -mod=vendor .") {
		t.Fatalf("an explicit -mod= flag must be kept as is, status=%q", app.statusMsg)
	}
}
