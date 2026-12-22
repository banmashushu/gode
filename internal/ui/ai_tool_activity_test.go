package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
)

func TestChatLongActivityKeepsDisclosureInView(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	var blocks []ai.ContentBlock
	for i := range 36 {
		id := fmt.Sprint(i)
		blocks = append(blocks, chatCommand(id, "检查 "+id, "go test", "passed"))
	}
	s.Messages = []ai.Message{{ID: "a", Role: "assistant", Done: true, Blocks: blocks}}
	tt := ui.NewTester(app.view, 1140, 700)
	tt.Frame()
	const summary = "已执行 36 条命令"
	chatClick(t, tt, summary)
	if r, ok := tt.Find(summary); !ok || r.Y < 0 || app.ai.scroll.MaxY <= 0 || app.ai.scroll.Y > 10 {
		t.Fatalf("expanding a long group scrolled past its beginning: %+v, Y %g of %g", r, app.ai.scroll.Y, app.ai.scroll.MaxY)
	}
	chatClick(t, tt, summary)
	if app.ai.scroll.MaxY > 0 || tt.HasText("检查 35") {
		t.Fatal("group still expanded")
	}
}

func TestChatActivityReadFileAndPlanContext(t *testing.T) {
	t.Parallel()
	app, _, path := newAIChatCopyTestApp(t, []ai.Message{{ID: "a", Role: "assistant", Done: true,
		PlanSteps: []ai.PlanStep{{Title: "检查入口", Status: "done"}},
		Blocks: []ai.ContentBlock{
			{Type: "tool", Tool: &ai.ToolCallBlock{Name: "update_plan", InputJSON: `{"explanation":"先确认启动流程，再检查配置。","plan":[{"step":"检查入口","status":"completed"}]}`}},
			{Type: "tool", Tool: &ai.ToolCallBlock{Name: "editor_read", ReadOnly: true, DisplayVerb: "读取文件", Target: "main.go", FilePath: "main.go", Output: "package main"}},
		},
	}})
	tt := ui.NewTester(app.view, 1250, 800)
	tt.Frame()
	if !tt.HasText("先确认启动流程，再检查配置。") || !tt.HasText("检查入口") {
		t.Fatalf("expected plan introduction and steps expanded by default; texts=%v", tt.Texts())
	}
	chatClick(t, tt, "计划 1/1")
	if tt.HasText("检查入口") {
		t.Fatal("clicking plan header should collapse checklist")
	}
	chatClick(t, tt, "计划 1/1")
	if !tt.HasText("先确认启动流程，再检查配置。") || !tt.HasText("检查入口") {
		t.Fatal("missing plan introduction after re-expand")
	}
	chatClick(t, tt, "探索了 1 个文件/目录")
	chatClick(t, tt, "打开")
	if tab := app.currentTab(); tab == nil || tab.doc == nil || tab.doc.AbsPath != path {
		t.Fatal("read-only file action lost")
	}
}

func chatCommand(id, description, command, output string) ai.ContentBlock {
	in, _ := json.Marshal(map[string]string{"description": description, "command": command})
	return ai.ContentBlock{Type: "tool", Tool: &ai.ToolCallBlock{
		ID: id, Name: "Bash", InputJSON: string(in), Target: "short preview…", Output: output,
	}}
}

