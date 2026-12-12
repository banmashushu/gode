package ui

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"slices"

	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/keymap"
	"gode/internal/theme"
)

type tabDragPayload struct {
	Abs string
}

// tabDisplayTitle returns the concise display filename for a tab pill.
// For virtual zip:// archive URIs, it returns the basename of the inner path (e.g. App.java)
// rather than the raw zip:// URL.
func tabDisplayTitle(doc *engine.Document, absPath string) string {
	target := absPath
	if target == "" && doc != nil {
		target = doc.AbsPath
	}
	if deps.IsZipURI(target) {
		if archivePath, innerPath, ok := deps.ParseZipURI(target); ok {
			if innerPath != "" {
				return path.Base(innerPath)
			}
			return filepath.Base(archivePath)
		}
	}
	if target == "" && doc != nil && doc.RelPath != "" {
		return filepath.Base(doc.RelPath)
	}
	return filepath.Base(target)
}

// tabTooltipPath returns the descriptive hover tooltip for a tab pill, including
// read-only / external library annotations when applicable.
func tabTooltipPath(doc *engine.Document, absPath string) string {
	target := absPath
	if target == "" && doc != nil {
		target = doc.AbsPath
	}
	if deps.IsZipURI(target) {
		if archivePath, innerPath, ok := deps.ParseZipURI(target); ok {
			return filepath.Base(archivePath) + "!/" + innerPath + " " + tr("(只读)", "(Read-Only)")
		}
		return target + " " + tr("(只读)", "(Read-Only)")
	}
	if doc != nil && doc.ExternalReadOnly {
		baseTip := target
		if baseTip == "" {
			baseTip = filepath.ToSlash(doc.RelPath)
		}
		return baseTip + " " + tr("(外部依赖只读)", "(External Read-Only)")
	}
	if doc != nil && doc.RelPath != "" {
		return filepath.ToSlash(doc.RelPath)
	}
	return filepath.ToSlash(target)
}

