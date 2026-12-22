package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gode/internal/buildinfo"
	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/gotools"
	"gode/internal/pr"
	"gode/pkg/godeplugin"
)

// PluginToolProvider dynamically supplies MCP tools exposed by installed Gode plugins.
type PluginToolProvider interface {
	ListAllMCPTools(ctx context.Context) []godeplugin.MCPToolDef
	CallPluginMCPTool(ctx context.Context, toolName string, rawArgs json.RawMessage) (godeplugin.MCPToolCallResult, error)
}

// ServerOptions configures an MCP server's caller identity, permission policy,
// and optional multi-window registry for dynamic project routing.
type ServerOptions struct {
	ReviewSource           string             // optional native client identifier for the review queue only
	Source                 string             // "external", "builtin", "builtin-claude", "builtin-acp", etc.
	SkipExternalPermission bool               // true only for authenticated internal Gode AI sidebar callers
	Windows                *WindowRegistry    // when non-nil, registers workspace_windows & workspace_select
	SessionRouter          *RoutingService    // session-scoped multi-window router for workspace_select
	PluginTools            PluginToolProvider // optional dynamic plugin MCP tool bridge
	PRProvider             pr.Provider        // optional override for PR MCP tool testing
	PRRepoRef              *pr.RepoRef        // optional repo ref override for PR MCP tool testing
}

type policyWrappedService struct {
	engine.Service
	reviewSource           string
	source                 string
	skipExternalPermission bool
}

func unwrapService(svc engine.Service) engine.Service {
	if pw, ok := svc.(*policyWrappedService); ok {
		return pw.Service
	}
	return svc
}

func serviceCallPolicy(svc engine.Service) (source string, skipExternalPerm bool) {
	if pw, ok := svc.(*policyWrappedService); ok {
		src := strings.TrimSpace(pw.source)
		if src == "" {
			src = "external"
		}
		return src, pw.skipExternalPermission
	}
	return "external", false
}

// New builds an MCP Server wired to an engine.Service (either local headless
// engine or an IPC proxy connected to a running MyGo GUI window).
func New(svc engine.Service) *mcp.Server {
	return NewWithOptions(svc, ServerOptions{Source: "external"})
}

// NewWithOptions builds an MCP Server with explicit caller policy and optional
// multi-window routing tools (workspace_windows, workspace_select).
func NewWithOptions(svc engine.Service, opts ServerOptions) *mcp.Server {
	src := strings.TrimSpace(opts.Source)
	if src == "" {
		src = "external"
	}
	wrapped := &policyWrappedService{
		Service:                svc,
		reviewSource:           opts.ReviewSource,
		source:                 src,
		skipExternalPermission: opts.SkipExternalPermission,
	}
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "gode",
		Version: buildinfo.Current().Version,
	}, nil)

	registerWorkspaceTools(srv, wrapped)
	registerPlanTools(srv, wrapped)
	if opts.Windows != nil {
		registerMultiWindowTools(srv, wrapped, opts.Windows, opts.SessionRouter)
	}
	registerLSPTools(srv, wrapped)
	registerDebugTools(srv, wrapped)
	registerGoTools(srv, wrapped)
	registerDepsTools(srv, wrapped)
	registerGitTools(srv, wrapped)
	registerPRTools(srv, wrapped, opts.PRProvider, opts.PRRepoRef)
	if opts.PluginTools != nil {
		registerPluginTools(srv, wrapped, opts.PluginTools)
	}
	return srv
}

// ensureToolDeferredMeta defaults MCP tools to deferred loading behind Claude's
// ToolSearch (`_meta["anthropic/alwaysLoad"] = false`) unless a tool explicitly
// opts in (such as `update_plan`), so enabling server-level `alwaysLoad: true`
// keeps only lightweight core tools in the Turn-1 prompt without token bloat.
func ensureToolDeferredMeta(tool *mcp.Tool) {
	if tool == nil {
		return
	}
	if tool.Meta == nil {
		tool.Meta = mcp.Meta{}
	}
	if _, ok := tool.Meta["anthropic/alwaysLoad"]; !ok {
		tool.Meta["anthropic/alwaysLoad"] = false
	}
}

// addPreparedGuardedTool registers an MCP tool that validates and prepares an
// immutable execution plan BEFORE requesting Passenger permission (so invalid
// inputs, missing destructive sources, or occupied destinations fail fast
// without prompting) and consumes that exact frozen plan after permission is
// granted.
func addPreparedGuardedTool[In any, Plan any](
	srv *mcp.Server,
	svc engine.Service,
	tool *mcp.Tool,
	risk string, // "", "write", "debug", "exec"
	prepare func(ctx context.Context, args In) (Plan, error),
	exec func(ctx context.Context, args In, plan Plan) (*mcp.CallToolResult, error),
) {
	ensureToolDeferredMeta(tool)
	source, skipExternalPerm := serviceCallPolicy(svc)
	mcp.AddTool(srv, tool, func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, any, error) {
		start := time.Now()
		argsBytes, _ := json.Marshal(args)
		argsStr := string(argsBytes)
		if argsStr == "null" || argsStr == "{}" {
			argsStr = ""
		}

		if pw, ok := svc.(*policyWrappedService); ok {
			ctx = engine.WithReviewSource(ctx, pw.reviewSource)
		}

		plan, err := prepare(ctx, args)
		if err != nil {
			_ = svc.RecordMCPCall(context.Background(), engine.MCPCallRecord{
				Tool:       tool.Name,
				Args:       argsStr,
				DurationMs: time.Since(start).Milliseconds(),
				Status:     "error",
				Source:     source,
				Error:      err.Error(),
			})
			return errResult(err), nil, nil
		}

		if risk != "" && !skipExternalPerm {
			if err := svc.RequestMCPPermission(ctx, tool.Name, risk, argsStr); err != nil {
				status := "error"
				if strings.Contains(err.Error(), "denied") {
					status = "denied"
				}
				_ = svc.RecordMCPCall(context.Background(), engine.MCPCallRecord{
					Tool:       tool.Name,
					Args:       argsStr,
					DurationMs: time.Since(start).Milliseconds(),
					Status:     status,
					Source:     source,
					Error:      err.Error(),
				})
				return errResult(err), nil, nil
			}
		}

		res, err := exec(ctx, args, plan)
		rec := engine.MCPCallRecord{
			Tool:       tool.Name,
			Args:       argsStr,
			DurationMs: time.Since(start).Milliseconds(),
			Status:     "ok",
			Source:     source,
		}
		if err != nil {
			rec.Status = "error"
			rec.Error = err.Error()
			_ = svc.RecordMCPCall(context.Background(), rec)
			return errResult(err), nil, nil
		}
		if res != nil && res.IsError {
			rec.Status = "error"
		}
		_ = svc.RecordMCPCall(context.Background(), rec)
		return res, nil, nil
	})
}

type verifiedWorkspaceFileService interface {
	CaptureFileSourcePrecondition(path string) (engine.FileSourcePrecondition, error)
	CaptureFileDestPrecondition(path string) (engine.FileDestPrecondition, error)
	CreateWorkspaceFileVerified(ctx context.Context, relPath, content string, dest engine.FileDestPrecondition) (string, error)
	RenameWorkspacePathVerified(ctx context.Context, oldRel, newRel string, src engine.FileSourcePrecondition, dest engine.FileDestPrecondition) (string, error)
	DeleteWorkspacePathVerified(ctx context.Context, relPath string, src engine.FileSourcePrecondition) error
}

type preparedWorkspaceFilePlan struct {
	vf          verifiedWorkspaceFileService
	router      *RoutingService
	routeEpoch  uint64
	pinnedHint  string
	srcPrecond  engine.FileSourcePrecondition
	hasSrc      bool
	destPrecond engine.FileDestPrecondition
	hasDest     bool
}

func resolveVerifiedWorkspaceFilePlan(svc engine.Service, paths ...string) (preparedWorkspaceFilePlan, error) {
	rawSvc := unwrapService(svc)
	if vf, ok := rawSvc.(verifiedWorkspaceFileService); ok {
		return preparedWorkspaceFilePlan{vf: vf}, nil
	}
	if rs, ok := rawSvc.(*RoutingService); ok {
		eng, err := rs.resolvePath(paths...)
		if err != nil {
			return preparedWorkspaceFilePlan{}, err
		}
		rs.mu.RLock()
		epoch := rs.routeEpoch.Load()
		hint := rs.pinnedHint
		rs.mu.RUnlock()
		return preparedWorkspaceFilePlan{
			vf:         eng,
			router:     rs,
			routeEpoch: epoch,
			pinnedHint: hint,
		}, nil
	}
	return preparedWorkspaceFilePlan{}, nil
}

func (p preparedWorkspaceFilePlan) verifyRouterStable() error {
	if p.router == nil {
		return nil
	}
	p.router.mu.RLock()
	drifted := p.router.routeEpoch.Load() != p.routeEpoch || p.router.pinnedHint != p.pinnedHint
	p.router.mu.RUnlock()
	if drifted {
		return fmt.Errorf("target workspace window routing changed while waiting for MCP permission")
	}
	return nil
}

