package ui

import (
	"errors"
	"slices"

	"github.com/egoist/mygo/ui"
	"gode/internal/theme"
	gp "gode/pkg/godeplugin"
)

// Widget state is keyed by control ID. Cell values, row identities and
// dimensions come from the pager and never from the native control tree.
type nativeGridBinding struct {
	widget                      nativeGridWidget
	visible, disabled, readOnly bool
}

func (g *gridPager) suspend() {
	if g != nil {
		g.paused = true
		g.cancelReads(nil)
	}
}

func (e *fileEditor) closeViews() {
	for i := range e.views {
		e.views[i].controls.pager.close()
		e.views[i].controls.closeCanvases()
		e.views[i].controls.closeBitmaps()
		e.views[i].closeWebPage()
	}
}

func (v *fileEditorView) updateTree(tree gp.ViewResult, readOnly bool) {
	v.tree = tree
	if g := v.controls.pager; g != nil {
		g.setVersion(tree.Revision, tree.ViewVersion)
	}
	if h := v.controls.canvasHost; h != nil {
		h.revision, h.version = tree.Revision, tree.ViewVersion
	}
	if h := v.controls.bitmapHost; h != nil {
		h.revision, h.version = tree.Revision, tree.ViewVersion
	}
	v.controls.Sync(tree.Root, readOnly)
}

// Bind an immutable query endpoint to the current session and view. Screen
// coordinates, uncommitted text and the clipboard never cross the RPC layer.
func (a *App) bindGridPager(c *ui.Context, t *editorTab, pane int, busy bool) {
	e := t.surface
	v := &e.views[pane]
	if len(v.controls.grids) == 0 {
		return
	}
	g := v.controls.pager
	if g == nil {
		s, id := e.session, v.id
		g = &gridPager{ctx: e.ctx, view: id, query: s.Query, post: a.postUI, revision: v.tree.Revision, version: v.tree.ViewVersion}
		v.controls.pager = g
		g.live = func() bool { return t.surface == e && e.session == s && v.id == id && v.controls.pager == g }
		g.authorized = s.Alive
		var copySeq uint64
		g.begin = func(write bool) error {
			if !g.live() || e.busy || e.refreshFailed || !s.Alive() {
				return a.fileEditorUnavailable()
			}
			if write && e.readOnly {
				return errors.New(a.tr("表格只读。", "Read-only grid."))
			}
			e.busy, e.editing = true, write
			if !write {
				a.plugins.gridCopySeq++
				copySeq = a.plugins.gridCopySeq
			}
			e.problem = ""
			return nil
		}
		clipboard := c.Services()
		g.finish = func(node string, write bool, data []byte, err error) {
			if !g.live() {
				return
			}
			e.busy, e.editing = false, false
			// A slow copy cannot replace a later selection or write to the
			// clipboard after the user moved away from the originating pane.
			if !write && (copySeq != a.plugins.gridCopySeq || g.hidden) {
				a.continueFileEditorAction(t)
				return
			}
			if err == nil && !s.Alive() {
				err = a.fileEditorUnavailable()
			}
			if err != nil {
				a.failFileEditorAction(t, err)
				return
			}
			if write {
				a.fileEditorEvent(t, pane, node, "grid.edit", data)
				return
			}
			clipboard.WriteClipboard(string(data))
			a.statusMsg = a.tr("已复制选区", "Selection copied")
			a.continueFileEditorAction(t)
		}
	}
	g.paused = busy
	a.trackGrid(g)
}

// A file, split editor, sidebar and tool dock may all be visible at once.
// Track the actual pager identity, not the pane's numeric position.
func (a *App) trackGrid(g *gridPager) {
	if a.plugins.visibleGrids == nil {
		a.plugins.visibleGrids = make(map[*gridPager]bool)
	}
	g.hidden = false
	a.plugins.visibleGrids[g] = true
}

