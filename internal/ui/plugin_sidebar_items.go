package ui

import (
	"strings"

	"github.com/egoist/mygo/ui"
	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

func sidebarText(c *ui.Context, p theme.Palette, text, query string, size float32, fg ui.Color) ui.Element {
	q := strings.TrimSpace(query)
	if q != "" {
		if start := strings.Index(text, q); start >= 0 {
			return ui.RichText(c, ui.Span{Text: text[:start], Color: fg}, ui.Span{Text: q, Color: p.Warning, Weight: 600}, ui.Span{Text: text[start+len(q):], Color: fg}).FontSize(size).MinWidth(0)
		}
	}
	return ui.Text(c, text).FontSize(size).TextColor(fg).MinWidth(0)
}

func (a *App) pluginQuickAction(c *ui.Context, p theme.Palette, key, pluginID, uri, id, title string, action *godeplugin.ActionButton) {
	if action == nil {
		return
	}
	glyph, tint := mapPluginIcon(action.Icon), p.TextDim
	if action.Primary {
		tint = p.Accent
		switch action.Icon {
		case "star":
			glyph, tint = theme.IconStarFill, p.Warning
		case "pin":
			glyph = theme.IconPinFill
		}
	}
	if wincColoredIconBtn(c, p, "psb-action:"+key, glyph, 21, tint, action.Label+" · "+title) {
		a.executePluginAction(pluginID, godeplugin.ActionExecuteParams{ActionID: action.ID, DocumentURI: uri, ItemID: id, Payload: action.Payload})
	}
}

func (a *App) pluginItemMenu(row ui.Element, st *pluginSidebarViewState, item godeplugin.ViewItem, c *ui.Context) {
	if len(item.ContextActions) == 0 {
		return
	}
	row.ContextMenu(func(m *ui.Menu) {
		for _, act := range item.ContextActions {
			if m.Item(act.Label).Chosen() {
				if act.ID == "open_browser" && strings.TrimSpace(act.Payload) != "" {
					if safeURL, ok := validatePluginMarkdownURL(act.Payload); ok {
						c.Services().OpenURL(safeURL)
					} else {
						a.notifyToast(st.PluginID, a.tr("已拦截不安全的外部链接协议", "Blocked unsafe external URL scheme"), "warn")
					}
				} else {
					a.executePluginAction(st.PluginID, godeplugin.ActionExecuteParams{ActionID: act.ID, DocumentURI: item.DocumentURI, ItemID: item.ID, Payload: act.Payload})
				}
			}
		}
	})
}

func sidebarBadge(c *ui.Context, p theme.Palette, item godeplugin.ViewItem, limit float32) {
	if item.Badge == "" {
		return
	}
	bg, fg := pluginToneColors(p, item.BadgeTone)
	ui.Row(c).Height(18).MaxWidth(limit).Padding(0, 5).Shrink(0).Center().Radius(4).Background(bg).Tooltip(item.Badge).Children(func() {
		ui.Text(c, item.Badge).FontSize(10).Bold().TextColor(fg).SingleLine().MinWidth(0).Ellipsis("…")
	})
}

func (a *App) pluginIssueCard(c *ui.Context, p theme.Palette, st *pluginSidebarViewState, key string, item godeplugin.ViewItem, active bool) {
	card := item.Card
	row := ui.Column(c.Key(key)).FillWidth().Padding(8, 9).Gap(4).Radius(6).Cursor(ui.CursorPointer).Label(item.Title).Tooltip(item.Title + "\n" + item.Subtitle)
	if active {
		row.Background(p.Accent.Alpha(.13)).BorderWidth(1).BorderColor(p.Accent.Alpha(.4))
	} else {
		row.BorderWidth(0, 0, 1, 0).BorderColor(p.Border)
		if row.Hovered() {
			row.Background(p.Hover)
		}
	}
	row.Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(5).Children(func() {
			tint := p.Accent
			if item.Icon == "bug" {
				tint = p.Error
			}
			theme.DrawIcon(c, mapPluginIcon(item.Icon), 13, tint)
			fg := p.TextMuted
			if active {
				fg = p.Accent
			}
			ui.Text(c, card.Key).MinWidth(0).Grow(1).FontSize(11).TextColor(fg).SingleLine().Ellipsis("…")
			sidebarBadge(c, p, item, a.sidebarWidth*.37)
		})
		sidebarText(c, p, strings.TrimPrefix(item.Title, card.Key+" "), st.Query, 12.5, p.Text).FillWidth().Wrap().MaxLines(2).Ellipsis("…")
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			if card.Priority != "" {
				_, fg := pluginToneColors(p, card.PriorityTone)
				ui.Text(c, card.Priority).MaxWidth(a.sidebarWidth * .24).FontSize(11).TextColor(fg).SingleLine().Ellipsis("…")
			}
			if card.Deadline != "" {
				_, fg := pluginToneColors(p, card.DeadlineTone)
				ui.Text(c, card.Deadline).MinWidth(0).FontSize(11).TextColor(fg).SingleLine().Ellipsis("…")
			}
			ui.Box(c).Grow(1)
			if a.sidebarWidth >= 225 && card.Remaining != "" {
				ui.Text(c, card.Remaining).MinWidth(0).FontSize(11).TextColor(p.TextDim).SingleLine().Ellipsis("…")
			}
		})
	})
	a.pluginItemMenu(row, st, item, c)
	if row.Clicked() {
		switch {
		case item.ClickAction != nil && strings.TrimSpace(item.ClickAction.ID) != "":
			st.SelectedItemID = item.ID
			a.executePluginAction(st.PluginID, godeplugin.ActionExecuteParams{
				ActionID:    item.ClickAction.ID,
				DocumentURI: item.DocumentURI,
				ItemID:      item.ID,
				Payload:     item.ClickAction.Payload,
			})
		case item.DocumentURI != "":
			st.SelectedItemID = ""
			a.openPluginDocument(item.DocumentURI, false)
		}
	}
}

