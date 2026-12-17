package ui

import (
	"cmp"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"image"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/plugins"
	"gode/internal/theme"
	gp "gode/pkg/godeplugin"
)

const (
	bitmapResizeDebounce  = 50 * time.Millisecond
	hostBitmapBudgetBytes = 64 << 20 // 64 MiB shared RGBA budget across all plugin bitmaps
	bitmapDecodeWorkers   = 2
	maxBitmapBusyRetries  = 3
)

type bitmapBudgetEntry struct {
	st    *nativeBitmapState
	bytes int64
}

// hostBitmapBudget enforces the shared 64 MiB host-wide RGBA memory budget and
// bounded background decode concurrency across all plugin bitmap nodes (B1).
type hostBitmapBudget struct {
	mu      sync.Mutex
	budget  int64
	used    int64
	order   *list.List
	entries map[*nativeBitmapState]*list.Element
	sem     chan struct{}
}

func newHostBitmapBudget(budget int64, workers int) *hostBitmapBudget {
	if budget <= 0 {
		budget = hostBitmapBudgetBytes
	}
	if workers <= 0 {
		workers = bitmapDecodeWorkers
	}
	return &hostBitmapBudget{
		budget:  budget,
		order:   list.New(),
		entries: make(map[*nativeBitmapState]*list.Element),
		sem:     make(chan struct{}, workers),
	}
}

var sharedBitmapBudget = newHostBitmapBudget(hostBitmapBudgetBytes, bitmapDecodeWorkers)

