package ai

import (
	"encoding/json"
	"testing"
)

func TestCommandTextUsesOnlySuppliedArguments(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
		shell             bool
	}{
		{"Bash", `{"command":"  echo 42\n","description":"brief","env":{"secret":"hidden"}}`, "  echo 42\n", true},
		{"exec_command", `{"cmd":"git","args":["show","a b"],"env":{"secret":"hidden"}}`, `{"command":"git","args":["show","a b"]}`, false},
		{"Read", `{"command":"echo 42"}`, "", false},
		{"Bash", `{"command":`, "", false},
		{"Bash", `{"description":"echo 42"}`, "", false},
	} {
		tool := ToolCallBlock{Name: tc.name, InputJSON: tc.input, Target: "short preview…"}
		if text, shell := tool.CommandText(); text != tc.want || shell != tc.shell {
			t.Errorf("unexpected %q shell=%v for %s", text, shell, tc.name)
		}
	}
}

func TestACPCommandOutputDuringTurn(t *testing.T) {
	m := &Manager{}
	rt := &SessionRuntime{Session: &Session{Messages: []Message{{Role: "assistant"}}}}
	msg := &rt.Session.Messages[0]
	turn := acpTurnState{tools: make(map[string]*acpToolTracker), emit: func(e Event) {
		m.applyEvent(rt, 0, e, nil)
	}}
	feed := func(s string) { turn.handleToolUpdate(json.RawMessage(s)) }
	feed(`{"toolCallId":"a","kind":"execute","title":"Run checks","status":"in_progress"}`)
	feed(`{"toolCallId":"a","rawInput":{"cmd":"go test ./..."},"content":[{"type":"content","content":{"type":"text","text":"first"}}]}`)
	feed(`{"toolCallId":"b","name":"Bash","rawInput":{"command":["echo","hi"]},"status":"in_progress","rawOutput":"other"}`)
	if len(msg.Blocks) != 2 || msg.Blocks[0].StartedAt.IsZero() {
		t.Fatalf("blocks: %+v", msg.Blocks)
	}
	a, b := msg.Blocks[0].Tool, msg.Blocks[1].Tool
	script, literal := a.CommandText()
	vector, shell := b.CommandText()
	if !a.Running || !literal || script != "go test ./..." || a.LiveOutput != "first" || b.LiveOutput != "other" || shell || vector != `["echo","hi"]` {
		t.Fatalf("tools: %+v %+v", a, b)
	}
	feed(`{"toolCallId":"a","status":"in_progress","rawOutput":"first and second"}`)
	if a.LiveOutput != "first and second" || b.LiveOutput != "other" {
		t.Fatal("live snapshots should not duplicate or cross streams")
	}
	feed(`{"toolCallId":"a","status":"completed","rawOutput":"done"}`)
	feed(`{"toolCallId":"a","status":"in_progress","rawOutput":"late"}`)
	if a.Running || a.Output != "done" || a.LiveOutput != "" || !b.Running {
		t.Fatalf("wrong terminal states: %+v %+v", a, b)
	}
	m.applyEvent(rt, 0, Event{Kind: EventThinkingDelta, Text: "next"}, nil)
	if msg.Blocks[2].StartedAt.IsZero() {
		t.Fatal("thinking timer has no start time")
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var restored Message
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if !restored.Blocks[0].StartedAt.IsZero() || restored.Blocks[1].Tool.LiveOutput != "" || !restored.Blocks[0].Tool.IsCommand() {
		t.Fatal("history should preserve command metadata but not live events")
	}
	feed(`{"toolCallId":"b","status":"completed"}`)
	if b.Running || b.Output != "other" || b.LiveOutput != "" {
		t.Fatal("status-only completion should retain the last output")
	}
}

func TestACPAgentActivity(t *testing.T) {
	var msg Message
	var other []Event
	turn := acpTurnState{tools: make(map[string]*acpToolTracker), emit: func(e Event) {
		if e.Kind == EventSubagentUpdate {
			msg.updateSubagent(*e.Subagent)
		} else {
			other = append(other, e)
		}
	}}
	feed := func(s string) { turn.handleToolUpdate(json.RawMessage(s)) }
	feed(`{"toolCallId":"a","name":"spawn_agent","rawInput":{"agent_type":"explorer","message":"Inspect logs"},"status":"in_progress"}`)
	feed(`{"toolCallId":"a","status":"completed","rawOutput":{"agent_id":"x"}}`)
	if len(msg.Subagents) != 1 || msg.Subagents[0].Title != "Inspect logs" || msg.Subagents[0].Status != "in_progress" {
		t.Fatalf("launch alone finished agent: %+v", msg)
	}
	feed(`{"toolCallId":"b","name":"Agent","status":"in_progress"}`)
	feed(`{"toolCallId":"b","rawInput":{"subagent_type":"Explore","description":"Find tests"},"status":"failed","rawOutput":"Denied"}`)
	feed(`{"toolCallId":"w","name":"wait_agent","status":"completed","rawOutput":{"status":{"x":{"completed":"Found logs"},"y":"running"}}}`)
	feed(`{"toolCallId":"c","name":"Agent","status":"in_progress","rawInput":{"description":"Unfinished"}}`)
	turn.finalizePendingTools()
	if len(msg.Subagents) != 3 || msg.Subagents[0].Status != "done" || msg.Subagents[0].Result != "Found logs" || msg.Subagents[1].Title != "Find tests" || msg.Subagents[1].Status != "failed" || msg.Subagents[2].Status == "done" {
		t.Fatalf("wrong lifecycles %+v", msg)
	}
	for _, e := range other {
		if e.ToolCallID == "a" || e.ToolCallID == "b" || e.ToolCallID == "c" || e.ToolCallID == "w" {
			t.Fatal("nested tool duplicated")
		}
	}
}

func TestACPAgentAnswersHidePrivateBlocks(t *testing.T) {
	for _, raw := range []string{
		`{"result":{"private":"hidden"},"reasoning":"hidden"}`,
		`[{"type":"thinking","text":"hidden"},{"type":"text","text":"ok"}]`,
		`{"summary":"ok","private":"hidden"}`,
	} {
		if got := acpAgentAnswer(json.RawMessage(raw), json.RawMessage(`[{"type":"content","content":{"type":"text","text":"ok"}}]`)); got != "ok" {
			t.Fatalf("unexpected visible answer %q", got)
		}
	}
}

func TestUnfinishedTurnStatuses(t *testing.T) {
	for _, tc := range []struct {
		cancelled, failed bool
		want              string
	}{{true, false, "cancelled"}, {false, true, "failed"}, {false, false, "interrupted"}} {
		m := Message{PlanSteps: []PlanStep{{Status: "done"}, {Status: "in_progress"}, {Status: "pending"}}, Subagents: []SubagentRun{{ID: "one", Status: "in_progress"}, {ID: "two", Status: "done"}}}
		m.finishProgress(tc.cancelled, tc.failed)
		if m.PlanSteps[0].Status != "done" || m.PlanSteps[1].Status != tc.want || m.PlanSteps[2].Status != "pending" || m.Subagents[0].Status != tc.want || m.Subagents[1].Status != "done" {
			t.Fatalf("wrong end state: %+v", m)
		}
	}
}

func TestACPExplicitEmptyCommandOutput(t *testing.T) {
	for _, tc := range []struct{ name, update, final string }{
		{"cleared during run", `{"toolCallId":"x","content":[]}`, `{"toolCallId":"x","status":"completed"}`},
		{"cleared at completion", "", `{"toolCallId":"x","status":"completed","rawOutput":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manager{}
			rt := &SessionRuntime{Session: &Session{Messages: []Message{{Role: "assistant"}}}}
			turn := acpTurnState{tools: make(map[string]*acpToolTracker), emit: func(e Event) { m.applyEvent(rt, 0, e, nil) }}
			feed := func(line string) { turn.handleToolUpdate(json.RawMessage(line)) }
			feed(`{"toolCallId":"x","name":"Bash","status":"in_progress","rawOutput":"partial"}`)
			tool := rt.Session.Messages[0].Blocks[0].Tool
			feed(`{"toolCallId":"x","rawInput":{"command":"example"}}`)
			if tool.LiveOutput != "partial" {
				t.Fatal("input-only update cleared output")
			}
			if tc.update != "" {
				feed(tc.update)
				if tool.LiveOutput != "" {
					t.Fatal("live output still visible after clearing")
				}
			}
			feed(tc.final)
			if tool.Output != "" || tool.Running {
				t.Fatalf("unexpected final tool: %+v", tool)
			}
		})
	}
}

func TestACPToolOutcomeRequiresTerminalEvent(t *testing.T) {
	m := &Manager{}
	rt := &SessionRuntime{Session: &Session{Messages: []Message{{Role: "assistant"}}}}
	turn := acpTurnState{tools: make(map[string]*acpToolTracker), emit: func(e Event) { m.applyEvent(rt, 0, e, nil) }}
	turn.handleToolUpdate(json.RawMessage(`{"toolCallId":"one","name":"Edit","status":"completed"}`))
	turn.handleToolUpdate(json.RawMessage(`{"toolCallId":"two","name":"Edit","status":"cancelled"}`))
	turn.handleToolUpdate(json.RawMessage(`{"toolCallId":"three","name":"Edit","status":"in_progress"}`))
	turn.finalizePendingTools()
	blocks := rt.Session.Messages[0].Blocks
	for i, want := range []string{"done", "cancelled", "interrupted"} {
		if i >= len(blocks) || blocks[i].Tool.Running || blocks[i].Tool.Outcome != want {
			t.Fatalf("tool %d: want %s, got %+v", i, want, blocks)
		}
	}
}
