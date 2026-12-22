package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const gitCompareLogFormat = "--format=%m%x1f%h%x1f%H%x1f%P%x1f%D%x1f%an%x1f%ae%x1f%cr%x1f%aI%x1f%s%x1f%b%x1e"

// BranchCompareResult holds the result of comparing two Git refs (baseRef...targetRef),
// including exact total incoming/outgoing counts and cherry-pick equivalence marks.
type BranchCompareResult struct {
	BaseRef           string
	TargetRef         string
	IncomingCount     int // commits in TargetRef not in BaseRef (total via rev-list --count)
	OutgoingCount     int // commits in BaseRef not in TargetRef (total via rev-list --count)
	CherryPickedCount int // commits in returned set marked "=" (patch-equivalent)
	Commits           []Commit
}

// ReflogEntry describes one entry in the repository's HEAD reflog.
type ReflogEntry struct {
	Selector string // e.g. "HEAD@{0}"
	SHA      string
	FullSHA  string
	Action   string // e.g. "commit", "checkout", "reset", "rebase", "merge", "pull"
	Message  string // full %gs subject
	TimeAgo  string
	DateISO  string
}

const annotateRevListMaxCount = 20000

func (r *Repo) annotateCommitStatus(ctx context.Context, commits []Commit, branchFilter string, hasExtraRefs bool) {
	if len(commits) == 0 {
		return
	}

	var (
		outgoingSet = make(map[string]bool)
		incomingSet = make(map[string]bool)
		headSHA     string
		headErr     error
		curBranch   string
		preWG       sync.WaitGroup
	)
	gd, commonDir, diskOK := r.commonGitDir(ctx)
	diskHeadOK := false
	needUpstream := true
	if diskOK {
		if sha, branch, ok := readHeadRefAndSHA(gd, commonDir); ok {
			headSHA = sha
			curBranch = branch
			diskHeadOK = true
			needUpstream = hasBranchUpstreamConfig(commonDir, curBranch)
		}
	}
	if needUpstream {
		preWG.Add(2)
		go func() {
			defer preWG.Done()
			if out, err := r.run(ctx, "rev-list", "--max-count=500", "@{u}..HEAD"); err == nil {
				for _, line := range strings.Split(out, "\n") {
					if sha := strings.TrimSpace(line); sha != "" {
						outgoingSet[sha] = true
					}
				}
			}
		}()
		go func() {
			defer preWG.Done()
			if out, err := r.run(ctx, "rev-list", "--max-count=500", "HEAD..@{u}"); err == nil {
				for _, line := range strings.Split(out, "\n") {
					if sha := strings.TrimSpace(line); sha != "" {
						incomingSet[sha] = true
					}
				}
			}
		}()
	}
	if !diskHeadOK {
		preWG.Add(2)
		go func() {
			defer preWG.Done()
			out, err := r.run(ctx, "rev-parse", "--verify", "--quiet", "HEAD")
			headErr = err
			headSHA = strings.TrimSpace(out)
		}()
		go func() {
			defer preWG.Done()
			if out, err := r.run(ctx, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
				curBranch = strings.TrimSpace(out)
			}
		}()
	}
	preWG.Wait()

	if headErr != nil || headSHA == "" {
		return
	}

	if !hasExtraRefs && (branchFilter == "HEAD" || (curBranch != "" && branchFilter == curBranch)) {
		for i := range commits {
			sha := commits[i].FullSHA
			commits[i].InHead = true
			if sha != "" {
				commits[i].Incoming = incomingSet[sha]
				commits[i].Outgoing = outgoingSet[sha]
			}
		}
		return
	}

	notInHeadSet := make(map[string]bool)
	notInHeadVerified := false
	notInHeadTruncated := false
	seen := make(map[string]bool, len(commits))
	var stdin strings.Builder
	for _, c := range commits {
		if c.FullSHA == "" || seen[c.FullSHA] {
			continue
		}
		seen[c.FullSHA] = true
		stdin.WriteString(c.FullSHA)
		stdin.WriteByte('\n')
	}

	cherryPickedSet := make(map[string]bool)
	bf := strings.TrimSpace(branchFilter)
	needCherry := bf != "" && bf != "ALL" && bf != "--branches" && bf != "--remotes" && bf != "--tags" && bf != "HEAD" && bf != curBranch

	var midWG sync.WaitGroup
	if stdin.Len() > 0 {
		stdin.WriteString("^HEAD\n")
		stdinStr := stdin.String()
		midWG.Add(1)
		go func() {
			defer midWG.Done()
			maxArg := "--max-count=" + strconv.Itoa(annotateRevListMaxCount)
			if out, rErr := r.runWithStdin(ctx, stdinStr, "rev-list", maxArg, "--stdin"); rErr == nil {
				notInHeadVerified = true
				count := 0
				for _, line := range strings.Split(out, "\n") {
					if sha := strings.TrimSpace(line); sha != "" {
						notInHeadSet[sha] = true
						count++
					}
				}
				if count >= annotateRevListMaxCount {
					notInHeadTruncated = true
				}
			}
		}()
	}
	if needCherry {
		midWG.Add(1)
		go func() {
			defer midWG.Done()
			if ahead, behind, ok := r.HeadRelation(ctx, bf); ok && behind > 0 && ahead+behind <= 300 {
				if chOut, chErr := r.run(ctx, "cherry", "HEAD", bf); chErr == nil {
					for _, line := range strings.Split(chOut, "\n") {
						line = strings.TrimSpace(line)
						if strings.HasPrefix(line, "- ") {
							if sha := strings.TrimSpace(strings.TrimPrefix(line, "- ")); sha != "" {
								cherryPickedSet[sha] = true
							}
						}
					}
				}
			}
		}()
	}
	midWG.Wait()

	var resolvedInHead []int8
	if notInHeadVerified && notInHeadTruncated {
		resolvedInHead = r.resolveTruncatedAncestry(ctx, commits, headSHA, notInHeadSet, outgoingSet)
	}

	for i := range commits {
		sha := commits[i].FullSHA
		if sha == "" {
			continue
		}
		if notInHeadVerified {
			if notInHeadSet[sha] {
				commits[i].InHead = false
			} else if notInHeadTruncated {
				commits[i].InHead = resolvedInHead[i] > 0
			} else {
				commits[i].InHead = true
			}
		}
		commits[i].CherryPicked = !commits[i].InHead && cherryPickedSet[sha]
		commits[i].Incoming = incomingSet[sha]
		commits[i].Outgoing = outgoingSet[sha]
		if commits[i].Outgoing {
			commits[i].InHead = true
		}
	}
}

