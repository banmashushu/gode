//go:build darwin

package gotools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// DirEventWatch monitors target directories, raw symlink path components,
// critical Git HEAD / .git metadata files, and optional shared reftable
// tables.list files via macOS kqueue EVFILT_VNODE so even sub-millisecond
// swap-then-restore or branch checkout-then-restore events are synchronously
// latched by the kernel, while proven-unrelated shared reftable updates in
// other worktrees re-arm cleanly after verification.
type DirEventWatch struct {
	kq       int
	wakeR    int
	wakeW    int
	eventsCh chan error

	// criticalFDs and criticalVnodes are immutable after StartDirEventWatchMulti.
	criticalFDs    map[int]string
	criticalVnodes map[darwinVnodeKey]bool
	sharedDirFDs   map[int]*darwinSharedSlot
	sharedSlots    []*darwinSharedSlot

	mu             sync.Mutex
	pendingCond    *sync.Cond
	sharedFileFDs  map[int]*darwinSharedSlot
	retiredFDs     map[int]bool
	drifted        error
	loopStopped    bool
	verifyStop     bool
	closed         bool
	verifyWakeCh   chan struct{}
	verifyDoneCh   chan struct{}
	stopOnce       sync.Once
	verifyStopOnce sync.Once
	closeOnce      sync.Once
	wg             sync.WaitGroup
	verifyWG       sync.WaitGroup
}

type darwinVnodeKey struct {
	dev uint64
	ino uint64
}

type darwinWatchedFD struct {
	fd     int
	path   string
	fflags uint32
	vnode  darwinVnodeKey
}

type darwinSharedSlot struct {
	rawPath   string
	canonPath string
	dirPath   string
	dirFD     int
	dirDev    uint64
	dirIno    uint64
	verify    func() error
	fileFD    int
	fileDev   uint64
	fileIno   uint64
	dirty     bool
	verifying bool
}

const (
	darwinDirVnodeFlags       = unix.NOTE_RENAME | unix.NOTE_DELETE | unix.NOTE_REVOKE
	darwinSharedDirVnodeFlags = unix.NOTE_RENAME | unix.NOTE_DELETE | unix.NOTE_REVOKE | unix.NOTE_WRITE
	darwinFileVnodeFlags      = unix.NOTE_WRITE | unix.NOTE_EXTEND | unix.NOTE_RENAME | unix.NOTE_DELETE | unix.NOTE_REVOKE
)

// StartDirEventWatch arms a macOS kqueue EVFILT_VNODE watcher covering rawDir,
// canonDir (and all ancestor components up to /), plus optional gitHeadPath
// (and its enclosing gitDir / .git metadata).
func StartDirEventWatch(rawDir, canonDir, gitHeadPath string) (*DirEventWatch, error) {
	return StartDirEventWatchMulti([]DirWatchTarget{{
		RawDir:      rawDir,
		CanonDir:    canonDir,
		GitHeadPath: gitHeadPath,
		Role:        WatchRoleCritical,
	}})
}

