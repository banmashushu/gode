package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/git"
	"gode/internal/pr"
	"gode/internal/theme"
)

type bpFlatItem struct {
	Name   string
	Remote bool
}

type branchPickerUIState struct {
	anchor      string // "center", "statusbar", "sidebar"
	focusName   string
	focusRemote bool
}

var (
	branchPickerStateMu sync.Mutex
	branchPickerStates  = map[*App]*branchPickerUIState{}
)

func (a *App) branchPickerState() *branchPickerUIState {
	branchPickerStateMu.Lock()
	defer branchPickerStateMu.Unlock()
	st, ok := branchPickerStates[a]
	if !ok {
		st = &branchPickerUIState{anchor: "center"}
		branchPickerStates[a] = st
	}
	return st
}

func (a *App) branchSortMode() git.BranchSortMode {
	if strings.EqualFold(strings.TrimSpace(a.cfg.GitBranchSort), string(git.BranchSortName)) {
		return git.BranchSortName
	}
	return git.BranchSortRecent
}

func (a *App) toggleBranchSortMode() {
	if a.branchSortMode() == git.BranchSortRecent {
		a.cfg.GitBranchSort = string(git.BranchSortName)
	} else {
		a.cfg.GitBranchSort = string(git.BranchSortRecent)
	}
	a.persistSettings()
}

// favoriteBranchRepoKey returns the canonical repository key used to store
// IDEA-style favorite branches. Linked worktrees share favorites with the main
// repository so starred branches stay consistent across worktree windows.
func (a *App) favoriteBranchRepoKey() string {
	for _, wt := range a.gitWorktrees {
		if wt.Main {
			if strings.TrimSpace(wt.CanonicalPath) != "" {
				return wt.CanonicalPath
			}
			if strings.TrimSpace(wt.Path) != "" {
				return wt.Path
			}
		}
	}
	if a.gitRepo != nil {
		return a.gitRepo.Root()
	}
	if a.eng != nil {
		return a.eng.RootDir()
	}
	return ""
}

func (a *App) isFavoriteBranch(name string, remote bool) bool {
	repoKey := a.favoriteBranchRepoKey()
	if repoKey == "" {
		return false
	}
	return a.cfg.IsFavoriteBranch(repoKey, name, remote)
}

func (a *App) toggleFavoriteBranch(name string, remote bool) {
	name = strings.TrimSpace(name)
	repoKey := a.favoriteBranchRepoKey()
	if name == "" || repoKey == "" {
		return
	}
	nowFav := a.cfg.ToggleFavoriteBranch(repoKey, name, remote)
	a.persistSettings()
	a.gitLogState().invalidateBranchCache()
	if nowFav {
		a.statusMsg = fmt.Sprintf(a.tr("已收藏分支 %s", "Added %s to Favorites"), name)
	} else {
		a.statusMsg = fmt.Sprintf(a.tr("已取消收藏分支 %s", "Removed %s from Favorites"), name)
	}
}

func (a *App) annotateBranchFavorites(branches []git.BranchInfo) []git.BranchInfo {
	if len(branches) == 0 {
		return nil
	}
	set := a.cfg.FavoriteBranchSet(a.favoriteBranchRepoKey())
	out := make([]git.BranchInfo, len(branches))
	for i, b := range branches {
		if len(set) > 0 {
			b.Favorite = set[config.FavoriteBranchKey(b.Name, b.Remote)]
		} else {
			b.Favorite = false
		}
		out[i] = b
	}
	return out
}

func (a *App) collectFavoriteBranches(local, remote []git.BranchInfo, sortMode git.BranchSortMode) []git.BranchInfo {
	var favLocal, favRemote []git.BranchInfo
	for _, b := range local {
		if b.Favorite {
			favLocal = append(favLocal, b)
		}
	}
	for _, b := range remote {
		if b.Favorite {
			favRemote = append(favRemote, b)
		}
	}
	if len(favLocal) == 0 && len(favRemote) == 0 {
		return nil
	}
	favLocal = git.SortBranches(favLocal, sortMode)
	favRemote = git.SortBranches(favRemote, sortMode)
	out := make([]git.BranchInfo, 0, len(favLocal)+len(favRemote))
	out = append(out, favLocal...)
	out = append(out, favRemote...)
	return out
}

func (a *App) renderBranchStarButton(c *ui.Context, p theme.Palette, key string, info git.BranchInfo, rowActive bool, size float32) bool {
	isFav := info.Favorite || a.isFavoriteBranch(info.Name, info.Remote)
	tip := a.tr("收藏分支 (Add to Favorites)", "Add to Favorites")
	if isFav {
		tip = a.tr("取消收藏 (Remove from Favorites)", "Remove from Favorites")
	}
	slotW := size + 5
	btn := ui.Row(c.Key(key)).Width(slotW).Height(18).Center().Shrink(0).Radius(3.5).
		Cursor(ui.CursorPointer).Label(tip + ": " + info.Name).Transition(theme.HoverTransition())
	btnHovered := btn.Hovered()
	if isFav || rowActive || btnHovered {
		btn.Tooltip(tip)
	}
	if btnHovered {
		btn.Background(p.Warning.Alpha(0.14))
	}
	btn.Children(func() {
		if isFav {
			theme.DrawIcon(c, theme.IconStarFill, size, p.Warning)
		} else if btnHovered {
			theme.DrawIcon(c, theme.IconStar, size, p.Warning)
		} else if rowActive {
			theme.DrawIcon(c, theme.IconStar, size, p.TextDim.Alpha(0.75))
		}
	})
	if btn.Clicked() {
		a.toggleFavoriteBranch(info.Name, info.Remote)
		return true
	}
	return false
}

func (a *App) expandBranchPrefixFolders(branchName string) {
	parts := strings.Split(strings.TrimSpace(branchName), "/")
	if len(parts) < 2 {
		return
	}
	accum := ""
	for i := 0; i < len(parts)-1; i++ {
		if accum == "" {
			accum = parts[i]
		} else {
			accum += "/" + parts[i]
		}
		key := "local/" + accum
		if a.branchPickerCollapsed != nil {
			delete(a.branchPickerCollapsed, key)
		}
		if a.btCollapsed != nil {
			delete(a.btCollapsed, key)
		}
	}
}

func (a *App) openBranchPickerModal() {
	a.openBranchPickerAt("center")
}

func (a *App) openBranchPickerAt(anchor string) {
	if anchor == "" {
		anchor = "center"
	}
	st := a.branchPickerState()
	st.anchor = anchor
	st.focusName = strings.TrimSpace(a.gitStatus.Branch)
	st.focusRemote = false
	a.branchPickerOpen = true
	a.branchPickerQuery = ""
	a.branchPickerSelected = ""
	a.branchPickerSelRemote = false
	if a.branchPickerCollapsed == nil {
		a.branchPickerCollapsed = map[string]bool{
			"_tags": true,
		}
	}
	a.refreshGit()
}

func (a *App) openNewBranchForm(isWorktree bool) {
	base := a.gitStatus.Branch
	if base == "" {
		base = "HEAD"
	}
	a.openNewBranchFormFrom(base, isWorktree, "")
}

func sanitizeWTSuffix(name string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		return "wt"
	}
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-' {
			if r == '-' {
				if !prevDash && b.Len() > 0 {
					b.WriteRune('-')
					prevDash = true
				}
				continue
			}
			b.WriteRune(r)
			prevDash = false
		} else {
			if !prevDash && b.Len() > 0 {
				b.WriteRune('-')
				prevDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "wt"
	}
	return out
}

func (a *App) defaultWorktreePath(branch string) string {
	suffix := strings.TrimSpace(branch)
	for _, rb := range a.gitRemoteBranches {
		if rb.Name == suffix {
			if _, short, ok := git.SplitRemoteBranch(suffix); ok {
				suffix = short
			}
			break
		}
	}
	wtSuffix := sanitizeWTSuffix(suffix)
	gitRoot := ""
	if a.gitRepo != nil {
		gitRoot = a.gitRepo.Root()
	}
	if gitRoot == "" && a.eng != nil {
		gitRoot = a.eng.RootDir()
	}
	baseDir := filepath.Base(gitRoot)
	if baseDir == "" || baseDir == "." || baseDir == string(filepath.Separator) {
		baseDir = "repo"
	}
	return filepath.Join("..", baseDir+"-"+wtSuffix)
}

func (a *App) worktreeTooltip(w git.WorktreeInfo) string {
	parts := []string{w.Path}
	if w.Branch != "" {
		parts = append(parts, a.tr("分支: ", "Branch: ")+w.Branch)
	} else if w.Detached && w.HeadSHA != "" {
		parts = append(parts, a.tr("游离 HEAD: ", "Detached HEAD: ")+w.HeadSHA)
	}
	if w.Locked {
		lockTxt := a.tr("已锁定", "Locked")
		if strings.TrimSpace(w.LockReason) != "" {
			lockTxt += ": " + strings.TrimSpace(w.LockReason)
		}
		parts = append(parts, lockTxt)
	}
	if w.Prunable {
		pruneTxt := a.tr("目录已失效 (可清理)", "Prunable (missing directory)")
		if strings.TrimSpace(w.PruneReason) != "" {
			pruneTxt += ": " + strings.TrimSpace(w.PruneReason)
		}
		parts = append(parts, pruneTxt)
	}
	return strings.Join(parts, "\n")
}

func (a *App) worktreeContextMenu(c *ui.Context, m *ui.Menu, w git.WorktreeInfo, isCur, closePicker bool) {
	targetRepo := a.gitRepo
	done := func() {
		if closePicker {
			a.branchPickerOpen = false
		}
	}
	wt := w
	if m.Item(a.tr("在新窗口打开", "Open in New Window")).Disabled(wt.Prunable).Chosen() {
		done()
		a.openWorkspaceInNewWindow(wt.Path)
	}
	if m.Item(a.tr("在当前窗口切换", "Switch in Current Window")).Disabled(isCur || wt.Prunable).Chosen() {
		done()
		a.switchWorkspace(wt.Path)
	}
	m.Separator()
	revealLabel := a.tr("在文件管理器中显示", "Reveal in File Manager")
	if runtime.GOOS == "darwin" {
		revealLabel = a.tr("在访达中显示", "Reveal in Finder")
	}
	if m.Item(revealLabel).Disabled(wt.Prunable).Chosen() {
		done()
		a.openWorktreeInFinder(wt.Path)
	}
	if m.Item(a.tr("在终端中打开", "Open in Terminal")).Disabled(wt.Prunable).Chosen() {
		done()
		a.openWorktreeInTerminal(wt.Path)
	}
	if m.Item(a.tr("复制路径", "Copy Path")).Chosen() {
		c.WriteClipboard(wt.Path)
		a.notifyToast(a.tr("已复制路径", "Path Copied"), wt.Path, "info")
	}
	m.Separator()
	if wt.Locked {
		if m.Item(a.tr("解锁工作树 (Unlock)", "Unlock Worktree")).Disabled(wt.Main).Chosen() {
			done()
			a.runGitOp(a.tr("解锁工作树 ", "Unlock Worktree ")+wt.Name, func(ctx context.Context) error {
				return targetRepo.UnlockWorktree(ctx, wt.Path)
			})
		}
	} else {
		if m.Item(a.tr("锁定工作树... (Lock)", "Lock Worktree...")).Disabled(wt.Main || wt.Prunable).Chosen() {
			done()
			a.openWorktreeLockModal(wt)
		}
	}
	if m.Item(a.tr("移动工作树路径... (Move)", "Move Worktree...")).Disabled(wt.Main || isCur || wt.Prunable).Chosen() {
		done()
		a.openWorktreeMoveModal(wt)
	}
	if m.Item(a.tr("清理无效工作树 (Prune)", "Prune Worktrees")).Chosen() {
		done()
		a.runGitOp(a.tr("清理无效工作树", "Prune Worktrees"), func(ctx context.Context) error {
			return targetRepo.PruneWorktrees(ctx)
		})
	}
	m.Separator()
	if m.Item(a.tr("移除工作树... (Remove)", "Remove Worktree...")).Disabled(wt.Main || isCur).Danger().Chosen() {
		done()
		a.openWorktreeRemoveModal(wt)
	}
}

func (a *App) openNewBranchFormFrom(base string, isWorktree bool, suggestedName string) {
	a.branchPickerOpen = false
	a.newBranchOpen = true
	a.newBranchIsWT = isWorktree
	a.newBranchName = strings.TrimSpace(suggestedName)
	base = strings.TrimSpace(base)
	if base == "" {
		base = a.gitStatus.Branch
	}
	if base == "" {
		base = "HEAD"
	}
	a.newBranchBase = base
	a.newBranchCheckout = true
	a.newBranchWTExisting = false
	a.newBranchWTPathEdited = false
	a.newBranchWTPostAction = "newwin"
	a.newBranchWTPath = a.defaultWorktreePath(a.newBranchName)
}

