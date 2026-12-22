package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/theme"
)

type commandApprovalUI struct {
	dialog            *commandGrantDialog
	checkingID        string
	expanded          string
	selected          string
	dismissed         map[string]string // session ID → most recently dismissed failure
	addDir            string
	announced         string
	announcedQuestion string
}

type commandFailure struct {
	id    string
	calls []*ai.ToolCallBlock
}

// Clicking a notification or the status bar navigates to the originating
// conversation. It must never resolve a permission or reuse a stale ID.
func (a *App) showCommandApproval(r *ai.PendingApproval) {
	if r == nil || a.ai.mgr == nil {
		return
	}
	if current := a.ai.mgr.PendingApproval(r.SessionID); current == nil || current.ID != r.ID {
		return
	}
	if a.ai.mgr.IsRunningTask(r.SessionID) {
		for _, run := range a.ai.schedules.running {
			if run.SessionID == r.SessionID {
				a.openPendingSchedule(run)
				return
			}
		}
	}
	a.gitLogMax = false
	a.ai.show = true
	a.ai.popover = ""
	a.selectAIConversation(r.SessionID)
}

func (a *App) showPendingQuestion(q *ai.PendingQuestion) {
	if q == nil || a.ai.mgr == nil {
		return
	}
	if current := a.ai.mgr.PendingQuestion(q.SessionID); current == nil || current.ID != q.ID {
		return
	}
	if a.ai.mgr.IsRunningTask(q.SessionID) {
		for _, run := range a.ai.schedules.running {
			if run.SessionID == q.SessionID {
				a.openPendingSchedule(run)
				return
			}
		}
	}
	a.gitLogMax = false
	a.ai.show = true
	a.ai.popover = ""
	a.selectAIConversation(q.SessionID)
}

func (a *App) notifyCommandApproval() {
	mgr := a.ai.mgr
	if mgr == nil {
		return
	}
	if r := mgr.AnyPendingApproval(); r != nil && r.ID != a.ai.commands.announced {
		a.ai.commands.announced = r.ID
		if !(a.ai.show && !a.gitLogMax && a.ai.activeID == r.SessionID && a.ai.popover == "") {
			title := a.tr("操作等待审批", "Action awaiting approval")
			detail := strings.TrimSpace(r.ToolName)
			if r.Provider != "" {
				if detail != "" {
					detail = r.Provider + " · " + detail
				} else {
					detail = r.Provider
				}
			}
			if r.Command != nil {
				title = a.tr("命令等待审批", "Command awaiting approval")
				if r.Command.OutsideWorkspace {
					detail += " · " + a.tr("工作区外", "Outside workspace")
				} else if r.Command.Project != "" {
					detail += " · " + r.Command.Project
				}
			} else if target := strings.TrimSpace(r.Target); target != "" {
				if detail != "" {
					detail += " · " + target
				} else {
					detail = target
				}
			}
			reqCopy := r
			a.pendingToasts = append(a.pendingToasts, ui.Toast{
				Title: title, Description: detail, Type: "warning", Action: a.tr("查看请求", "Review request"),
				OnAction: func() {
					if a.ai.mgr == mgr {
						a.showCommandApproval(reqCopy)
					}
				},
			})
		}
	}
	if q := mgr.AnyPendingQuestion(); q != nil && q.ID != a.ai.commands.announcedQuestion {
		a.ai.commands.announcedQuestion = q.ID
		if !(a.ai.show && !a.gitLogMax && a.ai.activeID == q.SessionID && a.ai.popover == "") {
			detail := strings.TrimSpace(q.Header)
			if detail == "" {
				detail = strings.TrimSpace(q.Question)
			}
			if runes := []rune(detail); len(runes) > 64 {
				detail = string(runes[:64]) + "…"
			}
			qCopy := q
			a.pendingToasts = append(a.pendingToasts, ui.Toast{
				Title: a.tr("AI 等待你的回答", "Agent waiting for input"), Description: detail, Type: "warning", Action: a.tr("查看问题", "Answer"),
				OnAction: func() {
					if a.ai.mgr == mgr {
						a.showPendingQuestion(qCopy)
					}
				},
			})
		}
	}
}

