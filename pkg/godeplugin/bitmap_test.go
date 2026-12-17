package godeplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"sync"
	"testing"
)

func TestComputeBitmapPixelSizeRespectsBudget(t *testing.T) {
	pw, ph := ComputeBitmapPixelSize(800, 600, 2.0)
	if pw != 1600 || ph != 1200 {
		t.Fatalf("got %dx%d want 1600x1200", pw, ph)
	}
	// Very large viewport at 2x HiDPI must clamp within MaxBitmapDim and MaxBitmapPixels.
	pw, ph = ComputeBitmapPixelSize(3840, 2160, 2.0)
	if pw <= 0 || ph <= 0 || pw > MaxBitmapDim || ph > MaxBitmapDim || int64(pw)*int64(ph) > MaxBitmapPixels {
		t.Fatalf("clamped size %dx%d exceeds budget", pw, ph)
	}
}

func TestDecodeBitmapRenderResultStrictValidation(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.SetRGBA(0, 0, color.RGBA{R: 255, G: 0, B: 128, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	req := BitmapRenderRequest{
		SessionID: "s1", ViewID: "main", NodeID: "bm",
		Revision: 0, ViewVersion: 1, FrameSeq: 1,
		LogicalWidth: 4, LogicalHeight: 4, PixelWidth: 4, PixelHeight: 4, Scale: 1,
	}
	valid := BitmapRenderResult{
		SessionID: "s1", ViewID: "main", NodeID: "bm",
		Revision: 0, ViewVersion: 1, FrameSeq: 1,
		Transport: BitmapTransportInlinePNG, Width: 4, Height: 4, PNGData: buf.Bytes(),
	}
	raw, _ := json.Marshal(valid)
	got, err := DecodeBitmapRenderResult(req, raw)
	if err != nil || got.Width != 4 || got.Height != 4 || len(got.PNGData) == 0 {
		t.Fatalf("expected valid bitmap result, got %+v err=%v", got, err)
	}

	// Duplicate key rejected.
	dup := `{"sessionId":"s1","sessionId":"s1","viewId":"main","nodeId":"bm","revision":0,"viewVersion":1,"frameSeq":1,"transport":"inline-png","width":4,"height":4,"pngData":"AAAA"}`
	if _, err := DecodeBitmapRenderResult(req, json.RawMessage(dup)); err == nil {
		t.Fatal("expected duplicate key rejection")
	}
	// Unknown field rejected.
	unk := `{"sessionId":"s1","viewId":"main","nodeId":"bm","revision":0,"viewVersion":1,"frameSeq":1,"transport":"inline-png","width":4,"height":4,"pngData":"AAAA","extra":1}`
	if _, err := DecodeBitmapRenderResult(req, json.RawMessage(unk)); err == nil {
		t.Fatal("expected unknown field rejection")
	}
	// Dimension mismatch rejected.
	mismatch := valid
	mismatch.Width = 8
	rawBad, _ := json.Marshal(mismatch)
	if _, err := DecodeBitmapRenderResult(req, rawBad); err == nil {
		t.Fatal("expected dimension mismatch rejection")
	}
	// SHM metadata forbidden on inline-png.
	shmMeta := valid
	shmMeta.BufferID = "buf1"
	rawSHM, _ := json.Marshal(shmMeta)
	if _, err := DecodeBitmapRenderResult(req, rawSHM); err == nil {
		t.Fatal("expected rejection of SHM metadata on inline-png")
	}
}

type fakeBitmapSession struct {
	mu            sync.Mutex
	frameSeq      uint64
	blockRender   chan struct{}
	renderEntered chan struct{}
}

func (f *fakeBitmapSession) View(_ context.Context, _ ViewRequest) (ViewResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return ViewResult{
		Revision:    0,
		ViewVersion: 1,
		Root: &Node{
			ID:     "bm",
			Type:   "bitmap",
			Events: []string{"bitmap.pointer", "bitmap.wheel"},
			Props: NodeProps{
				Bitmap: &BitmapProps{
					Label:       "Pixel View",
					Fit:         "contain",
					Interactive: true,
					FrameSeq:    f.frameSeq,
				},
			},
		},
	}, nil
}

func (f *fakeBitmapSession) RenderBitmap(ctx context.Context, req BitmapRenderRequest, dst *image.RGBA) (BitmapFrameMeta, error) {
	if f.renderEntered != nil {
		select {
		case f.renderEntered <- struct{}{}:
		default:
		}
	}
	if f.blockRender != nil {
		select {
		case <-f.blockRender:
		case <-ctx.Done():
			return BitmapFrameMeta{}, ctx.Err()
		}
	}
	c := color.RGBA{R: 12, G: 180, B: 240, A: 255}
	if req.Dark {
		c = color.RGBA{R: 20, G: 40, B: 80, A: 255}
	}
	for y := 0; y < req.PixelHeight; y++ {
		for x := 0; x < req.PixelWidth; x++ {
			dst.SetRGBA(x, y, c)
		}
	}
	return BitmapFrameMeta{Width: req.PixelWidth, Height: req.PixelHeight}, nil
}

func (f *fakeBitmapSession) Event(_ context.Context, req EventRequest) (EventResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frameSeq++
	return EventResult{
		OpID:        req.OpID,
		State:       State{Revision: 0, StateID: "s0"},
		ViewVersion: 1,
		Refresh:     "view",
	}, nil
}

func (f *fakeBitmapSession) Close(context.Context) error { return nil }

func TestSurfaceServerBitmapRPC(t *testing.T) {
	sess := &fakeBitmapSession{frameSeq: 1}
	prov := stubRenderProvider{
		openFn: func(_ OpenRequest) (Session, State, error) {
			return sess, State{Revision: 0, StateID: "s0"}, nil
		},
	}
	s := NewServer(nil, BaseHandler{})
	if err := s.RegisterSurface("pix", prov, SurfaceOptions{Panel: true, Native: true, Bitmap: true}); err != nil {
		t.Fatalf("RegisterSurface: %v", err)
	}
	res := InitResult{ProtocolVersion: ProtocolVersion}
	s.editors.initialize(InitParams{
		ProtocolVersion:  ProtocolVersion,
		HostCapabilities: []string{CapabilitySurface, CapabilityPanel, CapabilityProviders, CapabilityNative, CapabilityBitmap},
	}, &res)
	if !containsCap(res.Capabilities, CapabilityBitmap) {
		t.Fatalf("expected %s negotiated, got %v", CapabilityBitmap, res.Capabilities)
	}

	caps := CapabilityList{CapabilityNative, CapabilityBitmap}
	openRaw, _ := json.Marshal(OpenRequest{
		SessionID:          "sess-b1",
		ProviderID:         "pix",
		Mode:               "panel",
		Renderer:           "native",
		RenderCapabilities: &caps,
	})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceOpen, openRaw); err != nil {
		t.Fatalf("open: %v", err)
	}
	viewRaw, _ := json.Marshal(ViewRequest{SessionID: "sess-b1", ViewID: "main", Revision: 0})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceView, viewRaw); err != nil {
		t.Fatalf("view: %v", err)
	}

	bmReq := BitmapRenderRequest{
		SessionID: "sess-b1", ViewID: "main", NodeID: "bm",
		Revision: 0, ViewVersion: 1, FrameSeq: 1,
		LogicalWidth: 32, LogicalHeight: 24, PixelWidth: 64, PixelHeight: 48, Scale: 2, Dark: true,
	}
	bmRaw, _ := json.Marshal(bmReq)
	got, err := s.editors.dispatch(context.Background(), MethodSurfaceBitmapRender, bmRaw)
	if err != nil {
		t.Fatalf("surface/bitmapRender: %v", err)
	}
	out := got.(BitmapRenderResult)
	if out.Transport != BitmapTransportInlinePNG || out.Width != 64 || out.Height != 48 || len(out.PNGData) == 0 {
		t.Fatalf("unexpected bitmap result: %+v", out)
	}
	decoded, err := png.Decode(bytes.NewReader(out.PNGData))
	if err != nil {
		t.Fatalf("png decode: %v", err)
	}
	r, g, b, a := decoded.At(0, 0).RGBA()
	if uint8(r>>8) != 20 || uint8(g>>8) != 40 || uint8(b>>8) != 80 || uint8(a>>8) != 255 {
		t.Fatalf("unexpected pixel RGBA: (%d,%d,%d,%d)", r>>8, g>>8, b>>8, a>>8)
	}

	// Stale frameSeq returns CodeStale.
	staleReq := bmReq
	staleReq.FrameSeq = 99
	staleRaw, _ := json.Marshal(staleReq)
	var rpcErr *RPCError
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceBitmapRender, staleRaw); !errors.As(err, &rpcErr) || rpcErr.Code != CodeStale {
		t.Fatalf("expected CodeStale, got %v", err)
	}

	// Max 1 concurrent render per (view, node): 2nd returns CodeBusy.
	sess.blockRender = make(chan struct{})
	sess.renderEntered = make(chan struct{}, 2)
	var wg sync.WaitGroup
	var firstErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, firstErr = s.editors.dispatch(context.Background(), MethodSurfaceBitmapRender, bmRaw)
	}()
	<-sess.renderEntered
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceBitmapRender, bmRaw); !errors.As(err, &rpcErr) || rpcErr.Code != CodeBusy {
		t.Fatalf("expected CodeBusy for 2nd concurrent bitmap render on same node, got %v", err)
	}
	close(sess.blockRender)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("first render failed: %v", firstErr)
	}
	sess.blockRender = nil

	// Stale frameSeq in bitmap.pointer event returns CodeStale.
	stalePtr, _ := json.Marshal(BitmapPointerPayload{FrameSeq: 99, Action: "click", Button: "left", X: 10, Y: 10, PixelX: 20, PixelY: 20, Scale: 2})
	staleEv, _ := json.Marshal(EventRequest{
		SessionID: "sess-b1", ViewID: "main", OpID: "op-stale",
		BaseRevision: 0, ViewVersion: 1, NodeID: "bm", Type: "bitmap.pointer", Payload: stalePtr,
	})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceEvent, staleEv); !errors.As(err, &rpcErr) || rpcErr.Code != CodeStale {
		t.Fatalf("expected CodeStale for stale bitmap.pointer, got %v", err)
	}

	// Valid bitmap.pointer succeeds.
	okPtr, _ := json.Marshal(BitmapPointerPayload{FrameSeq: 1, Action: "click", Button: "left", X: 10, Y: 10, PixelX: 20, PixelY: 20, Scale: 2})
	okEv, _ := json.Marshal(EventRequest{
		SessionID: "sess-b1", ViewID: "main", OpID: "op-ok",
		BaseRevision: 0, ViewVersion: 1, NodeID: "bm", Type: "bitmap.pointer", Payload: okPtr,
	})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceEvent, okEv); err != nil {
		t.Fatalf("bitmap.pointer failed: %v", err)
	}

	// FrameSeq regression rejected.
	if err := CheckBitmapFrameSeqs(map[string]uint64{"bm": 5}, &Node{
		ID: "bm", Type: "bitmap", Props: NodeProps{Bitmap: &BitmapProps{FrameSeq: 4}},
	}); err == nil {
		t.Fatal("expected CheckBitmapFrameSeqs to reject regression 4 < 5")
	}

	// L1: Missing dark field rejected; bufferId on inline request rejected.
	noDark := `{"sessionId":"sess-b1","viewId":"main","nodeId":"bm","revision":0,"viewVersion":1,"frameSeq":1,"logicalWidth":32,"logicalHeight":24,"pixelWidth":64,"pixelHeight":48,"scale":2}`
	if _, err := decodeStrictBitmapRequest([]byte(noDark)); err == nil {
		t.Fatal("expected request missing dark field to fail")
	}
	badInline := bmReq
	badInline.BufferID = "buf1"
	if err := ValidateBitmapRequest(badInline); err == nil {
		t.Fatal("expected inline request with bufferId to fail")
	}
}
