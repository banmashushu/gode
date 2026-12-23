package ui

import (
	"cmp"
	"fmt"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/markdown/parser"

	"gode/internal/ai"
	"gode/internal/doccomment"
	"gode/internal/theme"
	"gode/internal/voice"
)

const (
	commentListW = 280
	// A preview narrower than this keeps its width under the list.
	commentBesideW = 620
	commentPopupW  = 330
	commentPinSize = 20
)

// commentMarkdown renders the text of comments, in the size of the AI chat.
type commentMarkdown struct {
	opts  *markdown.Options
	theme theme.ID
	dark  bool
	size  float32
}

func (a *App) commentMarkdownOptions(c *ui.Context, p theme.Palette) *markdown.Options {
	m := &a.docComments.options
	size := a.aiChatFontSize()
	if m.opts == nil {
		services := c.Services()
		m.opts = &markdown.Options{WrapCode: true, OnLink: func(dest string) {
			a.handleMarkdownLink(services, a.previewBaseDir(a.docComments.shown), nil, dest)
		}}
	}
	if m.opts.Theme == nil || m.theme != p.ID || m.dark != p.Dark || m.size != size {
		m.opts.Theme, m.theme, m.dark, m.size = buildMarkdownTheme(p, size), p.ID, p.Dark, size
	}
	return m.opts
}

// docCommentBlock notes where blocks show that a click or a selection may
// have to be told from, frames those that highlight as a whole, and offers to
// comment on diagrams, which have no text to select.
func (a *App) docCommentBlock(p theme.Palette, dc *docComments) func(*ui.Context, *parser.Document, int) bool {
	if dc == nil || dc.src == nil || len(dc.ranges) == 0 && len(dc.src.repeats) == 0 && len(dc.src.diagrams) == 0 {
		return nil
	}
	em := a.mediaState().mdFontSize
	return func(c *ui.Context, d *parser.Document, i int) bool {
		if b := d.Block(i); b.Kind == parser.ThematicBreak {
			// The view's own keeps a margin within the box around a block.
			rule := ui.Box(c).Height(1).Background(p.Border).AlignSelf(ui.Stretch)
			if b.Parent == i-1 {
				rule.Margin(em*.25, 0)
			}
			return true
		}
		threads, framed := dc.covered[i], dc.framed[i]
		diagram := dc.src.diagrams[i] && dc.err == nil
		if len(threads) == 0 && !framed && !dc.src.repeats[i] && !diagram {
			return false
		}
		area := ui.Box(c.Key("comment-area")).Absolute().Fill().PassThrough()
		dc.rects[i] = area.Bounds()
		if framed {
			ui.Box(c.Key("comment-frame")).Absolute().Top(-4).Bottom(-4).Left(-6).Right(-6).PassThrough().Radius(theme.RadiusRow).
				Background(p.Warning.Alpha(.06)).BorderWidth(1).BorderColor(p.Warning.Alpha(.6))
		}
		if !diagram || len(threads) > 0 {
			return false
		}
		label := a.tr("评论图表", "Comment on diagram")
		open := ui.ButtonBase(c.Key("comment-diagram")).Absolute().Top(0).Right(-25).Width(20).Height(20).Center().
			Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Unselectable().Label(label).Tooltip(label)
		if open.Hovered() {
			open.Background(p.Hover)
		}
		open.Children(func() { theme.DrawIcon(c, theme.IconComment, 12, p.TextDim) })
		if open.Clicked() {
			b := dc.src.doc.Block(i) // d holds the marks too
			a.draftDocComment(dc, commentRange{start: b.Start, end: b.End, block: true}, a.tr("图表", "Diagram"))
		}
		return false
	}
}

func (a *App) toggleDocComments(dc *docComments) {
	dc.open = !dc.open
	if dc.open {
		a.mediaState().mdTOCOpen = false
	}
}

// docCommentOverlay floats over the document shown in root: the button to
// comment on a selection, the pins of comments, and the one that is open.
func (a *App) docCommentOverlay(c *ui.Context, p theme.Palette, dc *docComments, root, over ui.Element, viewport ui.Rect, opts *markdown.Options) {
	if dc.err != nil {
		return
	}
	bounds := root.Bounds()
	for name, r := range dc.drawn {
		r.X, r.Y = r.X-bounds.X, r.Y-bounds.Y
		dc.spots[name] = r
	}
	clear(dc.drawn)
	dc.asked = false
	if dc.settle > 0 {
		dc.settle--
		c.AnimationFrame()
	}
	a.docCommentSelection(c, p, dc, root, viewport)
	a.docCommentPins(c, p, dc, bounds)
	a.docCommentPopup(c, p, dc, over, bounds, viewport)
}

