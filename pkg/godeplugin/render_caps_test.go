package godeplugin

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

type stubRenderSession struct {
	viewFn  func(ViewRequest) (ViewResult, error)
	eventFn func(EventRequest) (EventResult, error)
}

func (s *stubRenderSession) View(_ context.Context, req ViewRequest) (ViewResult, error) {
	return s.viewFn(req)
}

func (s *stubRenderSession) Event(_ context.Context, req EventRequest) (EventResult, error) {
	if s.eventFn != nil {
		return s.eventFn(req)
	}
	return EventResult{State: State{Revision: req.BaseRevision, StateID: "s0"}, OpID: req.OpID, Refresh: "none"}, nil
}

func (s *stubRenderSession) Close(context.Context) error { return nil }

type stubRenderProvider struct {
	openFn func(OpenRequest) (Session, State, error)
}

func (p stubRenderProvider) Open(_ context.Context, req OpenRequest, _ Snapshot) (Session, State, error) {
	return p.openFn(req)
}

func TestOpenRequestRemainsComparable(t *testing.T) {
	a := OpenRequest{SessionID: "s1", ProviderID: "p", Mode: "panel", Renderer: "native"}
	b := a
	if a != b {
		t.Fatal("OpenRequest must remain comparable")
	}
}

func TestRegisterSurfaceRejectsNewCapsWithoutNative(t *testing.T) {
	srv := NewServer(nil, BaseHandler{})
	p := stubRenderProvider{}
	for name, opt := range map[string]SurfaceOptions{
		"widgets": {Widgets: true, WebView: true},
		"canvas":  {Canvas: true, WebView: true},
		"bitmap":  {Bitmap: true, WebView: true},
	} {
		if err := srv.RegisterSurface(name, p, opt); err == nil {
			t.Errorf("expected RegisterSurface(%s) without Native to fail", name)
		}
	}
}

func TestInitializeRequiresProvidersForNewRenderCaps(t *testing.T) {
	srv := NewServer(nil, BaseHandler{})
	p := stubRenderProvider{}
	if err := srv.RegisterSurface("rich", p, SurfaceOptions{Panel: true, Native: true, Grid: true, Widgets: true, Canvas: true, Bitmap: true}); err != nil {
		t.Fatal(err)
	}
	// Host omits surface.providers/1: Grid still negotiates for backward compat,
	// while new rendering caps must stay disabled.
	res := InitResult{ProtocolVersion: ProtocolVersion}
	srv.editors.initialize(InitParams{
		ProtocolVersion:  ProtocolVersion,
		HostCapabilities: []string{CapabilitySurface, CapabilityPanel, CapabilityNative, CapabilityGrid, CapabilityWidgets, CapabilityCanvas, CapabilityBitmap},
	}, &res)
	if !slices.Contains(res.Capabilities, CapabilityGrid) {
		t.Fatalf("legacy grid should still negotiate without providers: %v", res.Capabilities)
	}
	for _, blocked := range []string{CapabilityWidgets, CapabilityCanvas, CapabilityBitmap} {
		if slices.Contains(res.Capabilities, blocked) {
			t.Fatalf("new capability %q must not negotiate without surface.providers/1: %v", blocked, res.Capabilities)
		}
	}
}

