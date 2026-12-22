package ui

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
)

func TestErrorLogsPanelAndStatusBarBadge(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	initPath := filepath.Join(ws, "init.go")
	if err := os.WriteFile(initPath, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	app.openFileTab(initPath)

	// Record a navigation error and an error toast.
	eng.LogAt("error", "Navigation", "跳转失败", "no package metadata for file init.go", initPath, 2)
	app.notifyToast("格式化失败", "gofmt syntax error on line 2", "error")

	total, unread := eng.ErrorLogCount()
	if total != 2 || unread != 2 {
		t.Fatalf("expected (2, 2) error logs, got (%d, %d)", total, unread)
	}

	tt := ui.NewTester(app.view, 1360, 840)
	tt.Frame()

	// Status bar must surface the clickable error log pill!
	if !tt.HasText("日志 · 2") {
		t.Fatalf("expected status bar error log pill '日志 · 2'")
	}
	if err := tt.Click("日志 · 2"); err != nil {
		t.Fatalf("click status bar logs pill: %v", err)
	}
	tt.Frame()

	if !app.showBottom || app.bottomTab != bottomLogs {
		t.Fatalf("expected bottom Logs panel open, got showBottom=%v bottomTab=%d", app.showBottom, app.bottomTab)
	}
	if !tt.HasText("no package metadata for file init.go") {
		t.Fatalf("expected full navigation error detail visible in Logs panel")
	}
	if !tt.HasText("gofmt syntax error on line 2") {
		t.Fatalf("expected error toast detail visible in Logs panel")
	}

	// Opening the Logs panel clears the unread counter while keeping entries.
	total, unread = eng.ErrorLogCount()
	if total != 2 || unread != 0 {
		t.Fatalf("expected (2, 0) after viewing Logs panel, got (%d, %d)", total, unread)
	}
}
