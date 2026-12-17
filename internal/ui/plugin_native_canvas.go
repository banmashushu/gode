package ui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
	gp "gode/pkg/godeplugin"
)

type canvasSceneKey struct {
	revision     uint64
	viewVersion  uint64
	sceneVersion uint64
}

type canvasDragState uint8

const (
	canvasDragIdle canvasDragState = iota
	canvasDragDragging
	canvasDragQueued
	canvasDragSubmitting
	canvasDragConflict
)

type canvasColorToken uint8

const (
	canvasColorNone canvasColorToken = iota
	canvasColorFixed
	canvasColorBg
	canvasColorSurface
	canvasColorBorder
	canvasColorText
	canvasColorTextMuted
	canvasColorAccent
	canvasColorSuccess
	canvasColorWarning
	canvasColorError
	canvasColorSelection
)

type compiledCanvasColor struct {
	token canvasColorToken
	fixed ui.Color
}

func compileCanvasColor(raw string) compiledCanvasColor {
	switch raw {
	case "":
		return compiledCanvasColor{token: canvasColorNone}
	case "theme:bg":
		return compiledCanvasColor{token: canvasColorBg}
	case "theme:surface":
		return compiledCanvasColor{token: canvasColorSurface}
	case "theme:border":
		return compiledCanvasColor{token: canvasColorBorder}
	case "theme:text":
		return compiledCanvasColor{token: canvasColorText}
	case "theme:textMuted":
		return compiledCanvasColor{token: canvasColorTextMuted}
	case "theme:accent":
		return compiledCanvasColor{token: canvasColorAccent}
	case "theme:success":
		return compiledCanvasColor{token: canvasColorSuccess}
	case "theme:warning":
		return compiledCanvasColor{token: canvasColorWarning}
	case "theme:error":
		return compiledCanvasColor{token: canvasColorError}
	case "theme:selection":
		return compiledCanvasColor{token: canvasColorSelection}
	}
	if len(raw) == 7 || len(raw) == 9 {
		r, err1 := strconv.ParseUint(raw[1:3], 16, 8)
		g, err2 := strconv.ParseUint(raw[3:5], 16, 8)
		b, err3 := strconv.ParseUint(raw[5:7], 16, 8)
		a := uint64(255)
		var err4 error
		if len(raw) == 9 {
			a, err4 = strconv.ParseUint(raw[7:9], 16, 8)
		}
		if err1 == nil && err2 == nil && err3 == nil && err4 == nil {
			return compiledCanvasColor{
				token: canvasColorFixed,
				fixed: ui.RGBA(uint8(r), uint8(g), uint8(b), float32(a)/255),
			}
		}
	}
	return compiledCanvasColor{token: canvasColorNone}
}

func (c compiledCanvasColor) resolve(p theme.Palette) ui.Color {
	switch c.token {
	case canvasColorFixed:
		return c.fixed
	case canvasColorBg:
		return p.CardBg
	case canvasColorSurface:
		return p.GroupBg
	case canvasColorBorder:
		return p.Border
	case canvasColorText:
		return p.Text
	case canvasColorTextMuted:
		return p.TextMuted
	case canvasColorAccent:
		return p.Accent
	case canvasColorSuccess:
		return p.Success
	case canvasColorWarning:
		return p.Warning
	case canvasColorError:
		return p.Error
	case canvasColorSelection:
		return p.Selected
	default:
		return ui.Color{}
	}
}

type compiledCanvasOp struct {
	op         gp.CanvasOp
	fill       compiledCanvasColor
	stroke     compiledCanvasColor
	textColor  compiledCanvasColor
	singleLine string
	minX, minY float32
	maxX, maxY float32
	hasBounds  bool
}

type compiledCanvasNode struct {
	isClip   bool
	clipRect ui.Rect
	radius   float32
	children []compiledCanvasNode
	leaf     compiledCanvasOp
}

type compiledCanvasScene struct {
	key        canvasSceneKey
	nodes      []compiledCanvasNode
	hitRegions []gp.HitRegion
	hitStrokes []compiledCanvasColor
}

func compileCanvasScene(key canvasSceneKey, scene gp.CanvasScene) *compiledCanvasScene {
	root := make([]compiledCanvasNode, 0, len(scene.Ops))
	var stack []*[]compiledCanvasNode
	cur := &root
	for _, op := range scene.Ops {
		switch op.Kind {
		case "clipPush":
			*cur = append(*cur, compiledCanvasNode{
				isClip:   true,
				clipRect: ui.Rect{X: op.X, Y: op.Y, W: op.W, H: op.H},
				radius:   op.Radius,
			})
			stack = append(stack, cur)
			parent := &(*cur)[len(*cur)-1]
			cur = &parent.children
		case "clipPop":
			if len(stack) > 0 {
				cur = stack[len(stack)-1]
				stack = stack[:len(stack)-1]
			}
		default:
			compiled := compiledCanvasOp{
				op:        op,
				fill:      compileCanvasColor(op.Fill),
				stroke:    compileCanvasColor(op.Stroke),
				textColor: compileCanvasColor(op.Color),
			}
			if op.Kind == "text" {
				compiled.singleLine = normalizeSingleLineCanvasText(op.Text)
			}
			compiled.minX, compiled.minY, compiled.maxX, compiled.maxY, compiled.hasBounds = computeCanvasOpBounds(op, compiled.singleLine)
			*cur = append(*cur, compiledCanvasNode{leaf: compiled})
		}
	}
	hits := slices.Clone(scene.HitRegions)
	hitStrokes := make([]compiledCanvasColor, len(hits))
	for i, h := range hits {
		hitStrokes[i] = compileCanvasColor(h.HoverStroke)
	}
	return &compiledCanvasScene{
		key:        key,
		nodes:      root,
		hitRegions: hits,
		hitStrokes: hitStrokes,
	}
}

func normalizeSingleLineCanvasText(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return s
}