// editorTopBarView renders Winc's unified 38px minimalist Editor Island top bar:
// - Horizontally scrollable floating pill tabs (file tabs with drag-to-reorder + independent Diff Tabs)
// - Crisp `+` (Quick Open) and `⌄` (Tab List Popover Menu)
// - Contextual-only Debug controls & AI Edit Review pills (zero clutter at rest).
func (a *App) editorTopBarView(c *ui.Context, p theme.Palette, tab *editorTab) {
	dbg, _ := a.eng.DebugState(context.Background())
	isDebugging := dbg != nil && (dbg.State == "starting" || dbg.State == "running" || dbg.State == "paused")

	// When the sidebar is collapsed, leave room on the left for macOS traffic lights + sidebar toggle.
	leftPad := float32(8)
	if !a.showSidebar {
		leftPad = theme.TrafficLightPad
	}

	// Detect duplicate basenames across open tabs (Winc top_bar.rs behavior).
	nameCounts := make(map[string]int, len(a.openOrder))
	for _, abs := range a.openOrder {
		if t, ok := a.tabs[abs]; ok {
			nameCounts[tabDisplayTitle(t.doc, abs)]++
		}
	}

	// Index Git status for tab filename tinting (across all attached roots).
	mergedGit := a.mergedTreeGitStatus()
	tabGit := make(map[string]string, len(mergedGit.Conflicts)+len(mergedGit.Staged)+len(mergedGit.Unstaged))
	for _, s := range mergedGit.Unstaged {
		tabGit[filepath.ToSlash(s.RelPath)] = mapGitStatusToTreeCode(s)
	}
	for _, s := range mergedGit.Staged {
		tabGit[filepath.ToSlash(s.RelPath)] = mapGitStatusToTreeCode(s)
	}
	for _, s := range mergedGit.Conflicts {
		tabGit[filepath.ToSlash(s.RelPath)] = "C"
	}

	diffActive := a.activeDiffKey != ""
	rightPad := float32(8)
	if !a.ai.show {
		if tbRight := c.TitleBar().Right; tbRight > 0 {
			rightPad += tbRight
		}
	}
	bar := ui.Row(c).Height(theme.TopBarHeight).FillWidth().Padding(0, rightPad, 0, leftPad).Gap(4).
		AlignItems(ui.Center).DragWindow()
	if diffActive || a.page == 1 {
		// Subtle separator only in Diff mode where a dedicated 28px diff sub-header sits below.
		bar.BorderWidth(0, 0, 1, 0).BorderColor(p.Border)
	}

	var reorderSrc, reorderDst string
	var pendingCloseAbs string
	var pendingCloseDiffKey string
	var listBtn ui.Element
	activeTabKey := ""
	if diffActive {
		activeTabKey = "dtab:" + a.activeDiffKey
	} else if a.activeAbs != "" {
		activeTabKey = "tab:" + a.activeAbs
	}
	shouldRevealActive := activeTabKey != "" && activeTabKey != a.lastScrolledTabKey
	hasOverflow := a.tabBarScroll.MaxX > 2 || a.tabBarScroll.X > 2
	if hasOverflow != a.lastTabBarOverflow {
		a.lastTabBarOverflow = hasOverflow
		if activeTabKey != "" {
			shouldRevealActive = true
		}
	}
	if stripW := a.tabStripHandle.Bounds(c).W; stripW > 0 {
		diffW := stripW - a.lastTabStripW
		if diffW < 0 {
			diffW = -diffW
		}
		if a.lastTabStripW > 0 && diffW > 1 && activeTabKey != "" {
			shouldRevealActive = true
		}
		a.lastTabStripW = stripW
	}

	bar.Children(func() {
		// Stable left overflow button whenever tabs overflow (avoids ±24px layout jitter
		// when X crosses 0 or MaxX during tab close / reveal).
		if hasOverflow {
			canLeft := a.tabBarScroll.X > 2
			if wincIconBtn(c, p, "tab-scroll-left", theme.IconBack, 20, false, !canLeft, a.tr("向左滚动标签", "Scroll tabs left")) && canLeft {
				target := a.tabBarScroll.X - 220
				if target < 0 {
					target = 0
				}
				a.tabBarScroll.ScrollTo(target, 0, ui.Smooth)
			}
		}

		// Horizontally scrollable file tabs + independent Diff Tabs (auto-scrolls active tab into view)
		ui.ScrollHorizontal(c.Key("editor-tab-strip")).Bind(&a.tabStripHandle).TrackScroll(&a.tabBarScroll).Scrollbars(false).
			Grow(1).MinWidth(0).FillHeight().Gap(3).AlignItems(ui.Center).Children(func() {
			lastWasActive := false
			renderedAny := false

			// 1. File Tabs (with live Drag-to-Reorder!)
			for idx, abs := range a.openOrder {
				t, ok := a.tabs[abs]
				if !ok {
					continue
				}
				active := !diffActive && abs == a.activeAbs
				if renderedAny && !active && !lastWasActive {
					ui.Box(c).Width(1).Height(theme.TabDividerHeight).Shrink(0).Background(p.TabDivider)
				}
				renderedAny = true
				lastWasActive = active

				relSlash := filepath.ToSlash(t.doc.RelPath)
				base := tabDisplayTitle(t.doc, abs)
				parentDir := ""
				if nameCounts[base] > 1 {
					if deps.IsZipURI(abs) {
						if archivePath, _, ok := deps.ParseZipURI(abs); ok {
							parentDir = filepath.Base(archivePath)
						}
					} else {
						dir := filepath.ToSlash(filepath.Dir(relSlash))
						if dir != "." && dir != "" {
							parentDir = filepath.Base(dir)
						}
					}
				}

				pill := ui.Row(c.Key("tab:"+abs)).Height(theme.TabHeight).Shrink(0).Padding(0, 6, 0, 9).Gap(5).
					AlignItems(ui.Center).Radius(theme.RadiusTab).Cursor(ui.CursorPointer).
					Tooltip(tabTooltipPath(t.doc, abs)).
					Transition(theme.HoverTransition()).
					Drag(tabDragPayload{Abs: abs})
				if active && shouldRevealActive {
					// Use instant absolute ScrollIntoView (not Smooth wheelGlide) so closing a
					// tab while scrolled right never double-subtracts the closed tab's width.
					pill.ScrollIntoView(ui.ScrollIntoViewOptions{
						Inline: ui.ScrollNearest,
					})
					a.lastScrolledTabKey = activeTabKey
				}

				hovered := pill.Hovered()
				draggedPayload, isDragOver := ui.DragOver[tabDragPayload](pill)
				showDropIndicator := isDragOver && draggedPayload.Abs != abs
				if dropped, ok := ui.Drop[tabDragPayload](pill); ok && dropped.Abs != abs {
					reorderSrc = dropped.Abs
					reorderDst = abs
				}

				if active {
					pill.Background(p.TabFill).BorderWidth(1).BorderColor(p.TabEdge)
				} else if showDropIndicator {
					pill.Background(p.Accent.Alpha(0.10))
				} else if hovered {
					pill.Background(p.Hover)
				}

				var closed bool
				gitCode := tabGit[relSlash]
				pill.Children(func() {
					if showDropIndicator {
						ui.Box(c).Absolute().Left(0).Top(3).Bottom(3).Width(2).Radius(1).Background(p.Accent)
					}
					theme.DrawFileIcon(c, base, p)
					nameCol := p.TextMuted
					if active {
						nameCol = p.Text
					}
					if gitCode != "" && !t.doc.ExternalReadOnly {
						nameCol = a.treeGitColor(p, gitCode, false)
					}
					nameLbl := ui.Text(c, base).FontSize(12).TextColor(nameCol).MaxWidth(180).SingleLine().Ellipsis("…")
					if active {
						nameLbl.Bold()
					}
					if abs == a.provisionalAbs {
						nameLbl.Italic()
					}
					if t.doc.ExternalReadOnly {
						ui.Text(c, "🔒").FontSize(10).TextColor(p.TextDim).Shrink(0)
					}
					if parentDir != "" {
						ui.Text(c, parentDir).FontSize(10.5).TextColor(p.TextDim).MaxWidth(90).SingleLine().Ellipsis("…")
					}

					// Right slot: modified dot when dirty & unhovered, close × on hover or active
					dirty := t.doc.Buffer.Modified()
					closeBox := ui.Row(c.Key("tab-close:" + abs)).Width(16).Height(16).Shrink(0).Center().Radius(4)
					if closeBox.Hovered() {
						closeBox.Background(p.Hover)
					}
					closeBox.Children(func() {
						if dirty && !hovered && !closeBox.Hovered() {
							ui.Box(c).Width(6).Height(6).Radius(3).Background(p.Accent)
						} else if active || hovered || closeBox.Hovered() {
							col := p.TextDim
							if active || hovered {
								col = p.TextMuted
							}
							if closeBox.Hovered() {
								col = p.Text
							}
							theme.DrawIcon(c, theme.IconClose, 9.5, col)
						}
					})
					if closeBox.Clicked() {
						closed = true
					}
				})

				pill.ContextMenu(func(m *ui.Menu) {
					if m.Item(a.tr("关闭标签", "Close Tab")).Trailing(keymap.DisplayStroke("⌘W")).Chosen() {
						closed = true
					}
					if m.Item(a.tr("关闭其他标签", "Close Other Tabs")).Disabled(len(a.openOrder) <= 1).Chosen() {
						a.closeOtherTabs(abs)
					}
					if m.Item(a.tr("关闭右侧所有标签", "Close Tabs to Right")).Disabled(idx >= len(a.openOrder)-1).Chosen() {
						a.closeTabsToRight(abs)
					}
					if m.Item(a.tr("关闭左侧所有标签", "Close Tabs to Left")).Disabled(idx <= 0).Chosen() {
						a.closeTabsToLeft(abs)
					}
					if m.Item(a.tr("关闭未修改的标签", "Close Unmodified Tabs")).Chosen() {
						a.closeUnmodifiedTabs()
					}
					if m.Item(a.tr("关闭全部标签", "Close All Tabs")).Chosen() {
						a.closeAllTabs()
					}
					m.Separator()
					if m.Item(a.tr("在文件树中定位", "Reveal in File Tree")).Chosen() {
						a.showSidebar = true
						a.sidebarTab = 0
						a.revealFileInTree(relSlash)
					}
					if m.Item(a.tr("审阅文件 Diff", "Open File Diff")).Chosen() {
						repoRoot, localRel := a.gitRepoPathFor(abs)
						if filepath.Clean(a.activeGitRootDir()) != filepath.Clean(repoRoot) {
							a.setActiveGitRoot(repoRoot)
						}
						if a.gitStatus.IsRepo {
							a.openDiffTab(localRel, false)
						} else {
							a.activeDiffKey = ""
							a.activeAbs = abs
							a.page = 1
						}
					}
					if m.Item(a.tr("在右侧分屏打开", "Open in Split Right")).Trailing(keymap.DisplayStroke("⌘\\")).Chosen() {
						a.openInSplit(abs)
					}
					if m.Item(a.tr("向左移动标签", "Move Tab Left")).Trailing(keymap.DisplayStroke("⇧⌘[")).Disabled(idx <= 0).Chosen() {
						a.moveTab(abs, -1)
					}
					if m.Item(a.tr("向右移动标签", "Move Tab Right")).Trailing(keymap.DisplayStroke("⇧⌘]")).Disabled(idx >= len(a.openOrder)-1).Chosen() {
						a.moveTab(abs, 1)
					}
					m.Separator()
					if m.Item(a.tr("复制相对路径", "Copy Relative Path")).Chosen() {
						c.WriteClipboard(relSlash)
						a.statusMsg = a.tr("已复制 ", "Copied ") + relSlash
					}
					if m.Item(a.tr("复制绝对路径", "Copy Absolute Path")).Chosen() {
						c.WriteClipboard(abs)
						a.statusMsg = a.tr("已复制绝对路径", "Copied absolute path")
					}
					if m.Item(a.tr("复制文件名", "Copy File Name")).Chosen() {
						c.WriteClipboard(base)
						a.statusMsg = a.tr("已复制 ", "Copied ") + base
					}
					if m.Item(a.tr("在访达中显示", "Reveal in Finder")).Disabled(deps.IsZipURI(abs)).Chosen() {
						revealInOSFileManager(abs)
					}
				})

				if closed {
					pendingCloseAbs = abs
				} else if pill.Clicked() {
					prevAbs := a.activeAbs
					if prevAbs != "" && prevAbs != abs {
						a.pushHistory()
						a.maybeAutoSaveOnFocusLeave(prevAbs)
					}
					if !diffActive && a.activeAbs == abs && a.provisionalAbs == abs {
						a.provisionalAbs = ""
					}
					a.activeDiffKey = ""
					a.page = 0
					a.activeAbs = abs
					a.suppressAutoFocusAbs = ""
					a.syncGitRootForAbsPath(abs)
					a.lastScrolledTabKey = ""
					pill.ScrollIntoView(ui.ScrollIntoViewOptions{
						Inline: ui.ScrollNearest,
					})
					a.recordTabVisit(abs)
					if a.cfg.AutoFollowTree {
						a.revealFileInTree(t.doc.RelPath)
					}
				}
			}

			// 2. Independent Diff Tabs right after File Tabs (Winc SKILL.md · 差异 style!)
			for _, dt := range a.diffTabs {
				dtCur := dt
				active := a.activeDiffKey == dtCur.Key
				if renderedAny && !active && !lastWasActive {
					ui.Box(c).Width(1).Height(theme.TabDividerHeight).Shrink(0).Background(p.TabDivider)
				}
				renderedAny = true
				lastWasActive = active

				dtTip := dtCur.Title
				switch dtCur.Kind {
				case diffTabCommitFile:
					dtTip = dtCur.RelPath + " @ " + dtCur.CommitShort
					if dtCur.CommitSubject != "" {
						dtTip += " · " + dtCur.CommitSubject
					}
				case diffTabCommit:
					dtTip = dtCur.CommitShort
					if dtCur.CommitSubject != "" {
						dtTip += " · " + dtCur.CommitSubject
					}
				default:
					if dtCur.RelPath != "" {
						dtTip = dtCur.RelPath
					}
				}
				pill := ui.Row(c.Key("dtab:"+dtCur.Key)).Height(theme.TabHeight).Shrink(0).Padding(0, 6, 0, 9).Gap(5).
					AlignItems(ui.Center).Radius(theme.RadiusTab).Cursor(ui.CursorPointer).
					Tooltip(dtTip).Transition(theme.HoverTransition())
				if active && shouldRevealActive {
					// Use instant absolute ScrollIntoView (not Smooth wheelGlide) so closing a
					// tab while scrolled right never double-subtracts the closed tab's width.
					pill.ScrollIntoView(ui.ScrollIntoViewOptions{
						Inline: ui.ScrollNearest,
					})
					a.lastScrolledTabKey = activeTabKey
				}
				hovered := pill.Hovered()
				if active {
					pill.Background(p.TabFill).BorderWidth(1).BorderColor(p.TabEdge)
				} else if hovered {
					pill.Background(p.Hover)
				}

				var closed bool
				pill.Children(func() {
					icCol := p.Accent
					if dtCur.Staged {
						icCol = p.GitAdd
					}
					theme.DrawIcon(c, theme.IconDiff, 11.5, icCol)
					lblCol := p.TextMuted
					if active {
						lblCol = p.Text
					}
					lbl := ui.Text(c, dtCur.Title).FontSize(12).TextColor(lblCol).SingleLine()
					if active {
						lbl.Bold()
					}
					if dtCur.EditDoc != nil && dtCur.EditDoc.Buffer.Modified() && !dtCur.Staged {
						ui.Box(c).Width(6).Height(6).Radius(3).Background(p.Warning).Shrink(0)
					}
					closeBox := ui.Row(c.Key("dtab-close:" + dtCur.Key)).Width(16).Height(16).Shrink(0).Center().Radius(4)
					if closeBox.Hovered() {
						closeBox.Background(p.Hover)
					}
					closeBox.Children(func() {
						if active || hovered || closeBox.Hovered() {
							col := p.TextMuted
							if closeBox.Hovered() {
								col = p.Text
							}
							theme.DrawIcon(c, theme.IconClose, 9.5, col)
						}
					})
					if closeBox.Clicked() {
						closed = true
					}
				})

				pill.ContextMenu(func(m *ui.Menu) {
					if m.Item(a.tr("关闭差异标签", "Close Diff Tab")).Chosen() {
						closed = true
					}
					if dtCur.RelPath != "" && a.eng != nil {
						if m.Item(a.tr("跳转到源文件", "Open Source File")).Chosen() {
							abs := filepath.Clean(filepath.Join(a.activeGitRootDir(), filepath.FromSlash(dtCur.RelPath)))
							a.openFileTab(abs)
						}
					}
					if m.Item(a.tr("刷新差异", "Refresh Diff")).Chosen() {
						a.loadGitDiffIntoTab(dtCur)
					}
					m.Separator()
					if m.Item(a.tr("关闭所有差异标签", "Close All Diff Tabs")).Chosen() {
						a.diffTabs = nil
						a.activeDiffKey = ""
						a.page = 0
					}
				})

				if closed {
					pendingCloseDiffKey = dtCur.Key
				} else if pill.Clicked() {
					a.activeDiffKey = dtCur.Key
					a.page = 1
					a.lastScrolledTabKey = ""
					pill.ScrollIntoView(ui.ScrollIntoViewOptions{
						Inline: ui.ScrollNearest,
					})
					if dtCur.Kind == diffTabFile && dtCur.RelPath != "" {
						a.gitDiffRelPath = dtCur.RelPath
						a.gitDiffStaged = dtCur.Staged
						if dtCur.Result != nil {
							a.gitDiffResult = dtCur.Result
						}
					}
				}
			}
		})

		// Stable right overflow button whenever tabs overflow
		if hasOverflow {
			canRight := a.tabBarScroll.MaxX > 2 && a.tabBarScroll.X < a.tabBarScroll.MaxX-2
			if wincIconBtn(c, p, "tab-scroll-right", theme.IconForward, 20, false, !canRight, a.tr("向右滚动标签", "Scroll tabs right")) && canRight {
				target := a.tabBarScroll.X + 220
				if target > a.tabBarScroll.MaxX {
					target = a.tabBarScroll.MaxX
				}
				a.tabBarScroll.ScrollTo(target, 0, ui.Smooth)
			}
		}

		// Right: Minimalist Winc action cluster (+ Quick Open, ⌄ Tab List, and contextual-only Debug/AI pills)
		ui.Row(c).Gap(3).Shrink(0).AlignItems(ui.Center).Children(func() {
			// Live Passenger Agent Pill appears ONLY when active or awaiting approval!
			if a.eng.CurrentAgentTool() != "" || a.eng.PendingPermission() != nil {
				a.agentTopBarPill(c, p)
			}
			// Multi-File AI Edit Review Queue Pill appears ONLY when unreviewed AI edits exist
			// AND the built-in AI sidebar (which has its own collapsible Review Tray) is closed.
			if !a.ai.show {
				if aiFiles := a.eng.AgentEditedFiles(); len(aiFiles) > 0 {
					btn := ui.Row(c.Key("top-ai-queue")).Height(24).Padding(0, 8).Gap(5).AlignItems(ui.Center).
						Radius(theme.RadiusTab).Background(p.AIViolet.Alpha(0.14)).BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.32)).
						Cursor(ui.CursorPointer)
					if btn.Hovered() {
						btn.Background(p.AIViolet.Alpha(0.22))
					}
					btn.Children(func() {
						theme.DrawIcon(c, theme.IconAI, 11.5, p.AIViolet)
						ui.Textf(c, "AI 改动 (%d)", len(aiFiles)).FontSize(11).Bold().TextColor(p.AIViolet).SingleLine()
					})
					if btn.Clicked() {
						a.aiReviewOpen = true
					}
				}
			}

			// Contextual Delve Debug controls appear ONLY while debugging!
			if isDebugging {
				if dbg.State == "starting" {
					ui.Row(c.Key("dbg-top-starting")).Height(22).Padding(0, 6).Gap(5).AlignItems(ui.Center).
						Radius(theme.RadiusRow).Background(p.Accent.Alpha(0.12)).Children(func() {
						loading.Arc(c, loading.Options{Size: 11, Color: p.Accent})
						ui.Text(c, a.tr("启动调试中", "Starting dlv")).FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
					})
				}
				if dbg.State == "paused" {
					if wincColoredIconBtn(c, p, "dbg-cont", theme.IconPlay, 24, p.Success, a.tr("继续运行", "Continue")) {
						a.controlDebug("continue")
					}
					if wincColoredIconBtn(c, p, "dbg-over", theme.IconStepOvr, 24, p.Warning, a.tr("单步跳过 (Step Over)", "Step Over")) {
						a.controlDebug("step_over")
					}
					if wincIconBtn(c, p, "dbg-in", theme.IconStepIn, 24, false, false, a.tr("步入 (Step In)", "Step In")) {
						a.controlDebug("step_in")
					}
					if wincColoredIconBtn(c, p, "dbg-smart-in", theme.IconSmartStep, 24, p.AIViolet, a.withShortcutHint(a.tr("智能步入", "Smart Step Into"), keymap.ActionSmartStepInto)) {
						a.triggerSmartStepInto()
					}
				}
				if wincColoredIconBtn(c, p, "dbg-stop", theme.IconStop, 24, p.Error, a.tr("停止调试", "Stop Debugging")) {
					a.controlDebug("stop")
				}
				wincSep(c, p)
			}

			// Minimalist Code Navigation Map toggle (when viewing a code/text file)
			if !diffActive && tab != nil && tab.doc != nil && !tab.doc.BinaryFile {
				if wincIconBtn(c, p, "tab-codemap", theme.IconMap, 24, a.cfg.Minimap, false, a.tr("切换代码导航地图 (Code Navigation Map)", "Toggle Code Navigation Map")) {
					a.cfg.Minimap = !a.cfg.Minimap
					a.persistSettings()
				}
			}

			// Built-in AI Agent Sidebar quick toggle (✨)
			if wincColoredIconBtn(c, p, "tab-toggle-ai", theme.IconAI, 24, func() ui.Color {
				if a.ai.show {
					return p.AIViolet
				}
				return p.TextMuted
			}(), a.withShortcutHint(a.tr("展开/收起 AI Agent 侧栏", "Toggle AI Agent Sidebar"), keymap.ActionToggleAI)) {
				a.toggleAISidebar(c)
			}

			// Minimalist Winc + (Quick Open) & ⌄ (Tab List Popover Menu)
			if wincIconBtn(c, p, "tab-new", theme.IconPlus, 24, false, false, fmt.Sprintf(a.tr("快速打开文件 (%s)", "Quick Open (%s)"), keymap.DisplayStroke("⌘P"))) {
				a.openQuickOpen()
			}

			listBtn = ui.Row(c.Key("tab-list-menu")).Width(24).Height(24).Shrink(0).Center().Radius(theme.RadiusRow).
				Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
				Label(a.tr("打开的标签列表", "Open tabs list"))
			fg := p.TextMuted
			if a.tabListMenuOpen {
				listBtn.Background(p.CurrentFile)
				fg = p.Accent
			} else if listBtn.Hovered() {
				listBtn.Background(p.Hover)
				fg = p.Text
			}
			listBtn.Children(func() {
				theme.DrawIcon(c, theme.IconChevD, 11.5, fg)
			})
			if listBtn.Clicked() {
				a.tabListMenuOpen = !a.tabListMenuOpen
			}
		})
	})

	if pendingCloseAbs != "" {
		a.requestCloseTab(pendingCloseAbs)
	}
	if pendingCloseDiffKey != "" {
		a.closeDiffTab(pendingCloseDiffKey)
	}
	if reorderSrc != "" && reorderDst != "" {
		a.reorderTab(reorderSrc, reorderDst)
		a.lastScrolledTabKey = ""
	}

	// Tab List Popover Menu anchored directly below the ⌄ button.
	a.renderTabListPopover(c, p, listBtn)
}

