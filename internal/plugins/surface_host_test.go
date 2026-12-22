package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	gp "gode/pkg/godeplugin"
)

type surfacePeer struct {
	gp.BaseHandler
	server *gp.Server
}

func (p *surfacePeer) SetServer(s *gp.Server) { p.server = s }
func (p *surfacePeer) Initialize(_ context.Context, req gp.InitParams) (gp.InitResult, error) {
	return gp.InitResult{ProtocolVersion: 1, Capabilities: []string{gp.CapabilityMenus, gp.CapabilityKeybindings, gp.CapabilityWorkspaceList, gp.CapabilityWorkspacePick, gp.CapabilityStorage, gp.CapabilityAction}}, nil
}

func (p *surfacePeer) ExecuteAction(_ context.Context, r gp.ActionExecuteParams) (gp.ActionExecuteResult, error) {
	if r.Context == nil || r.DocumentURI != "" || r.ItemID != "" {
		return gp.ActionExecuteResult{}, fmt.Errorf("wrong context")
	}
	b, _ := json.Marshal(r.Context)
	return gp.ActionExecuteResult{Toast: string(b), OpenSurface: &gp.SurfaceTarget{ProviderID: "inventory"}}, nil
}

func (p *surfacePeer) Open(_ context.Context, req gp.OpenRequest, s gp.Snapshot) (gp.Session, gp.State, error) {
	if req.Mode == "panel" && (s != nil || req.Source != nil) {
		return nil, gp.State{}, fmt.Errorf("panel has a snapshot")
	}
	return &peerModel{server: p.server, req: req}, gp.State{StateID: "home"}, nil
}

type peerModel struct {
	server *gp.Server
	req    gp.OpenRequest
	last   string
}

func (m *peerModel) View(_ context.Context, r gp.ViewRequest) (gp.ViewResult, error) {
	n := &gp.Node{Type: "column", ID: "main", Children: []gp.Node{
		{Type: "button", ID: "browse", Props: gp.NodeProps{Text: "List"}, Events: []string{"activate"}},
		{Type: "text", ID: "result", Props: gp.NodeProps{Text: m.last}},
		{Type: "button", ID: "dispatch", Props: gp.NodeProps{Text: "Action"}, Events: []string{"activate"}},
	}}
	if m.req.Renderer == "webview" {
		n = &gp.Node{Type: "webview", ID: "page", Props: gp.NodeProps{Data: json.RawMessage(`{"label":"ok"}`)}, Events: []string{"message"}}
	}
	return gp.ViewResult{ViewVersion: 1, Root: n}, nil
}

func (m *peerModel) Event(_ context.Context, r gp.EventRequest) (gp.EventResult, error) {
	out := gp.EventResult{State: gp.State{StateID: "home"}, Refresh: "none"}
	if r.Type == "activate" {
		if r.NodeID == "dispatch" {
			out.Effects = &gp.EffectList{{ID: "act1", Type: "plugin.action", ActionID: "run_task", Payload: "YAAS-25083", DocumentURI: "gode-plugin://test/jira/YAAS-25083"}}
		} else {
			out.Effects = &gp.EffectList{{ID: "list", Type: "workspace.list"}}
		}
	}
	return out, nil
}

func (m *peerModel) EffectResult(_ context.Context, r gp.EffectResult) error {
	m.last = r.Status + ":" + string(r.Result)
	return nil
}

func (m *peerModel) Close(context.Context) error { return nil }

func TestSurfaceHelper(t *testing.T) {
	if os.Getenv("GODE_SURFACE_HELPER") != "1" {
		return
	}
	p := new(surfacePeer)
	srv := gp.NewServer(os.Stdout, p)
	if srv.RegisterSurface("canvas", p, gp.SurfaceOptions{Native: true, WebView: true}) != nil ||
		srv.RegisterPanel("inventory", p) != nil || srv.Serve(context.Background(), os.Stdin) != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

type surfaceConfig struct {
	stubConfigProvider
	roots []string
}

func (c *surfaceConfig) WorkspaceRoots() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.roots)
}

