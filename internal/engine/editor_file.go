package engine

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"gode/internal/fsident"
)

// MaxEditorFileBytes bounds a complete input, serialized output or recovery copy.
const MaxEditorFileBytes = 64 << 20

var (
	ErrEditorFileOwned    = errors.New("file is in use by another editor")
	ErrEditorFileConflict = errors.New("file changed outside the editor")
)

// EditorFile is a revocable, document-scoped lease. Only the host can choose
// the path. The plugin receives a copy of the last committed bytes.
type EditorFile struct {
	engine                    *Engine
	doc                       *Document
	origin                    DocumentOrigin
	openGen                   uint64
	path, target, kind, mount string
	readOnly                  bool

	mu          sync.Mutex
	closing     atomic.Bool
	closed      bool
	info        os.FileInfo
	data        []byte
	guard       *os.File
	paths       editorPathLocks
	commitCheck func() error
	conflicted  bool
}

// editorTarget pins the real parent directory. All IO, including staging and
// replacement, stays relative to this descriptor even if a link is retargeted.
type editorTarget struct {
	*os.Root
	path, mount string
}

func (e *Engine) resolveEditorTarget(path string, create bool) (*editorTarget, error) {
	abs, _, err := e.ensureWithinRoot(path)
	if err != nil {
		return nil, err
	}
	if e.IsExternalPath(abs) {
		return nil, ErrReadOnlyExternal
	}
	var target string
	if create {
		parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
		if err != nil {
			return nil, err
		}
		target = filepath.Join(parent, filepath.Base(abs))
	} else {
		target, err = filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, err
		}
	}
	for _, mount := range e.WorkspaceRoots() {
		base, err := filepath.EvalSymlinks(mount.Dir)
		if err != nil {
			continue
		}
		rel, ok := pathWithinDir(base, target)
		if !ok || rel == "" {
			continue
		}
		if isWorkspaceExternalDepRelPath(base, rel) {
			return nil, ErrReadOnlyExternal
		}
		root, err := os.OpenRoot(base)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		info, err := root.Stat(".")
		if err != nil || !os.SameFile(info, mount.identity) {
			return nil, ErrEditorFileConflict
		}
		dir, err := root.OpenRoot(filepath.Dir(filepath.FromSlash(rel)))
		if err != nil {
			return nil, err
		}
		return &editorTarget{Root: dir, path: target, mount: mount.Dir}, nil
	}
	return nil, ErrReadOnlyExternal
}

func validateEditorData(kind string, data []byte) error {
	if len(data) > MaxEditorFileBytes {
		return errors.New("editor output exceeds size limit")
	}
	switch kind {
	case "text":
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 || IsBinaryBytes(data) {
			return errors.New("editor requires UTF-8 text")
		}
	case "bytes":
	default:
		return fmt.Errorf("unsupported editor source %q", kind)
	}
	return nil
}

func (t *editorTarget) read(writable bool, limit int64) ([]byte, os.FileInfo, error) {
	name := filepath.Base(t.path)
	info, err := t.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, nil, errors.New("editor requires a regular file within the size limit")
	}
	flags := os.O_RDONLY
	if writable {
		if info.Mode().Perm()&0222 == 0 {
			return nil, nil, os.ErrPermission
		}
		flags = os.O_RDWR
	}
	fd, err := t.OpenFile(name, flags, 0)
	if err != nil {
		return nil, nil, err
	}
	defer fd.Close()
	current, err := fd.Stat()
	if err != nil || !os.SameFile(info, current) {
		return nil, nil, ErrEditorFileConflict
	}
	data := make([]byte, info.Size())
	if _, err = io.ReadFull(fd, data); err != nil {
		return nil, nil, err
	}
	after, err := t.Lstat(name)
	if err != nil || !os.SameFile(info, after) || info.Size() != after.Size() ||
		!info.ModTime().Equal(after.ModTime()) || info.Mode() != after.Mode() {
		return nil, nil, ErrEditorFileConflict
	}
	return data, after, nil
}

