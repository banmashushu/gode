package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

// EditorRecovery contains host-only metadata. Send Data to a fresh session
// only after checking the user's choice, provider, version, kind and Conflict.
type EditorRecovery struct {
	checksum                         [sha256.Size]byte // Includes the source baseline and physical target key.
	Provider, Version, StateID, Kind string
	SavedAt                          time.Time
	Data                             []byte `json:"-"`
	Conflict                         bool   `json:"-"`
}

// Store metadata and output together so a crash cannot pair bytes from one
// edit with a different state. The digest covers both header and raw payload.
type recoveryHeader struct {
	EditorRecovery
	Format                int
	Key, Source, Identity string
}

const maxRecoveryHeader = 16 << 10

func editorPrivateDirectory(name string, create bool) (*os.Root, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	base, err := os.OpenRoot(home)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	dir := filepath.Join(".config", "gode", name)
	if create {
		if err := base.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	info, err := base.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, os.ErrPermission
	}
	return base.OpenRoot(dir)
}

func recoveryTarget(target string, create bool) (*editorTarget, error) {
	root, err := editorPrivateDirectory("editor-recovery", create)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		target = strings.ToLower(target)
	}
	return &editorTarget{Root: root, path: fmt.Sprintf("%x.snapshot", sha256.Sum256([]byte(target)))}, nil
}

func (h *recoveryHeader) valid() bool {
	for _, s := range []string{h.Provider, h.Version, h.StateID} {
		if !utf8.ValidString(s) || strings.TrimSpace(s) == "" {
			return false
		}
	}
	return h.Format == 1 && !h.SavedAt.IsZero() && len(h.Source) == 2*sha256.Size && h.Identity != ""
}

// Backup is deliberately allowed after a disk conflict. It always records the
// original disk baseline, never the competing external version.
func (f *EditorFile) Backup(data []byte, provider, version, stateID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.active(true); err != nil {
		return err
	}
	if err := validateEditorData(f.kind, data); err != nil {
		return err
	}
	t, err := recoveryTarget(f.target, true)
	if err != nil {
		return err
	}
	defer t.Close()
	h := recoveryHeader{
		EditorRecovery: EditorRecovery{Provider: provider, Version: version, StateID: stateID, Kind: f.kind, SavedAt: time.Now().UTC()},
		Format:         1,
		Key:            t.path,
		Source:         fmt.Sprintf("%x", sha256.Sum256(f.data)),
		Identity:       editorFileIdentity(f.info),
	}
	header, err := json.Marshal(h)
	if err != nil || !h.valid() || len(header) > maxRecoveryHeader {
		return errors.New("invalid editor recovery metadata")
	}
	raw := make([]byte, sha256.Size, sha256.Size+len(header)+1+len(data))
	raw = append(raw, header...)
	raw = append(raw, '\n')
	raw = append(raw, data...)
	digest := sha256.Sum256(raw[sha256.Size:])
	copy(raw, digest[:])
	_, err = t.stage(raw, 0600, false, func(string, os.FileInfo) error { return f.mayCommit() })
	return err
}

