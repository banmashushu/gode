package ai

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/ipc"
)

// A scheduled run can wrap the window's engine or own an isolated checkout.
// Native agents connect through the same per-run tool gate as direct backends.
type scheduledEnvironment struct {
	service                 *scheduledToolService
	server                  *ipc.Server
	isolated                bool
	ownsEngine              bool
	attachRoot              string
	permission              SchedulePermission
	discardUnstarted        func() error
	boundWorktreeDir        string
	boundRepoRoot           string
	boundWorktreeGitDir     string
	boundWorktreeInstanceID string
	boundWorktreeBranch     string
	boundWorktreeDetached   bool
}

type checkoutResult struct {
	eng                *engine.Engine
	cleanup            func() error
	workdir            string
	repoRoot           string
	worktreeGitDir     string
	worktreeInstanceID string
	worktreeBranch     string
	worktreeDetached   bool
}

// A direct backend must explicitly bind every workspace tool to the run's service.
type scheduledDirectBackend interface {
	withScheduledTools(*scheduledToolService) Backend
}

func (b *OpenAICompatBackend) withScheduledTools(service *scheduledToolService) Backend {
	scoped := *b
	scoped.Service = service
	return &scoped
}

func (r *ScheduledRunner) prepareEnvironment(ctx context.Context, task ScheduledTask, run ScheduledRun) (*scheduledEnvironment, error) {
	isolated := task.ExecutionTarget == ScheduleWorktree
	if !isolated && task.ExecutionTarget != "" && task.ExecutionTarget != ScheduleWorkspace {
		return nil, scheduleErrorf("unknown execution target %q", "未知的执行目录类型 %q", task.ExecutionTarget)
	}
	if err := task.applySchedulePermission(); err != nil {
		return nil, err
	}
	native := false
	switch r.manager.Backend(task.BackendID).(type) {
	case *ClaudeCLIBackend, *ACPBackend:
		native = true
	case scheduledDirectBackend:
	default:
		return nil, scheduleErrorf("AI backend %q is unavailable or does not support task permissions", "AI 后端 %q 不可用，或不支持任务执行权限", task.BackendID)
	}

	host := r.manager.eng
	eng := host
	var cleanup func() error
	var checkout *checkoutResult
	if isolated {
		var err error
		checkout, err = r.createCheckout(ctx, task, run)
		if err != nil {
			return nil, err
		}
		eng = checkout.eng
		cleanup = checkout.cleanup
	} else if eng == nil {
		return nil, scheduleErrorf("scheduled task requires an active workspace engine", "执行定时任务需要打开工作区")
	}

	req := TurnRequest{SessionID: run.SessionID, PrimaryRoot: eng.RootDir(), ScopeRoot: task.ScopeRoot, WorkspaceRoots: eng.WorkspaceRoots(), Mode: task.Mode, Approval: task.Approval, schedulePermission: task.Permission}
	env := &scheduledEnvironment{permission: task.Permission, isolated: isolated, ownsEngine: isolated, attachRoot: filepath.Join(r.store.dir, "tools", run.ID), discardUnstarted: cleanup}
	if isolated {
		// The selected source repository has already been resolved into this checkout.
		req.ScopeRoot = ""
		env.boundWorktreeDir = checkout.workdir
		env.boundRepoRoot = checkout.repoRoot
		env.boundWorktreeGitDir = checkout.worktreeGitDir
		env.boundWorktreeInstanceID = checkout.worktreeInstanceID
		env.boundWorktreeBranch = checkout.worktreeBranch
		env.boundWorktreeDetached = checkout.worktreeDetached
		env.service = newWorktreeService(eng, r.manager.broker, req, host)
		env.service.bindWorktreeIdentityFull(
			checkout.workdir,
			checkout.repoRoot,
			checkout.worktreeGitDir,
			checkout.worktreeInstanceID,
			checkout.worktreeBranch,
			checkout.worktreeDetached,
		)
	} else {
		env.service = newWorkspaceTaskService(host, r.manager.broker, req)
	}
	if native {
		var err error
		env.server, err = ipc.Listen(env.attachRoot, env.service)
		if err != nil {
			env.close()
			err = scheduleErrorf("start scheduled task tool server: %w", "启动任务工具服务失败：%w", err)
			if cleanup != nil {
				err = errors.Join(err, cleanup())
			}
			return nil, err
		}
	}
	return env, nil
}

