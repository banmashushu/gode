package ai

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"gode/internal/engine"
)

// TurnRoute captures the immutable execution identity frozen when a turn batch
// is admitted. Every read tool, write tool, approval check, steered follow-up,
// and outbound transport request in that turn validates against this exact route.
type TurnRoute struct {
	SessionID    string
	SessionEpoch uint64
	DelEpoch     uint64
	TurnEpoch    uint64
	BatchSeq     uint64

	BackendID    string
	BackendKind  BackendKind
	BackendInst  Backend
	BackendGen   uint64
	Model        string
	ContextEpoch uint64
	ScopeEpoch   uint64

	Scope        ScopeBinding
	FrozenPolicy SessionPolicyState
}

// TurnGuard enforces a TurnRoute uniformly across read tools, write tools,
// steered follow-ups, and outbound HTTP transport calls without holding locks
// across I/O.
type TurnGuard struct {
	manager         *Manager
	eng             *engine.Engine
	rt              *SessionRuntime
	session         *Session
	route           TurnRoute
	cancel          context.CancelFunc
	beforeToolWrite func(sessionID, toolName string, resolvedPaths []string) error
}

func newTurnGuard(
	m *Manager,
	eng *engine.Engine,
	rt *SessionRuntime,
	session *Session,
	route TurnRoute,
	cancel context.CancelFunc,
	beforeToolWrite func(sessionID, toolName string, resolvedPaths []string) error,
) *TurnGuard {
	route.Scope = route.Scope.Clone()
	return &TurnGuard{
		manager:         m,
		eng:             eng,
		rt:              rt,
		session:         session,
		route:           route,
		cancel:          cancel,
		beforeToolWrite: beforeToolWrite,
	}
}

// Route returns a copy of the frozen TurnRoute (including cloned ScopeBinding).
func (g *TurnGuard) Route() TurnRoute {
	if g == nil {
		return TurnRoute{}
	}
	cp := g.route
	cp.Scope = cp.Scope.Clone()
	return cp
}

// ScopeBinding returns a deep-cloned copy of the frozen ScopeBinding admitted
// for this turn.
func (g *TurnGuard) ScopeBinding() ScopeBinding {
	if g == nil {
		return ScopeBinding{}
	}
	return g.route.Scope.Clone()
}

// VisibleRoots returns a cloned copy of the workspace roots frozen as visible
// when this turn was admitted.
func (g *TurnGuard) VisibleRoots() []engine.RootIdentity {
	if g == nil {
		return nil
	}
	return g.route.Scope.VisibleRoots()
}

func (g *TurnGuard) resolveEngine(eng *engine.Engine) *engine.Engine {
	if eng != nil {
		return eng
	}
	if g == nil {
		return nil
	}
	if g.eng != nil {
		return g.eng
	}
	if g.route.Scope.EngineRef != nil {
		return g.route.Scope.EngineRef
	}
	if g.manager != nil {
		g.manager.mu.RLock()
		fallback := g.manager.eng
		g.manager.mu.RUnlock()
		return fallback
	}
	return nil
}

// AuthorizeTargetRoot proves that the turn route is still valid, target
// belonged to this turn's immutable VisibleAtAdmission root set, AND both the
// admitted root registration and target's physical/Git identity remain intact.
func (g *TurnGuard) AuthorizeTargetRoot(eng *engine.Engine, target engine.RootIdentity, requireWritable bool) error {
	if err := g.CheckRoute(requireWritable); err != nil {
		if g != nil && g.cancel != nil && !requireWritable && (errors.Is(err, ErrSessionPolicyDrift) || errors.Is(err, ErrSessionReplaced) || errors.Is(err, ErrManagerClosed)) {
			g.cancel()
		}
		return err
	}
	checkEng := g.resolveEngine(eng)
	if g != nil && g.route.Scope.Captured {
		if g.route.Scope.EngineRef != nil && checkEng != nil && g.route.Scope.EngineRef != checkEng {
			return fmt.Errorf("%w: target engine instance does not match admitted turn engine", ErrSessionPolicyDrift)
		}
		matched, ok := g.route.Scope.MatchVisibleTarget(target)
		if !ok {
			return fmt.Errorf("%w: target workspace root %q was not visible when this turn was admitted", ErrSessionPolicyDrift, target.RootID)
		}
		if err := checkEng.VerifyRootIdentity(matched); err != nil {
			return fmt.Errorf("%w: admitted workspace root %q identity changed: %v", ErrSessionPolicyDrift, matched.RootID, err)
		}
	}
	if err := checkEng.VerifyRootIdentity(target); err != nil {
		return fmt.Errorf("%w: target workspace root %q identity changed: %v", ErrSessionPolicyDrift, target.RootID, err)
	}
	return nil
}