func (t *editorTarget) guardWriter(name string, want os.FileInfo) (*os.File, error) {
	fd, err := t.Open(name)
	if err != nil {
		return nil, err
	}
	if err = lockEditorFile(fd, true); err == nil {
		if info, statErr := fd.Stat(); statErr != nil || !os.SameFile(want, info) {
			err = ErrEditorFileConflict
		}
	}
	if err != nil {
		fd.Close()
		return nil, err
	}
	return fd, nil
}

// AcquireEditorFile refuses to hand unsaved source edits to a second model.
// To reload a clean document close the previous lease and acquire a new one.
func (e *Engine) AcquireEditorFile(doc *Document, kind string, readOnly bool) (*EditorFile, error) {
	if doc == nil || doc.Buffer == nil || doc.Original == nil || doc.ExternalReadOnly || doc.VirtualURI != "" {
		return nil, ErrReadOnlyExternal
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return nil, ErrEditorFileConflict
	}
	if err := validateEditorData(kind, nil); err != nil {
		return nil, err
	}
	origin := doc.Origin()
	f := &EditorFile{engine: e, doc: doc, origin: origin, openGen: origin.OpenGeneration, path: doc.AbsPath, kind: kind, readOnly: readOnly}
	t, err := e.resolveEditorTarget(f.path, false)
	if err != nil {
		return nil, err
	}
	defer t.Close()
	f.target = t.path
	f.mount = t.mount
	f.mu.Lock()
	defer f.mu.Unlock()
	if err = f.register(); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			f.closeLocked()
		}
	}()
	if err = f.active(false); err != nil {
		return nil, err
	}
	if !readOnly {
		f.paths, err = lockEditorPaths(true, f.target, f.path)
		if err != nil {
			return nil, err
		}
	}
	f.data, f.info, err = t.read(!readOnly, MaxEditorFileBytes)
	if err != nil {
		return nil, err
	}
	if err = validateEditorData(kind, f.data); err != nil {
		return nil, err
	}
	if err = f.active(false); err != nil {
		return nil, err
	}
	if !readOnly {
		f.guard, err = t.guardWriter(filepath.Base(f.target), f.info)
		if err != nil {
			return nil, err
		}
		if err = f.refreshDocuments(false); err != nil {
			return nil, err
		}
	}
	ok = true
	return f, nil
}

func (f *EditorFile) active(write bool) error {
	if f.closed || (write && f.closing.Load()) {
		return os.ErrClosed
	}
	if write && f.readOnly {
		return os.ErrPermission
	}
	e := f.engine
	e.mu.RLock()
	current := e.docs[f.path]
	e.mu.RUnlock()
	e.servicesMu.Lock()
	closed := e.shuttingDown
	e.servicesMu.Unlock()
	if closed || current != f.doc || f.doc.IsDetached() || f.doc.AbsPath != f.path || (f.openGen != 0 && f.doc.OpenGeneration() != f.openGen) {
		return os.ErrClosed
	}
	if f.doc.ExternalReadOnly || f.doc.VirtualURI != "" {
		return ErrReadOnlyExternal
	}
	if f.doc.Buffer.Modified() {
		return fmt.Errorf("%w: unsaved source edits", ErrEditorFileConflict)
	}
	return nil
}

// Bytes never exposes the mutable backing storage or an unconfirmed edit.
func (f *EditorFile) Bytes() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return bytes.Clone(f.data)
}

// UsesMount reports the mount actually authorized for this lease. A file
// displayed under a retained root can be a link into a different mount.
// Use the pinned mount, never re-resolve a link that may have changed.
func (f *EditorFile) UsesMount(dir string) bool {
	return f != nil && f.mount != "" && sameDirPath(f.mount, dir)
}

func (f *EditorFile) Check() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.checkLocked(nil)
	f.conflicted = err != nil
	return err
}

// SetCommitCheck binds the current operation's cancellation and permission
// checks before and after validating the disk baseline. The callback must
// be idempotent. It runs under the lease lock, must not reenter the lease,
// and can be cleared with nil.
func (f *EditorFile) SetCommitCheck(check func() error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.commitCheck = check
	}
}