// addGuardedTool registers an MCP tool wrapped with Passenger permission brokering
// (when risk != "" and caller is external) and live MCP Activity Log recording.
func addGuardedTool[In any](
	srv *mcp.Server,
	svc engine.Service,
	tool *mcp.Tool,
	risk string, // "", "write", "debug", "exec"
	fn func(ctx context.Context, args In) (*mcp.CallToolResult, error),
) {
	ensureToolDeferredMeta(tool)
	source, skipExternalPerm := serviceCallPolicy(svc)
	mcp.AddTool(srv, tool, func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, any, error) {
		start := time.Now()
		argsBytes, _ := json.Marshal(args)
		argsStr := string(argsBytes)
		if argsStr == "null" || argsStr == "{}" {
			argsStr = ""
		}

		if risk != "" && !skipExternalPerm {
			if err := svc.RequestMCPPermission(ctx, tool.Name, risk, argsStr); err != nil {
				status := "error"
				if strings.Contains(err.Error(), "denied") {
					status = "denied"
				}
				_ = svc.RecordMCPCall(context.Background(), engine.MCPCallRecord{
					Tool:       tool.Name,
					Args:       argsStr,
					DurationMs: time.Since(start).Milliseconds(),
					Status:     status,
					Source:     source,
					Error:      err.Error(),
				})
				return errResult(err), nil, nil
			}
		}

		if pw, ok := svc.(*policyWrappedService); ok {
			ctx = engine.WithReviewSource(ctx, pw.reviewSource)
		}
		res, err := fn(ctx, args)
		rec := engine.MCPCallRecord{
			Tool:       tool.Name,
			Args:       argsStr,
			DurationMs: time.Since(start).Milliseconds(),
			Status:     "ok",
			Source:     source,
		}
		if err != nil {
			rec.Status = "error"
			rec.Error = err.Error()
			_ = svc.RecordMCPCall(context.Background(), rec)
			return errResult(err), nil, nil
		}
		if res != nil && res.IsError {
			rec.Status = "error"
		}
		_ = svc.RecordMCPCall(context.Background(), rec)
		return res, nil, nil
	})
}

func registerWorkspaceTools(srv *mcp.Server, svc engine.Service) {
	type emptyArgs struct{}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "workspace_roots",
		Description: "List all project root directories mounted in the current IDE window (primary root plus any attached multi-root workspace folders). In multi-root mode, workspace-relative paths use '<rootName>/<relPath>' or absolute paths.",
	}, "", func(ctx context.Context, _ emptyArgs) (*mcp.CallToolResult, error) {
		roots, err := svc.ListWorkspaceRoots(ctx)
		if err != nil {
			return nil, err
		}
		type rootItem struct {
			Name    string `json:"name"`
			Dir     string `json:"dir"`
			Primary bool   `json:"primary"`
		}
		items := make([]rootItem, 0, len(roots))
		primaryRoot := ""
		for i, r := range roots {
			if i == 0 {
				primaryRoot = r.Dir
			}
			items = append(items, rootItem{
				Name:    r.Name,
				Dir:     r.Dir,
				Primary: i == 0,
			})
		}
		return jsonResult(map[string]any{
			"multi_root":   len(roots) > 1,
			"primary_root": primaryRoot,
			"roots":        items,
		}), nil
	})

	type listFilesArgs struct {
		Pattern string `json:"pattern,omitempty" jsonschema:"optional case-insensitive substring filter on relative path"`
		Root    string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path to list files from a single attached project"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "workspace_files",
		Description: "List files across all mounted workspace roots with modified status and LSP diagnostic counts. In multi-root mode rel_path is prefixed with '<rootName>/'.",
	}, "", func(ctx context.Context, args listFilesArgs) (*mcp.CallToolResult, error) {
		var targetRoot *engine.WorkspaceRoot
		if strings.TrimSpace(args.Root) != "" {
			r, err := matchWorkspaceRoot(ctx, svc, args.Root)
			if err != nil {
				return nil, err
			}
			targetRoot = &r
		}
		files, err := svc.ListFiles(ctx, args.Pattern)
		if err != nil {
			return nil, err
		}
		if targetRoot != nil {
			filtered := make([]engine.FileEntry, 0, len(files))
			for _, f := range files {
				if absPathInDir(targetRoot.Dir, f.AbsPath) {
					filtered = append(filtered, f)
				}
			}
			files = filtered
		}
		return jsonResult(files), nil
	})

	type searchArgs struct {
		Query            string `json:"query" jsonschema:"text or regular expression to search for across workspace files"`
		Root             string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path to restrict search to one attached project"`
		FileMask         string `json:"file_mask,omitempty" jsonschema:"optional glob mask such as '*.go'"`
		PathGlob         string `json:"path_glob,omitempty" jsonschema:"optional comma-separated path globs such as '*.go,internal/**/*.go'"`
		CaseSensitive    bool   `json:"case_sensitive,omitempty" jsonschema:"match exact letter casing"`
		Regex            bool   `json:"regex,omitempty" jsonschema:"interpret query as a Go regular expression"`
		WholeWord        bool   `json:"whole_word,omitempty" jsonschema:"match whole identifier/word boundaries only"`
		RespectGitIgnore *bool  `json:"respect_gitignore,omitempty" jsonschema:"respect .gitignore rules (default true)"`
		MaxResults       int    `json:"max_results,omitempty" jsonschema:"maximum matches to return (default 2000)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "workspace_search",
		Description: "Full-text or regex search across all mounted workspace roots (including live unsaved GUI editor buffers, respecting each root's .gitignore) with surrounding preview lines.",
	}, "", func(ctx context.Context, args searchArgs) (*mcp.CallToolResult, error) {
		matches, err := svc.WorkspaceSearch(ctx, engine.SearchRequest{
			Query:            args.Query,
			Root:             args.Root,
			FileMask:         args.FileMask,
			PathGlob:         args.PathGlob,
			CaseSensitive:    args.CaseSensitive,
			Regex:            args.Regex,
			WholeWord:        args.WholeWord,
			RespectGitIgnore: args.RespectGitIgnore,
			MaxResults:       args.MaxResults,
		})
		if err != nil {
			return nil, err
		}
		return jsonResult(matches), nil
	})

	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "editor_context",
		Description: "Get the current IDE state: primary root_dir, all mounted multi-root folders (roots/multi_root), active file, cursor position, open buffers, LSP status, and breakpoints.",
	}, "", func(ctx context.Context, _ emptyArgs) (*mcp.CallToolResult, error) {
		ac, err := svc.ActiveContext(ctx)
		if err != nil {
			return nil, err
		}
		return jsonResult(ac), nil
	})

	type openArgs struct {
		Path string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		Line int    `json:"line,omitempty" jsonschema:"1-based line number to navigate to"`
		Col  int    `json:"col,omitempty" jsonschema:"1-based column number to navigate to"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "editor_open",
		Description: "Open a file from any mounted workspace root in the IDE (and jump the GUI editor viewport to line/col if GUI is running).",
	}, "", func(ctx context.Context, args openArgs) (*mcp.CallToolResult, error) {
		res, err := svc.OpenFile(ctx, args.Path, args.Line, args.Col)
		if err != nil {
			return nil, err
		}
		label := fmt.Sprintf("Opened %s (%d lines, modified=%v)", res.RelPath, res.LineCount, res.Modified)
		if res.EditorSnapshot {
			label += " (committed snapshot, plugin editor active)"
		}
		return textResult(label), nil
	})

	type readArgs struct {
		Path      string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		StartLine int    `json:"start_line,omitempty" jsonschema:"optional 1-based start line"`
		EndLine   int    `json:"end_line,omitempty" jsonschema:"optional 1-based inclusive end line"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "editor_read",
		Description: "Read a live text buffer with line numbers. Files owned by plugin editors return the last committed snapshot.",
	}, "", func(ctx context.Context, args readArgs) (*mcp.CallToolResult, error) {
		res, err := svc.ReadFile(ctx, args.Path, args.StartLine, args.EndLine)
		if err != nil {
			return nil, err
		}
		start := args.StartLine
		if start < 1 {
			start = 1
		}
		lines := strings.Split(res.Content, "\n")
		var sb strings.Builder
		fmt.Fprintf(&sb, "// %s (lines=%d, modified=%v, version=%d)\n", res.RelPath, res.LineCount, res.Modified, res.Version)
		if res.EditorSnapshot {
			sb.WriteString("// Committed snapshot, plugin editor active. Unsaved plugin edits are excluded.\n")
		}
		for i, line := range lines {
			fmt.Fprintf(&sb, "%4d | %s\n", start+i, line)
		}
		return textResult(sb.String()), nil
	})

	type editArgs struct {
		Path     string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		OldText  string `json:"old_text,omitempty" jsonschema:"exact substring to replace (required unless full_file=true)"`
		NewText  string `json:"new_text" jsonschema:"replacement text"`
		FullFile bool   `json:"full_file,omitempty" jsonschema:"replace the entire buffer with new_text"`
		Save     bool   `json:"save,omitempty" jsonschema:"also write the modified buffer to disk immediately"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "editor_edit",
		Description: "Edit a file's live editor buffer in any mounted workspace root (visible immediately in GUI and Diff view) and sync changes to its language server.",
	}, "write", func(ctx context.Context, args editArgs) (*mcp.CallToolResult, error) {
		res, err := svc.EditFile(ctx, engine.EditRequest{
			Path:     args.Path,
			OldText:  args.OldText,
			NewText:  args.NewText,
			FullFile: args.FullFile,
			Save:     args.Save,
		})
		if err != nil {
			return nil, err
		}
		return jsonResult(res), nil
	})

	type saveArgs struct {
		Path string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "editor_save",
		Description: "Save a modified editor buffer to disk and notify its language server.",
	}, "write", func(ctx context.Context, args saveArgs) (*mcp.CallToolResult, error) {
		if err := svc.SaveFile(ctx, args.Path); err != nil {
			return nil, err
		}
		return textResult("Saved " + args.Path), nil
	})
}

