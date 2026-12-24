package ui

import (
	"bytes"
	"errors"
	"image"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/doccomment"
	"gode/internal/theme"
)

const (
	retryPara = "请求失败时重试三次后放弃"
	retryDoc  = "# 重试策略\n\n" + retryPara + "\n\n- 无\n- 有\n- 无\n\n```go\nfunc retry() {}\n```\n\n## 日志\n\n写入本地文件\n"
)

func openComments(t *testing.T, app *App, name, text string) string {
	t.Helper()
	path := filepath.Join(app.eng.RootDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	app.cfg.Locale = "zh-Hans"
	app.openFileTab(path)
	if app.tabs[path] == nil {
		t.Fatalf("%s did not open: %v", path, app.openOrder)
	}
	app.mdPreviewMode = 1
	return path
}

func commentTester(app *App, w, h int) *ui.Tester {
	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(p.BuildUITheme())
		ui.Column(c).Fill().Children(func() {
			if tab := app.currentTab(); tab != nil {
				app.primaryEditorContent(c, p, tab)
			}
		})
	}, w, h)
	tt.Frame()
	return tt
}

// textWidth returns the width of the first n runes of a paragraph. Full-width
// letters are one em wide only if the system has a font for them, as the Linux
// runners of CI don't.
func textWidth(app *App, paragraph string, n int) (w float32) {
	p := theme.Resolve(theme.Dark, true)
	ui.NewTester(func(c *ui.Context) {
		c.SetTheme(p.BuildUITheme())
		w, _ = c.MeasureText(0, ui.Span{Text: string([]rune(paragraph)[:n]), Size: float32(app.cfg.FontSize)})
	}, 100, 100).Frame()
	return w
}

// dragText selects runes from up to to of paragraph, shown at r.
func dragText(t *testing.T, app *App, tt *ui.Tester, r ui.Rect, paragraph string, from, to int) {
	t.Helper()
	start, end := r.X+textWidth(app, paragraph, from), r.X+textWidth(app, paragraph, to)
	y := r.Y + r.H/2
	tt.Advance(time.Second) // not a double click
	tt.Press(start+1, y)
	tt.Move(end-2, y)
	tt.Move(end+1, y)
	tt.Release(end+1, y)
	tt.Frame()
	tt.Frame()
}

// findText finds a text of the last frame, position marks aside.
func findText(t *testing.T, tt *ui.Tester, text string) ui.Rect {
	t.Helper()
	for _, shown := range tt.Texts() {
		if withoutMarks(shown) == text {
			r, _ := tt.Find(shown)
			return r
		}
	}
	t.Fatalf("no %q in %q", text, tt.Texts())
	return ui.Rect{}
}

// openDraft selects the runes of paragraph and opens a comment on them, empty.
func openDraft(t *testing.T, app *App, tt *ui.Tester, paragraph string, from, to int) *commentBox {
	t.Helper()
	dragText(t, app, tt, findText(t, tt, paragraph), paragraph, from, to)
	chatClick(t, tt, "评论")
	draft := app.docCommentsAt(app.activeAbs).draft
	if draft == nil {
		t.Fatalf("no comment opened: %q", tt.Texts())
	}
	draft.box.text, draft.box.toEnd = "", true
	tt.Frame()
	tt.Frame()
	return &draft.box
}

// comment selects the runes of paragraph and posts text on them. Without a
// mention it is a note.
func comment(t *testing.T, app *App, tt *ui.Tester, paragraph string, from, to int, text string) {
	t.Helper()
	openDraft(t, app, tt, paragraph, from, to)
	tt.Type(text)
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	tt.Frame()
}

func storedThreads(t *testing.T, app *App, path string) []doccomment.Thread {
	t.Helper()
	f, err := app.docCommentStore().Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return f.Threads
}

