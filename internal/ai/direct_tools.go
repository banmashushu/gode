package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gode/internal/dap"
	"gode/internal/engine"
	"gode/internal/gotools"
)

// openAIToolDef matches the OpenAI Chat Completions `tools` entry schema.
type openAIToolDef struct {
	Type     string            `json:"type"`
	Function openAIFunctionDef `json:"function"`
}

type openAIFunctionDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// buildDirectToolDefs returns the OpenAI tool definitions exposed directly over
// Gode's in-process engine.Service (filtered strictly by mode: Plan/Ask only get
// read-only tools; Agent gets the full multi-root IDE toolset).
func buildDirectToolDefs(mode AgentMode) []openAIToolDef {
	return directTurnTools(TurnRequest{Mode: mode})
}

func directTurnTools(req TurnRequest) []openAIToolDef {
	if req.DisableTools {
		return nil
	}
	mode := req.Mode
	def := func(name, desc string, props map[string]any, required []string) openAIToolDef {
		if props == nil {
			props = map[string]any{}
		}
		schema := map[string]any{
			"type":       "object",
			"properties": props,
		}
		if len(required) > 0 {
			schema["required"] = required
		}
		return openAIToolDef{
			Type: "function",
			Function: openAIFunctionDef{
				Name:        name,
				Description: desc,
				Parameters:  schema,
			},
		}
	}
	strProp := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	intProp := func(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
	boolProp := func(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }

	tools := []openAIToolDef{
		def("workspace_roots",
			"List all mounted workspace root directories (primary + attached multi-root folders). In multi-root mode, paths use '<rootName>/<relPath>' or absolute paths.",
			nil, nil),
		def("workspace_files",
			"List workspace files across mounted roots with modified status and LSP diagnostic counts.",
			map[string]any{
				"pattern": strProp("Optional case-insensitive substring filter on relative path"),
				"root":    strProp("Optional workspace root name to filter files to one mounted project"),
			}, nil),
		def("workspace_search",
			"Search text or Go regex across all mounted workspace roots (including live unsaved editor buffers, respecting .gitignore).",
			map[string]any{
				"query":          strProp("Search query or Go regex"),
				"root":           strProp("Optional workspace root name to restrict search"),
				"file_mask":      strProp("Optional file glob mask such as '*.go'"),
				"regex":          boolProp("Interpret query as Go regular expression"),
				"case_sensitive": boolProp("Case-sensitive match"),
				"max_results":    intProp("Max results (default 200)"),
			}, []string{"query"}),
		def("editor_context",
			"Get active IDE state: primary root, mounted multi-root folders, active file, cursor position, open tabs, LSP status, and breakpoints.",
			nil, nil),
		def("editor_read",
			"Read live buffer contents of a file (including unsaved editor edits) with 1-based line numbers.",
			map[string]any{
				"path":       strProp("Workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute path"),
				"start_line": intProp("Optional 1-based start line"),
				"end_line":   intProp("Optional 1-based inclusive end line"),
			}, []string{"path"}),
		def("lsp_diagnostics",
			"Get live compiler errors and warnings from per-root language servers for a file or entire workspace.",
			map[string]any{
				"path": strProp("Optional file path; omit for all workspace diagnostics"),
			}, nil),
		def("lsp_hover",
			"Get type signature and documentation at file:line:col via LSP.",
			map[string]any{
				"path": strProp("File path"),
				"line": intProp("1-based line number"),
				"col":  intProp("1-based column number"),
			}, []string{"path", "line", "col"}),
		def("lsp_definition",
			"Jump to symbol definition at file:line:col via LSP.",
			map[string]any{
				"path": strProp("File path"),
				"line": intProp("1-based line number"),
				"col":  intProp("1-based column number"),
			}, []string{"path", "line", "col"}),
		def("lsp_references",
			"Find all references to symbol at file:line:col via LSP.",
			map[string]any{
				"path":                strProp("File path"),
				"line":                intProp("1-based line number"),
				"col":                 intProp("1-based column number"),
				"include_declaration": boolProp("Include declaration in results"),
			}, []string{"path", "line", "col"}),
		def("lsp_symbols",
			"List functions, methods, structs, interfaces, and fields declared in a file via LSP.",
			map[string]any{"path": strProp("File path")}, []string{"path"}),
		def("lsp_workspace_symbols",
			"Search symbols across all mounted projects via workspace/symbol.",
			map[string]any{"query": strProp("Symbol name substring")}, []string{"query"}),
		def("git_status",
			"Inspect Git repository status. In multi-root workspaces, omit root to inspect all mounted repos or pass root for one repo.",
			map[string]any{"root": strProp("Optional workspace root name")}, nil),
		def("git_diff",
			"Return structured Git diff hunks for a file in any mounted repo.",
			map[string]any{
				"path":   strProp("File path ('<rootName>/<relPath>' or absolute)"),
				"root":   strProp("Optional workspace root name"),
				"staged": boolProp("Inspect staged index diff instead of working tree diff"),
			}, []string{"path"}),
		def("git_log",
			"Return recent Git commits for the primary or selected mounted repository.",
			map[string]any{
				"root":  strProp("Optional workspace root name"),
				"limit": intProp("Maximum commits (default 20)"),
				"query": strProp("Optional commit filter"),
			}, nil),
		def("git_blame",
			"Return line-by-line Git blame for a file.",
			map[string]any{
				"path": strProp("File path"),
				"root": strProp("Optional workspace root name"),
			}, []string{"path"}),
		def("debug_state",
			"Inspect current Delve debug session state: paused file:line, goroutines, call stack, and local variables.",
			nil, nil),
		def("debug_list_breakpoints",
			"List all active user and AI breakpoints across the workspace.",
			nil, nil),
	}

	if len(req.localSkills) > 0 {
		tools = append(tools, def("load_skill", "Read the instructions of a matching skill from available_skills.", map[string]any{
			"name":      strProp("Exact skill name, never a path"),
			"arguments": strProp("Optional user arguments for this skill"),
		}, []string{"name"}))
	}

	if mode != ModeAsk {
		tools = append(tools,
			def("update_plan",
				"Create or update the turn's lightweight task checklist card. Call once before multi-step work with a concise 1-sentence intro (in the user's language) and concrete items (first active item in_progress), advance with {\"advance\": true} or {\"done\": [...], \"start\": N}, and BEFORE writing your final response mark every completed item done so finished steps never remain incomplete.",
				map[string]any{
					"intro": strProp("Short 1-sentence overview in the user's language shown at the top of the checklist card"),
					"items": map[string]any{
						"type":        "array",
						"description": "Ordered checklist items with status (pending, in_progress, done, failed)",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"content": strProp("Short imperative step title"),
								"status":  strProp("One of: pending, in_progress, done, failed"),
							},
							"required": []string{"content"},
						},
					},
					"steps": map[string]any{
						"type":        "array",
						"description": "Alias for items",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"title":  strProp("Short imperative step title"),
								"status": strProp("One of: pending, in_progress, done, failed"),
							},
							"required": []string{"title", "status"},
						},
					},
					"advance": boolProp("Mark the current in_progress item done and start the next pending item"),
					"done": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "integer"},
						"description": "1-based item numbers to mark done",
					},
					"start": intProp("1-based item number to mark in_progress"),
					"fail":  intProp("1-based item number to mark failed"),
				}, nil),
			def("ask_user_question",
				"Ask the user a structured clarifying question with selectable options and wait for their reply before proceeding.",
				map[string]any{
					"header":   strProp("Short title for the question card"),
					"question": strProp("Clear question to ask the user"),
					"options": map[string]any{
						"type":        "array",
						"description": "Optional clickable choices for the user",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"label":       strProp("Concise option label"),
								"description": strProp("Optional brief detail"),
							},
							"required": []string{"label"},
						},
					},
				}, []string{"question"}),
		)
	}

	if mode == ModePlan || mode == ModeAsk {
		return tools
	}

	if req.canDelegate() {
		roles := []string{"explorer"}
		if req.Approval != ApprovalReadOnly {
			roles = append(roles, "worker")
		}
		tools = append(tools, def("delegate_task",
			"Delegate a self-contained task using the current model. The agent has workspace tools but no conversation history. Independent explorers run in parallel. Workers run serially with your session permissions.",
			map[string]any{
				"role":        map[string]any{"type": "string", "enum": roles, "description": "Default explorer for read-only investigation. Choose worker only for an authorized implementation task."},
				"description": strProp("Short task title for the user's progress view"),
				"prompt":      strProp("Specific task, scope and evidence to return"),
			}, []string{"description", "prompt"}))
	}

	// Mutating / execution tools — only exposed in Agent mode.
	mutating := []openAIToolDef{
		def("editor_edit",
			"Edit a file's live editor buffer (immediately visible in editor with Pre-Turn Checkpoint & Hunk review) and sync to LSP. Leave save=false so user can review hunks before saving.",
			map[string]any{
				"path":      strProp("File path ('<rootName>/<relPath>' in multi-root mode)"),
				"old_text":  strProp("Exact substring to replace (required unless full_file=true)"),
				"new_text":  strProp("Replacement text"),
				"full_file": boolProp("Replace entire buffer with new_text"),
				"save":      boolProp("Write to disk immediately (default false for buffer review)"),
			}, []string{"path", "new_text"}),
		def("workspace_create_file",
			"Create a new file safely inside any mounted workspace root.",
			map[string]any{
				"path":    strProp("New file path ('<rootName>/<relPath>' in multi-root mode)"),
				"content": strProp("Initial UTF-8 file contents"),
			}, []string{"path"}),
		def("workspace_rename_path",
			"Rename or move a file/directory safely inside mounted roots.",
			map[string]any{
				"old_path": strProp("Existing path"),
				"new_path": strProp("Target path"),
			}, []string{"old_path", "new_path"}),
		def("workspace_delete_path",
			"Delete a file or directory safely inside mounted roots (workspace root dirs are protected).",
			map[string]any{"path": strProp("Path to delete")}, []string{"path"}),
		def("lsp_format",
			"Format a buffer via its project's language server or configured formatter.",
			map[string]any{"path": strProp("File path")}, []string{"path"}),
		def("lsp_rename",
			"Perform compiler-safe symbol rename via LSP across files.",
			map[string]any{
				"path":     strProp("File path"),
				"line":     intProp("1-based line"),
				"col":      intProp("1-based col"),
				"new_name": strProp("New identifier name"),
			}, []string{"path", "line", "col", "new_name"}),
		def("go_test_run",
			"Run `go test -json` in the primary or selected multi-root Go module and return structured pass/fail results (also updates GUI Tests panel).",
			map[string]any{
				"root":     strProp("Optional workspace root name (or prefix package with './<rootName>/...')"),
				"package":  strProp("Go package pattern (default './...')"),
				"run":      strProp("Optional -run test name regex"),
				"race":     boolProp("Enable -race detector"),
				"coverage": boolProp("Enable coverage summary"),
			}, nil),
		def("go_build",
			"Run `go build` in the primary or selected multi-root Go module.",
			map[string]any{
				"root":    strProp("Optional workspace root name"),
				"package": strProp("Go package pattern (default './...')"),
			}, nil),
		def("go_vet",
			"Run `go vet` static analysis in the primary or selected multi-root Go module.",
			map[string]any{
				"root":    strProp("Optional workspace root name"),
				"package": strProp("Go package pattern (default './...')"),
			}, nil),
		def("debug_toggle_breakpoint",
			"Toggle an AI-tagged breakpoint at file:line (shown immediately in editor gutter).",
			map[string]any{
				"path":      strProp("File path"),
				"line":      intProp("1-based line number"),
				"condition": strProp("Optional condition expression"),
			}, []string{"path", "line"}),
		def("debug_launch",
			"Launch a Go program or test under Delve DAP using shared breakpoints.",
			map[string]any{
				"root":    strProp("Optional workspace root name"),
				"mode":    strProp("'debug' (default) or 'test'"),
				"program": strProp("Package path, e.g. '.' or './cmd/app'"),
				"args": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional program or test arguments",
				},
			}, nil),
		def("git_stage",
			"Stage files into their owning Git repository index.",
			map[string]any{
				"paths": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "File paths to stage",
				},
				"root": strProp("Optional workspace root name"),
			}, []string{"paths"}),
		def("git_commit",
			"Commit staged changes in the primary or selected mounted repository.",
			map[string]any{
				"message": strProp("Commit message"),
				"root":    strProp("Optional workspace root name"),
			}, []string{"message"}),
	}
	return append(tools, mutating...)
}

