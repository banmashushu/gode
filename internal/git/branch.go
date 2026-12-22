package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BranchSortMode selects how Git branch lists and prefix trees are ordered.
type BranchSortMode string

const (
	BranchSortName   BranchSortMode = "name"   // Natural case-insensitive A-Z (current & main/master pinned first)
	BranchSortRecent BranchSortMode = "recent" // Most recently committed first (current pinned first)
)

// BranchInfo describes a local or remote Git branch.
type BranchInfo struct {
	Name             string
	Upstream         string
	TimeAgo          string
	CommitUnix       int64
	LastCheckoutUnix int64
	CheckoutOrder    int // 1 = current / most recently checked out, 2 = previous, ..., 0 = not in recent reflog
	Ahead            int
	Behind           int
	UpstreamGone     bool
	Current          bool
	Remote           bool
	Favorite         bool   // true when pinned/starred by the user for this repository (IDEA-style favorites)
	MergedIntoHead   bool   // true when branch tip is an ancestor of current HEAD
	WorktreePath     string // canonical path of the worktree where this local branch is currently checked out (if any)
}

// WorktreeInfo describes one git worktree entry, enriched with dirty & ahead/behind stats.
type WorktreeInfo struct {
	Path          string
	CanonicalPath string // EvalSymlinks-normalized path (fixes macOS /var vs /private/var mismatches)
	Name          string
	Branch        string
	HeadSHA       string
	Main          bool
	Detached      bool
	Locked        bool
	LockReason    string // optional reason from `locked <reason>` in porcelain output
	Prunable      bool
	PruneReason   string // optional reason from `prunable <reason>` in porcelain output
	DirtyCount    int
	Ahead         int
	Behind        int
}

// PrefixNode builds Winc's '/' prefix-grouped Branch Tree (view/git/log/branches.rs).
type PrefixNode struct {
	Name              string
	FullPath          string
	HasCurrent        bool
	HasFavorite       bool
	BestCheckoutOrder int
	MaxCommitUnix     int64
	TotalAhead        int  // sum of Ahead across descendant branches
	TotalBehind       int  // sum of Behind across descendant branches
	HasUnmerged       bool // true if any non-current descendant branch has !MergedIntoHead
	Dirs              []*PrefixNode
	Leaves            []PrefixLeaf
	Items             []PrefixItem // Unified display order (interleaving dirs & leaves)
}

// PrefixItem is either a prefix subfolder (Dir != nil) or a leaf branch (Leaf != nil)
// in the exact display order computed by BuildSortedPrefixTree.
type PrefixItem struct {
	Dir  *PrefixNode
	Leaf *PrefixLeaf
}

// PrefixLeaf is a concrete branch name at the tip of a prefix group.
type PrefixLeaf struct {
	Leaf string
	Full string
}

