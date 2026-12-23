package ui

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/markdown/parser"

	"gode/internal/config"
	"gode/internal/doccomment"
)

// Comments on Markdown documents. They show in the preview, beside the text
// they are about, and never touch the document itself.
type docCommentState struct {
	store   *doccomment.Store
	docs    map[string]*docComments
	shown   string // the document last previewed
	options commentMarkdown
}

// docComments is what the preview of one document knows of its comments.
type docComments struct {
	path  string
	file  doccomment.File
	err   error // its comments can't be read, so none may be written
	moved bool  // anchors followed edits since they were stored

	// Of the text shown.
	text    string
	ext     parser.Extensions
	stale   bool
	src     *commentSource // nil for long prose, whose view knows its source
	prose   *markdownProse
	located []locatedThread
	ranges  []commentRange
	marked  string           // the text to show, "" without highlights
	framed  map[int]bool     // blocks highlighted as a whole
	covered map[int][]string // block → its threads
	starts  map[int]string   // block → the first thread that starts there
	rects   map[int]ui.Rect  // where watched blocks show, in the window

	open         bool // the panel
	showResolved bool
	active       string
	reveal       string // a card to scroll to
	deleting     string
	draft        *commentDraft
	replies      map[string]*commentBox

	selecting bool
	pointer   bool // the selection was made with it
	x, y      float32
	selection string
	pick      *commentPick
}

type locatedThread struct {
	doccomment.Thread
	start, end int
	match      doccomment.Match
}

// commentPick is a selection to comment on, with nil at for text the source
// doesn't hold.
type commentPick struct {
	at      *commentRange
	display string
}

type commentDraft struct {
	at     commentRange
	anchor doccomment.Anchor // moves at along with edits
	lost   bool
	box    commentBox
}

// commentBox is a text box of the panel. Keys come between frames, so it
// notes what they ask for.
type commentBox struct {
	text           string
	style          markdownInput
	handle         ui.Handle
	focus          bool
	submit, cancel bool

	offered []string // agents to pick for the @ being typed
	choice  int
	chosen  string
	refused string // the text when Escape closed the list
	mention string // what the box was filled with, for the agent in the thread
	since   string // the entry it was filled after
	toEnd   bool
}

// unsent reports text the user would miss.
func (b *commentBox) unsent() bool {
	return strings.TrimSpace(b.text) != "" && b.text != b.mention
}

var (
	errNoComment = errors.New("the comment no longer exists")
	errTextGone  = errors.New("the text is no longer in the document")
)

var commentSeq atomic.Uint64

func newCommentID() string {
	return fmt.Sprintf("c-%d-%d", time.Now().UnixNano(), commentSeq.Add(1))
}

func (a *App) docCommentStore() *doccomment.Store {
	if a.docComments.store == nil {
		dir := filepath.Dir(cmp.Or(a.cfgPath, config.DefaultPath()))
		a.docComments.store = doccomment.NewStore(filepath.Join(dir, "doc_comments"))
	}
	return a.docComments.store
}

// docCommentsAt returns the comments of the document at path, read once.
func (a *App) docCommentsAt(path string) *docComments {
	st := &a.docComments
	dc := st.docs[path]
	if dc == nil {
		dc = &docComments{path: path, rects: make(map[int]ui.Rect), replies: make(map[string]*commentBox)}
		if st.docs == nil {
			st.docs = make(map[string]*docComments)
		}
		st.docs[path] = dc
		dc.load(a.docCommentStore())
	}
	return dc
}

func (dc *docComments) load(store *doccomment.Store) {
	dc.file, dc.err = store.Load(dc.path)
	dc.stale = true
}

// previewComments readies the comments of the document a preview shows.
func (a *App) previewComments(path, text string, ext parser.Extensions, prose *markdownProse) *docComments {
	if !isMarkdownFile(path) || isMermaidFile(path) {
		return nil
	}
	st := &a.docComments
	dc := a.docCommentsAt(path)
	if st.shown != path {
		if st.shown != "" {
			a.flushDocComments(st.shown)
			dc.load(a.docCommentStore()) // another window may have added some
		}
		st.shown = path
	}
	a.syncDocCommentReplies()
	a.settleDocComments(dc)
	dc.sync(text, ext, prose)
	return dc
}

