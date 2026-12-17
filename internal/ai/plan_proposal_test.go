package ai

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParsePlanProposalMarkdownNestedCodeAndJSON(t *testing.T) {
	raw := strings.Join([]string{
		"我已经梳理完代码结构，下面是完整方案：",
		"",
		"~~~~gode-plan",
		"# 重构缓存层实施规划",
		"",
		"将内存缓存替换为带 TTL 的分片缓存，避免高并发锁竞争。",
		"",
		"1. 新增 `ShardedCache` 结构体和过期清理逻辑",
		"2. 接入 `internal/engine` 并补充并发单测",
		"",
		"```go",
		"type ShardedCache struct { shards [16]*shard }",
		"```",
		"~~~~",
		"",
		"确认后我立即开始实施。",
	}, "\n")

	visible, prop := ParsePlanProposal(raw)
	if prop == nil {
		t.Fatalf("expected PlanProposal from ~~~~gode-plan fence")
	}
	if prop.Source != PlanSourceFence {
		t.Fatalf("Source = %q, want %q", prop.Source, PlanSourceFence)
	}
	if prop.Title != "重构缓存层实施规划" {
		t.Fatalf("Title = %q, want 重构缓存层实施规划", prop.Title)
	}
	if !strings.Contains(prop.Content, "type ShardedCache struct") {
		t.Fatalf("nested ```go fence was truncated from plan content:\n%s", prop.Content)
	}
	if len(prop.Steps) != 2 {
		t.Fatalf("Steps = %v, want 2 steps", prop.Steps)
	}
	if strings.Contains(visible, "gode-plan") || !strings.Contains(visible, "我已经梳理完代码结构") || !strings.Contains(visible, "确认后我立即开始实施") {
		t.Fatalf("unexpected remaining visible text: %q", visible)
	}

	// JSON form inside ```gode-plan
	jsonRaw := "```gode-plan\n{\"title\":\"迁移数据库\",\"summary\":\"分两步完成无锁迁移\",\"content\":\"## 步骤\\n1. 双写\\n2. 切流\"}\n```"
	vis2, prop2 := ParsePlanProposal(jsonRaw)
	if prop2 == nil || prop2.Title != "迁移数据库" || prop2.Summary != "分两步完成无锁迁移" || vis2 != "" {
		t.Fatalf("unexpected JSON plan parse: vis=%q prop=%+v", vis2, prop2)
	}

	// Ordinary markdown without gode-plan remains untouched.
	plain := "```go\nfmt.Println(\"hello\")\n```"
	if v, p := ParsePlanProposal(plain); p != nil || v != plain {
		t.Fatalf("unexpected match on non-plan fence: v=%q p=%+v", v, p)
	}
}