// BranchUpstream returns the short upstream tracking ref for a local branch (e.g. "origin/main"),
// or "" if the branch has no upstream configured.
func (r *Repo) BranchUpstream(ctx context.Context, branch string) string {
	branch = strings.TrimSpace(branch)
	if branch == "" || strings.HasPrefix(branch, "-") {
		return ""
	}
	out, err := r.run(ctx, "for-each-ref", "--format=%(upstream:short)", "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// Branches returns local branches, remote branches, tags, and worktrees.
// All independent Git queries execute concurrently so large multi-branch repos stay fast.
func (r *Repo) Branches(ctx context.Context) (local []BranchInfo, remote []BranchInfo, tags []string, worktrees []WorktreeInfo) {
	return r.BranchesWithStatus(ctx, nil)
}

func countUniqueDirtyStatusPaths(st StatusSnapshot) int {
	total := len(st.Staged) + len(st.Unstaged) + len(st.Conflicts)
	if total == 0 {
		return 0
	}
	seen := make(map[string]struct{}, total)
	for _, f := range st.Staged {
		seen[f.RelPath] = struct{}{}
	}
	for _, f := range st.Unstaged {
		seen[f.RelPath] = struct{}{}
	}
	for _, f := range st.Conflicts {
		seen[f.RelPath] = struct{}{}
	}
	return len(seen)
}

// BranchesWithStatus lists local/remote branches, tags, and worktrees, reusing
// an already-collected StatusSnapshot when there are no linked worktrees to
// avoid redundant git worktree/status subprocess forks.
func (r *Repo) BranchesWithStatus(ctx context.Context, st *StatusSnapshot) (local []BranchInfo, remote []BranchInfo, tags []string, worktrees []WorktreeInfo) {
	var (
		reflogOut    string
		mergedLocal  = make(map[string]bool)
		mergedRemote = make(map[string]bool)
		wg           sync.WaitGroup
	)

	gd, commonDir, diskOK := r.commonGitDir(ctx)
	needRemotes := !diskOK || hasRefsUnder(commonDir, "refs/remotes")
	needTags := !diskOK || hasRefsUnder(commonDir, "refs/tags")
	needWorktrees := true
	if st != nil && st.IsRepo && diskOK && gd == commonDir && st.HeadSHA != "" && st.Branch != "" && st.Branch != "(detached)" {
		entries, err := os.ReadDir(filepath.Join(commonDir, "worktrees"))
		if os.IsNotExist(err) || (err == nil && len(entries) == 0) {
			needWorktrees = false
			worktrees = []WorktreeInfo{{
				Path:          r.root,
				CanonicalPath: CanonicalPath(r.root),
				Name:          filepath.Base(r.root),
				Branch:        st.Branch,
				HeadSHA:       st.HeadSHA,
				Main:          true,
				DirtyCount:    countUniqueDirtyStatusPaths(*st),
				Ahead:         st.Ahead,
				Behind:        st.Behind,
			}}
		}
	}

	wg.Add(3)

	go func() {
		defer wg.Done()
		if out, err := r.run(ctx, "for-each-ref", "--sort=-committerdate",
			"--format=%(HEAD)\t%(refname:short)\t%(upstream:short)\t%(committerdate:relative)\t%(upstream:track,nobracket)\t%(committerdate:unix)",
			"refs/heads"); err == nil {
			for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
				if line == "" {
					continue
				}
				parts := strings.SplitN(line, "\t", 6)
				if len(parts) < 4 {
					continue
				}
				var ahead, behind int
				var gone bool
				if len(parts) >= 5 {
					ahead, behind, gone = parseUpstreamTrack(parts[4])
				}
				var commitUnix int64
				if len(parts) >= 6 {
					commitUnix, _ = strconv.ParseInt(strings.TrimSpace(parts[5]), 10, 64)
				}
				local = append(local, BranchInfo{
					Current:      strings.TrimSpace(parts[0]) == "*",
					Name:         parts[1],
					Upstream:     parts[2],
					TimeAgo:      shortenRelTime(parts[3]),
					CommitUnix:   commitUnix,
					Ahead:        ahead,
					Behind:       behind,
					UpstreamGone: gone,
				})
			}
		}
	}()

	go func() {
		defer wg.Done()
		if out, err := r.run(ctx, "log", "-g", "-n", "300", "--format=%ct%x09%gs", "HEAD"); err == nil {
			reflogOut = out
		}
	}()

	if needRemotes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := r.run(ctx, "for-each-ref", "--sort=-committerdate",
				"--format=%(refname)\t%(refname:short)\t%(committerdate:relative)\t%(committerdate:unix)",
				"refs/remotes"); err == nil {
				for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
					if line == "" {
						continue
					}
					parts := strings.SplitN(line, "\t", 4)
					if len(parts) < 3 || strings.HasSuffix(parts[0], "/HEAD") || strings.HasSuffix(parts[1], "/HEAD") {
						continue
					}
					var commitUnix int64
					if len(parts) >= 4 {
						commitUnix, _ = strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64)
					}
					name := strings.TrimPrefix(parts[0], "refs/remotes/")
					if name == "" || name == parts[0] {
						name = parts[1]
					}
					remote = append(remote, BranchInfo{
						Name:       name,
						TimeAgo:    shortenRelTime(parts[2]),
						CommitUnix: commitUnix,
						Remote:     true,
					})
				}
			}
		}()
	}

	go func() {
		defer wg.Done()
		if out, err := r.run(ctx, "for-each-ref", "--merged=HEAD",
			"--format=%(refname)%09%(refname:short)",
			"refs/heads", "refs/remotes"); err == nil {
			for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
				if line == "" {
					continue
				}
				parts := strings.SplitN(line, "\t", 2)
				fullRef := strings.TrimSpace(parts[0])
				if fullRef == "" || strings.HasSuffix(fullRef, "/HEAD") {
					continue
				}
				shortRef := ""
				if len(parts) >= 2 {
					shortRef = strings.TrimSpace(parts[1])
				}
				switch {
				case strings.HasPrefix(fullRef, "refs/heads/"):
					name := strings.TrimPrefix(fullRef, "refs/heads/")
					mergedLocal[name] = true
					if shortRef != "" {
						mergedLocal[shortRef] = true
					}
				case strings.HasPrefix(fullRef, "refs/remotes/"):
					name := strings.TrimPrefix(fullRef, "refs/remotes/")
					mergedRemote[name] = true
					if shortRef != "" {
						mergedRemote[shortRef] = true
					}
				}
			}
		}
	}()

	if needTags {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := r.run(ctx, "tag", "--sort=-creatordate", "--sort=-v:refname"); err == nil {
				for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
					if line != "" {
						tags = append(tags, line)
						if len(tags) >= 100 {
							break
						}
					}
				}
			}
		}()
	}

	if needWorktrees {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worktrees = r.Worktrees(ctx)
		}()
	}

	wg.Wait()

	applyCheckoutReflogOutput(reflogOut, local)
	for i := range local {
		if local[i].Current || mergedLocal[local[i].Name] {
			local[i].MergedIntoHead = true
		}
	}
	for i := range remote {
		if mergedRemote[remote[i].Name] {
			remote[i].MergedIntoHead = true
		}
	}
	if len(worktrees) > 0 && len(local) > 0 {
		wtByBranch := make(map[string]string, len(worktrees))
		for _, wt := range worktrees {
			if wt.Prunable || wt.Detached || wt.Branch == "" {
				continue
			}
			p := wt.CanonicalPath
			if p == "" {
				p = wt.Path
			}
			wtByBranch[wt.Branch] = p
		}
		for i := range local {
			if p, ok := wtByBranch[local[i].Name]; ok {
				local[i].WorktreePath = p
			}
		}
	}
	return local, remote, tags, worktrees
}

