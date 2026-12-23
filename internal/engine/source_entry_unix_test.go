//go:build !windows

package engine

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"gode/internal/fsident"
)

// A reused inode number is simulated by changing only the modification time.
func TestSameSourceEntryRejectsReplacedSymlinkWithReusedInode(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("missing-target", link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		path string
		want bool
	}{
		{path: link, want: false},
		{path: file, want: true},
	} {
		before, err := fsident.Lstat(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if !sameSourceEntry(before, before) {
			t.Fatalf("%s: unchanged entry must match", tc.path)
		}
		times := []unix.Timeval{{Sec: 1_000_000}, {Sec: 1_000_000}}
		if err := unix.Lutimes(tc.path, times); err != nil {
			t.Fatal(err)
		}
		after, err := os.Lstat(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := sameSourceEntry(before, after); got != tc.want {
			t.Fatalf("%s: sameSourceEntry after mtime change = %v, want %v", tc.path, got, tc.want)
		}
	}
}