func loadEditorRecovery(target string) (*recoveryHeader, error) {
	t, err := recoveryTarget(target, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer t.Close()
	raw, _, err := t.read(false, MaxEditorFileBytes+maxRecoveryHeader+1+sha256.Size)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	invalid := errors.New("invalid editor recovery snapshot")
	if len(raw) < sha256.Size {
		return nil, invalid
	}
	body := raw[sha256.Size:]
	digest := sha256.Sum256(body)
	if !bytes.Equal(raw[:sha256.Size], digest[:]) {
		return nil, invalid
	}
	header, data, ok := bytes.Cut(body, []byte{'\n'})
	var h recoveryHeader
	if !ok || len(header) > maxRecoveryHeader || json.Unmarshal(header, &h) != nil || !h.valid() || h.Key != t.path || validateEditorData(h.Kind, data) != nil {
		return nil, invalid
	}
	h.Data = data
	h.checksum = digest
	return &h, nil
}

func (h *recoveryHeader) matches(data []byte, info os.FileInfo) bool {
	return h.Source == fmt.Sprintf("%x", sha256.Sum256(data)) && h.Identity == editorFileIdentity(info)
}

// EditorRecovery permits discovery before starting a plugin. No snapshot
// means no read of the source file or creation of a private directory.
func (e *Engine) EditorRecovery(doc *Document) (*EditorRecovery, error) {
	t, err := e.recoverySource(doc)
	if err != nil {
		return nil, err
	}
	defer t.Close()
	h, err := loadEditorRecovery(t.path)
	if h == nil || err != nil {
		return nil, err
	}
	data, info, err := t.read(false, MaxEditorFileBytes)
	h.Conflict = err != nil || !h.matches(data, info)
	return &h.EditorRecovery, nil
}

func (e *Engine) recoverySource(doc *Document) (*editorTarget, error) {
	if doc == nil || doc.ExternalReadOnly || doc.VirtualURI != "" {
		return nil, ErrReadOnlyExternal
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return nil, os.ErrClosed
	}
	doc.mu.Lock()
	path := doc.AbsPath
	doc.mu.Unlock()
	e.mu.RLock()
	current := e.docs[path]
	e.mu.RUnlock()
	e.servicesMu.Lock()
	closed := e.shuttingDown
	e.servicesMu.Unlock()
	if current != doc || closed {
		return nil, os.ErrClosed
	}
	t, err := e.resolveEditorTarget(path, false)
	if errors.Is(err, os.ErrNotExist) {
		return e.resolveEditorTarget(path, true)
	}
	return t, err
}

func (e *Engine) selectedRecovery(doc *Document, expected *EditorRecovery) (string, []byte, error) {
	t, err := e.recoverySource(doc)
	if err != nil {
		return "", nil, err
	}
	defer t.Close()
	h, err := loadEditorRecovery(t.path)
	if err != nil {
		return "", nil, err
	}
	if expected == nil || h == nil || h.checksum != expected.checksum || h.Provider != expected.Provider || h.Version != expected.Version ||
		h.StateID != expected.StateID || h.Kind != expected.Kind || !h.SavedAt.Equal(expected.SavedAt) ||
		!bytes.Equal(h.Data, expected.Data) {
		return "", nil, ErrEditorFileConflict
	}
	return t.path, h.Data, nil
}

// ExportEditorRecovery is a host-only operation on a previously displayed
// snapshot. The original need not be writable, parseable or even present.
func (e *Engine) ExportEditorRecovery(doc *Document, expected *EditorRecovery, path string) error {
	source, data, err := e.selectedRecovery(doc, expected)
	if err != nil {
		return err
	}
	err = e.publishEditorCopy(path, source, data, func() error {
		current, _, err := e.selectedRecovery(doc, expected)
		if err != nil {
			return err
		}
		if current != source {
			return ErrEditorFileConflict
		}
		return nil
	})
	if err == nil {
		e.notifyWorkspaceChange(WorkspaceChange{TreeChanged: true, GitChanged: true})
		e.notifyChange()
	}
	return err
}

// DiscardEditorRecovery refuses to delete another session's live backup,
// even if a second window is showing the same snapshot.
func (e *Engine) DiscardEditorRecovery(doc *Document, expected *EditorRecovery) error {
	t, err := e.recoverySource(doc)
	if err != nil {
		return err
	}
	defer t.Close()
	if e.EditorFileOwned(t.path) {
		return ErrEditorFileOwned
	}
	locks, err := lockEditorPaths(true, t.path)
	if err != nil {
		return err
	}
	defer locks.close()
	current, _, err := e.selectedRecovery(doc, expected)
	if err != nil {
		return err
	}
	if current != t.path {
		return ErrEditorFileConflict
	}
	return removeRecovery(t.path)
}

func (f *EditorFile) Recovery() (*EditorRecovery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.active(false); err != nil {
		return nil, err
	}
	h, err := loadEditorRecovery(f.target)
	if h == nil || err != nil {
		return nil, err
	}
	h.Conflict = !h.matches(f.data, f.info) || f.checkLocked(nil) != nil
	return &h.EditorRecovery, nil
}

func (f *EditorFile) DiscardBackup() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.active(true); err != nil {
		return err
	}
	return f.discardBackupLocked()
}

func (f *EditorFile) discardBackupLocked() error {
	return removeRecovery(f.target)
}

func removeRecovery(target string) error {
	t, err := recoveryTarget(target, false)
	if err == nil {
		defer t.Close()
		err = t.Remove(t.path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
