package ui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/theme"
)

type workspaceReviewDecision struct {
	file   engine.AgentFileReview
	revert bool
}

func (a *App) aiReviewTray(c *ui.Context, p theme.Palette, session string, files []engine.AgentFileReview) {
	added, deleted, shared := 0, 0, 0
	for _, f := range files {
		added += f.Added
		deleted += f.Deleted
		if f.Shared() {
			shared++
		}
	}
	expanded := a.ai.reviewTrayExpanded[session]
	ui.Column(c.Key("ai-review-"+session)).FillWidth().Shrink(0).Background(p.AIViolet.Alpha(.08)).
		BorderWidth(1, 0, 0, 0).BorderColor(p.AIViolet.Alpha(.28)).Children(func() {
		ui.Row(c).FillWidth().Height(31).Padding(0, 8).Gap(5).AlignItems(ui.Center).Children(func() {
			toggle := ui.ButtonBase(c.Key("review-toggle-"+session)).Grow(1).MinWidth(0).Height(25).AlignItems(ui.Center).Padding(0, 4).Gap(4).
				Cursor(ui.CursorPointer).Tooltip(a.tr("本对话待审阅的改动", "Pending edits in this conversation"))
			toggle.Children(func() {
				arrow := theme.IconChevR
				if expanded {
					arrow = theme.IconChevD
				}
				theme.DrawIcon(c, arrow, 10, p.TextMuted)
				if a.ai.width >= 350 {
					ui.Text(c, a.tr("本对话", "This chat")).FontSize(10.5).TextColor(p.AIViolet).SingleLine()
				} else {
					theme.DrawIcon(c, theme.IconAI, 11, p.AIViolet)
				}
				ui.Textf(c, a.tr("%d 文件待审阅", "%d file(s) to review"), len(files)).FontSize(11).Bold().TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
				reviewStats(c, p, added, deleted)
				ui.Box(c).Grow(1)
			})
			if toggle.Clicked() {
				if a.ai.reviewTrayExpanded == nil {
					a.ai.reviewTrayExpanded = make(map[string]bool)
				}
				a.ai.reviewTrayExpanded[session] = !expanded
			}
			if shared < len(files) {
				for _, revert := range []bool{true, false} {
					key, label, col := "accept", a.tr("全部接受", "Accept All"), p.Success
					if revert {
						key, label, col = "revert", a.tr("全部撤销", "Revert All"), p.TextMuted
					}
					btn := ui.ButtonBase(c.Key("review-"+key+"-"+session)).Height(22).Padding(0, 7).Center().Radius(4).Background(col.Alpha(.11)).Cursor(ui.CursorPointer).
						Tooltip(a.tr("仅处理本对话独立修改的文件，跳过共同修改", "Only this conversation's files. Shared files are skipped."))
					if btn.Hovered() {
						btn.Background(col.Alpha(.2))
					}
					btn.Children(func() { ui.Text(c, label).FontSize(10.5).TextColor(col).SingleLine() })
					if btn.Clicked() {
						a.resolveChatReviews(session, files, revert)
					}
				}
			}
		})
		if shared > 0 {
			hint := ui.ButtonBase(c.Key("review-shared-"+session)).FillWidth().Padding(3, 12, 6, 12).Gap(4).AlignItems(ui.Center).Cursor(ui.CursorPointer)
			hint.Children(func() {
				ui.Textf(c, a.tr("%d 个文件由多个对话修改，批量操作将跳过", "%d shared file(s) excluded from bulk actions"), shared).
					FontSize(10.5).TextColor(p.Warning).Grow(1).MinWidth(0).Wrap()
				ui.Text(c, a.tr("工作区审阅", "Workspace review")).FontSize(11).TextColor(p.Accent)
			})
			if hint.Clicked() {
				a.openWorkspaceReview()
			}
		}
		if expanded {
			_, h := a.viewportSize(c)
			ui.Scroll(c.Key("review-files-" + session)).FillWidth().MaxHeight(min(166, h*.21)).Children(func() {
				ui.Column(c).FillWidth().Padding(0, 8, 5, 8).Gap(2).Children(func() {
					for _, f := range files {
						one := func(revert bool) { a.resolveChatReviews(session, []engine.AgentFileReview{f}, revert) }
						a.reviewRow(c, p, f, false, one)
					}
				})
			})
		}
	})
}

