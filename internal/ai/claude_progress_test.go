package ai

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClaudeSubagentStreams(t *testing.T) {
	var runs []*SubagentRun
	var text string
	p := newClaudeStreamParser(func(e Event) {
		switch e.Kind {
		case EventSubagentUpdate:
			runs = append(runs, e.Subagent)
		case EventTextDelta:
			text += e.Text
		default:
			t.Errorf("unexpected parent event: %+v", e)
		}
	})
	for _, line := range []string{
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"a","name":"Agent"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"description\":\"Read API\",\"subagent_type\":\"Explore\"}"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_stop","index":0}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Agent","id":"a","input":{"description":"Read API","subagent_type":"Explore"}},{"type":"tool_use","name":"Task","id":"b","input":{"description":"Check tests","run_in_background":true}}]}}`,
		`{"type":"system","subtype":"task_started","task_id":"taskA","tool_use_id":"a","session_id":"session","task_type":"local_agent","description":"Read API"}`,
		`{"type":"system","subtype":"task_started","task_id":"shell","session_id":"session","task_type":"local_bash","description":"Background script"}`,
		`{"type":"system","subtype":"task_progress","task_id":"shell","last_tool_name":"Bash"}`,
		`{"type":"system","subtype":"task_started","task_id":"watcher","task_type":"local_agent","ambient":true}`,
		`{"type":"assistant","agent_id":"taskA","parent_tool_use_id":"a","message":{"model":"private","usage":{"input_tokens":12},"content":[{"type":"thinking","thinking":"private"},{"type":"text","text":"nested"},{"type":"tool_use","name":"TodoWrite","id":"nested","input":{"todos":[{"content":"private"}]}}]}}`,
		`{"type":"stream_event","parent_tool_use_id":"b","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"child"}}}`,
		`{"type":"user","parent_tool_use_id":"a","message":{"content":[{"type":"tool_result","tool_use_id":"nested","content":"secret"}]}}`,
		`{"type":"system","subtype":"task_progress","task_id":"taskA","last_tool_name":"Grep","session_id":"session"}`,
		`{"type":"user","tool_use_result":{"status":"async_launched","agentId":"taskB","prompt":"hidden"},"message":{"content":[{"type":"tool_result","tool_use_id":"b","content":"launched"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a","content":"API found"}]}}`,
		`{"type":"system","subtype":"task_notification","task_id":"taskB","status":"failed","summary":"tests unavailable"}`,
		`{"type":"system","subtype":"task_progress","task_id":"taskB","last_tool_name":"Read"}`,
		`{"type":"system","subtype":"task_notification","task_id":"taskB","status":"failed","summary":"tests unavailable"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"parent reply"}]}}`,
	} {
		p.FeedLine(line)
	}
	if text != "parent reply" || len(runs) != 5 {
		t.Fatalf("parent = %q, updates = %d", text, len(runs))
	}
	if a := runs[0]; a.ID != "a" || a.Title != "Read API" || a.Kind != "Explore" || a.Status != "in_progress" {
		t.Fatalf("first: %+v", a)
	}
	if b := runs[1]; b.ID != "b" || b.Title != "Check tests" || b.Status != "in_progress" {
		t.Fatalf("legacy: %+v", b)
	}
	if r := runs[2]; r.ID != "a" || r.Detail != "Grep" {
		t.Fatalf("progress: %+v", r)
	}
	if r := runs[3]; r.ID != "a" || r.Status != "done" || r.Result != "API found" {
		t.Fatalf("result: %+v", r)
	}
	if r := runs[4]; r.ID != "b" || r.Status != "failed" || r.Result != "tests unavailable" {
		t.Fatalf("notification: %+v", r)
	}
}