// docCommentSelection offers to comment on what is selected in root, opens a
// comment whose text is clicked, and closes the open one for other clicks.
func (a *App) docCommentSelection(c *ui.Context, p theme.Palette, dc *docComments, root ui.Element, viewport ui.Rect) {
	selecting := root.Selecting()
	released := dc.selecting && !selecting
	dc.selecting = selecting
	if selecting {
		dc.selection, dc.pick = "", nil
		return
	}
	bounds := root.Bounds()
	parts := root.SelectedTexts()
	if released {
		dc.x, dc.y, _ = root.PointerPosition()
		dc.pointer = true
		thread := ""
		if len(parts) == 0 {
			thread = dc.threadAt(bounds.X+dc.x, bounds.Y+dc.y)
		}
		if thread != "" {
			dc.show(thread)
		} else {
			a.closeDocComment(dc, false)
		}
	}
	if len(parts) == 0 {
		dc.selection, dc.pointer = "", false
	} else if selection := fmt.Sprint(parts); selection != dc.selection {
		if !dc.pointer { // selected with the keyboard
			dc.x, dc.y = bounds.W-90, max(0, viewport.Y-bounds.Y)
		}
		dc.selection = selection
		dc.pick = &commentPick{at: dc.locate(parts, bounds.Y+dc.y), display: strings.TrimSpace(dc.shownText(parts))}
		if dc.pick.display == "" {
			dc.pick = nil
		}
	}
	if dc.pick == nil {
		return
	}

	pill := ui.Row(c.Key("comment-selection")).Absolute().ZIndex(7).Left(min(max(0, dc.x-20), max(0, bounds.W-70))).Top(dc.y+14).
		Radius(theme.RadiusRow).Shadow(0, 3, 10, 0, ui.RGBA(0, 0, 0, .25)).Unselectable()
	pick := dc.pick
	pill.Children(func() {
		if pick.at == nil {
			ui.Row(c).Height(24).Padding(0, 10).Center().Radius(theme.RadiusRow).Background(p.PopupBg).BorderWidth(1).BorderColor(p.PopupBorder).Children(func() {
				ui.Text(c, a.tr("这段内容暂不支持评论", "This text can't be commented on")).FontSize(11).TextColor(p.TextMuted).SingleLine()
			})
			return
		}
		if wincPillBtn(c, p, "comment", a.tr("评论", "Comment"), true) {
			a.draftDocComment(dc, *pick.at, pick.display)
		}
	})
	if len(parts) == 0 && !pill.Hovered() && !pill.Pressed() {
		dc.pick = nil // the selection is gone, and not for a press on the button
	}
}

func (a *App) draftDocComment(dc *docComments, at commentRange, display string) {
	box := commentBox{}
	if dc.draft != nil && a.unsentComment(&dc.draft.box) {
		box = dc.draft.box // aimed anew
	} else if g := a.defaultCommentAgent(dc, a.commentAgents()); g != nil {
		box.text = "@" + g.name + " "
		box.refused = box.text
	}
	box.focus, box.toEnd = true, true
	dc.draft = &commentDraft{at: at, anchor: doccomment.NewAnchor(dc.text, at.start, at.end, display, at.block), box: box}
	dc.pick, dc.stale = nil, true
	dc.show(draftThread)
}

// closeDocComment closes the open comment. What was typed is kept, and an
// unsent new comment stays open unless it is to be discarded.
func (a *App) closeDocComment(dc *docComments, discard bool) {
	if dc.active == "" {
		return
	}
	if dc.active == draftThread && dc.draft != nil {
		if !discard && a.unsentComment(&dc.draft.box) {
			return
		}
		a.cancelCommentVoice(&dc.draft.box)
		dc.draft, dc.stale = nil, true
	} else if b := dc.replies[dc.active]; b != nil {
		a.cancelCommentVoice(b)
	}
	dc.active, dc.popup, dc.deleting = "", commentPopup{}, ""
}

func (dc *docComments) shownText(parts []ui.SelectedText) string {
	if dc.prose != nil {
		text, _ := dc.prose.selection(parts)
		return text
	}
	text, _ := dc.src.copy(parts)
	return text
}

// threadAt returns the thread on the smallest block at a point of the window.
func (dc *docComments) threadAt(x, y float32) (thread string) {
	height := float32(0)
	for block, threads := range dc.covered {
		r, ok := dc.rects[block]
		if ok && len(threads) > 0 && x >= r.X && x < r.X+r.W && y >= r.Y && y < r.Y+r.H && (thread == "" || r.H < height) {
			thread, height = threads[0], r.H
		}
	}
	return thread
}

// userInitial is the letter on the user's pins.
var userInitial = sync.OnceValue(func() string {
	name := ""
	if u, err := user.Current(); err == nil {
		name = cmp.Or(strings.TrimSpace(u.Name), u.Username)
	}
	for _, r := range name {
		if unicode.IsLetter(r) {
			return string(unicode.ToUpper(r))
		}
	}
	return "•"
})

var commentPinColor = ui.RGB(193, 82, 128)

