package ui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/plugins"
	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

const (
	sidebarFiles = iota
	sidebarSearch
	sidebarGit
	sidebarDependencies
	sidebarPlugins
	sidebarAgents
)

const maxRecentTools = 12

type toolRef = config.PluginShortcut

// A view opens the drawer. A command is only invoked by an explicit user
// action, never during discovery, filtering or session restoration.
type pluginTool struct {
	ref                          toolRef
	name, plugin, icon, keywords string
}

func (t pluginTool) glyph() theme.IconSpec {
	if t.ref.TabID == "workload" || strings.HasSuffix(t.ref.CommandID, ".workload") {
		return theme.IconWorkload
	}
	if t.ref.CommandID != "" {
		return theme.IconCommand
	}
	return mapPluginIcon(t.icon)
}

func (t pluginTool) tint(p theme.Palette) ui.Color {
	if strings.HasSuffix(t.ref.CommandID, ".workload") || t.ref.TabID == "workload" {
		return p.GitAdd
	}
	switch strings.ToLower(t.icon) {
	case "database", "db":
		return p.Success
	case "alert", "warning":
		return p.Warning
	case "cube", "code":
		return p.AIViolet
	default:
		return p.Accent
	}
}

func toolKey(ref toolRef) string {
	return fmt.Sprintf("%q/%q/%q/%q/%q", ref.PluginID, ref.ViewID, ref.TabID, ref.CommandID, ref.PanelID)
}

type pluginNavigation struct {
	pins, recent       []toolRef
	catalog            *toolCatalog
	page, query        string
	focusSearch        bool
	selected           int
	results            ui.ListState
	search             string
	matched            []pluginTool
	reveal, lastActive toolRef
}

type toolCatalog struct {
	manager    *plugins.Manager
	version    uint64
	byRef      map[toolRef]pluginTool
	tools      []pluginTool
	primary    []pluginTool // one per plugin, even with several views
	editorOnly map[string][]godeplugin.EditorContribution
	groups     map[string][]pluginTool
	categories []string
}

func validShortcuts(refs []toolRef) []toolRef {
	seen := make(map[toolRef]bool, len(refs))
	valid := make([]toolRef, 0, len(refs))
	for _, ref := range refs {
		if ref.PluginID == "" || seen[ref] || (ref.TabID != "" && ref.ViewID == "") || (ref.ViewID != "" && ref.CommandID != "") || ref.PanelID != "" && (ref.CommandID != "" || ref.ViewID != "") {
			continue
		}
		seen[ref] = true
		valid = append(valid, ref)
	}
	return valid
}

func (a *App) restorePluginNavigation(sess *config.WorkspaceSession) {
	a.navigation = pluginNavigation{}
	if sess == nil {
		return
	}
	n := &a.navigation
	n.pins = validShortcuts(sess.SidebarPins)
	n.recent = validShortcuts(sess.RecentPluginTools)
	n.recent = n.recent[:min(len(n.recent), maxRecentTools)]
	// Migrate existing workspaces once. An explicitly empty rail stays empty,
	// and plugins discovered after startup never create their own buttons.
	if sess.SidebarPins == nil && a.plugins.mgr != nil {
		for _, sc := range a.plugins.mgr.SidebarContributions() {
			if len(n.pins) == 3 {
				break
			}
			n.pins = append(n.pins, toolRef{PluginID: sc.PluginID, ViewID: sc.View.ID})
		}
	}
}

