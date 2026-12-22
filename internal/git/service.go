package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Repo wraps Git CLI operations for a workspace directory. All methods are safe
// to call from background goroutines and honor context cancellation.
type Repo struct {
	root string
}

// hasGitRepoOnDisk walks from dir up to the filesystem root looking for a .git
// entry (directory or worktree/submodule gitfile) or bare repository markers
// (HEAD + objects). When GIT_DIR or GIT_WORK_TREE is set, it returns true so
// git CLI resolves the custom environment normally.
func hasGitRepoOnDisk(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_WORK_TREE") != "" {
		return true
	}
	cur, err := filepath.Abs(dir)
	if err != nil {
		return true
	}
	cur = filepath.Clean(cur)
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return true
		}
		if fi, err := os.Stat(filepath.Join(cur, "objects")); err == nil && fi.IsDir() {
			if _, err := os.Stat(filepath.Join(cur, "HEAD")); err == nil {
				return true
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// NewRepo returns a Repo rooted at dir (resolving the git top-level if inside a subdir).
func NewRepo(dir string) *Repo {
	r := &Repo{root: dir}
	if !hasGitRepoOnDisk(dir) {
		return r
	}
	// Fast path: when dir itself contains a valid .git entry and no custom
	// GIT_DIR/GIT_WORK_TREE override is active, dir is already the repository
	// top-level. Match `git rev-parse --show-toplevel` symlink normalization
	// without spawning a subprocess.
	if os.Getenv("GIT_DIR") == "" && os.Getenv("GIT_WORK_TREE") == "" && strings.TrimSpace(dir) != "" {
		dotGit := filepath.Join(dir, ".git")
		if info, err := os.Stat(dotGit); err == nil {
			validTop := false
			if info.IsDir() {
				if _, headErr := os.Stat(filepath.Join(dotGit, "HEAD")); headErr == nil {
					validTop = true
				}
			} else if data, err := os.ReadFile(dotGit); err == nil {
				line := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
				if raw, ok := strings.CutPrefix(line, "gitdir:"); ok && strings.TrimSpace(raw) != "" {
					validTop = true
				}
			}
			if validTop {
				if abs, err := filepath.Abs(dir); err == nil {
					if realPath, err := filepath.EvalSymlinks(abs); err == nil {
						abs = realPath
					}
					r.root = filepath.Clean(abs)
					return r
				}
			}
		}
	}
	if top, err := r.run(context.Background(), "rev-parse", "--show-toplevel"); err == nil {
		top = strings.TrimRight(top, "\r\n")
		if top != "" {
			r.root = top
		}
	}
	return r
}

// NewRepoAtDir returns a Repo bound strictly to dir without walking upward via
// `rev-parse --show-toplevel`. Used by GitStagePlan execution so staged paths
// always execute at the verified canonical directory rather than jumping to an
// ancestor repository.
func NewRepoAtDir(dir string) *Repo {
	return &Repo{root: dir}
}

// Root returns the repository top-level directory.
func (r *Repo) Root() string { return r.root }

// IsRepo reports whether root is inside a valid Git work tree.
func (r *Repo) IsRepo(ctx context.Context) bool {
	if !hasGitRepoOnDisk(r.root) {
		return false
	}
	out, err := r.run(ctx, "rev-parse", "--is-inside-work-tree")
	return err == nil && strings.TrimSpace(out) == "true"
}

// FileStatus represents one file's Git working-tree / index status.
type FileStatus struct {
	RelPath  string
	Code     string // "M", "A", "D", "R", "?", "U"
	Staged   bool
	Unstaged bool
	Conflict bool
}

// StashEntry represents one git stash entry.
type StashEntry struct {
	ID      string
	Index   int
	Message string
	TimeAgo string
}

// RepoOpKind identifies an in-progress multi-step Git repository operation.
type RepoOpKind string

const (
	RepoOpNone       RepoOpKind = ""
	RepoOpMerge      RepoOpKind = "merge"
	RepoOpRebase     RepoOpKind = "rebase"
	RepoOpCherryPick RepoOpKind = "cherry-pick"
	RepoOpRevert     RepoOpKind = "revert"
)

// RepoOpState reports whether the repository (or linked worktree) is mid-merge,
// mid-rebase, mid-cherry-pick, mid-revert, or has a present .git/index.lock file.
type RepoOpState struct {
	Kind             RepoOpKind
	Merging          bool
	Rebasing         bool
	CherryPicking    bool
	Reverting        bool
	CurrentStep      int       // For rebase: current step (1-based) when available
	TotalSteps       int       // For rebase: total steps when available
	Onto             string    // Best-effort label or short SHA of target ref
	IndexLocked      bool      // True when <git-dir>/index.lock currently exists on disk
	IndexLockPath    string    // Resolved path to <git-dir>/index.lock when IndexLocked is true
	IndexLockModTime time.Time // Last modification time of <git-dir>/index.lock
}

// InProgress reports whether any multi-step Git operation is currently active.
func (s RepoOpState) InProgress() bool {
	return s.Kind != RepoOpNone
}

// StatusSnapshot holds the full sidebar Git state.
type StatusSnapshot struct {
	IsRepo    bool
	Branch    string
	HeadSHA   string
	Upstream  string
	Ahead     int
	Behind    int
	Merging   bool
	OpState   RepoOpState
	Conflicts []FileStatus
	Staged    []FileStatus
	Unstaged  []FileStatus
	Stashes   []StashEntry
	Ignored   map[string]bool
}

var (
	repoIndexLocksMu sync.Mutex
	repoIndexLocks   = map[string]chan struct{}{}
)

func repoIndexLockChan(root string) chan struct{} {
	key := CanonicalPath(root)
	if key == "" {
		key = root
	}
	repoIndexLocksMu.Lock()
	defer repoIndexLocksMu.Unlock()
	ch, ok := repoIndexLocks[key]
	if !ok {
		ch = make(chan struct{}, 1)
		repoIndexLocks[key] = ch
	}
	return ch
}

func acquireRepoIndexLock(ctx context.Context, root string) (func(), error) {
	ch := repoIndexLockChan(root)
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func gitSubcommand(args []string) (sub, firstArg string) {
	skipNext := false
	for _, a := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if sub == "" {
			switch a {
			case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--config-env":
				skipNext = true
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			sub = a
			continue
		}
		if !strings.HasPrefix(a, "-") {
			firstArg = a
			break
		}
	}
	return sub, firstArg
}

func hasGitAddDryRun(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--dry-run" || a == "-n" {
			return true
		}
	}
	return false
}

// isIndexWriteCommand reports whether the Git subcommand mutates .git/index
// (and therefore requires exclusive access to .git/index.lock).
func isIndexWriteCommand(args []string) bool {
	sub, firstArg := gitSubcommand(args)
	switch sub {
	case "add":
		return !hasGitAddDryRun(args)
	case "checkout", "switch", "restore", "reset", "clean", "rm", "mv",
		"commit", "merge", "rebase", "cherry-pick", "revert", "pull",
		"apply", "am", "update-index", "read-tree", "write-tree":
		return true
	case "stash":
		return firstArg != "list" && firstArg != "show"
	default:
		return false
	}
}

// isReadOnlyGitCommand reports whether the Git invocation is strictly read-only
// and should set GIT_OPTIONAL_LOCKS=0 so Git never opportunistically creates
// .git/index.lock (for example, during background `git status` or `git diff`).
func isReadOnlyGitCommand(args []string) bool {
	sub, firstArg := gitSubcommand(args)
	switch sub {
	case "add":
		return hasGitAddDryRun(args)
	case "status", "diff", "log", "show", "ls-files", "rev-parse", "rev-list",
		"for-each-ref", "blame", "symbolic-ref", "show-ref", "merge-base",
		"cat-file", "ls-tree", "diff-tree", "check-ignore", "describe",
		"shortlog", "name-rev", "grep", "ls-remote":
		return true
	case "stash":
		return firstArg == "list" || firstArg == "show"
	case "worktree":
		return firstArg == "list"
	case "reflog":
		return firstArg == "" || firstArg == "show"
	case "remote":
		return firstArg == ""
	case "config":
		for _, a := range args {
			if a == "--get" || a == "--get-all" || a == "--list" || a == "-l" {
				return true
			}
		}
		return false
	case "branch", "tag":
		if firstArg == "" {
			return true
		}
		for _, a := range args {
			if a == "--list" || a == "-l" {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// IndexLockError reports a confirmed unwritten .git/index.lock conflict from
// Git itself (either during read-only preflight or when `git add` failed to
// acquire disk index.lock before mutating the index).
type IndexLockError struct {
	Err error
}

func (e *IndexLockError) Error() string {
	if e == nil || e.Err == nil {
		return "git index.lock conflict"
	}
	return e.Err.Error()
}

func (e *IndexLockError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsTypedIndexLockError reports whether err wraps a confirmed unwritten
// *IndexLockError (as opposed to arbitrary guard or path text that happens to
// mention "index.lock").
func IsTypedIndexLockError(err error) bool {
	var ilErr *IndexLockError
	return errors.As(err, &ilErr)
}

// StagePhase identifies the exact execution phase at which a guarded Git stage
// attempt failed, separating pre-start aborts from post-start failures and
// uncertain outcomes.
type StagePhase uint8

const (
	StagePhaseNone StagePhase = iota
	StagePhaseLockWait
	StagePhasePreflight
	StagePhaseFinalize
	StagePhaseStartFailed
	StagePhaseIndexLock
	StagePhaseCommandFailed
	StagePhaseCanceledAfterStart
)

func (p StagePhase) String() string {
	switch p {
	case StagePhaseLockWait:
		return "lock_wait"
	case StagePhasePreflight:
		return "preflight"
	case StagePhaseFinalize:
		return "finalize"
	case StagePhaseStartFailed:
		return "start_failed"
	case StagePhaseIndexLock:
		return "index_lock"
	case StagePhaseCommandFailed:
		return "command_failed"
	case StagePhaseCanceledAfterStart:
		return "canceled_after_start"
	default:
		return "none"
	}
}

// Started reports whether the failing attempt actually launched the Git
// subprocess via cmd.Start.
func (p StagePhase) Started() bool {
	return p == StagePhaseIndexLock || p == StagePhaseCommandFailed || p == StagePhaseCanceledAfterStart
}

// Uncertain reports whether the Git subprocess was started and interrupted
// before finishing cleanly, leaving index state potentially modified.
func (p StagePhase) Uncertain() bool {
	return p == StagePhaseCanceledAfterStart
}

// StageError annotates an error returned by StageWithSplitGuards with exact
// launch-phase metadata so callers can distinguish pre-start aborts, confirmed
// unwritten index.lock exhaustion, and post-start failures/cancellations.
type StageError struct {
	Phase         StagePhase
	Attempt       int
	ProcessStarts int
	Err           error
}

func (e *StageError) Error() string {
	if e == nil || e.Err == nil {
		return "git stage failed"
	}
	return e.Err.Error()
}

func (e *StageError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsIndexLockError reports whether err failed because Git could not acquire
// .git/index.lock (for example, due to a stale lock file left by a crashed process).
func IsIndexLockError(err error) bool {
	if err == nil {
		return false
	}
	if IsTypedIndexLockError(err) {
		return true
	}
	return isIndexLockConflict(err.Error())
}

func isIndexLockConflict(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "index.lock") &&
		(strings.Contains(lower, "file exists") || strings.Contains(lower, "unable to create"))
}

func withEnvKV(base []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+val)
}

func configureGitCmdCancel(cmd *exec.Cmd, isWrite bool) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Send interrupt first so git can cleanly remove lock files before exit.
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	if isWrite {
		cmd.WaitDelay = 1500 * time.Millisecond
	} else {
		cmd.WaitDelay = 300 * time.Millisecond
	}
}

func (r *Repo) run(ctx context.Context, args ...string) (string, error) {
	return r.runWithEnv(ctx, nil, args...)
}

func (r *Repo) runWithEnv(ctx context.Context, extraEnv []string, args ...string) (string, error) {
	return r.execGit(ctx, "", extraEnv, args...)
}

func (r *Repo) runWithStdin(ctx context.Context, stdin string, args ...string) (string, error) {
	return r.execGit(ctx, stdin, nil, args...)
}

var indexLockRetryDelays = []time.Duration{
	60 * time.Millisecond,
	120 * time.Millisecond,
	200 * time.Millisecond,
	300 * time.Millisecond,
}

func (r *Repo) execGit(ctx context.Context, stdin string, extraEnv []string, args ...string) (string, error) {
	return r.execGitWithAttemptGuard(ctx, stdin, extraEnv, nil, args...)
}

func (r *Repo) prepareGitCmd(
	ctx context.Context,
	stdin string,
	extraEnv []string,
	readOnly, indexWrite bool,
	args ...string,
) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	env := os.Environ()
	if len(extraEnv) > 0 {
		env = append(env, extraEnv...)
	}
	if readOnly {
		env = withEnvKV(env, "GIT_OPTIONAL_LOCKS", "0")
	}

	fullArgs := append([]string{"-C", r.root}, args...)
	cmd := exec.CommandContext(ctx, gitPath, fullArgs...)
	cmd.Env = env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	configureGitCmdCancel(cmd, indexWrite)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	return cmd, &stdout, &stderr, nil
}

func (r *Repo) execGitOnce(ctx context.Context, stdin string, extraEnv []string, readOnly, indexWrite bool, args ...string) (string, error) {
	cmd, stdout, stderr, err := r.prepareGitCmd(ctx, stdin, extraEnv, readOnly, indexWrite, args...)
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", fmt.Errorf("git %s: %v: %w", strings.Join(args, " "), err, ctxErr)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	err = cmd.Wait()
	if err == nil {
		return stdout.String(), nil
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = err.Error()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return stdout.String(), fmt.Errorf("git %s: %s: %w", strings.Join(args, " "), msg, ctxErr)
	}
	baseErr := fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	if isIndexLockConflict(stderr.String()) {
		return stdout.String(), &IndexLockError{Err: baseErr}
	}
	return stdout.String(), baseErr
}

func (r *Repo) execGitWithAttemptGuard(
	ctx context.Context,
	stdin string,
	extraEnv []string,
	onBeforeAttempt func(ctx context.Context, attempt int) error,
	args ...string,
) (string, error) {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}

	readOnly := isReadOnlyGitCommand(args)
	indexWrite := isIndexWriteCommand(args)

	maxAttempts := 1
	if indexWrite {
		maxAttempts = 1 + len(indexLockRetryDelays)
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}

		unlock := func() {}
		if indexWrite {
			var lockErr error
			unlock, lockErr = acquireRepoIndexLock(ctx, r.root)
			if lockErr != nil {
				return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), lockErr)
			}
		}

		if onBeforeAttempt != nil {
			if guardErr := onBeforeAttempt(ctx, attempt); guardErr != nil {
				unlock()
				if indexWrite && attempt < len(indexLockRetryDelays) && IsTypedIndexLockError(guardErr) && ctx.Err() == nil {
					timer := time.NewTimer(indexLockRetryDelays[attempt])
					select {
					case <-timer.C:
						continue
					case <-ctx.Done():
						timer.Stop()
						return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), ctx.Err())
					}
				}
				return "", guardErr
			}
		}

		stdout, err := r.execGitOnce(ctx, stdin, extraEnv, readOnly, indexWrite, args...)
		unlock()
		if err == nil {
			return stdout, nil
		}
		if indexWrite && attempt < len(indexLockRetryDelays) && IsTypedIndexLockError(err) && ctx.Err() == nil {
			timer := time.NewTimer(indexLockRetryDelays[attempt])
			select {
			case <-timer.C:
				continue
			case <-ctx.Done():
				timer.Stop()
				return stdout, fmt.Errorf("git %s: %w", strings.Join(args, " "), ctx.Err())
			}
		}
		return stdout, err
	}
	return "", nil
}

