package ui

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/egoist/mygo/ui"
	"gode/pkg/godeplugin"
)

type nativeSurfaceEmitter = func(nodeID, typ string, payload json.RawMessage)

// Local to one view. The plugin owns acknowledged values and the document's
// history. MyGo edits the stable fields below, never the plugin's node tree.
type nativeSurfaceView struct {
	grids          map[string]*nativeGridBinding
	gridOrder      []string
	pager          *gridPager
	gridRoot       ui.Handle
	gridEmit       nativeSurfaceEmitter
	widgets        map[string]*nativeWidgetState
	canvases       map[string]*nativeCanvasState
	canvasHost     *canvasHost
	bitmaps        map[string]*nativeBitmapState
	bitmapHost     *bitmapHost
	pendingLinkURL string
	history        string
	scroll         ui.ScrollState
	root           *godeplugin.Node
	readOnly       bool
	fields         map[string]*nativeField
	order          []*nativeField
	unavailable    []*nativeField
	pending        *nativeInteraction
	action         *nativeInteraction
	composition    *nativeComposition
	focusID        string
	requestFocus   bool
}

// A MyGo composition belongs to the exact widget path under its parents.
// Keep that layout alive until the input method commits or cancels. Sync
// still uses the latest authorized tree for all values and permissions.
type nativeComposition struct {
	field  *nativeField
	layout godeplugin.Node
}

type nativeField struct {
	inputQueued                  bool
	menuHistory                  bool
	id, kind, label              string
	text                         string
	on                           bool
	base                         any
	visible, editable, disabled  bool
	composing, queued, accepted  bool
	conflict                     bool
	problem                      string
	focusedControl               uint64
	selectionStart, selectionEnd int
}

func (f *nativeField) value() any {
	switch f.kind {
	case "toggle":
		return f.on
	case "input", "select":
		return f.text
	}
	return nil
}

func (f *nativeField) restore(value any) {
	f.text, _ = value.(string)
	f.on, _ = value.(bool)
	f.queued, f.composing, f.conflict, f.problem = false, false, false, ""
}

func (f *nativeField) dirty() bool { return f.composing || f.value() != f.base }

// Escape and a second edit affect only what has not yet been submitted.
// In particular, toggling twice before the first response queues a reversal.
func (v *nativeSurfaceView) submitted(f *nativeField) any {
	if ev := v.pending; ev != nil && ev.id == f.id && ev.typ == "change" {
		return ev.value
	}
	return f.base
}

type nativeInteraction struct {
	id, typ string
	value   any
}

func (v *nativeSurfaceView) Dirty() bool {
	for _, grid := range v.grids {
		if grid.widget.Dirty() {
			return true
		}
	}
	for _, cv := range v.canvases {
		if cv.dirty() {
			return true
		}
	}
	if v.pending != nil && v.pending.typ != "select" && !isViewOnlyWidgetEvent(v.pending.typ) && !(v.readOnly && (godeplugin.IsCanvasReadOnlyEvent(v.pending.typ) || godeplugin.IsBitmapReadOnlyEvent(v.pending.typ))) ||
		v.action != nil && (v.action.typ == "activate" || v.action.typ == "list.activate" || v.action.typ == "tree.activate" || v.action.typ == "canvas.dragEnd") {
		return true
	}
	for _, f := range v.fields {
		if f.inputQueued || f.dirty() {
			return true
		}
	}
	return false
}

func (v *nativeSurfaceView) BlocksRefresh() bool {
	for _, grid := range v.grids {
		if grid.widget.Dirty() {
			return true
		}
	}
	for _, cv := range v.canvases {
		if cv.blocksRefresh() {
			return true
		}
	}
	if v.pending != nil && v.pending.typ != "select" && !isViewOnlyWidgetEvent(v.pending.typ) && !(v.readOnly && (godeplugin.IsCanvasReadOnlyEvent(v.pending.typ) || godeplugin.IsBitmapReadOnlyEvent(v.pending.typ))) ||
		v.action != nil && (v.action.typ == "activate" || v.action.typ == "list.activate" || v.action.typ == "tree.activate" || v.action.typ == "canvas.dragEnd") {
		return true
	}
	for _, f := range v.fields {
		if f.inputQueued || f.dirty() {
			return true
		}
	}
	return false
}

func (v *nativeSurfaceView) Focused(c *ui.Context) bool {
	return v.scroll.FocusWithin(c) || (len(v.gridOrder) > 0 || hasFullHeightWidget(v.root)) && v.gridRoot.FocusWithin(c)
}

func (v *nativeSurfaceView) Focus(nodeID string) {
	v.focusID, v.requestFocus = nodeID, true
}