func (r *ScheduledRunner) createCheckout(ctx context.Context, task ScheduledTask, run ScheduledRun) (*checkoutResult, error) {
	source := r.root
	if task.ScopeRoot != "" {
		if r.manager.eng == nil {
			return nil, scheduleErrorf("workspace root %q is unavailable", "工作区目录 %q 不可用", task.ScopeRoot)
		}
		root, err := r.manager.eng.ResolveWorkspaceRoot(task.ScopeRoot)
		if err != nil {
			return nil, err
		}
		source = root.Dir
	}
	repo := git.NewRepo(source)
	if !repo.IsRepo(ctx) {
		return nil, scheduleErrorf("cannot create a worktree: %s is not a Git working tree", "无法创建工作树，%s 不是 Git 工作区", source)
	}
	if !sameCanonicalWorkspaceDir(source, repo.Root()) {
		return nil, scheduleErrorf("an isolated Git worktree requires a repository root; choose %s or run in the current workspace", "独立 Git 工作树需要仓库根目录。请选择 %s，或改用当前工作区", repo.Root())
	}
	if rel, err := filepath.Rel(canonicalSchedulePath(repo.Root()), canonicalSchedulePath(run.ExecutionRoot)); err == nil && filepath.IsLocal(rel) {
		return nil, scheduleErrorf("the scheduled worktree directory must be outside %s", "定时任务的工作树目录必须位于 %s 之外", repo.Root())
	}
	if err := os.MkdirAll(filepath.Dir(run.ExecutionRoot), 0700); err != nil {
		return nil, err
	}
	path, err := repo.CreateWorktreeWithOptions(ctx, git.CreateWorktreeOptions{DirPath: run.ExecutionRoot, Base: "HEAD", Detach: true})
	if err != nil {
		return nil, scheduleErrorf("create worktree from HEAD: %w", "基于 HEAD 创建工作树失败：%w", err)
	}
	cleanup := func() error {
		// Cancellation of the run must not interrupt rollback of a just-created
		// checkout. Do not force removal if another actor has modified its files.
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := repo.RemoveWorktree(ctx, path, false); err != nil {
			return scheduleErrorf("remove unstarted worktree %s: %w", "清理未启动任务的工作树 %s 失败：%w", path, err)
		}
		return nil
	}
	gitDir, instID, branch, err := StampWorktreeInstanceID(path, repo.Root())
	if err != nil {
		return nil, errors.Join(err, cleanup())
	}
	eng, err := engine.New(path, "headless")
	if err != nil {
		return nil, errors.Join(err, cleanup())
	}
	cfg := config.Load(config.DefaultPath())
	eng.ConfigureLSPs(cfg.BuildLSPConfigsForWorkspace(path))
	eng.SetAutoStartLSP(true)
	return &checkoutResult{
		eng:                eng,
		cleanup:            cleanup,
		workdir:            safeCleanFSPath(path),
		repoRoot:           safeCleanFSPath(repo.Root()),
		worktreeGitDir:     gitDir,
		worktreeInstanceID: instID,
		worktreeBranch:     branch,
		worktreeDetached:   strings.TrimSpace(branch) == "",
	}, nil
}

func (c *scheduledEnvironment) close() {
	if c == nil {
		return
	}
	if c.service != nil {
		c.service.stop()
	}
	if c.server != nil {
		_ = c.server.Close()
	}
	if c.ownsEngine && c.service != nil && c.service.Engine != nil {
		_ = c.service.Engine.Close()
	}
}

var worktreeAttachSeq atomic.Uint64

func gitCleanEnv() []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw))
	for _, kv := range raw {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES":
			continue
		}
		out = append(out, kv)
	}
	return out
}

func runGitRevParse(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmdArgs := make([]string, 0, len(args)+3)
	cmdArgs = append(cmdArgs, "-C", dir, "rev-parse")
	cmdArgs = append(cmdArgs, args...)
	cmd := exec.CommandContext(ctx, "git", cmdArgs...)
	cmd.Env = gitCleanEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func splitNonEmptyLines(s string) []string {
	var lines []string
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func resolveGitOutputPath(baseDir, raw string) string {
	p := filepath.FromSlash(strings.TrimRight(raw, "\r\n"))
	if isEmptyFSPath(p) {
		return ""
	}
	if !filepath.IsAbs(p) && baseDir != "" {
		if strings.HasSuffix(baseDir, string(filepath.Separator)) {
			p = baseDir + p
		} else {
			p = baseDir + string(filepath.Separator) + p
		}
	}
	return safeCleanFSPath(p)
}

func isGitRepoRoot(dir string) bool {
	dir = rawFSPath(dir)
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(safeCleanFSPath(dir), ".git"))
	return err == nil
}

func isLinkedWorktreeMarker(dir string) bool {
	dir = rawFSPath(dir)
	if dir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(safeCleanFSPath(dir), ".git"))
	return err == nil && !info.IsDir()
}