// gitDir resolves the repository's .git directory (handling linked worktrees accurately).
func (r *Repo) gitDir(ctx context.Context) (string, error) {
	if os.Getenv("GIT_DIR") == "" && strings.TrimSpace(r.root) != "" {
		dotGit := filepath.Join(r.root, ".git")
		if info, err := os.Stat(dotGit); err == nil {
			if info.IsDir() {
				if _, headErr := os.Stat(filepath.Join(dotGit, "HEAD")); headErr == nil {
					return filepath.Clean(dotGit), nil
				}
			} else if data, err := os.ReadFile(dotGit); err == nil {
				line := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
				if raw, ok := strings.CutPrefix(line, "gitdir:"); ok {
					gd := strings.TrimSpace(raw)
					if gd != "" {
						if !filepath.IsAbs(gd) {
							gd = filepath.Join(r.root, gd)
						}
						return filepath.Clean(gd), nil
					}
				}
			}
		}
	}
	out, err := r.run(ctx, "rev-parse", "--git-dir")
	if err != nil {
		return "", err
	}
	gd := strings.TrimRight(out, "\r\n")
	if gd == "" {
		return "", fmt.Errorf("empty git dir")
	}
	if !filepath.IsAbs(gd) {
		gd = filepath.Join(r.root, gd)
	}
	return filepath.Clean(gd), nil
}

