package ui

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/markdown/parser"

	"gode/internal/theme"
)

func proseFixture(n int) string {
	var b strings.Builder
	b.WriteString("# 技术记录\n\n")
	for i := range n {
		fmt.Fprintf(&b, "第 %05d 段 — Markdown preview and scrolling.\n\n", i)
	}
	return b.String()
}

func prosePreview(a *App, src *string) *ui.Tester {
	p := theme.Resolve(theme.Dark, true)
	return ui.NewTester(func(c *ui.Context) {
		a.markdownPreviewView(c, p, *src, "notes.md")
	}, 960, 600)
}

func TestMarkdownProseScroll(t *testing.T) {
	t.Parallel()
	src := proseFixture(10000)
	a := &App{}
	a.cfg.MarkdownMaxWidth = true
	tt := prosePreview(a, &src)
	if a.mediaState().mdDoc.prose == nil {
		t.Fatal("plain document did not enter the optimized path")
	}
	tt.Frame()
	for i := range 90 {
		if n := len(tt.Texts()); n > 300 {
			t.Fatalf("scroll event %d built %d text elements for a 600 DIP viewport", i, n)
		}
		if i == 0 && !tt.HasText("第 00000 段") {
			t.Fatal("missing first paragraph")
		}
		var anchor string
		var y float32
		for _, s := range tt.Texts() {
			if r, ok := tt.Find(s); ok && r.Y > 200 && r.Y < 400 && strings.HasPrefix(s, "第 ") {
				anchor, y = s, r.Y
				break
			}
		}
		if anchor == "" {
			t.Fatalf("no visible paragraph at %d", i)
		}
		tt.Scroll(440, 300, 0, 24)
		if r, ok := tt.Find(anchor); !ok || math.Abs(float64(y-r.Y-24)) > 0.1 {
			t.Fatalf("paragraph %q jumped from %.1f to %.1f", anchor, y, r.Y)
		}
	}
	tt.Scroll(440, 300, 0, 1e6)
	tt.Frame()
	if r, ok := tt.Find("第 09999 段 — Markdown preview and scrolling."); !ok || r.Y < 500 || r.Y >= 600 {
		t.Fatalf("last paragraph not visible at the end: %v", r)
	}
}

func TestMarkdownProseCopyAcrossScreens(t *testing.T) {
	t.Parallel()
	src := proseFixture(2000)
	tt := prosePreview(&App{}, &src)
	tt.Frame()
	tt.Scroll(400, 300, 0, 15000)
	tt.Frame()
	tt.ClickAt(65, 300)
	tt.Command("selectAll")
	tt.Scroll(400, 300, 0, 16000)
	tt.Command("copy")
	if got, want := tt.Clipboard(), strings.TrimRight(strings.TrimPrefix(src, "# "), "\n"); got != want {
		t.Fatalf("copied %d of %d bytes as text", len(got), len(want))
	}
	md, err := tt.ClipboardData().Read(transfer.Markdown)
	if err != nil || string(md) != strings.TrimRight(src, "\n") {
		t.Fatalf("incomplete Markdown copy: %d bytes, %v", len(md), err)
	}
	html, err := tt.ClipboardData().Read(transfer.HTML)
	if err != nil || !strings.Contains(string(html), "第 01999 段") || !strings.Contains(string(html), "<h1") {
		t.Fatalf("incomplete HTML copy: %d bytes, %v", len(html), err)
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyC)
	if got := tt.Clipboard(); got != strings.TrimRight(src, "\n") {
		t.Fatalf("copy as Markdown returned %d bytes", len(got))
	}
}

func TestMarkdownProseKeepsPartialSelection(t *testing.T) {
	t.Parallel()
	src := proseFixture(2000)
	tt := prosePreview(&App{}, &src)
	tt.Frame()
	tt.Scroll(400, 300, 0, 12000)
	tt.Frame()
	tt.Press(28, 150)
	tt.Move(440, 450)
	tt.Scroll(400, 300, 0, 7000)
	tt.Move(440, 450)
	tt.Release(440, 450)
	tt.Scroll(400, 300, 0, -10000)
	tt.Frame()
	tt.Command("copy")
	got := tt.Clipboard()
	if strings.Count(got, "\n\n") < 150 || !strings.Contains(src, got) || strings.HasPrefix(got, "技术记录") {
		t.Fatalf("expected one contiguous cross-screen selection, got %d bytes beginning %.60q", len(got), got)
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyC)
	if tt.Clipboard() != got {
		t.Fatal("copy as Markdown dropped offscreen paragraphs")
	}
}

