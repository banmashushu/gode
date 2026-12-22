package ui

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/theme"
)

func scheduleErrorText(err error) string {
	return ai.ScheduleErrorText(err, UILocale() == "en")
}

const scheduleTimeLayout = "2006-01-02 15:04"

type scheduleWorktreeFallback struct {
	transcriptID string
	run          ai.ScheduledRun
	sourceRoot   string
	prompt       string
}

type aiScheduleView struct {
	answer               string
	retentionEdit        bool
	retentionDraft       int
	page                 string // default is the task list
	retentionDays        int
	foreignTranscript    bool
	transcriptScroll     aiStreamScroll
	tasks                []ai.ScheduledTask
	runs                 []ai.ScheduledRun
	running              []ai.ScheduledRun
	form                 ai.ScheduledTask
	firstAt              string
	settingsOpen         bool
	settingsPicker       string
	settingsScroll       ui.ScrollState
	historyID            string // empty includes all tasks, including deleted tasks
	historyLimit         int
	transcriptID         string
	transcriptRun        ai.ScheduledRun
	transcriptSourceRoot string
	transcriptReturnPage string
	followUpInput        string
	followUpComposer     ui.Handle
	loadingRun           string
	continuingRun        string
	requestSeq           uint64
	confirmID            string
	message              string
	readError            string
	worktreeFallback     *scheduleWorktreeFallback
	scroll               ui.ScrollState
}

func (a *App) showSchedulePage(page string) {
	s := &a.ai.schedules
	if page != "transcript" {
		s.followUpInput = ""
	}
	s.page = page
	s.retentionEdit = false
	s.message = ""
	s.worktreeFallback = nil
	s.confirmID = ""
	s.loadingRun = ""
	s.continuingRun = ""
	s.requestSeq++
	s.historyLimit = 50
	s.scroll = ui.ScrollState{}
}

func (a *App) leaveSchedulePage() {
	switch a.ai.schedules.page {
	case "form", "history", "running":
		a.showSchedulePage("")
	case "transcript":
		switch a.ai.schedules.transcriptReturnPage {
		case "list":
			a.showSchedulePage("")
		case "running":
			a.showSchedulePage("running")
		default:
			a.showSchedulePage("history")
		}
	default:
		a.ai.popover = ""
	}
}

func (a *App) pendingScheduleApproval() (ai.ScheduledRun, *ai.PendingApproval) {
	for _, run := range a.ai.schedules.running {
		if run.SessionID != "" {
			if approval := a.ai.mgr.PendingApproval(run.SessionID); approval != nil {
				return run, approval
			}
		}
	}
	return ai.ScheduledRun{}, nil
}

func (a *App) notifyScheduleApproval() {
	s := a.schedules
	if s == nil || a.ai.mgr == nil {
		return
	}
	run, pending := a.pendingScheduleApproval()
	if pending == nil {
		s.approvalID = ""
		return
	}
	if s.approvalID == pending.ID {
		return
	}
	s.approvalID = pending.ID
	a.pendingToasts = append(a.pendingToasts, ui.Toast{
		Title: a.tr("定时任务等待审批", "Scheduled task needs approval"), Description: run.TaskName, Type: "warning",
		Action: a.tr("查看请求", "Review request"), OnAction: func() {
			if a.schedules == s && s.ctx.Err() == nil {
				a.openPendingSchedule(run)
			}
		},
	})
}

func (a *App) openPendingSchedule(run ai.ScheduledRun) {
	a.ai.show = true
	a.ai.popover = "schedules"
	a.ai.schedules.historyID = run.TaskID
	a.showSchedulePage("history")
	a.viewScheduleRun(run)
}

func (a *App) aiScheduleRunningBar(c *ui.Context, p theme.Palette) {
	s := &a.ai.schedules
	if len(s.running) == 0 {
		return
	}
	pendingRun, pending := a.pendingScheduleApproval()
	bar := ui.Row(c.Key("ai-sched-running")).FillWidth().Padding(6, 10).Gap(5).AlignItems(ui.Center).
		Background(p.AIViolet.Alpha(0.10)).Cursor(ui.CursorPointer)
	bar.Children(func() {
		theme.DrawIcon(c, theme.IconHistory, 12, p.AIViolet)
		label := fmt.Sprintf(a.tr("%d 个定时任务运行中 · %s", "Running tasks (%d) · %s"), len(s.running), s.running[0].TaskName)
		color := p.AIViolet
		if pending != nil {
			label = fmt.Sprintf(a.tr("等待审批 · %s", "Approval needed · %s"), pendingRun.TaskName)
			color = p.Warning
		}
		ui.Text(c, label).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").FontSize(11).TextColor(color)
		theme.DrawIcon(c, theme.IconChevD, 9, p.TextDim)
	})
	if bar.Clicked() {
		if pending != nil {
			a.openPendingSchedule(pendingRun)
			return
		}
		s.historyID = ""
		a.ai.popover = "schedules"
		a.showSchedulePage("running")
	}
}

