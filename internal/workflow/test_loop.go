package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"gode/internal/engine"
	"gode/internal/gitidentity"
	"gode/internal/gotools"
	"gode/internal/lsp"
)

// ErrWorkdirIdentityDrifted indicates that the workflow target directory's
// physical identity (inode/device or canonical path) changed after the workflow
// started, invalidating verification and requiring immediate termination.
var ErrWorkdirIdentityDrifted = errors.New("workflow workspace physical directory identity changed")

// CheckRequest configures post-edit automated verification (go vet + go test).
type CheckRequest struct {
	RunVet        bool
	RunTests      bool
	Race          bool
	Package       string // e.g. "./internal/order/..." or "./..."
	Root          string
	WorktreeDir   string          // when non-empty, runs vet/tests directly inside this isolated worktree
	InitialDirPin *DirIdentityPin // optional workflow-level pin; never re-baselined across retries
	OnTestLine    func(string)
}

// CheckResult summarizes one verification pass across go vet and go test.
type CheckResult struct {
	OK                 bool
	VetResult          *engine.GoCheckResult
	TestReport         *gotools.TestReport
	DirtyBuffers       []string
	SnapshotIncomplete bool
	DirIdentityDrifted bool
	DirIdentityErr     string
	NoTests            bool
	Summary            string
	FailureLog         string
}

type dirtyBufferInspector interface {
	DirtyFilesInDir(dir string) []engine.DirtyBufferInfo
}

type bufferVersionInspector interface {
	BufferVersionsInDir(dir string) map[string]uint64
}

type rootDirResolver interface {
	ResolveRootAndPackage(rootSelector, pkg string) (engine.WorkspaceRoot, string, error)
}

func nonEmptyWorkflowPath(p string) string {
	if p == "" {
		return ""
	}
	if strings.TrimSpace(p) == "" {
		if _, err := os.Lstat(p); err != nil {
			return ""
		}
	}
	return p
}

// DirIdentityPin wraps the shared gitidentity.GitExecutionIdentity so workflow
// preparation, execution, checks, and result caching fail closed if the entry
// symlink is repointed, the physical directory is replaced, the .git
// pointer/gitDir is altered, HEAD switches branches, or a detached HEAD changes
// commit OID across both Engine and direct gotools execution paths.
type DirIdentityPin struct {
	execID gitidentity.GitExecutionIdentity
}

// DirIdentityPinFromExecutionIdentity wraps a shared GitExecutionIdentity.
func DirIdentityPinFromExecutionIdentity(id gitidentity.GitExecutionIdentity) DirIdentityPin {
	return DirIdentityPin{execID: id}
}

// ExecutionIdentity returns the underlying shared GitExecutionIdentity.
func (p DirIdentityPin) ExecutionIdentity() gitidentity.GitExecutionIdentity {
	return p.execID
}

func wrapWorkflowDirDriftErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrWorkdirIdentityDrifted) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrWorkdirIdentityDrifted, err)
}

// CaptureDirIdentityPin captures the current physical identity of rawDir.
func CaptureDirIdentityPin(rawDir string) (DirIdentityPin, error) {
	id, err := gitidentity.CapturePhysical(rawDir)
	if err != nil {
		return DirIdentityPin{}, err
	}
	return DirIdentityPin{execID: id}, nil
}

// CaptureWorktreeDirIdentityPin captures both physical directory identity and
// Git worktree/branch/gitDir/HEAD identity (including frozen detached OID when
// detached) for rawDir. When expectedBranch is non-empty, initial HEAD must
// match "ref: refs/heads/<expectedBranch>"; when empty, the current branch or
// detached commit OID is recorded and enforced.
func CaptureWorktreeDirIdentityPin(rawDir, expectedBranch string) (DirIdentityPin, error) {
	pin, err := CaptureDirIdentityPin(rawDir)
	if err != nil {
		return DirIdentityPin{}, err
	}
	if !pin.Active() {
		return DirIdentityPin{}, fmt.Errorf("worktree directory path is empty")
	}
	return pin.withGitBranchPin(expectedBranch, true)
}

// WithGitBranchPin returns a copy of p augmented with Git directory, worktree
// instance marker (when present), and branch/unborn/detached-OID identity
// pinning at StageExecution.
func (p DirIdentityPin) WithGitBranchPin(expectedBranch string) (DirIdentityPin, error) {
	return p.withGitBranchPin(expectedBranch, false)
}

// WithGitBasePin returns a copy of p augmented with Git directory, worktree
// instance marker, current branch/detached/unborn state, AND the frozen commit
// OID (or explicit unborn constraint when HEAD has 0 commits) at StagePrep.
// Used to freeze the immutable source branch + base commit across Git prep.
func (p DirIdentityPin) WithGitBasePin() (DirIdentityPin, error) {
	if !p.Active() {
		return DirIdentityPin{}, fmt.Errorf("cannot attach git base pin to inactive DirIdentityPin")
	}
	if err := p.Verify(); err != nil {
		return DirIdentityPin{}, err
	}
	id, err := gitidentity.FromPhysicalWithGit(
		p.execID.PhysicalOnly(),
		gitidentity.StagePrep,
		"",
		"",
		false,
		"",
		"",
		false,
	)
	if err != nil {
		return DirIdentityPin{}, wrapWorkflowDirDriftErr(err)
	}
	return DirIdentityPin{execID: id}, nil
}

// CaptureGitBaseDirPinIfRepo captures the physical directory pin for rawDir
// and, if rawDir belongs to a Git repository, freezes its source GitDir,
// worktree instance marker, branch/detached/unborn state, and HEAD commit OID
// at StagePrep. Non-Git directories receive a physical-only pin; broken or
// unsupported Git repositories fail closed with ErrWorkdirIdentityDrifted.
func CaptureGitBaseDirPinIfRepo(rawDir string) (DirIdentityPin, error) {
	id, err := gitidentity.CaptureExecutionIdentity(rawDir, gitidentity.StagePrep, false)
	if err != nil {
		if errors.Is(err, gitidentity.ErrIdentityDrifted) {
			return DirIdentityPin{}, wrapWorkflowDirDriftErr(err)
		}
		return DirIdentityPin{}, err
	}
	return DirIdentityPin{execID: id}, nil
}

