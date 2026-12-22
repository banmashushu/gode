package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/keymap"
	"gode/internal/pr"
	"gode/internal/theme"
)

// scheduleGitRefreshFromWatcher coalesces bursts of FSEvents/watcher Git changes
// (such as git checkout updating HEAD, index, and dozens of files) into one
// refresh so in-flight refreshes never cancel each other in a loop.
func (a *App) scheduleGitRefreshFromWatcher() {
	if a.gitRepo == nil || a.winClosed.Load() {
		return
	}
	if a.isHeadless() {
		a.refreshGit()
		return
	}
	uiSt := a.gitLogState()
	if uiSt.watcherRefreshTimer != nil {
		uiSt.watcherRefreshTimer.Stop()
	}
	repo := a.gitRepo
	delay := 150 * time.Millisecond
	if len(a.activeGitOps()) > 0 || a.isDiffOpBusy() {
		delay = 350 * time.Millisecond
	}
	uiSt.watcherRefreshTimer = time.AfterFunc(delay, func() {
		a.postUI(func() {
			if a.gitRepo != repo {
				return
			}
			if len(a.activeGitOps()) > 0 || a.isDiffOpBusy() {
				a.scheduleGitRefreshFromWatcher()
				return
			}
			a.refreshGit()
		})
	})
}

// refreshGitOnWindowFocus performs a throttled Git sync when the window regains
// focus (e.g. after switching branches in an external terminal or another worktree).
func (a *App) refreshGitOnWindowFocus() {
	if a.gitRepo == nil {
		return
	}
	uiSt := a.gitLogState()
	if !uiSt.lastRefreshAt.IsZero() && time.Since(uiSt.lastRefreshAt) < 1200*time.Millisecond {
		return
	}
	a.refreshGit()
}

// refreshGit asynchronously updates Git status, branches, worktrees, numstat,
// distinct authors, and filtered commit log off the UI thread using progressive
// parallel stages:
//   - Stage 1 (~20-60ms): Status + NumStat publish immediately so statusbar branch,
//     ahead/behind counters, sidebar changes, and Push Preview react instantaneously.
//   - Stage 2 (parallel): Branches/Worktrees, Commit Log + Detail, and DistinctAuthors
//     each run concurrently and publish independently as soon as ready.
func (a *App) refreshGit() {
	if a.gitRepo == nil || a.winClosed.Load() {
		return
	}
	repo := a.gitRepo
	headless := a.isHeadless()
	uiSt := a.gitLogState()
	if uiSt.watcherRefreshTimer != nil {
		uiSt.watcherRefreshTimer.Stop()
		uiSt.watcherRefreshTimer = nil
	}
	if !headless && uiSt.refreshRunning {
		if uiSt.refreshRepo == repo && !uiSt.refreshStage1Done {
			// Coalesce burst refreshes while Stage 1 (status/numstat) is in-flight instead
			// of killing the running git process mid-flight; one trailing refresh runs right after.
			uiSt.refreshPending = true
			return
		}
		if uiSt.stage2Cancel != nil {
			uiSt.stage2Cancel()
			uiSt.stage2Cancel = nil
		}
		if uiSt.refreshRepo != repo && uiSt.refreshCancel != nil {
			uiSt.refreshCancel()
			uiSt.refreshCancel = nil
		}
		uiSt.refreshPending = false
	} else if headless {
		if uiSt.refreshCancel != nil {
			uiSt.refreshCancel()
			uiSt.refreshCancel = nil
		}
		if uiSt.stage2Cancel != nil {
			uiSt.stage2Cancel()
			uiSt.stage2Cancel = nil
		}
	}
	a.gitRefreshSeq++
	refreshSeq := a.gitRefreshSeq
	activeRoot := filepath.Clean(a.activeGitRootDir())
	var roots []engine.WorkspaceRoot
	if a.eng != nil {
		roots = a.eng.WorkspaceRoots()
	}
	filter := git.LogFilter{
		Query:  a.gitLogQuery,
		Branch: a.gitBranchFilter,
		Author: a.gitLogAuthorFilter,
		Since:  a.gitLogDateFilter,
		Path:   a.gitLogPathFilter,
		Limit:  120,
	}
	curSelSHA := a.gitSelectedSHA
	compareTarget := strings.TrimSpace(a.gitCompareTarget)
	compareSide := strings.TrimSpace(a.gitCompareSide)
	includeUpstream := a.gitLogIncludeUpstream
	localSnapshot := append([]git.BranchInfo(nil), a.gitLocalBranches...)
	uiSt.lastRefreshAt = time.Now()
	uiSt.statusRefreshSeq++
	statusSeq := uiSt.statusRefreshSeq
	uiSt.branchesRefreshSeq++
	branchesSeq := uiSt.branchesRefreshSeq
	uiSt.logRefreshSeq++
	logSeq := uiSt.logRefreshSeq
	cachedAuthors := append([]string(nil), a.gitLogAuthors...)
	authorsFresh := uiSt.authorsRepo == activeRoot && len(cachedAuthors) > 0 && time.Since(uiSt.authorsAt) < 30*time.Second

	resolveSelected := func(commits []git.Commit, current string) string {
		if len(commits) == 0 {
			return ""
		}
		if current != "" {
			for _, cm := range commits {
				if cm.SHA == current || cm.FullSHA == current {
					return cm.SHA
				}
			}
		}
		return commits[0].SHA
	}

	fetchStage1 := func(ctx context.Context) (git.StatusSnapshot, map[string]git.StatusSnapshot, map[string]git.LineStat, map[string]git.LineStat) {
		var (
			st          git.StatusSnapshot
			numStaged   map[string]git.LineStat
			numUnstaged map[string]git.LineStat
			byRootMu    sync.Mutex
			byRoot      = make(map[string]git.StatusSnapshot, len(roots))
			wg          sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			st = repo.Status(ctx)
			if st.IsRepo && (len(st.Staged) > 0 || len(st.Unstaged) > 0 || len(st.Conflicts) > 0) {
				numStaged, numUnstaged, _ = repo.NumStat(ctx)
			}
		}()
		if len(roots) > 1 {
			for _, r := range roots {
				cleanDir := filepath.Clean(r.Dir)
				if cleanDir == activeRoot {
					continue
				}
				wg.Add(1)
				go func(dir string) {
					defer wg.Done()
					extraSt := git.NewRepo(dir).Status(ctx)
					byRootMu.Lock()
					byRoot[dir] = extraSt
					byRootMu.Unlock()
				}(cleanDir)
			}
		}
		wg.Wait()
		byRoot[activeRoot] = st
		if numStaged == nil {
			numStaged = map[string]git.LineStat{}
		}
		if numUnstaged == nil {
			numUnstaged = map[string]git.LineStat{}
		}
		return st, byRoot, numStaged, numUnstaged
	}

	type logStageSnap struct {
		commits        []git.Commit
		compareRes     *git.BranchCompareResult
		compareCleared bool
		relTarget      string
		relAhead       int
		relBehind      int
		relValid       bool
	}

	fetchLogStage := func(ctx context.Context, st git.StatusSnapshot, knownLocal []git.BranchInfo) logStageSnap {
		var (
			res logStageSnap
			wg  sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if compareTarget != "" {
				if cmpRes, err := repo.CompareBranchCommits(ctx, "HEAD", compareTarget, compareSide, 120); err == nil {
					resCopy := cmpRes
					filteredCompare := false
					if q := strings.ToLower(strings.TrimSpace(filter.Query)); q != "" {
						var matched []git.Commit
						for _, cm := range resCopy.Commits {
							if strings.Contains(strings.ToLower(cm.Subject), q) ||
								strings.Contains(strings.ToLower(cm.Body), q) ||
								strings.Contains(strings.ToLower(cm.FullSHA), q) ||
								strings.Contains(strings.ToLower(cm.SHA), q) {
								matched = append(matched, cm)
							}
						}
						resCopy.Commits = matched
						filteredCompare = true
					}
					if au := strings.ToLower(strings.TrimSpace(filter.Author)); au != "" {
						var matched []git.Commit
						for _, cm := range resCopy.Commits {
							if strings.Contains(strings.ToLower(cm.Author), au) ||
								strings.Contains(strings.ToLower(cm.AuthorEmail), au) {
								matched = append(matched, cm)
							}
						}
						resCopy.Commits = matched
						filteredCompare = true
					}
					if filteredCompare && len(resCopy.Commits) > 0 {
						rows := git.ComputeCommitGraph(resCopy.Commits)
						cpCount := 0
						for i := range resCopy.Commits {
							resCopy.Commits[i].Graph = rows[i]
							resCopy.Commits[i].Lane = rows[i].Column
							if resCopy.Commits[i].CherryState == "=" {
								cpCount++
							}
						}
						resCopy.CherryPickedCount = cpCount
					}
					res.compareRes = &resCopy
					res.commits = resCopy.Commits
				} else {
					// Target branch may have been deleted; gracefully fall back to normal log.
					res.compareCleared = true
					res.commits = repo.LogFiltered(ctx, filter)
				}
				return
			}
			logFilter := filter
			if includeUpstream &&
				logFilter.Branch != "" &&
				logFilter.Branch != "ALL" &&
				logFilter.Branch != "--branches" &&
				logFilter.Branch != "--remotes" &&
				logFilter.Branch != "--tags" {
				branchLookup := logFilter.Branch
				if branchLookup == "HEAD" {
					branchLookup = strings.TrimSpace(st.Branch)
				}
				upRef := ""
				if branchLookup != "" && branchLookup == strings.TrimSpace(st.Branch) && strings.TrimSpace(st.Upstream) != "" {
					upRef = strings.TrimSpace(st.Upstream)
				}
				if upRef == "" {
					for _, b := range knownLocal {
						if b.Name == branchLookup && strings.TrimSpace(b.Upstream) != "" {
							upRef = strings.TrimSpace(b.Upstream)
							break
						}
					}
				}
				if upRef == "" && branchLookup != "" {
					upRef = repo.BranchUpstream(ctx, branchLookup)
				}
				if upRef != "" {
					logFilter.ExtraRefs = []string{upRef}
				}
			}
			res.commits = repo.LogFiltered(ctx, logFilter)
		}()

		bf := strings.TrimSpace(filter.Branch)
		if compareTarget == "" && bf != "" && bf != "ALL" && bf != "--branches" && bf != "--remotes" && bf != "--tags" && bf != "HEAD" && bf != strings.TrimSpace(st.Branch) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if ahead, behind, ok := repo.HeadRelation(ctx, bf); ok {
					res.relTarget = bf
					res.relAhead = ahead
					res.relBehind = behind
					res.relValid = true
				}
			}()
		}
		wg.Wait()
		return res
	}

	if headless {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		st, byRoot, numStaged, numUnstaged := fetchStage1(ctx)
		a.gitStatus = st
		a.gitStatusByRoot = byRoot
		a.gitNumStatStaged = numStaged
		a.gitNumStatUnstaged = numUnstaged
		if !st.IsRepo {
			a.gitLocalBranches = nil
			a.gitRemoteBranches = nil
			a.gitTags = nil
			a.gitWorktrees = nil
			a.gitCommits = nil
			a.gitCompareResult = nil
			a.gitFilterRelTarget = ""
			a.gitFilterRelAhead = 0
			a.gitFilterRelBehind = 0
			a.gitFilterRelValid = false
			a.gitSelectedSHA = ""
			a.gitSelectedFiles = nil
			a.gitSelectedBranches = nil
			uiSt.invalidateBranchCache()
			invalidateTreeModTimeCache()
			return
		}
		a.onGitStateRefreshedForPR()
		var (
			local    []git.BranchInfo
			remote   []git.BranchInfo
			tags     []string
			wts      []git.WorktreeInfo
			logSnap  logStageSnap
			authors  = cachedAuthors
			gotAuth  bool
			stage2WG sync.WaitGroup
		)
		stage2WG.Add(2)
		go func() {
			defer stage2WG.Done()
			local, remote, tags, wts = repo.BranchesWithStatus(ctx, &st)
		}()
		go func() {
			defer stage2WG.Done()
			logSnap = fetchLogStage(ctx, st, localSnapshot)
		}()
		if !authorsFresh {
			stage2WG.Add(1)
			go func() {
				defer stage2WG.Done()
				if fresh, err := repo.DistinctAuthors(ctx, 50); err == nil {
					authors = fresh
					gotAuth = true
				}
			}()
		}
		stage2WG.Wait()

		a.gitLocalBranches = local
		a.gitRemoteBranches = remote
		a.gitTags = tags
		a.gitWorktrees = wts
		a.gitCommits = logSnap.commits
		a.gitCompareResult = logSnap.compareRes
		a.gitFilterRelTarget = logSnap.relTarget
		a.gitFilterRelAhead = logSnap.relAhead
		a.gitFilterRelBehind = logSnap.relBehind
		a.gitFilterRelValid = logSnap.relValid
		if logSnap.compareCleared {
			a.gitCompareTarget = ""
			a.gitCompareSide = ""
		}
		a.gitLogAuthors = authors
		if gotAuth {
			uiSt.authorsRepo = activeRoot
			uiSt.authorsAt = time.Now()
		}
		uiSt.invalidateBranchCache()
		selSHA := resolveSelected(logSnap.commits, curSelSHA)
		a.gitSelectedSHA = selSHA
		if selSHA != "" {
			var detailWG sync.WaitGroup
			detailWG.Add(2)
			go func() {
				defer detailWG.Done()
				a.gitSelectedFiles = repo.CommitFiles(ctx, selSHA)
			}()
			go func() {
				defer detailWG.Done()
				a.gitSelectedBranches, _ = repo.CommitContainingBranches(ctx, selSHA)
			}()
			detailWG.Wait()
			uiSt.cacheCommitDetail(activeRoot, selSHA, a.gitSelectedFiles, a.gitSelectedBranches)
		} else {
			a.gitSelectedFiles = nil
			a.gitSelectedBranches = nil
		}
		invalidateTreeModTimeCache()
		return
	}

	stage1Ctx, stage1Cancel := context.WithTimeout(context.Background(), 15*time.Second)
	stage2Ctx, stage2Cancel := context.WithTimeout(context.Background(), 15*time.Second)
	uiSt.refreshCancel = stage1Cancel
	uiSt.stage2Cancel = stage2Cancel
	uiSt.refreshRunning = true
	uiSt.refreshStage1Done = false
	uiSt.refreshPending = false
	uiSt.refreshRepo = repo
	go func() {
		defer stage1Cancel()
		defer stage2Cancel()

		// Stage 1: Active repo Status publishes immediately so the sidebar never waits
		// on NumStat or slower sibling workspace repositories.
		st := repo.Status(stage1Ctx)
		if stage1Ctx.Err() != nil {
			a.postUI(func() {
				if a.gitRefreshSeq == refreshSeq {
					uiSt.refreshRunning = false
					uiSt.refreshStage1Done = false
					if uiSt.refreshPending && a.gitRepo == repo {
						uiSt.refreshPending = false
						a.refreshGit()
					}
				}
			})
			return
		}
		isDirty := st.IsRepo && (len(st.Staged) > 0 || len(st.Unstaged) > 0 || len(st.Conflicts) > 0)
		stage1Posted := make(chan bool, 1)
		a.postUI(func() {
			var rerun bool
			if a.gitRefreshSeq == refreshSeq {
				uiSt.refreshStage1Done = true
				if uiSt.refreshPending && a.gitRepo == repo {
					rerun = true
					uiSt.refreshRunning = false
					uiSt.refreshPending = false
				}
			}
			if a.gitRepo == repo && uiSt.statusRefreshSeq == statusSeq {
				prevStatus := a.gitStatus
				a.gitStatus = st
				a.mergeActiveRootGitStatus(activeRoot, st, roots)
				if !isDirty {
					a.gitNumStatStaged = map[string]git.LineStat{}
					a.gitNumStatUnstaged = map[string]git.LineStat{}
				}
				invalidateTreeModTimeCache()
				if !st.IsRepo {
					a.gitLocalBranches = nil
					a.gitRemoteBranches = nil
					a.gitTags = nil
					a.gitWorktrees = nil
					a.gitCommits = nil
					a.gitCompareResult = nil
					a.gitFilterRelTarget = ""
					a.gitFilterRelAhead = 0
					a.gitFilterRelBehind = 0
					a.gitFilterRelValid = false
					a.gitSelectedSHA = ""
					a.gitSelectedFiles = nil
					a.gitSelectedBranches = nil
					uiSt.invalidateBranchCache()
				} else {
					headChanged := prevStatus.Branch != st.Branch ||
						prevStatus.HeadSHA != st.HeadSHA ||
						prevStatus.Upstream != st.Upstream ||
						prevStatus.Ahead != st.Ahead ||
						prevStatus.Behind != st.Behind
					if a.gitPushModalOpen && !a.gitPushModalLoading && headChanged {
						a.reloadGitPushPreview()
					}
					a.onGitStateRefreshedForPR()
				}
			}
			if rerun {
				a.refreshGit()
			}
			stage1Posted <- rerun
		})

		select {
		case rerun := <-stage1Posted:
			if rerun {
				return
			}
		case <-stage2Ctx.Done():
			return
		}

		defer a.postUI(func() {
			if a.gitRefreshSeq == refreshSeq {
				uiSt.refreshRunning = false
				uiSt.refreshStage1Done = false
				if uiSt.refreshPending && a.gitRepo == repo {
					uiSt.refreshPending = false
					a.refreshGit()
				}
			}
		})

		ctx := stage2Ctx
		var stage2WG sync.WaitGroup

		// Refresh sibling workspace roots concurrently without blocking the active repo.
		if len(roots) > 1 && ctx.Err() == nil {
			for _, r := range roots {
				cleanDir := filepath.Clean(r.Dir)
				if cleanDir == activeRoot {
					continue
				}
				stage2WG.Add(1)
				go func(dir string) {
					defer stage2WG.Done()
					extraSt := git.NewRepo(dir).Status(ctx)
					if ctx.Err() != nil {
						return
					}
					a.postUI(func() {
						if a.gitRepo != repo || uiSt.statusRefreshSeq != statusSeq {
							return
						}
						if a.gitStatusByRoot == nil {
							a.gitStatusByRoot = make(map[string]git.StatusSnapshot, len(roots))
						}
						a.gitStatusByRoot[dir] = extraSt
						invalidateTreeModTimeCache()
					})
				}(cleanDir)
			}
		}

		if !st.IsRepo || ctx.Err() != nil {
			stage2WG.Wait()
			return
		}

		// Stage 2: NumStat (when dirty), Branches/Worktrees, Commit Log + Detail, and
		// DistinctAuthors run concurrently and each publishes immediately when ready.

		if isDirty {
			stage2WG.Add(1)
			go func() {
				defer stage2WG.Done()
				numStaged, numUnstaged, _ := repo.NumStat(ctx)
				if ctx.Err() != nil {
					return
				}
				if numStaged == nil {
					numStaged = map[string]git.LineStat{}
				}
				if numUnstaged == nil {
					numUnstaged = map[string]git.LineStat{}
				}
				a.postUI(func() {
					if a.gitRepo != repo || uiSt.statusRefreshSeq != statusSeq {
						return
					}
					a.gitNumStatStaged = numStaged
					a.gitNumStatUnstaged = numUnstaged
				})
			}()
		}

		// 2A: Branches + Tags + Worktrees
		stage2WG.Add(1)
		go func() {
			defer stage2WG.Done()
			local, remote, tags, wts := repo.BranchesWithStatus(ctx, &st)
			if ctx.Err() != nil {
				return
			}
			a.postUI(func() {
				if a.gitRepo != repo || uiSt.branchesRefreshSeq != branchesSeq {
					return
				}
				a.gitLocalBranches = local
				a.gitRemoteBranches = remote
				a.gitTags = tags
				a.gitWorktrees = wts
				uiSt.invalidateBranchCache()
			})
		}()

		// 2B: Commit Log + Selected Commit Detail
		stage2WG.Add(1)
		go func() {
			defer stage2WG.Done()
			logSnap := fetchLogStage(ctx, st, localSnapshot)
			if ctx.Err() != nil {
				return
			}
			selSHA := resolveSelected(logSnap.commits, curSelSHA)
			cachedFiles, cachedBranches, fullCached := uiSt.lookupCommitDetail(activeRoot, selSHA)
			warmFiles, hasWarmFiles := cachedFiles, fullCached
			if !fullCached && selSHA != "" {
				warmFiles, hasWarmFiles = uiSt.lookupCommitFiles(activeRoot, selSHA)
			}

			a.postUI(func() {
				if a.gitRepo != repo || uiSt.logRefreshSeq != logSeq {
					return
				}
				if strings.TrimSpace(a.gitCompareTarget) != compareTarget || strings.TrimSpace(a.gitCompareSide) != compareSide {
					return
				}
				a.gitCommits = logSnap.commits
				a.gitCompareResult = logSnap.compareRes
				a.gitFilterRelTarget = logSnap.relTarget
				a.gitFilterRelAhead = logSnap.relAhead
				a.gitFilterRelBehind = logSnap.relBehind
				a.gitFilterRelValid = logSnap.relValid
				if logSnap.compareCleared {
					a.gitCompareTarget = ""
					a.gitCompareSide = ""
				}
				a.gitSelectedSHA = selSHA
				if selSHA == "" {
					a.gitSelectedFiles = nil
					a.gitSelectedBranches = nil
				} else if fullCached {
					a.gitSelectedFiles = cachedFiles
					a.gitSelectedBranches = cachedBranches
				} else if hasWarmFiles {
					a.gitSelectedFiles = warmFiles
				}
			})

			if selSHA != "" && !fullCached && ctx.Err() == nil {
				var selFiles []git.CommitFile
				var selBranches []string
				var detailWG sync.WaitGroup
				if hasWarmFiles {
					selFiles = warmFiles
				} else {
					detailWG.Add(1)
					go func() {
						defer detailWG.Done()
						selFiles = repo.CommitFiles(ctx, selSHA)
					}()
				}
				detailWG.Add(1)
				go func() {
					defer detailWG.Done()
					selBranches, _ = repo.CommitContainingBranches(ctx, selSHA)
				}()
				detailWG.Wait()
				if ctx.Err() != nil {
					return
				}
				uiSt.cacheCommitDetail(activeRoot, selSHA, selFiles, selBranches)
				a.postUI(func() {
					if a.gitRepo != repo || uiSt.logRefreshSeq != logSeq || a.gitSelectedSHA != selSHA {
						return
					}
					a.gitSelectedFiles = selFiles
					a.gitSelectedBranches = selBranches
				})
			}
		}()

		// 2C: DistinctAuthors (only when stale/uncached)
		if !authorsFresh {
			stage2WG.Add(1)
			go func() {
				defer stage2WG.Done()
				fresh, err := repo.DistinctAuthors(ctx, 50)
				if err != nil || ctx.Err() != nil {
					return
				}
				a.postUI(func() {
					if a.gitRepo != repo || a.gitRefreshSeq != refreshSeq {
						return
					}
					a.gitLogAuthors = fresh
					uiSt.authorsRepo = activeRoot
					uiSt.authorsAt = time.Now()
				})
			}()
		}

		stage2WG.Wait()
	}()
}