func computeCanvasOpBounds(op gp.CanvasOp, singleLine string) (minX, minY, maxX, maxY float32, ok bool) {
	pad := max(float32(2), op.StrokeWidth)
	switch op.Kind {
	case "rect":
		return op.X - pad, op.Y - pad, op.X + op.W + pad, op.Y + op.H + pad, true
	case "circle":
		return op.CX - op.R - pad, op.CY - op.R - pad, op.CX + op.R + pad, op.CY + op.R + pad, true
	case "ellipse":
		return op.CX - op.RX - pad, op.CY - op.RY - pad, op.CX + op.RX + pad, op.CY + op.RY + pad, true
	case "line", "polyline":
		if len(op.Points) < 2 {
			return 0, 0, 0, 0, false
		}
		if op.ArrowEnd {
			pad = max(pad, 16)
		}
		minX, maxX = op.Points[0], op.Points[0]
		minY, maxY = op.Points[1], op.Points[1]
		for i := 2; i+1 < len(op.Points); i += 2 {
			minX = min(minX, op.Points[i])
			maxX = max(maxX, op.Points[i])
			minY = min(minY, op.Points[i+1])
			maxY = max(maxY, op.Points[i+1])
		}
		return minX - pad, minY - pad, maxX + pad, maxY + pad, true
	case "path":
		first := true
		for _, seg := range op.Segments {
			for i := 0; i+1 < len(seg.Args); i += 2 {
				x, y := seg.Args[i], seg.Args[i+1]
				if first {
					minX, maxX, minY, maxY = x, x, y, y
					first = false
				} else {
					minX, maxX = min(minX, x), max(maxX, x)
					minY, maxY = min(minY, y), max(maxY, y)
				}
			}
		}
		if first {
			return 0, 0, 0, 0, false
		}
		return minX - pad, minY - pad, maxX + pad, maxY + pad, true
	case "text":
		fs := op.FontSize
		if fs <= 0 {
			fs = 13
		}
		// Conservative single-line bounds accounting for wide CJK/emoji glyphs
		// and all alignment modes (left/center/right).
		w := op.MaxWidth
		if w <= 0 {
			w = float32(len([]rune(singleLine)))*fs*1.2 + fs
		}
		h := fs * 2.2
		switch op.Align {
		case "center":
			if op.MaxWidth > 0 {
				return op.X - pad, op.Y - fs*0.5, op.X + w + pad, op.Y + h, true
			}
			return op.X - w/2 - pad, op.Y - fs*0.5, op.X + w/2 + pad, op.Y + h, true
		case "right":
			if op.MaxWidth > 0 {
				return op.X - pad, op.Y - fs*0.5, op.X + w + pad, op.Y + h, true
			}
			return op.X - w - pad, op.Y - fs*0.5, op.X + pad, op.Y + h, true
		default:
			return op.X - pad, op.Y - fs*0.5, op.X + w + pad, op.Y + h, true
		}
	default:
		return 0, 0, 0, 0, false
	}
}

type canvasFetchFunc = func(context.Context, gp.CanvasRequest) (gp.CanvasScene, error)

// canvasHost bridges a nativeSurfaceView to EditorSession.Canvas without coupling
// widget rendering to App or EditorSession internals.
type canvasHost struct {
	ctx        context.Context
	viewID     string
	revision   uint64
	version    uint64
	paused     bool
	hidden     bool
	fetch      canvasFetchFunc
	post       func(func())
	live       func() bool
	authorized func() bool
	cancelAll  func()
}

type nativeCanvasState struct {
	id       string
	visible  bool
	disabled bool
	locked   bool

	// Camera state in viewport DIPs.
	panX, panY float32
	zoom       float32
	cameraInit bool
	viewW      float32
	viewH      float32

	// Async scene cache.
	fetchSeq    uint64
	loadedKey   canvasSceneKey
	inFlightKey canvasSceneKey
	failedKey   canvasSceneKey
	loading     bool
	cancelFetch context.CancelFunc
	scene       *compiledCanvasScene
	problem     string

	// Pan & hover interaction state.
	hoverHitID string
	panning    bool
	panMoved   bool
	panStartX  float32
	panStartY  float32
	panBaseX   float32
	panBaseY   float32

	// 4-state drag machine (Idle -> Dragging -> Queued -> Submitting -> Idle|Conflict).
	dragState         canvasDragState
	dragHit           gp.HitRegion
	dragKey           canvasSceneKey
	dragStartWorldX   float32
	dragStartWorldY   float32
	dragCurrWorldX    float32
	dragCurrWorldY    float32
	dragPointerStartX float32
	dragPointerStartY float32
	dragMoved         bool
	dragProblem       string
}

func (st *nativeCanvasState) dirty() bool {
	if st.dragState == canvasDragDragging {
		return st.dragMoved
	}
	return st.dragState != canvasDragIdle
}

func (st *nativeCanvasState) blocksRefresh() bool {
	if st.dragState == canvasDragConflict {
		return false
	}
	return st.dirty()
}

func (st *nativeCanvasState) desiredKey(h *canvasHost, cp *gp.CanvasProps) canvasSceneKey {
	if cp == nil {
		return canvasSceneKey{}
	}
	if h == nil {
		return canvasSceneKey{sceneVersion: cp.SceneVersion}
	}
	return canvasSceneKey{
		revision:     h.revision,
		viewVersion:  h.version,
		sceneVersion: cp.SceneVersion,
	}
}

func (st *nativeCanvasState) cancelPendingFetch() {
	st.fetchSeq++
	if st.cancelFetch != nil {
		st.cancelFetch()
		st.cancelFetch = nil
	}
	st.loading = false
	st.inFlightKey = canvasSceneKey{}
}

func (st *nativeCanvasState) cancelDrag() {
	st.dragState = canvasDragIdle
	st.dragMoved = false
	st.dragProblem = ""
	st.dragHit = gp.HitRegion{}
	st.dragKey = canvasSceneKey{}
}

func (st *nativeCanvasState) screenToWorld(sx, sy float32) (float32, float32) {
	z := st.zoom
	if z <= 0 {
		z = 1
	}
	return (sx - st.panX) / z, (sy - st.panY) / z
}

