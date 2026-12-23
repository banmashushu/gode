package ui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/markdown/parser"

	"gode/internal/doccomment"
	"gode/internal/keymap"
	"gode/internal/theme"
)

const (
	commentPanelW = 300
	// A preview narrower than this keeps its width under the panel.
	commentBesideW = 620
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
// have to be told from, frames those that highlight as a whole, and puts a
// button beside threads and diagrams.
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
		area := ui.Box(c.Key("comment-area")).Absolute().PassThrough()
		if framed {
			area.Top(-4).Bottom(-4).Left(-6).Right(-6).Radius(theme.RadiusRow).
				Background(p.Warning.Alpha(.06)).BorderWidth(1).BorderColor(p.Warning.Alpha(.6))
		} else {
			area.Fill()
		}
		dc.rects[i] = area.Bounds()
		thread, label, tint := dc.starts[i], a.tr("查看评论", "Show comment"), p.Warning
		if thread == "" {
			if !diagram {
				return false
			}
			label, tint = a.tr("评论图表", "Comment on diagram"), p.TextDim
		}
		open := ui.ButtonBase(c.Key("comment-open")).Absolute().Top(0).Right(-25).Width(20).Height(20).Center().
			Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Unselectable().Label(label).Tooltip(label)
		if open.Hovered() {
			open.Background(p.Hover)
		}
		open.Children(func() { theme.DrawIcon(c, theme.IconComment, 12, tint) })
		if open.Clicked() {
			if thread != "" {
				a.showDocComment(dc, thread)
			} else {
				b := dc.src.doc.Block(i) // d holds the marks too
				a.draftDocComment(dc, commentRange{start: b.Start, end: b.End, block: true}, a.tr("图表", "Diagram"))
			}
		}
		return false
	}
}

func (a *App) showDocComment(dc *docComments, thread string) {
	dc.show(thread)
	a.mediaState().mdTOCOpen = false
}

func (a *App) toggleDocComments(dc *docComments) {
	dc.open = !dc.open
	if dc.open {
		a.mediaState().mdTOCOpen = false
	}
}

// docCommentSelection offers to comment on what is selected in root, the
// document shown, and opens a comment whose text is clicked.
func (a *App) docCommentSelection(c *ui.Context, p theme.Palette, dc *docComments, root ui.Element, viewport ui.Rect) {
	if dc.err != nil {
		return
	}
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
		if len(parts) == 0 {
			if thread := dc.threadAt(bounds.X+dc.x, bounds.Y+dc.y); thread != "" {
				a.showDocComment(dc, thread)
			}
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

	pill := ui.Row(c.Key("comment-selection")).Absolute().ZIndex(5).Left(min(max(0, dc.x-20), max(0, bounds.W-70))).Top(dc.y+14).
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
	text := ""
	if dc.draft != nil {
		text = dc.draft.box.text // aimed anew
	}
	dc.draft = &commentDraft{at: at, anchor: doccomment.NewAnchor(dc.text, at.start, at.end, display, at.block), box: commentBox{text: text, focus: true}}
	dc.pick, dc.active, dc.stale = nil, "", true
	dc.open = true
	a.mediaState().mdTOCOpen = false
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

// docCommentPanel lists the comments of the document beside its preview.
func (a *App) docCommentPanel(c *ui.Context, p theme.Palette, dc *docComments, opts *markdown.Options) {
	ui.Row(c).Height(30).Shrink(0).Padding(0, 6, 0, 12).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Text(c, a.tr("文档评论", "Comments")).FontSize(11).Bold().TextColor(p.TextMuted).Grow(1).SingleLine()
		if wincIconBtn(c, p, "comments-close", theme.IconClose, 20, false, false, a.tr("关闭评论", "Close comments")) {
			dc.open = false
		}
	})
	ui.Scroll(c.Key("comments-scroll:" + dc.path)).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
		ui.Column(c).FillWidth().Padding(8).Gap(8).Children(func() {
			if dc.err != nil {
				ui.Text(c, a.tr("无法读取评论", "Can't read the comments")).FontSize(12).Bold().TextColor(p.Error)
				ui.Text(c, a.tr("为避免丢失，已停用这份文档的评论。请检查这个文件：", "Commenting on this document is off so that nothing is lost. Check this file:")).FontSize(11.5).TextColor(p.TextMuted).Wrap()
				ui.Text(c, dc.err.Error()).FontSize(11).TextColor(p.TextMuted).Wrap().Selectable()
				return
			}
			if dc.draft != nil {
				a.docCommentDraft(c, p, dc)
			}
			var resolved []locatedThread
			shown := 0
			for _, th := range dc.located {
				if th.Resolved {
					resolved = append(resolved, th)
					continue
				}
				a.docCommentCard(c, p, dc, th, opts)
				shown++
			}
			if shown == 0 && dc.draft == nil {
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
					a.docCommentCard(c, p, dc, th, opts)
				}
			}
		})
	})
}

