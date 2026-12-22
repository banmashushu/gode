package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/plugins"
	gp "gode/pkg/godeplugin"
)

type panelTestProvider struct{ gp.BaseHandler }

func (panelTestProvider) Initialize(context.Context, gp.InitParams) (gp.InitResult, error) {
	return gp.InitResult{ProtocolVersion: 1, Capabilities: []string{gp.CapabilityMenus, gp.CapabilityKeybindings, gp.CapabilityWorkspaceList}}, nil
}

func (panelTestProvider) Open(_ context.Context, r gp.OpenRequest, src gp.Snapshot) (gp.Session, gp.State, error) {
	if src != nil || r.Source != nil || r.Mode != "panel" {
		return nil, gp.State{}, fmt.Errorf("unexpected file")
	}
	return &panelTestSession{label: r.ProviderID}, gp.State{StateID: "static"}, nil
}

func (panelTestProvider) ExecuteAction(_ context.Context, r gp.ActionExecuteParams) (gp.ActionExecuteResult, error) {
	if r.Context == nil || r.Context.ProviderID != "side" || r.Context.DocumentID != "" || r.Context.ViewID != "main" {
		return gp.ActionExecuteResult{}, fmt.Errorf("wrong context")
	}
	return gp.ActionExecuteResult{OpenSurface: &gp.SurfaceTarget{ProviderID: "report"}}, nil
}

type panelTestSession struct{ label string }

func (s *panelTestSession) View(context.Context, gp.ViewRequest) (gp.ViewResult, error) {
	return gp.ViewResult{ViewVersion: 1, Root: &gp.Node{Type: "column", ID: "root", Children: []gp.Node{
		{Type: "text", ID: "info", Props: gp.NodeProps{Text: "view " + s.label}},
		{Type: "button", ID: "go", Props: gp.NodeProps{Text: "Browse roots"}, Events: []string{"activate"}},
	}}}, nil
}

func (s *panelTestSession) Event(context.Context, gp.EventRequest) (gp.EventResult, error) {
	return gp.EventResult{State: gp.State{StateID: "static"}, Refresh: "none", Effects: &gp.EffectList{{ID: "roots", Type: "workspace.list"}}}, nil
}

func (s *panelTestSession) EffectResult(_ context.Context, r gp.EffectResult) error {
	var list gp.WorkspaceList
	if r.Status != "ok" || json.Unmarshal(r.Result, &list) != nil || len(list.Entries) == 0 {
		return fmt.Errorf("no results")
	}
	s.label = "workspace ready"
	return nil
}

