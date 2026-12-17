package ui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/plugins"
	gp "gode/pkg/godeplugin"
)

func TestDirectInstallSetsDefaultEditorWhenCheckedAndRespectsExisting(t *testing.T) {
	a, click, wait := directInstallApp(t)
	path := a.plugins.market.DirectArchive
	writeDirectArchive(t, path, directInstallEditor, "bin")

	a.installDirectURLAsync(path, "", nil)
	wait()
	pc := a.plugins.permConfirm
	if !pc.Open || !pc.OfferDefaultEditor || !pc.SetAsDefaultEditor || !slices.Equal(pc.DefaultExtensions, []string{".demo"}) {
		t.Fatalf("expected default-editor offer on fresh install: %+v", pc)
	}
	click(a.tr("授权并安装", "Grant & Install"))
	wait()
	if got := a.cfg.Plugins.EditorDefaults[".demo"]; got != "demo.direct/main" {
		t.Fatalf("expected .demo default to be demo.direct/main, got %q (err=%s)", got, a.plugins.market.InstallErr)
	}

	// Uninstall cleans up stale default associations.
	a.clearPluginEditorDefaults("demo.direct")
	if got := a.cfg.Plugins.EditorDefaults[".demo"]; got != "" {
		t.Fatalf("expected clearPluginEditorDefaults to remove .demo, got %q", got)
	}

	// Existing explicit user default ("builtin") must not be overwritten.
	a.cfg.Plugins.EditorDefaults = map[string]string{".demo": "builtin"}
	if changed := a.applyPluginEditorDefaults("demo.direct", false); changed != 0 || a.cfg.Plugins.EditorDefaults[".demo"] != "builtin" {
		t.Fatalf("existing user default was overwritten: changed=%d val=%q", changed, a.cfg.Plugins.EditorDefaults[".demo"])
	}
}

func TestDirectInstallUncheckedDefaultLeavesDefaultsEmpty(t *testing.T) {
	a, click, wait := directInstallApp(t)
	path := a.plugins.market.DirectArchive
	writeDirectArchive(t, path, directInstallEditor, "bin")

	a.installDirectURLAsync(path, "", nil)
	wait()
	if !a.plugins.permConfirm.Open || !a.plugins.permConfirm.SetAsDefaultEditor {
		t.Fatalf("unexpected permConfirm state: %+v", a.plugins.permConfirm)
	}
	a.plugins.permConfirm.SetAsDefaultEditor = false
	click(a.tr("授权并安装", "Grant & Install"))
	wait()
	if got := a.cfg.Plugins.EditorDefaults[".demo"]; got != "" {
		t.Fatalf("unchecked default should not associate .demo, got %q", got)
	}
}

func TestMarketplaceInstallOffersDefaultEditorAndAppliesOnInstall(t *testing.T) {
	a, click, wait := directInstallApp(t)
	archive := a.plugins.market.DirectArchive
	digest := writeDirectArchive(t, archive, directInstallEditor, "bin")

	entry := plugins.MarketplaceEntry{
		RegistryID: "official",
		Plugin: plugins.RegistryPlugin{
			ID:       "demo.direct",
			Name:     "Direct",
			Category: "editor",
		},
		LatestVersion: &plugins.RegistryVersion{
			Version:     "1.2.3",
			Permissions: []string{"document:read", "document:write"},
			CapabilityProfile: &gp.CapabilityProfile{
				Providers: []gp.ProviderRequirement{
					{ID: "main", Point: "editor", Alternatives: [][]string{{gp.CapabilityEditor, gp.CapabilitySurface, gp.CapabilityNative}}},
				},
			},
			Artifacts: map[string]plugins.RegistryArtifact{
				"any": {URL: archive, SHA256: digest},
			},
		},
	}
	a.requestInstallMarketplaceEntry(entry, false)
	pc := a.plugins.permConfirm
	if !pc.Open || !pc.OfferDefaultEditor || !pc.SetAsDefaultEditor {
		t.Fatalf("expected marketplace install to offer default editor: %+v", pc)
	}
	click(a.tr("授权并安装", "Grant & Install"))
	wait()
	if got := a.cfg.Plugins.EditorDefaults[".demo"]; got != "demo.direct/main" {
		t.Fatalf("marketplace install did not set default editor: got %q (err=%s)", got, a.plugins.market.InstallErr)
	}
}

