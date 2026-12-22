package ui

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/egoist/mygo/ui"
	gp "gode/pkg/godeplugin"
)

func TestCompileCanvasSceneAndHitTest(t *testing.T) {
	t.Parallel()
	b := gp.NewCanvasBuilder().
		ClipPush(0, 0, 200, 200, 4).
		Rect(10, 10, 80, 40, 4, "theme:surface", "#ff0000", 2, false).
		ClipPop().
		HitBox("bottom", 10, 10, 100, 100, "pointer", "theme:accent", "Bottom", false).
		HitBox("top", 30, 30, 40, 40, "move", "#00ff00", "Top", true)
	ops, hits := b.Build()
	scene := gp.CanvasScene{
		SessionID: "s1", ViewID: "main", NodeID: "cv",
		Revision: 0, ViewVersion: 1, SceneVersion: 1,
		Ops: ops, HitRegions: hits,
	}
	compiled := compileCanvasScene(canvasSceneKey{0, 1, 1}, scene)
	if len(compiled.nodes) != 1 || !compiled.nodes[0].isClip || len(compiled.nodes[0].children) != 1 {
		t.Fatalf("expected nested clip tree, got %+v", compiled.nodes)
	}
	st := &nativeCanvasState{scene: compiled, zoom: 1}
	// Overlapping point hits topmost ("top").
	if got, ok := st.hitTest(40, 40); !ok || got.ID != "top" {
		t.Fatalf("expected top hit, got %+v ok=%v", got, ok)
	}
	// Non-overlapping point hits "bottom".
	if got, ok := st.hitTest(15, 15); !ok || got.ID != "bottom" {
		t.Fatalf("expected bottom hit, got %+v ok=%v", got, ok)
	}
	// Half-open boundary [X, X+W) x [Y, Y+H): right/bottom edge excluded.
	if _, ok := st.hitTest(110, 50); ok {
		t.Fatal("expected right edge X+W to be excluded")
	}
	if _, ok := st.hitTest(50, 110); ok {
		t.Fatal("expected bottom edge Y+H to be excluded")
	}
}

func TestCanvasZoomAnchorInvariant(t *testing.T) {
	t.Parallel()
	st := &nativeCanvasState{panX: 40, panY: 20, zoom: 1.0}
	anchorX, anchorY := float32(180), float32(120)
	wx0, wy0 := st.screenToWorld(anchorX, anchorY)
	st.zoomAt(2.0, anchorX, anchorY, 0.25, 4.0)
	wx1, wy1 := st.screenToWorld(anchorX, anchorY)
	if math.Abs(float64(wx0-wx1)) > 1e-4 || math.Abs(float64(wy0-wy1)) > 1e-4 {
		t.Fatalf("zoom anchor drifted: before=(%v,%v) after=(%v,%v)", wx0, wy0, wx1, wy1)
	}
}