func commentCard(c *ui.Context, p theme.Palette, key string, active bool) ui.Element {
	card := ui.Column(c.Key(key)).FillWidth().Padding(9, 10).Gap(7).Radius(theme.RadiusTab).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border)
	if active {
		card.BorderColor(p.Accent.Alpha(.6))
	}
	return card
}

func commentQuote(c *ui.Context, p theme.Palette, text string) ui.Element {
	quote := ui.ButtonBase(c.Key("quote")).FillWidth().Justify(ui.Start).BorderWidth(0, 0, 0, 2).BorderColor(p.Warning.Alpha(.7)).Padding(0, 0, 0, 7)
	quote.Children(func() {
		ui.Text(c, strings.Join(strings.Fields(text), " ")).FontSize(11).TextColor(p.TextMuted).MaxLines(2).Ellipsis("…").MinWidth(0)
	})
	return quote
}

func (a *App) docCommentDraft(c *ui.Context, p theme.Palette, dc *docComments) {
	draft := dc.draft
	card := commentCard(c, p, "comment-draft", true)
	card.Children(func() {
		commentQuote(c, p, draft.anchor.Display)
		box := &draft.box
		if draft.lost {
			ui.Text(c, a.tr("选中的文字已不在文档里。撤销改动，或重新选择文字。", "The selected text is no longer in the document. Undo the edit or select text again.")).
				FontSize(11).TextColor(p.Warning).Wrap()
		}
		a.commentInput(c, p, box, a.tr("评论内容", "Comment text"), a.tr("写下评论…", "Write a comment…"))
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Justify(ui.End).Children(func() {
			cancel := wincPillBtn(c, p, "cancel", a.tr("取消", "Cancel"), false)
			// Escape leaves what was written.
			if escape := box.take(&box.cancel); cancel || escape && !box.unsent() {
				dc.draft, dc.stale = nil, true
				return
			}
			submit := box.take(&box.submit)
			if draft.lost {
				return
			}
			if post := wincPillBtn(c, p, "post", a.tr("发表", "Post"), true); !post && !submit || !box.unsent() {
				return
			}
			id, err := a.addDocComment(dc.path, draft.at, draft.anchor.Display, box.text)
			if !a.docCommentFailed(err) {
				dc.draft, dc.stale = nil, true
				dc.show(id)
				dc.box(id).focus = true
			}
		})
	})
	if box := &draft.box; box.focus {
		card.ScrollIntoView()
	}
}

func (b *commentBox) take(asked *bool) bool {
	was := *asked
	*asked = false
	return was
}

// commentInput is a text box for a comment: Enter breaks the line, and ⌘↵
// sends.
func (a *App) commentInput(c *ui.Context, p theme.Palette, box *commentBox, label, placeholder string) {
	ta := ui.TextArea(c.Key("input"), &box.text).Bind(&box.handle).FillWidth().Lines(1, 8).
		FontSize(a.aiChatFontSize()).Label(label).Placeholder(placeholder).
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
			case k.Key == ui.KeyEnter && k.Mods == ui.Cmd:
				box.text, box.submit = k.Text(), true
				return true
			case k.Key == ui.KeyEnter && (k.Mods == 0 || k.Mods == ui.Shift):
				return box.style.lineBreak(k)
			case k.Key == ui.KeyEscape && k.Mods == 0:
				box.cancel = true
				return true
			}
			return false
		})
	box.style.style(ta, &box.text, p)
	if box.focus {
		box.focus = false
		box.handle.Focus(c)
	}
	if box.toEnd {
		box.toEnd = false
		n := utf8.RuneCountInString(box.text)
		ta.SetTextSelection(n, n)
	}
	a.commentAgents(c, p, box, ta)
}