// StartDirEventWatchMulti arms a single macOS kqueue EVFILT_VNODE watcher
// across one or more role-tagged DirWatchTarget entries.
func StartDirEventWatchMulti(targets []DirWatchTarget) (*DirEventWatch, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("no directory watch targets provided")
	}
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, fmt.Errorf("kqueue: %w", err)
	}
	unix.CloseOnExec(kq)

	var pipeFDs [2]int
	if err := unix.Pipe(pipeFDs[:]); err != nil {
		_ = unix.Close(kq)
		return nil, fmt.Errorf("pipe: %w", err)
	}
	wakeR, wakeW := pipeFDs[0], pipeFDs[1]
	unix.CloseOnExec(wakeR)
	unix.CloseOnExec(wakeW)
	if err := unix.SetNonblock(wakeR, true); err != nil {
		_ = unix.Close(wakeR)
		_ = unix.Close(wakeW)
		_ = unix.Close(kq)
		return nil, fmt.Errorf("setnonblock wakeR: %w", err)
	}
	if err := unix.SetNonblock(wakeW, true); err != nil {
		_ = unix.Close(wakeR)
		_ = unix.Close(wakeW)
		_ = unix.Close(kq)
		return nil, fmt.Errorf("setnonblock wakeW: %w", err)
	}

	seenCritical := make(map[darwinVnodeKey]*darwinWatchedFD)
	var orderedCritical []*darwinWatchedFD
	var sharedSlots []*darwinSharedSlot
	sharedByCanon := make(map[string]*darwinSharedSlot)

	cleanupFDs := func() {
		for _, item := range orderedCritical {
			if item.fd >= 0 {
				_ = unix.Close(item.fd)
			}
		}
		for _, slot := range sharedSlots {
			if slot.fileFD >= 0 {
				_ = unix.Close(slot.fileFD)
			}
			if slot.dirFD >= 0 {
				_ = unix.Close(slot.dirFD)
			}
		}
		_ = unix.Close(wakeR)
		_ = unix.Close(wakeW)
		_ = unix.Close(kq)
	}

	openVnode := func(p string, required bool) (fd int, key darwinVnodeKey, skipped bool, err error) {
		fd, openErr := unix.Open(p, unix.O_EVTONLY|unix.O_SYMLINK|unix.O_CLOEXEC, 0)
		if openErr != nil {
			if !required && (errors.Is(openErr, unix.EACCES) || errors.Is(openErr, unix.EPERM)) {
				return -1, darwinVnodeKey{}, true, nil
			}
			return -1, darwinVnodeKey{}, false, fmt.Errorf("open watch target %q: %w", p, openErr)
		}
		var st unix.Stat_t
		if statErr := unix.Fstat(fd, &st); statErr != nil {
			_ = unix.Close(fd)
			if !required && (errors.Is(statErr, unix.EACCES) || errors.Is(statErr, unix.EPERM)) {
				return -1, darwinVnodeKey{}, true, nil
			}
			return -1, darwinVnodeKey{}, false, fmt.Errorf("fstat watch target %q: %w", p, statErr)
		}
		return fd, darwinVnodeKey{dev: uint64(st.Dev), ino: st.Ino}, false, nil
	}

	addCriticalPath := func(p string, fflags uint32, required bool) error {
		if p == "" || p == "/" {
			return nil
		}
		fd, key, skipped, openErr := openVnode(p, required)
		if openErr != nil {
			return openErr
		}
		if skipped {
			return nil
		}
		if existing, ok := seenCritical[key]; ok {
			existing.fflags |= fflags
			_ = unix.Close(fd)
			return nil
		}
		item := &darwinWatchedFD{
			fd:     fd,
			path:   p,
			fflags: fflags,
			vnode:  key,
		}
		seenCritical[key] = item
		orderedCritical = append(orderedCritical, item)
		return nil
	}

	addCriticalChain := func(leaf string, leafIsFile bool) (string, error) {
		nodes, resolved, err := collectSymlinkChainWatchPaths(leaf)
		if err != nil {
			return "", err
		}
		for _, node := range nodes {
			fflags := uint32(darwinDirVnodeFlags)
			req := node.Required
			if leafIsFile && node.Path == resolved && !node.IsDir && !node.IsSymlink {
				fflags = uint32(darwinFileVnodeFlags)
				req = true
			}
			if err := addCriticalPath(node.Path, fflags, req); err != nil {
				return "", err
			}
		}
		return resolved, nil
	}

	type armedCriticalCheck struct {
		raw           string
		canon         string
		headPath      string
		dotGit        string
		canonResolved string
	}
	armedChecks := make([]armedCriticalCheck, 0, len(targets))

	// Pass 1: register all WatchRoleCritical targets first so critical roles
	// always take precedence if any path overlaps.
	for _, target := range targets {
		if target.Role != WatchRoleCritical {
			continue
		}
		canon := makeAbsRawWatchPath(target.CanonDir)
		raw := makeAbsRawWatchPath(target.RawDir)
		headPath := makeAbsRawWatchPath(target.GitHeadPath)

		var canonResolved, rawResolved string
		var dotGitPath string

		if canon != "" {
			var err error
			canonResolved, err = addCriticalChain(canon, false)
			if err != nil {
				cleanupFDs()
				return nil, err
			}
		}
		if raw != "" {
			var err error
			rawResolved, err = addCriticalChain(raw, false)
			if err != nil {
				cleanupFDs()
				return nil, err
			}
			if canonResolved != "" && rawResolved != canonResolved {
				cleanupFDs()
				return nil, fmt.Errorf("%w: watch raw dir %q resolved to %q, want %q", ErrDirIdentityDrifted, raw, rawResolved, canonResolved)
			}
		}
		if headPath != "" {
			if _, err := addCriticalChain(headPath, true); err != nil {
				cleanupFDs()
				return nil, err
			}
			gitBase := canonResolved
			if gitBase == "" {
				gitBase = rawResolved
			}
			if gitBase != "" {
				dotGit := filepath.Join(gitBase, ".git")
				if _, lErr := os.Lstat(dotGit); lErr == nil {
					dotGitPath = dotGit
					if _, err := addCriticalChain(dotGit, true); err != nil {
						cleanupFDs()
						return nil, err
					}
				}
			}
		}
		armedChecks = append(armedChecks, armedCriticalCheck{
			raw:           raw,
			canon:         canon,
			headPath:      headPath,
			dotGit:        dotGitPath,
			canonResolved: canonResolved,
		})
	}

	// Pass 2: register WatchRoleSharedReftable targets. Ancestors and symlink
	// hops remain WatchRoleCritical; the parent reftable/ directory watches
	// DELETE/RENAME/REVOKE as critical and WRITE as shared-verify; tables.list
	// itself watches all mutations as shared-verify.
	for _, target := range targets {
		if target.Role != WatchRoleSharedReftable {
			continue
		}
		rawPath := makeAbsRawWatchPath(target.GitHeadPath)
		if rawPath == "" {
			continue
		}
		if target.VerifyShared == nil {
			cleanupFDs()
			return nil, fmt.Errorf("%w: shared reftable watch target %q missing verifier", ErrDirIdentityDrifted, rawPath)
		}
		nodes, resolved, err := collectSymlinkChainWatchPaths(rawPath)
		if err != nil {
			cleanupFDs()
			return nil, err
		}
		parentDir := filepath.Dir(resolved)
		for _, node := range nodes {
			if node.Path == resolved || node.Path == parentDir {
				continue
			}
			if err := addCriticalPath(node.Path, darwinDirVnodeFlags, node.Required); err != nil {
				cleanupFDs()
				return nil, err
			}
		}

		if existing, ok := sharedByCanon[resolved]; ok {
			existing.verify = composeWatchVerifiers(existing.verify, target.VerifyShared)
			continue
		}

		dirFD, dirKey, _, dirErr := openVnode(parentDir, true)
		if dirErr != nil {
			cleanupFDs()
			return nil, dirErr
		}
		fileFD, fileKey, _, fileErr := openVnode(resolved, true)
		if fileErr != nil {
			_ = unix.Close(dirFD)
			cleanupFDs()
			return nil, fileErr
		}
		// If the exact file vnode was ALREADY registered as critical, keep it
		// critical (fail-closed) and do not downgrade it to shared.
		if _, isCrit := seenCritical[fileKey]; isCrit {
			_ = unix.Close(fileFD)
			_ = unix.Close(dirFD)
			continue
		}
		// If parentDir happened to be registered in seenCritical as a dir,
		// upgrade it into sharedDirFDs (where DELETE/RENAME/REVOKE remain fatal
		// critical drift and NOTE_WRITE triggers shared verification).
		if prevDir, existed := seenCritical[dirKey]; existed {
			delete(seenCritical, dirKey)
			_ = unix.Close(prevDir.fd)
			prevDir.fd = -1
		}

		slot := &darwinSharedSlot{
			rawPath:   rawPath,
			canonPath: resolved,
			dirPath:   parentDir,
			dirFD:     dirFD,
			dirDev:    dirKey.dev,
			dirIno:    dirKey.ino,
			verify:    target.VerifyShared,
			fileFD:    fileFD,
			fileDev:   fileKey.dev,
			fileIno:   fileKey.ino,
		}
		sharedByCanon[resolved] = slot
		sharedSlots = append(sharedSlots, slot)
	}

	// Build kqueue changelist.
	criticalFDs := make(map[int]string, len(orderedCritical))
	criticalVnodes := make(map[darwinVnodeKey]bool, len(seenCritical))
	sharedDirFDs := make(map[int]*darwinSharedSlot, len(sharedSlots))
	sharedFileFDs := make(map[int]*darwinSharedSlot, len(sharedSlots))

	changes := make([]unix.Kevent_t, 0, len(orderedCritical)+len(sharedSlots)*2+1)
	changes = append(changes, unix.Kevent_t{
		Ident:  uint64(wakeR),
		Filter: unix.EVFILT_READ,
		Flags:  unix.EV_ADD | unix.EV_ENABLE | unix.EV_CLEAR,
	})
	for _, item := range orderedCritical {
		if item.fd < 0 {
			continue
		}
		criticalFDs[item.fd] = item.path
		criticalVnodes[item.vnode] = true
		changes = append(changes, unix.Kevent_t{
			Ident:  uint64(item.fd),
			Filter: unix.EVFILT_VNODE,
			Flags:  unix.EV_ADD | unix.EV_ENABLE | unix.EV_CLEAR,
			Fflags: item.fflags,
		})
	}
	for _, slot := range sharedSlots {
		sharedDirFDs[slot.dirFD] = slot
		sharedFileFDs[slot.fileFD] = slot
		changes = append(changes,
			unix.Kevent_t{
				Ident:  uint64(slot.dirFD),
				Filter: unix.EVFILT_VNODE,
				Flags:  unix.EV_ADD | unix.EV_ENABLE | unix.EV_CLEAR,
				Fflags: darwinSharedDirVnodeFlags,
			},
			unix.Kevent_t{
				Ident:  uint64(slot.fileFD),
				Filter: unix.EVFILT_VNODE,
				Flags:  unix.EV_ADD | unix.EV_ENABLE | unix.EV_CLEAR,
				Fflags: darwinFileVnodeFlags,
			},
		)
	}

	if len(criticalFDs) == 0 && len(sharedSlots) == 0 {
		cleanupFDs()
		return nil, fmt.Errorf("no valid directory watch descriptors registered")
	}

	if _, err := unix.Kevent(kq, changes, nil, nil); err != nil {
		cleanupFDs()
		return nil, fmt.Errorf("register kqueue vnode events: %w", err)
	}

	// Post-arming chain verification closing the TOCTOU window during arming.
	sharedDirVnodes := make(map[darwinVnodeKey]bool, len(sharedSlots))
	for _, slot := range sharedSlots {
		sharedDirVnodes[darwinVnodeKey{dev: slot.dirDev, ino: slot.dirIno}] = true
	}
	verifyCriticalChainWatched := func(leaf string) (string, error) {
		nodes, resolved, err := collectSymlinkChainWatchPaths(leaf)
		if err != nil {
			return "", fmt.Errorf("%w: re-verify watch chain %q: %v", ErrDirIdentityDrifted, leaf, err)
		}
		for _, node := range nodes {
			if !node.Required {
				continue
			}
			var st unix.Stat_t
			if lErr := unix.Lstat(node.Path, &st); lErr != nil {
				return "", fmt.Errorf("%w: re-verify watch node %q: %v", ErrDirIdentityDrifted, node.Path, lErr)
			}
			key := darwinVnodeKey{dev: uint64(st.Dev), ino: st.Ino}
			if !criticalVnodes[key] && !sharedDirVnodes[key] {
				return "", fmt.Errorf("%w: watch node %q changed while arming kernel watch", ErrDirIdentityDrifted, node.Path)
			}
		}
		return resolved, nil
	}

	for _, chk := range armedChecks {
		var postCanon, postRaw string
		if chk.canon != "" {
			var err error
			postCanon, err = verifyCriticalChainWatched(chk.canon)
			if err != nil {
				cleanupFDs()
				return nil, err
			}
			if chk.canonResolved != "" && postCanon != chk.canonResolved {
				cleanupFDs()
				return nil, fmt.Errorf("%w: watch canon dir %q drifted during arming (%q -> %q)", ErrDirIdentityDrifted, chk.canon, chk.canonResolved, postCanon)
			}
		}
		if chk.raw != "" {
			var err error
			postRaw, err = verifyCriticalChainWatched(chk.raw)
			if err != nil {
				cleanupFDs()
				return nil, err
			}
			if postCanon != "" {
				if postRaw != postCanon {
					cleanupFDs()
					return nil, fmt.Errorf("%w: watch raw dir %q resolved to %q, want %q", ErrDirIdentityDrifted, chk.raw, postRaw, postCanon)
				}
				ri, rErr := os.Stat(chk.raw)
				ci, cErr := os.Stat(chk.canon)
				if rErr != nil || cErr != nil || !os.SameFile(ri, ci) {
					cleanupFDs()
					return nil, fmt.Errorf("%w: watch raw dir %q physical identity diverged from %q during arming", ErrDirIdentityDrifted, chk.raw, chk.canon)
				}
			}
		}
		if chk.headPath != "" {
			if _, err := verifyCriticalChainWatched(chk.headPath); err != nil {
				cleanupFDs()
				return nil, err
			}
		}
		if chk.dotGit != "" {
			if _, err := verifyCriticalChainWatched(chk.dotGit); err != nil {
				cleanupFDs()
				return nil, err
			}
		}
	}

	w := &DirEventWatch{
		kq:             kq,
		wakeR:          wakeR,
		wakeW:          wakeW,
		eventsCh:       make(chan error, 1),
		criticalFDs:    criticalFDs,
		criticalVnodes: criticalVnodes,
		sharedDirFDs:   sharedDirFDs,
		sharedSlots:    sharedSlots,
		sharedFileFDs:  sharedFileFDs,
		retiredFDs:     make(map[int]bool),
		verifyWakeCh:   make(chan struct{}, 1),
		verifyDoneCh:   make(chan struct{}),
	}
	w.pendingCond = sync.NewCond(&w.mu)

	// Verify shared reftable chains after arming; if tables.list itself rotated
	// during arming, re-arm & verify immediately before returning.
	for _, slot := range sharedSlots {
		if err := w.verifySharedChainAndRearmIfNeeded(slot, true); err != nil {
			w.Close()
			return nil, err
		}
	}

	if len(sharedSlots) > 0 {
		w.verifyWG.Add(1)
		go w.verifyLoop()
	}
	w.wg.Add(1)
	go w.loop()
	return w, nil
}

