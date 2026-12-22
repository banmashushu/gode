package ui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/ai"
	"gode/internal/theme"
)

func (a *App) aiPlanProposalCard(c *ui.Context, p theme.Palette, sess ai.Session, msg ai.Message, running bool, mdOpts *markdown.Options) {
	plan := msg.PlanProposal
	if plan == nil || strings.TrimSpace(plan.Content) == "" {
		return
	}
	if a.ai.planExpanded == nil {
		a.ai.planExpanded = make(map[string]bool)
	}
	expanded, custom := a.ai.planExpanded[msg.ID]
	if !custom {
		expanded = plan.Status == ai.PlanStatusPending
	}

	accentCol := p.AIViolet
	borderCol := p.AIViolet.Alpha(0.42)
	badgeBg := p.AIViolet.Alpha(0.14)
	badgeText := a.tr("实施规划", "Implementation Plan")
	icon := theme.IconAI
	switch plan.Status {
	case ai.PlanStatusApproved:
		accentCol = p.Success
		borderCol = p.Success.Alpha(0.38)
		badgeBg = p.Success.Alpha(0.14)
		badgeText = a.tr("已批准执行", "Approved")
		icon = theme.IconCheck
	case ai.PlanStatusDismissed:
		accentCol = p.TextMuted
		borderCol = p.Border
		badgeBg = p.Border.Alpha(0.45)
		badgeText = a.tr("已忽略", "Dismissed")
		icon = theme.IconFile
	}

	title := strings.TrimSpace(plan.Title)
	if title == "" {
		title = a.tr("实施规划", "Implementation Plan")
	}

	ui.Column(c.Key("ai-plan-card-" + msg.ID)).FillWidth().Radius(theme.RadiusRow).
		Background(p.GroupBg.Alpha(0.78)).BorderWidth(1).BorderColor(borderCol).Clip().Children(func() {
		// Top accent bar to visually distinguish the Plan Card from regular chat text.
		ui.Box(c).FillWidth().Height(2.5).Background(accentCol)

		// Header row: status badge + step count + copy + expand/collapse toggle.
		ui.Row(c.Key("hdr")).FillWidth().Padding(8, 10, 4, 10).Gap(6).AlignItems(ui.Center).Unselectable().Children(func() {
			toggleLabel := a.tr("收起规划", "Collapse plan")
			if !expanded {
				toggleLabel = a.tr("展开规划", "Expand plan")
			}
			toggle := ui.Row(c.Key("toggle")).Grow(1).MinWidth(0).Gap(6).AlignItems(ui.Center).
				Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(toggleLabel)
			toggle.Children(func() {
				ui.Row(c).Height(18).Padding(0, 6).Gap(4).AlignItems(ui.Center).Radius(4).Background(badgeBg).Shrink(0).Children(func() {
					theme.DrawIcon(c, icon, 10, accentCol)
					ui.Text(c, badgeText).FontSize(10.5).Bold().TextColor(accentCol).SingleLine()
				})
				if len(plan.Steps) > 0 {
					ui.Row(c).Height(18).Padding(0, 5).AlignItems(ui.Center).Radius(4).Background(p.Border.Alpha(0.45)).Shrink(0).Children(func() {
						ui.Textf(c, a.tr("%d 步", "%d steps"), len(plan.Steps)).FontSize(10).TextColor(p.TextMuted).SingleLine()
					})
				}
				if plan.FilePath != "" {
					ui.Text(c, filepath.Base(plan.FilePath)).FontSize(10).TextColor(p.TextDim).
						Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(plan.FilePath)
				} else {
					ui.Box(c).Grow(1)
				}
				chev := theme.IconChevR
				if expanded {
					chev = theme.IconChevD
				}
				theme.DrawIcon(c, chev, 10, p.TextMuted)
			})
			if toggle.Clicked() {
				a.ai.planExpanded[msg.ID] = !expanded
				a.pauseAIStreamAutoScroll()
				toggle.ScrollIntoView()
			}
			openBtn := ui.Row(c.Key("ai-plan-open-"+msg.ID)).Height(20).Padding(0, 5).Gap(3).
				AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer).
				Role(ui.RoleButton).Label(a.tr("在编辑器打开规划", "Open plan in editor")).
				Tooltip(a.tr("在编辑器预览规划全文", "Open full plan in editor preview"))
			if openBtn.Hovered() {
				openBtn.Background(p.Hover)
			}
			openBtn.Children(func() {
				theme.DrawIcon(c, theme.IconFile, 10.5, p.TextMuted)
			})
			if openBtn.Clicked() {
				a.openAIPlanInEditor(msg.ID, plan)
			}
			a.aiCopyActionButton(c, p,
				"ai-plan-copy-"+msg.ID,
				"plan:"+msg.ID,
				plan.Content,
				a.tr("复制规划", "Copy plan"),
				a.tr("复制规划全文 (Markdown)", "Copy full plan (Markdown)"),
				a.tr("已复制规划", "Copied plan"),
			)
		})

		// Plan title (always visible even when collapsed).
		titlePadBottom := float32(6)
		if !expanded && plan.Summary == "" {
			titlePadBottom = 9
		}
		ui.Column(c).FillWidth().Padding(0, 10, titlePadBottom, 10).Gap(3).Children(func() {
			ui.Text(c, title).FillWidth().FontSize(max(float32(12), a.aiChatFontSize())).Bold().TextColor(p.Text).Wrap()
			if !expanded && plan.Summary != "" {
				ui.Text(c, plan.Summary).FillWidth().FontSize(11).TextColor(p.TextMuted).SingleLine().Ellipsis("…").Tooltip(plan.Summary)
			}
		})

		// Full Markdown plan body when expanded (deduplicating a leading heading
		// that already matches the card title row above).
		if expanded {
			bodyMD := planCardBodyMarkdown(title, plan.Content)
			if bodyMD != "" {
				ui.Box(c).FillWidth().Height(1).Background(p.Border.Alpha(0.65))
				ui.Column(c.Key("body")).FillWidth().Padding(8, 10).Selectable().Children(func() {
					markdown.View(c.Key("ai-plan-md-"+msg.ID), bodyMD, mdOpts).FillWidth()
				})
			}
		}

		// Interactive approval footer while pending review.
		if plan.Status == ai.PlanStatusPending && !running && a.ai.popover != "schedules" {
			ui.Box(c).FillWidth().Height(1).Background(p.Border.Alpha(0.65))
			ui.Row(c.Key("actions")).FillWidth().Wrap().Gap(6).Padding(7, 10, 9, 10).AlignItems(ui.Center).Unselectable().Children(func() {
				if wincPillBtn(c, p, "ai-plan-approve-"+msg.ID, a.tr("批准并开始实施", "Approve & Implement"), true) {
					a.approveAIPlanProposal(sess, msg)
				}
				if wincPillBtn(c, p, "ai-plan-revise-"+msg.ID, a.tr("提出修改意见", "Request Changes"), false) {
					prefix := a.tr("关于上面的规划，我想调整以下几点：\n", "Regarding the plan above, please adjust:\n")
					a.setComposerTextProgrammatic(prefix, ComposerEditProgram)
					a.ai.focusComposerEnd = true
					a.ai.popover = ""
					a.ai.composer.Focus(c)
				}
				if wincPillBtn(c, p, "ai-plan-dismiss-"+msg.ID, a.tr("暂不执行", "Dismiss"), false) {
					a.dismissAIPlanProposal(sess.ID, msg.ID)
				}
			})
		}
	})
}

