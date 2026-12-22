package engine

import (
	"context"

	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/git"
	"gode/internal/gotools"
	"gode/internal/lsp"
)

// FileEntry represents a file inside the workspace.
type FileEntry struct {
	RelPath  string `json:"rel_path"`
	AbsPath  string `json:"abs_path"`
	Modified bool   `json:"modified,omitempty"`
	Errors   int    `json:"errors,omitempty"`
	Warnings int    `json:"warnings,omitempty"`
}

// DiagnosticInfo is a 1-based line/column diagnostic ready for UI or AI consumption.
type DiagnosticInfo struct {
	Path     string `json:"path"`
	RelPath  string `json:"rel_path"`
	Line     int    `json:"line"`     // 1-based
	Col      int    `json:"col"`      // 1-based
	EndLine  int    `json:"end_line"` // 1-based
	EndCol   int    `json:"end_col"`  // 1-based
	Severity string `json:"severity"` // error, warning, info, hint
	Source   string `json:"source,omitempty"`
	Message  string `json:"message"`
}

// LocationInfo is a 1-based source location returned by definition/references/implementations.
type LocationInfo struct {
	Path    string `json:"path"`
	RelPath string `json:"rel_path"`
	Line    int    `json:"line"` // 1-based
	Col     int    `json:"col"`  // 1-based
	Preview string `json:"preview,omitempty"`
}

// NavChoice is a candidate target for smart jump (implementation vs test/mock vs interface).
type NavChoice struct {
	Location LocationInfo `json:"location"`
	Kind     string       `json:"kind"` // "impl", "test", "interface", "def"
}

// NavSource identifies which navigation backend produced a definition result.
type NavSource string

const (
	NavSourceLSP NavSource = "lsp"
	NavSourceAST NavSource = "ast"
)

// NavConfidence indicates whether a navigation result is exact enough to jump
// directly or must be presented as user-selectable candidates.
type NavConfidence string

const (
	NavConfidenceExact     NavConfidence = "exact"
	NavConfidenceCandidate NavConfidence = "candidate"
)

// NavPhase describes the current sub-stage of an in-flight navigation request
// so the UI can show accurate live progress (e.g. "finding implementations").
type NavPhase string

const (
	NavPhaseDefinition      NavPhase = "definition"
	NavPhaseImplementations NavPhase = "implementations"
	NavPhaseASTFallback     NavPhase = "ast_fallback"
)

type navPhaseKey struct{}

// WithNavPhaseCallback attaches an optional phase transition observer to ctx.
// Callbacks may fire from background goroutines and must not touch UI state directly.
func WithNavPhaseCallback(ctx context.Context, fn func(NavPhase)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, navPhaseKey{}, fn)
}

func emitNavPhase(ctx context.Context, phase NavPhase) {
	if ctx == nil {
		return
	}
	if fn, ok := ctx.Value(navPhaseKey{}).(func(NavPhase)); ok && fn != nil {
		fn(phase)
	}
}

// SmartNavResult is returned by SmartDefinitionAtOffset and NavigateRawDefinitionAtOffset.
type SmartNavResult struct {
	Symbol            string        `json:"symbol,omitempty"`
	Direct            *LocationInfo `json:"direct,omitempty"`
	Choices           []NavChoice   `json:"choices,omitempty"`
	ResolvedToImpl    bool          `json:"resolved_to_impl,omitempty"`
	IsSelfDeclaration bool          `json:"is_self_declaration,omitempty"`
	Source            NavSource     `json:"source,omitempty"`
	Confidence        NavConfidence `json:"confidence,omitempty"`
	FallbackReason    string        `json:"fallback_reason,omitempty"`
	StopReason        string        `json:"stop_reason,omitempty"`
}

// ImplChoicesResult is returned by ImplementationChoicesAtOffset, classifying
// returned LSP implementation targets into production impls, tests, or parent interfaces.
type ImplChoicesResult struct {
	Symbol        string      `json:"symbol,omitempty"`
	IsParentQuery bool        `json:"is_parent_query,omitempty"`
	Choices       []NavChoice `json:"choices,omitempty"`
}