// WithoutGitIdentityPin returns a copy of p enforcing only physical directory
// identity (stripping Git branch/HEAD/OID constraints).
func (p DirIdentityPin) WithoutGitIdentityPin() DirIdentityPin {
	if !p.Active() {
		return DirIdentityPin{}
	}
	return DirIdentityPin{execID: p.execID.PhysicalOnly()}
}

// ForExecution transitions p from StagePrep to StageExecution:
//   - HeadNoRepo: retains physical directory identity.
//   - HeadUnborn: allows legitimate first commit on the SAME SymbolicRef.
//   - HeadBranch: allows commits advancing on the SAME SymbolicRef.
//   - HeadDetached: CONTINUES FREEZING THE EXACT COMMIT OID.
func (p DirIdentityPin) ForExecution() DirIdentityPin {
	if !p.Active() {
		return DirIdentityPin{}
	}
	return DirIdentityPin{execID: p.execID.ForExecution()}
}

// WithoutHeadOIDCheck transitions p to StageExecution via ForExecution().
// Named and previously-unborn branches may advance commits on the SAME
// SymbolicRef, while detached HEAD continues freezing its exact commit OID.
func (p DirIdentityPin) WithoutHeadOIDCheck() DirIdentityPin {
	return p.ForExecution()
}

func (p DirIdentityPin) withGitBranchPin(expectedBranch string, requireRootDotGit bool) (DirIdentityPin, error) {
	if !p.Active() {
		return DirIdentityPin{}, fmt.Errorf("cannot attach git branch pin to inactive DirIdentityPin")
	}
	if err := p.Verify(); err != nil {
		return DirIdentityPin{}, err
	}
	id, err := gitidentity.FromPhysicalWithGit(
		p.execID.PhysicalOnly(),
		gitidentity.StageExecution,
		"",
		strings.TrimSpace(expectedBranch),
		false,
		"",
		"",
		requireRootDotGit,
	)
	if err != nil {
		return DirIdentityPin{}, wrapWorkflowDirDriftErr(err)
	}
	return DirIdentityPin{execID: id}, nil
}

func hasGitRepoMetadata(canonDir string) bool {
	return gitidentity.HasRepoEntry(canonDir)
}

func isGitHexOID(s string) bool {
	return gitidentity.IsHexOID(s)
}

// verifyGitDirBranchAtBase verifies that rawDir is a Git worktree checked out
// on expectedBranch (non-detached) and, when expectedUnborn is true, remains
// unborn, or when expectedBaseOID is a hex commit OID, points to expectedBaseOID.
func verifyGitDirBranchAtBase(rawDir, expectedBranch, expectedBaseOID string, expectedUnborn bool, expectedGitDir string, expectedInst string) error {
	canon, err := filepath.EvalSymlinks(rawDir)
	if err != nil || nonEmptyWorkflowPath(canon) == "" {
		return fmt.Errorf("%w: resolve canonical path for %q: %v", ErrWorkdirIdentityDrifted, rawDir, err)
	}
	canon = filepath.Clean(canon)
	id, gitErr := gitidentity.Probe(canon, false)
	if gitErr != nil || id.State == gitidentity.HeadNoRepo {
		return fmt.Errorf("%w: resolve git metadata for %q: %v", ErrWorkdirIdentityDrifted, canon, gitErr)
	}
	if expectedGitDir != "" && id.GitDir != expectedGitDir {
		return fmt.Errorf("%w: git directory identity changed for %q (%q -> %q)", ErrWorkdirIdentityDrifted, canon, expectedGitDir, id.GitDir)
	}
	if expectedInst != "" && id.WorktreeID != expectedInst {
		return fmt.Errorf("%w: worktree instance identity changed for %q (got %q, want %q)", ErrWorkdirIdentityDrifted, canon, id.WorktreeID, expectedInst)
	}
	if exp := strings.TrimSpace(expectedBranch); exp != "" {
		if id.State == gitidentity.HeadDetached || id.Branch != exp {
			return fmt.Errorf("%w: prepared branch mismatch in %q (got %q [state=%d], want %q)", ErrWorkdirIdentityDrifted, canon, id.Branch, id.State, exp)
		}
	}
	if expectedUnborn {
		if id.State != gitidentity.HeadUnborn || id.CommitOID != "" {
			return fmt.Errorf("%w: prepared unborn branch %q unexpectedly acquired commit %q", ErrWorkdirIdentityDrifted, expectedBranch, id.CommitOID)
		}
	} else if baseOID := strings.TrimSpace(expectedBaseOID); isGitHexOID(baseOID) {
		if id.CommitOID != baseOID {
			return fmt.Errorf("%w: prepared branch %q points to unexpected commit %q (want frozen base %q)", ErrWorkdirIdentityDrifted, expectedBranch, id.CommitOID, baseOID)
		}
	}
	return nil
}

// Active reports whether the pin holds a captured directory identity.
func (p DirIdentityPin) Active() bool { return p.execID.Active() }

// RawDir returns the raw directory path captured when the pin was created.
func (p DirIdentityPin) RawDir() string { return p.execID.RawDir() }

// CanonPath returns the canonical directory path captured when the pin was created.
func (p DirIdentityPin) CanonPath() string { return p.execID.CanonDir() }

// StartRawInfo returns the os.FileInfo captured for RawDir when the pin was created.
func (p DirIdentityPin) StartRawInfo() os.FileInfo { return p.execID.RawDirInfo() }

