package ui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
)

// TestR23UIA1TurnRootSnapshotAndWriteGuard verifies Work Package A1 (P0-1) UI
// safeguards:
//   - recordTurnRootSnapshot freezes VisibleAtAdmission from ActiveTurnScopeBinding
//     and never authorizes roots attached after turn admission.
//   - canToolWritePaths rejects late-attached 3rd roots and re-attached roots
//     for both editor_edit and git_stage while continuing to allow roots present
//     at admission (including explicit single-root visible siblings and sibling
//     attachments).
//   - Transferring window ownership (owner-late) or external session route drift
//     (external-late) causes canToolWritePaths to deny immediately.
func TestR23UIA1TurnRootSnapshotAndWriteGuard(t *testing.T) {
	t.Run("late-attached-and-reattached-roots-denied", func(t *testing.T) {
		a, _ := newPlanATestApp(t)
		q := r15TestUIQueue(t, a)
		r := newR17RouteRecorder(t)
		m := a.ai.mgr
		from, _, sid := r21SeedTwoBackends(t, a, r)

		mainDir := a.eng.RootDir()
		otherDir := filepath.Join(t.TempDir(), "other")
		peerDir := filepath.Join(t.TempDir(), "peer")
		r15TestInitRepo(t, otherDir)
		r15TestInitRepo(t, peerDir)
		r22WriteFile(t, filepath.Join(mainDir, "local.txt"), "starting-local-23")
		r22WriteFile(t, filepath.Join(otherDir, "other.txt"), "starting-other-23")
		r22WriteFile(t, filepath.Join(peerDir, "doc.txt"), "starting-peer-23")

		if _, _, err := a.eng.AddWorkspaceRoot(otherDir); err != nil {
			t.Fatalf("AddWorkspaceRoot(other): %v", err)
		}
		if err := m.UpdateSessionErr(sid, func(s *ai.Session) {
			s.BackendID = from.ID()
			s.BackendKind = from.Kind()
			s.ScopeRoot = "" // All Projects
			s.Approval = ai.ApprovalAuto
		}); err != nil {
			t.Fatal(err)
		}

		a.ai.input = "hold turn open"
		a.submitAIComposer()
		select {
		case <-r.entered:
		case <-time.After(8 * time.Second):
			t.Fatalf("turn did not enter backend (status=%q)", a.statusMsg)
		}

		// Attach a brand-new 3rd root AFTER turn admission.
		if _, _, err := a.eng.AddWorkspaceRoot(peerDir); err != nil {
			t.Fatalf("AddWorkspaceRoot(peer): %v", err)
		}
		peerDoc := filepath.Join(peerDir, "doc.txt")
		localDoc := filepath.Join(mainDir, "local.txt")
		otherDoc := filepath.Join(otherDir, "other.txt")

		// Late-attached root MUST be rejected for both edit and git_stage.
		if err := a.canToolWritePaths(m, sid, "editor_edit", []string{peerDoc}); err == nil {
			t.Fatal("canToolWritePaths MUST reject editor_edit on late-attached 3rd root")
		}
		if err := a.canToolWritePaths(m, sid, "git_stage", []string{peerDoc}); err == nil {
			t.Fatal("canToolWritePaths MUST reject git_stage on late-attached 3rd root")
		}

		// Roots already visible at admission MUST still be allowed (new-local & sibling).
		if err := a.canToolWritePaths(m, sid, "editor_edit", []string{localDoc}); err != nil {
			t.Fatalf("canToolWritePaths unexpectedly rejected admission-time main root: %v", err)
		}
		if err := a.canToolWritePaths(m, sid, "editor_edit", []string{otherDoc}); err != nil {
			t.Fatalf("canToolWritePaths unexpectedly rejected admission-time sibling root: %v", err)
		}

		// Removing and re-attaching an admission-time root changes its attachSeq;
		// canToolWritePaths MUST reject the re-attached root too.
		if err := a.eng.RemoveWorkspaceRoot(otherDir); err != nil {
			t.Fatalf("RemoveWorkspaceRoot(other): %v", err)
		}
		if _, _, err := a.eng.AddWorkspaceRoot(otherDir); err != nil {
			t.Fatalf("re-AddWorkspaceRoot(other): %v", err)
		}
		if err := a.canToolWritePaths(m, sid, "editor_edit", []string{otherDoc}); err == nil {
			t.Fatal("canToolWritePaths MUST reject re-attached root with new attachSeq")
		}
		if err := a.canToolWritePaths(m, sid, "git_stage", []string{otherDoc}); err == nil {
			t.Fatal("canToolWritePaths MUST reject git_stage on re-attached root with new attachSeq")
		}

		close(r.release)
		r21WaitNotRunning(t, m, sid)
		r21DrainUI(q)
	})

	t.Run("explicit-single-root-visible-sibling-vs-late-third-root", func(t *testing.T) {
		a, _ := newPlanATestApp(t)
		q := r15TestUIQueue(t, a)
		r := newR17RouteRecorder(t)
		m := a.ai.mgr
		from, _, sid := r21SeedTwoBackends(t, a, r)

		peerDir := filepath.Join(t.TempDir(), "peer")
		lateDir := filepath.Join(t.TempDir(), "late")
		r15TestInitRepo(t, peerDir)
		r15TestInitRepo(t, lateDir)
		r22WriteFile(t, filepath.Join(peerDir, "doc.txt"), "peer-body")
		r22WriteFile(t, filepath.Join(lateDir, "doc.txt"), "late-body")

		if _, _, err := a.eng.AddWorkspaceRoot(peerDir); err != nil {
			t.Fatalf("AddWorkspaceRoot(peer): %v", err)
		}
		mainName := a.eng.WorkspaceRoots()[0].Name
		if err := m.UpdateSessionErr(sid, func(s *ai.Session) {
			s.BackendID = from.ID()
			s.BackendKind = from.Kind()
			s.ScopeRoot = mainName // explicit single-root; peer is visible sibling
			s.Approval = ai.ApprovalReview
		}); err != nil {
			t.Fatal(err)
		}

		a.ai.input = "hold turn"
		a.submitAIComposer()
		select {
		case <-r.entered:
		case <-time.After(8 * time.Second):
			t.Fatalf("turn did not enter backend (status=%q)", a.statusMsg)
		}

		// Attach 3rd root after admission.
		if _, _, err := a.eng.AddWorkspaceRoot(lateDir); err != nil {
			t.Fatalf("AddWorkspaceRoot(late): %v", err)
		}

		// Peer was visible at admission -> passes visible-upper-bound check
		// (cross-root approval is enforced by ApprovalBroker).
		if err := a.canToolWritePaths(m, sid, "editor_edit", []string{filepath.Join(peerDir, "doc.txt")}); err != nil {
			t.Fatalf("expected admission-time visible sibling to pass visible upper bound, got %v", err)
		}
		// Late 3rd root was NOT visible at admission -> MUST be rejected immediately.
		if err := a.canToolWritePaths(m, sid, "editor_edit", []string{filepath.Join(lateDir, "doc.txt")}); err == nil {
			t.Fatal("canToolWritePaths MUST reject late-attached root outside VisibleAtAdmission")
		}

		close(r.release)
		r21WaitNotRunning(t, m, sid)
		r21DrainUI(q)
	})

	t.Run("owner-late-and-external-late-denied", func(t *testing.T) {
		a, _ := newPlanATestApp(t)
		q := r15TestUIQueue(t, a)
		r := newR17RouteRecorder(t)
		m := a.ai.mgr
		from, _, sid := r21SeedTwoBackends(t, a, r)

		peerDir := filepath.Join(t.TempDir(), "peer")
		r15TestInitRepo(t, peerDir)
		peerDoc := filepath.Join(peerDir, "two.txt")
		r22WriteFile(t, peerDoc, "two")
		if _, _, err := a.eng.AddWorkspaceRoot(peerDir); err != nil {
			t.Fatal(err)
		}
		if err := m.UpdateSessionErr(sid, func(s *ai.Session) {
			s.BackendID = from.ID()
			s.BackendKind = from.Kind()
			s.Approval = ai.ApprovalAuto
		}); err != nil {
			t.Fatal(err)
		}

		a.ai.input = "hold turn"
		a.submitAIComposer()
		select {
		case <-r.entered:
		case <-time.After(8 * time.Second):
			t.Fatal("turn did not enter backend")
		}

		// Baseline allowed.
		if err := a.canToolWritePaths(m, sid, "git_stage", []string{peerDoc}); err != nil {
			t.Fatalf("baseline git_stage check failed: %v", err)
		}

		// owner-late: transfer peerDir to another window in Hub.
		hub := a.appHub()
		hub.RegisterWindowRoots("r23-other-win", []string{peerDir})
		t.Cleanup(func() { hub.UnregisterWindow("r23-other-win") })
		if err := a.canToolWritePaths(m, sid, "git_stage", []string{peerDoc}); err == nil || !strings.Contains(err.Error(), "window_ownership_lost") {
			t.Fatalf("expected window_ownership_lost after owner-late transfer, got %v", err)
		}
		hub.UnregisterWindow("r23-other-win")

		// external-late: another manager modifies the session's model on disk.
		otherMgr := ai.NewManager(a.eng, m.Store(), nil)
		t.Cleanup(otherMgr.Close)
		loaded, err := otherMgr.Store().Load(a.eng.RootDir(), sid)
		if err != nil || loaded == nil {
			t.Fatalf("load session in other manager: %v", err)
		}
		otherMgr.PutSession(loaded)
		if err := otherMgr.UpdateSessionErr(sid, func(s *ai.Session) {
			s.Model = "external-changed-model"
		}); err != nil {
			t.Fatalf("external model update failed: %v", err)
		}
		if err := a.canToolWritePaths(m, sid, "git_stage", []string{peerDoc}); err == nil || !strings.Contains(err.Error(), "backend_route_drift") {
			t.Fatalf("expected backend_route_drift after external-late update, got %v", err)
		}

		close(r.release)
		r21WaitNotRunning(t, m, sid)
		r21DrainUI(q)
	})
}