// IfaceGutterMark represents a GoLand-style interface implementation gutter badge
// (↑ Implements or ↓ Implemented By) attached to a 0-based document line.
type IfaceGutterMark struct {
	Line0     int            `json:"line0"`
	Direction string         `json:"direction"` // "up" (Implements) or "down" (Implemented By)
	Symbol    string         `json:"symbol"`
	Count     int            `json:"count"`
	Targets   []LocationInfo `json:"targets,omitempty"`
	Choices   []NavChoice    `json:"choices,omitempty"`
}

// UsageItem represents a single reference/callsite returned by Find Usages.
type UsageItem struct {
	Location LocationInfo        `json:"location"`
	Kind     string              `json:"kind"` // "call", "test", "decl"
	Preview  []SearchPreviewLine `json:"preview,omitempty"`
}

// UsageResult summarizes all usages of a symbol for GoLand-style Find Usages.
type UsageResult struct {
	Symbol string      `json:"symbol"`
	Items  []UsageItem `json:"items"`
}

// SymbolInfo is a structured symbol in a document.
type SymbolInfo struct {
	Name     string       `json:"name"`
	Kind     string       `json:"kind"`
	Detail   string       `json:"detail,omitempty"`
	Line     int          `json:"line"`     // 1-based
	EndLine  int          `json:"end_line"` // 1-based
	Children []SymbolInfo `json:"children,omitempty"`
}

// HoverInfo holds hover documentation for a symbol.
type HoverInfo struct {
	Text string `json:"text"`
	Line int    `json:"line"`
	Col  int    `json:"col"`
}

// Breakpoint represents a shared breakpoint synchronized between GUI and AI/DAP.
type Breakpoint struct {
	Path         string `json:"path"`
	RelPath      string `json:"rel_path"`
	Line         int    `json:"line"`              // 1-based
	Enabled      *bool  `json:"enabled,omitempty"` // nil treated as true
	Condition    string `json:"condition,omitempty"`
	HitCondition string `json:"hit_condition,omitempty"`
	LogMessage   string `json:"log_message,omitempty"`
	Source       string `json:"source"` // "user" or "ai"
}

// IsEnabled reports whether this breakpoint is active (nil defaults to true).
func (b Breakpoint) IsEnabled() bool { return b.Enabled == nil || *b.Enabled }

// HierarchyNode represents a single symbol node in an LSP call or type hierarchy tree.
type HierarchyNode struct {
	Key       string                 `json:"key"` // canonical cycle key URI:Line:Name
	Name      string                 `json:"name"`
	Detail    string                 `json:"detail,omitempty"`
	Kind      string                 `json:"kind"`
	Path      string                 `json:"path"`
	RelPath   string                 `json:"rel_path"`
	Line      int                    `json:"line"` // 1-based
	Col       int                    `json:"col"`  // 1-based
	CallSites []LocationInfo         `json:"call_sites,omitempty"`
	RawCall   *lsp.CallHierarchyItem `json:"-"` // opaque handle for lazy expansion
	RawType   *lsp.TypeHierarchyItem `json:"-"` // opaque handle for lazy expansion
	Children  []HierarchyNode        `json:"children,omitempty"`
	Cyclic    bool                   `json:"cyclic,omitempty"`
}

// HighlightSpan represents a symbol occurrence returned by textDocument/documentHighlight.
type HighlightSpan struct {
	Line        int `json:"line"`         // 1-based
	Col         int `json:"col"`          // 1-based
	EndLine     int `json:"end_line"`     // 1-based
	EndCol      int `json:"end_col"`      // 1-based
	StartOffset int `json:"start_offset"` // 0-based UTF-8 byte offset
	EndOffset   int `json:"end_offset"`   // 0-based UTF-8 byte offset
	Kind        int `json:"kind"`         // 1=text, 2=read, 3=write
}

