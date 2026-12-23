package ui

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/doccomment"
	"gode/internal/engine"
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
	backends := []ai.Backend{
		&echoBackend{id: "short", name: "Claude"}, &echoBackend{id: "long", name: "Claude Code"}, &echoBackend{id: "codex", name: "Codex"},
	}
	for text, want := range map[string]string{
		"@Claude Code 看下":               "long",
		"@claude 看下":                    "short",
		"请@Codex看下":                     "codex",
		"@Codex 和 @Claude Code，@Codex？": "codex long",
		"a@Claude":                      "",
		"@Claudette":                    "",
		"发到 x.Codex@Codex.com":          "",
		"没有点名":                          "",
		"（@Codex）":                      "codex",
	} {
		var got []string
		for _, b := range docCommentMentions(text, backends) {
			got = append(got, b.ID())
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
	dragText(t, app, tt, findText(t, tt, retryPara), 5, 9)
	chatClick(t, tt, "评论")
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
	if _, err := app.addDocComment(tab.doc.AbsPath, commentRange{start: at, end: at + 6}, "三次", "@Fake 改一下"); err != nil {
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
	if _, ok := tt.Find("回复"); ok {
		t.Fatal("offered to reply while the agent is at it")
	}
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
	chatClick(t, ot, "查看评论")
	ot.Frame()
	if !ot.HasText("正在回复") || ot.HasText("回复中断") {
		t.Fatalf("the other window shows %q", ot.Texts())
	}
	close(release)
	waitFrame(t, tt, "the reply", func() bool { return tt.HasText("答完了") && !tt.HasText("正在回复") })
	waitFrame(t, ot, "the reply in the other window", func() bool { return ot.HasText("答完了") })
}

func TestDocCommentRetryWaitsForRunningReply(t *testing.T) {
	app := chatTestApp(t)
	b := agentBackend(app, "fake", "Fake")
	release := make(chan struct{})
	b.run = func(_ context.Context, req ai.TurnRequest, emit func(ai.Event)) error {
		if strings.Contains(req.Prompt, "问题一") && len(req.History) == 0 {
			return os.ErrDeadlineExceeded
		}
		<-release
		answer := "回答二"
		if strings.HasSuffix(req.Prompt, "问题一") {
			answer = "回答一"
		}
		emit(ai.Event{Kind: ai.EventTextDelta, Text: answer})
		return nil
	}
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "@Fake 问题一")
	nextRequest(t, b)
	waitFrame(t, tt, "the failure", func() bool { return tt.HasText("重试") && !tt.HasText("正在回复") })
	tt.Type("问题二")
	tt.Key(ui.Cmd, ui.KeyEnter)
	nextRequest(t, b)
	waitFrame(t, tt, "the second question", func() bool { return tt.HasText("正在回复") })
	if _, ok := tt.Find("重试"); ok {
		t.Fatal("offers to retry while a reply is on its way")
	}
	// Another window, or a key pressed before the frame, may still ask.
	entries := storedThreads(t, app, path)[0].Entries
	app.retryDocCommentReply(path, storedThreads(t, app, path)[0].ID, entries[1].ID)
	close(release)
	waitFrame(t, tt, "the second answer", func() bool { return tt.HasText("回答二") && !tt.HasText("正在回复") })
	chatClick(t, tt, "重试")
	waitFrame(t, tt, "the first answer", func() bool { return tt.HasText("回答一") && !tt.HasText("正在回复") })
	answers := map[string]int{}
	for _, e := range storedThreads(t, app, path)[0].Entries {
		answers[e.Text]++
	}
	if answers["回答一"] != 1 || answers["回答二"] != 1 {
		t.Fatalf("entries %+v", answers)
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
	if err := app.replyDocComment(path, app.docCommentsAt(path).file.Threads[0].ID, "谢谢"); err != nil {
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
