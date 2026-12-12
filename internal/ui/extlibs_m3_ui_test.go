package ui

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/deps"
	"gode/internal/engine"
)

func writeExtLibTestZip(t *testing.T, archivePath string, files map[string]string) {
	t.Helper()
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("create archive %s: %v", archivePath, err)
	}
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			_ = zw.Close()
			_ = f.Close()
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			_ = zw.Close()
			_ = f.Close()
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		t.Fatalf("zip close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("file close: %v", err)
	}
}

func newExtLibsM3TestApp(t *testing.T) (*App, *engine.Engine, string) {
	t.Helper()
	prevLocale := UILocale()
	SetUILocale("zh-Hans")
	t.Cleanup(func() { SetUILocale(prevLocale) })

	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/extlibsdemo\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	return app, eng, ws
}

func TestExtLibsM3CollapsedByDefaultExpandDirAndJar(t *testing.T) {
	app, _, _ := newExtLibsM3TestApp(t)

	// Prepare a real external directory library outside the workspace.
	extDir := t.TempDir()
	extGoPath := filepath.Join(extDir, "helper.go")
	extGoSrc := "package extlib\n\nfunc Answer() int { return 42 }\n"
	if err := os.WriteFile(extGoPath, []byte(extGoSrc), 0o644); err != nil {
		t.Fatalf("write helper.go: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(extDir, "subpkg"), 0o755); err != nil {
		t.Fatalf("mkdir subpkg: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "subpkg", "nested.go"), []byte("package subpkg\n"), 0o644); err != nil {
		t.Fatalf("write nested.go: %v", err)
	}

	// Prepare a real external .jar archive outside the workspace.
	jarDir := t.TempDir()
	jarPath := filepath.Join(jarDir, "demo-sources.jar")
	javaSrc := "package com.example;\n\npublic class App {\n    public static String hello() { return \"from-jar\"; }\n}\n"
	writeExtLibTestZip(t, jarPath, map[string]string{
		"com/example/App.java": javaSrc,
		"META-INF/MANIFEST.MF": "Manifest-Version: 1.0\n",
	})

	// Configure synthetic ExternalLibRoots (direct dir library + grouped zip/jar library).
	app.extLibsLoaded = true
	app.extLibsRoots = []deps.ExternalLibRoot{
		{
			ProviderID: "go",
			Group:      "Go SDK",
			Label:      "Go 1.24 SDK",
			Kind:       "dir",
			Path:       extDir,
			ReadOnly:   true,
		},
		{
			ProviderID: "maven",
			Group:      "Maven",
			Label:      "Maven Libraries (1)",
			Kind:       "dir",
			ReadOnly:   true,
			SubItems: []deps.ExternalLibRoot{
				{
					ProviderID: "maven",
					Group:      "Maven",
					Label:      "demo-sources.jar",
					Kind:       "zip",
					Path:       jarPath,
					ReadOnly:   true,
				},
			},
		},
	}

	// External Libraries must start collapsed by default.
	if app.extLibsExpanded {
		t.Fatalf("expected extLibsExpanded == false by default")
	}

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	if !tt.HasText("External Libraries") {
		t.Fatalf("expected External Libraries root row in file tree, texts=%q", tt.Texts())
	}
	for _, hidden := range []string{"Go 1.24 SDK", "Maven Libraries (1)", "demo-sources.jar", "helper.go", "App.java"} {
		if tt.HasText(hidden) {
			t.Fatalf("expected %q hidden while External Libraries is collapsed", hidden)
		}
	}

	// Click External Libraries to expand and reveal top-level roots.
	if err := tt.Click("External Libraries"); err != nil {
		t.Fatalf("Click External Libraries: %v", err)
	}
	tt.Frame()

	if !app.extLibsExpanded {
		t.Fatalf("expected extLibsExpanded == true after clicking root row")
	}
	if !tt.HasText("Go 1.24 SDK") || !tt.HasText("Maven Libraries (1)") {
		t.Fatalf("expected synthetic ExternalLibRoots visible after expand, texts=%q", tt.Texts())
	}

	// Expand the real temp directory library and click helper.go.
	if err := tt.Click("Go 1.24 SDK"); err != nil {
		t.Fatalf("Click Go 1.24 SDK: %v", err)
	}
	tt.Frame()

	if !tt.HasText("helper.go") || !tt.HasText("subpkg") {
		t.Fatalf("expected directory library children helper.go and subpkg, texts=%q", tt.Texts())
	}
	if len(app.extLibsDirCache) == 0 {
		t.Fatalf("expected extLibsDirCache to cache listed directory entries")
	}

	if err := tt.Click("helper.go"); err != nil {
		t.Fatalf("Click helper.go: %v", err)
	}
	tt.Frame()

	goTab := app.currentTab()
	if goTab == nil || goTab.doc == nil {
		t.Fatalf("expected helper.go to open in an editor tab")
	}
	if !goTab.doc.ExternalReadOnly {
		t.Fatalf("expected external directory doc to have ExternalReadOnly == true")
	}
	if goTab.doc.AbsPath != filepath.Clean(extGoPath) {
		t.Fatalf("expected active doc path %q, got %q", filepath.Clean(extGoPath), goTab.doc.AbsPath)
	}
	if goTab.doc.Buffer.String() != extGoSrc {
		t.Fatalf("unexpected helper.go buffer content: %q", goTab.doc.Buffer.String())
	}

	// Expand Maven group -> demo-sources.jar -> com -> example -> App.java lazily via zipfs.
	if err := tt.Click("Maven Libraries (1)"); err != nil {
		t.Fatalf("Click Maven Libraries (1): %v", err)
	}
	tt.Frame()
	if !tt.HasText("demo-sources.jar") {
		t.Fatalf("expected demo-sources.jar under Maven group, texts=%q", tt.Texts())
	}

	if err := tt.Click("demo-sources.jar"); err != nil {
		t.Fatalf("Click demo-sources.jar: %v", err)
	}
	tt.Frame()
	if !tt.HasText("com") {
		t.Fatalf("expected package root dir com inside demo-sources.jar, texts=%q", tt.Texts())
	}
	if tt.HasText("App.java") {
		t.Fatalf("expected App.java to remain lazy until com/example is expanded")
	}

	if err := tt.Click("com"); err != nil {
		t.Fatalf("Click com: %v", err)
	}
	tt.Frame()
	if !tt.HasText("example") {
		t.Fatalf("expected nested package dir example under com, texts=%q", tt.Texts())
	}

	if err := tt.Click("example"); err != nil {
		t.Fatalf("Click example: %v", err)
	}
	tt.Frame()
	if !tt.HasText("App.java") {
		t.Fatalf("expected App.java under com/example, texts=%q", tt.Texts())
	}

	// Clicking App.java opens the zip:// document in read-only mode with Java content.
	if err := tt.Click("App.java"); err != nil {
		t.Fatalf("Click App.java: %v", err)
	}
	tt.Frame()

	zipTab := app.currentTab()
	if zipTab == nil || zipTab.doc == nil {
		t.Fatalf("expected App.java to open in an editor tab")
	}
	wantZipURI := deps.FormatZipURI(jarPath, "com/example/App.java")
	if zipTab.doc.AbsPath != wantZipURI {
		t.Fatalf("expected active zip URI %q, got %q", wantZipURI, zipTab.doc.AbsPath)
	}
	if !zipTab.doc.ExternalReadOnly {
		t.Fatalf("expected zip:// doc to have ExternalReadOnly == true")
	}
	if zipTab.doc.LanguageID != "java" {
		t.Fatalf("expected zip:// doc LanguageID == java, got %q", zipTab.doc.LanguageID)
	}
	if zipTab.doc.Buffer.String() != javaSrc {
		t.Fatalf("unexpected App.java buffer content: %q", zipTab.doc.Buffer.String())
	}
	if app.activeAbs != wantZipURI {
		t.Fatalf("expected app.activeAbs == %q, got %q", wantZipURI, app.activeAbs)
	}
	for k := range app.expandedDirs {
		if strings.Contains(k, "demo-sources.jar") {
			t.Fatalf("opening zip:// document must not pollute project expandedDirs: %v", app.expandedDirs)
		}
	}

	// Collapsing External Libraries hides all library tree rows again
	// (the active open tab breadcrumb still shows demo-sources.jar!/com/example/App.java).
	if err := tt.Click("External Libraries"); err != nil {
		t.Fatalf("Click External Libraries to collapse: %v", err)
	}
	tt.Frame()
	if app.extLibsExpanded {
		t.Fatalf("expected extLibsExpanded == false after second click")
	}
	for _, hidden := range []string{"Go 1.24 SDK", "Maven Libraries (1)", "subpkg"} {
		if tt.HasText(hidden) {
			t.Fatalf("expected library tree row %q hidden after collapsing External Libraries", hidden)
		}
	}
	for _, txt := range tt.Texts() {
		if txt == "demo-sources.jar" {
			t.Fatalf("expected standalone demo-sources.jar tree row hidden after collapsing External Libraries")
		}
	}
}

func TestExtLibsM3StatesCapAndDepthLimit(t *testing.T) {
	app, _, _ := newExtLibsM3TestApp(t)
	tt := ui.NewTester(app.view, 1360, 860)

	// 1. Loading placeholder state when loading with no roots yet.
	app.extLibsExpanded = true
	app.extLibsLoading = true
	app.extLibsRoots = nil
	tt.Frame()
	if !tt.HasText("正在加载外部依赖库...") {
		t.Fatalf("expected loading hint while extLibsLoading is true, texts=%q", tt.Texts())
	}

	// 2. Empty placeholder state when loaded with zero roots.
	app.extLibsLoading = false
	app.extLibsLoaded = true
	tt.Frame()
	if !tt.HasText("未检测到外部依赖库") {
		t.Fatalf("expected empty hint when no external libraries detected, texts=%q", tt.Texts())
	}

	// 3. Large directory cap at 400 children with "... 还有 N 项" hint.
	bigDir := t.TempDir()
	for i := 0; i < 405; i++ {
		name := fmt.Sprintf("item_%03d.go", i)
		if err := os.WriteFile(filepath.Join(bigDir, name), []byte("package big\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	app.extLibsRoots = []deps.ExternalLibRoot{
		{
			ProviderID: "go",
			Label:      "Huge SDK",
			Kind:       "dir",
			Path:       bigDir,
			ReadOnly:   true,
		},
	}
	app.extLibsNodeOpen = nil
	app.extLibsDirCache = nil
	tt.Frame()

	if err := tt.Click("Huge SDK"); err != nil {
		t.Fatalf("Click Huge SDK: %v", err)
	}
	tt.Frame()

	if !tt.HasText("item_000.go") || !tt.HasText("item_399.go") {
		t.Fatalf("expected first 400 items rendered")
	}
	if tt.HasText("item_400.go") {
		t.Fatalf("expected items beyond 400 cap to be truncated")
	}
	if !tt.HasText("... 还有 5 项") {
		t.Fatalf("expected overflow hint '... 还有 5 项', texts=%q", tt.Texts())
	}

	// 4. Max display depth cap at 16 prevents runaway recursion on deep trees.
	deepDir := t.TempDir()
	curDir := deepDir
	var segs []string
	for lvl := 1; lvl <= 18; lvl++ {
		seg := fmt.Sprintf("lvl%02d", lvl)
		segs = append(segs, seg)
		curDir = filepath.Join(curDir, seg)
	}
	if err := os.MkdirAll(curDir, 0o755); err != nil {
		t.Fatalf("mkdir deep chain: %v", err)
	}
	if err := os.WriteFile(filepath.Join(curDir, "too_deep.go"), []byte("package deep\n"), 0o644); err != nil {
		t.Fatalf("write too_deep.go: %v", err)
	}
	app.extLibsRoots = []deps.ExternalLibRoot{
		{
			ProviderID: "go",
			Label:      "Deep SDK",
			Kind:       "dir",
			Path:       deepDir,
			ReadOnly:   true,
		},
	}
	rootNodeKey := fmt.Sprintf("extlib/0|dir|Deep SDK|%s", deepDir)
	app.extLibsNodeOpen = map[string]bool{rootNodeKey: true}
	app.extLibsDirCache = nil
	parentKey := rootNodeKey
	for i := range segs {
		subPath := strings.Join(segs[:i+1], "/")
		parentKey = parentKey + "/d:" + subPath
		app.extLibsNodeOpen[parentKey] = true
	}
	tt.Frame()

	if !tt.HasText("lvl01") || !tt.HasText("lvl15") {
		t.Fatalf("expected directories up to depth 16 (lvl01..lvl15) to render")
	}
	if tt.HasText("lvl16") || tt.HasText("too_deep.go") {
		t.Fatalf("expected directories beyond depth 16 (lvl16, too_deep.go) to be capped")
	}

	// 5. First expand when not yet loaded sets extLibsLoading via refreshExternalLibrariesAsync.
	app.extLibsExpanded = false
	app.extLibsLoaded = false
	app.extLibsLoading = false
	app.extLibsRoots = nil
	tt.Frame()

	if err := tt.Click("External Libraries"); err != nil {
		t.Fatalf("Click External Libraries for lazy first load: %v", err)
	}
	tt.Frame()
	if !app.extLibsExpanded || !app.extLibsLoading {
		t.Fatalf("expected first expand to open section and start async load, expanded=%v loading=%v", app.extLibsExpanded, app.extLibsLoading)
	}
}