func TestDocCommentCreateAndReopen(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "为什么是三次？")

	threads := storedThreads(t, app, path)
	if len(threads) != 1 || threads[0].Anchor.Quote != "重试三次" || threads[0].Anchor.Display != "重试三次" ||
		len(threads[0].Entries) != 1 || threads[0].Entries[0].Text != "为什么是三次？" {
		t.Fatalf("stored %+v", threads)
	}
	if !tt.HasText("为什么是三次？") {
		t.Fatalf("comment not shown: %q", tt.Texts())
	}
	if raw, _ := os.ReadFile(path); string(raw) != retryDoc || app.tabs[path].doc.Buffer.String() != retryDoc {
		t.Fatalf("commenting changed the document: %q", raw)
	}

	// Another window over the same settings.
	again := newAppWithOptions(app.eng, "", app.cfgPath, true, false)
	t.Cleanup(func() { again.stopAllTimers(); again.closePlugins(); again.ai.mgr.Close() })
	again.cfg.Locale = "zh-Hans"
	again.openFileTab(path)
	again.mdPreviewMode = 1
	tt = commentTester(again, 1100, 700)
	tt.Frame()
	chatClick(t, tt, "查看评论")
	if !tt.HasText("为什么是三次？") {
		t.Fatalf("comment lost: %q", tt.Texts())
	}
}

func TestDocCommentReplyResolveDelete(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "为什么？")

	// The comment stays open for the next message.
	tt.Type("- 一")
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Frame()
	tt.Type("二")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if got := storedThreads(t, app, path)[0].Entries; len(got) != 2 || got[1].Text != "- 一\n- 二" {
		t.Fatalf("reply stored as %+v", got)
	}
	chatClick(t, tt, "标为已解决")
	if !storedThreads(t, app, path)[0].Resolved || tt.HasText("为什么？") {
		t.Fatal("resolved comment still open")
	}
	if app.docCommentsAt(path).marked != "" {
		t.Fatal("resolved comment is still highlighted")
	}
	chatClick(t, tt, "显示评论")
	chatClick(t, tt, "已解决 (1)")
	chatClick(t, tt, "展开评论")
	chatClick(t, tt, "重新打开")
	if storedThreads(t, app, path)[0].Resolved {
		t.Fatal("comment did not reopen")
	}
	chatClick(t, tt, "查看评论")
	chatClick(t, tt, "删除评论")
	if len(storedThreads(t, app, path)) != 1 {
		t.Fatal("deleted without asking")
	}
	chatClick(t, tt, "确认删除")
	if len(storedThreads(t, app, path)) != 0 {
		t.Fatal("comment not deleted")
	}
}

// The box opens at the text, as wide as it needs, and the pin stands where
// the highlight starts.
func TestDocCommentOpensAtItsText(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	r := findText(t, tt, retryPara)
	openDraft(t, app, tt, retryPara, 5, 9)
	if app.docCommentsAt(path).open {
		t.Fatal("the list opened by itself")
	}
	box := findText(t, tt, "评论内容")
	if box.Y < r.Y+r.H || box.Y > r.Y+130 || box.X < r.X || box.X > r.X+300 {
		t.Fatalf("comment box at %v for text at %v", box, r)
	}
	if !tt.HasText("重试策略") {
		t.Fatalf("section not named: %q", tt.Texts())
	}
	tt.Type("为什么？")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	tt.Frame()
	if tt.HasText("为什么？") {
		t.Fatal("Escape left the comment open")
	}
	pin := findText(t, tt, "查看评论")
	if want := r.X + textWidth(app, retryPara, 5); pin.X < want-12 || pin.X > want+12 || pin.Y+pin.H > r.Y+8 || pin.Y+pin.H < r.Y-8 {
		t.Fatalf("pin at %v, text at %v", pin, r)
	}
}

func TestDocCommentBoxStaysInView(t *testing.T) {
	app := chatTestApp(t)
	openComments(t, app, "long.md", "# 开头\n\n"+strings.Repeat("一段普通的文字\n\n", 60)+retryPara+"\n\n"+strings.Repeat("另一段文字\n\n", 60))
	tt := commentTester(app, 900, 600)
	tt.Scroll(400, 300, 0, findText(t, tt, retryPara).Y-560) // at the bottom edge
	tt.Frame()
	openDraft(t, app, tt, retryPara, 5, 9)
	tt.Frame()
	r, box := findText(t, tt, retryPara), findText(t, tt, "评论内容")
	if box.Y < 34 || box.Y+box.H > 600 || box.Y > r.Y {
		t.Fatalf("comment box at %v, text at %v", box, r)
	}

	narrow := commentTester(app, 340, 600)
	narrow.Frame()
	narrow.Frame()
	if box := findText(t, narrow, "评论内容"); box.X < 0 || box.X+box.W > 340 {
		t.Fatalf("comment box at %v in a narrow preview", box)
	}
}

