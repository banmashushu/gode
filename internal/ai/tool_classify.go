package ai

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ToolMeta describes how one tool call should be displayed and grouped in the AI sidebar.
type ToolMeta struct {
	CanonicalName string // stripped of "mcp__gode__" prefix when applicable
	Category      string // "read", "search", "lsp", "git_read", "edit", "test", "debug", "exec", "git_write"
	Verb          string // concise Chinese action verb for UI card
	Target        string // concise target summary (file:line, query, package, etc.)
	FilePath      string // file path if this tool targeted a specific workspace file
	ReadOnly      bool   // true -> eligible for consecutive read-only collapsing
}

// ClassifyTool normalizes a tool name (whether direct engine.Service tool name,
// "mcp__gode__*" MCP name, or Claude CLI native tool name) and extracts human-readable
// display metadata from its JSON input arguments.
func ClassifyTool(rawName, inputJSON string) ToolMeta {
	canon := strings.TrimSpace(rawName)
	canon = strings.TrimPrefix(canon, "mcp__gode__")

	var args map[string]any
	if strings.TrimSpace(inputJSON) != "" {
		_ = json.Unmarshal([]byte(inputJSON), &args)
	}
	strArg := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k]; ok {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
		return ""
	}
	intArg := func(keys ...string) int {
		for _, k := range keys {
			if v, ok := args[k]; ok {
				if f, ok := v.(float64); ok {
					return int(f)
				}
			}
		}
		return 0
	}

	path := strArg("path", "file_path", "old_path", "new_path")
	line := intArg("line", "start_line")
	pathWithLine := path
	if path != "" && line > 0 {
		pathWithLine = fmt.Sprintf("%s:%d", path, line)
	}

	switch canon {
	// --- Read-only workspace / file tools ---
	case "load_skill":
		return ToolMeta{CanonicalName: canon, Category: "read", Verb: "读取技能", Target: strArg("name"), ReadOnly: true}
	case "workspace_roots":
		return ToolMeta{CanonicalName: canon, Category: "read", Verb: "查看工作区根目录", ReadOnly: true}
	case "workspace_files", "Glob", "LS":
		target := strArg("root", "pattern", "path")
		return ToolMeta{CanonicalName: canon, Category: "read", Verb: "列出文件", Target: target, ReadOnly: true}
	case "editor_context":
		return ToolMeta{CanonicalName: canon, Category: "read", Verb: "获取编辑器状态", ReadOnly: true}
	case "editor_read", "editor_open", "Read":
		target := pathWithLine
		if endLine := intArg("end_line"); path != "" && line > 0 && endLine >= line {
			target = fmt.Sprintf("%s:L%d-%d", path, line, endLine)
		}
		return ToolMeta{CanonicalName: canon, Category: "read", Verb: "读取文件", Target: target, FilePath: path, ReadOnly: true}
	case "workspace_search", "Grep":
		q := strArg("query", "pattern")
		if root := strArg("root"); root != "" && q != "" {
			q = fmt.Sprintf("%q (%s)", q, root)
		} else if q != "" {
			q = fmt.Sprintf("%q", q)
		}
		return ToolMeta{CanonicalName: canon, Category: "search", Verb: "搜索代码", Target: q, ReadOnly: true}

	// --- Read-only LSP tools ---
	case "lsp_diagnostics":
		target := path
		if target == "" {
			target = strArg("root")
		}
		return ToolMeta{CanonicalName: canon, Category: "lsp", Verb: "检查诊断", Target: target, FilePath: path, ReadOnly: true}
	case "lsp_hover":
		return ToolMeta{CanonicalName: canon, Category: "lsp", Verb: "查看类型", Target: pathWithLine, FilePath: path, ReadOnly: true}
	case "lsp_definition", "lsp_type_definition":
		return ToolMeta{CanonicalName: canon, Category: "lsp", Verb: "查阅定义", Target: pathWithLine, FilePath: path, ReadOnly: true}
	case "lsp_references":
		return ToolMeta{CanonicalName: canon, Category: "lsp", Verb: "查阅引用", Target: pathWithLine, FilePath: path, ReadOnly: true}
	case "lsp_implementations":
		return ToolMeta{CanonicalName: canon, Category: "lsp", Verb: "查找实现", Target: pathWithLine, FilePath: path, ReadOnly: true}
	case "lsp_symbols":
		return ToolMeta{CanonicalName: canon, Category: "lsp", Verb: "读取符号", Target: path, FilePath: path, ReadOnly: true}
	case "lsp_workspace_symbols":
		return ToolMeta{CanonicalName: canon, Category: "lsp", Verb: "搜索符号", Target: strArg("query"), ReadOnly: true}
	case "lsp_code_actions":
		return ToolMeta{CanonicalName: canon, Category: "lsp", Verb: "查询快速修复", Target: pathWithLine, FilePath: path, ReadOnly: true}

	// --- Read-only Git & Debug inspection ---
	case "git_status":
		return ToolMeta{CanonicalName: canon, Category: "git_read", Verb: "查看 Git 状态", Target: strArg("root"), ReadOnly: true}
	case "git_diff":
		return ToolMeta{CanonicalName: canon, Category: "git_read", Verb: "查看 Git Diff", Target: path, FilePath: path, ReadOnly: true}
	case "git_log":
		return ToolMeta{CanonicalName: canon, Category: "git_read", Verb: "查看提交历史", Target: strArg("root", "query"), ReadOnly: true}
	case "git_blame":
		return ToolMeta{CanonicalName: canon, Category: "git_read", Verb: "查看 Blame", Target: path, FilePath: path, ReadOnly: true}
	case "pr_list":
		return ToolMeta{CanonicalName: canon, Category: "git_read", Verb: "查看 PR 列表", Target: strArg("state", "query"), ReadOnly: true}
	case "pr_get":
		num := intArg("pr_number", "number")
		tgt := ""
		if num > 0 {
			tgt = fmt.Sprintf("#%d", num)
		}
		return ToolMeta{CanonicalName: canon, Category: "git_read", Verb: "查看 PR 详情", Target: tgt, ReadOnly: true}
	case "pr_add_comment":
		num := intArg("pr_number", "number")
		tgt := fmt.Sprintf("PR #%d", num)
		return ToolMeta{CanonicalName: canon, Category: "git_write", Verb: "发表 PR 评论", Target: tgt, ReadOnly: false}
	case "pr_add_inline_comment":
		num := intArg("pr_number", "number")
		tgt := fmt.Sprintf("PR #%d %s", num, pathWithLine)
		return ToolMeta{CanonicalName: canon, Category: "git_write", Verb: "添加 PR 行内评论", Target: strings.TrimSpace(tgt), FilePath: path, ReadOnly: false}
	case "pr_submit_review":
		num := intArg("pr_number", "number")
		ev := strArg("event")
		tgt := strings.TrimSpace(fmt.Sprintf("PR #%d %s", num, ev))
		return ToolMeta{CanonicalName: canon, Category: "git_write", Verb: "提交 PR 审批", Target: tgt, ReadOnly: false}
	case "debug_list_breakpoints", "debug_state":
		return ToolMeta{CanonicalName: canon, Category: "read", Verb: "查看调试状态", ReadOnly: true}
	case "update_plan", "TodoWrite", "update_steps":
		return ToolMeta{CanonicalName: canon, Category: "plan", Verb: "更新任务计划", ReadOnly: true}
	case "TaskCreate":
		return ToolMeta{CanonicalName: canon, Category: "plan", Verb: "创建任务步骤", Target: strArg("subject", "title"), ReadOnly: true}
	case "TaskUpdate":
		return ToolMeta{CanonicalName: canon, Category: "plan", Verb: "更新任务进度", Target: strArg("subject", "status"), ReadOnly: true}
	case "TaskList", "TaskGet":
		return ToolMeta{CanonicalName: canon, Category: "plan", Verb: "查看任务列表", ReadOnly: true}
	case "EnterPlanMode":
		return ToolMeta{CanonicalName: canon, Category: "plan", Verb: "进入规划模式", ReadOnly: true}
	case "ExitPlanMode":
		return ToolMeta{CanonicalName: canon, Category: "plan", Verb: "提交实施规划", ReadOnly: true}
	case "ask_user_question", "AskUserQuestion":
		return ToolMeta{CanonicalName: canon, Category: "meta", Verb: "等待用户回答", Target: strArg("header", "question"), ReadOnly: true}

	// --- Side-effect / mutating tools ---
	case "editor_edit", "Edit":
		return ToolMeta{CanonicalName: canon, Category: "edit", Verb: "编辑缓冲", Target: path, FilePath: path, ReadOnly: false}
	case "editor_save":
		return ToolMeta{CanonicalName: canon, Category: "edit", Verb: "保存文件", Target: path, FilePath: path, ReadOnly: false}
	case "workspace_create_file", "Write":
		return ToolMeta{CanonicalName: canon, Category: "edit", Verb: "新建文件", Target: path, FilePath: path, ReadOnly: false}
	case "workspace_rename_path":
		newP := strArg("new_path")
		target := path
		if newP != "" {
			target = path + " → " + newP
		}
		return ToolMeta{CanonicalName: canon, Category: "edit", Verb: "重命名路径", Target: target, FilePath: newP, ReadOnly: false}
	case "workspace_delete_path":
		return ToolMeta{CanonicalName: canon, Category: "edit", Verb: "删除路径", Target: path, FilePath: path, ReadOnly: false}
	case "lsp_format":
		return ToolMeta{CanonicalName: canon, Category: "edit", Verb: "格式化代码", Target: path, FilePath: path, ReadOnly: false}
	case "lsp_rename":
		newName := strArg("new_name")
		target := pathWithLine
		if newName != "" {
			target = fmt.Sprintf("%s → %s", pathWithLine, newName)
		}
		return ToolMeta{CanonicalName: canon, Category: "edit", Verb: "LSP 重命名", Target: target, FilePath: path, ReadOnly: false}
	case "lsp_apply_code_action":
		return ToolMeta{CanonicalName: canon, Category: "edit", Verb: "应用快速修复", Target: strArg("title", "path"), FilePath: path, ReadOnly: false}

	case "go_test_run":
		pkg := strArg("package")
		if pkg == "" {
			pkg = "./..."
		}
		if root := strArg("root"); root != "" {
			pkg = root + ": " + pkg
		}
		return ToolMeta{CanonicalName: canon, Category: "test", Verb: "运行测试", Target: "go test " + pkg, ReadOnly: false}
	case "go_build":
		pkg := strArg("package")
		if pkg == "" {
			pkg = "./..."
		}
		return ToolMeta{CanonicalName: canon, Category: "test", Verb: "编译检查", Target: "go build " + pkg, ReadOnly: false}
	case "go_vet":
		pkg := strArg("package")
		if pkg == "" {
			pkg = "./..."
		}
		return ToolMeta{CanonicalName: canon, Category: "test", Verb: "静态检查", Target: "go vet " + pkg, ReadOnly: false}
	case "go_profile":
		return ToolMeta{CanonicalName: canon, Category: "test", Verb: "性能采样", Target: strArg("kind", "package"), ReadOnly: false}

	case "debug_toggle_breakpoint":
		return ToolMeta{CanonicalName: canon, Category: "debug", Verb: "设置断点", Target: pathWithLine, FilePath: path, ReadOnly: false}
	case "debug_launch", "debug_control", "debug_eval", "debug_select_frame":
		return ToolMeta{CanonicalName: canon, Category: "debug", Verb: "调试操作", Target: strArg("program", "action", "expression"), ReadOnly: false}

	case "git_stage":
		target := strArg("root")
		if rawPaths, ok := args["paths"].([]any); ok && len(rawPaths) > 0 {
			var shown []string
			for _, item := range rawPaths {
				if s, ok := item.(string); ok && s != "" {
					shown = append(shown, s)
				}
			}
			if len(shown) > 0 {
				joined := strings.Join(shown, ", ")
				if target != "" {
					target = target + ": " + joined
				} else {
					target = joined
				}
			}
		}
		return ToolMeta{CanonicalName: canon, Category: "git_write", Verb: "暂存变更", Target: truncatePreview(target, 120), ReadOnly: false}
	case "git_commit":
		return ToolMeta{CanonicalName: canon, Category: "git_write", Verb: "提交 Git", Target: strArg("message"), ReadOnly: false}

	case "Skill":
		return ToolMeta{CanonicalName: canon, Category: "exec", Verb: "调用技能", Target: strArg("skill", "name")}
	case "ToolSearch":
		return ToolMeta{CanonicalName: canon, Category: "exec", Verb: "查找工具", Target: truncatePreview(strArg("query"), 90)}
	case "Bash":
		cmd := strArg("command")
		return ToolMeta{CanonicalName: canon, Category: "exec", Verb: "执行命令", Target: truncatePreview(cmd, 64), ReadOnly: false}

	default:
		return ToolMeta{CanonicalName: canon, Category: "exec", Verb: canon, Target: pathWithLine, FilePath: path, ReadOnly: false}
	}
}