func (dc *docComments) sync(text string, ext parser.Extensions, prose *markdownProse) {
	edited := dc.text != text || dc.ext != ext || dc.prose != prose || dc.src == nil && prose == nil
	if !edited && !dc.stale {
		return
	}
	edit, search := doccomment.NewEdit(dc.text, text), doccomment.NewEdit("", text)
	known := make(map[string]bool) // threads whose place in the old text is certain
	for _, th := range dc.located {
		known[th.ID] = th.match != doccomment.Lost
	}
	follow := func(a doccomment.Anchor, known bool) (doccomment.Anchor, int, int, doccomment.Match) {
		if known {
			return a.Follow(edit)
		}
		return a.Follow(search)
	}
	if edited {
		dc.text, dc.ext, dc.prose, dc.src = text, ext, prose, nil
		if prose == nil {
			dc.src = newCommentSource(text, ext)
		}
		dc.selection, dc.pick = "", nil
		clear(dc.rects)
	}
	dc.stale = false

	if d := dc.draft; d != nil && edited {
		next, start, end, match := follow(d.anchor, !d.lost)
		if d.lost = match == doccomment.Lost; !d.lost {
			d.anchor, d.at.start, d.at.end = next, start, end
		}
	}
	dc.located = dc.located[:0]
	for i := range dc.file.Threads {
		th := &dc.file.Threads[i]
		next, start, end, match := follow(th.Anchor, known[th.ID])
		dc.moved = dc.moved || next != th.Anchor
		th.Anchor = next
		dc.located = append(dc.located, locatedThread{*th, start, end, match})
	}
	slices.SortStableFunc(dc.located, func(a, b locatedThread) int {
		if lost := a.match == doccomment.Lost; lost != (b.match == doccomment.Lost) {
			if lost {
				return 1
			}
			return -1
		}
		return a.start - b.start
	})
	dc.highlight()
}

func (dc *docComments) highlight() {
	dc.ranges, dc.marked, dc.framed = nil, "", nil
	dc.covered, dc.starts = make(map[int][]string), make(map[int]string)
	for _, th := range dc.located {
		if th.Resolved || th.match == doccomment.Lost {
			continue
		}
		dc.ranges = append(dc.ranges, commentRange{start: th.start, end: th.end, block: th.Anchor.Block})
		for i, block := range dc.blocksIn(th.start, th.end) {
			if i == 0 && dc.starts[block] == "" {
				dc.starts[block] = th.ID
			}
			dc.covered[block] = append(dc.covered[block], th.ID)
		}
	}
	if dc.draft != nil && !dc.draft.lost {
		dc.ranges = append(dc.ranges, dc.draft.at)
	}
	if dc.src != nil && len(dc.ranges) > 0 {
		dc.marked, dc.framed = dc.src.mark(dc.ranges)
	}
	dc.ranges = mergeRanges(dc.ranges)
}

// blocksIn returns the blocks the view shows of a range, in order.
func (dc *docComments) blocksIn(start, end int) (out []int) {
	if dc.prose != nil {
		for i := dc.prose.blockAt(start); i < len(dc.prose.blocks) && dc.prose.blocks[i].start < end; i++ {
			out = append(out, i)
		}
		return out
	}
	d := dc.src.doc
	for i := 1; i < d.Len(); i++ {
		b := d.Block(i)
		if b.Start >= end {
			break
		}
		if start >= b.End || b.Kind != parser.Paragraph && b.Kind != parser.Heading && !dc.src.framedKind(i) {
			continue
		}
		if block := dc.src.viewBlock(i); !slices.Contains(out, block) {
			out = append(out, block)
		}
	}
	return out
}

func (p *markdownProse) blockAt(offset int) int {
	i, found := slices.BinarySearchFunc(p.blocks, offset, func(b proseBlock, offset int) int { return b.start - offset })
	if !found {
		i--
	}
	return max(0, i)
}

const commentAnchor = "gode-comment-"

// commentAnchorBlock returns the block of an anchor made of commentAnchor, or
// -1.
func commentAnchorBlock(name string) int {
	if n, ok := strings.CutPrefix(name, commentAnchor); ok {
		if i, err := strconv.Atoi(n); err == nil {
			return i
		}
	}
	return -1
}

