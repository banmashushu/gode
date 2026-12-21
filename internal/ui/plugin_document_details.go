package ui

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

func (a *App) openLinkedPluginItem(pluginID string, item godeplugin.LinkedItem) {
	if item.SidebarTab != "" {
		if st := a.plugins.sidebars[a.plugins.activeSidebarKey]; st != nil && st.PluginID == pluginID && st.Result != nil {
			for _, tab := range st.Result.Tabs {
				if tab.ID == item.SidebarTab && tab.ID != st.Tab {
					a.switchPluginTab(st, tab.ID)
					break
				}
			}
		}
	}
	if item.ClickAction != nil && strings.TrimSpace(item.ClickAction.ID) != "" {
		a.executePluginAction(pluginID, godeplugin.ActionExecuteParams{
			ActionID:    item.ClickAction.ID,
			DocumentURI: item.DocumentURI,
			Payload:     item.ClickAction.Payload,
		})
		return
	}
	if item.DocumentURI != "" {
		a.openPluginDocument(item.DocumentURI, false)
	}
}

func (a *App) pluginDetailsHeader(c *ui.Context, p theme.Palette, pt *pluginDocTab) {
	doc := pt.View
	d := doc.Details
	ui.Column(c).FillWidth().Shrink(0).Padding(10, 20, 12, 20).Gap(8).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			theme.DrawIcon(c, theme.IconBook, 14, p.Accent)
			ui.Text(c, doc.KindBadge).TextColor(p.TextMuted).FontSize(11.5).MinWidth(0).SingleLine().Ellipsis("…")
			if d.Heading != "" {
				theme.DrawIcon(c, theme.IconChevR, 11, p.TextDim)
				ui.Text(c, doc.TabTitle).FontSize(11.5).TextColor(p.TextMuted).MinWidth(0).SingleLine().Ellipsis("…")
			}
			if pt.Loading {
				wincSpinner(c, 11, p.TextMuted)
			}
			ui.Box(c).Grow(1)
			a.pluginQuickAction(c, p, "doc:"+pt.Key, pt.PluginID, doc.URI, "", doc.Title, d.QuickAction)
			if wincIconBtn(c, p, "pdoc-toggle", theme.IconDockR, 24, pt.TOCOpen, false, a.tr("目录和详情", "Outline and Details")) {
				pt.TOCOpen = !pt.TOCOpen
			}
			if doc.ExternalURL != "" && wincIconBtn(c, p, "pdoc-browser", theme.IconOpenExternal, 24, false, false, a.tr("浏览器打开", "Open in Browser")) {
				c.Services().OpenURL(doc.ExternalURL)
			}
		})
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(9).Children(func() {
			title := doc.Title
			if d.Heading != "" {
				title = strings.TrimPrefix(title, doc.TabTitle+" ")
			}
			ui.Text(c, title).FontSize(19).Bold().TextColor(p.Text).MinWidth(0).Wrap().MaxLines(2).Ellipsis("…").Tooltip(doc.Title)
			if d.Heading != "" && len(doc.Meta) > 0 {
				m := doc.Meta[0]
				sidebarBadge(c, p, godeplugin.ViewItem{Badge: m.Value, BadgeTone: m.Tone}, 112)
			}
		})
		ui.Row(c).FillWidth().Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
			if d.Heading == "" {
				for _, m := range doc.Meta {
					label := m.Label + " " + m.Value
					ui.Text(c, label).SingleLine().MaxWidth(220).Ellipsis("…").FontSize(11.5).TextColor(p.TextMuted).Tooltip(label)
				}
				ui.Box(c).Grow(1)
			}
			for _, act := range doc.Actions {
				busy := a.isPluginActionPending(pt.PluginID, doc.URI, act.ID) || (pt.Loading && act.ID == "refresh")
				if wincPillBtnBusy(c, p, "pdoc-act-"+act.ID, act.Label, act.Primary, busy) {
					a.executePluginAction(pt.PluginID, godeplugin.ActionExecuteParams{ActionID: act.ID, DocumentURI: doc.URI, Payload: act.Payload})
				}
			}
		})
	})
}

