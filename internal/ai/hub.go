package ai

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"gode/internal/config"
)

var (
	// ErrVersionConflict indicates an optimistic concurrency check failed or a
	// stale TargetSpec version attempted to overwrite a newer version of the same run.
	ErrVersionConflict = errors.New("target spec version conflict")
	// ErrInvalidTargetSpec indicates a nil TargetSpec or empty TargetID.
	ErrInvalidTargetSpec = errors.New("invalid target spec")
)

// WindowAttention summarizes blocking user-attention items owned by one IDE window.
type WindowAttention struct {
	WindowID            string            `json:"window_id"`
	Epoch               uint64            `json:"epoch,omitempty"`
	PendingApprovals    int               `json:"pending_approvals"`
	PendingQuestions    int               `json:"pending_questions"`
	SnoozedApprovals    int               `json:"snoozed_approvals,omitempty"`
	SnoozedQuestions    int               `json:"snoozed_questions,omitempty"`
	SnoozedCount        int               `json:"snoozed_count"`
	BlockedSessions     map[string]string `json:"blocked_sessions,omitempty"`      // sessionID -> "approval" | "question" | "approval_snoozed" | "question_snoozed" (legacy: "snoozed")
	BlockedSessionRepos map[string]string `json:"blocked_session_repos,omitempty"` // sessionID -> canonical repo root
}

// Clone returns a deep copy of WindowAttention.
func (a WindowAttention) Clone() WindowAttention {
	cp := a
	if a.BlockedSessions != nil {
		cp.BlockedSessions = maps.Clone(a.BlockedSessions)
	}
	if a.BlockedSessionRepos != nil {
		cp.BlockedSessionRepos = maps.Clone(a.BlockedSessionRepos)
	}
	return cp
}

func windowAttentionEqual(a, b WindowAttention) bool {
	return a.WindowID == b.WindowID &&
		a.PendingApprovals == b.PendingApprovals &&
		a.PendingQuestions == b.PendingQuestions &&
		a.SnoozedApprovals == b.SnoozedApprovals &&
		a.SnoozedQuestions == b.SnoozedQuestions &&
		a.SnoozedCount == b.SnoozedCount &&
		maps.Equal(a.BlockedSessions, b.BlockedSessions) &&
		maps.Equal(a.BlockedSessionRepos, b.BlockedSessionRepos)
}

type persistedHubTargets struct {
	Targets []*TargetSpec `json:"targets"`
}

// Hub is the process-level multi-agent coordination store shared across IDE
// windows. It tracks open window ownership, TargetSpecs, the LiveWriteScheduler,
// and the DelegationService.
type Hub struct {
	mu                   sync.RWMutex
	persistDir           string
	targets              map[string]*TargetSpec
	windowRoots          map[string][]string        // windowID -> sorted canonical roots
	windowPrimaryRoot    map[string]string          // windowID -> canonical primary root
	windowOrder          []string                   // deterministic registration order for tie-breaking
	windowEpochSeq       uint64                     // monotonic registration/publish epoch generator
	windowEpochs         map[string]uint64          // active live registration epoch per windowID
	windowEpochCounts    map[string]uint64          // per-window count of assigned/rotated epochs
	epochProtocolWindows map[string]bool            // windows that use epoch protocol, rotated, or unregistered
	unregisteredWindows  map[string]uint64          // highest unregistered epoch per windowID
	ownershipEpoch       uint64                     // monotonic counter bumped whenever window ownership/roots change
	rootOwnerSeq         uint64                     // monotonic sequence bumped per root when its effective owner changes
	rootTouchEpochs      map[string]uint64          // canonical root -> latest rootOwnerSeq when its effective owner changed
	windowAttentions     map[string]WindowAttention // windowID -> latest attention summary
	scheduler            *LiveWriteScheduler
	delegations          *DelegationService
	nextListenerID       uint64
	listeners            map[uint64]func()
}

var (
	globalHubMu   sync.RWMutex
	globalHubInst *Hub
)

// GlobalHub returns the process-wide default Hub instance backed by
// ~/.config/gode/ai_hub.
func GlobalHub() *Hub {
	globalHubMu.RLock()
	inst := globalHubInst
	globalHubMu.RUnlock()
	if inst != nil {
		return inst
	}
	globalHubMu.Lock()
	defer globalHubMu.Unlock()
	if globalHubInst == nil {
		dir := filepath.Join(filepath.Dir(config.DefaultPath()), "ai_hub")
		globalHubInst = NewHub(dir)
	}
	return globalHubInst
}

