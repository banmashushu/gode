package ui

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
)

func TestScheduleSettingsNarrowFormPersistsWithoutChangingChat(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	extra, _, err := eng.AddWorkspaceRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	original := app.currentAISessionSnapshot()
	originalInput := "unfinished chat draft"
	app.ai.input = originalInput
	app.ai.mgr.UpdateSession(original.ID, func(s *ai.Session) {
		s.Mode, s.Approval = ai.ModeAgent, ai.ApprovalBypass
	})
	next := time.Now().Add(24 * time.Hour).Truncate(time.Minute)
	draft := ai.ScheduledTask{Name: "Review", Prompt: "Review my changes", Frequency: ai.ScheduleWeekly, FirstAt: next}
	app.editSchedule(draft)
	if got := app.ai.schedules.form; got.Permission != ai.ScheduleAutomatic || got.Approval != ai.ApprovalAuto || got.Name != draft.Name || got.Prompt != draft.Prompt || got.Frequency != ai.ScheduleWeekly || app.ai.schedules.firstAt != next.Format(scheduleTimeLayout) {
		t.Fatalf("wrong draft defaults: %+v", got)
	}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Gap(3).Children(func() { app.aiScheduleForm(c, app.activePalette(c)) })
	}, 300, 1180)
	tt.Frame()
	click := func(text string) {
		t.Helper()
		r, ok := tt.Find(text)
		if !ok || r.W <= 0 || r.X < 0 || r.X+r.W > 301 {
			t.Fatalf("%q clipped or unavailable at width 300: %v %v", text, r, tt.Texts())
		}
		if err := tt.Click(text); err != nil {
			t.Fatalf("click %q: %v (%v)", text, err, tt.Texts())
		}
		tt.Frame()
	}
	if !tt.HasText("执行权限") || !tt.HasText("只读") || !tt.HasText("需审批") || !tt.HasText("自动执行") || tt.HasText("跳过确认") || tt.HasText("选择后端") {
		t.Fatalf("permissions should be visible with model settings closed: %v", tt.Texts())
	}
	click("需审批")
	if !tt.HasText(app.schedulePermissionNote(&app.ai.schedules.form)) {
		t.Fatal("the selected task permission was not explained")
	}
	click("问答")
	if got := app.ai.schedules.form; !tt.HasText("只读") || got.Permission != ai.ScheduleReadOnly || got.Approval != ai.ApprovalReadOnly || app.ai.schedules.settingsOpen {
		t.Fatal("Ask should display a fixed read-only permission without opening model settings")
	}
	// Even pointer input on the disabled options cannot override Ask/Plan.
	r, _ := tt.Find("自动执行")
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	tt.Frame()
	if app.ai.schedules.form.Permission != ai.ScheduleReadOnly {
		t.Fatal("Ask enabled automatic execution")
	}
	click("规划")
	if !tt.HasText("只读") || app.ai.schedules.form.Permission != ai.ScheduleReadOnly {
		t.Fatal("Plan should display a fixed read-only permission")
	}
	click("执行")
	click("后端与模型")
	click("选择后端")
	click("OpenAI 兼容")
	click("选择模型")
	click("gpt-5-mini")
	click("high")
	click("快速模式")
	if got := app.ai.schedules.form; got.BackendID != "openai" || got.Model != "gpt-5-mini" || got.Effort != "high" || got.ServiceTier != "priority" {
		t.Fatalf("selected model settings missing: %+v", got)
	}
	click("自动执行")
	click("规划")
	click("执行")
	if got := app.ai.schedules.form.Permission; got != ai.ScheduleReadOnly {
		t.Fatalf("switching out of Plan escalated approvals: %q", got)
	}
	click("选择后端")
	click("Ollama 本地模型")
	if got := app.ai.schedules.form; got.Model != "" || got.Effort != "" || got.ServiceTier != "" || got.Approval != ai.ApprovalReadOnly {
		t.Fatalf("incompatible settings carried over: %+v", got)
	}
	click("自定义模型 ID")
	tt.Type("my-local-model:v2")
	tt.Frame()
	if tt.HasText("快速模式") || tt.HasText("推理强度") {
		t.Fatal("unsupported parameters offered for a custom Ollama model")
	}
	click("选择模型")
	click("默认模型")
	if app.ai.schedules.form.Model != "" {
		t.Fatal("default model retained a custom override")
	}
	click("自定义模型 ID")
	tt.Type("my-local-model:v2")
	tt.Frame()
	click("独立 Git 工作树")
	click("项目目录")
	click(extra.Name)
	click("保存任务")
	tasks, _, err := app.readAISchedules()
	if err != nil || len(tasks) != 1 || tasks[0].BackendID != "ollama" || tasks[0].Model != "my-local-model:v2" || tasks[0].ExecutionTarget != ai.ScheduleWorktree || tasks[0].ScopeRoot != extra.Name || tasks[0].Approval != ai.ApprovalReadOnly || tasks[0].Permission != ai.ScheduleReadOnly {
		t.Fatalf("saved settings: %+v, %v; form error %s", tasks, err, app.ai.schedules.message)
	}
	app.editSchedule(tasks[0])
	if got := app.ai.schedules.form; got.Model != tasks[0].Model || got.ExecutionTarget != ai.ScheduleWorktree {
		t.Fatalf("reopened settings: %+v", got)
	}
	tt.Frame()
	if !tt.HasText("执行权限") || !tt.HasText("需审批") || app.ai.schedules.form.Permission != ai.ScheduleReadOnly || tt.HasText("选择模型") {
		t.Fatal("editing an existing task hid the permission controls")
	}
	current := app.currentAISessionSnapshot()
	if current.ID != original.ID || current.BackendID != original.BackendID || current.Approval != ai.ApprovalBypass || app.ai.input != originalInput || app.cfg.AI.DefaultBackend != original.BackendID {
		t.Fatalf("schedule editor mutated chat or global defaults: %+v", current)
	}
}