func reviewStats(c *ui.Context, p theme.Palette, added, deleted int) {
	if added > 0 {
		ui.Textf(c, "+%d", added).FontSize(10.5).TextColor(p.GitAdd).Shrink(0)
	}
	if deleted > 0 {
		ui.Textf(c, "-%d", deleted).FontSize(10.5).TextColor(p.GitDel).Shrink(0)
	}
}

// Both lists open the same live buffer. Only the workspace view offers
// explicit, confirmed resolution of files shared by multiple conversations.
func (a *App) reviewRow(c *ui.Context, p theme.Palette, f engine.AgentFileReview, workspace bool, resolve func(bool)) {
	height := float32(25)
	if workspace {
		height = 33
	}
	row := ui.Row(c.Key(fmt.Sprintf("review-file-%t-%s", workspace, f.AbsPath))).FillWidth().Height(height).Padding(0, 6).Gap(6).AlignItems(ui.Center).Radius(4)
	if row.Hovered() {
		row.Background(p.Hover)
	}
	row.Children(func() {
		open := ui.ButtonBase(c).Grow(1).MinWidth(0).Height(height).AlignItems(ui.Center).Cursor(ui.CursorPointer).Tooltip(f.AbsPath)
		open.Children(func() {
			ui.Text(c, f.RelPath).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		})
		if open.Clicked() {
			a.openFileTab(f.AbsPath)
			a.aiReviewOpen = false
		}
		reviewStats(c, p, f.Added, f.Deleted)
		if !workspace && f.Shared() {
			if wincPillBtn(c, p, "shared-"+f.AbsPath, a.tr("共同修改", "Shared"), false) {
				a.openWorkspaceReview()
			}
			return
		}
		if workspace && wincPillBtn(c, p, "workspace-diff-"+f.AbsPath, a.tr("差异", "Diff"), false) {
			a.aiReviewOpen = false
			a.reviewWorkspaceFile(f.AbsPath)
		}
		for _, revert := range []bool{true, false} {
			label, icon, color := a.tr("接受", "Accept"), theme.IconCheck, p.Success
			if revert {
				label, icon, color = a.tr("撤销", "Revert"), theme.IconClose, p.Error
			}
			tip := label + " " + f.RelPath
			b := ui.ButtonBase(c.Key(tip)).Height(21).Center().Padding(0, 5).Radius(4).Cursor(ui.CursorPointer).Label(tip).Tooltip(tip)
			if b.Hovered() {
				b.Background(color.Alpha(.12))
			}
			b.Children(func() {
				if workspace {
					ui.Text(c, label).FontSize(11).TextColor(color)
				} else {
					theme.DrawIcon(c, icon, 10, color)
				}
			})
			if b.Clicked() {
				resolve(revert)
			}
		}
	})
}

func (a *App) resolveChatReviews(session string, files []engine.AgentFileReview, revert bool) {
	if a.ai.activeID == session {
		a.resolveSessionReviews(session, files, revert)
	}
}

func (a *App) resolveSessionReviews(session string, files []engine.AgentFileReview, revert bool) {
	if session == "" {
		return
	}
	count := 0
	for _, f := range files {
		if f.Shared() {
			continue
		}
		if err := a.eng.ResolveSessionReview(session, f, revert); err != nil {
			a.reviewError(f, err)
			continue
		}
		a.reviewResolved(f, revert)
		count++
	}
	if count > 0 {
		msg := a.tr("已接受本对话中 %d 个文件的改动", "Accepted changes to %d file(s) in this conversation")
		if revert {
			msg = a.tr("已撤销本对话中 %d 个文件的改动", "Reverted changes to %d file(s) in this conversation")
		}
		a.statusMsg = fmt.Sprintf(msg, count)
		a.requestFilesRefresh()
		a.refreshGit()
	}
}