// Flush starts at most one operation. The caller waits for Resolve and
// refreshes the tree with Sync before continuing the save.
func (v *nativeSurfaceView) Flush(emit nativeSurfaceEmitter) (bool, error) {
	if v.pending != nil {
		return true, nil
	}
	if len(v.unavailable) > 0 {
		return false, fmt.Errorf(tr("字段 %s 不再可编辑，请先处理草稿", "Field %s is no longer editable. Resolve the draft before saving"), v.unavailable[0].label)
	}
	for _, b := range v.grids {
		if (!b.visible || b.readOnly || b.disabled) && b.widget.Dirty() {
			return false, errors.New(tr("请先处理已无法编辑的表格草稿。", "Resolve the unavailable grid draft before saving."))
		}
	}
	for _, id := range v.gridOrder {
		if b := v.grids[id]; b != nil && b.widget.Dirty() {
			if pending, err := b.widget.Flush(emit); pending || err != nil {
				return pending, err
			}
		}
	}
	for _, cv := range v.canvases {
		switch cv.dragState {
		case canvasDragSubmitting:
			return true, nil
		case canvasDragDragging:
			if cv.dragMoved {
				return false, errors.New(tr("请先完成或按 Esc 取消画布拖拽", "Finish or press Esc to cancel the canvas drag before saving"))
			}
		case canvasDragConflict:
			return false, errors.New(cmp.Or(cv.dragProblem, tr("请先解决画布拖拽冲突", "Resolve the canvas drag conflict before saving")))
		}
	}
	for _, f := range v.order {
		if f.inputQueued {
			return false, errors.New(tr("正在接收输入，请稍后保存。", "Input is still being processed. Try saving again."))
		}
		if f.composing {
			return false, errors.New(tr("请先完成输入法选词", "Finish composing text before saving"))
		}
		if f.conflict {
			v.Focus(f.id)
			return false, fmt.Errorf("%s · %s", f.label, f.problem)
		}
	}
	return v.dispatch(emit, true)
}

// Losing focus and clicking a button can belong to one gesture. Submit
// the change first and validate the button against the refreshed view.
func (v *nativeSurfaceView) dispatch(emit nativeSurfaceEmitter, save bool) (bool, error) {
	ev := v.action
	for _, f := range v.order {
		if (save || f.queued) && f.dirty() && !f.composing && !f.conflict && f.editable {
			f.queued = false
			ev = &nativeInteraction{f.id, "change", f.value()}
			break
		}
	}
	if ev == nil {
		return false, nil
	}
	if ev == v.action {
		v.action = nil
	}
	req := godeplugin.EventRequest{Type: ev.typ, NodeID: ev.id}
	if ev.typ != "activate" {
		if raw, ok := ev.value.(json.RawMessage); ok {
			req.Payload = raw
		} else {
			key := "value"
			if ev.typ == "select" || ev.typ == "tabs.close" || ev.typ == "list.select" || ev.typ == "list.activate" ||
				ev.typ == "tree.select" || ev.typ == "tree.activate" || ev.typ == "tree.toggle" {
				key = "id"
			}
			// The only values are strings and booleans.
			req.Payload, _ = json.Marshal(map[string]any{key: ev.value})
		}
	}
	v.pending = ev
	if ev.typ == "canvas.dragEnd" {
		if cv := v.canvases[ev.id]; cv != nil && cv.dragState == canvasDragQueued {
			cv.dragState = canvasDragSubmitting
		}
	}
	err := godeplugin.ValidateEvent(v.root, req, v.readOnly)
	if emit == nil {
		err = errors.New(tr("编辑器不可用", "Editor unavailable"))
	}
	if err != nil {
		v.Resolve(ev.id, err)
		return false, err
	}
	emit(req.NodeID, req.Type, req.Payload)
	return true, nil
}

func (v *nativeSurfaceView) Resolve(nodeID string, err error) {
	if b := v.grids[nodeID]; b != nil {
		b.widget.Resolve(err)
	}
	ev := v.pending
	if ev == nil || ev.id != nodeID {
		return
	}
	v.pending = nil
	if ev.typ == "canvas.dragEnd" {
		if cv := v.canvases[nodeID]; cv != nil && cv.dragState == canvasDragSubmitting {
			if err != nil {
				cv.dragState = canvasDragConflict
				cv.dragProblem = err.Error()
			} else {
				cv.cancelDrag()
			}
		}
	}
	if err != nil {
		// Dropping v.action must also release any queued canvas drag so it never
		// becomes permanently stuck (H1).
		if v.action != nil && v.action.typ == "canvas.dragEnd" {
			if cv := v.canvases[v.action.id]; cv != nil && cv.dragState == canvasDragQueued {
				cv.cancelDrag()
			}
		}
		v.action = nil
		for _, f := range v.fields {
			f.queued = false
		}
		if f := v.fields[nodeID]; f != nil {
			f.problem = err.Error()
		}
		return
	}
	if f := v.fields[nodeID]; f != nil {
		f.problem = ""
		if ev.typ == "change" {
			f.base, f.accepted = ev.value, true
		}
	}
}

