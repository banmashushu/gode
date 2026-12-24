package ui

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/doccomment"
	"gode/internal/engine"
	"gode/internal/voice"
)

// commentBackend answers with run, or with a fixed text.
type commentBackend struct {
	echoBackend
	run func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error
}

func (b *commentBackend) RunTurn(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
	if b.run == nil {
		return b.echoBackend.RunTurn(ctx, req, emit)
	}
	b.requests <- req
	return b.run(ctx, req, emit)
}

func agentBackend(app *App, id, name string) *commentBackend {
	b := &commentBackend{echoBackend: echoBackend{id: id, name: name, requests: make(chan ai.TurnRequest, 8)}}
	app.ai.mgr.RegisterBackend(b)
	return b
}

func waitFrame(t *testing.T, tt *ui.Tester, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		tt.Frame()
		if ok() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: %q", what, tt.Texts())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// uiCalls collects what background work posts to the UI, for the test to run
// between frames.
func uiCalls(app *App) (run func()) {
	calls := make(chan func(), 64)
	app.testPostUIHook = func(f func()) { calls <- f }
	return func() {
		for {
			select {
			case f := <-calls:
				f()
			default:
				return
			}
		}
	}
}

func nextRequest(t *testing.T, b *commentBackend) ai.TurnRequest {
	t.Helper()
	select {
	case req := <-b.requests:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("the agent was not asked")
		return ai.TurnRequest{}
	}
}

func TestDocCommentMentions(t *testing.T) {
	agents := nameCommentAgents([]ai.Backend{
		&echoBackend{id: "claude", name: "Claude Code"}, &echoBackend{id: "codex", name: "Codex"},
		&echoBackend{id: "one", name: "Gemini CLI"}, &echoBackend{id: "two", name: "Gemini API"}, &echoBackend{id: "helper", name: "本地助手"},
	})
	var names []string
	for _, a := range agents {
		names = append(names, a.name)
	}
	// Short names, unless two agents would share one.
	if got := strings.Join(names, ","); got != "Claude,Codex,Gemini CLI,Gemini API,本地助手" {
		t.Fatalf("agents are called %s", got)
	}
	for text, want := range map[string]string{
		"@Claude Code 看下":               "claude",
		"@claude 看下":                    "claude",
		"@Gemini API 看下":                "two",
		"让@本地助手看下":                      "helper",
		"请@Codex看下":                     "codex",
		"@Codex 和 @Claude Code，@Codex？": "codex claude",
		"a@Claude":                      "",
		"@Claudette":                    "",
		"发到 x.Codex@Codex.com":          "",
		"没有点名":                          "",
		"（@Codex）":                      "codex",
	} {
		var got []string
		for _, a := range docCommentMentions(text, agents) {
			got = append(got, a.ID())
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q mentions %q, want %q", text, got, want)
		}
	}
}

func TestDocCommentAgentReply(t *testing.T) {
	app := chatTestApp(t)
	app.cfg.AI.DefaultApproval = "bypass"
	b := agentBackend(app, "fake", "Fake Agent")
	path := openComments(t, app, "retry.md", retryDoc)
	app.ai.input = "没发出去的草稿"
	active := app.ensureActiveAISession().ID
	tt := commentTester(app, 1100, 700)
	buf := app.tabs[path].doc.Buffer
	buf.Set(retryDoc + "\n尚未保存的一段\n")
	tt.Frame()

	comment(t, app, tt, retryPara, 5, 9, "@Fake Agent 为什么是三次？")
	req := nextRequest(t, b)
	if req.Mode != ai.ModeAgent || req.Approval != ai.ApprovalReview {
		t.Errorf("mode %q, approval %q", req.Mode, req.Approval)
	}
	if !strings.Contains(req.Prompt, "为什么是三次？") || !strings.Contains(req.Prompt, "只有评论明确要求修改时才改文档") || !strings.Contains(req.Prompt, "第 3 行") {
		t.Errorf("prompt %q", req.Prompt)
	}
	if len(req.Attachments) != 1 {
		t.Fatalf("attachments %+v", req.Attachments)
	}
	att := req.Attachments[0]
	if !strings.Contains(req.Prompt, "retry.md") || att.Path != "retry.md" {
		t.Errorf("document not named: %q, %q", req.Prompt, att.Path)
	}
	for _, want := range []string{"重试三次", "尚未保存的一段", "为什么是三次？"} {
		if !strings.Contains(att.Content, want) {
			t.Errorf("context lacks %q:\n%s", want, att.Content)
		}
	}
	if att.Kind != "doc_comment" || att.StartLine != 3 || att.EndLine != 3 {
		t.Errorf("attachment %+v", att)
	}
	waitFrame(t, tt, "the reply", func() bool { return tt.HasText("好的") && !tt.HasText("正在回复") })
	entries := storedThreads(t, app, path)[0].Entries
	if len(entries) != 2 || !entries[1].Done || entries[1].Text != "好的" || entries[1].BackendName != "Fake Agent" {
		t.Fatalf("stored %+v", entries)
	}
	if app.ai.activeID != active || app.ai.input != "没发出去的草稿" {
		t.Fatal("the comment disturbed the chat")
	}

	// The next question goes on in the same conversation, already addressed.
	first := req.SessionID
	tt.Type("那五次呢？")
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Frame()
	req = nextRequest(t, b)
	if req.SessionID != first || !strings.Contains(req.Prompt, "@Fake Agent 那五次呢？") || !strings.Contains(req.Attachments[0].Content, "好的") {
		t.Fatalf("follow-up %q in %s: %+v", req.Prompt, req.SessionID, req.Attachments)
	}
	waitFrame(t, tt, "the second reply", func() bool { return len(storedThreads(t, app, path)[0].Entries) == 4 && !tt.HasText("正在回复") })
}

func TestDocCommentWithoutMentionStaysLocal(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "记一下，问 fake@example.com")
	tt.Frame()
	if len(b.requests) != 0 || len(storedThreads(t, app, path)[0].Entries) != 1 {
		t.Fatal("a note was sent to an agent")
	}
}

