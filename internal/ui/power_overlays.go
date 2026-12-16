package ui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/keymap"
	"gode/internal/theme"
)

type bookmarkEntry struct {
	AbsPath string
	RelPath string
	Line    int // 1-based
	Preview string
}

// toggleBookmark adds or removes a bookmark on the current editor line (F3).
func (a *App) toggleBookmark() {
	tab := a.currentTab()
	if tab == nil {
		return
	}
	line := tab.editor.CursorPos().Line + 1
	abs := tab.doc.AbsPath
	for i, bm := range a.bookmarks {
		if bm.AbsPath == abs && bm.Line == line {
			a.bookmarks = append(a.bookmarks[:i], a.bookmarks[i+1:]...)
			a.statusMsg = fmt.Sprintf("已移除书签 %s:%d", tab.doc.RelPath, line)
			return
		}
	}
	preview := strings.TrimSpace(tab.doc.Buffer.Line(line - 1))
	a.bookmarks = append(a.bookmarks, bookmarkEntry{
		AbsPath: abs,
		RelPath: filepath.ToSlash(tab.doc.RelPath),
		Line:    line,
		Preview: preview,
	})
	a.statusMsg = fmt.Sprintf("已添加书签 %s:%d", tab.doc.RelPath, line)
}

func (a *App) bookmarksForFile(absPath string) []int {
	var lines []int
	for _, bm := range a.bookmarks {
		if bm.AbsPath == absPath {
			lines = append(lines, bm.Line)
		}
	}
	return lines
}

// bookmarksModal renders Winc's floating Bookmarks navigator (⌘F3).
func (a *App) bookmarksModal(c *ui.Context, p theme.Palette) {
	if !a.bookmarksOpen {
		return
	}
	wincFloatingCard(c, p, &a.bookmarksOpen, 520, func() {
		ui.Column(c).FillWidth().Children(func() {
			ui.Row(c).Height(36).Padding(0, 12).Gap(8).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Textf(c, "书签列表 (Bookmarks · %d)", len(a.bookmarks)).FontSize(12).Bold().TextColor(p.Text).Grow(1)
				if len(a.bookmarks) > 0 {
					if wincPillBtn(c, p, "bm-clear", "清空", false) {
						a.bookmarks = nil
					}
				}
				if wincIconBtn(c, p, "bm-close", theme.IconClose, 20, false, false, "关闭") {
					a.bookmarksOpen = false
				}
			})

			if len(a.bookmarks) == 0 {
				ui.Column(c).FillWidth().Padding(24).Center().Gap(4).Children(func() {
					ui.Text(c, "暂无书签").FontSize(12.5).TextColor(p.TextMuted)
					ui.Text(c, "在代码行按 F3（或右键菜单）即可添加或移除书签").FontSize(11).TextColor(p.TextDim)
				})
				return
			}

			ui.Scroll(c).MaxHeight(300).FillWidth().Children(func() {
				ui.Column(c).Padding(6).Gap(2).Children(func() {
					for i, bm := range a.bookmarks {
						item := bm
						idx := i
						row := ui.Row(c.Key(fmt.Sprintf("bm-%d-%s-%d", idx, item.RelPath, item.Line))).
							Height(28).Padding(0, 8).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow)
						if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							ui.Box(c).Width(6).Height(6).Radius(3).Background(p.Accent)
							ui.Textf(c, "%s:%d", item.RelPath, item.Line).FontSize(11.5).Bold().TextColor(p.Text)
							ui.Text(c, item.Preview).FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
							if wincIconBtn(c, p, fmt.Sprintf("bm-del-%d", idx), theme.IconClose, 18, false, false, "删除书签") {
								a.bookmarks = append(a.bookmarks[:idx], a.bookmarks[idx+1:]...)
							}
						})
						if row.Clicked() {
							a.pushHistory()
							a.navigateTo(item.AbsPath, item.Line, 1)
							a.bookmarksOpen = false
						}
					}
				})
			})
		})
	})
}

// --- GoLand Workspace Symbols (⌘⌥O) ---

func (a *App) openWorkspaceSymbols() {
	a.wsSymbolsOpen = true
	a.wsSymbolsQuery = ""
	a.wsSymbolsIdx = 0
	a.wsSymbolsErr = ""
	a.queryWorkspaceSymbols("")
}

