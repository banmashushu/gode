package ui

import (
	"context"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/theme"
)

func TestMarkdownInputRanges(t *testing.T) {
	p := theme.Resolve(theme.Dark, true)
	styled := func(text string) map[string]ui.TextRange {
		got := map[string]ui.TextRange{}
		for _, r := range markdownInputRanges(text, p) {
			got[string([]rune(text)[r.Start:r.End])] = r
		}
		return got
	}
	got := styled("# 标题\n- **粗体** 和 `foo_bar`，[文档](a.md)\n> 引用\n\n```go\nx := 1\n```\n")
	if r := got["# 标题"]; r.Weight != 700 || r.Color != p.Accent {
		t.Errorf("heading %+v", r)
	}
	if r := got["**粗体**"]; r.Weight != 700 {
		t.Errorf("strong %+v", r)
	}
	if r := got["`foo_bar`"]; r.Color != p.SynString {
		t.Errorf("code %+v", r)
	}
	if r := got["[文档](a.md)"]; r.Color != p.Accent {
		t.Errorf("link %+v", r)
	}
	if r := got["- "]; r.Color != p.TextMuted {
		t.Errorf("list marker %+v", r)
	}
	if r := got["> "]; r.Color != p.TextMuted {
		t.Errorf("quote marker %+v", r)
	}
	if r := got["```go\nx := 1\n```"]; r.Color != p.SynString {
		t.Errorf("fence %+v", r)
	}
	if got := styled("看 internal/ui/foo_bar_baz.go 的 *ptr"); len(got) != 0 {
		t.Errorf("plain text was styled: %+v", got)
	}
	// Starting a list under a paragraph must not flash as an underlined heading.
	if got := styled("总结\n-"); len(got) != 0 {
		t.Errorf("half-typed list %+v", got)
	}
	// A slash command's own line isn't Markdown; the lines after it are.
	if got := styled("/delegate **a**\n**b**"); len(got) != 1 || got["**b**"].Weight != 700 {
		t.Errorf("slash command %+v", got)
	}
	if markdownInputRanges(strings.Repeat("# a\n", 20_000), p) != nil {
		t.Error("styled a huge paste")
	}
}

func TestMarkdownLineBreak(t *testing.T) {
	for _, tt := range []struct{ in, want string }{ // | is the caret
		{"- 一|", "- 一\n- |"},
		{"- 一|二", "- 一\n- |二"},
		{"  - 一|", "  - 一\n  - |"},
		{"* 一|", "* 一\n* |"},
		{"9. 九|", "9. 九\n10. |"},
		{"- [x] 完|", "- [x] 完\n- [ ] |"},
		{"> 引|", "> 引\n> |"},
		{"- 一\n- |", "- 一\n|"},
		{"- [ ] |", "|"},
		{"普通|", "普通\n|"},
		{"|- 一", "\n|- 一"},
		{"-|", "-\n|"},
		{"---|", "---\n|"},
		{"2026. |", "2026. \n|"},
		{"```\n- 一|", "```\n- 一\n|"},
		{"```\na\n```\n- 一|", "```\na\n```\n- 一\n- |"},
	} {
		before, after, _ := strings.Cut(tt.in, "|")
		caret := len([]rune(before))
		text := []rune(before + after)
		start, end, insert := markdownLineBreak(string(text), caret)
		got := string(text[:start]) + insert + "|" + string(text[end:])
		if got != tt.want {
			t.Errorf("%q → %q, want %q", tt.in, got, tt.want)
		}
	}
}

// echoBackend records what the agent receives and replies at once.
type echoBackend struct {
	id, name string
	requests chan ai.TurnRequest
}

func (b *echoBackend) ID() string           { return b.id }
func (b *echoBackend) Name() string         { return b.name }
func (b *echoBackend) Kind() ai.BackendKind { return ai.BackendOpenAICompat }
func (b *echoBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{}
}
func (b *echoBackend) RunTurn(_ context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	b.requests <- req
	emit(ai.Event{Kind: ai.EventTextDelta, Text: "好的"})
	emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
	return nil
}

func composerTester(t *testing.T, app *App) (*ui.Tester, *echoBackend) {
	t.Helper()
	b := &echoBackend{id: "echo", name: "Echo", requests: make(chan ai.TurnRequest, 4)}
	app.ai.mgr.RegisterBackend(b)
	sess := app.ensureActiveAISession()
	sess.BackendID = b.id
	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, p) }, 470, 720)
	tt.Frame()
	chatClick(t, tt, "对话输入框")
	return tt, b
}

