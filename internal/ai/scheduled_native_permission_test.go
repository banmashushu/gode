package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClaudeScheduledPermissionUsesOnlyBoundTools(t *testing.T) {
	for _, policy := range []SchedulePermission{ScheduleReadOnly, ScheduleRequireApproval, ScheduleAutomatic} {
		req := TurnRequest{schedulePermission: policy, requireMCPAttach: true, mcpAttachRoot: "/checkpoint/instance", PrimaryRoot: "/workspace", Mode: ModeAgent, Approval: ApprovalBypass}
		args := BuildClaudeArgs(req, "mcp.json", "")
		pair := func(k, v string) bool { i := slices.Index(args, k); return i >= 0 && i+1 < len(args) && args[i+1] == v }
		if !pair("--tools", "") || !pair("--permission-mode", "dontAsk") || !slices.Contains(args, "--restricted") || !slices.Contains(args, "--strict-mcp-config") || !slices.Contains(args, "--disable-slash-commands") || slices.Contains(args, "bypassPermissions") {
			t.Fatalf("%s permits native tools: %v", policy, args)
		}
		want := "mcp__gode__*"
		if policy == ScheduleReadOnly {
			want = claudeReadOnlyAllowedTools
		}
		if !pair("--allowedTools", want) || req.checkScheduledNativeMCP() != nil {
			t.Fatalf("invalid allowed tools for %s", policy)
		}
		req.requireMCPAttach = false
		if err := req.checkScheduledNativeMCP(); err == nil {
			t.Fatal("missing guarded endpoint was accepted")
		}
		req.requireMCPAttach = true
		for _, invalidRoot := range []string{"", req.PrimaryRoot, req.PrimaryRoot + "/subdir/.."} {
			req.mcpAttachRoot = invalidRoot
			if err := req.checkScheduledNativeMCP(); err == nil {
				t.Fatalf("ordinary GUI endpoint accepted: %q", invalidRoot)
			}
		}
	}
	if args := BuildClaudeArgs(TurnRequest{Mode: ModeAgent, Approval: ApprovalReview}, "mcp.json", ""); slices.Contains(args, "--restricted") || slices.Contains(args, "--tools") {
		t.Fatalf("interactive flags changed: %v", args)
	}
}

type scheduledACPFixtureRPC struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func TestHelperScheduledACPPermission(t *testing.T) {
	trace := os.Getenv("GODE_TEST_SCHEDULE_ACP_TRACE")
	if trace == "" {
		return
	}
	f, err := os.Create(trace)
	if err != nil {
		os.Exit(2)
	}
	enc := json.NewEncoder(os.Stdout)
	log := json.NewEncoder(f)
	reader := bufio.NewScanner(os.Stdin)
	for reader.Scan() {
		var msg scheduledACPFixtureRPC
		if err := json.Unmarshal(reader.Bytes(), &msg); err != nil {
			os.Exit(2)
		}
		_ = log.Encode(msg)
		reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}}
		switch msg.Method {
		case "initialize":
			reply["result"] = map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"loadSession":     true,
					"mcpCapabilities": map[string]bool{"http": true},
				},
			}
		case "session/new", "session/load":
			mode := "read-only"
			if os.Getenv("GODE_TEST_SCHEDULE_ACP_VARIANT") == "missing" {
				mode = "accept-edits"
			}
			reply["result"] = map[string]any{"sessionId": "new-session", "modes": map[string]any{"availableModes": []map[string]string{{"id": mode, "name": mode}}}}
			if os.Getenv("GODE_TEST_SCHEDULE_ACP_VARIANT") == "option" {
				reply["result"] = map[string]any{"sessionId": "new-session", "configOptions": []map[string]any{{"id": "sandbox", "category": "mode", "options": []map[string]string{{"value": "read-only", "name": "Read-only"}}}}}
			}
		case "session/set_mode":
			if os.Getenv("GODE_TEST_SCHEDULE_ACP_VARIANT") == "reject" {
				delete(reply, "result")
				reply["error"] = map[string]any{"code": -32602, "message": "read-only is disabled"}
			}
		case "session/prompt":
			reply["result"] = map[string]string{"stopReason": "end_turn"}
		}
		_ = enc.Encode(reply)
	}
	_ = f.Close()
	os.Exit(0)
}