func (a *App) pluginDocDetails(c *ui.Context, p theme.Palette, pt *pluginDocTab) {
	doc := pt.View
	d := doc.Details
	ui.Column(c).FillWidth().Gap(8).Padding(10, 9).Children(func() {
		if d.Heading != "" {
			ui.Text(c, d.Heading).FontSize(13).TextColor(p.Text).Bold()
			for i, m := range doc.Meta {
				ui.Row(c.Key(fmt.Sprintf("pdoc-info:%d", i))).FillWidth().AlignItems(ui.Center).Gap(5).Padding(3, 0).Children(func() {
					ui.Text(c, m.Label).Width(55).Shrink(0).FontSize(11.5).TextColor(p.TextDim).SingleLine().Ellipsis("…")
					fg := p.Text
					if m.Tone != "" {
						_, fg = pluginToneColors(p, m.Tone)
					}
					ui.Text(c, m.Value).MinWidth(0).Grow(1).FontSize(11.5).TextColor(fg).Wrap().MaxLines(2).Ellipsis("…").Tooltip(m.Value)
				})
			}
		}
		if action := a.pluginTimeDetailsPending(c, p, doc, pt.PluginID); action != nil {
			a.executePluginAction(pt.PluginID, godeplugin.ActionExecuteParams{ActionID: action.ID, DocumentURI: doc.URI, Payload: action.Payload})
		}
		if len(d.Related) > 0 {
			ui.Text(c, a.tr("关联工单", "Linked Issues")).Padding(9, 0, 0, 0).FontSize(12.5).Bold().TextColor(p.Text)
			for _, link := range d.Related {
				row := ui.Column(c.Key("related:"+link.ID)).Gap(4).FillWidth().Padding(6, 4).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
				if row.Hovered() {
					row.Background(p.Hover)
				}
				row.Children(func() {
					ui.Text(c, link.Title).SingleLine().FontSize(11.5).TextColor(p.Accent).Ellipsis("…")
					if link.Subtitle != "" {
						ui.Text(c, link.Subtitle).FontSize(11.5).TextColor(p.TextMuted).Wrap().MaxLines(2).Ellipsis("…").Tooltip(link.Subtitle)
					}
				})
				if row.Clicked() {
					a.openLinkedPluginItem(pt.PluginID, link)
				}
			}
		}
	})
}

// The plugin owns the action (including label, payload and confirmation).
// Bind only to an action already exposed by this document's toolbar.
func (a *App) pluginTimeDetails(c *ui.Context, p theme.Palette, doc *godeplugin.DocumentView) *godeplugin.ActionButton {
	return a.pluginTimeDetailsPending(c, p, doc, "")
}

func (a *App) pluginTimeDetailsPending(c *ui.Context, p theme.Palette, doc *godeplugin.DocumentView, pluginID string) *godeplugin.ActionButton {
	d := doc.Details
	var action *godeplugin.ActionButton
	if d.ProgressActionID != "" {
		for i := range doc.Actions {
			if doc.Actions[i].ID == d.ProgressActionID {
				action = &doc.Actions[i]
				break
			}
		}
	}
	if action == nil && d.Estimate == "" && d.Spent == "" && d.Remaining == "" {
		return nil
	}

	busy := action != nil && pluginID != "" && a.isPluginActionPending(pluginID, doc.URI, action.ID)
	var area ui.Element
	if action != nil {
		area = ui.ButtonBase(c.Key("pdoc-progress")).Label(a.tr("工时", "Time") + " · " + action.Label).
			Tooltip(action.Label).Radius(theme.RadiusRow)
		if busy {
			area.Cursor(ui.CursorDefault).Opacity(0.84)
		} else {
			area.Cursor(ui.CursorPointer)
			if area.Pressed() {
				area.Background(p.Selected)
			} else if area.Hovered() {
				area.Background(p.Hover)
			}
		}
	} else {
		area = ui.Box(c)
	}
	area.FillWidth().BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		ui.Column(c).FillWidth().Gap(8).Padding(7, 4).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(5).Children(func() {
				ui.Text(c, a.tr("工时", "Time")).FontSize(12.5).Bold().TextColor(p.Text).Shrink(0)
				if d.Estimate != "" {
					estimate := a.tr("预估 ", "Estimate ") + d.Estimate
					ui.Text(c, estimate).MinWidth(0).SingleLine().Ellipsis("…").FontSize(11.5).TextColor(p.TextMuted)
				}
				ui.Box(c).Grow(1)
				if action != nil {
					ui.Row(c).Height(22).MaxWidthPercent(52).MinWidth(0).Padding(0, 6).Gap(3).Radius(5).AlignItems(ui.Center).Background(p.Accent.Alpha(0.12)).Children(func() {
						if busy {
							wincSpinner(c, 11, p.Accent)
						} else {
							theme.DrawIcon(c, theme.IconPlus, 12, p.Accent)
						}
						ui.Text(c, action.Label).FontSize(11.5).TextColor(p.Accent).SingleLine().Ellipsis("…").MinWidth(0)
					})
				}
			})
			if d.Estimate != "" {
				ui.Row(c).FillWidth().Height(5).Radius(3).Background(p.Border).Children(func() {
					ui.Box(c).WidthPercent(min(100, max(0, d.Progress*100))).Height(5).Radius(3).Background(p.Accent)
				})
			}
			ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
				if d.Spent != "" {
					ui.Text(c, a.tr("已登记 ", "Logged ")+d.Spent).FontSize(11).TextColor(p.Accent)
				}
				ui.Box(c).Grow(1)
				if d.Remaining != "" {
					ui.Text(c, a.tr("剩余 ", "Left ")+d.Remaining).FontSize(11).TextColor(p.TextMuted)
				}
			})
		})
	})
	if action != nil && !busy && area.Clicked() {
		return action
	}
	return nil
}
