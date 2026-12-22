package ui

import (
	"runtime"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"gode/internal/keymap"
	"gode/internal/theme"
)

// topBarLeftInset reserves space at the start of the unified top bar for
// native macOS traffic lights while collapsing cleanly in fullscreen and on
// platforms without left window controls.
func topBarLeftInset(c *ui.Context) float32 {
	left := c.TitleBar().Left
	if left > 0 {
		if runtime.GOOS == "darwin" {
			left = max(70, left)
		}
		return left + 12
	}
	return 10
}

func (a *App) sidebarToggle(c *ui.Context, p theme.Palette) {
	hint := a.withShortcutHint(a.tr("展开/收起侧边栏", "Toggle Sidebar"), keymap.ActionToggleSidebar)
	active := a.showSidebar && !(a.showGitLog && a.gitLogMax)
	if wincIconBtn(c, p, "pinned-sb-toggle", theme.IconSidebar, 24, active, false, hint) {
		if a.showGitLog && a.gitLogMax {
			a.gitLogMax = false
			a.showSidebar = true
		} else {
			a.showSidebar = !a.showSidebar
		}
	}
}

func (a *App) sidebarTitle(tab int) string {
	switch tab {
	case sidebarSearch:
		return a.tr("搜索", "Search")
	case sidebarGit:
		return "Git"
	case sidebarDependencies:
		return a.tr("依赖与构建", "Dependencies")
	case sidebarPlugins:
		return a.tr("插件中心", "Plugin Center")
	case sidebarAgents:
		return a.tr("并行任务", "Agents")
	default:
		return a.tr("文件", "Files")
	}
}

type railDrag struct{ Ref toolRef }

func (a *App) pinMenu(m *ui.Menu, ref toolRef) {
	n := &a.navigation
	if !slices.Contains(n.pins, ref) {
		if m.Item(a.tr("固定到竖栏", "Pin to Activity Rail")).Chosen() {
			n.togglePin(ref)
		}
		return
	}
	live := a.visibleTools(n.pins, nil)
	i := slices.IndexFunc(live, func(t pluginTool) bool { return t.ref == ref })
	if i < 0 {
		return
	}
	if m.Item(a.tr("上移", "Move Up")).Disabled(i == 0).Chosen() && i > 0 {
		n.movePin(ref, live[i-1].ref)
	}
	if m.Item(a.tr("下移", "Move Down")).Disabled(i == len(live)-1).Chosen() && i+1 < len(live) {
		n.movePin(ref, live[i+1].ref)
	}
	m.Separator()
	if m.Item(a.tr("取消固定", "Unpin")).Chosen() {
		n.togglePin(ref)
	}
}

func (a *App) railPinDrag(c *ui.Context, p theme.Palette, el ui.Element, ref toolRef) {
	el.Drag(railDrag{ref})
	if d, ok := ui.DragOver[railDrag](el); ok && d.Ref != ref {
		line := ui.Box(c.Key("rail-insert")).Absolute().Left(2).Right(2).Height(2).Background(p.Accent).Radius(1)
		if slices.Index(a.navigation.pins, d.Ref) < slices.Index(a.navigation.pins, ref) {
			line.Bottom(0)
		} else {
			line.Top(0)
		}
	}
	if d, ok := ui.Drop[railDrag](el); ok {
		a.navigation.movePin(d.Ref, ref)
	}
}