func TestClaudeExitPlanModeInlineAndFileExtraction(t *testing.T) {
	// Case 1: inline plan inside ExitPlanMode tool_use input.
	var got []*PlanProposal
	p := newClaudeStreamParser(func(ev Event) {
		if ev.Kind == EventPlanProposal && ev.PlanProposal != nil {
			got = append(got, ev.PlanProposal)
		}
	})
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu-plan-1","name":"ExitPlanMode","input":{"plan":"# Auth Refactor\n\n1. Add token store\n2. Wire middleware"}}]}}`)
	if len(got) != 1 || got[0].Title != "Auth Refactor" || got[0].Source != PlanSourceExitPlanMode || len(got[0].Steps) != 2 {
		t.Fatalf("inline ExitPlanMode proposal = %+v", got)
	}

	// Case 2: ExitPlanMode tool_use_result points to a ~/.claude/plans/*.md file.
	planDir := filepath.Join(t.TempDir(), ".claude", "plans")
	if err := os.MkdirAll(planDir, 0o755); err != nil {
		t.Fatal(err)
	}
	planFile := filepath.Join(planDir, "cache-plan.md")
	if err := os.WriteFile(planFile, []byte("# Cache Plan\n\n1. Build index\n2. Verify race tests\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got = nil
	p2 := newClaudeStreamParser(func(ev Event) {
		if ev.Kind == EventPlanProposal && ev.PlanProposal != nil {
			got = append(got, ev.PlanProposal)
		}
	})
	p2.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu-plan-2","name":"ExitPlanMode","input":{}}]}}`)
	p2.FeedLine(`{"type":"user","tool_use_result":{"filePath":` + jsonQuote(planFile) + `},"message":{"content":[{"type":"tool_result","tool_use_id":"tu-plan-2","content":"plan ready"}]}}`)
	if len(got) != 1 || got[0].Title != "Cache Plan" || got[0].FilePath != planFile || len(got[0].Steps) != 2 {
		t.Fatalf("file-backed ExitPlanMode proposal = %+v", got)
	}

	// Case 3: security check — arbitrary files outside /.claude/plans/ must NOT be read.
	secretFile := filepath.Join(t.TempDir(), "secret.md")
	_ = os.WriteFile(secretFile, []byte("# Secret"), 0o644)
	if prop := ExtractExitPlanProposal(`{"filePath":`+jsonQuote(secretFile)+`}`, nil, ""); prop != nil {
		t.Fatalf("should refuse reading files outside .claude/plans/, got %+v", prop)
	}
}

func jsonQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func TestClaudeArgsPlanAndAgentExposeChecklistAndPlanTools(t *testing.T) {
	now := time.Now()
	planArgs := BuildClaudeArgs(TurnRequest{
		Mode:          ModePlan,
		PrimaryRoot:   t.TempDir(),
		Prompt:        "给出改造方案",
		interactiveAt: now,
	}, "mcp.json", "")
	if slices.Contains(planArgs, "--agents") {
		t.Fatalf("ModePlan must not pass --agents: %v", planArgs)
	}
	allowIdx := slices.Index(planArgs, "--allowedTools")
	if allowIdx < 0 || allowIdx+1 >= len(planArgs) {
		t.Fatalf("missing --allowedTools in ModePlan: %v", planArgs)
	}
	for _, tool := range []string{"TaskCreate", "TaskUpdate", "TodoWrite", "EnterPlanMode", "ExitPlanMode"} {
		if !strings.Contains(planArgs[allowIdx+1], tool) {
			t.Fatalf("ModePlan --allowedTools missing %s: %s", tool, planArgs[allowIdx+1])
		}
	}

	agentArgs := BuildClaudeArgs(TurnRequest{
		Mode:          ModeAgent,
		Approval:      ApprovalReview,
		PrimaryRoot:   t.TempDir(),
		Prompt:        "先给我出一个技术方案，先别改代码",
		interactiveAt: now,
	}, "mcp.json", "")
	joined := strings.Join(agentArgs, " ")
	if !strings.Contains(joined, "ExitPlanMode") || !strings.Contains(joined, "gode-plan") {
		t.Fatalf("Agent plan-oriented prompt should expose ExitPlanMode and gode-plan guidance: %s", joined)
	}

	// Ordinary non-plan Agent prompt must NOT inject gode-plan steering.
	plainArgs := BuildClaudeArgs(TurnRequest{
		Mode:          ModeAgent,
		Approval:      ApprovalReview,
		PrimaryRoot:   t.TempDir(),
		Prompt:        "请解释这段代码",
		interactiveAt: now,
	}, "mcp.json", "")
	if strings.Contains(strings.Join(plainArgs, " "), "gode-plan") {
		t.Fatalf("ordinary Agent prompt should not include gode-plan guidance")
	}

	// ClassifyTool treats TaskCreate/Update/EnterPlanMode/ExitPlanMode as ReadOnly.
	for _, name := range []string{"TaskCreate", "TaskUpdate", "TaskList", "TaskGet", "EnterPlanMode", "ExitPlanMode"} {
		if meta := ClassifyTool(name, `{}`); !meta.ReadOnly {
			t.Fatalf("expected %s to be classified ReadOnly=true, got %+v", name, meta)
		}
	}
}

func TestClaudeProgressSnakeCaseAndTaskGet(t *testing.T) {
	var last []PlanStep
	p := newClaudeStreamParser(func(ev Event) {
		if ev.Kind == EventPlanUpdate {
			last = slices.Clone(ev.PlanSteps)
		}
	})
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"c1","name":"TaskCreate","input":{"title":"Check storage"}}]}}`)
	p.FeedLine(`{"type":"user","tool_use_result":{"task_id":"7"},"message":{"content":[{"type":"tool_result","tool_use_id":"c1","content":"Task 7 created"}]}}`)
	p.FeedLine(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"u1","name":"TaskUpdate","input":{"task_id":"7","status":"in_progress"}}]}}`)
	p.FeedLine(`{"type":"user","tool_use_result":{"success":true,"task_id":"7","status_change":{"to":"completed"}},"message":{"content":[{"type":"tool_result","tool_use_id":"u1","content":"ok"}]}}`)
	if len(last) != 1 || last[0].Title != "Check storage" || last[0].Status != "done" {
		t.Fatalf("snake_case TaskCreate/TaskUpdate steps = %+v", last)
	}
}