// TestR23UIA2DelayedSaveWithOriginRejectsRootSwap verifies Work Package A2
// (P0-2) UI safeguards:
//   - Delayed auto-save and format-and-save callbacks carry DocumentOrigin
//     captured at scheduling/action time and invoke SaveFileWithOrigin.
//   - If the workspace root is swapped on disk before the callback fires, the
//     stale unsaved buffer MUST NOT overwrite the replacement project's file,
//     and UI status reports the blocked save instead of claiming success.
//   - Positive control: saving an unmodified-root file succeeds normally.
func TestR23UIA2DelayedSaveWithOriginRejectsRootSwap(t *testing.T) {
	a, _ := newPlanATestApp(t)
	q := r15TestUIQueue(t, a)

	peerDir := filepath.Join(t.TempDir(), "peer")
	r15TestInitRepo(t, peerDir)
	docPath := filepath.Join(peerDir, "doc.txt")
	r22WriteFile(t, docPath, "BASE23 original-from-X")

	if _, _, err := a.eng.AddWorkspaceRoot(peerDir); err != nil {
		t.Fatalf("AddWorkspaceRoot(peer): %v", err)
	}

	// Open and dirty doc.txt in project X, capturing its pre-swap origin token.
	doc, err := a.eng.GetOrOpenDocument(docPath)
	if err != nil {
		t.Fatalf("GetOrOpenDocument: %v", err)
	}
	if _, err := a.eng.EditFile(context.Background(), engine.EditRequest{
		Path:    docPath,
		OldText: "original-from-X",
		NewText: "unsaved-from-X",
	}); err != nil {
		t.Fatalf("EditFile: %v", err)
	}
	originX := doc.Origin()
	verX := doc.Buffer.Version()
	if !originX.HasRoot || originX.OpenGeneration == 0 {
		t.Fatalf("expected populated DocumentOrigin, got %+v", originX)
	}

	// Positive control BEFORE swap: saving a sibling file in main root works.
	okPath := filepath.Join(a.eng.RootDir(), "safe.txt")
	r22WriteFile(t, okPath, "safe-before")
	okDoc, err := a.eng.GetOrOpenDocument(okPath)
	if err != nil {
		t.Fatalf("GetOrOpenDocument(safe): %v", err)
	}
	if _, err := a.eng.EditFile(context.Background(), engine.EditRequest{
		Path:    okPath,
		OldText: "safe-before",
		NewText: "safe-after",
	}); err != nil {
		t.Fatalf("EditFile(safe): %v", err)
	}
	a.autoSaveDocumentWithOrigin(a.eng, okDoc, okDoc.Origin(), okDoc.Buffer.Version(), false)
	r21DrainUI(q)
	if raw, err := os.ReadFile(okPath); err != nil || string(raw) != "safe-after" {
		t.Fatalf("positive control autoSaveDocumentWithOrigin failed: got %q (err=%v)", string(raw), err)
	}

	// Swap peerDir on disk to an unrelated replacement repo Y at the exact same path!
	if err := os.Rename(peerDir, peerDir+".orig"); err != nil {
		t.Fatalf("rename peerDir: %v", err)
	}
	r15TestInitRepo(t, peerDir)
	const replacementBody = "BASE23 replacement-from-Y"
	r22WriteFile(t, docPath, replacementBody)

	// 1. Stale delayed auto-save carrying originX MUST NOT overwrite repo Y!
	a.statusMsg = ""
	a.autoSaveDocumentWithOrigin(a.eng, doc, originX, verX, false)
	r21DrainUI(q)

	gotBytes, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read docPath after stale auto-save: %v", err)
	}
	if string(gotBytes) != replacementBody {
		t.Fatalf("stale auto-save overwrote replacement repo Y: got %q, want %q", string(gotBytes), replacementBody)
	}
	if strings.Contains(a.statusMsg, "已保存") {
		t.Fatalf("stale auto-save falsely claimed success: status=%q", a.statusMsg)
	}

	// 2. Stale format-and-save callback carrying originX MUST NOT overwrite repo Y either!
	a.statusMsg = ""
	staleTab := &editorTab{doc: doc}
	a.formatAndSaveTabWithOrigin(staleTab, originX)
	r21DrainUI(q)

	gotBytes, err = os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read docPath after stale formatAndSaveTabWithOrigin: %v", err)
	}
	if string(gotBytes) != replacementBody {
		t.Fatalf("stale formatAndSave overwrote replacement repo Y: got %q, want %q", string(gotBytes), replacementBody)
	}
	if strings.Contains(a.statusMsg, "已保存") {
		t.Fatalf("stale formatAndSave falsely claimed success: status=%q", a.statusMsg)
	}
}

