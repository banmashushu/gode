package ai

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/config"
	"gode/internal/engine"
)

type followUpFakeBackend struct {
	id       string
	kind     BackendKind
	lastReq  TurnRequest
	runCount int
}

func (f *followUpFakeBackend) ID() string        { return f.id }
func (f *followUpFakeBackend) Name() string      { return f.id }
func (f *followUpFakeBackend) Kind() BackendKind { return f.kind }
func (f *followUpFakeBackend) Capabilities() BackendCapabilities {
	return BackendCapabilities{SupportsNativeResume: f.kind == BackendClaudeCLI}
}
func (f *followUpFakeBackend) RunTurn(_ context.Context, req TurnRequest, emit func(Event)) error {
	f.lastReq = req
	f.runCount++
	emit(Event{Kind: EventTextDelta, Text: "follow-up ok"})
	emit(Event{Kind: EventDone})
	return nil
}

func TestFormatPriorConversationPreservesLongChineseReportAndTail(t *testing.T) {
	// Simulate a long scheduled task report (~3500 bytes of UTF-8 Chinese + code block at bottom)
	// that previously got cut off at 1200 bytes.
	report := strings.Repeat("1. 巡检详情：所有核心单测均已执行并通过，分支状态正常。\n", 40) +
		"\n5. 逾期和阻塞\n- Jira 和 Confluence 不可用，T6 卡住了。\n```code\n### 开工 10:33\n- 阻塞: progress.md 写不进去\n```"
	history := []Message{
		{Role: "user", Text: "执行每日推进巡检", Done: true},
		{Role: "assistant", Blocks: []ContentBlock{{Type: "text", Text: report}}, Done: true},
	}

	out := buildPromptWithAttachments(TurnRequest{
		Prompt:  "帮我把最后那个日志直接写入 progress.md",
		History: history,
	})
	if !strings.Contains(out, "<prior_conversation>") {
		t.Fatalf("expected <prior_conversation> handoff block, got: %s", out)
	}
	if !strings.Contains(out, "5. 逾期和阻塞") || !strings.Contains(out, "progress.md 写不进去") {
		t.Fatalf("expected bottom section and code block preserved intact, got len=%d", len(out))
	}
	if !strings.Contains(out, "帮我把最后那个日志直接写入 progress.md") {
		t.Fatalf("missing current follow-up prompt in output")
	}

	// Huge individual message (>12KB) should keep BOTH head and tail cleanly without invalid UTF-8.
	huge := "头部标记：" + strings.Repeat("中文长日志内容记录。", 900) + "尾部关键结论：T6 需要手动流转。"
	outHuge := formatPriorConversation([]Message{{Role: "assistant", Text: huge, Done: true}})
	if !strings.Contains(outHuge, "头部标记：") || !strings.Contains(outHuge, "尾部关键结论：T6 需要手动流转。") {
		t.Fatalf("expected head+tail preservation for oversized message, got len=%d", len(outHuge))
	}
	if !strings.Contains(outHuge, "…[truncated]…") {
		t.Fatalf("expected truncation marker for oversized message")
	}
}

func TestContinueScheduledRunSameWorkspaceClaudeForksAndPreservesOriginal(t *testing.T) {
	ws := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	claude := &followUpFakeBackend{id: "claude_cli", kind: BackendClaudeCLI}
	mgr.RegisterBackend(claude)

	orig := Session{
		ID:            "sched-orig-1",
		WorkspaceRoot: ws,
		Title:         "YAAS-21006 每日推进",
		BackendID:     "claude_cli",
		BackendKind:   BackendClaudeCLI,
		Model:         "opus",
		Mode:          ModeAsk, // original scheduled run was read-only
		Approval:      ApprovalReadOnly,
		CLISessionID:  "cli-sess-abc",
		Messages: []Message{
			{ID: "u1", Role: "user", Text: "检查每日推进进度", Done: true},
			{ID: "a1", Role: "assistant", Text: "3. 剩余 T5/T6\n5. 阻塞 Jira 不可用", Done: true},
		},
	}
	mgr.PutSession(&orig)

	run := ScheduledRun{
		ID:        "run-1",
		TaskName:  "YAAS-21006 每日推进",
		SessionID: orig.ID,
		Status:    RunSucceeded,
		StartedAt: time.Now().Add(-5 * time.Minute),
	}

	follow, forkCLI, err := mgr.ContinueScheduledRun(orig, run, ScheduledRunFollowUpOptions{
		SourceRoot:       ws,
		WorkspaceRoot:    ws,
		FallbackBackend:  "claude_cli",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalReview,
	})
	if err != nil {
		t.Fatalf("ContinueScheduledRun: %v", err)
	}
	if follow.ID == orig.ID {
		t.Fatal("follow-up must create a new session ID so original archived run is never mutated")
	}
	if !forkCLI || follow.CLISessionID != "cli-sess-abc" {
		t.Fatalf("same-workspace Claude run should fork native CLI session; got forkCLI=%v cliID=%q", forkCLI, follow.CLISessionID)
	}
	if follow.Mode != ModeAgent || follow.Approval != ApprovalReview {
		t.Fatalf("follow-up should adopt interactive mode/approval, got mode=%s approval=%s", follow.Mode, follow.Approval)
	}
	if len(follow.Messages) != 2 || follow.Messages[1].PlainText() != orig.Messages[1].PlainText() {
		t.Fatalf("follow-up lost prior messages: %+v", follow.Messages)
	}

	// Mutating follow-up messages must not mutate original session.
	follow.Messages[0].Text = "modified"
	if orig.Messages[0].Text == "modified" {
		t.Fatal("follow-up shared message slice with original session")
	}
}

func TestContinueScheduledRunWorktreeOrForeignRootClearsCLISessionForHandoff(t *testing.T) {
	ws := t.TempDir()
	wt := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	claude := &followUpFakeBackend{id: "claude_cli", kind: BackendClaudeCLI}
	mgr.RegisterBackend(claude)

	orig := Session{
		ID:            "schedule-preview-ext1",
		WorkspaceRoot: ws,
		Title:         "Worktree audit",
		BackendID:     "claude_cli",
		BackendKind:   BackendClaudeCLI,
		CLISessionID:  "foreign-cli-id",
		Messages: []Message{
			{ID: "u1", Role: "user", Text: "Run audit in worktree", Done: true},
			{ID: "a1", Role: "assistant", Text: "Found 2 issues in cmd/migrate/main.go", Done: true},
		},
	}
	run := ScheduledRun{
		ID:            "ext1",
		TaskName:      "Worktree audit",
		Source:        ExternalSourceClaude,
		ExecutionRoot: wt,
		Status:        RunSucceeded,
		Summary:       "Found 2 issues",
	}

	follow, forkCLI, err := mgr.ContinueScheduledRun(orig, run, ScheduledRunFollowUpOptions{
		SourceRoot:       wt,
		WorkspaceRoot:    ws,
		FallbackBackend:  "claude_cli",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalReview,
	})
	if err != nil {
		t.Fatalf("ContinueScheduledRun: %v", err)
	}
	if forkCLI || follow.CLISessionID != "" {
		t.Fatalf("cross-directory/worktree follow-up must clear CLISessionID for safe <prior_conversation> handoff; got forkCLI=%v cliID=%q", forkCLI, follow.CLISessionID)
	}

	att := BuildScheduledRunContextAttachment(run, ws, "cmd/migrate/main.go")
	if att.Kind != "scheduled_run" || !strings.Contains(att.Content, wt) || !strings.Contains(att.Content, "cmd/migrate/main.go") {
		t.Fatalf("unexpected context attachment: %+v", att)
	}
}

