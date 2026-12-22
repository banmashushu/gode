package ipc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gotools"
)

type autoAttachStageHandle struct {
	svc        engine.Service
	connEpoch  uint64
	epochAlive *atomic.Bool
	callerKey  string
	expiresAt  time.Time
}

func autoAttachStageCallerKey(ctx context.Context) string {
	var parts []string
	if rs := engine.ReviewSource(ctx); rs != "" {
		parts = append(parts, "rs:"+rs)
	}
	if ck := engine.GitStageCallerKey(ctx); ck != "" {
		parts = append(parts, "ck:"+ck)
	}
	return strings.Join(parts, "|")
}

// AutoAttachService implements engine.Service with Late-Attach support:
// if `gode --mcp` starts before the GUI window is open, it runs seamlessly on the
// fallback headless engine, while probing for a live GUI IPC socket every 1.5s and
// transparently upgrading (and falling back cleanly if the GUI later closes).
type AutoAttachService struct {
	rootDir  string
	fallback engine.Service

	mu              sync.Mutex
	gui             *Client
	connEpoch       uint64
	connEpochAtomic atomic.Uint64
	epochAlive      *atomic.Bool
	epochCtx        context.Context
	epochCancel     context.CancelFunc
	stageHandles    map[string]autoAttachStageHandle
	lastProbe       time.Time
}

var (
	_ engine.Service                 = (*AutoAttachService)(nil)
	_ engine.CodeActionApplier       = (*AutoAttachService)(nil)
	_ engine.HierarchyProvider       = (*AutoAttachService)(nil)
	_ engine.DebugAdvancedController = (*AutoAttachService)(nil)
	_ engine.DebugM2Controller       = (*AutoAttachService)(nil)
	_ engine.DepsController          = (*AutoAttachService)(nil)
	_ engine.GitStagePlanService     = (*AutoAttachService)(nil)
)

// NewAutoAttach creates a Late-Attach proxy around fallback for rootDir.
func NewAutoAttach(rootDir string, fallback engine.Service) *AutoAttachService {
	a := &AutoAttachService{rootDir: rootDir, fallback: fallback}
	a.probe(true)
	return a
}

func (a *AutoAttachService) ensureEpochStateLocked() (*atomic.Bool, context.Context) {
	if a.connEpochAtomic.Load() != a.connEpoch {
		a.connEpochAtomic.Store(a.connEpoch)
	}
	if a.epochAlive == nil {
		flag := new(atomic.Bool)
		flag.Store(true)
		a.epochAlive = flag
	}
	if a.epochCtx == nil {
		a.epochCtx, a.epochCancel = context.WithCancel(context.Background())
	}
	return a.epochAlive, a.epochCtx
}

func (a *AutoAttachService) bumpConnEpochLocked() context.CancelFunc {
	a.connEpoch++
	a.connEpochAtomic.Store(a.connEpoch)
	if a.epochAlive != nil {
		a.epochAlive.Store(false)
	}
	flag := new(atomic.Bool)
	flag.Store(true)
	a.epochAlive = flag
	prevCancel := a.epochCancel
	a.epochCtx, a.epochCancel = context.WithCancel(context.Background())
	clear(a.stageHandles)
	return prevCancel
}

// Close releases any attached GUI client.
func (a *AutoAttachService) Close() error {
	a.mu.Lock()
	g := a.gui
	a.gui = nil
	prevCancel := a.bumpConnEpochLocked()
	a.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	if g != nil {
		return g.Close()
	}
	return nil
}

// Attached reports whether a live GUI IPC socket is currently attached.
func (a *AutoAttachService) Attached() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gui != nil
}

func (a *AutoAttachService) probe(force bool) engine.Service {
	a.mu.Lock()
	if a.gui != nil {
		g := a.gui
		a.mu.Unlock()
		return g
	}
	if !force && time.Since(a.lastProbe) < 1500*time.Millisecond {
		fb := a.fallback
		a.mu.Unlock()
		return fb
	}
	a.lastProbe = time.Now()
	if cli, err := Dial(a.rootDir); err == nil {
		a.gui = cli
		prevCancel := a.bumpConnEpochLocked()
		a.mu.Unlock()
		if prevCancel != nil {
			prevCancel()
		}
		return cli
	}
	fb := a.fallback
	a.mu.Unlock()
	return fb
}

