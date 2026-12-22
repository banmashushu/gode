package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/keymap"
	"gode/internal/theme"
)

func (a *App) canReviewInEditor(r engine.AgentFileReview) bool {
	return !r.Shared() && (!a.ai.show || r.ExclusiveTo(a.ai.activeID))
}

// aiEditReviewBanner renders the calm violet per-file & per-hunk review strip
// when an AI Agent has modified the active file, with hunk jump, Diff, Accept, or Revert.
func (a *App) aiEditReviewBanner(c *ui.Context, p theme.Palette, tab *editorTab, review engine.AgentFileReview) {
	if !a.canReviewInEditor(review) {
		title := a.tr("来自其他对话的 AI 改动", "AI edits from another conversation")
		if review.Shared() {
			title = a.tr("多对话共同修改", "Shared across conversations")
		} else if review.SessionIDs[0] == "" {
			title = a.tr("未关联对话的 AI 改动", "Unassigned AI edits")
		}
		ui.Row(c.Key("workspace-file-review")).Height(34).Padding(0, 10).Gap(6).AlignItems(ui.Center).Background(p.AIViolet.Alpha(.1)).Children(func() {
			theme.DrawIcon(c, theme.IconAI, 13, p.AIViolet)
			ui.Text(c, title).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			if wincPillBtn(c, p, "open-review-for-file", a.tr("工作区审阅", "Workspace review"), false) {
				a.openWorkspaceReview()
			}
		})
		return
	}
	var allEdited []string
	if a.ai.show {
		allEdited = a.eng.AgentReviewNavigation(a.ai.activeID)
	} else {
		allEdited = a.eng.AgentEditedFiles()
	}
	hunks := a.eng.AgentFileHunks(tab.doc.AbsPath)
	addedLines, deletedLines := 0, 0
	for _, h := range hunks {
		addedLines += h.NewCount
		deletedLines += h.OldCount
	}
	banner := ui.Row(c.Key("ai-edit-banner")).Height(34).Padding(0, 10).Gap(6).AlignItems(ui.Center).
		Background(p.AIViolet.Alpha(0.11)).
		BorderWidth(0, 0, 1, 0).BorderColor(p.AIViolet.Alpha(0.28))
	bannerW := banner.Bounds().W
	compact := bannerW > 0 && bannerW < 760
	narrow := bannerW > 0 && bannerW < 480
	showHint := bannerW == 0 || bannerW >= 960
	banner.Children(func() {
		theme.DrawIcon(c, theme.IconAI, 13, p.AIViolet)
		title := "AI 已修改此文件"
		if len(allEdited) > 1 {
			pos := 1
			for i, f := range allEdited {
				if f == tab.doc.AbsPath {
					pos = i + 1
					break
				}
			}
			if a.ai.show {
				title = fmt.Sprintf(a.tr("本对话独立修改 (%d/%d)", "This chat only (%d/%d)"), pos, len(allEdited))
			} else {
				title = fmt.Sprintf(a.tr("工作区 AI 改动 (%d/%d)", "Workspace edits (%d/%d)"), pos, len(allEdited))
			}
		} else if !compact {
			title = "AI Agent 已修改此文件"
		}
		if narrow {
			title = a.tr("AI 改动", "AI edits")
		}
		ui.Text(c, title).FontSize(11.5).Bold().TextColor(p.AIViolet).SingleLine().Ellipsis("…").Shrink(1).MinWidth(45)
		if len(hunks) > 0 && !narrow {
			if compact {
				ui.Textf(c, "+%d -%d", addedLines, deletedLines).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Shrink(0)
			} else {
				ui.Textf(c, "%d 处改动块 (+%d -%d)", len(hunks), addedLines, deletedLines).
					FontSize(10.5).TextColor(p.TextMuted).SingleLine().Shrink(0)
			}
		}
		if showHint {
			ui.Text(c, "可在代码行右侧逐块 ✓ 接受 / ✕ 撤销").FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		} else {
			ui.Box(c).Grow(1)
		}

		if len(hunks) > 0 && !narrow {
			lbl := "下一改动块"
			if compact {
				lbl = "下一块"
			}
			if wincPillBtn(c, p, "ai-rev-next-hunk", lbl, false) {
				curLine := tab.editor.CursorPos().Line
				target := hunks[0].NewStart
				for _, h := range hunks {
					if h.NewStart > curLine {
						target = h.NewStart
						break
					}
				}
				tab.editor.GoTo(editor.Pos{Line: target, Col: 0})
			}
		}

		if len(allEdited) > 1 && (!narrow || bannerW >= 340) {
			if wincPillBtn(c, p, "ai-rev-next", "下一文件", false) {
				nextIdx := 0
				for i, f := range allEdited {
					if f == tab.doc.AbsPath {
						nextIdx = (i + 1) % len(allEdited)
						break
					}
				}
				a.openFileTab(allEdited[nextIdx])
			}
			if !compact {
				if wincPillBtn(c, p, "ai-rev-queue", "全部审阅", false) {
					a.openWorkspaceReview()
				}
			}
		}
		diffLbl := "对比差异"
		acceptLbl := "接受修改"
		revertLbl := "撤销还原"
		if compact {
			diffLbl = "Diff"
			acceptLbl = "接受"
			revertLbl = "撤销"
		}
		if wincPillBtn(c, p, "ai-rev-diff", diffLbl, false) {
			a.reviewWorkspaceFile(tab.doc.AbsPath)
		}
		if wincPillBtn(c, p, "ai-rev-accept", acceptLbl, true) {
			a.resolveWorkspaceReview(&workspaceReviewDecision{file: review})
		}
		if wincDangerBtn(c, p, "ai-rev-revert", revertLbl) {
			a.resolveWorkspaceReview(&workspaceReviewDecision{file: review, revert: true})
		}
	})
}

