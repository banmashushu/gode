package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/ai"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gitidentity"
	"gode/internal/gotools"
	"gode/internal/theme"
)

const reviewReadOnlyURIPrefix = "review-ro://"

// agentReviewTab holds an isolated, explicit ReviewContext for inspecting one
// Agent target or delegated child run in the Center Island without ever
// mutating App.gitRepo or App.activeGitRoot.
type agentReviewTab struct {
	key              string
	targetID         string
	runID            string
	delegationID     string
	sessionID        string
	title            string
	repoName         string
	repoRoot         string
	workdir          string
	branch           string
	access           ai.ReviewAccess
	subTab           string // "diff" | "wt_files"
	selectedFile     string
	verifying        bool
	verifySeq        uint64
	activeVerifyOpID string
	lastReport       *gotools.TestReport
	moreMenuOpen     bool

	repoBaseSHA      string
	diffBaseSHA      string
	diffLoading      bool
	diffLoaded       bool
	diffErr          string
	diffFiles        []git.FileStatus
	selectedDiff     *git.FileDiffResult
	selectedDiffFile string
	selectedDiffErr  string
	selectedDiffLoad bool
	diffLoadSeq      uint64
	diffRefreshSeq   uint64

	wtFilesLoading bool
	wtFilesLoaded  bool
	wtFiles        []string
	wtFilesErr     string

	reportFindings []ai.DelegationFinding
	reportSummary  string
	actionErr      string
	actionBusy     bool

	scroll     ui.ScrollState
	listScroll ui.ScrollState
	diffScroll ui.ScrollState
}

func agentReviewKeyForID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if strings.HasPrefix(id, "delegation:") || strings.HasPrefix(id, "session:") || strings.HasPrefix(id, "target:") {
		return id
	}
	return "target:" + id
}

func (a *App) activeAgentReviewTab() *agentReviewTab {
	if a.agents.activeReviewKey == "" {
		return nil
	}
	for _, rt := range a.agents.reviewTabs {
		if rt != nil && rt.key == a.agents.activeReviewKey {
			return rt
		}
	}
	return nil
}

func (a *App) activateAgentReviewTab(key string) {
	a.agents.activeReviewKey = key
	a.activeDiffKey = ""
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.gitLogMax = false
	a.page = 0
	a.lastScrolledTabKey = ""
}

func (a *App) closeAgentReviewTab(key string) {
	for i, rt := range a.agents.reviewTabs {
		if rt == nil || rt.key != key {
			continue
		}
		if rt.targetID != "" {
			opID := strings.TrimSpace(rt.activeVerifyOpID)
			canceled := false
			if opID != "" {
				canceled = a.cancelAgentOp("verify:" + opID)
			}
			if canceled || rt.verifying {
				rt.verifying = false
				rt.activeVerifyOpID = ""
				// Keep activeVerifies[opID] registered until the verify goroutine's
				// defer unregisters it AFTER the test subprocess actually exits.
				hub := a.appHub()
				if cur := hub.Target(rt.targetID); cur != nil && cur.VerifyState == ai.VerifyVerifying && (rt.runID == "" || cur.RunID == rt.runID) && (opID == "" || cur.ActiveVerifyOpID == opID) {
					prevVer := cur.Version
					cur.InvalidateVerification()
					cur.Version = prevVer + 1
					cur.UpdatedAt = time.Now()
					_ = hub.UpsertTargetCASRun(cur, cur.RunID, prevVer)
				}
			}
		}
		a.agents.reviewTabs = slices.Delete(a.agents.reviewTabs, i, i+1)
		if a.agents.activeReviewKey == key {
			if len(a.agents.reviewTabs) > 0 {
				next := i
				if next >= len(a.agents.reviewTabs) {
					next = len(a.agents.reviewTabs) - 1
				}
				a.agents.activeReviewKey = a.agents.reviewTabs[next].key
			} else {
				a.agents.activeReviewKey = ""
				a.page = 0
			}
		}
		return
	}
}

func (a *App) openAgentReviewTab(targetID string, keepRightParent bool) {
	id := strings.TrimSpace(targetID)
	if id == "" {
		return
	}

	var (
		spec      *ai.TargetSpec
		sessionID string
		title     string
		repoRoot  string
		repoName  string
		workdir   string
		branch    string
		runID     string
		key       string
	)

	if strings.HasPrefix(id, "session:") {
		sessionID = strings.TrimPrefix(id, "session:")
		key = "session:" + sessionID
	} else {
		spec = a.appHub().Target(id)
		if spec != nil {
			key = "target:" + spec.TargetID
			sessionID = spec.SessionID
			title = strings.TrimSpace(spec.Title)
			repoRoot = nonEmptyFSPath(spec.RepoCanonicalID)
			repoName = strings.TrimSpace(spec.RepoName)
			workdir = nonEmptyFSPath(spec.Workdir)
			branch = strings.TrimSpace(spec.Branch)
			runID = strings.TrimSpace(spec.RunID)
		} else if a.ai.mgr != nil {
			if snap, _, _, ok := a.ai.mgr.SnapshotSession(id); ok {
				sessionID = snap.ID
				key = "session:" + snap.ID
			}
		}
	}

	if sessionID != "" && a.ai.mgr != nil {
		if snap, _, _, ok := a.ai.mgr.SnapshotSession(sessionID); ok {
			if title == "" {
				title = strings.TrimSpace(snap.Title)
			}
			if repoRoot == "" {
				repoRoot = nonEmptyFSPath(snap.WorkspaceRoot)
			}
		}
	}
	if repoRoot == "" && workdir != "" {
		repoRoot = workdir
	}
	if workdir == "" {
		workdir = repoRoot
	}
	if repoName == "" && repoRoot != "" {
		repoName = filepath.Base(safeCleanWorktreePath(repoRoot))
	}
	if title == "" {
		title = a.tr("并行任务审阅", "Agent Review")
	}
	if key == "" {
		key = agentReviewKeyForID(id)
	}

	var access ai.ReviewAccess
	if spec != nil {
		access = ai.EffectiveDeleteAccess(a.appHub(), spec, a.windowID())
	} else {
		access = a.appHub().EffectiveReviewAccess(repoRoot, a.windowID())
	}

	var rt *agentReviewTab
	for _, existing := range a.agents.reviewTabs {
		if existing != nil && existing.key == key {
			rt = existing
			break
		}
	}
	if rt == nil {
		rt = &agentReviewTab{
			key:    key,
			subTab: "diff",
		}
		a.agents.reviewTabs = append(a.agents.reviewTabs, rt)
	}
	if spec != nil {
		rt.targetID = spec.TargetID
		rt.runID = runID
		rt.diffBaseSHA = spec.EffectiveDiffBaseSHA()
	}
	rt.repoBaseSHA = ""
	rt.sessionID = sessionID
	rt.title = title
	rt.repoName = repoName
	rt.repoRoot = repoRoot
	rt.workdir = workdir
	rt.branch = branch
	rt.access = access
	if rt.subTab == "" {
		rt.subTab = "diff"
	}

	a.activateAgentReviewTab(rt.key)

	if !keepRightParent && access != ai.AccessReadOnlyPreview && sessionID != "" && a.ai.mgr != nil {
		_ = a.ai.mgr.GetRuntime(repoRoot, sessionID)
		a.selectAIConversation(sessionID)
		a.ai.show = true
	}

	a.refreshAgentReviewContext(rt)
}

func (a *App) openDelegationChildCenterTab(delegationID string) {
	did := strings.TrimSpace(delegationID)
	if did == "" {
		return
	}
	var rec *ai.DelegationRecord
	for _, item := range a.appHub().Delegations().AllDelegations() {
		if item.DelegationID == did {
			cp := item
			rec = &cp
			break
		}
	}
	if rec == nil {
		a.notifyToast(a.tr("未找到子代理记录", "Delegation Not Found"), did, "warning")
		return
	}

	key := "delegation:" + rec.DelegationID
	var rt *agentReviewTab
	for _, existing := range a.agents.reviewTabs {
		if existing != nil && existing.key == key {
			rt = existing
			break
		}
	}
	if rt == nil {
		rt = &agentReviewTab{
			key:    key,
			subTab: "diff",
		}
		a.agents.reviewTabs = append(a.agents.reviewTabs, rt)
	}

	repoRoot := nonEmptyFSPath(rec.RepoCanonicalID)
	workdir := repoRoot
	branch := ""
	runID := ""
	var spec *ai.TargetSpec
	if rec.ChildTargetID != "" {
		if found := a.appHub().Target(rec.ChildTargetID); found != nil {
			spec = found
			rt.targetID = spec.TargetID
			runID = spec.RunID
			if spec.Workdir != "" {
				workdir = spec.Workdir
			}
			if spec.RepoCanonicalID != "" {
				repoRoot = spec.RepoCanonicalID
			}
			branch = spec.Branch
			rt.diffBaseSHA = spec.EffectiveDiffBaseSHA()
		}
	}
	rt.repoBaseSHA = ""
	repoName := strings.TrimSpace(rec.RepoName)
	if repoName == "" && repoRoot != "" {
		repoName = filepath.Base(safeCleanWorktreePath(repoRoot))
	}
	title := strings.TrimSpace(rec.Title)
	if title == "" {
		title = a.tr("子代理审阅报告", "Delegated Report")
	}

	rt.delegationID = rec.DelegationID
	rt.runID = runID
	rt.sessionID = rec.ChildSessionID
	rt.title = title
	rt.repoName = repoName
	rt.repoRoot = repoRoot
	rt.workdir = workdir
	rt.branch = branch
	if spec != nil {
		rt.access = ai.EffectiveDeleteAccess(a.appHub(), spec, a.windowID())
	} else {
		rt.access = a.appHub().EffectiveReviewAccess(repoRoot, a.windowID())
	}
	rt.reportSummary = rec.Summary
	rt.reportFindings = slices.Clone(rec.Findings)

	// keepRightParent = true: NEVER switch a.ai.activeID away from parent session!
	a.activateAgentReviewTab(rt.key)

	if workdir != "" {
		a.refreshAgentReviewContext(rt)
	}
}

// invalidateLiveTargetsInDir invalidates any VerifyPassed Live target whose
// workdir matches or contains dir (e.g. after explicit file save or workspace
// filesystem/Git change).
func (a *App) invalidateLiveTargetsInDir(dir string) {
	a.invalidateLiveTargetsInDirInternal(dir, true)
}

// invalidateDriftedLiveTargetsInDir invalidates VerifyPassed Live targets in
// dir only when live editor buffers or dirty state actually drifted from the
// target's verified state (safe to call from onEngineChanged without falsely
// invalidating a just-finished RunTests notifyChange).
func (a *App) invalidateDriftedLiveTargetsInDir(dir string) {
	a.invalidateLiveTargetsInDirInternal(dir, false)
}

func (a *App) invalidateLiveTargetsInDirInternal(dir string, force bool) {
	if a == nil || nonEmptyFSPath(dir) == "" {
		return
	}
	hub := a.appHub()
	if hub == nil {
		return
	}
	eng := a.activeEngine()
	for _, spec := range hub.Targets() {
		if spec == nil || spec.Location != ai.LocationLive || spec.VerifyState != ai.VerifyPassed {
			continue
		}
		wt := nonEmptyFSPath(spec.Workdir)
		if wt == "" {
			continue
		}
		if !sameWorkspaceDir(wt, dir) && !pathIsWithinCanonicalDir(wt, dir) && !pathIsWithinCanonicalDir(dir, wt) {
			continue
		}

		var liveBufVers map[string]uint64
		var liveDirty []string
		if eng != nil {
			liveBufVers = eng.BufferVersionsInDir(wt)
			for _, d := range eng.DirtyFilesInDir(wt) {
				liveDirty = append(liveDirty, d.RelPath)
			}
			sort.Strings(liveDirty)
		}

		if !force {
			if eng == nil {
				continue
			}
			snap := spec.LastVerifySnapshot
			bufDrifted := !maps.Equal(liveBufVers, spec.BufferVersions) ||
				(snap != nil && !maps.Equal(liveBufVers, snap.BufferVersions))
			dirtyDrifted := !slices.Equal(liveDirty, spec.DirtyBuffers) ||
				(snap != nil && snap.Mode == ai.VerifyModeDisk && len(liveDirty) > 0) ||
				(snap != nil && snap.Mode == ai.VerifyModeTempSnapshot && len(liveDirty) == 0)
			if !bufDrifted && !dirtyDrifted {
				continue
			}
		}

		for attempt := 0; attempt < 3; attempt++ {
			cur := hub.Target(spec.TargetID)
			if cur == nil || cur.RunID != spec.RunID || cur.VerifyState != ai.VerifyPassed {
				break
			}
			prevVer := cur.Version
			cur.InvalidateVerification()
			if eng != nil {
				cur.BufferVersions = maps.Clone(liveBufVers)
				cur.DirtyBuffers = slices.Clone(liveDirty)
				cur.BufferDirty = len(liveDirty) > 0
			}
			cur.Version = prevVer + 1
			cur.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(cur, cur.RunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
				break
			}
		}
	}
}

func runGitCaptureInDir(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := append([]string{"-C", dir, "--no-optional-locks", "-c", "core.quotepath=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("git %s: %s (%w)", strings.Join(args, " "), msg, err)
		}
		return "", err
	}
	return stdout.String(), nil
}

func gitRefIsCommitInDir(ctx context.Context, dir, ref string) bool {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false
	}
	_, err := runGitCaptureInDir(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

func isGitAncestor(ctx context.Context, dir, ancestorSHA, descendantSHA string) bool {
	dir = nonEmptyFSPath(dir)
	ancestorSHA = strings.TrimSpace(ancestorSHA)
	descendantSHA = strings.TrimSpace(descendantSHA)
	if dir == "" || ancestorSHA == "" || descendantSHA == "" {
		return false
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "--no-optional-locks", "merge-base", "--is-ancestor", ancestorSHA, descendantSHA)
	return cmd.Run() == nil
}

// loadCompleteReviewFiles collects changed files across all 4 sources in
// workdir (committed diff baseSHA..HEAD, staged index, unstaged worktree, and
// untracked files), deduplicated by RelPath and sorted deterministically.
func loadCompleteReviewFiles(ctx context.Context, workdir, baseSHA string) ([]git.FileStatus, error) {
	workdir = nonEmptyFSPath(workdir)
	if workdir == "" {
		return nil, nil
	}
	if !gitIsRepoInDir(ctx, workdir) {
		if _, err := os.Stat(filepath.Join(workdir, ".git")); err == nil {
			return nil, fmt.Errorf("git repository at %s is unreadable", workdir)
		}
		return nil, nil
	}
	st := gitStatusInDir(ctx, workdir)
	if !st.IsRepo {
		return nil, fmt.Errorf("unable to read git status in %s", workdir)
	}

	byPath := make(map[string]git.FileStatus)
	mergeFile := func(f git.FileStatus) {
		p := filepath.ToSlash(nonEmptyFSPath(f.RelPath))
		if p == "" {
			return
		}
		f.RelPath = p
		if prev, ok := byPath[p]; ok {
			prev.Staged = prev.Staged || f.Staged
			prev.Unstaged = prev.Unstaged || f.Unstaged
			prev.Conflict = prev.Conflict || f.Conflict
			if prev.Code == "" {
				prev.Code = f.Code
			}
			byPath[p] = prev
			return
		}
		byPath[p] = f
	}

	// 1. Committed changes (baseSHA..HEAD) when baseSHA differs from HEAD.
	base := strings.TrimSpace(baseSHA)
	if base != "" && st.HeadSHA != "" && base != st.HeadSHA {
		out, err := runGitCaptureInDir(ctx, workdir, "diff", "--name-status", "-z", base+"..HEAD")
		if err != nil {
			return nil, err
		}
		tokens := strings.Split(out, "\x00")
		for i := 0; i < len(tokens); {
			statusTok := strings.TrimSpace(tokens[i])
			if statusTok == "" {
				i++
				continue
			}
			code := statusTok[:1]
			if (code == "R" || code == "C") && i+2 < len(tokens) {
				mergeFile(git.FileStatus{RelPath: tokens[i+2], Code: code})
				i += 3
				continue
			}
			if i+1 < len(tokens) {
				mergeFile(git.FileStatus{RelPath: tokens[i+1], Code: code})
				i += 2
				continue
			}
			break
		}
	}

	// 2. Conflicts, staged index, unstaged worktree, and untracked files (Code=="U"/"?").
	for _, f := range st.Conflicts {
		mergeFile(f)
	}
	for _, f := range st.Staged {
		mergeFile(f)
	}
	for _, f := range st.Unstaged {
		mergeFile(f)
	}

	files := make([]git.FileStatus, 0, len(byPath))
	for _, f := range byPath {
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].RelPath < files[j].RelPath })
	return files, nil
}

func parseReviewHunkHeader(h string) (oldStart, newStart int) {
	rangePart := h
	if strings.HasPrefix(rangePart, "@@") {
		rest := rangePart[2:]
		if end := strings.Index(rest, "@@"); end >= 0 {
			rangePart = rest[:end]
		}
	}
	for _, p := range strings.Fields(rangePart) {
		if strings.HasPrefix(p, "-") {
			oldStart, _ = strconv.Atoi(strings.Split(p[1:], ",")[0])
		} else if strings.HasPrefix(p, "+") {
			newStart, _ = strconv.Atoi(strings.Split(p[1:], ",")[0])
		}
	}
	if oldStart <= 0 {
		oldStart = 1
	}
	if newStart <= 0 {
		newStart = 1
	}
	return oldStart, newStart
}

func parseReviewUnifiedDiff(relPath, diffText string) *git.FileDiffResult {
	res := &git.FileDiffResult{
		RelPath: filepath.ToSlash(nonEmptyFSPath(relPath)),
		Status:  "M",
	}
	if strings.TrimSpace(diffText) == "" {
		return res
	}
	rawLines := strings.Split(strings.ReplaceAll(diffText, "\r\n", "\n"), "\n")
	for _, line := range rawLines {
		switch {
		case strings.HasPrefix(line, "new file mode "):
			res.Status = "A"
		case strings.HasPrefix(line, "deleted file mode "):
			res.Status = "D"
		case strings.HasPrefix(line, "rename from "):
			res.OldPath = filepath.ToSlash(strings.TrimSpace(strings.TrimPrefix(line, "rename from ")))
			res.Status = "R"
		case strings.HasPrefix(line, "rename to "):
			res.RelPath = filepath.ToSlash(strings.TrimSpace(strings.TrimPrefix(line, "rename to ")))
			res.Status = "R"
		case strings.HasPrefix(line, "Binary files ") || strings.HasPrefix(line, "GIT binary patch"):
			res.Binary = true
		}
	}
	if res.Binary {
		return res
	}

	var hunks []git.DiffHunk
	id := 0
	for i := 0; i < len(rawLines); {
		line := rawLines[i]
		if !strings.HasPrefix(line, "@@ ") {
			i++
			continue
		}
		oldStart, newStart := parseReviewHunkHeader(line)
		i++
		oldNo, newNo := oldStart, newStart
		var pendingCtx []git.DiffLine
		for i < len(rawLines) && !strings.HasPrefix(rawLines[i], "@@ ") && !strings.HasPrefix(rawLines[i], "diff --git ") {
			rl := rawLines[i]
			if rl == "" && i == len(rawLines)-1 {
				i++
				continue
			}
			if strings.HasPrefix(rl, `\ No newline`) {
				i++
				continue
			}
			if strings.HasPrefix(rl, " ") {
				text := rl[1:]
				ctxLine := git.DiffLine{Num: newNo, Text: text}
				if len(hunks) > 0 && len(hunks[len(hunks)-1].CtxAfter) < 3 && len(pendingCtx) == 0 {
					hunks[len(hunks)-1].CtxAfter = append(hunks[len(hunks)-1].CtxAfter, ctxLine)
				} else {
					pendingCtx = append(pendingCtx, ctxLine)
				}
				oldNo++
				newNo++
				i++
				continue
			}
			if strings.HasPrefix(rl, "-") || strings.HasPrefix(rl, "+") {
				h := git.DiffHunk{
					ID:        id,
					OldStart:  oldNo,
					NewStart:  newNo,
					Header:    line,
					CtxBefore: pendingCtx,
				}
				id++
				pendingCtx = nil
				for i < len(rawLines) {
					cl := rawLines[i]
					if strings.HasPrefix(cl, "-") {
						h.LeftLines = append(h.LeftLines, git.DiffLine{Num: oldNo, Text: cl[1:]})
						oldNo++
						i++
						continue
					}
					if strings.HasPrefix(cl, "+") {
						h.RightLines = append(h.RightLines, git.DiffLine{Num: newNo, Text: cl[1:]})
						newNo++
						i++
						continue
					}
					if strings.HasPrefix(cl, `\ No newline`) {
						i++
						continue
					}
					break
				}
				h.OldCount = len(h.LeftLines)
				h.NewCount = len(h.RightLines)
				switch {
				case len(h.LeftLines) > 0 && len(h.RightLines) > 0:
					h.Kind = "mod"
				case len(h.RightLines) > 0:
					h.Kind = "add"
				default:
					h.Kind = "del"
				}
				res.Added += len(h.RightLines)
				res.Deleted += len(h.LeftLines)
				hunks = append(hunks, h)
				continue
			}
			i++
		}
	}
	res.Hunks = hunks
	return res
}

