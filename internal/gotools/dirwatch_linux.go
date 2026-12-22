//go:build linux

package gotools

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// DirEventWatch monitors target directories, raw symlink components, critical
// Git HEAD / .git files, and optional shared reftable tables.list files via
// Linux inotify so even sub-millisecond swap-then-restore or
// checkout-then-restore events are synchronously latched by the kernel, while
// proven-unrelated shared reftable updates re-arm cleanly after verification.
type DirEventWatch struct {
	inFD     int
	wakeR    int
	wakeW    int
	eventsCh chan error

	watchedCriticalByPath map[string]*linuxWatchEntry
	sharedSlots           []*linuxSharedSlot

	mu             sync.Mutex
	pendingCond    *sync.Cond
	watches        map[int32]*linuxWatchEntry
	drifted        error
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

type linuxWatchEntry struct {
	path            string
	selfMask        uint32
	childNames      map[string]bool
	childMask       uint32
	watchDirect     bool
	sharedSelfSlot  *linuxSharedSlot
	sharedChildName string
	sharedChildSlot *linuxSharedSlot
}

type linuxSharedSlot struct {
	rawPath   string
	canonPath string
	parentDir string
	baseName  string
	verify    func() error
	fileWD    int32
	fileDev   uint64
	fileIno   uint64
	dirty     bool
	verifying bool
}

const (
	linuxDirSelfMask      = unix.IN_MOVE_SELF | unix.IN_DELETE_SELF | unix.IN_UNMOUNT
	linuxFileSelfMask     = unix.IN_MODIFY | unix.IN_MOVE_SELF | unix.IN_DELETE_SELF | unix.IN_UNMOUNT
	linuxParentMask       = unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_DELETE | unix.IN_CREATE
	linuxSharedParentMask = unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_DELETE | unix.IN_CREATE | unix.IN_CLOSE_WRITE | unix.IN_MODIFY
)

// StartDirEventWatch arms a Linux inotify watcher covering rawDir, canonDir,
// and optional gitHeadPath.
func StartDirEventWatch(rawDir, canonDir, gitHeadPath string) (*DirEventWatch, error) {
	return StartDirEventWatchMulti([]DirWatchTarget{{
		RawDir:      rawDir,
		CanonDir:    canonDir,
		GitHeadPath: gitHeadPath,
		Role:        WatchRoleCritical,
	}})
}

// StartDirEventWatchMulti arms a single Linux inotify watcher across one or
// more role-tagged DirWatchTarget entries.
func StartDirEventWatchMulti(targets []DirWatchTarget) (*DirEventWatch, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("no directory watch targets provided")
	}
	inFD, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("inotify_init1: %w", err)
	}
	var pipeFDs [2]int
	if err := unix.Pipe2(pipeFDs[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		_ = unix.Close(inFD)
		return nil, fmt.Errorf("pipe2: %w", err)
	}
	wakeR, wakeW := pipeFDs[0], pipeFDs[1]

	type pendingSpec struct {
		path            string
		mask            uint32
		selfMask        uint32
		childMask       uint32
		childNames      map[string]bool
		watchDirect     bool
		required        bool
		sharedSelfSlot  *linuxSharedSlot
		sharedChildName string
		sharedChildSlot *linuxSharedSlot
	}
	specsByPath := make(map[string]*pendingSpec)
	var specOrder []string

	ensureSpec := func(p string) *pendingSpec {
		sp, ok := specsByPath[p]
		if !ok {
			sp = &pendingSpec{path: p}
			specsByPath[p] = sp
			specOrder = append(specOrder, p)
		}
		return sp
	}

	mergeSpec := func(p string, selfMask, childMask uint32, childName string, watchDirect, required bool) {
		if p == "" {
			return
		}
		sp := ensureSpec(p)
		sp.selfMask |= selfMask
		sp.childMask |= childMask
		sp.mask |= selfMask | childMask
		if watchDirect {
			sp.watchDirect = true
		}
		if required {
			sp.required = true
		}
		if childName != "" {
			if sp.childNames == nil {
				sp.childNames = make(map[string]bool)
			}
			sp.childNames[childName] = true
		}
	}

	cleanup := func() {
		_ = unix.Close(inFD)
		_ = unix.Close(wakeR)
		_ = unix.Close(wakeW)
	}

	addComponentChain := func(leaf string, leafIsFile bool) (string, error) {
		nodes, resolved, err := collectSymlinkChainWatchPaths(leaf)
		if err != nil {
			return "", err
		}
		for _, node := range nodes {
			if !node.IsSymlink {
				if leafIsFile && node.Path == resolved && !node.IsDir {
					mergeSpec(node.Path, linuxFileSelfMask, 0, "", true, true)
				} else if node.IsDir {
					mergeSpec(node.Path, linuxDirSelfMask, 0, "", true, node.Required)
				}
			}
			if node.Parent != "" && node.Parent != node.Path && node.Base != "" && node.Base != "." && node.Base != "/" {
				req := node.Required
				if leafIsFile && node.Path == resolved {
					req = true
				}
				mergeSpec(node.Parent, 0, linuxParentMask, node.Base, false, req)
			}
		}
		return resolved, nil
	}

	type armedTargetCheck struct {
		raw           string
		canon         string
		headPath      string
		dotGit        string
		canonResolved string
	}
	armedChecks := make([]armedTargetCheck, 0, len(targets))

	// Pass 1: all WatchRoleCritical targets.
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
			canonResolved, err = addComponentChain(canon, false)
			if err != nil {
				cleanup()
				return nil, err
			}
		}
		if raw != "" {
			var err error
			rawResolved, err = addComponentChain(raw, false)
			if err != nil {
				cleanup()
				return nil, err
			}
			if canonResolved != "" && rawResolved != canonResolved {
				cleanup()
				return nil, fmt.Errorf("%w: watch raw dir %q resolved to %q, want %q", ErrDirIdentityDrifted, raw, rawResolved, canonResolved)
			}
		}
		if headPath != "" {
			if _, err := addComponentChain(headPath, true); err != nil {
				cleanup()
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
					if _, err := addComponentChain(dotGit, true); err != nil {
						cleanup()
						return nil, err
					}
				}
			}
		}
		armedChecks = append(armedChecks, armedTargetCheck{
			raw:           raw,
			canon:         canon,
			headPath:      headPath,
			dotGit:        dotGitPath,
			canonResolved: canonResolved,
		})
	}

	// Pass 2: all WatchRoleSharedReftable targets.
	var sharedSlots []*linuxSharedSlot
	sharedByCanon := make(map[string]*linuxSharedSlot)
	for _, target := range targets {
		if target.Role != WatchRoleSharedReftable {
			continue
		}
		rawPath := makeAbsRawWatchPath(target.GitHeadPath)
		if rawPath == "" {
			continue
		}
		if target.VerifyShared == nil {
			cleanup()
			return nil, fmt.Errorf("%w: shared reftable watch target %q missing verifier", ErrDirIdentityDrifted, rawPath)
		}
		nodes, resolved, err := collectSymlinkChainWatchPaths(rawPath)
		if err != nil {
			cleanup()
			return nil, err
		}
		parentDir := filepath.Dir(resolved)
		baseName := filepath.Base(resolved)

		// All ancestor directories and symlink hops stay critical.
		for _, node := range nodes {
			if node.Path == resolved {
				continue
			}
			if !node.IsSymlink && node.IsDir {
				mergeSpec(node.Path, linuxDirSelfMask, 0, "", true, node.Required || node.Path == parentDir)
			}
			if node.Parent != "" && node.Parent != node.Path && node.Base != "" && node.Base != "." && node.Base != "/" {
				mergeSpec(node.Parent, 0, linuxParentMask, node.Base, false, node.Required || node.Path == parentDir)
			}
		}

		// If resolved was ALREADY registered as a critical file, keep it critical.
		if existingLeaf, ok := specsByPath[resolved]; ok && existingLeaf.watchDirect && existingLeaf.sharedSelfSlot == nil {
			continue
		}
		if existing, ok := sharedByCanon[resolved]; ok {
			existing.verify = composeWatchVerifiers(existing.verify, target.VerifyShared)
			continue
		}

		var st unix.Stat_t
		if lErr := unix.Lstat(resolved, &st); lErr != nil {
			cleanup()
			return nil, fmt.Errorf("lstat shared reftable %q: %w", resolved, lErr)
		}
		slot := &linuxSharedSlot{
			rawPath:   rawPath,
			canonPath: resolved,
			parentDir: parentDir,
			baseName:  baseName,
			verify:    target.VerifyShared,
			fileWD:    -1,
			fileDev:   uint64(st.Dev),
			fileIno:   st.Ino,
		}
		sharedByCanon[resolved] = slot
		sharedSlots = append(sharedSlots, slot)

		// Watch parent reftable/ directory: move/delete of parent stays critical,
		// child mutations on baseName trigger shared verification.
		pSpec := ensureSpec(parentDir)
		pSpec.selfMask |= linuxDirSelfMask
		pSpec.mask |= linuxDirSelfMask | linuxSharedParentMask
		pSpec.watchDirect = true
		pSpec.required = true
		pSpec.sharedChildName = baseName
		pSpec.sharedChildSlot = slot

		// Watch tables.list directly as a shared slot (re-armed on rotation).
		lSpec := ensureSpec(resolved)
		lSpec.mask |= linuxFileSelfMask
		lSpec.required = true
		lSpec.sharedSelfSlot = slot
	}

	watches := make(map[int32]*linuxWatchEntry, len(specOrder))
	watchedByPath := make(map[string]*linuxWatchEntry, len(specOrder))

	for _, p := range specOrder {
		sp := specsByPath[p]
		if sp.mask == 0 {
			continue
		}
		wd, addErr := unix.InotifyAddWatch(inFD, sp.path, sp.mask)
		if addErr != nil {
			if !sp.required && (errors.Is(addErr, unix.EACCES) || errors.Is(addErr, unix.EPERM)) {
				continue
			}
			cleanup()
			return nil, fmt.Errorf("inotify_add_watch %q: %w", sp.path, addErr)
		}
		entry, exists := watches[int32(wd)]
		if !exists {
			entry = &linuxWatchEntry{path: sp.path}
			watches[int32(wd)] = entry
		}
		watchedByPath[sp.path] = entry
		entry.selfMask |= sp.selfMask
		entry.childMask |= sp.childMask
		if sp.watchDirect {
			entry.watchDirect = true
		}
		if sp.sharedSelfSlot != nil {
			entry.sharedSelfSlot = sp.sharedSelfSlot
			sp.sharedSelfSlot.fileWD = int32(wd)
		}
		if sp.sharedChildSlot != nil {
			entry.sharedChildName = sp.sharedChildName
			entry.sharedChildSlot = sp.sharedChildSlot
		}
		for name := range sp.childNames {
			if entry.childNames == nil {
				entry.childNames = make(map[string]bool)
			}
			entry.childNames[name] = true
		}
	}

	if len(watches) == 0 {
		cleanup()
		return nil, fmt.Errorf("no valid inotify watches registered")
	}

	verifyChainWatched := func(leaf string) (string, error) {
		nodes, resolved, err := collectSymlinkChainWatchPaths(leaf)
		if err != nil {
			return "", fmt.Errorf("%w: re-verify watch chain %q: %v", ErrDirIdentityDrifted, leaf, err)
		}
		for _, node := range nodes {
			if !node.Required {
				continue
			}
			if node.IsSymlink {
				pEntry, ok := watchedByPath[node.Parent]
				if !ok || pEntry == nil || !pEntry.childNames[node.Base] {
					return "", fmt.Errorf("%w: symlink hop %q not covered by armed inotify watch", ErrDirIdentityDrifted, node.Path)
				}
			} else {
				entry, ok := watchedByPath[node.Path]
				if !ok || entry == nil || !entry.watchDirect {
					return "", fmt.Errorf("%w: watch node %q not covered by armed inotify watch", ErrDirIdentityDrifted, node.Path)
				}
			}
		}
		return resolved, nil
	}
	for _, chk := range armedChecks {
		var postCanon, postRaw string
		if chk.canon != "" {
			var err error
			postCanon, err = verifyChainWatched(chk.canon)
			if err != nil {
				cleanup()
				return nil, err
			}
			if chk.canonResolved != "" && postCanon != chk.canonResolved {
				cleanup()
				return nil, fmt.Errorf("%w: watch canon dir %q drifted during arming (%q -> %q)", ErrDirIdentityDrifted, chk.canon, chk.canonResolved, postCanon)
			}
		}
		if chk.raw != "" {
			var err error
			postRaw, err = verifyChainWatched(chk.raw)
			if err != nil {
				cleanup()
				return nil, err
			}
			if postCanon != "" {
				if postRaw != postCanon {
					cleanup()
					return nil, fmt.Errorf("%w: watch raw dir %q resolved to %q, want %q", ErrDirIdentityDrifted, chk.raw, postRaw, postCanon)
				}
				ri, rErr := os.Stat(chk.raw)
				ci, cErr := os.Stat(chk.canon)
				if rErr != nil || cErr != nil || !os.SameFile(ri, ci) {
					cleanup()
					return nil, fmt.Errorf("%w: watch raw dir %q physical identity diverged from %q during arming", ErrDirIdentityDrifted, chk.raw, chk.canon)
				}
			}
		}
		if chk.headPath != "" {
			if _, err := verifyChainWatched(chk.headPath); err != nil {
				cleanup()
				return nil, err
			}
		}
		if chk.dotGit != "" {
			if _, err := verifyChainWatched(chk.dotGit); err != nil {
				cleanup()
				return nil, err
			}
		}
	}

	w := &DirEventWatch{
		inFD:                  inFD,
		wakeR:                 wakeR,
		wakeW:                 wakeW,
		eventsCh:              make(chan error, 1),
		watchedCriticalByPath: watchedByPath,
		sharedSlots:           sharedSlots,
		watches:               watches,
		verifyWakeCh:          make(chan struct{}, 1),
		verifyDoneCh:          make(chan struct{}),
	}
	w.pendingCond = sync.NewCond(&w.mu)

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

