package ui

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown/parser"
)

// commentRange is a range of a document's source, in bytes. A block range
// covers whole lines of code, a table or the like, which highlight as one.
type commentRange struct {
	start, end int
	block      bool
	spot       int // names the spots that tell where it shows, 0 for none
}

// commentSource maps between a Markdown document and what its preview shows.
// The view tells only the text of the paragraphs selected, so they are found
// by it: spaces aside, as line breaks and indentation show differently.
type commentSource struct {
	src   string
	doc   *parser.Document
	shown string
	chars []shownChar
	at    []int32 // the char at each byte of shown, and len(chars) at its end
	// repeats are the blocks that hold a paragraph shown elsewhere too.
	// Only their place on screen tells which one was selected.
	repeats  map[int]bool
	diagrams map[int]bool // drawn, with no text to select
}

type shownChar struct {
	start, end int32 // in src
	block      int32
	first      bool // begins a paragraph, or a line of code
}

func newCommentSource(src string, ext parser.Extensions) *commentSource {
	if ext == 0 {
		ext = parser.Default
	}
	s := &commentSource{src: src, doc: parser.New(ext)}
	s.doc.Set(src)
	var shown strings.Builder
	b := indexBuilder{s: s, out: &shown, numbers: make(map[string]string)}
	var notes []int
	for i := range s.doc.Len() {
		if n := s.doc.Block(i); n.Kind == parser.FootnoteDefinition {
			if label := parser.NormalizeLabel(n.Label()); b.numbers[label] == "" {
				b.numbers[label] = "[" + strconv.Itoa(len(b.numbers)+1) + "]"
			}
		}
	}
	for i := 0; i < s.doc.Len(); i++ {
		if s.doc.Block(i).Kind == parser.FootnoteDefinition { // shown below the document
			notes = append(notes, i)
			i = s.doc.Block(i).Next - 1
			continue
		}
		b.block(i)
	}
	for _, note := range notes {
		for i := note + 1; i < s.doc.Block(note).Next; i++ {
			b.block(i)
		}
	}
	s.shown = shown.String()
	s.at = append(s.at, int32(len(s.chars)))
	s.findRepeats()
	return s
}

// findRepeats notes the blocks that Options.Block has to look after.
func (s *commentSource) findRepeats() {
	s.repeats, s.diagrams = make(map[int]bool), make(map[int]bool)
	for i := range s.doc.Len() {
		if b := s.doc.Block(i); b.Kind == parser.CodeBlock && b.Language() == "mermaid" {
			s.diagrams[i] = true
		}
	}
	seen := make(map[string]int) // paragraph → its block
	byteAt, start := 0, 0
	for i := range s.chars {
		_, size := utf8.DecodeRuneInString(s.shown[byteAt:])
		byteAt += size
		if i+1 < len(s.chars) && !s.chars[i+1].first {
			continue
		}
		text, block := s.shown[start:byteAt], s.viewBlock(int(s.chars[i].block))
		if other, ok := seen[text]; ok {
			s.repeats[other], s.repeats[block] = true, true
		} else {
			seen[text] = block
		}
		start = byteAt
	}
}

type indexBuilder struct {
	s       *commentSource
	out     *strings.Builder
	i       int
	first   bool
	numbers map[string]string // what a footnote's label shows as
}

func (b *indexBuilder) block(i int) {
	d := b.s.doc
	b.i, b.first = i, true
	switch d.Block(i).Kind {
	case parser.Paragraph, parser.Heading, parser.TableCell:
		b.inlines(d.Inlines(i))
	case parser.CodeBlock, parser.HTMLBlock, parser.MathBlock, parser.Frontmatter:
		for k := range d.LineCount(i) {
			line, start := d.Line(i, k)
			b.first = true
			b.add(line, start, start+len(line))
		}
	}
}

func (b *indexBuilder) inlines(in []parser.Inline) {
	for k := 0; k < len(in); k++ {
		n := &in[k]
		switch n.Kind {
		case parser.Text, parser.Mention, parser.Reference, parser.Math:
			b.add(n.Text, n.Start, n.End)
		case parser.FootnoteRef:
			b.add(b.numbers[parser.NormalizeLabel(n.Text)], n.Start, n.End)
		case parser.Code:
			start := codeContent(b.s.src, n)
			b.add(n.Text, start, start+len(n.Text))
		case parser.Image:
			alt := parser.PlainText(in[k+1 : n.Next])
			if alt == "" {
				alt = "image"
			}
			b.add("["+alt+"]", n.Start, n.End)
			k = n.Next - 1
		case parser.HTML:
			if !shownAsFormat(n.Text) {
				b.add(n.Text, n.Start, n.End)
			}
		}
	}
}