// refreshGitLogOnly incrementally refreshes ONLY the Git Log commit list, branch compare/relation
// summary, and selected commit detail — skipping workspace status, worktrees, branches, numstat,
// and author scans so clicking branches or typing filters responds immediately like IntelliJ IDEA.
func (a *App) refreshGitLogOnly() {
	if a.gitRepo == nil {
		return
	}
	if !a.gitStatus.IsRepo {
		a.refreshGit()
		return
	}
	repo := a.gitRepo
	activeRoot := filepath.Clean(a.activeGitRootDir())
	uiSt := a.gitLogState()
	uiSt.logRefreshSeq++
	logSeq := uiSt.logRefreshSeq
	filter := git.LogFilter{
		Query:  a.gitLogQuery,
		Branch: a.gitBranchFilter,
		Author: a.gitLogAuthorFilter,
		Since:  a.gitLogDateFilter,
		Path:   a.gitLogPathFilter,
		Limit:  120,
	}
	curSelSHA := a.gitSelectedSHA
	compareTarget := strings.TrimSpace(a.gitCompareTarget)
	compareSide := strings.TrimSpace(a.gitCompareSide)
	includeUpstream := a.gitLogIncludeUpstream
	curBranch := strings.TrimSpace(a.gitStatus.Branch)
	localSnapshot := append([]git.BranchInfo(nil), a.gitLocalBranches...)

	type logSnap struct {
		commits        []git.Commit
		compareRes     *git.BranchCompareResult
		compareCleared bool
		relTarget      string
		relAhead       int
		relBehind      int
		relValid       bool
	}

	run := func() logSnap {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var commits []git.Commit
		var compareRes *git.BranchCompareResult
		compareCleared := false
		if compareTarget != "" {
			if cmpRes, err := repo.CompareBranchCommits(ctx, "HEAD", compareTarget, compareSide, 120); err == nil {
				resCopy := cmpRes
				filteredCompare := false
				if q := strings.ToLower(strings.TrimSpace(filter.Query)); q != "" {
					var matched []git.Commit
					for _, cm := range resCopy.Commits {
						if strings.Contains(strings.ToLower(cm.Subject), q) ||
							strings.Contains(strings.ToLower(cm.Body), q) ||
							strings.Contains(strings.ToLower(cm.FullSHA), q) ||
							strings.Contains(strings.ToLower(cm.SHA), q) {
							matched = append(matched, cm)
						}
					}
					resCopy.Commits = matched
					filteredCompare = true
				}
				if au := strings.ToLower(strings.TrimSpace(filter.Author)); au != "" {
					var matched []git.Commit
					for _, cm := range resCopy.Commits {
						if strings.Contains(strings.ToLower(cm.Author), au) ||
							strings.Contains(strings.ToLower(cm.AuthorEmail), au) {
							matched = append(matched, cm)
						}
					}
					resCopy.Commits = matched
					filteredCompare = true
				}
				if filteredCompare && len(resCopy.Commits) > 0 {
					rows := git.ComputeCommitGraph(resCopy.Commits)
					cpCount := 0
					for i := range resCopy.Commits {
						resCopy.Commits[i].Graph = rows[i]
						resCopy.Commits[i].Lane = rows[i].Column
						if resCopy.Commits[i].CherryState == "=" {
							cpCount++
						}
					}
					resCopy.CherryPickedCount = cpCount
				}
				compareRes = &resCopy
				commits = resCopy.Commits
			} else {
				compareCleared = true
				commits = repo.LogFiltered(ctx, filter)
			}
		} else {
			logFilter := filter
			if includeUpstream &&
				logFilter.Branch != "" &&
				logFilter.Branch != "ALL" &&
				logFilter.Branch != "--branches" &&
				logFilter.Branch != "--remotes" &&
				logFilter.Branch != "--tags" {
				branchLookup := logFilter.Branch
				if branchLookup == "HEAD" {
					branchLookup = curBranch
				}
				for _, b := range localSnapshot {
					if b.Name == branchLookup && strings.TrimSpace(b.Upstream) != "" {
						logFilter.ExtraRefs = []string{b.Upstream}
						break
					}
				}
			}
			commits = repo.LogFiltered(ctx, logFilter)
		}

		var relTarget string
		var relAhead, relBehind int
		var relValid bool
		bf := strings.TrimSpace(filter.Branch)
		if compareTarget == "" && bf != "" && bf != "ALL" && bf != "--branches" && bf != "--remotes" && bf != "--tags" && bf != "HEAD" && bf != curBranch {
			if ahead, behind, ok := repo.HeadRelation(ctx, bf); ok {
				relTarget = bf
				relAhead = ahead
				relBehind = behind
				relValid = true
			}
		}
		return logSnap{
			commits:        commits,
			compareRes:     compareRes,
			compareCleared: compareCleared,
			relTarget:      relTarget,
			relAhead:       relAhead,
			relBehind:      relBehind,
			relValid:       relValid,
		}
	}

	resolveSelected := func(commits []git.Commit, current string) string {
		if len(commits) == 0 {
			return ""
		}
		if current != "" {
			for _, cm := range commits {
				if cm.SHA == current || cm.FullSHA == current {
					return cm.SHA
				}
			}
		}
		return commits[0].SHA
	}

	if a.isHeadless() {
		snap := run()
		a.gitCommits = snap.commits
		a.gitCompareResult = snap.compareRes
		a.gitFilterRelTarget = snap.relTarget
		a.gitFilterRelAhead = snap.relAhead
		a.gitFilterRelBehind = snap.relBehind
		a.gitFilterRelValid = snap.relValid
		if snap.compareCleared {
			a.gitCompareTarget = ""
			a.gitCompareSide = ""
		}
		selSHA := resolveSelected(snap.commits, curSelSHA)
		a.gitSelectedSHA = selSHA
		if selSHA != "" {
			if files, branches, ok := uiSt.lookupCommitDetail(activeRoot, selSHA); ok {
				a.gitSelectedFiles = files
				a.gitSelectedBranches = branches
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				a.gitSelectedFiles = repo.CommitFiles(ctx, selSHA)
				a.gitSelectedBranches, _ = repo.CommitContainingBranches(ctx, selSHA)
				uiSt.cacheCommitDetail(activeRoot, selSHA, a.gitSelectedFiles, a.gitSelectedBranches)
			}
		} else {
			a.gitSelectedFiles = nil
			a.gitSelectedBranches = nil
		}
		return
	}
	if a.winClosed.Load() {
		return
	}

	go func() {
		snap := run()
		selSHA := resolveSelected(snap.commits, curSelSHA)
		var selFiles []git.CommitFile
		var selBranches []string
		if selSHA != "" {
			if files, branches, ok := uiSt.lookupCommitDetail(activeRoot, selSHA); ok {
				selFiles = files
				selBranches = branches
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					selFiles = repo.CommitFiles(ctx, selSHA)
				}()
				go func() {
					defer wg.Done()
					selBranches, _ = repo.CommitContainingBranches(ctx, selSHA)
				}()
				wg.Wait()
				uiSt.cacheCommitDetail(activeRoot, selSHA, selFiles, selBranches)
			}
		}
		a.postUI(func() {
			if a.gitRepo != repo || uiSt.logRefreshSeq != logSeq {
				return
			}
			if strings.TrimSpace(a.gitCompareTarget) != compareTarget || strings.TrimSpace(a.gitCompareSide) != compareSide {
				return
			}
			a.gitCommits = snap.commits
			a.gitCompareResult = snap.compareRes
			a.gitFilterRelTarget = snap.relTarget
			a.gitFilterRelAhead = snap.relAhead
			a.gitFilterRelBehind = snap.relBehind
			a.gitFilterRelValid = snap.relValid
			if snap.compareCleared {
				a.gitCompareTarget = ""
				a.gitCompareSide = ""
			}
			a.gitSelectedSHA = selSHA
			a.gitSelectedFiles = selFiles
			a.gitSelectedBranches = selBranches
		})
	}()
}

func (a *App) mergeActiveRootGitStatus(activeRoot string, st git.StatusSnapshot, roots []engine.WorkspaceRoot) {
	next := make(map[string]git.StatusSnapshot, max(1, len(roots)))
	if len(roots) > 0 {
		for _, r := range roots {
			cleanDir := filepath.Clean(r.Dir)
			if cleanDir == activeRoot {
				continue
			}
			if prev, ok := a.gitStatusByRoot[cleanDir]; ok {
				next[cleanDir] = prev
			}
		}
	} else {
		for k, v := range a.gitStatusByRoot {
			if k != activeRoot {
				next[k] = v
			}
		}
	}
	next[activeRoot] = st
	a.gitStatusByRoot = next
}

// optimisticallyRemoveUnstagedPaths immediately prunes discarded paths from the
// active repo's unstaged list so the Git sidebar responds with zero perceived lag
// while refreshGitStatusOnly reconciles exact Git state in the background.
func (a *App) optimisticallyRemoveUnstagedPaths(repoRoot string, relPaths ...string) {
	if len(relPaths) == 0 {
		return
	}
	drop := make(map[string]struct{}, len(relPaths))
	for _, rp := range relPaths {
		if norm := filepath.ToSlash(strings.TrimSpace(rp)); norm != "" {
			drop[norm] = struct{}{}
		}
	}
	if len(drop) == 0 {
		return
	}
	a.optimisticallyRemoveUnstagedFilter(repoRoot, func(f git.FileStatus) bool {
		_, removed := drop[filepath.ToSlash(f.RelPath)]
		return !removed
	})
}

func (a *App) optimisticallyRemoveUnstagedFilter(repoRoot string, keep func(git.FileStatus) bool) {
	if a.gitRepo == nil || !git.SamePath(a.gitRepo.Root(), repoRoot) || len(a.gitStatus.Unstaged) == 0 {
		return
	}
	filtered := make([]git.FileStatus, 0, len(a.gitStatus.Unstaged))
	changed := false
	for _, f := range a.gitStatus.Unstaged {
		if keep(f) {
			filtered = append(filtered, f)
			continue
		}
		changed = true
		delete(a.gitNumStatUnstaged, f.RelPath)
		delete(a.gitNumStatUnstaged, filepath.ToSlash(f.RelPath))
	}
	if !changed {
		return
	}
	a.gitStatus.Unstaged = filtered
	activeRoot := filepath.Clean(a.activeGitRootDir())
	if a.gitStatusByRoot == nil {
		a.gitStatusByRoot = make(map[string]git.StatusSnapshot, 1)
	}
	a.gitStatusByRoot[activeRoot] = a.gitStatus
	invalidateTreeModTimeCache()
}

func (a *App) syncCleanOpenBuffersAfterDiscard(repoRoot string, relPaths []string) {
	if a.eng == nil || a.gitRepo == nil || !git.SamePath(a.gitRepo.Root(), repoRoot) {
		return
	}
	if len(relPaths) > 0 {
		for _, rp := range relPaths {
			a.syncOpenBufferFromDisk(rp)
		}
		return
	}
	cleanRoot := filepath.Clean(a.activeGitRootDir())
	prefix := cleanRoot + string(filepath.Separator)
	for abs := range a.tabs {
		cleanAbs := filepath.Clean(abs)
		if !strings.HasPrefix(cleanAbs, prefix) {
			continue
		}
		if rel, err := filepath.Rel(cleanRoot, cleanAbs); err == nil && rel != "" && !strings.HasPrefix(rel, "..") {
			a.syncOpenBufferFromDisk(filepath.ToSlash(rel))
		}
	}
}

