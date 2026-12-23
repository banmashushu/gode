package doccomment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Store keeps one JSON file per document in a folder.
type Store struct{ dir string }

// Windows of the app have stores of their own over the same files. A shared
// lock keeps their changes apart, and on Windows keeps a file from being
// replaced while it is read.
var mu sync.Mutex

func NewStore(dir string) *Store { return &Store{dir: dir} }

func (s *Store) file(path string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(path)))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:16])+".json")
}

// Load returns the comments of the document at path, none if it has none.
func (s *Store) Load(path string) (File, error) {
	mu.Lock()
	defer mu.Unlock()
	return s.load(path)
}

func (s *Store) load(path string) (File, error) {
	raw, err := os.ReadFile(s.file(path))
	if errors.Is(err, os.ErrNotExist) {
		return File{Path: path}, nil
	}
	if err != nil {
		return File{}, err
	}
	var f File
	if err := json.Unmarshal(raw, &f); err != nil {
		return File{}, fmt.Errorf("%s: %w", s.file(path), err)
	}
	f.Path = path
	return f, nil
}

// Update applies fn to the latest comments of the document at path and
// returns what it saved. A file it cannot read stays as it is.
func (s *Store) Update(path string, fn func(*File)) (File, error) {
	mu.Lock()
	defer mu.Unlock()
	f, err := s.load(path)
	if err != nil {
		return File{}, err
	}
	fn(&f)
	return f, s.save(f)
}

func (s *Store) save(f File) error {
	name := s.file(f.Path)
	if len(f.Threads) == 0 {
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".comments-*.tmp") // 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(raw, '\n'))
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), name)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// Remap moves comments along with documents that fn reports as moved.
func (s *Store) Remap(fn func(path string) (string, bool)) error {
	mu.Lock()
	defer mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var errs error
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		name := filepath.Join(s.dir, entry.Name())
		raw, err := os.ReadFile(name)
		var f File
		if err != nil || json.Unmarshal(raw, &f) != nil {
			continue
		}
		moved, ok := fn(f.Path)
		if !ok || moved == f.Path {
			continue
		}
		to, err := s.load(moved)
		if err == nil {
			to.Threads = append(to.Threads, f.Threads...)
			err = s.save(to)
		}
		if err == nil {
			err = os.Remove(name)
		}
		errs = errors.Join(errs, err)
	}
	return errs
}
