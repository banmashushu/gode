package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/ai"
	"gode/internal/git"
	"gode/internal/keymap"
	"gode/internal/lsp"
	"gode/internal/plugins"
	"gode/internal/pr"
	"gode/internal/theme"
)

func displayLanguageName(langID, relPath string) string {
	switch strings.ToLower(strings.TrimSpace(langID)) {
	case "go":
		return "Go"
	case "java":
		return "Java"
	case "typescript":
		return "TypeScript"
	case "typescriptreact":
		return "TSX"
	case "javascript":
		return "JavaScript"
	case "javascriptreact":
		return "JSX"
	case "python":
		return "Python"
	case "rust":
		return "Rust"
	case "kotlin":
		return "Kotlin"
	case "scala":
		return "Scala"
	case "cpp", "c++":
		return "C++"
	case "c":
		return "C"
	case "swift":
		return "Swift"
	case "zig":
		return "Zig"
	case "json", "jsonc":
		return "JSON"
	case "yaml", "yml":
		return "YAML"
	case "toml":
		return "TOML"
	case "markdown", "md":
		return "Markdown"
	case "sql":
		return "SQL"
	case "proto", "protobuf":
		return "Protobuf"
	case "html":
		return "HTML"
	case "css":
		return "CSS"
	case "scss":
		return "SCSS"
	case "shellscript", "sh", "bash", "zsh":
		return "Shell"
	case "xml":
		return "XML"
	case "dockerfile":
		return "Dockerfile"
	}
	ext := strings.ToLower(filepath.Ext(relPath))
	switch ext {
	case ".go":
		return "Go"
	case ".java":
		return "Java"
	case ".ts":
		return "TypeScript"
	case ".tsx":
		return "TSX"
	case ".js":
		return "JavaScript"
	case ".jsx":
		return "JSX"
	case ".py":
		return "Python"
	case ".rs":
		return "Rust"
	case ".md":
		return "Markdown"
	case ".json", ".jsonc":
		return "JSON"
	case ".yaml", ".yml":
		return "YAML"
	case ".toml":
		return "TOML"
	case ".sql":
		return "SQL"
	case ".sh", ".zsh", ".bash":
		return "Shell"
	default:
		if langID != "" && langID != "plaintext" {
			return strings.ToUpper(langID[:1]) + langID[1:]
		}
		return "Plain Text"
	}
}

type lspIndicator struct {
	label, tip string
	dot        ui.Color
	busy       bool
}

func lspStatusIndicator(p theme.Palette, name, status, progress string) lspIndicator {
	// gopls keeps this $/progress item open until the workspace recovers,
	// even while the server is ready. Match the title only, not file names.
	title, _, _ := strings.Cut(progress, ":")
	var loadError string
	switch {
	case strings.EqualFold(strings.TrimSpace(title), "Error loading workspace"):
		loadError = progress
	case status == "error: workspace load failed": // window/showMessage fallback
		loadError = status
	}
	if loadError != "" {
		return lspIndicator{
			label: name + tr(" · 加载失败", " · Load failed"),
			tip:   name + " · " + loadError,
			dot:   p.Error,
		}
	}

	ind := lspIndicator{label: name, tip: name + " · " + status, dot: p.TextDim}
	switch {
	case strings.HasPrefix(status, "error"), strings.HasPrefix(status, "unavailable"),
		strings.HasPrefix(status, "failed"), strings.HasPrefix(status, "not installed"), status == "disconnected":
		ind.dot = p.Error
	case progress != "":
		ind.busy = true
		ind.tip += " (" + progress + ")"
	case strings.HasPrefix(status, "start"), strings.HasPrefix(status, "index"):
		ind.busy = true
	case strings.HasPrefix(status, "ready"), status == "connected":
		ind.dot = p.Success
	}
	return ind
}

