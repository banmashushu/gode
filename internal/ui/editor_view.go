package ui

import (
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/config"
	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gogen"
	"gode/internal/keymap"
	"gode/internal/lsp"
	"gode/internal/theme"
)

// ensureTabOutline keeps tab.outline synced with the current buffer version
// using instant pure-Go AST extraction (0ms for Go files).
func (a *App) welcomeEmptyView(c *ui.Context, p theme.Palette) {
	attached := make(map[string]bool)
	for _, r := range a.eng.WorkspaceRoots() {
		attached[filepath.Clean(r.Dir)] = true
	}
	var recents []string
	for _, dir := range a.cfg.RecentWorkspaces {
		clean := filepath.Clean(dir)
		if !config.IsUnsafeWorkspaceDir(clean) && !attached[clean] {
			recents = append(recents, clean)
		}
		if len(recents) >= 5 {
			break
		}
	}

	ui.Column(c).Grow(1).Center().Gap(16).Padding(24).Children(func() {
		ui.Column(c).Center().Gap(5).Children(func() {
			ui.Text(c, "Gode").FontSize(28).Bold().TextColor(p.Text)
			ui.Text(c, "原生多语言 IDE · Go / Java / TypeScript / Python / Rust · Passenger MCP").FontSize(12).TextColor(p.TextMuted)
		})

		openKey := keymap.DisplayStroke("⌘O")
		newWinKey := keymap.DisplayStroke("⇧⌘N")
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			if wincPillBtn(c, p, "empty-open-dir", "打开文件夹... "+openKey, true) {
				a.pickFolderAndSwitch()
			}
			if wincPillBtn(c, p, "empty-new-win", "新窗口打开项目 "+newWinKey, false) {
				a.pickFolderAndOpenNewWindow()
			}
			if len(a.files) > 0 {
				if wincPillBtn(c, p, "empty-quick", "快速打开 "+keymap.DisplayStroke("⌘P"), false) {
					a.openQuickOpen()
				}
			}
			if wincPillBtn(c, p, "empty-cmd", "命令面板 "+a.shortcutHint(keymap.ActionCommandPalette), false) {
				a.openCommandPalette()
			}
		})

		if len(recents) > 0 {
			ui.Column(c).Width(420).Radius(theme.RadiusBar).Background(p.GroupBg).
				BorderWidth(1).BorderColor(p.Border).Clip().Children(func() {
				ui.Row(c).Height(30).Padding(0, 12).AlignItems(ui.Center).
					BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
					ui.Text(c, a.tr("最近项目", "Recent projects")).FontSize(11).Bold().TextColor(p.TextMuted).Grow(1)
					if wincPillBtn(c, p, "wel-clear-recent", a.tr("清空列表", "Clear list"), false) {
						a.clearRecentsOpen = true
					}
				})
				ui.Column(c).Padding(4).Gap(1).Children(func() {
					for _, dir := range recents {
						target := dir
						name := filepath.Base(target)
						row := ui.Row(c.Key("wel-rec:"+target)).Height(32).Padding(0, 8).Gap(8).
							AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
							Transition(theme.HoverTransition())
						hovered := row.Hovered()
						if hovered {
							row.Background(p.Hover)
						}
						var actionClicked bool
						row.Children(func() {
							theme.DrawIcon(c, theme.IconFolder, 13, p.Accent)
							ui.Text(c, name).FontSize(12).Bold().TextColor(p.Text).SingleLine()
							ui.Text(c, target).FontSize(10.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
							if hovered {
								if wincIconBtn(c, p, "wel-nw:"+target, theme.IconOpenExternal, 20, false, false, a.tr("在新窗口中打开", "Open in new window")) {
									actionClicked = true
									a.openWorkspaceInNewWindow(target)
								}
							}
							if a.recentRemoveButton(c, p, target) {
								actionClicked = true
							}
						})
						if row.Clicked() && !actionClicked {
							a.switchWorkspace(target)
						}
					}
				})
			})
		} else {
			ui.Text(c, fmt.Sprintf("提示：按 %s 选择任意本地项目目录；按 %s 可开启多个独立窗口同时开发多个项目", openKey, newWinKey)).
				FontSize(11).TextColor(p.TextDim)
		}
	})
}

func (a *App) ensureTabOutline(tab *editorTab) []engine.SymbolEntry {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || a.eng == nil {
		return nil
	}
	ver := tab.doc.Buffer.Version()
	if tab.outlineLoaded && tab.outlineVersion == ver {
		return tab.outline
	}
	if a.isHeadless() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		tab.outline = a.eng.DocumentOutline(ctx, tab.doc.AbsPath)
		tab.outlineVersion = ver
		tab.outlineLoaded = true
		tab.outlineLoading = false
		return tab.outline
	}
	if !tab.outlineLoading || tab.outlinePendingVer != ver {
		tab.outlineSeq++
		seq := tab.outlineSeq
		tab.outlineLoading = true
		tab.outlinePendingVer = ver
		eng := a.eng
		abs := tab.doc.AbsPath
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			syms := eng.DocumentOutline(ctx, abs)
			a.postUI(func() {
				if a.eng != eng || tab.outlineSeq != seq {
					return
				}
				tab.outlineLoading = false
				if tab.doc != nil && tab.doc.Buffer != nil && tab.doc.Buffer.Version() == ver {
					tab.outline = syms
					tab.outlineVersion = ver
					tab.outlineLoaded = true
				}
			})
		}()
	}
	return tab.outline
}

// editorIslandCard renders Winc's primary floating Editor Island Card.
func (a *App) editorIslandCard(c *ui.Context, p theme.Palette, tab *editorTab) {
	ui.Column(c).Fill().Background(p.CardBg).Radius(theme.RadiusIsland).
		BorderWidth(1).BorderColor(p.Border).Clip().Children(func() {
		a.pluginWorkflowProgressBanner(c, p)
		if dt := a.activeDiffTab(); dt != nil {
			a.diffTabView(c, p, dt)
		} else if pt := a.activePluginTab(); pt != nil {
			a.pluginDocTabView(c, p, pt)
		} else if prt := a.activePRTab(); prt != nil {
			a.prTabView(c, p, prt)
		} else if rt := a.activeAgentReviewTab(); rt != nil {
			a.agentReviewTabView(c, p, rt)
		} else if tab == nil {
			a.welcomeEmptyView(c, p)
		} else if a.page == 0 {
			a.maybeOpenFileEditor(tab)
			if a.splitOpen {
				a.maybeOpenFileEditor(a.tabs[a.splitAbs])
			}
			a.editorRecoveryBanner(c, p, tab)
			if a.splitOpen && a.splitEditor != nil && a.splitAbs != "" && a.tabs[a.splitAbs] != nil && (tab.surface != nil || a.tabs[a.splitAbs].surface != nil) {
				if a.plugins.splitPercent == 0 {
					a.plugins.splitPercent = 50
				}
				ui.SplitPercent(c, &a.plugins.splitPercent, func() {
					ui.Column(c).Fill().MinWidth(0).MinHeight(0).Clip().Children(func() {
						a.primaryEditorContent(c, p, tab)
					})
				}, func() { a.splitEditorPane(c, p) }).SplitLimits(ui.SplitLimits{FirstMin: 220, SecondMin: 220}).SplitReset(50).Grow(1).MinHeight(0).FillWidth()
			} else if a.splitOpen && a.splitEditor != nil && a.splitAbs != "" && !isMediaPreviewFile(tab.doc.AbsPath) && !isMarkdownFile(tab.doc.AbsPath) {
				ui.Split(c, &a.splitWidth, func() {
					ui.Column(c).Fill().Children(func() {
						a.editorPane(c, p, tab)
					})
				}, func() {
					a.splitEditorPane(c, p)
				}).Grow(1).FillWidth()
			} else {
				a.primaryEditorContent(c, p, tab)
			}
		} else {
			a.diffPane(c, p, tab)
		}
	})
}

func (a *App) primaryEditorContent(c *ui.Context, p theme.Palette, tab *editorTab) {
	if tab.surface != nil {
		a.fileEditorPane(c, p, tab, 0)
	} else if isMediaPreviewFile(tab.doc.AbsPath) {
		a.mediaPreviewPane(c, p, tab)
	} else if isMarkdownFile(tab.doc.AbsPath) {
		ms := a.mediaState()
		standalone := isMermaidFile(tab.doc.AbsPath)
		format := "Markdown"
		if standalone {
			format = "Mermaid"
		}
		var mdText string
		if a.mdPreviewMode != 0 {
			mdText = ms.mdDoc.text(tab.doc.Buffer)
		}
		ui.Row(c).Height(34).Shrink(0).Padding(0, 12).Gap(8).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, tabDisplayTitle(tab.doc, tab.doc.AbsPath)).FontSize(12.5).Bold().TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
			ui.Row(c).Height(19).Padding(0, 6).Shrink(0).Center().Radius(4).Background(p.Accent.Alpha(0.14)).Children(func() {
				ui.Text(c, format).FontSize(10).Bold().TextColor(p.Accent).SingleLine()
			})
			ui.Textf(c, a.tr("%d 行", "%d lines"), tab.doc.Buffer.LineCount()).
				FontSize(11).TextColor(p.TextDim).FontFeatures("tnum").SingleLine().Shrink(0)
			ui.Box(c).Grow(1)
			a.markdownToolbar(c, p, ms, standalone)
		})
		switch a.mdPreviewMode {
		case 1:
			a.markdownPreviewScroll(c, p, mdText)
		case 2:
			ui.Split(c, &a.splitWidth, func() {
				ui.Column(c).Fill().MinHeight(0).Clip().Children(func() { a.editorPane(c, p, tab) })
			}, func() {
				ui.Column(c).Fill().MinHeight(0).Clip().BorderWidth(0, 0, 0, 1).BorderColor(p.Border).Children(func() {
					a.markdownPreviewScroll(c, p, mdText)
				})
			}).Grow(1).MinHeight(0).FillWidth()
		default:
			a.editorPane(c, p, tab)
		}
	} else {
		a.editorPane(c, p, tab)
	}
}

func (a *App) markdownToolbar(c *ui.Context, p theme.Palette, ms *mediaPreviewState, standalone bool) {
	const size = 26
	ui.Row(c.Key("md-toolbar")).Shrink(0).Gap(2).AlignItems(ui.Center).Children(func() {
		if a.mdPreviewMode != 0 && !standalone {
			outline := a.tr("显示目录", "Show outline")
			if ms.mdTOCOpen {
				outline = a.tr("隐藏目录", "Hide outline")
			}
			comments := a.docComments.docs[a.activeAbs]
			if wincIconBtn(c, p, "md-toc-toggle", theme.IconOutline, size, ms.mdTOCOpen, false, outline) {
				ms.mdTOCOpen = !ms.mdTOCOpen
				if ms.mdTOCOpen && comments != nil {
					comments.open = false
				}
			}
			if comments != nil {
				label := a.tr("显示评论", "Show comments")
				if comments.open {
					label = a.tr("隐藏评论", "Hide comments")
				}
				if wincIconBtn(c, p, "md-comments-toggle", theme.IconComment, size, comments.open, false, label) {
					a.toggleDocComments(comments)
				}
			}
			widthIcon, widthTip := theme.IconCenter, a.tr("切换到居中", "Center content")
			if a.cfg.MarkdownMaxWidth {
				widthIcon, widthTip = theme.IconFullWidth, a.tr("切换到全宽", "Use full width")
			}
			if wincIconBtn(c, p, "md-width-toggle", widthIcon, size, false, false, widthTip) {
				a.cfg.MarkdownMaxWidth = !a.cfg.MarkdownMaxWidth
				a.persistSettings()
			}
			ui.Box(c).Width(1).Height(15).Background(p.Border)
		}
		if wincIconBtn(c, p, "md-prev", theme.IconPreview, size, a.mdPreviewMode == 1, false, a.tr("预览", "Preview")) {
			a.mdPreviewMode = 1
		}
		if wincIconBtn(c, p, "md-split", theme.IconSplit, size, a.mdPreviewMode == 2, false, a.tr("分栏", "Split")) {
			a.mdPreviewMode = 2
		}
		if wincIconBtn(c, p, "md-src", theme.IconCode, size, a.mdPreviewMode == 0, false, a.tr("源码", "Source")) {
			a.mdPreviewMode = 0
		}
	})
}

// stickyScrollView renders Winc's Sticky Scroll header rows (view/editor/sticky.rs):
// pins up to 2 enclosing func/type/interface declarations above the code editor
// with click-to-jump navigation and a subtle floating drop shadow edge.
// Any scope header whose start line is already visible at or below the top of
// the viewport is excluded so Sticky Scroll never duplicates a visible line.
func (a *App) stickyScrollView(c *ui.Context, p theme.Palette, tab *editorTab, curLine1 int) {
	if !a.cfg.StickyScroll || tab == nil || tab.editor == nil {
		return
	}
	visFirst0, _ := tab.editor.VisibleLines()
	if visFirst0 <= 0 {
		return
	}
	firstVisibleLine1 := visFirst0 + 1
	syms := a.ensureTabOutline(tab)
	if len(syms) == 0 {
		return
	}
	var enclosing []engine.SymbolEntry
	for _, s := range syms {
		if s.StartLine < firstVisibleLine1 && s.EndLine >= firstVisibleLine1 {
			if len(enclosing) > 0 && enclosing[len(enclosing)-1].StartLine == s.StartLine {
				continue
			}
			enclosing = append(enclosing, s)
		}
	}
	if len(enclosing) == 0 {
		return
	}
	if len(enclosing) > 2 {
		enclosing = enclosing[len(enclosing)-2:]
	}

	ui.Column(c).FillWidth().ZIndex(2).Children(func() {
		ui.Column(c).FillWidth().Background(p.CardBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			for _, sym := range enclosing {
				s := sym
				row := ui.Row(c.Key(fmt.Sprintf("sticky:%d", s.StartLine))).Height(22).Padding(0, 12, 0, 0).
					AlignItems(ui.Center).Cursor(ui.CursorPointer)
				if row.Hovered() {
					row.Background(p.Hover)
				}
				row.Children(func() {
					ui.Row(c).Width(48).Padding(0, 10, 0, 0).Justify(ui.End).Children(func() {
						ui.Textf(c, "%d", s.StartLine).FontSize(11).TextColor(p.Gutter).FontFeatures("tnum")
					})
					ui.Text(c, strings.TrimSpace(s.Signature)).FontSize(a.cfg.FontSize - 0.5).TextColor(p.SynFunc).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					ui.Text(c, s.Tag).FontSize(9.5).Bold().TextColor(symbolTagColor(s.Kind, p))
				})
				if row.Clicked() {
					a.pushHistory()
					tab.editor.GoTo(editor.Pos{Line: s.StartLine - 1, Col: 0})
				}
			}
		})
		// Soft subtle gradient edge so Sticky Scroll visually floats over scrolling code.
		shadowA := float32(0.20)
		if !p.Dark {
			shadowA = 0.065
		}
		ui.Box(c).FillWidth().Height(4).Margin(0, 0, -4, 0).
			LinearGradient(ui.LinearGradient{
				From:  ui.RGBA(0, 0, 0, shadowA),
				To:    ui.Transparent,
				Angle: 180,
			})
	})
}

func (a *App) editorConfigForTab(tab *editorTab, absPath string) engine.EditorConfig {
	if a.eng == nil || absPath == "" || deps.IsZipURI(absPath) {
		return engine.EditorConfig{}
	}
	if tab == nil {
		tab = a.tabs[absPath]
	}
	if tab != nil {
		if !tab.editorCfgLoaded || tab.editorCfgGen != a.editorConfigGen {
			tab.editorCfg = a.eng.EditorConfigFor(absPath)
			tab.editorCfgGen = a.editorConfigGen
			tab.editorCfgLoaded = true
		}
		return tab.editorCfg
	}
	return a.eng.EditorConfigFor(absPath)
}

// applyEditorSettings wires all user preferences + .editorconfig rules into a MyGo editor.State.
func (a *App) applyEditorSettings(st *editor.State, p theme.Palette, absPath string) {
	a.applyEditorSettingsWithTab(st, p, nil, absPath)
}

func (a *App) applyEditorSettingsForTab(st *editor.State, p theme.Palette, tab *editorTab) {
	absPath := ""
	if tab != nil && tab.doc != nil {
		absPath = tab.doc.AbsPath
	}
	a.applyEditorSettingsWithTab(st, p, tab, absPath)
}

func (a *App) applyEditorSettingsWithTab(st *editor.State, p theme.Palette, tab *editorTab, absPath string) {
	if st == nil {
		return
	}
	st.SoftWrap = a.cfg.SoftWrap
	st.Theme = p.BuildEditorTheme()

	ligaFeat := "liga=0,calt=0"
	if a.cfg.Ligatures {
		ligaFeat = "liga,calt"
	}
	st.Font = ui.Font{
		Family:   a.cfg.FontFamily,
		Size:     a.cfg.FontSize,
		Features: ligaFeat,
		Thicken:  a.cfg.FontThicken,
	}

	switch a.cfg.LineNumbers {
	case "relative":
		st.LineNumbers = editor.LineNumbersRelative
	case "off":
		st.LineNumbers = editor.LineNumbersOff
	default:
		st.LineNumbers = editor.LineNumbersOn
	}

	switch a.cfg.CursorShape {
	case "block":
		st.CursorShape = editor.CursorBlock
	case "underline":
		st.CursorShape = editor.CursorUnderline
	default:
		st.CursorShape = editor.CursorBar
	}

	switch a.cfg.Whitespace {
	case "all":
		st.Whitespace = editor.WhitespaceAll
	case "selection":
		st.Whitespace = editor.WhitespaceSelection
	default:
		st.Whitespace = editor.WhitespaceNone
	}

	tabSize := a.cfg.TabSize
	if tabSize <= 0 {
		tabSize = 4
	}
	insertSpaces := a.cfg.InsertSpaces
	if a.eng != nil && absPath != "" && !deps.IsZipURI(absPath) {
		ec := a.editorConfigForTab(tab, absPath)
		tabSize = ec.EffectiveTabSize(tabSize)
		insertSpaces = ec.EffectiveInsertSpaces(insertSpaces)
	}
	st.TabSize = tabSize
	if insertSpaces {
		st.Indent = editor.IndentSpaces
	} else {
		st.Indent = editor.IndentTabs
	}
	st.Bindings = a.editorBindings()
}

var editorDirectCommands = map[keymap.ActionID]editor.Command{
	keymap.ActionDeleteLine:         editor.DeleteLine,
	keymap.ActionToggleLineComment:  editor.ToggleComment,
	keymap.ActionToggleBlockComment: editor.ToggleBlockComment,
	keymap.ActionMoveLineUp:         editor.MoveLinesUp,
	keymap.ActionMoveLineDown:       editor.MoveLinesDown,
	keymap.ActionMoveStatementUp:    editor.MoveLinesUp,
	keymap.ActionMoveStatementDown:  editor.MoveLinesDown,
	keymap.ActionStartNewLine:       editor.NewlineBelow,
	keymap.ActionStartNewLineBefore: editor.NewlineAbove,
	keymap.ActionJoinLines:          editor.JoinLines,
	keymap.ActionMoveToBracket:      editor.MoveToBracket,
	keymap.ActionCodeCompletion:     editor.ShowCompletions,
	keymap.ActionQuickDoc:           editor.ShowHover,
	keymap.ActionCollapseAll:        editor.FoldAll,
	keymap.ActionExpandAll:          editor.UnfoldAll,
}