// resolveTruncatedAncestry resolves InHead status for commits when `rev-list --max-count`
// hits its cap, exploiting parent/child DAG propagation and a bounded concurrent worker pool
// instead of spawning O(N) serial `git merge-base --is-ancestor` subprocesses.
func (r *Repo) resolveTruncatedAncestry(
	ctx context.Context,
	commits []Commit,
	headSHA string,
	notInHeadSet map[string]bool,
	outgoingSet map[string]bool,
) []int8 {
	n := len(commits)
	state := make([]int8, n) // 0=unknown, +1=InHead, -1=!InHead
	idxBySHA := make(map[string]int, n)
	for i, c := range commits {
		if c.FullSHA != "" {
			if _, exists := idxBySHA[c.FullSHA]; !exists {
				idxBySHA[c.FullSHA] = i
			}
		}
	}

	// Build local in-window parent & child index adjacency lists.
	parents := make([][]int, n)
	children := make([][]int, n)
	for i, c := range commits {
		for _, pSHA := range c.Parents {
			if pIdx, ok := idxBySHA[pSHA]; ok && pIdx != i {
				parents[i] = append(parents[i], pIdx)
				children[pIdx] = append(children[pIdx], i)
			}
		}
	}

	propagateInHead := func(seeds []int) {
		queue := append([]int(nil), seeds...)
		for len(queue) > 0 {
			u := queue[0]
			queue = queue[1:]
			for _, pIdx := range parents[u] {
				if state[pIdx] == 0 {
					state[pIdx] = 1
					queue = append(queue, pIdx)
				}
			}
		}
	}
	propagateNotInHead := func(seeds []int) {
		queue := append([]int(nil), seeds...)
		for len(queue) > 0 {
			u := queue[0]
			queue = queue[1:]
			for _, cIdx := range children[u] {
				if state[cIdx] == 0 {
					state[cIdx] = -1
					queue = append(queue, cIdx)
				}
			}
		}
	}

	var inSeeds, outSeeds []int
	for i, c := range commits {
		sha := c.FullSHA
		if sha == "" {
			state[i] = -1
			continue
		}
		if notInHeadSet[sha] {
			state[i] = -1
			outSeeds = append(outSeeds, i)
		} else if sha == headSHA || outgoingSet[sha] {
			state[i] = 1
			inSeeds = append(inSeeds, i)
		}
	}
	propagateNotInHead(outSeeds)
	propagateInHead(inSeeds)

	// Iteratively probe only unresolved frontier tips (nodes with no unresolved child)
	// using up to 6 concurrent workers; each answer collapses whole chains via propagation.
	const maxWorkers = 6
	for {
		var frontier []int
		for i := 0; i < n; i++ {
			if state[i] != 0 {
				continue
			}
			hasUnknownChild := false
			for _, cIdx := range children[i] {
				if state[cIdx] == 0 {
					hasUnknownChild = true
					break
				}
			}
			if !hasUnknownChild {
				frontier = append(frontier, i)
			}
		}
		if len(frontier) == 0 {
			// Fallback if any unresolved node remained (e.g. defensive cycle guard).
			for i := 0; i < n; i++ {
				if state[i] == 0 {
					frontier = append(frontier, i)
				}
			}
		}
		if len(frontier) == 0 || (ctx != nil && ctx.Err() != nil) {
			break
		}

		results := make([]int8, len(frontier))
		workers := maxWorkers
		if len(frontier) < workers {
			workers = len(frontier)
		}
		jobs := make(chan int, len(frontier))
		for fi := range frontier {
			jobs <- fi
		}
		close(jobs)

		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for fi := range jobs {
					sha := commits[frontier[fi]].FullSHA
					if _, err := r.run(ctx, "merge-base", "--is-ancestor", sha, "HEAD"); err == nil {
						results[fi] = 1
					} else {
						results[fi] = -1
					}
				}
			}()
		}
		wg.Wait()

		var newIn, newOut []int
		for fi, idx := range frontier {
			res := results[fi]
			if res == 0 {
				res = -1
			}
			state[idx] = res
			if res > 0 {
				newIn = append(newIn, idx)
			} else {
				newOut = append(newOut, idx)
			}
		}
		propagateInHead(newIn)
		propagateNotInHead(newOut)
	}
	return state
}