func registerLSPTools(srv *mcp.Server, svc engine.Service) {
	type diagArgs struct {
		Path string `json:"path,omitempty" jsonschema:"optional file path ('<rootName>/<relPath>' or absolute); omit for all workspace diagnostics"`
		Root string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path to filter workspace-wide diagnostics when path is omitted"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_diagnostics",
		Description: "Get live compiler errors and analyzer warnings from per-root language servers for a file, a specific workspace root, or the entire multi-root workspace.",
	}, "", func(ctx context.Context, args diagArgs) (*mcp.CallToolResult, error) {
		var targetRoot *engine.WorkspaceRoot
		if strings.TrimSpace(args.Path) == "" && strings.TrimSpace(args.Root) != "" {
			r, err := matchWorkspaceRoot(ctx, svc, args.Root)
			if err != nil {
				return nil, err
			}
			targetRoot = &r
		}
		diags, err := svc.Diagnostics(ctx, args.Path)
		if err != nil {
			return nil, err
		}
		if targetRoot != nil {
			filtered := make([]engine.DiagnosticInfo, 0, len(diags))
			for _, d := range diags {
				if absPathInDir(targetRoot.Dir, d.Path) {
					filtered = append(filtered, d)
				}
			}
			diags = filtered
		}
		if len(diags) == 0 {
			return textResult("No diagnostics."), nil
		}
		return jsonResult(diags), nil
	})

	type posArgs struct {
		Path string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		Line int    `json:"line" jsonschema:"1-based line number"`
		Col  int    `json:"col" jsonschema:"1-based column number"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_hover",
		Description: "Get Go type signature and documentation at file:line:col via gopls.",
	}, "", func(ctx context.Context, args posArgs) (*mcp.CallToolResult, error) {
		h, err := svc.Hover(ctx, args.Path, args.Line, args.Col)
		if err != nil {
			return nil, err
		}
		if h == nil || h.Text == "" {
			return textResult("No hover info at this position."), nil
		}
		return textResult(h.Text), nil
	})

	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_definition",
		Description: "Jump to symbol definition at file:line:col via gopls.",
	}, "", func(ctx context.Context, args posArgs) (*mcp.CallToolResult, error) {
		locs, err := svc.Definition(ctx, args.Path, args.Line, args.Col)
		if err != nil {
			return nil, err
		}
		return jsonResult(locs), nil
	})

	type refsArgs struct {
		Path        string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		Line        int    `json:"line" jsonschema:"1-based line number"`
		Col         int    `json:"col" jsonschema:"1-based column number"`
		IncludeDecl bool   `json:"include_declaration,omitempty" jsonschema:"include the symbol declaration in results"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_references",
		Description: "Find all references to the symbol at file:line:col via gopls.",
	}, "", func(ctx context.Context, args refsArgs) (*mcp.CallToolResult, error) {
		locs, err := svc.References(ctx, args.Path, args.Line, args.Col, args.IncludeDecl)
		if err != nil {
			return nil, err
		}
		return jsonResult(locs), nil
	})

	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_implementations",
		Description: "Find concrete implementations of a Go interface (or interfaces implemented by a type) at file:line:col via gopls.",
	}, "", func(ctx context.Context, args posArgs) (*mcp.CallToolResult, error) {
		locs, err := svc.Implementations(ctx, args.Path, args.Line, args.Col)
		if err != nil {
			return nil, err
		}
		return jsonResult(locs), nil
	})

	type pathArgs struct {
		Path string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_symbols",
		Description: "List functions, methods, structs, interfaces, and fields declared in a file via gopls.",
	}, "", func(ctx context.Context, args pathArgs) (*mcp.CallToolResult, error) {
		syms, err := svc.DocumentSymbols(ctx, args.Path)
		if err != nil {
			return nil, err
		}
		return jsonResult(syms), nil
	})

	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_format",
		Description: "Format a Go buffer via gopls.",
	}, "write", func(ctx context.Context, args pathArgs) (*mcp.CallToolResult, error) {
		res, err := svc.FormatFile(ctx, args.Path)
		if err != nil {
			return nil, err
		}
		return jsonResult(res), nil
	})

	type callHierarchyArgs struct {
		Path      string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		Line      int    `json:"line" jsonschema:"1-based line number"`
		Col       int    `json:"col" jsonschema:"1-based column number"`
		Direction string `json:"direction,omitempty" jsonschema:"hierarchy direction: 'incoming' (default, callers) or 'outgoing' (callees)"`
		MaxDepth  int    `json:"max_depth,omitempty" jsonschema:"maximum recursive expansion depth (default 2, max 5)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_call_hierarchy",
		Description: "Query the LSP call hierarchy (incoming callers or outgoing callees) at file:line:col up to max_depth levels.",
	}, "", func(ctx context.Context, args callHierarchyArgs) (*mcp.CallToolResult, error) {
		hp, ok := unwrapService(svc).(engine.HierarchyProvider)
		if !ok {
			return nil, fmt.Errorf("call hierarchy not supported by backend service")
		}
		dir := strings.ToLower(strings.TrimSpace(args.Direction))
		if dir == "" {
			dir = "incoming"
		}
		if dir != "incoming" && dir != "outgoing" {
			return nil, fmt.Errorf("invalid call hierarchy direction %q (expected \"incoming\" or \"outgoing\")", args.Direction)
		}
		maxDepth := args.MaxDepth
		if maxDepth <= 0 {
			maxDepth = 2
		}
		nodes, err := hp.CallHierarchy(ctx, args.Path, args.Line, args.Col, dir, maxDepth)
		if err != nil {
			return nil, err
		}
		if nodes == nil {
			nodes = []engine.HierarchyNode{}
		}
		return jsonResult(nodes), nil
	})

	type typeHierarchyArgs struct {
		Path      string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		Line      int    `json:"line" jsonschema:"1-based line number"`
		Col       int    `json:"col" jsonschema:"1-based column number"`
		Direction string `json:"direction,omitempty" jsonschema:"hierarchy direction: 'supertypes' (default) or 'subtypes'"`
		MaxDepth  int    `json:"max_depth,omitempty" jsonschema:"maximum recursive expansion depth (default 2, max 5)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_type_hierarchy",
		Description: "Query the LSP type hierarchy (supertypes or subtypes) at file:line:col up to max_depth levels.",
	}, "", func(ctx context.Context, args typeHierarchyArgs) (*mcp.CallToolResult, error) {
		hp, ok := unwrapService(svc).(engine.HierarchyProvider)
		if !ok {
			return nil, fmt.Errorf("type hierarchy not supported by backend service")
		}
		dir := strings.ToLower(strings.TrimSpace(args.Direction))
		if dir == "" {
			dir = "supertypes"
		}
		if dir != "supertypes" && dir != "subtypes" {
			return nil, fmt.Errorf("invalid type hierarchy direction %q (expected \"supertypes\" or \"subtypes\")", args.Direction)
		}
		maxDepth := args.MaxDepth
		if maxDepth <= 0 {
			maxDepth = 2
		}
		nodes, err := hp.TypeHierarchy(ctx, args.Path, args.Line, args.Col, dir, maxDepth)
		if err != nil {
			return nil, err
		}
		if nodes == nil {
			nodes = []engine.HierarchyNode{}
		}
		return jsonResult(nodes), nil
	})
}