// Worktrees parses `git worktree list --porcelain` and enriches each active worktree
// with DirtyCount, Ahead, and Behind counts.
func (r *Repo) Worktrees(ctx context.Context) []WorktreeInfo {
	out, err := r.run(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return nil
	}
	var list []WorktreeInfo
	var cur *WorktreeInfo
	bare := false
	entryIdx := 0
	flush := func() {
		if cur != nil {
			if !bare {
				list = append(list, *cur)
			}
			cur = nil
			bare = false
			entryIdx++
		}
	}
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			p := strings.TrimPrefix(line, "worktree ")
			cur = &WorktreeInfo{
				Path:          p,
				CanonicalPath: CanonicalPath(p),
				Name:          filepath.Base(p),
				Main:          entryIdx == 0,
			}
		case cur == nil:
			continue
		case strings.HasPrefix(line, "HEAD "):
			cur.HeadSHA = shortSHA(strings.TrimPrefix(line, "HEAD "))
		case strings.HasPrefix(line, "branch "):
			b := strings.TrimPrefix(line, "branch ")
			b = strings.TrimPrefix(b, "refs/heads/")
			cur.Branch = b
		case line == "detached":
			cur.Detached = true
		case line == "locked" || strings.HasPrefix(line, "locked "):
			cur.Locked = true
			cur.LockReason = strings.TrimSpace(strings.TrimPrefix(line, "locked"))
		case line == "prunable" || strings.HasPrefix(line, "prunable "):
			cur.Prunable = true
			cur.PruneReason = strings.TrimSpace(strings.TrimPrefix(line, "prunable"))
		case line == "bare":
			bare = true
		}
	}
	flush()

	if len(list) == 0 {
		return list
	}

	// Enrich each active worktree with DirtyCount / Ahead / Behind concurrently.
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
	}
	var wg sync.WaitGroup
	for i := range list {
		if list[i].Prunable {
			continue
		}
		if info, sErr := os.Stat(list[i].Path); sErr != nil || !info.IsDir() {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			dirty, ahead, behind := quickWorktreeStats(ctx, list[idx].Path)
			list[idx].DirtyCount = dirty
			list[idx].Ahead = ahead
			list[idx].Behind = behind
		}(i)
	}
	wg.Wait()
	return list
}

func quickWorktreeStats(ctx context.Context, wtPath string) (dirty, ahead, behind int) {
	cmd := exec.CommandContext(ctx, "git", "-C", wtPath, "--no-optional-locks", "status", "--porcelain=v2", "--branch")
	cmd.Env = withEnvKV(os.Environ(), "GIT_OPTIONAL_LOCKS", "0")
	configureGitCmdCancel(cmd, false)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return 0, 0, 0
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "# branch.ab "):
			for _, f := range strings.Fields(strings.TrimPrefix(line, "# branch.ab ")) {
				if strings.HasPrefix(f, "+") {
					ahead, _ = strconv.Atoi(strings.TrimPrefix(f, "+"))
				} else if strings.HasPrefix(f, "-") {
					behind, _ = strconv.Atoi(strings.TrimPrefix(f, "-"))
				}
			}
		case strings.HasPrefix(line, "1 "),
			strings.HasPrefix(line, "2 "),
			strings.HasPrefix(line, "u "),
			strings.HasPrefix(line, "? "):
			dirty++
		}
	}
	return dirty, ahead, behind
}

func (r *Repo) Checkout(ctx context.Context, branch string) error {
	branch, err := validateGitArg("branch", branch)
	if err != nil {
		return err
	}
	// The trailing "--" forces branch to be a revision: a missing branch must
	// never be reinterpreted as a path whose edits checkout would discard.
	_, err = r.run(ctx, "checkout", branch, "--")
	return err
}

