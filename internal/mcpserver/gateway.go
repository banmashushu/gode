package mcpserver

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gode/internal/buildinfo"
	"gode/internal/config"
	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gotools"
	"gode/internal/lsp"
)

const (
	// HeaderInternalToken authenticates internal Gode AI sidebar callers to the
	// local MCP gateway so they bypass external Passenger Ask/Deny prompts while
	// still routing into the same gateway and activity log.
	HeaderInternalToken = "X-Gode-Internal-Token"
	// HeaderCallerSource identifies the caller origin ("builtin-claude", "builtin-acp", etc.).
	HeaderCallerSource = "X-Gode-Source"
	// HeaderWorkspace optionally pins a request/session to a specific open workspace window.
	HeaderWorkspace = "X-Gode-Workspace"
)

// WindowInfo describes one open Gode workspace window exposed by the global MCP gateway.
type WindowInfo struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	RootDir    string   `json:"root_dir"`
	ExtraRoots []string `json:"extra_roots,omitempty"`
	Focused    bool     `json:"focused"`
	ActiveFile string   `json:"active_file,omitempty"`
}

// WindowRegistry tracks all live Gode GUI workspace windows so a single global
// MCP endpoint (http://127.0.0.1:<port>/mcp and /sse) can route tool calls to
// the right project window automatically.
type WindowRegistry struct {
	mu         sync.RWMutex
	order      []*engine.Engine
	focusedEng *engine.Engine
	alive      map[*engine.Engine]*atomic.Bool
}

// NewWindowRegistry creates an empty multi-window registry.
func NewWindowRegistry() *WindowRegistry {
	return &WindowRegistry{
		alive: make(map[*engine.Engine]*atomic.Bool),
	}
}

func (r *WindowRegistry) ensureAliveLocked(eng *engine.Engine) *atomic.Bool {
	if r.alive == nil {
		r.alive = make(map[*engine.Engine]*atomic.Bool)
	}
	flag, ok := r.alive[eng]
	if !ok || flag == nil || !flag.Load() {
		flag = new(atomic.Bool)
		flag.Store(true)
		r.alive[eng] = flag
	}
	return flag
}

func (r *WindowRegistry) engineAliveFlag(eng *engine.Engine) *atomic.Bool {
	if r == nil || eng == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.alive == nil {
		return nil
	}
	return r.alive[eng]
}

// Register adds eng to the registry (idempotent). The first registered window
// becomes focused until MarkFocused is called.
func (r *WindowRegistry) Register(eng *engine.Engine) {
	if r == nil || eng == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureAliveLocked(eng)
	for _, existing := range r.order {
		if existing == eng {
			if r.focusedEng == nil {
				r.focusedEng = eng
			}
			return
		}
	}
	r.order = append(r.order, eng)
	if r.focusedEng == nil {
		r.focusedEng = eng
	}
}

// Replace swaps oldEng with newEng in-place (used when switching folders inside a window).
func (r *WindowRegistry) Replace(oldEng, newEng *engine.Engine) {
	if r == nil {
		return
	}
	if newEng == nil {
		r.Unregister(oldEng)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if oldEng != nil && oldEng != newEng {
		if flag := r.alive[oldEng]; flag != nil {
			flag.Store(false)
			delete(r.alive, oldEng)
		}
	}
	r.ensureAliveLocked(newEng)
	replaced := false
	for i, existing := range r.order {
		if existing == oldEng {
			r.order[i] = newEng
			replaced = true
			break
		}
	}
	if !replaced {
		r.order = append(r.order, newEng)
	}
	if r.focusedEng == oldEng || r.focusedEng == nil {
		r.focusedEng = newEng
	}
}

// Unregister removes eng from the registry.
func (r *WindowRegistry) Unregister(eng *engine.Engine) {
	if r == nil || eng == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if flag := r.alive[eng]; flag != nil {
		flag.Store(false)
		delete(r.alive, eng)
	}
	for i, existing := range r.order {
		if existing == eng {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
	if r.focusedEng == eng {
		if len(r.order) > 0 {
			r.focusedEng = r.order[len(r.order)-1]
		} else {
			r.focusedEng = nil
		}
	}
}

// MarkFocused marks eng as the active focused Gode workspace window.
func (r *WindowRegistry) MarkFocused(eng *engine.Engine) {
	if r == nil || eng == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureAliveLocked(eng)
	found := false
	for _, existing := range r.order {
		if existing == eng {
			found = true
			break
		}
	}
	if !found {
		r.order = append(r.order, eng)
	}
	r.focusedEng = eng
}

// Focused returns the currently focused engine (or the first open window, or nil).
func (r *WindowRegistry) Focused() *engine.Engine {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.focusedEng != nil {
		return r.focusedEng
	}
	if len(r.order) > 0 {
		return r.order[0]
	}
	return nil
}

// Count returns the number of registered open windows.
func (r *WindowRegistry) Count() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.order)
}

// List returns metadata for all open windows with the focused window first.
func (r *WindowRegistry) List() []WindowInfo {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	engines := make([]*engine.Engine, 0, len(r.order))
	focused := r.focusedEng
	if focused != nil {
		engines = append(engines, focused)
	}
	for _, e := range r.order {
		if e != nil && e != focused {
			engines = append(engines, e)
		}
	}
	r.mu.RUnlock()

	out := make([]WindowInfo, 0, len(engines))
	for _, e := range engines {
		root := canonicalDir(e.RootDir())
		extras := e.ExtraRootDirs()
		var activeFile string
		if act, err := e.ActiveContext(context.Background()); err == nil && act != nil {
			activeFile = act.ActiveFile
		}
		out = append(out, WindowInfo{
			ID:         root,
			Name:       filepath.Base(root),
			RootDir:    root,
			ExtraRoots: extras,
			Focused:    e == focused,
			ActiveFile: activeFile,
		})
	}
	return out
}

// ResolvePath matches an unambiguous absolute file/directory path against open
// windows (by exact root or longest directory-prefix containment). Relative
// paths return nil so they always stay on the session's pinned/focused window.
func (r *WindowRegistry) ResolvePath(path string) *engine.Engine {
	if r == nil {
		return nil
	}
	path = strings.TrimSpace(path)
	if path == "" || !filepath.IsAbs(path) {
		return nil
	}
	return r.resolveByPathLockedCopy(path)
}

// Resolve matches an explicit workspace/project selector (directory path or
// folder basename) against open windows.
func (r *WindowRegistry) Resolve(hint string) *engine.Engine {
	if r == nil {
		return nil
	}
	hint = strings.TrimSpace(hint)
	if hint == "" {
		return nil
	}
	if filepath.IsAbs(hint) || strings.ContainsRune(hint, filepath.Separator) || strings.Contains(hint, "/") {
		if eng := r.resolveByPathLockedCopy(hint); eng != nil {
			return eng
		}
	}

	engines := r.snapshotEnginesFocusedFirst()
	lowerHint := strings.ToLower(hint)
	for _, e := range engines {
		if e == nil {
			continue
		}
		for _, dir := range allEngineDirs(e) {
			if strings.ToLower(filepath.Base(dir)) == lowerHint {
				return e
			}
		}
	}
	return nil
}

func (r *WindowRegistry) snapshotEnginesFocusedFirst() []*engine.Engine {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.order) == 0 {
		return nil
	}
	out := make([]*engine.Engine, 0, len(r.order))
	if r.focusedEng != nil {
		out = append(out, r.focusedEng)
	}
	for _, e := range r.order {
		if e != nil && e != r.focusedEng {
			out = append(out, e)
		}
	}
	return out
}