// SelectionSpan represents a syntactic range returned by textDocument/selectionRange.
type SelectionSpan struct {
	StartOffset int `json:"start_offset"` // 0-based UTF-8 byte offset
	EndOffset   int `json:"end_offset"`   // 0-based UTF-8 byte offset
	Line        int `json:"line"`         // 1-based
	Col         int `json:"col"`          // 1-based
	EndLine     int `json:"end_line"`     // 1-based
	EndCol      int `json:"end_col"`      // 1-based
}

// CodeLensInfo represents an actionable LSP CodeLens annotation on a document line.
type CodeLensInfo struct {
	Line      int          `json:"line"` // 1-based
	Title     string       `json:"title"`
	Command   string       `json:"command"`
	Arguments []any        `json:"arguments,omitempty"`
	Raw       lsp.CodeLens `json:"-"`
}

// FileMeta summarizes size and content classification for a workspace file.
type FileMeta struct {
	SizeBytes  int64 `json:"size_bytes"`
	LargeFile  bool  `json:"large_file,omitempty"`
	BinaryFile bool  `json:"binary_file,omitempty"`
}

// ReadResult holds live buffer text (including unsaved GUI edits).
type ReadResult struct {
	EditorSnapshot   bool   `json:"editor_snapshot,omitempty"` // Content reflects the last committed version while a plugin owns edits.
	Path             string `json:"path"`
	RelPath          string `json:"rel_path"`
	Content          string `json:"content"`
	LineCount        int    `json:"line_count"`
	Modified         bool   `json:"modified"`
	Version          uint64 `json:"version"`
	LargeFile        bool   `json:"large_file,omitempty"`
	BinaryFile       bool   `json:"binary_file,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	ExternalReadOnly bool   `json:"external_read_only,omitempty"`
	VirtualURI       string `json:"virtual_uri,omitempty"`
}

// ExternalDirEntry describes one entry inside a read-only external library directory or archive.
type ExternalDirEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`     // absolute fs path OR zip://archive!inner/path
	SubPath string `json:"sub_path"` // relative path under the library root
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size,omitempty"`
}

// EditRequest describes a live-buffer edit made by an AI agent or tool.
type EditRequest struct {
	Path     string `json:"path"`
	OldText  string `json:"old_text,omitempty"`  // If non-empty, replaces first match of OldText with NewText
	NewText  string `json:"new_text"`            // Replacement text (or full content if OldText is empty and ReplaceAll is true)
	FullFile bool   `json:"full_file,omitempty"` // If true, replaces entire buffer with NewText
	Save     bool   `json:"save,omitempty"`      // If true, writes buffer to disk immediately
}

// EditResult summarizes the result of applying an edit.
type EditResult struct {
	Path      string `json:"path"`
	RelPath   string `json:"rel_path"`
	Modified  bool   `json:"modified"`
	Saved     bool   `json:"saved"`
	Version   uint64 `json:"version"`
	Formatter string `json:"formatter,omitempty"`
}

// EvalResult holds the result of evaluating a Go expression in a paused debug frame.
type EvalResult struct {
	Expression string `json:"expression"`
	Result     string `json:"result"`
	Type       string `json:"type,omitempty"`
}

// ActiveContext describes what the developer is currently looking at in the IDE.
type ActiveContext struct {
	RootDir     string          `json:"root_dir"`
	Roots       []WorkspaceRoot `json:"roots,omitempty"`
	MultiRoot   bool            `json:"multi_root,omitempty"`
	ActiveFile  string          `json:"active_file,omitempty"`
	CursorLine  int             `json:"cursor_line,omitempty"` // 1-based
	CursorCol   int             `json:"cursor_col,omitempty"`  // 1-based
	OpenFiles   []string        `json:"open_files"`
	LSPStatus   string          `json:"lsp_status"`
	Breakpoints []Breakpoint    `json:"breakpoints"`
	Mode        string          `json:"mode"` // "gui" or "headless"
}