func TestDocCommentClosing(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	outside := func() {
		tt.Advance(time.Second)
		r := findText(t, tt, "日志")
		tt.ClickAt(r.X+5, r.Y+5)
		tt.Frame()
		tt.Frame()
	}
	dc := app.docCommentsAt(path)
	openDraft(t, app, tt, retryPara, 5, 9)
	outside()
	if dc.draft != nil {
		t.Fatal("an empty comment stayed open")
	}
	openDraft(t, app, tt, retryPara, 5, 9)
	tt.Type("写了很久")
	tt.Frame()
	outside()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if dc.draft == nil || dc.draft.box.text != "写了很久" {
		t.Fatalf("typed text was dropped: %+v", dc.draft)
	}
	chatClick(t, tt, "放弃评论")
	if dc.draft != nil {
		t.Fatal("the comment was not discarded")
	}
	comment(t, app, tt, retryPara, 5, 9, "为什么？")
	if !tt.HasText("为什么？") {
		t.Fatal("a posted comment closed")
	}
	outside()
	if tt.HasText("为什么？") {
		t.Fatal("clicking elsewhere left the comment open")
	}
}

func TestDocCommentDuplicateText(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	// Find returns the first of the two, so aim two lines below it.
	first, second := findText(t, tt, "无"), findText(t, tt, "有")
	third := first
	third.Y += 2 * (second.Y - first.Y)
	dragText(t, app, tt, third, "无", 0, 1)
	chatClick(t, tt, "评论")
	app.docCommentsAt(path).draft.box.text = "哪一个？"
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if got, want := storedThreads(t, app, path)[0].Anchor.Start, strings.LastIndex(retryDoc, "无"); got != want {
		t.Fatalf("anchored at %d, want %d", got, want)
	}
}

func TestDocCommentCodeBlock(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, "func retry() {}", 0, 3, "补上实现")
	a := storedThreads(t, app, path)[0].Anchor
	if !a.Block || a.Quote != "func retry() {}" {
		t.Fatalf("anchor %+v", a)
	}
	if dc := app.docCommentsAt(path); len(dc.framed) != 1 {
		t.Fatalf("framed %v", dc.framed)
	}
}

func TestDocCommentOpenFromHighlight(t *testing.T) {
	app := chatTestApp(t)
	openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "为什么？")
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	r := findText(t, tt, retryPara)
	dragText(t, app, tt, r, retryPara, 0, 2)
	if tt.HasText("为什么？") {
		t.Fatal("selecting text opened the comment")
	}
	tt.Advance(time.Second)
	other := findText(t, tt, "写入本地文件")
	tt.ClickAt(other.X+5, other.Y+5)
	tt.Frame()
	if tt.HasText("为什么？") {
		t.Fatal("a paragraph without comments opened one")
	}
	tt.Advance(time.Second)
	tt.ClickAt(r.X+textWidth(app, retryPara, 7), r.Y+r.H/2)
	tt.Frame()
	tt.Frame()
	if !tt.HasText("为什么？") {
		t.Fatalf("clicking the highlight did nothing: %q", tt.Texts())
	}
}

func TestDocCommentList(t *testing.T) {
	app := chatTestApp(t)
	text := "# 开头\n\n开头这一段文字\n\n" + strings.Repeat("一段普通的文字\n\n", 80) + retryPara + "\n"
	path := openComments(t, app, "long.md", text)
	tt := commentTester(app, 1100, 600)
	for quote, note := range map[string]string{"开头这一": "第一条", "重试三次": "第二条"} {
		at := strings.Index(text, quote)
		if _, err := app.addDocComment(path, commentRange{start: at, end: at + len(quote)}, quote, commentMessage{text: note}); err != nil {
			t.Fatal(err)
		}
	}
	tt.Frame()
	chatClick(t, tt, "显示评论")
	first, second := findText(t, tt, "第一条"), findText(t, tt, "第二条")
	if first.Y >= second.Y {
		t.Fatalf("listed at %v and %v", first, second)
	}
	tt.ClickAt(second.X+5, second.Y+5)
	for range 4 {
		tt.Frame()
	}
	if r := findText(t, tt, retryPara); r.Y < 34 || r.Y > 600 {
		t.Fatalf("the list did not go to the text: %v", r)
	}
	if app.docCommentsAt(path).active == "" {
		t.Fatal("the comment did not open at its text")
	}
}

