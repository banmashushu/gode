package deps

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func createTestZip(t *testing.T, path string, files map[string][]byte, explicitDirs ...string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create zip %s: %v", path, err)
	}
	zw := zip.NewWriter(f)
	for _, dir := range explicitDirs {
		if _, err := zw.Create(dir); err != nil {
			t.Fatalf("create dir entry %s: %v", dir, err)
		}
	}
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create file entry %s: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("write file entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}
}

func TestZipURIFormatAndParse(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "guava-33.0.jar")
	uri := FormatZipURI(archive, "/com/google/common/Base.java")
	if !IsZipURI(uri) {
		t.Fatalf("IsZipURI(%q) = false, want true", uri)
	}
	if IsZipURI(archive) {
		t.Fatalf("IsZipURI(%q) = true, want false", archive)
	}

	gotArchive, gotInner, ok := ParseZipURI(uri)
	if !ok {
		t.Fatalf("ParseZipURI(%q) failed", uri)
	}
	if gotArchive != filepath.Clean(archive) {
		t.Errorf("archive = %q, want %q", gotArchive, filepath.Clean(archive))
	}
	if gotInner != "com/google/common/Base.java" {
		t.Errorf("inner = %q, want com/google/common/Base.java", gotInner)
	}

	// Root inner path parses cleanly.
	rootURI := FormatZipURI(archive, "")
	_, rootInner, ok := ParseZipURI(rootURI)
	if !ok || rootInner != "" {
		t.Fatalf("ParseZipURI(%q) = (_, %q, %v), want empty inner + ok", rootURI, rootInner, ok)
	}

	// Reject malformed URIs and path traversal attempts.
	badURIs := []string{
		"",
		"/tmp/a.jar!foo.txt",
		"zip:///tmp/a.jar",
		"zip://!foo.txt",
		"zip:///tmp/a.jar!../etc/passwd",
		"zip:///tmp/a.jar!com/../../etc/passwd",
		"zip:///tmp/a.jar!..",
		`zip:///tmp/a.jar!com\..\secret.txt`,
		"zip:///tmp/a.jar!foo\x00bar",
	}
	for _, bad := range badURIs {
		if a, in, ok := ParseZipURI(bad); ok {
			t.Errorf("ParseZipURI(%q) unexpectedly succeeded: (%q, %q)", bad, a, in)
		}
	}
}

func TestListZipDirVirtualDirectoriesAndSorting(t *testing.T) {
	defaultZipCache.clear()
	jarPath := filepath.Join(t.TempDir(), "sample-sources.jar")

	// Intentionally omit explicit directory entries for com/acme/util to verify synthesis,
	// while including an explicit META-INF/ dir entry and a malicious zip-slip entry.
	createTestZip(t, jarPath, map[string][]byte{
		"META-INF/MANIFEST.MF":            []byte("Manifest-Version: 1.0\n"),
		"com/acme/util/Strings.java":      []byte("package com.acme.util;"),
		"com/acme/App.java":               []byte("package com.acme; class App {}"),
		"com/acme/Beta.java":              []byte("package com.acme; class Beta {}"),
		"README.txt":                      []byte("hello"),
		"../../escaped/should-ignore.txt": []byte("nope"),
	}, "META-INF/")

	rootEntries, err := ListZipDir(jarPath, "")
	if err != nil {
		t.Fatalf("ListZipDir root: %v", err)
	}
	// Expect dirs first (META-INF, com), then file (README.txt).
	if len(rootEntries) != 3 {
		t.Fatalf("root len = %d, want 3: %+v", len(rootEntries), rootEntries)
	}
	if !rootEntries[0].IsDir || rootEntries[0].Name != "META-INF" || rootEntries[0].InnerPath != "META-INF" {
		t.Errorf("rootEntries[0] = %+v, want dir META-INF", rootEntries[0])
	}
	if !rootEntries[1].IsDir || rootEntries[1].Name != "com" || rootEntries[1].InnerPath != "com" {
		t.Errorf("rootEntries[1] = %+v, want dir com", rootEntries[1])
	}
	if rootEntries[2].IsDir || rootEntries[2].Name != "README.txt" || rootEntries[2].Size != 5 {
		t.Errorf("rootEntries[2] = %+v, want file README.txt size 5", rootEntries[2])
	}

	// Mutating returned slice must not pollute cache.
	rootEntries[0].Name = "MUTATED"
	rootAgain, err := ListZipDir(jarPath, ".")
	if err != nil || rootAgain[0].Name != "META-INF" {
		t.Fatalf("cache was mutated via returned slice: %+v, err=%v", rootAgain, err)
	}

	// Nested synthesized directory: com/acme (with trailing slash).
	acmeEntries, err := ListZipDir(jarPath, "/com/acme/")
	if err != nil {
		t.Fatalf("ListZipDir com/acme: %v", err)
	}
	if len(acmeEntries) != 3 {
		t.Fatalf("com/acme len = %d, want 3: %+v", len(acmeEntries), acmeEntries)
	}
	if !acmeEntries[0].IsDir || acmeEntries[0].Name != "util" || acmeEntries[0].InnerPath != "com/acme/util" {
		t.Errorf("acmeEntries[0] = %+v, want dir util", acmeEntries[0])
	}
	if acmeEntries[1].IsDir || acmeEntries[1].Name != "App.java" {
		t.Errorf("acmeEntries[1] = %+v, want App.java", acmeEntries[1])
	}
	if acmeEntries[2].IsDir || acmeEntries[2].Name != "Beta.java" {
		t.Errorf("acmeEntries[2] = %+v, want Beta.java", acmeEntries[2])
	}

	// Missing directory returns fs.ErrNotExist.
	if _, err := ListZipDir(jarPath, "com/nonexistent"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected fs.ErrNotExist for missing dir, got %v", err)
	}
	// Traversal prefix rejected.
	if _, err := ListZipDir(jarPath, "com/../../etc"); !errors.Is(err, ErrInvalidZipURI) {
		t.Errorf("expected ErrInvalidZipURI for traversal dirPrefix, got %v", err)
	}
}

