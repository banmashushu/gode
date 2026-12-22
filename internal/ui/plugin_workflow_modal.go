package ui

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
	"gode/internal/workflow"
	"gode/pkg/godeplugin"
)

// pluginWorkflowModal renders the one-click "Execute Ticket Task & Run Tests"
// confirmation dialog (defaulting to creating a new branch in the active workspace,
// with dirty-tree guard and 1-click toggle to isolated Git worktree).
func (a *App) pluginWorkflowModal(c *ui.Context, p theme.Palette) {
	m := &a.plugins.wfModal
	if !m.Open || m.Spec == nil {
		return
	}
	spec := m.Spec
	wincDialog(c, p, &m.Open, 620, 520, true, func() {
		ui.Column(c).Fill().Padding(16, 18).Gap(12).Children(func() {
			// Header
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				theme.DrawIcon(c, theme.IconAI, 15, p.Accent)
				ui.Text(c, a.tr("一键执行任务并自动跑测", "Execute Task & Run Tests")).FontSize(14).Bold().TextColor(p.Text).Grow(1)
				if wincIconBtn(c, p, "pwf-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					m.Open = false
				}
			})
			ui.Text(c, spec.Title).FontSize(12).TextColor(p.TextMuted).SingleLine().Ellipsis("…")

			ui.Scroll(c.Key("pwf-body-scroll")).Grow(1).MinHeight(0).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Gap(12).Padding(2, 2, 8, 2).Children(func() {
					// 1. Context attachments checklist (Jira + auto-discovered Confluence docs)
					ui.Column(c).FillWidth().Padding(10, 12).Gap(6).Radius(theme.RadiusCard).
						Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
						ui.Text(c, a.tr("1. 注入 AI 上下文", "1. AI Context Attachments")).FontSize(11.5).Bold().TextColor(p.Text)
						a.pluginContextProgress(c, p, m.contextLoad)
						for i, att := range spec.Attachments {
							idx := i
							checked := idx < len(m.SelectedAtt) && m.SelectedAtt[idx]
							row := ui.Row(c.Key(fmt.Sprintf("pwf-att-%d", idx))).FillWidth().Padding(3, 4).Gap(8).
								AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
							if row.Hovered() {
								row.Background(p.Hover)
							}
							row.Children(func() {
								mark := "[ ]"
								col := p.TextDim
								if checked {
									mark = "[✓]"
									col = p.Accent
								}
								ui.Text(c, mark).FontSize(11.5).Bold().TextColor(col)
								ui.Text(c, att.Label).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								ui.Text(c, att.Kind).FontSize(10).TextColor(p.TextDim)
							})
							if row.Clicked() && idx < len(m.SelectedAtt) {
								m.SelectedAtt[idx] = !m.SelectedAtt[idx]
							}
						}
						if tab := a.currentTab(); tab != nil && tab.doc != nil {
							row := ui.Row(c.Key("pwf-att-curfile")).FillWidth().Padding(3, 4).Gap(8).
								AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
							if row.Hovered() {
								row.Background(p.Hover)
							}
							row.Children(func() {
								mark := "[ ]"
								col := p.TextDim
								if m.AttachCurrentFile {
									mark = "[✓]"
									col = p.Accent
								}
								ui.Text(c, mark).FontSize(11.5).Bold().TextColor(col)
								ui.Textf(c, a.tr("附带当前文件：%s", "Attach current file: %s"), tab.doc.RelPath).
									FontSize(11.5).TextColor(p.TextMuted).Grow(1).SingleLine().Ellipsis("…")
							})
							if row.Clicked() {
								m.AttachCurrentFile = !m.AttachCurrentFile
							}
						}
					})

					// 2. Git branch / worktree strategy (Default: new branch in active workspace)
					ui.Column(c).FillWidth().Padding(10, 12).Gap(8).Radius(theme.RadiusCard).
						Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
						ui.Text(c, a.tr("2. 分支与执行目录", "2. Branch & Execution Target")).FontSize(11.5).Bold().TextColor(p.Text)
						ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
							if wincPillBtn(c, p, "pwf-mode-branch", a.tr("当前工作区新建分支（默认）", "New Branch Here (Default)"), m.Mode == workflow.ModeNewBranch) {
								m.Mode = workflow.ModeNewBranch
							}
							if wincPillBtn(c, p, "pwf-mode-wt", a.tr("独立 Git Worktree", "Isolated Worktree"), m.Mode == workflow.ModeWorktree) {
								m.Mode = workflow.ModeWorktree
							}
							if wincPillBtn(c, p, "pwf-mode-cur", a.tr("当前分支直接执行", "Current Branch"), m.Mode == workflow.ModeCurrentBranch) {
								m.Mode = workflow.ModeCurrentBranch
							}
						})
						if m.Mode != workflow.ModeCurrentBranch {
							ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
								ui.Text(c, a.tr("分支名", "Branch")).FontSize(11.5).TextColor(p.TextMuted).Width(56)
								ui.TextInput(c.Key("pwf-branch-input"), &m.BranchName).Grow(1).Placeholder("feat/PROJ-123-slug")
							})
						}
						// Dirty tree protection banner when ModeNewBranch is chosen on a dirty repo
						if m.Mode == workflow.ModeNewBranch && m.DirtyCount > 0 {
							ui.Column(c).FillWidth().Padding(8, 10).Gap(6).Radius(theme.RadiusRow).
								Background(p.Warning.Alpha(0.14)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.4)).Children(func() {
								ui.Textf(c, a.tr("检测到当前工作区有 %d 处未提交改动，请选择处理方式：",
									"Working tree has %d uncommitted changes. Choose how to proceed:"), m.DirtyCount).
									FontSize(11).Bold().TextColor(p.Warning).Wrap()
								ui.Row(c).Gap(6).Children(func() {
									if wincPillBtn(c, p, "pwf-dirty-wt", a.tr("改用独立 Worktree", "Use Worktree"), m.DirtyPolicy == workflow.DirtyPolicyUseWorktree) {
										m.DirtyPolicy = workflow.DirtyPolicyUseWorktree
									}
									if wincPillBtn(c, p, "pwf-dirty-cur", a.tr("在当前分支执行", "Stay on Branch"), m.DirtyPolicy == workflow.DirtyPolicyKeepCurrent) {
										m.DirtyPolicy = workflow.DirtyPolicyKeepCurrent
									}
									if wincPillBtn(c, p, "pwf-dirty-stash", a.tr("先 Stash 再建分支", "Stash & Branch"), m.DirtyPolicy == workflow.DirtyPolicyStashAndBranch) {
										m.DirtyPolicy = workflow.DirtyPolicyStashAndBranch
									}
								})
							})
						}
					})

					// 3. Automated verification (go vet + go test + auto-fix retries)
					ui.Column(c).FillWidth().Padding(10, 12).Gap(8).Radius(theme.RadiusCard).
						Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
						ui.Text(c, a.tr("3. 自动校验与跑测试", "3. Automated Verification & Tests")).FontSize(11.5).Bold().TextColor(p.Text)
						ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
							ui.Switch(c.Key("pwf-vet"), &m.RunVet)
							ui.Text(c, "go vet").FontSize(11.5).TextColor(p.Text)
							ui.Switch(c.Key("pwf-test"), &m.RunTests)
							ui.Text(c, "go test").FontSize(11.5).TextColor(p.Text)
							ui.Switch(c.Key("pwf-race"), &m.Race)
							ui.Text(c, "-race").FontSize(11.5).TextColor(p.Text)
						})
						if m.RunTests || m.RunVet {
							ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
								ui.Text(c, a.tr("测试范围", "Packages")).FontSize(11.5).TextColor(p.TextMuted).Width(64)
								ui.TextInput(c.Key("pwf-pkg-input"), &m.TestPackage).Grow(1).Placeholder("./... (留空按变更包自动推断)")
							})
							ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
								ui.Text(c, a.tr("失败自动交回 AI 修复轮数：", "Auto-fix retries on test failure:")).FontSize(11).TextColor(p.TextMuted)
								for _, n := range []int{0, 1, 2, 3} {
									rounds := n
									if wincPillBtn(c, p, fmt.Sprintf("pwf-retry-%d", rounds), fmt.Sprintf("%d", rounds), m.MaxFixRounds == rounds) {
										m.MaxFixRounds = rounds
									}
								}
							})
						}
					})
				})
			})

			// Footer actions
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "pwf-cancel-btn", a.tr("取消", "Cancel"), false) {
					m.Open = false
				}
				canStart := !(m.Mode == workflow.ModeNewBranch && m.DirtyCount > 0 && m.DirtyPolicy == workflow.DirtyPolicyFail)
				if m.contextLoad != nil {
					ui.Text(c, a.tr("请等待资料就绪", "Waiting for context")).FontSize(11).TextColor(p.TextMuted)
				} else if canStart {
					if wincPillBtn(c, p, "pwf-start-btn", a.tr("开始执行", "Start Workflow"), true) {
						a.launchPluginWorkflow()
					}
				} else {
					ui.Text(c, a.tr("请先选择脏工作区处理方式", "Select dirty-tree handling above")).FontSize(11).TextColor(p.Warning)
				}
			})
		})
	})
}

