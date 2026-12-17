package godeplugin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"testing"
)

func TestCanvasBuilderAndValidation(t *testing.T) {
	b := NewCanvasBuilder()
	b.Rect(10, 20, 140, 60, 8, "theme:surface", "theme:accent", 2, false).
		Circle(200, 50, 25, "#3b82f6", "#1d4ed8ff", 1.5).
		Ellipse(300, 60, 40, 20, "theme:selection", "theme:border", 1).
		Line(150, 50, 175, 50, "theme:textMuted", 1.5, true, true).
		Polyline([]float32{10, 100, 60, 130, 120, 100}, "theme:success", 2, false, true).
		Path([]PathSeg{
			{Op: "M", Args: []float32{0, 0}},
			{Op: "L", Args: []float32{40, 0}},
			{Op: "Q", Args: []float32{50, 20, 40, 40}},
			{Op: "C", Args: []float32{30, 50, 10, 50, 0, 40}},
			{Op: "Z"},
		}, "theme:warning", "theme:text", 1).
		ClipPush(10, 20, 140, 60, 8).
		Text(80, 42, "Start Node", 13, 120, true, "center", "theme:text").
		ClipPop().
		HitBox("node-1", 10, 20, 140, 60, "move", "theme:accent", "Drag me", true)

	ops, hits := b.Build()
	req := CanvasRequest{SessionID: "sess1", ViewID: "main", NodeID: "board", Revision: 0, ViewVersion: 1, SceneVersion: 1}
	scene := CanvasScene{
		SessionID:    req.SessionID,
		ViewID:       req.ViewID,
		NodeID:       req.NodeID,
		Revision:     req.Revision,
		ViewVersion:  req.ViewVersion,
		SceneVersion: req.SceneVersion,
		Ops:          ops,
		HitRegions:   hits,
	}
	if err := ValidateCanvasScene(req, scene); err != nil {
		t.Fatalf("expected valid canvas scene, got: %v", err)
	}
}

func TestCanvasSceneValidationRejectsBadInputs(t *testing.T) {
	req := CanvasRequest{SessionID: "s1", ViewID: "main", NodeID: "c1", Revision: 0, ViewVersion: 1, SceneVersion: 1}
	base := func(ops []CanvasOp, hits []HitRegion) CanvasScene {
		return CanvasScene{
			SessionID: req.SessionID, ViewID: req.ViewID, NodeID: req.NodeID,
			Revision: req.Revision, ViewVersion: req.ViewVersion, SceneVersion: req.SceneVersion,
			Ops: ops, HitRegions: hits,
		}
	}

	// Unclosed clipPush
	if err := ValidateCanvasScene(req, base([]CanvasOp{{Kind: "clipPush", X: 0, Y: 0, W: 10, H: 10}}, nil)); err == nil {
		t.Fatal("expected error for unclosed clipPush")
	}
	// Unbalanced clipPop
	if err := ValidateCanvasScene(req, base([]CanvasOp{{Kind: "clipPop"}}, nil)); err == nil {
		t.Fatal("expected error for unbalanced clipPop")
	}
	// Clip depth > MaxCanvasStackDepth
	var deep []CanvasOp
	for i := 0; i < MaxCanvasStackDepth+1; i++ {
		deep = append(deep, CanvasOp{Kind: "clipPush", X: 0, Y: 0, W: 10, H: 10})
	}
	for i := 0; i < MaxCanvasStackDepth+1; i++ {
		deep = append(deep, CanvasOp{Kind: "clipPop"})
	}
	if err := ValidateCanvasScene(req, base(deep, nil)); err == nil {
		t.Fatal("expected error for excessive clip nesting")
	}
	// Path not starting with M
	if err := ValidateCanvasScene(req, base([]CanvasOp{{Kind: "path", Segments: []PathSeg{{Op: "L", Args: []float32{1, 2}}}}}, nil)); err == nil {
		t.Fatal("expected error for path without initial M")
	}
	// Bad color
	if err := ValidateCanvasScene(req, base([]CanvasOp{{Kind: "rect", W: 10, H: 10, Fill: "rgb(1,2,3)"}}, nil)); err == nil {
		t.Fatal("expected error for unsupported color format")
	}
	// NaN coord
	if err := ValidateCanvasScene(req, base([]CanvasOp{{Kind: "rect", X: float32(math.NaN()), W: 10, H: 10}}, nil)); err == nil {
		t.Fatal("expected error for NaN coordinate")
	}
	// Duplicate HitRegion IDs
	hits := []HitRegion{
		{ID: "n1", X: 0, Y: 0, W: 10, H: 10},
		{ID: "n1", X: 20, Y: 0, W: 10, H: 10},
	}
	if err := ValidateCanvasScene(req, base(nil, hits)); err == nil {
		t.Fatal("expected error for duplicate hit region ID")
	}
	// Oversized text total
	var texts []CanvasOp
	chunk := strings.Repeat("a", MaxCanvasTextSingle)
	for i := 0; i < (MaxCanvasTextTotal/MaxCanvasTextSingle)+2; i++ {
		texts = append(texts, CanvasOp{Kind: "text", X: 0, Y: 0, Text: chunk})
	}
	if err := ValidateCanvasScene(req, base(texts, nil)); err == nil {
		t.Fatal("expected error for exceeding total canvas text budget")
	}
}