func (r *WindowRegistry) resolveByPathLockedCopy(path string) *engine.Engine {
	engines := r.snapshotEnginesFocusedFirst()
	if len(engines) == 0 {
		return nil
	}
	cleanHint := canonicalDir(path)
	var bestPrefixEng *engine.Engine
	bestPrefixLen := -1
	for _, e := range engines {
		if e == nil {
			continue
		}
		for _, dir := range allEngineDirs(e) {
			if dir == "" {
				continue
			}
			if cleanHint == dir {
				return e
			}
			if isPathWithinDir(cleanHint, dir) && len(dir) > bestPrefixLen {
				bestPrefixLen = len(dir)
				bestPrefixEng = e
			}
		}
	}
	return bestPrefixEng
}

func engineOwnsRootName(e *engine.Engine, rootName string) bool {
	if e == nil {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(rootName))
	if target == "" {
		return false
	}
	for _, dir := range allEngineDirs(e) {
		if strings.ToLower(filepath.Base(dir)) == target {
			return true
		}
	}
	return false
}

func allEngineDirs(e *engine.Engine) []string {
	primary := canonicalDir(e.RootDir())
	extras := e.ExtraRootDirs()
	dirs := make([]string, 0, 1+len(extras))
	if primary != "" {
		dirs = append(dirs, primary)
	}
	for _, ex := range extras {
		if c := canonicalDir(ex); c != "" {
			dirs = append(dirs, c)
		}
	}
	return dirs
}

func canonicalDir(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if clean == "" || clean == "." {
		return ""
	}
	if abs, err := filepath.Abs(clean); err == nil {
		clean = filepath.Clean(abs)
	}
	if real, err := filepath.EvalSymlinks(clean); err == nil && strings.TrimSpace(real) != "" {
		clean = filepath.Clean(real)
	}
	return clean
}