func formatDarwinVnodeFlags(fflags uint32) string {
	var parts []string
	if fflags&unix.NOTE_DELETE != 0 {
		parts = append(parts, "DELETE")
	}
	if fflags&unix.NOTE_RENAME != 0 {
		parts = append(parts, "RENAME")
	}
	if fflags&unix.NOTE_REVOKE != 0 {
		parts = append(parts, "REVOKE")
	}
	if fflags&unix.NOTE_WRITE != 0 {
		parts = append(parts, "WRITE")
	}
	if fflags&unix.NOTE_EXTEND != 0 {
		parts = append(parts, "EXTEND")
	}
	if len(parts) == 0 {
		return fmt.Sprintf("0x%x", fflags)
	}
	return strings.Join(parts, "|")
}

func (w *DirEventWatch) hasPendingLocked() bool {
	for _, s := range w.sharedSlots {
		if s.dirty || s.verifying {
			return true
		}
	}
	return false
}

func (w *DirEventWatch) latchError(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	first := w.drifted == nil
	if first {
		w.drifted = err
	}
	w.pendingCond.Broadcast()
	w.mu.Unlock()
	if first {
		select {
		case w.eventsCh <- err:
		default:
		}
		select {
		case w.verifyWakeCh <- struct{}{}:
		default:
		}
	}
}