func (st *nativeCanvasState) hitTest(worldX, worldY float32) (gp.HitRegion, bool) {
	if st.scene == nil {
		return gp.HitRegion{}, false
	}
	hits := st.scene.hitRegions
	for i := len(hits) - 1; i >= 0; i-- {
		h := hits[i]
		if worldX >= h.X && worldX < h.X+h.W && worldY >= h.Y && worldY < h.Y+h.H {
			return h, true
		}
	}
	return gp.HitRegion{}, false
}

func (st *nativeCanvasState) zoomAt(factor, anchorX, anchorY, minZ, maxZ float32) {
	if factor <= 0 {
		return
	}
	if st.zoom <= 0 {
		st.zoom = 1
	}
	next := min(maxZ, max(minZ, st.zoom*factor))
	if next == st.zoom {
		return
	}
	ratio := next / st.zoom
	st.panX = anchorX - (anchorX-st.panX)*ratio
	st.panY = anchorY - (anchorY-st.panY)*ratio
	st.zoom = next
}

func canvasZoomBounds(cp *gp.CanvasProps) (float32, float32) {
	minZ := cp.MinZoom
	if minZ <= 0 {
		minZ = 0.2
	}
	maxZ := cp.MaxZoom
	if maxZ <= 0 {
		maxZ = 4.0
	}
	if minZ > maxZ {
		minZ = maxZ
	}
	return minZ, maxZ
}

func clampCanvasWorld(v float32) float32 {
	if v < -gp.MaxCanvasWorld {
		return -gp.MaxCanvasWorld
	}
	if v > gp.MaxCanvasWorld {
		return gp.MaxCanvasWorld
	}
	return v
}

func (v *nativeSurfaceView) syncCanvas(n *gp.Node, disabled, locked bool) {
	if v.canvases == nil {
		v.canvases = make(map[string]*nativeCanvasState)
	}
	st := v.canvases[n.ID]
	if st == nil {
		st = &nativeCanvasState{id: n.ID, zoom: 1}
		v.canvases[n.ID] = st
	}
	st.visible = true
	st.disabled = disabled
	st.locked = locked || v.readOnly
	if cp := n.Props.Canvas; cp != nil {
		want := st.desiredKey(v.canvasHost, cp)
		// Per spec (M1): pre-submission drags (Dragging / Queued) are canceled cleanly
		// on scene change, view invalidation, or editability revocation. Conflict is
		// reserved strictly for rejected submissions.
		if st.dragState == canvasDragDragging || st.dragState == canvasDragQueued {
			if st.dragKey != want || st.disabled || st.locked || !cp.Interactive || !slices.Contains(n.Events, "canvas.dragEnd") {
				if st.dragState == canvasDragQueued && v.action != nil && v.action.id == n.ID && v.action.typ == "canvas.dragEnd" {
					v.action = nil
				}
				st.cancelDrag()
			}
		}
	}
}

func (v *nativeSurfaceView) pruneCanvases() {
	for id, st := range v.canvases {
		if st.visible {
			continue
		}
		st.cancelPendingFetch()
		if st.dragState == canvasDragDragging || st.dragState == canvasDragQueued {
			if st.dragState == canvasDragQueued && v.action != nil && v.action.id == id && v.action.typ == "canvas.dragEnd" {
				v.action = nil
			}
			st.cancelDrag()
		}
		if !st.dirty() {
			delete(v.canvases, id)
		}
	}
}

func (v *nativeSurfaceView) suspendCanvases() {
	if v.canvasHost != nil {
		v.canvasHost.paused = true
	}
	for _, st := range v.canvases {
		st.cancelPendingFetch()
	}
}

func (v *nativeSurfaceView) closeCanvases() {
	for _, st := range v.canvases {
		st.cancelPendingFetch()
	}
	v.canvasHost = nil
}

// resetCanvasBindings drops the bound host session and cached scenes on hot
// reload while preserving camera pan/zoom so the user does not lose viewport position.
func (v *nativeSurfaceView) resetCanvasBindings() {
	v.canvasHost = nil
	for _, st := range v.canvases {
		st.cancelPendingFetch()
		st.scene = nil
		st.loadedKey = canvasSceneKey{}
		st.failedKey = canvasSceneKey{}
		st.problem = ""
		if st.dragState == canvasDragDragging || st.dragState == canvasDragQueued {
			st.cancelDrag()
		}
	}
}

func (v *nativeSurfaceView) orphanedCanvasDrafts(c *ui.Context, p theme.Palette) {
	for id, st := range v.canvases {
		if st.visible || !st.dirty() {
			continue
		}
		ui.Column(c.Key(st)).FillWidth().Padding(8).Gap(6).Background(p.Warning.Alpha(.12)).Children(func() {
			msg := st.dragProblem
			if msg == "" {
				msg = tr("画布已移除或发生拖拽冲突，请放弃未提交的拖拽。", "The canvas was removed or had a drag conflict. Discard the pending drag.")
			}
			ui.Text(c, msg).TextColor(p.Text).Wrap()
			if ui.Button(c, tr("放弃拖拽", "Discard drag")).Clicked() {
				st.cancelDrag()
				delete(v.canvases, id)
			}
		})
	}
}

func (a *App) bindCanvasHost(t *editorTab, pane int, busy bool) {
	e := t.surface
	v := &e.views[pane]
	if !gp.HasCanvas(v.tree.Root) && len(v.controls.canvases) == 0 {
		return
	}
	h := v.controls.canvasHost
	if h == nil {
		s, id := e.session, v.id
		h = &canvasHost{
			ctx:        e.ctx,
			viewID:     id,
			revision:   v.tree.Revision,
			version:    v.tree.ViewVersion,
			fetch:      s.Canvas,
			post:       a.postUI,
			live:       func() bool { return t.surface == e && e.session == s && v.id == id && v.controls.canvasHost == h },
			authorized: s.Alive,
		}
		h.cancelAll = func() {
			if v.controls.canvasHost == h {
				v.controls.suspendCanvases()
			}
		}
		v.controls.canvasHost = h
	}
	h.revision = v.tree.Revision
	h.version = v.tree.ViewVersion
	h.paused = busy
	a.trackCanvasHost(h)
}