// SplitRemoteBranch splits a remote-tracking ref like "origin/feat/foo" into
// ("origin", "feat/foo", true).
func SplitRemoteBranch(remoteRef string) (remote, branch string, ok bool) {
	remoteRef = strings.TrimSpace(remoteRef)
	idx := strings.IndexByte(remoteRef, '/')
	if idx <= 0 || idx >= len(remoteRef)-1 {
		return "", "", false
	}
	return remoteRef[:idx], remoteRef[idx+1:], true
}

// CheckoutRemote checks out a remote-tracking branch (e.g. "origin/feat/foo")
// as a local tracking branch. If a local branch of the same short name already
// exists it checks that out; otherwise it runs `git checkout -t <remoteRef>`.
func (r *Repo) CheckoutRemote(ctx context.Context, remoteRef string) error {
	remoteRef, err := validateGitArg("remote branch", remoteRef)
	if err != nil {
		return err
	}
	_, localName, ok := SplitRemoteBranch(remoteRef)
	if !ok {
		return fmt.Errorf("invalid remote branch %q", remoteRef)
	}
	if _, err := r.run(ctx, "show-ref", "--verify", "--quiet", "refs/heads/"+localName); err == nil {
		return r.Checkout(ctx, localName)
	}
	_, err = r.run(ctx, "checkout", "-t", remoteRef)
	return err
}

// CheckoutAndRebaseOnto switches to target and rebases it onto onto (IDEA's
// "Checkout and Rebase onto Current").
func (r *Repo) CheckoutAndRebaseOnto(ctx context.Context, target, onto string) error {
	target = strings.TrimSpace(target)
	onto = strings.TrimSpace(onto)
	if target == "" || onto == "" {
		return fmt.Errorf("branch names must be non-empty")
	}
	if err := r.Checkout(ctx, target); err != nil {
		return err
	}
	return r.Rebase(ctx, onto)
}

// UpdateBranch updates a local branch from its upstream: if it is the active
// branch it runs `git pull`, otherwise it fast-forwards it in place via
// `git fetch <remote> <remoteBranch>:<branch>` without switching HEAD.
func (r *Repo) UpdateBranch(ctx context.Context, branch string) error {
	return r.UpdateBranchWithStrategy(ctx, branch, PullStrategyAuto)
}

// PushBranch pushes a local branch to its configured upstream remote (or
// DefaultRemote if none is configured), setting upstream tracking with -u.
func (r *Repo) PushBranch(ctx context.Context, branch string) error {
	branch, err := validateGitArg("branch", branch)
	if err != nil {
		return err
	}
	remote := ""
	if out, err := r.run(ctx, "config", "--get", "branch."+branch+".remote"); err == nil {
		remote = strings.TrimSpace(out)
	}
	if remote == "" {
		remote = r.DefaultRemote(ctx)
	}
	if _, err := validateGitArg("remote", remote); err != nil {
		return err
	}
	_, err = r.run(ctx, "push", "-u", "--", remote, branch)
	return err
}

// DeleteRemoteBranch deletes a remote branch (`git push <remote> --delete <branch>`).
func (r *Repo) DeleteRemoteBranch(ctx context.Context, remoteRef string) error {
	remote, branch, ok := SplitRemoteBranch(remoteRef)
	if !ok {
		return fmt.Errorf("invalid remote branch %q", remoteRef)
	}
	if _, err := validateGitArg("remote", remote); err != nil {
		return err
	}
	if _, err := validateGitArg("branch", branch); err != nil {
		return err
	}
	_, err := r.run(ctx, "push", "--delete", "--", remote, branch)
	return err
}

func parseUpstreamTrack(track string) (ahead, behind int, gone bool) {
	for _, part := range strings.Split(track, ",") {
		part = strings.TrimSpace(part)
		switch {
		case part == "gone":
			gone = true
		case strings.HasPrefix(part, "ahead "):
			ahead, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(part, "ahead ")))
		case strings.HasPrefix(part, "behind "):
			behind, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(part, "behind ")))
		}
	}
	return ahead, behind, gone
}

func (r *Repo) CreateBranch(ctx context.Context, name, base string, checkout bool) error {
	name, err := validateGitArg("branch name", name)
	if err != nil {
		return err
	}
	base = strings.TrimSpace(base)
	if base != "" {
		if base, err = validateGitArg("base ref", base); err != nil {
			return err
		}
	}
	if checkout {
		args := []string{"checkout", "-b", name}
		if base != "" {
			args = append(args, base)
		}
		_, err := r.run(ctx, args...)
		return err
	}
	args := []string{"branch", "--", name}
	if base != "" {
		args = append(args, base)
	}
	_, err = r.run(ctx, args...)
	return err
}

