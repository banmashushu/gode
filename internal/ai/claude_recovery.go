package ai

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// This is a synthetic continuation of the parent turn, not a replay of the
// original request. Do not interpolate untrusted tool output or file names.
const claudeRecoveryPrompt = `<gode-subagent-recovery>
A delegated task was interrupted or its final report was lost. This is the only automatic recovery attempt for this turn.
Check the existing task results and workspace state first. Resume only unfinished work from its last confirmed point, using the original scope and permissions. Never replay completed operations, retry denied actions or repeat a write with unknown outcome. If safe continuation is not possible, stop and explain.
Reply now in the user's language with the confirmed results, any remaining work and the reason for interruption. Do not leave the user waiting for another background report.
</gode-subagent-recovery>`

// Terminal events are held only until the reader decides whether the
// parent should continue. Everything else, including approvals, stays live.
type claudeAttempt struct {
	parser   *claudeStreamParser
	terminal []Event
	stop     string
}

func newClaudeAttempt(emit func(Event)) *claudeAttempt {
	a := &claudeAttempt{}
	a.parser = newClaudeStreamParser(func(e Event) {
		switch e.Kind {
		case EventDone, EventError:
			a.terminal = append(a.terminal, e)
			if e.Kind == EventDone {
				a.stop = e.StopReason
			}
		default:
			emit(e)
		}
	})
	return a
}

func (a *claudeAttempt) finish(emit func(Event), err error) error {
	for _, ev := range a.terminal {
		emit(ev)
	}
	return err
}

// A disconnect can occur after the task snapshot and before task_started
// binds the task to a tool call. Do not lose those agents or count them twice.
func (a *claudeAttempt) agents() map[string]SubagentRun {
	p := a.parser
	runs := maps.Clone(p.progress.agents)
	if p.background == nil {
		return runs
	}
	for _, t := range p.background.tasks {
		if t.Kind != "local_agent" && t.Kind != "remote_agent" {
			continue
		}
		id := cmp.Or(p.progress.byTask[t.ID], t.ToolID, t.ID)
		if _, exists := runs[id]; exists {
			continue
		}
		if runs == nil {
			runs = make(map[string]SubagentRun)
		}
		runs[id] = SubagentRun{ID: id, Title: t.Title, Status: t.Status}
	}
	return runs
}

func (a *claudeAttempt) stopped() bool {
	switch a.stop {
	case "cancelled", "canceled", "stopped", "aborted", "user_interrupt":
		return true
	}
	if perms := a.parser.permissions; perms != nil {
		if perms.denied {
			return true
		}
		for _, pending := range perms.requests {
			if pending != nil {
				return true
			}
		}
	}
	for _, r := range a.agents() {
		if r.Status == "cancelled" && !(a.parser.systemKilled && a.parser.progress.killed[r.ID]) {
			return true
		}
	}
	return false
}

func (a *claudeAttempt) interruption(err error) string {
	p := a.parser
	agents := a.agents()
	if len(agents) == 0 {
		return ""
	}
	switch {
	case p.turnLimit:
		return claudeTurnLimitReason
	case errors.Is(err, errClaudeNoSummary):
		return "子代理结束后没有收到汇总"
	case errors.Is(err, errClaudeBackgroundDisconnected):
		return "Claude Code 连接中断"
	case a.stop == "interrupted":
		return "Claude Code 报告执行中断"
	}
	// Never replay a refusal, an exhausted budget or an ordinary provider error.
	if p.sawError || (a.stop != "" && a.stop != "end_turn" && a.stop != "stop") {
		return ""
	}
	for _, r := range agents {
		switch r.Status {
		case "cancelled":
			if p.systemKilled && p.progress.killed[r.ID] {
				return "Claude Code 系统终止了子代理"
			}
		case "interrupted":
			if r.Detail == claudeTurnLimitReason {
				return claudeTurnLimitReason
			}
			return "Claude Code 报告子代理中断"
		case "in_progress", "pending":
			if !p.sawDone {
				return "Claude Code 在子代理完成前断开"
			}
			return "本轮结束时子代理没有返回完成状态"
		}
	}
	if p.answer.last == nil || p.answer.firstText == 0 || strings.TrimSpace(p.answer.last.text.String()) == "" {
		return "子代理执行后没有收到主 Agent 的回复"
	}
	return ""
}