func TestScheduleSettingsValidationAndUnavailableBackend(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	task := ai.ScheduledTask{BackendID: "missing", Enabled: true, Mode: ai.ModeAsk, Approval: ai.ApprovalReadOnly}
	if err := app.validateScheduleSettings(task); err == nil {
		t.Fatal("active task accepted an unavailable backend")
	}
	task.Enabled = false
	if err := app.validateScheduleSettings(task); err != nil {
		t.Fatalf("cannot save a paused task: %v", err)
	}
	task.Approval = ai.ApprovalBypass
	if err := app.validateScheduleSettings(task); err == nil {
		t.Fatal("read-only execution accepted bypass approval")
	}
	task.Approval = ai.ApprovalReview
	task.ExecutionTarget = "elsewhere"
	if err := app.validateScheduleSettings(task); err == nil {
		t.Fatal("unknown execution target accepted")
	}
	app.ai.mgr.UpdateSession(app.ai.activeID, func(s *ai.Session) {
		s.Mode, s.Approval = ai.ModeAgent, ai.ApprovalBypass
	})
	proposal := ai.ScheduledTask{BackendID: "openai", Prompt: "Answer questions", Mode: ai.ModeAsk, Approval: ai.ApprovalReadOnly, ExecutionTarget: ai.ScheduleWorktree}
	app.editSchedule(proposal)
	if got := app.ai.schedules.form; got.Mode != ai.ModeAsk || got.Approval != ai.ApprovalReadOnly || got.BackendID != "openai" || got.ExecutionTarget != ai.ScheduleWorktree {
		t.Fatalf("chat proposal was overridden by foreground session: %+v", got)
	}
}

func TestSchedulePermissionsLegacyEditAndThreeTierRoundTrip(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	store := app.workspaceScheduleStore().store
	old, err := store.SaveTask(ai.ScheduledTask{
		Name: "Check tests", Prompt: "Read test logs", BackendID: "openai", Mode: ai.ModeAgent,
		Approval: ai.ApprovalReadOnly, Frequency: ai.ScheduleDaily, FirstAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	app.editSchedule(old)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Gap(4).Children(func() { app.aiScheduleForm(c, app.activePalette(c)) })
	}, 300, 850)
	tt.Frame()
	if !tt.HasText("仅允许读取项目信息。") || schedulePermissionLabel(old) != "只读" {
		t.Fatalf("old policy should show its migrated read-only behavior: %v", tt.Texts())
	}
	_, bypassChoice := tt.Find("跳过确认")
	_, dontAskChoice := tt.Find("不询问")
	if bypassChoice || dontAskChoice {
		t.Fatal("legacy policies should not appear as new choices")
	}
	saveAndReopen := func() ai.ScheduledTask {
		t.Helper()
		app.saveScheduleForm(time.Now())
		tasks, _, err := store.Snapshot()
		if err != nil || len(tasks) != 1 || app.ai.schedules.message != "" {
			t.Fatalf("save task: %+v %v %s", tasks, err, app.ai.schedules.message)
		}
		app.editSchedule(tasks[0])
		tt.Frame()
		return tasks[0]
	}
	if got := saveAndReopen(); got.Permission != ai.ScheduleReadOnly || got.Approval != ai.ApprovalReadOnly {
		t.Fatalf("legacy task did not keep the migrated read-only permission: %+v", got)
	}
	for _, tc := range []struct {
		label      string
		permission ai.SchedulePermission
		approval   ai.ApprovalPolicy
	}{
		{"需审批", ai.ScheduleRequireApproval, ai.ApprovalReview},
		{"自动执行", ai.ScheduleAutomatic, ai.ApprovalAuto},
		{"只读", ai.ScheduleReadOnly, ai.ApprovalReadOnly},
	} {
		if err := tt.Click(tc.label); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
		if got := saveAndReopen(); got.Permission != tc.permission || got.Approval != tc.approval || schedulePermissionLabel(got) != tc.label || app.ai.schedules.settingsOpen {
			t.Fatalf("wrong reopened permission: %+v", got)
		}
	}
}
