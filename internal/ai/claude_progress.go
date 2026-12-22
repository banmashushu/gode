package ai

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Claude has two independent kinds of task identifiers. The Agent tool's
// runtime tasks produce lifecycle notifications. TaskCreate/TaskUpdate
// instead edit a numbered checklist, and their changes need a tool result.
type claudeProgress struct {
	agents        map[string]SubagentRun
	background    map[string]bool
	killed        map[string]bool
	byRun, byTask map[string]string
	taskRun       map[string]string // task ID -> latest provider run
	retiredRuns   map[string]bool   // a delayed event must never roll a task back
	plan          []claudePlanTask
}

const claudeTurnLimitReason = "Claude Code 报告已达到执行轮数上限"

func claudeTaskStatus(status string) string {
	switch status {
	case "stopped", "killed", "denied", "rejected", "permission_denied":
		return "cancelled"
	case "max_turns", "error_max_turns", "timed_out", "timeout":
		return "interrupted"
	default:
		return NormalizePlanStepStatus(status)
	}
}

// A "killed" notification alone does not identify who stopped a child.
// The final result can disambiguate a system termination from a user stop.
func (c *claudeProgress) agentStatus(id, status string) string {
	if status == "killed" {
		if c.killed == nil {
			c.killed = make(map[string]bool)
		}
		c.killed[id] = true
	}
	return claudeTaskStatus(status)
}

// Short child operations can complete between two progress heartbeats.
// Surface the tool name on that child's row without copying its arguments,
// response, internal checklist or reasoning into the parent transcript.
func (p *claudeStreamParser) childToolActivity(parent, agentID string, raw json.RawMessage) {
	id := cmp.Or(p.progress.byTask[agentID], parent)
	run, ok := p.progress.agents[id]
	if !ok || run.Status != "in_progress" {
		return
	}
	var msg struct{ Content []struct{ Type, Name string } }
	if json.Unmarshal(raw, &msg) != nil {
		return
	}
	for _, blk := range msg.Content {
		if blk.Type != "tool_use" || blk.Name == "" || IsPlanToolName(blk.Name) || strings.HasPrefix(blk.Name, "Task") {
			continue
		}
		run.Detail = truncatePreview(blk.Name, 80)
		p.emitClaudeAgent(run)
	}
}

func (p *claudeStreamParser) emitClaudeAgent(run SubagentRun) {
	if run.ID == "" {
		return
	}
	if p.progress.agents == nil {
		p.progress.agents = make(map[string]SubagentRun)
	}
	old, exists := p.progress.agents[run.ID]
	confirmed := confirmsInterruption(old.Status, run.Status)
	if run.replacesID == "" && exists && (old == run || !confirmed && old.Status != "in_progress" && old.Status != run.Status) {
		return
	}
	// Replacement is a one-shot instruction, not part of later heartbeats.
	stored := run
	stored.replacesID = ""
	p.progress.agents[run.ID] = stored
	p.emit(Event{Kind: EventSubagentUpdate, Subagent: &run})
}

func (c *claudeProgress) markBackground(id string) {
	if c.background == nil {
		c.background = make(map[string]bool)
	}
	c.background[id] = true
}

func (p *claudeStreamParser) startClaudeAgent(id, input string) {
	var args struct {
		Description string
		Kind        string `json:"subagent_type"`
		Background  bool   `json:"run_in_background"`
	}
	_ = json.Unmarshal([]byte(input), &args)
	if args.Background {
		p.progress.markBackground(id)
	}
	run := p.progress.agents[id]
	run.ID, run.Status = id, "in_progress"
	run.Title = truncatePreview(cmp.Or(args.Description, run.Title), 180)
	run.Kind = cmp.Or(args.Kind, run.Kind)
	p.emitClaudeAgent(run)
}

