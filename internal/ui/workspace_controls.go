package ui

import (
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/theme"
)

// Keep the last editor pane selected while the user interacts with the Git
// picker, a terminal or the AI composer. Merely opening a split isn't focus.
func (a *App) editingFile() string {
	if a.editingSplit && a.splitOpen && a.splitAbs != "" {
		return a.splitAbs
	}
	return a.activeAbs
}

func (a *App) setEditingSplit(split bool) {
	if a.editingSplit == split {
		return
	}
	a.editingSplit = split
	a.syncEditingTarget()
}

func (a *App) projectName(dir string) string {
	if a.eng != nil {
		for _, r := range a.eng.WorkspaceRoots() {
			if r.Dir == dir {
				return r.Name
			}
		}
	}
	return filepath.Base(dir)
}

// Select an attached project without tearing down the workspace or its AI
// sessions. Prefer a previously visited buffer, including unsaved work.
func (a *App) selectWorkspaceProject(root engine.WorkspaceRoot) {
	a.projectPickerOpen = false
	a.gitLogMax = false
	a.focusSidebar(sidebarFiles)
	a.expandedDirs[root.Name] = true
	owns := func(abs string) bool {
		r, _, ok := a.eng.RootForAbsPath(abs)
		return ok && r.Dir == root.Dir
	}
	for _, abs := range a.tabMRU {
		if a.tabs[abs] != nil && owns(abs) {
			a.openFileTab(abs)
			return
		}
	}
	if a.splitOpen && a.splitAbs != "" && owns(a.splitAbs) {
		a.openFileTab(a.splitAbs)
		return
	}
	var files []engine.FileEntry
	for _, f := range a.files {
		if strings.HasPrefix(filepath.ToSlash(f.RelPath), root.Name+"/") {
			files = append(files, f)
		}
	}
	if path := pickInitialFile(files); path != "" {
		a.openFileTab(path)
		return
	}
	// An empty folder has no tab to activate. Keep the other tabs open.
	a.emptyProjectRoot, a.activeAbs, a.editingSplit = root.Dir, "", false
	a.activeDiffKey, a.plugins.activeTabKey, a.pr.activeTabKey = "", "", ""
	a.treeSelectedDir = root.Name
	a.syncEditingTarget()
}

// Diff keys and undo entries are repository-local paths. Park them with
// the commit draft when switching to avoid reusing the other repo's index,
// file buffer or staged hunks for a file with the same name.
type gitRootState struct {
	message    string
	amend      bool
	tabs       []*diffTab
	undo, redo []diffUndoEntry
}

func (a *App) switchGitRootState(dir string) {
	if a.gitStatesByRoot == nil {
		a.gitStatesByRoot = make(map[string]gitRootState)
	}
	prev := gitRootState{message: a.gitCommitMsg, amend: a.gitAmend, undo: a.diffUndoStack, redo: a.diffRedoStack}
	next := a.gitStatesByRoot[dir]
	delete(a.gitStatesByRoot, dir)
	var comparisons []*diffTab
	for _, dt := range a.diffTabs {
		if dt.Kind == diffTabCompare {
			comparisons = append(comparisons, dt)
			continue
		}
		if dt.Key == a.activeDiffKey {
			a.activeDiffKey = ""
		}
		prev.tabs = append(prev.tabs, dt)
	}
	a.gitStatesByRoot[a.activeGitRoot] = prev
	a.gitCommitMsg, a.gitAmend = next.message, next.amend
	a.diffUndoStack, a.diffRedoStack = next.undo, next.redo
	a.diffTabs = append(comparisons, next.tabs...)
	a.page = 0
}

func (a *App) validGitRootDir(dir string) bool {
	if dir == "" || a.eng == nil || !a.eng.IsMultiRoot() {
		return false
	}
	root, _, ok := a.eng.RootForAbsPath(dir)
	if st, known := a.gitStatusByRoot[dir]; known && !st.IsRepo {
		return false
	}
	return ok && root.Dir == dir
}