func (a *App) queryWorkspaceSymbols(query string) {
	a.wsSymbolsLoading = true
	a.wsSymbolsErr = ""
	eng := a.eng
	if eng == nil {
		a.wsSymbolsLoading = false
		return
	}
	if a.isHeadless() {
		ctx, cancel := context.WithTimeout(context.Background(), lspWorkspaceSymbolTimeout)
		defer cancel()
		items, err := eng.WorkspaceSymbols(ctx, query)
		a.wsSymbolsLoading = false
		if err != nil {
			a.wsSymbolsErr = err.Error()
		} else {
			a.wsSymbolsItems = items
		}
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), lspWorkspaceSymbolTimeout)
		defer cancel()
		items, err := eng.WorkspaceSymbols(ctx, query)
		a.postUI(func() {
			if a.eng != eng || a.wsSymbolsQuery != query {
				return
			}
			a.wsSymbolsLoading = false
			if err != nil {
				a.wsSymbolsErr = err.Error()
				return
			}
			a.wsSymbolsItems = items
			a.wsSymbolsIdx = 0
		})
	}()
}

func (a *App) workspaceSymbolsModal(c *ui.Context, p theme.Palette) {
	if !a.wsSymbolsOpen {
		return
	}
	prevQ := a.wsSymbolsQuery
	items := a.wsSymbolsItems
	if len(items) > 40 {
		items = items[:40]
	}
	if a.wsSymbolsIdx >= len(items) {
		a.wsSymbolsIdx = 0
	} else if a.wsSymbolsIdx < 0 && len(items) > 0 {
		a.wsSymbolsIdx = len(items) - 1
	}

	if c.Shortcut(0, ui.KeyDown) && len(items) > 0 {
		a.wsSymbolsIdx = (a.wsSymbolsIdx + 1) % len(items)
	}
	if c.Shortcut(0, ui.KeyUp) && len(items) > 0 {
		a.wsSymbolsIdx = (a.wsSymbolsIdx - 1 + len(items)) % len(items)
	}

	wincFloatingCard(c, p, &a.wsSymbolsOpen, 560, func() {
		var submitted bool
		ui.Column(c).FillWidth().Padding(10).Gap(6).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				theme.DrawIcon(c, theme.IconCode, 13, p.Accent)
				inp := ui.SearchField(c, &a.wsSymbolsQuery).Grow(1).AutoFocus().Placeholder(fmt.Sprintf("全工程符号搜索 (%s · gopls workspace/symbol)...", a.shortcutHint(keymap.ActionGotoSymbol)))
				if inp.Submitted() {
					submitted = true
				}
				ui.Text(c, "ESC").FontSize(10).TextColor(p.TextDim).Padding(0, 4)
			})
			if a.wsSymbolsQuery != prevQ {
				a.queryWorkspaceSymbols(a.wsSymbolsQuery)
			}

			if a.wsSymbolsErr != "" {
				ui.Text(c, "⚠ "+a.wsSymbolsErr).FontSize(11).TextColor(p.Error).Padding(4, 6)
			} else if a.wsSymbolsLoading {
				ui.Text(c, "正在向 gopls 查询全工程符号...").FontSize(11).TextColor(p.TextMuted).Padding(6, 6)
			} else if len(items) == 0 {
				ui.Text(c, "输入符号名关键词搜索整个 Go 工程的函数、结构体与接口").FontSize(11).TextColor(p.TextDim).Padding(6, 6)
			} else {
				ui.Scroll(c).MaxHeight(320).FillWidth().Children(func() {
					ui.Column(c).Gap(2).Children(func() {
						for i, sym := range items {
							s := sym
							sel := i == a.wsSymbolsIdx
							row := ui.Row(c.Key(fmt.Sprintf("wss-%d-%s-%d", i, s.Name, s.StartLine))).
								Height(28).Padding(0, 8).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow)
							if sel {
								row.Background(p.Selected)
							} else if row.Hovered() {
								row.Background(p.Hover)
							}
							row.Children(func() {
								tag := s.Tag
								if tag == "" {
									tag = "S"
								}
								ui.Row(c).Width(16).Height(16).Center().Radius(3).Background(p.Accent.Alpha(0.16)).Children(func() {
									ui.Text(c, tag).FontSize(9.5).Bold().TextColor(p.Accent)
								})
								lbl := ui.Text(c, s.Name).FontSize(12).TextColor(p.Text).SingleLine()
								if sel {
									lbl.Bold()
								}
								ui.Text(c, s.Kind).FontSize(10.5).TextColor(p.TextDim)
								ui.Textf(c, "%s:%d", s.Signature, s.StartLine).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
							})
							if row.Clicked() {
								a.jumpWorkspaceSymbol(s)
							}
						}
					})
				})
			}
		})
		if submitted && len(items) > 0 {
			a.jumpWorkspaceSymbol(items[a.wsSymbolsIdx])
		}
	})
}

