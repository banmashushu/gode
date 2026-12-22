package ai

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"gode/internal/engine"
)

func TestBuildClaudeArgsMultiRootAndModes(t *testing.T) {
	roots := []engine.WorkspaceRoot{
		{Name: "alpha", Dir: "/ws/alpha"},
		{Name: "beta", Dir: "/ws/beta"},
	}

	// Agent mode with resume + fork + multi-root + model.
	agentArgs := BuildClaudeArgs(TurnRequest{
		Mode:           ModeAgent,
		CLISessionID:   "cli-sess-123",
		ForkCLISession: true,
		Model:          "sonnet",
		PrimaryRoot:    "/ws/alpha",
		WorkspaceRoots: roots,
		ScopeRoot:      "beta",
	}, "/tmp/mcp.json", "")

	hasPair := func(args []string, flag, val string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag && args[i+1] == val {
				return true
			}
		}
		return false
	}
	if !slices.Contains(agentArgs, "-p") || !hasPair(agentArgs, "--output-format", "stream-json") ||
		!slices.Contains(agentArgs, "--include-partial-messages") {
		t.Fatalf("missing required streaming flags: %v", agentArgs)
	}
	if !hasPair(agentArgs, "--mcp-config", "/tmp/mcp.json") {
		t.Fatalf("missing --mcp-config: %v", agentArgs)
	}
	if !hasPair(agentArgs, "--add-dir", "/ws/beta") {
		t.Fatalf("expected secondary root passed via --add-dir: %v", agentArgs)
	}
	if !hasPair(agentArgs, "--allowedTools", "mcp__gode__*") {
		t.Fatalf("expected mcp__gode__* allowed in Agent mode: %v", agentArgs)
	}
	if !hasPair(agentArgs, "--disallowedTools", claudeAgentDisallowedTools) {
		t.Fatalf("expected native write tools disallowed in Agent mode: %v", agentArgs)
	}
	if !hasPair(agentArgs, "--resume", "cli-sess-123") || !slices.Contains(agentArgs, "--fork-session") {
		t.Fatalf("expected --resume + --fork-session: %v", agentArgs)
	}
	if !hasPair(agentArgs, "--model", "sonnet") {
		t.Fatalf("expected --model sonnet: %v", agentArgs)
	}

	// Plan mode enforces read-only permission-mode and blocks mutating MCP + native tools.
	planArgs := BuildClaudeArgs(TurnRequest{
		Mode:           ModePlan,
		PrimaryRoot:    "/ws/alpha",
		WorkspaceRoots: roots,
	}, "/tmp/mcp.json", "")
	if !hasPair(planArgs, "--permission-mode", "plan") {
		t.Fatalf("expected --permission-mode plan: %v", planArgs)
	}
	if !hasPair(planArgs, "--disallowedTools", claudeReadOnlyDisallowedTools) {
		t.Fatalf("expected read-only disallowedTools in Plan mode: %v", planArgs)
	}

	// DisableTools utility mode skips MCP startup and disables tools/slash commands for fast one-shot replies.
	utilArgs := BuildClaudeArgs(TurnRequest{
		Mode:         ModeAsk,
		Approval:     ApprovalReadOnly,
		PrimaryRoot:  "/ws/alpha",
		DisableTools: true,
	}, "/tmp/mcp.json", "")
	if slices.Contains(utilArgs, "--mcp-config") || !slices.Contains(utilArgs, "--no-session-persistence") {
		t.Fatalf("expected a private utility session with no MCP: %v", utilArgs)
	}
	if !hasPair(utilArgs, "--tools", "") || !slices.Contains(utilArgs, "--strict-mcp-config") ||
		!slices.Contains(utilArgs, "--disable-slash-commands") || !hasPair(utilArgs, "--permission-mode", "dontAsk") {
		t.Fatalf("expected fast zero-tool utility flags: %v", utilArgs)
	}
}

