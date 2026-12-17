package ui

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/plugins"
)

const directInstallEditor = `{
	"id":"demo.direct","name":"Direct","version":"1.2.3","engines":{"protocol":1},
	"runtime":{"kind":"stdio-rpc","entry":{"any":"program"}},
	"permissions":["document:read","document:write"],
	"contributes":{"editors":[{"id":"main","title":"Editor","extensions":[".demo"],
		"source":"text","access":"edit","renderers":[{"kind":"native"}]}]}
}`

func writeDirectArchive(t *testing.T, path, manifest, program string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, file := range []struct{ name, data string }{{plugins.ManifestFilename, manifest}, {"program", program}} {
		f, err := zw.Create(file.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(file.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
}

func directInstallApp(t *testing.T) (*App, func(string), func()) {
	t.Helper()
	dir := t.TempDir()
	mgr := plugins.NewManager(plugins.ManagerOptions{
		UserPluginsDir:   dir,
		AssetCacheDir:    t.TempDir(),
		HostCapabilities: plugins.DesktopCapabilities(false),
	})
	t.Cleanup(mgr.Close)
	events := make(chan func(), 32)
	a := &App{
		cfgPath:        filepath.Join(t.TempDir(), "settings.json"),
		testPostUIHook: func(fn func()) { events <- fn },
	}
	a.plugins.mgr = mgr
	a.plugins.installer = plugins.NewInstaller(dir, mgr)
	a.openSettings("plugins")
	a.plugins.market.SubTab = "registries"
	a.plugins.market.DirectArchive = filepath.Join(t.TempDir(), "direct.zip")
	tt := ui.NewTester(func(c *ui.Context) {
		p := a.activePalette(c)
		ui.Column(c).Fill().Children(func() { a.settingsPluginsRegistriesTab(c, p) })
		a.pluginPermConfirmModal(c, p)
	}, 800, 950)
	click := func(label string) {
		t.Helper()
		tt.Frame()
		if err := tt.Click(label); err != nil {
			t.Fatalf("click %q: %v (%v)", label, err, tt.Texts())
		}
	}
	wait := func() {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for a.plugins.market.Installing {
			select {
			case f := <-events:
				f()
			case <-timeout:
				t.Fatal("direct install timed out")
			}
		}
	}
	return a, click, wait
}

func TestDirectInstallReviewCancelAndApprove(t *testing.T) {
	a, click, wait := directInstallApp(t)
	path := a.plugins.market.DirectArchive
	legacy := `{"id":"demo.direct","name":"Legacy","version":"1.0.0","runtime":{"kind":"declarative"}}`
	writeDirectArchive(t, path, legacy, "old")
	trust := func() {
		t.Helper()
		click(a.tr("校验并安装", "Verify & Install"))
		click(a.tr("授权并安装", "Grant & Install"))
		wait()
	}
	trust()
	old, ok := a.plugins.mgr.Instance("demo.direct")
	if !ok || old.Manifest.Version != "1.0.0" || a.plugins.permConfirm.Open {
		t.Fatal("legacy direct install changed")
	}
	a.plugins.market.DirectArchive = path
	digest := writeDirectArchive(t, path, directInstallEditor, "new")
	trust()
	pc := a.plugins.permConfirm
	if !pc.Open || !strings.Contains(pc.Title, "demo.direct") || !strings.Contains(pc.Title, "1.2.3") ||
		!strings.Contains(pc.Subtitle, digest) || !slices.Equal(pc.Permissions, []string{"document:read", "document:write"}) {
		t.Fatalf("missing package review: %+v, %s", pc, a.plugins.market.InstallErr)
	}
	click(a.tr("取消", "Cancel"))
	pc.OnConfirm()
	if current, _ := a.plugins.mgr.Instance("demo.direct"); current != old || a.plugins.market.Installing || a.plugins.permConfirm.Open {
		t.Fatal("cancel did not discard approval")
	}
	trust()
	pc.OnConfirm()
	if a.plugins.market.Installing {
		t.Fatal("cancelled callback approved a new request")
	}
	click(a.tr("授权并安装", "Grant & Install"))
	wait()
	records := a.plugins.installer.LoadInstalled().Plugins
	if len(records) != 1 || records[0].SHA256 != digest || !records[0].ExtensionsApproved || !slices.Equal(records[0].GrantedPermissions, pc.Permissions) {
		t.Fatalf("approval not applied: %+v, %s", records, a.plugins.market.InstallErr)
	}
}

func TestDirectInstallPinsReviewedPackage(t *testing.T) {
	a, click, wait := directInstallApp(t)
	path := a.plugins.market.DirectArchive
	writeDirectArchive(t, path, directInstallEditor, "first")
	a.installDirectURLAsync(path, "", nil)
	wait()
	if !a.plugins.permConfirm.Open {
		t.Fatal("no permission review")
	}
	writeDirectArchive(t, path, directInstallEditor, "replaced")
	click(a.tr("授权并安装", "Grant & Install"))
	wait()
	if !strings.Contains(a.plugins.market.InstallErr, "SHA-256") || len(a.plugins.installer.LoadInstalled().Plugins) != 0 {
		t.Fatalf("accepted changed archive: %s", a.plugins.market.InstallErr)
	}
}

func TestDirectInstallApprovesPanelWithoutPermissions(t *testing.T) {
	const panel = `{
		"id":"demo.panel","name":"Panel","version":"1.0.0","engines":{"protocol":1},
		"runtime":{"kind":"stdio-rpc","entry":{"any":"program"}},
		"contributes":{"panels":[{"id":"tools","title":"Tools","location":"tab","renderers":[{"kind":"native"}]}]}
	}`
	a, click, wait := directInstallApp(t)
	path := a.plugins.market.DirectArchive
	writeDirectArchive(t, path, panel, "panel")
	a.installDirectURLAsync(path, "", nil)
	wait()
	if !a.plugins.permConfirm.Open || len(a.plugins.permConfirm.Permissions) != 0 {
		t.Fatal("missing explicit no-permissions confirmation")
	}
	click(a.tr("授权并安装", "Grant & Install"))
	wait()
	records := a.plugins.installer.LoadInstalled().Plugins
	if len(records) != 1 || !records[0].ExtensionsApproved || len(records[0].GrantedPermissions) != 0 || a.plugins.permConfirm.Open {
		t.Fatalf("empty approval lost: %+v, %s", records, a.plugins.market.InstallErr)
	}
}

func TestDirectInstallDiscardsStaleReview(t *testing.T) {
	a, click, wait := directInstallApp(t)
	path := a.plugins.market.DirectArchive
	writeDirectArchive(t, path, directInstallEditor, "candidate")
	a.installDirectURLAsync(path, "", nil)
	// Replace the catalog before the verified metadata reaches the UI.
	a.plugins.mgr.Reload()
	wait()
	if a.plugins.permConfirm.Open {
		t.Fatal("presented stale review after reload")
	}
	a.installDirectURLAsync(path, "", nil)
	wait()
	if !a.plugins.permConfirm.Open {
		t.Fatal("missing fresh review")
	}
	a.plugins.market.DirectArchive = filepath.Join(t.TempDir(), "other.zip")
	click(a.tr("授权并安装", "Grant & Install"))
	if a.plugins.market.Installing || len(a.plugins.installer.LoadInstalled().Plugins) != 0 {
		t.Fatal("granted permissions after the archive input changed")
	}
}

func TestPluginSettingsShowsRejectedManifestAndRegisteredEditor(t *testing.T) {
	// Load a provider with no usable executable code. Inspection must be static.
	dir := t.TempDir()
	bad := filepath.Join(dir, "broken")
	good := filepath.Join(dir, "valid")
	for _, d := range []string{bad, good} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "program"), []byte("placeholder"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write := func(d, manifest string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(d, plugins.ManifestFilename), []byte(manifest), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(good, directInstallEditor)
	write(bad, strings.ReplaceAll(directInstallEditor, ".demo", "*.demo"))
	a := &App{}
	a.plugins.mgr = plugins.NewManager(plugins.ManagerOptions{UserPluginsDir: t.TempDir(), DevDirs: []string{dir}, AssetCacheDir: t.TempDir()})
	t.Cleanup(a.plugins.mgr.Close)
	tt := ui.NewTester(func(c *ui.Context) {
		p := a.activePalette(c)
		ui.Column(c).Fill().Children(func() { a.settingsPluginsInstalledTab(c, p) })
	}, 850, 850)
	tt.Frame()
	if !tt.HasText("broken") || !tt.HasText("editors[0].extensions") || !tt.HasText(".demo") {
		t.Fatalf("missing manifest diagnostic or registered file type: %v", tt.Texts())
	}
	write(bad, strings.ReplaceAll(directInstallEditor, "demo.direct", "demo.fixed"))
	a.plugins.mgr.Reload()
	tt.Frame()
	if tt.HasText("editors[0].extensions") || !tt.HasText("demo.fixed") {
		t.Fatalf("stale diagnostics: %v", tt.Texts())
	}
	for _, s := range a.plugins.mgr.List() {
		if s.State != plugins.StateStopped {
			t.Fatal("settings started a process")
		}
	}
}

func TestMarketplaceUpgradeRechecksMissingGrantsAndIgnoresCanceledClick(t *testing.T) {
	a, click, _ := directInstallApp(t)
	archive := a.plugins.market.DirectArchive
	hash := writeDirectArchive(t, archive, directInstallEditor, "test")
	_, err := a.plugins.installer.InstallFromURL(t.Context(), archive, hash, "", []string{"document:read", "document:write"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := a.plugins.mgr.Instance("demo.direct")
	entry := plugins.MarketplaceEntry{Plugin: plugins.RegistryPlugin{ID: "demo.direct", Name: "Test"}, Installed: true, UpdateAvailable: true, LatestVersion: &plugins.RegistryVersion{Version: "1.3.0", Permissions: []string{"document:read", "workspace:read"}, Artifacts: map[string]plugins.RegistryArtifact{"any": {URL: archive, SHA256: hash}}}}
	a.requestInstallMarketplaceEntry(entry, true)
	pc := a.plugins.permConfirm
	if !pc.Open || !slices.Equal(pc.Permissions, []string{"workspace:read"}) || !strings.Contains(pc.Subtitle, hash) {
		t.Fatalf("wrong approval %#v", pc)
	}
	click(a.tr("取消", "Cancel"))
	pc.OnConfirm()
	if current, _ := a.plugins.mgr.Instance("demo.direct"); current != old || a.plugins.market.Installing {
		t.Fatal("cancellation changed installed version")
	}
}

func TestDirectUpgradeReviewsOnlyNewAccessAndKeepsExistingGrants(t *testing.T) {
	a, click, wait := directInstallApp(t)
	path := a.plugins.market.DirectArchive
	initial := []string{"document:read", "document:write"}
	hash := writeDirectArchive(t, path, directInstallEditor, "one")
	if _, err := a.plugins.installer.InstallFromURL(t.Context(), path, hash, "", initial, nil); err != nil {
		t.Fatal(err)
	}
	next := strings.Replace(strings.Replace(directInstallEditor, "1.2.3", "1.3.0", 1), `"document:write"`, `"document:write","workspace:read"`, 1)
	hash = writeDirectArchive(t, path, next, "two")
	start := func() {
		a.installDirectURLAsync(path, hash, nil)
		wait()
		pc := a.plugins.permConfirm
		if !pc.Open || !pc.IsUpgrade || !slices.Equal(pc.Permissions, []string{"workspace:read"}) || !strings.Contains(pc.Subtitle, hash) {
			t.Fatalf("wrong direct upgrade review %+v", pc)
		}
	}
	start()
	click(a.tr("取消", "Cancel"))
	if current := a.plugins.installer.LoadInstalled().Plugins[0]; current.Version != "1.2.3" || !slices.Equal(current.GrantedPermissions, initial) {
		t.Fatal("rejection changed grants", current)
	}
	start()
	click(a.tr("授权并安装", "Grant & Install"))
	wait()
	if current := a.plugins.installer.LoadInstalled().Plugins[0]; current.Version != "1.3.0" || !slices.Equal(current.GrantedPermissions, append(initial, "workspace:read")) {
		t.Fatal("upgrade lost existing grants", current, a.plugins.market.InstallErr)
	}
}