func (a *App) jumpWorkspaceSymbol(s engine.SymbolEntry) {
	a.wsSymbolsOpen = false
	if s.Signature == "" {
		return
	}
	abs := a.resolveTreeAbsPath(s.Signature)
	a.pushHistory()
	a.navigateTo(abs, s.StartLine, 1)
	a.statusMsg = fmt.Sprintf("跳转到符号 %s (%s:%d)", s.Name, s.Signature, s.StartLine)
}

// --- GoLand Recent Files (⌘E, includes closed files) ---

func (a *App) recentFilesModal(c *ui.Context, p theme.Palette) {
	if !a.recentFilesOpen {
		return
	}
	q := strings.ToLower(strings.TrimSpace(a.recentFilesQuery))
	var filtered []string
	for _, abs := range a.recentFiles {
		rel := a.eng.VirtualRelPath(abs)
		if q == "" || strings.Contains(strings.ToLower(rel), q) {
			filtered = append(filtered, abs)
		}
	}
	if a.recentFilesIdx >= len(filtered) {
		a.recentFilesIdx = 0
	} else if a.recentFilesIdx < 0 && len(filtered) > 0 {
		a.recentFilesIdx = len(filtered) - 1
	}

	if c.Shortcut(0, ui.KeyDown) && len(filtered) > 0 {
		a.recentFilesIdx = (a.recentFilesIdx + 1) % len(filtered)
	}
	if c.Shortcut(0, ui.KeyUp) && len(filtered) > 0 {
		a.recentFilesIdx = (a.recentFilesIdx - 1 + len(filtered)) % len(filtered)
	}

	wincFloatingCard(c, p, &a.recentFilesOpen, 520, func() {
		var submitted bool
		ui.Column(c).FillWidth().Padding(10).Gap(6).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				theme.DrawIcon(c, theme.IconClock, 13, p.Accent)
				inp := ui.SearchField(c, &a.recentFilesQuery).Grow(1).AutoFocus().Placeholder(fmt.Sprintf("最近访问的文件 (%s · 含已关闭文件)...", keymap.DisplayStroke("⌘E")))
				if inp.Submitted() {
					submitted = true
				}
				ui.Text(c, "ESC").FontSize(10).TextColor(p.TextDim).Padding(0, 4)
			})

			if len(filtered) == 0 {
				ui.Text(c, "暂无匹配的最近文件记录").FontSize(11.5).TextColor(p.TextDim).Padding(8, 6)
			} else {
				ui.Scroll(c).MaxHeight(320).FillWidth().Children(func() {
					ui.Column(c).Gap(2).Children(func() {
						for i, abs := range filtered {
							fAbs := abs
							sel := i == a.recentFilesIdx
							isOpen := slices.Contains(a.openOrder, fAbs)
							rel := a.eng.VirtualRelPath(fAbs)
							base := filepath.Base(rel)
							dir := filepath.ToSlash(filepath.Dir(rel))
							if dir == "." {
								dir = ""
							}

							row := ui.Row(c.Key(fmt.Sprintf("rf-%d-%s", i, rel))).Height(28).Padding(0, 8).Gap(7).
								AlignItems(ui.Center).Radius(theme.RadiusRow)
							if sel {
								row.Background(p.Selected)
							} else if row.Hovered() {
								row.Background(p.Hover)
							}
							row.Children(func() {
								theme.DrawFileIcon(c, base, p)
								lbl := ui.Text(c, base).FontSize(12).TextColor(p.Text)
								if sel {
									lbl.Bold()
								}
								if dir != "" {
									ui.Text(c, dir).FontSize(10.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								} else {
									ui.Box(c).Grow(1)
								}
								if isOpen {
									ui.Text(c, "已打开").FontSize(10).TextColor(p.Accent)
								} else {
									ui.Text(c, "已关闭").FontSize(10).TextColor(p.TextDim)
								}
							})
							if row.Clicked() {
								a.recentFilesOpen = false
								a.openFileTab(fAbs)
							}
						}
					})
				})
			}
		})
		if submitted && len(filtered) > 0 {
			a.recentFilesOpen = false
			a.openFileTab(filtered[a.recentFilesIdx])
		}
	})
}