func (a *App) openNewWorktreeFormForBranch(branch string, existing bool) {
	branch = strings.TrimSpace(branch)
	a.openNewBranchFormFrom(branch, true, branch)
	a.newBranchWTExisting = existing
	a.newBranchWTPathEdited = false
	a.newBranchWTPath = a.defaultWorktreePath(branch)
}

func (a *App) openRenameBranchModal(target string) {
	target = strings.TrimSpace(target)
	if target == "" {
		return
	}
	a.branchPickerOpen = false
	a.branchRenameOpen = true
	a.branchRenameOld = target
	a.branchRenameNew = target
}

func (a *App) checkoutBranch(target string, isRemote bool) {
	target = strings.TrimSpace(target)
	if target == "" || a.gitRepo == nil {
		return
	}
	a.confirmGitTarget(a.tr("切换分支", "Checkout"), a.gitStatus.Branch+"  →  "+target, func() {
		repo := a.gitRepo
		if isRemote {
			_, localName, ok := git.SplitRemoteBranch(target)
			label := a.tr("检出远程分支 ", "Checkout ") + target
			if ok {
				label = a.tr("检出远程分支 ", "Checkout ") + localName
				a.expandBranchPrefixFolders(localName)
			}
			a.runGitOp(label, func(ctx context.Context) error {
				return repo.CheckoutRemote(ctx, target)
			})
			return
		}
		a.expandBranchPrefixFolders(target)
		a.runGitOp(a.tr("切换分支 ", "Checkout ")+target, func(ctx context.Context) error {
			return repo.Checkout(ctx, target)
		})
	})
}

func (a *App) runGitConflictAwareOp(label string, fn func(ctx context.Context) error) {
	repo := a.gitRepo
	headless := a.isHeadless()
	a.runGitOp(label, func(ctx context.Context) error {
		err := fn(ctx)
		if err != nil && repo != nil {
			st := repo.Status(ctx)
			if len(st.Conflicts) > 0 {
				apply := func() {
					if a.gitRepo != repo {
						return
					}
					a.gitStatus = st
					a.openConflictsDialog()
				}
				if headless {
					apply()
				} else {
					a.postUI(apply)
				}
				return fmt.Errorf(a.tr("发现 %d 个冲突文件，请解决冲突", "Found %d conflicted file(s); please resolve conflicts"), len(st.Conflicts))
			}
		}
		return err
	})
}

func (a *App) mergeBranchIntoCurrent(target string) {
	a.mergeBranchWithOptions(target, false, false)
}

func (a *App) mergeBranchWithOptions(target string, noFF, squash bool) {
	target = strings.TrimSpace(target)
	if target == "" || a.gitRepo == nil {
		return
	}
	label := a.tr("合并 ", "Merge ") + target
	if squash {
		label = a.tr("压缩合并 ", "Squash Merge ") + target
	} else if noFF {
		label = a.tr("非快进合并 ", "Merge --no-ff ") + target
	}
	a.confirmGitTarget(a.tr("合并", "Merge"), label+"  →  "+a.gitStatus.Branch, func() {
		repo := a.gitRepo
		a.runGitConflictAwareOp(label, func(ctx context.Context) error {
			if !noFF && !squash {
				return repo.Merge(ctx, target)
			}
			return repo.MergeWithOptions(ctx, target, noFF, squash)
		})
	})
}

func (a *App) rebaseCurrentOnto(target string) {
	targetRepo := a.gitRepo
	target = strings.TrimSpace(target)
	if target == "" || a.gitRepo == nil {
		return
	}
	a.runGitConflictAwareOp(a.tr("变基到 ", "Rebase onto ")+target, func(ctx context.Context) error {
		return targetRepo.Rebase(ctx, target)
	})
}

func (a *App) checkoutAndRebaseBranchOntoCurrent(target string) {
	targetRepo := a.gitRepo
	target = strings.TrimSpace(target)
	onto := strings.TrimSpace(a.gitStatus.Branch)
	if target == "" || onto == "" || target == onto || a.gitRepo == nil {
		return
	}
	a.runGitConflictAwareOp(fmt.Sprintf(a.tr("检出 %s 并变基到 %s", "Checkout %s & Rebase onto %s"), target, onto), func(ctx context.Context) error {
		return targetRepo.CheckoutAndRebaseOnto(ctx, target, onto)
	})
}

func (a *App) updateBranch(target string) {
	target = strings.TrimSpace(target)
	if target == "" || a.gitRepo == nil {
		return
	}
	a.triggerGitPull(target, git.PullStrategyAuto)
}

func (a *App) pushBranch(target string) {
	target = strings.TrimSpace(target)
	if target == "" || a.gitRepo == nil {
		return
	}
	a.openGitPushDialog(target)
}

func (a *App) compareBranchWithCurrent(target string) {
	target = strings.TrimSpace(target)
	if target == "" || a.gitRepo == nil {
		return
	}
	base := strings.TrimSpace(a.gitStatus.Branch)
	if base == "" {
		base = "HEAD"
	}
	a.branchPickerOpen = false
	a.openCompareRefsDiffTab(base, target)
}

func (a *App) showBranchInGitLog(target string) {
	target = strings.TrimSpace(target)
	if target == "" {
		return
	}
	a.branchPickerOpen = false
	a.gitCompareTarget = ""
	a.gitCompareSide = ""
	a.gitCompareResult = nil
	a.gitBranchFilter = target
	a.openGitLogPanel()
}

func (a *App) deleteLocalBranch(target string, force bool) {
	targetRepo := a.gitRepo
	target = strings.TrimSpace(target)
	if target == "" || a.gitRepo == nil {
		return
	}
	repoKey := a.favoriteBranchRepoKey()
	cleanupFav := func() {
		fn := func() {
			if a.cfg.IsFavoriteBranch(repoKey, target, false) {
				a.cfg.RemoveFavoriteBranch(repoKey, target, false)
				a.persistSettings()
				a.gitLogState().invalidateBranchCache()
			}
		}
		if a.win == nil {
			fn()
		} else {
			a.postUI(fn)
		}
	}
	if force {
		a.runGitOp(a.tr("强制删除分支 ", "Force Delete ")+target, func(ctx context.Context) error {
			err := targetRepo.ForceDeleteBranch(ctx, target)
			if err == nil {
				cleanupFav()
			}
			return err
		})
		return
	}
	repo := a.gitRepo
	win := a.win
	a.runGitOp(a.tr("删除分支 ", "Delete ")+target, func(ctx context.Context) error {
		err := repo.DeleteBranch(ctx, target)
		if err == nil {
			cleanupFav()
			return nil
		}
		if err != nil && git.IsBranchNotFullyMergedError(err) {
			openPrompt := func() {
				a.openGitConfirmModal(
					a.tr("分支尚未完全合入 — 是否强制删除？", "Branch Not Fully Merged — Force Delete?"),
					fmt.Sprintf(
						a.tr("分支 '%s' 包含尚未合入当前分支的提交（如果该分支已通过 Squash / Rebase Merge 合入主干，可安全强制删除）。是否改为执行强制删除 (git branch -D)？",
							"Branch '%s' has commits not merged into the current branch (safe to force-delete if already merged via Squash/Rebase). Force delete with `git branch -D`?"),
						target,
					),
					a.tr("强制删除 (-D)", "Force Delete (-D)"),
					true,
					func() {
						a.deleteLocalBranch(target, true)
					},
				)
			}
			if win != nil {
				win.Update(openPrompt)
			} else {
				openPrompt()
			}
			return fmt.Errorf(a.tr("分支 '%s' 包含未合入提交，请在弹窗中确认是否强制删除 (-D)", "Branch '%s' is not fully merged; confirm force delete (-D) in the dialog"), target)
		}
		return err
	})
}

func (a *App) deleteRemoteBranch(remoteRef string) {
	targetRepo := a.gitRepo
	remoteRef = strings.TrimSpace(remoteRef)
	if remoteRef == "" || a.gitRepo == nil {
		return
	}
	repoKey := a.favoriteBranchRepoKey()
	a.runGitOp(a.tr("删除远程分支 ", "Delete Remote ")+remoteRef, func(ctx context.Context) error {
		err := targetRepo.DeleteRemoteBranch(ctx, remoteRef)
		if err == nil {
			fn := func() {
				if a.cfg.IsFavoriteBranch(repoKey, remoteRef, true) {
					a.cfg.RemoveFavoriteBranch(repoKey, remoteRef, true)
					a.persistSettings()
					a.gitLogState().invalidateBranchCache()
				}
			}
			if a.win == nil {
				fn()
			} else {
				a.postUI(fn)
			}
		}
		return err
	})
}

