package ai

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/fsident"
	"gode/internal/git"
	"gode/internal/gotools"
	"gode/internal/lsp"
)

// WorktreeDirPin immutably captures the physical directory identity
// (os.FileInfo, raw path, canonical path) and optional linked Git worktree
// identity captured when a worktree or task directory was prepared. Passing it
// via WithWorktreeDirPin lets SendPromptInWorktreeWait and scheduledToolService
// verify the exact pre-turn directory identity before stamping a session,
// before entering backend.RunTurn, before every tool write, and after every
// approval wait.
type WorktreeDirPin struct {
	RawDir     string
	CanonDir   string
	DirInfo    os.FileInfo
	RepoRoot   string
	GitDir     string
	Branch     string
	Detached   bool
	HasBranch  bool // when true and Branch == "", explicitly requires detached HEAD
	InstanceID string
}

type worktreeDirPinContextKey struct{}

// WithWorktreeDirPin attaches an immutable WorktreeDirPin to ctx.
func WithWorktreeDirPin(ctx context.Context, pin WorktreeDirPin) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, worktreeDirPinContextKey{}, pin)
}

// WorktreeDirPinFromContext extracts a WorktreeDirPin attached via WithWorktreeDirPin.
func WorktreeDirPinFromContext(ctx context.Context) (WorktreeDirPin, bool) {
	if ctx == nil {
		return WorktreeDirPin{}, false
	}
	pin, ok := ctx.Value(worktreeDirPinContextKey{}).(WorktreeDirPin)
	return pin, ok && pin.Active()
}

// Active reports whether p pins any physical directory or linked Git worktree identity.
func (p WorktreeDirPin) Active() bool {
	return rawFSPath(p.RawDir) != "" ||
		rawFSPath(p.CanonDir) != "" ||
		p.DirInfo != nil ||
		rawFSPath(p.GitDir) != "" ||
		strings.TrimSpace(p.Branch) != "" ||
		p.HasBranch ||
		p.Detached ||
		strings.TrimSpace(p.InstanceID) != ""
}

// CaptureWorktreeDirPin captures a read-only physical directory identity (and,
// when rawDir is a linked Git worktree, its current GitDir, Branch, Detached,
// and existing InstanceID without mutating disk) for subsequent verification.
func CaptureWorktreeDirPin(rawDir, repoRoot string) (WorktreeDirPin, error) {
	raw := rawFSPath(rawDir)
	if raw == "" {
		return WorktreeDirPin{}, fmt.Errorf("%w: worktree directory is empty", ErrWorktreeUnavailable)
	}
	info, err := os.Stat(raw)
	if err != nil || !info.IsDir() {
		return WorktreeDirPin{}, fmt.Errorf("%w: %s", ErrWorktreeUnavailable, raw)
	}
	canon := git.CanonicalPath(raw)
	if canon == "" {
		return WorktreeDirPin{}, fmt.Errorf("%w: unable to resolve canonical path for %s", ErrWorktreeUnavailable, raw)
	}
	canonInfo, cErr := os.Stat(canon)
	if cErr != nil || !canonInfo.IsDir() || !os.SameFile(info, canonInfo) {
		return WorktreeDirPin{}, fmt.Errorf("%w: canonical path %q does not match %q", ErrWorktreeUnavailable, canon, raw)
	}
	pin := WorktreeDirPin{
		RawDir:   safeCleanFSPath(raw),
		CanonDir: canon,
		DirInfo:  info,
		RepoRoot: rawFSPath(repoRoot),
	}
	if isLinkedWorktreeMarker(raw) || isLinkedGitWorktree(raw) {
		gitDir, instID, branch, wtErr := VerifyWorktreeInstance(raw, rawFSPath(repoRoot), "", "", "")
		if wtErr != nil {
			return WorktreeDirPin{}, wtErr
		}
		pin.GitDir = gitDir
		pin.InstanceID = instID
		pin.Branch = strings.TrimSpace(branch)
		pin.Detached = pin.Branch == ""
		pin.HasBranch = true
	}
	return pin, nil
}

func verifyPinnedPhysicalDir(rawDir, canonDir string, expectedInfo os.FileInfo) error {
	raw := rawFSPath(rawDir)
	canon := rawFSPath(canonDir)
	if raw == "" {
		raw = canon
	}
	if raw == "" && expectedInfo == nil {
		return nil
	}
	if raw == "" {
		return fmt.Errorf("%w: pinned directory path is empty", ErrWorktreeUnavailable)
	}
	rawInfo, err := os.Stat(raw)
	if err != nil || !rawInfo.IsDir() {
		return fmt.Errorf("%w: 固定执行目录不可用 (%s)", ErrWorktreeUnavailable, raw)
	}
	if expectedInfo != nil && !os.SameFile(expectedInfo, rawInfo) {
		return fmt.Errorf("%w: 固定执行目录物理实体已被替换 (%s)", ErrWorktreeUnavailable, raw)
	}
	curCanon := git.CanonicalPath(raw)
	if curCanon == "" {
		return fmt.Errorf("%w: 无法解析固定执行目录的规范路径 (%s)", ErrWorktreeUnavailable, raw)
	}
	if canon != "" && !git.SamePath(curCanon, canon) {
		return fmt.Errorf("%w: 固定执行目录规范路径已漂移 (%s -> %s)", ErrWorktreeUnavailable, canon, curCanon)
	}
	curCanonInfo, ccErr := os.Stat(curCanon)
	if ccErr != nil || !curCanonInfo.IsDir() {
		return fmt.Errorf("%w: 固定执行目录规范路径不可用 (%s)", ErrWorktreeUnavailable, curCanon)
	}
	if expectedInfo != nil && !os.SameFile(expectedInfo, curCanonInfo) {
		return fmt.Errorf("%w: 固定执行目录规范路径物理实体已变更 (%s)", ErrWorktreeUnavailable, curCanon)
	}
	if canon != "" {
		canonInfo, cErr := os.Stat(canon)
		if cErr != nil || !canonInfo.IsDir() {
			return fmt.Errorf("%w: 固定执行目录原规范路径不可用 (%s)", ErrWorktreeUnavailable, canon)
		}
		if expectedInfo != nil && !os.SameFile(expectedInfo, canonInfo) {
			return fmt.Errorf("%w: 固定执行目录原规范路径物理实体已变更 (%s)", ErrWorktreeUnavailable, canon)
		}
	}
	return nil
}

// Verify checks that the filesystem directory (and optional linked Git
// worktree gitdir/branch/instance identity) still matches p.
func (p WorktreeDirPin) Verify() error {
	if !p.Active() {
		return nil
	}
	rawDir := rawFSPath(p.RawDir)
	canonDir := rawFSPath(p.CanonDir)
	if rawDir == "" {
		rawDir = canonDir
	}
	if err := verifyPinnedPhysicalDir(rawDir, canonDir, p.DirInfo); err != nil {
		return err
	}
	needGit := rawFSPath(p.GitDir) != "" ||
		strings.TrimSpace(p.InstanceID) != "" ||
		strings.TrimSpace(p.Branch) != "" ||
		p.HasBranch ||
		p.Detached
	if needGit {
		if rawDir == "" {
			return fmt.Errorf("%w: pinned worktree path is empty", ErrWorktreeUnavailable)
		}
		expectDetached := p.Detached || (p.HasBranch && strings.TrimSpace(p.Branch) == "")
		expBranch := strings.TrimSpace(p.Branch)
		if expectDetached {
			expBranch = ""
		}
		if strings.TrimSpace(p.InstanceID) != "" {
			if _, _, _, err := VerifyWorktreeInstanceFull(rawDir, rawFSPath(p.RepoRoot), rawFSPath(p.GitDir), p.InstanceID, expBranch, expectDetached); err != nil {
				return err
			}
		} else {
			_, _, actualBranch, err := VerifyWorktreeInstance(rawDir, rawFSPath(p.RepoRoot), rawFSPath(p.GitDir), "", expBranch)
			if err != nil {
				return err
			}
			if expectDetached && strings.TrimSpace(actualBranch) != "" {
				return fmt.Errorf("%w: 工作树已从确认的分离 HEAD 切换到分支 %q", ErrWorktreeUnavailable, strings.TrimSpace(actualBranch))
			}
		}
	}
	return nil
}

// Both scheduled services authorize actual operations against the task session.
// Only an isolated checkout persists edits that would normally stay in the UI.
type scheduledToolService struct {
	*engine.Engine
	host                    *engine.Engine
	broker                  *ApprovalBroker
	req                     TurnRequest
	prompts                 chan struct{}
	life                    context.Context
	stop                    context.CancelFunc
	isolated                bool
	hostWorktreeGuard       bool                   // host-root interactive guard: preserves live engine/buffers & normal interactive approval rules while enforcing worktree binding before writes
	interactiveAuto         bool                   // set only for interactive SendPromptInWorktreeWait turns
	checkpoint              atomic.Pointer[string] // bound once, after the scheduler has claimed the turn
	enforceWorktreeIdentity bool
	boundWorktreeDir        string
	boundRepoRoot           string
	boundWorktreeGitDir     string
	boundWorktreeInstanceID string
	boundWorktreeBranch     string
	boundWorktreeDetached   bool
	pinnedRawWorkdir        string
	pinnedCanonWorkdir      string
	pinnedWorkdirInfo       os.FileInfo
	pinnedExplicit          bool
	bindingErr              atomic.Pointer[error]
	beforeToolWrite         func(sessionID, toolName string, resolvedPaths []string) error
	livePolicyCheck         atomic.Pointer[liveToolPolicyCheckFunc]
	stageHandlesMu          sync.Mutex
	stageHandles            map[string]*scheduledStageHandle
}

type scheduledStageHandle struct {
	plan      *engine.GitStagePlan
	callerKey string
	expiresAt time.Time
	consumed  bool
}

func (s *scheduledToolService) setLivePolicyCheck(fn liveToolPolicyCheckFunc) {
	if s == nil {
		return
	}
	if fn == nil {
		s.livePolicyCheck.Store(nil)
		return
	}
	s.livePolicyCheck.Store(&fn)
}