func TestDocCommentCopyIsClean(t *testing.T) {
	app := chatTestApp(t)
	openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "为什么？")
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	dragText(t, app, tt, findText(t, tt, retryPara), retryPara, 3, 11)
	tt.Command("copy")
	if got := tt.Clipboard(); got != "失败时重试三次后" && got != "败时重试三次后放" {
		t.Fatalf("copied %q", got)
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyC)
	if got := tt.Clipboard(); strings.ContainsAny(got, "\uFFFC<\\") || !strings.Contains(got, "重试三次") {
		t.Fatalf("copied as Markdown %q", got)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	r := findText(t, tt, retryPara)
	tt.RightClickAt(r.X+60, r.Y+5)
	if err := tt.ChooseMenuItem("复制为 Markdown"); err != nil {
		t.Fatal(err)
	}
	if got := tt.Clipboard(); strings.ContainsAny(got, "\uFFFC<\\") || got == "" {
		t.Fatalf("menu copied %q", got)
	}
}

func TestDocCommentHeadingAnchorStillJumps(t *testing.T) {
	app := chatTestApp(t)
	text := "# 开头\n\n" + strings.Repeat("一段普通的文字\n\n", 80) + "## 日志设置\n\n写入本地文件\n\n" + strings.Repeat("另一段文字\n\n", 80)
	path := openComments(t, app, "long.md", text)
	tt := commentTester(app, 1100, 600)
	at := strings.Index(text, "日志设置")
	if _, err := app.addDocComment(path, commentRange{start: at, end: at + len("日志")}, "日志", commentMessage{text: "改名？"}); err != nil {
		t.Fatal(err)
	}
	app.mediaState().mdTOCOpen = true
	tt.Frame()
	jump := func() {
		// The outline is right of the document and lists the title too.
		for _, h := range app.mediaState().mdDoc.outline() {
			if h.Title == "日志设置" {
				app.mediaState().mdOpts.Anchor = "#" + h.Slug
				app.mediaState().mdOpts.AnchorVersion++
			}
		}
		tt.Frame()
		tt.Frame()
	}
	jump()
	if r := findText(t, tt, "日志设置"); r.Y < 0 || r.Y > 600 {
		t.Fatalf("outline did not jump: %v", r)
	}
	// A comment changes what the view renders. It must not jump back.
	tt.Scroll(400, 300, 0, -1e6)
	tt.Frame()
	if _, err := app.addDocComment(path, commentRange{start: len("# "), end: len("# 开头")}, "开头", commentMessage{text: "标题？"}); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Frame()
	if r := findText(t, tt, "开头"); r.Y < 0 || r.Y > 600 {
		t.Fatalf("commenting scrolled the preview to %v", r)
	}
}