// branchContextMenu populates an IntelliJ IDEA + Winc-style right-click context
// menu for any local or remote branch. Shared by both the Branch Picker popup
// and the Git Log left Branch Tree.
func (a *App) branchContextMenu(c *ui.Context, m *ui.Menu, info git.BranchInfo, closePicker bool) {
	target := info.Name
	curBranch := strings.TrimSpace(a.gitStatus.Branch)
	isCur := !info.Remote && (info.Current || (curBranch != "" && target == curBranch))
	curLabel := curBranch
	if curLabel == "" {
		curLabel = "HEAD"
	}
	done := func() {
		if closePicker {
			a.branchPickerOpen = false
		}
	}
	isFav := info.Favorite || a.isFavoriteBranch(target, info.Remote)
	favMenuLabel := a.tr("收藏分支 (Add to Favorites)", "Add to Favorites")
	if isFav {
		favMenuLabel = a.tr("取消收藏 (Remove from Favorites)", "Remove from Favorites")
	}

	if !info.Remote {
		inOtherWT := info.WorktreePath != "" && a.gitRepo != nil && !git.SamePath(info.WorktreePath, a.gitRepo.Root())
		if inOtherWT {
			wtPath := info.WorktreePath
			if m.Item(a.tr("在新窗口打开所在工作树", "Open Worktree in New Window")).Chosen() {
				done()
				a.openWorkspaceInNewWindow(wtPath)
			}
			if m.Item(a.tr("在当前窗口切换到所在工作树", "Switch to Worktree in Current Window")).Chosen() {
				done()
				a.switchWorkspace(wtPath)
			}
			if wtInfo, ok := a.findWorktreeByPath(wtPath); ok {
				if m.Item(a.tr("移除所在工作树...", "Remove Worktree...")).Danger().Chosen() {
					done()
					a.openWorktreeRemoveModal(wtInfo)
				}
			}
			m.Separator()
		} else if !isCur {
			if m.Item(a.tr("检出分支 (Checkout)", "Checkout")).Chosen() {
				done()
				a.checkoutBranch(target, false)
			}
			if curBranch != "" {
				if m.Item(fmt.Sprintf(a.tr("检出并变基到 '%s'", "Checkout and Rebase onto '%s'"), curLabel)).Chosen() {
					done()
					a.checkoutAndRebaseBranchOntoCurrent(target)
				}
			}
			if m.Item(a.tr("检出此分支到新工作树...", "Checkout in New Worktree...")).Chosen() {
				a.openNewWorktreeFormForBranch(target, true)
			}
		}
		if m.Item(a.tr("基于此分支新建分支...", "New Branch from Here...")).Chosen() {
			a.openNewBranchFormFrom(target, false, "")
		}
		if m.Item(a.tr("基于此分支新建工作树...", "New Worktree from Here...")).Chosen() {
			a.openNewBranchFormFrom(target, true, "")
		}
		m.Separator()
		canUpdate := isCur || strings.TrimSpace(info.Upstream) != ""
		if canUpdate {
			if m.Item(a.tr("拉取更新 (Update / Pull)", "Update / Pull")).Chosen() {
				done()
				a.updateBranch(target)
			}
			if isCur {
				m.Submenu(a.tr("按策略拉取", "Pull with Strategy"), func(sub *ui.Menu) {
					a.pullStrategyMenu(sub, target)
				})
			}
		}
		if m.Item(a.tr("推送到远程 (Push...)", "Push...")).Chosen() {
			done()
			a.openGitPushDialog(target)
		}
		if m.Item(a.tr("设置上游分支...", "Set Upstream...")).Chosen() {
			done()
			a.openGitSetUpstreamModal(target, info.Upstream)
		}
		bPR := a.findCachedPRForBranch(target)
		hasOpenPR := bPR != nil && (bPR.State == pr.StateOpen || bPR.State == pr.StateDraft)
		if bPR != nil {
			prCopy := *bPR
			if m.Item(fmt.Sprintf(a.tr("查看关联 PR #%d", "View Pull Request #%d"), prCopy.Number)).Chosen() {
				done()
				a.openPRTab(prCopy.Number, &prCopy)
			}
		}
		if !hasOpenPR {
			if m.Item(a.tr("创建 Pull Request...", "Create Pull Request...")).Chosen() {
				done()
				a.openCreatePRModal(target)
			}
		}
		if !isCur {
			m.Separator()
			if m.Item(fmt.Sprintf(a.tr("合并到 '%s' (Merge)", "Merge into '%s'"), curLabel)).Chosen() {
				done()
				a.mergeBranchIntoCurrent(target)
			}
			m.Submenu(a.tr("合并选项", "Merge Options"), func(sub *ui.Menu) {
				if sub.Item(a.tr("--no-ff 保留合并记录", "Merge (--no-ff)")).Chosen() {
					done()
					a.mergeBranchWithOptions(target, true, false)
				}
				if sub.Item(a.tr("--squash 压缩合并", "Squash Merge (--squash)")).Chosen() {
					done()
					a.mergeBranchWithOptions(target, false, true)
				}
			})
			if m.Item(fmt.Sprintf(a.tr("变基 '%s' 到此分支 (Rebase)", "Rebase '%s' onto Here"), curLabel)).Chosen() {
				done()
				a.rebaseCurrentOnto(target)
			}
			if m.Item(fmt.Sprintf(a.tr("与 '%s' 对比提交 (Compare Commits)", "Compare Commits with '%s'"), curLabel)).Chosen() {
				done()
				a.openGitBranchCompare(target, "incoming")
			}
			if m.Item(fmt.Sprintf(a.tr("与 '%s' 对比文件差异 (Compare Files)", "Compare Files with '%s'"), curLabel)).Chosen() {
				a.compareBranchWithCurrent(target)
			}
		}
		if closePicker {
			if m.Item(a.tr("在 Git Log 中查看历史", "Show in Git Log")).Chosen() {
				a.showBranchInGitLog(target)
			}
		}
		m.Separator()
		if m.Item(favMenuLabel).Chosen() {
			a.toggleFavoriteBranch(target, false)
		}
		if m.Item(a.tr("重命名分支...", "Rename...")).Chosen() {
			a.openRenameBranchModal(target)
		}
		if m.Item(a.tr("复制分支名", "Copy Branch Name")).Chosen() {
			c.WriteClipboard(target)
			a.notifyToast(a.tr("已复制分支名", "Branch Copied"), target, "info")
		}
		if !isCur && !inOtherWT {
			m.Separator()
			if m.Item(a.tr("删除本地分支 (Delete)", "Delete Branch")).Chosen() {
				done()
				a.deleteLocalBranch(target, false)
			}
			if m.Item(a.tr("强制删除分支 (Force Delete)", "Force Delete Branch")).Danger().Chosen() {
				done()
				a.deleteLocalBranch(target, true)
			}
		}
		return
	}

	// Remote branch context menu
	_, shortName, _ := git.SplitRemoteBranch(target)
	if m.Item(a.tr("检出为本地分支 (Checkout)", "Checkout")).Chosen() {
		done()
		a.checkoutBranch(target, true)
	}
	if m.Item(a.tr("检出为新本地分支...", "New Branch from Here...")).Chosen() {
		a.openNewBranchFormFrom(target, false, shortName)
	}
	if m.Item(a.tr("检出远程分支到新工作树...", "Checkout Remote in New Worktree...")).Chosen() {
		a.openNewWorktreeFormForBranch(target, true)
	}
	if m.Item(a.tr("基于此分支新建工作树...", "New Worktree from Here...")).Chosen() {
		a.openNewBranchFormFrom(target, true, shortName)
	}
	if bPR := a.findCachedPRForBranch(target); bPR != nil {
		prCopy := *bPR
		if m.Item(fmt.Sprintf(a.tr("查看关联 PR #%d", "View Pull Request #%d"), prCopy.Number)).Chosen() {
			done()
			a.openPRTab(prCopy.Number, &prCopy)
		}
	}
	m.Separator()
	if m.Item(fmt.Sprintf(a.tr("合并到 '%s' (Merge)", "Merge into '%s'"), curLabel)).Chosen() {
		done()
		a.mergeBranchIntoCurrent(target)
	}
	m.Submenu(a.tr("合并选项", "Merge Options"), func(sub *ui.Menu) {
		if sub.Item(a.tr("--no-ff 保留合并记录", "Merge (--no-ff)")).Chosen() {
			done()
			a.mergeBranchWithOptions(target, true, false)
		}
		if sub.Item(a.tr("--squash 压缩合并", "Squash Merge (--squash)")).Chosen() {
			done()
			a.mergeBranchWithOptions(target, false, true)
		}
	})
	if m.Item(fmt.Sprintf(a.tr("变基 '%s' 到此分支 (Rebase)", "Rebase '%s' onto Here"), curLabel)).Chosen() {
		done()
		a.rebaseCurrentOnto(target)
	}
	if m.Item(fmt.Sprintf(a.tr("与 '%s' 对比提交 (Compare Commits)", "Compare Commits with '%s'"), curLabel)).Chosen() {
		done()
		a.openGitBranchCompare(target, "incoming")
	}
	if m.Item(fmt.Sprintf(a.tr("与 '%s' 对比文件差异 (Compare Files)", "Compare Files with '%s'"), curLabel)).Chosen() {
		a.compareBranchWithCurrent(target)
	}
	if closePicker {
		if m.Item(a.tr("在 Git Log 中查看历史", "Show in Git Log")).Chosen() {
			a.showBranchInGitLog(target)
		}
	}
	m.Separator()
	if m.Item(favMenuLabel).Chosen() {
		a.toggleFavoriteBranch(target, true)
	}
	if m.Item(a.tr("复制分支名", "Copy Branch Name")).Chosen() {
		c.WriteClipboard(target)
		a.notifyToast(a.tr("已复制分支名", "Branch Copied"), target, "info")
	}
	m.Separator()
	if m.Item(a.tr("删除远程分支 (Delete Remote)", "Delete Remote Branch")).Danger().Chosen() {
		done()
		a.deleteRemoteBranch(target)
	}
}

func countPrefixLeaves(node *git.PrefixNode) int {
	if node == nil {
		return 0
	}
	total := len(node.Leaves)
	for _, d := range node.Dirs {
		total += countPrefixLeaves(d)
	}
	return total
}