type findMatchRange struct {
	Start int
	End   int
}

func computeFindMatches(text, query string, caseSens, useRegex bool) ([]findMatchRange, string) {
	if query == "" {
		return nil, ""
	}
	if useRegex {
		pat := query
		if !caseSens {
			pat = "(?i)" + pat
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, err.Error()
		}
		locs := re.FindAllStringIndex(text, 2000)
		out := make([]findMatchRange, 0, len(locs))
		for _, loc := range locs {
			if loc[1] > loc[0] {
				out = append(out, findMatchRange{Start: loc[0], End: loc[1]})
			}
		}
		return out, ""
	}

	hay := text
	needle := query
	if !caseSens {
		// If text or query contains non-ASCII bytes, use Go's Unicode case-folding regex
		// so returned byte offsets stay exact into the original buffer (avoids corruption
		// on chars like 'İ' or 'K' whose lowercase UTF-8 byte length differs).
		hasNonASCII := false
		for i := 0; i < len(text); i++ {
			if text[i] >= 0x80 {
				hasNonASCII = true
				break
			}
		}
		if !hasNonASCII {
			for i := 0; i < len(query); i++ {
				if query[i] >= 0x80 {
					hasNonASCII = true
					break
				}
			}
		}
		if hasNonASCII {
			re, err := regexp.Compile("(?i)" + regexp.QuoteMeta(query))
			if err != nil {
				return nil, err.Error()
			}
			locs := re.FindAllStringIndex(text, 2000)
			out := make([]findMatchRange, 0, len(locs))
			for _, loc := range locs {
				if loc[1] > loc[0] {
					out = append(out, findMatchRange{Start: loc[0], End: loc[1]})
				}
			}
			return out, ""
		}
		hay = strings.ToLower(text)
		needle = strings.ToLower(query)
	}
	var out []findMatchRange
	offset := 0
	for len(out) < 2000 {
		idx := strings.Index(hay[offset:], needle)
		if idx < 0 {
			break
		}
		s := offset + idx
		e := s + len(needle)
		out = append(out, findMatchRange{Start: s, End: e})
		offset = e
		if offset >= len(hay) {
			break
		}
	}
	return out, ""
}

func (a *App) openFindBar(withReplace bool) {
	a.closeInlineAIEdit()
	a.findBarOpen = true
	a.findReplaceOpen = withReplace
	a.findMatchIdx = 0
}

// editorFindBar renders a sleek Winc-style floating Find & Replace card docked
// top-right inside the editor canvas.
type findMatchCacheEntry struct {
	absPath  string
	bufVer   uint64
	query    string
	caseSens bool
	useRegex bool
	matches  []findMatchRange
	regexErr string
}

var (
	findMatchCacheMu sync.Mutex
	findMatchCache   findMatchCacheEntry
)