func TestDocCommentPicksAgentWithKeys(t *testing.T) {
	app := chatTestApp(t)
	agentBackend(app, "one", "ZZ One")
	b := agentBackend(app, "two", "ZZ Two")
	openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	openDraft(t, app, tt, retryPara, 5, 9)
	tt.Type("请@zz")
	tt.Frame()
	if !tt.HasText("ZZ One") || !tt.HasText("ZZ Two") {
		t.Fatalf("no agents offered: %q", tt.Texts())
	}
	tt.Key(0, ui.KeyDown)
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	tt.Frame()
	tt.Type("看下")
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Frame()
	if req := nextRequest(t, b); !strings.Contains(req.Prompt, "请@ZZ Two 看下") {
		t.Fatalf("prompt %q", req.Prompt)
	}
	waitFrame(t, tt, "the reply", func() bool { return tt.HasText("好的") })
}

func TestDocCommentAgentEditIsReviewed(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	path := openComments(t, app, "retry.md", retryDoc)
	b.run = func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
		if _, err := app.eng.EditFile(ctx, engine.EditRequest{Path: "retry.md", OldText: "重试三次", NewText: "最多重试五次"}); err != nil {
			return err
		}
		emit(ai.Event{Kind: ai.EventTextDelta, Text: "改好了"})
		return nil
	}
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 改成五次")
	waitFrame(t, tt, "the edit", func() bool { return tt.HasText("改好了") && !tt.HasText("正在回复") })
	tt.Frame()
	buf := app.tabs[path].doc.Buffer
	dc := app.docCommentsAt(path)
	if th := dc.located[0]; buf.String()[th.start:th.end] != "最多重试五次" {
		t.Fatalf("highlight on %q", buf.String()[th.start:th.end])
	}
	if raw, _ := os.ReadFile(path); string(raw) != retryDoc {
		t.Fatal("the edit skipped the review and reached the disk")
	}
	if app.ai.activeID == storedThreads(t, app, path)[0].Sessions["fake"] {
		t.Fatal("the comment's conversation became the active chat")
	}
	chatClick(t, tt, "撤销 retry.md")
	if buf.String() != retryDoc {
		t.Fatalf("revert left %q", buf.String())
	}
	if _, ok := tt.Find("接受 retry.md"); ok {
		t.Fatal("still asks to review")
	}
	if tt.HasText("原文已改动") {
		t.Fatal("reverted text is reported as changed")
	}
}