// branchPickerModal renders an IntelliJ IDEA + Winc-style Git Branches Popup:
//   - Single clean search bar (no duplicate search icons) + compact Pull/Push/Fetch/New toolbar
//   - '/' prefix-grouped collapsible Branch Tree for Local & Remote branches, Worktrees & Tags
//   - Strict single-line truncation with tooltips (never wraps or overlaps adjacent rows)
//   - Clicking a branch opens its IDEA-style contextual Action Pane instead of switching directly
//   - Right-clicking any branch opens the full IDEA/Winc Git context menu
func (a *App) branchPickerModal(c *ui.Context, p theme.Palette) {
	targetRepo := a.gitRepo
	if !a.branchPickerOpen {
		return
	}
	if a.branchPickerCollapsed == nil {
		a.branchPickerCollapsed = map[string]bool{"_tags": true}
	}

	allLocal := a.annotateBranchFavorites(a.gitLocalBranches)
	allRemote := a.annotateBranchFavorites(a.gitRemoteBranches)
	localByName := make(map[string]git.BranchInfo, len(allLocal))
	for _, b := range allLocal {
		localByName[b.Name] = b
	}
	remoteByName := make(map[string]git.BranchInfo, len(allRemote))
	for _, b := range allRemote {
		remoteByName[b.Name] = b
	}

	var selInfo git.BranchInfo
	hasSelection := false
	if a.branchPickerSelected != "" {
		if a.branchPickerSelRemote {
			if info, ok := remoteByName[a.branchPickerSelected]; ok {
				selInfo = info
				hasSelection = true
			}
		} else {
			if info, ok := localByName[a.branchPickerSelected]; ok {
				selInfo = info
				hasSelection = true
			}
		}
		if !hasSelection {
			a.branchPickerSelected = ""
			a.branchPickerSelRemote = false
		}
	}

	bpSt := a.branchPickerState()
	sortMode := a.branchSortMode()
	q := strings.ToLower(strings.TrimSpace(a.branchPickerQuery))

	// Build filtered local/remote lists & trees once for both keyboard navigation and rendering.
	var filteredLocal []git.BranchInfo
	for _, b := range allLocal {
		if q != "" && !strings.Contains(strings.ToLower(b.Name), q) {
			continue
		}
		filteredLocal = append(filteredLocal, b)
	}
	var filteredRemote []git.BranchInfo
	for _, b := range allRemote {
		if q != "" && !strings.Contains(strings.ToLower(b.Name), q) {
			continue
		}
		filteredRemote = append(filteredRemote, b)
	}
	var matchedTags []string
	for _, tg := range a.gitTags {
		if q != "" && !strings.Contains(strings.ToLower(tg), q) {
			continue
		}
		matchedTags = append(matchedTags, tg)
	}
	favoriteItems := a.collectFavoriteBranches(filteredLocal, filteredRemote, sortMode)
	localTree := git.BuildSortedPrefixTree(filteredLocal, sortMode)
	remoteTree := git.BuildSortedPrefixTree(filteredRemote, sortMode)

	// Flatten visible branch order for silky IDEA ↑/↓/→/←/Enter keyboard flow.
	var visibleBranches []bpFlatItem
	seenVisible := make(map[bpFlatItem]bool, len(filteredLocal)+len(filteredRemote))
	appendVisible := func(name string, remote bool) {
		it := bpFlatItem{Name: name, Remote: remote}
		if seenVisible[it] {
			return
		}
		seenVisible[it] = true
		visibleBranches = append(visibleBranches, it)
	}
	var collectFlat func(node *git.PrefixNode, scope string, isRemote bool)
	collectFlat = func(node *git.PrefixNode, scope string, isRemote bool) {
		if node == nil {
			return
		}
		emitDir := func(d *git.PrefixNode) {
			key := scope + "/" + d.FullPath
			if q != "" || !a.branchPickerCollapsed[key] {
				collectFlat(d, scope, isRemote)
			}
		}
		if len(node.Items) > 0 {
			for _, it := range node.Items {
				if it.Leaf != nil {
					appendVisible(it.Leaf.Full, isRemote)
				} else if it.Dir != nil {
					emitDir(it.Dir)
				}
			}
			return
		}
		for _, lf := range node.Leaves {
			appendVisible(lf.Full, isRemote)
		}
		for _, d := range node.Dirs {
			emitDir(d)
		}
	}
	if len(favoriteItems) > 0 && (q != "" || !a.branchPickerCollapsed["_fav"]) {
		for _, fb := range favoriteItems {
			appendVisible(fb.Name, fb.Remote)
		}
	}
	if q != "" || !a.branchPickerCollapsed["_local"] {
		collectFlat(localTree, "local", false)
	}
	if len(filteredRemote) > 0 && (q != "" || !a.branchPickerCollapsed["_remote"]) {
		collectFlat(remoteTree, "remote", true)
	}

	focusIdx := -1
	for i, it := range visibleBranches {
		if it.Name == bpSt.focusName && it.Remote == bpSt.focusRemote {
			focusIdx = i
			break
		}
	}
	if focusIdx < 0 && len(visibleBranches) > 0 {
		focusIdx = 0
		bpSt.focusName = visibleBranches[0].Name
		bpSt.focusRemote = visibleBranches[0].Remote
	}

	actionOnLeft := bpSt.anchor == "statusbar"
	if len(visibleBranches) > 0 {
		if c.Shortcut(0, ui.KeyDown) {
			focusIdx = (focusIdx + 1) % len(visibleBranches)
			bpSt.focusName = visibleBranches[focusIdx].Name
			bpSt.focusRemote = visibleBranches[focusIdx].Remote
			if hasSelection {
				a.branchPickerSelected = bpSt.focusName
				a.branchPickerSelRemote = bpSt.focusRemote
			}
		} else if c.Shortcut(0, ui.KeyUp) {
			focusIdx = (focusIdx - 1 + len(visibleBranches)) % len(visibleBranches)
			bpSt.focusName = visibleBranches[focusIdx].Name
			bpSt.focusRemote = visibleBranches[focusIdx].Remote
			if hasSelection {
				a.branchPickerSelected = bpSt.focusName
				a.branchPickerSelRemote = bpSt.focusRemote
			}
		}
	}
	openActionKey := ui.KeyRight
	closeActionKey := ui.KeyLeft
	if actionOnLeft {
		openActionKey = ui.KeyLeft
		closeActionKey = ui.KeyRight
	}
	if focusIdx >= 0 && focusIdx < len(visibleBranches) {
		curItem := visibleBranches[focusIdx]
		if c.Shortcut(0, openActionKey) {
			a.branchPickerSelected = curItem.Name
			a.branchPickerSelRemote = curItem.Remote
		} else if c.Shortcut(0, closeActionKey) && a.branchPickerSelected != "" {
			a.branchPickerSelected = ""
			a.branchPickerSelRemote = false
		} else if c.Shortcut(0, ui.KeyEnter) {
			if a.branchPickerSelected == curItem.Name && a.branchPickerSelRemote == curItem.Remote {
				if curItem.Remote {
					a.branchPickerOpen = false
					a.checkoutBranch(curItem.Name, true)
					return
				}
				if info, ok := localByName[curItem.Name]; ok {
					inOtherWT := info.WorktreePath != "" && a.gitRepo != nil && !git.SamePath(info.WorktreePath, a.gitRepo.Root())
					if inOtherWT {
						a.branchPickerOpen = false
						a.openWorkspaceInNewWindow(info.WorktreePath)
						return
					}
					if !info.Current {
						a.branchPickerOpen = false
						a.checkoutBranch(info.Name, false)
						return
					}
				}
			} else {
				a.branchPickerSelected = curItem.Name
				a.branchPickerSelRemote = curItem.Remote
			}
		}
	}

	// Re-resolve selection after keyboard updates so Action Pane opens on the same frame.
	hasSelection = false
	if a.branchPickerSelected != "" {
		if a.branchPickerSelRemote {
			if info, ok := remoteByName[a.branchPickerSelected]; ok {
				selInfo = info
				hasSelection = true
			}
		} else {
			if info, ok := localByName[a.branchPickerSelected]; ok {
				selInfo = info
				hasSelection = true
			}
		}
		if !hasSelection {
			a.branchPickerSelected = ""
			a.branchPickerSelRemote = false
		}
	}

	// Zero-jump anchored positioning: the Branch List stays locked at the exact same X/Y
	// whether the Action Inspector is open or closed, never yanking rows out from under the cursor!
	winW, winH := a.viewportSize(c)
	listW := float32(396)
	actW := float32(256)
	if winW < listW+actW+28 {
		listW = max(float32(300), winW-actW-28)
	}
	cardW := listW
	if hasSelection {
		cardW = listW + actW
	}
	cardH := min(float32(500), max(float32(340), winH-76))

	var posX, posY float32
	switch bpSt.anchor {
	case "statusbar":
		rightEdge := winW - 14
		posX = max(float32(12), rightEdge-cardW)
		posY = max(float32(44), winH-float32(theme.StatusBarHeight)-8-cardH)
	case "sidebar":
		posX = 14
		posY = min(max(float32(44), float32(104)), max(float32(44), winH-float32(theme.StatusBarHeight)-10-cardH))
	default:
		posX = max(float32(14), (winW-(listW+actW))/2)
		posY = max(float32(46), (winH-cardH)*0.32)
	}

	shadowAlpha := float32(0.42)
	if !p.Dark {
		shadowAlpha = 0.14
	}

	ui.Overlay(c, func() {
		if c.Shortcut(0, ui.KeyEscape) {
			if a.branchPickerSelected != "" {
				a.branchPickerSelected = ""
				a.branchPickerSelRemote = false
			} else {
				a.branchPickerOpen = false
			}
			return
		}
		backdrop := ui.Box(c.Key("bp-backdrop")).Absolute().Fill().Background(ui.Transparent)
		if backdrop.Clicked() {
			a.branchPickerOpen = false
			return
		}
		ui.Column(c.Key("bp-card")).Absolute().Left(posX).Top(posY).Width(cardW).Height(cardH).
			Padding(0).Radius(theme.RadiusBar).
			Background(p.PopupBg).
			BorderWidth(1).BorderColor(p.PopupBorder).Clip().
			Shadow(0, 10, 26, 0, ui.RGBA(0, 0, 0, shadowAlpha)).
			Transition(theme.PopupTransition()).Children(func() {
			// 1. Clean single-icon Search Header (ui.SearchField renders its own magnifier!)
			ui.Row(c).Height(42).Padding(0, 10).Gap(6).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.SearchField(c.Key("bp-search"), &a.branchPickerQuery).Grow(1).MinWidth(0).AutoFocus().
					Placeholder(a.tr("搜索分支、远程分支或标签...", "Search branches, remotes, tags..."))
				sortLbl := a.tr("名称 A-Z", "A-Z")
				sortTip := a.tr("当前：按名称自然排序，当前分支置顶（点击切换为按最近切换排序）", "Sorted by name with current branch pinned (click for recent)")
				if sortMode == git.BranchSortRecent {
					sortLbl = a.tr("最近切换", "Recent")
					sortTip = a.tr("当前：按最近切换与提交时间排序，切换后的分支排在最上面（点击切换为按名称排序）", "Sorted by recent checkout & commit (click for name)")
				}
				sortBtn := ui.Row(c.Key("bp-sort")).Height(24).Padding(0, 7).Gap(4).AlignItems(ui.Center).
					Radius(theme.RadiusRow).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).
					Cursor(ui.CursorPointer).Shrink(0).Tooltip(sortTip).Transition(theme.HoverTransition())
				if sortBtn.Hovered() {
					sortBtn.Background(p.Hover).BorderColor(p.Accent.Alpha(0.45))
				}
				sortBtn.Children(func() {
					theme.DrawIcon(c, iconSortOrder, 11, p.Accent)
					ui.Text(c, sortLbl).FontSize(10.5).Bold().TextColor(p.TextMuted).SingleLine()
				})
				if sortBtn.Clicked() {
					a.toggleBranchSortMode()
				}
				if wincIconBtn(c, p, "bp-fetch-top", theme.IconRefresh, 24, false, false, a.tr("获取远程更新 (Fetch)", "Fetch from Remote")) {
					a.runGitOp("Git Fetch", func(ctx context.Context) error { return targetRepo.Fetch(ctx) })
				}
				if wincIconBtn(c, p, "bp-close", theme.IconClose, 22, false, false, a.tr("关闭 (Esc)", "Close (Esc)")) {
					a.branchPickerOpen = false
				}
			})

			// 2. Main Body: Branch Tree + Side Action Inspector (left side when bottom-right anchored!)
			ui.Row(c).Grow(1).FillWidth().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
				if hasSelection && actionOnLeft {
					a.branchPickerActionPane(c, p, selInfo, true)
				}

				// Branch Tree Pane (always fixed width listW so rows never jump!)
				ui.Column(c).Width(listW).Shrink(0).FillHeight().Children(func() {
					if q == "" {
						a.branchPickerQuickActions(c, p)
					}

					ui.Scroll(c.Key("bp-tree-scroll")).Grow(1).FillWidth().Children(func() {
						ui.Column(c).Padding(6).Gap(2).FillWidth().Children(func() {
							// IDEA-style Favorites quick-access group (shown whenever favorites exist)
							if len(favoriteItems) > 0 {
								a.branchPickerGroup(c, p, "_fav", a.tr("收藏分支", "Favorites"), len(favoriteItems), q != "", func() {
									for _, fb := range favoriteItems {
										a.renderBranchPickerLeafRow(c, p, fb, fb.Name, "fav", 0, bpSt)
									}
								})
								ui.Box(c).Height(1).FillWidth().Background(p.Border).Margin(4, 2)
							}

							// Local Branches Tree
							a.branchPickerGroup(c, p, "_local", a.tr("本地分支", "Local Branches"), len(filteredLocal), q != "", func() {
								if len(filteredLocal) == 0 {
									ui.Text(c, a.tr("无匹配的本地分支", "No matching local branches")).
										FontSize(11).TextColor(p.TextDim).Padding(4, 10).SingleLine()
									return
								}
								a.renderBranchPickerTree(c, p, localTree, localByName, "local", 0, false, q != "", bpSt)
							})

							// Remote Branches Tree
							if len(a.gitRemoteBranches) > 0 && (q == "" || len(filteredRemote) > 0) {
								ui.Box(c).Height(1).FillWidth().Background(p.Border).Margin(4, 2)
								a.branchPickerGroup(c, p, "_remote", a.tr("远程分支", "Remote Branches"), len(filteredRemote), q != "", func() {
									a.renderBranchPickerTree(c, p, remoteTree, remoteByName, "remote", 0, true, q != "", bpSt)
								})
							}

							// Worktrees (shown when multiple worktrees exist and query is empty)
							if q == "" && len(a.gitWorktrees) > 1 {
								ui.Box(c).Height(1).FillWidth().Background(p.Border).Margin(4, 2)
								a.branchPickerGroup(c, p, "_wt", a.tr("工作树", "Worktrees"), len(a.gitWorktrees), false, func() {
									curRoot := ""
									if a.gitRepo != nil {
										curRoot = a.gitRepo.Root()
									}
									for _, wt := range a.gitWorktrees {
										w := wt
										isCur := curRoot != "" && git.SamePath(w.Path, curRoot)
										lbl := w.Name
										if w.Main {
											lbl = a.tr("主工作树", "Main") + " (" + w.Name + ")"
										}
										row := ui.Row(c.Key("bpwt:"+w.Path)).Height(27).Padding(0, 8, 0, 14).Gap(6).
											AlignItems(ui.Center).Radius(theme.RadiusRow).Clip().Cursor(ui.CursorPointer).
											Transition(theme.HoverTransition()).Tooltip(a.worktreeTooltip(w))
										if isCur {
											row.Background(p.Selected)
										} else if row.Hovered() {
											row.Background(p.Hover)
										}
										row.Children(func() {
											if w.Prunable {
												theme.DrawIcon(c, theme.IconAlert, 11, p.Warning)
											} else {
												icCol := p.AIViolet
												if isCur {
													icCol = p.Accent
												}
												theme.DrawIcon(c, theme.IconFolder, 11, icCol)
											}
											txt := ui.Text(c, lbl).FontSize(12).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
											if isCur {
												txt.Bold().TextColor(p.Text)
											} else if w.Prunable {
												txt.TextColor(p.TextDim)
											} else {
												txt.TextColor(p.TextMuted)
											}
											if w.Prunable {
												ui.Row(c).Height(15).Padding(0, 5).Center().Radius(3.5).
													Background(p.Warning.Alpha(0.16)).Shrink(0).Children(func() {
													ui.Text(c, a.tr("已失效", "Prunable")).FontSize(9).Bold().TextColor(p.Warning).SingleLine()
												})
											}
											if w.Locked {
												lockTip := a.tr("已锁定工作树", "Locked Worktree")
												if strings.TrimSpace(w.LockReason) != "" {
													lockTip += ": " + strings.TrimSpace(w.LockReason)
												}
												ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3.5).
													Background(p.Warning.Alpha(0.14)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.32)).Shrink(0).Tooltip(lockTip).Children(func() {
													ui.Text(c, a.tr("锁定", "Lock")).FontSize(8.5).Bold().TextColor(p.Warning).SingleLine()
												})
											}
											refLbl := w.Branch
											if refLbl == "" && w.Detached {
												refLbl = w.HeadSHA
											}
											if refLbl != "" {
												ui.Text(c, refLbl).FontSize(10.5).TextColor(p.TextDim).Shrink(0).SingleLine()
											}
											if !w.Prunable && (w.DirtyCount > 0 || w.Ahead > 0 || w.Behind > 0) {
												ui.Row(c).Gap(3).AlignItems(ui.Center).Shrink(0).Children(func() {
													if w.DirtyCount > 0 {
														ui.Textf(c, "•%d", w.DirtyCount).FontSize(10).TextColor(p.Warning).FontFeatures("tnum").SingleLine()
													}
													if w.Ahead > 0 {
														ui.Textf(c, "↑%d", w.Ahead).FontSize(10).Bold().TextColor(p.GitAdd).FontFeatures("tnum").SingleLine()
													}
													if w.Behind > 0 {
														ui.Textf(c, "↓%d", w.Behind).FontSize(10).Bold().TextColor(p.Accent).FontFeatures("tnum").SingleLine()
													}
												})
											}
										})
										row.ContextMenu(func(m *ui.Menu) {
											a.worktreeContextMenu(c, m, w, isCur, true)
										})
										if row.Clicked() {
											if w.Prunable {
												a.branchPickerOpen = false
												a.runGitOp(a.tr("清理无效工作树", "Prune Worktrees"), func(ctx context.Context) error {
													return targetRepo.PruneWorktrees(ctx)
												})
											} else if !isCur {
												a.branchPickerOpen = false
												a.openWorkspaceInNewWindow(w.Path)
											}
										}
									}
								})
							}

							// Tags (collapsed by default; auto-expands on search matches)
							if len(matchedTags) > 0 {
								ui.Box(c).Height(1).FillWidth().Background(p.Border).Margin(4, 2)
								a.branchPickerGroup(c, p, "_tags", a.tr("标签", "Tags"), len(matchedTags), q != "", func() {
									for _, tg := range matchedTags {
										tag := tg
										row := ui.Row(c.Key("bptag:"+tag)).Height(26).Padding(0, 8, 0, 14).Gap(6).
											AlignItems(ui.Center).Radius(theme.RadiusRow).Clip().Cursor(ui.CursorPointer).
											Tooltip(tag)
										if row.Hovered() {
											row.Background(p.Hover)
										}
										row.Children(func() {
											ui.Text(c, "#").FontSize(11).Bold().TextColor(p.Warning).Shrink(0).SingleLine()
											ui.Text(c, tag).FontSize(11.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
										})
										row.ContextMenu(func(m *ui.Menu) {
											t := tag
											if m.Item(a.tr("检出此标签 (Checkout)", "Checkout Tag")).Chosen() {
												a.branchPickerOpen = false
												a.checkoutBranch(t, false)
											}
											if m.Item(a.tr("基于此标签新建分支...", "New Branch from Tag...")).Chosen() {
												a.openNewBranchFormFrom(t, false, "")
											}
											if m.Item(a.tr("在 Git Log 中查看", "Show in Git Log")).Chosen() {
												a.showBranchInGitLog(t)
											}
											m.Separator()
											if m.Item(a.tr("复制标签名", "Copy Tag Name")).Chosen() {
												c.WriteClipboard(t)
												a.notifyToast(a.tr("已复制标签名", "Tag Copied"), t, "info")
											}
											if m.Item(a.tr("删除标签 (Delete Tag)", "Delete Tag")).Danger().Chosen() {
												a.branchPickerOpen = false
												a.runGitOp(a.tr("删除标签 ", "Delete Tag ")+t, func(ctx context.Context) error {
													return targetRepo.DeleteTag(ctx, t)
												})
											}
										})
									}
								})
							}
						})
					})
				})

				// Right Pane: IDEA-style Branch Actions Inspector (opens on branch click when !actionOnLeft)
				if hasSelection && !actionOnLeft {
					a.branchPickerActionPane(c, p, selInfo, false)
				}
			})

			// 3. Subtle Footer Bar with keyboard flow hints
			ui.Row(c).Height(26).Padding(0, 10).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				cur := a.gitStatus.Branch
				if cur == "" {
					cur = "HEAD"
				}
				theme.DrawIcon(c, theme.IconGit, 10.5, p.Accent)
				if a.eng != nil && a.eng.IsMultiRoot() {
					cur = a.gitTargetName() + " · " + cur
				}
				ui.Text(c, cur).FontSize(10.5).Bold().TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				ui.Text(c, a.tr("↑↓ 选择 · ↵ 操作 · Esc 返回 · 右键菜单", "↑↓ Select · ↵ Actions · Esc Back · Right-click")).
					FontSize(10).TextColor(p.TextDim).Shrink(0).SingleLine()
			})
		})
	})
}

