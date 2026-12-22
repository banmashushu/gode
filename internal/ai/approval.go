package ai

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"gode/internal/engine"
)

// ApprovalDecision represents the user's choice on a Sticky Approval Card.
type ApprovalDecision int

const (
	DecisionDeny         ApprovalDecision = iota // deny this tool call
	DecisionAllowOnce                            // allow only this single invocation
	DecisionAllowSession                         // allow this tool category for the rest of this session
)

// ToolTargetRole classifies the filesystem role of one target bound inside a
// ToolWriteIntent so destructive sources, empty creation destinations, and
// normal document edits each enforce their exact existence and identity rules.
type ToolTargetRole uint8

const (
	TargetRoleDefault ToolTargetRole = iota
	TargetRoleEdit
	TargetRoleSave
	TargetRoleCreate
	TargetRoleDelete
	TargetRoleRenameSource
	TargetRoleRenameDest
	TargetRoleCommand
)

// ToolTargetExistence defines the required on-disk existence invariant for one
// ToolTargetIntent both before approval display and immediately before mutation.
type ToolTargetExistence uint8

const (
	TargetMayExist ToolTargetExistence = iota
	TargetMustExist
	TargetMustNotExist
)

// AuthoritySnapshot captures the tiered execution authority of a session for
// ApprovalBroker comparisons, separating route/policy identity from monotonic
// scope versioning so scope-only changes revoke reusable grants and block
// stale session-grant writes without breaking one-shot command cards.
type AuthoritySnapshot struct {
	Closed           bool
	Deleted          bool
	DelEpoch         uint64
	DeleteSeq        uint64
	SessionEpoch     uint64
	BackendID        string
	BackendKind      BackendKind
	BackendGen       uint64
	Model            string
	ContextEpoch     uint64
	TargetID         string
	BoundWorkdir     string
	BoundWorktreeID  string
	ForceReadOnly    bool
	Mode             AgentMode
	Approval         ApprovalPolicy
	ScopeEpoch       uint64
	ScopeRoot        string
	FollowActiveFile bool
	EffectiveScope   string
}

// RouteEqual reports whether a and b represent the same active execution route,
// mount/delete generation, model, ContextEpoch, worktree binding, and mode/approval
// policy (excluding benign metadata like Title/Pinned and excluding scope-only
// changes).
func (a AuthoritySnapshot) RouteEqual(b AuthoritySnapshot) bool {
	if a.Closed || b.Closed || a.Deleted != b.Deleted {
		return false
	}
	if a.Deleted && (a.SessionEpoch == 0 || b.SessionEpoch == 0) {
		return false
	}
	return a.DelEpoch == b.DelEpoch &&
		a.DeleteSeq == b.DeleteSeq &&
		a.SessionEpoch == b.SessionEpoch &&
		a.BackendID == b.BackendID &&
		a.BackendKind == b.BackendKind &&
		a.BackendGen == b.BackendGen &&
		a.Model == b.Model &&
		a.ContextEpoch == b.ContextEpoch &&
		a.TargetID == b.TargetID &&
		a.BoundWorkdir == b.BoundWorkdir &&
		a.BoundWorktreeID == b.BoundWorktreeID &&
		a.ForceReadOnly == b.ForceReadOnly &&
		a.Mode == b.Mode &&
		a.Approval == b.Approval
}

// ScopeEqual reports whether a and b share the same monotonic ScopeEpoch,
// ScopeRoot, FollowActiveFile toggle, and resolved active scope root.
func (a AuthoritySnapshot) ScopeEqual(b AuthoritySnapshot) bool {
	return a.ScopeEpoch == b.ScopeEpoch &&
		a.ScopeRoot == b.ScopeRoot &&
		a.FollowActiveFile == b.FollowActiveFile &&
		a.EffectiveScope == b.EffectiveScope
}

// GrantEqual reports whether reusable session/category/command grants created
// under a remain valid under b (both route and scope must match).
func (a AuthoritySnapshot) GrantEqual(b AuthoritySnapshot) bool {
	return a.RouteEqual(b) && a.ScopeEqual(b)
}

// PendingApproval describes one high-impact built-in Agent tool call currently
// waiting on the user's Sticky Approval Card (completely separate from external
// Passenger MCP permissions).
type PendingApproval struct {
	directWords     []string // validated, structured Gode tool inputs only
	backendID       string
	canRemember     bool
	Grant           *CommandGrant              `json:"-"` // derived by the broker from the original request
	Provider        string                     `json:"provider,omitempty"`
	Command         *CommandContext            `json:"command,omitempty"`
	PlanID          string                     `json:"plan_id,omitempty"`          // optional immutable execution plan handle (e.g. GitStagePlan)
	PlanFingerprint string                     `json:"plan_fingerprint,omitempty"` // optional plan digest/summary for UI & verification
	ValidatePlan    func(context.Context) bool `json:"-"`                          // optional plan freshness validator run outside broker lock
	TargetRoots     []engine.RootIdentity      `json:"-"`                          // frozen physical workspace root identities targeted by this request
	VerifyTargets   func(context.Context) bool `json:"-"`                          // optional live target verifier run outside broker lock

	ID           string    `json:"id"`
	SessionID    string    `json:"session_id"`
	ToolName     string    `json:"tool_name"`
	Category     string    `json:"category"` // "exec", "test", "debug", "git_write", "edit", "delete"
	Verb         string    `json:"verb"`
	Target       string    `json:"target"`
	Reason       string    `json:"reason"`
	ReasonEN     string    `json:"reason_en,omitempty"` // optional English translation
	InputJSON    string    `json:"input_json,omitempty"`
	Preview      string    `json:"preview,omitempty"` // optional compact diff/command preview
	RequestedAt  time.Time `json:"requested_at"`
	Snoozed      bool      `json:"snoozed,omitempty"`
	SnoozedUntil time.Time `json:"snoozed_until,omitempty"`
}

type approvalWaiter struct {
	prepare     chan struct{} // closed when this command reaches the head, nil when visible
	ctx         context.Context
	req         PendingApproval
	epoch       uint64
	scopeEpoch  uint64
	grantEpoch  uint64
	authSnap    AuthoritySnapshot
	hasAuthSnap bool
	authKey     string
	targetRoots []engine.RootIdentity
	ch          chan ApprovalDecision
}

type questionWaiter struct {
	ctx context.Context
	req PendingQuestion
	ch  chan string
}