func TestNativeCanvasDragMachineAndConflict(t *testing.T) {
	t.Parallel()
	root := &gp.Node{
		ID:     "cv",
		Type:   "canvas",
		Events: []string{"canvas.click", "canvas.dragEnd"},
		Props: gp.NodeProps{
			Canvas: &gp.CanvasProps{
				WorldWidth:   800,
				WorldHeight:  600,
				PanZoom:      true,
				Interactive:  true,
				SceneVersion: 1,
			},
		},
	}
	var view nativeSurfaceView
	view.Sync(root, false)
	st := view.canvases["cv"]
	if st == nil {
		t.Fatal("expected canvas state after Sync")
	}
	b := gp.NewCanvasBuilder().
		Rect(20, 20, 120, 60, 6, "theme:surface", "theme:accent", 1, false).
		HitBox("n1", 20, 20, 120, 60, "move", "theme:accent", "Node 1", true)
	ops, hits := b.Build()
	st.scene = compileCanvasScene(canvasSceneKey{0, 1, 1}, gp.CanvasScene{Ops: ops, HitRegions: hits})
	st.loadedKey = canvasSceneKey{0, 1, 1}
	st.zoom = 1
	st.panX, st.panY = 0, 0
	st.cameraInit = true

	// Simulate drag start -> move past deadzone -> Dirty() == true.
	st.dragState = canvasDragDragging
	st.dragHit = hits[0]
	st.dragKey = canvasSceneKey{0, 1, 1}
	st.dragStartWorldX, st.dragStartWorldY = 40, 40
	st.dragCurrWorldX, st.dragCurrWorldY = 120, 90
	st.dragMoved = true

	if !view.Dirty() {
		t.Fatal("expected view.Dirty() during active canvas drag")
	}
	if _, err := view.Flush(func(string, string, json.RawMessage) {}); err == nil {
		t.Fatal("expected Flush to block during active canvas drag")
	}

	// Remote scene change while dragging (pre-submission) cancels cleanly to Idle (M1).
	rootV2 := *root
	cpV2 := *root.Props.Canvas
	cpV2.SceneVersion = 2
	rootV2.Props.Canvas = &cpV2
	view.Sync(&rootV2, false)
	if st.dragState != canvasDragIdle || view.Dirty() {
		t.Fatalf("expected pre-submission drag to cancel cleanly on sceneVersion change, got state=%v dirty=%v", st.dragState, view.Dirty())
	}

	// Submitting state -> Resolve(err) -> Conflict -> Resolve(nil) clears.
	view.pending = &nativeInteraction{id: "cv", typ: "canvas.dragEnd"}
	st.dragState = canvasDragSubmitting
	st.dragMoved = true
	view.Resolve("cv", errors.New("stale coordinates"))
	if st.dragState != canvasDragConflict || st.dragProblem == "" {
		t.Fatalf("expected conflict after failed submit, got state=%v problem=%q", st.dragState, st.dragProblem)
	}
	// Conflict blocks Save (Dirty/Flush) but does NOT block authoritative view refresh (H3).
	if !view.Dirty() || view.BlocksRefresh() {
		t.Fatalf("expected conflict to keep Dirty=true and BlocksRefresh=false, got dirty=%v blocksRefresh=%v", view.Dirty(), view.BlocksRefresh())
	}
	if _, err := view.Flush(func(string, string, json.RawMessage) {}); err == nil {
		t.Fatal("expected Flush to block during canvasDragConflict")
	}

	view.pending = &nativeInteraction{id: "cv", typ: "canvas.dragEnd"}
	st.dragState = canvasDragSubmitting
	view.Resolve("cv", nil)
	if st.dragState != canvasDragIdle || view.Dirty() {
		t.Fatal("expected clean idle state after successful Resolve")
	}

	// H1: Unrelated field error clearing v.action must also release a queued canvas drag.
	st.dragState = canvasDragQueued
	st.dragMoved = true
	view.action = &nativeInteraction{id: "cv", typ: "canvas.dragEnd"}
	view.pending = &nativeInteraction{id: "other", typ: "change"}
	view.Resolve("other", errors.New("field rejected"))
	if st.dragState != canvasDragIdle || view.action != nil {
		t.Fatalf("expected queued canvas drag to cancel when unrelated error drops v.action, got state=%v", st.dragState)
	}

	// H2: resetCanvasBindings drops scene & host while preserving camera.
	st.panX, st.panY, st.zoom, st.cameraInit = 33, 44, 1.5, true
	st.scene = compileCanvasScene(canvasSceneKey{0, 1, 2}, gp.CanvasScene{})
	st.loadedKey = canvasSceneKey{0, 1, 2}
	view.resetCanvasBindings()
	if st.scene != nil || st.panX != 33 || st.panY != 44 || st.zoom != 1.5 || !st.cameraInit {
		t.Fatalf("resetCanvasBindings failed to clear scene or preserve camera: %+v", st)
	}
}