func TestClaudeBackgroundRunIdentity(t *testing.T) {
	var got []SubagentRun
	p := newClaudeStreamParser(func(e Event) {
		if e.Subagent != nil {
			got = append(got, *e.Subagent)
		}
	})
	for _, line := range []string{
		`{"type":"system","subtype":"task_started","task_type":"local_agent","description":"Review","task_id":"one","run_id":"old","tool_use_id":"a"}`,
		`{"type":"system","subtype":"task_updated","task_id":"one","run_id":"old","patch":{"status":"killed"}}`,
		`{"type":"system","subtype":"task_started","task_type":"local_agent","description":"Resume","task_id":"one","run_id":"new","tool_use_id":"b"}`,
		`{"type":"system","subtype":"task_progress","task_id":"one","run_id":"old","summary":"stale"}`,
		`{"type":"system","subtype":"task_notification","task_id":"one","status":"completed","summary":"done"}`,
	} {
		p.FeedLine(line)
	}
	if len(got) != 4 || got[1].ID != "a" || got[1].Status != "cancelled" || got[3].ID != "b" || got[3].Status != "done" {
		t.Fatalf("updates: %+v", got)
	}
}

func TestClaudeAgentLaunchBeforeTaskNotification(t *testing.T) {
	var got []SubagentRun
	p := newClaudeStreamParser(func(e Event) {
		if e.Subagent != nil {
			got = append(got, *e.Subagent)
		}
	})
	for _, line := range []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Agent","id":"delegate","input":{"description":"Check package"}}]}}`,
		`{"type":"user","tool_use_result":{"status":"async_launched","agentId":"task"},"message":{"content":[{"type":"tool_result","tool_use_id":"delegate","content":"async"}]}}`,
		`{"type":"system","subtype":"task_started","task_type":"local_agent","task_id":"task","run_id":"worker","description":"Check package"}`,
		`{"type":"tool_progress","parent_tool_use_id":"delegate","tool_name":"Read"}`,
		`{"type":"system","subtype":"task_notification","task_id":"task","status":"stopped"}`,
	} {
		p.FeedLine(line)
	}
	if len(got) != 3 || got[1].Detail != "Read" || got[2].ID != "delegate" || got[2].Status != "cancelled" {
		t.Fatalf("unexpected background result %+v", got)
	}
}

func TestClaudeAgentFinalResult(t *testing.T) {
	var got []SubagentRun
	p := newClaudeStreamParser(func(e Event) {
		if e.Subagent != nil {
			got = append(got, *e.Subagent)
		}
	})
	for _, line := range []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Agent","id":"foreground","input":{"description":"Read package"}}]}}`,
		`{"type":"user","tool_use_result":{"status":"completed","content":[{"type":"thinking","text":"hidden"},{"type":"text","text":"All clear"}]},"message":{"content":[{"type":"tool_result","tool_use_id":"foreground","content":"answer with extra metadata"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Agent","id":"denied","input":{"description":"Probe"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"denied","content":"permission denied","is_error":true}]}}`,
	} {
		p.FeedLine(line)
	}
	if len(got) != 4 || got[1].Result != "All clear" || got[1].Status != "done" || got[3].Status != "failed" {
		t.Fatalf("unexpected foreground result %+v", got)
	}
}