func (s *scheduledToolService) getLivePolicyCheck() liveToolPolicyCheckFunc {
	if s == nil {
		return nil
	}
	if p := s.livePolicyCheck.Load(); p != nil {
		return *p
	}
	return nil
}

func (s *scheduledToolService) enforceLivePolicy(ctx context.Context, toolName string, args any, argsJSON string, paths []string, isWrite bool) (ApprovalPolicy, error) {
	if s == nil {
		return "", nil
	}
	effApproval := s.req.Approval
	fn := liveToolPolicyCheckerFromContext(ctx)
	if fn == nil {
		fn = s.getLivePolicyCheck()
	}
	if fn != nil {
		live, err := fn(s.req.SessionID, isWrite)
		if err != nil {
			return effApproval, err
		}
		if live.Initialized {
			if live.Deleted {
				return effApproval, ErrSessionReplaced
			}
			if isWrite && (live.ForceReadOnly || live.Mode == ModeAsk || live.Mode == ModePlan) {
				return effApproval, fmt.Errorf("%w: session became read-only (%s), denied %s", ErrSessionPolicyDrift, live.Mode, toolName)
			}
			effApproval = StricterApprovalPolicy(s.req.Approval, live.Approval)
		}
	}
	if !isWrite {
		return effApproval, nil
	}
	if s.hostWorktreeGuard {
		meta := ClassifyTool(toolName, argsJSON)
		effReq := s.req
		effReq.Approval = effApproval
		checkPaths := paths
		if len(checkPaths) == 0 {
			checkPaths = []string{meta.FilePath}
		}
		for _, tp := range checkPaths {
			if denied, reason := isDeniedByDontAsk(effReq, meta, tp); denied {
				return effApproval, errors.New(reason)
			}
		}
		if effApproval == ApprovalReadOnly && meta.CanonicalName == "editor_edit" {
			saveRequested := false
			if er, ok := args.(engine.EditRequest); ok {
				saveRequested = er.Save
			} else if strings.TrimSpace(argsJSON) != "" {
				var raw map[string]any
				if json.Unmarshal([]byte(argsJSON), &raw) == nil {
					saveRequested, _ = raw["save"].(bool)
				}
			}
			if saveRequested {
				return effApproval, errors.New("当前权限为「不询问 (dontAsk)」，已自动拦截直接落盘保存 (save=true)")
			}
		}
		return effApproval, nil
	}
	if effApproval == ApprovalReadOnly {
		return effApproval, scheduleErrorf("scheduled task is read-only, denied %s", "定时任务使用只读权限，已拒绝 %s", toolName)
	}
	return effApproval, nil
}

func (s *scheduledToolService) bindPhysicalWorkdirPin(rawDir, canonDir string, info os.FileInfo, explicit bool) {
	if s == nil {
		return
	}
	if s.pinnedExplicit && !explicit {
		return
	}
	raw := rawFSPath(rawDir)
	canon := rawFSPath(canonDir)
	if raw == "" {
		raw = canon
	}
	if raw == "" && s.Engine != nil {
		raw = rawFSPath(s.Engine.RootDir())
	}
	if raw == "" {
		return
	}
	if info == nil {
		st, err := fsident.Stat(raw)
		if err != nil || !st.IsDir() {
			if explicit {
				s.pinnedRawWorkdir = safeCleanFSPath(raw)
				s.pinnedCanonWorkdir = canon
				s.pinnedWorkdirInfo = nil
				s.pinnedExplicit = true
			}
			return
		}
		info = st
	}
	if canon == "" {
		canon = git.CanonicalPath(raw)
	}
	s.pinnedRawWorkdir = safeCleanFSPath(raw)
	s.pinnedCanonWorkdir = canon
	s.pinnedWorkdirInfo = info
	if explicit {
		s.pinnedExplicit = true
	}
}

func (s *scheduledToolService) applyWorktreeDirPin(pin WorktreeDirPin) {
	if s == nil || !pin.Active() {
		return
	}
	s.bindPhysicalWorkdirPin(pin.RawDir, pin.CanonDir, pin.DirInfo, true)
}

func (s *scheduledToolService) bindWorktreeIdentityFull(workdir, repoRoot, gitDir, instanceID, branch string, detached bool) {
	if s == nil {
		return
	}
	if dir := rawFSPath(workdir); dir != "" {
		s.boundWorktreeDir = safeCleanFSPath(dir)
	}
	if repo := rawFSPath(repoRoot); repo != "" {
		s.boundRepoRoot = safeCleanFSPath(repo)
	}
	s.boundWorktreeGitDir = safeCleanFSPath(gitDir)
	s.boundWorktreeInstanceID = strings.TrimSpace(instanceID)
	if detached {
		s.boundWorktreeBranch = ""
	} else {
		s.boundWorktreeBranch = strings.TrimSpace(branch)
	}
	s.boundWorktreeDetached = detached
	s.enforceWorktreeIdentity = s.boundWorktreeInstanceID != "" || s.boundWorktreeGitDir != ""
	if !s.pinnedExplicit {
		pinDir := rawFSPath(workdir)
		if pinDir == "" && s.Engine != nil {
			pinDir = rawFSPath(s.Engine.RootDir())
		}
		if pinDir != "" {
			s.bindPhysicalWorkdirPin(pinDir, "", nil, false)
		}
	}
}

func (s *scheduledToolService) bindWorktreeIdentity(workdir, repoRoot, gitDir, instanceID, branch string) {
	s.bindWorktreeIdentityFull(workdir, repoRoot, gitDir, instanceID, branch, false)
}

func (s *scheduledToolService) worktreeBindingErr() error {
	if s == nil {
		return nil
	}
	if p := s.bindingErr.Load(); p != nil {
		return *p
	}
	return nil
}

func (s *scheduledToolService) verifyWorktreeBinding() error {
	if s == nil {
		return nil
	}
	hasPhysPin := s.pinnedWorkdirInfo != nil || rawFSPath(s.pinnedRawWorkdir) != "" || rawFSPath(s.pinnedCanonWorkdir) != ""
	hasGitBinding := s.enforceWorktreeIdentity || strings.TrimSpace(s.boundWorktreeInstanceID) != "" || !isEmptyFSPath(s.boundWorktreeGitDir)
	if !hasPhysPin && !hasGitBinding {
		return nil
	}
	if prev := s.worktreeBindingErr(); prev != nil {
		return prev
	}
	var err error
	if hasPhysPin {
		err = verifyPinnedPhysicalDir(s.pinnedRawWorkdir, s.pinnedCanonWorkdir, s.pinnedWorkdirInfo)
	}
	if err == nil && hasGitBinding {
		dir := rawFSPath(s.boundWorktreeDir)
		if dir == "" && s.Engine != nil {
			dir = rawFSPath(s.Engine.RootDir())
		}
		if strings.TrimSpace(s.boundWorktreeInstanceID) != "" {
			_, _, _, err = VerifyWorktreeInstanceFull(dir, s.boundRepoRoot, s.boundWorktreeGitDir, s.boundWorktreeInstanceID, s.boundWorktreeBranch, s.boundWorktreeDetached)
		} else {
			var actualBranch string
			_, _, actualBranch, err = VerifyWorktreeInstance(dir, s.boundRepoRoot, s.boundWorktreeGitDir, s.boundWorktreeInstanceID, s.boundWorktreeBranch)
			if err == nil && s.boundWorktreeDetached && strings.TrimSpace(actualBranch) != "" {
				err = fmt.Errorf("%w: 工作树已从确认的分离 HEAD 切换到分支 %q，请重新确认重绑", ErrWorktreeUnavailable, strings.TrimSpace(actualBranch))
			}
		}
	}
	if err != nil {
		wrapped := fmt.Errorf("%w: 工作树在执行或审批等待期间已被重建或变更，已拒绝写入并作废旧审批 (%v)", ErrWorktreeUnavailable, err)
		if s.bindingErr.CompareAndSwap(nil, &wrapped) && s.broker != nil && s.req.SessionID != "" {
			s.broker.ClearSession(s.req.SessionID)
		}
		return wrapped
	}
	return nil
}

func (s *scheduledToolService) editContext(ctx context.Context) context.Context {
	if id := s.checkpoint.Load(); id != nil {
		return engine.WithCheckpointTurn(ctx, *id)
	}
	return engine.WithCheckpointTurn(ctx, "")
}

func newWorktreeService(eng *engine.Engine, broker *ApprovalBroker, req TurnRequest, host *engine.Engine) *scheduledToolService {
	if req.Mode == ModeAsk || req.Mode == ModePlan || req.Approval == ApprovalReadOnly {
		req.schedulePermission = ScheduleReadOnly
	}
	life, stop := context.WithCancel(context.Background())
	svc := &scheduledToolService{Engine: eng, host: host, broker: broker, req: req, prompts: make(chan struct{}, 1), life: life, stop: stop, isolated: true}
	if eng != nil {
		if rootDir := rawFSPath(eng.RootDir()); rootDir != "" {
			svc.bindPhysicalWorkdirPin(rootDir, "", nil, false)
		}
	}
	return svc
}

func newWorkspaceTaskService(host *engine.Engine, broker *ApprovalBroker, req TurnRequest) *scheduledToolService {
	s := newWorktreeService(host, broker, req, host)
	s.isolated = false
	return s
}

var _ engine.Service = (*scheduledToolService)(nil)
var _ engine.CodeActionApplier = (*scheduledToolService)(nil)
var _ engine.DepsController = (*scheduledToolService)(nil)
var _ engine.DebugAdvancedController = (*scheduledToolService)(nil)
var _ engine.GitBranchController = (*scheduledToolService)(nil)
var _ engine.GitStagePlanService = (*scheduledToolService)(nil)

// Both native MCP clients and direct model tools belong to the run that owns this service.
func (s *scheduledToolService) RecordMCPCall(ctx context.Context, rec engine.MCPCallRecord) error {
	if err := s.life.Err(); err != nil {
		return err
	}
	if !s.hostWorktreeGuard {
		rec.Source = "builtin-scheduled"
	}
	return s.Engine.RecordMCPCall(ctx, rec)
}

