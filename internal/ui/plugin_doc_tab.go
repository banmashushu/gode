package ui

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/theme"
	"gode/internal/workflow"
	"gode/pkg/godeplugin"
)

// pluginDocTabView renders a declarative native virtual document tab (Jira issue,
// Confluence technical doc, or any third-party plugin document).
func (a *App) pluginDocTabView(c *ui.Context, p theme.Palette, pt *pluginDocTab) {
	if pt == nil {
		return
	}
	if pt.panel != "" {
		a.surfacePanelView(c, p, pt.panel)
		return
	}

	if pt.stale && !pt.Loading {
		a.openPluginDocument(pt.URI, true)
	}
	root := ui.Column(c.Key("pdoc-root:" + pt.Key)).Grow(1).MinHeight(0).FillWidth().Clip()
	root.Children(func() {
		if pt.Loading && pt.View == nil {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(8).Children(func() {
				ui.Text(c, a.tr("正在加载文档...", "Loading document...")).FontSize(13).TextColor(p.TextMuted)
				ui.Text(c, pt.URI).FontSize(11).TextColor(p.TextDim)
			})
			return
		}
		if pt.Err != "" && pt.View == nil {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(10).Padding(24).Children(func() {
				ui.Text(c, a.tr("加载文档失败", "Failed to load document")).FontSize(14).Bold().TextColor(p.Error)
				ui.Text(c, pt.Err).FontSize(11.5).TextColor(p.TextMuted).Wrap()
				ui.Row(c).Gap(8).Children(func() {
					if wincPillBtn(c, p, "pdoc-err-retry", a.tr("重试", "Retry"), true) {
						a.openPluginDocument(pt.URI, true)
					}
					if wincPillBtn(c, p, "pdoc-err-cfg", a.tr("检查插件配置", "Plugin Settings"), false) {
						a.openPluginSettings(pt.PluginID)
					}
				})
			})
			return
		}
		if pt.View == nil {
			return
		}
		doc := pt.View
		if doc.Schedule != nil {
			a.pluginScheduleView(c, p, pt)
			return
		}

		if pt.Err != "" {
			ui.Text(c, pt.Err).FontSize(11.5).TextColor(p.Error).Wrap()
		}

		wide := root.Bounds().W == 0 || root.Bounds().W >= 660
		if doc.Details != nil {
			a.pluginDetailsHeader(c, p, pt)
		} else {
			// Header toolbar: kind badge + title + actions + TOC toggle + browser link
			ui.Column(c).FillWidth().Shrink(0).Padding(10, 16, 10, 16).Gap(8).
				Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					if doc.KindBadge != "" {
						ui.Row(c).Height(20).Padding(0, 7).Shrink(0).Center().Radius(4).Background(p.Accent.Alpha(0.15)).Children(func() {
							ui.Text(c, doc.KindBadge).FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
						})
					}
					ui.Text(c, doc.Title).FontSize(14.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					if wincPillBtn(c, p, "pdoc-toc-btn", a.tr("目录", "Outline"), pt.TOCOpen) {
						pt.TOCOpen = !pt.TOCOpen
					}
					if doc.ExternalURL != "" {
						if wincPillBtn(c, p, "pdoc-ext-btn", a.tr("浏览器打开", "Open in Browser"), false) {
							c.Services().OpenURL(doc.ExternalURL)
						}
					}
				})

				// Metadata pills + Action buttons row
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					for i, m := range doc.Meta {
						bg, fg := pluginToneColors(p, m.Tone)
						ui.Row(c.Key(fmt.Sprintf("pdoc-meta:%d", i))).Height(22).Padding(0, 7).Gap(4).Shrink(0).
							AlignItems(ui.Center).Radius(4).Background(bg).Children(func() {
							ui.Text(c, m.Label+":").FontSize(10.5).TextColor(p.TextDim).SingleLine()
							ui.Text(c, m.Value).FontSize(10.5).Bold().TextColor(fg).SingleLine()
						})
					}
					ui.Box(c).Grow(1)
					for _, act := range doc.Actions {
						actCopy := act
						busy := a.isPluginActionPending(pt.PluginID, doc.URI, actCopy.ID) || (pt.Loading && actCopy.ID == "refresh")
						if wincPillBtnBusy(c, p, "pdoc-act-"+actCopy.ID, actCopy.Label, actCopy.Primary, busy) {
							a.executePluginAction(pt.PluginID, godeplugin.ActionExecuteParams{
								ActionID:    actCopy.ID,
								DocumentURI: doc.URI,
								Payload:     actCopy.Payload,
							})
						}
					}
				})
			})

		}
		// Body + Optional right TOC Outline
		opts, cmOpts := a.ensurePluginMarkdownOptions(c.Services(), p, pt)
		if pt.headings == nil || pt.headingsBody != doc.MarkdownBody {
			pt.headings = extractMarkdownHeadings(doc.MarkdownBody)
			if pt.headings == nil {
				pt.headings = []mdHeading{}
			}
			pt.headingsBody = doc.MarkdownBody
		}
		headings := pt.headings

		renderMain := func(inRow bool) {
			sc := ui.Scroll(c.Key("pdoc-scroll:" + pt.Key)).Grow(1).MinWidth(0).MinHeight(0).Clip()
			if inRow {
				sc.FillHeight()
			} else {
				sc.FillWidth()
			}
			sc.Children(func() {
				ui.Column(c).FillWidth().Padding(18, 26, 28, 26).Gap(18).Children(func() {
					if d := doc.Details; d != nil && d.BodyHeading != "" {
						ui.Text(c, d.BodyHeading).FontSize(15).Bold().TextColor(p.Text)
					}
					// Markdown Body rendered natively by MyGo markdown.View
					ui.Column(c).FillWidth().MaxWidth(860).Children(func() {
						markdown.View(c.Key("pdoc-md:"+pt.Key), doc.MarkdownBody, opts).FillWidth()
					})

					// Linked Documents section (e.g. Confluence specs linked to a Jira ticket)
					if len(doc.LinkedItems) > 0 {
						ui.Column(c).FillWidth().MaxWidth(860).Gap(8).Padding(12, 14).
							Radius(theme.RadiusCard).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
							ui.Textf(c, a.tr("关联文档 (%d)", "Linked Documents (%d)"), len(doc.LinkedItems)).
								FontSize(12).Bold().TextColor(p.Text)
							for i, li := range doc.LinkedItems {
								item := li
								row := ui.Row(c.Key(fmt.Sprintf("pdoc-link:%d:%s", i, item.ID))).
									FillWidth().Padding(6, 8).Gap(8).AlignItems(ui.Center).
									Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
								if row.Hovered() {
									row.Background(p.Hover)
								}
								row.Children(func() {
									theme.DrawIcon(c, theme.IconFile, 13, p.Accent)
									ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
										ui.Text(c, item.Title).FontSize(12).TextColor(p.Text).SingleLine().Ellipsis("…")
										if item.Subtitle != "" {
											ui.Text(c, item.Subtitle).FontSize(10.5).TextColor(p.TextDim).SingleLine().Ellipsis("…")
										}
									})
									if item.AutoAttachForAI {
										ui.Row(c).Height(18).Padding(0, 6).Shrink(0).Center().Radius(4).Background(p.AIViolet.Alpha(0.14)).Children(func() {
											ui.Text(c, a.tr("AI 自动附带", "Auto AI Context")).FontSize(9.5).Bold().TextColor(p.AIViolet).SingleLine()
										})
									}
									ui.Text(c, a.tr("打开 →", "Open →")).FontSize(11).TextColor(p.Accent).Shrink(0)
								})
								if row.Clicked() && ((item.ClickAction != nil && strings.TrimSpace(item.ClickAction.ID) != "") || item.DocumentURI != "") {
									a.openLinkedPluginItem(pt.PluginID, item)
								}
							}
						})
					}

					if !wide && pt.TOCOpen && doc.Details != nil {
						a.pluginDocDetails(c, p, pt)
					}
					// Comments section
					if len(doc.Comments) > 0 {
						ui.Column(c).FillWidth().MaxWidth(860).Gap(10).Children(func() {
							ui.Textf(c, a.tr("评论 (%d)", "Comments (%d)"), len(doc.Comments)).
								FontSize(12.5).Bold().TextColor(p.Text)
							for i, cm := range doc.Comments {
								ui.Column(c.Key(fmt.Sprintf("pdoc-cm:%d", i))).FillWidth().Padding(10, 12).Gap(6).
									Radius(theme.RadiusCard).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
									ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
										ui.Text(c, cm.Author).FontSize(11.5).Bold().TextColor(p.Text)
										ui.Text(c, cm.CreatedAt).FontSize(10.5).TextColor(p.TextDim)
									})
									markdown.View(c.Key(fmt.Sprintf("pdoc-cm-md:%s:%d", pt.Key, i)), cm.Markdown, cmOpts).FillWidth()
								})
							}
						})
					}
				})
			})
		}

		hasDetails := doc.Details != nil && (doc.Details.Heading != "" || len(doc.Details.Related) > 0)
		if pt.TOCOpen && ((len(headings) > 0 && (doc.Details == nil || wide)) || hasDetails && wide) {
			ui.Row(c).Grow(1).MinHeight(0).FillWidth().AlignItems(ui.Stretch).Clip().Children(func() {
				renderMain(true)
				ui.Column(c.Key("pdoc-toc:"+pt.Key)).Width(212).Shrink(0).FillHeight().MinHeight(0).Clip().
					Background(p.GroupBg).BorderWidth(0, 0, 0, 1).BorderColor(p.Border).Children(func() {

					ui.Scroll(c.Key("pdoc-toc-scroll:" + pt.Key)).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
						ui.Column(c).Padding(6, 6).Gap(2).FillWidth().Children(func() {
							if hasDetails && doc.Details.Heading != "" {
								a.pluginDocDetails(c, p, pt)
							}
							if len(headings) > 0 {
								ui.Text(c, a.tr("目录大纲", "Outline")).FontSize(12).Bold().Padding(5, 6).TextColor(p.TextMuted)
							}
							for hi, hd := range headings {
								hItem := hd
								padL := float32(8 + (hItem.Level-1)*10)
								row := ui.Row(c.Key(fmt.Sprintf("pdoc-toc-item:%d:%s", hi, hItem.Slug))).
									Height(24).Padding(0, 8, 0, padL).AlignItems(ui.Center).Radius(theme.RadiusRow).
									Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
								if row.Hovered() {
									row.Background(p.Hover)
								}
								row.Children(func() {
									col := p.TextMuted
									if hItem.Level == 1 {
										col = p.Text
									}
									ui.Text(c, hItem.Title).FontSize(11.5).TextColor(col).SingleLine().Ellipsis("…")
								})
								if row.Clicked() {
									opts.Anchor = "#" + hItem.Slug
									opts.AnchorVersion++
								}
							}
							if hasDetails && doc.Details.Heading == "" {
								a.pluginDocDetails(c, p, pt)
							}
						})
					})
				})
			})
		} else {
			renderMain(false)
		}
	})
}

