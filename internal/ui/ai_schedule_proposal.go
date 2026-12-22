package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/theme"
)

func (a *App) startScheduleConversation(c *ui.Context) {
	a.ai.popover = ""
	prefix := a.tr("请帮我在 Gode 创建定时任务：", "Help me create a scheduled task in Gode: ")
	if !strings.HasPrefix(a.ai.input, prefix) {
		a.prependComposerTextProgrammatic(prefix, ComposerEditProgram)
	}
	a.ai.composer.Focus(c)
}

// Resolve the displayed provider name as well as its stable ID. An unavailable
// or ambiguous provider stays visible so the user can correct it in the form.
func (a *App) proposalBackendID(value string) string {
	if a.ai.mgr.Backend(value) != nil {
		return value
	}
	match := ""
	for _, b := range a.ai.mgr.Backends() {
		if strings.EqualFold(value, b.ID()) || strings.EqualFold(value, b.Name()) || strings.EqualFold(value, shortBackendName(b.Name())) {
			if match != "" {
				return value
			}
			match = b.ID()
		}
	}
	if match != "" {
		return match
	}
	return value
}

func (a *App) chatScheduleTask(sess ai.Session, msg ai.Message) ai.ScheduledTask {
	p := msg.ScheduleProposal
	first, _ := time.ParseInLocation(scheduleTimeLayout, p.FirstAt, time.Local)
	task := ai.ScheduledTask{
		ChatProposalID: sess.ID + "/" + msg.ID, Name: p.Name, Prompt: p.Prompt, Frequency: p.Frequency, FirstAt: first,
		BackendID: a.proposalBackendID(p.Backend), Model: p.Model, Mode: p.Mode, ExecutionTarget: p.ExecutionTarget,
		ScopeRoot: a.aiEffectiveScope(sess), Enabled: true, Approval: ai.ApprovalReview,
	}
	if task.BackendID == "" {
		task.BackendID = sess.BackendID
	}
	if task.Mode == "" {
		task.Mode = sess.Mode
	}
	if task.Mode == ai.ModeAsk || task.Mode == ai.ModePlan || sess.Approval == ai.ApprovalReadOnly {
		task.Approval = ai.ApprovalReadOnly
	}
	permission := p.Permission
	if permission == "" {
		permission = task.EffectivePermission()
	}
	if task.Mode == ai.ModeAsk || task.Mode == ai.ModePlan {
		permission = ai.ScheduleReadOnly
	}
	task.SetPermission(permission)
	if task.BackendID == sess.BackendID && task.Model == sess.Model {
		task.Effort, task.ServiceTier = sess.Effort, sess.ServiceTier
	}
	return task
}

func (a *App) aiScheduleProposalCard(c *ui.Context, p theme.Palette, sess ai.Session, msg ai.Message) {
	task := a.chatScheduleTask(sess, msg)
	var saved bool
	for _, t := range a.ai.schedules.tasks {
		if t.ChatProposalID == task.ChatProposalID {
			saved = true
			task = t
			break
		}
	}
	ui.Column(c.Key("schedule-proposal-" + msg.ID)).FillWidth().Padding(10).Gap(5).Radius(theme.RadiusRow).
		Background(p.GroupBg).BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.45)).Children(func() {
		title := a.tr("定时任务草稿", "Scheduled task draft")
		if saved {
			title = a.tr("已创建定时任务", "Scheduled task created")
		}
		ui.Text(c, title).Bold().FontSize(11).TextColor(p.AIViolet)
		ui.Text(c, task.Name).FillWidth().Wrap().Bold().FontSize(13).TextColor(p.Text)
		ui.Text(c, task.Prompt).FillWidth().Wrap().FontSize(12).TextColor(p.Text)
		backend := task.BackendID
		if b := a.ai.mgr.Backend(task.BackendID); b != nil {
			backend = b.Name()
		}
		model := task.Model
		if model == "" {
			model = a.tr("默认模型", "Default model")
		}
		target := a.tr("当前工作区", "Current workspace")
		if task.ExecutionTarget == ai.ScheduleWorktree {
			target = a.tr("独立 Git worktree", "Isolated Git worktree")
		}
		label := fmt.Sprintf("%s · %s (%s)\n%s · %s\n%s · %s", scheduleFrequencyLabel(task.Frequency), scheduleTimestamp(task.FirstAt), a.tr("本地时间", "local time"), backend, model, scheduleModeLabel(task.Mode), target)
		ui.Text(c, label).FillWidth().Wrap().FontSize(11).TextColor(p.TextMuted)
		if task.ScopeRoot != "" {
			ui.Text(c, task.ScopeRoot).FillWidth().Wrap().FontSize(11).TextColor(p.TextMuted)
		}
		if scheduleSettingRow(c, p, "chat-task-permission-"+msg.ID, a.tr("执行权限", "Execution permissions"), schedulePermissionLabel(task), false) {
			a.ai.popover = "schedules"
			a.editSchedule(task)
		}
		ui.Row(c).FillWidth().Wrap().Gap(6).Unselectable().Children(func() {
			if saved {
				if wincPillBtn(c, p, "chat-task-view-"+msg.ID, a.tr("查看任务", "View task"), false) {
					a.ai.popover = "schedules"
					a.editSchedule(task)
				}
				return
			}
			confirmLabel := a.tr("确认创建", "Create task")
			if task.Permission == ai.ScheduleAutomatic {
				confirmLabel = a.tr("确认自动执行并创建", "Create with automatic execution")
			}
			if wincPillBtn(c, p, "chat-task-create-"+msg.ID, confirmLabel, true) {
				if !task.FirstAt.After(time.Now()) {
					a.ai.popover = "schedules"
					a.editSchedule(task)
					a.ai.schedules.message = a.tr("首次执行时间已过，请选一个未来时间。", "The first run is in the past. Choose a future time.")
				} else {
					a.saveAISchedule(task, func(err error) {
						if err != nil {
							a.notifyToast(a.tr("保存任务失败", "Could not save task"), scheduleErrorText(err), "error")
							return
						}
						a.notifyToast(a.tr("已创建定时任务", "Scheduled task created"), task.Name, "success")
					})
				}
			}
			if wincPillBtn(c, p, "chat-task-edit-"+msg.ID, a.tr("调整设置", "Edit settings"), false) {
				a.ai.popover = "schedules"
				a.editSchedule(task)
			}
		})
	})
}