// switchGitRoot switches the active Git repository without pinning it, so
// subsequent editor tab changes keep following the active file.
func (a *App) switchGitRoot(dir string) {
	a.gitRepoPickerOpen = false
	if !a.validGitRootDir(dir) {
		return
	}
	wasPinned := a.pinnedGitRoot != ""
	a.pinnedGitRoot = ""
	a.setActiveGitRoot(dir)
	if wasPinned {
		a.saveSession()
	}
}

// All explicit pin selectors share the same meaning. An empty selection turns
// following back on and immediately catches up with the current editor.
func (a *App) chooseGitRoot(dir string) {
	a.gitRepoPickerOpen = false
	if dir != "" && !a.validGitRootDir(dir) {
		return
	}
	a.pinnedGitRoot = dir
	if dir == "" {
		dir = a.activeProjectRoot()
	}
	a.setActiveGitRoot(dir)
	a.saveSession()
}

// Keep folders without a repository available to the editor and AI, but
// exclude them from Git pin targets once their status is known.
func (a *App) gitWorkspaceRoots() []engine.WorkspaceRoot {
	roots := a.eng.WorkspaceRoots()
	repos := roots[:0]
	for _, r := range roots {
		if status, known := a.gitStatusByRoot[r.Dir]; !known || status.IsRepo {
			repos = append(repos, r)
		}
	}
	return repos
}

func (a *App) gitRootBranch(r engine.WorkspaceRoot) string {
	status, known := a.gitStatusByRoot[r.Dir]
	if r.Dir == a.activeGitRoot && a.gitStatus.IsRepo {
		status, known = a.gitStatus, true
	}
	switch {
	case !known:
		return a.tr("读取中…", "Loading…")
	case !status.IsRepo:
		return a.tr("未使用 Git", "No Git repository")
	case status.Branch != "":
		return status.Branch
	default:
		return "HEAD"
	}
}

func (a *App) gitRepositoryMenu(m *ui.Menu) {
	if m.Item(a.tr("自动跟随当前文件", "Follow current file")).Checked(a.pinnedGitRoot == "").Chosen() {
		a.chooseGitRoot("")
	}
	m.Separator()
	for _, r := range a.gitWorkspaceRoots() {
		if m.Item(r.Name + "  (" + a.gitRootBranch(r) + ")").Checked(a.pinnedGitRoot == r.Dir).Chosen() {
			a.chooseGitRoot(r.Dir)
		}
	}
}

func (a *App) gitTargetName() string {
	return a.projectName(a.activeGitRoot)
}

func (a *App) gitTargetText() string {
	return a.gitTargetName() + "  ·  " + a.gitStatus.Branch
}

// Capture both the repository and branch shown in the confirmation. The
// action is invalid if a refresh or a workspace change replaced either.
func (a *App) confirmGitTarget(action, detail string, run func()) {
	if a.gitRepo == nil {
		return
	}
	if a.eng == nil || !a.eng.IsMultiRoot() {
		run()
		return
	}
	repo, branch := a.gitRepo, a.gitStatus.Branch
	body := a.gitTargetText() + "\n" + a.activeGitRoot + "\n\n" + detail
	a.openGitConfirmModal(a.tr("确认 Git 操作", "Confirm Git action"), body, action, false, func() {
		if a.gitRepo != repo || a.gitStatus.Branch != branch {
			a.notifyToast(action, a.tr("仓库或分支已改变，请重新确认。", "Repository or branch changed. Confirm again."), "warning")
			return
		}
		run()
	})
}