func (a *App) branchPickerQuickActions(c *ui.Context, p theme.Palette) {
	targetRepo := a.gitRepo
	ui.Column(c).Padding(8, 8, 6, 8).Gap(6).FillWidth().
		BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		// Row 1: Pull / Push / Fetch compact pill bar
		ui.Row(c).Gap(6).FillWidth().AlignItems(ui.Center).Children(func() {
			syncBtn := func(key string, icon theme.IconSpec, label, badge, tip string, iconCol, badgeCol ui.Color, fn func(), ctxMenu func(m *ui.Menu)) {
				btn := ui.Row(c.Key(key)).Height(27).Grow(1).MinWidth(0).Padding(0, 8).Gap(5).
					Center().Radius(theme.RadiusRow).Background(p.GroupBg).
					BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer).
					Transition(theme.HoverTransition())
				if tip != "" {
					btn.Tooltip(tip)
				}
				if btn.Hovered() {
					btn.Background(p.Hover).BorderColor(p.Accent.Alpha(0.45))
				}
				btn.Children(func() {
					theme.DrawIcon(c, icon, 12, iconCol)
					ui.Text(c, label).FontSize(11.5).TextColor(p.Text).SingleLine()
					if badge != "" {
						ui.Text(c, badge).FontSize(10.5).Bold().TextColor(badgeCol).FontFeatures("tnum").SingleLine()
					}
				})
				if ctxMenu != nil {
					btn.ContextMenu(ctxMenu)
				}
				if btn.Clicked() {
					a.branchPickerOpen = false
					fn()
				}
			}

			pullBadge := ""
			if a.gitStatus.Behind > 0 {
				pullBadge = fmt.Sprintf("↓%d", a.gitStatus.Behind)
			}
			pushBadge := ""
			if a.gitStatus.Ahead > 0 {
				pushBadge = fmt.Sprintf("↑%d", a.gitStatus.Ahead)
			}
			syncBtn("bp-pull", theme.IconPull, a.tr("拉取", "Pull"), pullBadge,
				a.tr("拉取远程更新（右键选择拉取策略）", "Pull changes (right-click for pull strategy)"),
				p.Accent, p.Accent,
				func() {
					a.triggerGitPull("", git.PullStrategyAuto)
				},
				func(m *ui.Menu) {
					a.pullStrategyMenu(m, "")
				},
			)
			syncBtn("bp-push", theme.IconPush, a.tr("推送", "Push"), pushBadge,
				a.tr("推送预览（右键快速推送）", "Push preview (right-click for quick push)"),
				p.GitAdd, p.GitAdd,
				func() {
					a.openGitPushDialog("")
				},
				func(m *ui.Menu) {
					if m.Item(a.tr("推送预览 (Push...)", "Push Preview...")).Chosen() {
						a.branchPickerOpen = false
						a.openGitPushDialog("")
					}
					if m.Item(a.tr("快速推送 (Quick Push)", "Quick Push")).Chosen() {
						a.branchPickerOpen = false
						a.pushCurrentBranchQuick()
					}
				},
			)
			syncBtn("bp-fetch", theme.IconRefresh, a.tr("获取", "Fetch"), "",
				a.tr("获取所有远程分支更新 (git fetch --all --prune)", "Fetch all remotes (git fetch --all --prune)"),
				p.TextMuted, p.TextDim,
				func() {
					a.runGitOp("Git Fetch", func(ctx context.Context) error { return targetRepo.Fetch(ctx) })
				},
				nil,
			)
		})

		// Row 2: New Branch / New Worktree / Reflog
		ui.Row(c).Gap(6).FillWidth().AlignItems(ui.Center).Children(func() {
			createBtn := func(key string, icon theme.IconSpec, label, tip string, col ui.Color, grow bool, fn func()) {
				btn := ui.Row(c.Key(key)).Height(26).Padding(0, 8).Gap(5).
					AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
					Transition(theme.HoverTransition())
				if grow {
					btn.Grow(1).MinWidth(0)
				} else {
					btn.Shrink(0)
				}
				if tip != "" {
					btn.Tooltip(tip)
				}
				if btn.Hovered() {
					btn.Background(p.Hover)
				}
				btn.Children(func() {
					theme.DrawIcon(c, icon, 11.5, col)
					txt := ui.Text(c, label).FontSize(11.5).TextColor(p.Text).SingleLine()
					if grow {
						txt.Grow(1).MinWidth(0).Ellipsis("…")
					}
				})
				if btn.Clicked() {
					fn()
				}
			}
			createBtn("bp-new", theme.IconPlus, a.tr("新建分支...", "New Branch..."), "", p.Accent, true, func() {
				a.openNewBranchForm(false)
			})
			createBtn("bp-wt", theme.IconFolder, a.tr("新建工作树...", "New Worktree..."), "", p.AIViolet, true, func() {
				a.openNewBranchForm(true)
			})
			createBtn("bp-reflog", theme.IconHistory, "Reflog", a.tr("操作历史 / 后悔药 (Reflog)", "Reflog / Recovery"), p.TextMuted, false, func() {
				a.branchPickerOpen = false
				a.openGitReflogModal()
			})
		})
	})
}

func (a *App) branchPickerGroup(c *ui.Context, p theme.Palette, key, title string, count int, forceOpen bool, body func()) {
	open := forceOpen || !a.branchPickerCollapsed[key]
	head := ui.Row(c.Key("bpg:"+key)).Height(24).Padding(0, 6).Gap(5).
		AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
		Transition(theme.HoverTransition())
	if head.Hovered() {
		head.Background(p.Hover)
	}
	head.Children(func() {
		chev := theme.IconChevR
		if open {
			chev = theme.IconChevD
		}
		theme.DrawIcon(c, chev, 9, p.TextDim)
		if key == "_fav" {
			theme.DrawIcon(c, theme.IconStarFill, 10, p.Warning)
		}
		ui.Text(c, title).FontSize(11).Bold().TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		ui.Row(c).Height(16).Padding(0, 6).Center().Radius(8).Background(p.Hover).Shrink(0).Children(func() {
			ui.Textf(c, "%d", count).FontSize(9.5).TextColor(p.TextMuted).FontFeatures("tnum").SingleLine()
		})
	})
	if head.Clicked() && !forceOpen {
		a.branchPickerCollapsed[key] = open
	}
	if open {
		ui.Column(c.Key("bpgb:" + key)).FillWidth().Gap(1).Children(body)
	}
}