func TestDocCommentReadOnlyFile(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	path := filepath.Join(t.TempDir(), "plan.md")
	if err := os.WriteFile(path, []byte(retryDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	app.openFileTab(path)
	tab := app.currentTab()
	if tab == nil || !tab.doc.ExternalReadOnly {
		t.Fatalf("expected an external read-only document: %+v", tab)
	}
	at := strings.Index(retryDoc, "三次")
	if _, err := app.addDocComment(tab.doc.AbsPath, commentRange{start: at, end: at + 6}, "三次", commentMessage{text: "@Fake 改一下"}); err != nil {
		t.Fatal(err)
	}
	req := nextRequest(t, b)
	if req.Mode != ai.ModeAsk || !strings.Contains(req.Prompt, "只读") || strings.Contains(req.Prompt, "交给用户审阅") {
		t.Fatalf("mode %q, prompt %q", req.Mode, req.Prompt)
	}
	app.mdPreviewMode = 1
	tt := commentTester(app, 1100, 700)
	waitFrame(t, tt, "the reply", func() bool { return storedThreads(t, app, tab.doc.AbsPath)[0].Entries[1].Done })
}

func TestDocCommentInterruptedReply(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	path := openComments(t, app, "retry.md", retryDoc)
	at := strings.Index(retryDoc, "三次")
	if _, err := app.docCommentStore().Update(path, func(f *doccomment.File) {
		f.Threads = append(f.Threads, doccomment.Thread{
			ID: "t", Anchor: doccomment.NewAnchor(retryDoc, at, at+6, "三次", false),
			Entries:  []doccomment.Entry{{ID: "q", Text: "@Fake 为什么？"}, {ID: "r", Backend: "fake", BackendName: "Fake", SessionID: "s-gone", MessageID: "u-gone"}},
			Sessions: map[string]string{"fake": "s-gone"},
		})
	}); err != nil {
		t.Fatal(err)
	}
	tt := commentTester(app, 1100, 700)
	tt.Frame()
	chatClick(t, tt, "查看评论")
	waitFrame(t, tt, "the interruption", func() bool { return tt.HasText("回复中断") })
	chatClick(t, tt, "重试")
	if req := nextRequest(t, b); !strings.Contains(req.Prompt, "@Fake 为什么？") {
		t.Fatalf("retried with %q", req.Prompt)
	}
	waitFrame(t, tt, "the reply", func() bool { return tt.HasText("好的") })
	if got := storedThreads(t, app, path)[0].Entries; len(got) != 2 || got[1].Error != "" || got[1].Text != "好的" {
		t.Fatalf("entries after retrying %+v", got)
	}
}

func blockingRun(started chan<- struct{}, cancelled chan<- struct{}) func(context.Context, ai.TurnRequest, func(ai.Event)) error {
	return func(ctx context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
		emit(ai.Event{Kind: ai.EventTextDelta, Text: "想一想"})
		started <- struct{}{}
		<-ctx.Done()
		cancelled <- struct{}{}
		return ctx.Err()
	}
}

func TestDocCommentStopAndDelete(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	started, cancelled := make(chan struct{}, 2), make(chan struct{}, 2)
	b.run = blockingRun(started, cancelled)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 为什么？")
	<-started
	waitFrame(t, tt, "live text", func() bool { return tt.HasText("想一想") && tt.HasText("正在回复") })
	chatClick(t, tt, "停止回复")
	<-cancelled
	waitFrame(t, tt, "the stop", func() bool { return tt.HasText("已停止") && !tt.HasText("正在回复") })

	chatClick(t, tt, "重试")
	<-started
	waitFrame(t, tt, "the retry", func() bool { return tt.HasText("正在回复") })
	session := storedThreads(t, app, path)[0].Sessions["fake"]
	chatClick(t, tt, "删除评论")
	chatClick(t, tt, "确认删除")
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("deleting the comment left its agent running")
	}
	waitFrame(t, tt, "the conversation to go", func() bool {
		_, err := app.ai.mgr.Store().Load(app.eng.RootDir(), session)
		return err != nil && !app.ai.mgr.IsRunning(session)
	})
}

func TestDocCommentFailedAgentShowsError(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	b.run = func(_ context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
		emit(ai.Event{Kind: ai.EventTextDelta, Text: os.ErrPermission.Error()}) // as the Claude CLI does
		return os.ErrPermission
	}
	openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 为什么？")
	waitFrame(t, tt, "the error", func() bool { return tt.HasText(os.ErrPermission.Error()) && tt.HasText("重试") })
	shown := 0
	for _, text := range tt.Texts() {
		if text == os.ErrPermission.Error() {
			shown++
		}
	}
	if shown != 1 {
		t.Fatalf("the error shows %d times", shown)
	}
}

func TestDocCommentWaitsForApproval(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	b.run = func(ctx context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
		if err := app.ai.mgr.Broker().Request(ctx, ai.PendingApproval{SessionID: req.SessionID, ToolName: "bash", Category: "exec"}); err != nil {
			return err
		}
		emit(ai.Event{Kind: ai.EventTextDelta, Text: "运行好了"})
		return nil
	}
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 跑一下测试")
	waitFrame(t, tt, "the request", func() bool { return tt.HasText("等待你确认") })
	chatClick(t, tt, "查看请求")
	session := storedThreads(t, app, path)[0].Sessions["fake"]
	if !app.ai.show || app.ai.activeID != session {
		t.Fatalf("opened %q, want %q", app.ai.activeID, session)
	}
	app.ai.mgr.ResolveApproval(session, ai.DecisionAllowOnce)
	waitFrame(t, tt, "the reply", func() bool { return tt.HasText("运行好了") && !tt.HasText("正在回复") })
}

// Another window shows the same document while this one's agent replies.
func TestDocCommentOtherWindowWaits(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	release := make(chan struct{})
	b.run = func(_ context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
		<-release
		emit(ai.Event{Kind: ai.EventTextDelta, Text: "答完了"})
		return nil
	}
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 为什么？")

	other := newAppWithOptions(app.eng, "", app.cfgPath, true, false)
	t.Cleanup(func() { other.stopAllTimers(); other.closePlugins(); other.ai.mgr.Close() })
	other.cfg.Locale = "zh-Hans"
	other.openFileTab(path)
	other.mdPreviewMode = 1
	ot := commentTester(other, 1100, 700)
	ot.Frame()
	chatClick(t, ot, "查看评论")
	ot.Frame()
	if !ot.HasText("正在回复") || ot.HasText("回复中断") {
		t.Fatalf("the other window shows %q", ot.Texts())
	}
	close(release)
	waitFrame(t, tt, "the reply", func() bool { return tt.HasText("答完了") && !tt.HasText("正在回复") })
	waitFrame(t, ot, "the reply in the other window", func() bool { return ot.HasText("答完了") })
}

// gate is a backend that answers one request at a time, when told to.
type gate struct {
	*commentBackend
	active, most atomic.Int32
	release      chan string
	ending       chan struct{} // if set, holds up a cancelled request until closed
}

func gatedBackend(app *App, id, name string) *gate {
	g := &gate{commentBackend: agentBackend(app, id, name), release: make(chan string)}
	g.run = func(ctx context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
		g.most.Store(max(g.most.Load(), g.active.Add(1)))
		defer g.active.Add(-1)
		select {
		case answer := <-g.release:
			if answer == "" {
				return os.ErrDeadlineExceeded
			}
			emit(ai.Event{Kind: ai.EventTextDelta, Text: answer})
			return nil
		case <-ctx.Done():
			if g.ending != nil {
				<-g.ending
			}
			return ctx.Err()
		}
	}
	return g
}

func answers(t *testing.T, app *App, path string) string {
	t.Helper()
	var out []string
	for _, th := range storedThreads(t, app, path) {
		for _, e := range th.Entries {
			if e.Backend != "" {
				out = append(out, e.Text+e.Error)
			}
		}
	}
	return strings.Join(out, "|")
}

// Requests on one document are answered in turn: two agents editing one file
// at once would mix their edits.
func TestDocCommentRequestsQueue(t *testing.T) {
	app := chatTestApp(t)
	one, two := gatedBackend(app, "one", "One"), gatedBackend(app, "two", "Two")
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@One 第一问")
	nextRequest(t, one.commentBackend)
	// The next question in the same comment waits for the answer to this one.
	tt.Type("第二问")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	comment(t, app, tt, "写入本地文件", 0, 4, "@Two 第三问")
	waitFrame(t, tt, "the queue", func() bool { return tt.HasText("排队中") })
	if len(one.requests)+len(two.requests) != 0 {
		t.Fatal("asked before its turn")
	}
	one.release <- "答一"
	waitFrame(t, tt, "the second question", func() bool { return len(one.requests) == 1 })
	if req := nextRequest(t, one.commentBackend); !strings.Contains(req.Prompt, "第二问") || !strings.Contains(req.Attachments[0].Content, "答一") {
		t.Fatalf("second request %q", req.Prompt)
	}
	one.release <- "答二"
	waitFrame(t, tt, "the third question", func() bool { return len(two.requests) == 1 })
	nextRequest(t, two.commentBackend)
	two.release <- "答三"
	waitFrame(t, tt, "all answers", func() bool { return answers(t, app, path) == "答一|答二|答三" })
	if one.most.Load() > 1 || two.most.Load() > 1 {
		t.Fatal("requests overlapped")
	}
}

func TestDocCommentQueueCancelAndRetry(t *testing.T) {
	app := chatTestApp(t)
	g := gatedBackend(app, "fake", "Fake")
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 问题一")
	nextRequest(t, g.commentBackend)
	g.release <- "" // fails
	waitFrame(t, tt, "the failure", func() bool { return tt.HasText("重试") && !tt.HasText("正在回复") })
	tt.Type("问题二")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	nextRequest(t, g.commentBackend)
	chatClick(t, tt, "重试") // of the first, behind the second
	waitFrame(t, tt, "the retry in line", func() bool { return tt.HasText("排队中") })
	g.release <- "回答二"
	waitFrame(t, tt, "the retry", func() bool { return len(g.requests) == 1 })
	if req := nextRequest(t, g.commentBackend); !strings.Contains(req.Prompt, "问题一") {
		t.Fatalf("retried with %q", req.Prompt)
	}
	box := app.docCommentsAt(path).box(storedThreads(t, app, path)[0].ID)
	box.focus, box.toEnd = true, true
	tt.Frame()
	tt.Frame()
	tt.Type("问题三")
	tt.Key(0, ui.KeyEnter)
	waitFrame(t, tt, "the third in line", func() bool { return tt.HasText("排队中") })
	chatClick(t, tt, "取消排队")
	g.release <- "回答一"
	waitFrame(t, tt, "the answers", func() bool { return !tt.HasText("正在回复") && !tt.HasText("排队中") })
	for range 3 {
		tt.Frame()
	}
	if len(g.requests) != 0 {
		t.Fatal("a cancelled request was sent")
	}
	if got := answers(t, app, path); strings.Count(got, "回答一") != 1 || strings.Count(got, "回答二") != 1 || !strings.Contains(got, replyStopped) {
		t.Fatalf("answers %q", got)
	}
}

// Deleting a comment lets the next one have its turn.
func TestDocCommentDeleteAdvancesQueue(t *testing.T) {
	app := chatTestApp(t)
	g := gatedBackend(app, "fake", "Fake")
	openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, "写入本地文件", 0, 4, "@Fake 第一问")
	nextRequest(t, g.commentBackend)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 第二问")
	first := app.docCommentsAt(app.activeAbs).file.Threads[0].ID
	if err := app.deleteDocComment(app.activeAbs, first); err != nil {
		t.Fatal(err)
	}
	waitFrame(t, tt, "the next request", func() bool { return len(g.requests) == 1 })
	g.release <- "好"
	waitFrame(t, tt, "its answer", func() bool { return !tt.HasText("正在回复") })
}