func TestChatActivityGroupsAndCopiesExactPayloads(t *testing.T) {
	const command = "printf '汉字'\n  echo \"done\"\n"
	output := strings.Repeat("a result\n", 180) + "last row\n"
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	s.Messages = []ai.Message{
		{ID: "u", Role: "user", Text: "检查接口", Done: true},
		{ID: "a", Role: "assistant", Done: true, Blocks: []ai.ContentBlock{
			{Type: "text", Text: "第一段说明"},
			chatCommand("1", "检查当前结果", command, output),
			chatCommand("2", "核对其他文件", "git status", "clean"),
			{Type: "text", Text: "第二段说明"},
			{Type: "tool", Tool: &ai.ToolCallBlock{ID: "3", Name: "Edit", FilePath: "pkg/main.go", Target: "pkg/main.go", AddedLines: 8, DeletedLines: 1}},
			chatCommand("4", "运行测试", "go test", "ok"),
		}},
	}
	tt := ui.NewTester(app.view, 1250, 1100)
	tt.Frame()
	first, ok := tt.Find("已执行 2 条命令")
	mid, midOK := tt.Find("第二段说明")
	last, lastOK := tt.Find("已编辑 main.go，执行了 1 条命令")
	if !ok || !midOK || !lastOK || first.Y >= mid.Y || mid.Y >= last.Y || tt.HasText("核对其他文件") {
		t.Fatalf("expected two collapsed groups separated by prose: %v", tt.Texts())
	}
	ask, ok := tt.Find("检查接口")
	if !ok || ask.X < mid.X+140 {
		t.Fatalf("short question not right-aligned: ask=%v prose=%v", ask, mid)
	}
	chatClick(t, tt, "已执行 2 条命令")
	if !tt.HasText("核对其他文件") || tt.HasText("运行测试") || tt.HasText("last row") {
		t.Fatal("expanding a group must only show its rows")
	}
	chatClick(t, tt, "检查当前结果")
	if !tt.HasText("last row") || tt.HasText("在终端运行") {
		t.Fatal("missing long output or unexpected execution affordance")
	}
	for label, want := range map[string]string{"复制命令": command, "复制输出": output} {
		chatClick(t, tt, label)
		if got := tt.Clipboard(); got != want {
			t.Fatalf("%s got %q, want %q", label, got, want)
		}
	}
	chatClick(t, tt, "已执行 2 条命令")
	chatClick(t, tt, "已编辑 main.go，执行了 1 条命令")
	if tt.HasText("last row") || !tt.HasText("Diff") || !tt.HasText("+8") || !tt.HasText("-1") {
		t.Fatal("edit details should retain the file actions and counts")
	}
}

func TestChatLiveActivityAndFailure(t *testing.T) {
	app := chatTestApp(t)
	app.ai.width = 320
	s := app.ensureActiveAISession()
	cmd := chatCommand("call", "启动检查", "go test", "")
	cmd.Tool.Running = true
	s.Messages = []ai.Message{{ID: "a", Role: "assistant", Blocks: []ai.ContentBlock{cmd},
		PlanSteps: []ai.PlanStep{{Title: "核对结果", Status: "in_progress"}},
	}}
	rt := app.ai.mgr.GetRuntime(s.WorkspaceRoot, s.ID)
	rt.Running = true
	defer func() { rt.Running = false }()
	tt := ui.NewTester(app.view, 1150, 930)
	tt.Frame()
	step, ok := tt.Find("计划 0/1")
	hdr, found := tt.Find("正在执行命令")
	if !ok || !found || step.Y <= hdr.Y {
		t.Fatalf("pinned live plan should sit at the bottom below live command: step=%+v(%v) hdr=%+v(%v)", step, ok, hdr, found)
	}
	chatClick(t, tt, "正在执行命令")
	if tt.HasText("查看实时输出") {
		t.Fatal("no output has arrived")
	}
	cmd.Tool.LiveOutput = "partial line"
	tt.Frame()
	chatClick(t, tt, "查看实时输出")
	if !tt.HasText("partial line") {
		t.Fatal("missing live output")
	}
	cmd.Tool.Output = "final line"
	cmd.Tool.LiveOutput = ""
	cmd.Tool.Running = false
	cmd.Tool.IsError = true
	rt.Running = false
	s.Messages[0].Done = true
	tt.Frame()
	if !tt.HasText("final line") || tt.HasText("查看实时输出") || !tt.HasText("1 项失败") {
		t.Fatalf("completion lost expansion or hid failure: %v", tt.Texts())
	}
	chatClick(t, tt, "1 项失败")
	if tt.HasText("final line") || !tt.HasText("1 项失败") {
		t.Fatal("collapsed failure should stay visible")
	}
}

func TestChatActivityStatusAndGrouping(t *testing.T) {
	prev := UILocale()
	defer SetUILocale(prev)
	SetUILocale("en")
	a := chatCommand("a", "Check", "go test", "")
	b := chatCommand("b", "Check again", "go vet", "")
	b.Tool.Name = "exec_command"
	blocks := []ai.ContentBlock{a, b, {Type: "thinking", Text: "one"}, a, {Type: "text", Text: "break"}, b}
	segs := groupAssistantBlocks(blocks)
	if len(segs) != 5 || len(segs[0].tools) != 2 || len(segs[2].tools) != 1 || segs[4].blockIdx != 5 {
		t.Fatalf("bad grouping %v", segs)
	}
	if got := summarizeActivity(segs[0].tools, false); got.label != "Ran 2 commands" {
		t.Errorf("summary: %+v", got)
	}
	b.Tool.Running = true
	b.StartedAt = time.Now().Add(-45 * time.Second)
	if got := summarizeActivity([]ai.ContentBlock{a, b}, true); got.label != "Running a command" || !got.started.Equal(b.StartedAt) {
		t.Errorf("running: %+v", got)
	}
	if got := summarizeActivity([]ai.ContentBlock{b}, false); got.running || !strings.Contains(got.label, "Incomplete") {
		t.Errorf("history should never show live work: %+v", got)
	}
	b.Tool.Running = false
	b.Tool.BackgroundStatus = "cancelled"
	if got := summarizeActivity([]ai.ContentBlock{b}, false); !strings.Contains(got.label, "Cancelled") {
		t.Errorf("cancelled: %+v", got)
	}
}

