package ui

import (
	"testing"

	"gode/internal/pluginweb"
)

func TestFileEditorWebDraftBlocksSaveAndClose(t *testing.T) {
	h, _ := installedCanvas(t, true)
	h.chooseFileEditor(h.path, "gode.canvas/canvas", false, "")
	tab := h.tabs[h.path]
	h.wait(t, func() bool { return tab.surface == nil || !tab.surface.busy })
	if tab.surface == nil || tab.surface.session.Renderer() != "webview" {
		t.Fatal("no web editor")
	}
	h.openInSplit(h.path)
	h.wait(t, func() bool { return !tab.surface.busy })
	for pane := range tab.surface.views {
		m := new(pluginweb.ViewMemory)
		tab.surface.views[pane].memory = m
		m.Draft.Store(true)
		if !tab.modified() {
			t.Fatalf("draft in pane %d invisible to tab", pane)
		}
		h.saveAllTabs()
		if tab.surface.busy || h.statusMsg == h.tr("所有已打开文件均已保存", "All open files are already saved") {
			t.Fatal("reported a save before the page committed its draft")
		}
		h.saveFileEditor(tab, "", true)
		if h.tabs[h.path] != tab || tab.surface == nil || !tab.modified() {
			t.Fatal("save and close lost input")
		}
		if !h.preventFileEditorExit() || !h.dirtyCloseOpen {
			t.Fatal("quit bypassed page input")
		}
		h.dirtyCloseOpen = false
		h.requestCloseTab(h.path)
		if h.tabs[h.path] != tab || !h.dirtyCloseOpen {
			t.Fatal("closed unsaved page")
		}
		h.dirtyCloseOpen = false
		m.Draft.Store(false)
		if tab.modified() {
			t.Fatal("cleared page draft still marks document dirty")
		}
	}
	h.requestCloseTab(h.path)
	if h.tabs[h.path] != nil {
		t.Fatal("clean page failed to close")
	}
}

func TestFileEditorWebDraftSurvivesHidingItsTab(t *testing.T) {
	t.Parallel()
	v := &fileEditorView{memory: new(pluginweb.ViewMemory)}
	v.memory.Draft.Store(true)
	w := v.webPage()
	first := &webVisibility{v: v, web: w}
	w.visible = first
	_ = first.Close()
	if w.closed || w.visible != nil || !w.refresh || v.webPage() != w {
		t.Fatal("hiding a dirty pane destroyed its mounted inputs")
	}
	second := &webVisibility{v: v, web: w}
	w.visible = second
	_ = first.Close()
	if w.closed || w.visible != second {
		t.Fatal("a stale frame closed a remounted pane")
	}
	v.memory.Draft.Store(false)
	_ = second.Close()
	if !w.closed || v.webPage() == w {
		t.Fatal("clean hidden pane was retained")
	}
	live := v.webPage()
	v.memory.Draft.Store(true)
	v.closeWebPage()
	if !live.closed || v.web != nil {
		t.Fatal("explicit disposal leaked a dirty WebView")
	}
}
