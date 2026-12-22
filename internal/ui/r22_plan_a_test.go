package ui

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
)

func r22ChooseScopeRoot(t *testing.T, a *App, sid, label string) {
	t.Helper()
	tt := ui.NewTester(func(c *ui.Context) {
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		a.aiScopePopover(c, a.activePalette(c), snap)
	}, 900, 680)
	tt.Frame()
	if err := tt.Click(label); err != nil {
		t.Fatalf("click scope root %q failed: %v (texts=%v)", label, err, tt.Texts())
	}
	tt.Frame()
	snap, _ := a.ai.mgr.SessionSnapshot(sid)
	if snap.ScopeRoot != label {
		t.Fatalf("scope root did not commit: got %q, want %q", snap.ScopeRoot, label)
	}
}

func r22WriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func r22WaitUntil(t *testing.T, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// TestR22UIQueuedScopeChangeAndMixedBatchSplit verifies R22 P0-1 & P0-2 UI
// wiring end-to-end:
//   - Queued follow-ups freeze ScopeBinding (ScopeRoot, FollowActiveFile,
//     ScopeEpoch, EffectiveRoot, and physical RootIdentity).
//   - Changing AI scope after queuing (or cycling X -> Y -> X, switching active
//     file under FollowActiveFile, or replacing the sibling workspace directory
//     with a new repo on disk) quarantines the stale queued item + attachments
//     instead of running them in the new scope.
//   - A mixed queue containing one pre-switch item and one post-switch item
//     splits cleanly: old item quarantined, new item executed.
//   - Positive controls (stable, pin, scope-before-queue) execute normally.
func TestR22UIQueuedScopeChangeAndMixedBatchSplit(t *testing.T) {
	cases := []string{
		"stable",
		"pin",
		"scope-before-queue",
		"scope-after-queue",
		"scope-cycle",
		"scope-two",
		"follow",
		"sibling-replaced",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			r := newR17RouteRecorder(t)
			m := a.ai.mgr
			_, to, sid := r21SeedTwoBackends(t, a, r)

			home := a.eng.RootDir()
			peer := filepath.Join(t.TempDir(), "peer")
			r15TestInitRepo(t, peer)
			second, _, err := a.eng.AddWorkspaceRoot(peer)
			if err != nil {
				t.Fatalf("AddWorkspaceRoot: %v", err)
			}
			first := a.eng.WorkspaceRoots()[0]

			xFile := filepath.Join(home, "item.txt")
			yFile := filepath.Join(peer, "item.txt")
			r22WriteFile(t, xFile, "old")
			r22WriteFile(t, yFile, "old")
			a.eng.SetActiveCursor(xFile, 1, 1)

			if tc == "follow" {
				if err := m.UpdateSessionErr(sid, func(s *ai.Session) { s.FollowActiveFile = true }); err != nil {
					t.Fatal(err)
				}
			} else {
				r22ChooseScopeRoot(t, a, sid, first.Name)
			}

			var callsB atomic.Int32
			var sawOld, sawNew, sawAtt atomic.Bool
			to.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(req.Body)
				body := string(raw)
				if callsB.Add(1) == 1 {
					sawOld.Store(strings.Contains(body, "ORIGINAL-QUEUE-R22"))
					sawNew.Store(strings.Contains(body, "NEW-QUEUE-R22"))
					sawAtt.Store(strings.Contains(body, "FILE-FROM-QUEUE-R22"))
					if sawOld.Load() {
						args, _ := json.Marshal(map[string]any{
							"path":     second.Name + "/item.txt",
							"old_text": "old",
							"new_text": "edited",
							"save":     true,
						})
						encoded, _ := json.Marshal(string(args))
						return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"edit1","type":"function","function":{"name":"editor_edit","arguments":` + string(encoded) + `}}]},"finish_reason":"tool_calls"}]}`), nil
					}
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})

			a.ai.input = "initial"
			a.submitAIComposer()
			select {
			case <-r.entered:
			case <-time.After(8 * time.Second):
				t.Fatalf("first turn did not enter backend (status=%q)", a.statusMsg)
			}

			// Switch backend to B while turn 1 runs (valid route switch before queue).
			r16ClickBackendOptionRow(t, a, sid, to, "Backend B", "model-two")
			if tc == "scope-before-queue" || tc == "sibling-replaced" {
				r22ChooseScopeRoot(t, a, sid, second.Name)
			}

			a.ai.input = "ORIGINAL-QUEUE-R22"
			a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "item.txt", Content: "FILE-FROM-QUEUE-R22"}}
			a.submitAIComposer()
			if len(m.QueuedPrompts(sid)) != 1 {
				t.Fatalf("expected 1 queued prompt, got %d (status=%q)", len(m.QueuedPrompts(sid)), a.statusMsg)
			}

			switch tc {
			case "scope-after-queue", "scope-cycle", "scope-two":
				r22ChooseScopeRoot(t, a, sid, second.Name)
				if tc == "scope-cycle" {
					r22ChooseScopeRoot(t, a, sid, first.Name)
				}
				if tc == "scope-two" {
					a.ai.input = "NEW-QUEUE-R22"
					a.submitAIComposer()
				}
			case "follow":
				a.eng.SetActiveCursor(yFile, 1, 1)
			case "pin":
				if _, err := m.TogglePinSession(home, sid); err != nil {
					t.Fatal(err)
				}
			case "sibling-replaced":
				if err := os.Rename(peer, peer+".aside"); err != nil {
					t.Fatal(err)
				}
				r15TestInitRepo(t, peer)
				r22WriteFile(t, yFile, "old")
			}

			close(r.release)
			sawCard := false
			deadline := time.Now().Add(10 * time.Second)
			for m.IsRunning(sid) && time.Now().Before(deadline) {
				if p := m.PendingApproval(sid); p != nil {
					sawCard = true
					m.ResolveApprovalRequest(p, ai.DecisionDeny)
				}
				time.Sleep(3 * time.Millisecond)
			}
			r21WaitNotRunning(t, m, sid)
			r21DrainUI(q)

			pending := m.PendingReconfirmEntries(sid)
			yContent := r15TestReadFile(yFile)
			switch tc {
			case "stable", "pin":
				if !sawOld.Load() || !sawAtt.Load() {
					t.Fatalf("%s: expected original queued prompt+attachment to run (old=%v att=%v)", tc, sawOld.Load(), sawAtt.Load())
				}
				if !sawCard || yContent != "old" {
					t.Fatalf("%s: expected out-of-scope approval card & untouched Y (card=%v Y=%q)", tc, sawCard, yContent)
				}
			case "scope-before-queue":
				if !sawOld.Load() || yContent != "edited" {
					t.Fatalf("%s: expected permitted edit on peer (old=%v Y=%q)", tc, sawOld.Load(), yContent)
				}
			case "scope-two":
				if sawOld.Load() || sawAtt.Load() {
					t.Fatalf("scope-two: pre-switch item leaked into post-switch batch (old=%v att=%v)", sawOld.Load(), sawAtt.Load())
				}
				if !sawNew.Load() {
					t.Fatalf("scope-two: post-switch item failed to execute (callsB=%d)", callsB.Load())
				}
				if len(pending) != 1 || pending[0].Text != "ORIGINAL-QUEUE-R22" {
					t.Fatalf("scope-two: expected old item quarantined, got %+v", pending)
				}
				if yContent != "old" {
					t.Fatalf("scope-two: Y modified unexpectedly: %q", yContent)
				}
			default:
				if sawOld.Load() || sawAtt.Load() || yContent != "old" {
					t.Fatalf("%s: stale queued item crossed scope/physical root boundary (old=%v att=%v Y=%q pending=%d)",
						tc, sawOld.Load(), sawAtt.Load(), yContent, len(pending))
				}
				if len(pending) == 0 {
					t.Fatalf("%s: expected stale queued item quarantined into PendingReconfirmEntries", tc)
				}
			}
		})
	}
}

// TestR22UIPhysicalRootReplacementInvalidatesApprovalAndCategory verifies R22
// P0-2 end-to-end:
//   - Replacing a secondary workspace root directory (or replacing it with a
//     symlink alias pointing to a third root) while an approval card is waiting
//     invalidates both Allow Once and Allow Session — zero writes hit the
//     replaced root and no reusable category grant is recorded.
//   - Replacing the root AFTER Turn 1 was approved invalidates the cached
//     session category grant so Turn 2 prompts again.
//   - Positive controls: stable root and replacing an UNRELATED third root keep
//     working without spurious rejection.
func TestR22UIPhysicalRootReplacementInvalidatesApprovalAndCategory(t *testing.T) {
	cases := []string{
		"stable",
		"waiting-unrelated",
		"waiting-root-once",
		"waiting-root",
		"after-root",
		"waiting-alias",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			r := newR17RouteRecorder(t)
			m := a.ai.mgr
			from, _, sid := r21SeedTwoBackends(t, a, r)

			peer := filepath.Join(t.TempDir(), "sibling")
			r15TestInitRepo(t, peer)
			second, _, err := a.eng.AddWorkspaceRoot(peer)
			if err != nil {
				t.Fatal(err)
			}
			thirdDir := filepath.Join(t.TempDir(), "third")
			r15TestInitRepo(t, thirdDir)
			if _, _, err := a.eng.AddWorkspaceRoot(thirdDir); err != nil {
				t.Fatal(err)
			}
			first := a.eng.WorkspaceRoots()[0]

			r22WriteFile(t, filepath.Join(peer, "first.txt"), "old\n")
			r22WriteFile(t, filepath.Join(peer, "second.txt"), "old\n")
			if err := m.UpdateSessionErr(sid, func(s *ai.Session) {
				s.ScopeRoot = first.Name
				s.Approval = ai.ApprovalReview
			}); err != nil {
				t.Fatal(err)
			}

			var round, firstCalls, secondCalls atomic.Int32
			from.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				secondTurn := round.Load() == 2
				var step int32
				if secondTurn {
					step = secondCalls.Add(1)
				} else {
					step = firstCalls.Add(1)
				}
				if step == 1 {
					file := "first.txt"
					if secondTurn {
						file = "second.txt"
					}
					args, _ := json.Marshal(map[string]any{
						"path":     second.Name + "/" + file,
						"old_text": "old",
						"new_text": "edited",
						"save":     true,
					})
					encoded, _ := json.Marshal(string(args))
					return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"doedit","type":"function","function":{"name":"editor_edit","arguments":` + string(encoded) + `}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"complete"},"finish_reason":"stop"}]}`), nil
			})

			mutate := func() {
				switch tc {
				case "waiting-unrelated":
					if err := os.Rename(thirdDir, thirdDir+".old"); err != nil {
						t.Fatal(err)
					}
					r15TestInitRepo(t, thirdDir)
				case "waiting-root-once", "waiting-root", "after-root":
					if err := os.Rename(peer, peer+".old"); err != nil {
						t.Fatal(err)
					}
					r15TestInitRepo(t, peer)
					r22WriteFile(t, filepath.Join(peer, "first.txt"), "old\n")
					r22WriteFile(t, filepath.Join(peer, "second.txt"), "old\n")
				case "waiting-alias":
					if err := os.Rename(peer, peer+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(thirdDir, peer); err != nil {
						t.Fatal(err)
					}
					r22WriteFile(t, filepath.Join(peer, "first.txt"), "old\n")
					r22WriteFile(t, filepath.Join(peer, "second.txt"), "old\n")
				}
			}

			sendAndWaitCardOrDone := func(prompt string) {
				round.Add(1)
				a.ai.input = prompt
				a.submitAIComposer()
				r22WaitUntil(t, func() bool {
					return m.PendingApproval(sid) != nil || !m.IsRunning(sid)
				}, "approval card or turn exit")
			}

			sendAndWaitCardOrDone("first cross-root edit")
			pending := m.PendingApproval(sid)
			if pending == nil || !pending.AllowsCategoryGrant() {
				t.Fatalf("%s: expected category-grantable approval card, got %+v", tc, pending)
			}

			waiting := strings.HasPrefix(tc, "waiting-")
			if waiting {
				mutate()
			}

			if tc == "waiting-root-once" {
				if !m.ResolveApprovalRequest(pending, ai.DecisionAllowOnce) {
					t.Fatal("ResolveApprovalRequest(AllowOnce) returned false")
				}
			} else {
				tt := ui.NewTester(func(c *ui.Context) {
					if p := m.PendingApproval(sid); p != nil {
						a.aiStickyApprovalCard(c, a.activePalette(c), p)
					}
				}, 800, 560)
				tt.Frame()
				if err := tt.Click(a.tr("本会话允许", "Allow Session")); err != nil {
					t.Fatalf("click Allow Session failed: %v (texts=%v)", err, tt.Texts())
				}
				tt.Frame()
			}
			r21WaitNotRunning(t, m, sid)
			r21DrainUI(q)

			if !waiting && tc != "stable" {
				mutate()
			}

			sendAndWaitCardOrDone("second cross-root edit")
			secondCard := m.PendingApproval(sid) != nil
			if secondCard {
				m.ResolveApproval(sid, ai.DecisionDeny)
			}
			r21WaitNotRunning(t, m, sid)
			r21DrainUI(q)

			v1 := r15TestReadFile(filepath.Join(peer, "first.txt"))
			v2 := r15TestReadFile(filepath.Join(peer, "second.txt"))

			switch tc {
			case "stable", "waiting-unrelated":
				if v1 != "edited\n" || secondCard || v2 != "edited\n" {
					t.Fatalf("%s: positive control failed (v1=%q secondCard=%v v2=%q)", tc, v1, secondCard, v2)
				}
			case "after-root":
				if !secondCard || v2 != "old\n" {
					t.Fatalf("after-root: cached grant reused on replaced root (secondCard=%v v2=%q)", secondCard, v2)
				}
			default:
				if v1 != "old\n" {
					t.Fatalf("%s: waiting card wrote to replaced/retargeted root (v1=%q)", tc, v1)
				}
				if !secondCard || v2 != "old\n" {
					t.Fatalf("%s: replaced root inherited category grant (secondCard=%v v2=%q)", tc, secondCard, v2)
				}
			}
		})
	}
}