// commentAgents lists the agents for the @ before the caret.
func (a *App) commentAgents(c *ui.Context, p theme.Palette, box *commentBox, ta ui.Element) {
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
	if !ok || from != caret || !ta.Focused() || ta.Composing() || box.text == box.refused || a.ai.mgr == nil {
		return
	}
	for _, b := range a.ai.mgr.Backends() {
		if strings.Contains(strings.ToLower(b.Name()), strings.ToLower(query)) && !slices.Contains(box.offered, b.Name()) {
			box.offered = append(box.offered, b.Name())
		}
	}
	if len(box.offered) == 0 {
		return
	}
	box.choice = min(box.choice, len(box.offered)-1)
	ui.Column(c.Key("agents")).FillWidth().Padding(3).Radius(theme.RadiusRow).Background(p.PopupBg).BorderWidth(1).BorderColor(p.PopupBorder).Children(func() {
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
func (b *commentBox) address(entries []doccomment.Entry) {
	if len(entries) == 0 {
		return
	}
	last := entries[len(entries)-1]
	if last.Backend == "" || last.BackendName == "" || b.since == last.ID || strings.TrimSpace(b.text) != "" {
		return
	}
	b.since, b.mention = last.ID, "@"+last.BackendName+" "
	b.text, b.refused, b.toEnd = b.mention, b.mention, true
}

func (a *App) docCommentCard(c *ui.Context, p theme.Palette, dc *docComments, th locatedThread, opts *markdown.Options) {
	active := dc.active == th.ID
	card := commentCard(c, p, "comment:"+th.ID, active)
	if dc.reveal == th.ID {
		dc.reveal = ""
		card.ScrollIntoView()
	}
	card.Children(func() {
		ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Start).Children(func() {
			quote := ui.Column(c).Grow(1).MinWidth(0)
			quote.Children(func() {
				q := commentQuote(c, p, th.Anchor.Display).Label(a.tr("定位原文", "Go to text")).Cursor(ui.CursorPointer)
				if q.Clicked() {
					dc.active = th.ID
					if blocks := []int(nil); th.match != doccomment.Lost {
						if blocks = dc.blocksIn(th.start, th.end); len(blocks) > 0 {
							opts.Anchor = commentAnchor + strconv.Itoa(blocks[0])
							opts.AnchorVersion++
						}
					}
				}
			})
			a.docCommentActions(c, p, dc, th)
		})
		if th.match != doccomment.Exact {
			tip := a.tr("被评论的文字已被改写", "The commented text was rewritten")
			if th.match == doccomment.Lost {
				tip = a.tr("文档里已找不到被评论的文字", "The commented text is no longer in the document")
			}
			ui.Text(c, a.tr("原文已改动", "Text changed")).FontSize(10.5).TextColor(p.Warning).SingleLine().Tooltip(tip)
		}
		replying := false
		for _, e := range th.Entries {
			a.docCommentEntry(c, p, dc, th, e)
			replying = replying || awaited(e)
		}
		a.docCommentReviews(c, p, th)
		if th.Resolved {
			return
		}
		if !active {
			reply := ui.ButtonBase(c.Key("open-reply")).FillWidth().Justify(ui.Start).Height(24).Padding(0, 8).AlignItems(ui.Center).Radius(theme.RadiusRow).
				Background(p.GroupBg).Cursor(ui.CursorText).Label(a.tr("回复评论", "Reply to comment"))
			reply.Children(func() { ui.Text(c, a.tr("回复…", "Reply…")).FontSize(11.5).TextColor(p.TextDim).SingleLine() })
			if reply.Clicked() {
				dc.active, dc.deleting = th.ID, ""
				dc.box(th.ID).focus = true
			}
			return
		}
		box := dc.box(th.ID)
		box.address(th.Entries)
		a.commentInput(c, p, box, a.tr("回复评论", "Reply to comment"), a.tr("回复…", "Reply…"))
		if box.take(&box.cancel) {
			dc.active = ""
			return
		}
		submit := box.take(&box.submit)
		if replying || !box.unsent() {
			return
		}
		ui.Row(c.Key("reply-row")).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, keymap.DisplayStroke("⌘↵")).FontSize(10.5).TextColor(p.TextDim).Grow(1).SingleLine()
			if (wincPillBtn(c, p, "reply", a.tr("回复", "Reply"), true) || submit) && !a.docCommentFailed(a.replyDocComment(dc.path, th.ID, box.text)) {
				box.text, box.mention, box.focus = "", "", true
			}
		})
	})
}

func (a *App) docCommentActions(c *ui.Context, p theme.Palette, dc *docComments, th locatedThread) {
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
}

func (a *App) docCommentEntry(c *ui.Context, p theme.Palette, dc *docComments, th locatedThread, e doccomment.Entry) {
	ui.Column(c.Key("entry:" + e.ID)).FillWidth().Gap(3).Children(func() {
		name := e.BackendName
		color := p.AIViolet
		if e.Backend == "" {
			name, color = a.tr("你", "You"), p.Text
		}
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, name).FontSize(11).Bold().TextColor(color).SingleLine()
			ui.Text(c, formatRelativeTime(e.CreatedAt)).FontSize(10.5).TextColor(p.TextDim).SingleLine()
		})
		text := e.Text
		if e.Backend != "" {
			text = a.docCommentReply(e)
		}
		if text != "" {
			messageMarkdown(c, "text", text, a.commentMarkdownOptions(c, p)).FillWidth()
		}
		a.docCommentReplyStatus(c, p, dc, th, e)
	})
}