func (a *App) trackCanvasHost(h *canvasHost) {
	if a.plugins.visibleCanvases == nil {
		a.plugins.visibleCanvases = make(map[*canvasHost]bool)
	}
	h.hidden = false
	a.plugins.visibleCanvases[h] = true
}

func (a *App) finishCanvasFrame() {
	for h, visible := range a.plugins.visibleCanvases {
		if visible {
			a.plugins.visibleCanvases[h] = false
		} else {
			delete(a.plugins.visibleCanvases, h)
			h.hidden = true
			h.paused = true
			if h.cancelAll != nil {
				h.cancelAll()
			}
		}
	}
}

func isTransientCanvasError(err error) bool {
	var rpc *gp.RPCError
	if errors.As(err, &rpc) {
		return rpc.Code == gp.CodeBusy || rpc.Code == gp.CodeStale
	}
	return errors.Is(err, context.Canceled)
}

func (v *nativeSurfaceView) ensureCanvasScene(n *gp.Node, st *nativeCanvasState) {
	h := v.canvasHost
	if h == nil || h.fetch == nil || h.paused || h.hidden || n.Props.Canvas == nil {
		return
	}
	want := st.desiredKey(h, n.Props.Canvas)
	if st.scene != nil && st.loadedKey == want {
		return
	}
	if st.loading && st.inFlightKey == want {
		return
	}
	if st.problem != "" && st.failedKey == want {
		return
	}
	st.cancelPendingFetch()
	parentCtx := h.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	fetchCtx, cancel := context.WithCancel(parentCtx)
	st.fetchSeq++
	seq := st.fetchSeq
	st.cancelFetch = cancel
	st.loading = true
	st.inFlightKey = want
	st.problem = ""
	st.failedKey = canvasSceneKey{}
	req := gp.CanvasRequest{
		ViewID:       h.viewID,
		NodeID:       n.ID,
		Revision:     want.revision,
		ViewVersion:  want.viewVersion,
		SceneVersion: want.sceneVersion,
	}
	fetch := h.fetch
	post := h.post
	live := h.live
	authorized := h.authorized
	go func() {
		scene, err := fetch(fetchCtx, req)
		canceled := fetchCtx.Err() != nil
		cancel()
		var compiled *compiledCanvasScene
		if err == nil && !canceled {
			compiled = compileCanvasScene(want, scene)
		}
		deliver := func() {
			if live != nil && !live() {
				return
			}
			// Guard by unique sequence ID so a canceled fetch can never clobber a
			// newer replacement fetch sharing the same canvasSceneKey (H4).
			if st.fetchSeq != seq || !st.visible {
				return
			}
			st.loading = false
			st.cancelFetch = nil
			st.inFlightKey = canvasSceneKey{}
			if canceled {
				return
			}
			if authorized != nil && !authorized() {
				return
			}
			if h.revision != want.revision || h.version != want.viewVersion {
				return
			}
			if err != nil {
				if isTransientCanvasError(err) {
					// Allow automatic retry once the session/view settles without caching a sticky error.
					return
				}
				st.problem = err.Error()
				st.failedKey = want
				return
			}
			st.scene = compiled
			st.loadedKey = want
			st.problem = ""
			st.failedKey = canvasSceneKey{}
		}
		if post != nil {
			post(deliver)
		} else {
			deliver()
		}
	}()
}

func (v *nativeSurfaceView) drawCanvasNode(c *ui.Context, p theme.Palette, n *gp.Node, inRow, frozen, bounded bool) {
	cp := n.Props.Canvas
	st := v.canvases[n.ID]
	if cp == nil || st == nil {
		return
	}
	v.ensureCanvasScene(n, st)
	want := st.desiredKey(v.canvasHost, cp)
	sceneCurrent := st.scene != nil && st.loadedKey == want

	wrap := ui.Column(c.Key(n.ID)).Gap(4).MinWidth(0).MinHeight(0).Clip()
	if bounded {
		wrap.Grow(cmp.Or(n.Props.Grow, 1)).FillWidth()
	} else if inRow {
		wrap.Basis(240).Grow(cmp.Or(n.Props.Grow, 1)).Height(400)
	} else {
		wrap.FillWidth().Height(420).Shrink(0)
	}
	wrap.Children(func() {
		if st.dragState == canvasDragConflict {
			ui.Row(c.Key("drag-conflict")).FillWidth().Shrink(0).Padding(6, 10).Gap(8).AlignItems(ui.Center).
				Radius(theme.RadiusRow).Background(p.Warning.Alpha(0.14)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.45)).Children(func() {
				msg := st.dragProblem
				if msg == "" {
					msg = tr("画布拖拽未能提交，请按 Esc 取消。", "Canvas drag could not be applied. Press Esc to discard.")
				}
				ui.Text(c, msg).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).Wrap()
				if ui.Button(c.Key("drag-discard"), tr("取消拖拽", "Cancel Drag")).Clicked() {
					st.cancelDrag()
				}
			})
		}
		if st.problem != "" {
			ui.Row(c.Key("canvas-err")).FillWidth().Shrink(0).Padding(6, 10).Gap(8).AlignItems(ui.Center).
				Radius(theme.RadiusRow).Background(p.Warning.Alpha(0.10)).Children(func() {
				ui.Text(c, tr("画布加载失败：", "Failed to load canvas: ")+st.problem).FontSize(11.5).TextColor(p.Warning).Grow(1).MinWidth(0).Wrap()
				if ui.Button(c.Key("canvas-retry"), tr("重试", "Retry")).Clicked() {
					st.problem = ""
					st.failedKey = canvasSceneKey{}
					c.Invalidate()
				}
			})
		}

		box := ui.Box(c.Key("canvas-surface")).FillWidth().Grow(1).MinWidth(0).MinHeight(0).Clip().
			Radius(theme.RadiusRow).BorderWidth(1).BorderColor(p.Border).Background(p.CardBg).Focusable()
		if cp.Label != "" {
			box.Label(cp.Label)
		} else {
			box.Label(tr("原生矢量画布", "Native vector canvas"))
		}
		if v.requestFocus && !st.disabled && (v.focusID == "" || v.focusID == n.ID) {
			box.Focus()
			v.requestFocus = false
		}
		if box.FocusLeft() && st.dragState == canvasDragDragging {
			st.cancelDrag()
		}

		bounds := box.Bounds()
		if bounds.W > 0 && bounds.H > 0 {
			st.viewW, st.viewH = bounds.W, bounds.H
			if !st.cameraInit {
				minZ, maxZ := canvasZoomBounds(cp)
				fit := float32(1)
				if cp.WorldWidth > 0 && cp.WorldHeight > 0 {
					fit = min(1, min(bounds.W/cp.WorldWidth, bounds.H/cp.WorldHeight))
				}
				st.zoom = min(maxZ, max(minZ, fit))
				st.panX = max(0, (bounds.W-cp.WorldWidth*st.zoom)/2)
				st.panY = max(0, (bounds.H-cp.WorldHeight*st.zoom)/2)
				st.cameraInit = true
			}
		}

		// Hover hit testing & cursor/tooltip feedback (only when scene is current).
		st.hoverHitID = ""
		px, py, over := box.PointerPosition()
		if st.dragState == canvasDragDragging && st.dragMoved {
			box.Cursor(ui.CursorGrabbing)
		} else if st.panning && st.panMoved {
			box.Cursor(ui.CursorGrabbing)
		} else if over && sceneCurrent && cp.Interactive && !st.disabled {
			wx, wy := st.screenToWorld(px, py)
			if hit, ok := st.hitTest(wx, wy); ok {
				st.hoverHitID = hit.ID
				canDrag := hit.Draggable && !st.locked && slices.Contains(n.Events, "canvas.dragEnd")
				box.Cursor(canvasCursorFor(hit.Cursor, canDrag))
				if hit.Tooltip != "" {
					box.Tooltip(hit.Tooltip)
				}
			} else if cp.PanZoom {
				box.Cursor(ui.CursorGrab)
			}
		} else if cp.PanZoom {
			box.Cursor(ui.CursorGrab)
		}

		box.HandleInput(func(ev ui.InputEvent) bool {
			return v.handleCanvasInput(c, n, cp, st, frozen, ev)
		})

		box.Draw(func(painter *ui.Painter, r ui.Rect) {
			drawPluginCanvas(painter, r, p, cp, st)
		})
	})
}