func (a *App) reviewError(f engine.AgentFileReview, err error) {
	msg := err.Error()
	if err == engine.ErrReviewChanged {
		msg = a.tr("文件的审阅状态已改变或仍在编辑，请重新核对。", "This file changed or is still being edited. Review it again.")
	}
	a.notifyToast(a.tr("未处理 ", "Could not resolve ")+f.RelPath, msg, "warning")
}

func (a *App) reviewResolved(f engine.AgentFileReview, revert bool) {
	if revert {
		if tab := a.tabs[f.AbsPath]; tab != nil && tab.doc != nil {
			a.scheduleLSPSync(tab.doc)
		}
	}
}

func (a *App) openWorkspaceReview() {
	a.aiReviewOpen = true
	a.ai.reviewConfirm = nil
	a.ai.reviewNames = make(map[string]string)
}

func (a *App) reviewOwnerTitle(id string) string {
	if id == "" {
		return a.tr("未关联对话", "Unassigned")
	}
	if a.ai.mgr != nil {
		if title := a.ai.mgr.SessionTitle(id); title != "" {
			return title
		}
	}
	if title, ok := a.ai.reviewNames[id]; ok {
		return title
	}
	// Defer reading history until a visible group needs a title. Avoid
	// parsing every saved conversation just to open the workspace queue.
	title := a.tr("历史对话 · ", "Past chat · ") + id
	if a.ai.mgr != nil && a.ai.mgr.Store() != nil {
		if saved, err := a.ai.mgr.Store().Load(a.eng.RootDir(), id); err == nil && saved.Title != "" {
			title = saved.Title
		}
	}
	if a.ai.reviewNames != nil {
		a.ai.reviewNames[id] = title
	}
	return title
}

func (a *App) reviewOwners(f engine.AgentFileReview) string {
	names := make([]string, 0, len(f.SessionIDs))
	for _, id := range f.SessionIDs {
		names = append(names, a.reviewOwnerTitle(id))
	}
	return strings.Join(names, " · ")
}

func (a *App) aiReviewModal(c *ui.Context, p theme.Palette) {
	w, h := a.viewportSize(c)
	files := a.eng.AgentEditedReviews()
	wincFloatingCard(c, p, &a.aiReviewOpen, min(w-32, 620), func() {
		ui.Column(c.Key("workspace-review")).FillWidth().Children(func() {
			ui.Row(c).FillWidth().Height(42).Padding(0, 14).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).Children(func() {
				theme.DrawIcon(c, theme.IconAI, 14, p.AIViolet)
				ui.Textf(c, a.tr("工作区审阅 · %d 个文件", "Workspace review · %d file(s)"), len(files)).FontSize(13).Bold().TextColor(p.Text).Grow(1)
				if wincIconBtn(c, p, "workspace-review-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.aiReviewOpen = false
				}
			})
			if dec := a.ai.reviewConfirm; dec != nil {
				a.confirmSharedReview(c, p, dec)
				return
			}
			if len(files) == 0 {
				ui.Text(c, a.tr("所有 AI 改动已审阅完毕", "All AI edits have been reviewed")).Padding(20).TextColor(p.TextMuted)
			}
			ui.Scroll(c.Key("workspace-review-list")).FillWidth().MaxHeight(min(460, h-165)).Children(func() {
				ui.Column(c).FillWidth().Padding(8, 12).Gap(3).Children(func() {
					a.workspaceReviewGroups(c, p, files)
				})
			})
			ui.Row(c).FillWidth().Padding(8, 14).AlignItems(ui.Center).Gap(10).Background(p.GroupBg).Children(func() {
				ui.Text(c, a.tr("批量操作请回到对应对话。共同修改的文件需单独审阅。", "Use a conversation for bulk actions. Review shared files individually.")).
					FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).Wrap()
				if wincPillBtn(c, p, "workspace-review-done", a.tr("完成", "Done"), false) {
					a.aiReviewOpen = false
				}
			})
		})
	})
	if !a.aiReviewOpen {
		a.ai.reviewConfirm = nil
		a.ai.reviewNames = nil
	}
}