func TestMarkdownProseFallback(t *testing.T) {
	t.Parallel()
	src := proseFixture(1400)
	if indexMarkdownProse(src, parser.Default) == nil {
		t.Fatal("fixture must optimize before appending markup")
	}
	for _, tail := range []string{
		"**bold**", "`a.go:2`", "[link](https://example.org)", "![image](img.jpg)",
		"~~~mermaid\nflowchart LR\nA --> B\n~~~", "- [ ] task", "> quoted", "a | b\n---|---\nx | y",
		"A footnote[^1]\n\n[^1]: More", "[id]: target.md", "a &amp; b", "first\nsecond", "data\n====",
	} {
		if indexMarkdownProse(src+tail, parser.Default) != nil {
			t.Errorf("expected native Markdown semantics for %q", tail)
		}
	}
	if indexMarkdownProse(proseFixture(50), parser.Default) != nil {
		t.Error("short document should use the normal renderer")
	}
}

func TestMarkdownProseBufferChanges(t *testing.T) {
	t.Parallel()
	var d markdownDocument
	buf := editor.NewBuffer(proseFixture(1500))
	d.text(buf)
	if got := d.outline(); len(got) != 1 || got[0].Title != "技术记录" {
		t.Fatal("missing original outline")
	}
	buf.EditRemote(editor.Edit{Start: 0, End: 0, Text: "# Inserted\n\n"})
	d.text(buf)
	if got := d.outline(); len(got) != 2 || got[0].Title != "Inserted" {
		t.Fatal("edit left stale outline")
	}
	other := editor.NewBuffer("# Reopened")
	if got := d.text(other); got != "# Reopened" || d.outline()[0].Title != "Reopened" {
		t.Fatal("buffer replacement left stale Markdown")
	}
}

func TestMarkdownProseJumpToRepeatedHeading(t *testing.T) {
	t.Parallel()
	src := "## 重复\n\n" + proseFixture(1500) + "## 重复\n\n目标段落\n\n" + proseFixture(1500)
	a := &App{}
	tt := prosePreview(a, &src)
	tt.Frame()
	for range 2 {
		opts := a.mediaState().mdOpts
		opts.Anchor = "#重复-1"
		opts.AnchorVersion++
		tt.Frame()
		tt.Frame()
		if r, ok := tt.Find("目标段落"); !ok || r.Y < 0 || r.Y > 580 {
			t.Fatalf("repeated heading missed the second section: %v", r)
		}
		tt.Scroll(400, 300, 0, -1e6)
	}
}

func TestMarkdownProseReflowKeepsReadingPosition(t *testing.T) {
	t.Parallel()
	src := strings.ReplaceAll(proseFixture(2000), "scrolling.", strings.Repeat("scrolling. ", 8)+"end")
	a := &App{}
	tt := prosePreview(a, &src)
	tt.Frame()
	tt.Scroll(400, 300, 0, 24000)
	tt.Frame()
	anchor := ""
	for _, s := range tt.Texts() {
		if r, ok := tt.Find(s); ok && r.H > 0 && r.Y >= 0 && r.Y < 80 {
			anchor = s
			break
		}
	}
	if anchor == "" {
		t.Fatal("no visible anchor")
	}
	for _, size := range []float32{13, 18} {
		a.cfg.FontSize = size
		tt.SetSize(420, 600)
		tt.Frame()
		tt.Frame()
		if r, ok := tt.Find(anchor); !ok || r.Y+r.H <= 0 || r.Y > 350 {
			t.Fatalf("resize or font change lost %q: %v", anchor, r)
		}
	}
}