// AuthorizePath resolves the owning workspace root for targetPath (virtual
// alias, relative, or absolute path), proves that root was visible when this
// turn was admitted (rejecting late-attached, removed-and-reattached, replaced,
// or nested late-attached roots), and verifies physical path containment.
func (g *TurnGuard) AuthorizePath(eng *engine.Engine, targetPath string, preserveLeaf bool, requireWritable bool) (engine.RootIdentity, error) {
	if err := g.CheckRoute(requireWritable); err != nil {
		if g != nil && g.cancel != nil && !requireWritable && (errors.Is(err, ErrSessionPolicyDrift) || errors.Is(err, ErrSessionReplaced) || errors.Is(err, ErrManagerClosed)) {
			g.cancel()
		}
		return engine.RootIdentity{}, err
	}
	checkEng := g.resolveEngine(eng)
	if checkEng == nil {
		return engine.RootIdentity{}, errors.New("workspace engine unavailable")
	}
	if targetPath == "" {
		return engine.RootIdentity{}, errors.New("target path is empty")
	}
	targetRoot, err := checkEng.CaptureRootIdentityForPath(targetPath)
	if err != nil {
		return engine.RootIdentity{}, fmt.Errorf("%w: target path %q cannot be authorized: %v", ErrSessionPolicyDrift, targetPath, err)
	}
	if err := g.AuthorizeTargetRoot(checkEng, targetRoot, requireWritable); err != nil {
		return engine.RootIdentity{}, err
	}
	if preserveLeaf {
		if err := checkEng.VerifyLeafPathInRootIdentity(targetPath, targetRoot); err != nil {
			return engine.RootIdentity{}, fmt.Errorf("%w: target path %q failed containment verification: %v", ErrSessionPolicyDrift, targetPath, err)
		}
	} else {
		if err := checkEng.VerifyPathInRootIdentity(targetPath, targetRoot); err != nil {
			return engine.RootIdentity{}, fmt.Errorf("%w: target path %q failed containment verification: %v", ErrSessionPolicyDrift, targetPath, err)
		}
	}
	// Reject nested late-attached roots even when targeted through a relative
	// or virtual path referencing an admitted ancestor root.
	absTarget := targetPath
	if !filepath.IsAbs(absTarget) {
		slash := filepath.ToSlash(strings.TrimPrefix(targetPath, "./"))
		if targetRoot.RootID != "" && (slash == targetRoot.RootID || slash == targetRoot.RootID+"/.") {
			absTarget = targetRoot.RawDir
		} else if targetRoot.RootID != "" && strings.HasPrefix(slash, targetRoot.RootID+"/") && checkEng.IsMultiRoot() {
			rest := strings.TrimPrefix(slash, targetRoot.RootID+"/")
			absTarget = filepath.Join(targetRoot.RawDir, filepath.FromSlash(rest))
		} else {
			absTarget = filepath.Join(targetRoot.RawDir, filepath.FromSlash(slash))
		}
	}
	if ownerRoot, _, ok := checkEng.RootForAbsPath(absTarget); ok {
		ownerID, oErr := checkEng.CaptureRootIdentity(ownerRoot.Dir)
		if oErr != nil || !strictSameRootIdentity(targetRoot, ownerID) {
			return engine.RootIdentity{}, fmt.Errorf("%w: target path %q resolves inside unauthorized workspace root %q", ErrSessionPolicyDrift, targetPath, ownerRoot.Name)
		}
	}
	return targetRoot, nil
}