func (a *App) editorFindBar(c *ui.Context, p theme.Palette, tab *editorTab) {
	if !a.findBarOpen || tab == nil {
		return
	}
	if c.Shortcut(0, ui.KeyEscape) {
		a.findBarOpen = false
		return
	}

	bufVer := tab.doc.Buffer.Version()
	var matches []findMatchRange
	var regexErr string
	findMatchCacheMu.Lock()
	hit := findMatchCache.absPath == tab.doc.AbsPath &&
		findMatchCache.bufVer == bufVer &&
		findMatchCache.query == a.findQuery &&
		findMatchCache.caseSens == a.findCase &&
		findMatchCache.useRegex == a.findRegex
	if hit {
		matches = slices.Clone(findMatchCache.matches)
		regexErr = findMatchCache.regexErr
	}
	findMatchCacheMu.Unlock()
	if !hit {
		text := tab.doc.Buffer.String()
		matches, regexErr = computeFindMatches(text, a.findQuery, a.findCase, a.findRegex)
		findMatchCacheMu.Lock()
		findMatchCache = findMatchCacheEntry{
			absPath:  tab.doc.AbsPath,
			bufVer:   bufVer,
			query:    a.findQuery,
			caseSens: a.findCase,
			useRegex: a.findRegex,
			matches:  slices.Clone(matches),
			regexErr: regexErr,
		}
		findMatchCacheMu.Unlock()
	}
	if len(matches) == 0 {
		a.findMatchIdx = 0
	} else if a.findMatchIdx >= len(matches) {
		a.findMatchIdx = 0
	} else if a.findMatchIdx < 0 {
		a.findMatchIdx = len(matches) - 1
	}

	jumpToMatch := func(idx int) {
		if len(matches) == 0 {
			return
		}
		idx = (idx%len(matches) + len(matches)) % len(matches)
		a.findMatchIdx = idx
		m := matches[idx]
		tab.editor.Select(m.Start, m.End)
	}

	jumpedOnEnter := false
	if len(matches) > 0 {
		if c.Shortcut(ui.Shift, ui.KeyEnter) {
			jumpToMatch(a.findMatchIdx - 1)
			jumpedOnEnter = true
		} else if c.Shortcut(0, ui.KeyEnter) {
			jumpToMatch(a.findMatchIdx + 1)
			jumpedOnEnter = true
		}
	}

	shadowAlpha := float32(0.36)
	if !p.Dark {
		shadowAlpha = 0.14
	}

	ui.Column(c.Key("ed-find-bar")).Absolute().Top(8).Right(14).Width(418).
		Padding(8, 10).Gap(6).Background(p.PopupBg).Radius(theme.RadiusBar).
		BorderWidth(1).BorderColor(p.PopupBorder).
		Shadow(0, 8, 24, 0, ui.RGBA(0, 0, 0, shadowAlpha)).
		Transition(theme.PopupTransition()).Children(func() {
		// Find Row
		ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			toggleIcon := theme.IconChevR
			if a.findReplaceOpen {
				toggleIcon = theme.IconChevD
			}
			if wincIconBtn(c, p, "find-rep-toggle", toggleIcon, 20, false, false, "展开/收起替换") {
				a.findReplaceOpen = !a.findReplaceOpen
			}
			prevQ := a.findQuery
			sf := ui.SearchField(c.Key("ed-find-input"), &a.findQuery).Grow(1).AutoFocus().Placeholder("在当前文件查找...")
			if sf.Submitted() && !jumpedOnEnter && len(matches) > 0 {
				jumpToMatch(a.findMatchIdx + 1)
			}
			if a.findQuery != prevQ && a.findQuery != "" {
				nextMatches, _ := computeFindMatches(tab.doc.Buffer.String(), a.findQuery, a.findCase, a.findRegex)
				if len(nextMatches) > 0 {
					a.findMatchIdx = 0
					tab.editor.Select(nextMatches[0].Start, nextMatches[0].End)
				}
			}

			countText := "0/0"
			countCol := p.TextDim
			if regexErr != "" {
				countText = "正则错误"
				countCol = p.Error
			} else if len(matches) > 0 {
				countText = fmt.Sprintf("%d/%d", a.findMatchIdx+1, len(matches))
				countCol = p.TextMuted
			}
			ui.Text(c, countText).FontSize(10.5).TextColor(countCol)

			if searchOptChip(c, p, "find-case", "Aa", a.findCase, "区分大小写") {
				a.findCase = !a.findCase
			}
			if searchOptChip(c, p, "find-regex", ".*", a.findRegex, "正则表达式") {
				a.findRegex = !a.findRegex
			}
			if wincIconBtn(c, p, "find-prev", theme.IconBack, 20, false, len(matches) == 0, fmt.Sprintf("上一个 (%s)", keymap.DisplayStroke("⇧Enter"))) {
				jumpToMatch(a.findMatchIdx - 1)
			}
			if wincIconBtn(c, p, "find-next", theme.IconForward, 20, false, len(matches) == 0, "下一个 (Enter)") {
				jumpToMatch(a.findMatchIdx + 1)
			}
			if wincIconBtn(c, p, "find-close", theme.IconClose, 20, false, false, "关闭 (Esc)") {
				a.findBarOpen = false
			}
		})

		// Optional Replace Row
		if a.findReplaceOpen {
			ui.Row(c).Gap(5).Padding(0, 0, 0, 25).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.TextInput(c, &a.findReplaceText).Grow(1).Placeholder("替换为...")
				if wincPillBtn(c, p, "find-rep-one", "替换", false) && len(matches) > 0 {
					if !a.warnExternalReadOnly(tab.doc) {
						m := matches[a.findMatchIdx]
						tab.doc.Buffer.EditRemote(editor.Edit{Start: m.Start, End: m.End, Text: a.findReplaceText})
						a.scheduleLSPSync(tab.doc)
					}
				}
				if wincPillBtn(c, p, "find-rep-all", "全部", true) && len(matches) > 0 {
					if !a.warnExternalReadOnly(tab.doc) {
						// Apply from back to front so byte offsets stay exact.
						for i := len(matches) - 1; i >= 0; i-- {
							m := matches[i]
							tab.doc.Buffer.EditRemote(editor.Edit{Start: m.Start, End: m.End, Text: a.findReplaceText})
						}
						a.scheduleLSPSync(tab.doc)
						a.statusMsg = fmt.Sprintf("已替换 %d 处匹配", len(matches))
					}
				}
			})
		}
	})
}

type paletteCommand struct {
	ID       string
	Category string
	Title    string
	Shortcut string
	Run      func()
}

func (a *App) openCommandPalette() {
	a.cmdPaletteOpen = true
	a.cmdPaletteQuery = ""
	a.cmdPaletteIdx = 0
}