// An agent takes a while to stop. The next comment waits for it, as two agents
// can't write to a project at once.
func TestDocCommentWaitsForDeletedReplyToEnd(t *testing.T) {
	app := chatTestApp(t)
	g := gatedBackend(app, "fake", "Fake")
	g.ending = make(chan struct{})
	end := sync.OnceFunc(func() { close(g.ending) })
	t.Cleanup(end)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, "写入本地文件", 0, 4, "@Fake 第一问")
	nextRequest(t, g.commentBackend)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 第二问")
	if err := app.deleteDocComment(path, app.docCommentsAt(path).file.Threads[0].ID); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		tt.Frame()
	}
	if got := answers(t, app, path); got != "" || !tt.HasText("排队中") || len(g.requests) != 0 {
		t.Fatalf("answered %q with %d requests: %q", got, len(g.requests), tt.Texts())
	}
	end()
	waitFrame(t, tt, "the next request", func() bool { return len(g.requests) == 1 })
	if req := nextRequest(t, g.commentBackend); !strings.Contains(req.Prompt, "第二问") {
		t.Fatalf("asked %q", req.Prompt)
	}
	g.release <- "好"
	waitFrame(t, tt, "its answer", func() bool { return tt.HasText("好") && !tt.HasText("正在回复") })
	if g.most.Load() != 1 {
		t.Fatal("two agents ran at once")
	}
}