// anchorBlock lets Options.Anchor scroll to comments, and to headings by
// their own text rather than that with marks.
func (dc *docComments) anchorBlock(_ *parser.Document, name string) int {
	if i := commentAnchorBlock(name); i >= 0 || dc == nil || dc.marked == "" {
		return i
	}
	d := dc.src.doc
	for i := range d.Len() {
		if d.Block(i).Kind == parser.Heading && markdown.Slug(parser.PlainText(d.Inlines(i))) == strings.ToLower(name) {
			return i
		}
	}
	return -1
}

// locate returns where a selection stands in the source.
func (dc *docComments) locate(parts []ui.SelectedText, y float32) *commentRange {
	if dc.prose != nil {
		if start, end, ok := dc.prose.sourceRange(parts); ok && start < end {
			return &commentRange{start: start, end: end}
		}
		return nil
	}
	found := dc.src.locate(parts)
	if len(found) == 0 {
		return nil
	}
	best, distance := 0, math.Inf(1)
	for i, r := range found {
		if d := dc.distance(r, y); d < distance {
			best, distance = i, d
		}
	}
	return &found[best]
}

// distance is how far y, in the window, is from where r shows: in DIPs from
// its blocks, then by its line within a table or code, whose rows are alike.
func (dc *docComments) distance(r commentRange, y float32) float64 {
	blocks := dc.blocksIn(r.start, r.end)
	if len(blocks) == 0 {
		return math.Inf(1)
	}
	top, ok := dc.rects[blocks[0]]
	bottom, ok2 := dc.rects[blocks[len(blocks)-1]]
	if !ok || !ok2 {
		return math.MaxFloat64
	}
	if off := max(top.Y-y, y-bottom.Y-bottom.H, 0); off > 0 {
		return float64(off)
	}
	if !r.block || top.H <= 0 {
		return 0
	}
	b := dc.src.doc.Block(blocks[0])
	line := func(end int) float64 { return float64(strings.Count(dc.text[b.Start:max(b.Start, end)], "\n")) }
	at := (line(r.start) + .5) / (line(b.End) + 1)
	return math.Abs(at-float64((y-top.Y)/top.H)) / 2 // less than a DIP
}

func (dc *docComments) box(thread string) *commentBox {
	b := dc.replies[thread]
	if b == nil {
		b = &commentBox{}
		dc.replies[thread] = b
	}
	return b
}

// show opens the panel at a thread.
func (dc *docComments) show(thread string) {
	dc.open, dc.active, dc.reveal, dc.deleting = true, thread, thread, ""
}

// updateDocComments stores a change, together with anchors that followed
// edits. The comments shown are then the stored ones, those of other windows
// included.
func (a *App) updateDocComments(path string, fn func(*doccomment.File) error) error {
	dc := a.docCommentsAt(path)
	if dc.err != nil {
		return dc.err
	}
	var failed error
	f, err := a.docCommentStore().Update(path, func(f *doccomment.File) {
		for i := range f.Threads {
			if th := dc.file.Thread(f.Threads[i].ID); th != nil {
				f.Threads[i].Anchor = th.Anchor
				keepReplies(f.Threads[i].Entries, th.Entries)
			}
		}
		if fn != nil {
			failed = fn(f)
		}
	})
	if err != nil {
		return err
	}
	dc.file, dc.moved, dc.stale = f, false, true
	return failed
}

// keepReplies fills in replies that came while they couldn't be stored.
func keepReplies(stored, shown []doccomment.Entry) {
	for i, e := range stored {
		if at := slices.IndexFunc(shown, func(s doccomment.Entry) bool { return s.ID == e.ID && s.Done }); at >= 0 && awaited(e) {
			stored[i] = shown[at]
		}
	}
}

func (a *App) flushDocComments(path string) {
	if dc := a.docComments.docs[path]; dc != nil && dc.moved && dc.err == nil {
		_ = a.updateDocComments(path, nil) // found again by their text otherwise
	}
}

// releaseDocComments forgets a closed document, but not unsent text.
func (a *App) releaseDocComments(path string) {
	a.flushDocComments(path)
	dc := a.docComments.docs[path]
	if dc == nil || dc.draft != nil && dc.draft.box.unsent() {
		return
	}
	for _, b := range dc.replies {
		if b.unsent() {
			return
		}
	}
	delete(a.docComments.docs, path)
}