func (a *App) buildPaletteCommands() []paletteCommand {
	targetRepo := a.gitRepo
	tab := a.currentTab()
	cmds := []paletteCommand{
		{
			ID: "quick-open", Category: "导航", Title: "快速打开文件 (Quick Open)",
			Shortcut: a.shortcutHint(keymap.ActionSearchEverywhere),
			Run:      func() { a.openQuickOpen() },
		},
		{
			ID: "goto-symbol", Category: "导航", Title: "跳转到文件内符号 (File Structure)",
			Shortcut: a.shortcutHint(keymap.ActionFileStructure),
			Run:      func() { a.openSymbolPicker() },
		},
		{
			ID: "find-in-files", Category: "搜索", Title: "悬浮全局搜索 (Find in Files)",
			Shortcut: a.shortcutHint(keymap.ActionFindInPath),
			Run:      func() { a.openSearchDialog("") },
		},
		{
			ID: "find-in-file", Category: "搜索", Title: "当前文件内查找与替换",
			Shortcut: a.shortcutHint(keymap.ActionFind),
			Run:      func() { a.openFindBar(true) },
		},
		{
			ID: "find-usages", Category: "导航", Title: "查找当前符号所有用法 (Find Usages)",
			Shortcut: a.shortcutHint(keymap.ActionFindUsages),
			Run: func() {
				if doc, off := a.activeNavTarget(tab); doc != nil {
					a.findUsagesAnchored(doc, off, a.captureCaretAnchor(doc, off))
				}
			},
		},
		{
			ID: "call-hierarchy", Category: "导航", Title: "调用层级 (Call Hierarchy)",
			Shortcut: a.shortcutHint(keymap.ActionCallHierarchy),
			Run: func() {
				if doc, off := a.activeNavTarget(tab); doc != nil {
					a.openCallHierarchy(doc, off)
				}
			},
		},
		{
			ID: "type-hierarchy", Category: "导航", Title: "类型层级 (Type Hierarchy)",
			Shortcut: a.shortcutHint(keymap.ActionTypeHierarchy),
			Run: func() {
				if doc, off := a.activeNavTarget(tab); doc != nil {
					a.openTypeHierarchy(doc, off)
				}
			},
		},
		{
			ID: "rename-symbol", Category: "重构", Title: "跨文件重命名当前符号 (Rename)",
			Shortcut: a.shortcutHint(keymap.ActionRenameElement),
			Run: func() {
				if tab != nil {
					a.openRenameSymbol(tab.doc, tab.editor.Cursor())
				}
			},
		},
		{
			ID: "generate-code", Category: "重构", Title: "代码生成 (Generate...)",
			Shortcut: a.shortcutHint(keymap.ActionGenerate),
			Run: func() {
				a.openGenerateModal(a.currentTab())
			},
		},
		{
			ID: "quick-fix", Category: "重构", Title: "快速修复 / 自动导包 (Quick Fix)",
			Shortcut: a.shortcutHint(keymap.ActionShowIntentionActions),
			Run: func() {
				if tab != nil {
					a.openQuickFix(tab.doc, tab.editor.Cursor())
				}
			},
		},
		{
			ID: "modernize-fixes", Category: "重构", Title: "应用 modernize 现代 Go 修复 (Apply Go modernize fixes)",
			Shortcut: "",
			Run: func() {
				a.runModernizeFixes()
			},
		},
		{
			ID: "switch-project", Category: "项目", Title: "切换工作区 / 最近项目 / 打开目录...",
			Shortcut: "",
			Run:      func() { a.openProjectPicker() },
		},
		{
			ID: "locate-file", Category: "文件树", Title: "在文件树中定位当前打开的文件",
			Shortcut: "",
			Run: func() {
				a.focusSidebar(sidebarFiles)
				if rel := a.activeRelPath(); rel != "" {
					a.revealFileInTree(rel)
				}
			},
		},
		{
			ID: "collapse-all", Category: "文件树", Title: "折叠文件树中的全部目录",
			Shortcut: "",
			Run:      func() { a.collapseAllTreeDirs() },
		},
		{
			ID: "new-file", Category: "文件树", Title: "在当前目录新建文件",
			Shortcut: "",
			Run:      func() { a.beginTreeCreate("new_file", a.treeTargetDir()) },
		},
		{
			ID: "new-folder", Category: "文件树", Title: "在当前目录新建目录",
			Shortcut: "",
			Run:      func() { a.beginTreeCreate("new_folder", a.treeTargetDir()) },
		},
		{
			ID: "toggle-diff", Category: "Git", Title: "切换代码 / 并排贝塞尔 Diff 视图",
			Shortcut: a.shortcutHint(keymap.ActionToggleDiff),
			Run: func() {
				if a.page == 1 {
					a.page = 0
				} else if tab != nil {
					a.reviewWorkspaceFile(tab.doc.AbsPath)
				}
			},
		},
		{
			ID: "branch-picker", Category: "Git", Title: "切换分支 / Worktree / 新建分支",
			Shortcut: "",
			Run:      func() { a.openBranchPickerModal() },
		},
		{
			ID: "pr-inbox", Category: "Git", Title: a.tr("打开 Pull Requests 列表 (PR Inbox)", "Open Pull Requests (PR Inbox)"),
			Shortcut: "",
			Run:      func() { a.openPRSidebar() },
		},
		{
			ID: "pr-current-branch", Category: "Git", Title: a.tr("打开当前分支 Pull Request", "Open Current Branch Pull Request"),
			Shortcut: "",
			Run: func() {
				if !a.gitStatus.IsRepo {
					return
				}
				if curPR := a.findCachedPRForBranch(a.gitStatus.Branch); curPR != nil {
					prCopy := *curPR
					a.openPRTab(prCopy.Number, &prCopy)
				} else {
					a.openCreatePRModal(a.gitStatus.Branch)
				}
			},
		},
		{
			ID: "pr-create", Category: "Git", Title: a.tr("新建 Pull Request...", "Create Pull Request..."),
			Shortcut: "",
			Run: func() {
				if a.gitStatus.IsRepo {
					a.openCreatePRModal("")
				}
			},
		},
		{
			ID: "git-log", Category: "Git", Title: "打开 Git Log 分支树与提交图",
			Shortcut: a.shortcutHint(keymap.ActionGitLog),
			Run: func() {
				a.openGitLogPanel()
			},
		},
		{
			ID: "git-pull", Category: "Git", Title: "Git 拉取更新 (Update / Pull)",
			Shortcut: a.shortcutHint(keymap.ActionVcsPull),
			Run: func() {
				if a.gitStatus.IsRepo {
					a.triggerGitPull("", git.PullStrategyAuto)
				}
			},
		},
		{
			ID: "git-push", Category: "Git", Title: "Git 推送预览 (Push Commits...)",
			Shortcut: a.shortcutHint(keymap.ActionVcsPush),
			Run: func() {
				if a.gitStatus.IsRepo {
					a.openGitPushDialog("")
				}
			},
		},
		{
			ID: "git-fetch", Category: "Git", Title: "Git 获取全部远程更新 (Fetch --all --prune)",
			Shortcut: "",
			Run: func() {
				if a.gitStatus.IsRepo {
					a.runGitOp("Git Fetch", func(ctx context.Context) error { return targetRepo.Fetch(ctx) })
				}
			},
		},
		{
			ID: "git-stash-dialog", Category: "Git", Title: "Git 命名储藏更改 (Stash Changes...)",
			Shortcut: "",
			Run: func() {
				if a.gitStatus.IsRepo {
					a.openGitStashDialog()
				}
			},
		},
		{
			ID: "git-undo-commit", Category: "Git", Title: "Git 撤销上次提交 (Undo Last Commit)",
			Shortcut: "",
			Run: func() {
				if a.gitStatus.IsRepo {
					a.undoLastCommitAction()
				}
			},
		},
		{
			ID: "git-reflog", Category: "Git", Title: "Git 操作历史 / 后悔药 (Reflog)",
			Shortcut: "",
			Run: func() {
				if a.gitStatus.IsRepo {
					a.openGitReflogModal()
				}
			},
		},
		{
			ID: "git-new-worktree", Category: "Git", Title: "新建 Git 工作树 (New Worktree...)",
			Shortcut: "",
			Run: func() {
				if a.gitStatus.IsRepo {
					a.openNewBranchForm(true)
				}
			},
		},
		{
			ID: "toggle-blame", Category: "Git", Title: "切换行内 Git Blame 提示",
			Shortcut: "",
			Run: func() {
				a.cfg.InlineBlame = !a.cfg.InlineBlame
				a.persistSettings()
			},
		},
		{
			ID: "run-configs", Category: "Go", Title: "编辑运行与调试配置 (Run Configurations)",
			Shortcut: "",
			Run:      func() { a.openRunConfigModal(nil) },
		},
		{
			ID: "run-tests-pkg", Category: "Go", Title: "运行当前包测试 (go test -json)",
			Shortcut: "",
			Run:      func() { a.runTestsFiltered(a.currentPkgPattern(), "") },
		},
		{
			ID: "run-tests-all", Category: "Go", Title: "运行工作区全部测试 (go test ./...)",
			Shortcut: "",
			Run:      func() { a.runTestsFiltered("./...", "") },
		},
		{
			ID: "run-pprof-cpu", Category: "Go", Title: "运行当前包 CPU pprof 性能采样",
			Shortcut: "",
			Run:      func() { a.runCurrentPkgProfile("cpu") },
		},
		{
			ID: "recent-files", Category: "导航", Title: "最近访问的文件 (Recent Files)",
			Shortcut: keymap.DisplayStroke("⌘E"),
			Run: func() {
				a.recentFilesOpen = true
				a.recentFilesQuery = ""
				a.recentFilesIdx = 0
			},
		},
		{
			ID: "quick-def-peek", Category: "导航", Title: "快速定义浮窗预览 (Quick Definition Peek)",
			Shortcut: a.shortcutHint(keymap.ActionQuickDefinition),
			Run: func() {
				if tab != nil {
					a.openQuickDefinitionPeek(tab.doc, tab.editor.Cursor())
				}
			},
		},
		{
			ID: "replace-in-files", Category: "搜索", Title: "全局搜索与替换 (Replace in Files)",
			Shortcut: a.shortcutHint(keymap.ActionReplaceInPath),
			Run: func() {
				a.searchReplaceOpen = true
				a.openSearchDialog("")
			},
		},
		{
			ID: "next-error", Category: "导航", Title: "跳转到下一处编译错误 / 警告",
			Shortcut: a.shortcutHint(keymap.ActionNextError),
			Run: func() {
				if tab != nil {
					a.jumpDiagnostic(tab, +1)
				}
			},
		},
		{
			ID: "ws-symbols", Category: "导航", Title: "全工程符号搜索 (Workspace Symbols)",
			Shortcut: a.shortcutHint(keymap.ActionGotoSymbol),
			Run:      func() { a.openWorkspaceSymbols() },
		},
		{
			ID: "bookmarks", Category: "导航", Title: "打开书签列表 (Bookmarks)",
			Shortcut: a.shortcutHint(keymap.ActionShowBookmarks),
			Run:      func() { a.bookmarksOpen = true },
		},
		{
			ID: "split-editor", Category: "视图", Title: "切换左右分屏编辑器 (Split Editor)",
			Shortcut: keymap.DisplayStroke("⌘\\"),
			Run:      func() { a.toggleSplitPane() },
		},
		{
			ID: "ai-toggle-sidebar", Category: "AI / MCP", Title: "展开 / 收起内置 AI Agent 侧栏",
			Shortcut: a.shortcutHint(keymap.ActionToggleAI),
			Run:      func() { a.toggleAISidebar(nil) },
		},
		{
			ID: "ai-new-conversation", Category: "AI / MCP", Title: "新建 AI Agent 对话",
			Shortcut: "",
			Run: func() {
				a.openAISidebar(nil)
				a.newAIDraftSession()
			},
		},
		{
			ID: "ai-send-selection", Category: "AI / MCP", Title: "发送当前选区到 AI Agent 侧栏",
			Shortcut: a.shortcutHint(keymap.ActionSendSelectionToAI),
			Run:      func() { a.sendSelectionToAI(nil) },
		},
		{
			ID: "ai-inline-edit", Category: "AI / MCP", Title: "编辑器内联 AI 编辑 (Inline AI Edit)",
			Shortcut: a.shortcutHint(keymap.ActionInlineAIEdit),
			Run:      func() { a.openInlineAIEdit(nil) },
		},
		{
			ID: "ai-review-queue", Category: "AI / MCP", Title: a.tr("工作区审阅 · 按对话查看 AI 改动", "Workspace review · AI edits by conversation"),
			Shortcut: "",
			Run:      func() { a.openWorkspaceReview() },
		},
		{
			ID: "open-mcp", Category: "AI / MCP", Title: "打开 Passenger MCP 网关与审计日志",
			Shortcut: "",
			Run: func() {
				a.showBottom = true
				a.bottomTab = bottomMCP
			},
		},
		{
			ID: "open-logs", Category: "调试", Title: "打开错误与 LSP 运行日志面板 (Open Error & LSP Logs)",
			Shortcut: "",
			Run: func() {
				a.openLogsPanel("all")
			},
		},
		{
			ID: "demo-mcp-perm", Category: "AI / MCP", Title: "测试 Passenger 120s MCP 权限审批弹窗",
			Shortcut: "",
			Run: func() {
				a.eng.SetMCPPolicy("Ask", false)
				a.eng.TriggerDemoPermission("editor_edit", "write",
					fmt.Sprintf(`{"path":%q,"old_text":"// TODO","new_text":"// Fixed by AI"}`, a.demoFileRelPath()))
			},
		},
		{
			ID: "theme-dark", Category: "外观", Title: "切换主题：深色模式 (Dark)",
			Shortcut: "",
			Run: func() {
				a.setThemeMode("dark")
			},
		},
		{
			ID: "theme-light", Category: "外观", Title: "切换主题：浅色模式 (Light)",
			Shortcut: "",
			Run: func() {
				a.setThemeMode("light")
			},
		},
		{
			ID: "theme-system", Category: "外观", Title: "切换主题：跟随系统 (System)",
			Shortcut: "",
			Run: func() {
				a.setThemeMode("system")
			},
		},
		{
			ID: "toggle-minimap", Category: "视图", Title: "切换代码导航地图 (Toggle Code Navigation Map / Minimap)",
			Shortcut: "",
			Run: func() {
				a.cfg.Minimap = !a.cfg.Minimap
				a.persistSettings()
			},
		},
		{
			ID: "view-breakpoints", Category: "调试", Title: "查看全部断点 (View All Breakpoints)",
			Shortcut: a.shortcutHint(keymap.ActionViewBreakpoints),
			Run: func() {
				a.openBreakpointsModal()
			},
		},
		{
			ID: "toggle-locale", Category: "外观", Title: "切换界面语言：简体中文 / English",
			Shortcut: "",
			Run: func() {
				if a.cfg.Locale == "en" {
					a.cfg.Locale = "zh-Hans"
				} else {
					a.cfg.Locale = "en"
				}
				SetUILocale(a.cfg.Locale)
				a.persistSettings()
			},
		},
		{
			ID: "all-changes-diff", Category: "Git", Title: "查看所有未提交更改 Diff (All Uncommitted Changes)",
			Shortcut: "",
			Run: func() {
				a.openAllChangesDiffTab(false)
			},
		},
		{
			ID: "toggle-full-gitlog", Category: "Git", Title: "切换全宽 Git 日志面板 (Toggle Full-Width Git Log)",
			Shortcut: a.shortcutHint(keymap.ActionGitLog),
			Run: func() {
				a.toggleGitLogPanel()
			},
		},
		{
			ID: "split-terminal", Category: "终端", Title: "水平分屏内置终端 (Split Terminal Pane)",
			Shortcut: "",
			Run: func() {
				a.showBottom = true
				a.bottomTab = bottomTerminal
				a.toggleTerminalSplit()
			},
		},
		{
			ID: "undo-fs-op", Category: "文件", Title: "撤销上次文件/目录移动或重命名 (Undo File Operation)",
			Shortcut: keymap.DisplayStroke("⌘Z"),
			Run:      func() { a.undoWorkspaceFS() },
		},
		{
			ID: "redo-fs-op", Category: "文件", Title: "重做上次撤销的文件/目录操作 (Redo File Operation)",
			Shortcut: keymap.DisplayStroke("⇧⌘Z"),
			Run:      func() { a.redoWorkspaceFS() },
		},
		{
			ID: "save-all-tabs", Category: "文件", Title: "保存全部已修改文件 (Save All)",
			Shortcut: keymap.DisplayStroke("⇧⌘S"),
			Run:      func() { a.saveAllTabs() },
		},
		{
			ID: "reopen-closed-tab", Category: "标签页", Title: "重新打开刚刚关闭的标签页 (Reopen Closed Tab)",
			Shortcut: keymap.DisplayStroke("⌥⇧⌘T"),
			Run:      func() { a.reopenLastClosedTab() },
		},
		{
			ID: "install-cli", Category: "系统", Title: "安装 'gode' 命令行工具 (Install CLI)",
			Shortcut: "",
			Run: func() {
				a.triggerInstallCLI()
			},
		},
		{
			ID: "add-folder-workspace", Category: "项目", Title: "添加文件夹到当前工作区（多根目录同窗口）...",
			Shortcut: "",
			Run:      func() { a.pickFolderAndAddToWorkspace() },
		},
		{
			ID: "open-folder", Category: "项目", Title: "打开本地项目文件夹...",
			Shortcut: keymap.DisplayStroke("⌘O"),
			Run:      func() { a.pickFolderAndSwitch() },
		},
		{
			ID: "open-folder-new-window", Category: "项目", Title: "在新窗口中打开项目文件夹（多项目并行开发）...",
			Shortcut: keymap.DisplayStroke("⇧⌘N"),
			Run:      func() { a.pickFolderAndOpenNewWindow() },
		},
		{
			ID: "settings", Category: "窗口", Title: "打开设置与 IDEA 快捷键导入",
			Shortcut: a.shortcutHint(keymap.ActionShowSettings),
			Run:      func() { a.openSettings("general") },
		},
		{
			ID: "check-updates", Category: "关于", Title: "检查 Gode 更新 (Check for Updates)",
			Shortcut: "",
			Run: func() {
				a.openSettings("about")
				a.checkForUpdatesAsync(true)
			},
		},
		{
			ID: "plugins-center", Category: a.tr("插件", "Plugins"), Title: a.tr("打开插件中心", "Open Plugin Center"),
			Run: func() { a.focusSidebar(sidebarPlugins) },
		},
		{
			ID: "plugins-marketplace", Category: "插件", Title: "打开插件市场与扩展管理 (Plugin Marketplace)",
			Shortcut: "",
			Run:      func() { a.openSettings("plugins") },
		},
		{
			ID: "about-gode", Category: "关于", Title: "关于 Gode 与版本信息 (About & Updates)",
			Shortcut: "",
			Run:      func() { a.openSettings("about") },
		},
	}
	if a.plugins.mgr != nil {
		for _, ce := range a.plugins.mgr.CommandEntries() {
			entry := ce
			cat := entry.Command.Category
			if cat == "" {
				cat = "插件"
			}
			cmds = append(cmds, paletteCommand{
				ID:       "plugin:" + entry.PluginID + ":" + entry.Command.ID,
				Category: cat,
				Title:    entry.Command.Title,
				Run: func() {
					a.openTool(toolRef{PluginID: entry.PluginID, CommandID: entry.Command.ID})
				},
			})
		}
	}
	return cmds
}