func canvasCursorFor(name string, canDrag bool) ui.Cursor {
	switch name {
	case "default":
		return ui.CursorDefault
	case "pointer":
		return ui.CursorPointer
	case "grab":
		return ui.CursorGrab
	case "move":
		if canDrag {
			return ui.CursorMove
		}
		return ui.CursorPointer
	case "crosshair":
		return ui.CursorCrosshair
	case "ew-resize":
		return ui.CursorResizeEW
	case "ns-resize":
		return ui.CursorResizeNS
	}
	if canDrag {
		return ui.CursorMove
	}
	return ui.CursorPointer
}

func canvasMouseButtonName(button int) string {
	switch button {
	case 0:
		return "left"
	case 1:
		return "right"
	case 2:
		return "middle"
	default:
		return "left"
	}
}

func (v *nativeSurfaceView) handleCanvasInput(c *ui.Context, n *gp.Node, cp *gp.CanvasProps, st *nativeCanvasState, frozen bool, ev ui.InputEvent) bool {
	minZ, maxZ := canvasZoomBounds(cp)
	want := st.desiredKey(v.canvasHost, cp)
	sceneCurrent := st.scene != nil && st.loadedKey == want

	switch ev.Kind {
	case ui.InputKeyDown:
		if ev.Key == ui.KeyEscape {
			if st.dragState == canvasDragDragging || st.dragState == canvasDragConflict {
				st.cancelDrag()
				c.Invalidate()
				return true
			}
			if st.panning {
				st.panning = false
				st.panMoved = false
				c.Invalidate()
				return true
			}
		}
		return false

	case ui.InputZoom:
		if !cp.PanZoom || ev.Scale <= 0 {
			return false
		}
		st.zoomAt(ev.Scale, ev.X, ev.Y, minZ, maxZ)
		c.Invalidate()
		return true

	case ui.InputScroll:
		if !cp.PanZoom {
			return false
		}
		if ev.Mods&(ui.Ctrl|ui.Cmd) != 0 {
			if ev.DY == 0 {
				return false
			}
			st.zoomAt(float32(math.Exp(float64(-ev.DY)*0.01)), ev.X, ev.Y, minZ, maxZ)
			c.Invalidate()
			return true
		}
		st.panX -= ev.DX
		st.panY -= ev.DY
		c.Invalidate()
		return true

	case ui.InputPointerDown:
		// Never call frame-scoped Element.Focus() from an input callback (B1);
		// MyGo already focuses primary-button targets automatically.
		wx, wy := st.screenToWorld(ev.X, ev.Y)
		var hit gp.HitRegion
		var hasHit bool
		if sceneCurrent {
			hit, hasHit = st.hitTest(wx, wy)
		}
		if ev.Button == 1 {
			if sceneCurrent && cp.Interactive && !st.disabled && !frozen && v.action == nil && slices.Contains(n.Events, "canvas.contextMenu") {
				v.queueCanvasClick(n.ID, "canvas.contextMenu", hit.ID, st.loadedKey.sceneVersion, wx, wy, ev.X, ev.Y, st.zoom, "right")
				c.Invalidate()
				return true
			}
			return false
		}
		if ev.Button != 0 {
			return false
		}
		if sceneCurrent && hasHit && hit.Draggable && cp.Interactive && !st.locked && !st.disabled && !frozen &&
			st.dragState == canvasDragIdle && v.action == nil && slices.Contains(n.Events, "canvas.dragEnd") {
			st.dragState = canvasDragDragging
			st.dragHit = hit
			st.dragKey = st.loadedKey
			st.dragStartWorldX, st.dragStartWorldY = clampCanvasWorld(wx), clampCanvasWorld(wy)
			st.dragCurrWorldX, st.dragCurrWorldY = st.dragStartWorldX, st.dragStartWorldY
			st.dragPointerStartX, st.dragPointerStartY = ev.X, ev.Y
			st.dragMoved = false
			st.dragProblem = ""
			return true
		}
		st.panning = true
		st.panMoved = false
		st.panStartX, st.panStartY = ev.X, ev.Y
		st.panBaseX, st.panBaseY = st.panX, st.panY
		return true

	case ui.InputPointerMove:
		if st.dragState == canvasDragDragging {
			if ev.Canceled || !sceneCurrent || st.dragKey != want {
				st.cancelDrag()
				c.Invalidate()
				return true
			}
			dx, dy := ev.X-st.dragPointerStartX, ev.Y-st.dragPointerStartY
			if st.dragMoved || dx*dx+dy*dy > 16 {
				st.dragMoved = true
				wx, wy := st.screenToWorld(ev.X, ev.Y)
				st.dragCurrWorldX, st.dragCurrWorldY = clampCanvasWorld(wx), clampCanvasWorld(wy)
				c.Invalidate()
			}
			return true
		}
		if st.panning {
			if ev.Canceled {
				st.panning = false
				st.panMoved = false
				return true
			}
			dx, dy := ev.X-st.panStartX, ev.Y-st.panStartY
			if cp.PanZoom && (st.panMoved || dx*dx+dy*dy > 16) {
				st.panMoved = true
				st.panX = st.panBaseX + dx
				st.panY = st.panBaseY + dy
				c.Invalidate()
			}
			return true
		}
		return false

	case ui.InputPointerUp:
		wx, wy := st.screenToWorld(ev.X, ev.Y)
		if st.dragState == canvasDragDragging {
			if ev.Canceled || !sceneCurrent || st.dragKey != want {
				st.cancelDrag()
				c.Invalidate()
				return true
			}
			if st.dragMoved {
				if frozen || st.disabled || st.locked || !cp.Interactive || v.action != nil || !slices.Contains(n.Events, "canvas.dragEnd") {
					st.cancelDrag()
					c.Invalidate()
					return true
				}
				st.dragCurrWorldX, st.dragCurrWorldY = clampCanvasWorld(wx), clampCanvasWorld(wy)
				// Enter Queued (not Submitting) until dispatch() makes this event v.pending (H1).
				st.dragState = canvasDragQueued
				payload, _ := json.Marshal(gp.CanvasDragPayload{
					HitID:        st.dragHit.ID,
					SceneVersion: st.dragKey.sceneVersion,
					StartX:       st.dragStartWorldX,
					StartY:       st.dragStartWorldY,
					X:            st.dragCurrWorldX,
					Y:            st.dragCurrWorldY,
				})
				v.action = &nativeInteraction{id: n.ID, typ: "canvas.dragEnd", value: json.RawMessage(payload)}
				c.Invalidate()
				return true
			}
			// Pointer did not exceed drag threshold: treat as click / dblclick.
			hitID := st.dragHit.ID
			sceneVer := st.dragKey.sceneVersion
			st.cancelDrag()
			v.emitCanvasPointerClick(n, cp, st, frozen, hitID, sceneVer, wx, wy, ev)
			c.Invalidate()
			return true
		}
		if st.panning {
			moved := st.panMoved
			st.panning = false
			st.panMoved = false
			if !ev.Canceled && !moved && sceneCurrent {
				hitID := ""
				if hit, ok := st.hitTest(wx, wy); ok {
					hitID = hit.ID
				}
				v.emitCanvasPointerClick(n, cp, st, frozen, hitID, st.loadedKey.sceneVersion, wx, wy, ev)
				c.Invalidate()
			}
			return true
		}
		if ev.Button == 2 && !ev.Canceled && sceneCurrent {
			hitID := ""
			if hit, ok := st.hitTest(wx, wy); ok {
				hitID = hit.ID
			}
			v.emitCanvasPointerClick(n, cp, st, frozen, hitID, st.loadedKey.sceneVersion, wx, wy, ev)
			c.Invalidate()
			return true
		}
		return false
	}
	return false
}