// ApprovalBroker coordinates built-in Agent tool approvals and interactive
// agent questions independently from external Passenger MCP clients.
type ApprovalBroker struct {
	grants               map[string][]CommandGrant
	grantTargetRoots     map[string]map[string][]engine.RootIdentity // sessionID -> grantID -> physical target roots
	grantEpoch           map[string]uint64
	scopeEpoch           map[string]uint64
	grantAllowed         func(PendingApproval) bool
	authorityKey         func(sessionID string) string
	authoritySnapshot    func(sessionID string) (AuthoritySnapshot, bool)
	captureTargetRoots   func(PendingApproval) ([]engine.RootIdentity, bool)
	verifyRootIdentity   func(engine.RootIdentity) error
	mu                   sync.Mutex
	closed               bool
	seq                  uint64
	usedApprovalIDs      map[string]bool
	usedQuestionIDs      map[string]bool
	pendingBySess        map[string][]*approvalWaiter
	questionsBySess      map[string][]*questionWaiter
	sessionApproved      map[string]map[string]bool                  // sessionID -> category -> auto-allowed
	sessionApprovedKey   map[string]map[string]string                // sessionID -> category -> legacy route authority key at grant time
	sessionApprovedSnap  map[string]map[string]AuthoritySnapshot     // sessionID -> category -> tiered AuthoritySnapshot at grant time
	sessionApprovedRoots map[string]map[string][]engine.RootIdentity // sessionID -> category -> physical target roots at grant time
	sessionEpoch         map[string]uint64                           // sessionID -> monotonic route approval epoch (bumped on authority invalidation/ClearSession/Close)
	onChange             func()
}

// NewApprovalBroker creates an ApprovalBroker for built-in AI sessions.
func NewApprovalBroker(onChange func()) *ApprovalBroker {
	return &ApprovalBroker{
		pendingBySess:        make(map[string][]*approvalWaiter),
		grants:               make(map[string][]CommandGrant),
		grantTargetRoots:     make(map[string]map[string][]engine.RootIdentity),
		grantEpoch:           make(map[string]uint64),
		scopeEpoch:           make(map[string]uint64),
		usedApprovalIDs:      make(map[string]bool),
		usedQuestionIDs:      make(map[string]bool),
		questionsBySess:      make(map[string][]*questionWaiter),
		sessionApproved:      make(map[string]map[string]bool),
		sessionApprovedKey:   make(map[string]map[string]string),
		sessionApprovedSnap:  make(map[string]map[string]AuthoritySnapshot),
		sessionApprovedRoots: make(map[string]map[string][]engine.RootIdentity),
		sessionEpoch:         make(map[string]uint64),
		onChange:             onChange,
	}
}

// SetRootHooks configures optional target-root capture and physical
// RootIdentity verification hooks executed strictly outside ApprovalBroker.mu.
func (b *ApprovalBroker) SetRootHooks(
	capture func(PendingApproval) ([]engine.RootIdentity, bool),
	verify func(engine.RootIdentity) error,
) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.captureTargetRoots = capture
	b.verifyRootIdentity = verify
	b.mu.Unlock()
}