func (a *App) editorBindings() []editor.Binding {
	h := fnvOffset64
	for i := 0; i < len(a.cfg.KeymapPreset); i++ {
		h ^= uint64(a.cfg.KeymapPreset[i])
		h *= fnvPrime64
	}
	for _, b := range a.bindings {
		h ^= '|'
		h *= fnvPrime64
		for i := 0; i < len(b.ID); i++ {
			h ^= uint64(b.ID[i])
			h *= fnvPrime64
		}
		h ^= ':'
		h *= fnvPrime64
		for i := 0; i < len(b.Stroke); i++ {
			h ^= uint64(b.Stroke[i])
			h *= fnvPrime64
		}
	}
	var sigBuf [16]byte
	const hexDigits = "0123456789abcdef"
	for i := 15; i >= 0; i-- {
		sigBuf[i] = hexDigits[h&0xf]
		h >>= 4
	}
	if a.editorBindingsCachedGen == a.editorBindingsGen &&
		len(a.cachedEditorBindings) > 0 &&
		len(a.editorBindingsSig) == 16 &&
		a.editorBindingsSig == string(sigBuf[:]) {
		return a.cachedEditorBindings
	}
	sig := string(sigBuf[:])

	out := make([]editor.Binding, 0, len(a.bindings)+20)
	seen := make(map[struct {
		m ui.Modifiers
		k ui.Key
	}]bool, len(a.bindings)+20)
	add := func(mods ui.Modifiers, key ui.Key, cmd editor.Command) {
		sk := struct {
			m ui.Modifiers
			k ui.Key
		}{mods, key}
		if seen[sk] {
			return
		}
		seen[sk] = true
		out = append(out, editor.Binding{Mods: mods, Key: key, Command: cmd})
	}

	// 1. Bind every configured keymap action: direct editor.Command for pure editing actions,
	// or editor.NoCommand for app-level actions so MyGo's default Zed editor bindings never
	// intercept IDEA / Winc / VS Code shortcuts (e.g. ⌘K, ⌘L, ⌘E, ⌥⌘L, ⌘F8, ⌘D, ⌘⌫, ⌥↑/↓).
	for _, b := range a.bindings {
		mods, key, ok := keymap.ParseStroke(b.Stroke)
		if !ok {
			continue
		}
		if cmd, isDirect := editorDirectCommands[b.ID]; isDirect {
			add(mods, key, cmd)
		} else {
			add(mods, key, editor.NoCommand)
		}
	}

	// 2. Preserve global IDE shortcuts & secondary IDEA aliases from Zed default hijacking.
	isIdea := a.cfg.KeymapPreset == "" || a.cfg.KeymapPreset == "idea"
	if isIdea {
		add(ui.Cmd, ui.KeyBracketLeft, editor.NoCommand)  // Back alias (⌘[)
		add(ui.Cmd, ui.KeyBracketRight, editor.NoCommand) // Forward alias (⌘])
		add(ui.Cmd, ui.Key2, editor.NoCommand)            // Bookmarks (⌘2)
	}
	add(ui.Cmd, ui.KeyP, editor.NoCommand)                 // Quick Open
	add(ui.Cmd, ui.KeyO, editor.NoCommand)                 // Open Folder
	add(ui.Cmd, ui.KeyE, editor.NoCommand)                 // Recent Files
	add(ui.Cmd|ui.Shift, ui.KeyE, editor.NoCommand)        // Recent Locations
	add(ui.Cmd|ui.Alt, ui.KeyF, editor.NoCommand)          // Replace Bar fallback
	add(ui.Cmd|ui.Shift, ui.KeyP, editor.NoCommand)        // Command Palette
	add(ui.Cmd|ui.Shift, ui.KeyA, editor.NoCommand)        // Find Action
	add(ui.Cmd|ui.Shift, ui.KeyR, editor.NoCommand)        // Replace in Files
	add(ui.Cmd|ui.Shift, ui.KeyS, editor.NoCommand)        // Save All
	add(ui.Alt|ui.Cmd|ui.Shift, ui.KeyT, editor.NoCommand) // Reopen Closed Tab
	add(ui.Cmd, ui.KeyMinus, editor.NoCommand)             // Fold current block
	add(ui.Cmd, ui.KeyEqual, editor.NoCommand)             // Unfold current block
	// Multi-cursor Select Next / Select All Occurrences: ⌃G / ⌃⌘G on macOS (unless VS Code's
	// GoToLine took ⌃G), Alt+J / Ctrl+Alt+Shift+J on Linux/Windows.
	nextStroke, allStroke := keymap.OccurrenceSelectionStrokes()
	if mods, key, ok := keymap.ParseStroke(nextStroke); ok {
		add(mods, key, editor.SelectNext)
	}
	if mods, key, ok := keymap.ParseStroke(allStroke); ok {
		add(mods, key, editor.SelectAllMatches)
	}

	a.editorBindingsSig = sig
	a.editorBindingsCachedGen = a.editorBindingsGen
	a.cachedEditorBindings = out
	return out
}

func (a *App) binaryFilePlaceholder(c *ui.Context, p theme.Palette, tab *editorTab) {
	ui.Column(c).Grow(1).FillWidth().Center().Gap(12).Padding(28).Children(func() {
		ui.Column(c).Width(380).Padding(20, 22).Gap(10).Center().Radius(theme.RadiusBar).
			Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
			theme.DrawIcon(c, theme.IconFile, 26, p.TextMuted)
			ui.Text(c, tabDisplayTitle(tab.doc, tab.doc.AbsPath)).FontSize(14).Bold().TextColor(p.Text)
			ui.Textf(c, "%s · %s", a.tr("二进制文件", "Binary file"), humanFileSize(tab.doc.Meta().SizeBytes)).
				FontSize(12).TextColor(p.Accent).FontFeatures("tnum")
			ui.Text(c, a.tr("该文件包含二进制内容，已跳过文本编辑器渲染以避免损坏文件。", "This file contains binary data and is not displayed in the text editor.")).
				FontSize(11.5).TextColor(p.TextMuted).TextAlign(ui.Center)
			if !deps.IsZipURI(tab.doc.AbsPath) {
				ui.Row(c).Gap(8).Margin(4, 0, 0, 0).Center().Children(func() {
					if wincPillBtn(c, p, "bin-open-ext", a.tr("外部打开", "Open Externally"), true) {
						openFileExternally(tab.doc.AbsPath)
					}
					if wincPillBtn(c, p, "bin-reveal", a.tr("在访达中显示", "Reveal in Finder"), false) {
						revealInOSFileManager(tab.doc.AbsPath)
					}
				})
			}
		})
	})
}

func (a *App) largeFileBanner(c *ui.Context, p theme.Palette, tab *editorTab) {
	ui.Row(c.Key("large-file-banner")).Height(26).FillWidth().Padding(0, 12).Gap(8).AlignItems(ui.Center).
		Background(p.Warning.Alpha(0.12)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.28)).Children(func() {
		theme.DrawIcon(c, theme.IconAlert, 12.5, p.Warning)
		ui.Textf(c, "%s (%s) · %s",
			a.tr("大文件 (>2MB)", "Large file (>2MB)"),
			humanFileSize(tab.doc.Meta().SizeBytes),
			a.tr("已关闭 LSP 以保持流畅（Cmd+Click 使用本地快速跳转）", "LSP disabled for smooth performance (Cmd+Click uses fast local jump)"),
		).FontSize(11).TextColor(p.Warning).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
	})
}

func (a *App) externalReadOnlyBanner(c *ui.Context, p theme.Palette, tab *editorTab) {
	if tab == nil || tab.doc == nil {
		return
	}
	isZip := deps.IsZipURI(tab.doc.AbsPath)
	sourceDesc := tab.doc.AbsPath
	if isZip {
		if archivePath, innerPath, ok := deps.ParseZipURI(tab.doc.AbsPath); ok {
			sourceDesc = filepath.Base(archivePath) + "!/" + innerPath
		}
	}

	ui.Row(c.Key("ext-ro-banner:"+tab.doc.AbsPath)).Height(26).Shrink(0).FillWidth().Padding(0, 12).Gap(8).
		AlignItems(ui.Center).
		Background(p.Warning.Alpha(0.09)).
		BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.24)).Children(func() {
		ui.Row(c).Height(18).Shrink(0).Padding(0, 6).Center().Radius(4).
			Background(p.Warning.Alpha(0.16)).Children(func() {
			ui.Text(c, a.tr("🔒 外部依赖（只读）", "🔒 External Library (Read-Only)")).
				FontSize(10.5).Bold().TextColor(p.Warning).SingleLine()
		})
		ui.Text(c, sourceDesc).FontSize(11).TextColor(p.TextMuted).
			Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(sourceDesc)
		if !isZip {
			btn := ui.Row(c.Key("ext-ro-reveal:"+tab.doc.AbsPath)).Height(20).Shrink(0).Padding(0, 8).Center().
				Radius(theme.RadiusRow).Background(p.Hover).BorderWidth(1).BorderColor(p.Border).
				Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
			if btn.Hovered() {
				btn.Background(p.CurrentFile)
			}
			btn.Children(func() {
				ui.Text(c, a.tr("在访达中显示", "Reveal in Finder")).FontSize(10.5).TextColor(p.Text).SingleLine()
			})
			if btn.Clicked() {
				revealInOSFileManager(tab.doc.AbsPath)
			}
		}
	})
}

func (a *App) markManifestDirtyIfApplicable(absPath string) {
	if a == nil {
		return
	}
	trimmed := strings.TrimSpace(absPath)
	if trimmed == "" || deps.IsZipURI(trimmed) {
		return
	}
	cleanPath := filepath.Clean(trimmed)
	if _, ok := deps.IsManifestFile(cleanPath); !ok {
		return
	}
	if a.manifestDirtyPaths == nil {
		a.manifestDirtyPaths = make(map[string]bool)
	}
	a.manifestDirtyPaths[cleanPath] = true
}

func (a *App) triggerManifestSync(absPath string) {
	if a == nil || a.eng == nil {
		return
	}
	trimmed := strings.TrimSpace(absPath)
	if trimmed == "" || deps.IsZipURI(trimmed) {
		return
	}
	cleanPath := filepath.Clean(trimmed)
	provID, ok := deps.IsManifestFile(cleanPath)
	if !ok {
		return
	}
	delete(a.manifestDirtyPaths, cleanPath)
	delete(a.manifestDirtyPaths, absPath)

	baseName := filepath.Base(cleanPath)
	a.statusMsg = a.tr("正在同步依赖...", "Syncing dependencies...")
	a.notifyToast(a.tr("正在同步依赖...", "Syncing dependencies..."), baseName, "info")

	a.syncDepsToolchainEnv()
	eng := a.eng
	modDir := filepath.Dir(cleanPath)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		_, err := eng.DepsSync(ctx, modDir, provID, "")

		var diskText string
		var diskLoaded bool
		if err == nil {
			if data, rErr := os.ReadFile(cleanPath); rErr == nil && !engine.IsBinaryBytes(data) {
				diskText = string(data)
				diskLoaded = true
			}
		}

		a.postUI(func() {
			a.finishManifestSyncOnUI(cleanPath, modDir, provID, baseName, diskText, diskLoaded, err)
		})
	}()
}

func canonicalManifestPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	clean := filepath.Clean(trimmed)
	if eval, err := filepath.EvalSymlinks(clean); err == nil {
		clean = filepath.Clean(eval)
	}
	return filepath.ToSlash(clean)
}

func manifestSyncAffectsModule(mod deps.ModuleDescriptor, manifestSlash, dirSlash, provID string) bool {
	if mod.ManifestPath != "" && canonicalManifestPath(mod.ManifestPath) == manifestSlash {
		return true
	}
	if provID != "" && mod.ProviderID != "" && !strings.EqualFold(mod.ProviderID, provID) {
		return false
	}
	modRoot := strings.TrimSpace(mod.RootDir)
	if modRoot == "" && mod.ManifestPath != "" {
		modRoot = filepath.Dir(mod.ManifestPath)
	}
	if modRoot == "" || dirSlash == "" {
		return false
	}
	modRootSlash := canonicalManifestPath(modRoot)
	return modRootSlash == dirSlash ||
		strings.HasPrefix(modRootSlash, dirSlash+"/") ||
		strings.HasPrefix(dirSlash, modRootSlash+"/")
}

func (a *App) refreshDepsAfterManifestSync(cleanPath, modDir, provID string) {
	if a == nil || a.eng == nil {
		return
	}
	a.ensureDepsState()
	a.refreshDepsModules(false)

	flat := flattenDepsModules(a.depsModules)
	if len(flat) == 0 {
		clear(a.depsGraphs)
		clear(a.depsErrors)
		return
	}

	validKeys := make(map[string]bool, len(flat))
	for _, mod := range flat {
		if key := depsModuleKey(mod); key != "" {
			validKeys[key] = true
		}
	}
	for key := range a.depsGraphs {
		if !validKeys[key] {
			delete(a.depsGraphs, key)
			delete(a.depsErrors, key)
		}
	}

	manifestSlash := canonicalManifestPath(cleanPath)
	dirSlash := canonicalManifestPath(modDir)
	reloaded := 0
	for _, mod := range flat {
		if manifestSyncAffectsModule(mod, manifestSlash, dirSlash, provID) {
			a.loadDepsGraphAsync(mod)
			reloaded++
		}
	}
	if reloaded == 0 {
		a.refreshDepsModules(true)
	}
}

func (a *App) finishManifestSyncOnUI(cleanPath, modDir, provID, baseName, diskText string, diskLoaded bool, syncErr error) {
	if a == nil {
		return
	}
	a.extLibsLoaded = false
	if syncErr != nil {
		a.statusMsg = a.tr("依赖同步失败: ", "Dependency sync failed: ") + syncErr.Error()
		a.notifyToast(
			a.tr("依赖同步失败", "Dependency Sync Failed"),
			fmt.Sprintf("%s: %v", baseName, syncErr),
			"error",
		)
		return
	}
	if tab, exists := a.tabs[cleanPath]; exists && tab != nil && tab.doc != nil && tab.doc.Buffer != nil && !a.sourceLocked(cleanPath) && !tab.doc.Meta().BinaryFile && !tab.doc.Buffer.Modified() {
		if diskLoaded {
			normDisk := strings.ReplaceAll(diskText, "\r\n", "\n")
			if normDisk != tab.doc.Buffer.String() {
				tab.doc.Buffer.EditRemote(editor.Edit{Start: 0, End: tab.doc.Buffer.Len(), Text: diskText})
				tab.doc.Buffer.MarkSaved()
				if tab.doc.Original != nil {
					tab.doc.Original.Reset(diskText)
				}
				if a.eng != nil {
					a.eng.SyncDocument(tab.doc)
				}
			}
		}
		tab.lastVersion = tab.doc.Buffer.Version()
		a.cancelPendingNavIfDocVersionChanged(tab.doc, tab.lastVersion)
	}
	a.refreshDepsAfterManifestSync(cleanPath, modDir, provID)
	a.statusMsg = a.tr("依赖同步完成: ", "Dependencies synced: ") + baseName
	a.notifyToast(
		a.tr("依赖同步完成", "Dependencies Synced"),
		baseName,
		"success",
	)
}

func (a *App) manifestSyncBanner(c *ui.Context, p theme.Palette, tab *editorTab) {
	if tab == nil || tab.doc == nil {
		return
	}
	absPath := tab.doc.AbsPath
	msg := fmt.Sprintf("%s (%s)", a.tr("依赖清单已变更", "Dependency manifest changed"), filepath.Base(absPath))

	ui.Row(c.Key("manifest-sync-banner:"+absPath)).Height(28).Shrink(0).FillWidth().Padding(0, 12).Gap(8).
		AlignItems(ui.Center).
		Background(p.Accent.Alpha(0.11)).
		BorderWidth(0, 0, 1, 0).BorderColor(p.Accent.Alpha(0.28)).Children(func() {
		theme.DrawIcon(c, theme.IconRefresh, 12.5, p.Accent)
		ui.Text(c, msg).FontSize(11.5).Bold().TextColor(p.Accent).
			Grow(1).MinWidth(0).SingleLine().Ellipsis("…")

		syncBtn := ui.Row(c.Key("manifest-sync-run:"+absPath)).Height(22).Shrink(0).Padding(0, 10).Gap(4).Center().
			Radius(theme.RadiusRow).Background(p.AccentFill).
			Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
		if syncBtn.Hovered() {
			syncBtn.Background(p.Accent)
		}
		syncBtn.Children(func() {
			ui.Text(c, a.tr("同步 / Reload", "Sync / Reload")).FontSize(11).Bold().TextColor(p.OnAccent).SingleLine()
		})
		if syncBtn.Clicked() {
			a.triggerManifestSync(absPath)
		}

		dismissBtn := ui.Row(c.Key("manifest-sync-dismiss:"+absPath)).Height(22).Shrink(0).Padding(0, 8).Center().
			Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
		if dismissBtn.Hovered() {
			dismissBtn.Background(p.Hover)
		}
		dismissBtn.Children(func() {
			ui.Text(c, a.tr("忽略", "Dismiss")).FontSize(11).TextColor(p.TextMuted).SingleLine()
		})
		if dismissBtn.Clicked() {
			delete(a.manifestDirtyPaths, absPath)
		}
	})
}

func (a *App) editorPane(c *ui.Context, p theme.Palette, tab *editorTab) {
	var dbg *dap.Snapshot
	if a.eng != nil {
		dbg, _ = a.eng.DebugState(context.Background())
	}
	a.editorPaneWithDebug(c, p, tab, dbg)
}