// StartCanonInfo returns the os.FileInfo captured for CanonPath when the pin was created.
func (p DirIdentityPin) StartCanonInfo() os.FileInfo { return p.execID.CanonDirInfo() }

// HasGitIdentityPin reports whether p enforces Git directory, instance, and
// branch/detached-HEAD identity in addition to physical directory identity.
func (p DirIdentityPin) HasGitIdentityPin() bool { return p.execID.HasGit() }

// GitDir returns the pinned canonical Git admin directory path (or "" if unset).
func (p DirIdentityPin) GitDir() string { return p.execID.GitDir() }

// GitHeadPath returns the pinned <gitDir>/HEAD (or reftable) watch path (or "" if unset).
func (p DirIdentityPin) GitHeadPath() string { return p.execID.HeadWatchPath() }

// ExpectedBranch returns the pinned Git branch name (or "" when detached/unset).
func (p DirIdentityPin) ExpectedBranch() string { return p.execID.Branch() }

// ExpectedDetached reports whether p requires HEAD to remain detached.
func (p DirIdentityPin) ExpectedDetached() bool { return p.execID.IsDetached() }

// ExpectedUnborn reports whether p requires HEAD to remain an unborn branch (0 commits).
func (p DirIdentityPin) ExpectedUnborn() bool { return p.execID.EnforcesUnborn() }

// HeadOID returns the pinned HEAD commit OID when frozen, or "" if unset/unborn.
func (p DirIdentityPin) HeadOID() string { return p.execID.FrozenOID() }

// HasGitHeadOIDPin reports whether p enforces a frozen HEAD state (commit OID or unborn).
func (p DirIdentityPin) HasGitHeadOIDPin() bool { return p.execID.EnforcesHeadOID() }

func (p DirIdentityPin) watchTargets() []gotools.DirWatchTarget {
	if !p.Active() {
		return nil
	}
	idTargets := p.execID.WatchTargets()
	if len(idTargets) == 0 {
		return nil
	}
	var sharedVerifier func() error
	out := make([]gotools.DirWatchTarget, 0, len(idTargets))
	for _, wt := range idTargets {
		if wt.Role == gitidentity.WatchRoleSharedReftable {
			if sharedVerifier == nil {
				sharedVerifier = p.execID.NewSharedReftableVerifier()
			}
			out = append(out, gotools.DirWatchTarget{
				GitHeadPath:  wt.Path,
				Role:         gotools.WatchRoleSharedReftable,
				VerifyShared: sharedVerifier,
			})
			continue
		}
		out = append(out, gotools.DirWatchTarget{
			RawDir:      wt.RawDir,
			CanonDir:    wt.CanonDir,
			GitHeadPath: wt.Path,
			Role:        gotools.WatchRoleCritical,
		})
	}
	return out
}

func (p DirIdentityPin) attachWatchTargets(ctx context.Context) context.Context {
	if !p.Active() {
		return ctx
	}
	return gotools.WithTestDirWatchTargets(ctx, p.watchTargets()...)
}

// WorktreeInstanceID returns the pinned worktree instance marker if present at
// pin capture time, or "" if unstamped when captured.
func (p DirIdentityPin) WorktreeInstanceID() string { return p.execID.WorktreeInstanceID() }

// Verify checks that both the raw entry path and canonical path still refer to
// the exact same physical directory captured at pin creation time, and when Git
// identity pinning is enabled, that gitDir, worktree instance ID, branch/unborn
// state, and frozen commit OID (including detached HEAD OID across all stages)
// still match. Any drift error wraps ErrWorkdirIdentityDrifted.
func (p DirIdentityPin) Verify() error {
	if !p.Active() {
		return nil
	}
	if err := p.execID.Verify(); err != nil {
		return wrapWorkflowDirDriftErr(err)
	}
	return nil
}

func (p DirIdentityPin) verifyTargetDir(targetDir string) error {
	if !p.Active() {
		return nil
	}
	if err := p.execID.VerifyTargetDir(targetDir); err != nil {
		return wrapWorkflowDirDriftErr(err)
	}
	return nil
}

func resolveWorkflowInspectDir(svc engine.Service, worktreeDir, rootSelector, pkg string) (string, bool) {
	if wt := nonEmptyWorkflowPath(worktreeDir); wt != "" {
		return wt, true
	}
	if svc != nil {
		if r, ok := svc.(rootDirResolver); ok {
			if target, _, rErr := r.ResolveRootAndPackage(rootSelector, pkg); rErr == nil && nonEmptyWorkflowPath(target.Dir) != "" {
				return target.Dir, true
			}
		}
	}
	if rawRoot := nonEmptyWorkflowPath(rootSelector); rawRoot != "" {
		if info, statErr := os.Stat(rawRoot); statErr == nil && info.IsDir() {
			return rawRoot, true
		}
		if filepath.IsAbs(rawRoot) {
			return rawRoot, true
		}
	}
	return "", false
}

func isDirIdentityDriftMessage(msg string) bool {
	s := strings.TrimSpace(msg)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	return strings.Contains(s, "目标物理目录已变更") ||
		strings.Contains(lower, ErrWorkdirIdentityDrifted.Error()) ||
		strings.Contains(lower, gotools.ErrDirIdentityDrifted.Error()) ||
		strings.Contains(lower, gitidentity.ErrIdentityDrifted.Error()) ||
		strings.Contains(lower, "physical directory changed") ||
		strings.Contains(lower, "changed physical directory") ||
		strings.Contains(lower, "physical identity drifted") ||
		strings.Contains(lower, "does not match physical identity") ||
		strings.Contains(lower, "does not match pinned physical directory") ||
		strings.Contains(lower, "canonical path changed") ||
		strings.Contains(lower, "resolved path changed") ||
		strings.Contains(lower, "became inaccessible during execution") ||
		strings.Contains(lower, "became inaccessible during verification") ||
		strings.Contains(lower, "missing baseline physical directory identity") ||
		strings.Contains(lower, "git branch changed") ||
		strings.Contains(lower, "git directory identity changed") ||
		strings.Contains(lower, "worktree instance identity changed") ||
		strings.Contains(lower, "git head switched") ||
		strings.Contains(lower, "detached git head") ||
		strings.Contains(lower, "git head commit changed") ||
		strings.Contains(lower, "shared reftable") ||
		strings.Contains(lower, "worktree .git pointer changed")
}

