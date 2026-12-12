package ipc

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gotools"
)

// AutoAttachService implements engine.Service with Late-Attach support:
// if `gode --mcp` starts before the GUI window is open, it runs seamlessly on the
// fallback headless engine, while probing for a live GUI IPC socket every 1.5s and
// transparently upgrading (and falling back cleanly if the GUI later closes).
type AutoAttachService struct {
	rootDir  string
	fallback engine.Service

	mu        sync.Mutex
	gui       *Client
	lastProbe time.Time
}

var (
	_ engine.Service                 = (*AutoAttachService)(nil)
	_ engine.CodeActionApplier       = (*AutoAttachService)(nil)
	_ engine.HierarchyProvider       = (*AutoAttachService)(nil)
	_ engine.DebugAdvancedController = (*AutoAttachService)(nil)
	_ engine.DebugM2Controller       = (*AutoAttachService)(nil)
	_ engine.DepsController          = (*AutoAttachService)(nil)
)

// NewAutoAttach creates a Late-Attach proxy around fallback for rootDir.
func NewAutoAttach(rootDir string, fallback engine.Service) *AutoAttachService {
	a := &AutoAttachService{rootDir: rootDir, fallback: fallback}
	a.probe(true)
	return a
}

// Close releases any attached GUI client.
func (a *AutoAttachService) Close() error {
	a.mu.Lock()
	g := a.gui
	a.gui = nil
	a.mu.Unlock()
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
	defer a.mu.Unlock()
	if a.gui != nil {
		return a.gui
	}
	if !force && time.Since(a.lastProbe) < 1500*time.Millisecond {
		return a.fallback
	}
	a.lastProbe = time.Now()
	if cli, err := Dial(a.rootDir); err == nil {
		a.gui = cli
		return cli
	}
	return a.fallback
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
	a.mu.Lock()
	if a.gui == svc {
		_ = a.gui.Close()
		a.gui = nil
	}
	a.mu.Unlock()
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

func (a *AutoAttachService) GitStage(ctx context.Context, paths []string, root string) error {
	s := a.target()
	err := s.GitStage(ctx, paths, root)
	a.detachOnConnErr(s, err)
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