func (v *nativeSurfaceView) emitCanvasPointerClick(n *gp.Node, cp *gp.CanvasProps, st *nativeCanvasState, frozen bool, hitID string, sceneVer uint64, wx, wy float32, ev ui.InputEvent) {
	if !cp.Interactive || st.disabled || frozen || v.action != nil || sceneVer == 0 {
		return
	}
	typ := "canvas.click"
	if ev.Clicks >= 2 && slices.Contains(n.Events, "canvas.dblclick") {
		typ = "canvas.dblclick"
	} else if !slices.Contains(n.Events, "canvas.click") {
		return
	}
	v.queueCanvasClick(n.ID, typ, hitID, sceneVer, wx, wy, ev.X, ev.Y, st.zoom, canvasMouseButtonName(ev.Button))
}

func (v *nativeSurfaceView) queueCanvasClick(nodeID, typ, hitID string, sceneVer uint64, wx, wy, vx, vy, zoom float32, button string) {
	if zoom <= 0 {
		zoom = 1
	}
	payload, _ := json.Marshal(gp.CanvasClickPayload{
		HitID:        hitID,
		SceneVersion: sceneVer,
		X:            clampCanvasWorld(wx),
		Y:            clampCanvasWorld(wy),
		ViewX:        clampCanvasWorld(vx),
		ViewY:        clampCanvasWorld(vy),
		Zoom:         zoom,
		Button:       button,
	})
	v.action = &nativeInteraction{id: nodeID, typ: typ, value: json.RawMessage(payload)}
}