func (s *scheduledToolService) checkMCPPermission(ctx context.Context, tool, risk, argsJSON string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.life.Err(); err != nil {
		return err
	}
	if risk != "" && (s.req.schedulePermission == ScheduleReadOnly || s.req.Mode == ModePlan || s.req.Mode == ModeAsk || s.req.Approval == ApprovalReadOnly) {
		return scheduleErrorf("scheduled task is read-only, denied %s", "定时任务使用只读权限，已拒绝 %s", tool)
	}
	if risk == "pr_review" {
		if s.host != nil {
			return s.host.RequestMCPPermission(ctx, tool, risk, argsJSON)
		}
		return scheduleErrorf("PR action %s requires interactive confirmation", "PR 操作 %s 必须由人工交互确认", tool)
	}
	return nil
}

func schedulePermissionStrictness(p SchedulePermission) int {
	switch p {
	case ScheduleAutomatic:
		return 0
	case ScheduleRequireApproval:
		return 1
	case ScheduleReadOnly:
		return 2
	default:
		return 3
	}
}

func stricterSchedulePermission(a, b SchedulePermission) SchedulePermission {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	if schedulePermissionStrictness(b) > schedulePermissionStrictness(a) {
		return b
	}
	return a
}

// effectiveSchedulePermission derives the active schedule permission from BOTH
// the startup task ceiling (taskCeiling) and the live session mode + approval
// policy, always choosing the stricter of the two so tightening Auto -> Review
// (or ReadOnly) mid-turn cannot stay on the startup ScheduleAutomatic fast path.
func effectiveSchedulePermission(taskCeiling SchedulePermission, mode AgentMode, effApproval ApprovalPolicy) SchedulePermission {
	if effApproval == "" && taskCeiling != "" {
		if mode == ModeAsk || mode == ModePlan {
			return ScheduleReadOnly
		}
		return taskCeiling
	}
	livePerm := worktreeSchedulePermission(mode, effApproval)
	if taskCeiling == "" {
		return livePerm
	}
	return stricterSchedulePermission(taskCeiling, livePerm)
}

// MCP permission preflight and execution are separate IPC requests. Enforce the
// interactive decision at the actual operation so direct calls receive it too.
func (s *scheduledToolService) RequestMCPPermission(ctx context.Context, tool, risk, argsJSON string) error {
	if err := s.checkMCPPermission(ctx, tool, risk, argsJSON); err != nil {
		return err
	}
	var paths []string
	if argsJSON != "" {
		if fp := ClassifyTool(tool, argsJSON).FilePath; !isEmptyFSPath(fp) {
			paths = append(paths, fp)
		}
	}
	if _, err := s.enforceLivePolicy(ctx, tool, nil, argsJSON, paths, risk != ""); err != nil {
		return err
	}
	if risk != "" {
		if err := s.verifyWorktreeBinding(); err != nil {
			return err
		}
		if err := s.checkBeforeToolWrite(ctx, tool, paths); err != nil {
			return err
		}
		if _, err := s.enforceLivePolicy(ctx, tool, nil, argsJSON, paths, true); err != nil {
			return err
		}
	}
	return nil
}

func (s *scheduledToolService) checkBeforeToolWrite(ctx context.Context, name string, paths []string) error {
	if s == nil {
		return nil
	}
	hook := beforeToolWriteHookFromContext(ctx)
	if hook == nil {
		hook = s.beforeToolWrite
	}
	if hook == nil {
		return nil
	}
	resolved := make([]string, 0, len(paths))
	for _, p := range paths {
		raw := rawFSPath(p)
		if raw == "" {
			continue
		}
		if abs, err := s.resolveScopePath(raw); err == nil && abs != "" {
			resolved = append(resolved, abs)
		} else {
			resolved = append(resolved, raw)
		}
	}
	if len(resolved) == 0 {
		fallback := rawFSPath(s.boundWorktreeDir)
		if fallback == "" && s.Engine != nil {
			fallback = rawFSPath(s.Engine.RootDir())
		}
		if fallback != "" {
			resolved = append(resolved, fallback)
		}
	}
	return hook(s.req.SessionID, name, resolved)
}

func (s *scheduledToolService) activeGuard(ctx context.Context) *TurnGuard {
	if s == nil {
		return turnGuardFromContext(ctx)
	}
	if g := turnGuardFromContext(ctx); g != nil {
		return g
	}
	return s.req.guard
}

func (s *scheduledToolService) authorize(ctx context.Context, name string, args any, paths ...string) error {
	_, err := s.authorizeIntent(ctx, name, args, false, false, paths...)
	return err
}

func (s *scheduledToolService) authorizeIntent(ctx context.Context, name string, args any, preserveLeaf, requireAllInWorkspace bool, paths ...string) (*ToolWriteIntent, error) {
	specs := make([]ToolTargetSpec, 0, len(paths))
	for _, p := range paths {
		specs = append(specs, ToolTargetSpec{
			RawPath:           p,
			Role:              TargetRoleDefault,
			PreserveLeaf:      preserveLeaf,
			AllowNonWorkspace: !requireAllInWorkspace && filepath.IsAbs(p),
		})
	}
	return s.authorizeIntentWithSpecs(ctx, name, args, requireAllInWorkspace, specs...)
}

func (s *scheduledToolService) authorizeIntentWithSpecs(ctx context.Context, name string, args any, requireAllInWorkspace bool, specs ...ToolTargetSpec) (*ToolWriteIntent, error) {
	if err := s.checkMCPPermission(ctx, name, "write", ""); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(specs))
	for _, sp := range specs {
		paths = append(paths, sp.RawPath)
	}
	effApproval, err := s.enforceLivePolicy(ctx, name, args, string(raw), paths, true)
	if err != nil {
		return nil, err
	}
	if err := s.verifyWorktreeBinding(); err != nil {
		return nil, err
	}
	intent, err := buildToolWriteIntentForSpecs(ctx, s.Engine, s.req, name, requireAllInWorkspace, specs)
	if err != nil {
		return nil, err
	}
	if err := s.authorizePrepared(ctx, name, args, raw, effApproval, intent, nil, paths...); err != nil {
		return nil, err
	}
	return intent, nil
}

func (s *scheduledToolService) authorizeRenameIntent(ctx context.Context, oldPath, newPath string) (*ToolWriteIntent, error) {
	args := map[string]string{"old_path": oldPath, "new_path": newPath}
	paths := []string{oldPath, newPath}
	if err := s.checkMCPPermission(ctx, "workspace_rename_path", "write", ""); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	effApproval, err := s.enforceLivePolicy(ctx, "workspace_rename_path", args, string(raw), paths, true)
	if err != nil {
		return nil, err
	}
	if err := s.verifyWorktreeBinding(); err != nil {
		return nil, err
	}
	guard := s.activeGuard(ctx)
	srcTarget, err := captureToolTargetWithSpec(s.Engine, guard, ToolTargetSpec{
		RawPath:           oldPath,
		Role:              TargetRoleRenameSource,
		ExpectedExistence: TargetMustExist,
		PreserveLeaf:      true,
	})
	if err != nil {
		return nil, err
	}
	dstTarget, err := captureToolTargetWithSpec(s.Engine, guard, ToolTargetSpec{
		RawPath:           newPath,
		Role:              TargetRoleRenameDest,
		ExpectedExistence: TargetMayExist,
		PreserveLeaf:      true,
	})
	if err != nil {
		return nil, err
	}
	samePath := filepath.Clean(srcTarget.AbsPath) == filepath.Clean(dstTarget.AbsPath) &&
		filepath.Clean(srcTarget.CanonPath) == filepath.Clean(dstTarget.CanonPath)
	if !samePath {
		destPre, dErr := s.Engine.CaptureFileDestPrecondition(dstTarget.AbsPath)
		if dErr != nil {
			return nil, dErr
		}
		if !dstTarget.Root.SamePhysicalRoot(destPre.Root) {
			return nil, fmt.Errorf("%w: destination root identity mismatch for %q", engine.ErrFilePreconditionFailed, newPath)
		}
		dstTarget.ExpectedExistence = TargetMustNotExist
		dstTarget.HasDestPrecond = true
		dstTarget.DestPrecond = destPre
	}
	intent := &ToolWriteIntent{
		Operation: "workspace_rename_path",
		Scope:     captureToolIntentScope(ctx, s.Engine, s.req),
		Targets:   []ToolTargetIntent{srcTarget, dstTarget},
	}
	intent.TargetRoots = dedupeIntentTargetRoots(intent.Targets)
	if err := s.authorizePrepared(ctx, "workspace_rename_path", args, raw, effApproval, intent, nil, paths...); err != nil {
		return nil, err
	}
	return intent, nil
}