// Only show recovery for the latest unanswered failure. An old error in an
// imported transcript or a subsequently successful command is never actionable.
func (a *App) latestCommandFailure(s ai.Session) *commandFailure {
	if len(s.Messages) == 0 || s.ForceReadOnly || s.Mode == ai.ModeAsk || s.Mode == ai.ModePlan || s.Approval == ai.ApprovalReadOnly {
		return nil
	}
	m := s.Messages[len(s.Messages)-1]
	if m.Role != "assistant" {
		return nil
	}
	var f commandFailure
	for _, b := range m.Blocks {
		t := b.Tool
		if t == nil || t.Running {
			continue
		}
		if t.BlockedCommand != nil && t.IsError {
			f.id = m.ID + "/" + t.ID
			f.calls = append(f.calls, t)
		} else if !t.ReadOnly {
			f = commandFailure{}
		}
	}
	if len(f.calls) == 0 || a.ai.commands.dismissed[s.ID] == f.id {
		return nil
	}
	return &f
}

func (a *App) dismissCommandFailure(sid, id string) {
	if a.ai.commands.dismissed == nil {
		a.ai.commands.dismissed = make(map[string]string)
	}
	a.ai.commands.dismissed[sid] = id
	a.ai.commands.expanded = ""
	a.ai.commands.selected = ""
}

func (a *App) commandMetadata(c *ui.Context, p theme.Palette, cmd *ai.CommandContext) {
	name := cmd.Project
	if name == "" && cmd.TargetDir != "" {
		name = filepath.Base(cmd.TargetDir)
	}
	if name == "" {
		name = a.tr("目录未确定", "Unknown directory")
	}
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
		theme.DrawIcon(c, theme.IconFolder, 12, p.TextMuted)
		ui.Text(c, name).Bold().FontSize(12).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		tag := ""
		if cmd.OutsideWorkspace {
			tag = a.tr("工作区外", "Outside workspace")
		} else if cmd.ScopeRoot != "" && cmd.Project != "" && cmd.Project != cmd.ScopeRoot {
			tag = a.tr("超出 AI 范围", "Outside AI scope")
		}
		if tag != "" {
			ui.Text(c, tag).Bold().FontSize(10.5).TextColor(p.Warning).SingleLine().Background(p.Warning.Alpha(.13)).Padding(2, 6).Radius(4)
		}
	})
	if cmd.Directory != "" {
		ui.Text(c, a.tr("工作目录  ", "Working directory  ")+cmd.Directory).FillWidth().Wrap().Selectable().FontSize(11).TextColor(p.TextMuted)
	}
	if cmd.TargetDir != "" && cmd.TargetDir != cmd.Directory {
		ui.Text(c, a.tr("切换至  ", "Changes to  ")+cmd.TargetDir).FillWidth().Wrap().Selectable().FontSize(11).TextColor(p.Text)
	}
	if cmd.ScopeRoot != "" {
		ui.Text(c, a.tr("请求时的 AI 范围  ", "AI scope when requested  ")+cmd.ScopeRoot).FillWidth().Wrap().FontSize(11).TextColor(p.TextMuted)
	}
}

func commandCode(c *ui.Context, p theme.Palette, text string) {
	ui.Column(c).FillWidth().Padding(8).Background(p.FrameBg).Radius(5).BorderWidth(1).BorderColor(p.Border).Children(func() {
		ui.Text(c, text).FillWidth().Wrap().Selectable().Font("monospace").FontSize(11.5).TextColor(p.Text)
	})
}

// Keep the actions outside the detail scroll so even long heredocs cannot
// push the decision off screen. Command approval only answers the provider.
func (a *App) commandCard(c *ui.Context, p theme.Palette, key, title, source string, details, actions func()) {
	_, h := a.viewportSize(c)
	ui.Column(c.Key("ai-command-"+key)).FillWidth().Shrink(0).Padding(10, 12).Gap(8).
		Background(p.Warning.Alpha(.065)).BorderWidth(1, 0, 0, 0).BorderColor(p.Warning.Alpha(.62)).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
			theme.DrawIcon(c, theme.IconAlert, 14, p.Warning)
			ui.Text(c, title).Bold().FontSize(12.5).TextColor(p.Text).Grow(1).MinWidth(0).Wrap()
			ui.Text(c, source).FontSize(10.5).TextColor(p.TextMuted).MaxWidth(110).SingleLine().Ellipsis("…").Tooltip(source)
		})
		ui.Scroll(c.Key("cmd-scroll-" + key)).FillWidth().MaxHeight(max(84, min(292, h*.36-44))).Children(func() {
			ui.Column(c).FillWidth().Gap(6).Padding(0, 4, 0, 0).Children(details)
		})
		actions()
	})
}