func registerDebugTools(srv *mcp.Server, svc engine.Service) {
	type bpArgs struct {
		Path         string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		Line         int    `json:"line" jsonschema:"1-based line number"`
		Condition    string `json:"condition,omitempty" jsonschema:"optional breakpoint condition expression"`
		HitCondition string `json:"hit_condition,omitempty" jsonschema:"optional hit count condition (e.g. '== 3' or '>= 5')"`
		LogMessage   string `json:"log_message,omitempty" jsonschema:"optional logpoint message template (logs without pausing when non-empty)"`
		Enabled      *bool  `json:"enabled,omitempty" jsonschema:"optional enabled flag for the breakpoint (defaults to true)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_toggle_breakpoint",
		Description: "Toggle a shared breakpoint at file:line (shown immediately in the GUI gutter with an AI badge), with optional condition, hit_condition, log_message (logpoint), and enabled state.",
	}, "debug", func(ctx context.Context, args bpArgs) (*mcp.CallToolResult, error) {
		added, err := svc.ToggleBreakpoint(ctx, args.Path, args.Line, args.Condition, "ai")
		if err != nil {
			return nil, err
		}
		if added && (strings.TrimSpace(args.HitCondition) != "" || strings.TrimSpace(args.LogMessage) != "" || args.Enabled != nil) {
			type breakpointSpecUpdater interface {
				UpdateBreakpointSpec(path string, line int, enabled *bool, condition, hitCondition, logMessage string) error
			}
			updater, ok := unwrapService(svc).(breakpointSpecUpdater)
			if !ok {
				return nil, fmt.Errorf("breakpoint hit_condition/log_message/enabled updates not supported by backend service")
			}
			if err := updater.UpdateBreakpointSpec(args.Path, args.Line, args.Enabled, args.Condition, args.HitCondition, args.LogMessage); err != nil {
				return nil, err
			}
		}
		action := "removed"
		if added {
			action = "added"
		}
		return textResult(fmt.Sprintf("Breakpoint %s at %s:%d", action, args.Path, args.Line)), nil
	})

	type emptyArgs struct{}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_list_breakpoints",
		Description: "List all active breakpoints across the workspace (both user-set and AI-set).",
	}, "", func(ctx context.Context, _ emptyArgs) (*mcp.CallToolResult, error) {
		bps, err := svc.ListBreakpoints(ctx)
		if err != nil {
			return nil, err
		}
		return jsonResult(bps), nil
	})

	type launchArgs struct {
		Root        string   `json:"root,omitempty" jsonschema:"optional workspace root name or directory path (multi-root; auto-inferred if program starts with '<rootName>/')"`
		WorkDir     string   `json:"work_dir,omitempty" jsonschema:"optional working directory override (workspace root alias, virtual relative path, or absolute path)"`
		Mode        string   `json:"mode,omitempty" jsonschema:"'debug' (default) to debug a main package, or 'test' to debug go tests"`
		Program     string   `json:"program,omitempty" jsonschema:"package directory to debug, e.g. '.', './cmd/server', or './<rootName>/cmd/server'"`
		Args        []string `json:"args,omitempty" jsonschema:"optional program or test arguments (e.g. ['-test.run', '^TestFoo$'])"`
		StopOnEntry bool     `json:"stop_on_entry,omitempty" jsonschema:"pause immediately on program entry"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_launch",
		Description: "Launch a Go program or test in any mounted workspace root under Delve DAP using all shared user & AI breakpoints. Synchronizes paused execution line, stack, and variables live with the GUI.",
	}, "debug", func(ctx context.Context, args launchArgs) (*mcp.CallToolResult, error) {
		workDir := strings.TrimSpace(args.WorkDir)
		if workDir == "" {
			workDir = strings.TrimSpace(args.Root)
		}
		snap, err := svc.DebugLaunch(ctx, dap.LaunchConfig{
			Mode:        args.Mode,
			Program:     args.Program,
			WorkDir:     workDir,
			Args:        args.Args,
			StopOnEntry: args.StopOnEntry,
		})
		if err != nil {
			return nil, err
		}
		return jsonResult(snap), nil
	})

	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_state",
		Description: "Inspect the shared Delve debug session: state (idle/running/paused/exited), current paused file:line, goroutines, call stack, local variables, and console output.",
	}, "", func(ctx context.Context, _ emptyArgs) (*mcp.CallToolResult, error) {
		snap, err := svc.DebugState(ctx)
		if err != nil {
			return nil, err
		}
		return jsonResult(snap), nil
	})

	type controlArgs struct {
		Action string `json:"action" jsonschema:"one of: continue, step_over, step_in, step_out, pause, stop"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_control",
		Description: "Control execution of the active shared Delve debug session (continue, step_over, step_in, step_out, pause, stop).",
	}, "debug", func(ctx context.Context, args controlArgs) (*mcp.CallToolResult, error) {
		snap, err := svc.DebugControl(ctx, args.Action)
		if err != nil {
			return nil, err
		}
		return jsonResult(snap), nil
	})

	type evalArgs struct {
		Expression string `json:"expression" jsonschema:"Go expression to evaluate in the paused stack frame"`
		FrameID    int    `json:"frame_id,omitempty" jsonschema:"optional stack frame ID (defaults to top frame)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_eval",
		Description: "Evaluate a Go expression in the current paused Delve stack frame.",
	}, "debug", func(ctx context.Context, args evalArgs) (*mcp.CallToolResult, error) {
		res, err := svc.DebugEval(ctx, args.Expression, args.FrameID)
		if err != nil {
			return nil, err
		}
		return jsonResult(res), nil
	})

	type frameArgs struct {
		FrameID int `json:"frame_id" jsonschema:"stack frame ID from debug_state"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_select_frame",
		Description: "Switch the inspected stack frame in the shared debugger, loading its local variables and navigating the GUI to that frame.",
	}, "", func(ctx context.Context, args frameArgs) (*mcp.CallToolResult, error) {
		snap, err := svc.DebugSelectFrame(ctx, args.FrameID)
		if err != nil {
			return nil, err
		}
		return jsonResult(snap), nil
	})

	type setVarArgs struct {
		ParentRef int    `json:"parent_ref" jsonschema:"parent variables_reference container ID from debug_state (e.g. a variable's parent_ref or an expanded container variables_reference)"`
		Name      string `json:"name" jsonschema:"variable name to update inside parent_ref"`
		Value     string `json:"value" jsonschema:"new Go value expression to assign"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_set_variable",
		Description: "Mutate a variable's value in the current paused Delve debug session via DAP setVariable.",
	}, "debug", func(ctx context.Context, args setVarArgs) (*mcp.CallToolResult, error) {
		ctrl, ok := unwrapService(svc).(engine.DebugAdvancedController)
		if !ok {
			return nil, fmt.Errorf("debug variable mutation not supported by backend service")
		}
		if args.ParentRef <= 0 {
			return nil, fmt.Errorf("parent_ref must be > 0")
		}
		if strings.TrimSpace(args.Name) == "" {
			return nil, fmt.Errorf("variable name is required")
		}
		updated, err := ctrl.DebugSetVariable(ctx, args.ParentRef, args.Name, args.Value)
		if err != nil {
			return nil, err
		}
		return jsonResult(updated), nil
	})

	type watchArgs struct {
		Action      string   `json:"action" jsonschema:"watch action: 'list', 'add', 'remove', or 'set'"`
		Expression  string   `json:"expression,omitempty" jsonschema:"watch expression to add or remove"`
		Expressions []string `json:"expressions,omitempty" jsonschema:"full replacement list of watch expressions for action='set'"`
		Index       *int     `json:"index,omitempty" jsonschema:"0-based watch index to remove for action='remove'"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_watch",
		Description: "Manage debugger watch expressions (list, add, remove, or set) synchronized with the active Delve session and GUI.",
	}, "debug", func(ctx context.Context, args watchArgs) (*mcp.CallToolResult, error) {
		ctrl, ok := unwrapService(svc).(engine.DebugAdvancedController)
		if !ok {
			return nil, fmt.Errorf("debug watches not supported by backend service")
		}
		action := strings.ToLower(strings.TrimSpace(args.Action))
		switch action {
		case "list":
			exprs, err := ctrl.DebugWatches(ctx)
			if err != nil {
				return nil, err
			}
			snap, err := svc.DebugState(ctx)
			if err != nil {
				return nil, err
			}
			if exprs == nil {
				exprs = []string{}
			}
			var watches []dap.Variable
			if snap != nil {
				watches = snap.Watches
			}
			if watches == nil {
				watches = []dap.Variable{}
			}
			return jsonResult(map[string]any{
				"expressions": exprs,
				"watches":     watches,
			}), nil
		case "set":
			snap, err := ctrl.DebugSetWatches(ctx, args.Expressions)
			if err != nil {
				return nil, err
			}
			return jsonResult(snap), nil
		case "add":
			expr := strings.TrimSpace(args.Expression)
			if expr == "" {
				return nil, fmt.Errorf("expression is required for action \"add\"")
			}
			current, err := ctrl.DebugWatches(ctx)
			if err != nil {
				return nil, err
			}
			next := append(append([]string(nil), current...), expr)
			snap, err := ctrl.DebugSetWatches(ctx, next)
			if err != nil {
				return nil, err
			}
			return jsonResult(snap), nil
		case "remove":
			current, err := ctrl.DebugWatches(ctx)
			if err != nil {
				return nil, err
			}
			var next []string
			if args.Index != nil && *args.Index >= 0 {
				idx := *args.Index
				if len(current) == 0 {
					return nil, fmt.Errorf("watch index %d out of range (no watches configured)", idx)
				}
				if idx >= len(current) {
					return nil, fmt.Errorf("watch index %d out of range (0..%d)", idx, len(current)-1)
				}
				next = make([]string, 0, len(current)-1)
				next = append(next, current[:idx]...)
				next = append(next, current[idx+1:]...)
			} else {
				expr := strings.TrimSpace(args.Expression)
				if expr == "" {
					return nil, fmt.Errorf("remove requires index (>= 0) or expression")
				}
				found := false
				next = make([]string, 0, len(current))
				for _, existing := range current {
					if !found && strings.TrimSpace(existing) == expr {
						found = true
						continue
					}
					next = append(next, existing)
				}
				if !found {
					return nil, fmt.Errorf("watch expression %q not found", expr)
				}
			}
			snap, err := ctrl.DebugSetWatches(ctx, next)
			if err != nil {
				return nil, err
			}
			return jsonResult(snap), nil
		default:
			return nil, fmt.Errorf("unknown debug_watch action %q (expected list, add, remove, or set)", args.Action)
		}
	})

	type attachArgs struct {
		Root                 string            `json:"root,omitempty" jsonschema:"optional workspace root name or directory path (multi-root)"`
		WorkDir              string            `json:"work_dir,omitempty" jsonschema:"optional working directory override (workspace root alias, virtual relative path, or absolute path)"`
		Mode                 string            `json:"mode,omitempty" jsonschema:"'attach' (default) to attach to a local process by process_id, or 'remote' to connect to a headless Delve DAP server at remote_addr"`
		ProcessID            int               `json:"process_id,omitempty" jsonschema:"local target process ID to attach to (use debug_processes to discover running processes)"`
		RemoteAddr           string            `json:"remote_addr,omitempty" jsonschema:"remote headless Delve DAP host:port address such as '127.0.0.1:2345' (used when mode='remote')"`
		SubstitutePath       []dap.PathMapping `json:"substitute_path,omitempty" jsonschema:"optional local<->remote source path mappings ([{from, to}]) for Delve DAP substitutePath"`
		HideSystemGoroutines *bool             `json:"hide_system_goroutines,omitempty" jsonschema:"hide Go runtime/system goroutines in the debugger (defaults to true)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_attach",
		Description: "Attach Delve DAP to a local running process (by process_id) or connect to a remote headless Delve server (mode='remote', remote_addr), using all shared user & AI breakpoints and synchronizing live state with the GUI.",
	}, "debug", func(ctx context.Context, args attachArgs) (*mcp.CallToolResult, error) {
		mode := strings.ToLower(strings.TrimSpace(args.Mode))
		remoteAddr := strings.TrimSpace(args.RemoteAddr)
		if mode == "" {
			if remoteAddr != "" && args.ProcessID <= 0 {
				mode = "remote"
			} else {
				mode = "attach"
			}
		}
		if mode == "local" {
			mode = "attach"
		}
		workDir := strings.TrimSpace(args.WorkDir)
		if workDir == "" {
			workDir = strings.TrimSpace(args.Root)
		}
		cfg := dap.LaunchConfig{
			Mode:                 mode,
			WorkDir:              workDir,
			SubstitutePath:       args.SubstitutePath,
			HideSystemGoroutines: args.HideSystemGoroutines,
		}
		switch mode {
		case "attach":
			if args.ProcessID <= 0 {
				return nil, fmt.Errorf("local attach requires process_id > 0 (or set mode=\"remote\" with remote_addr)")
			}
			cfg.ProcessID = args.ProcessID
		case "remote":
			if remoteAddr == "" {
				return nil, fmt.Errorf("remote attach requires remote_addr (e.g. \"127.0.0.1:2345\")")
			}
			cfg.RemoteAddr = remoteAddr
		default:
			return nil, fmt.Errorf("invalid debug_attach mode %q (expected \"attach\" or \"remote\")", args.Mode)
		}
		snap, err := svc.DebugLaunch(ctx, cfg)
		if err != nil {
			return nil, err
		}
		return jsonResult(snap), nil
	})

	type selectThreadArgs struct {
		ThreadID int `json:"thread_id" jsonschema:"goroutine / DAP thread ID from debug_state"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_select_thread",
		Description: "Switch the active goroutine (DAP thread) in the shared Delve debug session, reloading its call stack and local variables and navigating the GUI to its top frame.",
	}, "debug", func(ctx context.Context, args selectThreadArgs) (*mcp.CallToolResult, error) {
		ctrl, ok := unwrapService(svc).(engine.DebugM2Controller)
		if !ok {
			return nil, fmt.Errorf("debug thread selection not supported by backend service")
		}
		if args.ThreadID <= 0 {
			return nil, fmt.Errorf("thread_id must be > 0")
		}
		snap, err := ctrl.DebugSelectThread(ctx, args.ThreadID)
		if err != nil {
			return nil, err
		}
		return jsonResult(snap), nil
	})

	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_goroutine_dump",
		Description: "Export a full stack trace dump for all goroutines in the active Delve debug session.",
	}, "", func(ctx context.Context, _ emptyArgs) (*mcp.CallToolResult, error) {
		ctrl, ok := unwrapService(svc).(engine.DebugM2Controller)
		if !ok {
			return nil, fmt.Errorf("debug goroutine dump not supported by backend service")
		}
		dump, err := ctrl.DebugDumpGoroutines(ctx)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(dump) == "" {
			return textResult("No goroutines."), nil
		}
		return textResult(dump), nil
	})

	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "debug_processes",
		Description: "List local running processes available for Delve attach, highlighting Go and current-workspace processes.",
	}, "", func(ctx context.Context, _ emptyArgs) (*mcp.CallToolResult, error) {
		ctrl, ok := unwrapService(svc).(engine.DebugM2Controller)
		if !ok {
			return nil, fmt.Errorf("debug process discovery not supported by backend service")
		}
		procs, err := ctrl.DiscoverDebugProcesses(ctx)
		if err != nil {
			return nil, err
		}
		if procs == nil {
			procs = []dap.ProcessInfo{}
		}
		return jsonResult(procs), nil
	})
}

func registerGoTools(srv *mcp.Server, svc engine.Service) {
	type testArgs struct {
		Root     string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path (multi-root; auto-inferred if package starts with '<rootName>/')"`
		Package  string `json:"package,omitempty" jsonschema:"Go package pattern (default './...'; supports './<rootName>/...' in multi-root mode)"`
		Run      string `json:"run,omitempty" jsonschema:"optional -run test name regex"`
		Race     bool   `json:"race,omitempty" jsonschema:"enable Go race detector (-race)"`
		Coverage bool   `json:"coverage,omitempty" jsonschema:"enable statement coverage profiling (-coverprofile) and return coverage_pct summary"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "go_test_run",
		Description: "Run `go test -json` in the primary or selected multi-root project and return structured pass/fail counts with concise failure logs and optional coverage summary (also updates the GUI Tests panel).",
	}, "exec", func(ctx context.Context, args testArgs) (*mcp.CallToolResult, error) {
		rep, err := svc.RunTests(ctx, gotools.TestRequest{
			Root:     args.Root,
			Package:  args.Package,
			Run:      args.Run,
			Race:     args.Race,
			Coverage: args.Coverage,
		})
		if err != nil {
			return nil, err
		}
		return jsonResult(rep), nil
	})

	type profileArgs struct {
		Root      string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path (multi-root; auto-inferred if package starts with '<rootName>/')"`
		Kind      string `json:"kind,omitempty" jsonschema:"'cpu' (default) or 'mem'"`
		Package   string `json:"package,omitempty" jsonschema:"Go package containing benchmarks (default '.')"`
		Bench     string `json:"bench,omitempty" jsonschema:"-bench regex (default '.')"`
		BenchTime string `json:"bench_time,omitempty" jsonschema:"benchmark duration, e.g. '500ms' or '2s'"`
		URL       string `json:"url,omitempty" jsonschema:"optional live pprof HTTP URL instead of running benchmarks"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "go_profile",
		Description: "Capture a CPU or Memory pprof profile in the primary or selected multi-root project (via Go benchmarks or a live pprof URL) and return Top-25 hotspot functions.",
	}, "exec", func(ctx context.Context, args profileArgs) (*mcp.CallToolResult, error) {
		rep, err := svc.RunProfile(ctx, gotools.ProfileRequest{
			Root:      args.Root,
			Kind:      args.Kind,
			Package:   args.Package,
			Bench:     args.Bench,
			BenchTime: args.BenchTime,
			URL:       args.URL,
		})
		if err != nil {
			return nil, err
		}
		return jsonResult(rep), nil
	})
	type checkArgs struct {
		Root    string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path (multi-root; auto-inferred if package starts with '<rootName>/')"`
		Package string `json:"package,omitempty" jsonschema:"Go package pattern (default './...'; supports './<rootName>/...' in multi-root mode)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "go_build",
		Description: "Run `go build` in the primary or selected multi-root project (respecting -mod=readonly if needed) and return compiler diagnostics.",
	}, "exec", func(ctx context.Context, args checkArgs) (*mcp.CallToolResult, error) {
		res, err := svc.RunGoCheck(ctx, "build", args.Package, args.Root)
		if err != nil {
			return nil, err
		}
		return jsonResult(res), nil
	})
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "go_vet",
		Description: "Run `go vet` static analysis across packages in the primary or selected multi-root project (respecting -mod=readonly if needed).",
	}, "exec", func(ctx context.Context, args checkArgs) (*mcp.CallToolResult, error) {
		res, err := svc.RunGoCheck(ctx, "vet", args.Package, args.Root)
		if err != nil {
			return nil, err
		}
		return jsonResult(res), nil
	})

	type createFileArgs struct {
		Path    string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute path of the new file"`
		Content string `json:"content,omitempty" jsonschema:"optional initial UTF-8 file contents"`
	}
	addPreparedGuardedTool(srv, svc, &mcp.Tool{
		Name:        "workspace_create_file",
		Description: "Create a new file safely inside any mounted workspace root (protected by Passenger permission guard).",
	}, "write", func(_ context.Context, args createFileArgs) (preparedWorkspaceFilePlan, error) {
		if strings.TrimSpace(args.Path) == "" {
			return preparedWorkspaceFilePlan{}, fmt.Errorf("path is required for workspace_create_file")
		}
		plan, err := resolveVerifiedWorkspaceFilePlan(svc, args.Path)
		if err != nil {
			return preparedWorkspaceFilePlan{}, err
		}
		if plan.vf != nil {
			dest, err := plan.vf.CaptureFileDestPrecondition(args.Path)
			if err != nil {
				return preparedWorkspaceFilePlan{}, err
			}
			plan.destPrecond = dest
			plan.hasDest = true
		}
		return plan, nil
	}, func(ctx context.Context, args createFileArgs, plan preparedWorkspaceFilePlan) (*mcp.CallToolResult, error) {
		if err := plan.verifyRouterStable(); err != nil {
			return nil, err
		}
		var (
			rel string
			err error
		)
		if plan.vf != nil && plan.hasDest {
			rel, err = plan.vf.CreateWorkspaceFileVerified(ctx, args.Path, args.Content, plan.destPrecond)
		} else {
			rel, err = svc.CreateWorkspaceFile(ctx, args.Path, args.Content)
		}
		if err != nil {
			return nil, err
		}
		return jsonResult(map[string]string{"created": rel}), nil
	})

	type renamePathArgs struct {
		OldPath string `json:"old_path" jsonschema:"existing workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute path"`
		NewPath string `json:"new_path" jsonschema:"target workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute path"`
	}
	addPreparedGuardedTool(srv, svc, &mcp.Tool{
		Name:        "workspace_rename_path",
		Description: "Rename or move a file/directory safely inside mounted workspace roots (workspace root folders themselves cannot be renamed).",
	}, "write", func(_ context.Context, args renamePathArgs) (preparedWorkspaceFilePlan, error) {
		if strings.TrimSpace(args.OldPath) == "" || strings.TrimSpace(args.NewPath) == "" {
			return preparedWorkspaceFilePlan{}, fmt.Errorf("old_path and new_path are required for workspace_rename_path")
		}
		plan, err := resolveVerifiedWorkspaceFilePlan(svc, args.OldPath, args.NewPath)
		if err != nil {
			return preparedWorkspaceFilePlan{}, err
		}
		if plan.vf != nil {
			src, err := plan.vf.CaptureFileSourcePrecondition(args.OldPath)
			if err != nil {
				return preparedWorkspaceFilePlan{}, err
			}
			plan.srcPrecond = src
			plan.hasSrc = true

			samePath := false
			if resolver, ok := plan.vf.(interface {
				ResolvePath(string) (string, string, error)
			}); ok {
				oldAbs, _, oErr := resolver.ResolvePath(args.OldPath)
				newAbs, _, nErr := resolver.ResolvePath(args.NewPath)
				if oErr == nil && nErr == nil && filepath.Clean(oldAbs) == filepath.Clean(newAbs) {
					samePath = true
				}
			}
			if samePath {
				plan.destPrecond = engine.FileDestPrecondition{
					Root:         src.Root,
					MustNotExist: false,
				}
				plan.hasDest = true
			} else {
				dest, err := plan.vf.CaptureFileDestPrecondition(args.NewPath)
				if err != nil {
					return preparedWorkspaceFilePlan{}, err
				}
				plan.destPrecond = dest
				plan.hasDest = true
			}
		}
		return plan, nil
	}, func(ctx context.Context, args renamePathArgs, plan preparedWorkspaceFilePlan) (*mcp.CallToolResult, error) {
		if err := plan.verifyRouterStable(); err != nil {
			return nil, err
		}
		var (
			rel string
			err error
		)
		if plan.vf != nil && plan.hasSrc && plan.hasDest {
			rel, err = plan.vf.RenameWorkspacePathVerified(ctx, args.OldPath, args.NewPath, plan.srcPrecond, plan.destPrecond)
		} else {
			rel, err = svc.RenameWorkspacePath(ctx, args.OldPath, args.NewPath)
		}
		if err != nil {
			return nil, err
		}
		return jsonResult(map[string]string{"renamed": rel}), nil
	})

	type deletePathArgs struct {
		Path string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute path to delete"`
	}
	addPreparedGuardedTool(srv, svc, &mcp.Tool{
		Name:        "workspace_delete_path",
		Description: "Delete a file or directory safely inside mounted workspace roots (workspace root folders themselves are protected and cannot be deleted).",
	}, "write", func(_ context.Context, args deletePathArgs) (preparedWorkspaceFilePlan, error) {
		if strings.TrimSpace(args.Path) == "" {
			return preparedWorkspaceFilePlan{}, fmt.Errorf("path is required for workspace_delete_path")
		}
		plan, err := resolveVerifiedWorkspaceFilePlan(svc, args.Path)
		if err != nil {
			return preparedWorkspaceFilePlan{}, err
		}
		if plan.vf != nil {
			src, err := plan.vf.CaptureFileSourcePrecondition(args.Path)
			if err != nil {
				return preparedWorkspaceFilePlan{}, err
			}
			plan.srcPrecond = src
			plan.hasSrc = true
		}
		return plan, nil
	}, func(ctx context.Context, args deletePathArgs, plan preparedWorkspaceFilePlan) (*mcp.CallToolResult, error) {
		if err := plan.verifyRouterStable(); err != nil {
			return nil, err
		}
		var err error
		if plan.vf != nil && plan.hasSrc {
			err = plan.vf.DeleteWorkspacePathVerified(ctx, args.Path, plan.srcPrecond)
		} else {
			err = svc.DeleteWorkspacePath(ctx, args.Path)
		}
		if err != nil {
			return nil, err
		}
		return jsonResult(map[string]string{"deleted": args.Path}), nil
	})

	type renameSymArgs struct {
		Path    string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		Line    int    `json:"line" jsonschema:"1-based line number"`
		Col     int    `json:"col" jsonschema:"1-based column number"`
		NewName string `json:"new_name" jsonschema:"new Go identifier name"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_rename",
		Description: "Perform a compiler-safe workspace-wide Go symbol rename via gopls across open buffers and files.",
	}, "write", func(ctx context.Context, args renameSymArgs) (*mcp.CallToolResult, error) {
		files, err := svc.RenameSymbol(ctx, args.Path, args.Line, args.Col, args.NewName)
		if err != nil {
			return nil, err
		}
		return jsonResult(map[string]any{"updated_files": files}), nil
	})

	type codeActArgs struct {
		Path    string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		Line    int    `json:"line" jsonschema:"1-based start line"`
		Col     int    `json:"col" jsonschema:"1-based start column"`
		EndLine int    `json:"end_line,omitempty" jsonschema:"optional 1-based end line for selection refactors"`
		EndCol  int    `json:"end_col,omitempty" jsonschema:"optional 1-based end column"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_code_actions",
		Description: "List available gopls Quick Fixes, Organize Imports, and refactoring actions at a cursor or range.",
	}, "", func(ctx context.Context, args codeActArgs) (*mcp.CallToolResult, error) {
		acts, err := svc.CodeActions(ctx, args.Path, args.Line, args.Col, args.EndLine, args.EndCol)
		if err != nil {
			return nil, err
		}
		return jsonResult(acts), nil
	})

	type applyCodeActArgs struct {
		Path    string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		Line    int    `json:"line" jsonschema:"1-based start line"`
		Col     int    `json:"col" jsonschema:"1-based start column"`
		EndLine int    `json:"end_line,omitempty" jsonschema:"optional 1-based end line for selection refactors"`
		EndCol  int    `json:"end_col,omitempty" jsonschema:"optional 1-based end column"`
		Index   *int   `json:"index,omitempty" jsonschema:"0-based index of the code action returned by lsp_code_actions"`
		Title   string `json:"title,omitempty" jsonschema:"exact or substring match on the code action title"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_apply_code_action",
		Description: "Apply an LSP Quick Fix, Organize Imports, or refactoring code action by index or title (routed through the workspace permission guard and live buffer edit path).",
	}, "write", func(ctx context.Context, args applyCodeActArgs) (*mcp.CallToolResult, error) {
		acts, err := svc.CodeActions(ctx, args.Path, args.Line, args.Col, args.EndLine, args.EndCol)
		if err != nil {
			return nil, err
		}
		chosen, idx, err := selectCodeAction(acts, args.Index, args.Title)
		if err != nil {
			return nil, err
		}
		var touched []string
		rawSvc := unwrapService(svc)
		if applier, ok := rawSvc.(engine.CodeActionApplier); ok {
			touched, err = applier.ApplyCodeAction(ctx, chosen)
			if err == nil {
				if marker, ok := rawSvc.(interface {
					ResolvePath(string) (string, string, error)
					MarkAgentEditedContext(context.Context, string)
				}); ok {
					for _, f := range touched {
						if abs, _, rErr := marker.ResolvePath(f); rErr == nil {
							marker.MarkAgentEditedContext(ctx, abs)
						}
					}
				}
			}
		} else {
			touched, err = engine.ApplyCodeActionViaService(ctx, svc, chosen)
		}
		if err != nil {
			return nil, err
		}
		return jsonResult(map[string]any{
			"applied":       chosen.Title,
			"kind":          chosen.Kind,
			"index":         idx,
			"updated_files": touched,
		}), nil
	})

	type typeDefArgs struct {
		Path string `json:"path" jsonschema:"workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute file path"`
		Line int    `json:"line" jsonschema:"1-based line number"`
		Col  int    `json:"col" jsonschema:"1-based column number"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_type_definition",
		Description: "Jump to the type definition of the expression or variable at path:line:col via its project's language server.",
	}, "", func(ctx context.Context, args typeDefArgs) (*mcp.CallToolResult, error) {
		locs, err := svc.TypeDefinition(ctx, args.Path, args.Line, args.Col)
		if err != nil {
			return nil, err
		}
		return jsonResult(locs), nil
	})

	type wsSymArgs struct {
		Query string `json:"query" jsonschema:"substring query for workspace symbol search"`
		Root  string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path to filter symbol results to one attached project"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "lsp_workspace_symbols",
		Description: "Search symbols across all active workspace language servers (all mounted multi-root projects) via workspace/symbol.",
	}, "", func(ctx context.Context, args wsSymArgs) (*mcp.CallToolResult, error) {
		var targetRoot *engine.WorkspaceRoot
		multiRoot := false
		if strings.TrimSpace(args.Root) != "" {
			roots, err := svc.ListWorkspaceRoots(ctx)
			if err != nil {
				return nil, err
			}
			multiRoot = len(roots) > 1
			r, err := matchWorkspaceRootFromList(roots, args.Root)
			if err != nil {
				return nil, err
			}
			targetRoot = &r
		}
		syms, err := svc.WorkspaceSymbols(ctx, args.Query)
		if err != nil {
			return nil, err
		}
		if targetRoot != nil && multiRoot {
			prefix := targetRoot.Name + "/"
			filtered := make([]engine.SymbolEntry, 0, len(syms))
			for _, s := range syms {
				sig := filepath.ToSlash(s.Signature)
				if sig == targetRoot.Name || strings.HasPrefix(sig, prefix) {
					filtered = append(filtered, s)
				}
			}
			syms = filtered
		}
		return jsonResult(syms), nil
	})
}

