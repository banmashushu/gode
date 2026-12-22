//go:build darwin

package ai

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// canonicalDarwinPath recovers the filesystem's exact on-disk spelling (case
// and symlinks) using macOS fcntl(F_GETPATH) in O(1), avoiding per-segment
// os.ReadDir walks over large shared directories such as /var/folders/.../T.
func canonicalDarwinPath(path string) (string, bool) {
	cur := filepath.Clean(path)
	var tail []string
	for {
		f, err := os.Open(cur)
		if err == nil {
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
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