func (a *App) aiSchedulePanel(c *ui.Context, p theme.Palette) {
	s := &a.ai.schedules
	if pending := a.ai.mgr.PendingApproval(s.transcriptID); s.page == "transcript" && pending != nil {
		if c.Shortcut(ui.Cmd, ui.KeyEnter) {
			a.ai.mgr.ResolveApprovalRequest(pending, ai.DecisionAllowOnce)
			a.publishWindowAttentionToHub()
		} else if c.Shortcut(0, ui.KeyEscape) {
			a.ai.mgr.ResolveApprovalRequest(pending, ai.DecisionDeny)
			a.publishWindowAttentionToHub()
		}
	} else if pendingQ := a.ai.mgr.PendingQuestion(s.transcriptID); s.page == "transcript" && pendingQ != nil {
		if c.Shortcut(0, ui.KeyEscape) {
			s.answer = ""
			a.clearQuestionDraft(pendingQ.ID)
			a.ai.mgr.ResolveQuestionRequest(s.transcriptID, pendingQ.ID, "")
			a.publishWindowAttentionToHub()
		}
	} else if c.Shortcut(0, ui.KeyEscape) {
		a.leaveSchedulePage()
	}
	ui.Column(c.Key("ai-schedules")).Fill().Radius(theme.RadiusIsland).Background(p.CardBg).
		BorderWidth(1).BorderColor(p.Border).Clip().Children(func() {
		title := a.tr("定时任务", "Scheduled tasks")
		back := a.tr("返回对话", "Back to chat")
		switch s.page {
		case "form":
			back = a.tr("返回", "Back")
			title = a.tr("新建定时任务", "New scheduled task")
			if s.form.ID != "" {
				title = a.tr("编辑定时任务", "Edit scheduled task")
			}
		case "history":
			back = a.tr("返回", "Back")
			title = a.tr("执行历史", "Run history")
		case "running":
			back = a.tr("返回", "Back")
			title = a.tr("运行中的任务", "Running tasks")
		case "transcript":
			back = a.tr("返回历史", "Back to history")
			switch s.transcriptReturnPage {
			case "running":
				back = a.tr("返回运行中", "Back to running")
			case "list":
				back = a.tr("返回任务", "Back to tasks")
			}
			title = a.tr("执行对话", "Run conversation")
		}
		pad := float32(8) + c.TitleBar().Right
		ui.Row(c).FillWidth().Height(theme.TopBarHeight).Shrink(0).Padding(0, pad, 0, 8).
			AlignItems(ui.Center).Gap(7).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			if wincPillBtn(c, p, "ai-sched-back", back, false) {
				a.leaveSchedulePage()
			}
			ui.Text(c, title).Grow(1).MinWidth(0).Bold().FontSize(13).TextColor(p.Text).SingleLine().Ellipsis("…")
			if s.page == "running" {
				if wincPillBtn(c, p, "ai-sched-running-refresh", a.tr("刷新", "Refresh"), false) {
					a.refreshScheduleRunningNow()
				}
			} else if s.page == "transcript" && a.ai.mgr != nil {
				if sess, running, _, ok := a.ai.mgr.SnapshotSession(s.transcriptID); ok && len(sess.Messages) > 0 {
					if !running && s.transcriptRun.Status != ai.RunRunning {
						if wincPillBtn(c, p, "ai-sched-continue-top", a.tr("继续对话", "Continue"), true) {
							a.continueScheduleTranscript(c, "")
						}
					} else if !running && s.transcriptRun.Source != "" {
						if wincPillBtn(c, p, "ai-sched-transcript-refresh", a.tr("刷新", "Refresh"), false) {
							a.reloadActiveScheduleTranscript()
						}
					}
				}
			}
		})
		if s.readError != "" {
			ui.Row(c).FillWidth().Padding(8).Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, s.readError).Grow(1).MinWidth(0).Wrap().FontSize(11).TextColor(p.Error)
				if wincPillBtn(c, p, "ai-sched-reload", a.tr("重试", "Retry"), false) {
					a.scheduleStatusChanged(a.workspaceScheduleStore())
				}
			})
		}
		if s.worktreeFallback != nil {
			fb := *s.worktreeFallback
			ui.Column(c.Key("ai-sched-wt-fallback")).FillWidth().Padding(8, 10).Gap(6).
				Background(p.Warning.Alpha(0.10)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.35)).Children(func() {
				ui.Text(c, s.message).FillWidth().Wrap().FontSize(11).TextColor(p.Warning)
				ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
					if wincPillBtn(c, p, "ai-sched-wt-continue-current", a.tr("在当前工作区继续", "Continue in Current Workspace"), false) {
						a.startScheduleFollowUpWithMode(c, fb.transcriptID, fb.run, fb.sourceRoot, fb.prompt, ai.FollowUpCurrentWorkspace)
					}
					if wincPillBtn(c, p, "ai-sched-wt-dismiss", a.tr("取消", "Dismiss"), false) {
						s.worktreeFallback = nil
						s.message = ""
					}
				})
			})
		} else if s.message != "" {
			ui.Text(c, s.message).FillWidth().Padding(6, 10).Wrap().FontSize(11).TextColor(p.Error)
		}
		if s.page == "transcript" {
			a.aiScheduleTranscript(c, p)
			return
		}
		ui.Scroll(c.Key("ai-sched-scroll-" + s.page)).Grow(1).MinHeight(0).FillWidth().TrackScroll(&s.scroll).Children(func() {
			ui.Column(c).FillWidth().Padding(10).Gap(8).Children(func() {
				switch s.page {
				case "form":
					saving := a.schedules != nil && a.schedules.writing
					if saving {
						ui.Text(c, a.tr("正在保存任务…", "Saving task…")).FontSize(11).TextColor(p.TextMuted)
					}
					ui.Column(c).FillWidth().Gap(8).Disabled(saving).Children(func() { a.aiScheduleForm(c, p) })
				case "running":
					a.aiScheduleRunningList(c, p)
				case "history":
					a.aiScheduleHistory(c, p)
				default:
					a.aiScheduleList(c, p)
				}
			})
		})
	})
}

func (a *App) editSchedule(task ai.ScheduledTask) {
	a.showSchedulePage("form")
	s := &a.ai.schedules
	local := task.FirstAt.Local()
	if task.FirstAt.IsZero() || task.Frequency == ai.ScheduleSource {
		local = time.Now().Add(time.Hour).Truncate(time.Minute)
	}
	if task.Frequency == "" {
		task.Frequency = ai.ScheduleOnce
	}
	if task.ID == "" {
		task.Enabled = true
		if task.Prompt == "" {
			task.Prompt = strings.TrimSpace(a.ai.input)
		}
		if task.Name == "" && task.Prompt != "" {
			task.Name = ai.DeriveTitleFromPrompt(task.Prompt)
		}
	}
	a.fillScheduleSettings(&task)
	s.settingsOpen, s.settingsPicker, s.settingsScroll = false, "", ui.ScrollState{}
	s.form, s.firstAt = task, local.Format(scheduleTimeLayout)
}