// isLinkedGitWorktree authoritatively reports whether dir is the root of a live
// linked Git worktree (as opposed to a main repository, a Git submodule whose
// git-dir equals its git-common-dir, or a plain non-git directory).
func isLinkedGitWorktree(dir string) bool {
	if !isLinkedWorktreeMarker(dir) {
		return false
	}
	_, err := VerifyWorktreeIdentity(dir, "", "")
	return err == nil
}

// resolveMainRepoRootForWorktree resolves the owning main repository root for a
// linked Git worktree via `git rev-parse --git-common-dir`. Returns "" if
// workdir is not a linked Git worktree.
func resolveMainRepoRootForWorktree(workdir string) string {
	dir := rawFSPath(workdir)
	if dir == "" || !isLinkedWorktreeMarker(dir) {
		return ""
	}
	dir = safeCleanFSPath(dir)
	out, err := runGitRevParse(dir, "--git-dir", "--git-common-dir")
	if err != nil {
		return ""
	}
	lines := splitNonEmptyLines(out)
	if len(lines) < 2 {
		return ""
	}
	gitDir := canonicalSchedulePath(resolveGitOutputPath(dir, lines[0]))
	commonDir := canonicalSchedulePath(resolveGitOutputPath(dir, lines[1]))
	if gitDir == "" || commonDir == "" || gitDir == commonDir {
		return ""
	}
	if filepath.Base(commonDir) == ".git" {
		parent := safeCleanFSPath(filepath.Dir(commonDir))
		if info, err := os.Stat(parent); err == nil && info.IsDir() {
			return parent
		}
	}
	if info, err := os.Stat(commonDir); err == nil && info.IsDir() {
		return safeCleanFSPath(commonDir)
	}
	return ""
}

func resolveExpectedGitCommonDir(expectedRepoRoot string) string {
	rawRepo := rawFSPath(expectedRepoRoot)
	if rawRepo == "" {
		return ""
	}
	cleanRepo := safeCleanFSPath(rawRepo)
	if cleanRepo == "" || cleanRepo == "." {
		return ""
	}
	dotGit := filepath.Join(cleanRepo, ".git")
	if info, err := os.Stat(dotGit); err == nil && info.IsDir() {
		return canonicalSchedulePath(dotGit)
	}
	if out, err := runGitRevParse(cleanRepo, "--git-common-dir"); err == nil {
		if lines := splitNonEmptyLines(out); len(lines) > 0 {
			if resolved := resolveGitOutputPath(cleanRepo, lines[0]); resolved != "" {
				return canonicalSchedulePath(resolved)
			}
		}
	}
	return canonicalSchedulePath(dotGit)
}