func TestClaudeStreamParserFullLifecycleAndDedup(t *testing.T) {
	var events []Event
	p := newClaudeStreamParser(func(ev Event) {
		events = append(events, ev)
	})

	lines := []string{
		`{"type":"system","subtype":"init","session_id":"sess-abc","model":"claude-sonnet-4-6"}`,
		`{"type":"stream_event","event":{"type":"message_start"}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Inspecting beta"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_stop","index":0}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"mcp__gode__lsp_references"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"beta/beta.go\",\"line\":5}"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_stop","index":1}}`,
		// Full assistant envelope repeats thinking + tool_use -> parser MUST NOT duplicate!
		`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"Inspecting beta"},{"type":"tool_use","id":"toolu_1","name":"mcp__gode__lsp_references","input":{"path":"beta/beta.go","line":5}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"2 usages found","is_error":false}]}}`,
		`{"type":"stream_event","event":{"type":"message_start"}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Fixed "}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"overflow."}}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Fixed overflow."}]}}`,
		`{"type":"result","session_id":"sess-abc","is_error":false,"total_cost_usd":0.012,"usage":{"input_tokens":500,"output_tokens":120}}`,
	}
	for _, l := range lines {
		p.FeedLine(l)
	}

	var thinking, text strings.Builder
	toolStarts, toolDones, dones := 0, 0, 0
	gotSession := ""
	for _, ev := range events {
		switch ev.Kind {
		case EventSessionInit:
			gotSession = ev.CLISessionID
		case EventThinkingDelta:
			thinking.WriteString(ev.Text)
		case EventTextDelta:
			text.WriteString(ev.Text)
		case EventToolStart:
			toolStarts++
			if ev.ToolName != "lsp_references" || !ev.ReadOnly || ev.Target != "beta/beta.go:5" {
				t.Fatalf("unexpected tool start event: %+v", ev)
			}
		case EventToolDone:
			toolDones++
			if ev.Output != "2 usages found" || ev.IsError {
				t.Fatalf("unexpected tool done event: %+v", ev)
			}
		case EventDone:
			dones++
		}
	}
	if gotSession != "sess-abc" {
		t.Fatalf("CLISessionID = %q, want sess-abc", gotSession)
	}
	if thinking.String() != "Inspecting beta" {
		t.Fatalf("thinking duplicated or wrong: %q", thinking.String())
	}
	if text.String() != "Fixed overflow." {
		t.Fatalf("text duplicated or wrong: %q", text.String())
	}
	if toolStarts != 1 || toolDones != 1 || dones != 1 {
		t.Fatalf("counts starts=%d dones=%d doneEv=%d, want 1/1/1", toolStarts, toolDones, dones)
	}
}