func (a *App) saveScheduleForm(now time.Time) {
	s := &a.ai.schedules
	task := s.form
	task.Name, task.Prompt = strings.TrimSpace(task.Name), strings.TrimSpace(task.Prompt)
	task.Model = strings.TrimSpace(task.Model)
	if task.Name == "" || task.Prompt == "" {
		s.message = a.tr("请填写任务名称和指令。", "Enter a name and prompt.")
		return
	}
	if task.Frequency != ai.ScheduleSource {
		raw := strings.TrimSpace(s.firstAt)
		first, err := time.ParseInLocation(scheduleTimeLayout, raw, time.Local)
		if err != nil || first.Format(scheduleTimeLayout) != raw {
			s.message = a.tr("请填写有效的本地日期时间，格式为 YYYY-MM-DD HH:MM。", "Enter a valid local date and time as YYYY-MM-DD HH:MM.")
			return
		}
		sameTime := task.ID != "" && task.FirstAt.Local().Format(scheduleTimeLayout) == raw
		scheduleChanged := !sameTime
		if sameTime {
			for _, stored := range s.tasks {
				if stored.ID == task.ID {
					scheduleChanged = task.Frequency != stored.Frequency
					break
				}
			}
		}
		if scheduleChanged && !first.After(now) {
			s.message = a.tr("请选择未来的首次执行时间。", "Choose a first run time in the future.")
			return
		}
		if !sameTime {
			task.FirstAt = first
		}
	}
	seq := s.requestSeq
	a.saveAISchedule(task, func(err error) {
		if s.requestSeq != seq {
			if err != nil {
				a.notifyToast(a.tr("保存任务失败", "Could not save task"), scheduleErrorText(err), "error")
			}
			return
		}
		if err != nil {
			s.message = scheduleErrorText(err)
			return
		}
		a.showSchedulePage("")
	})
}

func scheduleFrequencyLabel(f ai.ScheduleFrequency) string {
	switch f {
	case ai.ScheduleSource:
		return tr("原计划", "Source schedule")
	case ai.ScheduleDaily:
		return tr("每日", "Daily")
	case ai.ScheduleWeekly:
		return tr("每周", "Weekly")
	default:
		return tr("一次", "Once")
	}
}

func scheduleTimestamp(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format(scheduleTimeLayout)
}

func (a *App) aiScheduleForm(c *ui.Context, p theme.Palette) {
	s := &a.ai.schedules
	task := &s.form
	label := func(text string) { ui.Text(c, text).FontSize(11).Bold().TextColor(p.TextMuted) }
	if task.SourceSchedule != "" {
		ui.Text(c, scheduleSourceLabel(task.Source)+" · "+task.SourceSchedule).FillWidth().Wrap().FontSize(11).TextColor(p.TextMuted)
	}
	label(a.tr("任务名称", "Task name"))
	ui.TextInput(c.Key("ai-sched-name"), &task.Name).FillWidth().AutoFocus()
	label(a.tr("交给 AI 的指令", "Prompt"))
	ui.TextArea(c.Key("ai-sched-prompt"), &task.Prompt).FillWidth().Height(92)
	label(a.tr("重复", "Repeat"))
	ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
		frequencies := []ai.ScheduleFrequency{ai.ScheduleOnce, ai.ScheduleDaily, ai.ScheduleWeekly}
		if task.SupportsSourceSchedule() || task.Frequency == ai.ScheduleSource {
			frequencies = append([]ai.ScheduleFrequency{ai.ScheduleSource}, frequencies...)
		}
		for _, f := range frequencies {
			if wincPillBtn(c, p, "ai-sched-freq-"+string(f), scheduleFrequencyLabel(f), task.Frequency == f) {
				task.Frequency = f
			}
		}
	})
	if task.Frequency != ai.ScheduleSource {
		label(a.tr("首次执行 · 本地时间", "First run · local time"))
		ui.TextInput(c.Key("ai-sched-first"), &s.firstAt).FillWidth().Placeholder("YYYY-MM-DD HH:MM")
	} else if task.LocalSourceRule != "" && task.SourceSchedule != task.LocalSourceRule {
		ui.Textf(c, a.tr("Gode 使用的规则 %s", "Rule used by Gode %s"), task.LocalSourceRule).FillWidth().Wrap().FontSize(11).TextColor(p.TextMuted)
	}
	a.aiScheduleSettings(c, p)
	ui.Text(c, a.tr("项目窗口打开时执行。重开后，错过的执行合并补跑一次。", "Runs while the project is open. Reopening runs one missed occurrence.")).
		FillWidth().Wrap().FontSize(11).TextColor(p.TextDim)
	ui.Row(c).FillWidth().Gap(6).Children(func() {
		if wincPillBtn(c, p, "ai-sched-save", a.tr("保存任务", "Save task"), true) {
			a.saveScheduleForm(time.Now())
		}
	})
}