func TestDocCommentLongProse(t *testing.T) {
	app := chatTestApp(t)
	text := proseFixture(2000)
	path := openComments(t, app, "prose.md", text)
	tt := commentTester(app, 1100, 600)
	r := findText(t, tt, "技术记录")
	size := r.H / 1.3
	tt.Press(r.X+1, r.Y+r.H/2)
	tt.Move(r.X+2.6*size, r.Y+r.H/2)
	tt.Release(r.X+2.6*size, r.Y+r.H/2)
	tt.Frame()
	tt.Frame()
	chatClick(t, tt, "评论")
	app.docCommentsAt(path).draft.box.text = "标题"
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if app.mediaState().mdDoc.prose == nil {
		t.Fatal("a comment turned off the optimized path")
	}
	a := storedThreads(t, app, path)[0].Anchor
	if !strings.HasPrefix("技术记录", a.Quote) || a.Start != len("# ") {
		t.Fatalf("anchor %+v", a)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.docCommentsAt(path).active != "" {
		t.Fatal("Escape left the comment open")
	}
	tt.Advance(time.Second)
	tt.ClickAt(r.X+5, r.Y+r.H/2)
	tt.Frame()
	tt.Frame()
	if app.docCommentsAt(path).active == "" {
		t.Fatal("highlight in long prose does not open")
	}
	if _, ok := tt.Find("查看评论"); !ok {
		t.Fatal("no pin in long prose")
	}
}

func TestDocCommentFollowsEdits(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	comment(t, app, tt, retryPara, 5, 9, "为什么？")
	buf := app.tabs[path].doc.Buffer
	edit := func(text string) {
		buf.Set(text)
		tt.Frame()
		tt.Frame()
	}
	edit("前言\n\n" + strings.Replace(retryDoc, "三次", "五次", 1))
	dc := app.docCommentsAt(path)
	if got := dc.located[0]; buf.String()[got.start:got.end] != "重试五次" || !tt.HasText("原文已改动") {
		t.Fatalf("comment at %q: %q", buf.String()[got.start:got.end], tt.Texts())
	}
	edit("全部重写\n")
	chatClick(t, tt, "显示评论")
	if !tt.HasText("为什么？") || !tt.HasText("原文已改动") {
		t.Fatalf("lost comment disappeared: %q", tt.Texts())
	}
	edit(retryDoc)
	if tt.HasText("原文已改动") {
		t.Fatal("restored text is still reported as changed")
	}
}

func TestDocCommentCorruptStore(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	if _, err := app.docCommentStore().Update(path, func(f *doccomment.File) {
		f.Threads = append(f.Threads, doccomment.Thread{ID: "t"})
	}); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(app.cfgPath), "doc_comments", "*.json"))
	if len(files) != 1 {
		t.Fatalf("comments stored in %q", files)
	}
	if err := os.WriteFile(files[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	tt := commentTester(app, 1100, 700)
	dragText(t, app, tt, findText(t, tt, retryPara), retryPara, 5, 9)
	if _, ok := tt.Find("评论"); ok {
		t.Fatal("offered to comment over a damaged file")
	}
	chatClick(t, tt, "显示评论")
	if !tt.HasText("无法读取评论") {
		t.Fatalf("damage not reported: %q", tt.Texts())
	}
	if raw, _ := os.ReadFile(files[0]); string(raw) != "{" {
		t.Fatalf("damaged file overwritten: %q", raw)
	}
}

func TestDocCommentSaveFailureKeepsDraft(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a folder that can't be written")
	}
	dir := filepath.Join(filepath.Dir(app.cfgPath), "doc_comments")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	comment(t, app, tt, retryPara, 5, 9, "别丢了我")
	if draft := app.docCommentsAt(path).draft; draft == nil || draft.box.text != "别丢了我" {
		t.Fatalf("failed save dropped the text: %+v", draft)
	}
}

func TestDocCommentRename(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	at := strings.Index(retryDoc, "三次")
	if _, err := app.addDocComment(path, commentRange{start: at, end: at + 6}, "三次", commentMessage{text: "为什么？"}); err != nil {
		t.Fatal(err)
	}
	moved, err := app.renameTreeEntry("retry.md", "backoff.md", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(storedThreads(t, app, moved)) != 1 || len(storedThreads(t, app, path)) != 0 {
		t.Fatal("comments did not follow the file")
	}
	tt := commentTester(app, 1100, 700)
	tt.Frame()
	chatClick(t, tt, "查看评论")
	if !tt.HasText("为什么？") {
		t.Fatalf("comment not shown after renaming: %q", tt.Texts())
	}
}

func TestDocCommentNarrowPreview(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 480, 700)
	before := findText(t, tt, retryPara)
	app.docCommentsAt(path).open = true
	tt.Frame()
	tt.Frame()
	if after := findText(t, tt, retryPara); after.W != before.W {
		t.Fatalf("the list squeezed the document from %v to %v", before.W, after.W)
	}
	if r := findText(t, tt, "文档评论"); r.X < 0 || r.X+r.W > 480 {
		t.Fatalf("list outside the preview: %v", r)
	}
}

// Without comments the preview must look as it did, repeated rows or not.
func TestMarkdownPreviewWithoutCommentsUnchanged(t *testing.T) {
	p := theme.Resolve(theme.Dark, true)
	for name, text := range map[string]string{
		"plain":  "# 标题\n\n一段文字\n\n- 一\n- 二\n",
		"repeat": commentFixture + "\n> [!NOTE]\n> 无\n\n1. 无\n   - 无\n2. 无\n\n***\n\n| 列 | 列 |\n|:-:|--:|\n| 无 | 无 |\n",
	} {
		app := chatTestApp(t)
		path := openComments(t, app, name+".md", text)
		draw := func(view func(c *ui.Context)) *image.RGBA {
			tt := ui.NewTester(func(c *ui.Context) {
				c.SetTheme(p.BuildUITheme())
				ui.Column(c).Fill().Children(func() { view(c) })
			}, 900, 1400)
			tt.Frame()
			tt.Frame()
			return tt.Image()
		}
		got := draw(func(c *ui.Context) { app.markdownPreviewView(c, p, text, path) })
		opts := app.mediaState().mdOpts
		if repeats := name == "repeat"; (opts.Block != nil) != repeats || opts.ShareSelection {
			t.Errorf("%s: block hook %v, shared selection %v", name, opts.Block != nil, opts.ShareSelection)
		}
		opts.Block = nil
		want := draw(func(c *ui.Context) { // the preview before it had comments
			ui.Scroll(c).Grow(1).MinWidth(0).MinHeight(0).Clip().FillWidth().Children(func() {
				ui.Row(c).FillWidth().Justify(ui.Center).Padding(22, 28).Children(func() {
					ui.Column(c).Grow(1).MaxWidth(780).MinWidth(0).Children(func() {
						markdown.View(c, text, opts).FillWidth()
					})
				})
			})
		})
		if !app.cfg.MarkdownMaxWidth || !bytes.Equal(got.Pix, want.Pix) {
			t.Errorf("%s: the preview looks different", name)
		}
	}
}