// commandPaletteModal renders Winc/GoLand's unified Command Palette (`⇧⌘P`).
func (a *App) commandPaletteModal(c *ui.Context, p theme.Palette) {
	if !a.cmdPaletteOpen {
		return
	}
	all := a.buildPaletteCommands()
	q := strings.ToLower(strings.TrimSpace(a.cmdPaletteQuery))
	var filtered []paletteCommand
	for _, cmd := range all {
		hay := strings.ToLower(cmd.Category + " " + cmd.Title + " " + cmd.ID)
		if q == "" || fuzzyMatchSubseq(hay, q) {
			filtered = append(filtered, cmd)
		}
	}
	if len(filtered) == 0 {
		a.cmdPaletteIdx = 0
	} else if a.cmdPaletteIdx >= len(filtered) {
		a.cmdPaletteIdx = 0
	} else if a.cmdPaletteIdx < 0 {
		a.cmdPaletteIdx = len(filtered) - 1
	}

	wincFloatingCard(c, p, &a.cmdPaletteOpen, 540, func() {
		ui.Column(c).FillWidth().MaxHeight(420).Children(func() {
			var submitted bool
			ui.Row(c).Padding(10, 12).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconCommand, 13.5, p.Accent)
				prev := a.cmdPaletteQuery
				sf := ui.SearchField(c, &a.cmdPaletteQuery).Grow(1).AutoFocus().Placeholder("输入命令或动作名称...")
				if sf.Submitted() {
					submitted = true
				}
				if a.cmdPaletteQuery != prev {
					a.cmdPaletteIdx = 0
				}
				ui.Text(c, "ESC").FontSize(10).TextColor(p.TextDim)
			})

			if len(filtered) > 0 {
				if c.Shortcut(0, ui.KeyDown) {
					a.cmdPaletteIdx = (a.cmdPaletteIdx + 1) % len(filtered)
				}
				if c.Shortcut(0, ui.KeyUp) {
					a.cmdPaletteIdx = (a.cmdPaletteIdx - 1 + len(filtered)) % len(filtered)
				}
				if submitted || c.Shortcut(0, ui.KeyEnter) {
					chosen := filtered[a.cmdPaletteIdx]
					a.cmdPaletteOpen = false
					chosen.Run()
					return
				}
			}

			ui.Scroll(c).Grow(1).FillWidth().MaxHeight(360).Children(func() {
				ui.Column(c).Padding(6).Gap(2).Children(func() {
					if len(filtered) == 0 {
						ui.Text(c, "未找到匹配的命令").FontSize(12).TextColor(p.TextMuted).Padding(12, 10)
						return
					}
					for i, cmd := range filtered {
						idx := i
						item := cmd
						sel := idx == a.cmdPaletteIdx
						row := ui.Row(c.Key("cmd:"+item.ID)).Height(30).Padding(0, 10).Gap(8).
							AlignItems(ui.Center).Radius(theme.RadiusRow)
						if sel {
							row.Background(p.Selected)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							ui.Text(c, item.Category).FontSize(10.5).Bold().TextColor(p.TextDim).Width(56)
							lbl := ui.Text(c, item.Title).FontSize(12).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
							if sel {
								lbl.Bold().TextColor(p.Text)
							} else {
								lbl.TextColor(p.TextMuted)
							}
							if item.Shortcut != "" {
								ui.Text(c, item.Shortcut).FontSize(10.5).TextColor(p.TextDim)
							}
						})
						if row.Clicked() {
							a.cmdPaletteOpen = false
							item.Run()
						}
					}
				})
			})
		})
	})
}