// VerifyWorktreeIdentity authoritatively verifies that worktreeDir is a live,
// valid linked Git worktree (not a missing directory, plain non-git directory,
// standalone repo, subdirectory of another repository, or moved/swapped
// worktree). When expectedRepoRoot is non-empty, it verifies that the worktree
// shares the expected repository's common git dir. When expectedGitDir is
// non-empty, it verifies the worktree's own git dir matches exactly. On success
// it returns the canonical git dir of the linked worktree.
func VerifyWorktreeIdentity(worktreeDir, expectedRepoRoot, expectedGitDir string) (resolvedGitDir string, err error) {
	dir := rawFSPath(worktreeDir)
	if dir == "" {
		return "", fmt.Errorf("%w: empty worktree directory", ErrWorktreeUnavailable)
	}
	dir = safeCleanFSPath(dir)
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: %s", ErrWorktreeUnavailable, dir)
	}

	dotGitPath := filepath.Join(dir, ".git")
	dotGitInfo, err := os.Stat(dotGitPath)
	if err != nil || dotGitInfo.IsDir() {
		return "", fmt.Errorf("%w: %s is not a linked git worktree", ErrWorktreeUnavailable, dir)
	}
	dotGitRaw, err := os.ReadFile(dotGitPath)
	if err != nil {
		return "", fmt.Errorf("%w: unable to read %s (%v)", ErrWorktreeUnavailable, dotGitPath, err)
	}
	firstLine := string(dotGitRaw)
	if nl := strings.IndexAny(firstLine, "\r\n"); nl >= 0 {
		firstLine = firstLine[:nl]
	}
	if !strings.HasPrefix(strings.ToLower(firstLine), "gitdir:") || isEmptyFSPath(strings.TrimLeft(firstLine[len("gitdir:"):], " \t")) {
		return "", fmt.Errorf("%w: %s has invalid .git worktree pointer", ErrWorktreeUnavailable, dir)
	}

	out, err := runGitRevParse(dir, "--show-toplevel", "--git-dir", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("%w: git worktree verification failed for %s (%v)", ErrWorktreeUnavailable, dir, err)
	}
	lines := splitNonEmptyLines(out)
	if len(lines) < 3 {
		return "", fmt.Errorf("%w: incomplete git worktree metadata for %s", ErrWorktreeUnavailable, dir)
	}
	topLevel := resolveGitOutputPath(dir, lines[0])
	gitDir := resolveGitOutputPath(dir, lines[1])
	commonDir := resolveGitOutputPath(dir, lines[2])

	canonWorktree := canonicalSchedulePath(dir)
	canonTop := canonicalSchedulePath(topLevel)
	if canonWorktree == "" || canonTop != canonWorktree {
		return "", fmt.Errorf("%w: %s is not a git worktree root (toplevel=%s)", ErrWorktreeUnavailable, dir, topLevel)
	}

	gitDirInfo, err := os.Stat(gitDir)
	if err != nil || !gitDirInfo.IsDir() {
		return "", fmt.Errorf("%w: git dir %s for worktree %s is missing", ErrWorktreeUnavailable, gitDir, dir)
	}
	canonGitDir := canonicalSchedulePath(gitDir)
	canonCommonDir := canonicalSchedulePath(commonDir)
	if canonGitDir == "" || canonCommonDir == "" || canonGitDir == canonCommonDir {
		return "", fmt.Errorf("%w: %s is not a linked git worktree", ErrWorktreeUnavailable, dir)
	}

	// Strictly require the linked worktree's admin back-pointer (`<gitDir>/gitdir`)
	// to be readable, non-empty, and canonically equal to `<worktreeDir>/.git` so a
	// missing/corrupt back-pointer or forged `.git` file pointing at a moved or
	// unrelated worktree admin dir fails closed.
	backPath := filepath.Join(canonGitDir, "gitdir")
	backRaw, err := os.ReadFile(backPath)
	if err != nil {
		return "", fmt.Errorf("%w: unable to read worktree reverse pointer %s (%v)", ErrWorktreeUnavailable, backPath, err)
	}
	backLine := string(backRaw)
	if nl := strings.IndexAny(backLine, "\r\n"); nl >= 0 {
		backLine = backLine[:nl]
	}
	if isEmptyFSPath(backLine) {
		return "", fmt.Errorf("%w: empty worktree reverse pointer %s", ErrWorktreeUnavailable, backPath)
	}
	backDotGit := resolveGitOutputPath(canonGitDir, backLine)
	canonBackDotGit := canonicalSchedulePath(backDotGit)
	canonExpectedDotGit := canonicalSchedulePath(filepath.Join(dir, ".git"))
	if canonBackDotGit == "" || canonExpectedDotGit == "" || canonBackDotGit != canonExpectedDotGit {
		return "", fmt.Errorf("%w: worktree %s reverse pointer mismatch (got %s, want %s)", ErrWorktreeUnavailable, dir, backDotGit, filepath.Join(dir, ".git"))
	}

	if expRepo := rawFSPath(expectedRepoRoot); expRepo != "" {
		expCommon := resolveExpectedGitCommonDir(expRepo)
		if expCommon == "" || canonCommonDir != expCommon {
			return "", fmt.Errorf("%w: worktree %s does not belong to repository %s", ErrWorktreeUnavailable, dir, expRepo)
		}
	}

	if expGitDir := rawFSPath(expectedGitDir); expGitDir != "" {
		if canonGitDir != canonicalSchedulePath(expGitDir) {
			return "", fmt.Errorf("%w: worktree %s identity mismatch (got %s, want %s)", ErrWorktreeUnavailable, dir, canonGitDir, expGitDir)
		}
	}

	return canonGitDir, nil
}

const worktreeInstanceMarkerFile = "gode-wt-instance"

var (
	worktreeInstanceSeq atomic.Uint64
	worktreeInstanceMu  sync.Mutex
)

func readWorktreeInstanceMarker(resolvedGitDir string) string {
	if isEmptyFSPath(resolvedGitDir) {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(resolvedGitDir, worktreeInstanceMarkerFile))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = strings.TrimSpace(line[:nl])
	}
	return line
}

func writeWorktreeInstanceMarker(resolvedGitDir, instanceID string) error {
	markerPath := filepath.Join(resolvedGitDir, worktreeInstanceMarkerFile)
	tmpFile, err := os.CreateTemp(resolvedGitDir, ".gode-wt-inst-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.WriteString(instanceID + "\n"); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, markerPath); err != nil {
		if removeErr := os.Remove(markerPath); removeErr == nil {
			if retryErr := os.Rename(tmpPath, markerPath); retryErr == nil {
				return nil
			}
		}
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// ReadWorktreeBranch returns the short branch name currently checked out in
// worktreeDir, or "" if HEAD is detached or git metadata cannot be queried.
func ReadWorktreeBranch(worktreeDir string) string {
	dir := rawFSPath(worktreeDir)
	if dir == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", safeCleanFSPath(dir), "symbolic-ref", "--short", "-q", "HEAD")
	cmd.Env = gitCleanEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(out))
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = strings.TrimSpace(line[:nl])
	}
	return line
}