func (w *DirEventWatch) markSharedDirty(slot *linuxSharedSlot) {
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

func (w *DirEventWatch) verifySharedChainAndRearmIfNeeded(slot *linuxSharedSlot, onlyVerifyIfChanged bool) error {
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
			if node.IsSymlink {
				pEntry, ok := w.watchedCriticalByPath[node.Parent]
				if !ok || pEntry == nil || !pEntry.childNames[node.Base] {
					return fmt.Errorf("%w: shared reftable symlink hop %q not covered by armed inotify watch", ErrDirIdentityDrifted, node.Path)
				}
			} else {
				entry, ok := w.watchedCriticalByPath[node.Path]
				if !ok || entry == nil || !entry.watchDirect {
					return fmt.Errorf("%w: shared reftable ancestor %q not covered by armed inotify watch", ErrDirIdentityDrifted, node.Path)
				}
			}
		}

		var st unix.Stat_t
		if lErr := unix.Lstat(resolved, &st); lErr != nil {
			return fmt.Errorf("%w: lstat shared reftable %q: %v", ErrDirIdentityDrifted, resolved, lErr)
		}
		newDev := uint64(st.Dev)
		newIno := st.Ino

		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			return nil
		}
		inFD := w.inFD
		sameInode := slot.fileWD >= 0 && slot.fileDev == newDev && slot.fileIno == newIno
		w.mu.Unlock()

		if sameInode {
			if onlyVerifyIfChanged && attempt == 0 {
				return nil
			}
		} else {
			newWD, addErr := unix.InotifyAddWatch(inFD, resolved, linuxFileSelfMask)
			if addErr != nil {
				return fmt.Errorf("%w: re-arm inotify on shared reftable %q: %v", ErrDirIdentityDrifted, resolved, addErr)
			}
			var oldWD int32 = -1
			w.mu.Lock()
			if w.closed {
				w.mu.Unlock()
				return nil
			}
			oldWD = slot.fileWD
			if oldWD >= 0 && oldWD != int32(newWD) {
				delete(w.watches, oldWD)
			}
			slot.fileWD = int32(newWD)
			slot.fileDev = newDev
			slot.fileIno = newIno
			w.watches[int32(newWD)] = &linuxWatchEntry{
				path:           resolved,
				sharedSelfSlot: slot,
			}
			w.mu.Unlock()
			if oldWD >= 0 && oldWD != int32(newWD) {
				_, _ = unix.InotifyRmWatch(inFD, uint32(oldWD))
			}
		}

		if slot.verify == nil {
			return fmt.Errorf("%w: shared reftable %q missing verifier", ErrDirIdentityDrifted, resolved)
		}
		if vErr := slot.verify(); vErr != nil {
			return wrapDirIdentityDriftErr(vErr)
		}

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
		var slot *linuxSharedSlot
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

