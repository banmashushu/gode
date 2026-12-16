package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/config"
	"gode/internal/engine"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func sseResponse(chunks ...string) *http.Response {
	var sb strings.Builder
	for _, c := range chunks {
		sb.WriteString("data: ")
		sb.WriteString(c)
		sb.WriteString("\n\n")
	}
	sb.WriteString("data: [DONE]\n\n")
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sb.String())),
	}
}

func TestOpenAICompatBackend_DirectToolsApprovalAndCheckpoint(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.go")
	diskSrc := "package main\n\nfunc value() int { return 1 }\n"
	if err := os.WriteFile(mainPath, []byte(diskSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(dir, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	// User has an unsaved edit in memory BEFORE the AI turn starts!
	doc, err := eng.GetOrOpenDocument(mainPath)
	if err != nil {
		t.Fatalf("GetOrOpenDocument: %v", err)
	}
	userUnsaved := "package main\n\n// user unsaved comment\nfunc value() int { return 1 }\n"
	doc.Buffer.Edit(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: userUnsaved})

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(eng, store, nil)

	var reqMu sync.Mutex
	var callNum int
	var capturedToolNames []string

	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)

		reqMu.Lock()
		callNum++
		step := callNum
		if step == 1 {
			if tools, ok := payload["tools"].([]any); ok {
				for _, item := range tools {
					if m, ok := item.(map[string]any); ok {
						if fn, ok := m["function"].(map[string]any); ok {
							if name, ok := fn["name"].(string); ok {
								capturedToolNames = append(capturedToolNames, name)
							}
						}
					}
				}
			}
		}
		reqMu.Unlock()

		switch step {
		case 1:
			// Stream reasoning + read + live-buffer edit (should NOT trigger approval card).
			return sseResponse(
				`{"choices":[{"delta":{"reasoning_content":"Checking main.go first."}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_read","type":"function","function":{"name":"editor_read","arguments":"{\"path\":\"main.go\"}"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_edit","type":"function","function":{"name":"editor_edit","arguments":"{\"path\":\"main.go\",\"old_text\":\"return 1\",\"new_text\":\"return 42\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`,
			), nil
		case 2:
			// Request high-impact tool (workspace_delete_path -> MUST pause on Sticky Approval Card!).
			return sseResponse(
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_del","type":"function","function":{"name":"workspace_delete_path","arguments":"{\"path\":\"main.go\"}"}}]},"finish_reason":"tool_calls"}]}`,
			), nil
		default:
			// Verify tool result message reports user denial, then stream final answer + usage.
			if !strings.Contains(string(body), "用户拒绝") {
				t.Errorf("expected denial message in step 3 tool result, got: %s", string(body))
			}
			return sseResponse(
				`{"choices":[{"delta":{"content":"已将 `+"`main.go:4`"+` 修改为返回 42，并跳过删除。"}}]}`,
				`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":320,"completion_tokens":45}}`,
			), nil
		}
	})

	preset := config.AIProviderPreset{
		ID:       "mock-openai",
		Name:     "Mock OpenAI",
		Protocol: "openai",
		BaseURL:  "https://mock.local/v1",
		Model:    "gpt-test",
	}
	backend := &OpenAICompatBackend{
		Preset:     preset,
		Service:    eng,
		Broker:     mgr.Broker(),
		HTTPClient: &http.Client{Transport: transport},
	}
	mgr.RegisterBackend(backend)

	sess := &Session{
		ID:            NewSessionID(),
		Title:         "新对话",
		WorkspaceRoot: dir,
		BackendID:     preset.ID,
		BackendKind:   BackendOpenAICompat,
		Model:         preset.Model,
		Mode:          ModeAgent,
		Approval:      ApprovalReview,
	}
	mgr.PutSession(sess)

	if err := mgr.SendPrompt(sess, preset.ID, "把 value 改成 42", nil, false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	// Wait for Sticky Approval Card to appear for workspace_delete_path (NOT editor_edit!).
	deadline := time.Now().Add(4 * time.Second)
	var pending *PendingApproval
	for time.Now().Before(deadline) {
		pending = mgr.PendingApproval(sess.ID)
		if pending != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pending == nil {
		t.Fatal("expected Sticky Approval Card for workspace_delete_path")
	}
	if pending.ToolName != "workspace_delete_path" {
		t.Fatalf("pending tool = %q, want workspace_delete_path", pending.ToolName)
	}
	// Resolve with DENY!
	if !mgr.ResolveApproval(sess.ID, DecisionDeny) {
		t.Fatal("ResolveApproval returned false")
	}

	// The manager releases Running before atomically replacing the session
	// file. Keep the temporary store alive until that final write completes.
	var persisted bool
	for time.Now().Before(deadline) {
		if !mgr.IsRunning(sess.ID) {
			saved, err := store.Load(dir, sess.ID)
			if err == nil && len(saved.Messages) == 2 && saved.Messages[1].Done {
				persisted = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !persisted {
		t.Fatal("turn did not finish persisting in time")
	}

	snap, running, _, ok := mgr.SnapshotSession(sess.ID)
	if !ok || running {
		t.Fatalf("unexpected snapshot state ok=%v running=%v", ok, running)
	}
	if len(snap.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(snap.Messages))
	}
	if snap.InputTokens != 320 || snap.OutputTokens != 45 {
		t.Fatalf("tokens = (%d,%d), want (320,45)", snap.InputTokens, snap.OutputTokens)
	}
	if got := doc.Buffer.String(); !strings.Contains(got, "return 42") || !strings.Contains(got, "user unsaved comment") {
		t.Fatalf("unexpected live buffer after edit: %q", got)
	}

	// Verify Pre-Turn Checkpoint RestoreToCheckpoint restores USER's unsaved edit (NOT diskSrc)!
	cpID := snap.Messages[0].CheckpointID
	if cpID == "" {
		t.Fatal("expected CheckpointID on user message")
	}
	restored, err := eng.RestoreToCheckpoint(cpID)
	if err != nil {
		t.Fatalf("RestoreToCheckpoint: %v", err)
	}
	if len(restored) != 1 {
		t.Fatalf("expected 1 restored file, got %v", restored)
	}
	if got := doc.Buffer.String(); got != userUnsaved {
		t.Fatalf("RestoreToCheckpoint got %q, want user's unsaved edit %q", got, userUnsaved)
	}

	// Check tool set included both read and write tools in Agent mode.
	if len(capturedToolNames) < 15 {
		t.Fatalf("expected full direct toolset in Agent mode, got %d", len(capturedToolNames))
	}
}

func TestOpenAICompatBackend_PlanModeReadOnlyAndMultiRootScope(t *testing.T) {
	// Verify Plan mode never sends mutating tools.
	planTools := buildDirectToolDefs(ModePlan)
	for _, td := range planTools {
		if td.Function.Name == "editor_edit" || td.Function.Name == "go_test_run" || td.Function.Name == "git_commit" {
			t.Fatalf("mutating tool %q leaked into Plan mode", td.Function.Name)
		}
	}

	// Verify ScopeRoot enforcement: writing outside selected multi-root alias triggers approval!
	req := TurnRequest{
		Mode:      ModeAgent,
		Approval:  ApprovalReview,
		ScopeRoot: "beta",
		WorkspaceRoots: []engine.WorkspaceRoot{
			{Name: "alpha", Dir: "/tmp/alpha"},
			{Name: "beta", Dir: "/tmp/beta"},
		},
	}
	editMeta := ClassifyTool("editor_edit", `{"path":"alpha/a.go"}`)
	if need, _ := needsBuiltInApproval(req, editMeta, "alpha/a.go"); !need {
		t.Fatal("expected editing outside ScopeRoot to require approval")
	}
	inScopeMeta := ClassifyTool("editor_edit", `{"path":"beta/b.go"}`)
	if need, _ := needsBuiltInApproval(req, inScopeMeta, "beta/b.go"); need {
		t.Fatal("expected editing inside ScopeRoot live buffer to NOT require blocking approval")
	}
}

func TestApprovalBroker_AllowSessionAndPresetProbes(t *testing.T) {
	broker := NewApprovalBroker(nil)
	ctx := context.Background()

	done := make(chan error, 1)
	go func() {
		done <- broker.Request(ctx, PendingApproval{
			SessionID: "s1",
			ToolName:  "go_test_run",
			Category:  "test",
			Verb:      "运行测试",
			Target:    "./...",
		})
	}()
	for broker.Pending("s1") == nil {
		time.Sleep(5 * time.Millisecond)
	}
	broker.Resolve("s1", DecisionAllowSession)
	if err := <-done; err != nil {
		t.Fatalf("first approval failed: %v", err)
	}
	// Second call in same category must auto-pass immediately without blocking!
	if err := broker.Request(ctx, PendingApproval{
		SessionID: "s1",
		ToolName:  "go_test_run",
		Category:  "test",
	}); err != nil {
		t.Fatalf("session-approved category should auto-pass: %v", err)
	}

	// Test TestOpenAIPreset and FetchOllamaModels using mocked defaultTransport.
	orig := defaultTransport
	defer func() { defaultTransport = orig }()
	defaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/models":
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`)),
			}, nil
		case "/api/tags":
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"models":[{"name":"qwen2.5-coder:14b"},{"name":"deepseek-r1:14b"}]}`)),
			}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
	})

	msg, err := TestOpenAIPreset(ctx, config.AIProviderPreset{BaseURL: "https://example.local/v1"})
	if err != nil || !strings.Contains(msg, "200") {
		t.Fatalf("TestOpenAIPreset = (%q, %v)", msg, err)
	}
	models, err := FetchOllamaModels(ctx, "http://127.0.0.1:11434/v1")
	if err != nil || len(models) != 2 || models[0] != "deepseek-r1:14b" {
		t.Fatalf("FetchOllamaModels = (%v, %v)", models, err)
	}
}