// docCommentPins pins a mark where each comment starts: the user's initial,
// or the agent's sign once it has an answer that wasn't seen.
func (a *App) docCommentPins(c *ui.Context, p theme.Palette, dc *docComments, bounds ui.Rect) {
	taken := make(map[ui.Rect]int)
	pin := func(id, label string, color ui.Color, inside func()) {
		start, _, ok := dc.place(id, bounds)
		if !ok {
			return
		}
		left, top := start.X-1, start.Y-commentPinSize-1
		if start.X < 8 { // in the margin, off the line above
			left, top = 2-commentPinSize, start.Y-commentPinSize+9
		}
		at := ui.Rect{X: float32(int(start.X)), Y: float32(int(start.Y))}
		shift := float32(taken[at]) * 9
		taken[at]++
		el := ui.ButtonBase(c.Key("comment-pin:"+id)).Absolute().ZIndex(3).Left(left+shift).Top(top).
			Width(commentPinSize).Height(commentPinSize).Center().Radius(10, 10, 10, 2).Background(color).
			BorderWidth(1.5).BorderColor(ui.RGBA(255, 255, 255, .92)).Shadow(0, 2, 6, 0, ui.RGBA(0, 0, 0, .3)).
			Cursor(ui.CursorPointer).Unselectable().Label(label).Tooltip(label)
		if el.Hovered() || dc.active == id {
			el.ZIndex(4)
		}
		el.Children(inside)
		if el.Clicked() {
			dc.show(id)
		}
	}
	initial := func() { ui.Text(c, userInitial()).FontSize(10.5).Bold().TextColor(ui.RGB(255, 255, 255)).SingleLine() }
	for _, th := range dc.located {
		if th.Resolved || th.match == doccomment.Lost || len(th.Entries) == 0 {
			continue
		}
		last := th.Entries[len(th.Entries)-1]
		if dc.active == th.ID && last.Done {
			dc.seen[th.ID] = last.ID
		}
		switch {
		case slices.ContainsFunc(th.Entries, awaited):
			pin(th.ID, a.tr("查看评论", "Show comment"), p.AIViolet, func() { loading.Arc(c, loading.Options{Size: 12, Color: ui.RGB(255, 255, 255)}) })
		case last.Backend != "" && dc.seen[th.ID] != last.ID:
			pin(th.ID, a.tr("查看评论", "Show comment"), p.AIViolet, func() { theme.DrawIcon(c, theme.IconAI, 11, ui.RGB(255, 255, 255)) })
		default:
			pin(th.ID, a.tr("查看评论", "Show comment"), commentPinColor, initial)
		}
	}
	if dc.draft != nil && !dc.draft.lost {
		pin(draftThread, a.tr("继续写评论", "Continue comment"), commentPinColor, initial)
	}
}

// docCommentPopup shows the open comment beside its text: below it, or above
// where there is no room.
func (a *App) docCommentPopup(c *ui.Context, p theme.Palette, dc *docComments, over ui.Element, bounds, viewport ui.Rect) {
	id := dc.active
	var thread *locatedThread
	if i := slices.IndexFunc(dc.located, func(th locatedThread) bool { return th.ID == id }); i >= 0 {
		thread = &dc.located[i]
	}
	draft := id == draftThread && dc.draft != nil
	if !draft && (thread == nil || thread.Resolved || thread.match == doccomment.Lost) {
		if id != "" && (id == draftThread || thread == nil) {
			dc.active = ""
		}
		return
	}
	pop := &dc.popup
	pop.id = id
	start, end, ok := dc.place(id, bounds)
	if !ok {
		if lost := draft && dc.draft.lost; !lost && pop.waited < 30 {
			pop.waited++
			c.AnimationFrame() // the document is on its way there
			return
		}
		end.Y = max(0, viewport.Y-bounds.Y) + 8
	}
	width := min(commentPopupW, max(220, bounds.W))
	card := ui.Column(c.Key("comment-popup:"+id)).Absolute().ZIndex(6).Width(width).Left(min(max(0, start.X-12), max(0, bounds.W-width))).
		Padding(11, 12, 9, 12).Gap(9).Radius(15).Background(p.PopupBg).BorderWidth(1.5).BorderColor(p.Accent).
		Shadow(0, 10, 30, 0, ui.RGBA(0, 0, 0, .38)).Unselectable()
	height := card.LayoutBounds().H
	top := end.Y + end.H + 9
	if height > 0 && !pop.placed {
		pop.placed = true
		fits := bounds.Y+top+height <= viewport.Y+viewport.H-6
		pop.above = ok && !fits && bounds.Y+start.Y-commentPinSize-height-8 >= viewport.Y
		if !fits && !pop.above {
			card.ScrollIntoView()
		}
	}
	if pop.above {
		top = start.Y - commentPinSize - height - 6
	}
	card.Top(top)
	if height == 0 {
		card.Opacity(0) // until its size tells where it goes
		c.AnimationFrame()
	}
	// The document scrolls as far as the box reaches.
	over.MinHeight(top + height + 14)
	card.Children(func() {
		if draft {
			a.docCommentDraft(c, p, dc)
		} else {
			a.docCommentThread(c, p, dc, *thread, min(320, max(120, viewport.H*.45)), func() { a.closeDocComment(dc, false) })
		}
	})
}