func (r *Repo) CreateWorktree(ctx context.Context, dirPath, branch, base string) error {
	branch, err := validateGitArg("branch name", branch)
	if err != nil {
		return err
	}
	dirPath, err = validateGitArg("worktree path", dirPath)
	if err != nil {
		return err
	}
	base = strings.TrimSpace(base)
	if base != "" {
		if base, err = validateGitArg("base ref", base); err != nil {
			return err
		}
	}
	args := []string{"worktree", "add", "-b", branch, "--", dirPath}
	if base != "" {
		args = append(args, base)
	}
	_, err = r.run(ctx, args...)
	return err
}

// RemoveWorktree removes a linked worktree at path (passing --force when force is true).
func (r *Repo) RemoveWorktree(ctx context.Context, path string, force bool) error {
	p, err := validateGitArg("worktree path", path)
	if err != nil {
		return err
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, "--", p)
	_, err = r.run(ctx, args...)
	return err
}

// PruneWorktrees removes stale administrative files for deleted worktrees.
func (r *Repo) PruneWorktrees(ctx context.Context) error {
	_, err := r.run(ctx, "worktree", "prune")
	return err
}

// Merge attempts to merge branch into HEAD. If conflicts occur, err is non-nil
// and Status() will immediately report Conflicts.
func (r *Repo) Merge(ctx context.Context, branch string) error {
	branch, err := validateGitArg("branch", branch)
	if err != nil {
		return err
	}
	_, err = r.runWithEnv(ctx, []string{"GIT_EDITOR=true"}, "-c", "core.editor=true", "merge", "--no-edit", branch)
	return err
}

func (r *Repo) DeleteBranch(ctx context.Context, branch string) error {
	branch, err := validateGitArg("branch", branch)
	if err != nil {
		return err
	}
	_, err = r.run(ctx, "branch", "-d", "--", branch)
	return err
}

// ForceDeleteBranch deletes a local branch even if it has unmerged commits (`git branch -D`).
func (r *Repo) ForceDeleteBranch(ctx context.Context, name string) error {
	name, err := validateGitArg("branch name", name)
	if err != nil {
		return err
	}
	_, err = r.run(ctx, "branch", "-D", "--", name)
	return err
}

// IsBranchNotFullyMergedError reports whether err is Git's safe-delete refusal
// when `git branch -d` encounters a branch with unmerged commits.
func IsBranchNotFullyMergedError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not fully merged")
}

// RenameBranch renames local branch oldName to newName (`git branch -m`).
func (r *Repo) RenameBranch(ctx context.Context, oldName, newName string) error {
	oldName, err := validateGitArg("old branch name", oldName)
	if err != nil {
		return err
	}
	newName, err = validateGitArg("new branch name", newName)
	if err != nil {
		return err
	}
	_, err = r.run(ctx, "branch", "-m", "--", oldName, newName)
	return err
}

// CreateTag creates a lightweight tag (when message is empty) or annotated tag (when message is non-empty)
// pointing to ref (or HEAD if ref is empty).
func (r *Repo) CreateTag(ctx context.Context, name, ref, message string) error {
	name, err := validateGitArg("tag name", name)
	if err != nil {
		return err
	}
	ref = strings.TrimSpace(ref)
	if ref != "" {
		if ref, err = validateGitArg("tag ref", ref); err != nil {
			return err
		}
	}
	msg := strings.TrimSpace(message)
	var args []string
	if msg != "" {
		args = []string{"tag", "-a", "-m", msg, "--", name}
	} else {
		args = []string{"tag", "--", name}
	}
	if ref != "" {
		args = append(args, ref)
	}
	_, err = r.run(ctx, args...)
	return err
}

// DeleteTag deletes a local tag (`git tag -d`).
func (r *Repo) DeleteTag(ctx context.Context, name string) error {
	name, err := validateGitArg("tag name", name)
	if err != nil {
		return err
	}
	_, err = r.run(ctx, "tag", "-d", "--", name)
	return err
}

