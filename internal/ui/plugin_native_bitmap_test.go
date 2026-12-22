package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"testing"

	"github.com/egoist/mygo/ui"
	gp "gode/pkg/godeplugin"
)

func makeSolidBitmapPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestMapBitmapPointerAllFitModesAndDownsample(t *testing.T) {
	t.Parallel()
	clip := ui.Rect{X: 0, Y: 0, W: 400, H: 200}
	// Container 400x200, image 200x200 (1:1 aspect).
	// contain -> dst is [100..300, 0..200].
	if _, _, _, _, ok := mapBitmapPointer(clip, 200, 200, 200, 200, "contain", 1, 50, 100); ok {
		t.Fatal("letterbox area outside contain rect should not map inside")
	}
	// H2: Downsampled 2048x2048 logical frame rendered at 1024x1024 pixels with scale=2 ->
	// center click must report logical (1024, 1024), NOT 512!
	lx, ly, px, py, ok := mapBitmapPointer(clip, 1024, 1024, 2048, 2048, "contain", 2, 200, 100)
	if !ok || px != 512 || py != 512 || math.Abs(float64(lx-1024)) > 1e-2 || math.Abs(float64(ly-1024)) > 1e-2 {
		t.Fatalf("downsampled contain center map got (%v,%v) pix=(%d,%d) ok=%v", lx, ly, px, py, ok)
	}

	// fill -> dst is [0..400, 0..200].
	_, _, px, py, ok = mapBitmapPointer(clip, 200, 200, 400, 200, "fill", 1, 300, 100)
	if !ok || px != 150 || py != 100 {
		t.Fatalf("fill map got pix=(%d,%d) ok=%v", px, py, ok)
	}

	// cover -> scale k=2, dst is [0..400, -100..300]; container center (200,100) -> pixel (100,100).
	_, _, px, py, ok = mapBitmapPointer(clip, 200, 200, 200, 200, "cover", 1, 200, 100)
	if !ok || px != 100 || py != 100 {
		t.Fatalf("cover center map got pix=(%d,%d) ok=%v", px, py, ok)
	}

	// native at scale=2 -> logical size is 100x100 centered at [150..250, 50..150].
	if _, _, _, _, ok := mapBitmapPointer(clip, 200, 200, 100, 100, "native", 2, 100, 100); ok {
		t.Fatal("outside native rect should not map inside")
	}
	_, _, px, py, ok = mapBitmapPointer(clip, 200, 200, 100, 100, "native", 2, 200, 100)
	if !ok || px != 100 || py != 100 {
		t.Fatalf("native center map got pix=(%d,%d) ok=%v", px, py, ok)
	}
}

func TestHostBitmapBudgetEvictsInactiveFrames(t *testing.T) {
	t.Parallel()
	budget := newHostBitmapBudget(1024, 2)
	hiddenHost := &bitmapHost{hidden: true}
	s1 := &nativeBitmapState{id: "b1", visible: true, hostRef: hiddenHost, bitmap: ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 2, 2)))}
	s2 := &nativeBitmapState{id: "b2", visible: true, bitmap: ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 2, 2)))}
	budget.retain(s1, 700)
	budget.retain(s2, 700)
	if s1.bitmap != nil {
		t.Fatal("expected hidden frame s1 to be evicted when budget exceeded")
	}
	if s2.bitmap == nil || budget.usedBytes() != 700 {
		t.Fatalf("expected active frame s2 retained with 700 bytes, used=%d", budget.usedBytes())
	}
	budget.release(s2)
	if budget.usedBytes() != 0 {
		t.Fatalf("expected 0 used bytes after release, got %d", budget.usedBytes())
	}
}

