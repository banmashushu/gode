package ui

import (
	"context"
	"errors"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/plugins"
	"gode/internal/theme"
	gp "gode/pkg/godeplugin"
)

// A panel shares the native interaction and paging machinery with file
// views, but the slot is never registered as a document or as a file tab.
type surfacePanel struct {
	reg plugins.Registration[gp.PanelContribution]
	tab editorTab
}

func (a *App) openSurfacePanel(plugin, id string) {
	mgr := a.plugins.mgr
	if mgr == nil {
		return
	}
	reg, ok := mgr.Registry().Panels.Lookup(plugin, id)
	if !ok {
		return
	}
	key := reg.QualifiedID()
	if a.plugins.panels == nil {
		a.plugins.panels = make(map[string]*surfacePanel)
	}
	slot := a.plugins.panels[key]
	if slot != nil && slot.reg.Generation != reg.Generation {
		a.closeSurfacePanel(key)
		slot = nil
	}
	if slot == nil {
		slot = &surfacePanel{reg: reg}
		a.plugins.panels[key] = slot
		if reg.Value.Location == "tab" {
			a.plugins.tabs = append(a.plugins.tabs, &pluginDocTab{Key: "surface:" + key, panel: key, PluginID: plugin, Title: reg.Value.Title})
		}
		a.startPanel(slot)
	}
	switch reg.Value.Location {
	case "sidebar":
		a.focusSidebar(sidebarPlugins)
		a.plugins.sidePanel = key
	case "bottom":
		a.plugins.bottomPanel = key
		a.openBottomDock(bottomPlugin)
	case "tab":
		a.gitLogMax = false
		a.pr.activeTabKey = ""
		a.activatePluginTab("surface:" + key)
	}
}

func (a *App) startPanel(slot *surfacePanel) {
	mgr := a.plugins.mgr
	a.releaseFileEditor(&slot.tab, "reload")
	ctx, cancel := context.WithCancel(context.Background())
	e := &fileEditor{ctx: ctx, cancel: cancel, busy: true}
	slot.tab.surface = e
	go func() {
		initCtx, done := context.WithTimeout(ctx, 20*time.Second)
		defer done()
		session, err := mgr.OpenPanel(initCtx, slot.reg.ExtensionRef)
		var v gp.ViewResult
		if err == nil {
			v, err = session.View(initCtx, "main")
		}
		stop := context.AfterFunc(ctx, func() { closeFileSession(session, "closed") })
		a.postUI(func() {
			if !stop() {
				return
			}
			if a.plugins.mgr != mgr || slot.tab.surface != e || a.plugins.panels[slot.reg.QualifiedID()] != slot {
				go closeFileSession(session, "closed")
				return
			}
			e.busy = false
			if err != nil || !session.Alive() {
				go closeFileSession(session, "error")
				e.problem = a.tr("面板无法启动。", "Could not open panel.")
				if err != nil {
					e.problem = err.Error()
				}
				return
			}
			e.attach(session, v, false)
		})
	}()
}

func (a *App) dropSurfacePanel(key string) {
	panel := a.plugins.panels[key]
	if panel == nil {
		return
	}
	delete(a.plugins.panels, key)
	a.releaseFileEditor(&panel.tab, "closed")
	if a.plugins.sidePanel == key {
		a.plugins.sidePanel = ""
	}
	if a.plugins.bottomPanel == key {
		a.plugins.bottomPanel = ""
		if a.bottomTab == bottomPlugin {
			a.bottomTab = bottomProblems
			a.showBottom = false
		}
	}
}

func (a *App) closeSurfacePanel(key string) {
	if panel := a.plugins.panels[key]; panel != nil && panel.reg.Value.Location == "tab" {
		a.closePluginTab("surface:" + key)
	} else {
		a.dropSurfacePanel(key)
	}
}

func (a *App) releaseSurfacePanels(plugin string) {
	for key, panel := range a.plugins.panels {
		if plugin == "" || panel.reg.PluginID == plugin {
			a.closeSurfacePanel(key)
		}
	}
}

func (a *App) surfacePanelView(c *ui.Context, p theme.Palette, key string) {
	slot := a.plugins.panels[key]
	if slot == nil {
		ui.Text(c, a.tr("工具面板不可用", "Panel unavailable")).TextColor(p.TextMuted)
		return
	}
	t := &slot.tab
	e := t.surface
	if e == nil {
		return
	}
	root := ui.Column(c.Key(slot)).FillWidth().Grow(1).MinWidth(0).MinHeight(0).Clip()
	root.Children(func() {
		ui.Row(c.Key("title")).FillWidth().Height(34).Shrink(0).Padding(0, 8).Gap(5).AlignItems(ui.Center).Background(p.GroupBg).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			theme.DrawIcon(c, theme.IconPluginCenter, 13, p.Accent)
			ui.Text(c, slot.reg.Value.Title).SingleLine().Ellipsis("…").Bold().FontSize(12).Grow(1).MinWidth(0).Tooltip(key)
			if e.session != nil {
				a.surfaceRendererSwitchBtn(c, p, e.session, e.busy, "", func(kind string) {
					a.switchPanelRenderer(slot, kind)
				})
				a.surfaceTitleActions(c, e, 0, "panel.title")
			}
			if wincIconBtn(c, p, "close-panel", theme.IconClose, 21, false, false, a.tr("关闭面板", "Close Panel")) {
				a.closeSurfacePanel(key)
			}
		})
		if t.surface != e {
			return
		}
		if e.problem != "" {
			ui.Text(c, e.problem).TextColor(p.Warning).FontSize(12).Padding(8)
		}
		if !e.session.Alive() || e.refreshFailed {
			if e.busy {
				ui.Text(c, a.tr("正在打开面板…", "Opening panel…")).TextColor(p.TextMuted).Padding(10)
				return
			}
			if ui.Button(c, a.tr("重新打开面板", "Reopen panel")).Clicked() {
				a.startPanel(slot)
			}
			return
		}
		a.refreshSurfaceIfReady(t)
		a.surfaceShortcuts(c, root, e, 0)
		a.renderSurface(c, p, t, 0, e.busy)
	})
}

