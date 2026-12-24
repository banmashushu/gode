package engine

import (
	"os"
	"path/filepath"
	"testing"
)

// Saving replaces the file, so its inode changes. A read at that moment must
// neither drop the open document nor place the file outside the workspace.
func TestReplacingFileKeepsItsDocument(t *testing.T) {
	e, doc := editorFixture(t, "text")
	path := doc.AbsPath
	stop, replaced := make(chan struct{}), make(chan int)
	go func() {
		tmp := filepath.Join(filepath.Dir(path), "new.tmp")
		n := 0
		for {
			select {
			case <-stop:
				replaced <- n
				return
			default:
			}
			// Single failures are expected: Windows refuses to replace a file
			// that is being read, and macOS sometimes reports it missing.
			if os.WriteFile(tmp, []byte("text"), 0600) == nil && os.Rename(tmp, path) == nil {
				n++
			}
		}
	}()
	for i := range 2000 {
		if got, err := e.GetOrOpenDocument(path); err != nil || got != doc {
			t.Errorf("read %d: got another document, %v", i, err)
			break
		}
		if _, ok := pathWithinRootOrCanonical(e.RootDir(), path); !ok {
			t.Errorf("read %d: file is outside the workspace", i)
			break
		}
	}
	close(stop)
	if n := <-replaced; n == 0 && !t.Failed() {
		t.Skip("the file could not be replaced")
	}
}

func TestLeadsToSameFile(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	missing := filepath.Join(dir, "missing")
	for _, tc := range []struct {
		raw, resolved string
		want          bool
	}{{a, a, true}, {a, b, false}, {a, missing, false}, {missing, a, true}} {
		if got := leadsToSameFile(tc.raw, tc.resolved); got != tc.want {
			t.Errorf("%s, %s: got %v", filepath.Base(tc.raw), filepath.Base(tc.resolved), got)
		}
	}
}