// refreshGitStatusOnly incrementally refreshes ONLY working-tree status & numstat
// (used after stage/unstage/discard/revert/save operations so sidebar updates feel
// instantaneous without running full branch/log/worktree rescans or blocking on
// sibling workspace repositories).
func (a *App) refreshGitStatusOnly() {
	if a.gitRepo == nil || a.winClosed.Load() {
		return
	}
	repo := a.gitRepo
	activeRoot := filepath.Clean(a.activeGitRootDir())
	var roots []engine.WorkspaceRoot
	if a.eng != nil {
		roots = a.eng.WorkspaceRoots()
	}
	uiSt := a.gitLogState()
	uiSt.statusRefreshSeq++
	seq := uiSt.statusRefreshSeq
	useFastStatus := a.gitStatus.IsRepo && a.gitStatus.Ignored != nil
	var missingExtraRoots []string
	if len(roots) > 1 {
		for _, r := range roots {
			cleanDir := filepath.Clean(r.Dir)
			if cleanDir == activeRoot {
				continue
			}
			if _, ok := a.gitStatusByRoot[cleanDir]; !ok {
				missingExtraRoots = append(missingExtraRoots, cleanDir)
			}
		}
	}

	if a.isHeadless() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var st git.StatusSnapshot
		if useFastStatus {
			st = repo.StatusFast(ctx)
			if st.IsRepo {
				st.Ignored = a.gitStatus.Ignored
			}
		} else {
			st = repo.Status(ctx)
		}
		var numStaged, numUnstaged map[string]git.LineStat
		if st.IsRepo && (len(st.Staged) > 0 || len(st.Unstaged) > 0 || len(st.Conflicts) > 0) {
			numStaged, numUnstaged, _ = repo.NumStat(ctx)
		}
		if numStaged == nil {
			numStaged = map[string]git.LineStat{}
		}
		if numUnstaged == nil {
			numUnstaged = map[string]git.LineStat{}
		}
		a.gitStatus = st
		a.mergeActiveRootGitStatus(activeRoot, st, roots)
		for _, dir := range missingExtraRoots {
			a.gitStatusByRoot[dir] = git.NewRepo(dir).Status(ctx)
		}
		a.gitNumStatStaged = numStaged
		a.gitNumStatUnstaged = numUnstaged
		invalidateTreeModTimeCache()
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var st git.StatusSnapshot
		if useFastStatus {
			st = repo.StatusFast(ctx)
		} else {
			st = repo.Status(ctx)
		}
		isDirty := st.IsRepo && (len(st.Staged) > 0 || len(st.Unstaged) > 0 || len(st.Conflicts) > 0)
		a.postUI(func() {
			if a.gitRepo != repo || uiSt.statusRefreshSeq != seq {
				return
			}
			if useFastStatus && st.IsRepo && a.gitStatus.Ignored != nil {
				st.Ignored = a.gitStatus.Ignored
			}
			a.gitStatus = st
			a.mergeActiveRootGitStatus(activeRoot, st, roots)
			if !isDirty {
				a.gitNumStatStaged = map[string]git.LineStat{}
				a.gitNumStatUnstaged = map[string]git.LineStat{}
			}
			invalidateTreeModTimeCache()
		})

		if isDirty {
			numStaged, numUnstaged, _ := repo.NumStat(ctx)
			if numStaged == nil {
				numStaged = map[string]git.LineStat{}
			}
			if numUnstaged == nil {
				numUnstaged = map[string]git.LineStat{}
			}
			a.postUI(func() {
				if a.gitRepo != repo || uiSt.statusRefreshSeq != seq {
					return
				}
				a.gitNumStatStaged = numStaged
				a.gitNumStatUnstaged = numUnstaged
			})
		}

		for _, dir := range missingExtraRoots {
			go func(extraDir string) {
				extraCtx, extraCancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer extraCancel()
				extraSt := git.NewRepo(extraDir).Status(extraCtx)
				a.postUI(func() {
					if a.gitRepo != repo {
						return
					}
					if a.gitStatusByRoot == nil {
						a.gitStatusByRoot = make(map[string]git.StatusSnapshot, len(roots))
					}
					a.gitStatusByRoot[extraDir] = extraSt
					invalidateTreeModTimeCache()
				})
			}(dir)
		}
	}()
}

// runGitDiscardOp executes working-tree discard/clean actions off the UI thread,
// optimistically removes discarded entries from the sidebar as soon as git finishes,
// reloads affected clean open buffers, and reconciles via lightweight refreshGitStatusOnly.
func (a *App) runGitDiscardOp(label string, optimisticRemove func(), syncPaths []string, fn func(ctx context.Context) error) {
	repo := a.gitRepo
	if repo == nil || a.winClosed.Load() {
		return
	}
	repoRoot := repo.Root()
	opID := a.beginGitOp(label)
	a.statusMsg = label + "..."
	execFn := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return fn(ctx)
	}
	finish := func(err error, elapsed time.Duration) {
		if a.gitRepo != repo {
			if err != nil {
				a.notifyToast(label+" · "+filepath.Base(repo.Root()), err.Error(), "error")
			}
			return
		}
		if err != nil {
			a.statusMsg = label + a.tr("失败: ", " failed: ") + err.Error()
			a.notifyGitOpError(label, err, func() { a.runGitDiscardOp(label, optimisticRemove, syncPaths, fn) })
			a.refreshGitStatusOnly()
			return
		}
		a.statusMsg = label + a.tr("完成", " done")
		a.notifyToast(label+a.tr(" 完成", " Complete"), a.formatGitOpElapsed(elapsed), "success")
		if optimisticRemove != nil {
			optimisticRemove()
		}
		a.syncCleanOpenBuffersAfterDiscard(repoRoot, syncPaths)
		a.requestFilesRefresh()
		a.refreshGitStatusOnly()
		if dt := a.activeDiffTab(); dt != nil {
			a.loadGitDiffIntoTab(dt)
		} else if a.page == 1 && a.gitDiffRelPath != "" {
			a.loadGitDiff(a.gitDiffRelPath, a.gitDiffStaged)
		}
	}
	if a.isHeadless() {
		err := execFn()
		elapsed := a.endGitOp(opID)
		finish(err, elapsed)
		return
	}
	go func() {
		err := execFn()
		elapsed := a.endGitOp(opID)
		a.postUI(func() {
			finish(err, elapsed)
		})
	}()
}

// runGitStageOp runs lightweight stage/unstage commands without noisy success toasts or
// full branch/log/worktree rescans, giving instant checkbox responsiveness.
func (a *App) runGitStageOp(label string, fn func(ctx context.Context) error) {
	repo := a.gitRepo
	if repo == nil || a.winClosed.Load() {
		return
	}
	execFn := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return fn(ctx)
	}
	if a.isHeadless() {
		if err := execFn(); err != nil {
			a.statusMsg = label + a.tr("失败: ", " failed: ") + err.Error()
			a.notifyGitOpError(label, err, func() { a.runGitStageOp(label, fn) })
		} else {
			a.statusMsg = label
		}
		a.refreshGitStatusOnly()
		return
	}
	go func() {
		err := execFn()
		a.postUI(func() {
			if a.gitRepo != repo {
				if err != nil {
					a.notifyToast(label+" · "+filepath.Base(repo.Root()), err.Error(), "error")
				}
				return
			}
			if err != nil {
				a.statusMsg = label + a.tr("失败: ", " failed: ") + err.Error()
				a.notifyGitOpError(label, err, func() { a.runGitStageOp(label, fn) })
			} else {
				a.statusMsg = label
			}
			a.refreshGitStatusOnly()
			if dt := a.activeDiffTab(); dt != nil && (dt.Kind == diffTabFile || dt.Kind == diffTabAllChanges) {
				a.loadGitDiffIntoTab(dt)
			}
		})
	}()
}

// notifyGitOpError surfaces a failed Git operation toast; when the failure is a
// stale .git/index.lock conflict, it attaches a 1-click "Unlock & Retry" action.
func (a *App) notifyGitOpError(label string, err error, retry func()) {
	repo := a.gitRepo
	title := label + a.tr(" 失败", " Failed")
	if !git.IsIndexLockError(err) || a.gitRepo == nil || retry == nil {
		a.notifyToast(title, err.Error(), "error")
		return
	}
	if a.eng != nil {
		a.eng.Log("error", "IDE", title, err.Error())
	}
	a.pendingToasts = append(a.pendingToasts, ui.Toast{
		Title:       title,
		Description: a.tr("检测到残留锁文件 .git/index.lock；确认无其他 Git 进程在运行后可一键清理并重试。", "Detected .git/index.lock; if no other Git process is running, click to remove the lock and retry."),
		Type:        "error",
		Timeout:     9 * time.Second,
		Action:      a.tr("清理锁并重试", "Unlock & Retry"),
		OnAction: func() {
			if a.gitRepo != repo {
				a.notifyToast(title, a.tr("Git 仓库已切换，请在原仓库中重试。", "Repository changed. Retry in the original repository."), "warning")
				return
			}
			a.unlockGitIndexAndRetry(label, retry)
		},
	})
}

func (a *App) unlockGitIndexAndRetry(retryLabel string, retry func()) {
	repo := a.gitRepo
	if repo == nil {
		return
	}
	runRemove := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return repo.RemoveIndexLock(ctx)
	}
	onDone := func(err error) {
		if repo != a.gitRepo {
			return
		}
		if err != nil {
			a.statusMsg = a.tr("清理 .git/index.lock 失败: ", "Failed to remove .git/index.lock: ") + err.Error()
			a.notifyToast(a.tr("清理锁文件失败", "Remove Lock Failed"), err.Error(), "error")
			a.refreshGit()
			return
		}
		if retry != nil {
			a.statusMsg = a.tr("已清理 .git/index.lock，正在重试 ", "Removed .git/index.lock, retrying ") + retryLabel
			retry()
			return
		}
		a.statusMsg = a.tr("已清理 .git/index.lock", "Removed .git/index.lock")
		a.notifyToast(a.tr("已清理锁文件", "Lock Removed"), ".git/index.lock", "success")
		a.refreshGit()
	}
	if a.isHeadless() {
		onDone(runRemove())
		return
	}
	if a.winClosed.Load() {
		return
	}
	go func() {
		err := runRemove()
		a.postUI(func() {
			onDone(err)
		})
	}()
}

type gitOpEntry struct {
	id        uint64
	label     string
	startedAt time.Time
}

type gitOpTracker struct {
	nextID uint64
	ops    []gitOpEntry
}

var (
	gitOpMu       sync.Mutex
	gitOpTrackers = map[*App]*gitOpTracker{}
)

func (a *App) beginGitOp(label string) uint64 {
	gitOpMu.Lock()
	defer gitOpMu.Unlock()
	tr, ok := gitOpTrackers[a]
	if !ok {
		tr = &gitOpTracker{}
		gitOpTrackers[a] = tr
	}
	tr.nextID++
	tr.ops = append(tr.ops, gitOpEntry{
		id:        tr.nextID,
		label:     label,
		startedAt: time.Now(),
	})
	return tr.nextID
}

func (a *App) endGitOp(id uint64) time.Duration {
	gitOpMu.Lock()
	defer gitOpMu.Unlock()
	tr := gitOpTrackers[a]
	if tr == nil {
		return 0
	}
	for i, op := range tr.ops {
		if op.id == id {
			d := time.Since(op.startedAt)
			tr.ops = append(tr.ops[:i], tr.ops[i+1:]...)
			return d
		}
	}
	return 0
}

func (a *App) activeGitOps() []gitOpEntry {
	gitOpMu.Lock()
	defer gitOpMu.Unlock()
	tr := gitOpTrackers[a]
	if tr == nil || len(tr.ops) == 0 {
		return nil
	}
	out := make([]gitOpEntry, len(tr.ops))
	copy(out, tr.ops)
	return out
}

func (a *App) formatGitOpElapsed(d time.Duration) string {
	if d < time.Millisecond {
		return a.tr("操作已完成", "Operation completed")
	}
	if d < time.Second {
		return fmt.Sprintf(a.tr("耗时 %dms", "Completed in %dms"), d.Milliseconds())
	}
	return fmt.Sprintf(a.tr("耗时 %.1fs", "Completed in %.1fs"), d.Seconds())
}

// runGitOp executes a mutating git action off the UI thread, tracks live
// progress for the status bar & Git sidebar spinner, emits a completion/error
// toast, and refreshes Git state.
func (a *App) runGitOp(label string, fn func(ctx context.Context) error) {
	repo := a.gitRepo
	if repo == nil || a.winClosed.Load() {
		return
	}
	opID := a.beginGitOp(label)
	a.statusMsg = label + "..."
	execFn := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return fn(ctx)
	}
	if a.isHeadless() {
		err := execFn()
		elapsed := a.endGitOp(opID)
		if err != nil {
			a.statusMsg = label + a.tr("失败: ", " failed: ") + err.Error()
			a.notifyGitOpError(label, err, func() { a.runGitOp(label, fn) })
		} else {
			a.statusMsg = label + a.tr("完成", " done")
			a.notifyToast(label+a.tr(" 完成", " Complete"), a.formatGitOpElapsed(elapsed), "success")
		}
		a.refreshGit()
		return
	}
	go func() {
		err := execFn()
		elapsed := a.endGitOp(opID)
		a.postUI(func() {
			if a.gitRepo != repo {
				if err != nil {
					a.notifyToast(label+" · "+filepath.Base(repo.Root()), err.Error(), "error")
				}
				return
			}
			if err != nil {
				a.statusMsg = label + a.tr("失败: ", " failed: ") + err.Error()
				a.notifyGitOpError(label, err, func() { a.runGitOp(label, fn) })
			} else {
				a.statusMsg = label + a.tr("完成", " done")
				a.notifyToast(label+a.tr(" 完成", " Complete"), a.formatGitOpElapsed(elapsed), "success")
			}
			a.requestFilesRefresh()
			a.refreshGit()
			if dt := a.activeDiffTab(); dt != nil {
				a.loadGitDiffIntoTab(dt)
			} else if a.page == 1 && a.gitDiffRelPath != "" {
				a.loadGitDiff(a.gitDiffRelPath, a.gitDiffStaged)
			}
		})
	}()
}

// gitOpProgressBanner renders a slim live progress strip inside the Git sidebar
// whenever one or more Git operations are in flight.
func (a *App) gitOpProgressBanner(c *ui.Context, p theme.Palette) {
	ops := a.activeGitOps()
	if len(ops) == 0 {
		return
	}
	latest := ops[len(ops)-1]
	label := latest.label + "..."
	if len(ops) > 1 {
		label = fmt.Sprintf("%s... (+%d)", latest.label, len(ops)-1)
	}
	ui.Column(c.Key("git-op-banner")).FillWidth().Shrink(0).Background(p.Accent.Alpha(0.08)).
		BorderWidth(0, 0, 1, 0).BorderColor(p.Accent.Alpha(0.25)).Children(func() {
		ui.Row(c).Height(26).Padding(0, 10).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			wincSpinner(c, 11, p.Accent)
			ui.Text(c, label).FontSize(11).Bold().TextColor(p.Accent).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		})
		ui.Box(c).Height(2).FillWidth().Background(p.Accent.Alpha(0.55))
	})
}

type gitAutoFetchState struct {
	gen         uint64
	timer       *time.Timer
	cancel      context.CancelFunc
	running     bool
	stopped     bool
	firstFired  bool
	lastFetchAt time.Time
	repo        *git.Repo
}

var (
	gitAutoFetchMu     sync.Mutex
	gitAutoFetchStates = map[*App]*gitAutoFetchState{}
)

