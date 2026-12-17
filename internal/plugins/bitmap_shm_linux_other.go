//go:build linux && !amd64 && !arm64

package plugins

import "syscall"

// Unsupported Linux architectures cleanly return ENOSYS so allocatePlatformSHM
// falls back to private 0700 file-backed ReadAt (H1).
func allocateLinuxMemfd(_ string, _ int64) (*platformSHM, error) {
	return nil, syscall.ENOSYS
}
