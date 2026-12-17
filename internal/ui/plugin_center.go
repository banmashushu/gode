package ui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
)

const (
	centerAll    = "all"
	centerPins   = "pins"
	centerRecent = "recent"
)

func (a *App) centerTitle() string {
	page := a.navigation.page
	switch page {
	case centerAll:
		return a.tr("全部插件", "All Plugins")
	case centerPins:
		return a.tr("已固定", "Pinned")
	case centerRecent:
		return a.tr("最近使用", "Recent")
	}
	if category, ok := strings.CutPrefix(page, "group:"); ok {
		return a.toolCategory(category)
	}
	if id, ok := strings.CutPrefix(page, "plugin:"); ok {
		for _, t := range a.toolCatalog().primary {
			if t.ref.PluginID == id {
				return t.plugin
			}
		}
	}
	return a.sidebarTitle(sidebarPlugins)
}

// Search only local metadata. Prefer matches in the action or view title to
// matches in a plugin description, even before the first sidebar query.
func (a *App) centerResults() []pluginTool {
	n, cat := &a.navigation, a.toolCatalog()
	if query := strings.ToLower(strings.TrimSpace(n.query)); query != "" {
		if n.matched != nil && n.search == query {
			return n.matched
		}
		terms := strings.Fields(query)
		n.search = query
		n.matched = make([]pluginTool, 0)
		var titles, others []pluginTool
		for _, t := range cat.tools {
			exact, match := true, true
			for _, term := range terms {
				if !strings.Contains(strings.ToLower(t.name), term) {
					exact = false
				}
				if !strings.Contains(t.keywords, term) {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			switch {
			case !exact:
				others = append(others, t)
			case t.ref.CommandID != "":
				n.matched = append(n.matched, t)
			default:
				titles = append(titles, t)
			}
		}
		n.matched = append(n.matched, titles...)
		n.matched = append(n.matched, others...)
		return n.matched
	}
	switch n.page {
	case centerPins:
		return a.visibleTools(n.pins, nil)
	case centerRecent:
		return a.visibleTools(n.recent, nil)
	case centerAll:
		return cat.primary
	}
	if group, ok := strings.CutPrefix(n.page, "group:"); ok {
		return cat.groups[group]
	}
	if id, ok := strings.CutPrefix(n.page, "plugin:"); ok {
		var items []pluginTool
		for _, t := range cat.tools {
			if t.ref.PluginID == id && (t.ref.ViewID != "" || t.ref.CommandID != "" || t.ref.PanelID != "") {
				items = append(items, t)
			}
		}
		return items
	}
	return nil
}

func (a *App) pluginCenter(c *ui.Context, p theme.Palette) {
	n, cat := &a.navigation, a.toolCatalog()
	ui.Column(c.Key("plugin-center")).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
		ui.Row(c).FillWidth().Height(36).Shrink(0).Padding(0, 8, 0, 10).Gap(5).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			if n.page != "" || n.query != "" {
				if wincIconBtn(c, p, "center-back", theme.IconBack, 22, false, false, a.tr("返回插件中心", "Back to Plugin Center")) {
					a.centerPage("")
				}
			}
			ui.Text(c, a.centerTitle()).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").FontSize(12).Bold().TextColor(p.Text)
			if n.page == "" {
				ui.Textf(c, a.tr("%d 个已启用", "%d enabled"), len(cat.primary)).FontSize(11).SingleLine().TextColor(p.TextMuted)
			} else if id, ok := strings.CutPrefix(n.page, "plugin:"); ok {
				if wincIconBtn(c, p, "center-plugin-settings", theme.IconSliders, 22, false, false, a.tr("插件配置", "Plugin Settings")) {
					a.openPluginSettings(id)
				}
			}
		})
		var input ui.Element
		old := n.query
		ui.Row(c).FillWidth().Padding(7, 8, 7, 8).Shrink(0).Children(func() {
			input = ui.SearchField(c.Key("center-search"), &n.query).Grow(1).MinWidth(0).Placeholder(a.tr("搜索插件或功能", "Search plugins or tools"))
			if n.focusSearch {
				input.Focus()
				n.focusSearch = false
			}
		})
		if n.query != old {
			n.selected = 0
			n.results.ScrollTo(0, ui.Start)
		}
		if input.Shortcut(0, ui.KeyEscape) {
			if n.query != "" {
				n.query = ""
				n.selected = 0
			} else if n.page != "" {
				a.centerPage("")
			} else {
				a.showSidebar = false
			}
		}
		if n.page == "" && strings.TrimSpace(n.query) == "" {
			a.centerHome(c, p, cat)
		} else {
			rows := a.centerResults()
			if id, detail := strings.CutPrefix(n.page, "plugin:"); detail && strings.TrimSpace(n.query) == "" && len(cat.editorOnly[id]) != 0 {
				ui.Scroll(c.Key("center-editors:" + id)).FillWidth().Grow(1).MinHeight(0).Clip().Children(func() {
					ui.Column(c).FillWidth().Padding(8, 12).Gap(10).Children(func() {
						ui.Text(c, a.tr("在文件树中右键点击文件，选择「打开方式」，再选择下方的编辑器。", "Right-click a file in the tree, choose Open With, then select an editor listed below.")).Wrap().FillWidth().FontSize(12).TextColor(p.TextMuted)
						for _, editor := range cat.editorOnly[id] {
							ui.Column(c.Key(editor.ID)).FillWidth().Gap(4).Padding(10).Radius(theme.RadiusCard).Background(p.GroupBg).Children(func() {
								ui.Text(c, editor.Title).FillWidth().Wrap().Bold().FontSize(12).TextColor(p.Text)
								ui.Text(c, strings.Join(editor.Extensions, ", ")).FillWidth().Wrap().FontSize(11.5).TextColor(p.TextMuted)
							})
						}
					})
				})
			} else if len(rows) == 0 {
				ui.Column(c).Grow(1).FillWidth().Padding(15, 12).Children(func() {
					ui.Text(c, a.tr("没有匹配的插件或功能", "No matching plugins or tools")).FontSize(12).TextColor(p.TextMuted).Wrap()
				})
			} else {
				n.selected = max(0, min(n.selected, len(rows)-1))
				move := 0
				if input.Shortcut(0, ui.KeyDown) {
					move = 1
				} else if input.Shortcut(0, ui.KeyUp) {
					move = -1
				}
				if move != 0 {
					n.selected = (n.selected + move + len(rows)) % len(rows)
					n.results.ScrollIntoView(n.selected)
				}
				if input.Submitted() {
					a.openTool(rows[n.selected].ref)
				}
				n.results.Key = func(i int) any { return rows[i].ref }
				ui.List(c.Key("center-results"), &n.results, len(rows), func(i int) {
					a.centerToolRow(c, p, rows[i], input.Focused() && n.selected == i, n.page == centerPins && n.query == "")
				}).FillWidth().MinHeight(0).Grow(1)
			}
		}
		ui.Row(c).Height(35).AlignItems(ui.Center).Shrink(0).Padding(0, 7).FillWidth().BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
			marketLabel := a.tr("插件市场", "Marketplace")
			if n := a.pluginUpdateCount(); n > 0 {
				marketLabel = fmt.Sprintf(a.tr("插件市场 · %d 可更新", "Marketplace · %d"), n)
			}
			if wincPillBtn(c, p, "center-market", marketLabel, false) {
				a.plugins.market.SubTab = "discover"
				a.openSettings("plugins")
			}
			ui.Box(c).Grow(1)
			if wincIconBtn(c, p, "center-installed", theme.IconSliders, 24, false, false, a.tr("管理已安装插件", "Manage Installed Plugins")) {
				a.plugins.market.SubTab = "installed"
				a.openSettings("plugins")
			}
		})
	})
}