func TestClaudeCLIBackendFakeProcessResumeQueueAndCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake claude CLI test runs on Unix")
	}

	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644)

	// Fake `claude` script: verifies --mcp-config exists and emits valid stream-json;
	// if prompt contains "HANG", sleeps until killed to verify Cancel().
	fakeBin := filepath.Join(t.TempDir(), "fake-claude")
	script := `#!/bin/sh
MCP_CFG=""
RESUME_ID=""
while [ $# -gt 0 ]; do
  case "$1" in
    --mcp-config) MCP_CFG="$2"; shift 2 ;;
    --resume) RESUME_ID="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [ -z "$MCP_CFG" ] || [ ! -f "$MCP_CFG" ]; then
  echo "missing mcp config" >&2
  exit 2
fi
PROMPT="$(cat)"
if echo "$PROMPT" | grep -q "HANG"; then
  echo '{"type":"system","subtype":"init","session_id":"cli-hang-1","model":"claude-sonnet-4-6"}'
  sleep 30
  exit 0
fi
echo '{"type":"system","subtype":"init","session_id":"cli-real-42","model":"claude-sonnet-4-6"}'
echo '{"type":"stream_event","event":{"type":"message_start"}}'
echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Reply resume='"$RESUME_ID"'"}}}'
echo '{"type":"result","session_id":"cli-real-42","is_error":false,"usage":{"input_tokens":100,"output_tokens":20}}'
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	store := NewSessionStore(filepath.Join(t.TempDir(), "ai_sessions"))
	mgr := NewManager(eng, store, nil)
	mgr.RegisterBackend(&ClaudeCLIBackend{
		BinaryPath:     fakeBin,
		GodeBinaryPath: "/usr/local/bin/gode",
	})

	sess := NewDraftSession(ws, "claude_cli", BackendClaudeCLI, "", ModeAgent, ApprovalReview)
	mgr.PutSession(sess)

	// Turn 1 + queued Turn 2 (Turn 2 must automatically pass --resume cli-real-42!).
	if err := mgr.SendPrompt(sess, "claude_cli", "First question", nil, false); err != nil {
		t.Fatalf("SendPrompt 1: %v", err)
	}
	if err := mgr.SendPrompt(sess, "claude_cli", "Queued follow-up", nil, false); err != nil {
		t.Fatalf("SendPrompt queued: %v", err)
	}

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		snap, running, queued, ok := mgr.SnapshotSession(sess.ID)
		if ok && !running && len(queued) == 0 && len(snap.Messages) == 4 && snap.Messages[3].Done {
			if snap.CLISessionID != "cli-real-42" {
				t.Fatalf("expected persisted CLISessionID cli-real-42, got %q", snap.CLISessionID)
			}
			if !strings.Contains(snap.Messages[3].PlainText(), "resume=cli-real-42") {
				t.Fatalf("expected queued turn 2 to pass --resume cli-real-42, got %q", snap.Messages[3].PlainText())
			}
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	finalSnap, running, _, _ := mgr.SnapshotSession(sess.ID)
	if running || len(finalSnap.Messages) != 4 {
		t.Fatalf("expected 4 messages completed (2 turns), running=%v count=%d", running, len(finalSnap.Messages))
	}
	if finalSnap.Messages[0].CheckpointID == "" {
		t.Fatalf("expected user message to record Pre-Turn CheckpointID")
	}

	// Verify session persisted cleanly to SessionStore.
	reloaded, err := store.Load(ws, sess.ID)
	if err != nil || reloaded.CLISessionID != "cli-real-42" || len(reloaded.Messages) != 4 {
		t.Fatalf("reloaded session mismatch: err=%v sess=%+v", err, reloaded)
	}

	// Verify Cancel() cleanly kills a hanging claude CLI subprocess.
	hangSess := NewDraftSession(ws, "claude_cli", BackendClaudeCLI, "", ModeAgent, ApprovalReview)
	mgr.PutSession(hangSess)
	if err := mgr.SendPrompt(hangSess, "claude_cli", "HANG forever", nil, false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	cancelStart := time.Now()
	mgr.Cancel(hangSess.ID)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !mgr.IsRunning(hangSess.ID) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if mgr.IsRunning(hangSess.ID) {
		t.Fatalf("expected Cancel() to stop hanging CLI session promptly")
	}
	if time.Since(cancelStart) > 2500*time.Millisecond {
		t.Fatalf("Cancel() took too long: %v", time.Since(cancelStart))
	}
}

func TestSessionStoreMultiWorkspacePinForkAndExport(t *testing.T) {
	store := NewSessionStore(filepath.Join(t.TempDir(), "ai_sessions"))
	wsA := filepath.Join(t.TempDir(), "alpha")
	wsB := filepath.Join(t.TempDir(), "beta")

	// Draft sessions (0 messages) MUST NOT pollute disk.
	draft := NewDraftSession(wsA, "claude_cli", BackendClaudeCLI, "", ModeAgent, ApprovalReview)
	if err := store.Save(draft); err != nil {
		t.Fatal(err)
	}
	if list := store.List(wsA, ""); len(list) != 0 {
		t.Fatalf("draft session should not be persisted, got %+v", list)
	}

	s1 := NewDraftSession(wsA, "claude_cli", BackendClaudeCLI, "", ModeAgent, ApprovalReview)
	s1.Title = "Old pinned architecture chat"
	s1.Pinned = true
	s1.UpdatedAt = time.Now().Add(-2 * time.Hour)
	s1.Messages = []Message{
		{ID: "u1", Role: "user", Text: "Explain multi-root LSP"},
		{ID: "a1", Role: "assistant", Blocks: []ContentBlock{{Type: "text", Text: "Each root has its own gopls."}}, Done: true},
	}
	if err := store.Save(s1); err != nil {
		t.Fatal(err)
	}

	s2 := NewDraftSession(wsA, "openai", BackendOpenAICompat, "gpt-5", ModeAgent, ApprovalReview)
	s2.Title = "Recent beta overflow fix"
	s2.ScopeRoot = "beta"
	s2.UpdatedAt = time.Now()
	s2.Messages = []Message{{ID: "u1", Role: "user", Text: "Fix Mul overflow"}}
	if err := store.Save(s2); err != nil {
		t.Fatal(err)
	}

	sOther := NewDraftSession(wsB, "claude_cli", BackendClaudeCLI, "", ModeAgent, ApprovalReview)
	sOther.Title = "Other workspace session"
	sOther.Messages = []Message{{ID: "u1", Role: "user", Text: "Hello wsB"}}
	if err := store.Save(sOther); err != nil {
		t.Fatal(err)
	}

	// Workspace-scoped list returns pinned s1 first, then s2 (excluding wsB).
	wsAList := store.List(wsA, "")
	if len(wsAList) != 2 || wsAList[0].ID != s1.ID || wsAList[1].ID != s2.ID {
		t.Fatalf("expected [pinned s1, s2], got %+v", wsAList)
	}

	// All-projects list returns all 3 sessions; search filters accurately.
	allList := store.List("", "")
	if len(allList) != 3 {
		t.Fatalf("expected 3 total sessions across all projects, got %d", len(allList))
	}
	if found := store.List(wsA, "beta"); len(found) != 1 || found[0].ID != s2.ID {
		t.Fatalf("expected query 'beta' to match s2, got %+v", found)
	}

	// Fork & ExportMarkdown.
	forked := s1.Fork(1)
	if forked.ID == s1.ID || forked.Pinned || len(forked.Messages) != 2 {
		t.Fatalf("unexpected forked session: %+v", forked)
	}
	md := s1.ExportMarkdown()
	if !strings.Contains(md, "# Old pinned architecture chat") || !strings.Contains(md, "Each root has its own gopls.") {
		t.Fatalf("unexpected ExportMarkdown:\n%s", md)
	}
}

func TestToolClassifierAndReadOnlySummary(t *testing.T) {
	m1 := ClassifyTool("mcp__gode__lsp_references", `{"path":"beta/beta.go","line":6}`)
	if !m1.ReadOnly || m1.CanonicalName != "lsp_references" || m1.Target != "beta/beta.go:6" {
		t.Fatalf("unexpected m1: %+v", m1)
	}
	m2 := ClassifyTool("mcp__gode__editor_edit", `{"path":"beta/beta.go"}`)
	if m2.ReadOnly || m2.Verb != "编辑缓冲" {
		t.Fatalf("unexpected m2: %+v", m2)
	}
	sum := SummarizeReadOnlyTools([]*ToolCallBlock{
		{Name: "editor_read"},
		{Name: "workspace_files"},
		{Name: "lsp_references"},
		{Name: "workspace_search"},
	})
	if !strings.Contains(sum, "探索了 2 个文件/目录") || !strings.Contains(sum, "1 次 LSP 查询") || !strings.Contains(sum, "1 次搜索") {
		t.Fatalf("unexpected SummarizeReadOnlyTools: %q", sum)
	}

	mPlan := ClassifyTool("mcp__gode__update_plan", `{"done":[3,4]}`)
	if !mPlan.ReadOnly || mPlan.Category != "plan" {
		t.Fatalf("unexpected plan tool classification: %+v", mPlan)
	}
	if got := SummarizeReadOnlyTools([]*ToolCallBlock{{Name: "mcp__gode__update_plan"}}); got != "更新任务计划" {
		t.Fatalf("single update_plan summary = %q, want %q", got, "更新任务计划")
	}
	mixed := SummarizeReadOnlyTools([]*ToolCallBlock{
		{Name: "editor_read"},
		{Name: "mcp__gode__update_plan"},
	})
	if mixed != "探索了 1 个文件/目录 · 更新了 1 次任务进度" {
		t.Fatalf("mixed read+plan summary = %q", mixed)
	}
}

func TestResolveAPIKeyEnvAndKeyless(t *testing.T) {
	if got, err := ResolveAPIKey(""); err != nil || got != "" {
		t.Fatalf("empty keyref should succeed for local Ollama, got (%q, %v)", got, err)
	}
	t.Setenv("GODE_TEST_API_KEY", "sk-secret-123")
	if got, err := ResolveAPIKey("$GODE_TEST_API_KEY"); err != nil || got != "sk-secret-123" {
		t.Fatalf("ResolveAPIKey($ENV) = (%q, %v)", got, err)
	}
	if got, err := ResolveAPIKey("${GODE_TEST_API_KEY}"); err != nil || got != "sk-secret-123" {
		t.Fatalf("ResolveAPIKey(${ENV}) = (%q, %v)", got, err)
	}
	if _, err := ResolveAPIKey("$GODE_MISSING_KEY_XYZ"); err == nil {
		t.Fatalf("expected error for unset env var")
	}
	if ref := KeychainRef("openai"); ref != "keychain:openai" {
		t.Fatalf("KeychainRef = %q", ref)
	}
}

func TestClaudeCLIBackendProbeCapabilities(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake claude probe test runs on Unix")
	}

	fakeBin := filepath.Join(t.TempDir(), "fake-claude-init")
	script := `#!/bin/sh