func (a *App) aiScheduleList(c *ui.Context, p theme.Palette) {
	s := &a.ai.schedules
	ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
		if wincPillBtn(c, p, "ai-sched-new", a.tr("新建任务", "New task"), true) {
			a.editSchedule(ai.ScheduledTask{})
		}
		if wincPillBtn(c, p, "ai-sched-chat", a.tr("用 AI 创建", "Create with AI"), false) {
			a.startScheduleConversation(c)
		}
		runLabel := a.tr("运行中", "Running")
		if len(s.running) > 0 {
			runLabel = fmt.Sprintf(a.tr("运行中 (%d)", "Running (%d)"), len(s.running))
		}
		if wincPillBtn(c, p, "ai-sched-running-tab", runLabel, len(s.running) > 0) {
			a.showSchedulePage("running")
		}
		if wincPillBtn(c, p, "ai-sched-runs", a.tr("全部执行历史", "All runs"), false) {
			s.historyID = ""
			a.showSchedulePage("history")
		}
		if wincPillBtn(c, p, "ai-sched-import", a.tr("导入", "Import"), false) {
			a.openScheduleImport()
		}
	})
	if len(s.running) > 0 {
		a.aiScheduleRunningSummarySection(c, p)
	}
	runningByTask := make(map[string]ai.ScheduledRun, len(s.running))
	for _, r := range s.running {
		if r.TaskID != "" {
			if _, exists := runningByTask[r.TaskID]; !exists {
				runningByTask[r.TaskID] = r
			}
		}
	}
	if len(s.tasks) == 0 && s.readError == "" {
		ui.Text(c, a.tr("当前工作区还没有定时任务。", "No scheduled tasks for this workspace.")).Wrap().FontSize(12).TextColor(p.TextMuted)
	}
	for _, task := range s.tasks {
		ui.Column(c.Key("ai-sched-task-" + task.ID)).FillWidth().Padding(8).Gap(5).Radius(theme.RadiusRow).
			Background(p.GroupBg).Children(func() {
			ui.Text(c, task.Name).FillWidth().Wrap().Bold().TextColor(p.Text).FontSize(12)
			ui.Row(c).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
				scheduleSourceChip(c, p, a.tr("任务来源", "Task source"), task.Source)
				if activeRun, ok := runningByTask[task.ID]; ok {
					badge := ui.Row(c.Key("ai-sched-task-running-"+task.ID)).Height(18).Padding(0, 6).Gap(4).
						AlignItems(ui.Center).Radius(4).Background(p.AIViolet.Alpha(0.16)).Cursor(ui.CursorPointer)
					if badge.Hovered() {
						badge.Background(p.AIViolet.Alpha(0.26))
					}
					badge.Children(func() {
						loading.Arc(c, loading.Options{Size: 10, Color: p.AIViolet})
						ui.Text(c, a.tr("运行中", "Running")).FontSize(10).Bold().TextColor(p.AIViolet).SingleLine()
					})
					if badge.Clicked() {
						a.viewScheduleRun(activeRun)
					}
				}
			})
			if task.SourceSchedule != "" {
				ui.Text(c, task.SourceSchedule).Wrap().FontSize(11).TextColor(p.TextMuted)
			}
			next := a.tr("已暂停", "Paused")
			if task.Enabled {
				next = fmt.Sprintf(a.tr("下次执行 %s", "Next run %s"), scheduleTimestamp(task.NextAt))
			} else if task.Frequency == ai.ScheduleOnce && task.NextAt.IsZero() {
				next = a.tr("已结束", "Finished")
			}
			line := scheduleFrequencyLabel(task.Frequency) + " · " + next
			if task.Frequency == ai.ScheduleSource && task.LocalSourceRule != "" && task.SourceSchedule != task.LocalSourceRule {
				ui.Textf(c, a.tr("Gode 使用的规则 %s", "Rule used by Gode %s"), task.LocalSourceRule).Wrap().FontSize(11).TextColor(p.TextMuted)
			}
			if task.Frequency == "" {
				line = a.tr("外部计划 · 尚未启用本地调度", "External schedule · local scheduling inactive")
			}
			ui.Text(c, line).Wrap().FontSize(11).TextColor(p.TextMuted)
			ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
				if s.confirmID == task.ID {
					if wincPillBtn(c, p, "ai-sched-confirm-"+task.ID, a.tr("确认删除任务", "Confirm deletion"), false) {
						a.changeSchedule(func(store *ai.ScheduledStore) error { return store.DeleteTask(task.ID) }, a.scheduleActionResult)
					}
					if wincPillBtn(c, p, "ai-sched-cancel-"+task.ID, a.tr("取消", "Cancel"), false) {
						s.confirmID = ""
					}
					return
				}
				if wincPillBtn(c, p, "ai-sched-edit-"+task.ID, a.tr("编辑", "Edit"), false) {
					a.editSchedule(task)
				}
				if task.Frequency != "" && (task.Frequency != ai.ScheduleOnce || !task.NextAt.IsZero()) {
					action := a.tr("恢复", "Resume")
					if task.Frequency == ai.ScheduleSource {
						action = a.tr("在 Gode 启用", "Enable in Gode")
					}
					if task.Enabled {
						action = a.tr("暂停", "Pause")
					}
					if wincPillBtn(c, p, "ai-sched-toggle-"+task.ID, action, false) {
						a.setAIScheduleEnabled(task.ID, !task.Enabled, a.scheduleActionResult)
					}
				}
				if wincPillBtn(c, p, "ai-sched-history-"+task.ID, a.tr("历史", "History"), false) {
					s.historyID = task.ID
					a.showSchedulePage("history")
				}
				if wincPillBtn(c, p, "ai-sched-del-"+task.ID, a.tr("删除", "Delete"), false) {
					s.confirmID = task.ID
				}
			})
		})
	}
}

func (a *App) scheduleActionResult(err error) {
	s := &a.ai.schedules
	if err != nil {
		s.message = scheduleErrorText(err)
		return
	}
	s.confirmID, s.message = "", ""
}

func scheduleStatusLabel(st ai.RunStatus) string {
	switch st {
	case ai.RunSucceeded:
		return tr("成功", "Succeeded")
	case ai.RunFailed:
		return tr("失败", "Failed")
	case ai.RunInterrupted:
		return tr("已中断", "Interrupted")
	case ai.RunRunning:
		return tr("运行中", "Running")
	case ai.RunUnknown:
		return tr("未知", "Unknown")
	case ai.RunSkipped:
		return tr("已跳过", "Skipped")
	}
	return string(st)
}