func categoryIcon(category string) theme.IconSpec {
	switch category {
	case "editor":
		return theme.IconCode
	case "collaboration":
		return theme.IconBook
	case "ai":
		return theme.IconAI
	case "git":
		return theme.IconGit
	case "database", "data":
		return theme.IconDatabase
	case "development":
		return theme.IconCode
	case "productivity":
		return theme.IconCheck
	default:
		return theme.IconFolder
	}
}

func (a *App) centerHome(c *ui.Context, p theme.Palette, cat *toolCatalog) {
	n := &a.navigation
	ui.Scroll(c.Key("center-home")).FillWidth().Grow(1).MinHeight(0).Clip().Children(func() {
		ui.Column(c).FillWidth().Padding(0, 6, 8, 6).Children(func() {
			section := func(label, link, page string) {
				ui.Row(c.Key("center-section-"+page)).Height(29).FillWidth().Padding(0, 5).AlignItems(ui.Center).Children(func() {
					ui.Text(c, label).SingleLine().MinWidth(0).Ellipsis("…").Grow(1).FontSize(11).TextColor(p.TextMuted)
					btn := ui.Row(c).Height(23).AlignItems(ui.Center).Gap(2).Padding(0, 3).Radius(4).Cursor(ui.CursorPointer)
					if btn.Hovered() {
						btn.Background(p.Hover)
					}
					btn.Children(func() {
						ui.Text(c, link).SingleLine().FontSize(11.5).TextColor(p.Accent)
						theme.DrawIcon(c, theme.IconChevR, 10, p.Accent)
					})
					if btn.Clicked() {
						a.centerPage(page)
					}
				})
			}
			pins := a.visibleTools(n.pins, nil)
			section(a.tr("已固定", "Pinned"), a.tr("管理", "Manage"), centerPins)
			if len(pins) == 0 {
				ui.Text(c, a.tr("点击图钉，将常用入口固定到竖栏。", "Pin a tool to keep it on the rail.")).FontSize(11.5).TextColor(p.TextDim).Wrap().Margin(3, 5, 8, 5)
			}
			for _, t := range pins[:min(len(pins), 4)] {
				a.centerToolRow(c, p, t, false, false)
			}
			recents := a.visibleTools(n.recent, n.pins)
			if len(recents) > 0 {
				section(a.tr("最近使用", "Recent"), a.tr("记录", "History"), centerRecent)
				for _, t := range recents[:min(len(recents), 3)] {
					a.centerToolRow(c, p, t, false, false)
				}
			}
			all := fmt.Sprintf(a.tr("全部 %d", "All %d"), len(cat.primary))
			if len(cat.primary) > 0 && len(cat.primary) <= 4 {
				// A small installation should be usable directly without a second menu.
				section(a.tr("可用插件", "Available"), all, centerAll)
				for _, t := range cat.primary {
					if !slices.Contains(n.pins, t.ref) && !slices.ContainsFunc(recents[:min(len(recents), 3)], func(r pluginTool) bool { return r.ref == t.ref }) {
						a.centerToolRow(c, p, t, false, false)
					}
				}
				return
			}
			section(a.tr("按类别浏览", "Categories"), all, centerAll)
			if len(cat.primary) == 0 {
				ui.Text(c, a.tr("还没有启用的插件。可在插件市场安装或启用。", "Install or enable a plugin in Marketplace.")).Wrap().FontSize(12).TextColor(p.TextMuted).Margin(3, 5)
			}
			for _, group := range cat.categories {
				row := ui.Row(c.Key("center-group:"+group)).Height(32).FillWidth().Padding(0, 6).AlignItems(ui.Center).Gap(6).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
				if row.Hovered() {
					row.Background(p.Hover)
				}
				row.Children(func() {
					theme.DrawIcon(c, categoryIcon(group), 14, p.TextMuted)
					ui.Text(c, a.toolCategory(group)).Grow(1).MinWidth(0).Ellipsis("…").SingleLine().FontSize(12).TextColor(p.Text)
					ui.Textf(c, "%d", len(cat.groups[group])).FontSize(11).TextColor(p.TextMuted)
					theme.DrawIcon(c, theme.IconChevR, 11, p.TextDim)
				})
				if row.Clicked() {
					a.centerPage("group:" + group)
				}
			}
		})
	})
}