// executeDirectTool invokes Gode's in-process engine.Service directly for a
// native LLM function call, enforcing mode & built-in ApprovalBroker rules.
func executeDirectTool(
	ctx context.Context,
	svc engine.Service,
	broker *ApprovalBroker,
	req TurnRequest,
	name string,
	argsJSON string,
) (output string, isErr bool, added, deleted int) {
	meta := ClassifyTool(name, argsJSON)

	// Handle UI-coordinated meta tools that do not depend on engine.Service.
	switch meta.CanonicalName {
	case "load_skill":
		body, failed := req.loadSkill(argsJSON)
		return body, failed, 0, 0
	case "update_plan", "TodoWrite", "update_steps":
		if steps, ok := ParsePlanStepsFromJSON([]byte(argsJSON)); ok {
			return fmt.Sprintf("Plan updated (%d steps).", len(steps)), false, 0, 0
		}
		var delta struct {
			Intro       string      `json:"intro"`
			Explanation string      `json:"explanation"`
			Advance     bool        `json:"advance"`
			Done        flexIntList `json:"done"`
			Start       flexIntList `json:"start"`
			Fail        flexIntList `json:"fail"`
		}
		if json.Unmarshal([]byte(argsJSON), &delta) == nil &&
			(delta.Advance || len(delta.Done) > 0 || len(delta.Start) > 0 || len(delta.Fail) > 0 ||
				strings.TrimSpace(delta.Intro) != "" || strings.TrimSpace(delta.Explanation) != "") {
			return "Plan updated.", false, 0, 0
		}
		return "invalid plan steps payload", true, 0, 0
	case "ask_user_question", "AskUserQuestion":
		if broker == nil {
			return "interactive question broker is not available", true, 0, 0
		}
		var qPayload struct {
			Header   string           `json:"header"`
			Question string           `json:"question"`
			Options  []QuestionOption `json:"options"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &qPayload); err != nil {
			return fmt.Sprintf("invalid ask_user_question JSON: %v", err), true, 0, 0
		}
		qText := strings.TrimSpace(qPayload.Question)
		if qText == "" {
			return "question cannot be empty", true, 0, 0
		}
		ans, err := broker.RequestQuestion(ctx, PendingQuestion{
			SessionID: req.SessionID,
			Header:    strings.TrimSpace(qPayload.Header),
			Question:  qText,
			Options:   qPayload.Options,
		})
		if err != nil {
			return err.Error(), true, 0, 0
		}
		return "User answered: " + ans, false, 0, 0
	}

	if svc == nil {
		return "workspace engine is not available", true, 0, 0
	}
	start := time.Now()
	defer func() {
		status := "ok"
		errMsg := ""
		if isErr {
			status = "error"
			lower := strings.ToLower(output)
			if strings.Contains(output, "拒绝") || strings.Contains(output, "拦截") || strings.Contains(lower, "denied") || strings.Contains(lower, "disabled") {
				status = "denied"
			}
			errMsg = output
		}
		_ = svc.RecordMCPCall(context.Background(), engine.MCPCallRecord{
			Tool:       meta.CanonicalName,
			Args:       argsJSON,
			DurationMs: time.Since(start).Milliseconds(),
			Status:     status,
			Source:     "builtin-direct",
			Error:      errMsg,
		})
	}()
	if (req.Mode == ModePlan || req.Mode == ModeAsk) && !meta.ReadOnly {
		return fmt.Sprintf("tool %q is disabled in %s mode (read-only)", meta.CanonicalName, req.Mode), true, 0, 0
	}
	var raw map[string]any
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &raw); err != nil {
			return fmt.Sprintf("invalid tool arguments JSON: %v", err), true, 0, 0
		}
	}
	str := func(k string) string {
		if v, ok := raw[k].(string); ok {
			return v
		}
		return ""
	}
	num := func(k string) int {
		if v, ok := raw[k].(float64); ok {
			return int(v)
		}
		return 0
	}
	flag := func(k string) bool {
		if v, ok := raw[k].(bool); ok {
			return v
		}
		return false
	}

	// Collect all target paths affected by this tool (e.g. both old_path and new_path for rename)
	// so ScopeRoot confinement cannot be bypassed via the source path.
	checkPaths := []string{meta.FilePath}
	if meta.CanonicalName == "workspace_rename_path" {
		if oldP := strings.TrimSpace(str("old_path")); oldP != "" {
			checkPaths = append(checkPaths, oldP)
		}
	}
	for _, tp := range checkPaths {
		if denied, reason := isDeniedByDontAsk(req, meta, tp); denied {
			return reason, true, 0, 0
		}
	}
	// Under dontAsk (ApprovalReadOnly), disallow editor_edit with save=true (direct disk write).
	if req.Approval == ApprovalReadOnly && meta.CanonicalName == "editor_edit" && flag("save") {
		return "当前权限为「不询问 (dontAsk)」，已自动拦截直接落盘保存 (save=true)", true, 0, 0
	}

	needAppr, reason := false, ""
	for _, tp := range checkPaths {
		if n, r := needsBuiltInApproval(req, meta, tp); n {
			needAppr, reason = true, r
			break
		}
	}
	_, taskServiceGuardsOperations := svc.(*scheduledToolService)
	if needAppr && broker != nil && !taskServiceGuardsOperations {
		pending := PendingApproval{
			SessionID: req.SessionID,
			ToolName:  meta.CanonicalName,
			Category:  meta.Category,
			Verb:      meta.Verb,
			Target:    meta.Target,
			Reason:    reason,
			InputJSON: argsJSON,
			Preview:   formatApprovalPreview(meta, argsJSON),
		}
		if eng, ok := svc.(*engine.Engine); ok {
			req.scopeDirectCommand(eng, &pending, raw)
		}
		if err := broker.Request(ctx, pending); err != nil {
			return err.Error(), true, 0, 0
		}
	}
	strSlice := func(k string) []string {
		arr, ok := raw[k].([]any)
		if !ok {
			return nil
		}
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}

	marshalCap := func(v any) (string, bool) {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err.Error(), true
		}
		s := string(b)
		if len(s) > 24_000 {
			s = s[:24_000] + "\n... [truncated]"
		}
		return s, false
	}

	// A stop can arrive after the tool-start event or while the approval
	// card is visible. Some buffer operations don't inspect the context.
	if err := ctx.Err(); err != nil {
		return err.Error(), true, 0, 0
	}
	switch meta.CanonicalName {
	case "workspace_roots":
		roots, err := svc.ListWorkspaceRoots(ctx)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]any{"multi_root": len(roots) > 1, "roots": roots})
		return out, ie, 0, 0

	case "workspace_files":
		files, err := svc.ListFiles(ctx, str("pattern"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if rootSel := strings.TrimSpace(str("root")); rootSel != "" {
			prefix := rootSel + "/"
			filtered := make([]engine.FileEntry, 0, len(files))
			for _, f := range files {
				if strings.HasPrefix(f.RelPath, prefix) {
					filtered = append(filtered, f)
				}
			}
			files = filtered
		}
		if len(files) > 300 {
			files = files[:300]
		}
		out, ie := marshalCap(files)
		return out, ie, 0, 0

	case "workspace_search":
		maxR := num("max_results")
		if maxR <= 0 || maxR > 200 {
			maxR = 200
		}
		hits, err := svc.WorkspaceSearch(ctx, engine.SearchRequest{
			Query:         str("query"),
			Root:          str("root"),
			FileMask:      str("file_mask"),
			Regex:         flag("regex"),
			CaseSensitive: flag("case_sensitive"),
			MaxResults:    maxR,
		})
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(hits)
		return out, ie, 0, 0

	case "editor_context":
		ac, err := svc.ActiveContext(ctx)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(ac)
		return out, ie, 0, 0

	case "editor_read":
		res, err := svc.ReadFile(ctx, str("path"), num("start_line"), num("end_line"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		start := num("start_line")
		if start < 1 {
			start = 1
		}
		lines := strings.Split(res.Content, "\n")
		var sb strings.Builder
		fmt.Fprintf(&sb, "// %s (lines=%d, modified=%v)\n", res.RelPath, res.LineCount, res.Modified)
		for i, line := range lines {
			fmt.Fprintf(&sb, "%4d | %s\n", start+i, line)
			if sb.Len() > 24_000 {
				sb.WriteString("... [truncated; pass start_line/end_line to read more]\n")
				break
			}
		}
		return sb.String(), false, 0, 0

	case "editor_edit":
		res, err := svc.EditFile(ctx, engine.EditRequest{
			Path:     str("path"),
			OldText:  str("old_text"),
			NewText:  str("new_text"),
			FullFile: flag("full_file"),
			Save:     flag("save"),
		})
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if eng, ok := svc.(*engine.Engine); ok && res != nil {
			for _, h := range eng.AgentFileHunks(res.Path) {
				added += h.NewCount
				deleted += h.OldCount
			}
		}
		out, ie := marshalCap(res)
		return out, ie, added, deleted

	case "workspace_create_file":
		rel, err := svc.CreateWorkspaceFile(ctx, str("path"), str("content"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		lines := len(strings.Split(str("content"), "\n"))
		out, ie := marshalCap(map[string]string{"created": rel})
		return out, ie, lines, 0

	case "workspace_rename_path":
		rel, err := svc.RenameWorkspacePath(ctx, str("old_path"), str("new_path"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]string{"renamed": rel})
		return out, ie, 0, 0

	case "workspace_delete_path":
		if err := svc.DeleteWorkspacePath(ctx, str("path")); err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]string{"deleted": str("path")})
		return out, ie, 0, 0

	case "lsp_diagnostics":
		diags, err := svc.Diagnostics(ctx, str("path"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if len(diags) == 0 {
			return "No diagnostics.", false, 0, 0
		}
		out, ie := marshalCap(diags)
		return out, ie, 0, 0

	case "lsp_hover":
		h, err := svc.Hover(ctx, str("path"), num("line"), num("col"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if h == nil || h.Text == "" {
			return "No hover info.", false, 0, 0
		}
		return h.Text, false, 0, 0

	case "lsp_definition":
		locs, err := svc.Definition(ctx, str("path"), num("line"), num("col"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(locs)
		return out, ie, 0, 0

	case "lsp_references":
		locs, err := svc.References(ctx, str("path"), num("line"), num("col"), flag("include_declaration"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(locs)
		return out, ie, 0, 0

	case "lsp_symbols":
		syms, err := svc.DocumentSymbols(ctx, str("path"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(syms)
		return out, ie, 0, 0

	case "lsp_workspace_symbols":
		syms, err := svc.WorkspaceSymbols(ctx, str("query"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(syms)
		return out, ie, 0, 0

	case "lsp_format":
		res, err := svc.FormatFile(ctx, str("path"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(res)
		return out, ie, 0, 0

	case "lsp_rename":
		files, err := svc.RenameSymbol(ctx, str("path"), num("line"), num("col"), str("new_name"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]any{"updated_files": files})
		return out, ie, 0, 0

	case "go_test_run":
		rep, err := svc.RunTests(ctx, gotools.TestRequest{
			Root:     str("root"),
			Package:  str("package"),
			Run:      str("run"),
			Race:     flag("race"),
			Coverage: flag("coverage"),
		})
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(rep)
		return out, ie, 0, 0

	case "go_build":
		res, err := svc.RunGoCheck(ctx, "build", str("package"), str("root"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(res)
		return out, ie, 0, 0

	case "go_vet":
		res, err := svc.RunGoCheck(ctx, "vet", str("package"), str("root"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(res)
		return out, ie, 0, 0

	case "debug_toggle_breakpoint":
		addedBP, err := svc.ToggleBreakpoint(ctx, str("path"), num("line"), str("condition"), "ai")
		if err != nil {
			return err.Error(), true, 0, 0
		}
		act := "removed"
		if addedBP {
			act = "added"
		}
		return fmt.Sprintf("Breakpoint %s at %s:%d", act, str("path"), num("line")), false, 0, 0

	case "debug_list_breakpoints":
		bps, err := svc.ListBreakpoints(ctx)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(bps)
		return out, ie, 0, 0

	case "debug_launch":
		snap, err := svc.DebugLaunch(ctx, dap.LaunchConfig{
			Mode:    str("mode"),
			Program: str("program"),
			WorkDir: str("root"),
			Args:    strSlice("args"),
		})
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(snap)
		return out, ie, 0, 0

	case "debug_state":
		snap, err := svc.DebugState(ctx)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(snap)
		return out, ie, 0, 0

	case "git_status":
		if rootSel := strings.TrimSpace(str("root")); rootSel != "" {
			st, err := svc.GitStatus(ctx, rootSel)
			if err != nil {
				return err.Error(), true, 0, 0
			}
			out, ie := marshalCap(st)
			return out, ie, 0, 0
		}
		if roots, err := svc.ListWorkspaceRoots(ctx); err == nil && len(roots) > 1 {
			all, err := svc.GitStatusAll(ctx)
			if err != nil {
				return err.Error(), true, 0, 0
			}
			out, ie := marshalCap(map[string]any{"multi_root": true, "roots": all})
			return out, ie, 0, 0
		}
		st, err := svc.GitStatus(ctx, "")
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(st)
		return out, ie, 0, 0

	case "git_diff":
		res, err := svc.GitDiff(ctx, str("path"), flag("staged"), str("root"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(res)
		return out, ie, 0, 0

	case "git_log":
		commits, err := svc.GitLog(ctx, num("limit"), str("query"), str("root"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(commits)
		return out, ie, 0, 0

	case "git_blame":
		lines, err := svc.GitBlame(ctx, str("path"), str("root"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(lines)
		return out, ie, 0, 0

	case "git_stage":
		if err := svc.GitStage(ctx, strSlice("paths"), str("root")); err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]any{"staged": strSlice("paths")})
		return out, ie, 0, 0

	case "git_commit":
		if err := svc.GitCommit(ctx, str("message"), str("root")); err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]string{"committed": str("message")})
		return out, ie, 0, 0

	default:
		return fmt.Sprintf("unknown tool %q", name), true, 0, 0
	}
}

func formatApprovalPreview(meta ToolMeta, argsJSON string) string {
	var raw map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &raw); err != nil {
		return strings.TrimSpace(argsJSON)
	}
	if oldT, ok := raw["old_text"].(string); ok {
		newT, _ := raw["new_text"].(string)
		var sb strings.Builder
		for i, l := range strings.Split(oldT, "\n") {
			if i >= 4 {
				sb.WriteString("  ...\n")
				break
			}
			sb.WriteString("- " + l + "\n")
		}
		for i, l := range strings.Split(newT, "\n") {
			if i >= 4 {
				sb.WriteString("  ...\n")
				break
			}
			sb.WriteString("+ " + l + "\n")
		}
		return strings.TrimSpace(sb.String())
	}
	if meta.Target != "" {
		return meta.Target
	}
	return strings.TrimSpace(argsJSON)
}