func (a *App) pluginItemSection(c *ui.Context, p theme.Palette, st *pluginSidebarViewState, key string, item godeplugin.ViewItem, depth int) {
	section := item.Section
	expanded, known := st.Expanded[item.ID]
	if !known {
		expanded = !section.Collapsed
		st.Expanded[item.ID] = expanded
	}
	take := len(section.Items)
	canExpand := section.Preview > 0 && take > section.Preview
	if canExpand && !st.showAll[item.ID] {
		take = section.Preview
	}
	ui.Row(c.Key(key)).FillWidth().Padding(4, 2, 1, 2).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).AlignItems(ui.Center).Gap(4).Children(func() {
		row := ui.Row(c.Key(key + ":heading")).Grow(1).MinWidth(0).Height(25).AlignItems(ui.Center).Gap(5).Label(item.Title).Cursor(ui.CursorPointer)
		if row.Hovered() {
			row.Background(p.Hover).Radius(theme.RadiusRow)
		}
		row.Children(func() {
			chevron := theme.IconChevR
			if expanded {
				chevron = theme.IconChevD
			}
			theme.DrawIcon(c, chevron, 10, p.TextDim)
			fg := p.Accent
			if item.Icon == "star" {
				fg = p.Warning
			}
			theme.DrawIcon(c, mapPluginIcon(item.Icon), 13, fg)
			ui.Text(c, item.Title).FontSize(11.5).TextColor(p.TextMuted).MinWidth(0).SingleLine().Ellipsis("…")
			if take > 0 && a.sidebarWidth >= 230 {
				ui.Textf(c, "%d", len(section.Items)).FontSize(10.5).TextColor(p.TextDim).Shrink(0)
			}
		})
		a.pluginItemMenu(row, st, item, c)
		if row.Clicked() {
			if item.HasChildren {
				a.togglePluginTreeNode(st, item)
			} else {
				st.Expanded[item.ID] = !expanded
			}
		}
		if expanded && canExpand {
			label := a.tr("全部", "All")
			if st.showAll[item.ID] {
				label = a.tr("收起", "Less")
			}
			if sidebarChip(c, p, key+":all", label, false) {
				st.showAll[item.ID] = !st.showAll[item.ID]
			}
		}
		if item.OpenFilter != "" && sidebarChip(c, p, key+":manage", a.tr("管理", "Manage"), false) {
			a.selectPluginFilter(st, item.OpenFilter)
		}
	})
	if !expanded {
		return
	}
	if take == 0 && item.Subtitle != "" {
		ui.Text(c, item.Subtitle).FillWidth().Padding(3, 5, 6, 16).FontSize(11).TextColor(p.TextDim).Wrap()
	}
	for _, child := range section.Items[:take] {
		a.renderPluginTreeItem(c, p, st, child, depth+1, key)
	}
}