type fakeCanvasSession struct {
	mu            sync.Mutex
	rev           uint64
	sceneVersion  uint64
	blockCanvas   chan struct{}
	canvasEntered chan struct{}
	lastEvent     EventRequest
}

func (f *fakeCanvasSession) View(_ context.Context, _ ViewRequest) (ViewResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return ViewResult{
		Revision:    f.rev,
		ViewVersion: 1,
		Root: &Node{
			ID:     "board",
			Type:   "canvas",
			Events: []string{"canvas.click", "canvas.dragEnd"},
			Props: NodeProps{
				Canvas: &CanvasProps{
					WorldWidth:   800,
					WorldHeight:  600,
					PanZoom:      true,
					Interactive:  true,
					SceneVersion: f.sceneVersion,
				},
			},
		},
	}, nil
}

func (f *fakeCanvasSession) Canvas(ctx context.Context, req CanvasRequest) (CanvasScene, error) {
	if f.canvasEntered != nil {
		select {
		case f.canvasEntered <- struct{}{}:
		default:
		}
	}
	if f.blockCanvas != nil {
		select {
		case <-f.blockCanvas:
		case <-ctx.Done():
			return CanvasScene{}, ctx.Err()
		}
	}
	b := NewCanvasBuilder().Rect(10, 10, 100, 50, 6, "theme:surface", "theme:accent", 1, false).
		HitBox("n1", 10, 10, 100, 50, "move", "theme:accent", "Node 1", true)
	ops, hits := b.Build()
	return CanvasScene{
		SessionID:    req.SessionID,
		ViewID:       req.ViewID,
		NodeID:       req.NodeID,
		Revision:     req.Revision,
		ViewVersion:  req.ViewVersion,
		SceneVersion: req.SceneVersion,
		Ops:          ops,
		HitRegions:   hits,
	}, nil
}

func (f *fakeCanvasSession) Event(_ context.Context, req EventRequest) (EventResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastEvent = req
	if req.Type == "canvas.dragEnd" {
		f.rev++
		f.sceneVersion++
		return EventResult{
			OpID:        req.OpID,
			State:       State{Revision: f.rev, StateID: "s-moved", CanUndo: true},
			ViewVersion: 1,
			Refresh:     "view",
		}, nil
	}
	return EventResult{
		OpID:        req.OpID,
		State:       State{Revision: f.rev, StateID: "s0"},
		ViewVersion: 1,
		Refresh:     "none",
	}, nil
}

func (f *fakeCanvasSession) Serialize(_ context.Context, _ uint64, _ io.Writer) error { return nil }
func (f *fakeCanvasSession) Close(context.Context) error                              { return nil }