// section names the part of the document an offset is in.
func (dc *docComments) section(headings []mdHeading, offset int) (title string) {
	line := 1 + strings.Count(dc.text[:min(offset, len(dc.text))], "\n")
	for _, h := range headings {
		if h.Line < line {
			title = h.Title
		}
	}
	return title
}

func (a *App) commentHeader(c *ui.Context, p theme.Palette, section, quote string, buttons func()) {
	ui.Row(c.Key("header")).FillWidth().Gap(4).AlignItems(ui.Start).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).BorderWidth(0, 0, 0, 2).BorderColor(p.Border).Padding(0, 0, 0, 8).Children(func() {
			if section != "" {
				ui.Text(c, section).FontSize(11).TextColor(p.TextDim).SingleLine().Ellipsis("…").MinWidth(0)
			}
			ui.Text(c, strings.Join(strings.Fields(quote), " ")).FontSize(11).TextColor(p.TextMuted).MaxLines(2).Ellipsis("…").MinWidth(0)
		})
		buttons()
	})
}

func (a *App) docCommentDraft(c *ui.Context, p theme.Palette, dc *docComments) {
	draft := dc.draft
	box := &draft.box
	a.commentHeader(c, p, dc.section(a.mediaState().mdDoc.outline(), draft.at.start), draft.anchor.Display, func() {
		if wincIconBtn(c, p, "close", theme.IconClose, 20, false, false, a.tr("放弃评论", "Discard comment")) {
			a.closeDocComment(dc, true)
		}
	})
	if draft.lost {
		ui.Text(c, a.tr("选中的文字已不在文档里。撤销改动，或重新选择文字。", "The selected text is no longer in the document. Undo the edit or select text again.")).
			FontSize(11).TextColor(p.Warning).Wrap()
	}
	if !a.commentInput(c, p, dc, box, a.tr("评论内容", "Comment text"), a.tr("写下评论…", "Write a comment…")) || draft.lost {
		return
	}
	id, err := a.addDocComment(dc.path, draft.at, draft.anchor.Display, box.message())
	if !a.docCommentFailed(err) {
		above := dc.popup.above
		dc.draft, dc.stale = nil, true
		dc.show(id)
		dc.popup.above, dc.popup.placed = above, true // where the user is looking
		dc.box(id).focus = true
	}
}

func (b *commentBox) message() commentMessage {
	return commentMessage{text: b.text, files: b.files, note: !b.queue}
}

func (b *commentBox) take(asked *bool) bool {
	was := *asked
	*asked = false
	return was
}