// --- GoLand Quick Definition Peek (⌘Y / ⌥Space) ---

func peekTargetFromResult(res *engine.SmartNavResult) *engine.LocationInfo {
	if res == nil {
		return nil
	}
	if res.Direct != nil {
		return res.Direct
	}
	if len(res.Choices) > 0 {
		return &res.Choices[0].Location
	}
	return nil
}

func (a *App) openQuickDefinitionPeek(doc *engine.Document, offset int) {
	if doc == nil {
		return
	}
	key, _ := makeNavRequestKey("peek", doc, offset)
	if a.peekDefCancel != nil && a.peekDefKey == key && key.doc != nil {
		a.peekDefOpen = true
		return
	}
	a.cancelPendingPeek()
	seq := a.peekDefSeq

	docVer := key.docVer
	anchor := a.captureCaretAnchor(doc, offset)

	a.peekDefKey = key
	a.peekDefOpen = true
	a.peekDefLoading = true
	a.peekDefErr = ""
	a.peekDefLines = nil
	a.peekDefPath = ""
	a.peekDefRelPath = ""
	a.peekDefTitle = "快速定义预览 (Quick Definition)"

	applyResult := func(res *engine.SmartNavResult, target *engine.LocationInfo, snippet []string, err error) {
		a.peekDefLoading = false
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			a.peekDefErr = a.formatNavError(doc, err)
			return
		}
		if res != nil && res.Confidence == engine.NavConfidenceCandidate {
			choices := res.Choices
			if len(choices) == 0 && res.Direct != nil {
				choices = []engine.NavChoice{{Location: *res.Direct, Kind: "def"}}
			}
			if len(choices) > 1 {
				a.peekDefOpen = false
				a.openNavChoicesWithMeta(res.Symbol, false, choices, anchor, res.Source, res.FallbackReason)
				a.statusMsg = fmt.Sprintf(a.tr("发现 %d 个候选位置", "Found %d candidate(s)"), len(choices))
				return
			}
			if len(choices) == 1 && target == nil {
				loc := choices[0].Location
				target = &loc
			}
		}
		if target == nil {
			if res != nil && res.StopReason != "" {
				a.peekDefErr = res.StopReason
			} else {
				a.peekDefErr = a.tr("未找到光标处符号的定义", "No definition found for symbol at cursor")
			}
			return
		}
		a.peekDefPath = target.Path
		a.peekDefRelPath = target.RelPath
		a.peekDefLine = target.Line
		title := fmt.Sprintf("%s:%d", target.RelPath, target.Line)
		if res != nil && res.Confidence == engine.NavConfidenceCandidate {
			title += a.tr(" (⚡ AST 候选)", " (⚡ AST Candidate)")
		}
		a.peekDefTitle = title
		a.peekDefLines = snippet
	}

	eng := a.eng
	if eng == nil {
		a.peekDefLoading = false
		a.peekDefKey = navRequestKey{}
		return
	}
	smartDefFn := a.navSmartDefFn
	queryDef := func(ctx context.Context) (*engine.SmartNavResult, *engine.LocationInfo, []string, error) {
		var (
			res *engine.SmartNavResult
			err error
		)
		if smartDefFn != nil {
			res, err = smartDefFn(ctx, eng, doc, offset)
		} else {
			res, err = eng.SmartDefinitionAtOffset(ctx, doc, offset)
		}
		var target *engine.LocationInfo
		var snippet []string
		if err == nil && res != nil {
			isMultiCandidate := res.Confidence == engine.NavConfidenceCandidate && len(res.Choices) > 1
			if !isMultiCandidate {
				if target = peekTargetFromResult(res); target != nil {
					snippet = readPeekSnippetWithEngine(eng, target.Path, target.Line, 18)
				}
			}
		}
		return res, target, snippet, err
	}

	if a.isHeadless() {
		ctx, cancel := context.WithTimeout(context.Background(), lspPeekTimeout)
		defer cancel()
		res, target, snippet, err := queryDef(ctx)
		a.peekDefKey = navRequestKey{}
		if doc.Buffer != nil && doc.Buffer.Version() != docVer {
			a.peekDefLoading = false
			a.peekDefOpen = false
			return
		}
		applyResult(res, target, snippet, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), lspPeekTimeout)
	a.peekDefCancel = cancel
	go func() {
		defer cancel()
		res, target, snippet, err := queryDef(ctx)
		a.postUI(func() {
			if a.eng != eng || seq != a.peekDefSeq {
				return
			}
			a.peekDefCancel = nil
			a.peekDefKey = navRequestKey{}
			curTab := a.tabs[doc.AbsPath]
			onCodePage := a.page == 0 && a.activeDiffKey == "" && a.plugins.activeTabKey == "" && a.pr.activeTabKey == ""
			isVisibleDoc := onCodePage && (a.activeAbs == doc.AbsPath || (a.splitOpen && a.splitAbs == doc.AbsPath))
			if !a.peekDefOpen || curTab == nil || curTab.doc != doc || !isVisibleDoc || doc.Buffer == nil || doc.Buffer.Version() != docVer {
				a.peekDefLoading = false
				a.peekDefOpen = false
				return
			}
			applyResult(res, target, snippet, err)
		})
	}()
}

