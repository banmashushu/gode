package ui

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/markdown/parser"

	"gode/internal/theme"
)

// Styling is a reading aid. A pasted log isn't worth parsing on each key.
const maxStyledInput = 64 << 10

// markdownInput shows the Markdown in a text area as it is typed. The text
// itself is never rewritten: the agent receives exactly what the user sees.
type markdownInput struct {
	text   string
	theme  theme.ID
	dark   bool
	ranges []ui.TextRange
	broke  bool // Shift+Enter waits for the caret, which only the build knows
}

func (m *markdownInput) style(ta ui.Element, text *string, p theme.Palette) {
	if m.broke {
		m.broke = false
		caret, end := ta.TextSelection()
		if caret != end {
			ta.ReplaceText(caret, end, "")
		}
		start, end, insert := markdownLineBreak(*text, caret)
		ta.ReplaceText(start, end, insert)
	}
	if m.text != *text || m.theme != p.ID || m.dark != p.Dark {
		m.text, m.theme, m.dark = *text, p.ID, p.Dark
		m.ranges = markdownInputRanges(*text, p)
	}
	ta.TextRanges(m.ranges...)
}

// lineBreak takes Shift+Enter where a list or a quote may continue. Other
// text keeps the input's own newline.
func (m *markdownInput) lineBreak(k ui.TextKey) bool {
	if k.Mods != ui.Shift || k.Key != ui.KeyEnter || !markdownContinues.MatchString(k.Text()) {
		return false
	}
	m.broke = true
	return true
}

var (
	markdownContinues = regexp.MustCompile(`(?m)^[ \t]*(?:> ?|[-*+] |\d{1,3}[.)] )`)
	markdownPrefix    = regexp.MustCompile(`^((?:[ \t]*> ?)*[ \t]*)(?:([-*+])|(\d{1,3})([.)]))?( +)?(\[[ xX]\] )?`)
)

// markdownLineBreak returns the edit that breaks the line at caret, in runes:
// it repeats the marker of a list item or a quote, and removes the marker of
// an item left empty, which ends the list.
func markdownLineBreak(text string, caret int) (start, end int, insert string) {
	at := proseByteOffset(text, caret)
	lineStart := strings.LastIndexByte(text[:at], '\n') + 1
	line := text[lineStart:at]
	plain := func() (int, int, string) { return caret, caret, "\n" }
	if inMarkdownFence(text[:lineStart]) {
		return plain()
	}
	m := markdownPrefix.FindStringSubmatch(line)
	quote, bullet, number, space, task := m[1], m[2], m[3], m[5], m[6]
	item := (bullet != "" || number != "") && space != ""
	if !item && !strings.Contains(quote, ">") {
		return plain()
	}
	prefix := m[0]
	if !item {
		prefix = quote
	}
	if strings.TrimSpace(line[len(prefix):]) == "" {
		rest, _, _ := strings.Cut(text[at:], "\n")
		if strings.TrimSpace(rest) == "" {
			return caret - utf8.RuneCountInString(line), caret, ""
		}
	}
	next := quote
	if item {
		if number != "" {
			n, _ := strconv.Atoi(number)
			bullet = strconv.Itoa(n+1) + m[4]
		}
		next += bullet + space
		if task != "" {
			next += "[ ] "
		}
	}
	return caret, caret, "\n" + next
}

func inMarkdownFence(before string) bool {
	fence := ""
	for line := range strings.Lines(before) {
		line = strings.TrimSpace(line)
		switch {
		case fence != "":
			if strings.HasPrefix(line, fence) && strings.Trim(line, fence[:1]) == "" {
				fence = ""
			}
		case strings.HasPrefix(line, "```"), strings.HasPrefix(line, "~~~"):
			fence = line[:3]
		}
	}
	return fence != ""
}

// markdownInputRanges finds the Markdown in text, in runes. Later ranges win
// where they overlap.
func markdownInputRanges(text string, p theme.Palette) []ui.TextRange {
	if len(text) > maxStyledInput {
		return nil
	}
	body := 0 // the line of a slash command isn't Markdown
	if strings.HasPrefix(text, "/") {
		body = strings.IndexByte(text, '\n') + 1
		if body == 0 {
			return nil
		}
	}
	src := text[body:]
	var out []ui.TextRange
	runes, bytes := utf8.RuneCountInString(text[:body]), 0
	at := func(offset int) int { // offsets mostly grow, so count from the last one
		if offset < bytes {
			runes, bytes = utf8.RuneCountInString(text[:body]), 0
		}
		runes += utf8.RuneCountInString(src[bytes:offset])
		bytes = offset
		return runes
	}
	add := func(start, end int, color ui.Color, weight int) {
		if start < end {
			out = append(out, ui.TextRange{Start: at(start), End: at(end), Color: color, Weight: weight})
		}
	}
	d := parser.Parse(src)
	for i := range d.Len() {
		b := d.Block(i)
		switch b.Kind {
		case parser.Heading:
			if src[b.Start] == '#' { // "text\n-" is on its way to a list
				add(b.Start, b.End, p.Accent, 700)
			}
		case parser.CodeBlock:
			if b.Fenced {
				add(b.Start, b.End, p.SynString, 0)
			}
			continue
		case parser.Quote:
			for line, start := range markdownLines(src[b.Start:b.End]) {
				if quote := strings.IndexByte(line, '>'); quote >= 0 && strings.TrimSpace(line[:quote]) == "" {
					marker := quote + 1
					if strings.HasPrefix(line[marker:], " ") {
						marker++
					}
					add(b.Start+start+quote, b.Start+start+marker, p.TextMuted, 0)
				}
			}
		case parser.Item:
			end := b.End
			if i+1 < b.Next {
				end = d.Block(i + 1).Start
			}
			add(b.Start, end, p.TextMuted, 0)
		}
		for _, in := range d.Inlines(i) {
			switch in.Kind {
			case parser.Strong:
				add(in.Start, in.End, ui.Color{}, 700)
			case parser.Code:
				add(in.Start, in.End, p.SynString, 0)
			case parser.Link:
				add(in.Start, in.End, p.Accent, 0)
			}
		}
	}
	return out
}

// markdownLines yields each line of s and where it starts.
func markdownLines(s string) func(func(string, int) bool) {
	return func(yield func(string, int) bool) {
		start := 0
		for line := range strings.Lines(s) {
			if !yield(line, start) {
				return
			}
			start += len(line)
		}
	}
}

// hardenSoftBreaks keeps the lines of a message as they were typed. Markdown
// would otherwise join them into one paragraph.
func hardenSoftBreaks(src string) string {
	var out strings.Builder
	d, last := parser.Parse(src), 0
	for i := range d.Len() {
		for _, in := range d.Inlines(i) {
			if in.Kind == parser.SoftBreak && in.Start >= last {
				out.WriteString(src[last:in.Start])
				out.WriteString("  ")
				last = in.Start
			}
		}
	}
	return out.String() + src[last:]
}

type sentMarkdown struct{ text, shown string }

// messageMarkdown shows what the user wrote in a chat or a comment.
func messageMarkdown(c *ui.Context, key, text string, opts *markdown.Options) ui.Element {
	box := ui.Column(c.Key(key)).MinWidth(0)
	m := ui.Local(box, "source", func() sentMarkdown { return sentMarkdown{} })
	if m.text != text {
		m.text, m.shown = text, hardenSoftBreaks(text)
	}
	box.Children(func() { markdown.View(c, m.shown, opts) })
	return box
}