// SetGlobalHubForTest swaps the process-wide GlobalHub instance for isolated
// tests and returns a restore function suitable for t.Cleanup.
func SetGlobalHubForTest(h *Hub) func() {
	globalHubMu.Lock()
	prev := globalHubInst
	globalHubInst = h
	globalHubMu.Unlock()
	return func() {
		globalHubMu.Lock()
		globalHubInst = prev
		globalHubMu.Unlock()
	}
}

// NewHub creates a new Hub. When persistDir is non-empty, TargetSpecs are
// loaded from and atomically persisted to <persistDir>/targets.json and
// DelegationService persists to <persistDir>/delegations.json.
func NewHub(persistDir string) *Hub {
	dir := strings.TrimSpace(persistDir)
	h := &Hub{
		persistDir:           dir,
		targets:              make(map[string]*TargetSpec),
		windowRoots:          make(map[string][]string),
		windowPrimaryRoot:    make(map[string]string),
		windowEpochs:         make(map[string]uint64),
		windowEpochCounts:    make(map[string]uint64),
		epochProtocolWindows: make(map[string]bool),
		unregisteredWindows:  make(map[string]uint64),
		rootTouchEpochs:      make(map[string]uint64),
		windowAttentions:     make(map[string]WindowAttention),
		scheduler:            NewLiveWriteScheduler(),
		delegations:          NewDelegationService(dir),
		listeners:            make(map[uint64]func()),
	}
	if h.persistDir != "" {
		h.loadTargetsLocked()
	}
	return h
}

func (h *Hub) targetsPath() string {
	return filepath.Join(h.persistDir, "targets.json")
}

func (h *Hub) loadTargetsLocked() {
	var state persistedHubTargets
	if err := readHubJSONFile(h.targetsPath(), &state); err != nil {
		if os.IsNotExist(err) {
			return
		}
		return
	}
	now := time.Now()
	reconciled := false
	for _, spec := range state.Targets {
		if spec == nil || strings.TrimSpace(spec.TargetID) == "" {
			continue
		}
		cp := spec.Clone()
		cp.TargetID = strings.TrimSpace(cp.TargetID)
		// Reconcile any active, queued, verifying, or cleanup-pending targets left
		// behind by a previous process: no goroutine from the exited process is
		// running them anymore, and startup never auto-deletes worktrees.
		changed := false
		if cp.ExecState.IsActive() || cp.ExecState == ExecQueued {
			cp.ExecState = ExecInterrupted
			changed = true
		}
		if cp.VerifyState == VerifyVerifying {
			cp.VerifyState = VerifyStale
			cp.ActiveVerifyOpID = ""
			cp.LastVerifySnapshot = nil
			cp.BaseIntegrated = nil
			changed = true
		} else if cp.ActiveVerifyOpID != "" {
			cp.ActiveVerifyOpID = ""
			changed = true
		}
		if cp.CleanupState == CleanupPending {
			cp.CleanupState = CleanupFailed
			cp.CleanupErr = "上次清理因进程退出中断，请重新核对后重试"
			if wd := strings.TrimSpace(cp.Workdir); wd != "" {
				if _, statErr := os.Stat(wd); os.IsNotExist(statErr) {
					cp.Availability = AvailMissing
				}
			}
			changed = true
		}
		if changed {
			cp.Version++
			cp.UpdatedAt = now
			reconciled = true
		}
		h.targets[cp.TargetID] = cp
	}
	if reconciled {
		_ = h.persistTargetsLocked()
	}
}

func (h *Hub) persistTargetsLocked() error {
	if h.persistDir == "" {
		return nil
	}
	list := make([]*TargetSpec, 0, len(h.targets))
	for _, spec := range h.targets {
		list = append(list, spec.Clone())
	}
	sortTargets(list)
	return writeHubJSONAtomic(h.targetsPath(), persistedHubTargets{Targets: list})
}

func (h *Hub) snapshotListenersLocked() []func() {
	if len(h.listeners) == 0 {
		return nil
	}
	fns := make([]func(), 0, len(h.listeners))
	for _, fn := range h.listeners {
		if fn != nil {
			fns = append(fns, fn)
		}
	}
	return fns
}

func invokeListeners(fns []func()) {
	for _, fn := range fns {
		fn()
	}
}

