//go:build !windows

package godeplugin

import (
	"fmt"
	"io"
	"os"
	"sync"
)

// shmClientBuffer writes raw premultiplied RGBA8888 frames to a host-owned
// backing file or Linux sealed memfd using bounded WriteAt (zero mmap SIGBUS risk).
type shmClientBuffer struct {
	mu        sync.Mutex
	bufferID  string
	viewID    string
	nodeID    string
	slots     int
	slotBytes int
	file      *os.File
	closed    bool
}

func openSHMClientBuffer(req BitmapAttachRequest) (*shmClientBuffer, error) {
	if req.Kind != BitmapSHMKindFile && req.Kind != BitmapSHMKindMemfd {
		return nil, fmt.Errorf("unsupported unix shm kind %q", req.Kind)
	}
	f, err := os.OpenFile(req.Path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	wantSize := int64(req.Slots) * int64(req.SlotBytes)
	if !fi.Mode().IsRegular() || fi.Size() < wantSize {
		_ = f.Close()
		return nil, fmt.Errorf("invalid shm backing size %d < %d", fi.Size(), wantSize)
	}
	return &shmClientBuffer{
		bufferID:  req.BufferID,
		viewID:    req.ViewID,
		nodeID:    req.NodeID,
		slots:     req.Slots,
		slotBytes: req.SlotBytes,
		file:      f,
	}, nil
}

func (b *shmClientBuffer) WriteSlot(slot int, pix []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.file == nil {
		return viewError(CodeExpired, "SHM buffer closed")
	}
	if slot < 0 || slot >= b.slots || len(pix) > b.slotBytes {
		return viewError(CodeValidation, "SHM slot or pixel size out of bounds")
	}
	off := int64(slot) * int64(b.slotBytes)
	n, err := b.file.WriteAt(pix, off)
	if err != nil {
		return err
	}
	if n != len(pix) {
		return io.ErrShortWrite
	}
	return nil
}

func closeRejectedSHMHandle(_ BitmapAttachRequest) {}

func (b *shmClientBuffer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	if b.file != nil {
		_ = b.file.Close()
		b.file = nil
	}
}
