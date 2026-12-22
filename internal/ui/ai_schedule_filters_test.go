package ui

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
)

func TestScheduledImportFilterInteractions(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	task := func(source, id, name string) ai.ExternalSchedule {
		return ai.ExternalSchedule{Task: ai.ScheduledTask{Source: source, ExternalID: id, Name: name, Prompt: "Summarize the latest test results."}}
	}
	items := []ai.ExternalSchedule{
		task("claude", "shared", "Claude daily review"),
		task("codex", "shared", "Codex changelog"),
		task("codex", "docs", "Codex documentation"),
	}
	app.importSelectedSchedule(items[1])
	app.ai.popover = "schedule-import"
	app.displayScheduleCandidates(items, nil)
	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 300, 360)
	tt.Frame()
	click := func(label string) {
		t.Helper()
		rect, ok := tt.Find(label)
		if !ok || rect.W <= 0 || rect.X < 0 || rect.X+rect.W > 301 {
			t.Fatalf("filter or action not visible at 300px: %q %v; texts %v", label, rect, tt.Texts())
		}
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
	}
	assertItems := func(expected ...string) {
		t.Helper()
		names := make(map[string]bool, len(expected))
		for _, name := range expected {
			names[name] = true
		}
		for _, item := range items {
			if got := tt.HasText(item.Task.Name); got != names[item.Task.Name] {
				t.Fatalf("visibility mismatch for %q: %v, texts: %v", item.Task.Name, got, tt.Texts())
			}
		}
	}
	assertItems("Claude daily review", "Codex changelog", "Codex documentation")
	tt.Scroll(150, 270, 0, 140)
	tt.Frame()
	if app.scheduleImport.scroll.Y == 0 {
		t.Fatalf("fixture list did not scroll: %+v", app.scheduleImport.scroll)
	}
	click("Codex")
	if app.scheduleImport.scroll.Y != 0 {
		t.Fatal("source filter did not reset scroll")
	}
	click("未导入")
	assertItems("Codex documentation")
	click("Claude Code")
	assertItems("Claude daily review") // two sources can both use "shared" as the task ID
	click("导入任务")
	assertItems()
	if !tt.HasText("没有符合当前筛选条件的任务。") {
		t.Fatal("missing filtered empty state")
	}
	click("已导入")
	assertItems("Claude daily review")
	click("Codex")
	assertItems("Codex changelog")

	// Simulate the GUI's async scan completion without scanning user data.
	services := app.workspaceScheduleStore()
	services.runner = &ai.ScheduledRunner{}
	click("刷新")
	select {
	case <-services.inspect:
	default:
		t.Fatal("refresh did not start a scan")
	}
	if !app.scheduleImport.loading {
		t.Fatal("expected visible pending refresh")
	}
	app.displayScheduleCandidates(items, nil)
	tt.Frame()
	assertItems("Codex changelog")
	if app.scheduleImport.sourceFilter != "codex" || app.scheduleImport.statusFilter != "imported" {
		t.Fatal("refresh reset filters")
	}
	click("未导入")
	click("导入任务")
	assertItems()
	click("清除筛选")
	assertItems("Claude daily review", "Codex changelog", "Codex documentation")
	app.displayScheduleCandidates(nil, nil)
	tt.Frame()
	if !tt.HasText("没有找到可导入的定时任务。") || tt.HasText("没有符合当前筛选条件的任务。") {
		t.Fatal("empty catalog was reported as a filter mismatch")
	}
}