func (f *EditorFile) mayCommit() error {
	if f.commitCheck != nil {
		if err := f.commitCheck(); err != nil {
			return err
		}
	}
	return f.active(true)
}

func (f *EditorFile) checkLocked(staged *editorTarget) error {
	if err := f.active(false); err != nil {
		return err
	}
	if err := f.engine.verifyDocumentOrigin(f.origin, f.path); err != nil {
		return fmt.Errorf("%w: %w", ErrEditorFileConflict, err)
	}
	t, err := f.engine.resolveEditorTarget(f.path, false)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrEditorFileConflict, err)
	}
	defer t.Close()
	if f.target != t.path {
		return ErrEditorFileConflict
	}
	if staged != nil {
		a, _ := staged.Stat(".")
		b, _ := t.Stat(".")
		if !os.SameFile(a, b) {
			return ErrEditorFileConflict
		}
	}
	data, info, err := t.read(!f.readOnly, MaxEditorFileBytes)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrEditorFileConflict, err)
	}
	if !os.SameFile(f.info, info) || f.info.Mode() != info.Mode() || !bytes.Equal(f.data, data) {
		return ErrEditorFileConflict
	}
	f.info = info
	return nil
}

// stage writes complete private output, syncs and closes it before publication.
// A hard link publishes an export without any possibility of replacing dst.
func (t *editorTarget) stage(data []byte, mode os.FileMode, exclusive bool, beforeCommit func(string, os.FileInfo) error) (os.FileInfo, error) {
	name := ".gode-editor-" + rand.Text()
	fd, err := t.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	defer t.Remove(name)
	if _, err = fd.Write(data); err == nil {
		err = fd.Chmod(mode.Perm())
	}
	if err == nil {
		err = fd.Sync()
	}
	info, statErr := fd.Stat()
	if err = errors.Join(err, statErr, fd.Close()); err != nil {
		return nil, err
	}
	// The last write timestamp can change as the writer closes on Windows.
	staged, err := t.Lstat(name)
	if err != nil || !os.SameFile(info, staged) || info.Size() != staged.Size() {
		return nil, ErrEditorFileConflict
	}
	if err = beforeCommit(name, info); err != nil {
		return nil, err
	}
	tmp, err := t.Lstat(name)
	if err != nil || !os.SameFile(info, tmp) || info.Size() != tmp.Size() || !staged.ModTime().Equal(tmp.ModTime()) {
		return nil, ErrEditorFileConflict
	}
	dst := filepath.Base(t.path)
	if exclusive {
		err = t.Link(name, dst)
	} else {
		err = t.Rename(name, dst)
	}
	if err != nil {
		return nil, err
	}
	return info, nil
}

// Save rechecks the original inode and every byte immediately before rename.
// No error after a successful rename may cause the host to repeat the write.
func (f *EditorFile) Save(data []byte) error {
	f.mu.Lock()
	err := f.saveLocked(data)
	var postCommit error
	if err == nil {
		f.conflicted = false
		postCommit = errors.Join(f.refreshDocuments(true), f.discardBackupLocked())
	} else if errors.Is(err, ErrEditorFileConflict) {
		f.conflicted = true
	}
	f.mu.Unlock()
	if postCommit != nil {
		f.engine.Log("warn", "Editor", "File saved, but source refresh or backup cleanup failed", postCommit.Error())
	}
	if err == nil {
		f.engine.notifyWorkspaceChange(WorkspaceChange{GitChanged: true})
		f.engine.notifyChange()
	}
	return err
}

