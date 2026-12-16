package ai

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// This bounds only the quiet gap between the last terminal notification
// and the next automatic Claude turn, never the task or the response itself.
const claudeResumeGrace = 15 * time.Second

var errClaudeNoSummary = errors.New("后台任务已结束，未收到 Claude 的后续汇总。可继续追问。")
var errClaudeBackgroundDisconnected = errors.New("Claude Code 连接已断开，无法确认后台任务是否完成")

// A persistent stream can return several results for one user message.
// Each background job may wake Claude for a continuation after end_turn.
// This state belongs to one parser and is never shared between sessions.
type claudeBackground struct {
	tasks          []BackgroundTask
	awaitingResume bool // a notification can arrive before the initial result
	paused         bool // an interim result arrived, but its continuation has not started
}

func (b *claudeBackground) running() bool {
	return slices.ContainsFunc(b.tasks, func(t BackgroundTask) bool { return t.Status == "in_progress" })
}

func (b *claudeBackground) resume() {
	if b == nil || !b.paused {
		return
	}
	b.paused = false
	b.awaitingResume = false
}

func (p *claudeStreamParser) holdBackgroundResult(reason string) bool {
	b := p.background
	if b == nil || (reason != "" && reason != "end_turn") {
		return false
	}
	if !b.running() && (!b.awaitingResume || b.paused) {
		return false
	}
	b.paused, b.awaitingResume = true, false
	// Keep the same permissions and turn, but reconcile the continuation
	// separately so a result-only envelope cannot replace earlier prose.
	p.answer = claudeAnswer{sequence: p.answer.sequence, byUUID: p.answer.byUUID}
	return true
}

func (p *claudeStreamParser) publishBackground() {
	p.emit(Event{Kind: EventBackgroundUpdate, BackgroundTasks: slices.Clone(p.background.tasks)})
}

func (p *claudeStreamParser) trackBackground(ev claudeTaskEvent, start bool) {
	b := p.background
	if b == nil || (ev.TaskID == "" && ev.ToolID == "" && ev.RunID == "") {
		return
	}
	// Do not wait for watch/monitor services or ordinary foreground tools.
	switch ev.TaskType {
	case "local_agent", "remote_agent", "local_bash", "":
	default:
		return
	}
	idx := slices.IndexFunc(b.tasks, func(t BackgroundTask) bool {
		if ev.TaskID != "" {
			return t.ID == ev.TaskID
		}
		if ev.RunID != "" && t.runID != "" {
			return t.runID == ev.RunID
		}
		return ev.ToolID != "" && t.ToolID == ev.ToolID
	})
	if idx < 0 {
		if !start || ev.TaskID == "" || ev.TaskType == "" {
			return
		}
		idx = len(b.tasks)
		b.tasks = append(b.tasks, BackgroundTask{})
	}
	task := &b.tasks[idx]
	old := *task
	if task.runID != "" && ev.RunID != "" && task.runID != ev.RunID {
		// A resumed agent may reuse its task ID. Late notifications from
		// the old run must never finish the new one.
		if p.progress.taskRun[task.ID] != ev.RunID {
			return
		}
		*task = BackgroundTask{Kind: task.Kind, Title: cmp.Or(ev.Description, task.Title)}
	}
	task.ID = cmp.Or(ev.TaskID, task.ID)
	task.ToolID = cmp.Or(ev.ToolID, task.ToolID)
	task.Kind = cmp.Or(ev.TaskType, task.Kind)
	task.runID = cmp.Or(ev.RunID, task.runID)
	task.Title = truncatePreview(cmp.Or(ev.Patch.Description, task.Title, ev.Description), 140)
	if task.Status == "" {
		task.Status = "in_progress"
	}
	status := claudeTaskStatus(cmp.Or(ev.Status, ev.Patch.Status))
	terminal := status == "done" || status == "failed" || status == "cancelled" || status == "interrupted"
	if task.Status == "in_progress" || task.Status == "interrupted" && terminal {
		if terminal {
			task.Status = status
			b.awaitingResume = true
		}
		task.Detail = truncatePreview(cmp.Or(ev.Summary, ev.Patch.Error, ev.LastTool, task.Detail), 240)
	} else if status == task.Status && ev.Summary != "" {
		task.Detail = truncatePreview(ev.Summary, 240)
	}
	if old != *task {
		p.publishBackground()
	}
}

func (p *claudeStreamParser) backgroundSnapshot(tasks []claudeTaskEvent) {
	if p.background == nil || tasks == nil {
		return
	}
	for _, t := range tasks {
		// Apply explicit terminal states to the agent and task together.
		t.Background = true
		p.applyClaudeProgress("task_updated", t)
	}
	// A disappearing task without a terminal notification is unconfirmed.
	// Never turn an empty snapshot into a successful exit code.
	changed := false
	for i, t := range p.background.tasks {
		if t.Status == "in_progress" && !slices.ContainsFunc(tasks, func(v claudeTaskEvent) bool { return v.TaskID == t.ID }) {
			p.background.tasks[i].Status = "interrupted"
			// The snapshot may precede both the first result and the real
			// terminal notification. Give Claude the same bounded grace period.
			p.background.awaitingResume = true
			changed = true
		}
	}
	if changed {
		p.publishBackground()
	}
}

// Older CLI builds may only send the tool's structured async result.
func (p *claudeStreamParser) backgroundLaunch(id string, st claudeToolState, raw json.RawMessage) {
	if p.background == nil || len(raw) == 0 {
		return
	}
	var result struct {
		BackgroundTaskID, AgentID, TaskID, Status, Description string
		IsAsync                                                bool
	}
	if json.Unmarshal(raw, &result) != nil {
		return
	}
	ev := claudeTaskEvent{ToolID: id, Description: result.Description}
	switch st.name {
	case "Bash":
		ev.TaskID, ev.TaskType = result.BackgroundTaskID, "local_bash"
	case "Agent", "Task":
		if !result.IsAsync && result.Status != "async_launched" && result.Status != "remote_launched" {
			return
		}
		ev.TaskID, ev.TaskType = cmp.Or(result.AgentID, result.TaskID), "local_agent"
	default:
		return
	}
	if ev.TaskID == "" {
		return
	}
	if ev.Description == "" {
		var args struct{ Description string }
		_ = json.Unmarshal([]byte(st.inputJSON), &args)
		ev.Description = args.Description
	}
	p.trackBackground(ev, true)
}