// HeadRelation computes the exact commit delta between current HEAD and targetRef:
// aheadOfTarget = commits in HEAD not in targetRef;
// behindTarget  = commits in targetRef not in HEAD (unmerged into current branch).
func (r *Repo) HeadRelation(ctx context.Context, targetRef string) (aheadOfTarget, behindTarget int, ok bool) {
	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" {
		return 0, 0, false
	}
	out, err := r.run(ctx, "rev-list", "--left-right", "--count", "HEAD..."+targetRef)
	if err != nil {
		return 0, 0, false
	}
	fields := strings.Fields(out)
	if len(fields) < 2 {
		return 0, 0, false
	}
	ahead, err1 := strconv.Atoi(fields[0])
	behind, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return ahead, behind, true
}

// CompareBranchCommits compares baseRef (defaults to "HEAD") against targetRef using
// symmetric difference (baseRef...targetRef) with `--left-right --cherry-mark`.
// side may be "both" (or ""), "incoming" (--right-only), or "outgoing" (--left-only).
func (r *Repo) CompareBranchCommits(ctx context.Context, baseRef, targetRef, side string, limit int) (BranchCompareResult, error) {
	baseRef = strings.TrimSpace(baseRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" {
		return BranchCompareResult{}, fmt.Errorf("target ref is empty")
	}
	if limit <= 0 {
		limit = 120
	}

	res := BranchCompareResult{
		BaseRef:   baseRef,
		TargetRef: targetRef,
	}

	rangeExpr := baseRef + "..." + targetRef
	args := []string{
		"-c", "core.quotepath=false",
		"log",
		"-n", strconv.Itoa(limit),
		"--decorate=full",
		"--left-right",
		"--cherry-mark",
	}
	switch strings.ToLower(strings.TrimSpace(side)) {
	case "incoming":
		args = append(args, "--right-only")
	case "outgoing":
		args = append(args, "--left-only")
	}
	args = append(args, gitCompareLogFormat, rangeExpr)

	var (
		countOut string
		countErr error
		out      string
		logErr   error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		countOut, countErr = r.run(ctx, "rev-list", "--left-right", "--count", rangeExpr)
	}()
	go func() {
		defer wg.Done()
		out, logErr = r.run(ctx, args...)
	}()
	wg.Wait()

	if countErr != nil {
		return res, countErr
	}
	fields := strings.Fields(countOut)
	if len(fields) >= 2 {
		res.OutgoingCount, _ = strconv.Atoi(fields[0])
		res.IncomingCount, _ = strconv.Atoi(fields[1])
	}
	if logErr != nil {
		return res, logErr
	}

	commits := parseCompareLogRecords(out)
	if len(commits) == 0 {
		return res, nil
	}

	for _, c := range commits {
		if c.CherryState == "=" {
			res.CherryPickedCount++
		}
	}
	populateCommitChildren(commits)
	rows := ComputeCommitGraph(commits)
	for i := range commits {
		commits[i].Graph = rows[i]
		commits[i].Lane = rows[i].Column
	}
	res.Commits = commits
	return res, nil
}