func TestClaudePlanTaskDeltas(t *testing.T) {
	var plans [][]PlanStep
	var failed []string
	p := newClaudeStreamParser(func(e Event) {
		if e.Kind == EventPlanUpdate {
			plans = append(plans, e.PlanSteps)
		}
		if e.Kind == EventToolDone && e.IsError {
			failed = append(failed, e.ToolCallID)
		}
	})
	for _, line := range []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TaskCreate","id":"call","input":{"subject":"Inspect API"}},{"type":"tool_use","name":"TaskCreate","id":"call2","input":{"subject":"Verify tests"}}]}}`,
		`{"type":"user","tool_use_result":{"task":{"id":"11","subject":"Inspect API"}},"message":{"content":[{"type":"tool_result","tool_use_id":"call","content":"created"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"call2","content":"Task #25 created successfully: Verify tests"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TaskUpdate","id":"u","input":{"taskId":"25","status":"in_progress"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","content":"Updated task #25 status"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TaskUpdate","id":"bad","input":{"taskId":"11","status":"completed"}}]}}`,
		`{"type":"user","tool_use_result":{"success":false,"error":"not allowed"},"message":{"content":[{"type":"tool_result","tool_use_id":"bad","content":"operation failed"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TaskUpdate","id":"bad2","input":{"taskId":"25","status":"completed"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"bad2","is_error":true,"content":"failed"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TaskUpdate","id":"good","input":{"taskId":"11","status":"completed"}}]}}`,
		`{"type":"user","tool_use_result":{"success":true,"taskId":"11","statusChange":{"to":"completed"}},"message":{"content":[{"type":"tool_result","tool_use_id":"good","content":"ok"}]}}`,
		`{"type":"user","tool_use_result":{"task":{"id":"11","subject":"Inspect API"}},"message":{"content":[{"type":"tool_result","tool_use_id":"call","content":"created"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TaskList","id":"list","input":{}}]}}`,
		`{"type":"user","tool_use_result":{"tasks":[{"id":"30","subject":"Deploy","status":"in_progress"}]},"message":{"content":[{"type":"tool_result","tool_use_id":"list","content":"ok"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TaskUpdate","id":"del","input":{"taskId":"30","status":"deleted"}}]}}`,
		`{"type":"user","tool_use_result":{"success":true,"taskId":"30"},"message":{"content":[{"type":"tool_result","tool_use_id":"del","content":"ok"}]}}`,
	} {
		p.FeedLine(line)
	}
	want := [][]PlanStep{
		{{"Inspect API", "pending"}},
		{{"Inspect API", "pending"}, {"Verify tests", "pending"}},
		{{"Inspect API", "pending"}, {"Verify tests", "in_progress"}},
		{{"Inspect API", "done"}, {"Verify tests", "in_progress"}},
		{{"Deploy", "in_progress"}},
		{},
	}
	if len(plans) != len(want) {
		t.Fatalf("plans: %+v", plans)
	}
	if !slices.Equal(failed, []string{"bad", "bad2"}) {
		t.Fatalf("missing failed checklist tool events: %v", failed)
	}
	for i := range want {
		if !slices.Equal(plans[i], want[i]) {
			t.Errorf("plan %d: %+v", i, plans[i])
		}
	}
}

func TestClaudePlanTaskParallelTextOnlyAndAlphanumericID(t *testing.T) {
	var last []PlanStep
	p := newClaudeStreamParser(func(ev Event) {
		if ev.Kind == EventPlanUpdate {
			last = slices.Clone(ev.PlanSteps)
		}
	})
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TaskCreate","id":"c1","input":{"subject":"Read PRD"}},{"type":"tool_use","name":"TaskCreate","id":"c2","input":{"subject":"Draft spec"}}]}}`)
	p.FeedLine(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"c1","content":"Task #task-1a created successfully: Read PRD"},{"type":"tool_result","tool_use_id":"c2","content":"Task #task-2b created successfully: Draft spec"}]}}`)
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TaskUpdate","id":"u1","input":{"taskId":"task-1a","status":"completed"}},{"type":"tool_use","name":"TaskUpdate","id":"u2","input":{"taskId":"task-2b","status":"in_progress"}}]}}`)
	p.FeedLine(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u1","content":"Updated task #task-1a"},{"type":"tool_result","tool_use_id":"u2","content":"Updated task #task-2b"}]}}`)
	want := []PlanStep{
		{Title: "Read PRD", Status: "done"},
		{Title: "Draft spec", Status: "in_progress"},
	}
	if !slices.Equal(last, want) {
		t.Fatalf("parallel alphanumeric TaskCreate/TaskUpdate steps = %+v, want %+v", last, want)
	}
}

