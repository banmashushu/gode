package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gode/internal/engine"
)

// reservedBuiltinTools lists built-in Gode IDE MCP tool names that plugins are
// never permitted to shadow or override.
var reservedBuiltinTools = map[string]bool{
	"workspace_roots": true, "workspace_files": true, "workspace_search": true, "update_plan": true,
	"workspace_create_file": true, "workspace_rename_path": true, "workspace_delete_path": true,
	"workspace_windows": true, "workspace_select": true,
	"editor_context": true, "editor_open": true, "editor_read": true, "editor_edit": true, "editor_save": true,
	"lsp_diagnostics": true, "lsp_hover": true, "lsp_definition": true, "lsp_type_definition": true,
	"lsp_references": true, "lsp_implementations": true, "lsp_symbols": true, "lsp_workspace_symbols": true,
	"lsp_format": true, "lsp_rename": true, "lsp_code_actions": true, "lsp_apply_code_action": true,
	"lsp_call_hierarchy": true, "lsp_type_hierarchy": true,
	"debug_toggle_breakpoint": true, "debug_list_breakpoints": true, "debug_launch": true,
	"debug_state": true, "debug_control": true, "debug_eval": true, "debug_select_frame": true,
	"debug_attach": true, "debug_processes": true, "debug_select_thread": true,
	"debug_set_variable": true, "debug_watch": true, "debug_goroutine_dump": true,
	"go_test_run": true, "go_profile": true, "go_build": true, "go_vet": true,
	"deps_list": true, "deps_sync": true, "deps_vulncheck": true,
	"git_status": true, "git_diff": true, "git_log": true, "git_blame": true, "git_stage": true, "git_commit": true,
	"pr_list": true, "pr_get": true, "pr_add_comment": true, "pr_add_inline_comment": true, "pr_submit_review": true,
}

// registerPluginTools dynamically mounts MCP tools exported by enabled Gode
// plugins onto srv, enforcing the same Passenger permission policy and live
// MCP Activity Log recording as built-in IDE tools.
func registerPluginTools(srv *mcp.Server, svc engine.Service, provider PluginToolProvider) {
	if srv == nil || provider == nil {
		return
	}
	listCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defs := provider.ListAllMCPTools(listCtx)
	cancel()
	if len(defs) == 0 {
		return
	}
	source, skipExternalPerm := serviceCallPolicy(svc)

	for _, def := range defs {
		toolDef := def
		toolName := strings.TrimSpace(toolDef.Name)
		if toolName == "" || reservedBuiltinTools[toolName] {
			continue
		}
		var schemaObj any
		if len(toolDef.InputSchema) > 0 {
			_ = json.Unmarshal(toolDef.InputSchema, &schemaObj)
		}
		if schemaObj == nil {
			schemaObj = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		mcpTool := &mcp.Tool{
			Name:        toolDef.Name,
			Meta:        mcp.Meta{"anthropic/alwaysLoad": false},
			Description: toolDef.Description,
			InputSchema: schemaObj,
		}
		srv.AddTool(mcpTool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			start := time.Now()
			var rawArgs json.RawMessage
			if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
				rawArgs = req.Params.Arguments
			}
			argsStr := strings.TrimSpace(string(rawArgs))
			if argsStr == "null" || argsStr == "{}" {
				argsStr = ""
			}
			if toolDef.Risk != "" && !skipExternalPerm {
				if err := svc.RequestMCPPermission(ctx, toolDef.Name, toolDef.Risk, argsStr); err != nil {
					status := "error"
					if strings.Contains(err.Error(), "denied") {
						status = "denied"
					}
					_ = svc.RecordMCPCall(context.Background(), engine.MCPCallRecord{
						Tool:       toolDef.Name,
						Args:       argsStr,
						DurationMs: time.Since(start).Milliseconds(),
						Status:     status,
						Source:     source,
						Error:      err.Error(),
					})
					return errResult(err), nil
				}
			}

			res, err := provider.CallPluginMCPTool(ctx, toolDef.Name, rawArgs)
			rec := engine.MCPCallRecord{
				Tool:       toolDef.Name,
				Args:       argsStr,
				DurationMs: time.Since(start).Milliseconds(),
				Status:     "ok",
				Source:     source,
			}
			if err != nil {
				rec.Status = "error"
				rec.Error = err.Error()
				_ = svc.RecordMCPCall(context.Background(), rec)
				return errResult(err), nil
			}
			if res.IsError {
				rec.Status = "error"
			}
			_ = svc.RecordMCPCall(context.Background(), rec)

			contents := make([]mcp.Content, 0, len(res.Content))
			for _, c := range res.Content {
				contents = append(contents, &mcp.TextContent{Text: c.Text})
			}
			if len(contents) == 0 {
				contents = append(contents, &mcp.TextContent{Text: "{}"})
			}
			return &mcp.CallToolResult{
				Content: contents,
				IsError: res.IsError,
			}, nil
		})
	}
}