func (a *App) renderTabListPopover(c *ui.Context, p theme.Palette, anchor ui.Element) {
	if !anchor.Valid() {
		return
	}
	shadowA := float32(0.42)
	if !p.Dark {
		shadowA = 0.14
	}
	ui.PopoverBase(c, anchor, &a.tabListMenuOpen, func(panel ui.Element) {
		panel.AttachTo(anchor, ui.AnchorBottomRight, ui.AnchorTopRight).
			Margin(4, 0, 0, 0).Width(276).MaxHeight(420).Padding(4).
			Radius(theme.RadiusBar).Background(p.PopupBg).
			BorderWidth(1).BorderColor(p.PopupBorder).Clip().
			Shadow(0, 10, 28, 0, ui.RGBA(0, 0, 0, shadowA)).
			Transition(theme.PopupTransition())

		ui.Column(c).FillWidth().Gap(2).Children(func() {
			ui.Row(c).Height(24).Padding(0, 8).AlignItems(ui.Center).Children(func() {
				ui.Textf(c, "%s (%d)", a.tr("已打开标签", "Open Tabs"), len(a.openOrder)+len(a.diffTabs)).
					FontSize(10.5).Bold().TextColor(p.TextDim).Grow(1)
			})

			ui.Scroll(c).FillWidth().MaxHeight(280).Children(func() {
				ui.Column(c).FillWidth().Gap(1).Children(func() {
					// File tabs
					for _, abs := range a.openOrder {
						t, ok := a.tabs[abs]
						if !ok || t == nil || t.doc == nil {
							continue
						}
						targetAbs := abs
						base := tabDisplayTitle(t.doc, targetAbs)
						dir := filepath.ToSlash(filepath.Dir(filepath.ToSlash(t.doc.RelPath)))
						if deps.IsZipURI(targetAbs) {
							if archivePath, innerPath, ok := deps.ParseZipURI(targetAbs); ok {
								innerDir := path.Dir(innerPath)
								if innerDir == "." || innerDir == "" {
									dir = filepath.Base(archivePath)
								} else {
									dir = filepath.Base(archivePath) + "!/" + innerDir
								}
							}
						}
						if dir == "." {
							dir = ""
						}
						active := a.activeDiffKey == "" && targetAbs == a.activeAbs

						row := ui.Row(c.Key("tpop:"+targetAbs)).Height(28).FillWidth().Padding(0, 8).Gap(6).
							AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
						if active {
							row.Background(p.CurrentFile)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						var closed bool
						row.Children(func() {
							theme.DrawFileIcon(c, base, p)
							lbl := ui.Text(c, base).FontSize(11.5).TextColor(p.Text).SingleLine()
							if active {
								lbl.Bold()
							}
							if t.doc.ExternalReadOnly {
								ui.Text(c, "🔒").FontSize(10).TextColor(p.TextDim).Shrink(0)
							}
							if dir != "" {
								ui.Text(c, dir).FontSize(10).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
							} else {
								ui.Box(c).Grow(1)
							}
							if t.doc.Buffer.Modified() {
								ui.Box(c).Width(5).Height(5).Radius(3).Background(p.Accent)
							}
							cBtn := ui.Row(c.Key("tpop-x:" + targetAbs)).Width(16).Height(16).Center().Radius(4)
							if cBtn.Hovered() {
								cBtn.Background(p.Hover)
							}
							cBtn.Children(func() {
								theme.DrawIcon(c, theme.IconClose, 9, p.TextDim)
							})
							if cBtn.Clicked() {
								closed = true
							}
						})
						if closed {
							a.requestCloseTab(targetAbs)
							return
						}
						if row.Clicked() {
							a.activeDiffKey = ""
							a.page = 0
							a.activeAbs = targetAbs
							a.recordTabVisit(targetAbs)
							if a.cfg.AutoFollowTree {
								a.revealFileInTree(t.doc.RelPath)
							}
							a.tabListMenuOpen = false
						}
					}

					// Diff tabs
					if len(a.diffTabs) > 0 {
						if len(a.openOrder) > 0 {
							ui.Box(c).FillWidth().Height(1).Margin(3, 6).Background(p.Border)
						}
						for _, dt := range a.diffTabs {
							dtCur := dt
							active := a.activeDiffKey == dtCur.Key
							row := ui.Row(c.Key("tpop-d:"+dtCur.Key)).Height(28).FillWidth().Padding(0, 8).Gap(6).
								AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
							if active {
								row.Background(p.CurrentFile)
							} else if row.Hovered() {
								row.Background(p.Hover)
							}
							var closed bool
							row.Children(func() {
								theme.DrawIcon(c, theme.IconDiff, 11.5, p.Accent)
								lbl := ui.Text(c, dtCur.Title).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								if active {
									lbl.Bold()
								}
								cBtn := ui.Row(c.Key("tpop-dx:" + dtCur.Key)).Width(16).Height(16).Center().Radius(4)
								if cBtn.Hovered() {
									cBtn.Background(p.Hover)
								}
								cBtn.Children(func() {
									theme.DrawIcon(c, theme.IconClose, 9, p.TextDim)
								})
								if cBtn.Clicked() {
									closed = true
								}
							})
							if closed {
								a.closeDiffTab(dtCur.Key)
								return
							}
							if row.Clicked() {
								a.activeDiffKey = dtCur.Key
								a.page = 1
								a.tabListMenuOpen = false
							}
						}
					}
				})
			})

			ui.Box(c).FillWidth().Height(1).Margin(2, 4).Background(p.Border)

			actionRow := func(key, label, hint string, disabled bool) bool {
				r := ui.Row(c.Key(key)).Height(26).FillWidth().Padding(0, 8).Gap(6).
					AlignItems(ui.Center).Radius(theme.RadiusRow)
				if !disabled {
					r.Cursor(ui.CursorPointer)
					if r.Hovered() {
						r.Background(p.Hover)
					}
				}
				fg := p.Text
				if disabled {
					fg = p.TextDim
				}
				r.Children(func() {
					ui.Text(c, label).FontSize(11.5).TextColor(fg).Grow(1)
					if hint != "" {
						ui.Text(c, hint).FontSize(10.5).TextColor(p.TextDim)
					}
				})
				return !disabled && r.Clicked()
			}

			splitLbl := a.tr("左右分屏编辑器", "Split Editor Right")
			if a.splitOpen {
				splitLbl = a.tr("关闭右侧分屏", "Close Split Editor")
			}
			if actionRow("tpop-split", splitLbl, keymap.DisplayStroke("⌘\\"), len(a.openOrder) == 0 && !a.splitOpen) {
				a.tabListMenuOpen = false
				a.toggleSplitPane()
			}
			if actionRow("tpop-close-unmod", a.tr("关闭未修改的标签", "Close Unmodified Tabs"), "", len(a.openOrder) == 0) {
				a.tabListMenuOpen = false
				a.closeUnmodifiedTabs()
			}
			if actionRow("tpop-close-all", a.tr("关闭全部标签", "Close All Tabs"), "", len(a.openOrder) == 0 && len(a.diffTabs) == 0) {
				a.tabListMenuOpen = false
				a.closeAllTabs()
			}
		})
	})
}

func (a *App) reorderTab(srcAbs, dstAbs string) {
	srcIdx := slices.Index(a.openOrder, srcAbs)
	dstIdx := slices.Index(a.openOrder, dstAbs)
	if srcIdx < 0 || dstIdx < 0 || srcIdx == dstIdx {
		return
	}
	a.openOrder = slices.Delete(a.openOrder, srcIdx, srcIdx+1)
	a.openOrder = slices.Insert(a.openOrder, dstIdx, srcAbs)
}

func (a *App) moveTab(absPath string, delta int) {
	idx := -1
	for i, p := range a.openOrder {
		if p == absPath {
			idx = i
			break
		}
	}
	target := idx + delta
	if idx < 0 || target < 0 || target >= len(a.openOrder) {
		return
	}
	a.openOrder[idx], a.openOrder[target] = a.openOrder[target], a.openOrder[idx]
}

// closeTabBatch cleanly closes every unmodified tab in targets (releasing Buffer/LSP
// resources via closeTab) while preserving dirty tabs so unsaved edits are never silently lost.
func (a *App) closeTabBatch(targets []string, closeDiffs bool, preferredActive string) {
	if closeDiffs {
		a.diffTabs = nil
		a.activeDiffKey = ""
	}
	var skippedDirty []string
	for _, abs := range targets {
		t, ok := a.tabs[abs]
		if !ok {
			continue
		}
		if t.doc != nil && t.doc.Buffer != nil && t.doc.Buffer.Modified() {
			skippedDirty = append(skippedDirty, abs)
			continue
		}
		a.closeTab(abs)
	}
	if preferredActive != "" && containsString(a.openOrder, preferredActive) {
		a.activeAbs = preferredActive
		a.activeDiffKey = ""
		a.page = 0
	} else if !containsString(a.openOrder, a.activeAbs) {
		if len(a.openOrder) > 0 {
			a.activeAbs = a.openOrder[len(a.openOrder)-1]
		} else {
			a.activeAbs = ""
		}
	}
	if len(skippedDirty) > 0 {
		a.statusMsg = fmt.Sprintf(
			a.tr("已保留 %d 个未保存修改的标签页", "Kept %d tab(s) with unsaved changes"),
			len(skippedDirty),
		)
		a.requestCloseTab(skippedDirty[0])
	}
	a.syncLSPHotTabs()
}

func (a *App) closeOtherTabs(keepAbs string) {
	if _, ok := a.tabs[keepAbs]; !ok {
		return
	}
	var targets []string
	for _, abs := range a.openOrder {
		if abs != keepAbs {
			targets = append(targets, abs)
		}
	}
	a.closeTabBatch(targets, false, keepAbs)
}

func (a *App) closeTabsToRight(anchorAbs string) {
	for i, p := range a.openOrder {
		if p == anchorAbs {
			targets := append([]string(nil), a.openOrder[i+1:]...)
			preferred := ""
			if !containsString(a.openOrder[:i+1], a.activeAbs) {
				preferred = anchorAbs
			}
			a.closeTabBatch(targets, false, preferred)
			return
		}
	}
}

func (a *App) closeTabsToLeft(anchorAbs string) {
	for i, p := range a.openOrder {
		if p == anchorAbs {
			targets := append([]string(nil), a.openOrder[:i]...)
			preferred := ""
			if !containsString(a.openOrder[i:], a.activeAbs) {
				preferred = anchorAbs
			}
			a.closeTabBatch(targets, false, preferred)
			return
		}
	}
}

func (a *App) closeAllTabs() {
	targets := append([]string(nil), a.openOrder...)
	a.closeTabBatch(targets, true, "")
}

func (a *App) closeUnmodifiedTabs() {
	var targets []string
	for _, p := range a.openOrder {
		if t, ok := a.tabs[p]; ok && (t.doc == nil || t.doc.Buffer == nil || !t.doc.Buffer.Modified()) {
			targets = append(targets, p)
		}
	}
	a.closeTabBatch(targets, false, "")
}

// requestCloseTab closes absPath immediately if unmodified, or prompts with a
// Winc-style unsaved changes confirmation modal when the buffer is dirty.
func (a *App) requestCloseTab(absPath string) {
	t, ok := a.tabs[absPath]
	if ok && t.doc != nil && t.doc.Buffer.Modified() {
		a.dirtyCloseAbs = absPath
		a.dirtyCloseOpen = true
		return
	}
	a.closeTab(absPath)
}

func (a *App) dirtyCloseModal(c *ui.Context, p theme.Palette) {
	if !a.dirtyCloseOpen {
		return
	}
	t := a.tabs[a.dirtyCloseAbs]
	name := filepath.Base(a.dirtyCloseAbs)
	if t != nil && t.doc != nil {
		name = t.doc.RelPath
	}
	wincFloatingCard(c, p, &a.dirtyCloseOpen, 420, func() {
		ui.Column(c).FillWidth().Padding(14, 16).Gap(10).Children(func() {
			ui.Text(c, a.tr("保存对文件的修改？", "Save changes?")).FontSize(13.5).Bold().TextColor(p.Text)
			ui.Textf(c, a.tr("%s 有尚未保存的改动，关闭前要保存吗？", "%s has unsaved changes. Save before closing?"), name).FontSize(12).TextColor(p.TextMuted)
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				if wincDangerBtn(c, p, "dirty-discard", a.tr("放弃修改", "Discard")) {
					abs := a.dirtyCloseAbs
					a.dirtyCloseOpen = false
					a.dirtyCloseAbs = ""
					if t != nil && t.doc != nil {
						t.doc.Buffer.EditRemote(editor.Edit{Start: 0, End: t.doc.Buffer.Len(), Text: t.doc.Original.String()})
						t.doc.Buffer.MarkSaved()
					}
					a.closeTab(abs)
				}
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "dirty-cancel", a.tr("取消", "Cancel"), false) {
					a.dirtyCloseOpen = false
					a.dirtyCloseAbs = ""
				}
				if wincPillBtn(c, p, "dirty-save", a.tr("保存并关闭", "Save & Close"), true) {
					abs := a.dirtyCloseAbs
					a.dirtyCloseOpen = false
					a.dirtyCloseAbs = ""
					if err := a.eng.SaveFile(context.Background(), abs); err == nil {
						a.markManifestDirtyIfApplicable(abs)
						a.refreshFiles()
					}
					a.closeTab(abs)
				}
			})
		})
	})
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