func isPathWithinDir(target, dir string) bool {
	if target == "" || dir == "" {
		return false
	}
	rel, err := filepath.Rel(dir, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

type routedStagePlan struct {
	eng        *engine.Engine
	engAlive   *atomic.Bool
	pinnedHint string
	routeEpoch uint64
	callerKey  string
	expiresAt  time.Time
}

func routingStageCallerKey(ctx context.Context) string {
	var parts []string
	if rs := engine.ReviewSource(ctx); rs != "" {
		parts = append(parts, "rs:"+rs)
	}
	if ck := engine.GitStageCallerKey(ctx); ck != "" {
		parts = append(parts, "ck:"+ck)
	}
	return strings.Join(parts, "|")
}

// RoutingService implements engine.Service, engine.CodeActionApplier,
// engine.HierarchyProvider, engine.DebugAdvancedController,
// engine.DebugM2Controller, engine.DepsController, and engine.GitStagePlanService
// by dynamically routing each MCP call to the matching open Gode window.
type RoutingService struct {
	reg         *WindowRegistry
	fixedWindow bool

	mu         sync.RWMutex
	pinnedHint string
	routeEpoch atomic.Uint64
	stagePlans map[string]routedStagePlan
}

var (
	_ engine.Service                 = (*RoutingService)(nil)
	_ engine.CodeActionApplier       = (*RoutingService)(nil)
	_ engine.HierarchyProvider       = (*RoutingService)(nil)
	_ engine.DebugAdvancedController = (*RoutingService)(nil)
	_ engine.DebugM2Controller       = (*RoutingService)(nil)
	_ engine.DepsController          = (*RoutingService)(nil)
	_ engine.GitStagePlanService     = (*RoutingService)(nil)
)

// NewRoutingService creates a dynamic multi-window engine.Service router.
// When fixedWindow is true and initialHint is non-empty, the router stays
// strictly bound to that window (used by Gode's built-in AI sidebar).
func NewRoutingService(reg *WindowRegistry, initialHint string, fixedWindow bool) *RoutingService {
	return &RoutingService{
		reg:         reg,
		fixedWindow: fixedWindow,
		pinnedHint:  strings.TrimSpace(initialHint),
		stagePlans:  make(map[string]routedStagePlan),
	}
}

// Select pins this session's default workspace (or clears the pin when hint is
// empty or "auto", returning to follow-focused-window mode). Changing routing
// invalidates any previously prepared GitStagePlan handles for this session.
func (rs *RoutingService) Select(hint string) (*engine.Engine, error) {
	clean := strings.TrimSpace(hint)
	if clean == "" || strings.EqualFold(clean, "auto") {
		rs.mu.Lock()
		rs.pinnedHint = ""
		rs.routeEpoch.Add(1)
		clear(rs.stagePlans)
		rs.mu.Unlock()
		eng := rs.reg.Focused()
		if eng == nil {
			return nil, errors.New("no open Gode workspace window available")
		}
		return eng, nil
	}
	eng := rs.reg.Resolve(clean)
	if eng == nil {
		return nil, fmt.Errorf("no open Gode workspace window matches %q (call workspace_windows to inspect open projects)", clean)
	}
	rs.mu.Lock()
	rs.pinnedHint = canonicalDir(eng.RootDir())
	rs.routeEpoch.Add(1)
	clear(rs.stagePlans)
	rs.mu.Unlock()
	return eng, nil
}

// Pinned returns the session's pinned workspace root dir, or "" when following focus.
func (rs *RoutingService) Pinned() string {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return rs.pinnedHint
}

func (rs *RoutingService) resolveDefault() (*engine.Engine, error) {
	if rs == nil || rs.reg == nil {
		return nil, errors.New("MCP window registry unavailable")
	}
	rs.mu.RLock()
	pinned := rs.pinnedHint
	fixed := rs.fixedWindow
	rs.mu.RUnlock()

	if pinned != "" {
		if eng := rs.reg.Resolve(pinned); eng != nil {
			return eng, nil
		}
		if fixed {
			return nil, fmt.Errorf("target Gode workspace window %q is no longer open", pinned)
		}
	}
	if eng := rs.reg.Focused(); eng != nil {
		return eng, nil
	}
	return nil, errors.New("no open Gode workspace window available")
}

// resolvePath routes absolute file paths to the exact window owning that path;
// relative paths always stay on the session's pinned or focused window.
func (rs *RoutingService) resolvePath(paths ...string) (*engine.Engine, error) {
	if rs == nil || rs.reg == nil {
		return nil, errors.New("MCP window registry unavailable")
	}
	rs.mu.RLock()
	fixed := rs.fixedWindow
	rs.mu.RUnlock()
	if !fixed {
		for _, p := range paths {
			if eng := rs.reg.ResolvePath(p); eng != nil {
				return eng, nil
			}
		}
	}
	return rs.resolveDefault()
}

// resolveRoot routes explicit root/workspace selectors (e.g. git root, go_test_run root)
// while preferring the current session's default window if it already mounts that root.
func (rs *RoutingService) resolveRoot(root string, fallbackPaths ...string) (*engine.Engine, error) {
	if rs == nil || rs.reg == nil {
		return nil, errors.New("MCP window registry unavailable")
	}
	rs.mu.RLock()
	fixed := rs.fixedWindow
	rs.mu.RUnlock()
	if fixed {
		return rs.resolveDefault()
	}
	for _, p := range fallbackPaths {
		if eng := rs.reg.ResolvePath(p); eng != nil {
			return eng, nil
		}
	}
	if strings.TrimSpace(root) != "" {
		if def, err := rs.resolveDefault(); err == nil && engineOwnsRootName(def, root) {
			return def, nil
		}
		if eng := rs.reg.Resolve(root); eng != nil {
			return eng, nil
		}
	}
	return rs.resolveDefault()
}

func (rs *RoutingService) resolveFromArgsJSON(argsJSON string) (*engine.Engine, error) {
	if strings.TrimSpace(argsJSON) == "" {
		return rs.resolveDefault()
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &raw); err != nil {
		return rs.resolveDefault()
	}
	var absPaths []string
	for _, k := range []string{"path", "old_path", "new_path", "program", "work_dir"} {
		if v, ok := raw[k].(string); ok && filepath.IsAbs(strings.TrimSpace(v)) {
			absPaths = append(absPaths, v)
		}
	}
	if paths, ok := raw["paths"].([]any); ok {
		for _, item := range paths {
			if s, ok := item.(string); ok && filepath.IsAbs(strings.TrimSpace(s)) {
				absPaths = append(absPaths, s)
				break
			}
		}
	}
	var rootHint string
	for _, k := range []string{"root", "workspace", "work_dir"} {
		if v, ok := raw[k].(string); ok && strings.TrimSpace(v) != "" {
			rootHint = v
			break
		}
	}
	return rs.resolveRoot(rootHint, absPaths...)
}

func (rs *RoutingService) ListWorkspaceRoots(ctx context.Context) ([]engine.WorkspaceRoot, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.ListWorkspaceRoots(ctx)
}

func (rs *RoutingService) ListFiles(ctx context.Context, pattern string) ([]engine.FileEntry, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.ListFiles(ctx, pattern)
}

func (rs *RoutingService) ActiveContext(ctx context.Context) (*engine.ActiveContext, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.ActiveContext(ctx)
}

func (rs *RoutingService) OpenFile(ctx context.Context, path string, line, col int) (*engine.ReadResult, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.OpenFile(ctx, path, line, col)
}

func (rs *RoutingService) ReadFile(ctx context.Context, path string, startLine, endLine int) (*engine.ReadResult, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.ReadFile(ctx, path, startLine, endLine)
}

func (rs *RoutingService) EditFile(ctx context.Context, req engine.EditRequest) (*engine.EditResult, error) {
	eng, err := rs.resolvePath(req.Path)
	if err != nil {
		return nil, err
	}
	return eng.EditFile(ctx, req)
}

func (rs *RoutingService) SaveFile(ctx context.Context, path string) error {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return err
	}
	return eng.SaveFile(ctx, path)
}

func (rs *RoutingService) CreateWorkspaceFile(ctx context.Context, relPath, content string) (string, error) {
	eng, err := rs.resolvePath(relPath)
	if err != nil {
		return "", err
	}
	return eng.CreateWorkspaceFile(ctx, relPath, content)
}

func (rs *RoutingService) RenameWorkspacePath(ctx context.Context, oldRel, newRel string) (string, error) {
	eng, err := rs.resolvePath(oldRel, newRel)
	if err != nil {
		return "", err
	}
	return eng.RenameWorkspacePath(ctx, oldRel, newRel)
}

func (rs *RoutingService) DeleteWorkspacePath(ctx context.Context, relPath string) error {
	eng, err := rs.resolvePath(relPath)
	if err != nil {
		return err
	}
	return eng.DeleteWorkspacePath(ctx, relPath)
}

func (rs *RoutingService) Diagnostics(ctx context.Context, path string) ([]engine.DiagnosticInfo, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.Diagnostics(ctx, path)
}

func (rs *RoutingService) Hover(ctx context.Context, path string, line, col int) (*engine.HoverInfo, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.Hover(ctx, path, line, col)
}

func (rs *RoutingService) Definition(ctx context.Context, path string, line, col int) ([]engine.LocationInfo, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.Definition(ctx, path, line, col)
}

func (rs *RoutingService) TypeDefinition(ctx context.Context, path string, line, col int) ([]engine.LocationInfo, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.TypeDefinition(ctx, path, line, col)
}

func (rs *RoutingService) References(ctx context.Context, path string, line, col int, includeDecl bool) ([]engine.LocationInfo, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.References(ctx, path, line, col, includeDecl)
}

func (rs *RoutingService) Implementations(ctx context.Context, path string, line, col int) ([]engine.LocationInfo, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.Implementations(ctx, path, line, col)
}

func (rs *RoutingService) DocumentSymbols(ctx context.Context, path string) ([]engine.SymbolInfo, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.DocumentSymbols(ctx, path)
}

func (rs *RoutingService) WorkspaceSymbols(ctx context.Context, query string) ([]engine.SymbolEntry, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.WorkspaceSymbols(ctx, query)
}

func (rs *RoutingService) FormatFile(ctx context.Context, path string) (*engine.EditResult, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.FormatFile(ctx, path)
}

func (rs *RoutingService) RenameSymbol(ctx context.Context, path string, line, col int, newName string) ([]string, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.RenameSymbol(ctx, path, line, col, newName)
}

func (rs *RoutingService) CodeActions(ctx context.Context, path string, line, col, endLine, endCol int) ([]engine.CodeActionInfo, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.CodeActions(ctx, path, line, col, endLine, endCol)
}

func (rs *RoutingService) ApplyCodeAction(ctx context.Context, action engine.CodeActionInfo) ([]string, error) {
	var hints []string
	if action.Edit != nil {
		for uri := range action.Edit.Changes {
			if p := lsp.URIToPath(uri); p != "" {
				hints = append(hints, p)
				break
			}
		}
		if len(hints) == 0 {
			for _, rawDC := range action.Edit.DocumentChanges {
				var dc struct {
					TextDocument struct {
						URI string `json:"uri"`
					} `json:"textDocument"`
				}
				if json.Unmarshal(rawDC, &dc) == nil {
					if p := lsp.URIToPath(dc.TextDocument.URI); p != "" {
						hints = append(hints, p)
						break
					}
				}
			}
		}
	}
	eng, err := rs.resolvePath(hints...)
	if err != nil {
		return nil, err
	}
	touched, err := eng.ApplyCodeAction(ctx, action)
	if err == nil {
		for _, f := range touched {
			if abs, _, rErr := eng.ResolvePath(f); rErr == nil {
				eng.MarkAgentEditedContext(ctx, abs)
			}
		}
	}
	return touched, err
}

func (rs *RoutingService) CallHierarchy(ctx context.Context, path string, line, col int, direction string, maxDepth int) ([]engine.HierarchyNode, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.CallHierarchy(ctx, path, line, col, direction, maxDepth)
}

func (rs *RoutingService) TypeHierarchy(ctx context.Context, path string, line, col int, direction string, maxDepth int) ([]engine.HierarchyNode, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return eng.TypeHierarchy(ctx, path, line, col, direction, maxDepth)
}

func (rs *RoutingService) ToggleBreakpoint(ctx context.Context, path string, line int, condition, source string) (bool, error) {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return false, err
	}
	return eng.ToggleBreakpoint(ctx, path, line, condition, source)
}