// CompareNatural compares two strings using case-insensitive natural ordering
// so numeric segments sort numerically (e.g. "YAAS-6205" < "YAAS-22907" and
// "release/1.2" < "release/1.10"). Falls back to exact comparison for ties.
func CompareNatural(a, b string) int {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		ca, cb := a[ia], b[ib]
		if ca >= '0' && ca <= '9' && cb >= '0' && cb <= '9' {
			// Skip leading zeros for numeric value comparison.
			sa, sb := ia, ib
			for ia < len(a) && a[ia] == '0' {
				ia++
			}
			for ib < len(b) && b[ib] == '0' {
				ib++
			}
			da, db := ia, ib
			for ia < len(a) && a[ia] >= '0' && a[ia] <= '9' {
				ia++
			}
			for ib < len(b) && b[ib] >= '0' && b[ib] <= '9' {
				ib++
			}
			na, nb := ia-da, ib-db
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			if cmp := strings.Compare(a[da:ia], b[db:ib]); cmp != 0 {
				return cmp
			}
			// Same numeric value: shorter leading-zero run first.
			if (ia - sa) != (ib - sb) {
				if (ia - sa) < (ib - sb) {
					return -1
				}
				return 1
			}
			continue
		}
		la, lb := ca, cb
		if la >= 'A' && la <= 'Z' {
			la += 'a' - 'A'
		}
		if lb >= 'A' && lb <= 'Z' {
			lb += 'a' - 'A'
		}
		if la != lb {
			if la < lb {
				return -1
			}
			return 1
		}
		ia++
		ib++
	}
	if ia != len(a) || ib != len(b) {
		if len(a)-ia < len(b)-ib {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

func branchDefaultPriority(name string, remote bool) int {
	short := name
	if remote {
		if _, rest, ok := SplitRemoteBranch(name); ok {
			short = rest
		}
	}
	switch short {
	case "main":
		return 0
	case "master":
		return 1
	default:
		return 2
	}
}

func applyCheckoutReflogOutput(out string, local []BranchInfo) {
	if len(local) == 0 {
		return
	}
	idxByName := make(map[string]int, len(local))
	curName := ""
	for i := range local {
		idxByName[local[i].Name] = i
		if local[i].Current {
			curName = local[i].Name
		}
	}

	nextOrder := 1
	if curName != "" {
		local[idxByName[curName]].CheckoutOrder = nextOrder
		nextOrder++
	}
	if out == "" {
		return
	}
	applyCheckoutReflog(out, local, idxByName, nextOrder)
}

func (r *Repo) populateBranchCheckoutOrder(ctx context.Context, local []BranchInfo) {
	if len(local) == 0 {
		return
	}
	out, _ := r.run(ctx, "log", "-g", "-n", "300", "--format=%ct%x09%gs", "HEAD")
	applyCheckoutReflogOutput(out, local)
}

func applyCheckoutReflog(out string, local []BranchInfo, idxByName map[string]int, nextOrder int) {
	record := func(name string, ts int64) {
		idx, ok := idxByName[name]
		if !ok {
			return
		}
		if local[idx].LastCheckoutUnix == 0 && ts > 0 {
			local[idx].LastCheckoutUnix = ts
		}
		if local[idx].CheckoutOrder == 0 {
			local[idx].CheckoutOrder = nextOrder
			nextOrder++
		}
	}

	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) < 2 {
			continue
		}
		ts, _ := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
		subj := strings.TrimSpace(parts[1])
		const prefix = "checkout: moving from "
		if !strings.HasPrefix(subj, prefix) {
			continue
		}
		rest := strings.TrimPrefix(subj, prefix)
		fromTo := strings.SplitN(rest, " to ", 2)
		if len(fromTo) != 2 {
			continue
		}
		toBranch := strings.TrimSpace(fromTo[1])
		fromBranch := strings.TrimSpace(fromTo[0])
		record(toBranch, ts)
		record(fromBranch, ts)
	}
}

func compareBranchInfo(a, b BranchInfo, mode BranchSortMode) int {
	if a.Current != b.Current {
		if a.Current {
			return -1
		}
		return 1
	}
	if a.Favorite != b.Favorite {
		if a.Favorite {
			return -1
		}
		return 1
	}
	if mode == BranchSortRecent {
		if (a.CheckoutOrder > 0) != (b.CheckoutOrder > 0) {
			if a.CheckoutOrder > 0 {
				return -1
			}
			return 1
		}
		if a.CheckoutOrder > 0 && a.CheckoutOrder != b.CheckoutOrder {
			if a.CheckoutOrder < b.CheckoutOrder {
				return -1
			}
			return 1
		}
		if a.CommitUnix != b.CommitUnix {
			if a.CommitUnix > b.CommitUnix {
				return -1
			}
			return 1
		}
		pa := branchDefaultPriority(a.Name, a.Remote)
		pb := branchDefaultPriority(b.Name, b.Remote)
		if pa != pb {
			if pa < pb {
				return -1
			}
			return 1
		}
		return CompareNatural(a.Name, b.Name)
	}

	pa := branchDefaultPriority(a.Name, a.Remote)
	pb := branchDefaultPriority(b.Name, b.Remote)
	if pa != pb {
		if pa < pb {
			return -1
		}
		return 1
	}
	return CompareNatural(a.Name, b.Name)
}

