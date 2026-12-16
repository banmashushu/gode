package ai

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gode/internal/config"
)

func TestScanAndImportProjectHistoryClaudeAndCodex(t *testing.T) {
	rootA := filepath.Join(t.TempDir(), "proj-alpha")
	rootB := filepath.Join(t.TempDir(), "proj-beta")
	worktreeA := filepath.Join(t.TempDir(), "proj-alpha-wt")
	for _, d := range []string{rootA, rootB, worktreeA} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate git worktree pointer in worktreeA -> rootA/.git/worktrees/feat1
	if err := os.MkdirAll(filepath.Join(rootA, ".git", "worktrees", "feat1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeA, ".git"), []byte("gitdir: "+filepath.Join(rootA, ".git", "worktrees", "feat1")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build fake ~/.claude/projects
	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	claudeProjA := filepath.Join(claudeDir, "-tmp-proj-alpha")
	claudeProjB := filepath.Join(claudeDir, "-tmp-proj-beta")
	_ = os.MkdirAll(claudeProjA, 0o755)
	_ = os.MkdirAll(claudeProjB, 0o755)

	claudeUUID1 := "11111111-2222-3333-4444-555555555555"
	claudeJSONL1 := strings.Join([]string{
		`{"type":"user","sessionId":"` + claudeUUID1 + `","cwd":"` + filepath.ToSlash(rootA) + `","timestamp":"2026-12-08T08:00:00Z","isMeta":true,"message":{"role":"user","content":"<local-command-caveat>ignore</local-command-caveat>"}}`,
		`{"type":"user","sessionId":"` + claudeUUID1 + `","cwd":"` + filepath.ToSlash(rootA) + `","timestamp":"2026-12-08T08:00:01Z","message":{"role":"user","content":"<project_knowledge>\nshared context\n</project_knowledge>\n\n帮我重构 Go HTTP 路由中间件"}}`,
		`{"type":"assistant","sessionId":"` + claudeUUID1 + `","cwd":"` + filepath.ToSlash(rootA) + `","timestamp":"2026-12-08T08:00:05Z","message":{"role":"assistant","model":"claude-opus-4-6","usage":{"input_tokens":120,"output_tokens":80,"cache_read_input_tokens":18000,"cache_creation_input_tokens":880},"content":[{"type":"thinking","thinking":"先看看路由文件"},{"type":"tool_use","id":"tu1","name":"Read","input":{"file_path":"router.go"}},{"type":"text","text":"已完成 router.go 审阅。"}]}}`,
		`{"type":"user","sessionId":"` + claudeUUID1 + `","cwd":"` + filepath.ToSlash(rootA) + `","timestamp":"2026-12-08T08:00:06Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"package router"}]}}`,
	}, "\n") + "\n"
	_ = os.WriteFile(filepath.Join(claudeProjA, claudeUUID1+".jsonl"), []byte(claudeJSONL1), 0o644)

	// Subagent file (non-UUID) MUST be ignored!
	_ = os.WriteFile(filepath.Join(claudeProjA, "agent-sub123.jsonl"), []byte(claudeJSONL1), 0o644)

	// Other project Claude conversation
	claudeUUID2 := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	claudeJSONL2 := `{"type":"user","sessionId":"` + claudeUUID2 + `","cwd":"` + filepath.ToSlash(rootB) + `","timestamp":"2026-12-07T10:00:00Z","message":{"role":"user","content":"修复 Beta 服务内存泄漏"}}` + "\n"
	_ = os.WriteFile(filepath.Join(claudeProjB, claudeUUID2+".jsonl"), []byte(claudeJSONL2), 0o644)

	// Build fake ~/.codex/sessions (including a worktree session matching rootA + a subagent to skip)
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	codexDayDir := filepath.Join(codexHome, "sessions", "2026", "12", "08")
	_ = os.MkdirAll(codexDayDir, 0o755)

	codexID1 := "codex-019d-worktree"
	codexJSONL1 := strings.Join([]string{
		`{"timestamp":"2026-12-08T09:00:00Z","type":"session_meta","payload":{"id":"` + codexID1 + `","timestamp":"2026-12-08T09:00:00Z","cwd":"` + filepath.ToSlash(worktreeA) + `","source":"cli"}}`,
		`{"timestamp":"2026-12-08T09:00:01Z","type":"turn_context","payload":{"cwd":"` + filepath.ToSlash(worktreeA) + `","model":"gpt-5.4"}}`,
		`{"timestamp":"2026-12-08T09:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for repo\nskip me"}]}}`,
		`{"timestamp":"2026-12-08T09:00:03Z","type":"event_msg","payload":{"type":"user_message","message":"为 auth 包补充并发单元测试"}}`,
		`{"timestamp":"2026-12-08T09:00:04Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"fc1","arguments":"{\"cmd\":\"go test ./auth/...\"}"}}`,
		`{"timestamp":"2026-12-08T09:00:05Z","type":"response_item","payload":{"type":"function_call_output","call_id":"fc1","output":"ok auth 0.05s"}}`,
		`{"timestamp":"2026-12-08T09:00:06Z","type":"event_msg","payload":{"type":"agent_message","message":"已补充 auth 并发测试并通过 -race 验证。"}}`,
		`{"timestamp":"2026-12-08T09:00:07Z","type":"event_msg","payload":{"type":"token_count","info":{"model_context_window":258400,"last_token_usage":{"input_tokens":31200,"output_tokens":450,"total_tokens":31650},"total_token_usage":{"input_tokens":48000,"output_tokens":900,"total_tokens":48900}}}}`,
	}, "\n") + "\n"
	_ = os.WriteFile(filepath.Join(codexDayDir, "rollout-2026-12-08-worktree.jsonl"), []byte(codexJSONL1), 0o644)

	// Subagent Codex rollout MUST be ignored!
	codexSub := `{"timestamp":"2026-12-08T09:10:00Z","type":"session_meta","payload":{"id":"codex-sub","cwd":"` + filepath.ToSlash(rootA) + `","parent_thread_id":"codex-019d-worktree","source":"subagent"}}` + "\n" +
		`{"timestamp":"2026-12-08T09:10:01Z","type":"event_msg","payload":{"type":"user_message","message":"subagent task"}}` + "\n"
	_ = os.WriteFile(filepath.Join(codexDayDir, "rollout-subagent.jsonl"), []byte(codexSub), 0o644)

	// 1. Scan external sessions scoped to rootA.
	scanned := ScanExternalSessions(context.Background(), ScanHistoryOptions{
		ClaudeProjectsDir: claudeDir,
		CodexHomeDir:      codexHome,
		WorkspaceRoots:    []string{rootA},
	})
	if len(scanned) != 3 {
		t.Fatalf("expected 3 scanned sessions (skipping subagents), got %d: %+v", len(scanned), scanned)
	}

	var curCount, otherCount int
	var claudeExt, codexExt ExternalSession
	for _, s := range scanned {
		if s.MatchesCurrentProject {
			curCount++
		} else {
			otherCount++
		}
		if s.ExternalID == claudeUUID1 {
			claudeExt = s
		}
		if s.ExternalID == codexID1 {
			codexExt = s
		}
	}
	if curCount != 2 || otherCount != 1 {
		t.Fatalf("expected 2 current-project matches (incl. git worktree) and 1 other, got cur=%d other=%d (%+v)", curCount, otherCount, scanned)
	}
	if claudeExt.Model != "claude-opus-4-6" || claudeExt.TurnCount != 1 || !strings.HasPrefix(claudeExt.Title, "帮我重构 Go HTTP") {
		t.Fatalf("unexpected claude summary (expected <project_knowledge> stripped from title): %+v", claudeExt)
	}
	if codexExt.Model != "gpt-5.4" || !codexExt.MatchesCurrentProject || !strings.Contains(codexExt.Title, "auth") {
		t.Fatalf("unexpected codex worktree summary: %+v", codexExt)
	}

	// Verify grouping puts current project first.
	groups := GroupExternalSessionsByProject(scanned)
	if len(groups) < 2 || !groups[0].MatchesCurrent {
		t.Fatalf("expected current project group first, got %+v", groups)
	}

	// 2. Import into Manager & verify idempotency + full message fidelity!
	store := NewSessionStore(filepath.Join(t.TempDir(), "sessions"))
	mgr := NewManager(nil, store, nil)
	mgr.SyncBackends(config.DefaultAISettings(), "")
	mgr.SetDiscoveredACP([]DiscoveredACP{
		{ID: "acp:codex-acp", Name: "Codex (ACP)", Path: "/usr/local/bin/codex-acp", Enabled: true},
	})

	sess1, existed, err := mgr.ImportExternalSession(claudeExt, rootA)
	if err != nil || existed || sess1 == nil {
		t.Fatalf("ImportExternalSession claude failed: sess=%v existed=%v err=%v", sess1, existed, err)
	}
	if sess1.CLISessionID != claudeUUID1 || sess1.ImportedFrom != ExternalSourceClaude || sess1.BackendID != "claude_cli" {
		t.Fatalf("unexpected imported claude metadata: %+v", sess1)
	}
	if len(sess1.Messages) != 2 || sess1.InputTokens != 120 || sess1.OutputTokens != 80 {
		t.Fatalf("unexpected imported claude messages/tokens: %+v", sess1)
	}
	if sess1.ContextUsed != 19000 || sess1.ContextWindow != 200000 {
		t.Fatalf("expected imported claude ContextUsed=19000 ContextWindow=200000, got %d/%d", sess1.ContextUsed, sess1.ContextWindow)
	}
	// Verify assistant blocks reconstructed thinking + tool (with paired output!) + text.
	asst := sess1.Messages[1]
	if len(asst.Blocks) != 3 || asst.Blocks[0].Type != "thinking" || asst.Blocks[1].Type != "tool" || asst.Blocks[1].Tool.Output != "package router" || asst.Blocks[2].Type != "text" {
		t.Fatalf("unexpected reconstructed claude assistant blocks: %+v", asst.Blocks)
	}

	// Re-importing the exact same session must be idempotent!
	sess1Again, existedAgain, err := mgr.ImportExternalSession(claudeExt, rootA)
	if err != nil || !existedAgain || sess1Again.ID != sess1.ID {
		t.Fatalf("expected idempotent re-import returning %s, got sess=%v existed=%v err=%v", sess1.ID, sess1Again, existedAgain, err)
	}

	// Batch import [claudeExt, codexExt]: 1 skipped (already imported), 1 newly imported (Codex -> routed to acp:codex-acp)!
	impCount, skipCount, lastSess, err := mgr.ImportExternalSessionsBatch([]ExternalSession{claudeExt, codexExt}, rootA)
	if err != nil || impCount != 1 || skipCount != 1 || lastSess == nil {
		t.Fatalf("batch import unexpected result: imp=%d skip=%d last=%v err=%v", impCount, skipCount, lastSess, err)
	}
	if lastSess.BackendID != "acp:codex-acp" || lastSess.CLISessionID != codexID1 || lastSess.ImportedFrom != ExternalSourceCodex || len(lastSess.Messages) != 2 {
		t.Fatalf("unexpected imported codex session (expected CLISessionID=%q for native session/load): %+v", codexID1, lastSess)
	}
	if len(lastSess.Messages[1].Blocks) < 2 || lastSess.Messages[1].Blocks[0].Type != "tool" || lastSess.Messages[1].Blocks[0].Tool.Output != "ok auth 0.05s" {
		t.Fatalf("unexpected imported codex assistant blocks: %+v", lastSess.Messages[1].Blocks)
	}
	if lastSess.ContextUsed != 31200 || lastSess.ContextWindow != 258400 || lastSess.InputTokens != 48000 || lastSess.OutputTokens != 900 {
		t.Fatalf("expected imported codex context/token stats populated, got used=%d win=%d in=%d out=%d",
			lastSess.ContextUsed, lastSess.ContextWindow, lastSess.InputTokens, lastSess.OutputTokens)
	}

	// Re-scanning with ExistingSessions flags both imported sessions as AlreadyImported!
	rescan := ScanExternalSessions(context.Background(), ScanHistoryOptions{
		ClaudeProjectsDir: claudeDir,
		CodexHomeDir:      codexHome,
		WorkspaceRoots:    []string{rootA},
		ExistingSessions:  store.List("", ""),
	})
	importedMarked := 0
	for _, s := range rescan {
		if s.AlreadyImported {
			importedMarked++
		}
	}
	if importedMarked != 2 {
		t.Fatalf("expected 2 sessions marked AlreadyImported on rescan, got %d (%+v)", importedMarked, rescan)
	}
}

func TestImportedClaudeEditNeedsReceipt(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "test.jsonl")
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"Update two files"}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"edit1","name":"Edit","input":{"file_path":"one.go"}},{"type":"tool_use","id":"edit2","name":"Edit","input":{"file_path":"two.go"}}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"edit1","content":"applied"}]}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := loadClaudeExternalSession(ExternalSession{FilePath: path, WorkspaceRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Messages) != 2 || len(s.Messages[1].Blocks) != 2 {
		t.Fatal("missing imported tool blocks")
	}
	blocks := s.Messages[1].Blocks
	if blocks[0].Tool.Outcome != "done" || blocks[1].Tool.Outcome != "" {
		t.Fatal("only a matching tool result confirms a write")
	}
}