func (a *App) aiScheduleHistory(c *ui.Context, p theme.Palette) {
	s := &a.ai.schedules
	if s.historyID == "" {
		a.scheduleHistoryRetentionView(c, p)
	}
	taskSources := make(map[string]string, len(s.tasks))
	for _, task := range s.tasks {
		taskSources[task.ID] = task.Source
	}
	shown := 0
	for _, run := range s.runs {
		if s.historyID != "" && s.historyID != run.TaskID {
			continue
		}
		if shown == max(50, s.historyLimit) {
			if wincPillBtn(c, p, "ai-sched-more-history", a.tr("查看更多记录", "Show more runs"), false) {
				s.historyLimit = shown + 50
			}
			break
		}
		shown++
		ui.Column(c.Key("ai-sched-run-" + run.ID)).FillWidth().Padding(8).Gap(5).Radius(theme.RadiusRow).
			Background(p.GroupBg).Children(func() {
			ui.Text(c, run.TaskName).FillWidth().Wrap().Bold().TextColor(p.Text).FontSize(12)
			color := p.TextMuted
			switch run.Status {
			case ai.RunRunning:
				color = p.AIViolet
			case ai.RunSucceeded:
				color = p.Success
			case ai.RunFailed:
				color = p.Error
			case ai.RunInterrupted:
				color = p.Warning
			}
			ui.Text(c, scheduleStatusLabel(run.Status)).FontSize(11).Bold().TextColor(color)
			ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
				origin, known := taskSources[run.TaskID]
				if run.TaskSource != "" {
					origin, known = run.TaskSource, true
				} else if !known && run.Source != "" {
					origin, known = run.Source, true
				}
				if known {
					scheduleSourceChip(c, p, a.tr("任务来源", "Task source"), origin)
				}
				scheduleSourceChip(c, p, a.tr("执行来源", "Run source"), run.Source)
			})
			ui.Textf(c, a.tr("计划 %s\n开始 %s\n结束 %s", "Scheduled %s\nStarted %s\nFinished %s"),
				scheduleTimestamp(run.ScheduledAt), scheduleTimestamp(run.StartedAt), scheduleTimestamp(run.FinishedAt)).
				FillWidth().Wrap().FontSize(11).TextColor(p.TextMuted)
			if run.ExecutionRoot != "" {
				ui.Row(c).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
					ui.Text(c, a.tr("执行工作树", "Run worktree")).FontSize(11).Bold().TextColor(p.TextMuted)
					if wincPillBtn(c, p, "ai-sched-copy-root-"+run.ID, a.tr("复制路径", "Copy path"), false) {
						c.WriteClipboard(run.ExecutionRoot)
						a.statusMsg = a.tr("已复制工作树路径", "Worktree path copied")
					}
				})
				ui.Text(c, run.ExecutionRoot).FillWidth().Wrap().FontSize(11).TextColor(p.Text)
			}
			if run.Error != "" {
				ui.Text(c, run.ErrorText(UILocale() == "en")).FillWidth().Wrap().FontSize(11).TextColor(p.Error)
			}
			if run.Summary != "" {
				ui.Text(c, run.Summary).FillWidth().Wrap().FontSize(11).TextColor(p.Text)
			}
			if s.loadingRun == run.ID {
				ui.Text(c, a.tr("正在读取对话…", "Loading conversation…")).FontSize(11).TextColor(p.TextMuted)
			} else if s.continuingRun == run.ID {
				ui.Text(c, a.tr("正在准备后续对话…", "Preparing follow-up chat…")).FontSize(11).TextColor(p.TextMuted)
			} else if run.SessionID != "" || run.TranscriptID != "" {
				ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
					if wincPillBtn(c, p, "ai-sched-transcript-"+run.ID, a.tr("查看执行对话", "View conversation"), false) {
						a.viewScheduleRun(run)
					}
					if run.Status != ai.RunRunning {
						if wincPillBtn(c, p, "ai-sched-continue-run-"+run.ID, a.tr("继续对话", "Continue"), false) {
							a.continueScheduleRunFromList(run)
						}
						if run.ExecutionRoot != "" && a.eng != nil && !sameWorkspaceDir(run.ExecutionRoot, a.eng.RootDir()) {
							if wincPillBtn(c, p, "ai-sched-continue-curws-"+run.ID, a.tr("在当前工作区继续", "Continue in Current Workspace"), false) {
								a.continueScheduleRunInCurrentWorkspaceFromList(run)
							}
						}
					}
				})
			} else if run.Source != "" {
				ui.Text(c, a.tr("来源未提供完整对话。", "No transcript was provided by the source.")).Wrap().FontSize(11).TextColor(p.TextDim)
			}
		})
	}
	if shown == 0 && s.readError == "" {
		ui.Text(c, a.tr("暂无执行记录。", "No runs yet.")).Wrap().FontSize(12).TextColor(p.TextMuted)
	}
}

func formatScheduleElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	sec := int(d.Seconds())
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	min := sec / 60
	remSec := sec % 60
	if min < 60 {
		return fmt.Sprintf("%dm %02ds", min, remSec)
	}
	hr := min / 60
	remMin := min % 60
	return fmt.Sprintf("%dh %02dm", hr, remMin)
}

func (a *App) aiScheduleRunningSummarySection(c *ui.Context, p theme.Palette) {
	s := &a.ai.schedules
	if len(s.running) == 0 {
		return
	}
	ui.Column(c.Key("ai-sched-running-summary")).FillWidth().Padding(8).Gap(6).Radius(theme.RadiusRow).
		Background(p.AIViolet.Alpha(0.08)).BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.24)).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
			loading.Arc(c, loading.Options{Size: 12, Color: p.AIViolet})
			ui.Textf(c, a.tr("运行中 (%d)", "Running (%d)"), len(s.running)).Grow(1).MinWidth(0).Bold().FontSize(11.5).TextColor(p.AIViolet).SingleLine()
			if wincPillBtn(c, p, "ai-sched-running-open-all", a.tr("查看全部", "View all"), false) {
				a.showSchedulePage("running")
			}
		})
		for _, run := range s.running {
			a.aiScheduleRunningCompactRow(c, p, run)
		}
	})
}

func (a *App) aiScheduleRunningCompactRow(c *ui.Context, p theme.Palette, run ai.ScheduledRun) {
	s := &a.ai.schedules
	hasApproval := run.SessionID != "" && a.ai.mgr != nil && a.ai.mgr.PendingApproval(run.SessionID) != nil
	hasQuestion := run.SessionID != "" && a.ai.mgr != nil && a.ai.mgr.PendingQuestion(run.SessionID) != nil
	localLive := run.SessionID != "" && a.ai.mgr != nil && a.ai.mgr.IsRunning(run.SessionID)

	ui.Column(c.Key("ai-sched-run-compact-"+run.ID)).FillWidth().Padding(6, 8).Gap(4).Radius(theme.RadiusRow).
		Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
			ui.Text(c, run.TaskName).Grow(1).MinWidth(0).Bold().FontSize(11.5).TextColor(p.Text).SingleLine().Ellipsis("…")
			if !run.StartedAt.IsZero() {
				ui.Text(c, formatScheduleElapsed(time.Since(run.StartedAt))).FontSize(10.5).TextColor(p.TextDim).SingleLine().Shrink(0)
			}
		})
		statusText := a.tr("运行中", "Running")
		statusCol := p.AIViolet
		if hasApproval {
			statusText = a.tr("等待审批", "Approval needed")
			statusCol = p.Warning
		} else if hasQuestion {
			statusText = a.tr("等待回答", "Input needed")
			statusCol = p.Warning
		}
		ui.Row(c).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
			ui.Text(c, statusText).FontSize(10.5).Bold().TextColor(statusCol)
			if run.Source != "" {
				scheduleSourceChip(c, p, a.tr("来源", "Source"), run.Source)
			}
			ui.Box(c).Grow(1)
			if s.loadingRun == run.ID {
				ui.Text(c, a.tr("读取中…", "Loading…")).FontSize(10.5).TextColor(p.TextMuted)
			} else if run.SessionID != "" || run.TranscriptID != "" {
				btnLabel := a.tr("查看对话", "View")
				if hasApproval {
					btnLabel = a.tr("处理审批", "Review")
				}
				if wincPillBtn(c, p, "ai-sched-compact-open-"+run.ID, btnLabel, hasApproval || hasQuestion) {
					a.viewScheduleRun(run)
				}
			}
			if localLive {
				if wincPillBtn(c, p, "ai-sched-compact-stop-"+run.ID, a.tr("停止", "Stop"), false) {
					a.ai.mgr.Cancel(run.SessionID)
				}
			}
		})
	})
}