func (a *App) pluginWorkflowProgressBanner(c *ui.Context, p theme.Palette) {
	wf := &a.plugins.wfRun
	if !wf.Active {
		return
	}
	bg := p.Accent.Alpha(0.10)
	fg := p.Accent
	switch wf.Stage {
	case workflow.StageFailed:
		bg, fg = p.Error.Alpha(0.12), p.Error
	case workflow.StageCanceled:
		bg, fg = p.Warning.Alpha(0.10), p.TextMuted
	case workflow.StageReviewReady:
		if !wf.HasCheck || wf.CheckOK {
			bg, fg = p.Success.Alpha(0.12), p.Success
		} else {
			bg, fg = p.Warning.Alpha(0.14), p.Warning
		}
	}
	ui.Row(c.Key("plugin-wf-banner")).FillWidth().Shrink(0).Padding(7, 14).Gap(8).AlignItems(ui.Center).
		Background(bg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		badge := a.tr("任务执行中", "Running")
		if wf.Done {
			switch {
			case wf.Stage == workflow.StageCanceled:
				badge = a.tr("已取消", "Canceled")
			case wf.Err != "" || wf.Stage == workflow.StageFailed:
				badge = a.tr("执行失败", "Failed")
			default:
				badge = a.tr("待审阅", "Review Ready")
			}
		}
		ui.Row(c).Height(18).Padding(0, 6).Shrink(0).Center().Radius(4).Background(fg.Alpha(0.18)).Children(func() {
			ui.Text(c, badge).FontSize(10).Bold().TextColor(fg).SingleLine()
		})
		ui.Text(c, wf.Message).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if wf.WorktreePath != "" {
			if wincPillBtn(c, p, "wf-copy-wt", a.tr("复制 Worktree 路径", "Copy Worktree"), false) {
				c.WriteClipboard(wf.WorktreePath)
				a.notifyToast(a.tr("已复制", "Copied"), wf.WorktreePath, "ok")
			}
		}
		if wf.Done {
			if wincPillBtn(c, p, "wf-open-tests", a.tr("测试面板", "Tests"), false) {
				a.showBottom = true
				a.bottomTab = bottomTests
			}
			if wf.Err == "" && wf.Stage == workflow.StageReviewReady && wf.PostActionID != "" && wf.IssueKey != "" {
				if wincPillBtn(c, p, "wf-writeback", a.tr("回写 Jira 评论", "Post to Jira"), true) {
					summary := fmt.Sprintf("已在分支 `%s` 完成实现与验证。\n\n结果：%s", wf.Branch, wf.Message)
					a.executePluginAction(wf.PluginID, godeplugin.ActionExecuteParams{
						ActionID:   wf.PostActionID,
						Payload:    wf.IssueKey,
						FormValues: map[string]string{"defaultComment": summary},
					})
				}
			}
			if wincIconBtn(c, p, "wf-dismiss", theme.IconClose, 18, false, false, a.tr("关闭提示", "Dismiss")) {
				wf.Active = false
			}
		} else if wf.cancel != nil {
			if wincPillBtn(c, p, "wf-cancel", a.tr("取消", "Cancel"), false) {
				wf.cancel()
			}
		}
	})
}