func (a *App) toolCatalog() *toolCatalog {
	n, m := &a.navigation, a.plugins.mgr
	var version uint64
	if m != nil {
		version = m.CatalogVersion()
	}
	if n.catalog != nil && n.catalog.manager == m && n.catalog.version == version {
		return n.catalog
	}
	cat := &toolCatalog{manager: m, version: version, byRef: make(map[toolRef]pluginTool), groups: make(map[string][]pluginTool)}
	n.catalog = cat
	n.matched = nil
	if m == nil {
		return cat
	}
	registry := m.Registry()
	cat.version = registry.Version
	for _, snap := range registry.List() {
		if !snap.Enabled || !snap.Trusted {
			continue
		}
		mf := snap.Manifest
		group := strings.ToLower(strings.TrimSpace(mf.Category))
		if group == "" {
			group = "other"
		}
		base := pluginTool{ref: toolRef{PluginID: mf.ID}, name: mf.Name, plugin: mf.Name, keywords: strings.ToLower(strings.Join([]string{mf.ID, mf.Name, mf.Description, strings.Join(mf.Tags, " "), group, a.toolCategory(group)}, " "))}
		views := len(mf.Contributes.SidebarViews) + len(mf.Contributes.Panels)
		if editors := mf.Contributes.Editors; views == 0 && len(mf.Contributes.Commands) == 0 && len(editors) != 0 {
			// A file editor is discoverable without a command or sidebar. Its
			// details list file types, never implicitly open a user's document.
			if cat.editorOnly == nil {
				cat.editorOnly = make(map[string][]godeplugin.EditorContribution)
			}
			cat.editorOnly[mf.ID] = editors
			var words strings.Builder
			words.WriteString(base.keywords)
			for _, editor := range editors {
				words.WriteString(" " + strings.ToLower(editor.Title+" "+editor.ID+" "+strings.Join(editor.Extensions, " ")))
			}
			base.keywords = words.String()
		}
		if views != 1 {
			// A plugin without a single default view gets its own list of entries.
			cat.add(base)
		}
		for _, view := range mf.Contributes.SidebarViews {
			if view.ID == "" {
				continue
			}
			t := base
			t.ref.ViewID = view.ID
			t.icon = view.Icon
			t.keywords += " " + strings.ToLower(view.Title+" "+view.ID)
			if views == 1 {
				if view.Title != "" {
					t.name = view.Title
				}
				base = t
			} else {
				t.name = view.Title
				if t.name == "" {
					t.name = view.ID
				}
			}
			cat.add(t)
			// Plugins can declare extra tabs in a query result. Only use results the
			// user has actually opened. Listing plugins must not launch any process.
			if st := a.plugins.sidebars[mf.ID+":"+view.ID]; st != nil && st.Result != nil {
				for _, tab := range st.Result.Tabs {
					if tab.ID == "" || tab.Label == "" {
						continue
					}
					child := t
					child.ref.TabID = tab.ID
					child.name = tab.Label
					child.keywords = strings.ToLower(tab.Label + " " + tab.ID + " " + mf.Name)
					cat.add(child)
				}
			}
		}
		for _, panel := range mf.Contributes.Panels {
			t := base
			t.ref = toolRef{PluginID: mf.ID, PanelID: panel.ID}
			t.name, t.icon = panel.Title, "cube"
			t.keywords += " " + strings.ToLower(panel.Title+" "+panel.ID+" "+panel.Location)
			cat.add(t)
			if views == 1 {
				base = t
			}
		}
		for _, cmd := range mf.Contributes.Commands {
			if cmd.ID == "" || cmd.Title == "" {
				continue
			}
			name := strings.TrimSpace(cmd.Title)
			if prefix, rest, ok := strings.Cut(name, ":"); ok && strings.EqualFold(strings.TrimSpace(prefix), cmd.Category) && strings.TrimSpace(rest) != "" {
				name = strings.TrimSpace(rest)
			}
			cat.add(pluginTool{ref: toolRef{PluginID: mf.ID, CommandID: cmd.ID}, name: name, plugin: mf.Name, keywords: strings.ToLower(cmd.Title + " " + cmd.ID + " " + mf.Name)})
		}
		if _, exists := cat.groups[group]; !exists {
			cat.categories = append(cat.categories, group)
		}
		cat.groups[group] = append(cat.groups[group], base)
		cat.primary = append(cat.primary, base)
	}
	slices.Sort(cat.categories)
	return cat
}

func (c *toolCatalog) add(tool pluginTool) {
	if _, ok := c.byRef[tool.ref]; ok {
		return
	}
	c.byRef[tool.ref] = tool
	c.tools = append(c.tools, tool)
}

func (a *App) toolCategory(group string) string {
	switch group {
	case "collaboration":
		return a.tr("协作与文档", "Docs & Issues")
	case "productivity":
		return a.tr("效率工具", "Productivity")
	case "ai":
		return a.tr("AI 与 MCP", "AI & MCP")
	case "git":
		return "Git"
	case "database", "data":
		return a.tr("数据存储", "Data")
	case "development":
		return a.tr("开发工具", "Development")
	case "other":
		return a.tr("其他", "Other")
	default:
		return group
	}
}

func (a *App) resolveTool(ref toolRef) (pluginTool, bool) {
	cat := a.toolCatalog()
	if t, ok := cat.byRef[ref]; ok {
		return t, true
	}
	if ref.TabID != "" {
		// A bookmarked dynamic tab can be requested on a cold start, but only
		// through a still-declared parent view. Never run a saved command ID.
		parent := ref
		parent.TabID = ""
		st := a.plugins.sidebars[ref.PluginID+":"+ref.ViewID]
		if t, ok := cat.byRef[parent]; ok && ref.ViewID != "" && ref.CommandID == "" && (st == nil || st.Result == nil) {
			t.name = ref.TabID
			t.ref = ref
			return t, true
		}
	}
	return pluginTool{}, false
}