func (a *App) renderBranchPickerLeafRow(
	c *ui.Context,
	p theme.Palette,
	info git.BranchInfo,
	displayLabel string,
	scope string,
	depth int,
	bpSt *branchPickerUIState,
) {
	isRemote := info.Remote
	isSel := a.branchPickerSelected == info.Name && a.branchPickerSelRemote == isRemote
	isFocus := bpSt != nil && bpSt.focusName == info.Name && bpSt.focusRemote == isRemote
	inOtherWT := !isRemote && info.WorktreePath != "" && a.gitRepo != nil && !git.SamePath(info.WorktreePath, a.gitRepo.Root())
	pad := float32(6 + depth*14)

	tipParts := []string{info.Name}
	if info.Favorite {
		tipParts = append(tipParts, a.tr("★ 已收藏分支", "★ Favorite branch"))
	}
	if !info.Current {
		if info.MergedIntoHead {
			tipParts = append(tipParts, a.tr("✓ 已完全合入当前分支", "✓ Fully merged into current branch"))
		} else {
			tipParts = append(tipParts, a.tr("包含未合入提交", "Contains unmerged commits"))
		}
	}
	if inOtherWT {
		tipParts = append(tipParts, a.tr("已在工作树中检出: ", "Checked out in worktree: ")+info.WorktreePath)
	}
	if !isRemote && info.UpstreamGone {
		tipParts = append(tipParts, a.tr("远端上游分支已删除 (gone)", "Remote upstream is gone"))
	}

	rowKey := "bpl:" + scope + ":" + info.Name
	if scope == "fav" && isRemote {
		rowKey = "bpl:fav:r:" + info.Name
	}
	row := ui.Row(c.Key(rowKey)).Height(27).Padding(0, 8, 0, pad).Gap(5).
		AlignItems(ui.Center).Radius(theme.RadiusRow).Clip().Cursor(ui.CursorPointer).
		Transition(theme.HoverTransition()).Tooltip(strings.Join(tipParts, "\n"))
	hovered := row.Hovered()
	if isSel {
		row.Background(p.Selected).BorderWidth(1).BorderColor(p.Accent.Alpha(0.45))
	} else if isFocus {
		row.Background(p.Accent.Alpha(0.12)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.28))
	} else if info.Current {
		row.Background(p.CurrentFile)
	} else if hovered {
		row.Background(p.Hover)
	}

	var starClicked bool
	row.Children(func() {
		if a.renderBranchStarButton(c, p, "bpstar:"+rowKey, info, hovered || isSel || isFocus, 10.5) {
			starClicked = true
		}

		if info.Current {
			theme.DrawIcon(c, theme.IconCheck, 11, p.Accent)
		} else if isRemote {
			theme.DrawIcon(c, theme.IconGlobe, 11, p.TextDim)
		} else {
			theme.DrawIcon(c, theme.IconGit, 11, p.TextMuted)
		}

		lbl := ui.Text(c, displayLabel).FontSize(12).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if info.Current || isSel {
			lbl.Bold().TextColor(p.Text)
		} else if isRemote {
			lbl.TextColor(p.TextMuted)
		} else {
			lbl.TextColor(p.Text)
		}

		if bPR := a.findCachedPRForBranch(info.Name); bPR != nil {
			prCol := p.Accent
			if bPR.State == pr.StateMerged {
				prCol = p.AIViolet
			} else if bPR.State == pr.StateClosed {
				prCol = p.Error
			} else if bPR.State == pr.StateDraft || bPR.IsDraft {
				prCol = p.TextMuted
			}
			ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3.5).
				Background(prCol.Alpha(0.14)).Shrink(0).
				Tooltip(fmt.Sprintf("PR #%d: %s", bPR.Number, bPR.Title)).Children(func() {
				ui.Textf(c, "#%d", bPR.Number).FontSize(9.5).Bold().TextColor(prCol).FontFeatures("tnum").SingleLine()
			})
		}

		if inOtherWT {
			ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3.5).
				Background(p.AIViolet.Alpha(0.14)).Shrink(0).
				Tooltip(a.tr("已在工作树中检出: ", "Checked out in worktree: ") + info.WorktreePath).Children(func() {
				ui.Text(c, "WT").FontSize(9).Bold().TextColor(p.AIViolet).SingleLine()
			})
		}

		if !isRemote && info.UpstreamGone {
			ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3.5).
				Background(p.Warning.Alpha(0.14)).Shrink(0).
				Tooltip(a.tr("远端上游分支已删除 (gone)", "Remote upstream is gone")).Children(func() {
				ui.Text(c, "gone").FontSize(9).TextColor(p.Warning).SingleLine()
			})
		}

		if !isRemote && (info.Ahead > 0 || info.Behind > 0) {
			ui.Row(c).Gap(3).AlignItems(ui.Center).Shrink(0).Children(func() {
				if info.Ahead > 0 {
					ui.Textf(c, "↑%d", info.Ahead).FontSize(10).Bold().TextColor(p.GitAdd).FontFeatures("tnum").SingleLine()
				}
				if info.Behind > 0 {
					ui.Textf(c, "↓%d", info.Behind).FontSize(10).Bold().TextColor(p.Accent).FontFeatures("tnum").SingleLine()
				}
			})
		}

		if info.TimeAgo != "" {
			ui.Text(c, info.TimeAgo).FontSize(10.5).TextColor(p.TextDim).Shrink(0).SingleLine()
		}

		if hovered || isSel {
			chevCol := p.TextDim
			if isSel {
				chevCol = p.Accent
			}
			theme.DrawIcon(c, theme.IconChevR, 9.5, chevCol)
		}
	})

	row.ContextMenu(func(m *ui.Menu) {
		a.branchContextMenu(c, m, info, true)
	})

	// Single click selects branch & opens/switches IDEA Action Pane — NEVER checks out directly!
	if row.Clicked() && !starClicked {
		if bpSt != nil {
			bpSt.focusName = info.Name
			bpSt.focusRemote = isRemote
		}
		if isSel {
			a.branchPickerSelected = ""
			a.branchPickerSelRemote = false
		} else {
			a.branchPickerSelected = info.Name
			a.branchPickerSelRemote = isRemote
		}
	}
}

func (a *App) renderBranchPickerTree(
	c *ui.Context,
	p theme.Palette,
	node *git.PrefixNode,
	infoByName map[string]git.BranchInfo,
	scope string,
	depth int,
	isRemote bool,
	forceOpen bool,
	bpSt *branchPickerUIState,
) {
	if node == nil {
		return
	}

	renderLeaf := func(lf git.PrefixLeaf) {
		info, ok := infoByName[lf.Full]
		if !ok {
			info = git.BranchInfo{Name: lf.Full, Remote: isRemote, Favorite: a.isFavoriteBranch(lf.Full, isRemote)}
		}
		a.renderBranchPickerLeafRow(c, p, info, lf.Leaf, scope, depth, bpSt)
	}

	renderDir := func(d *git.PrefixNode) {
		key := scope + "/" + d.FullPath
		open := forceOpen || !a.branchPickerCollapsed[key]
		pad := float32(6 + depth*14)
		count := countPrefixLeaves(d)

		row := ui.Row(c.Key("bpd:"+key)).Height(26).Padding(0, 8, 0, pad).Gap(5).
			AlignItems(ui.Center).Radius(theme.RadiusRow).Clip().Cursor(ui.CursorPointer).
			Transition(theme.HoverTransition()).Tooltip(d.FullPath + "/")
		if row.Hovered() {
			row.Background(p.Hover)
		}
		row.Children(func() {
			chev := theme.IconChevR
			folderIc := theme.IconFolder
			if open {
				chev = theme.IconChevD
				folderIc = theme.IconFolderOpen
			}
			theme.DrawIcon(c, chev, 8.5, p.TextDim)
			icCol := p.TextMuted
			if d.HasCurrent {
				icCol = p.Accent
			}
			theme.DrawIcon(c, folderIc, 11.5, icCol)
			dirTxt := ui.Text(c, d.Name).FontSize(11.5).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			if d.HasCurrent {
				dirTxt.Bold().TextColor(p.Text)
			} else {
				dirTxt.TextColor(p.TextMuted)
			}
			if !isRemote && (d.TotalAhead > 0 || d.TotalBehind > 0) {
				ui.Row(c).Gap(3).AlignItems(ui.Center).Shrink(0).Children(func() {
					if d.TotalAhead > 0 {
						ui.Textf(c, "↑%d", d.TotalAhead).FontSize(9.5).TextColor(p.GitAdd.Alpha(0.85)).FontFeatures("tnum").SingleLine()
					}
					if d.TotalBehind > 0 {
						ui.Textf(c, "↓%d", d.TotalBehind).FontSize(9.5).TextColor(p.Accent.Alpha(0.85)).FontFeatures("tnum").SingleLine()
					}
				})
			}
			if !open && d.HasFavorite {
				theme.DrawIcon(c, theme.IconStarFill, 9, p.Warning)
			}
			ui.Textf(c, "%d", count).FontSize(10).TextColor(p.TextDim).Shrink(0).FontFeatures("tnum").SingleLine()
		})
		row.ContextMenu(func(m *ui.Menu) {
			k := key
			if open {
				if m.Item(a.tr("折叠此分组", "Collapse Group")).Chosen() {
					a.branchPickerCollapsed[k] = true
				}
			} else {
				if m.Item(a.tr("展开此分组", "Expand Group")).Chosen() {
					a.branchPickerCollapsed[k] = false
				}
			}
		})
		if row.Clicked() && !forceOpen {
			a.branchPickerCollapsed[key] = open
		}
		if open {
			ui.Column(c.Key("bpdb:" + key)).FillWidth().Gap(1).Children(func() {
				a.renderBranchPickerTree(c, p, d, infoByName, scope, depth+1, isRemote, forceOpen, bpSt)
			})
		}
	}

	if len(node.Items) > 0 {
		for _, it := range node.Items {
			if it.Leaf != nil {
				renderLeaf(*it.Leaf)
			} else if it.Dir != nil {
				renderDir(it.Dir)
			}
		}
		return
	}
	for _, lf := range node.Leaves {
		renderLeaf(lf)
	}
	for _, d := range node.Dirs {
		renderDir(d)
	}
}

