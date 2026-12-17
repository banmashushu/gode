//go:build linux

package plugins

import (
	"io"
	"os"
	"path/filepath"

	gp "gode/pkg/godeplugin"
)

type platformSHM struct {
	kind       string
	path       string
	dir        string
	file       *os.File
	removeFile bool
}

func allocatePlatformSHM(bufferID string, totalBytes int64, _ int) (*platformSHM, error) {
	if p, err := allocateLinuxMemfd(bufferID, totalBytes); err == nil {
		return p, nil
	}
	// Fallback on kernels without memfd_create: private 0700 directory +
	// bounded ReadAt (no mmap, zero SIGBUS risk).
	return allocatePrivateFileSHM(bufferID, totalBytes)
}

func allocatePrivateFileSHM(bufferID string, totalBytes int64) (*platformSHM, error) {
	dir, err := os.MkdirTemp("", "gode-shm-*")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	path := filepath.Join(dir, bufferID+".shm")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := f.Truncate(totalBytes); err != nil {
		_ = f.Close()
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &platformSHM{
		kind:       gp.BitmapSHMKindFile,
		path:       path,
		dir:        dir,
		file:       f,
		removeFile: true,
	}, nil
}

func (p *platformSHM) attachParams(req *gp.BitmapAttachRequest) {
	req.Kind = p.kind
	req.Path = p.path
}

func (p *platformSHM) readAt(dst []byte, off int64) error {
	if p.file == nil {
		return io.ErrClosedPipe
	}
	n, err := p.file.ReadAt(dst, off)
	if err != nil {
		return err
	}
	if n != len(dst) {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (p *platformSHM) close() {
	if p.file != nil {
		_ = p.file.Close()
		p.file = nil
	}
	if p.removeFile && p.dir != "" {
		_ = os.RemoveAll(p.dir)
		p.dir = ""
	}
}