func (a *App) refreshSessionAfterPlanConflict(wsRoot, sessionID string) {
	if a == nil || a.ai.mgr == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	mgr := a.ai.mgr
	expectedOwnerEpoch, curWS, expectedDelSeq, running, ok := mgr.SessionRemountBaseline(sessionID)
	if !ok || running {
		return
	}
	store := mgr.Store()
	if store == nil {
		return
	}
	if isEmptyWorkspacePath(wsRoot) {
		wsRoot = curWS
	}
	if isEmptyWorkspacePath(wsRoot) {
		return
	}
	loaded, err := store.Load(wsRoot, sessionID)
	if err != nil || loaded == nil {
		if errors.Is(err, os.ErrNotExist) {
			a.reconcileRecoveredComposerForSession(sessionID)
		}
		return
	}
	newOwnerEpoch, _, remountErr := mgr.RemountSessionIfContinuous(sessionID, expectedOwnerEpoch, curWS, expectedDelSeq, loaded)
	if remountErr != nil {
		// Non-continuous remount: never disturb a running/closed session or
		// roll back to a stale disk commit.
		if errors.Is(remountErr, ai.ErrSessionBusy) || errors.Is(remountErr, ai.ErrManagerClosed) || errors.Is(remountErr, ai.ErrSessionVersionConflict) {
			return
		}
		if coordPol, hasCoord := store.LatestPolicyStateForWorkspace(wsRoot, sessionID); hasCoord && coordPol.Initialized && coordPol.Deleted {
			a.reconcileRecoveredComposerForSession(sessionID)
			return
		}
		// If the session was deleted+recreated or moved workspace on disk and
		// no concurrent local remount/turn raced ahead, mount the fresh session
		// WITHOUT migrating old OriginKeys or ambiguous composer spans.
		if mgr.SessionEpoch(sessionID) == expectedOwnerEpoch && !mgr.IsRunning(sessionID) {
			mgr.PutSession(loaded)
			a.reconcileRecoveredComposerForSession(sessionID)
		}
		return
	}
	a.migrateComposerOwnerEpochForSession(mgr, sessionID, expectedOwnerEpoch, newOwnerEpoch)
	a.reconcileRecoveredComposerForSession(sessionID)
}