// loadCumulativeFileDiff returns the complete diff for relPath combining
// committed (baseSHA..HEAD), staged index, unstaged working tree, and
// untracked file content.
func loadCumulativeFileDiff(ctx context.Context, workdir, baseSHA, relPath string) (*git.FileDiffResult, error) {
	rel := filepath.ToSlash(nonEmptyFSPath(relPath))
	if rel == "" {
		return nil, nil
	}
	pathspec := ":(literal)" + rel
	diffBase := ""
	if base := strings.TrimSpace(baseSHA); base != "" && gitRefIsCommitInDir(ctx, workdir, base) {
		diffBase = base
	} else if gitRefIsCommitInDir(ctx, workdir, "HEAD") {
		diffBase = "HEAD"
	}

	_, trackedErr := runGitCaptureInDir(ctx, workdir, "ls-files", "--error-unmatch", "--", pathspec)
	if trackedErr != nil {
		// Either untracked on disk OR deleted in a commit after diffBase.
		if diffBase != "" {
			if out, err := runGitCaptureInDir(ctx, workdir, "diff", "-U3", "--no-color", diffBase, "--", pathspec); err == nil && strings.TrimSpace(out) != "" {
				return parseReviewUnifiedDiff(rel, out), nil
			}
		}
		return git.NewRepo(workdir).FileDiff(ctx, rel, false)
	}

	if diffBase != "" {
		out, err := runGitCaptureInDir(ctx, workdir, "diff", "-U3", "--no-color", diffBase, "--", pathspec)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(out) != "" {
			return parseReviewUnifiedDiff(rel, out), nil
		}
		cachedOut, cachedErr := runGitCaptureInDir(ctx, workdir, "diff", "-U3", "--no-color", "--cached", diffBase, "--", pathspec)
		if cachedErr == nil && strings.TrimSpace(cachedOut) != "" {
			return parseReviewUnifiedDiff(rel, cachedOut), nil
		}
		return &git.FileDiffResult{RelPath: rel}, nil
	}

	r := git.NewRepo(workdir)
	res, err := r.FileDiff(ctx, rel, false)
	if err == nil && res != nil && len(res.Hunks) > 0 {
		return res, nil
	}
	stagedRes, stagedErr := r.FileDiff(ctx, rel, true)
	if stagedErr == nil && stagedRes != nil {
		return stagedRes, nil
	}
	return res, err
}

func (a *App) refreshAgentReviewContext(rt *agentReviewTab) {
	if rt == nil {
		return
	}
	workdir := nonEmptyFSPath(rt.workdir)
	repoRoot := nonEmptyFSPath(rt.repoRoot)
	targetID := strings.TrimSpace(rt.targetID)
	expectedRunID := strings.TrimSpace(rt.runID)
	hub := a.appHub()
	eng := a.activeEngine()

	if workdir == "" {
		rt.diffLoaded = true
		rt.diffLoading = false
		return
	}
	if _, err := os.Stat(workdir); err != nil {
		rt.diffLoaded = true
		rt.diffLoading = false
		rt.diffErr = err.Error()
		return
	}

	// Compute immutable diffBaseSHA BEFORE launching any goroutine so unrelated
	// commits on main never leak into a worktree's Diff and workers never read rt.
	initialDiffBaseSHA := strings.TrimSpace(rt.diffBaseSHA)
	if targetID != "" && hub != nil {
		spec := hub.Target(targetID)
		if spec != nil && spec.VerifyState == ai.VerifyVerifying && strings.TrimSpace(spec.ActiveVerifyOpID) != "" {
			spec = reclaimExitedVerifyOp(hub, targetID)
		}
		if spec != nil && (expectedRunID == "" || spec.RunID == expectedRunID) {
			if eff := spec.EffectiveDiffBaseSHA(); eff != "" {
				initialDiffBaseSHA = eff
			}
		}
	}

	type refreshResult struct {
		files       []git.FileStatus
		repoBaseSHA string
		diffBaseSHA string
		branch      string
		err         error
	}

	load := func() refreshResult {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()

		liveRepoBaseSHA := ""
		if repoRoot != "" {
			if gitIsRepoInDir(ctx, repoRoot) {
				liveRepoBaseSHA = gitStatusInDir(ctx, repoRoot).HeadSHA
			}
		}

		diffBase := initialDiffBaseSHA
		if diffBase == "" && targetID != "" && hub != nil {
			if spec := hub.Target(targetID); spec != nil && (expectedRunID == "" || spec.RunID == expectedRunID) {
				if eff := spec.EffectiveDiffBaseSHA(); eff != "" {
					diffBase = eff
				}
			}
		}
		if diffBase == "" {
			diffBase = liveRepoBaseSHA
		}

		files, err := loadCompleteReviewFiles(ctx, workdir, diffBase)
		if err != nil {
			return refreshResult{
				repoBaseSHA: liveRepoBaseSHA,
				diffBaseSHA: diffBase,
				err:         err,
			}
		}

		var wtSt git.StatusSnapshot
		var liveDigest string
		var unmerged int
		liveBaseIntegrated := false
		if gitIsRepoInDir(ctx, workdir) {
			wtSt = gitStatusInDir(ctx, workdir)
			liveDigest, _ = computeChangesDigestWithStatusChecked(ctx, workdir, nil, wtSt)
			if diffBase != "" && wtSt.HeadSHA != "" {
				if ahead, _, ok := gitHeadRelationInDir(ctx, workdir, diffBase); ok {
					unmerged = ahead
				}
			}
			if liveRepoBaseSHA != "" && wtSt.HeadSHA != "" {
				liveBaseIntegrated = isGitAncestor(ctx, workdir, liveRepoBaseSHA, wtSt.HeadSHA)
			}
		}

		// Sync live git & buffer metadata back to Hub via strict RunID/Version CAS,
		// invalidating VerifyPassed whenever files, HEAD, branch, base, or buffers drifted.
		if targetID != "" && hub != nil {
			var liveBufVers map[string]uint64
			var liveDirty []string
			if eng != nil {
				liveBufVers = eng.BufferVersionsInDir(workdir)
				for _, d := range eng.DirtyFilesInDir(workdir) {
					liveDirty = append(liveDirty, d.RelPath)
				}
				sort.Strings(liveDirty)
			}
			touched := make([]string, 0, len(files))
			for _, f := range files {
				touched = append(touched, f.RelPath)
			}

			for attempt := 0; attempt < 3; attempt++ {
				cur := hub.Target(targetID)
				if cur == nil || (expectedRunID != "" && cur.RunID != expectedRunID) {
					break
				}
				if cur.VerifyState == ai.VerifyVerifying && strings.TrimSpace(cur.ActiveVerifyOpID) != "" {
					cur = reclaimExitedVerifyOp(hub, targetID)
					if cur == nil || (expectedRunID != "" && cur.RunID != expectedRunID) {
						break
					}
				}
				if cur.VerifyState == ai.VerifyVerifying {
					break
				}
				if ai.HasPendingRebindTx(cur) {
					break
				}
				if ai.IsLegacyUnstampedWorktreeTarget(cur) {
					// Legacy unstamped worktree targets are read-only history: never backfill
					// WorktreeInstanceID or overwrite Hub metadata from an unverified directory.
					if cur.VerifyState == ai.VerifyPassed {
						cur.InvalidateVerification()
						prevVer := cur.Version
						cur.Version = prevVer + 1
						cur.UpdatedAt = time.Now()
						if casErr := hub.UpsertTargetCASRun(cur, cur.RunID, prevVer); casErr == nil || !errors.Is(casErr, ai.ErrVersionConflict) {
							break
						}
						continue
					}
					break
				}
				if !cur.ExecState.IsCleanupSafeTerminal() && cur.VerifyState != ai.VerifyPassed {
					break
				}

				changed := false
				wtBranch := strings.TrimSpace(wtSt.Branch)
				if wtBranch == "(detached)" {
					wtBranch = ""
				}
				if wtSt.IsRepo {
					if wtSt.HeadSHA != "" && cur.HeadCommitSHA != wtSt.HeadSHA {
						cur.HeadCommitSHA = wtSt.HeadSHA
						changed = true
					}
					if wtBranch != "" && cur.Branch != wtBranch && (cur.Location == ai.LocationLive || (!cur.WorktreeDetached && cur.Branch == "")) {
						cur.Branch = wtBranch
						changed = true
					}
					if liveDigest != "" && cur.ChangesDigest != liveDigest {
						cur.ChangesDigest = liveDigest
						changed = true
					}
					uncommitted := len(wtSt.Staged) + countTrackedUnstaged(wtSt.Unstaged)
					untracked := countUntracked(wtSt.Unstaged)
					if cur.UncommittedCount != uncommitted {
						cur.UncommittedCount = uncommitted
						changed = true
					}
					if cur.UntrackedCount != untracked {
						cur.UntrackedCount = untracked
						changed = true
					}
					if cur.UnmergedCommits != unmerged {
						cur.UnmergedCommits = unmerged
						changed = true
					}
					if !slices.Equal(cur.TouchedFiles, touched) {
						cur.TouchedFiles = touched
						changed = true
					}
				}
				if cur.Location == ai.LocationLive && eng != nil {
					if !maps.Equal(cur.BufferVersions, liveBufVers) {
						cur.BufferVersions = maps.Clone(liveBufVers)
						changed = true
					}
					if !slices.Equal(cur.DirtyBuffers, liveDirty) || cur.BufferDirty != (len(liveDirty) > 0) {
						cur.DirtyBuffers = slices.Clone(liveDirty)
						cur.BufferDirty = len(liveDirty) > 0
						changed = true
					}
				}

				if cur.VerifyState == ai.VerifyPassed {
					snap := cur.LastVerifySnapshot
					verifyDrifted := snap == nil ||
						(liveDigest != "" && snap.ChangesDigest != liveDigest) ||
						(wtSt.IsRepo && wtSt.HeadSHA != "" && snap.HeadCommitSHA != wtSt.HeadSHA) ||
						(wtSt.IsRepo && ((cur.Location == ai.LocationWorktree && cur.WorktreeDetached && wtBranch != "") || (wtBranch != "" && snap.Branch != wtBranch))) ||
						(liveRepoBaseSHA != "" && snap.BaseCommitSHA != liveRepoBaseSHA) ||
						(cur.Location == ai.LocationWorktree && cur.BaseIntegrated != nil && *cur.BaseIntegrated && !liveBaseIntegrated) ||
						(cur.Location == ai.LocationLive && eng != nil && (!maps.Equal(liveBufVers, snap.BufferVersions) ||
							(snap.Mode == ai.VerifyModeDisk && len(liveDirty) > 0) ||
							(snap.Mode == ai.VerifyModeTempSnapshot && len(liveDirty) == 0)))
					if verifyDrifted {
						cur.InvalidateVerification()
						changed = true
					}
				}
				if !changed {
					break
				}
				prevVer := cur.Version
				cur.Version = prevVer + 1
				cur.UpdatedAt = time.Now()
				if casErr := hub.UpsertTargetCASRun(cur, cur.RunID, prevVer); casErr == nil || !errors.Is(casErr, ai.ErrVersionConflict) {
					break
				}
			}
		}

		return refreshResult{
			files:       files,
			repoBaseSHA: liveRepoBaseSHA,
			diffBaseSHA: diffBase,
			branch:      wtSt.Branch,
		}
	}

	applyResult := func(res refreshResult) {
		rt.diffLoading = false
		rt.diffLoaded = true
		if res.repoBaseSHA != "" {
			rt.repoBaseSHA = res.repoBaseSHA
		}
		if res.diffBaseSHA != "" {
			rt.diffBaseSHA = res.diffBaseSHA
		}
		if res.branch != "" && rt.branch == "" {
			rt.branch = res.branch
		}
		if res.err != nil {
			rt.diffErr = res.err.Error()
			return
		}
		rt.diffErr = ""
		rt.diffFiles = res.files
		if len(res.files) == 0 {
			rt.selectedFile = ""
			rt.selectedDiff = nil
			rt.selectedDiffFile = ""
			rt.selectedDiffErr = ""
			return
		}
		selExists := false
		for _, f := range res.files {
			if f.RelPath == rt.selectedFile {
				selExists = true
				break
			}
		}
		if !selExists {
			rt.selectedFile = res.files[0].RelPath
		}
		a.loadAgentReviewSelectedFileDiff(rt, rt.selectedFile)
	}

	if a.isHeadless() {
		applyResult(load())
		return
	}

	if rt.diffLoading {
		return
	}
	rt.diffLoading = true
	rt.diffErr = ""
	rt.diffLoadSeq++
	mySeq := rt.diffLoadSeq
	rt.diffRefreshSeq = mySeq
	go func() {
		res := load()
		a.postUI(func() {
			if rt.diffRefreshSeq == mySeq {
				rt.diffLoading = false
			}
			if rt.diffLoadSeq != mySeq || rt.targetID != targetID || rt.runID != expectedRunID {
				return
			}
			applyResult(res)
		})
	}()
}

func (a *App) loadAgentReviewSelectedFileDiff(rt *agentReviewTab, relPath string) {
	if rt == nil || nonEmptyFSPath(relPath) == "" || nonEmptyFSPath(rt.workdir) == "" {
		return
	}
	rt.selectedFile = relPath
	rt.diffLoadSeq++
	seq := rt.diffLoadSeq
	expectedTargetID := rt.targetID
	expectedRunID := rt.runID
	workdir := rt.workdir
	diffBase := ""
	if rt.targetID != "" {
		if spec := a.appHub().Target(rt.targetID); spec != nil && (expectedRunID == "" || spec.RunID == expectedRunID) {
			diffBase = spec.EffectiveDiffBaseSHA()
		}
	}
	if diffBase == "" {
		diffBase = strings.TrimSpace(rt.diffBaseSHA)
	}
	if diffBase == "" {
		diffBase = strings.TrimSpace(rt.repoBaseSHA)
	}

	runDiff := func() (*git.FileDiffResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		return loadCumulativeFileDiff(ctx, workdir, diffBase, relPath)
	}

	if a.isHeadless() {
		res, err := runDiff()
		rt.selectedDiffLoad = false
		rt.selectedDiffFile = relPath
		if err != nil {
			rt.selectedDiffErr = err.Error()
			rt.selectedDiff = nil
		} else {
			rt.selectedDiff = res
			rt.selectedDiffErr = ""
		}
		return
	}

	rt.selectedDiffLoad = true
	rt.selectedDiffErr = ""
	go func() {
		res, err := runDiff()
		a.postUI(func() {
			if rt.diffLoadSeq != seq || rt.targetID != expectedTargetID || rt.runID != expectedRunID {
				return
			}
			rt.selectedDiffLoad = false
			rt.selectedDiffFile = relPath
			if err != nil {
				rt.selectedDiffErr = err.Error()
				rt.selectedDiff = nil
			} else {
				rt.selectedDiff = res
				rt.selectedDiffErr = ""
			}
		})
	}()
}

func (a *App) ensureWorktreeFilesLoaded(rt *agentReviewTab) {
	if rt == nil || rt.wtFilesLoaded || rt.wtFilesLoading || nonEmptyFSPath(rt.workdir) == "" {
		return
	}
	workdir := rt.workdir
	expectedTargetID := rt.targetID
	expectedRunID := rt.runID
	walkFiles := func() ([]string, error) {
		if _, err := os.Stat(workdir); err != nil {
			return nil, err
		}
		var out []string
		err := filepath.WalkDir(workdir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			name := d.Name()
			if d.IsDir() {
				if name == ".git" || name == "node_modules" || name == "vendor" || name == ".idea" || name == ".vscode" {
					return filepath.SkipDir
				}
				return nil
			}
			rel, relErr := filepath.Rel(workdir, path)
			if relErr != nil {
				return nil
			}
			out = append(out, filepath.ToSlash(rel))
			if len(out) >= 500 {
				return fs.SkipAll
			}
			return nil
		})
		sort.Strings(out)
		return out, err
	}

	if a.isHeadless() {
		files, err := walkFiles()
		rt.wtFilesLoaded = true
		rt.wtFilesLoading = false
		rt.wtFiles = files
		if err != nil {
			rt.wtFilesErr = err.Error()
		}
		return
	}

	rt.wtFilesLoading = true
	go func() {
		files, err := walkFiles()
		a.postUI(func() {
			if rt.targetID != expectedTargetID || rt.runID != expectedRunID || rt.workdir != workdir {
				return
			}
			rt.wtFilesLoading = false
			rt.wtFilesLoaded = true
			rt.wtFiles = files
			if err != nil {
				rt.wtFilesErr = err.Error()
			} else {
				rt.wtFilesErr = ""
			}
		})
	}()
}

// openWorktreeReadOnlyFile opens an unchanged file inside a worktree as an
// isolated, detached read-only editor tab without registering or mutating
// Engine.docs and without touching the left Directory Tree.
func (a *App) openWorktreeReadOnlyFile(absPath string) {
	if a == nil || a.eng == nil {
		return
	}
	trimmed := strings.TrimPrefix(nonEmptyFSPath(absPath), reviewReadOnlyURIPrefix)
	clean := safeCleanWorktreePath(trimmed)
	if clean == "" || clean == "." {
		return
	}
	doc, err := a.eng.OpenReadOnlyPreviewDocument(clean)
	if err != nil {
		a.notifyToast(a.tr("无法打开工作树文件", "Cannot Open Worktree File"), err.Error(), "warning")
		return
	}
	key := doc.VirtualURI
	if key == "" {
		key = reviewReadOnlyURIPrefix + doc.AbsPath
	}

	st := &editor.State{
		Buffer:     doc.Buffer,
		DiffBase:   doc.Original,
		WrapGuides: []int{100},
		ReadOnly:   true,
	}
	diff := &editor.DiffState{
		Old:           doc.Original,
		New:           doc.Buffer,
		Editable:      false,
		HunkActions:   false,
		LineSelection: true,
	}
	tab := &editorTab{
		doc:         doc,
		editor:      st,
		diff:        diff,
		lastVersion: doc.Buffer.Version(),
		headLoaded:  true,
	}
	a.tabs[key] = tab
	if !slices.Contains(a.openOrder, key) {
		a.openOrder = append(a.openOrder, key)
	}
	a.activeDiffKey = ""
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.agents.activeReviewKey = ""
	a.page = 0
	a.activeAbs = key
	a.suppressAutoFocusAbs = ""
	a.recordTabVisit(key)
}

func (a *App) blockingRequestsForSession(sessionID string) int {
	mgr := a.ai.mgrAtomic.Load()
	if mgr == nil || strings.TrimSpace(sessionID) == "" {
		return 0
	}
	return mgr.BlockingCount(sessionID)
}