func (a *App) workspaceReviewGroups(c *ui.Context, p theme.Palette, files []engine.AgentFileReview) {
	bySession := make(map[string][]engine.AgentFileReview)
	var ids []string
	var shared []engine.AgentFileReview
	for _, f := range files {
		if f.Shared() {
			shared = append(shared, f)
			continue
		}
		id := f.SessionIDs[0]
		if _, ok := bySession[id]; !ok {
			ids = append(ids, id)
		}
		bySession[id] = append(bySession[id], f)
	}
	sort.Strings(ids)
	group := func(title string, current bool, rows []engine.AgentFileReview) {
		ui.Row(c).FillWidth().Padding(5, 5, 1, 5).Gap(7).AlignItems(ui.Center).Children(func() {
			ui.Text(c, title).FontSize(12).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(title)
			if current {
				ui.Text(c, a.tr("当前对话", "Current chat")).FontSize(10.5).TextColor(p.AIViolet)
			}
			ui.Textf(c, "%d", len(rows)).FontSize(11).TextColor(p.TextMuted)
		})
		for _, f := range rows {
			if f.Shared() {
				ui.Text(c, a.reviewOwners(f)).FillWidth().Wrap().Padding(0, 6).FontSize(11).TextColor(p.Warning)
			}
			a.reviewRow(c, p, f, true, func(revert bool) {
				dec := &workspaceReviewDecision{f, revert}
				if f.Shared() {
					a.ai.reviewConfirm = dec
					return
				}
				a.resolveWorkspaceReview(dec)
			})
		}
	}
	if active := a.ai.activeID; active != "" && len(bySession[active]) > 0 {
		group(a.reviewOwnerTitle(active), true, bySession[active])
	}
	for _, id := range ids {
		if id != "" && id != a.ai.activeID {
			group(a.reviewOwnerTitle(id), false, bySession[id])
		}
	}
	if len(shared) > 0 {
		group(a.tr("多对话共同修改", "Shared across conversations"), false, shared)
	}
	if len(bySession[""]) > 0 {
		group(a.reviewOwnerTitle(""), false, bySession[""])
	}
}

func (a *App) confirmSharedReview(c *ui.Context, p theme.Palette, dec *workspaceReviewDecision) {
	ui.Column(c).FillWidth().Padding(16).Gap(10).Children(func() {
		ui.Text(c, dec.file.RelPath).FillWidth().Wrap().Bold().FontSize(13).TextColor(p.Text)
		ui.Text(c, a.reviewOwners(dec.file)).FillWidth().Wrap().FontSize(12).TextColor(p.Warning)
		text := a.tr("接受后，所有相关对话中这个文件的待审阅标记都会清除。", "Accepting clears this file's review in all listed conversations.")
		label := a.tr("确认接受", "Confirm accept")
		if dec.revert {
			text = a.tr("将整个文件还原到首次待审阅改动前的状态，之后的编辑也可能丢失。", "Reverting restores the entire file to its state before the first pending edit. Later changes may be lost.")
			if dec.file.Created {
				text = a.tr("这是 AI 新建的文件。撤销会将整个文件从磁盘删除，包括其他对话和你后续的修改。", "This file was created by AI. Reverting deletes the entire file, including later changes from you and other conversations.")
			}
			label = a.tr("确认撤销", "Confirm revert")
		}
		ui.Text(c, text).FillWidth().Wrap().FontSize(12).TextColor(p.TextMuted)
		ui.Row(c).FillWidth().Gap(7).Justify(ui.End).Children(func() {
			if wincPillBtn(c, p, "workspace-review-cancel", a.tr("取消", "Cancel"), false) {
				a.ai.reviewConfirm = nil
			}
			confirmed := false
			if dec.revert {
				confirmed = wincDangerBtn(c, p, "workspace-review-confirm", label)
			} else {
				confirmed = wincPillBtn(c, p, "workspace-review-confirm", label, true)
			}
			if confirmed {
				a.ai.reviewConfirm = nil
				a.resolveWorkspaceReview(dec)
			}
		})
	})
}

func (a *App) resolveWorkspaceReview(dec *workspaceReviewDecision) {
	if err := a.eng.ResolveWorkspaceReview(dec.file, dec.revert); err != nil {
		a.reviewError(dec.file, err)
		return
	}
	a.reviewResolved(dec.file, dec.revert)
	a.requestFilesRefresh()
	a.refreshGit()
}
