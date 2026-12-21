package ui

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
)

func TestChatBackgroundActivity(t *testing.T) {
	a := chatTestApp(t)
	s := a.ensureActiveAISession()
	rt := a.ai.mgr.GetRuntime(s.WorkspaceRoot, s.ID)
	rt.Running = true
	defer func() { rt.Running = false }()
	s.Messages = []ai.Message{{ID: "user", Role: "user", Text: "Review changes", Done: true}, {ID: "answer", Role: "assistant", CreatedAt: time.Now().Add(-time.Minute), Text: "Checks are still running."}}
	msg := &s.Messages[1]
	a.ai.width = 310
	tt := ui.NewTester(a.view, 1270, 850)
	tt.Frame()
	if !tt.HasText("正在处理") {
		t.Fatal("a running turn without plan or tools must still have a status")
	}
	msg.BackgroundTasks = []ai.BackgroundTask{
		{ID: "a", Kind: "local_agent", Title: "Check API", Status: "in_progress"},
		{ID: "b", Kind: "local_agent", Title: "Check UI", Status: "in_progress"},
		{ID: "c", Kind: "local_agent", Title: "Check storage", Status: "in_progress"},
		{ID: "d", Kind: "local_bash", Title: "Run tests", Status: "in_progress"},
	}
	tt.Frame()
	if !tt.HasText("后台运行中 · 4 项") || tt.HasText("Ask next") {
		t.Fatalf("missing confirmed background state: %q", tt.Texts())
	}
	s.PlanSteps = []ai.PlanStep{{Title: "Check implementation", Status: "in_progress"}}
	tt.Frame()
	if !tt.HasText("计划 0/1") || !tt.HasText("Check implementation") || !tt.HasText("后台运行中 · 4 项") {
		t.Fatal("the background activity strip must not hide the active plan")
	}
	s.PlanSteps = nil
	other := a.newAIDraftSession()
	tt.Frame()
	if tt.HasText("后台运行中") {
		t.Fatal("activity leaked into another session")
	}
	a.selectAIConversation(s.ID)
	tt.Frame()
	if s.ID == other.ID || !tt.HasText("后台运行中 · 4 项") {
		t.Fatal("switching back lost active jobs")
	}
	chatClick(t, tt, "后台运行中 · 4 项")
	if !tt.HasText("Check storage") || !tt.HasText("Run tests") {
		t.Fatal("cannot inspect background jobs")
	}
	msg.BackgroundTasks[0].Status = "done"
	msg.BackgroundTasks[3].Status = "failed"
	tt.Frame()
	if !tt.HasText("后台运行中 · 2 项") || !tt.HasText("失败") || !tt.HasText("已完成") {
		t.Fatal("missing per-task outcomes")
	}
	for i := 1; i < 3; i++ {
		msg.BackgroundTasks[i].Status = "done"
	}
	tt.Frame()
	if !tt.HasText("等待 Claude 汇总") || tt.HasText("后台运行中 ·") {
		t.Fatal("finished jobs still shown as running")
	}
	if _, ok := tt.Find("停止当前任务"); !ok {
		t.Fatal("cannot stop the continuation")
	}
	msg.BackgroundTasks = nil
	msg.RecoveryReason = "Claude Code 报告子代理中断"
	s.PlanSteps = []ai.PlanStep{{Title: "Check implementation", Status: "in_progress"}}
	tt.Frame()
	if !tt.HasText("主 Agent 正在恢复 · 1/1") || !tt.HasText("计划 0/1") {
		t.Fatal("no visible recovery during a planned turn")
	}
	rt.Running = false
	msg.Done = true
	tt.Frame()
	if tt.HasText("正在恢复") || !tt.HasText("已尝试恢复 1 次") {
		t.Fatal("wrong recovery status after completion")
	}
	if tt.HasText("等待 Claude 汇总") || tt.HasText("后台运行中") || !tt.HasText("本轮已结束") {
		t.Fatal("historical response text must not imply activity")
	}
}