// IsCommand includes ACP's execute kind, even when the tool is named
// after a human-readable description.
func (t *ToolCallBlock) IsCommand() bool {
	return isCommandTool(t.Name, t.ToolKind)
}

// CommandText returns the exact script, or an argv representation for
// display only. Never join arguments into a shell script or copy unrelated
// fields (e.g. env, stdin) as part of the command.
func (t *ToolCallBlock) CommandText() (text string, shell bool) {
	if !t.IsCommand() {
		return "", false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(t.InputJSON), &fields) != nil {
		return "", false
	}
	var raw json.RawMessage
	for _, key := range commandInputKeys {
		if v := fields[key]; len(v) > 0 && string(v) != "null" {
			raw = v
			break
		}
	}
	for _, key := range []string{"args", "argv"} {
		if args := fields[key]; len(args) > 0 && string(args) != "null" {
			if raw == nil {
				return string(args), false
			}
			return `{"command":` + string(raw) + `,"` + key + `":` + string(args) + `}`, false
		}
	}
	if json.Unmarshal(raw, &text) == nil {
		return text, true
	}
	if len(raw) > 0 && raw[0] == '[' {
		return string(raw), false
	}
	return "", false
}

// SummarizeReadOnlyTools builds the compact 1-line summary for a collapsed group
// of consecutive read-only tool calls (e.g. "已探索 4 个文件 · 2 次 LSP 查询 · 1 次搜索").
func SummarizeReadOnlyTools(tools []*ToolCallBlock) string {
	var reads, searches, lsps, gits, plans, others int
	for _, t := range tools {
		if t == nil {
			continue
		}
		meta := ClassifyTool(t.Name, "")
		switch meta.Category {
		case "read":
			reads++
		case "search":
			searches++
		case "lsp":
			lsps++
		case "git_read":
			gits++
		case "plan":
			plans++
		default:
			others++
		}
	}
	var parts []string
	if reads > 0 {
		parts = append(parts, fmt.Sprintf("探索了 %d 个文件/目录", reads))
	}
	if lsps > 0 {
		parts = append(parts, fmt.Sprintf("%d 次 LSP 查询", lsps))
	}
	if searches > 0 {
		parts = append(parts, fmt.Sprintf("%d 次搜索", searches))
	}
	if gits > 0 {
		parts = append(parts, fmt.Sprintf("%d 次 Git 查询", gits))
	}
	if plans > 0 {
		if len(parts) == 0 && others == 0 && plans == 1 {
			if len(tools) == 1 && tools[0] != nil {
				if verb := ClassifyTool(tools[0].Name, "").Verb; verb != "" {
					return verb
				}
			}
			return "更新任务计划"
		}
		parts = append(parts, fmt.Sprintf("更新了 %d 次任务进度", plans))
	}
	if others > 0 {
		parts = append(parts, fmt.Sprintf("%d 次只读查询", others))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("执行了 %d 次只读探索", len(tools))
	}
	return strings.Join(parts, " · ")
}