func (a *App) aiCommandRequest(c *ui.Context, p theme.Palette, r *ai.PendingApproval) {
	cmd := r.Command
	paused := a.ai.mgr.CommandApprovalPaused(r.SessionID)
	checking := a.ai.commands.checkingID == r.ID
	title := a.tr("允许执行这条命令吗？", "Allow this command?")
	if g := r.Grant; g != nil && g.IsGitWrite() {
		n := len(g.Files)
		files := a.tr("%d 个文件", "%d files")
		if n == 1 {
			files = a.tr("%d 个文件", "%d file")
		}
		count := fmt.Sprintf(files, n)
		if g.Kind == ai.GrantGitAdd {
			title = fmt.Sprintf(a.tr("允许暂存 %s吗？", "Allow staging %s?"), count)
		} else {
			title = fmt.Sprintf(a.tr("允许提交暂存区中的 %s吗？", "Allow committing %s from the staging area?"), count)
		}
	}
	a.commandCard(c, p, r.ID, title, r.Provider, func() {
		reason := r.Reason
		if UILocale() == "en" && r.ReasonEN != "" {
			reason = r.ReasonEN
		}
		if reason != "" {
			ui.Text(c, reason).FillWidth().Wrap().FontSize(11.5).TextColor(p.TextMuted)
		}
		a.commandMetadata(c, p, cmd)
		if r.Grant != nil && r.Grant.Branch != "" {
			ui.Text(c, a.tr("Git 分支  ", "Git branch  ")+r.Grant.Branch).FillWidth().Wrap().Selectable().FontSize(11).TextColor(p.Text)
		}
		if cmd.Complete() {
			commandCode(c, p, cmd.Text)
			if r.Grant != nil && r.Grant.Kind == ai.GrantGitCommit {
				ui.Text(c, a.tr("当前暂存文件", "Currently staged files")).Bold().FontSize(11).TextColor(p.TextMuted)
				commandCode(c, p, strings.Join(r.Grant.Files, "\n"))
			}
			if r.Grant == nil && !paused {
				ui.Text(c, a.tr("此命令需要逐次确认。", "This command requires individual approval.")).FillWidth().Wrap().FontSize(11).TextColor(p.Warning)
			}
		} else {
			ui.Text(c, a.tr("未提供完整命令", "Full command unavailable")).FontSize(11).TextColor(p.Warning)
			commandCode(c, p, strings.TrimSpace(r.Target+"\n"+r.InputJSON))
		}
	}, func() {
		ui.Row(c).FillWidth().Gap(7).AlignItems(ui.Center).Wrap().Children(func() {
			status := a.tr("等待审批", "Pending")
			if paused {
				status = a.tr("只读模式，命令审批已暂停", "Command approval paused in read-only mode")
			}
			if checking {
				status = a.tr("正在核对授权范围…", "Checking scope…")
			}
			if checking || paused || r.Grant == nil || a.ai.width >= 380 {
				ui.Text(c, status).FontSize(11).Bold().TextColor(p.Warning).Wrap()
			}
			if cmd.Complete() && wincIconBtn(c, p, "cmd-copy-"+r.ID, theme.IconCopy, 20, false, false, a.tr("复制完整命令", "Copy command")) {
				c.WriteClipboard(cmd.Text)
			}
			ui.Box(c).Grow(1)
			snoozeLbl := a.tr("稍后", "Snooze")
			if r.Snoozed {
				snoozeLbl = a.tr("已稍后", "Snoozed")
			}
			if wincPillBtn(c, p, "cmd-snooze-"+r.ID, snoozeLbl, false) {
				a.ai.mgr.SnoozeApproval(r.SessionID, r.ID, time.Now().Add(15*time.Minute))
				a.publishWindowAttentionToHub()
				a.statusMsg = a.tr("已暂停该审批提醒 15 分钟（任务仍处于等待状态）", "Snoozed approval alerts for 15m (task remains blocked)")
			}
			if wincPillBtn(c, p, "cmd-deny-"+r.ID, a.tr("拒绝", "Deny"), false) {
				a.ai.mgr.ResolveApprovalRequest(r, ai.DecisionDeny)
				a.publishWindowAttentionToHub()
			}
			if !paused && !checking && r.Grant != nil && wincPillBtn(c, p, "cmd-remember-"+r.ID, a.tr("本会话允许…", "Allow for session…"), false) {
				a.ai.commands.dialog = &commandGrantDialog{session: r.SessionID, request: r.ID}
			}
			if !paused && !checking && cmd.Complete() && wincPillBtn(c, p, "cmd-allow-"+r.ID, a.tr("仅允许本次", "Allow once"), true) {
				a.allowChatCommand(r, ai.DecisionAllowOnce, false)
				a.publishWindowAttentionToHub()
			}
		})
	})
}