// A file-specific action must never send a path to a different, pinned
// repository. Ask before changing an explicit pin.
func (a *App) withFileRepository(path string, run func(string)) {
	root, rel := a.gitRepoPathFor(path)
	if a.pinnedGitRoot != "" && root != a.pinnedGitRoot {
		body := a.gitTargetText() + "  →  " + a.projectName(root) + "\n" + root + "\n" + rel
		a.openGitConfirmModal(a.tr("Git 仓库已固定", "Git repository pinned"), body,
			a.tr("固定到此仓库并继续", "Pin and continue"), false, func() {
				a.chooseGitRoot(root)
				if a.pinnedGitRoot == root {
					run(rel)
				}
			})
		return
	}
	if root != "" && root != a.activeGitRootDir() {
		a.setActiveGitRoot(root)
	}
	run(rel)
}

func (a *App) reviewWorkspaceFile(abs string) {
	a.openFileTab(abs)
	a.withFileRepository(abs, func(rel string) {
		a.page = 1
		if a.gitStatus.IsRepo {
			a.loadGitDiff(rel, false)
		}
	})
}

func (a *App) statusRepoButton(c *ui.Context, p theme.Palette) {
	name := a.gitTargetName()
	label := a.tr("Git 操作仓库 ", "Git repository ") + name
	ic, mode, color := theme.IconLocate, a.tr("跟随文件", "Follow file"), p.Accent
	if a.pinnedGitRoot != "" {
		ic, mode, color = theme.IconPin, a.tr("已固定", "Pinned"), p.Warning
	}
	width, _ := a.viewportSize(c)
	b := ui.ButtonBase(c.Key("sb-git-repo")).Height(25).Padding(0, 7).Gap(5).Radius(5).
		Background(color.Alpha(.12)).Cursor(ui.CursorPointer).Label(label).
		Tooltip(label + " · " + mode + "\n" + a.activeGitRoot)
	if b.Hovered() {
		b.Background(color.Alpha(.22))
	}
	b.Children(func() {
		theme.DrawIcon(c, ic, 12, color)
		if width >= 1220 {
			ui.Text(c, mode).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
		}
		ui.Text(c, name).FontSize(12).Bold().TextColor(color).MaxWidth(min(156, width*.12)).SingleLine().Ellipsis("…")
		theme.DrawIcon(c, theme.IconChevD, 9, color)
	})
	if b.Clicked() {
		a.gitRepoPickerOpen = true
	}
}

func shortWorkspaceBranch(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit || limit < 5 {
		return s
	}
	// Leave room for the issue key after a branch group like feature/.
	prefix := limit / 2
	if group, _, ok := strings.Cut(s, "/"); ok && limit >= 14 {
		prefix = min(limit-6, prefix+len([]rune(group))+1)
	}
	return string(r[:prefix]) + "…" + string(r[len(r)-(limit-prefix-1):])
}

func (a *App) gitRepoPicker(c *ui.Context, p theme.Palette) {
	w, h := a.viewportSize(c)
	wincFloatingCard(c, p, &a.gitRepoPickerOpen, min(w-32, 440), func() {
		ui.Column(c.Key("repo-picker")).FillWidth().Padding(10).Gap(6).Children(func() {
			ui.Text(c, a.tr("Git 操作仓库", "Git repository")).FontSize(13).Bold().TextColor(p.Text).Padding(3, 6)
			follow := ui.ButtonBase(c.Key("repo-auto")).FillWidth().Height(30).Padding(0, 8).Gap(7).Radius(5).Cursor(ui.CursorPointer)
			if follow.Hovered() {
				follow.Background(p.Hover)
			}
			follow.Children(func() {
				theme.DrawIcon(c, theme.IconLocate, 13, p.Accent)
				ui.Text(c, a.tr("自动跟随当前文件", "Follow current file")).Grow(1).FontSize(12).TextColor(p.Text)
				ui.Text(c, a.projectName(a.activeProjectRoot())).FontSize(11).MaxWidth(140).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
				if a.pinnedGitRoot == "" && (a.activeGitRoot == a.activeProjectRoot() || a.activeProjectRoot() == "") {
					theme.DrawIcon(c, theme.IconCheck, 12, p.Accent)
				}
			})
			if follow.Clicked() {
				a.chooseGitRoot("")
			}
			ui.Box(c).FillWidth().Height(1).Background(p.Border)
			ui.Scroll(c.Key("repo-picker-list")).FillWidth().MaxHeight(min(340, h-190)).Children(func() {
				ui.Column(c).FillWidth().Gap(2).Children(func() { a.repoRows(c, p, a.gitWorkspaceRoots()) })
			})
			ui.Text(c, a.tr("点击仓库可立即切换；点击右侧图钉可固定，切换文件时不自动跟随。", "Click a repository to switch; click the pin icon to lock it across file changes.")).
				FontSize(11).TextColor(p.TextMuted).FillWidth().Wrap().Padding(4, 6)
		})
	})
}