// scheduleGitAutoFetch cancels any prior timer or in-flight background fetch
// (e.g. after switching project/repo or changing settings) and arms a fresh
// silent `git fetch --all --prune` cycle according to cfg. The first cycle for
// a newly opened repo fires after 5s; subsequent cycles use the configured interval.
func (a *App) scheduleGitAutoFetch() {
	enabled := a.cfg.ModuleEnabled("git") && a.cfg.GitAutoFetch
	interval := time.Duration(a.cfg.EffectiveGitAutoFetchIntervalSec()) * time.Second
	win := a.windowSnapshot()

	var prevCancel context.CancelFunc
	gitAutoFetchMu.Lock()
	st, ok := gitAutoFetchStates[a]
	if !ok {
		if !enabled || win == nil {
			gitAutoFetchMu.Unlock()
			return
		}
		st = &gitAutoFetchState{repo: a.gitRepo}
		gitAutoFetchStates[a] = st
	}
	if st.repo != a.gitRepo {
		st.repo = a.gitRepo
		st.firstFired = false
		st.lastFetchAt = time.Time{}
	}
	st.gen++
	myGen := st.gen
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	if st.cancel != nil {
		prevCancel = st.cancel
		st.cancel = nil
	}
	st.running = false
	if !enabled || win == nil {
		gitAutoFetchMu.Unlock()
		if prevCancel != nil {
			prevCancel()
		}
		return
	}
	st.stopped = false
	delay := interval
	if !st.firstFired {
		delay = 5 * time.Second
		if interval < delay {
			delay = interval
		}
	}
	st.timer = time.AfterFunc(delay, func() {
		a.triggerSilentAutoFetch(myGen)
	})
	gitAutoFetchMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

// maybeAutoFetchOnGitLogOpen triggers an immediate silent background fetch
// when Git Log is opened if auto-fetch is enabled and at least 60s have elapsed
// since the last fetch. Strictly skipped when a.win == nil (headless tests).
func (a *App) maybeAutoFetchOnGitLogOpen() {
	if a.windowSnapshot() == nil || !a.cfg.ModuleEnabled("git") || !a.cfg.GitAutoFetch || a.gitRepo == nil {
		return
	}
	if !a.gitStatus.IsRepo || len(a.activeGitOps()) > 0 || a.gitStatus.OpState.InProgress() {
		return
	}
	gitAutoFetchMu.Lock()
	st, ok := gitAutoFetchStates[a]
	if !ok {
		st = &gitAutoFetchState{repo: a.gitRepo}
		gitAutoFetchStates[a] = st
	}
	if st.stopped || st.running {
		gitAutoFetchMu.Unlock()
		return
	}
	if st.repo == a.gitRepo && !st.lastFetchAt.IsZero() && time.Since(st.lastFetchAt) < 60*time.Second {
		gitAutoFetchMu.Unlock()
		return
	}
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	st.repo = a.gitRepo
	st.gen++
	myGen := st.gen
	st.firstFired = true
	gitAutoFetchMu.Unlock()

	a.triggerSilentAutoFetch(myGen)
}

// stopGitAutoFetch cancels any pending timer and in-flight background fetch on window close.
func (a *App) stopGitAutoFetch() {
	var prevCancel context.CancelFunc
	gitAutoFetchMu.Lock()
	if st, ok := gitAutoFetchStates[a]; ok {
		st.stopped = true
		st.gen++
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		if st.cancel != nil {
			prevCancel = st.cancel
			st.cancel = nil
		}
		delete(gitAutoFetchStates, a)
	}
	gitAutoFetchMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

func (a *App) triggerSilentAutoFetch(expectedGen uint64) {
	if a.windowSnapshot() == nil {
		return
	}
	a.postUI(func() {
		if a.windowSnapshot() == nil || !a.cfg.ModuleEnabled("git") || !a.cfg.GitAutoFetch {
			return
		}
		gitAutoFetchMu.Lock()
		st := gitAutoFetchStates[a]
		if st == nil || st.stopped || st.gen != expectedGen || st.running {
			gitAutoFetchMu.Unlock()
			return
		}
		st.firstFired = true
		repo := a.gitRepo
		if repo == nil || !a.gitStatus.IsRepo || len(a.activeGitOps()) > 0 || a.gitStatus.OpState.InProgress() {
			gitAutoFetchMu.Unlock()
			a.scheduleGitAutoFetch()
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		st.running = true
		st.cancel = cancel
		gitAutoFetchMu.Unlock()

		go func() {
			// Offline errors or repos without remotes are ignored silently:
			// no Toast, no statusMsg noise, and no stderr/log output.
			fetched, err := repo.FetchNonInteractive(ctx)
			cancel()

			gitAutoFetchMu.Lock()
			stale := true
			if cur := gitAutoFetchStates[a]; cur != nil && !cur.stopped && cur.gen == expectedGen {
				cur.running = false
				cur.cancel = nil
				cur.lastFetchAt = time.Now()
				stale = false
			}
			gitAutoFetchMu.Unlock()

			if stale {
				return
			}
			a.postUI(func() {
				if fetched && err == nil && a.gitRepo == repo {
					a.refreshGit()
				}
				a.scheduleGitAutoFetch()
			})
		}()
	})
}

// runSilentAutoFetchOnce executes one silent background fetch synchronously
// (no Toast, no progress spinner, skips repos with no remote, silences offline errors).
func (a *App) runSilentAutoFetchOnce() (bool, error) {
	if !a.cfg.ModuleEnabled("git") || !a.cfg.GitAutoFetch || a.gitRepo == nil {
		return false, nil
	}
	if len(a.activeGitOps()) > 0 || a.gitStatus.OpState.InProgress() {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fetched, err := a.gitRepo.FetchNonInteractive(ctx)
	if fetched && err == nil {
		a.refreshGit()
	}
	return fetched, err
}

// wincMicroCheckbox draws a crisp Winc-style 14x14 rounded checkbox without heavy OS chrome.
func wincMicroCheckbox(c *ui.Context, p theme.Palette, key string, checked bool, tip string) bool {
	box := ui.Box(c.Key(key)).Width(14).Height(14).Shrink(0).Radius(3.5).
		Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
	if tip != "" {
		box.Label(tip)
	}
	hovered := box.Hovered()
	borderCol := p.TextDim.Alpha(0.75)
	if hovered {
		borderCol = p.TextMuted
	}
	fillCol := ui.Transparent
	if checked {
		fillCol = p.AccentFill
		if hovered {
			fillCol = p.Accent
		}
		borderCol = fillCol
	}
	onAccent := p.OnAccent
	box.Draw(func(pt *ui.Painter, r ui.Rect) {
		if checked {
			pt.Fill(r, fillCol, 3.5)
			chk := &ui.Path{}
			chk.Cap(ui.RoundCap)
			chk.MoveTo(r.X+3.2, r.Y+7.2)
			chk.LineTo(r.X+5.9, r.Y+10.0)
			chk.LineTo(r.X+10.9, r.Y+4.3)
			pt.StrokePath(chk, 1.65, onAccent)
		} else {
			if hovered {
				pt.Fill(r, p.Hover, 3.5)
			}
			pt.Stroke(r, borderCol, 3.5, 1.2)
		}
	})
	return box.Clicked()
}

func sumSectionNumStat(files []git.FileStatus, stats map[string]git.LineStat) (added, deleted int) {
	if len(stats) == 0 {
		return 0, 0
	}
	for _, f := range files {
		if st, ok := stats[f.RelPath]; ok && !st.Binary {
			added += st.Added
			deleted += st.Deleted
		}
	}
	return added, deleted
}

func formatCompactParentDir(dir string) string {
	dir = filepath.ToSlash(dir)
	if dir == "" || dir == "." {
		return ""
	}
	parts := strings.Split(dir, "/")
	if len(parts) <= 2 {
		return dir
	}
	return ".../" + strings.Join(parts[len(parts)-2:], "/")
}

// changesSidebarBody renders Winc's pixel-accurate Git Source Control sidebar (View 2):
// top branch/sync bar, optional operation banner, scrollable checkbox changes list with live +N/-M,
// pinned collapsible Worktrees & Stashes sections, and bottom-pinned Commit Composer.
type mergedGitMemo struct {
	sigA      uint64
	sigB      uint64
	rootCount int
	snap      git.StatusSnapshot
}

var (
	mergedGitMemoMu sync.Mutex
	mergedGitMemos  = map[*App]*mergedGitMemo{}
)

func hashMixStr(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	h ^= 0xff
	h *= 1099511628211
	return h
}

func hashMixU64(h, v uint64) uint64 {
	h ^= v
	h *= 1099511628211
	return h
}

func hashFileStatusSlice(hA, hB uint64, list []git.FileStatus) (uint64, uint64) {
	n := len(list)
	hA = hashMixU64(hA, uint64(n))
	hB = hashMixU64(hB, uint64(uintptr(unsafe.Pointer(unsafe.SliceData(list)))))
	if n > 0 {
		first := list[0]
		last := list[n-1]
		hA = hashMixStr(hA, first.RelPath)
		hA = hashMixStr(hA, first.Code)
		if first.Conflict {
			hA = hashMixU64(hA, 1)
		}
		hB = hashMixStr(hB, last.RelPath)
		hB = hashMixStr(hB, last.Code)
		if last.Conflict {
			hB = hashMixU64(hB, 1)
		}
	}
	return hA, hB
}

// mergedTreeGitStatus returns a unified Git status snapshot for the file tree:
// in single-root mode it returns a.gitStatus directly; in multi-root mode it
// prefixes each root's changed/ignored paths with "<rootAlias>/" so every
// attached project renders live Git badges simultaneously. Results are cached
// per App by a lightweight O(roots) fingerprint to avoid rebuilding the merged
// slices and Ignored map on every UI frame.
func (a *App) mergedTreeGitStatus() git.StatusSnapshot {
	if a.eng == nil || !a.eng.IsMultiRoot() {
		return a.gitStatus
	}
	roots := a.eng.WorkspaceRoots()
	var sigA uint64 = 14695981039346656037
	var sigB uint64 = 1099511628211
	sigA = hashMixStr(sigA, a.gitStatus.Branch)
	sigB = hashMixU64(sigB, uint64(len(a.gitStatusByRoot)))
	for _, r := range roots {
		cleanDir := filepath.Clean(r.Dir)
		sigA = hashMixStr(sigA, r.Name)
		sigB = hashMixStr(sigB, cleanDir)
		st, ok := a.gitStatusByRoot[cleanDir]
		if !ok || !st.IsRepo {
			sigA = hashMixU64(sigA, 0)
			continue
		}
		sigA = hashMixU64(sigA, 1)
		sigA = hashMixStr(sigA, st.Branch)
		sigB = hashMixStr(sigB, st.HeadSHA)
		sigA, sigB = hashFileStatusSlice(sigA, sigB, st.Conflicts)
		sigA, sigB = hashFileStatusSlice(sigA, sigB, st.Staged)
		sigA, sigB = hashFileStatusSlice(sigA, sigB, st.Unstaged)
		sigA = hashMixU64(sigA, uint64(len(st.Ignored)))
	}

	mergedGitMemoMu.Lock()
	if memo := mergedGitMemos[a]; memo != nil && memo.sigA == sigA && memo.sigB == sigB && memo.rootCount == len(roots) {
		snap := memo.snap
		mergedGitMemoMu.Unlock()
		return snap
	}
	mergedGitMemoMu.Unlock()

	totalIgnored := 0
	totalConflicts, totalStaged, totalUnstaged := 0, 0, 0
	for _, r := range roots {
		st, ok := a.gitStatusByRoot[filepath.Clean(r.Dir)]
		if !ok || !st.IsRepo {
			continue
		}
		totalConflicts += len(st.Conflicts)
		totalStaged += len(st.Staged)
		totalUnstaged += len(st.Unstaged)
		totalIgnored += len(st.Ignored)
	}

	out := git.StatusSnapshot{
		Branch:    a.gitStatus.Branch,
		Conflicts: make([]git.FileStatus, 0, totalConflicts),
		Staged:    make([]git.FileStatus, 0, totalStaged),
		Unstaged:  make([]git.FileStatus, 0, totalUnstaged),
		Ignored:   make(map[string]bool, totalIgnored),
	}
	for _, r := range roots {
		st, ok := a.gitStatusByRoot[filepath.Clean(r.Dir)]
		if !ok || !st.IsRepo {
			continue
		}
		out.IsRepo = true
		prefix := r.Name + "/"
		for _, f := range st.Conflicts {
			fc := f
			fc.RelPath = prefix + strings.TrimPrefix(filepath.ToSlash(f.RelPath), "/")
			out.Conflicts = append(out.Conflicts, fc)
		}
		for _, f := range st.Staged {
			fc := f
			fc.RelPath = prefix + strings.TrimPrefix(filepath.ToSlash(f.RelPath), "/")
			out.Staged = append(out.Staged, fc)
		}
		for _, f := range st.Unstaged {
			fc := f
			fc.RelPath = prefix + strings.TrimPrefix(filepath.ToSlash(f.RelPath), "/")
			out.Unstaged = append(out.Unstaged, fc)
		}
		for ign := range st.Ignored {
			out.Ignored[prefix+strings.TrimPrefix(filepath.ToSlash(ign), "/")] = true
		}
	}

	mergedGitMemoMu.Lock()
	if len(mergedGitMemos) > 32 {
		clear(mergedGitMemos)
	}
	mergedGitMemos[a] = &mergedGitMemo{
		sigA:      sigA,
		sigB:      sigB,
		rootCount: len(roots),
		snap:      out,
	}
	mergedGitMemoMu.Unlock()
	return out
}

func (a *App) renderGitRepoSwitcherBar(c *ui.Context, p theme.Palette) {
	roots := a.eng.WorkspaceRoots()
	if len(roots) <= 1 {
		return
	}
	activeDir := filepath.Clean(a.activeGitRootDir())
	activeName := filepath.Base(activeDir)
	for _, r := range roots {
		if filepath.Clean(r.Dir) == activeDir {
			activeName = r.Name
			break
		}
	}
	ui.Row(c.Key("git-sb-repo-bar")).Height(28).Shrink(0).Padding(0, 8).Gap(6).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Text(c, a.tr("仓库", "Repo")).FontSize(10.5).Bold().TextColor(p.TextDim)
		chip := ui.Row(c.Key("git-sb-repo-pick")).Height(20).Padding(0, 6).Gap(4).Grow(1).MinWidth(0).
			AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
			Transition(theme.HoverTransition())
		if chip.Hovered() {
			chip.Background(p.Hover)
		}
		chip.Children(func() {
			theme.DrawIcon(c, theme.IconFolder, 11.5, p.Accent)
			ui.Text(c, activeName).FontSize(11).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			theme.DrawIcon(c, theme.IconChevD, 8.5, p.TextDim)
		})
		chip.Menu(a.gitRepositoryMenu)
	})
}

func (a *App) changesSidebarBody(c *ui.Context, p theme.Palette) {
	targetRepo := a.gitRepo
	if !a.gitStatus.IsRepo {
		ui.Column(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
			a.renderGitRepoSwitcherBar(c, p)
			ui.Column(c).Grow(1).FillWidth().Center().Gap(6).Padding(16).Children(func() {
				theme.DrawIcon(c, theme.IconGit, 20, p.TextDim)
				ui.Text(c, a.tr("当前目录不是 Git 仓库", "Not a Git repository")).FontSize(12).Bold().TextColor(p.TextMuted)
			})
		})
		return
	}
	if a.btCollapsed == nil {
		a.btCollapsed = make(map[string]bool)
	}
	st := a.gitStatus

	ui.Column(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
		a.renderGitRepoSwitcherBar(c, p)

		// Compact 28px Segmented Mode Bar: Changes | PR
		var prBadgeCount int
		var prHasReviewReq bool
		if a.pr.repos != nil {
			if cache := a.pr.repos[a.activePRRepoRoot()]; cache != nil && len(cache.PRs) > 0 {
				reviewReq := 0
				openCount := 0
				for _, item := range cache.PRs {
					if item.State == pr.StateOpen || item.State == pr.StateDraft {
						openCount++
						if item.ReviewRequested {
							reviewReq++
						}
					}
				}
				if reviewReq > 0 {
					prBadgeCount = reviewReq
					prHasReviewReq = true
				} else {
					prBadgeCount = openCount
				}
			}
		}
		ui.Row(c.Key("git-sb-mode-bar")).Height(28).Shrink(0).FillWidth().Padding(3, 6).Gap(3).
			AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			changesActive := a.pr.gitSidebarMode == gitSidebarModeChanges
			changesBtn := ui.Row(c.Key("git-sb-mode-changes")).Height(22).Grow(1).MinWidth(0).Padding(0, 6).Gap(4).
				Center().Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
			if changesActive {
				changesBtn.Background(p.CurrentFile).BorderWidth(1).BorderColor(p.Border)
			} else if changesBtn.Hovered() {
				changesBtn.Background(p.Hover)
			}
			changesBtn.Children(func() {
				lblCol := p.TextMuted
				if changesActive {
					lblCol = p.Text
				}
				lbl := ui.Text(c, a.tr("变更", "Changes")).FontSize(11).TextColor(lblCol).SingleLine()
				if changesActive {
					lbl.Bold()
				}
			})
			if changesBtn.Clicked() {
				a.pr.gitSidebarMode = gitSidebarModeChanges
			}

			prModeActive := a.pr.gitSidebarMode == gitSidebarModePR
			prBtn := ui.Row(c.Key("git-sb-mode-pr")).Height(22).Grow(1).MinWidth(0).Padding(0, 6).Gap(4).
				Center().Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
			if prModeActive {
				prBtn.Background(p.CurrentFile).BorderWidth(1).BorderColor(p.Border)
			} else if prBtn.Hovered() {
				prBtn.Background(p.Hover)
			}
			prBtn.Children(func() {
				icCol := p.TextMuted
				lblCol := p.TextMuted
				if prModeActive {
					icCol = p.Accent
					lblCol = p.Text
				}
				theme.DrawIcon(c, theme.IconPR, 11, icCol)
				lbl := ui.Text(c, "PR").FontSize(11).TextColor(lblCol).SingleLine()
				if prModeActive {
					lbl.Bold()
				}
				if prBadgeCount > 0 {
					badgeBg := p.Hover
					badgeFg := p.TextMuted
					if prHasReviewReq {
						badgeBg = p.Warning.Alpha(0.18)
						badgeFg = p.Warning
					} else if prModeActive {
						badgeBg = p.Accent.Alpha(0.16)
						badgeFg = p.Accent
					}
					ui.Row(c).Height(14).Padding(0, 4).Center().Radius(7).Background(badgeBg).Shrink(0).Children(func() {
						ui.Textf(c, "%d", prBadgeCount).FontSize(9.5).Bold().TextColor(badgeFg).FontFeatures("tnum").SingleLine()
					})
				}
			})
			if prBtn.Clicked() {
				a.pr.gitSidebarMode = gitSidebarModePR
				cache := a.prRepoCacheFor(a.activePRRepoRoot())
				if !cache.Loading && cache.LoadedAt.IsZero() {
					a.refreshPRList(false)
				}
			}
		})

		if a.pr.gitSidebarMode == gitSidebarModePR {
			a.prSidebarBody(c, p)
			return
		}

		// 1. Top Header Bar (30px): Branch switcher pill + Pull/Push/Fetch/All-Diff/Refresh icons
		ui.Row(c).Height(30).Shrink(0).Padding(0, 6, 0, 8).Gap(2).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			brChip := ui.Row(c.Key("git-sb-branch")).Height(22).Padding(0, 5).Gap(5).
				Grow(1).MinWidth(0).AlignItems(ui.Center).Radius(theme.RadiusRow).
				Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
			if brChip.Hovered() {
				brChip.Background(p.Hover)
			}
			brChip.Children(func() {
				theme.DrawIcon(c, theme.IconGit, 11.5, p.Accent)
				brName := st.Branch
				if brName == "" {
					brName = "HEAD"
				}
				ui.Text(c, brName).FontSize(11.5).Bold().TextColor(p.Text).
					Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				theme.DrawIcon(c, theme.IconChevD, 8.5, p.TextDim)
			})
			if brChip.Clicked() {
				a.openBranchPickerAt("sidebar")
			}

			ui.Row(c).Gap(1).AlignItems(ui.Center).Shrink(0).Children(func() {
				// Pull icon + optional behind count
				pullBtn := ui.Row(c.Key("git-pull")).Height(22).Padding(0, 4).Gap(2).
					Center().Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
					Label(a.tr("拉取远程 (Git Pull，右键选择策略)", "Git Pull (right-click for strategy)")).
					Transition(theme.HoverTransition())
				if pullBtn.Hovered() {
					pullBtn.Background(p.Hover)
				}
				pullBtn.Children(func() {
					icCol := p.TextMuted
					if st.Behind > 0 {
						icCol = p.Accent
					}
					theme.DrawIcon(c, theme.IconPull, 11.5, icCol)
					if st.Behind > 0 {
						ui.Textf(c, "%d", st.Behind).FontSize(9.5).Bold().TextColor(p.Accent)
					}
				})
				pullBtn.ContextMenu(func(m *ui.Menu) {
					a.pullStrategyMenu(m, "")
				})
				if pullBtn.Clicked() {
					a.triggerGitPull("", git.PullStrategyAuto)
				}

				// Push icon + optional ahead count
				pushBtn := ui.Row(c.Key("git-push")).Height(22).Padding(0, 4).Gap(2).
					Center().Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
					Label(a.tr("推送远程 (Git Push...，右键快速推送)", "Git Push... (right-click for quick push)")).
					Transition(theme.HoverTransition())
				if pushBtn.Hovered() {
					pushBtn.Background(p.Hover)
				}
				pushBtn.Children(func() {
					icCol := p.TextMuted
					if st.Ahead > 0 {
						icCol = p.GitAdd
					}
					theme.DrawIcon(c, theme.IconPush, 11.5, icCol)
					if st.Ahead > 0 {
						ui.Textf(c, "%d", st.Ahead).FontSize(9.5).Bold().TextColor(p.GitAdd)
					}
				})
				pushBtn.ContextMenu(func(m *ui.Menu) {
					if m.Item(a.tr("推送预览 (Push...)", "Push Preview...")).Chosen() {
						a.openGitPushDialog("")
					}
					if m.Item(a.tr("快速推送 (Quick Push)", "Quick Push")).Chosen() {
						a.pushCurrentBranchQuick()
					}
				})
				if pushBtn.Clicked() {
					a.openGitPushDialog("")
				}

				if wincIconBtn(c, p, "git-fetch", theme.IconDownload, 21, false, false, a.tr("获取远程更新 (Fetch)", "Git Fetch")) {
					a.runGitOp("Git Fetch", func(ctx context.Context) error { return targetRepo.Fetch(ctx) })
				}
				if wincIconBtn(c, p, "git-all-diff", theme.IconDiff, 21, a.activeDiffKey == "diff:all", false, a.tr("查看所有未提交更改 Diff", "View All Changes Diff")) {
					a.openAllChangesDiffTab(false)
				}
				grpTip := a.tr("按目录分组显示变更文件（点击切换平铺列表）", "Group changed files by directory (click for flat list)")
				if !a.cfg.GitGroupByDir {
					grpTip = a.tr("按目录分组显示变更文件", "Group changed files by directory")
				}
				if wincIconBtn(c, p, "git-group-dir", theme.IconFolder, 21, a.cfg.GitGroupByDir, false, grpTip) {
					a.cfg.GitGroupByDir = !a.cfg.GitGroupByDir
					a.persistSettings()
				}
				if wincIconBtn(c, p, "git-sb-refresh", theme.IconRefresh, 21, false, false, a.tr("刷新 Git 状态", "Refresh Git Status")) {
					a.refreshGit()
				}
			})
		})

		// 2. Optional In-Progress Repo Operation Banner (Rebase / Merge / Cherry-Pick / Revert)
		a.gitOpProgressBanner(c, p)

		if st.OpState.InProgress() {
			a.gitRepoOpBanner(c, p, st)
		}
		if st.OpState.IndexLocked && len(a.activeGitOps()) == 0 {
			a.gitIndexLockBanner(c, p, st)
		}

		// Optional compact file filter input when there are many changed files (like IDEA's Commit filter).
		uiSt := a.gitLogState()
		totalChangedFiles := len(st.Conflicts) + len(st.Staged) + len(st.Unstaged)
		if totalChangedFiles > 6 || strings.TrimSpace(uiSt.sidebarFilter) != "" {
			ui.Box(c.Key("git-sb-filter-wrap")).FillWidth().Shrink(0).Padding(5, 6, 4, 6).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border.Alpha(0.6)).Children(func() {
				ui.SearchField(c.Key("git-sb-filter"), &uiSt.sidebarFilter).FillWidth().Height(22).
					Placeholder(fmt.Sprintf(a.tr("筛选 %d 个变更文件...", "Filter %d changed files..."), totalChangedFiles))
			})
		}
		sbQuery := strings.ToLower(strings.TrimSpace(uiSt.sidebarFilter))
		matchFileFilter := func(rel string) bool {
			if sbQuery == "" {
				return true
			}
			return strings.Contains(strings.ToLower(rel), sbQuery)
		}

		// 3. Scrollable Changes Section (AT THE TOP, spacious like IDEA Commit panel!)
		ui.Scroll(c).Grow(1).MinHeight(0).FillWidth().Children(func() {
			ui.Column(c).Padding(4, 6, 8, 6).Gap(2).FillWidth().Children(func() {
				// 3a. Merge Conflicts
				if len(st.Conflicts) > 0 {
					a.gitConflictsSection(c, p, st)
				}

				// Split unstaged into tracked changes ("更改") and untracked files ("未跟踪的文件")
				var stagedFiltered, trackedUnstaged, untracked []git.FileStatus
				for _, f := range st.Staged {
					if matchFileFilter(f.RelPath) {
						stagedFiltered = append(stagedFiltered, f)
					}
				}
				for _, f := range st.Unstaged {
					if !matchFileFilter(f.RelPath) {
						continue
					}
					if f.Code == "U" || f.Code == "?" {
						untracked = append(untracked, f)
					} else {
						trackedUnstaged = append(trackedUnstaged, f)
					}
				}

				if len(st.Conflicts) == 0 && len(st.Staged) == 0 && len(st.Unstaged) == 0 {
					ui.Column(c).FillWidth().Padding(22, 10, 18, 10).Center().Gap(4).Children(func() {
						theme.DrawIcon(c, theme.IconTest, 18, p.GitAdd.Alpha(0.75))
						ui.Text(c, a.tr("工作区干净", "Working tree clean")).FontSize(12).Bold().TextColor(p.TextMuted)
						ui.Text(c, a.tr("当前分支无未提交更改", "No uncommitted changes on this branch")).FontSize(11).TextColor(p.TextDim)
					})
				} else if sbQuery != "" && len(stagedFiltered) == 0 && len(trackedUnstaged) == 0 && len(untracked) == 0 {
					ui.Column(c).FillWidth().Padding(18, 10, 14, 10).Center().Gap(4).Children(func() {
						ui.Text(c, a.tr("无匹配的变更文件", "No matching changed files")).FontSize(11.5).TextColor(p.TextDim)
					})
				} else {
					// 3b. Staged Changes ("已暂存")
					if len(stagedFiltered) > 0 {
						add, del := sumSectionNumStat(stagedFiltered, a.gitNumStatStaged)
						a.gitSidebarCheckSection(c, p, "_sb_staged", a.tr("已暂存", "Staged"), true, len(stagedFiltered), add, del,
							func() {
								a.runGitStageOp(a.tr("取消全部暂存", "Unstage All"), func(ctx context.Context) error {
									return targetRepo.UnstageAll(ctx)
								})
							},
							func() bool {
								if wincIconBtn(c, p, "git-unstage-all", theme.IconMinus, 18, false, false, a.tr("取消全部暂存", "Unstage All")) {
									a.runGitStageOp(a.tr("取消全部暂存", "Unstage All"), func(ctx context.Context) error {
										return targetRepo.UnstageAll(ctx)
									})
									return true
								}
								return false
							},
							func() {
								a.gitRenderFileList(c, p, "_sb_staged", stagedFiltered, true)
							},
						)
					}

					// 3c. Tracked Unstaged Changes ("更改")
					if len(trackedUnstaged) > 0 {
						add, del := sumSectionNumStat(trackedUnstaged, a.gitNumStatUnstaged)
						paths := make([]string, len(trackedUnstaged))
						for i, f := range trackedUnstaged {
							paths[i] = f.RelPath
						}
						a.gitSidebarCheckSection(c, p, "_sb_unstaged", a.tr("更改", "Changes"), false, len(trackedUnstaged), add, del,
							func() {
								ps := append([]string(nil), paths...)
								a.runGitStageOp(a.tr("暂存全部更改", "Stage Changes"), func(ctx context.Context) error {
									return targetRepo.Stage(ctx, ps...)
								})
							},
							func() bool {
								if wincIconBtn(c, p, "git-stage-tracked", theme.IconPlus, 18, false, false, a.tr("暂存全部更改", "Stage All Changes")) {
									ps := append([]string(nil), paths...)
									a.runGitStageOp(a.tr("暂存全部更改", "Stage Changes"), func(ctx context.Context) error {
										return targetRepo.Stage(ctx, ps...)
									})
									return true
								}
								return false
							},
							func() {
								a.gitRenderFileList(c, p, "_sb_unstaged", trackedUnstaged, false)
							},
						)
					}

					// 3d. Untracked Files ("未跟踪的文件")
					if len(untracked) > 0 {
						add, del := sumSectionNumStat(untracked, a.gitNumStatUnstaged)
						paths := make([]string, len(untracked))
						for i, f := range untracked {
							paths[i] = f.RelPath
						}
						a.gitSidebarCheckSection(c, p, "_sb_untracked", a.tr("未跟踪的文件", "Untracked"), false, len(untracked), add, del,
							func() {
								ps := append([]string(nil), paths...)
								a.runGitStageOp(a.tr("暂存未跟踪文件", "Stage Untracked"), func(ctx context.Context) error {
									return targetRepo.Stage(ctx, ps...)
								})
							},
							func() bool {
								if wincIconBtn(c, p, "git-stage-untracked", theme.IconPlus, 18, false, false, a.tr("暂存全部未跟踪文件", "Stage All Untracked")) {
									ps := append([]string(nil), paths...)
									a.runGitStageOp(a.tr("暂存未跟踪文件", "Stage Untracked"), func(ctx context.Context) error {
										return targetRepo.Stage(ctx, ps...)
									})
									return true
								}
								return false
							},
							func() {
								a.gitRenderFileList(c, p, "_sb_untracked", untracked, false)
							},
						)
					}
				}
			})
		})

		// 4. Pinned Collapsible Worktrees ("工作树") Section
		a.gitSidebarWorktreesSection(c, p)

		// 5. Pinned Collapsible Stashes ("储藏") Section
		a.gitSidebarStashesSection(c, p, st)

		// 6. Bottom-Pinned Commit Composer (matching Winc!)
		a.gitSidebarCommitComposer(c, p, st)
	})
}