func (a *App) aiCommandFailure(c *ui.Context, p theme.Palette, s ai.Session, f *commandFailure, running bool) {
	selected := len(f.calls) - 1
	for i, call := range f.calls {
		if a.ai.commands.selected == f.id+"/"+call.ID {
			selected = i
			break
		}
	}
	last := f.calls[selected]
	cmd := *last.BlockedCommand
	// The user may have attached the directory since the failed call.
	attached := false
	if cmd.OutsideWorkspace {
		if root, _, ok := a.eng.RootForAbsPath(cmd.TargetDir); ok && root.Dir == cmd.TargetDir {
			cmd.Project, cmd.OutsideWorkspace, attached = root.Name, false, true
		}
	}
	a.commandCard(c, p, f.id, a.tr("未收到审批请求", "No approval request received"), last.Name, func() {
		ui.Text(c, last.Output).FillWidth().Wrap().Font("monospace").FontSize(11).TextColor(p.Warning)
		explanation := a.tr("工具要求确认，但 Gode 没有收到可批准的请求。切换模式不会自动重试。", "The tool required approval but sent no request. Changing modes will not retry it.")
		if attached {
			explanation = a.tr("已加入工作区。原命令未执行，可通过 Gode 编辑工具提出修改并审阅差异。", "Project attached. The command did not run. Use Gode editing tools to review proposed changes.")
		}
		ui.Text(c, explanation).FillWidth().Wrap().FontSize(11.5).TextColor(p.TextMuted)
		a.commandMetadata(c, p, &cmd)
		expanded := a.ai.commands.expanded == f.id
		row := ui.ButtonBase(c.Key("cmd-history-"+f.id)).FillWidth().Height(25).Gap(6).Padding(0, 6).Background(p.GroupBg).Radius(4).Cursor(ui.CursorPointer)
		row.Children(func() {
			arrow := theme.IconChevR
			if expanded {
				arrow = theme.IconChevD
			}
			theme.DrawIcon(c, arrow, 11, p.TextMuted)
			ui.Text(c, a.tr("命令记录", "Command history")).Grow(1).Bold().FontSize(11).TextColor(p.Text)
			if len(f.calls) > 1 {
				ui.Textf(c, a.tr("第 %d 次", "Attempt %d"), selected+1).FontSize(10.5).TextColor(p.TextMuted)
			}
			ui.Textf(c, a.tr("%d 次未执行", "%d blocked"), len(f.calls)).FontSize(11).TextColor(p.Warning)
		})
		if row.Clicked() {
			a.ai.commands.expanded = f.id
			if expanded {
				a.ai.commands.expanded = ""
			}
		}
		if expanded {
			if len(f.calls) > 1 {
				ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
					for i, call := range f.calls {
						if wincPillBtn(c, p, "cmd-attempt-"+call.ID, fmt.Sprintf(a.tr("查看第 %d 次", "View attempt %d"), i+1), selected == i) {
							a.ai.commands.selected = f.id + "/" + call.ID
							a.ai.commands.expanded = ""
						}
					}
				})
			}
			for i, t := range f.calls {
				ui.Textf(c, "%d · %s · %s", i+1, t.Name, t.BlockedCommand.Directory).FontSize(11).TextColor(p.TextMuted).FillWidth().Wrap()
				commandCode(c, p, t.BlockedCommand.Text)
			}
		}
	}, func() {
		if !running && (cmd.OutsideWorkspace || cmd.Replayable || attached) {
			ui.Row(c).FillWidth().Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
				if cmd.OutsideWorkspace && wincPillBtn(c, p, "cmd-add", a.tr("加入工作区…", "Add to workspace…"), true) {
					a.ai.commands.addDir = cmd.TargetDir
				}
				if attached && wincPillBtn(c, p, "cmd-edit", a.tr("请求编辑建议", "Request edits"), true) {
					a.draftCommandFollowUp(c, s.ID, f.id, a.tr("请在刚加入的项目中使用 Gode 编辑工具提出修改，保留差异供我审阅。不要运行之前的命令。", "Use Gode editing tools in the newly attached project and leave the changes for my review. Do not run the previous command."))
				}
				if cmd.Replayable && cmd.Complete() && wincPillBtn(c, p, "cmd-terminal", a.tr("在终端确认…", "Review in terminal…"), false) {
					shell := "bash"
					if strings.EqualFold(last.Name, "sh") || strings.EqualFold(last.Name, "shell") {
						shell = "sh"
					}
					a.ai.terminalCommand = &chatTerminalCommand{shell: shell, code: cmd.Text, dir: cmd.Directory, sessionID: s.ID, failureID: f.id}
				}
			})
		}
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			if !running && wincPillBtn(c, p, "cmd-retry", a.tr("重新请求审批", "Request approval again"), false) {
				a.draftCommandFollowUp(c, s.ID, f.id, a.tr("请重新发起一次命令审批，并等我确认。若无法发出审批请求，请停止，不要改写或重试命令。", "Request command approval once and wait for confirmation. If no request can be sent, stop without changing or retrying the command."))
			}
			ui.Box(c).Grow(1)
			label := a.tr("关闭", "Dismiss")
			if running {
				label = a.tr("停止任务", "Stop task")
			}
			if wincPillBtn(c, p, "cmd-stop", label, false) {
				if running {
					a.stopAITurnPreservingQueue(s.ID)
				}
				a.dismissCommandFailure(s.ID, f.id)
			}
		})
	})
}