func (a *App) repoRows(c *ui.Context, p theme.Palette, roots []engine.WorkspaceRoot) {
	for _, r := range roots {
		active, pinned := r.Dir == a.activeGitRoot, r.Dir == a.pinnedGitRoot
		branch := a.gitRootBranch(r)
		switchLabel := a.tr("切换到仓库 ", "Switch Git to ") + r.Name
		pinLabel := a.tr("固定 Git 到 ", "Pin Git to ") + r.Name
		if pinned {
			pinLabel = a.tr("取消固定 ", "Unpin ") + r.Name
		}
		color := p.TextMuted
		if active {
			color = p.Accent
		}
		rowBox := ui.Row(c.Key("repo-row-"+r.Dir)).FillWidth().Height(30).Radius(5).Padding(0, 3, 0, 0).Gap(2).AlignItems(ui.Center)
		if active {
			rowBox.Background(p.CurrentFile)
		}
		rowBox.Children(func() {
			sw := ui.ButtonBase(c.Key("repo-switch-"+r.Dir)).Grow(1).MinWidth(0).Height(30).Radius(5).Padding(0, 8).
				Gap(7).Label(switchLabel).Tooltip(switchLabel + "\n" + branch + "\n" + r.Dir).Cursor(ui.CursorPointer)
			if !active && sw.Hovered() {
				sw.Background(p.Hover)
			}
			sw.Children(func() {
				theme.DrawIcon(c, theme.IconFolder, 12, color)
				ui.Text(c, r.Name).Bold().FontSize(11.5).TextColor(p.Text).Width(126).MinWidth(48).SingleLine().Ellipsis("…")
				theme.DrawIcon(c, theme.IconGit, 11, color)
				ui.Text(c, branch).FontSize(11).TextColor(color).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if active && !pinned {
					theme.DrawIcon(c, theme.IconCheck, 12, p.Accent)
				}
			})
			if sw.Clicked() {
				a.switchGitRoot(r.Dir)
			}

			pinCol := p.TextMuted
			if pinned {
				pinCol = p.Warning
			}
			pinBtn := ui.ButtonBase(c.Key("repo-pin-" + r.Dir)).Width(28).Height(24).Radius(4).Center().Shrink(0).
				Label(pinLabel).Tooltip(pinLabel).Cursor(ui.CursorPointer)
			if pinned {
				pinBtn.Background(p.Warning.Alpha(.16))
			}
			if pinBtn.Hovered() {
				if pinned {
					pinBtn.Background(p.Warning.Alpha(.26))
				} else {
					pinBtn.Background(p.Hover)
					pinCol = p.Text
				}
			}
			pinBtn.Children(func() {
				theme.DrawIcon(c, theme.IconPin, 12, pinCol)
			})
			if pinBtn.Clicked() {
				if pinned {
					a.chooseGitRoot("")
				} else {
					a.chooseGitRoot(r.Dir)
				}
			}
		})
	}
}

// workspaceStage renders the main editor/sidebar row directly. Multi-root Git
// repository status and switching are consolidated in the status bar picker.
func (a *App) workspaceStage(_ *ui.Context, _ theme.Palette, editors func()) {
	editors()
}
