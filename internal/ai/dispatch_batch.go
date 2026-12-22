package ai

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
)

// DispatchState tracks the exact delivery lifecycle of a user prompt batch
// (initial turn prompt or steered mid-turn follow-up) relative to the real
// outbound transport boundary (HTTP RoundTrip, ACP JSON-RPC write, or Claude
// CLI stdin write).
type DispatchState uint32

const (
	DispatchPreparing   DispatchState = iota // admitted/reserved, preparing payload/images/handshake, NOT yet handed to transport
	DispatchHandedOff                        // cleared final transport guard immediately before RoundTrip / subprocess write
	DispatchConfirmed                        // peer response began or completed
	DispatchAborted                          // guaranteed NOT sent to transport (drift/error/cancel abort)
	DispatchClaimedStop                      // guaranteed NOT sent to transport (claimed by Stop/Cancel/Close)
)

var dispatchBatchSeq atomic.Uint64

// DispatchBatch records the provenance and transport delivery state of one
// prompt batch so Manager can distinguish "guaranteed never transmitted" from
// "already handed off to underlying transport" without guessing from RunTurn
// entry, and without holding nested locks across I/O or Manager.mu.
type DispatchBatch struct {
	id      uint64
	tracked atomic.Bool
	state   atomic.Uint32 // DispatchState
	errMu   sync.Mutex    // leaf lock ONLY for abortErr (never held across callbacks or Manager.mu)
	abort   error
	items   []QueuedItem   // immutable after construction
	prompts []QueuedPrompt // immutable compat projection
	guard   *TurnGuard
}

func newDispatchBatch(guard *TurnGuard, prompts []QueuedPrompt) *DispatchBatch {
	items := make([]QueuedItem, len(prompts))
	for i, q := range prompts {
		q.Attachments = slices.Clone(q.Attachments)
		items[i] = QueuedItem{Prompt: q}
	}
	return newDispatchBatchItems(guard, items)
}

func newDispatchBatchItems(guard *TurnGuard, items []QueuedItem) *DispatchBatch {
	clonedItems := make([]QueuedItem, len(items))
	clonedPrompts := make([]QueuedPrompt, len(items))
	for i, it := range items {
		cp := it.clone()
		clonedItems[i] = cp
		clonedPrompts[i] = cp.Prompt
	}
	b := &DispatchBatch{
		id:      dispatchBatchSeq.Add(1),
		items:   clonedItems,
		prompts: clonedPrompts,
		guard:   guard,
	}
	b.state.Store(uint32(DispatchPreparing))
	return b
}

// ID returns the unique monotonic identifier for this dispatch batch.
func (d *DispatchBatch) ID() uint64 {
	if d == nil {
		return 0
	}
	return d.id
}

// MarkTracked opts this batch into exact transport-boundary tracking. Backends
// that do not call MarkTracked (e.g. mock test backends) preserve legacy
// RunTurn-entry semantics.
func (d *DispatchBatch) MarkTracked() {
	if d == nil {
		return
	}
	d.tracked.Store(true)
}

func (d *DispatchBatch) setAbortErr(err error) {
	if d == nil || err == nil {
		return
	}
	d.errMu.Lock()
	if d.abort == nil {
		d.abort = err
	}
	d.errMu.Unlock()
}

func (d *DispatchBatch) abortErrOrCanceled() error {
	if err := d.AbortErr(); err != nil {
		return err
	}
	return context.Canceled
}