func (s *scheduledToolService) authorizeWithStagePlan(ctx context.Context, name string, args any, plan *engine.GitStagePlan, paths ...string) error {
	if err := s.checkMCPPermission(ctx, name, "write", ""); err != nil {
		return err
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	effApproval, err := s.enforceLivePolicy(ctx, name, args, string(raw), paths, true)
	if err != nil {
		return err
	}
	if err := s.verifyWorktreeBinding(); err != nil {
		return err
	}
	guard := s.activeGuard(ctx)
	var intent *ToolWriteIntent
	if plan != nil {
		if guard != nil {
			if err := guard.CheckRoute(true); err != nil {
				return err
			}
			stageRoots, rErr := captureStagePlanRootIdentities(s.Engine, plan)
			if rErr != nil {
				return rErr
			}
			for _, r := range stageRoots {
				if err := guard.AuthorizeTargetRoot(s.Engine, r, true); err != nil {
					return err
				}
			}
		}
		if err := plan.Verify(ctx); err != nil {
			return err
		}
	} else {
		intent, err = buildToolWriteIntentForPaths(ctx, s.Engine, s.req, name, false, false, paths)
		if err != nil {
			return err
		}
	}
	return s.authorizePrepared(ctx, name, args, raw, effApproval, intent, plan, paths...)
}

func (s *scheduledToolService) authorizePrepared(ctx context.Context, name string, args any, raw []byte, effApproval ApprovalPolicy, intent *ToolWriteIntent, plan *engine.GitStagePlan, paths ...string) error {
	writeCheckPaths := paths
	if intent != nil && len(intent.ResolvedWritePaths()) > 0 {
		writeCheckPaths = intent.ResolvedWritePaths()
	}
	// Direct tools already ran beforeToolWrite before entering svc; MCP/ACP
	// calls invoke svc directly without beforeToolWriteHookFromContext(ctx), so
	// enforce pre-approval write checks here as well.
	if beforeToolWriteHookFromContext(ctx) == nil {
		if err := s.checkBeforeToolWrite(ctx, name, writeCheckPaths); err != nil {
			return err
		}
		effAfter, err := s.enforceLivePolicy(ctx, name, args, string(raw), paths, true)
		if err != nil {
			return err
		}
		effApproval = StricterApprovalPolicy(effApproval, effAfter)
	}
	if s.hostWorktreeGuard {
		return s.authorizeHostInteractive(ctx, name, args, raw, effApproval, intent, plan, paths...)
	}
	permission := effectiveSchedulePermission(s.req.schedulePermission, s.req.Mode, effApproval)
	if permission != ScheduleRequireApproval && permission != ScheduleAutomatic {
		return scheduleErrorf("scheduled task permission %q does not permit %s", "定时任务权限 %q 不允许执行 %s", permission, name)
	}
	inScope := s.targetsInScope(paths)
	hostAuto := s.host != nil && (strings.EqualFold(s.host.MCPMode(), "Auto") || s.host.MCPSessionAllowed())
	liveAllowsAuto := effApproval == ApprovalAuto || effApproval == ApprovalBypass || (effApproval == "" && permission == ScheduleAutomatic)
	interactiveAuto := s.interactiveAuto && liveAllowsAuto
	if (hostAuto || interactiveAuto) && liveAllowsAuto && inScope && permission == ScheduleAutomatic {
		if plan != nil {
			if err := plan.Verify(ctx); err != nil {
				return err
			}
		}
		if intent != nil {
			if err := intent.Verify(ctx, s.Engine); err != nil {
				return err
			}
		}
		return s.verifyWorktreeBinding()
	}
	if s.broker == nil || s.req.SessionID == "" {
		return scheduleErrorf("no approval session available for scheduled tool %s", "没有可以审批定时任务工具 %s 的对话", name)
	}
	meta := ClassifyTool(name, string(raw))
	reason := fmt.Sprintf("定时任务正在 %s 中执行", s.RootDir())
	reasonEN := fmt.Sprintf("This task is running in %s.", s.RootDir())
	if s.interactiveAuto {
		reason = fmt.Sprintf("AI 正在隔离目录 %s 中执行", s.RootDir())
		reasonEN = fmt.Sprintf("This session is running in %s.", s.RootDir())
	}
	if !inScope {
		reason = "目标超出或无法确定在任务工作区内，需要确认"
		reasonEN = "Approval is required because the target could not be verified within the task workspace."
		if s.req.ScopeRoot != "" {
			reason = fmt.Sprintf("目标超出或无法确定在任务目录 %s 内，需要确认", s.req.ScopeRoot)
			reasonEN = fmt.Sprintf("Approval is required because the target could not be verified within %s.", s.req.ScopeRoot)
		}
		// An in-scope session grant must never silently authorize a different
		// root. Keep grants for such requests bound to the operation and target.
		meta.Category += ":scope:" + name + ":" + strings.Join(paths, "\n")
		if slices.Contains(paths, "") {
			meta.Category += fmt.Sprintf(":%x", sha256.Sum256(raw))
		}
	}
	// HTTP clients can outlive the scheduled conversation. Releasing the
	// checkout must also cancel requests waiting for their approval card.
	ctx, cancel := context.WithCancel(ctx)
	unwatch := context.AfterFunc(s.life, cancel)
	defer func() { unwatch(); cancel() }()
	select {
	case s.prompts <- struct{}{}:
		defer func() { <-s.prompts }()
	case <-ctx.Done():
		return ctx.Err()
	}
	pending := PendingApproval{
		SessionID: s.req.SessionID, ToolName: name, Category: meta.Category, Verb: meta.Verb, Target: meta.Target,
		Reason: reason, ReasonEN: reasonEN, InputJSON: string(raw), Preview: formatApprovalPreview(meta, string(raw)),
	}
	guard := s.activeGuard(ctx)
	if plan != nil {
		if summary := plan.ApprovalSummary(); summary != "" {
			pending.Target = summary
		}
		if preview := plan.ApprovalPreview(); preview != "" {
			pending.Preview = preview
		}
		stageRoots, capErr := captureStagePlanRootIdentities(s.Engine, plan)
		if capErr != nil {
			return capErr
		}
		if guard != nil {
			for _, r := range stageRoots {
				if err := guard.AuthorizeTargetRoot(s.Engine, r, true); err != nil {
					return err
				}
			}
		}
		pending.PlanID = plan.PlanID()
		pending.PlanFingerprint = plan.Fingerprint()
		pending.TargetRoots = stageRoots
		pending.ValidatePlan = func(vctx context.Context) bool {
			if guard != nil {
				if err := guard.CheckRoute(true); err != nil {
					return false
				}
				for _, r := range stageRoots {
					if err := guard.AuthorizeTargetRoot(s.Engine, r, true); err != nil {
						return false
					}
				}
			}
			return s.life.Err() == nil && s.verifyWorktreeBinding() == nil && plan.Verify(vctx) == nil
		}
	} else if intent != nil {
		pending.TargetRoots = slices.Clone(intent.TargetRoots)
		pending.VerifyTargets = func(vctx context.Context) bool {
			if guard != nil {
				if err := guard.CheckRoute(true); err != nil {
					return false
				}
			}
			return s.life.Err() == nil && s.verifyWorktreeBinding() == nil && intent.Verify(vctx, s.Engine) == nil
		}
	}
	if _, err := s.broker.RequestDecision(ctx, pending); err != nil {
		return err
	}
	if err := s.life.Err(); err != nil {
		return err
	}
	effAfterAppr, err := s.enforceLivePolicy(ctx, name, args, string(raw), paths, true)
	if err != nil {
		return err
	}
	if effectiveSchedulePermission(s.req.schedulePermission, s.req.Mode, effAfterAppr) == ScheduleReadOnly {
		return scheduleErrorf("scheduled task is read-only, denied %s", "定时任务使用只读权限，已拒绝 %s", name)
	}
	if err := s.checkBeforeToolWrite(ctx, name, writeCheckPaths); err != nil {
		return err
	}
	if effPostWrite, err := s.enforceLivePolicy(ctx, name, args, string(raw), paths, true); err != nil {
		return err
	} else if effectiveSchedulePermission(s.req.schedulePermission, s.req.Mode, effPostWrite) == ScheduleReadOnly {
		return scheduleErrorf("scheduled task is read-only, denied %s", "定时任务使用只读权限，已拒绝 %s", name)
	}
	if plan != nil {
		if err := plan.Verify(ctx); err != nil {
			return err
		}
	}
	if intent != nil {
		if err := intent.Verify(ctx, s.Engine); err != nil {
			return err
		}
	}
	return s.verifyWorktreeBinding()
}

func (s *scheduledToolService) authorizeHostInteractive(ctx context.Context, name string, args any, raw []byte, effApproval ApprovalPolicy, intent *ToolWriteIntent, plan *engine.GitStagePlan, paths ...string) error {
	meta := ClassifyTool(name, string(raw))
	inScope := s.targetsInScope(paths)
	effReq := s.req
	effReq.Approval = effApproval
	needAppr, reason := false, ""
	checkPaths := paths
	if len(checkPaths) == 0 {
		checkPaths = []string{meta.FilePath}
	}
	for _, tp := range checkPaths {
		if n, r := needsBuiltInApproval(effReq, meta, tp); n {
			needAppr, reason = true, r
			break
		}
	}
	if !inScope && effApproval != ApprovalBypass {
		needAppr = true
		if reason == "" {
			reason = "目标超出或无法确定在工作区内，需要确认"
		}
	}
	if !needAppr {
		if plan != nil {
			if err := plan.Verify(ctx); err != nil {
				return err
			}
		}
		if intent != nil {
			if err := intent.Verify(ctx, s.Engine); err != nil {
				return err
			}
		}
		return s.verifyWorktreeBinding()
	}
	if s.broker == nil || s.req.SessionID == "" {
		return scheduleErrorf("no approval session available for tool %s", "没有可以审批工具 %s 的对话", name)
	}
	pending := PendingApproval{
		SessionID: s.req.SessionID,
		ToolName:  meta.CanonicalName,
		Category:  meta.Category,
		Verb:      meta.Verb,
		Target:    meta.Target,
		Reason:    reason,
		InputJSON: string(raw),
		Preview:   formatApprovalPreview(meta, string(raw)),
	}
	if !inScope {
		pending.Category += ":scope:" + name + ":" + strings.Join(paths, "\n")
		if slices.Contains(paths, "") {
			pending.Category += fmt.Sprintf(":%x", sha256.Sum256(raw))
		}
	}
	guard := s.activeGuard(ctx)
	if plan != nil {
		if summary := plan.ApprovalSummary(); summary != "" {
			pending.Target = summary
		}
		if preview := plan.ApprovalPreview(); preview != "" {
			pending.Preview = preview
		}
		stageRoots, capErr := captureStagePlanRootIdentities(s.Engine, plan)
		if capErr != nil {
			return capErr
		}
		if guard != nil {
			for _, r := range stageRoots {
				if err := guard.AuthorizeTargetRoot(s.Engine, r, true); err != nil {
					return err
				}
			}
		}
		pending.PlanID = plan.PlanID()
		pending.PlanFingerprint = plan.Fingerprint()
		pending.TargetRoots = stageRoots
		pending.ValidatePlan = func(vctx context.Context) bool {
			if guard != nil {
				if err := guard.CheckRoute(true); err != nil {
					return false
				}
				for _, r := range stageRoots {
					if err := guard.AuthorizeTargetRoot(s.Engine, r, true); err != nil {
						return false
					}
				}
			}
			return s.life.Err() == nil && s.verifyWorktreeBinding() == nil && plan.Verify(vctx) == nil
		}
		s.req.scopeDirectGitStagePlan(s.Engine, &pending, plan)
	} else {
		if intent != nil {
			pending.TargetRoots = slices.Clone(intent.TargetRoots)
			pending.VerifyTargets = func(vctx context.Context) bool {
				if guard != nil {
					if err := guard.CheckRoute(true); err != nil {
						return false
					}
				}
				return s.life.Err() == nil && s.verifyWorktreeBinding() == nil && intent.Verify(vctx, s.Engine) == nil
			}
		}
		var rawMap map[string]any
		if json.Unmarshal(raw, &rawMap) == nil {
			s.req.scopeDirectCommand(s.Engine, &pending, rawMap)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	unwatch := context.AfterFunc(s.life, cancel)
	defer func() { unwatch(); cancel() }()
	select {
	case s.prompts <- struct{}{}:
		defer func() { <-s.prompts }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if _, err := s.broker.RequestDecision(ctx, pending); err != nil {
		return err
	}
	if err := s.life.Err(); err != nil {
		return err
	}
	if _, err := s.enforceLivePolicy(ctx, name, args, string(raw), paths, true); err != nil {
		return err
	}
	writeCheckPaths := paths
	if intent != nil && len(intent.ResolvedWritePaths()) > 0 {
		writeCheckPaths = intent.ResolvedWritePaths()
	}
	if err := s.checkBeforeToolWrite(ctx, name, writeCheckPaths); err != nil {
		return err
	}
	if _, err := s.enforceLivePolicy(ctx, name, args, string(raw), paths, true); err != nil {
		return err
	}
	if plan != nil {
		if err := plan.Verify(ctx); err != nil {
			return err
		}
	}
	if intent != nil {
		if err := intent.Verify(ctx, s.Engine); err != nil {
			return err
		}
	}
	return s.verifyWorktreeBinding()
}

func (s *scheduledToolService) resolveScopePath(path string) (string, error) {
	raw := rawFSPath(path)
	if raw == "" {
		return "", errors.New("path is empty")
	}
	if filepath.IsAbs(raw) {
		return safeCleanFSPath(raw), nil
	}
	// Preserve raw relative paths containing leading/trailing whitespace or
	// "<symlink>/.." segments instead of letting Engine.ResolvePath trim or
	// lexically collapse them.
	if raw != strings.TrimSpace(raw) || containsDotDot(raw) {
		roots := s.WorkspaceRoots()
		if len(roots) > 1 {
			slash := strings.TrimPrefix(filepath.ToSlash(raw), "./")
			slash = strings.TrimSuffix(slash, "/")
			head, rest, hasRest := strings.Cut(slash, "/")
			for _, r := range roots {
				if head == r.Name {
					if !hasRest || rest == "" {
						return safeCleanFSPath(r.Dir), nil
					}
					baseDir := rawFSPath(r.Dir)
					if baseDir == "" {
						return "", errors.New("workspace root is empty")
					}
					if !strings.HasSuffix(baseDir, string(filepath.Separator)) {
						baseDir += string(filepath.Separator)
					}
					return safeCleanFSPath(baseDir + filepath.FromSlash(rest)), nil
				}
			}
		}
		baseDir := rawFSPath(s.RootDir())
		if baseDir == "" {
			return "", errors.New("workspace root is empty")
		}
		if !strings.HasSuffix(baseDir, string(filepath.Separator)) {
			baseDir += string(filepath.Separator)
		}
		return safeCleanFSPath(baseDir + filepath.FromSlash(raw)), nil
	}
	abs, _, err := s.ResolvePath(raw)
	return abs, err
}

func (s *scheduledToolService) rootForScopeAbsPath(abs string) (engine.WorkspaceRoot, bool) {
	if owner, _, ok := s.RootForAbsPath(abs); ok {
		return owner, true
	}
	canonAbs := canonicalSchedulePath(abs)
	if canonAbs == "" {
		return engine.WorkspaceRoot{}, false
	}
	var best engine.WorkspaceRoot
	bestLen := -1
	for _, r := range s.WorkspaceRoots() {
		canonRoot := canonicalSchedulePath(r.Dir)
		if canonRoot == "" {
			continue
		}
		rel, err := filepath.Rel(canonRoot, canonAbs)
		if err == nil && filepath.IsLocal(rel) && len(canonRoot) > bestLen {
			best = r
			bestLen = len(canonRoot)
		}
	}
	if bestLen >= 0 {
		return best, true
	}
	return engine.WorkspaceRoot{}, false
}

// Check both the virtual path's owning root and its physical target. For
// newly created files canonicalSchedulePath resolves the nearest existing
// parent without stripping significant whitespace or lexically collapsing
// "<symlink>/.." segments.
func (s *scheduledToolService) targetsInScope(paths []string) bool {
	if len(paths) == 0 {
		return s.req.ScopeRoot == ""
	}
	var guardScope ScopeBinding
	hasGuardScope := false
	if s.req.guard != nil {
		if sb := s.req.guard.ScopeBinding(); sb.Captured {
			guardScope = sb
			hasGuardScope = true
		}
	}
	for _, path := range paths {
		abs, err := s.resolveScopePath(path)
		if err != nil {
			return false
		}
		owner, ok := s.rootForScopeAbsPath(abs)
		if !ok || (s.req.ScopeRoot != "" && owner.Name != s.req.ScopeRoot) {
			return false
		}
		if hasGuardScope && s.Engine != nil {
			ownerID, oErr := s.Engine.CaptureRootIdentity(owner.Dir)
			if oErr != nil || guardScope.AuthorizeVisibleTarget(ownerID) != nil || guardScope.AuthorizeDefaultScope(ownerID) != nil {
				return false
			}
		}
		if len(s.req.WorkspaceRoots) != 0 && !slices.ContainsFunc(s.req.WorkspaceRoots, func(root engine.WorkspaceRoot) bool {
			return root.Name == owner.Name && (root.Dir == owner.Dir || sameCanonicalWorkspaceDir(root.Dir, owner.Dir))
		}) {
			return false // roots attached after this turn started need approval
		}
		ownerCanon := canonicalSchedulePath(owner.Dir)
		absCanon := canonicalSchedulePath(abs)
		if ownerCanon == "" || absCanon == "" {
			return false
		}
		rel, err := filepath.Rel(ownerCanon, absCanon)
		if err != nil || !filepath.IsLocal(rel) {
			return false
		}
	}
	return true
}

func (s *scheduledToolService) packageTarget(root, pkg string) string {
	target, local, err := s.ResolveRootAndPackage(root, pkg)
	if err != nil {
		return ""
	}
	if filepath.IsAbs(local) {
		return local
	}
	if local == "" || local == "." || strings.HasPrefix(local, "./") || strings.HasPrefix(local, "../") {
		baseDir := rawFSPath(target.Dir)
		if baseDir == "" {
			return ""
		}
		if local == "" || local == "." {
			return baseDir
		}
		if !strings.HasSuffix(baseDir, string(filepath.Separator)) {
			baseDir += string(filepath.Separator)
		}
		return safeCleanFSPath(baseDir + filepath.FromSlash(local))
	}
	return "" // a Go import path can refer to a package outside this workspace
}

func (s *scheduledToolService) EditFile(ctx context.Context, req engine.EditRequest) (*engine.EditResult, error) {
	if s.isolated {
		req.Save = true
	}
	intent, err := s.authorizeIntentWithSpecs(ctx, "editor_edit", req, true, ToolTargetSpec{
		RawPath: req.Path,
		Role:    TargetRoleEdit,
	})
	if err != nil {
		return nil, err
	}
	targetPath := intent.TargetPath(0, req.Path)
	if err := s.CheckWorkspaceFileWrite(targetPath); err != nil {
		return nil, err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return nil, err
	}
	req.Path = targetPath
	return s.Engine.EditFile(s.editContext(ctx), req)
}

func (s *scheduledToolService) SaveFile(ctx context.Context, path string) error {
	intent, err := s.authorizeIntentWithSpecs(ctx, "editor_save", map[string]string{"path": path}, true, ToolTargetSpec{
		RawPath: path,
		Role:    TargetRoleSave,
	})
	if err != nil {
		return err
	}
	targetPath := intent.TargetPath(0, path)
	if err := s.CheckWorkspaceFileWrite(targetPath); err != nil {
		return err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return err
	}
	if intent != nil && len(intent.Targets) > 0 && intent.Targets[0].HasOpenDocOrigin {
		return s.Engine.SaveFileWithOrigin(s.editContext(ctx), targetPath, intent.Targets[0].OpenDocOrigin)
	}
	return s.Engine.SaveFile(s.editContext(ctx), targetPath)
}

func (s *scheduledToolService) FormatFile(ctx context.Context, path string) (*engine.EditResult, error) {
	intent, err := s.authorizeIntentWithSpecs(ctx, "lsp_format", map[string]string{"path": path}, true, ToolTargetSpec{
		RawPath: path,
		Role:    TargetRoleEdit,
	})
	if err != nil {
		return nil, err
	}
	targetPath := intent.TargetPath(0, path)
	if err := s.CheckWorkspaceFileWrite(targetPath); err != nil {
		return nil, err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return nil, err
	}
	result, err := s.Engine.FormatFile(s.editContext(ctx), targetPath)
	if err != nil || !s.isolated || !result.Modified {
		return result, err
	}
	if _, err := s.enforceLivePolicy(ctx, "editor_save", nil, "", []string{targetPath}, true); err != nil {
		return result, err
	}
	if err := s.verifyWorktreeBinding(); err != nil {
		return result, err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return result, err
	}
	if err := s.Engine.SaveFile(s.editContext(ctx), targetPath); err != nil {
		return result, err
	}
	result.Modified, result.Saved = false, true
	return result, nil
}

// LSP commands may send workspace/applyEdit callbacks in addition to inline
// WorkspaceEdits, so include every still-dirty open document in the flush.
func (s *scheduledToolService) saveRefactor(ctx context.Context, files []string, editErr error) ([]string, error) {
	if !s.isolated {
		return files, editErr
	}
	state, err := s.Engine.ActiveContext(ctx)
	if err != nil {
		return files, errors.Join(editErr, err)
	}
	for _, path := range state.OpenFiles {
		doc, err := s.Engine.GetOrOpenDocument(path)
		if err == nil && doc.Buffer.Modified() {
			if _, err = s.enforceLivePolicy(ctx, "editor_save", nil, "", []string{path}, true); err == nil {
				if err = s.verifyWorktreeBinding(); err == nil {
					if rootID, rErr := s.Engine.CaptureRootIdentityForPath(path); rErr != nil {
						err = rErr
					} else if err = s.Engine.VerifyOpenDocumentRoot(path, rootID); err == nil {
						if err = s.CheckWorkspaceFileWrite(path); err == nil {
							err = s.Engine.SaveFileWithOrigin(s.editContext(ctx), path, doc.Origin())
						}
					}
				}
			}
		}
		editErr = errors.Join(editErr, err)
	}
	return files, editErr
}

func (s *scheduledToolService) RenameSymbol(ctx context.Context, path string, line, col int, newName string) ([]string, error) {
	specs := []ToolTargetSpec{{RawPath: path, Role: TargetRoleEdit}}
	if s.req.ScopeRoot != "" && len(s.WorkspaceRoots()) > 1 {
		specs = append(specs, ToolTargetSpec{RawPath: "", Role: TargetRoleEdit}) // the language server discovers cross-file edits after the request
	}
	intent, err := s.authorizeIntentWithSpecs(ctx, "lsp_rename", map[string]any{"path": path, "line": line, "col": col, "new_name": newName}, false, specs...)
	if err != nil {
		return nil, err
	}
	targetPath := intent.TargetPath(0, path)
	if err := s.CheckWorkspaceFileWrite(targetPath); err != nil {
		return nil, err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return nil, err
	}
	files, err := s.Engine.RenameSymbol(s.editContext(ctx), targetPath, line, col, newName)
	return s.saveRefactor(ctx, files, err)
}

func (s *scheduledToolService) ApplyCodeAction(ctx context.Context, action engine.CodeActionInfo) ([]string, error) {
	var paths []string
	if action.Edit != nil {
		for uri := range action.Edit.FileEdits() {
			paths = append(paths, lsp.URIToPath(uri))
		}
	}
	slices.Sort(paths)
	if action.Command != nil || len(paths) == 0 {
		paths = append(paths, "")
	}
	specs := make([]ToolTargetSpec, 0, len(paths))
	for _, p := range paths {
		specs = append(specs, ToolTargetSpec{RawPath: p, Role: TargetRoleEdit})
	}
	intent, err := s.authorizeIntentWithSpecs(ctx, "lsp_apply_code_action", action, false, specs...)
	if err != nil {
		return nil, err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return nil, err
	}
	files, err := s.Engine.ApplyCodeAction(s.editContext(ctx), action)
	return s.saveRefactor(ctx, files, err)
}

func (s *scheduledToolService) CreateWorkspaceFile(ctx context.Context, path, content string) (string, error) {
	intent, err := s.authorizeIntentWithSpecs(ctx, "workspace_create_file", map[string]string{"path": path, "content": content}, true, ToolTargetSpec{
		RawPath:           path,
		Role:              TargetRoleCreate,
		ExpectedExistence: TargetMustNotExist,
		PreserveLeaf:      true,
	})
	if err != nil {
		return "", err
	}
	targetPath := intent.TargetPath(0, path)
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return "", err
	}
	return s.Engine.CreateWorkspaceFileVerified(s.editContext(ctx), targetPath, content, intent.Targets[0].DestPrecond)
}

// CreateWorkspaceFileVerified explicitly overrides embedded
// *engine.Engine.CreateWorkspaceFileVerified so callers can never bypass
// scheduledToolService authorization, worktree binding, or preconditions.
func (s *scheduledToolService) CreateWorkspaceFileVerified(ctx context.Context, path, content string, dest engine.FileDestPrecondition) (string, error) {
	intent, err := s.authorizeIntentWithSpecs(ctx, "workspace_create_file", map[string]string{"path": path, "content": content}, true, ToolTargetSpec{
		RawPath:           path,
		Role:              TargetRoleCreate,
		ExpectedExistence: TargetMustNotExist,
		PreserveLeaf:      true,
	})
	if err != nil {
		return "", err
	}
	if !dest.Root.SamePhysicalRoot(intent.Targets[0].DestPrecond.Root) {
		return "", fmt.Errorf("%w: destination root identity drifted for %q", engine.ErrFilePreconditionFailed, path)
	}
	targetPath := intent.TargetPath(0, path)
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return "", err
	}
	return s.Engine.CreateWorkspaceFileVerified(s.editContext(ctx), targetPath, content, dest)
}

func (s *scheduledToolService) RenameWorkspacePath(ctx context.Context, oldPath, newPath string) (string, error) {
	intent, err := s.authorizeRenameIntent(ctx, oldPath, newPath)
	if err != nil {
		return "", err
	}
	oldTarget := intent.TargetPath(0, oldPath)
	newTarget := intent.TargetPath(1, newPath)
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return "", err
	}
	return s.Engine.RenameWorkspacePathVerified(s.editContext(ctx), oldTarget, newTarget, intent.Targets[0].SourcePrecond, intent.Targets[1].DestPrecond)
}

// RenameWorkspacePathVerified explicitly overrides embedded
// *engine.Engine.RenameWorkspacePathVerified so callers can never bypass
// scheduledToolService authorization, worktree binding, or preconditions.
func (s *scheduledToolService) RenameWorkspacePathVerified(ctx context.Context, oldPath, newPath string, src engine.FileSourcePrecondition, dest engine.FileDestPrecondition) (string, error) {
	intent, err := s.authorizeRenameIntent(ctx, oldPath, newPath)
	if err != nil {
		return "", err
	}
	if !src.Root.SamePhysicalRoot(intent.Targets[0].SourcePrecond.Root) ||
		src.ExpectedInfo == nil || intent.Targets[0].SourcePrecond.ExpectedInfo == nil ||
		!os.SameFile(src.ExpectedInfo, intent.Targets[0].SourcePrecond.ExpectedInfo) {
		return "", fmt.Errorf("%w: source identity drifted for %q", engine.ErrFilePreconditionFailed, oldPath)
	}
	if !dest.Root.SamePhysicalRoot(intent.Targets[1].DestPrecond.Root) {
		return "", fmt.Errorf("%w: destination root identity drifted for %q", engine.ErrFilePreconditionFailed, newPath)
	}
	oldTarget := intent.TargetPath(0, oldPath)
	newTarget := intent.TargetPath(1, newPath)
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return "", err
	}
	return s.Engine.RenameWorkspacePathVerified(s.editContext(ctx), oldTarget, newTarget, src, dest)
}