func (a *App) invalidateSurface(session *plugins.EditorSession, update gp.Invalidation) {
	if !session.Alive() {
		return
	}
	mark := func(t *editorTab) bool {
		if t == nil || t.surface == nil || t.surface.session != session {
			return false
		}
		e := t.surface
		if e.state.Revision != update.Revision {
			return true
		}
		if update.ViewID != "" && update.ViewID != e.views[0].id && update.ViewID != e.views[1].id {
			return true
		}
		e.refreshRequested = true
		return true
	}
	for _, t := range a.tabs {
		if mark(t) {
			return
		}
	}
	for _, v := range a.plugins.panels {
		if mark(&v.tab) {
			return
		}
	}
}

func (a *App) refreshSurfaceIfReady(t *editorTab) {
	e := t.surface
	if e == nil || !e.refreshRequested || e.busy || e.request != nil || e.refreshFailed || e.hasRefreshBlockingDraft() || e.hasPageDraft() {
		return
	}
	e.refreshRequested = false
	a.reloadSurfaceViews(t)
}

func (a *App) surfacePickerResult(pick *plugins.PickedFile) {
	if pick == nil {
		return
	}
	path, ref, ok := pick.Consume(a.plugins.mgr)
	if !ok {
		a.fileEditorNotice(nil, errors.New(a.tr("所选文件已变化，请重新选择。", "The selection expired. Choose the file again.")))
		return
	}
	if t := a.tabs[path]; t != nil && (t.modified() || t.surface != nil) {
		a.fileEditorNotice(nil, errors.New(a.tr("文件已在编辑，请先关闭其标签。", "Close the existing editor before opening a separate read-only view.")))
		return
	}
	a.chooseFileEditor(path, ref.QualifiedID(), true, "")
}

func alternateRendererKind(session *plugins.EditorSession) (string, bool) {
	if session == nil || !session.Alive() {
		return "", false
	}
	avail := session.AvailableRenderers()
	if len(avail) < 2 {
		return "", false
	}
	cur := session.Renderer()
	for _, kind := range avail {
		if kind != cur {
			return kind, true
		}
	}
	return "", false
}

func (a *App) surfaceRendererSwitchBtn(c *ui.Context, p theme.Palette, session *plugins.EditorSession, disabled bool, disabledTip string, onSwitch func(kind string)) {
	target, ok := alternateRendererKind(session)
	if !ok {
		return
	}
	label := a.tr("切到原生", "Native")
	tip := a.tr("当前：WebView 渲染 · 点击切换为原生渲染（自动记住此视图偏好）", "Current: WebView · Switch to native rendering (remembered for this view)")
	if target == plugins.RendererPreferenceWebView {
		label = a.tr("切到 WebView", "WebView")
		tip = a.tr("当前：原生渲染 · 点击切换为 WebView 渲染（自动记住此视图偏好）", "Current: Native · Switch to WebView rendering (remembered for this view)")
	}
	if disabled && disabledTip != "" {
		tip = disabledTip
	}
	btn := ui.Row(c.Key("surface-switch-renderer-"+target)).Height(22).Padding(0, 8).Center().Shrink(0).
		Radius(theme.RadiusRow).Role(ui.RoleButton).Label(label).Tooltip(tip).
		Background(p.Hover).BorderWidth(1).BorderColor(p.Border).Transition(theme.HoverTransition())
	if !disabled {
		btn.Cursor(ui.CursorPointer)
		if btn.Hovered() {
			btn.Background(p.CurrentFile).BorderColor(p.Accent.Alpha(0.5))
		}
	}
	textCol := p.TextMuted
	if disabled {
		textCol = p.TextDim
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(11).TextColor(textCol).SingleLine()
	})
	if !disabled && btn.Clicked() && onSwitch != nil {
		onSwitch(target)
	}
}

func (a *App) switchPanelRenderer(slot *surfacePanel, kind string) {
	if slot == nil || a.plugins.mgr == nil {
		return
	}
	a.setProviderRendererOverride(slot.reg.QualifiedID(), kind)
	a.startPanel(slot)
	msg := a.tr("已切换为原生渲染", "Switched to Native Renderer")
	if kind == plugins.RendererPreferenceWebView {
		msg = a.tr("已切换为 WebView 渲染", "Switched to WebView Renderer")
	}
	a.notifyToast(msg, slot.reg.Value.Title, "info")
}