func (rs *RoutingService) UpdateBreakpointSpec(path string, line int, enabled *bool, condition, hitCondition, logMessage string) error {
	eng, err := rs.resolvePath(path)
	if err != nil {
		return err
	}
	return eng.UpdateBreakpointSpec(path, line, enabled, condition, hitCondition, logMessage)
}

func (rs *RoutingService) ListBreakpoints(ctx context.Context) ([]engine.Breakpoint, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.ListBreakpoints(ctx)
}

func (rs *RoutingService) DebugLaunch(ctx context.Context, cfg dap.LaunchConfig) (*dap.Snapshot, error) {
	eng, err := rs.resolveRoot(cfg.WorkDir, cfg.Program)
	if err != nil {
		return nil, err
	}
	return eng.DebugLaunch(ctx, cfg)
}

func (rs *RoutingService) DebugState(ctx context.Context) (*dap.Snapshot, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.DebugState(ctx)
}

func (rs *RoutingService) DebugControl(ctx context.Context, action string) (*dap.Snapshot, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.DebugControl(ctx, action)
}

func (rs *RoutingService) DebugEval(ctx context.Context, expr string, frameID int) (*engine.EvalResult, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.DebugEval(ctx, expr, frameID)
}

func (rs *RoutingService) DebugSelectFrame(ctx context.Context, frameID int) (*dap.Snapshot, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.DebugSelectFrame(ctx, frameID)
}