func (a *App) aiScheduleRunningList(c *ui.Context, p theme.Palette) {
	s := &a.ai.schedules
	taskSources := make(map[string]string, len(s.tasks))
	for _, task := range s.tasks {
		taskSources[task.ID] = task.Source
	}
	if len(s.running) == 0 {
		ui.Column(c.Key("ai-sched-running-empty")).FillWidth().Padding(16, 8).Gap(8).Center().Children(func() {
			theme.DrawIcon(c, theme.IconHistory, 18, p.TextDim)
			ui.Text(c, a.tr("当前没有正在运行的定时任务。", "No scheduled tasks are currently running.")).Wrap().FontSize(12).TextColor(p.TextMuted)
			ui.Row(c).Wrap().Gap(6).Children(func() {
				if wincPillBtn(c, p, "ai-sched-running-empty-refresh", a.tr("刷新状态", "Refresh"), false) {
					a.refreshScheduleRunningNow()
				}
				if wincPillBtn(c, p, "ai-sched-running-empty-history", a.tr("查看全部执行历史", "All runs"), false) {
					s.historyID = ""
					a.showSchedulePage("history")
				}
			})
		})
		return
	}
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
		loading.Arc(c, loading.Options{Size: 12, Color: p.AIViolet})
		ui.Textf(c, a.tr("%d 个任务正在运行", "%d running"), len(s.running)).Grow(1).MinWidth(0).Bold().FontSize(11.5).TextColor(p.AIViolet).SingleLine()
		if wincPillBtn(c, p, "ai-sched-running-to-history", a.tr("全部执行历史", "All runs"), false) {
			s.historyID = ""
			a.showSchedulePage("history")
		}
	})
	for _, run := range s.running {
		hasApproval := run.SessionID != "" && a.ai.mgr != nil && a.ai.mgr.PendingApproval(run.SessionID) != nil
		hasQuestion := run.SessionID != "" && a.ai.mgr != nil && a.ai.mgr.PendingQuestion(run.SessionID) != nil
		localLive := run.SessionID != "" && a.ai.mgr != nil && a.ai.mgr.IsRunning(run.SessionID)

		ui.Column(c.Key("ai-sched-running-card-" + run.ID)).FillWidth().Padding(8).Gap(5).Radius(theme.RadiusRow).
			Background(p.GroupBg).BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.28)).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
				loading.Arc(c, loading.Options{Size: 12, Color: p.AIViolet})
				ui.Text(c, run.TaskName).Grow(1).MinWidth(0).Wrap().Bold().TextColor(p.Text).FontSize(12)
				if !run.StartedAt.IsZero() {
					ui.Textf(c, a.tr("已运行 %s", "Elapsed %s"), formatScheduleElapsed(time.Since(run.StartedAt))).
						FontSize(10.5).TextColor(p.TextDim).SingleLine().Shrink(0)
				}
			})
			statusLabel := scheduleStatusLabel(ai.RunRunning)
			statusCol := p.AIViolet
			if hasApproval {
				statusLabel = a.tr("等待审批", "Approval needed")
				statusCol = p.Warning
			} else if hasQuestion {
				statusLabel = a.tr("等待回答", "Input needed")
				statusCol = p.Warning
			}
			ui.Text(c, statusLabel).FontSize(11).Bold().TextColor(statusCol)
			ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
				origin, known := taskSources[run.TaskID]
				if run.TaskSource != "" {
					origin, known = run.TaskSource, true
				} else if !known && run.Source != "" {
					origin, known = run.Source, true
				}
				if known {
					scheduleSourceChip(c, p, a.tr("任务来源", "Task source"), origin)
				}
				scheduleSourceChip(c, p, a.tr("执行来源", "Run source"), run.Source)
			})
			ui.Textf(c, a.tr("计划 %s\n开始 %s", "Scheduled %s\nStarted %s"),
				scheduleTimestamp(run.ScheduledAt), scheduleTimestamp(run.StartedAt)).
				FillWidth().Wrap().FontSize(11).TextColor(p.TextMuted)
			if run.ExecutionRoot != "" {
				ui.Row(c).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
					ui.Text(c, a.tr("执行工作树", "Run worktree")).FontSize(11).Bold().TextColor(p.TextMuted)
					if wincPillBtn(c, p, "ai-sched-running-copy-root-"+run.ID, a.tr("复制路径", "Copy path"), false) {
						c.WriteClipboard(run.ExecutionRoot)
						a.statusMsg = a.tr("已复制工作树路径", "Worktree path copied")
					}
				})
				ui.Text(c, run.ExecutionRoot).FillWidth().Wrap().FontSize(11).TextColor(p.Text)
			}
			if run.Summary != "" {
				ui.Text(c, run.Summary).FillWidth().Wrap().FontSize(11).TextColor(p.Text)
			}
			ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
				if s.loadingRun == run.ID {
					ui.Text(c, a.tr("正在读取对话…", "Loading conversation…")).FontSize(11).TextColor(p.TextMuted)
				} else if run.SessionID != "" || run.TranscriptID != "" {
					openLabel := a.tr("查看执行对话", "View conversation")
					if hasApproval {
						openLabel = a.tr("处理审批", "Review approval")
					} else if hasQuestion {
						openLabel = a.tr("查看问题", "Answer question")
					}
					if wincPillBtn(c, p, "ai-sched-running-transcript-"+run.ID, openLabel, hasApproval || hasQuestion) {
						a.viewScheduleRun(run)
					}
				} else if run.Source != "" {
					ui.Text(c, a.tr("来源未提供实时对话。", "No live transcript provided by the source.")).Wrap().FontSize(11).TextColor(p.TextDim)
				}
				if localLive {
					if wincPillBtn(c, p, "ai-sched-running-stop-"+run.ID, a.tr("停止执行", "Stop run"), false) {
						a.ai.mgr.Cancel(run.SessionID)
					}
				}
			})
		})
	}
}