func (a *App) agentReviewTabView(c *ui.Context, p theme.Palette, rt *agentReviewTab) {
	if rt == nil {
		return
	}

	// Refresh live TargetSpec & DelegationRecord snapshots without mutating a.gitRepo / a.activeGitRoot.
	var spec *ai.TargetSpec
	if rt.targetID != "" {
		spec = a.appHub().Target(rt.targetID)
		if spec != nil && spec.VerifyState == ai.VerifyVerifying && strings.TrimSpace(spec.ActiveVerifyOpID) != "" {
			spec = reclaimExitedVerifyOp(a.appHub(), rt.targetID)
		}
		if spec != nil {
			if spec.Title != "" {
				rt.title = spec.Title
			}
			if spec.Workdir != "" {
				rt.workdir = spec.Workdir
			}
			if spec.Branch != "" {
				rt.branch = spec.Branch
			} else if spec.WorktreeDetached {
				rt.branch = ""
			}
			if spec.RepoCanonicalID != "" {
				rt.repoRoot = spec.RepoCanonicalID
			}
			if spec.RepoName != "" {
				rt.repoName = spec.RepoName
			}
		}
	}
	if rt.delegationID != "" {
		for _, item := range a.appHub().Delegations().AllDelegations() {
			if item.DelegationID == rt.delegationID {
				rt.reportSummary = item.Summary
				rt.reportFindings = slices.Clone(item.Findings)
				break
			}
		}
	}

	hub := a.appHub()
	var access ai.ReviewAccess
	if spec != nil {
		access = ai.EffectiveDeleteAccess(hub, spec, a.windowID())
	} else {
		access = hub.EffectiveReviewAccess(rt.repoRoot, a.windowID())
	}
	rt.access = access
	isReadOnly := access == ai.AccessReadOnlyPreview

	repoBaseSHA := strings.TrimSpace(rt.repoBaseSHA)

	var dirtyLive []engineDirtyInfo
	liveBufDrifted := false
	if spec != nil && spec.Location == ai.LocationLive && a.eng != nil && rt.workdir != "" {
		for _, d := range a.eng.DirtyFilesInDir(rt.workdir) {
			dirtyLive = append(dirtyLive, engineDirtyInfo{abs: d.AbsPath, rel: d.RelPath})
		}
		liveBufVers := a.eng.BufferVersionsInDir(rt.workdir)
		if spec.VerifyState == ai.VerifyPassed {
			snap := spec.LastVerifySnapshot
			needInvalidate := !maps.Equal(liveBufVers, spec.BufferVersions) ||
				(snap != nil && !maps.Equal(liveBufVers, snap.BufferVersions)) ||
				(snap != nil && snap.Mode == ai.VerifyModeDisk && len(dirtyLive) > 0) ||
				(snap != nil && snap.Mode == ai.VerifyModeTempSnapshot && len(dirtyLive) == 0)
			if needInvalidate {
				a.invalidateDriftedLiveTargetsInDir(rt.workdir)
				if refreshed := a.appHub().Target(rt.targetID); refreshed != nil {
					spec = refreshed
				}
			}
		}
		liveBufDrifted = !maps.Equal(liveBufVers, spec.BufferVersions)
	}

	isLegacyWT := ai.IsLegacyUnstampedWorktreeTarget(spec)
	hasPendingRebind := ai.HasPendingRebindTx(spec)
	diskVerified := false
	tempSnapVerified := false
	wtUnintegratedPassed := false
	if spec != nil && !isLegacyWT && !hasPendingRebind {
		if spec.Location == ai.LocationLive && a.eng != nil && rt.workdir != "" {
			diskVerified = spec.IsDiskVerified(repoBaseSHA) && len(dirtyLive) == 0 && !liveBufDrifted
			tempSnapVerified = spec.IsTempSnapshotVerified(repoBaseSHA) && len(dirtyLive) > 0 && !liveBufDrifted
		} else {
			diskVerified = spec.IsDiskVerified(repoBaseSHA)
			tempSnapVerified = spec.IsTempSnapshotVerified(repoBaseSHA)
		}
		wtUnintegratedPassed = spec.Location == ai.LocationWorktree &&
			spec.VerifyState == ai.VerifyPassed &&
			(spec.BaseIntegrated == nil || !*spec.BaseIntegrated)
	}

	effSessionID := strings.TrimSpace(rt.sessionID)
	if effSessionID == "" && spec != nil {
		effSessionID = strings.TrimSpace(spec.SessionID)
	}
	mgr := a.ai.mgrAtomic.Load()
	sessionRunning := mgr != nil && effSessionID != "" && mgr.IsRunning(effSessionID)
	blockingReqs := a.blockingRequestsForSession(effSessionID)
	canMerge := spec != nil && ai.CanMerge(spec, access, repoBaseSHA, blockingReqs)
	canVerify := spec != nil && ai.CanVerifyWithRuntime(spec, access, sessionRunning, blockingReqs)
	canDeleteWT := spec != nil && ai.CanDeleteWorktree(spec, access)

	var moreBtn ui.Element

	ui.Column(c.Key("agent-review-tab:" + rt.key)).Fill().Children(func() {
		// Read-Only Preview Banner (multi-window ownership guardrail)
		if isReadOnly {
			ui.Row(c.Key("rt-ro-banner:"+rt.key)).FillWidth().Shrink(0).Padding(8, 14).Gap(8).AlignItems(ui.Center).
				Background(p.Warning.Alpha(0.10)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.30)).Children(func() {
				theme.DrawIcon(c, theme.IconInfo, 13.5, p.Warning)
				ui.Text(c, a.tr("当前为只读预览 · 前往所属窗口处理", "Read-only preview · Switch to owning window to manage")).
					FontSize(11.5).Bold().TextColor(p.Warning).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if wincPillBtn(c, p, "rt-focus-owner:"+rt.key, a.tr("前往所属窗口", "Focus Window"), false) {
					targetID := rt.targetID
					sessionID := rt.sessionID
					repoRoot := rt.repoRoot
					if !FocusExistingWindowWith(repoRoot, func(target *App) {
						if sessionID != "" && target.ai.mgr != nil {
							_ = target.ai.mgr.GetRuntime(repoRoot, sessionID)
							target.selectAIConversation(sessionID)
							target.ai.show = true
						}
						if targetID != "" {
							target.openAgentReviewTab(targetID, false)
						}
					}) {
						a.notifyToast(a.tr("无法切换窗口", "Could Not Focus Window"), repoRoot, "info")
					}
				}
			})
		}

		// Clean Header
		ui.Row(c.Key("rt-header:"+rt.key)).Height(46).FillWidth().Shrink(0).Padding(0, 14).Gap(10).
			AlignItems(ui.Center).Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			theme.DrawIcon(c, theme.IconAI, 15, p.AIViolet)
			ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
				ui.Text(c, rt.title).FontSize(13).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
				subParts := make([]string, 0, 3)
				if rt.repoName != "" {
					subParts = append(subParts, rt.repoName)
				}
				if rt.branch != "" {
					subParts = append(subParts, rt.branch)
				}
				if spec != nil {
					subParts = append(subParts, a.agentReviewStatusSubtitle(spec, diskVerified))
				}
				ui.Text(c, strings.Join(subParts, " · ")).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
			})

			// Verification mode badge derived strictly from TargetSpec snapshot invariants
			// and live buffer freshness (never colored green from rt.lastReport or stale buffers).
			if spec != nil {
				if hasPendingRebind && spec.CleanupState != ai.CleanupCleaned {
					ui.Row(c.Key("rt-badge-rebind-pending:"+rt.key)).Height(20).Padding(0, 7).Center().Shrink(0).Radius(4).
						Background(p.Warning.Alpha(0.14)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.32)).Children(func() {
						ui.Text(c, a.tr("工作树重绑提交中（只读）", "Worktree Rebind Pending (Read-Only)")).
							FontSize(10.5).Bold().TextColor(p.Warning).SingleLine()
					})
				} else if isLegacyWT && spec.CleanupState != ai.CleanupCleaned {
					ui.Row(c.Key("rt-badge-legacy-wt:"+rt.key)).Height(20).Padding(0, 7).Center().Shrink(0).Radius(4).
						Background(p.Warning.Alpha(0.14)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.32)).Children(func() {
						ui.Text(c, a.tr("历史只读工作树", "Legacy Read-Only Worktree")).
							FontSize(10.5).Bold().TextColor(p.Warning).SingleLine()
					})
				} else if tempSnapVerified {
					ui.Row(c.Key("rt-badge-snap:"+rt.key)).Height(20).Padding(0, 7).Center().Shrink(0).Radius(4).
						Background(p.Warning.Alpha(0.14)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.32)).Children(func() {
						ui.Text(c, a.tr("临时快照已验证（缓冲尚未落盘）", "Temp snapshot verified (buffers unsaved)")).
							FontSize(10.5).Bold().TextColor(p.Warning).SingleLine()
					})
				} else if wtUnintegratedPassed {
					ui.Row(c.Key("rt-badge-unintegrated:"+rt.key)).Height(20).Padding(0, 7).Center().Shrink(0).Radius(4).
						Background(p.Warning.Alpha(0.14)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.32)).Children(func() {
						ui.Text(c, a.tr("工作树测试通过（未整合主仓基线）", "Worktree tests passed (base not integrated)")).
							FontSize(10.5).Bold().TextColor(p.Warning).SingleLine()
					})
				} else if diskVerified {
					ui.Row(c.Key("rt-badge-disk:"+rt.key)).Height(20).Padding(0, 7).Center().Shrink(0).Radius(4).
						Background(p.Success.Alpha(0.14)).BorderWidth(1).BorderColor(p.Success.Alpha(0.32)).Children(func() {
						ui.Text(c, a.tr("磁盘已验证", "Disk verified")).FontSize(10.5).Bold().TextColor(p.Success).SingleLine()
					})
				} else if spec.VerifyState == ai.VerifyStale {
					ui.Row(c.Key("rt-badge-stale:"+rt.key)).Height(20).Padding(0, 7).Center().Shrink(0).Radius(4).
						Background(p.Warning.Alpha(0.14)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.32)).Children(func() {
						ui.Text(c, a.tr("验证已过期", "Verify Stale")).FontSize(10.5).Bold().TextColor(p.Warning).SingleLine()
					})
				} else if spec.VerifyState == ai.VerifyFailed {
					ui.Row(c.Key("rt-badge-fail:"+rt.key)).Height(20).Padding(0, 7).Center().Shrink(0).Radius(4).
						Background(p.Error.Alpha(0.14)).BorderWidth(1).BorderColor(p.Error.Alpha(0.32)).Children(func() {
						ui.Text(c, a.tr("验证未通过", "Verify Failed")).FontSize(10.5).Bold().TextColor(p.Error).SingleLine()
					})
				}
			}

			// Primary actions strictly gated by AccessManage + CanVerify / CanDeleteWorktree.
			// Direct git merge is disabled in P1 (full commit+rebase+reverify merge queue is P2).
			if !isReadOnly {
				if canMerge {
					ui.Row(c.Key("rt-merge-hint:"+rt.key)).Height(24).Padding(0, 8).Center().Shrink(0).Radius(theme.RadiusRow).
						Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
						ui.Text(c, a.tr("分支已就绪（可在 Git 面板审阅提交后合并）", "Branch ready (review & merge in Git panel)")).
							FontSize(10.5).TextColor(p.TextMuted).SingleLine()
					})
				}
				if canVerify && !(spec.Location == ai.LocationLive && len(dirtyLive) > 0) {
					lbl := a.tr("运行验证", "Verify")
					if rt.verifying {
						lbl = a.tr("验证中…", "Verifying…")
					}
					if wincPillBtn(c, p, "rt-verify-btn:"+rt.key, lbl, true) && !rt.verifying {
						a.runAgentDiskVerifyAsync(rt, spec)
					}
				}
				moreBtn = ui.Row(c.Key("rt-more-btn:"+rt.key)).Height(24).Padding(0, 8).Gap(3).Center().Shrink(0).
					Radius(theme.RadiusRow).Background(p.Hover).BorderWidth(1).BorderColor(p.Border).
					Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(a.tr("更多", "More"))
				if moreBtn.Hovered() {
					moreBtn.Background(p.CurrentFile)
				}
				moreBtn.Children(func() {
					ui.Text(c, a.tr("更多 ▾", "More ▾")).FontSize(11).TextColor(p.Text).SingleLine()
				})
				if moreBtn.Clicked() {
					rt.moreMenuOpen = !rt.moreMenuOpen
				}
			}
		})

		// Sub-tabs for Worktree targets ("diff" | "wt_files")
		if spec != nil && spec.Location == ai.LocationWorktree {
			ui.Row(c.Key("rt-subtabs:"+rt.key)).Height(34).FillWidth().Shrink(0).Padding(0, 14).Gap(8).
				AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				wincSegControl(c, p, "rt-subseg:"+rt.key, rt.subTab, []wincSegOption{
					{Value: "diff", Label: a.tr("变更差异", "Changes")},
					{Value: "wt_files", Label: a.tr("工作树文件", "Worktree Files")},
				}, func(v string) {
					rt.subTab = v
					if v == "wt_files" {
						a.ensureWorktreeFilesLoaded(rt)
					}
				})
				if rt.actionErr != "" {
					ui.Text(c, rt.actionErr).FontSize(11).TextColor(p.Error).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				}
			})
		} else if rt.actionErr != "" {
			ui.Row(c).FillWidth().Shrink(0).Padding(6, 14).Background(p.Error.Alpha(0.10)).Children(func() {
				ui.Text(c, rt.actionErr).FontSize(11).TextColor(p.Error).Wrap()
			})
		}

		// Pending Rebind Transaction Notice: target stays strictly read-only until committed or compensated.
		if hasPendingRebind && spec != nil && spec.CleanupState != ai.CleanupCleaned {
			ui.Row(c.Key("rt-pending-rebind-banner:"+rt.key)).FillWidth().Shrink(0).Padding(8, 14).Gap(8).AlignItems(ui.Center).
				Background(p.Warning.Alpha(0.10)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.30)).Children(func() {
				theme.DrawIcon(c, theme.IconAlert, 14, p.Warning)
				ui.Text(c, a.tr(
					"工作树重绑尚未完成提交，当前仅可只读查看（禁止发送、验证或删除工作树）。",
					"Worktree rebind transaction is pending commit; read-only view only (sending, verifying, and deleting are disabled).",
				)).FontSize(11.5).TextColor(p.Warning).Grow(1).MinWidth(0).Wrap()
			})
		}

		// Legacy Unstamped / Mismatched Worktree Banner: read-only until explicitly rebound.
		var wtPreviewGitDir, wtPreviewBranch, wtPreviewInst string
		var wtPreviewHasBranch bool
		isWTMismatch := false
		if spec != nil && spec.Location == ai.LocationWorktree && spec.CleanupState != ai.CleanupCleaned {
			wtPreviewGitDir, wtPreviewBranch, wtPreviewInst, wtPreviewHasBranch = readWorktreeIdentityPreview(spec.Workdir)
			if !isLegacyWT {
				if spec.Availability == ai.AvailIdentityMismatch {
					isWTMismatch = true
				} else if spec.Availability != ai.AvailMissing && strings.TrimSpace(spec.WorktreeInstanceID) != "" && nonEmptyFSPath(spec.Workdir) != "" {
					if _, statErr := os.Stat(filepath.Join(spec.Workdir, ".git")); statErr == nil {
						if wtPreviewInst != strings.TrimSpace(spec.WorktreeInstanceID) ||
							(nonEmptyFSPath(spec.WorktreeGitDir) != "" && wtPreviewGitDir != "" && !sameWorkspaceDir(wtPreviewGitDir, spec.WorktreeGitDir)) ||
							(wtPreviewHasBranch && strings.TrimSpace(spec.Branch) != "" && wtPreviewBranch != strings.TrimSpace(spec.Branch)) ||
							(spec.WorktreeDetached && wtPreviewBranch != "") ||
							(!spec.WorktreeDetached && strings.TrimSpace(spec.Branch) != "" && wtPreviewHasBranch && wtPreviewBranch == "") {
							isWTMismatch = true
						}
					}
				}
			}
		}
		if (isLegacyWT || isWTMismatch) && spec.CleanupState != ai.CleanupCleaned {
			ui.Row(c.Key("rt-legacy-wt-banner:"+rt.key)).FillWidth().Shrink(0).Padding(8, 14).Gap(10).AlignItems(ui.Center).
				Background(p.Warning.Alpha(0.10)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.30)).Children(func() {
				theme.DrawIcon(c, theme.IconAlert, 14, p.Warning)
				var bannerText string
				if isLegacyWT {
					bannerText = a.tr(
						"历史工作树目标缺少原实例标识，仅可只读查看（禁止验证或删除目录）。确认当前目录归属后可重绑。",
						"Legacy worktree target is missing its original instance ID and is read-only (cannot verify or delete directory). Confirm to rebind to the current worktree.",
					)
					if spec.Availability == ai.AvailMissing {
						bannerText = a.tr(
							"历史工作树目标缺少原实例标识且目录已缺失，仅可只读查看或清理任务元数据。",
							"Legacy worktree target is missing its original instance ID and directory; read-only viewing or metadata-only cleanup only.",
						)
					}
				} else {
					bannerText = a.tr(
						"当前目录的工作树实例或分支与原任务绑定不一致，仅可只读查看。确认当前目录归属后可重绑。",
						"Worktree instance or branch at this path no longer matches the original binding (read-only). Confirm to rebind to the current worktree.",
					)
				}
				ui.Column(c).Grow(1).MinWidth(0).Gap(3).Children(func() {
					ui.Text(c, bannerText).FontSize(11.5).TextColor(p.Warning).FillWidth().MinWidth(0).Wrap()
					if spec.Availability != ai.AvailMissing {
						var previewParts []string
						if wtPreviewHasBranch {
							if wtPreviewBranch != "" {
								previewParts = append(previewParts, a.tr("分支: ", "Branch: ")+wtPreviewBranch)
							} else {
								previewParts = append(previewParts, a.tr("分支: 分离 HEAD", "Branch: detached HEAD"))
							}
						}
						if wtPreviewInst != "" {
							previewParts = append(previewParts, a.tr("实例: ", "Instance: ")+wtPreviewInst)
						} else {
							previewParts = append(previewParts, a.tr("实例: 未登记（需先登记并核对）", "Instance: unstamped (stamp & verify first)"))
						}
						if wtPreviewGitDir != "" {
							previewParts = append(previewParts, "gitdir: "+wtPreviewGitDir)
						}
						if len(previewParts) > 0 {
							ui.Text(c, a.tr("当前工作树预览 · ", "Current worktree preview · ")+strings.Join(previewParts, " · ")).
								FontSize(10.5).TextColor(p.TextMuted).FillWidth().MinWidth(0).Wrap()
						}
					}
				})
				if !isReadOnly && spec.Availability != ai.AvailMissing {
					rebindBtnLabel := a.tr("确认重绑当前工作树", "Confirm Rebind Worktree")
					if wtPreviewInst == "" {
						rebindBtnLabel = a.tr("登记并刷新工作树预览", "Stamp & Refresh Worktree Preview")
					}
					if wincPillBtn(c, p, "rt-rebind-legacy-wt:"+rt.key, rebindBtnLabel, true) {
						pinRunID := strings.TrimSpace(rt.runID)
						if pinRunID == "" {
							pinRunID = strings.TrimSpace(spec.RunID)
						}
						pin := worktreeRebindPin{
							TargetID:           spec.TargetID,
							RunID:              pinRunID,
							SessionID:          effSessionID,
							Version:            spec.Version,
							HasVersionPin:      true,
							Workdir:            spec.Workdir,
							RepoRoot:           spec.RepoCanonicalID,
							ExpectedGitDir:     wtPreviewGitDir,
							ExpectedInstanceID: wtPreviewInst,
							ExpectedBranch:     wtPreviewBranch,
							HasBranchPin:       wtPreviewHasBranch,
							RequireInstancePin: true,
						}
						if err := a.rebindLegacyWorktreeTargetWithPin(pin); err != nil {
							rt.actionErr = err.Error()
						} else {
							rt.actionErr = ""
							rt.lastReport = nil
							rt.wtFilesLoaded = false
							if updated := a.appHub().Target(spec.TargetID); updated != nil {
								spec = updated
								rt.runID = updated.RunID
								rt.workdir = updated.Workdir
								rt.branch = updated.Branch
								if effSessionID == "" {
									effSessionID = strings.TrimSpace(updated.SessionID)
								}
								if base := updated.EffectiveDiffBaseSHA(); base != "" {
									rt.diffBaseSHA = base
								}
							}
							a.refreshAgentReviewContext(rt)
							a.ai.sessionsDirty.Store(true)
							a.notifyToast(a.tr("已重绑当前工作树", "Worktree Rebound"), rt.branch, "success")
						}
					}
				}
			})
		}

		// Pending Re-confirmation Prompts Banner: remains visible even AFTER
		// worktree rebind succeeds so isolated queued prompts (and their
		// attachments) are never silently lost or hidden.
		if mgr != nil && effSessionID != "" {
			if pendingRefs, _, _ := mgr.PendingReconfirmRefs(effSessionID); len(pendingRefs) > 0 {
				a.renderAgentPendingReconfirmBannerWithRefs(c, p, rt, mgr, effSessionID, pendingRefs, isReadOnly)
			}
		}

		// Live Unsaved Buffer Verification Banner (strictly gated by CanVerify!)
		if spec != nil && canVerify && spec.Location == ai.LocationLive && len(dirtyLive) > 0 {
			ui.Row(c.Key("rt-live-dirty-banner:"+rt.key)).FillWidth().Shrink(0).Padding(9, 14).Gap(10).AlignItems(ui.Center).
				Background(p.Warning.Alpha(0.09)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.28)).Children(func() {
				theme.DrawIcon(c, theme.IconAlert, 14, p.Warning)
				ui.Textf(c, a.tr("Live 工作区存在 %d 个未保存缓冲文件，请选择验证方式：", "%d unsaved editor buffer(s) in live workspace. Choose verification mode:"), len(dirtyLive)).
					FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).Wrap()
				if wincPillBtn(c, p, "rt-save-verify:"+rt.key, a.tr("保存后验证", "Save & Verify"), true) && !rt.verifying {
					a.saveDirtyAndVerifyLiveTarget(rt, spec, dirtyLive)
				}
				if wincPillBtn(c, p, "rt-snap-verify:"+rt.key, a.tr("基于临时快照验证", "Verify Temp Snapshot"), false) && !rt.verifying {
					a.runAgentTempSnapshotVerifyAsync(rt, spec)
				}
			})
		}

		// Worktree Unintegrated Base Banner: tests passed in worktree, but main
		// repo HEAD is not an ancestor (e.g. main advanced or history amended),
		// so merge remains blocked until integrated.
		if wtUnintegratedPassed {
			ui.Row(c.Key("rt-wt-unintegrated-banner:"+rt.key)).FillWidth().Shrink(0).Padding(7, 14).Gap(8).AlignItems(ui.Center).
				Background(p.Warning.Alpha(0.10)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.28)).Children(func() {
				theme.DrawIcon(c, theme.IconAlert, 13.5, p.Warning)
				ui.Text(c, a.tr("工作树测试已通过，但主仓当前 HEAD 不是工作树祖先（尚未整合），合入已阻止。", "Worktree tests passed, but repository main HEAD is not an ancestor (not integrated); merge is blocked.")).
					FontSize(11.5).TextColor(p.Warning).Grow(1).MinWidth(0).Wrap()
			})
		}

		// Test Report Summary Bar (when present)
		if rt.lastReport != nil {
			a.renderAgentTestReportBar(c, p, rt, spec, diskVerified, tempSnapVerified)
		}

		// Body: Queued view -> Worktree Files -> Diff Viewer (with delegation summary banner when present) -> Loading / Error -> Delegation Report -> Running Steps / Empty State
		ui.Column(c.Key("rt-body:" + rt.key)).Grow(1).MinHeight(0).FillWidth().Children(func() {
			if spec != nil && spec.ExecState == ai.ExecQueued {
				a.renderAgentQueuedBody(c, p, rt, spec, isReadOnly)
				return
			}
			if spec != nil && spec.Location == ai.LocationWorktree && rt.subTab == "wt_files" {
				a.renderAgentWorktreeFilesBody(c, p, rt)
				return
			}
			hasDiff := len(rt.diffFiles) > 0 || (spec != nil && len(spec.TouchedFiles) > 0)
			hasReport := len(rt.reportFindings) > 0 || strings.TrimSpace(rt.reportSummary) != ""
			if hasDiff {
				if hasReport {
					a.renderAgentDelegationSummaryBanner(c, p, rt)
				}
				a.renderAgentDiffBody(c, p, rt, spec)
				return
			}
			if hasReport {
				a.renderAgentDelegationReportBody(c, p, rt)
				return
			}
			if rt.diffLoading {
				ui.Column(c.Key("rt-diff-loading:" + rt.key)).Grow(1).FillWidth().Center().Padding(24).Gap(8).Children(func() {
					wincSpinner(c, 16, p.Accent)
					ui.Text(c, a.tr("正在加载变更差异…", "Loading changes…")).FontSize(12).TextColor(p.TextMuted)
				})
				return
			}
			if rt.diffErr != "" {
				ui.Column(c.Key("rt-diff-err:" + rt.key)).Grow(1).FillWidth().Center().Padding(24).Gap(8).Children(func() {
					theme.DrawIcon(c, theme.IconErrorCircle, 18, p.Error)
					ui.Text(c, rt.diffErr).FontSize(12).TextColor(p.Error).Wrap()
					if wincPillBtn(c, p, "rt-diff-retry:"+rt.key, a.tr("重试", "Retry"), false) {
						a.refreshAgentReviewContext(rt)
					}
				})
				return
			}
			a.renderAgentProgressOrEmptyBody(c, p, rt, spec)
		})
	})

	// "更多 ▾" popover anchored to header button (local Element within same build pass)
	if !isReadOnly && moreBtn.Valid() {
		a.renderAgentReviewMorePopover(c, p, rt, spec, canDeleteWT, moreBtn)
	}
}