func (rs *RoutingService) DebugSetVariable(ctx context.Context, parentRef int, name, value string) (dap.Variable, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return dap.Variable{}, err
	}
	return eng.DebugSetVariable(ctx, parentRef, name, value)
}

func (rs *RoutingService) DebugWatches(ctx context.Context) ([]string, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.DebugWatches(ctx)
}

func (rs *RoutingService) DebugSetWatches(ctx context.Context, exprs []string) (*dap.Snapshot, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.DebugSetWatches(ctx, exprs)
}

func (rs *RoutingService) DebugSetBreakpointsMuted(ctx context.Context, muted bool) (*dap.Snapshot, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.DebugSetBreakpointsMuted(ctx, muted)
}

func (rs *RoutingService) DebugSetExceptionFilters(ctx context.Context, filters []string) (*dap.Snapshot, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.DebugSetExceptionFilters(ctx, filters)
}

func (rs *RoutingService) DebugSelectThread(ctx context.Context, threadID int) (*dap.Snapshot, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.DebugSelectThread(ctx, threadID)
}

func (rs *RoutingService) DebugDumpGoroutines(ctx context.Context) (string, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return "", err
	}
	return eng.DebugDumpGoroutines(ctx)
}

func (rs *RoutingService) DiscoverDebugProcesses(ctx context.Context) ([]dap.ProcessInfo, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.DiscoverDebugProcesses(ctx)
}

func (rs *RoutingService) RunTests(ctx context.Context, req gotools.TestRequest) (*gotools.TestReport, error) {
	eng, err := rs.resolveRoot(req.Root)
	if err != nil {
		return nil, err
	}
	return eng.RunTests(ctx, req)
}

func (rs *RoutingService) RunProfile(ctx context.Context, req gotools.ProfileRequest) (*gotools.ProfileReport, error) {
	eng, err := rs.resolveRoot(req.Root)
	if err != nil {
		return nil, err
	}
	return eng.RunProfile(ctx, req)
}

func (rs *RoutingService) RunGoCheck(ctx context.Context, kind, pkg, root string) (*engine.GoCheckResult, error) {
	eng, err := rs.resolveRoot(root)
	if err != nil {
		return nil, err
	}
	return eng.RunGoCheck(ctx, kind, pkg, root)
}

func (rs *RoutingService) DepsList(ctx context.Context, root string, includeUpdates bool) ([]*deps.DependencyGraph, error) {
	eng, err := rs.resolveRoot(root)
	if err != nil {
		return nil, err
	}
	return eng.DepsList(ctx, root, includeUpdates)
}

func (rs *RoutingService) DepsSync(ctx context.Context, root, providerID, actionID string) (string, error) {
	eng, err := rs.resolveRoot(root)
	if err != nil {
		return "", err
	}
	return eng.DepsSync(ctx, root, providerID, actionID)
}

func (rs *RoutingService) DepsVulnCheck(ctx context.Context, root, providerID string) ([]deps.VulnAlert, error) {
	eng, err := rs.resolveRoot(root)
	if err != nil {
		return nil, err
	}
	return eng.DepsVulnCheck(ctx, root, providerID)
}

func (rs *RoutingService) WorkspaceSearch(ctx context.Context, req engine.SearchRequest) ([]engine.SearchMatch, error) {
	eng, err := rs.resolveRoot(req.Root)
	if err != nil {
		return nil, err
	}
	return eng.WorkspaceSearch(ctx, req)
}

func (rs *RoutingService) GitStatus(ctx context.Context, root string) (*git.StatusSnapshot, error) {
	eng, err := rs.resolveRoot(root)
	if err != nil {
		return nil, err
	}
	return eng.GitStatus(ctx, root)
}

func (rs *RoutingService) GitStatusAll(ctx context.Context) ([]engine.GitRootStatus, error) {
	eng, err := rs.resolveDefault()
	if err != nil {
		return nil, err
	}
	return eng.GitStatusAll(ctx)
}

func (rs *RoutingService) GitDiff(ctx context.Context, relPath string, staged bool, root string) (*git.FileDiffResult, error) {
	eng, err := rs.resolveRoot(root, relPath)
	if err != nil {
		return nil, err
	}
	return eng.GitDiff(ctx, relPath, staged, root)
}

func (rs *RoutingService) GitLog(ctx context.Context, limit int, query, root string) ([]git.Commit, error) {
	eng, err := rs.resolveRoot(root)
	if err != nil {
		return nil, err
	}
	return eng.GitLog(ctx, limit, query, root)
}

func (rs *RoutingService) GitBlame(ctx context.Context, relPath, root string) ([]git.BlameLine, error) {
	eng, err := rs.resolveRoot(root, relPath)
	if err != nil {
		return nil, err
	}
	return eng.GitBlame(ctx, relPath, root)
}

func (rs *RoutingService) isEngineRegistered(eng *engine.Engine) bool {
	if rs == nil || rs.reg == nil || eng == nil {
		return false
	}
	for _, cur := range rs.reg.snapshotEnginesFocusedFirst() {
		if cur == eng {
			return true
		}
	}
	return false
}

func (rs *RoutingService) resolveGitStageEngine(paths []string, root string) (*engine.Engine, error) {
	if err := engine.ValidateGitStagePaths(paths); err != nil {
		return nil, err
	}
	rs.mu.RLock()
	fixed := rs.fixedWindow
	rs.mu.RUnlock()
	if fixed {
		return rs.resolveDefault()
	}
	var absHints []string
	var absEng *engine.Engine
	for _, p := range paths {
		if filepath.IsAbs(p) {
			absHints = append(absHints, p)
			if e := rs.reg.ResolvePath(p); e != nil {
				if absEng != nil && absEng != e {
					return nil, fmt.Errorf("git_stage paths span multiple Gode windows (%s and %s); stage one window at a time", absEng.RootDir(), e.RootDir())
				}
				absEng = e
			}
		}
	}
	return rs.resolveRoot(root, absHints...)
}