func (v *nativeSurfaceView) Reset() {
	v.pager.close()
	v.closeCanvases()
	v.closeBitmaps()
	*v = nativeSurfaceView{scroll: v.scroll}
}

// Sync merges the authoritative values without clobbering an edit typed
// while its predecessor was in flight. Missing dirty controls block save.
func (v *nativeSurfaceView) Sync(root *godeplugin.Node, readOnly bool) {
	if v.root != root {
		v.pendingLinkURL = ""
		// Drop queued bitmap/canvas interactions from a previous tree so they
		// are never stamped with a newer revision/viewVersion (M5).
		if v.action != nil && (godeplugin.IsBitmapReadOnlyEvent(v.action.typ) || godeplugin.IsCanvasReadOnlyEvent(v.action.typ)) {
			v.action = nil
		}
	}
	v.root, v.readOnly = root, readOnly
	if v.fields == nil {
		v.fields = make(map[string]*nativeField)
	}
	for _, f := range v.fields {
		f.visible = false
	}
	v.order = v.order[:0]
	v.gridOrder = v.gridOrder[:0]
	for _, b := range v.grids {
		b.visible = false
	}
	for _, w := range v.widgets {
		w.visible = false
	}
	for _, cv := range v.canvases {
		cv.visible = false
	}
	for _, bm := range v.bitmaps {
		bm.visible = false
	}
	v.unavailable = v.unavailable[:0]
	if root != nil {
		v.syncNode(root, false, false)
	}
	if v.composition != nil {
		v.preserveCompositionWidgets(&v.composition.layout)
	}
	v.pruneGrids()
	v.pruneWidgets()
	v.pruneCanvases()
	v.pruneBitmaps()
	for id, f := range v.fields {
		if !f.visible {
			f.queued = false
			f.focusedControl = 0
			if !f.dirty() && (v.pending == nil || v.pending.id != id) {
				delete(v.fields, id)
			}
		}
		if (!f.visible || !f.editable) && f.dirty() {
			v.unavailable = append(v.unavailable, f)
		}
	}
	slices.SortFunc(v.unavailable, func(a, b *nativeField) int { return cmp.Compare(a.id, b.id) })
}

func (v *nativeSurfaceView) syncNode(n *godeplugin.Node, disabled, locked bool) {
	disabled = disabled || n.Props.Disabled
	locked = locked || disabled || n.Props.ReadOnly
	switch n.Type {
	case "grid":
		v.syncGrid(n, disabled, locked)
	case "canvas":
		v.syncCanvas(n, disabled, locked)
	case "bitmap":
		v.syncBitmap(n, disabled, locked)
	case "row", "column":
		for i := range n.Children {
			v.syncNode(&n.Children[i], disabled, locked)
		}
	case "card", "split":
		v.syncWidget(n, disabled, locked)
		for i := range n.Children {
			v.syncNode(&n.Children[i], disabled, locked)
		}
	case "badge", "divider", "progress", "markdown", "image", "list", "tree":
		v.syncWidget(n, disabled, locked)
	case "input", "toggle", "select", "button", "tabs":
		f := v.fields[n.ID]
		pending := v.pending != nil && v.pending.id == n.ID
		if f != nil && f.kind != n.Type && (f.dirty() || pending) {
			return
		}
		if f == nil || f.kind != n.Type {
			f = &nativeField{id: n.ID, kind: n.Type, base: n.Props.Value}
			f.restore(f.base)
			v.fields[n.ID] = f
		}
		f.label, f.visible, f.disabled = cmp.Or(n.Props.Label, n.Props.Text, n.ID), true, disabled
		event := "change"
		switch n.Type {
		case "button":
			event = "activate"
		case "tabs":
			event = "select"
		}
		f.editable = !locked && (!v.readOnly || event == "select") && slices.Contains(n.Events, event)
		if event != "change" {
			return
		}
		preserve := f.dirty() || pending
		if !f.editable {
			f.queued = false
		}
		if !pending && !f.accepted && f.base != n.Props.Value && f.dirty() && f.value() != n.Props.Value {
			f.conflict = true
			f.queued = false
			f.problem = tr("其他视图已更改此值。按 Esc 使用最新值，或重新编辑。", "Another view changed this value. Press Esc to use the latest value or edit again.")
		}
		f.base, f.accepted = n.Props.Value, false
		if !preserve {
			f.restore(f.base)
		}
		v.order = append(v.order, f)
	}
}
