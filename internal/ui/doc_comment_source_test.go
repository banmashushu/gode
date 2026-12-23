package ui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/markdown/parser"
)

const previewExtensions = parser.Default | parser.ExtFrontmatter

// shownParts returns every paragraph the preview shows, as a selection of the
// whole document holds them.
func shownParts(t *testing.T, src string) []ui.SelectedText {
	t.Helper()
	opts := &markdown.Options{}
	opts.EnableFrontmatter()
	var root ui.Element
	var parts []ui.SelectedText
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Padding(20).Children(func() {
			root = markdown.View(c, src, opts).FillWidth()
			parts = slices.Clone(root.SelectedTexts())
		})
	}, 900, 600)
	tt.Frame()
	x, y := float32(25), float32(25)
	if r, ok := tt.Find("标题 A"); ok { // the fixture starts with a button
		x, y = r.X+5, r.Y+5
	}
	tt.ClickAt(x, y)
	tt.Command("selectAll")
	tt.Frame()
	if len(parts) == 0 {
		t.Fatalf("nothing selected in %q", tt.Texts())
	}
	return parts
}

// selectText narrows parts to the text from the nth from up to the next to.
func selectText(t *testing.T, parts []ui.SelectedText, from string, nth int, to string) []ui.SelectedText {
	t.Helper()
	first := -1
	for i := range parts {
		at := strings.Index(parts[i].Text, from)
		if first < 0 && at >= 0 {
			if nth--; nth > 0 {
				continue
			}
			first = i
			parts[i].Start = len([]rune(parts[i].Text[:at]))
		}
		if first >= 0 {
			after := 0
			if i == first {
				after = at
			}
			if end := strings.Index(parts[i].Text[after:], to); end >= 0 {
				parts[i].End = len([]rune(parts[i].Text[:after+end+len(to)]))
				return parts[first : i+1]
			}
		}
	}
	t.Fatalf("no %q … %q in %+v", from, to, parts)
	return nil
}

const commentFixture = `---
title: 说明
---

# 标题 A

这是**重要**内容，见 ` + "`code_x`" + ` 与 [链接](a.md)，a\_b &amp; c[^1]。
换行后继续。

- 无
- 有
- 无

> 引用一句

` + "```go\nfunc main() {\n\tprintln(1)\n}\n```" + `

| 列一 | 列二 |
|---|---|
| 无 | 1 |
| 二 | <b>2</b> |

最后一段。

[^1]: 脚注内容
`

func TestCommentSourceLocate(t *testing.T) {
	src := newCommentSource(commentFixture, previewExtensions)
	for _, tt := range []struct {
		from string
		nth  int
		to   string
		want []string // ▣ for a place that highlights as a block
	}{
		{"重要", 1, "内", []string{"重要**内"}},
		{"code_x", 1, "code_x", []string{"code_x"}},
		{"链接", 1, "链接", []string{"链接"}},
		{"a_b & c", 1, "c", []string{`a\_b &amp; c`}},
		{"标题 A", 1, "重要", []string{"标题 A\n\n这是**重要"}},
		{"无", 1, "无", []string{"无", "无", "▣| 无 | 1 |"}}, // all hold only this text
		{"无", 1, "有", []string{"无\n- 有"}},
		{"引用", 1, "一句", []string{"引用一句"}},
		{"println", 1, "println", []string{"▣\tprintln(1)"}},
		{"列二", 1, "列二", []string{"▣| 列一 | 列二 |"}},
		{"脚注", 1, "脚注", []string{"脚注"}},
	} {
		parts := selectText(t, shownParts(t, commentFixture), tt.from, tt.nth, tt.to)
		var got []string
		for _, r := range src.locate(parts) {
			text := commentFixture[r.start:r.end]
			if r.block {
				text = "▣" + text
			}
			got = append(got, text)
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%q…%q → %q, want %q", tt.from, tt.to, got, tt.want)
		}
	}
	if got := src.locate([]ui.SelectedText{{Text: "文档里没有", End: 5}}); got != nil {
		t.Errorf("located missing text at %v", got)
	}
	if got := src.locate([]ui.SelectedText{{Text: "最后 一段。", Start: 2, End: 3}}); got != nil {
		t.Errorf("located a space at %v", got)
	}
}

// Every paragraph the preview shows must be found in the source, or a comment
// on it could not be placed.
func TestCommentSourceCoversRealDocuments(t *testing.T) {
	docs, _ := filepath.Glob("../../docs/*.md")
	for _, name := range append(docs, "../../README.md", "../../ARCHITECTURE.md") {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		src := newCommentSource(text, previewExtensions)
		parts := shownParts(t, text)
		missed := 0
		for i := range parts {
			if parts[i].Text == parser.AlertWarning.String() {
				continue // a title the view adds
			}
			if len(src.locate(parts[i:i+1])) == 0 {
				if missed++; missed <= 3 {
					t.Errorf("%s: %q not found", filepath.Base(name), parts[i].Text)
				}
			}
		}
		if got := src.locate(parts); len(got) != 1 {
			t.Errorf("%s: the whole document has %d places", filepath.Base(name), len(got))
		}
	}
}

func markRange(src, text string, block bool) commentRange {
	start := strings.Index(src, text)
	return commentRange{start: start, end: start + len(text), block: block}
}