func parseCompareLogRecords(out string) []Commit {
	records := strings.Split(out, "\x1e")
	commits := make([]Commit, 0, len(records))
	for _, rec := range records {
		rec = strings.TrimLeft(rec, "\r\n")
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 11)
		if len(parts) < 11 {
			continue
		}
		cherryState := strings.TrimSpace(parts[0])
		var parents []string
		if pStr := strings.TrimSpace(parts[3]); pStr != "" {
			parents = strings.Fields(pStr)
		}
		refs, decs := parseDecorations(parts[4])
		commits = append(commits, Commit{
			SHA:         strings.TrimSpace(parts[1]),
			FullSHA:     strings.TrimSpace(parts[2]),
			Parents:     parents,
			Refs:        refs,
			Decorations: decs,
			Author:      parts[5],
			AuthorEmail: parts[6],
			TimeAgo:     shortenRelTime(parts[7]),
			DateISO:     strings.TrimSpace(parts[8]),
			Subject:     strings.TrimRight(parts[9], "\r\n"),
			Body:        strings.TrimSpace(parts[10]),
			InHead:      cherryState == "<",
			CherryState: cherryState,
		})
	}
	return commits
}

// CommitContainingBranches returns local and remote branches containing sha,
// ordered with the active HEAD branch first, then local branches, then remote branches.
// Symbolic remote HEAD aliases (e.g. refs/remotes/origin/HEAD) are excluded.
func (r *Repo) CommitContainingBranches(ctx context.Context, sha string) ([]string, error) {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return nil, fmt.Errorf("commit sha is empty")
	}
	out, err := r.run(ctx, "for-each-ref", "--contains", sha,
		"--format=%(HEAD)%09%(refname)%09%(refname:short)",
		"refs/heads", "refs/remotes")
	if err != nil {
		return nil, err
	}

	var current, locals, remotes []string
	for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		headMark := strings.TrimSpace(parts[0])
		fullRef := strings.TrimSpace(parts[1])
		shortRef := strings.TrimSpace(parts[2])
		if shortRef == "" || strings.HasSuffix(fullRef, "/HEAD") {
			continue
		}
		switch {
		case headMark == "*":
			current = append(current, shortRef)
		case strings.HasPrefix(fullRef, "refs/heads/"):
			locals = append(locals, shortRef)
		case strings.HasPrefix(fullRef, "refs/remotes/"):
			remotes = append(remotes, shortRef)
		}
	}

	result := make([]string, 0, len(current)+len(locals)+len(remotes))
	result = append(result, current...)
	result = append(result, locals...)
	result = append(result, remotes...)
	return result, nil
}