// IndexLockPath returns the resolved <git-dir>/index.lock path for this
// repository or linked worktree.
func (r *Repo) IndexLockPath(ctx context.Context) (string, error) {
	gd, err := r.gitDir(ctx)
	if err != nil {
		return "", err
	}
	return filepath.Join(gd, "index.lock"), nil
}

// RemoveIndexLock deletes a stale <git-dir>/index.lock file after serializing
// against any in-process index-writing Git command. Returns nil if the lock
// file is already gone.
func (r *Repo) RemoveIndexLock(ctx context.Context) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	unlock, err := acquireRepoIndexLock(ctx, r.root)
	if err != nil {
		return err
	}
	defer unlock()

	lockPath, err := r.IndexLockPath(ctx)
	if err != nil {
		return err
	}
	if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", lockPath, err)
	}
	return nil
}

// RepoState inspects the resolved Git dir (supporting both normal repos and linked
// worktrees) to detect in-progress merge, rebase, cherry-pick, or revert operations,
// as well as any present index.lock file.
func (r *Repo) RepoState(ctx context.Context) RepoOpState {
	var state RepoOpState
	if !hasGitRepoOnDisk(r.root) {
		return state
	}
	gd, err := r.gitDir(ctx)
	if err != nil {
		return state
	}

	exists := func(parts ...string) bool {
		_, err := os.Stat(filepath.Join(append([]string{gd}, parts...)...))
		return err == nil
	}
	readTrim := func(parts ...string) string {
		data, err := os.ReadFile(filepath.Join(append([]string{gd}, parts...)...))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}

	// Rebase: canonical active markers are rebase-merge or rebase-apply directories.
	// Note: Git may leave REBASE_HEAD behind after rebase finishes (like ORIG_HEAD),
	// so REBASE_HEAD alone must NOT trigger Rebasing=true.
	if exists("rebase-merge") || exists("rebase-apply") {
		state.Rebasing = true
		state.Kind = RepoOpRebase
		if exists("rebase-merge") {
			state.CurrentStep, _ = strconv.Atoi(readTrim("rebase-merge", "msgnum"))
			state.TotalSteps, _ = strconv.Atoi(readTrim("rebase-merge", "end"))
			if onto := readTrim("rebase-merge", "onto"); onto != "" {
				state.Onto = shortSHA(onto)
			}
			if headName := readTrim("rebase-merge", "head-name"); headName != "" {
				headName = strings.TrimPrefix(headName, "refs/heads/")
				if state.Onto == "" {
					state.Onto = headName
				}
			}
		} else if exists("rebase-apply") {
			state.CurrentStep, _ = strconv.Atoi(readTrim("rebase-apply", "next"))
			state.TotalSteps, _ = strconv.Atoi(readTrim("rebase-apply", "last"))
			if onto := readTrim("rebase-apply", "onto"); onto != "" {
				state.Onto = shortSHA(onto)
			}
		}
		if state.Onto == "" {
			if rh := readTrim("REBASE_HEAD"); rh != "" {
				state.Onto = shortSHA(rh)
			}
		}
	}

	// Merge: MERGE_HEAD.
	if exists("MERGE_HEAD") {
		state.Merging = true
		if state.Kind == RepoOpNone {
			state.Kind = RepoOpMerge
			if msg := readTrim("MERGE_MSG"); msg != "" {
				first := strings.SplitN(msg, "\n", 2)[0]
				if idx := strings.Index(first, "'"); idx >= 0 {
					rest := first[idx+1:]
					if end := strings.Index(rest, "'"); end > 0 {
						state.Onto = rest[:end]
					}
				}
			}
			if state.Onto == "" {
				state.Onto = shortSHA(readTrim("MERGE_HEAD"))
			}
		}
	}

	// Cherry-pick: CHERRY_PICK_HEAD.
	if exists("CHERRY_PICK_HEAD") {
		state.CherryPicking = true
		if state.Kind == RepoOpNone {
			state.Kind = RepoOpCherryPick
			state.Onto = shortSHA(readTrim("CHERRY_PICK_HEAD"))
		}
	}

	// Revert: REVERT_HEAD.
	if exists("REVERT_HEAD") {
		state.Reverting = true
		if state.Kind == RepoOpNone {
			state.Kind = RepoOpRevert
			state.Onto = shortSHA(readTrim("REVERT_HEAD"))
		}
	}

	// Index lock: <git-dir>/index.lock (works for both main repo and linked worktrees).
	lockPath := filepath.Join(gd, "index.lock")
	if info, err := os.Stat(lockPath); err == nil && !info.IsDir() {
		state.IndexLocked = true
		state.IndexLockPath = lockPath
		state.IndexLockModTime = info.ModTime()
	}

	return state
}

