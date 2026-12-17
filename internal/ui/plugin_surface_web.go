package ui

import (
	"context"
	"slices"

	"github.com/egoist/mygo/ui"

	"gode/internal/pluginweb"
	"gode/internal/theme"
	gp "gode/pkg/godeplugin"
)

// A pane owns its page. A frame owns only the visibility lease. Usually a
// hidden page is destroyed. An input not yet submitted to the model lives
// only in the DOM, so keep that page suspended until the pane returns.
type webMount struct {
	visible                                        *webVisibility
	page                                           *pluginweb.Page
	latest                                         *gp.Node
	dark, busy, reloading, failed, closed, refresh bool
	locale                                         string
}

func (v *fileEditorView) pageDraft() bool { return v.memory != nil && v.memory.Dirty() }

type webVisibility struct {
	v   *fileEditorView
	web *webMount
}

func (v *fileEditorView) webPage() *webMount {
	if v.web == nil {
		v.web = new(webMount)
	}
	return v.web
}

func (v *fileEditorView) closeWebPage() {
	if w := v.web; w != nil {
		v.web = nil
		w.closed = true
		w.page.Close()
	}
}

func (v *fileEditorView) suspendWebPage() {
	if w := v.web; w != nil {
		w.refresh = true
		if w.page != nil {
			w.page.Suspend()
		}
	}
}

func (l *webVisibility) Close() error {
	w, v := l.web, l.v
	if v.web != w || w.visible != l {
		return nil
	}
	w.visible = nil
	if v.pageDraft() && !w.failed {
		v.suspendWebPage()
	} else {
		v.closeWebPage()
	}
	return nil
}

func (a *App) renderSurface(c *ui.Context, p theme.Palette, t *editorTab, pane int, blocked bool) {
	e := t.surface
	v := &e.views[pane]
	if e.session.Renderer() == "webview" {
		a.renderPluginPage(c, p, t, pane, blocked)
		return
	}
	a.bindGridPager(c, t, pane, blocked)
	a.bindCanvasHost(t, pane, blocked)
	a.bindBitmapHost(t, pane, blocked)
	v.controls.Render(c, p, v.tree.Root, e.readOnly, blocked, a.fileEditorEmitter(t, pane))
	if history := v.controls.history; history != "" {
		v.controls.history = ""
		if t.doc != nil {
			a.fileEditorHistory(t, pane, history)
		}
	}
}

func (a *App) renderPluginPage(c *ui.Context, p theme.Palette, t *editorTab, pane int, blocked bool) {
	e := t.surface
	session := e.session
	v := &e.views[pane]
	files := session.WebResources()
	if a.win == nil || files == nil || e.refreshFailed {
		ui.Text(c, a.tr("隔离页面不可用，未授予访问。", "Isolated page unavailable. Access denied.")).TextColor(p.Warning).Padding(12)
		return
	}
	web := v.webPage()
	host := ui.Column(c.Key(web)).Grow(1).MinWidth(0).MinHeight(0).FillWidth().Clip()
	web.visible = ui.Local(host, "visibility", func() webVisibility { return webVisibility{v: v, web: web} })
	root := v.tree.Root
	if v.memory == nil {
		v.memory = &pluginweb.ViewMemory{DraftChanged: func() { a.postUI(func() {}) }}
	}
	st := pluginweb.State{Revision: v.tree.Revision, ViewVersion: v.tree.ViewVersion, Dark: p.Dark, Locale: a.cfg.Locale, ReadOnly: e.readOnly, Busy: blocked, Data: root.Props.Data}
	accept := slices.Contains(root.Events, "message")
	st.Memory = v.memory
	st.Reloading = e.reloading
	if web.page == nil && !web.failed {
		// Validate the actual mounted session a second time when the request
		// crosses from the scheme worker to the UI queue.
		dispatch := func(ctx context.Context, msg pluginweb.Message) bool {
			accepted := make(chan bool, 1)
			a.postUI(func() {
				if ctx.Err() != nil || !msg.Current() || web.closed || web.failed || t.surface != e || e.session != session || !session.Alive() || e.busy || e.readOnly || e.refreshFailed || a.hasBlockingModal() || v.tree.Root == nil ||
					v.tree.Revision != msg.Revision || v.tree.ViewVersion != msg.ViewVersion || web.latest != v.tree.Root {
					accepted <- false
					return
				}
				web.refresh = true
				a.fileEditorEvent(t, pane, v.tree.Root.ID, "message", msg.Payload)
				accepted <- true
			})
			select {
			case ok := <-accepted:
				return ok
			case <-ctx.Done():
				return false
			}
		}
		page, err := pluginweb.New(a.win, files, session.Alive, dispatch, func() { web.failed = true })
		web.page = page
		if err == nil {
			err = page.Start(st, accept)
		}
		web.failed = err != nil
	} else if web.page != nil && !web.failed && (web.refresh || web.latest != root || web.dark != p.Dark || web.busy != blocked || web.reloading != st.Reloading || web.locale != st.Locale) {
		web.page.Update(st, accept)
	}
	web.latest, web.dark, web.busy, web.locale, web.refresh = root, p.Dark, blocked, st.Locale, false
	web.reloading = st.Reloading
	host.Children(func() {
		if web.failed || web.closed {
			if !web.closed {
				web.closed = true
				web.page.Close()
				web.page = nil
			}
			ui.Text(c, a.tr("隔离页面未能加载。已确认的修改仍保留在原会话中。", "The isolated page failed to load. Confirmed changes are still in the session.")).TextColor(p.Warning).Padding(12)
			if ui.Button(c, a.tr("重试加载页面", "Retry page")).Clicked() {
				v.closeWebPage()
				c.Invalidate()
			}
			return
		}
		if !web.page.Ready() {
			ui.Text(c, a.tr("正在加载离线页面…", "Loading offline page…")).FontSize(12).TextColor(p.TextMuted).Padding(6)
		}
		ui.WebView(c, web.page.View).FillWidth().Grow(1).MinHeight(0)
	})
}