func isCanonicalPathPrefix(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	if parent == child {
		return true
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(parent, sep) {
		return strings.HasPrefix(child, parent)
	}
	return strings.HasPrefix(child, parent+sep)
}

func canonicalPathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return isCanonicalPathPrefix(a, b) || isCanonicalPathPrefix(b, a)
}

func (h *Hub) effectiveOwnerForRootLocked(canonDir string) string {
	if canonDir == "" {
		return ""
	}
	for _, winID := range h.windowOrder {
		if h.windowPrimaryRoot[winID] == canonDir {
			return winID
		}
	}
	for _, winID := range h.windowOrder {
		if slices.Contains(h.windowRoots[winID], canonDir) {
			return winID
		}
	}
	return ""
}

func (h *Hub) collectCandidateRootsLocked(extra []string) []string {
	seen := make(map[string]struct{}, len(extra)+len(h.windowRoots))
	var out []string
	for _, roots := range h.windowRoots {
		for _, r := range roots {
			if r == "" {
				continue
			}
			if _, ok := seen[r]; !ok {
				seen[r] = struct{}{}
				out = append(out, r)
			}
		}
	}
	for _, r := range extra {
		if r == "" {
			continue
		}
		if _, ok := seen[r]; !ok {
			seen[r] = struct{}{}
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out
}

func (h *Hub) rootOwnershipEpochLocked(canonDir string) uint64 {
	if canonDir == "" {
		return 0
	}
	var maxEp uint64
	for r, ep := range h.rootTouchEpochs {
		if ep > maxEp && canonicalPathsOverlap(canonDir, r) {
			maxEp = ep
		}
	}
	return maxEp
}

// RegisterWindow associates windowID with the canonical path of repoRoot and
// notifies subscribers outside the Hub lock.
func (h *Hub) RegisterWindow(windowID, repoRoot string) {
	if strings.TrimSpace(repoRoot) == "" {
		h.RegisterWindowRoots(windowID, nil)
		return
	}
	h.RegisterWindowRoots(windowID, []string{repoRoot})
}

// RegisterWindowRoots associates windowID with all canonical repository/folder
// roots owned by that window (including multi-root secondary folders and
// worktrees). The first non-empty canonical root in roots is recorded as the
// window's primary root for deterministic ownership priority. Switching an
// active window's primary root rotates its WindowEpoch and clears stale
// published attention from the previous workspace. Subscribers are notified
// outside the Hub lock.
func (h *Hub) RegisterWindowRoots(windowID string, roots []string) {
	winID := strings.TrimSpace(windowID)
	if winID == "" {
		return
	}
	var primaryRoot string
	seen := make(map[string]struct{}, len(roots))
	canonRoots := make([]string, 0, len(roots))
	for _, root := range roots {
		canon := canonicalDir(root)
		if canon == "" {
			continue
		}
		if primaryRoot == "" {
			primaryRoot = canon
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		canonRoots = append(canonRoots, canon)
	}
	slices.Sort(canonRoots)

	h.mu.Lock()
	candidates := h.collectCandidateRootsLocked(canonRoots)
	beforeOwners := make(map[string]string, len(candidates))
	for _, r := range candidates {
		beforeOwners[r] = h.effectiveOwnerForRootLocked(r)
	}

	prevRoots, existed := h.windowRoots[winID]
	prevPrimary := h.windowPrimaryRoot[winID]
	prevEpoch := h.windowEpochs[winID]
	ownershipChanged := !existed || !slices.Equal(prevRoots, canonRoots) || prevPrimary != primaryRoot
	if !existed {
		h.windowOrder = append(h.windowOrder, winID)
	}
	if prevEpoch == 0 {
		h.windowEpochSeq++
		h.windowEpochs[winID] = h.windowEpochSeq
		h.windowEpochCounts[winID]++
	} else if prevPrimary != "" && prevPrimary != primaryRoot {
		h.windowEpochSeq++
		h.windowEpochs[winID] = h.windowEpochSeq
		h.windowEpochCounts[winID]++
		h.epochProtocolWindows[winID] = true
		delete(h.windowAttentions, winID)
	}
	delete(h.unregisteredWindows, winID)
	h.windowRoots[winID] = canonRoots
	if primaryRoot != "" {
		h.windowPrimaryRoot[winID] = primaryRoot
	} else {
		delete(h.windowPrimaryRoot, winID)
	}
	if ownershipChanged {
		h.ownershipEpoch++
	}
	for _, r := range candidates {
		if h.effectiveOwnerForRootLocked(r) != beforeOwners[r] {
			h.rootOwnerSeq++
			h.rootTouchEpochs[r] = h.rootOwnerSeq
		}
	}
	listeners := h.snapshotListenersLocked()
	h.mu.Unlock()

	invokeListeners(listeners)
}

// RotateWindowEpoch advances the attention-publishing epoch for an active
// registered windowID (e.g. when its AI Manager or publisher is replaced),
// marks the window as epoch-tracked, and clears any stale published attention.
// It intentionally does NOT bump OwnershipEpoch or per-root owner epochs.
// Returns 0 if h is nil or windowID is not currently registered.
func (h *Hub) RotateWindowEpoch(windowID string) uint64 {
	if h == nil {
		return 0
	}
	winID := strings.TrimSpace(windowID)
	if winID == "" {
		return 0
	}
	h.mu.Lock()
	if h.windowEpochs[winID] == 0 {
		h.mu.Unlock()
		return 0
	}
	h.windowEpochSeq++
	newEp := h.windowEpochSeq
	h.windowEpochs[winID] = newEp
	h.windowEpochCounts[winID]++
	h.epochProtocolWindows[winID] = true
	_, hadAttention := h.windowAttentions[winID]
	if hadAttention {
		delete(h.windowAttentions, winID)
	}
	var listeners []func()
	if hadAttention {
		listeners = h.snapshotListenersLocked()
	}
	h.mu.Unlock()

	invokeListeners(listeners)
	return newEp
}

// WindowEpoch returns the active live registration epoch for windowID, or 0 if
// windowID is not currently registered.
func (h *Hub) WindowEpoch(windowID string) uint64 {
	if h == nil {
		return 0
	}
	winID := strings.TrimSpace(windowID)
	if winID == "" {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.windowEpochs[winID]
}

// OwnershipEpoch returns a monotonically increasing counter bumped whenever
// window ownership (windowRoots, windowPrimaryRoot, or windowOrder) changes in
// RegisterWindowRoots or UnregisterWindow.
func (h *Hub) OwnershipEpoch() uint64 {
	if h == nil {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.ownershipEpoch
}

// RootOwnershipEpoch returns the latest per-root effective-owner change epoch
// affecting canonicalDir(dir) or any overlapping ancestor/descendant root.
// Unrelated projects opening or closing never advance RootOwnershipEpoch(dir),
// while any effective owner change (including transient takeover-and-release)
// on dir or an overlapping parent/child root strictly advances it.
func (h *Hub) RootOwnershipEpoch(dir string) uint64 {
	if h == nil {
		return 0
	}
	canon := canonicalDir(dir)
	if canon == "" {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.rootOwnershipEpochLocked(canon)
}

// TargetOwnershipEpochs atomically returns the per-root ownership epochs for
// both spec.RepoCanonicalID and spec.Workdir.
func (h *Hub) TargetOwnershipEpochs(spec *TargetSpec) (repoEpoch, workdirEpoch uint64) {
	if h == nil || spec == nil {
		return 0, 0
	}
	canonRepo := canonicalDir(spec.RepoCanonicalID)
	canonWorkdir := canonicalDir(spec.Workdir)
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.rootOwnershipEpochLocked(canonRepo), h.rootOwnershipEpochLocked(canonWorkdir)
}

// WindowRoots returns a snapshot copy of all canonical roots registered for windowID.
func (h *Hub) WindowRoots(windowID string) []string {
	winID := strings.TrimSpace(windowID)
	if winID == "" {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return slices.Clone(h.windowRoots[winID])
}

// UnregisterWindow removes windowID from active window root and attention
// tracking and notifies subscribers outside the Hub lock.
func (h *Hub) UnregisterWindow(windowID string) {
	winID := strings.TrimSpace(windowID)
	if winID == "" {
		return
	}

	h.mu.Lock()
	candidates := h.collectCandidateRootsLocked(nil)
	beforeOwners := make(map[string]string, len(candidates))
	for _, r := range candidates {
		beforeOwners[r] = h.effectiveOwnerForRootLocked(r)
	}

	prevEp := h.windowEpochs[winID]
	if prevEp == 0 {
		h.windowEpochSeq++
		prevEp = h.windowEpochSeq
	}
	h.unregisteredWindows[winID] = prevEp
	h.epochProtocolWindows[winID] = true
	delete(h.windowEpochs, winID)

	_, hadRoots := h.windowRoots[winID]
	if hadRoots {
		delete(h.windowRoots, winID)
	}
	_, hadPrimary := h.windowPrimaryRoot[winID]
	if hadPrimary {
		delete(h.windowPrimaryRoot, winID)
	}
	orderIdx := slices.Index(h.windowOrder, winID)
	if orderIdx >= 0 {
		h.windowOrder = slices.Delete(h.windowOrder, orderIdx, orderIdx+1)
	}
	if hadRoots || hadPrimary || orderIdx >= 0 {
		h.ownershipEpoch++
	}
	for _, r := range candidates {
		if h.effectiveOwnerForRootLocked(r) != beforeOwners[r] {
			h.rootOwnerSeq++
			h.rootTouchEpochs[r] = h.rootOwnerSeq
		}
	}
	_, hadAttention := h.windowAttentions[winID]
	if hadAttention {
		delete(h.windowAttentions, winID)
	}
	var listeners []func()
	if hadRoots || hadAttention {
		listeners = h.snapshotListenersLocked()
	}
	h.mu.Unlock()

	invokeListeners(listeners)
}

// PublishWindowAttention updates the blocking attention summary for att.WindowID
// and notifies Hub subscribers outside the lock whenever attention state changes.
func (h *Hub) PublishWindowAttention(att WindowAttention) {
	winID := strings.TrimSpace(att.WindowID)
	if winID == "" {
		return
	}
	cp := att.Clone()
	cp.WindowID = winID
	if cp.PendingApprovals < 0 {
		cp.PendingApprovals = 0
	}
	if cp.PendingQuestions < 0 {
		cp.PendingQuestions = 0
	}
	if cp.SnoozedApprovals < 0 {
		cp.SnoozedApprovals = 0
	}
	if cp.SnoozedQuestions < 0 {
		cp.SnoozedQuestions = 0
	}
	if cp.SnoozedCount < 0 {
		cp.SnoozedCount = 0
	}
	if splitSnoozed := cp.SnoozedApprovals + cp.SnoozedQuestions; splitSnoozed > 0 {
		cp.SnoozedCount = splitSnoozed
	}
	if len(cp.BlockedSessions) == 0 {
		cp.BlockedSessions = nil
	}
	if len(cp.BlockedSessionRepos) == 0 {
		cp.BlockedSessionRepos = nil
	} else {
		normalized := make(map[string]string, len(cp.BlockedSessionRepos))
		for sid, repo := range cp.BlockedSessionRepos {
			sid = strings.TrimSpace(sid)
			canon := canonicalDir(repo)
			if sid != "" && canon != "" {
				normalized[sid] = canon
			}
		}
		if len(normalized) == 0 {
			cp.BlockedSessionRepos = nil
		} else {
			cp.BlockedSessionRepos = normalized
		}
	}

	isEmpty := cp.PendingApprovals == 0 &&
		cp.PendingQuestions == 0 &&
		cp.SnoozedApprovals == 0 &&
		cp.SnoozedQuestions == 0 &&
		cp.SnoozedCount == 0 &&
		len(cp.BlockedSessions) == 0 &&
		len(cp.BlockedSessionRepos) == 0

	h.mu.Lock()
	if cp.Epoch > 0 {
		if curEp, live := h.windowEpochs[winID]; !live || curEp != cp.Epoch {
			h.mu.Unlock()
			return
		}
		h.epochProtocolWindows[winID] = true
	} else {
		if h.epochProtocolWindows[winID] || h.unregisteredWindows[winID] > 0 || h.windowEpochCounts[winID] > 1 {
			h.mu.Unlock()
			return
		}
	}
	prev, existed := h.windowAttentions[winID]
	var changed bool
	if isEmpty {
		if existed {
			delete(h.windowAttentions, winID)
			changed = true
		}
	} else {
		changed = !existed || !windowAttentionEqual(prev, cp)
		h.windowAttentions[winID] = cp
	}
	var listeners []func()
	if changed {
		listeners = h.snapshotListenersLocked()
	}
	h.mu.Unlock()

	invokeListeners(listeners)
}

// WindowAttentions returns deep copies of all published window attention
// summaries sorted deterministically by WindowID.
func (h *Hub) WindowAttentions() []WindowAttention {
	h.mu.RLock()
	out := make([]WindowAttention, 0, len(h.windowAttentions))
	for _, att := range h.windowAttentions {
		out = append(out, att.Clone())
	}
	h.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].WindowID < out[j].WindowID
	})
	return out
}

// TotalCrossWindowAttention returns total pending (approvals + questions) and
// snoozed counts across all registered windows other than excludeWindowID.
func (h *Hub) TotalCrossWindowAttention(excludeWindowID string) (pending, snoozed int) {
	exclude := strings.TrimSpace(excludeWindowID)
	h.mu.RLock()
	defer h.mu.RUnlock()
	for winID, att := range h.windowAttentions {
		if exclude != "" && winID == exclude {
			continue
		}
		pending += att.PendingApprovals + att.PendingQuestions
		snoozed += att.SnoozedCount
	}
	return pending, snoozed
}

// OwnerWindowForRoot returns the single deterministic window ID that owns
// management access for canonicalDir(repoRoot). Primary-root mounts take
// precedence over secondary multi-root mounts, with deterministic registration
// order breaking ties. Returns "" if no registered window mounts repoRoot.
func (h *Hub) OwnerWindowForRoot(repoRoot string) string {
	canon := canonicalDir(repoRoot)
	if canon == "" {
		return ""
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.effectiveOwnerForRootLocked(canon)
}

// EffectiveReviewAccess returns AccessManage when currentWindowID is the
// deterministic owner of canonicalDir(repoRoot) (or no window currently mounts
// repoRoot); otherwise it returns AccessReadOnlyPreview.
func (h *Hub) EffectiveReviewAccess(repoRoot, currentWindowID string) ReviewAccess {
	owner := h.OwnerWindowForRoot(repoRoot)
	if owner == "" || owner == strings.TrimSpace(currentWindowID) {
		return AccessManage
	}
	return AccessReadOnlyPreview
}

// UpsertTargetErr inserts or updates spec by TargetID, strictly enforcing
// RunID continuity and strictly monotonic Version increments (rejecting equal
// or stale versions and mismatched RunIDs with ErrVersionConflict), persists
// targets.json (rolling back in-memory state on disk error), and notifies
// subscribers outside the Hub lock. Use ReplaceTargetRun to intentionally
// rotate a target's RunID.
func (h *Hub) UpsertTargetErr(spec *TargetSpec) error {
	if spec == nil || strings.TrimSpace(spec.TargetID) == "" {
		return ErrInvalidTargetSpec
	}
	cloned := spec.Clone()
	cloned.TargetID = strings.TrimSpace(cloned.TargetID)

	h.mu.Lock()
	prev, existed := h.targets[cloned.TargetID]
	if existed && prev != nil {
		if prev.RunID != "" && cloned.RunID != prev.RunID {
			h.mu.Unlock()
			return fmt.Errorf("%w: target %s run_id mismatch (incoming %q != current %q)",
				ErrVersionConflict, cloned.TargetID, cloned.RunID, prev.RunID)
		}
		if cloned.Version <= prev.Version {
			h.mu.Unlock()
			return fmt.Errorf("%w: target %s run %s incoming version %d <= current %d",
				ErrVersionConflict, cloned.TargetID, cloned.RunID, cloned.Version, prev.Version)
		}
	}
	h.targets[cloned.TargetID] = cloned
	if err := h.persistTargetsLocked(); err != nil {
		if existed {
			h.targets[cloned.TargetID] = prev
		} else {
			delete(h.targets, cloned.TargetID)
		}
		h.mu.Unlock()
		return err
	}
	listeners := h.snapshotListenersLocked()
	h.mu.Unlock()

	invokeListeners(listeners)
	return nil
}

// UpsertTargetCAS performs a compare-and-swap upsert requiring the currently
// stored target (if any) to match expectedVersion (or expectedVersion == 0 when
// inserting a new target), enforcing RunID continuity and spec.Version >
// existing.Version. If persistence fails, in-memory state is rolled back cleanly.
func (h *Hub) UpsertTargetCAS(spec *TargetSpec, expectedVersion int64) error {
	if spec == nil || strings.TrimSpace(spec.TargetID) == "" {
		return ErrInvalidTargetSpec
	}
	cloned := spec.Clone()
	cloned.TargetID = strings.TrimSpace(cloned.TargetID)

	h.mu.Lock()
	prev, existed := h.targets[cloned.TargetID]
	if existed && prev != nil {
		if prev.Version != expectedVersion {
			h.mu.Unlock()
			return fmt.Errorf("%w: target %s expected version %d, current %d",
				ErrVersionConflict, cloned.TargetID, expectedVersion, prev.Version)
		}
		if prev.RunID != "" && cloned.RunID != prev.RunID {
			h.mu.Unlock()
			return fmt.Errorf("%w: target %s run_id mismatch (incoming %q != current %q)",
				ErrVersionConflict, cloned.TargetID, cloned.RunID, prev.RunID)
		}
		if cloned.Version <= prev.Version {
			h.mu.Unlock()
			return fmt.Errorf("%w: target %s run %s incoming version %d <= current %d",
				ErrVersionConflict, cloned.TargetID, cloned.RunID, cloned.Version, prev.Version)
		}
	} else if expectedVersion != 0 {
		h.mu.Unlock()
		return fmt.Errorf("%w: target %s does not exist (expected version %d)",
			ErrVersionConflict, cloned.TargetID, expectedVersion)
	}
	h.targets[cloned.TargetID] = cloned
	if err := h.persistTargetsLocked(); err != nil {
		if existed {
			h.targets[cloned.TargetID] = prev
		} else {
			delete(h.targets, cloned.TargetID)
		}
		h.mu.Unlock()
		return err
	}
	listeners := h.snapshotListenersLocked()
	h.mu.Unlock()

	invokeListeners(listeners)
	return nil
}

// UpsertTargetCASRun performs a strict compare-and-swap upsert verifying BOTH
// expectedRunID and expectedVersion as well as spec.Version > existing.Version.
// When inserting a new target, both expectedRunID == "" and expectedVersion == 0
// are required. Rolls back in-memory state on persistence failure.
func (h *Hub) UpsertTargetCASRun(spec *TargetSpec, expectedRunID string, expectedVersion int64) error {
	if spec == nil || strings.TrimSpace(spec.TargetID) == "" {
		return ErrInvalidTargetSpec
	}
	cloned := spec.Clone()
	cloned.TargetID = strings.TrimSpace(cloned.TargetID)

	h.mu.Lock()
	prev, existed := h.targets[cloned.TargetID]
	if existed && prev != nil {
		if prev.RunID != expectedRunID {
			h.mu.Unlock()
			return fmt.Errorf("%w: target %s expected run_id %q, current %q",
				ErrVersionConflict, cloned.TargetID, expectedRunID, prev.RunID)
		}
		if prev.RunID != "" && cloned.RunID != prev.RunID {
			h.mu.Unlock()
			return fmt.Errorf("%w: target %s run_id mismatch (incoming %q != current %q)",
				ErrVersionConflict, cloned.TargetID, cloned.RunID, prev.RunID)
		}
		if prev.Version != expectedVersion {
			h.mu.Unlock()
			return fmt.Errorf("%w: target %s expected version %d, current %d",
				ErrVersionConflict, cloned.TargetID, expectedVersion, prev.Version)
		}
		if cloned.Version <= prev.Version {
			h.mu.Unlock()
			return fmt.Errorf("%w: target %s run %s incoming version %d <= current %d",
				ErrVersionConflict, cloned.TargetID, cloned.RunID, cloned.Version, prev.Version)
		}
	} else if expectedVersion != 0 || expectedRunID != "" {
		h.mu.Unlock()
		return fmt.Errorf("%w: target %s does not exist (expected run_id %q version %d)",
			ErrVersionConflict, cloned.TargetID, expectedRunID, expectedVersion)
	}
	h.targets[cloned.TargetID] = cloned
	if err := h.persistTargetsLocked(); err != nil {
		if existed {
			h.targets[cloned.TargetID] = prev
		} else {
			delete(h.targets, cloned.TargetID)
		}
		h.mu.Unlock()
		return err
	}
	listeners := h.snapshotListenersLocked()
	h.mu.Unlock()

	invokeListeners(listeners)
	return nil
}

// ReplaceTargetRun intentionally rotates the RunID on an existing TargetID
// after verifying existing.RunID == expectedPrevRunID, existing.Version ==
// expectedPrevVersion, and spec.Version > existing.Version. Rolls back
// in-memory state cleanly if persistence fails.
func (h *Hub) ReplaceTargetRun(spec *TargetSpec, expectedPrevRunID string, expectedPrevVersion int64) error {
	if spec == nil || strings.TrimSpace(spec.TargetID) == "" || strings.TrimSpace(spec.RunID) == "" {
		return ErrInvalidTargetSpec
	}
	cloned := spec.Clone()
	cloned.TargetID = strings.TrimSpace(cloned.TargetID)

	h.mu.Lock()
	prev, existed := h.targets[cloned.TargetID]
	if !existed || prev == nil {
		h.mu.Unlock()
		return fmt.Errorf("%w: target %s does not exist", ErrVersionConflict, cloned.TargetID)
	}
	if prev.RunID != expectedPrevRunID {
		h.mu.Unlock()
		return fmt.Errorf("%w: target %s expected prev run_id %q, current %q",
			ErrVersionConflict, cloned.TargetID, expectedPrevRunID, prev.RunID)
	}
	if prev.Version != expectedPrevVersion {
		h.mu.Unlock()
		return fmt.Errorf("%w: target %s expected prev version %d, current %d",
			ErrVersionConflict, cloned.TargetID, expectedPrevVersion, prev.Version)
	}
	if cloned.Version <= prev.Version {
		h.mu.Unlock()
		return fmt.Errorf("%w: target %s incoming version %d <= current %d",
			ErrVersionConflict, cloned.TargetID, cloned.Version, prev.Version)
	}
	h.targets[cloned.TargetID] = cloned
	if err := h.persistTargetsLocked(); err != nil {
		h.targets[cloned.TargetID] = prev
		h.mu.Unlock()
		return err
	}
	listeners := h.snapshotListenersLocked()
	h.mu.Unlock()

	invokeListeners(listeners)
	return nil
}

// UpsertTarget inserts or updates spec by TargetID, refusing stale version
// regressions for the same RunID and rolling back on persist error.
func (h *Hub) UpsertTarget(spec *TargetSpec) {
	_ = h.UpsertTargetErr(spec)
}

// Target returns a deep copy of the TargetSpec with targetID, or nil if absent.
func (h *Hub) Target(targetID string) *TargetSpec {
	tid := strings.TrimSpace(targetID)
	if tid == "" {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.targets[tid].Clone()
}

// Targets returns deep copies of all tracked TargetSpecs sorted deterministically.
func (h *Hub) Targets() []*TargetSpec {
	h.mu.RLock()
	out := make([]*TargetSpec, 0, len(h.targets))
	for _, spec := range h.targets {
		out = append(out, spec.Clone())
	}
	h.mu.RUnlock()

	sortTargets(out)
	return out
}

// RemoveTargetErr deletes the TargetSpec identified by targetID, persists if
// configured (rolling back in-memory state on disk error), and notifies
// subscribers outside the Hub lock.
func (h *Hub) RemoveTargetErr(targetID string) error {
	tid := strings.TrimSpace(targetID)
	if tid == "" {
		return nil
	}

	h.mu.Lock()
	prev, existed := h.targets[tid]
	if !existed {
		h.mu.Unlock()
		return nil
	}
	delete(h.targets, tid)
	if err := h.persistTargetsLocked(); err != nil {
		h.targets[tid] = prev
		h.mu.Unlock()
		return err
	}
	listeners := h.snapshotListenersLocked()
	h.mu.Unlock()

	invokeListeners(listeners)
	return nil
}

// RemoveTarget deletes the TargetSpec identified by targetID, persists if
// configured (rolling back on disk error), and notifies subscribers outside the
// Hub lock.
func (h *Hub) RemoveTarget(targetID string) {
	_ = h.RemoveTargetErr(targetID)
}

// Scheduler returns the Hub's single-entry LiveWriteScheduler.
func (h *Hub) Scheduler() *LiveWriteScheduler {
	return h.scheduler
}

// Delegations returns the Hub's DelegationService.
func (h *Hub) Delegations() *DelegationService {
	return h.delegations
}

// Subscribe registers fn to be invoked whenever Hub targets or windows change.
// Listeners are always called outside the Hub lock so they may safely read Hub
// state or call unsubscribe without deadlocking.
func (h *Hub) Subscribe(fn func()) (unsubscribe func()) {
	if fn == nil {
		return func() {}
	}
	h.mu.Lock()
	h.nextListenerID++
	id := h.nextListenerID
	h.listeners[id] = fn
	h.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.listeners, id)
			h.mu.Unlock()
		})
	}
}

func sortTargets(targets []*TargetSpec) {
	sort.Slice(targets, func(i, j int) bool {
		if !targets[i].CreatedAt.Equal(targets[j].CreatedAt) {
			return targets[i].CreatedAt.Before(targets[j].CreatedAt)
		}
		return targets[i].TargetID < targets[j].TargetID
	})
}
