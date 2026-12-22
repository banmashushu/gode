package ui

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
)

func TestAIScheduleSidebarCreatePauseAndHistory(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.ai.show = true
	app.ai.input = "Review the latest tests"
	originalID := app.ai.activeID
	tt := ui.NewTester(app.view, 1280, 840)
	tt.Frame()
	click := func(text string) {
		t.Helper()
		if err := tt.Click(text); err != nil {
			t.Fatalf("click %s: %v; visible %v", text, err, tt.Texts())
		}
		tt.Frame()
	}
	click("定时任务")
	click("新建任务")
	if got := app.ai.schedules.form; got.Prompt != app.ai.input || got.BackendID == "" || !got.Enabled {
		t.Fatalf("incorrect task draft: %+v", got)
	}
	click("每日")
	app.ai.schedules.firstAt = "2000-01-01 09:00"
	click("保存任务")
	if !tt.HasText("请选择未来的首次执行时间。") {
		t.Fatal("an invalid first run needs a visible validation error")
	}
	app.ai.schedules.firstAt = time.Now().AddDate(0, 0, 1).Format(scheduleTimeLayout)
	click("保存任务")
	click("暂停")
	if len(app.ai.schedules.tasks) != 1 || app.ai.schedules.tasks[0].Enabled {
		t.Fatalf("task was not paused: %+v", app.ai.schedules.tasks)
	}
	click("恢复")
	click("历史")
	if !tt.HasText("暂无执行记录。") {
		t.Fatal("expected the selected task's empty history")
	}
	click("返回")
	click("删除")
	click("确认删除任务")
	click("返回对话")
	if app.ai.popover != "" || app.ai.input != "Review the latest tests" || app.ai.activeID != originalID {
		t.Fatal("task operations must preserve the current conversation and composer")
	}
}