func (a *App) editorPaneWithDebug(c *ui.Context, p theme.Palette, tab *editorTab, dbg *dap.Snapshot) {
	if tab.doc.Meta().BinaryFile {
		a.binaryFilePlaceholder(c, p, tab)
		return
	}

	a.loadHeadDiffBase(tab)
	st := tab.editor
	a.applyEditorSettingsForTab(st, p, tab)
	st.ReadOnly = tab.doc.ExternalReadOnly || a.eng.EditorFileOwned(tab.doc.AbsPath)

	edDiags := a.eng.EditorDiagnostics(tab.doc)
	bufVer := tab.doc.Buffer.Version()
	if !tab.appliedDiagsInit || tab.appliedDiagsVer != bufVer || !slices.Equal(tab.appliedDiags, edDiags) {
		st.SetDiagnostics(bufVer, edDiags)
		tab.appliedDiags = slices.Clone(edDiags)
		tab.appliedDiagsVer = bufVer
		tab.appliedDiagsInit = true
	}

	// Render enabled normal breakpoints using Delve's solid red gutter mark; disabled,
	// globally muted, logpoints, AI badges, and breakpoint context menus are overlaid
	// in renderBreakpointGutterOverlays.
	bps := a.eng.BreakpointsForFile(tab.doc.AbsPath)
	bpMuted := a.eng.BreakpointsMuted()
	marks := make([]editor.GutterMark, 0, len(bps)+2)
	for _, bp := range bps {
		if !bpMuted && bp.IsEnabled() && bp.LogMessage == "" {
			marks = append(marks, editor.GutterMark{Line: bp.Line - 1, Color: p.Error})
		}
	}
	for _, bmLn := range a.bookmarksForFile(tab.doc.AbsPath) {
		marks = append(marks, editor.GutterMark{Line: bmLn - 1, Color: p.Accent})
	}

	var bgs []editor.LineBackground
	var dbgInlays []editor.Inlay
	if dbg != nil && dbg.State == "paused" &&
		dbg.CurrentPath == tab.doc.AbsPath && dbg.CurrentLine > 0 {
		line0 := dbg.CurrentLine - 1
		marks = append(marks, editor.GutterMark{Line: line0, Color: p.Warning})
		bgs = append(bgs, editor.LineBackground{
			First: line0,
			Last:  line0,
			Color: p.Warning.Alpha(0.18),
		})
		if a.cfg.InlineDebugVars && len(dbg.Variables) > 0 {
			dbgInlays = buildInlineDebugInlays(tab, dbg)
		} else {
			tab.inlineDbgCacheKey = ""
			tab.inlineDbgLines = nil
		}
	} else {
		tab.inlineDbgCacheKey = ""
		tab.inlineDbgLines = nil
	}
	// Subtle lavender line highlights for unreviewed AI-edited lines
	for _, span := range a.eng.AgentEditedLineRanges(tab.doc.AbsPath) {
		bgs = append(bgs, editor.LineBackground{
			First: span[0],
			Last:  span[1],
			Color: p.AIViolet.Alpha(0.11),
		})
	}
	// Go test -coverprofile line coverage shading when toggled on
	if a.testShowCovOverlay {
		if rep := a.eng.LastTestReport(); rep != nil && len(rep.Coverage) > 0 {
			relSlash := filepath.ToSlash(tab.doc.RelPath)
			for fKey, lineMap := range rep.Coverage {
				if fKey == relSlash || strings.HasSuffix(filepath.ToSlash(fKey), "/"+relSlash) {
					for ln, cov := range lineMap {
						if ln <= 0 {
							continue
						}
						col := p.Error.Alpha(0.10)
						if cov {
							col = p.GitAdd.Alpha(0.10)
						}
						bgs = append(bgs, editor.LineBackground{First: ln - 1, Last: ln - 1, Color: col})
					}
					break
				}
			}
		}
	}
	st.GutterMarks = marks
	st.LineBackgrounds = bgs

	// Drop stale document highlights immediately when the buffer version advances.
	if tab.docHighlightKey != "" {
		verPrefix := fmt.Sprintf("%s:%d:", tab.doc.AbsPath, tab.doc.Buffer.Version())
		if !strings.HasPrefix(tab.docHighlightKey, verPrefix) {
			tab.docHighlights = nil
			tab.docHighlightKey = ""
		}
	}
	st.TextBackgrounds = buildDocumentHighlightBackgrounds(tab.docHighlights, tab.doc.Buffer.Len(), p)

	pos := st.CursorPos()
	if tab.doc.ExternalReadOnly {
		a.externalReadOnlyBanner(c, p, tab)
	}
	if !tab.doc.ExternalReadOnly && a.manifestDirtyPaths[tab.doc.AbsPath] {
		a.manifestSyncBanner(c, p, tab)
	}
	if tab.doc.Meta().LargeFile {
		a.largeFileBanner(c, p, tab)
	}
	// Passenger AI-Native Edit Review Banner when an MCP Agent modified this file!
	review, pendingReview := a.eng.PendingAgentReview(tab.doc.AbsPath)
	if pendingReview {
		a.aiEditReviewBanner(c, p, tab, review)
	}
	a.stickyScrollView(c, p, tab, pos.Line+1)

	// On-demand LSP CodeLens action bar (go.mod, go.work, or files with //go:generate).
	a.refreshCodeLenses(tab)
	a.codeLensActionBar(c, p, tab)

	// Keep code uninterrupted (GoLand renders green ▶ run buttons in the gutter, not above lines!)
	tab.editor.SetBlocks(nil)

	// Asynchronous LSP Inlay Hints (parameter names & inferred types) when enabled
	a.refreshLSPInlayHints(tab)

	// Inline Inlays: LSP parameter/type hints + paused Delve AST multi-line values + Error Lens + InlineBlame
	var inlays []editor.Inlay
	if a.cfg.InlayHints && len(tab.lspInlays) > 0 {
		inlays = append(inlays, tab.lspInlays...)
	}
	occupiedEndOffsets := make(map[int]bool, len(dbgInlays))
	for _, inl := range dbgInlays {
		inlays = append(inlays, inl)
		occupiedEndOffsets[inl.Offset] = true
	}
	// Inline Error Lens: render highest-severity diagnostic message at the end of affected lines!
	if a.cfg.ErrorLens && len(edDiags) > 0 {
		bestByLine := make(map[int]editor.Diagnostic)
		for _, d := range edDiags {
			if d.Severity != editor.SeverityError && d.Severity != editor.SeverityWarning {
				continue
			}
			ln := tab.doc.Buffer.Pos(d.Start).Line
			prev, exists := bestByLine[ln]
			if !exists || d.Severity < prev.Severity {
				bestByLine[ln] = d
			}
		}
		diagLines := make([]int, 0, len(bestByLine))
		for ln := range bestByLine {
			diagLines = append(diagLines, ln)
		}
		slices.Sort(diagLines)
		for _, ln := range diagLines {
			d := bestByLine[ln]
			bgCol := p.Warning.Alpha(0.06)
			prefix := "   △ "
			if d.Severity == editor.SeverityError {
				bgCol = p.Error.Alpha(0.08)
				prefix = "   ⊗ "
			}
			bgs = append(bgs, editor.LineBackground{First: ln, Last: ln, Color: bgCol})
			lineEnd := tab.doc.Buffer.Offset(editor.Pos{Line: ln, Col: 1 << 20})
			if !occupiedEndOffsets[lineEnd] {
				msg := strings.TrimSpace(strings.SplitN(d.Message, "\n", 2)[0])
				inlays = append(inlays, editor.Inlay{
					Offset:   lineEnd,
					Text:     prefix + msg,
					Trailing: true,
					Ellipsis: "…",
				})
				occupiedEndOffsets[lineEnd] = true
			}
		}
		st.LineBackgrounds = bgs
	}

	var blames []git.BlameLine
	if (a.cfg.InlineBlame || a.cfg.GutterBlame) && a.gitStatus.IsRepo {
		if root, rel := a.gitRepoPathFor(tab.doc.AbsPath); root == a.activeGitRootDir() {
			blames = a.ensureBlameForFile(rel)
		}
	}

	// Inline end-of-line blame is strictly controlled by a.cfg.InlineBlame (never conflated with GutterBlame).
	if a.cfg.InlineBlame && len(blames) > 0 {
		if blPtr := lookupBlameLine(blames, pos.Line+1); blPtr != nil {
			bl := *blPtr
			lineEnd := tab.doc.Buffer.Offset(editor.Pos{Line: pos.Line, Col: 1 << 20})
			if !occupiedEndOffsets[lineEnd] {
				txt := fmt.Sprintf("   %s, %s · %s", bl.Author, bl.TimeAgo, bl.Summary)
				inlays = append(inlays, editor.Inlay{
					Offset:   lineEnd,
					Text:     txt,
					Trailing: true,
					Ellipsis: "…",
				})
			}
		}
	}
	if a.fim.active && !a.hasActiveFIMGhost(tab) {
		a.fim.active = false
		a.fim.text = ""
	}
	if fimInlay := a.activeFIMGhostInlay(tab); fimInlay != nil {
		inlays = append(inlays, *fimInlay)
	}
	if !tab.appliedInlaysInit || !slices.Equal(tab.appliedInlays, inlays) {
		st.SetInlays(inlays)
		tab.appliedInlays = slices.Clone(inlays)
		tab.appliedInlaysInit = true
	}

	// Signature Help bar when editing inside a Go function call (...)
	a.signatureHelpBar(c, p, tab)

	tab.compSeenThisTick = false
	a.ensurePostfixInputHook(tab, st)
	showGutterBlame := a.cfg.GutterBlame && a.gitStatus.IsRepo && len(blames) > 0
	showMinimap := a.cfg.Minimap && tab.doc.Buffer.LineCount() <= 15000

	ui.Row(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
		// Independent Gutter Blame annotation strip (strictly controlled by a.cfg.GutterBlame).
		if showGutterBlame {
			a.editorGutterBlameView(c, p, tab, st, blames)
		}
		ui.Box(c).Grow(1).MinWidth(0).FillHeight().Children(func() {
			// Intercept Tab / Esc BEFORE editor.View when an opt-in AI FIM ghost suggestion is visible.
			if a.hasActiveFIMGhost(tab) && !tab.compOpen && !a.inlineAI.open && st.Focused() {
				if c.Shortcut(0, ui.KeyTab) {
					a.acceptFIMGhostCompletion(tab)
				} else if c.Shortcut(0, ui.KeyEscape) {
					a.clearFIMGhost()
				}
			}
			edEl := editor.View(c.Key(tab.doc.AbsPath), st).Fill()
			if b := edEl.Bounds(); b.W > 0 && b.H > 0 {
				a.lastEditorRect = b
			}
			if a.pendingFocusEditorAbs == tab.doc.AbsPath {
				edEl.Focus(ui.FocusOptions{PreventScroll: true})
				a.pendingFocusEditorAbs = ""
				a.suppressAutoFocusAbs = ""
			} else if a.suppressAutoFocusAbs != tab.doc.AbsPath {
				edEl.AutoFocus()
			}
			a.renderGoLandGutterRunnersForState(c, p, tab, st, "main")
			a.renderInterfaceGutterMarksForState(c, p, tab, st, "main")
			a.renderBreakpointGutterOverlays(c, p, tab, st, bps, "main")
			if pendingReview && a.canReviewInEditor(review) {
				a.renderInlineAIHunkControls(c, p, tab, st, "main")
			}
			if a.gutterRunMenuOpen && a.gutterRunTarget.AbsPath == tab.doc.AbsPath && a.gutterRunTarget.PaneID == "main" {
				a.renderGutterRunPopup(c, p)
			}
			if a.findBarOpen {
				a.editorFindBar(c, p, tab)
			}
			if a.inlineAI.open && a.inlineAI.absPath == tab.doc.AbsPath {
				a.inlineAIEditBar(c, p, tab)
			}
			if a.hasActiveFIMGhost(tab) {
				a.fimGhostHintPill(c, p, tab)
			}
		})
		// GPU Syntax-Colored Interactive Minimap (72px docked right strip)
		if showMinimap {
			a.editorMinimapView(c, p, tab, st, edDiags)
		}
	})

	if ver := tab.doc.Buffer.Version(); ver != tab.lastVersion {
		tab.lastVersion = ver
		a.cancelPendingNavIfDocVersionChanged(tab.doc, ver)
		if a.provisionalAbs == tab.doc.AbsPath {
			a.provisionalAbs = ""
		}
		if a.fim.active {
			a.clearFIMGhost()
		}
		if tab.docHighlightTimer != nil {
			tab.docHighlightTimer.Stop()
			tab.docHighlightTimer = nil
		}
		tab.docHighlights = nil
		tab.docHighlightKey = ""
		tab.docHighlightPendingKey = ""
		a.scheduleLSPSync(tab.doc)
		a.scheduleAIFIM(tab)
		// If completion popup just closed due to an edit (or was accepted via click in this tick),
		// try atomic Go postfix expansion first; otherwise resolve & apply LSP auto-import edits!
		if tab.compOpen && tab.compSelLabel != "" && (!tab.compSeenThisTick || ver != tab.compVer) {
			lbl, det, compVer := tab.compSelLabel, tab.compSelDetail, tab.compVer
			tab.compOpen = false
			tab.compSelLabel = ""
			tab.compSelDetail = ""
			if !a.tryApplyPostfixCompletion(tab, st, compVer, lbl, det) {
				docRef := tab.doc
				eng := a.eng
				if eng != nil {
					go func() {
						ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
						defer cancel()
						if applied, _ := eng.ApplyCompletionAutoImport(ctx, docRef, lbl, det); applied {
							a.postUI(func() {
								if a.eng != eng {
									return
								}
								a.statusMsg = "已自动导入补全依赖包"
							})
						}
					}()
				}
			}
		}
		a.refreshSignatureHelp(tab)
	} else if !tab.compSeenThisTick && tab.compOpen {
		tab.compOpen = false
	}

	pos = st.CursorPos()
	if st.Focused() {
		a.setEditingSplit(false)
	}
	if !a.editingSplit || !a.splitOpen {
		a.eng.SetActiveCursor(tab.doc.AbsPath, pos.Line+1, pos.Col+1)
	}
	a.scheduleDocumentHighlight(tab, st)
	a.scheduleInterfaceGutterMarksForPane(tab, st, "main")
}

// editorGutterBlameView renders a dedicated left-docked Git Blame annotation column
// aligned pixel-for-pixel with visible editor lines (independent of InlineBlame).
func (a *App) editorGutterBlameView(c *ui.Context, p theme.Palette, tab *editorTab, st *editor.State, blames []git.BlameLine) {
	visFirst, visLast := st.VisibleLines()
	lineCount := tab.doc.Buffer.LineCount()
	if visLast >= lineCount {
		visLast = lineCount - 1
	}
	if visFirst < 0 {
		visFirst = 0
	}
	viewH := float32(st.ViewportHeight())
	curLine0 := st.CursorPos().Line

	ui.Box(c.Key("ed-gblame:"+tab.doc.AbsPath)).Width(128).FillHeight().Shrink(0).
		Background(p.GroupBg).BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Clip().Children(func() {
		prevSHA := ""
		for ln := visFirst; ln <= visLast; ln++ {
			blPtr := lookupBlameLine(blames, ln+1)
			if blPtr == nil {
				prevSHA = ""
				continue
			}
			bl := *blPtr
			off := tab.doc.Buffer.Offset(editor.Pos{Line: ln, Col: 0})
			rect, hasRect := st.Rect(off)
			if !hasRect {
				continue
			}
			if viewH > 0 && (rect.Y+rect.H < 0 || rect.Y > viewH) {
				continue
			}
			sameGroup := bl.SHA != "" && bl.SHA == prevSHA
			prevSHA = bl.SHA

			ageCol := p.Accent
			if bl.AgeBucket == 1 {
				ageCol = p.GitAdd
			} else if bl.AgeBucket == 2 {
				ageCol = p.TextDim
			}
			row := ui.Row(c.Key(fmt.Sprintf("gb:%d", ln))).Absolute().Left(0).Right(0).
				Top(rect.Y).Height(rect.H).Padding(0, 6, 0, 4).Gap(4).AlignItems(ui.Center).
				Cursor(ui.CursorPointer)
			if ln == curLine0 {
				row.Background(p.CurrentLine)
			} else if row.Hovered() {
				row.Background(p.Hover)
			}
			if bl.Summary != "" {
				row.Label(fmt.Sprintf("%s · %s (%s): %s", bl.SHA, bl.Author, bl.TimeAgo, bl.Summary))
			}
			row.Children(func() {
				barCol := ageCol
				if sameGroup {
					barCol = ageCol.Alpha(0.35)
				}
				ui.Box(c).Width(2).Height(max(float32(10), rect.H-4)).Background(barCol)
				if !sameGroup || ln == curLine0 {
					ui.Text(c, bl.Author).FontSize(10).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					ui.Text(c, bl.TimeAgo).FontSize(9.5).TextColor(p.TextDim).SingleLine()
				}
			})
			if row.Clicked() && bl.SHA != "" {
				a.openGitLogPanel()
				a.selectGitCommit(bl.SHA)
				a.statusMsg = fmt.Sprintf("Blame %s · %s: %s", bl.SHA, bl.Author, bl.Summary)
			}
		}
	})
}

// --- GPU Syntax-Colored Interactive Minimap ---

type minimapSeg struct {
	startCol uint16
	endCol   uint16
	kind     editor.TokenKind
}

type minimapCacheEntry struct {
	buf          weak.Pointer[editor.Buffer]
	version      uint64
	langPath     string
	tokens       [][]editor.Token
	lines        map[int][]minimapSeg
	sampled      bool
	proportional bool
	maxRows      int
}

type minimapDiffCacheEntry struct {
	buf, base weak.Pointer[editor.Buffer]
	bufVer    uint64
	baseVer   uint64
	changed   map[int]byte // 'A' added, 'M' modified
}

var (
	minimapCacheMu      sync.Mutex
	minimapCacheMap     = make(map[string]*minimapCacheEntry, 16)
	minimapInFlightMap  = make(map[string]bool, 16)
	minimapDiffMap      = make(map[string]*minimapDiffCacheEntry, 16)
	minimapDiffInFlight = make(map[string]bool, 16)
)

const (
	minimapFullSourceMaxBytes          = 2 * 1024 * 1024
	minimapAsyncFullMaxLines           = 1500
	minimapAsyncFullMaxBytes           = 256 * 1024
	minimapHeadlessSyncMaxLines        = 2000
	fnvOffset64                 uint64 = 14695981039346656037
	fnvPrime64                  uint64 = 1099511628211
)

func minimapPrepareEntry(buf *editor.Buffer, absPath, langPath string, ver uint64) *minimapCacheEntry {
	key := weak.Make(buf)
	minimapCacheMu.Lock()
	entry := minimapCacheMap[absPath]
	if entry != nil && !entry.sampled && entry.buf == key && entry.version == ver && entry.langPath == langPath {
		minimapCacheMu.Unlock()
		return entry
	}
	minimapCacheMu.Unlock()

	var fullTokens [][]editor.Token
	if buf != nil && buf.Len() <= minimapFullSourceMaxBytes {
		fullTokens = tokenizeSourceLinesCached(langPath, buf.String())
	}

	entry = &minimapCacheEntry{
		buf:      key,
		version:  ver,
		langPath: langPath,
		tokens:   fullTokens,
		lines:    make(map[int][]minimapSeg, 256),
	}

	minimapCacheMu.Lock()
	if cur := minimapCacheMap[absPath]; cur != nil && !cur.sampled && cur.buf == key && cur.version == ver && cur.langPath == langPath {
		minimapCacheMu.Unlock()
		return cur
	}
	if len(minimapCacheMap) > 24 {
		clear(minimapCacheMap)
	}
	minimapCacheMap[absPath] = entry
	minimapCacheMu.Unlock()
	return entry
}

func minimapPlainSegments(raw string) []minimapSeg {
	var segs []minimapSeg
	col := 0
	runStart := -1
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch == '\t' {
			if runStart >= 0 {
				segs = append(segs, minimapSeg{startCol: uint16(runStart), endCol: uint16(col), kind: editor.TokenText})
				runStart = -1
			}
			col += 4
		} else if ch == ' ' || ch == '\r' {
			if runStart >= 0 {
				segs = append(segs, minimapSeg{startCol: uint16(runStart), endCol: uint16(col), kind: editor.TokenText})
				runStart = -1
			}
			col++
		} else {
			if runStart < 0 {
				runStart = col
			}
			col++
		}
	}
	if runStart >= 0 {
		segs = append(segs, minimapSeg{startCol: uint16(runStart), endCol: uint16(col), kind: editor.TokenText})
	}
	return segs
}

func minimapSegmentsFromTokens(raw string, toks []editor.Token) []minimapSeg {
	if len(toks) == 0 {
		return minimapPlainSegments(raw)
	}
	var segs []minimapSeg
	col := 0
	prevByte := 0
	flushRun := func(chunk string, kind editor.TokenKind) {
		runStart := -1
		for i := 0; i < len(chunk); i++ {
			ch := chunk[i]
			if ch == '\t' {
				if runStart >= 0 {
					segs = append(segs, minimapSeg{startCol: uint16(runStart), endCol: uint16(col), kind: kind})
					runStart = -1
				}
				col += 4
				continue
			}
			if ch == ' ' || ch == '\r' {
				if runStart >= 0 {
					segs = append(segs, minimapSeg{startCol: uint16(runStart), endCol: uint16(col), kind: kind})
					runStart = -1
				}
				col++
				continue
			}
			if runStart < 0 {
				runStart = col
			}
			col++
		}
		if runStart >= 0 {
			segs = append(segs, minimapSeg{startCol: uint16(runStart), endCol: uint16(col), kind: kind})
		}
	}
	for _, tk := range toks {
		end := tk.End
		if end <= prevByte {
			continue
		}
		if end > len(raw) {
			end = len(raw)
		}
		flushRun(raw[prevByte:end], tk.Kind)
		prevByte = end
		if prevByte >= len(raw) {
			break
		}
	}
	if prevByte < len(raw) {
		flushRun(raw[prevByte:], editor.TokenText)
	}
	return segs
}

func minimapSampleLines(totalLines int, proportional bool, maxRows int) []int {
	if totalLines <= 0 {
		return nil
	}
	if !proportional {
		out := make([]int, totalLines)
		for ln := 0; ln < totalLines; ln++ {
			out[ln] = ln
		}
		return out
	}
	if maxRows < 1 {
		maxRows = 1
	}
	out := make([]int, maxRows)
	for rIdx := 0; rIdx < maxRows; rIdx++ {
		ln := int((float32(rIdx) / float32(maxRows)) * float32(totalLines))
		if ln >= totalLines {
			ln = totalLines - 1
		}
		out[rIdx] = ln
	}
	return out
}

func buildMinimapCacheEntryAsync(
	bufKey weak.Pointer[editor.Buffer],
	snap editor.Snapshot,
	langPath string,
	tok editor.Tokenizer,
	ver uint64,
	sampleLines []int,
	proportional bool,
	maxRows int,
) *minimapCacheEntry {
	lineCount := snap.LineCount()
	useFull := lineCount <= minimapAsyncFullMaxLines && snap.Len() <= minimapAsyncFullMaxBytes
	var fullTokens [][]editor.Token
	if useFull {
		fullTokens = tokenizeSourceLinesCached(langPath, snap.String())
	}

	lines := make(map[int][]minimapSeg, len(sampleLines))
	var scratch []editor.Token
	if !useFull && tok != nil {
		scratch = make([]editor.Token, 0, 32)
	}
	for _, ln := range sampleLines {
		if ln < 0 || ln >= lineCount {
			continue
		}
		if _, done := lines[ln]; done {
			continue
		}
		raw := snap.Line(ln)
		if len(raw) > 160 {
			raw = raw[:160]
		}
		if strings.TrimSpace(raw) == "" {
			lines[ln] = nil
			continue
		}
		var toks []editor.Token
		if fullTokens != nil && ln < len(fullTokens) {
			toks = fullTokens[ln]
		} else if tok != nil {
			scratch, _ = tok.Tokenize(raw, 0, scratch[:0])
			toks = scratch
		}
		lines[ln] = minimapSegmentsFromTokens(raw, toks)
	}

	return &minimapCacheEntry{
		buf:          bufKey,
		version:      ver,
		langPath:     langPath,
		tokens:       fullTokens,
		lines:        lines,
		sampled:      !useFull,
		proportional: proportional,
		maxRows:      maxRows,
	}
}

func (a *App) minimapSegmentsForView(
	absPath, langPath string,
	buf *editor.Buffer,
	tok editor.Tokenizer,
	ver uint64,
	sampleLines []int,
	proportional bool,
	maxRows int,
) [][]minimapSeg {
	n := len(sampleLines)
	out := make([][]minimapSeg, n)
	if n == 0 || buf == nil {
		return out
	}
	bufKey := weak.Make(buf)

	minimapCacheMu.Lock()
	cur := minimapCacheMap[absPath]
	exact := cur != nil && cur.buf == bufKey && cur.version == ver && cur.langPath == langPath &&
		(!cur.sampled || (cur.maxRows == maxRows && cur.proportional == proportional))
	if exact {
		var missingIdx []int
		for i, ln := range sampleLines {
			if segs, ok := cur.lines[ln]; ok {
				out[i] = segs
			} else {
				missingIdx = append(missingIdx, i)
			}
		}
		fullTokens := cur.tokens
		minimapCacheMu.Unlock()
		if len(missingIdx) == 0 {
			return out
		}
		filled := make(map[int][]minimapSeg, len(missingIdx))
		for _, i := range missingIdx {
			ln := sampleLines[i]
			if segs, ok := filled[ln]; ok {
				out[i] = segs
				continue
			}
			raw := buf.Line(ln)
			if len(raw) > 160 {
				raw = raw[:160]
			}
			var segs []minimapSeg
			if strings.TrimSpace(raw) != "" {
				var toks []editor.Token
				if fullTokens != nil && ln >= 0 && ln < len(fullTokens) {
					toks = fullTokens[ln]
				} else if tok != nil {
					toks, _ = tok.Tokenize(raw, 0, nil)
				}
				segs = minimapSegmentsFromTokens(raw, toks)
			}
			filled[ln] = segs
			out[i] = segs
		}
		minimapCacheMu.Lock()
		if cur.lines == nil {
			cur.lines = filled
		} else {
			for ln, segs := range filled {
				cur.lines[ln] = segs
			}
		}
		minimapCacheMu.Unlock()
		return out
	}

	if a.isHeadless() {
		minimapCacheMu.Unlock()
		totalLines := buf.LineCount()
		if totalLines <= minimapHeadlessSyncMaxLines && buf.Len() <= minimapFullSourceMaxBytes {
			entry := minimapPrepareEntry(buf, absPath, langPath, ver)
			fullTokens := entry.tokens
			filled := make(map[int][]minimapSeg, n)
			for i, ln := range sampleLines {
				if segs, ok := filled[ln]; ok {
					out[i] = segs
					continue
				}
				raw := buf.Line(ln)
				if len(raw) > 160 {
					raw = raw[:160]
				}
				var segs []minimapSeg
				if strings.TrimSpace(raw) != "" {
					var toks []editor.Token
					if fullTokens != nil && ln >= 0 && ln < len(fullTokens) {
						toks = fullTokens[ln]
					} else if tok != nil {
						toks, _ = tok.Tokenize(raw, 0, nil)
					}
					segs = minimapSegmentsFromTokens(raw, toks)
				}
				filled[ln] = segs
				out[i] = segs
			}
			minimapCacheMu.Lock()
			for ln, segs := range filled {
				entry.lines[ln] = segs
			}
			minimapCacheMu.Unlock()
			return out
		}
		entry := buildMinimapCacheEntryAsync(bufKey, buf.Snapshot(), langPath, tok, ver, sampleLines, proportional, maxRows)
		minimapCacheMu.Lock()
		if len(minimapCacheMap) > 24 {
			clear(minimapCacheMap)
		}
		minimapCacheMap[absPath] = entry
		minimapCacheMu.Unlock()
		for i, ln := range sampleLines {
			out[i] = entry.lines[ln]
		}
		return out
	}

	// Live GUI (or testPostUIHook): never block the UI thread; render stale or
	// lightweight sampled plain bars immediately while tokenizing in background.
	var staleTokens [][]editor.Token
	var hasStale []bool
	if cur != nil && cur.buf == bufKey {
		staleTokens = cur.tokens
		hasStale = make([]bool, n)
		for i, ln := range sampleLines {
			if segs, ok := cur.lines[ln]; ok {
				out[i] = segs
				hasStale[i] = true
			}
		}
	}
	shouldSpawn := !minimapInFlightMap[absPath]
	if shouldSpawn {
		minimapInFlightMap[absPath] = true
	}
	minimapCacheMu.Unlock()

	if shouldSpawn {
		snap := buf.Snapshot()
		sampleCopy := slices.Clone(sampleLines)
		go func() {
			entry := buildMinimapCacheEntryAsync(bufKey, snap, langPath, tok, ver, sampleCopy, proportional, maxRows)
			minimapCacheMu.Lock()
			if len(minimapCacheMap) > 24 {
				clear(minimapCacheMap)
			}
			minimapCacheMap[absPath] = entry
			delete(minimapInFlightMap, absPath)
			minimapCacheMu.Unlock()
			a.postUI(func() {})
		}()
	}

	for i, ln := range sampleLines {
		if hasStale != nil && hasStale[i] {
			continue
		}
		raw := buf.Line(ln)
		if len(raw) > 160 {
			raw = raw[:160]
		}
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if staleTokens != nil && ln >= 0 && ln < len(staleTokens) {
			out[i] = minimapSegmentsFromTokens(raw, staleTokens[ln])
		} else {
			out[i] = minimapPlainSegments(raw)
		}
	}
	return out
}