func (w *DirEventWatch) markSharedDirty(slot *darwinSharedSlot) {
	w.mu.Lock()
	if w.drifted == nil && !w.closed && !w.verifyStop {
		slot.dirty = true
	}
	w.mu.Unlock()
	select {
	case w.verifyWakeCh <- struct{}{}:
	default:
	}
}

func (w *DirEventWatch) verifySharedChainAndRearmIfNeeded(slot *darwinSharedSlot, onlyVerifyIfChanged bool) error {
	const maxAttempts = 16
	for attempt := 0; attempt < maxAttempts; attempt++ {
		nodes, resolved, err := collectSymlinkChainWatchPaths(slot.rawPath)
		if err != nil {
			return fmt.Errorf("%w: re-verify shared reftable chain %q: %v", ErrDirIdentityDrifted, slot.rawPath, err)
		}
		if resolved != slot.canonPath {
			return fmt.Errorf("%w: shared reftable path %q drifted (%q -> %q)", ErrDirIdentityDrifted, slot.rawPath, slot.canonPath, resolved)
		}
		for _, node := range nodes {
			if node.Path == resolved || !node.Required {
				continue
			}
			var st unix.Stat_t
			if lErr := unix.Lstat(node.Path, &st); lErr != nil {
				return fmt.Errorf("%w: re-verify shared reftable ancestor %q: %v", ErrDirIdentityDrifted, node.Path, lErr)
			}
			key := darwinVnodeKey{dev: uint64(st.Dev), ino: st.Ino}
			if node.Path == slot.dirPath {
				if key.dev != slot.dirDev || key.ino != slot.dirIno {
					return fmt.Errorf("%w: shared reftable directory %q replaced", ErrDirIdentityDrifted, slot.dirPath)
				}
				continue
			}
			if !w.criticalVnodes[key] {
				return fmt.Errorf("%w: shared reftable ancestor %q changed", ErrDirIdentityDrifted, node.Path)
			}
		}

		// Open current tables.list inode outside w.mu.
		newFD, openErr := unix.Open(resolved, unix.O_EVTONLY|unix.O_SYMLINK|unix.O_CLOEXEC, 0)
		if openErr != nil {
			return fmt.Errorf("%w: reopen shared reftable %q: %v", ErrDirIdentityDrifted, resolved, openErr)
		}
		var st unix.Stat_t
		if statErr := unix.Fstat(newFD, &st); statErr != nil {
			_ = unix.Close(newFD)
			return fmt.Errorf("%w: fstat shared reftable %q: %v", ErrDirIdentityDrifted, resolved, statErr)
		}
		newDev := uint64(st.Dev)
		newIno := st.Ino

		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			_ = unix.Close(newFD)
			return nil
		}
		kq := w.kq
		sameVnode := slot.fileFD >= 0 && slot.fileDev == newDev && slot.fileIno == newIno
		w.mu.Unlock()

		if sameVnode {
			_ = unix.Close(newFD)
			if onlyVerifyIfChanged && attempt == 0 {
				return nil
			}
		} else {
			// Register new inode in kqueue BEFORE verifying so concurrent
			// replacements during verification are guaranteed to fire.
			chg := []unix.Kevent_t{{
				Ident:  uint64(newFD),
				Filter: unix.EVFILT_VNODE,
				Flags:  unix.EV_ADD | unix.EV_ENABLE | unix.EV_CLEAR,
				Fflags: darwinFileVnodeFlags,
			}}
			if _, kErr := unix.Kevent(kq, chg, nil, nil); kErr != nil {
				_ = unix.Close(newFD)
				return fmt.Errorf("%w: re-arm kqueue on shared reftable %q: %v", ErrDirIdentityDrifted, resolved, kErr)
			}
			var oldFD = -1
			w.mu.Lock()
			if w.closed {
				w.mu.Unlock()
				_ = unix.Close(newFD)
				return nil
			}
			oldFD = slot.fileFD
			if oldFD >= 0 {
				delete(w.sharedFileFDs, oldFD)
				w.retiredFDs[oldFD] = true
			}
			slot.fileFD = newFD
			slot.fileDev = newDev
			slot.fileIno = newIno
			delete(w.retiredFDs, newFD)
			w.sharedFileFDs[newFD] = slot
			w.mu.Unlock()
			if oldFD >= 0 {
				_ = unix.Close(oldFD)
			}
		}

		// Run proof verification completely outside w.mu.
		if slot.verify == nil {
			return fmt.Errorf("%w: shared reftable %q missing verifier", ErrDirIdentityDrifted, resolved)
		}
		if vErr := slot.verify(); vErr != nil {
			return wrapDirIdentityDriftErr(vErr)
		}

		// Confirm tables.list did not rotate again while verify() ran.
		var postSt unix.Stat_t
		if lErr := unix.Lstat(resolved, &postSt); lErr != nil {
			return fmt.Errorf("%w: post-verify lstat shared reftable %q: %v", ErrDirIdentityDrifted, resolved, lErr)
		}
		if uint64(postSt.Dev) == newDev && postSt.Ino == newIno {
			return nil
		}
		onlyVerifyIfChanged = false
	}
	return fmt.Errorf("%w: shared reftable %q mutated continuously during verification", ErrDirIdentityDrifted, slot.canonPath)
}