// statusBarView renders a roomy 36px recessed bottom status bar on FrameBg:
//   - Left: full readable clickable file breadcrumbs (13px, never crushed)
//   - Right: crisp single-line items with generous spacing and razor-sharp 15-16px vector icons:
//     optional Update / Diagnostics (only when >0) / Active Debug / Cursor (with
//     EOL & Tab Size right-click menu) / LSP dot / Worktree / Git Branch / 28x28 Quick Icons.
func (a *App) statusBarView(c *ui.Context, p theme.Palette, tab *editorTab) {
	targetRepo := a.gitRepo
	errs, warns := a.eng.DiagnosticCounts()
	bps, _ := a.eng.ListBreakpoints(context.Background())
	dbg, _ := a.eng.DebugState(context.Background())

	ui.Row(c).Height(theme.StatusBarHeight).Padding(0, 14).Gap(10).AlignItems(ui.Center).Background(p.FrameBg).Children(func() {
		// Left: Crisp, roomy clickable file breadcrumb (root › dir › file.go)
		wsRoots := a.eng.WorkspaceRoots()
		multiRoot := len(wsRoots) > 1
		rootName := filepath.Base(a.eng.RootDir())
		if multiRoot {
			rootName = fmt.Sprintf(a.tr("工作区 · %d 个项目", "Workspace · %d projects"), len(wsRoots))
			if a.editingSplit && a.splitOpen && a.tabs[a.splitAbs] != nil {
				tab = a.tabs[a.splitAbs]
			}
		}
		if tab != nil && tab.doc.RelPath != "" {
			rawSegs := strings.Split(filepath.ToSlash(tab.doc.RelPath), "/")
			type crumbItem struct {
				label  string
				target string // "" for root, "__ellipsis__" for folded middle
				isFile bool
			}
			crumbs := make([]crumbItem, 0, len(rawSegs)+1)
			if !multiRoot {
				crumbs = append(crumbs, crumbItem{label: rootName, target: ""})
			}
			accum := ""
			allItems := make([]crumbItem, 0, len(rawSegs))
			for i, seg := range rawSegs {
				if accum == "" {
					accum = seg
				} else {
					accum += "/" + seg
				}
				allItems = append(allItems, crumbItem{
					label:  seg,
					target: accum,
					isFile: i == len(rawSegs)-1,
				})
			}
			if len(allItems) > 4 {
				crumbs = append(crumbs, allItems[0], crumbItem{label: "…", target: "__ellipsis__"}, allItems[len(allItems)-2], allItems[len(allItems)-1])
			} else {
				crumbs = append(crumbs, allItems...)
			}

			ui.Row(c).Gap(4).AlignItems(ui.Center).Grow(1).MinWidth(0).Clip().Children(func() {
				for i, item := range crumbs {
					it := item
					if i > 0 {
						ui.Text(c, "›").FontSize(12.5).TextColor(p.TextDim).Shrink(0)
					}
					if it.target == "__ellipsis__" {
						ui.Text(c, "…").FontSize(13).TextColor(p.TextDim).Padding(0, 2).Shrink(0).Tooltip(filepath.ToSlash(tab.doc.RelPath))
						continue
					}
					key := "crumb:root"
					if it.target != "" {
						key = "crumb:" + it.target
					}
					crumb := ui.Row(c.Key(key)).Height(26).Padding(0, 5).AlignItems(ui.Center).Radius(5).
						Shrink(0).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
					if crumb.Hovered() {
						crumb.Background(p.Hover)
					}
					crumb.Children(func() {
						col := p.TextMuted
						if it.isFile {
							col = p.Text
						}
						txt := ui.Text(c, it.label).FontSize(13).TextColor(col).SingleLine()
						if it.isFile {
							txt.Bold()
						}
					})
					if crumb.Clicked() {
						if it.target == "" {
							a.openProjectPicker()
						} else if it.isFile {
							a.focusSidebar(sidebarFiles)
							a.revealFileInTree(tab.doc.RelPath)
						} else {
							a.focusSidebar(sidebarFiles)
							a.expandAncestors(it.target + "/_")
							a.expandedDirs[it.target] = true
							a.treeSelectedDir = it.target
						}
					}
				}
			})
		} else if rootName != "" {
			ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Children(func() {
				rootBtn := ui.Row(c.Key("crumb:root-only")).Height(26).Padding(0, 6).AlignItems(ui.Center).Radius(5).
					Shrink(0).Cursor(ui.CursorPointer).Tooltip(a.eng.RootDir())
				if rootBtn.Hovered() {
					rootBtn.Background(p.Hover)
				}
				rootBtn.Children(func() {
					ui.Text(c, rootName).FontSize(13).TextColor(p.TextMuted).SingleLine()
				})
				if rootBtn.Clicked() {
					a.openProjectPicker()
				}
			})
		} else {
			ui.Box(c).Grow(1)
		}

		// Right-side single-line cluster (Shrink(0) on every item guarantees zero wrapping!)
		ui.Row(c.Key("sb-right")).Gap(8).AlignItems(ui.Center).Shrink(0).Children(func() {
			// Live Navigation Progress / Transient AST Status Pill
			if a.navPendingVisible && a.navCancel != nil {
				navLbl := a.livePendingNavLabel()
				navBtn := ui.Row(c.Key("sb-nav-op")).Height(24).Padding(0, 8).Gap(6).AlignItems(ui.Center).
					Radius(5).Shrink(0).Background(p.Accent.Alpha(0.14)).
					BorderWidth(1).BorderColor(p.Accent.Alpha(0.32)).Cursor(ui.CursorPointer).
					Tooltip(navLbl + " · " + a.tr("点击取消 (Esc)", "Click to cancel (Esc)"))
				if navBtn.Hovered() {
					navBtn.Background(p.Accent.Alpha(0.24))
				}
				navBtn.Children(func() {
					wincSpinner(c, 11.5, p.Accent)
					ui.Text(c, navLbl).FontSize(11.5).Bold().TextColor(p.Accent).MaxWidth(240).SingleLine().Ellipsis("…")
				})
				if navBtn.Clicked() {
					a.cancelPendingNav()
				}
			} else if a.transientStatusMsg != "" {
				msg := a.transientStatusMsg
				ui.Row(c.Key("sb-nav-status")).Height(24).Padding(0, 8).Gap(5).AlignItems(ui.Center).
					Radius(5).Shrink(0).Background(p.Hover).
					BorderWidth(1).BorderColor(p.Border).Tooltip(msg).Children(func() {
					ui.Text(c, msg).FontSize(11.5).TextColor(p.TextMuted).MaxWidth(240).SingleLine().Ellipsis("…")
				})
			}

			// Live Git Background Operation Progress Pill (spinner + task name)
			if ops := a.activeGitOps(); len(ops) > 0 {
				latest := ops[len(ops)-1]
				lbl := latest.label + "..."
				if len(ops) > 1 {
					lbl = fmt.Sprintf("%s... (+%d)", latest.label, len(ops)-1)
				}
				ui.Row(c.Key("sb-git-op")).Height(24).Padding(0, 8).Gap(6).AlignItems(ui.Center).
					Radius(5).Shrink(0).Background(p.Accent.Alpha(0.14)).
					BorderWidth(1).BorderColor(p.Accent.Alpha(0.32)).Tooltip(lbl).Children(func() {
					wincSpinner(c, 11.5, p.Accent)
					ui.Text(c, lbl).FontSize(11.5).Bold().TextColor(p.Accent).MaxWidth(180).SingleLine().Ellipsis("…")
				})
			}

			// Available Update Pill (only when a newer GitHub Release exists)
			if a.updateNeedsRelaunch || a.updateResult.HasUpdate {
				updBtn := ui.Row(c.Key("sb-update")).Height(26).Padding(0, 8).Gap(4).AlignItems(ui.Center).Radius(5).
					Shrink(0).Background(p.AccentFill.Alpha(0.18)).Cursor(ui.CursorPointer).
					Tooltip(a.tr("发现新版本，点击查看更新详情", "Update available — click for details"))
				if updBtn.Hovered() {
					updBtn.Background(p.AccentFill.Alpha(0.28))
				}
				updBtn.Children(func() {
					lbl := "↑ " + a.updateResult.Latest
					if a.updateRelaunching {
						lbl = "↻ 重启中..."
					} else if a.updateNeedsRelaunch {
						lbl = "↻ 重启更新"
					}
					ui.Text(c, lbl).FontSize(12.5).Bold().TextColor(p.Accent).SingleLine()
				})
				if updBtn.Clicked() && !a.updateRelaunching {
					if a.updateNeedsRelaunch {
						a.relaunchAfterUpdate()
					} else {
						a.openSettings("about")
					}
				}
			}

			// Diagnostics badge (only shown when errors or warnings > 0, crisp vector icons!)
			if errs > 0 || warns > 0 {
				probBtn := ui.Row(c.Key("sb-prob")).Height(26).Padding(0, 7).Gap(8).AlignItems(ui.Center).
					Shrink(0).Radius(5).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
					Tooltip(a.withShortcutHint(a.tr("查看编译错误与警告", "View Diagnostics"), keymap.ActionToggleProblems))
				if probBtn.Hovered() {
					probBtn.Background(p.Hover)
				}
				probBtn.Children(func() {
					if errs > 0 {
						ui.Row(c).Gap(4).AlignItems(ui.Center).Shrink(0).Children(func() {
							theme.DrawIcon(c, theme.IconErrorCircle, 14, p.Error)
							ui.Textf(c, "%d", errs).FontSize(12.5).TextColor(p.Error).FontFeatures("tnum").SingleLine()
						})
					}
					if warns > 0 {
						ui.Row(c).Gap(4).AlignItems(ui.Center).Shrink(0).Children(func() {
							theme.DrawIcon(c, theme.IconAlert, 14, p.Warning)
							ui.Textf(c, "%d", warns).FontSize(12.5).TextColor(p.Warning).FontFeatures("tnum").SingleLine()
						})
					}
				})
				if probBtn.Clicked() {
					a.showBottom = true
					a.bottomTab = bottomProblems
				}
			}

			// IDE / LSP Error Log badge (always surfaces errors so nothing disappears with a toast!)
			if totalLogErrs, unreadLogErrs := a.eng.ErrorLogCount(); totalLogErrs > 0 {
				hasUnread := unreadLogErrs > 0
				logCol := p.Warning
				if hasUnread {
					logCol = p.Error
				}
				logTip := a.tr("点击打开错误与 LSP 日志面板", "Click to open Error & LSP Logs panel")
				logBtn := ui.Row(c.Key("sb-logs")).Height(26).Padding(0, 7).Gap(5).AlignItems(ui.Center).
					Shrink(0).Radius(5).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
					Tooltip(logTip)
				if hasUnread {
					logBtn.Background(p.Error.Alpha(0.14))
				}
				if logBtn.Hovered() {
					logBtn.Background(p.Hover)
				}
				logBtn.Children(func() {
					ic := theme.IconAlert
					if hasUnread {
						ic = theme.IconErrorCircle
					}
					theme.DrawIcon(c, ic, 13.5, logCol)
					n := totalLogErrs
					if hasUnread {
						n = unreadLogErrs
					}
					ui.Textf(c, "%s · %d", a.tr("日志", "Logs"), n).FontSize(12).Bold().TextColor(logCol).FontFeatures("tnum").SingleLine()
				})
				if logBtn.Clicked() {
					a.openLogsPanel("errors")
				}
			}

			// Compact Delve Debug chip (only when debugging, errored, or breakpoints exist)
			if a.cfg.ModuleEnabled("debug") && (len(bps) > 0 || (dbg != nil && (dbg.State == "starting" || dbg.State == "paused" || dbg.State == "running" || dbg.State == "error"))) {
				bpBtn := ui.Row(c.Key("sb-dbg")).Height(26).Padding(0, 7).Gap(5).AlignItems(ui.Center).
					Shrink(0).Radius(5).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
					Tooltip(a.withShortcutHint(a.tr("打开 Delve 调试器面板", "Open Delve Debugger Panel"), keymap.ActionToggleDebugWindow))
				if bpBtn.Hovered() {
					bpBtn.Background(p.Hover)
				}
				bpBtn.Children(func() {
					dotCol := p.TextDim
					txtCol := p.TextMuted
					label := fmt.Sprintf("dlv · %d", len(bps))
					if dbg != nil {
						switch dbg.State {
						case "starting":
							dotCol = p.Accent
							txtCol = p.Accent
							label = "dlv: starting..."
						case "paused":
							dotCol = p.Warning
							txtCol = p.Text
							label = "dlv: paused"
						case "running":
							dotCol = p.Success
							txtCol = p.Text
							label = "dlv: running"
						case "error":
							dotCol = p.Error
							txtCol = p.Error
							label = "dlv: error"
						}
					}
					ui.Box(c).Width(7).Height(7).Radius(3.5).Shrink(0).Background(dotCol)
					ui.Text(c, label).FontSize(12.5).TextColor(txtCol).SingleLine()
				})
				if bpBtn.Clicked() {
					a.showBottom = true
					a.bottomTab = bottomDebug
				}
				bpBtn.ContextMenu(func(m *ui.Menu) {
					if m.Item(a.tr("查看全部断点", "View All Breakpoints")).Trailing(a.shortcutHint(keymap.ActionViewBreakpoints)).Chosen() {
						a.openBreakpointsModal()
					}
					if m.Item(a.tr("打开调试面板", "Open Debug Panel")).Trailing(a.shortcutHint(keymap.ActionToggleDebugWindow)).Chosen() {
						a.showBottom = true
						a.bottomTab = bottomDebug
					}
					if len(bps) > 0 {
						m.Separator()
						if m.Item(a.tr("清空全部断点", "Remove All Breakpoints")).Danger().Chosen() {
							a.eng.ClearBreakpoints()
							a.notifyToast(a.tr("已清空全部断点", "Cleared All Breakpoints"), "", "info")
						}
					}
				})
			}

			// Compact Cursor `Ln:Col` chip (click -> Go to Line ⌘L; right-click -> EOL / Tab Size / Language)
			activeSurface, pane := a.visibleFileEditor(c, tab)
			if activeSurface != nil {
				activeSurface.surface.views[pane].controls.gridStatus(c, p)
			} else if tab != nil && tab.surface == nil {
				pos := tab.editor.CursorPos()
				eolLabel := "LF"
				if tab.doc.Buffer.LineEnding() == "\r\n" {
					eolLabel = "CRLF"
				}
				tabSz := a.cfg.TabSize
				if tabSz <= 0 {
					tabSz = 4
				}
				langLbl := displayLanguageName(tab.doc.LanguageID, tab.doc.RelPath)
				tip := fmt.Sprintf(a.tr("第 %d 行, 第 %d 列 · %s · UTF-8 · %s (点击跳转行，右键改换行/缩进)", "Ln %d, Col %d · %s · UTF-8 · %s (click: Go to Line, right-click: EOL/Indent)"),
					pos.Line+1, pos.Col+1, eolLabel, langLbl)

				lnBtn := ui.Row(c.Key("sb-goto-line")).Height(26).Padding(0, 7).AlignItems(ui.Center).
					Shrink(0).Radius(5).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
					Tooltip(tip)
				if a.gotoLineOpen {
					lnBtn.Background(p.CurrentFile)
				} else if lnBtn.Hovered() {
					lnBtn.Background(p.Hover)
				}
				lnBtn.Children(func() {
					ui.Textf(c, "%d:%d", pos.Line+1, pos.Col+1).FontSize(12.5).TextColor(p.TextMuted).FontFeatures("tnum").SingleLine()
				})
				lnBtn.ContextMenu(func(m *ui.Menu) {
					if m.Item(a.tr("跳转到指定行...", "Go to Line...")).Trailing(a.shortcutHint(keymap.ActionGotoLine)).Chosen() {
						a.gotoLineOpen = true
						a.gotoLineInput = fmt.Sprintf("%d", pos.Line+1)
					}
					m.Separator()
					if m.Item(fmt.Sprintf(a.tr("换行符: %s（点击切换）", "Line Ending: %s (Toggle)"), eolLabel)).Chosen() {
						if a.warnExternalReadOnly(tab.doc) {
							return
						}
						nextEnding, nextLbl := "\r\n", "CRLF"
						if eolLabel == "CRLF" {
							nextEnding, nextLbl = "\n", "LF"
						}
						tab.doc.Buffer.SetLineEnding(nextEnding)
						a.notifyToast(a.tr("换行符已切换", "Line Ending Updated"), fmt.Sprintf("%s → %s", filepath.Base(tab.doc.RelPath), nextLbl), "info")
					}
					if m.Item(a.tr("使用空格缩进", "Indent Using Spaces")).Checked(a.cfg.InsertSpaces).Chosen() {
						a.cfg.InsertSpaces = !a.cfg.InsertSpaces
						a.persistSettings()
					}
					for _, sz := range []int{2, 4, 8} {
						v := sz
						if m.Item(fmt.Sprintf(a.tr("缩进宽度: %d", "Tab Size: %d"), v)).Checked(tabSz == v).Chosen() {
							a.cfg.TabSize = v
							a.persistSettings()
						}
					}
					m.Separator()
					if m.Item(fmt.Sprintf(a.tr("语言模式: %s · 管理 LSP...", "Language: %s · Manage LSP..."), langLbl)).Chosen() {
						a.openSettings("lsp")
					}
				})
				if lnBtn.Clicked() {
					a.gotoLineOpen = true
					a.gotoLineInput = fmt.Sprintf("%d", pos.Line+1)
				}
			}

			// Compact LSP indicator (short name + status dot/spinner; full detail on hover tooltip!)
			if activeSurface == nil && a.cfg.ModuleEnabled("lsp") {
				lspName := ""
				lspStat := ""
				lspProgress := ""
				lspLangKey := ""
				if tab != nil && tab.doc != nil {
					lspName, lspStat = a.eng.LSPStatusForDoc(tab.doc)
					lspProgress = a.eng.LSPProgressForDoc(tab.doc)
					lspLangKey = a.eng.LSPKeyForLanguage(tab.doc.LanguageID)
				} else {
					lspName, lspStat = a.eng.LSPStatusForLanguage("go")
					lspProgress = a.eng.LSPProgressForLanguage("go")
					lspLangKey = "go"
				}
				instRun, instMsg, _, _ := a.lspInstallSnapshot(lspLangKey)
				_, canInstall := lsp.PresetInstallSpec(lspLangKey)
				isMissing := strings.Contains(lspStat, "not installed")
				deferredBg := a.isDeferringLSPUntilFocus()
				if (lspName != "" && lspStat != "" && (lspStat != "idle" || deferredBg)) || instRun {
					isGopls := strings.Contains(strings.ToLower(lspName), "gopls")
					isHibernated := lspStat == "hibernated" || (isGopls && deferredBg && lspStat == "idle")
					if isGopls && !isMissing && !instRun && !isHibernated {
						a.refreshGoplsRSSAsync()
					}
					rssText := ""
					if isGopls && !isHibernated && a.goplsRSSBytes > 0 {
						rssText = lsp.FormatBytesShort(a.goplsRSSBytes)
					}
					scopedDirs := []string(nil)
					if isGopls && a.eng != nil {
						scopedDirs = a.cfg.ScopedDirsForWorkspace(a.eng.RootDir())
					}
					var ind lspIndicator
					switch {
					case instRun:
						ind.busy = true
						ind.label = a.tr("安装 ", "Installing ") + lspName + "…"
						ind.tip = fmt.Sprintf(a.tr("正在安装 %s：%s", "Installing %s: %s"), lspName, instMsg)
					case isHibernated:
						ind.label, ind.dot = lspName, p.TextDim
						ind.tip = fmt.Sprintf(a.tr("%s · 已休眠 (0 MB)\n后台窗口空闲后已自动释放内存，聚焦编辑或右键可从磁盘缓存快速唤醒", "%s · Hibernated (0 MB)\nMemory released while unfocused; focus or right-click to wake quickly from disk cache"), lspName)
					case isMissing && canInstall:
						ind.label, ind.dot = lspName+a.tr(" · 未安装", " · Missing"), p.Error
						ind.tip = fmt.Sprintf(a.tr("%s 未安装 · 点击打开设置一键安装（或右键直接安装）", "%s not installed · Click to open settings or right-click to install"), lspName)
					default:
						ind = lspStatusIndicator(p, lspName, lspStat, lspProgress)
					}
					if isGopls && !isHibernated {
						var extra []string
						extra = append(extra, a.tr("档位: ", "Profile: ")+a.goplsProfileLabel(a.cfg.EffectiveGoplsMemoryProfile()))
						if rssText != "" {
							extra = append(extra, fmt.Sprintf(a.tr("本窗口内存: %s (%d 进程)", "Window RSS: %s (%d proc)"), rssText, a.goplsProcCount))
						}
						if a.goplsActiveWinCount > 1 && a.goplsTotalRSSBytes > 0 {
							extra = append(extra, fmt.Sprintf(
								a.tr("全部窗口合计: %s (%d 窗口)", "All windows: %s (%d win)"),
								lsp.FormatBytesShort(a.goplsTotalRSSBytes), a.goplsActiveWinCount,
							))
						}
						if a.eng != nil {
							totalOpen, activeLSP, hibernated, taggedViews := a.eng.ActiveLSPDocStats()
							if totalOpen > 0 {
								docPart := fmt.Sprintf(a.tr("文件: 活跃 %d / 休眠 %d", "Docs: %d active / %d hibernated"), activeLSP, hibernated)
								if taggedViews > 0 {
									docPart += fmt.Sprintf(a.tr(" · 标签视图 %d", " · %d tag view(s)"), taggedViews)
								}
								extra = append(extra, docPart)
							}
						}
						if len(scopedDirs) > 0 {
							extra = append(extra, a.tr("聚焦目录: ", "Scope: ")+strings.Join(scopedDirs, ", "))
						}
						ind.tip += "\n" + strings.Join(extra, " · ") + "\n" + a.tr("左键打开设置 · 右键休眠 / 重启 / 切换内存档位或聚焦目录", "Click for settings · Right-click to hibernate, restart, change limit, or scope dirs")
					}
					lspBtn := ui.Row(c.Key("sb-lsp")).Height(26).Padding(0, 7).Gap(5).AlignItems(ui.Center).
						Shrink(0).Radius(5).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
						Tooltip(ind.tip)
					if lspBtn.Hovered() {
						lspBtn.Background(p.Hover)
					}
					lspBtn.Children(func() {
						if ind.busy {
							wincSpinner(c, 13, p.Accent)
						} else {
							ui.Box(c).Width(7).Height(7).Radius(3.5).Shrink(0).Background(ind.dot)
						}
						ui.Text(c, ind.label).FontSize(12.5).TextColor(p.TextMuted).SingleLine()
						if !instRun && !isMissing {
							if isHibernated {
								ui.Text(c, a.tr("· 已休眠", "· Hibernated")).FontSize(11.5).TextColor(p.TextDim).SingleLine()
							} else if rssText != "" {
								rssCol := p.TextDim
								if a.goplsRSSBytes >= 1536*1024*1024 {
									rssCol = p.Warning
								}
								ui.Text(c, "· "+rssText).FontSize(11.5).TextColor(rssCol).SingleLine()
							}
							if len(scopedDirs) > 0 {
								ui.Text(c, fmt.Sprintf(a.tr("· 聚焦 %d", "· Scope %d"), len(scopedDirs))).FontSize(11).TextColor(p.Accent).SingleLine()
							}
						}
					})
					if lspBtn.Clicked() {
						if isGopls && isHibernated {
							a.wakeGoplsNow()
						} else {
							a.openSettings("lsp")
						}
					}
					lspBtn.ContextMenu(func(m *ui.Menu) {
						if isMissing && canInstall && !instRun {
							if m.Item(fmt.Sprintf(a.tr("一键安装 %s 到 Gode 托管目录", "Install %s into Gode Managed Dir"), lspName)).Chosen() {
								a.startManagedLSPInstall(lspLangKey)
							}
							m.Separator()
						}
						if isGopls && !isMissing && !instRun {
							if isHibernated {
								if m.Item(a.tr("唤醒 gopls", "Wake gopls")).Chosen() {
									a.wakeGoplsNow()
								}
							} else {
								if m.Item(a.tr("立即休眠 gopls（释放全部内存）", "Hibernate gopls (Free All RAM)")).Chosen() {
									a.hibernateGopls(true)
								}
								if m.Item(a.tr("重启 gopls 释放内存", "Restart gopls & Free Memory")).Chosen() {
									a.restartGoplsAndNotify()
								}
							}
							if m.Item(a.tr("目录聚焦范围 (Scoped Workspace)...", "Directory Scope (Scoped Workspace)...")).Chosen() {
								a.openLSPScopeModal()
							}
							m.Separator()
							curProf := a.cfg.EffectiveGoplsMemoryProfile()
							for _, prof := range []string{"low", "balanced", "performance", "unlimited"} {
								if m.Item(a.tr("内存档位：", "Memory Limit: ") + a.goplsProfileLabel(prof)).Checked(curProf == prof).Chosen() {
									a.setGoplsMemoryProfile(prof)
								}
							}
							m.Separator()
						}
						if m.Item(a.tr("查看 LSP 与跳转日志", "View LSP & Navigation Logs")).Chosen() {
							a.openLogsPanel("lsp")
						}
						if m.Item(a.tr("查看 LSP 原始输出 (stderr)", "View LSP Raw Output (stderr)")).Chosen() {
							a.openLogsPanel("stderr")
						}
						m.Separator()
						if m.Item(a.tr("打开 LSP 设置", "Open LSP Settings")).Chosen() {
							a.openSettings("lsp")
						}
					})
				}
			}

			// Plugin status bar pills (e.g. Atlassian Cloud connection status)
			if a.plugins.mgr != nil {
				for _, sb := range a.plugins.mgr.StatusBarEntries() {
					sbItem := sb
					// The last RPC may belong to a hidden tab or a child query.
					if st := a.plugins.sidebars[a.plugins.activeSidebarKey]; st != nil && st.PluginID == sb.PluginID && st.Result != nil {
						sbItem.StatusText = st.Result.StatusText
						if st.Result.Controls != nil && sbItem.StatusText != "" {
							for _, tab := range st.Result.Tabs {
								if tab.ID == st.Tab {
									sbItem.StatusText = fmt.Sprintf("%s (%d)", tab.Label, len(st.Result.Items))
									break
								}
							}
						}
					}
					pBtn := ui.Row(c.Key("sb-plugin-"+sbItem.PluginID+"-"+sbItem.ID)).Height(24).Padding(0, 7).Gap(4).
						AlignItems(ui.Center).Shrink(0).Radius(5).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
					if pBtn.Hovered() {
						pBtn.Background(p.Hover)
					}
					dotCol := p.TextDim
					if sbItem.Connected {
						dotCol = p.Success
					} else if sbItem.State == plugins.StateFaulted {
						dotCol = p.Error
					}
					pBtn.Children(func() {
						ui.Box(c).Width(6).Height(6).Radius(3).Background(dotCol)
						txt := sbItem.Label
						if sbItem.StatusText != "" {
							txt += " · " + sbItem.StatusText
						}
						ui.Text(c, txt).FontSize(11).TextColor(p.TextMuted).SingleLine()
					})
					if pBtn.Clicked() {
						matched := false
						for _, sc := range a.plugins.mgr.SidebarContributions() {
							if sc.PluginID == sbItem.PluginID {
								a.openTool(toolRef{PluginID: sc.PluginID, ViewID: sc.View.ID})
								matched = true
								break
							}
						}
						if !matched {
							a.openPluginSettings(sbItem.PluginID)
						}
					}
				}
			}

			// Passenger MCP pill: active violet spinner when a tool/approval is in flight,
			// or a quiet live port indicator when the global multi-window gateway is running.
			if a.cfg.ModuleEnabled("mcp") && (a.eng.CurrentAgentTool() != "" || a.eng.PendingPermission() != nil) {
				mcpBtn := ui.Row(c.Key("sb-mcp")).Height(26).Padding(0, 8).Gap(5).AlignItems(ui.Center).
					Shrink(0).Radius(5).Background(p.AIViolet.Alpha(0.16)).Cursor(ui.CursorPointer).
					Tooltip(a.tr("AI Agent 正在通过 MCP 工作（点击打开控制台）", "AI Agent active via MCP (click for console)"))
				mcpBtn.Children(func() {
					wincSpinner(c, 13, p.AIViolet)
					ui.Text(c, "MCP").FontSize(12.5).Bold().TextColor(p.AIViolet).SingleLine()
				})
				if mcpBtn.Clicked() {
					a.showBottom = true
					a.bottomTab = bottomMCP
				}
			} else if a.cfg.ModuleEnabled("mcp") && a.mcpGateway != nil && a.mcpGateway.Port() > 0 {
				winCnt := 1
				if a.mcpGateway.Registry() != nil && a.mcpGateway.Registry().Count() > 0 {
					winCnt = a.mcpGateway.Registry().Count()
				}
				tip := fmt.Sprintf(a.tr("全局 MCP 网关运行中：%s（已挂载 %d 个窗口，点击打开 MCP 控制台）",
					"Global MCP gateway live: %s (%d window(s), click for MCP console)"), a.mcpGateway.URL(), winCnt)
				mcpBtn := ui.Row(c.Key("sb-mcp-live")).Height(26).Padding(0, 7).Gap(5).AlignItems(ui.Center).
					Shrink(0).Radius(5).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).Tooltip(tip)
				if mcpBtn.Hovered() {
					mcpBtn.Background(p.Hover)
				}
				mcpBtn.Children(func() {
					ui.Box(c).Width(6).Height(6).Radius(3).Background(p.Success).Shrink(0)
					ui.Textf(c, "MCP :%d", a.mcpGateway.Port()).FontSize(12).TextColor(p.TextMuted).FontFeatures("tnum").SingleLine()
				})
				if mcpBtn.Clicked() {
					a.showBottom = true
					a.bottomTab = bottomMCP
				}
			}

			// Worktree chip (matching Winc `📁 主工作树 ⌄`, shown when repo has >1 worktree)
			if a.cfg.ModuleEnabled("git") && a.gitStatus.IsRepo && len(a.gitWorktrees) > 1 {
				curRoot := a.activeGitRootDir()
				wtLabel := a.tr("主工作树", "Main Worktree")
				for _, wt := range a.gitWorktrees {
					if git.SamePath(wt.Path, curRoot) {
						if !wt.Main {
							if wt.Name != "" {
								wtLabel = wt.Name
							} else {
								wtLabel = filepath.Base(wt.Path)
							}
						}
						break
					}
				}
				wtBtn := ui.Row(c.Key("sb-worktree")).Height(26).Padding(0, 7).Gap(5).AlignItems(ui.Center).
					Shrink(0).Radius(5).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
					Tooltip(a.tr("切换 Git 工作树（右键快速切换）", "Switch Git Worktree (right-click for list)"))
				if wtBtn.Hovered() {
					wtBtn.Background(p.Hover)
				}
				wtBtn.Children(func() {
					theme.DrawIcon(c, theme.IconFolder, 15, p.TextMuted)
					ui.Text(c, wtLabel).FontSize(12.5).TextColor(p.TextMuted).MaxWidth(130).SingleLine().Ellipsis("…")
					theme.DrawIcon(c, theme.IconChevD, 12, p.TextDim)
				})
				wtBtn.ContextMenu(func(m *ui.Menu) {
					hasPrunable := false
					for _, wt := range a.gitWorktrees {
						w := wt
						name := w.Name
						if w.Main {
							name = a.tr("主工作树", "Main Worktree")
						} else if name == "" {
							name = filepath.Base(w.Path)
						}
						if w.Branch != "" {
							name += " (" + w.Branch + ")"
						} else if w.Detached {
							name += " (" + a.tr("游离 HEAD", "detached") + ")"
						}
						var hints []string
						if w.DirtyCount > 0 {
							hints = append(hints, fmt.Sprintf("•%d", w.DirtyCount))
						}
						if w.Ahead > 0 {
							hints = append(hints, fmt.Sprintf("↑%d", w.Ahead))
						}
						if w.Behind > 0 {
							hints = append(hints, fmt.Sprintf("↓%d", w.Behind))
						}
						if w.Locked {
							hints = append(hints, a.tr("🔒 已锁定", "🔒 locked"))
						}
						if w.Prunable {
							hasPrunable = true
							hints = append(hints, a.tr("⚠ 已失效", "⚠ prunable"))
						}
						if len(hints) > 0 {
							name += "  " + strings.Join(hints, " ")
						}
						isCur := git.SamePath(w.Path, curRoot)
						if m.Item(name).Checked(isCur).Disabled(w.Prunable).Chosen() && !isCur && !w.Prunable {
							a.openWorkspaceInNewWindow(w.Path)
						}
					}
					if hasPrunable {
						m.Separator()
						if m.Item(a.tr("清理无效工作树 (Prune)", "Prune Stale Worktrees")).Chosen() {
							a.runGitOp(a.tr("清理无效工作树", "Prune Worktrees"), func(ctx context.Context) error {
								return targetRepo.PruneWorktrees(ctx)
							})
						}
					}
					m.Separator()
					if m.Item(a.tr("新建工作树...", "New Worktree...")).Chosen() {
						a.openNewBranchForm(true)
					}
				})
				if wtBtn.Clicked() {
					a.openBranchPickerAt("statusbar")
				}
			}

			if multiRoot && a.cfg.ModuleEnabled("git") {
				a.statusRepoButton(c, p)
			}
			// Git Branch chip (matching Winc `🌿 branch ⌄`, roomy single-line)
			if a.cfg.ModuleEnabled("git") && a.gitStatus.IsRepo && a.gitStatus.Branch != "" {
				curPR := a.findCachedPRForBranch(a.gitStatus.Branch)
				brTip := a.tr("切换 Git 分支 / 拉取 / 推送", "Switch Git Branch / Pull / Push")
				branch := a.gitStatus.Branch
				if multiRoot {
					brTip = a.gitTargetText() + "\n" + brTip
					w, _ := a.viewportSize(c)
					branch = shortWorkspaceBranch(branch, min(34, max(10, int((w-556)/18))))
				}
				brBtn := ui.Row(c.Key("sb-branch")).Height(26).Padding(0, 7).Gap(5).AlignItems(ui.Center).
					Shrink(0).Radius(5).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
					Tooltip(brTip)
				if brBtn.Hovered() {
					brBtn.Background(p.Hover)
				}
				brBtn.Children(func() {
					theme.DrawIcon(c, theme.IconGit, 15, p.TextMuted)
					ui.Text(c, branch).FontSize(12.5).TextColor(p.TextMuted).MaxWidth(242).SingleLine().Ellipsis("…")
					if a.gitStatus.Ahead > 0 {
						ui.Textf(c, "↑%d", a.gitStatus.Ahead).FontSize(11.5).TextColor(p.GitAdd).SingleLine()
					}
					if a.gitStatus.Behind > 0 {
						ui.Textf(c, "↓%d", a.gitStatus.Behind).FontSize(11.5).TextColor(p.Accent).SingleLine()
					}
					if len(a.gitStatus.Conflicts) > 0 {
						ui.Textf(c, "(!%d)", len(a.gitStatus.Conflicts)).FontSize(11.5).Bold().TextColor(p.Error).SingleLine()
					}
					theme.DrawIcon(c, theme.IconChevD, 12, p.TextDim)
				})
				brBtn.ContextMenu(func(m *ui.Menu) {
					if m.Item(a.tr("切换分支 / Worktree...", "Switch Branch / Worktree...")).Chosen() {
						a.openBranchPickerAt("statusbar")
					}
					if m.Item(a.tr("新建分支...", "New Branch...")).Chosen() {
						a.openNewBranchForm(false)
					}
					m.Separator()
					if m.Item(a.tr("拉取远程 (Git Pull)", "Git Pull")).Chosen() {
						a.triggerGitPull("", git.PullStrategyAuto)
					}
					m.Submenu(a.tr("按策略拉取 (Pull Strategy)", "Pull Strategy"), func(sub *ui.Menu) {
						a.pullStrategyMenu(sub, "")
					})
					if m.Item(a.tr("推送预览 (Git Push...)", "Git Push Preview...")).Chosen() {
						a.openGitPushDialog("")
					}
					if m.Item(a.tr("快速推送 (Quick Push)", "Quick Push")).Chosen() {
						a.pushCurrentBranchQuick()
					}
					if m.Item(a.tr("获取更新 (Git Fetch)", "Git Fetch")).Chosen() {
						a.runGitOp("Git Fetch", func(ctx context.Context) error { return targetRepo.Fetch(ctx) })
					}
					m.Separator()
					if m.Item(a.tr("命名储藏 (Stash Changes...)", "Stash Changes...")).Chosen() {
						a.openGitStashDialog()
					}
					if m.Item(a.tr("操作历史 (Reflog)...", "Operation History (Reflog)...")).Chosen() {
						a.openGitReflogModal()
					}
					m.Separator()
					if curPR != nil {
						prItem := *curPR
						if m.Item(fmt.Sprintf(a.tr("打开当前分支 PR (#%d)", "Open Current Branch PR (#%d)"), prItem.Number)).Chosen() {
							a.openPRTab(prItem.Number, &prItem)
						}
					} else {
						curBr := a.gitStatus.Branch
						if m.Item(a.tr("为当前分支创建 Pull Request...", "Create Pull Request for Current Branch...")).Chosen() {
							a.openCreatePRModal(curBr)
						}
					}
					if m.Item(a.tr("打开 Pull Requests 列表", "Open Pull Requests")).Chosen() {
						a.openPRSidebar()
					}
					m.Separator()
					if m.Item(a.tr("打开全宽 Git Log 提交历史", "Open Git Log History")).Chosen() {
						a.openGitLogPanel()
					}
					if m.Item(a.tr("复制当前分支名", "Copy Branch Name")).Chosen() {
						c.WriteClipboard(a.gitStatus.Branch)
					}
				})
				if brBtn.Clicked() {
					a.openBranchPickerAt("statusbar")
				}

				if curPR != nil {
					prCopy := *curPR
					prIcon := theme.IconPR
					prCol := p.GitAdd
					if prCopy.State == pr.StateMerged {
						prIcon = theme.IconPRMerge
						prCol = p.AIViolet
					} else if prCopy.State == pr.StateClosed {
						prCol = p.Error
					} else if prCopy.State == pr.StateDraft || prCopy.IsDraft {
						prCol = p.TextMuted
					}
					prTip := fmt.Sprintf(a.tr("PR #%d: %s（点击打开 PR 面板）", "PR #%d: %s (click to open PR)"), prCopy.Number, prCopy.Title)
					prChip := ui.Row(c.Key("sb-pr-chip")).Height(24).Padding(0, 6).Gap(4).AlignItems(ui.Center).
						Shrink(0).Radius(5).Background(prCol.Alpha(0.11)).BorderWidth(1).BorderColor(prCol.Alpha(0.24)).
						Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).Tooltip(prTip)
					if prChip.Hovered() {
						prChip.Background(prCol.Alpha(0.20))
					}
					prChip.Children(func() {
						theme.DrawIcon(c, prIcon, 12, prCol)
						ui.Textf(c, "#%d", prCopy.Number).FontSize(11.5).Bold().TextColor(prCol).FontFeatures("tnum").SingleLine()
						if prCopy.ChecksSummary.Total > 0 {
							switch {
							case prCopy.ChecksSummary.Fail > 0:
								ui.Textf(c, "✗ %d", prCopy.ChecksSummary.Fail).FontSize(10.5).Bold().TextColor(p.Error).FontFeatures("tnum").SingleLine()
							case prCopy.ChecksSummary.Pending > 0:
								ui.Text(c, "◔").FontSize(10.5).Bold().TextColor(p.Warning).SingleLine()
							case prCopy.ChecksSummary.Pass > 0:
								ui.Text(c, "✓").FontSize(10.5).Bold().TextColor(p.GitAdd).SingleLine()
							}
						}
					})
					if prChip.Clicked() {
						a.openPRTab(prCopy.Number, &prCopy)
					}
				}
			}

			ui.Box(c).Width(1).Height(16).Shrink(0).Background(p.Border)

			// Winc Rightmost Quick Panel Icon Cluster: AI Agent (✨) / Git Log (🕒) / Terminal (>_) / Settings (⚙)
			ui.Row(c.Key("sb-quick-cluster")).Gap(4).AlignItems(ui.Center).Shrink(0).Children(func() {
				aiRunning := a.ai.mgr != nil && a.ai.mgr.AnyRunning()
				var pending *ai.PendingApproval
				var pendingQ *ai.PendingQuestion
				if a.ai.mgr != nil {
					pending = a.ai.mgr.AnyPendingApproval()
					pendingQ = a.ai.mgr.AnyPendingQuestion()
				}
				aiPending := pending != nil || pendingQ != nil
				aiBtn := ui.Row(c.Key("sb-btn-ai")).Height(24).Padding(0, 7).Gap(4).AlignItems(ui.Center).
					Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
					Tooltip(a.withShortcutHint(a.tr("展开/收起内置 AI Agent 侧栏", "Toggle Built-in AI Agent Sidebar"), keymap.ActionToggleAI))
				if pending != nil {
					tip := a.tr("查看待审批操作", "Review pending approval")
					if pending.Command != nil {
						tip = a.tr("查看待审批命令", "Review pending command")
					}
					aiBtn.Background(p.Warning.Alpha(.18)).Tooltip(tip)
				} else if pendingQ != nil {
					aiBtn.Background(p.Warning.Alpha(.18)).Tooltip(a.tr("查看 AI 待回答问题", "Answer pending AI question"))
				} else if a.ai.show {
					aiBtn.Background(p.AIViolet.Alpha(0.18))
				} else if aiBtn.Hovered() {
					aiBtn.Background(p.Hover)
				}
				aiBtn.Children(func() {
					if aiPending {
						theme.DrawIcon(c, theme.IconAI, 11.5, p.Warning)
					} else if aiRunning {
						loading.Arc(c, loading.Options{Size: 11, Color: p.AIViolet})
					} else {
						icCol := p.TextMuted
						if a.ai.show {
							icCol = p.AIViolet
						}
						theme.DrawIcon(c, theme.IconAI, 11.5, icCol)
					}
					switch {
					case pending != nil:
						ui.Text(c, a.tr("待审批", "Review")).FontSize(11).Bold().TextColor(p.Warning).SingleLine()
					case pendingQ != nil:
						ui.Text(c, a.tr("待回答", "Input")).FontSize(11).Bold().TextColor(p.Warning).SingleLine()
					default:
						lblCol := p.TextMuted
						if a.ai.show {
							lblCol = p.AIViolet
						}
						ui.Text(c, "AI").FontSize(11).Bold().TextColor(lblCol).SingleLine()
					}
				})
				if aiBtn.Clicked() {
					if pending != nil {
						a.showCommandApproval(pending)
					} else if pendingQ != nil {
						a.showPendingQuestion(pendingQ)
					} else {
						a.toggleAISidebar(c)
					}
				}

				if a.cfg.ModuleEnabled("git") {
					if wincIconBtn(c, p, "sb-btn-gitlog", theme.IconHistory, 28, a.showGitLog, false, a.withShortcutHint(a.tr("切换全宽 Git 提交历史", "Toggle Full-Width Git Log"), keymap.ActionGitLog)) {
						a.toggleGitLogPanel()
					}
				}
				if a.cfg.ModuleEnabled("terminal") {
					termOpen := a.showBottom && a.bottomTab == bottomTerminal
					if wincIconBtn(c, p, "sb-btn-term", theme.IconTerm, 28, termOpen, false, a.withShortcutHint(a.tr("切换内置终端面板", "Toggle Embedded Terminal"), keymap.ActionToggleTerminal)) {
						if termOpen {
							a.showBottom = false
						} else {
							a.openTerminalPanel()
						}
					}
				}
				if wincIconBtn(c, p, "sb-btn-settings", theme.IconGear, 28, a.settingsOpen, false, a.withShortcutHint(a.tr("打开设置与主题", "Open Settings & Themes"), keymap.ActionShowSettings)) {
					a.openSettings("appearance")
				}
			})
		})
	})
}

