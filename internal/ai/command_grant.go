package ai

import (
	"context"
	"fmt"
	"slices"
	"time"

	"gode/internal/engine"
)

// Run read-only repository inspection on the request goroutine without
// holding the broker lock. A cancellation or revocation can still win.
func (b *ApprovalBroker) prepareCommand(w *approvalWaiter) (bool, error) {
	req := w.req
	b.mu.Lock()
	verifyRootFn := b.verifyRootIdentity
	wantTargetRoots := slices.Clone(w.targetRoots)
	b.mu.Unlock()
	var curSnap AuthoritySnapshot
	var hasSnap bool
	var curAuthKey string
	if w.hasAuthSnap || w.authKey != "" {
		curSnap, hasSnap, curAuthKey = b.currentAuthority(req.SessionID)
	}
	planOK := true
	if req.ValidatePlan != nil {
		planOK = req.ValidatePlan(w.ctx)
	}
	targetsOK := true
	if len(wantTargetRoots) > 0 && !verifyRootIdentities(verifyRootFn, wantTargetRoots) {
		targetsOK = false
	}
	if targetsOK && req.VerifyTargets != nil && !req.VerifyTargets(w.ctx) {
		targetsOK = false
	}
	var grant *CommandGrant
	if planOK && targetsOK {
		grant = verifiedCommandGrant(w.ctx, req)
		if grant != nil && b.grantAllowed != nil && !b.grantAllowed(req) {
			grant = nil
		}
	}
	b.mu.Lock()
	q := b.pendingBySess[req.SessionID]
	if len(q) == 0 || q[0] != w {
		b.mu.Unlock()
		return false, context.Canceled
	}
	if err := w.ctx.Err(); err != nil {
		b.removeLocked(req.SessionID, q, 0)
		b.mu.Unlock()
		b.notify()
		return false, err
	}
	routeValid := w.epoch == b.sessionEpoch[req.SessionID] &&
		(!w.hasAuthSnap || !hasSnap || w.authSnap.RouteEqual(curSnap)) &&
		(w.hasAuthSnap || curAuthKey == "" || w.authKey == "" || curAuthKey == w.authKey)
	scopeValid := w.scopeEpoch == b.scopeEpoch[req.SessionID] &&
		(!w.hasAuthSnap || !hasSnap || w.authSnap.ScopeEqual(curSnap))
	grantValid := routeValid && scopeValid && planOK && targetsOK
	if grantValid && grant != nil && b.matchLocked(req.SessionID, *grant, wantTargetRoots) {
		b.removeLocked(req.SessionID, q, 0)
		b.mu.Unlock()
		b.notify()
		return true, nil
	}
	if !grantValid {
		grant = nil
	}
	w.req.Grant = grant
	w.prepare = nil
	b.mu.Unlock()
	return false, nil
}

func (b *ApprovalBroker) matchLocked(session string, g CommandGrant, targetRoots []engine.RootIdentity) bool {
	return slices.ContainsFunc(b.grants[session], func(current CommandGrant) bool {
		if !current.same(g) {
			return false
		}
		if b.grantTargetRoots == nil {
			return len(targetRoots) == 0
		}
		savedRoots := b.grantTargetRoots[session][current.ID]
		return rootIdentitiesMatch(savedRoots, targetRoots)
	})
}

func (b *ApprovalBroker) rememberLocked(session string, g CommandGrant, targetRoots []engine.RootIdentity) {
	if b.matchLocked(session, g, targetRoots) {
		return
	}
	b.seq++
	g.ID = fmt.Sprintf("grant-%d", b.seq)
	b.grants[session] = append(b.grants[session], g)
	if len(targetRoots) > 0 {
		if b.grantTargetRoots == nil {
			b.grantTargetRoots = make(map[string]map[string][]engine.RootIdentity)
		}
		if b.grantTargetRoots[session] == nil {
			b.grantTargetRoots[session] = make(map[string][]engine.RootIdentity)
		}
		b.grantTargetRoots[session][g.ID] = slices.Clone(targetRoots)
	}
}

// RememberCommand handles only the displayed request. Revalidate the branch,
// paths and staged files before granting. The provider always receives a
// one-shot reply, even when the user remembers two Git operations locally.
func (b *ApprovalBroker) RememberCommand(session, id string, includePair bool) bool {
	return b.confirmCommand(session, id, DecisionAllowSession, includePair)
}

