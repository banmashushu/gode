//go:build windows

package plugins

import (
	"errors"
	"fmt"
	"io"
	"syscall"
	"unsafe"

	gp "gode/pkg/godeplugin"
)

var (
	kernel32HostSHM        = syscall.NewLazyDLL("kernel32.dll")
	procCreateFileMappingW = kernel32HostSHM.NewProc("CreateFileMappingW")
	procMapViewOfFileHost  = kernel32HostSHM.NewProc("MapViewOfFile")
	procUnmapViewHost      = kernel32HostSHM.NewProc("UnmapViewOfFile")
	procOpenProcess        = kernel32HostSHM.NewProc("OpenProcess")
	procDuplicateHandle    = kernel32HostSHM.NewProc("DuplicateHandle")
	procGetCurrentProcess  = kernel32HostSHM.NewProc("GetCurrentProcess")
)

const (
	winPageReadWrite    = 0x04
	winFileMapRead      = 0x0004
	winFileMapWrite     = 0x0002
	winProcessDupHandle = 0x0040
	winInvalidHandleVal = ^uintptr(0)
)

// platformSHM on Windows uses an anonymous pagefile-backed CreateFileMapping
// (non-inheritable) + DuplicateHandle targeted specifically at the plugin PID,
// and explicitly releases both mapping view and handle on close.
type platformSHM struct {
	mapping  syscall.Handle
	addr     uintptr
	size     int64
	childHnd uint64
}

func allocatePlatformSHM(_ string, totalBytes int64, targetPID int) (*platformSHM, error) {
	if targetPID <= 0 || totalBytes <= 0 {
		return nil, errors.New("invalid target pid or shm size")
	}
	hi := uint32(uint64(totalBytes) >> 32)
	lo := uint32(uint64(totalBytes) & 0xffffffff)
	h, _, err := procCreateFileMappingW.Call(
		winInvalidHandleVal,
		0,
		uintptr(winPageReadWrite),
		uintptr(hi),
		uintptr(lo),
		0,
	)
	if h == 0 {
		return nil, fmt.Errorf("CreateFileMappingW failed: %w", err)
	}
	mapping := syscall.Handle(h)
	addr, _, err := procMapViewOfFileHost.Call(uintptr(mapping), uintptr(winFileMapRead), 0, 0, uintptr(totalBytes))
	if addr == 0 {
		_ = syscall.CloseHandle(mapping)
		return nil, fmt.Errorf("MapViewOfFile failed: %w", err)
	}
	targetProc, _, err := procOpenProcess.Call(uintptr(winProcessDupHandle), 0, uintptr(uint32(targetPID)))
	if targetProc == 0 {
		_, _, _ = procUnmapViewHost.Call(addr)
		_ = syscall.CloseHandle(mapping)
		return nil, fmt.Errorf("OpenProcess failed: %w", err)
	}
	defer syscall.CloseHandle(syscall.Handle(targetProc))

	curProc, _, _ := procGetCurrentProcess.Call()
	var dup syscall.Handle
	ok, _, err := procDuplicateHandle.Call(
		curProc,
		uintptr(mapping),
		targetProc,
		uintptr(unsafe.Pointer(&dup)),
		uintptr(winFileMapWrite),
		0, // non-inheritable
		0,
	)
	if ok == 0 || dup == 0 {
		_, _, _ = procUnmapViewHost.Call(addr)
		_ = syscall.CloseHandle(mapping)
		return nil, fmt.Errorf("DuplicateHandle failed: %w", err)
	}
	return &platformSHM{
		mapping:  mapping,
		addr:     addr,
		size:     totalBytes,
		childHnd: uint64(dup),
	}, nil
}

func (p *platformSHM) attachParams(req *gp.BitmapAttachRequest) {
	req.Kind = gp.BitmapSHMKindWin32
	req.Handle = p.childHnd
}

func (p *platformSHM) readAt(dst []byte, off int64) error {
	if p.addr == 0 {
		return io.ErrClosedPipe
	}
	if off < 0 || off+int64(len(dst)) > p.size {
		return io.ErrUnexpectedEOF
	}
	src := unsafe.Slice((*byte)(unsafe.Pointer(p.addr+uintptr(off))), len(dst))
	copy(dst, src)
	return nil
}

func (p *platformSHM) close() {
	if p.addr != 0 {
		_, _, _ = procUnmapViewHost.Call(p.addr)
		p.addr = 0
	}
	if p.mapping != 0 {
		_ = syscall.CloseHandle(p.mapping)
		p.mapping = 0
	}
}