func (b *hostBitmapBudget) acquireDecode(ctx context.Context) error {
	select {
	case b.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *hostBitmapBudget) releaseDecode() {
	<-b.sem
}

// retain accounts for st's live RGBA byte footprint on the UI thread and evicts
// oldest inactive/hidden frames first whenever total bytes exceed the 64 MiB cap.
func (b *hostBitmapBudget) retain(st *nativeBitmapState, bytes int64) {
	if st == nil || bytes <= 0 {
		return
	}
	var evicted []*nativeBitmapState
	b.mu.Lock()
	if el, ok := b.entries[st]; ok {
		ent := el.Value.(*bitmapBudgetEntry)
		b.used -= ent.bytes
		ent.bytes = bytes
		b.used += bytes
		b.order.MoveToFront(el)
	} else {
		el := b.order.PushFront(&bitmapBudgetEntry{st: st, bytes: bytes})
		b.entries[st] = el
		b.used += bytes
	}
	// Evict only oldest inactive/hidden bitmaps so visible frames never thrash
	// into a continuous refetch loop (M3).
	for el := b.order.Back(); el != nil && b.used > b.budget; {
		prev := el.Prev()
		ent := el.Value.(*bitmapBudgetEntry)
		if ent.st == st || (ent.st.visible && !ent.st.isHidden()) {
			el = prev
			continue
		}
		b.order.Remove(el)
		delete(b.entries, ent.st)
		b.used -= ent.bytes
		evicted = append(evicted, ent.st)
		el = prev
	}
	b.mu.Unlock()
	for _, victim := range evicted {
		victim.evictPixels()
	}
}

func (b *hostBitmapBudget) touch(st *nativeBitmapState) {
	if st == nil {
		return
	}
	b.mu.Lock()
	if el, ok := b.entries[st]; ok {
		b.order.MoveToFront(el)
	}
	b.mu.Unlock()
}

func (b *hostBitmapBudget) release(st *nativeBitmapState) {
	if st == nil {
		return
	}
	b.mu.Lock()
	if el, ok := b.entries[st]; ok {
		ent := el.Value.(*bitmapBudgetEntry)
		b.order.Remove(el)
		delete(b.entries, st)
		b.used -= ent.bytes
	}
	b.mu.Unlock()
}

func (b *hostBitmapBudget) usedBytes() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

type bitmapRenderKey struct {
	revision    uint64
	viewVersion uint64
	frameSeq    uint64
	logicalW    int
	logicalH    int
	pixelW      int
	pixelH      int
	scaleMilli  int
	dark        bool
}

type bitmapFetchFunc = func(context.Context, gp.BitmapRenderRequest) (gp.BitmapRenderResult, error)
type bitmapFrameFetchFunc = func(context.Context, gp.BitmapRenderRequest) (plugins.BitmapFrame, error)

// bitmapHost bridges a nativeSurfaceView to EditorSession.RenderBitmapFrame.
type bitmapHost struct {
	ctx            context.Context
	viewID         string
	revision       uint64
	version        uint64
	paused         bool
	hidden         bool
	fetch          bitmapFetchFunc
	fetchFrame     bitmapFrameFetchFunc
	post           func(func())
	live           func() bool
	authorized     func() bool
	cancelAll      func()
	requestRefresh func()
}

type nativeBitmapState struct {
	id       string
	visible  bool
	disabled bool
	locked   bool
	hostRef  *bitmapHost

	// Rendered bitmap owned by the UI thread.
	bitmap      *ui.Bitmap
	imgW        int
	imgH        int
	loadedLogW  float32
	loadedLogH  float32
	loadedScale float32
	pixelated   bool

	// Viewport, clip & DPI tracking.
	scale            float32
	viewW, viewH     float32
	lastLocalClip    ui.Rect
	zeroSizeNotified bool
	lastReqW         int
	lastReqH         int
	resizeGen        uint64
	resizeTimer      *time.Timer
	resizePending    bool
	resizeUntil      time.Time

	// Async fetch tracking.
	fetchSeq    uint64
	wantKey     bitmapRenderKey
	loadedKey   bitmapRenderKey
	inFlightKey bitmapRenderKey
	failedKey   bitmapRenderKey
	loading     bool
	cancelFetch context.CancelFunc
	busyRetries int
	retryTimer  *time.Timer
	retryGen    uint64
	problem     string
}

func (st *nativeBitmapState) isHidden() bool {
	return st.hostRef != nil && st.hostRef.hidden
}

func (st *nativeBitmapState) cancelPendingFetch() {
	st.fetchSeq++
	if st.cancelFetch != nil {
		st.cancelFetch()
		st.cancelFetch = nil
	}
	st.loading = false
	st.inFlightKey = bitmapRenderKey{}
}

func (st *nativeBitmapState) stopResizeTimer() {
	st.resizeGen++
	if st.resizeTimer != nil {
		st.resizeTimer.Stop()
		st.resizeTimer = nil
	}
	st.resizePending = false
}

func (st *nativeBitmapState) stopRetryTimer() {
	st.retryGen++
	if st.retryTimer != nil {
		st.retryTimer.Stop()
		st.retryTimer = nil
	}
}

func (st *nativeBitmapState) evictPixels() {
	st.bitmap = nil
	st.imgW, st.imgH = 0, 0
	st.loadedKey = bitmapRenderKey{}
}

func (st *nativeBitmapState) release() {
	st.cancelPendingFetch()
	st.stopResizeTimer()
	st.stopRetryTimer()
	sharedBitmapBudget.release(st)
	st.evictPixels()
	st.wantKey = bitmapRenderKey{}
	st.failedKey = bitmapRenderKey{}
	st.busyRetries = 0
	st.problem = ""
}

func (st *nativeBitmapState) desiredKey(h *bitmapHost, bp *gp.BitmapProps, logW, logH float32, pw, ph int, scale float32, dark bool) bitmapRenderKey {
	if bp == nil {
		return bitmapRenderKey{}
	}
	lw := max(1, int(math.Round(float64(logW))))
	lh := max(1, int(math.Round(float64(logH))))
	sm := int(math.Round(float64(scale) * 1000))
	if h == nil {
		return bitmapRenderKey{
			frameSeq: bp.FrameSeq, logicalW: lw, logicalH: lh,
			pixelW: pw, pixelH: ph, scaleMilli: sm, dark: dark,
		}
	}
	return bitmapRenderKey{
		revision:    h.revision,
		viewVersion: h.version,
		frameSeq:    bp.FrameSeq,
		logicalW:    lw,
		logicalH:    lh,
		pixelW:      pw,
		pixelH:      ph,
		scaleMilli:  sm,
		dark:        dark,
	}
}

func (v *nativeSurfaceView) syncBitmap(n *gp.Node, disabled, locked bool) {
	if v.bitmaps == nil {
		v.bitmaps = make(map[string]*nativeBitmapState)
	}
	st := v.bitmaps[n.ID]
	if st == nil {
		st = &nativeBitmapState{id: n.ID, scale: 1}
		v.bitmaps[n.ID] = st
	}
	st.visible = true
	st.disabled = disabled
	st.locked = locked || v.readOnly
	st.hostRef = v.bitmapHost
}

func (v *nativeSurfaceView) pruneBitmaps() {
	for id, st := range v.bitmaps {
		if st.visible {
			continue
		}
		st.release()
		delete(v.bitmaps, id)
	}
}

func (v *nativeSurfaceView) suspendBitmaps() {
	if v.bitmapHost != nil {
		v.bitmapHost.paused = true
	}
	for _, st := range v.bitmaps {
		st.cancelPendingFetch()
		st.stopResizeTimer()
		st.stopRetryTimer()
	}
}

func (v *nativeSurfaceView) closeBitmaps() {
	for _, st := range v.bitmaps {
		st.release()
	}
	v.bitmapHost = nil
}

// resetBitmapBindings drops the bound host session and releases old process
// pixels on hot reload so replacement frames are fetched cleanly (H4).
func (v *nativeSurfaceView) resetBitmapBindings() {
	v.bitmapHost = nil
	for _, st := range v.bitmaps {
		st.hostRef = nil
		st.release()
	}
}

func (a *App) bindBitmapHost(t *editorTab, pane int, busy bool) {
	e := t.surface
	v := &e.views[pane]
	if !gp.HasBitmap(v.tree.Root) && len(v.controls.bitmaps) == 0 {
		return
	}
	h := v.controls.bitmapHost
	if h == nil {
		s, id := e.session, v.id
		h = &bitmapHost{
			ctx:        e.ctx,
			viewID:     id,
			revision:   v.tree.Revision,
			version:    v.tree.ViewVersion,
			fetchFrame: s.RenderBitmapFrame,
			post:       a.postUI,
			live:       func() bool { return t.surface == e && e.session == s && v.id == id && v.controls.bitmapHost == h },
			authorized: s.Alive,
			requestRefresh: func() {
				if t.surface == e && e.session == s {
					e.refreshRequested = true
				}
			},
		}
		// Guard visibility cancellation with host identity so a retired host can
		// never suspend or cancel a replacement host after hot reload (H4).
		h.cancelAll = func() {
			if v.controls.bitmapHost == h {
				v.controls.suspendBitmaps()
			}
		}
		v.controls.bitmapHost = h
	}
	h.revision = v.tree.Revision
	h.version = v.tree.ViewVersion
	h.paused = busy
	a.trackBitmapHost(h)
}

func (a *App) trackBitmapHost(h *bitmapHost) {
	if a.plugins.visibleBitmaps == nil {
		a.plugins.visibleBitmaps = make(map[*bitmapHost]bool)
	}
	h.hidden = false
	a.plugins.visibleBitmaps[h] = true
}

func (a *App) finishBitmapFrame() {
	for h, visible := range a.plugins.visibleBitmaps {
		if visible {
			a.plugins.visibleBitmaps[h] = false
		} else {
			delete(a.plugins.visibleBitmaps, h)
			h.hidden = true
			h.paused = true
			if h.cancelAll != nil {
				h.cancelAll()
			}
		}
	}
}

func bitmapRPCErrorCode(err error) int {
	var rpc *gp.RPCError
	if errors.As(err, &rpc) {
		return rpc.Code
	}
	return 0
}

func (v *nativeSurfaceView) ensureBitmapFrame(n *gp.Node, st *nativeBitmapState, logicalW, logicalH float32, dark bool) {
	h := v.bitmapHost
	bp := n.Props.Bitmap
	st.hostRef = h
	if h == nil || (h.fetchFrame == nil && h.fetch == nil) || h.paused || h.hidden || bp == nil {
		return
	}
	if logicalW < 1 || logicalH < 1 {
		return
	}
	scale := st.scale
	if scale < 0.5 || scale > 8 {
		scale = 1
	}
	pw, ph := gp.ComputeBitmapPixelSize(logicalW, logicalH, scale)
	want := st.desiredKey(h, bp, logicalW, logicalH, pw, ph, scale, dark)
	// Always record the latest desired key first and cancel any mismatched
	// in-flight request so returning to an older size cannot stay stuck loading (H3/M2).
	if st.wantKey != want {
		st.wantKey = want
		st.busyRetries = 0
		st.stopRetryTimer()
		if st.loading && st.inFlightKey != want {
			st.cancelPendingFetch()
		}
	}

	// Cache hit: cancel any mismatched in-flight fetch before returning so a
	// superseded response (e.g. light->dark->light) can never overwrite it (H3).
	if st.bitmap != nil && st.loadedKey == want {
		if st.loading && st.inFlightKey != want {
			st.cancelPendingFetch()
		}
		st.stopResizeTimer()
		sharedBitmapBudget.touch(st)
		return
	}
	if st.loading && st.inFlightKey == want {
		return
	}
	if st.problem != "" && st.failedKey == want {
		return
	}
	if st.retryTimer != nil {
		return
	}

	// Debounce pure viewport resize changes while we already have a frame to display
	// smoothly. DPI scale changes (scaleMilli) bypass debounce and redraw immediately (H1).
	onlyResize := st.bitmap != nil &&
		st.loadedKey.revision == want.revision &&
		st.loadedKey.viewVersion == want.viewVersion &&
		st.loadedKey.frameSeq == want.frameSeq &&
		st.loadedKey.scaleMilli == want.scaleMilli &&
		st.loadedKey.dark == want.dark &&
		(st.loadedKey.logicalW != want.logicalW || st.loadedKey.logicalH != want.logicalH || st.loadedKey.pixelW != want.pixelW || st.loadedKey.pixelH != want.pixelH)
	if onlyResize {
		if st.lastReqW != pw || st.lastReqH != ph {
			st.lastReqW, st.lastReqH = pw, ph
			st.resizeUntil = time.Now().Add(bitmapResizeDebounce)
			st.stopResizeTimer()
			st.resizePending = true
			gen := st.resizeGen
			post := h.post
			live := h.live
			st.resizeTimer = time.AfterFunc(bitmapResizeDebounce, func() {
				wake := func() {
					if live != nil && !live() {
						return
					}
					if st.resizeGen != gen {
						return
					}
					st.resizePending = false
					st.resizeTimer = nil
				}
				if post != nil {
					post(wake)
				} else {
					wake()
				}
			})
			return
		}
		if st.resizePending && time.Now().Before(st.resizeUntil) {
			return
		}
	}
	st.stopResizeTimer()
	st.lastReqW, st.lastReqH = pw, ph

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
	st.failedKey = bitmapRenderKey{}
	req := gp.BitmapRenderRequest{
		ViewID:        h.viewID,
		NodeID:        n.ID,
		Revision:      want.revision,
		ViewVersion:   want.viewVersion,
		FrameSeq:      want.frameSeq,
		LogicalWidth:  logicalW,
		LogicalHeight: logicalH,
		PixelWidth:    pw,
		PixelHeight:   ph,
		Scale:         scale,
		Dark:          dark,
		Transport:     gp.BitmapTransportInlinePNG,
	}
	wantPixelated := bp.Pixelated
	fetch := h.fetch
	fetchFrame := h.fetchFrame
	post := h.post
	live := h.live
	authorized := h.authorized
	requestRefresh := h.requestRefresh

	go func() {
		var frame plugins.BitmapFrame
		var rgba *image.RGBA
		var err error
		if semErr := sharedBitmapBudget.acquireDecode(fetchCtx); semErr != nil {
			err = semErr
		} else {
			defer sharedBitmapBudget.releaseDecode()
			if fetchFrame != nil {
				frame, err = fetchFrame(fetchCtx, req)
			} else {
				res, ferr := fetch(fetchCtx, req)
				err = ferr
				if err == nil {
					frame = plugins.BitmapFrame{PNGData: res.PNGData, Width: res.Width, Height: res.Height, Transport: res.Transport}
				}
			}
			if err == nil && fetchCtx.Err() == nil {
				if frame.RGBA != nil {
					// SHM path already copied into a fresh immutable *image.RGBA snapshot.
					if frame.RGBA.Bounds().Dx() != frame.Width || frame.RGBA.Bounds().Dy() != frame.Height {
						err = errors.New("SHM bitmap dimensions do not match response header")
					} else {
						rgba = frame.RGBA
					}
				} else {
					rgba, err = decodePluginRGBA(frame.PNGData, []string{"png"}, gp.MaxBitmapDim, gp.MaxBitmapPixels)
					if err == nil && (rgba.Bounds().Dx() != frame.Width || rgba.Bounds().Dy() != frame.Height) {
						err = errors.New("decoded PNG dimensions do not match response header")
						rgba = nil
					}
				}
			}
		}
		canceled := fetchCtx.Err() != nil
		cancel()

		deliver := func() {
			if live != nil && !live() {
				return
			}
			// Require exact sequence, visibility, and current desired key match (H3).
			if st.fetchSeq != seq || !st.visible || st.wantKey != want {
				return
			}
			st.loading = false
			st.cancelFetch = nil
			st.inFlightKey = bitmapRenderKey{}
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
				code := bitmapRPCErrorCode(err)
				if code == gp.CodeCanceled || errors.Is(err, context.Canceled) {
					return
				}
				if code == gp.CodeStale {
					// Coalesce an authoritative view refresh instead of retrying the stale request (M4).
					st.failedKey = want
					if requestRefresh != nil {
						requestRefresh()
					}
					return
				}
				if code == gp.CodeBusy && st.busyRetries < maxBitmapBusyRetries {
					st.busyRetries++
					delay := (40 * time.Millisecond) << (st.busyRetries - 1)
					st.stopRetryTimer()
					gen := st.retryGen
					st.retryTimer = time.AfterFunc(delay, func() {
						wake := func() {
							if live != nil && !live() {
								return
							}
							if st.retryGen != gen {
								return
							}
							st.retryTimer = nil
						}
						if post != nil {
							post(wake)
						} else {
							wake()
						}
					})
					return
				}
				st.problem = err.Error()
				st.failedKey = want
				return
			}

			// Always update MyGo Bitmap on the UI thread with a fresh immutable *image.RGBA snapshot.
			if st.bitmap == nil || (st.pixelated && !wantPixelated) {
				st.bitmap = ui.NewBitmap(rgba)
				st.pixelated = wantPixelated
				if wantPixelated {
					st.bitmap.Pixelated()
				}
			} else {
				st.bitmap.Update(rgba)
				if wantPixelated && !st.pixelated {
					st.bitmap.Pixelated()
					st.pixelated = true
				}
			}
			st.imgW = frame.Width
			st.imgH = frame.Height
			st.loadedLogW = logicalW
			st.loadedLogH = logicalH
			st.loadedScale = scale
			st.loadedKey = want
			st.busyRetries = 0
			st.problem = ""
			st.failedKey = bitmapRenderKey{}
			sharedBitmapBudget.retain(st, int64(len(rgba.Pix)))
		}
		if post != nil {
			post(deliver)
		} else {
			deliver()
		}
	}()
}