func (a *App) visibleTools(refs []toolRef, skip []toolRef) []pluginTool {
	out := make([]pluginTool, 0, len(refs))
	for _, ref := range refs {
		if slices.Contains(skip, ref) {
			continue
		}
		if tool, ok := a.resolveTool(ref); ok {
			out = append(out, tool)
		}
	}
	return out
}

func (n *pluginNavigation) remember(ref toolRef) {
	if ref.PluginID == "" {
		return
	}
	n.recent = slices.DeleteFunc(n.recent, func(x toolRef) bool { return x == ref })
	n.recent = slices.Insert(n.recent, 0, ref)
	n.recent = n.recent[:min(maxRecentTools, len(n.recent))]
}

func (n *pluginNavigation) forgetPlugin(id string) {
	matches := func(t toolRef) bool { return t.PluginID == id }
	n.recent = slices.DeleteFunc(n.recent, matches)
	n.pins = slices.DeleteFunc(n.pins, matches)
	n.catalog = nil
}

func (n *pluginNavigation) togglePin(ref toolRef) {
	if idx := slices.Index(n.pins, ref); idx >= 0 {
		n.pins = slices.Delete(n.pins, idx, idx+1)
		return
	}
	n.pins = append(n.pins, ref)
	n.reveal = ref
}

func (n *pluginNavigation) movePin(ref, target toolRef) {
	src, dst := slices.Index(n.pins, ref), slices.Index(n.pins, target)
	if src < 0 || dst < 0 || src == dst {
		return
	}
	n.pins = slices.Delete(n.pins, src, src+1)
	n.pins = slices.Insert(n.pins, dst, ref)
	n.reveal = ref
}

func (a *App) focusSidebar(tab int) {
	a.plugins.sidePanel = ""
	a.plugins.activeSidebarKey = ""
	a.sidebarTab = tab
	a.gitLogMax = false
	a.showSidebar = true
	if tab == sidebarDependencies && len(a.depsGraphs) == 0 {
		a.refreshDepsModules(true)
	}
	if tab == sidebarPlugins {
		a.centerPage("")
	}
}

func (a *App) centerPage(page string) {
	a.navigation.page = page
	a.navigation.query = ""
	a.navigation.selected = 0
	a.navigation.results.ScrollTo(0, ui.Start)
	a.navigation.focusSearch = true
}

func (a *App) openTool(ref toolRef) {
	if _, ok := a.resolveTool(ref); !ok {
		return
	}
	a.navigation.remember(ref)
	a.gitLogMax = false
	switch {
	case ref.PanelID != "":
		a.openSurfacePanel(ref.PluginID, ref.PanelID)
	case ref.CommandID != "":
		a.executePluginAction(ref.PluginID, godeplugin.ActionExecuteParams{ActionID: ref.CommandID})
	case ref.ViewID != "":
		a.plugins.sidePanel = ""
		a.showSidebar = true
		a.plugins.activeSidebarKey = ref.PluginID + ":" + ref.ViewID
		if ref.TabID != "" {
			st := a.ensurePluginSidebarState(ref.PluginID, ref.ViewID)
			if st.Tab != ref.TabID || !st.LoadedOnce || st.needsRefresh() {
				a.switchPluginTab(st, ref.TabID)
			}
		} else if st := a.plugins.sidebars[a.plugins.activeSidebarKey]; st != nil && st.needsRefresh() {
			a.queryPluginSidebar(st.PluginID, st.ViewID, false)
		}
	default:
		a.focusSidebar(sidebarPlugins)
		a.centerPage("plugin:" + ref.PluginID)
	}
}

func (a *App) currentRailPin() toolRef {
	if !a.showSidebar {
		return toolRef{}
	}
	if panel := a.plugins.panels[a.plugins.sidePanel]; panel != nil && a.sidebarTab == sidebarPlugins && a.plugins.activeSidebarKey == "" {
		return toolRef{PluginID: panel.reg.PluginID, PanelID: panel.reg.ID}
	}
	pid, vid, ok := strings.Cut(a.plugins.activeSidebarKey, ":")
	if !ok {
		return toolRef{}
	}
	ref := toolRef{PluginID: pid, ViewID: vid}
	if st := a.plugins.sidebars[a.plugins.activeSidebarKey]; st != nil && st.Tab != "" {
		sub := ref
		sub.TabID = st.Tab
		if slices.Contains(a.navigation.pins, sub) {
			return sub
		}
	}
	if slices.Contains(a.navigation.pins, ref) {
		return ref
	}
	return toolRef{}
}