func (w *DirEventWatch) drainInotifyFD() error {
	var buf [4096]byte
	for {
		n, err := unix.Read(w.inFD, buf[:])
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				return w.Drifted()
			}
			if errors.Is(err, unix.EINTR) {
				continue
			}
			readErr := fmt.Errorf("%w: inotify read failed: %v", ErrDirIdentityDrifted, err)
			w.latchError(readErr)
			return readErr
		}
		if n <= 0 {
			return w.Drifted()
		}
		var offset uint32
		for offset+unix.SizeofInotifyEvent <= uint32(n) {
			ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[offset]))
			nameStart := offset + unix.SizeofInotifyEvent
			nameEnd := nameStart + ev.Len
			if nameEnd > uint32(n) {
				break
			}
			offset = nameEnd

			if ev.Mask&unix.IN_Q_OVERFLOW != 0 {
				overflowErr := fmt.Errorf("%w: kernel inotify event queue overflowed", ErrDirIdentityDrifted)
				w.latchError(overflowErr)
				return overflowErr
			}

			w.mu.Lock()
			entry, ok := w.watches[ev.Wd]
			var (
				path            string
				watchDirect     bool
				selfMask        uint32
				childMask       uint32
				hasCriticalName bool
				sharedSelfSlot  *linuxSharedSlot
				sharedChildName string
				sharedChildSlot *linuxSharedSlot
			)
			var childName string
			if ok && entry != nil {
				path = entry.path
				watchDirect = entry.watchDirect
				selfMask = entry.selfMask
				childMask = entry.childMask
				sharedSelfSlot = entry.sharedSelfSlot
				sharedChildName = entry.sharedChildName
				sharedChildSlot = entry.sharedChildSlot
				if ev.Len > 0 {
					rawName := buf[nameStart:nameEnd]
					if nul := bytes.IndexByte(rawName, 0); nul >= 0 {
						rawName = rawName[:nul]
					}
					childName = string(rawName)
					if len(entry.childNames) > 0 && entry.childNames[childName] {
						hasCriticalName = true
					}
				}
			}
			w.mu.Unlock()
			if !ok {
				continue
			}

			if sharedSelfSlot != nil {
				w.markSharedDirty(sharedSelfSlot)
				continue
			}
			if watchDirect && ev.Mask&selfMask != 0 {
				err := fmt.Errorf("%w: kernel observed filesystem change (mask=0x%x) on %q", ErrDirIdentityDrifted, ev.Mask, path)
				w.latchError(err)
				return err
			}
			if hasCriticalName && ev.Mask&childMask != 0 {
				err := fmt.Errorf("%w: kernel observed entry change (mask=0x%x) for %q in %q", ErrDirIdentityDrifted, ev.Mask, childName, path)
				w.latchError(err)
				return err
			}
			if sharedChildSlot != nil && childName == sharedChildName && ev.Mask&linuxSharedParentMask != 0 {
				w.markSharedDirty(sharedChildSlot)
			}
		}
	}
}