func (v *nativeSurfaceView) drawBitmapNode(c *ui.Context, p theme.Palette, n *gp.Node, inRow, frozen, bounded bool) {
	bp := n.Props.Bitmap
	st := v.bitmaps[n.ID]
	if bp == nil || st == nil {
		return
	}

	wrap := ui.Column(c.Key(n.ID)).Gap(4).MinWidth(0).MinHeight(0).Clip()
	defaultH := max(float32(360), bp.MinHeight)
	if bounded {
		wrap.Grow(cmp.Or(n.Props.Grow, 1)).FillWidth()
		if bp.MinHeight > 0 {
			wrap.MinHeight(bp.MinHeight)
		}
		if bp.MinWidth > 0 {
			wrap.MinWidth(bp.MinWidth)
		}
	} else if inRow {
		wrap.Basis(max(float32(220), bp.MinWidth)).Grow(cmp.Or(n.Props.Grow, 1)).Height(defaultH)
	} else {
		wrap.FillWidth().Height(defaultH).Shrink(0)
	}
	wrap.Children(func() {
		if st.problem != "" {
			ui.Row(c.Key("bitmap-err")).FillWidth().Shrink(0).Padding(6, 10).Gap(8).AlignItems(ui.Center).
				Radius(theme.RadiusRow).Background(p.Warning.Alpha(0.10)).Children(func() {
				ui.Text(c, tr("图像渲染失败：", "Bitmap render failed: ")+st.problem).FontSize(11.5).TextColor(p.Warning).Grow(1).MinWidth(0).Wrap()
				if ui.Button(c.Key("bitmap-retry"), tr("重试", "Retry")).Clicked() {
					st.problem = ""
					st.failedKey = bitmapRenderKey{}
					st.busyRetries = 0
					c.Invalidate()
				}
			})
		}

		box := ui.Box(c.Key("bitmap-surface")).FillWidth().Grow(1).MinWidth(0).MinHeight(0).Clip().
			Radius(theme.RadiusRow).BorderWidth(1).BorderColor(p.Border).Background(p.CardBg).Focusable()
		if bp.Label != "" {
			box.Label(bp.Label)
		} else {
			box.Label(tr("原生像素画布", "Native bitmap viewport"))
		}
		if v.requestFocus && !st.disabled && (v.focusID == "" || v.focusID == n.ID) {
			box.Focus()
			v.requestFocus = false
		}
		if bp.Interactive && !st.disabled {
			box.Cursor(ui.CursorCrosshair)
		}

		bounds := box.Bounds()
		if bounds.W > 0 && bounds.H > 0 {
			st.zeroSizeNotified = false
			st.viewW, st.viewH = bounds.W, bounds.H
			v.ensureBitmapFrame(n, st, bounds.W, bounds.H, p.Dark)
		} else {
			// Cancel pending fetches/timers on transition to zero size and invalidate
			// at most once to avoid a zero-size redraw loop (M2).
			st.cancelPendingFetch()
			st.stopResizeTimer()
			st.stopRetryTimer()
			if !st.zeroSizeNotified {
				st.zeroSizeNotified = true
				c.Invalidate()
			}
		}

		box.HandleInput(func(ev ui.InputEvent) bool {
			return v.handleBitmapInput(c, n, bp, st, frozen, ev)
		})

		box.Draw(func(painter *ui.Painter, r ui.Rect) {
			if ps := painter.Scale(); ps >= 0.5 && ps <= 8 && math.Abs(float64(ps-st.scale)) > 0.01 {
				st.scale = ps
				c.Invalidate()
			}
			clipLocal := ui.Rect{
				X: 1,
				Y: 1,
				W: max(0, r.W-2),
				H: max(0, r.H-2),
			}
			st.lastLocalClip = clipLocal
			drawPluginBitmap(painter, r, p, bp, st)
		})
	})
}