// add notes text, shown for src[start:end], letter by letter. What it can't
// line up, as math, stands for the whole range.
func (b *indexBuilder) add(text string, start, end int) {
	s := b.s
	at, aligned := start, end <= len(s.src)
	for _, r := range text {
		c := shownChar{int32(start), int32(end), int32(b.i), b.first}
		if aligned {
			n := shownBytes(s.src[at:end], r)
			if aligned = n > 0; aligned {
				c.start, c.end = int32(at), int32(at+n)
				at += n
			}
		}
		if unicode.IsSpace(r) {
			continue
		}
		for range utf8.RuneLen(r) {
			s.at = append(s.at, int32(len(s.chars)))
		}
		b.out.WriteRune(r)
		s.chars = append(s.chars, c)
		b.first = false
	}
}

// shownBytes returns how many bytes at the start of src show as r: more than
// its own for an escape or an entity, 0 for something else.
func shownBytes(src string, r rune) int {
	q, size := utf8.DecodeRuneInString(src)
	if q == '\\' && size < len(src) {
		if next, n := utf8.DecodeRuneInString(src[size:]); next == r && next < utf8.RuneSelf && !unicode.IsLetter(next) && !unicode.IsDigit(next) {
			return size + n
		}
	}
	if q == '&' {
		if n, text := parser.Entity(src); n > 0 && text == string(r) {
			return n
		}
	}
	if q == r && size > 0 {
		return size
	}
	return 0
}

// codeContent returns where the text of a code span starts in src.
func codeContent(src string, n *parser.Inline) int {
	at := n.Start
	for at < n.End && src[at] == '`' {
		at++
	}
	if i := strings.Index(src[at:n.End], n.Text); i >= 0 {
		return at + i
	}
	return at
}

// shownAsFormat reports the tags the view applies rather than shows.
func shownAsFormat(tag string) bool {
	name := strings.ToLower(strings.Trim(tag, "<>/ \t\n"))
	name, _, _ = strings.Cut(name, " ")
	switch name {
	case "br", "b", "strong", "i", "em", "u", "ins", "s", "del", "strike", "code", "kbd", "samp", "mark", "sub", "sup", "small":
		return true
	}
	return false
}

// objectMark stands in shown text for the objects within it.
const objectMark = '\uFFFC'

func withoutMarks(s string) string { return strings.ReplaceAll(s, string(objectMark), "") }

func withoutSpaces(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == objectMark {
			return -1
		}
		return r
	}, s)
}

// place is a run of chars.
type place struct{ from, to int }

// find returns where text, without its spaces, shows as whole paragraphs, or
// else anywhere.
func (s *commentSource) find(text string) (whole []place) {
	if text == "" {
		return nil
	}
	var partial []place
	for from := 0; ; {
		i := strings.Index(s.shown[from:], text)
		if i < 0 {
			break
		}
		i += from
		p := place{int(s.at[i]), int(s.at[i+len(text)])}
		if s.chars[p.from].first && (p.to == len(s.chars) || s.chars[p.to].first) {
			whole = append(whole, p)
		} else {
			partial = append(partial, p)
		}
		_, size := utf8.DecodeRuneInString(s.shown[i:])
		from = i + size
	}
	if whole != nil {
		return whole
	}
	return partial
}