func TestBuiltInCSVPreviewQuickSwitchToPluginEditorAndSetDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	a, ws := newMediaTestApp(t, map[string][]byte{
		"sample.csv": []byte("a,b\n1,2\n"),
	})
	a.closePlugins()
	a.cfgPath = filepath.Join(t.TempDir(), "settings.json")
	events := make(chan func(), 256)
	a.testPostUIHook = func(fn func()) { events <- fn }

	base := t.TempDir()
	dir := filepath.Join(base, "example.csv")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	const csvManifest = `{
		"id":"example.csv","name":"SheetPro","version":"1.0.0","engines":{"protocol":1},
		"runtime":{"kind":"stdio-rpc","entry":{"any":"bin/sheet.exe"}},
		"permissions":["document:read","document:write"],
		"contributes":{"editors":[{"id":"delimited","title":"分隔文本表格","extensions":[".csv"],
			"source":"text","access":"edit","renderers":[{"kind":"native"}]}]}
	}`
	if err := os.WriteFile(filepath.Join(dir, plugins.ManifestFilename), []byte(csvManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "sheet.exe"), []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := plugins.NewManager(plugins.ManagerOptions{
		UserPluginsDir:   t.TempDir(),
		DevDirs:          []string{base},
		AssetCacheDir:    t.TempDir(),
		HostCapabilities: plugins.NativeEditorCapabilities(),
		ConfigProvider:   appPluginConfigProvider{st: &a.plugins},
		ExtensionGrants:  func(_ string, _ plugins.PluginSource, mf gp.Manifest) ([]string, bool) { return mf.Permissions, true },
	})
	a.plugins.mgr = m
	t.Cleanup(func() { a.releaseFileEditors(""); a.closePlugins() })

	inst, ok := m.Instance("example.csv")
	if !ok {
		t.Fatalf("csv plugin not loaded: %+v", m.Registry().Diagnostics())
	}
	inst.SetTestCommand(os.Args[0], []string{"-test.run=^TestHelperPropertiesEditor$"}, []string{"GODE_TEST_PROPERTIES_EDITOR=1"})

	csvPath := filepath.Join(ws, "sample.csv")
	a.openFileTab(csvPath)
	tab := a.tabs[csvPath]
	if tab == nil || tab.surface != nil {
		t.Fatalf("expected csv to open in built-in preview first")
	}

	tt := ui.NewTester(func(c *ui.Context) {
		p := a.activePalette(c)
		ui.Column(c).Fill().Children(func() {
			if tab.surface != nil {
				a.fileEditorToolbar(c, p, tab, 0)
			} else {
				a.csvPreviewPane(c, p, tab)
			}
		})
	}, 1100, 600)
	tt.Frame()

	switchLabel := a.tr("用 SheetPro 编辑", "Edit with SheetPro")
	if !tt.HasText(switchLabel) {
		t.Fatalf("expected built-in CSV preview to display quick switch button %q, got %v", switchLabel, tt.Texts())
	}
	if err := tt.Click(switchLabel); err != nil {
		t.Fatalf("click quick switch button: %v", err)
	}
	if tab.surface == nil || tab.surface.plugin.QualifiedID() != "example.csv/delimited" {
		t.Fatalf("clicking quick switch did not activate plugin editor: surface=%v status=%s", tab.surface, a.statusMsg)
	}
	// Mark session ready to test the "Set as Default" button in fileEditorToolbar.
	a.setPluginEditorDefault("example.csv", inst.Manifest.Contributes.Editors[0], true)
	if got := a.cfg.Plugins.EditorDefaults[".csv"]; got != "example.csv/delimited" {
		t.Fatalf("expected .csv default to be set, got %q", got)
	}
	allDef, anyDef := a.pluginEditorDefaultState("example.csv", inst.Manifest.Contributes.Editors[0])
	if !allDef || !anyDef {
		t.Fatalf("expected pluginEditorDefaultState to report default, got all=%v any=%v", allDef, anyDef)
	}
	a.setPluginEditorDefault("example.csv", inst.Manifest.Contributes.Editors[0], false)
	if got := a.cfg.Plugins.EditorDefaults[".csv"]; got != "" {
		t.Fatalf("expected .csv default to be cleared, got %q", got)
	}
}