func TestReadZipFileAndSizeLimit(t *testing.T) {
	dir := t.TempDir()
	jarPath := filepath.Join(dir, "read.jar")
	wantContent := []byte("package com.acme;\npublic class Hello {}\n")
	createTestZip(t, jarPath, map[string][]byte{
		"com/acme/Hello.java": wantContent,
	}, "com/acme/")

	uri := FormatZipURI(jarPath, "com/acme/Hello.java")
	got, err := ReadZipFile(uri)
	if err != nil {
		t.Fatalf("ReadZipFile(%q): %v", uri, err)
	}
	if !bytes.Equal(got, wantContent) {
		t.Fatalf("ReadZipFile content = %q, want %q", got, wantContent)
	}

	// Missing file returns fs.ErrNotExist.
	if _, err := ReadZipFile(FormatZipURI(jarPath, "com/acme/Missing.java")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected fs.ErrNotExist, got %v", err)
	}
	// Reading a directory entry returns an error.
	if _, err := ReadZipFile(FormatZipURI(jarPath, "com/acme")); err == nil {
		t.Error("expected error reading directory entry")
	}
	// Traversal URI returns ErrInvalidZipURI.
	if _, err := ReadZipFile("zip://" + filepath.ToSlash(jarPath) + "!../secret.txt"); !errors.Is(err, ErrInvalidZipURI) {
		t.Errorf("expected ErrInvalidZipURI, got %v", err)
	}
	// Empty inner path returns ErrInvalidZipURI.
	if _, err := ReadZipFile(FormatZipURI(jarPath, "")); !errors.Is(err, ErrInvalidZipURI) {
		t.Errorf("expected ErrInvalidZipURI for empty inner path, got %v", err)
	}

	// Oversized file (> 10 MiB) is rejected without reading unbounded memory.
	bigJar := filepath.Join(dir, "big.jar")
	bigData := make([]byte, MaxZipReadBytes+1024)
	createTestZip(t, bigJar, map[string][]byte{"huge.bin": bigData})
	if _, err := ReadZipFile(FormatZipURI(bigJar, "huge.bin")); !errors.Is(err, ErrZipFileTooLarge) {
		t.Errorf("expected ErrZipFileTooLarge, got %v", err)
	}
}

func TestZipCacheInvalidationAndLRUCap(t *testing.T) {
	defaultZipCache.clear()
	dir := t.TempDir()

	// Verify cache refreshes when archive changes on disk.
	mutableJar := filepath.Join(dir, "mutable.jar")
	createTestZip(t, mutableJar, map[string][]byte{"a.txt": []byte("v1")})
	entries, err := ListZipDir(mutableJar, "")
	if err != nil || len(entries) != 1 || entries[0].Name != "a.txt" {
		t.Fatalf("initial ListZipDir = (%+v, %v)", entries, err)
	}

	// Rewrite archive with different content & bump mtime explicitly to handle coarse filesystems.
	createTestZip(t, mutableJar, map[string][]byte{
		"a.txt": []byte("v2"),
		"b.txt": []byte("added"),
	})
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(mutableJar, future, future)

	entries, err = ListZipDir(mutableJar, "")
	if err != nil || len(entries) != 2 {
		t.Fatalf("post-update ListZipDir = (%+v, %v), want 2 entries", entries, err)
	}

	// Verify LRU cap of 32 archives.
	defaultZipCache.clear()
	var paths []string
	for i := 0; i < 36; i++ {
		p := filepath.Join(dir, fmt.Sprintf("arc-%02d.jar", i))
		createTestZip(t, p, map[string][]byte{"f.txt": []byte(fmt.Sprintf("%d", i))})
		paths = append(paths, p)
		if _, err := ListZipDir(p, ""); err != nil {
			t.Fatalf("ListZipDir(%s): %v", p, err)
		}
	}
	if got := defaultZipCache.len(); got != zipCacheMaxEntries {
		t.Fatalf("defaultZipCache.len() = %d, want %d", got, zipCacheMaxEntries)
	}

	// Concurrent reads across cached archives under -race.
	var wg sync.WaitGroup
	for _, p := range paths[:8] {
		wg.Add(1)
		go func(jar string) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if _, err := ListZipDir(jar, ""); err != nil {
					t.Errorf("concurrent ListZipDir(%s): %v", jar, err)
				}
				if _, err := ReadZipFile(FormatZipURI(jar, "f.txt")); err != nil {
					t.Errorf("concurrent ReadZipFile(%s): %v", jar, err)
				}
			}
		}(p)
	}
	wg.Wait()
}