func TestChatLargeOutputPaging(t *testing.T) {
	result := strings.Repeat("测试🍋\n", 7500) + "end of output"
	var got strings.Builder
	for i := 0; i*activityPageBytes < len(result); i++ {
		part := activityPage(result, i)
		if !utf8.ValidString(part) {
			t.Fatalf("invalid page %d", i)
		}
		got.WriteString(part)
	}
	if got.String() != result {
		t.Fatal("page boundary skipped or duplicated content")
	}
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	s.Messages = []ai.Message{{ID: "a", Role: "assistant", Done: true, Blocks: []ai.ContentBlock{chatCommand("call", "检查输出", "go test", result)}}}
	tt := ui.NewTester(app.view, 1210, 920)
	tt.Frame()
	chatClick(t, tt, "已执行 1 条命令")
	chatClick(t, tt, "检查输出")
	if tt.HasText("end of output") {
		t.Fatal("expected bounded first page")
	}
	chatClick(t, tt, "下一段")
	chatClick(t, tt, "下一段")
	if !tt.HasText("end of output") {
		t.Fatal("unreachable last page")
	}
	chatClick(t, tt, "复制输出")
	if tt.Clipboard() != result {
		t.Fatal("only copied one page")
	}
}

type unfinishedEditBackend struct {
	scriptedCapBackend
	ready chan struct{}
}

func (b *unfinishedEditBackend) RunTurn(ctx context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
	emit(ai.Event{Kind: ai.EventToolStart, ToolCallID: "a", ToolName: "Edit", FilePath: "never-written.go", Target: "never-written.go", DisplayVerb: "编辑缓冲"})
	close(b.ready)
	<-ctx.Done()
	return ctx.Err()
}

func TestChatStopUnconfirmedEdit(t *testing.T) {
	a := chatTestApp(t)
	s := a.ensureActiveAISession()
	b := &unfinishedEditBackend{scriptedCapBackend: scriptedCapBackend{id: "unfinished-edit"}, ready: make(chan struct{})}
	a.ai.mgr.RegisterBackend(b)
	s.BackendID = b.ID()
	s.Mode = ai.ModeAgent
	s.Approval = ai.ApprovalReview
	a.ai.input = "test"
	a.submitAIComposer()
	defer a.ai.mgr.Cancel(s.ID)
	select {
	case <-b.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("backend not called")
	}
	tt := ui.NewTester(a.view, 1210, 820)
	tt.Frame()
	chatClick(t, tt, "停止当前任务")
	m := waitForSavedChat(t, a, s, 2).Messages[1]
	tt.Frame()
	if len(m.Blocks) != 1 || !summarizeActivity(m.Blocks, false).stopped || !tt.HasText("已取消") || tt.HasText("已编辑") {
		t.Fatalf("unconfirmed edit after stop: %+v", m.Blocks)
	}
}

func TestChatActivityFileActions(t *testing.T) {
	previous := UILocale()
	defer SetUILocale(previous)
	for _, tc := range []struct{ name, zh, en string }{
		{"workspace_delete_path", "已删除 old.go", "Deleted old.go"},
		{"workspace_rename_path", "已重命名 old.go → new.go", "Renamed old.go → new.go"},
		{"workspace_create_file", "已创建 old.go", "Created old.go"},
		{"Edit", "已编辑 old.go", "Edited old.go"},
	} {
		meta := ai.ClassifyTool(tc.name, `{"path":"old.go","new_path":"new.go"}`)
		blocks := []ai.ContentBlock{{Type: "tool", Tool: &ai.ToolCallBlock{ID: "1", Outcome: "done", Name: meta.CanonicalName, FilePath: meta.FilePath, Target: meta.Target, DisplayVerb: meta.Verb}}}
		for locale, want := range map[string]string{"zh-Hans": tc.zh, "en": tc.en} {
			SetUILocale(locale)
			if got := summarizeActivity(blocks, false).label; got != want {
				t.Errorf("%s: got %q, want %q", tc.name, got, want)
			}
		}
	}
}