func shortSHA(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// Status collects branch, ahead/behind, staged, unstaged, conflicts, operation state, stashes, and ignored paths.
func (r *Repo) Status(ctx context.Context) StatusSnapshot {
	return r.status(ctx, true)
}

// StatusFast collects the same working-tree/index status as Status but omits
// `--ignored=matching`, avoiding expensive scans of ignored directory trees
// (such as vendor/node_modules/build caches) during incremental status updates.
func (r *Repo) StatusFast(ctx context.Context) StatusSnapshot {
	return r.status(ctx, false)
}

func (r *Repo) status(ctx context.Context, includeIgnored bool) StatusSnapshot {
	snap := StatusSnapshot{Ignored: make(map[string]bool)}
	if !hasGitRepoOnDisk(r.root) {
		return snap
	}

	var (
		out      string
		err      error
		opState  RepoOpState
		stashes  []StashEntry
		statusWG sync.WaitGroup
	)
	statusWG.Add(3)
	go func() {
		defer statusWG.Done()
		args := []string{"--no-optional-locks", "-c", "core.quotepath=false", "status", "--porcelain=v2", "--branch"}
		if includeIgnored {
			args = append(args, "--ignored=matching")
		}
		out, err = r.run(ctx, args...)
	}()
	go func() {
		defer statusWG.Done()
		opState = r.RepoState(ctx)
	}()
	go func() {
		defer statusWG.Done()
		stashes = r.StashList(ctx)
	}()
	statusWG.Wait()

	if err != nil {
		if r.IsRepo(ctx) {
			snap.IsRepo = true
		}
		return snap
	}
	snap.IsRepo = true

	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "# branch.oid "):
			oid := strings.TrimSpace(strings.TrimPrefix(line, "# branch.oid "))
			if oid != "" && oid != "(initial)" {
				snap.HeadSHA = shortSHA(oid)
			}
		case strings.HasPrefix(line, "# branch.head "):
			snap.Branch = strings.TrimSpace(strings.TrimPrefix(line, "# branch.head "))
		case strings.HasPrefix(line, "# branch.upstream "):
			snap.Upstream = strings.TrimSpace(strings.TrimPrefix(line, "# branch.upstream "))
		case strings.HasPrefix(line, "# branch.ab "):
			fields := strings.Fields(strings.TrimPrefix(line, "# branch.ab "))
			for _, f := range fields {
				if strings.HasPrefix(f, "+") {
					snap.Ahead, _ = strconv.Atoi(strings.TrimPrefix(f, "+"))
				} else if strings.HasPrefix(f, "-") {
					snap.Behind, _ = strconv.Atoi(strings.TrimPrefix(f, "-"))
				}
			}
		case strings.HasPrefix(line, "u "):
			// Unmerged (conflict) entry: u <xy> <sub> <m1> <m2> <m3> <mW> <h1> <h2> <h3> <path>
			parts := strings.SplitN(line, " ", 11)
			if len(parts) == 11 {
				snap.Merging = true
				snap.Conflicts = append(snap.Conflicts, FileStatus{
					RelPath:  filepath.ToSlash(parts[10]),
					Code:     "U",
					Conflict: true,
				})
			}
		case strings.HasPrefix(line, "1 "):
			// Ordinary changed entry: 1 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <path>
			parts := strings.SplitN(line, " ", 9)
			if len(parts) == 9 {
				xy := parts[1]
				p := filepath.ToSlash(parts[8])
				if len(xy) >= 2 {
					if xy[0] != '.' {
						snap.Staged = append(snap.Staged, FileStatus{RelPath: p, Code: string(xy[0]), Staged: true})
					}
					if xy[1] != '.' {
						snap.Unstaged = append(snap.Unstaged, FileStatus{RelPath: p, Code: string(xy[1]), Unstaged: true})
					}
				}
			}
		case strings.HasPrefix(line, "2 "):
			// Renamed/copied entry: 2 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <X><score> <path>\t<origPath>
			parts := strings.SplitN(line, " ", 10)
			if len(parts) == 10 {
				xy := parts[1]
				p := parts[9]
				if tab := strings.IndexByte(p, '\t'); tab >= 0 {
					p = p[:tab]
				}
				p = filepath.ToSlash(p)
				if len(xy) >= 2 {
					if xy[0] != '.' {
						snap.Staged = append(snap.Staged, FileStatus{RelPath: p, Code: "R", Staged: true})
					}
					if xy[1] != '.' {
						snap.Unstaged = append(snap.Unstaged, FileStatus{RelPath: p, Code: string(xy[1]), Unstaged: true})
					}
				}
			}
		case strings.HasPrefix(line, "? "):
			p := strings.TrimSuffix(filepath.ToSlash(strings.TrimPrefix(line, "? ")), "/")
			snap.Unstaged = append(snap.Unstaged, FileStatus{RelPath: p, Code: "U", Unstaged: true})
		case strings.HasPrefix(line, "! "):
			p := strings.TrimSuffix(filepath.ToSlash(strings.TrimPrefix(line, "! ")), "/")
			if p != "" {
				snap.Ignored[p] = true
			}
		}
	}

	snap.OpState = opState
	if snap.OpState.Merging {
		snap.Merging = true
	}
	snap.Stashes = stashes
	return snap
}

// literalPathspecs turns repository-relative paths into literal pathspecs so
// names such as "a[1].go" never also match "a1.go" as a glob.
func literalPathspecs(relPaths []string) []string {
	out := make([]string, len(relPaths))
	for i, p := range relPaths {
		out[i] = literalPathspec(filepath.ToSlash(p))
	}
	return out
}

func (r *Repo) Stage(ctx context.Context, relPaths ...string) error {
	args := append([]string{"add", "--"}, literalPathspecs(relPaths)...)
	_, err := r.run(ctx, args...)
	return err
}