// DirtyBufferInfo identifies an open in-memory document with unsaved modifications.
type DirtyBufferInfo struct {
	AbsPath string `json:"abs_path"`
	RelPath string `json:"rel_path"`
	Version uint64 `json:"version"`
}

// GoCheckResult captures output of `go build` or `go vet`.
type GoCheckResult struct {
	Root       string `json:"root,omitempty"`
	Kind       string `json:"kind"`
	Package    string `json:"package"`
	OK         bool   `json:"ok"`
	Output     string `json:"output,omitempty"`
	DurationMs int64  `json:"duration_ms"`
}

// GitRootStatus pairs one attached workspace root with its Git repository status.
type GitRootStatus struct {
	Name    string             `json:"name"`
	Dir     string             `json:"dir"`
	Primary bool               `json:"primary,omitempty"`
	Status  git.StatusSnapshot `json:"status"`
}

// Service is the unified IDE backend contract implemented by both the local
// Engine and the IPC client proxy (so MCP works identically in headless or
// GUI-attached mode).
type Service interface {
	ListWorkspaceRoots(ctx context.Context) ([]WorkspaceRoot, error)
	ListFiles(ctx context.Context, pattern string) ([]FileEntry, error)
	ActiveContext(ctx context.Context) (*ActiveContext, error)
	OpenFile(ctx context.Context, path string, line, col int) (*ReadResult, error)
	ReadFile(ctx context.Context, path string, startLine, endLine int) (*ReadResult, error)
	EditFile(ctx context.Context, req EditRequest) (*EditResult, error)
	SaveFile(ctx context.Context, path string) error
	CreateWorkspaceFile(ctx context.Context, relPath, content string) (string, error)
	RenameWorkspacePath(ctx context.Context, oldRel, newRel string) (string, error)
	DeleteWorkspacePath(ctx context.Context, relPath string) error

	Diagnostics(ctx context.Context, path string) ([]DiagnosticInfo, error)
	Hover(ctx context.Context, path string, line, col int) (*HoverInfo, error)
	Definition(ctx context.Context, path string, line, col int) ([]LocationInfo, error)
	TypeDefinition(ctx context.Context, path string, line, col int) ([]LocationInfo, error)
	References(ctx context.Context, path string, line, col int, includeDecl bool) ([]LocationInfo, error)
	Implementations(ctx context.Context, path string, line, col int) ([]LocationInfo, error)
	DocumentSymbols(ctx context.Context, path string) ([]SymbolInfo, error)
	WorkspaceSymbols(ctx context.Context, query string) ([]SymbolEntry, error)
	FormatFile(ctx context.Context, path string) (*EditResult, error)
	RenameSymbol(ctx context.Context, path string, line, col int, newName string) ([]string, error)
	CodeActions(ctx context.Context, path string, line, col, endLine, endCol int) ([]CodeActionInfo, error)

	ToggleBreakpoint(ctx context.Context, path string, line int, condition, source string) (added bool, err error)
	ListBreakpoints(ctx context.Context) ([]Breakpoint, error)

	DebugLaunch(ctx context.Context, cfg dap.LaunchConfig) (*dap.Snapshot, error)
	DebugState(ctx context.Context) (*dap.Snapshot, error)
	DebugControl(ctx context.Context, action string) (*dap.Snapshot, error)
	DebugEval(ctx context.Context, expr string, frameID int) (*EvalResult, error)
	DebugSelectFrame(ctx context.Context, frameID int) (*dap.Snapshot, error)

	RunTests(ctx context.Context, req gotools.TestRequest) (*gotools.TestReport, error)
	RunProfile(ctx context.Context, req gotools.ProfileRequest) (*gotools.ProfileReport, error)
	RunGoCheck(ctx context.Context, kind, pkg, root string) (*GoCheckResult, error)

	WorkspaceSearch(ctx context.Context, req SearchRequest) ([]SearchMatch, error)
	GitStatus(ctx context.Context, root string) (*git.StatusSnapshot, error)
	GitStatusAll(ctx context.Context) ([]GitRootStatus, error)
	GitDiff(ctx context.Context, relPath string, staged bool, root string) (*git.FileDiffResult, error)
	GitLog(ctx context.Context, limit int, query, root string) ([]git.Commit, error)
	GitBlame(ctx context.Context, relPath, root string) ([]git.BlameLine, error)
	GitStage(ctx context.Context, paths []string, root string) error
	GitCommit(ctx context.Context, message, root string) error
	RequestMCPPermission(ctx context.Context, tool, risk, argsJSON string) error
	RecordMCPCall(ctx context.Context, rec MCPCallRecord) error
}