// StampWorktreeInstanceID authoritatively verifies worktreeDir as a linked Git
// worktree, ensures a persistent unique instance marker exists inside its
// private Git admin directory (<resolvedGitDir>/gode-wt-instance), and returns
// (resolvedGitDir, instanceID, branch, nil). If a non-empty marker already
// exists it is preserved and returned verbatim.
func StampWorktreeInstanceID(worktreeDir, expectedRepoRoot string) (resolvedGitDir, instanceID, branch string, err error) {
	resolvedGitDir, err = VerifyWorktreeIdentity(worktreeDir, expectedRepoRoot, "")
	if err != nil {
		return "", "", "", err
	}
	worktreeInstanceMu.Lock()
	instanceID = readWorktreeInstanceMarker(resolvedGitDir)
	if instanceID == "" {
		instanceID = fmt.Sprintf("wtinst-%d-%d", time.Now().UnixNano(), worktreeInstanceSeq.Add(1))
		if writeErr := writeWorktreeInstanceMarker(resolvedGitDir, instanceID); writeErr != nil {
			worktreeInstanceMu.Unlock()
			return "", "", "", fmt.Errorf("%w: unable to persist worktree instance marker: %v", ErrWorktreeUnavailable, writeErr)
		}
	}
	worktreeInstanceMu.Unlock()
	branch = readWorktreeBranchFromGitDir(resolvedGitDir, worktreeDir)
	return resolvedGitDir, instanceID, branch, nil
}

func isHexOID(s string) bool {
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

func readWorktreeBranchFromGitDir(resolvedGitDir, worktreeDir string) string {
	if !isEmptyFSPath(resolvedGitDir) {
		if raw, err := os.ReadFile(filepath.Join(resolvedGitDir, "HEAD")); err == nil {
			line := strings.TrimSpace(string(raw))
			if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
				line = strings.TrimSpace(line[:nl])
			}
			const headsPrefix = "ref: refs/heads/"
			if strings.HasPrefix(line, headsPrefix) {
				return strings.TrimSpace(strings.TrimPrefix(line, headsPrefix))
			}
			if isHexOID(line) {
				return ""
			}
		}
	}
	return ReadWorktreeBranch(worktreeDir)
}

// VerifyWorktreeInstance authoritatively verifies worktreeDir's linked Git
// identity (including strict reverse-pointer verification), persistent instance
// marker (<resolvedGitDir>/gode-wt-instance), and checked-out branch. When
// expectedInstanceID or expectedBranch is non-empty, any missing or mismatched
// value fails closed with ErrWorktreeUnavailable.
func VerifyWorktreeInstance(worktreeDir, expectedRepoRoot, expectedGitDir, expectedInstanceID, expectedBranch string) (resolvedGitDir, actualInstanceID, actualBranch string, err error) {
	resolvedGitDir, err = VerifyWorktreeIdentity(worktreeDir, expectedRepoRoot, expectedGitDir)
	if err != nil {
		return "", "", "", err
	}
	actualInstanceID = readWorktreeInstanceMarker(resolvedGitDir)
	if expInst := strings.TrimSpace(expectedInstanceID); expInst != "" {
		if actualInstanceID == "" || actualInstanceID != expInst {
			return "", "", "", fmt.Errorf("%w: 工作树已被重建或替换，实例标识不匹配 (got %q, want %q)", ErrWorktreeUnavailable, actualInstanceID, expInst)
		}
	}
	actualBranch = readWorktreeBranchFromGitDir(resolvedGitDir, worktreeDir)
	if expBranch := strings.TrimSpace(expectedBranch); expBranch != "" {
		if actualBranch != expBranch {
			return "", "", "", fmt.Errorf("%w: 工作树分支已发生未确认变更 (got %q, want %q)", ErrWorktreeUnavailable, actualBranch, expBranch)
		}
	}
	return resolvedGitDir, actualInstanceID, actualBranch, nil
}