// isTransportError reports whether err represents a broken IPC transport or
// connection (rather than a domain/permission error returned by the GUI).
func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNABORTED) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "closed pipe") ||
		strings.Contains(msg, "use of closed network connection")
}

func (a *AutoAttachService) detachOnConnErr(svc engine.Service, err error) {
	if err == nil || svc == a.fallback || !isTransportError(err) {
		return
	}
	var (
		oldGUI     *Client
		prevCancel context.CancelFunc
	)
	a.mu.Lock()
	if a.gui == svc {
		oldGUI = a.gui
		a.gui = nil
		prevCancel = a.bumpConnEpochLocked()
	}
	a.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	if oldGUI != nil {
		_ = oldGUI.Close()
	}
}

func (a *AutoAttachService) target() engine.Service { return a.probe(false) }

func (a *AutoAttachService) ListWorkspaceRoots(ctx context.Context) ([]engine.WorkspaceRoot, error) {
	s := a.target()
	v, err := s.ListWorkspaceRoots(ctx)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) ListFiles(ctx context.Context, pattern string) ([]engine.FileEntry, error) {
	s := a.target()
	v, err := s.ListFiles(ctx, pattern)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) ActiveContext(ctx context.Context) (*engine.ActiveContext, error) {
	s := a.target()
	v, err := s.ActiveContext(ctx)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) OpenFile(ctx context.Context, path string, line, col int) (*engine.ReadResult, error) {
	s := a.target()
	v, err := s.OpenFile(ctx, path, line, col)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) ReadFile(ctx context.Context, path string, startLine, endLine int) (*engine.ReadResult, error) {
	s := a.target()
	v, err := s.ReadFile(ctx, path, startLine, endLine)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) EditFile(ctx context.Context, req engine.EditRequest) (*engine.EditResult, error) {
	s := a.target()
	v, err := s.EditFile(ctx, req)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) SaveFile(ctx context.Context, path string) error {
	s := a.target()
	err := s.SaveFile(ctx, path)
	a.detachOnConnErr(s, err)
	return err
}

