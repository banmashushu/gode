package ui

import (
	"gode/pkg/godeplugin"
	"testing"
)

func TestPluginSidebarRestoresEachTabIncludingInFlightQueries(t *testing.T) {
	t.Parallel()
	a := &App{}
	st := a.ensurePluginSidebarState("example", "main")
	st.Tab = "jira"
	st.Query = "sync"
	st.FilterID = "sprint"
	st.LoadedOnce = true
	st.Result = &godeplugin.ViewQueryResult{ActiveTab: "jira", Tabs: []godeplugin.ViewTab{{ID: "jira"}, {ID: "wiki"}}, Items: []godeplugin.ViewItem{{ID: "issue"}}}
	a.switchPluginTab(st, "wiki")
	wiki := a.ensurePluginSidebarState("example", "main")
	if wiki.Result != nil && len(wiki.Result.Items) > 0 {
		t.Error("new tab leaked the previous list")
	}
	wiki.Query = "doc"
	wiki.Expanded["s1"] = true
	wiki.Loading = true
	a.switchPluginTab(wiki, "jira")
	jira := a.ensurePluginSidebarState("example", "main")
	if jira.Query != "sync" || jira.FilterID != "sprint" || jira.Result == nil || len(jira.Result.Items) != 1 || jira.Result.Items[0].ID != "issue" || jira.Loading {
		t.Error("Jira list and filter not restored immediately")
	}
	a.switchPluginTab(jira, "wiki")
	wiki = a.ensurePluginSidebarState("example", "main")
	if wiki.Query != "doc" || !wiki.Expanded["s1"] || !wiki.Loading {
		t.Error("inactive tab lost state or pending request")
	}
}

func TestSidebarLateRefreshPaginationAndAuthChange(t *testing.T) {
	t.Parallel()
	a := &App{}
	a.plugins.activeSidebarKey = "p:main"
	st := a.ensurePluginSidebarState("p", "main")
	request := godeplugin.ViewQueryParams{}
	st.LoadedOnce = true
	st.acceptView(request, godeplugin.ViewQueryResult{ActiveTab: "issues", CacheSeconds: 60, Items: []godeplugin.ViewItem{{ID: "2", Rank: 2}}, NextCursor: "page2"}, nil)
	if st.needsRefresh() {
		t.Fatal("warm tab queried twice")
	}
	st.scroll.Y = 115
	a.switchPluginTab(st, "docs")
	docs := a.ensurePluginSidebarState("p", "main")
	docs.LoadedOnce = true
	docs.acceptView(request, godeplugin.ViewQueryResult{ActiveTab: "docs", ActiveFilt: "spaces", CacheSeconds: 1800, Items: []godeplugin.ViewItem{{ID: "space:1"}}}, nil)
	docs.Expanded["space:1"] = true
	docs.Children["space:1"] = []godeplugin.ViewItem{{ID: "page:1"}}
	st.acceptView(godeplugin.ViewQueryParams{Cursor: "page2"}, godeplugin.ViewQueryResult{Items: []godeplugin.ViewItem{{ID: "1", Rank: 1}, {ID: "2", Rank: 2}}, CacheSeconds: 60}, nil)
	if len(st.Result.Items) != 2 || st.Result.Items[0].ID != "1" || docs.Result.Items[0].ID != "space:1" {
		t.Fatal("late response was mixed into the current tab or not merged")
	}
	a.switchPluginTab(docs, "issues")
	if st.scroll.Y != 115 {
		t.Error("scroll position lost")
	}
	st.acceptView(request, godeplugin.ViewQueryResult{Problem: "offline"}, nil)
	if len(st.Result.Items) != 2 || st.Err != "offline" {
		t.Fatal("background failure trashed usable data")
	}
	a.invalidatePluginViews("p", []string{"issues"})
	if !st.needsRefresh() || docs.needsRefresh() || !docs.Expanded["space:1"] {
		t.Fatal("targeted invalidation dropped unrelated cache")
	}
	a.resetPluginViews("p")
	clean := a.ensurePluginSidebarState("p", "main")
	if clean.Result != nil || len(clean.tabs) > 0 || clean.Query != "" || len(clean.Children) > 0 {
		t.Fatal("old principal cache retained after account change")
	}
}