func drawPluginCanvas(p *ui.Painter, r ui.Rect, pal theme.Palette, cp *gp.CanvasProps, st *nativeCanvasState) {
	z := st.zoom
	if z <= 0 {
		z = 1
	}
	ox := r.X + st.panX
	oy := r.Y + st.panY

	// Inset outer clip to respect the 1px rounded border (L3).
	clipR := ui.Rect{
		X: r.X + 1,
		Y: r.Y + 1,
		W: max(0, r.W-2),
		H: max(0, r.H-2),
	}
	clipRad := max(float32(0), theme.RadiusRow-1)
	p.Clip(clipR, clipRad, func() {
		vis := p.Visible()
		left := (vis.X - ox) / z
		top := (vis.Y - oy) / z
		right := left + vis.W/z
		bottom := top + vis.H/z

		drawCanvasGrid(p, pal, cp, ox, oy, z, left, top, right, bottom)

		if st.scene == nil {
			if st.loading {
				sp := ui.Span{Text: tr("正在加载矢量画布…", "Loading vector canvas…"), Size: 12, Color: pal.TextMuted}
				tw, th := p.MeasureText(0, sp)
				p.RichText(r.X+(r.W-tw)/2, r.Y+(r.H-th)/2, 0, sp)
			}
			return
		}

		drawCompiledCanvasNodes(p, pal, st.scene.nodes, ox, oy, z, left, top, right, bottom)

		// Hover outline on interactive hit region.
		if st.hoverHitID != "" && st.dragState == canvasDragIdle {
			for i, h := range st.scene.hitRegions {
				if h.ID == st.hoverHitID {
					col := st.scene.hitStrokes[i].resolve(pal)
					if col.A == 0 {
						col = pal.Accent
					}
					hr := ui.Rect{X: ox + h.X*z, Y: oy + h.Y*z, W: h.W * z, H: h.H * z}
					p.Stroke(hr, col, 4*z, max(1.5, 2*z))
					break
				}
			}
		}

		// Local 60fps ghost preview while dragging, queued, submitting, or in conflict.
		if st.dragState != canvasDragIdle && st.dragMoved {
			dx := st.dragCurrWorldX - st.dragStartWorldX
			dy := st.dragCurrWorldY - st.dragStartWorldY
			gx := ox + (st.dragHit.X+dx)*z
			gy := oy + (st.dragHit.Y+dy)*z
			gw := st.dragHit.W * z
			gh := st.dragHit.H * z
			col := pal.Accent
			if st.dragState == canvasDragConflict {
				col = pal.Warning
			}
			ghost := ui.Rect{X: gx, Y: gy, W: gw, H: gh}
			p.Fill(ghost, col.Alpha(0.14), 6*z)
			p.StrokeDashed(ghost, col, 6*z, max(1.5, 2*z))
		}
	})
}

func drawCanvasGrid(p *ui.Painter, pal theme.Palette, cp *gp.CanvasProps, ox, oy, z, left, top, right, bottom float32) {
	if cp.GridStyle != "dots" && cp.GridStyle != "lines" {
		return
	}
	spacing := cp.GridSpacing
	if spacing <= 0 {
		spacing = 24
	}
	for spacing*z < 10 {
		spacing *= 2
	}
	startX := float32(math.Floor(float64(max(0, left)/spacing))) * spacing
	endX := min(cp.WorldWidth, right)
	startY := float32(math.Floor(float64(max(0, top)/spacing))) * spacing
	endY := min(cp.WorldHeight, bottom)
	if startX > endX || startY > endY {
		return
	}
	gridCol := pal.Border.Alpha(0.55)
	if cp.GridStyle == "lines" {
		y0 := oy + max(0, top)*z
		y1 := oy + endY*z
		x0 := ox + max(0, left)*z
		x1 := ox + endX*z
		for x := startX; x <= endX; x += spacing {
			sx := ox + x*z
			p.Fill(ui.Rect{X: sx, Y: y0, W: 1, H: max(0, y1-y0)}, gridCol, 0)
		}
		for y := startY; y <= endY; y += spacing {
			sy := oy + y*z
			p.Fill(ui.Rect{X: x0, Y: sy, W: max(0, x1-x0), H: 1}, gridCol, 0)
		}
		return
	}
	dotSize := max(float32(1.5), min(float32(3), 1.8*z))
	half := dotSize / 2
	drawn := 0
	const maxDots = 4096
	for y := startY; y <= endY && drawn < maxDots; y += spacing {
		sy := oy + y*z - half
		for x := startX; x <= endX && drawn < maxDots; x += spacing {
			sx := ox + x*z - half
			p.Fill(ui.Rect{X: sx, Y: sy, W: dotSize, H: dotSize}, gridCol, half)
			drawn++
		}
	}
}