func TestChatActivityKeepsExpansionWithTool(t *testing.T) {
	app := chatTestApp(t)
	sess := app.ensureActiveAISession()
	a := ai.ContentBlock{Type: "tool", Tool: &ai.ToolCallBlock{ID: "plan-tool", Name: "TaskCreate", Target: "step1", DisplayVerb: "创建任务步骤", InputJSON: `{"subject":"step1"}`, ReadOnly: true, Running: true}}
	b := chatCommand("second-call", "check repo", "echo status", "second-output")
	sess.Messages = []ai.Message{{ID: "reply", Role: "assistant", Blocks: []ai.ContentBlock{a}}}
	rt := app.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID)
	rt.Running = true
	defer func() { rt.Running = false }()
	tt := ui.NewTester(app.view, 1200, 820)
	tt.Frame()
	chatClick(t, tt, "正在调用工具")
	chatClick(t, tt, "创建任务步骤 step1")
	if !tt.HasText("step1") {
		t.Fatal("cannot expand")
	}
	a.Tool.Running = false
	sess.Messages[0].PlanSteps = []ai.PlanStep{{Title: "step1", Status: "in_progress"}}
	sess.Messages[0].Blocks = append(sess.Messages[0].Blocks, b)
	tt.Frame()
	if tt.HasText("second-output") {
		t.Error("new Bash content expanded even though only TaskCreate was opened")
	}
}

func TestChatLegacyWriteHasNeutralLabel(t *testing.T) {
	t.Parallel()
	tool := &ai.ToolCallBlock{ID: "call", Name: "Edit", FilePath: "old.go", Target: "old.go"}
	got := summarizeActivity([]ai.ContentBlock{{Type: "tool", Tool: tool}}, false)
	if strings.Contains(got.label, "已编辑") || !strings.Contains(got.label, "old.go") {
		t.Fatalf("no receipt for legacy edit: %q", got.label)
	}
}