func TestContinueScheduledRunIsolatedWorktreeDefaultsToWorktreeAndPreservesReadOnly(t *testing.T) {
	ws := t.TempDir()
	wt := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	mgr.RegisterBackend(&followUpFakeBackend{id: "claude_cli", kind: BackendClaudeCLI})

	for _, tc := range []struct {
		name     string
		srcMode  AgentMode
		wantMode AgentMode
	}{
		{name: "ask read-only", srcMode: ModeAsk, wantMode: ModeAsk},
		{name: "plan read-only", srcMode: ModePlan, wantMode: ModePlan},
		{name: "agent with read-only approval", srcMode: ModeAgent, wantMode: ModeAsk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := Session{
				ID:            "sched-wt-ro-" + tc.name,
				WorkspaceRoot: wt,
				Title:         "Isolated read-only audit",
				BackendID:     "claude_cli",
				BackendKind:   BackendClaudeCLI,
				Mode:          tc.srcMode,
				Approval:      ApprovalReadOnly,
				CLISessionID:  "wt-cli-id",
				Messages: []Message{
					{ID: "u1", Role: "user", Text: "Audit repo", Done: true},
					{ID: "a1", Role: "assistant", Text: "Audit complete", Done: true},
				},
			}
			run := ScheduledRun{
				ID:            "run-wt-ro",
				TaskName:      "Isolated read-only audit",
				ExecutionRoot: wt,
				Status:        RunSucceeded,
			}

			follow, forkCLI, err := mgr.ContinueScheduledRun(orig, run, ScheduledRunFollowUpOptions{
				WorkspaceRoot:    ws,
				FallbackBackend:  "claude_cli",
				FallbackMode:     ModeAgent,
				FallbackApproval: ApprovalReview,
			})
			if err != nil {
				t.Fatalf("ContinueScheduledRun: %v", err)
			}
			if follow.WorkspaceRoot != filepath.Clean(wt) || follow.BoundWorkdir != filepath.Clean(wt) || follow.ScopeRoot != "" {
				t.Fatalf("expected follow-up bound to worktree %q with empty ScopeRoot, got workspace=%q bound=%q scope=%q",
					wt, follow.WorkspaceRoot, follow.BoundWorkdir, follow.ScopeRoot)
			}
			if follow.Approval != ApprovalReadOnly || follow.Mode != tc.wantMode {
				t.Fatalf("read-only isolated run escalated: mode=%s approval=%s; want mode=%s approval=%s",
					follow.Mode, follow.Approval, tc.wantMode, ApprovalReadOnly)
			}
			if forkCLI || follow.CLISessionID != "" {
				t.Fatalf("expected CLISessionID cleared for isolated worktree handoff, got forkCLI=%v cliID=%q", forkCLI, follow.CLISessionID)
			}
		})
	}
}

func TestContinueScheduledRunMissingWorktreeReturnsErrWorktreeUnavailable(t *testing.T) {
	ws := t.TempDir()
	missingWT := filepath.Join(t.TempDir(), "removed-worktree")
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	mgr.RegisterBackend(&followUpFakeBackend{id: "claude_cli", kind: BackendClaudeCLI})

	orig := Session{
		ID:            "sched-wt-missing",
		WorkspaceRoot: missingWT,
		BackendID:     "claude_cli",
		BackendKind:   BackendClaudeCLI,
		Mode:          ModeAsk,
		Approval:      ApprovalReadOnly,
		Messages: []Message{
			{ID: "u1", Role: "user", Text: "Audit", Done: true},
			{ID: "a1", Role: "assistant", Text: "Report", Done: true},
		},
	}
	run := ScheduledRun{
		ID:            "run-missing",
		TaskName:      "Missing WT",
		ExecutionRoot: missingWT,
		Status:        RunSucceeded,
	}

	for _, mode := range []FollowUpTargetMode{FollowUpAuto, FollowUpOriginalWorktree} {
		sess, forkCLI, err := mgr.ContinueScheduledRun(orig, run, ScheduledRunFollowUpOptions{
			WorkspaceRoot:    ws,
			FallbackBackend:  "claude_cli",
			FallbackMode:     ModeAgent,
			FallbackApproval: ApprovalReview,
			TargetMode:       mode,
		})
		if !errors.Is(err, ErrWorktreeUnavailable) {
			t.Fatalf("TargetMode=%q: err = %v; want ErrWorktreeUnavailable", mode, err)
		}
		if sess != nil || forkCLI {
			t.Fatalf("TargetMode=%q: expected nil session on error, got %+v fork=%v", mode, sess, forkCLI)
		}
	}

	// Main workspace must not have received a silently created session.
	if listed := store.List(ws, ""); len(listed) != 0 {
		t.Fatalf("missing worktree silently created session in main workspace: %+v", listed)
	}
}

func TestContinueScheduledRunExplicitCurrentWorkspaceTarget(t *testing.T) {
	ws := t.TempDir()
	missingWT := filepath.Join(t.TempDir(), "removed-worktree")
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	mgr.RegisterBackend(&followUpFakeBackend{id: "claude_cli", kind: BackendClaudeCLI})

	orig := Session{
		ID:            "sched-wt-explicit-ws",
		WorkspaceRoot: missingWT,
		BackendID:     "claude_cli",
		BackendKind:   BackendClaudeCLI,
		Mode:          ModeAsk,
		Approval:      ApprovalReadOnly,
		CLISessionID:  "wt-cli-id",
		Messages: []Message{
			{ID: "u1", Role: "user", Text: "Audit", Done: true},
			{ID: "a1", Role: "assistant", Text: "Found issue", Done: true},
		},
	}
	run := ScheduledRun{
		ID:            "run-explicit-ws",
		TaskName:      "Explicit WS Follow-Up",
		ExecutionRoot: missingWT,
		Status:        RunSucceeded,
	}

	// Explicit FollowUpCurrentWorkspace succeeds even when the old worktree is gone.
	follow, forkCLI, err := mgr.ContinueScheduledRun(orig, run, ScheduledRunFollowUpOptions{
		WorkspaceRoot:    ws,
		FallbackBackend:  "claude_cli",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalReview,
		TargetMode:       FollowUpCurrentWorkspace,
	})
	if err != nil {
		t.Fatalf("FollowUpCurrentWorkspace failed: %v", err)
	}
	if follow.WorkspaceRoot != filepath.Clean(ws) || follow.ScopeRoot != "" {
		t.Fatalf("unexpected root/scope: ws=%q scope=%q", follow.WorkspaceRoot, follow.ScopeRoot)
	}
	if follow.Mode != ModeAgent || follow.Approval != ApprovalReview {
		t.Fatalf("expected interactive fallback mode/approval, got mode=%s approval=%s", follow.Mode, follow.Approval)
	}
	if forkCLI || follow.CLISessionID != "" {
		t.Fatalf("expected CLISessionID cleared across directories, got forkCLI=%v cliID=%q", forkCLI, follow.CLISessionID)
	}

	// Explicit PreserveReadOnly keeps read-only even in current workspace.
	roFollow, _, err := mgr.ContinueScheduledRun(orig, run, ScheduledRunFollowUpOptions{
		WorkspaceRoot:    ws,
		FallbackBackend:  "claude_cli",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalReview,
		TargetMode:       FollowUpCurrentWorkspace,
		PreserveReadOnly: true,
	})
	if err != nil {
		t.Fatalf("FollowUpCurrentWorkspace + PreserveReadOnly failed: %v", err)
	}
	if roFollow.Approval != ApprovalReadOnly || roFollow.Mode != ModeAsk {
		t.Fatalf("expected PreserveReadOnly enforced, got mode=%s approval=%s", roFollow.Mode, roFollow.Approval)
	}
	if roFollow.BoundWorkdir != "" {
		t.Fatalf("expected FollowUpCurrentWorkspace to clear BoundWorkdir, got %q", roFollow.BoundWorkdir)
	}
}

