//go:build linux && (amd64 || arm64)

package plugins

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"

	gp "gode/pkg/godeplugin"
)

const (
	mfdCloexec      = 0x0001
	mfdAllowSealing = 0x0002
	fAddSeals       = 1033
	fSealSeal       = 0x0001
	fSealShrink     = 0x0002
	fSealGrow       = 0x0004
)

func allocateLinuxMemfd(bufferID string, totalBytes int64) (*platformSHM, error) {
	name, err := syscall.BytePtrFromString("gode-shm-" + bufferID)
	if err != nil {
		return nil, err
	}
	fd, _, errno := syscall.Syscall(sysMemfdCreate, uintptr(unsafe.Pointer(name)), uintptr(mfdCloexec|mfdAllowSealing), 0)
	if errno != 0 {
		return nil, errno
	}
	f := os.NewFile(fd, "memfd:"+bufferID)
	if err := f.Truncate(totalBytes); err != nil {
		_ = f.Close()
		return nil, err
	}
	// Seal size immutably (F_SEAL_SHRINK | F_SEAL_GROW | F_SEAL_SEAL) so no peer
	// can ever truncate the buffer.
	_, _, errno = syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), uintptr(fAddSeals), uintptr(fSealShrink|fSealGrow|fSealSeal))
	if errno != 0 {
		_ = f.Close()
		return nil, errno
	}
	return &platformSHM{
		kind: gp.BitmapSHMKindMemfd,
		path: fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), f.Fd()),
		file: f,
	}, nil
}
