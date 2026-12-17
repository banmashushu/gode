//go:build windows

package godeplugin

import (
	"fmt"
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel32SHM       = syscall.NewLazyDLL("kernel32.dll")
	procMapViewOfFile = kernel32SHM.NewProc("MapViewOfFile")
	procUnmapView     = kernel32SHM.NewProc("UnmapViewOfFile")
)

const fileMapWrite = 0x0002

// shmClientBuffer maps a host-duplicated pagefile-backed Win32 section handle
// and explicitly releases both the view and handle on detach/close.
type shmClientBuffer struct {
	mu        sync.Mutex
	bufferID  string
	viewID    string
	nodeID    string
	slots     int
	slotBytes int
	handle    syscall.Handle
	addr      uintptr
	size      int
	closed    bool
}

func openSHMClientBuffer(req BitmapAttachRequest) (*shmClientBuffer, error) {
	if req.Kind != BitmapSHMKindWin32 || req.Handle == 0 {
		return nil, fmt.Errorf("unsupported windows shm kind %q", req.Kind)
	}
	h := syscall.Handle(req.Handle)
	total := req.Slots * req.SlotBytes
	addr, _, err := procMapViewOfFile.Call(uintptr(h), uintptr(fileMapWrite), 0, 0, uintptr(total))
	if addr == 0 {
		_ = syscall.CloseHandle(h)
		return nil, fmt.Errorf("MapViewOfFile failed: %w", err)
	}
	return &shmClientBuffer{
		bufferID:  req.BufferID,
		viewID:    req.ViewID,
		nodeID:    req.NodeID,
		slots:     req.Slots,
		slotBytes: req.SlotBytes,
		handle:    h,
		addr:      addr,
		size:      total,
	}, nil
}

func (b *shmClientBuffer) WriteSlot(slot int, pix []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.addr == 0 {
		return viewError(CodeExpired, "SHM buffer closed")
	}
	if slot < 0 || slot >= b.slots || len(pix) > b.slotBytes {
		return viewError(CodeValidation, "SHM slot or pixel size out of bounds")
	}
	off := slot * b.slotBytes
	if off+len(pix) > b.size {
		return viewError(CodeValidation, "SHM write out of range")
	}
	dst := unsafe.Slice((*byte)(unsafe.Pointer(b.addr+uintptr(off))), len(pix))
	copy(dst, pix)
	return nil
}

func closeRejectedSHMHandle(req BitmapAttachRequest) {
	if req.Kind == BitmapSHMKindWin32 && req.Handle != 0 {
		_ = syscall.CloseHandle(syscall.Handle(req.Handle))
	}
}

func (b *shmClientBuffer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	if b.addr != 0 {
		_, _, _ = procUnmapView.Call(b.addr)
		b.addr = 0
	}
	if b.handle != 0 {
		_ = syscall.CloseHandle(b.handle)
		b.handle = 0
	}
}