func (f *EditorFile) saveLocked(data []byte) error {
	if err := f.active(true); err != nil {
		return err
	}
	if err := validateEditorData(f.kind, data); err != nil {
		return err
	}
	t, err := f.engine.resolveEditorTarget(f.path, false)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrEditorFileConflict, err)
	}
	defer t.Close()
	if t.path != f.target {
		return ErrEditorFileConflict
	}
	data = bytes.Clone(data)
	// Hold locks on both inodes across the atomic rename. A second Gode
	// process can never acquire a writable lease in the handoff window.
	var next *os.File
	info, err := t.stage(data, f.info.Mode(), false, func(name string, info os.FileInfo) error {
		if err := f.checkDocuments(); err != nil {
			return err
		}
		next, err = t.guardWriter(name, info)
		if err != nil {
			return err
		}
		// The grant check can wait on another process. Authenticate first,
		// then compare the actual target bytes immediately before rename.
		if err := f.mayCommit(); err != nil {
			return err
		}
		if err := f.checkLocked(t); err != nil {
			return err
		}
		return f.mayCommit()
	})
	if err != nil {
		if next != nil {
			next.Close()
		}
		return err
	}
	f.guard.Close()
	f.guard = next
	if committed, statErr := next.Stat(); statErr == nil {
		info = committed
	}
	f.info, f.data = info, data
	return nil
}

// SaveCopy is host-selected, create-only export. It remains available on
// conflict and never advances the disk baseline or clears the backup.
func (f *EditorFile) SaveCopy(path string, data []byte) error {
	f.mu.Lock()
	err := f.copyLocked(path, data)
	f.mu.Unlock()
	if err == nil {
		f.engine.notifyWorkspaceChange(WorkspaceChange{TreeChanged: true, GitChanged: true})
		f.engine.notifyChange()
	}
	return err
}

func (f *EditorFile) copyLocked(path string, data []byte) error {
	if err := f.active(true); err != nil {
		return err
	}
	if err := validateEditorData(f.kind, data); err != nil {
		return err
	}
	return f.engine.publishEditorCopy(path, f.target, data, f.mayCommit)
}

func (e *Engine) publishEditorCopy(path, source string, data []byte, check func() error) error {
	t, err := e.resolveEditorTarget(path, true)
	if err != nil {
		return err
	}
	defer t.Close()
	if t.path == source {
		return os.ErrExist
	}
	release, err := e.reserveSourceWrite(t.path)
	if err != nil {
		return err
	}
	defer release()
	_, err = t.stage(data, 0600, true, func(string, os.FileInfo) error {
		if err := check(); err != nil {
			return err
		}
		current, err := e.resolveEditorTarget(path, true)
		if err != nil {
			return err
		}
		defer current.Close()
		a, _ := t.Stat(".")
		b, _ := current.Stat(".")
		if t.path != current.path || !os.SameFile(a, b) {
			return ErrEditorFileConflict
		}
		return nil
	})
	return err
}

// Close releases ownership without discarding the last recovery snapshot.
func (f *EditorFile) Close() {
	f.closing.Store(true)
	f.mu.Lock()
	defer f.mu.Unlock()
	defer f.closeLocked()
	// Watchers skip leased files. Consume any missed external update before
	// handing a clean source buffer back to the ordinary editor. The cheap
	// metadata shortcut is only used for close, never for committing edits.
	if f.readOnly || f.active(false) != nil {
		return
	}
	if f.engine.verifyDocumentOrigin(f.origin, f.path) != nil {
		for _, d := range f.documents() {
			d.sourceStale.Store(true)
		}
		return
	}
	info, err := fsident.Stat(f.path)
	if err == nil && !f.conflicted && os.SameFile(f.info, info) && sameEditorStamp(f.info, info) {
		return
	}
	t, err := f.engine.resolveEditorTarget(f.path, false)
	if err == nil {
		defer t.Close()
		if data, info, err := t.read(false, MaxEditorFileBytes); err == nil {
			// The alias may now point at a different authorized resource.
			// Refresh that file's source views, never those of the old target.
			current := EditorFile{doc: f.doc, path: f.path, target: t.path, info: info, data: data}
			if current.refreshDocuments(false) == nil {
				return
			}
		}
	}
	// Missing, unreadable, oversized or newly unauthorized files must never
	// be overwritten by a later Save All using the old source buffer.
	for _, d := range f.documents() {
		d.sourceStale.Store(true)
	}
}

func (f *EditorFile) closeLocked() {
	if !f.closed {
		f.closed = true
		if f.guard != nil {
			f.guard.Close()
		}
		f.paths.close()
		f.data = nil
		f.commitCheck = nil
		f.unregister()
	}
}
