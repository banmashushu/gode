package ui

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
)

func TestAgentProgressCard(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	s.Messages = []ai.Message{
		{Role: "user", Text: "排查缓存", Done: true},
		{ID: "first", Role: "assistant", Done: true, PlanSteps: []ai.PlanStep{{Title: "梳理调用链", Status: "done"}}},
		{Role: "user", Text: "修复缓存", Done: true},
		{ID: "second", Role: "assistant", PlanSteps: []ai.PlanStep{{Title: "读取缓存逻辑", Status: "done"}, {Title: "定位失效原因", Status: "in_progress"}, {Title: "验证修复", Status: "pending"}}, Subagents: []ai.SubagentRun{
			{ID: "a", Title: "排查缓存写入", Status: "done", Result: "已确认写入点"},
			{ID: "b", Title: "核对并发测试", Status: "in_progress", Detail: "Grep"},
		}},
	}
	rt := app.ai.mgr.GetRuntime(s.WorkspaceRoot, s.ID)
	rt.Running = true
	app.ai.width = 300
	tt := ui.NewTester(app.view, 1360, 920)
	tt.Frame()
	tt.Advance(200 * time.Millisecond)
	tt.Frame()
	for _, txt := range []string{"计划 1/1", "梳理调用链", "计划 1/3", "读取缓存逻辑", "定位失效原因", "验证修复", "排查缓存写入", "核对并发测试"} {
		if !tt.HasText(txt) {
			t.Fatalf("missing %s in %v", txt, tt.Texts())
		}
	}
	if tt.HasText("已确认写入点") || slices.Contains(tt.Texts(), "停止") {
		t.Fatal("results should collapse and stop should only be an icon")
	}
	chatClick(t, tt, "排查缓存写入")
	if !tt.HasText("已确认写入点") {
		t.Fatal("missing child result")
	}
	chatClick(t, tt, "计划 1/3")
	if tt.HasText("验证修复") || !tt.HasText("定位失效原因") || !tt.HasText("梳理调用链") {
		t.Fatal("collapsing the active plan should keep its current step and not collapse earlier turns")
	}
	chatClick(t, tt, "计划 1/1")
	if tt.HasText("梳理调用链") || tt.HasText("验证修复") {
		t.Fatal("collapsing the first plan should hide its step without affecting the second turn")
	}
	chatClick(t, tt, "计划 1/1")
	if tt.HasText("验证修复") || !tt.HasText("梳理调用链") {
		t.Fatal("expansion leaked between turns")
	}
	if _, ok := tt.Find("停止当前任务"); !ok {
		t.Fatal("missing accessible stop")
	}
	rt.Running = false
}