func TestDocCommentErrorsAreReturned(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	if err := app.replyDocComment(path, "missing", commentMessage{text: "你好"}); !errors.Is(err, errNoComment) {
		t.Fatalf("reply to a deleted comment: %v", err)
	}
	if err := app.setDocCommentResolved(path, "missing", true); !errors.Is(err, errNoComment) {
		t.Fatalf("resolve a deleted comment: %v", err)
	}
}

// A diagram shows no text to select, so it has a button of its own.
func TestDocCommentDiagram(t *testing.T) {
	app := chatTestApp(t)
	text := "# 流程\n\n```mermaid\nflowchart LR\n  A[开始] --> B[结束]\n```\n\n一段文字\n"
	path := openComments(t, app, "flow.md", text)
	tt := commentTester(app, 1100, 700)
	// The view renders a marked copy, whose offsets differ.
	if _, err := app.addDocComment(path, commentRange{start: len("# "), end: len("# 流程")}, "流程", commentMessage{text: "标题"}); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	chatClick(t, tt, "评论图表")
	app.docCommentsAt(path).draft.box.text = "少了失败分支"
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	threads := storedThreads(t, app, path)
	if len(threads) != 2 || !threads[1].Anchor.Block || threads[1].Anchor.Quote != "```mermaid\nflowchart LR\n  A[开始] --> B[结束]\n```" || threads[1].Anchor.Display != "图表" {
		t.Fatalf("stored %+v", threads)
	}
	if dc := app.docCommentsAt(path); len(dc.framed) != 1 {
		t.Fatalf("framed %v", dc.framed)
	}
	if _, ok := tt.Find("查看评论"); !ok {
		t.Fatalf("no way back to the comment: %q", tt.Texts())
	}
}

const sectionsDoc = "# 分工\n\n### 模块甲\n\n- 负责人：待定\n- 状态：待定\n\n### 模块乙\n\n- 负责人：待定\n- 状态：待定\n"

func TestDocCommentStaysInItsSection(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "owners.md", sectionsDoc)
	tt := commentTester(app, 1100, 700)
	at := strings.Index(sectionsDoc, "待定")
	if _, err := app.addDocComment(path, commentRange{start: at, end: at + len("待定")}, "待定", commentMessage{text: "填一下"}); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	edited := strings.Replace(sectionsDoc, "负责人：待定", "负责人：张三", 1)
	app.tabs[path].doc.Buffer.Set(edited)
	tt.Frame()
	if th := app.docCommentsAt(path).located[0]; th.match != doccomment.Changed || edited[th.start:th.end] != "张三" {
		t.Fatalf("%v on %q", th.match, edited[th.start:th.end])
	}
	app.tabs[path].doc.Buffer.Set(sectionsDoc)
	tt.Frame()
	if th := app.docCommentsAt(path).located[0]; th.match != doccomment.Exact || th.start != at {
		t.Fatalf("after reverting: %v at %d, want %d", th.match, th.start, at)
	}
}