func TestDocCommentQueueForAgent(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	other := agentBackend(app, "other", "Other")
	app.cfg.AI.DefaultBackend = "fake"
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	open := func() *commentBox {
		t.Helper()
		dragText(t, app, tt, findText(t, tt, retryPara), retryPara, 5, 9)
		chatClick(t, tt, "评论")
		tt.Frame()
		return &app.docCommentsAt(path).draft.box
	}
	box := open()
	if box.text != "@Fake " || !box.queue || !tt.HasText("交给 Fake 处理") {
		t.Fatalf("opened with %q, queue %v: %q", box.text, box.queue, tt.Texts())
	}
	// A box with nothing but the mention has nothing to send.
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if len(storedThreads(t, app, path)) != 0 {
		t.Fatal("sent an empty comment")
	}
	tt.Type("只是记一下")
	chatClick(t, tt, "交给 Fake 处理")
	if box.queue || box.text != "@Fake 只是记一下" {
		t.Fatalf("unchecking left %q, queue %v", box.text, box.queue)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	tt.Frame()
	if n := len(storedThreads(t, app, path)[0].Entries); n != 1 || len(b.requests) != 0 {
		t.Fatalf("%d entries, %d requests for a note", n, len(b.requests))
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()

	box = open()
	box.text = "没有点名"
	tt.Frame()
	tt.Frame()
	if box.queue {
		t.Fatal("removing the mention left the request on")
	}
	chatClick(t, tt, "交给 Fake 处理")
	tt.Frame()
	if box.text != "@Fake 没有点名" || !box.queue {
		t.Fatalf("checking gave %q, queue %v", box.text, box.queue)
	}
	box.text = "@Other 换你看"
	tt.Frame()
	tt.Frame()
	if !tt.HasText("交给 Other 处理") || !box.queue {
		t.Fatalf("other agent: queue %v, %q", box.queue, tt.Texts())
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	nextRequest(t, other)
	waitFrame(t, tt, "the reply", func() bool { return tt.HasText("好的") && !tt.HasText("正在回复") })
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if box = open(); box.text != "@Other " {
		t.Fatalf("the next comment starts with %q, not the agent used last", box.text)
	}
}

func TestDocCommentAttachments(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	note := filepath.Join(t.TempDir(), "limits.txt")
	if err := os.WriteFile(note, []byte("网关超时 10 秒"), 0o644); err != nil {
		t.Fatal(err)
	}
	posted := uiCalls(app)
	app.ai.fileDialog = func(mygo.OpenDialogOptions) ([]string, error) { return []string{note}, nil }
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	box := openDraft(t, app, tt, retryPara, 5, 9)
	tt.Type("@Fake 按附件核对")
	chatClick(t, tt, "添加附件")
	waitFrame(t, tt, "the attachment", func() bool {
		posted()
		return len(box.files) == 1 && tt.HasText("limits.txt")
	})
	if len(app.ai.attachments) != 0 {
		t.Fatal("the attachment went to the chat")
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	req := nextRequest(t, b)
	if len(req.Attachments) != 2 || !strings.Contains(req.Attachments[1].Content+req.Attachments[1].Path, "limits.txt") && !strings.Contains(req.Attachments[1].Content, "网关超时") {
		t.Fatalf("attachments %+v", req.Attachments)
	}
	waitFrame(t, tt, "the reply", func() bool { return tt.HasText("好的") && !tt.HasText("正在回复") })
	if e := storedThreads(t, app, path)[0].Entries[0]; len(e.Files) != 1 || e.Files[0].Path != note {
		t.Fatalf("stored %+v", e)
	}
	if !tt.HasText("limits.txt") {
		t.Fatalf("attachment not shown: %q", tt.Texts())
	}
}

func TestDocCommentVoice(t *testing.T) {
	app := chatTestApp(t)
	posted := uiCalls(app)
	app.ai.voiceRunner = func(_ context.Context, stop <-chan struct{}, report func(voice.Status)) (string, error) {
		report(voice.Status{Phase: voice.Recording})
		<-stop
		return "说出来的评论", nil
	}
	openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	box := openDraft(t, app, tt, retryPara, 5, 9)
	tt.Type("先写一点")
	chatClick(t, tt, "语音输入")
	waitFrame(t, tt, "recording", func() bool { posted(); return tt.HasText("停止并转写") })
	if app.ai.voice != nil {
		t.Fatal("the chat took the recording")
	}
	chatClick(t, tt, "停止并转写")
	waitFrame(t, tt, "the transcript", func() bool { posted(); return box.text == "先写一点 说出来的评论" })
	if app.ai.input != "" {
		t.Fatalf("the chat got %q", app.ai.input)
	}
}

func TestDocCommentUnstorableReplyDoesNotFlood(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a folder that can't be written")
	}
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	release := make(chan struct{})
	b.run = func(_ context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
		<-release
		emit(ai.Event{Kind: ai.EventTextDelta, Text: "答完了"})
		return nil
	}
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 为什么？")
	dir := filepath.Join(filepath.Dir(app.cfgPath), "doc_comments")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	toasts := len(app.pendingToasts)
	close(release)
	waitFrame(t, tt, "the answer", func() bool { return tt.HasText("答完了") && !tt.HasText("正在回复") })
	for range 50 {
		tt.Frame()
	}
	if n := len(app.pendingToasts) - toasts; n > 1 {
		t.Fatalf("%d toasts for one failure", n)
	}
	// Once it can be stored, it is.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := app.replyDocComment(path, app.docCommentsAt(path).file.Threads[0].ID, commentMessage{text: "谢谢"}); err != nil {
		t.Fatal(err)
	}
	if e := storedThreads(t, app, path)[0].Entries; len(e) != 3 || !e[1].Done || e[1].Text != "答完了" {
		t.Fatalf("stored %+v", e)
	}
}

// Another process can't see this one's agent, and may take its reply for
// interrupted. The answer still counts.
func TestDocCommentAnswerReplacesInterruption(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	release := make(chan struct{})
	b.run = func(_ context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
		<-release
		emit(ai.Event{Kind: ai.EventTextDelta, Text: "答完了"})
		return nil
	}
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 为什么？")
	if _, err := app.docCommentStore().Update(path, func(f *doccomment.File) {
		e := &f.Threads[0].Entries[1]
		e.Done, e.Error = true, replyInterrupted
	}); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitFrame(t, tt, "the answer", func() bool {
		return tt.HasText("答完了") && !tt.HasText("正在回复") && !tt.HasText("回复中断")
	})
	if e := storedThreads(t, app, path)[0].Entries[1]; e.Text != "答完了" || e.Error != "" {
		t.Fatalf("stored %+v", e)
	}
}

func TestDocCommentPromptIsBounded(t *testing.T) {
	app := chatTestApp(t)
	text := strings.Repeat("很长的一段文字。\n\n", 9000)
	th := doccomment.Thread{Anchor: doccomment.NewAnchor(text, 0, len(text), "全文", false)}
	_, att := app.docCommentPrompt(filepath.Join(app.eng.RootDir(), "a.md"), text, th, "看下", false)
	if len(att.Content) > 48<<10 || !utf8.ValidString(att.Content) || !att.Truncated {
		t.Fatalf("%d bytes for a document of %d, truncated %v", len(att.Content), len(text), att.Truncated)
	}
}

func TestDocCommentChatIsNotRestored(t *testing.T) {
	app := chatTestApp(t)
	agentBackend(app, "fake", "Fake")
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 为什么？")
	waitFrame(t, tt, "the reply", func() bool { return tt.HasText("好的") && !tt.HasText("正在回复") })
	session := storedThreads(t, app, path)[0].Sessions["fake"]
	app.openDocCommentChat(session)
	if app.ensureActiveAISession().ID != session {
		t.Fatal("the comment's conversation did not open")
	}
	// It would take the next chat message after a restart, out of sight.
	if got := app.savedChatID(); got != "" {
		t.Fatalf("saves %s as the active chat", got)
	}
	app.selectAIConversation("")
	if chat := app.ensureActiveAISession(); chat.ID == session || app.savedChatID() != chat.ID {
		t.Fatalf("active chat %s, saved %s", chat.ID, app.savedChatID())
	}
}
