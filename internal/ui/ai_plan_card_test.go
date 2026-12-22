package ui

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
)

type planCardTestBackend struct {
	id      string
	mu      sync.Mutex
	prompts []string
	modes   []ai.AgentMode
	onTurn  func(req ai.TurnRequest, emit func(ai.Event))
}

func (b *planCardTestBackend) ID() string           { return b.id }
func (b *planCardTestBackend) Name() string         { return "PlanCardMock" }
func (b *planCardTestBackend) Kind() ai.BackendKind { return ai.BackendClaudeCLI }
func (b *planCardTestBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{SupportsNativeResume: true}
}
func (b *planCardTestBackend) RunTurn(_ context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	b.mu.Lock()
	b.prompts = append(b.prompts, req.Prompt)
	b.modes = append(b.modes, req.Mode)
	b.mu.Unlock()
	if b.onTurn != nil {
		b.onTurn(req, emit)
	} else {
		emit(ai.Event{Kind: ai.EventTextDelta, Text: "已开始按规划实施。"})
		emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
	}
	return nil
}

func TestAIPlanCardInAgentModeApproveReviseDismiss(t *testing.T) {
	app := chatTestApp(t)
	bk := &planCardTestBackend{id: "plan-agent-mock"}
	app.ai.mgr.RegisterBackend(bk)

	s := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(s.ID, func(st *ai.Session) {
		st.BackendID = bk.ID()
		st.BackendKind = ai.BackendClaudeCLI
		st.Mode = ai.ModeAgent
		st.Messages = []ai.Message{
			{ID: "u1", Role: "user", Text: "先给我出一个缓存改造方案", Done: true},
			{
				ID:   "a1",
				Role: "assistant",
				Done: true,
				Blocks: []ai.ContentBlock{
					{Type: "text", Text: "我先调研了缓存实现，规划如下："},
				},
				PlanProposal: &ai.PlanProposal{
					Title:   "分片缓存改造规划",
					Summary: "拆分单锁为 16 分片并补并发测试",
					Content: "# 分片缓存改造规划\n\n1. 新增分片结构\n2. 补充 `-race` 并发测试",
					Steps:   []string{"新增分片结构", "补充 -race 并发测试"},
					Source:  ai.PlanSourceExitPlanMode,
				},
			},
		}
	})

	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()

	for _, want := range []string{"实施规划", "2 步", "分片缓存改造规划", "批准并开始实施", "提出修改意见", "暂不执行"} {
		if !tt.HasText(want) {
			t.Fatalf("missing %q in Agent-mode Plan Card; texts=%v", want, tt.Texts())
		}
	}

	// 1. Clicking "提出修改意见" populates composer without dismissing the plan card.
	if err := tt.Click("提出修改意见"); err != nil {
		t.Fatalf("click '提出修改意见': %v", err)
	}
	tt.Frame()
	if !strings.Contains(app.ai.input, "关于上面的规划") {
		t.Fatalf("expected revise prefix in composer, got %q", app.ai.input)
	}

	// 2. Clicking "批准并开始实施" marks the plan approved and dispatches implementation turn.
	if err := tt.Click("批准并开始实施"); err != nil {
		t.Fatalf("click '批准并开始实施': %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		bk.mu.Lock()
		n := len(bk.prompts)
		bk.mu.Unlock()
		if n > 0 && !app.ai.mgr.IsRunning(s.ID) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	tt.Frame()

	if !tt.HasText("已批准执行") {
		t.Fatalf("expected approved badge '已批准执行'; texts=%v", tt.Texts())
	}
	bk.mu.Lock()
	defer bk.mu.Unlock()
	if len(bk.prompts) != 1 || !strings.Contains(bk.prompts[0], "分片缓存改造规划") {
		t.Fatalf("expected approve action to send implementation prompt referencing plan title, got %v", bk.prompts)
	}
}

func TestAIPlanCardInPlanModeAutoPromotesAndSwitchesToAgent(t *testing.T) {
	app := chatTestApp(t)
	turnCount := 0
	bk := &planCardTestBackend{id: "plan-mode-mock"}
	bk.onTurn = func(req ai.TurnRequest, emit func(ai.Event)) {
		turnCount++
		if turnCount == 1 {
			emit(ai.Event{Kind: ai.EventPlanUpdate, PlanSteps: []ai.PlanStep{
				{Title: "梳理配置路径", Status: "done"},
				{Title: "编写落盘方案", Status: "done"},
			}})
			emit(ai.Event{Kind: ai.EventTextDelta, Text: "# 检查点持久化规划\n\n按以下两步实现持久化并限制体积：\n\n1. 增加 gzip 内容寻址存储\n2. 启动时与 Hot Exit 对账\n"})
			emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
			return
		}
		emit(ai.Event{Kind: ai.EventTextDelta, Text: "已切换至 Agent 模式开始实施。"})
		emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
	}
	app.ai.mgr.RegisterBackend(bk)

	s := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(s.ID, func(st *ai.Session) {
		st.BackendID = bk.ID()
		st.BackendKind = ai.BackendClaudeCLI
		st.Mode = ai.ModePlan
	})

	app.ai.input = "给出持久化规划"
	app.submitAIComposer()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !app.ai.mgr.IsRunning(s.ID) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()

	// Both the Task Checklist Card ("计划 2/2") AND the Plan Card ("实施规划") must be shown.
	if !tt.HasText("计划 2/2") || !tt.HasText("实施规划") || !tt.HasText("检查点持久化规划") {
		t.Fatalf("expected both progress card and promoted plan card in ModePlan; texts=%v", tt.Texts())
	}

	// Clicking "批准并开始实施" switches session mode from ModePlan -> ModeAgent!
	if err := tt.Click("批准并开始实施"); err != nil {
		t.Fatalf("click '批准并开始实施': %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		bk.mu.Lock()
		n := len(bk.modes)
		bk.mu.Unlock()
		if n >= 2 && !app.ai.mgr.IsRunning(s.ID) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	tt.Frame()

	snap := app.currentAISessionSnapshot()
	if snap == nil || snap.Mode != ai.ModeAgent {
		t.Fatalf("expected session mode switched to ModeAgent after approving plan, got %+v", snap)
	}
	bk.mu.Lock()
	defer bk.mu.Unlock()
	if len(bk.modes) < 2 || bk.modes[1] != ai.ModeAgent {
		t.Fatalf("expected second turn to run in ModeAgent, got modes=%v", bk.modes)
	}
}

func TestAIStickyLivePlanBarAboveComposerWhileRunning(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	s.Messages = []ai.Message{
		{ID: "u1", Role: "user", Text: "重构模块", Done: true},
		{
			ID:   "a1",
			Role: "assistant",
			PlanSteps: []ai.PlanStep{
				{Title: "扫描依赖", Status: "done"},
				{Title: "重构核心逻辑", Status: "in_progress"},
				{Title: "运行回归测试", Status: "pending"},
			},
		},
	}
	s.PlanSteps = append([]ai.PlanStep(nil), s.Messages[1].PlanSteps...)
	rt := app.ai.mgr.GetRuntime(s.WorkspaceRoot, s.ID)
	rt.Running = true
	defer func() { rt.Running = false }()

	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()

	// Pinned live task card must be visible and expanded at the bottom above the composer.
	for _, want := range []string{"计划 1/3", "扫描依赖", "重构核心逻辑", "运行回归测试"} {
		if !tt.HasText(want) {
			t.Fatalf("expected pinned checklist card item %q; texts=%v", want, tt.Texts())
		}
	}
	userRect, okU := tt.Find("重构模块")
	planRect, okP := tt.Find("计划 1/3")
	if !okU || !okP || planRect.Y <= userRect.Y {
		t.Fatalf("expected pinned checklist card below transcript: user=%+v(%v) plan=%+v(%v)", userRect, okU, planRect, okP)
	}

	// Clicking the pinned card header collapses it to a 1-line summary; clicking again re-expands.
	if err := tt.Click("计划 1/3"); err != nil {
		t.Fatalf("collapse pinned live plan card: %v", err)
	}
	tt.Frame()
	if tt.HasText("运行回归测试") || !tt.HasText("重构核心逻辑") {
		t.Fatalf("expected collapsed pinned plan summary keeping active step; texts=%v", tt.Texts())
	}
	if err := tt.Click("计划 1/3"); err != nil {
		t.Fatalf("re-expand pinned live plan card: %v", err)
	}
	tt.Frame()
	if !tt.HasText("运行回归测试") {
		t.Fatalf("expected re-expanded pinned plan steps; texts=%v", tt.Texts())
	}
}

func TestAIPlanCardDeduplicatesTitleOpensInEditorAndHidesWhileRunning(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	s.Messages = []ai.Message{
		{ID: "u1", Role: "user", Text: "规划缓存", Done: true},
		{
			ID:   "a1",
			Role: "assistant",
			Done: true,
			PlanProposal: &ai.PlanProposal{
				Title:   "缓存改造规划",
				Content: "# 缓存改造规划\n\n1. 升级 RWMutex\n2. 补充测试",
				Steps:   []string{"升级 RWMutex", "补充测试"},
				Source:  ai.PlanSourceExitPlanMode,
			},
		},
	}

	tt := ui.NewTester(app.view, 1280, 860)
	tt.Frame()

	// Title must appear once (not duplicated as a second H1 heading inside body).
	titleCount := 0
	for _, txt := range tt.Texts() {
		if txt == "缓存改造规划" {
			titleCount++
		}
	}
	if titleCount != 1 {
		t.Fatalf("expected plan title rendered once (deduplicated), got %d occurrences in %v", titleCount, tt.Texts())
	}

	// Clicking "在编辑器打开规划" opens a read-only external Markdown Preview tab.
	if err := tt.Click("在编辑器打开规划"); err != nil {
		t.Fatalf("click '在编辑器打开规划': %v", err)
	}
	tt.Frame()
	tab := app.currentTab()
	if tab == nil || tab.doc == nil || !tab.doc.ExternalReadOnly || app.mdPreviewMode != 1 {
		t.Fatalf("expected external read-only Markdown preview tab opened, got tab=%+v mdPreviewMode=%d", tab, app.mdPreviewMode)
	}
	if !strings.Contains(tab.doc.Buffer.String(), "升级 RWMutex") {
		t.Fatalf("opened plan preview tab missing plan body: %q", tab.doc.Buffer.String())
	}

	// While a later turn in the same session is running, older Plan Card must hide approval actions.
	rt := app.ai.mgr.GetRuntime(s.WorkspaceRoot, s.ID)
	rt.Running = true
	defer func() { rt.Running = false }()
	tt.Frame()
	if tt.HasText("批准并开始实施") {
		t.Fatalf("older Plan Card should hide approval buttons while session is running")
	}
}

func TestAIChatAutoScrollFollowsGrowthAndJumpToBottomButton(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	for i := 0; i < 12; i++ {
		s.Messages = append(s.Messages,
			ai.Message{ID: "u-" + string(rune('a'+i)), Role: "user", Text: "第 " + string(rune('A'+i)) + " 轮问题", Done: true},
			ai.Message{ID: "a-" + string(rune('a'+i)), Role: "assistant", Done: true, Blocks: []ai.ContentBlock{
				{Type: "text", Text: strings.Repeat("这是用于撑开滚动高度的一段详细回复内容。\n", 4)},
			}},
		)
	}

	tt := ui.NewTester(app.view, 1280, 620)
	// First 3 frames allow MyGo layout to settle MaxY and sticky-bottom to follow.
	for i := 0; i < 4; i++ {
		tt.Frame()
		tt.Advance(20 * time.Millisecond)
	}
	tt.Frame()

	max1 := app.ai.aiStreamScroll.scroll.MaxY
	if max1 <= 100 {
		t.Fatalf("expected overflowing chat stream (MaxY > 100), got %v", max1)
	}
	if dist := max1 - app.ai.aiStreamScroll.scroll.Y; dist > 2 {
		t.Fatalf("expected initial sticky-bottom at bottom (Y=%v, MaxY=%v)", app.ai.aiStreamScroll.scroll.Y, max1)
	}

	// Append a tall new reply and verify sticky-bottom settles flush to the NEW MaxY.
	s.Messages = append(s.Messages, ai.Message{
		ID: "a-new", Role: "assistant", Done: true,
		Blocks: []ai.ContentBlock{{Type: "text", Text: strings.Repeat("新流式到达的多行内容，验证自动跟踪底部。\n", 10)}},
	})
	for i := 0; i < 4; i++ {
		tt.Frame()
		tt.Advance(20 * time.Millisecond)
	}
	tt.Frame()
	max2 := app.ai.aiStreamScroll.scroll.MaxY
	if max2 <= max1 {
		t.Fatalf("expected MaxY to grow after appending message: max1=%v max2=%v", max1, max2)
	}
	if dist := max2 - app.ai.aiStreamScroll.scroll.Y; dist > 2 {
		t.Fatalf("auto-scroll lagged behind new content: Y=%v MaxY=%v (dist=%v)", app.ai.aiStreamScroll.scroll.Y, max2, dist)
	}

	// Simulate user scrolling up -> stickyBottom pauses and floating "回到底部" button appears.
	app.ai.aiStreamScroll.scroll.Y = 0
	tt.Frame()
	tt.Frame()
	if app.ai.aiStreamScroll.stickyBottom {
		t.Fatalf("expected stickyBottom=false after user scrolled upward")
	}
	if !tt.HasText("回到底部") {
		t.Fatalf("expected floating '回到底部' button when scrolled up; texts=%v", tt.Texts())
	}

	// Clicking "回到底部" re-enables stickyBottom and jumps flush to bottom.
	if err := tt.Click("回到底部"); err != nil {
		t.Fatalf("click '回到底部': %v", err)
	}
	for i := 0; i < 3; i++ {
		tt.Frame()
		tt.Advance(20 * time.Millisecond)
	}
	tt.Frame()
	if !app.ai.aiStreamScroll.stickyBottom {
		t.Fatalf("expected stickyBottom=true after clicking '回到底部'")
	}
	if dist := app.ai.aiStreamScroll.scroll.MaxY - app.ai.aiStreamScroll.scroll.Y; dist > 2 {
		t.Fatalf("expected jump back to bottom: Y=%v MaxY=%v", app.ai.aiStreamScroll.scroll.Y, app.ai.aiStreamScroll.scroll.MaxY)
	}
}