func (s *scheduledToolService) DeleteWorkspacePath(ctx context.Context, path string) error {
	intent, err := s.authorizeIntentWithSpecs(ctx, "workspace_delete_path", map[string]string{"path": path}, true, ToolTargetSpec{
		RawPath:           path,
		Role:              TargetRoleDelete,
		ExpectedExistence: TargetMustExist,
		PreserveLeaf:      true,
	})
	if err != nil {
		return err
	}
	targetPath := intent.TargetPath(0, path)
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return err
	}
	return s.Engine.DeleteWorkspacePathVerified(s.editContext(ctx), targetPath, intent.Targets[0].SourcePrecond)
}

// DeleteWorkspacePathVerified explicitly overrides embedded
// *engine.Engine.DeleteWorkspacePathVerified so callers can never bypass
// scheduledToolService authorization, worktree binding, or preconditions.
func (s *scheduledToolService) DeleteWorkspacePathVerified(ctx context.Context, path string, src engine.FileSourcePrecondition) error {
	intent, err := s.authorizeIntentWithSpecs(ctx, "workspace_delete_path", map[string]string{"path": path}, true, ToolTargetSpec{
		RawPath:           path,
		Role:              TargetRoleDelete,
		ExpectedExistence: TargetMustExist,
		PreserveLeaf:      true,
	})
	if err != nil {
		return err
	}
	if !src.Root.SamePhysicalRoot(intent.Targets[0].SourcePrecond.Root) ||
		src.ExpectedInfo == nil || intent.Targets[0].SourcePrecond.ExpectedInfo == nil ||
		!os.SameFile(src.ExpectedInfo, intent.Targets[0].SourcePrecond.ExpectedInfo) {
		return fmt.Errorf("%w: source identity drifted for %q", engine.ErrFilePreconditionFailed, path)
	}
	targetPath := intent.TargetPath(0, path)
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return err
	}
	return s.Engine.DeleteWorkspacePathVerified(s.editContext(ctx), targetPath, src)
}