func (a *App) gitIndexLockBanner(c *ui.Context, p theme.Palette, st git.StatusSnapshot) {
	tip := st.OpState.IndexLockPath
	if tip == "" {
		tip = ".git/index.lock"
	}
	ui.Row(c.Key("git-index-lock-banner")).FillWidth().Shrink(0).Padding(6, 8).Gap(6).AlignItems(ui.Center).
		Background(p.Warning.Alpha(0.12)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.35)).Tooltip(tip).Children(func() {
		theme.DrawIcon(c, theme.IconAlert, 11.5, p.Warning)
		ui.Text(c, a.tr("检测到锁文件 (.git/index.lock)", "Lock file present (.git/index.lock)")).
			FontSize(11).Bold().TextColor(p.Warning).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		btn := ui.Row(c.Key("git-remove-index-lock")).Height(20).Padding(0, 7).Center().Radius(4).
			Cursor(ui.CursorPointer).Shrink(0).
			Background(p.Warning.Alpha(0.16)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.35)).
			Role(ui.RoleButton).Label(a.tr("移除锁", "Remove Lock")).Tooltip(a.tr("确认无其他 Git 进程在运行后移除 .git/index.lock", "Remove stale .git/index.lock if no other Git process is running"))
		if btn.Hovered() {
			btn.Background(p.Warning.Alpha(0.28))
		}
		btn.Children(func() {
			ui.Text(c, a.tr("移除锁", "Remove Lock")).FontSize(10.5).Bold().TextColor(p.Warning).SingleLine()
		})
		if btn.Clicked() {
			a.unlockGitIndexAndRetry("", nil)
		}
	})
}

func (a *App) gitRepoOpBanner(c *ui.Context, p theme.Palette, st git.StatusSnapshot) {
	targetRepo := a.gitRepo
	op := st.OpState
	var title string
	switch {
	case op.Rebasing:
		if op.TotalSteps > 0 {
			title = fmt.Sprintf(a.tr("正在变基 (Rebase %d/%d)", "Rebasing (%d/%d)"), op.CurrentStep, op.TotalSteps)
		} else {
			title = a.tr("正在变基 (Rebase)", "Rebasing")
		}
	case op.Merging:
		title = a.tr("正在合并 (Merge)", "Merging")
	case op.CherryPicking:
		title = a.tr("正在拣选 (Cherry-Pick)", "Cherry-Picking")
	case op.Reverting:
		title = a.tr("正在还原 (Revert)", "Reverting")
	default:
		return
	}
	if op.Onto != "" {
		title += " · " + op.Onto
	}

	ui.Column(c.Key("git-repo-op-banner")).FillWidth().Padding(6, 8).Gap(5).
		Background(p.Warning.Alpha(0.12)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.35)).Children(func() {
		ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
			theme.DrawIcon(c, theme.IconAlert, 11.5, p.Warning)
			ui.Text(c, title).FontSize(11).Bold().TextColor(p.Warning).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		})
		ui.Row(c).Gap(4).AlignItems(ui.Center).Wrap().Children(func() {
			pill := func(key, label string, danger bool) bool {
				btn := ui.Row(c.Key(key)).Height(20).Padding(0, 7).Center().Radius(4).
					Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).Shrink(0)
				col := p.Warning
				if danger {
					col = p.Error
				}
				btn.Background(col.Alpha(0.16)).BorderWidth(1).BorderColor(col.Alpha(0.35))
				if btn.Hovered() {
					btn.Background(col.Alpha(0.28))
				}
				btn.Children(func() {
					ui.Text(c, label).FontSize(10.5).Bold().TextColor(col).SingleLine()
				})
				return btn.Clicked()
			}

			if op.Rebasing {
				if len(st.Conflicts) > 0 {
					if pill("op-rebase-res", a.tr("解决冲突", "Resolve"), false) {
						a.openConflictsDialog()
					}
				}
				if pill("op-rebase-cont", a.tr("继续", "Continue"), false) {
					a.runGitConflictAwareOp(a.tr("继续变基", "Rebase Continue"), func(ctx context.Context) error {
						return targetRepo.RebaseContinue(ctx)
					})
				}
				if pill("op-rebase-skip", a.tr("跳过", "Skip"), false) {
					a.runGitConflictAwareOp(a.tr("跳过提交", "Rebase Skip"), func(ctx context.Context) error {
						return targetRepo.RebaseSkip(ctx)
					})
				}
				if pill("op-rebase-abort", a.tr("中止", "Abort"), true) {
					a.runGitOp(a.tr("中止变基", "Rebase Abort"), func(ctx context.Context) error {
						return targetRepo.RebaseAbort(ctx)
					})
				}
			} else if op.Merging {
				if len(st.Conflicts) > 0 {
					if pill("op-merge-res", a.tr("解决冲突", "Resolve"), false) {
						a.openConflictsDialog()
					}
				} else {
					if pill("op-merge-cont", a.tr("继续合并", "Continue"), false) {
						a.runGitConflictAwareOp(a.tr("继续合并", "Merge Continue"), func(ctx context.Context) error {
							return targetRepo.MergeContinue(ctx)
						})
					}
				}
				if pill("op-merge-abort", a.tr("中止", "Abort"), true) {
					a.runGitOp(a.tr("中止合并", "Merge Abort"), func(ctx context.Context) error {
						return targetRepo.MergeAbort(ctx)
					})
				}
			} else if op.CherryPicking {
				if len(st.Conflicts) > 0 {
					if pill("op-cp-res", a.tr("解决冲突", "Resolve"), false) {
						a.openConflictsDialog()
					}
				}
				if pill("op-cp-cont", a.tr("继续", "Continue"), false) {
					a.runGitConflictAwareOp(a.tr("继续拣选", "Cherry-Pick Continue"), func(ctx context.Context) error {
						return targetRepo.CherryPickContinue(ctx)
					})
				}
				if pill("op-cp-abort", a.tr("中止", "Abort"), true) {
					a.runGitOp(a.tr("中止拣选", "Cherry-Pick Abort"), func(ctx context.Context) error {
						return targetRepo.CherryPickAbort(ctx)
					})
				}
			} else if op.Reverting {
				if len(st.Conflicts) > 0 {
					if pill("op-rev-res", a.tr("解决冲突", "Resolve"), false) {
						a.openConflictsDialog()
					}
				}
				if pill("op-rev-cont", a.tr("继续", "Continue"), false) {
					a.runGitConflictAwareOp(a.tr("继续还原", "Revert Continue"), func(ctx context.Context) error {
						return targetRepo.RevertContinue(ctx)
					})
				}
				if pill("op-rev-abort", a.tr("中止", "Abort"), true) {
					a.runGitOp(a.tr("中止还原", "Revert Abort"), func(ctx context.Context) error {
						return targetRepo.RevertAbort(ctx)
					})
				}
			}
		})
	})
}