func TestScheduledWorktreeFollowUpExecutesInWorktreeAndRejectsDeletedDir(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mainDir, "app.txt"), []byte("main-original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte("wt-v0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hostEng, err := engine.New(mainDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(hostEng, store, nil)
	defer mgr.Close()

	var step atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := step.Add(1)
		switch n {
		case 1:
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c1","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"wt-v0\",\"new_text\":\"wt-v1\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		case 2:
			return sseResponse(`{"choices":[{"delta":{"content":"turn 1 ok"},"finish_reason":"stop"}]}`), nil
		case 3:
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c2","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"wt-v1\",\"new_text\":\"wt-v2\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		case 4:
			return sseResponse(`{"choices":[{"delta":{"content":"turn 2 ok"},"finish_reason":"stop"}]}`), nil
		case 5:
			// Read-only follow-up tries to edit and must be denied by worktreeService.
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"c3","function":{"name":"editor_edit","arguments":"{\"path\":\"app.txt\",\"old_text\":\"wt-v2\",\"new_text\":\"mutated\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		default:
			return sseResponse(`{"choices":[{"delta":{"content":"readonly done"},"finish_reason":"stop"}]}`), nil
		}
	})}

	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-sched-wt", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr.Broker(),
		HTTPClient: client,
	})

	// 1. Writable scheduled run continued in original worktree executes Turn 1 (SendPromptWait)
	// and Turn 2 (SendPrompt) inside wtDir without "Project ... is no longer attached".
	origWritable := Session{
		ID:            "sched-wt-writable",
		WorkspaceRoot: wtDir,
		BackendID:     "openai-sched-wt",
		BackendKind:   BackendOpenAICompat,
		Model:         "test",
		Mode:          ModeAgent,
		Approval:      ApprovalAuto,
		Messages: []Message{
			{ID: "u1", Role: "user", Text: "Initial scheduled run", Done: true},
			{ID: "a1", Role: "assistant", Text: "Scheduled report", Done: true},
		},
	}
	run := ScheduledRun{
		ID:            "run-wt-exec",
		TaskName:      "Scheduled WT",
		ExecutionRoot: wtDir,
		Status:        RunSucceeded,
	}

	follow, _, err := mgr.ContinueScheduledRun(origWritable, run, ScheduledRunFollowUpOptions{
		WorkspaceRoot:    mainDir,
		FallbackBackend:  "openai-sched-wt",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalAuto,
	})
	if err != nil {
		t.Fatalf("ContinueScheduledRun: %v", err)
	}
	if follow.BoundWorkdir != filepath.Clean(wtDir) || follow.WorkspaceRoot != filepath.Clean(wtDir) || follow.ScopeRoot != "" {
		t.Fatalf("unexpected follow session routing: ws=%q bound=%q scope=%q", follow.WorkspaceRoot, follow.BoundWorkdir, follow.ScopeRoot)
	}

	if err := mgr.SendPromptWait(context.Background(), follow, "openai-sched-wt", "follow-up turn 1", nil); err != nil {
		t.Fatalf("follow-up Turn 1 SendPromptWait failed: %v", err)
	}
	if gotWT, _ := os.ReadFile(filepath.Join(wtDir, "app.txt")); string(gotWT) != "wt-v1\n" {
		t.Fatalf("worktree app.txt after turn 1 = %q; want wt-v1", gotWT)
	}

	if err := mgr.SendPrompt(follow, "openai-sched-wt", "follow-up turn 2", nil, false); err != nil {
		t.Fatalf("follow-up Turn 2 SendPrompt failed: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for mgr.IsRunning(follow.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if mgr.IsRunning(follow.ID) {
		t.Fatal("follow-up Turn 2 did not finish")
	}
	snap, _ := mgr.SessionSnapshot(follow.ID)
	if last := snap.Messages[len(snap.Messages)-1]; last.Error != "" {
		t.Fatalf("follow-up Turn 2 recorded error: %q", last.Error)
	}
	if gotWT, _ := os.ReadFile(filepath.Join(wtDir, "app.txt")); string(gotWT) != "wt-v2\n" {
		t.Fatalf("worktree app.txt after turn 2 = %q; want wt-v2", gotWT)
	}

	// 2. Read-only scheduled run continued in original worktree preserves read-only and blocks writes.
	origRO := origWritable
	origRO.ID = "sched-wt-ro-exec"
	origRO.Mode = ModeAsk
	origRO.Approval = ApprovalReadOnly
	followRO, _, err := mgr.ContinueScheduledRun(origRO, run, ScheduledRunFollowUpOptions{
		WorkspaceRoot:    mainDir,
		FallbackBackend:  "openai-sched-wt",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalAuto,
	})
	if err != nil {
		t.Fatalf("ContinueScheduledRun RO: %v", err)
	}
	if err := mgr.SendPromptWait(context.Background(), followRO, "openai-sched-wt", "try edit", nil); err != nil {
		t.Fatalf("RO follow-up SendPromptWait failed: %v", err)
	}
	if gotWT, _ := os.ReadFile(filepath.Join(wtDir, "app.txt")); string(gotWT) != "wt-v2\n" {
		t.Fatalf("read-only follow-up mutated worktree app.txt: %q", gotWT)
	}
	if gotMain, _ := os.ReadFile(filepath.Join(mainDir, "app.txt")); string(gotMain) != "main-original\n" {
		t.Fatalf("main repo app.txt was mutated: %q", gotMain)
	}

	// 3. After deleting the worktree directory, follow-ups MUST fail immediately with ErrWorktreeUnavailable.
	callsBeforeDelete := step.Load()
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SendPromptWait(context.Background(), follow, "openai-sched-wt", "after delete wait", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait after worktree deletion = %v; want ErrWorktreeUnavailable", err)
	}
	if err := mgr.SendPrompt(follow, "openai-sched-wt", "after delete async", nil, false); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPrompt after worktree deletion = %v; want ErrWorktreeUnavailable", err)
	}
	if step.Load() != callsBeforeDelete {
		t.Fatalf("deleted worktree follow-up still invoked backend: before=%d after=%d", callsBeforeDelete, step.Load())
	}
}