func TestApplyPlanUpdateJSON(t *testing.T) {
	// 1. Initial Claude Desktop-style payload with intro + items.
	steps, intro, ok := ApplyPlanUpdateJSON(nil, "", []byte(`{
		"intro": "先读 Slack 列表，再逐条核对日志明细。",
		"items": [
			{"content": "读取 Slack 列表", "status": "in_progress"},
			{"content": "核对写入日志", "status": "pending"},
			{"content": "输出核对结论", "status": "pending"}
		]
	}`))
	if !ok || intro != "先读 Slack 列表，再逐条核对日志明细。" {
		t.Fatalf("initial ApplyPlanUpdateJSON ok=%v intro=%q", ok, intro)
	}
	want1 := []PlanStep{
		{Title: "读取 Slack 列表", Status: "in_progress"},
		{Title: "核对写入日志", Status: "pending"},
		{Title: "输出核对结论", Status: "pending"},
	}
	if !slices.Equal(steps, want1) {
		t.Fatalf("initial steps = %+v, want %+v", steps, want1)
	}

	// 2. Incremental {"advance": true} marks step 1 done, starts step 2, and preserves intro.
	steps, intro, ok = ApplyPlanUpdateJSON(steps, intro, []byte(`{"advance": true}`))
	if !ok || intro != "先读 Slack 列表，再逐条核对日志明细。" {
		t.Fatalf("advance 1 ok=%v intro=%q", ok, intro)
	}
	want2 := []PlanStep{
		{Title: "读取 Slack 列表", Status: "done"},
		{Title: "核对写入日志", Status: "in_progress"},
		{Title: "输出核对结论", Status: "pending"},
	}
	if !slices.Equal(steps, want2) {
		t.Fatalf("after advance 1 = %+v, want %+v", steps, want2)
	}

	// 3. Explicit done + start + fail (1-based) also preserves intro.
	steps, intro, ok = ApplyPlanUpdateJSON(steps, intro, []byte(`{"done": [2], "start": 3}`))
	if !ok || intro != "先读 Slack 列表，再逐条核对日志明细。" {
		t.Fatalf("done/start ok=%v intro=%q", ok, intro)
	}
	if steps[1].Status != "done" || steps[2].Status != "in_progress" {
		t.Fatalf("after done/start = %+v", steps)
	}

	// 4. Final advance completes the last active step.
	steps, intro, ok = ApplyPlanUpdateJSON(steps, intro, []byte(`{"advance": true}`))
	if !ok || steps[2].Status != "done" || intro != "先读 Slack 列表，再逐条核对日志明细。" {
		t.Fatalf("final advance steps=%+v intro=%q ok=%v", steps, intro, ok)
	}

	// 5. Unrelated full replacement without intro clears stale intro.
	steps, intro, ok = ApplyPlanUpdateJSON(steps, intro, []byte(`{"steps":[{"title":"全新任务","status":"in_progress"}]}`))
	if !ok || intro != "" || len(steps) != 1 || steps[0].Title != "全新任务" {
		t.Fatalf("fresh replacement steps=%+v intro=%q ok=%v", steps, intro, ok)
	}
}

func TestClaudeStreamParserMCPUpdatePlanAndArgs(t *testing.T) {
	var updates []Event
	p := newClaudeStreamParser(func(ev Event) {
		if ev.Kind == EventPlanUpdate {
			updates = append(updates, ev)
		}
	})
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"u1","name":"mcp__gode__update_plan","input":{"intro":"先检查日志，再核对配置。","items":[{"content":"检查日志","status":"in_progress"},{"content":"核对配置","status":"pending"}]}}]}}`)
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"u2","name":"mcp__gode__update_plan","input":{"advance":true}}]}}`)
	if len(updates) != 2 {
		t.Fatalf("expected 2 plan updates, got %d: %+v", len(updates), updates)
	}
	if updates[0].PlanIntro != "先检查日志，再核对配置。" || len(updates[0].PlanSteps) != 2 || updates[0].PlanSteps[0].Status != "in_progress" {
		t.Fatalf("first update = %+v", updates[0])
	}
	if updates[1].PlanIntro != "先检查日志，再核对配置。" || updates[1].PlanSteps[0].Status != "done" || updates[1].PlanSteps[1].Status != "in_progress" {
		t.Fatalf("second update = %+v", updates[1])
	}

	now := time.Now()
	planArgs := BuildClaudeArgs(TurnRequest{Mode: ModePlan, PrimaryRoot: t.TempDir(), interactiveAt: now}, "mcp.json", "")
	if !strings.Contains(strings.Join(planArgs, " "), "mcp__gode__update_plan") {
		t.Fatalf("ModePlan args missing mcp__gode__update_plan: %v", planArgs)
	}
	agentArgs := BuildClaudeArgs(TurnRequest{Mode: ModeAgent, Approval: ApprovalReview, PrimaryRoot: t.TempDir(), interactiveAt: now}, "mcp.json", "")
	if !strings.Contains(strings.Join(agentArgs, " "), "mcp__gode__update_plan") {
		t.Fatalf("ModeAgent args missing mcp__gode__update_plan: %v", agentArgs)
	}
}