func TestDocCommentDraftFollowsEdits(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	openDraft(t, app, tt, retryPara, 5, 9)
	tt.Type("为什么？")
	tt.Frame()
	buf := app.tabs[path].doc.Buffer
	buf.Set("# 前言\n\n别处先改了这份文档。\n\n" + retryDoc)
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	threads := storedThreads(t, app, path)
	if len(threads) != 1 || threads[0].Anchor.Quote != "重试三次" {
		t.Fatalf("stored %+v", threads)
	}

	// The buffer may be ahead of the preview when the comment is posted.
	at := strings.Index(buf.String(), "写入本地")
	ahead := "再加一段。\n\n" + buf.String()
	buf.Set(ahead)
	if _, err := app.addDocComment(path, commentRange{start: at, end: at + len("写入本地")}, "写入本地", commentMessage{text: "路径？"}); err != nil {
		t.Fatal(err)
	}
	if got := storedThreads(t, app, path)[1].Anchor.Quote; got != "写入本地" {
		t.Fatalf("anchored to %q", got)
	}
}

func TestDocCommentDraftWhoseTextIsGone(t *testing.T) {
	app := chatTestApp(t)
	path := openComments(t, app, "retry.md", retryDoc)
	tt := commentTester(app, 1100, 700)
	openDraft(t, app, tt, retryPara, 5, 9)
	tt.Type("别丢了我")
	tt.Frame()
	app.tabs[path].doc.Buffer.Set("全部重写\n")
	tt.Frame()
	if !tt.HasText("选中的文字已不在文档里") {
		t.Fatalf("no explanation: %q", tt.Texts())
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	dc := app.docCommentsAt(path)
	if len(storedThreads(t, app, path)) != 0 || dc.draft == nil || dc.draft.box.text != "别丢了我" {
		t.Fatalf("draft %+v", dc.draft)
	}
	app.tabs[path].doc.Buffer.Set(retryDoc)
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Frame()
	if threads := storedThreads(t, app, path); len(threads) != 1 || threads[0].Anchor.Quote != "重试三次" {
		t.Fatalf("after undoing: %+v", threads)
	}
}

func TestDocCommentKeepsScrollPosition(t *testing.T) {
	app := chatTestApp(t)
	text := "# 开头\n\n" + strings.Repeat("一段普通的文字\n\n", 60) + retryPara + "\n\n" + strings.Repeat("另一段文字\n\n", 60)
	openComments(t, app, "long.md", text)
	app.cfg.MarkdownMaxWidth = false
	tt := commentTester(app, 1100, 600)
	tt.Scroll(400, 300, 0, findText(t, tt, retryPara).Y-300)
	tt.Frame()
	visible := func(when string) {
		t.Helper()
		tt.Frame()
		if r := findText(t, tt, retryPara); r.Y < 34 || r.Y > 560 {
			t.Fatalf("%s: the commented text went to %v", when, r.Y)
		}
	}
	visible("scrolled")
	comment(t, app, tt, retryPara, 5, 9, "为什么？")
	visible("commented")
	chatClick(t, tt, "显示评论")
	visible("list open")
	chatClick(t, tt, "关闭评论列表")
	visible("list closed")
	chatClick(t, tt, "显示目录")
	visible("outline open")
	chatClick(t, tt, "隐藏目录")
	visible("outline closed")
}

// A pin can only show once its text was drawn, so text scrolled into view has
// to ask for another frame, other pins in view or not.
func TestDocCommentPinsAppearWhileScrolling(t *testing.T) {
	app := chatTestApp(t)
	text := "# 开头\n\n第一处文字在这里\n\n" + strings.Repeat("一段普通的文字\n\n", 14) + "第二处文字在这里\n"
	path := openComments(t, app, "long.md", text)
	for _, quote := range []string{"第一处", "第二处"} {
		at := strings.Index(text, quote)
		if _, err := app.addDocComment(path, commentRange{start: at, end: at + len(quote)}, quote, commentMessage{text: "看"}); err != nil {
			t.Fatal(err)
		}
	}
	asked := 0
	app.testPostUIHook = func(func()) { asked++ }
	tt := commentTester(app, 900, 470)
	pins := func() (n int) {
		for _, s := range tt.Texts() {
			if s == "查看评论" {
				n++
			}
		}
		return n
	}
	for range 5 {
		tt.Frame()
	}
	if pins() != 1 {
		t.Fatalf("%d pins with one comment in view: %q", pins(), tt.Texts())
	}
	for range 40 {
		asked = 0
		tt.Scroll(400, 300, 0, 6)
		if asked > 0 {
			tt.Frame()
			if pins() != 2 {
				t.Fatalf("%d pins after the frame asked for", pins())
			}
			return
		}
	}
	t.Fatalf("the second comment came into view without asking for a frame: %v", findText(t, tt, "第二处文字在这里"))
}