func formatPendingReconfirmAttachments(atts []ai.ContextAttachment) string {
	parts := make([]string, 0, len(atts))
	for _, att := range atts {
		lbl := strings.TrimSpace(att.Label)
		path := nonEmptyFSPath(att.Path)
		if path == "" {
			path = nonEmptyFSPath(att.ImagePath)
		}
		switch {
		case lbl != "" && path != "" && lbl != path:
			parts = append(parts, fmt.Sprintf("%s (%s)", lbl, path))
		case path != "":
			parts = append(parts, path)
		case lbl != "":
			parts = append(parts, lbl)
		default:
			parts = append(parts, att.Kind)
		}
	}
	return strings.Join(parts, ", ")
}

func isHexCommitOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// readWorktreeIdentityPreview inspects a linked Git worktree directory without
// spawning subprocesses or mutating disk, returning its resolved gitdir,
// checked-out branch ("" with hasBranch=true when HEAD is detached), and
// stamped gode-wt-instance identifier if present.
func readWorktreeIdentityPreview(workdir string) (gitDir, branch, instanceID string, hasBranch bool) {
	dir := nonEmptyFSPath(workdir)
	if dir == "" {
		return "", "", "", false
	}
	raw, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return "", "", "", false
	}
	line := strings.TrimRight(string(raw), "\r\n")
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = line[:nl]
	}
	line = strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(strings.ToLower(line), "gitdir:") {
		return "", "", "", false
	}
	gd := strings.TrimLeft(line[len("gitdir:"):], " \t")
	if nonEmptyFSPath(gd) == "" {
		return "", "", "", false
	}
	if !filepath.IsAbs(gd) {
		gd = joinRawWorktreePath(dir, gd)
	}
	gitDir = canonicalAgentDir(gd)
	if headRaw, err := os.ReadFile(filepath.Join(gitDir, "HEAD")); err == nil {
		h := strings.TrimSpace(string(headRaw))
		if nl := strings.IndexAny(h, "\r\n"); nl >= 0 {
			h = strings.TrimSpace(h[:nl])
		}
		if strings.HasPrefix(h, "ref: refs/heads/") {
			branch = strings.TrimSpace(strings.TrimPrefix(h, "ref: refs/heads/"))
			hasBranch = true
		} else if isHexCommitOID(h) || strings.HasPrefix(h, "ref: ") {
			branch = ""
			hasBranch = true
		}
	}
	if instRaw, err := os.ReadFile(filepath.Join(gitDir, "gode-wt-instance")); err == nil {
		inst := strings.TrimSpace(string(instRaw))
		if nl := strings.IndexAny(inst, "\r\n"); nl >= 0 {
			inst = strings.TrimSpace(inst[:nl])
		}
		instanceID = inst
	}
	return gitDir, branch, instanceID, hasBranch
}

func (a *App) restorePendingReconfirmEntryToComposer(sessionID, repoRoot string, entry ai.QueuedPrompt, includeAttachments bool) bool {
	return a.restorePendingReconfirmEntryToComposerByKey(sessionID, repoRoot, a.reconfirmOriginKeyForEntry(nil, sessionID, entry), entry, includeAttachments)
}

func (a *App) restorePendingReconfirmEntryToComposerByKey(sessionID, repoRoot string, key ReconfirmKey, entry ai.QueuedPrompt, includeAttachments bool) bool {
	if a == nil || a.winClosed.Load() {
		return false
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return false
	}
	mgr := a.ai.mgr
	if mgr == nil {
		mgr = a.ai.mgrAtomic.Load()
	}
	action := ReconfirmActionFillText
	if includeAttachments {
		action = ReconfirmActionFillWithAttach
	}
	isActive := strings.TrimSpace(a.ai.activeID) == sid
	if isActive {
		doc := a.syncComposerDocFromFields(sid, nil)
		if doc == nil {
			return false
		}
		prepared := doc.Clone()
		if !prepareComposerDocForReconfirmAction(prepared, key, entry, action) {
			return false
		}
		a.ai.composerDoc = prepared
		a.syncFieldsFromComposerDoc(prepared)
		a.ai.show = true
		a.ai.focusComposerEnd = true
		return true
	}

	// Inactive session: prepare cloned draft BEFORE switching active session or
	// focus so any preparation failure leaves the current session untouched.
	var prepared *ComposerDocument
	if draft, ok := a.ai.drafts[sid]; ok && draft.doc != nil {
		curKey := a.currentComposerSessionKey(sid)
		if !composerDraftMatchesSessionKey(draft.doc.SessionKey, curKey) {
			return false
		}
		prepared = draft.doc.Clone()
	} else {
		prepared = NewComposerDocument(a.currentComposerSessionKey(sid))
		if ok {
			if draft.text != "" {
				prepared.Text = draft.text
			}
			if len(draft.attachments) > 0 {
				prepared.SyncAttachmentsFromSlice(draft.attachments)
			}
		} else if strings.TrimSpace(a.ai.activeID) == "" {
			if strings.TrimSpace(a.ai.input) != "" {
				prepared.Text = a.ai.input
			}
			if len(a.ai.attachments) > 0 {
				prepared.SyncAttachmentsFromSlice(a.ai.attachments)
			}
		}
	}
	if !prepareComposerDocForReconfirmAction(prepared, key, entry, action) {
		return false
	}
	if a.ai.drafts == nil {
		a.ai.drafts = make(map[string]chatDraft)
	}
	a.ai.drafts[sid] = chatDraft{
		text:        prepared.Text,
		attachments: prepared.LiveAttachments(),
		doc:         prepared,
	}
	if mgr != nil {
		_ = mgr.GetRuntime(repoRoot, sid)
	}
	a.selectAIConversation(sid)
	if strings.TrimSpace(a.ai.activeID) != sid {
		return false
	}
	a.ai.show = true
	a.ai.focusComposerEnd = true
	return true
}

func (a *App) renderAgentPendingReconfirmBanner(
	c *ui.Context,
	p theme.Palette,
	rt *agentReviewTab,
	mgr *ai.Manager,
	effSessionID string,
	entries []ai.QueuedPrompt,
	isReadOnly bool,
) {
	if len(entries) == 0 || mgr == nil {
		return
	}
	liveRefs, _, _ := mgr.PendingReconfirmRefs(effSessionID)
	aligned := alignPendingReconfirmRefs(liveRefs, entries)
	if len(aligned) == 0 {
		return
	}
	a.renderAgentPendingReconfirmBannerWithRefs(c, p, rt, mgr, effSessionID, aligned, isReadOnly)
}

func (a *App) renderAgentPendingReconfirmBannerWithRefs(
	c *ui.Context,
	p theme.Palette,
	rt *agentReviewTab,
	mgr *ai.Manager,
	effSessionID string,
	refs []ai.PendingReconfirmRef,
	isReadOnly bool,
) {
	if len(refs) == 0 || mgr == nil {
		return
	}
	var clickedRef ai.PendingReconfirmRef
	actionKind := ""

	ui.Column(c.Key("rt-pending-reconfirm-banner:"+rt.key)).FillWidth().Shrink(0).Padding(8, 14).Gap(6).
		Background(p.Warning.Alpha(0.08)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.30)).Children(func() {
		ui.Row(c).FillWidth().Shrink(0).Gap(6).AlignItems(ui.Center).Children(func() {
			theme.DrawIcon(c, theme.IconAlert, 13.5, p.Warning)
			ui.Textf(c, a.tr("待重新确认的旧指令 (%d)", "Pending Re-confirmation Prompts (%d)"), len(refs)).
				FontSize(11.5).Bold().TextColor(p.Warning).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		})
		for i, ref := range refs {
			capturedRef := ref.Clone()
			entry := capturedRef.Prompt
			verKey := fmt.Sprintf("%s:%d:%s:%d:%d:%d", rt.key, i, capturedRef.EntryID, capturedRef.OwnerSessionEpoch, capturedRef.ListRevision, capturedRef.EntryVersion)
			ui.Column(c.Key("rt-reconfirm-item:"+verKey)).FillWidth().Shrink(0).Padding(6, 8).Gap(4).Radius(theme.RadiusRow).
				Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
				if txt := strings.TrimSpace(entry.Text); txt != "" {
					ui.Text(c, txt).FontSize(11.5).TextColor(p.Text).FillWidth().MinWidth(0).Wrap()
				}
				if len(entry.Attachments) > 0 {
					ui.Text(c, a.tr("原附件: ", "Attachments: ")+formatPendingReconfirmAttachments(entry.Attachments)).
						FontSize(10.5).TextColor(p.TextMuted).FillWidth().MinWidth(0).Wrap()
					ui.Text(c, a.tr(
						"来自原工作树的附件不会自动附加，请确认或重新选择",
						"Attachments from the previous worktree are not auto-attached; confirm or re-select them.",
					)).FontSize(10.5).TextColor(p.Warning).FillWidth().MinWidth(0).Wrap()
				}
				if !isReadOnly {
					ui.Row(c.Key("rt-reconfirm-actions:" + verKey)).FillWidth().Shrink(0).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
						if wincPillBtn(c, p, "rt-reconfirm-restore:"+verKey, a.tr("恢复到输入框", "Restore to Input"), true) {
							clickedRef = capturedRef
							actionKind = "text"
						}
						if len(entry.Attachments) > 0 {
							if wincPillBtn(c, p, "rt-reconfirm-restore-att:"+verKey, a.tr("确认保留附件并恢复", "Confirm Attachments & Restore"), false) {
								clickedRef = capturedRef
								actionKind = "with_attachments"
							}
						}
						if wincPillBtn(c, p, "rt-reconfirm-discard:"+verKey, a.tr("丢弃", "Discard"), false) {
							clickedRef = capturedRef
							actionKind = "discard"
						}
					})
				}
			})
		}
	})

	if actionKind != "" {
		switch actionKind {
		case "text":
			_, _ = a.ResolvePendingRef(mgr, effSessionID, rt.repoRoot, clickedRef, ReconfirmActionFillText)
		case "with_attachments":
			_, _ = a.ResolvePendingRef(mgr, effSessionID, rt.repoRoot, clickedRef, ReconfirmActionFillWithAttach)
		case "discard":
			_, _ = a.ResolvePendingRef(mgr, effSessionID, rt.repoRoot, clickedRef, ReconfirmActionDiscard)
		}
	}
}

type engineDirtyInfo struct {
	abs string
	rel string
}

func (a *App) agentReviewStatusSubtitle(spec *ai.TargetSpec, diskVerified bool) string {
	if spec == nil {
		return ""
	}
	if spec.ExecState == ai.ExecQueued {
		return a.tr("排队中", "Queued")
	}
	if spec.ExecState.IsActive() {
		return a.tr("运行中", "Running")
	}
	if spec.LandState == ai.LandMerged {
		return a.tr("已合并", "Merged")
	}
	if spec.CleanupState == ai.CleanupCleaned {
		return a.tr("已清理", "Cleaned")
	}
	if ai.IsLegacyUnstampedWorktreeTarget(spec) {
		return a.tr("历史工作树（只读）", "Legacy worktree (read-only)")
	}
	if spec.VerifyState == ai.VerifyFailed {
		return a.tr("验证失败", "Verify Failed")
	}
	if spec.VerifyState == ai.VerifyStale {
		return a.tr("验证已过期", "Verify Stale")
	}
	if spec.Location == ai.LocationWorktree && spec.VerifyState == ai.VerifyPassed && (spec.BaseIntegrated == nil || !*spec.BaseIntegrated) {
		return a.tr("测试通过 · 未整合主仓基线", "Tests passed · Base not integrated")
	}
	if diskVerified {
		return a.tr("已验证", "Verified")
	}
	switch spec.ExecState {
	case ai.ExecFailed:
		return a.tr("失败", "Failed")
	case ai.ExecCanceled:
		return a.tr("已取消", "Canceled")
	case ai.ExecInterrupted:
		return a.tr("已中断", "Interrupted")
	default:
		return a.tr("已完成", "Completed")
	}
}

func (a *App) renderAgentReviewMorePopover(c *ui.Context, p theme.Palette, rt *agentReviewTab, spec *ai.TargetSpec, canDeleteWT bool, anchor ui.Element) {
	ui.PopoverBase(c, anchor, &rt.moreMenuOpen, func(panel ui.Element) {
		panel.AttachTo(anchor, ui.AnchorBottomRight, ui.AnchorTopRight).
			Margin(4, 0, 0, 0).Width(186).Padding(4).
			Radius(theme.RadiusBar).Background(p.PopupBg).
			BorderWidth(1).BorderColor(p.PopupBorder).Clip()
		ui.Column(c).FillWidth().Gap(2).Children(func() {
			rowBtn := func(key, label string, danger bool) bool {
				r := ui.Row(c.Key(key)).Height(28).FillWidth().Padding(0, 8).AlignItems(ui.Center).
					Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(label)
				if r.Hovered() {
					r.Background(p.Hover)
				}
				fg := p.Text
				if danger {
					fg = p.Error
				}
				r.Children(func() {
					ui.Text(c, label).FontSize(11.5).TextColor(fg).SingleLine()
				})
				return r.Clicked()
			}

			if rowBtn("rt-more-refresh:"+rt.key, a.tr("刷新状态", "Refresh Status"), false) {
				rt.moreMenuOpen = false
				rt.wtFilesLoaded = false
				rt.actionErr = ""
				if rt.targetID != "" {
					if latest := a.appHub().Target(rt.targetID); latest != nil {
						rt.runID = latest.RunID
						if base := latest.EffectiveDiffBaseSHA(); base != "" {
							rt.diffBaseSHA = base
						}
					}
				}
				a.refreshAgentReviewContext(rt)
			}
			if spec != nil && canDeleteWT {
				if rowBtn("rt-more-del-wt:"+rt.key, a.tr("删除工作树…", "Delete Worktree…"), true) {
					rt.moreMenuOpen = false
					a.openDeleteWorktreeModal(spec.TargetID)
				}
			}
		})
	})
}

func (a *App) renderAgentTestReportBar(c *ui.Context, p theme.Palette, rt *agentReviewTab, spec *ai.TargetSpec, diskVerified, tempSnapVerified bool) {
	rep := rt.lastReport
	if rep == nil {
		return
	}
	var col ui.Color
	var statusText string
	switch {
	case rep.HasFailure():
		col = p.Error
		statusText = fmt.Sprintf(a.tr("验证失败 · %d 失败 / %d 通过", "Failed · %d failed / %d passed"), rep.Failed, rep.Passed)
		if rep.BuildErr != "" {
			statusText = a.tr("编译失败: ", "Build error: ") + strings.TrimSpace(rep.BuildErr)
		}
	case rep.SnapshotIncomplete:
		col = p.Warning
		statusText = a.tr("快照不完整，不可作为验证通过依据", "Snapshot incomplete; cannot pass verification")
		if len(rep.SnapshotWarnings) > 0 {
			statusText += " · " + rep.SnapshotWarnings[0]
		}
	case rep.NoTests || !rep.PassedVerificationGate():
		col = p.Error
		statusText = a.tr("未执行有效测试", "No tests executed")
	case spec != nil && spec.VerifyState == ai.VerifyStale:
		col = p.Warning
		statusText = a.tr("验证期间内容已变化，结果已过期", "Content changed during verification; result is stale")
	case tempSnapVerified:
		col = p.Warning
		statusText = fmt.Sprintf(a.tr("临时快照已验证（缓冲尚未落盘）· %d 通过 / %d 跳过", "Temp snapshot verified (buffers unsaved) · %d passed / %d skipped"), rep.Passed, rep.Skipped)
	case spec != nil && spec.Location == ai.LocationWorktree && spec.VerifyState == ai.VerifyPassed && (spec.BaseIntegrated == nil || !*spec.BaseIntegrated):
		col = p.Warning
		statusText = fmt.Sprintf(a.tr("工作树测试已通过，但主仓 HEAD 不是祖先（尚未整合，暂不可合入）· %d 通过 / %d 跳过", "Worktree tests passed, but main HEAD is not an ancestor (not integrated; merge blocked) · %d passed / %d skipped"), rep.Passed, rep.Skipped)
	case diskVerified:
		col = p.Success
		statusText = fmt.Sprintf(a.tr("验证通过 · %d 通过 / %d 跳过", "Passed · %d passed / %d skipped"), rep.Passed, rep.Skipped)
	default:
		col = p.Warning
		statusText = fmt.Sprintf(a.tr("验证记录未生效 · %d 通过 / %d 跳过", "Verification not current · %d passed / %d skipped"), rep.Passed, rep.Skipped)
	}

	ui.Row(c.Key("rt-report-bar:"+rt.key)).FillWidth().Shrink(0).Padding(7, 14).Gap(8).AlignItems(ui.Center).
		Background(col.Alpha(0.10)).BorderWidth(0, 0, 1, 0).BorderColor(col.Alpha(0.26)).Children(func() {
		ui.Text(c, statusText).FontSize(11.5).Bold().TextColor(col).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
	})
}