// CheckAttempt validates ctx and the frozen TurnGuard on EVERY outbound
// transport attempt (including initial dispatch AND every HTTP redirect hop).
// It is NEVER bypassed when the batch is already HandedOff or Confirmed.
// If the batch is still Preparing when a check fails, it transitions atomically
// to DispatchAborted; if already HandedOff/Confirmed, it returns the error
// WITHOUT downgrading state back to Preparing or Aborted.
func (d *DispatchBatch) CheckAttempt(ctx context.Context) error {
	if d == nil {
		return nil
	}
	st := DispatchState(d.state.Load())
	if st == DispatchAborted || st == DispatchClaimedStop {
		return d.abortErrOrCanceled()
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			d.MarkAborted(err)
			return err
		}
	}
	if d.guard != nil {
		if err := d.guard.CheckTransport(); err != nil {
			d.MarkAborted(err)
			return err
		}
	}
	// Re-check terminal stop/abort that may have raced while CheckTransport ran.
	st = DispatchState(d.state.Load())
	if st == DispatchAborted || st == DispatchClaimedStop {
		return d.abortErrOrCanceled()
	}
	return nil
}

// TryHandoff runs CheckAttempt (outside locks) and then atomically transitions
// Preparing -> HandedOff at most once under a short Manager.mu check so Stop
// and Transport Handoff compete cleanly on ONE terminal state without ever
// calling LatestEffectivePolicy or external callbacks while holding Manager.mu.
// Returns (first == true, nil) on the unique initial handoff, (false, nil) on
// subsequent valid hops (e.g. same-origin 307 redirect after CheckAttempt
// passed), or (false, err) on any drift, stop, cancel, or origin error.
func (d *DispatchBatch) TryHandoff(ctx context.Context) (first bool, err error) {
	return d.tryHandoffWithHook(ctx, nil, nil)
}

func (d *DispatchBatch) tryHandoffWithHook(
	ctx context.Context,
	verifyLocked func() error,
	onSwappedLocked func(),
) (first bool, err error) {
	if d == nil {
		return false, nil
	}
	// 1. Always run full cross-window + local attempt check on EVERY attempt/hop.
	if err := d.CheckAttempt(ctx); err != nil {
		return false, err
	}
	// 2. If already handed off on an earlier hop, CheckAttempt above already
	// validated this hop; do not re-run one-time handoff accounting.
	st := DispatchState(d.state.Load())
	if st == DispatchHandedOff || st == DispatchConfirmed {
		return false, nil
	}
	if st == DispatchAborted || st == DispatchClaimedStop {
		return false, d.abortErrOrCanceled()
	}

	// 3. Atomic final commit check + CAS under short Manager.mu (no I/O, no coord.mu).
	if d.guard != nil && d.guard.manager != nil {
		m := d.guard.manager
		m.mu.Lock()
		if ctx != nil {
			if cErr := ctx.Err(); cErr != nil {
				m.mu.Unlock()
				d.MarkAborted(cErr)
				return false, cErr
			}
		}
		if lErr := d.guard.checkLocalRouteLocked(false); lErr != nil {
			m.mu.Unlock()
			d.MarkAborted(lErr)
			return false, lErr
		}
		if verifyLocked != nil {
			if vErr := verifyLocked(); vErr != nil {
				m.mu.Unlock()
				d.MarkAborted(vErr)
				return false, vErr
			}
		}
		swapped := d.state.CompareAndSwap(uint32(DispatchPreparing), uint32(DispatchHandedOff))
		if swapped && onSwappedLocked != nil {
			onSwappedLocked()
		}
		m.mu.Unlock()
		if swapped {
			return true, nil
		}
	} else {
		if d.state.CompareAndSwap(uint32(DispatchPreparing), uint32(DispatchHandedOff)) {
			if onSwappedLocked != nil {
				onSwappedLocked()
			}
			return true, nil
		}
	}

	st = DispatchState(d.state.Load())
	if st == DispatchHandedOff || st == DispatchConfirmed {
		return false, nil
	}
	return false, d.abortErrOrCanceled()
}

// BeginTransport validates ctx and the frozen TurnGuard and performs the
// one-time handoff transition. Always validates on every call (never bypassed
// after HandedOff).
func (d *DispatchBatch) BeginTransport(ctx context.Context) error {
	_, err := d.TryHandoff(ctx)
	return err
}