func minimapTokenizeLine(buf *editor.Buffer, absPath, langPath string, tok editor.Tokenizer, ver uint64, ln int) []minimapSeg {
	entry := minimapPrepareEntry(buf, absPath, langPath, ver)
	return minimapTokenizeLineWithEntry(buf, entry, tok, ln)
}

func minimapTokenizeLineWithEntry(buf *editor.Buffer, entry *minimapCacheEntry, tok editor.Tokenizer, ln int) []minimapSeg {
	if entry != nil {
		minimapCacheMu.Lock()
		if cached, ok := entry.lines[ln]; ok {
			minimapCacheMu.Unlock()
			return cached
		}
		minimapCacheMu.Unlock()
	}

	raw := buf.Line(ln)
	if len(raw) > 160 {
		raw = raw[:160]
	}
	var segs []minimapSeg
	if strings.TrimSpace(raw) != "" {
		var toks []editor.Token
		if entry != nil && ln >= 0 && ln < len(entry.tokens) {
			toks = entry.tokens[ln]
		} else if tok != nil {
			toks, _ = tok.Tokenize(raw, 0, nil)
		}
		segs = minimapSegmentsFromTokens(raw, toks)
	}

	if entry != nil {
		minimapCacheMu.Lock()
		entry.lines[ln] = segs
		minimapCacheMu.Unlock()
	}
	return segs
}

func hashTrimmedLine(s string) uint64 {
	trimmed := strings.TrimSpace(s)
	h := fnvOffset64
	for i := 0; i < len(trimmed); i++ {
		h ^= uint64(trimmed[i])
		h *= fnvPrime64
	}
	return h
}

// Walk the rope once instead of seeking to each line separately. Only lines
// crossing a chunk boundary need assembling, including the final partial line.
func walkMinimapLines(s editor.Snapshot, visit func(int, uint64)) {
	line := 0
	var tail strings.Builder
	s.Chunks(0, s.Len(), func(chunk string) bool {
		for {
			part, rest, found := strings.Cut(chunk, "\n")
			if !found {
				tail.WriteString(part)
				return true
			}
			if tail.Len() > 0 {
				tail.WriteString(part)
				part = tail.String()
				tail.Reset()
			}
			visit(line, hashTrimmedLine(part))
			line++
			chunk = rest
		}
	})
	visit(line, hashTrimmedLine(tail.String()))
}

func computeMinimapChangedLines(current, original editor.Snapshot) map[int]byte {
	nCur := current.LineCount()
	nBase := original.LineCount()
	if nCur > 15000 || nBase > 15000 {
		return nil
	}
	baseCounts := make(map[uint64]int, nBase)
	walkMinimapLines(original, func(_ int, h uint64) { baseCounts[h]++ })
	changed := make(map[int]byte)
	walkMinimapLines(current, func(i int, h uint64) {
		if cnt := baseCounts[h]; cnt > 0 {
			baseCounts[h] = cnt - 1
		} else if nCur == nBase {
			changed[i] = 'M'
		} else {
			changed[i] = 'A'
		}
	})
	return changed
}

func minimapChangedLines(absPath string, buf, base *editor.Buffer) map[int]byte {
	if buf == nil || base == nil {
		return nil
	}
	current, original := buf.Snapshot(), base.Snapshot()
	bufKey, baseKey := weak.Make(buf), weak.Make(base)

	minimapCacheMu.Lock()
	if cur := minimapDiffMap[absPath]; cur != nil && cur.buf == bufKey && cur.base == baseKey &&
		cur.bufVer == current.Version() && cur.baseVer == original.Version() {
		res := cur.changed
		minimapCacheMu.Unlock()
		return res
	}
	minimapCacheMu.Unlock()

	changed := computeMinimapChangedLines(current, original)
	if changed == nil {
		return nil
	}

	minimapCacheMu.Lock()
	if len(minimapDiffMap) > 24 {
		clear(minimapDiffMap)
	}
	minimapDiffMap[absPath] = &minimapDiffCacheEntry{
		buf:     bufKey,
		base:    baseKey,
		bufVer:  current.Version(),
		baseVer: original.Version(),
		changed: changed,
	}
	minimapCacheMu.Unlock()
	return changed
}

func (a *App) minimapChangedLinesAsync(absPath string, buf, base *editor.Buffer) map[int]byte {
	if buf == nil || base == nil {
		return nil
	}
	if a.isHeadless() {
		return minimapChangedLines(absPath, buf, base)
	}
	current, original := buf.Snapshot(), base.Snapshot()
	if current.LineCount() > 15000 || original.LineCount() > 15000 {
		return nil
	}
	bufKey, baseKey := weak.Make(buf), weak.Make(base)
	curVer, baseVer := current.Version(), original.Version()

	minimapCacheMu.Lock()
	if cur := minimapDiffMap[absPath]; cur != nil && cur.buf == bufKey && cur.base == baseKey &&
		cur.bufVer == curVer && cur.baseVer == baseVer {
		res := cur.changed
		minimapCacheMu.Unlock()
		return res
	}
	shouldSpawn := !minimapDiffInFlight[absPath]
	if shouldSpawn {
		minimapDiffInFlight[absPath] = true
	}
	minimapCacheMu.Unlock()

	if shouldSpawn {
		go func() {
			changed := computeMinimapChangedLines(current, original)
			minimapCacheMu.Lock()
			if len(minimapDiffMap) > 24 {
				clear(minimapDiffMap)
			}
			minimapDiffMap[absPath] = &minimapDiffCacheEntry{
				buf:     bufKey,
				base:    baseKey,
				bufVer:  curVer,
				baseVer: baseVer,
				changed: changed,
			}
			delete(minimapDiffInFlight, absPath)
			minimapCacheMu.Unlock()
			a.postUI(func() {})
		}()
	}
	return nil
}

func (a *App) editorMinimapView(c *ui.Context, p theme.Palette, tab *editorTab, st *editor.State, diags []editor.Diagnostic) {
	buf := tab.doc.Buffer
	totalLines := buf.LineCount()
	if totalLines <= 0 || totalLines > 15000 {
		return
	}

	const mmWidth float32 = 96
	const pitch float32 = 3.0
	const barH float32 = 2.0

	mm := ui.Box(c.Key("ed-minimap:"+tab.doc.AbsPath)).Width(mmWidth).FillHeight().Shrink(0).
		Background(p.CardBg).BorderWidth(0, 0, 0, 1).BorderColor(p.Border).Cursor(ui.CursorPointer)

	bounds := mm.Bounds()
	availH := bounds.H
	if availH <= 0 {
		availH = float32(st.ViewportHeight())
	}
	if availH <= 0 {
		availH = 600
	}

	visFirst, visLast := st.VisibleLines()
	if visLast < visFirst {
		visLast = visFirst
	}
	visSpan := max(1, visLast-visFirst+1)
	contentFullH := float32(totalLines) * pitch
	proportional := contentFullH > availH

	lineToY := func(ln int) float32 {
		if proportional {
			return (float32(ln) / float32(totalLines)) * availH
		}
		return float32(ln) * pitch
	}
	yToLine := func(py float32) int {
		if py < 0 {
			py = 0
		}
		if bounds.H > 0 && py > bounds.H {
			py = bounds.H
		}
		var ln int
		if proportional && bounds.H > 0 {
			ln = int((py / bounds.H) * float32(totalLines))
		} else {
			ln = int(py / pitch)
		}
		if ln < 0 {
			ln = 0
		}
		if ln >= totalLines {
			ln = totalLines - 1
		}
		return ln
	}

	// Interactive click & drag-to-scrub inside Code Navigation Map!
	pressed := mm.Pressed()
	dragging := mm.Dragging()
	_, _, dragged := mm.Dragged()
	clicked := mm.Clicked()
	hovered := mm.Hovered()
	a.minimapDragging = pressed || dragging || dragged

	var hoverLine = -1
	var hoverY float32
	if (hovered || a.minimapDragging) && bounds.H > 0 {
		if _, py, ok := mm.PointerPosition(); ok {
			hoverLine = yToLine(py)
			hoverY = py
		}
	}

	if (clicked || pressed || dragging || dragged) && bounds.H > 0 {
		_, py, _ := mm.PointerPosition()
		targetLine := yToLine(py)
		scrollTarget := targetLine - visSpan/2
		if scrollTarget < 0 {
			scrollTarget = 0
		}
		if maxScroll := max(0, totalLines-visSpan); scrollTarget > maxScroll {
			scrollTarget = maxScroll
		}
		st.ScrollTo(scrollTarget)
	}

	// Context menu for quick actions on the Code Navigation Map
	mm.ContextMenu(func(m *ui.Menu) {
		if m.Item(a.tr("跳转到符号大纲", "Go to Symbol")).Trailing(a.shortcutHint(keymap.ActionFileStructure)).Chosen() {
			a.symbolPickerOpen = true
			a.symbolPickerQuery = ""
			a.symbolPickerIdx = 0
		}
		if m.Item(a.tr("在侧边栏展开大纲", "Show Outline in Sidebar")).Chosen() {
			a.focusSidebar(sidebarFiles)
			a.outlineOpen = true
		}
		m.Separator()
		if m.Item(a.tr("隐藏代码导航地图", "Hide Code Navigation Map")).Chosen() {
			a.cfg.Minimap = false
			a.persistSettings()
		}
	})

	// Build pure value draw lists (zero Element/Context capture inside Draw!).
	type drawSeg struct {
		x   float32
		w   float32
		col ui.Color
	}
	type drawRow struct {
		y    float32
		segs []drawSeg
	}
	type drawTick struct {
		y   float32
		col ui.Color
	}
	type symbolLandmark struct {
		name  string
		line0 int
		y     float32
		col   ui.Color
	}

	langPath := tab.doc.RelPath
	if langPath == "" {
		langPath = tab.doc.AbsPath
	}
	_, tok := tokenizerForPath(langPath)
	ver := buf.Version()
	maxRows := min(int(availH/pitch), 420)
	if maxRows < 1 {
		maxRows = 1
	}

	sampleLines := minimapSampleLines(totalLines, proportional, maxRows)
	segList := a.minimapSegmentsForView(tab.doc.AbsPath, langPath, buf, tok, ver, sampleLines, proportional, maxRows)
	rows := make([]drawRow, 0, len(sampleLines))
	for rIdx, segs := range segList {
		if len(segs) == 0 {
			continue
		}
		ds := make([]drawSeg, 0, len(segs))
		for _, s := range segs {
			x := 7 + float32(s.startCol)*0.76
			if x >= mmWidth-8 {
				break
			}
			w := max(float32(1.5), float32(s.endCol-s.startCol)*0.76)
			if x+w > mmWidth-8 {
				w = mmWidth - 8 - x
			}
			col, _, _ := tokenColorForKind(s.kind, p)
			ds = append(ds, drawSeg{x: x, w: w, col: col.Alpha(0.50)})
		}
		if len(ds) > 0 {
			rows = append(rows, drawRow{y: float32(rIdx) * pitch, segs: ds})
		}
	}

	// Symbol landmarks (func, method, struct, interface, type, class, Markdown headings)
	syms := a.ensureTabOutline(tab)
	var landmarks []symbolLandmark
	var lastLandmarkY float32 = -100
	for _, s := range syms {
		if s.StartLine <= 0 || s.StartLine > totalLines {
			continue
		}
		switch s.Kind {
		case "fn", "mt", "st", "if", "ty", "type", "iface", "struct", "method", "class", "heading":
		default:
			continue
		}
		y := lineToY(s.StartLine - 1)
		if y < lastLandmarkY+14 {
			if len(syms) <= 12 && lastLandmarkY+14 <= availH-14 {
				y = lastLandmarkY + 14
			} else {
				continue
			}
		}
		if y > availH-14 {
			continue
		}
		lbl := strings.TrimSpace(s.Name)
		if dot := strings.LastIndex(lbl, "."); dot >= 0 && dot+1 < len(lbl) {
			lbl = lbl[dot+1:]
		}
		if len(lbl) > 13 {
			lbl = lbl[:12] + "…"
		}
		landmarks = append(landmarks, symbolLandmark{
			name:  lbl,
			line0: s.StartLine - 1,
			y:     y,
			col:   symbolTagColor(s.Kind, p),
		})
		lastLandmarkY = y
		if len(landmarks) >= 28 {
			break
		}
	}

	// Find enclosing symbol for the hovered line HUD pill (e.g. "L73 · Draft")
	hoverLabel := ""
	if hoverLine >= 0 {
		hoverLine1 := hoverLine + 1
		hoverSym := ""
		for _, s := range syms {
			if s.StartLine <= hoverLine1 && (s.EndLine >= hoverLine1 || s.EndLine == 0) {
				hoverSym = s.Name
			}
		}
		if hoverSym != "" {
			if dot := strings.LastIndex(hoverSym, "."); dot >= 0 && dot+1 < len(hoverSym) {
				hoverSym = hoverSym[dot+1:]
			}
			if len(hoverSym) > 14 {
				hoverSym = hoverSym[:13] + "…"
			}
			hoverLabel = fmt.Sprintf("L%d · %s", hoverLine1, hoverSym)
		} else {
			hoverLabel = fmt.Sprintf("L%d", hoverLine1)
		}
	}

	// Git-changed line ticks along left edge of map
	var gitTicks []drawTick
	if chMap := a.minimapChangedLinesAsync(tab.doc.AbsPath, buf, st.DiffBase); len(chMap) > 0 {
		seenBucket := make(map[int]bool, min(len(chMap), 200))
		for ln, kind := range chMap {
			y := lineToY(ln)
			bkt := int(y / 3)
			if seenBucket[bkt] {
				continue
			}
			seenBucket[bkt] = true
			col := p.GitAdd
			if kind == 'M' {
				col = p.GitMod
			}
			gitTicks = append(gitTicks, drawTick{y: y, col: col.Alpha(0.85)})
		}
	}

	// Breakpoint & Bookmark ticks along left/inner edge
	var bpTicks []drawTick
	bpMuted := a.eng.BreakpointsMuted()
	for _, bp := range a.eng.BreakpointsForFile(tab.doc.AbsPath) {
		if bp.Line <= 0 || bp.Line > totalLines {
			continue
		}
		col := p.Error
		if bpMuted || !bp.IsEnabled() {
			col = p.TextDim.Alpha(0.6)
		} else if bp.LogMessage != "" {
			col = p.Warning
		} else if bp.Source == "ai" {
			col = p.AIViolet
		}
		bpTicks = append(bpTicks, drawTick{y: lineToY(bp.Line - 1), col: col})
	}
	var bmTicks []drawTick
	for _, bmLn := range a.bookmarksForFile(tab.doc.AbsPath) {
		if bmLn <= 0 || bmLn > totalLines {
			continue
		}
		bmTicks = append(bmTicks, drawTick{y: lineToY(bmLn - 1), col: p.Accent})
	}

	// Active debug paused line marker
	var pausedY float32 = -1
	if dbg, _ := a.eng.DebugState(context.Background()); dbg != nil && dbg.State == "paused" &&
		dbg.CurrentPath == tab.doc.AbsPath && dbg.CurrentLine > 0 && dbg.CurrentLine <= totalLines {
		pausedY = lineToY(dbg.CurrentLine - 1)
	}

	// Diagnostic error/warning ticks along right edge of map
	var diagTicks []drawTick
	for _, d := range diags {
		if d.Severity != editor.SeverityError && d.Severity != editor.SeverityWarning {
			continue
		}
		ln := buf.Pos(d.Start).Line
		col := p.Warning
		if d.Severity == editor.SeverityError {
			col = p.Error
		}
		diagTicks = append(diagTicks, drawTick{y: lineToY(ln), col: col})
	}

	sliderY0 := lineToY(visFirst)
	sliderY1 := lineToY(min(totalLines, visLast+1))
	sliderH := max(float32(18), sliderY1-sliderY0)
	cursorY := lineToY(st.CursorPos().Line)
	sliderAlpha := float32(0.14)
	if hovered || a.minimapDragging {
		sliderAlpha = 0.22
	}
	sliderFill := p.Accent.Alpha(sliderAlpha)
	sliderBorder := p.Accent.Alpha(0.32)
	cursorCol := p.Accent.Alpha(0.65)
	hoverBarCol := p.Text.Alpha(0.28)
	pausedCol := p.Warning.Alpha(0.75)

	mm.Children(func() {
		canvas := ui.Box(c.Key("mm-canvas")).Fill()
		canvas.Draw(func(pt *ui.Painter, r ui.Rect) {
			if r.H <= 0 || r.W <= 0 {
				return
			}
			// 1. Translucent viewport slider box
			sy := r.Y + sliderY0
			sh := sliderH
			if sy+sh > r.Y+r.H {
				sy = max(r.Y, r.Y+r.H-sh)
			}
			sliderRect := ui.Rect{X: r.X + 1, Y: sy, W: r.W - 2, H: sh}
			pt.Fill(sliderRect, sliderFill, 3)
			pt.Stroke(sliderRect, sliderBorder, 3, 1)

			// 2. Syntax-colored micro-bars
			for _, row := range rows {
				ry := r.Y + row.y
				if ry+barH > r.Y+r.H {
					break
				}
				for _, s := range row.segs {
					pt.Fill(ui.Rect{X: r.X + s.x, Y: ry, W: s.w, H: barH}, s.col, 0.5)
				}
			}

			// 3. Subtle landmark divider tick for top-level symbols
			for _, lm := range landmarks {
				ly := r.Y + lm.y
				if ly >= r.Y && ly <= r.Y+r.H-2 {
					pt.Fill(ui.Rect{X: r.X + 5, Y: ly, W: 2, H: 8}, lm.col.Alpha(0.75), 1)
				}
			}

			// 4. Paused debug execution bar
			if pausedY >= 0 {
				py := r.Y + pausedY
				if py >= r.Y && py <= r.Y+r.H-2 {
					pt.Fill(ui.Rect{X: r.X + 2, Y: py, W: r.W - 4, H: 2.5}, pausedCol, 1)
				}
			}

			// 5. Active cursor line indicator
			cy := r.Y + cursorY
			if cy >= r.Y && cy <= r.Y+r.H-2 {
				pt.Fill(ui.Rect{X: r.X + 3, Y: cy, W: r.W - 6, H: 1.5}, cursorCol, 0.5)
			}

			// 6. Hover guide line
			if hoverLine >= 0 && hoverY >= 0 && hoverY <= r.H {
				pt.Fill(ui.Rect{X: r.X + 2, Y: r.Y + hoverY, W: r.W - 4, H: 1}, hoverBarCol, 0)
			}

			// 7. Git-changed line ticks (left edge)
			for _, gt := range gitTicks {
				gy := r.Y + gt.y
				if gy >= r.Y && gy <= r.Y+r.H-2 {
					pt.Fill(ui.Rect{X: r.X + 1, Y: gy, W: 2, H: 3}, gt.col, 0.5)
				}
			}

			// 8. Breakpoint dots & Bookmark ticks
			for _, bp := range bpTicks {
				by := r.Y + bp.y
				if by >= r.Y && by <= r.Y+r.H-4 {
					pt.Fill(ui.Rect{X: r.X + 3, Y: by - 1, W: 4, H: 4}, bp.col, 2)
				}
			}
			for _, bm := range bmTicks {
				by := r.Y + bm.y
				if by >= r.Y && by <= r.Y+r.H-3 {
					pt.Fill(ui.Rect{X: r.X + 3, Y: by, W: 3, H: 3}, bm.col, 1)
				}
			}

			// 9. Diagnostic ticks (right edge)
			for _, dt := range diagTicks {
				dy := r.Y + dt.y
				if dy >= r.Y && dy <= r.Y+r.H-2 {
					pt.Fill(ui.Rect{X: r.X + r.W - 5, Y: dy, W: 4, H: 3}, dt.col, 1)
				}
			}
		})

		// Overlay crisp clickable symbol landmark micro-tags + hover line/symbol HUD pill!
		for _, lm := range landmarks {
			item := lm
			tag := ui.Row(c.Key(fmt.Sprintf("mm-sym:%d", item.line0))).
				Absolute().Left(8).Top(max(float32(1), item.y-1)).MaxWidth(mmWidth-14).Height(13).
				Padding(0, 3).AlignItems(ui.Center).Radius(2.5).
				Background(p.CardBg.Alpha(0.84)).Cursor(ui.CursorPointer)
			if tag.Hovered() {
				tag.Background(p.Selected)
			}
			tag.Children(func() {
				ui.Text(c, item.name).FontSize(8.5).Bold().TextColor(item.col.Alpha(0.92)).SingleLine().Ellipsis("…")
			})
			if tag.Clicked() {
				a.pushHistory()
				st.GoTo(editor.Pos{Line: item.line0, Col: 0})
			}
		}

		if hoverLabel != "" {
			pillTop := hoverY - 11
			if pillTop < 4 {
				pillTop = 4
			}
			if availH > 26 && pillTop > availH-24 {
				pillTop = availH - 24
			}
			ui.Row(c.Key("mm-hover-hud")).Absolute().Left(4).Right(4).Top(pillTop).Height(18).
				Padding(0, 5).Center().Radius(4).Background(p.PopupBg.Alpha(0.96)).
				BorderWidth(1).BorderColor(p.PopupBorder).Children(func() {
				ui.Text(c, hoverLabel).FontSize(9).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
			})
		}
	})
}

func humanFileSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func openFileExternally(absPath string) {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("open", absPath).Start()
	case "linux":
		_ = exec.Command("xdg-open", absPath).Start()
	case "windows":
		_ = exec.Command("cmd", "/c", "start", "", absPath).Start()
	}
}

func isPackageMainFile(tab *editorTab) bool {
	if tab == nil || tab.doc == nil || tab.doc.LanguageID != "go" {
		return false
	}
	n := min(tab.doc.Buffer.LineCount(), 40)
	for i := 0; i < n; i++ {
		line := strings.TrimSpace(tab.doc.Buffer.Line(i))
		if line == "" || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "/*") || strings.HasPrefix(line, "*") {
			continue
		}
		if strings.HasPrefix(line, "package ") {
			fields := strings.Fields(line)
			return len(fields) >= 2 && fields[1] == "main"
		}
		return false
	}
	return false
}

type gutterRunnable struct {
	Kind    string // "main", "test", "bench"
	Name    string
	Pkg     string
	Line0   int
	AbsPath string
	PaneID  string // "main" or "split"
	MenuX   float32
	MenuY   float32
}

// collectGutterRunnables extracts all GoLand-style runnable entry points
// (func main, func Test*, func Benchmark*, func Fuzz*, func Example*) from tab.
func (a *App) collectGutterRunnables(tab *editorTab) []gutterRunnable {
	if tab == nil || tab.doc == nil || !a.cfg.TestCodeLens || tab.doc.LanguageID != "go" {
		return nil
	}
	isTestFile := strings.HasSuffix(tab.doc.RelPath, "_test.go")
	isMainFile := !isTestFile && isPackageMainFile(tab)
	if !isTestFile && !isMainFile {
		return nil
	}
	syms := a.ensureTabOutline(tab)
	_, localRel := a.gitRepoPathFor(tab.doc.AbsPath)
	pkgDir := filepath.ToSlash(filepath.Dir(filepath.ToSlash(localRel)))
	pkgPattern := "."
	if pkgDir != "." && pkgDir != "" {
		pkgPattern = "./" + pkgDir
	}

	var out []gutterRunnable
	for _, s := range syms {
		if s.Kind != "fn" {
			continue
		}
		var kind string
		switch {
		case isMainFile && s.Name == "main":
			kind = "main"
		case isTestFile && (strings.HasPrefix(s.Name, "Test") || strings.HasPrefix(s.Name, "Example") || strings.HasPrefix(s.Name, "Fuzz")):
			kind = "test"
		case isTestFile && strings.HasPrefix(s.Name, "Benchmark"):
			kind = "bench"
		default:
			continue
		}
		out = append(out, gutterRunnable{
			Kind:    kind,
			Name:    s.Name,
			Pkg:     pkgPattern,
			Line0:   max(0, s.StartLine-1),
			AbsPath: tab.doc.AbsPath,
		})
	}
	return out
}

// hasGutterRunnerAtLine reports whether the editor renders a runnable gutter ▶
// play button at 0-based line line0 in tab.
func (a *App) hasGutterRunnerAtLine(tab *editorTab, line0 int) bool {
	if tab == nil || line0 < 0 {
		return false
	}
	for _, item := range a.collectGutterRunnables(tab) {
		if item.Line0 == line0 {
			return true
		}
	}
	return false
}

// editorVisibleLineCullWindow returns a conservative [lo, hi] 0-based line
// window aligned with the current viewport so gutter overlays can skip off-screen
// items in O(1) before calling st.Rect(off).
func editorVisibleLineCullWindow(buf *editor.Buffer, st *editor.State, viewH float32) (lo, hi int, active bool) {
	if buf == nil || st == nil {
		return 0, 0, false
	}
	lineCount := buf.LineCount()
	if lineCount <= 0 {
		return 0, 0, false
	}
	visFirst, visLast := st.VisibleLines()
	if visLast < visFirst {
		return 0, 0, false
	}
	if visFirst == 0 && visLast == 0 && viewH <= 0 {
		return 0, 0, false
	}
	if visFirst < 0 {
		visFirst = 0
	}
	if visFirst >= lineCount {
		visFirst = lineCount - 1
	}
	if visLast >= lineCount {
		visLast = lineCount - 1
	}
	r0, ok0 := st.Rect(buf.Offset(editor.Pos{Line: visFirst, Col: 0}))
	if !ok0 {
		return 0, 0, false
	}
	if viewH > 0 && (r0.Y < -viewH*2 || r0.Y > viewH*2) {
		return 0, 0, false
	}
	return max(0, visFirst-2), min(lineCount-1, visLast+2), true
}

// renderGoLandGutterRunnersForState draws GoLand's signature emerald-green ▶ play buttons
// right inside any editor pane gutter (primary or right split pane) beside `func main()`
// and every `func Test/Benchmark`, using MyGo's native State.TextX() and State.Rect(offset).
func (a *App) renderGoLandGutterRunnersForState(c *ui.Context, p theme.Palette, tab *editorTab, st *editor.State, paneID string) {
	items := a.collectGutterRunnables(tab)
	if len(items) == 0 || st == nil {
		return
	}
	textX := st.TextX()
	if textX <= 0 {
		return
	}
	viewH := float32(st.ViewportHeight())
	cullLo, cullHi, cullActive := editorVisibleLineCullWindow(tab.doc.Buffer, st, viewH)

	// Index last test run status so failed/passed tests tint their gutter ▶ icon like GoLand!
	testStatus := map[string]string{}
	if rep := a.eng.LastTestReport(); rep != nil {
		for _, tc := range rep.Cases {
			testStatus[tc.Name] = tc.Status
		}
	}

	const btnSize float32 = 16
	// Place cleanly in the right gutter slot between the line number/diff bar and `func`.
	btnLeft := max(float32(2), textX-btnSize-5)

	for _, item := range items {
		r := item
		r.PaneID = paneID
		if cullActive && (r.Line0 < cullLo || r.Line0 > cullHi) {
			continue
		}
		off := tab.doc.Buffer.Offset(editor.Pos{Line: r.Line0, Col: 0})
		rect, ok := st.Rect(off)
		if !ok {
			continue
		}
		if viewH > 0 && (rect.Y+rect.H < 0 || rect.Y > viewH) {
			continue
		}
		btnTop := rect.Y + (rect.H-btnSize)/2

		icCol := ui.Hex("#59A869") // GoLand emerald run green
		if !p.Dark {
			icCol = ui.Hex("#369650")
		}
		if r.Kind == "test" {
			if testStatus[r.Name] == "fail" {
				icCol = p.Error
			}
		} else if r.Kind == "bench" {
			icCol = p.Warning
		}

		activeMenu := a.gutterRunMenuOpen && a.gutterRunTarget.AbsPath == r.AbsPath &&
			a.gutterRunTarget.Line0 == r.Line0 && a.gutterRunTarget.PaneID == paneID
		tip := fmt.Sprintf("Run / Debug '%s'", r.Name)
		btn := ui.Row(c.Key(fmt.Sprintf("gl-run:%s:%s:%d", paneID, r.Name, r.Line0))).
			Absolute().Left(btnLeft).Top(btnTop).Width(btnSize).Height(btnSize).
			Center().Radius(4).Cursor(ui.CursorPointer).KeepFocus().Label(tip)
		if activeMenu {
			btn.Background(p.CurrentFile)
		} else if btn.Hovered() {
			btn.Background(p.Hover)
		}
		btn.Children(func() {
			theme.DrawIcon(c, theme.IconPlay, 10, icCol)
		})
		if btn.Clicked() {
			if activeMenu {
				a.gutterRunMenuOpen = false
			} else {
				r.MenuX = textX - 2
				r.MenuY = rect.Y + rect.H + 3
				a.gutterRunTarget = r
				a.gutterRunMenuOpen = true
			}
		}
	}
}

type ifaceGutterPaneRange struct {
	first    int
	last     int
	bucketLo int
	bucketHi int
}

type ifaceGutterTabSched struct {
	panes      map[string]ifaceGutterPaneRange
	retryAfter time.Time
	retryTimer *time.Timer
}

var (
	ifaceGutterSchedMu       sync.Mutex
	ifaceGutterSchedMap      = make(map[weak.Pointer[editorTab]]*ifaceGutterTabSched)
	ifaceGutterDebounce      = 350 * time.Millisecond
	ifaceGutterRetryCooldown = 2 * time.Second
	ifaceGutterQueryFunc     = func(ctx context.Context, eng *engine.Engine, doc *engine.Document, firstLine0, lastLine0 int) (map[int]engine.IfaceGutterMark, error) {
		return eng.QueryInterfaceGutterMarks(ctx, doc, firstLine0, lastLine0)
	}
	ifaceGutterReadyFunc = func(a *App, doc *engine.Document) bool {
		return !a.isHeadless() && !a.winClosed.Load() && a.eng != nil && a.eng.IsLSPReadyForDoc(doc)
	}
	ifaceGutterPostUIFunc = func(a *App, fn func()) {
		a.postUI(fn)
	}
)

func ifaceGutterSchedForTab(tab *editorTab) *ifaceGutterTabSched {
	wp := weak.Make(tab)
	ifaceGutterSchedMu.Lock()
	sched := ifaceGutterSchedMap[wp]
	if sched == nil {
		sched = &ifaceGutterTabSched{
			panes: make(map[string]ifaceGutterPaneRange, 2),
		}
		ifaceGutterSchedMap[wp] = sched
		ifaceGutterSchedMu.Unlock()
		runtime.AddCleanup(tab, func(k weak.Pointer[editorTab]) {
			ifaceGutterSchedMu.Lock()
			if s := ifaceGutterSchedMap[k]; s != nil {
				if s.retryTimer != nil {
					s.retryTimer.Stop()
					s.retryTimer = nil
				}
				delete(ifaceGutterSchedMap, k)
			}
			ifaceGutterSchedMu.Unlock()
		}, wp)
		return sched
	}
	ifaceGutterSchedMu.Unlock()
	return sched
}

type ifaceLineSpan struct {
	first int
	last  int
}

func buildMergedIfacePaneSpec(ver uint64, panes map[string]ifaceGutterPaneRange) (visKey string, spans []ifaceLineSpan) {
	if len(panes) == 0 {
		return "", nil
	}
	keys := make([]string, 0, len(panes))
	for k := range panes {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var b strings.Builder
	fmt.Fprintf(&b, "%d", ver)
	raw := make([]ifaceLineSpan, 0, len(keys))
	for _, k := range keys {
		r := panes[k]
		fmt.Fprintf(&b, "|%s:%d:%d", k, r.bucketLo, r.bucketHi)
		raw = append(raw, ifaceLineSpan{first: r.first, last: r.last})
	}

	slices.SortFunc(raw, func(x, y ifaceLineSpan) int {
		if x.first != y.first {
			return x.first - y.first
		}
		return x.last - y.last
	})
	merged := make([]ifaceLineSpan, 0, len(raw))
	for _, sp := range raw {
		// Merge overlapping or nearby ranges (within 50 lines, matching the engine's
		// +-25 line padding) so a single query covers adjacent pane viewports.
		if len(merged) > 0 && sp.first <= merged[len(merged)-1].last+50 {
			if sp.last > merged[len(merged)-1].last {
				merged[len(merged)-1].last = sp.last
			}
			continue
		}
		merged = append(merged, sp)
	}
	return b.String(), merged
}

// scheduleInterfaceGutterMarks lazily schedules viewport-scoped GoLand-style ↑/↓
// interface implementation gutter queries with a 350ms debounce and 25-line coarse
// viewport buckets so 1-line scrolling never thrashes background LSP requests.
func (a *App) scheduleInterfaceGutterMarks(tab *editorTab, st *editor.State) {
	a.scheduleInterfaceGutterMarksForPane(tab, st, "main")
}

func (a *App) scheduleInterfaceGutterMarksForPane(tab *editorTab, st *editor.State, paneID string) {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || st == nil || a.eng == nil {
		return
	}
	if paneID == "" {
		paneID = "main"
	}
	sched := ifaceGutterSchedForTab(tab)
	stopRetryTimer := func() {
		ifaceGutterSchedMu.Lock()
		if sched.retryTimer != nil {
			sched.retryTimer.Stop()
			sched.retryTimer = nil
		}
		ifaceGutterSchedMu.Unlock()
	}

	if tab.doc.LanguageID != "go" || tab.doc.Meta().LargeFile || tab.doc.Meta().BinaryFile || tab.doc.Buffer.LineCount() > engine.MaxIfaceGutterFileLines {
		if tab.ifaceMarksTimer != nil {
			tab.ifaceMarksTimer.Stop()
			tab.ifaceMarksTimer = nil
		}
		if tab.ifaceMarksCancel != nil {
			tab.ifaceMarksCancel()
			tab.ifaceMarksCancel = nil
		}
		stopRetryTimer()
		clear(sched.panes)
		sched.retryAfter = time.Time{}
		tab.ifaceMarks = nil
		tab.ifaceMarksVisKey = ""
		return
	}

	ver := tab.doc.Buffer.Version()
	if tab.ifaceMarksVer != ver {
		tab.ifaceMarks = nil
		tab.ifaceMarksVisKey = ""
		sched.retryAfter = time.Time{}
		stopRetryTimer()
		if tab.ifaceMarksTimer != nil {
			tab.ifaceMarksTimer.Stop()
			tab.ifaceMarksTimer = nil
		}
		if tab.ifaceMarksCancel != nil {
			tab.ifaceMarksCancel()
			tab.ifaceMarksCancel = nil
		}
		tab.ifaceMarksVer = ver
	}

	// Keep active pane map aligned with whether primary/split panes still show this tab.
	if paneID == "main" && (!a.splitOpen || a.splitAbs != tab.doc.AbsPath) {
		delete(sched.panes, "split")
	} else if paneID == "split" && a.activeAbs != tab.doc.AbsPath {
		delete(sched.panes, "main")
	}

	visFirst, visLast := st.VisibleLines()
	if visFirst < 0 {
		visFirst = 0
	}
	if visLast < visFirst {
		visLast = visFirst
	}
	sched.panes[paneID] = ifaceGutterPaneRange{
		first:    visFirst,
		last:     visLast,
		bucketLo: visFirst / 25,
		bucketHi: visLast / 25,
	}

	visKey, querySpans := buildMergedIfacePaneSpec(ver, sched.panes)
	if visKey == "" || visKey == tab.ifaceMarksVisKey {
		return
	}
	if !ifaceGutterReadyFunc(a, tab.doc) {
		return
	}
	if !sched.retryAfter.IsZero() && time.Now().Before(sched.retryAfter) {
		return
	}
	sched.retryAfter = time.Time{}
	stopRetryTimer()

	tab.ifaceMarksVisKey = visKey
	tab.ifaceMarksSeq++
	seq := tab.ifaceMarksSeq
	if tab.ifaceMarksTimer != nil {
		tab.ifaceMarksTimer.Stop()
		tab.ifaceMarksTimer = nil
	}
	if tab.ifaceMarksCancel != nil {
		tab.ifaceMarksCancel()
		tab.ifaceMarksCancel = nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	tab.ifaceMarksCancel = cancel
	docRef := tab.doc
	eng := a.eng
	debounce := ifaceGutterDebounce
	cooldown := ifaceGutterRetryCooldown
	queryFn := ifaceGutterQueryFunc
	postUI := ifaceGutterPostUIFunc

	tab.ifaceMarksTimer = time.AfterFunc(debounce, func() {
		defer cancel()
		if ctx.Err() != nil {
			return
		}
		var (
			merged   map[int]engine.IfaceGutterMark
			firstErr error
		)
		for _, sp := range querySpans {
			if ctx.Err() != nil {
				return
			}
			qCtx, qCancel := context.WithTimeout(ctx, 5*time.Second)
			marks, err := queryFn(qCtx, eng, docRef, sp.first, sp.last)
			qCancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if len(marks) > 0 {
				if merged == nil {
					merged = make(map[int]engine.IfaceGutterMark, len(marks))
				}
				for ln, m := range marks {
					merged[ln] = m
				}
			}
		}
		postUI(a, func() {
			if tab.ifaceMarksSeq != seq {
				return
			}
			tab.ifaceMarksTimer = nil
			tab.ifaceMarksCancel = nil
			if docRef.Buffer.Version() != ver {
				return
			}
			if len(merged) > 0 {
				if tab.ifaceMarks == nil {
					tab.ifaceMarks = merged
				} else {
					for ln, m := range merged {
						tab.ifaceMarks[ln] = m
					}
				}
				tab.ifaceMarksVer = ver
			}
			if firstErr != nil {
				// Transient error (e.g. gopls warming up or RPC timeout): clear visKey so
				// we retry automatically after a short backoff instead of stalling forever.
				tab.ifaceMarksVisKey = ""
				sched.retryAfter = time.Now().Add(cooldown)
				ifaceGutterSchedMu.Lock()
				if sched.retryTimer != nil {
					sched.retryTimer.Stop()
				}
				sched.retryTimer = time.AfterFunc(cooldown, func() {
					postUI(a, func() {})
				})
				ifaceGutterSchedMu.Unlock()
				return
			}
			tab.ifaceMarksVer = ver
		})
	})
}

func ifaceMarkNavChoices(mark engine.IfaceGutterMark) []engine.NavChoice {
	if len(mark.Choices) > 0 {
		return mark.Choices
	}
	if len(mark.Targets) == 0 {
		return nil
	}
	out := make([]engine.NavChoice, len(mark.Targets))
	for i, t := range mark.Targets {
		kind := "impl"
		if mark.Direction == "up" {
			kind = "interface"
		} else if strings.HasSuffix(t.RelPath, "_test.go") || strings.HasSuffix(t.Path, "_test.go") {
			kind = "test"
		}
		out[i] = engine.NavChoice{
			Location: t,
			Kind:     kind,
		}
	}
	return out
}

func ifaceMarkPrimaryTargetLabel(mark engine.IfaceGutterMark) string {
	var loc engine.LocationInfo
	switch {
	case len(mark.Targets) > 0:
		loc = mark.Targets[0]
	case len(mark.Choices) > 0:
		loc = mark.Choices[0].Location
	default:
		return ""
	}
	prev := strings.TrimSpace(loc.Preview)
	if prev != "" {
		if strings.HasPrefix(prev, "type ") {
			fields := strings.Fields(prev)
			if len(fields) >= 2 {
				name := fields[1]
				if idx := strings.IndexByte(name, '['); idx >= 0 {
					name = name[:idx]
				}
				return name
			}
		}
		if len(prev) <= 48 && !strings.ContainsAny(prev, "\r\n") {
			return prev
		}
	}
	if loc.RelPath != "" {
		return filepath.Base(loc.RelPath)
	}
	if loc.Path != "" {
		return filepath.Base(loc.Path)
	}
	return ""
}

func (a *App) ifaceGutterTooltip(mark engine.IfaceGutterMark) string {
	n := mark.Count
	if n <= 0 {
		n = max(len(mark.Choices), len(mark.Targets))
	}
	if mark.Direction == "up" {
		first := ifaceMarkPrimaryTargetLabel(mark)
		if first != "" {
			if n > 1 {
				return fmt.Sprintf(a.tr("实现接口: %s (%d)", "Implements: %s (%d)"), first, n)
			}
			return fmt.Sprintf(a.tr("实现接口: %s", "Implements: %s"), first)
		}
		return fmt.Sprintf(a.tr("实现 %d 个接口", "Implements %d interfaces"), n)
	}
	if mark.Symbol != "" {
		return fmt.Sprintf(a.tr("被实现: %d 个类型 (%s)", "Implemented by: %d types (%s)"), n, mark.Symbol)
	}
	return fmt.Sprintf(a.tr("被实现: %d 个类型", "Implemented by: %d types"), n)
}

func (a *App) handleIfaceGutterMarkClick(mark engine.IfaceGutterMark, paneID string, btnBounds ui.Rect, left, badgeSize float32, lineRect ui.Rect) {
	choices := ifaceMarkNavChoices(mark)
	if len(choices) == 0 {
		return
	}
	if len(choices) == 1 {
		t := choices[0].Location
		a.closeNavChoices()
		a.pushHistory()
		a.navigateTo(t.Path, t.Line, t.Col)
		if mark.Direction == "up" {
			a.statusMsg = fmt.Sprintf("%s %s:%d", a.tr("直达父级接口", "Jumped to interface"), t.RelPath, t.Line)
		} else {
			a.statusMsg = fmt.Sprintf("%s %s:%d", a.tr("直达实现", "Jumped to implementation"), t.RelPath, t.Line)
		}
		return
	}

	var anchor popupAnchor
	if btnBounds.W > 0 && btnBounds.H > 0 {
		anchor = popupAnchor{
			X:       btnBounds.X + btnBounds.W + 6,
			TopY:    btnBounds.Y,
			BottomY: btnBounds.Y + btnBounds.H,
			Valid:   true,
		}
	} else {
		edRect := a.lastEditorRect
		if paneID == "split" {
			edRect = a.lastSplitEditorRect
		}
		if edRect.W > 0 && edRect.H > 0 {
			anchor = popupAnchor{
				X:       edRect.X + left + badgeSize + 6,
				TopY:    edRect.Y + lineRect.Y,
				BottomY: edRect.Y + lineRect.Y + lineRect.H,
				Valid:   true,
			}
		}
	}
	isParent := mark.Direction == "up"
	a.openNavChoices(mark.Symbol, isParent, choices, anchor)
	if isParent {
		a.statusMsg = fmt.Sprintf(a.tr("发现 %d 个父级接口", "Found %d parent interfaces"), len(choices))
	} else {
		a.statusMsg = fmt.Sprintf(a.tr("发现 %d 个接口实现", "Found %d implementations"), len(choices))
	}
}

// renderInterfaceGutterMarksForState paints visible GoLand-style ↑ (implements interface)
// and ↓ (implemented by concrete types) 15×15 gutter badges in O(visible lines) time.
func (a *App) renderInterfaceGutterMarksForState(c *ui.Context, p theme.Palette, tab *editorTab, st *editor.State, paneID string) {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || st == nil || len(tab.ifaceMarks) == 0 {
		return
	}
	if tab.ifaceMarksVer != tab.doc.Buffer.Version() {
		return
	}
	textX := st.TextX()
	if textX <= 0 {
		return
	}
	viewH := float32(st.ViewportHeight())
	lineCount := tab.doc.Buffer.LineCount()
	if lineCount <= 0 {
		return
	}

	type visibleIfaceMark struct {
		mark engine.IfaceGutterMark
		rect ui.Rect
	}

	isRenderable := func(m engine.IfaceGutterMark) bool {
		if m.Direction != "up" && m.Direction != "down" {
			return false
		}
		return m.Count > 0 || len(m.Targets) > 0 || len(m.Choices) > 0
	}

	var visible []visibleIfaceMark
	visFirst, visLast := st.VisibleLines()
	if visFirst < 0 {
		visFirst = 0
	}
	if visLast >= lineCount {
		visLast = lineCount - 1
	}
	if visLast < visFirst {
		visLast = visFirst
	}

	// Fast O(visible lines) viewport scan when st.VisibleLines() is aligned with current scrollY.
	useViewportScan := false
	if r0, ok0 := st.Rect(tab.doc.Buffer.Offset(editor.Pos{Line: visFirst, Col: 0})); ok0 {
		if viewH <= 0 || (r0.Y >= -viewH*2 && r0.Y <= viewH*2) {
			useViewportScan = true
		}
	}

	if useViewportScan {
		lo := max(0, visFirst-2)
		hi := min(lineCount-1, visLast+2)
		for ln := lo; ln <= hi; ln++ {
			m, ok := tab.ifaceMarks[ln]
			if !ok || !isRenderable(m) {
				continue
			}
			m.Line0 = ln
			off := tab.doc.Buffer.Offset(editor.Pos{Line: ln, Col: 0})
			rect, ok := st.Rect(off)
			if !ok {
				continue
			}
			if viewH > 0 && (rect.Y+rect.H < 0 || rect.Y > viewH) {
				continue
			}
			visible = append(visible, visibleIfaceMark{mark: m, rect: rect})
		}
	} else {
		for ln, m := range tab.ifaceMarks {
			if ln < 0 || ln >= lineCount || !isRenderable(m) {
				continue
			}
			m.Line0 = ln
			off := tab.doc.Buffer.Offset(editor.Pos{Line: ln, Col: 0})
			rect, ok := st.Rect(off)
			if !ok {
				continue
			}
			if viewH > 0 && (rect.Y+rect.H < 0 || rect.Y > viewH) {
				continue
			}
			visible = append(visible, visibleIfaceMark{mark: m, rect: rect})
		}
		slices.SortFunc(visible, func(x, y visibleIfaceMark) int {
			return x.mark.Line0 - y.mark.Line0
		})
	}

	if len(visible) == 0 {
		return
	}

	var runnableLines map[int]bool
	if runnables := a.collectGutterRunnables(tab); len(runnables) > 0 {
		runnableLines = make(map[int]bool, len(runnables))
		for _, r := range runnables {
			runnableLines[r.Line0] = true
		}
	}

	const badgeSize float32 = 15
	baseLeft := max(float32(2), textX-badgeSize-5)

	for _, item := range visible {
		mark := item.mark
		rect := item.rect
		left := baseLeft
		if runnableLines[mark.Line0] {
			left = max(float32(2), baseLeft-16)
		}
		top := rect.Y + (rect.H-badgeSize)/2

		arrow := "↑"
		col := p.Accent
		if mark.Direction == "down" {
			arrow = "↓"
			col = p.AIViolet
		}
		tip := a.ifaceGutterTooltip(mark)

		btn := ui.Row(c.Key(fmt.Sprintf("iface-mark:%s:%d:%s", paneID, mark.Line0, mark.Direction))).
			Absolute().Left(left).Top(top).Width(badgeSize).Height(badgeSize).
			Center().Radius(4).Cursor(ui.CursorPointer).KeepFocus().Label(tip).Tooltip(tip)
		if btn.Hovered() {
			btn.Background(col.Alpha(0.26)).BorderWidth(1).BorderColor(col.Alpha(0.45))
		} else {
			btn.Background(col.Alpha(0.14))
		}
		btn.Children(func() {
			ui.Text(c, arrow).FontSize(10.5).Bold().TextColor(col)
		})
		if btn.Clicked() {
			a.handleIfaceGutterMarkClick(mark, paneID, btn.Bounds(), left, badgeSize, rect)
		}
	}
}

var (
	postfixInputHookMu sync.Mutex
	postfixInputHooked = make(map[weak.Pointer[editor.State]]struct{})
)

// ensurePostfixInputHook installs a one-time OnInput wrapper on st so accepting a Go
// postfix completion via Enter/Tab (including exact-suffix cases like `err.err` where
// MyGo's built-in text replacement would be a buffer no-op) expands atomically in one step.
func (a *App) ensurePostfixInputHook(tab *editorTab, st *editor.State) {
	if tab == nil || tab.doc == nil || st == nil {
		return
	}
	wp := weak.Make(st)
	postfixInputHookMu.Lock()
	if _, ok := postfixInputHooked[wp]; ok {
		postfixInputHookMu.Unlock()
		return
	}
	postfixInputHooked[wp] = struct{}{}
	postfixInputHookMu.Unlock()
	runtime.AddCleanup(st, func(k weak.Pointer[editor.State]) {
		postfixInputHookMu.Lock()
		delete(postfixInputHooked, k)
		postfixInputHookMu.Unlock()
	}, wp)

	origOnInput := st.OnInput
	st.OnInput = func(ev ui.InputEvent) bool {
		if ev.Kind == ui.InputKeyDown && ev.Mods == 0 {
			if ev.Key == ui.KeyEscape && tab.compOpen {
				tab.compOpen = false
				tab.compSelLabel = ""
				tab.compSelDetail = ""
			} else if (ev.Key == ui.KeyEnter || ev.Key == ui.KeyTab) &&
				tab.compOpen && tab.compSelLabel != "" && strings.HasPrefix(tab.compSelDetail, "postfix ·") {
				lbl, det, compVer := tab.compSelLabel, tab.compSelDetail, tab.compVer
				if a.applyPostfixCompletion(tab, st, compVer, lbl, det, true) {
					tab.compOpen = false
					tab.compSelLabel = ""
					tab.compSelDetail = ""
					st.ShowCompletions(-1, nil)
					return true
				}
			}
		}
		if origOnInput != nil {
			return origOnInput(ev)
		}
		return false
	}
}

func isASCIIWordLetters(s string) bool {
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) {
			return false
		}
	}
	return true
}