func (a *App) readPeekSnippet(absPath string, oneBasedLine, count int) []string {
	var eng *engine.Engine
	if a != nil {
		eng = a.eng
	}
	return readPeekSnippetWithEngine(eng, absPath, oneBasedLine, count)
}

func readPeekSnippetWithEngine(eng *engine.Engine, absPath string, oneBasedLine, count int) []string {
	if oneBasedLine < 1 {
		oneBasedLine = 1
	}
	return eng.ReadDocumentLines(absPath, oneBasedLine, count)
}

func readPeekSnippet(absPath string, oneBasedLine, count int) []string {
	return readPeekSnippetWithEngine(nil, absPath, oneBasedLine, count)
}

func (a *App) quickDefPeekModal(c *ui.Context, p theme.Palette) {
	if !a.peekDefOpen {
		return
	}
	wincFloatingCard(c, p, &a.peekDefOpen, 640, func() {
		ui.Column(c).FillWidth().Children(func() {
			ui.Row(c).Height(36).Padding(0, 12).Gap(8).AlignItems(ui.Center).
				Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconCode, 12.5, p.Accent)
				ui.Text(c, a.peekDefTitle).FontSize(12).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if a.peekDefPath != "" {
					if wincPillBtn(c, p, "peek-split", "右屏打开", false) {
						path := a.peekDefPath
						a.cancelPendingPeek()
						a.openInSplit(path)
					}
					if wincPillBtn(c, p, "peek-jump", "打开并跳转", true) {
						path, ln := a.peekDefPath, a.peekDefLine
						a.cancelPendingPeek()
						a.pushHistory()
						a.navigateTo(path, ln, 1)
					}
				}
				if wincIconBtn(c, p, "peek-close", theme.IconClose, 20, false, false, "关闭 (Esc)") {
					a.cancelPendingPeek()
				}
			})

			if a.peekDefLoading {
				ui.Column(c).FillWidth().Padding(20).Center().Children(func() {
					ui.Text(c, "正在向 gopls 查询定义源码...").FontSize(12).TextColor(p.TextMuted)
				})
				return
			}
			if a.peekDefErr != "" {
				ui.Column(c).FillWidth().Padding(20).Center().Children(func() {
					ui.Text(c, a.peekDefErr).FontSize(12).TextColor(p.Error)
				})
				return
			}
			ui.Scroll(c).MaxHeight(340).FillWidth().Background(p.CardBg).Children(func() {
				ui.Column(c).FillWidth().Padding(8, 12).Gap(2).Children(func() {
					for i, line := range a.peekDefLines {
						ln := a.peekDefLine + i
						row := ui.Row(c.Key(fmt.Sprintf("pk-%d", ln))).Gap(12).AlignItems(ui.Center)
						if i == 0 {
							row.Background(p.CurrentFile).Radius(3)
						}
						row.Children(func() {
							ui.Textf(c, "%4d", ln).FontSize(11).TextColor(p.Gutter).Width(36)
							ui.Text(c, strings.TrimRight(line, "\r")).FontSize(12).TextColor(p.SynText).Grow(1)
						})
					}
				})
			})
		})
	})
	if !a.peekDefOpen && (a.peekDefCancel != nil || a.peekDefLoading || a.peekDefKey.doc != nil) {
		a.cancelPendingPeek()
	}
}