func (rs *RoutingService) PrepareGitStageHandle(ctx context.Context, paths []string, root string) (*engine.GitStagePlanHandle, error) {
	eng, err := rs.resolveGitStageEngine(paths, root)
	if err != nil {
		return nil, err
	}
	rs.mu.RLock()
	pinned := rs.pinnedHint
	epoch := rs.routeEpoch.Load()
	rs.mu.RUnlock()
	engAlive := rs.reg.engineAliveFlag(eng)
	caller := routingStageCallerKey(ctx)

	handle, err := eng.PrepareGitStageHandle(ctx, paths, root)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	rs.mu.Lock()
	if rs.stagePlans == nil {
		rs.stagePlans = make(map[string]routedStagePlan)
	}
	for id, entry := range rs.stagePlans {
		if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			delete(rs.stagePlans, id)
		}
	}
	if rs.routeEpoch.Load() != epoch || rs.pinnedHint != pinned || !rs.isEngineRegistered(eng) || (engAlive != nil && !engAlive.Load()) {
		rs.mu.Unlock()
		return nil, errors.New("git_stage plan invalidated: gateway window routing changed during preparation")
	}
	rs.stagePlans[handle.HandleID] = routedStagePlan{
		eng:        eng,
		engAlive:   engAlive,
		pinnedHint: pinned,
		routeEpoch: epoch,
		callerKey:  caller,
		expiresAt:  handle.ExpiresAt,
	}
	rs.mu.Unlock()
	return handle, nil
}

func (rs *RoutingService) verifyStageRoute(bound routedStagePlan, handleID string) error {
	rs.mu.RLock()
	curEpoch := rs.routeEpoch.Load()
	curPinned := rs.pinnedHint
	rs.mu.RUnlock()
	if bound.eng == nil || bound.routeEpoch != curEpoch || bound.pinnedHint != curPinned || !rs.isEngineRegistered(bound.eng) || (bound.engAlive != nil && !bound.engAlive.Load()) {
		if handleID != "" {
			return fmt.Errorf("git_stage plan handle %q invalidated: gateway window routing changed", handleID)
		}
		return errors.New("git_stage invalidated: gateway window routing changed")
	}
	if !bound.expiresAt.IsZero() && time.Now().After(bound.expiresAt) {
		if handleID != "" {
			return fmt.Errorf("git_stage plan handle %q expired during execution", handleID)
		}
		return errors.New("git_stage expired during execution")
	}
	return nil
}

func (rs *RoutingService) finalizeStageRoute(bound routedStagePlan, handleID string) error {
	if bound.eng == nil || rs.routeEpoch.Load() != bound.routeEpoch || (bound.engAlive != nil && !bound.engAlive.Load()) {
		if handleID != "" {
			return fmt.Errorf("git_stage plan handle %q invalidated: gateway window routing changed", handleID)
		}
		return errors.New("git_stage invalidated: gateway window routing changed")
	}
	if !bound.expiresAt.IsZero() && time.Now().After(bound.expiresAt) {
		if handleID != "" {
			return fmt.Errorf("git_stage plan handle %q expired before launch", handleID)
		}
		return errors.New("git_stage expired before launch")
	}
	return nil
}

func (rs *RoutingService) lookupStagePlanRoute(ctx context.Context, handleID string, consume bool) (routedStagePlan, error) {
	caller := routingStageCallerKey(ctx)
	now := time.Now()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	bound, ok := rs.stagePlans[handleID]
	if !ok || bound.eng == nil {
		return routedStagePlan{}, fmt.Errorf("git_stage plan handle %q is unknown or invalidated by routing change", handleID)
	}
	if !bound.expiresAt.IsZero() && now.After(bound.expiresAt) {
		delete(rs.stagePlans, handleID)
		return routedStagePlan{}, fmt.Errorf("git_stage plan handle %q expired", handleID)
	}
	if bound.routeEpoch != rs.routeEpoch.Load() || bound.pinnedHint != rs.pinnedHint || !rs.isEngineRegistered(bound.eng) || (bound.engAlive != nil && !bound.engAlive.Load()) {
		delete(rs.stagePlans, handleID)
		return routedStagePlan{}, fmt.Errorf("git_stage plan handle %q invalidated: gateway window routing changed", handleID)
	}
	if bound.callerKey != caller {
		// Reject unauthorized caller WITHOUT consuming the rightful owner's handle.
		return routedStagePlan{}, fmt.Errorf("git_stage plan handle %q unauthorized for caller", handleID)
	}
	if consume {
		delete(rs.stagePlans, handleID)
	}
	return bound, nil
}

func (rs *RoutingService) VerifyGitStageHandle(ctx context.Context, handleID string) error {
	bound, err := rs.lookupStagePlanRoute(ctx, handleID, false)
	if err != nil {
		return err
	}
	if err := bound.eng.VerifyGitStageHandle(ctx, handleID); err != nil {
		return err
	}
	return rs.verifyStageRoute(bound, handleID)
}

func (rs *RoutingService) ExecuteGitStageHandle(ctx context.Context, handleID string) error {
	bound, err := rs.lookupStagePlanRoute(ctx, handleID, true)
	if err != nil {
		return err
	}
	execCtx := engine.WithGitStagePreExecVerify(ctx, func(vctx context.Context) error {
		if err := vctx.Err(); err != nil {
			return err
		}
		if routingStageCallerKey(vctx) != bound.callerKey {
			return fmt.Errorf("git_stage plan handle %q caller identity mismatch", handleID)
		}
		return rs.verifyStageRoute(bound, handleID)
	})
	execCtx = engine.WithGitStageFinalizeCheck(execCtx, func() error {
		return rs.finalizeStageRoute(bound, handleID)
	})
	return bound.eng.ExecuteGitStageHandle(execCtx, handleID)
}