func (a *App) loadScheduleRunTranscript(run ai.ScheduledRun, done func(id, sourceRoot string, err error)) {
	if run.SessionID == "" {
		a.openExternalRunWithSource(run, done)
		return
	}
	mgr := a.ai.mgr
	root := a.eng.RootDir()
	if run.ExecutionRoot != "" {
		root = run.ExecutionRoot
	}
	var err error
	a.scheduleIO(a.workspaceScheduleStore(), func() {
		if run.Status != ai.RunRunning {
			mgr.RefreshScheduledTranscript(root, run.SessionID)
		}
		if mgr.GetRuntime(root, run.SessionID) == nil {
			err = fmt.Errorf("%s", tr("找不到此次执行的对话，可能尚未保存或已删除。", "This run's conversation could not be found. It may be unsaved or deleted."))
		}
	}, func() { done(run.SessionID, root, err) })
}

func (a *App) viewScheduleRun(run ai.ScheduledRun) {
	s := &a.ai.schedules
	originPage := s.page
	s.requestSeq++
	s.loadingRun, s.message = run.ID, ""
	seq, mgr := s.requestSeq, a.ai.mgr
	a.loadScheduleRunTranscript(run, func(id, sourceRoot string, err error) {
		if a.ai.mgr != mgr || a.ai.popover != "schedules" || s.page != originPage || s.requestSeq != seq {
			return
		}
		s.loadingRun = ""
		if err != nil {
			s.message = scheduleErrorText(err)
			return
		}
		s.transcriptID = id
		s.transcriptRun = run
		s.transcriptSourceRoot = sourceRoot
		if originPage == "" {
			s.transcriptReturnPage = "list"
		} else {
			s.transcriptReturnPage = originPage
		}
		s.answer = ""
		s.foreignTranscript = run.Source != "" || run.ExecutionRoot != ""
		a.showSchedulePage("transcript")
	})
}

func (a *App) reloadActiveScheduleTranscript() {
	s := &a.ai.schedules
	if s.page != "transcript" || s.transcriptRun.ID == "" {
		return
	}
	run := s.transcriptRun
	s.requestSeq++
	seq, mgr := s.requestSeq, a.ai.mgr
	a.loadScheduleRunTranscript(run, func(id, sourceRoot string, err error) {
		if a.ai.mgr != mgr || a.ai.popover != "schedules" || s.page != "transcript" || s.requestSeq != seq {
			return
		}
		if err != nil {
			s.message = scheduleErrorText(err)
			return
		}
		s.transcriptID = id
		s.transcriptSourceRoot = sourceRoot
		s.message = ""
	})
}

func (a *App) continueScheduleRunFromList(run ai.ScheduledRun) {
	a.continueScheduleRunFromListWithMode(run, ai.FollowUpAuto)
}

func (a *App) continueScheduleRunInCurrentWorkspaceFromList(run ai.ScheduledRun) {
	a.continueScheduleRunFromListWithMode(run, ai.FollowUpCurrentWorkspace)
}

func (a *App) continueScheduleRunFromListWithMode(run ai.ScheduledRun, targetMode ai.FollowUpTargetMode) {
	s := &a.ai.schedules
	originPage := s.page
	s.requestSeq++
	s.continuingRun, s.message, s.worktreeFallback = run.ID, "", nil
	seq, mgr := s.requestSeq, a.ai.mgr
	a.loadScheduleRunTranscript(run, func(id, sourceRoot string, err error) {
		if a.ai.mgr != mgr || a.ai.popover != "schedules" || s.page != originPage || s.requestSeq != seq {
			return
		}
		s.continuingRun = ""
		if err != nil {
			s.message = scheduleErrorText(err)
			return
		}
		a.startScheduleFollowUpWithMode(nil, id, run, sourceRoot, "", targetMode)
	})
}

func (a *App) continueScheduleTranscript(c *ui.Context, prompt string) {
	s := &a.ai.schedules
	a.startScheduleFollowUpWithMode(c, s.transcriptID, s.transcriptRun, s.transcriptSourceRoot, prompt, ai.FollowUpAuto)
}

func (a *App) startScheduleFollowUp(c *ui.Context, transcriptID string, run ai.ScheduledRun, sourceRoot, prompt string) {
	a.startScheduleFollowUpWithMode(c, transcriptID, run, sourceRoot, prompt, ai.FollowUpAuto)
}