func (c *surfaceConfig) setRoots(v ...string) { c.mu.Lock(); defer c.mu.Unlock(); c.roots = v }
func surfaceHost(t *testing.T, web bool, roots []string, grants []string, opts ...func(*ManagerOptions)) (*Manager, ExtensionRef, ExtensionRef) {
	t.Helper()
	base := t.TempDir()
	dir, mf := catalogFixture(t, base, "demo.web", "canvas")
	mf.Permissions = append(mf.Permissions, gp.PermissionStorage, gp.PermissionWorkspaceRead)
	mf.Contributes.Editors[0].Renderers = append(mf.Contributes.Editors[0].Renderers, gp.RendererSpec{Kind: "native"})
	mf.Contributes.Panels = []gp.PanelContribution{{ID: "inventory", Title: "Inventory", Location: "sidebar", Renderers: []gp.RendererSpec{{Kind: "native"}}}}
	mf.Contributes.Commands = []gp.CommandContribution{{ID: "show", Title: "Tools"}}
	mf.Contributes.Menus = []gp.MenuContribution{{Target: "canvas", Location: "files.context", Command: "show"}, {Target: "inventory", Location: "panel.title", Command: "show"}}
	mf.Contributes.Keybindings = []gp.KeybindingContribution{{Target: "inventory", Command: "show", Key: "Alt+K"}}
	mf.Contributes.Subscriptions = []gp.SubscriptionContribution{{Topic: "workspace.filesChanged", Scope: "workspace"}, {Topic: "document.saved", Scope: "session"}, {Topic: "theme.changed", Scope: "window"}}
	putCatalogManifest(t, dir, mf)
	if grants == nil {
		grants = mf.Permissions
	}
	cfg := &surfaceConfig{roots: roots}
	opt := ManagerOptions{UserPluginsDir: t.TempDir(), DevDirs: []string{base}, AssetCacheDir: t.TempDir(), ConfigProvider: cfg, HostCapabilities: DesktopCapabilities(web), ExtensionGrants: func(string, PluginSource, gp.Manifest) ([]string, bool) { return grants, true }}
	for _, f := range opts {
		f(&opt)
	}
	m := NewManager(opt)
	t.Cleanup(m.Close)
	p, ok := m.Instance(mf.ID)
	if !ok {
		t.Fatal(m.Registry().Diagnostics())
	}
	p.SetTestCommand(os.Args[0], []string{"-test.run=^TestSurfaceHelper$"}, []string{"GODE_SURFACE_HELPER=1"})
	return m, m.Registry().Panels.Entries()[0].ExtensionRef, m.Registry().Editors.Entries()[0].ExtensionRef
}

func openSurfacePanel(t *testing.T, m *Manager, ref ExtensionRef) *EditorSession {
	t.Helper()
	s, err := m.OpenPanel(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close(context.Background(), "closed") })
	if _, err = s.View(t.Context(), "main"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestHostPanelNoFileAuthorityAndWebFallback(t *testing.T) {
	for _, tc := range []struct {
		web   bool
		perms []string
		want  string
	}{{true, nil, "webview"}, {false, nil, "native"}, {true, []string{"document:read"}, "native"}} {
		m, ref, editor := surfaceHost(t, tc.web, []string{t.TempDir()}, tc.perms)
		s := openSurfacePanel(t, m, ref)
		if s.State().StateID != "home" || s.documentID != "" || s.WebResources() != nil {
			t.Fatal("unexpected panel state")
		}
		if _, err := s.Write(t.Context(), "save", func([]byte) error { t.Fatal("panel wrote a file"); return nil }); err == nil {
			t.Fatal("no error for panel save")
		}
		if x, err := m.OpenPanel(t.Context(), editor); x != nil || err == nil {
			t.Fatal("editor opened without a document")
		}
		if _, err := m.OpenEditor(t.Context(), ref, "a.drawing", nil, true); err == nil {
			t.Fatal("panel acquired file bytes")
		}
		file, err := m.OpenEditor(t.Context(), editor, filepath.Join("private", "a.drawing"), []byte("ok"), true)
		if err != nil {
			t.Fatal(err)
		}
		v, err := file.View(t.Context(), "left")
		if err != nil || file.Renderer() != tc.want || (file.WebResources() != nil) != (tc.want == "webview") {
			t.Fatal("negotiation", err, file.Renderer())
		}
		if v.Root.Type == "webview" {
			if _, err = file.Event(t.Context(), gp.EventRequest{Type: "message", ViewID: "left", ViewVersion: 1, NodeID: "page", Payload: json.RawMessage("{}")}); err == nil {
				t.Fatal("read-only page mutation")
			}
		}
		if err := file.Close(t.Context(), "closed"); err != nil {
			t.Fatal(err)
		}
		if file.WebResources() != nil {
			t.Fatal("closed webview accessed resources")
		}
	}
}