func (rs *RoutingService) GitStage(ctx context.Context, paths []string, root string) error {
	rs.mu.RLock()
	pinned := rs.pinnedHint
	epoch := rs.routeEpoch.Load()
	rs.mu.RUnlock()
	eng, err := rs.resolveGitStageEngine(paths, root)
	if err != nil {
		return err
	}
	bound := routedStagePlan{
		eng:        eng,
		engAlive:   rs.reg.engineAliveFlag(eng),
		pinnedHint: pinned,
		routeEpoch: epoch,
	}
	if err := rs.verifyStageRoute(bound, ""); err != nil {
		return err
	}
	execCtx := engine.WithGitStagePreExecVerify(ctx, func(vctx context.Context) error {
		if err := vctx.Err(); err != nil {
			return err
		}
		return rs.verifyStageRoute(bound, "")
	})
	execCtx = engine.WithGitStageFinalizeCheck(execCtx, func() error {
		return rs.finalizeStageRoute(bound, "")
	})
	return eng.GitStage(execCtx, paths, root)
}

func (rs *RoutingService) GitCommit(ctx context.Context, message, root string) error {
	eng, err := rs.resolveRoot(root)
	if err != nil {
		return err
	}
	return eng.GitCommit(ctx, message, root)
}

func (rs *RoutingService) RequestMCPPermission(ctx context.Context, tool, risk, argsJSON string) error {
	eng, err := rs.resolveFromArgsJSON(argsJSON)
	if err != nil {
		return err
	}
	return eng.RequestMCPPermission(ctx, tool, risk, argsJSON)
}

func (rs *RoutingService) RecordMCPCall(ctx context.Context, rec engine.MCPCallRecord) error {
	eng, err := rs.resolveFromArgsJSON(rec.Args)
	if err != nil {
		return nil
	}
	return eng.RecordMCPCall(ctx, rec)
}