// TestR23UICDelegationEpochAndConfirmOrdering verifies Work Package C UI
// safeguards:
//   - applyDeliveryOutcomeToHub permanently seals Delivered/Unknown via
//     ConfirmDeliveredWithToken even when invoked before AckDeliveryWithToken,
//     surviving DelegationService restart with zero reclaimability.
//   - MarkParentSessionDeletedForEpoch and CompensateUnsentDeliveryForSessionEpoch
//     strictly scope deletion/compensation to att.DelEpoch so a late epoch-0
//     callback cannot seal or mutate an epoch-1 delivery for a recreated session.
func TestR23UICDelegationEpochAndConfirmOrdering(t *testing.T) {
	a, _ := newPlanATestApp(t)
	dir := t.TempDir()
	root := t.TempDir()
	hub := ai.NewHub(dir)
	svc := hub.Delegations()

	const parentID = "r23-parent-c"
	// Epoch 0 delivery (confirmed before ACK).
	rec0, _, err := svc.Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:   parentID,
		ParentDeleteEpoch: 0,
		RepoCanonicalID:   root,
		Prompt:            "epoch-0-confirm-before-ack",
	})
	if err != nil {
		t.Fatal(err)
	}
	dlv0, _, err := svc.Complete(rec0.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "epoch-0-summary",
	}, ai.ParentDeliveryContext{RepoCanonicalID: root})
	if err != nil || dlv0 == nil {
		t.Fatalf("complete epoch 0: %v", err)
	}
	claimed0, err := svc.ClaimDelivery(parentID, dlv0.DeliveryID)
	if err != nil {
		t.Fatalf("claim epoch 0: %v", err)
	}

	// Delivered outcome arrives BEFORE any AckDeliveryWithToken call.
	a.applyDeliveryOutcomeToHub(hub, ai.DeliveryAttempt{
		DeliveryID: dlv0.DeliveryID,
		ClaimToken: claimed0.ClaimToken,
		SessionID:  parentID,
		DelEpoch:   0,
		Outcome:    ai.DeliveryOutcomeDelivered,
	}, true)

	// Late ACK with same token stays idempotent (nil), and restart sees 0 pending & no reclaim.
	if err := svc.AckDeliveryWithToken(parentID, dlv0.DeliveryID, claimed0.ClaimToken); err != nil {
		t.Fatalf("late same-token ACK after Delivered seal failed: %v", err)
	}
	svcReloaded := ai.NewDelegationService(dir)
	if pend := svcReloaded.PendingDeliveriesFor(parentID); len(pend) != 0 {
		t.Fatalf("expected 0 pending after restart, got %+v", pend)
	}
	if c, err := svcReloaded.ClaimDelivery(parentID, dlv0.DeliveryID); c != nil || err == nil {
		t.Fatalf("confirmed-before-ack delivery was reclaimable after restart: c=%+v err=%v", c, err)
	}

	// Epoch isolation: dispatch an epoch-1 delivery (simulating recreated same-ID session)
	// and fire a stale epoch-0 SessionReplaced callback -> epoch-1 delivery MUST survive!
	rec1, _, err := svc.Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:   parentID,
		ParentDeleteEpoch: 1,
		RepoCanonicalID:   root,
		Prompt:            "epoch-1-recreated",
	})
	if err != nil {
		t.Fatal(err)
	}
	dlv1, _, err := svc.Complete(rec1.DelegationID, ai.DelegationResult{
		ExecState: ai.ExecCompleted,
		Summary:   "epoch-1-summary",
	}, ai.ParentDeliveryContext{RepoCanonicalID: root})
	if err != nil || dlv1 == nil {
		t.Fatalf("complete epoch 1: %v", err)
	}

	a.applyDeliveryOutcomeToHub(hub, ai.DeliveryAttempt{
		DeliveryID:      "stale-epoch0-dlv",
		ClaimToken:      "stale-tok",
		SessionID:       parentID,
		DelEpoch:        0,
		SessionReplaced: true,
		Outcome:         ai.DeliveryOutcomeGuaranteedUnsent,
	}, true)

	pend1 := svc.PendingDeliveriesFor(parentID)
	if len(pend1) != 1 || pend1[0].DeliveryID != dlv1.DeliveryID {
		t.Fatalf("stale epoch-0 delete callback sealed epoch-1 delivery: pend=%+v", pend1)
	}

	// Epoch-guarded compensation: wrong epoch must NOT compensate; matching epoch MUST compensate.
	claimed1, err := svc.ClaimDelivery(parentID, dlv1.DeliveryID)
	if err != nil {
		t.Fatalf("claim epoch 1: %v", err)
	}
	if err := svc.AckDeliveryWithToken(parentID, dlv1.DeliveryID, claimed1.ClaimToken); err != nil {
		t.Fatalf("ack epoch 1: %v", err)
	}
	a.applyDeliveryOutcomeToHub(hub, ai.DeliveryAttempt{
		DeliveryID: dlv1.DeliveryID,
		ClaimToken: claimed1.ClaimToken,
		SessionID:  parentID,
		DelEpoch:   0, // wrong delete epoch!
		Outcome:    ai.DeliveryOutcomeGuaranteedUnsent,
	}, true)
	if len(svc.PendingDeliveriesFor(parentID)) != 0 {
		t.Fatal("mismatched DelEpoch unexpectedly compensated epoch-1 delivery")
	}
	a.applyDeliveryOutcomeToHub(hub, ai.DeliveryAttempt{
		DeliveryID: dlv1.DeliveryID,
		ClaimToken: claimed1.ClaimToken,
		SessionID:  parentID,
		DelEpoch:   1, // matching delete epoch!
		Outcome:    ai.DeliveryOutcomeGuaranteedUnsent,
	}, true)
	if pend := svc.PendingDeliveriesFor(parentID); len(pend) != 1 || pend[0].DeliveryID != dlv1.DeliveryID {
		t.Fatalf("matching DelEpoch failed to compensate GuaranteedUnsent delivery: pend=%+v", pend)
	}
}