func TestACPTurnStateIdempotentPlanAdvance(t *testing.T) {
	var updates []Event
	turn := &acpTurnState{
		emit: func(ev Event) {
			if ev.Kind == EventPlanUpdate {
				updates = append(updates, ev)
			}
		},
		tools: make(map[string]*acpToolTracker),
	}
	initCall := json.RawMessage(`{"toolCallId":"tc-1","name":"mcp__gode__update_plan","status":"in_progress","rawInput":{"intro":"先查接口，再补单测。","items":[{"content":"查接口","status":"in_progress"},{"content":"补单测","status":"pending"}]}}`)
	initDone := json.RawMessage(`{"toolCallId":"tc-1","name":"mcp__gode__update_plan","status":"completed","rawInput":{"intro":"先查接口，再补单测。","items":[{"content":"查接口","status":"in_progress"},{"content":"补单测","status":"pending"}]}}`)
	advStart := json.RawMessage(`{"toolCallId":"tc-2","name":"mcp__gode__update_plan","status":"in_progress","rawInput":{"advance":true}}`)
	advDone := json.RawMessage(`{"toolCallId":"tc-2","name":"mcp__gode__update_plan","status":"completed","rawInput":{"advance":true}}`)

	turn.handleToolUpdate(initCall)
	turn.handleToolUpdate(initDone)
	turn.handleToolUpdate(advStart)
	turn.handleToolUpdate(advDone)

	if len(updates) != 2 {
		t.Fatalf("expected exactly 2 idempotent plan updates across 4 ACP notifications, got %d: %+v", len(updates), updates)
	}
	last := updates[len(updates)-1]
	want := []PlanStep{{Title: "查接口", Status: "done"}, {Title: "补单测", Status: "in_progress"}}
	if last.PlanIntro != "先查接口，再补单测。" || !slices.Equal(last.PlanSteps, want) {
		t.Fatalf("ACP idempotent advance produced intro=%q steps=%+v, want %+v", last.PlanIntro, last.PlanSteps, want)
	}
}