func TestSurfaceServerCanvasRPC(t *testing.T) {
	sess := &fakeCanvasSession{sceneVersion: 1}
	prov := stubRenderProvider{
		openFn: func(_ OpenRequest) (Session, State, error) {
			return sess, State{Revision: 0, StateID: "s0"}, nil
		},
	}
	s := NewServer(nil, BaseHandler{})
	if err := s.RegisterSurface("draw", prov, SurfaceOptions{Native: true, Canvas: true}); err != nil {
		t.Fatalf("RegisterSurface: %v", err)
	}
	res := InitResult{ProtocolVersion: ProtocolVersion}
	s.editors.initialize(InitParams{
		ProtocolVersion:  ProtocolVersion,
		HostCapabilities: []string{CapabilitySurface, CapabilityEditor, CapabilityProviders, CapabilityNative, CapabilityCanvas},
	}, &res)
	if !containsCap(res.Capabilities, CapabilityCanvas) {
		t.Fatalf("expected %s negotiated, got %v", CapabilityCanvas, res.Capabilities)
	}

	caps := CapabilityList{CapabilityNative, CapabilityCanvas}
	openRaw, _ := json.Marshal(OpenRequest{
		SessionID:          "sess-c1",
		ProviderID:         "draw",
		Mode:               "edit",
		Renderer:           "native",
		Source:             &Source{DocumentID: "d1", Name: "test.drawing", Kind: "text", Size: 0, SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		RenderCapabilities: &caps,
	})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceOpen, openRaw); err != nil {
		t.Fatalf("open: %v", err)
	}
	loadRaw, _ := json.Marshal(LoadRequest{SessionID: "sess-c1", Offset: 0, Data: []byte{}, Last: true})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceLoad, loadRaw); err != nil {
		t.Fatalf("load: %v", err)
	}
	viewRaw, _ := json.Marshal(ViewRequest{SessionID: "sess-c1", ViewID: "main", Revision: 0})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceView, viewRaw); err != nil {
		t.Fatalf("view: %v", err)
	}

	// Valid surface/canvas fetch.
	cvRaw, _ := json.Marshal(CanvasRequest{SessionID: "sess-c1", ViewID: "main", NodeID: "board", Revision: 0, ViewVersion: 1, SceneVersion: 1})
	got, err := s.editors.dispatch(context.Background(), MethodSurfaceCanvas, cvRaw)
	if err != nil {
		t.Fatalf("surface/canvas: %v", err)
	}
	scene := got.(CanvasScene)
	if len(scene.Ops) != 1 || len(scene.HitRegions) != 1 {
		t.Fatalf("unexpected scene: %+v", scene)
	}

	// Stale sceneVersion rejected with CodeStale.
	staleRaw, _ := json.Marshal(CanvasRequest{SessionID: "sess-c1", ViewID: "main", NodeID: "board", Revision: 0, ViewVersion: 1, SceneVersion: 99})
	var rpcErr *RPCError
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceCanvas, staleRaw); !errors.As(err, &rpcErr) || rpcErr.Code != CodeStale {
		t.Fatalf("expected CodeStale, got %v", err)
	}

	// Stale sceneVersion in canvas.dragEnd event rejected with CodeStale (B2).
	staleDrag, _ := json.Marshal(CanvasDragPayload{HitID: "n1", SceneVersion: 99, StartX: 20, StartY: 20, X: 80, Y: 90})
	staleEv, _ := json.Marshal(EventRequest{
		SessionID: "sess-c1", ViewID: "main", OpID: "op-stale",
		BaseRevision: 0, ViewVersion: 1, NodeID: "board", Type: "canvas.dragEnd", Payload: staleDrag,
	})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceEvent, staleEv); !errors.As(err, &rpcErr) || rpcErr.Code != CodeStale {
		t.Fatalf("expected CodeStale for stale drag sceneVersion, got %v", err)
	}

	// Concurrent canvas reads: 2 allowed, 3rd returns CodeBusy.
	sess.blockCanvas = make(chan struct{})
	sess.canvasEntered = make(chan struct{}, 3)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, e := s.editors.dispatch(context.Background(), MethodSurfaceCanvas, cvRaw)
			errs <- e
		}()
	}
	<-sess.canvasEntered
	<-sess.canvasEntered
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceCanvas, cvRaw); !errors.As(err, &rpcErr) || rpcErr.Code != CodeBusy {
		t.Fatalf("expected CodeBusy for 3rd concurrent canvas read, got %v", err)
	}
	close(sess.blockCanvas)
	wg.Wait()
	for i := 0; i < 2; i++ {
		if e := <-errs; e != nil {
			t.Fatalf("concurrent read %d failed: %v", i, e)
		}
	}
	sess.blockCanvas = nil

	// DragEnd advances revision.
	dragPayload, _ := json.Marshal(CanvasDragPayload{HitID: "n1", SceneVersion: 1, StartX: 20, StartY: 20, X: 80, Y: 90})
	evRaw, _ := json.Marshal(EventRequest{
		SessionID: "sess-c1", ViewID: "main", OpID: "op1",
		BaseRevision: 0, ViewVersion: 1, NodeID: "board", Type: "canvas.dragEnd", Payload: dragPayload,
	})
	if _, err := s.editors.dispatch(context.Background(), MethodSurfaceEvent, evRaw); err != nil {
		t.Fatalf("canvas.dragEnd event: %v", err)
	}
}

