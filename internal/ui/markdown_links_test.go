package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

func checkCodeLink(t *testing.T, opts *markdown.Options, code, want string) {
	t.Helper()
	got, ok := opts.CodeLink(code)
	if got != want || ok != (want != "") {
		t.Fatalf("CodeLink(%q) = (%q, %t), want %q", code, got, ok, want)
	}
}

func TestMarkdownCodeLinkReuse(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"editor", "plugin"} {
		t.Run(kind, func(t *testing.T) {
			a, dir := newMediaTestApp(t, nil)
			t.Cleanup(a.closePlugins)
			oldPath, newPath := filepath.Join(dir, "old.go"), filepath.Join(dir, "new.go")
			if err := os.WriteFile(oldPath, nil, 0600); err != nil {
				t.Fatal(err)
			}
			p := theme.Resolve(theme.Dark, true)
			pt := &pluginDocTab{View: &godeplugin.DocumentView{}}
			options := func() (*markdown.Options, *markdown.Options) {
				if kind == "plugin" {
					return a.ensurePluginMarkdownOptions(ui.Services{}, p, pt)
				}
				o := a.ensureMarkdownOptions(ui.Services{}, p, dir, filepath.Join(dir, "doc.md"))
				return o, o
			}
			body, _ := options()
			checkCodeLink(t, body, "old.go:2", "old.go:2")
			checkCodeLink(t, body, "new.go", "")
			// Change the disk without delivering a workspace refresh. A fresh
			// lookup would now give the opposite answer for both paths.
			if err := os.Rename(oldPath, newPath); err != nil {
				t.Fatal(err)
			}
			_, comment := options()
			checkCodeLink(t, comment, "old.go#L3", "old.go#L3")
			checkCodeLink(t, comment, "new.go:4:2", "")
		})
	}
}

func TestMarkdownLinksResolveOncePerPath(t *testing.T) {
	t.Parallel()
	var cache markdownLinkCache
	var queries []string
	resolve := func(dir, path string) string {
		queries = append(queries, path)
		if path == "src/a.go" {
			return "src/a.go"
		}
		return ""
	}
	now := time.Now()
	for frame := range 241 {
		opts := &markdown.Options{CodeLink: cache.codeLink(now.Add(time.Duration(frame)*time.Millisecond), resolve)}
		checkCodeLink(t, opts, " src/a.go:2:3 ", "src/a.go:2:3")
		checkCodeLink(t, opts, "src/a.go#L9", "src/a.go#L9")
		checkCodeLink(t, opts, "src/%61.go?x=1", "src/%61.go?x=1")
		checkCodeLink(t, opts, "missing.go", "")
		checkCodeLink(t, opts, "missing.go:1", "")
		for _, code := range []string{"", "word", "x / y", "#a.b"} {
			checkCodeLink(t, opts, code, "")
		}
	}
	if !slices.Equal(queries, []string{"src/a.go", "missing.go"}) {
		t.Fatalf("got %d queries for two distinct paths: %v", len(queries), queries)
	}
}

func TestMarkdownLinksRecheckInBatches(t *testing.T) {
	t.Parallel()
	var cache markdownLinkCache
	now := time.Now()
	found, calls := false, 0
	resolve := func(dir, path string) string {
		calls++
		if found {
			return path
		}
		return ""
	}
	paths := make([]string, markdownLinkChecks+1)
	link := cache.codeLink(now, resolve)
	for i := range paths {
		paths[i] = fmt.Sprintf("external/%d.go", i)
		link(paths[i])
	}
	found, calls = true, 0
	for frame := range 2 {
		link = cache.codeLink(now.Add(markdownLinkTTL), resolve)
		before := calls
		for _, path := range paths {
			if _, ok := link(path); frame == 1 && !ok {
				t.Fatalf("still missing %q after recheck", path)
			}
		}
		if calls-before > markdownLinkChecks {
			t.Fatalf("rechecked %d paths in one frame", calls-before)
		}
	}
	if calls != len(paths) {
		t.Fatalf("rechecked %d of %d paths", calls, len(paths))
	}
}

func TestMarkdownLinksOverCapacity(t *testing.T) {
	t.Parallel()
	var cache markdownLinkCache
	now := time.Now()
	calls := 0
	resolve := func(dir, path string) string { calls++; return path }
	for frame := range 2 {
		calls = 0
		link := cache.codeLink(now, resolve)
		for i := range markdownLinkLimit + 1 {
			path := fmt.Sprintf("pkg/%04d.go", i)
			if got, ok := link(path); !ok || got != path {
				t.Fatalf("lost %q under cache pressure", path)
			}
		}
		if len(cache.entries) > markdownLinkLimit {
			t.Fatalf("cache grew to %d entries", len(cache.entries))
		}
		if frame == 1 && calls > markdownLinkLimit/2 {
			t.Fatalf("one extra link caused %d repeated queries", calls)
		}
	}
}