func (a *App) draftCommandFollowUp(c *ui.Context, sid, id, text string) {
	a.restoreQueuedPromptToComposer(ai.QueuedPrompt{Text: text})
	a.ai.composer.Focus(c)
	a.ai.focusComposerEnd = true
	a.dismissCommandFailure(sid, id)
	a.statusMsg = a.tr("已填入草稿，发送前请核对。", "Draft ready. Review it before sending.")
}

func (a *App) commandAddDialog(c *ui.Context, p theme.Palette) {
	dir := a.ai.commands.addDir
	open, add := true, false
	w, h := a.viewportSize(c)
	wincDialog(c, p, &open, min(450, w-32), 0, true, func() {
		ui.Column(c.Key("cmd-add-confirm")).FillWidth().Padding(16).Gap(12).Children(func() {
			ui.Text(c, a.tr("将此项目加入工作区？", "Add this project to the workspace?")).Bold().FontSize(14).TextColor(p.Text)
			ui.Scroll(c).FillWidth().MaxHeight(max(60, h-240)).Children(func() {
				ui.Text(c, dir).FillWidth().Wrap().Selectable().FontSize(12).TextColor(p.Text)
			})
			desc := fmt.Sprintf(a.tr("加入后，工作区包含 %d 个项目。AI 可通过工作区工具访问该目录。不会执行原命令或授予命令权限。", "The workspace will contain %d projects. AI workspace tools will have access to this directory. This does not run or approve the command."), len(a.eng.WorkspaceRoots())+1)
			ui.Text(c, desc).FillWidth().Wrap().FontSize(12).TextColor(p.TextMuted)
			ui.Row(c).FillWidth().Gap(8).Justify(ui.End).Children(func() {
				if wincPillBtn(c, p, "cmd-add-cancel", a.tr("取消", "Cancel"), false) {
					open = false
				}
				add = wincPillBtn(c, p, "cmd-add-ok", a.tr("确认加入", "Confirm add"), true)
			})
		})
	})
	if !open || add {
		a.ai.commands.addDir = ""
	}
	if open && add {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			a.notifyToast(a.tr("目录不可用，未加入工作区", "Directory unavailable. Workspace unchanged."), dir, "warning")
			return
		}
		a.addFolderToWorkspace(dir)
	}
}