func TestComposerKeepsMarkdownVerbatim(t *testing.T) {
	app := chatTestApp(t)
	tt, b := composerTester(t, app)
	const prompt = "# 看 `foo_bar_baz.go` 的 *ptr 和 a<b && c>d"
	tt.Type(prompt)
	tt.Key(0, ui.KeyEnter)
	if req := <-b.requests; req.Prompt != prompt {
		t.Fatalf("agent received %q", req.Prompt)
	}
	saved := waitForSavedChat(t, app, app.ensureActiveAISession(), 2)
	if saved.Messages[0].Text != prompt {
		t.Fatalf("saved %q", saved.Messages[0].Text)
	}
}

func TestComposerContinuesLists(t *testing.T) {
	app := chatTestApp(t)
	tt, _ := composerTester(t, app)
	tt.Type("- 一")
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Frame()
	tt.Type("二")
	tt.Frame()
	if app.ai.input != "- 一\n- 二" {
		t.Fatalf("list continued as %q", app.ai.input)
	}
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Frame()
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Frame()
	tt.Type("完")
	tt.Frame()
	if app.ai.input != "- 一\n- 二\n完" {
		t.Fatalf("empty item left %q", app.ai.input)
	}
	app.ai.input = ""
	tt.Frame()
	tt.Type("普通")
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Type("文字")
	tt.Frame()
	if app.ai.input != "普通\n文字" {
		t.Fatalf("plain newline became %q", app.ai.input)
	}
}

func TestHardenSoftBreaks(t *testing.T) {
	for in, want := range map[string]string{
		"一\n二\n\n三":       "一  \n二\n\n三",
		"https://a.b\n二":  "https://a.b  \n二",
		"**一\n二**":        "**一  \n二**",
		"- 一\n  续\n- 二":   "- 一  \n  续\n- 二",
		"```\na\nb\n```":  "```\na\nb\n```",
		"- 一\n- 二":        "- 一\n- 二",
		"|a|\n|-|\n|b|\n": "|a|\n|-|\n|b|\n",
		"一  \n二":          "一  \n二",
		"单行":              "单行",
	} {
		if got := hardenSoftBreaks(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

func TestSentMessageRendersMarkdown(t *testing.T) {
	app := chatTestApp(t)
	tt, _ := composerTester(t, app)
	const text = "# 标题\n**粗**体 `foo_bar`\n第二行"
	sess := app.ensureActiveAISession()
	sess.Messages = []ai.Message{{ID: "u-1", Role: "user", Text: text, Done: true}}
	tt.Frame()
	if _, ok := tt.Find("标题"); !ok || tt.HasText("# 标题") || tt.HasText("**") {
		t.Fatalf("message shows its source: %q", tt.Texts())
	}
	if _, ok := tt.Find("粗体 foo_bar\n第二行"); !ok {
		t.Fatalf("line break lost: %q", tt.Texts())
	}
	chatClick(t, tt, "复制消息")
	if got := tt.Clipboard(); got != text {
		t.Fatalf("copied %q", got)
	}

	// A short message keeps a short bubble at the right.
	sess.Messages[0].Text = "好"
	tt.Frame()
	if r, ok := tt.Find("好"); !ok || r.X < 470*.6 || r.W > 470*.4 {
		t.Fatalf("short message at %v", r)
	}
}

// Styling must leave a Chinese input method alone while it composes.
func TestComposerStylesAroundComposition(t *testing.T) {
	app := chatTestApp(t)
	tt, b := composerTester(t, app)
	tt.Type("- **重点** ")
	tt.Compose("ni hao", 6)
	tt.Frame()
	if app.ai.input != "- **重点** " {
		t.Fatalf("composition reached the message: %q", app.ai.input)
	}
	tt.Compose("", 0)
	tt.Type("你好")
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Frame()
	tt.Compose("shi", 3)
	tt.Frame()
	tt.Compose("", 0)
	tt.Type("是")
	tt.Key(0, ui.KeyEnter)
	if req := <-b.requests; req.Prompt != "- **重点** 你好\n- 是" {
		t.Fatalf("sent %q", req.Prompt)
	}
	waitForSavedChat(t, app, app.ensureActiveAISession(), 2)
}
