package filereplace

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRenameWaitsForOpenHandle(t *testing.T) {
	dir := t.TempDir()
	tmp, path := filepath.Join(dir, "tmp"), filepath.Join(dir, "target")
	for name, data := range map[string]string{tmp: "new", path: "old"} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	holder, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	time.AfterFunc(40*time.Millisecond, func() { closed <- holder.Close() })

	if err := Rename(tmp, path); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "new" {
		t.Fatalf("content = %q, %v", got, err)
	}
}