// VerifyWorktreeInstanceFull is like VerifyWorktreeInstanceStrict, and when
// expectDetached is true it explicitly enforces that HEAD remains detached
// (failing closed if the worktree later checked out a named branch).
func VerifyWorktreeInstanceFull(workdir, expectedRepoRoot, expectedGitDir, expectedInstanceID, expectedBranch string, expectDetached bool) (gitDir, instanceID, branch string, err error) {
	expInst := strings.TrimSpace(expectedInstanceID)
	if expInst == "" {
		return "", "", "", fmt.Errorf("%w: 工作树目标缺少原实例标识，已拒绝操作", ErrWorktreeUnavailable)
	}
	verifyBranch := expectedBranch
	if expectDetached {
		verifyBranch = ""
	}
	gitDir, instanceID, branch, err = VerifyWorktreeInstance(workdir, expectedRepoRoot, expectedGitDir, expInst, verifyBranch)
	if err != nil {
		return "", "", "", err
	}
	if instanceID != expInst {
		return "", "", "", fmt.Errorf("%w: 工作树已被重建或替换，实例标识不匹配 (got %q, want %q)", ErrWorktreeUnavailable, instanceID, expInst)
	}
	if expectDetached {
		if b := strings.TrimSpace(branch); b != "" {
			return "", "", "", fmt.Errorf("%w: 工作树已从确认的分离 HEAD 切换到分支 %q，请重新确认重绑", ErrWorktreeUnavailable, b)
		}
	}
	return gitDir, instanceID, branch, nil
}

// VerifyWorktreeInstanceStrict is like VerifyWorktreeInstance, except it fails
// closed whenever expectedInstanceID is empty so unstamped or legacy worktree
// targets can never be verified, mutated, or deleted without an explicit
// confirmed instance identity.
func VerifyWorktreeInstanceStrict(workdir, expectedRepoRoot, expectedGitDir, expectedInstanceID, expectedBranch string) (gitDir, instanceID, branch string, err error) {
	return VerifyWorktreeInstanceFull(workdir, expectedRepoRoot, expectedGitDir, expectedInstanceID, expectedBranch, false)
}

const legacyUnstampedWorktreeReason = "历史工作树会话缺少实例标识，默认只读，请确认后重新绑定"

// IsLegacyUnstampedWorktreeSession reports whether sess is an already-bound
// worktree session that lacks a persistent BoundWorktreeInstanceID (for example,
// a pre-upgrade session). Such sessions must fail closed as read-only until
// explicitly confirmed and rebound via Manager.RebindWorktreeInstance.
func IsLegacyUnstampedWorktreeSession(sess *Session) bool {
	return isLegacyUnstampedWorktreeSessionForDir(sess, "")
}

func isLegacyUnstampedWorktreeSessionForDir(sess *Session, candidate string) bool {
	if sess == nil {
		return false
	}
	if strings.TrimSpace(sess.BoundWorktreeInstanceID) != "" {
		return false
	}
	if sess.BoundIsWorktree ||
		!isEmptyFSPath(sess.BoundWorktreeGitDir) ||
		strings.TrimSpace(sess.BoundWorktreeBranch) != "" ||
		sess.BoundWorktreeDetached {
		return true
	}
	if len(sess.Messages) > 0 {
		if dir := rawFSPath(candidate); dir != "" && isLinkedWorktreeMarker(dir) {
			return true
		}
		if dir := rawFSPath(sess.BoundWorkdir); dir != "" && isLinkedWorktreeMarker(dir) {
			return true
		}
		if dir := rawFSPath(sess.WorkspaceRoot); dir != "" && isLinkedWorktreeMarker(dir) {
			return true
		}
	}
	return false
}

func worktreeSchedulePermission(mode AgentMode, approval ApprovalPolicy) SchedulePermission {
	if mode == ModeAsk || mode == ModePlan || approval == ApprovalReadOnly {
		return ScheduleReadOnly
	}
	switch approval {
	case ApprovalBypass, ApprovalAuto:
		return ScheduleAutomatic
	default:
		return ScheduleRequireApproval
	}
}

func (m *Manager) prepareWorktreeEnvironment(session *Session, backendID, workdir string) (*scheduledEnvironment, error) {
	return m.prepareWorktreeEnvironmentWithWTInfo(session, backendID, workdir, verifiedWorktreeInfo{}, false)
}

