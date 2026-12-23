package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gode/internal/engine"
)

func newCodeLinkTestApp(t testing.TB, rels ...string) *App {
	t.Helper()
	root := t.TempDir()
	files := make([]engine.FileEntry, 0, len(rels))
	for _, rel := range rels {
		files = append(files, engine.FileEntry{RelPath: rel, AbsPath: filepath.Join(root, rel)})
	}
	eng, err := engine.New(root, "gui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	return &App{eng: eng, files: files}
}

func TestResolveAICodeLinkMatchesIndexedFiles(t *testing.T) {
	app := newCodeLinkTestApp(t, "a/x/main.go", "b/x/main.go", "b/domain.go", "main.go")
	for code, want := range map[string]string{
		"x/main.go":       "gode-file://a/x/main.go", // the first file listed wins
		"b/x/main.go:7:2": "gode-file://b/x/main.go:7:2",
		"./domain.go:3":   "gode-file://b/domain.go:3",
		"main.go":         "gode-file://a/x/main.go",
		"omain.go":        "", // only whole path elements match
		"fmt.Println":     "",
	} {
		for pass := range 2 { // resolved, then cached
			got, ok := app.resolveAICodeLink(code)
			if got != want || ok != (want != "") {
				t.Errorf("pass %d: resolveAICodeLink(%q) = %q, %v; want %q", pass, code, got, ok, want)
			}
		}
	}
}

func TestResolveAICodeLinkFollowsFileListChanges(t *testing.T) {
	app := newCodeLinkTestApp(t, "old.go")
	if _, ok := app.resolveAICodeLink("new.go"); ok {
		t.Fatal("new.go resolved before it was listed")
	}
	app.files = []engine.FileEntry{{RelPath: "new.go"}}
	if _, ok := app.resolveAICodeLink("new.go"); !ok {
		t.Fatal("new.go did not resolve after the file list changed")
	}
	if _, ok := app.resolveAICodeLink("old.go"); ok {
		t.Fatal("old.go still resolved after it left the file list")
	}
}

func TestResolveAICodeLinkRechecksDisk(t *testing.T) {
	app := newCodeLinkTestApp(t, "main.go")
	if _, ok := app.resolveAICodeLink("gen/out.go"); ok {
		t.Fatal("gen/out.go resolved before it existed")
	}
	path := filepath.Join(app.eng.RootDir(), "gen", "out.go")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("package gen\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := app.resolveAICodeLink("gen/out.go"); ok {
		t.Fatal("gen/out.go was looked up again before its answer expired")
	}
	entry := app.ai.codeLinks.entries["gen/out.go"]
	entry.expires = time.Now().Add(-time.Second)
	app.ai.codeLinks.entries["gen/out.go"] = entry
	if link, ok := app.resolveAICodeLink("gen/out.go"); !ok || link != "gode-file://gen/out.go" {
		t.Fatalf("gen/out.go = %q, %v after it was created", link, ok)
	}
}

// BenchmarkResolveAICodeLinks is one frame of a long conversation: every
// inline code span is resolved again, in a large workspace.
func BenchmarkResolveAICodeLinks(b *testing.B) {
	rels := make([]string, 20000)
	for i := range rels {
		rels[i] = fmt.Sprintf("service%d/internal/pkg%d/file%d.go", i%7, i%300, i)
	}
	app := newCodeLinkTestApp(b, rels...)
	codes := make([]string, 300)
	for i := range codes {
		switch i % 3 {
		case 0:
			codes[i] = fmt.Sprintf("file%d.go:12", i*60)
		case 1:
			codes[i] = fmt.Sprintf("pkg.Symbol%d", i)
		default:
			codes[i] = fmt.Sprintf("missing/dir/file_%d.go", i)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		for _, code := range codes {
			app.resolveAICodeLink(code)
		}
	}
}