func (a *App) gitConflictsSection(c *ui.Context, p theme.Palette, st git.StatusSnapshot) {
	targetRepo := a.gitRepo
	ui.Row(c).Height(24).Padding(0, 6).Gap(5).AlignItems(ui.Center).
		Radius(theme.RadiusRow).Background(p.Error.Alpha(0.10)).Children(func() {
		theme.DrawIcon(c, theme.IconAlert, 11, p.Error)
		ui.Textf(c, a.tr("合并冲突 (%d)", "Conflicts (%d)"), len(st.Conflicts)).FontSize(11).Bold().TextColor(p.Error).Grow(1)
		resBtn := ui.Row(c.Key("git-resolve-all")).Height(18).Padding(0, 6).Center().
			Radius(4).Background(p.Error.Alpha(0.18)).Cursor(ui.CursorPointer).
			Transition(theme.HoverTransition())
		if resBtn.Hovered() {
			resBtn.Background(p.Error.Alpha(0.28))
		}
		resBtn.Children(func() {
			ui.Text(c, a.tr("解决冲突", "Resolve")).FontSize(10).Bold().TextColor(p.Error)
		})
		if resBtn.Clicked() {
			a.openConflictsDialog()
		}
	})
	renderConflictRow := func(cf git.FileStatus, leftPad float32, hideDir bool) {
		row := ui.Row(c.Key("cf:"+cf.RelPath)).Height(26).Padding(0, 8, 0, leftPad).Gap(6).
			AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
			Tooltip(cf.RelPath).Transition(theme.HoverTransition())
		if row.Hovered() {
			row.Background(p.Hover)
		}
		row.Children(func() {
			theme.DrawFileIcon(c, filepath.Base(cf.RelPath), p)
			ui.Text(c, filepath.Base(cf.RelPath)).FontSize(11.5).Bold().TextColor(p.Error).SingleLine().Ellipsis("…")
			if !hideDir {
				if dir := formatCompactParentDir(filepath.Dir(cf.RelPath)); dir != "" {
					ui.Text(c, dir).FontSize(10.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				} else {
					ui.Box(c).Grow(1)
				}
			} else {
				ui.Box(c).Grow(1)
			}
			ui.Text(c, "U").FontSize(10).Bold().TextColor(p.Error)
		})
		row.ContextMenu(func(m *ui.Menu) {
			if m.Item(a.tr("打开三栏合并...", "Open 3-Way Merge...")).Chosen() {
				a.openIdeaMergeModal(cf.RelPath)
			}
			m.Separator()
			if m.Item(a.tr("采用本地版本 (Accept Yours)", "Accept Yours")).Chosen() {
				rel := cf.RelPath
				a.runGitOp(a.tr("保留本地 ", "Accept Yours ")+filepath.Base(rel), func(ctx context.Context) error {
					return targetRepo.ResolveSideQuickly(ctx, rel, "ours")
				})
			}
			if m.Item(a.tr("采用远程版本 (Accept Theirs)", "Accept Theirs")).Chosen() {
				rel := cf.RelPath
				a.runGitOp(a.tr("保留远程 ", "Accept Theirs ")+filepath.Base(rel), func(ctx context.Context) error {
					return targetRepo.ResolveSideQuickly(ctx, rel, "theirs")
				})
			}
			m.Separator()
			if m.Item(a.tr("打开源文件", "Open Source File")).Chosen() {
				a.openFileTab(filepath.Join(a.gitRepo.Root(), filepath.FromSlash(cf.RelPath)))
			}
			if m.Item(a.tr("复制相对路径", "Copy Relative Path")).Chosen() {
				c.WriteClipboard(cf.RelPath)
				a.statusMsg = a.tr("已复制 ", "Copied ") + cf.RelPath
			}
		})
		if row.Clicked() {
			a.openIdeaMergeModal(cf.RelPath)
		}
	}
	if !a.cfg.GitGroupByDir {
		for _, f := range st.Conflicts {
			renderConflictRow(f, 8, false)
		}
		return
	}
	tree := buildCompactDirTree(st.Conflicts, func(f git.FileStatus) string { return f.RelPath }, false)
	var walkConflicts func(n *dirTreeNode[git.FileStatus], depth int)
	walkConflicts = func(n *dirTreeNode[git.FileStatus], depth int) {
		for _, d := range n.Dirs {
			dirKey := "_sb_conflicts:dir:" + d.FullPath
			open := !a.btCollapsed[dirKey]
			dRow := ui.Row(c.Key("gsdir:"+dirKey)).Height(24).Padding(0, 6, 0, float32(8+depth*12)).Gap(5).
				AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
				Tooltip(d.FullPath).Transition(theme.HoverTransition())
			if dRow.Hovered() {
				dRow.Background(p.Hover)
			}
			dRow.Children(func() {
				chev := theme.IconChevR
				fIcon := theme.IconFolder
				if open {
					chev = theme.IconChevD
					fIcon = theme.IconFolderOpen
				}
				theme.DrawIcon(c, chev, 8.5, p.TextDim)
				theme.DrawIcon(c, fIcon, 12, p.Error.Alpha(0.8))
				ui.Text(c, d.Name).FontSize(11).Bold().TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				ui.Textf(c, "%d", d.Total).FontSize(10).TextColor(p.Error.Alpha(0.85)).SingleLine()
			})
			if dRow.Clicked() {
				a.btCollapsed[dirKey] = open
			}
			if open {
				walkConflicts(d, depth+1)
			}
		}
		for _, f := range n.Items {
			renderConflictRow(f, float32(8+depth*12), true)
		}
	}
	walkConflicts(tree, 0)
}

func (a *App) gitSidebarCheckSection(
	c *ui.Context, p theme.Palette,
	key, title string, checked bool, count, totalAdd, totalDel int,
	onToggleAll func(), trailing func() bool, body func(),
) {
	open := !a.btCollapsed[key]
	var actionClicked bool
	head := ui.Row(c.Key("gssec:"+key)).Height(25).Padding(0, 6, 0, 4).Gap(5).
		AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
		Transition(theme.HoverTransition())
	hovered := head.Hovered()
	if hovered {
		head.Background(p.Hover)
	}
	head.Children(func() {
		chev := theme.IconChevR
		if open {
			chev = theme.IconChevD
		}
		theme.DrawIcon(c, chev, 9, p.TextDim)

		chkTip := a.tr("暂存此分组全部文件", "Stage all files in section")
		if checked {
			chkTip = a.tr("取消暂存此分组全部文件", "Unstage all files in section")
		}
		if wincMicroCheckbox(c, p, "gschk:"+key, checked, chkTip) {
			actionClicked = true
			if onToggleAll != nil {
				onToggleAll()
			}
		}

		ui.Text(c, title).FontSize(11.5).Bold().TextColor(p.TextMuted).SingleLine().Ellipsis("…")
		ui.Box(c).Grow(1)

		if hovered && trailing != nil {
			wrap := ui.Row(c.Key("gsact:" + key)).Gap(2).AlignItems(ui.Center).Shrink(0)
			wrap.Children(func() {
				if trailing() {
					actionClicked = true
				}
			})
			if wrap.Clicked() {
				actionClicked = true
			}
		} else {
			if totalAdd > 0 {
				ui.Textf(c, "+%d", totalAdd).FontSize(10.5).TextColor(p.GitAdd).SingleLine()
			}
			if totalDel > 0 {
				ui.Textf(c, "-%d", totalDel).FontSize(10.5).TextColor(p.GitDel).SingleLine()
			}
		}
		ui.Textf(c, "%d", count).FontSize(10.5).TextColor(p.TextDim).Padding(0, 0, 0, 2).SingleLine()
	})
	if head.Clicked() && !actionClicked {
		a.btCollapsed[key] = open
	}
	if open {
		ui.Column(c.Key("gsbody:" + key)).FillWidth().Gap(1).Transition(theme.TreeRevealTransition()).Children(body)
	}
}

// gitRenderFileList renders a section's changed files either as a flat list or
// as an IDEA-style compacted directory tree with per-directory staging/unstaging.
func (a *App) gitRenderFileList(c *ui.Context, p theme.Palette, sectionKey string, files []git.FileStatus, staged bool) {
	targetRepo := a.gitRepo
	if !a.cfg.GitGroupByDir {
		for _, f := range files {
			a.gitFileRow(c, p, f, staged)
		}
		return
	}
	tree := buildCompactDirTree(files, func(f git.FileStatus) string { return f.RelPath }, false)
	allDirPaths := collectDirTreePaths(tree, nil)
	statMap := a.gitNumStatUnstaged
	if staged {
		statMap = a.gitNumStatStaged
	}

	var walk func(n *dirTreeNode[git.FileStatus], depth int)
	walk = func(n *dirTreeNode[git.FileStatus], depth int) {
		for _, d := range n.Dirs {
			dirNode := d
			dirKey := sectionKey + ":dir:" + dirNode.FullPath
			open := !a.btCollapsed[dirKey]
			dirFiles := collectDirTreeItems(dirNode, nil)
			dirPaths := make([]string, len(dirFiles))
			for i, df := range dirFiles {
				dirPaths[i] = df.RelPath
			}
			dAdd, dDel := sumSectionNumStat(dirFiles, statMap)

			var acted bool
			leftPad := float32(10 + depth*12)
			dRow := ui.Row(c.Key("gsdir:"+dirKey)).Height(24).Padding(0, 6, 0, leftPad).Gap(5).
				AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
				Tooltip(dirNode.FullPath).Transition(theme.HoverTransition())
			hovered := dRow.Hovered()
			if hovered {
				dRow.Background(p.Hover)
			}

			toggleDirStage := func() {
				ps := append([]string(nil), dirPaths...)
				dirLbl := dirNode.Name
				if staged {
					a.runGitStageOp(a.tr("取消暂存 ", "Unstage ")+dirLbl, func(ctx context.Context) error {
						return targetRepo.Unstage(ctx, ps...)
					})
				} else {
					a.runGitStageOp(a.tr("暂存 ", "Stage ")+dirLbl, func(ctx context.Context) error {
						return targetRepo.Stage(ctx, ps...)
					})
				}
			}
			confirmDiscardDir := func() {
				ps := append([]string(nil), dirPaths...)
				dirLbl := dirNode.FullPath
				a.openGitConfirmModal(
					a.tr("放弃目录更改", "Discard Directory Changes"),
					fmt.Sprintf(a.tr("确定要放弃目录 '%s' 下的 %d 个文件更改吗？此操作无法撤销。", "Discard changes across %d file(s) in '%s'? This cannot be undone."), len(ps), dirLbl),
					a.tr("放弃更改", "Discard"),
					true,
					func() {
						repoRoot := targetRepo.Root()
						a.runGitDiscardOp(
							a.tr("放弃目录 ", "Discard ")+dirNode.Name,
							func() { a.optimisticallyRemoveUnstagedPaths(repoRoot, ps...) },
							ps,
							func(ctx context.Context) error {
								return targetRepo.DiscardFilesExact(ctx, ps...)
							},
						)
					},
				)
			}

			dRow.Children(func() {
				chev := theme.IconChevR
				fIcon := theme.IconFolder
				if open {
					chev = theme.IconChevD
					fIcon = theme.IconFolderOpen
				}
				theme.DrawIcon(c, chev, 8.5, p.TextDim)

				chkTip := a.tr("暂存此目录全部文件", "Stage all files in directory")
				if staged {
					chkTip = a.tr("取消暂存此目录全部文件", "Unstage all files in directory")
				}
				if wincMicroCheckbox(c, p, "dchk:"+dirKey, staged, chkTip) {
					acted = true
					toggleDirStage()
				}

				theme.DrawIcon(c, fIcon, 12, p.TextMuted)
				ui.Text(c, dirNode.Name).FontSize(11).Bold().TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")

				ui.Row(c).Gap(3).AlignItems(ui.Center).Shrink(0).Children(func() {
					if hovered {
						if !staged {
							if wincIconBtn(c, p, "ddisc:"+dirKey, theme.IconUndo, 18, false, false, a.tr("放弃此目录更改...", "Discard Directory Changes...")) {
								acted = true
								confirmDiscardDir()
							}
							if wincIconBtn(c, p, "dstg:"+dirKey, theme.IconPlus, 18, false, false, a.tr("暂存此目录全部文件", "Stage Directory")) {
								acted = true
								toggleDirStage()
							}
						} else {
							if wincIconBtn(c, p, "dunstg:"+dirKey, theme.IconMinus, 18, false, false, a.tr("取消暂存此目录全部文件", "Unstage Directory")) {
								acted = true
								toggleDirStage()
							}
						}
					} else {
						if dAdd > 0 {
							ui.Textf(c, "+%d", dAdd).FontSize(10).TextColor(p.GitAdd).SingleLine()
						}
						if dDel > 0 {
							ui.Textf(c, "-%d", dDel).FontSize(10).TextColor(p.GitDel).SingleLine()
						}
					}
					ui.Textf(c, "%d", dirNode.Total).FontSize(10).TextColor(p.TextDim).Padding(0, 0, 0, 1).SingleLine()
				})
			})
			dRow.ContextMenu(func(m *ui.Menu) {
				if staged {
					if m.Item(fmt.Sprintf(a.tr("取消暂存此目录 (%d 个文件)", "Unstage Directory (%d files)"), len(dirPaths))).Chosen() {
						toggleDirStage()
					}
				} else {
					if m.Item(fmt.Sprintf(a.tr("暂存此目录 (%d 个文件)", "Stage Directory (%d files)"), len(dirPaths))).Chosen() {
						toggleDirStage()
					}
					if m.Item(a.tr("放弃此目录更改...", "Discard Directory Changes...")).Danger().Chosen() {
						confirmDiscardDir()
					}
				}
				m.Separator()
				if m.Item(a.tr("折叠全部目录", "Collapse All Directories")).Chosen() {
					for _, dp := range allDirPaths {
						a.btCollapsed[sectionKey+":dir:"+dp] = true
					}
				}
				if m.Item(a.tr("展开全部目录", "Expand All Directories")).Chosen() {
					for _, dp := range allDirPaths {
						delete(a.btCollapsed, sectionKey+":dir:"+dp)
					}
				}
				m.Separator()
				if m.Item(a.tr("复制目录路径", "Copy Directory Path")).Chosen() {
					c.WriteClipboard(dirNode.FullPath)
					a.notifyToast(a.tr("已复制路径", "Path Copied"), dirNode.FullPath, "info")
				}
			})
			if dRow.Clicked() && !acted {
				a.btCollapsed[dirKey] = open
			}
			if open {
				walk(dirNode, depth+1)
			}
		}

		for _, f := range n.Items {
			a.gitFileRowWithIndent(c, p, f, staged, float32(14+depth*12), true)
		}
	}
	walk(tree, 0)
}

func (a *App) gitFileRow(c *ui.Context, p theme.Palette, f git.FileStatus, staged bool) {
	a.gitFileRowWithIndent(c, p, f, staged, 14, false)
}

func (a *App) gitFileRowWithIndent(c *ui.Context, p theme.Palette, f git.FileStatus, staged bool, leftPad float32, hideDir bool) {
	targetRepo := a.gitRepo
	prefix := "u:"
	diffKey := "diff:" + f.RelPath
	if staged {
		prefix = "s:"
		diffKey = "diff-staged:" + f.RelPath
	}
	selected := a.activeDiffKey == diffKey ||
		(a.activeDiffKey == previewDiffTabKey && a.isPreviewWorkingDiffShowing(f.RelPath, staged)) ||
		(a.activeDiffKey == "" && a.page == 1 && a.gitDiffRelPath == f.RelPath && a.gitDiffStaged == staged)

	row := ui.Row(c.Key(prefix+f.RelPath)).Height(24).Padding(0, 6, 0, leftPad).Gap(5).
		AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
		Tooltip(f.RelPath).Transition(theme.HoverTransition())
	hovered := row.Hovered()
	if selected {
		row.Background(p.Accent.Alpha(0.16))
	} else if hovered {
		row.Background(p.Hover)
	}

	var stat git.LineStat
	var hasStat bool
	if staged {
		stat, hasStat = a.gitNumStatStaged[f.RelPath]
	} else {
		stat, hasStat = a.gitNumStatUnstaged[f.RelPath]
	}

	var acted bool
	row.Children(func() {
		base := filepath.Base(f.RelPath)
		dir := ""
		if !hideDir {
			dir = formatCompactParentDir(filepath.Dir(f.RelPath))
		}

		// Winc Checkbox: checked when staged (click unstages), unchecked when unstaged (click stages)
		chkTip := a.tr("暂存文件", "Stage file")
		if staged {
			chkTip = a.tr("取消暂存", "Unstage file")
		}
		if wincMicroCheckbox(c, p, "chk:"+prefix+f.RelPath, staged, chkTip) {
			acted = true
			rel := f.RelPath
			if staged {
				a.runGitStageOp(a.tr("取消暂存 ", "Unstage ")+base, func(ctx context.Context) error {
					return targetRepo.Unstage(ctx, rel)
				})
			} else {
				a.runGitStageOp(a.tr("暂存 ", "Stage ")+base, func(ctx context.Context) error {
					return targetRepo.Stage(ctx, rel)
				})
			}
		}

		theme.DrawFileIcon(c, base, p)

		codeCol := p.GitMod
		switch f.Code {
		case "A", "?", "U":
			codeCol = p.GitAdd
		case "D":
			codeCol = p.GitDel
		case "R":
			codeCol = p.AIViolet
		}

		// Two-tone filename + muted relative parent directory
		ui.Row(c).Grow(1).MinWidth(0).Gap(5).AlignItems(ui.Center).Clip().Children(func() {
			nameCol := p.Text
			if f.Code == "D" {
				nameCol = p.TextMuted
			}
			ui.Text(c, base).FontSize(11.5).TextColor(nameCol).Shrink(1).MinWidth(28).SingleLine().Ellipsis("…")
			if dir != "" {
				ui.Text(c, dir).FontSize(10.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			}
		})

		confirmDiscardFile := func(relPath, fileName string, isUntracked bool) {
			desc := fmt.Sprintf(a.tr("确定要放弃 '%s' 的未暂存修改吗？此操作无法撤销。", "Discard all unstaged changes in '%s'? This cannot be undone."), relPath)
			if isUntracked {
				desc = fmt.Sprintf(a.tr("确定要删除未跟踪文件 '%s' 吗？此操作无法撤销。", "Delete untracked file '%s'? This cannot be undone."), relPath)
			}
			a.openGitConfirmModal(
				a.tr("放弃文件更改", "Discard File Changes"),
				desc,
				a.tr("放弃更改", "Discard"),
				true,
				func() {
					a.runDiffGitOp(nil, relPath, a.tr("放弃更改 ", "Discard ")+fileName, func(ctx context.Context) error {
						return targetRepo.DiscardFileExact(ctx, relPath)
					})
				},
			)
		}

		// Right slot: hover quick actions OR live +N/-M line counts, plus crisp status badge
		ui.Row(c).Gap(3).AlignItems(ui.Center).Shrink(0).Children(func() {
			if hovered {
				if !staged {
					if wincIconBtn(c, p, "disc:"+f.RelPath, theme.IconUndo, 18, false, false, a.tr("放弃更改 (Discard...)", "Discard Changes...")) {
						acted = true
						confirmDiscardFile(f.RelPath, base, f.Code == "U" || f.Code == "?")
					}
					if wincIconBtn(c, p, "stg:"+f.RelPath, theme.IconPlus, 18, false, false, a.tr("暂存文件", "Stage File")) {
						acted = true
						rel := f.RelPath
						a.runGitStageOp(a.tr("暂存 ", "Stage ")+base, func(ctx context.Context) error {
							return targetRepo.Stage(ctx, rel)
						})
					}
				} else {
					if wincIconBtn(c, p, "unstg:"+f.RelPath, theme.IconMinus, 18, false, false, a.tr("取消暂存", "Unstage File")) {
						acted = true
						rel := f.RelPath
						a.runGitStageOp(a.tr("取消暂存 ", "Unstage ")+base, func(ctx context.Context) error {
							return targetRepo.Unstage(ctx, rel)
						})
					}
				}
			} else if hasStat {
				if stat.Binary {
					ui.Text(c, "Bin").FontSize(9.5).TextColor(p.TextDim).SingleLine()
				} else {
					if stat.Added > 0 {
						ui.Textf(c, "+%d", stat.Added).FontSize(10.5).TextColor(p.GitAdd).SingleLine()
					}
					if stat.Deleted > 0 {
						ui.Textf(c, "-%d", stat.Deleted).FontSize(10.5).TextColor(p.GitDel).SingleLine()
					}
				}
			}

			ui.Row(c).Width(13).Center().Children(func() {
				ui.Text(c, f.Code).FontSize(10).Bold().TextColor(codeCol)
			})
		})
	})

	row.ContextMenu(func(m *ui.Menu) {
		rel := f.RelPath
		abs := filepath.Join(a.gitRepo.Root(), filepath.FromSlash(rel))
		if m.Item(a.tr("查看差异", "View Diff")).Chosen() {
			a.openDiffTab(rel, staged)
		}
		if m.Item(a.tr("打开源文件", "Open Source File")).Chosen() {
			a.openFileTab(abs)
		}
		m.Separator()
		if staged {
			if m.Item(a.tr("取消暂存 (Unstage)", "Unstage")).Chosen() {
				a.runGitStageOp(a.tr("取消暂存 ", "Unstage ")+filepath.Base(rel), func(ctx context.Context) error {
					return targetRepo.Unstage(ctx, rel)
				})
			}
		} else {
			if m.Item(a.tr("暂存文件 (Stage)", "Stage")).Chosen() {
				a.runGitStageOp(a.tr("暂存 ", "Stage ")+filepath.Base(rel), func(ctx context.Context) error {
					return targetRepo.Stage(ctx, rel)
				})
			}
			if m.Item(a.tr("放弃更改 (Discard)", "Discard Changes")).Danger().Chosen() {
				a.runDiffGitOp(nil, rel, a.tr("放弃更改 ", "Discard ")+filepath.Base(rel), func(ctx context.Context) error {
					return targetRepo.DiscardFileExact(ctx, rel)
				})
			}
		}
		m.Separator()
		if m.Item(a.tr("添加到 .gitignore", "Add to .gitignore")).Chosen() {
			a.runGitOp(a.tr("添加到 .gitignore", "Add to .gitignore"), func(ctx context.Context) error {
				return targetRepo.AddToGitIgnore(rel)
			})
		}
		if m.Item(a.tr("查看文件提交历史", "View File History")).Chosen() {
			a.openRepoHistory(rel)
		}
		if m.Item(a.tr("在文件树中定位", "Reveal in File Tree")).Chosen() {
			a.focusSidebar(sidebarFiles)
			absPath := filepath.Clean(filepath.Join(a.activeGitRootDir(), filepath.FromSlash(rel)))
			a.revealFileInTree(a.eng.VirtualRelPath(absPath))
		}
		if m.Item(a.tr("复制相对路径", "Copy Relative Path")).Chosen() {
			c.WriteClipboard(rel)
			a.notifyToast(a.tr("已复制路径", "Path Copied"), rel, "info")
		}
	})

	if row.DoubleClicked() && !acted {
		a.openDiffTabPinned(f.RelPath, staged)
	} else if row.Clicked() && !acted {
		a.openDiffTab(f.RelPath, staged)
	}
}

func (a *App) gitSidebarWorktreesSection(c *ui.Context, p theme.Palette) {
	targetRepo := a.gitRepo
	ui.Column(c.Key("git-sb-wt-sec")).FillWidth().Shrink(0).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		var addClicked bool
		head := ui.Row(c.Key("git-sb-wt-hdr")).Height(24).Padding(0, 8, 0, 8).Gap(5).
			AlignItems(ui.Center).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
		hovered := head.Hovered()
		if hovered {
			head.Background(p.Hover)
		}
		head.Children(func() {
			chev := theme.IconChevR
			if a.gitWorktreesExpanded {
				chev = theme.IconChevD
			}
			theme.DrawIcon(c, chev, 9, p.TextDim)
			ui.Text(c, a.tr("工作树", "Worktrees")).FontSize(11.5).Bold().TextColor(p.TextMuted)
			ui.Box(c).Grow(1)
			if hovered {
				if wincIconBtn(c, p, "git-sb-wt-add", theme.IconPlus, 18, false, false, a.tr("新建工作树", "New Worktree")) {
					addClicked = true
					a.openNewBranchForm(true)
				}
			}
			ui.Textf(c, "%d", len(a.gitWorktrees)).FontSize(10.5).TextColor(p.TextDim)
		})
		if head.Clicked() && !addClicked {
			a.gitWorktreesExpanded = !a.gitWorktreesExpanded
		}

		if a.gitWorktreesExpanded {
			curRoot := ""
			if a.gitRepo != nil {
				curRoot = a.gitRepo.Root()
			}
			engRoot := a.activeGitRootDir()
			body := func() {
				if len(a.gitWorktrees) == 0 {
					ui.Row(c).Height(24).Padding(0, 14).AlignItems(ui.Center).Children(func() {
						ui.Text(c, a.tr("无工作树", "No worktrees")).FontSize(11).TextColor(p.TextDim)
					})
					return
				}
				for _, wt := range a.gitWorktrees {
					w := wt
					isCurrent := (curRoot != "" && git.SamePath(w.Path, curRoot)) || (engRoot != "" && git.SamePath(w.Path, engRoot))

					r := ui.Row(c.Key("sbwt:"+w.Path)).Height(25).Padding(0, 8, 0, 10).Gap(5).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
						Transition(theme.HoverTransition()).Tooltip(a.worktreeTooltip(w))
					rHover := r.Hovered()
					if rHover {
						r.Background(p.Hover)
					}

					var acted bool
					r.Children(func() {
						if w.Prunable {
							theme.DrawIcon(c, theme.IconAlert, 11.5, p.Warning)
						} else if isCurrent {
							theme.DrawIcon(c, theme.IconGit, 11.5, p.Accent)
						} else {
							theme.DrawIcon(c, theme.IconFolder, 11.5, p.TextDim)
						}

						displayName := w.Name
						if w.Main {
							displayName = a.tr("主工作树", "Main Worktree")
						}
						nameTxt := ui.Text(c, displayName).FontSize(11.5).SingleLine().Ellipsis("…")
						if isCurrent {
							nameTxt.Bold().TextColor(p.Text)
						} else if w.Prunable {
							nameTxt.TextColor(p.TextDim)
						} else {
							nameTxt.TextColor(p.TextMuted)
						}

						if isCurrent {
							ui.Row(c).Height(15).Padding(0, 5).Center().Radius(3.5).
								Background(p.Accent.Alpha(0.14)).Shrink(0).Children(func() {
								ui.Text(c, a.tr("当前", "Current")).FontSize(9.5).Bold().TextColor(p.Accent).SingleLine()
							})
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

						if isCurrent {
							ui.Box(c).Grow(1)
						} else {
							sub := w.Branch
							if sub == "" && w.Detached {
								sub = w.HeadSHA
							}
							if sub != "" {
								ui.Row(c).Grow(1).MinWidth(0).Gap(3).AlignItems(ui.Center).Clip().Children(func() {
									theme.DrawIcon(c, theme.IconGit, 9.5, p.TextDim)
									ui.Text(c, sub).FontSize(10.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								})
							} else {
								ui.Box(c).Grow(1)
							}
						}

						ui.Row(c).Gap(4).AlignItems(ui.Center).Shrink(0).Children(func() {
							if rHover {
								if w.Prunable {
									if wincIconBtn(c, p, "sbwt-prune:"+w.Path, theme.IconClear, 18, false, false, a.tr("清理无效工作树 (Prune)", "Prune Worktrees")) {
										acted = true
										a.runGitOp(a.tr("清理无效工作树", "Prune Worktrees"), func(ctx context.Context) error {
											return targetRepo.PruneWorktrees(ctx)
										})
									}
								} else if !isCurrent {
									if wincIconBtn(c, p, "sbwt-switch:"+w.Path, theme.IconFolder, 18, false, false, a.tr("在当前窗口切换", "Switch in Current Window")) {
										acted = true
										a.switchWorkspace(w.Path)
									}
								}
							} else if !w.Prunable {
								if w.DirtyCount > 0 {
									ui.Textf(c, "•%d", w.DirtyCount).FontSize(10).TextColor(p.Warning).FontFeatures("tnum").SingleLine()
								}
								if w.Ahead > 0 {
									ui.Textf(c, "↑%d", w.Ahead).FontSize(10).Bold().TextColor(p.GitAdd).FontFeatures("tnum").SingleLine()
								}
								if w.Behind > 0 {
									ui.Textf(c, "↓%d", w.Behind).FontSize(10).Bold().TextColor(p.Accent).FontFeatures("tnum").SingleLine()
								}
							}
						})
					})

					r.ContextMenu(func(m *ui.Menu) {
						a.worktreeContextMenu(c, m, w, isCurrent, false)
					})

					if r.Clicked() && !acted {
						if w.Prunable {
							a.runGitOp(a.tr("清理无效工作树", "Prune Worktrees"), func(ctx context.Context) error {
								return targetRepo.PruneWorktrees(ctx)
							})
						} else if !isCurrent {
							a.openWorkspaceInNewWindow(w.Path)
						}
					}
				}
			}

			if len(a.gitWorktrees) > 4 {
				ui.Scroll(c.Key("git-sb-wt-scroll")).MaxHeight(112).FillWidth().Children(func() {
					ui.Column(c).Padding(0, 4, 4, 4).Gap(1).FillWidth().Children(body)
				})
			} else {
				ui.Column(c.Key("git-sb-wt-body")).Padding(0, 4, 4, 4).Gap(1).FillWidth().
					Transition(theme.TreeRevealTransition()).Children(body)
			}
		}
	})
}

func (a *App) gitSidebarStashesSection(c *ui.Context, p theme.Palette, st git.StatusSnapshot) {
	targetRepo := a.gitRepo
	ui.Column(c.Key("git-sb-stash-sec")).FillWidth().Shrink(0).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		var addClicked bool
		head := ui.Row(c.Key("git-sb-stash-hdr")).Height(24).Padding(0, 8, 0, 8).Gap(5).
			AlignItems(ui.Center).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
		hovered := head.Hovered()
		if hovered {
			head.Background(p.Hover)
		}
		head.Children(func() {
			chev := theme.IconChevR
			if a.gitStashesExpanded {
				chev = theme.IconChevD
			}
			theme.DrawIcon(c, chev, 9, p.TextDim)
			ui.Text(c, a.tr("储藏", "Stashes")).FontSize(11.5).Bold().TextColor(p.TextMuted)
			ui.Box(c).Grow(1)
			if hovered {
				if wincIconBtn(c, p, "git-sb-stash-add", theme.IconPlus, 18, false, false, a.tr("命名储藏当前更改 (Stash...)", "Stash Changes...")) {
					addClicked = true
					a.openGitStashDialog()
				}
			}
			ui.Textf(c, "%d", len(st.Stashes)).FontSize(10.5).TextColor(p.TextDim)
		})
		if head.Clicked() && !addClicked {
			a.gitStashesExpanded = !a.gitStashesExpanded
		}

		if a.gitStashesExpanded {
			body := func() {
				if len(st.Stashes) == 0 {
					ui.Row(c).Height(24).Padding(0, 14).AlignItems(ui.Center).Children(func() {
						ui.Text(c, a.tr("暂无储藏记录", "No stashes")).FontSize(11).TextColor(p.TextDim)
					})
					return
				}
				for _, s := range st.Stashes {
					stItem := s
					sRow := ui.Row(c.Key("stash:"+stItem.ID)).Height(25).Padding(0, 8, 0, 10).Gap(5).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
						Transition(theme.HoverTransition())
					rHover := sRow.Hovered()
					if a.activeDiffKey == "diff:stash:"+stItem.ID {
						sRow.Background(p.CurrentFile)
					} else if rHover {
						sRow.Background(p.Hover)
					}
					var acted bool
					sRow.Children(func() {
						theme.DrawIcon(c, theme.IconStash, 11, p.TextDim)
						ui.Text(c, stItem.Message).FontSize(11).TextColor(p.TextMuted).
							Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if rHover {
							if wincIconBtn(c, p, "apply:"+stItem.ID, theme.IconCheck, 18, false, false, a.tr("应用并保留 (Apply)", "Apply Stash")) {
								acted = true
								id := stItem.ID
								a.runGitConflictAwareOp(a.tr("应用储藏 ", "Apply ")+id, func(ctx context.Context) error {
									return targetRepo.StashApply(ctx, id)
								})
							}
							if wincIconBtn(c, p, "pop:"+stItem.ID, theme.IconUndo, 18, false, false, a.tr("弹出并删除 (Pop)", "Pop Stash")) {
								acted = true
								id := stItem.ID
								a.runGitConflictAwareOp(a.tr("弹出储藏 ", "Pop ")+id, func(ctx context.Context) error {
									return targetRepo.StashPop(ctx, id)
								})
							}
						} else {
							ui.Text(c, stItem.ID).FontSize(10).TextColor(p.TextDim).SingleLine()
						}
					})
					sRow.ContextMenu(func(m *ui.Menu) {
						id := stItem.ID
						if m.Item(a.tr("预览储藏差异 (Diff)", "Preview Stash Diff")).Chosen() {
							a.openStashDiffTab(id)
						}
						m.Separator()
						if m.Item(a.tr("应用 (Apply)", "Apply")).Chosen() {
							a.runGitConflictAwareOp(a.tr("应用储藏 ", "Apply ")+id, func(ctx context.Context) error {
								return targetRepo.StashApply(ctx, id)
							})
						}
						if m.Item(a.tr("弹出 (Pop)", "Pop")).Chosen() {
							a.runGitConflictAwareOp(a.tr("弹出储藏 ", "Pop ")+id, func(ctx context.Context) error {
								return targetRepo.StashPop(ctx, id)
							})
						}
						if m.Item(a.tr("从此储藏新建分支...", "Create Branch from Stash...")).Chosen() {
							a.openGitStashCreateBranchModal(id)
						}
						m.Separator()
						if m.Item(a.tr("删除 (Drop)", "Drop")).Danger().Chosen() {
							a.runGitOp(a.tr("删除储藏 ", "Drop ")+id, func(ctx context.Context) error {
								return targetRepo.StashDrop(ctx, id)
							})
						}
					})
					if sRow.Clicked() && !acted {
						a.openStashDiffTab(stItem.ID)
					}
				}
			}

			if len(st.Stashes) > 4 {
				ui.Scroll(c.Key("git-sb-stash-scroll")).MaxHeight(108).FillWidth().Children(func() {
					ui.Column(c).Padding(0, 4, 4, 4).Gap(1).FillWidth().Children(body)
				})
			} else {
				ui.Column(c.Key("git-sb-stash-body")).Padding(0, 4, 4, 4).Gap(1).FillWidth().
					Transition(theme.TreeRevealTransition()).Children(body)
			}
		}
	})
}

