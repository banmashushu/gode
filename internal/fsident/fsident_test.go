package fsident

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPinnedIdentitySurvivesReplacement(t *testing.T) {
	stats := map[string]func(string) (os.FileInfo, error){"Stat": Stat, "Lstat": Lstat}
	creates := map[string]func(string) error{
		"file": func(p string) error { return os.WriteFile(p, []byte("x"), 0o600) },
		"dir":  func(p string) error { return os.Mkdir(p, 0o755) },
	}
	for statName, stat := range stats {
		for kind, create := range creates {
			t.Run(statName+"/"+kind, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "entry")
				if err := create(path); err != nil {
					t.Fatal(err)
				}
				before, err := stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path, path+".aside"); err != nil {
					t.Fatal(err)
				}
				if err := create(path); err != nil {
					t.Fatal(err)
				}
				replaced, err := stat(path)
				if err != nil {
					t.Fatal(err)
				}
				moved, err := stat(path + ".aside")
				if err != nil {
					t.Fatal(err)
				}
				if os.SameFile(before, replaced) {
					t.Fatal("baseline matches the replacement")
				}
				if !os.SameFile(before, moved) {
					t.Fatal("baseline no longer matches the original entry")
				}
			})
		}
	}
}

func TestMissingPathAndNilInfo(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if info, err := Stat(missing); info != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat = %v, %v", info, err)
	}
	if info, err := Lstat(missing); info != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Lstat = %v, %v", info, err)
	}
	if Pin(nil) != nil {
		t.Fatal("Pin(nil) must stay nil")
	}
}
