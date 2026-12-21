package plugins

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gp "gode/pkg/godeplugin"
)

func TestWorkspaceEffectsGestureAndIsolation(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a.csv", "b.txt", ".hidden"} {
		if err := os.WriteFile(filepath.Join(root, n), []byte("not in listing"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "link")); err != nil {
		t.Skip(err)
	}
	m, p, _ := surfaceHost(t, true, []string{root}, nil)
	s := openSurfacePanel(t, m, p)
	other := openSurfacePanel(t, m, p)
	r, err := s.Event(t.Context(), gp.EventRequest{ViewID: "main", ViewVersion: 1, NodeID: "browse", Type: "activate"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = other.RunEffects(t.Context(), r.OpID, nil); err == nil {
		t.Fatal("cross-session effect")
	}
	r.Effects = nil // caller cannot rewrite the sealed effect
	if _, err = s.RunEffects(t.Context(), r.OpID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RunEffects(t.Context(), r.OpID, nil); err == nil {
		t.Fatal("duplicate effect")
	}
	v, err := s.View(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	reply := v.Root.Children[1].Props.Text
	var roots gp.WorkspaceList
	if !strings.HasPrefix(reply, "ok:") || strings.Contains(reply, root) || json.Unmarshal([]byte(reply[3:]), &roots) != nil || len(roots.Entries) != 1 {
		t.Fatal(reply)
	}
	list := gp.Effect{ID: "page", Type: "workspace.list", Limit: 1, RootID: roots.Entries[0].ID}
	first, err := s.listWorkspace(t.Context(), list)
	if err != nil || first.Next == "" || len(first.Entries) != 1 || first.Entries[0].Name != "a.csv" {
		t.Fatal(first, err)
	}
	if _, err = other.listWorkspace(t.Context(), list); err == nil {
		t.Fatal("root from other session")
	}
	list.Cursor = first.Next
	second, err := s.listWorkspace(t.Context(), list)
	if err != nil || second.Next != "" || len(second.Entries) != 1 || second.Entries[0].Name != "b.txt" {
		t.Fatal(second, err)
	}
	for _, path := range []string{"../", "link", "/etc", ".hidden", "a.csv", "./"} {
		list.Cursor = ""
		list.Path = path
		if _, err = s.listWorkspace(t.Context(), list); err == nil {
			t.Errorf("accepted %s", path)
		}
	}
	otherManager, ref, _ := surfaceHost(t, true, []string{t.TempDir()}, nil)
	foreign := openSurfacePanel(t, otherManager, ref)
	list.Path = ""
	if _, err = foreign.listWorkspace(t.Context(), list); err == nil {
		t.Fatal("cross-workspace root")
	}
	m.cfgProvider.(*surfaceConfig).setRoots(t.TempDir())
	if _, err = s.listWorkspace(t.Context(), list); err == nil {
		t.Fatal("workspace changed")
	}
}

func TestWorkspacePickerReadOnlyLimitedAndOneShot(t *testing.T) {
	root := t.TempDir()
	m, p, e := surfaceHost(t, true, []string{root}, nil)
	s := openSurfacePanel(t, m, p)
	req := gp.Effect{ID: "file", Type: "workspace.pick", Mode: "read", Extensions: []string{".drawing"}}
	name := filepath.Join(root, "selected.drawing")
	if err := os.WriteFile(name, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{name + ".invalid", filepath.Join(t.TempDir(), "other.drawing"), root} {
		if _, err := s.authorizePick(req, path); err == nil {
			t.Fatal("unchecked target", path)
		}
	}
	selected, err := s.authorizePick(req, name)
	if err != nil {
		t.Fatal(err)
	}
	other, _, _ := surfaceHost(t, true, []string{root}, nil)
	if _, _, ok := selected.Consume(other); ok {
		t.Fatal("foreign manager")
	}
	path, ref, ok := selected.Consume(m)
	if !ok || path != name || ref != e {
		t.Fatal(path, ref)
	}
	if _, _, ok = selected.Consume(m); ok {
		t.Fatal("reused selection")
	}
	selected, err = s.authorizePick(req, name)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(name, name+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok = selected.Consume(m); ok {
		t.Fatal("replaced target")
	}
}

func TestScopedStorageAndPermissionChecks(t *testing.T) {
	root := t.TempDir()
	m, p, _ := surfaceHost(t, false, []string{root}, nil)
	first := openSurfacePanel(t, m, p)
	set := gp.Effect{Type: "storage.set", ID: "a", Key: "layout", Value: "wide"}
	get := gp.Effect{Type: "storage.get", ID: "b", Key: "layout"}
	if _, err := first.storage(set); err != nil {
		t.Fatal(err)
	}
	other := openSurfacePanel(t, m, p)
	if v, err := other.storage(get); err != nil || v.Value != "wide" {
		t.Fatal(v, err)
	}
	separate, ref, _ := surfaceHost(t, false, []string{t.TempDir()}, nil, func(o *ManagerOptions) { o.UserPluginsDir = m.UserPluginsDir() })
	if v, err := openSurfacePanel(t, separate, ref).storage(get); err != nil || v.Found {
		t.Fatal("cross-workspace preference", v, err)
	}
	no, denied, _ := surfaceHost(t, false, []string{root}, []string{})
	s := openSurfacePanel(t, no, denied)
	if _, err := s.storage(set); err == nil {
		t.Fatal("unapproved storage")
	}
	if _, err := s.listWorkspace(context.Background(), gp.Effect{ID: "ls", Type: "workspace.list"}); err == nil {
		t.Fatal("unapproved workspace")
	}
	first.Retire()
	if _, err := first.storage(get); err == nil {
		t.Fatal("closed panel could read preferences")
	}
}

func TestWorkspaceScopeRetiresPagesAndSubscriptions(t *testing.T) {
	root := t.TempDir()
	m, p, f := surfaceHost(t, true, []string{root}, nil)
	panel := openSurfacePanel(t, m, p)
	s, err := m.OpenEditor(t.Context(), f, "a.drawing", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close(context.Background(), "done") })
	if s.WebResources() == nil || !panel.Alive() {
		t.Fatal("missing current access")
	}
	m.cfgProvider.(*surfaceConfig).roots = []string{t.TempDir()}
	if s.Alive() || s.WebResources() != nil || panel.Alive() {
		t.Fatal("a changed root set left the old views usable")
	}
	if _, err = s.View(t.Context(), "main"); err == nil {
		t.Fatal("stale read")
	}
}

func TestStorageQuotaRollbackAndLinkBoundary(t *testing.T) {
	m, p, _ := surfaceHost(t, false, []string{t.TempDir()}, nil)
	s := openSurfacePanel(t, m, p)
	e := gp.Effect{ID: "change", Type: "storage.set", Value: strings.Repeat("v", 8192)}
	for _, name := range []string{"A", "B", "C", "D", "E", "F", "G"} {
		e.Key = name
		if _, err := s.storage(e); err != nil {
			t.Fatal(err)
		}
	}
	e.Key = "H"
	if _, err := s.storage(e); err == nil {
		t.Fatal("quota not enforced")
	}
	e.Type = "storage.get"
	e.Key = "A"
	e.Value = ""
	if v, err := s.storage(e); err != nil || len(v.Value) != 8192 {
		t.Fatal("quota damaged previous settings", err)
	}
	e.Type = "storage.delete"
	if _, err := s.storage(e); err != nil {
		t.Fatal(err)
	}
	e.Type = "storage.get"
	if v, err := s.storage(e); err != nil || v.Found {
		t.Fatal("delete failed", err)
	}
	old := filepath.Join(m.UserPluginsDir(), ".storage")
	if err := os.Rename(old, old+".before"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), old); err != nil {
		t.Skip(err)
	}
	if _, err := s.storage(e); err == nil {
		t.Fatal("storage followed a link")
	}
}

func TestSurfaceScopeAdditionalRootKeepsDocumentsOnly(t *testing.T) {
	primary := t.TempDir()
	m, ref, f := surfaceHost(t, true, []string{primary}, nil)
	p := openSurfacePanel(t, m, ref)
	s, err := m.OpenEditor(t.Context(), f, "x.drawing", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close(context.Background(), "clean") })
	cfg := m.cfgProvider.(*surfaceConfig)
	cfg.setRoots(primary, t.TempDir())
	m.RefreshWorkspace(false)
	if p.Alive() || !s.Alive() || s.workspaceCurrent() {
		t.Fatal("mount change kept ambient grants or lost a file")
	}
	if _, err = s.View(t.Context(), "left"); err != nil {
		t.Fatal(err)
	}
	after := openSurfacePanel(t, m, ref)
	if len(after.workspace.mounts) != 2 {
		t.Fatal("new panel did not see attached root")
	}
	cfg.setRoots(primary)
	m.RefreshWorkspace(false)
	if p.Alive() || s.workspaceCurrent() || after.Alive() {
		t.Fatal("old grant was revived")
	}
	cfg.setRoots(t.TempDir())
	m.RefreshWorkspace(true)
	if s.Alive() || m.Registry().Panels.Entries()[0].Generation == ref.Generation {
		t.Fatal("previous project retained authority")
	}
	if _, err = m.OpenPanel(t.Context(), ref); err == nil {
		t.Fatal("stale panel handle")
	}
}

func TestPluginActionEffectDispatch(t *testing.T) {
	m, p, _ := surfaceHost(t, true, []string{t.TempDir()}, nil)
	s := openSurfacePanel(t, m, p)
	r, err := s.Event(t.Context(), gp.EventRequest{ViewID: "main", ViewVersion: 1, NodeID: "dispatch", Type: "activate"})
	if err != nil {
		t.Fatal(err)
	}
	var got gp.ActionExecuteParams
	_, err = s.RunEffectsWithHandlers(t.Context(), r.OpID, EffectHandlers{
		Action: func(_ context.Context, params gp.ActionExecuteParams) error {
			got = params
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.ActionID != "run_task" || got.Payload != "YAAS-25083" || got.DocumentURI != "gode-plugin://test/jira/YAAS-25083" {
		t.Fatalf("unexpected dispatched action: %+v", got)
	}
	v, err := s.View(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if reply := v.Root.Children[1].Props.Text; !strings.HasPrefix(reply, "ok:") {
		t.Fatalf("expected ok effect receipt, got %q", reply)
	}
}
