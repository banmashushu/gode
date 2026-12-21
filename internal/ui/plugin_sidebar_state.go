package ui

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/egoist/mygo/ui"
	"gode/pkg/godeplugin"
)

// The active entry in sidebars and its siblings each own a stable request
// target. Switching tabs never retargets a running query to a different tab.
type pluginSidebarViewState struct {
	PluginID, ViewID, Tab string
	FilterID, Query       string
	SelectedItemID        string
	Options               godeplugin.ViewOptions
	Result                *godeplugin.ViewQueryResult
	Expanded              map[string]bool
	Children              map[string][]godeplugin.ViewItem
	ChildLoad             map[string]bool
	childCursors          map[string]string
	childTimes            map[string]time.Time
	showAll               map[string]bool
	scroll                ui.ScrollState
	dialog                sidebarDialog
	searchTimer           *time.Timer
	Loading, LoadedOnce   bool
	Err                   string
	querySeq              uint64
	expires               time.Time
	tabs                  map[string]*pluginSidebarViewState
}

func newPluginSidebar(pluginID, viewID string) *pluginSidebarViewState {
	st := &pluginSidebarViewState{PluginID: pluginID, ViewID: viewID, Expanded: make(map[string]bool), showAll: make(map[string]bool)}
	st.clearChildren()
	return st
}

func (st *pluginSidebarViewState) clearChildren() {
	st.Children = make(map[string][]godeplugin.ViewItem)
	st.ChildLoad = make(map[string]bool)
	st.childCursors = make(map[string]string)
	st.childTimes = make(map[string]time.Time)
}

func (a *App) ensurePluginSidebarState(pluginID, viewID string) *pluginSidebarViewState {
	key := pluginID + ":" + viewID
	if a.plugins.sidebars == nil {
		a.plugins.sidebars = make(map[string]*pluginSidebarViewState)
	}
	if st := a.plugins.sidebars[key]; st != nil {
		return st
	}
	st := newPluginSidebar(pluginID, viewID)
	a.plugins.sidebars[key] = st
	return st
}

func (st *pluginSidebarViewState) needsRefresh() bool {
	return !st.Loading && (!st.LoadedOnce || st.Err != "" || st.Result == nil || !time.Now().Before(st.expires))
}

func (a *App) switchPluginTab(st *pluginSidebarViewState, id string) {
	if id == "" {
		return
	}
	key := st.PluginID + ":" + st.ViewID
	if st.tabs == nil {
		st.tabs = make(map[string]*pluginSidebarViewState)
	}
	if st.Tab == "" && st.Result != nil {
		st.Tab = st.Result.ActiveTab
	}
	if st.Tab != "" {
		st.tabs[st.Tab] = st
	}
	next := st.tabs[id]
	if next == nil {
		next = newPluginSidebar(st.PluginID, st.ViewID)
		next.Tab = id
		next.tabs = st.tabs
		if st.Result != nil {
			next.Result = &godeplugin.ViewQueryResult{ActiveTab: id, Tabs: st.Result.Tabs}
		}
		st.tabs[id] = next
	}
	a.plugins.sidebars[key] = next
	a.navigation.remember(toolRef{PluginID: st.PluginID, ViewID: st.ViewID, TabID: id})
	if next.needsRefresh() {
		a.queryPluginSidebar(next.PluginID, next.ViewID, false)
	}
}

func cloneViewOptions(opts godeplugin.ViewOptions) godeplugin.ViewOptions {
	opts.Facets = maps.Clone(opts.Facets)
	for k, v := range opts.Facets {
		opts.Facets[k] = slices.Clone(v)
	}
	return opts
}

func (st *pluginSidebarViewState) params() godeplugin.ViewQueryParams {
	opts := cloneViewOptions(st.Options)
	return godeplugin.ViewQueryParams{ViewID: st.ViewID, Tab: st.Tab, Query: st.Query, FilterID: st.FilterID, Options: &opts}
}

// A changed search must not leave the last list clickable under a new label.
func (a *App) submitPluginQuery(st *pluginSidebarViewState) {
	if st.searchTimer != nil {
		st.searchTimer.Stop()
		st.searchTimer = nil
	}
	if st.Result != nil {
		shell := *st.Result
		shell.Items, shell.EmptyState, shell.NextCursor, shell.Problem = nil, nil, "", ""
		st.Result = &shell
	}
	st.Expanded = make(map[string]bool)
	st.showAll = make(map[string]bool)
	st.scroll.Y = 0
	a.queryPluginSidebar(st.PluginID, st.ViewID, true)
}

func (a *App) queryPluginSidebar(pluginID, viewID string, refresh bool) {
	st := a.ensurePluginSidebarState(pluginID, viewID)
	a.fetchPluginItems(st, "", refresh)
}

func (a *App) fetchPluginItems(st *pluginSidebarViewState, cursor string, refresh bool) {
	mgr := a.plugins.mgr
	if mgr == nil || st.Loading && !refresh {
		return
	}
	st.Loading, st.LoadedOnce, st.Err = true, true, ""
	st.querySeq++
	st.ChildLoad = make(map[string]bool)
	seq := st.querySeq
	params := st.params()
	params.Refresh, params.Cursor = refresh, cursor
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		res, err := mgr.QueryView(ctx, st.PluginID, params)
		a.postUI(func() {
			if st.querySeq != seq || a.plugins.mgr != mgr {
				return
			}
			st.acceptView(params, res, err)
			a.navigation.catalog = nil
		})
	}()
}

