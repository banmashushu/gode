package ui

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/engine"
)

// TestRunPickerNewAlwaysCreatesConfiguration: the run picker's "+ New" must append a
// fresh configuration with a unique name, even when an existing debug configuration
// targets the same default package or already uses the would-be "Go Build #n" name.
func TestRunPickerNewAlwaysCreatesConfiguration(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":          "module example.com/newcfg\n\ngo 1.22\n",
		"cmd/web/main.go": "package main\n\nfunc main() {}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	defer app.closeAllTerminals()
	app.runConfigs.Configs = []config.RunConfig{
		{Name: "web", Mode: "debug", Package: "./cmd/web"},
		{Name: "Go Build #3", Kind: "go-run", Mode: "debug", Package: "./cmd/web"},
	}
	app.runConfigs.Active = "web"
	app.showBottom = true
	app.bottomTab = bottomTerminal

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	if err := tt.Click("选择运行配置"); err != nil {
		t.Fatalf("Click run picker: %v", err)
	}
	tt.Frame()
	if err := tt.ChooseMenuItem("+ 新建运行/调试配置…"); err != nil {
		t.Fatalf("ChooseMenuItem new configuration (menu=%v): %v", tt.Menu(), err)
	}
	tt.Frame()

	if n := len(app.runConfigs.Configs); n != 3 {
		t.Fatalf("New must append a configuration, have %d: %+v", n, app.runConfigs.Configs)
	}
	created := app.runConfigs.Configs[2]
	seen := map[string]bool{}
	for _, rc := range app.runConfigs.Configs {
		if seen[rc.Name] {
			t.Fatalf("New created a duplicate name %q", rc.Name)
		}
		seen[rc.Name] = true
	}
	if !app.runConfigOpen || app.runConfigSelIdx != 2 || app.runConfigs.Active != created.Name {
		t.Fatalf("dialog must open on the new configuration, open=%v sel=%d active=%q new=%q",
			app.runConfigOpen, app.runConfigSelIdx, app.runConfigs.Active, created.Name)
	}

	// The dialog's own "+ 新建配置" button must not clash with existing names either.
	if err := tt.Click("+ 新建配置"); err != nil {
		t.Fatalf("Click + 新建配置: %v", err)
	}
	tt.Frame()
	if n := len(app.runConfigs.Configs); n != 4 || seen[app.runConfigs.Configs[3].Name] {
		t.Fatalf("dialog New must append a uniquely named configuration, got %+v", app.runConfigs.Configs)
	}

	// Gutter ▶ "Modify Run Configuration…" still reuses the matching configuration.
	app.runConfigOpen = false
	app.openRunConfigModal(&config.RunConfig{Name: "go run ./cmd/web", Mode: "debug", Package: "./cmd/web"})
	if len(app.runConfigs.Configs) != 4 || app.runConfigs.Configs[app.runConfigSelIdx].Name != "web" {
		t.Fatalf("gutter entry point should reuse the existing \"web\" config, sel=%d configs=%+v",
			app.runConfigSelIdx, app.runConfigs.Configs)
	}
}