// addDocComment comments on a range of the text the preview shows, which the
// buffer may be ahead of.
func (a *App) addDocComment(path string, at commentRange, display, text string) (string, error) {
	dc := a.docCommentsAt(path)
	src := dc.text
	if tab := a.tabs[path]; tab != nil && tab.doc != nil {
		src = tab.doc.Buffer.String()
	}
	shown := cmp.Or(dc.text, src)
	if at.start < 0 || at.end > len(shown) || at.start >= at.end {
		return "", errTextGone
	}
	anchor, _, _, match := doccomment.NewAnchor(shown, at.start, at.end, display, at.block).Follow(doccomment.NewEdit(shown, src))
	if match == doccomment.Lost {
		return "", errTextGone
	}
	now := time.Now()
	th := doccomment.Thread{
		ID: newCommentID(), Anchor: anchor, CreatedAt: now,
		Entries: []doccomment.Entry{{ID: newCommentID(), Text: strings.TrimSpace(text), CreatedAt: now}},
	}
	err := a.updateDocComments(path, func(f *doccomment.File) error {
		f.Threads = append(f.Threads, th)
		return nil
	})
	if err == nil {
		a.askDocCommentAgents(path, th.ID, th.Entries[0].Text)
	}
	return th.ID, err
}

// changeDocComment applies fn to one thread.
func (a *App) changeDocComment(path, thread string, fn func(*doccomment.Thread)) error {
	return a.updateDocComments(path, func(f *doccomment.File) error {
		th := f.Thread(thread)
		if th == nil {
			return errNoComment
		}
		fn(th)
		return nil
	})
}

func (a *App) replyDocComment(path, thread, text string) error {
	text = strings.TrimSpace(text)
	err := a.changeDocComment(path, thread, func(th *doccomment.Thread) {
		th.Entries = append(th.Entries, doccomment.Entry{ID: newCommentID(), Text: text, CreatedAt: time.Now()})
	})
	if err == nil {
		a.askDocCommentAgents(path, thread, text)
	}
	return err
}

func (a *App) setDocCommentResolved(path, thread string, on bool) error {
	return a.changeDocComment(path, thread, func(th *doccomment.Thread) { th.Resolved = on })
}

func (a *App) deleteDocComment(path, thread string) error {
	var deleted doccomment.Thread
	err := a.updateDocComments(path, func(f *doccomment.File) error {
		if th := f.Thread(thread); th != nil {
			deleted = *th
		}
		f.Threads = slices.DeleteFunc(f.Threads, func(th doccomment.Thread) bool { return th.ID == thread })
		return nil
	})
	if err == nil {
		delete(a.docCommentsAt(path).replies, thread)
		a.dropDocCommentAgents(deleted)
	}
	return err
}

func (a *App) docCommentFailed(err error) bool {
	if err == nil {
		return false
	}
	detail := err.Error()
	switch {
	case errors.Is(err, errNoComment):
		detail = a.tr("这条评论已被删除。", "This comment was deleted.")
	case errors.Is(err, errTextGone):
		detail = a.tr("选中的文字已不在文档里。", "The selected text is no longer in the document.")
	}
	a.notifyToast(a.tr("评论未保存", "Comment not saved"), detail, "error")
	return true
}

// renameDocComments moves comments along with a renamed file or folder.
func (a *App) renameDocComments(oldAbs, newAbs string, dir bool) {
	st := &a.docComments
	for path := range st.docs {
		if _, ok := remapMovedAbsPath(path, oldAbs, newAbs, dir); ok {
			a.flushDocComments(path)
		}
	}
	err := a.docCommentStore().Remap(func(path string) (string, bool) { return remapMovedAbsPath(path, oldAbs, newAbs, dir) })
	a.docCommentFailed(err)
	moved := make(map[string]*docComments)
	for path, dc := range st.docs {
		if to, ok := remapMovedAbsPath(path, oldAbs, newAbs, dir); ok {
			delete(st.docs, path)
			dc.path, dc.file.Path = to, to
			moved[to] = dc
		}
	}
	for path, dc := range moved {
		st.docs[path] = dc
	}
	if to, ok := remapMovedAbsPath(st.shown, oldAbs, newAbs, dir); ok {
		st.shown = to
	}
}