func TestCommentSourceMark(t *testing.T) {
	const block = "```\ncode\n```"
	for _, tt := range []struct {
		src, sel, want string
		framed         bool
	}{
		{"重试三次后放弃", "三次", "重试<mark >三次</mark >后放弃", false},
		{"这是**重要**内容", "重要**内", "这是<mark >**重要**内</mark >容", false},
		{"这是**重要**内容", "重", "这是<mark >**重要**</mark >内容", false},
		{"见 `foo_bar` 说明", "foo_bar", "见 <mark >`foo_bar`</mark > 说明", false},
		{"## 标题", "标题", "## <mark >标题</mark >", false},
		{"甲\n乙", "甲\n乙", "<mark >甲\n乙</mark >", false},
		{"- 一\n- 二", "一\n- 二", "- <mark >一</mark >\n- <mark >二</mark >", false},
		{"见 https://a.b/c 说明", "https://a.b/c", "见 https://a.b/c 说明", true},
		{"见 https://a.b/c 说明", "见", "<mark >见</mark > https://a.b/c 说明", false},
		{"![图](a.png)", "![图](a.png)", "![图](a.png)", true},
		{block, "code", block, true},
		{"| 列 |\n|-|\n| 无 |\n", "| 无 |", "| 列 |\n|-|\n| 无 |\n", true},
	} {
		s := newCommentSource(tt.src, previewExtensions)
		got, framed := s.mark([]commentRange{markRange(tt.src, tt.sel, tt.framed)})
		if got != tt.want || framed[1] != tt.framed {
			t.Errorf("%q in %q → %q framed %v, want %q", tt.sel, tt.src, got, framed, tt.want)
		}
	}
	// Spots tell where each comment starts and ends, within others too.
	for _, tt := range []struct {
		src  string
		at   []commentRange
		want string
	}{
		{"重试三次后放弃", []commentRange{{start: 6, end: 12, spot: 1}}, `重试\(gode:s1\)<mark >三次</mark >\(gode:e1\)后放弃`},
		{"重试三次后放弃", []commentRange{{start: 0, end: 12, spot: 1}, {start: 6, end: 15, spot: 2}}, `\(gode:s1\)<mark >重试\(gode:s2\)三次\(gode:e1\)后</mark >\(gode:e2\)放弃`},
		{"是**重要**的", []commentRange{{start: 5, end: 8, spot: 3}}, `是\(gode:s3\)<mark >**重要**</mark >\(gode:e3\)的`},
		{"甲\n\n乙", []commentRange{{start: 0, end: 8, spot: 4}}, "\\(gode:s4\\)<mark >甲</mark >\n\n<mark >乙</mark >\\(gode:e4\\)"},
	} {
		if got, _ := newCommentSource(tt.src, previewExtensions).mark(tt.at); got != tt.want {
			t.Errorf("%q → %q, want %q", tt.src, got, tt.want)
		}
	}
	s := newCommentSource("重试三次后放弃", previewExtensions)
	if got, _ := s.mark([]commentRange{markRange(s.src, "重试三次", false), markRange(s.src, "三次后", false)}); got != "<mark >重试三次后</mark >放弃" {
		t.Errorf("overlapping comments → %q", got)
	}
}

// Marks may not change how a document reads.
func TestCommentSourceMarkKeepsDocuments(t *testing.T) {
	docs, _ := filepath.Glob("../../docs/*.md")
	for _, name := range append(docs, "../../README.md", "../../CHANGELOG.md") {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src := newCommentSource(string(raw), previewExtensions)
		var all []commentRange
		for i := range src.doc.Len() {
			if b := src.doc.Block(i); b.Kind == parser.Paragraph || b.Kind == parser.Heading {
				mid := b.Start + (b.End-b.Start)/3
				for mid < b.End && !utf8Start(src.src, mid) {
					mid++
				}
				all = append(all, commentRange{start: mid, end: b.End, spot: len(all) + 1})
			}
		}
		marked, framed := src.mark(all)
		d := parser.New(previewExtensions)
		d.Set(marked)
		if d.Len() != src.doc.Len() {
			t.Fatalf("%s: %d blocks became %d", filepath.Base(name), src.doc.Len(), d.Len())
		}
		for i := range d.Len() {
			if was, is := inlineShape(src.doc.Inlines(i)), inlineShape(d.Inlines(i)); was != is {
				t.Errorf("%s block %d: %q became %q", filepath.Base(name), i, was, is)
			}
		}
		if len(all) > 20 && len(framed) > len(all)/4 {
			t.Errorf("%s: %d of %d paragraphs could only be framed", filepath.Base(name), len(framed), len(all))
		}
	}
}

func utf8Start(s string, i int) bool { return s[i]&0xC0 != 0x80 }

func TestCommentSourceCopy(t *testing.T) {
	s := newCommentSource(commentFixture, previewExtensions)
	for _, tt := range []struct{ from, to, text, md string }{
		{"要", "内", "要内", "**要**内"},
		{"code", "code", "code", "`code`"},
		{"链", "链", "链", "[链](a.md)"},
		{"标题", "这是", "标题 A\n\n这是", "# 标题 A\n\n这是"},
		{"有", "引用", "有\n无\n\n引用", "- 有\n- 无\n\n> 引用"},
		{"列一", "列二", "列一\t列二", "| 列一 | 列二 |"},
		{"func", "println", "func main() {\n\tprintln", "func main() {\n\tprintln"},
	} {
		text, md := s.copy(selectText(t, shownParts(t, commentFixture), tt.from, 1, tt.to))
		if text != tt.text || md != tt.md {
			t.Errorf("%q…%q copies %q and %q, want %q and %q", tt.from, tt.to, text, md, tt.text, tt.md)
		}
	}
}
