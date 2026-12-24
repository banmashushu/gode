package ai

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gode/internal/config"
	"gode/internal/engine"
)

// selfCommittedSessionSettings captures the execution policy, backend, scope,
// and worktree bindings committed to disk by THIS Manager during an active
// turn iteration so mergeTurnCompletionOnDisk can distinguish local settings
// updates from independent external policy drift.
type selfCommittedSessionSettings struct {
	mode                    AgentMode
	approval                ApprovalPolicy
	forceReadOnly           bool
	scopeRoot               string
	followActiveFile        bool
	scopeEpoch              uint64
	backendID               string
	backendKind             BackendKind
	model                   string
	cliSessionID            string
	cliSessionEpoch         uint64
	contextEpoch            uint64
	contextUsed             int
	contextWindow           int
	effort                  string
	serviceTier             string
	targetID                string
	workspaceRoot           string
	boundWorkdir            string
	boundRepoRoot           string
	boundIsWorktree         bool
	boundWorktreeGitDir     string
	boundWorktreeInstanceID string
	boundWorktreeBranch     string
	boundWorktreeDetached   bool
}

func captureSelfCommittedSettings(s *Session) selfCommittedSessionSettings {
	if s == nil {
		return selfCommittedSessionSettings{}
	}
	return selfCommittedSessionSettings{
		mode:                    s.Mode,
		approval:                s.Approval,
		forceReadOnly:           s.ForceReadOnly,
		scopeRoot:               s.ScopeRoot,
		followActiveFile:        s.FollowActiveFile,
		scopeEpoch:              s.ScopeEpoch,
		backendID:               s.BackendID,
		backendKind:             s.BackendKind,
		model:                   s.Model,
		cliSessionID:            s.CLISessionID,
		cliSessionEpoch:         s.CLISessionEpoch,
		contextEpoch:            s.ContextEpoch,
		contextUsed:             s.ContextUsed,
		contextWindow:           s.ContextWindow,
		effort:                  s.Effort,
		serviceTier:             s.ServiceTier,
		targetID:                s.TargetID,
		workspaceRoot:           s.WorkspaceRoot,
		boundWorkdir:            s.BoundWorkdir,
		boundRepoRoot:           s.BoundRepoRoot,
		boundIsWorktree:         s.BoundIsWorktree,
		boundWorktreeGitDir:     s.BoundWorktreeGitDir,
		boundWorktreeInstanceID: s.BoundWorktreeInstanceID,
		boundWorktreeBranch:     s.BoundWorktreeBranch,
		boundWorktreeDetached:   s.BoundWorktreeDetached,
	}
}

func sessionSettingsCompatibleWithDisk(self selfCommittedSessionSettings, disk *Session) bool {
	if disk == nil {
		return false
	}
	if self.mode != disk.Mode ||
		self.approval != disk.Approval ||
		self.forceReadOnly != disk.ForceReadOnly ||
		strings.TrimSpace(self.targetID) != strings.TrimSpace(disk.TargetID) ||
		self.scopeRoot != disk.ScopeRoot ||
		self.followActiveFile != disk.FollowActiveFile ||
		self.backendID != disk.BackendID ||
		self.backendKind != disk.BackendKind ||
		self.boundIsWorktree != disk.BoundIsWorktree ||
		strings.TrimSpace(self.boundWorktreeInstanceID) != strings.TrimSpace(disk.BoundWorktreeInstanceID) ||
		self.boundWorktreeDetached != disk.BoundWorktreeDetached ||
		strings.TrimSpace(self.boundWorktreeBranch) != strings.TrimSpace(disk.BoundWorktreeBranch) {
		return false
	}
	if !sameCanonicalOrEmptyDir(self.workspaceRoot, disk.WorkspaceRoot) ||
		!sameCanonicalOrEmptyDir(self.boundRepoRoot, disk.BoundRepoRoot) ||
		!sameCanonicalOrEmptyDir(self.boundWorkdir, disk.BoundWorkdir) ||
		!sameCanonicalOrEmptyDir(self.boundWorktreeGitDir, disk.BoundWorktreeGitDir) {
		return false
	}
	return true
}

// SessionRuntime tracks live execution state for one active or background AI session.
type SessionRuntime struct {
	Session                  *Session
	Running                  bool
	starting                 bool
	draining                 bool
	scheduled                bool
	isolated                 bool
	activeWorkdir            string
	activeWritable           bool
	PendingApproval          bool
	queuedItems              []QueuedItem
	deliveringSteers         []QueuedItem // drained into a live backend stream, awaiting EventUserInjected
	steerNotify              chan struct{}
	turnStartAsstIdx         int
	staleEntries             []PendingReconfirmRef
	staleQueuedRev           uint64
	activeTurnScope          ScopeBinding
	pendingSteer             *SteeredBatch
	localScopeEpoch          uint64
	SuggestedPrompt          string
	followUps                *followUpJob
	contextChanged           bool // ignore late usage/MCP events for a previous backend/model/root selection
	turnBackendID            string
	turnRoot                 string
	activeTurnEngine         *engine.Engine
	turnCtx                  context.Context
	cancel                   context.CancelFunc
	exitCh                   chan struct{}
	thinkStart               time.Time
	storeRev                 uint64
	msgRev                   uint64 // incremented under m.mu on every mutation to Session.Messages
	rebindInFlight           bool
	turnEpoch                uint64
	sessionEpoch             atomic.Uint64
	coordDelSeq              uint64 // process-wide delete tombstone baseline when this runtime attached
	coordCommitSeq           uint64 // process-wide commit version baseline observed on Load/Save/attach
	hasCoordBase             bool   // true once runtime has a disk-backed (or snapshot-backed) coord version
	coordPathKey             string // canonical file key matching coordDelSeq/coordCommitSeq
	cancelRequestedTurnEpoch uint64 // set atomically under m.mu by CancelAndTakeQueued
	LastSaveError            string // last persistence failure surfaced by an async turn completion
	activeAsstMsgID          string // active turn iteration's current assistant message ID (updated on EventUserInjected)
	activeTurnUserMsgID      string // current turn iteration's initial user message ID
	activeTurnOrigAsstMsgID  string // current turn iteration's initial assistant message ID
	turnSuffixStart          int    // index in Session.Messages where the current turn iteration's suffix starts
	turnBatchSeq             uint64 // monotonic per-turn-iteration sequence inside turnEpoch
	hasTurnStartSettings     bool
	turnStartSettings        selfCommittedSessionSettings
	selfCommittedTurnEpoch   uint64    // turnEpoch during which selfCommittedTurnSuffix/Settings was committed to disk
	selfCommittedBatchSeq    uint64    // turnBatchSeq during which selfCommittedTurnSuffix/Settings was committed to disk
	selfCommittedTurnSuffix  []Message // latest current-turn suffix committed by THIS Manager during the current turn iteration
	hasSelfCommittedSettings bool
	selfCommittedSettings    selfCommittedSessionSettings
}

func (rt *SessionRuntime) clearTurnSuffixTrackingLocked() {
	if rt == nil {
		return
	}
	rt.activeAsstMsgID = ""
	rt.activeTurnUserMsgID = ""
	rt.activeTurnOrigAsstMsgID = ""
	rt.turnSuffixStart = 0
	rt.hasTurnStartSettings = false
	rt.turnStartSettings = selfCommittedSessionSettings{}
	rt.selfCommittedTurnEpoch = 0
	rt.selfCommittedBatchSeq = 0
	rt.selfCommittedTurnSuffix = nil
	rt.hasSelfCommittedSettings = false
	rt.selfCommittedSettings = selfCommittedSessionSettings{}
}

func (rt *SessionRuntime) isCancelRequestedLocked() bool {
	if rt == nil || !rt.Running {
		return false
	}
	if rt.cancelRequestedTurnEpoch != 0 && rt.cancelRequestedTurnEpoch == rt.turnEpoch {
		return true
	}
	if rt.turnCtx != nil && rt.turnCtx.Err() != nil {
		return true
	}
	return false
}

// activeTurnExecution tracks a live or draining backend execution independently
// of the currently visible SessionRuntime in m.sessions. Replacing or detaching
// a Session via PutSession/DeleteSession clears the visible runtime while
// keeping activeTurnExecution registered until the old backend genuinely exits.
type activeTurnExecution struct {
	id        uint64
	sessionID string
	turnEpoch uint64
	scheduled bool
	isolated  bool
	workdir   string
	writable  bool
	exitCh    chan struct{}
	cancel    context.CancelFunc
}

func (m *Manager) allocSessionEpochLocked() uint64 {
	m.nextSessionEpoch++
	return m.nextSessionEpoch
}

func ensureSessionEpochLocked(rt *SessionRuntime) uint64 {
	if rt == nil {
		return 0
	}
	if ep := rt.sessionEpoch.Load(); ep != 0 {
		return ep
	}
	rt.sessionEpoch.Store(1)
	return 1
}

var queuedPromptSeq atomic.Uint64

func (rt *SessionRuntime) enqueue(text string, attachments []ContextAttachment) QueuedPrompt {
	return rt.enqueueWithOrigin(text, attachments, QueuedItemOrigin{}).Prompt
}

func (rt *SessionRuntime) enqueueWithOrigin(text string, attachments []ContextAttachment, origin QueuedItemOrigin) QueuedItem {
	seq := queuedPromptSeq.Add(1)
	q := QueuedPrompt{
		ID:          fmt.Sprintf("q-%d-%d", time.Now().UnixNano(), seq),
		Text:        text,
		Attachments: slices.Clone(attachments),
		QueuedAt:    time.Now(),
	}
	item := QueuedItem{
		Prompt: q,
		Seq:    seq,
		Origin: origin,
	}
	rt.queuedItems = append(rt.queuedItems, item)
	if rt.steerNotify != nil {
		select {
		case rt.steerNotify <- struct{}{}:
		default:
		}
	}
	return item
}

// claimQueuedAndSteerLocked atomically claims any uncommitted rt.pendingSteer
// (via lock-free atomic CAS, safe while holding Manager.mu), any in-flight
// rt.deliveringSteers, AND drains rt.queuedItems, returning the combined items
// sorted by ascending Seq so earlier reserved/in-flight follow-ups ALWAYS
// precede newer queued items (A1/A4).
func (rt *SessionRuntime) claimQueuedAndSteerLocked() []QueuedItem {
	if rt == nil {
		return nil
	}
	var merged []QueuedItem
	if sb := rt.pendingSteer; sb != nil {
		rt.pendingSteer = nil
		if claimed, ok := sb.ClaimForStopItems(); ok && len(claimed) > 0 {
			merged = append(merged, claimed...)
		}
	}
	if len(rt.deliveringSteers) > 0 {
		for _, it := range rt.deliveringSteers {
			cp := it.clone()
			cp.Prompt.Delivering = false
			merged = append(merged, cp)
		}
		rt.deliveringSteers = nil
	}
	if len(rt.queuedItems) > 0 {
		for _, it := range rt.queuedItems {
			cp := it.clone()
			cp.Prompt.Delivering = false
			merged = append(merged, cp)
		}
		rt.queuedItems = nil
	}
	if len(merged) > 1 {
		slices.SortFunc(merged, func(a, b QueuedItem) int {
			return cmp.Compare(a.Seq, b.Seq)
		})
	}
	return merged
}

func queuedPromptsFromItems(items []QueuedItem) []QueuedPrompt {
	if len(items) == 0 {
		return nil
	}
	out := make([]QueuedPrompt, len(items))
	for i, it := range items {
		q := it.Prompt
		q.Attachments = slices.Clone(q.Attachments)
		out[i] = q
	}
	return out
}

func mergeQueuedItems(items []QueuedItem) (string, []ContextAttachment) {
	return MergeQueuedPrompts(queuedPromptsFromItems(items))
}

func (m *Manager) nextReconfirmEntryVersion() uint64 {
	if m == nil {
		return 0
	}
	return m.reconfirmEntryVerSeq.Add(1)
}

func reconfirmOriginKeyFromQueuedItemLocked(sessionID string, rt *SessionRuntime, delEpoch uint64, item QueuedItem) ReconfirmOriginKey {
	sid := strings.TrimSpace(item.Origin.SessionID)
	if sid == "" {
		sid = strings.TrimSpace(sessionID)
	}
	key := ReconfirmOriginKey{
		SessionID: sid,
		QueueID:   strings.TrimSpace(item.Prompt.ID),
	}
	if item.Origin.Captured {
		key.SessionEpoch = item.Origin.SessionEpoch
		key.HasSessionEpoch = true
		key.DeleteEpoch = item.Origin.DelEpoch
		key.HasDeleteEpoch = true
	} else {
		if rt != nil {
			key.SessionEpoch = ensureSessionEpochLocked(rt)
			key.HasSessionEpoch = true
		}
		key.DeleteEpoch = delEpoch
		key.HasDeleteEpoch = true
	}
	return key
}

func (m *Manager) newPendingReconfirmRefFromItemLocked(sessionID string, rt *SessionRuntime, item QueuedItem) PendingReconfirmRef {
	sid := strings.TrimSpace(sessionID)
	delEpoch := m.sessionDeleteEpoch[sid]
	originKey := reconfirmOriginKeyFromQueuedItemLocked(sid, rt, delEpoch, item)
	var ownerEpoch uint64
	if rt != nil {
		ownerEpoch = ensureSessionEpochLocked(rt)
	}
	ver := m.nextReconfirmEntryVersion()
	entryID := strings.TrimSpace(item.Prompt.ID)
	if entryID == "" {
		entryID = fmt.Sprintf("reconfirm-%d", ver)
	}
	prompt := item.Prompt
	prompt.Attachments = slices.Clone(prompt.Attachments)
	return PendingReconfirmRef{
		EntryID:           entryID,
		OriginKey:         originKey,
		OwnerSessionEpoch: ownerEpoch,
		EntryVersion:      ver,
		Prompt:            prompt,
	}
}

func (m *Manager) newPendingReconfirmRefFromPromptLocked(sessionID string, rt *SessionRuntime, q QueuedPrompt) PendingReconfirmRef {
	sid := strings.TrimSpace(sessionID)
	delEpoch := m.sessionDeleteEpoch[sid]
	var ownerEpoch uint64
	if rt != nil {
		ownerEpoch = ensureSessionEpochLocked(rt)
	}
	ver := m.nextReconfirmEntryVersion()
	qid := strings.TrimSpace(q.ID)
	entryID := qid
	if entryID == "" {
		entryID = fmt.Sprintf("reconfirm-%d", ver)
	}
	q.Attachments = slices.Clone(q.Attachments)
	return PendingReconfirmRef{
		EntryID: entryID,
		OriginKey: ReconfirmOriginKey{
			SessionID:       sid,
			SessionEpoch:    ownerEpoch,
			HasSessionEpoch: rt != nil,
			DeleteEpoch:     delEpoch,
			HasDeleteEpoch:  true,
			QueueID:         qid,
		},
		OwnerSessionEpoch: ownerEpoch,
		EntryVersion:      ver,
		Prompt:            q,
	}
}

func staleRefDuplicateMatch(existing, incoming PendingReconfirmRef) bool {
	if existing.OriginKey == incoming.OriginKey {
		if existing.EntryID != "" && incoming.EntryID != "" && existing.EntryID == incoming.EntryID {
			return true
		}
		if incoming.OriginKey.QueueID != "" && existing.OriginKey.QueueID == incoming.OriginKey.QueueID {
			return true
		}
		if incoming.OriginKey.HasSegmentID && existing.OriginKey.HasSegmentID && existing.OriginKey.SegmentID == incoming.OriginKey.SegmentID {
			return true
		}
	}
	// Preserve idempotency for same non-empty QueueID quarantined from Manager
	// queues where the same queued item is isolated twice.
	if incoming.OriginKey.QueueID != "" && existing.OriginKey.QueueID == incoming.OriginKey.QueueID &&
		existing.OriginKey.SessionID == incoming.OriginKey.SessionID &&
		existing.OriginKey.HasSegmentID == incoming.OriginKey.HasSegmentID &&
		existing.OriginKey.SegmentID == incoming.OriginKey.SegmentID &&
		existing.OriginKey.HasSessionEpoch == incoming.OriginKey.HasSessionEpoch &&
		existing.OriginKey.SessionEpoch == incoming.OriginKey.SessionEpoch &&
		existing.OriginKey.HasDeleteEpoch == incoming.OriginKey.HasDeleteEpoch &&
		existing.OriginKey.DeleteEpoch == incoming.OriginKey.DeleteEpoch {
		return true
	}
	return false
}

func stampStaleListRevision(entries []PendingReconfirmRef, ownerEpoch, listRev uint64) {
	for i := range entries {
		entries[i].OwnerSessionEpoch = ownerEpoch
		entries[i].ListRevision = listRev
	}
}

func (m *Manager) appendStaleItemsIdempotentLocked(sessionID string, rt *SessionRuntime, items ...QueuedItem) {
	if m == nil || rt == nil || len(items) == 0 {
		return
	}
	ownerEpoch := ensureSessionEpochLocked(rt)
	added := false
	for _, it := range items {
		ref := m.newPendingReconfirmRefFromItemLocked(sessionID, rt, it)
		dup := false
		for _, ex := range rt.staleEntries {
			if staleRefDuplicateMatch(ex, ref) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		rt.staleEntries = append(rt.staleEntries, ref)
		added = true
	}
	if added {
		rt.staleQueuedRev++
		stampStaleListRevision(rt.staleEntries, ownerEpoch, rt.staleQueuedRev)
	}
}

func (m *Manager) prependStaleItemsIdempotentLocked(sessionID string, rt *SessionRuntime, items ...QueuedItem) {
	if m == nil || rt == nil || len(items) == 0 {
		return
	}
	ownerEpoch := ensureSessionEpochLocked(rt)
	var prepended []PendingReconfirmRef
	for _, it := range items {
		ref := m.newPendingReconfirmRefFromItemLocked(sessionID, rt, it)
		dup := false
		for _, ex := range prepended {
			if staleRefDuplicateMatch(ex, ref) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		prepended = append(prepended, ref)
	}
	if len(prepended) == 0 {
		return
	}
	out := make([]PendingReconfirmRef, 0, len(prepended)+len(rt.staleEntries))
	out = append(out, prepended...)
	for _, ex := range rt.staleEntries {
		dup := false
		for _, p := range prepended {
			if staleRefDuplicateMatch(ex, p) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		out = append(out, ex)
	}
	rt.staleEntries = out
	rt.staleQueuedRev++
	stampStaleListRevision(rt.staleEntries, ownerEpoch, rt.staleQueuedRev)
}

func (m *Manager) prependOrphanedItemsIdempotentLocked(sessionID string, items ...QueuedItem) {
	if m == nil || strings.TrimSpace(sessionID) == "" || len(items) == 0 {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if m.orphanedReconfirm == nil {
		m.orphanedReconfirm = make(map[string][]PendingReconfirmRef)
	}
	if m.orphanedReconfirmRev == nil {
		m.orphanedReconfirmRev = make(map[string]uint64)
	}
	var prepended []PendingReconfirmRef
	for _, it := range items {
		ref := m.newPendingReconfirmRefFromItemLocked(sid, nil, it)
		dup := false
		for _, ex := range prepended {
			if staleRefDuplicateMatch(ex, ref) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		prepended = append(prepended, ref)
	}
	if len(prepended) == 0 {
		return
	}
	existing := m.orphanedReconfirm[sid]
	out := make([]PendingReconfirmRef, 0, len(prepended)+len(existing))
	out = append(out, prepended...)
	for _, ex := range existing {
		dup := false
		for _, p := range prepended {
			if staleRefDuplicateMatch(ex, p) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		out = append(out, ex)
	}
	m.orphanedReconfirmRev[sid]++
	stampStaleListRevision(out, 0, m.orphanedReconfirmRev[sid])
	m.orphanedReconfirm[sid] = out
}

func (m *Manager) isolateQueuedForReconfirmLocked(sessionID string, rt *SessionRuntime) {
	if m == nil || rt == nil {
		return
	}
	claimed := rt.claimQueuedAndSteerLocked()
	if len(claimed) > 0 {
		m.appendStaleItemsIdempotentLocked(sessionID, rt, claimed...)
	}
}

func (m *Manager) migrateStaleEntriesOnRemountLocked(sessionID string, rt *SessionRuntime, newOwnerEpoch uint64) bool {
	if m == nil || rt == nil {
		return false
	}
	sid := strings.TrimSpace(sessionID)
	delEpoch := m.sessionDeleteEpoch[sid]
	if orphaned := m.orphanedReconfirm[sid]; len(orphaned) > 0 {
		for _, orph := range orphaned {
			if orph.OriginKey.HasDeleteEpoch && orph.OriginKey.DeleteEpoch != delEpoch {
				continue
			}
			dup := false
			for _, ex := range rt.staleEntries {
				if staleRefDuplicateMatch(ex, orph) {
					dup = true
					break
				}
			}
			if !dup {
				rt.staleEntries = append(rt.staleEntries, orph.Clone())
			}
		}
		delete(m.orphanedReconfirm, sid)
		delete(m.orphanedReconfirmRev, sid)
	}
	rt.staleQueuedRev++
	stampStaleListRevision(rt.staleEntries, newOwnerEpoch, rt.staleQueuedRev)
	return len(rt.staleEntries) > 0
}

func (rt *SessionRuntime) removeDelivering(ids []string) {
	if len(rt.deliveringSteers) == 0 || len(ids) == 0 {
		return
	}
	drop := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			drop[id] = true
		}
	}
	if len(drop) == 0 {
		return
	}
	kept := rt.deliveringSteers[:0]
	for _, it := range rt.deliveringSteers {
		if !drop[it.Prompt.ID] {
			kept = append(kept, it)
		}
	}
	rt.deliveringSteers = kept
}

func (rt *SessionRuntime) takeDelivering(ids []string) []QueuedItem {
	if len(rt.deliveringSteers) == 0 || len(ids) == 0 {
		return nil
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			want[id] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	var taken []QueuedItem
	kept := rt.deliveringSteers[:0]
	for _, it := range rt.deliveringSteers {
		if want[it.Prompt.ID] {
			cp := it.clone()
			cp.Prompt.Delivering = false
			taken = append(taken, cp)
		} else {
			kept = append(kept, it)
		}
	}
	rt.deliveringSteers = kept
	return taken
}

// MergeQueuedPrompts folds one or more queued follow-up messages into a single
// combined prompt + deduplicated attachment list in submission order.
// Identical non-image file attachments are deduplicated, while attachments
// sharing the same path with different content/labels/options are all preserved.
func MergeQueuedPrompts(items []QueuedPrompt) (string, []ContextAttachment) {
	if len(items) == 0 {
		return "", nil
	}
	if len(items) == 1 {
		return strings.TrimSpace(items[0].Text), slices.Clone(items[0].Attachments)
	}
	var texts []string
	var atts []ContextAttachment
	seenAtt := make(map[ContextAttachment]bool)
	for _, it := range items {
		if s := strings.TrimSpace(it.Text); s != "" {
			texts = append(texts, s)
		}
		for _, att := range it.Attachments {
			if att.Kind != "image" && att.Path != "" {
				if seenAtt[att] {
					continue
				}
				seenAtt[att] = true
			}
			atts = append(atts, att)
		}
	}
	return strings.Join(texts, "\n\n"), atts
}

// ErrManagerClosed is returned when sending or starting work on a closed Manager.
var ErrManagerClosed = errors.New("ai manager closed")

// ErrSessionBusy is returned by SendDeliveryIfIdle when the target session
// already has an active turn or another writable session holds the same workdir.
var ErrSessionBusy = errors.New("ai session is busy")

// ErrSessionBlocked is returned by SendDeliveryIfIdle when the target session
// has blocking pending approvals or interactive questions.
var ErrSessionBlocked = errors.New("ai session has blocking pending requests")

// ErrDeliveryAlreadyAccepted is returned by SendDeliveryIfIdle when deliveryID
// has already been accepted into the target session.
var ErrDeliveryAlreadyAccepted = errors.New("delegation delivery already accepted")

// ErrTurnStillStopping is returned by waitForTurnFinish when a canceled turn's
// backend has not exited within waitCancelDrainTimeout. Callers holding
// exclusive locks must keep them held and wait on Manager.SessionExitChan
// before finalizing cancellation.
var ErrTurnStillStopping = errors.New("ai turn still stopping after cancel")

// ErrSessionReplaced is returned when an ordered session save or transactional
// worktree rebind detects that the session object in Manager was replaced or
// removed concurrently.
var ErrSessionReplaced = errors.New("session replaced concurrently")

// ErrSessionVersionConflict is returned when a whole-session write targets a
// session file whose process-wide committed version moved ahead concurrently
// (for example, another window persisted newer messages or delivery receipts).
var ErrSessionVersionConflict = errors.New("ai session file changed concurrently")

// ErrSessionPolicyDrift is returned when a session's execution policy or
// workspace/worktree binding was tightened or changed concurrently (locally or
// in another window) before turn admission or tool execution.
var ErrSessionPolicyDrift = errors.New("ai session execution policy changed concurrently")

// ErrPlanProposalNotPending is returned when attempting to approve or dismiss
// a plan proposal that is missing or no longer pending.
var ErrPlanProposalNotPending = errors.New("plan proposal is no longer pending")

// PreBackendRejectionError wraps an error returned when a turn was rejected
// BEFORE entering backend.RunTurn (for example, initial persistence failure,
// version conflict, concurrent session deletion/replacement, policy drift, or
// pre-backend admission denial). Callers can distinguish pre-backend
// rejections from post-backend execution failures via IsPreBackendRejection.
type PreBackendRejectionError struct {
	Err error
}

func (e *PreBackendRejectionError) Error() string {
	if e == nil || e.Err == nil {
		return "turn rejected before backend entry"
	}
	return e.Err.Error()
}

func (e *PreBackendRejectionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// WrapPreBackendRejection marks err as a pre-backend rejection while
// preserving errors.Is / errors.As matching on the underlying cause.
func WrapPreBackendRejection(err error) error {
	if err == nil || IsPreBackendRejection(err) {
		return err
	}
	return &PreBackendRejectionError{Err: err}
}

// IsPreBackendRejection reports whether err indicates that a turn was rejected
// before entering backend.RunTurn.
func IsPreBackendRejection(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrSessionBusy) {
		return true
	}
	var target *PreBackendRejectionError
	return errors.As(err, &target)
}

func approvalStrictness(a ApprovalPolicy) int {
	switch a {
	case ApprovalBypass:
		return 0
	case ApprovalAuto:
		return 1
	case ApprovalReview, "":
		return 2
	case ApprovalReadOnly:
		return 3
	default:
		return 2
	}
}

// StricterApprovalPolicy returns the stricter of a and b (ordering from least
// to most restrictive: bypass < auto < review < dontAsk/ApprovalReadOnly).
func StricterApprovalPolicy(a, b ApprovalPolicy) ApprovalPolicy {
	if b == "" {
		return a
	}
	if a == "" {
		return b
	}
	if approvalStrictness(b) > approvalStrictness(a) {
		return b
	}
	return a
}

func sameCanonicalOrEmptyDir(a, b string) bool {
	ra := rawFSPath(a)
	rb := rawFSPath(b)
	if ra == "" && rb == "" {
		return true
	}
	if ra == "" || rb == "" {
		return false
	}
	return sameCanonicalWorkspaceDir(ra, rb)
}

// LatestEffectivePolicy merges the Manager's local session state with the
// process-wide canonical sessionFileCoord state (shared across independent
// windows pointing at the same session directory) and returns the authoritative
// effective execution policy, binding, and deletion state for sessionID.
// Callers must NOT hold m.mu when calling LatestEffectivePolicy.
func (m *Manager) LatestEffectivePolicy(sessionID string) (SessionPolicyState, bool) {
	if m == nil {
		return SessionPolicyState{}, false
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return SessionPolicyState{}, false
	}
	m.mu.RLock()
	store := m.store
	delEpoch := m.sessionDeleteEpoch[sid]
	rt := m.sessions[sid]
	var localState SessionPolicyState
	var hasLocal bool
	var wsRoot string
	if rt != nil && rt.Session != nil {
		hasLocal = true
		localState = sessionPolicyStateFromSession(rt.Session, rt.coordCommitSeq, rt.coordDelSeq)
		if rt.localScopeEpoch > localState.ScopeEpoch {
			localState.ScopeEpoch = rt.localScopeEpoch
		}
		localState.PendingRebind = rt.rebindInFlight
		wsRoot = rt.Session.WorkspaceRoot
	}
	m.mu.RUnlock()

	var coordState SessionPolicyState
	var hasCoord bool
	if store != nil {
		if !isEmptyFSPath(wsRoot) {
			coordState, hasCoord = store.LatestPolicyStateForWorkspace(wsRoot, sid)
		} else {
			coordState, hasCoord = store.LatestPolicyState(sid)
		}
	}

	if !hasLocal && !hasCoord {
		if delEpoch > 0 {
			return SessionPolicyState{Initialized: true, Deleted: true}, true
		}
		return SessionPolicyState{}, false
	}
	if !hasLocal {
		return coordState, true
	}
	if !hasCoord {
		return localState, true
	}
	if coordState.Deleted || coordState.DeleteSeq > localState.DeleteSeq {
		out := coordState
		out.Deleted = true
		return out, true
	}
	if coordState.CommitSeq > localState.CommitSeq {
		out := coordState
		if localState.ScopeEpoch > out.ScopeEpoch {
			out.ScopeEpoch = localState.ScopeEpoch
		}
		out.PendingRebind = out.PendingRebind || localState.PendingRebind
		if localState.ForceReadOnly {
			out.ForceReadOnly = true
			if out.Mode != ModePlan {
				out.Mode = ModeAsk
			}
			out.Approval = ApprovalReadOnly
		}
		if (localState.Mode == ModeAsk || localState.Mode == ModePlan) && (out.Mode == ModeAgent || out.Mode == "") {
			out.Mode = localState.Mode
		}
		out.Approval = StricterApprovalPolicy(out.Approval, localState.Approval)
		return out, true
	}
	if coordState.ScopeEpoch > localState.ScopeEpoch {
		localState.ScopeEpoch = coordState.ScopeEpoch
	}
	localState.PendingRebind = localState.PendingRebind || coordState.PendingRebind
	return localState, true
}

func sameEffectiveModel(a, b string) bool {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	if strings.EqualFold(ta, "default") {
		ta = ""
	}
	if strings.EqualFold(tb, "default") {
		tb = ""
	}
	return ta == tb
}

// CheckLiveExecutionPolicy verifies that sessionID has not been deleted
// (locally or in another window), has not drifted in target/workspace/worktree
// or backend/model/ContextEpoch binding or entered a pending rebind, and—when
// requireWritable is true—has not been tightened to ForceReadOnly, ModeAsk, or
// ModePlan relative to frozen.
// Benign metadata changes (such as Title or Pinned) are allowed.
func (m *Manager) CheckLiveExecutionPolicy(sessionID string, frozen SessionPolicyState, requireWritable bool) error {
	return m.checkLiveExecutionPolicyRoute(sessionID, frozen, requireWritable)
}

func (m *Manager) checkLiveExecutionPolicyRoute(sessionID string, frozen SessionPolicyState, requireWritable bool) error {
	if m == nil || m.IsClosed() {
		return ErrManagerClosed
	}
	live, ok := m.LatestEffectivePolicy(sessionID)
	if !ok {
		if frozen.Initialized {
			return ErrSessionReplaced
		}
		return nil
	}
	if live.Deleted || (frozen.Initialized && live.DeleteSeq > frozen.DeleteSeq) {
		return ErrSessionReplaced
	}
	if live.PendingRebind {
		return fmt.Errorf("%w: worktree rebind in progress", ErrSessionPolicyDrift)
	}
	if frozen.Initialized {
		if strings.TrimSpace(live.TargetID) != strings.TrimSpace(frozen.TargetID) {
			return fmt.Errorf("%w: session target changed", ErrSessionPolicyDrift)
		}
		if !sameCanonicalOrEmptyDir(live.WorkspaceRoot, frozen.WorkspaceRoot) {
			return fmt.Errorf("%w: session workspace changed", ErrSessionPolicyDrift)
		}
		if !sameCanonicalOrEmptyDir(live.BoundWorkdir, frozen.BoundWorkdir) {
			return fmt.Errorf("%w: session workdir binding changed", ErrSessionPolicyDrift)
		}
		if !sameCanonicalOrEmptyDir(live.BoundRepoRoot, frozen.BoundRepoRoot) {
			return fmt.Errorf("%w: session repo binding changed", ErrSessionPolicyDrift)
		}
		if live.BoundIsWorktree != frozen.BoundIsWorktree ||
			!sameCanonicalOrEmptyDir(live.BoundWorktreeGitDir, frozen.BoundWorktreeGitDir) ||
			strings.TrimSpace(live.BoundWorktreeID) != strings.TrimSpace(frozen.BoundWorktreeID) ||
			live.BoundBranchDetached != frozen.BoundBranchDetached ||
			strings.TrimSpace(live.BoundBranch) != strings.TrimSpace(frozen.BoundBranch) {
			return fmt.Errorf("%w: session worktree binding changed", ErrSessionPolicyDrift)
		}
		// Route validity (backend ID/kind, effective model, ContextEpoch) applies
		// unconditionally to BOTH writable AND read-only turns/tools/HTTP calls.
		if frozen.BackendID != "" && live.BackendID != "" && live.BackendID != frozen.BackendID {
			return fmt.Errorf("%w: session backend changed from %q to %q", ErrSessionPolicyDrift, frozen.BackendID, live.BackendID)
		}
		if frozen.BackendKind != "" && live.BackendKind != "" && live.BackendKind != frozen.BackendKind {
			return fmt.Errorf("%w: session backend kind changed from %q to %q", ErrSessionPolicyDrift, frozen.BackendKind, live.BackendKind)
		}
		if !sameEffectiveModel(frozen.Model, "") && !sameEffectiveModel(live.Model, frozen.Model) {
			return fmt.Errorf("%w: session model changed from %q to %q", ErrSessionPolicyDrift, frozen.Model, live.Model)
		}
		if live.ContextEpoch != frozen.ContextEpoch {
			return fmt.Errorf("%w: session context epoch changed from %d to %d", ErrSessionPolicyDrift, frozen.ContextEpoch, live.ContextEpoch)
		}
		if requireWritable && live.ScopeRoot != frozen.ScopeRoot {
			return fmt.Errorf("%w: session scope root changed", ErrSessionPolicyDrift)
		}
		if requireWritable && live.FollowActiveFile != frozen.FollowActiveFile {
			return fmt.Errorf("%w: session scope follow-active-file changed", ErrSessionPolicyDrift)
		}
		if requireWritable && live.ScopeEpoch != frozen.ScopeEpoch {
			return fmt.Errorf("%w: session scope epoch changed from %d to %d", ErrSessionPolicyDrift, frozen.ScopeEpoch, live.ScopeEpoch)
		}
	}
	if requireWritable {
		if live.ForceReadOnly {
			return fmt.Errorf("%w: session is now force read-only", ErrSessionPolicyDrift)
		}
		if live.Mode == ModeAsk || live.Mode == ModePlan {
			return fmt.Errorf("%w: session mode tightened to %s", ErrSessionPolicyDrift, live.Mode)
		}
	}
	return nil
}

func (m *Manager) checkLiveExecutionPolicyForAdmission(sessionID string, frozen SessionPolicyState, requireWritable bool) error {
	if err := m.CheckLiveExecutionPolicy(sessionID, frozen, requireWritable); err != nil {
		return err
	}
	live, ok := m.LatestEffectivePolicy(sessionID)
	if !ok || !live.Initialized {
		return nil
	}
	if frozen.Initialized {
		if frozen.BackendID != "" && live.BackendID != "" && live.BackendID != frozen.BackendID {
			return fmt.Errorf("%w: session backend changed from %q to %q before admission", ErrSessionPolicyDrift, frozen.BackendID, live.BackendID)
		}
		if frozen.BackendKind != "" && live.BackendKind != "" && live.BackendKind != frozen.BackendKind {
			return fmt.Errorf("%w: session backend kind changed from %q to %q before admission", ErrSessionPolicyDrift, frozen.BackendKind, live.BackendKind)
		}
		if !sameEffectiveModel(live.Model, frozen.Model) && (live.Model != "" || live.CommitSeq > frozen.CommitSeq) {
			return fmt.Errorf("%w: session model changed from %q to %q before admission", ErrSessionPolicyDrift, frozen.Model, live.Model)
		}
		if live.ContextEpoch != frozen.ContextEpoch {
			return fmt.Errorf("%w: session context epoch changed from %d to %d before admission", ErrSessionPolicyDrift, frozen.ContextEpoch, live.ContextEpoch)
		}
	}
	if !requireWritable {
		return nil
	}
	if live.Approval == ApprovalReadOnly {
		return fmt.Errorf("%w: session approval tightened to %s", ErrSessionPolicyDrift, live.Approval)
	}
	if frozen.Initialized && frozen.Approval != "" && approvalStrictness(live.Approval) > approvalStrictness(frozen.Approval) {
		return fmt.Errorf("%w: session approval tightened to %s", ErrSessionPolicyDrift, live.Approval)
	}
	return nil
}

// effectiveTurnPolicy returns the authoritative (mode, approval, readOnly)
// enforcement tuple for session. When session.ForceReadOnly is true, the
// session is immutably clamped to read-only (ModeAsk, or ModePlan if already
// ModePlan, never ModeAgent) with ApprovalReadOnly regardless of any in-memory
// mutations to session.Mode or session.Approval.
func effectiveTurnPolicy(session *Session) (AgentMode, ApprovalPolicy, bool) {
	if session == nil {
		return ModeAsk, ApprovalReadOnly, true
	}
	mode := session.Mode
	approval := session.Approval
	if session.ForceReadOnly {
		if mode != ModePlan {
			mode = ModeAsk
		}
		approval = ApprovalReadOnly
		return mode, approval, true
	}
	readOnly := approval == ApprovalReadOnly || mode == ModeAsk || mode == ModePlan
	return mode, approval, readOnly
}

var managerSeqCounter atomic.Uint64

// Manager coordinates multiple concurrent AI sessions, Pre-Turn Checkpoint
// lifecycle hooks on Engine, streaming Event folding, Stop/Queue controls,
// and automatic session persistence.
type Manager struct {
	eng        *engine.Engine
	store      *SessionStore
	broker     *ApprovalBroker
	onChange   func()
	managerSeq uint64

	mu                               sync.RWMutex
	saveMu                           sync.Mutex
	lastSavedRev                     map[string]uint64                // guarded by mu
	lastSavedEpoch                   map[string]uint64                // guarded by mu
	lastSavedFileSeq                 map[string]uint64                // guarded by mu
	lastSavedCoordDelSeq             map[string]uint64                // guarded by mu
	sessionDeleteEpoch               map[string]uint64                // monotonic per-session tombstone counter guarded by mu
	orphanedReconfirm                map[string][]PendingReconfirmRef // unsent prompts preserved if a session runtime was detached without DeleteSession, guarded by mu
	orphanedReconfirmRev             map[string]uint64                // monotonic list revision per orphaned session, guarded by mu
	reconfirmEntryVerSeq             atomic.Uint64                    // monotonic EntryVersion assigned to every PendingReconfirmRef insert
	provisionalDeliveries            map[string]map[string]uint64     // sessionID -> deliveryID -> turnEpoch (pre-admission reservation, NOT an accepted receipt), guarded by mu
	nextActiveTurnID                 uint64                           // guarded by mu
	nextSessionEpoch                 uint64                           // strictly monotonic session mount epoch across PutSession/DeleteSession, guarded by mu
	activeTurns                      map[uint64]*activeTurnExecution  // live and draining backend executions, guarded by mu
	closed                           bool
	turnWG                           sync.WaitGroup
	sessions                         map[string]*SessionRuntime
	selectedFolder                   string // project selected without an active document
	backends                         map[string]Backend
	backendGen                       map[string]uint64 // monotonic per-backend-ID generation incremented when an instance is replaced
	backendOrder                     []string
	cliSlashCommands                 []string
	discoveredACP                    []DiscoveredACP
	lastCfg                          config.AIAgentSettings
	lastGodeBin                      string
	mcpGatewayURL                    string
	mcpInternalToken                 string
	hasCfg                           bool
	beforeDequeueHook                func(sessionID string) error
	beforeTurnStartHook              func(TurnStartAdmission) error
	beforeToolWriteHook              func(sessionID, toolName string, resolvedPaths []string) error
	onAsyncPreBackendCancelHook      func(sessionID, prompt string, attachments []ContextAttachment, err error)
	onAsyncPreBackendCancelItemsHook func(sessionID string, items []QueuedItem, err error)
	onDeliveryOutcomeHook            func(DeliveryAttempt)

	mcpRuntime              map[string]*MCPSessionSnapshot
	mcpSessionInvalidSeq    map[string]uint64 // per-session refresh invalidation floor (even before first snapshot, F4)
	mcpOpSeq                atomic.Uint64
	mcpIncidentSeq          atomic.Uint64
	mcpCfgRev               atomic.Uint64
	mcpSnapshotRev          atomic.Uint64
	mcpRefreshSeq           atomic.Uint64
	mcpHomeDir              string        // optional override for deterministic tests
	mcpCodexBin             string        // optional override for deterministic tests
	mcpStaticReadHook       func()        // optional deterministic synchronization hook for tests
	mcpNotifyPhase0Hook     func()        // optional deterministic synchronization hook inside Phase 0 RLock for tests
	mcpDeferredPollInterval time.Duration // optional override for claude.ai connector browser polling tests
	mcpDeferredPollTimeout  time.Duration // optional override for claude.ai connector browser polling tests
}

// NewManager creates an AI session Manager wired to eng and store.
func NewManager(eng *engine.Engine, store *SessionStore, onChange func()) *Manager {
	if store == nil {
		store = NewSessionStore("")
	}
	m := &Manager{
		eng:                   eng,
		store:                 store,
		onChange:              onChange,
		managerSeq:            managerSeqCounter.Add(1),
		lastSavedRev:          make(map[string]uint64),
		lastSavedEpoch:        make(map[string]uint64),
		lastSavedFileSeq:      make(map[string]uint64),
		lastSavedCoordDelSeq:  make(map[string]uint64),
		sessionDeleteEpoch:    make(map[string]uint64),
		orphanedReconfirm:     make(map[string][]PendingReconfirmRef),
		orphanedReconfirmRev:  make(map[string]uint64),
		provisionalDeliveries: make(map[string]map[string]uint64),
		activeTurns:           make(map[uint64]*activeTurnExecution),
		sessions:              make(map[string]*SessionRuntime),
		backends:              make(map[string]Backend),
		backendGen:            make(map[string]uint64),
		mcpRuntime:            make(map[string]*MCPSessionSnapshot),
	}
	m.broker = NewApprovalBroker(m.notify)
	m.broker.grantAllowed = m.commandGrantAllowed
	m.broker.authorityKey = m.sessionAuthorityKey
	m.broker.authoritySnapshot = m.sessionAuthoritySnapshot
	m.broker.SetRootHooks(m.captureApprovalTargetRoots, m.verifyApprovalRootIdentity)
	store.registerManager(m)
	return m
}

func (m *Manager) verifyApprovalRootIdentity(id engine.RootIdentity) error {
	var eng *engine.Engine
	if m != nil {
		m.mu.RLock()
		eng = m.eng
		m.mu.RUnlock()
	}
	return eng.VerifyRootIdentity(id)
}

func (m *Manager) captureApprovalTargetRoots(p PendingApproval) ([]engine.RootIdentity, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.RLock()
	eng := m.eng
	m.mu.RUnlock()
	if eng == nil {
		return nil, false
	}
	seenCanon := make(map[string]bool)
	var out []engine.RootIdentity
	addID := func(id engine.RootIdentity, err error) {
		if err != nil || !id.Active || id.CanonDir == "" {
			return
		}
		if seenCanon[id.CanonDir] {
			return
		}
		seenCanon[id.CanonDir] = true
		out = append(out, id)
	}
	addPath := func(pathStr string) {
		pathStr = strings.TrimSpace(pathStr)
		if pathStr == "" {
			return
		}
		id, err := eng.CaptureRootIdentityForPath(pathStr)
		addID(id, err)
	}
	addRoot := func(sel string) {
		sel = strings.TrimSpace(sel)
		if sel == "" {
			return
		}
		id, err := eng.CaptureRootIdentity(sel)
		addID(id, err)
	}

	if p.Command != nil {
		if p.Command.TargetDir != "" {
			addPath(p.Command.TargetDir)
		}
		if p.Command.Directory != "" {
			addPath(p.Command.Directory)
		}
		if len(out) == 0 && p.Command.Project != "" {
			addRoot(p.Command.Project)
		}
	}

	if rawJSON := strings.TrimSpace(p.InputJSON); rawJSON != "" {
		var raw map[string]any
		if json.Unmarshal([]byte(rawJSON), &raw) == nil && raw != nil {
			rootSel, _ := raw["root"].(string)
			if strings.TrimSpace(rootSel) != "" {
				addRoot(rootSel)
			}
			for _, key := range []string{"path", "old_path", "new_path", "file", "directory", "workdir"} {
				if v, ok := raw[key].(string); ok && strings.TrimSpace(v) != "" {
					if strings.TrimSpace(rootSel) != "" && !filepath.IsAbs(v) && !strings.Contains(filepath.ToSlash(v), "/") {
						addPath(strings.TrimSpace(rootSel) + "/" + v)
					} else {
						addPath(v)
					}
				}
			}
			for _, key := range []string{"paths", "files"} {
				if arr, ok := raw[key].([]any); ok {
					for _, elem := range arr {
						if v, ok := elem.(string); ok && strings.TrimSpace(v) != "" {
							if strings.TrimSpace(rootSel) != "" && !filepath.IsAbs(v) && !strings.Contains(filepath.ToSlash(v), "/") {
								addPath(strings.TrimSpace(rootSel) + "/" + v)
							} else {
								addPath(v)
							}
						}
					}
				}
			}
			if arr, ok := raw["edits"].([]any); ok {
				for _, elem := range arr {
					if obj, ok := elem.(map[string]any); ok {
						if v, ok := obj["path"].(string); ok && strings.TrimSpace(v) != "" {
							addPath(v)
						}
					}
				}
			}
		}
	}

	if len(out) == 0 && strings.TrimSpace(p.Target) != "" {
		target := strings.TrimSpace(p.Target)
		if filepath.IsAbs(target) {
			addPath(target)
		} else {
			roots := eng.WorkspaceRoots()
			slash := filepath.ToSlash(strings.TrimPrefix(target, "./"))
			alias, _, _ := strings.Cut(slash, "/")
			matchedAlias := false
			for _, r := range roots {
				if r.Name == alias || r.Name == slash {
					matchedAlias = true
					break
				}
			}
			if matchedAlias {
				addPath(target)
			} else {
				switch p.ToolName {
				case "editor_edit", "workspace_create_file", "workspace_delete_path", "workspace_rename_path", "lsp_format", "git_stage", "git_commit":
					addPath(target)
				}
			}
		}
	}
	return out, len(out) > 0
}

// captureScopeAndActiveFile resolves the effective workspace scope, full
// VisibleAtAdmission root set, AllowedRoots, and optional ActiveFile strictly
// OUTSIDE Manager.mu. It retries briefly if the Engine's WorkspaceRootsVersion
// changes concurrently mid-capture so VisibleAtAdmission and AllowedRoots
// always form one consistent snapshot.
func (m *Manager) captureScopeAndActiveFile(
	ctx context.Context,
	scopeRoot string,
	followActiveFile bool,
	scopeEpoch uint64,
	eng *engine.Engine,
	selectedFolder string,
	wantActiveFile bool,
) (ScopeBinding, string, error) {
	if eng == nil {
		return ScopeBinding{
			ScopeRoot:        scopeRoot,
			FollowActiveFile: followActiveFile,
			ScopeEpoch:       scopeEpoch,
			EffectiveRoot:    scopeRoot,
			Captured:         true,
		}, "", nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 0; attempt < 4; attempt++ {
		verBefore := eng.WorkspaceRootsVersion()
		activeFile := ""
		if wantActiveFile || followActiveFile {
			if ac, err := eng.ActiveContext(ctx); err == nil && ac != nil {
				activeFile = ac.ActiveFile
			}
		}
		activeFileRoot := ""
		if followActiveFile {
			if activeFile != "" {
				activeFileRoot = activeFile
			} else if selectedFolder != "" {
				activeFileRoot = selectedFolder
			}
		}
		_, visibleRoots, visErr := eng.CaptureAllowedRootIdentities("", false, "")
		if visErr != nil {
			return ScopeBinding{
				ScopeRoot:        scopeRoot,
				FollowActiveFile: followActiveFile,
				ScopeEpoch:       scopeEpoch,
				EngineRef:        eng,
				Captured:         false,
			}, "", visErr
		}
		var effRoot string
		var allowedRoots []engine.RootIdentity
		consistent := true
		if !followActiveFile && strings.TrimSpace(scopeRoot) == "" {
			effRoot = ""
			allowedRoots = append([]engine.RootIdentity(nil), visibleRoots...)
		} else {
			var err error
			effRoot, allowedRoots, err = eng.CaptureAllowedRootIdentities(scopeRoot, followActiveFile, activeFileRoot)
			if err != nil {
				return ScopeBinding{
					ScopeRoot:        scopeRoot,
					FollowActiveFile: followActiveFile,
					ScopeEpoch:       scopeEpoch,
					EngineRef:        eng,
					Captured:         false,
				}, "", err
			}
			for _, allowed := range allowedRoots {
				if !slices.ContainsFunc(visibleRoots, func(vis engine.RootIdentity) bool {
					return strictSameRootIdentity(vis, allowed)
				}) {
					consistent = false
					break
				}
			}
		}
		verAfter := eng.WorkspaceRootsVersion()
		if consistent && verBefore == verAfter {
			return ScopeBinding{
				ScopeRoot:          scopeRoot,
				FollowActiveFile:   followActiveFile,
				ScopeEpoch:         scopeEpoch,
				EffectiveRoot:      effRoot,
				AllowedRoots:       allowedRoots,
				VisibleAtAdmission: visibleRoots,
				RootsVersion:       verAfter,
				EngineRef:          eng,
				Captured:           true,
			}, activeFile, nil
		}
	}
	return ScopeBinding{
		ScopeRoot:        scopeRoot,
		FollowActiveFile: followActiveFile,
		ScopeEpoch:       scopeEpoch,
		EngineRef:        eng,
		Captured:         false,
	}, "", fmt.Errorf("%w: workspace roots changed concurrently during scope capture", ErrSessionPolicyDrift)
}

// captureScopeBinding resolves the effective workspace scope and physical
// RootIdentities strictly OUTSIDE Manager.mu.
func (m *Manager) captureScopeBinding(
	_ string,
	scopeRoot string,
	followActiveFile bool,
	scopeEpoch uint64,
	eng *engine.Engine,
	selectedFolder string,
) (ScopeBinding, error) {
	sb, _, err := m.captureScopeAndActiveFile(context.Background(), scopeRoot, followActiveFile, scopeEpoch, eng, selectedFolder, followActiveFile)
	return sb, err
}

// queueClassifyContext carries pre-captured cross-window policy, live
// ScopeBinding, and per-item physical root verification results computed
// strictly OUTSIDE Manager.mu so classifyQueuedItemLocked performs zero I/O or
// lock inversions.
type queueClassifyContext struct {
	pol           SessionPolicyState
	hasPol        bool
	curScope      ScopeBinding
	hasCurScope   bool
	curActiveFile string
	curScopeErr   error
	eng           *engine.Engine
	invalidItems  map[uint64]bool
	verifiedItems map[uint64]bool
}

func (m *Manager) prepareQueueClassifyContext(sessionID string, turnEngine *engine.Engine, extraItems ...QueuedItem) queueClassifyContext {
	var qctx queueClassifyContext
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return qctx
	}
	qctx.pol, qctx.hasPol = m.LatestEffectivePolicy(sessionID)

	type itemCheck struct {
		seq   uint64
		scope ScopeBinding
	}
	var checks []itemCheck
	var curScopeRoot string
	var curFollow bool
	var curScopeEpoch uint64
	var curIsolated bool
	var selectedFolder string

	m.mu.RLock()
	eng := turnEngine
	if eng == nil {
		eng = m.eng
	}
	qctx.eng = eng
	selectedFolder = m.selectedFolder
	if rt := m.sessions[sessionID]; rt != nil {
		if eng == nil && rt.activeTurnEngine != nil {
			eng = rt.activeTurnEngine
			qctx.eng = eng
		}
		if rt.Session != nil {
			curScopeRoot = rt.Session.ScopeRoot
			curFollow = rt.Session.FollowActiveFile
			curScopeEpoch = rt.Session.ScopeEpoch
		}
		if rt.localScopeEpoch > curScopeEpoch {
			curScopeEpoch = rt.localScopeEpoch
		}
		if qctx.hasPol && qctx.pol.Initialized {
			if qctx.pol.ScopeEpoch > curScopeEpoch {
				curScopeEpoch = qctx.pol.ScopeEpoch
			}
			polAuth := qctx.pol.Deleted || qctx.pol.DeleteSeq > rt.coordDelSeq || qctx.pol.CommitSeq > rt.coordCommitSeq || qctx.pol.PendingRebind
			if polAuth {
				curScopeRoot = qctx.pol.ScopeRoot
				curFollow = qctx.pol.FollowActiveFile
				if qctx.pol.ScopeEpoch > curScopeEpoch {
					curScopeEpoch = qctx.pol.ScopeEpoch
				}
			}
		}
		curIsolated = rt.isolated
		if rt.isolated {
			curScopeRoot = ""
			curFollow = false
		}
		for _, it := range rt.queuedItems {
			if it.Origin.Scope.Captured {
				checks = append(checks, itemCheck{seq: it.Seq, scope: it.Origin.Scope.Clone()})
			}
		}
		for _, it := range rt.deliveringSteers {
			if it.Origin.Scope.Captured {
				checks = append(checks, itemCheck{seq: it.Seq, scope: it.Origin.Scope.Clone()})
			}
		}
		if rt.pendingSteer != nil {
			for _, it := range rt.pendingSteer.Items {
				if it.Origin.Scope.Captured {
					checks = append(checks, itemCheck{seq: it.Seq, scope: it.Origin.Scope.Clone()})
				}
			}
		}
	} else if qctx.hasPol && qctx.pol.Initialized {
		curScopeRoot = qctx.pol.ScopeRoot
		curFollow = qctx.pol.FollowActiveFile
		curScopeEpoch = qctx.pol.ScopeEpoch
	}
	m.mu.RUnlock()

	for _, it := range extraItems {
		if it.Origin.Scope.Captured {
			checks = append(checks, itemCheck{seq: it.Seq, scope: it.Origin.Scope.Clone()})
		}
	}

	curScope, curActiveFile, curScopeErr := m.captureScopeAndActiveFile(context.Background(), curScopeRoot, curFollow, curScopeEpoch, eng, selectedFolder, !curIsolated)
	qctx.curScopeErr = curScopeErr
	if curScopeErr == nil {
		qctx.curScope = curScope
		qctx.hasCurScope = true
		qctx.curActiveFile = curActiveFile
	}
	if len(checks) > 0 {
		qctx.invalidItems = make(map[uint64]bool)
		qctx.verifiedItems = make(map[uint64]bool)
		for _, ck := range checks {
			if err := ck.scope.Verify(eng); err != nil {
				qctx.invalidItems[ck.seq] = true
			} else {
				qctx.verifiedItems[ck.seq] = true
			}
		}
	}
	return qctx
}

// sessionAuthoritySnapshot returns the tiered AuthoritySnapshot for sessionID,
// separating route/policy authority from monotonic ScopeEpoch + resolved active
// scope root (when FollowActiveFile is enabled). Called strictly OUTSIDE
// ApprovalBroker.mu so lock ordering remains acyclic.
func (m *Manager) sessionAuthoritySnapshot(sessionID string) (AuthoritySnapshot, bool) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return AuthoritySnapshot{}, false
	}
	live, hasLive := m.LatestEffectivePolicy(sessionID)
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return AuthoritySnapshot{Closed: true}, true
	}
	delEpoch := m.sessionDeleteEpoch[sessionID]
	var sessEpoch uint64
	var localSess *Session
	var localScopeEpoch uint64
	if rt := m.sessions[sessionID]; rt != nil {
		sessEpoch = rt.sessionEpoch.Load()
		localSess = rt.Session
		localScopeEpoch = rt.localScopeEpoch
	}
	if !hasLive && localSess == nil && delEpoch == 0 {
		m.mu.RUnlock()
		return AuthoritySnapshot{}, false
	}
	snap := AuthoritySnapshot{
		DelEpoch:     delEpoch,
		SessionEpoch: sessEpoch,
	}
	if hasLive && live.Initialized {
		if live.Deleted {
			snap.Deleted = true
			snap.DeleteSeq = live.DeleteSeq
			m.mu.RUnlock()
			return snap, true
		}
		snap.DeleteSeq = live.DeleteSeq
		snap.BackendID = strings.TrimSpace(live.BackendID)
		snap.BackendKind = live.BackendKind
		snap.Model = strings.TrimSpace(live.Model)
		snap.ContextEpoch = live.ContextEpoch
		snap.TargetID = strings.TrimSpace(live.TargetID)
		snap.BoundWorkdir = live.BoundWorkdir
		snap.BoundWorktreeID = strings.TrimSpace(live.BoundWorktreeID)
		snap.ForceReadOnly = live.ForceReadOnly
		snap.Mode = live.Mode
		snap.Approval = live.Approval
		snap.ScopeEpoch = live.ScopeEpoch
		snap.ScopeRoot = live.ScopeRoot
		snap.FollowActiveFile = live.FollowActiveFile
	} else if localSess != nil {
		snap.BackendID = strings.TrimSpace(localSess.BackendID)
		snap.BackendKind = localSess.BackendKind
		snap.Model = strings.TrimSpace(localSess.Model)
		snap.ContextEpoch = localSess.ContextEpoch
		snap.TargetID = strings.TrimSpace(localSess.TargetID)
		snap.BoundWorkdir = localSess.BoundWorkdir
		snap.BoundWorktreeID = strings.TrimSpace(localSess.BoundWorktreeInstanceID)
		snap.ForceReadOnly = localSess.ForceReadOnly
		snap.Mode = localSess.Mode
		snap.Approval = localSess.Approval
		snap.ScopeEpoch = localSess.ScopeEpoch
		snap.ScopeRoot = localSess.ScopeRoot
		snap.FollowActiveFile = localSess.FollowActiveFile
	}
	if localScopeEpoch > snap.ScopeEpoch {
		snap.ScopeEpoch = localScopeEpoch
	}
	if strings.EqualFold(snap.Model, "default") {
		snap.Model = ""
	}
	snap.BackendGen = m.backendGen[snap.BackendID]
	eng := m.eng
	selectedFolder := m.selectedFolder
	m.mu.RUnlock()

	snap.EffectiveScope = snap.ScopeRoot
	if snap.FollowActiveFile && eng != nil {
		roots := eng.WorkspaceRoots()
		if len(roots) > 1 {
			activeFile := ""
			if ac, err := eng.ActiveContext(context.Background()); err == nil && ac != nil {
				activeFile = ac.ActiveFile
			}
			eff := roots[0].Name
			alias, _, _ := strings.Cut(filepath.ToSlash(activeFile), "/")
			for _, root := range roots {
				if root.Name == alias || (activeFile == "" && root.Dir == selectedFolder) {
					eff = root.Name
					break
				}
			}
			snap.EffectiveScope = eff
		}
	}
	return snap, true
}

// sessionAuthorityKey returns a canonical string identifying the session's
// authoritative execution identity (backend ID/kind, registered backend
// generation, effective model, ContextEpoch, scope, worktree/target binding,
// and policy mode/approval), excluding benign metadata such as Title or Pinned.
// Called outside ApprovalBroker.mu so lock order remains strictly acyclic.
func (m *Manager) sessionAuthorityKey(sessionID string) string {
	if m == nil || sessionID == "" {
		return ""
	}
	live, hasLive := m.LatestEffectivePolicy(sessionID)
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return "closed"
	}
	delEpoch := m.sessionDeleteEpoch[sessionID]
	var sessEpoch uint64
	var localSess *Session
	if rt := m.sessions[sessionID]; rt != nil {
		sessEpoch = rt.sessionEpoch.Load()
		localSess = rt.Session
	}
	bid := ""
	bkind := BackendKind("")
	model := ""
	var ctxEpoch uint64
	targetID := ""
	boundWD := ""
	boundWTID := ""
	forceRO := false
	mode := AgentMode("")
	approval := ApprovalPolicy("")
	if hasLive && live.Initialized {
		if live.Deleted {
			m.mu.RUnlock()
			return fmt.Sprintf("deleted:%d:%d", delEpoch, live.DeleteSeq)
		}
		bid = strings.TrimSpace(live.BackendID)
		bkind = live.BackendKind
		model = strings.TrimSpace(live.Model)
		ctxEpoch = live.ContextEpoch
		targetID = strings.TrimSpace(live.TargetID)
		boundWD = live.BoundWorkdir
		boundWTID = strings.TrimSpace(live.BoundWorktreeID)
		forceRO = live.ForceReadOnly
		mode = live.Mode
		approval = live.Approval
	} else if localSess != nil {
		bid = strings.TrimSpace(localSess.BackendID)
		bkind = localSess.BackendKind
		model = strings.TrimSpace(localSess.Model)
		ctxEpoch = localSess.ContextEpoch
		targetID = strings.TrimSpace(localSess.TargetID)
		boundWD = localSess.BoundWorkdir
		boundWTID = strings.TrimSpace(localSess.BoundWorktreeInstanceID)
		forceRO = localSess.ForceReadOnly
		mode = localSess.Mode
		approval = localSess.Approval
	}
	if strings.EqualFold(model, "default") {
		model = ""
	}
	gen := m.backendGen[bid]
	m.mu.RUnlock()
	return fmt.Sprintf("%d|%d|%s|%s|%d|%s|%d|%s|%s|%s|%v|%s|%s",
		delEpoch, sessEpoch, bid, bkind, gen, model, ctxEpoch, targetID, boundWD, boundWTID, forceRO, mode, approval)
}

var (
	errSkipStaleRev      = errors.New("skip stale session revision")
	errRollbackCASRetry  = errors.New("retry detached rollback cas")
	errUpdateMsgRevRetry = errors.New("retry session update after concurrent message delta")
)

func sessionContainsAnyMessageID(s *Session, ids ...string) bool {
	if s == nil || len(s.Messages) == 0 {
		return false
	}
	for _, msg := range s.Messages {
		if msg.ID == "" {
			continue
		}
		for _, want := range ids {
			if want != "" && msg.ID == want {
				return true
			}
		}
	}
	return false
}

func stripMessageIDsFromSession(s *Session, ids ...string) bool {
	if s == nil || len(s.Messages) == 0 {
		return false
	}
	removed := false
	kept := s.Messages[:0]
	for _, msg := range s.Messages {
		drop := false
		if msg.ID != "" {
			for _, want := range ids {
				if want != "" && msg.ID == want {
					drop = true
					break
				}
			}
		}
		if drop {
			removed = true
			continue
		}
		kept = append(kept, msg)
	}
	if removed {
		s.Messages = slices.Clone(kept)
	}
	return removed
}

func (m *Manager) saveSessionOrdered(sessionID string, rev uint64, snap *Session) error {
	var rt *SessionRuntime
	var epoch, delEpoch uint64
	if m != nil {
		m.mu.RLock()
		rt = m.sessions[sessionID]
		if rt != nil {
			epoch = rt.sessionEpoch.Load()
		}
		delEpoch = m.sessionDeleteEpoch[sessionID]
		m.mu.RUnlock()
	}
	return m.saveSessionOrderedEpochDel(sessionID, rt, epoch, delEpoch, rev, snap)
}

func (m *Manager) saveSessionOrderedEpoch(sessionID string, expectedRT *SessionRuntime, expectedEpoch uint64, rev uint64, snap *Session) error {
	var delEpoch uint64
	if m != nil {
		m.mu.RLock()
		delEpoch = m.sessionDeleteEpoch[sessionID]
		m.mu.RUnlock()
	}
	return m.saveSessionOrderedEpochDel(sessionID, expectedRT, expectedEpoch, delEpoch, rev, snap)
}

func (m *Manager) saveSessionOrderedEpochDel(sessionID string, expectedRT *SessionRuntime, expectedEpoch, expectedDelEpoch, rev uint64, snap *Session) error {
	_, _, _, err := m.saveSessionOrderedEpochDelCoordWithOnCommit(sessionID, expectedRT, expectedEpoch, expectedDelEpoch, rev, snap, nil)
	return err
}

func (m *Manager) saveSessionOrderedEpochDelSeq(sessionID string, expectedRT *SessionRuntime, expectedEpoch, expectedDelEpoch, rev uint64, snap *Session) (uint64, error) {
	commitSeq, _, _, err := m.saveSessionOrderedEpochDelCoordWithOnCommit(sessionID, expectedRT, expectedEpoch, expectedDelEpoch, rev, snap, nil)
	return commitSeq, err
}

func (m *Manager) saveSessionOrderedEpochDelCoordWithOnCommit(
	sessionID string,
	expectedRT *SessionRuntime,
	expectedEpoch, expectedDelEpoch, rev uint64,
	snap *Session,
	onCommitLocked func(),
) (commitSeq, coordDelSeq uint64, writtenInfo os.FileInfo, err error) {
	return m.saveSessionOrderedEpochDelCoordWithHooks(
		sessionID, expectedRT, expectedEpoch, expectedDelEpoch, rev, snap, nil, onCommitLocked,
	)
}

func (m *Manager) saveSessionOrderedEpochDelCoordWithHooks(
	sessionID string,
	expectedRT *SessionRuntime,
	expectedEpoch, expectedDelEpoch, rev uint64,
	snap *Session,
	preCommitCheckLocked func() error,
	onCommitLocked func(),
) (commitSeq, coordDelSeq uint64, writtenInfo os.FileInfo, err error) {
	return m.saveSessionOrderedEpochDelCoordWithRetract(
		sessionID, expectedRT, expectedEpoch, expectedDelEpoch, rev, snap, "", preCommitCheckLocked, onCommitLocked,
	)
}

func (m *Manager) saveSessionOrderedEpochDelCoordWithRetract(
	sessionID string,
	expectedRT *SessionRuntime,
	expectedEpoch, expectedDelEpoch, rev uint64,
	snap *Session,
	retractDeliveryID string,
	preCommitCheckLocked func() error,
	onCommitLocked func(),
) (commitSeq, coordDelSeq uint64, writtenInfo os.FileInfo, err error) {
	if m == nil || m.store == nil || snap == nil {
		return 0, 0, nil, nil
	}
	// Sample process-wide file coordinator baseline OUTSIDE m.mu to obey global
	// lock ordering: m.saveMu -> st.saveMu -> coord.mu -> m.mu.
	snapKey := m.store.fileCoordKey(snap.WorkspaceRoot, sessionID)
	var fallbackCoordCommitSeq, fallbackCoordDelSeq uint64
	if !(snap.hasLoadedCoord && snap.loadedCoordPath != "" && snap.loadedCoordPath == snapKey) {
		_, fallbackCoordCommitSeq, fallbackCoordDelSeq, _ = m.store.resolveAttachCoordBaseline(snap.WorkspaceRoot, sessionID, nil, snap)
	}

	m.saveMu.Lock()
	defer m.saveMu.Unlock()

	var expectedCoordCommitSeq, expectedCoordDelSeq uint64
	var hasExpectedCoord bool
	if snap.hasLoadedCoord && snap.loadedCoordPath != "" && snap.loadedCoordPath == snapKey {
		// Snapshot carries capture-time coord provenance: bind validation STRICTLY
		// to the version that snap's contents were cloned from! Never upgrade to a
		// newer rtForCoord.coordCommitSeq observed after waiting on m.saveMu.
		expectedCoordCommitSeq = snap.loadedCommitSeq
		expectedCoordDelSeq = snap.loadedDeleteSeq
		hasExpectedCoord = true
	} else {
		m.mu.RLock()
		rtForCoord := expectedRT
		if rtForCoord == nil {
			rtForCoord = m.sessions[sessionID]
		}
		if rtForCoord != nil && rtForCoord.coordPathKey != "" && rtForCoord.coordPathKey == snapKey {
			expectedCoordCommitSeq = rtForCoord.coordCommitSeq
			expectedCoordDelSeq = rtForCoord.coordDelSeq
			hasExpectedCoord = true
		}
		m.mu.RUnlock()
		if !hasExpectedCoord && snapKey != "" {
			expectedCoordCommitSeq = fallbackCoordCommitSeq
			expectedCoordDelSeq = fallbackCoordDelSeq
			hasExpectedCoord = true
		}
	}

	validateLocked := func() (skip bool, err error) {
		if m.closed {
			return false, ErrSessionReplaced
		}
		if m.sessionDeleteEpoch[sessionID] != expectedDelEpoch {
			return false, ErrSessionReplaced
		}
		if expectedRT != nil {
			if m.sessions[sessionID] != expectedRT || expectedRT.sessionEpoch.Load() != expectedEpoch {
				return false, ErrSessionReplaced
			}
		}
		if expectedEpoch > 0 && m.lastSavedEpoch[sessionID] > expectedEpoch {
			return false, ErrSessionReplaced
		}
		if expectedEpoch == m.lastSavedEpoch[sessionID] && rev > 0 && m.lastSavedRev[sessionID] > rev {
			return true, nil
		}
		return false, nil
	}

	m.mu.RLock()
	skip, err := validateLocked()
	if err == nil && !skip && preCommitCheckLocked != nil {
		err = preCommitCheckLocked()
	}
	m.mu.RUnlock()
	if err != nil {
		return 0, 0, nil, err
	}
	if skip {
		return 0, 0, nil, nil
	}

	var committedSeq, committedDelSeq uint64
	var committedInfo os.FileInfo
	_, _, committedScopeEpoch, _, err := m.store.saveWithCoordCommitGateRetractDelivery(snap, retractDeliveryID, func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, os.FileInfo, error)) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if hasExpectedCoord {
			if curDeleteSeq != expectedCoordDelSeq {
				return ErrSessionReplaced
			}
			if curCommitSeq != expectedCoordCommitSeq {
				return ErrSessionVersionConflict
			}
		}
		skip, vErr := validateLocked()
		if vErr != nil {
			return vErr
		}
		if skip {
			return errSkipStaleRev
		}
		if preCommitCheckLocked != nil {
			if checkErr := preCommitCheckLocked(); checkErr != nil {
				return checkErr
			}
		}
		seq, info, cErr := commit()
		if cErr != nil {
			return cErr
		}
		committedSeq = seq
		committedDelSeq = curDeleteSeq
		committedInfo = info
		if m.lastSavedRev == nil {
			m.lastSavedRev = make(map[string]uint64)
		}
		if m.lastSavedEpoch == nil {
			m.lastSavedEpoch = make(map[string]uint64)
		}
		if m.lastSavedFileSeq == nil {
			m.lastSavedFileSeq = make(map[string]uint64)
		}
		if m.lastSavedCoordDelSeq == nil {
			m.lastSavedCoordDelSeq = make(map[string]uint64)
		}
		if expectedEpoch > m.lastSavedEpoch[sessionID] {
			m.lastSavedEpoch[sessionID] = expectedEpoch
			m.lastSavedRev[sessionID] = rev
		} else if expectedEpoch == m.lastSavedEpoch[sessionID] && rev >= m.lastSavedRev[sessionID] {
			m.lastSavedRev[sessionID] = rev
		}
		m.lastSavedFileSeq[sessionID] = seq
		m.lastSavedCoordDelSeq[sessionID] = curDeleteSeq
		updateRT := expectedRT
		if updateRT == nil {
			updateRT = m.sessions[sessionID]
		}
		if updateRT != nil && m.sessions[sessionID] == updateRT &&
			(expectedRT == nil || updateRT.sessionEpoch.Load() == expectedEpoch) && snapKey != "" {
			updateRT.coordPathKey = snapKey
			updateRT.coordCommitSeq = seq
			updateRT.coordDelSeq = curDeleteSeq
			updateRT.hasCoordBase = true
			if updateRT.Running &&
				updateRT.turnSuffixStart >= 0 &&
				updateRT.activeTurnUserMsgID != "" &&
				updateRT.activeTurnOrigAsstMsgID != "" &&
				len(snap.Messages) >= updateRT.turnSuffixStart+2 &&
				snap.Messages[updateRT.turnSuffixStart].ID == updateRT.activeTurnUserMsgID &&
				snap.Messages[updateRT.turnSuffixStart+1].ID == updateRT.activeTurnOrigAsstMsgID {
				updateRT.selfCommittedTurnEpoch = updateRT.turnEpoch
				updateRT.selfCommittedBatchSeq = updateRT.turnBatchSeq
				updateRT.selfCommittedTurnSuffix = cloneMessages(snap.Messages[updateRT.turnSuffixStart:])
				updateRT.hasSelfCommittedSettings = true
				updateRT.selfCommittedSettings = captureSelfCommittedSettings(snap)
			}
			if updateRT.Session != nil {
				updateRT.Session.hasLoadedCoord = true
				updateRT.Session.loadedCoordPath = snapKey
				updateRT.Session.loadedCommitSeq = seq
				updateRT.Session.loadedDeleteSeq = curDeleteSeq
			}
		}
		if onCommitLocked != nil {
			onCommitLocked()
		}
		return nil
	})
	if errors.Is(err, errSkipStaleRev) {
		return 0, 0, nil, nil
	}
	if err == nil && committedScopeEpoch > 0 {
		m.mu.Lock()
		updateRT := expectedRT
		if updateRT == nil {
			updateRT = m.sessions[sessionID]
		}
		if !m.closed && updateRT != nil && m.sessions[sessionID] == updateRT &&
			(expectedRT == nil || updateRT.sessionEpoch.Load() == expectedEpoch) {
			if committedScopeEpoch > updateRT.localScopeEpoch {
				updateRT.localScopeEpoch = committedScopeEpoch
			}
			if updateRT.Session != nil && committedScopeEpoch > updateRT.Session.ScopeEpoch {
				updateRT.Session.ScopeEpoch = committedScopeEpoch
			}
		}
		m.mu.Unlock()
	}
	return committedSeq, committedDelSeq, committedInfo, err
}

func (m *Manager) mergeMetadataSave(
	workspaceRoot, sessionID string,
	expectedRT *SessionRuntime,
	expectedEpoch, expectedDelEpoch uint64,
	origCoordPathKey string,
	origCoordDelSeq uint64,
	apply func(*Session),
) error {
	if m == nil || m.store == nil || apply == nil {
		return nil
	}
	for attempt := 0; attempt < 5; attempt++ {
		diskSess, loadErr := m.store.Load(workspaceRoot, sessionID)
		if loadErr != nil {
			if errors.Is(loadErr, os.ErrNotExist) {
				return ErrSessionReplaced
			}
			return loadErr
		}
		if diskSess == nil || diskSess.ID != sessionID {
			return ErrSessionVersionConflict
		}
		if origCoordPathKey != "" && diskSess.loadedCoordPath == origCoordPathKey && diskSess.loadedDeleteSeq != origCoordDelSeq {
			return ErrSessionReplaced
		}
		origDiskReceipts := slices.Clone(diskSess.AcceptedDeliveryIDs)
		merged := cloneSession(diskSess)
		apply(&merged)
		// Defense-in-depth: metadata merges MUST NEVER retract any accepted delivery receipt.
		for _, did := range origDiskReceipts {
			if id := strings.TrimSpace(did); id != "" && !slices.Contains(merged.AcceptedDeliveryIDs, id) {
				merged.AcceptedDeliveryIDs = append(merged.AcceptedDeliveryIDs, id)
			}
		}

		var retryErr error
		func() {
			m.saveMu.Lock()
			defer m.saveMu.Unlock()

			_, _, _, retryErr = m.store.SaveWithCoordCommitGate(&merged, func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, os.FileInfo, error)) error {
				m.mu.Lock()
				defer m.mu.Unlock()
				if m.closed || m.sessionDeleteEpoch[sessionID] != expectedDelEpoch {
					return ErrSessionReplaced
				}
				if expectedRT != nil && (m.sessions[sessionID] != expectedRT || expectedRT.sessionEpoch.Load() != expectedEpoch) {
					return ErrSessionReplaced
				}
				if curDeleteSeq != diskSess.loadedDeleteSeq {
					return ErrSessionReplaced
				}
				if origCoordPathKey != "" && diskSess.loadedCoordPath == origCoordPathKey && curDeleteSeq != origCoordDelSeq {
					return ErrSessionReplaced
				}
				if curCommitSeq != diskSess.loadedCommitSeq {
					return ErrSessionVersionConflict
				}
				newSeq, _, cErr := commit()
				if cErr != nil {
					return cErr
				}
				if m.lastSavedRev == nil {
					m.lastSavedRev = make(map[string]uint64)
				}
				if m.lastSavedEpoch == nil {
					m.lastSavedEpoch = make(map[string]uint64)
				}
				if m.lastSavedFileSeq == nil {
					m.lastSavedFileSeq = make(map[string]uint64)
				}
				if m.lastSavedCoordDelSeq == nil {
					m.lastSavedCoordDelSeq = make(map[string]uint64)
				}
				m.lastSavedFileSeq[sessionID] = newSeq
				m.lastSavedCoordDelSeq[sessionID] = curDeleteSeq
				updateRT := expectedRT
				if updateRT == nil {
					updateRT = m.sessions[sessionID]
				}
				if updateRT != nil && m.sessions[sessionID] == updateRT &&
					(expectedRT == nil || updateRT.sessionEpoch.Load() == expectedEpoch) {
					if !updateRT.Running {
						updateRT.storeRev++
						if expectedEpoch > m.lastSavedEpoch[sessionID] {
							m.lastSavedEpoch[sessionID] = expectedEpoch
							m.lastSavedRev[sessionID] = updateRT.storeRev
						} else if expectedEpoch == m.lastSavedEpoch[sessionID] && updateRT.storeRev >= m.lastSavedRev[sessionID] {
							m.lastSavedRev[sessionID] = updateRT.storeRev
						}
						updateRT.coordPathKey = diskSess.loadedCoordPath
						updateRT.coordCommitSeq = newSeq
						updateRT.coordDelSeq = curDeleteSeq
						updateRT.hasCoordBase = true
						if updateRT.Session != nil {
							synced := cloneSession(&merged)
							synced.hasLoadedCoord = true
							synced.loadedCoordPath = diskSess.loadedCoordPath
							synced.loadedCommitSeq = newSeq
							synced.loadedDeleteSeq = curDeleteSeq
							if !sessionsMessagesEqual(updateRT.Session.Messages, synced.Messages) {
								updateRT.msgRev++
							}
							syncSessionFieldsExceptIDLocked(updateRT.Session, &synced)
							if synced.ScopeEpoch > updateRT.localScopeEpoch {
								updateRT.localScopeEpoch = synced.ScopeEpoch
							}
						}
					} else if updateRT.Session != nil {
						// Active turn: apply ONLY this call's metadata delta and union
						// accepted receipts in memory. NEVER advance rt.coordCommitSeq or
						// rt.Session.loadedCommitSeq here because rt.Session has NOT
						// absorbed non-metadata disk changes (e.g. another window's new
						// messages, TargetID, or ForceReadOnly). Keeping the base pinned
						// forces the turn's final save through mergeTurnCompletionOnDisk.
						// If diskSess's execution settings/bindings still matched THIS
						// Manager's last known state before apply, record the resulting
						// merged settings as self-committed for this turn batch so a
						// subsequent benign cross-window metadata edit (e.g. pin/rename)
						// still merges cleanly while independent external policy changes
						// continue to fail closed.
						if updateRT.turnEpoch > 0 && updateRT.hasTurnStartSettings {
							prevKnown := updateRT.turnStartSettings
							if updateRT.hasSelfCommittedSettings &&
								updateRT.selfCommittedTurnEpoch == updateRT.turnEpoch &&
								updateRT.selfCommittedBatchSeq == updateRT.turnBatchSeq {
								prevKnown = updateRT.selfCommittedSettings
							}
							if sessionSettingsCompatibleWithDisk(prevKnown, diskSess) {
								updated := captureSelfCommittedSettings(&merged)
								// mergeMetadataSave only handles metadata-only edits (which never
								// alter CLISessionID); preserve prevKnown's CLI/context tracking
								// whenever THIS edit did not bump ContextEpoch so a foreign
								// window clearing CLISessionID or resetting usage on disk is never
								// mistaken for a local update during turn completion merge.
								updated.cliSessionID = prevKnown.cliSessionID
								updated.cliSessionEpoch = prevKnown.cliSessionEpoch
								if merged.ContextEpoch == diskSess.ContextEpoch {
									updated.contextEpoch = prevKnown.contextEpoch
									updated.contextUsed = prevKnown.contextUsed
									updated.contextWindow = prevKnown.contextWindow
								}
								updateRT.selfCommittedTurnEpoch = updateRT.turnEpoch
								updateRT.selfCommittedBatchSeq = updateRT.turnBatchSeq
								updateRT.hasSelfCommittedSettings = true
								updateRT.selfCommittedSettings = updated
							}
						}
						apply(updateRT.Session)
						if updateRT.Session.ScopeEpoch > updateRT.localScopeEpoch {
							updateRT.localScopeEpoch = updateRT.Session.ScopeEpoch
						}
						if merged.ScopeEpoch > updateRT.localScopeEpoch {
							updateRT.localScopeEpoch = merged.ScopeEpoch
						}
						for _, did := range merged.AcceptedDeliveryIDs {
							if id := strings.TrimSpace(did); id != "" && !slices.Contains(updateRT.Session.AcceptedDeliveryIDs, id) {
								updateRT.Session.AcceptedDeliveryIDs = append(updateRT.Session.AcceptedDeliveryIDs, id)
							}
						}
					}
				}
				return nil
			})
		}()
		if errors.Is(retryErr, ErrSessionVersionConflict) {
			continue
		}
		return retryErr
	}
	return ErrSessionVersionConflict
}

// messageBlocksEqual compares ONLY persisted (JSON-serialized) fields of
// ContentBlock and ToolCallBlock, ignoring json:"-" runtime-only fields
// (StartedAt, LiveOutput, BlockedCommand) so in-memory snapshots remain equal
// to round-tripped disk records.
func messageBlocksEqual(a, b []ContentBlock) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ab, bb := a[i], b[i]
		if ab.Type != bb.Type || ab.Text != bb.Text || ab.Duration != bb.Duration {
			return false
		}
		if (ab.Tool == nil) != (bb.Tool == nil) {
			return false
		}
		if ab.Tool != nil {
			at, bt := ab.Tool, bb.Tool
			if at.ID != bt.ID || at.Name != bt.Name || at.ToolKind != bt.ToolKind ||
				at.DisplayVerb != bt.DisplayVerb || at.Target != bt.Target ||
				at.InputJSON != bt.InputJSON || at.Output != bt.Output ||
				at.ReadOnly != bt.ReadOnly || at.Running != bt.Running ||
				at.IsError != bt.IsError || at.Outcome != bt.Outcome ||
				at.FilePath != bt.FilePath || at.AddedLines != bt.AddedLines ||
				at.DeletedLines != bt.DeletedLines || at.DurationMs != bt.DurationMs ||
				at.BackgroundStatus != bt.BackgroundStatus {
				return false
			}
		}
	}
	return true
}

func subagentRunsEqual(a, b []SubagentRun) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Title != b[i].Title || a[i].Kind != b[i].Kind ||
			a[i].Status != b[i].Status || a[i].Detail != b[i].Detail || a[i].Result != b[i].Result {
			return false
		}
	}
	return true
}

func planProposalEqual(a, b *PlanProposal, ignoreStatus bool) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	if a.Title != b.Title || a.Summary != b.Summary || a.Content != b.Content ||
		a.FilePath != b.FilePath || a.Source != b.Source || !slices.Equal(a.Steps, b.Steps) {
		return false
	}
	if !ignoreStatus && a.Status != b.Status {
		return false
	}
	return true
}

func scheduleProposalEqual(a, b *ScheduleProposal) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return *a == *b
}

// messageEqual compares ONLY persisted (JSON-serialized) fields of Message,
// ignoring json:"-" runtime-only fields (BackgroundTasks, ContentBlock.StartedAt,
// ToolCallBlock.LiveOutput, ToolCallBlock.BlockedCommand, SubagentRun.replacesID).
func messageEqual(a, b Message, allowPlanStatusDrift bool) bool {
	if a.ID != b.ID || a.Role != b.Role || a.Text != b.Text || a.Error != b.Error ||
		a.Done != b.Done || a.CheckpointID != b.CheckpointID ||
		a.RecoveryReason != b.RecoveryReason || a.PlanIntro != b.PlanIntro ||
		!a.CreatedAt.Equal(b.CreatedAt) ||
		!slices.Equal(a.PlanSteps, b.PlanSteps) ||
		!slices.Equal(a.Attachments, b.Attachments) ||
		!subagentRunsEqual(a.Subagents, b.Subagents) ||
		!messageBlocksEqual(a.Blocks, b.Blocks) ||
		!planProposalEqual(a.PlanProposal, b.PlanProposal, allowPlanStatusDrift) ||
		!scheduleProposalEqual(a.ScheduleProposal, b.ScheduleProposal) {
		return false
	}
	return true
}

func sessionsMessagesEqual(a, b []Message) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !messageEqual(a[i], b[i], false) {
			return false
		}
	}
	return true
}

func priorMessagesCompatibleForTurnMerge(base, disk []Message, prefixLen int) bool {
	if prefixLen < 0 || len(base) < prefixLen || len(disk) < prefixLen {
		return false
	}
	for i := 0; i < prefixLen; i++ {
		if !messageEqual(base[i], disk[i], true) {
			return false
		}
	}
	return true
}

// mergeTurnCompletionOnDisk safely merges a finished turn's assistant completion
// delta onto the latest persisted session record when ONLY benign display
// metadata (e.g. Title, Pinned, Model/Effort), prior PlanProposal review
// status updates, or additional delivery receipts changed concurrently on disk
// while the turn was running.
//
// Refuses to overwrite disk (returning ErrSessionVersionConflict) whenever
// execution policy, target/workspace/worktree bindings, or prior message
// content/attachments diverged on disk, and returns ErrSessionReplaced if the
// session was deleted.
func (m *Manager) mergeTurnCompletionOnDisk(
	workspaceRoot, sessionID string,
	expectedRT *SessionRuntime,
	expectedSess *Session,
	expectedEpoch, expectedDelEpoch, expectedTurnEpoch, expectedBatchSeq uint64,
	turnCoordPathKey string,
	turnCoordDelSeq uint64,
	turnBaseline *Session,
	turnUserMsgID, turnAsstMsgID string,
	finalSnap *Session,
	allowWhileRunning bool,
) error {
	if m == nil || m.store == nil || turnBaseline == nil || finalSnap == nil {
		return ErrSessionVersionConflict
	}
	baseLen := len(turnBaseline.Messages)
	if baseLen < 2 || turnUserMsgID == "" || turnAsstMsgID == "" {
		return ErrSessionVersionConflict
	}
	suffixStart := baseLen - 2
	if turnBaseline.Messages[suffixStart].ID != turnUserMsgID ||
		turnBaseline.Messages[suffixStart+1].ID != turnAsstMsgID {
		return ErrSessionVersionConflict
	}
	if len(finalSnap.Messages) < baseLen ||
		finalSnap.Messages[suffixStart].ID != turnUserMsgID ||
		finalSnap.Messages[suffixStart+1].ID != turnAsstMsgID {
		return ErrSessionVersionConflict
	}

	for attempt := 0; attempt < 5; attempt++ {
		diskLatest, loadErr := m.store.Load(workspaceRoot, sessionID)
		if loadErr != nil {
			if errors.Is(loadErr, os.ErrNotExist) {
				return ErrSessionReplaced
			}
			return loadErr
		}
		if diskLatest == nil || diskLatest.ID != sessionID {
			return ErrSessionVersionConflict
		}
		if turnCoordPathKey != "" && diskLatest.loadedCoordPath == turnCoordPathKey && diskLatest.loadedDeleteSeq != turnCoordDelSeq {
			return ErrSessionReplaced
		}
		// Inspect THIS Manager's latest self-committed suffix AND execution
		// settings for this exact (sessionEpoch, turnEpoch, turnBatchSeq).
		// When THIS local window committed settings changes (Mode, Approval,
		// ScopeRoot, FollowActiveFile, BackendID, etc.) during streaming,
		// diskLatest MUST match those self-committed settings (not stale Turn 0
		// baseline); independent external policy edits still fail closed with
		// ErrSessionVersionConflict.
		var selfCommittedSuffix []Message
		var hasSelfSettings bool
		var selfSettings selfCommittedSessionSettings
		m.mu.RLock()
		if expectedRT != nil &&
			m.sessions[sessionID] == expectedRT &&
			(expectedSess == nil || expectedRT.Session == expectedSess) &&
			expectedRT.sessionEpoch.Load() == expectedEpoch &&
			expectedRT.turnEpoch == expectedTurnEpoch &&
			expectedRT.turnBatchSeq == expectedBatchSeq &&
			expectedRT.selfCommittedTurnEpoch == expectedTurnEpoch &&
			expectedRT.selfCommittedBatchSeq == expectedBatchSeq {
			if expectedRT.turnSuffixStart == suffixStart &&
				len(expectedRT.selfCommittedTurnSuffix) >= 2 &&
				expectedRT.selfCommittedTurnSuffix[0].ID == turnUserMsgID &&
				expectedRT.selfCommittedTurnSuffix[1].ID == turnAsstMsgID {
				selfCommittedSuffix = cloneMessages(expectedRT.selfCommittedTurnSuffix)
			}
			if expectedRT.hasSelfCommittedSettings {
				hasSelfSettings = true
				selfSettings = expectedRT.selfCommittedSettings
			}
		}
		m.mu.RUnlock()
		var bindingCompatible bool
		if hasSelfSettings {
			bindingCompatible = sessionSettingsCompatibleWithDisk(selfSettings, diskLatest)
		} else {
			bindingCompatible = sessionBindingCompatibleForDeliveryMerge(turnBaseline, diskLatest, "", nil)
		}
		if !bindingCompatible {
			return ErrSessionVersionConflict
		}
		if len(diskLatest.Messages) < baseLen ||
			len(diskLatest.Messages) > len(finalSnap.Messages) ||
			diskLatest.Messages[suffixStart].ID != turnUserMsgID ||
			diskLatest.Messages[suffixStart+1].ID != turnAsstMsgID {
			return ErrSessionVersionConflict
		}
		if !priorMessagesCompatibleForTurnMerge(turnBaseline.Messages, diskLatest.Messages, suffixStart) {
			return ErrSessionVersionConflict
		}
		// Ensure the current turn's suffix on disk was not tampered with
		// independently while this turn ran. Accept EITHER the original
		// turn-start suffix OR the exact current-turn suffix (including any
		// multi-segment DrainSteer/EventUserInjected bubbles, attachments, or
		// local /help notes) that THIS Manager itself committed during this
		// exact (sessionEpoch, turnEpoch, turnBatchSeq). External edits to any
		// persisted field (including text, attachments, Done, or CreatedAt)
		// still fail closed with ErrSessionVersionConflict.
		diskSuffix := diskLatest.Messages[suffixStart:]
		suffixMatchesBaseline := sessionsMessagesEqual(turnBaseline.Messages[suffixStart:], diskSuffix)
		suffixMatchesSelfCommitted := len(selfCommittedSuffix) > 0 && sessionsMessagesEqual(selfCommittedSuffix, diskSuffix)
		if !suffixMatchesBaseline && !suffixMatchesSelfCommitted {
			return ErrSessionVersionConflict
		}

		merged := cloneSession(diskLatest)
		tail := cloneMessages(finalSnap.Messages[suffixStart:])
		merged.Messages = append(cloneMessages(diskLatest.Messages[:suffixStart]), tail...)
		merged.PlanSteps = slices.Clone(finalSnap.PlanSteps)
		merged.PlanIntro = finalSnap.PlanIntro
		expectedCLI := strings.TrimSpace(turnBaseline.CLISessionID)
		expectedCLIEpoch := turnBaseline.CLISessionEpoch
		expectedContextEpoch := turnBaseline.ContextEpoch
		expectedSelfContextUsed := turnBaseline.ContextUsed
		expectedSelfContextWindow := turnBaseline.ContextWindow
		if hasSelfSettings {
			expectedCLI = strings.TrimSpace(selfSettings.cliSessionID)
			expectedCLIEpoch = selfSettings.cliSessionEpoch
			expectedContextEpoch = selfSettings.contextEpoch
			expectedSelfContextUsed = selfSettings.contextUsed
			expectedSelfContextWindow = selfSettings.contextWindow
		}
		sameBackendAsTurnStart := diskLatest.BackendID == turnBaseline.BackendID && diskLatest.BackendKind == turnBaseline.BackendKind
		cliUnchangedOnDisk := strings.TrimSpace(diskLatest.CLISessionID) == expectedCLI &&
			(expectedCLI == "" || diskLatest.CLISessionEpoch == expectedCLIEpoch)
		externalContextReset := diskLatest.ContextEpoch > expectedContextEpoch ||
			diskLatest.ContextEpoch > turnBaseline.ContextEpoch ||
			!cliUnchangedOnDisk ||
			((expectedSelfContextUsed > 0 || turnBaseline.ContextUsed > 0) && diskLatest.ContextUsed == 0) ||
			((expectedSelfContextWindow > 0 || turnBaseline.ContextWindow > 0) && diskLatest.ContextWindow == 0)
		if sameBackendAsTurnStart && !externalContextReset &&
			finalSnap.BackendID == diskLatest.BackendID && finalSnap.Continuation().ValidFor(diskLatest.ContextEpoch) {
			merged.CLISessionID = finalSnap.CLISessionID
			merged.CLISessionEpoch = finalSnap.CLISessionEpoch
		}
		merged.InputTokens = finalSnap.InputTokens
		merged.OutputTokens = finalSnap.OutputTokens
		if sameBackendAsTurnStart && !externalContextReset && diskLatest.Model == turnBaseline.Model {
			merged.ContextUsed = finalSnap.ContextUsed
			merged.ContextWindow = finalSnap.ContextWindow
			merged.WindowEstimated = finalSnap.WindowEstimated
		}
		merged.CostUSD = finalSnap.CostUSD
		if finalSnap.UpdatedAt.After(merged.UpdatedAt) {
			merged.UpdatedAt = finalSnap.UpdatedAt
		}
		for _, did := range finalSnap.AcceptedDeliveryIDs {
			if id := strings.TrimSpace(did); id != "" && !slices.Contains(merged.AcceptedDeliveryIDs, id) {
				merged.AcceptedDeliveryIDs = append(merged.AcceptedDeliveryIDs, id)
			}
		}

		var retryErr error
		func() {
			m.saveMu.Lock()
			defer m.saveMu.Unlock()

			_, _, _, retryErr = m.store.SaveWithCoordCommitGate(&merged, func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, os.FileInfo, error)) error {
				m.mu.Lock()
				defer m.mu.Unlock()
				if m.closed || m.sessionDeleteEpoch[sessionID] != expectedDelEpoch {
					return ErrSessionReplaced
				}
				if expectedRT != nil && (m.sessions[sessionID] != expectedRT || (expectedSess != nil && expectedRT.Session != expectedSess) || expectedRT.sessionEpoch.Load() != expectedEpoch) {
					return ErrSessionReplaced
				}
				if curDeleteSeq != diskLatest.loadedDeleteSeq {
					return ErrSessionReplaced
				}
				if turnCoordPathKey != "" && diskLatest.loadedCoordPath == turnCoordPathKey && curDeleteSeq != turnCoordDelSeq {
					return ErrSessionReplaced
				}
				if curCommitSeq != diskLatest.loadedCommitSeq {
					return ErrSessionVersionConflict
				}
				newSeq, _, cErr := commit()
				if cErr != nil {
					return cErr
				}
				if m.lastSavedRev == nil {
					m.lastSavedRev = make(map[string]uint64)
				}
				if m.lastSavedEpoch == nil {
					m.lastSavedEpoch = make(map[string]uint64)
				}
				if m.lastSavedFileSeq == nil {
					m.lastSavedFileSeq = make(map[string]uint64)
				}
				if m.lastSavedCoordDelSeq == nil {
					m.lastSavedCoordDelSeq = make(map[string]uint64)
				}
				m.lastSavedFileSeq[sessionID] = newSeq
				m.lastSavedCoordDelSeq[sessionID] = curDeleteSeq
				updateRT := expectedRT
				if updateRT == nil {
					updateRT = m.sessions[sessionID]
				}
				if updateRT != nil && m.sessions[sessionID] == updateRT &&
					(expectedRT == nil || updateRT.sessionEpoch.Load() == expectedEpoch) &&
					(!updateRT.Running || updateRT.draining || allowWhileRunning) && updateRT.turnEpoch == expectedTurnEpoch {
					updateRT.storeRev++
					if expectedEpoch > m.lastSavedEpoch[sessionID] {
						m.lastSavedEpoch[sessionID] = expectedEpoch
						m.lastSavedRev[sessionID] = updateRT.storeRev
					} else if expectedEpoch == m.lastSavedEpoch[sessionID] && updateRT.storeRev >= m.lastSavedRev[sessionID] {
						m.lastSavedRev[sessionID] = updateRT.storeRev
					}
					updateRT.coordPathKey = diskLatest.loadedCoordPath
					updateRT.coordCommitSeq = newSeq
					updateRT.coordDelSeq = curDeleteSeq
					updateRT.hasCoordBase = true
					if updateRT.Session != nil {
						// Sync the FULL merged transcript (including prior
						// PlanProposal status updates, attachments, etc.) along
						// with metadata so advancing coordCommitSeq never leaves
						// runtime memory stale relative to disk.
						updateRT.Session.Messages = cloneMessages(merged.Messages)
						updateRT.msgRev++
						updateRT.Session.PlanSteps = slices.Clone(merged.PlanSteps)
						updateRT.Session.PlanIntro = merged.PlanIntro
						updateRT.Session.copyContinuationFromAuthoritative(&merged)
						updateRT.Session.InputTokens = merged.InputTokens
						updateRT.Session.OutputTokens = merged.OutputTokens
						updateRT.Session.ContextUsed = merged.ContextUsed
						updateRT.Session.ContextWindow = merged.ContextWindow
						updateRT.Session.WindowEstimated = merged.WindowEstimated
						updateRT.Session.CostUSD = merged.CostUSD
						updateRT.Session.Title = merged.Title
						updateRT.Session.Pinned = merged.Pinned
						updateRT.Session.Mode = merged.Mode
						updateRT.Session.Approval = merged.Approval
						updateRT.Session.ForceReadOnly = merged.ForceReadOnly
						updateRT.Session.ScopeRoot = merged.ScopeRoot
						updateRT.Session.FollowActiveFile = merged.FollowActiveFile
						updateRT.Session.ScopeEpoch = merged.ScopeEpoch
						if merged.ScopeEpoch > updateRT.localScopeEpoch {
							updateRT.localScopeEpoch = merged.ScopeEpoch
						}
						updateRT.Session.BackendID = merged.BackendID
						updateRT.Session.BackendKind = merged.BackendKind
						updateRT.Session.Model = merged.Model
						updateRT.Session.Effort = merged.Effort
						updateRT.Session.ServiceTier = merged.ServiceTier
						updateRT.Session.UpdatedAt = merged.UpdatedAt
						updateRT.Session.AcceptedDeliveryIDs = slices.Clone(merged.AcceptedDeliveryIDs)
						updateRT.Session.hasLoadedCoord = true
						updateRT.Session.loadedCoordPath = diskLatest.loadedCoordPath
						updateRT.Session.loadedCommitSeq = newSeq
						updateRT.Session.loadedDeleteSeq = curDeleteSeq
					}
				}
				return nil
			})
		}()
		if errors.Is(retryErr, ErrSessionVersionConflict) {
			continue
		}
		return retryErr
	}
	return ErrSessionVersionConflict
}

func (m *Manager) deleteSessionFileOrderedEpoch(sessionID, workspaceRoot string, expectedRT *SessionRuntime, expectedEpoch uint64, rev uint64) error {
	var delEpoch uint64
	if m != nil {
		m.mu.RLock()
		delEpoch = m.sessionDeleteEpoch[sessionID]
		m.mu.RUnlock()
	}
	return m.deleteSessionFileOrderedEpochDel(sessionID, workspaceRoot, expectedRT, expectedEpoch, delEpoch, rev)
}

func (m *Manager) deleteSessionFileOrderedEpochDel(sessionID, workspaceRoot string, expectedRT *SessionRuntime, expectedEpoch, expectedDelEpoch, rev uint64) error {
	return m.deleteSessionFileOrderedEpochDelWithCheck(sessionID, workspaceRoot, expectedRT, expectedEpoch, expectedDelEpoch, rev, nil)
}

func (m *Manager) deleteSessionFileOrderedEpochDelWithCheck(sessionID, workspaceRoot string, expectedRT *SessionRuntime, expectedEpoch, expectedDelEpoch, rev uint64, preCommitCheckLocked func() error) error {
	if m == nil || m.store == nil || strings.TrimSpace(sessionID) == "" || isEmptyFSPath(workspaceRoot) {
		return nil
	}
	snapKey := m.store.fileCoordKey(workspaceRoot, sessionID)
	fallbackCoordCommitSeq, fallbackCoordDelSeq := m.store.FileCoordSnapshot(workspaceRoot, sessionID)

	m.saveMu.Lock()
	defer m.saveMu.Unlock()

	expectedCoordCommitSeq := fallbackCoordCommitSeq
	expectedCoordDelSeq := fallbackCoordDelSeq
	hasExpectedCoord := snapKey != ""
	m.mu.RLock()
	rtForCoord := expectedRT
	if rtForCoord == nil {
		rtForCoord = m.sessions[sessionID]
	}
	if rtForCoord != nil && rtForCoord.coordPathKey != "" && rtForCoord.coordPathKey == snapKey {
		expectedCoordCommitSeq = rtForCoord.coordCommitSeq
		expectedCoordDelSeq = rtForCoord.coordDelSeq
		hasExpectedCoord = true
	}
	m.mu.RUnlock()

	validateLocked := func() (skip bool, err error) {
		if m.closed {
			return false, ErrSessionReplaced
		}
		if m.sessionDeleteEpoch[sessionID] != expectedDelEpoch {
			return false, ErrSessionReplaced
		}
		if expectedRT != nil {
			if m.sessions[sessionID] != expectedRT || expectedRT.sessionEpoch.Load() != expectedEpoch {
				return false, ErrSessionReplaced
			}
		}
		if expectedEpoch > 0 && m.lastSavedEpoch[sessionID] > expectedEpoch {
			return false, ErrSessionReplaced
		}
		if expectedEpoch == m.lastSavedEpoch[sessionID] && rev > 0 && m.lastSavedRev[sessionID] > rev {
			return true, nil
		}
		return false, nil
	}

	m.mu.RLock()
	skip, err := validateLocked()
	if err == nil && !skip && preCommitCheckLocked != nil {
		err = preCommitCheckLocked()
	}
	m.mu.RUnlock()
	if err != nil {
		return err
	}
	if skip {
		return nil
	}

	// Draft rollback removes the transient draft file without incrementing
	// coord.deleteSeq so future retries on the same SessionRuntime remain valid.
	err = m.store.deleteWithCoordCommitGate(workspaceRoot, sessionID, false, func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, error)) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if hasExpectedCoord {
			if curDeleteSeq != expectedCoordDelSeq {
				return ErrSessionReplaced
			}
			if curCommitSeq != expectedCoordCommitSeq {
				return ErrSessionVersionConflict
			}
		}
		skip, vErr := validateLocked()
		if vErr != nil {
			return vErr
		}
		if skip {
			return errSkipStaleRev
		}
		if preCommitCheckLocked != nil {
			if checkErr := preCommitCheckLocked(); checkErr != nil {
				return checkErr
			}
		}
		seq, cErr := commit()
		if cErr != nil {
			return cErr
		}
		if m.lastSavedRev == nil {
			m.lastSavedRev = make(map[string]uint64)
		}
		if m.lastSavedEpoch == nil {
			m.lastSavedEpoch = make(map[string]uint64)
		}
		if m.lastSavedFileSeq == nil {
			m.lastSavedFileSeq = make(map[string]uint64)
		}
		if m.lastSavedCoordDelSeq == nil {
			m.lastSavedCoordDelSeq = make(map[string]uint64)
		}
		if expectedEpoch > m.lastSavedEpoch[sessionID] {
			m.lastSavedEpoch[sessionID] = expectedEpoch
			m.lastSavedRev[sessionID] = rev
		} else if expectedEpoch == m.lastSavedEpoch[sessionID] && rev >= m.lastSavedRev[sessionID] {
			m.lastSavedRev[sessionID] = rev
		}
		m.lastSavedFileSeq[sessionID] = seq
		m.lastSavedCoordDelSeq[sessionID] = curDeleteSeq
		updateRT := expectedRT
		if updateRT == nil {
			updateRT = m.sessions[sessionID]
		}
		if updateRT != nil && m.sessions[sessionID] == updateRT &&
			(expectedRT == nil || updateRT.sessionEpoch.Load() == expectedEpoch) && snapKey != "" {
			updateRT.coordPathKey = snapKey
			updateRT.coordCommitSeq = seq
			updateRT.coordDelSeq = curDeleteSeq
			updateRT.hasCoordBase = false
			if updateRT.Session != nil {
				updateRT.Session.hasLoadedCoord = true
				updateRT.Session.loadedCoordPath = snapKey
				updateRT.Session.loadedCommitSeq = seq
				updateRT.Session.loadedDeleteSeq = curDeleteSeq
			}
		}
		return nil
	})
	if errors.Is(err, errSkipStaleRev) {
		return nil
	}
	return err
}

// rollbackDetachedBatchOnDisk reverts an uncommitted turn batch written by
// (expectedEpoch, expectedDelEpoch, expectedRev, expectedCommitSeq, expectedCoordDelSeq)
// back to preSnap (or strips ONLY batchUserMsgID/batchAsstMsgID if a replacement
// copy-save persisted a new title while carrying our uncommitted batch messages).
//
// Safe even when m.closed is true, and strictly guarded by the process-wide
// sessionFileCoord + os.Stat so external saves from another Manager/Store or
// cross-window deletions are NEVER overwritten or resurrected.
func (m *Manager) rollbackDetachedBatchOnDisk(
	sessionID string,
	expectedEpoch, expectedDelEpoch, expectedRev, expectedCommitSeq, expectedCoordDelSeq uint64,
	expectedWrittenInfo os.FileInfo,
	batchUserMsgID, batchAsstMsgID, batchDeliveryID string,
	preSnap *Session,
) error {
	if m == nil || m.store == nil || preSnap == nil || strings.TrimSpace(sessionID) == "" || isEmptyFSPath(preSnap.WorkspaceRoot) || expectedCommitSeq == 0 {
		return nil
	}
	p := m.store.sessionFilePath(preSnap.WorkspaceRoot, sessionID)
	canonKey := sessionFileCoordKey(p)
	coord := sessionFileCoordFor(p)

	for attempt := 0; attempt < 3; attempt++ {
		var targetCommitSeq uint64
		var targetSnap Session
		var isExact bool
		var proceed bool

		if coord != nil {
			coord.mu.Lock()
		}
		m.mu.RLock()
		delEpochOK := m.sessionDeleteEpoch[sessionID] == expectedDelEpoch
		localExact := delEpochOK &&
			m.lastSavedEpoch[sessionID] == expectedEpoch &&
			m.lastSavedRev[sessionID] == expectedRev &&
			m.lastSavedFileSeq[sessionID] == expectedCommitSeq
		if curRT := m.sessions[sessionID]; curRT != nil && canonKey != "" &&
			curRT.coordPathKey == canonKey && curRT.hasCoordBase && curRT.coordCommitSeq > expectedCommitSeq {
			localExact = false
		}
		m.mu.RUnlock()

		var curCommitSeq, curDeleteSeq uint64
		if coord != nil {
			curCommitSeq = coord.commitSeq
			curDeleteSeq = coord.deleteSeq
		}
		if delEpochOK && curDeleteSeq == expectedCoordDelSeq {
			exact := localExact && curCommitSeq == expectedCommitSeq
			if exact && expectedWrittenInfo != nil {
				curInfo, statErr := statSessionFile(p)
				if statErr != nil || !sameSessionFileStat(expectedWrittenInfo, curInfo) {
					exact = false
				}
			}
			if exact && (batchUserMsgID != "" || batchAsstMsgID != "") {
				if raw, rErr := readSessionFile(p); rErr == nil {
					if diskSess, dErr := decodeStoredSession(raw); dErr != nil || diskSess == nil || diskSess.ID != sessionID ||
						!sessionContainsAnyMessageID(diskSess, batchUserMsgID, batchAsstMsgID) ||
						(diskSess.ForceReadOnly && !preSnap.ForceReadOnly) {
						exact = false
					}
				} else {
					exact = false
				}
			}
			if exact {
				targetCommitSeq = curCommitSeq
				targetSnap = cloneSession(preSnap)
				isExact = true
				proceed = true
			} else if batchUserMsgID != "" || batchAsstMsgID != "" {
				// Check whether disk holds a copy-save that still carries our
				// uncommitted batch messages (e.g. replacement renamed Title
				// and saved while holding a copy of this batch).
				if raw, rErr := readSessionFile(p); rErr == nil {
					if diskSess, dErr := decodeStoredSession(raw); dErr == nil && diskSess != nil && diskSess.ID == sessionID &&
						sessionContainsAnyMessageID(diskSess, batchUserMsgID, batchAsstMsgID) {
						cleaned := cloneSession(diskSess)
						stripMessageIDsFromSession(&cleaned, batchUserMsgID, batchAsstMsgID)
						if batchDeliveryID != "" {
							cleaned.AcceptedDeliveryIDs = slices.DeleteFunc(cleaned.AcceptedDeliveryIDs, func(id string) bool {
								return id == batchDeliveryID
							})
						}
						targetCommitSeq = curCommitSeq
						targetSnap = cleaned
						isExact = false
						proceed = true
					}
				}
			}
		}
		if coord != nil {
			coord.mu.Unlock()
		}
		if !proceed {
			return nil
		}

		commitAttempt := func() error {
			m.saveMu.Lock()
			defer m.saveMu.Unlock()

			if targetSnap.IsDraft() {
				polCopy := cloneSession(&targetSnap)
				return m.store.deleteDraftPreservingPolicyWithCoordCommitGate(preSnap.WorkspaceRoot, sessionID, &polCopy, func(curCommit, curDel uint64, commit func() (uint64, error)) error {
					m.mu.Lock()
					defer m.mu.Unlock()
					if m.sessionDeleteEpoch[sessionID] != expectedDelEpoch || curDel != expectedCoordDelSeq {
						return ErrSessionReplaced
					}
					if curCommit != targetCommitSeq {
						return errRollbackCASRetry
					}
					if isExact {
						if m.lastSavedEpoch[sessionID] != expectedEpoch || m.lastSavedRev[sessionID] != expectedRev || m.lastSavedFileSeq[sessionID] != expectedCommitSeq {
							return errRollbackCASRetry
						}
						if expectedWrittenInfo != nil {
							curInfo, statErr := statSessionFile(p)
							if statErr != nil || !sameSessionFileStat(expectedWrittenInfo, curInfo) {
								return errRollbackCASRetry
							}
						}
					}
					newSeq, cErr := commit()
					if cErr != nil {
						return cErr
					}
					if isExact {
						delete(m.lastSavedRev, sessionID)
						delete(m.lastSavedEpoch, sessionID)
						delete(m.lastSavedFileSeq, sessionID)
						delete(m.lastSavedCoordDelSeq, sessionID)
					}
					if curRT := m.sessions[sessionID]; curRT != nil && canonKey != "" &&
						curRT.coordPathKey == canonKey && curRT.coordDelSeq == curDel &&
						((!curRT.Running && curRT.coordCommitSeq == targetCommitSeq) ||
							(curRT.draining && curRT.sessionEpoch.Load() == expectedEpoch)) {
						curRT.coordCommitSeq = newSeq
						curRT.hasCoordBase = false
						if curRT.Session != nil {
							if curRT.draining && curRT.sessionEpoch.Load() == expectedEpoch && !isExact {
								synced := cloneSession(&targetSnap)
								synced.hasLoadedCoord = false
								synced.loadedCoordPath = canonKey
								synced.loadedCommitSeq = newSeq
								synced.loadedDeleteSeq = curDel
								if !sessionsMessagesEqual(curRT.Session.Messages, synced.Messages) {
									curRT.msgRev++
								}
								syncSessionFieldsExceptIDLocked(curRT.Session, &synced)
							} else {
								curRT.Session.loadedCoordPath = canonKey
								curRT.Session.loadedCommitSeq = newSeq
								curRT.Session.loadedDeleteSeq = curDel
								curRT.Session.hasLoadedCoord = false
							}
						}
					}
					return nil
				})
			}

			_, _, _, _, err := m.store.saveWithCoordCommitGateRetractDelivery(&targetSnap, batchDeliveryID, func(curCommit, curDel uint64, commit func() (uint64, os.FileInfo, error)) error {
				m.mu.Lock()
				defer m.mu.Unlock()
				if m.sessionDeleteEpoch[sessionID] != expectedDelEpoch || curDel != expectedCoordDelSeq {
					return ErrSessionReplaced
				}
				if curCommit != targetCommitSeq {
					return errRollbackCASRetry
				}
				if isExact {
					if m.lastSavedEpoch[sessionID] != expectedEpoch || m.lastSavedRev[sessionID] != expectedRev || m.lastSavedFileSeq[sessionID] != expectedCommitSeq {
						return errRollbackCASRetry
					}
					if expectedWrittenInfo != nil {
						curInfo, statErr := statSessionFile(p)
						if statErr != nil || !sameSessionFileStat(expectedWrittenInfo, curInfo) {
							return errRollbackCASRetry
						}
					}
				}
				newSeq, _, cErr := commit()
				if cErr != nil {
					return cErr
				}
				if isExact {
					m.lastSavedRev[sessionID] = expectedRev + 1
					m.lastSavedFileSeq[sessionID] = newSeq
					m.lastSavedCoordDelSeq[sessionID] = curDel
				}
				if curRT := m.sessions[sessionID]; curRT != nil && canonKey != "" &&
					curRT.coordPathKey == canonKey && curRT.coordDelSeq == curDel &&
					((!curRT.Running && curRT.coordCommitSeq == targetCommitSeq) ||
						(curRT.draining && curRT.sessionEpoch.Load() == expectedEpoch)) {
					curRT.coordCommitSeq = newSeq
					curRT.hasCoordBase = true
					if curRT.Session != nil {
						if curRT.draining && curRT.sessionEpoch.Load() == expectedEpoch && !isExact {
							synced := cloneSession(&targetSnap)
							synced.hasLoadedCoord = true
							synced.loadedCoordPath = canonKey
							synced.loadedCommitSeq = newSeq
							synced.loadedDeleteSeq = curDel
							if !sessionsMessagesEqual(curRT.Session.Messages, synced.Messages) {
								curRT.msgRev++
							}
							syncSessionFieldsExceptIDLocked(curRT.Session, &synced)
						} else {
							curRT.Session.hasLoadedCoord = true
							curRT.Session.loadedCoordPath = canonKey
							curRT.Session.loadedCommitSeq = newSeq
							curRT.Session.loadedDeleteSeq = curDel
						}
					}
				}
				return nil
			})
			return err
		}

		err := commitAttempt()
		if errors.Is(err, errRollbackCASRetry) {
			continue
		}
		if errors.Is(err, ErrSessionReplaced) {
			return nil
		}
		return err
	}
	return nil
}

// compensateRebindOnDisk performs unified version-checked disk rollback for
// BOTH same-session and replaced-session Step-6 worktree rebind failures:
//
//   - If the session was deleted (local delete epoch or process-wide
//     coord.deleteSeq advanced, or file removed): never resurrects; returns nil.
//   - If disk still holds our exact Step-6 commit (matching coord.commitSeq,
//     coord.deleteSeq, and os.Stat): atomically restores sameSessionSnap (when
//     the original session pointer is still attached) or preSnap.
//   - If disk moved ahead (another window or concurrent save committed): reads
//     the latest file under coord.mu:
//   - If unreadable/corrupt or partial ownership ambiguity: leaves disk
//     untouched and returns ErrSessionVersionConflict.
//   - If the latest record carries our uncommitted binding: strips ONLY
//     the 7 binding fields (preserving concurrent Title, Messages, and
//     AcceptedDeliveryIDs) and CAS-commits.
//   - Otherwise (disk already holds original or another binding): leaves
//     disk completely untouched and returns nil.
func (m *Manager) compensateRebindOnDisk(
	sessionID string,
	origRT *SessionRuntime,
	origSessEpoch, expectedDelEpoch, expectedCommitSeq, expectedCoordDelSeq uint64,
	expectedWrittenInfo os.FileInfo,
	preSnap *Session,
	sameSessionSnap *Session,
	bindingChanged bool,
	newInstanceID, prevInstanceID string,
	carriesUncommitted func(*Session) bool,
	revertBinding func(*Session),
) error {
	if m == nil || m.store == nil || preSnap == nil || strings.TrimSpace(sessionID) == "" || isEmptyFSPath(preSnap.WorkspaceRoot) || expectedCommitSeq == 0 {
		return nil
	}
	p := m.store.sessionFilePath(preSnap.WorkspaceRoot, sessionID)
	canonKey := sessionFileCoordKey(p)
	coord := sessionFileCoordFor(p)

	for attempt := 0; attempt < 5; attempt++ {
		var targetCommitSeq uint64
		var targetSnap Session
		var isExact bool
		var proceed bool
		var readConflictErr error

		if coord != nil {
			coord.mu.Lock()
		}
		m.mu.RLock()
		delEpochOK := m.sessionDeleteEpoch[sessionID] == expectedDelEpoch
		m.mu.RUnlock()

		var curCommitSeq, curDeleteSeq uint64
		if coord != nil {
			curCommitSeq = coord.commitSeq
			curDeleteSeq = coord.deleteSeq
		}
		if delEpochOK && curDeleteSeq == expectedCoordDelSeq {
			exact := curCommitSeq == expectedCommitSeq
			if exact && expectedWrittenInfo != nil {
				curInfo, statErr := statSessionFile(p)
				if statErr != nil || !sameSessionFileStat(expectedWrittenInfo, curInfo) {
					exact = false
				}
			}
			if exact {
				targetCommitSeq = curCommitSeq
				if sameSessionSnap != nil {
					targetSnap = cloneSession(sameSessionSnap)
				} else {
					targetSnap = cloneSession(preSnap)
				}
				isExact = true
				proceed = true
			} else {
				raw, rErr := readSessionFile(p)
				switch {
				case errors.Is(rErr, os.ErrNotExist):
					// Deleted externally; never resurrect.
				case rErr != nil:
					readConflictErr = fmt.Errorf("%w: unable to read newer session during rebind rollback: %v", ErrSessionVersionConflict, rErr)
				default:
					diskSess, dErr := decodeStoredSession(raw)
					if dErr != nil || diskSess == nil || diskSess.ID != sessionID {
						readConflictErr = fmt.Errorf("%w: unable to verify ownership of newer session during rebind rollback", ErrSessionVersionConflict)
					} else if bindingChanged && carriesUncommitted != nil && revertBinding != nil && carriesUncommitted(diskSess) {
						cleaned := cloneSession(diskSess)
						revertBinding(&cleaned)
						targetCommitSeq = curCommitSeq
						targetSnap = cleaned
						isExact = false
						proceed = true
					} else if bindingChanged && newInstanceID != "" && newInstanceID != prevInstanceID &&
						strings.TrimSpace(diskSess.BoundWorktreeInstanceID) == newInstanceID {
						readConflictErr = fmt.Errorf("%w: cannot prove rebind ownership on newer session commit", ErrSessionVersionConflict)
					}
					// Otherwise disk does not carry our uncommitted rebind
					// (e.g., another window saved from original binding): keep disk read-only.
				}
			}
		}
		if coord != nil {
			coord.mu.Unlock()
		}
		if readConflictErr != nil {
			return readConflictErr
		}
		if !proceed {
			return nil
		}

		commitAttempt := func() error {
			m.saveMu.Lock()
			defer m.saveMu.Unlock()

			if targetSnap.IsDraft() {
				return m.store.deleteWithCoordCommitGate(preSnap.WorkspaceRoot, sessionID, false, func(curCommit, curDel uint64, commit func() (uint64, error)) error {
					m.mu.Lock()
					defer m.mu.Unlock()
					if m.sessionDeleteEpoch[sessionID] != expectedDelEpoch || curDel != expectedCoordDelSeq {
						return ErrSessionReplaced
					}
					if curCommit != targetCommitSeq {
						return errRollbackCASRetry
					}
					if isExact && expectedWrittenInfo != nil {
						curInfo, statErr := statSessionFile(p)
						if statErr != nil || !sameSessionFileStat(expectedWrittenInfo, curInfo) {
							return errRollbackCASRetry
						}
					}
					newSeq, cErr := commit()
					if cErr != nil {
						return cErr
					}
					if isExact && sameSessionSnap != nil && origRT != nil &&
						m.sessions[sessionID] == origRT && origRT.sessionEpoch.Load() == origSessEpoch && canonKey != "" {
						origRT.coordPathKey = canonKey
						origRT.coordCommitSeq = newSeq
						origRT.coordDelSeq = curDel
						origRT.hasCoordBase = false
						if origRT.Session != nil {
							origRT.Session.loadedCoordPath = canonKey
							origRT.Session.loadedCommitSeq = newSeq
							origRT.Session.loadedDeleteSeq = curDel
						}
					}
					return nil
				})
			}

			_, _, _, err := m.store.SaveWithCoordCommitGate(&targetSnap, func(curCommit, curDel uint64, commit func() (uint64, os.FileInfo, error)) error {
				m.mu.Lock()
				defer m.mu.Unlock()
				if m.sessionDeleteEpoch[sessionID] != expectedDelEpoch || curDel != expectedCoordDelSeq {
					return ErrSessionReplaced
				}
				if curCommit != targetCommitSeq {
					return errRollbackCASRetry
				}
				if isExact && expectedWrittenInfo != nil {
					curInfo, statErr := statSessionFile(p)
					if statErr != nil || !sameSessionFileStat(expectedWrittenInfo, curInfo) {
						return errRollbackCASRetry
					}
				}
				newSeq, _, cErr := commit()
				if cErr != nil {
					return cErr
				}
				if isExact {
					m.lastSavedFileSeq[sessionID] = newSeq
					m.lastSavedCoordDelSeq[sessionID] = curDel
					if sameSessionSnap != nil && origRT != nil &&
						m.sessions[sessionID] == origRT && origRT.sessionEpoch.Load() == origSessEpoch && canonKey != "" {
						origRT.coordPathKey = canonKey
						origRT.coordCommitSeq = newSeq
						origRT.coordDelSeq = curDel
						origRT.hasCoordBase = true
						if origRT.Session != nil {
							origRT.Session.hasLoadedCoord = true
							origRT.Session.loadedCoordPath = canonKey
							origRT.Session.loadedCommitSeq = newSeq
							origRT.Session.loadedDeleteSeq = curDel
						}
					}
				} else if curRT := m.sessions[sessionID]; curRT != nil && canonKey != "" &&
					curRT.coordPathKey == canonKey && curRT.coordDelSeq == curDel &&
					curRT.coordCommitSeq == targetCommitSeq && !curRT.Running {
					curRT.coordCommitSeq = newSeq
					curRT.hasCoordBase = true
					if curRT.Session != nil {
						curRT.Session.hasLoadedCoord = true
						curRT.Session.loadedCoordPath = canonKey
						curRT.Session.loadedCommitSeq = newSeq
						curRT.Session.loadedDeleteSeq = curDel
					}
				}
				return nil
			})
			return err
		}

		err := commitAttempt()
		if errors.Is(err, errRollbackCASRetry) {
			continue
		}
		if errors.Is(err, ErrSessionReplaced) {
			return nil
		}
		return err
	}
	return ErrSessionVersionConflict
}

// TurnStartAdmission describes the frozen capability and execution scope of a
// turn evaluated after initial persistence and Manager notification, right
// before entering backend.RunTurn.
type TurnStartAdmission struct {
	SessionID        string
	Mode             AgentMode
	Approval         ApprovalPolicy
	Writable         bool // true when the frozen TurnRequest can perform writes
	Workdir          string
	PrimaryRoot      string
	ScopeRoot        string
	TurnIter         int
	FromAsyncDequeue bool
	DeliveryID       string
}

func turnRequestWritable(req TurnRequest) bool {
	if req.DisableTools || req.schedulePermission == ScheduleReadOnly {
		return false
	}
	if req.Mode == ModeAsk || req.Mode == ModePlan || req.Approval == ApprovalReadOnly {
		return false
	}
	return true
}

// SetBeforeTurnStartHook registers an optional per-turn admission gate
// evaluated outside m.mu after initial persistence and Manager notification
// and immediately before backend.RunTurn on every turn (initial, inline
// follow-up, async follow-up, and delivery turns). Any non-nil error aborts
// the turn before backend entry and rolls back the uncommitted batch.
func (m *Manager) SetBeforeTurnStartHook(fn func(TurnStartAdmission) error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.beforeTurnStartHook = fn
	m.mu.Unlock()
}

func (m *Manager) checkBeforeTurnStart(adm TurnStartAdmission) error {
	if m == nil || strings.TrimSpace(adm.SessionID) == "" {
		return nil
	}
	m.mu.RLock()
	fn := m.beforeTurnStartHook
	m.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(adm)
}

// SetBeforeToolWriteHook registers an optional runtime write-authorization hook
// evaluated outside m.mu immediately before any non-read-only direct tool
// requests approval or mutates workspace files/state.
func (m *Manager) SetBeforeToolWriteHook(fn func(sessionID, toolName string, resolvedPaths []string) error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.beforeToolWriteHook = fn
	m.mu.Unlock()
}

func (m *Manager) checkBeforeToolWrite(sessionID, toolName string, resolvedPaths []string) error {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	fn := m.beforeToolWriteHook
	m.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(sessionID, toolName, resolvedPaths)
}

// SetSelectedFolder supplies a fallback for follow-file conversations
// when the user has explicitly switched to a project with no file to open.
func (m *Manager) SetSelectedFolder(dir string) {
	m.mu.Lock()
	m.selectedFolder = dir
	m.mu.Unlock()
}

// SetBeforeDequeueHook registers an optional per-session eligibility gate
// evaluated outside m.mu before any queued follow-up prompt or mid-turn steer
// message is popped and dispatched. When fn returns a non-nil error, queued
// prompts are isolated into PendingReconfirmEntries instead of running.
func (m *Manager) SetBeforeDequeueHook(fn func(sessionID string) error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.beforeDequeueHook = fn
	m.mu.Unlock()
}

// SetOnAsyncPreBackendCancelHook registers an optional single-fire callback
// invoked strictly outside m.mu after an ordinary asynchronous SendPrompt
// (not SendPromptWait, SendDeliveryIfIdle*, or async follow-up dequeue) is
// canceled before entering backend.RunTurn and its uncommitted turn batch has
// been rolled back from memory and disk. The UI can use this callback to
// restore the canceled prompt and attachments into the composer/draft once
// without duplicating managed Live recovery.
func (m *Manager) SetOnAsyncPreBackendCancelHook(fn func(sessionID, prompt string, attachments []ContextAttachment, err error)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onAsyncPreBackendCancelHook = fn
	m.mu.Unlock()
}

// SetOnAsyncPreBackendCancelItemsHook registers a structured single-fire
// callback invoked strictly outside Manager.mu when an unsent async prompt
// batch (initial turn or aborted steered follow-up) is canceled before
// transport handoff, delivering every QueuedItem with its frozen Origin & Seq.
func (m *Manager) SetOnAsyncPreBackendCancelItemsHook(fn func(sessionID string, items []QueuedItem, err error)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onAsyncPreBackendCancelItemsHook = fn
	m.mu.Unlock()
}

// SetOnDeliveryOutcomeHook registers a callback invoked strictly outside
// Manager.mu once per admitted delegation delivery turn after its final
// transport outcome (Delivered, GuaranteedUnsent, or Unknown) and any
// AcceptedDeliveryIDs compensation have settled.
func (m *Manager) SetOnDeliveryOutcomeHook(fn func(DeliveryAttempt)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onDeliveryOutcomeHook = fn
	m.mu.Unlock()
}

func (m *Manager) checkBeforeDequeue(sessionID string) error {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	m.mu.RLock()
	fn := m.beforeDequeueHook
	m.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(sessionID)
}

// Broker returns the Manager's independent built-in ApprovalBroker.
func (m *Manager) Broker() *ApprovalBroker { return m.broker }

// PendingApproval returns the currently blocked built-in tool approval for sessionID, if any.
func (m *Manager) PendingApproval(sessionID string) *PendingApproval {
	if m == nil || m.broker == nil {
		return nil
	}
	return m.broker.Pending(sessionID)
}

// AnyPendingApproval returns any pending built-in tool approval across sessions.
func (m *Manager) AnyPendingApproval() *PendingApproval {
	if m == nil || m.broker == nil {
		return nil
	}
	return m.broker.AnyPending()
}

// AllPendingApprovals returns all visible pending approvals across all sessions,
// including snoozed ones, sorted by RequestedAt ascending.
func (m *Manager) AllPendingApprovals() []PendingApproval {
	if m == nil || m.broker == nil {
		return nil
	}
	return m.broker.AllPending()
}

// ResolveApproval delivers a user Allow/Deny decision to the Sticky Approval Card for sessionID.
func (m *Manager) ResolveApproval(sessionID string, dec ApprovalDecision) bool {
	if m == nil || m.broker == nil {
		return false
	}
	return m.ResolveApprovalRequest(m.PendingApproval(sessionID), dec)
}

// CommandApprovalPaused checks the current local + cross-window policy
// independently of the immutable target captured when a provider asked for
// permission.
func (m *Manager) CommandApprovalPaused(sessionID string) bool {
	if m == nil {
		return true
	}
	eff, ok := m.LatestEffectivePolicy(sessionID)
	if !ok || eff.Deleted {
		return true
	}
	return eff.ForceReadOnly || eff.Mode == ModeAsk || eff.Mode == ModePlan || eff.Approval == ApprovalReadOnly
}

// ResolveApprovalRequest answers only the request the user actually saw.
func (m *Manager) ResolveApprovalRequest(req *PendingApproval, dec ApprovalDecision) bool {
	if m == nil || req == nil || dec != DecisionDeny && req.Command != nil && m.CommandApprovalPaused(req.SessionID) {
		return false
	}
	return m.broker.ResolveRequest(req.SessionID, req.ID, dec)
}

// PendingQuestion returns the active interactive question waiting on user input for sessionID.
func (m *Manager) PendingQuestion(sessionID string) *PendingQuestion {
	if m == nil || m.broker == nil {
		return nil
	}
	return m.broker.PendingQuestion(sessionID)
}

// AnyPendingQuestion returns the oldest non-snoozed pending question across all sessions.
func (m *Manager) AnyPendingQuestion() *PendingQuestion {
	if m == nil || m.broker == nil {
		return nil
	}
	return m.broker.AnyPendingQuestion()
}

// AllPendingQuestions returns all pending questions across all sessions,
// including snoozed ones, sorted by RequestedAt ascending.
func (m *Manager) AllPendingQuestions() []PendingQuestion {
	if m == nil || m.broker == nil {
		return nil
	}
	return m.broker.AllPendingQuestions()
}

// ResolveQuestion delivers the user's answer to an interactive AskUserQuestion card.
func (m *Manager) ResolveQuestion(sessionID, answer string) bool {
	if m == nil || m.broker == nil {
		return false
	}
	return m.broker.ResolveQuestion(sessionID, answer)
}

// ResolveQuestionRequest resolves only the pending question matching requestID.
func (m *Manager) ResolveQuestionRequest(sessionID, requestID, answer string) bool {
	if m == nil || m.broker == nil {
		return false
	}
	return m.broker.ResolveQuestionRequest(sessionID, requestID, answer)
}

// SnoozeApproval snoozes a visible pending approval until the specified time
// (or indefinitely if until is zero) without hiding it from AllPendingApprovals.
func (m *Manager) SnoozeApproval(sessionID, requestID string, until time.Time) bool {
	if m == nil || m.broker == nil {
		return false
	}
	return m.broker.SnoozeApproval(sessionID, requestID, until)
}

// SnoozeQuestion snoozes a pending question until the specified time
// (or indefinitely if until is zero) without hiding it from AllPendingQuestions.
func (m *Manager) SnoozeQuestion(sessionID, requestID string, until time.Time) bool {
	if m == nil || m.broker == nil {
		return false
	}
	return m.broker.SnoozeQuestion(sessionID, requestID, until)
}

// UnsnoozeSession clears active snooze state on all pending approvals and questions for sessionID.
func (m *Manager) UnsnoozeSession(sessionID string) int {
	if m == nil || m.broker == nil {
		return 0
	}
	return m.broker.UnsnoozeSession(sessionID)
}

// BlockingCount returns the total number of pending approvals and interactive
// questions blocking sessionID, including snoozed items.
func (m *Manager) BlockingCount(sessionID string) int {
	if m == nil || m.broker == nil {
		return 0
	}
	return m.broker.BlockingCount(sessionID)
}

// SuggestedPrompt returns the latest native CLI next-turn prompt suggestion for sessionID.
func (m *Manager) SuggestedPrompt(sessionID string) string {
	if m == nil || sessionID == "" {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	if rt == nil {
		return ""
	}
	return rt.SuggestedPrompt
}

// RegisterBackend registers or replaces a Backend by its ID.
func (m *Manager) RegisterBackend(b Backend) {
	if b == nil {
		return
	}
	m.mu.Lock()
	if m.backendGen == nil {
		m.backendGen = make(map[string]uint64)
	}
	prev, exists := m.backends[b.ID()]
	if !exists {
		m.backendOrder = append(m.backendOrder, b.ID())
	}
	replaced := exists && prev != b
	if replaced {
		m.backendGen[b.ID()]++
	}
	m.backends[b.ID()] = b
	var affected []string
	if replaced {
		for sid, rt := range m.sessions {
			if rt == nil {
				continue
			}
			if (rt.Session != nil && strings.TrimSpace(rt.Session.BackendID) == b.ID()) || strings.TrimSpace(rt.turnBackendID) == b.ID() {
				affected = append(affected, sid)
			}
		}
	}
	m.mu.Unlock()
	if m.broker != nil {
		for _, sid := range affected {
			m.broker.InvalidateSessionAuthority(sid)
		}
	}
}

// SetMCPGateway configures the live local HTTP MCP gateway URL and internal
// token shared with built-in Claude CLI and ACP sidebar backends.
func (m *Manager) SetMCPGateway(gatewayURL, internalToken string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.mcpGatewayURL = strings.TrimSpace(gatewayURL)
	m.mcpInternalToken = strings.TrimSpace(internalToken)
	for _, b := range m.backends {
		switch typed := b.(type) {
		case *ClaudeCLIBackend:
			typed.SetGateway(m.mcpGatewayURL, m.mcpInternalToken)
		case *ACPBackend:
			typed.SetGateway(m.mcpGatewayURL, m.mcpInternalToken)
		}
	}
	m.mu.Unlock()
}

// SyncBackends refreshes the registered backends from persisted AI settings:
// auto-discovered local CLIs (Claude Code + ACP CLIs) + OpenAI-compatible presets.
func (m *Manager) SyncBackends(cfg config.AIAgentSettings, godeBinPath string) {
	// Scheduled turns may discover providers while settings are edited in the UI.
	cfg.DisabledCLIs = maps.Clone(cfg.DisabledCLIs)
	cfg.BackendModels = maps.Clone(cfg.BackendModels)
	cfg.ClaudeAutoCompact = maps.Clone(cfg.ClaudeAutoCompact)
	cfg.Presets = slices.Clone(cfg.Presets)
	for i := range cfg.Presets {
		cfg.Presets[i].Headers = maps.Clone(cfg.Presets[i].Headers)
	}
	cfg.CustomACPs = slices.Clone(cfg.CustomACPs)
	for i := range cfg.CustomACPs {
		cfg.CustomACPs[i].Args = slices.Clone(cfg.CustomACPs[i].Args)
		cfg.CustomACPs[i].Env = maps.Clone(cfg.CustomACPs[i].Env)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if !cfg.GenerateFollowUps {
		for _, rt := range m.sessions {
			rt.cancelFollowUps()
		}
	}
	m.lastCfg = cfg
	m.lastGodeBin = godeBinPath
	m.hasCfg = true
	stale := m.rebuildBackendsLocked()
	m.mu.Unlock()
	for _, b := range stale {
		b.Close()
	}
	m.notify()
}

// SetDiscoveredACP updates the list of auto-discovered ACP CLIs (e.g. Antigravity,
// Cursor Agent, Codex ACP, OpenCode) and refreshes active backends without
// disrupting unchanged running ACP processes.
func (m *Manager) SetDiscoveredACP(list []DiscoveredACP) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	cp := make([]DiscoveredACP, len(list))
	for i, item := range list {
		item.Args = append([]string(nil), item.Args...)
		cp[i] = item
	}
	m.discoveredACP = cp
	stale := m.rebuildBackendsLocked()
	m.mu.Unlock()
	for _, b := range stale {
		b.Close()
	}
	m.notify()
}

// DiscoveredACP returns all auto-discovered and custom ACP CLI entries (both
// enabled and disabled) for rendering in Settings.
func (m *Manager) DiscoveredACP() []DiscoveredACP {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]DiscoveredACP, 0, len(m.discoveredACP))
	seen := make(map[string]bool, len(m.discoveredACP))
	for _, item := range m.discoveredACP {
		if m.hasCfg {
			item.Enabled = !m.lastCfg.DisabledCLIs[item.ID]
		}
		item.Args = append([]string(nil), item.Args...)
		seen[item.ID] = true
		out = append(out, item)
	}
	if m.hasCfg {
		for _, custom := range m.lastCfg.CustomACPs {
			cmdStr := strings.TrimSpace(custom.Command)
			if cmdStr == "" {
				continue
			}
			id := strings.TrimSpace(custom.ID)
			if id == "" {
				id = "acp:custom:" + sanitizeACPID(cmdStr)
			} else if !strings.HasPrefix(id, "acp:") {
				id = "acp:custom:" + sanitizeACPID(id)
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			name := strings.TrimSpace(custom.Name)
			if name == "" {
				name = prettyACPName(cmdStr)
			}
			out = append(out, DiscoveredACP{
				ID:      id,
				Name:    name,
				Binary:  cmdStr,
				Path:    cmdStr,
				Args:    append([]string(nil), custom.Args...),
				Env:     custom.Env,
				Source:  "custom",
				Enabled: !m.lastCfg.DisabledCLIs[id],
			})
		}
	}
	return out
}

func (m *Manager) rebuildBackendsLocked() []*ACPBackend {
	existingACP := make(map[string]*ACPBackend)
	for id, b := range m.backends {
		if ab, ok := b.(*ACPBackend); ok {
			existingACP[id] = ab
		}
	}

	next := make(map[string]Backend)
	var order []string
	add := func(b Backend) {
		if b == nil {
			return
		}
		if _, dup := next[b.ID()]; dup {
			return
		}
		next[b.ID()] = b
		order = append(order, b.ID())
	}

	if m.hasCfg {
		if !m.lastCfg.DisabledCLIs["claude_cli"] {
			if prev, ok := m.backends["claude_cli"].(*ClaudeCLIBackend); ok && prev != nil {
				prev.mu.Lock()
				prev.GodeBinaryPath = m.lastGodeBin
				prev.DefaultModel = m.lastCfg.BackendModels["claude_cli"]
				prev.mu.Unlock()
				prev.SetGateway(m.mcpGatewayURL, m.mcpInternalToken)
				add(prev)
			} else {
				add(&ClaudeCLIBackend{
					Broker:         m.broker,
					GodeBinaryPath: m.lastGodeBin,
					GatewayURL:     m.mcpGatewayURL,
					InternalToken:  m.mcpInternalToken,
					DefaultModel:   m.lastCfg.BackendModels["claude_cli"],
				})
			}
		}
	} else if claude, ok := m.backends["claude_cli"]; ok {
		add(claude)
	}

	// Register enabled discovered + custom ACP backends (reusing unchanged live instances).
	acpEntries := make([]DiscoveredACP, 0, len(m.discoveredACP)+len(m.lastCfg.CustomACPs))
	seenACP := make(map[string]bool)
	for _, item := range m.discoveredACP {
		if m.hasCfg {
			item.Enabled = !m.lastCfg.DisabledCLIs[item.ID]
		}
		if !item.Enabled || seenACP[item.ID] {
			continue
		}
		seenACP[item.ID] = true
		acpEntries = append(acpEntries, item)
	}
	if m.hasCfg {
		for _, custom := range m.lastCfg.CustomACPs {
			cmdStr := strings.TrimSpace(custom.Command)
			if cmdStr == "" {
				continue
			}
			id := strings.TrimSpace(custom.ID)
			if id == "" {
				id = "acp:custom:" + sanitizeACPID(cmdStr)
			} else if !strings.HasPrefix(id, "acp:") {
				id = "acp:custom:" + sanitizeACPID(id)
			}
			if seenACP[id] || m.lastCfg.DisabledCLIs[id] {
				continue
			}
			seenACP[id] = true
			name := strings.TrimSpace(custom.Name)
			if name == "" {
				name = prettyACPName(cmdStr)
			}
			acpEntries = append(acpEntries, DiscoveredACP{
				ID:      id,
				Name:    name,
				Binary:  cmdStr,
				Path:    cmdStr,
				Args:    append([]string(nil), custom.Args...),
				Env:     custom.Env,
				Source:  "custom",
				Enabled: true,
			})
		}
	}

	usedACP := make(map[string]bool)
	for _, entry := range acpEntries {
		if prev, ok := existingACP[entry.ID]; ok && sameACPSpec(prev.Info, entry) && prev.GodeBinaryPath == m.lastGodeBin {
			prev.SetGateway(m.mcpGatewayURL, m.mcpInternalToken)
			usedACP[entry.ID] = true
			add(prev)
			continue
		}
		add(&ACPBackend{
			Info:           entry,
			GodeBinaryPath: m.lastGodeBin,
			GatewayURL:     m.mcpGatewayURL,
			InternalToken:  m.mcpInternalToken,
			Broker:         m.broker,
		})
	}

	if m.hasCfg {
		for _, preset := range m.lastCfg.Presets {
			if strings.TrimSpace(preset.ID) == "" {
				continue
			}
			if preset.Protocol == "" || preset.Protocol == "openai" {
				add(&OpenAICompatBackend{
					Preset:  preset,
					Service: m.eng,
					Broker:  m.broker,
				})
			}
		}
	} else {
		// Preserve non-ACP custom/test backends when SyncBackends wasn't called.
		for _, id := range m.backendOrder {
			if b, ok := m.backends[id]; ok {
				if _, isACP := b.(*ACPBackend); !isACP {
					add(b)
				}
			}
		}
	}

	if m.backendGen == nil {
		m.backendGen = make(map[string]uint64)
	}
	for id, oldInst := range m.backends {
		if newInst, ok := next[id]; !ok || newInst != oldInst {
			m.backendGen[id]++
		}
	}
	m.backends = next
	m.backendOrder = order

	var stale []*ACPBackend
	for id, ab := range existingACP {
		if !usedACP[id] {
			stale = append(stale, ab)
		}
	}
	if len(m.mcpRuntime) > 0 {
		for sid, snap := range m.mcpRuntime {
			if snap == nil {
				continue
			}
			cur, ok := next[snap.BackendID]
			if !ok {
				delete(m.mcpRuntime, sid)
				continue
			}
			if prevACP, wasACP := existingACP[snap.BackendID]; wasACP && cur != prevACP {
				delete(m.mcpRuntime, sid)
			}
		}
	}
	return stale
}

func sameACPSpec(a, b DiscoveredACP) bool {
	if a.ID != b.ID || a.Name != b.Name || a.Path != b.Path || len(a.Args) != len(b.Args) || len(a.Env) != len(b.Env) {
		return false
	}
	for i := range a.Args {
		if a.Args[i] != b.Args[i] {
			return false
		}
	}
	for k, v := range a.Env {
		if b.Env[k] != v {
			return false
		}
	}
	return true
}

// IsClosed reports whether Close has been called on this Manager.
func (m *Manager) IsClosed() bool {
	if m == nil {
		return true
	}
	m.mu.RLock()
	closed := m.closed
	m.mu.RUnlock()
	return closed
}

// Close cancels any active turns, drains queued prompts, unblocks pending
// approvals/questions, and terminates persistent CLI/ACP subprocesses managed by m.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	m.lastCfg.GenerateFollowUps = false
	m.mcpRuntime = make(map[string]*MCPSessionSnapshot)
	m.orphanedReconfirm = nil
	m.orphanedReconfirmRev = nil
	var cancels []context.CancelFunc
	for _, rt := range m.sessions {
		rt.cancelFollowUps()
		_ = rt.claimQueuedAndSteerLocked()
		rt.staleEntries = nil
		rt.staleQueuedRev++
		rt.activeTurnScope = ScopeBinding{}
		rt.SuggestedPrompt = ""
		rt.Running = false
		rt.starting = false
		rt.draining = false
		rt.scheduled = false
		rt.isolated = false
		rt.activeWorkdir = ""
		rt.activeWritable = false
		rt.turnCtx = nil
		if rt.cancel != nil {
			cancels = append(cancels, rt.cancel)
			rt.cancel = nil
		}
	}
	for _, exec := range m.activeTurns {
		if exec != nil && exec.cancel != nil {
			cancels = append(cancels, exec.cancel)
		}
	}
	var acps []*ACPBackend
	var claudes []*ClaudeCLIBackend
	for _, b := range m.backends {
		switch typed := b.(type) {
		case *ACPBackend:
			acps = append(acps, typed)
		case *ClaudeCLIBackend:
			claudes = append(claudes, typed)
		}
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if m.broker != nil {
		m.broker.Close()
	}
	for _, ab := range acps {
		ab.Close()
	}
	for _, cb := range claudes {
		cb.Close()
	}
	m.turnWG.Wait()
	if m.store != nil {
		m.store.unregisterManager(m)
	}
}

// Backends returns all registered backends in stable display order.
func (m *Manager) Backends() []Backend {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Backend, 0, len(m.backendOrder))
	for _, id := range m.backendOrder {
		if b, ok := m.backends[id]; ok {
			out = append(out, b)
		}
	}
	return out
}

// Backend returns the registered Backend for id.
func (m *Manager) Backend(id string) Backend {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.backends[id]
}

// Store returns the underlying SessionStore.
func (m *Manager) Store() *SessionStore { return m.store }

// PutSession registers an existing or newly drafted Session in memory.
func (m *Manager) PutSession(s *Session) *SessionRuntime {
	if s == nil {
		return nil
	}
	// Read identity and provenance fields under m.mu.RLock() in case s is
	// already mounted in this Manager, then resolve the process-wide file
	// coordinator baseline outside m.mu to preserve global lock ordering
	// (coord.mu -> m.mu). Preserve loaded file provenance from disk Load /
	// Save / SessionSnapshot so re-mounting a stale snapshot after
	// DeleteSession or another window's commit NEVER resets its version or
	// delete generation to look like a newly created session.
	m.mu.RLock()
	store := m.store
	sID := s.ID
	sWSRoot := s.WorkspaceRoot
	sHasLoadedCoord := s.hasLoadedCoord
	sLoadedCoordPath := s.loadedCoordPath
	sLoadedCommitSeq := s.loadedCommitSeq
	sLoadedDeleteSeq := s.loadedDeleteSeq
	existingRT := m.sessions[sID]
	alreadySameMounted := existingRT != nil && existingRT.Session == s && existingRT.coordPathKey != ""
	var sClone Session
	var hasClone bool
	if !alreadySameMounted && store != nil && !isEmptyFSPath(sWSRoot) && strings.TrimSpace(sID) != "" {
		sClone = cloneSession(s)
		hasClone = true
	}
	m.mu.RUnlock()

	var coordCommitSeq, coordDelSeq uint64
	var hasCoordBase bool
	var coordPathKey string
	var hasExplicitOrPtrProvenance bool
	if !alreadySameMounted && store != nil && !isEmptyFSPath(sWSRoot) && strings.TrimSpace(sID) != "" {
		coordPathKey = store.fileCoordKey(sWSRoot, sID)
		if sHasLoadedCoord && sLoadedCoordPath != "" && coordPathKey != "" && sLoadedCoordPath == coordPathKey {
			coordCommitSeq = sLoadedCommitSeq
			coordDelSeq = sLoadedDeleteSeq
			hasCoordBase = true
			hasExplicitOrPtrProvenance = true
		} else if ptrCommit, ptrDel, found := store.lookupPointerProvenance(sWSRoot, sID, s); found {
			coordCommitSeq = ptrCommit
			coordDelSeq = ptrDel
			hasCoordBase = true
			hasExplicitOrPtrProvenance = true
		} else if hasClone {
			coordPathKey, coordCommitSeq, coordDelSeq, hasCoordBase = store.resolveAttachCoordBaseline(sWSRoot, sID, s, &sClone)
		}
	}
	var oldCancels []context.CancelFunc
	var resolveBrokerID string
	m.mu.Lock()
	s.attachLegacyPlan()
	if rt, ok := m.sessions[s.ID]; ok {
		if rt.Session != nil && (rt.Session.BackendID != s.BackendID || cleanPathForCompare(rt.Session.WorkspaceRoot) != cleanPathForCompare(s.WorkspaceRoot)) {
			delete(m.mcpRuntime, s.ID)
		}
		rt.cancelFollowUps()
		if rt.Session != s {
			oldWS := ""
			if rt.Session != nil {
				oldWS = rt.Session.WorkspaceRoot
			}
			sameWorkspace := sameCanonicalOrEmptyDir(oldWS, s.WorkspaceRoot) &&
				(rt.coordPathKey == "" || coordPathKey == "" || rt.coordPathKey == coordPathKey)
			sameDeleteSeq := !rt.hasCoordBase || !hasCoordBase || rt.coordDelSeq == coordDelSeq
			if sameWorkspace && sameDeleteSeq {
				// Preserve queued follow-up prompts with their immutable
				// original OriginKey BEFORE bumping sessionEpoch.
				m.isolateQueuedForReconfirmLocked(s.ID, rt)
			} else {
				_ = rt.claimQueuedAndSteerLocked()
				rt.staleEntries = nil
				if !sameDeleteSeq {
					m.sessionDeleteEpoch[s.ID]++
				}
			}
			newEpoch := m.allocSessionEpochLocked()
			rt.sessionEpoch.Store(newEpoch)
			rt.turnEpoch++
			rt.storeRev = 0
			rt.msgRev++
			if sameWorkspace && sameDeleteSeq {
				m.migrateStaleEntriesOnRemountLocked(s.ID, rt, newEpoch)
			} else {
				rt.staleQueuedRev++
			}
			if rt.Running && rt.cancel != nil {
				oldCancels = append(oldCancels, rt.cancel)
				resolveBrokerID = s.ID
			}
			for _, exec := range m.activeTurns {
				if exec != nil && exec.sessionID == s.ID {
					resolveBrokerID = s.ID
					if exec.cancel != nil {
						oldCancels = append(oldCancels, exec.cancel)
					}
				}
			}
			rt.Running = false
			rt.starting = false
			rt.draining = false
			rt.scheduled = false
			rt.isolated = false
			rt.activeWorkdir = ""
			rt.activeWritable = false
			rt.contextChanged = false
			rt.turnBackendID = ""
			rt.turnRoot = ""
			rt.activeTurnEngine = nil
			rt.activeTurnScope = ScopeBinding{}
			rt.turnCtx = nil
			rt.cancel = nil
			rt.exitCh = nil
			rt.thinkStart = time.Time{}
			rt.SuggestedPrompt = ""
			rt.clearTurnSuffixTrackingLocked()
			if hasExplicitOrPtrProvenance || rt.coordPathKey == "" || rt.coordPathKey != coordPathKey {
				rt.coordCommitSeq = coordCommitSeq
				rt.coordDelSeq = coordDelSeq
				rt.hasCoordBase = hasCoordBase
				rt.coordPathKey = coordPathKey
			}
		} else if rt.coordPathKey == "" && coordPathKey != "" {
			rt.coordCommitSeq = coordCommitSeq
			rt.coordDelSeq = coordDelSeq
			rt.hasCoordBase = hasCoordBase
			rt.coordPathKey = coordPathKey
		} else {
			curEpoch := ensureSessionEpochLocked(rt)
			if len(m.orphanedReconfirm[s.ID]) > 0 {
				m.migrateStaleEntriesOnRemountLocked(s.ID, rt, curEpoch)
			}
		}
		rt.Session = s
		if s.ScopeEpoch > rt.localScopeEpoch {
			rt.localScopeEpoch = s.ScopeEpoch
		}
		m.mu.Unlock()
		for _, cancelFn := range oldCancels {
			cancelFn()
		}
		if resolveBrokerID != "" && m.broker != nil {
			m.broker.Resolve(resolveBrokerID, DecisionDeny)
			m.broker.ResolveQuestion(resolveBrokerID, "")
		}
		return rt
	}
	rt := &SessionRuntime{
		Session:         s,
		localScopeEpoch: s.ScopeEpoch,
		coordCommitSeq:  coordCommitSeq,
		coordDelSeq:     coordDelSeq,
		hasCoordBase:    hasCoordBase,
		coordPathKey:    coordPathKey,
	}
	newEpoch := m.allocSessionEpochLocked()
	rt.sessionEpoch.Store(newEpoch)
	if len(m.orphanedReconfirm[s.ID]) > 0 {
		rt.staleQueuedRev = m.orphanedReconfirmRev[s.ID]
		m.migrateStaleEntriesOnRemountLocked(s.ID, rt, newEpoch)
	}
	m.sessions[s.ID] = rt
	m.mu.Unlock()
	return rt
}

// InstanceSeq returns a unique monotonic sequence number identifying this
// Manager instance in process memory.
func (m *Manager) InstanceSeq() uint64 {
	if m == nil {
		return 0
	}
	return m.managerSeq
}

// SessionDeleteEpoch returns the local monotonic deletion generation counter
// for sessionID (incremented every time DeleteSession deletes sessionID).
func (m *Manager) SessionDeleteEpoch(sessionID string) uint64 {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessionDeleteEpoch[strings.TrimSpace(sessionID)]
}

// NotifyChanged invokes the Manager's onChange callback outside all locks.
func (m *Manager) NotifyChanged() {
	if m == nil {
		return
	}
	m.notify()
}

// ActiveTurnScopeBinding returns a deep-cloned snapshot of the frozen
// ScopeBinding admitted for sessionID's currently running turn (if any).
func (m *Manager) ActiveTurnScopeBinding(sessionID string) (ScopeBinding, bool) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return ScopeBinding{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[strings.TrimSpace(sessionID)]
	if rt == nil || !rt.Running || !rt.activeTurnScope.Captured {
		return ScopeBinding{}, false
	}
	return rt.activeTurnScope.Clone(), true
}

// SessionRemountBaseline atomically reads the current mounted runtime's
// continuity baseline (ownerEpoch, workspaceRoot, coordDelSeq, running, ok)
// under Manager.mu.RLock so callers can load a refreshed session from disk
// outside locks and pass the baseline into RemountSessionIfContinuous.
func (m *Manager) SessionRemountBaseline(sessionID string) (ownerEpoch uint64, workspaceRoot string, coordDelSeq uint64, running bool, ok bool) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return 0, "", 0, false, false
	}
	sid := strings.TrimSpace(sessionID)
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return 0, "", 0, false, false
	}
	rt := m.sessions[sid]
	if rt == nil || rt.Session == nil {
		return 0, "", 0, false, false
	}
	ep := rt.sessionEpoch.Load()
	if ep == 0 {
		ep = 1
	}
	return ep, rt.Session.WorkspaceRoot, rt.coordDelSeq, rt.Running || m.hasActiveTurnForSessionLocked(sid), true
}

// RemountSessionIfContinuous conditionally replaces sessionID's mounted
// *Session with refreshed ONLY when the logical session has remained
// continuous: still mounted at expectedOwnerEpoch, same workspace and file
// coordinator path, same local delete epoch, not deleted in the process-wide
// coordinator (deleteSeq == expectedDelSeq), and not running. On success it
// bumps sessionEpoch and turnEpoch (revoking stale tool authority and stale UI
// clicks), migrates existing pending re-confirmation entries to newOwnerEpoch
// while keeping every entry's immutable OriginKey intact, and increments
// staleQueuedRev.
//
// Lock ordering strictly follows sessionFileCoord.mu -> Manager.mu.
func (m *Manager) RemountSessionIfContinuous(
	sessionID string,
	expectedOwnerEpoch uint64,
	expectedWorkspace string,
	expectedDelSeq uint64,
	refreshed *Session,
) (newOwnerEpoch uint64, migrated bool, err error) {
	if m == nil {
		return 0, false, ErrManagerClosed
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" || refreshed == nil || strings.TrimSpace(refreshed.ID) != sid || expectedOwnerEpoch == 0 {
		return 0, false, ErrSessionReplaced
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return 0, false, ErrManagerClosed
	}
	store := m.store
	expectedLocalDelEpoch := m.sessionDeleteEpoch[sid]
	curRT := m.sessions[sid]
	if curRT == nil || curRT.Session == nil {
		m.mu.RUnlock()
		return 0, false, ErrSessionReplaced
	}
	curWS := curRT.Session.WorkspaceRoot
	if !isEmptyFSPath(expectedWorkspace) && !sameCanonicalOrEmptyDir(expectedWorkspace, curWS) {
		m.mu.RUnlock()
		return 0, false, ErrSessionReplaced
	}
	if !sameCanonicalOrEmptyDir(curWS, refreshed.WorkspaceRoot) {
		m.mu.RUnlock()
		return 0, false, ErrSessionReplaced
	}
	wsRoot := refreshed.WorkspaceRoot
	if isEmptyFSPath(wsRoot) {
		wsRoot = curWS
	}
	sHasLoadedCoord := refreshed.hasLoadedCoord
	sLoadedCoordPath := refreshed.loadedCoordPath
	sLoadedCommitSeq := refreshed.loadedCommitSeq
	sLoadedDeleteSeq := refreshed.loadedDeleteSeq
	m.mu.RUnlock()

	var coord *sessionFileCoord
	var coordPathKey string
	if store != nil && !isEmptyFSPath(wsRoot) {
		coordPath := store.resolveExistingOrPrimaryPath(wsRoot, sid)
		coordPathKey = sessionFileCoordKey(coordPath)
		coord = sessionFileCoordFor(coordPath)
		store.registerSessionCoord(sid, coord)
		if coord != nil {
			coord.mu.Lock()
			defer coord.mu.Unlock()
		}
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0, false, ErrManagerClosed
	}
	rt := m.sessions[sid]
	if rt == nil || rt.Session == nil {
		m.mu.Unlock()
		return 0, false, ErrSessionReplaced
	}
	if ensureSessionEpochLocked(rt) != expectedOwnerEpoch || m.sessionDeleteEpoch[sid] != expectedLocalDelEpoch {
		m.mu.Unlock()
		return 0, false, ErrSessionReplaced
	}
	if rt.Running || m.hasActiveTurnForSessionLocked(sid) {
		m.mu.Unlock()
		return 0, false, ErrSessionBusy
	}
	if !sameCanonicalOrEmptyDir(rt.Session.WorkspaceRoot, refreshed.WorkspaceRoot) ||
		(!isEmptyFSPath(expectedWorkspace) && !sameCanonicalOrEmptyDir(expectedWorkspace, rt.Session.WorkspaceRoot)) {
		m.mu.Unlock()
		return 0, false, ErrSessionReplaced
	}
	if rt.coordPathKey != "" && coordPathKey != "" && rt.coordPathKey != coordPathKey {
		m.mu.Unlock()
		return 0, false, ErrSessionReplaced
	}
	if coord != nil {
		if coord.policy.Initialized && coord.policy.Deleted {
			m.mu.Unlock()
			return 0, false, ErrSessionReplaced
		}
		if coord.deleteSeq != expectedDelSeq {
			m.mu.Unlock()
			return 0, false, ErrSessionReplaced
		}
	}
	if rt.hasCoordBase && rt.coordDelSeq != expectedDelSeq {
		m.mu.Unlock()
		return 0, false, ErrSessionReplaced
	}
	if sHasLoadedCoord {
		if sLoadedCoordPath != "" && coordPathKey != "" && sLoadedCoordPath != coordPathKey {
			m.mu.Unlock()
			return 0, false, ErrSessionReplaced
		}
		if sLoadedDeleteSeq != expectedDelSeq {
			m.mu.Unlock()
			return 0, false, ErrSessionReplaced
		}
		if rt.hasCoordBase && sLoadedCommitSeq < rt.coordCommitSeq {
			m.mu.Unlock()
			return 0, false, ErrSessionVersionConflict
		}
	}

	refreshed.attachLegacyPlan()
	if rt.Session.BackendID != refreshed.BackendID || cleanPathForCompare(rt.Session.WorkspaceRoot) != cleanPathForCompare(refreshed.WorkspaceRoot) {
		delete(m.mcpRuntime, sid)
	}
	rt.cancelFollowUps()
	// Capture any queued follow-ups with their original OriginKey BEFORE
	// advancing sessionEpoch.
	m.isolateQueuedForReconfirmLocked(sid, rt)

	newOwnerEpoch = m.allocSessionEpochLocked()
	rt.sessionEpoch.Store(newOwnerEpoch)
	rt.turnEpoch++
	rt.storeRev = 0
	rt.msgRev++
	migrated = m.migrateStaleEntriesOnRemountLocked(sid, rt, newOwnerEpoch)

	rt.contextChanged = false
	rt.turnBackendID = ""
	rt.turnRoot = ""
	rt.activeTurnEngine = nil
	rt.activeTurnScope = ScopeBinding{}
	rt.thinkStart = time.Time{}
	rt.SuggestedPrompt = ""
	rt.clearTurnSuffixTrackingLocked()
	if sHasLoadedCoord && sLoadedCoordPath != "" && (coordPathKey == "" || sLoadedCoordPath == coordPathKey) {
		rt.coordCommitSeq = sLoadedCommitSeq
		rt.coordDelSeq = sLoadedDeleteSeq
		rt.hasCoordBase = true
		rt.coordPathKey = sLoadedCoordPath
	} else if coord != nil {
		rt.coordCommitSeq = coord.commitSeq
		rt.coordDelSeq = coord.deleteSeq
		rt.hasCoordBase = true
		rt.coordPathKey = coordPathKey
	}
	rt.Session = refreshed
	if refreshed.ScopeEpoch > rt.localScopeEpoch {
		rt.localScopeEpoch = refreshed.ScopeEpoch
	}
	m.mu.Unlock()
	m.notify()
	return newOwnerEpoch, migrated, nil
}

// SessionTitle reads a live title without copying the conversation transcript.
func (m *Manager) SessionTitle(id string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if rt := m.sessions[id]; rt != nil && rt.Session != nil {
		return rt.Session.Title
	}
	return ""
}

// SessionEpoch returns the current monotonic mount epoch for sessionID
// (0 if sessionID is not currently mounted in this Manager). Replacing the
// mounted *Session pointer via PutSession increments this epoch so callers
// can detect concurrent reloads before dispatching asynchronous work.
func (m *Manager) SessionEpoch(sessionID string) uint64 {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		return 0
	}
	if ep := rt.sessionEpoch.Load(); ep != 0 {
		return ep
	}
	return 1
}

// GetRuntime returns the live runtime for sessionID (loading from disk if needed).
// Callers reading session state concurrently with active streaming must use
// SessionSnapshot or SnapshotSession instead of dereferencing rt.Session directly.
func (m *Manager) GetRuntime(workspaceRoot, sessionID string) *SessionRuntime {
	m.mu.RLock()
	if rt, ok := m.sessions[sessionID]; ok {
		m.mu.RUnlock()
		return rt
	}
	m.mu.RUnlock()
	if workspaceRoot != "" && sessionID != "" {
		if s, err := m.store.Load(workspaceRoot, sessionID); err == nil && s != nil {
			return m.PutSession(s)
		}
	}
	return nil
}

func (m *Manager) hasActiveTurnForSessionLocked(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	for _, exec := range m.activeTurns {
		if exec != nil && exec.sessionID == sessionID {
			return true
		}
	}
	return false
}

// detachedWriterLocked reports whether exec may still write files though its
// conversation was deleted or replaced.
func (m *Manager) detachedWriterLocked(exec *activeTurnExecution) bool {
	if exec == nil || exec.scheduled || !exec.writable {
		return false
	}
	rt := m.sessions[exec.sessionID]
	return rt == nil || !rt.Running || rt.turnEpoch != exec.turnEpoch
}

// DetachedWriterIn reports whether an agent whose conversation was deleted or
// replaced hasn't ended yet in dir. Until it has, which is notified, SendPrompt
// refuses new writable turns there with ErrSessionBusy.
func (m *Manager) DetachedWriterIn(dir string) bool {
	if m == nil {
		return false
	}
	var dirs []string
	m.mu.RLock()
	for _, exec := range m.activeTurns {
		if m.detachedWriterLocked(exec) {
			dirs = append(dirs, exec.workdir)
		}
	}
	m.mu.RUnlock()
	return slices.ContainsFunc(dirs, func(d string) bool { return d == "" || sameCanonicalWorkspaceDir(d, dir) })
}

// IsRunning reports whether sessionID currently has an active or draining turn running.
func (m *Manager) IsRunning(sessionID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if rt := m.sessions[sessionID]; rt != nil && rt.Running {
		return true
	}
	return m.hasActiveTurnForSessionLocked(sessionID)
}

// SessionExitChan returns a channel that closes only after every active or
// draining turn for sessionID has fully unwound (backend exited, isolated
// environment closed, and active execution occupancy released under m.mu).
// When no turn is active or draining for sessionID, an already-closed channel
// is returned.
func (m *Manager) SessionExitChan(sessionID string) <-chan struct{} {
	if m != nil && sessionID != "" {
		m.mu.RLock()
		var chans []<-chan struct{}
		seen := make(map[<-chan struct{}]bool)
		if rt := m.sessions[sessionID]; rt != nil && rt.exitCh != nil && (rt.Running || m.closed) {
			chans = append(chans, rt.exitCh)
			seen[rt.exitCh] = true
		}
		for _, exec := range m.activeTurns {
			if exec != nil && exec.sessionID == sessionID && exec.exitCh != nil && !seen[exec.exitCh] {
				chans = append(chans, exec.exitCh)
				seen[exec.exitCh] = true
			}
		}
		m.mu.RUnlock()
		if len(chans) == 1 {
			return chans[0]
		}
		if len(chans) > 1 {
			joined := make(chan struct{})
			go func() {
				for _, ch := range chans {
					<-ch
				}
				close(joined)
			}()
			return joined
		}
	}
	ch := make(chan struct{})
	close(ch)
	return ch
}

// IsRunningTask distinguishes a scheduler-owned transcript from a
// conversation which accepts queued user messages.
func (m *Manager) IsRunningTask(sessionID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	return rt != nil && rt.Running && rt.scheduled
}

// IsStopping reports whether sessionID has a running turn whose cancellation
// has already been requested and is currently draining to exit.
func (m *Manager) IsStopping(sessionID string) bool {
	if m == nil || sessionID == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	return rt != nil && rt.isCancelRequestedLocked()
}

// AnyRunning reports whether ANY session has an active or draining turn running in the background.
func (m *Manager) AnyRunning() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.anyRunningLocked()
}

func (m *Manager) anyRunningLocked() bool {
	if len(m.activeTurns) > 0 {
		return true
	}
	for _, rt := range m.sessions {
		if rt.Running {
			return true
		}
	}
	return false
}

// cancelIsolatingQueued stops the currently running turn in sessionID and
// moves any unconsumed queued follow-up prompts into PendingReconfirmEntries
// rather than discarding them (used when a blocking Wait caller's ctx is
// canceled without taking the queue into a UI composer).
func (m *Manager) cancelIsolatingQueued(sessionID string) {
	if m == nil || sessionID == "" {
		return
	}
	m.mu.Lock()
	rt := m.sessions[sessionID]
	var cancels []context.CancelFunc
	if rt != nil {
		rt.cancelFollowUps()
		if rt.Running {
			rt.cancelRequestedTurnEpoch = rt.turnEpoch
		}
		claimed := rt.claimQueuedAndSteerLocked()
		if !m.closed && len(claimed) > 0 {
			m.appendStaleItemsIdempotentLocked(sessionID, rt, claimed...)
		}
		rt.SuggestedPrompt = ""
		if rt.cancel != nil {
			cancels = append(cancels, rt.cancel)
		}
	}
	for _, exec := range m.activeTurns {
		if exec != nil && exec.sessionID == sessionID && exec.cancel != nil {
			cancels = append(cancels, exec.cancel)
		}
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if m.broker != nil {
		m.broker.Resolve(sessionID, DecisionDeny)
		m.broker.ResolveQuestion(sessionID, "")
	}
	m.notify()
}

// Cancel stops the currently running turn in sessionID cleanly (sending SIGTERM to CLI process group).
func (m *Manager) Cancel(sessionID string) {
	_ = m.CancelAndTakeQueued(sessionID)
}

// CancelAndTakeQueued stops the currently running turn in sessionID and returns
// any unconsumed queued follow-up prompts so the UI can restore them into the
// composer draft rather than discarding user input.
func (m *Manager) CancelAndTakeQueued(sessionID string) []QueuedPrompt {
	m.mu.Lock()
	rt := m.sessions[sessionID]
	var cancels []context.CancelFunc
	var taken []QueuedPrompt
	if rt != nil {
		rt.cancelFollowUps()
		if rt.Running {
			rt.cancelRequestedTurnEpoch = rt.turnEpoch
		}
		claimed := rt.claimQueuedAndSteerLocked()
		if len(claimed) > 0 {
			taken = queuedPromptsFromItems(claimed)
		}
		rt.SuggestedPrompt = ""
		if rt.cancel != nil {
			cancels = append(cancels, rt.cancel)
		}
	}
	for _, exec := range m.activeTurns {
		if exec != nil && exec.sessionID == sessionID && exec.cancel != nil {
			cancels = append(cancels, exec.cancel)
		}
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if m.broker != nil {
		m.broker.Resolve(sessionID, DecisionDeny)
		m.broker.ResolveQuestion(sessionID, "")
	}
	m.notify()
	return taken
}

// CancelAndTakeQueuedClassified stops the currently running turn in sessionID
// and partitions any unconsumed queued follow-up prompts against the session's
// current authoritative backend, live registered instance, model, and context
// epoch (including cross-window LatestEffectivePolicy). Compatible prompts are
// returned in eligible; mismatched, pre-switch, missing-at-queue, reinstalled,
// or model-changed prompts are automatically moved into PendingReconfirmEntries
// (preserving all attachments) and returned in quarantined.
// claimUnsentLocked atomically claims BOTH uncommitted rt.pendingSteer AND
// remaining rt.queuedItems, merges them sorted by ascending Seq, and classifies
// every item using its frozen Origin against current local + cross-window policy.
// Caller MUST hold m.mu.Lock().
func (m *Manager) claimUnsentLocked(
	rt *SessionRuntime,
	session *Session,
	qctx queueClassifyContext,
) (eligible []QueuedItem, quarantined []QueuedItem) {
	if rt == nil {
		return nil, nil
	}
	claimed := rt.claimQueuedAndSteerLocked()
	for _, it := range claimed {
		cp := it.clone()
		compat, _, _ := m.classifyQueuedItemLocked(rt, session, cp, qctx)
		if compat {
			eligible = append(eligible, cp)
		} else {
			sid := ""
			if session != nil {
				sid = session.ID
			}
			m.appendStaleItemsIdempotentLocked(sid, rt, cp)
			quarantined = append(quarantined, cp)
		}
	}
	return eligible, quarantined
}

// CancelAndTakeQueuedItemsClassified stops the currently running turn in
// sessionID, atomically claims BOTH uncommitted reserved steered follow-ups and
// remaining queued follow-ups merged in ascending Seq order, and partitions
// them using each item's frozen QueuedItemOrigin against the session's current
// authoritative route/model/instance/context epoch/scope/physical roots
// (including cross-window LatestEffectivePolicy). Incompatible or
// missing-origin items are quarantined into PendingReconfirmEntries (preserving
// all attachments) and returned in quarantined.
func (m *Manager) CancelAndTakeQueuedItemsClassified(sessionID string) (eligible []QueuedItem, quarantined []QueuedItem) {
	if m == nil || sessionID == "" {
		return nil, nil
	}
	qctx := m.prepareQueueClassifyContext(sessionID, nil)
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt != nil && rt.Session != nil && qctx.hasCurScope {
		curEpoch := rt.Session.ScopeEpoch
		if rt.localScopeEpoch > curEpoch {
			curEpoch = rt.localScopeEpoch
		}
		if qctx.hasPol && qctx.pol.Initialized && qctx.pol.ScopeEpoch > curEpoch {
			curEpoch = qctx.pol.ScopeEpoch
		}
		if rt.Session.ScopeRoot != qctx.curScope.ScopeRoot ||
			rt.Session.FollowActiveFile != qctx.curScope.FollowActiveFile ||
			curEpoch != qctx.curScope.ScopeEpoch {
			m.mu.Unlock()
			qctx = m.prepareQueueClassifyContext(sessionID, nil)
			m.mu.Lock()
			rt = m.sessions[sessionID]
		}
	}
	var cancels []context.CancelFunc
	if rt != nil {
		rt.cancelFollowUps()
		if rt.Running {
			rt.cancelRequestedTurnEpoch = rt.turnEpoch
		}
		eligible, quarantined = m.claimUnsentLocked(rt, rt.Session, qctx)
		rt.SuggestedPrompt = ""
		if rt.cancel != nil {
			cancels = append(cancels, rt.cancel)
		}
	}
	for _, exec := range m.activeTurns {
		if exec != nil && exec.sessionID == sessionID && exec.cancel != nil {
			cancels = append(cancels, exec.cancel)
		}
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if m.broker != nil {
		m.broker.Resolve(sessionID, DecisionDeny)
		m.broker.ResolveQuestion(sessionID, "")
	}
	m.notify()
	return eligible, quarantined
}

func (m *Manager) CancelAndTakeQueuedClassified(sessionID string) (eligible []QueuedPrompt, quarantined []QueuedPrompt) {
	eligItems, quarItems := m.CancelAndTakeQueuedItemsClassified(sessionID)
	return queuedPromptsFromItems(eligItems), queuedPromptsFromItems(quarItems)
}

// QueueFollowUp appends a follow-up prompt to be folded into the active
// conversation without interrupting the running turn.
func (m *Manager) QueueFollowUp(sessionID, prompt string, attachments ...ContextAttachment) bool {
	return m.QueueFollowUpForEpoch(sessionID, 0, prompt, attachments...)
}

func (m *Manager) captureQueuedOriginLocked(rt *SessionRuntime, explicitBackendID string, scope ScopeBinding) QueuedItemOrigin {
	if rt == nil || rt.Session == nil {
		return QueuedItemOrigin{
			Captured:             true,
			MissingAtQueue:       true,
			ContextEpochCaptured: true,
		}
	}
	s := rt.Session
	bid := strings.TrimSpace(explicitBackendID)
	if bid == "" {
		bid = strings.TrimSpace(s.BackendID)
	}
	inst := m.backends[bid]
	bkind := s.BackendKind
	if inst != nil {
		bkind = inst.Kind()
	}
	workdir := rawFSPath(s.BoundWorkdir)
	if workdir == "" {
		workdir = rawFSPath(s.WorkspaceRoot)
	}
	scopeEpoch := s.ScopeEpoch
	if rt.localScopeEpoch > scopeEpoch {
		scopeEpoch = rt.localScopeEpoch
	}
	clonedScope := scope.Clone()
	if clonedScope.Captured {
		clonedScope.ScopeEpoch = scopeEpoch
	}
	return QueuedItemOrigin{
		Captured:             true,
		SessionID:            s.ID,
		SessionEpoch:         ensureSessionEpochLocked(rt),
		DelEpoch:             m.sessionDeleteEpoch[s.ID],
		BackendID:            bid,
		BackendKind:          bkind,
		BackendInst:          inst,
		BackendGen:           m.backendGen[bid],
		MissingAtQueue:       inst == nil,
		Model:                strings.TrimSpace(s.Model),
		ContextEpoch:         s.ContextEpoch,
		ContextEpochCaptured: true,
		Workdir:              workdir,
		TargetID:             strings.TrimSpace(s.TargetID),
		ScopeRoot:            s.ScopeRoot,
		FollowActiveFile:     s.FollowActiveFile,
		ScopeEpoch:           scopeEpoch,
		Scope:                clonedScope,
	}
}

func (m *Manager) classifyQueuedItemLocked(
	rt *SessionRuntime,
	session *Session,
	item QueuedItem,
	qctx queueClassifyContext,
) (compatible bool, curBID string, curInst Backend) {
	origin := item.Origin
	pol := qctx.pol
	hasPol := qctx.hasPol
	// Fail closed: any production item missing frozen origin or context epoch
	// MUST be quarantined to PendingReconfirmEntries, never silently accepted.
	if !origin.Captured || !origin.ContextEpochCaptured || origin.MissingAtQueue {
		return false, "", nil
	}
	if session != nil {
		curBID = strings.TrimSpace(session.BackendID)
	}
	curModel := ""
	var curContextEpoch uint64
	curScopeRoot := ""
	curFollow := false
	var curScopeEpoch uint64
	if session != nil {
		curModel = strings.TrimSpace(session.Model)
		curContextEpoch = session.ContextEpoch
		curScopeRoot = session.ScopeRoot
		curFollow = session.FollowActiveFile
		curScopeEpoch = session.ScopeEpoch
		if origin.SessionID != "" && origin.SessionID != session.ID {
			return false, curBID, nil
		}
		if m.sessionDeleteEpoch[session.ID] != origin.DelEpoch {
			return false, curBID, nil
		}
	}
	if rt != nil {
		if origin.SessionEpoch != 0 && rt.sessionEpoch.Load() != origin.SessionEpoch {
			return false, curBID, nil
		}
		if rt.localScopeEpoch > curScopeEpoch {
			curScopeEpoch = rt.localScopeEpoch
		}
	}
	polAuthoritative := hasPol && pol.Initialized &&
		(pol.Deleted || (rt != nil && (pol.DeleteSeq > rt.coordDelSeq || pol.CommitSeq > rt.coordCommitSeq)) || pol.PendingRebind)
	if hasPol && pol.Initialized && pol.ScopeEpoch > curScopeEpoch {
		curScopeEpoch = pol.ScopeEpoch
	}
	if polAuthoritative {
		if pol.Deleted || pol.PendingRebind {
			return false, curBID, nil
		}
		if pol.BackendID != "" && curBID != "" && pol.BackendID != curBID {
			return false, curBID, nil
		}
		if pol.BackendID != "" && curBID == "" {
			curBID = pol.BackendID
		}
		if !sameEffectiveModel(pol.Model, curModel) && (pol.Model != "" || (rt != nil && pol.CommitSeq > rt.coordCommitSeq)) {
			if curModel != "" && !strings.EqualFold(curModel, "default") {
				return false, curBID, nil
			}
			curModel = pol.Model
		}
		if pol.ContextEpoch != curContextEpoch {
			return false, curBID, nil
		}
		curScopeRoot = pol.ScopeRoot
		curFollow = pol.FollowActiveFile
		if pol.ScopeEpoch > curScopeEpoch {
			curScopeEpoch = pol.ScopeEpoch
		}
	}
	curInst = m.backends[curBID]
	if curInst == nil {
		return false, curBID, nil
	}
	if origin.BackendID != curBID {
		return false, curBID, curInst
	}
	if origin.BackendInst == nil || origin.BackendInst != curInst {
		return false, curBID, curInst
	}
	if m.backendGen[curBID] != origin.BackendGen {
		return false, curBID, curInst
	}
	if !sameEffectiveModel(origin.Model, curModel) {
		return false, curBID, curInst
	}
	if origin.ContextEpoch != curContextEpoch {
		return false, curBID, curInst
	}
	if origin.ScopeRoot != curScopeRoot ||
		origin.FollowActiveFile != curFollow ||
		origin.ScopeEpoch != curScopeEpoch {
		return false, curBID, curInst
	}
	if qctx.eng != nil || origin.Scope.Captured {
		if !origin.Scope.Captured {
			return false, curBID, curInst
		}
		if qctx.invalidItems[item.Seq] {
			return false, curBID, curInst
		}
		if !qctx.hasCurScope {
			return false, curBID, curInst
		}
		if !origin.Scope.Equal(qctx.curScope) {
			return false, curBID, curInst
		}
	}
	if session != nil {
		if strings.TrimSpace(session.TargetID) != origin.TargetID {
			return false, curBID, curInst
		}
		curWD := rawFSPath(session.BoundWorkdir)
		if curWD == "" {
			curWD = rawFSPath(session.WorkspaceRoot)
		}
		if !sameCanonicalOrEmptyDir(origin.Workdir, curWD) {
			return false, curBID, curInst
		}
	}
	return true, curBID, curInst
}

// resolveNextQueuedBatchWithPolicyLocked partitions rt.queuedItems item-by-item
// in ascending Seq order against the session's currently committed backend,
// registered instance, generation, model, context epoch, scope, and physical
// root identities (including cross-window LatestEffectivePolicy). Any item
// missing origin or targeting a stale backend/instance/model/epoch/scope/root
// is isolated individually into rt.staleQueued (PendingReconfirmEntries)
// without dropping compatible newer items.
func (m *Manager) resolveNextQueuedBatchWithPolicyLocked(rt *SessionRuntime, session *Session, qctx queueClassifyContext) (eligible []QueuedItem, targetBackendID string, targetBackendInst Backend) {
	if rt == nil || len(rt.queuedItems) == 0 {
		return nil, "", nil
	}
	var curBID string
	var curInst Backend
	for _, it := range rt.queuedItems {
		cp := it.clone()
		compatible, bid, inst := m.classifyQueuedItemLocked(rt, session, cp, qctx)
		if compatible {
			eligible = append(eligible, cp)
			curBID = bid
			curInst = inst
		} else {
			sid := ""
			if session != nil {
				sid = session.ID
			}
			m.appendStaleItemsIdempotentLocked(sid, rt, cp)
		}
	}
	rt.queuedItems = nil
	if len(eligible) == 0 {
		return nil, "", nil
	}
	return eligible, curBID, curInst
}

// QueueFollowUpForEpoch appends a follow-up prompt only when sessionID is
// actively running and (when expectedEpoch != 0) its mounted session epoch
// still matches expectedEpoch. Refuses to enqueue once cancellation has been
// requested on the active turn.
func (m *Manager) QueueFollowUpForEpoch(sessionID string, expectedEpoch uint64, prompt string, attachments ...ContextAttachment) bool {
	if m == nil {
		return false
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return false
	}
	for attempt := 0; attempt < 4; attempt++ {
		m.mu.RLock()
		if m.closed {
			m.mu.RUnlock()
			return false
		}
		rt := m.sessions[sessionID]
		if rt == nil || rt.Session == nil || !rt.Running || rt.scheduled || rt.draining || rt.starting || rt.isCancelRequestedLocked() {
			m.mu.RUnlock()
			return false
		}
		if expectedEpoch != 0 && rt.sessionEpoch.Load() != expectedEpoch {
			m.mu.RUnlock()
			return false
		}
		scopeRoot := rt.Session.ScopeRoot
		follow := rt.Session.FollowActiveFile
		scopeEpoch := rt.Session.ScopeEpoch
		if rt.localScopeEpoch > scopeEpoch {
			scopeEpoch = rt.localScopeEpoch
		}
		eng := rt.activeTurnEngine
		if eng == nil {
			eng = m.eng
		}
		captureScopeRoot := scopeRoot
		captureFollow := follow
		if rt.isolated {
			captureScopeRoot = ""
			captureFollow = false
		}
		selectedFolder := m.selectedFolder
		m.mu.RUnlock()

		scopeBinding, scopeCapErr := m.captureScopeBinding(sessionID, captureScopeRoot, captureFollow, scopeEpoch, eng, selectedFolder)

		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return false
		}
		rt = m.sessions[sessionID]
		if rt == nil || rt.Session == nil || !rt.Running || rt.scheduled || rt.draining || rt.starting || rt.isCancelRequestedLocked() {
			m.mu.Unlock()
			return false
		}
		if expectedEpoch != 0 && ensureSessionEpochLocked(rt) != expectedEpoch {
			m.mu.Unlock()
			return false
		}
		curEpoch := rt.Session.ScopeEpoch
		if rt.localScopeEpoch > curEpoch {
			curEpoch = rt.localScopeEpoch
		}
		if rt.Session.ScopeRoot != scopeRoot || rt.Session.FollowActiveFile != follow || curEpoch != scopeEpoch {
			m.mu.Unlock()
			continue
		}
		if eng != nil && (scopeCapErr != nil || !scopeBinding.Captured) {
			m.mu.Unlock()
			return false
		}
		rt.enqueueWithOrigin(prompt, attachments, m.captureQueuedOriginLocked(rt, "", scopeBinding))
		m.mu.Unlock()
		m.notify()
		return true
	}
	return false
}

// QueuedPrompts returns a cloned snapshot of pending follow-up prompts waiting
// to be folded into sessionID.
func (m *Manager) QueuedPrompts(sessionID string) []QueuedPrompt {
	if m == nil || sessionID == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	if rt == nil || (len(rt.deliveringSteers) == 0 && len(rt.queuedItems) == 0) {
		return nil
	}
	out := make([]QueuedPrompt, 0, len(rt.deliveringSteers)+len(rt.queuedItems))
	for _, it := range rt.deliveringSteers {
		q := it.Prompt
		q.Attachments = slices.Clone(q.Attachments)
		q.Delivering = true
		out = append(out, q)
	}
	for _, it := range rt.queuedItems {
		q := it.Prompt
		q.Attachments = slices.Clone(q.Attachments)
		q.Delivering = false
		out = append(out, q)
	}
	return out
}

// QueuedItems returns a deep-cloned snapshot of pending follow-up items (with
// Seq and frozen Origin) waiting to be folded into sessionID.
func (m *Manager) QueuedItems(sessionID string) []QueuedItem {
	if m == nil || sessionID == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	if rt == nil || (len(rt.deliveringSteers) == 0 && len(rt.queuedItems) == 0) {
		return nil
	}
	out := make([]QueuedItem, 0, len(rt.deliveringSteers)+len(rt.queuedItems))
	for _, it := range rt.deliveringSteers {
		cp := it.clone()
		cp.Prompt.Delivering = true
		out = append(out, cp)
	}
	for _, it := range rt.queuedItems {
		cp := it.clone()
		cp.Prompt.Delivering = false
		out = append(out, cp)
	}
	return out
}

// RemoveQueuedFollowUp removes one pending queued prompt by ID before it is
// consumed by the backend, returning the removed item so the UI can recall it
// into the composer for editing.
func (m *Manager) RemoveQueuedFollowUp(sessionID, queueID string) (QueuedPrompt, bool) {
	if m == nil || sessionID == "" || queueID == "" {
		return QueuedPrompt{}, false
	}
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil {
		m.mu.Unlock()
		return QueuedPrompt{}, false
	}
	idx := -1
	for i, it := range rt.queuedItems {
		if it.Prompt.ID == queueID {
			idx = i
			break
		}
	}
	if idx < 0 {
		m.mu.Unlock()
		return QueuedPrompt{}, false
	}
	removed := rt.queuedItems[idx].clone()
	rt.queuedItems = slices.Delete(rt.queuedItems, idx, idx+1)
	m.mu.Unlock()
	m.notify()
	return removed.Prompt, true
}

// CaptureSessionScopeBinding captures the session's current authoritative
// ScopeBinding (including physical workspace RootIdentities) strictly outside
// Manager.mu so callers such as UI managed follow-up queues can freeze the
// exact scope provenance at submission time.
func (m *Manager) CaptureSessionScopeBinding(sessionID string) (ScopeBinding, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return ScopeBinding{}, errors.New("ai manager or session id unavailable")
	}
	pol, hasPol := m.LatestEffectivePolicy(sessionID)
	m.mu.RLock()
	eng := m.eng
	selectedFolder := m.selectedFolder
	rt := m.sessions[sessionID]
	var scopeRoot string
	var follow bool
	var scopeEpoch uint64
	if rt != nil && rt.Session != nil {
		scopeRoot = rt.Session.ScopeRoot
		follow = rt.Session.FollowActiveFile
		scopeEpoch = rt.Session.ScopeEpoch
		if rt.localScopeEpoch > scopeEpoch {
			scopeEpoch = rt.localScopeEpoch
		}
		if hasPol && pol.Initialized {
			if pol.ScopeEpoch > scopeEpoch {
				scopeEpoch = pol.ScopeEpoch
			}
			polAuth := pol.Deleted || pol.DeleteSeq > rt.coordDelSeq || pol.CommitSeq > rt.coordCommitSeq || pol.PendingRebind
			if polAuth {
				scopeRoot = pol.ScopeRoot
				follow = pol.FollowActiveFile
				if pol.ScopeEpoch > scopeEpoch {
					scopeEpoch = pol.ScopeEpoch
				}
			}
		}
	} else if hasPol && pol.Initialized {
		scopeRoot = pol.ScopeRoot
		follow = pol.FollowActiveFile
		scopeEpoch = pol.ScopeEpoch
	}
	m.mu.RUnlock()
	return m.captureScopeBinding(sessionID, scopeRoot, follow, scopeEpoch, eng, selectedFolder)
}

// ClassifyQueuedItem reports whether item's frozen QueuedItemOrigin (including
// route, model, ContextEpoch, ScopeRoot, FollowActiveFile, ScopeEpoch,
// EffectiveRoot, and physical RootIdentities) is still compatible with
// sessionID's current authoritative state.
func (m *Manager) ClassifyQueuedItem(sessionID string, item QueuedItem) bool {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	qctx := m.prepareQueueClassifyContext(sessionID, nil, item)
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		return false
	}
	compat, _, _ := m.classifyQueuedItemLocked(rt, rt.Session, item, qctx)
	return compat
}

// RemoveQueuedFollowUpClassified removes one pending queued prompt by ID before
// it is consumed by the backend and classifies it against the session's current
// authoritative backend, registered instance, model, context epoch, scope, and
// physical root identities (including cross-window LatestEffectivePolicy).
// Incompatible items are automatically moved into PendingReconfirmEntries
// (preserving all attachments) and returned with compatible=false.
func (m *Manager) RemoveQueuedFollowUpClassified(sessionID, promptID string) (item QueuedPrompt, compatible bool, ok bool) {
	if m == nil || sessionID == "" || promptID == "" {
		return QueuedPrompt{}, false, false
	}
	qctx := m.prepareQueueClassifyContext(sessionID, nil)
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil {
		m.mu.Unlock()
		return QueuedPrompt{}, false, false
	}
	idx := -1
	for i, it := range rt.queuedItems {
		if it.Prompt.ID == promptID {
			idx = i
			break
		}
	}
	if idx < 0 {
		m.mu.Unlock()
		return QueuedPrompt{}, false, false
	}
	removed := rt.queuedItems[idx].clone()
	compat, _, _ := m.classifyQueuedItemLocked(rt, rt.Session, removed, qctx)
	rt.queuedItems = slices.Delete(rt.queuedItems, idx, idx+1)
	if !compat {
		m.appendStaleItemsIdempotentLocked(sessionID, rt, removed)
	}
	m.mu.Unlock()
	m.notify()
	return removed.Prompt, compat, true
}

// PopLastQueuedFollowUp removes and returns the most recently queued follow-up
// prompt (supporting Up-arrow draft recall in an empty composer, like Claude Code).
func (m *Manager) PopLastQueuedFollowUp(sessionID string) (QueuedPrompt, bool) {
	if m == nil || sessionID == "" {
		return QueuedPrompt{}, false
	}
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil || len(rt.queuedItems) == 0 {
		m.mu.Unlock()
		return QueuedPrompt{}, false
	}
	last := len(rt.queuedItems) - 1
	removed := rt.queuedItems[last].clone()
	rt.queuedItems = rt.queuedItems[:last]
	m.mu.Unlock()
	m.notify()
	return removed.Prompt, true
}

// PopLastQueuedFollowUpClassified removes and classifies the most recently
// queued follow-up prompt (supporting Up-arrow draft recall) against the
// session's current authoritative backend, registered instance, model, context
// epoch, scope, and physical root identities (including cross-window
// LatestEffectivePolicy). Incompatible items are moved into
// PendingReconfirmEntries (preserving all attachments) and returned with
// compatible=false.
func (m *Manager) PopLastQueuedFollowUpClassified(sessionID string) (item QueuedPrompt, compatible bool, ok bool) {
	if m == nil || sessionID == "" {
		return QueuedPrompt{}, false, false
	}
	qctx := m.prepareQueueClassifyContext(sessionID, nil)
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil || len(rt.queuedItems) == 0 {
		m.mu.Unlock()
		return QueuedPrompt{}, false, false
	}
	last := len(rt.queuedItems) - 1
	removed := rt.queuedItems[last].clone()
	compat, _, _ := m.classifyQueuedItemLocked(rt, rt.Session, removed, qctx)
	rt.queuedItems = rt.queuedItems[:last]
	if !compat {
		m.appendStaleItemsIdempotentLocked(sessionID, rt, removed)
	}
	m.mu.Unlock()
	m.notify()
	return removed.Prompt, compat, true
}

// PendingReconfirmPrompts returns the texts of any queued follow-up prompts
// isolated when the session's worktree binding was lost or rebound. Isolated
// prompts are never auto-dispatched and require explicit user re-confirmation.
func (m *Manager) PendingReconfirmPrompts(sessionID string) []string {
	if m == nil || sessionID == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var items []PendingReconfirmRef
	if rt := m.sessions[sessionID]; rt != nil {
		items = rt.staleEntries
	} else {
		items = m.orphanedReconfirm[sessionID]
	}
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, ref := range items {
		if s := strings.TrimSpace(ref.Prompt.Text); s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// TakePendingReconfirmPrompts removes and returns the texts of any isolated
// queued follow-up prompts for sessionID so the UI can present them as draft
// text for explicit user re-confirmation.
func (m *Manager) TakePendingReconfirmPrompts(sessionID string) []string {
	if m == nil || sessionID == "" {
		return nil
	}
	m.mu.Lock()
	var items []PendingReconfirmRef
	if rt := m.sessions[sessionID]; rt != nil && len(rt.staleEntries) > 0 {
		items = rt.staleEntries
		rt.staleEntries = nil
		rt.staleQueuedRev++
	}
	if orphaned := m.orphanedReconfirm[sessionID]; len(orphaned) > 0 {
		items = append(items, orphaned...)
		delete(m.orphanedReconfirm, sessionID)
		m.orphanedReconfirmRev[sessionID]++
	}
	if len(items) == 0 {
		m.mu.Unlock()
		return nil
	}
	out := make([]string, 0, len(items))
	for _, ref := range items {
		if s := strings.TrimSpace(ref.Prompt.Text); s != "" {
			out = append(out, s)
		}
	}
	m.mu.Unlock()
	m.notify()
	if len(out) == 0 {
		return nil
	}
	return out
}

// PendingReconfirmEntries returns a non-destructive deep-cloned snapshot of all
// isolated queued prompts (preserving both Text and Attachments) awaiting
// explicit user re-confirmation for sessionID.
func (m *Manager) PendingReconfirmEntries(sessionID string) []QueuedPrompt {
	if m == nil || sessionID == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var items []PendingReconfirmRef
	if rt := m.sessions[sessionID]; rt != nil {
		items = rt.staleEntries
	} else {
		items = m.orphanedReconfirm[sessionID]
	}
	if len(items) == 0 {
		return nil
	}
	out := make([]QueuedPrompt, len(items))
	for i, ref := range items {
		q := ref.Prompt
		q.Attachments = slices.Clone(q.Attachments)
		out[i] = q
	}
	return out
}

// PendingReconfirmRefs returns a non-destructive deep-cloned immutable snapshot
// of all pending re-confirmation entries for sessionID together with the
// current mounted OwnerSessionEpoch and monotonic ListRevision under a single
// Manager.mu.RLock().
func (m *Manager) PendingReconfirmRefs(sessionID string) (refs []PendingReconfirmRef, ownerEpoch uint64, listRev uint64) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return nil, 0, 0
	}
	sid := strings.TrimSpace(sessionID)
	m.mu.RLock()
	defer m.mu.RUnlock()
	if rt := m.sessions[sid]; rt != nil {
		ownerEpoch = rt.sessionEpoch.Load()
		if ownerEpoch == 0 && rt.Session != nil {
			ownerEpoch = 1
		}
		listRev = rt.staleQueuedRev
		if len(rt.staleEntries) == 0 {
			return nil, ownerEpoch, listRev
		}
		refs = make([]PendingReconfirmRef, len(rt.staleEntries))
		for i, ex := range rt.staleEntries {
			cp := ex.Clone()
			cp.OwnerSessionEpoch = ownerEpoch
			cp.ListRevision = listRev
			refs[i] = cp
		}
		return refs, ownerEpoch, listRev
	}
	orphaned := m.orphanedReconfirm[sid]
	listRev = m.orphanedReconfirmRev[sid]
	if len(orphaned) == 0 {
		return nil, 0, listRev
	}
	refs = make([]PendingReconfirmRef, len(orphaned))
	for i, ex := range orphaned {
		cp := ex.Clone()
		cp.OwnerSessionEpoch = 0
		cp.ListRevision = listRev
		refs[i] = cp
	}
	return refs, 0, listRev
}

// AddPendingReconfirmEntriesWithOrigin atomically inserts one or more
// PendingReconfirmRef entries into sessionID's isolated re-confirmation list
// under one Manager.mu.Lock(), preserving each entry's immutable OriginKey,
// deduplicating idempotently by (EntryID, OriginKey), rejecting stale delete
// epochs, assigning a unique monotonic EntryVersion, and bumping ListRevision.
func (m *Manager) AddPendingReconfirmEntriesWithOrigin(sessionID string, refs ...PendingReconfirmRef) (ownerEpoch uint64, listRev uint64) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return 0, 0
	}
	sid := strings.TrimSpace(sessionID)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0, 0
	}
	rt := m.sessions[sid]
	delEpoch := m.sessionDeleteEpoch[sid]
	if rt != nil {
		ownerEpoch = ensureSessionEpochLocked(rt)
		listRev = rt.staleQueuedRev
	} else {
		listRev = m.orphanedReconfirmRev[sid]
	}
	if len(refs) == 0 {
		m.mu.Unlock()
		return ownerEpoch, listRev
	}

	inserted := false
	for _, raw := range refs {
		ref := raw.Clone()
		if strings.TrimSpace(ref.OriginKey.SessionID) == "" {
			ref.OriginKey.SessionID = sid
		} else {
			ref.OriginKey.SessionID = strings.TrimSpace(ref.OriginKey.SessionID)
		}
		if ref.OriginKey.SessionID != sid {
			continue
		}
		if strings.TrimSpace(ref.OriginKey.QueueID) == "" {
			ref.OriginKey.QueueID = strings.TrimSpace(ref.Prompt.ID)
		} else {
			ref.OriginKey.QueueID = strings.TrimSpace(ref.OriginKey.QueueID)
		}
		if ref.OriginKey.HasDeleteEpoch {
			if ref.OriginKey.DeleteEpoch != delEpoch {
				continue
			}
		} else {
			ref.OriginKey.DeleteEpoch = delEpoch
			ref.OriginKey.HasDeleteEpoch = true
		}
		if !ref.OriginKey.HasSessionEpoch && rt != nil {
			ref.OriginKey.SessionEpoch = ownerEpoch
			ref.OriginKey.HasSessionEpoch = true
		}
		ver := m.nextReconfirmEntryVersion()
		ref.EntryID = strings.TrimSpace(ref.EntryID)
		if ref.EntryID == "" {
			ref.EntryID = ref.OriginKey.QueueID
		}
		if ref.EntryID == "" {
			ref.EntryID = fmt.Sprintf("reconfirm-%d", ver)
		}
		ref.OwnerSessionEpoch = ownerEpoch
		ref.EntryVersion = ver

		if rt != nil {
			dup := false
			for _, ex := range rt.staleEntries {
				if staleRefDuplicateMatch(ex, ref) {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			rt.staleEntries = append(rt.staleEntries, ref)
			inserted = true
		} else {
			if m.orphanedReconfirm == nil {
				m.orphanedReconfirm = make(map[string][]PendingReconfirmRef)
			}
			if m.orphanedReconfirmRev == nil {
				m.orphanedReconfirmRev = make(map[string]uint64)
			}
			dup := false
			for _, ex := range m.orphanedReconfirm[sid] {
				if staleRefDuplicateMatch(ex, ref) {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			m.orphanedReconfirm[sid] = append(m.orphanedReconfirm[sid], ref)
			inserted = true
		}
	}
	if inserted {
		if rt != nil {
			rt.staleQueuedRev++
			listRev = rt.staleQueuedRev
			stampStaleListRevision(rt.staleEntries, ownerEpoch, listRev)
		} else {
			m.orphanedReconfirmRev[sid]++
			listRev = m.orphanedReconfirmRev[sid]
			stampStaleListRevision(m.orphanedReconfirm[sid], 0, listRev)
		}
	}
	m.mu.Unlock()
	if inserted {
		m.notify()
	}
	return ownerEpoch, listRev
}

// CompareAndRemovePendingReconfirm atomically verifies under one
// Manager.mu.Lock() that sessionID is still mounted at ref.OwnerSessionEpoch,
// matches ref.OriginKey.DeleteEpoch (when known), matches ref.ListRevision
// (when non-zero), and still contains the exact entry matching
// (EntryID, EntryVersion, OriginKey). If all checks pass, ONLY that entry is
// removed, staleQueuedRev is incremented, listeners are notified outside the
// lock, and (removed, true) is returned. Any mismatch performs zero mutation
// and returns (PendingReconfirmRef{}, false).
func (m *Manager) CompareAndRemovePendingReconfirm(sessionID string, ref PendingReconfirmRef) (removed PendingReconfirmRef, ok bool) {
	return m.compareAndRemovePendingReconfirm(sessionID, ref, true)
}

// CompareAndRemovePendingReconfirmNoNotify performs the same atomic CAS removal
// as CompareAndRemovePendingReconfirm without calling m.notify(), allowing the
// UI thread to install its prepared ComposerDocument before calling
// Manager.NotifyChanged().
func (m *Manager) CompareAndRemovePendingReconfirmNoNotify(sessionID string, ref PendingReconfirmRef) (removed PendingReconfirmRef, ok bool) {
	return m.compareAndRemovePendingReconfirm(sessionID, ref, false)
}

func (m *Manager) compareAndRemovePendingReconfirm(sessionID string, ref PendingReconfirmRef, notify bool) (PendingReconfirmRef, bool) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return PendingReconfirmRef{}, false
	}
	sid := strings.TrimSpace(sessionID)
	if ref.EntryID == "" || ref.EntryVersion == 0 || ref.OwnerSessionEpoch == 0 {
		return PendingReconfirmRef{}, false
	}
	if ref.OriginKey.SessionID != "" && ref.OriginKey.SessionID != sid {
		return PendingReconfirmRef{}, false
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return PendingReconfirmRef{}, false
	}
	rt := m.sessions[sid]
	if rt == nil || rt.Session == nil {
		m.mu.Unlock()
		return PendingReconfirmRef{}, false
	}
	curOwnerEpoch := ensureSessionEpochLocked(rt)
	if curOwnerEpoch != ref.OwnerSessionEpoch {
		m.mu.Unlock()
		return PendingReconfirmRef{}, false
	}
	if ref.OriginKey.HasDeleteEpoch && m.sessionDeleteEpoch[sid] != ref.OriginKey.DeleteEpoch {
		m.mu.Unlock()
		return PendingReconfirmRef{}, false
	}
	if ref.ListRevision != 0 && rt.staleQueuedRev != ref.ListRevision {
		m.mu.Unlock()
		return PendingReconfirmRef{}, false
	}
	matchIdx := -1
	for i, ex := range rt.staleEntries {
		if ex.EntryID == ref.EntryID &&
			ex.EntryVersion == ref.EntryVersion &&
			ex.OriginKey == ref.OriginKey {
			matchIdx = i
			break
		}
	}
	if matchIdx < 0 {
		m.mu.Unlock()
		return PendingReconfirmRef{}, false
	}
	removed := rt.staleEntries[matchIdx].Clone()
	removed.OwnerSessionEpoch = curOwnerEpoch
	removed.ListRevision = rt.staleQueuedRev
	rt.staleEntries = slices.Delete(rt.staleEntries, matchIdx, matchIdx+1)
	rt.staleQueuedRev++
	stampStaleListRevision(rt.staleEntries, curOwnerEpoch, rt.staleQueuedRev)
	m.mu.Unlock()
	if notify {
		m.notify()
	}
	return removed, true
}

// RemovePendingReconfirmEntry removes only the entry at idx from sessionID's
// isolated re-confirmation list (after the user restores, confirms, or discards
// it), notifying listeners and returning a cloned copy of the removed entry.
func (m *Manager) RemovePendingReconfirmEntry(sessionID string, idx int) (QueuedPrompt, bool) {
	if m == nil || sessionID == "" || idx < 0 {
		return QueuedPrompt{}, false
	}
	m.mu.Lock()
	if rt := m.sessions[sessionID]; rt != nil {
		if idx >= len(rt.staleEntries) {
			m.mu.Unlock()
			return QueuedPrompt{}, false
		}
		removed := rt.staleEntries[idx].Prompt
		removed.Attachments = slices.Clone(removed.Attachments)
		rt.staleEntries = slices.Delete(rt.staleEntries, idx, idx+1)
		rt.staleQueuedRev++
		stampStaleListRevision(rt.staleEntries, ensureSessionEpochLocked(rt), rt.staleQueuedRev)
		m.mu.Unlock()
		m.notify()
		return removed, true
	}
	orphaned := m.orphanedReconfirm[sessionID]
	if idx >= len(orphaned) {
		m.mu.Unlock()
		return QueuedPrompt{}, false
	}
	removed := orphaned[idx].Prompt
	removed.Attachments = slices.Clone(removed.Attachments)
	orphaned = slices.Delete(orphaned, idx, idx+1)
	m.orphanedReconfirmRev[sessionID]++
	if len(orphaned) == 0 {
		delete(m.orphanedReconfirm, sessionID)
	} else {
		stampStaleListRevision(orphaned, 0, m.orphanedReconfirmRev[sessionID])
		m.orphanedReconfirm[sessionID] = orphaned
	}
	m.mu.Unlock()
	m.notify()
	return removed, true
}

// ClearPendingReconfirmEntries discards all isolated re-confirmation entries
// for sessionID and notifies listeners if any were removed.
func (m *Manager) ClearPendingReconfirmEntries(sessionID string) {
	if m == nil || sessionID == "" {
		return
	}
	m.mu.Lock()
	removed := false
	if rt := m.sessions[sessionID]; rt != nil && len(rt.staleEntries) > 0 {
		rt.staleEntries = nil
		rt.staleQueuedRev++
		removed = true
	}
	if len(m.orphanedReconfirm[sessionID]) > 0 {
		delete(m.orphanedReconfirm, sessionID)
		m.orphanedReconfirmRev[sessionID]++
		removed = true
	}
	m.mu.Unlock()
	if removed {
		m.notify()
	}
}

// AddPendingReconfirmEntries appends one or more QueuedPrompt items (deep-cloning
// Attachments) to sessionID's isolated re-confirmation list and notifies listeners.
func (m *Manager) AddPendingReconfirmEntries(sessionID string, items ...QueuedPrompt) {
	if m == nil || strings.TrimSpace(sessionID) == "" || len(items) == 0 {
		return
	}
	sid := strings.TrimSpace(sessionID)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if rt := m.sessions[sid]; rt != nil {
		ownerEpoch := ensureSessionEpochLocked(rt)
		for _, q := range items {
			ref := m.newPendingReconfirmRefFromPromptLocked(sid, rt, q)
			rt.staleEntries = append(rt.staleEntries, ref)
		}
		rt.staleQueuedRev++
		stampStaleListRevision(rt.staleEntries, ownerEpoch, rt.staleQueuedRev)
		m.mu.Unlock()
		m.notify()
		return
	}
	if m.orphanedReconfirm == nil {
		m.orphanedReconfirm = make(map[string][]PendingReconfirmRef)
	}
	if m.orphanedReconfirmRev == nil {
		m.orphanedReconfirmRev = make(map[string]uint64)
	}
	for _, q := range items {
		ref := m.newPendingReconfirmRefFromPromptLocked(sid, nil, q)
		m.orphanedReconfirm[sid] = append(m.orphanedReconfirm[sid], ref)
	}
	m.orphanedReconfirmRev[sid]++
	stampStaleListRevision(m.orphanedReconfirm[sid], 0, m.orphanedReconfirmRev[sid])
	m.mu.Unlock()
	m.notify()
}

type verifiedWorktreeInfo struct {
	workdir        string
	repoRoot       string
	gitDir         string
	instanceID     string
	branch         string
	detached       bool
	initialStamped bool
}

// resolveEffectiveBoundWorkdir resolves the target execution directory for sess
// using priority explicitWorkdir > sess.BoundWorkdir > sess.WorkspaceRoot.
// If any non-empty candidate directory does not exist (or is not a directory),
// or fails authoritative linked Git worktree identity/instance/branch
// verification when bound as a worktree, it fails closed with
// ErrWorktreeUnavailable rather than falling back to m.eng or writing into an
// impostor or recreated worktree directory.
// Legacy already-bound worktree sessions lacking BoundWorktreeInstanceID fail
// closed until explicitly rebound via Manager.RebindWorktreeInstance; only a
// brand-new, fresh first-turn session entering an explicit workdir is allowed
// to perform initial worktree instance stamping.
// When the resolved directory differs canonically from the host engine's
// primary root (or when an explicit/bound workdir is supplied without a host
// engine), needIsolated is true so the turn runs inside an isolated engine.
func preserveRawEnvWorktreeBinding(env *scheduledEnvironment) {
	if env == nil || env.service == nil {
		return
	}
	if rawRepo := rawFSPath(env.boundRepoRoot); rawRepo != "" {
		env.service.boundRepoRoot = rawRepo
	}
	if rawGitDir := rawFSPath(env.boundWorktreeGitDir); rawGitDir != "" {
		env.service.boundWorktreeGitDir = rawGitDir
	}
	// scheduledToolService.verifyWorktreeBinding trims boundWorktreeDir, which
	// would corrupt legitimate trailing/leading-whitespace directory names
	// (e.g. ".../host "). When Engine.RootDir() already matches the exact raw
	// worktree directory, clear boundWorktreeDir so verifyWorktreeBinding falls
	// through to the untrimmed Engine.RootDir().
	if rawDir := rawFSPath(env.boundWorktreeDir); rawDir != "" && strings.TrimSpace(rawDir) != rawDir {
		if env.service.Engine != nil && sameCanonicalWorkspaceDir(rawDir, env.service.Engine.RootDir()) {
			env.service.boundWorktreeDir = ""
		}
	}
}

func resolveVerifiedRawDir(rawPath string) (string, error) {
	rawInfo, statErr := os.Stat(rawPath)
	if statErr != nil || !rawInfo.IsDir() {
		return "", fmt.Errorf("%w: %s", ErrWorktreeUnavailable, rawPath)
	}
	candidate := safeCleanFSPath(rawPath)
	candInfo, candStatErr := os.Stat(candidate)
	if candStatErr != nil || !candInfo.IsDir() || !os.SameFile(rawInfo, candInfo) {
		if canon := canonicalSchedulePath(rawPath); canon != "" {
			if ci, err := os.Stat(canon); err == nil && ci.IsDir() && os.SameFile(rawInfo, ci) {
				candidate = canon
				candInfo = ci
				candStatErr = nil
			}
		}
	}
	if candStatErr != nil || !candInfo.IsDir() || !os.SameFile(rawInfo, candInfo) {
		return "", fmt.Errorf("%w: resolved path %q does not match %q", ErrWorktreeUnavailable, candidate, rawPath)
	}
	return candidate, nil
}

func (m *Manager) resolveEffectiveBoundWorkdir(sess *Session, explicitWorkdir string) (boundDir string, needIsolated bool, wtInfo verifiedWorktreeInfo, err error) {
	explicit := rawFSPath(explicitWorkdir)
	var bound, boundRepoRoot, boundWorktreeGitDir, boundWorktreeInstanceID, boundWorktreeBranch, wsRoot string
	var boundIsWorktree, boundWorktreeDetached bool
	var msgCount int
	if sess != nil {
		if m != nil {
			m.mu.RLock()
			bound = rawFSPath(sess.BoundWorkdir)
			boundRepoRoot = rawFSPath(sess.BoundRepoRoot)
			boundIsWorktree = sess.BoundIsWorktree
			boundWorktreeGitDir = rawFSPath(sess.BoundWorktreeGitDir)
			boundWorktreeInstanceID = strings.TrimSpace(sess.BoundWorktreeInstanceID)
			boundWorktreeBranch = strings.TrimSpace(sess.BoundWorktreeBranch)
			boundWorktreeDetached = sess.BoundWorktreeDetached
			wsRoot = rawFSPath(sess.WorkspaceRoot)
			msgCount = len(sess.Messages)
			m.mu.RUnlock()
		} else {
			bound = rawFSPath(sess.BoundWorkdir)
			boundRepoRoot = rawFSPath(sess.BoundRepoRoot)
			boundIsWorktree = sess.BoundIsWorktree
			boundWorktreeGitDir = rawFSPath(sess.BoundWorktreeGitDir)
			boundWorktreeInstanceID = strings.TrimSpace(sess.BoundWorktreeInstanceID)
			boundWorktreeBranch = strings.TrimSpace(sess.BoundWorktreeBranch)
			boundWorktreeDetached = sess.BoundWorktreeDetached
			wsRoot = rawFSPath(sess.WorkspaceRoot)
			msgCount = len(sess.Messages)
		}
	}

	hostRoot := ""
	if m != nil && m.eng != nil {
		hostRoot = rawFSPath(m.eng.RootDir())
	}

	var rawCandidate string
	var fromExplicitOrBound bool
	switch {
	case explicit != "":
		rawCandidate = explicit
		fromExplicitOrBound = true
	case bound != "":
		rawCandidate = bound
		fromExplicitOrBound = true
	case wsRoot != "":
		rawCandidate = wsRoot
	case hostRoot != "":
		rawCandidate = hostRoot
	default:
		return "", false, verifiedWorktreeInfo{}, nil
	}

	candidate, verifyDirErr := resolveVerifiedRawDir(rawCandidate)
	if verifyDirErr != nil {
		return "", false, verifiedWorktreeInfo{}, verifyDirErr
	}

	linkedWT := isLinkedGitWorktree(candidate)
	expectedRepoRoot := boundRepoRoot
	if expectedRepoRoot != "" {
		expectedRepoRoot = safeCleanFSPath(expectedRepoRoot)
	}
	if expectedRepoRoot == "" && fromExplicitOrBound && wsRoot != "" && !sameCanonicalWorkspaceDir(rawCandidate, wsRoot) && isGitRepoRoot(wsRoot) {
		expectedRepoRoot = safeCleanFSPath(wsRoot)
	}
	if expectedRepoRoot == "" && linkedWT {
		expectedRepoRoot = resolveMainRepoRootForWorktree(candidate)
	}

	isFreshUnstamped := msgCount == 0 &&
		!boundIsWorktree &&
		boundWorktreeGitDir == "" &&
		boundWorktreeInstanceID == "" &&
		boundWorktreeBranch == "" &&
		!boundWorktreeDetached
	allowInitialStamp := isFreshUnstamped && (explicit != "" || linkedWT)

	hasExplicitWorktreeBinding := boundIsWorktree || boundWorktreeGitDir != "" || boundWorktreeInstanceID != "" || boundWorktreeBranch != "" || boundWorktreeDetached
	isLegacyMessagesOnLinkedWT := msgCount > 0 && boundWorktreeInstanceID == "" && isLinkedWorktreeMarker(candidate)
	needsWorktreeVerify := hasExplicitWorktreeBinding ||
		isLegacyMessagesOnLinkedWT ||
		linkedWT ||
		(bound != "" && boundRepoRoot != "" && !sameCanonicalWorkspaceDir(rawCandidate, boundRepoRoot) && isGitRepoRoot(boundRepoRoot)) ||
		(explicit != "" && expectedRepoRoot != "" && !sameCanonicalWorkspaceDir(rawCandidate, expectedRepoRoot) && isGitRepoRoot(expectedRepoRoot)) ||
		(fromExplicitOrBound && isLinkedWorktreeMarker(candidate))

	if needsWorktreeVerify {
		if boundWorktreeInstanceID == "" {
			if !allowInitialStamp {
				return "", false, verifiedWorktreeInfo{}, fmt.Errorf("%w: %s", ErrWorktreeUnavailable, legacyUnstampedWorktreeReason)
			}
			stampRepoRoot := expectedRepoRoot
			if stampRepoRoot == "" {
				stampRepoRoot = resolveMainRepoRootForWorktree(candidate)
			}
			gitDir, instID, branch, stampErr := StampWorktreeInstanceID(candidate, stampRepoRoot)
			if stampErr != nil {
				return "", false, verifiedWorktreeInfo{}, stampErr
			}
			wtInfo = verifiedWorktreeInfo{
				workdir:        candidate,
				repoRoot:       stampRepoRoot,
				gitDir:         gitDir,
				instanceID:     instID,
				branch:         branch,
				detached:       strings.TrimSpace(branch) == "",
				initialStamped: true,
			}
		} else {
			verifyRepoRoot := boundRepoRoot
			if verifyRepoRoot != "" {
				verifyRepoRoot = safeCleanFSPath(verifyRepoRoot)
			} else {
				verifyRepoRoot = expectedRepoRoot
			}
			gitDir, actualInstID, actualBranch, verifyErr := VerifyWorktreeInstanceFull(
				candidate,
				verifyRepoRoot,
				boundWorktreeGitDir,
				boundWorktreeInstanceID,
				boundWorktreeBranch,
				boundWorktreeDetached,
			)
			if verifyErr != nil {
				return "", false, verifiedWorktreeInfo{}, verifyErr
			}
			wtBranch := actualBranch
			if boundWorktreeDetached {
				wtBranch = ""
			}
			wtInfo = verifiedWorktreeInfo{
				workdir:    candidate,
				repoRoot:   verifyRepoRoot,
				gitDir:     gitDir,
				instanceID: actualInstID,
				branch:     wtBranch,
				detached:   boundWorktreeDetached,
			}
		}
	}

	boundDir = candidate
	if hostRoot == "" {
		return boundDir, fromExplicitOrBound, wtInfo, nil
	}
	if sameCanonicalWorkspaceDir(rawCandidate, hostRoot) && sameCanonicalWorkspaceDir(boundDir, hostRoot) {
		return boundDir, false, wtInfo, nil
	}
	return boundDir, true, wtInfo, nil
}

// WorktreeRebindPreview describes the verified target linked worktree identity
// prepared for explicit user confirmation and transactional rebind commit.
type WorktreeRebindPreview struct {
	SessionID          string
	Workdir            string
	RepoRoot           string
	WorktreeGitDir     string
	WorktreeInstanceID string
	WorktreeBranch     string
	WorktreeDetached   bool
	PrevGitDir         string
	PrevInstanceID     string
	PrevBranch         string
	PrevDetached       bool
}

func (m *Manager) resolveSessionRebindPathsLocked(sess *Session) (workdir, repoRoot string) {
	workdir = rawFSPath(sess.BoundWorkdir)
	if workdir == "" {
		workdir = rawFSPath(sess.WorkspaceRoot)
	}
	repoRoot = rawFSPath(sess.BoundRepoRoot)
	if repoRoot == "" {
		if ws := rawFSPath(sess.WorkspaceRoot); ws != "" && !sameCanonicalWorkspaceDir(ws, workdir) && isGitRepoRoot(ws) {
			repoRoot = ws
		} else if m.eng != nil {
			if hostDir := rawFSPath(m.eng.RootDir()); hostDir != "" && !sameCanonicalWorkspaceDir(hostDir, workdir) && isGitRepoRoot(hostDir) {
				repoRoot = hostDir
			}
		}
	}
	return workdir, repoRoot
}

// PrepareWorktreeRebind verifies and stamps the current linked Git worktree
// directory for sessionID and returns a preview without mutating Session,
// SessionStore, broker approvals, or queued prompts.
func (m *Manager) PrepareWorktreeRebind(sessionID string) (*WorktreeRebindPreview, error) {
	if m == nil {
		return nil, errors.New("ai manager unavailable")
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, errors.New("session ID is required")
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, ErrManagerClosed
	}
	rt := m.sessions[sid]
	store := m.store
	var sess *Session
	if rt != nil {
		if rt.Running || m.hasActiveTurnForSessionLocked(sid) {
			m.mu.RUnlock()
			return nil, ErrSessionBusy
		}
		sess = rt.Session
	}
	var prevGitDir, prevInstanceID, prevBranch, workdir, repoRoot string
	var prevDetached bool
	if sess != nil {
		prevGitDir = sess.BoundWorktreeGitDir
		prevInstanceID = sess.BoundWorktreeInstanceID
		prevBranch = sess.BoundWorktreeBranch
		prevDetached = sess.BoundWorktreeDetached
		workdir, repoRoot = m.resolveSessionRebindPathsLocked(sess)
	}
	m.mu.RUnlock()

	if sess == nil && store != nil {
		if loaded := store.loadByID(sid); loaded != nil {
			m.mu.RLock()
			if m.closed {
				m.mu.RUnlock()
				return nil, ErrManagerClosed
			}
			prevGitDir = loaded.BoundWorktreeGitDir
			prevInstanceID = loaded.BoundWorktreeInstanceID
			prevBranch = loaded.BoundWorktreeBranch
			prevDetached = loaded.BoundWorktreeDetached
			workdir, repoRoot = m.resolveSessionRebindPathsLocked(loaded)
			sess = loaded
			m.mu.RUnlock()
		}
	}
	if sess == nil {
		return nil, fmt.Errorf("session %q not found", sid)
	}
	if workdir == "" {
		return nil, fmt.Errorf("%w: empty worktree directory", ErrWorktreeUnavailable)
	}
	cleanWorkdir, dirErr := resolveVerifiedRawDir(workdir)
	if dirErr != nil {
		return nil, dirErr
	}
	if repoRoot == "" {
		repoRoot = resolveMainRepoRootForWorktree(cleanWorkdir)
	}
	cleanRepoRoot := ""
	if repoRoot != "" {
		if verifiedRepo, rErr := resolveVerifiedRawDir(repoRoot); rErr == nil {
			cleanRepoRoot = verifiedRepo
		} else {
			cleanRepoRoot = safeCleanFSPath(repoRoot)
		}
	}

	resolvedGitDir, instanceID, actualBranch, err := StampWorktreeInstanceID(cleanWorkdir, cleanRepoRoot)
	if err != nil {
		return nil, err
	}
	return &WorktreeRebindPreview{
		SessionID:          sid,
		Workdir:            cleanWorkdir,
		RepoRoot:           cleanRepoRoot,
		WorktreeGitDir:     resolvedGitDir,
		WorktreeInstanceID: instanceID,
		WorktreeBranch:     actualBranch,
		WorktreeDetached:   strings.TrimSpace(actualBranch) == "",
		PrevGitDir:         prevGitDir,
		PrevInstanceID:     prevInstanceID,
		PrevBranch:         prevBranch,
		PrevDetached:       prevDetached,
	}, nil
}

// WorktreeRebindExpectation pins the exact linked worktree identity that the
// user confirmed before transactional rebinding commits.
type WorktreeRebindExpectation struct {
	InstanceID string
	GitDir     string
	Branch     string
	HasBranch  bool // when true, Branch == "" explicitly pins detached HEAD
}

// RebindWorktreeInstance explicitly verifies and stamps the current linked Git
// worktree directory for sessionID, persisting BoundIsWorktree,
// BoundWorktreeGitDir, BoundWorktreeInstanceID, and BoundWorktreeBranch before
// publishing in memory, isolating any stale queued follow-up prompts for user
// re-confirmation, and revoking all prior session approvals and command grants.
func (m *Manager) RebindWorktreeInstance(sessionID string) error {
	return m.RebindWorktreeInstanceTx(sessionID, WorktreeRebindExpectation{}, nil, nil)
}

// RebindWorktreeInstanceWithCommit executes a transactional worktree rebind:
// it verifies the target linked worktree (requiring exact match against
// expectedInstanceID when non-empty), stages the updated Session in an isolated
// staging file, runs commitHook (e.g. Hub CAS commit) BEFORE mutating in-memory
// session, live SessionStore, broker, or queue state or notifying listeners,
// and cleanly aborts without clobbering concurrent saves if commitHook or the
// final atomic memory check fails.
func (m *Manager) RebindWorktreeInstanceWithCommit(sessionID string, expectedInstanceID string, commitHook func(preview WorktreeRebindPreview) error) error {
	return m.RebindWorktreeInstanceTx(sessionID, WorktreeRebindExpectation{
		InstanceID: expectedInstanceID,
	}, commitHook, nil)
}

// RebindWorktreeInstanceTx executes a staged transactional worktree rebind:
//  1. Claims an exclusive per-session rebind slot under m.mu without blocking
//     concurrent non-binding updates such as title edits.
//  2. Verifies the target linked Git worktree against expected InstanceID,
//     GitDir, and Branch (including detached HEAD when HasBranch is true).
//  3. Writes and syncs a candidate snapshot to an isolated staging file without
//     touching the live <sessionID>.json record.
//  4. Runs commitHook (e.g. Hub CAS commit) before mutating memory or live disk.
//  5. Re-acquires m.mu and verifies the runtime/session identity is unchanged;
//     on mismatch invokes rollbackHook without touching live disk; on match
//     applies ONLY the new binding fields (preserving concurrent edits like
//     Title) and bumps rt.storeRev.
//  6. Persists the merged snapshot via saveSessionOrdered; on disk failure
//     restores ONLY prior binding fields in memory and invokes rollbackHook.
//  7. Isolates queued follow-ups, clears approvals/command grants, and notifies.
func (m *Manager) RebindWorktreeInstanceTx(sessionID string, expected WorktreeRebindExpectation, commitHook func(preview WorktreeRebindPreview) error, rollbackHook func() error) error {
	return m.RebindWorktreeInstanceTx2(sessionID, expected, commitHook, nil, rollbackHook)
}

// RebindWorktreeInstanceTx2 executes a two-phase staged transactional worktree rebind:
//  1. Claims an exclusive per-session rebind slot under m.mu and records the
//     session object epoch, TargetID, and prior binding fields.
//  2. Verifies the target linked Git worktree against expected InstanceID,
//     GitDir, and Branch (including detached HEAD when HasBranch is true).
//  3. Stages the candidate snapshot in an isolated staging file.
//  4. Runs stageHook (e.g. Hub CAS staging with PendingRebindTxID).
//  5. Re-verifies runtime, session pointer, epoch, TargetID, and prior binding;
//     merges ONLY the 7 worktree binding fields (preserving concurrent edits
//     like Title) and persists via saveSessionOrderedEpoch.
//  6. Runs optional finalizeHook (e.g. Hub CAS clearing PendingRebindTxID); on
//     error rolls back Session memory & disk (only if epoch still matches) and
//     propagates any rollbackHook error via errors.Join.
//  7. Only after all steps succeed and epoch still matches, isolates queued
//     follow-ups, revokes broker approvals/grants, and notifies listeners.
func (m *Manager) RebindWorktreeInstanceTx2(sessionID string, expected WorktreeRebindExpectation, stageHook func(preview WorktreeRebindPreview) error, finalizeHook func(preview WorktreeRebindPreview) error, rollbackHook func() error) error {
	if m == nil {
		return errors.New("ai manager unavailable")
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return errors.New("session ID is required")
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return ErrManagerClosed
	}
	rt := m.sessions[sid]
	store := m.store
	m.mu.RUnlock()

	if rt == nil && store != nil {
		if loaded := store.loadByID(sid); loaded != nil {
			rt = m.PutSession(loaded)
		}
	}

	// Step 1: Claim per-session rebind slot under m.mu.Lock() and capture baseline state.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrManagerClosed
	}
	rt = m.sessions[sid]
	if rt == nil || rt.Session == nil {
		m.mu.Unlock()
		return fmt.Errorf("session %q not found", sid)
	}
	if rt.Running || rt.rebindInFlight || m.hasActiveTurnForSessionLocked(sid) {
		m.mu.Unlock()
		return ErrSessionBusy
	}
	origRT := rt
	origRT.rebindInFlight = true
	origSessPtr := rt.Session
	origSessEpoch := ensureSessionEpochLocked(rt)
	origDelEpoch := m.sessionDeleteEpoch[sid]
	origCoordPathKey := rt.coordPathKey
	origCoordDelSeq := rt.coordDelSeq
	origTargetID := strings.TrimSpace(rt.Session.TargetID)
	origSnap := cloneSession(rt.Session)
	prevIsWT := origSnap.BoundIsWorktree
	prevWorkdir := origSnap.BoundWorkdir
	prevRepo := origSnap.BoundRepoRoot
	prevGitDir := origSnap.BoundWorktreeGitDir
	prevInstanceID := origSnap.BoundWorktreeInstanceID
	prevBranch := origSnap.BoundWorktreeBranch
	prevDetached := origSnap.BoundWorktreeDetached
	prevUpdatedAt := origSnap.UpdatedAt
	origWSRoot := origSnap.WorkspaceRoot
	workdir, repoRoot := m.resolveSessionRebindPathsLocked(rt.Session)
	store = m.store
	m.mu.Unlock()

	var releaseCoordRebind func()
	if store != nil && !isEmptyFSPath(origWSRoot) {
		releaseCoordRebind = store.beginPendingRebind(origWSRoot, sid)
	}

	defer func() {
		if releaseCoordRebind != nil {
			releaseCoordRebind()
		}
		m.mu.Lock()
		origRT.rebindInFlight = false
		m.mu.Unlock()
	}()

	runRollback := func(cause error) error {
		if rollbackHook == nil {
			return cause
		}
		if rbErr := rollbackHook(); rbErr != nil {
			return errors.Join(cause, rbErr)
		}
		return cause
	}

	// Step 2: Verify/stamp worktree outside m.mu and check all confirmed expectations.
	if workdir == "" {
		return fmt.Errorf("%w: empty worktree directory", ErrWorktreeUnavailable)
	}
	cleanWorkdir, dirErr := resolveVerifiedRawDir(workdir)
	if dirErr != nil {
		return dirErr
	}
	if repoRoot == "" {
		repoRoot = resolveMainRepoRootForWorktree(cleanWorkdir)
	}
	cleanRepoRoot := ""
	if repoRoot != "" {
		if verifiedRepo, rErr := resolveVerifiedRawDir(repoRoot); rErr == nil {
			cleanRepoRoot = verifiedRepo
		} else {
			cleanRepoRoot = safeCleanFSPath(repoRoot)
		}
	}

	var resolvedGitDir, instanceID, actualBranch string
	var err error
	if expInst := strings.TrimSpace(expected.InstanceID); expInst != "" {
		resolvedGitDir, instanceID, actualBranch, err = VerifyWorktreeInstanceStrict(cleanWorkdir, cleanRepoRoot, "", expInst, "")
		if err != nil {
			return fmt.Errorf("%w: 工作树实例在确认期间已变更，请重新确认 (%v)", ErrWorktreeUnavailable, err)
		}
		if instanceID != expInst {
			return fmt.Errorf("%w: 工作树实例在确认期间已变更，请重新确认", ErrWorktreeUnavailable)
		}
	} else {
		resolvedGitDir, instanceID, actualBranch, err = StampWorktreeInstanceID(cleanWorkdir, cleanRepoRoot)
		if err != nil {
			return err
		}
	}
	if expGitDir := rawFSPath(expected.GitDir); expGitDir != "" && !sameCanonicalWorkspaceDir(resolvedGitDir, expGitDir) {
		return fmt.Errorf("%w: 工作树管理目录在确认期间已变更，请重新确认", ErrWorktreeUnavailable)
	}
	if (expected.HasBranch || strings.TrimSpace(expected.Branch) != "") && strings.TrimSpace(actualBranch) != strings.TrimSpace(expected.Branch) {
		return fmt.Errorf("%w: 工作树分支在确认期间已变更，请重新确认", ErrWorktreeUnavailable)
	}
	actualDetached := strings.TrimSpace(actualBranch) == ""

	// Step 3: Stage candidate session in an isolated staging file without touching live <sid>.json.
	cand := cloneSession(&origSnap)
	cand.BoundIsWorktree = true
	cand.BoundWorkdir = cleanWorkdir
	if cleanRepoRoot != "" {
		cand.BoundRepoRoot = cleanRepoRoot
	}
	cand.BoundWorktreeGitDir = resolvedGitDir
	cand.BoundWorktreeInstanceID = instanceID
	cand.BoundWorktreeBranch = actualBranch
	cand.BoundWorktreeDetached = actualDetached
	cand.UpdatedAt = time.Now()

	if store != nil {
		stagePath, stageErr := store.SaveStaging(&cand)
		if stageErr != nil {
			return stageErr
		}
		if stagePath != "" {
			defer store.RemoveStaging(stagePath)
		}
	}

	// Step 4: Execute external staging/commit hook (e.g. Hub CAS staging with PendingRebindTxID).
	preview := WorktreeRebindPreview{
		SessionID:          sid,
		Workdir:            cleanWorkdir,
		RepoRoot:           cleanRepoRoot,
		WorktreeGitDir:     resolvedGitDir,
		WorktreeInstanceID: instanceID,
		WorktreeBranch:     actualBranch,
		WorktreeDetached:   actualDetached,
		PrevGitDir:         prevGitDir,
		PrevInstanceID:     prevInstanceID,
		PrevBranch:         prevBranch,
		PrevDetached:       prevDetached,
	}
	if stageHook != nil {
		if err := stageHook(preview); err != nil {
			return err
		}
		// Re-verify physical worktree identity after stageHook before mutating
		// memory or live disk so any branch switch or recreation during Phase 1
		// aborts cleanly and invokes rollbackHook.
		if _, _, _, driftErr := VerifyWorktreeInstanceFull(cleanWorkdir, cleanRepoRoot, resolvedGitDir, instanceID, actualBranch, actualDetached); driftErr != nil {
			return runRollback(driftErr)
		}
	}

	// Step 5: Re-acquire m.mu, verify runtime, session pointer, epoch, delete epoch, and TargetID, then apply ONLY the 7 binding fields.
	m.mu.Lock()
	var abortErr error
	switch {
	case m.closed:
		abortErr = ErrManagerClosed
	case m.sessions[sid] != origRT || origRT.Session == nil || origRT.Session != origSessPtr || origRT.sessionEpoch.Load() != origSessEpoch || m.sessionDeleteEpoch[sid] != origDelEpoch:
		abortErr = fmt.Errorf("%w: 会话在重绑期间已发生变更，已中止并回滚重绑", ErrSessionReplaced)
	case origRT.Running || m.hasActiveTurnForSessionLocked(sid):
		abortErr = ErrSessionBusy
	case strings.TrimSpace(origRT.Session.TargetID) != origTargetID:
		abortErr = fmt.Errorf("%w: 会话绑定目标在重绑期间已发生变更，已中止并回滚重绑", ErrWorktreeUnavailable)
	case origRT.Session.BoundWorktreeInstanceID != prevInstanceID:
		abortErr = fmt.Errorf("%w: 会话在重绑期间已发生变更，已中止并回滚重绑", ErrWorktreeUnavailable)
	default:
		curDir := rawFSPath(origRT.Session.BoundWorkdir)
		if curDir == "" {
			curDir = rawFSPath(origRT.Session.WorkspaceRoot)
		}
		if !sameCanonicalWorkspaceDir(curDir, cleanWorkdir) {
			abortErr = fmt.Errorf("%w: 会话在重绑期间已发生变更，已中止并回滚重绑", ErrWorktreeUnavailable)
		}
	}
	if abortErr != nil {
		m.mu.Unlock()
		return runRollback(abortErr)
	}

	// Capture the pre-Step-5 snapshot (including any concurrent Title edit
	// applied during Steps 2-4) so independent disk rollback restores the exact
	// pre-rebind state even if the in-memory session pointer is later replaced.
	rebindPreSnap := cloneSession(origRT.Session)

	origRT.Session.BoundIsWorktree = true
	origRT.Session.BoundWorkdir = cleanWorkdir
	if cleanRepoRoot != "" {
		origRT.Session.BoundRepoRoot = cleanRepoRoot
	}
	origRT.Session.BoundWorktreeGitDir = resolvedGitDir
	origRT.Session.BoundWorktreeInstanceID = instanceID
	origRT.Session.BoundWorktreeBranch = actualBranch
	origRT.Session.BoundWorktreeDetached = actualDetached
	rebindUpdatedAt := time.Now()
	origRT.Session.UpdatedAt = rebindUpdatedAt
	origRT.storeRev++
	finalRev := origRT.storeRev
	finalSnap := cloneSession(origRT.Session)
	stampSnapshotCoordProvenanceLocked(&finalSnap, origRT)
	m.mu.Unlock()

	bindingChanged := !prevIsWT ||
		!sameCanonicalWorkspaceDir(prevWorkdir, cleanWorkdir) ||
		(cleanRepoRoot != "" && !sameCanonicalWorkspaceDir(prevRepo, cleanRepoRoot)) ||
		!sameCanonicalWorkspaceDir(prevGitDir, resolvedGitDir) ||
		prevInstanceID != instanceID ||
		prevBranch != actualBranch ||
		prevDetached != actualDetached

	carriesUncommittedRebind := func(s *Session) bool {
		if s == nil || !bindingChanged {
			return false
		}
		if !s.BoundIsWorktree || s.BoundWorktreeInstanceID != instanceID {
			return false
		}
		if resolvedGitDir != "" && !sameCanonicalWorkspaceDir(s.BoundWorktreeGitDir, resolvedGitDir) {
			return false
		}
		if !sameCanonicalWorkspaceDir(s.BoundWorkdir, cleanWorkdir) {
			return false
		}
		if s.BoundWorktreeBranch != actualBranch || s.BoundWorktreeDetached != actualDetached {
			return false
		}
		return true
	}

	revertBindingFields := func(s *Session) {
		if s == nil {
			return
		}
		s.BoundIsWorktree = prevIsWT
		s.BoundWorkdir = prevWorkdir
		s.BoundRepoRoot = prevRepo
		s.BoundWorktreeGitDir = prevGitDir
		s.BoundWorktreeInstanceID = prevInstanceID
		s.BoundWorktreeBranch = prevBranch
		s.BoundWorktreeDetached = prevDetached
		if s.UpdatedAt.Equal(rebindUpdatedAt) {
			s.UpdatedAt = prevUpdatedAt
		}
	}

	restorePriorBindingLocked := func() bool {
		if m.sessions[sid] != origRT || origRT.Session != origSessPtr || origRT.sessionEpoch.Load() != origSessEpoch || m.sessionDeleteEpoch[sid] != origDelEpoch {
			return false
		}
		revertBindingFields(origRT.Session)
		return true
	}

	// Step 6: Persist the merged snapshot with atomic session-epoch and version
	// verification. If disk moved ahead via a compatible concurrent save (e.g.,
	// another window renamed Title or added a message without changing target or
	// prior binding), merge ONLY the 7 binding fields onto the latest disk record
	// so we never clobber newer history. On error, restore ONLY prior binding
	// fields (if epoch still matches).
	rebindSavedCommitSeq, rebindSavedCoordDelSeq, rebindWrittenInfo, saveErr := m.saveSessionOrderedEpochDelCoordWithOnCommit(
		sid, origRT, origSessEpoch, origDelEpoch, finalRev, &finalSnap, nil,
	)
	if errors.Is(saveErr, ErrSessionVersionConflict) && store != nil {
		applyBindingFields := func(dst *Session) {
			dst.BoundIsWorktree = true
			dst.BoundWorkdir = cleanWorkdir
			if cleanRepoRoot != "" {
				dst.BoundRepoRoot = cleanRepoRoot
			}
			dst.BoundWorktreeGitDir = resolvedGitDir
			dst.BoundWorktreeInstanceID = instanceID
			dst.BoundWorktreeBranch = actualBranch
			dst.BoundWorktreeDetached = actualDetached
			dst.UpdatedAt = rebindUpdatedAt
		}
		for attempt := 0; attempt < 5; attempt++ {
			diskLatest, loadErr := store.Load(finalSnap.WorkspaceRoot, sid)
			if loadErr != nil {
				if errors.Is(loadErr, os.ErrNotExist) {
					saveErr = ErrSessionReplaced
				} else {
					saveErr = loadErr
				}
				break
			}
			if diskLatest == nil || diskLatest.ID != sid {
				saveErr = ErrSessionVersionConflict
				break
			}
			if origCoordPathKey != "" && diskLatest.loadedCoordPath == origCoordPathKey && diskLatest.loadedDeleteSeq != origCoordDelSeq {
				saveErr = ErrSessionReplaced
				break
			}
			diskDir := rawFSPath(diskLatest.BoundWorkdir)
			if diskDir == "" {
				diskDir = rawFSPath(diskLatest.WorkspaceRoot)
			}
			if strings.TrimSpace(diskLatest.TargetID) != origTargetID ||
				diskLatest.BoundWorktreeInstanceID != prevInstanceID ||
				!sameCanonicalWorkspaceDir(diskDir, cleanWorkdir) {
				saveErr = ErrSessionVersionConflict
				break
			}
			merged := cloneSession(diskLatest)
			applyBindingFields(&merged)
			var attemptSeq, attemptDel uint64
			var attemptInfo os.FileInfo
			var attemptErr error
			func() {
				m.saveMu.Lock()
				defer m.saveMu.Unlock()
				_, _, _, attemptErr = store.SaveWithCoordCommitGate(&merged, func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, os.FileInfo, error)) error {
					m.mu.Lock()
					defer m.mu.Unlock()
					if m.closed {
						return ErrManagerClosed
					}
					if m.sessions[sid] != origRT || origRT.Session != origSessPtr ||
						origRT.sessionEpoch.Load() != origSessEpoch || m.sessionDeleteEpoch[sid] != origDelEpoch {
						return ErrSessionReplaced
					}
					if curDeleteSeq != diskLatest.loadedDeleteSeq {
						return ErrSessionReplaced
					}
					if origCoordPathKey != "" && diskLatest.loadedCoordPath == origCoordPathKey && curDeleteSeq != origCoordDelSeq {
						return ErrSessionReplaced
					}
					if curCommitSeq != diskLatest.loadedCommitSeq {
						return ErrSessionVersionConflict
					}
					newSeq, info, cErr := commit()
					if cErr != nil {
						return cErr
					}
					attemptSeq = newSeq
					attemptDel = curDeleteSeq
					attemptInfo = info
					origRT.storeRev++
					if m.lastSavedRev == nil {
						m.lastSavedRev = make(map[string]uint64)
					}
					if m.lastSavedEpoch == nil {
						m.lastSavedEpoch = make(map[string]uint64)
					}
					if m.lastSavedFileSeq == nil {
						m.lastSavedFileSeq = make(map[string]uint64)
					}
					if m.lastSavedCoordDelSeq == nil {
						m.lastSavedCoordDelSeq = make(map[string]uint64)
					}
					m.lastSavedEpoch[sid] = origSessEpoch
					m.lastSavedRev[sid] = origRT.storeRev
					m.lastSavedFileSeq[sid] = newSeq
					m.lastSavedCoordDelSeq[sid] = curDeleteSeq
					origRT.coordPathKey = diskLatest.loadedCoordPath
					origRT.coordCommitSeq = newSeq
					origRT.coordDelSeq = curDeleteSeq
					origRT.hasCoordBase = true
					synced := cloneSession(&merged)
					synced.hasLoadedCoord = true
					synced.loadedCoordPath = diskLatest.loadedCoordPath
					synced.loadedCommitSeq = newSeq
					synced.loadedDeleteSeq = curDeleteSeq
					if !sessionsMessagesEqual(origRT.Session.Messages, synced.Messages) {
						origRT.msgRev++
					}
					syncSessionFieldsExceptIDLocked(origRT.Session, &synced)
					return nil
				})
			}()
			if errors.Is(attemptErr, ErrSessionVersionConflict) {
				saveErr = attemptErr
				continue
			}
			saveErr = attemptErr
			if attemptErr == nil {
				rebindPreSnap = cloneSession(diskLatest)
				rebindSavedCommitSeq = attemptSeq
				rebindSavedCoordDelSeq = attemptDel
				rebindWrittenInfo = attemptInfo
			}
			break
		}
	}
	if saveErr != nil {
		m.mu.Lock()
		restorePriorBindingLocked()
		m.mu.Unlock()
		return runRollback(saveErr)
	}

	rollbackCommittedBinding := func(cause error) error {
		var sameSessionSnap *Session
		m.mu.Lock()
		if restorePriorBindingLocked() {
			origRT.storeRev++
			cp := cloneSession(origRT.Session)
			sameSessionSnap = &cp
		} else if curRT := m.sessions[sid]; curRT != nil && curRT.Session != nil && carriesUncommittedRebind(curRT.Session) {
			// Replacement copy (new-copy) cloned our uncommitted binding fields:
			// revert ONLY the 7 binding fields in memory while preserving any
			// concurrent Title/ScopeRoot/message edits.
			revertBindingFields(curRT.Session)
		}
		m.mu.Unlock()

		retErr := cause
		// Unified version-checked disk compensation for BOTH same-session and
		// replaced-session rollbacks. Never blindly overwrites newer commits from
		// another window, and never resurrects a deleted session.
		if diskRBErr := m.compensateRebindOnDisk(
			sid,
			origRT,
			origSessEpoch,
			origDelEpoch,
			rebindSavedCommitSeq,
			rebindSavedCoordDelSeq,
			rebindWrittenInfo,
			&rebindPreSnap,
			sameSessionSnap,
			bindingChanged,
			instanceID,
			prevInstanceID,
			carriesUncommittedRebind,
			revertBindingFields,
		); diskRBErr != nil {
			retErr = errors.Join(retErr, diskRBErr)
		}
		return runRollback(retErr)
	}

	// Step 6b: Re-verify identity/epoch/TargetID and revoke prior session
	// approvals/grants + quarantine queued follow-ups BEFORE finalizeHook
	// clears PendingRebindTxID and publishes writable state to Hub subscribers.
	m.mu.Lock()
	var preFinErr error
	switch {
	case m.closed:
		preFinErr = ErrManagerClosed
	case m.sessions[sid] != origRT || origRT.Session == nil || origRT.Session != origSessPtr || origRT.sessionEpoch.Load() != origSessEpoch || m.sessionDeleteEpoch[sid] != origDelEpoch:
		preFinErr = fmt.Errorf("%w: 会话在重绑提交前已发生变更，已中止并回滚重绑", ErrSessionReplaced)
	case origRT.Running || m.hasActiveTurnForSessionLocked(sid):
		preFinErr = ErrSessionBusy
	case strings.TrimSpace(origRT.Session.TargetID) != origTargetID:
		preFinErr = fmt.Errorf("%w: 会话绑定目标在重绑提交前已发生变更，已中止并回滚重绑", ErrWorktreeUnavailable)
	default:
		m.isolateQueuedForReconfirmLocked(sid, origRT)
		if m.broker != nil {
			m.broker.clearSessionLockedNoNotify(sid)
		}
	}
	m.mu.Unlock()
	if preFinErr != nil {
		return rollbackCommittedBinding(preFinErr)
	}

	// Step 6c: Execute optional finalizeHook (e.g. re-verify worktree on disk
	// and clear Hub PendingRebindTxID). Re-verify physical worktree right before
	// calling finalizeHook, and re-verify session epoch & TargetID AFTER
	// finalizeHook returns so concurrent PutSession or TargetID mutation never
	// succeeds silently.
	if finalizeHook != nil {
		if _, _, _, driftErr := VerifyWorktreeInstanceFull(cleanWorkdir, cleanRepoRoot, resolvedGitDir, instanceID, actualBranch, actualDetached); driftErr != nil {
			return rollbackCommittedBinding(driftErr)
		}
		if finErr := finalizeHook(preview); finErr != nil {
			return rollbackCommittedBinding(finErr)
		}
		m.mu.Lock()
		var postFinErr error
		switch {
		case m.closed:
			postFinErr = ErrManagerClosed
		case m.sessions[sid] != origRT || origRT.Session == nil || origRT.Session != origSessPtr || origRT.sessionEpoch.Load() != origSessEpoch || m.sessionDeleteEpoch[sid] != origDelEpoch:
			postFinErr = fmt.Errorf("%w: 会话在重绑收尾期间已发生变更，已回滚重绑", ErrSessionReplaced)
		case origRT.Running || m.hasActiveTurnForSessionLocked(sid):
			postFinErr = ErrSessionBusy
		case strings.TrimSpace(origRT.Session.TargetID) != origTargetID:
			postFinErr = fmt.Errorf("%w: 会话绑定目标在重绑收尾期间已发生变更，已回滚重绑", ErrWorktreeUnavailable)
		default:
			m.isolateQueuedForReconfirmLocked(sid, origRT)
		}
		m.mu.Unlock()
		if postFinErr != nil {
			return rollbackCommittedBinding(postFinErr)
		}
	}

	m.notify()
	return nil
}

func (m *Manager) verifySessionWorktreeLive(session *Session) error {
	if m == nil || session == nil {
		return nil
	}
	m.mu.RLock()
	sessID := session.ID
	isWT := session.BoundIsWorktree
	workdir := rawFSPath(session.BoundWorkdir)
	if workdir == "" {
		workdir = rawFSPath(session.WorkspaceRoot)
	}
	repoRoot := rawFSPath(session.BoundRepoRoot)
	gitDir := rawFSPath(session.BoundWorktreeGitDir)
	instID := strings.TrimSpace(session.BoundWorktreeInstanceID)
	branch := strings.TrimSpace(session.BoundWorktreeBranch)
	detached := session.BoundWorktreeDetached
	m.mu.RUnlock()
	if !isWT || instID == "" {
		return nil
	}
	if _, _, _, err := VerifyWorktreeInstanceFull(workdir, repoRoot, gitDir, instID, branch, detached); err != nil {
		if m.broker != nil && sessID != "" {
			m.broker.ClearSession(sessID)
		}
		return err
	}
	return nil
}

func (m *Manager) verifySessionWorktreeBeforeDequeue(rt *SessionRuntime, session *Session, env *scheduledEnvironment) bool {
	if env != nil && env.service != nil && env.service.worktreeBindingErr() != nil {
		return true
	}
	m.mu.RLock()
	hasQueued := rt != nil && len(rt.queuedItems) > 0
	var isWT, detached bool
	var sessID, workdir, repoRoot, gitDir, instID, branch string
	if hasQueued && env == nil && session != nil {
		sessID = session.ID
		isWT = session.BoundIsWorktree
		workdir = rawFSPath(session.BoundWorkdir)
		if workdir == "" {
			workdir = rawFSPath(session.WorkspaceRoot)
		}
		repoRoot = rawFSPath(session.BoundRepoRoot)
		gitDir = rawFSPath(session.BoundWorktreeGitDir)
		instID = strings.TrimSpace(session.BoundWorktreeInstanceID)
		branch = strings.TrimSpace(session.BoundWorktreeBranch)
		detached = session.BoundWorktreeDetached
	}
	m.mu.RUnlock()
	if !hasQueued {
		return false
	}
	if env != nil && env.service != nil {
		if env.service.enforceWorktreeIdentity {
			return env.service.verifyWorktreeBinding() != nil
		}
		return false
	}
	if !isWT || instID == "" {
		return false
	}
	if _, _, _, err := VerifyWorktreeInstanceFull(workdir, repoRoot, gitDir, instID, branch, detached); err != nil {
		if m.broker != nil && sessID != "" {
			m.broker.ClearSession(sessID)
		}
		return true
	}
	return false
}

func validateSessionScopeRoot(turnEngine *engine.Engine, isolated bool, scopeRoot string) (string, error) {
	if isolated {
		return "", nil
	}
	if isEmptyFSPath(scopeRoot) {
		return "", nil
	}
	trimmedScope := strings.TrimSpace(scopeRoot)
	var roots []engine.WorkspaceRoot
	if turnEngine != nil {
		roots = turnEngine.WorkspaceRoots()
	}
	if slices.ContainsFunc(roots, func(root engine.WorkspaceRoot) bool {
		return root.Name == scopeRoot
	}) {
		return scopeRoot, nil
	}
	for _, root := range roots {
		if sameCanonicalWorkspaceDir(scopeRoot, root.Dir) {
			if len(roots) == 1 {
				return "", nil
			}
			return root.Name, nil
		}
	}
	if trimmedScope != "" && trimmedScope != scopeRoot {
		if slices.ContainsFunc(roots, func(root engine.WorkspaceRoot) bool {
			return root.Name == trimmedScope
		}) {
			return trimmedScope, nil
		}
	}
	return "", scheduleErrorf("Project %q is no longer attached. Select a new AI scope.", "AI 作用范围 %q 已从工作区移除，请重新选择项目", scopeRoot)
}

type expectedBackendIDCtxKey struct{}

type expectedBackendIDCtxVal struct {
	backendID string
}

// WithExpectedBackendID binds the expected session backend ID to ctx so Manager
// admission verifies (before mutating session state and again after external
// admission hooks right before backend.RunTurn) that both session.BackendID and
// cross-window LatestEffectivePolicy still match backendID. On any mismatch,
// admission fails closed with WrapPreBackendRejection(ErrSessionPolicyDrift)
// without overwriting session.BackendID.
func WithExpectedBackendID(ctx context.Context, backendID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, expectedBackendIDCtxKey{}, expectedBackendIDCtxVal{backendID: strings.TrimSpace(backendID)})
}

func expectedBackendIDFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	v, ok := ctx.Value(expectedBackendIDCtxKey{}).(expectedBackendIDCtxVal)
	return v.backendID, ok
}

type expectedBackendInstCtxKey struct{}

type expectedBackendInstCtxVal struct {
	inst Backend
}

// WithExpectedBackendInst binds a specific registered Backend instance to ctx
// so Manager admission verifies under Manager.mu that m.backends[backendID]
// still points to that exact non-nil instance. If inst is nil or no longer
// matches the registered instance for backendID, admission fails closed with
// WrapPreBackendRejection(ErrSessionPolicyDrift).
func WithExpectedBackendInst(ctx context.Context, inst Backend) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, expectedBackendInstCtxKey{}, expectedBackendInstCtxVal{inst: inst})
}

func expectedBackendInstFromContext(ctx context.Context) (Backend, bool) {
	if ctx == nil {
		return nil, false
	}
	v, ok := ctx.Value(expectedBackendInstCtxKey{}).(expectedBackendInstCtxVal)
	return v.inst, ok
}

type expectedModelCtxKey struct{}

type expectedModelCtxVal struct {
	model string
}

// WithExpectedModel binds the expected session model to ctx so Manager
// admission verifies under Manager.mu that session.Model still matches model.
// If the session model drifted before admission, it fails closed with
// WrapPreBackendRejection(ErrSessionPolicyDrift).
func WithExpectedModel(ctx context.Context, model string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, expectedModelCtxKey{}, expectedModelCtxVal{model: strings.TrimSpace(model)})
}

func expectedModelFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	v, ok := ctx.Value(expectedModelCtxKey{}).(expectedModelCtxVal)
	return v.model, ok
}

type expectedContextEpochCtxKey struct{}

type expectedContextEpochCtxVal struct {
	epoch uint64
}

// WithExpectedContextEpoch binds the expected session ContextEpoch (including
// explicit 0) to ctx so Manager admission verifies—both before mutating session
// state and again after external admission hooks right before backend.RunTurn,
// for both writable and read-only turns—that neither local nor cross-window
// context resets occurred.
func WithExpectedContextEpoch(ctx context.Context, epoch uint64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, expectedContextEpochCtxKey{}, expectedContextEpochCtxVal{epoch: epoch})
}

func expectedContextEpochFromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(expectedContextEpochCtxKey{}).(expectedContextEpochCtxVal)
	return v.epoch, ok
}

type deliveryOutcomeCtxKey struct{}

type deliveryOutcomeCtxVal struct {
	claimToken string
	fn         func(DeliveryAttempt)
}

// WithDeliveryOutcome attaches a claimToken and single-fire outcome callback
// to ctx for SendDeliveryIfIdleWithAdmission / SendDeliveryWaitIfIdle. The
// callback fires strictly outside Manager.mu once per admitted delivery after
// transport handoff or GuaranteedUnsent receipt compensation has settled.
func WithDeliveryOutcome(ctx context.Context, claimToken string, fn func(DeliveryAttempt)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, deliveryOutcomeCtxKey{}, deliveryOutcomeCtxVal{
		claimToken: strings.TrimSpace(claimToken),
		fn:         fn,
	})
}

func deliveryOutcomeFromContext(ctx context.Context) (string, func(DeliveryAttempt), bool) {
	if ctx == nil {
		return "", nil, false
	}
	v, ok := ctx.Value(deliveryOutcomeCtxKey{}).(deliveryOutcomeCtxVal)
	return v.claimToken, v.fn, ok
}

type sendPromptOptions struct {
	parent                  context.Context
	session                 *Session
	backendID               string
	expectedBackendInst     Backend
	hasExpectedBackendInst  bool
	expectedModel           string
	hasExpectedModel        bool
	expectedContextEpoch    uint64
	hasExpectedContextEpoch bool
	prompt                  string
	attachments             []ContextAttachment
	forkCLI                 bool
	finished                chan<- error
	env                     *scheduledEnvironment
	explicitWorkdir         string
	isScheduled             bool
	allowUnscopedWait       bool
	deliveryID              string
	claimToken              string
	requireIdle             bool
	fromAsyncDequeue        bool
	queuedBatch             []QueuedPrompt
	onAdmitted              func(error)
	onDeliveryOutcome       func(DeliveryAttempt)
}

var waitCancelDrainTimeout = 5 * time.Second

func (m *Manager) waitForTurnFinish(ctx context.Context, sessionID string, finished <-chan error) error {
	select {
	case err := <-finished:
		return err
	case <-ctx.Done():
		if sessionID != "" {
			m.cancelIsolatingQueued(sessionID)
		}
		timer := time.NewTimer(waitCancelDrainTimeout)
		defer timer.Stop()
		select {
		case finErr := <-finished:
			if IsPreBackendRejection(finErr) && errors.Is(finErr, ctx.Err()) {
				return finErr
			}
			return ctx.Err()
		case <-timer.C:
			select {
			case finErr := <-finished:
				if IsPreBackendRejection(finErr) && errors.Is(finErr, ctx.Err()) {
					return finErr
				}
				return ctx.Err()
			default:
			}
			return fmt.Errorf("%w: %w", ErrTurnStillStopping, ctx.Err())
		}
	}
}

// HasAcceptedDelivery reports whether deliveryID has already been accepted into
// sessionID (checked in memory, across process-wide canonical file coordination,
// and against persisted session storage).
func (m *Manager) HasAcceptedDelivery(sessionID, deliveryID string) bool {
	if m == nil {
		return false
	}
	sid := strings.TrimSpace(sessionID)
	did := strings.TrimSpace(deliveryID)
	if sid == "" || did == "" {
		return false
	}
	m.mu.RLock()
	rt := m.sessions[sid]
	store := m.store
	var wsRoot string
	var rtCommitSeq uint64
	var rtHasBase bool
	if rt != nil && rt.Session != nil {
		if slices.Contains(rt.Session.AcceptedDeliveryIDs, did) {
			m.mu.RUnlock()
			return true
		}
		wsRoot = rt.Session.WorkspaceRoot
		rtCommitSeq = rt.coordCommitSeq
		rtHasBase = rt.hasCoordBase
	}
	m.mu.RUnlock()
	if store == nil {
		return false
	}
	if !isEmptyFSPath(wsRoot) {
		if store.hasAcceptedDeliveryForPath(wsRoot, sid, did, rtHasBase, rtCommitSeq) {
			return true
		}
	}
	if rt == nil {
		if stored := store.loadByID(sid); stored != nil {
			return slices.Contains(stored.AcceptedDeliveryIDs, did)
		}
	}
	return false
}

// SendDeliveryIfIdle atomically validates that session is idle, has no blocking
// pending approvals or questions, has not previously accepted deliveryID, and
// does not collide with another active writable session on the same workdir
// (when target-bound), then records deliveryID on the session and launches the
// turn. It NEVER silently queues the delivery into rt.queuedPrompts.
func (m *Manager) SendDeliveryIfIdle(session *Session, backendID, prompt, deliveryID string) error {
	return m.SendDeliveryIfIdleWithAdmission(context.Background(), session, backendID, prompt, nil, deliveryID, nil)
}

// SendDeliveryIfIdleWithAdmission performs the same atomic idle, blocking,
// scope, duplicate-delivery, and durable-persistence checks as
// SendDeliveryIfIdle, and additionally delivers a one-shot backend admission
// signal via onAdmitted (strictly outside m.mu):
//   - onAdmitted(nil) fires immediately after post-notify admission, worktree
//     verification, and durable persistence succeed and right before entering
//     backend.RunTurn;
//   - onAdmitted(err) fires with a non-nil error if the delivery is rejected or
//     aborted before backend entry (including synchronous pre-start failures,
//     after AcceptedDeliveryIDs and uncommitted history have been rolled back).
//
// Rejected delivery turns NEVER pollute PendingReconfirmEntries.
func (m *Manager) SendDeliveryIfIdleWithAdmission(
	ctx context.Context,
	session *Session,
	backendID, prompt string,
	attachments []ContextAttachment,
	deliveryID string,
	onAdmitted func(error),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return m.sendPromptInternal(sendPromptOptions{
		parent:      ctx,
		session:     session,
		backendID:   backendID,
		prompt:      prompt,
		attachments: attachments,
		deliveryID:  strings.TrimSpace(deliveryID),
		requireIdle: true,
		onAdmitted:  onAdmitted,
	})
}

// SendDeliveryIfIdleWithOutcome behaves like SendDeliveryIfIdleWithAdmission
// while additionally delivering the terminal DeliveryAttempt (Delivered,
// GuaranteedUnsent, or Unknown) tagged with claimToken via onOutcome strictly
// outside Manager.mu after any AcceptedDeliveryIDs rollback has completed.
func (m *Manager) SendDeliveryIfIdleWithOutcome(
	ctx context.Context,
	session *Session,
	backendID, prompt string,
	attachments []ContextAttachment,
	deliveryID, claimToken string,
	onAdmitted func(error),
	onOutcome func(DeliveryAttempt),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return m.sendPromptInternal(sendPromptOptions{
		parent:            ctx,
		session:           session,
		backendID:         backendID,
		prompt:            prompt,
		attachments:       attachments,
		deliveryID:        strings.TrimSpace(deliveryID),
		claimToken:        strings.TrimSpace(claimToken),
		requireIdle:       true,
		onAdmitted:        onAdmitted,
		onDeliveryOutcome: onOutcome,
	})
}

// SendDeliveryWaitIfIdle atomically performs the same idle, blocking-request,
// scope, duplicate-delivery, and durable-persistence checks as SendDeliveryIfIdle,
// then blocks until the turn (and any queued follow-ups) finishes or ctx is
// canceled (draining via waitForTurnFinish so callers holding a Live write lock
// keep ownership across the entire turn and observe ErrTurnStillStopping if the
// backend is still unwinding after cancel).
func (m *Manager) SendDeliveryWaitIfIdle(ctx context.Context, session *Session, backendID, prompt, deliveryID string) error {
	if m == nil {
		return WrapPreBackendRejection(errors.New("ai manager unavailable"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return WrapPreBackendRejection(err)
	}
	sessionID := ""
	if session != nil {
		m.mu.RLock()
		sessionID = session.ID
		m.mu.RUnlock()
	}
	done := make(chan error, 1)
	if err := m.sendPromptInternal(sendPromptOptions{
		parent:            ctx,
		session:           session,
		backendID:         backendID,
		prompt:            prompt,
		finished:          done,
		allowUnscopedWait: true,
		deliveryID:        strings.TrimSpace(deliveryID),
		requireIdle:       true,
	}); err != nil {
		return err
	}
	return m.waitForTurnFinish(ctx, sessionID, done)
}

// SendPrompt appends the user turn + streaming assistant placeholder to session,
// begins an Engine Pre-Turn Checkpoint, and executes backend.RunTurn asynchronously.
// Sessions bound to an isolated worktree or secondary workspace root are routed
// automatically through an isolated workdir engine on every turn.
func (m *Manager) SendPrompt(session *Session, backendID, prompt string, attachments []ContextAttachment, forkCLI bool) error {
	return m.sendPromptInternal(sendPromptOptions{
		parent:      context.Background(),
		session:     session,
		backendID:   backendID,
		prompt:      prompt,
		attachments: attachments,
		forkCLI:     forkCLI,
	})
}

// SendPromptForBackend behaves like SendPrompt while additionally verifying
// inside Manager.mu (and before backend entry) that backendID still resolves
// to expectedInst (non-nil), failing closed with
// WrapPreBackendRejection(ErrSessionPolicyDrift) if the endpoint was removed or
// reinstalled with a different instance.
func (m *Manager) SendPromptForBackend(session *Session, backendID string, expectedInst Backend, prompt string, attachments []ContextAttachment, forkCLI bool) error {
	return m.sendPromptInternal(sendPromptOptions{
		parent:                 context.Background(),
		session:                session,
		backendID:              backendID,
		expectedBackendInst:    expectedInst,
		hasExpectedBackendInst: true,
		prompt:                 prompt,
		attachments:            attachments,
		forkCLI:                forkCLI,
	})
}

// SendPromptForBackendTarget behaves like SendPromptForBackend while also
// pinning the expected model and ContextEpoch (distinguishing an explicit 0
// from unset) through pre-admission and final post-hook admission for both
// writable and read-only turns.
func (m *Manager) SendPromptForBackendTarget(session *Session, backendID string, expectedInst Backend, expectedModel string, expectedContextEpoch uint64, prompt string, attachments []ContextAttachment, forkCLI bool) error {
	return m.sendPromptInternal(sendPromptOptions{
		parent:                  context.Background(),
		session:                 session,
		backendID:               backendID,
		expectedBackendInst:     expectedInst,
		hasExpectedBackendInst:  expectedInst != nil,
		expectedModel:           strings.TrimSpace(expectedModel),
		hasExpectedModel:        true,
		expectedContextEpoch:    expectedContextEpoch,
		hasExpectedContextEpoch: true,
		prompt:                  prompt,
		attachments:             attachments,
		forkCLI:                 forkCLI,
	})
}

// SendPromptWait executes one interactive AI turn bound to ctx and blocks until
// the turn (and any queued follow-ups) finishes, or ctx is canceled (in which
// case the running turn is canceled and drained before returning ctx.Err()).
// Sessions bound to an isolated worktree or secondary workspace root are routed
// automatically through an isolated workdir engine.
func (m *Manager) SendPromptWait(ctx context.Context, session *Session, backendID, prompt string, attachments []ContextAttachment) error {
	if m == nil {
		return WrapPreBackendRejection(errors.New("ai manager unavailable"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return WrapPreBackendRejection(err)
	}
	sessionID := ""
	if session != nil {
		m.mu.RLock()
		sessionID = session.ID
		m.mu.RUnlock()
	}
	done := make(chan error, 1)
	if err := m.sendPromptInternal(sendPromptOptions{
		parent:            ctx,
		session:           session,
		backendID:         backendID,
		prompt:            prompt,
		attachments:       attachments,
		finished:          done,
		allowUnscopedWait: true,
	}); err != nil {
		return err
	}
	return m.waitForTurnFinish(ctx, sessionID, done)
}

// SendPromptInWorktreeWait executes one interactive AI turn bound to ctx inside
// an isolated worktree directory when workdir (or session.BoundWorkdir /
// session.WorkspaceRoot) differs from m.eng.RootDir(), ensuring direct API
// tools and CLI/ACP MCP tools read and write strictly within that directory
// without touching the host main workspace.
func (m *Manager) SendPromptInWorktreeWait(ctx context.Context, session *Session, backendID, prompt string, attachments []ContextAttachment, workdir string) error {
	if m == nil {
		return WrapPreBackendRejection(errors.New("ai manager unavailable"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return WrapPreBackendRejection(err)
	}
	sessionID := ""
	if session != nil {
		m.mu.RLock()
		sessionID = session.ID
		m.mu.RUnlock()
	}
	finished := make(chan error, 1)
	if err := m.sendPromptInternal(sendPromptOptions{
		parent:            ctx,
		session:           session,
		backendID:         backendID,
		prompt:            prompt,
		attachments:       attachments,
		finished:          finished,
		explicitWorkdir:   rawFSPath(workdir),
		allowUnscopedWait: true,
	}); err != nil {
		return err
	}
	return m.waitForTurnFinish(ctx, sessionID, finished)
}

// A scheduled turn receives its terminal result after its transcript has been saved.
// Interactive calls keep their existing queue and notification behavior.
func (m *Manager) sendPrompt(parent context.Context, session *Session, backendID, prompt string, attachments []ContextAttachment, forkCLI bool, finished chan<- error, env *scheduledEnvironment) error {
	return m.sendPromptInternal(sendPromptOptions{
		parent:      parent,
		session:     session,
		backendID:   backendID,
		prompt:      prompt,
		attachments: attachments,
		forkCLI:     forkCLI,
		finished:    finished,
		env:         env,
		isScheduled: env != nil,
	})
}

type resolvedTurnScope struct {
	primaryRoot    string
	scopeRoot      string
	workspaceRoots []engine.WorkspaceRoot
	activeFile     string
}

func validateScopeRootInFrozenRoots(roots []engine.WorkspaceRoot, isolated bool, scopeRoot string) (string, error) {
	if isolated {
		return "", nil
	}
	if isEmptyFSPath(scopeRoot) {
		return "", nil
	}
	trimmedScope := strings.TrimSpace(scopeRoot)
	if slices.ContainsFunc(roots, func(root engine.WorkspaceRoot) bool {
		return root.Name == scopeRoot
	}) {
		return scopeRoot, nil
	}
	for _, root := range roots {
		if sameCanonicalWorkspaceDir(scopeRoot, root.Dir) {
			if len(roots) == 1 {
				return "", nil
			}
			return root.Name, nil
		}
	}
	if trimmedScope != "" && trimmedScope != scopeRoot {
		if slices.ContainsFunc(roots, func(root engine.WorkspaceRoot) bool {
			return root.Name == trimmedScope
		}) {
			return trimmedScope, nil
		}
	}
	return "", scheduleErrorf("Project %q is no longer attached. Select a new AI scope.", "AI 作用范围 %q 已从工作区移除，请重新选择项目", scopeRoot)
}

func filterActiveFileToFrozenRoots(activeFile string, roots []engine.WorkspaceRoot) string {
	if activeFile == "" || len(roots) == 0 {
		return activeFile
	}
	if filepath.IsAbs(activeFile) {
		cleanAF := filepath.Clean(activeFile)
		for _, r := range roots {
			cleanDir := filepath.Clean(r.Dir)
			if cleanAF == cleanDir || strings.HasPrefix(cleanAF, cleanDir+string(filepath.Separator)) {
				return activeFile
			}
		}
		return ""
	}
	if len(roots) > 1 {
		slash := filepath.ToSlash(strings.TrimPrefix(activeFile, "./"))
		alias, _, hasSlash := strings.Cut(slash, "/")
		if hasSlash {
			for _, r := range roots {
				if r.Name == alias {
					return activeFile
				}
			}
			return ""
		}
	}
	return activeFile
}

// resolveTurnScopeFromBindingLocked computes the authoritative PrimaryRoot,
// ScopeRoot, WorkspaceRoots, and ActiveFile for a turn iteration strictly from
// a pre-captured ScopeBinding and ActiveFile (captured OUTSIDE Manager.mu), so
// Manager.mu never performs filesystem I/O or LSP/ActiveContext waits and
// TurnRequest.WorkspaceRoots never advertises late-attached roots outside
// VisibleAtAdmission.
func (m *Manager) resolveTurnScopeFromBindingLocked(
	session *Session,
	turnEngine *engine.Engine,
	isolated bool,
	isScheduled bool,
	env *scheduledEnvironment,
	boundDir string,
	capturedScope ScopeBinding,
	capturedActiveFile string,
	captureErr error,
) (resolvedTurnScope, error) {
	var out resolvedTurnScope
	effectiveScopeRoot := session.ScopeRoot
	if isolated {
		effectiveScopeRoot = ""
	}
	if turnEngine != nil {
		if captureErr != nil {
			if effectiveScopeRoot != "" && strings.Contains(captureErr.Error(), "is no longer attached") {
				if isScheduled {
					return resolvedTurnScope{}, scheduleErrorf("scheduled workspace root %q is no longer attached", "定时任务使用的目录 %q 已从工作区移除", effectiveScopeRoot)
				}
				return resolvedTurnScope{}, scheduleErrorf("Project %q is no longer attached. Select a new AI scope.", "AI 作用范围 %q 已从工作区移除，请重新选择项目", effectiveScopeRoot)
			}
			return resolvedTurnScope{}, captureErr
		}
		if !capturedScope.Captured {
			return resolvedTurnScope{}, fmt.Errorf("%w: workspace scope binding was not captured", ErrSessionPolicyDrift)
		}
		if capturedScope.EngineRef != nil && capturedScope.EngineRef != turnEngine {
			return resolvedTurnScope{}, fmt.Errorf("%w: workspace scope binding engine mismatch", ErrSessionPolicyDrift)
		}
		if !isolated && (capturedScope.ScopeRoot != session.ScopeRoot || capturedScope.FollowActiveFile != session.FollowActiveFile) {
			return resolvedTurnScope{}, fmt.Errorf("%w: workspace scope changed before turn admission", ErrSessionPolicyDrift)
		}
		out.workspaceRoots = capturedScope.VisibleWorkspaceRoots()
		if !isolated && (!isScheduled || (env == nil && session.FollowActiveFile)) {
			out.activeFile = filterActiveFileToFrozenRoots(capturedActiveFile, out.workspaceRoots)
			if session.FollowActiveFile && len(out.workspaceRoots) > 1 {
				// Use the effective root frozen in capturedScope so late
				// active-file switches cannot redirect turn admission.
				if capturedScope.EffectiveRoot != "" {
					effectiveScopeRoot = capturedScope.EffectiveRoot
				} else {
					effectiveScopeRoot = out.workspaceRoots[0].Name
				}
			}
		}
	}
	resolvedScopeRoot, scopeErr := validateScopeRootInFrozenRoots(out.workspaceRoots, isolated, effectiveScopeRoot)
	if scopeErr != nil {
		if isScheduled {
			scopeErr = scheduleErrorf("scheduled workspace root %q is no longer attached", "定时任务使用的目录 %q 已从工作区移除", effectiveScopeRoot)
		}
		return resolvedTurnScope{}, scopeErr
	}
	out.scopeRoot = resolvedScopeRoot

	primaryRoot := rawFSPath(session.WorkspaceRoot)
	if primaryRoot == "" && boundDir != "" {
		primaryRoot = boundDir
	}
	if primaryRoot == "" && len(out.workspaceRoots) > 0 {
		primaryRoot = rawFSPath(out.workspaceRoots[0].Dir)
	}
	if primaryRoot == "" && turnEngine != nil {
		primaryRoot = rawFSPath(turnEngine.RootDir())
	}
	if env != nil && isolated && turnEngine != nil {
		primaryRoot = turnEngine.RootDir()
		out.scopeRoot = ""
	}
	out.primaryRoot = primaryRoot
	return out, nil
}

func (m *Manager) sendPromptInternal(opts sendPromptOptions) (retErr error) {
	var admitOnce sync.Once
	notifyAdmitted := func(err error) {
		if opts.onAdmitted == nil {
			return
		}
		admitOnce.Do(func() {
			opts.onAdmitted(err)
		})
	}
	defer func() {
		if retErr != nil {
			retErr = WrapPreBackendRejection(retErr)
			notifyAdmitted(retErr)
		}
	}()
	if m == nil {
		return errors.New("ai manager unavailable")
	}
	parent := opts.parent
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return err
	}
	session := opts.session
	backendID := opts.backendID
	attachments := opts.attachments
	forkCLI := opts.forkCLI
	finished := opts.finished
	env := opts.env
	deliveryID := strings.TrimSpace(opts.deliveryID)
	deliveryClaimToken := strings.TrimSpace(opts.claimToken)
	onDeliveryOutcome := opts.onDeliveryOutcome
	if ctxTok, ctxFn, ok := deliveryOutcomeFromContext(parent); ok {
		if deliveryClaimToken == "" {
			deliveryClaimToken = ctxTok
		}
		if onDeliveryOutcome == nil {
			onDeliveryOutcome = ctxFn
		}
	}
	expectedBackendInst := opts.expectedBackendInst
	hasExpectedBackendInst := opts.hasExpectedBackendInst || opts.expectedBackendInst != nil
	if ctxInst, ok := expectedBackendInstFromContext(parent); ok {
		expectedBackendInst = ctxInst
		hasExpectedBackendInst = true
	}
	expectedBackendID, hasExpectedBackendID := expectedBackendIDFromContext(parent)
	if !hasExpectedBackendID && (hasExpectedBackendInst || opts.hasExpectedModel || opts.hasExpectedContextEpoch) {
		expectedBackendID = strings.TrimSpace(backendID)
		hasExpectedBackendID = true
	}
	expectedModel := strings.TrimSpace(opts.expectedModel)
	hasExpectedModel := opts.hasExpectedModel
	if ctxModel, ok := expectedModelFromContext(parent); ok {
		expectedModel = ctxModel
		hasExpectedModel = true
	}
	expectedContextEpoch := opts.expectedContextEpoch
	hasExpectedContextEpoch := opts.hasExpectedContextEpoch
	if ctxEpoch, ok := expectedContextEpochFromContext(parent); ok {
		expectedContextEpoch = ctxEpoch
		hasExpectedContextEpoch = true
	}
	if finished != nil && !opts.allowUnscopedWait && (env == nil || env.service == nil || env.permission == "") {
		return errors.New("scheduled turn requires a guarded task environment")
	}
	prompt := strings.TrimSpace(opts.prompt)
	if session == nil || prompt == "" {
		return fmt.Errorf("prompt cannot be empty")
	}

	m.mu.RLock()
	closed := m.closed
	sessID := session.ID
	if !closed {
		if rt := m.sessions[sessID]; rt != nil && rt.Session != session {
			m.mu.RUnlock()
			return ErrSessionReplaced
		}
	}
	m.mu.RUnlock()
	if closed {
		return ErrManagerClosed
	}

	// P0-3: When the caller attached an immutable WorktreeDirPin (captured right
	// after worktree creation), verify physical directory identity (os.SameFile +
	// canonical path) and optional Git branch/gitdir/instance BEFORE
	// resolveEffectiveBoundWorkdir can stamp a replacement worktree onto session.
	dirPin, hasDirPin := WorktreeDirPinFromContext(parent)
	if hasDirPin && dirPin.Active() {
		if err := dirPin.Verify(); err != nil {
			return err
		}
		if rawExplicit := rawFSPath(opts.explicitWorkdir); rawExplicit != "" {
			if err := verifyPinnedPhysicalDir(rawExplicit, dirPin.CanonDir, dirPin.DirInfo); err != nil {
				return fmt.Errorf("%w: explicit workdir %q does not match pinned worktree directory (%v)", ErrWorktreeUnavailable, rawExplicit, err)
			}
		}
	}

	var boundDir string
	var wtInfo verifiedWorktreeInfo
	ownsEnv := false
	if env == nil {
		if opts.requireIdle {
			// Early rejection before touching worktrees or creating isolated engines;
			// all conditions are re-verified atomically under m.mu.Lock() below.
			m.mu.RLock()
			if m.closed {
				m.mu.RUnlock()
				return ErrManagerClosed
			}
			rt := m.sessions[sessID]
			if rt != nil && rt.Session != session {
				m.mu.RUnlock()
				return ErrSessionReplaced
			}
			running := (rt != nil && rt.Running) || m.hasActiveTurnForSessionLocked(sessID)
			provisional := deliveryID != "" && m.provisionalDeliveries[sessID][deliveryID] != 0
			dup := deliveryID != "" && (slices.Contains(session.AcceptedDeliveryIDs, deliveryID) ||
				(rt != nil && rt.Session != nil && slices.Contains(rt.Session.AcceptedDeliveryIDs, deliveryID)))
			wsForCheck := session.WorkspaceRoot
			if isEmptyFSPath(wsForCheck) && rt != nil && rt.Session != nil {
				wsForCheck = rt.Session.WorkspaceRoot
			}
			store := m.store
			m.mu.RUnlock()
			if dup {
				return ErrDeliveryAlreadyAccepted
			}
			if running || provisional {
				return ErrSessionBusy
			}
			if m.broker != nil && m.broker.BlockingCount(sessID) > 0 {
				return ErrSessionBlocked
			}
			if deliveryID != "" && store != nil {
				if m.HasAcceptedDelivery(sessID, deliveryID) {
					return ErrDeliveryAlreadyAccepted
				}
				if !isEmptyFSPath(wsForCheck) && store.hasProvisionalDelivery(wsForCheck, sessID, deliveryID) {
					return ErrSessionBusy
				}
			}
		}
		var needIsolated bool
		var err error
		boundDir, needIsolated, wtInfo, err = m.resolveEffectiveBoundWorkdir(session, opts.explicitWorkdir)
		if err != nil {
			return err
		}
		if finished == nil && !opts.isScheduled && !opts.requireIdle {
			// Fast path for queuing a follow-up onto an already-running
			// interactive session without spinning up a temporary engine.
			var preQueuePol SessionPolicyState
			var hasPreQueuePol bool
			if hasExpectedBackendID || hasExpectedModel {
				preQueuePol, hasPreQueuePol = m.LatestEffectivePolicy(sessID)
			}
			for fastAttempt := 0; fastAttempt < 4; fastAttempt++ {
				m.mu.RLock()
				fastRunning := !m.closed && m.sessions[sessID] != nil && m.sessions[sessID].Session == session && m.sessions[sessID].Running
				var fastScopeRoot string
				var fastFollow bool
				var fastScopeEpoch uint64
				var fastEng *engine.Engine
				var fastSelectedFolder string
				var fastIsolated bool
				if fastRunning {
					frt := m.sessions[sessID]
					fastScopeRoot = session.ScopeRoot
					fastFollow = session.FollowActiveFile
					fastScopeEpoch = session.ScopeEpoch
					if frt.localScopeEpoch > fastScopeEpoch {
						fastScopeEpoch = frt.localScopeEpoch
					}
					fastEng = frt.activeTurnEngine
					if fastEng == nil {
						fastEng = m.eng
					}
					fastSelectedFolder = m.selectedFolder
					fastIsolated = frt.isolated
				}
				m.mu.RUnlock()

				var fastScopeBinding ScopeBinding
				var fastScopeErr error
				if fastRunning {
					capScopeRoot, capFollow := fastScopeRoot, fastFollow
					if fastIsolated {
						capScopeRoot = ""
						capFollow = false
					}
					fastScopeBinding, fastScopeErr = m.captureScopeBinding(sessID, capScopeRoot, capFollow, fastScopeEpoch, fastEng, fastSelectedFolder)
				}

				m.mu.Lock()
				if m.closed {
					m.mu.Unlock()
					return ErrManagerClosed
				}
				if rt := m.sessions[sessID]; rt != nil {
					if rt.Session != session {
						m.mu.Unlock()
						return ErrSessionReplaced
					}
					if rt.Running {
						if rt.isCancelRequestedLocked() {
							m.mu.Unlock()
							return WrapPreBackendRejection(context.Canceled)
						}
						if rt.scheduled || rt.draining || rt.starting {
							m.mu.Unlock()
							return errScheduledBusy
						}
						curFastEpoch := session.ScopeEpoch
						if rt.localScopeEpoch > curFastEpoch {
							curFastEpoch = rt.localScopeEpoch
						}
						if !fastRunning || session.ScopeRoot != fastScopeRoot || session.FollowActiveFile != fastFollow || curFastEpoch != fastScopeEpoch {
							m.mu.Unlock()
							continue
						}
						if fastEng != nil && (fastScopeErr != nil || !fastScopeBinding.Captured) {
							m.mu.Unlock()
							if fastScopeErr == nil {
								fastScopeErr = fmt.Errorf("%w: failed to capture workspace scope binding", ErrSessionPolicyDrift)
							}
							return WrapPreBackendRejection(fastScopeErr)
						}
						if hasExpectedBackendID {
							curSessBID := strings.TrimSpace(session.BackendID)
							polAuth := hasPreQueuePol && preQueuePol.Initialized &&
								(preQueuePol.Deleted || preQueuePol.DeleteSeq > rt.coordDelSeq || preQueuePol.CommitSeq >= rt.coordCommitSeq)
							if polAuth && preQueuePol.Deleted {
								m.mu.Unlock()
								return WrapPreBackendRejection(ErrSessionReplaced)
							}
							if expectedBackendID == "" || strings.TrimSpace(backendID) != expectedBackendID ||
								(curSessBID != "" && curSessBID != expectedBackendID) ||
								(polAuth && preQueuePol.BackendID != "" && preQueuePol.BackendID != expectedBackendID) {
								m.mu.Unlock()
								return WrapPreBackendRejection(fmt.Errorf("%w: session backend changed before admission", ErrSessionPolicyDrift))
							}
						}
						if hasExpectedBackendInst && (expectedBackendInst == nil || m.backends[backendID] != expectedBackendInst) {
							m.mu.Unlock()
							return WrapPreBackendRejection(fmt.Errorf("%w: AI backend %q instance changed before admission", ErrSessionPolicyDrift, backendID))
						}
						if hasExpectedModel {
							polAuth := hasPreQueuePol && preQueuePol.Initialized &&
								(preQueuePol.Deleted || preQueuePol.DeleteSeq > rt.coordDelSeq || preQueuePol.CommitSeq >= rt.coordCommitSeq)
							if strings.TrimSpace(session.Model) != expectedModel ||
								(polAuth && preQueuePol.Model != "" && preQueuePol.Model != expectedModel) {
								m.mu.Unlock()
								return WrapPreBackendRejection(fmt.Errorf("%w: session model changed before admission", ErrSessionPolicyDrift))
							}
						}
						rt.enqueueWithOrigin(prompt, attachments, m.captureQueuedOriginLocked(rt, backendID, fastScopeBinding))
						m.mu.Unlock()
						m.notify()
						return nil
					}
				}
				if m.hasActiveTurnForSessionLocked(sessID) {
					m.mu.Unlock()
					return fmt.Errorf("%w (%w)", ErrSessionBusy, errScheduledBusy)
				}
				m.mu.Unlock()
				break
			}
		}
		if needIsolated {
			allowInitialStamp := rawFSPath(opts.explicitWorkdir) != "" || wtInfo.initialStamped
			env, err = m.prepareWorktreeEnvironmentWithWTInfo(session, backendID, boundDir, wtInfo, allowInitialStamp)
			if err != nil {
				return err
			}
			preserveRawEnvWorktreeBinding(env)
			ownsEnv = true
		} else if wtInfo.gitDir != "" && wtInfo.instanceID != "" && m.eng != nil {
			env, err = m.prepareHostWorktreeGuardEnvironment(session, backendID, wtInfo)
			if err != nil {
				return err
			}
			preserveRawEnvWorktreeBinding(env)
			ownsEnv = true
		}
	}

	closeOwnedEnv := func() {
		if ownsEnv && env != nil {
			env.close()
		}
	}

	if hasDirPin && dirPin.Active() {
		if env != nil && env.service != nil {
			env.service.applyWorktreeDirPin(dirPin)
			if err := env.service.verifyWorktreeBinding(); err != nil {
				closeOwnedEnv()
				return err
			}
		}
		if err := dirPin.Verify(); err != nil {
			closeOwnedEnv()
			return err
		}
	} else if rawExplicit := rawFSPath(opts.explicitWorkdir); rawExplicit != "" && env != nil && env.service != nil {
		env.service.bindPhysicalWorkdirPin(rawExplicit, "", nil, false)
	}

	// When an explicit workdir was supplied (e.g. SendPromptInWorktreeWait),
	// verify on the real filesystem BEFORE admission that the raw path and
	// resolved execution directory are the exact same directory object, and
	// that any directory distinct from hostRoot runs strictly isolated.
	if rawExplicit := rawFSPath(opts.explicitWorkdir); rawExplicit != "" {
		execDir := boundDir
		if env != nil && env.isolated && env.service != nil {
			execDir = env.service.RootDir()
		}
		rawInfo, rawErr := os.Stat(rawExplicit)
		execInfo, execErr := os.Stat(execDir)
		if rawErr != nil || !rawInfo.IsDir() || execErr != nil || !execInfo.IsDir() || !os.SameFile(rawInfo, execInfo) {
			closeOwnedEnv()
			return fmt.Errorf("%w: explicit workdir %q does not match execution directory %q", ErrWorktreeUnavailable, rawExplicit, execDir)
		}
		if m.eng != nil {
			hostRoot := rawFSPath(m.eng.RootDir())
			if hostRoot != "" && !sameCanonicalWorkspaceDir(rawExplicit, hostRoot) && (env == nil || !env.isolated) {
				closeOwnedEnv()
				return fmt.Errorf("%w: explicit workdir %q differs from host root %q without isolation", ErrWorktreeUnavailable, rawExplicit, hostRoot)
			}
		}
	}

	// Sample process-wide file coordinator baseline (and for delivery turns,
	// acquire coord.mu BEFORE m.mu to perform atomic process-wide receipt dedup,
	// provisional reservation, and stale-history merge before any mutation or save).
	// Global lock ordering: m.saveMu -> st.saveMu -> coord.mu -> m.mu -> windowsSessionFiles.
	var attachCoordCommitSeq, attachCoordDelSeq uint64
	var attachHasCoordBase bool
	var attachCoordPathKey string
	var deliveryCoord *sessionFileCoord
	var deliveryCoordFile string
	var deliveryCoordToken uint64
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		closeOwnedEnv()
		return ErrManagerClosed
	}
	curSessID := session.ID
	curWSRoot := session.WorkspaceRoot
	storeForCoord := m.store
	existingAttachRT := m.sessions[curSessID]
	if existingAttachRT != nil && existingAttachRT.Session != session {
		m.mu.RUnlock()
		closeOwnedEnv()
		return ErrSessionReplaced
	}
	needAttachResolve := storeForCoord != nil && !isEmptyFSPath(curWSRoot) && strings.TrimSpace(curSessID) != "" &&
		(existingAttachRT == nil || existingAttachRT.coordPathKey == "")
	var attachSnapCopy Session
	if needAttachResolve {
		attachSnapCopy = cloneSession(session)
	}
	m.mu.RUnlock()
	if storeForCoord != nil && !isEmptyFSPath(curWSRoot) && strings.TrimSpace(curSessID) != "" {
		deliveryCoordFile = storeForCoord.resolveExistingOrPrimaryPath(curWSRoot, curSessID)
		attachCoordPathKey = sessionFileCoordKey(deliveryCoordFile)
		if deliveryID != "" {
			deliveryCoord = sessionFileCoordFor(deliveryCoordFile)
		} else if needAttachResolve {
			attachCoordPathKey, attachCoordCommitSeq, attachCoordDelSeq, attachHasCoordBase = storeForCoord.resolveAttachCoordBaseline(curWSRoot, curSessID, session, &attachSnapCopy)
		}
	}

	releaseCoordProvisional := func() {
		if deliveryCoord != nil && deliveryCoordToken != 0 && deliveryID != "" {
			deliveryCoord.releaseProvisional(deliveryID, deliveryCoordToken)
		}
	}

	coordLocked := false
	unlockCoord := func() {
		if coordLocked && deliveryCoord != nil {
			deliveryCoord.mu.Unlock()
			coordLocked = false
		}
	}
	defer unlockCoord()

	var preAdmitPol SessionPolicyState
	var hasPreAdmitPol bool
	if hasExpectedBackendID || hasExpectedModel {
		preAdmitPol, hasPreAdmitPol = m.LatestEffectivePolicy(curSessID)
	}

	// Capture ScopeBinding and ActiveFile strictly OUTSIDE Manager.mu and
	// coord.mu so physical RootIdentity snapshots (os.Stat / EvalSymlinks /
	// ResolveGitDir / ActiveContext) never execute under lock.
	var preScopeBinding ScopeBinding
	var preActiveFile string
	var preScopeErr error
	var preScopeEng *engine.Engine
	{
		m.mu.RLock()
		preScopeEng = m.eng
		if env != nil && env.service != nil {
			preScopeEng = env.service.Engine
		}
		preSelectedFolder := m.selectedFolder
		preScopeRoot := session.ScopeRoot
		preFollow := session.FollowActiveFile
		preScopeEpoch := session.ScopeEpoch
		if existingAttachRT != nil && existingAttachRT.localScopeEpoch > preScopeEpoch {
			preScopeEpoch = existingAttachRT.localScopeEpoch
		}
		preIsolated := env != nil && env.isolated
		if preIsolated {
			preScopeRoot = ""
			preFollow = false
		}
		preWantActiveFile := !preIsolated && (!opts.isScheduled || (env == nil && preFollow))
		m.mu.RUnlock()
		preScopeBinding, preActiveFile, preScopeErr = m.captureScopeAndActiveFile(parent, preScopeRoot, preFollow, preScopeEpoch, preScopeEng, preSelectedFolder, preWantActiveFile)
	}

	var preReadDisk *Session
	var preReadNotExist bool
	if deliveryID != "" && deliveryCoord != nil {
		deliveryCoord.mu.Lock()
		coordLocked = true
		attachCoordCommitSeq = deliveryCoord.commitSeq
		attachCoordDelSeq = deliveryCoord.deleteSeq
		if !deliveryCoord.diskReceiptsSynced {
			if raw, rErr := readSessionFile(deliveryCoordFile); rErr == nil {
				if ds, dErr := decodeStoredSession(raw); dErr == nil && ds != nil {
					deliveryCoord.setAcceptedDeliveriesLocked(ds.AcceptedDeliveryIDs)
					deliveryCoord.lastSyncedInfo, _ = statSessionFile(deliveryCoordFile)
					preReadDisk = ds
				}
			} else if errors.Is(rErr, os.ErrNotExist) {
				preReadNotExist = true
				deliveryCoord.setAcceptedDeliveriesLocked(nil)
				deliveryCoord.lastSyncedInfo = nil
			}
		}
		if deliveryCoord.hasAcceptedDeliveryLocked(deliveryID) {
			unlockCoord()
			closeOwnedEnv()
			return ErrDeliveryAlreadyAccepted
		}
		if deliveryCoord.hasProvisionalDeliveryLocked(deliveryID) {
			unlockCoord()
			closeOwnedEnv()
			return ErrSessionBusy
		}
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		unlockCoord()
		closeOwnedEnv()
		return ErrManagerClosed
	}
	isolated := env != nil && env.isolated
	effectiveDir := boundDir
	if isolated && env != nil && env.service != nil {
		effectiveDir = env.service.RootDir()
	} else if effectiveDir == "" {
		if s := rawFSPath(session.BoundWorkdir); s != "" {
			effectiveDir = s
		} else if s := rawFSPath(session.WorkspaceRoot); s != "" {
			effectiveDir = s
		} else if m.eng != nil {
			effectiveDir = rawFSPath(m.eng.RootDir())
		}
	}
	incomingCanonDir := ""
	if !isEmptyFSPath(effectiveDir) {
		incomingCanonDir = canonicalSchedulePath(effectiveDir)
	}

	rt, ok := m.sessions[session.ID]
	if ok && rt.Session != session {
		// Reject stale *Session pointers immediately under m.mu BEFORE
		// merging delivery history, queuing, mutating session, or touching
		// disk so a stale handle can NEVER borrow a reloaded runtime's
		// coordCommitSeq or roll back newer disk history / ForceReadOnly.
		m.mu.Unlock()
		unlockCoord()
		closeOwnedEnv()
		return ErrSessionReplaced
	}
	if deliveryID != "" && deliveryCoord != nil {
		if deliveryCoord.policy.Deleted {
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return ErrSessionReplaced
		}
		var expectedDelSeq, expectedCommitSeq uint64
		var hasBase bool
		if ok && rt.coordPathKey != "" && rt.coordPathKey == attachCoordPathKey {
			expectedDelSeq = rt.coordDelSeq
			expectedCommitSeq = rt.coordCommitSeq
			hasBase = rt.hasCoordBase
		} else if session.hasLoadedCoord && session.loadedCoordPath != "" && session.loadedCoordPath == attachCoordPathKey {
			expectedDelSeq = session.loadedDeleteSeq
			expectedCommitSeq = session.loadedCommitSeq
			hasBase = true
		} else if ptrVer, found := deliveryCoord.lookupPtrProvenanceLocked(session); found {
			expectedDelSeq = ptrVer.deleteSeq
			expectedCommitSeq = ptrVer.commitSeq
			hasBase = true
		} else if deliveryCoord.deleteSeq > 0 || deliveryCoord.policy.Deleted {
			expectedDelSeq = 0
			expectedCommitSeq = 0
			hasBase = true
		} else if deliveryCoord.commitSeq > 0 {
			expectedDelSeq = 0
			expectedCommitSeq = 0
			hasBase = true
		} else {
			expectedDelSeq = 0
			expectedCommitSeq = 0
			hasBase = false
		}
		if attachCoordDelSeq != expectedDelSeq {
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return ErrSessionReplaced
		}
		diskNeedsMerge := attachCoordCommitSeq != expectedCommitSeq
		if !diskNeedsMerge && !hasBase && !preReadNotExist {
			if _, stErr := statSessionFile(deliveryCoordFile); stErr == nil {
				diskNeedsMerge = true
			}
		}
		if !diskNeedsMerge && deliveryCoord.lastSyncedInfo != nil && !preReadNotExist {
			if curInfo, stErr := statSessionFile(deliveryCoordFile); stErr == nil && !sameSessionFileStat(deliveryCoord.lastSyncedInfo, curInfo) {
				diskNeedsMerge = true
			}
		}
		if diskNeedsMerge {
			diskSess := preReadDisk
			var rErr error
			if diskSess == nil && !preReadNotExist {
				var raw []byte
				raw, rErr = readSessionFile(deliveryCoordFile)
				if rErr == nil {
					diskSess, rErr = decodeStoredSession(raw)
				}
			}
			switch {
			case preReadNotExist || errors.Is(rErr, os.ErrNotExist):
				if hasBase && len(session.Messages) > 0 {
					m.mu.Unlock()
					unlockCoord()
					closeOwnedEnv()
					return ErrSessionVersionConflict
				}
				if ok && rt.coordPathKey == attachCoordPathKey {
					rt.coordCommitSeq = attachCoordCommitSeq
					rt.hasCoordBase = false
				}
				session.loadedCoordPath = attachCoordPathKey
				session.loadedCommitSeq = attachCoordCommitSeq
				session.loadedDeleteSeq = attachCoordDelSeq
				session.hasLoadedCoord = false
			case rErr != nil || diskSess == nil || diskSess.ID != session.ID:
				m.mu.Unlock()
				unlockCoord()
				closeOwnedEnv()
				return ErrSessionVersionConflict
			default:
				deliveryCoord.setAcceptedDeliveriesLocked(diskSess.AcceptedDeliveryIDs)
				deliveryCoord.lastSyncedInfo, _ = statSessionFile(deliveryCoordFile)
				if slices.Contains(diskSess.AcceptedDeliveryIDs, deliveryID) {
					m.mu.Unlock()
					unlockCoord()
					closeOwnedEnv()
					return ErrDeliveryAlreadyAccepted
				}
				if !sessionBindingCompatibleForDeliveryMerge(session, diskSess, backendID, m.backends[backendID]) {
					m.mu.Unlock()
					unlockCoord()
					closeOwnedEnv()
					return ErrSessionVersionConflict
				}
				mergeNewerDiskHistoryIntoSessionLocked(session, diskSess, attachCoordPathKey, attachCoordCommitSeq, attachCoordDelSeq)
				if ok && rt.Session != nil && rt.Session != session {
					mergeNewerDiskHistoryIntoSessionLocked(rt.Session, diskSess, attachCoordPathKey, attachCoordCommitSeq, attachCoordDelSeq)
				}
				if ok {
					rt.coordPathKey = attachCoordPathKey
					rt.coordCommitSeq = attachCoordCommitSeq
					rt.coordDelSeq = attachCoordDelSeq
					rt.hasCoordBase = true
					rt.msgRev++
				}
			}
		}
	}

	effectiveMode, effectiveApproval, incomingReadOnly := effectiveTurnPolicy(session)
	incomingWritable := !incomingReadOnly
	drainingSameSess := m.hasActiveTurnForSessionLocked(session.ID)
	if opts.requireIdle {
		if deliveryID != "" {
			if slices.Contains(session.AcceptedDeliveryIDs, deliveryID) ||
				(ok && rt.Session != nil && slices.Contains(rt.Session.AcceptedDeliveryIDs, deliveryID)) {
				m.mu.Unlock()
				closeOwnedEnv()
				return ErrDeliveryAlreadyAccepted
			}
			if m.provisionalDeliveries[session.ID][deliveryID] != 0 {
				m.mu.Unlock()
				closeOwnedEnv()
				return ErrSessionBusy
			}
		}
		if (ok && rt.Running) || drainingSameSess {
			m.mu.Unlock()
			closeOwnedEnv()
			return ErrSessionBusy
		}
		if m.broker != nil && m.broker.BlockingCount(session.ID) > 0 {
			m.mu.Unlock()
			closeOwnedEnv()
			return ErrSessionBlocked
		}
	} else if ok && rt.Running {
		if rt.isCancelRequestedLocked() {
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return WrapPreBackendRejection(context.Canceled)
		}
		if rt.scheduled || rt.draining || rt.starting || finished != nil {
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return errScheduledBusy
		}
		if hasExpectedBackendID {
			curSessBID := strings.TrimSpace(session.BackendID)
			polAuth := hasPreAdmitPol && preAdmitPol.Initialized &&
				(preAdmitPol.Deleted || preAdmitPol.DeleteSeq > rt.coordDelSeq || preAdmitPol.CommitSeq >= rt.coordCommitSeq)
			if polAuth && preAdmitPol.Deleted {
				m.mu.Unlock()
				unlockCoord()
				closeOwnedEnv()
				return WrapPreBackendRejection(ErrSessionReplaced)
			}
			if expectedBackendID == "" || strings.TrimSpace(backendID) != expectedBackendID ||
				(curSessBID != "" && curSessBID != expectedBackendID) ||
				(polAuth && preAdmitPol.BackendID != "" && preAdmitPol.BackendID != expectedBackendID) {
				m.mu.Unlock()
				unlockCoord()
				closeOwnedEnv()
				return WrapPreBackendRejection(fmt.Errorf("%w: session backend changed before admission", ErrSessionPolicyDrift))
			}
		}
		if hasExpectedBackendInst && (expectedBackendInst == nil || m.backends[backendID] != expectedBackendInst) {
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return WrapPreBackendRejection(fmt.Errorf("%w: AI backend %q instance changed before admission", ErrSessionPolicyDrift, backendID))
		}
		if hasExpectedModel {
			polAuth := hasPreAdmitPol && preAdmitPol.Initialized &&
				(preAdmitPol.Deleted || preAdmitPol.DeleteSeq > rt.coordDelSeq || preAdmitPol.CommitSeq >= rt.coordCommitSeq)
			if strings.TrimSpace(session.Model) != expectedModel ||
				(polAuth && preAdmitPol.Model != "" && preAdmitPol.Model != expectedModel) {
				m.mu.Unlock()
				unlockCoord()
				closeOwnedEnv()
				return WrapPreBackendRejection(fmt.Errorf("%w: session model changed before admission", ErrSessionPolicyDrift))
			}
		}
		wantQueueScopeRoot := session.ScopeRoot
		wantQueueFollow := session.FollowActiveFile
		if rt.isolated {
			wantQueueScopeRoot = ""
			wantQueueFollow = false
		}
		if preScopeEng != nil && (preScopeErr != nil || !preScopeBinding.Captured ||
			preScopeBinding.ScopeRoot != wantQueueScopeRoot || preScopeBinding.FollowActiveFile != wantQueueFollow) {
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			errToReturn := preScopeErr
			if errToReturn == nil {
				errToReturn = fmt.Errorf("%w: workspace scope changed before enqueue admission", ErrSessionPolicyDrift)
			}
			return WrapPreBackendRejection(errToReturn)
		}
		queueScope := preScopeBinding.Clone()
		rt.enqueueWithOrigin(prompt, attachments, m.captureQueuedOriginLocked(rt, backendID, queueScope))
		m.mu.Unlock()
		unlockCoord()
		closeOwnedEnv()
		m.notify()
		return nil
	} else if drainingSameSess {
		// Previous turn for this session was detached (e.g. via PutSession)
		// but its backend has not finished draining yet.
		m.mu.Unlock()
		closeOwnedEnv()
		return fmt.Errorf("%w (%w)", ErrSessionBusy, errScheduledBusy)
	}

	if opts.isScheduled && !isolated {
		// Preserve foreground priority when a non-isolated scheduled task starts.
		if m.anyRunningLocked() {
			m.mu.Unlock()
			closeOwnedEnv()
			return errScheduledBusy
		}
	} else if (finished != nil || strings.TrimSpace(session.TargetID) != "") && !opts.isScheduled && incomingWritable {
		// Blocking turns and target-bound Live sessions: read-only sessions may
		// run concurrently on the same repo (e.g. delegated read-only subagent
		// while parent is active), and writable sessions on distinct canonical
		// workdirs (e.g. isolated worktrees) may run concurrently. Concurrent
		// writable turns targeting the same canonical workdir remain mutually
		// exclusive — including turns that are still draining after PutSession.
		for id, active := range m.sessions {
			if id == session.ID || !active.Running || active.scheduled || !active.activeWritable {
				continue
			}
			sameDir := incomingCanonDir == "" || active.activeWorkdir == "" ||
				incomingCanonDir == active.activeWorkdir ||
				sameCanonicalWorkspaceDir(incomingCanonDir, active.activeWorkdir)
			if sameDir {
				m.mu.Unlock()
				closeOwnedEnv()
				if opts.requireIdle {
					return ErrSessionBusy
				}
				return errScheduledBusy
			}
		}
		for _, exec := range m.activeTurns {
			if exec == nil || exec.scheduled || !exec.writable {
				continue
			}
			sameDir := incomingCanonDir == "" || exec.workdir == "" ||
				incomingCanonDir == exec.workdir ||
				sameCanonicalWorkspaceDir(incomingCanonDir, exec.workdir)
			if sameDir {
				liveRT := m.sessions[exec.sessionID]
				isLive := liveRT != nil && liveRT.Running && liveRT.turnEpoch == exec.turnEpoch
				m.mu.Unlock()
				closeOwnedEnv()
				if opts.requireIdle {
					return ErrSessionBusy
				}
				if !isLive {
					return fmt.Errorf("%w (%w)", ErrSessionBusy, errScheduledBusy)
				}
				return errScheduledBusy
			}
		}
	} else if !opts.isScheduled && incomingWritable {
		// Even for non-blocking, untargeted writable turns, do not overlap with
		// a detached draining writable turn on the same canonical workdir.
		for _, exec := range m.activeTurns {
			if !m.detachedWriterLocked(exec) {
				continue
			}
			sameDir := incomingCanonDir == "" || exec.workdir == "" ||
				incomingCanonDir == exec.workdir ||
				sameCanonicalWorkspaceDir(incomingCanonDir, exec.workdir)
			if sameDir {
				m.mu.Unlock()
				closeOwnedEnv()
				return fmt.Errorf("%w (%w)", ErrSessionBusy, errScheduledBusy)
			}
		}
	}

	var rtCoordCommitSeq, rtCoordDelSeq uint64
	if ok && rt != nil {
		rtCoordCommitSeq = rt.coordCommitSeq
		rtCoordDelSeq = rt.coordDelSeq
	} else if session.hasLoadedCoord {
		rtCoordCommitSeq = session.loadedCommitSeq
		rtCoordDelSeq = session.loadedDeleteSeq
	}
	preAdmitPolAuth := hasPreAdmitPol && preAdmitPol.Initialized &&
		(preAdmitPol.Deleted || preAdmitPol.DeleteSeq > rtCoordDelSeq || preAdmitPol.CommitSeq >= rtCoordCommitSeq)
	if hasExpectedBackendID {
		curSessBID := strings.TrimSpace(session.BackendID)
		if preAdmitPolAuth && preAdmitPol.Deleted {
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return WrapPreBackendRejection(ErrSessionReplaced)
		}
		if expectedBackendID == "" || strings.TrimSpace(backendID) != expectedBackendID ||
			(curSessBID != "" && curSessBID != expectedBackendID) ||
			(preAdmitPolAuth && preAdmitPol.BackendID != "" && preAdmitPol.BackendID != expectedBackendID) {
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return WrapPreBackendRejection(fmt.Errorf("%w: session backend %q does not match expected %q before admission", ErrSessionPolicyDrift, curSessBID, expectedBackendID))
		}
		if deliveryCoord != nil && coordLocked && deliveryCoord.policy.Initialized {
			if deliveryCoord.policy.Deleted {
				m.mu.Unlock()
				unlockCoord()
				closeOwnedEnv()
				return WrapPreBackendRejection(ErrSessionReplaced)
			}
			if deliveryCoord.policy.BackendID != "" && deliveryCoord.policy.BackendID != expectedBackendID {
				polBID := deliveryCoord.policy.BackendID
				m.mu.Unlock()
				unlockCoord()
				closeOwnedEnv()
				return WrapPreBackendRejection(fmt.Errorf("%w: persisted session backend %q does not match expected %q before admission", ErrSessionPolicyDrift, polBID, expectedBackendID))
			}
		}
	}
	rawBackend := m.backends[backendID]
	if hasExpectedBackendInst && (expectedBackendInst == nil || rawBackend != expectedBackendInst) {
		m.mu.Unlock()
		unlockCoord()
		closeOwnedEnv()
		return WrapPreBackendRejection(fmt.Errorf("%w: AI backend %q instance changed before admission", ErrSessionPolicyDrift, backendID))
	}
	if hasExpectedModel {
		if !sameEffectiveModel(session.Model, expectedModel) ||
			(preAdmitPolAuth && !sameEffectiveModel(preAdmitPol.Model, expectedModel) && (preAdmitPol.Model != "" || preAdmitPol.CommitSeq > rtCoordCommitSeq)) {
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return WrapPreBackendRejection(fmt.Errorf("%w: session model changed before admission", ErrSessionPolicyDrift))
		}
		if deliveryCoord != nil && coordLocked && deliveryCoord.policy.Initialized &&
			!sameEffectiveModel(deliveryCoord.policy.Model, expectedModel) &&
			(deliveryCoord.policy.Model != "" || deliveryCoord.policy.CommitSeq > rtCoordCommitSeq) {
			polModel := deliveryCoord.policy.Model
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return WrapPreBackendRejection(fmt.Errorf("%w: persisted session model %q does not match expected %q before admission", ErrSessionPolicyDrift, polModel, expectedModel))
		}
	}
	if hasExpectedContextEpoch {
		actualEpoch := session.ContextEpoch
		if actualEpoch != expectedContextEpoch ||
			(preAdmitPolAuth && preAdmitPol.ContextEpoch != expectedContextEpoch) {
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return WrapPreBackendRejection(fmt.Errorf("%w: session context epoch changed before admission (got %d, want %d)", ErrSessionPolicyDrift, actualEpoch, expectedContextEpoch))
		}
		if deliveryCoord != nil && coordLocked && deliveryCoord.policy.Initialized && deliveryCoord.policy.ContextEpoch != expectedContextEpoch {
			polEpoch := deliveryCoord.policy.ContextEpoch
			m.mu.Unlock()
			unlockCoord()
			closeOwnedEnv()
			return WrapPreBackendRejection(fmt.Errorf("%w: persisted session context epoch %d does not match expected %d before admission", ErrSessionPolicyDrift, polEpoch, expectedContextEpoch))
		}
	}
	if opts.fromAsyncDequeue && session.BackendID != "" && backendID != "" && session.BackendID != backendID {
		actualBID := session.BackendID
		m.mu.Unlock()
		unlockCoord()
		closeOwnedEnv()
		return WrapPreBackendRejection(fmt.Errorf("%w: session backend switched from %q to %q before queued follow-up admission", ErrSessionPolicyDrift, backendID, actualBID))
	}
	backend := rawBackend
	turnEngine := m.eng
	if env != nil {
		turnEngine = env.service.Engine
		if !opts.isScheduled && env.service != nil {
			env.service.beforeToolWrite = m.checkBeforeToolWrite
		}
		switch b := backend.(type) {
		case scheduledDirectBackend:
			backend = b.withScheduledTools(env.service)
		case *ClaudeCLIBackend, *ACPBackend:
			if env.server == nil {
				m.mu.Unlock()
				closeOwnedEnv()
				return errors.New("scheduled backend changed before its tool endpoint was ready")
			}
		default:
			if env.isolated || opts.isScheduled {
				m.mu.Unlock()
				closeOwnedEnv()
				return fmt.Errorf("AI backend %q cannot execute this guarded task", backendID)
			}
		}
	}
	if backend == nil && (finished == nil || opts.requireIdle) {
		m.mu.Unlock()
		closeOwnedEnv()
		return fmt.Errorf("未找到 AI 后端 %q", backendID)
	}
	activeBackendID := backendID
	if backend != nil {
		activeBackendID = backend.ID()
	}
	activeBackendInst := rawBackend
	activeBackendGen := m.backendGen[activeBackendID]
	activeModel := strings.TrimSpace(session.Model)

	// Synchronously resolve and validate ScopeRoot BEFORE mutating
	// AcceptedDeliveryIDs, Messages, or rt.Running so detached secondary
	// workspace roots fail closed before any delivery ACK or goroutine launch.
	turnScope, scopeErr := m.resolveTurnScopeFromBindingLocked(session, turnEngine, isolated, opts.isScheduled, env, boundDir, preScopeBinding, preActiveFile, preScopeErr)
	if scopeErr != nil {
		m.mu.Unlock()
		unlockCoord()
		closeOwnedEnv()
		return scopeErr
	}
	if env != nil && !isolated && !opts.isScheduled && env.service != nil {
		env.service.req.ScopeRoot = turnScope.scopeRoot
		env.service.req.WorkspaceRoots = turnScope.workspaceRoots
	}

	if !ok {
		rtCommitSeq := attachCoordCommitSeq
		rtDelSeq := attachCoordDelSeq
		rtHasBase := attachHasCoordBase
		if session.hasLoadedCoord && session.loadedCoordPath != "" && attachCoordPathKey != "" && session.loadedCoordPath == attachCoordPathKey {
			rtCommitSeq = session.loadedCommitSeq
			rtDelSeq = session.loadedDeleteSeq
			rtHasBase = true
		}
		rt = &SessionRuntime{
			Session:        session,
			coordCommitSeq: rtCommitSeq,
			coordDelSeq:    rtDelSeq,
			hasCoordBase:   rtHasBase,
			coordPathKey:   attachCoordPathKey,
		}
		rt.sessionEpoch.Store(m.allocSessionEpochLocked())
		m.sessions[session.ID] = rt
	} else if rt.coordPathKey == "" && attachCoordPathKey != "" {
		if session.hasLoadedCoord && session.loadedCoordPath == attachCoordPathKey {
			rt.coordCommitSeq = session.loadedCommitSeq
			rt.coordDelSeq = session.loadedDeleteSeq
			rt.hasCoordBase = true
		} else {
			rt.coordCommitSeq = attachCoordCommitSeq
			rt.coordDelSeq = attachCoordDelSeq
			rt.hasCoordBase = attachHasCoordBase
		}
		rt.coordPathKey = attachCoordPathKey
	}
	turnSessEpoch := ensureSessionEpochLocked(rt)
	turnDelEpoch := m.sessionDeleteEpoch[session.ID]

	// Capture the pre-batch session snapshot BEFORE recording derived title,
	// backend metadata, or user+assistant messages so a detached rollback can
	// atomically restore disk if no newer external save/delete superseded it.
	preBatchSnap := cloneSession(session)

	if session.ForceReadOnly {
		session.Mode = effectiveMode
		session.Approval = effectiveApproval
		if rt.Session != nil && rt.Session != session {
			rt.Session.ForceReadOnly = true
			rt.Session.Mode = effectiveMode
			rt.Session.Approval = effectiveApproval
		}
	}

	if isolated && !opts.isScheduled && boundDir != "" {
		cleanBound := safeCleanFSPath(boundDir)
		if isEmptyFSPath(session.BoundRepoRoot) && !isEmptyFSPath(session.WorkspaceRoot) &&
			!sameCanonicalWorkspaceDir(session.WorkspaceRoot, cleanBound) {
			session.BoundRepoRoot = safeCleanFSPath(session.WorkspaceRoot)
		}
		session.BoundWorkdir = cleanBound
		if rt.Session != nil && rt.Session != session {
			rt.Session.BoundWorkdir = cleanBound
			if isEmptyFSPath(rt.Session.BoundRepoRoot) {
				rt.Session.BoundRepoRoot = session.BoundRepoRoot
			}
		}
	}
	if env != nil && env.isolated && (env.boundWorktreeGitDir != "" || env.boundWorktreeInstanceID != "") {
		applyEnvWorktreeBinding := func(target *Session) {
			if target == nil {
				return
			}
			target.BoundIsWorktree = true
			if !isEmptyFSPath(env.boundWorktreeDir) {
				target.BoundWorkdir = safeCleanFSPath(env.boundWorktreeDir)
			}
			if !isEmptyFSPath(env.boundRepoRoot) {
				target.BoundRepoRoot = safeCleanFSPath(env.boundRepoRoot)
			}
			if env.boundWorktreeGitDir != "" {
				target.BoundWorktreeGitDir = env.boundWorktreeGitDir
			}
			if env.boundWorktreeInstanceID != "" {
				target.BoundWorktreeInstanceID = env.boundWorktreeInstanceID
			}
			if env.boundWorktreeDetached {
				target.BoundWorktreeDetached = true
				target.BoundWorktreeBranch = ""
			} else if !target.BoundWorktreeDetached && env.boundWorktreeBranch != "" {
				target.BoundWorktreeBranch = env.boundWorktreeBranch
			}
		}
		applyEnvWorktreeBinding(session)
		if rt.Session != nil && rt.Session != session {
			applyEnvWorktreeBinding(rt.Session)
		}
	}
	if wtInfo.gitDir != "" {
		applyWTInfo := func(target *Session) {
			if target == nil {
				return
			}
			target.BoundIsWorktree = true
			if !isEmptyFSPath(wtInfo.workdir) {
				target.BoundWorkdir = safeCleanFSPath(wtInfo.workdir)
			} else if boundDir != "" && isEmptyFSPath(target.BoundWorkdir) {
				target.BoundWorkdir = safeCleanFSPath(boundDir)
			}
			if !isEmptyFSPath(wtInfo.repoRoot) && isEmptyFSPath(target.BoundRepoRoot) {
				target.BoundRepoRoot = safeCleanFSPath(wtInfo.repoRoot)
			}
			target.BoundWorktreeGitDir = wtInfo.gitDir
			if wtInfo.instanceID != "" {
				target.BoundWorktreeInstanceID = wtInfo.instanceID
			}
			if wtInfo.detached {
				target.BoundWorktreeDetached = true
				target.BoundWorktreeBranch = ""
			} else if !target.BoundWorktreeDetached && target.BoundWorktreeBranch == "" && wtInfo.branch != "" {
				target.BoundWorktreeBranch = wtInfo.branch
			}
		}
		applyWTInfo(session)
		if rt.Session != nil && rt.Session != session {
			applyWTInfo(rt.Session)
		}
	}

	// Do NOT append deliveryID to session.AcceptedDeliveryIDs before post-notify
	// admission completes; record an in-memory provisional reservation only so
	// snapshotting/cloning/closing during m.notify() can NEVER leak an unaccepted
	// receipt onto memory or disk.

	prevTitle := session.Title
	prevBackendID := session.BackendID
	prevBackendKind := session.BackendKind
	prevUpdatedAt := session.UpdatedAt
	prevPlanSteps := slices.Clone(session.PlanSteps)
	prevPlanIntro := session.PlanIntro
	prevMsgLen := len(session.Messages)

	now := time.Now()
	derivedTitle := ""
	if len(session.Messages) == 0 && (session.Title == "" || session.Title == "新对话") {
		derivedTitle = DeriveTitleFromPrompt(prompt)
		session.Title = derivedTitle
	}
	if backend != nil {
		if session.BackendID != "" && session.BackendID != backend.ID() {
			delete(m.mcpRuntime, session.ID)
		}
		session.BackendID = backend.ID()
		session.BackendKind = backend.Kind()
	}
	session.UpdatedAt = now
	initialOriginScope := preScopeBinding.Clone()
	if initialOriginScope.Captured {
		curScopeEpoch := session.ScopeEpoch
		if rt.localScopeEpoch > curScopeEpoch {
			curScopeEpoch = rt.localScopeEpoch
		}
		initialOriginScope.ScopeEpoch = curScopeEpoch
	}
	initialOrigin := m.captureQueuedOriginLocked(rt, activeBackendID, initialOriginScope)
	var initialBatchItems []QueuedItem
	if len(opts.queuedBatch) > 0 {
		initialBatchItems = make([]QueuedItem, len(opts.queuedBatch))
		for i, q := range opts.queuedBatch {
			q.Attachments = slices.Clone(q.Attachments)
			initialBatchItems[i] = QueuedItem{
				Prompt: q,
				Seq:    queuedPromptSeq.Add(1),
				Origin: initialOrigin,
			}
		}
	} else {
		seq := queuedPromptSeq.Add(1)
		initialBatchItems = []QueuedItem{{
			Prompt: QueuedPrompt{
				ID:          fmt.Sprintf("q-%d-%d", now.UnixNano(), seq),
				Text:        prompt,
				Attachments: slices.Clone(attachments),
				QueuedAt:    now,
			},
			Seq:    seq,
			Origin: initialOrigin,
		}}
	}

	// Snapshot prior history BEFORE appending this turn (for API backends or CLI handoff).
	session.attachLegacyPlan()
	historyCopy := cloneMessages(session.Messages)

	turnID := fmt.Sprintf("turn-%d-%d", now.UnixNano(), queuedPromptSeq.Add(1))
	checkpointID := ""
	if !isolated && turnEngine != nil && backend != nil && incomingWritable {
		if env != nil {
			// The per-run service receives independent IPC contexts for
			// native tools. Bind those to the same turn as direct calls.
			if opts.isScheduled {
				checkpointID = turnEngine.BeginTaskCheckpoint(session.ID, turnID, DeriveTitleFromPrompt(prompt))
			} else {
				checkpointID = turnEngine.BeginCheckpointTurn(session.ID, turnID, DeriveTitleFromPrompt(prompt))
			}
			cpID := checkpointID
			env.service.checkpoint.Store(&cpID)
		} else {
			checkpointID = turnEngine.BeginCheckpointTurn(session.ID, turnID, DeriveTitleFromPrompt(prompt))
		}
	}

	userMsg := Message{
		ID:           "u-" + turnID,
		Role:         "user",
		Text:         prompt,
		Attachments:  append([]ContextAttachment(nil), attachments...),
		CheckpointID: checkpointID,
		Done:         true,
		CreatedAt:    now,
	}
	asstMsg := Message{
		ID:        "a-" + turnID,
		Role:      "assistant",
		CreatedAt: now,
	}
	session.PlanSteps = nil
	session.PlanIntro = ""
	session.Messages = append(session.Messages, userMsg, asstMsg)
	rt.msgRev++
	asstIdx := len(session.Messages) - 1

	ctx, cancel := context.WithCancel(parent)
	var unwatchEnv func() bool
	if ownsEnv && env != nil {
		unwatchEnv = context.AfterFunc(ctx, env.service.stop)
	}
	requireDurableSave := deliveryID != "" || opts.requireIdle
	turnExitCh := make(chan struct{})
	rt.turnEpoch++
	myTurnEpoch := rt.turnEpoch
	myRT := rt
	mySess := session
	mySessID := session.ID
	if deliveryID != "" {
		if m.provisionalDeliveries == nil {
			m.provisionalDeliveries = make(map[string]map[string]uint64)
		}
		if m.provisionalDeliveries[session.ID] == nil {
			m.provisionalDeliveries[session.ID] = make(map[string]uint64)
		}
		m.provisionalDeliveries[session.ID][deliveryID] = myTurnEpoch
		if deliveryCoord != nil && coordLocked {
			if tok, ok := deliveryCoord.reserveProvisionalLocked(deliveryID); ok {
				deliveryCoordToken = tok
			}
		}
	}
	clearProvisionalDeliveryLocked := func() {
		if deliveryID == "" || m.provisionalDeliveries == nil {
			return
		}
		if perSess := m.provisionalDeliveries[session.ID]; perSess != nil && perSess[deliveryID] == myTurnEpoch {
			delete(perSess, deliveryID)
			if len(perSess) == 0 {
				delete(m.provisionalDeliveries, session.ID)
			}
		}
	}
	m.nextActiveTurnID++
	myActiveTurnID := m.nextActiveTurnID
	if m.activeTurns == nil {
		m.activeTurns = make(map[uint64]*activeTurnExecution)
	}
	m.activeTurns[myActiveTurnID] = &activeTurnExecution{
		id:        myActiveTurnID,
		sessionID: session.ID,
		turnEpoch: myTurnEpoch,
		scheduled: opts.isScheduled,
		isolated:  isolated,
		workdir:   incomingCanonDir,
		writable:  incomingWritable,
		exitCh:    turnExitCh,
		cancel:    cancel,
	}
	rt.Running = true
	rt.starting = requireDurableSave || m.store != nil
	rt.draining = false
	rt.scheduled = opts.isScheduled
	rt.isolated = isolated
	rt.activeWorkdir = incomingCanonDir
	rt.activeWritable = incomingWritable
	rt.contextChanged = false
	rt.turnBackendID = session.BackendID
	rt.turnRoot = session.WorkspaceRoot
	rt.activeTurnEngine = turnEngine
	rt.activeTurnScope = initialOriginScope.Clone()
	rt.turnStartAsstIdx = asstIdx
	rt.deliveringSteers = nil
	rt.steerNotify = nil
	rt.cancelFollowUps()
	rt.SuggestedPrompt = ""
	rt.turnCtx = ctx
	rt.cancel = cancel
	rt.cancelRequestedTurnEpoch = 0
	rt.exitCh = turnExitCh
	rt.thinkStart = time.Time{}
	rt.turnBatchSeq++
	myTurnBatchSeq := rt.turnBatchSeq
	rt.turnSuffixStart = prevMsgLen
	rt.activeTurnUserMsgID = userMsg.ID
	rt.activeTurnOrigAsstMsgID = asstMsg.ID
	rt.activeAsstMsgID = asstMsg.ID
	rt.hasTurnStartSettings = true
	rt.turnStartSettings = captureSelfCommittedSettings(session)
	rt.selfCommittedTurnEpoch = 0
	rt.selfCommittedBatchSeq = 0
	rt.selfCommittedTurnSuffix = nil
	rt.hasSelfCommittedSettings = false
	rt.selfCommittedSettings = selfCommittedSessionSettings{}

	effCLISessionID, effCLISessionEpoch, _ := session.validContinuationID()
	req := TurnRequest{
		approvalBackendID: backendID,
		SessionID:         session.ID,
		TurnID:            turnID,
		CLISessionID:      effCLISessionID,
		CLISessionEpoch:   effCLISessionEpoch,
		ContextEpoch:      session.ContextEpoch,
		ForkCLISession:    forkCLI,
		Prompt:            prompt,
		Mode:              effectiveMode,
		Approval:          effectiveApproval,
		Model:             session.Model,
		Effort:            session.Effort,
		ServiceTier:       session.ServiceTier,
		PrimaryRoot:       turnScope.primaryRoot,
		ScopeRoot:         turnScope.scopeRoot,
		WorkspaceRoots:    turnScope.workspaceRoots,
		ActiveFile:        turnScope.activeFile,
		Attachments:       attachments,
		History:           historyCopy,
	}
	if env == nil && checkpointID != "" {
		cpID := checkpointID
		req.bindReviewSource = func(source string) { turnEngine.BindReviewSource(cpID, source) }
	}
	if !opts.isScheduled {
		req.interactiveAt = now
		if cli, ok := backend.(*ClaudeCLIBackend); ok {
			model := cli.ResolveContextModel(req.Model)
			req.claudeAutoCompact = m.lastCfg.ClaudeAutoCompact[model]
		}
		if finished == nil {
			steerCh := make(chan struct{}, 1)
			rt.steerNotify = steerCh
			req.steerNotify = steerCh
			req.DrainSteer = func() []QueuedPrompt {
				m.mu.RLock()
				live := !m.closed &&
					m.sessions[mySessID] == myRT &&
					myRT.Session == mySess &&
					myRT.sessionEpoch.Load() == turnSessEpoch &&
					m.sessionDeleteEpoch[mySessID] == turnDelEpoch &&
					myRT.Running &&
					!myRT.draining &&
					!myRT.isCancelRequestedLocked() &&
					myRT.turnEpoch == myTurnEpoch &&
					len(myRT.queuedItems) > 0
				curActiveWritable := myRT.activeWritable
				expectedContextEpoch := myRT.turnStartSettings.contextEpoch
				if live && myRT.hasSelfCommittedSettings &&
					myRT.selfCommittedTurnEpoch == myTurnEpoch &&
					myRT.selfCommittedBatchSeq == myRT.turnBatchSeq {
					expectedContextEpoch = myRT.selfCommittedSettings.contextEpoch
				}
				m.mu.RUnlock()
				if !live {
					return nil
				}
				blocked := m.verifySessionWorktreeBeforeDequeue(myRT, mySess, env)
				if !blocked && hasDirPin && dirPin.Active() {
					if dirPin.Verify() != nil {
						blocked = true
					}
				}
				if !blocked {
					if err := m.checkBeforeDequeue(mySessID); err != nil {
						blocked = true
					}
				}
				var qctx queueClassifyContext
				if !blocked {
					qctx = m.prepareQueueClassifyContext(mySessID, turnEngine)
				}
				pol, hasPol := qctx.pol, qctx.hasPol
				m.mu.Lock()
				if m.closed ||
					m.sessions[mySessID] != myRT ||
					myRT.Session != mySess ||
					myRT.sessionEpoch.Load() != turnSessEpoch ||
					m.sessionDeleteEpoch[mySessID] != turnDelEpoch ||
					!myRT.Running ||
					myRT.draining ||
					myRT.isCancelRequestedLocked() ||
					myRT.turnEpoch != myTurnEpoch {
					m.mu.Unlock()
					return nil
				}
				if !blocked && hasPol && pol.Initialized {
					// P0-1: Check cross-window authoritative committed policy/route
					// whenever coord moved ahead of this Manager's local baseline.
					// If another window switched backend/model, reset context, deleted
					// the session, or tightened to read-only, NEVER drain into the
					// superseded backend; quarantine queued follow-ups immediately.
					polNewer := pol.Deleted || pol.DeleteSeq > myRT.coordDelSeq || pol.PendingRebind || pol.CommitSeq > myRT.coordCommitSeq
					if polNewer {
						localBID := strings.TrimSpace(mySess.BackendID)
						localModel := strings.TrimSpace(mySess.Model)
						if pol.Deleted || pol.PendingRebind ||
							(pol.ForceReadOnly && !mySess.ForceReadOnly) ||
							((pol.Mode == ModeAsk || pol.Mode == ModePlan) && mySess.Mode != pol.Mode && curActiveWritable) ||
							(pol.BackendID != "" && pol.BackendID != localBID) ||
							(!sameEffectiveModel(pol.Model, localModel) && (pol.Model != "" || pol.CommitSeq > myRT.coordCommitSeq)) ||
							pol.ContextEpoch > mySess.ContextEpoch ||
							pol.ContextEpoch > expectedContextEpoch {
							blocked = true
						}
					}
				}
				if blocked {
					if len(myRT.queuedItems) > 0 || len(myRT.deliveringSteers) > 0 || myRT.pendingSteer != nil {
						m.isolateQueuedForReconfirmLocked(mySessID, myRT)
						m.mu.Unlock()
						m.notify()
						return nil
					}
					m.mu.Unlock()
					return nil
				}
				if len(myRT.queuedItems) == 0 {
					m.mu.Unlock()
					return nil
				}
				// Partition queued items item-by-item in ascending Seq order:
				// incompatible items are quarantined individually into
				// staleEntries (preserving immutable OriginKey); compatible
				// items targeting a DIFFERENT backend, model, context epoch, or
				// scope than this active turn stay queued for turnLoop's next
				// iteration.
				var compatItems []QueuedItem
				var quarItems []QueuedItem
				for _, it := range myRT.queuedItems {
					cp := it.clone()
					if compat, _, _ := m.classifyQueuedItemLocked(myRT, mySess, cp, qctx); compat {
						compatItems = append(compatItems, cp)
					} else {
						quarItems = append(quarItems, cp)
					}
				}
				if len(quarItems) > 0 {
					m.appendStaleItemsIdempotentLocked(mySessID, myRT, quarItems...)
				}
				curSessModel := strings.TrimSpace(mySess.Model)
				activeBID := strings.TrimSpace(activeBackendID)
				turnScopeOK := mySess.ScopeRoot == myRT.turnStartSettings.scopeRoot &&
					mySess.FollowActiveFile == myRT.turnStartSettings.followActiveFile &&
					mySess.ScopeEpoch == myRT.turnStartSettings.scopeEpoch &&
					(!initialOriginScope.Captured || (qctx.hasCurScope && initialOriginScope.Equal(qctx.curScope)))
				canSteerTurn := turnScopeOK &&
					strings.TrimSpace(mySess.BackendID) == activeBID &&
					activeBackendInst != nil &&
					m.backends[activeBackendID] == activeBackendInst &&
					m.backendGen[activeBackendID] == activeBackendGen &&
					!myRT.contextChanged &&
					mySess.ContextEpoch == myRT.turnStartSettings.contextEpoch &&
					sameEffectiveModel(curSessModel, activeModel)
				if canSteerTurn {
					for _, it := range compatItems {
						if it.Origin.BackendID != activeBID ||
							it.Origin.BackendInst != activeBackendInst ||
							it.Origin.BackendGen != activeBackendGen ||
							!sameEffectiveModel(it.Origin.Model, activeModel) ||
							it.Origin.ContextEpoch != mySess.ContextEpoch ||
							(initialOriginScope.Captured && !it.Origin.Scope.Equal(initialOriginScope)) {
							canSteerTurn = false
							break
						}
					}
				}
				if !canSteerTurn || len(compatItems) == 0 {
					myRT.queuedItems = compatItems
					m.mu.Unlock()
					if len(quarItems) > 0 {
						m.notify()
					}
					return nil
				}
				drained := queuedPromptsFromItems(compatItems)
				for i := range drained {
					drained[i].Delivering = false
				}
				for _, it := range compatItems {
					inflight := it.clone()
					inflight.Prompt.Delivering = true
					myRT.deliveringSteers = append(myRT.deliveringSteers, inflight)
				}
				myRT.queuedItems = nil
				m.mu.Unlock()
				m.notify()
				return drained
			}
			req.requeueSteer = func(items []QueuedPrompt) {
				if len(items) == 0 {
					return
				}
				ids := make([]string, 0, len(items))
				for _, q := range items {
					if q.ID != "" {
						ids = append(ids, q.ID)
					}
				}
				if len(ids) == 0 {
					return
				}
				m.mu.Lock()
				if m.closed ||
					m.sessions[mySessID] != myRT ||
					myRT.Session != mySess ||
					myRT.sessionEpoch.Load() != turnSessEpoch ||
					m.sessionDeleteEpoch[mySessID] != turnDelEpoch ||
					!myRT.Running ||
					myRT.draining ||
					myRT.isCancelRequestedLocked() ||
					myRT.turnEpoch != myTurnEpoch ||
					ctx.Err() != nil {
					m.mu.Unlock()
					return
				}
				restored := myRT.takeDelivering(ids)
				if len(restored) == 0 {
					m.mu.Unlock()
					return
				}
				myRT.queuedItems = append(restored, myRT.queuedItems...)
				if len(myRT.queuedItems) > 1 {
					slices.SortFunc(myRT.queuedItems, func(a, b QueuedItem) int {
						return cmp.Compare(a.Seq, b.Seq)
					})
				}
				m.mu.Unlock()
				m.notify()
			}
		}
	}
	if env != nil {
		req.schedulePermission = env.permission
		if session.ForceReadOnly {
			req.schedulePermission = ScheduleReadOnly
		}
		if env.server != nil || opts.isScheduled || isolated {
			req.mcpAttachRoot = env.attachRoot
			req.requireMCPAttach = true
		}
		if isolated {
			req.PrimaryRoot = turnEngine.RootDir()
			req.ScopeRoot = ""
		}
	}
	rt.storeRev++
	initialSaveRev := rt.storeRev
	turnCoordPathKey := rt.coordPathKey
	turnCoordDelSeq := rt.coordDelSeq
	preSaveCoordCommitSeq := rt.coordCommitSeq
	preSaveCoordDelSeq := rt.coordDelSeq
	rtHadCoordBase := rt.hasCoordBase
	initialSnap := cloneSession(session)
	stampSnapshotCoordProvenanceLocked(&initialSnap, rt)
	store := m.store
	m.turnWG.Add(1)
	m.mu.Unlock()
	unlockCoord()

	turnSavePreCommitCheck := func() error {
		if m.sessions[mySessID] != rt || rt.Session != session ||
			rt.sessionEpoch.Load() != turnSessEpoch ||
			m.sessionDeleteEpoch[mySessID] != turnDelEpoch ||
			rt.turnEpoch != myTurnEpoch {
			return ErrSessionReplaced
		}
		return nil
	}

	var initialSaveFileSeq, initialSaveCoordDelSeq uint64
	var initialSaveWrittenInfo os.FileInfo
	var initialSaveErr error
	if store != nil {
		initialSaveFileSeq, initialSaveCoordDelSeq, initialSaveWrittenInfo, initialSaveErr = m.saveSessionOrderedEpochDelCoordWithHooks(
			mySessID, rt, turnSessEpoch, turnDelEpoch, initialSaveRev, &initialSnap, turnSavePreCommitCheck, nil,
		)
	}
	initialConflict := errors.Is(initialSaveErr, ErrSessionReplaced) || errors.Is(initialSaveErr, ErrSessionVersionConflict)
	failClosedInitialSave := initialSaveErr != nil && (store != nil || requireDurableSave || initialConflict || prevMsgLen > 0 || rtHadCoordBase || incomingWritable)
	if failClosedInitialSave {
		if turnEngine != nil && checkpointID != "" {
			turnEngine.EndCheckpointTurn(checkpointID)
		}
		if unwatchEnv != nil {
			unwatchEnv()
		}
		cancel()
		closeOwnedEnv()
		m.mu.Lock()
		clearProvisionalDeliveryLocked()
		delete(m.activeTurns, myActiveTurnID)
		ownTurn := m.sessions[mySessID] == rt && rt.turnEpoch == myTurnEpoch
		stillSame := ownTurn && rt.Session == session && rt.sessionEpoch.Load() == turnSessEpoch && m.sessionDeleteEpoch[mySessID] == turnDelEpoch
		if stillSame || (m.sessions[mySessID] == nil || m.sessions[mySessID].Session != session) {
			session.Messages = session.Messages[:prevMsgLen]
			rt.msgRev++
			session.Title = prevTitle
			session.BackendID = prevBackendID
			session.BackendKind = prevBackendKind
			session.UpdatedAt = prevUpdatedAt
			session.PlanSteps = prevPlanSteps
			session.PlanIntro = prevPlanIntro
			session.Mode = preBatchSnap.Mode
			session.Approval = preBatchSnap.Approval
			session.BoundWorkdir = preBatchSnap.BoundWorkdir
			session.BoundRepoRoot = preBatchSnap.BoundRepoRoot
			session.BoundIsWorktree = preBatchSnap.BoundIsWorktree
			session.BoundWorktreeGitDir = preBatchSnap.BoundWorktreeGitDir
			session.BoundWorktreeInstanceID = preBatchSnap.BoundWorktreeInstanceID
			session.BoundWorktreeBranch = preBatchSnap.BoundWorktreeBranch
			session.BoundWorktreeDetached = preBatchSnap.BoundWorktreeDetached
		}
		if ownTurn {
			if stillSame && !m.closed {
				rt.LastSaveError = initialSaveErr.Error()
			}
			rt.Running = false
			rt.starting = false
			rt.draining = false
			rt.scheduled = false
			rt.isolated = false
			rt.activeWorkdir = ""
			rt.activeWritable = false
			rt.turnBackendID = ""
			rt.turnRoot = ""
			rt.activeTurnEngine = nil
			rt.turnStartAsstIdx = 0
			rt.deliveringSteers = nil
			rt.steerNotify = nil
			rt.turnCtx = nil
			rt.cancel = nil
			rt.cancelRequestedTurnEpoch = 0
			rt.clearTurnSuffixTrackingLocked()
		}
		if rt.exitCh == turnExitCh {
			rt.exitCh = nil
		}
		close(turnExitCh)
		if !ok && stillSame {
			delete(m.sessions, mySessID)
		}
		m.mu.Unlock()
		releaseCoordProvisional()
		m.turnWG.Done()
		m.notify()
		if requireDurableSave {
			return fmt.Errorf("persist accepted delivery: %w", initialSaveErr)
		}
		return initialSaveErr
	}
	var initialFrozenPolicy SessionPolicyState
	m.mu.Lock()
	if m.sessions[mySessID] == rt && rt.turnEpoch == myTurnEpoch {
		rt.starting = false
		if initialSaveErr == nil {
			rt.LastSaveError = ""
		}
		if turnCoordPathKey == "" && rt.coordPathKey != "" {
			turnCoordPathKey = rt.coordPathKey
		}
		if initialSaveFileSeq > 0 {
			turnCoordDelSeq = initialSaveCoordDelSeq
		}
	}
	frozenCommitSeq := preSaveCoordCommitSeq
	frozenDelSeq := preSaveCoordDelSeq
	if initialSaveFileSeq > 0 {
		frozenCommitSeq = initialSaveFileSeq
		frozenDelSeq = initialSaveCoordDelSeq
	}
	initialFrozenPolicy = sessionPolicyStateFromSession(&initialSnap, frozenCommitSeq, frozenDelSeq)
	if rt.localScopeEpoch > initialFrozenPolicy.ScopeEpoch {
		initialFrozenPolicy.ScopeEpoch = rt.localScopeEpoch
	}
	m.mu.Unlock()
	if liveInitPol, hasLiveInitPol := m.LatestEffectivePolicy(mySessID); hasLiveInitPol && liveInitPol.Initialized && !liveInitPol.Deleted &&
		liveInitPol.ScopeEpoch > initialFrozenPolicy.ScopeEpoch &&
		liveInitPol.ScopeRoot == initialFrozenPolicy.ScopeRoot &&
		liveInitPol.FollowActiveFile == initialFrozenPolicy.FollowActiveFile {
		initialFrozenPolicy.ScopeEpoch = liveInitPol.ScopeEpoch
	}
	initialScopeBinding := initialOriginScope.Clone()
	var initialScopeErr error
	if !initialScopeBinding.Captured {
		m.mu.RLock()
		initSelFolder := m.selectedFolder
		m.mu.RUnlock()
		initScopeRoot := initialFrozenPolicy.ScopeRoot
		initFollow := initialFrozenPolicy.FollowActiveFile
		if isolated {
			initScopeRoot = ""
			initFollow = false
		}
		initialScopeBinding, initialScopeErr = m.captureScopeBinding(mySessID, initScopeRoot, initFollow, initialFrozenPolicy.ScopeEpoch, turnEngine, initSelFolder)
		if turnEngine != nil && (initialScopeErr != nil || !initialScopeBinding.Captured) && initialScopeErr == nil {
			initialScopeErr = fmt.Errorf("%w: failed to capture turn workspace scope binding", ErrSessionPolicyDrift)
		}
	} else {
		initialScopeBinding.ScopeEpoch = initialFrozenPolicy.ScopeEpoch
	}
	if initialScopeBinding.Captured {
		m.mu.Lock()
		if m.sessions[mySessID] == rt && rt.turnEpoch == myTurnEpoch {
			rt.activeTurnScope = initialScopeBinding.Clone()
		}
		m.mu.Unlock()
	}
	m.notify()

	go func() {
		defer m.turnWG.Done()
		var turnErr error
		var emitMu sync.Mutex
		batchStartAsstIdx := asstIdx
		curAsstIdx := asstIdx
		curAsstMsgID := asstMsg.ID
		curTurnBatchSeq := myTurnBatchSeq
		curCheckpointID := checkpointID
		curReq := req
		curPrompt := prompt
		curInitialSaveErr := initialSaveErr
		curFrozenPolicy := initialFrozenPolicy
		curScopeBinding := initialScopeBinding.Clone()
		deliveryAdmitted := false
		deliveryOutcomeRecorded := false
		deliveryOutcome := DeliveryOutcomeDelivered
		var deliveryOutcomeErr error
		var deliveryBatchID uint64
		deliverySessionReplaced := false
		var deliveryOutcomeOnce sync.Once
		finalizedMsg := false
		completedTurnPersisted := false
		batchItems := initialBatchItems
		batchUserMsgID := userMsg.ID
		batchAsstMsgID := asstMsg.ID
		batchPrevMsgLen := prevMsgLen
		batchPrevPlanSteps := prevPlanSteps
		batchPrevPlanIntro := prevPlanIntro
		batchPrevUpdatedAt := prevUpdatedAt
		batchPreSnap := preBatchSnap
		batchStartSnap := cloneSession(&initialSnap)
		batchSavedRev := initialSaveRev
		batchSavedFileSeq := initialSaveFileSeq
		batchSavedCoordDelSeq := initialSaveCoordDelSeq
		batchSavedWrittenInfo := initialSaveWrittenInfo
		batchSaveErr := initialSaveErr
		batchEnteredBackend := false
		anyTurnEnteredBackend := false
		batchRolledBack := false
		batchRollbackPersisted := false
		origPrompt := prompt
		origAttachments := slices.Clone(attachments)
		origItems := make([]QueuedItem, len(initialBatchItems))
		for i, it := range initialBatchItems {
			origItems[i] = it.clone()
		}
		var asyncPreBackendCancelErr error
		var asyncPreBackendCancelOnce sync.Once
		// Safety net: ensure onAdmitted fires at most once (and strictly after
		// teardown/rollback) if the turn exits without ever reaching backend.RunTurn.
		defer func() {
			err := turnErr
			if err == nil {
				err = errors.New("turn aborted before backend admission")
			}
			notifyAdmitted(err)
		}()
		defer cancel()
		defer func() {
			if ab, ok := backend.(*ACPBackend); ok && (finished != nil || isolated || (ownsEnv && env != nil && env.server != nil)) {
				ab.CloseSession(mySessID)
			}
			if turnEngine != nil && curCheckpointID != "" {
				turnEngine.EndCheckpointTurn(curCheckpointID)
				curCheckpointID = ""
			}
			if unwatchEnv != nil {
				unwatchEnv()
			}
			closeOwnedEnv()
			emitMu.Lock()
			finalAsstIdx := curAsstIdx
			emitMu.Unlock()
			m.mu.Lock()
			stillPresent := m.sessions[mySessID] == rt
			ownTurn := stillPresent && rt.turnEpoch == myTurnEpoch
			sameTurn := ownTurn &&
				rt.Session == session &&
				rt.sessionEpoch.Load() == turnSessEpoch &&
				m.sessionDeleteEpoch[mySessID] == turnDelEpoch
			stillAttached := !m.closed && sameTurn
			if !finalizedMsg && sameTurn && finalAsstIdx >= 0 && finalAsstIdx < len(session.Messages) &&
				(curAsstMsgID == "" || session.Messages[finalAsstIdx].ID == curAsstMsgID) {
				startMi := batchStartAsstIdx
				if startMi < 0 || startMi > finalAsstIdx {
					startMi = finalAsstIdx
				}
				for mi := startMi; mi <= finalAsstIdx && mi < len(session.Messages); mi++ {
					if session.Messages[mi].Role != "assistant" {
						continue
					}
					session.Messages[mi].Done = true
					failed := turnErr != nil || session.Messages[mi].Error != ""
					session.Messages[mi].finishProgress(ctx.Err() != nil, failed && !errors.Is(turnErr, errClaudeBackgroundDisconnected))
				}
				if finalAsstIdx == len(session.Messages)-1 {
					session.PlanSteps = slices.Clone(session.Messages[finalAsstIdx].PlanSteps)
					session.PlanIntro = session.Messages[finalAsstIdx].PlanIntro
				}
				if !opts.isScheduled && turnErr == nil && ctx.Err() == nil && session.Messages[finalAsstIdx].Error == "" {
					session.Messages[finalAsstIdx].captureScheduleProposal(curReq, activeBackendID)
					session.Messages[finalAsstIdx].capturePlanProposal(curReq)
				}
				rt.msgRev++
				finalizedMsg = true
			}
			if !batchRolledBack && sameTurn {
				session.UpdatedAt = time.Now()
			}
			// Keep rt marked draining (and turnExitCh open) across final persistence so
			// callers waiting on SessionExitChan cannot start a subsequent turn before
			// finalSave commits and advances rt.coordCommitSeq.
			if ownTurn {
				rt.draining = true
			}
			// P1-3: Never leave orphaned follow-ups in rt.queuedItems/deliveringSteers/pendingSteer
			// when a turn exits (including after Stop/cancel or error); isolate any
			// remaining entries into PendingReconfirmEntries so they never run
			// out-of-order after a subsequent user prompt.
			if stillAttached && (len(rt.queuedItems) > 0 || len(rt.deliveringSteers) > 0 || rt.pendingSteer != nil) {
				m.isolateQueuedForReconfirmLocked(mySessID, rt)
			}
			if stillAttached && !batchRolledBack && finished == nil && ctx.Err() == nil && turnErr == nil &&
				session.Origin != OriginDocComment && m.lastCfg.GenerateFollowUps && finalAsstIdx >= 0 && finalAsstIdx == len(session.Messages)-1 && session.Messages[finalAsstIdx].Error == "" {
				m.startFollowUpsLocked(rt, backend, curReq.Model, curPrompt, session.Messages[finalAsstIdx].PlainText())
			}
			needFinalSave := !completedTurnPersisted && stillAttached && store != nil && (!batchRolledBack || !batchRollbackPersisted)
			var finalSaveRev uint64
			var finalSnap Session
			var finalWSRoot string
			if needFinalSave {
				rt.storeRev++
				finalSaveRev = rt.storeRev
				finalSnap = cloneSession(session)
				stampSnapshotCoordProvenanceLocked(&finalSnap, rt)
				finalWSRoot = session.WorkspaceRoot
			} else if sameTurn {
				finalSnap = cloneSession(session)
				stampSnapshotCoordProvenanceLocked(&finalSnap, rt)
			}
			if !batchRolledBack && ctx.Err() != nil {
				if !anyTurnEnteredBackend {
					turnErr = WrapPreBackendRejection(ctx.Err())
				} else {
					turnErr = ctx.Err()
				}
			} else if batchRolledBack && turnErr == nil && ctx.Err() != nil {
				if !anyTurnEnteredBackend {
					turnErr = WrapPreBackendRejection(ctx.Err())
				} else {
					turnErr = ctx.Err()
				}
			} else if !batchRolledBack && sameTurn && finished != nil && turnErr == nil && finalAsstIdx >= 0 && finalAsstIdx < len(finalSnap.Messages) && finalSnap.Messages[finalAsstIdx].Error != "" {
				turnErr = errors.New(finalSnap.Messages[finalAsstIdx].Error)
			}
			m.mu.Unlock()

			var finalSaveErr error
			if needFinalSave {
				if batchRolledBack && len(finalSnap.Messages) == 0 {
					finalSaveErr = m.deleteSessionFileOrderedEpochDelWithCheck(mySessID, finalWSRoot, rt, turnSessEpoch, turnDelEpoch, finalSaveRev, turnSavePreCommitCheck)
				} else {
					_, _, _, finalSaveErr = m.saveSessionOrderedEpochDelCoordWithHooks(mySessID, rt, turnSessEpoch, turnDelEpoch, finalSaveRev, &finalSnap, turnSavePreCommitCheck, nil)
					if errors.Is(finalSaveErr, ErrSessionVersionConflict) && !batchRolledBack {
						wsForMerge := finalWSRoot
						if isEmptyFSPath(wsForMerge) {
							wsForMerge = finalSnap.WorkspaceRoot
						}
						finalSaveErr = m.mergeTurnCompletionOnDisk(
							wsForMerge, mySessID, rt, session, turnSessEpoch, turnDelEpoch, myTurnEpoch, curTurnBatchSeq,
							turnCoordPathKey, turnCoordDelSeq,
							&batchStartSnap, batchUserMsgID, batchAsstMsgID, &finalSnap, false,
						)
					}
				}
				if finalSaveErr != nil && !errors.Is(finalSaveErr, ErrSessionReplaced) && finished != nil {
					turnErr = errors.Join(turnErr, scheduleErrorf("saving conversation: %w", "保存执行对话失败：%w", finalSaveErr))
				}
			}

			m.mu.Lock()
			if needFinalSave {
				locallyStillAttached := !m.closed && m.sessions[mySessID] == rt && rt.Session == session &&
					rt.sessionEpoch.Load() == turnSessEpoch && m.sessionDeleteEpoch[mySessID] == turnDelEpoch
				if finalSaveErr != nil && errors.Is(finalSaveErr, ErrSessionReplaced) {
					// Distinguish external cross-window deletion (locally still attached,
					// ctx not canceled) from local DeleteSession/PutSession/Close.
					if locallyStillAttached {
						rt.LastSaveError = finalSaveErr.Error()
						if finished != nil && !errors.Is(turnErr, ErrSessionReplaced) {
							if turnErr == nil {
								turnErr = ErrSessionReplaced
							} else {
								turnErr = errors.Join(turnErr, ErrSessionReplaced)
							}
						}
						if finished == nil && !batchRolledBack && curAsstIdx >= 0 && curAsstIdx < len(session.Messages) &&
							(curAsstMsgID == "" || session.Messages[curAsstIdx].ID == curAsstMsgID) &&
							session.Messages[curAsstIdx].Error == "" {
							session.Messages[curAsstIdx].Error = finalSaveErr.Error()
							rt.msgRev++
						}
					}
				} else if finalSaveErr != nil {
					if locallyStillAttached {
						rt.LastSaveError = finalSaveErr.Error()
						if finished == nil && !batchRolledBack && curAsstIdx >= 0 && curAsstIdx < len(session.Messages) &&
							(curAsstMsgID == "" || session.Messages[curAsstIdx].ID == curAsstMsgID) &&
							session.Messages[curAsstIdx].Error == "" {
							session.Messages[curAsstIdx].Error = scheduleErrorf("saving conversation: %w", "保存执行对话失败：%w", finalSaveErr).Error()
							rt.msgRev++
						}
					}
				} else if finalSaveErr == nil {
					if !m.closed && m.sessions[mySessID] == rt && rt.sessionEpoch.Load() == turnSessEpoch {
						rt.LastSaveError = ""
					}
				}
			}
			clearProvisionalDeliveryLocked()
			delete(m.activeTurns, myActiveTurnID)
			if m.sessions[mySessID] == rt && rt.turnEpoch == myTurnEpoch {
				if len(rt.queuedItems) > 0 || len(rt.deliveringSteers) > 0 || rt.pendingSteer != nil {
					if !m.closed {
						m.isolateQueuedForReconfirmLocked(mySessID, rt)
					} else {
						_ = rt.claimQueuedAndSteerLocked()
					}
				}
				rt.Running = false
				rt.starting = false
				rt.draining = false
				rt.scheduled = false
				rt.isolated = false
				rt.activeWorkdir = ""
				rt.activeWritable = false
				rt.turnBackendID = ""
				rt.turnRoot = ""
				rt.turnStartAsstIdx = 0
				rt.deliveringSteers = nil
				rt.steerNotify = nil
				rt.activeTurnScope = ScopeBinding{}
				rt.turnCtx = nil
				rt.cancel = nil
				rt.cancelRequestedTurnEpoch = 0
				rt.clearTurnSuffixTrackingLocked()
			}
			if rt.exitCh == turnExitCh {
				rt.exitCh = nil
			}
			asyncCancelHook := m.onAsyncPreBackendCancelHook
			asyncCancelItemsHook := m.onAsyncPreBackendCancelItemsHook
			globalDeliveryOutcomeHook := m.onDeliveryOutcomeHook
			delEpochChanged := m.sessionDeleteEpoch[mySessID] != turnDelEpoch
			mgrClosedForCancelHook := m.closed
			m.mu.Unlock()
			releaseCoordProvisional()
			if deliveryID != "" && deliveryAdmitted {
				deliveryOutcomeOnce.Do(func() {
					outcome := deliveryOutcome
					outErr := deliveryOutcomeErr
					sessReplaced := deliverySessionReplaced || delEpochChanged || errors.Is(outErr, ErrSessionReplaced)
					if !deliveryOutcomeRecorded {
						if batchRolledBack {
							outcome = DeliveryOutcomeGuaranteedUnsent
							outErr = turnErr
						} else if turnErr == nil && ctx.Err() == nil {
							outcome = DeliveryOutcomeDelivered
						} else {
							outcome = DeliveryOutcomeUnknown
							outErr = turnErr
							if outErr == nil {
								outErr = ctx.Err()
							}
						}
					}
					attempt := DeliveryAttempt{
						DeliveryID:      deliveryID,
						ClaimToken:      deliveryClaimToken,
						BatchID:         deliveryBatchID,
						SessionID:       mySessID,
						SessionEpoch:    turnSessEpoch,
						DelEpoch:        turnDelEpoch,
						SessionReplaced: sessReplaced,
						Outcome:         outcome,
						Err:             outErr,
					}
					if onDeliveryOutcome != nil {
						onDeliveryOutcome(attempt)
					}
					if globalDeliveryOutcomeHook != nil {
						globalDeliveryOutcomeHook(attempt)
					}
				})
			}
			if asyncPreBackendCancelErr != nil && !anyTurnEnteredBackend && !mgrClosedForCancelHook && (asyncCancelHook != nil || asyncCancelItemsHook != nil) {
				asyncPreBackendCancelOnce.Do(func() {
					if asyncCancelItemsHook != nil {
						cloned := make([]QueuedItem, len(origItems))
						for i, it := range origItems {
							cloned[i] = it.clone()
						}
						asyncCancelItemsHook(mySessID, cloned, asyncPreBackendCancelErr)
					}
					if asyncCancelHook != nil {
						asyncCancelHook(mySessID, origPrompt, slices.Clone(origAttachments), asyncPreBackendCancelErr)
					}
				})
			}
			close(turnExitCh)
			if finished != nil {
				finished <- turnErr
			}
			m.notify()
		}()

		receiptCommitted := false
		rollbackUncommittedBatch := func(turnIter int, isolateToReconfirm bool, retErr error, compensateUnsent ...bool) {
			if batchEnteredBackend {
				return
			}
			compensateDelivery := len(compensateUnsent) > 0 && compensateUnsent[0]
			if turnIter == 0 && retErr != nil {
				retErr = WrapPreBackendRejection(retErr)
			}
			isDeliveryTurn := turnIter == 0 && deliveryID != ""
			shouldRetractDelivery := isDeliveryTurn && (!receiptCommitted || compensateDelivery)
			if turnEngine != nil && curCheckpointID != "" {
				turnEngine.EndCheckpointTurn(curCheckpointID)
				curCheckpointID = ""
			}
			if env != nil && env.service != nil {
				env.service.checkpoint.Store(nil)
			}
			m.mu.Lock()
			if turnIter == 0 {
				clearProvisionalDeliveryLocked()
			}
			mgrClosed := m.closed
			curRT := m.sessions[mySessID]
			ownTurn := curRT == rt && rt.turnEpoch == myTurnEpoch
			stillAttached := !mgrClosed &&
				ownTurn &&
				rt.Session == session &&
				rt.sessionEpoch.Load() == turnSessEpoch &&
				m.sessionDeleteEpoch[mySessID] == turnDelEpoch
			if stillAttached || (curRT == nil || curRT.Session != session) {
				if batchUserMsgID != "" || batchAsstMsgID != "" {
					if stripMessageIDsFromSession(session, batchUserMsgID, batchAsstMsgID) && stillAttached {
						rt.msgRev++
					}
				} else if len(session.Messages) >= batchPrevMsgLen {
					session.Messages = session.Messages[:batchPrevMsgLen]
					if stillAttached {
						rt.msgRev++
					}
				}
				session.PlanSteps = slices.Clone(batchPrevPlanSteps)
				session.PlanIntro = batchPrevPlanIntro
				session.UpdatedAt = batchPrevUpdatedAt
				if turnIter == 0 {
					if derivedTitle != "" && session.Title == derivedTitle {
						session.Title = prevTitle
					}
					if batchPrevMsgLen == 0 && session.BackendID == activeBackendID {
						session.BackendID = prevBackendID
						session.BackendKind = prevBackendKind
					}
					if shouldRetractDelivery {
						session.AcceptedDeliveryIDs = slices.DeleteFunc(session.AcceptedDeliveryIDs, func(id string) bool {
							return id == deliveryID
						})
					}
				}
			}
			if !stillAttached && curRT != nil && curRT.Session != nil && curRT.Session != session {
				// Replacement snapshot (e.g. copy-current or copy-save during m.notify())
				// may have cloned our uncommitted user+assistant batch messages. Strip
				// ONLY this batch's message IDs while preserving concurrent Title edits
				// and any messages not belonging to this batch.
				if batchUserMsgID != "" || batchAsstMsgID != "" {
					if stripMessageIDsFromSession(curRT.Session, batchUserMsgID, batchAsstMsgID) {
						curRT.msgRev++
						if turnIter == 0 && derivedTitle != "" && curRT.Session.Title == derivedTitle && len(curRT.Session.Messages) == 0 {
							curRT.Session.Title = prevTitle
						}
					}
				}
				if shouldRetractDelivery {
					curRT.Session.AcceptedDeliveryIDs = slices.DeleteFunc(curRT.Session.AcceptedDeliveryIDs, func(id string) bool {
						return id == deliveryID
					})
				}
			}
			if isolateToReconfirm && !mgrClosed {
				// Delivery envelopes must NEVER enter user PendingReconfirmEntries.
				if !isDeliveryTurn && len(batchItems) > 0 {
					if stillAttached {
						m.prependStaleItemsIdempotentLocked(mySessID, rt, batchItems...)
					} else if m.sessionDeleteEpoch[mySessID] == turnDelEpoch {
						if curRT != nil {
							m.prependStaleItemsIdempotentLocked(mySessID, curRT, batchItems...)
						} else {
							m.prependOrphanedItemsIdempotentLocked(mySessID, batchItems...)
						}
					}
				}
				if stillAttached && (len(rt.queuedItems) > 0 || len(rt.deliveringSteers) > 0 || rt.pendingSteer != nil) {
					m.isolateQueuedForReconfirmLocked(mySessID, rt)
				}
			}
			batchItems = nil
			var rbRev uint64
			var rbSnap Session
			var rbWSRoot string
			if stillAttached {
				rt.storeRev++
				rbRev = rt.storeRev
				rbSnap = cloneSession(session)
				stampSnapshotCoordProvenanceLocked(&rbSnap, rt)
				rbWSRoot = session.WorkspaceRoot
				if retErr != nil && !errors.Is(retErr, context.Canceled) {
					rt.LastSaveError = retErr.Error()
				}
			}
			if ownTurn {
				rt.draining = true
			}
			if stillAttached && curAsstIdx >= len(session.Messages) {
				curAsstIdx = len(session.Messages) - 1
				curAsstMsgID = ""
			}
			finalizedMsg = true
			batchRolledBack = true
			turnErr = retErr
			m.mu.Unlock()

			batchDelID := ""
			if shouldRetractDelivery {
				batchDelID = deliveryID
			}
			if stillAttached && store != nil && batchSaveErr == nil && batchSavedFileSeq > 0 {
				var rbErr error
				if len(rbSnap.Messages) == 0 {
					rbErr = m.deleteSessionFileOrderedEpochDelWithCheck(mySessID, rbWSRoot, rt, turnSessEpoch, turnDelEpoch, rbRev, turnSavePreCommitCheck)
				} else {
					_, _, _, rbErr = m.saveSessionOrderedEpochDelCoordWithRetract(mySessID, rt, turnSessEpoch, turnDelEpoch, rbRev, &rbSnap, batchDelID, turnSavePreCommitCheck, nil)
				}
				if rbErr == nil {
					batchRollbackPersisted = true
				} else if errors.Is(rbErr, ErrSessionReplaced) || errors.Is(rbErr, ErrSessionVersionConflict) {
					_ = m.rollbackDetachedBatchOnDisk(
						mySessID,
						turnSessEpoch, turnDelEpoch, batchSavedRev, batchSavedFileSeq, batchSavedCoordDelSeq,
						batchSavedWrittenInfo, batchUserMsgID, batchAsstMsgID, batchDelID, &batchPreSnap,
					)
					batchRollbackPersisted = true
				} else if finished != nil {
					turnErr = errors.Join(turnErr, scheduleErrorf("saving conversation: %w", "保存执行对话失败：%w", rbErr))
				}
			} else if !stillAttached && store != nil && batchSaveErr == nil && batchSavedFileSeq > 0 {
				// Run detached disk rollback EVEN IF m.closed became true during
				// m.notify(); sessionFileCoord ensures external saves/deletes are
				// never overwritten or resurrected.
				_ = m.rollbackDetachedBatchOnDisk(
					mySessID,
					turnSessEpoch, turnDelEpoch, batchSavedRev, batchSavedFileSeq, batchSavedCoordDelSeq,
					batchSavedWrittenInfo, batchUserMsgID, batchAsstMsgID, batchDelID, &batchPreSnap,
				)
				batchRollbackPersisted = true
			} else {
				batchRollbackPersisted = true
			}
			if turnIter == 0 {
				releaseCoordProvisional()
			}
			m.notify()
			if turnIter == 0 {
				admitErr := turnErr
				if admitErr == nil {
					admitErr = WrapPreBackendRejection(errors.New("turn rejected before backend admission"))
				}
				notifyAdmitted(admitErr)
			}
		}

	turnLoop:
		for turnIter := 0; ; turnIter++ {
			iterCtx, iterCancel := context.WithCancel(ctx)
			iterFrozenPolicy := curFrozenPolicy
			iterScopeBinding := curScopeBinding.Clone()
			iterBackendID := strings.TrimSpace(activeBackendID)
			iterBackendInst := activeBackendInst
			iterBackendGen := activeBackendGen
			iterModel := strings.TrimSpace(activeModel)
			iterRoute := TurnRoute{
				SessionID:    mySessID,
				SessionEpoch: turnSessEpoch,
				DelEpoch:     turnDelEpoch,
				TurnEpoch:    myTurnEpoch,
				BatchSeq:     curTurnBatchSeq,
				BackendID:    iterBackendID,
				BackendKind:  iterFrozenPolicy.BackendKind,
				BackendInst:  iterBackendInst,
				BackendGen:   iterBackendGen,
				Model:        iterModel,
				ContextEpoch: iterFrozenPolicy.ContextEpoch,
				ScopeEpoch:   iterFrozenPolicy.ScopeEpoch,
				Scope:        iterScopeBinding,
				FrozenPolicy: iterFrozenPolicy,
			}
			curGuard := newTurnGuard(m, turnEngine, rt, session, iterRoute, iterCancel, m.checkBeforeToolWrite)
			livePolicyChecker := func(sid string, requireWritable bool) (SessionPolicyState, error) {
				return curGuard.LivePolicySnapshot(requireWritable)
			}
			turnCtx := iterCtx
			if curCheckpointID != "" {
				turnCtx = engine.WithCheckpointTurn(turnCtx, curCheckpointID)
			}
			turnCtx = withTurnGuard(turnCtx, curGuard)
			turnCtx = withBeforeToolWriteHook(turnCtx, func(sessionID, toolName string, resolvedPaths []string) error {
				return curGuard.CheckWrite(toolName, resolvedPaths)
			})
			turnCtx = withLiveToolPolicyChecker(turnCtx, livePolicyChecker)
			if env != nil && env.service != nil {
				env.service.setLivePolicyCheck(livePolicyChecker)
			}
			if turnIter == 0 && initialScopeErr != nil {
				rollbackUncommittedBatch(turnIter, true, initialScopeErr)
				break turnLoop
			}
			m.mu.Lock()
			if m.sessions[mySessID] == rt && rt.turnEpoch == myTurnEpoch {
				rt.activeTurnScope = iterScopeBinding.Clone()
			}
			mgrClosed := m.closed
			cancelRequested := rt.cancelRequestedTurnEpoch == myTurnEpoch
			sessionDetached := m.sessions[mySessID] != rt ||
				rt.Session != session ||
				rt.sessionEpoch.Load() != turnSessEpoch ||
				m.sessionDeleteEpoch[mySessID] != turnDelEpoch ||
				rt.turnEpoch != myTurnEpoch
			m.mu.Unlock()
			switch {
			case !mgrClosed && sessionDetached:
				var retErr error
				if turnIter == 0 {
					retErr = ErrSessionReplaced
				}
				rollbackUncommittedBatch(turnIter, true, retErr)
				break turnLoop
			case mgrClosed || ctx.Err() != nil || cancelRequested:
				cancelErr := ctx.Err()
				if cancelErr == nil {
					if mgrClosed {
						cancelErr = ErrManagerClosed
					} else {
						cancelErr = context.Canceled
					}
				}
				// P1-1: ALWAYS roll back uncommitted pre-backend batches (including
				// ordinary async SendPrompt Turn 0) so canceled prompts never linger
				// on disk or leak into subsequent HTTP requests, and notify the UI
				// once for ordinary async Turn 0 draft/attachment recovery.
				rollbackUncommittedBatch(turnIter, !mgrClosed && (turnIter > 0 || opts.fromAsyncDequeue), cancelErr)
				if finished == nil && opts.onAdmitted == nil && turnIter == 0 && !opts.fromAsyncDequeue && deliveryID == "" && !anyTurnEnteredBackend && !mgrClosed {
					asyncPreBackendCancelErr = cancelErr
				}
				break turnLoop
			case curInitialSaveErr != nil && (finished != nil || turnIter > 0 || opts.fromAsyncDequeue ||
				errors.Is(curInitialSaveErr, ErrSessionReplaced) || errors.Is(curInitialSaveErr, ErrSessionVersionConflict)):
				rollbackUncommittedBatch(turnIter, turnIter > 0 || opts.fromAsyncDequeue, scheduleErrorf("saving conversation: %w", "保存执行对话失败：%w", curInitialSaveErr))
				break turnLoop
			case backend == nil:
				rollbackUncommittedBatch(turnIter, turnIter > 0, scheduleErrorf("AI backend %q was not found", "未找到 AI 后端 %q", backendID))
				break turnLoop
			case env != nil && env.service != nil && env.service.worktreeBindingErr() != nil:
				rollbackUncommittedBatch(turnIter, true, env.service.worktreeBindingErr())
				break turnLoop
			default:
				if hasDirPin && dirPin.Active() {
					if bindErr := dirPin.Verify(); bindErr != nil {
						rollbackUncommittedBatch(turnIter, true, bindErr)
						break turnLoop
					}
				}
				if env != nil && env.service != nil {
					if bindErr := env.service.verifyWorktreeBinding(); bindErr != nil {
						rollbackUncommittedBatch(turnIter, true, bindErr)
						break turnLoop
					}
				} else if bindErr := m.verifySessionWorktreeLive(session); bindErr != nil {
					rollbackUncommittedBatch(turnIter, true, bindErr)
					break turnLoop
				}
				if !opts.isScheduled {
					admDeliveryID := ""
					if turnIter == 0 {
						admDeliveryID = deliveryID
					}
					adm := TurnStartAdmission{
						SessionID:        mySessID,
						Mode:             curReq.Mode,
						Approval:         curReq.Approval,
						Writable:         turnRequestWritable(curReq),
						Workdir:          effectiveDir,
						PrimaryRoot:      curReq.PrimaryRoot,
						ScopeRoot:        curReq.ScopeRoot,
						TurnIter:         turnIter,
						FromAsyncDequeue: opts.fromAsyncDequeue || (finished == nil && turnIter > 0),
						DeliveryID:       admDeliveryID,
					}
					admitErr := m.checkBeforeTurnStart(adm)
					if admitErr == nil && (turnIter > 0 || opts.fromAsyncDequeue) {
						admitErr = m.checkBeforeDequeue(mySessID)
					}
					if admitErr != nil {
						var retErr error
						if turnIter == 0 {
							retErr = admitErr
						}
						rollbackUncommittedBatch(turnIter, true, retErr)
						break turnLoop
					}
				}
				// Final live local + cross-window deletion and execution policy
				// re-check AFTER external admission hooks (for both interactive
				// and scheduled turns) and right before entering backend.RunTurn (P0-3).
				if polErr := m.checkLiveExecutionPolicyForAdmission(mySessID, iterFrozenPolicy, turnRequestWritable(curReq)); polErr != nil {
					var retErr error
					if turnIter == 0 {
						retErr = polErr
					} else if errors.Is(polErr, ErrSessionReplaced) {
						retErr = polErr
					}
					rollbackUncommittedBatch(turnIter, true, retErr)
					break turnLoop
				}
				livePolAfter, hasLivePolAfter := m.LatestEffectivePolicy(mySessID)
				m.mu.RLock()
				mgrClosedAfter := m.closed
				cancelRequestedAfter := rt.cancelRequestedTurnEpoch == myTurnEpoch
				detachedAfter := m.sessions[mySessID] != rt ||
					rt.Session != session ||
					rt.sessionEpoch.Load() != turnSessEpoch ||
					m.sessionDeleteEpoch[mySessID] != turnDelEpoch ||
					rt.turnEpoch != myTurnEpoch
				livePolAuth := hasLivePolAfter && livePolAfter.Initialized &&
					(livePolAfter.Deleted || livePolAfter.DeleteSeq > rt.coordDelSeq || livePolAfter.CommitSeq >= rt.coordCommitSeq)
				routeDrifted := strings.TrimSpace(session.BackendID) != strings.TrimSpace(activeBackendID) ||
					activeBackendInst == nil ||
					m.backends[activeBackendID] != activeBackendInst ||
					m.backendGen[activeBackendID] != activeBackendGen ||
					rt.contextChanged ||
					session.ContextEpoch != iterFrozenPolicy.ContextEpoch ||
					!sameEffectiveModel(session.Model, activeModel) ||
					(livePolAuth && ((livePolAfter.BackendID != "" && livePolAfter.BackendID != strings.TrimSpace(activeBackendID)) ||
						livePolAfter.ContextEpoch != iterFrozenPolicy.ContextEpoch ||
						(!sameEffectiveModel(livePolAfter.Model, activeModel) && (livePolAfter.Model != "" || livePolAfter.CommitSeq > rt.coordCommitSeq))))
				expectedTargetDrifted := turnIter == 0 &&
					((hasExpectedBackendID && (expectedBackendID == "" ||
						strings.TrimSpace(activeBackendID) != expectedBackendID ||
						(strings.TrimSpace(session.BackendID) != "" && strings.TrimSpace(session.BackendID) != expectedBackendID) ||
						(livePolAuth && livePolAfter.BackendID != "" && livePolAfter.BackendID != expectedBackendID))) ||
						(hasExpectedBackendInst && (expectedBackendInst == nil || m.backends[activeBackendID] != expectedBackendInst)) ||
						(hasExpectedModel && (!sameEffectiveModel(session.Model, expectedModel) ||
							(livePolAuth && !sameEffectiveModel(livePolAfter.Model, expectedModel) && (livePolAfter.Model != "" || livePolAfter.CommitSeq > rt.coordCommitSeq)))) ||
						(hasExpectedContextEpoch && (session.ContextEpoch != expectedContextEpoch ||
							(livePolAuth && livePolAfter.ContextEpoch != expectedContextEpoch))))
				m.mu.RUnlock()
				if !mgrClosedAfter && detachedAfter {
					var retErr error
					if turnIter == 0 {
						retErr = ErrSessionReplaced
					}
					rollbackUncommittedBatch(turnIter, true, retErr)
					break turnLoop
				}
				if mgrClosedAfter || ctx.Err() != nil || cancelRequestedAfter {
					cancelErr := ctx.Err()
					if cancelErr == nil {
						if mgrClosedAfter {
							cancelErr = ErrManagerClosed
						} else {
							cancelErr = context.Canceled
						}
					}
					rollbackUncommittedBatch(turnIter, !mgrClosedAfter && (turnIter > 0 || opts.fromAsyncDequeue), cancelErr)
					if finished == nil && opts.onAdmitted == nil && turnIter == 0 && !opts.fromAsyncDequeue && deliveryID == "" && !anyTurnEnteredBackend && !mgrClosedAfter {
						asyncPreBackendCancelErr = cancelErr
					}
					break turnLoop
				}
				if routeDrifted || expectedTargetDrifted {
					var retErr error
					if turnIter == 0 {
						retErr = fmt.Errorf("%w: session backend, model, or context epoch changed before admission", ErrSessionPolicyDrift)
					}
					rollbackUncommittedBatch(turnIter, true, retErr)
					break turnLoop
				}
				// Commit the durable delivery receipt ONLY AFTER all pre-backend
				// admission checks pass, atomically persisting deliveryID to disk
				// before publishing it in live session.AcceptedDeliveryIDs and
				// firing onAdmitted(nil) / entering backend.RunTurn.
				// Re-verify ctx cancellation, stop state, and live turn ownership
				// inside the final coord.mu -> m.mu critical section IMMEDIATELY
				// before os.Rename so any cancel before commit rejects admission.
				if turnIter == 0 && deliveryID != "" {
					if polErr := m.checkLiveExecutionPolicyForAdmission(mySessID, iterFrozenPolicy, turnRequestWritable(curReq)); polErr != nil {
						rollbackUncommittedBatch(turnIter, false, polErr)
						break turnLoop
					}
					m.mu.Lock()
					mgrClosedAdmit := m.closed
					canceledAdmit := ctx.Err() != nil || rt.cancelRequestedTurnEpoch == myTurnEpoch
					detachedAdmit := m.sessions[mySessID] != rt ||
						rt.Session != session ||
						rt.sessionEpoch.Load() != turnSessEpoch ||
						m.sessionDeleteEpoch[mySessID] != turnDelEpoch ||
						rt.turnEpoch != myTurnEpoch ||
						rt.draining
					dupAdmit := slices.Contains(session.AcceptedDeliveryIDs, deliveryID)
					var admitRev uint64
					var admitSnap Session
					if !mgrClosedAdmit && !canceledAdmit && !detachedAdmit && !dupAdmit {
						admitSnap = cloneSession(session)
						stampSnapshotCoordProvenanceLocked(&admitSnap, rt)
						admitSnap.AcceptedDeliveryIDs = append(admitSnap.AcceptedDeliveryIDs, deliveryID)
						rt.storeRev++
						admitRev = rt.storeRev
						if store == nil {
							session.AcceptedDeliveryIDs = append(session.AcceptedDeliveryIDs, deliveryID)
							clearProvisionalDeliveryLocked()
						}
					}
					m.mu.Unlock()
					switch {
					case mgrClosedAdmit || canceledAdmit:
						cancelErr := ctx.Err()
						if cancelErr == nil {
							if mgrClosedAdmit {
								cancelErr = ErrManagerClosed
							} else {
								cancelErr = context.Canceled
							}
						}
						rollbackUncommittedBatch(turnIter, false, cancelErr)
						break turnLoop
					case detachedAdmit:
						rollbackUncommittedBatch(turnIter, false, ErrSessionReplaced)
						break turnLoop
					case dupAdmit:
						rollbackUncommittedBatch(turnIter, false, ErrDeliveryAlreadyAccepted)
						break turnLoop
					}
					if store != nil {
						preCommitCheck := func() error {
							if err := ctx.Err(); err != nil {
								return err
							}
							if m.closed {
								return ErrManagerClosed
							}
							if rt.cancelRequestedTurnEpoch == myTurnEpoch {
								return context.Canceled
							}
							if rt.turnEpoch != myTurnEpoch || rt.draining ||
								m.sessions[mySessID] != rt || rt.Session != session ||
								rt.sessionEpoch.Load() != turnSessEpoch || m.sessionDeleteEpoch[mySessID] != turnDelEpoch {
								return ErrSessionReplaced
							}
							if slices.Contains(session.AcceptedDeliveryIDs, deliveryID) {
								return ErrDeliveryAlreadyAccepted
							}
							if strings.TrimSpace(session.BackendID) != strings.TrimSpace(activeBackendID) ||
								activeBackendInst == nil || m.backends[activeBackendID] != activeBackendInst ||
								m.backendGen[activeBackendID] != activeBackendGen ||
								rt.contextChanged || session.ContextEpoch != iterFrozenPolicy.ContextEpoch ||
								!sameEffectiveModel(session.Model, activeModel) ||
								(hasExpectedContextEpoch && session.ContextEpoch != expectedContextEpoch) {
								return fmt.Errorf("%w: session route or context epoch drifted before delivery commit", ErrSessionPolicyDrift)
							}
							return nil
						}
						admitFileSeq, admitCoordDelSeq, admitWrittenInfo, admitSaveErr := m.saveSessionOrderedEpochDelCoordWithHooks(
							mySessID, rt, turnSessEpoch, turnDelEpoch, admitRev, &admitSnap,
							preCommitCheck,
							func() {
								if !slices.Contains(session.AcceptedDeliveryIDs, deliveryID) {
									session.AcceptedDeliveryIDs = append(session.AcceptedDeliveryIDs, deliveryID)
								}
								clearProvisionalDeliveryLocked()
							},
						)
						if admitSaveErr != nil {
							rbErr := admitSaveErr
							if !errors.Is(admitSaveErr, context.Canceled) &&
								!errors.Is(admitSaveErr, context.DeadlineExceeded) &&
								!errors.Is(admitSaveErr, ErrManagerClosed) &&
								!errors.Is(admitSaveErr, ErrSessionReplaced) &&
								!errors.Is(admitSaveErr, ErrDeliveryAlreadyAccepted) {
								rbErr = fmt.Errorf("persist accepted delivery: %w", admitSaveErr)
							}
							rollbackUncommittedBatch(turnIter, false, rbErr)
							break turnLoop
						}
						if admitFileSeq > 0 {
							batchSavedRev = admitRev
							batchSavedFileSeq = admitFileSeq
							batchSavedCoordDelSeq = admitCoordDelSeq
							batchSavedWrittenInfo = admitWrittenInfo
						}
					}
					receiptCommitted = true
				}
				batchEnteredBackend = true
				anyTurnEnteredBackend = true
				if turnIter == 0 {
					if deliveryID != "" {
						deliveryAdmitted = true
					}
					notifyAdmitted(nil)
				}
				evTarget := turnEventTarget{
					rt:                    rt,
					session:               session,
					sessionID:             mySessID,
					sessionEpoch:          turnSessEpoch,
					delEpoch:              turnDelEpoch,
					turnEpoch:             myTurnEpoch,
					turnBatchSeq:          curTurnBatchSeq,
					turnStartContextEpoch: batchStartSnap.ContextEpoch,
					activeBackendID:       strings.TrimSpace(activeBackendID),
					activeModel:           strings.TrimSpace(activeModel),
					asstIdx:               curAsstIdx,
					asstMsgID:             curAsstMsgID,
				}
				curDispatch := newDispatchBatchItems(curGuard, batchItems)
				if turnIter == 0 && deliveryID != "" {
					deliveryBatchID = curDispatch.ID()
				}
				curReq.guard = curGuard
				curReq.dispatch = curDispatch
				if !opts.isScheduled && finished == nil && curReq.DrainSteer != nil {
					steerGuard := curGuard
					steerBackendID := iterBackendID
					steerBackendInst := iterBackendInst
					steerBackendGen := iterBackendGen
					steerModel := iterModel
					steerContextEpoch := iterFrozenPolicy.ContextEpoch
					steerScope := iterScopeBinding.Clone()
					steerScopeRoot := iterFrozenPolicy.ScopeRoot
					steerFollow := iterFrozenPolicy.FollowActiveFile
					steerScopeEpoch := iterFrozenPolicy.ScopeEpoch
					curReq.reserveSteer = func() *SteeredBatch {
						m.mu.RLock()
						live := !m.closed &&
							m.sessions[mySessID] == rt &&
							rt.Session == session &&
							rt.sessionEpoch.Load() == turnSessEpoch &&
							m.sessionDeleteEpoch[mySessID] == turnDelEpoch &&
							rt.Running &&
							!rt.draining &&
							!rt.isCancelRequestedLocked() &&
							rt.turnEpoch == myTurnEpoch &&
							rt.pendingSteer == nil &&
							len(rt.queuedItems) > 0
						curActiveWritable := rt.activeWritable
						expectedContextEpoch := rt.turnStartSettings.contextEpoch
						if live && rt.hasSelfCommittedSettings &&
							rt.selfCommittedTurnEpoch == myTurnEpoch &&
							rt.selfCommittedBatchSeq == rt.turnBatchSeq {
							expectedContextEpoch = rt.selfCommittedSettings.contextEpoch
						}
						m.mu.RUnlock()
						if !live {
							return nil
						}
						blocked := m.verifySessionWorktreeBeforeDequeue(rt, session, env)
						if !blocked && hasDirPin && dirPin.Active() {
							if dirPin.Verify() != nil {
								blocked = true
							}
						}
						if !blocked {
							if err := m.checkBeforeDequeue(mySessID); err != nil {
								blocked = true
							}
						}
						var qctx queueClassifyContext
						if !blocked {
							qctx = m.prepareQueueClassifyContext(mySessID, turnEngine)
						}
						pol, hasPol := qctx.pol, qctx.hasPol
						// Single atomic critical section: partition rt.queuedItems
						// item-by-item, quarantining stale items and transferring
						// eligible same-turn QueuedItems directly into rt.pendingSteer.
						m.mu.Lock()
						if m.closed ||
							m.sessions[mySessID] != rt ||
							rt.Session != session ||
							rt.sessionEpoch.Load() != turnSessEpoch ||
							m.sessionDeleteEpoch[mySessID] != turnDelEpoch ||
							!rt.Running ||
							rt.draining ||
							rt.isCancelRequestedLocked() ||
							rt.turnEpoch != myTurnEpoch ||
							rt.pendingSteer != nil {
							m.mu.Unlock()
							return nil
						}
						if !blocked && hasPol && pol.Initialized {
							polNewer := pol.Deleted || pol.DeleteSeq > rt.coordDelSeq || pol.PendingRebind || pol.CommitSeq > rt.coordCommitSeq
							if polNewer {
								localBID := strings.TrimSpace(session.BackendID)
								localModel := strings.TrimSpace(session.Model)
								if pol.Deleted || pol.PendingRebind ||
									(pol.ForceReadOnly && !session.ForceReadOnly) ||
									((pol.Mode == ModeAsk || pol.Mode == ModePlan) && session.Mode != pol.Mode && curActiveWritable) ||
									(pol.BackendID != "" && pol.BackendID != localBID) ||
									(!sameEffectiveModel(pol.Model, localModel) && (pol.Model != "" || pol.CommitSeq > rt.coordCommitSeq)) ||
									pol.ContextEpoch > session.ContextEpoch ||
									pol.ContextEpoch > expectedContextEpoch {
									blocked = true
								}
							}
						}
						if blocked {
							if len(rt.queuedItems) > 0 || len(rt.deliveringSteers) > 0 || rt.pendingSteer != nil {
								m.isolateQueuedForReconfirmLocked(mySessID, rt)
								m.mu.Unlock()
								m.notify()
								return nil
							}
							m.mu.Unlock()
							return nil
						}
						if len(rt.queuedItems) == 0 {
							m.mu.Unlock()
							return nil
						}
						var compatItems []QueuedItem
						var quarItems []QueuedItem
						for _, it := range rt.queuedItems {
							cp := it.clone()
							if compat, _, _ := m.classifyQueuedItemLocked(rt, session, cp, qctx); compat {
								compatItems = append(compatItems, cp)
							} else {
								quarItems = append(quarItems, cp)
							}
						}
						if len(quarItems) > 0 {
							m.appendStaleItemsIdempotentLocked(mySessID, rt, quarItems...)
						}
						curSessScopeEpoch := session.ScopeEpoch
						if rt.localScopeEpoch > curSessScopeEpoch {
							curSessScopeEpoch = rt.localScopeEpoch
						}
						turnScopeOK := session.ScopeRoot == steerScopeRoot &&
							session.FollowActiveFile == steerFollow &&
							curSessScopeEpoch == steerScopeEpoch &&
							(!steerScope.Captured || (qctx.hasCurScope && steerScope.Equal(qctx.curScope)))
						canSteerTurn := turnScopeOK &&
							strings.TrimSpace(session.BackendID) == steerBackendID &&
							steerBackendInst != nil &&
							m.backends[steerBackendID] == steerBackendInst &&
							m.backendGen[steerBackendID] == steerBackendGen &&
							!rt.contextChanged &&
							session.ContextEpoch == steerContextEpoch &&
							sameEffectiveModel(session.Model, steerModel)
						if canSteerTurn {
							for _, it := range compatItems {
								if it.Origin.BackendID != steerBackendID ||
									it.Origin.BackendInst != steerBackendInst ||
									it.Origin.BackendGen != steerBackendGen ||
									!sameEffectiveModel(it.Origin.Model, steerModel) ||
									it.Origin.ContextEpoch != steerContextEpoch ||
									(steerScope.Captured && !it.Origin.Scope.Equal(steerScope)) {
									canSteerTurn = false
									break
								}
							}
						}
						if !canSteerTurn || len(compatItems) == 0 {
							rt.queuedItems = compatItems
							m.mu.Unlock()
							if len(quarItems) > 0 {
								m.notify()
							}
							return nil
						}
						reservedItems := compatItems
						rt.queuedItems = nil
						sText, sAtts := mergeQueuedItems(reservedItems)
						if strings.TrimSpace(sText) == "" {
							m.mu.Unlock()
							m.notify()
							return nil
						}
						var sb *SteeredBatch
						sb = newSteeredBatch(
							steerGuard,
							reservedItems,
							sText,
							sAtts,
							func() error {
								if rt.pendingSteer != sb {
									return context.Canceled
								}
								return nil
							},
							func() {
								if rt.pendingSteer == sb {
									rt.pendingSteer = nil
								}
								// Commit the steered user+assistant message bubbles inside the
								// same Manager.mu handoff critical section (zero external
								// callbacks, zero postUI, zero disk I/O before base.RoundTrip)
								// so chronological ordering is preserved against concurrent
								// local exchanges (e.g. /help) while the HTTP request is in flight.
								if !m.closed &&
									m.sessions[evTarget.sessionID] == evTarget.rt &&
									evTarget.rt.Session == evTarget.session &&
									evTarget.rt.sessionEpoch.Load() == evTarget.sessionEpoch &&
									m.sessionDeleteEpoch[evTarget.sessionID] == evTarget.delEpoch &&
									evTarget.rt.turnEpoch == evTarget.turnEpoch {
									newIdx, newID, _ := m.applyEventLocked(evTarget.rt, evTarget.session, evTarget.asstIdx, evTarget.asstMsgID, Event{Kind: EventUserInjected, Text: sText, Attachments: sAtts}, turnEngine, false)
									evTarget.asstIdx = newIdx
									if newID != "" {
										evTarget.asstMsgID = newID
									}
								}
							},
							func() {
								m.notify()
							},
							func(abortErr error) {
								abortQctx := m.prepareQueueClassifyContext(mySessID, turnEngine, reservedItems...)
								var cancelHook func(string, string, []ContextAttachment, error)
								var cancelItemsHook func(string, []QueuedItem, error)
								var compatItems []QueuedItem
								m.mu.Lock()
								if rt.pendingSteer == sb {
									rt.pendingSteer = nil
								}
								mgrClosedAbort := m.closed
								curRTAbort := m.sessions[mySessID]
								stillSameDel := m.sessionDeleteEpoch[mySessID] == turnDelEpoch
								isDrift := errors.Is(abortErr, ErrSessionPolicyDrift)
								isDeleted := errors.Is(abortErr, ErrSessionReplaced) || errors.Is(abortErr, ErrManagerClosed)
								if !mgrClosedAbort && !isDeleted && stillSameDel {
									var quarItems []QueuedItem
									for _, it := range reservedItems {
										cp := it.clone()
										if isDrift || curRTAbort == nil || curRTAbort.Session == nil {
											quarItems = append(quarItems, cp)
											continue
										}
										compat, _, _ := m.classifyQueuedItemLocked(curRTAbort, curRTAbort.Session, cp, abortQctx)
										if compat {
											compatItems = append(compatItems, cp)
										} else {
											quarItems = append(quarItems, cp)
										}
									}
									if len(quarItems) > 0 {
										if curRTAbort != nil {
											m.prependStaleItemsIdempotentLocked(mySessID, curRTAbort, quarItems...)
										} else {
											m.prependOrphanedItemsIdempotentLocked(mySessID, quarItems...)
										}
									}
									if len(compatItems) > 0 {
										cancelHook = m.onAsyncPreBackendCancelHook
										cancelItemsHook = m.onAsyncPreBackendCancelItemsHook
									}
								}
								m.mu.Unlock()
								if len(compatItems) > 0 {
									if cancelItemsHook != nil {
										cloned := make([]QueuedItem, len(compatItems))
										for i, it := range compatItems {
											cloned[i] = it.clone()
										}
										cancelItemsHook(mySessID, cloned, abortErr)
									}
									if cancelHook != nil {
										cText, cAtts := mergeQueuedItems(compatItems)
										cancelHook(mySessID, cText, slices.Clone(cAtts), abortErr)
									}
								}
								m.notify()
							},
						)
						rt.pendingSteer = sb
						m.mu.Unlock()
						m.notify()
						return sb
					}
				} else {
					curReq.reserveSteer = nil
				}
				turnErr = backend.RunTurn(turnCtx, curReq, func(ev Event) {
					emitMu.Lock()
					defer emitMu.Unlock()
					if ctx.Err() == nil && ev.Kind == EventToolDone {
						ev.blocked = curReq.blockedCommand(ev)
					}
					m.applyEventBound(&evTarget, ev, turnEngine)
					if ev.Kind == EventDone && (ev.StopReason == "cancelled" || ev.StopReason == "canceled") {
						cancel()
					}
				})
				iterCancel()
				m.mu.RLock()
				leftoverSteer := rt.pendingSteer
				m.mu.RUnlock()
				if leftoverSteer != nil {
					abortErr := turnErr
					if abortErr == nil {
						abortErr = ctx.Err()
					}
					leftoverSteer.Abort(abortErr)
					m.mu.Lock()
					if rt.pendingSteer == leftoverSteer {
						rt.pendingSteer = nil
					}
					m.mu.Unlock()
				}
				m.mu.RLock()
				curAsstIdx = evTarget.asstIdx
				curAsstMsgID = evTarget.asstMsgID
				m.mu.RUnlock()
				if env != nil && env.service != nil {
					if bindErr := env.service.worktreeBindingErr(); bindErr != nil {
						if turnErr == nil {
							turnErr = bindErr
						} else if ctx.Err() == nil && !errors.Is(turnErr, ErrWorktreeUnavailable) {
							turnErr = errors.Join(bindErr, turnErr)
						}
					}
				}
				// P0-1 / P1-2: If a transport-tracked backend exited with
				// GuaranteedUnsent() == true (e.g., invalid URL, missing model,
				// missing key, stopped or route-drifted BEFORE touching network
				// transport), roll back the uncommitted user+assistant messages
				// AND surgically compensate ONLY this deliveryID receipt so
				// unsent prompts/deliveries never linger or lose retryability.
				if curDispatch.GuaranteedUnsent() && !batchRolledBack {
					abortErr := curDispatch.AbortErr()
					if abortErr == nil {
						abortErr = turnErr
					}
					if abortErr == nil {
						abortErr = ctx.Err()
					}
					if abortErr == nil {
						abortErr = context.Canceled
					}
					m.mu.RLock()
					mgrClosedPost := m.closed
					m.mu.RUnlock()
					isDrift := errors.Is(abortErr, ErrSessionPolicyDrift)
					isReplaced := errors.Is(abortErr, ErrSessionReplaced)
					compensateUnsent := turnIter == 0 && deliveryID != ""
					if compensateUnsent {
						deliveryOutcome = DeliveryOutcomeGuaranteedUnsent
						deliveryOutcomeErr = abortErr
						deliverySessionReplaced = isReplaced
						deliveryOutcomeRecorded = true
					}
					batchEnteredBackend = false
					if isDrift {
						rollbackUncommittedBatch(turnIter, true, abortErr, compensateUnsent)
						if turnIter == 0 {
							anyTurnEnteredBackend = false
						}
					} else if isReplaced || mgrClosedPost {
						rollbackUncommittedBatch(turnIter, false, abortErr, compensateUnsent)
						if turnIter == 0 {
							anyTurnEnteredBackend = false
						}
					} else {
						rollbackUncommittedBatch(turnIter, !mgrClosedPost && (turnIter > 0 || opts.fromAsyncDequeue), abortErr, compensateUnsent)
						if turnIter == 0 {
							anyTurnEnteredBackend = false
							if finished == nil && opts.onAdmitted == nil && !opts.fromAsyncDequeue && deliveryID == "" && !mgrClosedPost {
								asyncPreBackendCancelErr = abortErr
							}
						}
					}
					break turnLoop
				}
				if turnIter == 0 && deliveryID != "" && !deliveryOutcomeRecorded {
					deliveryOutcomeRecorded = true
					if turnErr == nil && ctx.Err() == nil {
						deliveryOutcome = DeliveryOutcomeDelivered
					} else {
						deliveryOutcome = DeliveryOutcomeUnknown
						deliveryOutcomeErr = turnErr
						if deliveryOutcomeErr == nil {
							deliveryOutcomeErr = ctx.Err()
						}
					}
				}
				batchItems = nil
			}
			if turnErr != nil && ctx.Err() == nil {
				m.mu.Lock()
				stillOwn := !m.closed &&
					m.sessions[mySessID] == rt &&
					rt.Session == session &&
					rt.sessionEpoch.Load() == turnSessEpoch &&
					m.sessionDeleteEpoch[mySessID] == turnDelEpoch &&
					rt.turnEpoch == myTurnEpoch
				if stillOwn && curAsstIdx >= 0 && curAsstIdx < len(session.Messages) &&
					(curAsstMsgID == "" || session.Messages[curAsstIdx].ID == curAsstMsgID) &&
					session.Messages[curAsstIdx].Error == "" {
					session.Messages[curAsstIdx].Error = turnErr.Error()
					rt.msgRev++
				}
				m.mu.Unlock()
			}

			if turnEngine != nil && curCheckpointID != "" {
				turnEngine.EndCheckpointTurn(curCheckpointID)
				curCheckpointID = ""
			}

			iterWorktreeInvalid := m.verifySessionWorktreeBeforeDequeue(rt, session, env)
			if !iterWorktreeInvalid && hasDirPin && dirPin.Active() {
				if dirPin.Verify() != nil {
					iterWorktreeInvalid = true
				}
			}
			iterDequeueChecked := false
			iterDequeueBlocked := false
			checkForeignDequeueDrift := func() bool {
				pol, hasPol := m.LatestEffectivePolicy(mySessID)
				if !hasPol || !pol.Initialized {
					return false
				}
				m.mu.RLock()
				defer m.mu.RUnlock()
				if m.sessions[mySessID] != rt || rt.Session != session {
					return true
				}
				polNewer := pol.Deleted || pol.DeleteSeq > rt.coordDelSeq || pol.PendingRebind || pol.CommitSeq > rt.coordCommitSeq
				if !polNewer {
					return false
				}
				localBID := strings.TrimSpace(session.BackendID)
				localModel := strings.TrimSpace(session.Model)
				return pol.Deleted || pol.PendingRebind ||
					(pol.ForceReadOnly && !session.ForceReadOnly) ||
					(pol.BackendID != "" && pol.BackendID != localBID) ||
					(pol.Model != "" && localModel != "" && !strings.EqualFold(localModel, "default") && pol.Model != localModel) ||
					pol.ContextEpoch > session.ContextEpoch
			}
			if !iterWorktreeInvalid && ctx.Err() == nil {
				m.mu.RLock()
				hasQueued := !m.closed &&
					m.sessions[mySessID] == rt &&
					rt.Session == session &&
					rt.sessionEpoch.Load() == turnSessEpoch &&
					m.sessionDeleteEpoch[mySessID] == turnDelEpoch &&
					rt.turnEpoch == myTurnEpoch &&
					!rt.isCancelRequestedLocked() &&
					len(rt.queuedItems) > 0
				m.mu.RUnlock()
				if hasQueued {
					iterDequeueChecked = true
					if err := m.checkBeforeDequeue(mySessID); err != nil {
						iterDequeueBlocked = true
					} else if checkForeignDequeueDrift() {
						iterDequeueBlocked = true
					}
				}
			}
		recheckInlineDequeue:
			m.mu.Lock()
			ownTurn := m.sessions[mySessID] == rt && rt.turnEpoch == myTurnEpoch
			sameTurn := ownTurn &&
				rt.Session == session &&
				rt.sessionEpoch.Load() == turnSessEpoch &&
				m.sessionDeleteEpoch[mySessID] == turnDelEpoch
			stillAttached := !m.closed && sameTurn
			if !finalizedMsg && sameTurn && curAsstIdx >= 0 && curAsstIdx < len(session.Messages) &&
				(curAsstMsgID == "" || session.Messages[curAsstIdx].ID == curAsstMsgID) {
				startMi := batchStartAsstIdx
				if startMi < 0 || startMi > curAsstIdx {
					startMi = curAsstIdx
				}
				for mi := startMi; mi <= curAsstIdx && mi < len(session.Messages); mi++ {
					if session.Messages[mi].Role != "assistant" {
						continue
					}
					session.Messages[mi].Done = true
					failed := turnErr != nil || session.Messages[mi].Error != ""
					session.Messages[mi].finishProgress(ctx.Err() != nil, failed && !errors.Is(turnErr, errClaudeBackgroundDisconnected))
				}
				if curAsstIdx == len(session.Messages)-1 {
					session.PlanSteps = slices.Clone(session.Messages[curAsstIdx].PlanSteps)
					session.PlanIntro = session.Messages[curAsstIdx].PlanIntro
				}
				if !opts.isScheduled && turnErr == nil && ctx.Err() == nil && session.Messages[curAsstIdx].Error == "" {
					session.Messages[curAsstIdx].captureScheduleProposal(curReq, activeBackendID)
					session.Messages[curAsstIdx].capturePlanProposal(curReq)
				}
				rt.msgRev++
			}
			finalizedMsg = true
			if sameTurn {
				session.UpdatedAt = time.Now()
			}
			worktreeInvalid := iterWorktreeInvalid ||
				(env != nil && env.service != nil && env.service.worktreeBindingErr() != nil) ||
				errors.Is(turnErr, ErrWorktreeUnavailable)
			if !worktreeInvalid && !iterDequeueChecked && stillAttached && !rt.isCancelRequestedLocked() && len(rt.queuedItems) > 0 && ctx.Err() == nil && backend != nil && curInitialSaveErr == nil {
				m.mu.Unlock()
				iterWorktreeInvalid = m.verifySessionWorktreeBeforeDequeue(rt, session, env)
				if !iterWorktreeInvalid && hasDirPin && dirPin.Active() {
					if dirPin.Verify() != nil {
						iterWorktreeInvalid = true
					}
				}
				iterDequeueChecked = true
				if !iterWorktreeInvalid {
					if err := m.checkBeforeDequeue(mySessID); err != nil {
						iterDequeueBlocked = true
					} else if checkForeignDequeueDrift() {
						iterDequeueBlocked = true
					}
				}
				goto recheckInlineDequeue
			}
			dequeueBlocked := worktreeInvalid || iterDequeueBlocked
			if dequeueBlocked && stillAttached && (len(rt.queuedItems) > 0 || len(rt.deliveringSteers) > 0 || rt.pendingSteer != nil) {
				m.isolateQueuedForReconfirmLocked(mySessID, rt)
			}
			hasEligibleQueued := stillAttached && !rt.isCancelRequestedLocked() && len(rt.queuedItems) > 0 && ctx.Err() == nil && backend != nil && curInitialSaveErr == nil && !dequeueBlocked
			if !hasEligibleQueued {
				// Mark draining under the same lock that observed an empty or
				// blocked queue so no follow-up can be orphaned while env/ACP
				// teardown completes.
				batchItems = nil
				if ownTurn {
					rt.draining = true
				}
				m.mu.Unlock()
				break
			}

			// P1-1: Persist the just-completed turn durably to disk FIRST
			// (falling back to mergeTurnCompletionOnDisk on benign metadata
			// conflicts such as cross-window rename/pin) BEFORE dequeuing the
			// next queued prompt so a follow-up conflict can NEVER lose this
			// turn's completed assistant reply.
			var compSaveRev uint64
			var compSnap Session
			var compWSRoot string
			if store != nil {
				rt.storeRev++
				compSaveRev = rt.storeRev
				compSnap = cloneSession(session)
				stampSnapshotCoordProvenanceLocked(&compSnap, rt)
				compWSRoot = session.WorkspaceRoot
			}
			prevBatchStartSnap := batchStartSnap
			prevUserMsgID := batchUserMsgID
			prevAsstMsgID := batchAsstMsgID
			prevBatchSeq := curTurnBatchSeq
			m.mu.Unlock()

			if store != nil {
				_, _, _, compSaveErr := m.saveSessionOrderedEpochDelCoordWithHooks(mySessID, rt, turnSessEpoch, turnDelEpoch, compSaveRev, &compSnap, turnSavePreCommitCheck, nil)
				if errors.Is(compSaveErr, ErrSessionVersionConflict) {
					wsForMerge := compWSRoot
					if isEmptyFSPath(wsForMerge) {
						wsForMerge = compSnap.WorkspaceRoot
					}
					compSaveErr = m.mergeTurnCompletionOnDisk(
						wsForMerge, mySessID, rt, session, turnSessEpoch, turnDelEpoch, myTurnEpoch, prevBatchSeq,
						turnCoordPathKey, turnCoordDelSeq,
						&prevBatchStartSnap, prevUserMsgID, prevAsstMsgID, &compSnap, true,
					)
				}
				if compSaveErr != nil {
					m.mu.Lock()
					stillOwn := !m.closed &&
						m.sessions[mySessID] == rt &&
						rt.Session == session &&
						rt.sessionEpoch.Load() == turnSessEpoch &&
						m.sessionDeleteEpoch[mySessID] == turnDelEpoch &&
						rt.turnEpoch == myTurnEpoch
					if stillOwn {
						if len(rt.queuedItems) > 0 || len(rt.deliveringSteers) > 0 || rt.pendingSteer != nil {
							m.isolateQueuedForReconfirmLocked(mySessID, rt)
						}
						rt.LastSaveError = compSaveErr.Error()
						if finished == nil && curAsstIdx >= 0 && curAsstIdx < len(session.Messages) &&
							(curAsstMsgID == "" || session.Messages[curAsstIdx].ID == curAsstMsgID) &&
							session.Messages[curAsstIdx].Error == "" {
							if errors.Is(compSaveErr, ErrSessionReplaced) {
								session.Messages[curAsstIdx].Error = compSaveErr.Error()
							} else {
								session.Messages[curAsstIdx].Error = scheduleErrorf("saving conversation: %w", "保存执行对话失败：%w", compSaveErr).Error()
							}
							rt.msgRev++
						}
						if finished != nil {
							if errors.Is(compSaveErr, ErrSessionReplaced) {
								if turnErr == nil {
									turnErr = ErrSessionReplaced
								} else if !errors.Is(turnErr, ErrSessionReplaced) {
									turnErr = errors.Join(turnErr, ErrSessionReplaced)
								}
							} else {
								turnErr = errors.Join(turnErr, scheduleErrorf("saving conversation: %w", "保存执行对话失败：%w", compSaveErr))
							}
						}
					}
					if m.sessions[mySessID] == rt && rt.turnEpoch == myTurnEpoch {
						rt.draining = true
					}
					completedTurnPersisted = true
					m.mu.Unlock()
					break
				}
				m.notify()
			}

			dequeueQctx := m.prepareQueueClassifyContext(mySessID, turnEngine)
			m.mu.Lock()
			ownTurn = m.sessions[mySessID] == rt && rt.turnEpoch == myTurnEpoch
			sameTurn = ownTurn &&
				rt.Session == session &&
				rt.sessionEpoch.Load() == turnSessEpoch &&
				m.sessionDeleteEpoch[mySessID] == turnDelEpoch
			stillAttached = !m.closed && sameTurn
			if stillAttached && dequeueQctx.hasCurScope {
				curLocalScopeEpoch := session.ScopeEpoch
				if rt.localScopeEpoch > curLocalScopeEpoch {
					curLocalScopeEpoch = rt.localScopeEpoch
				}
				if dequeueQctx.hasPol && dequeueQctx.pol.Initialized && dequeueQctx.pol.ScopeEpoch > curLocalScopeEpoch {
					curLocalScopeEpoch = dequeueQctx.pol.ScopeEpoch
				}
				if session.ScopeRoot != dequeueQctx.curScope.ScopeRoot ||
					session.FollowActiveFile != dequeueQctx.curScope.FollowActiveFile ||
					curLocalScopeEpoch != dequeueQctx.curScope.ScopeEpoch {
					m.mu.Unlock()
					dequeueQctx = m.prepareQueueClassifyContext(mySessID, turnEngine)
					m.mu.Lock()
					ownTurn = m.sessions[mySessID] == rt && rt.turnEpoch == myTurnEpoch
					sameTurn = ownTurn &&
						rt.Session == session &&
						rt.sessionEpoch.Load() == turnSessEpoch &&
						m.sessionDeleteEpoch[mySessID] == turnDelEpoch
					stillAttached = !m.closed && sameTurn
				}
			}
			var nextText string
			var nextAtts []ContextAttachment
			var nextBID string
			var nextBInst Backend
			batchItems = nil
			if stillAttached && !rt.isCancelRequestedLocked() && len(rt.queuedItems) > 0 && ctx.Err() == nil && backend != nil {
				eligible, resolvedBID, resolvedBInst := m.resolveNextQueuedBatchWithPolicyLocked(rt, session, dequeueQctx)
				if len(eligible) > 0 {
					batchItems = eligible
					nextText, nextAtts = mergeQueuedItems(eligible)
					nextBID = resolvedBID
					nextBInst = resolvedBInst
				}
			}
			if nextText == "" {
				batchItems = nil
				completedTurnPersisted = true
				if ownTurn {
					rt.draining = true
				}
				m.mu.Unlock()
				break
			}

			// P0-1: If the user switched session backend before submitting this
			// follow-up, transition cleanly to the selected backend (wrapping
			// with env.service when guarded) instead of sending B's prompt/model
			// to old backend A. If the new backend cannot execute inside this
			// guarded env, isolate the follow-up to PendingReconfirmEntries.
			var prevACPToClose *ACPBackend
			if nextBID != activeBackendID || (nextBInst != nil && nextBInst != activeBackendInst) {
				nextBackend := nextBInst
				canSwitch := nextBackend != nil
				if canSwitch && env != nil {
					switch b := nextBackend.(type) {
					case scheduledDirectBackend:
						nextBackend = b.withScheduledTools(env.service)
					case *ClaudeCLIBackend, *ACPBackend:
						if env.server == nil {
							canSwitch = false
						}
					default:
						if env.isolated || opts.isScheduled {
							canSwitch = false
						}
					}
				}
				if !canSwitch {
					if len(batchItems) > 0 {
						m.prependStaleItemsIdempotentLocked(mySessID, rt, batchItems...)
					}
					if len(rt.queuedItems) > 0 || len(rt.deliveringSteers) > 0 || rt.pendingSteer != nil {
						m.isolateQueuedForReconfirmLocked(mySessID, rt)
					}
					batchItems = nil
					completedTurnPersisted = true
					if ownTurn {
						rt.draining = true
					}
					m.mu.Unlock()
					break
				}
				if nextBID != activeBackendID {
					delete(m.mcpRuntime, mySessID)
				}
				if ab, ok := backend.(*ACPBackend); ok && ab != nextBackend && (finished != nil || isolated || (ownsEnv && env != nil && env.server != nil)) {
					prevACPToClose = ab
				}
				backend = nextBackend
				backendID = nextBackend.ID()
				activeBackendID = backendID
				activeBackendInst = nextBInst
				activeBackendGen = m.backendGen[activeBackendID]
				rt.turnBackendID = backendID
				session.BackendID = backendID
				session.BackendKind = nextBackend.Kind()
				curReq.approvalBackendID = backendID
				curReq.claudeAutoCompact = ""
			}
			activeModel = strings.TrimSpace(session.Model)
			rt.contextChanged = false

			effMode, effApproval, effRO := effectiveTurnPolicy(session)
			effWritable := !effRO
			if session.ForceReadOnly {
				session.Mode = effMode
				session.Approval = effApproval
			}
			followBinding := dequeueQctx.curScope
			followBindingErr := dequeueQctx.curScopeErr
			if len(batchItems) > 0 && batchItems[0].Origin.Scope.Captured {
				followBinding = batchItems[0].Origin.Scope
				if dequeueQctx.hasCurScope && !followBinding.Equal(dequeueQctx.curScope) {
					followBindingErr = fmt.Errorf("%w: queued batch scope no longer matches current scope", ErrSessionPolicyDrift)
				} else if dequeueQctx.curScopeErr != nil && turnEngine != nil {
					followBindingErr = dequeueQctx.curScopeErr
				} else {
					followBindingErr = nil
				}
			}
			followScope, followScopeErr := m.resolveTurnScopeFromBindingLocked(session, turnEngine, isolated, opts.isScheduled, env, boundDir, followBinding, dequeueQctx.curActiveFile, followBindingErr)
			if followScopeErr == nil && !isolated && len(batchItems) > 0 {
				batchScope := batchItems[0].Origin.Scope
				scopeMismatch := false
				if batchScope.Captured {
					if batchScope.FollowActiveFile {
						if len(followScope.workspaceRoots) > 1 && followScope.scopeRoot != batchScope.EffectiveRoot {
							scopeMismatch = true
						}
					} else if followScope.scopeRoot != batchScope.ScopeRoot && followScope.scopeRoot != batchScope.EffectiveRoot {
						scopeMismatch = true
					}
					if dequeueQctx.hasCurScope && !batchScope.Equal(dequeueQctx.curScope) {
						scopeMismatch = true
					}
				}
				if scopeMismatch {
					followScopeErr = fmt.Errorf("%w: resolved scope %q does not match queued batch scope", ErrSessionPolicyDrift, followScope.scopeRoot)
				}
			}
			if followScopeErr != nil {
				if len(batchItems) > 0 {
					m.prependStaleItemsIdempotentLocked(mySessID, rt, batchItems...)
				}
				if len(rt.queuedItems) > 0 || len(rt.deliveringSteers) > 0 || rt.pendingSteer != nil {
					m.isolateQueuedForReconfirmLocked(mySessID, rt)
				}
				batchItems = nil
				completedTurnPersisted = true
				if !errors.Is(followScopeErr, ErrSessionPolicyDrift) {
					turnErr = followScopeErr
				}
				if ownTurn {
					rt.draining = true
				}
				m.mu.Unlock()
				if prevACPToClose != nil {
					prevACPToClose.CloseSession(mySessID)
				}
				break
			}
			if env != nil && env.service != nil {
				env.service.req.approvalBackendID = activeBackendID
				env.service.req.Mode = effMode
				env.service.req.Approval = effApproval
				env.service.req.Model = session.Model
				if !isolated && !opts.isScheduled {
					env.service.req.ScopeRoot = followScope.scopeRoot
					env.service.req.WorkspaceRoots = followScope.workspaceRoots
				}
			}
			rt.activeWritable = effWritable
			if exec := m.activeTurns[myActiveTurnID]; exec != nil {
				exec.writable = effWritable
			}
			followNow := time.Now()
			followTurnID := fmt.Sprintf("turn-%d-%d", followNow.UnixNano(), queuedPromptSeq.Add(1))
			session.attachLegacyPlan()
			followHistory := cloneMessages(session.Messages)
			if !isolated && turnEngine != nil && backend != nil && effWritable {
				if env != nil {
					if opts.isScheduled {
						curCheckpointID = turnEngine.BeginTaskCheckpoint(mySessID, followTurnID, DeriveTitleFromPrompt(nextText))
					} else {
						curCheckpointID = turnEngine.BeginCheckpointTurn(mySessID, followTurnID, DeriveTitleFromPrompt(nextText))
					}
					cpID := curCheckpointID
					env.service.checkpoint.Store(&cpID)
				} else {
					curCheckpointID = turnEngine.BeginCheckpointTurn(mySessID, followTurnID, DeriveTitleFromPrompt(nextText))
				}
			}
			followUserMsg := Message{
				ID:           "u-" + followTurnID,
				Role:         "user",
				Text:         nextText,
				Attachments:  append([]ContextAttachment(nil), nextAtts...),
				CheckpointID: curCheckpointID,
				Done:         true,
				CreatedAt:    followNow,
			}
			followAsstMsg := Message{
				ID:        "a-" + followTurnID,
				Role:      "assistant",
				CreatedAt: followNow,
			}
			batchPreSnap = cloneSession(session)
			batchUserMsgID = followUserMsg.ID
			batchAsstMsgID = followAsstMsg.ID
			batchPrevMsgLen = len(session.Messages)
			batchPrevPlanSteps = slices.Clone(session.PlanSteps)
			batchPrevPlanIntro = session.PlanIntro
			batchPrevUpdatedAt = session.UpdatedAt
			batchEnteredBackend = false
			session.PlanSteps = nil
			session.PlanIntro = ""
			session.Messages = append(session.Messages, followUserMsg, followAsstMsg)
			rt.msgRev++
			curAsstIdx = len(session.Messages) - 1
			batchStartAsstIdx = curAsstIdx
			rt.turnStartAsstIdx = curAsstIdx
			curAsstMsgID = followAsstMsg.ID
			session.UpdatedAt = followNow
			rt.thinkStart = time.Time{}
			rt.turnBatchSeq++
			curTurnBatchSeq = rt.turnBatchSeq
			rt.turnSuffixStart = batchPrevMsgLen
			rt.activeTurnUserMsgID = followUserMsg.ID
			rt.activeTurnOrigAsstMsgID = followAsstMsg.ID
			rt.activeAsstMsgID = followAsstMsg.ID
			rt.hasTurnStartSettings = true
			rt.turnStartSettings = captureSelfCommittedSettings(session)
			rt.selfCommittedTurnEpoch = 0
			rt.selfCommittedBatchSeq = 0
			rt.selfCommittedTurnSuffix = nil
			rt.hasSelfCommittedSettings = false
			rt.selfCommittedSettings = selfCommittedSessionSettings{}

			curReq.TurnID = followTurnID
			curReq.CLISessionID, curReq.CLISessionEpoch, _ = session.validContinuationID()
			curReq.ContextEpoch = session.ContextEpoch
			curReq.ForkCLISession = false
			curReq.Prompt = nextText
			curReq.Attachments = nextAtts
			curReq.History = followHistory
			curReq.Mode = effMode
			curReq.Approval = effApproval
			curReq.Model = session.Model
			curReq.Effort = session.Effort
			curReq.ServiceTier = session.ServiceTier
			curReq.PrimaryRoot = followScope.primaryRoot
			curReq.ScopeRoot = followScope.scopeRoot
			curReq.WorkspaceRoots = followScope.workspaceRoots
			curReq.ActiveFile = followScope.activeFile
			if !opts.isScheduled {
				curReq.interactiveAt = followNow
				if cli, ok := backend.(*ClaudeCLIBackend); ok {
					model := cli.ResolveContextModel(curReq.Model)
					curReq.claudeAutoCompact = m.lastCfg.ClaudeAutoCompact[model]
				}
			}
			if env == nil && curCheckpointID != "" {
				cpID := curCheckpointID
				curReq.bindReviewSource = func(source string) { turnEngine.BindReviewSource(cpID, source) }
			} else {
				curReq.bindReviewSource = nil
			}
			if env != nil && (env.permission == ScheduleReadOnly || session.ForceReadOnly) {
				curReq.schedulePermission = ScheduleReadOnly
			}
			curPrompt = nextText
			turnErr = nil
			finalizedMsg = false
			completedTurnPersisted = false
			rt.storeRev++
			midSaveRev := rt.storeRev
			midPreSaveCommitSeq := rt.coordCommitSeq
			midPreSaveDelSeq := rt.coordDelSeq
			midLocalScopeEpoch := rt.localScopeEpoch
			midSnap := cloneSession(session)
			stampSnapshotCoordProvenanceLocked(&midSnap, rt)
			batchStartSnap = cloneSession(&midSnap)
			m.mu.Unlock()
			if prevACPToClose != nil {
				prevACPToClose.CloseSession(mySessID)
			}

			batchSavedRev = midSaveRev
			batchSavedFileSeq = 0
			batchSavedCoordDelSeq = 0
			batchSavedWrittenInfo = nil
			batchSaveErr = nil
			if store != nil {
				midFileSeq, midCoordDelSeq, midWrittenInfo, err := m.saveSessionOrderedEpochDelCoordWithHooks(
					mySessID, rt, turnSessEpoch, turnDelEpoch, midSaveRev, &midSnap, turnSavePreCommitCheck, nil,
				)
				batchSavedFileSeq = midFileSeq
				batchSavedCoordDelSeq = midCoordDelSeq
				batchSavedWrittenInfo = midWrittenInfo
				batchSaveErr = err
				if err != nil {
					curInitialSaveErr = err
				}
			}
			midFrozenCommitSeq := midPreSaveCommitSeq
			midFrozenDelSeq := midPreSaveDelSeq
			if batchSavedFileSeq > 0 {
				midFrozenCommitSeq = batchSavedFileSeq
				midFrozenDelSeq = batchSavedCoordDelSeq
			}
			curFrozenPolicy = sessionPolicyStateFromSession(&midSnap, midFrozenCommitSeq, midFrozenDelSeq)
			if midLocalScopeEpoch > curFrozenPolicy.ScopeEpoch {
				curFrozenPolicy.ScopeEpoch = midLocalScopeEpoch
			}
			if liveMidPol, hasLiveMidPol := m.LatestEffectivePolicy(mySessID); hasLiveMidPol && liveMidPol.Initialized && !liveMidPol.Deleted &&
				liveMidPol.ScopeEpoch > curFrozenPolicy.ScopeEpoch &&
				liveMidPol.ScopeRoot == curFrozenPolicy.ScopeRoot &&
				liveMidPol.FollowActiveFile == curFrozenPolicy.FollowActiveFile {
				curFrozenPolicy.ScopeEpoch = liveMidPol.ScopeEpoch
			}
			if len(batchItems) > 0 && batchItems[0].Origin.Scope.Captured {
				curScopeBinding = batchItems[0].Origin.Scope.Clone()
				if curScopeBinding.ScopeEpoch == 0 {
					curScopeBinding.ScopeEpoch = curFrozenPolicy.ScopeEpoch
				}
			} else if dequeueQctx.hasCurScope {
				curScopeBinding = dequeueQctx.curScope.Clone()
				curScopeBinding.ScopeEpoch = curFrozenPolicy.ScopeEpoch
			}
			m.notify()
		}
	}()

	return nil
}

type turnEventTarget struct {
	rt                    *SessionRuntime
	session               *Session
	sessionID             string
	sessionEpoch          uint64
	delEpoch              uint64
	turnEpoch             uint64
	turnBatchSeq          uint64
	turnStartContextEpoch uint64
	activeBackendID       string
	activeModel           string
	asstIdx               int
	asstMsgID             string
}

func (m *Manager) applyEvent(rt *SessionRuntime, asstIdx int, ev Event, turnEngine *engine.Engine) int {
	if m == nil || rt == nil {
		return asstIdx
	}
	m.mu.Lock()
	s := rt.Session
	if s == nil {
		m.mu.Unlock()
		return asstIdx
	}
	newIdx, _, shouldNotify := m.applyEventLocked(rt, s, asstIdx, "", ev, turnEngine, false)
	m.mu.Unlock()
	if shouldNotify {
		m.notify()
	}
	return newIdx
}

func (m *Manager) applyEventBound(target *turnEventTarget, ev Event, turnEngine *engine.Engine) {
	if m == nil || target == nil || target.rt == nil || target.session == nil {
		return
	}
	var pol SessionPolicyState
	var hasPol bool
	if ev.Kind == EventSessionInit || ev.Kind == EventUsage {
		pol, hasPol = m.LatestEffectivePolicy(target.sessionID)
	}
	m.mu.Lock()
	if m.closed ||
		m.sessions[target.sessionID] != target.rt ||
		target.rt.Session != target.session ||
		target.rt.sessionEpoch.Load() != target.sessionEpoch ||
		m.sessionDeleteEpoch[target.sessionID] != target.delEpoch ||
		target.rt.turnEpoch != target.turnEpoch {
		m.mu.Unlock()
		return
	}
	externalContextStale := false
	if hasPol && pol.Initialized {
		polNewer := pol.Deleted || pol.DeleteSeq > target.rt.coordDelSeq || pol.CommitSeq > target.rt.coordCommitSeq
		if polNewer {
			expectedEpoch := target.turnStartContextEpoch
			if target.rt.hasSelfCommittedSettings &&
				target.rt.selfCommittedTurnEpoch == target.turnEpoch &&
				target.rt.selfCommittedBatchSeq == target.turnBatchSeq {
				expectedEpoch = target.rt.selfCommittedSettings.contextEpoch
			}
			if pol.Deleted ||
				pol.ContextEpoch > expectedEpoch ||
				pol.ContextEpoch > target.turnStartContextEpoch ||
				(pol.BackendID != "" && target.activeBackendID != "" && pol.BackendID != target.activeBackendID) ||
				(!sameEffectiveModel(pol.Model, target.activeModel) && !sameEffectiveModel(target.activeModel, "") && (pol.Model != "" || pol.CommitSeq > target.rt.coordCommitSeq)) {
				externalContextStale = true
			}
		}
	}
	newIdx, newMsgID, shouldNotify := m.applyEventLocked(target.rt, target.session, target.asstIdx, target.asstMsgID, ev, turnEngine, externalContextStale)
	target.asstIdx = newIdx
	if newMsgID != "" {
		target.asstMsgID = newMsgID
	}
	m.mu.Unlock()
	if shouldNotify {
		m.notify()
	}
}

func (m *Manager) applyEventLocked(rt *SessionRuntime, s *Session, asstIdx int, expectedAsstMsgID string, ev Event, turnEngine *engine.Engine, externalContextStale bool) (int, string, bool) {
	// Session MCP runtime snapshots are independent of assistant message indices.
	if ev.Kind == EventMCPStatus {
		if m.mcpEventOriginValidLocked(rt, s, ev) {
			if ev.HasMCPServers || len(ev.MCPServers) > 0 || ev.Err == "" {
				m.foldMCPServersLocked(s, ev.MCPServers, ev.Err, false, 0)
			} else if snap := m.mcpRuntime[s.ID]; snap != nil && snap.BackendID == s.BackendID {
				snap.LastError = sanitizeMCPOutput(ev.Err)
				m.touchMCPSnapshotLocked(snap)
			}
			return asstIdx, expectedAsstMsgID, true
		}
		return asstIdx, expectedAsstMsgID, false
	}
	if asstIdx < 0 || asstIdx >= len(s.Messages) {
		return asstIdx, expectedAsstMsgID, false
	}
	if expectedAsstMsgID != "" && s.Messages[asstIdx].ID != expectedAsstMsgID {
		return asstIdx, expectedAsstMsgID, false
	}
	msg := &s.Messages[asstIdx]

	switch ev.Kind {
	case EventSessionInit:
		if ev.CLISessionID != "" && !rt.contextChanged && !externalContextStale {
			s.bindContinuationOnInit(ev.CLISessionID)
		}
		if !rt.contextChanged && !externalContextStale && s.BackendKind != BackendClaudeCLI && ev.Model != "" && (s.Model == "" || strings.EqualFold(s.Model, "default")) {
			s.Model = ev.Model
			resolvedModel := strings.TrimSpace(ev.Model)
			curBID := strings.TrimSpace(s.BackendID)
			curInst := m.backends[curBID]
			curGen := m.backendGen[curBID]
			for i := range rt.queuedItems {
				origin := &rt.queuedItems[i].Origin
				if origin.Captured && !origin.MissingAtQueue && origin.BackendInst != nil && origin.BackendInst == curInst &&
					origin.BackendGen == curGen &&
					origin.BackendID == curBID && (origin.Model == "" || strings.EqualFold(origin.Model, "default")) {
					origin.Model = resolvedModel
				}
			}
			for i := range rt.deliveringSteers {
				origin := &rt.deliveringSteers[i].Origin
				if origin.Captured && !origin.MissingAtQueue && origin.BackendInst != nil && origin.BackendInst == curInst &&
					origin.BackendGen == curGen &&
					origin.BackendID == curBID && (origin.Model == "" || strings.EqualFold(origin.Model, "default")) {
					origin.Model = resolvedModel
				}
			}
		}
		if len(ev.SlashCommands) > 0 || len(ev.Skills) > 0 {
			seen := make(map[string]bool, len(m.cliSlashCommands))
			for _, cmd := range m.cliSlashCommands {
				seen[cmd] = true
			}
			for _, cmd := range append(append([]string(nil), ev.SlashCommands...), ev.Skills...) {
				cmd = strings.TrimPrefix(strings.TrimSpace(cmd), "/")
				if cmd != "" && !seen[cmd] {
					seen[cmd] = true
					m.cliSlashCommands = append(m.cliSlashCommands, cmd)
				}
			}
		}
		if m.mcpEventOriginValidLocked(rt, s, ev) {
			if ev.HasMCPServers || len(ev.MCPServers) > 0 {
				m.foldMCPServersLocked(s, ev.MCPServers, "", false, 0)
			} else if ev.Err != "" {
				if snap := m.mcpRuntime[s.ID]; snap != nil && snap.BackendID == s.BackendID {
					snap.LastError = sanitizeMCPOutput(ev.Err)
					m.touchMCPSnapshotLocked(snap)
				}
			}
		}

	case EventThinkingDelta:
		if rt.thinkStart.IsZero() {
			rt.thinkStart = time.Now()
		}
		if n := len(msg.Blocks); n > 0 && msg.Blocks[n-1].Type == "thinking" {
			msg.Blocks[n-1].Text += ev.Text
			msg.Blocks[n-1].Duration = time.Since(rt.thinkStart).Milliseconds()
		} else {
			msg.Blocks = append(msg.Blocks, ContentBlock{
				Type:      "thinking",
				StartedAt: rt.thinkStart,
				Text:      ev.Text,
				Duration:  time.Since(rt.thinkStart).Milliseconds(),
			})
		}
		rt.msgRev++

	case EventTextDelta:
		rt.thinkStart = time.Time{}
		msg.applyTextDelta(ev)
		rt.msgRev++

	case EventToolStart:
		rt.thinkStart = time.Time{}
		msg.Blocks = append(msg.Blocks, ContentBlock{
			Type:      "tool",
			StartedAt: time.Now(),
			Tool: &ToolCallBlock{
				ID:          ev.ToolCallID,
				Name:        ev.ToolName,
				ToolKind:    ev.toolKind,
				DisplayVerb: ev.DisplayVerb,
				Target:      ev.Target,
				InputJSON:   ev.InputJSON,
				ReadOnly:    ev.ReadOnly,
				Running:     true,
				FilePath:    ev.FilePath,
			},
		})
		rt.msgRev++

	case EventToolProgress, EventToolDone:
		startIdx := asstIdx
		if rt.Running && rt.turnStartAsstIdx >= 0 && rt.turnStartAsstIdx < startIdx {
			startIdx = rt.turnStartAsstIdx
		}
		found := false
		for mi := asstIdx; mi >= startIdx && !found; mi-- {
			if s.Messages[mi].Role != "assistant" {
				continue
			}
			blocks := s.Messages[mi].Blocks
			for i := len(blocks) - 1; i >= 0; i-- {
				if blocks[i].Type == "tool" && blocks[i].Tool != nil && blocks[i].Tool.ID == ev.ToolCallID {
					t := blocks[i].Tool
					found = true
					if ev.Kind == EventToolProgress && !t.Running {
						break
					}
					if ev.InputJSON != "" {
						t.InputJSON = ev.InputJSON
					}
					if ev.toolKind != "" {
						t.ToolKind = ev.toolKind
					}
					if ev.Kind == EventToolProgress {
						if ev.outputSet || ev.Output != "" {
							t.LiveOutput = ev.Output
						}
						rt.msgRev++
						break
					}
					t.DurationMs = ev.DurationMs
					// A fast job's terminal notification can precede its tool's
					// launch acknowledgement. Keep the terminal details in history.
					if t.BackgroundStatus != "" && !ev.IsError {
						if t.BackgroundStatus == "in_progress" {
							t.Output = ev.Output
							rt.msgRev++
						}
						break
					}
					t.Output = ev.Output
					// A status-only completion follows the last ACP output snapshot.
					// Keep that output visible without treating the call as still live.
					if !ev.outputSet && t.Output == "" {
						t.Output = t.LiveOutput
					}
					t.finish(ev.toolOutcome, ev.IsError)
					t.BlockedCommand = ev.blocked
					if ev.AddedLines > 0 || ev.DeletedLines > 0 {
						t.AddedLines = ev.AddedLines
						t.DeletedLines = ev.DeletedLines
					} else if !ev.IsError && t.FilePath != "" && !t.ReadOnly && turnEngine != nil {
						if abs, _, err := turnEngine.ResolvePath(t.FilePath); err == nil {
							for _, h := range turnEngine.AgentFileHunks(abs) {
								t.AddedLines += h.NewCount
								t.DeletedLines += h.OldCount
							}
						}
					}
					rt.msgRev++
					break
				}
			}
		}
		if ev.IsError && ev.Output != "" && m.mcpEventOriginValidLocked(rt, s, ev) {
			if hint, ok := ParseClaudeMCPAuthHint(ev.ToolName, ev.Output); ok {
				m.recordMCPAuthIncidentLocked(s, hint.ServerName, hint.ErrorKind, hint.Detail, hint.MissingScopes)
			}
		}

	case EventUsage:
		s.InputTokens += ev.InputTokens
		s.OutputTokens += ev.OutputTokens
		s.CostUSD += ev.CostUSD
		if rt.contextChanged || externalContextStale {
			break
		}
		if ev.ContextUsed > 0 {
			s.ContextUsed = ev.ContextUsed
		}
		if ev.ContextWindow > 0 && (!ev.WindowEstimated || s.ContextWindow <= 0 || s.WindowEstimated) {
			s.ContextWindow = ev.ContextWindow
			s.WindowEstimated = ev.WindowEstimated
		}

	case EventPlanUpdate:
		msg.PlanSteps = slices.Clone(ev.PlanSteps)
		msg.PlanIntro = ev.PlanIntro
		if asstIdx == len(s.Messages)-1 {
			s.PlanSteps = slices.Clone(msg.PlanSteps)
			s.PlanIntro = msg.PlanIntro
		}
		rt.msgRev++

	case EventPlanProposal:
		if ev.PlanProposal != nil && strings.TrimSpace(ev.PlanProposal.Content) != "" {
			prop := ev.PlanProposal.clone()
			prop.normalize()
			msg.PlanProposal = prop
			rt.msgRev++
		}

	case EventSubagentUpdate:
		if ev.Subagent != nil {
			msg.updateSubagent(*ev.Subagent)
			rt.msgRev++
		}

	case EventBackgroundUpdate:
		msg.updateBackgroundTasks(ev.BackgroundTasks)
		rt.msgRev++

	case EventAgentRecovery:
		msg.RecoveryReason = ev.Text
		msg.finishJobs("interrupted")
		rt.SuggestedPrompt = ""
		rt.msgRev++

	case EventPromptSuggestion:
		rt.SuggestedPrompt = strings.TrimSpace(ev.Text)

	case EventUserInjected:
		// Mid-turn steering message absorbed without interrupting the running turn:
		// close out the current assistant segment cleanly, insert the user bubble
		// in exact chronological order, and open a fresh continuing assistant bubble.
		// Keep still-running tools in the earlier segment live so their EventToolDone
		// updates land cleanly without false "interrupted" markers; end-of-turn
		// teardown finalizes any tool still unfinished across all turn segments.
		rt.thinkStart = time.Time{}
		msg.Done = true
		if len(ev.injectedPromptIDs) > 0 {
			rt.removeDelivering(ev.injectedPromptIDs)
		} else {
			rt.deliveringSteers = nil
		}
		now := time.Now()
		seq := queuedPromptSeq.Add(1)
		// Steering splits the transcript, not the turn. Move the live
		// checklist, agents, and background tasks so later events update the same card.
		steps, intro, agents, planProp, bgTasks := msg.PlanSteps, msg.PlanIntro, msg.Subagents, msg.PlanProposal, msg.BackgroundTasks
		msg.PlanSteps, msg.PlanIntro, msg.Subagents, msg.PlanProposal, msg.BackgroundTasks = nil, "", nil, nil, nil
		newAsstID := fmt.Sprintf("a-steer-%d-%d", now.UnixNano(), seq)
		s.Messages = append(s.Messages,
			Message{
				ID:          fmt.Sprintf("u-steer-%d-%d", now.UnixNano(), seq),
				Role:        "user",
				Text:        strings.TrimSpace(ev.Text),
				Attachments: slices.Clone(ev.Attachments),
				Done:        true,
				CreatedAt:   now,
			},
			Message{
				ID:              newAsstID,
				Role:            "assistant",
				PlanSteps:       steps,
				PlanIntro:       intro,
				Subagents:       agents,
				PlanProposal:    planProp,
				BackgroundTasks: bgTasks,
				CreatedAt:       now,
			},
		)
		rt.msgRev++
		asstIdx = len(s.Messages) - 1
		expectedAsstMsgID = newAsstID
		rt.activeAsstMsgID = newAsstID

	case EventError:
		msg.Error = ev.Err
		rt.msgRev++

	case EventDone:
		msg.Done = true
		rt.msgRev++
	}
	s.UpdatedAt = time.Now()
	return asstIdx, expectedAsstMsgID, true
}

func stampSnapshotCoordProvenanceLocked(cp *Session, rt *SessionRuntime) {
	if cp == nil || rt == nil || rt.coordPathKey == "" {
		return
	}
	cp.hasLoadedCoord = true
	cp.loadedCoordPath = rt.coordPathKey
	cp.loadedCommitSeq = rt.coordCommitSeq
	cp.loadedDeleteSeq = rt.coordDelSeq
}

// SessionSnapshot returns a deep, race-free copy of sessionID under m.mu with
// zero shared mutable slices (Messages, PlanSteps, Subagents, Blocks,
// Attachments, PlanProposal) so callers can safely read session metadata and
// transcript state during active streaming without racing with applyEvent.
func (m *Manager) SessionSnapshot(sessionID string) (Session, bool) {
	if m == nil || sessionID == "" {
		return Session{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt, ok := m.sessions[sessionID]
	if !ok || rt == nil || rt.Session == nil {
		return Session{}, false
	}
	cp := cloneSession(rt.Session)
	stampSnapshotCoordProvenanceLocked(&cp, rt)
	return cp, true
}

// SnapshotSession returns a deep, race-free snapshot of sessionID plus its live
// Running flag and queued follow-up prompts for safe rendering on the UI thread.
func (m *Manager) SnapshotSession(sessionID string) (Session, bool, []string, bool) {
	if m == nil || sessionID == "" {
		return Session{}, false, nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt, ok := m.sessions[sessionID]
	if !ok || rt == nil || rt.Session == nil {
		return Session{}, false, nil, false
	}
	cp := cloneSession(rt.Session)
	stampSnapshotCoordProvenanceLocked(&cp, rt)
	var queued []string
	if total := len(rt.deliveringSteers) + len(rt.queuedItems); total > 0 {
		queued = make([]string, 0, total)
		for _, turn := range rt.deliveringSteers {
			queued = append(queued, turn.Prompt.Text)
		}
		for _, turn := range rt.queuedItems {
			queued = append(queued, turn.Prompt.Text)
		}
	}
	return cp, rt.Running, queued, true
}

// LastSaveError returns the last async turn persistence failure observed on sessionID.
func (m *Manager) LastSaveError(sessionID string) string {
	if m == nil || sessionID == "" {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if rt := m.sessions[sessionID]; rt != nil {
		return rt.LastSaveError
	}
	return ""
}

func sessionBindingCompatibleForDeliveryMerge(local, disk *Session, incomingBackendID string, incomingBackend Backend) bool {
	if local == nil || disk == nil {
		return false
	}
	if local.Mode != disk.Mode ||
		local.Approval != disk.Approval ||
		local.ForceReadOnly != disk.ForceReadOnly ||
		strings.TrimSpace(local.TargetID) != strings.TrimSpace(disk.TargetID) ||
		local.ScopeRoot != disk.ScopeRoot ||
		local.FollowActiveFile != disk.FollowActiveFile ||
		local.BoundIsWorktree != disk.BoundIsWorktree ||
		strings.TrimSpace(local.BoundWorktreeInstanceID) != strings.TrimSpace(disk.BoundWorktreeInstanceID) ||
		local.BoundWorktreeDetached != disk.BoundWorktreeDetached ||
		strings.TrimSpace(local.BoundWorktreeBranch) != strings.TrimSpace(disk.BoundWorktreeBranch) {
		return false
	}
	if local.BackendID != disk.BackendID {
		if incomingBackendID == "" || disk.BackendID != incomingBackendID {
			return false
		}
		if incomingBackend != nil && disk.BackendKind != "" && disk.BackendKind != incomingBackend.Kind() {
			return false
		}
	} else if local.BackendKind != disk.BackendKind {
		return false
	}
	localWS := rawFSPath(local.WorkspaceRoot)
	diskWS := rawFSPath(disk.WorkspaceRoot)
	if (localWS != "" || diskWS != "") && !sameCanonicalWorkspaceDir(localWS, diskWS) {
		return false
	}
	localRepo := rawFSPath(local.BoundRepoRoot)
	diskRepo := rawFSPath(disk.BoundRepoRoot)
	if (localRepo != "" || diskRepo != "") && !sameCanonicalWorkspaceDir(localRepo, diskRepo) {
		return false
	}
	localDir := rawFSPath(local.BoundWorkdir)
	diskDir := rawFSPath(disk.BoundWorkdir)
	if (localDir != "" || diskDir != "") && !sameCanonicalWorkspaceDir(localDir, diskDir) {
		return false
	}
	localGitDir := rawFSPath(local.BoundWorktreeGitDir)
	diskGitDir := rawFSPath(disk.BoundWorktreeGitDir)
	if (localGitDir != "" || diskGitDir != "") && !sameCanonicalWorkspaceDir(localGitDir, diskGitDir) {
		return false
	}
	return true
}

func mergeNewerDiskHistoryIntoSessionLocked(target, disk *Session, coordKey string, commitSeq, delSeq uint64) {
	if target == nil || disk == nil {
		return
	}
	if !isEmptyFSPath(disk.WorkspaceRoot) && sameCanonicalWorkspaceDir(target.WorkspaceRoot, disk.WorkspaceRoot) {
		target.WorkspaceRoot = disk.WorkspaceRoot
	}
	target.Title = disk.Title
	target.Pinned = disk.Pinned
	target.Messages = cloneMessages(disk.Messages)
	target.AcceptedDeliveryIDs = slices.Clone(disk.AcceptedDeliveryIDs)
	target.PlanSteps = slices.Clone(disk.PlanSteps)
	target.PlanIntro = disk.PlanIntro
	target.copyContinuationFromAuthoritative(disk)
	if disk.ScopeEpoch > target.ScopeEpoch {
		target.ScopeEpoch = disk.ScopeEpoch
	}
	target.InputTokens = disk.InputTokens
	target.OutputTokens = disk.OutputTokens
	target.ContextUsed = disk.ContextUsed
	target.ContextWindow = disk.ContextWindow
	target.WindowEstimated = disk.WindowEstimated
	target.CostUSD = disk.CostUSD
	target.UpdatedAt = disk.UpdatedAt
	target.hasLoadedCoord = true
	target.loadedCoordPath = coordKey
	target.loadedCommitSeq = commitSeq
	target.loadedDeleteSeq = delSeq
}

func sessionsOnlyDifferInMetadata(before, after *Session) bool {
	if before == nil || after == nil {
		return false
	}
	if before.ID != after.ID ||
		before.WorkspaceRoot != after.WorkspaceRoot ||
		(before.CLISessionID != after.CLISessionID && strings.TrimSpace(after.CLISessionID) != "") ||
		before.ImportedFrom != after.ImportedFrom ||
		before.ExternalID != after.ExternalID ||
		before.Origin != after.Origin ||
		before.PlanIntro != after.PlanIntro ||
		!slices.Equal(before.PlanSteps, after.PlanSteps) {
		return false
	}
	if !slices.Equal(before.AcceptedDeliveryIDs, after.AcceptedDeliveryIDs) {
		return false
	}
	if len(before.Messages) != len(after.Messages) {
		return false
	}
	for i := range before.Messages {
		bm, am := before.Messages[i], after.Messages[i]
		if bm.ID != am.ID || bm.Role != am.Role || bm.Text != am.Text || bm.Error != am.Error || bm.Done != am.Done ||
			bm.CheckpointID != am.CheckpointID || bm.RecoveryReason != am.RecoveryReason ||
			len(bm.Blocks) != len(am.Blocks) || len(bm.Attachments) != len(am.Attachments) {
			return false
		}
		for j := range bm.Blocks {
			bb, ab := bm.Blocks[j], am.Blocks[j]
			if bb.Type != ab.Type || bb.Text != ab.Text || (bb.Tool == nil) != (ab.Tool == nil) {
				return false
			}
			if bb.Tool != nil && (bb.Tool.ID != ab.Tool.ID || bb.Tool.Name != ab.Tool.Name || bb.Tool.Target != ab.Tool.Target || bb.Tool.InputJSON != ab.Tool.InputJSON || bb.Tool.Output != ab.Tool.Output || bb.Tool.IsError != ab.Tool.IsError) {
				return false
			}
		}
		for j := range bm.Attachments {
			if bm.Attachments[j] != am.Attachments[j] {
				return false
			}
		}
		if (bm.PlanProposal == nil) != (am.PlanProposal == nil) {
			return false
		}
		if bm.PlanProposal != nil && (bm.PlanProposal.Status != am.PlanProposal.Status || bm.PlanProposal.Content != am.PlanProposal.Content) {
			return false
		}
		if (bm.ScheduleProposal == nil) != (am.ScheduleProposal == nil) {
			return false
		}
	}
	if before.TargetID != after.TargetID ||
		before.BoundWorkdir != after.BoundWorkdir ||
		before.BoundRepoRoot != after.BoundRepoRoot ||
		before.BoundIsWorktree != after.BoundIsWorktree ||
		before.BoundWorktreeGitDir != after.BoundWorktreeGitDir ||
		before.BoundWorktreeInstanceID != after.BoundWorktreeInstanceID ||
		before.BoundWorktreeBranch != after.BoundWorktreeBranch ||
		before.BoundWorktreeDetached != after.BoundWorktreeDetached {
		return false
	}
	return true
}

func applySessionMetadataDiff(before, after, dst *Session) {
	if before == nil || after == nil || dst == nil {
		return
	}
	if after.Title != before.Title {
		dst.Title = after.Title
	}
	if after.Pinned != before.Pinned {
		dst.Pinned = after.Pinned
	}
	prevDstScope := dst.ScopeRoot
	prevDstFollow := dst.FollowActiveFile
	if after.ScopeRoot != before.ScopeRoot {
		dst.ScopeRoot = after.ScopeRoot
	}
	if after.FollowActiveFile != before.FollowActiveFile {
		dst.FollowActiveFile = after.FollowActiveFile
	}
	if dst.ScopeRoot != prevDstScope || dst.FollowActiveFile != prevDstFollow {
		dst.ScopeEpoch = computeNextScopeEpoch(true, prevDstScope, prevDstFollow, dst.ScopeEpoch, dst.ScopeRoot, dst.FollowActiveFile, after.ScopeEpoch)
	} else if after.ScopeEpoch > before.ScopeEpoch && after.ScopeEpoch > dst.ScopeEpoch {
		dst.ScopeEpoch = after.ScopeEpoch
	}
	if after.BackendID != before.BackendID {
		dst.BackendID = after.BackendID
	}
	if after.BackendKind != before.BackendKind {
		dst.BackendKind = after.BackendKind
	}
	if after.Model != before.Model {
		dst.Model = after.Model
	}
	if after.Model != before.Model || after.BackendID != before.BackendID || after.BackendKind != before.BackendKind {
		dst.ContextUsed, dst.ContextWindow = 0, 0
		dst.WindowEstimated = false
		dst.clearContinuationOnReset(after.ContextEpoch)
	} else if after.ContextEpoch > before.ContextEpoch && after.ContextEpoch > dst.ContextEpoch {
		dst.clearContinuationOnReset(after.ContextEpoch)
		if before.ContextUsed > 0 && after.ContextUsed == 0 {
			dst.ContextUsed, dst.ContextWindow = 0, 0
			dst.WindowEstimated = false
		}
	} else if strings.TrimSpace(before.CLISessionID) != "" && strings.TrimSpace(after.CLISessionID) == "" {
		dst.clearContinuationOnReset(after.ContextEpoch)
	}
	if after.Effort != before.Effort {
		dst.Effort = after.Effort
	}
	if after.ServiceTier != before.ServiceTier {
		dst.ServiceTier = after.ServiceTier
	}
	if after.Mode != before.Mode {
		dst.Mode = after.Mode
	}
	if after.Approval != before.Approval {
		// Never allow a default backfill from an empty Approval ("") to
		// silently relax a stricter explicit Approval already committed on disk.
		if before.Approval == "" && dst.Approval != "" && approvalStrictness(dst.Approval) > approvalStrictness(after.Approval) {
			// keep stricter explicit policy
		} else {
			dst.Approval = after.Approval
		}
	}
	if after.ForceReadOnly != before.ForceReadOnly && after.ForceReadOnly {
		dst.ForceReadOnly = true
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		dst.UpdatedAt = after.UpdatedAt
	}
	if dst.ForceReadOnly {
		if dst.Mode != ModePlan {
			dst.Mode = ModeAsk
		}
		dst.Approval = ApprovalReadOnly
	}
}

// applySessionFieldChangesLocked writes ONLY fields that changed between before
// and after onto dst (under m.mu.Lock()), NEVER overwriting dst.ID and NEVER
// clobbering dst.Messages unless applyMessages is true.
func applySessionFieldChangesLocked(before, after, dst *Session, applyMessages bool) {
	if before == nil || after == nil || dst == nil {
		return
	}
	if after.WorkspaceRoot != before.WorkspaceRoot {
		dst.WorkspaceRoot = after.WorkspaceRoot
	}
	if after.TargetID != before.TargetID {
		dst.TargetID = after.TargetID
	}
	if after.BoundWorkdir != before.BoundWorkdir {
		dst.BoundWorkdir = after.BoundWorkdir
	}
	if after.BoundRepoRoot != before.BoundRepoRoot {
		dst.BoundRepoRoot = after.BoundRepoRoot
	}
	if after.BoundIsWorktree != before.BoundIsWorktree {
		dst.BoundIsWorktree = after.BoundIsWorktree
	}
	if after.BoundWorktreeGitDir != before.BoundWorktreeGitDir {
		dst.BoundWorktreeGitDir = after.BoundWorktreeGitDir
	}
	if after.BoundWorktreeInstanceID != before.BoundWorktreeInstanceID {
		dst.BoundWorktreeInstanceID = after.BoundWorktreeInstanceID
	}
	if after.BoundWorktreeBranch != before.BoundWorktreeBranch {
		dst.BoundWorktreeBranch = after.BoundWorktreeBranch
	}
	if after.BoundWorktreeDetached != before.BoundWorktreeDetached {
		dst.BoundWorktreeDetached = after.BoundWorktreeDetached
	}
	if after.ForceReadOnly != before.ForceReadOnly && after.ForceReadOnly {
		dst.ForceReadOnly = true
	}
	if !slices.Equal(before.AcceptedDeliveryIDs, after.AcceptedDeliveryIDs) {
		merged := slices.Clone(dst.AcceptedDeliveryIDs)
		for _, did := range after.AcceptedDeliveryIDs {
			if id := strings.TrimSpace(did); id != "" && !slices.Contains(merged, id) {
				merged = append(merged, id)
			}
		}
		dst.AcceptedDeliveryIDs = merged
	}
	if after.Title != before.Title {
		dst.Title = after.Title
	}
	if after.Pinned != before.Pinned {
		dst.Pinned = after.Pinned
	}
	prevFieldScope := dst.ScopeRoot
	prevFieldFollow := dst.FollowActiveFile
	if after.ScopeRoot != before.ScopeRoot {
		dst.ScopeRoot = after.ScopeRoot
	}
	if after.FollowActiveFile != before.FollowActiveFile {
		dst.FollowActiveFile = after.FollowActiveFile
	}
	if dst.ScopeRoot != prevFieldScope || dst.FollowActiveFile != prevFieldFollow {
		dst.ScopeEpoch = computeNextScopeEpoch(true, prevFieldScope, prevFieldFollow, dst.ScopeEpoch, dst.ScopeRoot, dst.FollowActiveFile, after.ScopeEpoch)
	} else if after.ScopeEpoch > before.ScopeEpoch && after.ScopeEpoch > dst.ScopeEpoch {
		dst.ScopeEpoch = after.ScopeEpoch
	}
	if after.BackendID != before.BackendID {
		dst.BackendID = after.BackendID
	}
	if after.BackendKind != before.BackendKind {
		dst.BackendKind = after.BackendKind
	}
	if after.Model != before.Model {
		dst.Model = after.Model
	}
	if after.Effort != before.Effort {
		dst.Effort = after.Effort
	}
	if after.ServiceTier != before.ServiceTier {
		dst.ServiceTier = after.ServiceTier
	}
	if after.Mode != before.Mode {
		dst.Mode = after.Mode
	}
	if after.Approval != before.Approval {
		dst.Approval = after.Approval
	}
	if after.CLISessionID != before.CLISessionID {
		dst.CLISessionID = after.CLISessionID
		if strings.TrimSpace(after.CLISessionID) == "" {
			dst.CLISessionEpoch = 0
		} else {
			dst.CLISessionEpoch = after.CLISessionEpoch
		}
	} else if after.CLISessionEpoch != before.CLISessionEpoch {
		dst.CLISessionEpoch = after.CLISessionEpoch
	}
	if after.ContextEpoch != before.ContextEpoch && after.ContextEpoch > dst.ContextEpoch {
		dst.ContextEpoch = after.ContextEpoch
	}
	if after.ImportedFrom != before.ImportedFrom {
		dst.ImportedFrom = after.ImportedFrom
	}
	if after.ExternalID != before.ExternalID {
		dst.ExternalID = after.ExternalID
	}
	if after.Origin != before.Origin {
		dst.Origin = after.Origin
	}
	if after.InputTokens != before.InputTokens {
		dst.InputTokens = after.InputTokens
	}
	if after.OutputTokens != before.OutputTokens {
		dst.OutputTokens = after.OutputTokens
	}
	if after.Model != before.Model || after.BackendID != before.BackendID || after.BackendKind != before.BackendKind {
		dst.ContextUsed, dst.ContextWindow = 0, 0
		dst.WindowEstimated = false
		dst.CLISessionID = ""
		dst.CLISessionEpoch = 0
		if dst.ContextEpoch <= before.ContextEpoch {
			dst.ContextEpoch = before.ContextEpoch + 1
		}
	} else if (before.ContextUsed > 0 && after.ContextUsed == 0) ||
		after.ContextEpoch > before.ContextEpoch ||
		(strings.TrimSpace(before.CLISessionID) != "" && strings.TrimSpace(after.CLISessionID) == "") {
		dst.CLISessionID = ""
		dst.CLISessionEpoch = 0
		dst.ContextUsed = after.ContextUsed
		dst.ContextWindow = after.ContextWindow
		dst.WindowEstimated = after.WindowEstimated
		if dst.ContextEpoch <= before.ContextEpoch {
			dst.ContextEpoch = before.ContextEpoch + 1
		}
	} else {
		if after.ContextUsed != before.ContextUsed {
			dst.ContextUsed = after.ContextUsed
		}
		if after.ContextWindow != before.ContextWindow {
			dst.ContextWindow = after.ContextWindow
		}
		if after.WindowEstimated != before.WindowEstimated {
			dst.WindowEstimated = after.WindowEstimated
		}
	}
	if after.CostUSD != before.CostUSD {
		dst.CostUSD = after.CostUSD
	}
	if !slices.Equal(before.PlanSteps, after.PlanSteps) {
		dst.PlanSteps = slices.Clone(after.PlanSteps)
	}
	if after.PlanIntro != before.PlanIntro {
		dst.PlanIntro = after.PlanIntro
	}
	if !after.CreatedAt.Equal(before.CreatedAt) {
		dst.CreatedAt = after.CreatedAt
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		dst.UpdatedAt = after.UpdatedAt
	}
	if applyMessages {
		dst.Messages = cloneMessages(after.Messages)
	}
	if dst.ForceReadOnly {
		if dst.Mode != ModePlan {
			dst.Mode = ModeAsk
		}
		dst.Approval = ApprovalReadOnly
	}
}

// syncSessionFieldsExceptIDLocked copies all mutable state from src into dst
// under m.mu.Lock() without writing dst.ID (preventing whole-struct writes on
// mounted *Session objects).
func syncSessionFieldsExceptIDLocked(dst, src *Session) {
	if dst == nil || src == nil {
		return
	}
	if dst.WorkspaceRoot != src.WorkspaceRoot {
		dst.WorkspaceRoot = src.WorkspaceRoot
	}
	dst.TargetID = src.TargetID
	dst.BoundWorkdir = src.BoundWorkdir
	dst.BoundRepoRoot = src.BoundRepoRoot
	dst.BoundIsWorktree = src.BoundIsWorktree
	dst.BoundWorktreeGitDir = src.BoundWorktreeGitDir
	dst.BoundWorktreeInstanceID = src.BoundWorktreeInstanceID
	dst.BoundWorktreeBranch = src.BoundWorktreeBranch
	dst.BoundWorktreeDetached = src.BoundWorktreeDetached
	dst.ForceReadOnly = src.ForceReadOnly
	dst.AcceptedDeliveryIDs = slices.Clone(src.AcceptedDeliveryIDs)
	dst.Title = src.Title
	dst.Pinned = src.Pinned
	dst.ScopeRoot = src.ScopeRoot
	dst.FollowActiveFile = src.FollowActiveFile
	dst.ScopeEpoch = src.ScopeEpoch
	dst.BackendID = src.BackendID
	dst.BackendKind = src.BackendKind
	dst.Model = src.Model
	dst.Effort = src.Effort
	dst.ServiceTier = src.ServiceTier
	dst.Mode = src.Mode
	dst.Approval = src.Approval
	dst.copyContinuationFromAuthoritative(src)
	dst.ImportedFrom = src.ImportedFrom
	dst.ExternalID = src.ExternalID
	dst.Origin = src.Origin
	dst.InputTokens = src.InputTokens
	dst.OutputTokens = src.OutputTokens
	dst.ContextUsed = src.ContextUsed
	dst.ContextWindow = src.ContextWindow
	dst.WindowEstimated = src.WindowEstimated
	dst.CostUSD = src.CostUSD
	dst.PlanSteps = slices.Clone(src.PlanSteps)
	dst.PlanIntro = src.PlanIntro
	dst.CreatedAt = src.CreatedAt
	dst.UpdatedAt = src.UpdatedAt
	dst.Messages = cloneMessages(src.Messages)
	dst.loadedCoordPath = src.loadedCoordPath
	dst.loadedCommitSeq = src.loadedCommitSeq
	dst.loadedDeleteSeq = src.loadedDeleteSeq
	dst.hasLoadedCoord = src.hasLoadedCoord
}

func isPlanProposalPending(status string) bool {
	s := strings.TrimSpace(status)
	return s == PlanStatusPending || strings.EqualFold(s, "pending")
}

// UpdateSession mutates a session safely under the manager mutex and persists
// it if it already has messages on disk. On version conflict for non-metadata
// edits, memory is NOT diverged from disk; callers that need the error should
// use UpdateSessionErr.
func (m *Manager) UpdateSession(sessionID string, fn func(*Session)) {
	_ = m.UpdateSessionErr(sessionID, fn)
}

// UpdateSessionErr mutates a session using commit-before-publish semantics:
// fn runs against a deep clone of the session; for persisted sessions, disk
// persistence is verified BEFORE mutating live memory or notifying listeners.
// Metadata-only edits resolve version conflicts via field-level merge; non-metadata
// edits (messages, delivery receipts, target/worktree bindings, plan proposal
// status) return ErrSessionVersionConflict / ErrSessionReplaced without
// mutating memory or notifying listeners.
func (m *Manager) UpdateSessionErr(sessionID string, fn func(*Session)) error {
	if fn == nil || sessionID == "" {
		return nil
	}
	return m.updateSessionErrWithCheck(sessionID, true, func(s *Session) error {
		fn(s)
		return nil
	})
}

func (m *Manager) updateSessionErrWithCheck(sessionID string, allowMetadataMerge bool, fn func(*Session) error) error {
	if m == nil {
		return errors.New("ai manager unavailable")
	}
	if fn == nil || sessionID == "" {
		return nil
	}
	const maxMsgRevRetries = 8
	for attempt := 0; attempt < maxMsgRevRetries; attempt++ {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return ErrManagerClosed
		}
		rt := m.sessions[sessionID]
		if rt == nil || rt.Session == nil {
			m.mu.Unlock()
			return ErrSessionReplaced
		}
		capturedMsgRev := rt.msgRev
		before := cloneSession(rt.Session)
		stampSnapshotCoordProvenanceLocked(&before, rt)
		candidate := cloneSession(&before)
		if err := fn(&candidate); err != nil {
			m.mu.Unlock()
			return err
		}

		// Monotonicity guard: accepted delivery receipts must never be retracted.
		for _, did := range before.AcceptedDeliveryIDs {
			if id := strings.TrimSpace(did); id != "" && !slices.Contains(candidate.AcceptedDeliveryIDs, id) {
				m.mu.Unlock()
				return ErrSessionVersionConflict
			}
		}

		wasForceReadOnly := before.ForceReadOnly
		if wasForceReadOnly {
			candidate.ForceReadOnly = true
		}
		if candidate.ForceReadOnly {
			if candidate.Mode != ModePlan {
				candidate.Mode = ModeAsk
			}
			candidate.Approval = ApprovalReadOnly
		}
		previousModel, previousBackend, previousRoot := before.Model, before.BackendID, before.WorkspaceRoot
		modelOrBackendChanged := previousModel != candidate.Model || previousBackend != candidate.BackendID || before.BackendKind != candidate.BackendKind
		backendOrRootChanged := previousBackend != candidate.BackendID || before.BackendKind != candidate.BackendKind || cleanPathForCompare(previousRoot) != cleanPathForCompare(candidate.WorkspaceRoot)
		contextReset := modelOrBackendChanged ||
			candidate.ContextEpoch > before.ContextEpoch ||
			(strings.TrimSpace(before.CLISessionID) != "" && strings.TrimSpace(candidate.CLISessionID) == "") ||
			(before.ContextUsed > 0 && candidate.ContextUsed == 0)
		bindingChanged := before.TargetID != candidate.TargetID ||
			cleanPathForCompare(before.BoundWorkdir) != cleanPathForCompare(candidate.BoundWorkdir) ||
			before.BoundWorktreeInstanceID != candidate.BoundWorktreeInstanceID
		scopeChanged := before.ScopeRoot != candidate.ScopeRoot ||
			before.FollowActiveFile != candidate.FollowActiveFile
		invalidateAuth := previousBackend != candidate.BackendID || before.BackendKind != candidate.BackendKind || contextReset || bindingChanged || candidate.ForceReadOnly || candidate.Mode == ModePlan || candidate.Mode == ModeAsk || candidate.Approval == ApprovalReadOnly
		revokeGrantsOnly := !invalidateAuth && scopeChanged
		if scopeChanged {
			baseScopeEpoch := before.ScopeEpoch
			if rt.localScopeEpoch > baseScopeEpoch {
				baseScopeEpoch = rt.localScopeEpoch
			}
			candidate.ScopeEpoch = computeNextScopeEpoch(true, before.ScopeRoot, before.FollowActiveFile, baseScopeEpoch, candidate.ScopeRoot, candidate.FollowActiveFile, candidate.ScopeEpoch)
		}
		if contextReset {
			candidate.CLISessionID = ""
			candidate.CLISessionEpoch = 0
			candidate.ContextUsed, candidate.ContextWindow = 0, 0
			candidate.WindowEstimated = false
			if candidate.ContextEpoch <= before.ContextEpoch {
				candidate.ContextEpoch = before.ContextEpoch + 1
			}
		}
		messagesChanged := !sessionsMessagesEqual(before.Messages, candidate.Messages)

		store := m.store
		// Unsaved in-memory draft or store-less session: publish changed fields directly under m.mu.
		if (len(candidate.Messages) == 0 && len(before.Messages) == 0) || store == nil || isEmptyFSPath(candidate.WorkspaceRoot) {
			applySessionFieldChangesLocked(&before, &candidate, rt.Session, messagesChanged)
			if rt.Session.ScopeEpoch > rt.localScopeEpoch {
				rt.localScopeEpoch = rt.Session.ScopeEpoch
			}
			if messagesChanged {
				rt.msgRev++
			}
			if contextReset {
				rt.contextChanged = rt.Running
			}
			if backendOrRootChanged {
				delete(m.mcpRuntime, sessionID)
				if rt.Running {
					rt.contextChanged = true
				}
			}
			m.mu.Unlock()
			if m.broker != nil {
				if invalidateAuth {
					m.broker.InvalidateSessionAuthority(sessionID)
				} else if revokeGrantsOnly {
					m.broker.RevokeSessionGrants(sessionID)
				}
			}
			m.notify()
			return nil
		}

		origSessPtr := rt.Session
		origEpoch := ensureSessionEpochLocked(rt)
		origDelEpoch := m.sessionDeleteEpoch[sessionID]
		origCoordPathKey := rt.coordPathKey
		origCoordDelSeq := rt.coordDelSeq
		rt.storeRev++
		saveRev := rt.storeRev
		m.mu.Unlock()

		// Persisted session cleared down to 0 messages: verify draft-delete on disk first.
		if len(candidate.Messages) == 0 {
			if err := m.deleteSessionFileOrderedEpochDel(sessionID, before.WorkspaceRoot, rt, origEpoch, origDelEpoch, saveRev); err != nil {
				return err
			}
			m.mu.Lock()
			if m.closed || m.sessions[sessionID] != rt || rt.Session != origSessPtr ||
				rt.sessionEpoch.Load() != origEpoch || m.sessionDeleteEpoch[sessionID] != origDelEpoch {
				m.mu.Unlock()
				return ErrSessionReplaced
			}
			if rt.msgRev != capturedMsgRev {
				m.mu.Unlock()
				return ErrSessionVersionConflict
			}
			applySessionFieldChangesLocked(&before, &candidate, rt.Session, true)
			if rt.Session.ScopeEpoch > rt.localScopeEpoch {
				rt.localScopeEpoch = rt.Session.ScopeEpoch
			}
			rt.msgRev++
			if rt.coordPathKey != "" {
				rt.Session.hasLoadedCoord = true
				rt.Session.loadedCoordPath = rt.coordPathKey
				rt.Session.loadedCommitSeq = rt.coordCommitSeq
				rt.Session.loadedDeleteSeq = rt.coordDelSeq
			}
			if contextReset {
				rt.contextChanged = rt.Running
			}
			if backendOrRootChanged {
				delete(m.mcpRuntime, sessionID)
				if rt.Running {
					rt.contextChanged = true
				}
			}
			m.mu.Unlock()
			if m.broker != nil {
				if invalidateAuth {
					m.broker.InvalidateSessionAuthority(sessionID)
				} else if revokeGrantsOnly {
					m.broker.RevokeSessionGrants(sessionID)
				}
			}
			m.notify()
			return nil
		}

		isMetadataOnly := allowMetadataMerge && sessionsOnlyDifferInMetadata(&before, &candidate)
		committed := false
		preCommitCheck := func() error {
			if m.sessions[sessionID] != rt || rt.Session != origSessPtr ||
				rt.sessionEpoch.Load() != origEpoch || m.sessionDeleteEpoch[sessionID] != origDelEpoch {
				return ErrSessionReplaced
			}
			// P1-3: Never commit a stale pre-stream snapshot or overwrite newly
			// received streaming deltas while saving. Non-message edits retry
			// against the latest transcript; message edits fail closed.
			if rt.msgRev != capturedMsgRev {
				if !messagesChanged {
					return errUpdateMsgRevRetry
				}
				return ErrSessionVersionConflict
			}
			if rt.Session != nil {
				// Defense-in-depth: never retract an already-accepted delivery receipt.
				for _, did := range rt.Session.AcceptedDeliveryIDs {
					if id := strings.TrimSpace(did); id != "" && !slices.Contains(candidate.AcceptedDeliveryIDs, id) {
						return ErrSessionVersionConflict
					}
				}
			}
			return nil
		}
		onCommitLocked := func() {
			committed = true
			if rt.Session == nil {
				return
			}
			if isMetadataOnly {
				applySessionMetadataDiff(&before, &candidate, rt.Session)
			} else {
				applySessionFieldChangesLocked(&before, &candidate, rt.Session, messagesChanged)
				if messagesChanged {
					rt.msgRev++
				}
			}
			if rt.Session.ScopeEpoch > rt.localScopeEpoch {
				rt.localScopeEpoch = rt.Session.ScopeEpoch
			}
			if contextReset {
				rt.contextChanged = rt.Running
			}
			if backendOrRootChanged {
				delete(m.mcpRuntime, sessionID)
				if rt.Running {
					rt.contextChanged = true
				}
			}
		}

		_, _, _, err := m.saveSessionOrderedEpochDelCoordWithHooks(
			sessionID, rt, origEpoch, origDelEpoch, saveRev, &candidate, preCommitCheck, onCommitLocked,
		)
		if errors.Is(err, errUpdateMsgRevRetry) {
			continue
		}
		if err == nil && !committed {
			err = ErrSessionVersionConflict
		}
		if errors.Is(err, ErrSessionVersionConflict) && isMetadataOnly {
			err = m.mergeMetadataSave(candidate.WorkspaceRoot, sessionID, rt, origEpoch, origDelEpoch, origCoordPathKey, origCoordDelSeq, func(latest *Session) {
				applySessionMetadataDiff(&before, &candidate, latest)
			})
			if err == nil {
				m.mu.Lock()
				if !m.closed && m.sessions[sessionID] == rt && rt.Session == origSessPtr &&
					rt.sessionEpoch.Load() == origEpoch && m.sessionDeleteEpoch[sessionID] == origDelEpoch {
					if contextReset {
						rt.contextChanged = rt.Running
					}
					if backendOrRootChanged {
						delete(m.mcpRuntime, sessionID)
						if rt.Running {
							rt.contextChanged = true
						}
					}
				}
				m.mu.Unlock()
			}
		}
		if err != nil {
			return err
		}
		if m.broker != nil {
			if invalidateAuth {
				m.broker.InvalidateSessionAuthority(sessionID)
			} else if revokeGrantsOnly {
				m.broker.RevokeSessionGrants(sessionID)
			}
		}
		m.notify()
		return nil
	}
	return ErrSessionVersionConflict
}

// SetPlanProposalStatus updates the review status ("approved" or "dismissed")
// of a message's PlanProposal and persists the session cleanly. Returns true
// only when the status change was durably committed.
func (m *Manager) SetPlanProposalStatus(sessionID, msgID, status string) bool {
	updated, err := m.SetPlanProposalStatusErr(sessionID, msgID, status)
	return updated && err == nil
}

// SetPlanProposalStatusErr updates the review status ("approved" or "dismissed")
// of a message's PlanProposal using a single atomic version-checked commit
// (never silently merging over stale versions). Approving or dismissing a
// proposal that is no longer pending fails closed with ErrPlanProposalNotPending.
func (m *Manager) SetPlanProposalStatusErr(sessionID, msgID, status string) (bool, error) {
	if m == nil || sessionID == "" || msgID == "" {
		return false, nil
	}
	errNotFound := errors.New("plan proposal message not found")
	updated := false
	err := m.updateSessionErrWithCheck(sessionID, false, func(s *Session) error {
		for i := range s.Messages {
			if s.Messages[i].ID == msgID && s.Messages[i].PlanProposal != nil {
				if (status == PlanStatusApproved || status == PlanStatusDismissed) &&
					!isPlanProposalPending(s.Messages[i].PlanProposal.Status) {
					return ErrPlanProposalNotPending
				}
				s.Messages[i].PlanProposal.Status = status
				updated = true
				return nil
			}
		}
		return errNotFound
	})
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return updated, nil
}

// ApprovePlanProposalAndSwitchModeErr atomically verifies that sessionID is
// not ForceReadOnly, message msgID still holds a pending PlanProposal, and the
// persisted session version has not drifted concurrently, then sets
// PlanProposal.Status = PlanStatusApproved AND Mode = ModeAgent in ONE single
// version-checked commit (with NO silent metadata merge).
func (m *Manager) ApprovePlanProposalAndSwitchModeErr(sessionID, msgID string) (bool, error) {
	if m == nil {
		return false, errors.New("ai manager unavailable")
	}
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(msgID) == "" {
		return false, ErrPlanProposalNotPending
	}
	err := m.updateSessionErrWithCheck(sessionID, false, func(s *Session) error {
		if s.ForceReadOnly {
			return fmt.Errorf("%w: cannot approve plan and switch to agent mode on force read-only session", ErrSessionPolicyDrift)
		}
		for i := range s.Messages {
			if s.Messages[i].ID == msgID && s.Messages[i].PlanProposal != nil {
				if !isPlanProposalPending(s.Messages[i].PlanProposal.Status) {
					return ErrPlanProposalNotPending
				}
				s.Messages[i].PlanProposal.Status = PlanStatusApproved
				s.Mode = ModeAgent
				s.UpdatedAt = time.Now()
				return nil
			}
		}
		return ErrPlanProposalNotPending
	})
	if err != nil {
		return false, err
	}
	return true, nil
}

// CLISlashCommands returns any slash commands / skills reported by Claude CLI or ACP init.
func (m *Manager) CLISlashCommands() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]string(nil), m.cliSlashCommands...)
}

// AddCLISlashCommands merges dynamically discovered CLI/ACP slash commands into m.
func (m *Manager) AddCLISlashCommands(cmds []string) {
	if len(cmds) == 0 {
		return
	}
	m.mu.Lock()
	seen := make(map[string]bool, len(m.cliSlashCommands))
	for _, c := range m.cliSlashCommands {
		seen[c] = true
	}
	added := false
	for _, c := range cmds {
		c = strings.TrimPrefix(strings.TrimSpace(c), "/")
		if c != "" && !seen[c] {
			seen[c] = true
			m.cliSlashCommands = append(m.cliSlashCommands, c)
			added = true
		}
	}
	m.mu.Unlock()
	if added {
		m.notify()
	}
}

// AppendLocalNote appends a local assistant Markdown message (for instant IDE
// commands like /help) without invoking a remote LLM turn.
func (m *Manager) AppendLocalNote(sessionID, userText, markdownNote string) {
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.Unlock()
		return
	}
	rt.cancelFollowUps()
	rt.Session.attachLegacyPlan()
	rt.Session.PlanSteps = nil
	rt.Session.PlanIntro = ""
	now := time.Now()
	if strings.TrimSpace(userText) != "" {
		rt.Session.Messages = append(rt.Session.Messages, Message{
			ID:        fmt.Sprintf("u-local-%d", now.UnixNano()),
			Role:      "user",
			Text:      userText,
			Done:      true,
			CreatedAt: now,
		})
	}
	rt.Session.Messages = append(rt.Session.Messages, Message{
		ID:   fmt.Sprintf("a-local-%d", now.UnixNano()),
		Role: "assistant",
		Blocks: []ContentBlock{{
			Type: "text",
			Text: markdownNote,
		}},
		Done:      true,
		CreatedAt: now,
	})
	rt.msgRev++
	rt.Session.UpdatedAt = now
	m.mu.Unlock()
	m.notify()
}

// RenameSession updates a session's title and saves it to disk.
// When another window persisted newer messages or delivery receipts on disk,
// RenameSession merges ONLY the Title and UpdatedAt fields onto the latest
// disk record so newer history and receipts are never overwritten.
func (m *Manager) RenameSession(workspaceRoot, sessionID, newTitle string) error {
	newTitle = strings.TrimSpace(newTitle)
	if newTitle == "" {
		return fmt.Errorf("title cannot be empty")
	}
	rt := m.GetRuntime(workspaceRoot, sessionID)
	if rt == nil || rt.Session == nil {
		return fmt.Errorf("session %q not found", sessionID)
	}
	m.mu.Lock()
	session := rt.Session
	if session == nil || m.sessions[sessionID] != rt {
		m.mu.Unlock()
		return ErrSessionReplaced
	}
	oldTitle, oldTime := session.Title, session.UpdatedAt
	renameTime := time.Now()
	session.Title = newTitle
	session.UpdatedAt = renameTime
	rt.storeRev++
	saveRev := rt.storeRev
	saveEpoch := ensureSessionEpochLocked(rt)
	saveDelEpoch := m.sessionDeleteEpoch[sessionID]
	origCoordPathKey := rt.coordPathKey
	origCoordDelSeq := rt.coordDelSeq
	snap := cloneSession(session)
	stampSnapshotCoordProvenanceLocked(&snap, rt)
	m.mu.Unlock()
	_, _, _, err := m.saveSessionOrderedEpochDelCoordWithHooks(sessionID, rt, saveEpoch, saveDelEpoch, saveRev, &snap, func() error {
		if m.sessions[sessionID] != rt || rt.Session != session || rt.sessionEpoch.Load() != saveEpoch {
			return ErrSessionReplaced
		}
		if rt.Session != nil {
			for _, did := range rt.Session.AcceptedDeliveryIDs {
				if id := strings.TrimSpace(did); id != "" && !slices.Contains(snap.AcceptedDeliveryIDs, id) {
					return ErrSessionVersionConflict
				}
			}
		}
		return nil
	}, nil)
	if errors.Is(err, ErrSessionVersionConflict) {
		wsForLoad := snap.WorkspaceRoot
		if isEmptyFSPath(wsForLoad) {
			wsForLoad = workspaceRoot
		}
		err = m.mergeMetadataSave(wsForLoad, sessionID, rt, saveEpoch, saveDelEpoch, origCoordPathKey, origCoordDelSeq, func(latest *Session) {
			latest.Title = newTitle
			latest.UpdatedAt = renameTime
		})
	}
	if err != nil {
		// Keep any concurrent stream updates. Only undo this rename.
		m.mu.Lock()
		if rt.Session == session && session.Title == newTitle {
			session.Title = oldTitle
			if session.UpdatedAt == snap.UpdatedAt {
				session.UpdatedAt = oldTime
			}
		}
		m.mu.Unlock()
	}
	m.notify()
	return err
}

// TogglePinSession toggles Pinned on a session and persists it.
// When another window persisted newer messages or delivery receipts on disk,
// TogglePinSession merges ONLY the Pinned field onto the latest disk record.
func (m *Manager) TogglePinSession(workspaceRoot, sessionID string) (bool, error) {
	rt := m.GetRuntime(workspaceRoot, sessionID)
	if rt == nil || rt.Session == nil {
		return false, fmt.Errorf("session %q not found", sessionID)
	}
	m.mu.Lock()
	session := rt.Session
	if session == nil || m.sessions[sessionID] != rt {
		m.mu.Unlock()
		return false, ErrSessionReplaced
	}
	oldPinned := session.Pinned
	session.Pinned = !session.Pinned
	pinned := session.Pinned
	rt.storeRev++
	saveRev := rt.storeRev
	saveEpoch := ensureSessionEpochLocked(rt)
	saveDelEpoch := m.sessionDeleteEpoch[sessionID]
	origCoordPathKey := rt.coordPathKey
	origCoordDelSeq := rt.coordDelSeq
	snap := cloneSession(session)
	stampSnapshotCoordProvenanceLocked(&snap, rt)
	m.mu.Unlock()
	_, _, _, err := m.saveSessionOrderedEpochDelCoordWithHooks(sessionID, rt, saveEpoch, saveDelEpoch, saveRev, &snap, func() error {
		if m.sessions[sessionID] != rt || rt.Session != session || rt.sessionEpoch.Load() != saveEpoch {
			return ErrSessionReplaced
		}
		if rt.Session != nil {
			for _, did := range rt.Session.AcceptedDeliveryIDs {
				if id := strings.TrimSpace(did); id != "" && !slices.Contains(snap.AcceptedDeliveryIDs, id) {
					return ErrSessionVersionConflict
				}
			}
		}
		return nil
	}, nil)
	if errors.Is(err, ErrSessionVersionConflict) {
		wsForLoad := snap.WorkspaceRoot
		if isEmptyFSPath(wsForLoad) {
			wsForLoad = workspaceRoot
		}
		err = m.mergeMetadataSave(wsForLoad, sessionID, rt, saveEpoch, saveDelEpoch, origCoordPathKey, origCoordDelSeq, func(latest *Session) {
			latest.Pinned = pinned
		})
	}
	if err != nil {
		m.mu.Lock()
		if rt.Session == session && session.Pinned == pinned {
			session.Pinned = oldPinned
		}
		m.mu.Unlock()
		pinned = oldPinned
	}
	m.notify()
	return pinned, err
}

// DeleteSession cancels any running turn, removes the session from memory and disk.
//
// Lock ordering: coord.mu -> m.mu (NEVER acquires m.saveMu or st.saveMu),
// strictly compatible with m.saveMu -> st.saveMu -> coord.mu -> m.mu so
// DeleteSession never deadlocks with an in-flight save while still publishing
// an immediate process-wide tombstone visible to all Managers and SessionStores.
func (m *Manager) DeleteSession(workspaceRoot, sessionID string) error {
	m.Cancel(sessionID)
	if m.broker != nil {
		m.broker.ClearSession(sessionID)
	}

	wsRoot := workspaceRoot
	m.mu.RLock()
	store := m.store
	if isEmptyFSPath(wsRoot) {
		if rt := m.sessions[sessionID]; rt != nil && rt.Session != nil {
			wsRoot = rt.Session.WorkspaceRoot
		}
	}
	m.mu.RUnlock()

	var extraCancels []context.CancelFunc
	var acps []*ACPBackend
	var claudes []*ClaudeCLIBackend
	var err error
	var notExist bool
	var myDelEpoch uint64

	for attempt := 0; attempt < 2; attempt++ {
		var coord *sessionFileCoord
		if store != nil && !isEmptyFSPath(wsRoot) && strings.TrimSpace(sessionID) != "" {
			coord = sessionFileCoordFor(store.sessionFilePath(wsRoot, sessionID))
			store.registerSessionCoord(sessionID, coord)
		}
		if coord != nil {
			coord.mu.Lock()
		}
		m.mu.Lock()
		if coord == nil && store != nil && attempt == 0 {
			if rt := m.sessions[sessionID]; rt != nil && rt.Session != nil && !isEmptyFSPath(rt.Session.WorkspaceRoot) {
				wsRoot = rt.Session.WorkspaceRoot
				m.mu.Unlock()
				continue
			}
		}
		if rt := m.sessions[sessionID]; rt != nil {
			rt.sessionEpoch.Store(m.allocSessionEpochLocked())
			rt.turnEpoch++
			rt.cancelFollowUps()
			if rt.Running && rt.cancel != nil {
				extraCancels = append(extraCancels, rt.cancel)
			}
			if isEmptyFSPath(wsRoot) && rt.Session != nil {
				wsRoot = rt.Session.WorkspaceRoot
			}
			rt.Running = false
			rt.starting = false
			rt.draining = false
			rt.scheduled = false
			rt.isolated = false
			rt.activeWorkdir = ""
			rt.activeWritable = false
			rt.turnCtx = nil
			rt.cancel = nil
			rt.cancelRequestedTurnEpoch = 0
			rt.exitCh = nil
			rt.activeTurnScope = ScopeBinding{}
			_ = rt.claimQueuedAndSteerLocked()
			rt.staleEntries = nil
			rt.staleQueuedRev++
			rt.SuggestedPrompt = ""
			rt.clearTurnSuffixTrackingLocked()
		}
		for _, exec := range m.activeTurns {
			if exec != nil && exec.sessionID == sessionID && exec.cancel != nil {
				extraCancels = append(extraCancels, exec.cancel)
			}
		}
		delete(m.sessions, sessionID)
		delete(m.mcpRuntime, sessionID)
		delete(m.mcpSessionInvalidSeq, sessionID)
		delete(m.orphanedReconfirm, sessionID)
		delete(m.orphanedReconfirmRev, sessionID)
		delete(m.provisionalDeliveries, sessionID)
		if m.sessionDeleteEpoch == nil {
			m.sessionDeleteEpoch = make(map[string]uint64)
		}
		m.sessionDeleteEpoch[sessionID]++
		myDelEpoch = m.sessionDeleteEpoch[sessionID]
		delete(m.lastSavedRev, sessionID)
		delete(m.lastSavedEpoch, sessionID)
		delete(m.lastSavedFileSeq, sessionID)
		delete(m.lastSavedCoordDelSeq, sessionID)
		for _, b := range m.backends {
			switch typed := b.(type) {
			case *ACPBackend:
				acps = append(acps, typed)
			case *ClaudeCLIBackend:
				claudes = append(claudes, typed)
			}
		}
		if coord != nil {
			coord.deleteSeq++
			coord.commitSeq++
			coord.markDeletedLocked(coord.commitSeq, coord.deleteSeq)
			coord.setAcceptedDeliveriesLocked(nil)
			coord.lastSyncedInfo = nil
			coord.clearHashLocked(coord.commitSeq)
		}
		if store != nil {
			err, notExist = store.deletePrimaryDirect(wsRoot, sessionID)
		}
		m.mu.Unlock()
		if coord != nil {
			coord.mu.Unlock()
		}
		break
	}

	for _, cancelFn := range extraCancels {
		cancelFn()
	}
	for _, ab := range acps {
		ab.CloseSession(sessionID)
	}
	for _, cb := range claudes {
		cb.CloseSession(sessionID)
	}
	if notExist && store != nil {
		if aliasPath := store.findAliasPath(wsRoot, sessionID); aliasPath != "" {
			aliasCoord := sessionFileCoordFor(aliasPath)
			store.registerSessionCoord(sessionID, aliasCoord)
			if aliasCoord != nil {
				aliasCoord.mu.Lock()
			}
			m.mu.Lock()
			if m.sessionDeleteEpoch[sessionID] == myDelEpoch && m.sessions[sessionID] == nil {
				if aliasCoord != nil {
					aliasCoord.deleteSeq++
					aliasCoord.commitSeq++
					aliasCoord.markDeletedLocked(aliasCoord.commitSeq, aliasCoord.deleteSeq)
					aliasCoord.setAcceptedDeliveriesLocked(nil)
					aliasCoord.lastSyncedInfo = nil
					aliasCoord.clearHashLocked(aliasCoord.commitSeq)
				}
				if rmErr := removeSessionFile(aliasPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					err = rmErr
				}
			}
			m.mu.Unlock()
			if aliasCoord != nil {
				aliasCoord.mu.Unlock()
			}
		}
	}
	m.notify()
	return err
}

// ForkSession clones an existing session into a brand-new conversation branch
// preserving history (and passing --fork-session on next Claude CLI turn).
func (m *Manager) ForkSession(workspaceRoot, sourceSessionID string) (*Session, error) {
	rt := m.GetRuntime(workspaceRoot, sourceSessionID)
	if rt == nil || rt.Session == nil {
		return nil, fmt.Errorf("session %q not found", sourceSessionID)
	}
	m.mu.RLock()
	src := cloneSession(rt.Session)
	m.mu.RUnlock()

	now := time.Now()
	forked := &src
	forkID := NewSessionID()
	forked.ID = forkID
	forked.Title = src.Title + " (分支)"
	forked.Origin = "" // a chat of its own
	forked.Pinned = false
	forked.AcceptedDeliveryIDs = nil
	forked.CreatedAt = now
	forked.UpdatedAt = now
	forked.loadedCoordPath = ""
	forked.loadedCommitSeq = 0
	forked.loadedDeleteSeq = 0
	forked.hasLoadedCoord = false
	// Keep CLISessionID only when bound to the source's current ContextEpoch;
	// caller passes forkCLI=true on the first turn.
	if !forked.Continuation().ValidFor(forked.ContextEpoch) {
		forked.CLISessionID = ""
		forked.CLISessionEpoch = 0
	}
	forkRT := m.PutSession(forked)
	m.mu.Lock()
	var forkRev, forkEpoch, forkDelEpoch uint64
	if forkRT != nil {
		forkRT.storeRev++
		forkRev = forkRT.storeRev
		forkEpoch = ensureSessionEpochLocked(forkRT)
	}
	forkDelEpoch = m.sessionDeleteEpoch[forkID]
	forkSnap := cloneSession(forked)
	stampSnapshotCoordProvenanceLocked(&forkSnap, forkRT)
	m.mu.Unlock()
	if err := m.saveSessionOrderedEpochDel(forkID, forkRT, forkEpoch, forkDelEpoch, forkRev, &forkSnap); err != nil {
		return nil, err
	}
	m.notify()
	return forked, nil
}

// ExportMarkdown formats a Session into clean Markdown for clipboard/export.
func ExportMarkdown(s *Session) string {
	if s == nil {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", s.Title)
	fmt.Fprintf(&sb, "- 工作区：`%s`\n", s.WorkspaceRoot)
	fmt.Fprintf(&sb, "- 后端：`%s` (%s)\n", s.BackendID, s.Model)
	fmt.Fprintf(&sb, "- 模式：`%s`\n\n", s.Mode)
	for _, msg := range s.Messages {
		if msg.Role == "user" {
			sb.WriteString("## 用户\n\n")
			if len(msg.Attachments) > 0 {
				var chips []string
				for _, a := range msg.Attachments {
					chips = append(chips, "`@"+a.Label+"`")
				}
				sb.WriteString("上下文：" + strings.Join(chips, " ") + "\n\n")
			}
			sb.WriteString(strings.TrimSpace(msg.Text) + "\n\n")
		} else {
			sb.WriteString("## AI 助手\n\n")
			for _, blk := range msg.Blocks {
				switch blk.Type {
				case "tool":
					if blk.Tool != nil {
						fmt.Fprintf(&sb, "> 工具：%s `%s`\n", blk.Tool.DisplayVerb, blk.Tool.Target)
					}
				case "text":
					if strings.TrimSpace(blk.Text) != "" {
						sb.WriteString(strings.TrimSpace(blk.Text) + "\n\n")
					}
				}
			}
			if msg.Error != "" {
				fmt.Fprintf(&sb, "**错误**：%s\n\n", msg.Error)
			}
		}
	}
	return strings.TrimSpace(sb.String()) + "\n"
}

func cloneMessages(src []Message) []Message {
	if len(src) == 0 {
		return nil
	}
	out := make([]Message, len(src))
	for i, msg := range src {
		mc := msg
		mc.PlanSteps = slices.Clone(msg.PlanSteps)
		mc.Subagents = slices.Clone(msg.Subagents)
		mc.BackgroundTasks = slices.Clone(msg.BackgroundTasks)
		if msg.ScheduleProposal != nil {
			proposal := *msg.ScheduleProposal
			mc.ScheduleProposal = &proposal
		}
		if msg.PlanProposal != nil {
			mc.PlanProposal = msg.PlanProposal.clone()
		}
		if len(msg.Attachments) > 0 {
			mc.Attachments = append([]ContextAttachment(nil), msg.Attachments...)
		} else {
			mc.Attachments = nil
		}
		if len(msg.Blocks) > 0 {
			mc.Blocks = make([]ContentBlock, len(msg.Blocks))
			for j, blk := range msg.Blocks {
				bc := blk
				if blk.Tool != nil {
					tc := *blk.Tool
					if tc.BlockedCommand != nil {
						c := *tc.BlockedCommand
						tc.BlockedCommand = &c
					}
					bc.Tool = &tc
				}
				mc.Blocks[j] = bc
			}
		} else {
			mc.Blocks = nil
		}
		out[i] = mc
	}
	return out
}

func cloneSession(s *Session) Session {
	if s == nil {
		return Session{}
	}
	cp := *s
	if len(s.PlanSteps) > 0 {
		cp.PlanSteps = append([]PlanStep(nil), s.PlanSteps...)
	} else {
		cp.PlanSteps = nil
	}
	if len(s.AcceptedDeliveryIDs) > 0 {
		cp.AcceptedDeliveryIDs = slices.Clone(s.AcceptedDeliveryIDs)
	} else {
		cp.AcceptedDeliveryIDs = nil
	}
	cp.Messages = cloneMessages(s.Messages)
	return cp
}

func (m *Manager) notify() {
	if m.onChange != nil {
		m.onChange()
	}
}

// --- Session MCP Runtime Snapshot & Control (M1) ---

func (m *Manager) mcpEventOriginValidLocked(rt *SessionRuntime, s *Session, ev Event) bool {
	if s == nil {
		return false
	}
	if rt != nil {
		if rt.contextChanged {
			return false
		}
		if rt.turnBackendID != "" && rt.turnBackendID != s.BackendID {
			return false
		}
		if rt.turnRoot != "" && cleanPathForCompare(rt.turnRoot) != cleanPathForCompare(s.WorkspaceRoot) {
			return false
		}
	}
	if ev.MCPProcID != "" {
		_, _, liveProcID, _, _, _, _ := m.resolveMCPBackendInfoLocked(s)
		if strings.HasPrefix(ev.MCPProcID, "oneshot:") {
			if liveProcID != "" {
				return false
			}
		} else if liveProcID != ev.MCPProcID {
			return false
		}
	}
	return true
}

func (m *Manager) resolveMCPBackendInfoLocked(s *Session) (Backend, BackendKind, string, bool, ACPMCPCapabilities, bool, string) {
	if s == nil {
		return nil, "", "", false, ACPMCPCapabilities{}, false, ""
	}
	backend := m.backends[s.BackendID]
	kind := s.BackendKind
	if backend != nil {
		kind = backend.Kind()
	}
	switch typed := backend.(type) {
	case *ClaudeCLIBackend:
		pid := typed.SessionProcID(s.ID)
		return backend, kind, pid, pid != "", ACPMCPCapabilities{}, false, ""
	case *ACPBackend:
		pid := typed.SessionProcID(s.ID)
		attached, transport := typed.SessionMCPAttached(s.ID)
		return backend, kind, pid, pid != "", typed.SessionMCPCapabilities(s.ID), attached, transport
	default:
		return backend, kind, "", false, ACPMCPCapabilities{}, false, ""
	}
}

func (m *Manager) codexBinPath() string {
	m.mu.RLock()
	override := m.mcpCodexBin
	m.mu.RUnlock()
	if strings.TrimSpace(override) != "" {
		return override
	}
	return ResolveCodexMCPBinary()
}

func (m *Manager) mcpHomePath() string {
	m.mu.RLock()
	override := m.mcpHomeDir
	m.mu.RUnlock()
	return override
}

// MCPSnapshot returns a deep, race-free snapshot of the session's MCP servers
// and runtime process/capability bindings.
func (m *Manager) MCPSnapshot(sessionID string) MCPSessionSnapshot {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return MCPSessionSnapshot{SessionID: sessionID}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.mcpSnapshotLocked(sessionID)
}

func (m *Manager) mcpSnapshotLocked(sessionID string) MCPSessionSnapshot {
	rt := m.sessions[sessionID]
	var s *Session
	if rt != nil {
		s = rt.Session
	}
	_, kind, procID, activeProc, acpCaps, acpAttached, acpTransport := m.resolveMCPBackendInfoLocked(s)

	if snap := m.mcpRuntime[sessionID]; snap != nil {
		if s == nil || (snap.BackendID == s.BackendID && (kind == "" || snap.BackendKind == kind)) {
			cp := snap.clone()
			cp.ActiveProc = activeProc
			if kind == BackendACP {
				cp.ACPCaps = acpCaps
			}
			if s != nil && snap.ProcInstanceID != procID {
				// Never stamp a new ProcInstanceID onto servers produced by a different proc.
				// Preserve snap.ProcInstanceID as the honest origin and mark stale runtime
				// state accordingly so callers never mistake old proc output for live state.
				for i := range cp.Servers {
					srv := &cp.Servers[i]
					if srv.AuthOp != nil && srv.AuthOp.ProcInstanceID != procID {
						srv.AuthOp = nil
					}
					if srv.Builtin {
						if kind == BackendACP {
							rev := srv.ConfigRev
							*srv = acpBuiltinGodeServerStatus(activeProc, acpAttached, acpTransport)
							srv.ConfigRev = rev
						} else if snap.ProcInstanceID != "" {
							srv.Tools = nil
							srv.Status = MCPStatusPending
						}
						continue
					}
					if snap.ProcInstanceID != "" && !srv.DisabledInProject && !srv.ReservedConflict && srv.Status == MCPStatusConnected {
						srv.Tools = nil
						if !activeProc {
							srv.Status = MCPStatusPending
						} else if kind == BackendACP {
							srv.Status = MCPStatusConfiguredUnknown
						} else {
							srv.Status = MCPStatusNeedsReload
						}
					}
				}
			} else if s != nil && kind == BackendACP {
				for i := range cp.Servers {
					if cp.Servers[i].Builtin {
						rev := cp.Servers[i].ConfigRev
						cp.Servers[i] = acpBuiltinGodeServerStatus(activeProc, acpAttached, acpTransport)
						cp.Servers[i].ConfigRev = rev
						break
					}
				}
			}
			return cp
		}
	}

	out := MCPSessionSnapshot{
		SessionID:      sessionID,
		ProcInstanceID: procID,
		ActiveProc:     activeProc,
		ACPCaps:        acpCaps,
	}
	if s != nil {
		out.BackendID = s.BackendID
		out.BackendKind = kind
		if kind == BackendOpenAICompat {
			out.Servers = []MCPServerStatus{builtinGodeServerStatus(MCPStatusConnected)}
		} else if kind == BackendACP && activeProc {
			out.Servers = []MCPServerStatus{acpBuiltinGodeServerStatus(true, acpAttached, acpTransport)}
		}
	}
	return out
}

type mcpServerMatchKey struct {
	builtin  bool
	conflict bool
	name     string
}

func isMCPErrorStatus(status string) bool {
	switch status {
	case MCPStatusNeedsAuth, MCPStatusAuthFailed, MCPStatusForbidden, MCPStatusFailed:
		return true
	default:
		return false
	}
}

// touchMCPSnapshotLocked stamps every in-place snapshot mutation with a fresh
// SnapshotRev and LastRefreshSeq so any earlier in-flight RefreshMCPStatus or
// control requery cannot overwrite newer config/toggle/auth/incident state (R6, F4).
func (m *Manager) touchMCPSnapshotLocked(snap *MCPSessionSnapshot) {
	if snap == nil {
		return
	}
	snap.UpdatedAt = time.Now()
	snap.SnapshotRev = m.mcpSnapshotRev.Add(1)
	seq := m.mcpRefreshSeq.Add(1)
	snap.LastRefreshSeq = seq
	if snap.SessionID != "" {
		if m.mcpSessionInvalidSeq == nil {
			m.mcpSessionInvalidSeq = make(map[string]uint64)
		}
		if seq > m.mcpSessionInvalidSeq[snap.SessionID] {
			m.mcpSessionInvalidSeq[snap.SessionID] = seq
		}
	}
}

func (m *Manager) advanceMCPSessionInvalidSeqLocked(sessionID string) uint64 {
	seq := m.mcpRefreshSeq.Add(1)
	if sessionID != "" {
		if m.mcpSessionInvalidSeq == nil {
			m.mcpSessionInvalidSeq = make(map[string]uint64)
		}
		if seq > m.mcpSessionInvalidSeq[sessionID] {
			m.mcpSessionInvalidSeq[sessionID] = seq
		}
		if snap := m.mcpRuntime[sessionID]; snap != nil && snap.LastRefreshSeq < seq {
			snap.LastRefreshSeq = seq
		}
	}
	return seq
}

func (m *Manager) mcpRefreshSeqStaleLocked(sessionID, backendID string, reqSeq uint64) bool {
	if reqSeq == 0 {
		return false
	}
	if inv := m.mcpSessionInvalidSeq[sessionID]; inv > reqSeq {
		return true
	}
	if prev := m.mcpRuntime[sessionID]; prev != nil && (backendID == "" || prev.BackendID == backendID) && prev.LastRefreshSeq > reqSeq {
		return true
	}
	return false
}

func (m *Manager) foldMCPServersLocked(s *Session, incoming []MCPServerStatus, lastErr string, preserveAuthPending bool, refreshSeq uint64) *MCPSessionSnapshot {
	if m.mcpRuntime == nil {
		m.mcpRuntime = make(map[string]*MCPSessionSnapshot)
	}
	_, kind, procID, activeProc, acpCaps, acpAttached, acpTransport := m.resolveMCPBackendInfoLocked(s)

	prev := m.mcpRuntime[s.ID]
	if prev != nil && (prev.BackendID != s.BackendID || (kind != "" && prev.BackendKind != kind)) {
		prev = nil
	}
	nextRefreshSeq := refreshSeq
	if nextRefreshSeq == 0 {
		nextRefreshSeq = m.mcpRefreshSeq.Add(1)
	}
	if prev != nil && prev.LastRefreshSeq > nextRefreshSeq {
		nextRefreshSeq = prev.LastRefreshSeq
	}

	prevByKey := make(map[mcpServerMatchKey]MCPServerStatus)
	var prevBuiltin *MCPServerStatus
	if prev != nil {
		for _, srv := range prev.Servers {
			k := mcpServerMatchKey{builtin: srv.Builtin, conflict: srv.ReservedConflict, name: srv.Name}
			prevByKey[k] = srv
			if srv.Builtin {
				cp := srv.clone()
				prevBuiltin = &cp
			}
		}
	}

	nextByKey := make(map[mcpServerMatchKey]MCPServerStatus)
	var hasBuiltin bool

	for _, raw := range incoming {
		srv := raw.clone()
		srv.Name = strings.TrimSpace(srv.Name)
		if srv.Name == "" {
			continue
		}
		if strings.EqualFold(srv.Name, "gode") && !srv.Builtin {
			sc := strings.ToLower(strings.TrimSpace(srv.Scope))
			if srv.ReservedConflict || sc == "user" || sc == "project" || sc == "local" {
				srv.ReservedConflict = true
				srv.Builtin = false
				srv.Status = MCPStatusReservedConflict
				srv.ErrorKind = MCPErrorReservedConflict
				if srv.ErrorDetail == "" {
					srv.ErrorDetail = "外部配置中存在同名 gode 服务，已隔离且不覆盖内置 Gode MCP 网关"
				}
			} else {
				srv.Builtin = true
				srv.Scope = "builtin"
				srv.AuthMode = MCPAuthInternal
			}
		}
		if srv.ProjectRoot == "" && (srv.Scope == "project" || srv.Scope == "local") {
			srv.ProjectRoot = s.WorkspaceRoot
		}
		if srv.Builtin {
			hasBuiltin = true
		}

		k := mcpServerMatchKey{builtin: srv.Builtin, conflict: srv.ReservedConflict, name: srv.Name}
		old, hadOld := prevByKey[k]
		sameNode := hadOld &&
			(old.Scope == "" || srv.Scope == "" || old.Scope == srv.Scope) &&
			(old.ConfigPath == "" || srv.ConfigPath == "" || cleanPathForCompare(old.ConfigPath) == cleanPathForCompare(srv.ConfigPath)) &&
			(old.Transport == "" || srv.Transport == "" || old.Transport == srv.Transport)

		if !sameNode {
			srv.ConfigRev = m.mcpCfgRev.Add(1)
			srv.configSourceRev = m.mcpCfgRev.Add(1)
			srv.AuthOp = nil
			if isMCPErrorStatus(srv.Status) {
				srv.IncidentSeq = m.mcpIncidentSeq.Add(1)
			}
		} else {
			if srv.Scope == "" {
				srv.Scope = old.Scope
			}
			if srv.Transport == "" {
				srv.Transport = old.Transport
			}
			if srv.ConfigPath == "" {
				srv.ConfigPath = old.ConfigPath
			}
			if srv.ProjectRoot == "" {
				srv.ProjectRoot = old.ProjectRoot
			}
			if srv.AuthMode == "" {
				srv.AuthMode = old.AuthMode
			}
			if old.ConfigRev == 0 {
				srv.ConfigRev = m.mcpCfgRev.Add(1)
			} else {
				srv.ConfigRev = old.ConfigRev
			}
			srv.configSourceRev = old.configSourceRev
			if srv.configSourceRev == 0 {
				srv.configSourceRev = m.mcpCfgRev.Add(1)
			}
			srv.IncidentSeq = old.IncidentSeq

			wasDisabled := old.DisabledInProject || old.Status == MCPStatusDisabled
			nowDisabled := srv.DisabledInProject || srv.Status == MCPStatusDisabled
			srv.pendingToggleOpID = 0
			if nowDisabled {
				srv.DisabledInProject = true
				srv.Status = MCPStatusDisabled
				srv.AuthOp = nil
				if !srv.entryDisabled && !srv.projectPolicyDisabled {
					srv.entryDisabled = old.entryDisabled
					srv.projectPolicyDisabled = old.projectPolicyDisabled
				}
				if !wasDisabled {
					srv.ConfigRev = m.mcpCfgRev.Add(1)
				}
			} else {
				srv.entryDisabled = false
				srv.projectPolicyDisabled = false
				if wasDisabled {
					srv.ConfigRev = m.mcpCfgRev.Add(1)
					srv.AuthOp = nil
				} else if old.AuthOp != nil {
					sameOriginOp := old.AuthOp.ProcInstanceID == procID &&
						old.AuthOp.BackendID == s.BackendID &&
						old.AuthOp.ConfigRev == srv.ConfigRev &&
						(old.AuthOp.NodeKey == mcpNodeKey(s.BackendID, srv, s.WorkspaceRoot) || (old.Scope == "" && old.ConfigPath == ""))
					if sameOriginOp {
						srv.AuthOp = old.AuthOp.clone()
					} else {
						srv.AuthOp = nil
					}
				}
				if preserveAuthPending && old.Status == MCPStatusAuthorizedPendingReload &&
					(srv.Status == MCPStatusConfiguredUnknown || srv.Status == MCPStatusPending) {
					srv.Status = MCPStatusAuthorizedPendingReload
				}
				if isMCPErrorStatus(srv.Status) && (old.Status != srv.Status || old.ErrorKind != srv.ErrorKind || srv.IncidentSeq == 0) {
					srv.IncidentSeq = m.mcpIncidentSeq.Add(1)
				}
			}
		}
		nextByKey[k] = srv
	}

	if !hasBuiltin {
		if kind == BackendACP {
			b := acpBuiltinGodeServerStatus(activeProc, acpAttached, acpTransport)
			if prevBuiltin != nil && prevBuiltin.ConfigRev != 0 {
				b.ConfigRev = prevBuiltin.ConfigRev
			} else {
				b.ConfigRev = m.mcpCfgRev.Add(1)
			}
			nextByKey[mcpServerMatchKey{builtin: true, name: b.Name}] = b
		} else if prevBuiltin != nil && (prev == nil || prev.ProcInstanceID == procID) {
			b := prevBuiltin.clone()
			if b.ConfigRev == 0 {
				b.ConfigRev = m.mcpCfgRev.Add(1)
			}
			nextByKey[mcpServerMatchKey{builtin: true, name: b.Name}] = b
		} else {
			status := MCPStatusPending
			if activeProc || kind == BackendOpenAICompat {
				status = MCPStatusConnected
			}
			b := builtinGodeServerStatus(status)
			b.ConfigRev = m.mcpCfgRev.Add(1)
			nextByKey[mcpServerMatchKey{builtin: true, name: b.Name}] = b
		}
	}

	servers := make([]MCPServerStatus, 0, len(nextByKey))
	for _, srv := range nextByKey {
		servers = append(servers, srv)
	}
	slices.SortFunc(servers, func(a, b MCPServerStatus) int {
		if a.Builtin != b.Builtin {
			if a.Builtin {
				return -1
			}
			return 1
		}
		if a.ReservedConflict != b.ReservedConflict {
			if a.ReservedConflict {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Name, b.Name)
	})

	snap := &MCPSessionSnapshot{
		SessionID:      s.ID,
		BackendID:      s.BackendID,
		BackendKind:    kind,
		ProcInstanceID: procID,
		ActiveProc:     activeProc,
		UpdatedAt:      time.Now(),
		SnapshotRev:    m.mcpSnapshotRev.Add(1),
		LastRefreshSeq: nextRefreshSeq,
		Servers:        servers,
		ACPCaps:        acpCaps,
		LastError:      sanitizeMCPOutput(lastErr),
	}
	m.mcpRuntime[s.ID] = snap
	return snap
}

// RefreshMCPStatus refreshes MCP runtime status for sessionID according to its
// active backend:
//   - Claude with active proc: queries live `mcp_status` over the control channel
//   - Claude without active proc: static read-only JSON fallback (zero subprocesses)
//   - Codex ACP: queries `codex mcp list --json` allowlist fields ("configured-unknown")
//   - Direct API / other ACP: reports built-in `gode` without faking Claude `mcp_status`
func (m *Manager) RefreshMCPStatus(ctx context.Context, sessionID string) (MCPSessionSnapshot, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return MCPSessionSnapshot{}, errors.New("缺少会话 ID")
	}
	reqSeq := m.mcpRefreshSeq.Add(1)

	m.mu.RLock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.RUnlock()
		return MCPSessionSnapshot{SessionID: sessionID}, fmt.Errorf("未找到会话 %q", sessionID)
	}
	origBackendID := rt.Session.BackendID
	origRoot := rt.Session.WorkspaceRoot
	origCleanRoot := cleanPathForCompare(origRoot)
	backend, kind, origProcID, origActive, acpCaps, _, _ := m.resolveMCPBackendInfoLocked(rt.Session)
	m.mu.RUnlock()

	refreshStaleLocked := func(curRT *SessionRuntime, curBackend Backend) bool {
		if curRT == nil || curRT.Session == nil {
			return true
		}
		if curRT.Session.BackendID != origBackendID || curBackend != backend {
			return true
		}
		if cleanPathForCompare(curRT.Session.WorkspaceRoot) != origCleanRoot {
			return true
		}
		if m.mcpRefreshSeqStaleLocked(sessionID, origBackendID, reqSeq) {
			return true
		}
		return false
	}

	switch typed := backend.(type) {
	case *ClaudeCLIBackend:
		if origActive && origProcID != "" {
			servers, afterProcID, err := typed.QueryMCPStatus(ctx, sessionID)
			if err == nil {
				m.mu.Lock()
				curRT := m.sessions[sessionID]
				var curSess *Session
				if curRT != nil {
					curSess = curRT.Session
				}
				curBackend, _, curProcID, curActive, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
				if refreshStaleLocked(curRT, curBackend) || !curActive || curProcID != origProcID || (afterProcID != "" && afterProcID != origProcID) {
					snap := m.mcpSnapshotLocked(sessionID)
					m.mu.Unlock()
					return snap, nil
				}
				snap := m.foldMCPServersLocked(curRT.Session, servers, "", false, reqSeq).clone()
				m.mu.Unlock()
				m.notify()
				return snap, nil
			}
			if !errors.Is(err, ErrNoActiveClaudeProc) {
				m.mu.Lock()
				curRT := m.sessions[sessionID]
				var curSess *Session
				if curRT != nil {
					curSess = curRT.Session
				}
				curBackend, _, curProcID, curActive, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
				if refreshStaleLocked(curRT, curBackend) || !curActive || curProcID != origProcID || (afterProcID != "" && afterProcID != origProcID) {
					snap := m.mcpSnapshotLocked(sessionID)
					m.mu.Unlock()
					return snap, err
				}
				if s := m.mcpRuntime[sessionID]; s != nil && s.BackendID == origBackendID {
					s.LastError = sanitizeMCPOutput(err.Error())
					s.UpdatedAt = time.Now()
					s.SnapshotRev = m.mcpSnapshotRev.Add(1)
					s.LastRefreshSeq = reqSeq
				}
				snap := m.mcpSnapshotLocked(sessionID)
				m.mu.Unlock()
				m.notify()
				return snap, err
			}
		}
		// Static read-only fallback when no live Claude process exists.
		staticServers, readErr := ReadStaticClaudeMCPServers(m.mcpHomePath(), origRoot)
		if m.mcpStaticReadHook != nil {
			m.mcpStaticReadHook()
		}
		m.mu.Lock()
		curRT := m.sessions[sessionID]
		var curSess *Session
		if curRT != nil {
			curSess = curRT.Session
		}
		curBackend, _, _, curActive, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
		if refreshStaleLocked(curRT, curBackend) || curActive {
			// Drop static fallback if backend/root/seq changed OR a live proc started concurrently.
			snap := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			return snap, nil
		}
		errStr := ""
		if readErr != nil {
			errStr = readErr.Error()
		}
		snap := m.foldMCPServersLocked(curRT.Session, staticServers, errStr, true, reqSeq).clone()
		m.mu.Unlock()
		m.notify()
		return snap, readErr

	case *ACPBackend:
		if typed.IsCodexAdapter() {
			servers, err := QueryCodexMCPConfigList(ctx, m.codexBinPath(), origRoot, nil)
			m.mu.Lock()
			curRT := m.sessions[sessionID]
			var curSess *Session
			if curRT != nil {
				curSess = curRT.Session
			}
			curBackend, _, _, _, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
			if refreshStaleLocked(curRT, curBackend) {
				snap := m.mcpSnapshotLocked(sessionID)
				m.mu.Unlock()
				return snap, err
			}
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			var snap MCPSessionSnapshot
			if err == nil {
				snap = m.foldMCPServersLocked(curRT.Session, servers, "", true, reqSeq).clone()
			} else {
				var existing []MCPServerStatus
				if prev := m.mcpRuntime[sessionID]; prev != nil && prev.BackendID == origBackendID {
					existing = prev.Servers
				}
				snap = m.foldMCPServersLocked(curRT.Session, existing, errStr, true, reqSeq).clone()
			}
			m.mu.Unlock()
			m.notify()
			return snap, err
		}
		m.mu.Lock()
		curRT := m.sessions[sessionID]
		var curSess *Session
		if curRT != nil {
			curSess = curRT.Session
		}
		curBackend, _, _, _, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
		if refreshStaleLocked(curRT, curBackend) {
			snap := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			if curRT == nil || curRT.Session == nil {
				return MCPSessionSnapshot{SessionID: sessionID, ACPCaps: acpCaps}, nil
			}
			return snap, nil
		}
		snap := m.foldMCPServersLocked(curRT.Session, nil, "", false, reqSeq).clone()
		m.mu.Unlock()
		m.notify()
		return snap, nil

	default:
		// OpenAI-compatible Direct API (or unknown): never fake Claude mcp_status.
		m.mu.Lock()
		curRT := m.sessions[sessionID]
		var curSess *Session
		if curRT != nil {
			curSess = curRT.Session
		}
		curBackend, _, _, _, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
		if refreshStaleLocked(curRT, curBackend) {
			snap := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			if curRT == nil || curRT.Session == nil {
				return MCPSessionSnapshot{SessionID: sessionID, BackendID: origBackendID, BackendKind: kind}, nil
			}
			return snap, nil
		}
		snap := m.foldMCPServersLocked(curRT.Session, []MCPServerStatus{builtinGodeServerStatus(MCPStatusConnected)}, "", false, reqSeq).clone()
		m.mu.Unlock()
		m.notify()
		return snap, nil
	}
}

// ReconnectMCP reconnects an MCP server on Claude (by serverName) or reloads
// all Codex MCP servers on Codex ACP (ONLY when serverName is empty).
// Passing a non-empty serverName on Codex ACP is refused with zero side effects.
func (m *Manager) ReconnectMCP(ctx context.Context, sessionID, serverName string) (MCPSessionSnapshot, string, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return MCPSessionSnapshot{}, "", errors.New("缺少会话 ID")
	}
	target := strings.TrimSpace(serverName)

	m.mu.RLock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.RUnlock()
		return MCPSessionSnapshot{SessionID: sessionID}, "", fmt.Errorf("未找到会话 %q", sessionID)
	}
	backendID := rt.Session.BackendID
	origCleanRoot := cleanPathForCompare(rt.Session.WorkspaceRoot)
	backend, kind, procID, _, _, _, _ := m.resolveMCPBackendInfoLocked(rt.Session)
	snapNow := m.mcpSnapshotLocked(sessionID)
	var targetSrv MCPServerStatus
	var foundSrv bool
	if target != "" {
		for _, srv := range snapNow.Servers {
			if srv.Name == target && !srv.Builtin {
				targetSrv = srv
				foundSrv = true
				break
			}
		}
		if !foundSrv {
			for _, srv := range snapNow.Servers {
				if srv.Name == target {
					targetSrv = srv
					foundSrv = true
					break
				}
			}
		}
		if !foundSrv {
			targetSrv = MCPServerStatus{Name: target}
		}
	}
	origTargetCfgRev := targetSrv.ConfigRev
	reqSeq := m.mcpRefreshSeq.Add(1)
	m.mu.RUnlock()

	if ok, reason := CheckMCPActionCapability(targetSrv, kind, "reconnect"); !ok {
		return snapNow, "", errors.New(reason)
	}

	switch typed := backend.(type) {
	case *ACPBackend:
		if target != "" {
			return snapNow, "", errors.New("Codex ACP 的 /mcp reconnect 不接收服务名，请使用无参 /mcp reconnect 重载全部 MCP")
		}
		if !typed.IsCodexAdapter() {
			return snapNow, "", errors.New("当前 ACP 适配器不支持原生 /mcp reconnect 重载")
		}
		respText, err := typed.ReloadMCP(ctx, sessionID)
		if err != nil {
			m.mu.Lock()
			errApplied := false
			if !m.mcpRefreshSeqStaleLocked(sessionID, backendID, reqSeq) {
				if curRT := m.sessions[sessionID]; curRT != nil && curRT.Session != nil && curRT.Session.BackendID == backendID {
					if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
						curSnap.LastError = sanitizeMCPOutput(err.Error())
						m.touchMCPSnapshotLocked(curSnap)
						errApplied = true
					}
				}
			}
			updated := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			if errApplied {
				m.notify()
			}
			return updated, "", err
		}
		shared := typed.sessionsSharingProc(procID)
		if !slices.Contains(shared, sessionID) {
			shared = append(shared, sessionID)
		}
		m.mu.Lock()
		for _, sid := range shared {
			sSnap := m.mcpRuntime[sid]
			if sSnap == nil || sSnap.BackendID != backendID {
				continue
			}
			// F4: If a config change invalidated sid AFTER this reload started, keep
			// NeedsReload intact rather than clearing it with an older reload response.
			if m.mcpRefreshSeqStaleLocked(sid, backendID, reqSeq) {
				continue
			}
			// Codex /mcp reconnect returns adapter text without structured tool discovery;
			// keep external servers honestly at configured-unknown rather than faking connected.
			for i := range sSnap.Servers {
				st := sSnap.Servers[i].Status
				if st == MCPStatusAuthorizedPendingReload || st == MCPStatusNeedsReload {
					sSnap.Servers[i].Status = MCPStatusConfiguredUnknown
				}
			}
			sSnap.LastError = ""
			m.touchMCPSnapshotLocked(sSnap)
		}
		updated := m.mcpSnapshotLocked(sessionID)
		m.mu.Unlock()
		m.notify()
		note := strings.TrimSpace(respText)
		if note == "" {
			note = "已向 Codex 发送 /mcp reconnect（运行态需后续工具调用确认）"
		}
		return updated, note, nil

	case *ClaudeCLIBackend:
		if target == "" {
			return snapNow, "", errors.New("请指定需要重连的 MCP 服务名")
		}
		if err := typed.ReconnectMCP(ctx, sessionID, target); err != nil {
			return snapNow, "", err
		}
		servers, afterProcID, qErr := typed.QueryMCPStatus(ctx, sessionID)
		m.mu.Lock()
		curRT := m.sessions[sessionID]
		var curSess *Session
		if curRT != nil {
			curSess = curRT.Session
		}
		curBackend, _, curProcID, curActive, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
		originValid := curRT != nil && curRT.Session != nil &&
			curRT.Session.BackendID == backendID &&
			curBackend == backend &&
			cleanPathForCompare(curRT.Session.WorkspaceRoot) == origCleanRoot &&
			curActive &&
			(procID == "" || curProcID == procID) &&
			(afterProcID == "" || procID == "" || afterProcID == procID)
		if !originValid {
			updated := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			return updated, "", errors.New("会话后端或进程已变更，重连结果已过期")
		}
		// F4: Reject folding stale QueryMCPStatus results if config/node revisions advanced mid-flight.
		configStale := m.mcpRefreshSeqStaleLocked(sessionID, backendID, reqSeq)
		if !configStale && foundSrv && origTargetCfgRev > 0 {
			if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
				var foundCur bool
				for _, cs := range curSnap.Servers {
					if cs.Name == target && !cs.Builtin && !cs.ReservedConflict {
						foundCur = true
						if cs.ConfigRev != origTargetCfgRev {
							configStale = true
						}
						break
					}
				}
				if !foundCur {
					configStale = true
				}
			}
		}
		if configStale {
			updated := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			return updated, "", fmt.Errorf("%w: 重连期间 MCP 配置已变更，查询结果已过期", ErrStaleMCPOpBinding)
		}
		if qErr != nil {
			if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
				curSnap.LastError = sanitizeMCPOutput(qErr.Error())
				m.touchMCPSnapshotLocked(curSnap)
			}
			updated := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			m.notify()
			return updated, "", fmt.Errorf("已发送重连请求，但查询 MCP 状态失败: %w", qErr)
		}
		updated := m.foldMCPServersLocked(curRT.Session, servers, "", false, reqSeq).clone()
		m.mu.Unlock()
		m.notify()

		for _, srv := range updated.Servers {
			if srv.Name == target && !srv.Builtin {
				if srv.Status == MCPStatusConnected {
					return updated, "已重新连接 MCP 服务 " + target, nil
				}
				if srv.ErrorDetail != "" {
					return updated, "", fmt.Errorf("MCP 服务 %s 重连后未恢复连接（当前状态：%s，详情：%s）", target, srv.Status, srv.ErrorDetail)
				}
				return updated, "", fmt.Errorf("MCP 服务 %s 重连后未恢复连接（当前状态：%s）", target, srv.Status)
			}
		}
		return updated, "", fmt.Errorf("重连后状态列表中未找到 MCP 服务 %s", target)

	default:
		return snapNow, "", errors.New("当前后端不支持 MCP 重连操作")
	}
}

// ToggleMCP enables or disables an external MCP server for the session's project.
// On Claude Code, the state change is broadcast to all Claude sessions sharing
// the same WorkspaceRoot (strictly isolating other projects). On Codex ACP,
// toggle-disable is rejected cleanly in M1 (deferred to M2 safe TOML writer).
func (m *Manager) ToggleMCP(ctx context.Context, sessionID, serverName string, enabled bool) (MCPSessionSnapshot, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return MCPSessionSnapshot{}, errors.New("缺少会话 ID")
	}
	target := strings.TrimSpace(serverName)

	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.Unlock()
		return MCPSessionSnapshot{SessionID: sessionID}, fmt.Errorf("未找到会话 %q", sessionID)
	}
	backendID := rt.Session.BackendID
	workspaceRoot := rt.Session.WorkspaceRoot
	backend, kind, origProcID, _, _, _, _ := m.resolveMCPBackendInfoLocked(rt.Session)
	snapNow := m.mcpSnapshotLocked(sessionID)
	targetSrv := MCPServerStatus{Name: target}
	for _, srv := range snapNow.Servers {
		if srv.Name == target {
			targetSrv = srv
			if !srv.Builtin {
				break
			}
		}
	}
	if ok, reason := CheckMCPActionCapability(targetSrv, kind, "toggle-disable"); !ok {
		m.mu.Unlock()
		return snapNow, errors.New(reason)
	}

	cb, ok := backend.(*ClaudeCLIBackend)
	if !ok || cb == nil {
		m.mu.Unlock()
		return snapNow, errors.New("当前后端不支持项目级停用/启用 MCP 服务")
	}

	// Before releasing m.mu for the mcp_toggle RPC, immediately mark the target
	// server locally as disabled (when disabling) so concurrent auth/reconnect
	// operations are blocked while the toggle RPC is in flight.
	var (
		preToggleMutated    bool
		preToggleRev        uint64
		origConfigSourceRev uint64
		toggleOpID          uint64
		prevState           MCPServerStatus
	)
	if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
		for i := range curSnap.Servers {
			srv := &curSnap.Servers[i]
			if srv.Name != target || srv.Builtin || srv.ReservedConflict {
				continue
			}
			if srv.configSourceRev == 0 {
				srv.configSourceRev = m.mcpCfgRev.Add(1)
			}
			origConfigSourceRev = srv.configSourceRev
			prevState = srv.clone()
			toggleOpID = m.mcpOpSeq.Add(1)
			srv.pendingToggleOpID = toggleOpID
			if !enabled {
				srv.DisabledInProject = true
				srv.projectPolicyDisabled = true
				srv.Status = MCPStatusDisabled
				srv.AuthOp = nil
				srv.ConfigRev = m.mcpCfgRev.Add(1)
				preToggleRev = srv.ConfigRev
				m.touchMCPSnapshotLocked(curSnap)
				preToggleMutated = true
			} else if srv.AuthOp != nil {
				srv.AuthOp = nil
				m.touchMCPSnapshotLocked(curSnap)
			}
			break
		}
	}
	expectedTargetRev := prevState.ConfigRev
	if preToggleMutated {
		expectedTargetRev = preToggleRev
	}
	reqSeq := m.mcpRefreshSeq.Add(1)
	m.mu.Unlock()
	if preToggleMutated {
		m.notify()
	}

	if err := cb.ToggleMCP(ctx, sessionID, target, enabled); err != nil {
		m.mu.Lock()
		rolledBack := false
		if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
			for i := range curSnap.Servers {
				srv := &curSnap.Servers[i]
				if srv.Name == target && !srv.Builtin && !srv.ReservedConflict && srv.pendingToggleOpID == toggleOpID {
					srv.pendingToggleOpID = 0
					if preToggleMutated && srv.ConfigRev == preToggleRev {
						// Restore visible state on RPC failure while keeping ConfigRev bumped
						// so any AuthOp invalidated during the attempted disable stays invalid.
						srv.DisabledInProject = prevState.DisabledInProject
						srv.entryDisabled = prevState.entryDisabled
						srv.projectPolicyDisabled = prevState.projectPolicyDisabled
						srv.Status = prevState.Status
						srv.ErrorKind = prevState.ErrorKind
						srv.ErrorDetail = prevState.ErrorDetail
						srv.MissingScopes = slices.Clone(prevState.MissingScopes)
						srv.Tools = slices.Clone(prevState.Tools)
						rolledBack = true
					}
					break
				}
			}
			if rolledBack {
				curSnap.LastError = sanitizeMCPOutput(err.Error())
				m.touchMCPSnapshotLocked(curSnap)
			}
		}
		updated := m.mcpSnapshotLocked(sessionID)
		m.mu.Unlock()
		if rolledBack {
			m.notify()
		}
		return updated, err
	}

	servers, afterProcID, qErr := cb.QueryMCPStatus(ctx, sessionID)
	cleanRoot := cleanPathForCompare(workspaceRoot)
	actionLbl := "停用"
	if enabled {
		actionLbl = "启用"
	}

	m.mu.Lock()
	curRT := m.sessions[sessionID]
	var curSess *Session
	if curRT != nil {
		curSess = curRT.Session
	}
	curBackend, _, curProcID, curActive, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
	originValid := curRT != nil && curRT.Session != nil &&
		curRT.Session.BackendID == backendID &&
		curBackend == backend &&
		cleanPathForCompare(curRT.Session.WorkspaceRoot) == cleanRoot &&
		curActive &&
		(origProcID == "" || curProcID == origProcID) &&
		(afterProcID == "" || origProcID == "" || afterProcID == origProcID)

	configStale := m.mcpRefreshSeqStaleLocked(sessionID, backendID, reqSeq)
	if !configStale && expectedTargetRev > 0 {
		if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
			var foundCur bool
			for _, cs := range curSnap.Servers {
				if cs.Name == target && !cs.Builtin && !cs.ReservedConflict {
					foundCur = true
					if cs.ConfigRev != expectedTargetRev {
						configStale = true
					}
					break
				}
			}
			if !foundCur {
				configStale = true
			}
		}
	}

	if !originValid || configStale {
		// H4 & I3: If origin is still valid and a newer RefreshMCPStatus on this exact live
		// process already confirmed our requested toggle (clearing pendingToggleOpID while
		// configSourceRev is UNCHANGED — proving ZERO config/node mutation occurred!),
		// finish the same-project sibling broadcast and return success instead of stranding
		// sibling sessions or showing a false error. Any config change bumps configSourceRev
		// so both disable AND enable reject stale confirmation and skip broadcast!
		if originValid && configStale {
			if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
				for _, cs := range curSnap.Servers {
					if cs.Name != target || cs.Builtin || cs.ReservedConflict {
						continue
					}
					actualDisabled := cs.DisabledInProject || cs.Status == MCPStatusDisabled
					sameConfigSource := origConfigSourceRev > 0 && cs.configSourceRev == origConfigSourceRev
					confirmedByNewerRefresh := cs.pendingToggleOpID == 0 && sameConfigSource &&
						((!enabled && actualDisabled && (expectedTargetRev == 0 || cs.ConfigRev == expectedTargetRev)) ||
							(enabled && !actualDisabled && cs.Status == MCPStatusConnected))
					if confirmedByNewerRefresh {
						for otherID, otherRT := range m.sessions {
							if otherID == sessionID || otherRT == nil || otherRT.Session == nil {
								continue
							}
							if otherRT.Session.BackendKind != BackendClaudeCLI && otherRT.Session.BackendID != backendID {
								continue
							}
							if cleanPathForCompare(otherRT.Session.WorkspaceRoot) != cleanRoot {
								continue
							}
							if otherSnap := m.mcpRuntime[otherID]; otherSnap != nil {
								m.applyProjectToggleLocked(otherSnap, target, enabled, false)
							}
						}
						updated := m.mcpSnapshotLocked(sessionID)
						m.mu.Unlock()
						m.notify()
						return updated, nil
					}
					break
				}
			}
		}

		// G4: Distinguish RPC-origin invalidation from superseded refreshes.
		// If a newer RefreshMCPStatus already confirmed the disabled state (clearing
		// pendingToggleOpID while keeping the same ConfigRev), NEVER roll back to
		// pre-toggle connected state or stale tools!
		rolledBack := false
		if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
			for i := range curSnap.Servers {
				srv := &curSnap.Servers[i]
				if srv.Name == target && !srv.Builtin && !srv.ReservedConflict && srv.pendingToggleOpID == toggleOpID {
					srv.pendingToggleOpID = 0
					if preToggleMutated && srv.ConfigRev == preToggleRev {
						if !originValid {
							srv.DisabledInProject = prevState.DisabledInProject
							srv.entryDisabled = prevState.entryDisabled
							srv.projectPolicyDisabled = prevState.projectPolicyDisabled
							srv.Status = prevState.Status
							srv.ErrorKind = prevState.ErrorKind
							srv.ErrorDetail = prevState.ErrorDetail
							srv.MissingScopes = slices.Clone(prevState.MissingScopes)
							srv.Tools = slices.Clone(prevState.Tools)
						} else {
							// Toggle RPC succeeded on a live proc, but an unrelated concurrent
							// refresh/incident invalidated this requery before confirmation.
							// Do NOT falsely claim old connected + tools; mark NeedsReload.
							srv.DisabledInProject = prevState.DisabledInProject
							srv.entryDisabled = prevState.entryDisabled
							srv.projectPolicyDisabled = prevState.projectPolicyDisabled
							srv.Status = MCPStatusNeedsReload
							srv.Tools = nil
						}
						rolledBack = true
					}
					break
				}
			}
			if rolledBack {
				m.touchMCPSnapshotLocked(curSnap)
			}
		}
		updated := m.mcpSnapshotLocked(sessionID)
		m.mu.Unlock()
		if rolledBack {
			m.notify()
		}
		if !originValid {
			return updated, fmt.Errorf("%w: 会话后端或进程已变更，MCP %s结果已过期", ErrStaleMCPOpBinding, actionLbl)
		}
		return updated, fmt.Errorf("%w: MCP 状态或配置在%s复查期间已更新，旧复查结果已忽略", ErrStaleMCPOpBinding, actionLbl)
	}

	if qErr != nil {
		if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
			for i := range curSnap.Servers {
				srv := &curSnap.Servers[i]
				if srv.Name == target && !srv.Builtin && !srv.ReservedConflict &&
					srv.pendingToggleOpID == toggleOpID {
					srv.pendingToggleOpID = 0
					if preToggleMutated && srv.ConfigRev == preToggleRev {
						// Do not claim confirmed disabled when post-toggle status query failed.
						srv.DisabledInProject = prevState.DisabledInProject
						srv.entryDisabled = prevState.entryDisabled
						srv.projectPolicyDisabled = prevState.projectPolicyDisabled
						srv.Status = MCPStatusNeedsReload
						srv.Tools = nil
					}
					break
				}
			}
			curSnap.LastError = sanitizeMCPOutput(qErr.Error())
			m.touchMCPSnapshotLocked(curSnap)
		}
		updated := m.mcpSnapshotLocked(sessionID)
		m.mu.Unlock()
		m.notify()
		return updated, fmt.Errorf("已发送 MCP %s 请求，但状态复查失败: %w", actionLbl, qErr)
	}

	// Verify the target server is present in authoritative mcp_status AND its
	// disabled state matches the requested toggle before broadcasting completion.
	var (
		foundTarget      bool
		reportedTarget   MCPServerStatus
		targetMatchesReq bool
	)
	for _, srv := range servers {
		if srv.Name == target && !srv.Builtin && !srv.ReservedConflict {
			foundTarget = true
			reportedTarget = srv
			actualDisabled := srv.DisabledInProject || srv.Status == MCPStatusDisabled
			targetMatchesReq = actualDisabled == !enabled
			break
		}
	}
	if !foundTarget || !targetMatchesReq {
		var mismatchMsg string
		if !foundTarget {
			mismatchMsg = fmt.Sprintf("已发送 MCP %s 请求，但状态复查未返回服务 %s（状态待确认）", actionLbl, target)
		} else {
			mismatchMsg = fmt.Sprintf("已发送 MCP %s 请求，但服务 %s 实际状态仍为 %s（状态待确认）", actionLbl, target, reportedTarget.Status)
		}
		m.foldMCPServersLocked(curRT.Session, servers, mismatchMsg, false, reqSeq)
		updated := m.mcpSnapshotLocked(sessionID)
		m.mu.Unlock()
		m.notify()
		return updated, errors.New(mismatchMsg)
	}

	// Verified: fold authoritative server list directly (for disable, preToggleRev
	// is preserved without a second ConfigRev bump; for enable, fold bumps once)
	// and broadcast to sibling Claude sessions in the exact same WorkspaceRoot.
	m.foldMCPServersLocked(curRT.Session, servers, "", false, reqSeq)
	for otherID, otherRT := range m.sessions {
		if otherID == sessionID || otherRT == nil || otherRT.Session == nil {
			continue
		}
		if otherRT.Session.BackendKind != BackendClaudeCLI && otherRT.Session.BackendID != backendID {
			continue
		}
		if cleanPathForCompare(otherRT.Session.WorkspaceRoot) != cleanRoot {
			continue
		}
		if otherSnap := m.mcpRuntime[otherID]; otherSnap != nil {
			m.applyProjectToggleLocked(otherSnap, target, enabled, false)
		}
	}
	updated := m.mcpSnapshotLocked(sessionID)
	m.mu.Unlock()
	m.notify()
	return updated, nil
}

func (m *Manager) applyProjectToggleLocked(snap *MCPSessionSnapshot, serverName string, enabled bool, isOrigin bool) {
	if snap == nil {
		return
	}
	for i := range snap.Servers {
		srv := &snap.Servers[i]
		if srv.Name != serverName || srv.Builtin || srv.ReservedConflict {
			continue
		}
		if !enabled {
			changed := !srv.DisabledInProject || srv.Status != MCPStatusDisabled || srv.AuthOp != nil
			srv.DisabledInProject = true
			srv.projectPolicyDisabled = true
			srv.pendingToggleOpID = 0
			srv.Status = MCPStatusDisabled
			srv.AuthOp = nil
			if changed {
				srv.ConfigRev = m.mcpCfgRev.Add(1)
			}
		} else {
			changed := srv.DisabledInProject || srv.Status == MCPStatusDisabled
			srv.DisabledInProject = false
			srv.entryDisabled = false
			srv.projectPolicyDisabled = false
			srv.pendingToggleOpID = 0
			if !isOrigin && srv.Status == MCPStatusDisabled {
				if snap.ActiveProc {
					srv.Status = MCPStatusNeedsReload
				} else {
					srv.Status = MCPStatusPending
				}
			} else if srv.Status == MCPStatusDisabled {
				srv.Status = MCPStatusPending
			}
			if changed {
				srv.ConfigRev = m.mcpCfgRev.Add(1)
			}
		}
		m.touchMCPSnapshotLocked(snap)
		break
	}
}

// BeginMCPAuth validates action capability, records an in-flight MCPOpBinding
// anchored to the current session/backend/proc/node/configRev, and returns the
// binding, direct CLI argv (`claude/codex mcp login <name>`), and workDir.
// CLI binary discovery (`exec.LookPath` / `os.Stat`) runs strictly outside m.mu.
func (m *Manager) BeginMCPAuth(sessionID, serverName string, viaTerminal bool) (MCPOpBinding, []string, string, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return MCPOpBinding{}, nil, "", errors.New("缺少会话 ID")
	}
	target := strings.TrimSpace(serverName)
	if target == "" {
		return MCPOpBinding{}, nil, "", errors.New("请指定需要授权的 MCP 服务名")
	}

	// Phase 1: read session/backend metadata and pre-validate under RLock.
	m.mu.RLock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到会话 %q", sessionID)
	}
	s := rt.Session
	backendID := s.BackendID
	backend, kind, _, _, _, _, _ := m.resolveMCPBackendInfoLocked(s)
	if backend == nil {
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到 AI 后端 %q", backendID)
	}
	snap := m.mcpRuntime[sessionID]
	if snap == nil || snap.BackendID != backendID {
		if ok, reason := CheckMCPActionCapability(MCPServerStatus{Name: target}, kind, "auth"); !ok {
			m.mu.RUnlock()
			return MCPOpBinding{}, nil, "", errors.New(reason)
		}
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到名为 %q 的 MCP 服务，请先刷新 MCP 状态", target)
	}
	srvIdx := -1
	for i := range snap.Servers {
		if snap.Servers[i].Name == target {
			srvIdx = i
			if !snap.Servers[i].Builtin {
				break
			}
		}
	}
	if srvIdx < 0 {
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到名为 %q 的 MCP 服务，请先刷新 MCP 状态", target)
	}
	srvSnapshot := snap.Servers[srvIdx]
	if ok, reason := CheckMCPActionCapability(srvSnapshot, kind, "auth"); !ok {
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", errors.New(reason)
	}
	var (
		isClaude        bool
		claudeCustomBin string
		isCodex         bool
		codexOverride   string
	)
	switch typed := backend.(type) {
	case *ClaudeCLIBackend:
		isClaude = true
		claudeCustomBin = typed.customBinaryPath()
	case *ACPBackend:
		if !typed.IsCodexAdapter() {
			m.mu.RUnlock()
			return MCPOpBinding{}, nil, "", errors.New("当前 ACP 适配器不支持 CLI MCP 登录")
		}
		isCodex = true
		codexOverride = m.mcpCodexBin
	default:
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", errors.New("当前后端不支持外部 MCP 授权")
	}
	m.mu.RUnlock()

	// Phase 2: resolve CLI binary path and construct argv OUTSIDE m.mu.
	var (
		argv []string
		err  error
	)
	if isClaude {
		bin := ResolveClaudeMCPBinary(claudeCustomBin)
		argv, err = ClaudeMCPLoginCommand(bin, srvSnapshot.Name)
	} else if isCodex {
		bin := strings.TrimSpace(codexOverride)
		if bin == "" {
			bin = ResolveCodexMCPBinary()
		}
		argv, err = CodexMCPLoginCommand(bin, srvSnapshot.Name)
	}
	if err != nil {
		return MCPOpBinding{}, nil, "", err
	}

	// Phase 3: re-validate under m.mu.Lock() and anchor MCPOpBinding atomically.
	m.mu.Lock()
	rt2 := m.sessions[sessionID]
	if rt2 == nil || rt2.Session == nil {
		m.mu.Unlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到会话 %q", sessionID)
	}
	s2 := rt2.Session
	backend2, kind2, procID, _, _, _, _ := m.resolveMCPBackendInfoLocked(s2)
	if backend2 == nil || backend2 != backend || s2.BackendID != backendID {
		m.mu.Unlock()
		return MCPOpBinding{}, nil, "", errors.New("会话后端已变更，请重新发起 MCP 授权")
	}
	snap2 := m.mcpRuntime[sessionID]
	if snap2 == nil || snap2.BackendID != s2.BackendID {
		m.mu.Unlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到名为 %q 的 MCP 服务，请先刷新 MCP 状态", target)
	}
	srvIdx2 := -1
	for i := range snap2.Servers {
		if snap2.Servers[i].Name == target {
			srvIdx2 = i
			if !snap2.Servers[i].Builtin {
				break
			}
		}
	}
	if srvIdx2 < 0 {
		m.mu.Unlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到名为 %q 的 MCP 服务，请先刷新 MCP 状态", target)
	}
	srv := &snap2.Servers[srvIdx2]
	if ok, reason := CheckMCPActionCapability(*srv, kind2, "auth"); !ok {
		m.mu.Unlock()
		return MCPOpBinding{}, nil, "", errors.New(reason)
	}

	if srv.ConfigRev == 0 {
		srv.ConfigRev = m.mcpCfgRev.Add(1)
	}
	binding := MCPOpBinding{
		OpSeq:          m.mcpOpSeq.Add(1),
		BackendID:      s2.BackendID,
		BackendKind:    kind2,
		SessionID:      sessionID,
		ProcInstanceID: procID,
		NodeKey:        mcpNodeKey(s2.BackendID, *srv, s2.WorkspaceRoot),
		ConfigRev:      srv.ConfigRev,
		Stage:          "browser",
		ViaTerminal:    viaTerminal,
		StartedAt:      time.Now(),
	}
	srv.AuthOp = binding.clone()
	m.touchMCPSnapshotLocked(snap2)
	workDir := s2.WorkspaceRoot
	m.mu.Unlock()

	m.notify()
	return binding, argv, workDir, nil
}

func (m *Manager) validateMCPBindingLocked(binding MCPOpBinding) (*Session, *MCPSessionSnapshot, int, Backend, string, string) {
	if binding.OpSeq == 0 || strings.TrimSpace(binding.SessionID) == "" {
		return nil, nil, -1, nil, "", "无效的 MCP 操作绑定"
	}
	rt := m.sessions[binding.SessionID]
	if rt == nil || rt.Session == nil {
		return nil, nil, -1, nil, "", "会话已删除，忽略过期授权回调"
	}
	s := rt.Session
	backend, kind, liveProcID, _, _, _, _ := m.resolveMCPBackendInfoLocked(s)
	if s.BackendID != binding.BackendID || (kind != "" && kind != binding.BackendKind) {
		return nil, nil, -1, nil, "", "会话后端已切换，忽略过期授权回调"
	}
	if backend == nil {
		return nil, nil, -1, nil, "", "目标后端已移除，忽略过期授权回调"
	}
	if liveProcID != binding.ProcInstanceID {
		return nil, nil, -1, nil, "", "后台 CLI 进程实例已变更，忽略过期授权回调"
	}
	snap := m.mcpRuntime[binding.SessionID]
	if snap == nil || snap.BackendID != binding.BackendID {
		return nil, nil, -1, nil, "", "MCP 运行时快照已失效，忽略过期授权回调"
	}
	for i := range snap.Servers {
		srv := snap.Servers[i]
		keyMatch := mcpNodeKey(binding.BackendID, srv, s.WorkspaceRoot) == binding.NodeKey
		enrichedMatch := srv.AuthOp != nil && srv.AuthOp.OpSeq == binding.OpSeq && srv.AuthOp.NodeKey == binding.NodeKey
		if !keyMatch && !enrichedMatch {
			continue
		}
		if srv.Builtin || srv.ReservedConflict {
			return nil, nil, -1, nil, "", "目标 MCP 节点受保护，忽略过期授权回调"
		}
		if srv.DisabledInProject || srv.Status == MCPStatusDisabled {
			return nil, nil, -1, nil, "", "目标 MCP 服务已停用，忽略过期授权回调"
		}
		if srv.ConfigRev != binding.ConfigRev {
			return nil, nil, -1, nil, "", "目标 MCP 配置版本已变更，忽略过期授权回调"
		}
		if srv.AuthOp == nil || srv.AuthOp.OpSeq != binding.OpSeq {
			return nil, nil, -1, nil, "", "授权操作已取消或被新操作替代，忽略过期回调"
		}
		return s, snap, i, backend, liveProcID, ""
	}
	return nil, nil, -1, nil, "", "目标 MCP 服务已移除，忽略过期授权回调"
}

// CompleteMCPAuth finishes an in-flight MCP login flow bound to binding.
// It validates binding before Step 1 and AGAIN after Step 2 (Claude live reconnect
// + status re-query) so stale callbacks after backend switch, disable, removal &
// re-add, session delete, or proc restart are always discarded cleanly.
func (m *Manager) CompleteMCPAuth(ctx context.Context, binding MCPOpBinding, exitCode int, cliErr error) (MCPSessionSnapshot, string, error) {
	return m.CompleteMCPAuthWithOutput(ctx, binding, exitCode, "", cliErr)
}

// CompleteMCPAuthWithOutput finishes an in-flight MCP login flow bound to binding,
// using sanitized CLI output to recognize claude.ai cloud connectors whose CLI exits 0
// immediately after opening the browser and auto-polling ReconnectMCP until browser
// authorization completes (no second click required).
func (m *Manager) CompleteMCPAuthWithOutput(ctx context.Context, binding MCPOpBinding, exitCode int, cliOutput string, cliErr error) (MCPSessionSnapshot, string, error) {
	if m == nil {
		return MCPSessionSnapshot{}, "", errors.New("AI 管理器未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	_, snap, srvIdx, backend, liveProcID, staleReason := m.validateMCPBindingLocked(binding)
	if staleReason != "" {
		cur := m.mcpSnapshotLocked(binding.SessionID)
		m.mu.Unlock()
		return cur, staleReason, fmt.Errorf("%w: %s", ErrStaleMCPOpBinding, staleReason)
	}

	srv := &snap.Servers[srvIdx]
	serverName := srv.Name

	if cliErr != nil || exitCode != 0 {
		srv.AuthOp = nil
		var note string
		var retErr error
		if errors.Is(cliErr, context.Canceled) {
			note = "已取消 MCP 授权"
			retErr = cliErr
		} else {
			srv.Status = MCPStatusAuthFailed
			if srv.ErrorKind == "" {
				srv.ErrorKind = MCPErrorOAuthExpired
			}
			detail := sanitizeMCPOutput(cliOutput)
			switch {
			case detail != "":
				srv.ErrorDetail = detail
				if exitCode > 0 {
					retErr = fmt.Errorf("MCP 登录失败 (exit %d): %s", exitCode, detail)
				} else {
					retErr = errors.New(detail)
				}
			case cliErr != nil:
				srv.ErrorDetail = sanitizeMCPOutput(cliErr.Error())
				retErr = cliErr
			default:
				srv.ErrorDetail = fmt.Sprintf("MCP 登录命令退出码 %d", exitCode)
				retErr = errors.New(srv.ErrorDetail)
			}
			srv.IncidentSeq = m.mcpIncidentSeq.Add(1)
			note = "MCP 授权失败：" + srv.ErrorDetail
		}
		m.touchMCPSnapshotLocked(snap)
		out := snap.clone()
		m.mu.Unlock()
		m.notify()
		return out, note, retErr
	}

	deferredCloudAuth := binding.BackendKind == BackendClaudeCLI && IsDeferredClaudeAIConnectorAuth(serverName, cliOutput)

	// Exit code 0 & nil cliErr:
	// Codex or Claude without an active subprocess -> mark authorized-pending-reload.
	if binding.BackendKind == BackendACP || liveProcID == "" {
		srv.AuthOp = nil
		srv.Status = MCPStatusAuthorizedPendingReload
		srv.ErrorKind = ""
		srv.ErrorDetail = ""
		srv.MissingScopes = nil
		m.touchMCPSnapshotLocked(snap)
		out := snap.clone()
		m.mu.Unlock()
		m.notify()
		if binding.BackendKind == BackendACP {
			return out, "已完成 Codex MCP 授权，请重载 Codex MCP 以生效", nil
		}
		if deferredCloudAuth {
			return out, "已在浏览器打开 claude.ai 授权页，完成授权后将在下次会话连接时生效", nil
		}
		return out, "已完成 Claude MCP 授权（当前无活跃会话进程，将在下次连接时加载）", nil
	}

	// Claude WITH active subprocess -> Step 2: verify via live ReconnectMCP + QueryMCPStatus.
	cb, ok := backend.(*ClaudeCLIBackend)
	if !ok || cb == nil {
		srv.AuthOp = nil
		srv.Status = MCPStatusAuthorizedPendingReload
		m.touchMCPSnapshotLocked(snap)
		out := snap.clone()
		m.mu.Unlock()
		m.notify()
		return out, "已完成 MCP 授权（待重载）", nil
	}
	srv.AuthOp.Stage = "verifying"
	step2TargetIncidentSeq := srv.IncidentSeq
	m.touchMCPSnapshotLocked(snap)
	step2InitialReqSeq := m.mcpRefreshSeq.Add(1)
	pollInterval := m.mcpDeferredPollInterval
	if pollInterval <= 0 {
		pollInterval = 2500 * time.Millisecond
	}
	pollTimeout := m.mcpDeferredPollTimeout
	if pollTimeout <= 0 {
		pollTimeout = 120 * time.Second
	}
	m.mu.Unlock()
	m.notify()

	recErr := cb.ReconnectMCP(ctx, binding.SessionID, serverName)

	// For claude.ai cloud connectors (`claude.ai Gendo`, `claude.ai Zoom for Claude`, etc.),
	// `claude mcp login` only opens the browser and exits 0 immediately before the user clicks
	// Allow. When the immediate ReconnectMCP returns `needs-auth`, keep AuthOp in stage
	// "awaiting_browser" and poll gently until browser authorization lands (no 2nd click needed!).
	deferredPollTimedOut := false
	if recErr != nil && isNeedsAuthReconnectErr(recErr) && deferredCloudAuth {
		m.mu.Lock()
		_, pSnap, pIdx, _, _, pStale := m.validateMCPBindingLocked(binding)
		canPoll := pStale == "" && pSnap.Servers[pIdx].IncidentSeq == step2TargetIncidentSeq
		if canPoll && pSnap.Servers[pIdx].AuthOp != nil {
			pSnap.Servers[pIdx].AuthOp.Stage = "awaiting_browser"
			m.touchMCPSnapshotLocked(pSnap)
		}
		m.mu.Unlock()
		if canPoll {
			m.notify()
			deadline := time.Now().Add(pollTimeout)
			for {
				wait := pollInterval
				if rem := time.Until(deadline); rem <= 0 {
					deferredPollTimedOut = true
					break
				} else if rem < wait {
					wait = rem
				}
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					m.mu.Lock()
					_, cSnap, cIdx, _, _, cStale := m.validateMCPBindingLocked(binding)
					if cStale == "" {
						cSnap.Servers[cIdx].AuthOp = nil
						m.touchMCPSnapshotLocked(cSnap)
					}
					cur := m.mcpSnapshotLocked(binding.SessionID)
					m.mu.Unlock()
					if cStale == "" {
						m.notify()
					}
					return cur, "已取消 MCP 授权", ctx.Err()
				case <-timer.C:
				}

				m.mu.Lock()
				_, pSnap2, pIdx2, _, _, pStale2 := m.validateMCPBindingLocked(binding)
				if pStale2 != "" {
					cur := m.mcpSnapshotLocked(binding.SessionID)
					m.mu.Unlock()
					return cur, pStale2, fmt.Errorf("%w: %s", ErrStaleMCPOpBinding, pStale2)
				}
				if pSnap2.Servers[pIdx2].IncidentSeq != step2TargetIncidentSeq {
					m.mu.Unlock()
					break
				}
				m.mu.Unlock()

				recErr = cb.ReconnectMCP(ctx, binding.SessionID, serverName)
				if recErr == nil {
					m.mu.Lock()
					if _, vSnap, vIdx, _, _, vStale := m.validateMCPBindingLocked(binding); vStale == "" && vSnap.Servers[vIdx].AuthOp != nil {
						vSnap.Servers[vIdx].AuthOp.Stage = "verifying"
						m.touchMCPSnapshotLocked(vSnap)
					}
					m.mu.Unlock()
					m.notify()
					break
				}
				if !isNeedsAuthReconnectErr(recErr) {
					break
				}
			}
		}
	}

	var (
		servers     []MCPServerStatus
		afterProcID string
		qErr        error
	)
	if recErr == nil {
		servers, afterProcID, qErr = cb.QueryMCPStatus(ctx, binding.SessionID)
	}

	// Step 2 re-validation: discard EVERYTHING if session/backend/proc/node/cfgRev changed mid-flight.
	m.mu.Lock()
	sess2, snap2, srvIdx2, _, _, staleReason2 := m.validateMCPBindingLocked(binding)
	if staleReason2 != "" || (afterProcID != "" && afterProcID != binding.ProcInstanceID) {
		if staleReason2 == "" {
			staleReason2 = "后台 CLI 进程在复查阶段已变更，忽略过期授权回调"
		}
		cur := m.mcpSnapshotLocked(binding.SessionID)
		m.mu.Unlock()
		return cur, staleReason2, fmt.Errorf("%w: %s", ErrStaleMCPOpBinding, staleReason2)
	}

	// G5, H5 & I4: Track whether target server A received a newer incident during Step 2
	// (either during ReconnectMCP/query #1 OR during re-query #2). If recErr==nil && qErr==nil
	// after query #1 and A mutated, run one fresh re-query while preserving step2InitialReqSeq.
	// ALWAYS protect a newer target incident BEFORE handling recErr or qErr so a query error
	// NEVER overwrites a freshly recorded 403/OAuth status back to NeedsReload/AuthFailed!
	requeried := false
	targetMutated := snap2.Servers[srvIdx2].IncidentSeq != step2TargetIncidentSeq
	if recErr == nil && qErr == nil && targetMutated {
		beforeRequeryIncidentSeq := snap2.Servers[srvIdx2].IncidentSeq
		requeried = true
		m.mu.Unlock()
		servers, afterProcID, qErr = cb.QueryMCPStatus(ctx, binding.SessionID)
		m.mu.Lock()
		sess2, snap2, srvIdx2, _, _, staleReason2 = m.validateMCPBindingLocked(binding)
		if staleReason2 != "" || (afterProcID != "" && afterProcID != binding.ProcInstanceID) {
			if staleReason2 == "" {
				staleReason2 = "后台 CLI 进程在复查阶段已变更，忽略过期授权回调"
			}
			cur := m.mcpSnapshotLocked(binding.SessionID)
			m.mu.Unlock()
			return cur, staleReason2, fmt.Errorf("%w: %s", ErrStaleMCPOpBinding, staleReason2)
		}
		if qErr != nil {
			// I4: Re-query #2 failed; keep targetMutated=true because incident(s) since
			// step2TargetIncidentSeq (including one from Query #1) were never superseded
			// by a successful fresh query!
			targetMutated = snap2.Servers[srvIdx2].IncidentSeq != step2TargetIncidentSeq
		} else {
			targetMutated = snap2.Servers[srvIdx2].IncidentSeq != beforeRequeryIncidentSeq
		}
	}

	srv2 := &snap2.Servers[srvIdx2]
	srv2.AuthOp = nil

	if targetMutated {
		// H5 & I4: Target A received a newer incident while Step 2 (or its re-query) was
		// in flight. Preserve A's exact newer Status/ErrorKind/MissingScopes/IncidentSeq
		// and all siblings untouched (even when recErr or qErr is non-nil!).
		diagErr := qErr
		if diagErr == nil {
			diagErr = recErr
		}
		if diagErr != nil {
			snap2.LastError = sanitizeMCPOutput(diagErr.Error())
		}
		m.touchMCPSnapshotLocked(snap2)
		out := snap2.clone()
		curStatus := srv2.Status
		curDetail := srv2.ErrorDetail
		m.mu.Unlock()
		m.notify()
		msg := fmt.Sprintf("CLI 授权已完成，但复查期间服务 %s 出现新的异常（当前状态：%s），连接尚未确认", serverName, curStatus)
		if curDetail != "" {
			msg += "（" + curDetail + "）"
		}
		if diagErr != nil {
			msg += "；复查错误：" + sanitizeMCPOutput(diagErr.Error())
			return out, msg, fmt.Errorf("%s: %w", msg, diagErr)
		}
		return out, msg, errors.New(msg)
	}

	if deferredPollTimedOut && recErr != nil && isNeedsAuthReconnectErr(recErr) {
		srv2.Status = MCPStatusNeedsAuth
		srv2.ErrorDetail = ""
		m.touchMCPSnapshotLocked(snap2)
		note := fmt.Sprintf("已在浏览器打开 %s 的 claude.ai 授权页，暂未检测到授权完成；在网页点完授权后点击重连即可", serverName)
		out := snap2.clone()
		m.mu.Unlock()
		m.notify()
		return out, note, ErrMCPAuthAwaitingBrowser
	}

	if recErr != nil {
		detail := sanitizeMCPOutput(recErr.Error())
		srv2.Status = MCPStatusAuthFailed
		srv2.ErrorDetail = detail
		srv2.IncidentSeq = m.mcpIncidentSeq.Add(1)
		m.touchMCPSnapshotLocked(snap2)
		note := "CLI 授权已完成，但会话重连验证失败：" + detail
		out := snap2.clone()
		m.mu.Unlock()
		m.notify()
		return out, note, recErr
	}

	if qErr != nil {
		lastErr := sanitizeMCPOutput(qErr.Error())
		srv2.Status = MCPStatusNeedsReload
		snap2.LastError = lastErr
		m.touchMCPSnapshotLocked(snap2)
		note := "CLI 授权与重连请求已发送，但状态复查失败：" + lastErr
		out := snap2.clone()
		m.mu.Unlock()
		m.notify()
		return out, note, qErr
	}

	var out MCPSessionSnapshot
	if (requeried || m.mcpRefreshSeqStaleLocked(binding.SessionID, binding.BackendID, step2InitialReqSeq)) && snap2 != nil {
		// G5 & H5: Another event updated the session (or triggered a target re-query) while
		// Step 2 was in flight. Merge ONLY target server A's refreshed status into the latest
		// snapshot so every sibling's status, tools, IncidentSeq, AuthOp, and removals remain
		// strictly untouched!
		foundTarget := false
		for _, inc := range servers {
			if inc.Builtin || inc.ReservedConflict || strings.TrimSpace(inc.Name) != serverName {
				continue
			}
			foundTarget = true
			merged := inc.clone()
			merged.Name = serverName
			if merged.Scope == "" {
				merged.Scope = srv2.Scope
			}
			if merged.Transport == "" {
				merged.Transport = srv2.Transport
			}
			if merged.ConfigPath == "" {
				merged.ConfigPath = srv2.ConfigPath
			}
			if merged.ProjectRoot == "" {
				merged.ProjectRoot = srv2.ProjectRoot
			}
			if merged.AuthMode == "" {
				merged.AuthMode = srv2.AuthMode
			}
			merged.ConfigRev = srv2.ConfigRev
			merged.configSourceRev = srv2.configSourceRev
			merged.AuthOp = nil
			merged.pendingToggleOpID = 0
			merged.IncidentSeq = srv2.IncidentSeq
			if isMCPErrorStatus(merged.Status) && (srv2.Status != merged.Status || srv2.ErrorKind != merged.ErrorKind || merged.IncidentSeq == 0) {
				merged.IncidentSeq = m.mcpIncidentSeq.Add(1)
			}
			snap2.Servers[srvIdx2] = merged
			break
		}
		if !foundTarget {
			srv2.Status = MCPStatusNeedsReload
			srv2.Tools = nil
			srv2.pendingToggleOpID = 0
		}
		m.touchMCPSnapshotLocked(snap2)
		out = snap2.clone()
	} else {
		updatedSnap := m.foldMCPServersLocked(sess2, servers, "", false, step2InitialReqSeq)
		out = updatedSnap.clone()
	}
	m.mu.Unlock()
	m.notify()
	for _, sItem := range out.Servers {
		if sItem.Name == serverName && !sItem.Builtin {
			if sItem.Status == MCPStatusConnected {
				return out, "已完成授权并重新连接 " + serverName, nil
			}
			msg := fmt.Sprintf("CLI 授权已完成，但当前会话未确认恢复连接：服务 %s 当前状态为 %s", serverName, sItem.Status)
			if sItem.ErrorDetail != "" {
				msg += "（" + sItem.ErrorDetail + "）"
			}
			return out, msg, errors.New(msg)
		}
	}
	msg := fmt.Sprintf("CLI 授权已完成，但当前会话未确认恢复连接：状态列表中未找到服务 %s", serverName)
	return out, msg, errors.New(msg)
}

// CancelMCPAuth clears an in-flight auth operation ONLY if the current AuthOp
// still matches binding.OpSeq, ensuring a late cancel never clears a newer op.
func (m *Manager) CancelMCPAuth(binding MCPOpBinding) {
	if m == nil || binding.OpSeq == 0 || strings.TrimSpace(binding.SessionID) == "" {
		return
	}
	changed := false
	m.mu.Lock()
	if snap := m.mcpRuntime[binding.SessionID]; snap != nil {
		for i := range snap.Servers {
			if snap.Servers[i].AuthOp != nil && snap.Servers[i].AuthOp.OpSeq == binding.OpSeq {
				snap.Servers[i].AuthOp = nil
				m.touchMCPSnapshotLocked(snap)
				changed = true
				break
			}
		}
	}
	m.mu.Unlock()
	if changed {
		m.notify()
	}
}

// RecordMCPAuthIncident records a new runtime MCP auth/permission error on
// sessionID, bumping IncidentSeq so new incidents are never swallowed by prior
// UI card dismissals.
func (m *Manager) RecordMCPAuthIncident(sessionID, serverName, errorKind, detail string, missingScopes []string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	changed := false
	m.mu.Lock()
	if rt := m.sessions[sessionID]; rt != nil && rt.Session != nil {
		changed = m.recordMCPAuthIncidentLocked(rt.Session, serverName, errorKind, detail, missingScopes)
	}
	m.mu.Unlock()
	if changed {
		m.notify()
	}
}

// NotifyMCPConfigFilesChanged notifies the AI Manager that external MCP config
// files for the given clients (or all clients when empty) were mutated on disk.
// Prefer NotifyMCPConfigNodesChanged when exact mutated server names are known
// so untouched sibling nodes keep their in-flight AuthOp intact.
func (m *Manager) NotifyMCPConfigFilesChanged(clientIDs ...string) {
	if m == nil {
		return
	}
	if len(clientIDs) == 0 {
		m.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{{}})
		return
	}
	changes := make([]MCPConfigNodeChange, 0, len(clientIDs))
	for _, cid := range clientIDs {
		if c := strings.TrimSpace(cid); c != "" {
			changes = append(changes, MCPConfigNodeChange{ClientID: c})
		}
	}
	if len(changes) == 0 {
		return
	}
	m.NotifyMCPConfigNodesChanged(changes)
}

func mcpScopePrecedence(scope string) int {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "user":
		return 1
	case "project":
		return 2
	case "local":
		return 3
	default:
		return 0
	}
}

func mcpChangeProjectRoot(ch MCPConfigNodeChange) string {
	if p := strings.TrimSpace(ch.ProjectRoot); p != "" {
		return cleanPathForCompare(p)
	}
	chPath := strings.TrimSpace(ch.ConfigPath)
	if chPath == "" {
		return ""
	}
	if strings.EqualFold(filepath.Base(chPath), ".mcp.json") {
		return cleanPathForCompare(filepath.Dir(chPath))
	}
	if strings.EqualFold(strings.TrimSpace(ch.Scope), "project") {
		dir := filepath.Dir(chPath)
		base := strings.ToLower(filepath.Base(dir))
		if base == ".cursor" || base == ".codex" || base == ".claude" {
			return cleanPathForCompare(filepath.Dir(dir))
		}
		return cleanPathForCompare(dir)
	}
	return ""
}

func claudeDiskConfigExists(homeDir, projectRoot string) bool {
	if strings.TrimSpace(homeDir) != "" {
		if _, err := os.Stat(filepath.Join(homeDir, ".claude.json")); err == nil {
			return true
		}
	}
	if strings.TrimSpace(projectRoot) != "" {
		if _, err := os.Stat(filepath.Join(projectRoot, ".mcp.json")); err == nil {
			return true
		}
	}
	return false
}

// NotifyMCPConfigNodesChanged applies node-granular, effective-source-aware
// invalidation to cached MCP runtime snapshots (and pre-snapshot session floors)
// after config edits, deletions, or rollbacks, and drops unused pre-warmed ACP
// procs for affected clients (P0-7, R6, R7, F4, F5).
//   - Lower-precedence user-level edits shadowed by an active project/local override
//     are ignored; matching-scope changes, higher-precedence additions/removals, and
//     unknown-source nodes ALWAYS bump ConfigRev, clear Tools, invalidate AuthOp,
//     and advance LastRefreshSeq + session invalidation floor so stale in-flight
//     refreshes (including a session's first refresh) cannot backfill.
//   - When a higher-precedence Claude config entry is deleted (Deleted=true),
//     the effective on-disk fallback source (e.g. user scope) is re-resolved without
//     falsely claiming the running process already loaded it (Status stays NeedsReload);
//     if real disk configs confirm no fallback exists and no active proc holds it, the
//     deleted server is removed cleanly; if disk cannot confirm, stale scope precedence
//     is cleared so subsequent user-level edits are never shadowed.
//   - DisabledInProject and untouched sibling nodes' AuthOp are strictly preserved.
func (m *Manager) NotifyMCPConfigNodesChanged(changes []MCPConfigNodeChange) {
	if m == nil || len(changes) == 0 {
		return
	}
	matchesClient := func(clientID, backendID string, kind BackendKind) bool {
		c := strings.ToLower(strings.TrimSpace(clientID))
		if c == "" {
			return true
		}
		if kind == BackendClaudeCLI {
			return c == "claude" || c == "claude_cli"
		}
		if kind == BackendACP {
			low := strings.ToLower(backendID)
			switch c {
			case "codex", "codex-acp", "acp:codex-acp":
				return strings.Contains(low, "codex")
			case "cursor", "cursor-agent":
				return strings.Contains(low, "cursor")
			case "antigravity", "agy":
				return strings.Contains(low, "antigravity") || strings.Contains(low, "agy")
			default:
				return strings.Contains(low, c)
			}
		}
		return false
	}

	// Phase 0 (F5, G1, G6, H6): For deleted or rollback-restored Claude entries, collect
	// scan roots and home override under a SINGLE non-reentrant RLock (never calling
	// m.mcpHomePath() inside m.mu.RLock!), then resolve effective homeDir and perform
	// static disk reads strictly OUTSIDE m.mu.
	type staticRootScan struct {
		confirmed     bool
		hasClaudeJSON bool
		byName        map[string]MCPServerStatus
	}
	hasReverifyClaude := false
	for _, ch := range changes {
		if (ch.Deleted || ch.ReverifySource) && matchesClient(ch.ClientID, "claude_cli", BackendClaudeCLI) {
			hasReverifyClaude = true
			break
		}
	}
	staticByRoot := map[string]staticRootScan{}
	if hasReverifyClaude {
		rootsToScan := map[string]string{} // cleanRoot -> rawRoot
		m.mu.RLock()
		if m.mcpNotifyPhase0Hook != nil {
			m.mcpNotifyPhase0Hook()
		}
		homeOverride := m.mcpHomeDir
		for sid, snap := range m.mcpRuntime {
			if snap == nil || snap.BackendKind != BackendClaudeCLI {
				continue
			}
			rawRoot := ""
			if rt := m.sessions[sid]; rt != nil && rt.Session != nil {
				rawRoot = rt.Session.WorkspaceRoot
			}
			cleanRoot := cleanPathForCompare(rawRoot)
			for _, ch := range changes {
				if (!ch.Deleted && !ch.ReverifySource) || !matchesClient(ch.ClientID, snap.BackendID, snap.BackendKind) {
					continue
				}
				if chRoot := mcpChangeProjectRoot(ch); chRoot != "" && cleanRoot != "" && chRoot != cleanRoot {
					continue
				}
				rootsToScan[cleanRoot] = rawRoot
				break
			}
		}
		m.mu.RUnlock()

		// G6 & H6: Resolve effective homeDir ONCE outside the lock so claudeDiskConfigExists
		// and readStaticClaudeMCPServersWithMeta agree even when m.mcpHomeDir == "".
		// Two-pass precedence when m.mcpHomeDir is empty: explicit ch.HomeDir first,
		// then parent directory of any .claude.json config path, then os.UserHomeDir().
		if strings.TrimSpace(homeOverride) == "" {
			for _, ch := range changes {
				if h := strings.TrimSpace(ch.HomeDir); h != "" {
					homeOverride = h
					break
				}
			}
		}
		if strings.TrimSpace(homeOverride) == "" {
			for _, ch := range changes {
				if strings.EqualFold(filepath.Base(strings.TrimSpace(ch.ConfigPath)), ".claude.json") {
					homeOverride = filepath.Dir(strings.TrimSpace(ch.ConfigPath))
					break
				}
			}
		}
		effHome := resolveEffectiveMCPHomeDir(homeOverride)
		for cleanRoot, rawRoot := range rootsToScan {
			if !claudeDiskConfigExists(effHome, rawRoot) {
				continue
			}
			diskServers, hasClaudeJSON, err := readStaticClaudeMCPServersWithMeta(effHome, rawRoot)
			if err != nil {
				continue
			}
			byName := make(map[string]MCPServerStatus, len(diskServers))
			for _, ds := range diskServers {
				if ds.Builtin || ds.ReservedConflict {
					continue
				}
				byName[ds.Name] = ds
			}
			staticByRoot[cleanRoot] = staticRootScan{
				confirmed:     true,
				hasClaudeJSON: hasClaudeJSON,
				byName:        byName,
			}
		}
	}

	var dropWarm []*ACPBackend
	changed := false

	m.mu.Lock()
	for id, b := range m.backends {
		acp, ok := b.(*ACPBackend)
		if !ok {
			continue
		}
		for _, ch := range changes {
			if matchesClient(ch.ClientID, id, BackendACP) {
				dropWarm = append(dropWarm, acp)
				break
			}
		}
	}

	// F4: Also advance per-session invalidation floor for sessions that do NOT yet
	// have an initial MCPSessionSnapshot so an in-flight first refresh cannot backfill.
	for sid, rt := range m.sessions {
		if rt == nil || rt.Session == nil {
			continue
		}
		if m.mcpRuntime[sid] != nil {
			continue
		}
		_, kind, _, _, _, _, _ := m.resolveMCPBackendInfoLocked(rt.Session)
		sessCleanRoot := cleanPathForCompare(rt.Session.WorkspaceRoot)
		for _, ch := range changes {
			if !matchesClient(ch.ClientID, rt.Session.BackendID, kind) {
				continue
			}
			if chCleanRoot := mcpChangeProjectRoot(ch); chCleanRoot != "" && sessCleanRoot != "" && chCleanRoot != sessCleanRoot {
				continue
			}
			m.advanceMCPSessionInvalidSeqLocked(sid)
			break
		}
	}

	for sid, snap := range m.mcpRuntime {
		if snap == nil {
			continue
		}
		sessCleanRoot := ""
		if rt := m.sessions[sid]; rt != nil && rt.Session != nil {
			sessCleanRoot = cleanPathForCompare(rt.Session.WorkspaceRoot)
		}
		snapModified := false
		hasUnshadowedClientChange := false

		// Track highest-precedence existing external server by name so we know whether
		// a client-matching change targeting a new/unseen server should invalidate stale refreshes.
		existingPrecByName := make(map[string]int, len(snap.Servers))
		for _, srv := range snap.Servers {
			if srv.Builtin || srv.ReservedConflict {
				continue
			}
			p := mcpScopePrecedence(srv.Scope)
			if cur, exists := existingPrecByName[srv.Name]; !exists || p > cur {
				existingPrecByName[srv.Name] = p
			}
		}
		for _, ch := range changes {
			if !matchesClient(ch.ClientID, snap.BackendID, snap.BackendKind) {
				continue
			}
			if chCleanRoot := mcpChangeProjectRoot(ch); chCleanRoot != "" && sessCleanRoot != "" && chCleanRoot != sessCleanRoot {
				continue
			}
			rawName := strings.TrimSpace(ch.RawName)
			if rawName == "" {
				hasUnshadowedClientChange = true
				break
			}
			chPrec := mcpScopePrecedence(ch.Scope)
			srvPrec, exists := existingPrecByName[rawName]
			if !exists || chPrec == 0 || srvPrec == 0 || chPrec >= srvPrec {
				hasUnshadowedClientChange = true
				break
			}
		}

		keptServers := make([]MCPServerStatus, 0, len(snap.Servers))
		for i := range snap.Servers {
			srv := snap.Servers[i]
			if srv.Builtin || srv.ReservedConflict {
				keptServers = append(keptServers, srv)
				continue
			}
			srvRoot := cleanPathForCompare(srv.ProjectRoot)
			srvPrec := mcpScopePrecedence(srv.Scope)
			matched := false
			matchedDeleted := false
			matchedReverify := false
			for _, ch := range changes {
				if !matchesClient(ch.ClientID, snap.BackendID, snap.BackendKind) {
					continue
				}
				if chCleanRoot := mcpChangeProjectRoot(ch); chCleanRoot != "" {
					if sessCleanRoot != "" && chCleanRoot != sessCleanRoot {
						continue
					}
					if srvRoot != "" && chCleanRoot != srvRoot {
						continue
					}
				}
				rawName := strings.TrimSpace(ch.RawName)
				if rawName != "" && srv.Name != rawName {
					continue
				}
				// Effective-source comparison: a lower-precedence change (e.g. user-level
				// edit while a project/local override is serving this session) is shadowed
				// and MUST NOT invalidate the active server or its AuthOp.
				chPrec := mcpScopePrecedence(ch.Scope)
				if chPrec > 0 && srvPrec > 0 && chPrec < srvPrec {
					continue
				}
				matched = true
				if ch.Deleted {
					matchedDeleted = true
				}
				if ch.Deleted || ch.ReverifySource {
					matchedReverify = true
				}
			}
			if !matched {
				keptServers = append(keptServers, srv)
				continue
			}

			srv.Tools = nil
			srv.AuthOp = nil
			srv.pendingToggleOpID = 0
			srv.ConfigRev = m.mcpCfgRev.Add(1)
			srv.configSourceRev = m.mcpCfgRev.Add(1)
			srv.ErrorKind = ""
			srv.ErrorDetail = ""
			srv.MissingScopes = nil

			removed := false
			fallbackResolved := false
			if matchedReverify {
				if scan, ok := staticByRoot[sessCleanRoot]; ok && scan.confirmed {
					if fb, hasFallback := scan.byName[srv.Name]; hasFallback {
						// F5, G6 & H6: Re-resolve effective on-disk source (whether a lower-precedence
						// user fallback emerged after delete/rollback or a restored project entry reverted
						// to its prior metadata). Replace ALL source/spec metadata wholesale while
						// keeping process status NeedsReload and separating project disabled policy.
						fallbackResolved = true
						srv.Scope = fb.Scope
						srv.Source = fb.Source
						srv.ConfigPath = fb.ConfigPath
						srv.ProjectRoot = fb.ProjectRoot
						srv.Transport = fb.Transport
						srv.AuthMode = fb.AuthMode
						srv.entryDisabled = fb.entryDisabled
						if scan.hasClaudeJSON {
							srv.projectPolicyDisabled = fb.projectPolicyDisabled
						}
						srv.DisabledInProject = srv.entryDisabled || srv.projectPolicyDisabled
					} else if !snap.ActiveProc {
						// F5 & H6: Confirmed absent on disk and no live process holds it -> remove.
						removed = true
					} else {
						// Live process may still hold the removed server until reloaded; clear
						// stale high-precedence metadata so future changes/errors are never shadowed.
						srv.Scope = ""
						srv.ConfigPath = ""
						srv.ProjectRoot = ""
						srv.Transport = ""
						srv.AuthMode = ""
						srv.entryDisabled = false
					}
				} else if matchedDeleted {
					// Disk state unavailable/unconfirmed on explicit delete -> clear stale
					// high-precedence metadata so subsequent lower-scope changes are never shadowed.
					srv.Scope = ""
					srv.ConfigPath = ""
					srv.ProjectRoot = ""
					srv.Transport = ""
					srv.AuthMode = ""
					srv.entryDisabled = false
				}
			}

			snapModified = true
			if removed {
				continue
			}
			if fallbackResolved {
				if srv.DisabledInProject {
					srv.Status = MCPStatusDisabled
				} else {
					srv.Status = MCPStatusNeedsReload
				}
			} else if srv.DisabledInProject || srv.Status == MCPStatusDisabled {
				srv.DisabledInProject = true
				srv.Status = MCPStatusDisabled
			} else {
				srv.Status = MCPStatusNeedsReload
			}
			keptServers = append(keptServers, srv)
		}
		if snapModified {
			snap.Servers = keptServers
			m.touchMCPSnapshotLocked(snap)
			changed = true
		} else if hasUnshadowedClientChange {
			m.advanceMCPSessionInvalidSeqLocked(sid)
		}
	}
	m.mu.Unlock()

	for _, acp := range dropWarm {
		acp.DropWarmProc()
	}
	if changed {
		m.notify()
	}
}

func (m *Manager) recordMCPAuthIncidentLocked(s *Session, serverName, errorKind, detail string, missingScopes []string) bool {
	name := strings.TrimSpace(serverName)
	if s == nil || name == "" || strings.EqualFold(name, "gode") {
		return false
	}
	if m.mcpRuntime == nil {
		m.mcpRuntime = make(map[string]*MCPSessionSnapshot)
	}
	_, kind, procID, activeProc, acpCaps, _, _ := m.resolveMCPBackendInfoLocked(s)
	snap := m.mcpRuntime[s.ID]
	if snap == nil || snap.BackendID != s.BackendID || (snap.ProcInstanceID != "" && snap.ProcInstanceID != procID) {
		snap = m.foldMCPServersLocked(s, nil, "", false, 0)
	}
	snap.ProcInstanceID = procID
	snap.ActiveProc = activeProc
	if kind == BackendACP {
		snap.ACPCaps = acpCaps
	}

	idx := -1
	for i := range snap.Servers {
		if snap.Servers[i].Name == name && !snap.Servers[i].Builtin && !snap.Servers[i].ReservedConflict {
			idx = i
			break
		}
	}
	if idx < 0 {
		snap.Servers = append(snap.Servers, MCPServerStatus{
			Name:      name,
			Source:    "runtime_incident",
			ConfigRev: m.mcpCfgRev.Add(1),
		})
		idx = len(snap.Servers) - 1
	}

	srv := &snap.Servers[idx]
	if srv.Builtin || srv.ReservedConflict || srv.DisabledInProject || srv.Status == MCPStatusDisabled {
		return false
	}
	ek := strings.ToLower(strings.TrimSpace(errorKind))
	if srv.AuthMode == MCPAuthNone && ek == MCPErrorOAuthExpired {
		return false
	}
	if srv.AuthMode == MCPAuthHeader && ek == MCPErrorOAuthExpired {
		ek = MCPErrorStaticHeader401
	}

	switch ek {
	case MCPErrorForbidden403:
		srv.Status = MCPStatusForbidden
		srv.ErrorKind = MCPErrorForbidden403
		srv.MissingScopes = slices.Clone(missingScopes)
	case MCPErrorStaticHeader401:
		srv.Status = MCPStatusAuthFailed
		srv.ErrorKind = MCPErrorStaticHeader401
		srv.AuthMode = MCPAuthHeader
		srv.MissingScopes = nil
	case MCPErrorOAuthExpired:
		srv.Status = MCPStatusNeedsAuth
		srv.ErrorKind = MCPErrorOAuthExpired
		if srv.AuthMode == "" {
			srv.AuthMode = MCPAuthOAuth
		}
		srv.MissingScopes = nil
	default:
		srv.Status = MCPStatusFailed
		srv.ErrorKind = ek
		srv.MissingScopes = slices.Clone(missingScopes)
	}
	srv.ErrorDetail = sanitizeMCPOutput(detail)
	srv.IncidentSeq = m.mcpIncidentSeq.Add(1)
	m.touchMCPSnapshotLocked(snap)
	return true
}