// Stop viewport reads from hidden tabs. A user-initiated transfer keeps its
// own confirmation path, even after focus moved to a different document.
func (a *App) finishGridFrame() {
	for g, visible := range a.plugins.visibleGrids {
		if visible {
			a.plugins.visibleGrids[g] = false
		} else {
			delete(a.plugins.visibleGrids, g)
			g.hidden = true
			if g.batch != nil && !g.batch.write {
				g.batch.cancel()
			}
			g.suspend()
		}
	}
	a.finishCanvasFrame()
	a.finishBitmapFrame()
}

func (v *nativeSurfaceView) syncGrid(n *gp.Node, disabled, locked bool) {
	if v.grids == nil {
		v.grids = make(map[string]*nativeGridBinding)
	}
	b := v.grids[n.ID]
	if b == nil {
		b = &nativeGridBinding{}
		v.grids[n.ID] = b
	}
	b.visible, b.disabled, b.readOnly = true, disabled, locked || v.readOnly
	v.gridOrder = append(v.gridOrder, n.ID)
	if v.pager != nil {
		s := v.pager.source(n.ID)
		s.disabled = disabled
		s.writable = !b.readOnly && n.Props.Editable && slices.Contains(n.Events, "grid.edit")
	}
}

func (v *nativeSurfaceView) pruneGrids() {
	for id, b := range v.grids {
		if b.visible {
			continue
		}
		if g := v.pager; g != nil {
			g.cancelReads(func(r *gridRead) bool { return r.source.id == id })
			delete(g.sources, id)
		}
		if !b.widget.Dirty() {
			delete(v.grids, id)
		}
	}
}

func (v *nativeSurfaceView) orphanedGridDrafts(c *ui.Context, p theme.Palette) {
	for id, b := range v.grids {
		if b.visible || !b.widget.Dirty() {
			continue
		}
		ui.Column(c.Key(b)).FillWidth().Padding(8).Gap(6).Background(p.Warning.Alpha(.12)).Children(func() {
			ui.Text(c, tr("原表格已移除。请复制仍需保留的草稿。", "The grid was removed. Copy any draft you need.")).TextColor(p.Text).Wrap()
			if d := b.widget.draft; d != nil {
				ui.Text(c, d.value).Selectable().TextColor(p.Text).Wrap()
			}
			if ui.Button(c, tr("放弃草稿", "Discard draft")).Clicked() {
				b.widget.Reset()
				delete(v.grids, id)
			}
		})
	}
}

func (v *nativeSurfaceView) drawGrid(c *ui.Context, p theme.Palette, n *gp.Node, busy bool) {
	b := v.grids[n.ID]
	if b == nil || v.pager == nil {
		return
	}
	if v.requestFocus && !b.disabled && (v.focusID == "" || v.focusID == n.ID) {
		b.widget.Focus()
		v.requestFocus = false
	}
	if b.disabled && !b.widget.Dirty() {
		ui.Text(c, tr("此表格已停用。", "Grid disabled.")).TextColor(p.TextDim)
		return
	}
	b.widget.Render(c, p, n, v.pager.source(n.ID), b.readOnly, busy || b.disabled, v.gridEmit)
	if typ := b.widget.TakeHistory(); typ != "" {
		v.history = typ
	}
}

// A plugin tab does not own the hidden source caret or its line-ending
// actions. Report the visible grid's dimensions, including active filters.
func (v *nativeSurfaceView) gridStatus(c *ui.Context, p theme.Palette) {
	var current *nativeGridWidget
	for _, id := range v.gridOrder {
		w := &v.grids[id].widget
		if !w.ready {
			continue
		}
		if current == nil {
			current = w
		}
		if w.Focused(c) {
			current = w
			break
		}
	}
	if current == nil {
		return
	}
	ui.Textf(c, tr("%d 行 × %d 列", "%d rows × %d columns"), current.rows, current.cols).
		FontSize(12).TextColor(p.TextMuted).FontFeatures("tnum").SingleLine().Padding(0, 7)
}