// MarkConfirmed records that the peer response stream started cleanly.
func (d *DispatchBatch) MarkConfirmed() {
	if d == nil {
		return
	}
	d.state.CompareAndSwap(uint32(DispatchHandedOff), uint32(DispatchConfirmed))
}

// MarkAborted atomically transitions a still-Preparing batch to Aborted with err.
// Already HandedOff, Confirmed, or ClaimedStop batches are never downgraded.
// Returns true iff this call won the Preparing -> Aborted transition.
func (d *DispatchBatch) MarkAborted(err error) bool {
	if d == nil {
		return false
	}
	if err == nil {
		err = context.Canceled
	}
	if d.state.CompareAndSwap(uint32(DispatchPreparing), uint32(DispatchAborted)) {
		d.setAbortErr(err)
		return true
	}
	return false
}

// ClaimForStop atomically claims a still-Preparing batch for Stop/Cancel/Close
// (lock-free CAS, safe to call while holding Manager.mu). Returns cloned items
// and true iff this call won Preparing -> ClaimedStop.
func (d *DispatchBatch) ClaimForStop() ([]QueuedItem, bool) {
	if d == nil {
		return nil, false
	}
	if !d.state.CompareAndSwap(uint32(DispatchPreparing), uint32(DispatchClaimedStop)) {
		return nil, false
	}
	d.setAbortErr(context.Canceled)
	return d.Items(), true
}

// GuaranteedUnsent reports whether a tracked batch is proven to have NEVER
// passed TryHandoff to the underlying transport.
func (d *DispatchBatch) GuaranteedUnsent() bool {
	if d == nil {
		return false
	}
	st := DispatchState(d.state.Load())
	return d.tracked.Load() && (st == DispatchPreparing || st == DispatchAborted || st == DispatchClaimedStop)
}

// WasHandedOff reports whether the batch already passed TryHandoff.
func (d *DispatchBatch) WasHandedOff() bool {
	if d == nil {
		return false
	}
	st := DispatchState(d.state.Load())
	return st == DispatchHandedOff || st == DispatchConfirmed
}

// AbortErr returns the reason a batch was aborted before transport, if any.
func (d *DispatchBatch) AbortErr() error {
	if d == nil {
		return nil
	}
	d.errMu.Lock()
	err := d.abort
	d.errMu.Unlock()
	return err
}

// Items returns deep-cloned QueuedItems (preserving Seq and frozen Origin).
func (d *DispatchBatch) Items() []QueuedItem {
	if d == nil || len(d.items) == 0 {
		return nil
	}
	out := make([]QueuedItem, len(d.items))
	for i, it := range d.items {
		out[i] = it.clone()
	}
	return out
}

// SteeredBatch represents a two-phase mid-turn steered follow-up reserved
// atomically from rt.queuedItems with its full Seq and QueuedItemOrigin intact.
// Stop, Abort, and Transport Handoff compete via a single lock-free atomic
// state machine (zero nested SteeredBatch.mu -> DispatchBatch.mu -> Manager.mu).
type SteeredBatch struct {
	Items              []QueuedItem
	Prompts            []QueuedPrompt
	Text               string
	Attachments        []ContextAttachment
	batch              *DispatchBatch
	verifyPendingLock  func() error
	clearPendingLocked func()
	onCommit           func()
	onAbort            func(err error)
	commitOnce         sync.Once
	abortOnce          sync.Once
}

func newSteeredBatch(
	guard *TurnGuard,
	items []QueuedItem,
	text string,
	atts []ContextAttachment,
	verifyPendingLock func() error,
	clearPendingLocked func(),
	onCommit func(),
	onAbort func(err error),
) *SteeredBatch {
	db := newDispatchBatchItems(guard, items)
	db.MarkTracked()
	return &SteeredBatch{
		Items:              db.items,
		Prompts:            db.prompts,
		Text:               text,
		Attachments:        slices.Clone(atts),
		batch:              db,
		verifyPendingLock:  verifyPendingLock,
		clearPendingLocked: clearPendingLocked,
		onCommit:           onCommit,
		onAbort:            onAbort,
	}
}