func TestACPScheduledRequiresAcknowledgedReadOnlyAndCorrectEndpoint(t *testing.T) {
	for _, tc := range []struct {
		policy  SchedulePermission
		variant string
		ok      bool
	}{
		{ScheduleReadOnly, "ok", true}, {ScheduleRequireApproval, "ok", true}, {ScheduleAutomatic, "ok", true},
		{ScheduleRequireApproval, "missing", false}, {ScheduleAutomatic, "reject", false}, {ScheduleRequireApproval, "option", true},
	} {
		t.Run(string(tc.policy)+"-"+tc.variant, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			root := t.TempDir()
			key := filepath.Join(t.TempDir(), "task-endpoint")
			trace := filepath.Join(t.TempDir(), "trace.jsonl")
			b := ACPBackend{Info: DiscoveredACP{ID: "acp:fixture", Name: "Fixture", Path: os.Args[0], Args: []string{"-test.run=^TestHelperScheduledACPPermission$"}, Env: map[string]string{"GODE_TEST_SCHEDULE_ACP_TRACE": trace, "GODE_TEST_SCHEDULE_ACP_VARIANT": tc.variant}}}
			defer b.Close()
			// A supporting mode reported by another process is insufficient.
			b.availableModes = map[string]bool{"read-only": true, "agent-full-access": true}
			req := TurnRequest{PrimaryRoot: root, mcpAttachRoot: key, requireMCPAttach: true, SessionID: "task", Mode: ModeAgent, Approval: ApprovalBypass, schedulePermission: tc.policy, Prompt: "Report"}
			err := b.RunTurn(ctx, req, func(Event) {})
			if (err == nil) != tc.ok {
				t.Fatalf("unexpected result %v", err)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			var prompted, matched, mcpConfigured bool
			for _, line := range bytes.FieldsFunc(data, func(r rune) bool { return r == '\n' }) {
				var msg scheduledACPFixtureRPC
				if err := json.Unmarshal(line, &msg); err != nil {
					t.Fatal(err)
				}
				switch msg.Method {
				case "session/new":
					var p struct {
						Cwd        string
						MCPServers []struct{ Args []string }
					}
					if json.Unmarshal(msg.Params, &p) == nil && p.Cwd == root && len(p.MCPServers) == 1 && slices.Equal(p.MCPServers[0].Args, []string{"--mcp", "--require-attach", key}) {
						mcpConfigured = true
					}
				case "session/set_mode":
					var p struct{ ModeID string }
					_ = json.Unmarshal(msg.Params, &p)
					if p.ModeID != "read-only" {
						t.Fatalf("unexpected native mode %q", p.ModeID)
					}
					matched = true
				case "session/set_config_option":
					var p struct{ ConfigID, Value string }
					_ = json.Unmarshal(msg.Params, &p)
					if p.ConfigID == "sandbox" && p.Value == "read-only" {
						matched = true
					}
				case "session/prompt":
					if !matched {
						t.Fatal("prompt preceded mode confirmation")
					}
					prompted = true
				}
			}
			if !mcpConfigured || prompted != tc.ok {
				t.Fatalf("MCP configured=%v, prompt sent=%v, want %v", mcpConfigured, prompted, tc.ok)
			}
			proc := acpSessionProc{primaryRoot: root, requireMCPAttach: true, mcpRoot: key}
			if !proc.matchesWorkspace(req) {
				t.Fatal("expected endpoint reuse")
			}
			req.mcpAttachRoot += "-changed"
			if proc.matchesWorkspace(req) {
				t.Fatal("workspace match reused a different task's MCP endpoint")
			}
		})
	}
}