func TestAgentProgressCardClaudeDesktopStyle(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	const intro = "先读这条 Slack 消息里的列表，再用手头的写入日志和明细逐条核对。"
	s.Messages = []ai.Message{
		{ID: "u1", Role: "user", Text: "看一下这条消息里面的列表，帮忙核对一下是否需要改", Done: true},
		{
			ID:        "a1",
			Role:      "assistant",
			PlanIntro: intro,
			PlanSteps: []ai.PlanStep{
				{Title: "读取 Slack 消息中的列表", Status: "in_progress"},
				{Title: "对照写入日志和班次明细逐条核对", Status: "pending"},
				{Title: "整理每条是否需要改的结论", Status: "pending"},
			},
			Blocks: []ai.ContentBlock{
				{Type: "tool", Tool: &ai.ToolCallBlock{ID: "t1", Name: "mcp__gode__update_plan", DisplayVerb: "更新任务计划", InputJSON: `{"intro":"` + intro + `"}`}},
				{Type: "text", Text: "正在读取 Slack 消息和日志明细。"},
			},
		},
	}
	rt := app.ai.mgr.GetRuntime(s.WorkspaceRoot, s.ID)
	rt.Running = true
	app.ai.width = 360
	tt := ui.NewTester(app.view, 1360, 920)
	tt.Frame()
	tt.Advance(200 * time.Millisecond)
	tt.Frame()

	for _, txt := range []string{intro, "读取 Slack 消息中的列表", "对照写入日志和班次明细逐条核对", "整理每条是否需要改的结论"} {
		if !tt.HasText(txt) {
			t.Fatalf("missing %q while streaming; texts=%v", txt, tt.Texts())
		}
	}
	if tt.HasText("mcp__gode__update_plan") || tt.HasText("更新任务计划") {
		t.Fatalf("raw update_plan tool row should be hidden when checklist card is shown; texts=%v", tt.Texts())
	}
	introRect, ok1 := tt.Find(intro)
	proseRect, ok2 := tt.Find("正在读取 Slack 消息和日志明细。")
	if !ok1 || !ok2 || introRect.Y <= proseRect.Y {
		t.Fatalf("expected checklist card pinned at bottom below prose while streaming: intro=%+v(%v) prose=%+v(%v)", introRect, ok1, proseRect, ok2)
	}

	// Mark turn done: card stays pinned at the bottom and remains expanded by default.
	rt.Running = false
	s.Messages[1].Done = true
	s.Messages[1].PlanSteps[0].Status = "done"
	s.Messages[1].PlanSteps[1].Status = "done"
	s.Messages[1].PlanSteps[2].Status = "done"
	tt.Frame()

	for _, txt := range []string{intro, "读取 Slack 消息中的列表", "整理每条是否需要改的结论"} {
		if !tt.HasText(txt) {
			t.Fatalf("completed card should remain expanded by default; missing %q in %v", txt, tt.Texts())
		}
	}
	doneIntroRect, ok3 := tt.Find(intro)
	doneProseRect, ok4 := tt.Find("正在读取 Slack 消息和日志明细。")
	if !ok3 || !ok4 || doneIntroRect.Y <= doneProseRect.Y {
		t.Fatalf("expected completed latest checklist card pinned at bottom below prose: intro=%+v(%v) prose=%+v(%v)", doneIntroRect, ok3, doneProseRect, ok4)
	}
	// Manual click collapses cleanly, second click re-expands with intro restored.
	chatClick(t, tt, "计划 3/3")
	if tt.HasText("整理每条是否需要改的结论") || !tt.HasText("计划 3/3") {
		t.Fatalf("expected manual collapse to hide steps and show compact summary; texts=%v", tt.Texts())
	}
	chatClick(t, tt, "计划 3/3")
	if !tt.HasText(intro) || !tt.HasText("整理每条是否需要改的结论") {
		t.Fatalf("expected manual re-expand to restore intro and steps; texts=%v", tt.Texts())
	}
}

type delegatedUIBackend struct {
	scriptedCapBackend
	started chan ai.TurnRequest
}

func (b *delegatedUIBackend) RunTurn(ctx context.Context, r ai.TurnRequest, emit func(ai.Event)) error {
	emit(ai.Event{Kind: ai.EventPlanUpdate, PlanSteps: []ai.PlanStep{{Title: "检查加载路径", Status: "in_progress"}}})
	emit(ai.Event{Kind: ai.EventSubagentUpdate, Subagent: &ai.SubagentRun{ID: "child", Title: "检查并发读取", Status: "in_progress", Kind: "Explore"}})
	b.started <- r
	<-ctx.Done()
	return ctx.Err()
}

func TestAgentDelegateAndStop(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	b := &delegatedUIBackend{scriptedCapBackend: scriptedCapBackend{id: "delegate-test"}, started: make(chan ai.TurnRequest, 1)}
	app.ai.mgr.RegisterBackend(b)
	s.BackendID = b.ID()
	s.Mode = ai.ModeAsk
	app.ai.input = "/delegate 检查并发读取"
	app.submitAIComposer()
	if app.ai.input == "" || s.Mode != ai.ModeAsk || app.ai.mgr.IsRunning(s.ID) {
		t.Fatal("delegate changed mode or bypassed ask restrictions")
	}
	s.Mode = ai.ModeAgent
	s.Approval = ai.ApprovalReview
	app.ai.input = "/delegate"
	app.submitAIComposer()
	if app.ai.input != "/delegate " || len(s.Messages) != 0 {
		t.Fatal("empty delegation was sent")
	}
	app.ai.input += "检查并发读取\n核对写入路径"
	app.submitAIComposer()
	defer app.ai.mgr.Cancel(s.ID)
	select {
	case req := <-b.started:
		if !strings.Contains(req.Prompt, "检查并发读取\n核对写入路径") || strings.HasPrefix(req.Prompt, "/") || req.Approval != ai.ApprovalReview {
			t.Fatalf("incorrect delegated prompt: %q", req.Prompt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no delegated turn")
	}
	tt := ui.NewTester(app.view, 1280, 850)
	tt.Frame()
	chatClick(t, tt, "停止当前任务")
	last := waitForSavedChat(t, app, s, 2).Messages[1]
	if len(last.PlanSteps) != 1 || last.PlanSteps[0].Status != "cancelled" || len(last.Subagents) != 1 || last.Subagents[0].Status != "cancelled" {
		t.Fatalf("incomplete cancellation: %+v", last)
	}
}