// SortBranches returns a deterministically sorted copy of branches according to mode
// (BranchSortRecent or BranchSortName), always pinning the current branch first.
func SortBranches(branches []BranchInfo, mode BranchSortMode) []BranchInfo {
	out := append([]BranchInfo(nil), branches...)
	sort.SliceStable(out, func(i, j int) bool {
		return compareBranchInfo(out[i], out[j], mode) < 0
	})
	return out
}

// BuildSortedPrefixTree groups branches by '/' prefixes and sorts BOTH directories
// and leaves consistently according to mode (BranchSortRecent or BranchSortName).
// The returned PrefixNode.Items gives the unified display order so the currently
// checked-out branch (and recently checked-out branches in Recent mode) always
// float to the very top, even when nested inside a '/' prefix folder.
func BuildSortedPrefixTree(branches []BranchInfo, mode BranchSortMode) *PrefixNode {
	type tmpLeaf struct {
		leaf PrefixLeaf
		info BranchInfo
	}
	type tmpNode struct {
		name              string
		fullPath          string
		dirs              map[string]*tmpNode
		leaves            []tmpLeaf
		hasCurrent        bool
		hasFavorite       bool
		bestCheckoutOrder int
		maxCommitUnix     int64
		totalAhead        int
		totalBehind       int
		hasUnmerged       bool
	}
	root := &tmpNode{dirs: map[string]*tmpNode{}}
	for _, info := range branches {
		unmerged := !info.Current && !info.MergedIntoHead
		if info.Favorite {
			root.hasFavorite = true
		}
		root.totalAhead += info.Ahead
		root.totalBehind += info.Behind
		if unmerged {
			root.hasUnmerged = true
		}
		parts := strings.Split(info.Name, "/")
		cur := root
		accum := ""
		for i := 0; i < len(parts)-1; i++ {
			if accum == "" {
				accum = parts[i]
			} else {
				accum += "/" + parts[i]
			}
			next, ok := cur.dirs[parts[i]]
			if !ok {
				next = &tmpNode{name: parts[i], fullPath: accum, dirs: map[string]*tmpNode{}}
				cur.dirs[parts[i]] = next
			}
			if info.Current {
				next.hasCurrent = true
			}
			if info.Favorite {
				next.hasFavorite = true
			}
			if info.CheckoutOrder > 0 && (next.bestCheckoutOrder == 0 || info.CheckoutOrder < next.bestCheckoutOrder) {
				next.bestCheckoutOrder = info.CheckoutOrder
			}
			if info.CommitUnix > next.maxCommitUnix {
				next.maxCommitUnix = info.CommitUnix
			}
			next.totalAhead += info.Ahead
			next.totalBehind += info.Behind
			if unmerged {
				next.hasUnmerged = true
			}
			cur = next
		}
		cur.leaves = append(cur.leaves, tmpLeaf{
			leaf: PrefixLeaf{Leaf: parts[len(parts)-1], Full: info.Name},
			info: info,
		})
	}

	var toPublic func(n *tmpNode, depth int) *PrefixNode
	toPublic = func(n *tmpNode, depth int) *PrefixNode {
		sort.SliceStable(n.leaves, func(i, j int) bool {
			return compareBranchInfo(n.leaves[i].info, n.leaves[j].info, mode) < 0
		})
		leaves := make([]PrefixLeaf, len(n.leaves))
		for i, tl := range n.leaves {
			leaves[i] = tl.leaf
		}

		dirNodes := make([]*tmpNode, 0, len(n.dirs))
		for _, dn := range n.dirs {
			dirNodes = append(dirNodes, dn)
		}
		sort.SliceStable(dirNodes, func(i, j int) bool {
			a, b := dirNodes[i], dirNodes[j]
			if a.hasCurrent != b.hasCurrent {
				return a.hasCurrent
			}
			if a.hasFavorite != b.hasFavorite {
				return a.hasFavorite
			}
			if mode == BranchSortRecent {
				if (a.bestCheckoutOrder > 0) != (b.bestCheckoutOrder > 0) {
					return a.bestCheckoutOrder > 0
				}
				if a.bestCheckoutOrder > 0 && a.bestCheckoutOrder != b.bestCheckoutOrder {
					return a.bestCheckoutOrder < b.bestCheckoutOrder
				}
				if a.maxCommitUnix != b.maxCommitUnix {
					return a.maxCommitUnix > b.maxCommitUnix
				}
			}
			return CompareNatural(a.name, b.name) < 0
		})

		pubDirs := make([]*PrefixNode, len(dirNodes))
		for i, dn := range dirNodes {
			pubDirs[i] = toPublic(dn, depth+1)
		}

		// Build unified Items slice interleaving dirs & leaves cleanly.
		type rankedItem struct {
			item          PrefixItem
			isDir         bool
			hasCurrent    bool
			hasFavorite   bool
			checkoutOrder int
			commitUnix    int64
			defPrio       int
			sortName      string
		}
		ranked := make([]rankedItem, 0, len(pubDirs)+len(leaves))
		for i := range leaves {
			info := n.leaves[i].info
			lf := leaves[i]
			ranked = append(ranked, rankedItem{
				item:          PrefixItem{Leaf: &lf},
				isDir:         false,
				hasCurrent:    info.Current,
				hasFavorite:   info.Favorite,
				checkoutOrder: info.CheckoutOrder,
				commitUnix:    info.CommitUnix,
				defPrio:       branchDefaultPriority(info.Name, info.Remote),
				sortName:      lf.Leaf,
			})
		}
		for _, pd := range pubDirs {
			ranked = append(ranked, rankedItem{
				item:          PrefixItem{Dir: pd},
				isDir:         true,
				hasCurrent:    pd.HasCurrent,
				hasFavorite:   pd.HasFavorite,
				checkoutOrder: pd.BestCheckoutOrder,
				commitUnix:    pd.MaxCommitUnix,
				defPrio:       2,
				sortName:      pd.Name,
			})
		}
		sort.SliceStable(ranked, func(i, j int) bool {
			a, b := ranked[i], ranked[j]
			// 1. Current branch (or the prefix folder containing it) ALWAYS goes to the very top!
			if a.hasCurrent != b.hasCurrent {
				return a.hasCurrent
			}
			// 2. IDEA-style favorited branches (or folders containing favorites) pin right beneath Current.
			if a.hasFavorite != b.hasFavorite {
				return a.hasFavorite
			}
			if mode == BranchSortRecent {
				// 2. Recently checked-out branches/folders float right beneath current in exact switch order.
				if (a.checkoutOrder > 0) != (b.checkoutOrder > 0) {
					return a.checkoutOrder > 0
				}
				if a.checkoutOrder > 0 && a.checkoutOrder != b.checkoutOrder {
					return a.checkoutOrder < b.checkoutOrder
				}
				// 3. Remaining items sort by latest commit timestamp descending.
				if a.commitUnix != b.commitUnix {
					return a.commitUnix > b.commitUnix
				}
				if a.defPrio != b.defPrio {
					return a.defPrio < b.defPrio
				}
				if a.isDir != b.isDir {
					return !a.isDir
				}
				return CompareNatural(a.sortName, b.sortName) < 0
			}

			// Name A-Z mode: keep default branches (main/master) pinned right below current,
			// top-level leaves above folders at root (depth 0) and folders above leaves inside nested dirs.
			if a.defPrio != b.defPrio {
				return a.defPrio < b.defPrio
			}
			if a.isDir != b.isDir {
				if depth == 0 {
					return !a.isDir
				}
				return a.isDir
			}
			return CompareNatural(a.sortName, b.sortName) < 0
		})
		items := make([]PrefixItem, len(ranked))
		for i, r := range ranked {
			items[i] = r.item
		}

		return &PrefixNode{
			Name:              n.name,
			FullPath:          n.fullPath,
			HasCurrent:        n.hasCurrent,
			HasFavorite:       n.hasFavorite,
			BestCheckoutOrder: n.bestCheckoutOrder,
			MaxCommitUnix:     n.maxCommitUnix,
			TotalAhead:        n.totalAhead,
			TotalBehind:       n.totalBehind,
			HasUnmerged:       n.hasUnmerged,
			Dirs:              pubDirs,
			Leaves:            leaves,
			Items:             items,
		}
	}
	return toPublic(root, 0)
}

// BuildPrefixTree groups branch names by '/' prefixes into a naturally sorted tree (Winc Branch Tree).
func BuildPrefixTree(names []string) *PrefixNode {
	branches := make([]BranchInfo, len(names))
	for i, name := range names {
		branches[i] = BranchInfo{Name: name}
	}
	return BuildSortedPrefixTree(branches, BranchSortName)
}

func shortenRelTime(s string) string {
	s = strings.TrimSpace(s)
	repl := []struct{ old, nw string }{
		{" seconds ago", "s"},
		{" second ago", "s"},
		{" minutes ago", "m"},
		{" minute ago", "m"},
		{" hours ago", "h"},
		{" hour ago", "h"},
		{" days ago", "d"},
		{" day ago", "d"},
		{" weeks ago", "w"},
		{" week ago", "w"},
		{" months ago", "mo"},
		{" month ago", "mo"},
		{" years ago", "y"},
		{" year ago", "y"},
	}
	for _, x := range repl {
		if strings.HasSuffix(s, x.old) {
			return strings.TrimSuffix(s, x.old) + x.nw
		}
	}
	return s
}