func TestContinueScheduledRunRealGitWorktreeVerifiesAndRejectsMovedImpostor(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)
	movedDir := filepath.Join(filepath.Dir(wtDir), "wt-moved-followup")

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()
	mgr.RegisterBackend(&followUpFakeBackend{id: "claude_cli", kind: BackendClaudeCLI})

	orig := Session{
		ID:            "sched-real-git-wt",
		WorkspaceRoot: wtDir,
		BackendID:     "claude_cli",
		BackendKind:   BackendClaudeCLI,
		Mode:          ModeAsk,
		Approval:      ApprovalReadOnly,
		Messages: []Message{
			{ID: "u1", Role: "user", Text: "Audit in git worktree", Done: true},
			{ID: "a1", Role: "assistant", Text: "Report ready", Done: true},
		},
	}
	run := ScheduledRun{
		ID:            "run-real-git-wt",
		TaskName:      "Real Git WT Audit",
		ExecutionRoot: wtDir,
		Status:        RunSucceeded,
	}

	// 0. Unstamped legacy source session lacking BoundWorktreeInstanceID MUST fail closed.
	if sess, _, err := mgr.ContinueScheduledRun(orig, run, ScheduledRunFollowUpOptions{
		WorkspaceRoot:    repoDir,
		FallbackBackend:  "claude_cli",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalReview,
	}); !errors.Is(err, ErrWorktreeUnavailable) || sess != nil {
		t.Fatalf("ContinueScheduledRun on unstamped legacy worktree = (%+v, %v); want (nil, ErrWorktreeUnavailable)", sess, err)
	}

	// Stamp worktree identity onto orig (matching what createCheckout + sendPrompt persists).
	gitDir, instID, branch, err := StampWorktreeInstanceID(wtDir, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}
	orig.BoundWorkdir = wtDir
	orig.BoundRepoRoot = repoDir
	orig.BoundIsWorktree = true
	orig.BoundWorktreeGitDir = gitDir
	orig.BoundWorktreeInstanceID = instID
	orig.BoundWorktreeBranch = branch

	// 1. Live linked worktree succeeds, records BoundIsWorktree + BoundWorktreeGitDir + BoundWorktreeInstanceID + BoundWorktreeBranch + ForceReadOnly.
	follow, _, err := mgr.ContinueScheduledRun(orig, run, ScheduledRunFollowUpOptions{
		WorkspaceRoot:    repoDir,
		FallbackBackend:  "claude_cli",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalReview,
	})
	if err != nil {
		t.Fatalf("ContinueScheduledRun on valid git worktree failed: %v", err)
	}
	if !follow.BoundIsWorktree || follow.BoundWorktreeGitDir != gitDir || follow.BoundWorktreeInstanceID != instID || follow.BoundWorktreeBranch != "feature-wt" {
		t.Fatalf("expected BoundIsWorktree=true with gitDir/instanceID/branch set, got isWT=%v gitDir=%q inst=%q branch=%q",
			follow.BoundIsWorktree, follow.BoundWorktreeGitDir, follow.BoundWorktreeInstanceID, follow.BoundWorktreeBranch)
	}
	if !follow.ForceReadOnly || follow.Approval != ApprovalReadOnly || follow.Mode != ModeAsk {
		t.Fatalf("expected ForceReadOnly read-only follow-up, got forceRO=%v mode=%s approval=%s",
			follow.ForceReadOnly, follow.Mode, follow.Approval)
	}

	// 2. Move real worktree away and create plain impostor dir at old path -> MUST reject!
	runTestGit(t, repoDir, "worktree", "move", wtDir, movedDir)
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte("impostor\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, targetMode := range []FollowUpTargetMode{FollowUpAuto, FollowUpOriginalWorktree} {
		sess, _, err := mgr.ContinueScheduledRun(orig, run, ScheduledRunFollowUpOptions{
			WorkspaceRoot:    repoDir,
			FallbackBackend:  "claude_cli",
			FallbackMode:     ModeAgent,
			FallbackApproval: ApprovalReview,
			TargetMode:       targetMode,
		})
		if !errors.Is(err, ErrWorktreeUnavailable) {
			t.Fatalf("TargetMode=%q on moved+impostor worktree: err=%v; want ErrWorktreeUnavailable", targetMode, err)
		}
		if sess != nil {
			t.Fatalf("TargetMode=%q returned non-nil session on impostor dir: %+v", targetMode, sess)
		}
	}
}

func TestContinueScheduledRunRejectsRecreatedWorktreeAtSamePath(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()
	mgr.RegisterBackend(&followUpFakeBackend{id: "claude_cli", kind: BackendClaudeCLI})

	gitDir, instID, branch, err := StampWorktreeInstanceID(wtDir, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}
	orig := Session{
		ID:                      "sched-recreated-wt",
		WorkspaceRoot:           wtDir,
		BoundWorkdir:            wtDir,
		BoundRepoRoot:           repoDir,
		BoundIsWorktree:         true,
		BoundWorktreeGitDir:     gitDir,
		BoundWorktreeInstanceID: instID,
		BoundWorktreeBranch:     branch,
		BackendID:               "claude_cli",
		BackendKind:             BackendClaudeCLI,
		Mode:                    ModeAsk,
		Approval:                ApprovalReadOnly,
		Messages: []Message{
			{ID: "u1", Role: "user", Text: "Audit in git worktree", Done: true},
			{ID: "a1", Role: "assistant", Text: "Report ready", Done: true},
		},
	}
	run := ScheduledRun{
		ID:            "run-recreated-wt",
		TaskName:      "Recreated WT Audit",
		ExecutionRoot: wtDir,
		Status:        RunSucceeded,
	}

	// Remove and recreate worktree on a different branch at the EXACT SAME path.
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	runTestGit(t, repoDir, "worktree", "add", "-b", "recreated-branch", wtDir, "HEAD")

	for _, targetMode := range []FollowUpTargetMode{FollowUpAuto, FollowUpOriginalWorktree} {
		sess, _, err := mgr.ContinueScheduledRun(orig, run, ScheduledRunFollowUpOptions{
			WorkspaceRoot:    repoDir,
			FallbackBackend:  "claude_cli",
			FallbackMode:     ModeAgent,
			FallbackApproval: ApprovalReview,
			TargetMode:       targetMode,
		})
		if !errors.Is(err, ErrWorktreeUnavailable) {
			t.Fatalf("TargetMode=%q on recreated worktree at same path: err=%v; want ErrWorktreeUnavailable", targetMode, err)
		}
		if sess != nil {
			t.Fatalf("TargetMode=%q returned non-nil session on recreated worktree: %+v", targetMode, sess)
		}
	}
}