func (w *DirEventWatch) verifyLoop() {
	defer w.verifyWG.Done()
	for {
		var slot *darwinSharedSlot
		w.mu.Lock()
		if w.drifted != nil || w.verifyStop || w.closed {
			for _, s := range w.sharedSlots {
				s.dirty = false
				s.verifying = false
			}
			w.pendingCond.Broadcast()
			w.mu.Unlock()
			return
		}
		for _, s := range w.sharedSlots {
			if s.dirty {
				s.dirty = false
				s.verifying = true
				slot = s
				break
			}
		}
		if slot == nil {
			w.pendingCond.Broadcast()
			w.mu.Unlock()
			select {
			case <-w.verifyWakeCh:
				continue
			case <-w.verifyDoneCh:
				return
			}
		}
		w.mu.Unlock()

		err := w.verifySharedChainAndRearmIfNeeded(slot, false)
		if err != nil {
			w.mu.Lock()
			slot.verifying = false
			w.mu.Unlock()
			w.latchError(err)
			return
		}

		w.mu.Lock()
		slot.verifying = false
		if !w.hasPendingLocked() {
			w.pendingCond.Broadcast()
		}
		w.mu.Unlock()
	}
}

func (w *DirEventWatch) processEvents(evs []unix.Kevent_t) (wakeSeen bool, driftErr error) {
	// Always scan all EVFILT_VNODE events before honoring wakeR so an event
	// delivered in the same Kevent batch as shutdown is never dropped.
	for _, ev := range evs {
		if ev.Filter == unix.EVFILT_VNODE {
			fd := int(ev.Ident)
			if path, ok := w.criticalFDs[fd]; ok {
				err := fmt.Errorf("%w: kernel observed filesystem change (%s) on %q", ErrDirIdentityDrifted, formatDarwinVnodeFlags(ev.Fflags), path)
				w.latchError(err)
				if driftErr == nil {
					driftErr = err
				}
				continue
			}
			if dirSlot, ok := w.sharedDirFDs[fd]; ok {
				if ev.Fflags&darwinDirVnodeFlags != 0 {
					err := fmt.Errorf("%w: kernel observed critical change (%s) on shared reftable dir %q", ErrDirIdentityDrifted, formatDarwinVnodeFlags(ev.Fflags), dirSlot.dirPath)
					w.latchError(err)
					if driftErr == nil {
						driftErr = err
					}
				} else if ev.Fflags&unix.NOTE_WRITE != 0 {
					w.markSharedDirty(dirSlot)
				}
				continue
			}
			w.mu.Lock()
			fileSlot, isSharedFile := w.sharedFileFDs[fd]
			isRetired := w.retiredFDs[fd]
			w.mu.Unlock()
			if isSharedFile {
				w.markSharedDirty(fileSlot)
				continue
			}
			if isRetired {
				continue
			}
			err := fmt.Errorf("%w: kernel observed filesystem change (%s) on fd %d", ErrDirIdentityDrifted, formatDarwinVnodeFlags(ev.Fflags), fd)
			w.latchError(err)
			if driftErr == nil {
				driftErr = err
			}
		} else if ev.Filter == unix.EVFILT_READ && int(ev.Ident) == w.wakeR {
			wakeSeen = true
		}
	}
	return wakeSeen, driftErr
}