func TestAIScheduleRunIndicatorAndTranscript(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.ai.show = true
	originalID := app.ai.activeID
	app.ai.input = "draft for the original chat"
	sess := ai.NewDraftSession(eng.RootDir(), "test", ai.BackendOpenAICompat, "", ai.ModeAsk, ai.ApprovalReview)
	sess.Messages = []ai.Message{{ID: "u", Role: "user", Text: "Scheduled review", Done: true}}
	app.ai.mgr.PutSession(sess)
	run := ai.ScheduledRun{ID: "r", TaskName: "Nightly check", Status: ai.RunRunning, SessionID: sess.ID}
	app.ai.schedules = aiScheduleView{runs: []ai.ScheduledRun{run}, running: []ai.ScheduledRun{run}}
	tt := ui.NewTester(app.view, 1280, 840)
	tt.Frame()
	if err := tt.Click("1 个定时任务运行中 · Nightly check"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("查看执行对话"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("Scheduled review") || app.ai.schedules.page != "transcript" {
		t.Fatalf("expected full scheduled conversation; available %v", tt.Texts())
	}
	if app.ai.input != "draft for the original chat" || app.ai.activeID != originalID {
		t.Error("reading a transcript changed the foreground chat")
	}
	app.showSchedulePage("history")
	app.viewScheduleRun(ai.ScheduledRun{ID: "deleted", SessionID: "deleted-session"})
	if app.ai.schedules.message == "" {
		t.Error("opening a missing conversation should show why it cannot be opened")
	}
}

func TestAIScheduleImportedSourceSummaryAndExplicitAdoption(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.ai.show = true
	app.ai.popover = "schedules"
	task := ai.ScheduledTask{ID: "import", Name: "Review", Prompt: "Check docs", Source: "codex", SourceSchedule: "RRULE:FREQ=MONTHLY"}
	run := ai.ScheduledRun{ID: "external-run", TaskID: task.ID, TaskName: task.Name, Source: task.Source, Summary: "Three docs changed", Status: ai.RunUnknown}
	app.ai.schedules = aiScheduleView{tasks: []ai.ScheduledTask{task}, runs: []ai.ScheduledRun{run}}
	tt := ui.NewTester(app.view, 1280, 800)
	tt.Frame()
	if tt.HasText("恢复") || !tt.HasText("任务来源 · Codex") || !tt.HasText("RRULE:FREQ=MONTHLY") {
		t.Fatalf("source-only schedules must display their original rule and stay inactive: %v", tt.Texts())
	}
	if err := tt.Click("历史"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("未知") || !tt.HasText("Three docs changed") {
		t.Fatalf("expected imported summary and source status: %v", tt.Texts())
	}
	app.editSchedule(task)
	if app.ai.schedules.form.Enabled || app.ai.schedules.form.Frequency == "" || app.ai.schedules.form.BackendID == "" {
		t.Fatalf("expected an inactive local draft with runnable settings: %+v", app.ai.schedules.form)
	}
}

func TestAIScheduleImportPreviewShowsSourceAndActiveRuns(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.ai.show = true
	app.ai.popover = "schedule-import"
	task := ai.ScheduledTask{Source: "codex", ExternalID: "nightly", SourceWorkspace: "/work/another", Name: "Nightly", SourceSchedule: "RRULE:FREQ=DAILY"}
	app.scheduleImport.items = []ai.ExternalSchedule{{Task: task, Runs: []ai.ScheduledRun{{Status: ai.RunRunning}}}}
	app.ai.schedules = aiScheduleView{tasks: []ai.ScheduledTask{task}}
	tt := ui.NewTester(app.view, 1280, 800)
	tt.Frame()
	for _, expect := range []string{"任务来源 · Codex", "/work/another", "RRULE:FREQ=DAILY", "1 条执行记录 · 1 个运行中", "更新历史"} {
		if !tt.HasText(expect) {
			t.Errorf("missing %q; available %v", expect, tt.Texts())
		}
	}
	if err := tt.Click("返回"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if app.ai.popover != "schedules" {
		t.Error("back should return to the workspace's scheduled tasks")
	}
}

func TestAIScheduleSourceRuleInNarrowSidebar(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.ai.show = true
	app.ai.width = aiSidebarMinW
	store := app.workspaceScheduleStore().store
	task := ai.ScheduledTask{Source: ai.ExternalSourceClaude, ExternalID: "daily", Name: "Review", Prompt: "Review tests", SourceSchedule: "0 9 * * *", BackendID: "claude_cli", Mode: ai.ModeAgent, Approval: ai.ApprovalReview}
	if err := store.UpsertExternal(task, nil); err != nil {
		t.Fatal(err)
	}
	// The isolated panel shares the same width constraints as the docked sidebar.
	const w = 300
	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, w, 780)
	tt.Frame()
	click := func(label string) {
		t.Helper()
		box, ok := tt.Find(label)
		if !ok || box.W <= 0 || box.X < 0 || box.X+box.W > w+1 {
			t.Fatalf("action %q outside narrow sidebar: %v, visible %v", label, box, tt.Texts())
		}
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
	}
	click("定时任务")
	click("在 Gode 启用")
	if got := app.ai.schedules.tasks[0]; !got.Enabled || got.Frequency != ai.ScheduleSource || got.NextAt.IsZero() {
		t.Fatalf("expected source cron to be scheduled locally: %+v", got)
	}
	click("编辑")
	if tt.HasText("首次执行 · 本地时间") {
		t.Fatal("source scheduling must preserve its own time anchor")
	}
	click("每周")
	if !tt.HasText("首次执行 · 本地时间") {
		t.Fatal("choosing a custom recurrence should reveal its first run field")
	}
	click("原计划")
	app.ai.schedules.firstAt = "unused"
	click("保存任务")
	if app.ai.schedules.page != "" || !app.ai.schedules.tasks[0].Enabled {
		t.Fatalf("source rule update failed: %q", app.ai.schedules.message)
	}
}

func TestAIScheduleRejectedForegroundSendKeepsDraft(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	// A synchronously rejected send takes the same UI path as a writable
	// scheduled turn that currently owns the workspace checkpoint.
	app.ai.mgr = ai.NewManager(eng, ai.NewSessionStore(t.TempDir()), nil)
	app.ai.activeID = ""
	app.ensureActiveAISession()
	for _, draft := range []string{"  current draft  ", "/explain this file"} {
		app.ai.input, app.ai.lastObservedInput = draft, draft
		app.ai.attachments = []ai.ContextAttachment{{Kind: "file", Label: "main.go"}}
		app.ai.forkNext = true
		app.submitAIComposer()
		if app.ai.input != draft || app.ai.lastObservedInput != draft || !app.ai.forkNext || len(app.ai.attachments) == 0 {
			t.Fatalf("send rejection discarded draft state: text=%q attachments=%v fork=%v", app.ai.input, app.ai.attachments, app.ai.forkNext)
		}
	}
}