// selected narrows the place of the paragraphs of parts to their selection.
func (s *commentSource) selected(parts []ui.SelectedText) []place {
	parts = slices.Clone(parts)
	parts = slices.DeleteFunc(parts, func(p ui.SelectedText) bool { return withoutSpaces(p.Text) == "" })
	if len(parts) == 0 {
		return nil
	}
	join := func() string {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(withoutSpaces(p.Text))
		}
		return b.String()
	}
	found := s.find(join())
	if found == nil {
		// Leave out what the view adds, as the title of an alert.
		parts = slices.DeleteFunc(parts, func(p ui.SelectedText) bool { return s.find(withoutSpaces(p.Text)) == nil })
		if len(parts) == 0 {
			return nil
		}
		found = s.find(join())
	}
	first, last := parts[0], parts[len(parts)-1]
	if found == nil {
		// Something between them shows otherwise: take the closest pair.
		ends := s.find(withoutSpaces(last.Text))
		for _, a := range s.find(withoutSpaces(first.Text)) {
			for _, z := range ends {
				if p := (place{a.from, z.to}); z.from >= a.to && (found == nil || p.to-p.from < found[0].to-found[0].from) {
					found = []place{p}
				}
			}
		}
	}
	skip := utf8.RuneCountInString(withoutSpaces(string([]rune(first.Text)[:first.Start])))
	tail := utf8.RuneCountInString(withoutSpaces(string([]rune(last.Text)[last.End:])))
	var out []place
	for _, p := range found {
		if p.from, p.to = p.from+skip, p.to-tail; p.from < p.to {
			out = append(out, p)
		}
	}
	return out
}

// locate returns the places of the source that a selection may stand for, in
// order: several when the same paragraphs show more than once.
func (s *commentSource) locate(parts []ui.SelectedText) []commentRange {
	var out []commentRange
	for _, p := range s.selected(parts) {
		out = append(out, s.rangeOf(p))
	}
	return slices.Compact(out)
}

func (s *commentSource) rangeOf(p place) commentRange {
	r := commentRange{start: int(s.chars[p.from].start), end: int(s.chars[p.to-1].end)}
	if r.end < r.start { // footnotes show out of order
		r.end = int(s.chars[p.from].end)
	}
	r.block = true
	for _, c := range s.chars[p.from:p.to] {
		if !s.framedKind(int(c.block)) {
			r.block = false
			break
		}
	}
	if r.block {
		r.start = strings.LastIndexByte(s.src[:r.start], '\n') + 1
		if n := strings.IndexByte(s.src[r.end:], '\n'); n >= 0 {
			r.end += n
		} else {
			r.end = len(s.src)
		}
	}
	return r
}

// framedKind reports the blocks whose text can't be marked in place.
func (s *commentSource) framedKind(i int) bool {
	switch s.doc.Block(i).Kind {
	case parser.CodeBlock, parser.HTMLBlock, parser.MathBlock, parser.Frontmatter, parser.TableCell, parser.TableRow, parser.Table:
		return true
	}
	return false
}

// viewBlock returns the block the view builds on its own that holds i.
func (s *commentSource) viewBlock(i int) int {
	for {
		switch s.doc.Block(i).Kind {
		case parser.TableCell, parser.TableRow, parser.Item:
			i = s.doc.Block(i).Parent
		default:
			return i
		}
	}
}

// blockAt returns the innermost block at offset that Options.Block is asked
// about, or 0.
func (s *commentSource) blockAt(offset int) int {
	at := 0
	for i := 1; i < s.doc.Len(); i++ {
		b := s.doc.Block(i)
		if b.Start > offset {
			break
		}
		if offset < b.End || offset == b.Start {
			at = i
		}
	}
	return s.viewBlock(at)
}

const markOpen, markClose = "<mark >", "</mark >" // told apart from a document's own by the space

// spotMark starts the math that stands for a spot: s or e, for the start or
// the end, and the number of its range. The view makes it an object of no
// width, which knows where it is drawn.
const spotMark = "gode:"

func spotText(name string) string { return `\(` + spotMark + name + `\)` }

// mark returns the source with ranges highlighted and their spots, for the
// view alone, and the blocks to frame instead, where marks have no place.
func (s *commentSource) mark(ranges []commentRange) (marked string, framed map[int]bool) {
	framed = make(map[int]bool)
	merged := mergeRanges(ranges)
	for range 2 {
		marked = s.insertMarks(merged, ranges, framed)
		if marked == s.src {
			return marked, framed
		}
		d := parser.New(s.doc.Extensions())
		d.Set(marked)
		if d.Len() != s.doc.Len() {
			break
		}
		same := true
		for i := range d.Len() {
			if inlineShape(s.doc.Inlines(i)) != inlineShape(d.Inlines(i)) {
				same, framed[i] = false, true
			}
		}
		if same {
			return marked, framed
		}
	}
	for i := 1; i < s.doc.Len(); i++ {
		b := s.doc.Block(i)
		if (b.Kind == parser.Paragraph || b.Kind == parser.Heading) && overlaps(merged, b.Start, b.End) {
			framed[i] = true
		}
	}
	return s.src, framed
}