func detectReportDirIdentityDrift(rep *gotools.TestReport) (bool, string) {
	if rep == nil || !rep.SnapshotIncomplete {
		return false, ""
	}
	for _, w := range rep.SnapshotWarnings {
		if isDirIdentityDriftMessage(w) {
			return true, strings.TrimSpace(w)
		}
	}
	if isDirIdentityDriftMessage(rep.BuildErr) {
		return true, strings.TrimSpace(rep.BuildErr)
	}
	return false, ""
}

func dirtyBufferInfosEqual(a, b []engine.DirtyBufferInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].RelPath != b[i].RelPath || a[i].Version != b[i].Version {
			return false
		}
	}
	return true
}

func mergeUniqueDirtyPaths(existing []string, pre, post []engine.DirtyBufferInfo) []string {
	seen := make(map[string]struct{}, len(existing)+len(pre)+len(post))
	out := make([]string, 0, len(existing)+len(pre)+len(post))
	add := func(p string) {
		p = nonEmptyWorkflowPath(p)
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, p := range existing {
		add(p)
	}
	for _, d := range pre {
		add(d.RelPath)
	}
	for _, d := range post {
		add(d.RelPath)
	}
	sort.Strings(out)
	return out
}

// DetermineTestPackages infers targeted Go package patterns from edited file
// paths (accepting either relative paths or absolute paths under rootDir).
// An explicit non-default userPkg (anything other than "" or "./...") wins.
func DetermineTestPackages(changedPaths []string, rootDir, userPkg string) string {
	userPkg = strings.TrimSpace(userPkg)
	if userPkg != "" && userPkg != "./..." {
		return userPkg
	}
	seen := map[string]bool{}
	var dirs []string
	for _, raw := range changedPaths {
		if !strings.HasSuffix(raw, ".go") {
			continue
		}
		p := raw
		if filepath.IsAbs(p) && nonEmptyWorkflowPath(rootDir) != "" {
			rel, err := filepath.Rel(rootDir, p)
			if err != nil || strings.HasPrefix(rel, "..") {
				continue
			}
			p = rel
		}
		if filepath.IsAbs(p) {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(p))
		pkg := "."
		if dir != "." && dir != "" {
			pkg = "./" + strings.TrimPrefix(dir, "./")
		}
		if !seen[pkg] {
			seen[pkg] = true
			dirs = append(dirs, pkg)
		}
	}
	if len(dirs) == 0 {
		if userPkg != "" {
			return userPkg
		}
		return "./..."
	}
	sort.Strings(dirs)
	if len(dirs) == 1 {
		return dirs[0]
	}
	return "./..."
}

func attachEngineDirPin(ctx context.Context, pin DirIdentityPin) context.Context {
	if !pin.Active() {
		return ctx
	}
	return engine.WithTestDirExecutionIdentity(ctx, pin.ExecutionIdentity())
}

// RunChecks executes go vet and/or go test (targeting req.WorktreeDir when set,
// otherwise through svc) and formats concise diagnostic feedback for UI & AI self-healing.
func RunChecks(ctx context.Context, svc engine.Service, req CheckRequest) (CheckResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pkg := strings.TrimSpace(req.Package)
	if pkg == "" {
		pkg = "./..."
	}
	res := CheckResult{OK: true}
	var failParts []string

	worktreeDir := nonEmptyWorkflowPath(req.WorktreeDir)
	inspectDir, pinRequired := resolveWorkflowInspectDir(svc, worktreeDir, req.Root, pkg)

	markDirDriftResult := func(driftErr error, summaryPrefix string) {
		res.OK = false
		res.SnapshotIncomplete = true
		res.DirIdentityDrifted = true
		if driftErr != nil && strings.TrimSpace(res.DirIdentityErr) == "" {
			res.DirIdentityErr = driftErr.Error()
		}
		msg := summaryPrefix
		if driftErr != nil {
			msg = fmt.Sprintf("%s: %v", summaryPrefix, driftErr)
		}
		res.Summary = msg
		res.FailureLog = "### 物理目录身份校验失败\n" + msg
	}

	var dirPin DirIdentityPin
	if req.InitialDirPin != nil && req.InitialDirPin.Active() {
		dirPin = *req.InitialDirPin
		if driftErr := dirPin.Verify(); driftErr != nil {
			markDirDriftResult(driftErr, "目标物理目录已变更，已中止验证")
			return res, driftErr
		}
		if inspectDir != "" {
			if driftErr := dirPin.verifyTargetDir(inspectDir); driftErr != nil {
				markDirDriftResult(driftErr, "目标物理目录与初始工作区身份不匹配，已中止验证")
				return res, driftErr
			}
		} else {
			inspectDir = dirPin.RawDir()
		}
	} else if inspectDir != "" {
		var pinErr error
		dirPin, pinErr = CaptureDirIdentityPin(inspectDir)
		if pinErr != nil && pinRequired {
			driftErr := fmt.Errorf("%w: verify workspace directory %q: %v", ErrWorkdirIdentityDrifted, inspectDir, pinErr)
			markDirDriftResult(driftErr, "目标物理目录不可访问或已变更，已中止验证")
			return res, driftErr
		}
	}

	verifyPin := func() error {
		if err := dirPin.Verify(); err != nil {
			return err
		}
		if inspectDir != "" && inspectDir != dirPin.RawDir() && inspectDir != dirPin.CanonPath() {
			return dirPin.verifyTargetDir(inspectDir)
		}
		return nil
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return CheckResult{}, ctxErr
	}

	var dirDriftSummary string
	if req.RunVet {
		if driftErr := verifyPin(); driftErr != nil {
			markDirDriftResult(driftErr, "go vet 启动前目标物理目录已变更，已中止验证")
			return res, driftErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CheckResult{}, ctxErr
		}
		var vetRes *engine.GoCheckResult
		var err error
		var vetWatchDrift error
		if worktreeDir != "" {
			vetDir := worktreeDir
			if dirPin.Active() {
				vetDir = dirPin.CanonPath()
			}
			var vetVerify func() error
			if dirPin.Active() {
				vetVerify = verifyPin
			}
			vetRes, err = runGoVetInDir(ctx, vetDir, pkg, dirPin, vetVerify)
		} else {
			vetCtx := ctx
			var vetCancel context.CancelFunc
			var stopWatch func()
			var getWatchDrift func() error
			if dirPin.Active() {
				vetCtx = attachEngineDirPin(vetCtx, dirPin)
				vetCtx = dirPin.attachWatchTargets(vetCtx)
				vetCtx = gotools.WithTestDirIdentityGuard(vetCtx, verifyPin)
				vetCtx, vetCancel = context.WithCancel(vetCtx)
				stopWatch, getWatchDrift = startDirPinWatcherWithPin(vetCtx, dirPin, verifyPin, vetCancel)
			}
			vetRes, err = svc.RunGoCheck(vetCtx, "vet", pkg, req.Root)
			if stopWatch != nil {
				stopWatch()
			}
			if vetCancel != nil {
				vetCancel()
			}
			if getWatchDrift != nil {
				vetWatchDrift = getWatchDrift()
			}
		}
		if vetWatchDrift != nil {
			wrapped := vetWatchDrift
			if !errors.Is(wrapped, ErrWorkdirIdentityDrifted) {
				wrapped = fmt.Errorf("%w: %v", ErrWorkdirIdentityDrifted, vetWatchDrift)
			}
			if res.VetResult != nil {
				res.VetResult.OK = false
			}
			markDirDriftResult(wrapped, "验证期间目标物理目录已变更，go vet 结果已失效")
			return res, wrapped
		}
		if err != nil {
			if driftErr := verifyPin(); driftErr != nil {
				wrapped := fmt.Errorf("%w: run go vet: %v", driftErr, err)
				markDirDriftResult(wrapped, "验证期间目标物理目录已变更，go vet 结果已失效")
				return res, wrapped
			}
			if errors.Is(err, ErrWorkdirIdentityDrifted) || errors.Is(err, gotools.ErrDirIdentityDrifted) || isDirIdentityDriftMessage(err.Error()) {
				wrapped := err
				if !errors.Is(wrapped, ErrWorkdirIdentityDrifted) {
					wrapped = fmt.Errorf("%w: run go vet: %v", ErrWorkdirIdentityDrifted, err)
				}
				markDirDriftResult(wrapped, "验证期间目标物理目录已变更，go vet 结果已失效")
				return res, wrapped
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return CheckResult{}, fmt.Errorf("run go vet: %w", ctxErr)
			}
			return CheckResult{}, fmt.Errorf("run go vet: %w", err)
		}
		if driftErr := verifyPin(); driftErr != nil {
			if vetRes != nil {
				vetRes.OK = false
			}
			res.VetResult = vetRes
			markDirDriftResult(driftErr, "验证期间目标物理目录已变更，go vet 结果已失效")
			return res, driftErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CheckResult{}, fmt.Errorf("run go vet: %w", ctxErr)
		}
		res.VetResult = vetRes
		if vetRes != nil && !vetRes.OK {
			res.OK = false
			failParts = append(failParts, "### go vet 失败\n```\n"+truncateLog(vetRes.Output, 6000)+"\n```")
		}
	}

	isDiskDirty := false
	if req.RunTests && res.OK {
		if driftErr := verifyPin(); driftErr != nil {
			markDirDriftResult(driftErr, "测试启动前目标物理目录已变更，已中止测试")
			return res, driftErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CheckResult{}, ctxErr
		}
		var (
			dirtyInsp    dirtyBufferInspector
			hasDirtyInsp bool
			verInsp      bufferVersionInspector
			hasVerInsp   bool
			preDirty     []engine.DirtyBufferInfo
			postDirty    []engine.DirtyBufferInfo
			preVersions  map[string]uint64
			postVersions map[string]uint64
		)
		if svc != nil {
			dirtyInsp, hasDirtyInsp = svc.(dirtyBufferInspector)
			verInsp, hasVerInsp = svc.(bufferVersionInspector)
		}
		if hasDirtyInsp {
			preDirty = dirtyInsp.DirtyFilesInDir(inspectDir)
		}
		if hasVerInsp {
			preVersions = verInsp.BufferVersionsInDir(inspectDir)
		}

		// Re-verify physical directory identity AFTER BufferVersionsInDir /
		// DirtyFilesInDir and right BEFORE invoking Engine or gotools so a swap
		// during buffer inspection never executes replacement repository tests.
		if driftErr := verifyPin(); driftErr != nil {
			markDirDriftResult(driftErr, "测试启动前目标物理目录已变更，已中止测试")
			return res, driftErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CheckResult{}, ctxErr
		}

		runCtx := ctx
		if dirPin.Active() {
			runCtx = attachEngineDirPin(runCtx, dirPin)
			runCtx = dirPin.attachWatchTargets(runCtx)
			runCtx = gotools.WithTestDirIdentityGuard(runCtx, verifyPin)
		}

		var rep *gotools.TestReport
		var err error
		if worktreeDir != "" {
			testDir := worktreeDir
			if dirPin.Active() {
				testDir = dirPin.CanonPath()
			}
			modReadonly := shouldUseModReadonlyInDir(testDir)
			if driftErr := verifyPin(); driftErr != nil {
				markDirDriftResult(driftErr, "测试启动前目标物理目录已变更，已中止测试")
				return res, driftErr
			}
			rep, err = gotools.RunTests(runCtx, testDir, gotools.TestRequest{
				Package:     pkg,
				Race:        req.Race,
				ModReadonly: modReadonly,
				OnLine:      req.OnTestLine,
			})
		} else {
			rep, err = svc.RunTests(runCtx, gotools.TestRequest{
				Root:    req.Root,
				Package: pkg,
				Race:    req.Race,
				OnLine:  req.OnTestLine,
			})
		}
		if err != nil {
			res.TestReport = rep
			if errors.Is(err, ErrWorkdirIdentityDrifted) || errors.Is(err, gotools.ErrDirIdentityDrifted) || isDirIdentityDriftMessage(err.Error()) {
				wrapped := err
				if !errors.Is(wrapped, ErrWorkdirIdentityDrifted) {
					wrapped = fmt.Errorf("%w: run go test: %w", ErrWorkdirIdentityDrifted, err)
				}
				markDirDriftResult(wrapped, "测试执行期间目标物理目录已变更，结果已失效")
				if rep != nil {
					rep.SnapshotIncomplete = true
					if strings.TrimSpace(rep.BuildErr) == "" {
						rep.BuildErr = res.Summary
					}
				}
				return res, wrapped
			}
			if driftErr := verifyPin(); driftErr != nil {
				wrapped := fmt.Errorf("%w: run go test: %v", driftErr, err)
				markDirDriftResult(wrapped, "测试执行期间目标物理目录已变更，结果已失效")
				if rep != nil {
					rep.SnapshotIncomplete = true
					if strings.TrimSpace(rep.BuildErr) == "" {
						rep.BuildErr = res.Summary
					}
				}
				return res, wrapped
			}
			if drifted, reason := detectReportDirIdentityDrift(rep); drifted {
				wrapped := fmt.Errorf("%w: %s (run go test: %v)", ErrWorkdirIdentityDrifted, reason, err)
				markDirDriftResult(wrapped, "测试执行期间目标物理目录已变更，结果已失效")
				if rep != nil && strings.TrimSpace(rep.BuildErr) == "" {
					rep.BuildErr = reason
				}
				return res, wrapped
			}
			return CheckResult{}, fmt.Errorf("run go test: %w", err)
		}
		res.TestReport = rep
		postDriftErr := verifyPin()
		if rep == nil {
			res.OK = false
			failParts = append(failParts, formatTestFailures(nil, false, false))
			if postDriftErr != nil {
				markDirDriftResult(postDriftErr, "测试执行期间目标物理目录已变更，结果已失效")
				return res, postDriftErr
			}
		} else {
			if hasDirtyInsp {
				postDirty = dirtyInsp.DirtyFilesInDir(inspectDir)
			}
			if hasVerInsp {
				postVersions = verInsp.BufferVersionsInDir(inspectDir)
			}

			const midRunDirtyWarning = "测试执行期间 Live 缓冲区发生了未保存修改，结果已失效"
			midRunChanged := false
			if hasDirtyInsp && (!dirtyBufferInfosEqual(preDirty, postDirty) || (len(postDirty) > 0 && len(preDirty) == 0)) {
				midRunChanged = true
			}
			if hasVerInsp && !maps.Equal(preVersions, postVersions) {
				midRunChanged = true
			}
			if midRunChanged {
				rep.SnapshotIncomplete = true
				if !slices.Contains(rep.SnapshotWarnings, midRunDirtyWarning) {
					rep.SnapshotWarnings = append(rep.SnapshotWarnings, midRunDirtyWarning)
				}
			}
			if postDriftErr != nil {
				driftMsg := fmt.Sprintf("测试执行期间目标物理目录已变更，结果已失效: %v", postDriftErr)
				res.DirIdentityDrifted = true
				res.DirIdentityErr = postDriftErr.Error()
				dirDriftSummary = driftMsg
				rep.SnapshotIncomplete = true
				if !slices.Contains(rep.SnapshotWarnings, driftMsg) {
					rep.SnapshotWarnings = append(rep.SnapshotWarnings, driftMsg)
				}
				if strings.TrimSpace(rep.BuildErr) == "" {
					rep.BuildErr = driftMsg
				}
			} else if drifted, reason := detectReportDirIdentityDrift(rep); drifted {
				res.DirIdentityDrifted = true
				res.DirIdentityErr = reason
				dirDriftSummary = reason
				rep.SnapshotIncomplete = true
				if strings.TrimSpace(rep.BuildErr) == "" {
					rep.BuildErr = reason
				}
			}
			if rep.VerifyMode == "temp_snapshot" && hasDirtyInsp && len(postDirty) > 0 {
				for _, d := range postDirty {
					if !slices.Contains(rep.DirtyBuffers, d.RelPath) {
						rep.SnapshotIncomplete = true
						if !slices.Contains(rep.SnapshotWarnings, midRunDirtyWarning) {
							rep.SnapshotWarnings = append(rep.SnapshotWarnings, midRunDirtyWarning)
						}
						break
					}
				}
			}
			if hasDirtyInsp {
				if merged := mergeUniqueDirtyPaths(rep.DirtyBuffers, preDirty, postDirty); len(merged) > 0 {
					rep.DirtyBuffers = merged
				}
			}

			if len(rep.DirtyBuffers) > 0 {
				res.DirtyBuffers = append([]string(nil), rep.DirtyBuffers...)
			}
			res.SnapshotIncomplete = rep.SnapshotIncomplete
			isDiskDirty = (len(rep.DirtyBuffers) > 0 || len(postDirty) > 0) && (rep.VerifyMode == "" || rep.VerifyMode == "disk")
			isNoTests := rep.NoTests || (!rep.HasFailure() && rep.Passed == 0)
			if isNoTests {
				res.NoTests = true
			}
			if rep.HasFailure() || isDiskDirty || rep.SnapshotIncomplete || res.DirIdentityDrifted || isNoTests || !rep.PassedVerificationGate() {
				res.OK = false
				failParts = append(failParts, formatTestFailures(rep, isDiskDirty, isNoTests))
			}
		}
	}

	if res.OK {
		if res.TestReport != nil {
			res.Summary = fmt.Sprintf("检查通过：通过 %d 个测试（跳过 %d）", res.TestReport.Passed, res.TestReport.Skipped)
		} else {
			res.Summary = "go vet 检查通过"
		}
	} else {
		res.FailureLog = strings.Join(failParts, "\n\n")
		if dirDriftSummary != "" {
			res.Summary = dirDriftSummary
		} else if res.VetResult != nil && !res.VetResult.OK {
			res.Summary = "go vet 校验未通过"
		} else if req.RunTests {
			res.Summary = formatTestSummary(res.TestReport, isDiskDirty, res.NoTests)
		} else {
			res.Summary = "go vet 校验未通过"
		}
	}
	if res.DirIdentityDrifted {
		driftErr := ErrWorkdirIdentityDrifted
		if strings.TrimSpace(res.DirIdentityErr) != "" {
			driftErr = fmt.Errorf("%w: %s", ErrWorkdirIdentityDrifted, res.DirIdentityErr)
		}
		return res, driftErr
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return CheckResult{}, ctxErr
	}
	return res, nil
}

func formatTestSummary(rep *gotools.TestReport, isDiskDirty, isNoTests bool) string {
	if rep == nil {
		return "测试失败：未返回测试报告"
	}
	var head string
	switch {
	case rep.Failed > 0:
		head = fmt.Sprintf("测试失败：%d 个失败 / %d 个通过", rep.Failed, rep.Passed)
	case rep.Truncated:
		head = "测试输出被截断，结果不完整"
	case strings.TrimSpace(rep.BuildErr) != "":
		head = "测试编译/包级失败"
	case len(rep.FailedPackages) > 0:
		head = fmt.Sprintf("测试包失败（%d 个包）", len(rep.FailedPackages))
	case strings.TrimSpace(rep.ExitErr) != "" || rep.ExitCode != 0:
		head = "测试进程异常退出"
	case isDiskDirty:
		head = "Live 缓冲区存在未保存改动（未参与磁盘测试），磁盘测试结果不可作为通过依据"
	case rep.SnapshotIncomplete:
		head = "临时快照不完整，测试结果不可作为通过依据"
	case isNoTests:
		head = "未执行任何有效测试用例，不能判定验证通过"
	default:
		head = "测试校验未通过"
	}

	var details []string
	if len(rep.FailedPackages) > 0 {
		details = append(details, "失败包: "+strings.Join(rep.FailedPackages, ", "))
	}
	if rep.Truncated {
		details = append(details, "输出已截断")
	}
	if exitErr := strings.TrimSpace(rep.ExitErr); exitErr != "" {
		details = append(details, "退出: "+exitErr)
	} else if rep.ExitCode != 0 {
		details = append(details, fmt.Sprintf("退出码: %d", rep.ExitCode))
	}
	if buildErr := firstNonEmptyLine(rep.BuildErr); buildErr != "" {
		details = append(details, "错误: "+truncateLog(buildErr, 120))
	}
	if isDiskDirty {
		details = append(details, "未保存文件: "+strings.Join(rep.DirtyBuffers, ", "))
	}
	if rep.SnapshotIncomplete {
		if len(rep.SnapshotWarnings) > 0 {
			details = append(details, "快照警告: "+truncateLog(strings.Join(rep.SnapshotWarnings, "; "), 200))
		} else {
			details = append(details, "快照不完整")
		}
	}
	if isNoTests && rep.Skipped > 0 {
		details = append(details, fmt.Sprintf("通过 0 / 跳过 %d", rep.Skipped))
	}
	if len(details) == 0 {
		return head
	}
	return head + "（" + strings.Join(details, "；") + "）"
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func formatTestFailures(rep *gotools.TestReport, isDiskDirty, isNoTests bool) string {
	var b strings.Builder
	b.WriteString("### go test 失败详情\n")
	if rep == nil {
		b.WriteString("测试未返回有效报告（TestReport 为空）。\n")
		return b.String()
	}
	if len(rep.FailedPackages) > 0 {
		fmt.Fprintf(&b, "失败包：%s\n", strings.Join(rep.FailedPackages, ", "))
	}
	if exitErr := strings.TrimSpace(rep.ExitErr); exitErr != "" {
		if rep.ExitCode != 0 {
			fmt.Fprintf(&b, "退出状态：%s (exit code %d)\n", exitErr, rep.ExitCode)
		} else {
			fmt.Fprintf(&b, "退出状态：%s\n", exitErr)
		}
	} else if rep.ExitCode != 0 {
		fmt.Fprintf(&b, "退出码：%d\n", rep.ExitCode)
	}
	if rep.Truncated {
		b.WriteString("警告：go test 输出被截断，测试结果不完整。\n")
	}
	if isDiskDirty {
		fmt.Fprintf(&b, "Live 缓冲区存在未保存改动（未参与磁盘测试），磁盘测试结果不可作为通过依据：%s\n", strings.Join(rep.DirtyBuffers, ", "))
	}
	if rep.SnapshotIncomplete {
		b.WriteString("临时快照不完整，测试结果不可作为通过依据：\n")
		if len(rep.SnapshotWarnings) == 0 {
			b.WriteString("- 临时快照存在未完整复制或运行期变更\n")
		} else {
			for _, w := range rep.SnapshotWarnings {
				fmt.Fprintf(&b, "- %s\n", w)
			}
		}
	}
	if isNoTests {
		if rep.Skipped > 0 {
			fmt.Fprintf(&b, "未执行任何有效测试用例，不能判定验证通过（通过 0，跳过 %d）。\n", rep.Skipped)
		} else {
			b.WriteString("未执行任何有效测试用例，不能判定验证通过。\n")
		}
	}
	if strings.TrimSpace(rep.BuildErr) != "" {
		b.WriteString("编译/包级错误：\n```\n")
		b.WriteString(truncateLog(rep.BuildErr, 5000))
		b.WriteString("\n```\n")
	}
	failedCount := 0
	for _, tc := range rep.Cases {
		if tc.Status != "fail" {
			continue
		}
		failedCount++
		if failedCount > 15 {
			b.WriteString("... (更多失败用例已省略)\n")
			break
		}
		fmt.Fprintf(&b, "- `%s` (%s)\n", tc.Name, tc.Package)
		if out := strings.TrimSpace(tc.Output); out != "" {
			b.WriteString("```\n")
			b.WriteString(truncateLog(out, 1500))
			b.WriteString("\n```\n")
		}
	}
	return b.String()
}

func shouldUseModReadonlyInDir(dir string) bool {
	if strings.Contains(os.Getenv("GOFLAGS"), "-mod=") {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "vendor", "modules.txt")); err != nil {
		return true
	}
	return lsp.HasInconsistentVendor(dir)
}

func startDirPinWatcher(ctx context.Context, verify func() error, onDrift func()) (stop func(), getDrift func() error) {
	return startDirPinWatcherWithPin(ctx, DirIdentityPin{}, verify, onDrift)
}

func startDirPinWatcherWithPin(ctx context.Context, pin DirIdentityPin, verify func() error, onDrift func()) (stop func(), getDrift func() error) {
	if verify == nil && !pin.Active() {
		return func() {}, func() error { return nil }
	}
	var (
		mu       sync.Mutex
		driftErr error
		stopCh   = make(chan struct{})
		stopOnce sync.Once
		wg       sync.WaitGroup
		dirWatch *gotools.DirEventWatch
	)
	record := func(err error) {
		if err == nil {
			return
		}
		mu.Lock()
		if driftErr == nil {
			driftErr = err
		}
		mu.Unlock()
		if onDrift != nil {
			onDrift()
		}
	}
	if pin.Active() {
		var watchErr error
		dirWatch, watchErr = gotools.StartDirEventWatchMulti(pin.watchTargets())
		if watchErr != nil {
			record(fmt.Errorf("%w: arm directory event watch: %v", ErrWorkdirIdentityDrifted, watchErr))
		}
	}
	if verify != nil {
		if err := verify(); err != nil {
			record(err)
		}
	}
	if dirWatch != nil {
		if err := dirWatch.WaitPending(); err != nil {
			record(err)
		} else if err := dirWatch.Drifted(); err != nil {
			record(err)
		}
	}
	mu.Lock()
	alreadyDrifted := driftErr != nil
	mu.Unlock()
	if !alreadyDrifted {
		if dirWatch != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				evCh := dirWatch.Events()
				for {
					select {
					case <-stopCh:
						return
					case <-ctx.Done():
						return
					case evErr := <-evCh:
						if evErr != nil {
							record(evErr)
							return
						}
					}
				}
			}()
		}
		if verify != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-stopCh:
						return
					case <-ctx.Done():
						return
					case <-ticker.C:
						if err := verify(); err != nil {
							record(err)
							return
						}
					}
				}
			}()
		}
	}
	stop = func() {
		stopOnce.Do(func() {
			close(stopCh)
			wg.Wait()
			if dirWatch != nil {
				if watchErr := dirWatch.DrainCheck(); watchErr != nil {
					record(watchErr)
				}
				dirWatch.Close()
			}
		})
	}
	getDrift = func() error {
		mu.Lock()
		defer mu.Unlock()
		return driftErr
	}
	return stop, getDrift
}

