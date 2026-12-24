package ai

import (
	"slices"
	"time"
)

// A conversation's agent process and the MCP servers it starts take about
// 200 MB. They are kept between messages only while the conversation is likely
// to go on; its next message starts a new process, which resumes it.
const (
	agentIdleTimeout = 10 * time.Minute // unused for this long: closed
	maxIdleAgents    = 3                // of one backend; the least recently used beyond it are closed
	agentIdleMin     = time.Minute      // but not before this, as a turn may be about to start
	agentIdleCheck   = time.Minute
)

// surplusAgents returns the processes to close, each once even if several
// sessions share it. idleSince reports false for a process that must be kept.
func surplusAgents[P comparable](procs map[string]P, idleSince func(P) (time.Time, bool), now time.Time) []P {
	type idleAgent struct {
		proc  P
		since time.Time
	}
	seen := make(map[P]bool, len(procs))
	var idle []idleAgent
	for _, p := range procs {
		if seen[p] {
			continue
		}
		seen[p] = true
		if since, ok := idleSince(p); ok {
			idle = append(idle, idleAgent{p, since})
		}
	}
	slices.SortFunc(idle, func(a, b idleAgent) int { return b.since.Compare(a.since) })
	var surplus []P
	for i, a := range idle {
		unused := now.Sub(a.since)
		if unused >= agentIdleTimeout || i >= maxIdleAgents && unused >= agentIdleMin {
			surplus = append(surplus, a.proc)
		}
	}
	return surplus
}

func (p *claudeSessionProc) touch() {
	p.turnMu.Lock()
	p.lastUsed = time.Now()
	p.turnMu.Unlock()
}

// idleSince returns when p was last used, and false while it is in use or if
// its conversation could not be resumed. A turn stays active while it waits
// for an approval or for background tasks.
func (p *claudeSessionProc) idleSince() (time.Time, bool) {
	if p == nil || p.getCLISessionID() == "" {
		return time.Time{}, false
	}
	p.pendingCtrlMu.Lock()
	controlled := len(p.pendingCtrl) > 0
	p.pendingCtrlMu.Unlock()
	p.turnMu.Lock()
	defer p.turnMu.Unlock()
	return p.lastUsed, !controlled && !p.turnActive
}

func (b *ClaudeCLIBackend) scheduleIdleCheckLocked() {
	if b.idleTimer == nil && len(b.procs) > 0 {
		b.idleTimer = time.AfterFunc(agentIdleCheck, b.closeIdleProcs)
	}
}

func (b *ClaudeCLIBackend) closeIdleProcs() {
	b.mu.Lock()
	b.idleTimer = nil
	surplus := surplusAgents(b.procs, (*claudeSessionProc).idleSince, time.Now())
	for id, p := range b.procs {
		if slices.Contains(surplus, p) {
			delete(b.procs, id)
		}
	}
	b.scheduleIdleCheckLocked()
	b.mu.Unlock()
	for _, p := range surplus {
		p.close()
	}
}

func (p *acpSessionProc) touch() {
	p.mu.Lock()
	p.lastUsed = time.Now()
	p.mu.Unlock()
}

// idleSince returns when p was last used, and false while it is in use or if
// its conversation could not be resumed.
func (p *acpSessionProc) idleSince() (time.Time, bool) {
	if p == nil {
		return time.Time{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastUsed, !p.opBusy && p.activeTurn == nil && (p.canLoadSession || !p.usedTurn)
}

func (b *ACPBackend) scheduleIdleCheckLocked() {
	if b.idleTimer == nil && (len(b.procs) > 0 || b.warmProc != nil) {
		b.idleTimer = time.AfterFunc(agentIdleCheck, b.closeIdleProcs)
	}
}

func (b *ACPBackend) closeIdleProcs() {
	b.mu.Lock()
	b.idleTimer = nil
	now := time.Now()
	surplus := surplusAgents(b.procs, (*acpSessionProc).idleSince, now)
	for id, p := range b.procs {
		if slices.Contains(surplus, p) {
			delete(b.procs, id)
		}
	}
	// The process started ahead of the first conversation may never get one.
	if since, ok := b.warmProc.idleSince(); ok && now.Sub(since) >= agentIdleTimeout {
		surplus = append(surplus, b.warmProc)
		b.warmProc = nil
	}
	b.scheduleIdleCheckLocked()
	b.mu.Unlock()
	for _, p := range surplus {
		p.close()
	}
}