func computeBitmapDrawRect(bounds ui.Rect, imgW, imgH int, fit string, scale float32) ui.Rect {
	if imgW <= 0 || imgH <= 0 || bounds.W <= 0 || bounds.H <= 0 {
		return ui.Rect{}
	}
	if scale <= 0 {
		scale = 1
	}
	fw, fh := float64(imgW), float64(imgH)
	bw, bh := float64(bounds.W), float64(bounds.H)
	switch fit {
	case "fill":
		return bounds
	case "native":
		w := fw / float64(scale)
		h := fh / float64(scale)
		return ui.Rect{
			X: bounds.X + float32((bw-w)/2),
			Y: bounds.Y + float32((bh-h)/2),
			W: float32(w),
			H: float32(h),
		}
	case "cover":
		k := max(bw/fw, bh/fh)
		w, h := fw*k, fh*k
		return ui.Rect{
			X: bounds.X + float32((bw-w)/2),
			Y: bounds.Y + float32((bh-h)/2),
			W: float32(w),
			H: float32(h),
		}
	default: // "contain"
		k := min(bw/fw, bh/fh)
		w, h := fw*k, fh*k
		return ui.Rect{
			X: bounds.X + float32((bw-w)/2),
			Y: bounds.Y + float32((bh-h)/2),
			W: float32(w),
			H: float32(h),
		}
	}
}