func registerDepsTools(srv *mcp.Server, svc engine.Service) {
	type depsListArgs struct {
		Root           string `json:"root,omitempty" jsonschema:"optional workspace root name, module name, directory path, or manifest path to scope dependency inspection"`
		IncludeUpdates bool   `json:"include_updates,omitempty" jsonschema:"also query providers for newer available dependency versions (may access network/registries)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "deps_list",
		Description: "Inspect detected build modules (Go, Maven, Gradle, Node, Cargo, Python, etc.) and their resolved dependency graphs across workspace roots, optionally checking for newer available versions.",
	}, "", func(ctx context.Context, args depsListArgs) (*mcp.CallToolResult, error) {
		ctrl, ok := unwrapService(svc).(engine.DepsController)
		if !ok {
			return nil, fmt.Errorf("dependency inspection not supported by backend service")
		}
		graphs, err := ctrl.DepsList(ctx, args.Root, args.IncludeUpdates)
		if err != nil {
			return nil, err
		}
		if graphs == nil {
			graphs = []*deps.DependencyGraph{}
		}
		return jsonResult(graphs), nil
	})

	type depsSyncArgs struct {
		Root       string `json:"root,omitempty" jsonschema:"optional workspace root name, module name, directory path, or manifest path"`
		ProviderID string `json:"provider_id,omitempty" jsonschema:"optional build provider ID (e.g. 'go', 'maven', 'gradle', 'node', 'cargo', 'python')"`
		ActionID   string `json:"action_id,omitempty" jsonschema:"optional provider action ID (defaults to 'tidy' for Go or the provider's default sync action)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "deps_sync",
		Description: "Run a build/dependency sync action (such as 'go mod tidy', 'go mod download', or Maven/Gradle reload) for a workspace module, reloading affected language servers and returning the command output.",
	}, "exec", func(ctx context.Context, args depsSyncArgs) (*mcp.CallToolResult, error) {
		ctrl, ok := unwrapService(svc).(engine.DepsController)
		if !ok {
			return nil, fmt.Errorf("dependency sync not supported by backend service")
		}
		out, err := ctrl.DepsSync(ctx, args.Root, args.ProviderID, args.ActionID)
		if err != nil {
			if trimmed := strings.TrimSpace(out); trimmed != "" && !strings.Contains(err.Error(), trimmed) {
				return nil, fmt.Errorf("%v\n%s", err, trimmed)
			}
			return nil, err
		}
		if strings.TrimSpace(out) == "" {
			return textResult("Dependency sync completed."), nil
		}
		return textResult(out), nil
	})

	type depsVulnCheckArgs struct {
		Root       string `json:"root,omitempty" jsonschema:"optional workspace root name, module name, directory path, or manifest path"`
		ProviderID string `json:"provider_id,omitempty" jsonschema:"optional build provider ID (e.g. 'go') to scope vulnerability auditing"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "deps_vulncheck",
		Description: "Audit workspace dependencies for known security vulnerabilities (e.g. via govulncheck for Go modules) and return structured vulnerability alerts.",
	}, "exec", func(ctx context.Context, args depsVulnCheckArgs) (*mcp.CallToolResult, error) {
		ctrl, ok := unwrapService(svc).(engine.DepsController)
		if !ok {
			return nil, fmt.Errorf("dependency vulnerability checking not supported by backend service")
		}
		alerts, err := ctrl.DepsVulnCheck(ctx, args.Root, args.ProviderID)
		if err != nil {
			return nil, err
		}
		if alerts == nil {
			alerts = []deps.VulnAlert{}
		}
		return jsonResult(alerts), nil
	})
}

func registerGitTools(srv *mcp.Server, svc engine.Service) {
	type statusArgs struct {
		Root string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path; omit in multi-root mode to inspect all mounted repositories at once"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "git_status",
		Description: "Inspect Git repository status (branch, ahead/behind, conflicts, staged/unstaged changes, stashes). In multi-root workspaces, omit root to inspect every mounted repository, or specify root to inspect one repository.",
	}, "", func(ctx context.Context, args statusArgs) (*mcp.CallToolResult, error) {
		if strings.TrimSpace(args.Root) != "" {
			snap, err := svc.GitStatus(ctx, args.Root)
			if err != nil {
				return nil, err
			}
			return jsonResult(snap), nil
		}
		if roots, err := svc.ListWorkspaceRoots(ctx); err == nil && len(roots) > 1 {
			all, err := svc.GitStatusAll(ctx)
			if err != nil {
				return nil, err
			}
			return jsonResult(map[string]any{
				"multi_root": true,
				"roots":      all,
			}), nil
		}
		snap, err := svc.GitStatus(ctx, "")
		if err != nil {
			return nil, err
		}
		return jsonResult(snap), nil
	})

	type diffArgs struct {
		Path   string `json:"path" jsonschema:"file path ('<rootName>/<relPath>', absolute path, or root-local path paired with root)"`
		Root   string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path (auto-detected from path when omitted)"`
		Staged bool   `json:"staged,omitempty" jsonschema:"inspect staged index diff instead of unstaged working tree diff"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "git_diff",
		Description: "Return structured side-by-side Git diff hunks and word-level change spans for a file in any mounted workspace repository.",
	}, "", func(ctx context.Context, args diffArgs) (*mcp.CallToolResult, error) {
		res, err := svc.GitDiff(ctx, args.Path, args.Staged, args.Root)
		if err != nil {
			return nil, err
		}
		return jsonResult(res), nil
	})

	type logArgs struct {
		Root  string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path (defaults to primary root)"`
		Limit int    `json:"limit,omitempty" jsonschema:"maximum commits to return (default 30)"`
		Query string `json:"query,omitempty" jsonschema:"optional commit message/author filter"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "git_log",
		Description: "Return recent Git commit history for the primary or selected multi-root repository.",
	}, "", func(ctx context.Context, args logArgs) (*mcp.CallToolResult, error) {
		commits, err := svc.GitLog(ctx, args.Limit, args.Query, args.Root)
		if err != nil {
			return nil, err
		}
		return jsonResult(commits), nil
	})

	type blameArgs struct {
		Path string `json:"path" jsonschema:"file path ('<rootName>/<relPath>', absolute path, or root-local path paired with root)"`
		Root string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path (auto-detected from path when omitted)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "git_blame",
		Description: "Return line-by-line Git blame attribution (author, commit, time, summary) for a file in any mounted workspace repository.",
	}, "", func(ctx context.Context, args blameArgs) (*mcp.CallToolResult, error) {
		lines, err := svc.GitBlame(ctx, args.Path, args.Root)
		if err != nil {
			return nil, err
		}
		return jsonResult(lines), nil
	})

	type stageArgs struct {
		Paths []string `json:"paths" jsonschema:"list of file paths to stage ('<rootName>/<relPath>', absolute paths, or root-local paths paired with root)"`
		Root  string   `json:"root,omitempty" jsonschema:"optional workspace root name or directory path (auto-detected per path when omitted)"`
	}
	stageTool := &mcp.Tool{
		Name:        "git_stage",
		Description: "Stage one or more files into their owning Git index (supports files across multiple mounted repositories).",
	}
	ensureToolDeferredMeta(stageTool)
	stageSource, stageSkipExternalPerm := serviceCallPolicy(svc)
	mcp.AddTool(srv, stageTool, func(ctx context.Context, req *mcp.CallToolRequest, args stageArgs) (*mcp.CallToolResult, any, error) {
		start := time.Now()
		rawArgs := ""
		if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
			rawArgs = string(req.Params.Arguments)
		}
		argsBytes, _ := json.Marshal(args)
		argsStr := string(argsBytes)
		if argsStr == "null" || argsStr == "{}" {
			argsStr = ""
		}
		recordErr := func(status string, err error) (*mcp.CallToolResult, any, error) {
			_ = svc.RecordMCPCall(context.Background(), engine.MCPCallRecord{
				Tool:       stageTool.Name,
				Args:       argsStr,
				DurationMs: time.Since(start).Milliseconds(),
				Status:     status,
				Source:     stageSource,
				Error:      err.Error(),
			})
			return errResult(err), nil, nil
		}

		// Strictly validate raw JSON arguments so null, numbers, objects, or
		// empty strings inside paths are never silently dropped or coerced.
		if err := validateStrictMCPGitStageArgs(rawArgs, args.Paths, args.Root); err != nil {
			return recordErr("error", err)
		}

		if pw, ok := svc.(*policyWrappedService); ok {
			ctx = engine.WithReviewSource(ctx, pw.reviewSource)
		}
		ctx = engine.WithGitStageCallerKey(ctx, "mcp:"+stageSource)

		if planner, ok := unwrapService(svc).(engine.GitStagePlanService); ok {
			handle, err := planner.PrepareGitStageHandle(ctx, args.Paths, args.Root)
			if err != nil {
				return recordErr("error", err)
			}
			if !stageSkipExternalPerm {
				permPayload, _ := json.Marshal(map[string]any{
					"paths":            args.Paths,
					"root":             args.Root,
					"plan_id":          handle.PlanID,
					"plan_fingerprint": handle.Fingerprint,
					"summary":          handle.Summary,
				})
				if err := svc.RequestMCPPermission(ctx, stageTool.Name, "write", string(permPayload)); err != nil {
					status := "error"
					if strings.Contains(err.Error(), "denied") {
						status = "denied"
					}
					return recordErr(status, err)
				}
			}
			if err := planner.ExecuteGitStageHandle(ctx, handle.HandleID); err != nil {
				return recordErr("error", err)
			}
		} else {
			if !stageSkipExternalPerm {
				return recordErr("error", fmt.Errorf("git_stage requires immutable plan service for permission-guarded staging"))
			}
			if err := svc.GitStage(ctx, args.Paths, args.Root); err != nil {
				return recordErr("error", err)
			}
		}

		_ = svc.RecordMCPCall(context.Background(), engine.MCPCallRecord{
			Tool:       stageTool.Name,
			Args:       argsStr,
			DurationMs: time.Since(start).Milliseconds(),
			Status:     "ok",
			Source:     stageSource,
		})
		return jsonResult(map[string]any{"staged": args.Paths}), nil, nil
	})

	type commitArgs struct {
		Message string `json:"message" jsonschema:"Git commit message"`
		Root    string `json:"root,omitempty" jsonschema:"optional workspace root name or directory path (defaults to primary root)"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "git_commit",
		Description: "Create a Git commit from currently staged changes in the primary or selected multi-root repository.",
	}, "write", func(ctx context.Context, args commitArgs) (*mcp.CallToolResult, error) {
		if err := svc.GitCommit(ctx, args.Message, args.Root); err != nil {
			return nil, err
		}
		res := map[string]string{"committed": args.Message}
		if strings.TrimSpace(args.Root) != "" {
			res["root"] = strings.TrimSpace(args.Root)
		}
		return jsonResult(res), nil
	})
}

