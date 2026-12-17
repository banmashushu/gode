package ai

import (
	"slices"
	"testing"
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