func mergeViewItems(previous, more []godeplugin.ViewItem) []godeplugin.ViewItem {
	seen := make(map[string]bool, len(previous)+len(more))
	for _, it := range previous {
		seen[it.ID] = true
	}
	for _, it := range more {
		if it.ID != "" && seen[it.ID] {
			continue
		}
		seen[it.ID] = true
		previous = append(previous, it)
	}
	slices.SortStableFunc(previous, func(a, b godeplugin.ViewItem) int { return cmp.Compare(a.Rank, b.Rank) })
	return previous
}

func (st *pluginSidebarViewState) acceptView(req godeplugin.ViewQueryParams, res godeplugin.ViewQueryResult, err error) {
	st.Loading = false
	if err != nil {
		st.Err = err.Error()
		return
	}
	if res.Problem != "" && st.Result != nil && len(st.Result.Items) > 0 {
		st.Err = res.Problem
		return
	}
	if req.Cursor != "" && st.Result != nil {
		if res.NextCursor == req.Cursor {
			st.Err = "分页标记重复，请刷新"
			return
		}
		res.Items = mergeViewItems(st.Result.Items, res.Items)
	} else if req.Refresh {
		st.clearChildren()
	}
	st.Result = &res
	if res.ActiveTab != "" {
		st.Tab = res.ActiveTab
	}
	if res.ActiveFilt != "" {
		st.FilterID = res.ActiveFilt
	}
	st.expires = time.Now().Add(time.Duration(min(86400, res.CacheSeconds)) * time.Second)
	if res.Problem != "" {
		st.expires = time.Time{}
	}
}

func (a *App) togglePluginTreeNode(st *pluginSidebarViewState, item godeplugin.ViewItem) {
	if st == nil || !item.HasChildren {
		return
	}
	st.Expanded[item.ID] = !st.Expanded[item.ID]
	if st.Expanded[item.ID] {
		a.loadPluginChildren(st, item.ID, false)
	}
}

func (a *App) loadPluginChildren(st *pluginSidebarViewState, parent string, more bool) {
	mgr := a.plugins.mgr
	if mgr == nil || st.ChildLoad[parent] || st.Loading {
		return
	}
	if _, loaded := st.Children[parent]; !more && loaded && time.Now().Before(st.childTimes[parent]) {
		return
	}
	st.ChildLoad[parent] = true
	params := st.params()
	params.ParentID = parent
	if more {
		params.Cursor = st.childCursors[parent]
	}
	seq := st.querySeq
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res, err := mgr.QueryView(ctx, st.PluginID, params)
		a.postUI(func() {
			if st.querySeq != seq || a.plugins.mgr != mgr {
				return
			}
			st.ChildLoad[parent] = false
			if err == nil && res.Problem != "" {
				err = fmt.Errorf("%s", res.Problem)
			}
			if err == nil && more && params.Cursor == res.NextCursor {
				err = fmt.Errorf("分页标记重复，请刷新")
			}
			if err != nil {
				st.Expanded[parent] = false
				a.notifyToast(st.PluginID, err.Error(), "error")
				return
			}
			if more {
				res.Items = mergeViewItems(st.Children[parent], res.Items)
			}
			st.Children[parent] = res.Items
			st.childCursors[parent] = res.NextCursor
			st.childTimes[parent] = time.Now().Add(time.Duration(cmp.Or(res.CacheSeconds, 300)) * time.Second)
		})
	}()
}

func (a *App) invalidatePluginViews(pluginID string, only []string) {
	a.refreshMatchingViews(pluginID, func(st *pluginSidebarViewState) bool { return len(only) == 0 || slices.Contains(only, st.Tab) })
}

func (a *App) refreshMatchingViews(pluginID string, matches func(*pluginSidebarViewState) bool) {
	for key, active := range a.plugins.sidebars {
		if active.PluginID != pluginID {
			continue
		}
		invalidate := func(st *pluginSidebarViewState) {
			if !matches(st) {
				return
			}
			st.querySeq++
			st.Loading = false
			st.LoadedOnce = false
			st.expires = time.Time{}
			st.clearChildren()
		}
		for _, st := range active.tabs {
			if st != active {
				invalidate(st)
			}
		}
		invalidate(active)
		if matches(active) && key == a.plugins.activeSidebarKey && a.showSidebar {
			a.queryPluginSidebar(active.PluginID, active.ViewID, true)
		}
	}
}

// Configuration changes can change the authenticated principal. Do not
// re-display a previous account's cache or accept its late responses.
func (a *App) resetPluginViews(pluginID string) {
	for key, st := range a.plugins.sidebars {
		if st.PluginID != pluginID {
			continue
		}
		st.querySeq++
		for _, sibling := range st.tabs {
			sibling.querySeq++
		}
		delete(a.plugins.sidebars, key)
		if key == a.plugins.activeSidebarKey {
			fresh := a.ensurePluginSidebarState(pluginID, st.ViewID)
			fresh.Tab = st.Tab
			if a.showSidebar {
				a.queryPluginSidebar(pluginID, st.ViewID, true)
			}
		}
	}
	for _, tab := range a.plugins.tabs {
		if tab.PluginID == pluginID {
			tab.loadSeq++
			tab.Loading = false
			tab.View = nil
			tab.Err = ""
			tab.stale = true
			tab.Title = shortPluginDocTitle(tab.URI)
			tab.mdOpts = nil
			tab.cmOpts = nil
		}
	}
	a.navigation.catalog = nil
}
