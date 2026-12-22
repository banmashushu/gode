package plugins

import (
	"context"
	"slices"
	"testing"

	gp "gode/pkg/godeplugin"
)

type prefConfigProvider struct {
	surfaceConfig
	global    string
	overrides map[string]string
}

func (c *prefConfigProvider) RendererPreference(qid string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v, ok := c.overrides[qid]; ok && v != "" {
		return v
	}
	return c.global
}

func TestRendererPreferenceSelectionAndSwitch(t *testing.T) {
	ctx := context.Background()
	m, panelRef, editorRef := surfaceHost(t, true, nil, nil)

	// Default ("plugin"): demo.web/canvas declares webview first, native second.
	s1, err := m.OpenEditor(ctx, editorRef, "sample.drawing", []byte("hi"), true)
	if err != nil {
		t.Fatalf("open default editor: %v", err)
	}
	if got := s1.Renderer(); got != "webview" {
		t.Fatalf("default renderer = %q, want webview", got)
	}
	if avail := s1.AvailableRenderers(); !slices.Equal(avail, []string{"webview", "native"}) {
		t.Fatalf("session AvailableRenderers = %v, want [webview native]", avail)
	}
	if avail := m.AvailableRenderers(editorRef, true); !slices.Equal(avail, []string{"webview", "native"}) {
		t.Fatalf("manager AvailableRenderers = %v, want [webview native]", avail)
	}
	_ = s1.Close(ctx, "done")

	// Global preference "native" picks native even though webview is listed first.
	m.SetRendererPreference(RendererPreferenceNative)
	s2, err := m.OpenEditor(ctx, editorRef, "sample.drawing", []byte("hi"), true)
	if err != nil {
		t.Fatalf("open native-preferred editor: %v", err)
	}
	if got := s2.Renderer(); got != "native" {
		t.Fatalf("native-preferred renderer = %q, want native", got)
	}
	_ = s2.Close(ctx, "done")

	// Per-provider override beats global preference.
	m.SetRendererOverride(editorRef.QualifiedID(), RendererPreferenceWebView)
	s3, err := m.OpenEditor(ctx, editorRef, "sample.drawing", []byte("hi"), true)
	if err != nil {
		t.Fatalf("open overridden webview editor: %v", err)
	}
	if got := s3.Renderer(); got != "webview" {
		t.Fatalf("overridden renderer = %q, want webview", got)
	}
	_ = s3.Close(ctx, "done")

	// Clearing override falls back to global preference ("native").
	m.SetRendererOverride(editorRef.QualifiedID(), "")
	s4, err := m.OpenEditor(ctx, editorRef, "sample.drawing", []byte("hi"), true)
	if err != nil {
		t.Fatalf("open after clearing override: %v", err)
	}
	if got := s4.Renderer(); got != "native" {
		t.Fatalf("renderer after clearing override = %q, want native", got)
	}
	_ = s4.Close(ctx, "done")

	// Single-renderer panel ("inventory": native only) falls back cleanly even when
	// webview is preferred, and reports only ["native"] available.
	m.SetRendererPreference(RendererPreferenceWebView)
	ps, err := m.OpenPanel(ctx, panelRef)
	if err != nil {
		t.Fatalf("open native-only panel under webview preference: %v", err)
	}
	if got := ps.Renderer(); got != "native" {
		t.Fatalf("native-only panel renderer = %q, want native", got)
	}
	if avail := ps.AvailableRenderers(); !slices.Equal(avail, []string{"native"}) {
		t.Fatalf("native-only panel AvailableRenderers = %v, want [native]", avail)
	}
	_ = ps.Close(ctx, "done")
}