read line
echo '{"type":"control_response","response":{"subtype":"success","request_id":"gode_probe_init_1","response":{"commands":[{"name":"compact"},{"name":"my-skill"}],"models":[{"value":"default","resolvedModel":"claude-opus-5-5","displayName":"Default"},{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus 5.5","supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"],"supportsFastMode":true},{"value":"sonnet","resolvedModel":"claude-sonnet-5-5","displayName":"Sonnet 5.5","supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"],"supportsFastMode":false},{"value":"claude-haiku-4-5-20251001","resolvedModel":"claude-haiku-4-5-20251001","displayName":"Haiku 4.5","supportsEffort":false}]}}}'
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	b := &ClaudeCLIBackend{BinaryPath: fakeBin}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.ProbeCapabilities(ctx); err != nil {
		t.Fatalf("ProbeCapabilities failed: %v", err)
	}

	if b.CurrentModel() != "claude-opus-5-5" {
		t.Fatalf("CurrentModel = %q, want claude-opus-5-5", b.CurrentModel())
	}
	avail := b.AvailableModels()
	if len(avail) != 3 {
		t.Fatalf("expected 3 non-default models, got %+v", avail)
	}
	if avail[0].ID != "opus" || avail[0].Label != "Opus 5.5" || avail[0].ResolvedID != "claude-opus-5-5" || avail[0].Badge != "默认" || avail[0].FastTier != "fast" || len(avail[0].Efforts) != 5 {
		t.Fatalf("unexpected opus model: %+v", avail[0])
	}
	if avail[1].ID != "sonnet" || avail[1].Label != "Sonnet 5.5" || avail[1].FastTier != "" {
		t.Fatalf("unexpected sonnet model: %+v", avail[1])
	}
	if avail[2].ID != "claude-haiku-4-5-20251001" || len(avail[2].Efforts) != 0 {
		t.Fatalf("unexpected haiku 4.5 model: %+v", avail[2])
	}

	rec := RecommendedModelsForBackend(b, nil, nil)
	if len(rec) != 4 || rec[0].Label != "默认 (Opus 5.5)" || rec[0].ResolvedID != "claude-opus-5-5" {
		t.Fatalf("RecommendedModelsForBackend = %+v", rec)
	}
	if cmds := b.CachedSlashCommands(); len(cmds) != 2 || cmds[1] != "my-skill" {
		t.Fatalf("CachedSlashCommands = %v", cmds)
	}
}

