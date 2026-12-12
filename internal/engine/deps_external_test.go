package engine

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gode/internal/deps"
)

func writeTestZipArchive(t *testing.T, archivePath string, files map[string]string) {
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

func TestOpenZipDocumentReadOnlyAndProtected(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	archiveDir := t.TempDir()
	jarPath := filepath.Join(archiveDir, "demo-sources.jar")
	javaSrc := "package com.example;\n\npublic class App {\n    public static String greet() { return \"hello-zip-unique\"; }\n}\n"
	writeTestZipArchive(t, jarPath, map[string]string{
		"com/example/App.java": javaSrc,
		"META-INF/MANIFEST.MF": "Manifest-Version: 1.0\n",
	})

	eng, err := New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	zipURI := deps.FormatZipURI(jarPath, "com/example/App.java")
	if !eng.IsExternalPath(zipURI) {
		t.Fatalf("expected IsExternalPath(%q) == true", zipURI)
	}

	doc, err := eng.GetOrOpenDocument(zipURI)
	if err != nil {
		t.Fatalf("GetOrOpenDocument(zip): %v", err)
	}
	if !doc.ExternalReadOnly {
		t.Fatalf("expected doc.ExternalReadOnly == true")
	}
	if doc.LanguageID != "java" {
		t.Fatalf("expected LanguageID == %q, got %q", "java", doc.LanguageID)
	}
	if doc.VirtualURI != zipURI || doc.URI != zipURI || doc.AbsPath != zipURI {
		t.Fatalf("unexpected zip doc identity: AbsPath=%q URI=%q VirtualURI=%q want=%q", doc.AbsPath, doc.URI, doc.VirtualURI, zipURI)
	}
	if doc.RelPath != "demo-sources.jar!/com/example/App.java" {
		t.Fatalf("unexpected RelPath: %q", doc.RelPath)
	}
	if doc.Buffer.String() != javaSrc {
		t.Fatalf("unexpected zip buffer content: %q", doc.Buffer.String())
	}
	if doc.SizeBytes != int64(len(javaSrc)) {
		t.Fatalf("expected SizeBytes=%d, got %d", len(javaSrc), doc.SizeBytes)
	}

	// Second call must hit the in-memory cache and return the same Document pointer.
	doc2, err := eng.GetOrOpenDocument(zipURI)
	if err != nil {
		t.Fatalf("GetOrOpenDocument(zip) cached: %v", err)
	}
	if doc2 != doc {
		t.Fatalf("expected cached zip document pointer")
	}

	ctx := context.Background()
	rd, err := eng.ReadFile(ctx, zipURI, 3, 4)
	if err != nil {
		t.Fatalf("ReadFile(zip): %v", err)
	}
	if !rd.ExternalReadOnly || rd.VirtualURI != zipURI {
		t.Fatalf("expected ReadResult external metadata, got ExternalReadOnly=%v VirtualURI=%q", rd.ExternalReadOnly, rd.VirtualURI)
	}
	if !strings.Contains(rd.Content, "public class App") {
		t.Fatalf("unexpected sliced zip content: %q", rd.Content)
	}

	opened, err := eng.OpenFile(ctx, zipURI, 3, 1)
	if err != nil {
		t.Fatalf("OpenFile(zip): %v", err)
	}
	if !opened.ExternalReadOnly || opened.VirtualURI != zipURI || opened.Content != javaSrc {
		t.Fatalf("unexpected OpenFile result: %+v", opened)
	}

	actCtx, err := eng.ActiveContext(ctx)
	if err != nil {
		t.Fatalf("ActiveContext: %v", err)
	}
	if actCtx.ActiveFile != "demo-sources.jar!/com/example/App.java" {
		t.Fatalf("expected ActiveContext.ActiveFile to preserve zip display rel path, got %q", actCtx.ActiveFile)
	}

	// EditFile, SaveFile, and FormatFile must all fail with ErrReadOnlyExternal.
	if _, err := eng.EditFile(ctx, EditRequest{Path: zipURI, FullFile: true, NewText: "hacked"}); !errors.Is(err, ErrReadOnlyExternal) {
		t.Fatalf("expected ErrReadOnlyExternal from EditFile(zip), got %v", err)
	}
	if err := eng.SaveFile(ctx, zipURI); !errors.Is(err, ErrReadOnlyExternal) {
		t.Fatalf("expected ErrReadOnlyExternal from SaveFile(zip), got %v", err)
	}
	if _, err := eng.FormatFile(ctx, zipURI); !errors.Is(err, ErrReadOnlyExternal) {
		t.Fatalf("expected ErrReadOnlyExternal from FormatFile(zip), got %v", err)
	}

	// Must not pollute ListFiles or WorkspaceSearch.
	files, err := eng.ListFiles(ctx, "")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	for _, f := range files {
		if strings.Contains(f.AbsPath, "demo-sources.jar") || strings.Contains(f.RelPath, "App.java") {
			t.Fatalf("zip document leaked into ListFiles: %+v", f)
		}
	}
	matches, err := eng.WorkspaceSearch(ctx, SearchRequest{Query: "hello-zip-unique"})
	if err != nil {
		t.Fatalf("WorkspaceSearch: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("zip document leaked into WorkspaceSearch: %+v", matches)
	}

	// Closing the zip document should remove it cleanly from e.docs.
	eng.CloseDocument(zipURI)
	eng.mu.RLock()
	_, stillOpen := eng.docs[zipURI]
	eng.mu.RUnlock()
	if stillOpen {
		t.Fatalf("expected zip document removed from e.docs after CloseDocument")
	}
}

func TestExternalDiskDocumentReadOnlyAndIsolatedFromWorkspace(t *testing.T) {
	ws := t.TempDir()
	wsFile := filepath.Join(ws, "hello.go")
	if err := os.WriteFile(wsFile, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	outsideDir := t.TempDir()
	extFile := filepath.Join(outsideDir, "stdlib.go")
	extContent := "package fmt\n\n// external-unique-sentinel-token\nfunc Println(a ...any) {}\n"
	if err := os.WriteFile(extFile, []byte(extContent), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	if eng.IsExternalPath(wsFile) {
		t.Fatalf("workspace file must not be external")
	}
	if !eng.IsExternalPath(extFile) {
		t.Fatalf("outside file must be external")
	}

	doc, err := eng.GetOrOpenDocument(extFile)
	if err != nil {
		t.Fatalf("GetOrOpenDocument(external): %v", err)
	}
	if !doc.ExternalReadOnly {
		t.Fatalf("expected external disk doc to have ExternalReadOnly=true")
	}
	if doc.VirtualURI != "" {
		t.Fatalf("expected external disk doc to have empty VirtualURI, got %q", doc.VirtualURI)
	}

	ctx := context.Background()
	rd, err := eng.ReadFile(ctx, extFile, 0, 0)
	if err != nil {
		t.Fatalf("ReadFile(external): %v", err)
	}
	if !rd.ExternalReadOnly || rd.VirtualURI != "" || rd.Content != extContent {
		t.Fatalf("unexpected ReadResult for external disk file: %+v", rd)
	}

	if _, err := eng.EditFile(ctx, EditRequest{Path: extFile, FullFile: true, NewText: "mutated"}); !errors.Is(err, ErrReadOnlyExternal) {
		t.Fatalf("expected ErrReadOnlyExternal from EditFile(external), got %v", err)
	}
	if err := eng.SaveFile(ctx, extFile); !errors.Is(err, ErrReadOnlyExternal) {
		t.Fatalf("expected ErrReadOnlyExternal from SaveFile(external), got %v", err)
	}
	if _, err := eng.FormatFile(ctx, extFile); !errors.Is(err, ErrReadOnlyExternal) {
		t.Fatalf("expected ErrReadOnlyExternal from FormatFile(external), got %v", err)
	}

	// Verify file on disk was untouched.
	afterData, err := os.ReadFile(extFile)
	if err != nil || string(afterData) != extContent {
		t.Fatalf("external disk file was modified: data=%q err=%v", string(afterData), err)
	}

	// Verify ListFiles and WorkspaceSearch do not include the external file.
	files, err := eng.ListFiles(ctx, "")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	if len(files) != 1 || files[0].RelPath != "hello.go" {
		t.Fatalf("expected only workspace file hello.go in ListFiles, got %+v", files)
	}
	matches, err := eng.WorkspaceSearch(ctx, SearchRequest{Query: "external-unique-sentinel-token"})
	if err != nil {
		t.Fatalf("WorkspaceSearch: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("external disk document leaked into WorkspaceSearch: %+v", matches)
	}
}

func TestListExternalDirFilesystemAndZip(t *testing.T) {
	ws := t.TempDir()
	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	// 1. Real filesystem directory listing + filtering + sorting + traversal rejection.
	libRoot := t.TempDir()
	mustMkdir := func(rel string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(libRoot, filepath.FromSlash(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(libRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustMkdir(".git/objects")
	mustWrite(".DS_Store", "junk")
	mustMkdir("zeta")
	mustMkdir("Alpha")
	mustWrite("Alpha/nested.go", "package alpha\n")
	mustWrite("beta.go", "package root\n")
	mustWrite("Afile.go", "package root\n")

	entries, err := eng.ListExternalDir("dir", libRoot, "")
	if err != nil {
		t.Fatalf("ListExternalDir(dir root): %v", err)
	}
	// Expect dirs first (Alpha, zeta), then files (Afile.go, beta.go); .git and .DS_Store filtered.
	wantNames := []string{"Alpha", "zeta", "Afile.go", "beta.go"}
	if len(entries) != len(wantNames) {
		t.Fatalf("expected %d entries %v, got %+v", len(wantNames), wantNames, entries)
	}
	for i, want := range wantNames {
		if entries[i].Name != want {
			t.Fatalf("entry[%d]: want Name=%q, got %q (all=%+v)", i, want, entries[i].Name, entries)
		}
	}
	if !entries[0].IsDir || !entries[1].IsDir || entries[2].IsDir || entries[3].IsDir {
		t.Fatalf("expected directories sorted before files: %+v", entries)
	}
	if entries[2].Size != int64(len("package root\n")) {
		t.Fatalf("expected file size %d, got %d", len("package root\n"), entries[2].Size)
	}

	subEntries, err := eng.ListExternalDir("dir", libRoot, "Alpha")
	if err != nil {
		t.Fatalf("ListExternalDir(dir sub): %v", err)
	}
	if len(subEntries) != 1 || subEntries[0].Name != "nested.go" || subEntries[0].SubPath != "Alpha/nested.go" {
		t.Fatalf("unexpected nested entries: %+v", subEntries)
	}

	// Traversal attempts must be rejected.
	for _, bad := range []string{"..", "../etc", "Alpha/../../etc", "/etc/passwd"} {
		if _, err := eng.ListExternalDir("dir", libRoot, bad); err == nil {
			t.Fatalf("expected ListExternalDir(dir) to reject traversal subPath %q", bad)
		}
	}

	// Symlink escape inside external dir must also be rejected when symlinks are supported.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(libRoot, "escape-link")); err == nil {
		if _, err := eng.ListExternalDir("dir", libRoot, "escape-link"); err == nil {
			t.Fatalf("expected ListExternalDir(dir) to reject symlink escaping libRoot")
		}
	}

	// 2. Zip / JAR archive listing.
	jarPath := filepath.Join(t.TempDir(), "lib-sources.jar")
	writeTestZipArchive(t, jarPath, map[string]string{
		"com/example/App.java":  "class App {}",
		"com/example/Util.java": "class Util {}",
		"README.txt":            "readme",
	})

	zipRootEntries, err := eng.ListExternalDir("zip", jarPath, "")
	if err != nil {
		t.Fatalf("ListExternalDir(zip root): %v", err)
	}
	if len(zipRootEntries) != 2 || zipRootEntries[0].Name != "com" || !zipRootEntries[0].IsDir || zipRootEntries[1].Name != "README.txt" || zipRootEntries[1].IsDir {
		t.Fatalf("unexpected zip root entries: %+v", zipRootEntries)
	}
	wantReadmeURI := deps.FormatZipURI(jarPath, "README.txt")
	if zipRootEntries[1].Path != wantReadmeURI || zipRootEntries[1].SubPath != "README.txt" {
		t.Fatalf("unexpected zip file entry: %+v", zipRootEntries[1])
	}

	zipPkgEntries, err := eng.ListExternalDir("zip", jarPath, "com/example")
	if err != nil {
		t.Fatalf("ListExternalDir(zip com/example): %v", err)
	}
	if len(zipPkgEntries) != 2 || zipPkgEntries[0].Name != "App.java" || zipPkgEntries[1].Name != "Util.java" {
		t.Fatalf("unexpected zip package entries: %+v", zipPkgEntries)
	}
	if zipPkgEntries[0].Path != deps.FormatZipURI(jarPath, "com/example/App.java") {
		t.Fatalf("unexpected zip file Path: %q", zipPkgEntries[0].Path)
	}

	if _, err := eng.ListExternalDir("zip", jarPath, "../outside"); err == nil {
		t.Fatalf("expected ListExternalDir(zip) to reject traversal")
	}
	if _, err := eng.ListExternalDir("unknown", libRoot, ""); err == nil {
		t.Fatalf("expected ListExternalDir to reject unsupported kind")
	}
}

func TestDepsGoWorkspaceDetectLoadExternalLibsAndSync(t *testing.T) {
	ws := t.TempDir()
	goMod := "module example.com/testmod\n\ngo 1.22\n"
	mainGo := "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"ok\") }\n"
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte(mainGo), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	if eng.DepsManager() == nil {
		t.Fatalf("expected DepsManager initialized")
	}

	mods := eng.DepsDetectModules()
	if len(mods) != 1 {
		t.Fatalf("expected 1 detected Go module, got %+v", mods)
	}
	mod := mods[0]
	if mod.ProviderID != "go" || mod.Name != "example.com/testmod" {
		t.Fatalf("unexpected module descriptor: %+v", mod)
	}

	actions := eng.DepsActions(mod)
	foundTidy := false
	for _, a := range actions {
		if a.ID == "tidy" && a.NeedsLSPReload {
			foundTidy = true
		}
	}
	if !foundTidy {
		t.Fatalf("expected Go actions to include tidy with NeedsLSPReload=true, got %+v", actions)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Load dependency graph & verify disk cache snapshot works.
	graph, err := eng.DepsLoadGraph(ctx, mod)
	if err != nil {
		t.Fatalf("DepsLoadGraph: %v", err)
	}
	if graph.ProviderID != "go" || graph.Module.Name != "example.com/testmod" || graph.Env.Home == "" {
		t.Fatalf("unexpected dependency graph: %+v", graph)
	}
	cached, ok := eng.DepsCachedGraph(mod)
	if !ok || cached == nil || !cached.FromCache {
		t.Fatalf("expected cached graph with FromCache=true, got ok=%v cached=%+v", ok, cached)
	}

	// External libraries must include the read-only Go SDK.
	extLibs, err := eng.DepsExternalLibraries(ctx)
	if err != nil {
		t.Fatalf("DepsExternalLibraries: %v", err)
	}
	hasSDK := false
	for _, lib := range extLibs {
		if lib.ProviderID == "go" && lib.Group == "Go SDK" && lib.ReadOnly && lib.Kind == "dir" && lib.Path != "" {
			hasSDK = true
		}
	}
	if !hasSDK {
		t.Fatalf("expected Go SDK in DepsExternalLibraries, got %+v", extLibs)
	}

	// DepsController.DepsList (both unscoped and scoped to root).
	var ctrl DepsController = eng
	graphs, err := ctrl.DepsList(ctx, "", false)
	if err != nil {
		t.Fatalf("DepsList: %v", err)
	}
	if len(graphs) != 1 || graphs[0].Module.Name != "example.com/testmod" {
		t.Fatalf("unexpected DepsList result: %+v", graphs)
	}
	scopedGraphs, err := ctrl.DepsList(ctx, ws, false)
	if err != nil || len(scopedGraphs) != 1 {
		t.Fatalf("DepsList(scoped ws): err=%v len=%d", err, len(scopedGraphs))
	}

	// DepsController.DepsSync with default action ("tidy" for Go).
	if _, err := ctrl.DepsSync(ctx, "", "go", ""); err != nil {
		t.Fatalf("DepsSync(go default tidy): %v", err)
	}
}

type fakeDepsProvider struct {
	id           string
	manifestName string
	lastEnv      map[string]string
	lastAction   string
	upgraded     string
	outdated     []deps.OutdatedDep
	vulns        []deps.VulnAlert
}

func (f *fakeDepsProvider) ID() string          { return f.id }
func (f *fakeDepsProvider) DisplayName() string { return "Fake " + f.id }

func (f *fakeDepsProvider) Detect(root string) ([]deps.ModuleDescriptor, bool) {
	manifest := filepath.Join(root, f.manifestName)
	if _, err := os.Stat(manifest); err != nil {
		return nil, false
	}
	return []deps.ModuleDescriptor{{
		ProviderID:   f.id,
		DisplayName:  f.DisplayName(),
		Name:         "demo-" + f.id,
		RootDir:      root,
		ManifestPath: manifest,
	}}, true
}

func (f *fakeDepsProvider) LoadGraph(_ context.Context, mod deps.ModuleDescriptor) (*deps.DependencyGraph, error) {
	return &deps.DependencyGraph{
		ProviderID: f.id,
		Module:     mod,
		LoadedAt:   time.Now().UTC(),
		Nodes: []*deps.DependencyNode{
			{
				ID:      "org.example:lib",
				Name:    "lib",
				Version: "1.0.0",
				Direct:  true,
			},
		},
	}, nil
}

func (f *fakeDepsProvider) ExternalLibraries(_ context.Context, _ deps.ModuleDescriptor) ([]deps.ExternalLibRoot, error) {
	return nil, nil
}

func (f *fakeDepsProvider) Actions(_ deps.ModuleDescriptor) []deps.BuildAction {
	return []deps.BuildAction{
		{ID: "resolve", Label: "Resolve", Group: "sync", NeedsLSPReload: true},
	}
}

func (f *fakeDepsProvider) RunAction(_ context.Context, _ deps.ModuleDescriptor, actionID string, opts deps.ActionOpts, out io.Writer) error {
	f.lastAction = actionID
	f.lastEnv = opts.Env
	if out != nil {
		_, _ = io.WriteString(out, "synced:"+actionID+"\n")
	}
	return nil
}

func (f *fakeDepsProvider) CheckUpdates(_ context.Context, _ deps.ModuleDescriptor) ([]deps.OutdatedDep, error) {
	return f.outdated, nil
}

func (f *fakeDepsProvider) CheckVulns(_ context.Context, _ deps.ModuleDescriptor) ([]deps.VulnAlert, error) {
	return f.vulns, nil
}

func (f *fakeDepsProvider) UpgradeDep(_ context.Context, _ deps.ModuleDescriptor, depID, version string, out io.Writer) error {
	f.upgraded = depID + "@" + version
	if out != nil {
		_, _ = io.WriteString(out, "upgraded:"+f.upgraded+"\n")
	}
	return nil
}

func TestDepsCustomProviderEnvUpdatesSyncVulnUpgrade(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "pom.xml"), []byte("<project/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	fake := &fakeDepsProvider{
		id:           "maven",
		manifestName: "pom.xml",
		outdated: []deps.OutdatedDep{
			{ID: "org.example:lib", Current: "1.0.0", Latest: "1.2.0", Direct: true},
		},
		vulns: []deps.VulnAlert{
			{ID: "CVE-2026-0001", Module: "org.example:lib", FoundVersion: "1.0.0", FixedVersion: "1.2.0", Summary: "test vuln"},
		},
	}
	eng.RegisterDepsProvider(fake)
	eng.SetDepsEnvProvider(func(providerID string) map[string]string {
		if providerID == "maven" {
			return map[string]string{"MAVEN_OPTS": "-Xmx2g"}
		}
		return nil
	})

	ctx := context.Background()
	graphs, err := eng.DepsList(ctx, "", true)
	if err != nil {
		t.Fatalf("DepsList(includeUpdates=true): %v", err)
	}
	if len(graphs) != 1 || len(graphs[0].Nodes) != 1 || graphs[0].Nodes[0].LatestVersion != "1.2.0" {
		t.Fatalf("expected merged LatestVersion=1.2.0, got %+v", graphs)
	}

	// Default sync action for non-Go provider must select first "sync" group action and inject env overrides.
	out, err := eng.DepsSync(ctx, "", "maven", "")
	if err != nil {
		t.Fatalf("DepsSync(maven): %v", err)
	}
	if strings.TrimSpace(out) != "synced:resolve" || fake.lastAction != "resolve" {
		t.Fatalf("unexpected sync output=%q action=%q", out, fake.lastAction)
	}
	if fake.lastEnv["MAVEN_OPTS"] != "-Xmx2g" {
		t.Fatalf("expected MAVEN_OPTS injected from SetDepsEnvProvider, got %+v", fake.lastEnv)
	}

	// Vulnerability check.
	alerts, err := eng.DepsVulnCheck(ctx, "", "maven")
	if err != nil {
		t.Fatalf("DepsVulnCheck(maven): %v", err)
	}
	if len(alerts) != 1 || alerts[0].ID != "CVE-2026-0001" {
		t.Fatalf("unexpected vuln alerts: %+v", alerts)
	}

	// Upgrade dependency.
	var upBuf bytes.Buffer
	mods := eng.DepsDetectModules()
	if len(mods) != 1 {
		t.Fatalf("expected 1 module, got %+v", mods)
	}
	if err := eng.DepsUpgrade(ctx, mods[0], "org.example:lib", "1.2.0", &upBuf); err != nil {
		t.Fatalf("DepsUpgrade: %v", err)
	}
	if fake.upgraded != "org.example:lib@1.2.0" || !strings.Contains(upBuf.String(), "upgraded:org.example:lib@1.2.0") {
		t.Fatalf("unexpected upgrade state: upgraded=%q out=%q", fake.upgraded, upBuf.String())
	}
}

func TestEngineM4AllProvidersRegisteredAndMavenSourcesJar(t *testing.T) {
	ws := t.TempDir()
	localRepo := t.TempDir()

	// Create a Maven pom.xml with a dependency whose -sources.jar lives in localRepo.
	pom := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.acme</groupId>
  <artifactId>demo-service</artifactId>
  <version>1.0.0</version>
  <profiles>
    <profile><id>prod</id></profile>
  </profiles>
  <dependencies>
    <dependency>
      <groupId>org.springframework</groupId>
      <artifactId>spring-core</artifactId>
      <version>6.2.1</version>
    </dependency>
  </dependencies>
</project>
`
	if err := os.WriteFile(filepath.Join(ws, "pom.xml"), []byte(pom), 0o644); err != nil {
		t.Fatal(err)
	}
	sourcesJar := filepath.Join(localRepo, "org", "springframework", "spring-core", "6.2.1", "spring-core-6.2.1-sources.jar")
	if err := os.MkdirAll(filepath.Dir(sourcesJar), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestZipArchive(t, sourcesJar, map[string]string{
		"org/springframework/core/SpringVersion.java": "package org.springframework.core;\npublic class SpringVersion {}\n",
	})

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	// Verify all 6 built-in providers are registered out of the box.
	for _, id := range []string{"go", "maven", "gradle", "node", "cargo", "python"} {
		if _, ok := eng.DepsManager().Provider(id); !ok {
			t.Fatalf("expected built-in provider %q to be registered", id)
		}
	}

	// Point Maven provider to our isolated localRepo and a non-existent mvn binary to exercise pure-Go fallback cleanly.
	eng.SetDepsEnvProvider(func(providerID string) map[string]string {
		if providerID == "maven" {
			return map[string]string{"MAVEN_REPO_LOCAL": localRepo}
		}
		return nil
	})
	if mp, ok := eng.DepsManager().Provider("maven"); ok {
		if realMP, ok := mp.(*deps.MavenProvider); ok {
			realMP.MvnBin = filepath.Join(t.TempDir(), "nonexistent-mvn")
		}
	}

	mods := eng.DepsDetectModules()
	if len(mods) != 1 || mods[0].ProviderID != "maven" || len(mods[0].Profiles) != 1 || mods[0].Profiles[0] != "prod" {
		t.Fatalf("unexpected detected maven modules: %+v", mods)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	libs, err := eng.DepsExternalLibraries(ctx)
	if err != nil {
		t.Fatalf("DepsExternalLibraries: %v", err)
	}
	if len(libs) != 1 || libs[0].ProviderID != "maven" || len(libs[0].SubItems) != 1 {
		t.Fatalf("unexpected maven external libs: %+v", libs)
	}
	sub := libs[0].SubItems[0]
	if sub.Kind != "zip" || sub.Path != sourcesJar {
		t.Fatalf("expected zip sources jar %q, got %+v", sourcesJar, sub)
	}

	entries, err := eng.ListExternalDir(sub.Kind, sub.Path, "org/springframework/core")
	if err != nil {
		t.Fatalf("ListExternalDir(maven sources jar): %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "SpringVersion.java" {
		t.Fatalf("unexpected maven jar entries: %+v", entries)
	}

	doc, err := eng.GetOrOpenDocument(entries[0].Path)
	if err != nil {
		t.Fatalf("GetOrOpenDocument(zip://maven-sources): %v", err)
	}
	if !doc.ExternalReadOnly || doc.LanguageID != "java" || !strings.Contains(doc.Buffer.String(), "public class SpringVersion") {
		t.Fatalf("unexpected read-only java doc: readonly=%v lang=%q content=%q", doc.ExternalReadOnly, doc.LanguageID, doc.Buffer.String())
	}
}