func rootIdentitiesMatch(saved, incoming []engine.RootIdentity) bool {
	if len(saved) == 0 && len(incoming) == 0 {
		return true
	}
	if len(saved) == 0 || len(incoming) == 0 {
		return false
	}
	for _, inc := range incoming {
		matched := false
		for _, sv := range saved {
			if sv.SamePhysicalRoot(inc) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func verifyRootIdentities(verifyFn func(engine.RootIdentity) error, roots []engine.RootIdentity) bool {
	for _, r := range roots {
		if verifyFn != nil {
			if err := verifyFn(r); err != nil {
				return false
			}
		} else if err := (*engine.Engine)(nil).VerifyRootIdentity(r); err != nil {
			return false
		}
	}
	return true
}

// currentAuthority queries the Manager's tiered AuthoritySnapshot (and legacy
// authorityKey fallback) strictly OUTSIDE b.mu so lock ordering stays acyclic.
func (b *ApprovalBroker) currentAuthority(sessionID string) (snap AuthoritySnapshot, hasSnap bool, authKey string) {
	if b == nil || sessionID == "" {
		return AuthoritySnapshot{}, false, ""
	}
	b.mu.Lock()
	snapFn := b.authoritySnapshot
	keyFn := b.authorityKey
	b.mu.Unlock()
	if snapFn != nil {
		snap, hasSnap = snapFn(sessionID)
	}
	if !hasSnap && keyFn != nil {
		authKey = keyFn(sessionID)
	}
	return snap, hasSnap, authKey
}

// SessionEpoch returns the monotonic route approval epoch for sessionID. It
// advances on InvalidateSessionAuthority, ClearSession, and Close so approvals
// or grants from an earlier route/worktree instance can never carry over.
func (b *ApprovalBroker) SessionEpoch(sessionID string) uint64 {
	if b == nil || sessionID == "" {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sessionEpoch[sessionID]
}

// ScopeEpoch returns the monotonic scope approval epoch for sessionID. It
// advances on RevokeSessionGrants, InvalidateSessionAuthority, ClearSession,
// and Close so reusable grants or stale AllowSession clicks can never carry
// over across ScopeRoot or FollowActiveFile changes (including A -> B -> A).
func (b *ApprovalBroker) ScopeEpoch(sessionID string) uint64 {
	if b == nil || sessionID == "" {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.scopeEpoch[sessionID]
}

// AllowsCategoryGrant excludes command, destructive, and plan-bound tools from
// the legacy broad, tool-category shortcuts.
func (p PendingApproval) AllowsCategoryGrant() bool {
	if p.PlanID != "" || p.ValidatePlan != nil || p.Command != nil || isCommandTool(p.ToolName, "") || p.Category == "git_write" || p.Category == "exec" || p.Category == "delete" {
		return false
	}
	switch p.ToolName {
	case "workspace_delete_path", "workspace_rename_path", "git_stage", "git_commit":
		return false
	}
	return true
}

// Pending returns a copy of the pending approval for sessionID, preferring the
// first non-snoozed visible item and falling back to a snoozed visible item
// only when all visible pending approvals for sessionID are snoozed.
func (b *ApprovalBroker) Pending(sessionID string) *PendingApproval {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	q := b.pendingBySess[sessionID]
	if len(q) == 0 {
		return nil
	}
	now := time.Now()
	var fallback *approvalWaiter
	for _, w := range q {
		if w.prepare != nil {
			continue
		}
		if !refreshSnooze(&w.req.Snoozed, &w.req.SnoozedUntil, now) {
			cp := w.req.clone()
			return &cp
		}
		if fallback == nil {
			fallback = w
		}
	}
	if fallback == nil {
		return nil
	}
	cp := fallback.req.clone()
	return &cp
}

// BlockingCount returns the total number of pending approvals and interactive
// questions blocking sessionID, including snoozed items. Snoozing only defers
// UI urgency and never unblocks a session.
func (b *ApprovalBroker) BlockingCount(sessionID string) int {
	if b == nil || sessionID == "" {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pendingBySess[sessionID]) + len(b.questionsBySess[sessionID])
}

func refreshSnooze(snoozed *bool, until *time.Time, now time.Time) bool {
	if !*snoozed {
		return false
	}
	if until.IsZero() {
		return true
	}
	if !now.Before(*until) {
		*snoozed = false
		*until = time.Time{}
		return false
	}
	return true
}

func (cp PendingApproval) clone() PendingApproval {
	if cp.Grant != nil {
		g := cp.Grant.clone()
		cp.Grant = &g
	}
	if cp.Command != nil {
		c := *cp.Command
		c.args = slices.Clone(c.args)
		cp.Command = &c
	}
	cp.TargetRoots = slices.Clone(cp.TargetRoots)
	return cp
}

func (q PendingQuestion) clone() PendingQuestion {
	q.Options = append([]QuestionOption(nil), q.Options...)
	return q
}

// AnyPending returns the oldest non-snoozed visible request across all sessions,
// so status bar clicks are stable and snoozed prompts stop stealing focus.
// Returns nil when only snoozed approvals remain (use AllPending for the full
// blocking list).
func (b *ApprovalBroker) AnyPending() *PendingApproval {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	var oldest *approvalWaiter
	for _, q := range b.pendingBySess {
		for _, w := range q {
			if w.prepare != nil {
				continue
			}
			if refreshSnooze(&w.req.Snoozed, &w.req.SnoozedUntil, now) {
				continue
			}
			if oldest == nil || w.req.RequestedAt.Before(oldest.req.RequestedAt) ||
				(w.req.RequestedAt.Equal(oldest.req.RequestedAt) && w.req.ID < oldest.req.ID) {
				oldest = w
			}
		}
	}
	if oldest == nil {
		return nil
	}
	cp := oldest.req.clone()
	return &cp
}

// AllPending returns all visible (prepare == nil) pending approvals across all
// sessions sorted by RequestedAt ascending, including snoozed ones (with
// Snoozed: true) so real blocking counts never drop.
func (b *ApprovalBroker) AllPending() []PendingApproval {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	var out []PendingApproval
	for _, q := range b.pendingBySess {
		for _, w := range q {
			if w.prepare != nil {
				continue
			}
			refreshSnooze(&w.req.Snoozed, &w.req.SnoozedUntil, now)
			out = append(out, w.req.clone())
		}
	}
	slices.SortFunc(out, func(a, b PendingApproval) int {
		if c := a.RequestedAt.Compare(b.RequestedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// AllPendingApprovals is an alias for AllPending returning all visible pending
// approvals (both active and snoozed) with accurate SessionID, ID, and Snoozed.
func (b *ApprovalBroker) AllPendingApprovals() []PendingApproval {
	return b.AllPending()
}

// SnoozeApproval marks a visible pending approval as snoozed until the given
// time (or indefinitely if until is zero). Snoozed approvals remain in
// AllPending() so real blocking counts are never hidden.
func (b *ApprovalBroker) SnoozeApproval(sessionID, requestID string, until time.Time) bool {
	if b == nil || sessionID == "" || requestID == "" {
		return false
	}
	b.mu.Lock()
	found := false
	for _, w := range b.pendingBySess[sessionID] {
		if w.prepare == nil && w.req.ID == requestID {
			w.req.Snoozed = true
			w.req.SnoozedUntil = until
			found = true
			break
		}
	}
	b.mu.Unlock()
	if found {
		b.notify()
	}
	return found
}

// SnoozeQuestion marks a pending question as snoozed until the given time
// (or indefinitely if until is zero). Snoozed questions remain in
// AllPendingQuestions() so real blocking counts are never hidden.
func (b *ApprovalBroker) SnoozeQuestion(sessionID, requestID string, until time.Time) bool {
	if b == nil || sessionID == "" || requestID == "" {
		return false
	}
	b.mu.Lock()
	found := false
	for _, qw := range b.questionsBySess[sessionID] {
		if qw.req.ID == requestID {
			qw.req.Snoozed = true
			qw.req.SnoozedUntil = until
			found = true
			break
		}
	}
	b.mu.Unlock()
	if found {
		b.notify()
	}
	return found
}

// UnsnoozeSession clears active snooze state on all pending approvals and
// questions for sessionID, returning how many items were unsnoozed.
func (b *ApprovalBroker) UnsnoozeSession(sessionID string) int {
	if b == nil || sessionID == "" {
		return 0
	}
	b.mu.Lock()
	now := time.Now()
	count := 0
	for _, w := range b.pendingBySess[sessionID] {
		if refreshSnooze(&w.req.Snoozed, &w.req.SnoozedUntil, now) {
			w.req.Snoozed = false
			w.req.SnoozedUntil = time.Time{}
			count++
		}
	}
	for _, qw := range b.questionsBySess[sessionID] {
		if refreshSnooze(&qw.req.Snoozed, &qw.req.SnoozedUntil, now) {
			qw.req.Snoozed = false
			qw.req.SnoozedUntil = time.Time{}
			count++
		}
	}
	b.mu.Unlock()
	if count > 0 {
		b.notify()
	}
	return count
}

// Request blocks until the user resolves the approval card for sessionID or ctx cancels.
// Returns nil when approved, or a descriptive error when denied/cancelled.
func (b *ApprovalBroker) Request(ctx context.Context, req PendingApproval) error {
	_, err := b.RequestDecision(ctx, req)
	return err
}

// RequestDecision blocks like Request and also returns the exact ApprovalDecision
// selected by the user (useful for ACP session/request_permission option mapping).
func (b *ApprovalBroker) RequestDecision(ctx context.Context, req PendingApproval) (ApprovalDecision, error) {
	if b == nil {
		return DecisionDeny, errors.New("approval broker unavailable")
	}
	if err := ctx.Err(); err != nil {
		return DecisionDeny, err
	}
	req = req.clone()
	req.Grant = nil
	curSnap, hasSnap, curAuthKey := b.currentAuthority(req.SessionID)
	b.mu.Lock()
	capRootsFn := b.captureTargetRoots
	verifyRootFn := b.verifyRootIdentity
	b.mu.Unlock()
	if len(req.TargetRoots) == 0 && capRootsFn != nil {
		if captured, ok := capRootsFn(req); ok && len(captured) > 0 {
			req.TargetRoots = captured
		}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return DecisionDeny, context.Canceled
	}
	if cats := b.sessionApproved[req.SessionID]; req.AllowsCategoryGrant() && cats[req.Category] {
		grantMatch := true
		if hasSnap {
			snaps := b.sessionApprovedSnap[req.SessionID]
			savedSnap, hasSaved := snaps[req.Category]
			if !hasSaved || !savedSnap.GrantEqual(curSnap) {
				grantMatch = false
			}
		} else if curAuthKey != "" {
			if keys := b.sessionApprovedKey[req.SessionID]; keys == nil || keys[req.Category] != curAuthKey {
				grantMatch = false
			}
		}
		var savedRoots []engine.RootIdentity
		if grantMatch && b.sessionApprovedRoots != nil {
			savedRoots = slices.Clone(b.sessionApprovedRoots[req.SessionID][req.Category])
		}
		if grantMatch && !rootIdentitiesMatch(savedRoots, req.TargetRoots) {
			grantMatch = false
		}
		purgeCategoryGrantLocked := func() {
			if c2 := b.sessionApproved[req.SessionID]; c2 != nil {
				delete(c2, req.Category)
			}
			if keys := b.sessionApprovedKey[req.SessionID]; keys != nil {
				delete(keys, req.Category)
			}
			if snaps := b.sessionApprovedSnap[req.SessionID]; snaps != nil {
				delete(snaps, req.Category)
			}
			if rootsMap := b.sessionApprovedRoots[req.SessionID]; rootsMap != nil {
				delete(rootsMap, req.Category)
			}
		}
		if grantMatch && (len(savedRoots) > 0 || len(req.TargetRoots) > 0 || req.VerifyTargets != nil || req.ValidatePlan != nil) {
			wantSessEpoch := b.sessionEpoch[req.SessionID]
			wantScopeEpoch := b.scopeEpoch[req.SessionID]
			b.mu.Unlock()

			savedOK := verifyRootIdentities(verifyRootFn, savedRoots)
			incomingRootsOK := verifyRootIdentities(verifyRootFn, req.TargetRoots)
			incomingTargetsOK := incomingRootsOK && (req.VerifyTargets == nil || req.VerifyTargets(ctx))
			planOK := req.ValidatePlan == nil || req.ValidatePlan(ctx)

			b.mu.Lock()
			if b.closed {
				b.mu.Unlock()
				return DecisionDeny, context.Canceled
			}
			if !incomingTargetsOK || !planOK {
				purgeCategoryGrantLocked()
				b.mu.Unlock()
				return DecisionDeny, errors.New("approval target verification failed")
			}
			if savedOK &&
				b.sessionEpoch[req.SessionID] == wantSessEpoch &&
				b.scopeEpoch[req.SessionID] == wantScopeEpoch &&
				b.sessionApproved[req.SessionID][req.Category] {
				b.mu.Unlock()
				return DecisionAllowSession, nil
			}
			if !savedOK {
				purgeCategoryGrantLocked()
			}
		} else if grantMatch {
			b.mu.Unlock()
			return DecisionAllowSession, nil
		} else {
			// Authoritative route, scope, or physical target root drifted:
			// purge stale category grant so fresh explicit approval is required.
			purgeCategoryGrantLocked()
		}
	}
	if b.usedApprovalIDs == nil {
		b.usedApprovalIDs = make(map[string]bool)
	}
	for {
		b.seq++
		id := fmt.Sprintf("appr-%d", b.seq)
		if !b.usedApprovalIDs[id] {
			b.usedApprovalIDs[id] = true
			req.ID = id
			break
		}
	}
	req.RequestedAt = time.Now()
	req.Snoozed = false
	req.SnoozedUntil = time.Time{}
	w := &approvalWaiter{
		ctx:         ctx,
		req:         req,
		epoch:       b.sessionEpoch[req.SessionID],
		scopeEpoch:  b.scopeEpoch[req.SessionID],
		grantEpoch:  b.grantEpoch[req.SessionID],
		authSnap:    curSnap,
		hasAuthSnap: hasSnap,
		authKey:     curAuthKey,
		targetRoots: slices.Clone(req.TargetRoots),
		ch:          make(chan ApprovalDecision, 1),
	}
	if b.pendingBySess == nil {
		b.pendingBySess = make(map[string][]*approvalWaiter)
	}
	queue := b.pendingBySess[req.SessionID]
	if req.canRemember && req.Command != nil {
		w.prepare = make(chan struct{})
		if len(queue) == 0 {
			close(w.prepare)
		}
	}
	b.pendingBySess[req.SessionID] = append(queue, w)
	b.mu.Unlock()

	if w.prepare != nil {
		// A preceding decision may change both the grants and the index.
		// Never present or consume a queued command using a stale snapshot.
		select {
		case <-w.prepare:
		case <-ctx.Done():
			b.withdraw(w)
			return DecisionDeny, ctx.Err()
		case <-w.ch:
			return DecisionDeny, context.Canceled
		}
		granted, err := b.prepareCommand(w)
		if err != nil {
			return DecisionDeny, err
		}
		if granted {
			return DecisionAllowOnce, nil
		}
	}
	b.notify()
	select {
	case dec := <-w.ch:
		switch dec {
		case DecisionAllowOnce, DecisionAllowSession:
			b.mu.Lock()
			stale := b.closed || b.sessionEpoch[req.SessionID] != w.epoch ||
				(dec == DecisionAllowSession && b.scopeEpoch[req.SessionID] != w.scopeEpoch)
			b.mu.Unlock()
			if stale {
				return DecisionDeny, context.Canceled
			}
			return dec, nil
		default:
			if req.ReasonEN != "" {
				return DecisionDeny, scheduleErrorf("user denied %s (%s)", "用户拒绝执行 %s（%s）", req.ToolName, req.Target)
			}
			return DecisionDeny, fmt.Errorf("用户拒绝执行 %s (%s)", req.Verb, req.Target)
		}
	case <-ctx.Done():
		b.withdraw(w)
		if req.ReasonEN != "" {
			return DecisionDeny, ctx.Err()
		}
		return DecisionDeny, errors.New("操作已取消")
	}
}

func (b *ApprovalBroker) withdraw(w *approvalWaiter) {
	b.mu.Lock()
	queue := b.pendingBySess[w.req.SessionID]
	if i := slices.Index(queue, w); i >= 0 {
		b.removeLocked(w.req.SessionID, queue, i)
	}
	b.mu.Unlock()
	b.notify()
}

func (b *ApprovalBroker) removeLocked(sid string, q []*approvalWaiter, i int) {
	q = slices.Delete(q, i, i+1)
	if len(q) == 0 {
		delete(b.pendingBySess, sid)
	} else {
		b.pendingBySess[sid] = q
		if i == 0 && q[0].prepare != nil {
			close(q[0].prepare)
		}
	}
}

// Resolve is for callers that explicitly want the current head. UI callbacks
// always use ResolveRequest with the ID of the displayed request.
func (b *ApprovalBroker) Resolve(sessionID string, dec ApprovalDecision) bool {
	return b.resolve(sessionID, "", dec)
}

func (b *ApprovalBroker) ResolveRequest(sessionID, id string, dec ApprovalDecision) bool {
	return id != "" && b.resolve(sessionID, id, dec)
}

func (b *ApprovalBroker) resolve(sid, id string, dec ApprovalDecision) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	q := b.pendingBySess[sid]
	if len(q) == 0 {
		b.mu.Unlock()
		return false
	}
	idx := -1
	if id != "" {
		idx = slices.IndexFunc(q, func(w *approvalWaiter) bool {
			return w.prepare == nil && w.req.ID == id
		})
	} else {
		now := time.Now()
		firstVisible := -1
		for i, w := range q {
			if w.prepare != nil {
				continue
			}
			if firstVisible < 0 {
				firstVisible = i
			}
			if !refreshSnooze(&w.req.Snoozed, &w.req.SnoozedUntil, now) {
				idx = i
				break
			}
		}
		if idx < 0 {
			idx = firstVisible
		}
	}
	if idx < 0 || q[idx].prepare != nil || q[idx].ctx.Err() != nil {
		b.mu.Unlock()
		return false
	}
	w := q[idx]
	if w.epoch != b.sessionEpoch[sid] {
		b.removeLocked(sid, q, idx)
		select {
		case w.ch <- DecisionDeny:
		default:
		}
		b.mu.Unlock()
		b.notify()
		return dec != DecisionAllowSession
	}
	if dec == DecisionAllowSession && w.scopeEpoch != b.scopeEpoch[sid] {
		b.removeLocked(sid, q, idx)
		b.clearReusableGrantsLocked(sid)
		select {
		case w.ch <- DecisionDeny:
		default:
		}
		b.mu.Unlock()
		b.notify()
		return false
	}
	needExternalCheck := dec != DecisionDeny &&
		((b.authoritySnapshot != nil && w.hasAuthSnap) ||
			(b.authorityKey != nil && w.authKey != "") ||
			w.req.ValidatePlan != nil ||
			w.req.VerifyTargets != nil ||
			len(w.targetRoots) > 0)
	if needExternalCheck {
		wantID := w.req.ID
		wantRouteEpoch := w.epoch
		wantScopeEpoch := w.scopeEpoch
		wantAuthSnap := w.authSnap
		wantHasSnap := w.hasAuthSnap
		wantAuthKey := w.authKey
		wantTargetRoots := slices.Clone(w.targetRoots)
		validatePlan := w.req.ValidatePlan
		verifyTargets := w.req.VerifyTargets
		verifyRootFn := b.verifyRootIdentity
		wCtx := w.ctx
		b.mu.Unlock()

		var curSnap AuthoritySnapshot
		var hasSnap bool
		var curAuthKey string
		if wantHasSnap || wantAuthKey != "" {
			curSnap, hasSnap, curAuthKey = b.currentAuthority(sid)
		}
		planOK := true
		if validatePlan != nil {
			planOK = validatePlan(wCtx)
		}
		targetsOK := true
		if len(wantTargetRoots) > 0 && !verifyRootIdentities(verifyRootFn, wantTargetRoots) {
			targetsOK = false
		}
		if targetsOK && verifyTargets != nil && !verifyTargets(wCtx) {
			targetsOK = false
		}

		b.mu.Lock()
		q = b.pendingBySess[sid]
		idx = slices.IndexFunc(q, func(item *approvalWaiter) bool {
			return item == w && item.req.ID == wantID
		})
		if idx < 0 || q[idx].prepare != nil || q[idx].ctx.Err() != nil {
			b.mu.Unlock()
			return false
		}
		routeDrifted := w.epoch != b.sessionEpoch[sid] ||
			wantRouteEpoch != b.sessionEpoch[sid] ||
			(wantHasSnap && hasSnap && !wantAuthSnap.RouteEqual(curSnap)) ||
			(!wantHasSnap && curAuthKey != "" && wantAuthKey != "" && curAuthKey != wantAuthKey)
		if routeDrifted {
			b.removeLocked(sid, q, idx)
			b.clearReusableGrantsLocked(sid)
			if b.grantEpoch == nil {
				b.grantEpoch = make(map[string]uint64)
			}
			b.grantEpoch[sid]++
			if b.scopeEpoch == nil {
				b.scopeEpoch = make(map[string]uint64)
			}
			b.scopeEpoch[sid]++
			if b.sessionEpoch == nil {
				b.sessionEpoch = make(map[string]uint64)
			}
			b.sessionEpoch[sid]++
			select {
			case w.ch <- DecisionDeny:
			default:
			}
			b.mu.Unlock()
			b.notify()
			return dec != DecisionAllowSession
		}
		if !planOK {
			b.removeLocked(sid, q, idx)
			select {
			case w.ch <- DecisionDeny:
			default:
			}
			b.mu.Unlock()
			b.notify()
			return false
		}
		if !targetsOK {
			b.removeLocked(sid, q, idx)
			b.clearReusableGrantsLocked(sid)
			if b.grantEpoch == nil {
				b.grantEpoch = make(map[string]uint64)
			}
			b.grantEpoch[sid]++
			select {
			case w.ch <- DecisionDeny:
			default:
			}
			b.mu.Unlock()
			b.notify()
			return dec != DecisionAllowSession
		}
		scopeDrifted := w.scopeEpoch != b.scopeEpoch[sid] ||
			wantScopeEpoch != b.scopeEpoch[sid] ||
			(wantHasSnap && hasSnap && !wantAuthSnap.ScopeEqual(curSnap))
		if scopeDrifted {
			b.clearReusableGrantsLocked(sid)
			if b.grantEpoch == nil {
				b.grantEpoch = make(map[string]uint64)
			}
			b.grantEpoch[sid]++
			if b.scopeEpoch == nil {
				b.scopeEpoch = make(map[string]uint64)
			}
			if b.scopeEpoch[sid] == wantScopeEpoch {
				b.scopeEpoch[sid]++
			}
			if dec == DecisionAllowSession {
				b.removeLocked(sid, q, idx)
				select {
				case w.ch <- DecisionDeny:
				default:
				}
				b.mu.Unlock()
				b.notify()
				return false
			}
		}
	}
	if dec == DecisionAllowSession && w.req.Command != nil {
		currentID := w.req.ID
		b.mu.Unlock()
		return b.RememberCommand(sid, currentID, false)
	}
	if dec == DecisionAllowOnce && w.req.Grant != nil && w.req.Grant.IsGitWrite() {
		currentID := w.req.ID
		b.mu.Unlock()
		return b.confirmCommand(sid, currentID, dec, false)
	}
	if dec == DecisionAllowSession && !w.req.AllowsCategoryGrant() || dec != DecisionDeny && w.req.Command != nil && (!w.req.Command.Complete() || dec != DecisionAllowOnce) {
		b.mu.Unlock()
		return false
	}
	b.removeLocked(sid, q, idx)
	if dec == DecisionAllowSession {
		if w.epoch == b.sessionEpoch[sid] && w.scopeEpoch == b.scopeEpoch[sid] {
			if b.sessionApproved == nil {
				b.sessionApproved = make(map[string]map[string]bool)
			}
			if b.sessionApproved[sid] == nil {
				b.sessionApproved[sid] = make(map[string]bool)
			}
			b.sessionApproved[sid][w.req.Category] = true
			if w.hasAuthSnap {
				if b.sessionApprovedSnap == nil {
					b.sessionApprovedSnap = make(map[string]map[string]AuthoritySnapshot)
				}
				if b.sessionApprovedSnap[sid] == nil {
					b.sessionApprovedSnap[sid] = make(map[string]AuthoritySnapshot)
				}
				b.sessionApprovedSnap[sid][w.req.Category] = w.authSnap
			}
			if w.authKey != "" {
				if b.sessionApprovedKey == nil {
					b.sessionApprovedKey = make(map[string]map[string]string)
				}
				if b.sessionApprovedKey[sid] == nil {
					b.sessionApprovedKey[sid] = make(map[string]string)
				}
				b.sessionApprovedKey[sid][w.req.Category] = w.authKey
			}
			if len(w.targetRoots) > 0 {
				if b.sessionApprovedRoots == nil {
					b.sessionApprovedRoots = make(map[string]map[string][]engine.RootIdentity)
				}
				if b.sessionApprovedRoots[sid] == nil {
					b.sessionApprovedRoots[sid] = make(map[string][]engine.RootIdentity)
				}
				b.sessionApprovedRoots[sid][w.req.Category] = slices.Clone(w.targetRoots)
			}
		}
	}
	select {
	case w.ch <- dec:
	default:
	}
	b.mu.Unlock()
	b.notify()
	return true
}

func (b *ApprovalBroker) clearReusableGrantsLocked(sessionID string) {
	delete(b.grants, sessionID)
	delete(b.grantTargetRoots, sessionID)
	delete(b.sessionApproved, sessionID)
	delete(b.sessionApprovedKey, sessionID)
	delete(b.sessionApprovedSnap, sessionID)
	delete(b.sessionApprovedRoots, sessionID)
}

// Close permanently shuts down the broker, denying/canceling and draining
// every pending approval and question across all sessions (including orphan
// session IDs never registered in a Manager) and rejecting any future requests.
func (b *ApprovalBroker) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.closed = true
	hadAny := len(b.pendingBySess) > 0 || len(b.questionsBySess) > 0
	if b.grantEpoch == nil {
		b.grantEpoch = make(map[string]uint64)
	}
	if b.scopeEpoch == nil {
		b.scopeEpoch = make(map[string]uint64)
	}
	if b.sessionEpoch == nil {
		b.sessionEpoch = make(map[string]uint64)
	}
	seenSids := make(map[string]bool)
	for sid, q := range b.pendingBySess {
		seenSids[sid] = true
		for _, w := range q {
			select {
			case w.ch <- DecisionDeny:
			default:
			}
		}
		delete(b.pendingBySess, sid)
	}
	for sid, q := range b.questionsBySess {
		seenSids[sid] = true
		for _, qw := range q {
			select {
			case qw.ch <- "":
			default:
			}
		}
		delete(b.questionsBySess, sid)
	}
	for sid := range b.sessionApproved {
		seenSids[sid] = true
	}
	for sid := range b.grants {
		seenSids[sid] = true
	}
	for sid := range b.grantEpoch {
		seenSids[sid] = true
	}
	for sid := range b.scopeEpoch {
		seenSids[sid] = true
	}
	for sid := range b.sessionEpoch {
		seenSids[sid] = true
	}
	clear(b.sessionApproved)
	clear(b.sessionApprovedKey)
	clear(b.sessionApprovedSnap)
	clear(b.sessionApprovedRoots)
	clear(b.grants)
	clear(b.grantTargetRoots)
	for sid := range seenSids {
		b.grantEpoch[sid]++
		b.scopeEpoch[sid]++
		b.sessionEpoch[sid]++
	}
	b.mu.Unlock()
	if hadAny {
		b.notify()
	}
}

func (b *ApprovalBroker) clearSessionLockedNoNotify(sessionID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	for _, w := range b.pendingBySess[sessionID] {
		select {
		case w.ch <- DecisionDeny:
		default:
		}
	}
	delete(b.pendingBySess, sessionID)
	for _, qw := range b.questionsBySess[sessionID] {
		select {
		case qw.ch <- "":
		default:
		}
	}
	delete(b.questionsBySess, sessionID)
	b.clearReusableGrantsLocked(sessionID)
	if b.grantEpoch == nil {
		b.grantEpoch = make(map[string]uint64)
	}
	b.grantEpoch[sessionID]++
	if b.scopeEpoch == nil {
		b.scopeEpoch = make(map[string]uint64)
	}
	b.scopeEpoch[sessionID]++
	if b.sessionEpoch == nil {
		b.sessionEpoch = make(map[string]uint64)
	}
	b.sessionEpoch[sessionID]++
	b.mu.Unlock()
}

// RevokeSessionGrants revokes both saved command grants and category-level
// sessionApproved grants for sessionID and advances both grantEpoch AND
// scopeEpoch without advancing sessionEpoch, so already-displayed one-time
// command cards under the same route remain answerable while reusable grants
// and stale AllowSession/RememberCommand clicks on older cards are blocked
// (e.g. after ScopeRoot or FollowActiveFile changes, including round-trips).
func (b *ApprovalBroker) RevokeSessionGrants(sessionID string) {
	if b == nil || sessionID == "" {
		return
	}
	b.mu.Lock()
	had := len(b.grants[sessionID]) > 0 || len(b.sessionApproved[sessionID]) > 0
	b.clearReusableGrantsLocked(sessionID)
	if b.grantEpoch == nil {
		b.grantEpoch = make(map[string]uint64)
	}
	b.grantEpoch[sessionID]++
	if b.scopeEpoch == nil {
		b.scopeEpoch = make(map[string]uint64)
	}
	b.scopeEpoch[sessionID]++
	b.mu.Unlock()
	if had {
		b.notify()
	}
}

// InvalidateSessionAuthority atomically revokes both command grants AND
// category-level sessionApproved grants for sessionID and advances grantEpoch,
// scopeEpoch, AND sessionEpoch so any pending approval card opened under an
// earlier backend, model, instance, ContextEpoch, worktree, or tightened policy
// can NEVER approve or grant permissions into the new authority epoch.
func (b *ApprovalBroker) InvalidateSessionAuthority(sessionID string) {
	if b == nil || sessionID == "" {
		return
	}
	b.mu.Lock()
	had := len(b.grants[sessionID]) > 0 || len(b.sessionApproved[sessionID]) > 0 || len(b.pendingBySess[sessionID]) > 0
	b.clearReusableGrantsLocked(sessionID)
	if b.grantEpoch == nil {
		b.grantEpoch = make(map[string]uint64)
	}
	b.grantEpoch[sessionID]++
	if b.scopeEpoch == nil {
		b.scopeEpoch = make(map[string]uint64)
	}
	b.scopeEpoch[sessionID]++
	if b.sessionEpoch == nil {
		b.sessionEpoch = make(map[string]uint64)
	}
	b.sessionEpoch[sessionID]++
	b.mu.Unlock()
	if had {
		b.notify()
	}
}

// ClearSession removes any session-scoped approval grants, advances the session
// approval epoch, and cancels pending approvals or interactive questions when a
// session is deleted or rebound to a different worktree instance.
func (b *ApprovalBroker) ClearSession(sessionID string) {
	if b == nil {
		return
	}
	b.clearSessionLockedNoNotify(sessionID)
	b.notify()
}

// PendingQuestion returns a copy of the pending interactive question for
// sessionID, preferring the first non-snoozed question and falling back to a
// snoozed question only when all pending questions for sessionID are snoozed.
func (b *ApprovalBroker) PendingQuestion(sessionID string) *PendingQuestion {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	q := b.questionsBySess[sessionID]
	if len(q) == 0 {
		return nil
	}
	now := time.Now()
	var fallback *questionWaiter
	for _, qw := range q {
		if !refreshSnooze(&qw.req.Snoozed, &qw.req.SnoozedUntil, now) {
			cp := qw.req.clone()
			return &cp
		}
		if fallback == nil {
			fallback = qw
		}
	}
	if fallback == nil {
		return nil
	}
	cp := fallback.req.clone()
	return &cp
}

// AnyPendingQuestion returns the oldest non-snoozed pending question across
// all sessions, or nil when no non-snoozed questions remain.
func (b *ApprovalBroker) AnyPendingQuestion() *PendingQuestion {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	var oldest *questionWaiter
	for _, q := range b.questionsBySess {
		for _, qw := range q {
			if refreshSnooze(&qw.req.Snoozed, &qw.req.SnoozedUntil, now) {
				continue
			}
			if oldest == nil || qw.req.RequestedAt.Before(oldest.req.RequestedAt) ||
				(qw.req.RequestedAt.Equal(oldest.req.RequestedAt) && qw.req.ID < oldest.req.ID) {
				oldest = qw
			}
		}
	}
	if oldest == nil {
		return nil
	}
	cp := oldest.req.clone()
	return &cp
}

// AllPendingQuestions returns all pending questions across all sessions sorted
// by RequestedAt ascending, including snoozed ones (with Snoozed: true) so real
// blocking counts never drop.
func (b *ApprovalBroker) AllPendingQuestions() []PendingQuestion {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	var out []PendingQuestion
	for _, q := range b.questionsBySess {
		for _, qw := range q {
			refreshSnooze(&qw.req.Snoozed, &qw.req.SnoozedUntil, now)
			out = append(out, qw.req.clone())
		}
	}
	slices.SortFunc(out, func(a, b PendingQuestion) int {
		if c := a.RequestedAt.Compare(b.RequestedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// RequestQuestion blocks until the user answers the interactive question card
// for sessionID or ctx cancels.
func (b *ApprovalBroker) RequestQuestion(ctx context.Context, req PendingQuestion) (string, error) {
	if b == nil {
		return "", errors.New("交互式追问服务未初始化")
	}
	if err := ctx.Err(); err != nil {
		return "", errors.New("操作已取消")
	}
	req = req.clone()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return "", context.Canceled
	}
	if b.questionsBySess == nil {
		b.questionsBySess = make(map[string][]*questionWaiter)
	}
	if b.usedQuestionIDs == nil {
		b.usedQuestionIDs = make(map[string]bool)
	}
	id := strings.TrimSpace(req.ID)
	if id == "" || b.usedQuestionIDs[id] {
		for {
			b.seq++
			id = fmt.Sprintf("q-%d", b.seq)
			if !b.usedQuestionIDs[id] {
				break
			}
		}
	}
	b.usedQuestionIDs[id] = true
	req.ID = id
	if req.RequestedAt.IsZero() {
		req.RequestedAt = time.Now()
	}
	req.Snoozed = false
	req.SnoozedUntil = time.Time{}
	qw := &questionWaiter{
		ctx: ctx,
		req: req,
		ch:  make(chan string, 1),
	}
	b.questionsBySess[req.SessionID] = append(b.questionsBySess[req.SessionID], qw)
	b.mu.Unlock()

	b.notify()

	select {
	case ans := <-qw.ch:
		ans = strings.TrimSpace(ans)
		if ans == "" {
			return "", errors.New("用户跳过了追问")
		}
		return ans, nil
	case <-ctx.Done():
		b.withdrawQuestion(qw)
		return "", errors.New("操作已取消")
	}
}

func (b *ApprovalBroker) withdrawQuestion(qw *questionWaiter) {
	b.mu.Lock()
	q := b.questionsBySess[qw.req.SessionID]
	removed := false
	if i := slices.Index(q, qw); i >= 0 {
		q = slices.Delete(q, i, i+1)
		if len(q) == 0 {
			delete(b.questionsBySess, qw.req.SessionID)
		} else {
			b.questionsBySess[qw.req.SessionID] = q
		}
		removed = true
	}
	b.mu.Unlock()
	if removed {
		b.notify()
	}
}

// ResolveQuestion delivers the user's selected option or custom answer to the
// head blocked interactive question card for sessionID.
func (b *ApprovalBroker) ResolveQuestion(sessionID, answer string) bool {
	return b.resolveQuestion(sessionID, "", answer)
}

// ResolveQuestionRequest resolves ONLY the pending question matching requestID
// for sessionID, returning false if the ID is stale or not found so a late
// click can never answer the next queued question by mistake.
func (b *ApprovalBroker) ResolveQuestionRequest(sessionID, requestID, answer string) bool {
	if strings.TrimSpace(requestID) == "" {
		return false
	}
	return b.resolveQuestion(sessionID, requestID, answer)
}

func (b *ApprovalBroker) resolveQuestion(sessionID, requestID, answer string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	q := b.questionsBySess[sessionID]
	if len(q) == 0 {
		b.mu.Unlock()
		return false
	}
	idx := 0
	if requestID != "" {
		idx = slices.IndexFunc(q, func(qw *questionWaiter) bool { return qw.req.ID == requestID })
		if idx < 0 {
			b.mu.Unlock()
			return false
		}
	} else {
		now := time.Now()
		for i, qw := range q {
			if !refreshSnooze(&qw.req.Snoozed, &qw.req.SnoozedUntil, now) {
				idx = i
				break
			}
		}
	}
	qw := q[idx]
	if qw.ctx != nil && qw.ctx.Err() != nil {
		b.mu.Unlock()
		return false
	}
	q = slices.Delete(q, idx, idx+1)
	if len(q) == 0 {
		delete(b.questionsBySess, sessionID)
	} else {
		b.questionsBySess[sessionID] = q
	}
	select {
	case qw.ch <- answer:
	default:
	}
	b.mu.Unlock()
	b.notify()
	return true
}

func (b *ApprovalBroker) notify() {
	if b.onChange != nil {
		b.onChange()
	}
}

// needsBuiltInApproval decides whether a direct tool call requires a Sticky
// Approval Card under ApprovalReview mode (per v2 spec:
//   - Read-only tools: NEVER prompt
//   - In-scope live-buffer edits (editor_edit, workspace_create_file, lsp_format):
//     write directly to buffer protected by Pre-Turn Checkpoint + Hunk review
//   - Commands/tests/debug/git writes/deletes/renames, OR writes outside ScopeRoot:
//     prompt via Sticky Approval Card!).
func needsBuiltInApproval(req TurnRequest, meta ToolMeta, targetPath string) (bool, string) {
	if meta.ReadOnly {
		return false, ""
	}
	if req.Approval == ApprovalBypass {
		return false, ""
	}
	// If user scoped this session to one root (e.g. "beta"), writing outside that root prompts unless Bypass!
	if scope := strings.TrimSpace(req.ScopeRoot); scope != "" && targetPath != "" {
		cleanScope := strings.Trim(path.Clean(strings.ReplaceAll(scope, "\\", "/")), "/")
		cleanSlash := strings.TrimPrefix(path.Clean(strings.ReplaceAll(targetPath, "\\", "/")), "./")
		cleanSlash = strings.TrimPrefix(cleanSlash, "/")
		if len(req.WorkspaceRoots) > 1 && (cleanSlash == ".." || strings.HasPrefix(cleanSlash, "../") || (!strings.HasPrefix(cleanSlash, cleanScope+"/") && cleanSlash != cleanScope)) {
			return true, fmt.Sprintf("目标路径 %s 超出当前限定作用域 (%s)", targetPath, scope)
		}
	}
	if req.Approval == ApprovalAuto {
		return false, ""
	}
	switch meta.CanonicalName {
	case "editor_edit", "workspace_create_file", "lsp_format":
		// Safe buffer-backed edits protected by Pre-Turn Checkpoint & Hunk ✓/✕ review.
		return false, ""
	case "go_test_run", "go_build", "go_vet", "go_profile":
		return true, "执行 Go 工具链命令"
	case "debug_launch", "debug_control", "debug_eval", "debug_toggle_breakpoint":
		return true, "控制 Delve 调试器"
	case "git_stage", "git_commit":
		return true, "修改 Git 暂存区或提交历史"
	case "workspace_delete_path", "workspace_rename_path":
		return true, "删除或重命名工作区文件"
	default:
		return true, "执行写操作"
	}
}

// isDeniedByDontAsk reports whether a high-impact tool should be silently
// rejected (without popping an approval card) under ApprovalReadOnly (dontAsk).
func isDeniedByDontAsk(req TurnRequest, meta ToolMeta, targetPath string) (bool, string) {
	if req.Approval != ApprovalReadOnly || meta.ReadOnly {
		return false, ""
	}
	if need, reason := needsBuiltInApproval(TurnRequest{
		Mode:           req.Mode,
		Approval:       ApprovalReview,
		ScopeRoot:      req.ScopeRoot,
		WorkspaceRoots: req.WorkspaceRoots,
	}, meta, targetPath); need {
		return true, fmt.Sprintf("当前权限为「不询问 (dontAsk)」，已自动拦截：%s", reason)
	}
	return false, ""
}
