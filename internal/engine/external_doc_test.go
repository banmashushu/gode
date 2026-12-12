package engine

import (
	"archive/zip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gode/internal/deps"
)

func writeBinaryTestZipArchive(t *testing.T, archivePath string, files map[string][]byte) {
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
		if _, err := w.Write(content); err != nil {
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

func TestInWorkspaceExternalDepsReadOnlyProtection(t *testing.T) {
	ws := t.TempDir()

	// Normal editable workspace files.
	appTS := filepath.Join(ws, "src", "app.ts")
	mainPy := filepath.Join(ws, "main.py")
	userVenvPkg := filepath.Join(ws, "internal", "venv", "manager.go")
	writeEngineTestFile(t, appTS, "export const x = 1;\n")
	writeEngineTestFile(t, mainPy, "print('hello')\n")
	writeEngineTestFile(t, userVenvPkg, "package venv\n\nfunc Manage() {}\n")

	// In-workspace third-party dependency trees that must be read-only.
	nmReact := filepath.Join(ws, "node_modules", "react", "index.js")
	nestedNM := filepath.Join(ws, "packages", "web", "node_modules", "@types", "node", "index.d.ts")
	dotVenvSite := filepath.Join(ws, ".venv", "lib", "python3.12", "site-packages", "fastapi", "__init__.py")
	dotVenvCfg := filepath.Join(ws, ".venv", "pyvenv.cfg")
	venvWinSite := filepath.Join(ws, "venv", "Lib", "site-packages", "requests", "api.py")
	venvUnixLib := filepath.Join(ws, "venv", "lib", "python3.11", "os.py")
	distPkgFile := filepath.Join(ws, "env", "lib", "python3.12", "dist-packages", "yaml", "__init__.py")

	writeEngineTestFile(t, nmReact, "module.exports = {};\n")
	writeEngineTestFile(t, nestedNM, "declare module 'fs' {}\n")
	writeEngineTestFile(t, dotVenvSite, "__version__ = '0.115.0'\n")
	writeEngineTestFile(t, dotVenvCfg, "home = /usr/bin\n")
	writeEngineTestFile(t, venvWinSite, "def get(): pass\n")
	writeEngineTestFile(t, venvUnixLib, "# stdlib\n")
	writeEngineTestFile(t, distPkgFile, "# dist-packages\n")

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	// Normal workspace files remain editable.
	for _, editable := range []string{appTS, mainPy, userVenvPkg} {
		if eng.IsExternalPath(editable) {
			t.Errorf("IsExternalPath(%q) = true, want false for normal workspace file", editable)
		}
	}

	// Dependency tree files inside workspace are treated as external read-only.
	depFiles := []string{nmReact, nestedNM, dotVenvSite, dotVenvCfg, venvWinSite, venvUnixLib, distPkgFile}
	for _, depFile := range depFiles {
		if !eng.IsExternalPath(depFile) {
			t.Errorf("IsExternalPath(%q) = false, want true for in-workspace dependency file", depFile)
		}
	}

	// Opening in-workspace external files sets ExternalReadOnly=true and blocks mutations.
	ctx := context.Background()
	for _, depFile := range []string{nmReact, dotVenvSite, venvWinSite} {
		doc, err := eng.GetOrOpenDocument(depFile)
		if err != nil {
			t.Fatalf("GetOrOpenDocument(%q): %v", depFile, err)
		}
		if !doc.ExternalReadOnly {
			t.Errorf("doc(%q).ExternalReadOnly = false, want true", depFile)
		}
		if _, err := eng.EditFile(ctx, EditRequest{Path: depFile, FullFile: true, NewText: "mutated"}); !errors.Is(err, ErrReadOnlyExternal) {
			t.Errorf("EditFile(%q) err = %v, want ErrReadOnlyExternal", depFile, err)
		}
		if err := eng.SaveFile(ctx, depFile); !errors.Is(err, ErrReadOnlyExternal) {
			t.Errorf("SaveFile(%q) err = %v, want ErrReadOnlyExternal", depFile, err)
		}
		if _, err := eng.FormatFile(ctx, depFile); !errors.Is(err, ErrReadOnlyExternal) {
			t.Errorf("FormatFile(%q) err = %v, want ErrReadOnlyExternal", depFile, err)
		}
	}

	// Normal workspace file stays editable.
	srcDoc, err := eng.GetOrOpenDocument(appTS)
	if err != nil {
		t.Fatalf("GetOrOpenDocument(appTS): %v", err)
	}
	if srcDoc.ExternalReadOnly {
		t.Fatalf("normal workspace file %q unexpectedly marked ExternalReadOnly", appTS)
	}
	if _, err := eng.EditFile(ctx, EditRequest{Path: appTS, FullFile: true, NewText: "export const x = 2;\n", Save: true}); err != nil {
		t.Fatalf("EditFile(appTS) unexpectedly failed: %v", err)
	}
}

func TestOpenZipDocumentClassSkeletonJavapAndFallback(t *testing.T) {
	ws := t.TempDir()
	writeEngineTestFile(t, filepath.Join(ws, "main.go"), "package main\nfunc main() {}\n")

	// Minimal binary .class payload containing JVM magic header + NUL bytes so IsBinaryBytes returns true.
	classBytes := []byte{0xCA, 0xFE, 0xBA, 0xBE, 0x00, 0x00, 0x00, 0x3D, 0x00, 0x01, 0x00, 0x00}
	jarPath := filepath.Join(t.TempDir(), "demo-1.0.0.jar")
	writeBinaryTestZipArchive(t, jarPath, map[string][]byte{
		"com/example/Greeter.class":                  classBytes,
		"META-INF/versions/17/com/example/Mod.class": classBytes,
	})

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	// 1. Successful javap skeleton rendering via injectable seam.
	t.Run("javap success renders read-only Java skeleton", func(t *testing.T) {
		origFn := inspectClassSkeletonFn
		t.Cleanup(func() { inspectClassSkeletonFn = origFn })

		var gotJar, gotClass string
		var gotHasDeadline bool
		wantSkeleton := "Compiled from \"Greeter.java\"\npublic final class com.example.Greeter {\n  public static java.lang.String greet();\n}\n"
		inspectClassSkeletonFn = func(ctx context.Context, _ string, jar, className string) (string, error) {
			_, gotHasDeadline = ctx.Deadline()
			gotJar = jar
			gotClass = className
			return wantSkeleton, nil
		}

		classURI := deps.FormatZipURI(jarPath, "com/example/Greeter.class")
		doc, err := eng.GetOrOpenDocument(classURI)
		if err != nil {
			t.Fatalf("GetOrOpenDocument(.class): %v", err)
		}
		t.Cleanup(func() { eng.CloseDocument(classURI) })

		if !gotHasDeadline {
			t.Errorf("expected context timeout deadline passed to InspectClassSkeleton")
		}
		if filepath.Clean(gotJar) != filepath.Clean(jarPath) || gotClass != "com.example.Greeter" {
			t.Errorf("InspectClassSkeleton called with (%q, %q), want (%q, %q)", gotJar, gotClass, jarPath, "com.example.Greeter")
		}
		if doc.BinaryFile {
			t.Errorf("expected BinaryFile=false when javap succeeds")
		}
		if !doc.ExternalReadOnly {
			t.Errorf("expected ExternalReadOnly=true for class skeleton document")
		}
		if doc.LanguageID != "java" {
			t.Errorf("LanguageID = %q, want java", doc.LanguageID)
		}
		if doc.Buffer.String() != wantSkeleton {
			t.Errorf("Buffer content = %q, want %q", doc.Buffer.String(), wantSkeleton)
		}
		if _, err := eng.EditFile(context.Background(), EditRequest{Path: classURI, FullFile: true, NewText: "x"}); !errors.Is(err, ErrReadOnlyExternal) {
			t.Errorf("EditFile(.class) err = %v, want ErrReadOnlyExternal", err)
		}

		// Multi-release JAR entry strips META-INF/versions/<N>/ prefix.
		mrURI := deps.FormatZipURI(jarPath, "META-INF/versions/17/com/example/Mod.class")
		mrDoc, err := eng.GetOrOpenDocument(mrURI)
		if err != nil {
			t.Fatalf("GetOrOpenDocument(multi-release .class): %v", err)
		}
		t.Cleanup(func() { eng.CloseDocument(mrURI) })
		if gotClass != "com.example.Mod" || mrDoc.BinaryFile || !mrDoc.ExternalReadOnly {
			t.Errorf("multi-release class inspect got class=%q binary=%v readonly=%v", gotClass, mrDoc.BinaryFile, mrDoc.ExternalReadOnly)
		}
	})

	// 2. When javap fails or is unavailable, cleanly fall back to BinaryFile=true.
	t.Run("javap failure falls back to binary placeholder", func(t *testing.T) {
		origFn := inspectClassSkeletonFn
		t.Cleanup(func() { inspectClassSkeletonFn = origFn })

		inspectClassSkeletonFn = func(_ context.Context, _, _, _ string) (string, error) {
			return "", errors.New("javap not found")
		}

		classURI := deps.FormatZipURI(jarPath, "com/example/Greeter.class")
		doc, err := eng.GetOrOpenDocument(classURI)
		if err != nil {
			t.Fatalf("GetOrOpenDocument(.class fallback): %v", err)
		}
		t.Cleanup(func() { eng.CloseDocument(classURI) })

		if !doc.BinaryFile {
			t.Errorf("expected BinaryFile=true when javap fails")
		}
		if !doc.ExternalReadOnly {
			t.Errorf("expected ExternalReadOnly=true on binary fallback")
		}
		if doc.Buffer.String() != "" {
			t.Errorf("expected empty buffer on binary fallback, got %q", doc.Buffer.String())
		}
	})

	// 3. Real deps.InspectClassSkeleton invocation wired through MavenProvider.JavapBin.
	if runtime.GOOS != "windows" {
		t.Run("end-to-end MavenProvider JavapBin integration", func(t *testing.T) {
			fakeJavap := filepath.Join(t.TempDir(), "fake-javap")
			script := "#!/bin/sh\necho \"public class $4 { /* from-fake-javap */ }\"\n"
			if err := os.WriteFile(fakeJavap, []byte(script), 0o755); err != nil {
				t.Fatalf("write fake-javap: %v", err)
			}
			p, ok := eng.DepsManager().Provider("maven")
			if !ok {
				t.Fatalf("maven provider not registered")
			}
			mp, ok := p.(*deps.MavenProvider)
			if !ok {
				t.Fatalf("unexpected maven provider type %T", p)
			}
			origBin := mp.JavapBin
			mp.JavapBin = fakeJavap
			t.Cleanup(func() { mp.JavapBin = origBin })

			classURI := deps.FormatZipURI(jarPath, "com/example/Greeter.class")
			doc, err := eng.GetOrOpenDocument(classURI)
			if err != nil {
				t.Fatalf("GetOrOpenDocument(e2e fake javap): %v", err)
			}
			t.Cleanup(func() { eng.CloseDocument(classURI) })

			if doc.BinaryFile || !doc.ExternalReadOnly {
				t.Fatalf("expected BinaryFile=false ExternalReadOnly=true, got binary=%v readonly=%v", doc.BinaryFile, doc.ExternalReadOnly)
			}
			if !strings.Contains(doc.Buffer.String(), "public class com.example.Greeter { /* from-fake-javap */ }") {
				t.Errorf("unexpected fake javap output: %q", doc.Buffer.String())
			}
		})
	}
}
