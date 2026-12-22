package ai

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"time"
)

// Keep the scheduling schema out of ordinary conversations. A draft or a
// recent scheduling question also covers short follow-ups like "at nine".
func (r TurnRequest) wantsSchedule() bool {
	matches := func(text string) bool {
		text = strings.ToLower(text)
		for _, word := range []string{"定时", "周期性", "计划任务", "定期", "每天", "每日", "每周", "每星期", "每个工作日", "每月", "提醒", "稍后执行", "schedule", "recurring", "cron", "remind", "every day", "every week", "daily", "weekly", "tomorrow at", "明天上午", "明天晚上", "明天下午"} {
			if strings.Contains(text, word) {
				return true
			}
		}
		return false
	}
	if matches(r.Prompt) {
		return true
	}
	for i := len(r.History) - 1; i >= 0 && i >= len(r.History)-2; i-- {
		m := r.History[i]
		if m.ScheduleProposal != nil || m.Role == "user" && matches(m.Text) {
			return true
		}
	}
	return false
}

// Leave response style, native skills, hooks and agent choice to Claude.
// Only add Gode's actual editor constraints and capabilities.
func claudeInstructions(req TurnRequest) string {
	if req.DisableTools || req.interactiveAt.IsZero() || req.schedulePermission != "" {
		return buildGodeSystemPrompt(req)
	}
	var sb strings.Builder
	sb.WriteString(req.chatFenceInstructions())
	if req.wantsSchedule() {
		sb.WriteString(req.scheduleInstructions())
	}
	if len(req.WorkspaceRoots) > 1 || req.ScopeRoot != "" || req.ActiveFile != "" {
		appendWorkspaceContext(&sb, req)
	}
	switch req.Mode {
	case ModeAsk:
		sb.WriteString("Answer the question without modifying files or running mutating commands.")
	case ModePlan:
		sb.WriteString("Plan only. Do not modify files or run mutating commands. For any multi-step investigation or plan (2+ tool calls/steps, including checking Slack/Jira/logs/docs or verifying code), call mcp__gode__update_plan IN PARALLEL with your very first tool call with a concise 1-sentence intro (in the user's language) and 2-5 short imperative items (marking the first item in_progress), send {\"advance\": true} alongside the tool call starting each next step, and BEFORE writing your final response call mcp__gode__update_plan (e.g. {\"done\": [...]} or {\"advance\": true}) to mark every completed item done (fall back to TaskCreate/TaskUpdate only if unavailable), then present a clear structured Markdown implementation plan.")
	default:
		sb.WriteString("Use Gode MCP for edits to preserve unsaved buffers and checkpoint undo. Do not use shell redirection for file edits.")
	}
	if req.canDelegate() {
		sb.WriteString(" For any request that edits files or runs more than one tool/command (investigations, deployments, Slack/Jira/log checks, doc comparisons, drafting specs/plans, or implementing and testing code), call mcp__gode__update_plan IN PARALLEL with your very first tool call with a concise 1-sentence intro (in the user's language) and 2-5 short imperative items (marking the first active item in_progress), send {\"advance\": true} (or {\"done\": [...], \"start\": N}) alongside the tool call starting each next step, and BEFORE writing your final response call mcp__gode__update_plan (e.g. {\"done\": [...]} or {\"advance\": true}) to mark every completed item done so finished steps never remain incomplete (fall back to TaskCreate/TaskUpdate only if unavailable). Use relevant skills and delegate independent work when useful or requested. Prefer matching project agents; gode-research can investigate.")
		if req.Approval != ApprovalReadOnly {
			sb.WriteString(" Assign disjoint files to editing agents; gode-worker edits through Gode.")
		}
		sb.WriteString(" Verify delegated results before reporting.")
	}
	if req.Mode == ModeAgent && req.wantsPlanProposal() {
		sb.WriteString(" ")
		sb.WriteString(planProposalInstructions())
	}
	return strings.TrimSpace(sb.String())
}

func (b *ClaudeCLIBackend) withPromptRefresh(ctx context.Context, bin string, req TurnRequest, args []string) []string {
	if req.CLISessionID != "" && req.CLISessionEpoch == req.ContextEpoch && !req.interactiveAt.IsZero() && req.schedulePermission == "" && !req.DisableTools && b.BinaryPath == "" && b.supportsPromptRefresh(ctx, bin) {
		return append(args, "--system-prompt-snapshot", "off")
	}
	return args
}

// Older Claude versions reject --system-prompt-snapshot. Check once per
// backend, only when resuming a conversation with changing IDE context.
// Canceled probes do not poison the cached result.
func (b *ClaudeCLIBackend) supportsPromptRefresh(ctx context.Context, bin string) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	b.promptProbeMu.Lock()
	defer b.promptProbeMu.Unlock()
	if b.promptProbed {
		return b.refreshPrompt
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probe, bin, "--help").Output()
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	b.refreshPrompt = err == nil && bytes.Contains(out, []byte("--system-prompt-snapshot"))
	b.promptProbed = true
	return b.refreshPrompt
}