// StageOnce runs a single `git add -- <literalPathspecs>` attempt under the
// per-repo in-process index lock without internal index.lock retries.
func (r *Repo) StageOnce(ctx context.Context, relPaths ...string) error {
	if len(relPaths) == 0 {
		return fmt.Errorf("git add: empty path list")
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}
	args := append([]string{"add", "--"}, literalPathspecs(relPaths)...)
	unlock, err := acquireRepoIndexLock(ctx, r.root)
	if err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	defer unlock()
	_, err = r.execGitOnce(ctx, "", nil, false, true, args...)
	return err
}

// StageWithSplitGuards stages relPaths into the Git index using a strict
// two-phase launch protocol under the per-repo in-process index lock:
//  1. Acquire per-repo in-process index lock and check context cancellation.
//  2. Run preflight(ctx, attempt) (blocking read-only validation, dry-run,
//     post-dry-run I/O verification, watch draining, and policy checks).
//  3. Pre-construct the exact exec.Cmd (resolving git binary via PATH, args,
//     env, cancellation policy, and stdout/stderr buffers).
//  4. Run finalize() (strictly in-memory, non-blocking verification right
//     before launch — zero subprocesses, zero disk I/O, zero lock waits).
//  5. Immediately invoke cmd.Start() followed by cmd.Wait().
//
// Only confirmed unwritten disk index.lock conflicts (a typed *IndexLockError
// from preflight, or git add's own stderr reporting index.lock while ctx is
// uncanceled) release the repo index lock, sleep cancellably, and retry from
// step 1 with a fresh preflight and finalize. All errors are wrapped in
// *StageError so callers can distinguish pre-start aborts from post-start
// failures and uncertain cancellations.
func (r *Repo) StageWithSplitGuards(
	ctx context.Context,
	relPaths []string,
	preflight func(ctx context.Context, attempt int) error,
	finalize func() error,
) error {
	if len(relPaths) == 0 {
		return &StageError{
			Phase: StagePhasePreflight,
			Err:   fmt.Errorf("git add: empty path list"),
		}
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}

	args := append([]string{"add", "--"}, literalPathspecs(relPaths)...)
	maxAttempts := 1 + len(indexLockRetryDelays)
	processStarts := 0

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return &StageError{
				Phase:         StagePhaseLockWait,
				Attempt:       attempt,
				ProcessStarts: processStarts,
				Err:           fmt.Errorf("git %s: %w", strings.Join(args, " "), err),
			}
		}

		unlock, lockErr := acquireRepoIndexLock(ctx, r.root)
		if lockErr != nil {
			return &StageError{
				Phase:         StagePhaseLockWait,
				Attempt:       attempt,
				ProcessStarts: processStarts,
				Err:           fmt.Errorf("git %s: %w", strings.Join(args, " "), lockErr),
			}
		}
		if err := ctx.Err(); err != nil {
			unlock()
			return &StageError{
				Phase:         StagePhaseLockWait,
				Attempt:       attempt,
				ProcessStarts: processStarts,
				Err:           fmt.Errorf("git %s: %w", strings.Join(args, " "), err),
			}
		}

		if preflight != nil {
			if preErr := preflight(ctx, attempt); preErr != nil {
				unlock()
				if attempt < len(indexLockRetryDelays) && IsTypedIndexLockError(preErr) && ctx.Err() == nil {
					timer := time.NewTimer(indexLockRetryDelays[attempt])
					select {
					case <-timer.C:
						continue
					case <-ctx.Done():
						timer.Stop()
						return &StageError{
							Phase:         StagePhaseLockWait,
							Attempt:       attempt,
							ProcessStarts: processStarts,
							Err:           fmt.Errorf("git %s: %w", strings.Join(args, " "), ctx.Err()),
						}
					}
				}
				return &StageError{
					Phase:         StagePhasePreflight,
					Attempt:       attempt,
					ProcessStarts: processStarts,
					Err:           preErr,
				}
			}
		}

		// Pre-construct the exact command (PATH lookup, env, args, cancel policy,
		// output buffers) BEFORE running the non-blocking finalize check so
		// cmd.Start() executes immediately after finalize() returns nil.
		cmd, _, stderr, prepErr := r.prepareGitCmd(ctx, "", nil, false, true, args...)
		if prepErr != nil {
			unlock()
			phase := StagePhaseStartFailed
			if ctx.Err() != nil {
				phase = StagePhaseFinalize
			}
			return &StageError{
				Phase:         phase,
				Attempt:       attempt,
				ProcessStarts: processStarts,
				Err:           prepErr,
			}
		}

		if err := ctx.Err(); err != nil {
			unlock()
			return &StageError{
				Phase:         StagePhaseFinalize,
				Attempt:       attempt,
				ProcessStarts: processStarts,
				Err:           fmt.Errorf("git %s: %w", strings.Join(args, " "), err),
			}
		}
		if finalize != nil {
			if finErr := finalize(); finErr != nil {
				unlock()
				return &StageError{
					Phase:         StagePhaseFinalize,
					Attempt:       attempt,
					ProcessStarts: processStarts,
					Err:           finErr,
				}
			}
		}

		// Single launch point immediately following strictly non-blocking finalize.
		if startErr := cmd.Start(); startErr != nil {
			unlock()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return &StageError{
					Phase:         StagePhaseStartFailed,
					Attempt:       attempt,
					ProcessStarts: processStarts,
					Err:           fmt.Errorf("git %s: %v: %w", strings.Join(args, " "), startErr, ctxErr),
				}
			}
			return &StageError{
				Phase:         StagePhaseStartFailed,
				Attempt:       attempt,
				ProcessStarts: processStarts,
				Err:           fmt.Errorf("git %s: %w", strings.Join(args, " "), startErr),
			}
		}
		processStarts++

		waitErr := cmd.Wait()
		unlock()
		if waitErr == nil {
			return nil
		}

		rawStderr := stderr.String()
		msg := strings.TrimSpace(rawStderr)
		if msg == "" {
			msg = waitErr.Error()
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return &StageError{
				Phase:         StagePhaseCanceledAfterStart,
				Attempt:       attempt,
				ProcessStarts: processStarts,
				Err:           fmt.Errorf("git %s: %s: %w", strings.Join(args, " "), msg, ctxErr),
			}
		}
		if isIndexLockConflict(rawStderr) {
			lockErr := &IndexLockError{Err: fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)}
			if attempt < len(indexLockRetryDelays) {
				timer := time.NewTimer(indexLockRetryDelays[attempt])
				select {
				case <-timer.C:
					continue
				case <-ctx.Done():
					timer.Stop()
					return &StageError{
						Phase:         StagePhaseLockWait,
						Attempt:       attempt,
						ProcessStarts: processStarts,
						Err:           fmt.Errorf("git %s: %w", strings.Join(args, " "), ctx.Err()),
					}
				}
			}
			return &StageError{
				Phase:         StagePhaseIndexLock,
				Attempt:       attempt,
				ProcessStarts: processStarts,
				Err:           lockErr,
			}
		}
		return &StageError{
			Phase:         StagePhaseCommandFailed,
			Attempt:       attempt,
			ProcessStarts: processStarts,
			Err:           fmt.Errorf("git %s: %s", strings.Join(args, " "), msg),
		}
	}
	return nil
}