func (a *App) approveAIPlanProposal(sess ai.Session, msg ai.Message) {
	if a.ai.mgr == nil || msg.PlanProposal == nil {
		return
	}
	if a.isSessionContractReadOnly(sess) {
		a.refuseReadOnlyModeEscalation()
		return
	}
	ok, err := a.ai.mgr.ApprovePlanProposalAndSwitchModeErr(sess.ID, msg.ID)
	if err != nil || !ok {
		a.refreshSessionAfterPlanConflict(sess.WorkspaceRoot, sess.ID)
		a.ai.sessionsDirty.Store(true)
		var detail string
		switch {
		case errors.Is(err, ai.ErrPlanProposalNotPending):
			detail = a.tr("该实施规划已被处理或不再处于待批准状态，已刷新最新会话状态。", "This plan proposal is no longer pending; refreshed latest conversation state.")
		case errors.Is(err, ai.ErrSessionVersionConflict):
			detail = a.tr("该会话已在其他窗口更新，请确认最新规划后再批准执行。", "This session was updated in another window; review the latest plan before approving.")
		case errors.Is(err, ai.ErrSessionReplaced):
			detail = a.tr("该会话已被删除或替换，无法批准此规划。", "This session was deleted or replaced; cannot approve this plan.")
		case errors.Is(err, ai.ErrSessionPolicyDrift):
			detail = a.tr("该会话已切换为只读模式，无法批准并进入实施。", "This session is now read-only; cannot approve and implement.")
		case err != nil:
			detail = err.Error()
		default:
			detail = a.tr("未找到待批准的规划，请刷新后重试。", "Pending plan proposal not found; please refresh and retry.")
		}
		a.statusMsg = detail
		a.notifyToast(a.tr("无法批准规划", "Plan Approval Failed"), detail, "warning")
		return
	}
	if a.ai.planExpanded == nil {
		a.ai.planExpanded = make(map[string]bool)
	}
	a.ai.planExpanded[msg.ID] = false
	a.ai.sessionsDirty.Store(true)
	rt := a.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID)
	if rt == nil || rt.Session == nil {
		return
	}
	prompt := a.tr(
		"已批准上述实施规划，请按规划步骤开始实施代码改动，并同步更新任务进度清单及验证测试。",
		"Plan approved. Please implement the changes step by step, keep the task progress checklist updated, and verify with tests.",
	)
	if title := strings.TrimSpace(msg.PlanProposal.Title); title != "" {
		prompt = fmt.Sprintf(a.tr(
			"已批准规划《%s》，请按规划步骤开始实施代码改动，并同步更新任务进度清单及验证测试。",
			"Approved plan %q. Please implement the changes step by step, keep the task progress checklist updated, and verify with tests.",
		), title)
	}
	a.sendRawAIPrompt(rt.Session, prompt)
}