// commentInput is the text box of a comment and the row below it. It reports
// that there is a message to send.
func (a *App) commentInput(c *ui.Context, p theme.Palette, dc *docComments, box *commentBox, label, placeholder string) (send bool) {
	agents := a.commentAgents()
	mentions := findMentions(box.text, agents)
	named := docCommentMentions(box.text, agents)
	ids := make([]string, len(named))
	for i, g := range named {
		ids[i] = g.ID()
	}
	// Naming an agent asks it, and taking the name out doesn't.
	if key := strings.Join(ids, " "); key != box.mentioned {
		box.mentioned, box.queue = key, key != ""
	}

	size := a.aiChatFontSize()
	var ta ui.Element
	ui.Box(c.Key("text")).FillWidth().Children(func() {
		if len(mentions) > 0 && mentions[0].start == 0 && strings.Count(box.text, "\n") < 7 {
			w, h := c.MeasureText(0, ui.Span{Text: box.text[:mentions[0].end], Size: size})
			ui.Box(c.Key("chip")).Absolute().Left(-5).Top(-1).Width(w + 10).Height(h + 2).Radius(7).Background(p.Accent.Alpha(.16)).PassThrough()
		}
		ta = ui.TextAreaBase(c.Key("input"), &box.text).Bind(&box.handle).FillWidth().Lines(1, 8).
			FontSize(size).TextColor(p.Text).Label(label).Placeholder(placeholder).
			OnTextKey(func(k ui.TextKey) bool {
				if n := len(box.offered); n > 0 && k.Mods == 0 {
					switch k.Key {
					case ui.KeyDown:
						box.choice = (box.choice + 1) % n
						return true
					case ui.KeyUp:
						box.choice = (box.choice + n - 1) % n
						return true
					case ui.KeyEnter, ui.KeyTab:
						box.chosen = box.offered[min(box.choice, n-1)]
						return true
					case ui.KeyEscape:
						box.refused = k.Text()
						return true
					}
				}
				switch {
				case k.Key == ui.KeyEnter && (k.Mods == 0 || k.Mods == ui.Cmd):
					box.text, box.submit = k.Text(), true
					return true
				case k.Key == ui.KeyEnter && k.Mods == ui.Shift:
					return box.style.lineBreak(k)
				case k.Key == ui.KeyEscape && k.Mods == 0:
					box.cancel = true
					return true
				}
				return false
			})
		box.style.style(ta, &box.text, p)
		for _, m := range mentions {
			from := utf8.RuneCountInString(box.text[:min(m.start, len(box.text))])
			ta.TextRanges(ui.TextRange{Start: from, End: from + utf8.RuneCountInString(box.text[min(m.start, len(box.text)):min(m.end, len(box.text))]), Color: p.Accent})
		}
	})
	if box.focus {
		box.focus = false
		box.handle.Focus(c)
	}
	if box.toEnd {
		box.toEnd = false
		n := utf8.RuneCountInString(box.text)
		ta.SetTextSelection(n, n)
	}
	a.offerAgents(c, p, box, ta, agents)
	a.commentFiles(c, p, box)
	if box.take(&box.cancel) {
		a.closeDocComment(dc, false)
		return false
	}

	if v := a.docComments.voice; v != nil && v.box == box {
		a.voiceControls(c, p, &v.chatVoice, false, func() { a.cancelCommentVoice(box) })
		return false
	}
	ready := a.unsentComment(box)
	send = box.take(&box.submit)
	ui.Row(c.Key("actions")).FillWidth().Height(24).Gap(3).AlignItems(ui.Center).Children(func() {
		a.commentQueueToggle(c, p, dc, box, ta, agents, named)
		ui.Box(c).Grow(1)
		picking := a.docComments.pick != nil
		if wincIconBtn(c, p, "attach", theme.IconPlus, 24, false, picking, a.tr("添加附件", "Attach files")) {
			a.pickCommentFiles(box)
		}
		if (voice.Supported || a.ai.voiceRunner != nil) && wincIconBtn(c, p, "voice", theme.IconMicrophone, 24, false, a.docComments.voice != nil || a.ai.voice != nil, a.tr("语音输入", "Voice input")) {
			a.startCommentVoice(box)
		}
		if !ready {
			return
		}
		tip := a.tr("发送评论", "Send comment")
		btn := ui.ButtonBase(c.Key("send")).Width(24).Height(24).Center().Shrink(0).Radius(12).Background(p.Accent).Cursor(ui.CursorPointer).Label(tip).Tooltip(tip + " (Enter)")
		if btn.Hovered() {
			btn.Background(p.Accent.Alpha(.86))
		}
		btn.Children(func() { theme.DrawIcon(c, theme.IconSend, 14, p.OnAccent) })
		send = btn.Clicked() || send
	})
	return send && ready
}

// commentQueueToggle says whether the message goes to an agent, and to whom.
func (a *App) commentQueueToggle(c *ui.Context, p theme.Palette, dc *docComments, box *commentBox, ta ui.Element, agents, named []commentAgent) {
	names := make([]string, len(named))
	for i, g := range named {
		names[i] = g.name
	}
	fallback := a.defaultCommentAgent(dc, agents)
	if len(names) == 0 {
		if fallback == nil {
			return
		}
		names = []string{fallback.name}
	}
	label := fmt.Sprintf(a.tr("交给 %s 处理", "Queue for %s"), strings.Join(names, a.tr("、", ", ")))
	row := ui.ButtonBase(c.Key("queue")).Height(24).MinWidth(0).Shrink(1).Gap(7).AlignItems(ui.Center).Cursor(ui.CursorPointer).
		Role(ui.RoleCheckBox).Checked(box.queue).Label(label).
		Tooltip(a.tr("勾选后按顺序交给 agent 处理。不勾选则只作批注。", "Checked, the comment waits its turn for the agent. Unchecked, it stays a note."))
	row.Children(func() {
		mark := ui.Box(c).Width(16).Height(16).Shrink(0).Center().Radius(4.5)
		if box.queue {
			mark.Background(p.Accent)
		} else {
			mark.BorderWidth(1.5).BorderColor(p.TextDim)
		}
		mark.Children(func() {
			if box.queue {
				theme.DrawIcon(c, theme.IconCheck, 11, p.OnAccent)
			}
		})
		ui.Text(c, label).FontSize(11.5).TextColor(p.Text).SingleLine().Ellipsis("…").MinWidth(0)
	})
	if !row.Clicked() {
		return
	}
	box.focus = true // the keyboard stays with the text
	switch {
	case box.queue:
		box.queue = false
	case len(named) > 0:
		box.queue = true
	default:
		ta.ReplaceText(0, 0, "@"+fallback.name+" ")
		box.refused, box.toEnd = box.text, true
	}
}

