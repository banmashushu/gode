//go:build darwin

package ai

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
)

var (
	darwinRealpathOnce sync.Once
	darwinRealpathFn   func(path string, resolved *byte) uintptr
)

func loadDarwinRealpath() func(path string, resolved *byte) uintptr {
	darwinRealpathOnce.Do(func() {
		lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return
		}
		sym, err := purego.Dlsym(lib, "realpath")
		if err != nil || sym == 0 {
			return
		}
		var fn func(path string, resolved *byte) uintptr
		purego.RegisterFunc(&fn, sym)
		darwinRealpathFn = fn
	})
	return darwinRealpathFn
}

// darwinCanonicalPath resolves symlinks (including "<symlink>/..") and recovers
// the exact on-disk APFS spelling in O(1) via libSystem's realpath(3) (which
// uses F_GETPATH in the kernel), avoiding O(N log N) os.ReadDir scans over
// large parent directories such as $TMPDIR. It never trims whitespace or
// lexically collapses ".." before symlink resolution.
func darwinCanonicalPath(path string) (string, bool) {
	if path == "" || strings.IndexByte(path, 0) >= 0 {
		return "", false
	}
	fn := loadDarwinRealpath()
	if fn == nil {
		return "", false
	}
	cur := path
	var tail []string
	for {
		info, err := os.Stat(cur)
		if err == nil {
			if !info.IsDir() && !info.Mode().IsRegular() {
				return "", false
			}
			var buf [1024]byte
			res := fn(cur, &buf[0])
			runtime.KeepAlive(&buf)
			if res == 0 {
				return "", false
			}
			n := bytes.IndexByte(buf[:], 0)
			if n <= 0 {
				return "", false
			}
			resolved := string(buf[:n])
			if len(tail) > 0 {
				parts := make([]string, 0, len(tail)+1)
				parts = append(parts, resolved)
				for i := len(tail) - 1; i >= 0; i-- {
					parts = append(parts, tail[i])
				}
				resolved = filepath.Join(parts...)
			}
			return filepath.Clean(resolved), true
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", false
		}
		parent, base, ok := splitRawPathLast(cur)
		if !ok {
			return "", false
		}
		tail = append(tail, base)
		cur = parent
	}
}

// canonicalDarwinPath recovers the filesystem's exact on-disk spelling (case
// and symlinks) using macOS fcntl(F_GETPATH) in O(1), avoiding per-segment
// os.ReadDir walks over large shared directories such as /var/folders/.../T.
func canonicalDarwinPath(path string) (string, bool) {
	if path == "" || strings.IndexByte(path, 0) >= 0 {
		return "", false
	}
	cur := filepath.Clean(path)
	var tail []string
	for {
		info, err := os.Stat(cur)
		if err == nil {
			if !info.IsDir() && !info.Mode().IsRegular() {
				return "", false
			}
			f, openErr := os.Open(cur)
			if openErr != nil {
				return "", false
			}
			var buf [1024]byte // macOS MAXPATHLEN
			_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), uintptr(syscall.F_GETPATH), uintptr(unsafe.Pointer(&buf[0])))
			_ = f.Close()
			if errno == 0 {
				n := bytes.IndexByte(buf[:], 0)
				if n < 0 {
					n = len(buf)
				}
				resolved := filepath.Clean(string(buf[:n]))
				if resolved != "" {
					for i := len(tail) - 1; i >= 0; i-- {
						resolved = filepath.Join(resolved, tail[i])
					}
					return resolved, true
				}
			}
			return "", false
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", false
		}
		parent, base, ok := splitRawPathLast(cur)
		if !ok {
			return "", false
		}
		tail = append(tail, base)
		cur = parent
	}
}