func TestRendererPreferenceProviderInterface(t *testing.T) {
	ctx := context.Background()
	cfg := &prefConfigProvider{
		global:    RendererPreferenceNative,
		overrides: map[string]string{},
	}
	m, _, editorRef := surfaceHost(t, true, nil, nil, func(o *ManagerOptions) {
		o.ConfigProvider = cfg
	})

	s1, err := m.OpenEditor(ctx, editorRef, "sample.drawing", []byte("hi"), true)
	if err != nil {
		t.Fatalf("open with provider native pref: %v", err)
	}
	if got := s1.Renderer(); got != "native" {
		t.Fatalf("renderer = %q, want native", got)
	}
	_ = s1.Close(ctx, "done")

	cfg.mu.Lock()
	cfg.overrides[editorRef.QualifiedID()] = RendererPreferenceWebView
	cfg.mu.Unlock()

	s2, err := m.OpenEditor(ctx, editorRef, "sample.drawing", []byte("hi"), true)
	if err != nil {
		t.Fatalf("open with provider webview override: %v", err)
	}
	if got := s2.Renderer(); got != "webview" {
		t.Fatalf("renderer = %q, want webview", got)
	}
	_ = s2.Close(ctx, "done")
}

func TestRendererPreferenceFallbackWhenWebViewUnavailable(t *testing.T) {
	ctx := context.Background()
	m, _, editorRef := surfaceHost(t, false, nil, nil)
	m.SetRendererPreference(RendererPreferenceWebView)

	s, err := m.OpenEditor(ctx, editorRef, "sample.drawing", []byte("hi"), true)
	if err != nil {
		t.Fatalf("open without webview host capability: %v", err)
	}
	defer s.Close(ctx, "done")
	if got := s.Renderer(); got != "native" {
		t.Fatalf("renderer without webview = %q, want native", got)
	}
	if avail := s.AvailableRenderers(); !slices.Equal(avail, []string{"native"}) {
		t.Fatalf("AvailableRenderers without webview = %v, want [native]", avail)
	}
}

func TestSelectProviderWithPreferenceNativeRequiresFallback(t *testing.T) {
	base := t.TempDir()
	dir, mf := catalogFixture(t, base, "demo.dual", "canvas")
	mf.Contributes.Editors[0].Renderers = []gp.RendererSpec{
		{Kind: "native", Requires: []string{gp.CapabilityCanvas}},
		{Kind: "webview", Entry: "ui/index.html"},
	}
	putCatalogManifest(t, dir, mf)

	m := NewManager(ManagerOptions{
		UserPluginsDir:   t.TempDir(),
		DevDirs:          []string{base},
		AssetCacheDir:    t.TempDir(),
		HostCapabilities: DesktopCapabilities(true),
		ExtensionGrants:  func(string, PluginSource, gp.Manifest) ([]string, bool) { return mf.Permissions, true },
	})
	defer m.Close()

	reg := m.snapshot()
	ed, ok := reg.Editors.Lookup("demo.dual", "canvas")
	if !ok {
		t.Fatal("editor not registered")
	}

	// Host with ui.canvas/1 picks native by default.
	capsNew := DesktopCapabilities(true)
	act, err := reg.selectProviderWithPreference(ed.ExtensionRef, false, capsNew, RendererPreferencePlugin)
	if err != nil || act.Renderer.Kind != "native" {
		t.Fatalf("new host default = (%+v, %v), want native", act.Renderer, err)
	}
	// User preference "webview" switches to webview.
	act, err = reg.selectProviderWithPreference(ed.ExtensionRef, false, capsNew, RendererPreferenceWebView)
	if err != nil || act.Renderer.Kind != "webview" {
		t.Fatalf("new host webview pref = (%+v, %v), want webview", act.Renderer, err)
	}
	// Legacy host without ui.canvas/1 automatically falls back to webview even if native is preferred.
	capsOld := []string{gp.CapabilitySurface, gp.CapabilityEditor, gp.CapabilityNative, gp.CapabilityWebView}
	act, err = reg.selectProviderWithPreference(ed.ExtensionRef, false, capsOld, RendererPreferenceNative)
	if err != nil || act.Renderer.Kind != "webview" {
		t.Fatalf("legacy host fallback = (%+v, %v), want webview", act.Renderer, err)
	}
}