func validateStrictMCPGitStageArgs(rawArgs string, paths []string, root string) error {
	if strings.ContainsRune(root, '\x00') {
		return fmt.Errorf("git_stage root contains invalid NUL byte")
	}
	if strings.TrimSpace(rawArgs) != "" {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(rawArgs), &obj); err != nil {
			return fmt.Errorf("invalid git_stage arguments JSON: %w", err)
		}
		rawPaths, ok := obj["paths"]
		if !ok {
			return fmt.Errorf("git_stage paths must be a non-empty array of strings")
		}
		trimmedPaths := strings.TrimSpace(string(rawPaths))
		if trimmedPaths == "" || trimmedPaths == "null" {
			return fmt.Errorf("git_stage paths must be a non-empty array of strings")
		}
		var items []json.RawMessage
		if err := json.Unmarshal(rawPaths, &items); err != nil {
			return fmt.Errorf("git_stage paths must be an array of strings: %w", err)
		}
		if len(items) == 0 {
			return fmt.Errorf("git_stage paths must not be empty")
		}
		for i, item := range items {
			t := strings.TrimSpace(string(item))
			if t == "" || t[0] != '"' {
				return fmt.Errorf("git_stage paths[%d] must be a non-empty string", i)
			}
		}
		if rawRoot, hasRoot := obj["root"]; hasRoot {
			tr := strings.TrimSpace(string(rawRoot))
			if tr != "" && tr != "null" && tr[0] != '"' {
				return fmt.Errorf("git_stage root must be a string")
			}
		}
	}
	return engine.ValidateGitStagePaths(paths)
}

