package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFinderDirectoryOpensWorkspace(t *testing.T) {
	dir := t.TempDir()
	var opened string
	openFinderItem(dir, func(path string) { opened = path }, func(string, string) { t.Fatal("folder was routed to an editor tab") })
	if opened != dir {
		t.Fatalf("opened folder %q, want %q", opened, dir)
	}
}

func TestFinderLinkToUnopenedProject(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, links := filepath.Join(base, "target project"), filepath.Join(base, "links")
	for _, dir := range []string{filepath.Join(project, "src"), links} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(project, "src", "notes.md")
	for _, p := range []string{file, filepath.Join(project, "go.mod")} {
		if err := os.WriteFile(p, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(links, "my notes.md")
	if err := os.Symlink(file, link); err != nil {
		t.Skipf("file symlinks unavailable: %v", err)
	}
	check := func(wantRoot, wantFile string) {
		t.Helper()
		var root, document string
		openFinderItem(link, func(string) { t.Fatal("file link was routed as a directory") }, func(r, p string) { root, document = r, p })
		if root != wantRoot || document != wantFile {
			t.Fatalf("opened (%q, %q), want (%q, %q)", root, document, wantRoot, wantFile)
		}
	}
	check(project, file)
	if err := os.WriteFile(filepath.Join(links, "go.mod"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	check(links, link)
}