func (m *Manager) prepareWorktreeEnvironmentWithWTInfo(session *Session, backendID, workdir string, preverified verifiedWorktreeInfo, allowInitialStamp bool) (*scheduledEnvironment, error) {
	if m == nil {
		return nil, errors.New("ai manager unavailable")
	}
	if session == nil {
		return nil, errors.New("session is required")
	}
	rawWorkdir := rawFSPath(workdir)
	if rawWorkdir == "" {
		return nil, fmt.Errorf("%w: empty worktree directory", ErrWorktreeUnavailable)
	}
	workdir = safeCleanFSPath(rawWorkdir)
	info, err := os.Stat(workdir)
	if err != nil {
		return nil, fmt.Errorf("%w: %s (%v)", ErrWorktreeUnavailable, workdir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a directory", ErrWorktreeUnavailable, workdir)
	}

	m.mu.RLock()
	closed := m.closed
	backend := m.backends[backendID]
	mode, approval, _ := effectiveTurnPolicy(session)
	sessionID := session.ID
	boundIsWorktree := session.BoundIsWorktree
	boundRepoRoot := rawFSPath(session.BoundRepoRoot)
	boundWorktreeGitDir := rawFSPath(session.BoundWorktreeGitDir)
	boundWorktreeInstanceID := strings.TrimSpace(session.BoundWorktreeInstanceID)
	boundWorktreeBranch := strings.TrimSpace(session.BoundWorktreeBranch)
	boundWorktreeDetached := session.BoundWorktreeDetached
	wsRoot := rawFSPath(session.WorkspaceRoot)
	msgCount := len(session.Messages)
	m.mu.RUnlock()
	if closed {
		return nil, ErrManagerClosed
	}

	expectedRepoRoot := boundRepoRoot
	if expectedRepoRoot == "" && wsRoot != "" && !sameCanonicalWorkspaceDir(workdir, wsRoot) && isGitRepoRoot(wsRoot) {
		expectedRepoRoot = wsRoot
	}

	hasExplicitWorktreeBinding := boundIsWorktree || boundWorktreeGitDir != "" || boundWorktreeInstanceID != "" || boundWorktreeBranch != "" || boundWorktreeDetached
	isLegacyMessagesOnLinkedWT := msgCount > 0 && boundWorktreeInstanceID == "" && isLinkedWorktreeMarker(workdir)
	needsWorktreeVerify := hasExplicitWorktreeBinding ||
		isLegacyMessagesOnLinkedWT ||
		preverified.gitDir != "" ||
		preverified.instanceID != "" ||
		(expectedRepoRoot != "" && !sameCanonicalWorkspaceDir(workdir, expectedRepoRoot) && isGitRepoRoot(expectedRepoRoot)) ||
		isLinkedWorktreeMarker(workdir)

	var resolvedGitDir, actualInstanceID, actualBranch, verifyRepoRoot, effectiveBranch string
	expectDetached := boundWorktreeDetached
	if needsWorktreeVerify {
		isFreshUnstamped := msgCount == 0 &&
			!boundIsWorktree &&
			boundWorktreeGitDir == "" &&
			boundWorktreeInstanceID == "" &&
			boundWorktreeBranch == "" &&
			!boundWorktreeDetached

		expGitDir := boundWorktreeGitDir
		expInstID := boundWorktreeInstanceID
		expBranch := boundWorktreeBranch
		if expInstID == "" && allowInitialStamp && isFreshUnstamped && preverified.instanceID != "" {
			expGitDir = preverified.gitDir
			expInstID = preverified.instanceID
			expBranch = preverified.branch
			expectDetached = preverified.detached
		}

		verifyRepoRoot = boundRepoRoot
		if verifyRepoRoot == "" {
			verifyRepoRoot = expectedRepoRoot
		}
		if verifyRepoRoot == "" && rawFSPath(preverified.repoRoot) != "" {
			verifyRepoRoot = rawFSPath(preverified.repoRoot)
		}
		if verifyRepoRoot == "" {
			verifyRepoRoot = resolveMainRepoRootForWorktree(workdir)
		}

		if expInstID == "" {
			if !allowInitialStamp || !isFreshUnstamped {
				return nil, fmt.Errorf("%w: %s", ErrWorktreeUnavailable, legacyUnstampedWorktreeReason)
			}
			resolvedGitDir, actualInstanceID, actualBranch, err = StampWorktreeInstanceID(workdir, verifyRepoRoot)
			if err != nil {
				return nil, err
			}
			expectDetached = strings.TrimSpace(actualBranch) == ""
		} else {
			resolvedGitDir, actualInstanceID, actualBranch, err = VerifyWorktreeInstanceFull(workdir, verifyRepoRoot, expGitDir, expInstID, expBranch, expectDetached)
			if err != nil {
				return nil, err
			}
		}
		if expectDetached {
			effectiveBranch = ""
		} else {
			effectiveBranch = expBranch
			if effectiveBranch == "" {
				effectiveBranch = actualBranch
			}
		}
	}

	native := false
	switch backend.(type) {
	case *ClaudeCLIBackend, *ACPBackend:
		native = true
	case scheduledDirectBackend:
	default:
		return nil, fmt.Errorf("AI backend %q cannot execute in an isolated worktree", backendID)
	}

	eng, err := engine.New(workdir, "headless")
	if err != nil {
		return nil, err
	}
	cfg := config.Load(config.DefaultPath())
	eng.ConfigureLSPs(cfg.BuildLSPConfigsForWorkspace(workdir))
	eng.SetAutoStartLSP(true)

	permission := worktreeSchedulePermission(mode, approval)
	req := TurnRequest{
		SessionID:          sessionID,
		PrimaryRoot:        eng.RootDir(),
		WorkspaceRoots:     eng.WorkspaceRoots(),
		Mode:               mode,
		Approval:           approval,
		schedulePermission: permission,
	}
	attachRoot := filepath.Join(os.TempDir(), "gode-worktree-tools", fmt.Sprintf("wt-%d-%d", time.Now().UnixNano(), worktreeAttachSeq.Add(1)))
	env := &scheduledEnvironment{
		permission: permission,
		isolated:   true,
		ownsEngine: true,
		attachRoot: attachRoot,
		service:    newWorktreeService(eng, m.broker, req, m.eng),
	}
	env.service.interactiveAuto = true
	if resolvedGitDir != "" || actualInstanceID != "" {
		env.boundWorktreeDir = workdir
		env.boundRepoRoot = verifyRepoRoot
		env.boundWorktreeGitDir = resolvedGitDir
		env.boundWorktreeInstanceID = actualInstanceID
		env.boundWorktreeBranch = effectiveBranch
		env.boundWorktreeDetached = expectDetached
		env.service.bindWorktreeIdentityFull(
			workdir,
			verifyRepoRoot,
			resolvedGitDir,
			actualInstanceID,
			effectiveBranch,
			expectDetached,
		)
	}
	if native {
		env.server, err = ipc.Listen(env.attachRoot, env.service)
		if err != nil {
			env.close()
			return nil, fmt.Errorf("start worktree tool server: %w", err)
		}
	}
	return env, nil
}

// prepareHostWorktreeGuardEnvironment builds a non-isolated tool guard wrapping
// the window's live host engine (ownsEngine=false, isolated=false) when the
// host engine root itself is a linked Git worktree. All live editor buffers,
// checkpoints, and workspace roots on m.eng remain intact while every mutating
// tool verifies the bound worktree instance identity before touching the tree.
func (m *Manager) prepareHostWorktreeGuardEnvironment(session *Session, backendID string, wtInfo verifiedWorktreeInfo) (*scheduledEnvironment, error) {
	if m == nil {
		return nil, errors.New("ai manager unavailable")
	}
	if session == nil {
		return nil, errors.New("session is required")
	}
	if m.eng == nil {
		return nil, errors.New("host engine is required")
	}

	m.mu.RLock()
	closed := m.closed
	backend := m.backends[backendID]
	mode, approval, _ := effectiveTurnPolicy(session)
	sessionID := session.ID
	scopeRoot := session.ScopeRoot
	forceReadOnly := session.ForceReadOnly
	m.mu.RUnlock()
	if closed {
		return nil, ErrManagerClosed
	}

	permission := SchedulePermission("")
	if forceReadOnly {
		permission = ScheduleReadOnly
	}
	req := TurnRequest{
		approvalBackendID:  backendID,
		SessionID:          sessionID,
		PrimaryRoot:        m.eng.RootDir(),
		ScopeRoot:          scopeRoot,
		WorkspaceRoots:     m.eng.WorkspaceRoots(),
		Mode:               mode,
		Approval:           approval,
		schedulePermission: permission,
	}
	svc := newWorkspaceTaskService(m.eng, m.broker, req)
	svc.hostWorktreeGuard = true
	svc.interactiveAuto = true
	svc.bindWorktreeIdentityFull(
		wtInfo.workdir,
		wtInfo.repoRoot,
		wtInfo.gitDir,
		wtInfo.instanceID,
		wtInfo.branch,
		wtInfo.detached,
	)

	env := &scheduledEnvironment{
		service:                 svc,
		isolated:                false,
		ownsEngine:              false,
		permission:              permission,
		boundWorktreeDir:        wtInfo.workdir,
		boundRepoRoot:           wtInfo.repoRoot,
		boundWorktreeGitDir:     wtInfo.gitDir,
		boundWorktreeInstanceID: wtInfo.instanceID,
		boundWorktreeBranch:     wtInfo.branch,
		boundWorktreeDetached:   wtInfo.detached,
	}

	switch backend.(type) {
	case *ClaudeCLIBackend, *ACPBackend:
		env.attachRoot = filepath.Join(os.TempDir(), "gode-worktree-tools", fmt.Sprintf("hostwt-%d-%d", time.Now().UnixNano(), worktreeAttachSeq.Add(1)))
		var err error
		env.server, err = ipc.Listen(env.attachRoot, svc)
		if err != nil {
			env.close()
			return nil, fmt.Errorf("start host worktree tool server: %w", err)
		}
	}
	return env, nil
}