// prefillAmendCommitMessage populates the commit message input with HEAD's
// commit message when Amend is enabled and the input box is currently empty.
func (a *App) prefillAmendCommitMessage() {
	if !a.gitAmend || a.gitRepo == nil || strings.TrimSpace(a.gitCommitMsg) != "" || a.winClosed.Load() {
		return
	}
	repo := a.gitRepo
	if a.isHeadless() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if msg, err := repo.HeadCommitMessage(ctx); err == nil && strings.TrimSpace(msg) != "" && strings.TrimSpace(a.gitCommitMsg) == "" {
			a.gitCommitMsg = msg
		}
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		msg, err := repo.HeadCommitMessage(ctx)
		if err != nil || strings.TrimSpace(msg) == "" {
			return
		}
		a.postUI(func() {
			if a.gitRepo == repo && a.gitAmend && strings.TrimSpace(a.gitCommitMsg) == "" {
				a.gitCommitMsg = msg
			}
		})
	}()
}

func (a *App) gitSidebarCommitComposer(c *ui.Context, p theme.Palette, st git.StatusSnapshot) {
	targetRepo := a.gitRepo
	doCommit := func(andPush bool, stageAllFirst bool) {
		msg := strings.TrimSpace(a.gitCommitMsg)
		if msg == "" {
			a.statusMsg = a.tr("请先输入提交信息", "Please enter a commit message")
			a.notifyToast(a.tr("提交信息为空", "Empty Commit Message"), a.statusMsg, "warning")
			return
		}
		if !stageAllFirst && len(st.Staged) == 0 && !a.gitAmend {
			a.statusMsg = a.tr("请先勾选需要提交的文件", "Please stage at least one file")
			a.notifyToast(a.tr("无已暂存文件", "No Staged Files"), a.statusMsg, "warning")
			return
		}
		amend := a.gitAmend
		label := "Git Commit"
		if andPush {
			label = a.tr("提交并推送", "Commit & Push")
		}
		repo := a.gitRepo
		headless := a.isHeadless()
		dir := a.activeGitRoot
		detail := label
		if stageAllFirst {
			detail += a.tr(" · 暂存全部文件", " · Stage all files")
		}
		if amend {
			detail += a.tr(" · 修改上次提交", " · Amend last commit")
		}
		a.confirmGitTarget(label, detail+"\n"+msg, func() {
			a.runGitOp(label, func(ctx context.Context) error {
				if stageAllFirst {
					if err := repo.StageAll(ctx); err != nil {
						return err
					}
				}
				var err error
				if andPush {
					err = repo.CommitAndPush(ctx, msg, amend)
				} else {
					err = repo.Commit(ctx, msg, amend)
				}
				if err == nil {
					clearDraft := func() {
						if a.activeGitRoot != dir {
							if state := a.gitStatesByRoot[dir]; strings.TrimSpace(state.message) == msg {
								state.message, state.amend = "", false
								a.gitStatesByRoot[dir] = state
							}
							return
						}
						if strings.TrimSpace(a.gitCommitMsg) == msg {
							a.gitCommitMsg = ""
							a.gitAmend = false
						}
					}
					if headless {
						clearDraft()
					} else {
						a.postUI(clearDraft)
					}
				}
				return err
			})
		})
	}

	toggleAmend := func() {
		a.gitAmend = !a.gitAmend
		if a.gitAmend {
			a.prefillAmendCommitMessage()
		}
	}

	ui.Box(c.Key("git-commit-composer")).FillWidth().Shrink(0).Padding(6, 8, 6, 8).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		ui.Column(c).FillWidth().Shrink(0).Radius(theme.RadiusBar).Background(p.GroupBg).
			BorderWidth(1).BorderColor(p.Border).Clip().Children(func() {
			// Top row: Amend checkbox + staged file count badge
			ui.Row(c).Height(24).Shrink(0).Padding(3, 8, 0, 8).Gap(6).AlignItems(ui.Center).Children(func() {
				amendRow := ui.Row(c.Key("git-amend-row")).Gap(6).AlignItems(ui.Center).Cursor(ui.CursorPointer)
				var chkClicked bool
				amendRow.Children(func() {
					if wincMicroCheckbox(c, p, "git-amend-chk", a.gitAmend, a.tr("修改上次提交 (Amend)", "Amend Last Commit")) {
						chkClicked = true
						toggleAmend()
					}
					txtCol := p.TextMuted
					if a.gitAmend {
						txtCol = p.Text
					}
					ui.Text(c, a.tr("修改上次提交", "Amend")).FontSize(11).TextColor(txtCol)
				})
				if amendRow.Clicked() && !chkClicked {
					toggleAmend()
				}

				ui.Box(c).Grow(1)

				// One-click AI Commit Message generator
				hasChanges := len(st.Staged)+len(st.Unstaged)+len(st.Conflicts) > 0
				aiBtn := ui.Row(c.Key("git-ai-commit-msg")).Height(18).Padding(0, 6).Gap(3).AlignItems(ui.Center).
					Radius(9).Cursor(ui.CursorPointer).
					Tooltip(a.tr("根据已暂存（或工作区）Diff 自动生成规范的提交说明", "Generate a Conventional Commit message from staged or working-tree diff"))
				if a.gitAIGenRunning {
					aiBtn.Background(p.AIViolet.Alpha(0.18))
				} else if hasChanges {
					aiBtn.Background(p.AIViolet.Alpha(0.12)).BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.32))
					if aiBtn.Hovered() {
						aiBtn.Background(p.AIViolet.Alpha(0.22))
					}
				} else {
					aiBtn.Background(p.Hover)
				}
				aiBtn.Children(func() {
					col := p.AIViolet
					if !hasChanges && !a.gitAIGenRunning {
						col = p.TextDim
					}
					if a.gitAIGenRunning {
						loading.Arc(c, loading.Options{Size: 9.5, Color: p.AIViolet})
						ui.Text(c, a.tr("生成中…", "Generating…")).FontSize(9.5).Bold().TextColor(p.AIViolet).SingleLine()
					} else {
						theme.DrawIcon(c, theme.IconAI, 9.5, col)
						ui.Text(c, a.tr("AI 生成", "AI Msg")).FontSize(9.5).Bold().TextColor(col).SingleLine()
					}
				})
				if aiBtn.Clicked() && hasChanges && !a.gitAIGenRunning {
					a.generateGitAICommitMessage()
				}

				if len(st.Staged) > 0 {
					ui.Row(c).Height(16).Padding(0, 6).Center().Radius(8).
						Background(p.Accent.Alpha(0.14)).Children(func() {
						ui.Textf(c, a.tr("%d 已暂存", "%d staged"), len(st.Staged)).FontSize(9.5).Bold().TextColor(p.Accent)
					})
				}
			})

			// Multi-line commit message input
			ui.Box(c).FillWidth().Height(46).Shrink(0).Padding(2, 4, 2, 4).Children(func() {
				ta := ui.TextArea(c.Key("git-commit-msg"), &a.gitCommitMsg).Fill().
					Background(ui.Transparent).BorderWidth(0).
					Placeholder(fmt.Sprintf(a.tr("提交信息 (%s 提交)", "Commit message (%s to commit)"), keymap.DisplayStroke("⌘↵")))
				if ta.Focused() && c.Shortcut(ui.Cmd, ui.KeyEnter) {
					doCommit(false, false)
				}
			})

			// Action button row: [提交] [提交并推送...]  ...  [⌄]
			canCommit := strings.TrimSpace(a.gitCommitMsg) != "" && (len(st.Staged) > 0 || a.gitAmend)
			ui.Row(c).Height(32).Shrink(0).Padding(0, 6, 4, 6).Gap(5).AlignItems(ui.Center).Children(func() {
				commitBtn := ui.Row(c.Key("git-commit-go")).Height(24).Padding(0, 10).
					Center().Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
					Transition(theme.HoverTransition())
				if canCommit {
					commitBtn.Background(p.AccentFill)
					if commitBtn.Hovered() {
						commitBtn.Background(p.Accent)
					}
				} else {
					commitBtn.Background(p.Hover)
				}
				commitBtn.Children(func() {
					fg := p.TextDim
					if canCommit {
						fg = p.OnAccent
					}
					lbl := a.tr("提交", "Commit")
					txt := ui.Text(c, lbl).FontSize(11.5).TextColor(fg)
					if canCommit {
						txt.Bold()
					}
				})
				if commitBtn.Clicked() {
					doCommit(false, false)
				}

				pushCommitBtn := ui.Row(c.Key("git-commit-push")).Height(24).Padding(0, 9).
					Center().Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
					BorderWidth(1).BorderColor(p.Border).Transition(theme.HoverTransition())
				if canCommit {
					pushCommitBtn.Background(p.Hover)
					if pushCommitBtn.Hovered() {
						pushCommitBtn.Background(p.CurrentFile)
					}
				} else {
					pushCommitBtn.Background(ui.Transparent)
				}
				pushCommitBtn.Children(func() {
					fg := p.TextDim
					if canCommit {
						fg = p.Text
					}
					ui.Text(c, a.tr("提交并推送", "Commit & Push")).FontSize(11).TextColor(fg).SingleLine()
				})
				if pushCommitBtn.Clicked() {
					doCommit(true, false)
				}

				ui.Box(c).Grow(1)

				moreBtn := ui.Row(c.Key("git-commit-more")).Width(22).Height(22).
					Center().Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
					Label(a.tr("更多提交操作", "More Commit Actions")).
					Transition(theme.HoverTransition())
				if moreBtn.Hovered() {
					moreBtn.Background(p.Hover)
				}
				moreBtn.Children(func() {
					theme.DrawIcon(c, theme.IconChevD, 9.5, p.TextMuted)
				})
				moreBtn.Menu(func(m *ui.Menu) {
					hasMsg := strings.TrimSpace(a.gitCommitMsg) != ""
					var hasTrackedUnstaged, hasUntracked bool
					for _, f := range st.Unstaged {
						if f.Code == "U" || f.Code == "?" {
							hasUntracked = true
						} else {
							hasTrackedUnstaged = true
						}
					}
					if m.Item(a.tr("暂存全部并提交", "Stage All & Commit")).Disabled(!hasMsg).Chosen() {
						doCommit(false, true)
					}
					if m.Item(a.tr("暂存全部并提交推送", "Stage All, Commit & Push")).Disabled(!hasMsg).Chosen() {
						doCommit(true, true)
					}
					if m.Item(a.tr("撤销上次提交 (Undo Last Commit)", "Undo Last Commit")).Chosen() {
						a.undoLastCommitAction()
					}
					m.Separator()
					if m.Item(a.tr("命名储藏更改 (Stash Changes...)", "Stash Changes...")).Chosen() {
						a.openGitStashDialog()
					}
					if m.Item(a.tr("快速储藏 (Quick Stash)", "Quick Stash")).Chosen() {
						a.runGitOp("Git Stash", func(ctx context.Context) error { return targetRepo.StashSave(ctx, "") })
					}
					m.Separator()
					if m.Item(a.tr("放弃全部未暂存更改...", "Discard All Unstaged Changes...")).Disabled(!hasTrackedUnstaged).Danger().Chosen() {
						a.openGitConfirmModal(
							a.tr("放弃全部未暂存更改", "Discard All Unstaged Changes"),
							a.tr("此操作将执行 git checkout -- .，永久丢弃所有已跟踪文件的未暂存修改且无法恢复。", "This will run `git checkout -- .` and permanently discard all unstaged changes to tracked files."),
							a.tr("放弃更改", "Discard All"),
							true,
							func() {
								repoRoot := targetRepo.Root()
								a.runGitDiscardOp(
									a.tr("放弃全部未暂存更改", "Discard All Unstaged"),
									func() {
										a.optimisticallyRemoveUnstagedFilter(repoRoot, func(f git.FileStatus) bool {
											return f.Code == "U" || f.Code == "?"
										})
									},
									nil,
									func(ctx context.Context) error {
										return targetRepo.DiscardAllUnstaged(ctx)
									},
								)
							},
						)
					}
					if m.Item(a.tr("清理全部未跟踪文件...", "Clean All Untracked Files...")).Disabled(!hasUntracked).Danger().Chosen() {
						a.openGitConfirmModal(
							a.tr("清理全部未跟踪文件", "Clean All Untracked Files"),
							a.tr("此操作将执行 git clean -fd，永久删除工作区中所有未跟踪的文件和目录且无法恢复。", "This will run `git clean -fd` and permanently delete all untracked files and directories."),
							a.tr("清理文件", "Clean Untracked"),
							true,
							func() {
								repoRoot := targetRepo.Root()
								a.runGitDiscardOp(
									a.tr("清理未跟踪文件", "Clean Untracked"),
									func() {
										a.optimisticallyRemoveUnstagedFilter(repoRoot, func(f git.FileStatus) bool {
											return f.Code != "U" && f.Code != "?"
										})
									},
									nil,
									func(ctx context.Context) error {
										return targetRepo.CleanUntracked(ctx)
									},
								)
							},
						)
					}
					m.Separator()
					if m.Item(a.tr("操作历史 / 后悔药 (Reflog)...", "Reflog / Recovery...")).Chosen() {
						a.openGitReflogModal()
					}
					if m.Item(a.tr("查看所有更改 Diff", "View All Changes Diff")).Chosen() {
						a.openAllChangesDiffTab(false)
					}
					if m.Item(a.tr("查看 Git 日志", "Open Git Log")).Chosen() {
						a.openGitLogPanel()
					}
				})
			})
		})
	})
}