func TestScheduledACPNativeEscalationAndPermanentGrantsAreDenied(t *testing.T) {
	options := `[{"optionId":"yes-forever","kind":"allow_always"},{"optionId":"yes","kind":"allow_once"},{"optionId":"no","kind":"reject_once"}]`
	for _, tc := range []struct {
		policy                    SchedulePermission
		name, kind, options, want string
	}{
		{ScheduleAutomatic, "Bash", "read", options, "no"},
		{ScheduleRequireApproval, "Write", "edit", options, "no"},
		{ScheduleReadOnly, "mcp__gode__editor_edit", "read", options, "no"},
		{ScheduleReadOnly, "mcp__gode__editor_read", "read", options, "yes"},
		{ScheduleRequireApproval, "mcp__gode__editor_edit", "edit", options, "yes"},
		{ScheduleAutomatic, "mcp__gode__git_stage", "edit", `[{"optionId":"global","kind":"allow_always"},{"optionId":"no","kind":"reject_once"}]`, "no"},
	} {
		t.Run(string(tc.policy)+"-"+tc.name, func(t *testing.T) {
			turn := acpTurnState{schedulePermission: tc.policy, mode: ModeAgent, approval: ApprovalBypass}
			msg := fmt.Sprintf(`{"toolCall":{"name":%q,"kind":%q,"title":"mcp__gode__editor_read"},"options":%s}`, tc.name, tc.kind, tc.options)
			out := turn.handlePermissionRequest(context.Background(), json.RawMessage(msg))
			b, _ := json.Marshal(out)
			if !strings.Contains(string(b), `"optionId":"`+tc.want+`"`) {
				t.Fatalf("incorrect decision %s", b)
			}
		})
	}
}

func TestACPResumeKeepsWorkspaceAndScheduleTransport(t *testing.T) {
	const token = "fixture-gateway-token"
	for _, kind := range []string{"interactive", "dedicated"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			trace := filepath.Join(t.TempDir(), "acp.jsonl")
			b := ACPBackend{Info: DiscoveredACP{ID: "acp:fixture", Name: "Fixture", Path: os.Args[0], Args: []string{"-test.run=^TestHelperScheduledACPPermission$"},
				Env: map[string]string{"GODE_TEST_SCHEDULE_ACP_TRACE": trace}}}
			b.SetGateway("http://127.0.0.1:12345/mcp", token)
			defer b.Close()
			req := TurnRequest{SessionID: "resuming", CLISessionID: "previous-cli-session", PrimaryRoot: root}
			want := "http"
			switch kind {
			case "dedicated":
				req.requireMCPAttach = true
				req.mcpAttachRoot = filepath.Join(t.TempDir(), "endpoint")
				want = "stdio"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			proc, resumed, err := b.ensureSessionProc(ctx, req)
			if err != nil || !resumed || proc.mcpTransport != want {
				t.Fatalf("resume: got resumed=%v, error=%v", resumed, err)
			}
			raw, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(raw, []byte(`"method":"session/load"`)) || !bytes.Contains(raw, []byte(req.CLISessionID)) {
				t.Fatal("original session was not resumed")
			}
			if bytes.Contains(raw, []byte(token)) != (kind == "interactive") || bytes.Contains(raw, []byte("--require-attach")) != req.requireMCPAttach {
				t.Fatalf("wrong credentials or attachment for %s", kind)
			}
			if req.requireMCPAttach && !bytes.Contains(raw, []byte("endpoint")) {
				t.Fatal("resume lost the task endpoint")
			}
			other := req
			other.requireMCPAttach = !req.requireMCPAttach
			if proc.matchesWorkspace(other) {
				t.Fatal("running session shared across interactive and scheduled policies")
			}
		})
	}
}