func (w *DirEventWatch) loop() {
	defer w.wg.Done()
	pfds := []unix.PollFd{
		{Fd: int32(w.inFD), Events: unix.POLLIN},
		{Fd: int32(w.wakeR), Events: unix.POLLIN},
	}
	for {
		pfds[0].Revents = 0
		pfds[1].Revents = 0
		_, err := unix.Poll(pfds, -1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			w.latchError(fmt.Errorf("%w: inotify poll failed: %v", ErrDirIdentityDrifted, err))
			return
		}
		if pfds[0].Revents&(unix.POLLIN|unix.POLLERR|unix.POLLHUP) != 0 {
			if driftErr := w.drainInotifyFD(); driftErr != nil {
				return
			}
		}
		if pfds[1].Revents&unix.POLLIN != 0 {
			return
		}
	}
}

func (w *DirEventWatch) stopLoop() {
	w.stopOnce.Do(func() {
		var b [1]byte
		_, _ = unix.Write(w.wakeW, b[:])
		w.wg.Wait()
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

// Events returns a channel that receives an error immediately if inotify
// reports any critical watched directory/symlink/Git HEAD mutation or if a
// shared reftable update fails proof verification.
func (w *DirEventWatch) Events() <-chan error {
	if w == nil {
		return nil
	}
	return w.eventsCh
}

// Drifted returns any already-latched inotify watch error without blocking.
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

// DrainCheck stops the background poll loop, drains pending inotify events,
// waits for pending shared reftable verifications, and performs a final
// synchronous check on every shared reftable target.
func (w *DirEventWatch) DrainCheck() error {
	if w == nil {
		return nil
	}
	if err := w.Drifted(); err != nil {
		return err
	}
	w.stopLoop()
	if err := w.Drifted(); err != nil {
		return err
	}
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return w.Drifted()
	}
	if err := w.drainInotifyFD(); err != nil {
		return err
	}
	if err := w.WaitPending(); err != nil {
		return err
	}
	w.stopVerifyLoop()
	if err := w.Drifted(); err != nil {
		return err
	}
	for _, slot := range w.sharedSlots {
		if err := w.verifySharedChainAndRearmIfNeeded(slot, false); err != nil {
			w.latchError(err)
			return err
		}
	}
	return w.Drifted()
}

// Close stops both watcher goroutines and closes all inotify and pipe fds.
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
		inFD := w.inFD
		wakeR := w.wakeR
		wakeW := w.wakeW
		w.inFD = -1
		w.wakeR = -1
		w.wakeW = -1
		w.mu.Unlock()

		if inFD >= 0 {
			_ = unix.Close(inFD)
		}
		if wakeR >= 0 {
			_ = unix.Close(wakeR)
		}
		if wakeW >= 0 {
			_ = unix.Close(wakeW)
		}
	})
}