func TestScheduledCheckoutPersistsWorktreeInstanceIDAndRejectsRecreatedFollowUp(t *testing.T) {
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "init")
	if err := os.WriteFile(filepath.Join(repoDir, "report.txt"), []byte("committed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "add", "report.txt")
	runTestGit(t, repoDir, "commit", "-m", "initial")

	hostEng, err := engine.New(repoDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	hostEng.ConfigureLSPs(nil)
	hostEng.SetMCPPolicy("Auto", false)

	sessStore := NewSessionStore(t.TempDir())
	mgr := NewManager(hostEng, sessStore, nil)
	defer mgr.Close()

	var step atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if step.Add(1) == 1 {
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"sched_edit","function":{"name":"editor_edit","arguments":"{\"path\":\"report.txt\",\"old_text\":\"committed\",\"new_text\":\"scheduled-ok\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		}
		return sseResponse(`{"choices":[{"delta":{"content":"scheduled done"},"finish_reason":"stop"}]}`), nil
	})}
	mgr.RegisterBackend(&OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "openai-sched-bind", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     mgr.Broker(),
		HTTPClient: client,
	})

	schedStore := NewScheduledStore(t.TempDir(), repoDir)
	runner := &ScheduledRunner{
		manager: mgr,
		store:   schedStore,
		root:    repoDir,
	}
	execRoot := filepath.Join(schedStore.dir, "worktrees", "run-bind-1")
	run := ScheduledRun{
		ID:            "run-bind-1",
		TaskName:      "Scheduled Worktree Binding",
		SessionID:     "sess-sched-bind-1",
		ExecutionRoot: execRoot,
		Status:        RunSucceeded,
		StartedAt:     time.Now(),
	}
	task := ScheduledTask{
		Name:            "Scheduled Worktree Binding",
		Prompt:          "Update report.txt",
		BackendID:       "openai-sched-bind",
		Mode:            ModeAgent,
		Approval:        ApprovalAuto,
		Permission:      ScheduleAutomatic,
		ExecutionTarget: ScheduleWorktree,
	}

	// 1. Real prepareEnvironment -> createCheckout MUST stamp and capture worktree identity.
	env, err := runner.prepareEnvironment(context.Background(), task, run)
	if err != nil {
		t.Fatalf("prepareEnvironment: %v", err)
	}
	if !env.isolated || env.boundWorktreeGitDir == "" || env.boundWorktreeInstanceID == "" || env.boundWorktreeDir == "" || env.boundRepoRoot == "" {
		env.close()
		t.Fatalf("prepareEnvironment lost worktree identity: dir=%q repo=%q gitDir=%q inst=%q",
			env.boundWorktreeDir, env.boundRepoRoot, env.boundWorktreeGitDir, env.boundWorktreeInstanceID)
	}
	if !env.service.enforceWorktreeIdentity || env.service.boundWorktreeInstanceID != env.boundWorktreeInstanceID {
		env.close()
		t.Fatalf("scheduledToolService did not bind worktree identity: enforce=%v inst=%q",
			env.service.enforceWorktreeIdentity, env.service.boundWorktreeInstanceID)
	}

	// 2. Execute scheduled turn via Manager.sendPrompt and verify disk persistence.
	schedSess := &Session{
		ID:            run.SessionID,
		WorkspaceRoot: env.service.RootDir(),
		Title:         task.Name,
		BackendID:     task.BackendID,
		Mode:          task.Mode,
		Approval:      task.Approval,
		CreatedAt:     run.StartedAt,
		UpdatedAt:     run.StartedAt,
	}
	finished := make(chan error, 1)
	if err := mgr.sendPrompt(context.Background(), schedSess, task.BackendID, task.Prompt, nil, false, finished, env); err != nil {
		env.close()
		t.Fatalf("sendPrompt scheduled: %v", err)
	}
	if err := <-finished; err != nil {
		env.close()
		t.Fatalf("scheduled turn finished with err: %v", err)
	}
	env.close()

	if got, err := os.ReadFile(filepath.Join(execRoot, "report.txt")); err != nil || string(got) != "scheduled-ok\n" {
		t.Fatalf("scheduled worktree report.txt = %q (%v); want scheduled-ok", got, err)
	}

	reloaded, err := sessStore.Load(execRoot, run.SessionID)
	if err != nil {
		t.Fatalf("sessStore.Load scheduled session: %v", err)
	}
	if !reloaded.BoundIsWorktree ||
		!sameCanonicalWorkspaceDir(reloaded.BoundWorkdir, execRoot) ||
		!sameCanonicalWorkspaceDir(reloaded.BoundRepoRoot, repoDir) ||
		reloaded.BoundWorktreeGitDir != env.boundWorktreeGitDir ||
		reloaded.BoundWorktreeInstanceID != env.boundWorktreeInstanceID {
		t.Fatalf("persisted scheduled session missing worktree binding: isWT=%v dir=%q repo=%q gitDir=%q inst=%q (want dir~=%q repo~=%q gitDir=%q inst=%q)",
			reloaded.BoundIsWorktree, reloaded.BoundWorkdir, reloaded.BoundRepoRoot,
			reloaded.BoundWorktreeGitDir, reloaded.BoundWorktreeInstanceID,
			execRoot, repoDir, env.boundWorktreeGitDir, env.boundWorktreeInstanceID)
	}
	if IsLegacyUnstampedWorktreeSession(reloaded) {
		t.Fatal("persisted scheduled session should NOT be flagged as legacy unstamped")
	}

	// 3. Intact worktree: ContinueScheduledRun SUCCEEDS and preserves exact instance identity.
	follow, _, err := mgr.ContinueScheduledRun(*reloaded, run, ScheduledRunFollowUpOptions{
		WorkspaceRoot:    repoDir,
		FallbackBackend:  "openai-sched-bind",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalAuto,
	})
	if err != nil {
		t.Fatalf("ContinueScheduledRun on intact scheduled worktree failed: %v", err)
	}
	if !follow.BoundIsWorktree ||
		follow.BoundWorktreeGitDir != env.boundWorktreeGitDir ||
		follow.BoundWorktreeInstanceID != env.boundWorktreeInstanceID {
		t.Fatalf("follow-up lost worktree binding: isWT=%v gitDir=%q inst=%q",
			follow.BoundIsWorktree, follow.BoundWorktreeGitDir, follow.BoundWorktreeInstanceID)
	}

	// 4. Remove and recreate a detached worktree at the EXACT SAME path -> MUST reject!
	runTestGit(t, repoDir, "worktree", "remove", "--force", execRoot)
	runTestGit(t, repoDir, "worktree", "add", "--detach", execRoot, "HEAD")

	for _, targetMode := range []FollowUpTargetMode{FollowUpAuto, FollowUpOriginalWorktree} {
		sess, _, err := mgr.ContinueScheduledRun(*reloaded, run, ScheduledRunFollowUpOptions{
			WorkspaceRoot:    repoDir,
			FallbackBackend:  "openai-sched-bind",
			FallbackMode:     ModeAgent,
			FallbackApproval: ApprovalAuto,
			TargetMode:       targetMode,
		})
		if !errors.Is(err, ErrWorktreeUnavailable) {
			t.Fatalf("ContinueScheduledRun(TargetMode=%q) on recreated scheduled worktree = %v; want ErrWorktreeUnavailable", targetMode, err)
		}
		if sess != nil {
			t.Fatalf("ContinueScheduledRun(TargetMode=%q) returned non-nil session on recreated worktree: %+v", targetMode, sess)
		}
	}

	// Sending a turn on the previously created follow-up session MUST also fail closed.
	if err := mgr.SendPromptWait(context.Background(), follow, "openai-sched-bind", "after recreate", nil); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("SendPromptWait on follow-up after scheduled worktree recreation = %v; want ErrWorktreeUnavailable", err)
	}
}

func TestR5VerifyWorktreeInstanceStrictRejectsEmptyExpectedID(t *testing.T) {
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	gitDir, instID, branch, err := StampWorktreeInstanceID(wtDir, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}
	if gitDir == "" || instID == "" || branch != "feature-wt" {
		t.Fatalf("unexpected stamp result: gitDir=%q inst=%q branch=%q", gitDir, instID, branch)
	}

	// Empty or whitespace expectedInstanceID MUST fail closed with ErrWorktreeUnavailable.
	for _, empty := range []string{"", "   ", "\t\n"} {
		if _, _, _, err := VerifyWorktreeInstanceStrict(wtDir, repoDir, gitDir, empty, branch); !errors.Is(err, ErrWorktreeUnavailable) {
			t.Fatalf("VerifyWorktreeInstanceStrict(expectedInstanceID=%q) = %v; want ErrWorktreeUnavailable", empty, err)
		}
	}

	// Backward-compatible VerifyWorktreeInstance continues to allow empty expectedInstanceID.
	if gotGitDir, gotInst, gotBranch, err := VerifyWorktreeInstance(wtDir, repoDir, gitDir, "", branch); err != nil ||
		gotGitDir != gitDir || gotInst != instID || gotBranch != branch {
		t.Fatalf("VerifyWorktreeInstance backward compat = (%q, %q, %q, %v); want (%q, %q, %q, nil)",
			gotGitDir, gotInst, gotBranch, err, gitDir, instID, branch)
	}

	// Exact expectedInstanceID succeeds.
	if gotGitDir, gotInst, gotBranch, err := VerifyWorktreeInstanceStrict(wtDir, repoDir, gitDir, instID, branch); err != nil ||
		gotGitDir != gitDir || gotInst != instID || gotBranch != branch {
		t.Fatalf("VerifyWorktreeInstanceStrict exact = (%q, %q, %q, %v); want (%q, %q, %q, nil)",
			gotGitDir, gotInst, gotBranch, err, gitDir, instID, branch)
	}

	// Mismatched expectedInstanceID fails closed.
	if _, _, _, err := VerifyWorktreeInstanceStrict(wtDir, repoDir, gitDir, "wtinst-mismatch", branch); !errors.Is(err, ErrWorktreeUnavailable) {
		t.Fatalf("VerifyWorktreeInstanceStrict mismatched = %v; want ErrWorktreeUnavailable", err)
	}
}

