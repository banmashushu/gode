package ai

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestManagerSessionSnapshotDeepCopyAndConcurrency(t *testing.T) {
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)

	sess := &Session{
		ID:            "sess-snap-test",
		WorkspaceRoot: t.TempDir(),
		Title:         "Initial",
		PlanSteps:     []PlanStep{{Title: "step 1", Status: "in_progress"}},
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
		Messages: []Message{
			{
				ID:          "u-1",
				Role:        "user",
				Text:        "hello",
				Attachments: []ContextAttachment{{Kind: "file", Label: "main.go", Path: "main.go"}},
				Done:        true,
			},
			{
				ID:   "a-1",
				Role: "assistant",
				Blocks: []ContentBlock{
					{Type: "text", Text: "working"},
					{
						Type: "tool",
						Tool: &ToolCallBlock{
							ID:      "tc-1",
							Name:    "bash",
							Running: true,
							BlockedCommand: &CommandContext{
								Text: "rm -rf /tmp/x",
							},
						},
					},
				},
				PlanSteps:       []PlanStep{{Title: "step 1", Status: "in_progress"}},
				Subagents:       []SubagentRun{{ID: "sub-1", Title: "scan", Status: "in_progress"}},
				BackgroundTasks: []BackgroundTask{{ID: "bg-1", Status: "in_progress"}},
				ScheduleProposal: &ScheduleProposal{
					Name:   "daily",
					Prompt: "check",
				},
				PlanProposal: &PlanProposal{
					Title:   "Plan",
					Content: "Do stuff",
					Steps:   []string{"a", "b"},
				},
			},
		},
	}
	rt := mgr.PutSession(sess)

	// 1. Deep-copy isolation: mutating every slice/pointer in returned snapshot
	// must NOT mutate live session state.
	snap1, ok := mgr.SessionSnapshot(sess.ID)
	if !ok {
		t.Fatalf("SessionSnapshot returned ok=false")
	}
	snap1.Title = "MUTATED"
	snap1.PlanSteps[0].Title = "MUTATED"
	snap1.Messages[0].Attachments[0].Label = "MUTATED"
	snap1.Messages[1].Blocks[0].Text = "MUTATED"
	snap1.Messages[1].Blocks[1].Tool.Name = "MUTATED"
	snap1.Messages[1].Blocks[1].Tool.BlockedCommand.Text = "MUTATED"
	snap1.Messages[1].PlanSteps[0].Title = "MUTATED"
	snap1.Messages[1].Subagents[0].Title = "MUTATED"
	snap1.Messages[1].BackgroundTasks[0].Status = "done"
	snap1.Messages[1].ScheduleProposal.Name = "MUTATED"
	snap1.Messages[1].PlanProposal.Steps[0] = "MUTATED"

	snap2, ok := mgr.SessionSnapshot(sess.ID)
	if !ok {
		t.Fatalf("second SessionSnapshot returned ok=false")
	}
	if snap2.Title != "Initial" ||
		snap2.PlanSteps[0].Title != "step 1" ||
		snap2.Messages[0].Attachments[0].Label != "main.go" ||
		snap2.Messages[1].Blocks[0].Text != "working" ||
		snap2.Messages[1].Blocks[1].Tool.Name != "bash" ||
		snap2.Messages[1].Blocks[1].Tool.BlockedCommand.Text != "rm -rf /tmp/x" ||
		snap2.Messages[1].PlanSteps[0].Title != "step 1" ||
		snap2.Messages[1].Subagents[0].Title != "scan" ||
		snap2.Messages[1].BackgroundTasks[0].Status != "in_progress" ||
		snap2.Messages[1].ScheduleProposal.Name != "daily" ||
		snap2.Messages[1].PlanProposal.Steps[0] != "a" {
		t.Fatalf("snapshot mutation leaked into live session: %+v", snap2)
	}

	// Non-existent / empty / nil manager checks.
	if _, ok := mgr.SessionSnapshot("missing"); ok {
		t.Fatalf("expected missing session to return ok=false")
	}
	if _, ok := (*Manager)(nil).SessionSnapshot(sess.ID); ok {
		t.Fatalf("expected nil Manager.SessionSnapshot to return ok=false")
	}

	// 2. Concurrent streaming (applyEvent + QueueFollowUp) alongside continuous
	// SessionSnapshot & SnapshotSession reads must be completely race-free.
	mgr.mu.Lock()
	rt.Running = true
	mgr.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		asstIdx := 1
		for i := 0; i < 120; i++ {
			asstIdx = mgr.applyEvent(rt, asstIdx, Event{Kind: EventThinkingDelta, Text: "t"}, nil)
			asstIdx = mgr.applyEvent(rt, asstIdx, Event{Kind: EventTextDelta, Text: "delta "}, nil)
			asstIdx = mgr.applyEvent(rt, asstIdx, Event{
				Kind:      EventPlanUpdate,
				PlanSteps: []PlanStep{{Title: fmt.Sprintf("step-%d", i), Status: "in_progress"}},
			}, nil)
			asstIdx = mgr.applyEvent(rt, asstIdx, Event{
				Kind:     EventSubagentUpdate,
				Subagent: &SubagentRun{ID: fmt.Sprintf("sub-%d", i%4), Title: "worker", Status: "in_progress"},
			}, nil)
			asstIdx = mgr.applyEvent(rt, asstIdx, Event{
				Kind:         EventPlanProposal,
				PlanProposal: &PlanProposal{Title: "P", Content: fmt.Sprintf("plan %d", i), Steps: []string{"x", "y"}},
			}, nil)
			asstIdx = mgr.applyEvent(rt, asstIdx, Event{
				Kind:        EventToolStart,
				ToolCallID:  fmt.Sprintf("call-%d", i),
				ToolName:    "read",
				DisplayVerb: "Read",
				Target:      "main.go",
			}, nil)
			asstIdx = mgr.applyEvent(rt, asstIdx, Event{
				Kind:       EventToolDone,
				ToolCallID: fmt.Sprintf("call-%d", i),
				Output:     "ok",
			}, nil)
			if i%25 == 24 {
				mgr.QueueFollowUp(sess.ID, fmt.Sprintf("follow-%d", i))
				asstIdx = mgr.applyEvent(rt, asstIdx, Event{
					Kind: EventUserInjected,
					Text: fmt.Sprintf("steer-%d", i),
				}, nil)
			}
		}
	}()

	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if snap, ok := mgr.SessionSnapshot(sess.ID); ok {
					_ = snap.Summary()
					for mi := range snap.Messages {
						_ = snap.Messages[mi].PlainText()
						if len(snap.Messages[mi].PlanSteps) > 0 {
							snap.Messages[mi].PlanSteps[0].Title = "reader-local"
						}
						if len(snap.Messages[mi].Subagents) > 0 {
							snap.Messages[mi].Subagents[0].Status = "reader-local"
						}
					}
				}
				if snap, _, queued, ok := mgr.SnapshotSession(sess.ID); ok {
					_ = len(snap.Messages) + len(queued)
					if len(queued) > 0 {
						queued[0] = "reader-local"
					}
				}
			}
		}()
	}

	wg.Wait()
}