// RestoreFileFromCommit checks out relPath as it existed at commit sha into the working tree & index.
func (r *Repo) RestoreFileFromCommit(ctx context.Context, sha, relPath string) error {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return fmt.Errorf("commit sha is empty")
	}
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	if rel == "" {
		return fmt.Errorf("file path is empty")
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(relPath) {
		return fmt.Errorf("refusing to restore unsafe path %q", relPath)
	}
	_, err := r.run(ctx, "checkout", sha, "--", literalPathspec(rel))
	return err
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

const rebaseSeqEditorBody = `FILE="$1"
TMP="$FILE.tmp"
FOUND=0
: > "$TMP"
while IFS= read -r line || [ -n "$line" ]; do
  case "$line" in
    "pick "*)
      rest="${line#pick }"
      sha="${rest%% *}"
      if [ -n "$sha" ]; then
        case "$TARGET_FULL" in
          "$sha"*)
            line="$ACTION $rest"
            FOUND=1
            ;;
        esac
      fi
      ;;
  esac
  printf '%s\n' "$line" >> "$TMP"
done < "$FILE"
if [ "$FOUND" -ne 1 ]; then
  rm -f "$TMP"
  echo "target commit $TARGET_FULL not found in rebase todo list" >&2
  exit 1
fi
mv "$TMP" "$FILE"
`

func (r *Repo) isMergeCommit(ctx context.Context, fullSHA string) bool {
	out, err := r.run(ctx, "rev-list", "--parents", "-n", "1", fullSHA)
	if err != nil {
		return false
	}
	// Format: <commit> <parent1> [<parent2> ...]
	return len(strings.Fields(out)) > 2
}

func (r *Repo) hasMergesBetween(ctx context.Context, ancestorSHA, tipRef string) bool {
	out, err := r.run(ctx, "rev-list", "--merges", "--count", ancestorSHA+".."+tipRef)
	if err != nil {
		return false
	}
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	return n > 0
}

func writeRebaseSeqEditorScript(dir, targetFullSHA, action string) (string, error) {
	scriptPath := filepath.Join(dir, "seq-editor.sh")
	script := "#!/bin/sh\nTARGET_FULL=" + shellQuote(targetFullSHA) + "\nACTION=" + shellQuote(action) + "\n" + rebaseSeqEditorBody
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		return "", err
	}
	return scriptPath, nil
}