// tabSwitcherModal renders Winc's centered ⌃Tab recent tab switcher card.
func (a *App) tabSwitcherModal(c *ui.Context, p theme.Palette) {
	if !a.tabSwitcherOpen || len(a.openOrder) == 0 {
		return
	}
	order := a.recentTabOrder()
	if a.tabSwitchIdx >= len(order) {
		a.tabSwitchIdx = 0
	}

	wincFloatingCard(c, p, &a.tabSwitcherOpen, 440, func() {
		ui.Column(c).FillWidth().Padding(8).Gap(3).Children(func() {
			ui.Row(c).Padding(2, 8, 6, 8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.withShortcutHint(a.tr("最近访问标签", "Recent Tabs"), keymap.ActionTabSwitcher)).FontSize(11).Bold().TextColor(p.TextDim).Grow(1)
				ui.Text(c, a.tr("Enter 切换 · Esc 关闭", "Enter to switch · Esc to close")).FontSize(10.5).TextColor(p.TextDim)
			})

			if c.Shortcut(0, ui.KeyDown) && len(order) > 0 {
				a.tabSwitchIdx = (a.tabSwitchIdx + 1) % len(order)
			}
			if c.Shortcut(0, ui.KeyUp) && len(order) > 0 {
				a.tabSwitchIdx = (a.tabSwitchIdx - 1 + len(order)) % len(order)
			}
			if c.Shortcut(0, ui.KeyEnter) && a.tabSwitchIdx < len(order) {
				a.activeDiffKey = ""
				a.page = 0
				a.activeAbs = order[a.tabSwitchIdx]
				a.recordTabVisit(a.activeAbs)
				if t, ok := a.tabs[a.activeAbs]; ok && a.cfg.AutoFollowTree {
					a.revealFileInTree(t.doc.RelPath)
				}
				a.tabSwitcherOpen = false
				return
			}

			for i, abs := range order {
				t, ok := a.tabs[abs]
				if !ok {
					continue
				}
				base := tabDisplayTitle(t.doc, abs)
				dir := filepath.ToSlash(filepath.Dir(t.doc.RelPath))
				if deps.IsZipURI(abs) {
					if archivePath, innerPath, ok := deps.ParseZipURI(abs); ok {
						innerDir := path.Dir(innerPath)
						if innerDir == "." || innerDir == "" {
							dir = filepath.Base(archivePath)
						} else {
							dir = filepath.Base(archivePath) + "!/" + innerDir
						}
					}
				}
				row := ui.Row(c.Key("tsw:"+abs)).Height(30).Padding(0, 10).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow)
				if i == a.tabSwitchIdx {
					row.Background(p.AccentFill)
				} else if row.Hovered() {
					row.Background(p.Hover)
				}
				row.Children(func() {
					fg := p.Text
					sub := p.TextMuted
					if i == a.tabSwitchIdx {
						fg = p.OnAccent
						sub = p.OnAccent.Alpha(0.8)
					}
					theme.DrawFileIcon(c, base, p)
					ui.Text(c, base).FontSize(12).Bold().TextColor(fg)
					if t.doc.ExternalReadOnly {
						ui.Text(c, "🔒").FontSize(10).TextColor(sub).Shrink(0)
					}
					ui.Text(c, dir).FontSize(11).TextColor(sub).Grow(1)
				})
				if row.Clicked() {
					a.activeDiffKey = ""
					a.page = 0
					a.activeAbs = abs
					a.suppressAutoFocusAbs = ""
					a.syncGitRootForAbsPath(abs)
					a.recordTabVisit(abs)
					if a.cfg.AutoFollowTree {
						a.revealFileInTree(t.doc.RelPath)
					}
					a.tabSwitcherOpen = false
				}
			}
		})
	})
}