func (a *App) ensurePluginMarkdownOptions(services ui.Services, p theme.Palette, pt *pluginDocTab) (*markdown.Options, *markdown.Options) {
	bodySize := float32(a.cfg.FontSize)
	if bodySize <= 0 {
		bodySize = 13.5
	}
	baseDir := ""
	if a.eng != nil {
		baseDir = a.eng.RootDir()
	}
	makeLoader := func() func(string) (ui.ImageSource, error) {
		pluginID := pt.PluginID
		mgr := a.plugins.mgr
		return func(rawURL string) (ui.ImageSource, error) {
			// Security: only route plugin-owned gode-asset:// URIs through authenticated ResolveAsset.
			if !strings.HasPrefix(strings.TrimSpace(rawURL), "gode-asset://") {
				return nil, fmt.Errorf("external image blocked for authenticated asset proxy")
			}
			if mgr == nil {
				return nil, fmt.Errorf("plugin host unavailable")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			data, err := mgr.ResolveAsset(ctx, pluginID, rawURL)
			if err != nil {
				return nil, err
			}
			if bytes.Contains(bytes.ToLower(data[:min(256, len(data))]), []byte("<svg")) {
				return ui.ParseSVG(data)
			}
			return ui.DecodeBitmap(data)
		}
	}
	if pt.mdOpts == nil {
		opts := &markdown.Options{}
		opts.EnableFrontmatter()
		opts.LoadImage = makeLoader()
		pt.mdOpts = opts
		cmOpts := &markdown.Options{}
		cmOpts.LoadImage = makeLoader()
		pt.cmOpts = cmOpts
		pt.mdPalette = ""
	}
	if pt.mdOpts.Theme == nil || pt.mdPalette != string(p.ID) || pt.mdDark != p.Dark || pt.mdFontSize != bodySize {
		th := buildMarkdownTheme(p, bodySize)
		pt.mdOpts.Theme = th
		a.enableMermaid(pt.mdOpts, p)
		if pt.cmOpts != nil {
			pt.cmOpts.Theme = buildMarkdownTheme(p, max(11.5, bodySize-1))
			a.enableMermaid(pt.cmOpts, p)
		}
		pt.mdPalette = string(p.ID)
		pt.mdDark = p.Dark
		pt.mdFontSize = bodySize
	}
	opts := pt.mdOpts
	cmOpts := pt.cmOpts
	onLink := func(rawURL string) {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			return
		}
		if strings.HasPrefix(rawURL, "#") {
			opts.Anchor = rawURL
			opts.AnchorVersion++
			return
		}
		if strings.HasPrefix(rawURL, "gode-plugin://") {
			a.openPluginDocument(rawURL, false)
			return
		}
		if a.plugins.mgr != nil {
			if _, matched := a.plugins.mgr.MatchExternalURL(rawURL); matched {
				a.openPluginDocument(rawURL, false)
				return
			}
		}
		a.handleMarkdownLink(services, baseDir, opts, rawURL)
	}
	codeLink := a.markdownCodeLink(&pt.mdLinks, baseDir)
	opts.OnLink = onLink
	opts.CodeLink = codeLink
	if cmOpts != nil {
		cmOpts.OnLink = onLink
		cmOpts.CodeLink = codeLink
	}
	return opts, cmOpts
}