func TestNativeBitmapHeadlessRenderUpdateSupersededAndHotReload(t *testing.T) {
	t.Parallel()
	root := &gp.Node{
		ID:     "pix",
		Type:   "bitmap",
		Events: []string{"bitmap.pointer", "bitmap.wheel"},
		Props: gp.NodeProps{
			Bitmap: &gp.BitmapProps{
				Label:       "Mandelbrot",
				Fit:         "contain",
				Pixelated:   true,
				Interactive: true,
				FrameSeq:    1,
			},
		},
	}

	deliveries := make(chan func(), 8)
	var renderCount int
	var lastReq gp.BitmapRenderRequest
	var view nativeSurfaceView
	view.bitmapHost = &bitmapHost{
		ctx:      context.Background(),
		viewID:   "main",
		revision: 0,
		version:  1,
		post:     func(fn func()) { deliveries <- fn },
		fetch: func(_ context.Context, req gp.BitmapRenderRequest) (gp.BitmapRenderResult, error) {
			renderCount++
			lastReq = req
			c := color.RGBA{R: 40, G: 120, B: 220, A: 255}
			if req.FrameSeq > 1 {
				c = color.RGBA{R: 220, G: 80, B: 40, A: 255}
			}
			return gp.BitmapRenderResult{
				SessionID: req.SessionID, ViewID: req.ViewID, NodeID: req.NodeID,
				Revision: req.Revision, ViewVersion: req.ViewVersion, FrameSeq: req.FrameSeq,
				Transport: gp.BitmapTransportInlinePNG,
				Width:     req.PixelWidth, Height: req.PixelHeight,
				PNGData: makeSolidBitmapPNG(t, req.PixelWidth, req.PixelHeight, c),
			}, nil
		},
	}

	var emittedNode, emittedType string
	var emittedPayload json.RawMessage
	emit := func(id, typ string, payload json.RawMessage) {
		emittedNode, emittedType, emittedPayload = id, typ, payload
	}

	app := &App{}
	tt := ui.NewTester(func(c *ui.Context) {
		pal := app.activePalette(c)
		ui.Column(c).Fill().Children(func() {
			view.Render(c, pal, root, false, false, emit)
		})
	}, 400, 300)

	tt.Frame()
	select {
	case fn := <-deliveries:
		fn()
	default:
		tt.Frame()
		fn := <-deliveries
		fn()
	}
	tt.Frame()

	st := view.bitmaps["pix"]
	if st == nil || st.bitmap == nil || st.imgW <= 0 || st.imgH <= 0 {
		t.Fatalf("expected rendered bitmap after fetch, got st=%+v", st)
	}
	if !st.pixelated {
		t.Fatal("expected pixelated flag applied")
	}

	// H1: DPI scale change produces a distinct desired key even if pixel size were identical.
	k1 := st.desiredKey(view.bitmapHost, root.Props.Bitmap, 2048, 2048, 2048, 2048, 1.0, false)
	k2 := st.desiredKey(view.bitmapHost, root.Props.Bitmap, 2048, 2048, 2048, 2048, 2.0, false)
	if k1 == k2 {
		t.Fatal("expected desiredKey to distinguish scale 1x vs 2x on capped dimensions (H1)")
	}

	// Real MyGo pointer click on bitmap center emits bitmap.pointer.
	tt.Press(200, 150)
	tt.Release(200, 150)
	tt.Frame()
	if emittedNode != "pix" || emittedType != "bitmap.pointer" {
		t.Fatalf("expected bitmap.pointer emitted, got node=%q type=%q", emittedNode, emittedType)
	}
	var pp gp.BitmapPointerPayload
	if err := json.Unmarshal(emittedPayload, &pp); err != nil || pp.Action != "click" || pp.Button != "left" || pp.FrameSeq != 1 {
		t.Fatalf("unexpected pointer payload: %s err=%v", string(emittedPayload), err)
	}
	view.Resolve("pix", nil)

	// Advancing FrameSeq triggers re-render & in-place Bitmap.Update.
	rootV2 := *root
	bpV2 := *root.Props.Bitmap
	bpV2.FrameSeq = 2
	rootV2.Props.Bitmap = &bpV2
	root = &rootV2
	firstBitmapPtr := st.bitmap
	tt.Frame()
	fn := <-deliveries
	fn()
	tt.Frame()
	if lastReq.FrameSeq != 2 || st.bitmap != firstBitmapPtr {
		t.Fatalf("expected in-place Bitmap.Update for frameSeq=2, count=%d sameBitmap=%v", renderCount, st.bitmap == firstBitmapPtr)
	}

	// H4: Hot reload releases old pixels & clears host cleanly.
	view.resetBitmapBindings()
	if view.bitmapHost != nil || st.bitmap != nil || st.loadedKey.frameSeq != 0 {
		t.Fatalf("expected resetBitmapBindings to release old bitmap pixels and host: bitmap=%v host=%v", st.bitmap, view.bitmapHost)
	}
}