func (s *scheduledToolService) ToggleBreakpoint(ctx context.Context, path string, line int, condition, source string) (bool, error) {
	intent, err := s.authorizeIntent(ctx, "debug_toggle_breakpoint", map[string]any{"path": path, "line": line, "condition": condition}, false, true, path)
	if err != nil {
		return false, err
	}
	targetPath := intent.TargetPath(0, path)
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return false, err
	}
	return s.Engine.ToggleBreakpoint(ctx, targetPath, line, condition, source)
}

func (s *scheduledToolService) UpdateBreakpointSpec(path string, line int, enabled *bool, condition, hitCondition, logMessage string) error {
	intent, err := s.authorizeIntent(s.life, "update_breakpoint_spec", map[string]any{"path": path, "line": line, "enabled": enabled, "condition": condition, "hit_condition": hitCondition, "log_message": logMessage}, false, true, path)
	if err != nil {
		return err
	}
	targetPath := intent.TargetPath(0, path)
	if err := intent.Verify(s.life, s.Engine); err != nil {
		return err
	}
	return s.Engine.UpdateBreakpointSpec(targetPath, line, enabled, condition, hitCondition, logMessage)
}

func (s *scheduledToolService) DebugLaunch(ctx context.Context, cfg dap.LaunchConfig) (*dap.Snapshot, error) {
	paths := []string{s.packageTarget(cfg.WorkDir, cfg.Program)}
	if wd := rawFSPath(cfg.WorkDir); wd != "" {
		if root, err := s.ResolveWorkspaceRoot(wd); err == nil && strings.EqualFold(root.Name, wd) {
			wd = root.Dir
		}
		paths = append(paths, wd)
	}
	if cfg.Mode == "attach" || cfg.ProcessID > 0 {
		paths = append(paths, "")
	}
	if err := s.authorize(ctx, "debug_launch", cfg, paths...); err != nil {
		return nil, err
	}
	return s.Engine.DebugLaunch(ctx, cfg)
}