// StageWithAttemptGuard stages relPaths into the Git index with cancellable
// index.lock retry backoff, invoking onBeforeAttempt AFTER acquiring the
// per-repo in-process index lock and BEFORE EVERY `git add` attempt (attempt 0
// and every retry after backoff). It delegates to StageWithSplitGuards.
//
// Because onBeforeAttempt executes while the per-repo in-process index lock is
// held, callers MUST NOT invoke Repo.Stage or any other index-writing Repo
// method on the same repository inside onBeforeAttempt. Read-only helpers such
// as DryRunStage and IndexedEntriesMatch do not acquire the per-repo index lock.
func (r *Repo) StageWithAttemptGuard(ctx context.Context, relPaths []string, onBeforeAttempt func(ctx context.Context, attempt int) error) error {
	return r.StageWithSplitGuards(ctx, relPaths, onBeforeAttempt, nil)
}

// DryRunStage performs a read-only `git add --dry-run -- <literalPathspecs>`
// pre-flight validation (with GIT_OPTIONAL_LOCKS=0 and without acquiring the
// in-process per-repo index lock, so it is safe to call from a StageWithAttemptGuard
// verification callback without re-entering the index lock).
func (r *Repo) DryRunStage(ctx context.Context, relPaths ...string) error {
	if len(relPaths) == 0 {
		return fmt.Errorf("git add --dry-run: empty path list")
	}
	args := append([]string{"add", "--dry-run", "--"}, literalPathspecs(relPaths)...)
	_, err := r.run(ctx, args...)
	return err
}

// HasIndexEntry reports whether relPath (interpreted strictly as a literal
// repository-relative path without glob expansion or whitespace trimming)
// currently exists in the Git index, including deleted files, symlinks, or
// deleted directory descendants.
func (r *Repo) HasIndexEntry(ctx context.Context, relPath string) (bool, error) {
	if relPath == "" {
		return false, nil
	}
	matched, err := r.IndexedEntriesMatch(ctx, []string{relPath})
	if err != nil {
		return false, err
	}
	return matched[relPath], nil
}

// IndexedEntriesMatch batch-queries the Git index using literalPathspecs for
// all relPaths in a single read-only `git ls-files --stage -z` invocation,
// returning a map from each input relPath to whether an exact entry OR a
// descendant entry beneath that directory exists in the Git index. Real Git
// errors (e.g. corrupt index, missing repo, canceled context) are always
// returned rather than conflated with "not found in index".
func (r *Repo) IndexedEntriesMatch(ctx context.Context, relPaths []string) (map[string]bool, error) {
	res := make(map[string]bool, len(relPaths))
	if len(relPaths) == 0 {
		return res, nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
	}
	// Normalize slashes for pathspec lookup while preserving significant spaces.
	type queryEntry struct {
		raw  string
		norm string // slash-separated without trailing '/'
	}
	queries := make([]queryEntry, 0, len(relPaths))
	specs := make([]string, 0, len(relPaths))
	for _, raw := range relPaths {
		if raw == "" {
			continue
		}
		norm := strings.TrimSuffix(filepath.ToSlash(raw), "/")
		if norm == "" {
			continue
		}
		queries = append(queries, queryEntry{raw: raw, norm: norm})
		specs = append(specs, literalPathspec(norm))
	}
	if len(specs) == 0 {
		return res, nil
	}
	args := append([]string{"ls-files", "--stage", "-z", "--"}, specs...)
	out, err := r.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return res, nil
	}
	for out != "" {
		rec, rest, ok := strings.Cut(out, "\x00")
		if !ok {
			rec = out
			out = ""
		} else {
			out = rest
		}
		if rec == "" {
			continue
		}
		_, name, hasTab := strings.Cut(rec, "\t")
		if !hasTab || name == "" {
			continue
		}
		name = filepath.ToSlash(name)
		for _, q := range queries {
			if res[q.raw] {
				continue
			}
			if name == q.norm || strings.HasPrefix(name, q.norm+"/") {
				res[q.raw] = true
			}
		}
	}
	return res, nil
}

func (r *Repo) StageAll(ctx context.Context) error {
	_, err := r.run(ctx, "add", "-A")
	return err
}

func (r *Repo) Unstage(ctx context.Context, relPaths ...string) error {
	args := append([]string{"reset", "HEAD", "--"}, literalPathspecs(relPaths)...)
	_, err := r.run(ctx, args...)
	return err
}

func (r *Repo) UnstageAll(ctx context.Context) error {
	_, err := r.run(ctx, "reset", "HEAD")
	return err
}

// DiscardUntracked safely removes an untracked file or directory via `git clean -fd -- <relPath>`.
func (r *Repo) DiscardUntracked(ctx context.Context, relPath string) error {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(relPath)))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(relPath) {
		return fmt.Errorf("refusing to clean unsafe path %q", relPath)
	}
	_, err := r.run(ctx, "clean", "-fd", "--", literalPathspec(clean))
	return err
}

// Discard restores a tracked file from the index or cleans an untracked file/directory.
func (r *Repo) Discard(ctx context.Context, relPath string) error {
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	if rel == "" {
		return fmt.Errorf("discard path is empty")
	}
	// Check whether path is tracked in index; if not, clean safely with -fd.
	if ls, err := r.run(ctx, "ls-files", "--error-unmatch", "--", literalPathspec(rel)); err != nil || strings.TrimSpace(ls) == "" {
		return r.DiscardUntracked(ctx, rel)
	}
	_, err := r.run(ctx, "checkout", "--", literalPathspec(rel))
	return err
}

// DiscardFile is an alias for Discard that safely restores tracked files or cleans untracked paths.
func (r *Repo) DiscardFile(ctx context.Context, relPath string) error {
	return r.Discard(ctx, relPath)
}

func (r *Repo) Commit(ctx context.Context, msg string, amend bool) error {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return fmt.Errorf("commit message is empty")
	}
	args := []string{"commit", "-m", msg}
	if amend {
		args = append(args, "--amend")
	}
	_, err := r.run(ctx, args...)
	return err
}