func TestChatScrolledActivityToggleStaysAnchored(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	for i := range 12 {
		s.Messages = append(s.Messages,
			ai.Message{ID: fmt.Sprintf("u-%d", i), Role: "user", Text: fmt.Sprintf("第 %d 轮问题", i+1), Done: true},
			ai.Message{ID: fmt.Sprintf("a-%d", i), Role: "assistant", Done: true, Blocks: []ai.ContentBlock{
				{Type: "text", Text: strings.Repeat("这是用于撑开滚动高度的一段详细回复内容。\n", 4)},
			}},
		)
	}
	failed1 := chatCommand("f1", "检查失败步骤 1", "curl nexus", "403 forbidden")
	failed1.Tool.IsError = true
	failed2 := chatCommand("f2", "检查失败步骤 2", "curl devops", "403 forbidden")
	failed2.Tool.IsError = true
	s.Messages = append(s.Messages,
		ai.Message{ID: "u-last", Role: "user", Text: "排查一下路由", Done: true},
		ai.Message{
			ID:   "a-last",
			Role: "assistant",
			Done: true,
			PlanSteps: []ai.PlanStep{
				{Title: "核对 Nexus 权限", Status: "done"},
				{Title: "核对转发路由", Status: "done"},
			},
			Blocks: []ai.ContentBlock{
				failed1,
				failed2,
				chatCommand("ok1", "查看配置文件", "cat route.yaml", "ok"),
				chatCommand("ok2", "核对服务列表", "ls services", "ok"),
				chatCommand("ok3", "检查日志", "tail app.log", "ok"),
				{Type: "text", Text: "需求查清了。Nexus 那边我没有 devops 查看权限，但已经确认了转发路由。"},
			},
		},
	)

	tt := ui.NewTester(app.view, 1200, 620)
	for range 4 {
		tt.Frame()
	}

	beforeY := app.ai.aiStreamScroll.scroll.Y
	beforeMaxY := app.ai.aiStreamScroll.scroll.MaxY
	if beforeMaxY <= 300 || beforeMaxY-beforeY > 2 {
		t.Fatalf("expected chat settled at bottom of overflowing stream: Y=%v MaxY=%v", beforeY, beforeMaxY)
	}
	if !app.ai.aiStreamScroll.stickyBottom {
		t.Fatalf("expected stickyBottom=true at bottom before clicking toggle")
	}

	const summary = "2 项失败 · 共 5 项操作"
	beforeRect, ok := tt.Find(summary)
	if !ok {
		t.Fatalf("missing activity summary %q in %v", summary, tt.Texts())
	}

	// Expanding the activity summary at the bottom of a long conversation must
	// keep the summary anchored in view instead of jumping to the top (Y=0).
	chatClick(t, tt, summary)
	tt.Frame()
	afterExpandY := app.ai.aiStreamScroll.scroll.Y
	if afterExpandY < beforeY-2 || afterExpandY > beforeY+2 {
		t.Fatalf("expanding activity jumped scroll from %v to %v (MaxY=%v)", beforeY, afterExpandY, app.ai.aiStreamScroll.scroll.MaxY)
	}
	if !tt.HasText("检查失败步骤 1") {
		t.Fatalf("expected expanded tool rows visible; texts=%v", tt.Texts())
	}
	if afterRect, ok := tt.Find(summary); !ok || afterRect.Y < beforeRect.Y-2 || afterRect.Y > beforeRect.Y+2 {
		t.Fatalf("summary moved after expand: before=%+v after=%+v (ok=%v)", beforeRect, afterRect, ok)
	}

	// Expanding an individual tool row must also stay anchored.
	chatClick(t, tt, "检查失败步骤 1")
	tt.Frame()
	if y := app.ai.aiStreamScroll.scroll.Y; y < beforeY-2 {
		t.Fatalf("expanding tool row jumped scroll from %v to %v", beforeY, y)
	}

	// Collapsing back must remain near the bottom instead of jumping to top.
	chatClick(t, tt, summary)
	tt.Frame()
	if y := app.ai.aiStreamScroll.scroll.Y; y < beforeY-2 || y > beforeY+2 {
		t.Fatalf("collapsing activity jumped scroll from %v to %v", beforeY, y)
	}
	if tt.HasText("检查失败步骤 1") {
		t.Fatalf("expected activity collapsed")
	}

	// Re-arm stickyBottom at bottom and verify clicking the plan progress toggle
	// (collapse then re-expand) stays anchored without jumping to top.
	tt.Frame()
	if !app.ai.aiStreamScroll.stickyBottom {
		t.Fatalf("expected stickyBottom re-engaged at bottom after collapse")
	}
	if !tt.HasText("核对 Nexus 权限") {
		t.Fatalf("expected plan steps visible by default before toggle")
	}
	chatClick(t, tt, "计划 2/2")
	tt.Frame()
	if tt.HasText("核对 Nexus 权限") {
		t.Fatalf("expected plan steps hidden after collapse")
	}
	if y := app.ai.aiStreamScroll.scroll.Y; y < beforeY-120 || y > beforeY+120 {
		t.Fatalf("collapsing progress card jumped scroll from %v to %v", beforeY, y)
	}
	chatClick(t, tt, "计划 2/2")
	tt.Frame()
	if y := app.ai.aiStreamScroll.scroll.Y; y < beforeY-120 || y > beforeY+120 {
		t.Fatalf("expanding progress card jumped scroll from %v to %v", beforeY, y)
	}
	if !tt.HasText("核对 Nexus 权限") {
		t.Fatalf("expected plan steps visible after expand")
	}
}

func TestSummarizeActivityPlanToolNotMislabelledAsFileExploration(t *testing.T) {
	prev := UILocale()
	t.Cleanup(func() { SetUILocale(prev) })

	blocks := []ai.ContentBlock{{
		Type: "tool",
		Tool: &ai.ToolCallBlock{
			ID:          "u-fix",
			Name:        "mcp__gode__update_plan",
			DisplayVerb: "更新任务计划",
			ReadOnly:    true,
			Outcome:     "done",
		},
	}}

	SetUILocale("zh-Hans")
	if got := summarizeActivity(blocks, false).label; got != "更新任务计划" {
		t.Fatalf("zh-Hans plan tool summary = %q, want %q", got, "更新任务计划")
	}

	SetUILocale("en")
	if got := summarizeActivity(blocks, false).label; got != "Updated task checklist" {
		t.Fatalf("en plan tool summary = %q, want %q", got, "Updated task checklist")
	}
}