func TestMarkdownProseMatchesNormalLayout(t *testing.T) {
	t.Parallel()
	// A mix of wrapping text, short rows and headings crosses several page
	// boundaries. Compare the real positions before and after scrolling.
	var doc strings.Builder
	for i := range 1200 {
		if i%70 == 0 {
			fmt.Fprintf(&doc, "## Section %d\n\n", i)
		}
		fmt.Fprintf(&doc, "Paragraph %d %s文字。\n\n", i, strings.Repeat("word ", i%41))
	}
	src := doc.String()
	a := &App{}
	fast := prosePreview(a, &src)
	fast.Frame()
	if a.mediaState().mdDoc.prose == nil {
		t.Fatal("mixed paragraph lengths must use optimized layout")
	}
	p := theme.Resolve(theme.Dark, true)
	opts := &markdown.Options{Theme: buildMarkdownTheme(p, 13.5)}
	normal := ui.NewTester(func(c *ui.Context) {
		ui.Scroll(c).Fill().Clip().Children(func() {
			ui.Column(c).FillWidth().Padding(20, 28).Children(func() {
				markdown.View(c, src, opts).FillWidth()
			})
		})
	}, 960, 600)
	for _, dy := range []float32{0, 2700, 12000, -3100} {
		fast.Scroll(420, 300, 0, dy)
		normal.Scroll(420, 300, 0, dy)
		found := 0
		for _, s := range normal.Texts() {
			w, ok := normal.Find(s)
			if !ok || w.H == 0 || w.Y < 0 || w.Y+w.H > 600 {
				continue
			}
			got, ok := fast.Find(s)
			if !ok || math.Abs(float64(w.Y-got.Y)) > 0.5 || math.Abs(float64(w.H-got.H)) > 0.1 {
				t.Fatalf("after scrolling %v, %.24q at %v, want %v", dy, s, got, w)
			}
			found++
		}
		if found == 0 {
			t.Fatal("no visible text to compare")
		}
	}
}

func TestMarkdownProseSwitchesToRichContentAndBack(t *testing.T) {
	t.Parallel()
	src := proseFixture(1200)
	a := &App{}
	tt := prosePreview(a, &src)
	tt.Frame()
	src = "# 新标题\n\n**重点**\n\n" + src
	tt.Frame()
	if a.mediaState().mdDoc.prose != nil || !tt.HasText("重点") || tt.HasText("**重点**") {
		t.Fatal("formatted edit was rendered as plain text")
	}
	src = proseFixture(1200)
	tt.Frame()
	tt.Frame()
	if tt.HasText("重点") || len(tt.Texts()) > 300 {
		t.Fatal("reverting to plain text left stale content or layout")
	}
}

func TestMarkdownProseSplitUsesLatestSnapshot(t *testing.T) {
	t.Parallel()
	a, dir := newMediaTestApp(t, map[string][]byte{"notes.md": []byte(proseFixture(1200))})
	t.Cleanup(a.closePlugins)
	path := filepath.Join(dir, "notes.md")
	a.openFileTab(path)
	a.mdPreviewMode = 2
	a.mediaState().mdTOCOpen = true
	tt := ui.NewTester(a.view, 1360, 840)
	tt.Frame()
	d := &a.mediaState().mdDoc
	index := d.prose
	tt.Frame()
	if index == nil || d.prose != index || len(d.outline()) != 1 {
		t.Fatal("unchanged split preview lost its document index or outline")
	}
	a.currentTab().doc.Buffer.EditRemote(editor.Edit{Start: 0, End: 0, Text: "## New section\n\n"})
	tt.Frame()
	tt.Frame()
	if d.prose == index || !tt.HasText("New section") || len(d.outline()) != 2 {
		t.Fatal("split preview did not follow the buffer edit")
	}
	a.closeTab(path)
	if d.prose != nil || d.source != "" {
		t.Fatal("closed preview retained the document")
	}
}

func TestMarkdownProseRejectsStaleSelection(t *testing.T) {
	t.Parallel()
	p := indexMarkdownProse(proseFixture(1200), parser.Default)
	parts := []ui.SelectedText{{ID: 1, Text: "stale", Start: 1, End: 3}}
	if text, md := p.selection(parts); text != "" || md != "" {
		t.Fatalf("selection in a replaced document copied %q and %q", text, md)
	}
}