func truncateCanvasSingleLine(p *ui.Painter, sp ui.Span, maxW float32) (string, float32) {
	tw, _ := p.MeasureText(0, sp)
	if maxW <= 0 || tw <= maxW {
		return sp.Text, tw
	}
	runes := []rune(sp.Text)
	if len(runes) == 0 {
		return "", 0
	}
	ell := sp
	ell.Text = "…"
	ew, _ := p.MeasureText(0, ell)
	if ew >= maxW {
		return "…", ew
	}
	lo, hi := 0, len(runes)
	best := "…"
	bestW := ew
	for lo < hi {
		mid := (lo + hi + 1) / 2
		cand := string(runes[:mid]) + "…"
		probe := sp
		probe.Text = cand
		w, _ := p.MeasureText(0, probe)
		if w <= maxW {
			best = cand
			bestW = w
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return best, bestW
}

func drawCompiledCanvasNodes(p *ui.Painter, pal theme.Palette, nodes []compiledCanvasNode, ox, oy, z, left, top, right, bottom float32) {
	for i := range nodes {
		cn := &nodes[i]
		if cn.isClip {
			cr := cn.clipRect
			if cr.X+cr.W < left || cr.Y+cr.H < top || cr.X > right || cr.Y > bottom {
				continue
			}
			screenClip := ui.Rect{X: ox + cr.X*z, Y: oy + cr.Y*z, W: cr.W * z, H: cr.H * z}
			p.Clip(screenClip, cn.radius*z, func() {
				drawCompiledCanvasNodes(p, pal, cn.children, ox, oy, z, max(left, cr.X), max(top, cr.Y), min(right, cr.X+cr.W), min(bottom, cr.Y+cr.H))
			})
			continue
		}
		c := &cn.leaf
		if c.hasBounds && (c.maxX < left || c.maxY < top || c.minX > right || c.minY > bottom) {
			continue
		}
		op := &c.op
		fill := c.fill.resolve(pal)
		stroke := c.stroke.resolve(pal)
		sw := op.StrokeWidth * z
		if stroke.A > 0 && sw <= 0 {
			sw = max(1, z)
		} else if sw > 0 {
			sw = max(0.75, sw)
		}
		switch op.Kind {
		case "rect":
			rect := ui.Rect{X: ox + op.X*z, Y: oy + op.Y*z, W: op.W * z, H: op.H * z}
			rad := op.Radius * z
			if fill.A > 0 {
				p.Fill(rect, fill, rad)
			}
			if stroke.A > 0 {
				if op.Dashed {
					p.StrokeDashed(rect, stroke, rad, sw)
				} else {
					p.Stroke(rect, stroke, rad, sw)
				}
			}
		case "circle":
			var path ui.Path
			path.Circle(ox+op.CX*z, oy+op.CY*z, op.R*z)
			if fill.A > 0 {
				p.FillPath(&path, fill)
			}
			if stroke.A > 0 {
				if op.Dashed {
					path.Dash(0, 5*z, 4*z)
				}
				p.StrokePath(&path, sw, stroke)
			}
		case "ellipse":
			cx, cy := ox+op.CX*z, oy+op.CY*z
			rx, ry := op.RX*z, op.RY*z
			dx, dy := rx*0.55228475, ry*0.55228475
			var path ui.Path
			path.MoveTo(cx+rx, cy).
				CubeTo(cx+rx, cy+dy, cx+dx, cy+ry, cx, cy+ry).
				CubeTo(cx-dx, cy+ry, cx-rx, cy+dy, cx-rx, cy).
				CubeTo(cx-rx, cy-dy, cx-dx, cy-ry, cx, cy-ry).
				CubeTo(cx+dx, cy-ry, cx+rx, cy-dy, cx+rx, cy).Close()
			if fill.A > 0 {
				p.FillPath(&path, fill)
			}
			if stroke.A > 0 {
				if op.Dashed {
					path.Dash(0, 5*z, 4*z)
				}
				p.StrokePath(&path, sw, stroke)
			}
		case "line", "polyline":
			if len(op.Points) < 4 {
				continue
			}
			var path ui.Path
			path.MoveTo(ox+op.Points[0]*z, oy+op.Points[1]*z)
			for j := 2; j+1 < len(op.Points); j += 2 {
				path.LineTo(ox+op.Points[j]*z, oy+op.Points[j+1]*z)
			}
			if stroke.A > 0 {
				if op.Dashed {
					path.Dash(0, 5*z, 4*z)
				}
				p.StrokePath(&path, sw, stroke)
				if op.ArrowEnd {
					nPts := len(op.Points)
					drawCanvasArrow(p,
						ox+op.Points[nPts-4]*z, oy+op.Points[nPts-3]*z,
						ox+op.Points[nPts-2]*z, oy+op.Points[nPts-1]*z,
						stroke, sw, z)
				}
			}
		case "path":
			var path ui.Path
			for _, seg := range op.Segments {
				switch seg.Op {
				case "M":
					path.MoveTo(ox+seg.Args[0]*z, oy+seg.Args[1]*z)
				case "L":
					path.LineTo(ox+seg.Args[0]*z, oy+seg.Args[1]*z)
				case "Q":
					path.QuadTo(ox+seg.Args[0]*z, oy+seg.Args[1]*z, ox+seg.Args[2]*z, oy+seg.Args[3]*z)
				case "C":
					path.CubeTo(ox+seg.Args[0]*z, oy+seg.Args[1]*z, ox+seg.Args[2]*z, oy+seg.Args[3]*z, ox+seg.Args[4]*z, oy+seg.Args[5]*z)
				case "Z":
					path.Close()
				}
			}
			if op.FillRule == "evenodd" {
				path.FillRule(ui.EvenOdd)
			}
			if fill.A > 0 {
				p.FillPath(&path, fill)
			}
			if stroke.A > 0 {
				if op.Dashed {
					path.Dash(0, 5*z, 4*z)
				}
				p.StrokePath(&path, sw, stroke)
			}
		case "text":
			fs := op.FontSize
			if fs <= 0 {
				fs = 13
			}
			if fs*z < 2 {
				continue
			}
			col := c.textColor.resolve(pal)
			if col.A == 0 {
				col = pal.Text
			}
			sp := ui.Span{Text: c.singleLine, Size: fs * z, Color: col}
			if op.Bold {
				sp.Weight = 600
			}
			maxW := op.MaxWidth * z
			text, tw := truncateCanvasSingleLine(p, sp, maxW)
			sp.Text = text
			tx := ox + op.X*z
			ty := oy + op.Y*z
			switch op.Align {
			case "center":
				if maxW > 0 {
					tx += (maxW - tw) / 2
				} else {
					tx -= tw / 2
				}
			case "right":
				if maxW > 0 {
					tx += maxW - tw
				} else {
					tx -= tw
				}
			}
			// Pass maxW=0 so RichText renders as a single truncated line without wrapping (M5).
			p.RichText(tx, ty, 0, sp)
		}
	}
}

func drawCanvasArrow(p *ui.Painter, x0, y0, x1, y1 float32, color ui.Color, sw, z float32) {
	dx, dy := x1-x0, y1-y0
	length := float32(math.Hypot(float64(dx), float64(dy)))
	if length == 0 {
		return
	}
	scale := max(8*z, sw*3.5) / length
	dx, dy = dx*scale, dy*scale
	var arrow ui.Path
	arrow.MoveTo(x1, y1).
		LineTo(x1-dx-dy*0.45, y1-dy+dx*0.45).
		LineTo(x1-dx+dy*0.45, y1-dy-dx*0.45).
		Close()
	p.FillPath(&arrow, color)
}