func TestCanonicalSchedulePathAndSameWorkspaceDirTrailingSpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces from directory names")
	}
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	repoSpace := filepath.Join(base, "repo ")
	repoLeadSpace := filepath.Join(base, " repo")
	for _, dir := range []string{repoDir, repoSpace, repoLeadSpace} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", dir, err)
		}
	}

	ia, err := os.Stat(repoDir)
	if err != nil {
		t.Fatalf("Stat(%q): %v", repoDir, err)
	}
	ib, err := os.Stat(repoSpace)
	if err != nil {
		t.Fatalf("Stat(%q): %v", repoSpace, err)
	}
	if os.SameFile(ia, ib) {
		t.Skip("filesystem does not distinguish trailing spaces in directory names")
	}

	if sameCanonicalWorkspaceDir(repoDir, repoSpace) || sameCanonicalWorkspaceDir(repoSpace, repoDir) {
		t.Fatalf("sameCanonicalWorkspaceDir merged distinct dirs %q and %q", repoDir, repoSpace)
	}
	if !sameCanonicalWorkspaceDir(repoSpace, repoSpace) {
		t.Fatalf("sameCanonicalWorkspaceDir(%q, %q) = false; want true", repoSpace, repoSpace)
	}
	if !sameCanonicalWorkspaceDir(repoSpace, repoSpace+string(filepath.Separator)) {
		t.Fatalf("sameCanonicalWorkspaceDir failed for trailing separator on trailing-space dir")
	}
	if sameCanonicalWorkspaceDir(repoDir, repoLeadSpace) || !sameCanonicalWorkspaceDir(repoLeadSpace, repoLeadSpace) {
		t.Fatalf("sameCanonicalWorkspaceDir mishandled leading-space dir %q vs %q", repoLeadSpace, repoDir)
	}

	canonRepo := canonicalSchedulePath(repoDir)
	canonSpace := canonicalSchedulePath(repoSpace)
	canonLead := canonicalSchedulePath(repoLeadSpace)
	if canonRepo == "" || canonSpace == "" || canonLead == "" {
		t.Fatalf("canonicalSchedulePath returned empty: repo=%q space=%q lead=%q", canonRepo, canonSpace, canonLead)
	}
	if canonRepo == canonSpace {
		t.Fatalf("canonicalSchedulePath collapsed %q and %q into %q", repoDir, repoSpace, canonRepo)
	}
	if !strings.HasSuffix(canonSpace, "repo ") {
		t.Fatalf("canonicalSchedulePath(%q) = %q; trailing space was lost", repoSpace, canonSpace)
	}
	if canonRepo == canonLead || !strings.HasSuffix(canonLead, string(filepath.Separator)+" repo") {
		t.Fatalf("canonicalSchedulePath(%q) = %q; leading space was lost", repoLeadSpace, canonLead)
	}

	// Non-existent paths with trailing space must also stay distinct.
	missingPlain := filepath.Join(base, "missing")
	missingSpace := filepath.Join(base, "missing ")
	if canonicalSchedulePath(missingPlain) == canonicalSchedulePath(missingSpace) {
		t.Fatalf("canonicalSchedulePath merged non-existent %q and %q", missingPlain, missingSpace)
	}
	if sameCanonicalWorkspaceDir(missingPlain, missingSpace) {
		t.Fatalf("sameCanonicalWorkspaceDir merged non-existent %q and %q", missingPlain, missingSpace)
	}
	if !sameCanonicalWorkspaceDir(missingSpace, missingSpace) {
		t.Fatalf("sameCanonicalWorkspaceDir(%q, %q) = false; want true", missingSpace, missingSpace)
	}

	// Purely whitespace non-existent inputs still behave as empty.
	for _, blank := range []string{"", "   ", "\t\n"} {
		if got := canonicalSchedulePath(blank); got != "" {
			t.Fatalf("canonicalSchedulePath(%q) = %q; want empty", blank, got)
		}
		if sameCanonicalWorkspaceDir(blank, repoDir) || sameCanonicalWorkspaceDir(blank, blank) {
			t.Fatalf("sameCanonicalWorkspaceDir accepted blank input %q", blank)
		}
	}
}

func TestCanonicalSchedulePathSymlinkDotDotAndCaseSpelling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
	}
	base := t.TempDir()
	holder := filepath.Join(base, "HolderDir")
	targetParent := filepath.Join(base, "TargetParent")
	targetSub := filepath.Join(targetParent, "SubDir")
	for _, dir := range []string{holder, targetSub} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", dir, err)
		}
	}

	linkPath := filepath.Join(holder, "LinkToSub")
	if err := os.Symlink(targetSub, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	sep := string(filepath.Separator)
	// Construct raw "<symlink>/.." WITHOUT filepath.Join (which would Clean it lexically).
	linkDotDot := linkPath + sep + ".."
	linkDotDotSlash := linkDotDot + sep
	linkDotDotMissing := linkDotDot + sep + "MissingLeaf"
	linkMissingDotDot := linkPath + sep + "MissingChild" + sep + ".."

	stLink, err := os.Stat(linkDotDot)
	if err != nil {
		t.Fatalf("Stat(%q): %v", linkDotDot, err)
	}
	stTarget, err := os.Stat(targetParent)
	if err != nil {
		t.Fatalf("Stat(%q): %v", targetParent, err)
	}
	if !os.SameFile(stLink, stTarget) {
		t.Fatalf("OS did not resolve %q to %q", linkDotDot, targetParent)
	}

	canonTarget := canonicalSchedulePath(targetParent)
	canonHolder := canonicalSchedulePath(holder)
	canonSub := canonicalSchedulePath(targetSub)

	if got := canonicalSchedulePath(linkDotDot); got != canonTarget {
		t.Fatalf("canonicalSchedulePath(%q) = %q; want %q (holder was %q)", linkDotDot, got, canonTarget, canonHolder)
	}
	if got := canonicalSchedulePath(linkDotDotSlash); got != canonTarget {
		t.Fatalf("canonicalSchedulePath(%q) = %q; want %q", linkDotDotSlash, got, canonTarget)
	}
	if !sameCanonicalWorkspaceDir(linkDotDot, targetParent) || sameCanonicalWorkspaceDir(linkDotDot, holder) {
		t.Fatalf("sameCanonicalWorkspaceDir disagreed with OS semantics for %q", linkDotDot)
	}
	if got := evalCanonicalRawPath(linkDotDot); got != canonTarget {
		t.Fatalf("evalCanonicalRawPath(%q) = %q; want %q", linkDotDot, got, canonTarget)
	}

	wantMissing := filepath.Join(canonTarget, "MissingLeaf")
	if got := canonicalSchedulePath(linkDotDotMissing); got != wantMissing {
		t.Fatalf("canonicalSchedulePath(%q) = %q; want %q", linkDotDotMissing, got, wantMissing)
	}
	if got := evalCanonicalRawPath(linkDotDotMissing); got != wantMissing {
		t.Fatalf("evalCanonicalRawPath(%q) = %q; want %q", linkDotDotMissing, got, wantMissing)
	}
	if !sameCanonicalWorkspaceDir(linkDotDotMissing, filepath.Join(targetParent, "MissingLeaf")) {
		t.Fatalf("sameCanonicalWorkspaceDir(%q, target/MissingLeaf) = false; want true", linkDotDotMissing)
	}
	if sameCanonicalWorkspaceDir(linkDotDotMissing, filepath.Join(holder, "MissingLeaf")) {
		t.Fatalf("sameCanonicalWorkspaceDir(%q, holder/MissingLeaf) = true; want false", linkDotDotMissing)
	}

	if got := canonicalSchedulePath(linkMissingDotDot); got != canonSub {
		t.Fatalf("canonicalSchedulePath(%q) = %q; want %q", linkMissingDotDot, got, canonSub)
	}

	// Relative symlink target followed by ".." must also resolve through the target.
	relSymPath := filepath.Join(holder, "RelLinkToSub")
	if err := os.Symlink(filepath.Join("..", "TargetParent", "SubDir"), relSymPath); err != nil {
		t.Fatalf("Symlink(relative): %v", err)
	}
	relSymDotDot := relSymPath + sep + ".."
	if got := canonicalSchedulePath(relSymDotDot); got != canonTarget {
		t.Fatalf("canonicalSchedulePath(relSymlink %q) = %q; want %q", relSymDotDot, got, canonTarget)
	}
	if got := evalCanonicalRawPath(relSymDotDot); got != canonTarget {
		t.Fatalf("evalCanonicalRawPath(relSymlink %q) = %q; want %q", relSymDotDot, got, canonTarget)
	}

	// Invalid "<regular-file>/.." (ENOTDIR) must NOT match an existing parent dir.
	regFile := filepath.Join(targetParent, "plain.txt")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sameCanonicalWorkspaceDir(regFile+sep+"..", targetParent) {
		t.Fatalf("sameCanonicalWorkspaceDir matched invalid %q with %q", regFile+sep+"..", targetParent)
	}

	// Relative "<symlink>/.." must also resolve symlinks before collapsing "..".
	t.Chdir(holder)
	relLinkDotDot := "LinkToSub" + sep + ".."
	relLinkDotDotMissing := relLinkDotDot + sep + "MissingLeaf"
	if got := canonicalSchedulePath(relLinkDotDot); got != canonTarget {
		t.Fatalf("canonicalSchedulePath(rel %q) = %q; want %q", relLinkDotDot, got, canonTarget)
	}
	if got := canonicalSchedulePath(relLinkDotDotMissing); got != wantMissing {
		t.Fatalf("canonicalSchedulePath(rel %q) = %q; want %q", relLinkDotDotMissing, got, wantMissing)
	}

	// On case-insensitive APFS (macOS), mixed-case spelling through "<symlink>/.."
	// must recover the exact on-disk casing of targetParent.
	if runtime.GOOS == "darwin" {
		lowerLinkDotDot := filepath.Join(holder, "linktosub") + sep + ".."
		if stLower, err := os.Stat(lowerLinkDotDot); err == nil && os.SameFile(stLower, stTarget) {
			if got := canonicalSchedulePath(lowerLinkDotDot); got != canonTarget {
				t.Fatalf("darwin case recovery for %q = %q; want %q", lowerLinkDotDot, got, canonTarget)
			}
			lowerMissing := lowerLinkDotDot + sep + "MissingLeaf"
			if got := canonicalSchedulePath(lowerMissing); got != wantMissing {
				t.Fatalf("darwin case recovery for %q = %q; want %q", lowerMissing, got, wantMissing)
			}
		}
	}
}