func (a *App) startScheduleFollowUpWithMode(c *ui.Context, transcriptID string, run ai.ScheduledRun, sourceRoot, prompt string, targetMode ai.FollowUpTargetMode) {
	if a.ai.mgr == nil || a.eng == nil || transcriptID == "" {
		return
	}
	src, running, _, ok := a.ai.mgr.SnapshotSession(transcriptID)
	if !ok || len(src.Messages) == 0 {
		a.ai.schedules.worktreeFallback = nil
		a.ai.schedules.message = a.tr("此次执行暂无可继续的对话内容。", "No conversation messages are available to continue.")
		return
	}
	if running {
		a.ai.schedules.worktreeFallback = nil
		a.ai.schedules.message = a.tr("任务仍在运行中，请等待完成或停止后再继续对话。", "Task is still running; wait for completion or stop it before continuing.")
		return
	}
	fallbackBackend, _, fallbackModel := a.defaultAIBackendAndModel()
	fallbackMode := ai.ModeAgent
	if m := ai.AgentMode(strings.TrimSpace(a.cfg.AI.DefaultMode)); m != "" {
		fallbackMode = m
	}
	wsRoot := a.eng.RootDir()
	isIsolatedWorktree := strings.TrimSpace(run.ExecutionRoot) != "" && !sameWorkspaceDir(run.ExecutionRoot, wsRoot)
	preserveReadOnly := targetMode == ai.FollowUpAuto && isIsolatedWorktree &&
		(src.ForceReadOnly || src.Approval == ai.ApprovalReadOnly || src.Mode == ai.ModeAsk || src.Mode == ai.ModePlan)
	followSess, forkCLI, err := a.ai.mgr.ContinueScheduledRun(src, run, ai.ScheduledRunFollowUpOptions{
		SourceRoot:       sourceRoot,
		WorkspaceRoot:    wsRoot,
		FallbackBackend:  fallbackBackend,
		FallbackModel:    fallbackModel,
		FallbackMode:     fallbackMode,
		FallbackApproval: a.defaultAIApproval(),
		TargetMode:       targetMode,
		PreserveReadOnly: preserveReadOnly,
	})
	if err != nil {
		if errors.Is(err, ai.ErrWorktreeUnavailable) {
			msg := a.tr(
				"原隔离工作树已不存在，已阻止静默切回主工作区。如需携带历史上下文在当前工作区继续，请明确确认。",
				"Original isolated worktree is unavailable; refused silent switch to the main workspace. Confirm below to explicitly continue in the current workspace.",
			)
			a.ai.schedules.message = msg
			a.ai.schedules.worktreeFallback = &scheduleWorktreeFallback{
				transcriptID: transcriptID,
				run:          run,
				sourceRoot:   sourceRoot,
				prompt:       prompt,
			}
			a.notifyToast(
				a.tr("原工作树不可用", "Original Worktree Unavailable"),
				msg,
				"warning",
			)
			return
		}
		a.ai.schedules.worktreeFallback = nil
		a.ai.schedules.message = scheduleErrorText(err)
		return
	}
	a.ai.schedules.worktreeFallback = nil

	activeRel := ""
	if tab := a.currentTab(); tab != nil && tab.doc != nil {
		activeRel = tab.doc.RelPath
	}
	runAtt := ai.BuildScheduledRunContextAttachment(run, wsRoot, activeRel)

	a.selectAIConversation(followSess.ID)
	a.ai.forkNext = forkCLI
	a.ai.popover = ""
	a.ai.sessionsDirty.Store(true)
	a.ai.schedules.followUpInput = ""
	a.ai.schedules.message = ""
	a.replaceComposerAttachmentsProgrammatic([]ai.ContextAttachment{runAtt})

	if policy, ok := a.ai.mgr.LatestEffectivePolicy(followSess.ID); ok && policy.Initialized && policy.Deleted {
		a.notifySessionUpdateError(ai.ErrSessionReplaced)
		a.ai.schedules.message = a.statusMsg
		return
	}

	trimmed := strings.TrimSpace(prompt)
	if trimmed != "" {
		a.sendRawAIPrompt(followSess, trimmed)
		return
	}
	a.clearComposerTextProgrammatic(ComposerEditProgram)
	if c != nil {
		a.ai.composer.Focus(c)
	}
}

func (a *App) foreignSchedulePreview() bool {
	return a.ai.popover == "schedules" && a.ai.schedules.page == "transcript" && a.ai.schedules.foreignTranscript
}

func (a *App) aiScheduleTranscript(c *ui.Context, p theme.Palette) {
	s := &a.ai.schedules
	id := s.transcriptID
	sess, running, _, ok := a.ai.mgr.SnapshotSession(id)
	if !ok || len(sess.Messages) == 0 {
		ui.Text(c, a.tr("此次执行暂无对话内容。", "No messages are available for this run.")).FontSize(12).TextColor(p.TextMuted)
		return
	}
	a.aiConversationStream(c, p, sess, running)
	if running {
		ui.Row(c).Padding(4, 8).Children(func() {
			if wincPillBtn(c, p, "ai-sched-stop", a.tr("停止执行", "Stop run"), false) {
				a.ai.mgr.Cancel(id)
			}
		})
	}
	pending := a.ai.mgr.PendingApproval(id)
	if pending != nil {
		a.aiStickyApprovalCard(c, p, pending)
	}
	q := a.ai.mgr.PendingQuestion(id)
	if q != nil {
		a.aiPendingQuestionCard(c, p, q)
	}
	isRunActive := running || s.transcriptRun.Status == ai.RunRunning
	if !isRunActive && pending == nil && q == nil {
		a.aiScheduleFollowUpComposer(c, p, sess)
	}
}

func (a *App) aiScheduleFollowUpComposer(c *ui.Context, p theme.Palette, sess ai.Session) {
	s := &a.ai.schedules
	activeFile := ""
	if tab := a.currentTab(); tab != nil && tab.doc != nil && tab.doc.RelPath != "" {
		activeFile = filepath.Base(tab.doc.RelPath)
	}
	ui.Column(c.Key("ai-sched-followup")).FillWidth().Shrink(0).Padding(8, 10).Gap(6).
		Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		ui.Row(c).FillWidth().Gap(5).AlignItems(ui.Center).Children(func() {
			theme.DrawIcon(c, theme.IconHistory, 11, p.AIViolet)
			ctxText := fmt.Sprintf(a.tr("携带当前上下文 · %d 条历史消息", "With run context · %d messages"), len(sess.Messages))
			if activeFile != "" {
				ctxText += " · " + activeFile
			}
			ui.Text(c, ctxText).Grow(1).MinWidth(0).FontSize(10.5).TextColor(p.AIViolet).SingleLine().Ellipsis("…")
		})
		ui.Column(c).FillWidth().Radius(theme.RadiusTab).Background(p.CardBg).
			BorderWidth(1).BorderColor(p.Border).Padding(6, 8).Gap(5).Children(func() {
			ui.Box(c).FillWidth().Height(52).Children(func() {
				ph := a.tr("基于此历史会话继续提问（Enter 发送，⇧↵ 换行）…", "Ask a follow-up with this context (Enter to send, ⇧↵ newline)…")
				ui.TextArea(c.Key("ai-sched-followup-input"), &s.followUpInput).Bind(&s.followUpComposer).Fill().
					Background(ui.Transparent).BorderWidth(0).Placeholder(ph).
					OnTextKey(func(k ui.TextKey) bool {
						if k.Mods == ui.Shift && k.Key == ui.KeyEnter {
							return false
						}
						if k.Key == ui.KeyEnter && (k.Mods == 0 || k.Mods == ui.Cmd) {
							cur := strings.TrimSpace(k.Text())
							if cur == "" {
								return true
							}
							s.followUpInput = cur
							a.continueScheduleTranscript(c, cur)
							k.SetText(s.followUpInput)
							return true
						}
						return false
					})
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
				ui.Text(c, a.tr("原历史记录保持不变", "Original run stays unchanged")).
					Grow(1).MinWidth(0).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…")
				canSend := strings.TrimSpace(s.followUpInput) != ""
				if wincPillBtn(c, p, "ai-sched-followup-send", a.tr("发送", "Send"), canSend) {
					if cur := strings.TrimSpace(s.followUpInput); cur != "" {
						a.continueScheduleTranscript(c, cur)
					} else {
						a.continueScheduleTranscript(c, "")
					}
				}
			})
		})
	})
}