func (a *App) renderPluginTreeItem(c *ui.Context, p theme.Palette, st *pluginSidebarViewState, item godeplugin.ViewItem, depth int, parent string) {
	if depth > 32 {
		return
	}
	key := parent + "/psb:" + st.PluginID + ":" + st.Tab + ":" + item.ID
	active := (item.DocumentURI != "" && a.plugins.activeTabKey == "pdoc:"+item.DocumentURI) ||
		(item.ClickAction != nil && strings.TrimSpace(item.ClickAction.ID) != "" && st.SelectedItemID == item.ID && strings.HasPrefix(a.plugins.activeTabKey, "surface:"+st.PluginID+"/"))
	pad := min(float32(6+depth*11), a.sidebarWidth*.34)
	switch {
	case item.Section != nil:
		a.pluginItemSection(c, p, st, key, item, depth)
	case item.Card != nil:
		a.pluginIssueCard(c, p, st, key, item, active)
	default:
		wrap := ui.Row(c.Key(key)).FillWidth().Padding(1, 3, 1, pad).Gap(3).AlignItems(ui.Center).Radius(theme.RadiusRow)
		if active {
			wrap.Background(p.Selected)
		} else if wrap.Hovered() {
			wrap.Background(p.Hover)
		}
		wrap.Children(func() {
			if item.HasChildren {
				arrow := theme.IconChevR
				label := a.tr("展开", "Expand")
				if st.Expanded[item.ID] {
					arrow = theme.IconChevD
					label = a.tr("收起", "Collapse")
				}
				if wincIconBtn(c, p, key+":expand", arrow, 16, false, false, label+" · "+item.Title) {
					a.togglePluginTreeNode(st, item)
				}
			}
			row := ui.Row(c.Key(key+":body")).Grow(1).MinWidth(0).Padding(5, 0).Gap(6).AlignItems(ui.Center).Label(item.Title).Cursor(ui.CursorPointer).Tooltip(strings.TrimSpace(item.Title + "\n" + item.Subtitle))
			row.Children(func() {
				fg := p.TextMuted
				if item.BadgeTone != "" {
					_, fg = pluginToneColors(p, item.BadgeTone)
				} else if item.Icon == "doc" || item.Icon == "folder" {
					fg = p.Accent
				}
				if item.Icon == "status" {
					scheduleStatus(c, p, item.BadgeTone)
				} else {
					theme.DrawIcon(c, mapPluginIcon(item.Icon), 13, fg)
				}
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					color := p.Text
					if active {
						color = p.Accent
					}
					sidebarText(c, p, item.Title, st.Query, 12, color).FillWidth().SingleLine().Ellipsis("…")
					if item.Subtitle != "" {
						sub := sidebarText(c, p, item.Subtitle, st.Query, 10.8, p.TextDim).FillWidth().Ellipsis("…")
						if item.QuickAction != nil {
							sub.Wrap().MaxLines(2)
						} else {
							sub.SingleLine()
						}
					}
				})
				if a.sidebarWidth >= 220 || item.QuickAction == nil {
					sidebarBadge(c, p, item, a.sidebarWidth*.32)
				}
			})
			a.pluginItemMenu(row, st, item, c)
			if row.Clicked() {
				switch {
				case item.ClickAction != nil && strings.TrimSpace(item.ClickAction.ID) != "":
					st.SelectedItemID = item.ID
					a.executePluginAction(st.PluginID, godeplugin.ActionExecuteParams{
						ActionID:    item.ClickAction.ID,
						DocumentURI: item.DocumentURI,
						ItemID:      item.ID,
						Payload:     item.ClickAction.Payload,
					})
				case item.DocumentURI != "":
					st.SelectedItemID = ""
					a.openPluginDocument(item.DocumentURI, false)
				case item.HasChildren:
					a.togglePluginTreeNode(st, item)
				case item.OpenFilter != "":
					a.selectPluginFilter(st, item.OpenFilter)
				}
			}
			a.pluginQuickAction(c, p, key, st.PluginID, item.DocumentURI, item.ID, item.Title, item.QuickAction)
		})
	}
	if !item.HasChildren || !st.Expanded[item.ID] {
		return
	}
	children, loaded := st.Children[item.ID]
	if !loaded && !st.ChildLoad[item.ID] && !st.Loading {
		a.loadPluginChildren(st, item.ID, false)
	}
	for _, child := range children {
		a.renderPluginTreeItem(c, p, st, child, depth+1, key)
	}
	switch {
	case st.ChildLoad[item.ID]:
		ui.Text(c, a.tr("正在加载…", "Loading…")).Padding(2, 8, 2, pad+12).FontSize(11).TextColor(p.TextDim)
	case st.childCursors[item.ID] != "":
		if sidebarChip(c, p, key+":more", a.tr("加载更多", "Load More"), false) {
			a.loadPluginChildren(st, item.ID, true)
		}
	case loaded && len(children) == 0:
		ui.Text(c, a.tr("暂无内容", "No results")).Padding(2, 8, 2, pad+12).FontSize(11).TextColor(p.TextDim)
	}
}