func TestContinueScheduledRunWorktreeTrailingSpaceIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces from directory names")
	}
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	wtDir := filepath.Join(base, "repo ")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "init")
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("host-v0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "add", "app.txt")
	runTestGit(t, repoDir, "commit", "-m", "initial")
	runTestGit(t, repoDir, "worktree", "add", "-b", "wt-space-branch", wtDir)

	repoInfo, err := os.Stat(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	wtInfo, err := os.Stat(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(repoInfo, wtInfo) {
		t.Skip("filesystem does not distinguish trailing spaces in directory names")
	}

	if !isGitRepoRoot(repoDir) || isLinkedWorktreeMarker(repoDir) {
		t.Fatalf("unexpected git markers for main repo %q", repoDir)
	}
	if !isLinkedWorktreeMarker(wtDir) {
		t.Fatalf("isLinkedWorktreeMarker(%q) = false; want true", wtDir)
	}
	if gotBranch := ReadWorktreeBranch(wtDir); gotBranch != "wt-space-branch" {
		t.Fatalf("ReadWorktreeBranch(%q) = %q; want wt-space-branch", wtDir, gotBranch)
	}

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()
	mgr.RegisterBackend(&followUpFakeBackend{id: "claude_cli", kind: BackendClaudeCLI})

	run := ScheduledRun{
		ID:            "run-wt-space",
		TaskName:      "Trailing Space Worktree Audit",
		ExecutionRoot: wtDir,
		Status:        RunSucceeded,
	}

	// 1. Historical unstamped worktree session (both marked and unmarked) MUST fail
	// closed with ErrWorktreeUnavailable and NEVER fall back to main repo `repo`.
	for _, tc := range []struct {
		name string
		orig Session
	}{
		{
			name: "marked unstamped legacy worktree",
			orig: Session{
				ID:              "sched-space-legacy-marked",
				WorkspaceRoot:   wtDir,
				BoundWorkdir:    wtDir,
				BoundRepoRoot:   repoDir,
				BoundIsWorktree: true,
				BackendID:       "claude_cli",
				BackendKind:     BackendClaudeCLI,
				Mode:            ModeAsk,
				Approval:        ApprovalReadOnly,
				Messages: []Message{
					{ID: "u1", Role: "user", Text: "Audit", Done: true},
					{ID: "a1", Role: "assistant", Text: "Done", Done: true},
				},
			},
		},
		{
			name: "unmarked legacy worktree",
			orig: Session{
				ID:            "sched-space-legacy-unmarked",
				WorkspaceRoot: wtDir,
				BackendID:     "claude_cli",
				BackendKind:   BackendClaudeCLI,
				Mode:          ModeAsk,
				Approval:      ApprovalReadOnly,
				Messages: []Message{
					{ID: "u1", Role: "user", Text: "Audit", Done: true},
					{ID: "a1", Role: "assistant", Text: "Done", Done: true},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, forkCLI, err := mgr.ContinueScheduledRun(tc.orig, run, ScheduledRunFollowUpOptions{
				WorkspaceRoot:    repoDir,
				FallbackBackend:  "claude_cli",
				FallbackMode:     ModeAgent,
				FallbackApproval: ApprovalReview,
				TargetMode:       FollowUpAuto,
			})
			if !errors.Is(err, ErrWorktreeUnavailable) || sess != nil || forkCLI {
				t.Fatalf("ContinueScheduledRun(FollowUpAuto) on %s = (sess=%+v, fork=%v, err=%v); want (nil, false, ErrWorktreeUnavailable)",
					tc.name, sess, forkCLI, err)
			}
			if listed := store.List(repoDir, ""); len(listed) != 0 {
				t.Fatalf("legacy trailing-space worktree silently persisted session in host repo: %+v", listed)
			}
		})
	}

	// 2. Stamped real linked git worktree `repo ` MUST stamp, verify, and stay bound to
	// `repo ` under FollowUpAuto without ever falling back to main repo `repo`.
	gitDir, instID, branch, err := StampWorktreeInstanceID(wtDir, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID(%q, %q): %v", wtDir, repoDir, err)
	}
	if gitDir == "" || instID == "" || branch != "wt-space-branch" {
		t.Fatalf("unexpected stamp for trailing-space worktree: gitDir=%q inst=%q branch=%q", gitDir, instID, branch)
	}
	if _, _, _, err := VerifyWorktreeInstanceFull(wtDir, repoDir, gitDir, instID, branch, false); err != nil {
		t.Fatalf("VerifyWorktreeInstanceFull(%q): %v", wtDir, err)
	}

	stampedOrig := Session{
		ID:                      "sched-space-stamped",
		WorkspaceRoot:           wtDir,
		BoundWorkdir:            wtDir,
		BoundRepoRoot:           repoDir,
		BoundIsWorktree:         true,
		BoundWorktreeGitDir:     gitDir,
		BoundWorktreeInstanceID: instID,
		BoundWorktreeBranch:     branch,
		BackendID:               "claude_cli",
		BackendKind:             BackendClaudeCLI,
		CLISessionID:            "wt-space-cli-id",
		Mode:                    ModeAsk,
		Approval:                ApprovalReadOnly,
		Messages: []Message{
			{ID: "u1", Role: "user", Text: "Audit in trailing-space worktree", Done: true},
			{ID: "a1", Role: "assistant", Text: "Report ready", Done: true},
		},
	}

	follow, forkCLI, err := mgr.ContinueScheduledRun(stampedOrig, run, ScheduledRunFollowUpOptions{
		SourceRoot:       wtDir,
		WorkspaceRoot:    repoDir,
		FallbackBackend:  "claude_cli",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalReview,
		TargetMode:       FollowUpAuto,
	})
	if err != nil {
		t.Fatalf("ContinueScheduledRun(FollowUpAuto) on stamped trailing-space worktree failed: %v", err)
	}
	if follow.WorkspaceRoot != wtDir || follow.BoundWorkdir != wtDir {
		t.Fatalf("follow-up dropped trailing-space worktree binding: ws=%q bound=%q; want %q",
			follow.WorkspaceRoot, follow.BoundWorkdir, wtDir)
	}
	if sameCanonicalWorkspaceDir(follow.WorkspaceRoot, repoDir) {
		t.Fatalf("follow-up wrongly pointed at main host repo %q", repoDir)
	}
	if !follow.BoundIsWorktree || follow.BoundRepoRoot != repoDir ||
		follow.BoundWorktreeGitDir != gitDir || follow.BoundWorktreeInstanceID != instID ||
		follow.BoundWorktreeBranch != "wt-space-branch" {
		t.Fatalf("follow-up lost worktree metadata: isWT=%v repo=%q gitDir=%q inst=%q branch=%q",
			follow.BoundIsWorktree, follow.BoundRepoRoot, follow.BoundWorktreeGitDir, follow.BoundWorktreeInstanceID, follow.BoundWorktreeBranch)
	}
	if !follow.ForceReadOnly || follow.Approval != ApprovalReadOnly || follow.Mode != ModeAsk {
		t.Fatalf("read-only trailing-space worktree escalated: forceRO=%v mode=%s approval=%s",
			follow.ForceReadOnly, follow.Mode, follow.Approval)
	}
	if forkCLI || follow.CLISessionID != "" {
		t.Fatalf("expected CLISessionID cleared across worktree boundary, got forkCLI=%v cliID=%q", forkCLI, follow.CLISessionID)
	}

	att := BuildScheduledRunContextAttachment(run, repoDir, "app.txt")
	if !strings.Contains(att.Content, "Run execution worktree: "+wtDir) || !strings.Contains(att.Content, "Current IDE workspace: "+repoDir) {
		t.Fatalf("context attachment collapsed trailing-space worktree into host workspace: %q", att.Content)
	}

	// 3. Passing "<symlink>/.." pointing at the trailing-space worktree MUST resolve
	// through the symlink to `repo ` and stay bound to it (never collapsing lexically).
	wtSub := filepath.Join(wtDir, "sub")
	if err := os.MkdirAll(wtSub, 0o755); err != nil {
		t.Fatal(err)
	}
	symHolder := filepath.Join(base, "sym-holder")
	if err := os.MkdirAll(symHolder, 0o755); err != nil {
		t.Fatal(err)
	}
	linkToWtSub := filepath.Join(symHolder, "link-wt-sub")
	if err := os.Symlink(wtSub, linkToWtSub); err == nil {
		symRun := run
		symRun.ExecutionRoot = linkToWtSub + string(filepath.Separator) + ".."
		followSym, _, err := mgr.ContinueScheduledRun(stampedOrig, symRun, ScheduledRunFollowUpOptions{
			WorkspaceRoot:    repoDir,
			FallbackBackend:  "claude_cli",
			FallbackMode:     ModeAgent,
			FallbackApproval: ApprovalReview,
			TargetMode:       FollowUpAuto,
		})
		if err != nil {
			t.Fatalf("ContinueScheduledRun via <symlink>/.. to trailing-space worktree failed: %v", err)
		}
		if !sameCanonicalWorkspaceDir(followSym.WorkspaceRoot, wtDir) || sameCanonicalWorkspaceDir(followSym.WorkspaceRoot, symHolder) {
			t.Fatalf("ContinueScheduledRun collapsed <symlink>/..: got ws=%q; want %q (not %q)", followSym.WorkspaceRoot, wtDir, symHolder)
		}
		if !followSym.BoundIsWorktree || followSym.BoundWorktreeInstanceID != instID {
			t.Fatalf("ContinueScheduledRun via <symlink>/.. lost worktree binding: isWT=%v inst=%q", followSym.BoundIsWorktree, followSym.BoundWorktreeInstanceID)
		}
	}

	// 4. Even when opts.WorkspaceRoot equals wtDir itself, a worktree-marked source record
	// MUST keep its worktree binding and verify identity (never strip binding on string equality).
	followSameHost, _, err := mgr.ContinueScheduledRun(stampedOrig, run, ScheduledRunFollowUpOptions{
		WorkspaceRoot:    wtDir,
		FallbackBackend:  "claude_cli",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalReview,
		TargetMode:       FollowUpAuto,
	})
	if err != nil {
		t.Fatalf("ContinueScheduledRun(FollowUpAuto) with host==worktree failed: %v", err)
	}
	if !followSameHost.BoundIsWorktree || followSameHost.BoundWorktreeInstanceID != instID || !followSameHost.ForceReadOnly {
		t.Fatalf("host==worktree follow-up stripped worktree constraints: isWT=%v inst=%q forceRO=%v",
			followSameHost.BoundIsWorktree, followSameHost.BoundWorktreeInstanceID, followSameHost.ForceReadOnly)
	}

	// 4. Worktree-marked source record MUST fail closed on ANY ambiguity, mismatch,
	// host collision, or missing execution root.
	badInst := stampedOrig
	badInst.BoundWorktreeInstanceID = "wtinst-wrong"
	badHostRun := run
	badHostRun.ExecutionRoot = repoDir
	emptyExecRun := run
	emptyExecRun.ExecutionRoot = ""
	otherDir := t.TempDir()
	conflictRun := run
	conflictRun.ExecutionRoot = otherDir
	unmarkedMissingExec := Session{
		ID:            "sched-space-unmarked-missing-exec",
		WorkspaceRoot: wtDir,
		BackendID:     "claude_cli",
		BackendKind:   BackendClaudeCLI,
		Messages:      stampedOrig.Messages,
	}

	for _, tc := range []struct {
		name string
		src  Session
		run  ScheduledRun
		ws   string
	}{
		{name: "execution root collides with host repo", src: stampedOrig, run: badHostRun, ws: repoDir},
		{name: "execution root empty on worktree-marked session", src: stampedOrig, run: emptyExecRun, ws: repoDir},
		{name: "execution root conflicts with bound workdir", src: stampedOrig, run: conflictRun, ws: repoDir},
		{name: "instance ID mismatch with host==repo", src: badInst, run: run, ws: repoDir},
		{name: "instance ID mismatch with host==wt", src: badInst, run: run, ws: wtDir},
		{name: "unmarked linked-worktree session with empty exec root", src: unmarkedMissingExec, run: emptyExecRun, ws: repoDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, _, err := mgr.ContinueScheduledRun(tc.src, tc.run, ScheduledRunFollowUpOptions{
				WorkspaceRoot:    tc.ws,
				FallbackBackend:  "claude_cli",
				FallbackMode:     ModeAgent,
				FallbackApproval: ApprovalReview,
				TargetMode:       FollowUpAuto,
			})
			if !errors.Is(err, ErrWorktreeUnavailable) || sess != nil {
				t.Fatalf("%s: got (sess=%+v, err=%v); want (nil, ErrWorktreeUnavailable)", tc.name, sess, err)
			}
		})
	}

	// 5. Removing `repo ` worktree MUST fail closed and NEVER fall back to `repo`.
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	if sess, _, err := mgr.ContinueScheduledRun(stampedOrig, run, ScheduledRunFollowUpOptions{
		WorkspaceRoot:    repoDir,
		FallbackBackend:  "claude_cli",
		FallbackMode:     ModeAgent,
		FallbackApproval: ApprovalReview,
		TargetMode:       FollowUpAuto,
	}); !errors.Is(err, ErrWorktreeUnavailable) || sess != nil {
		t.Fatalf("removed trailing-space worktree = (sess=%+v, err=%v); want (nil, ErrWorktreeUnavailable)", sess, err)
	}
	if listed := store.List(repoDir, ""); len(listed) != 0 {
		t.Fatalf("removed trailing-space worktree silently persisted session in host repo: %+v", listed)
	}
}