func (w *DirEventWatch) loop() {
	defer w.wg.Done()
	var buf [32]unix.Kevent_t
	for {
		n, err := unix.Kevent(w.kq, nil, buf[:], nil)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			w.latchError(fmt.Errorf("%w: kqueue watcher failed: %v", ErrDirIdentityDrifted, err))
			return
		}
		if n <= 0 {
			continue
		}
		wakeSeen, driftErr := w.processEvents(buf[:n])
		if driftErr != nil || wakeSeen {
			return
		}
	}
}

func (w *DirEventWatch) stopLoop() {
	w.stopOnce.Do(func() {
		var b [1]byte
		_, _ = unix.Write(w.wakeW, b[:])
		w.wg.Wait()
		w.mu.Lock()
		w.loopStopped = true
		w.mu.Unlock()
	})
}

func (w *DirEventWatch) stopVerifyLoop() {
	w.verifyStopOnce.Do(func() {
		w.mu.Lock()
		w.verifyStop = true
		w.pendingCond.Broadcast()
		w.mu.Unlock()
		close(w.verifyDoneCh)
		w.verifyWG.Wait()
	})
}

// Events returns a channel that receives an error immediately if the kernel
// reports any critical watched directory/symlink/Git HEAD mutation or if a
// shared reftable update fails proof verification.
func (w *DirEventWatch) Events() <-chan error {
	if w == nil {
		return nil
	}
	return w.eventsCh
}

