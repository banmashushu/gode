package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/engine"
)

// TestR23ScopeBindingVisibleAtAdmissionAndTurnGuard verifies Work Package A1 (P0-1):
//   - All Projects freezes VisibleAtAdmission == AllowedRoots at admission time,
//     rejecting late-attached, removed-and-reattached, and nested late-attached
//     roots (both alias and absolute paths) while allowing originally mounted
//     roots after unrelated third-root attachment.
//   - Explicit single-root separates VisibleAtAdmission (upper bound allowing
//     sibling read / approved cross-root edit) from AllowedRoots (default scope),
//     rejecting late-attached roots and tolerating unused third-root swaps.
//   - FollowActiveFile keeps VisibleAtAdmission separate from the frozen active
//     root, allowing same-root switches and unrelated attaches while rejecting
//     cross-root switches and late-attached roots.
//   - Engine-less pure chat cannot derive physical workspace root permissions.
//   - Subagents inherit the parent's frozen VisibleAtAdmission upper bound.
func TestR23ScopeBindingVisibleAtAdmissionAndTurnGuard(t *testing.T) {
	t.Run("all-projects-rejects-late-readd-and-allows-sibling", func(t *testing.T) {
		mainDir := filepath.Join(t.TempDir(), "main")
		peerDir := filepath.Join(t.TempDir(), "peer")
		lateDir := filepath.Join(t.TempDir(), "late")
		r21InitGitRepo(t, mainDir)
		r21InitGitRepo(t, peerDir)
		r21InitGitRepo(t, lateDir)
		r21WriteFile(t, filepath.Join(mainDir, "local.txt"), "main-v1\n")
		r21WriteFile(t, filepath.Join(peerDir, "doc.txt"), "peer-v1\n")
		r21WriteFile(t, filepath.Join(lateDir, "doc.txt"), "late-v1\n")

		eng, err := engine.New(mainDir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		peerRoot, _, err := eng.AddWorkspaceRoot(peerDir)
		if err != nil {
			t.Fatal(err)
		}

		m := NewManager(eng, NewSessionStore(t.TempDir()), nil)
		defer m.Close()

		entered := make(chan TurnRequest, 1)
		release := make(chan struct{})
		be := &r23GuardCaptureBackend{
			id:      "cap",
			entered: entered,
			release: release,
		}
		m.RegisterBackend(be)

		s := NewDraftSession(mainDir, be.ID(), be.Kind(), "m1", ModeAgent, ApprovalAuto)
		m.PutSession(s)
		if err := m.SendPrompt(s, be.ID(), "check roots", nil, false); err != nil {
			t.Fatalf("SendPrompt: %v", err)
		}

		var req TurnRequest
		select {
		case req = <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn admission")
		}
		defer func() {
			close(release)
			r21WaitTurnIdle(t, m, s.ID)
		}()

		if req.guard == nil {
			t.Fatal("expected non-nil TurnGuard on TurnRequest")
		}
		if len(req.WorkspaceRoots) != 2 {
			t.Fatalf("expected 2 admitted WorkspaceRoots, got %d (%+v)", len(req.WorkspaceRoots), req.WorkspaceRoots)
		}
		activeScope, ok := m.ActiveTurnScopeBinding(s.ID)
		if !ok || !activeScope.Captured || len(activeScope.VisibleRoots()) != 2 || len(activeScope.AllowedRoots) != 2 {
			t.Fatalf("ActiveTurnScopeBinding = (%+v, %v), want 2 visible & 2 allowed roots", activeScope, ok)
		}

		// Attach a 3rd root AFTER admission.
		lateRoot, _, err := eng.AddWorkspaceRoot(lateDir)
		if err != nil {
			t.Fatal(err)
		}
		lateID, err := eng.CaptureRootIdentity(lateRoot.Dir)
		if err != nil {
			t.Fatal(err)
		}

		// Late-attached root MUST be rejected for read, write, and preserveLeaf/stage
		// via both alias and absolute path.
		for _, tc := range []struct {
			name         string
			path         string
			preserveLeaf bool
			writable     bool
		}{
			{"late-alias-read", lateRoot.Name + "/doc.txt", false, false},
			{"late-alias-write", lateRoot.Name + "/doc.txt", false, true},
			{"late-alias-stage", lateRoot.Name + "/doc.txt", true, true},
			{"late-abs-read", filepath.Join(lateDir, "doc.txt"), false, false},
			{"late-abs-write", filepath.Join(lateDir, "doc.txt"), false, true},
			{"late-abs-stage", filepath.Join(lateDir, "doc.txt"), true, true},
		} {
			if _, err := req.guard.AuthorizePath(eng, tc.path, tc.preserveLeaf, tc.writable); !errors.Is(err, ErrSessionPolicyDrift) {
				t.Fatalf("%s: expected ErrSessionPolicyDrift, got %v", tc.name, err)
			}
		}
		if err := req.guard.AuthorizeTargetRoot(eng, lateID, false); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("AuthorizeTargetRoot(late): want ErrSessionPolicyDrift, got %v", err)
		}

		// Sibling control: originally mounted peer & main MUST still succeed after
		// attaching an unrelated 3rd root.
		if err := req.guard.CheckRoute(true); err != nil {
			t.Fatalf("CheckRoute(true) failed after unrelated root attach: %v", err)
		}
		if _, err := req.guard.AuthorizePath(eng, peerRoot.Name+"/doc.txt", false, false); err != nil {
			t.Fatalf("AuthorizePath(peer read) failed after unrelated attach: %v", err)
		}
		if _, err := req.guard.AuthorizePath(eng, peerRoot.Name+"/doc.txt", false, true); err != nil {
			t.Fatalf("AuthorizePath(peer write) failed after unrelated attach: %v", err)
		}
		if _, err := req.guard.AuthorizePath(eng, filepath.Join(peerDir, "doc.txt"), true, true); err != nil {
			t.Fatalf("AuthorizePath(peer abs stage) failed after unrelated attach: %v", err)
		}

		// Remove and re-attach peer at the exact same path -> MUST reject!
		if err := eng.RemoveWorkspaceRoot(peerDir); err != nil {
			t.Fatal(err)
		}
		if _, _, err := eng.AddWorkspaceRoot(peerDir); err != nil {
			t.Fatal(err)
		}
		if _, err := req.guard.AuthorizePath(eng, peerRoot.Name+"/doc.txt", false, false); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("AuthorizePath(readded peer) expected ErrSessionPolicyDrift, got %v", err)
		}
	})

	t.Run("single-root-at-admission-rejects-late-second-and-nested-root", func(t *testing.T) {
		mainDir := filepath.Join(t.TempDir(), "main")
		peerDir := filepath.Join(t.TempDir(), "peer")
		nestedDir := filepath.Join(mainDir, "nested")
		r21InitGitRepo(t, mainDir)
		r21InitGitRepo(t, peerDir)
		r21InitGitRepo(t, nestedDir)
		r21WriteFile(t, filepath.Join(mainDir, "local.txt"), "local\n")
		r21WriteFile(t, filepath.Join(mainDir, "peer", "doc.txt"), "main-subdir\n")
		r21WriteFile(t, filepath.Join(peerDir, "doc.txt"), "late-peer\n")
		r21WriteFile(t, filepath.Join(nestedDir, "secret.txt"), "nested-secret\n")

		eng, err := engine.New(mainDir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()

		m := NewManager(eng, NewSessionStore(t.TempDir()), nil)
		defer m.Close()

		entered := make(chan TurnRequest, 1)
		release := make(chan struct{})
		be := &r23GuardCaptureBackend{id: "cap", entered: entered, release: release}
		m.RegisterBackend(be)

		s := NewDraftSession(mainDir, be.ID(), be.Kind(), "m1", ModeAgent, ApprovalAuto)
		m.PutSession(s)
		if err := m.SendPrompt(s, be.ID(), "single root start", nil, false); err != nil {
			t.Fatal(err)
		}
		req := <-entered
		defer func() {
			close(release)
			r21WaitTurnIdle(t, m, s.ID)
		}()

		if len(req.guard.VisibleRoots()) != 1 {
			t.Fatalf("want 1 visible root, got %d", len(req.guard.VisibleRoots()))
		}

		// Attach second root named "peer" AND nested root under main/nested.
		if _, _, err := eng.AddWorkspaceRoot(peerDir); err != nil {
			t.Fatal(err)
		}
		if _, _, err := eng.AddWorkspaceRoot(nestedDir); err != nil {
			t.Fatal(err)
		}

		// "peer/doc.txt" resolves to late-attached root "peer" -> MUST reject.
		if _, err := req.guard.AuthorizePath(eng, "peer/doc.txt", false, false); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("late peer alias expected ErrSessionPolicyDrift, got %v", err)
		}
		// Nested late-attached root MUST be rejected via BOTH absolute and outer relative paths.
		if _, err := req.guard.AuthorizePath(eng, filepath.Join(nestedDir, "secret.txt"), false, false); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("nested abs path expected ErrSessionPolicyDrift, got %v", err)
		}
		if _, err := req.guard.AuthorizePath(eng, "main/nested/secret.txt", false, false); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("nested virtual path expected ErrSessionPolicyDrift, got %v", err)
		}
		// Original main file remains authorized.
		if _, err := req.guard.AuthorizePath(eng, "main/local.txt", false, true); err != nil {
			t.Fatalf("main/local.txt should stay authorized: %v", err)
		}
	})

	t.Run("explicit-single-root-and-unused-third-root-swap", func(t *testing.T) {
		eng, mainRoot, peerRoot, thirdRoot := r22NewMultiRootEngine(t)
		fourthDir := filepath.Join(t.TempDir(), "fourth")
		r21InitGitRepo(t, fourthDir)
		r21WriteFile(t, filepath.Join(mainRoot.Dir, "a.txt"), "a\n")
		r21WriteFile(t, filepath.Join(peerRoot.Dir, "doc.txt"), "p\n")
		r21WriteFile(t, filepath.Join(thirdRoot.Dir, "t.txt"), "t\n")
		r21WriteFile(t, filepath.Join(fourthDir, "f.txt"), "f\n")

		m := NewManager(eng, NewSessionStore(t.TempDir()), nil)
		defer m.Close()

		entered := make(chan TurnRequest, 1)
		release := make(chan struct{})
		be := &r23GuardCaptureBackend{id: "cap", entered: entered, release: release}
		m.RegisterBackend(be)

		s := NewDraftSession(mainRoot.Dir, be.ID(), be.Kind(), "m1", ModeAgent, ApprovalReview)
		s.ScopeRoot = mainRoot.Name
		m.PutSession(s)
		if err := m.SendPrompt(s, be.ID(), "explicit single root", nil, false); err != nil {
			t.Fatal(err)
		}
		req := <-entered
		defer func() {
			close(release)
			r21WaitTurnIdle(t, m, s.ID)
		}()

		sb := req.guard.ScopeBinding()
		if len(sb.AllowedRoots) != 1 || sb.AllowedRoots[0].RootID != mainRoot.Name {
			t.Fatalf("AllowedRoots = %+v, want [%s]", sb.AllowedRoots, mainRoot.Name)
		}
		if len(sb.VisibleRoots()) != 3 {
			t.Fatalf("VisibleRoots len = %d, want 3", len(sb.VisibleRoots()))
		}

		mainID, _ := eng.CaptureRootIdentity(mainRoot.Dir)
		peerID, _ := eng.CaptureRootIdentity(peerRoot.Dir)
		if err := sb.AuthorizeDefaultScope(mainID); err != nil {
			t.Fatalf("AuthorizeDefaultScope(main) failed: %v", err)
		}
		if err := sb.AuthorizeDefaultScope(peerID); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("AuthorizeDefaultScope(peer) expected ErrSessionPolicyDrift, got %v", err)
		}
		if err := sb.AuthorizeVisibleTarget(peerID); err != nil {
			t.Fatalf("AuthorizeVisibleTarget(peer) should allow pre-existing sibling: %v", err)
		}

		// Attach 4th root -> rejected for read AND write, AND changes Equal() (no batch unioning!).
		fourthRoot, _, err := eng.AddWorkspaceRoot(fourthDir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := req.guard.AuthorizePath(eng, fourthRoot.Name+"/f.txt", false, false); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("late 4th root read expected ErrSessionPolicyDrift, got %v", err)
		}
		afterBinding, err := m.CaptureSessionScopeBinding(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !sb.SameAllowedScope(afterBinding) {
			t.Fatal("SameAllowedScope should remain true when only VisibleAtAdmission grew")
		}
		if sb.Equal(afterBinding) {
			t.Fatal("Equal must be false when VisibleAtAdmission differs (forbid queue unioning)")
		}

		// Swap unused 3rd root on disk -> must NOT break main or peer, while third itself is rejected.
		if err := os.Rename(thirdRoot.Dir, thirdRoot.Dir+".old"); err != nil {
			t.Fatal(err)
		}
		r21InitGitRepo(t, thirdRoot.Dir)
		r21WriteFile(t, filepath.Join(thirdRoot.Dir, "t.txt"), "t-new\n")

		if err := req.guard.CheckRoute(true); err != nil {
			t.Fatalf("unused third root swap must not break explicit-root CheckRoute: %v", err)
		}
		if _, err := req.guard.AuthorizePath(eng, mainRoot.Name+"/a.txt", false, true); err != nil {
			t.Fatalf("main must remain authorized after unused third swap: %v", err)
		}
		if _, err := req.guard.AuthorizePath(eng, peerRoot.Name+"/doc.txt", false, false); err != nil {
			t.Fatalf("peer must remain visible after unused third swap: %v", err)
		}
		if _, err := req.guard.AuthorizePath(eng, thirdRoot.Name+"/t.txt", false, false); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("swapped third root must be rejected, got %v", err)
		}
	})

	t.Run("follow-active-file-unrelated-attach-and-cross-root-switch", func(t *testing.T) {
		mainDir := filepath.Join(t.TempDir(), "main")
		peerDir := filepath.Join(t.TempDir(), "peer")
		thirdDir := filepath.Join(t.TempDir(), "third")
		r21InitGitRepo(t, mainDir)
		r21InitGitRepo(t, peerDir)
		r21InitGitRepo(t, thirdDir)
		aPath := filepath.Join(mainDir, "a.txt")
		bPath := filepath.Join(mainDir, "b.txt")
		pPath := filepath.Join(peerDir, "p.txt")
		r21WriteFile(t, aPath, "a\n")
		r21WriteFile(t, bPath, "b\n")
		r21WriteFile(t, pPath, "p\n")
		r21WriteFile(t, filepath.Join(thirdDir, "t.txt"), "t\n")

		eng, err := engine.New(mainDir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		if _, _, err := eng.AddWorkspaceRoot(peerDir); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.OpenFile(context.Background(), aPath, 1, 1); err != nil {
			t.Fatal(err)
		}

		m := NewManager(eng, NewSessionStore(t.TempDir()), nil)
		defer m.Close()

		entered := make(chan TurnRequest, 1)
		release := make(chan struct{})
		be := &r23GuardCaptureBackend{id: "cap", entered: entered, release: release}
		m.RegisterBackend(be)

		s := NewDraftSession(mainDir, be.ID(), be.Kind(), "m1", ModeAgent, ApprovalAuto)
		s.FollowActiveFile = true
		m.PutSession(s)
		if err := m.SendPrompt(s, be.ID(), "follow test", nil, false); err != nil {
			t.Fatal(err)
		}
		req := <-entered
		defer func() {
			close(release)
			r21WaitTurnIdle(t, m, s.ID)
		}()

		// Attaching unrelated 3rd root must NOT break FollowActiveFile on main,
		// while late 3rd root itself is rejected.
		thirdRoot, _, err := eng.AddWorkspaceRoot(thirdDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := req.guard.CheckRoute(true); err != nil {
			t.Fatalf("unrelated attach should not abort FollowActiveFile on main: %v", err)
		}
		if _, err := req.guard.AuthorizePath(eng, thirdRoot.Name+"/t.txt", false, false); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("late 3rd root in FollowActiveFile expected ErrSessionPolicyDrift, got %v", err)
		}

		// Same-root file switch keeps CheckRoute(true) valid.
		if _, err := eng.OpenFile(context.Background(), bPath, 1, 1); err != nil {
			t.Fatal(err)
		}
		if err := req.guard.CheckRoute(true); err != nil {
			t.Fatalf("same-root file switch should succeed: %v", err)
		}

		// Cross-root file switch triggers drift on CheckRoute(true).
		if _, err := eng.OpenFile(context.Background(), pPath, 1, 1); err != nil {
			t.Fatal(err)
		}
		if err := req.guard.CheckRoute(true); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("cross-root FollowActiveFile switch expected ErrSessionPolicyDrift, got %v", err)
		}
	})

	t.Run("pure-chat-and-capture-error-and-subagent-inheritance", func(t *testing.T) {
		mainDir := filepath.Join(t.TempDir(), "main")
		peerDir := filepath.Join(t.TempDir(), "peer")
		lateDir := filepath.Join(t.TempDir(), "late")
		r21InitGitRepo(t, mainDir)
		r21InitGitRepo(t, peerDir)
		r21InitGitRepo(t, lateDir)
		r21WriteFile(t, filepath.Join(lateDir, "doc.txt"), "late-secret\n")

		eng, err := engine.New(mainDir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		if _, _, err := eng.AddWorkspaceRoot(peerDir); err != nil {
			t.Fatal(err)
		}
		mainID, err := eng.CaptureRootIdentity(mainDir)
		if err != nil {
			t.Fatal(err)
		}

		// Pure chat (eng == nil) captured ScopeBinding MUST NOT authorize any physical root.
		pureMgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer pureMgr.Close()
		pureScope, err := pureMgr.captureScopeBinding("s1", "", false, 0, nil, "")
		if err != nil || !pureScope.Captured {
			t.Fatalf("pure capture failed: %+v %v", pureScope, err)
		}
		if err := pureScope.AuthorizeVisibleTarget(mainID); !errors.Is(err, ErrSessionPolicyDrift) {
			t.Fatalf("pure chat ScopeBinding must reject physical root authorization, got %v", err)
		}

		// Detached ScopeRoot fails closed before backend admission.
		m := NewManager(eng, NewSessionStore(t.TempDir()), nil)
		defer m.Close()
		be := &r23GuardCaptureBackend{id: "cap", entered: make(chan TurnRequest, 1), release: make(chan struct{})}
		m.RegisterBackend(be)
		badSess := NewDraftSession(mainDir, be.ID(), be.Kind(), "m1", ModeAgent, ApprovalAuto)
		badSess.ScopeRoot = "does-not-exist"
		m.PutSession(badSess)
		if err := m.SendPrompt(badSess, be.ID(), "should fail", nil, false); err == nil {
			t.Fatal("expected SendPrompt to fail closed when ScopeRoot is detached")
		}

		// Subagent inherits parent's frozen VisibleAtAdmission (never advertises late root).
		var childSystemPrompt atomic.Value
		var callCount atomic.Int32
		ready := make(chan struct{})
		releaseHTTP := make(chan struct{})
		oai := r21NewOpenAIBackend("oai", "https://oai.example.invalid/v1", "m1", eng, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			var payload struct {
				Messages []struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(req.Body).Decode(&payload)
			n := callCount.Add(1)
			if n == 1 {
				close(ready)
				<-releaseHTTP
				args, _ := json.Marshal(map[string]any{
					"role":        "explore",
					"description": "inspect",
					"prompt":      "list roots",
				})
				v, _ := json.Marshal(string(args))
				return r21SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"dlg1","type":"function","function":{"name":"delegate_task","arguments":` + string(v) + `}}]},"finish_reason":"tool_calls"}]}`), nil
			}
			if n == 2 && len(payload.Messages) > 0 {
				childSystemPrompt.Store(payload.Messages[0].Content)
				return r21SSEResponse(`{"choices":[{"delta":{"content":"subagent done"},"finish_reason":"stop"}]}`), nil
			}
			return r21SSEResponse(`{"choices":[{"delta":{"content":"parent done"},"finish_reason":"stop"}]}`), nil
		}))
		m.RegisterBackend(oai)
		s := NewDraftSession(mainDir, oai.ID(), oai.Kind(), "m1", ModeAgent, ApprovalAuto)
		m.PutSession(s)
		if err := m.SendPrompt(s, oai.ID(), "delegate check", nil, false); err != nil {
			t.Fatal(err)
		}
		<-ready
		if _, _, err := eng.AddWorkspaceRoot(lateDir); err != nil {
			t.Fatal(err)
		}
		close(releaseHTTP)
		r21WaitTurnIdle(t, m, s.ID)

		sysPrompt, _ := childSystemPrompt.Load().(string)
		if sysPrompt == "" {
			t.Fatal("expected subagent system prompt to be captured")
		}
		if strings.Contains(sysPrompt, lateDir) || strings.Contains(sysPrompt, "- late (") {
			t.Fatalf("subagent system prompt leaked late-attached root:\n%s", sysPrompt)
		}
	})
}

type r23GuardCaptureBackend struct {
	id      string
	entered chan TurnRequest
	release chan struct{}
}

func (b *r23GuardCaptureBackend) ID() string                        { return b.id }
func (b *r23GuardCaptureBackend) Name() string                      { return b.id }
func (b *r23GuardCaptureBackend) Kind() BackendKind                 { return BackendOpenAICompat }
func (b *r23GuardCaptureBackend) Capabilities() BackendCapabilities { return BackendCapabilities{} }
func (b *r23GuardCaptureBackend) RunTurn(ctx context.Context, req TurnRequest, emit func(Event)) error {
	select {
	case b.entered <- req:
	default:
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	emit(Event{Kind: EventDone, StopReason: "stop"})
	return nil
}

// TestR23DelegationIrreversibleDeliveredTerminalState verifies Work Package C:
//   - ConfirmDeliveredWithToken BEFORE Ack persists an irreversible terminal
//     state across service restarts (PendingDeliveriesFor empty, ClaimDelivery
//     returns ErrDeliveryAlreadyConsumed, compensation/release rejected).
//   - Late AckDeliveryWithToken with the same token is idempotent (nil, no
//     mutation); wrong token is rejected without mutating state.
//   - Claim-only restart remains claimable.
//   - Legacy disk records with Delivered=true + Claimed=true normalize safely.
//   - Disk persist failure on ConfirmDeliveredWithToken preserves the in-memory
//     terminal seal and retries cleanly once disk is writable again.
//   - MarkParentSessionDeletedForEpoch seals only the matching delete epoch so
//     a recreated session with the same ID is unaffected by late delete callbacks.
func TestR23DelegationIrreversibleDeliveredTerminalState(t *testing.T) {
	newDelivery := func(t *testing.T, svc *DelegationService, parent, root string, delEpoch uint64) string {
		t.Helper()
		rec, _, err := svc.Dispatch(DelegationDispatchRequest{
			ParentSessionID:   parent,
			ParentDeleteEpoch: delEpoch,
			RepoCanonicalID:   root,
			Prompt:            "probe",
		})
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		dlv, _, err := svc.Complete(rec.DelegationID, DelegationResult{
			ExecState: ExecCompleted,
			Summary:   "done",
		}, ParentDeliveryContext{RepoCanonicalID: root})
		if err != nil || dlv == nil {
			t.Fatalf("Complete: %v", err)
		}
		return dlv.DeliveryID
	}

	t.Run("before-ack-sealed-across-restart", func(t *testing.T) {
		dir := t.TempDir()
		root := t.TempDir()
		svc := NewDelegationService(dir)
		id := newDelivery(t, svc, "parent-1", root, 0)

		claimed, err := svc.ClaimDelivery("parent-1", id)
		if err != nil {
			t.Fatalf("ClaimDelivery: %v", err)
		}
		if !svc.ConfirmDeliveredWithToken(id, claimed.ClaimToken) {
			t.Fatal("ConfirmDeliveredWithToken before Ack returned false")
		}
		if got := svc.PendingDeliveriesFor("parent-1"); len(got) != 0 {
			t.Fatalf("live PendingDeliveriesFor = %d, want 0", len(got))
		}
		if svc.CompensateUnsentDeliveryForSession("parent-1", id, claimed.ClaimToken, "unsent") {
			t.Fatal("CompensateUnsentDeliveryForSession succeeded after ConfirmDeliveredWithToken")
		}
		if svc.ReleaseDeliveryWithToken(id, claimed.ClaimToken) {
			t.Fatal("ReleaseDeliveryWithToken succeeded after ConfirmDeliveredWithToken")
		}
		if err := svc.ReleaseDelivery("parent-1", id, "hold"); !errors.Is(err, ErrDeliveryAlreadyConsumed) {
			t.Fatalf("ReleaseDelivery = %v, want ErrDeliveryAlreadyConsumed", err)
		}
		if _, err := svc.ClaimDelivery("parent-1", id); !errors.Is(err, ErrDeliveryAlreadyConsumed) {
			t.Fatalf("live ClaimDelivery = %v, want ErrDeliveryAlreadyConsumed", err)
		}
		for _, rec := range svc.DelegationsForParent("parent-1") {
			if rec.DeliveryState != DeliveryConsumed {
				t.Fatalf("DelegationRecord.DeliveryState = %q, want %q", rec.DeliveryState, DeliveryConsumed)
			}
		}

		// Restart from disk: MUST stay irreversibly sealed!
		svc2 := NewDelegationService(dir)
		if got := svc2.PendingDeliveriesFor("parent-1"); len(got) != 0 {
			t.Fatalf("after restart PendingDeliveriesFor = %d, want 0", len(got))
		}
		if c2, err := svc2.ClaimDelivery("parent-1", id); c2 != nil || !errors.Is(err, ErrDeliveryAlreadyConsumed) {
			t.Fatalf("after restart ClaimDelivery = (%+v, %v), want (nil, ErrDeliveryAlreadyConsumed)", c2, err)
		}
		if c2, err := svc2.ConsumeDelivery("parent-1", id); c2 != nil || !errors.Is(err, ErrDeliveryAlreadyConsumed) {
			t.Fatalf("after restart ConsumeDelivery = (%+v, %v), want (nil, ErrDeliveryAlreadyConsumed)", c2, err)
		}
	})

	t.Run("confirm-then-ack-idempotent-and-wrong-token-rejected", func(t *testing.T) {
		dir := t.TempDir()
		root := t.TempDir()
		svc := NewDelegationService(dir)
		id := newDelivery(t, svc, "parent-2", root, 0)

		claimed, err := svc.ClaimDelivery("parent-2", id)
		if err != nil {
			t.Fatal(err)
		}
		tok := claimed.ClaimToken
		if !svc.ConfirmDeliveredWithToken(id, tok) {
			t.Fatal("ConfirmDeliveredWithToken failed")
		}
		// Idempotent same-token confirm & late same-token ACK both succeed without reopening compensation.
		if !svc.ConfirmDeliveredWithToken(id, tok) {
			t.Fatal("second same-token ConfirmDeliveredWithToken failed")
		}
		if svc.ConfirmDeliveredWithToken(id, "wrong-token") {
			t.Fatal("wrong-token ConfirmDeliveredWithToken must return false")
		}
		if err := svc.AckDeliveryWithToken("parent-2", id, tok); err != nil {
			t.Fatalf("late same-token AckDeliveryWithToken failed: %v", err)
		}
		if err := svc.AckDeliveryWithToken("parent-2", id, "wrong-token"); !errors.Is(err, ErrDeliveryAlreadyConsumed) {
			t.Fatalf("wrong-token AckDeliveryWithToken = %v, want ErrDeliveryAlreadyConsumed", err)
		}
		if svc.CompensateUnsentDeliveryForSession("parent-2", id, tok, "unsent") {
			t.Fatal("late ACK must not reopen compensation")
		}

		svc2 := NewDelegationService(dir)
		if err := svc2.AckDeliveryWithToken("parent-2", id, tok); err != nil {
			t.Fatalf("after restart same-token late ACK failed: %v", err)
		}
		if _, err := svc2.ClaimDelivery("parent-2", id); !errors.Is(err, ErrDeliveryAlreadyConsumed) {
			t.Fatalf("after restart ClaimDelivery = %v, want ErrDeliveryAlreadyConsumed", err)
		}
	})

	t.Run("claim-only-restart-still-claimable", func(t *testing.T) {
		dir := t.TempDir()
		root := t.TempDir()
		svc := NewDelegationService(dir)
		id := newDelivery(t, svc, "parent-3", root, 0)
		if _, err := svc.ClaimDelivery("parent-3", id); err != nil {
			t.Fatal(err)
		}
		svc2 := NewDelegationService(dir)
		if got := svc2.PendingDeliveriesFor("parent-3"); len(got) != 1 {
			t.Fatalf("claim-only restart PendingDeliveriesFor = %d, want 1", len(got))
		}
		if c2, err := svc2.ClaimDelivery("parent-3", id); err != nil || c2 == nil {
			t.Fatalf("claim-only restart ClaimDelivery = (%+v, %v), want success", c2, err)
		}
	})

	t.Run("legacy-disk-delivered-claimed-normalized-on-load", func(t *testing.T) {
		dir := t.TempDir()
		legacy := persistedDelegationState{
			Delegations: []DelegationRecord{{
				DelegationID:    "dlg-legacy",
				ParentSessionID: "parent-legacy",
				ExecState:       ExecCompleted,
				DeliveryState:   DeliveryQueued,
				CreatedAt:       time.Now(),
			}},
			PendingDeliveries: []PendingDelivery{{
				DeliveryID:      "dlv-legacy",
				ParentSessionID: "parent-legacy",
				DelegationIDs:   []string{"dlg-legacy"},
				Claimed:         true,
				ClaimToken:      "clm-legacy",
				Delivered:       true,
				Accepted:        false,
				Consumed:        false,
				CreatedAt:       time.Now(),
			}},
		}
		raw, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "delegations.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		svc := NewDelegationService(dir)
		if got := svc.PendingDeliveriesFor("parent-legacy"); len(got) != 0 {
			t.Fatalf("legacy Delivered+Claimed PendingDeliveriesFor = %d, want 0", len(got))
		}
		if _, err := svc.ClaimDelivery("parent-legacy", "dlv-legacy"); !errors.Is(err, ErrDeliveryAlreadyConsumed) {
			t.Fatalf("legacy ClaimDelivery = %v, want ErrDeliveryAlreadyConsumed", err)
		}
		rec, ok := svc.Delegation("dlg-legacy")
		if !ok || rec.DeliveryState != DeliveryConsumed {
			t.Fatalf("legacy DelegationRecord.DeliveryState = %v (ok=%v), want %q", rec, ok, DeliveryConsumed)
		}
	})

	t.Run("confirm-persist-failure-keeps-in-memory-seal", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod 0500 does not make a directory read-only on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("running as root bypasses chmod 0500")
		}
		dir := t.TempDir()
		root := t.TempDir()
		svc := NewDelegationService(dir)
		id := newDelivery(t, svc, "parent-ro", root, 0)
		claimed, err := svc.ClaimDelivery("parent-ro", id)
		if err != nil {
			t.Fatal(err)
		}
		// Make directory read-only so atomic temp-file creation fails.
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0o755)

		if svc.ConfirmDeliveredWithToken(id, claimed.ClaimToken) {
			t.Fatal("expected ConfirmDeliveredWithToken to report false when disk persist fails")
		}
		// In-memory seal MUST remain intact (never reverted to pending!).
		if got := svc.PendingDeliveriesFor("parent-ro"); len(got) != 0 {
			t.Fatalf("in-memory PendingDeliveriesFor = %d after persist error, want 0", len(got))
		}
		if _, err := svc.ClaimDelivery("parent-ro", id); !errors.Is(err, ErrDeliveryAlreadyConsumed) {
			t.Fatalf("ClaimDelivery after confirm persist error = %v, want ErrDeliveryAlreadyConsumed", err)
		}
		if svc.CompensateUnsentDeliveryForSession("parent-ro", id, claimed.ClaimToken, "unsent") {
			t.Fatal("compensation must fail while in-memory seal is active")
		}

		// Restore write permissions and retry same-token confirm -> persists cleanly!
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if !svc.ConfirmDeliveredWithToken(id, claimed.ClaimToken) {
			t.Fatal("retry ConfirmDeliveredWithToken after chmod 0755 failed")
		}
		svc2 := NewDelegationService(dir)
		if _, err := svc2.ClaimDelivery("parent-ro", id); !errors.Is(err, ErrDeliveryAlreadyConsumed) {
			t.Fatalf("after retry+restart ClaimDelivery = %v, want ErrDeliveryAlreadyConsumed", err)
		}
	})

	t.Run("parent-delete-epoch-isolates-recreated-session", func(t *testing.T) {
		dir := t.TempDir()
		root := t.TempDir()
		svc := NewDelegationService(dir)
		d0 := newDelivery(t, svc, "same-sid", root, 0)
		d1 := newDelivery(t, svc, "same-sid", root, 1)

		if sealed := svc.MarkParentSessionDeletedForEpoch("same-sid", 0); sealed != 1 {
			t.Fatalf("MarkParentSessionDeletedForEpoch(0) = %d, want 1", sealed)
		}
		if _, err := svc.ClaimDelivery("same-sid", d0); !errors.Is(err, ErrDeliveryAlreadyConsumed) {
			t.Fatalf("epoch-0 delivery should be sealed, got %v", err)
		}
		pending := svc.PendingDeliveriesFor("same-sid")
		if len(pending) != 1 || pending[0].DeliveryID != d1 {
			t.Fatalf("expected only epoch-1 delivery %s pending, got %+v", d1, pending)
		}
		if c, err := svc.ClaimDelivery("same-sid", d1); err != nil || c == nil {
			t.Fatalf("epoch-1 delivery must remain claimable: %v", err)
		}
	})

	t.Run("concurrent-ack-and-confirm-always-sealed", func(t *testing.T) {
		for round := 0; round < 20; round++ {
			dir := t.TempDir()
			root := t.TempDir()
			svc := NewDelegationService(dir)
			id := newDelivery(t, svc, "parent-race", root, 0)
			claimed, err := svc.ClaimDelivery("parent-race", id)
			if err != nil {
				t.Fatal(err)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_ = svc.AckDeliveryWithToken("parent-race", id, claimed.ClaimToken)
			}()
			go func() {
				defer wg.Done()
				<-start
				_ = svc.ConfirmDeliveredWithToken(id, claimed.ClaimToken)
			}()
			close(start)
			wg.Wait()

			if got := svc.PendingDeliveriesFor("parent-race"); len(got) != 0 {
				t.Fatalf("round %d: live pending = %d, want 0", round, len(got))
			}
			svc2 := NewDelegationService(dir)
			if _, err := svc2.ClaimDelivery("parent-race", id); !errors.Is(err, ErrDeliveryAlreadyConsumed) {
				t.Fatalf("round %d: restart ClaimDelivery = %v, want ErrDeliveryAlreadyConsumed", round, err)
			}
		}
	})
}

// TestR23PendingReconfirmOriginAndConditionalRemount verifies Work Package E (P1-2 & stale-click):
//   - PendingReconfirmRef preserves immutable ReconfirmOriginKey across
//     PutSession and RemountSessionIfContinuous while advancing OwnerSessionEpoch
//     and ListRevision.
//   - CompareAndRemovePendingReconfirm rejects stale clicks (old OwnerSessionEpoch,
//     old ListRevision, old EntryVersion after clear+reinsert, post-delete epoch)
//     with zero mutation, and atomically removes only the exact matching entry.
//   - DeleteSession clears entries and prevents recreated same-ID sessions from
//     inheriting old entries or passing RemountSessionIfContinuous.
//   - Queued items quarantined by Manager preserve their original OriginKey.
func TestR23PendingReconfirmOriginAndConditionalRemount(t *testing.T) {
	t.Run("origin-preserved-across-remount-and-stale-click-rejected", func(t *testing.T) {
		ws := t.TempDir()
		storeDir := t.TempDir()
		storeA := NewSessionStore(storeDir)
		storeB := NewSessionStore(storeDir)
		mgrA := NewManager(nil, storeA, nil)
		mgrB := NewManager(nil, storeB, nil)
		defer mgrA.Close()
		defer mgrB.Close()

		s := NewDraftSession(ws, "from", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		s.Messages = []Message{{ID: "u1", Role: "user", Text: "seed", Done: true}}
		if err := storeA.Save(s); err != nil {
			t.Fatal(err)
		}
		loadedA, err := storeA.Load(ws, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		mgrA.PutSession(loadedA)
		ep1 := mgrA.SessionEpoch(s.ID)
		delEp := mgrA.SessionDeleteEpoch(s.ID)

		origKey := ReconfirmOriginKey{
			SessionID:       s.ID,
			SessionEpoch:    ep1,
			DeleteEpoch:     delEp,
			QueueID:         "q-orig-1",
			SegmentID:       42,
			HasSessionEpoch: true,
			HasDeleteEpoch:  true,
			HasSegmentID:    true,
		}
		att := ContextAttachment{Kind: "file", Path: "orig.go", Content: "secret"}
		epIns, revIns := mgrA.AddPendingReconfirmEntriesWithOrigin(s.ID, PendingReconfirmRef{
			EntryID:   "q-orig-1",
			OriginKey: origKey,
			Prompt:    QueuedPrompt{ID: "q-orig-1", Text: "only-for-A", Attachments: []ContextAttachment{att}},
		})
		if epIns != ep1 || revIns == 0 {
			t.Fatalf("AddPendingReconfirmEntriesWithOrigin = (%d, %d), want (%d, >0)", epIns, revIns, ep1)
		}
		// Idempotent re-insert of exact same OriginKey MUST NOT duplicate.
		_, revDup := mgrA.AddPendingReconfirmEntriesWithOrigin(s.ID, PendingReconfirmRef{
			EntryID:   "q-orig-1",
			OriginKey: origKey,
			Prompt:    QueuedPrompt{ID: "q-orig-1", Text: "only-for-A", Attachments: []ContextAttachment{att}},
		})
		if revDup != revIns {
			t.Fatalf("duplicate insert unexpectedly bumped listRev %d -> %d", revIns, revDup)
		}

		staleRefs, epBefore, revBefore := mgrA.PendingReconfirmRefs(s.ID)
		if len(staleRefs) != 1 || epBefore != ep1 || revBefore != revIns {
			t.Fatalf("PendingReconfirmRefs before remount = (%d, %d, %d)", len(staleRefs), epBefore, revBefore)
		}
		if staleRefs[0].OwnerSessionEpoch != ep1 || staleRefs[0].OriginKey != origKey {
			t.Fatalf("unexpected pre-remount ref: %+v", staleRefs[0])
		}

		// Simulate another window updating backend on disk, then conditional continuous remount.
		loadedB, err := storeB.Load(ws, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		loadedB.BackendID = "to"
		if err := storeB.Save(loadedB); err != nil {
			t.Fatal(err)
		}

		baseEp, baseWS, baseDelSeq, baseRunning, baseOK := mgrA.SessionRemountBaseline(s.ID)
		if !baseOK || baseRunning || baseEp != ep1 || baseWS != ws {
			t.Fatalf("SessionRemountBaseline = (%d, %q, %d, %v, %v)", baseEp, baseWS, baseDelSeq, baseRunning, baseOK)
		}
		refreshed, err := storeA.Load(ws, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		newEp, migrated, err := mgrA.RemountSessionIfContinuous(s.ID, baseEp, baseWS, baseDelSeq, refreshed)
		if err != nil || !migrated || newEp <= ep1 {
			t.Fatalf("RemountSessionIfContinuous = (%d, %v, %v), want (>%d, true, nil)", newEp, migrated, err, ep1)
		}

		liveRefs, epAfter, revAfter := mgrA.PendingReconfirmRefs(s.ID)
		if len(liveRefs) != 1 || epAfter != newEp || revAfter <= revBefore {
			t.Fatalf("PendingReconfirmRefs after remount = (%d, %d, %d)", len(liveRefs), epAfter, revAfter)
		}
		if liveRefs[0].OwnerSessionEpoch != newEp {
			t.Fatalf("OwnerSessionEpoch = %d, want %d", liveRefs[0].OwnerSessionEpoch, newEp)
		}
		if liveRefs[0].OriginKey != origKey {
			t.Fatalf("OriginKey mutated across remount: got %+v, want %+v", liveRefs[0].OriginKey, origKey)
		}
		if liveRefs[0].EntryVersion != staleRefs[0].EntryVersion {
			t.Fatalf("EntryVersion unexpectedly changed on continuous remount")
		}

		// Stale click (old OwnerSessionEpoch from pre-remount snapshot) MUST fail with zero mutation!
		if _, ok := mgrA.CompareAndRemovePendingReconfirm(s.ID, staleRefs[0]); ok {
			t.Fatal("stale-click with old OwnerSessionEpoch must be rejected")
		}
		if len(mgrA.PendingReconfirmEntries(s.ID)) != 1 {
			t.Fatal("stale-click mutated pending list")
		}

		// Stale ListRevision MUST fail with zero mutation!
		badRev := liveRefs[0].Clone()
		badRev.ListRevision = revBefore
		if _, ok := mgrA.CompareAndRemovePendingReconfirm(s.ID, badRev); ok {
			t.Fatal("stale ListRevision click must be rejected")
		}

		// Stale EntryVersion MUST fail with zero mutation!
		badVer := liveRefs[0].Clone()
		badVer.EntryVersion++
		if _, ok := mgrA.CompareAndRemovePendingReconfirm(s.ID, badVer); ok {
			t.Fatal("stale EntryVersion click must be rejected")
		}

		// Valid current snapshot commits atomically and removes ONLY that entry.
		removed, ok := mgrA.CompareAndRemovePendingReconfirm(s.ID, liveRefs[0])
		if !ok || removed.EntryID != "q-orig-1" || removed.OriginKey != origKey {
			t.Fatalf("CompareAndRemovePendingReconfirm(valid) = (%+v, %v)", removed, ok)
		}
		if len(mgrA.PendingReconfirmEntries(s.ID)) != 0 {
			t.Fatal("expected empty pending list after atomic removal")
		}
		// Double-click with same ref MUST fail.
		if _, ok := mgrA.CompareAndRemovePendingReconfirm(s.ID, liveRefs[0]); ok {
			t.Fatal("double-click must be rejected")
		}
	})

	t.Run("clear-and-reinsert-same-id-rejects-old-entry-version", func(t *testing.T) {
		ws := t.TempDir()
		m := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer m.Close()

		s := NewDraftSession(ws, "from", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		m.PutSession(s)
		ep := m.SessionEpoch(s.ID)
		key := ReconfirmOriginKey{
			SessionID:       s.ID,
			SessionEpoch:    ep,
			DeleteEpoch:     0,
			QueueID:         "q-same",
			HasSessionEpoch: true,
			HasDeleteEpoch:  true,
		}
		m.AddPendingReconfirmEntriesWithOrigin(s.ID, PendingReconfirmRef{
			EntryID:   "q-same",
			OriginKey: key,
			Prompt:    QueuedPrompt{ID: "q-same", Text: "v1"},
		})
		oldRefs, _, _ := m.PendingReconfirmRefs(s.ID)
		m.ClearPendingReconfirmEntries(s.ID)
		m.AddPendingReconfirmEntriesWithOrigin(s.ID, PendingReconfirmRef{
			EntryID:   "q-same",
			OriginKey: key,
			Prompt:    QueuedPrompt{ID: "q-same", Text: "v2"},
		})
		newRefs, _, _ := m.PendingReconfirmRefs(s.ID)
		if len(oldRefs) != 1 || len(newRefs) != 1 {
			t.Fatalf("unexpected ref counts: %d %d", len(oldRefs), len(newRefs))
		}
		if oldRefs[0].EntryVersion == newRefs[0].EntryVersion {
			t.Fatal("reinserted same-ID entry must receive a new EntryVersion")
		}
		// Even with ListRevision zeroed, old EntryVersion MUST be rejected!
		oldRefNoRev := oldRefs[0].Clone()
		oldRefNoRev.ListRevision = 0
		if _, ok := m.CompareAndRemovePendingReconfirm(s.ID, oldRefNoRev); ok {
			t.Fatal("old EntryVersion must be rejected after clear+reinsert")
		}
		removed, ok := m.CompareAndRemovePendingReconfirm(s.ID, newRefs[0])
		if !ok || removed.Prompt.Text != "v2" {
			t.Fatalf("expected valid removal of v2, got (%+v, %v)", removed, ok)
		}
	})

	t.Run("delete-and-recreate-same-id-blocks-remount-and-clears-entries", func(t *testing.T) {
		ws := t.TempDir()
		storeDir := t.TempDir()
		storeA := NewSessionStore(storeDir)
		storeB := NewSessionStore(storeDir)
		mgrA := NewManager(nil, storeA, nil)
		mgrB := NewManager(nil, storeB, nil)
		defer mgrA.Close()
		defer mgrB.Close()

		s := NewDraftSession(ws, "from", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		s.Messages = []Message{{ID: "u1", Role: "user", Text: "seed", Done: true}}
		if err := storeA.Save(s); err != nil {
			t.Fatal(err)
		}
		loadedA, err := storeA.Load(ws, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		mgrA.PutSession(loadedA)
		baseEp, baseWS, baseDelSeq, _, ok := mgrA.SessionRemountBaseline(s.ID)
		if !ok {
			t.Fatal("expected baseline")
		}
		mgrA.AddPendingReconfirmEntriesWithOrigin(s.ID, PendingReconfirmRef{
			EntryID: "q-del",
			OriginKey: ReconfirmOriginKey{
				SessionID:       s.ID,
				SessionEpoch:    baseEp,
				DeleteEpoch:     mgrA.SessionDeleteEpoch(s.ID),
				QueueID:         "q-del",
				HasSessionEpoch: true,
				HasDeleteEpoch:  true,
			},
			Prompt: QueuedPrompt{ID: "q-del", Text: "before delete"},
		})
		oldRefs, _, _ := mgrA.PendingReconfirmRefs(s.ID)

		// Another window deletes s.ID and creates a brand-new session with the SAME ID!
		if err := mgrB.DeleteSession(ws, s.ID); err != nil {
			t.Fatal(err)
		}
		recreated := NewDraftSession(ws, "to", BackendOpenAICompat, "m2", ModeAgent, ApprovalAuto)
		recreated.ID = s.ID
		recreated.Messages = []Message{{ID: "u2", Role: "user", Text: "fresh", Done: true}}
		if err := storeB.Save(recreated); err != nil {
			t.Fatal(err)
		}
		reloaded, err := storeA.Load(ws, s.ID)
		if err != nil {
			t.Fatal(err)
		}

		// Conditional continuous remount MUST reject crossing a deletion generation!
		if _, migrated, err := mgrA.RemountSessionIfContinuous(s.ID, baseEp, baseWS, baseDelSeq, reloaded); !errors.Is(err, ErrSessionReplaced) || migrated {
			t.Fatalf("RemountSessionIfContinuous across delete+recreate = (migrated=%v, err=%v), want (false, ErrSessionReplaced)", migrated, err)
		}

		// Local DeleteSession clears pending entries and increments delete epoch so
		// recreated same-ID session starts clean and rejects old delete-epoch refs.
		if err := mgrA.DeleteSession(ws, s.ID); err != nil {
			t.Fatal(err)
		}
		mgrA.PutSession(reloaded)
		if got := mgrA.PendingReconfirmEntries(s.ID); len(got) != 0 {
			t.Fatalf("recreated session after DeleteSession must not inherit entries: %+v", got)
		}
		if _, ok := mgrA.CompareAndRemovePendingReconfirm(s.ID, oldRefs[0]); ok {
			t.Fatal("old delete-epoch ref must be rejected on recreated session")
		}
		mgrA.AddPendingReconfirmEntriesWithOrigin(s.ID, oldRefs[0])
		if got := mgrA.PendingReconfirmEntries(s.ID); len(got) != 0 {
			t.Fatalf("old delete-epoch insert must be ignored on recreated session: %+v", got)
		}
	})

	t.Run("put-session-migrates-same-workspace-and-clears-different-workspace", func(t *testing.T) {
		ws1 := t.TempDir()
		ws2 := t.TempDir()
		m := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer m.Close()

		s1 := NewDraftSession(ws1, "from", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		m.PutSession(s1)
		ep1 := m.SessionEpoch(s1.ID)
		origKey := ReconfirmOriginKey{
			SessionID:       s1.ID,
			SessionEpoch:    ep1,
			DeleteEpoch:     0,
			QueueID:         "q-put",
			SegmentID:       7,
			HasSessionEpoch: true,
			HasDeleteEpoch:  true,
			HasSegmentID:    true,
		}
		m.AddPendingReconfirmEntriesWithOrigin(s1.ID, PendingReconfirmRef{
			EntryID:   "q-put",
			OriginKey: origKey,
			Prompt:    QueuedPrompt{ID: "q-put", Text: "keep across same ws"},
		})

		// Replace with same ID & same workspace -> migrates owner epoch, keeps OriginKey!
		s2 := NewDraftSession(ws1, "to", BackendOpenAICompat, "m2", ModeAgent, ApprovalAuto)
		s2.ID = s1.ID
		m.PutSession(s2)
		ep2 := m.SessionEpoch(s1.ID)
		refs, gotEp, _ := m.PendingReconfirmRefs(s1.ID)
		if len(refs) != 1 || gotEp != ep2 || ep2 <= ep1 {
			t.Fatalf("PutSession(same ws) refs=%+v ep=%d->%d", refs, ep1, ep2)
		}
		if refs[0].OriginKey != origKey || refs[0].OwnerSessionEpoch != ep2 {
			t.Fatalf("PutSession(same ws) failed to preserve OriginKey or update OwnerSessionEpoch: %+v", refs[0])
		}

		// Replace with same ID & DIFFERENT workspace -> MUST NOT migrate!
		s3 := NewDraftSession(ws2, "to", BackendOpenAICompat, "m2", ModeAgent, ApprovalAuto)
		s3.ID = s1.ID
		m.PutSession(s3)
		if got := m.PendingReconfirmEntries(s1.ID); len(got) != 0 {
			t.Fatalf("PutSession(different ws) must not migrate stale entries: %+v", got)
		}
	})

	t.Run("queued-item-quarantined-preserves-original-origin-across-remount", func(t *testing.T) {
		ws := t.TempDir()
		m := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer m.Close()

		entered := make(chan TurnRequest, 1)
		release := make(chan struct{})
		beA := &r23GuardCaptureBackend{id: "a", entered: entered, release: release}
		beB := &r23GuardCaptureBackend{id: "b", entered: make(chan TurnRequest, 1), release: make(chan struct{})}
		m.RegisterBackend(beA)
		m.RegisterBackend(beB)

		s := NewDraftSession(ws, "a", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		m.PutSession(s)
		ep1 := m.SessionEpoch(s.ID)
		if err := m.SendPrompt(s, "a", "turn 1", nil, false); err != nil {
			t.Fatal(err)
		}
		<-entered
		if !m.QueueFollowUp(s.ID, "queued-for-a") {
			t.Fatal("QueueFollowUp failed")
		}
		queued := m.QueuedPrompts(s.ID)
		if len(queued) != 1 {
			t.Fatalf("expected 1 queued prompt, got %d", len(queued))
		}
		qid := queued[0].ID

		// Switch backend to B -> stop classifies & quarantines queued-for-a preserving OriginKey!
		m.UpdateSession(s.ID, func(v *Session) { v.BackendID = "b" })
		elig, quar := m.CancelAndTakeQueuedClassified(s.ID)
		close(release)
		r21WaitTurnIdle(t, m, s.ID)
		if len(elig) != 0 || len(quar) != 1 || quar[0].ID != qid {
			t.Fatalf("CancelAndTakeQueuedClassified = (elig=%d, quar=%+v)", len(elig), quar)
		}

		// Remount via PutSession (ep1 -> ep2) and verify OriginKey stayed at ep1!
		sRefresh := NewDraftSession(ws, "b", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		sRefresh.ID = s.ID
		m.PutSession(sRefresh)
		ep2 := m.SessionEpoch(s.ID)
		refs, ownerEp, _ := m.PendingReconfirmRefs(s.ID)
		if len(refs) != 1 || ownerEp != ep2 || ep2 <= ep1 {
			t.Fatalf("PendingReconfirmRefs = (%+v, %d), ep1=%d ep2=%d", refs, ownerEp, ep1, ep2)
		}
		if !refs[0].OriginKey.HasSessionEpoch || refs[0].OriginKey.SessionEpoch != ep1 {
			t.Fatalf("quarantined OriginKey.SessionEpoch = (%v, %d), want (true, %d)",
				refs[0].OriginKey.HasSessionEpoch, refs[0].OriginKey.SessionEpoch, ep1)
		}
		if refs[0].OriginKey.QueueID != qid || refs[0].OwnerSessionEpoch != ep2 {
			t.Fatalf("unexpected ref after remount: %+v", refs[0])
		}
		if !slices.Equal([]string{refs[0].Prompt.Text}, []string{"queued-for-a"}) {
			t.Fatalf("unexpected quarantined text: %q", refs[0].Prompt.Text)
		}
	})

	t.Run("remount-rejects-running-and-stale-epoch", func(t *testing.T) {
		ws := t.TempDir()
		m := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer m.Close()

		entered := make(chan TurnRequest, 1)
		release := make(chan struct{})
		be := &r23GuardCaptureBackend{id: "a", entered: entered, release: release}
		m.RegisterBackend(be)

		s := NewDraftSession(ws, "a", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		m.PutSession(s)
		ep1, baseWS, baseDelSeq, _, ok := m.SessionRemountBaseline(s.ID)
		if !ok {
			t.Fatal("expected baseline")
		}
		refreshed := NewDraftSession(ws, "a", BackendOpenAICompat, "m1", ModeAgent, ApprovalAuto)
		refreshed.ID = s.ID

		// Wrong owner epoch rejected.
		if _, _, err := m.RemountSessionIfContinuous(s.ID, ep1+99, baseWS, baseDelSeq, refreshed); !errors.Is(err, ErrSessionReplaced) {
			t.Fatalf("wrong epoch err = %v, want ErrSessionReplaced", err)
		}

		// Running session rejected with ErrSessionBusy.
		if err := m.SendPrompt(s, "a", "busy", nil, false); err != nil {
			t.Fatal(err)
		}
		<-entered
		if _, _, err := m.RemountSessionIfContinuous(s.ID, ep1, baseWS, baseDelSeq, refreshed); !errors.Is(err, ErrSessionBusy) {
			t.Fatalf("running session remount err = %v, want ErrSessionBusy", err)
		}
		close(release)
		r21WaitTurnIdle(t, m, s.ID)
	})
}