func (a *App) openSymbolPicker() {
	if a.currentTab() == nil {
		return
	}
	a.symbolPickerOpen = true
	a.symbolPickerQuery = ""
	a.symbolPickerIdx = 0
	a.symbolPickerScroll.Y = 0
}

// symbolPickerModal renders GoLand/Winc's instant File Structure / Go-to-Symbol card (`⌘F12`).
func (a *App) symbolPickerModal(c *ui.Context, p theme.Palette) {
	tab := a.currentTab()
	if !a.symbolPickerOpen || tab == nil {
		return
	}
	syms := a.ensureTabOutline(tab)
	q := strings.ToLower(strings.TrimSpace(a.symbolPickerQuery))
	var filtered []engine.SymbolEntry
	if q == "" {
		filtered = syms
	} else {
		var cacheVer uint64
		if tab.outlineLoaded {
			cacheVer = tab.outlineVersion + 1
		}
		if cacheVer != 0 &&
			a.symbolPickerCacheAbs == tab.doc.AbsPath &&
			a.symbolPickerCacheVer == cacheVer &&
			a.symbolPickerCacheQuery == q {
			filtered = a.symbolPickerCacheItems
		} else {
			filtered = make([]engine.SymbolEntry, 0, min(len(syms), 64))
			for _, s := range syms {
				if fuzzyMatchSubseq(strings.ToLower(s.Name), q) {
					filtered = append(filtered, s)
				}
			}
			if cacheVer != 0 {
				a.symbolPickerCacheAbs = tab.doc.AbsPath
				a.symbolPickerCacheVer = cacheVer
				a.symbolPickerCacheQuery = q
				a.symbolPickerCacheItems = filtered
			}
		}
	}
	if len(filtered) == 0 {
		a.symbolPickerIdx = 0
	} else if a.symbolPickerIdx >= len(filtered) {
		a.symbolPickerIdx = 0
	} else if a.symbolPickerIdx < 0 {
		a.symbolPickerIdx = len(filtered) - 1
	}

	const (
		symPickerPadTop    float32 = 6
		symPickerRowH      float32 = 28
		symPickerRowGap    float32 = 2
		symPickerRowStride float32 = symPickerRowH + symPickerRowGap
		symPickerMaxH      float32 = 340
	)

	wincFloatingCard(c, p, &a.symbolPickerOpen, 500, func() {
		ui.Column(c).FillWidth().MaxHeight(400).Children(func() {
			var submitted bool
			ui.Row(c).Padding(10, 12).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconSymbol, 13.5, p.Accent)
				prev := a.symbolPickerQuery
				sf := ui.SearchField(c, &a.symbolPickerQuery).Grow(1).AutoFocus().
					Placeholder("跳转到 " + filepath.Base(tab.doc.RelPath) + " 中的函数 / 类型...")
				if sf.Submitted() {
					submitted = true
				}
				if a.symbolPickerQuery != prev {
					a.symbolPickerIdx = 0
					a.symbolPickerScroll.Y = 0
				}
				ui.Textf(c, "%d", len(filtered)).FontSize(10.5).TextColor(p.TextDim)
			})

			if len(filtered) > 0 {
				if c.Shortcut(0, ui.KeyDown) {
					a.symbolPickerIdx = (a.symbolPickerIdx + 1) % len(filtered)
					ensureVirtualRowVisible(&a.symbolPickerScroll, a.symbolPickerIdx, symPickerPadTop, symPickerRowStride, symPickerMaxH)
				}
				if c.Shortcut(0, ui.KeyUp) {
					a.symbolPickerIdx = (a.symbolPickerIdx - 1 + len(filtered)) % len(filtered)
					ensureVirtualRowVisible(&a.symbolPickerScroll, a.symbolPickerIdx, symPickerPadTop, symPickerRowStride, symPickerMaxH)
				}
				if submitted || c.Shortcut(0, ui.KeyEnter) {
					s := filtered[a.symbolPickerIdx]
					a.symbolPickerOpen = false
					a.pushHistory()
					a.navigateTo(tab.doc.AbsPath, s.StartLine, 1)
					return
				}
			}

			scrollEl := ui.Scroll(c.Key("symbol-picker-scroll")).Grow(1).FillWidth().MaxHeight(symPickerMaxH).
				TrackScroll(&a.symbolPickerScroll)
			viewH := scrollEl.Bounds().H
			if viewH <= 0 {
				viewH = symPickerMaxH
			}
			scrollY := a.symbolPickerScroll.Y
			scrollEl.Children(func() {
				ui.Column(c).Padding(symPickerPadTop).Gap(symPickerRowGap).FillWidth().Children(func() {
					if len(filtered) == 0 {
						msg := "未找到匹配符号"
						if tab.outlineLoading {
							msg = "正在解析文件符号..."
						}
						ui.Text(c, msg).FontSize(12).TextColor(p.TextMuted).Padding(12, 10)
						return
					}
					first, last := windowedRowRange(scrollY, viewH, symPickerPadTop, symPickerRowStride, len(filtered), 4)
					if first > 0 {
						ui.Box(c.Key("symp-top-spacer")).Height(float32(first)*symPickerRowStride - symPickerRowGap).Shrink(0).FillWidth()
					}
					for i := first; i < last; i++ {
						idx := i
						sym := filtered[i]
						sel := idx == a.symbolPickerIdx
						row := ui.Row(c.Key(fmt.Sprintf("symp:%s:%d:%d", sym.Name, sym.StartLine, idx))).
							Height(symPickerRowH).Padding(0, 10).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow)
						if sel {
							row.Background(p.Selected)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							tc := symbolTagColor(sym.Kind, p)
							ui.Row(c).Width(16).Height(16).Center().Radius(3).Background(tc.Alpha(0.16)).Children(func() {
								ui.Text(c, sym.Tag).FontSize(9.5).Bold().TextColor(tc)
							})
							lbl := ui.Text(c, sym.Name).FontSize(12).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
							if sel {
								lbl.Bold().TextColor(p.Text)
							} else {
								lbl.TextColor(p.TextMuted)
							}
							ui.Textf(c, ":%d", sym.StartLine).FontSize(10.5).TextColor(p.TextDim)
						})
						if row.Clicked() {
							a.symbolPickerOpen = false
							a.pushHistory()
							a.navigateTo(tab.doc.AbsPath, sym.StartLine, 1)
						}
					}
					if last < len(filtered) {
						ui.Box(c.Key("symp-bot-spacer")).Height(float32(len(filtered)-last)*symPickerRowStride - symPickerRowGap).Shrink(0).FillWidth()
					}
				})
			})
		})
	})
}