func TestInitializeNegotiatesAndNarrowsRenderCapabilitiesPerProvider(t *testing.T) {
	srv := NewServer(nil, BaseHandler{})
	var seenOpenCaps []string
	p := stubRenderProvider{
		openFn: func(req OpenRequest) (Session, State, error) {
			seenOpenCaps = req.EffectiveRenderCapabilities()
			return &stubRenderSession{
				viewFn: func(vr ViewRequest) (ViewResult, error) {
					return ViewResult{
						Revision:    vr.Revision,
						ViewVersion: 1,
						Root:        &Node{ID: "g", Type: "grid", Props: NodeProps{Label: "Grid"}},
					}, nil
				},
			}, State{Revision: 0, StateID: "s0"}, nil
		},
	}
	if err := srv.RegisterSurface("plain", p, SurfaceOptions{Panel: true, Native: true}); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterSurface("rich", p, SurfaceOptions{Panel: true, Native: true, Grid: true, Widgets: true, Canvas: true, Bitmap: true}); err != nil {
		t.Fatal(err)
	}

	hostCaps := []string{
		CapabilitySurface, CapabilityPanel, CapabilityProviders,
		CapabilityNative, CapabilityGrid, CapabilityWidgets, CapabilityCanvas, CapabilityBitmap,
	}
	res := InitResult{ProtocolVersion: ProtocolVersion}
	srv.editors.initialize(InitParams{ProtocolVersion: ProtocolVersion, HostCapabilities: hostCaps}, &res)

	for _, want := range []string{CapabilityWidgets, CapabilityCanvas, CapabilityBitmap, CapabilityGrid} {
		if !slices.Contains(res.Capabilities, want) {
			t.Fatalf("missing negotiated capability %q in %v", want, res.Capabilities)
		}
	}
	if !res.SurfaceProviders["rich"].Canvas || !res.SurfaceProviders["rich"].Bitmap || !res.SurfaceProviders["rich"].Widgets {
		t.Fatalf("missing surface provider flags for rich: %+v", res.SurfaceProviders["rich"])
	}
	if res.SurfaceProviders["plain"].Grid || res.SurfaceProviders["plain"].Canvas || res.SurfaceProviders["plain"].Widgets {
		t.Fatalf("plain provider leaked sibling flags: %+v", res.SurfaceProviders["plain"])
	}

	// Plain panel must NOT be allowed to borrow Grid from sibling "rich", and
	// Provider.Open must receive the narrowed effective capabilities (not raw req).
	reqCaps := CapabilityList{CapabilityNative, CapabilityGrid}
	openReq := OpenRequest{
		SessionID: "sess-plain", ProviderID: "plain", Mode: "panel", Renderer: "native",
		RenderCapabilities: &reqCaps,
	}
	if _, err := srv.editors.open(t.Context(), openReq); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seenOpenCaps, []string{CapabilityNative}) {
		t.Fatalf("Provider.Open received un-narrowed caps %v, want [ui.native/1]", seenOpenCaps)
	}
	sess := srv.editors.sessions["sess-plain"]
	if slices.Contains(sess.renderCaps, CapabilityGrid) {
		t.Fatalf("plain provider session should not receive grid capability: %v", sess.renderCaps)
	}
	if _, err := sess.view(t.Context(), ViewRequest{SessionID: "sess-plain", ViewID: "v1", Revision: 0}); err == nil {
		t.Fatal("plain provider was allowed to render a grid node")
	}

	// Explicit empty RenderCapabilities=[] must reject opening native renderer.
	emptyCaps := CapabilityList{}
	if _, err := srv.editors.open(t.Context(), OpenRequest{
		SessionID: "sess-empty", ProviderID: "rich", Mode: "panel", Renderer: "native",
		RenderCapabilities: &emptyCaps,
	}); err == nil {
		t.Fatal("explicit empty renderCapabilities should be rejected for native renderer")
	}

	// Rich panel with host-narrowed RenderCapabilities=[ui.native/1] also loses grid.
	onlyNative := CapabilityList{CapabilityNative}
	narrowReq := OpenRequest{
		SessionID: "sess-narrow", ProviderID: "rich", Mode: "panel", Renderer: "native",
		RenderCapabilities: &onlyNative,
	}
	if _, err := srv.editors.open(t.Context(), narrowReq); err != nil {
		t.Fatal(err)
	}
	narrowSess := srv.editors.sessions["sess-narrow"]
	if !slices.Equal(narrowSess.renderCaps, []string{CapabilityNative}) {
		t.Fatalf("expected host-narrowed renderCaps [ui.native/1], got %v", narrowSess.renderCaps)
	}
	if _, err := narrowSess.view(t.Context(), ViewRequest{SessionID: "sess-narrow", ViewID: "v1", Revision: 0}); err == nil {
		t.Fatal("host-narrowed session was allowed to render a grid node")
	}
}

func TestValidateEffectsForTreeRequiresButtonNode(t *testing.T) {
	root := &Node{
		ID: "root", Type: "column",
		Children: []Node{
			{ID: "btn", Type: "button", Props: NodeProps{Text: "Run"}, Events: []string{"activate"}},
			{ID: "txt", Type: "text", Props: NodeProps{Text: "Info"}},
		},
	}
	effects := []Effect{{ID: "e1", Type: "workspace.list"}}
	caps := []string{CapabilityWorkspaceList}

	if err := ValidateEffectsForTree(root, EventRequest{Type: "activate", NodeID: "btn", Payload: json.RawMessage(`{}`)}, effects, caps); err != nil {
		t.Fatalf("button activate should allow effects: %v", err)
	}
	if err := ValidateEffectsForTree(root, EventRequest{Type: "activate", NodeID: "txt", Payload: json.RawMessage(`{}`)}, effects, caps); err == nil {
		t.Fatal("non-button node should be rejected for effects")
	}
	if err := ValidateEffectsForTree(root, EventRequest{Type: "list.activate", NodeID: "btn", Payload: json.RawMessage(`{}`)}, effects, caps); err == nil {
		t.Fatal("non-activate event type should be rejected for effects")
	}
}