func matchesPostfixExprAtDot(buf *editor.Buffer, cand gogen.PostfixCandidate) bool {
	if buf == nil || cand.ExprStart < 0 || cand.ExprStart > cand.DotOffset || cand.DotOffset >= buf.Len() {
		return false
	}
	return buf.Slice(cand.ExprStart, cand.DotOffset) == cand.Expr &&
		buf.Slice(cand.DotOffset, cand.DotOffset+1) == "."
}

func postfixSuffixEnd(buf *editor.Buffer, dotOffset int) int {
	if buf == nil {
		return -1
	}
	n := buf.Len()
	if dotOffset < 0 || dotOffset >= n || buf.Slice(dotOffset, dotOffset+1) != "." {
		return -1
	}
	line := buf.Pos(dotOffset).Line
	lineEnd := buf.Offset(editor.Pos{Line: line, Col: 1 << 20})
	if lineEnd > n {
		lineEnd = n
	}
	rest := buf.Slice(dotOffset+1, lineEnd)
	i := 0
	for i < len(rest) && ((rest[i] >= 'a' && rest[i] <= 'z') || (rest[i] >= 'A' && rest[i] <= 'Z')) {
		i++
	}
	return dotOffset + 1 + i
}

func diffSingleSpan(before, after string) (start, oldEnd, newEnd int) {
	minLen := min(len(before), len(after))
	for start < minLen && before[start] == after[start] {
		start++
	}
	oldEnd = len(before)
	newEnd = len(after)
	for oldEnd > start && newEnd > start && before[oldEnd-1] == after[newEnd-1] {
		oldEnd--
		newEnd--
	}
	return start, oldEnd, newEnd
}

// tryApplyPostfixCompletion atomically rewrites a Go postfix expression (e.g. `save().er` ->
// `if err := save(); err != nil { ... }`), collapsing any intermediate suffix edit from MyGo's
// completion popup and grouping any required auto-import (e.g. `"fmt"` for `.print`) inside a
// single Buffer.Transact so one ⌘Z cleanly restores the pre-expansion buffer.
func (a *App) tryApplyPostfixCompletion(tab *editorTab, st *editor.State, compVer uint64, label, detail string) bool {
	return a.applyPostfixCompletion(tab, st, compVer, label, detail, false)
}

func (a *App) applyPostfixCompletion(tab *editorTab, st *editor.State, compVer uint64, label, detail string, fromInputHook bool) bool {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || st == nil || a.eng == nil {
		return false
	}
	if tab.doc.LanguageID != "go" || tab.doc.Meta().BinaryFile {
		return false
	}
	if !strings.HasPrefix(detail, "postfix ·") {
		return false
	}

	buf := tab.doc.Buffer
	curVer := buf.Version()
	curOff := st.Cursor()

	matchLive := func() (gogen.PostfixCandidate, bool) {
		for _, c := range gogen.MatchPostfix([]byte(buf.String()), curOff) {
			if c.Suffix == label && c.Detail == detail {
				return c, true
			}
		}
		return gogen.PostfixCandidate{}, false
	}

	var (
		cand gogen.PostfixCandidate
		ok   bool
	)
	if fromInputHook {
		// Re-match live directly against the current buffer text and cursor offset first
		// so typing 2+ suffix chars (e.g. `save().` -> `e` -> `r` -> `r`) always resolves
		// accurate offsets without version-delta restrictions.
		cand, ok = matchLive()
		if !ok {
			cand, ok = a.eng.LookupPostfixCandidate(tab.doc.AbsPath, compVer, label, detail)
		}
	} else {
		cand, ok = a.eng.LookupPostfixCandidate(tab.doc.AbsPath, compVer, label, detail)
		if !ok {
			cand, ok = matchLive()
		}
	}
	if !ok {
		return false
	}
	if !matchesPostfixExprAtDot(buf, cand) {
		return false
	}
	if curOff < cand.DotOffset+1 || curOff > buf.Len() {
		return false
	}
	if buf.Pos(curOff).Line != buf.Pos(cand.DotOffset).Line {
		return false
	}

	replaceEnd := curOff
	if fromInputHook {
		// On Enter/Tab in OnInput, MyGo has NOT accepted or inserted anything into buf:
		// everything before curOff was typed by the user, so NEVER call buf.Undo()!
		sel := st.Selection()
		if sel.Anchor != sel.Head {
			return false
		}
		typed := buf.Slice(cand.DotOffset+1, curOff)
		if !isASCIIWordLetters(typed) || !strings.HasPrefix(strings.ToLower(cand.Suffix), strings.ToLower(typed)) {
			return false
		}
		replaceEnd = curOff
	} else {
		switch {
		case curVer > compVer:
			// Verify MyGo actually inserted cand.Suffix at DotOffset+1 (so typing spaces or
			// unrelated characters that dismiss the popup never triggers postfix expansion).
			if curOff != cand.DotOffset+1+len(cand.Suffix) || buf.Slice(cand.DotOffset+1, curOff) != cand.Suffix {
				return false
			}
			// Only collapse a single MyGo-committed auto-inserted suffix edit (curVer == compVer+1)
			// when undoing restores a strictly shorter prefix of cand.Suffix at the same expression.
			if curVer == compVer+1 && buf.CanUndo() && buf.Undo() {
				origEnd := postfixSuffixEnd(buf, cand.DotOffset)
				if matchesPostfixExprAtDot(buf, cand) && origEnd >= cand.DotOffset+1 && origEnd < curOff && origEnd <= buf.Len() {
					typed := buf.Slice(cand.DotOffset+1, origEnd)
					if strings.HasPrefix(strings.ToLower(cand.Suffix), strings.ToLower(typed)) {
						replaceEnd = origEnd
					} else {
						buf.Redo()
					}
				} else {
					buf.Redo()
				}
			}
		case curVer == compVer:
			sel := st.Selection()
			if sel.Anchor != sel.Head {
				return false
			}
			typed := buf.Slice(cand.DotOffset+1, curOff)
			if !isASCIIWordLetters(typed) || !strings.HasPrefix(strings.ToLower(cand.Suffix), strings.ToLower(typed)) {
				return false
			}
			replaceEnd = curOff
		default:
			return false
		}
	}

	importDelta := 0
	buf.Transact(func() {
		buf.Edit(editor.Edit{
			Start: cand.ExprStart,
			End:   replaceEnd,
			Text:  cand.RenderedText,
		})
		if cand.AutoImportPkg != "" {
			beforeImp := buf.String()
			if added, err := a.eng.EnsureImportForGoFile(context.Background(), tab.doc, cand.AutoImportPkg); err == nil && added {
				afterImp := buf.String()
				impStart, impOldEnd, impNewEnd := diffSingleSpan(beforeImp, afterImp)
				if impOldEnd <= cand.ExprStart && (impStart < impOldEnd || impStart < impNewEnd) {
					oldSlice := beforeImp[impStart:impOldEnd]
					newSlice := afterImp[impStart:impNewEnd]
					// Fold EnsureImportForGoFile's remote edit into this undo transaction so
					// a single ⌘Z atomically reverts both the postfix rewrite and auto-import.
					buf.EditRemote(editor.Edit{Start: impStart, End: impNewEnd, Text: oldSlice})
					buf.Edit(editor.Edit{Start: impStart, End: impOldEnd, Text: newSlice})
					importDelta = len(newSlice) - len(oldSlice)
				} else if impOldEnd <= cand.ExprStart {
					importDelta = len(afterImp) - len(beforeImp)
				}
			}
		}
	})

	caretOff := max(0, min(cand.ExprStart+importDelta+cand.CaretDelta, buf.Len()))
	st.Select(caretOff, caretOff)
	tab.lastVersion = buf.Version()
	a.cancelPendingNavIfDocVersionChanged(tab.doc, tab.lastVersion)
	a.scheduleLSPSync(tab.doc)
	if cand.AutoImportPkg != "" && importDelta != 0 {
		a.statusMsg = fmt.Sprintf(a.tr("已展开 .%s 并自动导入 %q", "Expanded .%s and imported %q"), cand.Suffix, cand.AutoImportPkg)
	}
	return true
}

// openBreakpointsModalFor opens the View Breakpoints modal pre-selected on bp,
// loading its condition, hit condition, and logpoint message into the editors.
func (a *App) openBreakpointsModalFor(bp engine.Breakpoint) {
	a.breakpointsOpen = true
	a.bpCondKey = breakpointKey(bp)
	a.bpCondInput = bp.Condition
	a.bpHitCondInput = bp.HitCondition
	a.bpLogMsgInput = bp.LogMessage
}

func (a *App) breakpointTooltip(bp engine.Breakpoint, muted bool) string {
	var parts []string
	switch {
	case bp.LogMessage != "":
		parts = append(parts, fmt.Sprintf("Logpoint: %s", bp.LogMessage))
	case bp.Source == "ai":
		parts = append(parts, a.tr("AI 调试断点", "AI Breakpoint"))
	default:
		parts = append(parts, fmt.Sprintf(a.tr("断点 (第 %d 行)", "Breakpoint (Line %d)"), bp.Line))
	}
	if muted {
		parts = append(parts, a.tr("所有断点已静音 (Muted)", "All breakpoints muted"))
	}
	if !bp.IsEnabled() {
		parts = append(parts, a.tr("已禁用 (Disabled)", "Disabled"))
	}
	if bp.Condition != "" {
		parts = append(parts, fmt.Sprintf(a.tr("条件: %s", "Condition: %s"), bp.Condition))
	}
	if bp.HitCondition != "" {
		parts = append(parts, fmt.Sprintf(a.tr("命中次数: %s", "Hit count: %s"), bp.HitCondition))
	}
	return strings.Join(parts, " · ")
}

// renderBreakpointGutterOverlays renders interactive 16×16 gutter overlays for all
// breakpoints in the visible viewport:
//   - Logpoints (enabled & unmuted): crisp amber diamond
//   - Disabled / Muted breakpoints: hollow ring
//   - Conditional / Hit-count breakpoints: subtle ? / # micro-indicator over the red dot
//   - AI-placed breakpoints: crisp violet corner badge
//   - Right-click context menu for Enable/Disable, Logpoint conversion, Condition editing, and Removal.
func (a *App) renderBreakpointGutterOverlays(c *ui.Context, p theme.Palette, tab *editorTab, st *editor.State, bps []engine.Breakpoint, paneID string) {
	if st == nil || len(bps) == 0 || tab == nil || tab.doc == nil {
		return
	}
	viewH := float32(st.ViewportHeight())
	lineCount := tab.doc.Buffer.LineCount()
	cullLo, cullHi, cullActive := editorVisibleLineCullWindow(tab.doc.Buffer, st, viewH)
	muted := a.eng.BreakpointsMuted()

	for _, item := range bps {
		bp := item
		if bp.Line < 1 || bp.Line > lineCount {
			continue
		}
		line0 := bp.Line - 1
		if cullActive && (line0 < cullLo || line0 > cullHi) {
			continue
		}
		off := tab.doc.Buffer.Offset(editor.Pos{Line: line0, Col: 0})
		rect, ok := st.Rect(off)
		if !ok {
			continue
		}
		if viewH > 0 && (rect.Y+rect.H < 0 || rect.Y > viewH) {
			continue
		}

		hitTop := rect.Y + (rect.H-16)/2
		hitKey := fmt.Sprintf("bp-gutter:%s:%d", paneID, bp.Line)
		hit := ui.Box(c.Key(hitKey)).
			Absolute().Left(2).Top(hitTop).Width(16).Height(16).
			Cursor(ui.CursorPointer).KeepFocus().
			Tooltip(a.breakpointTooltip(bp, muted))

		baseName := filepath.Base(bp.RelPath)
		if bp.RelPath == "" {
			baseName = filepath.Base(bp.Path)
		}

		hit.ContextMenu(func(m *ui.Menu) {
			toggleLbl := a.tr("禁用断点", "Disable Breakpoint")
			if !bp.IsEnabled() {
				toggleLbl = a.tr("启用断点", "Enable Breakpoint")
			}
			if m.Item(toggleLbl).Chosen() {
				next, err := a.eng.ToggleBreakpointEnabled(bp.Path, bp.Line)
				if err != nil {
					a.statusMsg = err.Error()
				} else if next {
					a.statusMsg = fmt.Sprintf(a.tr("已启用断点 %s:%d", "Enabled breakpoint %s:%d"), baseName, bp.Line)
				} else {
					a.statusMsg = fmt.Sprintf(a.tr("已禁用断点 %s:%d", "Disabled breakpoint %s:%d"), baseName, bp.Line)
				}
			}
			if m.Item(a.tr("转为日志断点 (Logpoint)...", "Convert to Logpoint...")).Chosen() {
				bpForLog := bp
				if strings.TrimSpace(bpForLog.LogMessage) == "" {
					bpForLog.LogMessage = fmt.Sprintf("%s:%d hit", baseName, bp.Line)
				}
				a.openBreakpointsModalFor(bpForLog)
			}
			if m.Item(a.tr("编辑条件 / 命中次数...", "Edit Condition / Hit Count...")).Chosen() {
				a.openBreakpointsModalFor(bp)
			}
			m.Separator()
			if m.Item(a.tr("移除断点", "Remove Breakpoint")).Chosen() {
				_, _ = a.eng.ToggleBreakpoint(context.Background(), bp.Path, bp.Line, "", bp.Source)
				a.statusMsg = fmt.Sprintf(a.tr("移除断点 %s:%d", "Removed breakpoint %s:%d"), baseName, bp.Line)
			}
		})

		enabled := bp.IsEnabled()
		isLogpoint := bp.LogMessage != ""
		hit.Children(func() {
			switch {
			case muted || !enabled:
				ringCol := p.Error.Alpha(0.55)
				if muted {
					ringCol = p.TextDim
				} else if isLogpoint {
					ringCol = p.Warning.Alpha(0.55)
				}
				ui.Box(c).Absolute().Left(1).Top(3).Width(10).Height(10).Radius(5).
					Background(ui.Transparent).BorderWidth(1.5).BorderColor(ringCol)
			case isLogpoint:
				warnCol := p.Warning
				ui.Box(c.Key(hitKey + ":diamond")).Absolute().Left(0).Top(2).Width(12).Height(12).
					Draw(func(pt *ui.Painter, r ui.Rect) {
						cx := r.X + r.W/2
						cy := r.Y + r.H/2
						rad := float32(4.8)
						var path ui.Path
						path.MoveTo(cx, cy-rad).
							LineTo(cx+rad, cy).
							LineTo(cx, cy+rad).
							LineTo(cx-rad, cy).
							Close()
						pt.FillPath(&path, warnCol)
					})
			default:
				// Normal enabled breakpoint dot is drawn by MyGo st.GutterMarks;
				// add subtle ? / # micro-indicator for conditional or hit-count breakpoints.
				badge := ""
				if bp.Condition != "" {
					badge = "?"
				} else if bp.HitCondition != "" {
					badge = "#"
				}
				if badge != "" {
					ui.Row(c).Absolute().Left(1).Top(3).Width(10).Height(10).Center().Children(func() {
						ui.Text(c, badge).FontSize(7.5).Bold().TextColor(p.CardBg)
					})
				}
			}

			if bp.Source == "ai" {
				ui.Box(c.Key(fmt.Sprintf("ai-bp-badge:%s:%d", paneID, bp.Line))).
					Absolute().Left(9).Top(1).Width(7).Height(7).Radius(3.5).
					Background(p.AIViolet).BorderWidth(1).BorderColor(p.CardBg)
			}
		})

		if hit.Clicked() {
			_, _ = a.eng.ToggleBreakpoint(context.Background(), bp.Path, bp.Line, "", bp.Source)
			a.statusMsg = fmt.Sprintf(a.tr("移除断点 %s:%d", "Removed breakpoint %s:%d"), baseName, bp.Line)
		}
	}
}