func TestMarkdownLinksTrackWorkspaceFiles(t *testing.T) {
	t.Parallel()
	a, root := newMediaTestApp(t, map[string][]byte{"a.md": nil, "pkg/m.go": nil, "z.md": nil})
	pt := &pluginDocTab{View: &godeplugin.DocumentView{}}
	p := theme.Resolve(theme.Dark, true)
	check := func(m, n string) {
		t.Helper()
		editor := a.ensureMarkdownOptions(ui.Services{}, p, root, filepath.Join(root, "a.md"))
		body, comments := a.ensurePluginMarkdownOptions(ui.Services{}, p, pt)
		for _, opts := range []*markdown.Options{editor, body, comments} {
			checkCodeLink(t, opts, "m.go", m)
			checkCodeLink(t, opts, "n.go", n)
		}
	}
	check("m.go", "")
	// Keep the file count, first and last paths unchanged.
	m, n := filepath.Join(root, "pkg/m.go"), filepath.Join(root, "pkg/n.go")
	if err := os.Rename(m, n); err != nil {
		t.Fatal(err)
	}
	a.refreshFiles()
	check("", "n.go")
	if err := os.WriteFile(m, nil, 0600); err != nil {
		t.Fatal(err)
	}
	a.refreshFiles()
	check("m.go", "n.go")
	if err := os.Remove(n); err != nil {
		t.Fatal(err)
	}
	a.refreshFiles()
	check("m.go", "")
}

func TestMarkdownLinksReopenAndMetadataRefresh(t *testing.T) {
	t.Parallel()
	a, root := newMediaTestApp(t, map[string][]byte{"notes.md": nil})
	doc := filepath.Join(root, "notes.md")
	a.openFileTab(doc)
	opts := func() *markdown.Options {
		return a.ensureMarkdownOptions(ui.Services{}, theme.Resolve(theme.Dark, true), root, doc)
	}
	checkCodeLink(t, opts(), "new.go", "")
	if err := os.WriteFile(filepath.Join(root, "new.go"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	files := slices.Clone(a.files)
	files[0].Errors++
	files[0].Modified = true
	a.setWorkspaceFiles(files)
	checkCodeLink(t, opts(), "new.go", "")
	a.closeTab(doc)
	a.openFileTab(doc)
	checkCodeLink(t, opts(), "new.go", "new.go")
}

func TestMarkdownLinksScopeAndClick(t *testing.T) {
	t.Parallel()
	a, root := newMediaTestApp(t, map[string][]byte{
		"a/doc.md": nil, "b/doc.md": nil, "a/same.txt": []byte("first\nsecond\n"),
	})
	options := func(dir string) *markdown.Options {
		base := filepath.Join(root, dir)
		return a.ensureMarkdownOptions(ui.Services{}, theme.Resolve(theme.Dark, true), base, filepath.Join(base, "doc.md"))
	}
	// Workspace fallback matches a/same.txt in both documents. Click must
	// resolve again and prefer the newly created document-local file.
	checkCodeLink(t, options("a"), "./same.txt", "./same.txt")
	b := options("b")
	checkCodeLink(t, b, "./same.txt", "")
	checkCodeLink(t, b, "same.txt:2:4", "same.txt:2:4")
	target := filepath.Join(root, "b/same.txt")
	if err := os.WriteFile(target, []byte("first\nsecond\n"), 0600); err != nil {
		t.Fatal(err)
	}
	b.OnLink("same.txt:2:4")
	if a.activeAbs != target {
		t.Fatalf("opened %q, want %q", a.activeAbs, target)
	}
	if pos := a.currentTab().editor.CursorPos(); pos.Line != 1 || pos.Col != 3 {
		t.Fatalf("wrong cursor %+v", pos)
	}
}

func TestMarkdownLinksFollowRootsAndWorkspace(t *testing.T) {
	t.Parallel()
	a, root := newMediaTestApp(t, map[string][]byte{"first.txt": nil})
	t.Cleanup(a.closePlugins)
	pt := &pluginDocTab{View: &godeplugin.DocumentView{}}
	p := theme.Resolve(theme.Dark, true)
	options := func() *markdown.Options {
		body, _ := a.ensurePluginMarkdownOptions(ui.Services{}, p, pt)
		return body
	}
	checkCodeLink(t, options(), "first.txt", "first.txt")
	checkCodeLink(t, options(), "other.txt", "")
	other := writeWorkspace(t, map[string]string{"other.txt": "other"})
	// No new file list has arrived yet. The root membership alone changes
	// which paths can be resolved by stat.
	if _, _, err := a.eng.AddWorkspaceRoot(other); err != nil {
		t.Fatal(err)
	}
	checkCodeLink(t, options(), "other.txt", "other.txt")
	if err := a.eng.RemoveWorkspaceRoot(other); err != nil {
		t.Fatal(err)
	}
	checkCodeLink(t, options(), "other.txt", "")
	if a.eng.RootDir() != root {
		t.Fatal("unexpected primary root")
	}
	a.switchWorkspace(other)
	defer a.eng.Close()
	checkCodeLink(t, options(), "first.txt", "")
	checkCodeLink(t, options(), "other.txt", "other.txt")
}