func TestNativeCanvasHeadlessRenderAndAsyncFetch(t *testing.T) {
	t.Parallel()
	root := &gp.Node{
		ID:     "board",
		Type:   "canvas",
		Events: []string{"canvas.click", "canvas.dblclick", "canvas.dragEnd"},
		Props: gp.NodeProps{
			Canvas: &gp.CanvasProps{
				Label:        "Flowchart",
				WorldWidth:   600,
				WorldHeight:  400,
				GridStyle:    "dots",
				GridSpacing:  24,
				PanZoom:      true,
				Interactive:  true,
				SceneVersion: 1,
			},
		},
	}
	fetched := make(chan func(), 1)
	var view nativeSurfaceView
	view.canvasHost = &canvasHost{
		ctx:      context.Background(),
		viewID:   "main",
		revision: 0,
		version:  1,
		post: func(fn func()) {
			fetched <- fn
		},
		fetch: func(_ context.Context, req gp.CanvasRequest) (gp.CanvasScene, error) {
			b := gp.NewCanvasBuilder().
				Rect(40, 40, 140, 60, 8, "theme:surface", "theme:accent", 2, false).
				Text(110, 62, "Node A", 13, 120, true, "center", "theme:text").
				Line(180, 70, 260, 70, "theme:textMuted", 1.5, false, true).
				Circle(290, 70, 30, "theme:selection", "theme:success", 1.5).
				HitBox("n1", 40, 40, 140, 60, "move", "theme:accent", "Node A", true)
			ops, hits := b.Build()
			return gp.CanvasScene{
				SessionID: req.SessionID, ViewID: req.ViewID, NodeID: req.NodeID,
				Revision: req.Revision, ViewVersion: req.ViewVersion, SceneVersion: req.SceneVersion,
				Ops: ops, HitRegions: hits,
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
	}, 640, 480)
	tt.Frame()
	deliver := <-fetched
	deliver()
	// Second frame paints fetched scene & lets us inspect state cleanly.
	tt.Frame()

	st := view.canvases["board"]
	if st == nil || st.scene == nil || len(st.scene.hitRegions) != 1 {
		t.Fatalf("expected compiled scene to be loaded, got st=%+v", st)
	}

	// Exercise real MyGo pointer click (Press + Release without moving) — catches B1!
	st.panX, st.panY, st.zoom, st.cameraInit = 0, 0, 1, true
	tt.Frame()
	tt.Press(80, 60)
	tt.Release(80, 60)
	tt.Frame()
	if emittedNode != "board" || emittedType != "canvas.click" {
		t.Fatalf("expected real pointer click to emit canvas.click, got node=%q type=%q", emittedNode, emittedType)
	}
	var cp gp.CanvasClickPayload
	if err := json.Unmarshal(emittedPayload, &cp); err != nil || cp.HitID != "n1" || cp.Button != "left" || cp.SceneVersion != 1 {
		t.Fatalf("unexpected click payload: %s err=%v", string(emittedPayload), err)
	}
	view.Resolve("board", nil)

	// Exercise real MyGo drag (Press -> Move -> Release) -> canvas.dragEnd.
	emittedNode, emittedType, emittedPayload = "", "", nil
	tt.Press(80, 60)
	tt.Move(180, 130)
	tt.Frame()
	if !view.Dirty() || st.dragState != canvasDragDragging {
		t.Fatalf("expected active drag during move, got dirty=%v state=%v", view.Dirty(), st.dragState)
	}
	tt.Release(180, 130)
	tt.Frame()
	if emittedNode != "board" || emittedType != "canvas.dragEnd" || st.dragState != canvasDragSubmitting {
		t.Fatalf("expected canvas.dragEnd emitted and submitting, got node=%q type=%q state=%v", emittedNode, emittedType, st.dragState)
	}
	var dp gp.CanvasDragPayload
	if err := json.Unmarshal(emittedPayload, &dp); err != nil || dp.HitID != "n1" || dp.SceneVersion != 1 {
		t.Fatalf("unexpected drag payload: %s err=%v", string(emittedPayload), err)
	}
	view.Resolve("board", nil)
	if view.Dirty() || st.dragState != canvasDragIdle {
		t.Fatalf("expected clean idle state after drag Resolve, got dirty=%v state=%v", view.Dirty(), st.dragState)
	}
}