func registerMultiWindowTools(srv *mcp.Server, svc engine.Service, reg *WindowRegistry, router *RoutingService) {
	type emptyArgs struct{}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "workspace_windows",
		Description: "List all currently open Gode IDE project windows (with focused status and active file). External MCP clients connected to Gode's global endpoint can inspect open projects here or call workspace_select to pin a specific window; absolute file paths also auto-route to their matching window.",
	}, "", func(_ context.Context, _ emptyArgs) (*mcp.CallToolResult, error) {
		wins := reg.List()
		pinned := ""
		if router != nil {
			pinned = router.Pinned()
		}
		return jsonResult(map[string]any{
			"count":              len(wins),
			"pinned_for_session": pinned,
			"windows":            wins,
		}), nil
	})

	type selectArgs struct {
		Workspace string `json:"workspace" jsonschema:"Target open project folder name (e.g. 'harbor'), absolute directory path, or 'auto'/empty to follow the currently focused Gode window"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "workspace_select",
		Description: "Pin this MCP session's default target project to a specific open Gode window (by folder name or directory path), or pass 'auto' / empty string to dynamically follow whichever Gode window is currently focused.",
	}, "", func(_ context.Context, args selectArgs) (*mcp.CallToolResult, error) {
		if router == nil {
			return nil, errors.New("session routing is not enabled on this endpoint")
		}
		eng, err := router.Select(args.Workspace)
		if err != nil {
			return nil, err
		}
		return jsonResult(map[string]any{
			"selected":           canonicalDir(eng.RootDir()),
			"name":               filepath.Base(canonicalDir(eng.RootDir())),
			"pinned_for_session": router.Pinned(),
			"follow_focused":     router.Pinned() == "",
		}), nil
	})
}

// Gateway serves Gode's unified local MCP server over both Streamable HTTP (/mcp)
// and legacy SSE (/sse) on 127.0.0.1, sharing one fixed endpoint across all open
// Gode workspace windows and both external clients and Gode's built-in AI sidebar.
type Gateway struct {
	reg           *WindowRegistry
	listener      net.Listener
	httpSrv       *http.Server
	port          int
	internalToken string

	pluginMu      sync.RWMutex
	pluginTools   PluginToolProvider
	discoveryMu   sync.Mutex
	discoveryPath string
	closeOnce     sync.Once
}

// SetPluginTools attaches a live PluginToolProvider so newly negotiated MCP
// sessions automatically expose enabled plugin tools alongside built-in IDE tools.
func (g *Gateway) SetPluginTools(p PluginToolProvider) {
	if g == nil {
		return
	}
	g.pluginMu.Lock()
	g.pluginTools = p
	g.pluginMu.Unlock()
}

func (g *Gateway) getPluginTools() PluginToolProvider {
	if g == nil {
		return nil
	}
	g.pluginMu.RLock()
	p := g.pluginTools
	g.pluginMu.RUnlock()
	return p
}

// GatewayDiscovery is persisted to ~/.config/gode/mcp_gateway.json while Gode is
// running so `gode --mcp` and diagnostic tools can discover the active port.
// InternalToken is NEVER written to disk.
type GatewayDiscovery struct {
	PID     int    `json:"pid"`
	Port    int    `json:"port"`
	URL     string `json:"url"`
	SSEURL  string `json:"sse_url"`
	Version string `json:"version"`
}

// StartGateway binds 127.0.0.1:<preferredPort> (falling back to nearby ports or an
// ephemeral port if preferredPort is occupied) and starts serving /mcp, /sse, and /health.
func StartGateway(reg *WindowRegistry, preferredPort int) (*Gateway, error) {
	if reg == nil {
		reg = NewWindowRegistry()
	}
	ln, actualPort, err := listenLocalMCPPort(preferredPort)
	if err != nil {
		return nil, err
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("generate internal mcp token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)

	g := &Gateway{
		reg:           reg,
		listener:      ln,
		port:          actualPort,
		internalToken: token,
	}

	getServer := func(r *http.Request) *mcp.Server {
		return g.serverForRequest(r)
	}
	streamHandler := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{
		SessionTimeout: 30 * time.Minute,
	})
	sseHandler := mcp.NewSSEHandler(getServer, nil)

	mux := http.NewServeMux()
	mux.Handle("/mcp", streamHandler)
	mux.Handle("/sse", sseHandler)
	mux.HandleFunc("/health", g.handleHealth)

	g.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = g.httpSrv.Serve(ln)
	}()
	return g, nil
}

func listenLocalMCPPort(preferred int) (net.Listener, int, error) {
	if preferred > 0 {
		for offset := 0; offset <= 10; offset++ {
			p := preferred + offset
			if p > 65535 {
				break
			}
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
			if err == nil {
				return ln, p, nil
			}
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, err
	}
	tcpAddr, _ := ln.Addr().(*net.TCPAddr)
	return ln, tcpAddr.Port, nil
}

func (g *Gateway) isInternalRequest(r *http.Request) bool {
	if r == nil || g.internalToken == "" {
		return false
	}
	got := strings.TrimSpace(r.Header.Get(HeaderInternalToken))
	if len(got) != len(g.internalToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(g.internalToken)) == 1
}

func sanitizeCallerSource(raw string, internal bool) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !internal {
		return "external"
	}
	switch s {
	case "builtin", "builtin-claude", "builtin-acp", "builtin-direct":
		return s
	default:
		return "builtin"
	}
}

func (g *Gateway) serverForRequest(r *http.Request) *mcp.Server {
	internal := g.isInternalRequest(r)
	source := sanitizeCallerSource(r.Header.Get(HeaderCallerSource), internal)

	wsHint := strings.TrimSpace(r.URL.Query().Get("workspace"))
	if wsHint == "" {
		wsHint = strings.TrimSpace(r.Header.Get(HeaderWorkspace))
	}
	fixedWindow := internal && wsHint != ""
	router := NewRoutingService(g.reg, wsHint, fixedWindow)

	var reviewSource string
	if internal {
		reviewSource = r.Header.Get(engine.ReviewSourceHeader)
	}
	return NewWithOptions(router, ServerOptions{
		ReviewSource:           reviewSource,
		Source:                 source,
		SkipExternalPermission: internal,
		Windows:                g.reg,
		SessionRouter:          router,
		PluginTools:            g.getPluginTools(),
	})
}

func isLocalhostHostHeader(hostHeader string) bool {
	h := strings.TrimSpace(hostHeader)
	if h == "" {
		return true
	}
	host, _, err := net.SplitHostPort(h)
	if err != nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func (g *Gateway) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !isLocalhostHostHeader(r.Host) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":           true,
		"version":      buildinfo.Current().Version,
		"port":         g.port,
		"url":          g.URL(),
		"sse_url":      g.SSEURL(),
		"window_count": g.reg.Count(),
		"windows":      g.reg.List(),
	})
}

// Registry returns the underlying multi-window registry.
func (g *Gateway) Registry() *WindowRegistry { return g.reg }

// Port returns the actual bound localhost TCP port.
func (g *Gateway) Port() int {
	if g == nil {
		return 0
	}
	return g.port
}

// URL returns the Streamable HTTP MCP endpoint URL (e.g. "http://127.0.0.1:64345/mcp").
func (g *Gateway) URL() string {
	if g == nil || g.port <= 0 {
		return ""
	}
	return fmt.Sprintf("http://127.0.0.1:%d/mcp", g.port)
}

// SSEURL returns the legacy SSE MCP endpoint URL (e.g. "http://127.0.0.1:64345/sse").
func (g *Gateway) SSEURL() string {
	if g == nil || g.port <= 0 {
		return ""
	}
	return fmt.Sprintf("http://127.0.0.1:%d/sse", g.port)
}

// InternalToken returns the in-memory shared secret for Gode's built-in AI sidebar.
func (g *Gateway) InternalToken() string {
	if g == nil {
		return ""
	}
	return g.internalToken
}

// DefaultDiscoveryPath returns ~/.config/gode/mcp_gateway.json.
func DefaultDiscoveryPath() string {
	return filepath.Join(filepath.Dir(config.DefaultPath()), "mcp_gateway.json")
}

// PublishDiscoveryFile writes the live port metadata to path (or DefaultDiscoveryPath
// when empty) so CLI tools can discover the running gateway. Never writes InternalToken.
func (g *Gateway) PublishDiscoveryFile(path string) error {
	if g == nil {
		return nil
	}
	if strings.TrimSpace(path) == "" {
		path = DefaultDiscoveryPath()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	payload := GatewayDiscovery{
		PID:     os.Getpid(),
		Port:    g.port,
		URL:     g.URL(),
		SSEURL:  g.SSEURL(),
		Version: buildinfo.Current().Version,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	g.discoveryMu.Lock()
	g.discoveryPath = path
	g.discoveryMu.Unlock()
	return nil
}

// Close shuts down the HTTP/SSE gateway cleanly and removes its discovery file.
func (g *Gateway) Close() error {
	if g == nil {
		return nil
	}
	var closeErr error
	g.closeOnce.Do(func() {
		g.discoveryMu.Lock()
		dp := g.discoveryPath
		g.discoveryPath = ""
		g.discoveryMu.Unlock()
		if dp != "" {
			if b, err := os.ReadFile(dp); err == nil {
				var d GatewayDiscovery
				if json.Unmarshal(b, &d) == nil && d.PID == os.Getpid() {
					_ = os.Remove(dp)
				}
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		if g.httpSrv != nil {
			_ = g.httpSrv.Shutdown(ctx)
			closeErr = g.httpSrv.Close()
		} else if g.listener != nil {
			closeErr = g.listener.Close()
		}
	})
	return closeErr
}