func TestMarketplaceDiscoverEditorCategoryAndHideConfigureWithoutSchema(t *testing.T) {
	a, _, _ := directInstallApp(t)
	archive := a.plugins.market.DirectArchive
	digest := writeDirectArchive(t, archive, directInstallEditor, "bin")
	if _, err := a.plugins.installer.InstallFromURL(t.Context(), archive, digest, "", []string{"document:read", "document:write"}, nil); err != nil {
		t.Fatal(err)
	}

	const cfgPluginManifest = `{
		"id":"demo.configurable","name":"Configurable","version":"1.0.0","engines":{"protocol":1},
		"runtime":{"kind":"declarative"},
		"contributes":{"settingsSchema":[{"key":"endpoint","label":"Endpoint","type":"string"}]}
	}`
	cfgArchive := filepath.Join(t.TempDir(), "cfg.zip")
	cfgDigest := writeDirectArchive(t, cfgArchive, cfgPluginManifest, "noop")
	if _, err := a.plugins.installer.InstallFromURL(t.Context(), cfgArchive, cfgDigest, "", nil, nil); err != nil {
		t.Fatal(err)
	}

	a.plugins.market.LoadedOnce = true
	a.plugins.market.Entries = []plugins.MarketplaceEntry{
		{
			RegistryID: "official", RegistryName: "Official", Installed: true, InstalledVersion: "1.2.3",
			Plugin:        plugins.RegistryPlugin{ID: "demo.direct", Name: "SheetEditor", Category: "editor", Latest: "1.2.3"},
			LatestVersion: &plugins.RegistryVersion{Version: "1.2.3"},
		},
		{
			RegistryID: "official", RegistryName: "Official", Installed: true, InstalledVersion: "1.0.0",
			Plugin:        plugins.RegistryPlugin{ID: "demo.configurable", Name: "Configurable", Category: "collaboration", Latest: "1.0.0"},
			LatestVersion: &plugins.RegistryVersion{Version: "1.0.0"},
		},
	}

	tt := ui.NewTester(func(c *ui.Context) {
		p := a.activePalette(c)
		ui.Column(c).Fill().Children(func() { a.settingsPluginsDiscoverTab(c, p) })
	}, 900, 700)
	tt.Frame()

	// Click "编辑器" category filter -> only editor plugin remains visible.
	editorCat := a.tr("编辑器", "Editors")
	if !tt.HasText(editorCat) {
		t.Fatalf("missing editor category filter %q in %v", editorCat, tt.Texts())
	}
	if err := tt.Click(editorCat); err != nil {
		t.Fatalf("click editor category: %v", err)
	}
	tt.Frame()
	if !tt.HasText("SheetEditor") || tt.HasText("Configurable") {
		t.Fatalf("editor category filter did not isolate editor plugins: %v", tt.Texts())
	}
	// SheetEditor has no ConfigSchema -> Configure button must be hidden.
	cfgLabel := a.tr("配置", "Configure")
	if tt.HasText(cfgLabel) {
		t.Fatalf("expected Configure button to be hidden for plugin without configSchema: %v", tt.Texts())
	}

	// Switch back to All and select Configurable -> Configure button must appear.
	if err := tt.Click(a.tr("全部", "All")); err != nil {
		t.Fatalf("click All category: %v", err)
	}
	a.plugins.market.SelectedID = "demo.configurable"
	tt.Frame()
	if !tt.HasText(cfgLabel) {
		t.Fatalf("expected Configure button for plugin with configSchema: %v", tt.Texts())
	}
}