// setupR23AmbiguousReconfirmFixture reproduces the exact stop-recovery +
// no-selection string-only sync ambiguous span state prior to backend switch /
// plan-conflict refresh.
func setupR23AmbiguousReconfirmFixture(t *testing.T, text string, withAttachment bool) (
	a *App,
	q chan func(),
	r *r17RouteRecorder,
	from *ai.OpenAICompatBackend,
	to *ai.OpenAICompatBackend,
	sid string,
	qid string,
) {
	t.Helper()
	a, _ = newPlanATestApp(t)
	q = r15TestUIQueue(t, a)
	r = newR17RouteRecorder(t)
	from, to, sid = r21SeedTwoBackends(t, a, r)
	m := a.ai.mgr

	a.ai.input = "hold"
	a.submitAIComposer()
	select {
	case <-r.entered:
	case <-time.After(8 * time.Second):
		t.Fatalf("turn 1 did not enter backend (status=%q)", a.statusMsg)
	}

	a.ai.input = text
	if withAttachment {
		a.ai.attachments = []ai.ContextAttachment{{
			Kind:    "file",
			Label:   "orig-r23.go",
			Path:    "orig-r23.go",
			Content: "R23-ATTACHMENT-PAYLOAD",
		}}
	}
	a.submitAIComposer()
	queued := m.QueuedPrompts(sid)
	if len(queued) != 1 {
		t.Fatalf("expected 1 queued prompt, got %d", len(queued))
	}
	qid = queued[0].ID

	// Duplicate user draft in composer + Stop recovery -> "text\ntext".
	a.ai.input = text
	a.stopAITurnPreservingQueue(sid)
	close(r.release)
	r21WaitNotRunning(t, m, sid)
	r21DrainUI(q)
	if a.ai.input != text+"\n"+text {
		t.Fatalf("unexpected restored duplicate input: %q", a.ai.input)
	}

	// String-only edit without selection transition creates an ambiguous span.
	a.ai.input = text
	r21RenderComposerFrame(a, sid)
	return a, q, r, from, to, sid, qid
}