func mergeRanges(ranges []commentRange) []commentRange {
	ranges = slices.Clone(ranges)
	slices.SortFunc(ranges, func(a, b commentRange) int { return a.start - b.start })
	var out []commentRange
	for _, r := range ranges {
		if n := len(out); n > 0 && r.start <= out[n-1].end {
			out[n-1].end = max(out[n-1].end, r.end)
		} else {
			out = append(out, r)
		}
	}
	return out
}

func overlaps(ranges []commentRange, start, end int) bool {
	return slices.ContainsFunc(ranges, func(r commentRange) bool { return r.start < end && start < r.end })
}

// insertion is text to add at an offset. Where several meet, marks close
// before spots, and spots come before marks open.
type insertion struct {
	at, order int
	text      string
}

func (s *commentSource) insertMarks(merged, ranges []commentRange, framed map[int]bool) string {
	var add []insertion
	first, last := make(map[int]int), make(map[int]int) // spot → where it starts and ends
	for i := 1; i < s.doc.Len(); i++ {
		b := s.doc.Block(i)
		if !overlaps(merged, b.Start, b.End) {
			continue
		}
		if s.framedKind(i) {
			framed[s.viewBlock(i)] = true
			continue
		}
		if b.Kind != parser.Paragraph && b.Kind != parser.Heading || framed[i] {
			continue
		}
		in := s.doc.Inlines(i)
		runs := s.markRuns(in, merged)
		if len(runs) == 0 {
			framed[i] = true
			continue
		}
		for _, r := range runs {
			add = append(add, insertion{r.start, 3, markOpen}, insertion{r.end, 0, markClose})
		}
		for _, r := range ranges {
			if r.spot == 0 || r.start >= b.End || b.Start >= r.end {
				continue
			}
			if own := s.markRuns(in, []commentRange{r}); len(own) > 0 {
				if _, ok := first[r.spot]; !ok {
					first[r.spot] = own[0].start
				}
				last[r.spot] = own[len(own)-1].end
			}
		}
	}
	for spot, at := range first {
		n := strconv.Itoa(spot)
		add = append(add, insertion{at, 2, spotText("s" + n)}, insertion{last[spot], 1, spotText("e" + n)})
	}
	slices.SortFunc(add, func(a, b insertion) int {
		return cmp.Or(a.at-b.at, a.order-b.order, strings.Compare(a.text, b.text))
	})
	var out strings.Builder
	at := 0
	for _, i := range add {
		out.WriteString(s.src[at:i.at])
		out.WriteString(i.text)
		at = i.at
	}
	return out.String() + s.src[at:]
}

// markRuns returns the parts of a paragraph to mark. Emphasis, code and links
// are marked as a whole, as a tag between their delimiters could undo them.
func (s *commentSource) markRuns(in []parser.Inline, ranges []commentRange) (runs []commentRange) {
	open := false // whether the last run may go on
	for k := 0; k < len(in); k = in[k].Next {
		n := &in[k]
		if n.Kind == parser.SoftBreak || n.Kind == parser.LineBreak {
			continue
		}
		if n.Kind == parser.Image || n.Kind == parser.HTML || n.Auto || !overlaps(ranges, n.Start, n.End) {
			open = false
			continue
		}
		spans := []commentRange{{start: n.Start, end: n.End}}
		if n.Kind == parser.Text {
			spans = spans[:0]
			for _, r := range ranges {
				if a, z := max(r.start, n.Start), min(r.end, n.End); a < z {
					spans = append(spans, commentRange{start: a, end: z})
				}
			}
		}
		for _, r := range spans {
			if text := s.src[r.start:r.end]; n.Kind == parser.Text {
				r.end -= len(text) - len(strings.TrimRight(text, " \t"))
				if !open || r.start != n.Start {
					r.start += len(text) - len(strings.TrimLeft(text, " \t"))
				}
				if r.start >= r.end {
					open = false
					continue
				}
			}
			if open && len(runs) > 0 && r.start == n.Start {
				runs[len(runs)-1].end = r.end
			} else {
				runs = append(runs, r)
			}
			open = r.end == n.End
		}
	}
	return runs
}