// mapBitmapPointer maps local pointer DIPs (px, py) into continuous logical
// coordinates (based on the displayed frame's logical dimensions, staying
// accurate even after pixel-budget downsampling) and exact pixel indices (H2).
func mapBitmapPointer(clipRect ui.Rect, imgW, imgH int, logW, logH float32, fit string, scale, px, py float32) (lx, ly float32, pixX, pixY int, ok bool) {
	if clipRect.W <= 0 || clipRect.H <= 0 || imgW <= 0 || imgH <= 0 {
		return 0, 0, 0, 0, false
	}
	if px < clipRect.X || py < clipRect.Y || px >= clipRect.X+clipRect.W || py >= clipRect.Y+clipRect.H {
		return 0, 0, 0, 0, false
	}
	if scale <= 0 {
		scale = 1
	}
	if logW <= 0 {
		logW = float32(imgW) / scale
	}
	if logH <= 0 {
		logH = float32(imgH) / scale
	}
	dst := computeBitmapDrawRect(clipRect, imgW, imgH, fit, scale)
	if dst.W <= 0 || dst.H <= 0 {
		return 0, 0, 0, 0, false
	}
	u := (float64(px) - float64(dst.X)) / float64(dst.W)
	v := (float64(py) - float64(dst.Y)) / float64(dst.H)
	if u < 0 || u >= 1 || v < 0 || v >= 1 {
		return 0, 0, 0, 0, false
	}
	pixX = min(imgW-1, max(0, int(math.Floor(u*float64(imgW)))))
	pixY = min(imgH-1, max(0, int(math.Floor(v*float64(imgH)))))
	lx = float32(u * float64(logW))
	ly = float32(v * float64(logH))
	return lx, ly, pixX, pixY, true
}