func (b *ClaudeCLIBackend) runPersistentTurn(ctx context.Context, bin string, req TurnRequest, emit func(Event)) error {
	priorSteps, priorIntro := latestHistoryPlan(req.History)
	if !req.canDelegate() {
		parser := newClaudeStreamParser(emit)
		parser.seedPlan(priorSteps, priorIntro)
		return b.runPersistentAttempt(ctx, bin, req, parser, false)
	}
	first := newClaudeAttempt(emit)
	first.parser.seedPlan(priorSteps, priorIntro)
	err := b.runPersistentAttempt(ctx, bin, req, first.parser, false)
	reason := first.interruption(err)
	if reason == "" || ctx.Err() != nil || errors.Is(err, context.Canceled) || first.stopped() {
		return first.finish(emit, err)
	}
	sid := cmp.Or(first.parser.lastSessionID, req.CLISessionID)
	if sid == "" || req.ForkCLISession && sid == req.CLISessionID {
		return first.summarize(emit, nil, reason, "无法确认原会话，未自动重试")
	}
	req.CLISessionID, req.ForkCLISession = sid, false
	emit(Event{Kind: EventAgentRecovery, Text: reason})
	second := newClaudeAttempt(emit)
	if curSteps := first.parser.currentPlanSteps(); len(curSteps) > 0 {
		second.parser.syncTodoSteps(curSteps)
		second.parser.planIntro = first.parser.planIntro
	} else {
		second.parser.seedPlan(priorSteps, priorIntro)
	}
	second.parser.answer.sequence = first.parser.answer.sequence
	second.parser.answer.byUUID = first.parser.answer.byUUID
	second.parser.lastCost = first.parser.lastCost
	err = b.runPersistentAttempt(ctx, bin, req, second.parser, true)
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || second.stopped() {
		return second.finish(emit, err)
	}
	if err == nil && second.parser.sawDone && second.parser.answer.last != nil && second.parser.answer.firstText != 0 && second.interruption(nil) == "" {
		return second.finish(emit, nil)
	}
	return first.summarize(emit, second, reason, "主 Agent 已尝试恢复一次，未能完成")
}

func (a *claudeAttempt) summarize(emit func(Event), retry *claudeAttempt, reason, note string) error {
	runs := a.agents()
	seq := a.parser.answer.sequence
	if retry != nil {
		seq = retry.parser.answer.sequence
		for id, r := range retry.agents() {
			runs[id] = r
		}
	}
	var done, unfinished []string
	for _, r := range runs {
		title := cmp.Or(r.Title, r.Kind, "子代理")
		title = "`" + strings.ReplaceAll(strings.Join(strings.Fields(title), " "), "`", "'") + "`"
		if r.Status == "done" {
			done = append(done, title)
		} else {
			unfinished = append(unfinished, title)
		}
	}
	slices.Sort(done)
	slices.Sort(unfinished)
	summary := fmt.Sprintf("**子代理执行小结**\n\n%s。%s。\n\n- 已完成：%s\n- 未完成或尚未确认：%s", reason, note, cmp.Or(strings.Join(done, "、"), "暂无已确认结果"), cmp.Or(strings.Join(unfinished, "、"), "最终汇总"))
	emit(Event{Kind: EventTextDelta, Text: summary, textBlock: seq + 1, textSnapshot: summary})
	emit(Event{Kind: EventDone, StopReason: "interrupted"})
	return errors.New("请核对未完成项后继续，Gode 不会再次自动重试。")
}