func TestMarketplaceCompatibilityReportDetails(t *testing.T) {
	a, _, _ := directInstallApp(t)
	mgr := plugins.NewManager(plugins.ManagerOptions{
		UserPluginsDir:   t.TempDir(),
		AssetCacheDir:    t.TempDir(),
		HostCapabilities: plugins.NativeEditorCapabilities(),
		ConfigProvider:   appPluginConfigProvider{st: &a.plugins},
	})
	t.Cleanup(mgr.Close)

	// 1. Version mismatch
	rep := mgr.CompatibilityReport(plugins.RegistryVersion{
		Version:         "1.0.0",
		ProtocolVersion: 1,
		MinGodeVersion:  ">=99.0.0",
		Artifacts:       map[string]plugins.RegistryArtifact{"any": {URL: "https://example.invalid/a.zip"}},
	})
	msg := a.formatCompatibilityMessage(rep)
	if rep.Status != "unsupported" || !rep.VersionMismatch || !strings.Contains(msg, ">=99.0.0") {
		t.Fatalf("expected version mismatch detail, got rep=%+v msg=%q", rep, msg)
	}

	// 2. Protocol mismatch
	rep = mgr.CompatibilityReport(plugins.RegistryVersion{
		Version:         "1.0.0",
		ProtocolVersion: 99,
		Artifacts:       map[string]plugins.RegistryArtifact{"any": {URL: "https://example.invalid/a.zip"}},
	})
	msg = a.formatCompatibilityMessage(rep)
	if rep.Status != "unsupported" || !rep.ProtocolMismatch || !strings.Contains(msg, "v99") {
		t.Fatalf("expected protocol mismatch detail, got rep=%+v msg=%q", rep, msg)
	}

	// 3. Missing platform artifact
	rep = mgr.CompatibilityReport(plugins.RegistryVersion{
		Version:         "1.0.0",
		ProtocolVersion: 1,
		Artifacts:       map[string]plugins.RegistryArtifact{"plan9-mips": {URL: "https://example.invalid/a.zip"}},
	})
	msg = a.formatCompatibilityMessage(rep)
	if rep.Status != "unsupported" || !rep.MissingPlatform || !strings.Contains(msg, rep.Platform) {
		t.Fatalf("expected missing platform detail, got rep=%+v msg=%q", rep, msg)
	}

	// 4. Missing host capability (ui.webview/1 not in NativeEditorCapabilities)
	rep = mgr.CompatibilityReport(plugins.RegistryVersion{
		Version:         "1.0.0",
		ProtocolVersion: 1,
		Artifacts:       map[string]plugins.RegistryArtifact{"any": {URL: "https://example.invalid/a.zip"}},
		CapabilityProfile: &gp.CapabilityProfile{
			Providers: []gp.ProviderRequirement{
				{ID: "canvas", Point: "editor", Alternatives: [][]string{{gp.CapabilityEditor, gp.CapabilitySurface, gp.CapabilityWebView}}},
			},
		},
	})
	msg = a.formatCompatibilityMessage(rep)
	if rep.Status != "unsupported" || !slices.Contains(rep.MissingCapabilities, gp.CapabilityWebView) || !strings.Contains(msg, gp.CapabilityWebView) {
		t.Fatalf("expected missing capability detail, got rep=%+v msg=%q", rep, msg)
	}
}

func TestStartupPluginUpdateCheckDetectsUpdatesAndIgnoresIncompatible(t *testing.T) {
	a, _, _ := directInstallApp(t)
	a.plugins.registry = plugins.NewRegistryClient(t.TempDir())
	archive := a.plugins.market.DirectArchive
	digest := writeDirectArchive(t, archive, directInstallEditor, "bin")
	if _, err := a.plugins.installer.InstallFromURL(t.Context(), archive, digest, "", []string{"document:read", "document:write"}, nil); err != nil {
		t.Fatal(err)
	}

	idxPath := filepath.Join(t.TempDir(), "index.json")
	idx := plugins.RegistryIndex{
		SchemaVersion: 1,
		Plugins: []plugins.RegistryPlugin{
			{
				ID: "demo.direct", Name: "Direct", Category: "editor", Latest: "1.3.0",
				Versions: []plugins.RegistryVersion{
					{
						Version:         "1.3.0",
						ProtocolVersion: 1,
						Permissions:     []string{"document:read", "document:write"},
						Artifacts:       map[string]plugins.RegistryArtifact{"any": {URL: archive, SHA256: digest}},
					},
				},
			},
		},
	}
	raw, err := json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idxPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	a.cfg.Plugins.Registries = []config.PluginRegistryConfig{
		{ID: "local", Name: "Local", URL: idxPath, Enabled: true},
	}
	a.checkPluginUpdatesOnStartupAsync()
	if !a.plugins.market.StartupChecked || !a.plugins.market.LoadedOnce || !a.plugins.market.StartupNotified {
		t.Fatalf("startup check did not complete/notify: checked=%v loaded=%v notified=%v",
			a.plugins.market.StartupChecked, a.plugins.market.LoadedOnce, a.plugins.market.StartupNotified)
	}
	if got := a.pluginUpdateCount(); got != 1 {
		t.Fatalf("expected 1 updatable plugin, got %d", got)
	}

	// Incompatible updates (e.g. protocol v99) should not be counted as actionable updates.
	a.plugins.market.Entries[0].LatestVersion.ProtocolVersion = 99
	if got := a.pluginUpdateCount(); got != 0 {
		t.Fatalf("expected incompatible update to be excluded from count, got %d", got)
	}
}