func (s *scheduledToolService) DebugControl(ctx context.Context, action string) (*dap.Snapshot, error) {
	if err := s.authorize(ctx, "debug_control", map[string]string{"action": action}); err != nil {
		return nil, err
	}
	return s.Engine.DebugControl(ctx, action)
}

func (s *scheduledToolService) DebugEval(ctx context.Context, expr string, frameID int) (*engine.EvalResult, error) {
	if err := s.authorize(ctx, "debug_eval", map[string]any{"expression": expr, "frame_id": frameID}); err != nil {
		return nil, err
	}
	return s.Engine.DebugEval(ctx, expr, frameID)
}

func (s *scheduledToolService) DebugSelectFrame(ctx context.Context, frameID int) (*dap.Snapshot, error) {
	if s.req.schedulePermission != "" {
		if err := s.authorize(ctx, "debug_select_frame", map[string]int{"frame_id": frameID}); err != nil {
			return nil, err
		}
	} else if err := s.verifyWorktreeBinding(); err != nil {
		return nil, err
	}
	return s.Engine.DebugSelectFrame(ctx, frameID)
}

func (s *scheduledToolService) DebugSetVariable(ctx context.Context, parentRef int, name, value string) (dap.Variable, error) {
	if err := s.authorize(ctx, "debug_set_variable", map[string]any{"parent_ref": parentRef, "name": name, "value": value}); err != nil {
		return dap.Variable{}, err
	}
	return s.Engine.DebugSetVariable(ctx, parentRef, name, value)
}

func (s *scheduledToolService) DebugSetWatches(ctx context.Context, exprs []string) (*dap.Snapshot, error) {
	if err := s.authorize(ctx, "debug_set_watches", map[string]any{"exprs": exprs}); err != nil {
		return nil, err
	}
	return s.Engine.DebugSetWatches(ctx, exprs)
}

func (s *scheduledToolService) DebugSetBreakpointsMuted(ctx context.Context, muted bool) (*dap.Snapshot, error) {
	if err := s.authorize(ctx, "debug_set_breakpoints_muted", map[string]any{"muted": muted}); err != nil {
		return nil, err
	}
	return s.Engine.DebugSetBreakpointsMuted(ctx, muted)
}

func (s *scheduledToolService) DebugSetExceptionFilters(ctx context.Context, filters []string) (*dap.Snapshot, error) {
	if err := s.authorize(ctx, "debug_set_exception_filters", map[string]any{"filters": filters}); err != nil {
		return nil, err
	}
	return s.Engine.DebugSetExceptionFilters(ctx, filters)
}

func (s *scheduledToolService) RunTests(ctx context.Context, req gotools.TestRequest) (*gotools.TestReport, error) {
	if err := s.authorize(ctx, "go_test_run", req, s.packageTarget(req.Root, req.Package)); err != nil {
		return nil, err
	}
	return s.Engine.RunTests(ctx, req)
}

func (s *scheduledToolService) RunProfile(ctx context.Context, req gotools.ProfileRequest) (*gotools.ProfileReport, error) {
	path := s.packageTarget(req.Root, req.Package)
	if req.URL != "" {
		path = ""
	}
	if err := s.authorize(ctx, "go_profile", req, path); err != nil {
		return nil, err
	}
	return s.Engine.RunProfile(ctx, req)
}

func (s *scheduledToolService) RunGoCheck(ctx context.Context, kind, pkg, root string) (*engine.GoCheckResult, error) {
	if err := s.authorize(ctx, "go_"+kind, map[string]string{"package": pkg, "root": root}, s.packageTarget(root, pkg)); err != nil {
		return nil, err
	}
	return s.Engine.RunGoCheck(ctx, kind, pkg, root)
}

func (s *scheduledToolService) DepsList(ctx context.Context, root string, includeUpdates bool) ([]*deps.DependencyGraph, error) {
	if err := s.life.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.verifyWorktreeBinding(); err != nil {
		return nil, err
	}
	guard := s.activeGuard(ctx)
	if guard != nil && guard.ScopeBinding().Captured {
		if strings.TrimSpace(root) != "" {
			rID, err := authorizeGuardRootSelector(s.Engine, guard, root, false)
			if err != nil {
				return nil, err
			}
			root = rID.RawDir
		} else if err := guard.CheckRead(); err != nil {
			return nil, err
		}
	}
	graphs, err := s.Engine.DepsList(ctx, root, includeUpdates)
	if err != nil {
		return nil, err
	}
	if guard != nil && guard.ScopeBinding().Captured {
		_, validCanon, unauthCanon, vErr := collectAuthorizedRootView(s.Engine, guard)
		if vErr != nil {
			return nil, vErr
		}
		filtered := make([]*deps.DependencyGraph, 0, len(graphs))
		for _, g := range graphs {
			if g == nil || pathOwnedByAuthorizedRoot(s.Engine, g.Module.RootDir, validCanon, unauthCanon) {
				filtered = append(filtered, g)
			}
		}
		graphs = filtered
		if err := guard.CheckRead(); err != nil {
			return nil, err
		}
	}
	return graphs, nil
}

func (s *scheduledToolService) DepsVulnCheck(ctx context.Context, root, providerID string) ([]deps.VulnAlert, error) {
	if err := s.life.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.verifyWorktreeBinding(); err != nil {
		return nil, err
	}
	guard := s.activeGuard(ctx)
	if guard != nil && guard.ScopeBinding().Captured {
		if strings.TrimSpace(root) != "" {
			rID, err := authorizeGuardRootSelector(s.Engine, guard, root, false)
			if err != nil {
				return nil, err
			}
			root = rID.RawDir
		} else if err := guard.CheckRead(); err != nil {
			return nil, err
		}
	}
	alerts, err := s.Engine.DepsVulnCheck(ctx, root, providerID)
	if err != nil {
		return nil, err
	}
	if guard != nil {
		if err := guard.CheckRead(); err != nil {
			return nil, err
		}
	}
	return alerts, nil
}

func (s *scheduledToolService) DepsSync(ctx context.Context, root, providerID, actionID string) (string, error) {
	var paths []string
	if target, err := s.ResolveWorkspaceRoot(root); err == nil {
		paths = append(paths, target.Dir)
	} else {
		paths = append(paths, "")
	}
	if err := s.authorize(ctx, "deps_sync", map[string]string{"root": root, "provider_id": providerID, "action_id": actionID}, paths...); err != nil {
		return "", err
	}
	return s.Engine.DepsSync(ctx, root, providerID, actionID)
}

// PrepareGitStage explicitly overrides embedded *engine.Engine.PrepareGitStage
// so scheduled/worktree lifecycle, permission, admission visibility, and
// worktree binding checks always run before planning.
func (s *scheduledToolService) PrepareGitStage(ctx context.Context, root string, paths []string) (*engine.GitStagePlan, error) {
	if err := s.checkMCPPermission(ctx, "git_stage", "write", ""); err != nil {
		return nil, err
	}
	if err := s.verifyWorktreeBinding(); err != nil {
		return nil, err
	}
	guard := s.activeGuard(ctx)
	if err := authorizeGitStageInputs(s.Engine, guard, root, paths); err != nil {
		return nil, err
	}
	plan, err := s.Engine.PrepareGitStage(ctx, root, paths)
	if err != nil {
		return nil, err
	}
	if guard != nil {
		stageRoots, capErr := captureStagePlanRootIdentities(s.Engine, plan)
		if capErr != nil {
			return nil, capErr
		}
		for _, r := range stageRoots {
			if err := guard.AuthorizeTargetRoot(s.Engine, r, true); err != nil {
				return nil, err
			}
		}
		for _, wp := range plan.ResolvedWritePaths() {
			if _, err := guard.AuthorizePath(s.Engine, wp, true, true); err != nil {
				return nil, err
			}
		}
	}
	return plan, nil
}