func containsCap(caps []string, want string) bool {
	for _, c := range caps {
		if c == want {
			return true
		}
	}
	return false
}

func TestDecodeCanvasSceneStrictValidation(t *testing.T) {
	req := CanvasRequest{SessionID: "s1", ViewID: "main", NodeID: "cv", Revision: 0, ViewVersion: 1, SceneVersion: 1}
	validRaw := `{"sessionId":"s1","viewId":"main","nodeId":"cv","revision":0,"viewVersion":1,"sceneVersion":1,"ops":[{"kind":"rect","x":1,"y":2,"w":10,"h":10}]}`
	if _, err := DecodeCanvasScene(req, json.RawMessage(validRaw)); err != nil {
		t.Fatalf("valid scene rejected: %v", err)
	}
	// Duplicate key rejected.
	dupRaw := `{"sessionId":"s1","sessionId":"s1","viewId":"main","nodeId":"cv","revision":0,"viewVersion":1,"sceneVersion":1,"ops":[]}`
	if _, err := DecodeCanvasScene(req, json.RawMessage(dupRaw)); err == nil {
		t.Fatal("expected duplicate key rejection")
	}
	// Unknown field rejected.
	unkRaw := `{"sessionId":"s1","viewId":"main","nodeId":"cv","revision":0,"viewVersion":1,"sceneVersion":1,"ops":[],"extra":1}`
	if _, err := DecodeCanvasScene(req, json.RawMessage(unkRaw)); err == nil {
		t.Fatal("expected unknown field rejection")
	}
	// Inappropriate op field (rect carrying text) rejected.
	badOp := `{"sessionId":"s1","viewId":"main","nodeId":"cv","revision":0,"viewVersion":1,"sceneVersion":1,"ops":[{"kind":"rect","w":10,"h":10,"text":"nope"}]}`
	if _, err := DecodeCanvasScene(req, json.RawMessage(badOp)); err == nil {
		t.Fatal("expected rect with text field rejection")
	}
	// Missing required header field rejected.
	missRaw := `{"sessionId":"s1","viewId":"main","nodeId":"cv","viewVersion":1,"sceneVersion":1,"ops":[]}`
	if _, err := DecodeCanvasScene(req, json.RawMessage(missRaw)); err == nil {
		t.Fatal("expected missing revision field rejection")
	}
}

func TestCanvasReadOnlyAncestorAndVersionRegression(t *testing.T) {
	root := &Node{
		ID:    "wrap",
		Type:  "column",
		Props: NodeProps{ReadOnly: true},
		Children: []Node{
			{
				ID:     "cv",
				Type:   "canvas",
				Events: []string{"canvas.click", "canvas.dragEnd"},
				Props: NodeProps{
					Canvas: &CanvasProps{WorldWidth: 400, WorldHeight: 300, Interactive: true, SceneVersion: 2},
				},
			},
		},
	}
	clickPayload, _ := json.Marshal(CanvasClickPayload{SceneVersion: 2, X: 10, Y: 10, ViewX: 10, ViewY: 10, Zoom: 1, Button: "left"})
	clickReq := EventRequest{NodeID: "cv", Type: "canvas.click", Payload: clickPayload}
	if err := ValidateEvent(root, clickReq, false); err != nil {
		t.Fatalf("read-only ancestor should still allow canvas.click: %v", err)
	}
	if !IsReadOnlyEvent(root, clickReq, false) {
		t.Fatal("canvas.click under read-only ancestor must be flagged as read-only event (H6)")
	}
	dragPayload, _ := json.Marshal(CanvasDragPayload{HitID: "n1", SceneVersion: 2, StartX: 1, StartY: 1, X: 5, Y: 5})
	if err := ValidateEvent(root, EventRequest{NodeID: "cv", Type: "canvas.dragEnd", Payload: dragPayload}, false); err == nil {
		t.Fatal("canvas.dragEnd under read-only ancestor must be rejected")
	}
	// SceneVersion regression rejected.
	if err := CheckCanvasSceneVersions(map[string]uint64{"cv": 3}, root); err == nil {
		t.Fatal("expected CheckCanvasSceneVersions to reject regression 2 < 3")
	}
}