func inlineDebugCacheKey(path string, line int, bufVer uint64, vars []dap.Variable) string {
	n := len(vars)
	if n == 0 {
		return ""
	}
	h := fnv.New64a()
	for _, v := range vars {
		_, _ = h.Write([]byte(v.Name))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write([]byte(v.Value))
		_, _ = h.Write([]byte{0})
	}
	first := vars[0]
	last := vars[n-1]
	return fmt.Sprintf("%s:%d:%d:%d:%s=%s:%s=%s:%x",
		path, line, bufVer, n, first.Name, first.Value, last.Name, last.Value, h.Sum64())
}

// buildInlineDebugInlays maps paused Delve variables onto their enclosing Go AST
// declaration/assignment lines (cached on tab so we avoid re-parsing on every frame).
func buildInlineDebugInlays(tab *editorTab, dbg *dap.Snapshot) []editor.Inlay {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || dbg == nil ||
		dbg.State != "paused" || dbg.CurrentPath != tab.doc.AbsPath ||
		dbg.CurrentLine <= 0 || len(dbg.Variables) == 0 {
		if tab != nil {
			tab.inlineDbgCacheKey = ""
			tab.inlineDbgLines = nil
		}
		return nil
	}
	key := inlineDebugCacheKey(dbg.CurrentPath, dbg.CurrentLine, tab.doc.Buffer.Version(), dbg.Variables)
	if tab.inlineDbgCacheKey != key {
		tab.inlineDbgLines = engine.MapDebugInlineVars([]byte(tab.doc.Buffer.String()), dbg.CurrentLine, dbg.Variables)
		tab.inlineDbgCacheKey = key
	}
	if len(tab.inlineDbgLines) == 0 {
		return nil
	}
	lineCount := tab.doc.Buffer.LineCount()
	out := make([]editor.Inlay, 0, len(tab.inlineDbgLines))
	for _, il := range tab.inlineDbgLines {
		if il.Line < 1 || il.Line > lineCount {
			continue
		}
		txt := engine.FormatInlineDebugLine(il.Vars)
		if txt == "" {
			continue
		}
		lineEnd := tab.doc.Buffer.Offset(editor.Pos{Line: il.Line - 1, Col: 1 << 20})
		out = append(out, editor.Inlay{
			Offset:   lineEnd,
			Text:     txt,
			Trailing: true,
			Ellipsis: "…",
		})
	}
	return out
}

func buildDocumentHighlightBackgrounds(spans []engine.HighlightSpan, bufLen int, p theme.Palette) []editor.TextBackground {
	if len(spans) == 0 || bufLen <= 0 {
		return nil
	}
	out := make([]editor.TextBackground, 0, len(spans))
	for _, sp := range spans {
		start := sp.StartOffset
		end := sp.EndOffset
		if start < 0 {
			start = 0
		}
		if end > bufLen {
			end = bufLen
		}
		if end <= start {
			continue
		}
		col := p.Accent.Alpha(0.15)
		if sp.Kind == lsp.HighlightWrite {
			col = p.Warning.Alpha(0.24)
		}
		out = append(out, editor.TextBackground{
			Start: start,
			End:   end,
			Color: col,
		})
	}
	return out
}

// scheduleDocumentHighlight debounces cursor-dwell textDocument/documentHighlight
// queries by 180ms off the UI thread and commits read/write spans via a.postUI.
func (a *App) scheduleDocumentHighlight(tab *editorTab, st *editor.State) {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || st == nil {
		return
	}
	if tab.doc.Meta().LargeFile || tab.doc.Meta().BinaryFile {
		if tab.docHighlightTimer != nil {
			tab.docHighlightTimer.Stop()
			tab.docHighlightTimer = nil
		}
		tab.docHighlights = nil
		tab.docHighlightKey = ""
		tab.docHighlightPendingKey = ""
		return
	}
	ver := tab.doc.Buffer.Version()
	verPrefix := fmt.Sprintf("%s:%d:", tab.doc.AbsPath, ver)
	if tab.docHighlightKey != "" && !strings.HasPrefix(tab.docHighlightKey, verPrefix) {
		tab.docHighlights = nil
		tab.docHighlightKey = ""
	}
	if !st.Focused() {
		return
	}
	off := st.Cursor()
	key := fmt.Sprintf("%s%d", verPrefix, off)
	if key == tab.docHighlightKey || key == tab.docHighlightPendingKey {
		return
	}
	if a.eng == nil || !a.eng.IsLSPReadyForDoc(tab.doc) {
		return
	}
	if tab.docHighlightTimer != nil {
		tab.docHighlightTimer.Stop()
	}
	tab.docHighlightSeq++
	seq := tab.docHighlightSeq
	tab.docHighlightPendingKey = key
	docRef := tab.doc
	tab.docHighlightTimer = time.AfterFunc(180*time.Millisecond, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		spans, err := a.eng.DocumentHighlightsAtOffset(ctx, docRef, off)
		a.postUI(func() {
			if tab.docHighlightSeq != seq {
				return
			}
			tab.docHighlightTimer = nil
			tab.docHighlightPendingKey = ""
			if docRef.Buffer.Version() != ver {
				tab.docHighlights = nil
				tab.docHighlightKey = ""
				return
			}
			if err == nil {
				tab.docHighlights = spans
				tab.docHighlightKey = key
			}
		})
	})
}

func normalizedSelection(st *editor.State) (int, int) {
	sel := st.Selection()
	start, end := sel.Anchor, sel.Head
	if start > end {
		start, end = end, start
	}
	return start, end
}

func spanStrictlyEncloses(sp engine.SelectionSpan, start, end int) bool {
	return sp.StartOffset <= start && sp.EndOffset >= end && (sp.StartOffset < start || sp.EndOffset > end)
}

func nextEnclosingSelectionSpan(spans []engine.SelectionSpan, start, end int) int {
	for i, sp := range spans {
		if spanStrictlyEncloses(sp, start, end) {
			return i
		}
	}
	return -1
}

// extendASTSelection expands the current editor selection along the LSP
// textDocument/selectionRange AST hierarchy, falling back immediately to
// MyGo's native editor.SelectLarger when no LSP server is available.
func (a *App) extendASTSelection(tab *editorTab, st *editor.State) {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || st == nil {
		return
	}
	ver := tab.doc.Buffer.Version()
	selStart, selEnd := normalizedSelection(st)

	// Fast synchronous cache hit on an active selection stack for this document version.
	if len(a.selRangeStack) > 0 && a.selRangeDocAbs == tab.doc.AbsPath && a.selRangeDocVer == ver {
		if a.selRangeIdx >= 0 && a.selRangeIdx < len(a.selRangeStack) {
			cur := a.selRangeStack[a.selRangeIdx]
			if selStart == cur.StartOffset && selEnd == cur.EndOffset {
				if a.selRangeIdx+1 < len(a.selRangeStack) {
					a.selRangeIdx++
					next := a.selRangeStack[a.selRangeIdx]
					st.Select(next.StartOffset, next.EndOffset)
				}
				return
			}
		} else if a.selRangeIdx == -1 && selStart == a.selRangeBaseStart && selEnd == a.selRangeBaseEnd {
			if idx := nextEnclosingSelectionSpan(a.selRangeStack, selStart, selEnd); idx >= 0 {
				a.selRangeIdx = idx
				next := a.selRangeStack[idx]
				st.Select(next.StartOffset, next.EndOffset)
				return
			}
		}
	}

	// Cache miss: clear stale stack and either fall back synchronously or query LSP async.
	a.selRangeStack = nil
	a.selRangeDocAbs = ""
	a.selRangeDocVer = 0
	a.selRangeIdx = -1

	if a.eng == nil || tab.doc.Meta().LargeFile || tab.doc.Meta().BinaryFile || !a.eng.IsLSPReadyForDoc(tab.doc) {
		st.Run(editor.SelectLarger)
		return
	}
	if a.isHeadless() {
		st.Run(editor.SelectLarger)
		return
	}

	a.selRangeSeq++
	seq := a.selRangeSeq
	docRef := tab.doc
	eng := a.eng
	cursor := st.Cursor()
	baseStart, baseEnd := selStart, selEnd
	isSplit := a.splitOpen && st == a.splitEditor

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		spans, err := eng.SelectionRangesAtOffset(ctx, docRef, cursor)
		a.postUI(func() {
			if a.eng != eng || a.selRangeSeq != seq || docRef.Buffer.Version() != ver {
				return
			}
			targetSt := tab.editor
			if isSplit && a.splitEditor != nil && a.splitAbs == docRef.AbsPath {
				targetSt = a.splitEditor
			}
			if targetSt == nil {
				return
			}
			curStart, curEnd := normalizedSelection(targetSt)
			if curStart != baseStart || curEnd != baseEnd {
				return
			}
			if err != nil || len(spans) == 0 {
				targetSt.Run(editor.SelectLarger)
				return
			}
			idx := nextEnclosingSelectionSpan(spans, baseStart, baseEnd)
			if idx < 0 {
				targetSt.Run(editor.SelectLarger)
				return
			}
			a.selRangeStack = spans
			a.selRangeDocAbs = docRef.AbsPath
			a.selRangeDocVer = ver
			a.selRangeBaseStart = baseStart
			a.selRangeBaseEnd = baseEnd
			a.selRangeIdx = idx
			targetSt.Select(spans[idx].StartOffset, spans[idx].EndOffset)
		})
	}()
}

// shrinkASTSelection steps back down the cached LSP AST selection stack,
// restoring the original caret/selection at index -1, or falls back to
// MyGo's native editor.SelectSmaller when no matching AST stack is active.
func (a *App) shrinkASTSelection(tab *editorTab, st *editor.State) {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || st == nil {
		return
	}
	ver := tab.doc.Buffer.Version()
	selStart, selEnd := normalizedSelection(st)

	if len(a.selRangeStack) > 0 && a.selRangeDocAbs == tab.doc.AbsPath && a.selRangeDocVer == ver {
		if a.selRangeIdx >= 0 && a.selRangeIdx < len(a.selRangeStack) {
			cur := a.selRangeStack[a.selRangeIdx]
			if selStart == cur.StartOffset && selEnd == cur.EndOffset {
				a.selRangeIdx--
				if a.selRangeIdx >= 0 && spanStrictlyEncloses(a.selRangeStack[a.selRangeIdx], a.selRangeBaseStart, a.selRangeBaseEnd) {
					prev := a.selRangeStack[a.selRangeIdx]
					st.Select(prev.StartOffset, prev.EndOffset)
				} else {
					a.selRangeIdx = -1
					st.Select(a.selRangeBaseStart, a.selRangeBaseEnd)
				}
				return
			}
		} else if a.selRangeIdx == -1 && selStart == a.selRangeBaseStart && selEnd == a.selRangeBaseEnd {
			if selStart != selEnd {
				st.Run(editor.SelectSmaller)
			}
			return
		}
	}

	a.selRangeStack = nil
	a.selRangeDocAbs = ""
	a.selRangeDocVer = 0
	a.selRangeIdx = -1
	st.Run(editor.SelectSmaller)
}

func snapshotContainsString(snap editor.Snapshot, needle string) bool {
	if needle == "" {
		return true
	}
	n := snap.Len()
	if n < len(needle) {
		return false
	}
	overlap := len(needle) - 1
	var tail string
	found := false
	snap.Chunks(0, n, func(chunk string) bool {
		if len(tail) > 0 {
			headLen := min(len(chunk), overlap)
			if strings.Contains(tail+chunk[:headLen], needle) {
				found = true
				return false
			}
		}
		if strings.Contains(chunk, needle) {
			found = true
			return false
		}
		if len(chunk) >= overlap {
			tail = chunk[len(chunk)-overlap:]
		} else {
			combined := tail + chunk
			if len(combined) > overlap {
				combined = combined[len(combined)-overlap:]
			}
			tail = combined
		}
		return true
	})
	return found
}

func tabSupportsCodeLens(tab *editorTab) bool {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || tab.doc.Meta().LargeFile || tab.doc.Meta().BinaryFile {
		return false
	}
	base := strings.ToLower(filepath.Base(tab.doc.AbsPath))
	if base == "go.mod" || base == "go.work" {
		return true
	}
	ver := tab.doc.Buffer.Version()
	if tab.supportsCodeLensInit && tab.supportsCodeLensVer == ver {
		return tab.supportsCodeLensVal
	}
	found := snapshotContainsString(tab.doc.Buffer.Snapshot(), "//go:generate")
	tab.supportsCodeLensVer = ver
	tab.supportsCodeLensVal = found
	tab.supportsCodeLensInit = true
	return found
}

// refreshCodeLenses lazily fetches LSP CodeLenses only for go.mod, go.work, or
// documents containing //go:generate, cached per buffer version (stored as ver+1
// so initial version 0 is distinguished from uninitialized).
func (a *App) refreshCodeLenses(tab *editorTab) {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || a.eng == nil {
		return
	}
	ver := tab.doc.Buffer.Version()
	wantVer := ver + 1
	if tab.codeLensVer == wantVer || tab.codeLensLoading {
		return
	}
	if !tabSupportsCodeLens(tab) {
		if tab.codeLensSeq > 0 {
			tab.codeLenses = nil
		}
		tab.codeLensVer = wantVer
		return
	}
	if !a.eng.IsLSPReadyForDoc(tab.doc) {
		return
	}
	tab.codeLensLoading = true
	tab.codeLensSeq++
	seq := tab.codeLensSeq
	docRef := tab.doc
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		lenses, err := eng.CodeLensesForDoc(ctx, docRef)
		a.postUI(func() {
			if a.eng != eng || tab.codeLensSeq != seq {
				return
			}
			tab.codeLensLoading = false
			if err == nil && docRef.Buffer.Version() == ver {
				tab.codeLenses = lenses
				tab.codeLensVer = wantVer
			}
		})
	}()
}

// codeLensActionBar renders a sleek 24px action pill strip above the editor when
// on-demand LSP CodeLenses (go.mod / go.work / //go:generate) are present.
func (a *App) codeLensActionBar(c *ui.Context, p theme.Palette, tab *editorTab) {
	if tab == nil || len(tab.codeLenses) == 0 {
		return
	}
	const maxPills = 6
	shown := tab.codeLenses
	extra := 0
	if len(shown) > maxPills {
		extra = len(shown) - maxPills
		shown = shown[:maxPills]
	}

	ui.Row(c.Key("codelens-bar:"+tab.doc.AbsPath)).Height(24).Shrink(0).FillWidth().
		Padding(0, 12).Gap(6).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.ScrollHorizontal(c).Grow(1).MinWidth(0).FillHeight().Gap(6).AlignItems(ui.Center).Children(func() {
			for i, item := range shown {
				lens := item
				title := strings.TrimSpace(lens.Title)
				if title == "" {
					title = strings.TrimSpace(lens.Command)
				}
				if title == "" {
					title = a.tr("执行操作", "Run Action")
				}
				label := title
				if lens.Line > 0 {
					label = fmt.Sprintf("L%d: %s", lens.Line, title)
				}
				pill := ui.Row(c.Key(fmt.Sprintf("codelens:%d:%d:%s", i, lens.Line, title))).
					Height(18).Shrink(0).Padding(0, 7).Gap(4).AlignItems(ui.Center).
					Radius(4).Background(p.Accent.Alpha(0.12)).
					BorderWidth(1).BorderColor(p.Accent.Alpha(0.24)).
					Cursor(ui.CursorPointer).Tooltip(label)
				if pill.Hovered() {
					pill.Background(p.Accent.Alpha(0.22)).BorderColor(p.Accent.Alpha(0.45))
				}
				pill.Children(func() {
					theme.DrawIcon(c, theme.IconPlay, 8.5, p.Accent)
					ui.Text(c, label).FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
				})
				if pill.Clicked() {
					a.executeCodeLensAsync(tab, lens, title)
				}
			}
			if extra > 0 {
				ui.Textf(c, "+%d", extra).FontSize(10).TextColor(p.TextDim).FontFeatures("tnum").SingleLine()
			}
		})
	})
}

func (a *App) executeCodeLensAsync(tab *editorTab, lens engine.CodeLensInfo, title string) {
	if tab == nil || tab.doc == nil || a.eng == nil {
		return
	}
	a.statusMsg = fmt.Sprintf(a.tr("正在执行 CodeLens: %s…", "Running CodeLens: %s…"), title)
	docRef := tab.doc
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := eng.ExecuteCodeLens(ctx, docRef, lens)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				a.statusMsg = fmt.Sprintf(a.tr("CodeLens 执行失败: %s", "CodeLens failed: %s"), err.Error())
				a.notifyToast(a.tr("CodeLens 执行失败", "CodeLens Failed"), title+": "+err.Error(), "error")
				return
			}
			a.statusMsg = fmt.Sprintf(a.tr("已完成 CodeLens: %s", "Completed CodeLens: %s"), title)
			a.notifyToast(a.tr("CodeLens 执行完成", "CodeLens Completed"), title, "success")
			tab.codeLensVer = 0
			a.requestFilesRefresh()
		})
	}()
}

// renderInlineAIHunkControls draws floating per-hunk [✓ 接受] [✕ 撤销] pill bars
// aligned to each AI-edited hunk inside the editor viewport (Reviewer #4).
func (a *App) renderInlineAIHunkControls(c *ui.Context, p theme.Palette, tab *editorTab, st *editor.State, paneID string) {
	if st == nil || tab == nil || tab.doc == nil {
		return
	}
	hunks := a.eng.AgentFileHunks(tab.doc.AbsPath)
	if len(hunks) == 0 {
		return
	}
	viewH := float32(st.ViewportHeight())
	lineCount := tab.doc.Buffer.LineCount()
	cullLo, cullHi, cullActive := editorVisibleLineCullWindow(tab.doc.Buffer, st, viewH)

	for _, h := range hunks {
		hunk := h
		line0 := hunk.NewStart
		if line0 < 0 {
			line0 = 0
		}
		if line0 >= lineCount {
			line0 = max(0, lineCount-1)
		}
		if cullActive && (line0 < cullLo || line0 > cullHi) {
			continue
		}
		off := tab.doc.Buffer.Offset(editor.Pos{Line: line0, Col: 0})
		rect, ok := st.Rect(off)
		if !ok {
			continue
		}
		if viewH > 0 && (rect.Y+rect.H < 0 || rect.Y > viewH) {
			continue
		}
		topY := rect.Y
		if topY < 2 {
			topY = 2
		}
		barKey := fmt.Sprintf("ai-hunk:%s:%d:%d", paneID, hunk.Index, line0)
		ui.Row(c.Key(barKey)).Absolute().Right(12).Top(topY).Height(20).Padding(0, 4).Gap(3).
			AlignItems(ui.Center).Radius(5).Background(p.PopupBg.Alpha(0.92)).
			BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.38)).Shadow(0, 3, 10, 0, ui.RGBA(0, 0, 0, 0.16)).Children(func() {
			if hunk.NewCount > 0 {
				ui.Textf(c, "+%d", hunk.NewCount).FontSize(9.5).Bold().TextColor(p.GitAdd)
			}
			if hunk.OldCount > 0 {
				ui.Textf(c, "-%d", hunk.OldCount).FontSize(9.5).Bold().TextColor(p.GitDel)
			}
			acc := ui.Row(c.Key(barKey+":acc")).Height(16).Padding(0, 5).Center().Radius(3).
				Background(p.Success.Alpha(0.18)).Cursor(ui.CursorPointer)
			if acc.Hovered() {
				acc.Background(p.Success.Alpha(0.30))
			}
			acc.Children(func() {
				ui.Text(c, a.tr("✓ 接受", "✓ Accept")).FontSize(9.5).Bold().TextColor(p.Success).SingleLine()
			})
			if acc.Clicked() {
				if err := a.eng.AcceptAgentHunk(tab.doc.AbsPath, hunk.Index); err == nil {
					a.statusMsg = fmt.Sprintf(a.tr("已接受改动块 #%d", "Accepted hunk #%d"), hunk.Index+1)
					a.requestFilesRefresh()
				}
			}

			rej := ui.Row(c.Key(barKey+":rej")).Height(16).Padding(0, 5).Center().Radius(3).
				Background(p.Error.Alpha(0.14)).Cursor(ui.CursorPointer)
			if rej.Hovered() {
				rej.Background(p.Error.Alpha(0.26))
			}
			rej.Children(func() {
				ui.Text(c, a.tr("✕ 撤销", "✕ Reject")).FontSize(9.5).Bold().TextColor(p.Error).SingleLine()
			})
			if rej.Clicked() {
				if err := a.eng.RejectAgentHunk(tab.doc.AbsPath, hunk.Index); err == nil {
					a.scheduleLSPSync(tab.doc)
					a.statusMsg = fmt.Sprintf(a.tr("已撤销改动块 #%d", "Reverted hunk #%d"), hunk.Index+1)
					a.requestFilesRefresh()
				}
			}
		})
	}
}

