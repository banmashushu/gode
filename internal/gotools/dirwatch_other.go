//go:build !darwin && !linux

package gotools

import (
	"fmt"
	"sync"
)

// DirEventWatch is a fallback watcher on platforms without kqueue or inotify
// (relying on pre-start, periodic, and post-wait DirIdentityGuard while still
// verifying any shared reftable targets synchronously in DrainCheck).
type DirEventWatch struct {
	mu          sync.Mutex
	drifted     error
	sharedSlots []otherSharedSlot
}

type otherSharedSlot struct {
	path   string
	verify func() error
}

// StartDirEventWatch returns a fallback DirEventWatch on unsupported platforms.
func StartDirEventWatch(_, _, _ string) (*DirEventWatch, error) {
	return &DirEventWatch{}, nil
}

// StartDirEventWatchMulti validates shared reftable targets and returns a
// fallback DirEventWatch that runs shared verifiers synchronously on DrainCheck.
func StartDirEventWatchMulti(targets []DirWatchTarget) (*DirEventWatch, error) {
	var slots []otherSharedSlot
	for _, t := range targets {
		if t.Role != WatchRoleSharedReftable || t.GitHeadPath == "" {
			continue
		}
		if t.VerifyShared == nil {
			return nil, fmt.Errorf("%w: shared reftable watch target %q missing verifier", ErrDirIdentityDrifted, t.GitHeadPath)
		}
		slots = append(slots, otherSharedSlot{
			path:   t.GitHeadPath,
			verify: t.VerifyShared,
		})
	}
	return &DirEventWatch{sharedSlots: slots}, nil
}

// Events returns a nil channel on platforms without kernel event watching.
func (w *DirEventWatch) Events() <-chan error { return nil }

// Drifted returns any latched drift error without blocking.
func (w *DirEventWatch) Drifted() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.drifted
}

// VerifyPending always returns false on fallback platforms (no async verifier).
func (w *DirEventWatch) VerifyPending() bool { return false }

// WaitPending returns any latched drift error.
func (w *DirEventWatch) WaitPending() error { return w.Drifted() }

// DrainCheck synchronously verifies every shared reftable target.
func (w *DirEventWatch) DrainCheck() error {
	if w == nil {
		return nil
	}
	if err := w.Drifted(); err != nil {
		return err
	}
	for _, slot := range w.sharedSlots {
		if slot.verify == nil {
			err := fmt.Errorf("%w: shared reftable %q missing verifier", ErrDirIdentityDrifted, slot.path)
			w.mu.Lock()
			if w.drifted == nil {
				w.drifted = err
			}
			w.mu.Unlock()
			return err
		}
		if err := slot.verify(); err != nil {
			wrapped := wrapDirIdentityDriftErr(err)
			w.mu.Lock()
			if w.drifted == nil {
				w.drifted = wrapped
			}
			w.mu.Unlock()
			return wrapped
		}
	}
	return w.Drifted()
}

// Close is a no-op on platforms without kernel event watching.
func (w *DirEventWatch) Close() {}