func (v *nativeSurfaceView) handleBitmapInput(c *ui.Context, n *gp.Node, bp *gp.BitmapProps, st *nativeBitmapState, frozen bool, ev ui.InputEvent) bool {
	if !bp.Interactive || st.disabled || frozen || v.action != nil {
		return false
	}
	if st.bitmap == nil || st.imgW <= 0 || st.imgH <= 0 {
		return false
	}
	// Require rendered frame to match current session/view/frameSeq before accepting input.
	if st.loadedKey.frameSeq != bp.FrameSeq {
		return false
	}
	if h := v.bitmapHost; h != nil && (st.loadedKey.revision != h.revision || st.loadedKey.viewVersion != h.version) {
		return false
	}
	clipRect := st.lastLocalClip
	if clipRect.W <= 0 || clipRect.H <= 0 {
		clipRect = ui.Rect{X: 1, Y: 1, W: max(0, st.viewW-2), H: max(0, st.viewH-2)}
	}
	scale := st.loadedScale
	if scale < 0.5 || scale > 8 {
		scale = 1
	}
	switch ev.Kind {
	case ui.InputPointerDown:
		if ev.Button == 1 && slices.Contains(n.Events, "bitmap.pointer") {
			lx, ly, pixX, pixY, ok := mapBitmapPointer(clipRect, st.imgW, st.imgH, st.loadedLogW, st.loadedLogH, bp.Fit, scale, ev.X, ev.Y)
			if !ok {
				return false
			}
			v.queueBitmapPointer(n.ID, bp.FrameSeq, "contextMenu", "right", lx, ly, pixX, pixY, scale)
			c.Invalidate()
			return true
		}
		return ev.Button == 0
	case ui.InputPointerUp:
		if ev.Canceled || !slices.Contains(n.Events, "bitmap.pointer") {
			return false
		}
		if ev.Button != 0 && ev.Button != 2 {
			return false
		}
		lx, ly, pixX, pixY, ok := mapBitmapPointer(clipRect, st.imgW, st.imgH, st.loadedLogW, st.loadedLogH, bp.Fit, scale, ev.X, ev.Y)
		if !ok {
			return false
		}
		action := "click"
		if ev.Button == 0 && ev.Clicks >= 2 {
			action = "dblclick"
		}
		v.queueBitmapPointer(n.ID, bp.FrameSeq, action, canvasMouseButtonName(ev.Button), lx, ly, pixX, pixY, scale)
		c.Invalidate()
		return true
	case ui.InputScroll:
		if !slices.Contains(n.Events, "bitmap.wheel") {
			return false
		}
		lx, ly, pixX, pixY, ok := mapBitmapPointer(clipRect, st.imgW, st.imgH, st.loadedLogW, st.loadedLogH, bp.Fit, scale, ev.X, ev.Y)
		if !ok {
			return false
		}
		payload, _ := json.Marshal(gp.BitmapWheelPayload{
			FrameSeq: bp.FrameSeq,
			X:        lx,
			Y:        ly,
			PixelX:   pixX,
			PixelY:   pixY,
			DX:       ev.DX,
			DY:       ev.DY,
		})
		v.action = &nativeInteraction{id: n.ID, typ: "bitmap.wheel", value: json.RawMessage(payload)}
		c.Invalidate()
		return true
	case ui.InputZoom:
		if !slices.Contains(n.Events, "bitmap.wheel") || ev.Scale <= 0 {
			return false
		}
		lx, ly, pixX, pixY, ok := mapBitmapPointer(clipRect, st.imgW, st.imgH, st.loadedLogW, st.loadedLogH, bp.Fit, scale, ev.X, ev.Y)
		if !ok {
			return false
		}
		payload, _ := json.Marshal(gp.BitmapWheelPayload{
			FrameSeq: bp.FrameSeq,
			X:        lx,
			Y:        ly,
			PixelX:   pixX,
			PixelY:   pixY,
			Zoom:     ev.Scale,
		})
		v.action = &nativeInteraction{id: n.ID, typ: "bitmap.wheel", value: json.RawMessage(payload)}
		c.Invalidate()
		return true
	}
	return false
}

