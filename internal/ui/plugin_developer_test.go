package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/examples/plugins/properties"
	"gode/internal/plugins"
	gp "gode/pkg/godeplugin"
)

// Optional, local-only visual evidence from the same UI as the integration
// test. All labels and document data come from ephemeral test fixtures.
func developerPreview(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	dir := os.Getenv("GODE_TEST_DEVELOPER_SCREENSHOTS")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	f, err := os.Create(filepath.Join(dir, name+".png"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, tt.Image()); err != nil {
		t.Fatal(err)
	}
}

func TestDevelopmentFormWorker(t *testing.T) {
	if os.Getenv("GODE_DEV_SESSION") != "1" {
		return
	}
	if os.Args[len(os.Args)-1] == "broken" {
		os.Exit(6)
	}
	server := gp.NewServer(os.Stdout, gp.BaseHandler{})
	if server.RegisterEditor("properties", properties.Provider{}) != nil || server.Serve(context.Background(), os.Stdin) != nil {
		os.Exit(2)
	}
	os.Exit(0)
}
func uiDevelopmentBuild(t *testing.T, dir, tag string, extra bool) *plugins.DevelopmentBuild {
	t.Helper()
	var mf gp.Manifest
	raw, err := os.ReadFile("../../examples/plugins/properties/gode-plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &mf); err != nil {
		t.Fatal(err)
	}
	mf.ID = "dev.testform"
	name := "plugin"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	mf.Runtime.Entry = map[string]string{"any": name}
	mf.Runtime.Args = []string{"-test.run=^TestDevelopmentFormWorker$", "--", tag}
	if extra {
		mf.Permissions = append(mf.Permissions, "workspace:read")
	}
	raw, _ = json.Marshal(mf)
	if err = os.WriteFile(filepath.Join(dir, plugins.ManifestFilename), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(dir, name)); os.IsNotExist(err) {
		source, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Link(source, filepath.Join(dir, name)); err != nil {
			body, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(dir, name), body, 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
	build, err := plugins.InspectDevelopment(t.Context(), dir, "dev", plugins.DesktopCapabilities(false))
	if err != nil {
		t.Fatal(err)
	}
	return build
}
func TestDeveloperWindowApprovalReloadAndFailure(t *testing.T) {
	h := newEditorHarness(t)
	h.plugins.devWatchInterval = 25 * time.Millisecond
	h.plugins.devSettleDelay = 25 * time.Millisecond
	dir := t.TempDir()
	b := uiDevelopmentBuild(t, dir, "one", false)
	h.startDeveloper(plugins.DevelopmentLaunch{Build: b, Debug: true})
	d := h.plugins.developer
	tt := ui.NewTester(h.view, 1360, 820)
	tt.Frame()
	if d == nil || !d.review || h.bottomTab != bottomDeveloper || !tt.HasText("dev.testform") {
		t.Fatal("missing approval UI", tt.Texts())
	}
	if _, ok := h.plugins.mgr.Instance("dev.testform"); ok {
		t.Fatal("unapproved launch")
	}
	developerPreview(t, tt, "trust")
	if err := tt.Click(h.tr("信任并加载", "Trust and Load")); err != nil {
		t.Fatal(err)
	}
	h.wait(t, func() bool { return !d.busy })
	if d.active == nil || d.active.Report.Digest != b.Report.Digest {
		t.Fatal(d.status)
	}
	h.chooseFileEditor(h.path, "builtin", false, "")
	tt.Frame()
	if err := tt.Click(h.tr("用开发版打开当前文件", "Open file in development editor")); err != nil {
		t.Fatal("no option to open the file after approval", err)
	}
	t1 := h.tabs[h.path]
	e := t1.surface
	if e == nil || e.plugin.PluginID != b.Report.ID {
		t.Fatal("wrong active editor")
	}
	h.wait(t, func() bool { return !e.busy })
	if !e.session.Alive() {
		t.Fatal(h.statusMsg)
	}
	if !h.blockMarketplaceChange(b.Report.ID) || h.blockMarketplaceChange("other.extension") || !e.session.Alive() {
		t.Fatal("marketplace action affected a development session")
	}
	h.openInSplit(h.path)
	h.wait(t, func() bool { return !e.busy })
	tt.Frame()
	field := e.views[0].controls.fields["field-0"]
	field.text = "unsaved-private-value"
	prior := e.session
	h.offerDevelopment(d, uiDevelopmentBuild(t, dir, "two", false), true)
	if d.busy || e.session != prior || d.pending == nil {
		t.Fatal("reloaded over pending input")
	}
	h.fileEditorEvent(t1, 0, "field-0", "change", json.RawMessage(`{"value":"unsaved-private-value"}`))
	h.wait(t, func() bool { return !e.busy })
	if !t1.modified() {
		t.Fatal("test document not dirty")
	}
	developerPreview(t, tt, "active")
	h.offerDevelopment(d, d.pending, true)
	h.wait(t, func() bool { return !d.busy })
	if e.session == prior || prior.Alive() || !t1.modified() || !e.session.Alive() || e.canUndo() || e.saved != "" {
		t.Fatal("migration failed", d.status)
	}
	for _, v := range e.views {
		if v.controls.fields["field-0"].text != "unsaved-private-value" {
			t.Fatal("split lost data")
		}
	}
	if src, _ := os.ReadFile(h.path); !bytes.Equal(src, []byte(demoSource)) {
		t.Fatal("migration wrote original")
	}
	active := e.session
	h.offerDevelopment(d, uiDevelopmentBuild(t, dir, "broken", false), true)
	h.wait(t, func() bool { return !d.busy })
	if !active.Alive() || !t1.modified() || e.session != active {
		t.Fatal("invalid generation took over")
	}
	developerPreview(t, tt, "rollback")
	h.offerDevelopment(d, uiDevelopmentBuild(t, dir, "three", true), true)
	if !d.review || d.busy || !active.Alive() {
		t.Fatal("new grants not gated")
	}
	tt.Frame()
	if tt.HasText(describePluginPermission(h.App, gp.PermissionDocumentRead)) || !tt.HasText(describePluginPermission(h.App, gp.PermissionWorkspaceRead)) {
		t.Error("permission review did not isolate newly requested access")
	}
	developerPreview(t, tt, "permission")
	h.declineDevelopment(d)
	if !active.Alive() || d.review {
		t.Fatal("rejection disrupted editor")
	}
	h.offerDevelopment(d, uiDevelopmentBuild(t, dir, "two", false), true)
	if d.busy || d.pending != nil || d.review || e.session != active {
		t.Fatal("restoring identical bytes restarted the active editor")
	}
	h.saveFileEditor(t1, "", false)
	h.wait(t, func() bool { return !e.busy })
	if src, _ := os.ReadFile(h.path); !strings.Contains(string(src), "unsaved-private-value") || t1.modified() {
		t.Fatal("old editor unable to save", h.statusMsg)
	}
	tt.Frame()
	if dump := strings.Join(d.lines(h.App), " "); strings.Contains(dump, dir) || strings.Contains(dump, "unsaved-private-value") {
		t.Fatal("developer panel leaked sensitive data")
	}
	h.stopDeveloper(d)
	h.wait(t, func() bool { return h.plugins.developer == nil })
	if active.Alive() {
		t.Fatal("stop left process active")
	}
}

func TestDevelopmentWatcherNoticesFinishedBuild(t *testing.T) {
	h := newEditorHarness(t)
	h.plugins.devWatchInterval = 25 * time.Millisecond
	h.plugins.devSettleDelay = 25 * time.Millisecond
	dir := t.TempDir()
	first := uiDevelopmentBuild(t, dir, "a", false)
	h.startDeveloper(plugins.DevelopmentLaunch{Build: first, Watch: true, Approved: first.Report.Digest})
	d := h.plugins.developer
	h.wait(t, func() bool { return !d.busy })
	if d.active == nil || d.review {
		t.Fatal(d.status)
	}
	second := uiDevelopmentBuild(t, dir, "b", false)
	h.wait(t, func() bool { return d.active != nil && d.active.Report.Digest == second.Report.Digest && !d.busy })
	if d.review {
		t.Fatal("unchanged permissions reprompted")
	}
	previous := d.generation
	if err := os.WriteFile(filepath.Join(dir, plugins.ManifestFilename), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	h.wait(t, func() bool {
		return strings.Contains(d.status, "等待完整") || strings.Contains(d.status, "Waiting for a complete")
	})
	uiDevelopmentBuild(t, dir, "b", false)
	h.wait(t, func() bool {
		return strings.Contains(d.status, "构建未变化") || strings.Contains(d.status, "Build unchanged")
	})
	if d.generation != previous || d.busy {
		t.Fatal("failed write restarted identical process")
	}
	h.stopDeveloper(d)
	h.wait(t, func() bool { return h.plugins.developer == nil })
	select {
	case <-d.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("watcher leaked")
	}
}

func TestDeveloperPreflightDoesNotFreezeOldInput(t *testing.T) {
	h := newEditorHarness(t)
	h.plugins.devWatchInterval = 25 * time.Millisecond
	h.plugins.devSettleDelay = 25 * time.Millisecond
	dir := t.TempDir()
	b := uiDevelopmentBuild(t, dir, "current", false)
	h.startDeveloper(plugins.DevelopmentLaunch{Build: b, Approved: b.Report.Digest})
	d := h.plugins.developer
	h.wait(t, func() bool { return !d.busy })
	h.chooseFileEditor(h.path, "dev.testform/properties", false, "")
	tab := h.tabs[h.path]
	e := tab.surface
	h.wait(t, func() bool { return !e.busy })
	old := e.session
	h.offerDevelopment(d, uiDevelopmentBuild(t, dir, "candidate", false), true)
	if !d.busy || e.busy || e.reloading {
		t.Fatal("old input was blocked before preflight")
	}
	e.views[0].controls.fields["field-0"].text = "started while loading"
	h.wait(t, func() bool { return !d.busy })
	if !old.Alive() || old != e.session || !e.views[0].controls.Dirty() {
		t.Fatal("draft lost during handshake")
	}
}

func TestPluginCenterShowsEditorOnlyInstallWithoutLaunchingIt(t *testing.T) {
	h := newEditorHarness(t)
	h.sidebarWidth = 280
	h.focusSidebar(sidebarPlugins)
	tt := ui.NewTester(h.view, 1320, 800)
	tt.Frame()
	if !tt.HasText(h.tr("1 个已启用", "1 enabled")) || !tt.HasText("Properties Inspector") {
		t.Fatal("editor-only plugin missing from enabled count and tools", tt.Texts())
	}
	h.navigation.query = ".properties"
	tt.Frame()
	if err := tt.Click("Properties Inspector"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText(".properties") || !tt.HasText(h.tr("打开方式", "Open With")) ||
		tt.HasText(h.tr("没有匹配的插件或功能", "No matching plugins or tools")) {
		t.Fatal("missing editor discovery guidance", tt.Texts())
	}
	if state, _ := h.peer.State(); state != plugins.StateStopped {
		t.Fatal("inspection started the editor")
	}
	h.cfg.Plugins.Disabled = map[string]bool{"example.properties": true}
	h.syncPluginConfigSnapshot()
	h.centerPage("")
	tt.Frame()
	if tt.HasText("Properties Inspector") || !tt.HasText(h.tr("0 个已启用", "0 enabled")) {
		t.Fatal("disabled editor remained in the center", tt.Texts())
	}
}