// Drifted returns any already-latched watch error without blocking.
func (w *DirEventWatch) Drifted() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.drifted
}

// VerifyPending reports whether any shared reftable verification is still
// queued or in flight.
func (w *DirEventWatch) VerifyPending() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hasPendingLocked()
}

// WaitPending blocks until all in-flight shared reftable verifications finish
// (or a fatal drift error is latched) and returns any latched drift error.
func (w *DirEventWatch) WaitPending() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	for w.drifted == nil && !w.closed && !w.verifyStop && w.hasPendingLocked() {
		w.pendingCond.Wait()
	}
	err := w.drifted
	w.mu.Unlock()
	return err
}

// DrainCheck stops the background kqueue loop, drains all queued kernel events,
// waits for all pending shared reftable verifications to finish, and performs
// a final synchronous verification on every shared reftable target.
func (w *DirEventWatch) DrainCheck() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if w.drifted != nil {
		err := w.drifted
		w.mu.Unlock()
		return err
	}
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()

	w.stopLoop()

	if err := w.Drifted(); err != nil {
		return err
	}

	w.mu.Lock()
	if w.closed {
		err := w.drifted
		w.mu.Unlock()
		return err
	}
	kq := w.kq
	w.mu.Unlock()

	var buf [32]unix.Kevent_t
	zero := unix.Timespec{Sec: 0, Nsec: 0}
	for {
		n, err := unix.Kevent(kq, nil, buf[:], &zero)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			drainErr := fmt.Errorf("%w: kqueue drain failed: %v", ErrDirIdentityDrifted, err)
			w.latchError(drainErr)
			return drainErr
		}
		if n <= 0 {
			break
		}
		_, driftErr := w.processEvents(buf[:n])
		if driftErr != nil {
			return driftErr
		}
	}

	// Wait for any pending shared-reftable verifications to drain to 0.
	if err := w.WaitPending(); err != nil {
		return err
	}
	w.stopVerifyLoop()
	if err := w.Drifted(); err != nil {
		return err
	}

	// Final synchronous check on every shared reftable target.
	for _, slot := range w.sharedSlots {
		if err := w.verifySharedChainAndRearmIfNeeded(slot, false); err != nil {
			w.latchError(err)
			return err
		}
	}
	return w.Drifted()
}