func TestInternalMCPGatewayConfigAndDirectToolAudit(t *testing.T) {
	// 1. Claude CLI temp MCP config uses Streamable HTTP + internal token when gateway is live.
	cfgPath, err := writeTempMCPConfig("/bin/gode", TurnRequest{PrimaryRoot: "/ws/my repo"}, "http://127.0.0.1:64345/mcp", "secret-tok-123")
	if err != nil {
		t.Fatalf("writeTempMCPConfig(http): %v", err)
	}
	defer os.Remove(cfgPath)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
			Command string            `json:"command"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parse temp mcp config: %v", err)
	}
	g := parsed.MCPServers["gode"]
	if g.Type != "http" || !strings.HasPrefix(g.URL, "http://127.0.0.1:64345/mcp?workspace=") ||
		g.Headers["X-Gode-Internal-Token"] != "secret-tok-123" || g.Headers["X-Gode-Source"] != "builtin-claude" {
		t.Fatalf("unexpected HTTP temp MCP config: %+v", g)
	}

	// 2. Fallback to stdio when gatewayURL is empty.
	stdioPath, err := writeTempMCPConfig("/bin/gode", TurnRequest{PrimaryRoot: "/ws/alpha"}, "", "")
	if err != nil {
		t.Fatalf("writeTempMCPConfig(stdio): %v", err)
	}
	defer os.Remove(stdioPath)
	rawStdio, _ := os.ReadFile(stdioPath)
	if !strings.Contains(string(rawStdio), `"/bin/gode"`) || !strings.Contains(string(rawStdio), `"--mcp"`) {
		t.Fatalf("expected stdio fallback config, got:\n%s", string(rawStdio))
	}

	// 3. ACP candidates prefer HTTP gateway with internal headers + keep stdio fallback.
	primary, kind, stdio := buildACPMCPServerCandidates("/bin/gode", TurnRequest{PrimaryRoot: "/ws/alpha"}, "http://127.0.0.1:64345/mcp", "tok-acp")
	if kind != "http" || len(primary) != 1 || primary[0]["type"] != "http" || len(stdio) != 1 || stdio[0]["command"] != "/bin/gode" {
		t.Fatalf("unexpected ACP MCP candidates: kind=%q primary=%+v stdio=%+v", kind, primary, stdio)
	}

	// 4. Direct OpenAI/Ollama tool execution records builtin-direct audit logs in Engine.
	ws := t.TempDir()
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	out, isErr, _, _ := executeDirectTool(context.Background(), eng, nil, TurnRequest{Mode: ModeAgent}, "workspace_roots", `{}`)
	if isErr || !strings.Contains(out, filepath.Base(ws)) {
		t.Fatalf("executeDirectTool(workspace_roots) = (%q, %v)", out, isErr)
	}
	logs := eng.MCPActivity()
	if len(logs) == 0 || logs[0].Tool != "workspace_roots" || logs[0].Source != "builtin-direct" || logs[0].Status != "ok" {
		t.Fatalf("expected builtin-direct audit entry in MCPActivity, got %+v", logs)
	}
}

func TestWriteTempMCPConfigAlwaysLoadPolicy(t *testing.T) {
	// Interactive sessions set alwaysLoad=true so update_plan is eagerly present at Turn 1.
	interactivePath, err := writeTempMCPConfig("/bin/gode", TurnRequest{
		PrimaryRoot:   "/ws/alpha",
		interactiveAt: time.Now(),
	}, "http://127.0.0.1:64345/mcp", "tok-1")
	if err != nil {
		t.Fatalf("writeTempMCPConfig(interactive): %v", err)
	}
	defer os.Remove(interactivePath)
	rawInt, err := os.ReadFile(interactivePath)
	if err != nil {
		t.Fatal(err)
	}
	var parsedInt struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(rawInt, &parsedInt); err != nil {
		t.Fatal(err)
	}
	if v, ok := parsedInt.MCPServers["gode"]["alwaysLoad"].(bool); !ok || !v {
		t.Fatalf("interactive gode MCP entry must set alwaysLoad=true, got %#v", parsedInt.MCPServers["gode"])
	}

	// Scheduled / non-interactive sessions omit alwaysLoad.
	schedPath, err := writeTempMCPConfig("/bin/gode", TurnRequest{
		PrimaryRoot:        "/ws/alpha",
		interactiveAt:      time.Now(),
		schedulePermission: ScheduleReadOnly,
	}, "http://127.0.0.1:64345/mcp", "tok-2")
	if err != nil {
		t.Fatalf("writeTempMCPConfig(scheduled): %v", err)
	}
	defer os.Remove(schedPath)
	rawSched, err := os.ReadFile(schedPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsedSched struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(rawSched, &parsedSched); err != nil {
		t.Fatal(err)
	}
	if _, exists := parsedSched.MCPServers["gode"]["alwaysLoad"]; exists {
		t.Fatalf("scheduled gode MCP entry must not set alwaysLoad, got %#v", parsedSched.MCPServers["gode"])
	}
}
