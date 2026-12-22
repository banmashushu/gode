package ui

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/deps"
	"gode/internal/theme"
)

func createTestZipArchive(t *testing.T, zipPath string, entries map[string]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(zipPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("Create zip: %v", err)
	}
	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			_ = zw.Close()
			_ = f.Close()
			t.Fatalf("zip Create(%q): %v", name, err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			_ = zw.Close()
			_ = f.Close()
			t.Fatalf("zip Write(%q): %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		t.Fatalf("zip Close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("file Close: %v", err)
	}
}

type fakeM3DepsProvider struct {
	id         string
	manifest   string
	ranCh      chan string
	syncErr    error
	onRunWrite string
}

func (f *fakeM3DepsProvider) ID() string          { return f.id }
func (f *fakeM3DepsProvider) DisplayName() string { return "Fake " + f.id }
func (f *fakeM3DepsProvider) Detect(root string) ([]deps.ModuleDescriptor, bool) {
	manifestPath := filepath.Join(root, f.manifest)
	if _, err := os.Stat(manifestPath); err != nil {
		return nil, false
	}
	return []deps.ModuleDescriptor{{
		ProviderID:   f.id,
		DisplayName:  f.DisplayName(),
		Name:         "example.com/demo",
		RootDir:      root,
		ManifestPath: manifestPath,
	}}, true
}
func (f *fakeM3DepsProvider) LoadGraph(_ context.Context, mod deps.ModuleDescriptor) (*deps.DependencyGraph, error) {
	return &deps.DependencyGraph{ProviderID: f.id, Module: mod}, nil
}
func (f *fakeM3DepsProvider) ExternalLibraries(_ context.Context, _ deps.ModuleDescriptor) ([]deps.ExternalLibRoot, error) {
	return nil, nil
}
func (f *fakeM3DepsProvider) Actions(_ deps.ModuleDescriptor) []deps.BuildAction {
	return []deps.BuildAction{{ID: "tidy", Label: "Sync", Group: "sync", NeedsLSPReload: true}}
}
func (f *fakeM3DepsProvider) RunAction(_ context.Context, mod deps.ModuleDescriptor, actionID string, _ deps.ActionOpts, out io.Writer) error {
	if f.onRunWrite != "" && mod.ManifestPath != "" {
		_ = os.WriteFile(mod.ManifestPath, []byte(f.onRunWrite), 0o644)
	}
	if out != nil {
		_, _ = io.WriteString(out, "synced:"+actionID+"\n")
	}
	if f.ranCh != nil {
		select {
		case f.ranCh <- actionID:
		default:
		}
	}
	return f.syncErr
}
func (f *fakeM3DepsProvider) CheckUpdates(_ context.Context, _ deps.ModuleDescriptor) ([]deps.OutdatedDep, error) {
	return nil, nil
}

func TestEditorM3ExternalDiskReadOnlyBannerAndProtection(t *testing.T) {
	t.Parallel()
	p := theme.Resolve(theme.Dark, true)
	app, ws := newEditorM1TestApp(t, map[string]string{
		"go.mod":  "module example.com/demo\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})

	// Create an external library file completely outside the mounted workspace root.
	extDir := t.TempDir()
	extPath := filepath.Join(extDir, "pkg_ext.go")
	if err := os.WriteFile(extPath, []byte("package ext\n\nfunc Exported() int { return 42 }\n"), 0o644); err != nil {
		t.Fatalf("WriteFile ext: %v", err)
	}

	// Normal workspace file must remain editable without read-only banner.
	app.openFileTab(filepath.Join(ws, "main.go"))
	mainTab := app.currentTab()
	if mainTab == nil {
		t.Fatal("expected workspace tab")
	}
	tt := ui.NewTester(func(c *ui.Context) {
		app.editorIslandCard(c, p, app.currentTab())
	}, 1100, 620)
	tt.Frame()
	if mainTab.editor.ReadOnly {
		t.Fatal("workspace file must not have st.ReadOnly == true")
	}
	if tt.HasText("外部依赖（只读）") {
		t.Fatalf("workspace file must not render read-only banner, texts=%v", tt.Texts())
	}

	// Open the external disk file and verify read-only protection + banner + tab badge.
	app.openFileTab(extPath)
	extTab := app.currentTab()
	if extTab == nil {
		t.Fatal("expected external tab")
	}
	if !extTab.doc.ExternalReadOnly {
		t.Fatalf("expected extTab.doc.ExternalReadOnly == true for %s", extPath)
	}
	tt.Frame()

	if !extTab.editor.ReadOnly {
		t.Fatal("expected st.ReadOnly == true for external disk file")
	}
	if !tt.HasText("外部依赖（只读）") || !tt.HasText("🔒 外部依赖（只读）") {
		t.Fatalf("expected external read-only banner, texts=%v", tt.Texts())
	}
	if !tt.HasText(extTab.doc.AbsPath) {
		t.Fatalf("expected external disk path %q in banner, texts=%v", extTab.doc.AbsPath, tt.Texts())
	}
	if !tt.HasText("在访达中显示") {
		t.Fatalf("expected Reveal in Finder button for external disk file, texts=%v", tt.Texts())
	}
	if !tt.HasText("pkg_ext.go") || !tt.HasText("🔒") {
		t.Fatalf("expected tab pill with filename and lock badge, texts=%v", tt.Texts())
	}
	if got := tabTooltipPath(extTab.doc, extTab.doc.AbsPath); !strings.HasSuffix(got, "(外部依赖只读)") {
		t.Fatalf("expected external tooltip suffix, got %q", got)
	}

	// Also verify splitEditorPane enforces st.ReadOnly and renders the banner.
	app.openInSplit(extPath)
	tt.Frame()
	if app.splitEditor == nil || !app.splitEditor.ReadOnly {
		t.Fatal("expected splitEditor.ReadOnly == true for external disk file")
	}
}

func TestEditorM3ZipURIReadOnlyBannerAndTabBadge(t *testing.T) {
	t.Parallel()
	p := theme.Resolve(theme.Dark, true)
	app, _ := newEditorM1TestApp(t, map[string]string{
		"go.mod": "module example.com/demo\n\ngo 1.24\n",
	})

	jarPath := filepath.Join(t.TempDir(), "demo-sources.jar")
	const innerPath = "com/example/App.java"
	createTestZipArchive(t, jarPath, map[string]string{
		innerPath: "package com.example;\n\npublic class App {\n    public static void main(String[] args) {}\n}\n",
	})

	zipURI := deps.FormatZipURI(jarPath, innerPath)
	app.openFileTab(zipURI)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected zip tab to open")
	}
	if !tab.doc.ExternalReadOnly {
		t.Fatal("expected zip document ExternalReadOnly == true")
	}

	if got, want := tabDisplayTitle(tab.doc, tab.doc.AbsPath), "App.java"; got != want {
		t.Fatalf("tabDisplayTitle = %q, want %q", got, want)
	}
	if got, want := tabTooltipPath(tab.doc, tab.doc.AbsPath), "demo-sources.jar!/com/example/App.java (只读)"; got != want {
		t.Fatalf("tabTooltipPath = %q, want %q", got, want)
	}

	tt := ui.NewTester(func(c *ui.Context) {
		app.editorIslandCard(c, p, app.currentTab())
	}, 1100, 620)
	tt.Frame()

	if !tab.editor.ReadOnly {
		t.Fatal("expected st.ReadOnly == true for zip:// file")
	}
	if !tt.HasText("App.java") {
		t.Fatalf("expected tab title App.java, texts=%v", tt.Texts())
	}
	if tt.HasText("zip://") {
		t.Fatalf("must not display raw zip:// URI in tab or banner, texts=%v", tt.Texts())
	}
	if !tt.HasText("外部依赖（只读）") {
		t.Fatalf("expected external read-only banner for zip file, texts=%v", tt.Texts())
	}
	if !tt.HasText("demo-sources.jar!/com/example/App.java") {
		t.Fatalf("expected archive source description in banner, texts=%v", tt.Texts())
	}
	if tt.HasText("在访达中显示") {
		t.Fatalf("zip:// virtual file must not display Reveal in Finder button, texts=%v", tt.Texts())
	}
}

func TestEditorM3ManifestDirtySyncBannerAndDismiss(t *testing.T) {
	t.Parallel()
	p := theme.Resolve(theme.Dark, true)
	app, ws := newEditorM1TestApp(t, map[string]string{
		"go.mod":  "module example.com/demo\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})

	goModPath := filepath.Join(ws, "go.mod")
	mainPath := filepath.Join(ws, "main.go")

	// Non-manifest files must not be marked dirty.
	app.markManifestDirtyIfApplicable(mainPath)
	if app.manifestDirtyPaths[mainPath] {
		t.Fatalf("non-manifest %s must not be marked dirty", mainPath)
	}

	// Marking go.mod dirty must show the accent manifest sync banner.
	app.markManifestDirtyIfApplicable(goModPath)
	if !app.manifestDirtyPaths[goModPath] {
		t.Fatalf("expected %s marked dirty", goModPath)
	}

	app.openFileTab(goModPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected go.mod tab")
	}

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.editorPane(c, p, tab)
		})
	}, 1100, 620)
	tt.Frame()

	if !tt.HasText("依赖清单已变更") || !tt.HasText("依赖清单已变更 (go.mod)") {
		t.Fatalf("expected manifest change banner for go.mod, texts=%v", tt.Texts())
	}
	if !tt.HasText("同步 / Reload") || !tt.HasText("忽略") {
		t.Fatalf("expected Sync / Reload and Dismiss buttons, texts=%v", tt.Texts())
	}

	// Clicking "忽略" must cleanly dismiss the banner and clear dirty tracking.
	if err := tt.Click("忽略"); err != nil {
		t.Fatalf("Click 忽略: %v (texts=%v)", err, tt.Texts())
	}
	tt.Frame()

	if app.manifestDirtyPaths[goModPath] {
		t.Fatal("expected go.mod removed from manifestDirtyPaths after clicking 忽略")
	}
	if tt.HasText("依赖清单已变更") {
		t.Fatalf("expected manifest sync banner dismissed after clicking 忽略, texts=%v", tt.Texts())
	}

	// Re-mark dirty and verify clicking "同步 / Reload" triggers DepsSync via a fake provider.
	ranCh := make(chan string, 1)
	app.eng.RegisterDepsProvider(&fakeM3DepsProvider{
		id:       "go",
		manifest: "go.mod",
		ranCh:    ranCh,
	})
	app.markManifestDirtyIfApplicable(goModPath)
	tt.Frame()
	if !tt.HasText("同步 / Reload") {
		t.Fatalf("expected manifest sync banner re-shown, texts=%v", tt.Texts())
	}
	if err := tt.Click("同步 / Reload"); err != nil {
		t.Fatalf("Click 同步 / Reload: %v (texts=%v)", err, tt.Texts())
	}
	tt.Frame()

	if app.manifestDirtyPaths[goModPath] {
		t.Fatal("expected manifestDirtyPaths cleared immediately when triggering sync")
	}
	hasSyncToast := false
	for _, toast := range app.pendingToasts {
		if strings.Contains(toast.Title, "正在同步依赖") {
			hasSyncToast = true
			break
		}
	}
	if !hasSyncToast {
		t.Fatalf("expected sync-started toast, got %+v", app.pendingToasts)
	}
	select {
	case act := <-ranCh:
		if act != "tidy" {
			t.Fatalf("expected default Go sync action tidy, got %q", act)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background DepsSync to execute")
	}
}