// Close stops both watcher goroutines and closes all kqueue, pipe, and vnode fds.
func (w *DirEventWatch) Close() {
	if w == nil {
		return
	}
	w.closeOnce.Do(func() {
		w.stopLoop()
		w.stopVerifyLoop()

		w.mu.Lock()
		w.closed = true
		w.pendingCond.Broadcast()
		kq := w.kq
		wakeR := w.wakeR
		wakeW := w.wakeW
		w.kq = -1
		w.wakeR = -1
		w.wakeW = -1

		var toClose []int
		for fd := range w.criticalFDs {
			if fd >= 0 {
				toClose = append(toClose, fd)
			}
		}
		for _, slot := range w.sharedSlots {
			if slot.dirFD >= 0 {
				toClose = append(toClose, slot.dirFD)
				slot.dirFD = -1
			}
			if slot.fileFD >= 0 {
				toClose = append(toClose, slot.fileFD)
				slot.fileFD = -1
			}
		}
		w.sharedFileFDs = nil
		w.mu.Unlock()

		if kq >= 0 {
			_ = unix.Close(kq)
		}
		if wakeR >= 0 {
			_ = unix.Close(wakeR)
		}
		if wakeW >= 0 {
			_ = unix.Close(wakeW)
		}
		for _, fd := range toClose {
			if fd >= 0 {
				_ = unix.Close(fd)
			}
		}
	})
}