// A one-time Git approval displays a file list, too. If that list changed
// while the user was reading it, replace the card and require a fresh click.
func (b *ApprovalBroker) confirmCommand(session, id string, dec ApprovalDecision, includePair bool) bool {
	if b == nil || session == "" || id == "" {
		return false
	}
	b.mu.Lock()
	q := b.pendingBySess[session]
	if len(q) == 0 || q[0].req.ID != id || q[0].req.Grant == nil || q[0].ctx.Err() != nil {
		b.mu.Unlock()
		return false
	}
	w, epoch, sessEpoch := q[0], b.grantEpoch[session], b.sessionEpoch[session]
	if w.epoch != sessEpoch {
		b.removeLocked(session, q, 0)
		select {
		case w.ch <- DecisionDeny:
		default:
		}
		b.mu.Unlock()
		b.notify()
		return false
	}
	if dec == DecisionAllowSession && w.scopeEpoch != b.scopeEpoch[session] {
		b.removeLocked(session, q, 0)
		b.clearReusableGrantsLocked(session)
		select {
		case w.ch <- DecisionDeny:
		default:
		}
		b.mu.Unlock()
		b.notify()
		return false
	}
	req := w.req.clone()
	wantScopeEpoch := w.scopeEpoch
	wantAuthSnap := w.authSnap
	wantHasSnap := w.hasAuthSnap
	wantAuthKey := w.authKey
	wantTargetRoots := slices.Clone(w.targetRoots)
	validatePlan := w.req.ValidatePlan
	verifyTargets := w.req.VerifyTargets
	verifyRootFn := b.verifyRootIdentity
	b.mu.Unlock()
	if includePair && !req.Grant.IsGitWrite() {
		return false
	}
	var curSnap AuthoritySnapshot
	var hasSnap bool
	var curAuthKey string
	if wantHasSnap || wantAuthKey != "" {
		curSnap, hasSnap, curAuthKey = b.currentAuthority(session)
	}
	planOK := true
	if validatePlan != nil {
		planOK = validatePlan(w.ctx)
	}
	targetsOK := true
	if len(wantTargetRoots) > 0 && !verifyRootIdentities(verifyRootFn, wantTargetRoots) {
		targetsOK = false
	}
	if targetsOK && verifyTargets != nil && !verifyTargets(w.ctx) {
		targetsOK = false
	}
	var fresh *CommandGrant
	if planOK && targetsOK {
		fresh = verifiedCommandGrant(w.ctx, req)
		if fresh != nil && b.grantAllowed != nil && !b.grantAllowed(req) {
			fresh = nil
		}
	}
	b.mu.Lock()
	q = b.pendingBySess[session]
	if len(q) == 0 || q[0] != w || w.req.ID != id || w.ctx.Err() != nil {
		b.mu.Unlock()
		return false
	}
	routeDrifted := sessEpoch != b.sessionEpoch[session] ||
		w.epoch != b.sessionEpoch[session] ||
		(wantHasSnap && hasSnap && !wantAuthSnap.RouteEqual(curSnap)) ||
		(!wantHasSnap && curAuthKey != "" && wantAuthKey != "" && curAuthKey != wantAuthKey)
	if routeDrifted {
		b.removeLocked(session, q, 0)
		b.clearReusableGrantsLocked(session)
		if b.grantEpoch == nil {
			b.grantEpoch = make(map[string]uint64)
		}
		b.grantEpoch[session]++
		if b.scopeEpoch == nil {
			b.scopeEpoch = make(map[string]uint64)
		}
		b.scopeEpoch[session]++
		if b.sessionEpoch == nil {
			b.sessionEpoch = make(map[string]uint64)
		}
		b.sessionEpoch[session]++
		select {
		case w.ch <- DecisionDeny:
		default:
		}
		b.mu.Unlock()
		b.notify()
		return false
	}
	scopeDrifted := w.scopeEpoch != b.scopeEpoch[session] ||
		wantScopeEpoch != b.scopeEpoch[session] ||
		(wantHasSnap && hasSnap && !wantAuthSnap.ScopeEqual(curSnap))
	if dec == DecisionAllowSession && scopeDrifted {
		b.removeLocked(session, q, 0)
		b.clearReusableGrantsLocked(session)
		if b.grantEpoch == nil {
			b.grantEpoch = make(map[string]uint64)
		}
		b.grantEpoch[session]++
		if b.scopeEpoch == nil {
			b.scopeEpoch = make(map[string]uint64)
		}
		if b.scopeEpoch[session] == wantScopeEpoch {
			b.scopeEpoch[session]++
		}
		select {
		case w.ch <- DecisionDeny:
		default:
		}
		b.mu.Unlock()
		b.notify()
		return false
	}
	if !planOK || !targetsOK {
		b.removeLocked(session, q, 0)
		if !targetsOK {
			b.clearReusableGrantsLocked(session)
			if b.grantEpoch == nil {
				b.grantEpoch = make(map[string]uint64)
			}
			b.grantEpoch[session]++
		}
		select {
		case w.ch <- DecisionDeny:
		default:
		}
		b.mu.Unlock()
		b.notify()
		return false
	}
	if epoch != b.grantEpoch[session] {
		b.mu.Unlock()
		return false
	}
	if scopeDrifted {
		b.clearReusableGrantsLocked(session)
		if b.grantEpoch == nil {
			b.grantEpoch = make(map[string]uint64)
		}
		b.grantEpoch[session]++
		if b.scopeEpoch == nil {
			b.scopeEpoch = make(map[string]uint64)
		}
		if b.scopeEpoch[session] == wantScopeEpoch {
			b.scopeEpoch[session]++
		}
	}
	if fresh == nil || !fresh.same(*req.Grant) {
		b.seq++
		w.req.ID = fmt.Sprintf("appr-%d", b.seq)
		w.req.Grant = fresh
		w.req.Snoozed = false
		w.req.SnoozedUntil = time.Time{}
		b.mu.Unlock()
		b.notify()
		return false
	}
	if dec == DecisionAllowSession {
		b.rememberLocked(session, *fresh, wantTargetRoots)
	}
	if dec == DecisionAllowSession && includePair {
		other := *fresh
		if other.Kind == GrantGitAdd {
			other.Kind = GrantGitCommit
		} else {
			other.Kind = GrantGitAdd
		}
		b.rememberLocked(session, other, wantTargetRoots)
	}
	b.removeLocked(session, q, 0)
	w.ch <- DecisionAllowOnce
	b.mu.Unlock()
	b.notify()
	return true
}