// branchPickerActionPane renders the contextual IntelliJ IDEA-style action panel
// for the selected branch — showing only applicable actions so Merge/Rebase/Compare/Delete
// are immediately visible without dead grayed-out clutter.
func (a *App) branchPickerActionPane(c *ui.Context, p theme.Palette, info git.BranchInfo, onLeft bool) {
	target := info.Name
	curBranch := strings.TrimSpace(a.gitStatus.Branch)
	isCur := !info.Remote && (info.Current || (curBranch != "" && target == curBranch))
	inOtherWT := !info.Remote && info.WorktreePath != "" && a.gitRepo != nil && !git.SamePath(info.WorktreePath, a.gitRepo.Root())
	curLabel := curBranch
	if curLabel == "" {
		curLabel = "HEAD"
	}

	pane := ui.Column(c.Key("bp-action-pane")).Width(256).Shrink(0).FillHeight().Background(p.GroupBg)
	if onLeft {
		pane.BorderWidth(0, 1, 0, 0).BorderColor(p.Border)
	} else {
		pane.BorderWidth(0, 0, 0, 1).BorderColor(p.Border)
	}
	pane.Children(func() {
		// Selected Branch Header (compact)
		ui.Column(c).Padding(8, 10, 7, 10).Gap(3).FillWidth().
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
				if isCur {
					theme.DrawIcon(c, theme.IconCheck, 11.5, p.Accent)
				} else if info.Remote {
					theme.DrawIcon(c, theme.IconGlobe, 11.5, p.TextMuted)
				} else {
					theme.DrawIcon(c, theme.IconGit, 11.5, p.Accent)
				}
				kindLbl := a.tr("本地分支", "Local Branch")
				kindCol := p.Accent
				if isCur {
					kindLbl = a.tr("当前分支", "Current Branch")
				} else if info.Remote {
					kindLbl = a.tr("远程分支", "Remote Branch")
					kindCol = p.TextMuted
				}
				ui.Text(c, kindLbl).FontSize(10).Bold().TextColor(kindCol).Grow(1).SingleLine()
				a.renderBranchStarButton(c, p, "bpa-star", info, true, 12)
				if wincIconBtn(c, p, "bpa-close", theme.IconClose, 18, false, false, a.tr("收起操作栏", "Close Actions")) {
					a.branchPickerSelected = ""
					a.branchPickerSelRemote = false
				}
			})
			ui.Text(c, target).FontSize(12).Bold().TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(target)
			metaParts := make([]string, 0, 3)
			if info.Upstream != "" {
				metaParts = append(metaParts, "→ "+info.Upstream)
			}
			if info.Ahead > 0 {
				metaParts = append(metaParts, fmt.Sprintf("↑%d", info.Ahead))
			}
			if info.Behind > 0 {
				metaParts = append(metaParts, fmt.Sprintf("↓%d", info.Behind))
			}
			if info.TimeAgo != "" {
				metaParts = append(metaParts, info.TimeAgo)
			}
			if len(metaParts) > 0 {
				ui.Text(c, strings.Join(metaParts, " · ")).FontSize(10).TextColor(p.TextDim).MinWidth(0).SingleLine().Ellipsis("…")
			}

			// Compact status pills row (merge status + worktree badge)
			if !isCur || inOtherWT || (!info.Remote && info.UpstreamGone) {
				ui.Row(c).Gap(4).FillWidth().Wrap().Padding(2, 0, 0, 0).Children(func() {
					if !isCur {
						pillCol := p.Warning
						pillText := a.tr("含未合入", "Unmerged")
						if info.MergedIntoHead {
							pillCol = p.GitAdd
							pillText = a.tr("✓ 已合入", "✓ Merged")
						}
						ui.Row(c).Height(17).Padding(0, 6).AlignItems(ui.Center).Radius(4).
							Background(pillCol.Alpha(0.13)).Shrink(0).Children(func() {
							ui.Text(c, pillText).FontSize(9.5).Bold().TextColor(pillCol).SingleLine()
						})
					}
					if inOtherWT {
						ui.Row(c).Height(17).Padding(0, 6).AlignItems(ui.Center).Radius(4).
							Background(p.AIViolet.Alpha(0.14)).Shrink(0).Tooltip(info.WorktreePath).Children(func() {
							ui.Text(c, "WT: "+filepath.Base(info.WorktreePath)).
								FontSize(9.5).Bold().TextColor(p.AIViolet).MaxWidth(135).SingleLine().Ellipsis("…")
						})
					}
					if !info.Remote && info.UpstreamGone {
						ui.Row(c).Height(17).Padding(0, 5).AlignItems(ui.Center).Radius(4).
							Background(p.Warning.Alpha(0.14)).Shrink(0).Children(func() {
							ui.Text(c, a.tr("远端已删", "gone")).FontSize(9.5).TextColor(p.Warning).SingleLine()
						})
					}
				})
			}
		})

		// Action Items List (only applicable actions — zero disabled clutter!)
		ui.Scroll(c.Key("bp-action-scroll")).Grow(1).FillWidth().Children(func() {
			ui.Column(c).Padding(5, 6).Gap(1).FillWidth().Children(func() {
				actionItem := func(key string, icon theme.IconSpec, label string, danger bool, fn func()) {
					row := ui.Row(c.Key("bpa:"+key)).Height(25).Padding(0, 8).Gap(7).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Clip().Cursor(ui.CursorPointer).
						Transition(theme.HoverTransition()).Tooltip(label)
					if row.Hovered() {
						if danger {
							row.Background(p.Error.Alpha(0.12))
						} else {
							row.Background(p.Hover)
						}
					}
					row.Children(func() {
						icCol := p.TextMuted
						txtCol := p.Text
						if danger {
							icCol = p.Error
							txtCol = p.Error
						} else if icon.SFName == theme.IconStarFill.SFName {
							icCol = p.Warning
						}
						theme.DrawIcon(c, icon, 11.5, icCol)
						ui.Text(c, label).FontSize(11.5).TextColor(txtCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					})
					if row.Clicked() {
						fn()
					}
				}
				sep := func() {
					ui.Box(c).Height(1).FillWidth().Background(p.Border).Margin(3, 4)
				}

				if !info.Remote {
					if inOtherWT {
						wtPath := info.WorktreePath
						actionItem("newwin-wt", theme.IconOpenExternal, a.tr("在新窗口打开该工作树", "Open Worktree in New Window"), false, func() {
							a.branchPickerOpen = false
							a.openWorkspaceInNewWindow(wtPath)
						})
						actionItem("switch-wt", theme.IconFolder, a.tr("在当前窗口切换到该工作树", "Switch to Worktree in Current Window"), false, func() {
							a.branchPickerOpen = false
							a.switchWorkspace(wtPath)
						})
						sep()
					} else if !isCur {
						actionItem("checkout", theme.IconCheck, a.tr("检出分支 (Checkout)", "Checkout"), false, func() {
							a.branchPickerOpen = false
							a.checkoutBranch(target, false)
						})
						if curBranch != "" {
							actionItem("co-rebase", theme.IconGit, fmt.Sprintf(a.tr("检出并变基到 '%s'", "Checkout & Rebase onto '%s'"), curLabel), false, func() {
								a.branchPickerOpen = false
								a.checkoutAndRebaseBranchOntoCurrent(target)
							})
						}
						actionItem("co-wt", theme.IconFolderOpen, a.tr("检出到新工作树...", "Checkout in New Worktree..."), false, func() {
							a.openNewWorktreeFormForBranch(target, true)
						})
					}
					actionItem("new-br", theme.IconPlus, a.tr("基于此分支新建分支...", "New Branch from Here..."), false, func() {
						a.openNewBranchFormFrom(target, false, "")
					})
					actionItem("new-wt", theme.IconFolder, a.tr("基于此分支新建工作树...", "New Worktree from Here..."), false, func() {
						a.openNewBranchFormFrom(target, true, "")
					})
					sep()
					if !isCur {
						actionItem("merge", theme.IconGit, fmt.Sprintf(a.tr("合并到 '%s' (Merge)", "Merge into '%s'"), curLabel), false, func() {
							a.branchPickerOpen = false
							a.mergeBranchIntoCurrent(target)
						})
						actionItem("rebase", theme.IconGit, fmt.Sprintf(a.tr("变基 '%s' 到此分支", "Rebase '%s' onto Here"), curLabel), false, func() {
							a.branchPickerOpen = false
							a.rebaseCurrentOnto(target)
						})
						actionItem("compare-commits", theme.IconHistory, a.tr("对比提交记录 (Compare Commits)", "Compare Commits"), false, func() {
							a.branchPickerOpen = false
							a.openGitBranchCompare(target, "incoming")
						})
						actionItem("compare", theme.IconDiff, fmt.Sprintf(a.tr("与 '%s' 对比差异", "Compare with '%s'"), curLabel), false, func() {
							a.compareBranchWithCurrent(target)
						})
						sep()
					}
					if isCur || strings.TrimSpace(info.Upstream) != "" {
						actionItem("update", theme.IconPull, a.tr("拉取更新 (Update / Pull)", "Update / Pull"), false, func() {
							a.branchPickerOpen = false
							a.updateBranch(target)
						})
					}
					actionItem("push", theme.IconPush, a.tr("推送到远程 (Push...)", "Push..."), false, func() {
						a.branchPickerOpen = false
						a.openGitPushDialog(target)
					})
					actionItem("upstream", theme.IconGlobe, a.tr("设置上游分支...", "Set Upstream..."), false, func() {
						a.branchPickerOpen = false
						a.openGitSetUpstreamModal(target, info.Upstream)
					})
					bPR := a.findCachedPRForBranch(target)
					hasOpenPR := bPR != nil && (bPR.State == pr.StateOpen || bPR.State == pr.StateDraft)
					if bPR != nil {
						prCopy := *bPR
						prIc := theme.IconPR
						if prCopy.State == pr.StateMerged {
							prIc = theme.IconPRMerge
						}
						actionItem("view-pr", prIc, fmt.Sprintf(a.tr("查看关联 PR #%d", "View Pull Request #%d"), prCopy.Number), false, func() {
							a.branchPickerOpen = false
							a.openPRTab(prCopy.Number, &prCopy)
						})
					}
					if !hasOpenPR {
						actionItem("create-pr", theme.IconPR, a.tr("创建 Pull Request...", "Create Pull Request..."), false, func() {
							a.branchPickerOpen = false
							a.openCreatePRModal(target)
						})
					}
					actionItem("log", theme.IconHistory, a.tr("在 Git Log 中查看历史", "Show in Git Log"), false, func() {
						a.showBranchInGitLog(target)
					})
					sep()
					favIc := theme.IconStar
					favLbl := a.tr("收藏分支 (Add to Favorites)", "Add to Favorites")
					if info.Favorite || a.isFavoriteBranch(target, false) {
						favIc = theme.IconStarFill
						favLbl = a.tr("取消收藏 (Remove from Favorites)", "Remove from Favorites")
					}
					actionItem("fav", favIc, favLbl, false, func() {
						a.toggleFavoriteBranch(target, false)
					})
					actionItem("rename", theme.IconCode, a.tr("重命名分支...", "Rename Branch..."), false, func() {
						a.openRenameBranchModal(target)
					})
					actionItem("copy", theme.IconCopy, a.tr("复制分支名", "Copy Branch Name"), false, func() {
						c.WriteClipboard(target)
						a.notifyToast(a.tr("已复制分支名", "Branch Copied"), target, "info")
					})
					if inOtherWT {
						if wtInfo, ok := a.findWorktreeByPath(info.WorktreePath); ok {
							sep()
							actionItem("remove-wt", theme.IconAlert, a.tr("移除所在工作树...", "Remove Worktree..."), true, func() {
								a.branchPickerOpen = false
								a.openWorktreeRemoveModal(wtInfo)
							})
						}
					} else if !isCur {
						sep()
						actionItem("delete", theme.IconClose, a.tr("删除本地分支 (Delete)", "Delete Branch"), true, func() {
							a.branchPickerOpen = false
							a.deleteLocalBranch(target, false)
						})
					}
				} else {
					_, shortName, _ := git.SplitRemoteBranch(target)
					actionItem("checkout", theme.IconCheck, a.tr("检出为本地分支 (Checkout)", "Checkout"), false, func() {
						a.branchPickerOpen = false
						a.checkoutBranch(target, true)
					})
					actionItem("new-br", theme.IconPlus, a.tr("检出为新本地分支...", "New Branch from Here..."), false, func() {
						a.openNewBranchFormFrom(target, false, shortName)
					})
					actionItem("co-wt", theme.IconFolderOpen, a.tr("检出到新工作树...", "Checkout in New Worktree..."), false, func() {
						a.openNewWorktreeFormForBranch(target, true)
					})
					sep()
					actionItem("merge", theme.IconGit, fmt.Sprintf(a.tr("合并到 '%s' (Merge)", "Merge into '%s'"), curLabel), false, func() {
						a.branchPickerOpen = false
						a.mergeBranchIntoCurrent(target)
					})
					actionItem("rebase", theme.IconGit, fmt.Sprintf(a.tr("变基 '%s' 到此分支", "Rebase '%s' onto Here"), curLabel), false, func() {
						a.branchPickerOpen = false
						a.rebaseCurrentOnto(target)
					})
					actionItem("compare-commits", theme.IconHistory, a.tr("对比提交记录 (Compare Commits)", "Compare Commits"), false, func() {
						a.branchPickerOpen = false
						a.openGitBranchCompare(target, "incoming")
					})
					actionItem("compare", theme.IconDiff, fmt.Sprintf(a.tr("与 '%s' 对比差异", "Compare with '%s'"), curLabel), false, func() {
						a.compareBranchWithCurrent(target)
					})
					actionItem("log", theme.IconHistory, a.tr("在 Git Log 中查看历史", "Show in Git Log"), false, func() {
						a.showBranchInGitLog(target)
					})
					if bPR := a.findCachedPRForBranch(target); bPR != nil {
						prCopy := *bPR
						prIc := theme.IconPR
						if prCopy.State == pr.StateMerged {
							prIc = theme.IconPRMerge
						}
						actionItem("view-remote-pr", prIc, fmt.Sprintf(a.tr("查看关联 PR #%d", "View Pull Request #%d"), prCopy.Number), false, func() {
							a.branchPickerOpen = false
							a.openPRTab(prCopy.Number, &prCopy)
						})
					}
					sep()
					favIc := theme.IconStar
					favLbl := a.tr("收藏分支 (Add to Favorites)", "Add to Favorites")
					if info.Favorite || a.isFavoriteBranch(target, true) {
						favIc = theme.IconStarFill
						favLbl = a.tr("取消收藏 (Remove from Favorites)", "Remove from Favorites")
					}
					actionItem("fav", favIc, favLbl, false, func() {
						a.toggleFavoriteBranch(target, true)
					})
					actionItem("copy", theme.IconCopy, a.tr("复制分支名", "Copy Branch Name"), false, func() {
						c.WriteClipboard(target)
						a.notifyToast(a.tr("已复制分支名", "Branch Copied"), target, "info")
					})
					sep()
					actionItem("del-remote", theme.IconAlert, a.tr("删除远程分支 (Delete Remote)", "Delete Remote Branch"), true, func() {
						a.branchPickerOpen = false
						a.deleteRemoteBranch(target)
					})
				}
			})
		})
	})
}

// branchRenameModal renders the global Rename Branch dialog reachable from both
// the Branch Picker popup and the Git Log branch tree.
func (a *App) branchRenameModal(c *ui.Context, p theme.Palette) {
	targetRepo := a.gitRepo
	if !a.branchRenameOpen {
		return
	}
	wincFloatingCard(c, p, &a.branchRenameOpen, 380, func() {
		ui.Column(c).FillWidth().Padding(14).Gap(10).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("重命名分支", "Rename Branch")).FontSize(13).Bold().TextColor(p.Text).Grow(1)
				if wincIconBtn(c, p, "br-ren-close", theme.IconClose, 20, false, false, a.tr("关闭", "Close")) {
					a.branchRenameOpen = false
				}
			})
			ui.Text(c, a.tr("原分支名: ", "Current: ")+a.branchRenameOld).FontSize(11).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
			inp := ui.TextInput(c.Key("br-ren-input"), &a.branchRenameNew).FillWidth().AutoFocus().
				Placeholder(a.tr("输入新分支名称", "New branch name"))
			submit := func() {
				oldName := strings.TrimSpace(a.branchRenameOld)
				newName := strings.TrimSpace(a.branchRenameNew)
				if newName == "" || newName == oldName {
					a.branchRenameOpen = false
					return
				}
				a.branchRenameOpen = false
				repoKey := a.favoriteBranchRepoKey()
				a.runGitOp(a.tr("重命名分支 ", "Rename ")+oldName, func(ctx context.Context) error {
					err := targetRepo.RenameBranch(ctx, oldName, newName)
					if err == nil {
						fn := func() {
							if a.cfg.IsFavoriteBranch(repoKey, oldName, false) {
								a.cfg.RenameFavoriteBranch(repoKey, oldName, newName)
								a.persistSettings()
								a.gitLogState().invalidateBranchCache()
							}
						}
						if a.win == nil {
							fn()
						} else {
							a.postUI(fn)
						}
					}
					return err
				})
			}
			if inp.Submitted() {
				submit()
			}
			ui.Row(c).FillWidth().Justify(ui.End).Gap(6).Children(func() {
				if wincPillBtn(c, p, "br-ren-cancel", a.tr("取消", "Cancel"), false) {
					a.branchRenameOpen = false
				}
				if wincPillBtn(c, p, "br-ren-ok", a.tr("重命名", "Rename"), true) {
					submit()
				}
			})
		})
	})
}