// CheckRoute verifies that the turn's frozen identity (session attachment,
// deletion epoch, turn epoch, backend ID/kind/instance/gen, effective model,
// ContextEpoch, workspace/worktree bindings, physical ScopeBinding roots, and
// cross-window committed policy) is still valid. Route validity applies to
// BOTH read-only and writable turns. When requireWritable is true,
// write-specific policy constraints (ScopeRoot, FollowActiveFile, ScopeEpoch,
// EffectiveRoot, ForceReadOnly, ModeAsk/ModePlan) are also enforced.
func (g *TurnGuard) CheckRoute(requireWritable bool) error {
	if g == nil || g.manager == nil {
		return nil
	}
	m := g.manager
	r := g.route

	if err := m.checkLiveExecutionPolicyRoute(r.SessionID, r.FrozenPolicy, requireWritable); err != nil {
		return err
	}

	if r.Scope.Captured {
		eng := g.eng
		if eng == nil {
			m.mu.RLock()
			eng = m.eng
			m.mu.RUnlock()
		}
		if err := r.Scope.Verify(eng); err != nil {
			isWT := r.FrozenPolicy.BoundIsWorktree ||
				r.FrozenPolicy.BoundWorktreeID != "" ||
				r.FrozenPolicy.BoundWorktreeGitDir != ""
			if !isWT && g.rt != nil {
				m.mu.RLock()
				isWT = g.rt.isolated
				m.mu.RUnlock()
			}
			if isWT {
				return fmt.Errorf("%w: %w: workspace root identity changed: %v", ErrWorktreeUnavailable, ErrSessionPolicyDrift, err)
			}
			return fmt.Errorf("%w: workspace root identity changed: %v", ErrSessionPolicyDrift, err)
		}
		if requireWritable && r.Scope.FollowActiveFile && eng != nil {
			m.mu.RLock()
			selectedFolder := m.selectedFolder
			m.mu.RUnlock()
			liveScope, err := m.captureScopeBinding(r.SessionID, r.Scope.ScopeRoot, true, r.Scope.ScopeEpoch, eng, selectedFolder)
			if err != nil {
				return fmt.Errorf("%w: active scope root unavailable: %v", ErrSessionPolicyDrift, err)
			}
			if !r.Scope.SameAllowedScope(liveScope) {
				return fmt.Errorf("%w: active file scope root changed from %q to %q", ErrSessionPolicyDrift, r.Scope.EffectiveRoot, liveScope.EffectiveRoot)
			}
		}
	}

	m.mu.RLock()
	err := g.checkLocalRouteLocked(requireWritable)
	m.mu.RUnlock()
	return err
}

// checkLocalRouteLocked verifies local in-memory route/policy invariants while
// caller ALREADY holds g.manager.mu (RLock or Lock). It NEVER acquires
// sessionFileCoord.mu or calls LatestEffectivePolicy, and copies all error
// formatting fields before returning.
func (g *TurnGuard) checkLocalRouteLocked(requireWritable bool) error {
	if g == nil || g.manager == nil {
		return nil
	}
	m := g.manager
	r := g.route
	if m.closed {
		return ErrManagerClosed
	}
	if g.rt != nil && (m.sessions[r.SessionID] != g.rt || g.rt.Session != g.session ||
		g.rt.sessionEpoch.Load() != r.SessionEpoch ||
		m.sessionDeleteEpoch[r.SessionID] != r.DelEpoch ||
		g.rt.turnEpoch != r.TurnEpoch) {
		return ErrSessionReplaced
	}
	if g.rt != nil && g.rt.cancelRequestedTurnEpoch == r.TurnEpoch {
		return context.Canceled
	}
	if r.BackendInst != nil && m.backends[r.BackendID] != r.BackendInst {
		return fmt.Errorf("%w: active turn backend instance %q replaced", ErrSessionPolicyDrift, r.BackendID)
	}
	if r.BackendID != "" && r.BackendInst != nil && m.backendGen[r.BackendID] != r.BackendGen {
		return fmt.Errorf("%w: active turn backend generation %q changed", ErrSessionPolicyDrift, r.BackendID)
	}
	if g.session != nil {
		sessBID := strings.TrimSpace(g.session.BackendID)
		if r.BackendID != "" && sessBID != "" && sessBID != r.BackendID {
			return fmt.Errorf("%w: active turn backend changed from %q to %q", ErrSessionPolicyDrift, r.BackendID, sessBID)
		}
		if (g.rt != nil && g.rt.contextChanged) || g.session.ContextEpoch != r.ContextEpoch {
			actualEpoch := g.session.ContextEpoch
			return fmt.Errorf("%w: active turn context epoch changed from %d to %d", ErrSessionPolicyDrift, r.ContextEpoch, actualEpoch)
		}
		if !sameEffectiveModel(r.Model, "") && !sameEffectiveModel(g.session.Model, r.Model) {
			actualModel := g.session.Model
			return fmt.Errorf("%w: active turn model changed from %q to %q", ErrSessionPolicyDrift, r.Model, actualModel)
		}
		if requireWritable {
			if g.session.ForceReadOnly {
				return fmt.Errorf("%w: session is now force read-only", ErrSessionPolicyDrift)
			}
			if g.session.Mode == ModeAsk || g.session.Mode == ModePlan {
				actualMode := g.session.Mode
				return fmt.Errorf("%w: session mode tightened to %s", ErrSessionPolicyDrift, actualMode)
			}
			if r.FrozenPolicy.Initialized {
				if g.session.ScopeRoot != r.FrozenPolicy.ScopeRoot {
					return fmt.Errorf("%w: active turn scope root changed", ErrSessionPolicyDrift)
				}
				if g.session.FollowActiveFile != r.FrozenPolicy.FollowActiveFile {
					return fmt.Errorf("%w: active turn follow-active-file changed", ErrSessionPolicyDrift)
				}
				if g.session.ScopeEpoch != r.ScopeEpoch {
					actualScopeEpoch := g.session.ScopeEpoch
					return fmt.Errorf("%w: active turn scope epoch changed from %d to %d", ErrSessionPolicyDrift, r.ScopeEpoch, actualScopeEpoch)
				}
			}
		}
	}
	return nil
}