func (a *App) renderAgentQueuedBody(c *ui.Context, p theme.Palette, rt *agentReviewTab, spec *ai.TargetSpec, isReadOnly bool) {
	sched := a.appHub().Scheduler()
	queue := sched.Queue(spec.Workdir)
	pos := slices.Index(queue, spec.TargetID) + 1
	holderID := sched.Holder(spec.Workdir)
	holderTitle := ""
	if holderID != "" {
		if h := a.appHub().Target(holderID); h != nil && h.Title != "" {
			holderTitle = h.Title
		}
	}

	ui.Column(c.Key("rt-queued-body:" + rt.key)).Grow(1).FillWidth().Center().Padding(28).Gap(10).Children(func() {
		theme.DrawIcon(c, theme.IconSchedule, 24, p.TextMuted)
		ui.Text(c, a.tr("正在 Live 工作区 FIFO 队列中等待", "Waiting in Live Workspace FIFO Queue")).
			FontSize(14).Bold().TextColor(p.Text)
		if pos > 0 {
			ui.Textf(c, a.tr("当前排队位置：第 %d 位", "Queue position: #%d"), pos).FontSize(12).TextColor(p.TextMuted)
		}
		if holderTitle != "" {
			ui.Textf(c, a.tr("当前占用工作区的任务：%s", "Current live writer: %s"), holderTitle).FontSize(11.5).TextColor(p.TextDim)
		}
		if !isReadOnly && !rt.actionBusy {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				if spec.Location == ai.LocationLive {
					if wincPillBtn(c, p, "rt-promote-wt:"+rt.key, a.tr("改用独立 Worktree 并行", "Promote to Isolated Worktree"), true) {
						a.promoteQueuedLiveReviewTab(rt, spec)
					}
				}
				if wincPillBtn(c, p, "rt-cancel-queued:"+rt.key, a.tr("取消排队", "Cancel Queued"), false) {
					a.cancelQueuedLiveTarget(rt, spec)
				}
			})
		}
	})
}

func (a *App) cancelQueuedLiveTarget(rt *agentReviewTab, spec *ai.TargetSpec) {
	if rt == nil || spec == nil {
		return
	}
	hub := a.appHub()
	cur := hub.Target(spec.TargetID)
	if cur == nil || cur.ExecState != ai.ExecQueued {
		rt.actionErr = a.tr("任务已开始执行或已结束，无法取消排队。", "Task is no longer queued.")
		return
	}
	if rt.runID != "" && cur.RunID != rt.runID {
		rt.actionErr = a.tr("当前审阅标签指向旧运行，请刷新标签后操作。", "This review tab points to a previous run; please refresh before acting.")
		return
	}
	expectedRunID := cur.RunID
	persistCancel := func() error {
		latest := hub.Target(spec.TargetID)
		if latest == nil || latest.RunID != expectedRunID || latest.ExecState != ai.ExecQueued {
			return fmt.Errorf("%w: target is no longer queued", ai.ErrVersionConflict)
		}
		prevVer := latest.Version
		latest.ExecState = ai.ExecCanceled
		latest.Version = prevVer + 1
		latest.UpdatedAt = time.Now()
		return hub.UpsertTargetCASRun(latest, expectedRunID, prevVer)
	}
	if cur.Location == ai.LocationLive {
		ok, err := hub.Scheduler().CancelQueuedAtomic(cur.Workdir, cur.TargetID, persistCancel)
		if err != nil {
			rt.actionErr = err.Error()
			return
		}
		if !ok {
			rt.actionErr = a.tr("任务已获得执行权或已取消。", "Task already acquired execution or was canceled.")
			return
		}
	} else {
		if err := persistCancel(); err != nil {
			rt.actionErr = err.Error()
			return
		}
	}
	rt.actionErr = ""
	a.notifyToast(a.tr("已取消排队任务", "Queued Task Canceled"), cur.Title, "info")
}

func (a *App) promoteQueuedLiveReviewTab(rt *agentReviewTab, spec *ai.TargetSpec) {
	if rt == nil || spec == nil || rt.actionBusy {
		return
	}
	hub := a.appHub()
	cur := hub.Target(spec.TargetID)
	if cur == nil || cur.Location != ai.LocationLive || cur.ExecState != ai.ExecQueued {
		a.notifyToast(
			a.tr("无需转为 Worktree", "Promotion Not Needed"),
			a.tr("任务已获得执行权或已取消，无需转为 Worktree", "Task already started or was canceled; no worktree promotion needed."),
			"info",
		)
		return
	}
	if rt.runID != "" && cur.RunID != rt.runID {
		rt.actionErr = a.tr("当前审阅标签指向旧运行，请刷新标签后操作。", "This review tab points to a previous run; please refresh before acting.")
		return
	}

	// Fast-check FIFO membership before creating any worktree on disk.
	if !slices.Contains(hub.Scheduler().Queue(cur.Workdir), cur.TargetID) {
		a.notifyToast(
			a.tr("无需转为 Worktree", "Promotion Not Needed"),
			a.tr("任务已获得执行权或已取消，无需转为 Worktree", "Task already started or was canceled; no worktree promotion needed."),
			"info",
		)
		return
	}

	expectedRunID := cur.RunID
	oldTargetID := cur.TargetID
	oldWorkdir := cur.Workdir
	repoRoot := nonEmptyFSPath(cur.RepoCanonicalID)
	if repoRoot == "" {
		repoRoot = nonEmptyFSPath(cur.Workdir)
	}
	branch, wtDir := makeAgentWorktreeBranchAndDir(repoRoot, cur.Title)
	bID, bKind, model := a.defaultAIBackendAndModel()
	if strings.TrimSpace(cur.Provider) != "" {
		bID = strings.TrimSpace(cur.Provider)
	}
	mode, approval := mapPermissionToSessionConfig(cur.Permission)
	mgr := a.ai.mgrAtomic.Load()
	isHeadless := a.isHeadless()

	type promoteOutcome struct {
		promotedNew  *ai.TargetSpec
		newSess      *ai.Session
		baseHeadSHA  string
		alreadyTaken bool
		err          error
	}

	cleanupUnusedWorktree := func(createdWT string) {
		if nonEmptyFSPath(createdWT) == "" {
			return
		}
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		r := git.NewRepo(repoRoot)
		_ = r.RemoveWorktree(cleanCtx, createdWT, false)
		if strings.TrimSpace(branch) != "" {
			_ = r.DeleteBranch(cleanCtx, branch)
		}
	}

	doPromoteAndLaunch := func(ctx context.Context) promoteOutcome {
		repo := git.NewRepo(repoRoot)
		if !gitIsRepoInDir(ctx, repoRoot) {
			return promoteOutcome{err: fmt.Errorf("directory %s is not a valid git repository", repoRoot)}
		}
		createdWT, wtErr := repo.CreateWorktreeWithOptions(ctx, git.CreateWorktreeOptions{
			DirPath: wtDir,
			Branch:  branch,
			Base:    "HEAD",
		})
		if wtErr != nil {
			return promoteOutcome{err: wtErr}
		}
		gitDir, instID, stampedBranch, idErr := ai.StampWorktreeInstanceID(createdWT, repoRoot)
		if idErr != nil {
			cleanupUnusedWorktree(createdWT)
			return promoteOutcome{err: idErr}
		}
		if stampedBranch != "" {
			branch = stampedBranch
		}
		branch = strings.TrimSpace(branch)
		worktreeDetached := branch == ""
		wtSt := gitStatusInDir(ctx, createdWT)
		baseHeadSHA := wtSt.HeadSHA
		if baseHeadSHA == "" {
			baseHeadSHA = gitStatusInDir(ctx, repoRoot).HeadSHA
		}

		var promotedNew *ai.TargetSpec
		entry, ok, commitErr := hub.Scheduler().PromoteQueuedAtomic(oldWorkdir, oldTargetID, func(e ai.LiveWriteEntry) error {
			latestOld := hub.Target(oldTargetID)
			if latestOld == nil || latestOld.RunID != expectedRunID || latestOld.ExecState != ai.ExecQueued {
				return fmt.Errorf("%w: target is no longer queued", ai.ErrVersionConflict)
			}
			canceledOld, pNew, err := ai.PromoteQueuedLiveToWorktreeWithBase(latestOld, createdWT, branch, baseHeadSHA)
			if err != nil {
				return err
			}
			pNew.WorktreeGitDir = gitDir
			pNew.WorktreeInstanceID = instID
			pNew.Branch = branch
			pNew.WorktreeDetached = worktreeDetached
			pNew.OriginBaseCommitSHA = baseHeadSHA
			pNew.BaseCommitSHA = baseHeadSHA
			if err := hub.UpsertTargetCASRun(canceledOld, latestOld.RunID, latestOld.Version); err != nil {
				return err
			}
			if err := hub.UpsertTargetCASRun(pNew, "", 0); err != nil {
				rollbackOld := canceledOld.Clone()
				rollbackOld.ExecState = ai.ExecQueued
				rollbackOld.Version = canceledOld.Version + 1
				rollbackOld.UpdatedAt = time.Now()
				_ = hub.UpsertTargetCASRun(rollbackOld, canceledOld.RunID, canceledOld.Version)
				return err
			}
			promotedNew = pNew
			return nil
		})
		if commitErr != nil {
			cleanupUnusedWorktree(createdWT)
			return promoteOutcome{err: commitErr}
		}
		if !ok || entry == nil || promotedNew == nil {
			cleanupUnusedWorktree(createdWT)
			return promoteOutcome{alreadyTaken: true}
		}

		// Allocate a brand-new bound Session for the promoted worktree (never reuse Live SessionID).
		newSess := ai.NewDraftSession(createdWT, bID, bKind, model, mode, approval)
		newSess.ID = promotedNew.SessionID
		newSess.Title = promotedNew.Title
		newSess.TargetID = promotedNew.TargetID
		newSess.BoundWorkdir = createdWT
		newSess.BoundRepoRoot = promotedNew.RepoCanonicalID
		newSess.BoundIsWorktree = true
		newSess.BoundWorktreeGitDir = gitDir
		newSess.BoundWorktreeInstanceID = instID
		newSess.BoundWorktreeBranch = branch
		newSess.BoundWorktreeDetached = worktreeDetached
		if promotedNew.Permission == ai.PermReadOnly {
			newSess.ForceReadOnly = true
			newSess.Mode = ai.ModeAsk
			newSess.Approval = ai.ApprovalReadOnly
		}
		if mgr != nil {
			mgr.PutSession(newSess)
		}

		// Launch promoted worktree execution directly from the worker goroutine
		// BEFORE postUI so closing the window / dropping postUI can NEVER orphan
		// the promoted worktree in ExecQueued!
		prompt := strings.TrimSpace(entry.Prompt)
		if prompt != "" && mgr != nil && (!isHeadless || mgr.Backend(bID) != nil) {
			a.launchExistingWorktreeTurnAsyncWithMgr(mgr, promotedNew, newSess, bID, prompt, baseHeadSHA, promotedNew.Branch, promotedNew.Workdir)
		}

		return promoteOutcome{
			promotedNew: promotedNew,
			newSess:     newSess,
			baseHeadSHA: baseHeadSHA,
		}
	}

	applyPromotedUI := func(out promoteOutcome) {
		rt.actionBusy = false
		if out.alreadyTaken {
			a.notifyToast(
				a.tr("无需转为 Worktree", "Promotion Not Needed"),
				a.tr("任务已获得执行权或已取消，无需转为 Worktree", "Task already started or was canceled; no worktree promotion needed."),
				"info",
			)
			return
		}
		if out.err != nil {
			rt.actionErr = out.err.Error()
			a.notifyToast(a.tr("转为 Worktree 失败", "Worktree Promotion Failed"), out.err.Error(), "error")
			return
		}
		promotedNew := out.promotedNew
		rt.key = "target:" + promotedNew.TargetID
		rt.targetID = promotedNew.TargetID
		rt.runID = promotedNew.RunID
		rt.sessionID = promotedNew.SessionID
		rt.workdir = promotedNew.Workdir
		rt.branch = promotedNew.Branch
		rt.repoBaseSHA = out.baseHeadSHA
		rt.diffBaseSHA = promotedNew.EffectiveDiffBaseSHA()
		rt.diffLoadSeq++
		rt.diffLoading = false
		rt.diffLoaded = false
		rt.diffFiles = nil
		rt.diffErr = ""
		rt.wtFilesLoaded = false
		rt.wtFiles = nil
		rt.lastReport = nil
		rt.selectedDiff = nil
		rt.selectedDiffFile = ""
		rt.selectedDiffErr = ""
		rt.selectedFile = ""
		rt.actionErr = ""
		a.agents.activeReviewKey = rt.key
		a.ai.sessionsDirty.Store(true)
	}

	if isHeadless {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		out := doPromoteAndLaunch(ctx)
		cancel()
		applyPromotedUI(out)
		return
	}

	rt.actionBusy = true
	rt.actionErr = ""
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	opKey := "promote:" + cur.TargetID
	opSeq := a.registerAgentOpCancel(opKey, cancel)
	go func() {
		defer a.clearAgentOpCancel(opKey, opSeq)
		defer cancel()
		out := doPromoteAndLaunch(ctx)
		a.postUI(func() {
			applyPromotedUI(out)
		})
	}()
}

func (a *App) renderAgentWorktreeFilesBody(c *ui.Context, p theme.Palette, rt *agentReviewTab) {
	a.ensureWorktreeFilesLoaded(rt)
	if rt.wtFilesLoading {
		ui.Column(c).Grow(1).FillWidth().Center().Gap(8).Children(func() {
			wincSpinner(c, 16, p.Accent)
			ui.Text(c, a.tr("正在读取工作树文件列表…", "Loading worktree files…")).FontSize(12).TextColor(p.TextMuted)
		})
		return
	}
	if rt.wtFilesErr != "" {
		ui.Column(c).Grow(1).FillWidth().Center().Padding(20).Children(func() {
			ui.Text(c, rt.wtFilesErr).FontSize(12).TextColor(p.Error).Wrap()
		})
		return
	}
	if len(rt.wtFiles) == 0 {
		ui.Column(c).Grow(1).FillWidth().Center().Padding(20).Children(func() {
			ui.Text(c, a.tr("工作树中暂无可浏览文件", "No files found in worktree")).FontSize(12).TextColor(p.TextMuted)
		})
		return
	}
	ui.Column(c).Grow(1).MinHeight(0).FillWidth().Children(func() {
		ui.Row(c).Height(28).FillWidth().Padding(0, 14).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, a.tr("点击任意文件以只读标签打开（不影响左侧项目文件树）", "Click any file to open as an isolated read-only tab (left file tree stays untouched)")).
				FontSize(11).TextColor(p.TextDim).SingleLine().Ellipsis("…")
		})
		ui.Scroll(c.Key("rt-wtfiles-scroll:" + rt.key)).TrackScroll(&rt.listScroll).Grow(1).MinHeight(0).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Padding(8, 12).Gap(2).Children(func() {
				for _, rel := range rt.wtFiles {
					relPath := rel
					row := ui.Row(c.Key("rt-wtfile:"+rt.key+":"+relPath)).Height(26).FillWidth().Padding(0, 8).Gap(6).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
					if row.Hovered() {
						row.Background(p.Hover)
					}
					row.Children(func() {
						theme.DrawFileIcon(c, filepath.Base(relPath), p)
						ui.Text(c, relPath).FontSize(12).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						ui.Text(c, a.tr("只读", "Read-only")).FontSize(10).TextColor(p.TextDim).Shrink(0)
					})
					if row.Clicked() {
						a.openWorktreeReadOnlyFile(filepath.Join(rt.workdir, filepath.FromSlash(relPath)))
					}
				}
			})
		})
	})
}

// renderAgentDelegationSummaryBanner displays a compact structured summary banner
// above the Diff view when a write delegation produced both a report and file diffs.
func (a *App) renderAgentDelegationSummaryBanner(c *ui.Context, p theme.Palette, rt *agentReviewTab) {
	ui.Column(c.Key("rt-delegation-summary-banner:"+rt.key)).FillWidth().Shrink(0).Padding(8, 14).Gap(6).
		Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		if strings.TrimSpace(rt.reportSummary) != "" {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Start).Children(func() {
				ui.Text(c, a.tr("执行摘要", "Summary")).FontSize(10.5).Bold().TextColor(p.TextMuted).Shrink(0)
				ui.Text(c, strings.TrimSpace(rt.reportSummary)).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).Wrap()
			})
		}
		if len(rt.reportFindings) > 0 {
			ui.Row(c).FillWidth().Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
				ui.Textf(c, a.tr("发现 (%d):", "Findings (%d):"), len(rt.reportFindings)).FontSize(10.5).Bold().TextColor(p.TextDim).Shrink(0)
				for i, f := range rt.reportFindings {
					finding := f
					lbl := strings.TrimSpace(finding.Detail)
					if finding.File != "" {
						loc := finding.File
						if finding.Line > 0 {
							loc = fmt.Sprintf("%s:%d", finding.File, finding.Line)
						}
						if lbl != "" {
							lbl = loc + " · " + lbl
						} else {
							lbl = loc
						}
					}
					if lbl == "" {
						continue
					}
					chip := ui.Row(c.Key(fmt.Sprintf("rt-banner-finding-%s-%d", rt.key, i))).Height(20).Padding(0, 6).
						AlignItems(ui.Center).Radius(4).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).
						Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(lbl)
					chip.Children(func() {
						ui.Text(c, lbl).FontSize(10.5).TextColor(p.Accent).MaxWidth(260).SingleLine().Ellipsis("…")
					})
					if chip.Clicked() && finding.File != "" {
						base := rt.workdir
						if base == "" {
							base = rt.repoRoot
						}
						abs := finding.File
						if !filepath.IsAbs(abs) && base != "" {
							abs = filepath.Join(base, filepath.FromSlash(finding.File))
						}
						line := finding.Line
						if line < 1 {
							line = 1
						}
						a.agents.activeReviewKey = ""
						a.navigateTo(abs, line, 1)
					}
				}
			})
		}
	})
}