func (a *App) activityRail(c *ui.Context, p theme.Palette) {
	n := &a.navigation
	if id, view, ok := strings.Cut(a.plugins.activeSidebarKey, ":"); ok {
		if _, valid := a.resolveTool(toolRef{PluginID: id, ViewID: view}); !valid {
			a.plugins.activeSidebarKey = ""
			a.sidebarTab = sidebarPlugins
			a.centerPage("")
		}
	}
	rail := ui.Column(c.Key("activity-rail")).Width(theme.ActivityRailWidth).Shrink(0).AlignSelf(ui.Stretch).
		Margin(0, 0, 0, theme.IslandMargin).AlignItems(ui.Center).Clip()
	size := float32(34)
	if height := rail.Bounds().H; height > 0 {
		size = max(19, min(size, (height-40)/8))
	}
	visible := a.showSidebar && !(a.showGitLog && a.gitLogMax)
	active := a.currentRailPin()
	if !visible {
		active = toolRef{}
	}
	rail.Children(func() {
		button := func(key, label, tip string, ic theme.IconSpec, on bool, ref toolRef) bool {
			el := ui.Row(c.Key(key)).Width(34).Height(size).Shrink(0).Margin(2, 0).Center().Radius(theme.RadiusBar).
				Label(label).Tooltip(tip).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
			col := p.TextMuted
			if ref.PluginID != "" {
				if t, ok := a.resolveTool(ref); ok {
					col = t.tint(p)
				}
			}
			if on {
				el.Background(p.Accent.Alpha(0.14)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.25))
				col = p.Accent
			} else if el.Hovered() {
				el.Background(p.Hover)
				col = p.Text
			}
			if ref.PluginID != "" {
				el.ContextMenu(func(m *ui.Menu) { a.pinMenu(m, ref) })
				if n.reveal == ref || (on && n.lastActive != ref) {
					el.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollNearest})
					n.reveal = toolRef{}
				}
			}
			el.Children(func() {
				if ref.PluginID != "" {
					a.railPinDrag(c, p, el, ref)
				}
				if on {
					ui.Box(c).Absolute().Left(-4).Width(3).Height(min(20, size-6)).Radius(2).Background(p.Accent)
				}
				theme.DrawIcon(c, ic, min(size-3, 18), col)
				if key == "rail-agents" && a.hasAgentAttention() {
					ui.Box(c).Absolute().Right(3).Top(3).Width(6).Height(6).Radius(3).Background(p.Warning)
				}
				if key == "rail-git" && a.gitStatus.IsRepo {
					conflict := len(a.gitStatus.Conflicts) > 0
					if conflict || len(a.gitStatus.Staged)+len(a.gitStatus.Unstaged) > 0 {
						dot := p.Accent
						if conflict {
							dot = p.Error
						}
						ui.Box(c).Absolute().Right(3).Top(3).Width(6).Height(6).Radius(3).Background(dot)
					}
				}
			})
			return el.Clicked()
		}
		pick := func(idx int, key string, ic theme.IconSpec, label string) {
			on := visible && a.plugins.activeSidebarKey == "" && a.sidebarTab == idx
			if button(key, label, label, ic, on, toolRef{}) {
				if on {
					a.showSidebar = false
				} else {
					a.focusSidebar(idx)
				}
			}
		}
		pick(sidebarAgents, "rail-agents", theme.IconAI, a.tr("并行任务", "Agents"))
		pick(sidebarFiles, "rail-files", theme.IconFolder, a.tr("文件资源管理器", "Files"))
		pick(sidebarSearch, "rail-search", theme.IconSearch, a.tr("项目全文搜索", "Project Search"))
		pick(sidebarGit, "rail-git", theme.IconGit, a.tr("变更与版本控制", "Git Changes & Pull Requests"))
		pick(sidebarDependencies, "rail-deps", theme.IconCode, a.tr("依赖与构建 (Dependencies)", "Dependencies & Build"))
		divider := func() { ui.Box(c).Width(21).Height(1).Margin(3, 0).Shrink(0).Background(p.Border) }
		divider()
		// Only the user-pinned middle section scrolls. Keep utilities reachable.
		ui.Scroll(c.Key("rail-pins")).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
			ui.Column(c).FillWidth().AlignItems(ui.Center).Children(func() {
				for _, t := range a.visibleTools(n.pins, nil) {
					ref := t.ref
					tip := t.name
					if tip != t.plugin {
						tip = t.plugin + " · " + tip
					}
					if button("rail-pin:"+toolKey(ref), t.name, tip, t.glyph(), active == ref, ref) {
						if active == ref {
							a.showSidebar = false
						} else {
							a.openTool(ref)
						}
					}
				}
			})
		})
		divider()
		center := a.sidebarTitle(sidebarPlugins)
		centerOpen := visible && a.plugins.activeSidebarKey == "" && a.sidebarTab == sidebarPlugins
		if button("rail-center", center, center, theme.IconPluginCenter, centerOpen || (visible && a.plugins.activeSidebarKey != "" && active.PluginID == ""), toolRef{}) {
			if centerOpen && n.query == "" && n.page == "" {
				a.showSidebar = false
			} else {
				a.focusSidebar(sidebarPlugins)
			}
		}
		if button("rail-settings", a.tr("设置", "Settings"), a.withShortcutHint(a.tr("设置", "Settings"), keymap.ActionShowSettings), theme.IconGear, a.settingsOpen, toolRef{}) {
			a.openSettings(a.settingsPage)
		}
	})
	n.lastActive = active
}