func (a *App) generateGitAICommitMessage() {
	if a.gitAIGenRunning || a.gitRepo == nil {
		return
	}
	if a.ai.mgr == nil {
		a.initAI()
	}
	repo := a.gitRepo
	repoDir := a.activeGitRootDir()
	mgr := a.ai.mgr
	backendID := a.activeUtilityAIBackendID()
	a.gitAIGenRunning = true
	a.statusMsg = a.tr("正在使用 AI 分析 Diff 并生成提交说明…", "Generating AI commit message from diff…")

	run := func() (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		diffText, err := repo.RawDiff(ctx, true)
		if err != nil || strings.TrimSpace(diffText) == "" {
			diffText, err = repo.RawDiff(ctx, false)
		}
		if err != nil {
			return "", err
		}
		return ai.GenerateCommitMessage(ctx, mgr, backendID, repoDir, diffText)
	}

	apply := func(msg string, err error) {
		a.gitAIGenRunning = false
		if a.gitRepo != repo {
			return
		}
		if err != nil {
			a.notifyToast(a.tr("AI 生成提交说明失败", "AI Commit Message Failed"), err.Error(), "error")
			a.statusMsg = err.Error()
			return
		}
		a.gitCommitMsg = msg
		a.statusMsg = a.tr("已生成 AI 提交说明，可检查后直接提交", "Generated AI commit message")
	}

	if a.isHeadless() {
		msg, err := run()
		apply(msg, err)
		return
	}
	if a.winClosed.Load() {
		a.gitAIGenRunning = false
		return
	}
	go func() {
		msg, err := run()
		a.postUI(func() {
			apply(msg, err)
		})
	}()
}