// inlineShape is what a paragraph shows, marks aside.
func inlineShape(in []parser.Inline) string {
	var b strings.Builder
	text := false
	for i := range in {
		n := &in[i]
		if n.Kind == parser.HTML && (n.Text == markOpen || n.Text == markClose) || n.Kind == parser.Math && strings.HasPrefix(n.Text, spotMark) {
			continue
		}
		if n.Kind != parser.Text || !text {
			b.WriteString("\x00" + strconv.Itoa(int(n.Kind)) + ":" + n.Dest + "\x00")
		}
		b.WriteString(n.Text)
		text = n.Kind == parser.Text
	}
	return b.String()
}

// copy returns a selection as text and as Markdown, from the source itself
// rather than from the marked one the view shows.
func (s *commentSource) copy(parts []ui.SelectedText) (text, md string) {
	if len(parts) == 0 {
		return "", s.src
	}
	places := s.selected(parts)
	if len(places) == 0 {
		var lines []string
		for _, p := range parts {
			lines = append(lines, withoutMarks(string([]rune(p.Text)[p.Start:p.End])))
		}
		text = strings.Join(lines, "\n")
		return text, text
	}
	p := places[0]
	var out strings.Builder
	at, prev := p.from, -1
	for _, part := range parts {
		piece := withoutMarks(string([]rune(part.Text)[part.Start:part.End]))
		if piece == "" {
			continue
		}
		block := int(s.chars[min(at, p.to-1)].block)
		if prev >= 0 {
			out.WriteString(s.separator(prev, block))
		}
		out.WriteString(piece)
		prev = block
		at += utf8.RuneCountInString(withoutSpaces(piece))
	}
	r := s.rangeOf(p)
	first, last := s.chars[p.from], s.chars[p.to-1]
	if r.block && s.doc.Block(int(first.block)).Kind != parser.TableCell {
		return out.String(), s.src[first.start:last.end]
	}
	if r.block {
		return out.String(), s.src[r.start:r.end]
	}
	prefix, _ := s.cutSyntax(int(first.block), r.start)
	_, suffix := s.cutSyntax(int(last.block), r.end)
	if first.first && prefix == "" && (first.block != last.block || s.doc.Block(int(first.block)).Kind == parser.Heading) {
		// The marker of the first line belongs to a selection from its start.
		r.start = strings.LastIndexByte(s.src[:r.start], '\n') + 1
	}
	return out.String(), prefix + s.src[r.start:r.end] + suffix
}

func (s *commentSource) separator(a, b int) string {
	d := s.doc
	if a == b {
		return "\n" // lines of code
	}
	pa, pb := d.Block(a).Parent, d.Block(b).Parent
	if d.Block(a).Kind == parser.TableCell && d.Block(b).Kind == parser.TableCell {
		if pa == pb {
			return "\t"
		}
		if d.Block(pa).Parent == d.Block(pb).Parent {
			return "\n"
		}
	}
	if d.Block(pa).Kind == parser.Item && d.Block(pb).Kind == parser.Item && d.Block(d.Block(pa).Parent).Tight {
		return "\n"
	}
	return "\n\n"
}

// cutSyntax returns the opening and closing syntax of the emphasis, links and
// code of block i that a cut at offset leaves on its other side.
func (s *commentSource) cutSyntax(i, offset int) (open, closing string) {
	in := s.doc.Inlines(i)
	for k := range in {
		n := &in[k]
		if offset < n.Start || offset > n.End {
			continue
		}
		from, to := n.Start, n.End
		switch n.Kind {
		case parser.Strong, parser.Emphasis, parser.Strikethrough, parser.Link:
			if n.Auto || n.Next == k+1 {
				continue
			}
			from = in[k+1].Start
			last := k + 1
			for in[last].Next < n.Next {
				last = in[last].Next
			}
			to = in[last].End
		case parser.Code:
			from = codeContent(s.src, n)
			to = from + len(n.Text)
		default:
			continue
		}
		if from <= offset && offset <= to {
			open += s.src[n.Start:from]
			closing = s.src[to:n.End] + closing
		}
	}
	return open, closing
}