func (s *SteeredBatch) fireAbortIfAborted(err error) {
	if s == nil {
		return
	}
	if DispatchState(s.batch.state.Load()) != DispatchAborted {
		return
	}
	if err == nil {
		err = s.batch.abortErrOrCanceled()
	}
	s.abortOnce.Do(func() {
		if s.onAbort != nil {
			s.onAbort(err)
		}
	})
}

// CheckAttempt validates ctx + frozen route on EVERY attempt/hop (including
// HTTP redirects after HandedOff). Never bypassed once HandedOff, and never
// triggers onAbort if the batch was already HandedOff or ClaimedForStop.
func (s *SteeredBatch) CheckAttempt(ctx context.Context) error {
	if s == nil {
		return nil
	}
	err := s.batch.CheckAttempt(ctx)
	if err != nil {
		s.fireAbortIfAborted(err)
		return err
	}
	return nil
}

// TryHandoff validates ctx + frozen route on every hop and transitions
// Preparing -> HandedOff at most once without invoking external callbacks
// between final verification and the underlying transport call. Callers must
// call NotifyCommitted() once after base.RoundTrip returns when first == true.
func (s *SteeredBatch) TryHandoff(ctx context.Context) (first bool, err error) {
	if s == nil {
		return false, nil
	}
	first, err = s.batch.tryHandoffWithHook(ctx, s.verifyPendingLock, s.clearPendingLocked)
	if err != nil {
		s.fireAbortIfAborted(err)
		return false, err
	}
	return first, nil
}

// NotifyCommitted fires the one-time EventUserInjected commit callback after
// the underlying transport has accepted the handed-off request.
func (s *SteeredBatch) NotifyCommitted() {
	if s == nil || !s.batch.WasHandedOff() {
		return
	}
	s.commitOnce.Do(func() {
		if s.onCommit != nil {
			s.onCommit()
		}
	})
}

// CommitTransport validates ctx + frozen route and completes one-time commit.
// Every invocation runs CheckAttempt (never bypassed after HandedOff).
func (s *SteeredBatch) CommitTransport(ctx context.Context) error {
	if s == nil {
		return nil
	}
	first, err := s.TryHandoff(ctx)
	if err != nil {
		return err
	}
	if first {
		s.NotifyCommitted()
	}
	return nil
}

// Abort finalizes an uncommitted steered batch (e.g. canceled or drifted while
// loading attachments before reaching transport), triggering onAbort exactly
// once if this call won Preparing -> Aborted. Already HandedOff or Stop-claimed
// batches are untouched.
func (s *SteeredBatch) Abort(err error) {
	if s == nil {
		return
	}
	if err == nil {
		err = errors.New("steered follow-up aborted before transport")
	}
	if s.batch.MarkAborted(err) {
		s.fireAbortIfAborted(err)
	}
}

// ClaimForStopItems atomically claims an uncommitted steered batch during Stop,
// Cancel, Close, Delete, or session replacement (lock-free CAS, safe under
// Manager.mu), preventing both transport handoff and duplicate onAbort recovery,
// and returns the original QueuedItems with Seq and Origin intact.
func (s *SteeredBatch) ClaimForStopItems() ([]QueuedItem, bool) {
	if s == nil {
		return nil, false
	}
	return s.batch.ClaimForStop()
}

// ClaimForStop is the QueuedPrompt-view compatibility wrapper for ClaimForStopItems.
func (s *SteeredBatch) ClaimForStop() ([]QueuedPrompt, bool) {
	items, ok := s.ClaimForStopItems()
	if !ok {
		return nil, false
	}
	out := make([]QueuedPrompt, len(items))
	for i, it := range items {
		out[i] = it.Prompt
	}
	return out, true
}