// TestR23UIEReconfirmPlanConflictRefreshAndStaleClick verifies Work Package E
// (P1-2 + stale-click + true inactive draft + delete/recreate rejection +
// fail-closed span matching).
func TestR23UIEReconfirmPlanConflictRefreshAndStaleClick(t *testing.T) {
	const dupText = "only-for-A23"

	t.Run("external-fill-no-duplication", func(t *testing.T) {
		a, q, r, _, to, sid, qid := setupR23AmbiguousReconfirmFixture(t, dupText, true)
		m := a.ai.mgr
		ws := a.eng.RootDir()

		beforeEpoch := m.SessionEpoch(sid)
		// Another window switches backend A -> B on disk.
		otherMgr := ai.NewManager(a.eng, m.Store(), nil)
		t.Cleanup(otherMgr.Close)
		otherMgr.RegisterBackend(to)
		loaded, err := otherMgr.Store().Load(ws, sid)
		if err != nil || loaded == nil {
			t.Fatalf("load session in other manager: %v", err)
		}
		otherMgr.PutSession(loaded)
		if err := otherMgr.UpdateSessionErr(sid, func(s *ai.Session) {
			s.BackendID = to.ID()
			s.BackendKind = to.Kind()
			s.Model = "model-two"
		}); err != nil {
			t.Fatalf("external backend switch: %v", err)
		}

		// Local window refreshes after plan conflict (continuous remount bumps epoch).
		a.refreshSessionAfterPlanConflict(ws, sid)
		afterEpoch := m.SessionEpoch(sid)
		if afterEpoch <= beforeEpoch {
			t.Fatalf("expected epoch to advance on refresh: %d -> %d", beforeEpoch, afterEpoch)
		}

		refs, ownerEp, _ := m.PendingReconfirmRefs(sid)
		if len(refs) != 1 || refs[0].EntryID != qid || ownerEp != afterEpoch {
			t.Fatalf("unexpected refs after refresh: ownerEp=%d refs=%+v", ownerEp, refs)
		}
		if refs[0].OriginKey.SessionEpoch != beforeEpoch {
			t.Fatalf("OriginKey.SessionEpoch was mutated: got %d, want immutable %d", refs[0].OriginKey.SessionEpoch, beforeEpoch)
		}
		if !a.ai.composerDoc.HasDriftedAmbiguity() {
			t.Fatal("expected composerDoc to be blocked with drifted ambiguity before explicit choice")
		}

		// Click "填入草稿" (Fill Draft without attachments) on the current rendered card.
		tt := ui.NewTester(func(c *ui.Context) {
			a.aiPendingReconfirmStrip(c, a.activePalette(c), sid, m.PendingReconfirmEntries(sid))
		}, 960, 530)
		tt.Frame()
		if err := tt.Click(a.tr("填入草稿", "Fill Draft")); err != nil {
			t.Fatalf("click Fill Draft: %v (texts=%v)", err, tt.Texts())
		}
		tt.Frame()

		if len(m.PendingReconfirmEntries(sid)) != 0 {
			t.Fatalf("expected pending list empty after Fill Draft, got %+v", m.PendingReconfirmEntries(sid))
		}
		if a.ai.composerDoc.HasDriftedAmbiguity() {
			t.Fatal("expected blocked=false after Fill Draft")
		}
		if cnt := strings.Count(a.ai.input, dupText); cnt != 1 {
			t.Fatalf("Fill Draft duplicated prompt text (count=%d): %q", cnt, a.ai.input)
		}
		if len(a.ai.attachments) != 0 {
			t.Fatalf("Fill Draft (text-only) must NOT restore prior attachments, got %+v", a.ai.attachments)
		}

		a.submitAIComposer()
		r21WaitNotRunning(t, m, sid)
		r21DrainUI(q)
		wire := r.snapshot()
		if len(wire) != 2 || !strings.HasPrefix(wire[1].host, "b") || strings.Contains(wire[1].body, "R23-ATTACHMENT-PAYLOAD") {
			t.Fatalf("expected 2nd request on B without old attachment, got %+v", wire)
		}
	})

	t.Run("external-attachments-restored-once-no-duplication", func(t *testing.T) {
		a, q, r, _, to, sid, qid := setupR23AmbiguousReconfirmFixture(t, dupText, true)
		m := a.ai.mgr
		ws := a.eng.RootDir()

		otherMgr := ai.NewManager(a.eng, m.Store(), nil)
		t.Cleanup(otherMgr.Close)
		otherMgr.RegisterBackend(to)
		loaded, err := otherMgr.Store().Load(ws, sid)
		if err != nil || loaded == nil {
			t.Fatal(err)
		}
		otherMgr.PutSession(loaded)
		if err := otherMgr.UpdateSessionErr(sid, func(s *ai.Session) {
			s.BackendID = to.ID()
			s.BackendKind = to.Kind()
			s.Model = "model-two"
		}); err != nil {
			t.Fatal(err)
		}

		a.refreshSessionAfterPlanConflict(ws, sid)
		if len(m.PendingReconfirmEntries(sid)) != 1 || m.PendingReconfirmEntries(sid)[0].ID != qid {
			t.Fatalf("unexpected pending entries: %+v", m.PendingReconfirmEntries(sid))
		}

		tt := ui.NewTester(func(c *ui.Context) {
			a.aiPendingReconfirmStrip(c, a.activePalette(c), sid, m.PendingReconfirmEntries(sid))
		}, 960, 530)
		tt.Frame()
		if err := tt.Click(a.tr("确认保留附件并填入", "Keep Attachments & Fill")); err != nil {
			t.Fatalf("click Keep Attachments & Fill: %v (texts=%v)", err, tt.Texts())
		}
		tt.Frame()

		if len(m.PendingReconfirmEntries(sid)) != 0 || a.ai.composerDoc.HasDriftedAmbiguity() {
			t.Fatalf("expected resolved & empty pending, blocked=%v rem=%+v", a.ai.composerDoc.HasDriftedAmbiguity(), m.PendingReconfirmEntries(sid))
		}
		if cnt := strings.Count(a.ai.input, dupText); cnt != 1 {
			t.Fatalf("Keep Attachments & Fill duplicated prompt text (count=%d): %q", cnt, a.ai.input)
		}
		if len(a.ai.attachments) != 1 || a.ai.attachments[0].Content != "R23-ATTACHMENT-PAYLOAD" {
			t.Fatalf("expected exactly 1 restored attachment, got %+v", a.ai.attachments)
		}

		a.submitAIComposer()
		r21WaitNotRunning(t, m, sid)
		r21DrainUI(q)
		wire := r.snapshot()
		if len(wire) != 2 || !strings.HasPrefix(wire[1].host, "b") || strings.Count(wire[1].body, "R23-ATTACHMENT-PAYLOAD") != 1 {
			t.Fatalf("expected 2nd request on B with attachment exactly once, got %+v", wire)
		}
	})

	t.Run("external-discard-unblocks-and-sends", func(t *testing.T) {
		a, q, r, _, to, sid, _ := setupR23AmbiguousReconfirmFixture(t, dupText, false)
		m := a.ai.mgr
		ws := a.eng.RootDir()

		otherMgr := ai.NewManager(a.eng, m.Store(), nil)
		t.Cleanup(otherMgr.Close)
		otherMgr.RegisterBackend(to)
		loaded, err := otherMgr.Store().Load(ws, sid)
		if err != nil || loaded == nil {
			t.Fatal(err)
		}
		otherMgr.PutSession(loaded)
		if err := otherMgr.UpdateSessionErr(sid, func(s *ai.Session) {
			s.BackendID = to.ID()
			s.BackendKind = to.Kind()
			s.Model = "model-two"
		}); err != nil {
			t.Fatal(err)
		}

		a.refreshSessionAfterPlanConflict(ws, sid)

		tt := ui.NewTester(func(c *ui.Context) {
			a.aiPendingReconfirmStrip(c, a.activePalette(c), sid, m.PendingReconfirmEntries(sid))
		}, 960, 530)
		tt.Frame()
		if err := tt.Click(a.tr("丢弃", "Discard")); err != nil {
			t.Fatalf("click Discard: %v", err)
		}
		tt.Frame()

		if len(m.PendingReconfirmEntries(sid)) != 0 || a.ai.composerDoc.HasDriftedAmbiguity() {
			t.Fatalf("discard did not unlock: rem=%d blocked=%v", len(m.PendingReconfirmEntries(sid)), a.ai.composerDoc.HasDriftedAmbiguity())
		}
		a.submitAIComposer()
		r21WaitNotRunning(t, m, sid)
		r21DrainUI(q)
		wire := r.snapshot()
		if len(wire) != 2 || !strings.HasPrefix(wire[1].host, "b") {
			t.Fatalf("expected 2nd request on B after discard, got %+v", wire)
		}
	})

	t.Run("stale-click-rejected-then-current-ref-succeeds", func(t *testing.T) {
		a, q, r, _, to, sid, _ := setupR23AmbiguousReconfirmFixture(t, dupText, false)
		m := a.ai.mgr
		ws := a.eng.RootDir()

		// Local backend switch quarantines the span at beforeEpoch.
		beforeEpoch := m.SessionEpoch(sid)
		r16ClickBackendOptionRow(t, a, sid, to, "Backend B", "model-two")

		// Capture render-time snapshot BEFORE refresh!
		oldRefs, oldOwnerEp, oldListRev := m.PendingReconfirmRefs(sid)
		if len(oldRefs) != 1 || oldOwnerEp != beforeEpoch {
			t.Fatalf("expected 1 pre-refresh ref at epoch %d, got ownerEp=%d refs=%+v", beforeEpoch, oldOwnerEp, oldRefs)
		}

		// Continuous plan-conflict refresh advances OwnerSessionEpoch & ListRevision.
		a.refreshSessionAfterPlanConflict(ws, sid)
		afterEpoch := m.SessionEpoch(sid)
		newRefs, newOwnerEp, newListRev := m.PendingReconfirmRefs(sid)
		if afterEpoch <= beforeEpoch || newOwnerEp != afterEpoch || newListRev <= oldListRev {
			t.Fatalf("refresh did not advance owner/listRev: epoch %d->%d listRev %d->%d", beforeEpoch, afterEpoch, oldListRev, newListRev)
		}
		if len(newRefs) != 1 || newRefs[0].OriginKey != oldRefs[0].OriginKey {
			t.Fatalf("OriginKey must stay immutable across refresh: old=%+v new=%+v", oldRefs[0].OriginKey, newRefs)
		}

		// 1. Stale click with captured pre-refresh PendingReconfirmRef MUST be rejected with ZERO mutation!
		if _, ok := a.ResolvePendingRef(m, sid, "", oldRefs[0], ReconfirmActionDiscard); ok {
			t.Fatal("stale ResolvePendingRef using pre-refresh snapshot MUST fail")
		}
		if len(m.PendingReconfirmEntries(sid)) != 1 || !a.ai.composerDoc.HasDriftedAmbiguity() || len(a.ai.composerDoc.ResolvedReconfirmKeys) != 0 {
			t.Fatalf("stale ResolvePendingRef mutated state: rem=%d blocked=%v resolved=%+v",
				len(m.PendingReconfirmEntries(sid)), a.ai.composerDoc.HasDriftedAmbiguity(), a.ai.composerDoc.ResolvedReconfirmKeys)
		}

		// 2. Clicking a UI button bound to oldRefs MUST also be rejected with ZERO mutation!
		staleTester := ui.NewTester(func(c *ui.Context) {
			a.aiPendingReconfirmStripWithRefs(c, a.activePalette(c), sid, oldRefs)
		}, 960, 530)
		staleTester.Frame()
		if err := staleTester.Click(a.tr("丢弃", "Discard")); err != nil {
			t.Fatalf("click stale button: %v", err)
		}
		staleTester.Frame()
		if len(m.PendingReconfirmEntries(sid)) != 1 || !a.ai.composerDoc.HasDriftedAmbiguity() {
			t.Fatalf("stale UI strip click mutated state: rem=%d blocked=%v", len(m.PendingReconfirmEntries(sid)), a.ai.composerDoc.HasDriftedAmbiguity())
		}

		// 3. Legacy stale-click passing pre-refresh SessionEpoch to ResolvePendingByID MUST fail!
		ps := m.PendingReconfirmEntries(sid)
		staleKey := a.reconfirmKeyForEntry(m, sid, ps[0])
		staleKey.SessionEpoch = beforeEpoch
		if _, ok := a.ResolvePendingByID(m, sid, "", staleKey, ps[0], 0, ReconfirmActionDiscard); ok {
			t.Fatal("legacy stale-click with pre-refresh SessionEpoch MUST fail")
		}
		if len(m.PendingReconfirmEntries(sid)) != 1 || !a.ai.composerDoc.HasDriftedAmbiguity() {
			t.Fatalf("legacy stale-click mutated state: rem=%d blocked=%v", len(m.PendingReconfirmEntries(sid)), a.ai.composerDoc.HasDriftedAmbiguity())
		}

		// 4. Current post-refresh ref SUCCEEDS cleanly and unblocks submit!
		if _, ok := a.ResolvePendingRef(m, sid, "", newRefs[0], ReconfirmActionDiscard); !ok {
			t.Fatal("current post-refresh ResolvePendingRef failed")
		}
		if len(m.PendingReconfirmEntries(sid)) != 0 || a.ai.composerDoc.HasDriftedAmbiguity() {
			t.Fatalf("current ref did not unlock: rem=%d blocked=%v", len(m.PendingReconfirmEntries(sid)), a.ai.composerDoc.HasDriftedAmbiguity())
		}
		a.submitAIComposer()
		r21WaitNotRunning(t, m, sid)
		r21DrainUI(q)
		if wire := r.snapshot(); len(wire) != 2 || !strings.HasPrefix(wire[1].host, "b") {
			t.Fatalf("expected submit to B after valid ref, got %+v", wire)
		}
	})

	t.Run("true-inactive-draft-refresh-and-resolve-without-corrupting-active-session", func(t *testing.T) {
		a, q, r, _, to, sidA, qidA := setupR23AmbiguousReconfirmFixture(t, dupText, true)
		m := a.ai.mgr
		ws := a.eng.RootDir()
		beforeEpochA := m.SessionEpoch(sidA)

		// Switch away from Session A to Session B so Session A lives ONLY in a.ai.drafts[sidA].
		sessB := ai.NewDraftSession(ws, to.ID(), to.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
		m.PutSession(sessB)
		a.selectAIConversation(sessB.ID)
		a.ai.input = "session-B-active-draft"
		a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Label: "b-only.go", Path: "b-only.go", Content: "B-CONTENT"}}
		a.syncComposerDocFromFields(sessB.ID, nil)

		// While Session B is active, another window switches Session A to backend B
		// and local window runs refreshSessionAfterPlanConflict on inactive Session A!
		otherMgr := ai.NewManager(a.eng, m.Store(), nil)
		t.Cleanup(otherMgr.Close)
		otherMgr.RegisterBackend(to)
		loadedA, err := otherMgr.Store().Load(ws, sidA)
		if err != nil || loadedA == nil {
			t.Fatal(err)
		}
		otherMgr.PutSession(loadedA)
		if err := otherMgr.UpdateSessionErr(sidA, func(s *ai.Session) {
			s.BackendID = to.ID()
			s.BackendKind = to.Kind()
			s.Model = "model-two"
		}); err != nil {
			t.Fatal(err)
		}

		a.refreshSessionAfterPlanConflict(ws, sidA)

		// Active Session B MUST remain completely untouched!
		if a.ai.activeID != sessB.ID || a.ai.input != "session-B-active-draft" || len(a.ai.attachments) != 1 || a.ai.attachments[0].Label != "b-only.go" {
			t.Fatalf("refreshing inactive session A corrupted active session B: active=%q input=%q atts=%+v", a.ai.activeID, a.ai.input, a.ai.attachments)
		}
		// Inactive Session A MUST have been reconciled & migrated in a.ai.drafts[sidA]!
		draftA, hasDraftA := a.ai.drafts[sidA]
		if !hasDraftA || draftA.doc == nil || !draftA.doc.HasDriftedAmbiguity() {
			t.Fatalf("expected inactive draft A to be blocked with drifted ambiguity: has=%v doc=%+v", hasDraftA, draftA.doc)
		}
		refsA, ownerEpA, _ := m.PendingReconfirmRefs(sidA)
		if len(refsA) != 1 || refsA[0].EntryID != qidA || ownerEpA <= beforeEpochA || refsA[0].OriginKey.SessionEpoch != beforeEpochA {
			t.Fatalf("unexpected inactive session A refs: ownerEp=%d before=%d refs=%+v", ownerEpA, beforeEpochA, refsA)
		}

		// Resolve Session A's pending entry (Keep Attachments & Fill) WITHOUT switching away from B!
		if _, ok := a.ResolvePendingRef(m, sidA, "", refsA[0], ReconfirmActionFillWithAttach); !ok {
			t.Fatal("ResolvePendingRef failed on true inactive draft A")
		}

		// Session B MUST STILL be active and completely untouched!
		if a.ai.activeID != sessB.ID || a.ai.input != "session-B-active-draft" || len(a.ai.attachments) != 1 || a.ai.attachments[0].Label != "b-only.go" {
			t.Fatalf("resolving inactive draft A corrupted active session B: active=%q input=%q atts=%+v", a.ai.activeID, a.ai.input, a.ai.attachments)
		}
		// Session A's inactive draft MUST be unblocked, non-duplicated, with attachment restored!
		if len(m.PendingReconfirmEntries(sidA)) != 0 {
			t.Fatalf("expected 0 pending entries for A, got %+v", m.PendingReconfirmEntries(sidA))
		}
		draftA = a.ai.drafts[sidA]
		if draftA.doc == nil || draftA.doc.HasDriftedAmbiguity() {
			t.Fatalf("expected inactive draft A unblocked, got %+v", draftA.doc)
		}
		if cnt := strings.Count(draftA.text, dupText); cnt != 1 {
			t.Fatalf("inactive draft A duplicated text (count=%d): %q", cnt, draftA.text)
		}
		if len(draftA.attachments) != 1 || draftA.attachments[0].Content != "R23-ATTACHMENT-PAYLOAD" {
			t.Fatalf("inactive draft A missing restored attachment: %+v", draftA.attachments)
		}

		// Switching back to Session A restores the resolved draft and submits cleanly to B!
		a.selectAIConversation(sidA)
		if a.ai.composerDoc.HasDriftedAmbiguity() {
			t.Fatal("switching back to resolved session A resurrected ambiguity")
		}
		a.submitAIComposer()
		r21WaitNotRunning(t, m, sidA)
		r21DrainUI(q)
		if wire := r.snapshot(); len(wire) != 2 || !strings.HasPrefix(wire[1].host, "b") || strings.Count(wire[1].body, "R23-ATTACHMENT-PAYLOAD") != 1 {
			t.Fatalf("expected session A submit to B with attachment once, got %+v", wire)
		}
	})

	t.Run("genuine-delete-and-recreate-same-id-never-migrates-or-unlocks", func(t *testing.T) {
		a, _, _, _, to, sid, qid := setupR23AmbiguousReconfirmFixture(t, dupText, false)
		m := a.ai.mgr
		ws := a.eng.RootDir()

		r16ClickBackendOptionRow(t, a, sid, to, "Backend B", "model-two")
		oldRefs, _, _ := m.PendingReconfirmRefs(sid)
		if len(oldRefs) != 1 || oldRefs[0].OriginKey.DeleteEpoch != 0 {
			t.Fatalf("expected 1 pre-delete ref at DeleteEpoch=0, got %+v", oldRefs)
		}

		// Switch away so old draft sits in a.ai.drafts[sid] too.
		other := ai.NewDraftSession(ws, to.ID(), to.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
		m.PutSession(other)
		a.selectAIConversation(other.ID)

		// Genuine DeleteSession + recreate with the EXACT SAME session ID!
		if err := m.DeleteSession(ws, sid); err != nil {
			t.Fatalf("DeleteSession: %v", err)
		}
		recreated := ai.NewDraftSession(ws, to.ID(), to.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
		recreated.ID = sid
		if err := m.Store().Save(recreated); err != nil {
			t.Fatalf("Save recreated session: %v", err)
		}
		m.PutSession(recreated)

		// Recreated session MUST NOT inherit pending entries or old drafts!
		if pend := m.PendingReconfirmEntries(sid); len(pend) != 0 {
			t.Fatalf("recreated session inherited deleted session's pending entries: %+v", pend)
		}
		a.selectAIConversation(sid)
		if a.ai.input != "" || a.ai.composerDoc.HasDriftedAmbiguity() {
			t.Fatalf("recreated session inherited old deleted draft: input=%q blocked=%v", a.ai.input, a.ai.composerDoc.HasDriftedAmbiguity())
		}
		if a.ai.composerDoc.SessionKey.DeleteEpoch != 1 {
			t.Fatalf("expected recreated composerDoc DeleteEpoch=1, got %d", a.ai.composerDoc.SessionKey.DeleteEpoch)
		}

		// Even if the recreated session creates a brand-new ambiguous span with
		// the exact same QueueID & text, oldRefs[0] (from DeleteEpoch 0) MUST NOT unlock it!
		a.ai.input = dupText
		a.ai.lastObservedInput = dupText
		snapNew, _ := m.SessionSnapshot(sid)
		origNew := captureUnsentPromptOriginWithMgr(m, snapNew, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origNew, []ai.QueuedPrompt{{ID: qid, Text: dupText}}) {
			t.Fatal("restore into recreated session failed")
		}
		a.ai.input = dupText
		r21RenderComposerFrame(a, sid)
		if err := m.UpdateSessionErr(sid, func(s *ai.Session) { s.Model = "model-three" }); err != nil {
			t.Fatal(err)
		}
		a.reconcileRecoveredComposerForSession(sid)
		if !a.ai.composerDoc.HasDriftedAmbiguity() || len(m.PendingReconfirmEntries(sid)) != 1 {
			t.Fatalf("expected recreated session to have its own fresh ambiguity & pending entry")
		}

		// Forging oldRefs[0] (DeleteEpoch 0) against recreated session MUST fail with ZERO mutation!
		if _, ok := a.ResolvePendingRef(m, sid, "", oldRefs[0], ReconfirmActionDiscard); ok {
			t.Fatal("old DeleteEpoch=0 PendingReconfirmRef unlocked recreated DeleteEpoch=1 session!")
		}
		if !a.ai.composerDoc.HasDriftedAmbiguity() || len(m.PendingReconfirmEntries(sid)) != 1 {
			t.Fatalf("stale pre-delete ref mutated recreated session: blocked=%v rem=%d",
				a.ai.composerDoc.HasDriftedAmbiguity(), len(m.PendingReconfirmEntries(sid)))
		}
	})

	t.Run("fail-closed-mismatched-origin-key-and-clone-empty-map", func(t *testing.T) {
		doc := NewComposerDocument(ComposerSessionKey{SessionID: "s1", SessionEpoch: 2, DeleteEpoch: 0})
		doc.ResolvedReconfirmKeys = make(map[ReconfirmKey]bool) // non-nil empty map!
		cloned := doc.Clone()
		cloned.ResolvedReconfirmKeys[ReconfirmKey{SessionID: "s1", QueueID: "q1"}] = true
		if len(doc.ResolvedReconfirmKeys) != 0 {
			t.Fatal("ComposerDocument.Clone aliased non-nil empty ResolvedReconfirmKeys map")
		}

		// Build a doc with an unresolved drifted ambiguous span at SessionEpoch=2, SegmentID=1.
		doc.Text = "ambig"
		doc.Spans = []ComposerSpan{{
			SegmentID:        1,
			QueueID:          "q-same",
			SessionID:        "s1",
			Origin:           unsentPromptOrigin{HasOrigin: true, SessionEpoch: 2, HasSessionEpoch: true, DelEpoch: 0, HasDeleteEpoch: true},
			OriginalText:     "ambig",
			Start:            0,
			End:              len("ambig"),
			State:            ComposerSpanAmbiguous,
			DriftedAmbiguous: true,
			Quarantined:      true,
		}}

		// Mismatched SessionEpoch (3 != 2) on same QueueID MUST fail closed
		// AND leave ResolvedReconfirmKeys untouched!
		badKey := ReconfirmKey{
			SessionID:       "s1",
			SessionEpoch:    3,
			HasSessionEpoch: true,
			DeleteEpoch:     0,
			HasDeleteEpoch:  true,
			QueueID:         "q-same",
			SegmentID:       1,
			HasSegmentID:    true,
		}
		if prepareComposerDocForReconfirmAction(doc, badKey, ai.QueuedPrompt{ID: "q-same", Text: "ambig"}, ReconfirmActionDiscard) {
			t.Fatal("prepareComposerDocForReconfirmAction MUST fail closed when OriginKey epoch mismatches ambiguous span")
		}
		if !doc.HasDriftedAmbiguity() || len(doc.ResolvedReconfirmKeys) != 0 {
			t.Fatalf("failed match mutated doc state: blocked=%v resolved=%+v", doc.HasDriftedAmbiguity(), doc.ResolvedReconfirmKeys)
		}
	})

	t.Run("review-tab-banner-stale-ref-rejected-and-current-ref-succeeds-on-inactive-session", func(t *testing.T) {
		a, _, _, _, to, sidA, _ := setupR23AmbiguousReconfirmFixture(t, dupText, false)
		m := a.ai.mgr
		ws := a.eng.RootDir()

		r16ClickBackendOptionRow(t, a, sidA, to, "Backend B", "model-two")
		staleRefs, _, _ := m.PendingReconfirmRefs(sidA)
		if len(staleRefs) != 1 {
			t.Fatalf("expected 1 stale ref before refresh, got %+v", staleRefs)
		}

		// Switch active conversation to B so A is truly inactive.
		sessB := ai.NewDraftSession(ws, to.ID(), to.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
		m.PutSession(sessB)
		a.selectAIConversation(sessB.ID)
		a.ai.input = "untouched-B-draft"
		a.syncComposerDocFromFields(sessB.ID, nil)

		// Refresh inactive session A.
		a.refreshSessionAfterPlanConflict(ws, sidA)
		curRefs, _, _ := m.PendingReconfirmRefs(sidA)
		if len(curRefs) != 1 || curRefs[0].OwnerSessionEpoch == staleRefs[0].OwnerSessionEpoch {
			t.Fatalf("expected migrated ref after refresh: stale=%+v cur=%+v", staleRefs, curRefs)
		}

		rt := &agentReviewTab{key: "rt-r23-inactive", repoRoot: ws}

		// 1. Clicking Discard on review tab banner bound to STALE pre-refresh ref MUST do nothing!
		staleBanner := ui.NewTester(func(c *ui.Context) {
			a.renderAgentPendingReconfirmBannerWithRefs(c, a.activePalette(c), rt, m, sidA, staleRefs, false)
		}, 900, 580)
		staleBanner.Frame()
		if err := staleBanner.Click(a.tr("丢弃", "Discard")); err != nil {
			t.Fatalf("click stale review banner Discard: %v", err)
		}
		staleBanner.Frame()
		if len(m.PendingReconfirmEntries(sidA)) != 1 || !a.ai.drafts[sidA].doc.HasDriftedAmbiguity() {
			t.Fatalf("stale review banner click mutated inactive draft A: rem=%d blocked=%v",
				len(m.PendingReconfirmEntries(sidA)), a.ai.drafts[sidA].doc.HasDriftedAmbiguity())
		}
		if a.ai.activeID != sessB.ID || a.ai.input != "untouched-B-draft" {
			t.Fatalf("stale review banner click corrupted active session B: active=%q input=%q", a.ai.activeID, a.ai.input)
		}

		// 2. Clicking Discard on review tab banner bound to CURRENT post-refresh ref resolves A without touching B!
		curBanner := ui.NewTester(func(c *ui.Context) {
			a.renderAgentPendingReconfirmBannerWithRefs(c, a.activePalette(c), rt, m, sidA, curRefs, false)
		}, 900, 580)
		curBanner.Frame()
		if err := curBanner.Click(a.tr("丢弃", "Discard")); err != nil {
			t.Fatalf("click current review banner Discard: %v", err)
		}
		curBanner.Frame()
		if len(m.PendingReconfirmEntries(sidA)) != 0 || a.ai.drafts[sidA].doc.HasDriftedAmbiguity() {
			t.Fatalf("current review banner click did not resolve inactive draft A: rem=%d blocked=%v",
				len(m.PendingReconfirmEntries(sidA)), a.ai.drafts[sidA].doc.HasDriftedAmbiguity())
		}
		if a.ai.activeID != sessB.ID || a.ai.input != "untouched-B-draft" {
			t.Fatalf("current review banner Discard corrupted active session B: active=%q input=%q", a.ai.activeID, a.ai.input)
		}
	})
}