func (a *App) dismissAIPlanProposal(sessionID, msgID string) {
	if a.ai.mgr == nil {
		return
	}
	wsRoot := ""
	if snap, ok := a.ai.mgr.SessionSnapshot(sessionID); ok {
		wsRoot = snap.WorkspaceRoot
	}
	ok, err := a.ai.mgr.SetPlanProposalStatusErr(sessionID, msgID, ai.PlanStatusDismissed)
	if err != nil || !ok {
		a.refreshSessionAfterPlanConflict(wsRoot, sessionID)
		a.ai.sessionsDirty.Store(true)
		var detail string
		switch {
		case errors.Is(err, ai.ErrPlanProposalNotPending):
			detail = a.tr("该实施规划已被处理，已刷新最新会话状态。", "This plan proposal was already handled; refreshed latest conversation state.")
		case errors.Is(err, ai.ErrSessionVersionConflict):
			detail = a.tr("该会话已在其他窗口更新，请确认最新规划后再操作。", "This session was updated in another window; review the latest plan before dismissing.")
		case errors.Is(err, ai.ErrSessionReplaced):
			detail = a.tr("该会话已被删除或替换，无法忽略此规划。", "This session was deleted or replaced; cannot dismiss this plan.")
		case err != nil:
			detail = err.Error()
		default:
			detail = a.tr("未找到待处理的规划，已刷新会话状态。", "Pending plan proposal not found; refreshed conversation state.")
		}
		a.statusMsg = detail
		a.notifyToast(a.tr("无法更新规划状态", "Plan Update Failed"), detail, "warning")
		return
	}
	if a.ai.planExpanded == nil {
		a.ai.planExpanded = make(map[string]bool)
	}
	a.ai.planExpanded[msgID] = false
	a.ai.sessionsDirty.Store(true)
}

// planCardBodyMarkdown trims a leading Markdown heading from content when it
// duplicates title, avoiding two stacked identical titles inside the expanded card.
func planCardBodyMarkdown(title, content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" || title == "" {
		return trimmed
	}
	firstLine, rest, hasRest := strings.Cut(trimmed, "\n")
	line := strings.TrimSpace(firstLine)
	if !strings.HasPrefix(line, "#") {
		return trimmed
	}
	heading := strings.TrimSpace(strings.TrimLeft(line, "#"))
	heading = strings.ReplaceAll(heading, "**", "")
	heading = strings.ReplaceAll(heading, "__", "")
	heading = strings.ReplaceAll(heading, "`", "")
	if strings.EqualFold(strings.TrimSpace(heading), strings.TrimSpace(title)) {
		if !hasRest {
			return ""
		}
		return strings.TrimSpace(rest)
	}
	return trimmed
}

// openAIPlanInEditor opens the plan Markdown in a read-only full-width editor
// Markdown Preview tab (reusing plan.FilePath when present, otherwise writing a
// clean temp preview file under os.TempDir()/gode-plans so the repo stays clean).
func (a *App) openAIPlanInEditor(msgID string, plan *ai.PlanProposal) {
	if plan == nil || strings.TrimSpace(plan.Content) == "" {
		return
	}
	targetPath := ""
	if p := strings.TrimSpace(plan.FilePath); p != "" {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			targetPath = p
		}
	}
	if targetPath == "" {
		dir := filepath.Join(os.TempDir(), "gode-plans")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			a.notifyToast(a.tr("打开规划失败", "Open Plan Failed"), err.Error(), "error")
			return
		}
		name := sanitizePlanFilename(plan.Title, msgID)
		targetPath = filepath.Join(dir, name+".md")
		body := strings.TrimSpace(plan.Content) + "\n"
		if err := os.WriteFile(targetPath, []byte(body), 0o600); err != nil {
			a.notifyToast(a.tr("打开规划失败", "Open Plan Failed"), err.Error(), "error")
			return
		}
		// If this preview file was already open, close & reopen so fresh content loads cleanly.
		if _, already := a.tabs[filepath.Clean(targetPath)]; already {
			a.closeTab(filepath.Clean(targetPath))
		}
	}
	a.mdPreviewMode = 1
	a.openFileTab(targetPath)
}

func sanitizePlanFilename(title, msgID string) string {
	var sb strings.Builder
	for _, r := range strings.TrimSpace(title) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			sb.WriteRune(r)
		case r == '-' || r == '_' || r == ' ':
			sb.WriteByte('-')
		}
		if sb.Len() >= 48 {
			break
		}
	}
	slug := strings.Trim(sb.String(), "-")
	if slug == "" {
		slug = "plan"
	}
	idPart := strings.TrimSpace(msgID)
	if len(idPart) > 16 {
		idPart = idPart[len(idPart)-16:]
	}
	if idPart != "" {
		return slug + "-" + idPart
	}
	return slug
}