func (s *panelTestSession) Close(context.Context) error { return nil }
func TestSurfacePanelWorker(t *testing.T) {
	if os.Getenv("GODE_PANEL_WORKER") != "1" {
		return
	}
	p := panelTestProvider{}
	s := gp.NewServer(os.Stdout, p)
	for _, id := range []string{"side", "log", "report"} {
		if s.RegisterPanel(id, p) != nil {
			os.Exit(1)
		}
	}
	if err := s.Serve(context.Background(), os.Stdin); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func TestSurfaceToolRoutingAndLifecycle(t *testing.T) {
	h := newEditorHarness(t)
	h.closePlugins()
	base := t.TempDir()
	dir := filepath.Join(base, "tools.verify")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const mf = `{"id":"tools.verify","name":"Companion","version":"1.0.0","engines":{"protocol":1},"permissions":["workspace:read"],"runtime":{"kind":"stdio-rpc","entry":{"any":"probe"}},"contributes":{
 "panels":[{"id":"side","title":"Inspector","location":"sidebar","renderers":[{"kind":"native"}]},{"id":"log","title":"Log details","location":"bottom","renderers":[{"kind":"native"}]},{"id":"report","title":"Report","location":"tab","renderers":[{"kind":"native"}]}],
 "commands":[{"id":"show","title":"View report"}],
 "menus":[{"target":"side","location":"panel.title","command":"show"}],"keybindings":[{"target":"side","command":"show","key":"Alt+K"}]}}`
	if err := os.WriteFile(filepath.Join(dir, "gode-plugin.json"), []byte(mf), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "probe"), nil, 0700); err != nil {
		t.Fatal(err)
	}
	h.syncPluginConfigSnapshot()
	h.plugins.mgr = plugins.NewManager(plugins.ManagerOptions{HostCapabilities: plugins.DesktopCapabilities(false), ConfigProvider: appPluginConfigProvider{st: &h.plugins}, UserPluginsDir: t.TempDir(), AssetCacheDir: t.TempDir(), DevDirs: []string{base},
		ExtensionGrants: func(_ string, _ plugins.PluginSource, m gp.Manifest) ([]string, bool) { return m.Permissions, true }})
	p, ok := h.plugins.mgr.Instance("tools.verify")
	if !ok {
		t.Fatal(h.plugins.mgr.Registry().Diagnostics())
	}
	p.SetTestCommand(os.Args[0], []string{"-test.run=^TestSurfacePanelWorker$"}, []string{"GODE_PANEL_WORKER=1"})
	h.showBottom = false
	h.ai.show = false
	h.openFileTab(h.path)
	h.focusSidebar(sidebarPlugins)
	h.centerPage("plugin:tools.verify")
	tt := ui.NewTester(h.view, 1430, 850)
	tt.Frame()
	ref := toolRef{PluginID: "tools.verify", PanelID: "side"}
	if _, ok := h.resolveTool(ref); !ok || !tt.HasText("Inspector") {
		t.Fatal("not discoverable", tt.Texts())
	}
	if state, _ := p.State(); state != plugins.StateStopped {
		t.Fatal("eager start")
	}
	h.openTool(ref)
	ready := func(id string) *surfacePanel {
		t.Helper()
		var item *surfacePanel
		h.wait(t, func() bool {
			item = h.plugins.panels["tools.verify/"+id]
			return item != nil && item.tab.surface != nil && !item.tab.surface.busy
		})
		tt.Frame()
		if item.tab.doc != nil || !tt.HasText("view "+id) {
			t.Fatal("not mounted", id, tt.Texts(), h.statusMsg)
		}
		return item
	}
	side := ready("side")
	if err := tt.Click("Browse roots"); err != nil {
		t.Fatal(err)
	}
	h.wait(t, func() bool { return !side.tab.surface.busy })
	tt.Frame()
	if !tt.HasText("view workspace ready") {
		t.Fatal(h.statusMsg, tt.Texts())
	}
	if err := tt.Click("View report"); err != nil {
		t.Fatal(err)
	}
	report := ready("report")
	if h.activePluginTab() == nil || report == side {
		t.Fatal("tool did not open as tab")
	}
	h.closePluginTab(h.plugins.activeTabKey)
	if report.tab.surface != nil {
		t.Fatal("closed panel not retired")
	}
	// Let the reappearing code editor take its initial focus first.
	tt.Frame()
	side.tab.surface.views[0].controls.Focus("go")
	tt.Frame()
	if !tt.Focused("Browse roots") {
		t.Fatal("panel has no focus", tt.Texts())
	}
	if len(h.plugins.mgr.SurfaceActions(side.tab.surface.command(0, "keybinding"))) != 1 {
		t.Fatal("missing shortcut")
	}
	tt.Key(ui.Alt, ui.KeyK)
	second := ready("report")
	if second == report || h.activePluginTab() == nil {
		t.Fatal("scoped shortcut did not open a fresh tab")
	}
	h.closePluginTab(h.plugins.activeTabKey)
	ref.PanelID = "log"
	h.openTool(ref)
	ready("log")
	if !h.showBottom || h.bottomTab != bottomPlugin {
		t.Fatal("bottom panel not selected")
	}
	if h.tabs[h.path].modified() || h.eng.EditorFileOwned(h.path) {
		t.Fatal("panel acquired document")
	}
	h.releaseFileEditors("tools.verify")
	if len(h.plugins.panels) != 0 || side.tab.surface != nil {
		t.Fatal("panels outlived extension")
	}
}

func TestSurfaceConcurrentPanelAndEditorPaging(t *testing.T) {
	t.Parallel()
	a := new(App)
	editor, side, dock := &gridPager{}, &gridPager{}, &gridPager{}
	a.trackGrid(editor)
	a.trackGrid(side)
	a.trackGrid(dock)
	a.finishGridFrame()
	if editor.hidden || side.hidden || dock.hidden {
		t.Fatal("visible page reader was suspended")
	}
	a.trackGrid(editor)
	a.trackGrid(dock)
	a.finishGridFrame()
	if editor.hidden || !side.hidden || dock.hidden {
		t.Fatal("a panel displaced another surface")
	}
	a.finishGridFrame()
	if !editor.hidden || !dock.hidden || len(a.plugins.visibleGrids) != 0 {
		t.Fatal("hidden surface kept reading")
	}
}