// newBranchModal renders Winc's New Branch / New Worktree creation form dialog.
func (a *App) newBranchModal(c *ui.Context, p theme.Palette) {
	targetRepo := a.gitRepo
	if !a.newBranchOpen {
		return
	}
	dlgW := float32(430)
	if a.newBranchIsWT {
		dlgW = 470
	}
	wincDialog(c, p, &a.newBranchOpen, dlgW, 0, true, func() {
		ui.Column(c).FillWidth().Children(func() {
			title := a.tr("新建分支 (New Branch)", "New Branch")
			if a.newBranchIsWT {
				title = a.tr("新建 Git Worktree", "New Git Worktree")
			}
			ui.Row(c).Height(40).Padding(0, 14).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, title).FontSize(13).Bold().TextColor(p.Text).Grow(1)
				if wincIconBtn(c, p, "nb-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.newBranchOpen = false
				}
			})

			ui.Column(c).Padding(16).Gap(12).FillWidth().Children(func() {
				var submitted bool

				// Mode selector when creating a Worktree: New Branch vs Existing Branch
				if a.newBranchIsWT {
					ui.Row(c.Key("nb-wt-mode")).Height(30).Padding(3).Gap(4).FillWidth().
						Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
						seg := func(key, label string, active bool, onClick func()) {
							btn := ui.Row(c.Key(key)).Grow(1).MinWidth(0).FillHeight().Padding(0, 8).Center().
								Radius(theme.RadiusRow - 1).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
							if active {
								btn.Background(p.AccentFill)
							} else if btn.Hovered() {
								btn.Background(p.Hover)
							}
							btn.Children(func() {
								txt := ui.Text(c, label).FontSize(11).SingleLine().Ellipsis("…")
								if active {
									txt.Bold().TextColor(p.OnAccent)
								} else {
									txt.TextColor(p.TextMuted)
								}
							})
							if btn.Clicked() {
								onClick()
							}
						}
						seg("nb-wt-new", a.tr("新建分支并创建工作树", "New Branch & Worktree"), !a.newBranchWTExisting, func() {
							a.newBranchWTExisting = false
						})
						seg("nb-wt-existing", a.tr("检出已有分支到工作树", "Checkout Existing Branch"), a.newBranchWTExisting, func() {
							a.newBranchWTExisting = true
						})
					})
				}

				prevName := a.newBranchName
				ui.Column(c).Gap(4).FillWidth().Children(func() {
					nameLbl := a.tr("分支名称（支持 / 自动在分支树中分组，如 feat/mcp-dap）", "Branch name (use / to group in branch tree, e.g. feat/mcp-dap)")
					namePH := "feat/my-feature"
					if a.newBranchIsWT && a.newBranchWTExisting {
						nameLbl = a.tr("已有分支名称（本地或远程分支，如 origin/feat/demo）", "Existing branch name (local or remote, e.g. origin/feat/demo)")
						namePH = "feat/existing-branch"
					}
					ui.Text(c, nameLbl).FontSize(11.5).TextColor(p.TextMuted)
					nameInp := ui.TextInput(c.Key("nb-name"), &a.newBranchName).FillWidth().AutoFocus().Placeholder(namePH)
					if nameInp.Submitted() {
						submitted = true
					}
					if a.newBranchIsWT && !a.newBranchWTPathEdited && (nameInp.Changed() || a.newBranchName != prevName) {
						a.newBranchWTPath = a.defaultWorktreePath(a.newBranchName)
					}
				})

				// Quick selector of eligible existing branches (excluding branches active in any worktree)
				if a.newBranchIsWT && a.newBranchWTExisting {
					activeWTBranches := make(map[string]bool, len(a.gitWorktrees))
					for _, wt := range a.gitWorktrees {
						if !wt.Prunable && wt.Branch != "" {
							activeWTBranches[wt.Branch] = true
						}
					}
					if cur := strings.TrimSpace(a.gitStatus.Branch); cur != "" {
						activeWTBranches[cur] = true
					}
					type candBranch struct {
						name   string
						remote bool
					}
					var allCands []candBranch
					for _, b := range a.gitLocalBranches {
						if b.Current || b.WorktreePath != "" || activeWTBranches[b.Name] {
							continue
						}
						allCands = append(allCands, candBranch{name: b.Name, remote: false})
					}
					for _, b := range a.gitRemoteBranches {
						if _, short, ok := git.SplitRemoteBranch(b.Name); ok && activeWTBranches[short] {
							continue
						}
						allCands = append(allCands, candBranch{name: b.Name, remote: true})
					}

					qFilter := strings.ToLower(strings.TrimSpace(a.newBranchName))
					var visibleCands []candBranch
					for _, cb := range allCands {
						if qFilter != "" && !strings.Contains(strings.ToLower(cb.name), qFilter) {
							continue
						}
						visibleCands = append(visibleCands, cb)
						if len(visibleCands) >= 6 {
							break
						}
					}
					if len(visibleCands) == 0 && len(allCands) > 0 {
						limit := len(allCands)
						if limit > 6 {
							limit = 6
						}
						visibleCands = allCands[:limit]
					}

					selectCand := func(br string) {
						a.newBranchName = br
						if !a.newBranchWTPathEdited {
							a.newBranchWTPath = a.defaultWorktreePath(br)
						}
					}

					ui.Column(c.Key("nb-wt-cands")).Gap(5).FillWidth().Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(6).FillWidth().Children(func() {
							ui.Text(c, a.tr("快速选择空闲分支", "Available Branches")).FontSize(10.5).TextColor(p.TextDim).Grow(1)
							if len(allCands) > 0 {
								pickBtn := ui.Row(c.Key("nb-wt-pick-menu")).Height(20).Padding(0, 7).Gap(4).
									AlignItems(ui.Center).Radius(4).Background(p.GroupBg).
									BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer).
									Transition(theme.HoverTransition())
								if pickBtn.Hovered() {
									pickBtn.Background(p.Hover)
								}
								pickBtn.Children(func() {
									ui.Textf(c, a.tr("全部 (%d)", "All (%d)"), len(allCands)).FontSize(10).TextColor(p.TextMuted).SingleLine()
									theme.DrawIcon(c, theme.IconChevD, 8.5, p.TextDim)
								})
								pickBtn.Menu(func(m *ui.Menu) {
									for _, cb := range allCands {
										cItem := cb
										if m.Item(cItem.name).Checked(a.newBranchName == cItem.name).Chosen() {
											selectCand(cItem.name)
										}
									}
								})
							}
						})
						if len(visibleCands) == 0 {
							ui.Text(c, a.tr("暂无可检出的空闲本地/远程分支，可直接输入分支名", "No idle local/remote branches available; enter any branch name above")).
								FontSize(10.5).TextColor(p.TextDim)
						} else {
							ui.Row(c).Gap(5).FillWidth().Wrap().Children(func() {
								for _, cb := range visibleCands {
									cItem := cb
									active := a.newBranchName == cItem.name
									chip := ui.Row(c.Key("nb-cand:"+cItem.name)).Height(22).Padding(0, 7).Gap(4).
										AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
										BorderWidth(1).Transition(theme.HoverTransition()).Tooltip(cItem.name)
									if active {
										chip.Background(p.Selected).BorderColor(p.Accent.Alpha(0.6))
									} else {
										chip.Background(p.GroupBg).BorderColor(p.Border)
										if chip.Hovered() {
											chip.Background(p.Hover)
										}
									}
									chip.Children(func() {
										if cItem.remote {
											theme.DrawIcon(c, theme.IconGlobe, 10, p.TextDim)
										} else {
											theme.DrawIcon(c, theme.IconGit, 10, p.Accent)
										}
										ui.Text(c, cItem.name).FontSize(10.5).TextColor(p.Text).SingleLine()
									})
									if chip.Clicked() {
										selectCand(cItem.name)
									}
								}
							})
						}
					})
				}

				if !(a.newBranchIsWT && a.newBranchWTExisting) {
					ui.Column(c).Gap(4).FillWidth().Children(func() {
						ui.Text(c, a.tr("基准分支 / Commit (Base)", "Base Branch / Commit")).FontSize(11.5).TextColor(p.TextMuted)
						baseInp := ui.TextInput(c.Key("nb-base"), &a.newBranchBase).FillWidth().Placeholder("main")
						if baseInp.Submitted() {
							submitted = true
						}
					})
				}

				if a.newBranchIsWT {
					prevPath := a.newBranchWTPath
					ui.Column(c).Gap(4).FillWidth().Children(func() {
						ui.Text(c, a.tr("Worktree 目录路径", "Worktree Directory Path")).FontSize(11.5).TextColor(p.TextMuted)
						pathInp := ui.TextInput(c.Key("nb-wt-path"), &a.newBranchWTPath).FillWidth().Placeholder("../repo-wt")
						if pathInp.Submitted() {
							submitted = true
						}
						if pathInp.Changed() || a.newBranchWTPath != prevPath {
							a.newBranchWTPathEdited = true
						}
					})

					// Post-Creation Action selector
					postAction := a.newBranchWTPostAction
					if postAction == "" {
						postAction = "switch"
					}
					ui.Column(c.Key("nb-wt-post")).Gap(5).FillWidth().Children(func() {
						ui.Text(c, a.tr("创建后操作", "After Creation")).FontSize(11).TextColor(p.TextMuted)
						ui.Row(c).Gap(6).FillWidth().AlignItems(ui.Center).Children(func() {
							postPill := func(key, val, label string) {
								active := postAction == val
								pill := ui.Row(c.Key(key)).Height(24).Grow(1).MinWidth(0).Padding(0, 8).Center().
									Radius(theme.RadiusRow).BorderWidth(1).Cursor(ui.CursorPointer).
									Transition(theme.HoverTransition())
								if active {
									pill.Background(p.Accent.Alpha(0.14)).BorderColor(p.Accent.Alpha(0.55))
								} else {
									pill.Background(p.GroupBg).BorderColor(p.Border)
									if pill.Hovered() {
										pill.Background(p.Hover)
									}
								}
								pill.Children(func() {
									txt := ui.Text(c, label).FontSize(11).SingleLine().Ellipsis("…")
									if active {
										txt.Bold().TextColor(p.Accent)
									} else {
										txt.TextColor(p.TextMuted)
									}
								})
								if pill.Clicked() {
									a.newBranchWTPostAction = val
								}
							}
							postPill("nb-post-newwin", "newwin", a.tr("新窗口打开", "New Window"))
							postPill("nb-post-switch", "switch", a.tr("当前窗口切换", "Switch Here"))
							postPill("nb-post-none", "none", a.tr("仅创建", "Create Only"))
						})
					})
				} else {
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Checkbox(c, &a.newBranchCheckout, a.tr("创建后立即切换到该分支", "Checkout immediately after creation"))
					})
				}

				ui.Row(c).Gap(8).Justify(ui.End).FillWidth().Padding(4, 0, 0, 0).Children(func() {
					if wincPillBtn(c, p, "nb-cancel", a.tr("取消", "Cancel"), false) {
						a.newBranchOpen = false
					}
					if wincPillBtn(c, p, "nb-ok", a.tr("创建", "Create"), true) || submitted || c.Shortcut(0, ui.KeyEnter) {
						name := strings.TrimSpace(a.newBranchName)
						base := strings.TrimSpace(a.newBranchBase)
						if name == "" {
							a.statusMsg = a.tr("请输入分支名称", "Please enter a branch name")
							return
						}
						isWT := a.newBranchIsWT
						wtPath := strings.TrimSpace(a.newBranchWTPath)
						existing := a.newBranchWTExisting
						postAction := a.newBranchWTPostAction
						if postAction == "" {
							postAction = "newwin"
						}
						doCo := a.newBranchCheckout
						a.newBranchOpen = false
						if isWT {
							if wtPath == "" {
								wtPath = a.defaultWorktreePath(name)
							}
							repo := a.gitRepo
							win := a.win
							a.runGitOp(a.tr("创建 Worktree ", "Create Worktree ")+name, func(ctx context.Context) error {
								createdAbs, err := repo.CreateWorktreeWithOptions(ctx, git.CreateWorktreeOptions{
									DirPath:        wtPath,
									Branch:         name,
									Base:           base,
									ExistingBranch: existing,
								})
								if err != nil {
									return err
								}
								if createdAbs != "" && (postAction == "switch" || postAction == "newwin") {
									act := func() {
										if postAction == "switch" {
											a.switchWorkspace(createdAbs)
										} else if postAction == "newwin" {
											a.openWorkspaceInNewWindow(createdAbs)
										}
									}
									if win == nil {
										act()
									} else {
										win.Update(act)
									}
								}
								return nil
							})
						} else {
							a.expandBranchPrefixFolders(name)
							a.runGitOp(a.tr("创建分支 ", "Create Branch ")+name, func(ctx context.Context) error {
								return targetRepo.CreateBranch(ctx, name, base, doCo)
							})
						}
					}
				})
			})
		})
	})
}
