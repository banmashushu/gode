package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
)

func newAIChatCopyTestApp(t *testing.T, msgs []ai.Message) (*App, string, string) {
	t.Helper()
	ws := t.TempDir()
	mainPath := filepath.Join(ws, "main.go")
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte("package main\n\nfunc main() {\n\tprintln(\"hi\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.initAI()
	app.ai.mgr = ai.NewManager(eng, ai.NewSessionStore(t.TempDir()), nil)
	app.ai.show = true
	app.ai.width = aiSidebarDefaultW

	sess := ai.NewDraftSession(ws, "claude_cli", ai.BackendClaudeCLI, "test-model", ai.ModeAgent, ai.ApprovalReview)
	sess.Title = "复制与字号验证"
	sess.Messages = msgs
	app.ai.mgr.PutSession(sess)
	app.ai.activeID = sess.ID

	return app, cfgPath, mainPath
}

func TestAIChatCopyButtonsUserAndAssistant(t *testing.T) {
	t.Parallel()
	userPrompt := "起草一段说明，然后把修正也写进 spec"
	asstPart1 := "修正已经写进了 spec。下面是草稿："
	asstPart2 := "> @Janice @Shuai 关于技术方案有几处需要对齐：\n> 1. 保持兜底逻辑\n> 2. 补充测试验证"
	streamingText := "正在生成下一条回复……"

	app, _, _ := newAIChatCopyTestApp(t, []ai.Message{
		{
			ID:   "u1",
			Role: "user",
			Text: userPrompt,
			Attachments: []ai.ContextAttachment{
				{Kind: "file", Label: "main.go", Path: "main.go"},
			},
			Done: true,
		},
		{
			ID:   "a1",
			Role: "assistant",
			Done: true,
			Blocks: []ai.ContentBlock{
				{Type: "text", Text: asstPart1},
				{Type: "tool", Tool: &ai.ToolCallBlock{
					ID: "t1", Name: "editor_read", DisplayVerb: "读取文件", Target: "main.go", ReadOnly: true,
				}},
				{Type: "text", Text: asstPart2},
			},
		},
		{
			ID:   "a2",
			Role: "assistant",
			Done: false,
			Blocks: []ai.ContentBlock{
				{Type: "text", Text: streamingText},
			},
		},
	})

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()

	// Exactly one "复制回复" button should exist (only for completed message a1, NOT streaming a2).
	var replyCopyBtns int
	for _, info := range tt.AccessAll() {
		if info.Role == ui.RoleButton && info.Name == "复制回复" {
			replyCopyBtns++
		}
	}
	if replyCopyBtns != 1 {
		t.Fatalf("expected 1 completed assistant copy button, got %d", replyCopyBtns)
	}

	// Click user message copy button.
	if err := tt.Click("复制消息"); err != nil {
		t.Fatalf("click user copy button: %v", err)
	}
	if got := tt.Clipboard(); got != userPrompt {
		t.Fatalf("user copy clipboard = %q, want %q", got, userPrompt)
	}
	if !tt.HasText("已复制") {
		t.Fatalf("expected transient copied feedback text after clicking user copy button")
	}

	// Click completed assistant message copy button -> copies both text blocks joined with blank line.
	if err := tt.Click("复制回复"); err != nil {
		t.Fatalf("click assistant copy button: %v", err)
	}
	wantReply := asstPart1 + "\n\n" + asstPart2
	if got := tt.Clipboard(); got != wantReply {
		t.Fatalf("assistant copy clipboard = %q, want %q", got, wantReply)
	}
	if !tt.HasText("已复制") {
		t.Fatalf("expected transient copied feedback text after clicking assistant copy button")
	}
	tt.Advance(1600 * time.Millisecond)
	if tt.HasText("已复制") {
		t.Fatalf("expected copied feedback to expire after 1.5s")
	}
}

func TestAIChatTextSelectableAndCopyAcrossMessages(t *testing.T) {
	t.Parallel()
	userText := "Alpha selectable user request"
	quoteLine := "Beta Slack draft quote line"
	summaryLine := "Gamma final summary note"

	app, _, _ := newAIChatCopyTestApp(t, []ai.Message{
		{
			ID:   "u1",
			Role: "user",
			Text: userText,
			Attachments: []ai.ContextAttachment{
				{Kind: "file", Label: "main.go", Path: "main.go"},
			},
			Done: true,
		},
		{
			ID:        "a1",
			Role:      "assistant",
			Done:      true,
			PlanSteps: []ai.PlanStep{{Title: "Progress card step", Status: "pending"}},
			Blocks: []ai.ContentBlock{
				{Type: "tool", Tool: &ai.ToolCallBlock{
					ID: "ro1", Name: "editor_read", DisplayVerb: "读取文件", Target: "main.go", ReadOnly: true,
				}},
				{Type: "text", Text: "> " + quoteLine + "\n\n" + summaryLine},
			},
		},
	})

	app.ai.progressExpanded = map[string]bool{"a1": true}
	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	if !tt.HasText("Progress card step") {
		t.Fatal("missing expanded progress card")
	}

	// 1. Drag-select across the user bubble text and press Cmd+C.
	uRect, ok := tt.Find(userText)
	if !ok {
		t.Fatalf("could not find user text %q", userText)
	}
	midY := uRect.Y + uRect.H/2
	tt.Press(uRect.X+2, midY)
	tt.Move(uRect.X+uRect.W-2, midY)
	tt.Release(uRect.X+uRect.W-2, midY)
	tt.Key(ui.Cmd, ui.KeyC)
	if got := tt.Clipboard(); !strings.Contains(got, "Alpha") || !strings.Contains(got, "selectable") {
		t.Fatalf("drag-copy user message got %q, want substring of %q", got, userText)
	}

	// 2. Drag-select across the assistant Markdown blockquote and press Cmd+C.
	qRect, ok := tt.Find(quoteLine)
	if !ok {
		t.Fatalf("could not find assistant blockquote text %q", quoteLine)
	}
	qMidY := qRect.Y + qRect.H/2
	tt.SetClipboard("")
	tt.Press(qRect.X+2, qMidY)
	tt.Move(qRect.X+qRect.W-2, qMidY)
	tt.Release(qRect.X+qRect.W-2, qMidY)
	tt.Key(ui.Cmd, ui.KeyC)
	if got := tt.Clipboard(); !strings.Contains(got, "Beta") || !strings.Contains(got, "quote") {
		t.Fatalf("drag-copy assistant blockquote got %q, want substring of %q", got, quoteLine)
	}

	// 3. Right-click assistant text -> Select All + Copy copies conversation prose
	//    while excluding unselectable UI chrome (@main.go, 复制, tool group header).
	tt.SetClipboard("")
	if err := tt.RightClick(summaryLine); err != nil {
		t.Fatalf("right click assistant summary: %v", err)
	}
	menuItems := tt.Menu()
	if len(menuItems) == 0 {
		t.Fatalf("expected text selection context menu on assistant text")
	}
	if err := tt.ChooseMenuItem("Select All"); err != nil {
		t.Fatalf("ChooseMenuItem Select All (menu=%v): %v", menuItems, err)
	}
	tt.Key(ui.Cmd, ui.KeyC)
	allCopied := tt.Clipboard()
	for _, want := range []string{userText, quoteLine, summaryLine} {
		if !strings.Contains(allCopied, want) {
			t.Fatalf("Select All + Copy missing %q; got:\n%s", want, allCopied)
		}
	}
	for _, chrome := range []string{"@main.go", "复制", "探索了", "Progress card step"} {
		if strings.Contains(allCopied, chrome) {
			t.Fatalf("Select All + Copy should exclude UI chrome %q; got:\n%s", chrome, allCopied)
		}
	}
}

func TestAIChatSelectableDoesNotBreakLinksOrAccordions(t *testing.T) {
	t.Parallel()
	app, _, mainPath := newAIChatCopyTestApp(t, []ai.Message{
		{
			ID:   "a1",
			Role: "assistant",
			Done: true,
			Blocks: []ai.ContentBlock{
				{Type: "thinking", Text: "Internal reasoning trace"},
				{Type: "tool", Tool: &ai.ToolCallBlock{
					ID: "ro1", Name: "editor_read", DisplayVerb: "读取文件", Target: "main.go", FilePath: "main.go", ReadOnly: true,
				}},
				{Type: "text", Text: "请查看 `main.go:3` 的入口函数。"},
			},
		},
	})

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()

	// Expanding thinking accordion still works inside selectable stream.
	if err := tt.Click("思考过程"); err != nil {
		t.Fatalf("click thinking accordion: %v", err)
	}
	if !tt.HasText("Internal reasoning trace") {
		t.Fatalf("expected expanded thinking body text")
	}

	// Clicking resolved file code link still opens main.go in editor.
	if err := tt.Click("main.go:3"); err != nil {
		t.Fatalf("click main.go:3 link: %v", err)
	}
	tab := app.currentTab()
	if tab == nil || tab.doc == nil || tab.doc.AbsPath != mainPath {
		t.Fatalf("clicking main.go:3 link did not open %s (tab=%v)", mainPath, tab)
	}
}

func TestAIChatFontSizeHeaderMenuSettingsAndNarrowLayout(t *testing.T) {
	t.Parallel()
	longPrompt := "这一段用户消息用来验证 AI 侧栏字号放大后文本高度确实变大，并且在窄侧栏下顶栏按钮不会溢出。"
	app, cfgPath, _ := newAIChatCopyTestApp(t, []ai.Message{
		{ID: "u1", Role: "user", Text: longPrompt, Done: true},
		{ID: "a1", Role: "assistant", Done: true, Blocks: []ai.ContentBlock{{Type: "text", Text: "回复正文也会随字号同步缩放。"}}},
	})

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()

	if got := app.aiChatFontSize(); got != config.DefaultAIChatFontSize {
		t.Fatalf("initial aiChatFontSize = %v, want %v", got, config.DefaultAIChatFontSize)
	}
	baseRect, ok := tt.Find(longPrompt)
	if !ok {
		t.Fatalf("could not find prompt text at default size")
	}

	// Open header Aa menu and select 18 px.
	if err := tt.Click("调整对话字号"); err != nil {
		t.Fatalf("click header font size trigger: %v", err)
	}
	if err := tt.ChooseMenuItem("18 px"); err != nil {
		t.Fatalf("choose 18 px (menu=%v): %v", tt.Menu(), err)
	}
	if app.cfg.AI.ChatFontSize != 18 {
		t.Fatalf("ChatFontSize after choosing 18 px = %v, want 18", app.cfg.AI.ChatFontSize)
	}
	if app.ai.mdOpts == nil || app.ai.mdOpts.Theme == nil || app.ai.mdOpts.Theme.FontSize != 18 {
		t.Fatalf("markdown theme FontSize = %+v, want 18", app.ai.mdOpts)
	}
	if reloaded := config.Load(cfgPath).AI.ChatFontSize; reloaded != 18 {
		t.Fatalf("persisted ChatFontSize = %v, want 18", reloaded)
	}

	bigRect, ok := tt.Find(longPrompt)
	if !ok {
		t.Fatalf("could not find prompt text at 18px")
	}
	if bigRect.H <= baseRect.H {
		t.Fatalf("expected user message height to grow at 18px (base=%.1f, big=%.1f)", baseRect.H, bigRect.H)
	}

	// Test A+ and Reset Default via header menu.
	if err := tt.Click("调整对话字号"); err != nil {
		t.Fatalf("re-open font size menu: %v", err)
	}
	if err := tt.ChooseMenuItem("增大字号 (A+)"); err != nil {
		t.Fatalf("choose A+ (menu=%v): %v", tt.Menu(), err)
	}
	if app.cfg.AI.ChatFontSize != 19 {
		t.Fatalf("ChatFontSize after A+ = %v, want 19", app.cfg.AI.ChatFontSize)
	}
	if err := tt.Click("调整对话字号"); err != nil {
		t.Fatalf("re-open font size menu for reset: %v", err)
	}
	if err := tt.ChooseMenuItem("重置默认 (12.5 px)"); err != nil {
		t.Fatalf("choose reset (menu=%v): %v", tt.Menu(), err)
	}
	if app.cfg.AI.ChatFontSize != config.DefaultAIChatFontSize {
		t.Fatalf("ChatFontSize after reset = %v, want %v", app.cfg.AI.ChatFontSize, config.DefaultAIChatFontSize)
	}

	// Narrowest AI sidebar width (300px): header hides Aa to preserve title room,
	// while other header controls stay unclipped AND Session Settings popover still
	// exposes A− / A+ / Reset font size controls.
	app.ai.width = aiSidebarMinW
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	if _, found := tt.Access("调整对话字号"); found {
		t.Fatalf("expected header Aa button to collapse at narrow width %.0f", aiSidebarMinW)
	}
	for _, name := range []string{"新建对话", "AI 与 MCP 设置", "关闭 AI 侧栏"} {
		info, found := tt.Access(name)
		if !found {
			t.Fatalf("header control %q not found at narrow width %.0f", name, aiSidebarMinW)
		}
		if info.Bounds.W < 20 || info.Bounds.H < 20 || info.Bounds.X+info.Bounds.W > 1280 {
			t.Fatalf("header control %q clipped at narrow width: bounds=%+v", name, info.Bounds)
		}
	}
	app.ai.popover = "settings"
	tt.Frame()
	if err := tt.Click("A+"); err != nil {
		t.Fatalf("click A+ in session settings popover at narrow width: %v", err)
	}
	if app.cfg.AI.ChatFontSize != 13.5 {
		t.Fatalf("ChatFontSize after narrow popover A+ = %v, want 13.5", app.cfg.AI.ChatFontSize)
	}
	if err := tt.Click("重置"); err != nil {
		t.Fatalf("click Reset in session settings popover: %v", err)
	}
	if app.cfg.AI.ChatFontSize != config.DefaultAIChatFontSize {
		t.Fatalf("ChatFontSize after narrow popover Reset = %v, want %v", app.cfg.AI.ChatFontSize, config.DefaultAIChatFontSize)
	}
	app.ai.popover = ""
	tt.Frame()

	// Settings → AI & MCP stepper adjusts and resets ChatFontSize.
	app.openSettings("mcp")
	tt.Frame()
	if !tt.HasText("AI 对话字号 (px)") {
		t.Fatalf("Settings -> AI & MCP missing AI chat font size row")
	}
	fsRow, ok := tt.Find("AI 对话字号 (px)")
	if !ok {
		t.Fatalf("could not locate AI 对话字号 (px) row")
	}
	// Find the "+" pill button on the same row.
	var plusRect ui.Rect
	for _, info := range tt.AccessAll() {
		if info.Name == "+" && info.Bounds.Y >= fsRow.Y-16 && info.Bounds.Y <= fsRow.Y+36 {
			plusRect = info.Bounds
			break
		}
	}
	if plusRect.W == 0 {
		t.Fatalf("could not locate '+' button on AI 对话字号 (px) row")
	}
	tt.ClickAt(plusRect.X+plusRect.W/2, plusRect.Y+plusRect.H/2)
	if app.cfg.AI.ChatFontSize != 13.0 {
		t.Fatalf("ChatFontSize after clicking '+' in settings = %v, want 13.0", app.cfg.AI.ChatFontSize)
	}
	if err := tt.Click("重置"); err != nil {
		t.Fatalf("click Reset in settings: %v", err)
	}
	if app.cfg.AI.ChatFontSize != config.DefaultAIChatFontSize {
		t.Fatalf("ChatFontSize after clicking Reset in settings = %v, want %v", app.cfg.AI.ChatFontSize, config.DefaultAIChatFontSize)
	}
}