func (a *App) renderAgentDelegationReportBody(c *ui.Context, p theme.Palette, rt *agentReviewTab) {
	ui.Scroll(c.Key("rt-report-scroll:" + rt.key)).TrackScroll(&rt.scroll).Grow(1).MinHeight(0).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Padding(16, 18).Gap(14).Children(func() {
			if strings.TrimSpace(rt.reportSummary) != "" {
				ui.Column(c).FillWidth().Padding(12, 14).Gap(6).Radius(theme.RadiusBar).
					Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
					ui.Text(c, a.tr("执行摘要", "Summary")).FontSize(11).Bold().TextColor(p.TextMuted)
					ui.Text(c, rt.reportSummary).FontSize(12.5).TextColor(p.Text).LineHeight(1.45).Wrap()
				})
			}

			if len(rt.reportFindings) > 0 {
				ui.Column(c).FillWidth().Gap(8).Children(func() {
					ui.Textf(c, a.tr("结构化发现 (%d)", "Structured Findings (%d)"), len(rt.reportFindings)).
						FontSize(11.5).Bold().TextColor(p.TextMuted)
					for i, f := range rt.reportFindings {
						finding := f
						sev := strings.ToLower(strings.TrimSpace(finding.Severity))
						sevCol := p.Accent
						switch sev {
						case "error", "high", "critical":
							sevCol = p.Error
						case "warning", "medium":
							sevCol = p.Warning
						case "info", "low":
							sevCol = p.TextMuted
						}
						ui.Column(c.Key(fmt.Sprintf("rt-finding-%s-%d", rt.key, i))).FillWidth().Padding(10, 12).Gap(5).
							Radius(theme.RadiusRow).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
							ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
								if finding.Severity != "" {
									ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(sevCol.Alpha(0.14)).Children(func() {
										ui.Text(c, strings.ToUpper(finding.Severity)).FontSize(9.5).Bold().TextColor(sevCol).SingleLine()
									})
								}
								if finding.File != "" {
									locLabel := finding.File
									if finding.Line > 0 {
										locLabel = fmt.Sprintf("%s:%d", finding.File, finding.Line)
									}
									link := ui.Row(c.Key(fmt.Sprintf("rt-finding-link-%s-%d", rt.key, i))).Height(20).Padding(0, 6).
										AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(locLabel)
									if link.Hovered() {
										link.Background(p.Accent.Alpha(0.12))
									}
									link.Children(func() {
										ui.Text(c, locLabel).FontSize(11.5).TextColor(p.Accent).SingleLine()
									})
									if link.Clicked() {
										base := rt.workdir
										if base == "" {
											base = rt.repoRoot
										}
										abs := finding.File
										if !filepath.IsAbs(abs) && base != "" {
											abs = filepath.Join(base, filepath.FromSlash(finding.File))
										}
										line := finding.Line
										if line < 1 {
											line = 1
										}
										a.agents.activeReviewKey = ""
										a.navigateTo(abs, line, 1)
									}
								}
							})
							if finding.Detail != "" {
								ui.Text(c, finding.Detail).FontSize(12).TextColor(p.Text).LineHeight(1.4).Wrap()
							}
						})
					}
				})
			}
		})
	})
}

func (a *App) renderAgentDiffBody(c *ui.Context, p theme.Palette, rt *agentReviewTab, spec *ai.TargetSpec) {
	fileList := make([]string, 0, len(rt.diffFiles))
	seen := map[string]bool{}
	for _, f := range rt.diffFiles {
		if !seen[f.RelPath] {
			seen[f.RelPath] = true
			fileList = append(fileList, f.RelPath)
		}
	}
	if spec != nil {
		for _, rel := range spec.TouchedFiles {
			rel = filepath.ToSlash(strings.TrimSpace(rel))
			if rel != "" && !seen[rel] {
				seen[rel] = true
				fileList = append(fileList, rel)
			}
		}
	}
	if rt.selectedFile == "" && len(fileList) > 0 {
		rt.selectedFile = fileList[0]
		a.loadAgentReviewSelectedFileDiff(rt, rt.selectedFile)
	}

	ui.Row(c.Key("rt-diff-split:" + rt.key)).Grow(1).MinHeight(0).FillWidth().Children(func() {
		// Left changed-files list
		ui.Column(c).Width(200).Shrink(0).FillHeight().BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Children(func() {
			ui.Row(c).Height(28).FillWidth().Padding(0, 10).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Textf(c, a.tr("变更文件 (%d)", "Changed Files (%d)"), len(fileList)).
					FontSize(10.5).Bold().TextColor(p.TextDim).SingleLine()
			})
			ui.Scroll(c.Key("rt-diff-files:" + rt.key)).TrackScroll(&rt.listScroll).Grow(1).MinHeight(0).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Padding(4).Gap(1).Children(func() {
					for _, rel := range fileList {
						rPath := rel
						sel := rt.selectedFile == rPath
						row := ui.Row(c.Key("rt-dfile:"+rt.key+":"+rPath)).Height(26).FillWidth().Padding(0, 8).Gap(6).
							AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
						if sel {
							row.Background(p.CurrentFile)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							theme.DrawFileIcon(c, filepath.Base(rPath), p)
							ui.Text(c, rPath).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						})
						if row.Clicked() {
							a.loadAgentReviewSelectedFileDiff(rt, rPath)
						}
					}
				})
			})
		})

		// Right unified diff preview (explicit isolated workdir context)
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().Children(func() {
			if rt.selectedDiffLoad {
				ui.Column(c).Grow(1).FillWidth().Center().Gap(6).Children(func() {
					wincSpinner(c, 15, p.Accent)
					ui.Text(c, a.tr("正在加载差异…", "Loading diff…")).FontSize(11.5).TextColor(p.TextMuted)
				})
				return
			}
			if rt.selectedDiffErr != "" {
				ui.Column(c).Grow(1).FillWidth().Center().Padding(20).Gap(8).Children(func() {
					theme.DrawIcon(c, theme.IconErrorCircle, 16, p.Error)
					ui.Text(c, rt.selectedDiffErr).FontSize(11.5).TextColor(p.Error).Wrap()
					if wincPillBtn(c, p, "rt-seldiff-retry:"+rt.key, a.tr("重试", "Retry"), false) {
						a.loadAgentReviewSelectedFileDiff(rt, rt.selectedFile)
					}
				})
				return
			}
			if rt.selectedDiff != nil && rt.selectedDiff.Binary {
				ui.Column(c).Grow(1).FillWidth().Center().Padding(20).Gap(4).Children(func() {
					ui.Text(c, rt.selectedFile).FontSize(12).Bold().TextColor(p.Text)
					ui.Text(c, a.tr("二进制文件变更", "Binary file changed")).FontSize(11.5).TextColor(p.TextDim)
				})
				return
			}
			if rt.selectedDiff == nil || len(rt.selectedDiff.Hunks) == 0 {
				ui.Column(c).Grow(1).FillWidth().Center().Padding(20).Gap(4).Children(func() {
					ui.Text(c, rt.selectedFile).FontSize(12).Bold().TextColor(p.Text)
					ui.Text(c, a.tr("当前文件无差异 hunk", "No diff hunks for this file")).FontSize(11.5).TextColor(p.TextDim)
				})
				return
			}
			ui.Scroll(c.Key("rt-diff-content:" + rt.key)).TrackScroll(&rt.diffScroll).Grow(1).MinHeight(0).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Padding(10, 14).Gap(8).Children(func() {
					for hi, hunk := range rt.selectedDiff.Hunks {
						ui.Column(c.Key(fmt.Sprintf("rt-hunk-%s-%d", rt.key, hi))).FillWidth().Radius(theme.RadiusRow).
							BorderWidth(1).BorderColor(p.Border).Clip().Children(func() {
							if hunk.Header != "" {
								ui.Row(c).FillWidth().Padding(4, 10).Background(p.GroupBg).Children(func() {
									ui.Text(c, hunk.Header).Font("monospace").FontSize(11).TextColor(p.TextDim).SingleLine().Ellipsis("…")
								})
							}
							renderLine := func(prefix, text string, bg, fg ui.Color) {
								r := ui.Row(c).FillWidth().Padding(1, 10).Gap(6)
								if bg.A > 0 {
									r.Background(bg)
								}
								r.Children(func() {
									ui.Text(c, prefix).Font("monospace").FontSize(11.5).TextColor(fg).Shrink(0)
									ui.Text(c, text).Font("monospace").FontSize(11.5).TextColor(fg).Grow(1).MinWidth(0).SingleLine()
								})
							}
							for _, l := range hunk.CtxBefore {
								renderLine(" ", l.Text, ui.Transparent, p.TextMuted)
							}
							for _, l := range hunk.LeftLines {
								renderLine("-", l.Text, p.GitDel.Alpha(0.14), p.GitDel)
							}
							for _, l := range hunk.RightLines {
								renderLine("+", l.Text, p.GitAdd.Alpha(0.14), p.GitAdd)
							}
							for _, l := range hunk.CtxAfter {
								renderLine(" ", l.Text, ui.Transparent, p.TextMuted)
							}
						})
					}
				})
			})
		})
	})
}

func (a *App) renderAgentProgressOrEmptyBody(c *ui.Context, p theme.Palette, rt *agentReviewTab, spec *ai.TargetSpec) {
	var steps []ai.PlanStep
	running := spec != nil && spec.ExecState.IsActive()
	if rt.sessionID != "" && a.ai.mgr != nil {
		if snap, isRun, _, ok := a.ai.mgr.SnapshotSession(rt.sessionID); ok {
			if isRun {
				running = true
			}
			steps = snap.PlanSteps
			if len(steps) == 0 {
				for i := len(snap.Messages) - 1; i >= 0; i-- {
					if len(snap.Messages[i].PlanSteps) > 0 {
						steps = snap.Messages[i].PlanSteps
						break
					}
				}
			}
		}
	}

	ui.Scroll(c.Key("rt-steps-scroll:" + rt.key)).TrackScroll(&rt.scroll).Grow(1).MinHeight(0).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Padding(20, 24).Gap(12).Children(func() {
			if len(steps) > 0 {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					if running {
						wincSpinner(c, 13, p.Accent)
					}
					ui.Text(c, a.tr("执行步骤", "Execution Steps")).FontSize(12.5).Bold().TextColor(p.Text)
				})
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					for i, st := range steps {
						ui.Row(c.Key(fmt.Sprintf("rt-step-%s-%d", rt.key, i))).FillWidth().Padding(7, 10).Gap(8).
							AlignItems(ui.Center).Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
							switch strings.ToLower(strings.TrimSpace(st.Status)) {
							case "done", "completed":
								theme.DrawIcon(c, theme.IconCheck, 12, p.Success)
							case "in_progress", "running":
								wincSpinner(c, 11, p.Accent)
							case "failed", "error":
								theme.DrawIcon(c, theme.IconErrorCircle, 12, p.Error)
							default:
								ui.Box(c).Width(8).Height(8).Radius(4).BorderWidth(1.5).BorderColor(p.TextDim)
							}
							ui.Text(c, st.Title).FontSize(12).TextColor(p.Text).Grow(1).MinWidth(0).Wrap()
						})
					}
				})
				return
			}

			ui.Column(c).FillWidth().Padding(32, 16).Center().Gap(8).Children(func() {
				if running {
					wincSpinner(c, 18, p.Accent)
					ui.Text(c, a.tr("任务正在执行中，暂未产生文件差异", "Task is running; no file changes yet")).
						FontSize(12.5).Bold().TextColor(p.Text)
				} else if rt.diffLoading || (!rt.diffLoaded && rt.diffErr == "") {
					wincSpinner(c, 16, p.Accent)
					ui.Text(c, a.tr("正在加载变更差异…", "Loading changes…")).
						FontSize(12.5).Bold().TextColor(p.TextMuted)
				} else if rt.diffErr != "" {
					theme.DrawIcon(c, theme.IconErrorCircle, 18, p.Error)
					ui.Text(c, rt.diffErr).FontSize(12).TextColor(p.Error).Wrap()
					if wincPillBtn(c, p, "rt-empty-diff-retry:"+rt.key, a.tr("重试", "Retry"), false) {
						a.refreshAgentReviewContext(rt)
					}
				} else if rt.diffLoaded && rt.diffErr == "" && len(rt.diffFiles) == 0 {
					theme.DrawIcon(c, theme.IconCheck, 20, p.Success)
					ui.Text(c, a.tr("当前无未合并的文件变更", "No file changes to review")).
						FontSize(12.5).Bold().TextColor(p.Text)
				}
				ui.Text(c, a.tr("可在右侧 AI 对话中查看完整过程或继续追问。", "Inspect the full transcript or follow up in the Right AI panel.")).
					FontSize(11.5).TextColor(p.TextDim)
			})
		})
	})
}

// parseVerifyCommand delegates to gotools.ParseGoTestCommand for compatibility
// with callers and unit tests validating Go test commands.
func parseVerifyCommand(cmd string) (pkgs []string, race bool, err error) {
	_, pkgs, race, err = gotools.ParseGoTestCommand(cmd)
	return pkgs, race, err
}

// armExitedVerifyOpReclaim installs a self-unsubscribing Hub watcher for a
// single (targetID, runID, opID) whose final Hub persistence failed. As soon as
// Hub persistence succeeds again, it reclaims the stuck VerifyVerifying op via
// strict RunID+Version CAS without ever disturbing any newer run or verify op.
func armExitedVerifyOpReclaim(hub *ai.Hub, targetID, runID, opID string) {
	tid := strings.TrimSpace(targetID)
	rid := strings.TrimSpace(runID)
	oid := strings.TrimSpace(opID)
	if hub == nil || tid == "" || oid == "" {
		return
	}
	var (
		mu      sync.Mutex
		done    bool
		running bool
		pending bool
		unsubFn func()
	)
	tryReclaim := func() {
		mu.Lock()
		if done {
			mu.Unlock()
			return
		}
		if running {
			pending = true
			mu.Unlock()
			return
		}
		running = true
		mu.Unlock()

		for {
			reclaimed := reclaimExitedVerifyOp(hub, tid)
			finished := reclaimed == nil ||
				(rid != "" && reclaimed.RunID != rid) ||
				reclaimed.VerifyState != ai.VerifyVerifying ||
				strings.TrimSpace(reclaimed.ActiveVerifyOpID) != oid
			if finished {
				clearExitedVerifyOpIfRun(tid, rid, oid)
			}

			mu.Lock()
			if finished {
				pending = false
				running = false
				var unsub func()
				if !done {
					done = true
					unsub = unsubFn
					unsubFn = nil
				}
				mu.Unlock()
				if unsub != nil {
					unsub()
				}
				return
			}
			if !pending {
				running = false
				mu.Unlock()
				return
			}
			pending = false
			mu.Unlock()
		}
	}
	unsub := hub.Subscribe(tryReclaim)
	mu.Lock()
	if done {
		mu.Unlock()
		unsub()
		return
	}
	unsubFn = unsub
	mu.Unlock()
	if latest := hub.Target(tid); latest == nil ||
		(rid != "" && latest.RunID != rid) ||
		latest.VerifyState != ai.VerifyVerifying ||
		strings.TrimSpace(latest.ActiveVerifyOpID) != oid {
		tryReclaim()
	}
}

func (a *App) saveDirtyAndVerifyLiveTarget(rt *agentReviewTab, spec *ai.TargetSpec, dirty []engineDirtyInfo) {
	if a.eng == nil || rt == nil || spec == nil {
		return
	}
	hub := a.appHub()
	cur := reclaimExitedVerifyOp(hub, spec.TargetID)
	if cur == nil {
		return
	}
	if rt.runID != "" && cur.RunID != rt.runID {
		rt.actionErr = a.tr("当前审阅标签指向旧运行，请刷新标签后操作。", "This review tab points to a previous run; please refresh before verifying.")
		return
	}
	access := ai.EffectiveDeleteAccess(hub, cur, a.windowID())
	effSessionID := strings.TrimSpace(cur.SessionID)
	if effSessionID == "" {
		effSessionID = strings.TrimSpace(rt.sessionID)
	}
	mgr := a.ai.mgrAtomic.Load()
	sessionRunning := mgr != nil && effSessionID != "" && mgr.IsRunning(effSessionID)
	blockingReqs := a.blockingRequestsForSession(effSessionID)
	if !ai.CanVerifyWithRuntime(cur, access, sessionRunning, blockingReqs) {
		rt.actionErr = a.tr("当前任务状态或窗口权限不允许运行验证。", "Target state or window ownership does not allow verification.")
		return
	}
	for _, d := range dirty {
		if err := a.eng.SaveFile(context.Background(), d.abs); err != nil {
			rt.actionErr = err.Error()
			return
		}
	}
	a.runAgentDiskVerifyAsync(rt, cur)
}

func attachReviewExecIDWatches(ctx context.Context, id gitidentity.GitExecutionIdentity) context.Context {
	if !id.Active() {
		return ctx
	}
	idTargets := id.WatchTargets()
	if len(idTargets) == 0 {
		return ctx
	}
	var sharedVerifier func() error
	targets := make([]gotools.DirWatchTarget, 0, len(idTargets))
	for _, wt := range idTargets {
		if wt.Role == gitidentity.WatchRoleSharedReftable {
			if sharedVerifier == nil {
				sharedVerifier = id.NewSharedReftableVerifier()
			}
			targets = append(targets, gotools.DirWatchTarget{
				GitHeadPath:  wt.Path,
				Role:         gotools.WatchRoleSharedReftable,
				VerifyShared: sharedVerifier,
			})
			continue
		}
		targets = append(targets, gotools.DirWatchTarget{
			RawDir:      wt.RawDir,
			CanonDir:    wt.CanonDir,
			GitHeadPath: wt.Path,
			Role:        gotools.WatchRoleCritical,
		})
	}
	return gotools.WithTestDirWatchTargets(ctx, targets...)
}

func (a *App) runAgentDiskVerifyAsync(rt *agentReviewTab, spec *ai.TargetSpec) {
	a.runAgentVerifyAsync(rt, spec, ai.VerifyModeDisk)
}

func (a *App) runAgentTempSnapshotVerifyAsync(rt *agentReviewTab, spec *ai.TargetSpec) {
	a.runAgentVerifyAsync(rt, spec, ai.VerifyModeTempSnapshot)
}