func TestCrossTurnPlanContinuationAndInterruptedAdvance(t *testing.T) {
	priorIntro := "核对 POS 解绑文档并给出建议。"
	priorSteps := []PlanStep{
		{Title: "查代码调用链", Status: "done"},
		{Title: "查线上日志", Status: "done"},
		{Title: "核对 Stream 文档", Status: "interrupted"},
		{Title: "输出结论和建议", Status: "pending"},
	}

	// 1. ApplyPlanUpdateJSON advance on an interrupted step marks it done and promotes pending.
	next, intro, ok := ApplyPlanUpdateJSON(priorSteps, priorIntro, []byte(`{"advance": true}`))
	if !ok || intro != priorIntro {
		t.Fatalf("advance on interrupted ok=%v intro=%q", ok, intro)
	}
	wantAdv := []PlanStep{
		{Title: "查代码调用链", Status: "done"},
		{Title: "查线上日志", Status: "done"},
		{Title: "核对 Stream 文档", Status: "done"},
		{Title: "输出结论和建议", Status: "in_progress"},
	}
	if !slices.Equal(next, wantAdv) {
		t.Fatalf("advance on interrupted steps = %+v, want %+v", next, wantAdv)
	}

	// 2. latestHistoryPlan extracts the most recent assistant checklist without mutating history.
	history := []Message{
		{Role: "user", Text: "排查 POS 解绑"},
		{Role: "assistant", PlanIntro: priorIntro, PlanSteps: priorSteps},
		{Role: "user", Text: "顺便问下另一个小问题"},
		{Role: "assistant", Text: "答复"},
	}
	seedSteps, seedIntro := latestHistoryPlan(history)
	if seedIntro != priorIntro || !slices.Equal(seedSteps, priorSteps) {
		t.Fatalf("latestHistoryPlan = (%+v, %q), want (%+v, %q)", seedSteps, seedIntro, priorSteps, priorIntro)
	}

	// 3. Claude parser seeded with prior turn's checklist:
	//    - emits nothing on turns that don't touch update_plan
	//    - applies incremental {"done":[3,4]} cleanly when the model checks off remaining items
	var updates []Event
	p := newClaudeStreamParser(func(ev Event) {
		if ev.Kind == EventPlanUpdate {
			updates = append(updates, ev)
		}
	})
	p.seedPlan(seedSteps, seedIntro)
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"text","text":"我现在把它勾上。"}]}}`)
	if len(updates) != 0 {
		t.Fatalf("seed alone must not emit EventPlanUpdate, got %+v", updates)
	}
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"u-fix","name":"mcp__gode__update_plan","input":{"done":[3,4]}}]}}`)
	if len(updates) != 1 {
		t.Fatalf("expected 1 cross-turn plan update, got %d: %+v", len(updates), updates)
	}
	wantDone := []PlanStep{
		{Title: "查代码调用链", Status: "done"},
		{Title: "查线上日志", Status: "done"},
		{Title: "核对 Stream 文档", Status: "done"},
		{Title: "输出结论和建议", Status: "done"},
	}
	if updates[0].PlanIntro != priorIntro || !slices.Equal(updates[0].PlanSteps, wantDone) {
		t.Fatalf("cross-turn update = (%+v, %q), want (%+v, %q)", updates[0].PlanSteps, updates[0].PlanIntro, wantDone, priorIntro)
	}

	// 4. Native TaskCreate in a new turn starts fresh without leaking Turn 1's seeded items,
	//    while TaskUpdate for an existing seeded task ID updates Turn 1's list cleanly.
	var taskCreateUpdates []Event
	pCreate := newClaudeStreamParser(func(ev Event) {
		if ev.Kind == EventPlanUpdate {
			taskCreateUpdates = append(taskCreateUpdates, ev)
		}
	})
	pCreate.seedPlan(seedSteps, seedIntro)
	pCreate.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tc1","name":"TaskCreate","input":{"subject":"全新任务步骤"}}]}}`)
	pCreate.FeedLine(`{"type":"user","tool_use_result":{"task":{"id":"1","subject":"全新任务步骤","status":"pending"}},"message":{"content":[{"type":"tool_result","tool_use_id":"tc1","content":"Task #1 created"}]}}`)
	if len(taskCreateUpdates) != 1 || len(taskCreateUpdates[0].PlanSteps) != 1 || taskCreateUpdates[0].PlanSteps[0].Title != "全新任务步骤" {
		t.Fatalf("TaskCreate leaked prior turn seed: %+v", taskCreateUpdates)
	}

	var taskUpdUpdates []Event
	pUpd := newClaudeStreamParser(func(ev Event) {
		if ev.Kind == EventPlanUpdate {
			taskUpdUpdates = append(taskUpdUpdates, ev)
		}
	})
	pUpd.seedPlan(seedSteps, seedIntro)
	pUpd.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu3","name":"TaskUpdate","input":{"taskId":"3","status":"completed"}}]}}`)
	pUpd.FeedLine(`{"type":"user","tool_use_result":{"taskId":"3","statusChange":{"to":"completed"}},"message":{"content":[{"type":"tool_result","tool_use_id":"tu3","content":"Updated"}]}}`)
	if len(taskUpdUpdates) != 1 || len(taskUpdUpdates[0].PlanSteps) != 4 || taskUpdUpdates[0].PlanSteps[2].Status != "done" || taskUpdUpdates[0].PlanIntro != priorIntro {
		t.Fatalf("cross-turn TaskUpdate = %+v", taskUpdUpdates)
	}

	// 5. Prompt instructions must remind models to mark completed items done before finishing
	//    and must not ban a final update_plan call.
	now := time.Now()
	for name, instr := range map[string]string{
		"claude-agent": claudeInstructions(TurnRequest{Mode: ModeAgent, Approval: ApprovalReview, interactiveAt: now}),
		"claude-plan":  claudeInstructions(TurnRequest{Mode: ModePlan, interactiveAt: now}),
		"direct-agent": buildDirectSystemPrompt(TurnRequest{Mode: ModeAgent, Approval: ApprovalReview, interactiveAt: now}),
		"direct-plan":  buildDirectSystemPrompt(TurnRequest{Mode: ModePlan, interactiveAt: now}),
	} {
		if strings.Contains(instr, "never as a solo round trip") {
			t.Fatalf("%s still forbids final update_plan round trip: %s", name, instr)
		}
		if !strings.Contains(strings.ToLower(instr), "before writing your final response") {
			t.Fatalf("%s missing final checklist completion reminder: %s", name, instr)
		}
	}
}