// CodeActionApplier is an optional extension interface implemented by Service
// backends that can apply LSP CodeActions directly (including server commands).
type CodeActionApplier interface {
	ApplyCodeAction(ctx context.Context, action CodeActionInfo) ([]string, error)
}

// HierarchyProvider is an optional extension interface implemented by Service
// backends that support LSP call hierarchy and type hierarchy queries.
type HierarchyProvider interface {
	CallHierarchy(ctx context.Context, path string, line, col int, direction string, maxDepth int) ([]HierarchyNode, error)
	TypeHierarchy(ctx context.Context, path string, line, col int, direction string, maxDepth int) ([]HierarchyNode, error)
}

// DebugAdvancedController is an optional extension interface implemented by Service
// backends that support live variable mutation, watch expressions, global
// breakpoint muting, and exception breakpoint filters.
type DebugAdvancedController interface {
	DebugSetVariable(ctx context.Context, parentRef int, name, value string) (dap.Variable, error)
	DebugWatches(ctx context.Context) ([]string, error)
	DebugSetWatches(ctx context.Context, exprs []string) (*dap.Snapshot, error)
	DebugSetBreakpointsMuted(ctx context.Context, muted bool) (*dap.Snapshot, error)
	DebugSetExceptionFilters(ctx context.Context, filters []string) (*dap.Snapshot, error)
}

// DebugM2Controller is an optional extension interface implemented by Service
// backends that support goroutine switching, full goroutine stack dumps, and
// local debuggable process discovery.
type DebugM2Controller interface {
	DebugSelectThread(ctx context.Context, threadID int) (*dap.Snapshot, error)
	DebugDumpGoroutines(ctx context.Context) (string, error)
	DiscoverDebugProcesses(ctx context.Context) ([]dap.ProcessInfo, error)
}

// DepsController is an optional extension interface implemented by Service
// backends that support build/dependency inspection, syncing, and vulnerability auditing.
type DepsController interface {
	DepsList(ctx context.Context, root string, includeUpdates bool) ([]*deps.DependencyGraph, error)
	DepsSync(ctx context.Context, root, providerID, actionID string) (string, error)
	DepsVulnCheck(ctx context.Context, root, providerID string) ([]deps.VulnAlert, error)
}

// GitBranchController is an optional extension interface implemented by Engine
// for branch/worktree/stash/push operations used by plugin task workflows.
type GitBranchController interface {
	GitCreateBranch(ctx context.Context, name, base string, checkout bool, root string) error
	GitCreateWorktree(ctx context.Context, opts git.CreateWorktreeOptions, root string) (string, error)
	GitPushBranch(ctx context.Context, branch, root string) error
	GitStashSave(ctx context.Context, message string, includeUntracked bool, root string) error
}

// GitStagePlanService is an optional extension interface implemented by Engine,
// IPC proxies, and gateway routers for server-owned, caller-bound, one-shot
// GitStagePlan handles across approval and service boundaries.
type GitStagePlanService interface {
	PrepareGitStageHandle(ctx context.Context, paths []string, root string) (*GitStagePlanHandle, error)
	VerifyGitStageHandle(ctx context.Context, handleID string) error
	ExecuteGitStageHandle(ctx context.Context, handleID string) error
}