// CommitAndPush commits staged changes and pushes to the configured upstream,
// automatically setting `-u <remote> <branch>` when no upstream is configured yet.
func (r *Repo) CommitAndPush(ctx context.Context, msg string, amend bool) error {
	if err := r.Commit(ctx, msg, amend); err != nil {
		return err
	}
	// Check if current branch has an upstream configured.
	if _, err := r.run(ctx, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); err == nil {
		if err := r.Push(ctx); err != nil {
			return fmt.Errorf("committed, but push failed: %w", err)
		}
		return nil
	}

	brOut, err := r.run(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	branch := strings.TrimSpace(brOut)
	if err != nil || branch == "" || branch == "HEAD" {
		return fmt.Errorf("committed, but cannot push detached HEAD without upstream")
	}

	remote := "origin"
	if remOut, rErr := r.run(ctx, "remote"); rErr == nil {
		remotes := strings.Fields(remOut)
		hasOrigin := false
		for _, rem := range remotes {
			if rem == "origin" {
				hasOrigin = true
				break
			}
		}
		if !hasOrigin && len(remotes) > 0 {
			remote = remotes[0]
		}
	}

	if _, err := r.run(ctx, "push", "-u", remote, branch); err != nil {
		return fmt.Errorf("committed, but push failed: %w", err)
	}
	return nil
}

// commonGitDir resolves both the repository's git-dir and common-dir (handling
// linked worktrees) without spawning git. Returns ok=false when custom env vars
// or the reftable ref backend are in use so callers fall back to git CLI.
func (r *Repo) commonGitDir(ctx context.Context) (gd, common string, ok bool) {
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_COMMON_DIR") != "" {
		return "", "", false
	}
	gd, err := r.gitDir(ctx)
	if err != nil {
		return "", "", false
	}
	common = gd
	if data, err := os.ReadFile(filepath.Join(gd, "commondir")); err == nil {
		if rel := strings.TrimSpace(string(data)); rel != "" {
			if filepath.IsAbs(rel) {
				common = filepath.Clean(rel)
			} else {
				common = filepath.Clean(filepath.Join(gd, rel))
			}
		}
	}
	if _, err := os.Stat(filepath.Join(common, "reftable")); err == nil {
		return "", "", false
	}
	return gd, common, true
}

// hasRefsUnder reports whether a repository has any loose or packed refs under
// refPrefix (e.g. "refs/remotes" or "refs/tags"). Returns true whenever uncertain.
func hasRefsUnder(commonDir, refPrefix string) bool {
	dir := filepath.Join(commonDir, filepath.FromSlash(refPrefix))
	entries, err := os.ReadDir(dir)
	if err == nil {
		if len(entries) > 0 {
			return true
		}
	} else if !os.IsNotExist(err) {
		return true
	}
	data, err := os.ReadFile(filepath.Join(commonDir, "packed-refs"))
	if err == nil {
		return bytes.Contains(data, []byte(refPrefix+"/"))
	}
	return !os.IsNotExist(err)
}

func isHexSHA(s string) bool {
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

// readHeadRefAndSHA resolves HEAD's full commit SHA and current branch name
// directly from disk when stored as a loose or packed ref. Returns ok=false for
// unborn branches or unexpected formats so callers fall back to git CLI.
func readHeadRefAndSHA(gd, common string) (headSHA, curBranch string, ok bool) {
	raw, err := os.ReadFile(filepath.Join(gd, "HEAD"))
	if err != nil {
		return "", "", false
	}
	line := strings.TrimSpace(string(raw))
	if ref, isSym := strings.CutPrefix(line, "ref:"); isSym {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return "", "", false
		}
		if b, isHead := strings.CutPrefix(ref, "refs/heads/"); isHead {
			curBranch = b
		}
		if loose, err := os.ReadFile(filepath.Join(common, filepath.FromSlash(ref))); err == nil {
			sha := strings.TrimSpace(string(loose))
			if isHexSHA(sha) {
				return sha, curBranch, true
			}
		}
		if packed, err := os.ReadFile(filepath.Join(common, "packed-refs")); err == nil {
			for _, pl := range strings.Split(string(packed), "\n") {
				pl = strings.TrimSpace(pl)
				if pl == "" || pl[0] == '#' || pl[0] == '^' {
					continue
				}
				fields := strings.Fields(pl)
				if len(fields) >= 2 && fields[1] == ref && isHexSHA(fields[0]) {
					return fields[0], curBranch, true
				}
			}
		}
		return "", "", false
	}
	if isHexSHA(line) {
		return line, "", true
	}
	return "", "", false
}

// hasBranchUpstreamConfig reports whether local .git/config configures an
// upstream merge/remote section for branch. Returns true whenever uncertain.
func hasBranchUpstreamConfig(common, branch string) bool {
	if branch == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(common, "config"))
	if err != nil {
		return true
	}
	return bytes.Contains(data, []byte(`[branch "`+branch+`"]`))
}

// hasStashRefOnDisk reports whether a repository might have any stash entries
// without spawning `git stash list`. Returns true whenever uncertain (e.g.
// reftable backend or read error) so the caller falls back to git CLI.
func (r *Repo) hasStashRefOnDisk(ctx context.Context) bool {
	_, commonDir, ok := r.commonGitDir(ctx)
	if !ok {
		return true
	}
	if _, err := os.Stat(filepath.Join(commonDir, "refs", "stash")); err == nil {
		return true
	} else if !os.IsNotExist(err) {
		return true
	}
	if data, err := os.ReadFile(filepath.Join(commonDir, "packed-refs")); err == nil {
		return bytes.Contains(data, []byte("refs/stash"))
	} else if !os.IsNotExist(err) {
		return true
	}
	return false
}

func (r *Repo) StashList(ctx context.Context) []StashEntry {
	if !hasGitRepoOnDisk(r.root) || !r.hasStashRefOnDisk(ctx) {
		return nil
	}
	out, err := r.run(ctx, "stash", "list", "--format=%gd\t%cr\t%s")
	if err != nil {
		return nil
	}
	var list []StashEntry
	for idx, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		list = append(list, StashEntry{
			ID:      parts[0],
			Index:   idx,
			TimeAgo: parts[1],
			Message: parts[2],
		})
	}
	return list
}

func (r *Repo) StashSave(ctx context.Context, msg string) error {
	args := []string{"stash", "push", "-u"}
	if strings.TrimSpace(msg) != "" {
		args = append(args, "-m", strings.TrimSpace(msg))
	}
	_, err := r.run(ctx, args...)
	return err
}

func (r *Repo) StashPop(ctx context.Context, id string) error {
	if id == "" {
		id = "stash@{0}"
	}
	_, err := r.run(ctx, "stash", "pop", id)
	return err
}

func (r *Repo) StashApply(ctx context.Context, id string) error {
	if id == "" {
		id = "stash@{0}"
	}
	_, err := r.run(ctx, "stash", "apply", id)
	return err
}

func (r *Repo) StashDrop(ctx context.Context, id string) error {
	if id == "" {
		id = "stash@{0}"
	}
	_, err := r.run(ctx, "stash", "drop", id)
	return err
}

func (r *Repo) Fetch(ctx context.Context) error {
	_, err := r.run(ctx, "fetch", "--all", "--prune")
	return err
}

// HasRemotes reports whether this repository has at least one configured Git remote.
func (r *Repo) HasRemotes(ctx context.Context) bool {
	out, err := r.run(ctx, "remote")
	return err == nil && strings.TrimSpace(out) != ""
}