// offerAgents lists the agents for the @ before the caret.
func (a *App) offerAgents(c *ui.Context, p theme.Palette, box *commentBox, ta ui.Element, agents []commentAgent) {
	from, caret := ta.TextSelection()
	start, query, ok := mentionQuery(box.text, caret)
	if name := box.chosen; name != "" {
		box.chosen, box.offered, box.choice = "", nil, 0
		if ok {
			ta.ReplaceText(start, caret, "@"+name+" ")
		}
		return
	}
	box.offered = box.offered[:0]
	if !ok || from != caret || !ta.Focused() || ta.Composing() || box.text == box.refused {
		return
	}
	for _, g := range agents {
		if strings.Contains(strings.ToLower(g.name+"\n"+g.Name()), strings.ToLower(query)) {
			box.offered = append(box.offered, g.name)
		}
	}
	if len(box.offered) == 0 {
		return
	}
	box.choice = min(box.choice, len(box.offered)-1)
	ui.Column(c.Key("agents")).FillWidth().Padding(3).Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.PopupBorder).Children(func() {
		for i, name := range box.offered {
			row := ui.ButtonBase(c.Key("agent:"+name)).FillWidth().Justify(ui.Start).Height(24).Padding(0, 7).Gap(6).AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer)
			if i == box.choice {
				row.Background(p.Selected)
			} else if row.Hovered() {
				row.Background(p.Hover)
			}
			row.Children(func() {
				theme.DrawIcon(c, theme.IconAI, 11, p.AIViolet)
				ui.Text(c, name).FontSize(11.5).TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
			})
			if row.Clicked() {
				box.chosen, box.focus = name, true
			}
		}
	})
}

// address fills an empty reply with the agent the thread talks to.
func (b *commentBox) address(entries []doccomment.Entry, agents []commentAgent) {
	if len(entries) == 0 {
		return
	}
	last := entries[len(entries)-1]
	if last.Backend == "" || b.since == last.ID || strings.TrimSpace(b.text) != "" {
		return
	}
	b.since = last.ID
	if i := slices.IndexFunc(agents, func(g commentAgent) bool { return g.ID() == last.Backend }); i >= 0 {
		b.text = "@" + agents[i].name + " "
		b.refused, b.toEnd = b.text, true
	}
}

func commentFile(c *ui.Context, p theme.Palette, key, label string, remove func()) {
	ui.Row(c.Key(key)).Height(21).MaxWidthPercent(100).Padding(0, 6).Gap(4).AlignItems(ui.Center).Radius(5).Background(p.AIViolet.Alpha(.12)).Children(func() {
		theme.DrawIcon(c, theme.IconFile, 11, p.AIViolet)
		ui.Text(c, label).FontSize(10.5).TextColor(p.AIViolet).MinWidth(0).MaxWidth(190).SingleLine().Ellipsis("…")
		if remove != nil && wincIconBtn(c, p, "remove", theme.IconClose, 15, false, false, tr("移除附件", "Remove attachment")) {
			remove()
		}
	})
}

func (a *App) commentFiles(c *ui.Context, p theme.Palette, box *commentBox) {
	if len(box.files) == 0 {
		return
	}
	removed := -1
	ui.Row(c.Key("files")).FillWidth().Wrap().Gap(5).Children(func() {
		for i, f := range box.files {
			commentFile(c, p, "file:"+strconv.Itoa(i), a.fileAttachmentLabel(f), func() { removed = i })
		}
	})
	if removed >= 0 {
		box.files = slices.Delete(box.files, removed, removed+1)
	}
}

func (a *App) pickCommentFiles(box *commentBox) {
	pick := &attachmentPick{}
	a.docComments.pick = pick
	if !a.pickAttachments(pick, func() bool { return a.docComments.pick == pick }, func(files []ai.ContextAttachment) {
		a.docComments.pick = nil
		box.files = append(box.files, files...)
		box.focus, box.toEnd = true, true
	}) {
		a.docComments.pick = nil
	}
}

// commentVoice is a recording for a comment.
type commentVoice struct {
	chatVoice
	box *commentBox
}

func (a *App) startCommentVoice(box *commentBox) {
	if a.docComments.voice != nil || a.ai.voice != nil {
		return
	}
	v := &commentVoice{box: box}
	a.docComments.voice = v
	if !a.record(&v.chatVoice, func() bool { return a.docComments.voice == v }, func(text string, err error) {
		a.docComments.voice = nil
		if err != nil {
			a.notifyToast(a.tr("语音输入失败", "Voice input failed"), a.voiceError(err), "error")
			return
		}
		box.text += voiceSeparator(box.text) + text
		box.focus, box.toEnd = true, true
	}) {
		a.docComments.voice = nil
	}
}

func (a *App) cancelCommentVoice(box *commentBox) {
	if v := a.docComments.voice; v != nil && v.box == box {
		a.docComments.voice = nil
		v.cancel()
	}
}

