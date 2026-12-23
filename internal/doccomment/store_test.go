package doccomment

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func add(id string) func(*File) {
	return func(f *File) { f.Threads = append(f.Threads, Thread{ID: id}) }
}

func TestStoreRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "doc_comments")
	doc := filepath.Join(t.TempDir(), "a.md")
	if f, err := NewStore(dir).Load(doc); err != nil || len(f.Threads) != 0 || f.Path != doc {
		t.Fatalf("empty document: %+v %v", f, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("reading created the folder")
	}
	want := Thread{ID: "t", Anchor: Anchor{Quote: "无", Start: 3}, Entries: []Entry{{ID: "e", Text: "为什么？"}}, Sessions: map[string]string{"claude_cli": "s-1"}}
	if _, err := NewStore(dir).Update(doc, func(f *File) { f.Threads = append(f.Threads, want) }); err != nil {
		t.Fatal(err)
	}
	f, err := NewStore(dir).Load(doc)
	if err != nil || len(f.Threads) != 1 || f.Threads[0].Entries[0].Text != "为什么？" || f.Threads[0].Sessions["claude_cli"] != "s-1" {
		t.Fatalf("read back %+v %v", f, err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(files) != 1 {
		t.Fatalf("left behind %q", files)
	}
	if info, _ := os.Stat(files[0]); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
}

func TestStoreConcurrentUpdates(t *testing.T) {
	dir, doc := t.TempDir(), filepath.Join(t.TempDir(), "a.md")
	var wg sync.WaitGroup
	for w := range 2 {
		s := NewStore(dir)
		for i := range 20 {
			wg.Go(func() {
				if _, err := s.Update(doc, add(fmt.Sprintf("%d-%d", w, i))); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	if f, err := NewStore(dir).Load(doc); err != nil || len(f.Threads) != 40 {
		t.Fatalf("kept %d of 40 (%v)", len(f.Threads), err)
	}
}

func TestStoreCorruptFile(t *testing.T) {
	dir, doc := t.TempDir(), filepath.Join(t.TempDir(), "a.md")
	s := NewStore(dir)
	if _, err := s.Update(doc, add("t")); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if err := os.WriteFile(files[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(doc); err == nil {
		t.Fatal("Load hid the damage")
	}
	if _, err := s.Update(doc, add("u")); err == nil {
		t.Fatal("Update hid the damage")
	}
	if raw, _ := os.ReadFile(files[0]); string(raw) != "{" {
		t.Fatalf("overwrote the damaged file with %q", raw)
	}
}

func TestStoreRemap(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	s := NewStore(dir)
	old, moved, other := filepath.Join(root, "old", "a.md"), filepath.Join(root, "new", "a.md"), filepath.Join(root, "b.md")
	for _, p := range []string{old, other} {
		if _, err := s.Update(p, add(filepath.Base(p))); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Remap(func(p string) (string, bool) {
		if rest, ok := strings.CutPrefix(p, filepath.Join(root, "old")); ok {
			return filepath.Join(root, "new") + rest, true
		}
		return p, false
	}); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]int{old: 0, moved: 1, other: 1} {
		if f, err := s.Load(p); err != nil || len(f.Threads) != want || f.Path != p {
			t.Errorf("%s: %+v %v", p, f, err)
		}
	}
	if err := NewStore(filepath.Join(dir, "missing")).Remap(func(p string) (string, bool) { return p, false }); err != nil {
		t.Fatalf("no comments yet: %v", err)
	}
}