// ExecuteGitStagePlan explicitly overrides embedded *engine.Engine.ExecuteGitStagePlan
// so callers can NEVER bypass scheduledToolService authorization, worktree
// binding verification, live policy checks, non-blocking finalize checks, or
// write lease acquisition.
func (s *scheduledToolService) ExecuteGitStagePlan(ctx context.Context, plan *engine.GitStagePlan) error {
	if err := s.checkMCPPermission(ctx, "git_stage", "write", ""); err != nil {
		return err
	}
	if err := s.verifyWorktreeBinding(); err != nil {
		return err
	}
	if plan == nil {
		return errors.New("git_stage plan must not be nil")
	}
	guard := s.activeGuard(ctx)
	stageRoots, capErr := captureStagePlanRootIdentities(s.Engine, plan)
	if capErr != nil {
		return capErr
	}
	if guard != nil {
		for _, r := range stageRoots {
			if err := guard.AuthorizeTargetRoot(s.Engine, r, true); err != nil {
				return err
			}
		}
	}
	targets := plan.ResolvedWritePaths()
	args := map[string]any{"paths": plan.RawPaths(), "root": plan.RootSelector()}
	if err := s.authorizeWithStagePlan(ctx, "git_stage", args, plan, targets...); err != nil {
		return err
	}
	leases, err := acquireGitStageWriteLeases(s.req, plan)
	if err != nil {
		return err
	}
	defer leases.Release()
	var (
		snapSessEpoch  uint64
		snapScopeEpoch uint64
		hasBrokerSnap  bool
	)
	if s.broker != nil && s.req.SessionID != "" {
		snapSessEpoch = s.broker.SessionEpoch(s.req.SessionID)
		snapScopeEpoch = s.broker.ScopeEpoch(s.req.SessionID)
		hasBrokerSnap = true
	}
	rawArgs, _ := json.Marshal(args)
	execCtx := engine.WithGitStagePreExecVerify(ctx, func(vctx context.Context) error {
		if err := vctx.Err(); err != nil {
			return err
		}
		if err := s.life.Err(); err != nil {
			return err
		}
		if err := s.verifyWorktreeBinding(); err != nil {
			return err
		}
		if err := leases.Verify(); err != nil {
			return err
		}
		if guard != nil {
			if err := guard.CheckRoute(true); err != nil {
				return err
			}
			for _, r := range stageRoots {
				if err := guard.AuthorizeTargetRoot(s.Engine, r, true); err != nil {
					return err
				}
			}
		}
		effAfter, err := s.enforceLivePolicy(vctx, "git_stage", args, string(rawArgs), targets, true)
		if err != nil {
			return err
		}
		if effectiveSchedulePermission(s.req.schedulePermission, s.req.Mode, effAfter) == ScheduleReadOnly {
			return scheduleErrorf("scheduled task is read-only, denied %s", "定时任务使用只读权限，已拒绝 %s", "git_stage")
		}
		if err := s.checkBeforeToolWrite(vctx, "git_stage", targets); err != nil {
			return err
		}
		return nil
	})
	execCtx = engine.WithGitStageFinalizeCheck(execCtx, makeGuardStageFinalizeCheck(
		ctx, guard, s.broker, s.req.SessionID, snapSessEpoch, snapScopeEpoch, hasBrokerSnap,
		func() error {
			if err := s.life.Err(); err != nil {
				return err
			}
			return s.worktreeBindingErr()
		},
	))
	return s.Engine.ExecuteGitStagePlan(execCtx, plan)
}

func (s *scheduledToolService) stageHandleCallerKey(ctx context.Context) string {
	return s.req.SessionID + "|" + engine.ReviewSource(ctx)
}

// PrepareGitStageHandle overrides embedded *engine.Engine.PrepareGitStageHandle
// and stores the plan handle inside scheduledToolService so ExecuteGitStageHandle
// always enforces full scheduledToolService authorization.
func (s *scheduledToolService) PrepareGitStageHandle(ctx context.Context, paths []string, root string) (*engine.GitStagePlanHandle, error) {
	plan, err := s.PrepareGitStage(ctx, root, paths)
	if err != nil {
		return nil, err
	}
	var rnd [12]byte
	_, _ = rand.Read(rnd[:])
	handleID := "sgsp-" + hex.EncodeToString(rnd[:])
	now := time.Now()
	expiresAt := now.Add(15 * time.Minute)
	caller := s.stageHandleCallerKey(ctx)

	s.stageHandlesMu.Lock()
	if s.stageHandles == nil {
		s.stageHandles = make(map[string]*scheduledStageHandle)
	}
	for id, h := range s.stageHandles {
		if h == nil || h.consumed || now.After(h.expiresAt) {
			delete(s.stageHandles, id)
		}
	}
	s.stageHandles[handleID] = &scheduledStageHandle{
		plan:      plan,
		callerKey: caller,
		expiresAt: expiresAt,
	}
	s.stageHandlesMu.Unlock()

	return &engine.GitStagePlanHandle{
		HandleID:    handleID,
		PlanID:      plan.PlanID(),
		Fingerprint: plan.Fingerprint(),
		Summary:     plan.ApprovalSummary(),
		WritePaths:  plan.ResolvedWritePaths(),
		Repos:       plan.Repos(),
		ExpiresAt:   expiresAt,
	}, nil
}

// VerifyGitStageHandle validates a handle issued by this scheduledToolService.
func (s *scheduledToolService) VerifyGitStageHandle(ctx context.Context, handleID string) error {
	if err := s.life.Err(); err != nil {
		return err
	}
	if err := s.verifyWorktreeBinding(); err != nil {
		return err
	}
	caller := s.stageHandleCallerKey(ctx)
	now := time.Now()
	s.stageHandlesMu.Lock()
	entry := s.stageHandles[handleID]
	if entry == nil || entry.consumed || now.After(entry.expiresAt) || entry.callerKey != caller {
		s.stageHandlesMu.Unlock()
		return fmt.Errorf("git_stage plan handle %q is invalid, expired, or unauthorized", handleID)
	}
	plan := entry.plan
	s.stageHandlesMu.Unlock()
	return plan.Verify(ctx)
}

// ExecuteGitStageHandle atomically consumes a handle issued by this
// scheduledToolService and executes it through s.ExecuteGitStagePlan (enforcing
// full authorization, worktree binding, write leases, and live policy checks).
func (s *scheduledToolService) ExecuteGitStageHandle(ctx context.Context, handleID string) error {
	if err := s.life.Err(); err != nil {
		return err
	}
	if err := s.verifyWorktreeBinding(); err != nil {
		return err
	}
	caller := s.stageHandleCallerKey(ctx)
	now := time.Now()
	s.stageHandlesMu.Lock()
	entry := s.stageHandles[handleID]
	if entry == nil || entry.consumed || now.After(entry.expiresAt) || entry.callerKey != caller {
		s.stageHandlesMu.Unlock()
		return fmt.Errorf("git_stage plan handle %q is invalid, expired, consumed, or unauthorized", handleID)
	}
	entry.consumed = true
	plan := entry.plan
	expiresAt := entry.expiresAt
	delete(s.stageHandles, handleID)
	s.stageHandlesMu.Unlock()
	execCtx := engine.WithGitStagePreExecVerify(ctx, func(vctx context.Context) error {
		if err := vctx.Err(); err != nil {
			return err
		}
		if time.Now().After(expiresAt) {
			return fmt.Errorf("git_stage plan handle %q expired during execution", handleID)
		}
		if err := s.life.Err(); err != nil {
			return err
		}
		return s.verifyWorktreeBinding()
	})
	execCtx = engine.WithGitStageFinalizeCheck(execCtx, func() error {
		if time.Now().After(expiresAt) {
			return fmt.Errorf("git_stage plan handle %q expired before launch", handleID)
		}
		if err := s.life.Err(); err != nil {
			return err
		}
		return s.worktreeBindingErr()
	})
	return s.ExecuteGitStagePlan(execCtx, plan)
}

func (s *scheduledToolService) GitStage(ctx context.Context, paths []string, root string) error {
	plan, err := s.PrepareGitStage(ctx, root, paths)
	if err != nil {
		return err
	}
	return s.ExecuteGitStagePlan(ctx, plan)
}

func (s *scheduledToolService) GitCommit(ctx context.Context, msg, root string) error {
	if err := s.checkMCPPermission(ctx, "git_commit", "write", ""); err != nil {
		return err
	}
	target, err := s.ResolveWorkspaceRoot(root)
	if err != nil {
		return err
	}
	intent, err := s.authorizeIntent(ctx, "git_commit", map[string]string{"message": msg, "root": root}, false, false, git.NewRepo(target.Dir).Root())
	if err != nil {
		return err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return err
	}
	return s.Engine.GitCommit(ctx, msg, intent.TargetRootDir(0, target.Dir))
}

func (s *scheduledToolService) GitCreateBranch(ctx context.Context, name, base string, checkout bool, root string) error {
	if err := s.checkMCPPermission(ctx, "git_create_branch", "write", ""); err != nil {
		return err
	}
	target, err := s.ResolveWorkspaceRoot(root)
	if err != nil {
		return err
	}
	intent, err := s.authorizeIntent(ctx, "git_create_branch", map[string]any{"name": name, "base": base, "checkout": checkout, "root": root}, false, false, git.NewRepo(target.Dir).Root())
	if err != nil {
		return err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return err
	}
	return s.Engine.GitCreateBranch(ctx, name, base, checkout, intent.TargetRootDir(0, target.Dir))
}

func (s *scheduledToolService) GitCreateWorktree(ctx context.Context, opts git.CreateWorktreeOptions, root string) (string, error) {
	if err := s.checkMCPPermission(ctx, "git_create_worktree", "write", ""); err != nil {
		return "", err
	}
	target, err := s.ResolveWorkspaceRoot(root)
	if err != nil {
		return "", err
	}
	intent, err := s.authorizeIntent(ctx, "git_create_worktree", map[string]any{"opts": opts, "root": root}, false, false, git.NewRepo(target.Dir).Root(), opts.DirPath)
	if err != nil {
		return "", err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return "", err
	}
	return s.Engine.GitCreateWorktree(ctx, opts, intent.TargetRootDir(0, target.Dir))
}

func (s *scheduledToolService) GitPushBranch(ctx context.Context, branch, root string) error {
	if err := s.checkMCPPermission(ctx, "git_push_branch", "write", ""); err != nil {
		return err
	}
	target, err := s.ResolveWorkspaceRoot(root)
	if err != nil {
		return err
	}
	intent, err := s.authorizeIntent(ctx, "git_push_branch", map[string]string{"branch": branch, "root": root}, false, false, git.NewRepo(target.Dir).Root())
	if err != nil {
		return err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return err
	}
	return s.Engine.GitPushBranch(ctx, branch, intent.TargetRootDir(0, target.Dir))
}

func (s *scheduledToolService) GitStashSave(ctx context.Context, message string, includeUntracked bool, root string) error {
	if err := s.checkMCPPermission(ctx, "git_stash_save", "write", ""); err != nil {
		return err
	}
	target, err := s.ResolveWorkspaceRoot(root)
	if err != nil {
		return err
	}
	intent, err := s.authorizeIntent(ctx, "git_stash_save", map[string]any{"message": message, "include_untracked": includeUntracked, "root": root}, false, false, git.NewRepo(target.Dir).Root())
	if err != nil {
		return err
	}
	if err := intent.Verify(ctx, s.Engine); err != nil {
		return err
	}
	return s.Engine.GitStashSave(ctx, message, includeUntracked, intent.TargetRootDir(0, target.Dir))
}