// docCommentThread is a comment and its replies, with a box for the next. It
// shows at its text, or in the list where the text is gone.
func (a *App) docCommentThread(c *ui.Context, p theme.Palette, dc *docComments, th locatedThread, talk float32, closing func()) {
	section := ""
	if th.match != doccomment.Lost {
		section = dc.section(a.mediaState().mdDoc.outline(), th.start)
	}
	a.commentHeader(c, p, section, th.Anchor.Display, func() { a.docCommentActions(c, p, dc, th, closing) })
	if th.match != doccomment.Exact {
		tip := a.tr("被评论的文字已被改写", "The commented text was rewritten")
		if th.match == doccomment.Lost {
			tip = a.tr("文档里已找不到被评论的文字", "The commented text is no longer in the document")
		}
		ui.Text(c, a.tr("原文已改动", "Text changed")).FontSize(10.5).TextColor(p.Warning).SingleLine().Tooltip(tip)
	}
	last := ""
	if n := len(th.Entries); n > 0 {
		last = th.Entries[n-1].ID
	}
	scroll := ui.Scroll(c.Key("talk")).FillWidth().MaxHeight(talk).Shrink(0)
	scroll.Children(func() {
		ui.Column(c).FillWidth().Gap(9).Selectable().Children(func() {
			for _, e := range th.Entries {
				el := a.docCommentEntry(c, p, dc, th, e)
				if shown := ui.Local(scroll, "last", func() string { return "" }); e.ID == last && *shown != last {
					*shown = last
					el.ScrollIntoView()
				}
			}
		})
	})
	a.docCommentReviews(c, p, th)
	if th.Resolved {
		return
	}
	ui.Box(c.Key("rule")).FillWidth().Height(1).Background(p.Border)
	box := dc.box(th.ID)
	box.address(th.Entries, a.commentAgents())
	if a.commentInput(c, p, dc, box, a.tr("回复评论", "Reply to comment"), a.tr("回复…", "Reply…")) &&
		!a.docCommentFailed(a.replyDocComment(dc.path, th.ID, box.message())) {
		*box = commentBox{focus: true}
	}
}

func (a *App) docCommentActions(c *ui.Context, p theme.Palette, dc *docComments, th locatedThread, closing func()) {
	if dc.deleting == th.ID {
		if wincPillBtn(c, p, "delete-yes", a.tr("确认删除", "Delete"), false) {
			dc.deleting = ""
			a.docCommentFailed(a.deleteDocComment(dc.path, th.ID))
		}
		if wincIconBtn(c, p, "delete-no", theme.IconClose, 20, false, false, a.tr("取消删除", "Keep comment")) {
			dc.deleting = ""
		}
		return
	}
	icon, label := theme.IconCheck, a.tr("标为已解决", "Resolve")
	if th.Resolved {
		icon, label = theme.IconUndo, a.tr("重新打开", "Reopen")
	}
	if wincIconBtn(c, p, "resolve", icon, 20, false, false, label) {
		a.docCommentFailed(a.setDocCommentResolved(dc.path, th.ID, !th.Resolved))
	}
	if wincIconBtn(c, p, "delete", theme.IconClear, 20, false, false, a.tr("删除评论", "Delete comment")) {
		dc.deleting = th.ID
	}
	if wincIconBtn(c, p, "close", theme.IconClose, 20, false, false, a.tr("收起评论", "Close comment")) {
		closing()
	}
}

func (a *App) docCommentEntry(c *ui.Context, p theme.Palette, dc *docComments, th locatedThread, e doccomment.Entry) ui.Element {
	col := ui.Column(c.Key("entry:" + e.ID)).FillWidth().Gap(3)
	col.Children(func() {
		name, color, text := e.BackendName, p.AIViolet, e.Text
		if e.Backend == "" {
			name, color = a.tr("你", "You"), p.Text
		} else {
			text = a.docCommentReply(e)
		}
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, name).FontSize(11).Bold().TextColor(color).SingleLine()
			ui.Text(c, formatRelativeTime(e.CreatedAt)).FontSize(10.5).TextColor(p.TextDim).SingleLine()
		})
		if text != "" {
			messageMarkdown(c, "text", text, a.commentMarkdownOptions(c, p)).FillWidth()
		}
		if len(e.Files) > 0 {
			ui.Row(c.Key("files")).FillWidth().Wrap().Gap(5).Children(func() {
				for i, f := range e.Files {
					commentFile(c, p, "file:"+strconv.Itoa(i), f.Label, nil)
				}
			})
		}
		a.docCommentReplyStatus(c, p, dc, th, e)
	})
	return col
}