// CommandGrantSummary is used on every composer frame. Only the management
// dialog needs copies of the potentially long file lists.
func (b *ApprovalBroker) CommandGrantSummary(session string) (count int, project, command string) {
	if b == nil {
		return 0, "", ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rules := b.grants[session]
	if len(rules) == 0 {
		return 0, "", ""
	}
	first := rules[0]
	command = first.Command
	if first.IsGitWrite() {
		command = first.Kind
	}
	return len(rules), first.Project, command
}

func (b *ApprovalBroker) CommandGrants(session string) []CommandGrant {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []CommandGrant
	for _, g := range b.grants[session] {
		out = append(out, g.clone())
	}
	return out
}

func (b *ApprovalBroker) RevokeCommandGrant(session, id string) bool {
	if b == nil || id == "" {
		return false
	}
	b.mu.Lock()
	rules := b.grants[session]
	i := slices.IndexFunc(rules, func(g CommandGrant) bool { return g.ID == id })
	if i < 0 {
		b.mu.Unlock()
		return false
	}
	b.grants[session] = slices.Delete(rules, i, i+1)
	if b.grantTargetRoots != nil && b.grantTargetRoots[session] != nil {
		delete(b.grantTargetRoots[session], id)
	}
	b.grantEpoch[session]++
	b.mu.Unlock()
	b.notify()
	return true
}

func (b *ApprovalBroker) RevokeCommandGrants(session string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	had := len(b.grants[session]) > 0
	delete(b.grants, session)
	delete(b.grantTargetRoots, session)
	b.grantEpoch[session]++
	b.mu.Unlock()
	if had {
		b.notify()
	}
}

// A command from a previous provider, a detached root, or a root attached
// after the active turn was admitted must never inherit permissions just
// because its display name or directory alias was reused.
func (m *Manager) commandGrantAllowed(p PendingApproval) bool {
	m.mu.RLock()
	rt := m.sessions[p.SessionID]
	valid := rt != nil && rt.Session != nil && !rt.scheduled && rt.Session.Mode != ModeAsk && rt.Session.Mode != ModePlan &&
		rt.Session.Approval != ApprovalReadOnly && (p.backendID == "" || rt.Session.BackendID == p.backendID)
	m.mu.RUnlock()
	if !valid || m.eng == nil || p.Command == nil {
		return false
	}
	activeScope, hasActiveScope := m.ActiveTurnScopeBinding(p.SessionID)
	if hasActiveScope && activeScope.Captured {
		if activeScope.EngineRef != nil && activeScope.EngineRef != m.eng {
			return false
		}
		for _, tr := range p.TargetRoots {
			if err := activeScope.AuthorizeVisibleTarget(tr); err != nil {
				return false
			}
			if err := m.eng.VerifyRootIdentity(tr); err != nil {
				return false
			}
		}
		var targetMounted, launchMounted bool
		for _, root := range activeScope.VisibleRoots() {
			if err := m.eng.VerifyRootIdentity(root); err != nil {
				continue
			}
			dir := realCommandPath(root.RawDir)
			if dir == "" {
				dir = realCommandPath(root.CanonDir)
			}
			if root.RootID == p.Command.Project && dir == p.Command.workspaceRoot {
				targetMounted = true
			}
			if localTo(dir, p.Command.launchPath) {
				launchMounted = true
			}
		}
		return targetMounted && launchMounted
	}
	var targetMounted, launchMounted bool
	for _, root := range m.eng.WorkspaceRoots() {
		dir := realCommandPath(root.Dir)
		if root.Name == p.Command.Project && dir == p.Command.workspaceRoot {
			targetMounted = true
		}
		if localTo(dir, p.Command.launchPath) {
			launchMounted = true
		}
	}
	return targetMounted && launchMounted
}