// Keep the agent's answer only. The envelope also contains its input
// prompt, usage, workspace metadata and potentially private content.
func claudeAgentAnswer(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var content []struct{ Type, Text string }
	if json.Unmarshal(raw, &content) != nil {
		return ""
	}
	var parts []string
	for _, block := range content {
		if block.Type == "text" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func (p *claudeStreamParser) finishClaudeAgent(id string, content, raw json.RawMessage, failed bool) {
	var result struct {
		Status, AgentID, TaskID string
		Content                 json.RawMessage
		IsAsync                 bool
	}
	_ = json.Unmarshal(raw, &result)
	run := p.progress.agents[id]
	status := p.progress.agentStatus(id, result.Status)
	if result.Status == "max_turns" || result.Status == "error_max_turns" {
		run.Detail = claudeTurnLimitReason
	}
	if failed && status != "cancelled" && status != "interrupted" {
		status = "failed"
	}
	switch {
	case status == "cancelled" || status == "interrupted" || status == "failed":
		run.Status = status
		p.trackBackground(claudeTaskEvent{ToolID: id, Status: status}, false)
	case result.IsAsync || result.Status == "async_launched" || result.Status == "remote_launched" || (p.progress.background[id] && result.Status != "completed"):
		// A successful launch does not mean that the worker finished.
		p.progress.bindTask(id, cmp.Or(result.AgentID, result.TaskID), "")
		return
	default:
		run.Status = "done"
		if result.Content != nil {
			content = result.Content
		}
	}
	run.Result = truncatePreview(claudeAgentAnswer(content), 1200)
	p.emitClaudeAgent(run)
}

// Only task_started can supersede an active run. Select it before updating
// either the background strip or the child list, even if the previous
// notification has not yet arrived. Return the superseded agent ID.
func (c *claudeProgress) startRun(taskID, runID string) string {
	if taskID == "" || runID == "" || c.taskRun[taskID] == runID {
		return ""
	}
	if c.taskRun == nil {
		c.taskRun = make(map[string]string)
	}
	old := c.taskRun[taskID]
	c.taskRun[taskID] = runID
	if old == "" {
		return ""
	}
	if c.retiredRuns == nil {
		c.retiredRuns = make(map[string]bool)
	}
	c.retiredRuns[old] = true
	// A new async launch may already have changed byTask. Only the old
	// run's own binding still identifies the row to retire.
	agent := c.byRun[old]
	delete(c.byRun, old)
	return agent
}

func (c *claudeProgress) bindTask(id, taskID, runID string) {
	if c.byTask == nil {
		c.byTask = make(map[string]string)
		c.byRun = make(map[string]string)
	}
	if taskID != "" {
		c.byTask[taskID] = id
	}
	if runID != "" {
		c.byRun[runID] = id
	}
}

type claudeTaskEvent struct {
	TaskID                       string `json:"task_id"`
	RunID                        string `json:"run_id"`
	ToolID                       string `json:"tool_use_id"`
	Parent                       string `json:"parent_tool_use_id"`
	TaskType                     string `json:"task_type"`
	AgentType                    string `json:"subagent_type"`
	Background                   bool   `json:"is_backgrounded"`
	LastTool                     string `json:"last_tool_name"`
	Tool                         string `json:"tool_name"`
	Status, Description, Summary string
	Ambient                      bool
	Patch                        struct {
		Status, Description, Error string
		Background                 bool `json:"is_backgrounded"`
	}
}

func (p *claudeStreamParser) handleClaudeProgress(kind, line string) {
	var ev claudeTaskEvent
	if json.Unmarshal([]byte(line), &ev) == nil {
		p.applyClaudeProgress(kind, ev)
	}
}

func (p *claudeStreamParser) applyClaudeProgress(kind string, ev claudeTaskEvent) {
	c := &p.progress
	// Task IDs can be reused when Claude resumes a child. Filter late
	// updates before either the transcript or the activity strip sees them.
	if ev.Ambient || c.retiredRuns[ev.RunID] {
		return
	}
	var replacesID string
	if kind == "task_started" {
		replacesID = c.startRun(ev.TaskID, ev.RunID)
		// The launch result can precede task_started. Use its binding for
		// both the background strip and the agent if the tool ID is omitted.
		if launch := c.byTask[ev.TaskID]; ev.ToolID == "" && c.agents[launch].Status == "in_progress" {
			ev.ToolID = launch
		}
	}
	if active := c.taskRun[ev.TaskID]; active != "" && ev.RunID != "" && ev.RunID != active {
		return
	}
	if active := c.byTask[ev.TaskID]; kind != "task_started" && ev.RunID == "" && active != "" && ev.ToolID != "" && active != ev.ToolID {
		return
	}
	if kind == "tool_progress" {
		if run, ok := c.agents[ev.Parent]; ok && run.Status == "in_progress" && ev.Tool != "" {
			run.Detail = ev.Tool
			p.emitClaudeAgent(run)
		}
		return
	}
	p.trackBackground(ev, ev.Background || ev.Patch.Background)
	// Shell, watch and MCP tasks also use these notifications. Require a
	// known Agent tool call or explicit agent metadata before showing a row.
	if ev.TaskType != "" && ev.TaskType != "local_agent" && ev.TaskType != "remote_agent" {
		return
	}
	id := cmp.Or(c.byRun[ev.RunID], ev.ToolID)
	if kind == "task_started" {
		// Resuming a task can create a new run under the same task_id.
		id = cmp.Or(id, ev.RunID, ev.TaskID)
		if id == "" {
			return
		}
		if _, ok := c.agents[id]; !ok && ev.TaskType == "" && ev.AgentType == "" {
			return
		}
		if old := c.byTask[ev.TaskID]; replacesID == "" && old != id && c.agents[old].Status == "interrupted" {
			replacesID = old
		}
		if old := replacesID; old != "" {
			// A delayed async launch reply carries a task ID, but no run
			// ID. Retire the old tool too so it cannot reclaim the binding.
			if tool, ok := p.startedTools[old]; ok && old != id {
				tool.finished = true
				p.startedTools[old] = tool
			}
			delete(c.agents, old)
			delete(c.killed, old)
			delete(c.background, old)
		}
		c.bindTask(id, ev.TaskID, ev.RunID)
	} else {
		id = cmp.Or(id, c.byTask[ev.TaskID])
	}
	run, ok := c.agents[id]
	if !ok && kind != "task_started" {
		return
	}
	if ok && run.Status != "in_progress" {
		confirmed := confirmsInterruption(run.Status, claudeTaskStatus(cmp.Or(ev.Status, ev.Patch.Status)))
		if !confirmed && (kind != "task_notification" || run.Result != "" && run.Status != "interrupted") {
			return
		}
		if confirmed {
			run.Detail, run.Result = "", ""
		}
	}
	switch kind {
	case "task_started":
		run.replacesID = replacesID
		run.ID, run.Status = id, "in_progress"
		run.Kind = cmp.Or(run.Kind, ev.AgentType)
		run.Title = truncatePreview(cmp.Or(run.Title, ev.Description), 180)
	case "task_progress":
		run.Detail = truncatePreview(cmp.Or(ev.Summary, ev.LastTool, ev.Description, run.Detail), 200)
	case "task_updated", "task_notification":
		raw := cmp.Or(ev.Status, ev.Patch.Status)
		if raw == "max_turns" || raw == "error_max_turns" {
			run.Detail = claudeTurnLimitReason
		}
		switch status := c.agentStatus(id, raw); status {
		case "done", "failed", "cancelled", "interrupted":
			run.Status = status
		}
		if run.Status != "in_progress" {
			run.Result = truncatePreview(cmp.Or(ev.Summary, ev.Patch.Error), 1200)
		}
		if ev.Patch.Description != "" {
			run.Title = truncatePreview(ev.Patch.Description, 180)
		}
	default:
		return
	}
	if ev.Background || ev.Patch.Background {
		c.markBackground(id)
	}
	p.emitClaudeAgent(run)
}

type claudePlanTask struct {
	ID         string `json:"id"`
	Subject    string `json:"subject"`
	Title      string `json:"title"`
	ActiveForm string `json:"activeForm"`
	Status     string `json:"status"`
}

func (t claudePlanTask) label() string {
	return cmp.Or(strings.TrimSpace(t.Subject), strings.TrimSpace(t.Title), strings.TrimSpace(t.ActiveForm))
}

type claudePlanResult struct {
	Task              claudePlanTask      `json:"task"`
	Tasks             []claudePlanTask    `json:"tasks"`
	TaskID            string              `json:"taskId"`
	TaskIDSnake       string              `json:"task_id"`
	Error             string              `json:"error"`
	Success           *bool               `json:"success"`
	StatusChange      struct{ To string } `json:"statusChange"`
	StatusChangeSnake struct{ To string } `json:"status_change"`
}

func (r claudePlanResult) taskID() string {
	return cmp.Or(r.TaskID, r.TaskIDSnake, r.Task.ID)
}

func (r claudePlanResult) statusTo() string {
	return cmp.Or(r.StatusChange.To, r.StatusChangeSnake.To, r.Task.Status)
}

// Older CLI versions may expose only the human-readable tool result.
var claudeCreatedTask = regexp.MustCompile(`(?i)\bTask #?([A-Za-z0-9._-]+)\s+created\b`)
var claudeListedTask = regexp.MustCompile(`(?m)^#([0-9]+) \[(pending|in_progress|completed)\] (.+)$`)

func (p *claudeStreamParser) currentPlanSteps() []PlanStep {
	if len(p.progress.plan) == 0 {
		return nil
	}
	steps := make([]PlanStep, 0, len(p.progress.plan))
	for _, task := range p.progress.plan {
		if strings.TrimSpace(task.Subject) != "" {
			steps = append(steps, PlanStep{Title: task.Subject, Status: NormalizePlanStepStatus(task.Status)})
		}
	}
	return steps
}

func (p *claudeStreamParser) seedPlan(steps []PlanStep, intro string) {
	p.seedPlanSteps = slices.Clone(steps)
	p.seedPlanIntro = strings.TrimSpace(intro)
}

func (p *claudeStreamParser) syncTodoSteps(steps []PlanStep) {
	tasks := make([]claudePlanTask, 0, len(steps))
	for i, s := range steps {
		tasks = append(tasks, claudePlanTask{
			ID:      strconv.Itoa(i + 1),
			Subject: s.Title,
			Status:  s.Status,
		})
	}
	p.progress.plan = tasks
}

func (p *claudeStreamParser) updateClaudePlan(st claudeToolState, text string, response claudePlanResult) {
	var args struct {
		TaskID          string `json:"taskId"`
		TaskIDSnake     string `json:"task_id"`
		Subject         string `json:"subject"`
		Title           string `json:"title"`
		ActiveForm      string `json:"activeForm"`
		ActiveFormSnake string `json:"active_form"`
		Status          string `json:"status"`
	}
	_ = json.Unmarshal([]byte(st.inputJSON), &args)
	argTaskID := cmp.Or(args.TaskID, args.TaskIDSnake)
	argSubject := cmp.Or(strings.TrimSpace(args.Subject), strings.TrimSpace(args.Title), strings.TrimSpace(args.ActiveForm), strings.TrimSpace(args.ActiveFormSnake))

	tasks := p.progress.plan
	if st.name == "TaskList" {
		if response.Tasks == nil {
			for _, m := range claudeListedTask.FindAllStringSubmatch(text, -1) {
				response.Tasks = append(response.Tasks, claudePlanTask{ID: m[1], Subject: m[3], Status: m[2]})
			}
			if response.Tasks == nil {
				return
			}
		}
		normalized := make([]claudePlanTask, 0, len(response.Tasks))
		for _, t := range response.Tasks {
			t.Subject = t.label()
			normalized = append(normalized, claudePlanTask{ID: t.ID, Subject: t.Subject, Status: t.Status})
		}
		p.seedPlanSteps, p.seedPlanIntro = nil, ""
		if slices.Equal(tasks, normalized) {
			return
		}
		tasks = normalized
	} else {
		task := claudePlanTask{
			ID:      response.Task.ID,
			Subject: response.Task.label(),
			Status:  response.Task.Status,
		}
		switch st.name {
		case "TaskCreate":
			p.seedPlanSteps, p.seedPlanIntro = nil, ""
			if task.ID == "" {
				task.ID = cmp.Or(response.TaskID, response.TaskIDSnake)
			}
			if task.ID == "" {
				if m := claudeCreatedTask.FindStringSubmatch(strings.TrimSpace(text)); m != nil {
					task.ID = m[1]
				}
			}
			task.Subject = cmp.Or(task.Subject, argSubject)
			task.Status = cmp.Or(task.Status, "pending")
		case "TaskUpdate":
			resID := cmp.Or(response.TaskID, response.TaskIDSnake)
			if resID != "" && argTaskID != "" && argTaskID != resID {
				return
			}
			task.ID = cmp.Or(resID, argTaskID, task.ID)
			task.Subject = cmp.Or(argSubject, task.Subject)
			task.Status = cmp.Or(response.statusTo(), args.Status)
			if len(tasks) == 0 && len(p.seedPlanSteps) > 0 && task.ID != "" {
				seeded := make([]claudePlanTask, 0, len(p.seedPlanSteps))
				for i, s := range p.seedPlanSteps {
					seeded = append(seeded, claudePlanTask{
						ID:      strconv.Itoa(i + 1),
						Subject: s.Title,
						Status:  s.Status,
					})
				}
				if slices.IndexFunc(seeded, func(t claudePlanTask) bool { return t.ID == task.ID }) >= 0 {
					tasks = seeded
					if p.planIntro == "" {
						p.planIntro = p.seedPlanIntro
					}
					p.seedPlanSteps, p.seedPlanIntro = nil, ""
				}
			}
		case "TaskGet":
			task.ID = cmp.Or(task.ID, response.taskID(), argTaskID)
		}
		if task.ID == "" {
			return
		}
		idx := slices.IndexFunc(tasks, func(t claudePlanTask) bool { return t.ID == task.ID })
		switch {
		case task.Status == "deleted":
			if idx < 0 {
				return
			}
			tasks = slices.Delete(tasks, idx, idx+1)
		case idx < 0:
			if strings.TrimSpace(task.Subject) == "" {
				return
			}
			tasks = append(tasks, task)
		default:
			task.Subject = cmp.Or(task.Subject, tasks[idx].Subject)
			task.Status = cmp.Or(task.Status, tasks[idx].Status)
			if task == tasks[idx] {
				return
			}
			tasks[idx] = task
		}
	}
	p.progress.plan = tasks
	steps := make([]PlanStep, 0, len(tasks))
	for _, task := range tasks {
		if task.ID != "" && strings.TrimSpace(task.Subject) != "" {
			steps = append(steps, PlanStep{Title: task.Subject, Status: NormalizePlanStepStatus(task.Status)})
		}
	}
	p.emit(Event{Kind: EventPlanUpdate, PlanSteps: steps, PlanIntro: p.planIntro})
}