func TestManager_SyncBackendsForkAndExportMarkdown(t *testing.T) {
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	mgr.SyncBackends(config.DefaultAISettings(), "/usr/local/bin/gode")
	if len(mgr.Backends()) < 2 {
		t.Fatalf("expected Claude CLI + default presets, got %d", len(mgr.Backends()))
	}
	if mgr.Backend("claude_cli") == nil || mgr.Backend("openai") == nil {
		t.Fatal("expected claude_cli and openai backends to be registered")
	}

	src := &Session{
		ID:            NewSessionID(),
		Title:         "修复测试",
		WorkspaceRoot: "/tmp/proj",
		BackendID:     "claude_cli",
		Model:         "claude-sonnet-5-5",
		Mode:          ModeAgent,
		Messages: []Message{
			{Role: "user", Text: "修复 TestBeta"},
			{Role: "assistant", Blocks: []ContentBlock{{Type: "text", Text: "已经修复完成。"}}},
		},
	}
	mgr.PutSession(src)
	_ = store.Save(src)

	forked, err := mgr.ForkSession("/tmp/proj", src.ID)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if forked.ID == src.ID || !strings.Contains(forked.Title, "分支") || len(forked.Messages) != 2 {
		t.Fatalf("unexpected forked session: %+v", forked)
	}
	md := ExportMarkdown(forked)
	if !strings.Contains(md, "# 修复测试 (分支)") || !strings.Contains(md, "已经修复完成。") {
		t.Fatalf("unexpected ExportMarkdown: %q", md)
	}
}