func registerPlanTools(srv *mcp.Server, svc engine.Service) {
	type planItemArg struct {
		Content string `json:"content,omitempty" jsonschema:"concise step title in the user's language"`
		Title   string `json:"title,omitempty" jsonschema:"alias for content"`
		Status  string `json:"status,omitempty" jsonschema:"step status: pending, in_progress, done, completed, or failed"`
	}
	type updatePlanArgs struct {
		Intro       string        `json:"intro,omitempty" jsonschema:"short 1-sentence overview in the user's language displayed at the top of the checklist card"`
		Explanation string        `json:"explanation,omitempty" jsonschema:"alias for intro"`
		Items       []planItemArg `json:"items,omitempty" jsonschema:"ordered checklist items (set the first active item to in_progress)"`
		Steps       []planItemArg `json:"steps,omitempty" jsonschema:"alias for items"`
		Advance     bool          `json:"advance,omitempty" jsonschema:"mark the current in_progress item done and start the next pending item"`
		Done        []int         `json:"done,omitempty" jsonschema:"1-based item numbers to mark done"`
		Start       int           `json:"start,omitempty" jsonschema:"1-based item number to mark in_progress"`
		Fail        int           `json:"fail,omitempty" jsonschema:"1-based item number to mark failed"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name: "update_plan",
		Meta: mcp.Meta{"anthropic/alwaysLoad": true},
		Description: "Keep the task list card Gode shows for your turn up to date while you work. Every request that edits files or runs more than one tool/command gets one (investigate-then-fix, deploy/check logs, compare docs, implement-and-test, anything multi-step); only a single-command answer or pure conversation does not.\n\n" +
			"While working, send it IN PARALLEL in the same message as another tool call so intermediate updates cost zero extra round trips.\n" +
			"- First call: with the VERY FIRST tool call of the turn (even one that only reads or searches): {\"intro\": \"...\", \"items\": [...]} — a concise 1-sentence intro in the user's language and 2-5 short imperative items (no numbering), marking the step you are starting \"in_progress\" and the rest \"pending\".\n" +
			"- Next step: {\"advance\": true} alongside the tool call that begins the next step (marks the current in_progress item done and starts the next pending item).\n" +
			"- Out of order: {\"done\": [1, 2], \"start\": 3} or {\"fail\": 2} (1-based).\n" +
			"- Finish: BEFORE writing your final response, make sure every step you actually completed is marked \"done\" (send one final update such as {\"done\": [3, 4]} or {\"advance\": true} if no more tool calls remain; leave genuinely unfinished or blocked steps \"pending\" or \"failed\").\n" +
			"- Plan changed: send {\"items\": [...]} again with the updated whole list.",
	}, "", func(_ context.Context, args updatePlanArgs) (*mcp.CallToolResult, error) {
		count := len(args.Items)
		if count == 0 {
			count = len(args.Steps)
		}
		if count > 0 {
			return textResult(fmt.Sprintf("Checklist updated (%d items).", count)), nil
		}
		if args.Advance || len(args.Done) > 0 || args.Start > 0 || args.Fail > 0 || strings.TrimSpace(args.Intro) != "" || strings.TrimSpace(args.Explanation) != "" {
			return textResult("Checklist updated."), nil
		}
		return nil, fmt.Errorf("update_plan requires items/steps, intro, advance, done, start, or fail")
	})
}

func matchWorkspaceRoot(ctx context.Context, svc engine.Service, selector string) (engine.WorkspaceRoot, error) {
	roots, err := svc.ListWorkspaceRoots(ctx)
	if err != nil {
		return engine.WorkspaceRoot{}, err
	}
	return matchWorkspaceRootFromList(roots, selector)
}

func matchWorkspaceRootFromList(roots []engine.WorkspaceRoot, selector string) (engine.WorkspaceRoot, error) {
	sel := strings.TrimSpace(selector)
	cleanSlash := strings.TrimSuffix(filepath.ToSlash(sel), "/")
	for _, r := range roots {
		if r.Name == cleanSlash {
			return r, nil
		}
	}
	for _, r := range roots {
		if strings.EqualFold(r.Name, cleanSlash) {
			return r, nil
		}
	}
	if filepath.IsAbs(sel) {
		cleanAbs := filepath.Clean(sel)
		for _, r := range roots {
			if absPathInDir(r.Dir, cleanAbs) {
				return r, nil
			}
		}
	}
	names := make([]string, 0, len(roots))
	for _, r := range roots {
		names = append(names, r.Name)
	}
	return engine.WorkspaceRoot{}, fmt.Errorf("unknown workspace root %q (available: %s)", selector, strings.Join(names, ", "))
}

func absPathInDir(dir, target string) bool {
	if dir == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(target))
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return true
	}
	evalDir, err1 := filepath.EvalSymlinks(dir)
	evalTarget, err2 := filepath.EvalSymlinks(target)
	if err1 == nil && err2 == nil {
		rel2, err := filepath.Rel(filepath.Clean(evalDir), filepath.Clean(evalTarget))
		if err == nil && rel2 != ".." && !strings.HasPrefix(rel2, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel2) {
			return true
		}
	}
	return false
}

func selectCodeAction(actions []engine.CodeActionInfo, index *int, title string) (engine.CodeActionInfo, int, error) {
	if len(actions) == 0 {
		return engine.CodeActionInfo{}, -1, fmt.Errorf("no code actions available at this location")
	}
	if index != nil {
		if *index < 0 || *index >= len(actions) {
			return engine.CodeActionInfo{}, -1, fmt.Errorf("code action index %d out of range (0..%d)", *index, len(actions)-1)
		}
		return actions[*index], *index, nil
	}
	want := strings.TrimSpace(title)
	if want != "" {
		for i, act := range actions {
			if strings.EqualFold(strings.TrimSpace(act.Title), want) {
				return act, i, nil
			}
		}
		lowerWant := strings.ToLower(want)
		for i, act := range actions {
			if strings.Contains(strings.ToLower(act.Title), lowerWant) {
				return act, i, nil
			}
		}
		return engine.CodeActionInfo{}, -1, fmt.Errorf("no code action matching title %q (available: %s)", want, formatActionList(actions))
	}
	return engine.CodeActionInfo{}, -1, fmt.Errorf("either index or title is required (available: %s)", formatActionList(actions))
}

func formatActionList(actions []engine.CodeActionInfo) string {
	parts := make([]string, 0, len(actions))
	for i, a := range actions {
		parts = append(parts, fmt.Sprintf("[%d] %s", i, a.Title))
	}
	return strings.Join(parts, ", ")
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

func jsonResult(v any) *mcp.CallToolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errResult(err)
	}
	return textResult(string(b))
}

func errResult(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
	}
}
