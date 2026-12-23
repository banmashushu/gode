package mcpconfig

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Go opens files on Windows without letting others replace them, so an open
// handle here blocks the write just like another program reading the config.
func TestAtomicWriteWaitsForProgramHoldingFileOpen(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    string
		wantErr error
		want    string
	}{
		{name: "reader closes", want: "new"},
		{name: "writer saves its own change", edit: "changed by another program", wantErr: ErrFileModifiedExternally, want: "changed by another program"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := ReadFileVersion(path)
			if err != nil {
				t.Fatal(err)
			}
			holder, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			released := make(chan error, 1)
			time.AfterFunc(40*time.Millisecond, func() {
				_, werr := holder.WriteString(tc.edit)
				released <- errors.Join(werr, holder.Close())
			})

			_, err = atomicWriteVerified(path, []byte("new"), 0o600, &before, nil)
			if rerr := <-released; rerr != nil {
				t.Fatal(rerr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("write error = %v, want %v", err, tc.wantErr)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("content = %q, want %q", got, tc.want)
			}
		})
	}
}
