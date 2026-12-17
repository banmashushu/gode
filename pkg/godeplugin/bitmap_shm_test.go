package godeplugin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestBitmapSHMRegistrationAndNegotiation(t *testing.T) {
	srv := NewServer(nil, BaseHandler{})
	p := stubRenderProvider{}
	if err := srv.RegisterSurface("bad1", p, SurfaceOptions{Native: true, BitmapSHM: true}); err == nil {
		t.Fatal("expected BitmapSHM without Bitmap to fail")
	}
	if err := srv.RegisterSurface("bad2", p, SurfaceOptions{WebView: true, Bitmap: true, BitmapSHM: true}); err == nil {
		t.Fatal("expected BitmapSHM without Native to fail")
	}
	if err := srv.RegisterSurface("ok", p, SurfaceOptions{Panel: true, Native: true, Bitmap: true, BitmapSHM: true}); err != nil {
		t.Fatalf("RegisterSurface: %v", err)
	}
	res := InitResult{ProtocolVersion: ProtocolVersion}
	srv.editors.initialize(InitParams{
		ProtocolVersion:  ProtocolVersion,
		HostCapabilities: []string{CapabilitySurface, CapabilityPanel, CapabilityProviders, CapabilityNative, CapabilityBitmap, CapabilityBitmapSHM},
	}, &res)
	if !containsCap(res.Capabilities, CapabilityBitmapSHM) {
		t.Fatalf("expected %s negotiated, got %v", CapabilityBitmapSHM, res.Capabilities)
	}
	if !res.SurfaceProviders["ok"].BitmapSHM {
		t.Fatalf("expected SurfaceProviders[ok].BitmapSHM true")
	}
}

func TestSurfaceServerBitmapSHMLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix file-backed SHM test; Windows uses Win32 pagefile mapping handles")
	}
	sess := &fakeBitmapSession{frameSeq: 1}
	prov := stubRenderProvider{
		openFn: func(_ OpenRequest) (Session, State, error) {
			return sess, State{Revision: 0, StateID: "s0"}, nil
		},
	}
	s := NewServer(nil, BaseHandler{})
	if err := s.RegisterSurface("pix", prov, SurfaceOptions{Panel: true, Native: true, Bitmap: true, BitmapSHM: true}); err != nil {
		t.Fatalf("RegisterSurface: %v", err)
	}
	res := InitResult{ProtocolVersion: ProtocolVersion}
	s.editors.initialize(InitParams{
		ProtocolVersion:  ProtocolVersion,
		HostCapabilities: []string{CapabilitySurface, CapabilityPanel, CapabilityProviders, CapabilityNative, CapabilityBitmap, CapabilityBitmapSHM},
	}, &res)

	caps := CapabilityList{CapabilityNative, CapabilityBitmap, CapabilityBitmapSHM}
	openRaw, _ := json.Marshal(OpenRequest{
		SessionID:          "sess-shm1",
		ProviderID:         "pix",
		Mode:               "panel",
		Renderer:           "native",
		RenderCapabilities: &caps,
	})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceOpen, openRaw); err != nil {
		t.Fatalf("open: %v", err)
	}
	viewRaw, _ := json.Marshal(ViewRequest{SessionID: "sess-shm1", ViewID: "main", Revision: 0})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceView, viewRaw); err != nil {
		t.Fatalf("view: %v", err)
	}

	// Create a private backing file simulating host-allocated SHM.
	dir := t.TempDir()
	backingPath := filepath.Join(dir, "buf1.shm")
	slotBytes := 64 * 48 * 4
	f, err := os.OpenFile(backingPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(int64(slotBytes * BitmapSHMSlots)); err != nil {
		t.Fatal(err)
	}

	attachReq := BitmapAttachRequest{
		SessionID: "sess-shm1",
		ViewID:    "main",
		NodeID:    "bm",
		BufferID:  "buf1",
		Kind:      BitmapSHMKindFile,
		Path:      backingPath,
		Slots:     BitmapSHMSlots,
		SlotBytes: slotBytes,
	}
	attachRaw, _ := json.Marshal(attachReq)
	gotAttach, err := s.editors.dispatch(context.Background(), MethodSurfaceBitmapAttach, attachRaw)
	if err != nil {
		t.Fatalf("bitmapAttach: %v", err)
	}
	if ar := gotAttach.(BitmapAttachResult); !ar.OK || ar.BufferID != "buf1" {
		t.Fatalf("unexpected attach result: %+v", ar)
	}

	// Duplicate attach rejected with CodeConflict.
	var rpcErr *RPCError
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceBitmapAttach, attachRaw); !errors.As(err, &rpcErr) || rpcErr.Code != CodeConflict {
		t.Fatalf("expected CodeConflict for duplicate attach, got %v", err)
	}

	// Render into slot 1 via SHM.
	bmReq := BitmapRenderRequest{
		SessionID: "sess-shm1", ViewID: "main", NodeID: "bm",
		Revision: 0, ViewVersion: 1, FrameSeq: 1,
		LogicalWidth: 32, LogicalHeight: 24, PixelWidth: 64, PixelHeight: 48, Scale: 2, Dark: true,
		Transport: BitmapTransportSHM, BufferID: "buf1", Slot: 1,
	}
	bmRaw, _ := json.Marshal(bmReq)
	gotRender, err := s.editors.dispatch(context.Background(), MethodSurfaceBitmapRender, bmRaw)
	if err != nil {
		t.Fatalf("SHM bitmapRender: %v", err)
	}
	out := gotRender.(BitmapRenderResult)
	if out.Transport != BitmapTransportSHM || out.BufferID != "buf1" || out.Slot != 1 || out.ByteLength != slotBytes || len(out.PNGData) != 0 {
		t.Fatalf("unexpected SHM render result: %+v", out)
	}

	// Verify raw premultiplied RGBA pixels written at slot 1 offset.
	pix := make([]byte, slotBytes)
	if n, err := f.ReadAt(pix, int64(slotBytes)); err != nil || n != slotBytes {
		t.Fatalf("ReadAt slot 1: n=%d err=%v", n, err)
	}
	if pix[0] != 20 || pix[1] != 40 || pix[2] != 80 || pix[3] != 255 {
		t.Fatalf("unexpected SHM pixel[0]: (%d,%d,%d,%d)", pix[0], pix[1], pix[2], pix[3])
	}

	// B1 regression: an ordinary surface/event (bitmap.pointer) MUST NOT detach
	// existing SHM buffers; a second SHM render after refreshing View must succeed!
	ptrPayload, _ := json.Marshal(BitmapPointerPayload{FrameSeq: 1, Action: "click", Button: "left", X: 10, Y: 10, PixelX: 20, PixelY: 20, Scale: 2})
	evRaw, _ := json.Marshal(EventRequest{
		SessionID: "sess-shm1", ViewID: "main", OpID: "op-click-1",
		BaseRevision: 0, ViewVersion: 1, NodeID: "bm", Type: "bitmap.pointer", Payload: ptrPayload,
	})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceEvent, evRaw); err != nil {
		t.Fatalf("bitmap.pointer event: %v", err)
	}
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceView, viewRaw); err != nil {
		t.Fatalf("refresh view after event: %v", err)
	}
	bmReq2 := bmReq
	bmReq2.FrameSeq = 2
	bmReq2.Slot = 0
	bmRaw2, _ := json.Marshal(bmReq2)
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceBitmapRender, bmRaw2); err != nil {
		t.Fatalf("second SHM render after surface/event failed (B1 regression): %v", err)
	}

	// Explicit detach closes & removes buffer; subsequent SHM render returns CodeExpired.
	detachRaw, _ := json.Marshal(BitmapDetachRequest{SessionID: "sess-shm1", BufferID: "buf1"})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceBitmapDetach, detachRaw); err != nil {
		t.Fatalf("bitmapDetach: %v", err)
	}
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceBitmapRender, bmRaw2); !errors.As(err, &rpcErr) || rpcErr.Code != CodeExpired {
		t.Fatalf("expected CodeExpired after detach, got %v", err)
	}
}