func (v *nativeSurfaceView) queueBitmapPointer(nodeID string, frameSeq uint64, action, button string, lx, ly float32, pixX, pixY int, scale float32) {
	payload, _ := json.Marshal(gp.BitmapPointerPayload{
		FrameSeq: frameSeq,
		Action:   action,
		Button:   button,
		X:        lx,
		Y:        ly,
		PixelX:   pixX,
		PixelY:   pixY,
		Scale:    scale,
	})
	v.action = &nativeInteraction{id: nodeID, typ: "bitmap.pointer", value: json.RawMessage(payload)}
}

func drawPluginBitmap(p *ui.Painter, r ui.Rect, pal theme.Palette, bp *gp.BitmapProps, st *nativeBitmapState) {
	clipR := ui.Rect{
		X: r.X + 1,
		Y: r.Y + 1,
		W: max(0, r.W-2),
		H: max(0, r.H-2),
	}
	clipRad := max(float32(0), theme.RadiusRow-1)
	p.Clip(clipR, clipRad, func() {
		if st.bitmap == nil {
			if st.loading {
				sp := ui.Span{Text: tr("正在渲染图像…", "Rendering bitmap…"), Size: 12, Color: pal.TextMuted}
				tw, th := p.MeasureText(0, sp)
				p.RichText(r.X+(r.W-tw)/2, r.Y+(r.H-th)/2, 0, sp)
			}
			return
		}
		sharedBitmapBudget.touch(st)
		scale := st.loadedScale
		if scale <= 0 {
			scale = 1
		}
		dst := computeBitmapDrawRect(clipR, st.imgW, st.imgH, bp.Fit, scale)
		p.Image(st.bitmap, dst, ui.FillBox)
	})
}