func (a *App) recordTabVisit(abs string) {
	out := make([]string, 0, len(a.tabMRU)+1)
	out = append(out, abs)
	for _, x := range a.tabMRU {
		if x != abs {
			out = append(out, x)
		}
	}
	a.tabMRU = out

	rec := make([]string, 0, len(a.recentFiles)+1)
	rec = append(rec, abs)
	for _, x := range a.recentFiles {
		if x != abs && len(rec) < 30 {
			rec = append(rec, x)
		}
	}
	a.recentFiles = rec
	a.syncLSPHotTabs()
}

func (a *App) recentTabOrder() []string {
	seen := make(map[string]bool, len(a.openOrder))
	out := make([]string, 0, len(a.openOrder))
	for _, abs := range a.tabMRU {
		if _, ok := a.tabs[abs]; ok && !seen[abs] {
			seen[abs] = true
			out = append(out, abs)
		}
	}
	for _, abs := range a.openOrder {
		if !seen[abs] {
			seen[abs] = true
			out = append(out, abs)
		}
	}
	return out
}

func fileIconColor(name string, p theme.Palette) ui.Color {
	if len(name) > 8 && name[len(name)-8:] == "_test.go" {
		return p.GitAdd
	}
	switch filepath.Ext(name) {
	case ".go":
		return p.SynFunc
	case ".mod", ".sum":
		return p.Warning
	case ".json", ".yaml", ".yml", ".toml":
		return p.AIViolet
	default:
		return p.TextMuted
	}
}