// CheckRead validates the frozen route before any read-only tool executes.
// On route drift or deletion, it cancels the stale turn context.
func (g *TurnGuard) CheckRead() error {
	if err := g.CheckRoute(false); err != nil {
		if g != nil && g.cancel != nil && (errors.Is(err, ErrSessionPolicyDrift) || errors.Is(err, ErrSessionReplaced) || errors.Is(err, ErrManagerClosed)) {
			g.cancel()
		}
		return err
	}
	return nil
}

// CheckWrite validates the frozen route, writable policy, and external
// beforeToolWrite hook before any write tool executes (and again after approval).
func (g *TurnGuard) CheckWrite(toolName string, resolvedPaths []string) error {
	if err := g.CheckRoute(true); err != nil {
		return err
	}
	if g != nil && g.beforeToolWrite != nil {
		return g.beforeToolWrite(g.route.SessionID, toolName, resolvedPaths)
	}
	return nil
}

// CheckTransport validates the frozen route immediately before any outbound
// network request or redirect leaves this process.
func (g *TurnGuard) CheckTransport() error {
	if err := g.CheckRoute(false); err != nil {
		if g != nil && g.cancel != nil && (errors.Is(err, ErrSessionPolicyDrift) || errors.Is(err, ErrSessionReplaced) || errors.Is(err, ErrManagerClosed)) {
			g.cancel()
		}
		return err
	}
	return nil
}

// LivePolicySnapshot returns the authoritative policy snapshot after enforcing
// CheckRoute(requireWritable).
func (g *TurnGuard) LivePolicySnapshot(requireWritable bool) (SessionPolicyState, error) {
	if err := g.CheckRoute(requireWritable); err != nil {
		if g != nil && g.cancel != nil && !requireWritable && (errors.Is(err, ErrSessionPolicyDrift) || errors.Is(err, ErrSessionReplaced) || errors.Is(err, ErrManagerClosed)) {
			g.cancel()
		}
		return SessionPolicyState{}, err
	}
	if g == nil || g.manager == nil {
		return SessionPolicyState{}, nil
	}
	live, _ := g.manager.LatestEffectivePolicy(g.route.SessionID)
	return live, nil
}

type turnGuardCtxKey struct{}

func withTurnGuard(ctx context.Context, g *TurnGuard) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if g == nil {
		return ctx
	}
	return context.WithValue(ctx, turnGuardCtxKey{}, g)
}

func turnGuardFromContext(ctx context.Context) *TurnGuard {
	if ctx == nil {
		return nil
	}
	g, _ := ctx.Value(turnGuardCtxKey{}).(*TurnGuard)
	return g
}

func isRouteAbortError(err error) bool {
	return errors.Is(err, ErrSessionPolicyDrift) ||
		errors.Is(err, ErrSessionReplaced) ||
		errors.Is(err, ErrManagerClosed) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}