func TestManagerPlanProposalCaptureStatusAndFork(t *testing.T) {
	ws := t.TempDir()
	store := NewSessionStore(t.TempDir())
	m := NewManager(nil, store, nil)
	defer m.Close()

	waitDone := func(s *Session) Session {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if !m.IsRunning(s.ID) {
				if saved, err := store.Load(ws, s.ID); err == nil && len(saved.Messages) >= 2 && saved.Messages[len(saved.Messages)-1].Done {
					return *saved
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for session %s turn completion", s.ID)
		return Session{}
	}

	// 1. Agent mode explicit ~~~~gode-plan fence capture + persistence + Fork isolation.
	fenceReply := "分析完毕：\n\n~~~~gode-plan\n# 接入持久检查点\n\n1. 新增磁盘存储\n2. 补齐单元测试\n~~~~"
	m.RegisterBackend(&staticTextBackend{id: "agent-bk", resp: fenceReply})
	sAgent := NewDraftSession(ws, "agent-bk", BackendOpenAICompat, "m", ModeAgent, ApprovalReview)
	m.PutSession(sAgent)
	if err := m.SendPrompt(sAgent, "agent-bk", "先给我出一个实现方案", nil, false); err != nil {
		t.Fatalf("SendPrompt agent: %v", err)
	}
	snap := waitDone(sAgent)
	if len(snap.Messages) != 2 || snap.Messages[1].PlanProposal == nil {
		t.Fatalf("expected PlanProposal captured in Agent mode, got %+v", snap.Messages)
	}
	prop := snap.Messages[1].PlanProposal
	if prop.Title != "接入持久检查点" || prop.Source != PlanSourceFence || prop.Status != PlanStatusPending {
		t.Fatalf("unexpected Agent PlanProposal: %+v", prop)
	}
	if !m.SetPlanProposalStatus(sAgent.ID, snap.Messages[1].ID, PlanStatusApproved) {
		t.Fatalf("SetPlanProposalStatus returned false")
	}
	reloaded, err := store.Load(ws, sAgent.ID)
	if err != nil || reloaded.Messages[1].PlanProposal == nil || reloaded.Messages[1].PlanProposal.Status != PlanStatusApproved {
		t.Fatalf("persisted status mismatch: err=%v msg=%+v", err, reloaded.Messages[1])
	}
	fork := reloaded.Fork(1)
	fork.Messages[1].PlanProposal.Status = PlanStatusDismissed
	if reloaded.Messages[1].PlanProposal.Status != PlanStatusApproved {
		t.Fatalf("Fork must deep-copy PlanProposal")
	}

	// 2. ModePlan auto-promotion + suppressing redundant follow-up chip while pending.
	planReply := "## 重构方案\n\n本方案分为两个阶段完成安全迁移：\n\n1. 新增适配层接口\n2. 切换调用点并验证全量测试\n"
	m.RegisterBackend(&staticTextBackend{id: "plan-bk", resp: planReply})
	sPlan := NewDraftSession(ws, "plan-bk", BackendOpenAICompat, "m", ModePlan, ApprovalReview)
	m.PutSession(sPlan)
	if err := m.SendPrompt(sPlan, "plan-bk", "规划重构步骤", nil, false); err != nil {
		t.Fatalf("SendPrompt plan: %v", err)
	}
	snapPlan := waitDone(sPlan)
	if snapPlan.Messages[1].PlanProposal == nil || snapPlan.Messages[1].PlanProposal.Source != PlanSourceModePlan {
		t.Fatalf("expected ModePlan auto-promoted PlanProposal, got %+v", snapPlan.Messages[1])
	}
	suggs := BuildFollowUpSuggestions(snapPlan, "", IDEContextState{})
	for _, s := range suggs {
		if s.SwitchToAgent {
			t.Fatalf("redundant SwitchToAgent suggestion should be hidden while Plan Card is pending: %+v", suggs)
		}
	}

	// 3. Interactive SendPromptWait (e.g. plugin workflows) DOES promote ModePlan cards.
	sWait := NewDraftSession(ws, "plan-bk", BackendOpenAICompat, "m", ModePlan, ApprovalReview)
	m.PutSession(sWait)
	if err := m.SendPromptWait(context.Background(), sWait, "plan-bk", "规划重构步骤", nil); err != nil {
		t.Fatalf("SendPromptWait: %v", err)
	}
	snapWait, _, _, _ := m.SnapshotSession(sWait.ID)
	if snapWait.Messages[1].PlanProposal == nil || snapWait.Messages[1].PlanProposal.Source != PlanSourceModePlan {
		t.Fatalf("interactive SendPromptWait should capture PlanProposal, got %+v", snapWait.Messages[1].PlanProposal)
	}

	// 4. Unattended scheduled turn MUST NOT auto-promote interactive plan cards.
	eng := testWorktreeEngine(t)
	schedBackend := &scheduledBackend{run: func(_ context.Context, _ TurnRequest, emit func(Event)) error {
		emit(Event{Kind: EventTextDelta, Text: planReply})
		emit(Event{Kind: EventDone})
		return nil
	}}
	m.RegisterBackend(schedBackend)
	schedEnv := &scheduledEnvironment{
		service:    newWorkspaceTaskService(eng, m.broker, TurnRequest{schedulePermission: ScheduleReadOnly}),
		permission: ScheduleReadOnly,
	}
	defer schedEnv.close()
	sScheduled := NewDraftSession(ws, schedBackend.ID(), schedBackend.Kind(), "m", ModePlan, ApprovalReview)
	m.PutSession(sScheduled)
	schedDone := make(chan error, 1)
	if err := m.sendPrompt(context.Background(), sScheduled, schedBackend.ID(), "规划重构步骤", nil, false, schedDone, schedEnv); err != nil {
		t.Fatalf("scheduled sendPrompt: %v", err)
	}
	if err := <-schedDone; err != nil {
		t.Fatalf("scheduled turn error: %v", err)
	}
	snapUnattended, _, _, _ := m.SnapshotSession(sScheduled.ID)
	if snapUnattended.Messages[1].PlanProposal != nil {
		t.Fatalf("unattended scheduled turn should not attach interactive PlanProposal, got %+v", snapUnattended.Messages[1].PlanProposal)
	}
}

func TestSendPromptWaitPreservesInteractiveChecklistAndDelegation(t *testing.T) {
	ws := t.TempDir()
	m := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	defer m.Close()

	var captured TurnRequest
	b := &scheduledBackend{run: func(_ context.Context, req TurnRequest, emit func(Event)) error {
		captured = req
		emit(Event{Kind: EventTextDelta, Text: "ok"})
		emit(Event{Kind: EventDone})
		return nil
	}}
	m.RegisterBackend(b)

	s := NewDraftSession(ws, b.ID(), BackendClaudeCLI, "sonnet", ModeAgent, ApprovalReview)
	m.PutSession(s)
	prompt := "请根据 Jira 工单 YAAS-23410 和附带的资料完成实现与单元测试。不要直接改动代码，先出一个spec文档"
	if err := m.SendPromptWait(context.Background(), s, b.ID(), prompt, nil); err != nil {
		t.Fatalf("SendPromptWait: %v", err)
	}
	if captured.interactiveAt.IsZero() {
		t.Fatalf("SendPromptWait must mark turn as interactive (non-zero interactiveAt)")
	}
	if !captured.canDelegate() {
		t.Fatalf("SendPromptWait in Agent mode must allow delegation and checklist tools")
	}
	if captured.DrainSteer != nil {
		t.Fatalf("blocking SendPromptWait must not install DrainSteer")
	}
	args := BuildClaudeArgs(captured, "mcp.json", "")
	joined := strings.Join(args, " ")
	for _, want := range []string{"--agents", "TaskCreate", "TaskUpdate", "ExitPlanMode", "gode-plan"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("SendPromptWait Claude args missing %q: %s", want, joined)
		}
	}

	// Scheduled turn remains non-interactive and cannot delegate or expose host task tools.
	eng := testWorktreeEngine(t)
	schedEnv := &scheduledEnvironment{
		service:    newWorkspaceTaskService(eng, m.broker, TurnRequest{schedulePermission: ScheduleReadOnly}),
		permission: ScheduleReadOnly,
	}
	defer schedEnv.close()
	captured = TurnRequest{}
	sSched := NewDraftSession(ws, b.ID(), BackendClaudeCLI, "sonnet", ModeAgent, ApprovalReview)
	m.PutSession(sSched)
	done := make(chan error, 1)
	if err := m.sendPrompt(context.Background(), sSched, b.ID(), prompt, nil, false, done, schedEnv); err != nil {
		t.Fatalf("scheduled sendPrompt: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("scheduled turn error: %v", err)
	}
	if !captured.interactiveAt.IsZero() || captured.canDelegate() {
		t.Fatalf("scheduled turn must stay non-interactive: interactiveAt=%v canDelegate=%v", captured.interactiveAt, captured.canDelegate())
	}
}

func TestWantsPlanProposalSpecKeywordsAndContinuation(t *testing.T) {
	now := time.Now()
	base := TurnRequest{
		Mode:          ModeAgent,
		Approval:      ApprovalReview,
		interactiveAt: now,
	}

	for _, p := range []string{
		"不要直接改动代码，先出一个spec文档",
		"先出一个 spec 文档",
		"请先写一份技术规格文档",
		"Please draft a technical spec before we touch the API",
	} {
		req := base
		req.Prompt = p
		if !req.wantsPlanProposal() {
			t.Errorf("expected wantsPlanProposal()=true for %q", p)
		}
	}

	// Mentioning a *_spec test file must not trigger plan mode.
	nonPlan := base
	nonPlan.Prompt = "修复 user_spec.rb 里的单元测试报错"
	if nonPlan.wantsPlanProposal() {
		t.Errorf("test file mention should not trigger wantsPlanProposal")
	}

	// Short continuation ("继续") inherits an unresolved prior spec/plan request.
	cont := base
	cont.Prompt = "继续"
	cont.History = []Message{
		{Role: "user", Text: "请根据 Jira 工单 YAAS-23410 核实方案，不要直接改动代码，先出一个spec文档"},
		{Role: "assistant", Text: ""},
	}
	if !cont.wantsPlanProposal() {
		t.Errorf("short continuation after unresolved spec request should trigger wantsPlanProposal")
	}

	// Short continuation after an already approved or dismissed plan must NOT re-trigger plan card.
	for _, st := range []string{PlanStatusApproved, PlanStatusDismissed} {
		afterDecision := cont
		afterDecision.History = []Message{
			{Role: "user", Text: "先出一个spec文档"},
			{Role: "assistant", PlanProposal: &PlanProposal{Content: "# Spec", Status: st}},
		}
		if afterDecision.wantsPlanProposal() {
			t.Errorf("continuation after %q plan should not re-trigger wantsPlanProposal", st)
		}
	}

	// Unrelated follow-up question must not inherit the older spec request.
	unrelated := cont
	unrelated.Prompt = "请解释一下这段代码"
	if unrelated.wantsPlanProposal() {
		t.Errorf("unrelated follow-up should not inherit prior spec request")
	}
}