func runGoVetInDir(ctx context.Context, dir, pkg string, pin DirIdentityPin, verify func() error) (*engine.GoCheckResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.HasPrefix(pkg, "-") {
		return nil, fmt.Errorf("invalid go package pattern %q", pkg)
	}
	if verify != nil {
		if driftErr := verify(); driftErr != nil {
			return nil, driftErr
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	args := []string{"vet"}
	if shouldUseModReadonlyInDir(dir) {
		args = append(args, "-mod=readonly")
	}
	args = append(args, pkg)
	start := time.Now()

	runCtx := ctx
	if verify != nil {
		runCtx = gotools.WithTestDirIdentityGuard(runCtx, verify)
	}
	if pin.Active() {
		runCtx = pin.attachWatchTargets(runCtx)
	}
	out, err := gotools.RunCommandInDirWithGuard(runCtx, dir, "go", args...)

	if errors.Is(err, ErrWorkdirIdentityDrifted) {
		return nil, err
	}
	if errors.Is(err, gotools.ErrDirIdentityDrifted) {
		return nil, fmt.Errorf("%w: %v", ErrWorkdirIdentityDrifted, err)
	}
	if verify != nil {
		if dErr := verify(); dErr != nil {
			return nil, dErr
		}
	}
	if errors.Is(err, gotools.ErrProcessGroupCleanupFailed) {
		return nil, fmt.Errorf("go vet process group cleanup failed: %w", err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return &engine.GoCheckResult{
				Kind:       "vet",
				Package:    pkg,
				OK:         false,
				Output:     strings.TrimSpace(string(out)),
				DurationMs: time.Since(start).Milliseconds(),
			}, nil
		}
		return nil, err
	}
	return &engine.GoCheckResult{
		Kind:       "vet",
		Package:    pkg,
		OK:         true,
		Output:     strings.TrimSpace(string(out)),
		DurationMs: time.Since(start).Milliseconds(),
	}, nil
}

func truncateLog(s string, maxChars int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	return string(r[:maxChars]) + "\n... [truncated]"
}