// TestR22UIDelegationGuaranteedUnsentCompensatesAndRetries verifies R22 P1-2
// end-to-end:
//   - GuaranteedUnsent delivery attempts (invalid URL, missing model, both
//     bound and unbound parents, both manual and auto-wake) compensate back to
//     Pending with LastError set, roll back AcceptedDeliveryIDs, never pollute
//     PendingReconfirmEntries, do NOT spin on auto-wake, and succeed cleanly on
//     manual retry once the configuration is repaired.
//   - Post-handoff errors (EOF after server received payload) remain sealed
//     and never replay.
//   - Deleting a parent conversation seals pending deliveries via
//     MarkParentSessionDeleted.
func TestR22UIDelegationGuaranteedUnsentCompensatesAndRetries(t *testing.T) {
	cases := []string{
		"stable",
		"auto",
		"after-handoff",
		"invalid",
		"invalid-auto",
		"missing-model",
		"unbound-invalid",
		"unbound-auto-invalid",
		"parent-deleted",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			m := a.ai.mgr
			hub := a.appHub()
			ws := a.eng.RootDir()
			repoCanon := canonicalWorkspaceKey(ws)

			r := newR17RouteRecorder(t)
			be := r.register(a, "r22-dlv-be", "a")
			a.cfg.AI.Presets = append(a.cfg.AI.Presets, be.Preset)
			a.cfg.AI.DefaultBackend = be.ID()

			parent := ai.NewDraftSession(ws, be.ID(), be.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
			parent.BoundWorkdir = ws
			parent.BoundRepoRoot = repoCanon
			parent.Messages = []ai.Message{
				{ID: "u0", Role: "user", Text: "seed", Done: true},
				{ID: "a0", Role: "assistant", Text: "ok", Done: true},
			}
			tid := ""
			if !strings.HasPrefix(tc, "unbound-") {
				tid = "target-r22-" + tc
				parent.TargetID = tid
				hub.UpsertTarget(&ai.TargetSpec{
					TargetID:        tid,
					RunID:           ai.NewRunID(),
					SessionID:       parent.ID,
					RepoCanonicalID: repoCanon,
					RepoName:        filepath.Base(ws),
					Workdir:         ws,
					Location:        ai.LocationLive,
					Permission:      ai.PermAutomatic,
					Availability:    ai.AvailAvailable,
					ExecState:       ai.ExecCompleted,
					LandState:       ai.LandNone,
					CleanupState:    ai.CleanupNone,
					Version:         1,
				})
			}
			if err := m.Store().Save(parent); err != nil {
				t.Fatal(err)
			}
			m.PutSession(parent)
			a.selectAIConversation(parent.ID)

			origURL := be.Preset.BaseURL
			if strings.Contains(tc, "invalid") {
				be.Preset.BaseURL = "https://[invalid"
			}
			if tc == "missing-model" {
				be.Preset.Model = ""
				if err := m.UpdateSessionErr(parent.ID, func(s *ai.Session) { s.Model = "" }); err != nil {
					t.Fatal(err)
				}
			}

			var calls atomic.Int32
			var sawPayload atomic.Bool
			be.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				raw, _ := io.ReadAll(req.Body)
				if strings.Contains(string(raw), "RESULT-CHILD-R22") {
					sawPayload.Store(true)
				}
				if tc == "after-handoff" {
					return nil, io.ErrUnexpectedEOF
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"received"},"finish_reason":"stop"}]}`), nil
			})

			childTID := "child-target-r22-" + tc
			childRunID := ai.NewRunID()
			childSpec := &ai.TargetSpec{
				TargetID:        childTID,
				RunID:           childRunID,
				RepoCanonicalID: repoCanon,
				RepoName:        filepath.Base(ws),
				Workdir:         ws,
				Location:        ai.LocationLive,
				Permission:      ai.PermReadOnly,
				Availability:    ai.AvailAvailable,
				ExecState:       ai.ExecRunning,
				LandState:       ai.LandNone,
				CleanupState:    ai.CleanupNone,
				Version:         1,
			}
			hub.UpsertTarget(childSpec)

			rec, _, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
				ParentSessionID:  parent.ID,
				ReplyToSessionID: parent.ID,
				ReplyToTargetID:  tid,
				ChildTargetID:    childTID,
				ChildRunID:       childRunID,
				Provider:         be.ID(),
				RepoCanonicalID:  repoCanon,
				RepoName:         filepath.Base(ws),
				Location:         ai.LocationLive,
				Permission:       ai.PermReadOnly,
				Title:            "r22 child",
				Prompt:           "do work",
				AutoWake:         false,
			})
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			a.finishDelegatedAgent(hub, m, rec, childSpec, repoCanon, ai.ExecCompleted, "RESULT-CHILD-R22", nil, nil)
			r21DrainUI(q)

			pending := hub.Delegations().PendingDeliveriesFor(parent.ID)
			if len(pending) != 1 {
				t.Fatalf("expected 1 initial pending delivery, got %d", len(pending))
			}
			did := pending[0].DeliveryID

			if tc == "parent-deleted" {
				a.deleteAIConversation(ai.SessionSummary{ID: parent.ID, WorkspaceRoot: ws})
				if left := hub.Delegations().PendingDeliveriesFor(parent.ID); len(left) != 0 {
					t.Fatalf("parent-deleted: expected 0 pending deliveries after delete, got %d", len(left))
				}
				return
			}

			isAuto := strings.Contains(tc, "auto")
			ok := a.consumeAndSendPendingDelivery(parent.ID, did, isAuto)
			r22WaitUntil(t, func() bool {
				_, _, active := lookupActiveTurnRun(parent.ID)
				return !active && !m.IsRunning(parent.ID) && hub.Scheduler().Holder(repoCanon) == "" && (tid == "" || !a.isLiveLaunching(tid))
			}, "delivery attempt settle")
			r21DrainUI(q)

			hasParentBody := func() bool {
				if snap, ok := m.SessionSnapshot(parent.ID); ok {
					for _, msg := range snap.Messages {
						if strings.Contains(msg.Text, "RESULT-CHILD-R22") {
							return true
						}
					}
				}
				if d, err := m.Store().Load(ws, parent.ID); err == nil && d != nil {
					for _, msg := range d.Messages {
						if strings.Contains(msg.Text, "RESULT-CHILD-R22") {
							return true
						}
					}
				}
				return false
			}

			left := hub.Delegations().PendingDeliveriesFor(parent.ID)
			if tc == "stable" || tc == "auto" || tc == "after-handoff" {
				if !ok || calls.Load() != 1 || !sawPayload.Load() || !hasParentBody() || len(left) != 0 || !m.HasAcceptedDelivery(parent.ID, did) {
					t.Fatalf("%s control failed: ok=%v calls=%d payload=%v body=%v pending=%d accepted=%v",
						tc, ok, calls.Load(), sawPayload.Load(), hasParentBody(), len(left), m.HasAcceptedDelivery(parent.ID, did))
				}
				// Post-handoff EOF must stay permanently sealed and never replay.
				if tc == "after-handoff" {
					if replayed := a.consumeAndSendPendingDelivery(parent.ID, did, false); replayed || calls.Load() != 1 {
						t.Fatalf("after-handoff replayed unexpectedly: replayed=%v calls=%d", replayed, calls.Load())
					}
				}
				return
			}

			// GuaranteedUnsent assertions: compensated back to Pending, not accepted, not in history, not in PendingReconfirmEntries.
			if calls.Load() != 0 {
				t.Fatalf("%s: expected 0 HTTP calls on pre-handoff failure, got %d", tc, calls.Load())
			}
			if hasParentBody() {
				t.Fatalf("%s: uncommitted delivery body leaked into parent history", tc)
			}
			if m.HasAcceptedDelivery(parent.ID, did) {
				t.Fatalf("%s: AcceptedDeliveryIDs was not rolled back", tc)
			}
			if len(m.PendingReconfirmEntries(parent.ID)) != 0 {
				t.Fatalf("%s: delivery polluted PendingReconfirmEntries: %+v", tc, m.PendingReconfirmEntries(parent.ID))
			}
			if len(left) != 1 || left[0].DeliveryID != did {
				t.Fatalf("%s: expected original delivery restored to Pending, got %+v", tc, left)
			}
			if strings.TrimSpace(left[0].LastError) == "" {
				t.Fatalf("%s: expected LastError populated on compensated delivery", tc)
			}

			// Auto-wake must NOT spin on a previously unsent delivery.
			if isAuto {
				if spun := a.consumeAndSendPendingDelivery(parent.ID, did, true); spun {
					t.Fatalf("%s: auto-wake spun on previously unsent delivery", tc)
				}
				if len(hub.Delegations().PendingDeliveriesFor(parent.ID)) != 1 {
					t.Fatalf("%s: pending delivery lost after skipped auto-wake", tc)
				}
			}

			// Fix configuration and retry manually -> must deliver cleanly exactly once!
			if strings.Contains(tc, "invalid") {
				be.Preset.BaseURL = origURL
			}
			if tc == "missing-model" {
				be.Preset.Model = "model-two"
				if err := m.UpdateSessionErr(parent.ID, func(s *ai.Session) { s.Model = "model-two" }); err != nil {
					t.Fatal(err)
				}
			}

			retried := a.consumeAndSendPendingDelivery(parent.ID, did, false)
			r22WaitUntil(t, func() bool {
				_, _, active := lookupActiveTurnRun(parent.ID)
				return !active && !m.IsRunning(parent.ID) && hub.Scheduler().Holder(repoCanon) == "" && (tid == "" || !a.isLiveLaunching(tid))
			}, "manual retry settle")
			r21DrainUI(q)

			if !retried || calls.Load() != 1 || !sawPayload.Load() || !hasParentBody() ||
				len(hub.Delegations().PendingDeliveriesFor(parent.ID)) != 0 || !m.HasAcceptedDelivery(parent.ID, did) {
				t.Fatalf("%s: retry after config fix failed: retried=%v calls=%d payload=%v body=%v pending=%d accepted=%v",
					tc, retried, calls.Load(), sawPayload.Load(), hasParentBody(),
					len(hub.Delegations().PendingDeliveriesFor(parent.ID)), m.HasAcceptedDelivery(parent.ID, did))
			}
		})
	}
}

// TestR22UIReconfirmExactIDIsolationAcrossTwoStops verifies R22 P1-4
// end-to-end across both single-stop synthetic ambiguity and real two-stop UI
// flows (including same-text attachments, whitespace variants, session switch,
// Undo durability, review-tab banner, and positive controls).
func TestR22UIReconfirmExactIDIsolationAcrossTwoStops(t *testing.T) {
	t.Run("exact-id-strip-and-review-tab", func(t *testing.T) {
		subcases := []string{
			"wrong-discard",
			"wrong-fill",
			"trimmed-discard",
			"same-text-attach",
			"other-session",
			"review-tab-wrong-discard",
			"correct-discard",
			"edit-independent",
			"undo-preserves-resolution",
			"list-reordered-resolve-by-id",
		}
		for _, k := range subcases {
			t.Run(k, func(t *testing.T) {
				a, r, _, beB, sid := newR21ComposerHarness(t)
				q := r15TestUIQueue(t, a)
				m := a.ai.mgr
				const dup = "shared-body-r22"

				a.ai.input = dup
				a.ai.lastObservedInput = dup
				snap, _ := m.SessionSnapshot(sid)
				origin := captureUnsentPromptOriginWithMgr(m, snap, nil)
				if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{{ID: "unresolved", Text: dup}}) {
					t.Fatal("restore failed")
				}
				a.ai.input = dup
				r21RenderComposerFrame(a, sid)

				if k == "wrong-discard" || k == "wrong-fill" || k == "trimmed-discard" || k == "same-text-attach" || k == "review-tab-wrong-discard" {
					text := dup
					if k == "trimmed-discard" {
						text = "  " + dup + "  "
					}
					m.AddPendingReconfirmEntries(sid, ai.QueuedPrompt{
						ID:          "different",
						Text:        text,
						Attachments: []ai.ContextAttachment{{Kind: "file", Path: "label-for-other", Content: "independent"}},
					})
				}

				r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
				close(r.release)

				p := m.PendingReconfirmEntries(sid)
				if !a.ai.composerDoc.HasDriftedAmbiguity() || len(p) == 0 || p[len(p)-1].ID != "unresolved" {
					t.Fatalf("missing ambiguous origin: %+v", p)
				}

				switch k {
				case "other-session":
					other := ai.NewDraftSession(a.eng.RootDir(), beB.ID(), beB.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
					m.PutSession(other)
					a.selectAIConversation(other.ID)
					a.ai.input = "independent"
					a.selectAIConversation(sid)
				case "edit-independent":
					a.ai.input = "brand-new"
					r21RenderComposerFrame(a, sid)
				case "review-tab-wrong-discard":
					rt := &agentReviewTab{key: "rt-r22", repoRoot: a.eng.RootDir()}
					tt := ui.NewTester(func(c *ui.Context) {
						a.renderAgentPendingReconfirmBanner(c, a.activePalette(c), rt, m, sid, m.PendingReconfirmEntries(sid), false)
					}, 900, 580)
					tt.Frame()
					if err := tt.Click(a.tr("丢弃", "Discard")); err != nil {
						t.Fatalf("click review discard: %v", err)
					}
					tt.Frame()
				case "undo-preserves-resolution":
					// Discard the correct entry, edit, then undo -> resolved key stays resolved!
					key := a.reconfirmKeyForEntry(m, sid, p[0])
					if _, ok := a.ResolvePendingByID(m, sid, "", key, p[0], 0, ReconfirmActionDiscard); !ok {
						t.Fatal("ResolvePendingByID failed")
					}
					a.ai.composerDoc.ApplyEdit(len(a.ai.composerDoc.Text), len(a.ai.composerDoc.Text), " extra", ComposerEditUserInput)
					if !a.ai.composerDoc.UndoEdit() {
						t.Fatal("UndoEdit failed")
					}
					a.syncFieldsFromComposerDoc(a.ai.composerDoc)
				case "list-reordered-resolve-by-id":
					// Prepend another entry before resolving "unresolved" at stale idx 0:
					// ResolvePendingByID must locate "unresolved" by exact ID, never index.
					m.ClearPendingReconfirmEntries(sid)
					m.AddPendingReconfirmEntries(sid,
						ai.QueuedPrompt{ID: "inserted-ahead", Text: dup},
						ai.QueuedPrompt{ID: "unresolved", Text: dup},
					)
					key := a.reconfirmKeyForEntry(m, sid, ai.QueuedPrompt{ID: "unresolved", Text: dup})
					removed, ok := a.ResolvePendingByID(m, sid, "", key, ai.QueuedPrompt{ID: "unresolved", Text: dup}, 0, ReconfirmActionDiscard)
					if !ok || removed.ID != "unresolved" {
						t.Fatalf("ResolvePendingByID removed wrong entry: ok=%v removed=%+v", ok, removed)
					}
					remNow := m.PendingReconfirmEntries(sid)
					if len(remNow) != 1 || remNow[0].ID != "inserted-ahead" {
						t.Fatalf("expected inserted-ahead preserved after exact-ID removal, got %+v", remNow)
					}
				default:
					tt := ui.NewTester(func(c *ui.Context) {
						a.aiPendingReconfirmStrip(c, a.activePalette(c), sid, m.PendingReconfirmEntries(sid))
					}, 900, 580)
					tt.Frame()
					btn := a.tr("丢弃", "Discard")
					if k == "wrong-fill" {
						btn = a.tr("填入草稿", "Fill Draft")
					}
					if k == "same-text-attach" {
						btn = a.tr("确认保留附件并填入", "Keep Attachments & Fill")
					}
					if err := tt.Click(btn); err != nil {
						t.Fatalf("click %q failed: %v (texts=%v)", btn, err, tt.Texts())
					}
					tt.Frame()
				}

				a.submitAIComposer()
				r15TestPumpUI(t, q, func() bool { return !m.AnyRunning() })
				time.Sleep(10 * time.Millisecond)
				wire := r.snapshot()

				if k == "correct-discard" || k == "edit-independent" || k == "undo-preserves-resolution" || k == "list-reordered-resolve-by-id" {
					if len(wire) != 1 {
						t.Fatalf("%s: expected 1 sent request after explicit resolution, got %d (blocked=%v)",
							k, len(wire), a.ai.composerDoc.HasDriftedAmbiguity())
					}
					return
				}

				rem := m.PendingReconfirmEntries(sid)
				hasUnresolved := false
				for _, it := range rem {
					if it.ID == "unresolved" {
						hasUnresolved = true
					}
				}
				if !hasUnresolved || !a.ai.composerDoc.HasDriftedAmbiguity() || len(wire) != 0 {
					t.Fatalf("%s: unrelated action unlocked unresolved ambiguity (hasUnresolved=%v blocked=%v calls=%d rem=%+v)",
						k, hasUnresolved, a.ai.composerDoc.HasDriftedAmbiguity(), len(wire), rem)
				}
			})
		}
	})

	t.Run("real-two-stops", func(t *testing.T) {
		subcases := []string{
			"wrong-discard",
			"different-whitespace",
			"other-session",
			"correct-only",
			"change-text",
		}
		for _, k := range subcases {
			t.Run(k, func(t *testing.T) {
				a, _ := newPlanATestApp(t)
				q := r15TestUIQueue(t, a)
				r := newR17RouteRecorder(t)
				m := a.ai.mgr
				from, to, sid := r21SeedTwoBackends(t, a, r)

				starts := make(chan struct{}, 4)
				var calls atomic.Int32
				var sentOld atomic.Bool
				const text = "ordinary-duplicate-r22"
				transport := r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					body, _ := io.ReadAll(req.Body)
					if calls.Add(1) <= 2 {
						starts <- struct{}{}
						select {
						case <-req.Context().Done():
							return nil, req.Context().Err()
						case <-time.After(6 * time.Second):
							return nil, io.ErrClosedPipe
						}
					}
					sentOld.Store(strings.Contains(string(body), text))
					return p0SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
				})
				from.HTTPClient.Transport = transport
				to.HTTPClient.Transport = transport

				var ids []string
				for i := 0; i < 2; i++ {
					a.ai.input = "hold"
					a.submitAIComposer()
					select {
					case <-starts:
					case <-time.After(6 * time.Second):
						t.Fatalf("turn %d did not start (status=%q)", i, a.statusMsg)
					}

					a.ai.input = text
					if i == 0 {
						if k == "different-whitespace" {
							a.ai.input = " " + text + " "
						}
						a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Label: "old-first", Content: "payload"}}
					}
					a.submitAIComposer()
					queued := m.QueuedPrompts(sid)
					if len(queued) != 1 {
						t.Fatalf("turn %d: expected 1 queued prompt, got %d", i, len(queued))
					}
					ids = append(ids, queued[0].ID)

					if i == 0 {
						r16ClickBackendOptionRow(t, a, sid, to, "Backend B", "model-two")
					} else {
						a.ai.input = text
					}
					a.stopAITurnPreservingQueue(sid)
					r21WaitNotRunning(t, m, sid)
					r21DrainUI(q)

					if i == 0 {
						if len(m.PendingReconfirmEntries(sid)) != 1 {
							t.Fatalf("stop 1 did not quarantine first item: %+v", m.PendingReconfirmEntries(sid))
						}
						if k == "correct-only" {
							m.RemovePendingReconfirmEntry(sid, 0)
						}
					}
				}

				if a.ai.input != text+"\n"+text {
					t.Fatalf("expected restored+own duplicate, got %q", a.ai.input)
				}
				a.ai.input = text
				r21RenderComposerFrame(a, sid)
				r16ClickBackendOptionRow(t, a, sid, from, "Backend A", "model-two")

				if k == "other-session" {
					other := ai.NewDraftSession(a.eng.RootDir(), from.ID(), from.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
					m.PutSession(other)
					a.selectAIConversation(other.ID)
					a.selectAIConversation(sid)
				}

				ps := m.PendingReconfirmEntries(sid)
				if !a.ai.composerDoc.HasDriftedAmbiguity() || len(ps) < 1 || ps[len(ps)-1].ID != ids[1] || ids[0] == ids[1] {
					t.Fatalf("unexpected pre-click state: ids=%v pending=%+v", ids, ps)
				}

				tt := ui.NewTester(func(c *ui.Context) {
					a.aiPendingReconfirmStrip(c, a.activePalette(c), sid, m.PendingReconfirmEntries(sid))
				}, 900, 570)
				tt.Frame()
				if err := tt.Click(a.tr("丢弃", "Discard")); err != nil {
					t.Fatalf("click Discard: %v", err)
				}
				tt.Frame()

				if k == "change-text" {
					a.ai.input = "independent fresh user input"
					r21RenderComposerFrame(a, sid)
				}

				a.submitAIComposer()
				r21WaitNotRunning(t, m, sid)
				r21DrainUI(q)

				if k == "correct-only" || k == "change-text" {
					if calls.Load() != 3 {
						t.Fatalf("%s: expected 3rd request after legitimate resolution, got %d", k, calls.Load())
					}
					return
				}

				stillUnresolved := false
				for _, rem := range m.PendingReconfirmEntries(sid) {
					if rem.ID == ids[1] {
						stillUnresolved = true
					}
				}
				if !stillUnresolved || !a.ai.composerDoc.HasDriftedAmbiguity() || calls.Load() != 2 || sentOld.Load() {
					t.Fatalf("%s: unresolved second-stop duplicate was unlocked/sent (still=%v blocked=%v calls=%d sentOld=%v)",
						k, stillUnresolved, a.ai.composerDoc.HasDriftedAmbiguity(), calls.Load(), sentOld.Load())
				}
			})
		}
	})
}