// RewordCommit rewrites the commit message of sha (HEAD or any ancestor of HEAD).
// For HEAD, it amends in place without swallowing staged changes; for older ancestors,
// it runs a non-interactive `git rebase -i --autostash` with custom sequence & message editors.
func (r *Repo) RewordCommit(ctx context.Context, sha, newMessage string) error {
	sha = strings.TrimSpace(sha)
	newMessage = strings.TrimSpace(newMessage)
	if sha == "" {
		return fmt.Errorf("commit sha is empty")
	}
	if newMessage == "" {
		return fmt.Errorf("commit message is empty")
	}

	targetOut, err := r.run(ctx, "rev-parse", "--verify", sha+"^{commit}")
	if err != nil {
		return err
	}
	target := strings.TrimSpace(targetOut)

	headOut, err := r.run(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	head := strings.TrimSpace(headOut)

	if target == head {
		_, err := r.run(ctx, "commit", "--amend", "--only", "-m", newMessage)
		return err
	}

	if _, err := r.run(ctx, "merge-base", "--is-ancestor", target, "HEAD"); err != nil {
		return fmt.Errorf("commit %s is not an ancestor of HEAD: %w", shortSHA(target), err)
	}
	if r.isMergeCommit(ctx, target) {
		return fmt.Errorf("cannot reword non-HEAD merge commit %s without flattening merge history", shortSHA(target))
	}
	if r.hasMergesBetween(ctx, target, "HEAD") {
		return fmt.Errorf("cannot reword %s: merge commits exist between %s and HEAD", shortSHA(target), shortSHA(target))
	}

	rebaseBase := "--root"
	if parentOut, pErr := r.run(ctx, "rev-parse", "--verify", "--quiet", target+"^1"); pErr == nil {
		if parent := strings.TrimSpace(parentOut); parent != "" {
			rebaseBase = parent
		}
	}

	tmpDir, err := os.MkdirTemp("", "gode-reword-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	seqScript, err := writeRebaseSeqEditorScript(tmpDir, target, "reword")
	if err != nil {
		return err
	}

	msgFile := filepath.Join(tmpDir, "commit-msg.txt")
	if err := os.WriteFile(msgFile, []byte(newMessage+"\n"), 0o600); err != nil {
		return err
	}
	msgScript := filepath.Join(tmpDir, "msg-editor.sh")
	msgBody := fmt.Sprintf("#!/bin/sh\ncp %s \"$1\"\n", shellQuote(filepath.ToSlash(msgFile)))
	if err := os.WriteFile(msgScript, []byte(msgBody), 0o700); err != nil {
		return err
	}

	env := []string{
		"GIT_SEQUENCE_EDITOR=" + shellQuote(filepath.ToSlash(seqScript)),
		"GIT_EDITOR=" + shellQuote(filepath.ToSlash(msgScript)),
	}
	_, err = r.runWithEnv(ctx, env, "-c", "rebase.abbreviateCommands=false", "rebase", "-i", "--autostash", rebaseBase)
	return err
}

// FixupCommit creates a `fixup!` commit targeting sha from currently staged changes.
func (r *Repo) FixupCommit(ctx context.Context, sha string) error {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return fmt.Errorf("commit sha is empty")
	}
	_, err := r.run(ctx, "commit", "--fixup", sha)
	return err
}

// AutosquashRebase runs a non-interactive `git rebase -i --autosquash --autostash <baseRef>`.
// When baseRef is empty, it defaults to the merge-base of HEAD and @{u}.
func (r *Repo) AutosquashRebase(ctx context.Context, baseRef string) error {
	baseRef = strings.TrimSpace(baseRef)
	if baseRef == "" {
		out, err := r.run(ctx, "merge-base", "HEAD", "@{u}")
		if err != nil || strings.TrimSpace(out) == "" {
			return fmt.Errorf("no base ref specified and no upstream configured for autosquash rebase")
		}
		baseRef = strings.TrimSpace(out)
	} else if baseRef != "--root" && strings.HasPrefix(baseRef, "-") {
		return fmt.Errorf("invalid base ref %q", baseRef)
	}
	env := []string{
		"GIT_SEQUENCE_EDITOR=true",
		"GIT_EDITOR=true",
	}
	_, err := r.runWithEnv(ctx, env, "-c", "sequence.editor=true", "-c", "core.editor=true", "rebase", "-i", "--autosquash", "--autostash", baseRef)
	return err
}

// DropCommit removes commit sha from HEAD's history using a non-interactive `git rebase -i --autostash`.
func (r *Repo) DropCommit(ctx context.Context, sha string) error {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return fmt.Errorf("commit sha is empty")
	}

	targetOut, err := r.run(ctx, "rev-parse", "--verify", sha+"^{commit}")
	if err != nil {
		return err
	}
	target := strings.TrimSpace(targetOut)

	headOut, err := r.run(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	head := strings.TrimSpace(headOut)

	if _, err := r.run(ctx, "merge-base", "--is-ancestor", target, "HEAD"); err != nil {
		return fmt.Errorf("commit %s is not an ancestor of HEAD: %w", shortSHA(target), err)
	}
	if r.isMergeCommit(ctx, target) {
		return fmt.Errorf("cannot drop merge commit %s via linear rebase", shortSHA(target))
	}
	if r.hasMergesBetween(ctx, target, "HEAD") {
		return fmt.Errorf("cannot drop %s: merge commits exist between %s and HEAD", shortSHA(target), shortSHA(target))
	}

	rebaseBase := "--root"
	if parentOut, pErr := r.run(ctx, "rev-parse", "--verify", "--quiet", target+"^1"); pErr == nil && strings.TrimSpace(parentOut) != "" {
		rebaseBase = strings.TrimSpace(parentOut)
	} else if target == head {
		return fmt.Errorf("cannot drop the sole root commit")
	}

	tmpDir, err := os.MkdirTemp("", "gode-drop-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	seqScript, err := writeRebaseSeqEditorScript(tmpDir, target, "drop")
	if err != nil {
		return err
	}

	env := []string{
		"GIT_SEQUENCE_EDITOR=" + shellQuote(filepath.ToSlash(seqScript)),
		"GIT_EDITOR=true",
	}
	_, err = r.runWithEnv(ctx, env, "-c", "rebase.abbreviateCommands=false", "-c", "core.editor=true", "rebase", "-i", "--autostash", rebaseBase)
	return err
}

// Reflog returns up to limit recent HEAD reflog entries (defaulting to 60).
func (r *Repo) Reflog(ctx context.Context, limit int) ([]ReflogEntry, error) {
	if limit <= 0 {
		limit = 60
	}
	out, err := r.run(ctx, "log", "-g", "-n", strconv.Itoa(limit),
		"--format=%gd%x1f%h%x1f%H%x1f%gs%x1f%cr%x1f%aI%x1e", "HEAD")
	if err != nil {
		if strings.Contains(err.Error(), "does not have any commits") {
			return nil, nil
		}
		return nil, err
	}

	records := strings.Split(out, "\x1e")
	entries := make([]ReflogEntry, 0, len(records))
	for _, rec := range records {
		rec = strings.TrimLeft(rec, "\r\n")
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 6)
		if len(parts) < 6 {
			continue
		}
		msg := strings.TrimSpace(parts[3])
		entries = append(entries, ReflogEntry{
			Selector: strings.TrimSpace(parts[0]),
			SHA:      strings.TrimSpace(parts[1]),
			FullSHA:  strings.TrimSpace(parts[2]),
			Action:   parseReflogAction(msg),
			Message:  msg,
			TimeAgo:  shortenRelTime(parts[4]),
			DateISO:  strings.TrimSpace(parts[5]),
		})
	}
	return entries, nil
}

func parseReflogAction(msg string) string {
	idx := strings.IndexByte(msg, ':')
	if idx <= 0 {
		return "other"
	}
	prefix := strings.TrimSpace(msg[:idx])
	if sp := strings.IndexAny(prefix, " ("); sp > 0 {
		prefix = prefix[:sp]
	}
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if prefix == "" {
		return "other"
	}
	return prefix
}