func (a *AutoAttachService) CreateWorkspaceFile(ctx context.Context, relPath, content string) (string, error) {
	s := a.target()
	v, err := s.CreateWorkspaceFile(ctx, relPath, content)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) RenameWorkspacePath(ctx context.Context, oldRel, newRel string) (string, error) {
	s := a.target()
	v, err := s.RenameWorkspacePath(ctx, oldRel, newRel)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DeleteWorkspacePath(ctx context.Context, relPath string) error {
	s := a.target()
	err := s.DeleteWorkspacePath(ctx, relPath)
	a.detachOnConnErr(s, err)
	return err
}

func (a *AutoAttachService) Diagnostics(ctx context.Context, path string) ([]engine.DiagnosticInfo, error) {
	s := a.target()
	v, err := s.Diagnostics(ctx, path)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) Hover(ctx context.Context, path string, line, col int) (*engine.HoverInfo, error) {
	s := a.target()
	v, err := s.Hover(ctx, path, line, col)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) Definition(ctx context.Context, path string, line, col int) ([]engine.LocationInfo, error) {
	s := a.target()
	v, err := s.Definition(ctx, path, line, col)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) TypeDefinition(ctx context.Context, path string, line, col int) ([]engine.LocationInfo, error) {
	s := a.target()
	v, err := s.TypeDefinition(ctx, path, line, col)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) References(ctx context.Context, path string, line, col int, includeDecl bool) ([]engine.LocationInfo, error) {
	s := a.target()
	v, err := s.References(ctx, path, line, col, includeDecl)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) Implementations(ctx context.Context, path string, line, col int) ([]engine.LocationInfo, error) {
	s := a.target()
	v, err := s.Implementations(ctx, path, line, col)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DocumentSymbols(ctx context.Context, path string) ([]engine.SymbolInfo, error) {
	s := a.target()
	v, err := s.DocumentSymbols(ctx, path)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) WorkspaceSymbols(ctx context.Context, query string) ([]engine.SymbolEntry, error) {
	s := a.target()
	v, err := s.WorkspaceSymbols(ctx, query)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) FormatFile(ctx context.Context, path string) (*engine.EditResult, error) {
	s := a.target()
	v, err := s.FormatFile(ctx, path)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) RenameSymbol(ctx context.Context, path string, line, col int, newName string) ([]string, error) {
	s := a.target()
	v, err := s.RenameSymbol(ctx, path, line, col, newName)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) CodeActions(ctx context.Context, path string, line, col, endLine, endCol int) ([]engine.CodeActionInfo, error) {
	s := a.target()
	v, err := s.CodeActions(ctx, path, line, col, endLine, endCol)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) ApplyCodeAction(ctx context.Context, action engine.CodeActionInfo) ([]string, error) {
	s := a.target()
	if applier, ok := s.(engine.CodeActionApplier); ok {
		v, err := applier.ApplyCodeAction(ctx, action)
		a.detachOnConnErr(s, err)
		return v, err
	}
	v, err := engine.ApplyCodeActionViaService(ctx, s, action)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) ToggleBreakpoint(ctx context.Context, path string, line int, condition, source string) (bool, error) {
	s := a.target()
	v, err := s.ToggleBreakpoint(ctx, path, line, condition, source)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) ListBreakpoints(ctx context.Context) ([]engine.Breakpoint, error) {
	s := a.target()
	v, err := s.ListBreakpoints(ctx)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugLaunch(ctx context.Context, cfg dap.LaunchConfig) (*dap.Snapshot, error) {
	s := a.target()
	v, err := s.DebugLaunch(ctx, cfg)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugState(ctx context.Context) (*dap.Snapshot, error) {
	s := a.target()
	v, err := s.DebugState(ctx)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugControl(ctx context.Context, action string) (*dap.Snapshot, error) {
	s := a.target()
	v, err := s.DebugControl(ctx, action)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugEval(ctx context.Context, expr string, frameID int) (*engine.EvalResult, error) {
	s := a.target()
	v, err := s.DebugEval(ctx, expr, frameID)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugSelectFrame(ctx context.Context, frameID int) (*dap.Snapshot, error) {
	s := a.target()
	v, err := s.DebugSelectFrame(ctx, frameID)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) RunTests(ctx context.Context, req gotools.TestRequest) (*gotools.TestReport, error) {
	s := a.target()
	v, err := s.RunTests(ctx, req)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) RunProfile(ctx context.Context, req gotools.ProfileRequest) (*gotools.ProfileReport, error) {
	s := a.target()
	v, err := s.RunProfile(ctx, req)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) RunGoCheck(ctx context.Context, kind, pkg, root string) (*engine.GoCheckResult, error) {
	s := a.target()
	v, err := s.RunGoCheck(ctx, kind, pkg, root)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) WorkspaceSearch(ctx context.Context, req engine.SearchRequest) ([]engine.SearchMatch, error) {
	s := a.target()
	v, err := s.WorkspaceSearch(ctx, req)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) GitStatus(ctx context.Context, root string) (*git.StatusSnapshot, error) {
	s := a.target()
	v, err := s.GitStatus(ctx, root)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) GitStatusAll(ctx context.Context) ([]engine.GitRootStatus, error) {
	s := a.target()
	v, err := s.GitStatusAll(ctx)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) GitDiff(ctx context.Context, relPath string, staged bool, root string) (*git.FileDiffResult, error) {
	s := a.target()
	v, err := s.GitDiff(ctx, relPath, staged, root)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) GitLog(ctx context.Context, limit int, query, root string) ([]git.Commit, error) {
	s := a.target()
	v, err := s.GitLog(ctx, limit, query, root)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) GitBlame(ctx context.Context, relPath, root string) ([]git.BlameLine, error) {
	s := a.target()
	v, err := s.GitBlame(ctx, relPath, root)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) verifyStageBinding(bound autoAttachStageHandle, handleID string) error {
	a.mu.Lock()
	cur := a.fallback
	if a.gui != nil {
		cur = a.gui
	}
	curEpoch := a.connEpoch
	a.connEpochAtomic.Store(curEpoch)
	a.mu.Unlock()
	if bound.svc == nil || bound.connEpoch != curEpoch || bound.svc != cur || (bound.epochAlive != nil && !bound.epochAlive.Load()) {
		if handleID != "" {
			return fmt.Errorf("git_stage plan handle %q invalidated: AutoAttach IPC connection changed", handleID)
		}
		return errors.New("git_stage invalidated: AutoAttach IPC connection changed")
	}
	if !bound.expiresAt.IsZero() && time.Now().After(bound.expiresAt) {
		if handleID != "" {
			return fmt.Errorf("git_stage plan handle %q expired during execution", handleID)
		}
		return errors.New("git_stage expired during execution")
	}
	return nil
}

func (a *AutoAttachService) finalizeStageBinding(bound autoAttachStageHandle, handleID string) error {
	if bound.svc == nil || a.connEpochAtomic.Load() != bound.connEpoch || (bound.epochAlive != nil && !bound.epochAlive.Load()) {
		if handleID != "" {
			return fmt.Errorf("git_stage plan handle %q invalidated: AutoAttach IPC connection changed", handleID)
		}
		return errors.New("git_stage invalidated: AutoAttach IPC connection changed")
	}
	if !bound.expiresAt.IsZero() && time.Now().After(bound.expiresAt) {
		if handleID != "" {
			return fmt.Errorf("git_stage plan handle %q expired before launch", handleID)
		}
		return errors.New("git_stage expired before launch")
	}
	return nil
}

func bindEpochContext(parent, epochCtx context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if epochCtx == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(epochCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (a *AutoAttachService) GitStage(ctx context.Context, paths []string, root string) error {
	s := a.target()
	a.mu.Lock()
	epochAlive, epochCtx := a.ensureEpochStateLocked()
	bound := autoAttachStageHandle{
		svc:        s,
		connEpoch:  a.connEpoch,
		epochAlive: epochAlive,
		callerKey:  autoAttachStageCallerKey(ctx),
	}
	a.mu.Unlock()
	if err := a.verifyStageBinding(bound, ""); err != nil {
		return err
	}
	execCtx, cancelExec := bindEpochContext(ctx, epochCtx)
	defer cancelExec()
	execCtx = withIPCConnEpoch(execCtx, bound.connEpoch)
	execCtx = engine.WithGitStagePreExecVerify(execCtx, func(vctx context.Context) error {
		if err := vctx.Err(); err != nil {
			return err
		}
		return a.verifyStageBinding(bound, "")
	})
	execCtx = engine.WithGitStageFinalizeCheck(execCtx, func() error {
		return a.finalizeStageBinding(bound, "")
	})
	err := s.GitStage(execCtx, paths, root)
	a.detachOnConnErr(s, err)
	return err
}

func (a *AutoAttachService) PrepareGitStageHandle(ctx context.Context, paths []string, root string) (*engine.GitStagePlanHandle, error) {
	s := a.target()
	a.mu.Lock()
	epochAlive, _ := a.ensureEpochStateLocked()
	epoch := a.connEpoch
	a.mu.Unlock()
	caller := autoAttachStageCallerKey(ctx)

	planner, ok := s.(engine.GitStagePlanService)
	if !ok {
		return nil, errors.New("git_stage plan handles not supported by backend service")
	}
	h, err := planner.PrepareGitStageHandle(withIPCConnEpoch(ctx, epoch), paths, root)
	a.detachOnConnErr(s, err)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	a.mu.Lock()
	if a.connEpoch != epoch || !epochAlive.Load() || (a.gui != nil && s != a.gui) || (a.gui == nil && s != a.fallback) {
		a.mu.Unlock()
		return nil, errors.New("git_stage plan invalidated: AutoAttach IPC connection changed during preparation")
	}
	if a.stageHandles == nil {
		a.stageHandles = make(map[string]autoAttachStageHandle)
	}
	for id, entry := range a.stageHandles {
		if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			delete(a.stageHandles, id)
		}
	}
	a.stageHandles[h.HandleID] = autoAttachStageHandle{
		svc:        s,
		connEpoch:  epoch,
		epochAlive: epochAlive,
		callerKey:  caller,
		expiresAt:  h.ExpiresAt,
	}
	a.mu.Unlock()
	return h, nil
}

func (a *AutoAttachService) lookupStageHandleTarget(ctx context.Context, handleID string, consume bool) (autoAttachStageHandle, context.Context, error) {
	caller := autoAttachStageCallerKey(ctx)
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	bound, ok := a.stageHandles[handleID]
	if !ok || bound.svc == nil {
		return autoAttachStageHandle{}, nil, errors.New("git_stage plan handle is unknown or invalidated by connection change")
	}
	if !bound.expiresAt.IsZero() && now.After(bound.expiresAt) {
		delete(a.stageHandles, handleID)
		return autoAttachStageHandle{}, nil, fmt.Errorf("git_stage plan handle %q expired", handleID)
	}
	cur := a.fallback
	if a.gui != nil {
		cur = a.gui
	}
	if bound.connEpoch != a.connEpoch || bound.svc != cur || (bound.epochAlive != nil && !bound.epochAlive.Load()) {
		delete(a.stageHandles, handleID)
		return autoAttachStageHandle{}, nil, errors.New("git_stage plan handle invalidated: AutoAttach IPC connection changed")
	}
	if bound.callerKey != caller {
		// Reject unauthorized caller WITHOUT consuming the rightful owner's handle.
		return autoAttachStageHandle{}, nil, fmt.Errorf("git_stage plan handle %q unauthorized for caller", handleID)
	}
	if consume {
		delete(a.stageHandles, handleID)
	}
	_, epochCtx := a.ensureEpochStateLocked()
	return bound, epochCtx, nil
}

func (a *AutoAttachService) VerifyGitStageHandle(ctx context.Context, handleID string) error {
	bound, _, err := a.lookupStageHandleTarget(ctx, handleID, false)
	if err != nil {
		return err
	}
	planner, ok := bound.svc.(engine.GitStagePlanService)
	if !ok {
		return errors.New("git_stage plan handles not supported by backend service")
	}
	err = planner.VerifyGitStageHandle(withIPCConnEpoch(ctx, bound.connEpoch), handleID)
	a.detachOnConnErr(bound.svc, err)
	if err != nil {
		return err
	}
	return a.verifyStageBinding(bound, handleID)
}

func (a *AutoAttachService) ExecuteGitStageHandle(ctx context.Context, handleID string) error {
	bound, epochCtx, err := a.lookupStageHandleTarget(ctx, handleID, true)
	if err != nil {
		return err
	}
	planner, ok := bound.svc.(engine.GitStagePlanService)
	if !ok {
		return errors.New("git_stage plan handles not supported by backend service")
	}
	execCtx, cancelExec := bindEpochContext(ctx, epochCtx)
	defer cancelExec()
	execCtx = withIPCConnEpoch(execCtx, bound.connEpoch)
	execCtx = engine.WithGitStagePreExecVerify(execCtx, func(vctx context.Context) error {
		if err := vctx.Err(); err != nil {
			return err
		}
		if autoAttachStageCallerKey(vctx) != bound.callerKey {
			return fmt.Errorf("git_stage plan handle %q caller identity mismatch", handleID)
		}
		return a.verifyStageBinding(bound, handleID)
	})
	execCtx = engine.WithGitStageFinalizeCheck(execCtx, func() error {
		return a.finalizeStageBinding(bound, handleID)
	})
	err = planner.ExecuteGitStageHandle(execCtx, handleID)
	a.detachOnConnErr(bound.svc, err)
	return err
}

func (a *AutoAttachService) GitCommit(ctx context.Context, message, root string) error {
	s := a.target()
	err := s.GitCommit(ctx, message, root)
	a.detachOnConnErr(s, err)
	return err
}

func (a *AutoAttachService) RequestMCPPermission(ctx context.Context, tool, risk, argsJSON string) error {
	s := a.target()
	err := s.RequestMCPPermission(ctx, tool, risk, argsJSON)
	a.detachOnConnErr(s, err)
	return err
}

func (a *AutoAttachService) RecordMCPCall(ctx context.Context, rec engine.MCPCallRecord) error {
	s := a.target()
	err := s.RecordMCPCall(ctx, rec)
	a.detachOnConnErr(s, err)
	return err
}

func (a *AutoAttachService) CallHierarchy(ctx context.Context, path string, line, col int, direction string, maxDepth int) ([]engine.HierarchyNode, error) {
	s := a.target()
	hp, ok := s.(engine.HierarchyProvider)
	if !ok {
		return nil, errors.New("call hierarchy not supported by backend service")
	}
	v, err := hp.CallHierarchy(ctx, path, line, col, direction, maxDepth)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) TypeHierarchy(ctx context.Context, path string, line, col int, direction string, maxDepth int) ([]engine.HierarchyNode, error) {
	s := a.target()
	hp, ok := s.(engine.HierarchyProvider)
	if !ok {
		return nil, errors.New("type hierarchy not supported by backend service")
	}
	v, err := hp.TypeHierarchy(ctx, path, line, col, direction, maxDepth)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugSetVariable(ctx context.Context, parentRef int, name, value string) (dap.Variable, error) {
	s := a.target()
	ctrl, ok := s.(engine.DebugAdvancedController)
	if !ok {
		return dap.Variable{}, errors.New("debug variable mutation not supported by backend service")
	}
	v, err := ctrl.DebugSetVariable(ctx, parentRef, name, value)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugWatches(ctx context.Context) ([]string, error) {
	s := a.target()
	ctrl, ok := s.(engine.DebugAdvancedController)
	if !ok {
		return nil, errors.New("debug watches not supported by backend service")
	}
	v, err := ctrl.DebugWatches(ctx)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugSetWatches(ctx context.Context, exprs []string) (*dap.Snapshot, error) {
	s := a.target()
	ctrl, ok := s.(engine.DebugAdvancedController)
	if !ok {
		return nil, errors.New("debug watches not supported by backend service")
	}
	v, err := ctrl.DebugSetWatches(ctx, exprs)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugSetBreakpointsMuted(ctx context.Context, muted bool) (*dap.Snapshot, error) {
	s := a.target()
	ctrl, ok := s.(engine.DebugAdvancedController)
	if !ok {
		return nil, errors.New("debug breakpoint muting not supported by backend service")
	}
	v, err := ctrl.DebugSetBreakpointsMuted(ctx, muted)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugSetExceptionFilters(ctx context.Context, filters []string) (*dap.Snapshot, error) {
	s := a.target()
	ctrl, ok := s.(engine.DebugAdvancedController)
	if !ok {
		return nil, errors.New("debug exception filters not supported by backend service")
	}
	v, err := ctrl.DebugSetExceptionFilters(ctx, filters)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugSelectThread(ctx context.Context, threadID int) (*dap.Snapshot, error) {
	s := a.target()
	ctrl, ok := s.(engine.DebugM2Controller)
	if !ok {
		return nil, errors.New("debug thread selection not supported by backend service")
	}
	v, err := ctrl.DebugSelectThread(ctx, threadID)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DebugDumpGoroutines(ctx context.Context) (string, error) {
	s := a.target()
	ctrl, ok := s.(engine.DebugM2Controller)
	if !ok {
		return "", errors.New("debug goroutine dump not supported by backend service")
	}
	v, err := ctrl.DebugDumpGoroutines(ctx)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DiscoverDebugProcesses(ctx context.Context) ([]dap.ProcessInfo, error) {
	s := a.target()
	ctrl, ok := s.(engine.DebugM2Controller)
	if !ok {
		return nil, errors.New("debug process discovery not supported by backend service")
	}
	v, err := ctrl.DiscoverDebugProcesses(ctx)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DepsList(ctx context.Context, root string, includeUpdates bool) ([]*deps.DependencyGraph, error) {
	s := a.target()
	ctrl, ok := s.(engine.DepsController)
	if !ok {
		return nil, errors.New("dependency inspection not supported by backend service")
	}
	v, err := ctrl.DepsList(ctx, root, includeUpdates)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DepsSync(ctx context.Context, root, providerID, actionID string) (string, error) {
	s := a.target()
	ctrl, ok := s.(engine.DepsController)
	if !ok {
		return "", errors.New("dependency sync not supported by backend service")
	}
	v, err := ctrl.DepsSync(ctx, root, providerID, actionID)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) DepsVulnCheck(ctx context.Context, root, providerID string) ([]deps.VulnAlert, error) {
	s := a.target()
	ctrl, ok := s.(engine.DepsController)
	if !ok {
		return nil, errors.New("dependency vulnerability checking not supported by backend service")
	}
	v, err := ctrl.DepsVulnCheck(ctx, root, providerID)
	a.detachOnConnErr(s, err)
	return v, err
}

func (a *AutoAttachService) UpdateBreakpointSpec(path string, line int, enabled *bool, condition, hitCondition, logMessage string) error {
	s := a.target()
	updater, ok := s.(breakpointSpecUpdater)
	if !ok {
		return errors.New("breakpoint spec updates not supported by backend service")
	}
	err := updater.UpdateBreakpointSpec(path, line, enabled, condition, hitCondition, logMessage)
	a.detachOnConnErr(s, err)
	return err
}