// pluginPromptFormModal renders a generic declarative plugin modal form (e.g. Jira
// transition picker, add comment box, open issue by key).
func (a *App) pluginPromptFormModal(c *ui.Context, p theme.Palette) {
	pf := &a.plugins.promptForm
	if !pf.Open || pf.Spec == nil {
		return
	}
	spec := pf.Spec
	wincDialog(c, p, &pf.Open, 500, 340, true, func() {
		ui.Column(c).Fill().Padding(16, 18).Gap(10).Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, spec.Title).FontSize(14).Bold().TextColor(p.Text).Grow(1)
				if wincIconBtn(c, p, "ppf-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					pf.Open = false
				}
			})
			if spec.Description != "" {
				ui.Text(c, spec.Description).FontSize(11.5).TextColor(p.TextMuted).Wrap()
			}
			ui.Scroll(c.Key("ppf-scroll")).Grow(1).MinHeight(0).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Gap(10).Children(func() {
					for _, f := range spec.Fields {
						field := f
						ui.Column(c).FillWidth().Gap(4).Children(func() {
							ui.Text(c, field.Label).FontSize(11.5).Bold().TextColor(p.Text)
							val := pf.Values[field.Key]
							switch field.Type {
							case "enum":
								ui.Column(c).FillWidth().Gap(4).Children(func() {
									for oi, opt := range field.Options {
										o := opt
										if wincPillBtn(c, p, fmt.Sprintf("ppf-opt-%s-%d", field.Key, oi), o, val == o) {
											pf.Values[field.Key] = o
										}
									}
								})
							case "multiline":
								v := val
								ui.TextArea(c.Key("ppf-ta-"+field.Key), &v).FillWidth().Height(110).Placeholder(field.Placeholder)
								pf.Values[field.Key] = v
							default:
								v := val
								inp := ui.TextInput(c.Key("ppf-in-"+field.Key), &v).FillWidth().Placeholder(field.Placeholder)
								pf.Values[field.Key] = v
								if inp.Submitted() && !pf.Submitting {
									a.submitPluginPromptForm()
								}
							}
						})
					}
				})
			})
			if pf.Err != "" {
				ui.Text(c, pf.Err).FontSize(11).TextColor(p.Error).Wrap()
			}
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "ppf-cancel", a.tr("取消", "Cancel"), false) {
					pf.Open = false
				}
				lbl := spec.SubmitLabel
				if lbl == "" {
					lbl = a.tr("确认", "Submit")
				}
				if pf.Submitting {
					lbl = a.tr("提交中...", "Submitting...")
				}
				if wincPillBtnBusy(c, p, "ppf-submit", lbl, true, pf.Submitting) {
					a.submitPluginPromptForm()
				}
			})
		})
	})
}

func (a *App) submitPluginPromptForm() {
	pf := &a.plugins.promptForm
	if pf.Spec == nil {
		return
	}
	for _, f := range pf.Spec.Fields {
		if f.Required && strings.TrimSpace(pf.Values[f.Key]) == "" {
			pf.Err = fmt.Sprintf(a.tr("请填写「%s」", "Field %q is required"), f.Label)
			return
		}
	}
	pf.Err = ""
	pf.Submitting = true
	vals := make(map[string]string, len(pf.Values))
	for k, v := range pf.Values {
		vals[k] = v
	}
	a.executePluginAction(pf.PluginID, godeplugin.ActionExecuteParams{
		ActionID:    pf.Spec.SubmitActionID,
		DocumentURI: pf.Spec.DocumentURI,
		Payload:     pf.Spec.Payload,
		FormValues:  vals,
	})
}