// docCommentList lists the comments of the document beside its preview.
func (a *App) docCommentList(c *ui.Context, p theme.Palette, dc *docComments, opts *markdown.Options) {
	ui.Row(c).Height(30).Shrink(0).Padding(0, 6, 0, 12).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Text(c, a.tr("文档评论", "Comments")).FontSize(11).Bold().TextColor(p.TextMuted).Grow(1).SingleLine()
		if wincIconBtn(c, p, "comments-close", theme.IconClose, 20, false, false, a.tr("关闭评论列表", "Close comments")) {
			dc.open = false
		}
	})
	ui.Scroll(c.Key("comments-scroll:" + dc.path)).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
		ui.Column(c).FillWidth().Padding(8).Gap(6).Children(func() {
			if dc.err != nil {
				ui.Text(c, a.tr("无法读取评论", "Can't read the comments")).FontSize(12).Bold().TextColor(p.Error)
				ui.Text(c, a.tr("为避免丢失，已停用这份文档的评论。请检查这个文件：", "Commenting on this document is off so that nothing is lost. Check this file:")).FontSize(11.5).TextColor(p.TextMuted).Wrap()
				ui.Text(c, dc.err.Error()).FontSize(11).TextColor(p.TextMuted).Wrap().Selectable()
				return
			}
			var resolved []locatedThread
			shown := 0
			for _, th := range dc.located {
				if th.Resolved {
					resolved = append(resolved, th)
					continue
				}
				a.docCommentRow(c, p, dc, th, opts)
				shown++
			}
			if shown == 0 {
				ui.Text(c, a.tr("选中预览里的文字，就可以评论。", "Select text in the preview to comment on it.")).FontSize(11.5).TextColor(p.TextMuted).Wrap()
			}
			if len(resolved) == 0 {
				return
			}
			label := fmt.Sprintf(a.tr("已解决 (%d)", "Resolved (%d)"), len(resolved))
			toggle := ui.ButtonBase(c.Key("comments-resolved")).FillWidth().Justify(ui.Start).Height(24).Gap(4).AlignItems(ui.Center).Cursor(ui.CursorPointer).Label(label)
			toggle.Children(func() {
				icon := theme.IconChevR
				if dc.showResolved {
					icon = theme.IconChevD
				}
				theme.DrawIcon(c, icon, 9, p.TextMuted)
				ui.Text(c, label).FontSize(11).TextColor(p.TextMuted).SingleLine()
			})
			if toggle.Clicked() {
				dc.showResolved = !dc.showResolved
			}
			if dc.showResolved {
				for _, th := range resolved {
					a.docCommentRow(c, p, dc, th, opts)
				}
			}
		})
	})
}

// docCommentRow sums up a comment. It opens at its text, or right there when
// it has none in the document or is resolved.
func (a *App) docCommentRow(c *ui.Context, p theme.Palette, dc *docComments, th locatedThread, opts *markdown.Options) {
	here := th.Resolved || th.match == doccomment.Lost
	card := ui.Column(c.Key("comment:"+th.ID)).FillWidth().Padding(8, 9).Gap(6).Radius(theme.RadiusTab).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border)
	if dc.active == th.ID && !here {
		card.BorderColor(p.Accent.Alpha(.6))
	}
	if here && dc.unfolded == th.ID {
		card.Children(func() { a.docCommentThread(c, p, dc, th, 260, func() { dc.unfolded = "" }) })
		return
	}
	label := a.tr("定位原文", "Go to text")
	if here {
		label = a.tr("展开评论", "Show comment")
	}
	card.Role(ui.RoleButton).Label(label).Cursor(ui.CursorPointer)
	if card.Hovered() {
		card.Background(p.Hover)
	}
	card.Children(func() {
		ui.Text(c, strings.Join(strings.Fields(th.Anchor.Display), " ")).FontSize(10.5).TextColor(p.TextDim).SingleLine().Ellipsis("…").MinWidth(0)
		if len(th.Entries) > 0 {
			ui.Text(c, strings.Join(strings.Fields(th.Entries[0].Text), " ")).FontSize(12).TextColor(p.Text).MaxLines(2).Ellipsis("…").MinWidth(0)
		}
		if th.match != doccomment.Exact {
			ui.Text(c, a.tr("原文已改动", "Text changed")).FontSize(10.5).TextColor(p.Warning).SingleLine()
		}
		if n := len(th.Entries) - 1; n > 0 {
			note, color := fmt.Sprintf(a.tr("%d 条回复", "%d replies"), n), p.TextMuted
			if slices.ContainsFunc(th.Entries, awaited) {
				note, color = a.tr("等待 agent 回复", "Waiting for an agent"), p.AIViolet
			}
			ui.Text(c, note).FontSize(10.5).TextColor(color).SingleLine()
		}
	})
	if !card.Clicked() {
		return
	}
	if here {
		dc.unfolded = th.ID
		return
	}
	if blocks := dc.blocksIn(th.start, th.end); len(blocks) > 0 {
		opts.Anchor = commentAnchor + strconv.Itoa(blocks[0])
		opts.AnchorVersion++
	}
	dc.show(th.ID)
}