func (a *App) runAgentVerifyAsync(rt *agentReviewTab, spec *ai.TargetSpec, mode string) {
	if rt == nil || spec == nil || rt.verifying {
		return
	}
	hub := a.appHub()
	cur := reclaimExitedVerifyOp(hub, spec.TargetID)
	if cur == nil {
		rt.actionErr = a.tr("目标任务已不存在。", "Target no longer exists.")
		return
	}
	if rt.runID != "" && cur.RunID != rt.runID {
		rt.actionErr = a.tr("当前审阅标签指向旧运行，请刷新标签后操作。", "This review tab points to a previous run; please refresh before verifying.")
		return
	}
	if ai.HasPendingRebindTx(cur) {
		rt.actionErr = a.tr(
			"工作树重绑尚未完成提交，当前仅可只读查看",
			"Worktree rebind transaction is pending commit; read-only view only.",
		)
		return
	}
	if ai.IsLegacyUnstampedWorktreeTarget(cur) {
		rt.actionErr = a.tr(
			"历史工作树目标缺少原实例标识，仅可只读查看，请确认重绑后再验证",
			"Legacy worktree target is missing its original instance ID and is read-only; please confirm rebind before verifying.",
		)
		return
	}
	winID := a.windowID()
	preRepoEpoch, preWorkdirEpoch := hub.TargetOwnershipEpochs(cur)
	access := ai.EffectiveDeleteAccess(hub, cur, winID)
	effSessionID := strings.TrimSpace(cur.SessionID)
	if effSessionID == "" {
		effSessionID = strings.TrimSpace(rt.sessionID)
	}
	mgr := a.ai.mgrAtomic.Load()
	sessionRunning := mgr != nil && effSessionID != "" && mgr.IsRunning(effSessionID)
	blockingReqs := a.blockingRequestsForSession(effSessionID)
	if !ai.CanVerifyWithRuntime(cur, access, sessionRunning, blockingReqs) {
		rt.actionErr = a.tr("当前任务状态或窗口权限不允许运行验证。", "Target state or window ownership does not allow verification.")
		return
	}
	if mode == ai.VerifyModeTempSnapshot && (cur.Location != ai.LocationLive || a.eng == nil) {
		rt.actionErr = a.tr("仅 Live 工作区支持基于临时快照验证。", "Temp snapshot verification is only supported for Live workspace targets.")
		return
	}

	userCmd := strings.TrimSpace(cur.VerifyCmd)
	if userCmd == "" {
		userCmd = "go test ./..."
	}
	extraFlags, pkgs, cmdRace, parseErr := gotools.ParseGoTestCommand(userCmd)
	if parseErr != nil {
		rt.actionErr = parseErr.Error()
		return
	}

	rawWorkdir := nonEmptyFSPath(cur.Workdir)
	if rawWorkdir == "" {
		rawWorkdir = nonEmptyFSPath(rt.workdir)
	}
	if rawWorkdir == "" {
		return
	}
	workdir := canonicalAgentDir(rawWorkdir)
	if workdir == "" {
		rt.actionErr = a.tr("目标工作目录无效，已中止验证。", "Target working directory is invalid; verification aborted.")
		return
	}
	rawRepoRoot := nonEmptyFSPath(cur.RepoCanonicalID)
	if rawRepoRoot == "" {
		rawRepoRoot = rawWorkdir
	}
	repoRoot := canonicalAgentDir(rawRepoRoot)
	if repoRoot == "" {
		repoRoot = workdir
	}
	isLive := cur.Location == ai.LocationLive
	isWorktree := cur.Location == ai.LocationWorktree
	eng := a.eng

	// Freeze live buffer versions BEFORE starting verification so any edit during
	// the test run is caught as drift.
	var preBufVers map[string]uint64
	var preDirty []string
	if isLive && eng != nil {
		preBufVers = eng.BufferVersionsInDir(workdir)
		for _, d := range eng.DirtyFilesInDir(workdir) {
			preDirty = append(preDirty, d.RelPath)
		}
		sort.Strings(preDirty)
	}

	// Atomically enter VerifyVerifying with a non-reusable VerifyOpID via strict RunID+Version CAS.
	// Register verifyCtx in the live verification op registry BEFORE publishing
	// VerifyVerifying so concurrent rollback checks always see exact worker liveness.
	preTargetID := cur.TargetID
	prevVer := cur.Version
	preRunID := cur.RunID
	myVerifyOpID := ai.NewVerifyOpID()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	verifyCtx, verifyCancel := context.WithCancel(ctx)
	registerLiveVerifyOpForRun(preTargetID, preRunID, myVerifyOpID, verifyCtx)

	verifyingSpec := cur.Clone()
	verifyingSpec.VerifyState = ai.VerifyVerifying
	verifyingSpec.ActiveVerifyOpID = myVerifyOpID
	verifyingSpec.Version = prevVer + 1
	verifyingSpec.UpdatedAt = time.Now()
	if err := hub.UpsertTargetCASRun(verifyingSpec, preRunID, prevVer); err != nil {
		unregisterLiveVerifyOp(preTargetID, myVerifyOpID)
		clearExitedVerifyOpIfRun(preTargetID, preRunID, myVerifyOpID)
		verifyCancel()
		cancel()
		rt.actionErr = a.tr("目标状态已并发更新，请重试验证: ", "Target state changed concurrently, please retry verification: ") + err.Error()
		return
	}

	ownershipEpochsUnchanged := func(latest *ai.TargetSpec) bool {
		if latest == nil {
			return false
		}
		curRepoEpoch, curWorkdirEpoch := hub.TargetOwnershipEpochs(latest)
		return curRepoEpoch == preRepoEpoch && curWorkdirEpoch == preWorkdirEpoch
	}

	// Subscribe the read-only Hub ownership/op watcher immediately after CAS so
	// any RunID rotation, invalidation, or ownership takeover cancels verifyCtx
	// synchronously (causing isLiveVerifyOpAlive to immediately report false).
	var unsubWatchOnce sync.Once
	rawUnsubWatch := hub.Subscribe(func() {
		if a.winClosed.Load() {
			verifyCancel()
			return
		}
		latest := hub.Target(preTargetID)
		if latest == nil || latest.RunID != preRunID || latest.VerifyState != ai.VerifyVerifying || latest.ActiveVerifyOpID != myVerifyOpID ||
			ai.HasPendingRebindTx(latest) ||
			!ownershipEpochsUnchanged(latest) ||
			ai.EffectiveDeleteAccess(hub, latest, winID) != ai.AccessManage {
			verifyCancel()
		}
	})
	unsubWatch := func() {
		unsubWatchOnce.Do(rawUnsubWatch)
	}

	if curAfterCAS := hub.Target(preTargetID); a.winClosed.Load() ||
		curAfterCAS == nil || curAfterCAS.RunID != preRunID || curAfterCAS.VerifyState != ai.VerifyVerifying || curAfterCAS.ActiveVerifyOpID != myVerifyOpID ||
		ai.HasPendingRebindTx(curAfterCAS) ||
		!ownershipEpochsUnchanged(curAfterCAS) ||
		ai.EffectiveDeleteAccess(hub, curAfterCAS, winID) != ai.AccessManage {
		unsubWatch()
		verifyCancel()
		markVerifyOpExited(preTargetID, preRunID, myVerifyOpID)
		cancel()
		reclaimed := false
		for attempt := 0; attempt < 3; attempt++ {
			latest := hub.Target(preTargetID)
			if latest == nil || latest.RunID != preRunID || latest.VerifyState != ai.VerifyVerifying || latest.ActiveVerifyOpID != myVerifyOpID {
				reclaimed = true
				break
			}
			latestVer := latest.Version
			latest.InvalidateVerification()
			latest.Version = latestVer + 1
			latest.UpdatedAt = time.Now()
			if casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer); casErr == nil {
				reclaimed = true
				break
			} else if !errors.Is(casErr, ai.ErrVersionConflict) {
				break
			}
		}
		if reclaimed {
			clearExitedVerifyOpIfRun(preTargetID, preRunID, myVerifyOpID)
		} else {
			armExitedVerifyOpReclaim(hub, preTargetID, preRunID, myVerifyOpID)
		}
		rt.actionErr = a.tr("窗口归属权或验证状态已变更，已中止验证。", "Window ownership or verification state changed; verification aborted.")
		return
	}

	originBaseCaptured := strings.TrimSpace(cur.EffectiveDiffBaseSHA())
	fallbackBaseSHA := cur.BaseCommitSHA
	fallbackHeadSHA := cur.HeadCommitSHA
	fallbackBranch := cur.Branch
	expectedWTGitDir := nonEmptyFSPath(cur.WorktreeGitDir)
	expectedWTInstID := strings.TrimSpace(cur.WorktreeInstanceID)
	expectedWTBranch := strings.TrimSpace(cur.Branch)
	expectedWTDetached := cur.WorktreeDetached

	rt.verifySeq++
	myVerifySeq := rt.verifySeq
	rt.verifying = true
	rt.activeVerifyOpID = myVerifyOpID
	rt.actionErr = ""
	a.registerActiveVerify(myVerifyOpID, preTargetID, workdir)

	opKey := "verify:" + myVerifyOpID
	opSeq := a.registerAgentOpCancel(opKey, cancel)

	go func() {
		defer a.unregisterActiveVerify(myVerifyOpID)
		defer a.clearAgentOpCancel(opKey, opSeq)
		defer cancel()
		defer unsubWatch()
		defer unregisterLiveVerifyOp(preTargetID, myVerifyOpID)
		defer verifyCancel()

		abortWorktreeIdentity := func(reason string) {
			staleRun := false
			persisted := false
			verifyCancel()
			markVerifyOpExited(preTargetID, preRunID, myVerifyOpID)
			for attempt := 0; attempt < 3; attempt++ {
				latest := hub.Target(preTargetID)
				if latest == nil || latest.RunID != preRunID || latest.VerifyState != ai.VerifyVerifying || latest.ActiveVerifyOpID != myVerifyOpID {
					staleRun = true
					break
				}
				latestVer := latest.Version
				latest.Availability = ai.AvailIdentityMismatch
				latest.InvalidateVerification()
				latest.Version = latestVer + 1
				latest.UpdatedAt = time.Now()
				if casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer); casErr == nil {
					persisted = true
					break
				} else if !errors.Is(casErr, ai.ErrVersionConflict) {
					break
				}
			}
			if staleRun || persisted {
				clearExitedVerifyOpIfRun(preTargetID, preRunID, myVerifyOpID)
			} else {
				armExitedVerifyOpReclaim(hub, preTargetID, preRunID, myVerifyOpID)
			}
			a.postUI(func() {
				if rt.verifySeq == myVerifySeq {
					rt.verifying = false
					if rt.activeVerifyOpID == myVerifyOpID {
						rt.activeVerifyOpID = ""
					}
				}
				if staleRun || rt.targetID != preTargetID || (rt.runID != "" && rt.runID != preRunID) {
					return
				}
				rt.actionErr = reason
			})
		}

		verifyOwnershipAndOpValid := func() bool {
			if a.winClosed.Load() {
				return false
			}
			latest := hub.Target(preTargetID)
			if latest == nil || latest.RunID != preRunID || latest.VerifyState != ai.VerifyVerifying || latest.ActiveVerifyOpID != myVerifyOpID || ai.HasPendingRebindTx(latest) {
				return false
			}
			if !ownershipEpochsUnchanged(latest) || ai.EffectiveDeleteAccess(hub, latest, winID) != ai.AccessManage {
				return false
			}
			return true
		}

		abortOwnershipOrStale := func(reason string) {
			staleRun := false
			persisted := false
			verifyCancel()
			markVerifyOpExited(preTargetID, preRunID, myVerifyOpID)
			for attempt := 0; attempt < 3; attempt++ {
				latest := hub.Target(preTargetID)
				if latest == nil || latest.RunID != preRunID || latest.VerifyState != ai.VerifyVerifying || latest.ActiveVerifyOpID != myVerifyOpID {
					staleRun = true
					break
				}
				latestVer := latest.Version
				latest.InvalidateVerification()
				latest.Version = latestVer + 1
				latest.UpdatedAt = time.Now()
				if casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer); casErr == nil {
					persisted = true
					break
				} else if !errors.Is(casErr, ai.ErrVersionConflict) {
					break
				}
			}
			if staleRun || persisted {
				clearExitedVerifyOpIfRun(preTargetID, preRunID, myVerifyOpID)
			} else {
				armExitedVerifyOpReclaim(hub, preTargetID, preRunID, myVerifyOpID)
			}
			a.postUI(func() {
				if rt.verifySeq == myVerifySeq {
					rt.verifying = false
					if rt.activeVerifyOpID == myVerifyOpID {
						rt.activeVerifyOpID = ""
					}
				}
				if staleRun || rt.targetID != preTargetID || (rt.runID != "" && rt.runID != preRunID) {
					return
				}
				rt.actionErr = reason
			})
		}

		if !verifyOwnershipAndOpValid() {
			abortOwnershipOrStale(a.tr("窗口归属权或验证状态已变更，已中止验证。", "Window ownership or verification state changed; verification aborted."))
			return
		}

		// 1. Freeze git refs (including live main repo base HEAD) & real content digest right before running tests.
		preProbeCtx, preProbeCancel := context.WithTimeout(verifyCtx, 10*time.Second)
		var actualPreBranch string
		if isWorktree {
			curPre := hub.Target(preTargetID)
			if ai.HasPendingRebindTx(curPre) {
				preProbeCancel()
				abortOwnershipOrStale(a.tr(
					"工作树重绑尚未完成提交，当前仅可只读查看",
					"Worktree rebind transaction is pending commit; read-only view only.",
				))
				return
			}
			if expectedWTInstID == "" || ai.IsLegacyUnstampedWorktreeTarget(curPre) {
				preProbeCancel()
				abortOwnershipOrStale(a.tr(
					"历史工作树目标缺少原实例标识，仅可只读查看，请确认重绑后再验证",
					"Legacy worktree target is missing its original instance ID and is read-only; please confirm rebind before verifying.",
				))
				return
			}
			var wtIDErr error
			_, _, actualPreBranch, wtIDErr = ai.VerifyWorktreeInstanceFull(workdir, repoRoot, expectedWTGitDir, expectedWTInstID, expectedWTBranch, expectedWTDetached)
			if wtIDErr != nil {
				preProbeCancel()
				abortWorktreeIdentity(a.tr("工作树身份校验失败，已中止验证: ", "Worktree identity verification failed; verification aborted: ") + wtIDErr.Error())
				return
			}
		}

		preRawWDInfo, preRawWDErr := os.Stat(rawWorkdir)
		preCanonWDInfo, preCanonWDErr := os.Stat(workdir)
		if preRawWDErr != nil || preCanonWDErr != nil || !preRawWDInfo.IsDir() || !preCanonWDInfo.IsDir() || !os.SameFile(preRawWDInfo, preCanonWDInfo) {
			preProbeCancel()
			abortOwnershipOrStale(a.tr("目标工作目录不存在或物理目录身份不一致，已中止验证。", "Target working directory is missing or physical directory identity mismatch; verification aborted."))
			return
		}
		var preRepoRootInfo os.FileInfo
		if repoRoot != "" {
			rawRepoInfo, rawRepoErr := os.Stat(rawRepoRoot)
			canonRepoInfo, canonRepoErr := os.Stat(repoRoot)
			if rawRepoErr != nil || canonRepoErr != nil || !rawRepoInfo.IsDir() || !canonRepoInfo.IsDir() || !os.SameFile(rawRepoInfo, canonRepoInfo) {
				preProbeCancel()
				abortOwnershipOrStale(a.tr("目标仓库物理目录身份不一致，已中止验证。", "Target repository physical directory identity mismatch; verification aborted."))
				return
			}
			preRepoRootInfo = canonRepoInfo
		}

		// Capture shared GitExecutionIdentity at StageExecute so detached HEAD
		// OID, branch/unborn state, worktree instance ID, and reftable watches
		// are preserved verbatim through test execution and post-test checks.
		preExecID, preExecErr := gitidentity.CaptureExecutionIdentity(rawWorkdir, gitidentity.StageExecution, isWorktree)
		if preExecErr != nil {
			preProbeCancel()
			if isWorktree {
				abortWorktreeIdentity(a.tr("工作树 Git 执行身份校验失败，已中止验证: ", "Worktree Git execution identity capture failed; verification aborted: ") + preExecErr.Error())
			} else {
				abortOwnershipOrStale(a.tr("目标 Git 执行身份校验失败，已中止验证: ", "Target Git execution identity capture failed; verification aborted: ") + preExecErr.Error())
			}
			return
		}

		preWtSt := gitStatusInDir(preProbeCtx, workdir)
		var preGitTop string
		if preWtSt.IsRepo {
			var okTop bool
			preGitTop, okTop = gitTopLevelRawInDir(preProbeCtx, workdir)
			if !okTop || !dirWithinOrSamePhysicalDir(preGitTop, workdir) {
				preProbeCancel()
				abortOwnershipOrStale(a.tr("验证目录与 Git 仓库物理目录身份不一致，已中止验证。", "Verification directory does not match Git repository physical identity; verification aborted."))
				return
			}
		}
		preHeadSHA := strings.TrimSpace(preWtSt.HeadSHA)
		if preHeadSHA == "" && preExecID.Active() && preExecID.HasGit() {
			preHeadSHA = strings.TrimSpace(preExecID.OID())
		}
		preBranch := strings.TrimSpace(preWtSt.Branch)
		if preBranch == "(detached)" {
			preBranch = ""
		}
		if isWorktree {
			if expectedWTDetached {
				preBranch = ""
				if !preExecID.IsDetached() || preExecID.OID() == "" || (preHeadSHA != "" && preExecID.OID() != preHeadSHA) {
					preProbeCancel()
					abortWorktreeIdentity(a.tr("工作树分离 HEAD 身份不一致，已中止验证。", "Worktree detached HEAD identity mismatch; verification aborted."))
					return
				}
			} else if preBranch == "" {
				preBranch = strings.TrimSpace(actualPreBranch)
			}
			// Fail closed for worktrees: NEVER backfill historical HeadCommitSHA or Branch.
			if !preWtSt.IsRepo || preHeadSHA == "" || (!expectedWTDetached && preBranch == "") {
				preProbeCancel()
				abortWorktreeIdentity(a.tr("工作树 Git 状态不可读或缺少有效 HEAD/分支，已中止验证。", "Worktree Git state is unreadable or missing valid HEAD/branch; verification aborted."))
				return
			}
		} else {
			if !preWtSt.IsRepo {
				if preHeadSHA == "" {
					preHeadSHA = fallbackHeadSHA
				}
				if preBranch == "" {
					preBranch = fallbackBranch
				}
			}
		}

		preMainHead := ""
		var preRepoGitTop string
		if repoRoot != "" {
			if baseSt := gitStatusInDir(preProbeCtx, repoRoot); baseSt.IsRepo && baseSt.HeadSHA != "" {
				var okBaseTop bool
				preRepoGitTop, okBaseTop = gitTopLevelRawInDir(preProbeCtx, repoRoot)
				if !okBaseTop || !dirWithinOrSamePhysicalDir(preRepoGitTop, repoRoot) {
					preProbeCancel()
					abortOwnershipOrStale(a.tr("主仓物理目录身份与 Git 仓库不一致，已中止验证。", "Repository root physical identity does not match Git top-level; verification aborted."))
					return
				}
				preMainHead = strings.TrimSpace(baseSt.HeadSHA)
			}
		}
		preBaseSHA := preMainHead
		if preBaseSHA == "" {
			preBaseSHA = fallbackBaseSHA
		}
		if preBaseSHA == "" {
			preBaseSHA = preHeadSHA
		}
		originBase := originBaseCaptured
		if originBase == "" {
			originBase = preBaseSHA
		}
		preDigest, preDigestIncomplete := computeChangesDigestWithStatusChecked(preProbeCtx, workdir, nil, preWtSt)
		preProbeCancel()

		// 2. Final pre-launch dual-root ownership + epoch + op + physical
		// directory identity check before starting go test so any takeover,
		// rotation, or symlink retargeting during pre-probe aborts cleanly.
		if !verifyOwnershipAndOpValid() {
			unsubWatch()
			abortOwnershipOrStale(a.tr("窗口归属权或验证状态已变更，已中止验证。", "Window ownership or verification state changed; verification aborted."))
			return
		}
		if curWDInfo, curWDErr := os.Stat(workdir); curWDErr != nil || !curWDInfo.IsDir() || !os.SameFile(preCanonWDInfo, curWDInfo) {
			unsubWatch()
			abortOwnershipOrStale(a.tr("验证启动前目标物理目录已变更，已中止验证。", "Target physical directory changed before running tests; verification aborted."))
			return
		}
		if curRawInfo, curRawErr := os.Stat(rawWorkdir); curRawErr != nil || !curRawInfo.IsDir() || !os.SameFile(preCanonWDInfo, curRawInfo) {
			unsubWatch()
			abortOwnershipOrStale(a.tr("验证启动前目标路径指向已变更，已中止验证。", "Target path resolved to a different directory before running tests; verification aborted."))
			return
		}
		if preExecID.Active() {
			if preVerifyErr := preExecID.Verify(); preVerifyErr != nil {
				unsubWatch()
				abortOwnershipOrStale(a.tr("验证启动前目标 Git 执行身份已变更，已中止验证: ", "Target Git execution identity changed before running tests; verification aborted: ") + preVerifyErr.Error())
				return
			}
		}

		// Execute the exact validated verification command (preserving all allowlisted flags)
		// while propagating the frozen GitExecutionIdentity (including detached HEAD OID
		// and tiered reftable/critical watch targets).
		runTestCtx := verifyCtx
		if preExecID.Active() {
			runTestCtx = engine.WithTestDirExecutionIdentity(runTestCtx, preExecID)
		}
		var (
			rep *gotools.TestReport
			err error
		)
		switch {
		case mode == ai.VerifyModeTempSnapshot:
			rep, err = eng.RunTestsWithTempSnapshotCommand(runTestCtx, workdir, userCmd, false)
		case isLive && eng != nil:
			rep, err = eng.RunTestsInRootCommand(runTestCtx, workdir, userCmd, false)
		default:
			wtTestCtx := verifyCtx
			if preExecID.Active() {
				wtTestCtx = gotools.WithTestDirIdentityGuard(wtTestCtx, preExecID.Verify)
				wtTestCtx = attachReviewExecIDWatches(wtTestCtx, preExecID)
			}
			rep, err = gotools.RunTests(wtTestCtx, workdir, gotools.TestRequest{
				ExtraFlags: extraFlags,
				Packages:   pkgs,
				Race:       cmdRace,
			})
		}
		unsubWatch()

		// 3. Re-probe live git (worktree identity + physical directory identity + main repo base HEAD) & buffer state AFTER tests finish.
		var (
			postMainHead         string
			postBaseSHA          string
			postHeadSHA          string
			postBranch           string
			postDigest           string
			postDigestIncomplete bool
			postBufVers          map[string]uint64
			postDirty            []string
			postWtSt             git.StatusSnapshot
			postWTIDErr          error
			postExecIDErr        error
			postCanonWDInfo      os.FileInfo
			postDirIdentityErr   bool
			integratedMain       bool
		)
		canceled := errors.Is(err, context.Canceled) || errors.Is(verifyCtx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.Canceled)
		if !canceled {
			postProbeCtx, postProbeCancel := context.WithTimeout(context.Background(), 10*time.Second)
			var actualPostBranch string
			if isWorktree {
				if expectedWTInstID == "" {
					postWTIDErr = fmt.Errorf("历史工作树目标缺少原实例标识，仅可只读查看，请确认重绑后再验证")
				} else {
					_, _, actualPostBranch, postWTIDErr = ai.VerifyWorktreeInstanceFull(workdir, repoRoot, expectedWTGitDir, expectedWTInstID, expectedWTBranch, expectedWTDetached)
				}
			}
			postRawWDInfo, postRawWDErr := os.Stat(rawWorkdir)
			var postCanonWDErr error
			postCanonWDInfo, postCanonWDErr = os.Stat(workdir)
			if postRawWDErr != nil || postCanonWDErr != nil ||
				!postRawWDInfo.IsDir() || !postCanonWDInfo.IsDir() ||
				!os.SameFile(preCanonWDInfo, postCanonWDInfo) ||
				!os.SameFile(postRawWDInfo, postCanonWDInfo) {
				postDirIdentityErr = true
			}
			postWtSt = gitStatusInDir(postProbeCtx, workdir)
			if postWtSt.IsRepo {
				postGitTop, okTop := gitTopLevelRawInDir(postProbeCtx, workdir)
				if !okTop || !dirWithinOrSamePhysicalDir(postGitTop, workdir) || (preGitTop != "" && !samePhysicalDir(preGitTop, postGitTop)) {
					postDirIdentityErr = true
				}
			}
			postHeadSHA = strings.TrimSpace(postWtSt.HeadSHA)
			postBranch = strings.TrimSpace(postWtSt.Branch)
			if postBranch == "(detached)" {
				postBranch = ""
			}
			if isWorktree {
				if expectedWTDetached {
					postBranch = ""
				} else if postBranch == "" {
					postBranch = strings.TrimSpace(actualPostBranch)
				}
				if postWTIDErr == nil && (!postWtSt.IsRepo || postHeadSHA == "" || (!expectedWTDetached && postBranch == "")) {
					postWTIDErr = fmt.Errorf("worktree git HEAD or branch is unreadable after verification")
				}
			} else {
				if !preWtSt.IsRepo && !postWtSt.IsRepo {
					if postHeadSHA == "" {
						postHeadSHA = preHeadSHA
					}
					if postBranch == "" {
						postBranch = preBranch
					}
				}
			}
			if preExecID.Active() {
				postExecIDErr = preExecID.Verify()
				if postExecIDErr != nil && preExecID.PhysicalOnly().Verify() != nil {
					postDirIdentityErr = true
				}
			}
			if repoRoot != "" {
				postRawRepoInfo, postRawRepoErr := os.Stat(rawRepoRoot)
				postCanonRepoInfo, postCanonRepoErr := os.Stat(repoRoot)
				if postRawRepoErr != nil || postCanonRepoErr != nil ||
					!postRawRepoInfo.IsDir() || !postCanonRepoInfo.IsDir() ||
					(preRepoRootInfo != nil && !os.SameFile(preRepoRootInfo, postCanonRepoInfo)) ||
					!os.SameFile(postRawRepoInfo, postCanonRepoInfo) {
					postDirIdentityErr = true
				} else if baseSt := gitStatusInDir(postProbeCtx, repoRoot); baseSt.IsRepo && baseSt.HeadSHA != "" {
					postRepoGitTop, okBaseTop := gitTopLevelRawInDir(postProbeCtx, repoRoot)
					if !okBaseTop || !dirWithinOrSamePhysicalDir(postRepoGitTop, repoRoot) || (preRepoGitTop != "" && !samePhysicalDir(preRepoGitTop, postRepoGitTop)) {
						postDirIdentityErr = true
					} else {
						postMainHead = strings.TrimSpace(baseSt.HeadSHA)
					}
				}
			}
			postBaseSHA = postMainHead
			if postBaseSHA == "" {
				postBaseSHA = preBaseSHA
			}
			if postWTIDErr == nil && !postDirIdentityErr {
				integratedMain = postMainHead != "" && postHeadSHA != "" && isGitAncestor(postProbeCtx, workdir, postMainHead, postHeadSHA)
				postDigest, postDigestIncomplete = computeChangesDigestWithStatusChecked(postProbeCtx, workdir, nil, postWtSt)
			}
			postProbeCancel()
			if isLive && eng != nil {
				postBufVers = eng.BufferVersionsInDir(workdir)
				for _, d := range eng.DirtyFilesInDir(workdir) {
					postDirty = append(postDirty, d.RelPath)
				}
				sort.Strings(postDirty)
			}
		}

		drifted := false
		driftReason := ""
		if !canceled && postWTIDErr == nil {
			switch {
			case postExecIDErr != nil:
				drifted = true
				driftReason = a.tr("验证期间 Git 执行身份（分支或分离 HEAD 提交）已变化，结果已标记为过期，请重新验证。", "Git execution identity (branch or detached HEAD commit) changed during verification; result marked stale.")
			case isWorktree && preMainHead != "" && postMainHead != "" && postMainHead != preMainHead:
				drifted = true
				driftReason = a.tr("验证期间主仓基线已前移，请重新基于最新基线验证", "Repository base HEAD advanced during verification; please re-verify against the latest base.")
			case !isWorktree && preBaseSHA != "" && postBaseSHA != "" && postBaseSHA != preBaseSHA:
				drifted = true
				driftReason = a.tr("验证期间主仓基线已前移，请重新基于最新基线验证", "Repository base HEAD advanced during verification; please re-verify against the latest base.")
			case postHeadSHA != preHeadSHA:
				drifted = true
				driftReason = a.tr("验证期间 Git HEAD 已变化，结果已标记为过期，请重新验证。", "Git HEAD changed during verification; result marked stale.")
			case postBranch != preBranch:
				drifted = true
				driftReason = a.tr("验证期间 Git 分支已变化，结果已标记为过期，请重新验证。", "Git branch changed during verification; result marked stale.")
			case postDigest != preDigest:
				drifted = true
				driftReason = a.tr("验证期间文件内容已变化，结果已标记为过期，请重新验证。", "Files changed during verification; result marked stale.")
			case isLive && !maps.Equal(postBufVers, preBufVers):
				drifted = true
				driftReason = a.tr("验证期间编辑器缓冲内容已变化，结果已标记为过期，请重新验证。", "Editor buffers changed during verification; result marked stale.")
			case isLive && !slices.Equal(postDirty, preDirty):
				drifted = true
				driftReason = a.tr("验证期间未保存缓冲状态已变化，结果已标记为过期，请重新验证。", "Unsaved buffer state changed during verification; result marked stale.")
			case preDigestIncomplete || postDigestIncomplete:
				drifted = true
				driftReason = a.tr("验证期间文件扫描不完整，结果已标记为过期，请重新验证。", "File digest scan was incomplete; result marked stale.")
			}
		}

		// 4. Persist results to Hub FIRST in worker goroutine via strict
		// RunID+Version+ActiveVerifyOpID+OwnershipEpoch CAS, strictly discarding
		// stale runs if RunID changed, verification was invalidated mid-run, or
		// dual-root window ownership/epoch changed.
		var uiErr string
		staleRun := false
		ownershipLost := false
		finalPersisted := false
		persistFailed := false
		for attempt := 0; attempt < 3; attempt++ {
			latest := hub.Target(preTargetID)
			if latest == nil || latest.RunID != preRunID || latest.VerifyState != ai.VerifyVerifying || latest.ActiveVerifyOpID != myVerifyOpID {
				staleRun = true
				break
			}
			latestVer := latest.Version

			if a.winClosed.Load() || !ownershipEpochsUnchanged(latest) || ai.EffectiveDeleteAccess(hub, latest, winID) != ai.AccessManage {
				ownershipLost = true
				latest.InvalidateVerification()
				latest.Version = latestVer + 1
				latest.UpdatedAt = time.Now()
				casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer)
				if casErr == nil {
					finalPersisted = true
					uiErr = a.tr("验证期间窗口归属权已变更，结果已作废。", "Window ownership changed during verification; result discarded.")
					break
				}
				if !errors.Is(casErr, ai.ErrVersionConflict) {
					persistFailed = true
					uiErr = casErr.Error()
					break
				}
				continue
			}

			if ai.HasPendingRebindTx(latest) {
				latest.InvalidateVerification()
				latest.Version = latestVer + 1
				latest.UpdatedAt = time.Now()
				casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer)
				if casErr == nil {
					finalPersisted = true
					uiErr = a.tr(
						"工作树重绑尚未完成提交，当前仅可只读查看",
						"Worktree rebind transaction is pending commit; read-only view only.",
					)
					break
				}
				if !errors.Is(casErr, ai.ErrVersionConflict) {
					persistFailed = true
					uiErr = casErr.Error()
					break
				}
				continue
			}

			if isWorktree && ai.IsLegacyUnstampedWorktreeTarget(latest) {
				latest.InvalidateVerification()
				latest.Version = latestVer + 1
				latest.UpdatedAt = time.Now()
				casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer)
				if casErr == nil {
					finalPersisted = true
					uiErr = a.tr(
						"历史工作树目标缺少原实例标识，仅可只读查看，请确认重绑后再验证",
						"Legacy worktree target is missing its original instance ID and is read-only; please confirm rebind before verifying.",
					)
					break
				}
				if !errors.Is(casErr, ai.ErrVersionConflict) {
					persistFailed = true
					uiErr = casErr.Error()
					break
				}
				continue
			}

			if canceled {
				latest.InvalidateVerification()
				latest.Version = latestVer + 1
				latest.UpdatedAt = time.Now()
				casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer)
				if casErr == nil {
					finalPersisted = true
					uiErr = a.tr("验证已取消。", "Verification canceled.")
					break
				}
				if !errors.Is(casErr, ai.ErrVersionConflict) {
					persistFailed = true
					uiErr = casErr.Error()
					break
				}
				continue
			}

			if postWTIDErr != nil {
				latest.Availability = ai.AvailIdentityMismatch
				latest.InvalidateVerification()
				latest.Version = latestVer + 1
				latest.UpdatedAt = time.Now()
				casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer)
				if casErr == nil {
					finalPersisted = true
					uiErr = a.tr("验证期间工作树身份校验失败，结果已作废: ", "Worktree identity verification failed during run; result discarded: ") + postWTIDErr.Error()
					break
				}
				if !errors.Is(casErr, ai.ErrVersionConflict) {
					persistFailed = true
					uiErr = casErr.Error()
					break
				}
				continue
			}

			// Fail closed before publishing any verification metadata or snapshot
			// if the target's physical workdir or repository directory changed or
			// no longer matches the exact physical directory that was verified.
			latestWD := nonEmptyFSPath(latest.Workdir)
			if latestWD == "" {
				latestWD = nonEmptyFSPath(latest.RepoCanonicalID)
			}
			latestWDInfo, latestWDErr := os.Stat(latestWD)
			dirIdentityMismatch := postDirIdentityErr ||
				latestWDErr != nil || !latestWDInfo.IsDir() ||
				!os.SameFile(preCanonWDInfo, latestWDInfo) ||
				(postCanonWDInfo != nil && !os.SameFile(postCanonWDInfo, latestWDInfo))
			if !dirIdentityMismatch && nonEmptyFSPath(latest.RepoCanonicalID) != "" && preRepoRootInfo != nil {
				if latestRepoInfo, repoErr := os.Stat(latest.RepoCanonicalID); repoErr != nil || !latestRepoInfo.IsDir() || !os.SameFile(preRepoRootInfo, latestRepoInfo) {
					dirIdentityMismatch = true
				}
			}
			if dirIdentityMismatch {
				latest.InvalidateVerification()
				latest.Version = latestVer + 1
				latest.UpdatedAt = time.Now()
				casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer)
				if casErr == nil {
					finalPersisted = true
					uiErr = a.tr("验证期间目标物理目录身份不一致，结果已作废。", "Target physical directory identity mismatch during verification; result discarded.")
					break
				}
				if !errors.Is(casErr, ai.ErrVersionConflict) {
					persistFailed = true
					uiErr = casErr.Error()
					break
				}
				continue
			}

			// Preserve user's configured VerifyCmd (never overwrite e.g. "go test -mod=readonly ."
			// with rep.EffectiveCommand); detect if VerifyCmd was changed concurrently mid-run.
			cmdDrifted := false
			curConfiguredCmd := strings.TrimSpace(latest.VerifyCmd)
			if curConfiguredCmd == "" {
				latest.VerifyCmd = userCmd
			} else if curConfiguredCmd != userCmd {
				cmdDrifted = true
			}

			verifyBaseSHA := preBaseSHA
			if isWorktree {
				if latest.OriginBaseCommitSHA == "" && originBase != "" {
					latest.OriginBaseCommitSHA = originBase
				}
				verifyBaseSHA = originBase
				if integratedMain {
					verifyBaseSHA = postMainHead
				}
			}
			latest.BaseCommitSHA = verifyBaseSHA
			latest.HeadCommitSHA = postHeadSHA
			if !isWorktree || (!latest.WorktreeDetached && (latest.Branch == "" || latest.Branch == postBranch)) {
				latest.Branch = postBranch
			}
			latest.ChangesDigest = postDigest
			if postWtSt.IsRepo {
				latest.UncommittedCount = len(postWtSt.Staged) + countTrackedUnstaged(postWtSt.Unstaged)
				latest.UntrackedCount = countUntracked(postWtSt.Unstaged)
				latest.TouchedFiles = collectStatusRelPaths(postWtSt)
				if verifyBaseSHA != "" {
					aheadCtx, aheadCancel := context.WithTimeout(context.Background(), 5*time.Second)
					ahead, _, _ := gitHeadRelationInDir(aheadCtx, workdir, verifyBaseSHA)
					aheadCancel()
					latest.UnmergedCommits = ahead
				}
			}
			if isLive {
				latest.BufferVersions = maps.Clone(postBufVers)
				latest.DirtyBuffers = slices.Clone(postDirty)
				latest.BufferDirty = len(postDirty) > 0
			} else {
				latest.BufferVersions = nil
				latest.DirtyBuffers = nil
				latest.BufferDirty = false
			}

			var verifyState ai.VerifyState
			var snap *ai.VerificationSnapshot
			switch {
			case err != nil || rep == nil || rep.HasFailure():
				verifyState = ai.VerifyFailed
				if err != nil {
					uiErr = err.Error()
				} else if rep != nil && rep.BuildErr != "" {
					uiErr = rep.BuildErr
				}
			case drifted:
				verifyState = ai.VerifyStale
				uiErr = driftReason
			case cmdDrifted:
				verifyState = ai.VerifyStale
				uiErr = a.tr("验证期间验证命令配置已变化，请重新验证。", "Verification command changed during run; result marked stale.")
			case rep.SnapshotIncomplete:
				verifyState = ai.VerifyStale
				uiErr = a.tr("快照不完整，不可作为验证通过依据", "Snapshot is incomplete and cannot pass verification")
				if len(rep.SnapshotWarnings) > 0 {
					uiErr += ": " + rep.SnapshotWarnings[0]
				}
			case rep.NoTests || !rep.PassedVerificationGate():
				verifyState = ai.VerifyFailed
				uiErr = a.tr("未执行任何有效测试用例，不能通过验证门禁", "No tests were executed; cannot pass verification gate")
			default:
				verifyState = ai.VerifyPassed
				snap = &ai.VerificationSnapshot{
					TargetID:            preTargetID,
					RunID:               preRunID,
					VerifyOpID:          myVerifyOpID,
					Branch:              preBranch,
					BaseCommitSHA:       verifyBaseSHA,
					BaseIntegrated:      ai.BoolPtr(integratedMain),
					HeadCommitSHA:       preHeadSHA,
					ChangesDigest:       preDigest,
					BufferVersions:      maps.Clone(preBufVers),
					VerificationCommand: latest.VerifyCmd,
					VerifiedAt:          time.Now(),
					Mode:                mode,
					SnapshotIncomplete:  rep.SnapshotIncomplete,
					NoTests:             rep.NoTests,
				}
				if isWorktree && !integratedMain && postMainHead != "" {
					if originBase != "" && postMainHead != originBase {
						uiErr = a.tr("主仓基线已前移，工作树尚未整合最新提交", "Repository base HEAD has advanced; worktree has not integrated the latest commits.")
					} else {
						uiErr = a.tr("工作树测试已通过，但主仓当前 HEAD 不是工作树祖先（尚未整合），暂不可合入。", "Worktree tests passed, but repository main HEAD is not an ancestor of this worktree; merge is blocked until integrated.")
					}
				}
			}

			latest.ActiveVerifyOpID = ""
			latest.VerifyState = verifyState
			if verifyState == ai.VerifyPassed && snap != nil {
				latest.BaseIntegrated = ai.BoolPtr(integratedMain)
				latest.LastVerifySnapshot = snap
			} else {
				latest.BaseIntegrated = nil
				latest.LastVerifySnapshot = nil
			}
			latest.Version = latestVer + 1
			latest.UpdatedAt = time.Now()
			casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer)
			if casErr == nil {
				finalPersisted = true
				break
			}
			if !errors.Is(casErr, ai.ErrVersionConflict) {
				persistFailed = true
				uiErr = casErr.Error()
				break
			}
		}

		if !staleRun && !finalPersisted {
			// Final Hub persistence failed (or exhausted CAS retries): mark this
			// op exited immediately BEFORE postUI so reclaimExitedVerifyOp can
			// self-heal once storage recovers, and attempt a scoped fallback
			// InvalidateVerification CAS.
			verifyCancel()
			markVerifyOpExited(preTargetID, preRunID, myVerifyOpID)
			fallbackCleared := false
			for attempt := 0; attempt < 2; attempt++ {
				latest := hub.Target(preTargetID)
				if latest == nil || latest.RunID != preRunID || latest.VerifyState != ai.VerifyVerifying || latest.ActiveVerifyOpID != myVerifyOpID {
					fallbackCleared = true
					break
				}
				latestVer := latest.Version
				latest.InvalidateVerification()
				latest.Version = latestVer + 1
				latest.UpdatedAt = time.Now()
				if casErr := hub.UpsertTargetCASRun(latest, preRunID, latestVer); casErr == nil {
					fallbackCleared = true
					break
				} else if !errors.Is(casErr, ai.ErrVersionConflict) {
					break
				}
			}
			if fallbackCleared {
				clearExitedVerifyOpIfRun(preTargetID, preRunID, myVerifyOpID)
			} else {
				armExitedVerifyOpReclaim(hub, preTargetID, preRunID, myVerifyOpID)
			}
			if persistFailed {
				msg := a.tr("验证结果写盘失败，请检查磁盘后重试验证", "Failed to persist verification result to disk; check storage and retry verification")
				if strings.TrimSpace(uiErr) != "" {
					uiErr = msg + ": " + uiErr
				} else {
					uiErr = msg
				}
			} else if strings.TrimSpace(uiErr) == "" {
				uiErr = a.tr("验证状态写入冲突，请重试验证。", "Verification status update conflicted; please retry verification.")
			}
		} else {
			verifyCancel()
			unregisterLiveVerifyOp(preTargetID, myVerifyOpID)
			if finalPersisted || staleRun {
				clearExitedVerifyOpIfRun(preTargetID, preRunID, myVerifyOpID)
			}
		}

		// 5. Marshal UI-only state back to the UI thread. Always clear rt.verifying
		// when verifySeq matches even if RunID or ActiveVerifyOpID changed mid-run.
		a.postUI(func() {
			if rt.verifySeq == myVerifySeq {
				rt.verifying = false
				if rt.activeVerifyOpID == myVerifyOpID {
					rt.activeVerifyOpID = ""
				}
			}
			if rt.targetID != preTargetID || (rt.runID != "" && rt.runID != preRunID) {
				return
			}
			if staleRun {
				return
			}
			if !ownershipLost && finalPersisted {
				rt.lastReport = rep
			}
			if isWorktree {
				if postMainHead != "" {
					rt.repoBaseSHA = postMainHead
				} else if preMainHead != "" {
					rt.repoBaseSHA = preMainHead
				}
			} else {
				if postBaseSHA != "" {
					rt.repoBaseSHA = postBaseSHA
				} else if preBaseSHA != "" {
					rt.repoBaseSHA = preBaseSHA
				}
			}
			rt.actionErr = uiErr
		})
	}()
}

// mergeAgentReviewTarget refuses incomplete direct branch merges in P1 so
// uncommitted worktrees are never silently marked LandMerged without a full
// commit+rebase+reverify serial merge queue.
func (a *App) mergeAgentReviewTarget(rt *agentReviewTab, spec *ai.TargetSpec) {
	if rt == nil || spec == nil {
		return
	}
	rt.actionErr = a.tr(
		"直接分支合入暂未启用，请在 Git 面板审阅并提交工作树改动后再合并。",
		"Direct branch merge is disabled in this version; please review and commit worktree changes in the Git panel before merging.",
	)
}