// FetchNonInteractive runs `git fetch --all --prune` with interactive prompts
// disabled so background auto-fetch can never hang waiting for credentials.
// Returns (false, nil) immediately when no remote is configured; stdout/stderr
// are captured internally and never written to process logs.
func (r *Repo) FetchNonInteractive(ctx context.Context) (bool, error) {
	if !r.HasRemotes(ctx) {
		return false, nil
	}
	env := []string{
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
	}
	if os.Getenv("GIT_SSH_COMMAND") == "" {
		env = append(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	_, err := r.runWithEnv(ctx, env, "fetch", "--all", "--prune")
	return true, err
}

// PullStrategy selects how `git pull` reconciles upstream changes with local commits.
type PullStrategy string

const (
	PullStrategyAuto   PullStrategy = ""
	PullStrategyMerge  PullStrategy = "merge"
	PullStrategyRebase PullStrategy = "rebase"
	PullStrategyFFOnly PullStrategy = "ff-only"
)

// IsDivergentPullError reports whether err represents a Git divergent-branch
// or non-fast-forward pull failure that requires choosing merge vs rebase.
func IsDivergentPullError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"reconcile divergent branches",
		"diverging branches",
		"not possible to fast-forward",
		"cannot fast-forward",
		"non-fast-forward",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// PullWithStrategy pulls from the configured upstream using the requested reconciliation strategy.
func (r *Repo) PullWithStrategy(ctx context.Context, strategy PullStrategy) error {
	switch PullStrategy(strings.ToLower(strings.TrimSpace(string(strategy)))) {
	case PullStrategyMerge:
		_, err := r.run(ctx, "pull", "--no-rebase")
		return err
	case PullStrategyRebase:
		_, err := r.run(ctx, "pull", "--rebase", "--autostash")
		return err
	case PullStrategyFFOnly:
		_, err := r.run(ctx, "pull", "--ff-only")
		return err
	default:
		_, err := r.run(ctx, "pull")
		return err
	}
}

func (r *Repo) Pull(ctx context.Context) error {
	return r.PullWithStrategy(ctx, PullStrategyAuto)
}

func (r *Repo) Push(ctx context.Context) error {
	_, err := r.run(ctx, "push")
	return err
}

func validateGitArg(kind, val string) (string, error) {
	v := strings.TrimSpace(val)
	if v == "" {
		return "", fmt.Errorf("%s is empty", kind)
	}
	if strings.HasPrefix(v, "-") || strings.ContainsAny(v, "\x00\n\r") {
		return "", fmt.Errorf("invalid %s %q", kind, v)
	}
	return v, nil
}

func safeRepoFilePath(root, relPath string) (string, error) {
	rel := strings.TrimSpace(relPath)
	if rel == "" || filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid repository relative path %q", relPath)
	}
	cleanRoot := filepath.Clean(root)
	abs := filepath.Clean(filepath.Join(cleanRoot, filepath.FromSlash(rel)))
	r, err := filepath.Rel(cleanRoot, abs)
	if err != nil || r == "." || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes repository root", relPath)
	}
	return abs, nil
}

func (r *Repo) CherryPick(ctx context.Context, sha string) error {
	sha, err := validateGitArg("commit sha", sha)
	if err != nil {
		return err
	}
	_, err = r.runWithEnv(ctx, []string{"GIT_EDITOR=true"}, "-c", "core.editor=true", "cherry-pick", sha)
	return err
}

// CherryPickContinue continues an in-progress cherry-pick non-interactively after conflicts are resolved.
func (r *Repo) CherryPickContinue(ctx context.Context) error {
	_, err := r.runWithEnv(ctx, []string{"GIT_EDITOR=true"}, "-c", "core.editor=true", "cherry-pick", "--continue")
	return err
}

// CherryPickAbort aborts an in-progress cherry-pick operation.
func (r *Repo) CherryPickAbort(ctx context.Context) error {
	_, err := r.run(ctx, "cherry-pick", "--abort")
	return err
}

// MergeContinue completes an in-progress merge non-interactively after conflicts are resolved.
func (r *Repo) MergeContinue(ctx context.Context) error {
	_, err := r.runWithEnv(ctx, []string{"GIT_EDITOR=true"}, "-c", "core.editor=true", "merge", "--continue")
	return err
}

// MergeAbort aborts an in-progress merge operation.
func (r *Repo) MergeAbort(ctx context.Context) error {
	_, err := r.run(ctx, "merge", "--abort")
	return err
}

// Rebase replays commits from the current branch onto the specified ref.
func (r *Repo) Rebase(ctx context.Context, onto string) error {
	onto, err := validateGitArg("rebase target", onto)
	if err != nil {
		return err
	}
	_, err = r.run(ctx, "rebase", onto)
	return err
}

// RebaseAbort aborts an in-progress rebase operation.
func (r *Repo) RebaseAbort(ctx context.Context) error {
	_, err := r.run(ctx, "rebase", "--abort")
	return err
}

// RebaseContinue continues an in-progress rebase non-interactively after conflicts are resolved.
func (r *Repo) RebaseContinue(ctx context.Context) error {
	_, err := r.runWithEnv(ctx, []string{"GIT_EDITOR=true"}, "-c", "core.editor=true", "rebase", "--continue")
	return err
}

// RebaseSkip skips the current conflicting commit during an in-progress rebase.
func (r *Repo) RebaseSkip(ctx context.Context) error {
	_, err := r.runWithEnv(ctx, []string{"GIT_EDITOR=true"}, "-c", "core.editor=true", "rebase", "--skip")
	return err
}

// Reset resets HEAD to ref using mode ("soft", "mixed", or "hard").
func (r *Repo) Reset(ctx context.Context, ref string, mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "soft", "mixed", "hard":
	default:
		return fmt.Errorf("invalid reset mode %q (must be soft, mixed, or hard)", mode)
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = "HEAD"
	} else {
		var err error
		ref, err = validateGitArg("reset ref", ref)
		if err != nil {
			return err
		}
	}
	// The trailing "--" forces ref to be a revision: a missing ref must never
	// be reinterpreted as a path to reset.
	_, err := r.run(ctx, "reset", "--"+mode, ref, "--")
	return err
}

// RevertCommit creates a new commit reverting the changes introduced by hash.
func (r *Repo) RevertCommit(ctx context.Context, hash string) error {
	hash, err := validateGitArg("commit hash", hash)
	if err != nil {
		return err
	}
	_, err = r.run(ctx, "revert", "--no-edit", hash)
	return err
}

// RevertContinue continues an in-progress revert non-interactively after conflicts are resolved.
func (r *Repo) RevertContinue(ctx context.Context) error {
	_, err := r.runWithEnv(ctx, []string{"GIT_EDITOR=true"}, "-c", "core.editor=true", "revert", "--continue")
	return err
}

// RevertAbort aborts an in-progress revert operation.
func (r *Repo) RevertAbort(ctx context.Context) error {
	_, err := r.run(ctx, "revert", "--abort")
	return err
}