// shortcutHint returns the active keymap's shortcut for an action as this platform
// spells it ("⇧⌘F8" on macOS, "Ctrl+Shift+F8" on Linux/Windows).
func (a *App) shortcutHint(id keymap.ActionID) string {
	for _, b := range a.bindings {
		if b.ID == id {
			return keymap.DisplayStroke(b.Stroke)
		}
	}
	return ""
}

// withShortcutHint appends the action's shortcutHint to label as " (hint)", if it has one.
func (a *App) withShortcutHint(label string, id keymap.ActionID) string {
	if hint := a.shortcutHint(id); hint != "" {
		return label + " (" + hint + ")"
	}
	return label
}

// gotoLineModal renders a compact Winc floating Go-to-Line:Col card (⌘L or click Ln/Col).
func (a *App) gotoLineModal(c *ui.Context, p theme.Palette) {
	if !a.gotoLineOpen {
		return
	}
	tab := a.currentTab()
	if tab == nil {
		a.gotoLineOpen = false
		return
	}
	wincFloatingCard(c, p, &a.gotoLineOpen, 340, func() {
		var submitted bool
		ui.Column(c).FillWidth().Padding(10, 12).Gap(8).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("跳转到行 / 列", "Go to Line / Column")).FontSize(12).Bold().TextColor(p.Text).Grow(1)
				ui.Textf(c, a.tr("共 %d 行", "%d lines"), tab.doc.Buffer.LineCount()).FontSize(10.5).TextColor(p.TextDim)
			})
			inp := ui.TextInput(c, &a.gotoLineInput).FillWidth().AutoFocus().Placeholder(a.tr("例如 120 或 120:15", "e.g. 120 or 120:15"))
			if inp.Submitted() {
				submitted = true
			}
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("Enter 跳转 · Esc 取消", "Enter to jump · Esc to cancel")).FontSize(10.5).TextColor(p.TextDim).Grow(1)
				if wincPillBtn(c, p, "gtl-go", a.tr("跳转", "Go"), true) {
					submitted = true
				}
			})
		})
		if submitted {
			raw := strings.TrimSpace(a.gotoLineInput)
			parts := strings.SplitN(raw, ":", 2)
			ln, err := strconv.Atoi(strings.TrimSpace(parts[0]))
			col := 1
			if len(parts) == 2 {
				if cNum, cErr := strconv.Atoi(strings.TrimSpace(parts[1])); cErr == nil && cNum > 0 {
					col = cNum
				}
			}
			if err == nil && ln > 0 {
				a.pushHistory()
				maxLn := max(1, tab.doc.Buffer.LineCount())
				if ln > maxLn {
					ln = maxLn
				}
				tab.editor.GoTo(editor.Pos{Line: ln - 1, Col: max(0, col-1)})
				a.gotoLineOpen = false
				a.statusMsg = fmt.Sprintf(a.tr("已跳转到第 %d 行", "Jumped to line %d"), ln)
			}
		}
	})
}