func (a *App) toolPinButton(c *ui.Context, p theme.Palette, t pluginTool) {
	n := &a.navigation
	pinned := slices.Contains(n.pins, t.ref)
	pic, tip := theme.IconPin, a.tr("固定到竖栏 · ", "Pin to Rail · ")
	if pinned {
		pic, tip = theme.IconPinFill, a.tr("取消固定 · ", "Unpin · ")
	}
	if wincIconBtn(c, p, "pin:"+toolKey(t.ref), pic, 23, pinned, false, tip+t.name) {
		n.togglePin(t.ref)
	}
}

func (a *App) centerToolRow(c *ui.Context, p theme.Palette, t pluginTool, selected, manage bool) {
	ref := t.ref
	detail := ref.ViewID == "" && ref.CommandID == "" && ref.PanelID == ""
	height := float32(34)
	caption := ""
	if strings.TrimSpace(a.navigation.query) != "" || t.ref.CommandID != "" || t.ref.TabID != "" {
		kind := a.tr("插件", "Plugin")
		if t.ref.CommandID != "" {
			kind = a.tr("命令", "Command")
		} else if t.ref.PanelID != "" {
			kind = a.tr("面板", "Panel")
		} else if t.ref.TabID != "" {
			kind = a.tr("标签", "Tab")
		}
		caption = kind + " · " + t.plugin
		height = 42
	}
	row := ui.Row(c.Key("tool:"+toolKey(ref))).FillWidth().Height(height).Shrink(0).Padding(0, 4).Gap(2).AlignItems(ui.Center).Radius(theme.RadiusRow)
	if selected {
		row.Background(p.Selected)
	} else if row.Hovered() {
		row.Background(p.Hover)
	}
	row.Children(func() {
		if manage {
			a.railPinDrag(c, p, row, ref)
		}
		open := ui.Row(c).Grow(1).MinWidth(0).Height(height-2).AlignItems(ui.Center).Gap(6).Padding(0, 3).Cursor(ui.CursorPointer).Radius(theme.RadiusRow).Tooltip(t.plugin + " · " + t.name)
		open.Children(func() {
			theme.DrawIcon(c, t.glyph(), 15, t.tint(p))
			ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
				ui.Text(c, t.name).SingleLine().FillWidth().Ellipsis("…").FontSize(12).TextColor(p.Text)
				if caption != "" {
					ui.Text(c, caption).SingleLine().FillWidth().Ellipsis("…").FontSize(10.5).TextColor(p.TextDim)
				}
			})
		})
		if open.Clicked() {
			a.openTool(ref)
		}
		if !detail {
			a.toolPinButton(c, p, t)
			row.ContextMenu(func(m *ui.Menu) { a.pinMenu(m, ref) })
		}
		if detail || (ref.ViewID != "" && ref.TabID == "" && !manage && !strings.HasPrefix(a.navigation.page, "plugin:")) {
			if wincIconBtn(c, p, "features", theme.IconChevR, 22, false, false, a.tr("查看功能 · ", "Show tools · ")+t.plugin) {
				a.centerPage("plugin:" + ref.PluginID)
			}
		}
	})
}