// renderGutterRunPopup renders GoLand's sleek inline Run/Debug action popup right beside
// the clicked gutter ▶ icon.
func (a *App) renderGutterRunPopup(c *ui.Context, p theme.Palette) {
	r := a.gutterRunTarget
	// Click-outside transparent backdrop to dismiss popup smoothly.
	dismiss := ui.Box(c.Key("gl-run-dismiss")).Absolute().Top(0).Left(0).Right(0).Bottom(0)
	if dismiss.Clicked() {
		a.gutterRunMenuOpen = false
		return
	}

	shadowA := float32(0.42)
	if !p.Dark {
		shadowA = 0.15
	}
	menuItem := func(key string, ic theme.IconSpec, icCol ui.Color, label string) bool {
		row := ui.Row(c.Key(key)).Height(28).Padding(0, 10).Gap(8).AlignItems(ui.Center).
			Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
		if row.Hovered() {
			row.Background(p.Hover)
		}
		row.Children(func() {
			theme.DrawIcon(c, ic, 11.5, icCol)
			ui.Text(c, label).FontSize(12).TextColor(p.Text)
		})
		return row.Clicked()
	}

	runGreen := ui.Hex("#59A869")
	if !p.Dark {
		runGreen = ui.Hex("#369650")
	}

	ui.Column(c.Key("gl-run-popup")).Absolute().Left(r.MenuX).Top(r.MenuY).MinWidth(232).
		Padding(4).Gap(2).Radius(theme.RadiusBar).Background(p.PopupBg).
		BorderWidth(1).BorderColor(p.PopupBorder).
		Shadow(0, 8, 24, 0, ui.RGBA(0, 0, 0, shadowA)).Children(func() {
		switch r.Kind {
		case "main":
			if menuItem("gl-act-run-main", theme.IconPlay, runGreen, fmt.Sprintf("Run 'go run %s'", r.Pkg)) {
				a.gutterRunMenuOpen = false
				a.runMainInTerminal(r.Pkg)
			}
			if menuItem("gl-act-dbg-main", theme.IconDebug, p.Accent, fmt.Sprintf("Debug '%s'", r.Pkg)) {
				a.gutterRunMenuOpen = false
				if rc := a.findMatchingRunConfig(r.Pkg, "debug"); rc != nil {
					a.debugRunConfig(*rc)
				} else {
					a.launchDebugPackage("debug", r.Pkg)
				}
			}
			ui.Box(c).FillWidth().Height(1).Margin(2, 4).Background(p.Border)
			if menuItem("gl-act-cfg-main", theme.IconGear, p.TextMuted, "Modify Run Configuration…") {
				a.gutterRunMenuOpen = false
				a.openRunConfigModal(&config.RunConfig{
					Name:    "go run " + r.Pkg,
					Mode:    "debug",
					Package: r.Pkg,
				})
			}
		case "test":
			if menuItem("gl-act-run-test", theme.IconPlay, runGreen, fmt.Sprintf("Run '%s'", r.Name)) {
				a.gutterRunMenuOpen = false
				a.runTestsFiltered(r.Pkg, "^"+r.Name+"$")
			}
			if menuItem("gl-act-dbg-test", theme.IconDebug, p.Accent, fmt.Sprintf("Debug '%s'", r.Name)) {
				a.gutterRunMenuOpen = false
				a.debugSingleTest(r.Pkg, r.Name)
			}
			if menuItem("gl-act-cov-test", theme.IconTest, p.GitAdd, fmt.Sprintf("Run '%s' with Coverage", r.Name)) {
				a.gutterRunMenuOpen = false
				a.testCoverage = true
				a.runTestsFiltered(r.Pkg, "^"+r.Name+"$")
			}
		case "bench":
			if menuItem("gl-act-prof-bench", theme.IconProfiler, p.Warning, fmt.Sprintf("Profile '%s' (CPU)", r.Name)) {
				a.gutterRunMenuOpen = false
				a.showBottom = true
				a.bottomTab = bottomProfiler
				a.runCurrentPkgProfile("cpu")
			}
			if menuItem("gl-act-run-bench", theme.IconPlay, runGreen, fmt.Sprintf("Run '%s'", r.Name)) {
				a.gutterRunMenuOpen = false
				a.runTestsFiltered(r.Pkg, "^"+r.Name+"$")
			}
		}
	})
}

func (a *App) refreshLSPInlayHints(tab *editorTab) {
	if tab == nil || tab.doc == nil || a.eng == nil || !a.cfg.InlayHints || a.isHeadless() {
		return
	}
	ver := tab.doc.Buffer.Version()
	if tab.lspInlaysVer == ver || tab.lspInlaysLoading {
		return
	}
	if !a.eng.IsLSPReadyForDoc(tab.doc) {
		return
	}
	tab.lspInlaysLoading = true
	docRef := tab.doc
	eng := a.eng
	lineCount := docRef.Buffer.LineCount()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		hints, err := eng.InlayHintsForRange(ctx, docRef, 0, min(lineCount, 400))
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			tab.lspInlaysLoading = false
			if err == nil && docRef.Buffer.Version() == ver {
				tab.lspInlays = hints
				tab.lspInlaysVer = ver
			}
		})
	}()
}

func (a *App) refreshSignatureHelp(tab *editorTab) {
	if tab == nil || tab.doc == nil || a.eng == nil || !a.eng.IsLSPReadyForDoc(tab.doc) {
		return
	}
	off := tab.editor.Cursor()
	// Check whether cursor is inside an open '(' on the current line.
	pos := tab.editor.CursorPos()
	line := tab.doc.Buffer.Line(pos.Line)
	prefix := line
	if pos.Col < len(line) {
		prefix = line[:pos.Col]
	}
	openParens := strings.Count(prefix, "(") - strings.Count(prefix, ")")
	if openParens <= 0 {
		tab.sigHelp = nil
		return
	}
	ver := tab.doc.Buffer.Version()
	if tab.sigHelpVer == ver && tab.sigHelpOff == off {
		return
	}
	tab.sigHelpVer = ver
	tab.sigHelpOff = off
	if a.isHeadless() {
		return
	}
	docRef := tab.doc
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		sh, err := eng.SignatureHelpAtOffset(ctx, docRef, off)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err == nil && docRef.Buffer.Version() == ver {
				tab.sigHelp = sh
			}
		})
	}()
}

func (a *App) signatureHelpBar(c *ui.Context, p theme.Palette, tab *editorTab) {
	if tab == nil || tab.sigHelp == nil || tab.sigHelp.Label == "" {
		return
	}
	ui.Row(c).Height(24).Padding(0, 12).Gap(8).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Text(c, "ƒ").FontSize(11).Bold().TextColor(p.Accent)
		ui.Text(c, tab.sigHelp.Label).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if tab.sigHelp.ParamCount > 0 {
			ui.Textf(c, "参数 %d/%d", tab.sigHelp.ActiveParameter+1, tab.sigHelp.ParamCount).FontSize(10.5).TextColor(p.TextDim)
		}
		if wincIconBtn(c, p, "sig-close", theme.IconClose, 18, false, false, "关闭参数提示") {
			tab.sigHelp = nil
		}
	})
}

func (a *App) splitEditorPane(c *ui.Context, p theme.Palette) {
	st := a.splitEditor
	splitTab, ok := a.tabs[a.splitAbs]
	if !ok || splitTab == nil || st == nil {
		a.splitOpen = false
		return
	}
	if !slices.Contains(a.splitOpenOrder, a.splitAbs) {
		a.splitOpenOrder = append(a.splitOpenOrder, a.splitAbs)
	}

	var bps []engine.Breakpoint
	if splitTab.surface == nil {
		freshSplitState := st.Bindings == nil
		a.loadHeadDiffBase(splitTab)
		a.applyEditorSettingsForTab(st, p, splitTab)
		st.ReadOnly = splitTab.doc.ExternalReadOnly || a.eng.EditorFileOwned(splitTab.doc.AbsPath)
		st.DiffBase = splitTab.editor.DiffBase
		splitDiags := a.eng.EditorDiagnostics(splitTab.doc)
		splitVer := splitTab.doc.Buffer.Version()
		if freshSplitState || !a.splitAppliedDiagsInit || a.splitAppliedDiagsAbs != splitTab.doc.AbsPath || a.splitAppliedDiagsVer != splitVer || !slices.Equal(a.splitAppliedDiags, splitDiags) {
			st.SetDiagnostics(splitVer, splitDiags)
			a.splitAppliedDiags = slices.Clone(splitDiags)
			a.splitAppliedDiagsVer = splitVer
			a.splitAppliedDiagsAbs = splitTab.doc.AbsPath
			a.splitAppliedDiagsInit = true
		}

		// Full parity with primary editor: breakpoints, bookmarks, paused debug marker, AI line highlights & coverage
		bps = a.eng.BreakpointsForFile(splitTab.doc.AbsPath)
		bpMuted := a.eng.BreakpointsMuted()
		marks := make([]editor.GutterMark, 0, len(bps)+2)
		for _, bp := range bps {
			if !bpMuted && bp.IsEnabled() && bp.LogMessage == "" {
				marks = append(marks, editor.GutterMark{Line: bp.Line - 1, Color: p.Error})
			}
		}
		for _, bmLn := range a.bookmarksForFile(splitTab.doc.AbsPath) {
			marks = append(marks, editor.GutterMark{Line: bmLn - 1, Color: p.Accent})
		}
		var bgs []editor.LineBackground
		if dbg, _ := a.eng.DebugState(context.Background()); dbg != nil && dbg.State == "paused" &&
			dbg.CurrentPath == splitTab.doc.AbsPath && dbg.CurrentLine > 0 {
			line0 := dbg.CurrentLine - 1
			marks = append(marks, editor.GutterMark{Line: line0, Color: p.Warning})
			bgs = append(bgs, editor.LineBackground{First: line0, Last: line0, Color: p.Warning.Alpha(0.18)})
		}
		for _, span := range a.eng.AgentEditedLineRanges(splitTab.doc.AbsPath) {
			bgs = append(bgs, editor.LineBackground{First: span[0], Last: span[1], Color: p.AIViolet.Alpha(0.11)})
		}
		st.GutterMarks = marks
		st.LineBackgrounds = bgs
		st.TextBackgrounds = buildDocumentHighlightBackgrounds(splitTab.docHighlights, splitTab.doc.Buffer.Len(), p)
	}

	ui.Column(c).Fill().BorderWidth(0, 0, 0, 1).BorderColor(p.Border).Children(func() {
		// Compact 30px Multi-Tab Strip for Right Split Pane
		ui.Row(c.Key("split-tab-bar")).Height(30).FillWidth().Padding(0, 6).Gap(4).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.ScrollHorizontal(c).Grow(1).MinWidth(0).FillHeight().Gap(3).AlignItems(ui.Center).Children(func() {
				for _, abs := range a.splitOpenOrder {
					t, exists := a.tabs[abs]
					if !exists || t == nil || t.doc == nil {
						continue
					}
					active := abs == a.splitAbs
					base := tabDisplayTitle(t.doc, abs)
					pill := ui.Row(c.Key("stab:"+abs)).Height(22).Shrink(0).Padding(0, 5, 0, 7).Gap(4).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
						Tooltip(tabTooltipPath(t.doc, abs)).
						Transition(theme.HoverTransition())
					hovered := pill.Hovered()
					if active {
						pill.Background(p.TabFill).BorderWidth(1).BorderColor(p.TabEdge)
					} else if hovered {
						pill.Background(p.Hover)
					}
					var closed bool
					pill.Children(func() {
						theme.DrawFileIcon(c, base, p)
						lbl := ui.Text(c, base).FontSize(11).SingleLine()
						if active {
							lbl.Bold().TextColor(p.Text)
						} else {
							lbl.TextColor(p.TextMuted)
						}
						if t.doc.ExternalReadOnly {
							ui.Text(c, "🔒").FontSize(9.5).TextColor(p.TextDim).Shrink(0)
						}
						dirty := t.modified()
						cBtn := ui.Row(c.Key("stab-close:" + abs)).Width(14).Height(14).Center().Radius(3)
						if cBtn.Hovered() {
							cBtn.Background(p.Hover)
						}
						cBtn.Children(func() {
							if dirty && !hovered && !cBtn.Hovered() {
								ui.Box(c).Width(5).Height(5).Radius(3).Background(p.Accent)
							} else if active || hovered || cBtn.Hovered() {
								col := p.TextMuted
								if cBtn.Hovered() {
									col = p.Text
								}
								theme.DrawIcon(c, theme.IconClose, 8.5, col)
							}
						})
						if cBtn.Clicked() {
							closed = true
						}
					})
					if closed {
						a.closeSplitTab(abs)
						return
					}
					if pill.Clicked() {
						a.openInSplit(abs)
						a.editingSplit = true
						a.syncEditingTarget()
						return
					}
				}
			})

			if a.activeAbs != "" && !slices.Contains(a.splitOpenOrder, a.activeAbs) {
				if wincIconBtn(c, p, "split-add-cur", theme.IconPlus, 20, false, false, a.tr("将当前文件加入右侧分屏", "Add active file to split pane")) {
					a.openInSplit(a.activeAbs)
				}
			}
			if wincIconBtn(c, p, "split-swap", theme.IconLocate, 20, false, false, a.tr("切为主编辑区标签", "Open in primary editor")) {
				a.openFileTab(splitTab.doc.AbsPath)
			}
			if wincIconBtn(c, p, "split-close", theme.IconClose, 20, false, false, fmt.Sprintf(a.tr("关闭右侧分屏 (%s)", "Close split pane (%s)"), keymap.DisplayStroke("⌘\\"))) {
				a.toggleSplitPane()
			}
		})

		if splitTab.surface != nil {
			a.fileEditorPane(c, p, splitTab, 1)
			return
		}
		if splitTab.doc.Meta().BinaryFile {
			a.binaryFilePlaceholder(c, p, splitTab)
			return
		}
		if splitTab.doc.ExternalReadOnly {
			a.externalReadOnlyBanner(c, p, splitTab)
		}
		if splitTab.doc.Meta().LargeFile {
			a.largeFileBanner(c, p, splitTab)
		}
		if splitTab.doc.AbsPath != a.activeAbs {
			splitTab.compSeenThisTick = false
		}
		a.ensurePostfixInputHook(splitTab, st)
		ui.Box(c).Grow(1).FillWidth().Children(func() {
			splitEdEl := editor.View(c.Key("split:"+splitTab.doc.AbsPath), st).Fill()
			if b := splitEdEl.Bounds(); b.W > 0 && b.H > 0 {
				a.lastSplitEditorRect = b
			}
			a.renderGoLandGutterRunnersForState(c, p, splitTab, st, "split")
			a.renderInterfaceGutterMarksForState(c, p, splitTab, st, "split")
			a.renderBreakpointGutterOverlays(c, p, splitTab, st, bps, "split")
			if a.gutterRunMenuOpen && a.gutterRunTarget.AbsPath == splitTab.doc.AbsPath && a.gutterRunTarget.PaneID == "split" {
				a.renderGutterRunPopup(c, p)
			}
		})
	})

	if splitTab.surface != nil {
		return
	}
	if ver := splitTab.doc.Buffer.Version(); ver != splitTab.lastVersion {
		splitTab.lastVersion = ver
		a.cancelPendingNavIfDocVersionChanged(splitTab.doc, ver)
		if splitTab.doc.AbsPath != a.activeAbs && splitTab.compOpen && splitTab.compSelLabel != "" && (!splitTab.compSeenThisTick || ver != splitTab.compVer) {
			lbl, det, compVer := splitTab.compSelLabel, splitTab.compSelDetail, splitTab.compVer
			splitTab.compOpen = false
			splitTab.compSelLabel = ""
			splitTab.compSelDetail = ""
			_ = a.tryApplyPostfixCompletion(splitTab, st, compVer, lbl, det)
		}
		a.scheduleLSPSync(splitTab.doc)
	} else if splitTab.doc.AbsPath != a.activeAbs && !splitTab.compSeenThisTick && splitTab.compOpen {
		splitTab.compOpen = false
	}
	if st.Focused() && a.splitOpen {
		a.setEditingSplit(true)
	}
	if a.editingSplit && a.splitOpen {
		pos := st.CursorPos()
		a.eng.SetActiveCursor(splitTab.doc.AbsPath, pos.Line+1, pos.Col+1)
	}
	a.scheduleInterfaceGutterMarksForPane(splitTab, st, "split")
}

func (a *App) closeSplitTab(absPath string) {
	if !a.detachSplitFileEditor(a.tabs[absPath]) {
		return
	}
	idx := slices.Index(a.splitOpenOrder, absPath)
	if idx >= 0 {
		a.splitOpenOrder = slices.Delete(a.splitOpenOrder, idx, idx+1)
	}
	if a.splitAbs == absPath {
		if len(a.splitOpenOrder) > 0 {
			nextIdx := idx
			if nextIdx >= len(a.splitOpenOrder) {
				nextIdx = len(a.splitOpenOrder) - 1
			}
			next := a.splitOpenOrder[nextIdx]
			a.splitAbs = ""
			a.splitEditor = nil
			a.splitAppliedDiagsInit = false
			a.splitAppliedDiags = nil
			a.splitAppliedDiagsAbs = ""
			a.openInSplit(next)
			a.syncEditingTarget()
		} else {
			a.splitOpen = false
			a.setEditingSplit(false)
			a.splitAbs = ""
			a.splitEditor = nil
			a.splitAppliedDiagsInit = false
			a.splitAppliedDiags = nil
			a.splitAppliedDiagsAbs = ""
		}
	}
}

func (a *App) diffPane(c *ui.Context, p theme.Palette, tab *editorTab) {
	if a.gitStatus.IsRepo {
		a.wincBezierDiffView(c, p, tab)
		return
	}
	d := tab.diff
	d.Editable = tab.surface == nil && !a.eng.EditorFileOwned(tab.doc.AbsPath)
	d.HunkActions = d.Editable
	d.Wrap = a.cfg.SoftWrap
	d.Layout = editor.DiffLayout(a.diffLayout)
	d.Inline = editor.DiffInlineWordAlt
	d.Theme = p.BuildEditorTheme()
	ligaFeat := "liga=0,calt=0"
	if a.cfg.Ligatures {
		ligaFeat = "liga,calt"
	}
	d.Font = ui.Font{Family: a.cfg.FontFamily, Size: a.cfg.FontSize, Features: ligaFeat, Thicken: a.cfg.FontThicken}

	// Compact Winc Diff sub-header
	ui.Row(c).Height(32).Padding(0, 12).Gap(8).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		added, deleted := d.Stats()
		ui.Text(c, tab.doc.RelPath).FontSize(11.5).Bold().TextColor(p.Text)
		ui.Textf(c, "+%d", added).FontSize(11).Bold().TextColor(p.GitAdd)
		ui.Textf(c, "−%d", deleted).FontSize(11).Bold().TextColor(p.Error)
		ui.Box(c).Grow(1)
		prevLayout := a.diffLayout
		wincModeSeg(c, p, "diff-layout-seg", &a.diffLayout, a.tr("并排", "Split"), a.tr("单栏", "Inline"))
		if a.diffLayout != prevLayout {
			if a.diffLayout == 1 {
				a.cfg.DiffStyle = "inline"
			} else {
				a.cfg.DiffStyle = "split"
			}
			a.persistSettings()
		}
		if d.Editable && wincPillBtn(c, p, "diff-save", a.tr("保存修改", "Save"), true) {
			if err := a.eng.SaveFile(context.Background(), tab.doc.AbsPath); err == nil {
				a.markManifestDirtyIfApplicable(tab.doc.AbsPath)
				a.statusMsg = a.tr("已保存 ", "Saved ") + tab.doc.RelPath
				a.refreshFiles()
			}
		}
	})

	if len(d.Hunks()) == 0 && !d.Comparing() {
		ui.Column(c).Grow(1).Center().Gap(6).Children(func() {
			ui.Text(c, a.tr("暂无未保存改动", "No unsaved changes")).FontSize(14).Bold().TextColor(p.Text)
			ui.Text(c, a.tr("你或 AI Agent 通过 MCP 修改的代码会实时显示在此处供并排审阅。", "Unsaved edits from you or an MCP agent appear here side by side.")).FontSize(12).TextColor(p.TextMuted)
		})
		return
	}
	editor.DiffView(c.Key("diff:"+tab.doc.AbsPath), d).Grow(1).FillWidth()
}

func symbolTagColor(kind string, p theme.Palette) ui.Color {
	switch kind {
	case "if":
		return p.AIViolet
	case "st", "ty":
		return p.SynType
	case "mt", "fn":
		return p.SynFunc
	default:
		return p.TextMuted
	}
}
