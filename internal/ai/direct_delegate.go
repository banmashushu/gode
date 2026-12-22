package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

var errWorkerOperation = errors.New("worker action failed or was denied. Check current changes before proceeding and do not retry the denied action.")

const (
	maxDirectDelegates = 3
	maxDelegateSteps   = 6
	maxDelegateTools   = 12
)

// Worker tools come from the parent's normal Agent toolset. Only the main
// agent can delegate, publish the plan or block on a user question.
func directChildToolAllowed(name string, worker bool) bool {
	switch name {
	case "ask_user_question", "update_plan", "delegate_task":
		return false
	case "workspace_roots", "workspace_files", "workspace_search", "editor_read",
		"lsp_diagnostics", "lsp_hover", "lsp_definition", "lsp_references", "lsp_symbols",
		"lsp_workspace_symbols", "git_status", "git_diff", "git_log", "git_blame":
		return true
	}
	return worker
}

func directChildTools(tools []openAIToolDef, worker bool) []openAIToolDef {
	return slices.DeleteFunc(tools, func(tool openAIToolDef) bool { return !directChildToolAllowed(tool.Function.Name, worker) })
}

// The provider expects exactly one result per tool call in its original
// order. Report each agent's progress as it happens, serializing callbacks
// even when the caller did not supply a thread-safe event handler.
func (b *OpenAICompatBackend) delegateTasks(ctx context.Context, parent TurnRequest, apiKey, model string, calls []openaiToolCall, offset int, emit func(Event)) []chatMsg {
	results := make([]chatMsg, len(calls))
	var wg sync.WaitGroup
	var mu sync.Mutex
	publish := func(ev Event) {
		mu.Lock()
		defer mu.Unlock()
		emit(ev)
	}
	for i, tc := range calls {
		results[i] = chatMsg{Role: "tool", ToolCallID: tc.ID}
		if offset+i >= maxDirectDelegates {
			results[i].Content = "Subagent limit reached. Continue in the parent agent."
			continue
		}
		var task struct {
			Role        string `json:"role"`
			Description string `json:"description"`
			Prompt      string `json:"prompt"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &task) != nil || strings.TrimSpace(task.Prompt) == "" || len(task.Prompt) > 16000 {
			results[i].Content = "Invalid delegation. Supply a self-contained prompt up to 16000 bytes."
			continue
		}
		title := strings.TrimSpace(task.Description)
		if title == "" {
			title = task.Prompt
		}
		kind := "Explore"
		worker := task.Role == "worker" && parent.canDelegate() && parent.Approval != ApprovalReadOnly
		if worker {
			if b.Broker == nil || parent.SessionID == "" || parent.TurnID == "" {
				results[i].Content = "Worker unavailable without parent approval and turn context."
				continue
			}
			// Workers share one approval channel and the parent's checkpoint.
			// Drain pending reads, then finish the worker before starting any
			// other task, so no one observes intermediate edits.
			wg.Wait()
			kind = "Worker"
		}
		if ctx.Err() != nil {
			break
		}
		if parent.guard != nil {
			if err := parent.guard.CheckRead(); err != nil {
				break
			}
		}
		// Some compatible servers reuse tool call IDs across completions.
		id := fmt.Sprintf("%s-%d", tc.ID, offset+i+1)
		publish(Event{Kind: EventSubagentUpdate, Subagent: &SubagentRun{
			ID: id, Title: truncatePreview(title, 96), Kind: kind, Status: "in_progress",
		}})
		run := func() {
			results[i].Content = b.runDirectDelegate(ctx, parent, apiKey, model, id, task.Prompt, worker, publish)
		}
		if worker {
			run()
		} else {
			wg.Go(run)
		}
	}
	wg.Wait()
	return results
}

func (b *OpenAICompatBackend) runDirectDelegate(ctx context.Context, parent TurnRequest, apiKey, model, id, prompt string, worker bool, emit func(Event)) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if parent.guard != nil {
		if err := parent.guard.CheckRoute(worker); err != nil {
			emit(Event{Kind: EventSubagentUpdate, Subagent: &SubagentRun{ID: id, Status: "cancelled", Result: "Subagent cancelled."}})
			return "Subagent cancelled."
		}
	}
	// Subagent inherits parent's frozen TurnGuard & VisibleAtAdmission upper
	// bound (can only narrow, never expand) with independent attempt checks and
	// MUST NOT reuse parent's DispatchBatch.
	childRoots := slices.Clone(parent.WorkspaceRoots)
	if parent.guard != nil && parent.guard.route.Scope.Captured {
		childRoots = parent.guard.route.Scope.VisibleWorkspaceRoots()
	}
	child := TurnRequest{
		Prompt: prompt, Model: model, Effort: parent.Effort, ServiceTier: parent.ServiceTier,
		WorkspaceRoots: childRoots, PrimaryRoot: parent.PrimaryRoot, ScopeRoot: parent.ScopeRoot,
		guard: parent.guard,
	}
	if worker {
		child.Mode, child.Approval = ModeAgent, parent.Approval
		child.SessionID, child.TurnID = parent.SessionID, parent.TurnID
	} else {
		child.Mode, child.Approval = ModeAsk, ApprovalReadOnly
		child.SessionID, child.TurnID = NewSessionID(), NewSessionID()
	}
	answer, err := b.runDirect(ctx, child, apiKey, model, true, func(ev Event) {
		switch ev.Kind {
		case EventUsage:
			// Charge the child usage but keep the parent's context window.
			ev.ContextUsed, ev.ContextWindow = 0, 0
			emit(ev)
		case EventToolStart, EventToolDone:
			if worker && !ev.ReadOnly {
				// Keep changes visible and distinguish reused tool IDs.
				ev.ToolCallID = id + "/" + ev.ToolCallID
				emit(ev)
			}
			if ev.Kind != EventToolStart {
				return
			}
			detail := truncatePreview(ev.DisplayVerb+" "+ev.Target, 96)
			emit(Event{Kind: EventSubagentUpdate, Subagent: &SubagentRun{ID: id, Status: "in_progress", Detail: detail}})
		}
	})
	status := "done"
	answer = strings.TrimSpace(answer)
	if parent.guard != nil && err == nil {
		var gErr error
		if worker {
			gErr = parent.guard.CheckRoute(true)
		} else {
			gErr = parent.guard.CheckTransport()
		}
		if gErr != nil {
			err = gErr
		}
	}
	switch {
	case ctx.Err() == context.Canceled || errors.Is(err, ErrSessionPolicyDrift) || errors.Is(err, ErrSessionReplaced) || errors.Is(err, ErrManagerClosed):
		status, answer = "cancelled", "Subagent cancelled."
	case ctx.Err() == context.DeadlineExceeded:
		status, answer = "failed", "Subagent timed out."
	case errors.Is(err, errWorkerOperation):
		status, answer = "failed", errWorkerOperation.Error()
	case err != nil || answer == "":
		status, answer = "failed", "Subagent failed to produce an answer."
	case len(answer) > 12000:
		answer = truncateUTF8Bytes(answer, 12000) + "…"
	}
	emit(Event{Kind: EventSubagentUpdate, Subagent: &SubagentRun{ID: id, Status: status, Result: truncatePreview(answer, 400)}})
	return answer
}
