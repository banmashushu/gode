package ui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
)

func newR21ComposerHarness(t *testing.T) (*App, *r17RouteRecorder, *ai.OpenAICompatBackend, *ai.OpenAICompatBackend, string) {
	t.Helper()
	ws := t.TempDir()
	eng, err := engine.New(ws, "headless")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	eng.ConfigureLSPs(nil)

	a := &App{eng: eng, cfg: config.Default()}
	a.ai.mgr = ai.NewManager(eng, ai.NewSessionStore(t.TempDir()), nil)
	a.ai.mgrAtomic.Store(a.ai.mgr)
	t.Cleanup(func() { a.ai.mgr.Close() })

	r := newR17RouteRecorder(t)
	beA := r.register(a, "r21-comp-A", "a")
	beB := r.register(a, "r21-comp-B", "b")
	a.cfg.AI.Presets = []config.AIProviderPreset{beA.Preset, beB.Preset}
	a.cfg.AI.DefaultBackend = beA.ID()

	sess := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
	sess.Messages = []ai.Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
	a.ai.mgr.PutSession(sess)
	a.selectAIConversation(sess.ID)
	return a, r, beA, beB, sess.ID
}

func r21RenderComposerFrame(a *App, sid string) {
	tt := ui.NewTester(func(c *ui.Context) {
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		a.aiComposerView(c, a.activePalette(c), snap, false, false, a.evaluateAISessionSendGuard(snap), ai.BackendCapabilities{}, nil)
	}, 780, 540)
	tt.Frame()
}

func TestR21ComposerUndoAndReappearance(t *testing.T) {
	cases := []string{
		"whole-undo-frame",
		"whole-undo-direct",
		"whole-undo-remote",
		"restore-undo-frame",
		"restore-undo-direct",
		"restore-undo-session",
		"restore-undo-after-session-switch",
		"restore-undo-remote",
		"manual-retype-tombstone",
		"undo-after-route-drift",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			storeDir := t.TempDir()
			storeA := ai.NewSessionStore(storeDir)
			storeB := ai.NewSessionStore(storeDir)

			eng, err := engine.New(ws, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			a := &App{eng: eng, cfg: config.Default()}
			a.ai.mgr = ai.NewManager(eng, storeA, nil)
			a.ai.mgrAtomic.Store(a.ai.mgr)
			defer a.ai.mgr.Close()

			mgrB := ai.NewManager(nil, storeB, nil)
			defer mgrB.Close()

			q := r15TestUIQueue(t, a)
			r := newR17RouteRecorder(t)
			beA := r.register(a, "r21-undo-A", "a")
			beB := r.register(a, "r21-undo-B", "b")
			a.cfg.AI.Presets = []config.AIProviderPreset{beA.Preset, beB.Preset}
			a.cfg.AI.DefaultBackend = beA.ID()
			mgrB.RegisterBackend(beA)
			mgrB.RegisterBackend(beB)

			sess := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
			sess.Messages = []ai.Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
			if err := storeA.Save(sess); err != nil {
				t.Fatal(err)
			}
			a.ai.mgr.PutSession(sess)
			a.selectAIConversation(sess.ID)
			sid := sess.ID

			// Restore 3 queued items ahead of user-draft.
			a.ai.input = "user-draft"
			a.ai.lastObservedInput = a.ai.input
			snap, _ := a.ai.mgr.SessionSnapshot(sid)
			origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
			ok := a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{
				{ID: "q-a", Text: "only-for-A21"},
				{ID: "q-c", Text: "only-for-C21"},
				{ID: "q-b", Text: "only-for-B21"},
			})
			if !ok {
				t.Fatal("restoreQueuedPromptsToComposerTracked failed")
			}
			orig := a.ai.input
			wantOrig := "only-for-A21\n\nonly-for-C21\n\nonly-for-B21\nuser-draft"
			if orig != wantOrig {
				t.Fatalf("unexpected initial restored input: %q, want %q", orig, wantOrig)
			}

			wantKept := "user-draft"
			switch tc {
			case "whole-undo-frame", "whole-undo-remote":
				a.ai.input = "user-draft"
				r21RenderComposerFrame(a, sid)
				a.ai.input = orig
				r21RenderComposerFrame(a, sid)
			case "whole-undo-direct":
				a.ai.input = "user-draft"
				a.syncRecoveredComposerOffsets(sid)
				a.ai.input = orig
			case "restore-undo-frame", "restore-undo-remote":
				a.ai.input = strings.Replace(orig, "only-for-A21", "only-new-A21", 1)
				r21RenderComposerFrame(a, sid)
				a.ai.input = orig
				r21RenderComposerFrame(a, sid)
			case "restore-undo-direct":
				a.ai.input = strings.Replace(orig, "only-for-A21", "only-new-A21", 1)
				a.syncRecoveredComposerOffsets(sid)
				a.ai.input = orig
			case "restore-undo-session":
				a.ai.input = strings.Replace(orig, "only-for-A21", "only-new-A21", 1)
				r21RenderComposerFrame(a, sid)
				a.ai.input = orig
				r21RenderComposerFrame(a, sid)
				other := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
				a.ai.mgr.PutSession(other)
				a.selectAIConversation(other.ID)
				a.ai.input = "other own"
				a.selectAIConversation(sid)
			case "restore-undo-after-session-switch":
				// Edit BEFORE switching away, then undo AFTER switching back to verify
				// chatDraft persists ComposerDocument's full Undo history across sessions.
				a.ai.input = strings.Replace(orig, "only-for-A21", "only-new-A21", 1)
				r21RenderComposerFrame(a, sid)
				other := ai.NewDraftSession(ws, beA.ID(), beA.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
				a.ai.mgr.PutSession(other)
				a.selectAIConversation(other.ID)
				a.ai.input = "other own"
				a.selectAIConversation(sid)
				a.ai.input = orig
				r21RenderComposerFrame(a, sid)
			case "manual-retype-tombstone":
				// Edit span 0, also modify user-draft (diverging from undo snapshot),
				// then manually retype original span 0 text.
				a.ai.input = strings.Replace(orig, "only-for-A21", "only-new-A21", 1)
				a.syncRecoveredComposerOffsets(sid)
				a.ai.input = a.ai.input + " extra"
				a.syncRecoveredComposerOffsets(sid)
				a.ai.input = strings.Replace(a.ai.input, "only-new-A21", "only-for-A21", 1)
				a.syncRecoveredComposerOffsets(sid)
				wantKept = "user-draft extra"
			case "undo-after-route-drift":
				// Delete all recovered text BEFORE switching backend, switch A -> B,
				// and THEN undo back to original text on B.
				a.ai.input = "user-draft"
				r21RenderComposerFrame(a, sid)
				r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
				if len(a.ai.mgr.PendingReconfirmEntries(sid)) != 0 {
					t.Fatalf("expected 0 pending before undo, got %+v", a.ai.mgr.PendingReconfirmEntries(sid))
				}
				a.ai.input = orig
				r21RenderComposerFrame(a, sid)
				a.reconcileRecoveredComposerForSession(sid)
			}

			if tc != "undo-after-route-drift" {
				if strings.HasSuffix(tc, "-remote") {
					loadedB, err := storeB.Load(ws, sid)
					if err != nil {
						t.Fatal(err)
					}
					mgrB.PutSession(loadedB)
					if err := mgrB.UpdateSessionErr(sid, func(x *ai.Session) {
						x.BackendID = beB.ID()
						x.BackendKind = beB.Kind()
						x.Model = "model-two"
					}); err != nil {
						t.Fatal(err)
					}
					a.refreshSessionAfterPlanConflict(ws, sid)
				} else {
					r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
				}
			}

			if a.ai.input != wantKept {
				t.Fatalf("%s: kept=%q, want %q", tc, a.ai.input, wantKept)
			}
			pend := a.ai.mgr.PendingReconfirmEntries(sid)
			gotPend := make([]string, len(pend))
			for i, p := range pend {
				gotPend[i] = p.Text
			}
			wantPend := "only-for-A21|only-for-C21|only-for-B21"
			if strings.Join(gotPend, "|") != wantPend {
				t.Fatalf("%s: pending=%q, want %q", tc, gotPend, wantPend)
			}

			// Submit remaining user draft to B and verify ZERO stale recovered text leaks on wire.
			close(r.release)
			a.submitAIComposer()
			r15TestPumpUI(t, q, func() bool { return !a.ai.mgr.AnyRunning() && r.calls.Load() >= 1 })
			snapWire := r.snapshot()
			if len(snapWire) != 1 || !strings.HasPrefix(snapWire[0].host, "b") {
				t.Fatalf("%s: expected 1 call to B, got %+v", tc, snapWire)
			}
			body := snapWire[0].body
			if strings.Contains(body, "only-for-A21") || strings.Contains(body, "only-for-C21") || strings.Contains(body, "only-for-B21") {
				t.Fatalf("%s: leaked recovered text to B: %s", tc, body)
			}
			if !strings.Contains(body, wantKept) {
				t.Fatalf("%s: missing kept user draft %q in B body: %s", tc, wantKept, body)
			}
		})
	}
}

func TestR21ComposerMovedAndInlineUserEdits(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(orig string) string
		wantKeptSub []string
		wantNoLeak  []string
		wantPending []string
	}{
		{
			name:        "moved",
			mutate:      func(string) string { return "only-for-B21\nonly-for-C21\nonly-for-A21\nuser-draft" },
			wantKeptSub: []string{"user-draft"},
			wantNoLeak:  []string{"only-for-A21", "only-for-C21", "only-for-B21"},
			wantPending: []string{"only-for-A21", "only-for-C21", "only-for-B21"},
		},
		{
			name:        "user-inline",
			mutate:      func(orig string) string { return "note " + orig + " more" },
			wantKeptSub: []string{"note", "user-draft more"},
			wantNoLeak:  []string{"only-for-A21", "only-for-C21", "only-for-B21"},
			wantPending: []string{"only-for-A21", "only-for-C21", "only-for-B21"},
		},
		{
			name:        "edited-control",
			mutate:      func(orig string) string { return strings.Replace(orig, "only-for-A21", "only-new-A21", 1) },
			wantKeptSub: []string{"only-new-A21", "user-draft"},
			wantNoLeak:  []string{"only-for-A21", "only-for-C21", "only-for-B21"},
			wantPending: []string{"only-for-C21", "only-for-B21"},
		},
		{
			name:        "both-sides",
			mutate:      func(string) string { return "own-new\nonly-for-C21\nmy-new\nuser-draft" },
			wantKeptSub: []string{"own-new", "my-new", "user-draft"},
			wantNoLeak:  []string{"only-for-A21", "only-for-C21", "only-for-B21"},
			wantPending: []string{"only-for-C21"},
		},
		{
			name:        "insert-middle-chinese",
			mutate:      func(orig string) string { return strings.ReplaceAll(orig, "\n\n", "\n自己输入\n") },
			wantKeptSub: []string{"自己输入", "user-draft"},
			wantNoLeak:  []string{"only-for-A21", "only-for-C21", "only-for-B21"},
			wantPending: []string{"only-for-A21", "only-for-C21", "only-for-B21"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r, _, beB, sid := newR21ComposerHarness(t)
			q := r15TestUIQueue(t, a)

			a.ai.input = "user-draft"
			a.ai.lastObservedInput = a.ai.input
			snap, _ := a.ai.mgr.SessionSnapshot(sid)
			origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
			if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{
				{ID: "q-a", Text: "only-for-A21"},
				{ID: "q-c", Text: "only-for-C21"},
				{ID: "q-b", Text: "only-for-B21"},
			}) {
				t.Fatal("restore failed")
			}

			a.ai.input = tc.mutate(a.ai.input)
			r21RenderComposerFrame(a, sid)
			r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")

			kept := a.ai.input
			for _, sub := range tc.wantKeptSub {
				if !strings.Contains(kept, sub) {
					t.Fatalf("%s: kept=%q missing %q", tc.name, kept, sub)
				}
			}
			for _, no := range tc.wantNoLeak {
				if strings.Contains(kept, no) {
					t.Fatalf("%s: kept=%q still contains stale %q", tc.name, kept, no)
				}
			}
			pend := a.ai.mgr.PendingReconfirmEntries(sid)
			gotPend := make([]string, len(pend))
			for i, p := range pend {
				gotPend[i] = p.Text
			}
			if strings.Join(gotPend, "|") != strings.Join(tc.wantPending, "|") {
				t.Fatalf("%s: pending=%q, want %q", tc.name, gotPend, tc.wantPending)
			}

			close(r.release)
			a.submitAIComposer()
			r15TestPumpUI(t, q, func() bool { return !a.ai.mgr.AnyRunning() && r.calls.Load() >= 1 })
			wire := r.snapshot()
			if len(wire) != 1 || !strings.HasPrefix(wire[0].host, "b") {
				t.Fatalf("%s: expected 1 B call, got %+v", tc.name, wire)
			}
			for _, no := range tc.wantNoLeak {
				if strings.Contains(wire[0].body, no) {
					t.Fatalf("%s: leaked %q to B: %s", tc.name, no, wire[0].body)
				}
			}
		})
	}
}

func TestR21ComposerDuplicateDraftSelectionAndAmbiguity(t *testing.T) {
	const dup = "only-for-A21"

	t.Run("explicit-delete-first-keeps-user-draft", func(t *testing.T) {
		a, r, _, beB, sid := newR21ComposerHarness(t)
		q := r15TestUIQueue(t, a)
		a.ai.input = dup
		a.ai.lastObservedInput = dup
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{{ID: "q1", Text: dup}}) {
			t.Fatal("restore failed")
		}
		if a.ai.input != dup+"\n"+dup {
			t.Fatalf("unexpected restored duplicate input: %q", a.ai.input)
		}

		// Explicitly delete the first line (the recovered copy [0, len(dup)+1)).
		doc := a.syncComposerDocFromFields(sid, nil)
		doc.ApplyEdit(0, len(dup)+1, "", ComposerEditUserInput)
		a.syncFieldsFromComposerDoc(doc)
		if a.ai.input != dup {
			t.Fatalf("after deleting first copy, input=%q, want %q", a.ai.input, dup)
		}

		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		if a.ai.input != dup {
			t.Fatalf("user draft was stripped after deleting recovered copy: got %q", a.ai.input)
		}
		if pend := a.ai.mgr.PendingReconfirmEntries(sid); len(pend) != 0 {
			t.Fatalf("expected 0 pending entries after deleting recovered copy, got %+v", pend)
		}

		close(r.release)
		a.submitAIComposer()
		r15TestPumpUI(t, q, func() bool { return !a.ai.mgr.AnyRunning() && r.calls.Load() >= 1 })
		wire := r.snapshot()
		if len(wire) != 1 || !strings.HasPrefix(wire[0].host, "b") || !strings.Contains(wire[0].body, dup) {
			t.Fatalf("expected user draft sent to B, got %+v", wire)
		}
	})

	t.Run("explicit-delete-second-quarantines-recovered", func(t *testing.T) {
		a, r, _, beB, sid := newR21ComposerHarness(t)
		a.ai.input = dup
		a.ai.lastObservedInput = dup
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{{ID: "q1", Text: dup}}) {
			t.Fatal("restore failed")
		}

		// Explicitly delete the second line (the user's copy [len(dup), len(orig))).
		doc := a.syncComposerDocFromFields(sid, nil)
		doc.ApplyEdit(len(dup), len(doc.Text), "", ComposerEditUserInput)
		a.syncFieldsFromComposerDoc(doc)
		if a.ai.input != dup {
			t.Fatalf("after deleting user copy, input=%q, want %q", a.ai.input, dup)
		}

		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		if a.ai.input != "" {
			t.Fatalf("recovered copy should be stripped on switch, got %q", a.ai.input)
		}
		pend := a.ai.mgr.PendingReconfirmEntries(sid)
		if len(pend) != 1 || pend[0].Text != dup {
			t.Fatalf("expected recovered copy quarantined, got %+v", pend)
		}

		close(r.release)
		a.submitAIComposer() // empty composer -> no send
		time.Sleep(30 * time.Millisecond)
		if wire := r.snapshot(); len(wire) != 0 {
			t.Fatalf("expected 0 HTTP calls on empty composer, got %+v", wire)
		}
	})

	t.Run("explicit-delete-first-then-undo-restores-provenance", func(t *testing.T) {
		a, _, _, beB, sid := newR21ComposerHarness(t)
		a.ai.input = dup
		a.ai.lastObservedInput = dup
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{{ID: "q1", Text: dup}}) {
			t.Fatal("restore failed")
		}
		doc := a.syncComposerDocFromFields(sid, nil)
		doc.ApplyEdit(0, len(dup)+1, "", ComposerEditUserInput)
		if !doc.UndoEdit() {
			t.Fatal("UndoEdit returned false")
		}
		a.syncFieldsFromComposerDoc(doc)
		if a.ai.input != dup+"\n"+dup {
			t.Fatalf("after undo, input=%q", a.ai.input)
		}
		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		if a.ai.input != dup {
			t.Fatalf("after undo + switch, expected user copy kept, got %q", a.ai.input)
		}
		pend := a.ai.mgr.PendingReconfirmEntries(sid)
		if len(pend) != 1 || pend[0].Text != dup {
			t.Fatalf("after undo + switch, expected recovered copy quarantined, got %+v", pend)
		}
	})

	t.Run("ambiguous-string-only-sync-preserves-visible-text-and-blocks-silent-send", func(t *testing.T) {
		a, r, _, beB, sid := newR21ComposerHarness(t)
		q := r15TestUIQueue(t, a)
		a.ai.input = dup
		a.ai.lastObservedInput = dup
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{{ID: "q1", Text: dup}}) {
			t.Fatal("restore failed")
		}

		// String-only replacement with NO edit selection range: ambiguous!
		a.ai.input = dup
		r21RenderComposerFrame(a, sid)

		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		// 1. Visible text MUST be preserved (not silently destroyed).
		if a.ai.input != dup {
			t.Fatalf("ambiguous edit destroyed visible text: got %q, want %q", a.ai.input, dup)
		}
		// 2. Pending reconfirm entry MUST be created for explicit per-item confirmation.
		pend := a.ai.mgr.PendingReconfirmEntries(sid)
		if len(pend) != 1 || pend[0].Text != dup {
			t.Fatalf("expected 1 pending entry for ambiguous draft, got %+v", pend)
		}
		// 3. Silent submit MUST be blocked until user confirms/discards or edits!
		close(r.release)
		a.submitAIComposer()
		time.Sleep(40 * time.Millisecond)
		if wire := r.snapshot(); len(wire) != 0 {
			t.Fatalf("ambiguous drifted draft was silently sent to B: %+v", wire)
		}
		if a.ai.input != dup {
			t.Fatalf("blocked submit should preserve visible draft, got %q", a.ai.input)
		}

		// 4. Once user discards the pending re-confirm entry, sending is unblocked!
		a.discardPendingReconfirmInComposer(sid, pend[0])
		a.ai.mgr.RemovePendingReconfirmEntry(sid, 0)
		a.submitAIComposer()
		r15TestPumpUI(t, q, func() bool { return !a.ai.mgr.AnyRunning() && r.calls.Load() >= 1 })
		wire := r.snapshot()
		if len(wire) != 1 || !strings.HasPrefix(wire[0].host, "b") || !strings.Contains(wire[0].body, dup) {
			t.Fatalf("after resolving ambiguity, expected send to B, got %+v", wire)
		}
	})

	t.Run("duplicate-two-recovered-items-same-origin-unambiguous", func(t *testing.T) {
		a, _, _, beB, sid := newR21ComposerHarness(t)
		a.ai.input = "user-draft"
		a.ai.lastObservedInput = a.ai.input
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{
			{ID: "q1", Text: dup},
			{ID: "q2", Text: dup},
			{ID: "q3", Text: "only-for-C21"},
		}) {
			t.Fatal("restore failed")
		}
		a.ai.input = strings.TrimPrefix(a.ai.input, dup+"\n\n")
		r21RenderComposerFrame(a, sid)
		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		if a.ai.input != "user-draft" {
			t.Fatalf("kept=%q, want user-draft", a.ai.input)
		}
		pend := a.ai.mgr.PendingReconfirmEntries(sid)
		if len(pend) != 2 || pend[0].Text != dup || pend[1].Text != "only-for-C21" {
			t.Fatalf("unexpected pending: %+v", pend)
		}
	})
}

func TestR21ComposerAttachmentOwnershipAndDeletedFile(t *testing.T) {
	att := ai.ContextAttachment{Kind: "file", Label: "f.go", Path: "f.go", Content: "A21-SECRET-ATT"}

	t.Run("deleted-file-quarantines-empty-text-and-attachment-only", func(t *testing.T) {
		a, r, _, beB, sid := newR21ComposerHarness(t)
		q := r15TestUIQueue(t, a)
		a.ai.input = "user-draft"
		a.ai.lastObservedInput = a.ai.input
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{
			{ID: "q1", Text: "only-for-A21", Attachments: []ai.ContextAttachment{att}},
			{ID: "q2", Text: "only-for-C21"},
		}) {
			t.Fatal("restore failed")
		}

		// Delete text of item 0 while keeping its attachment chip attached.
		a.ai.input = strings.TrimPrefix(a.ai.input, "only-for-A21\n\n")
		r21RenderComposerFrame(a, sid)
		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")

		if a.ai.input != "user-draft" {
			t.Fatalf("kept=%q, want user-draft", a.ai.input)
		}
		if len(a.ai.attachments) != 0 {
			t.Fatalf("stale attachment should be stripped, got %+v", a.ai.attachments)
		}
		pend := a.ai.mgr.PendingReconfirmEntries(sid)
		if len(pend) != 2 {
			t.Fatalf("expected 2 pending entries, got %+v", pend)
		}
		if pend[0].Text != "" {
			t.Fatalf("deleted text was resurrected in pending[0]: %+v", pend[0])
		}
		if len(pend[0].Attachments) != 1 || pend[0].Attachments[0].Content != "A21-SECRET-ATT" {
			t.Fatalf("expected attachment-only quarantine in pending[0], got %+v", pend[0])
		}
		if pend[1].Text != "only-for-C21" || len(pend[1].Attachments) != 0 {
			t.Fatalf("unexpected pending[1]: %+v", pend[1])
		}

		close(r.release)
		a.submitAIComposer()
		r15TestPumpUI(t, q, func() bool { return !a.ai.mgr.AnyRunning() && r.calls.Load() >= 1 })
		wire := r.snapshot()
		if len(wire) != 1 || strings.Contains(wire[0].body, "A21-SECRET-ATT") || strings.Contains(wire[0].body, "only-for-A21") {
			t.Fatalf("leaked stale content to B: %+v", wire)
		}
	})

	t.Run("deleted-attachment-keeps-text-only-in-pending", func(t *testing.T) {
		a, _, _, beB, sid := newR21ComposerHarness(t)
		a.ai.input = "user-draft"
		a.ai.lastObservedInput = a.ai.input
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{
			{ID: "q1", Text: "only-for-A21", Attachments: []ai.ContextAttachment{att}},
		}) {
			t.Fatal("restore failed")
		}
		// User clicks X to remove attachment chip while keeping text.
		a.removeComposerAttachmentAt(sid, 0)
		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")

		if a.ai.input != "user-draft" {
			t.Fatalf("kept=%q, want user-draft", a.ai.input)
		}
		pend := a.ai.mgr.PendingReconfirmEntries(sid)
		if len(pend) != 1 || pend[0].Text != "only-for-A21" || len(pend[0].Attachments) != 0 {
			t.Fatalf("expected text-only pending after removing attachment, got %+v", pend)
		}
	})

	t.Run("deleted-both-quarantines-nothing", func(t *testing.T) {
		a, _, _, beB, sid := newR21ComposerHarness(t)
		a.ai.input = "user-draft"
		a.ai.lastObservedInput = a.ai.input
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{
			{ID: "q1", Text: "only-for-A21", Attachments: []ai.ContextAttachment{att}},
		}) {
			t.Fatal("restore failed")
		}
		a.ai.input = "user-draft"
		a.removeComposerAttachmentAt(sid, 0)
		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		if pend := a.ai.mgr.PendingReconfirmEntries(sid); len(pend) != 0 {
			t.Fatalf("expected 0 pending entries when both text and attachment deleted, got %+v", pend)
		}
	})

	t.Run("dedup-file-preserves-independent-user-attachment", func(t *testing.T) {
		a, r, _, beB, sid := newR21ComposerHarness(t)
		q := r15TestUIQueue(t, a)
		a.ai.input = "user-draft"
		a.ai.lastObservedInput = a.ai.input
		a.addAIAttachment(att)

		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{
			{ID: "q1", Text: "only-for-A21", Attachments: []ai.ContextAttachment{att}},
		}) {
			t.Fatal("restore failed")
		}
		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")

		if a.ai.input != "user-draft" {
			t.Fatalf("kept=%q, want user-draft", a.ai.input)
		}
		if len(a.ai.attachments) != 1 || a.ai.attachments[0].Content != "A21-SECRET-ATT" {
			t.Fatalf("user-owned deduplicated attachment was wrongly stripped: %+v", a.ai.attachments)
		}
		close(r.release)
		a.submitAIComposer()
		r15TestPumpUI(t, q, func() bool { return !a.ai.mgr.AnyRunning() && r.calls.Load() >= 1 })
		wire := r.snapshot()
		if len(wire) != 1 || !strings.Contains(wire[0].body, "A21-SECRET-ATT") || strings.Contains(wire[0].body, "only-for-A21") {
			t.Fatalf("unexpected B wire payload: %+v", wire)
		}
	})

	t.Run("multi-recovered-shared-attachment-keeps-valid-owner", func(t *testing.T) {
		a, _, _, beB, sid := newR21ComposerHarness(t)
		snapA, _ := a.ai.mgr.SessionSnapshot(sid)
		originA := captureUnsentPromptOriginWithMgr(a.ai.mgr, snapA, nil)

		// Switch to B and capture originB, then restore two items with heterogeneous origins sharing att.
		if err := a.ai.mgr.UpdateSessionErr(sid, func(s *ai.Session) {
			s.BackendID = beB.ID()
			s.BackendKind = beB.Kind()
		}); err != nil {
			t.Fatal(err)
		}
		snapB, _ := a.ai.mgr.SessionSnapshot(sid)
		originB := captureUnsentPromptOriginWithMgr(a.ai.mgr, snapB, nil)

		if !a.restoreRecoveredComposerItems(sid, []RecoveredComposerItem{
			{Item: ai.QueuedPrompt{ID: "q-old-A", Text: "from-A", Attachments: []ai.ContextAttachment{att}}, Origin: originA},
			{Item: ai.QueuedPrompt{ID: "q-cur-B", Text: "from-B", Attachments: []ai.ContextAttachment{att}}, Origin: originB},
		}) {
			t.Fatal("restoreRecoveredComposerItems failed")
		}
		a.reconcileRecoveredComposerForSession(sid)

		if a.ai.input != "from-B" {
			t.Fatalf("expected only valid B text kept, got %q", a.ai.input)
		}
		if len(a.ai.attachments) != 1 || a.ai.attachments[0].Content != "A21-SECRET-ATT" {
			t.Fatalf("shared attachment still owned by valid B item was stripped: %+v", a.ai.attachments)
		}
		pend := a.ai.mgr.PendingReconfirmEntries(sid)
		if len(pend) != 1 || pend[0].ID != "q-old-A" || pend[0].Text != "from-A" || len(pend[0].Attachments) != 1 {
			t.Fatalf("expected only stale A item quarantined, got %+v", pend)
		}
	})
}

func TestR21ComposerUTF8SeparatorsAndProgrammaticWiring(t *testing.T) {
	t.Run("utf8-chinese-and-emoji-rune-edits", func(t *testing.T) {
		a, _, _, beB, sid := newR21ComposerHarness(t)
		a.ai.input = "用户草稿🚀"
		a.ai.lastObservedInput = a.ai.input
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{
			{ID: "q1", Text: "中文指令🎉一号"},
			{ID: "q2", Text: "中文指令😀二号"},
		}) {
			t.Fatal("restore failed")
		}

		// Insert multi-byte prefix and emoji between items using rune offsets.
		doc := a.syncComposerDocFromFields(sid, nil)
		doc.ApplyRuneEdit(0, 0, "前缀🔥\n", ComposerEditUserInput)
		a.syncFieldsFromComposerDoc(doc)
		// Also test emoji mutation inside span 0 (sharing UTF-8 prefix bytes F0 9F 98: 😀 -> 😁).
		a.ai.input = strings.Replace(a.ai.input, "😀", "😁", 1)
		a.syncRecoveredComposerOffsets(sid)

		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		// Span 0 ("中文指令🎉一号") is intact -> stripped; span 1 was edited (😀->😁) -> kept!
		if strings.Contains(a.ai.input, "中文指令🎉一号") {
			t.Fatalf("intact Chinese/emoji span leaked: %q", a.ai.input)
		}
		if !strings.Contains(a.ai.input, "前缀🔥") || !strings.Contains(a.ai.input, "中文指令😁二号") || !strings.Contains(a.ai.input, "用户草稿🚀") {
			t.Fatalf("unexpected kept UTF-8 draft: %q", a.ai.input)
		}
		pend := a.ai.mgr.PendingReconfirmEntries(sid)
		if len(pend) != 1 || pend[0].Text != "中文指令🎉一号" {
			t.Fatalf("unexpected UTF-8 pending: %+v", pend)
		}
	})

	t.Run("separator-preservation-does-not-eat-user-newlines", func(t *testing.T) {
		// Case 1: Restored onto empty composer, user adds "\n\n用户草稿".
		a, _, _, beB, sid := newR21ComposerHarness(t)
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{{ID: "q1", Text: "only-for-A21"}}) {
			t.Fatal("restore failed")
		}
		doc := a.syncComposerDocFromFields(sid, nil)
		doc.ApplyEdit(len(doc.Text), len(doc.Text), "\n\n用户草稿", ComposerEditUserInput)
		a.syncFieldsFromComposerDoc(doc)

		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		if a.ai.input != "\n\n用户草稿" {
			t.Fatalf("user-typed newlines were eaten: got %q, want %q", a.ai.input, "\n\n用户草稿")
		}

		// Case 2: Restored ahead of "用户草稿" (1 auto "\n"), user inserts 2 extra "\n\n".
		a2, _, _, beB2, sid2 := newR21ComposerHarness(t)
		a2.ai.input = "用户草稿"
		a2.ai.lastObservedInput = a2.ai.input
		snap2, _ := a2.ai.mgr.SessionSnapshot(sid2)
		origin2 := captureUnsentPromptOriginWithMgr(a2.ai.mgr, snap2, nil)
		if !a2.restoreQueuedPromptsToComposerTracked(sid2, "", "", origin2, []ai.QueuedPrompt{{ID: "q2", Text: "only-for-A21"}}) {
			t.Fatal("restore failed")
		}
		doc2 := a2.syncComposerDocFromFields(sid2, nil)
		// Insert "\n\n" right after the auto-inserted "\n" at byte len("only-for-A21\n").
		insAt := len("only-for-A21\n")
		doc2.ApplyEdit(insAt, insAt, "\n\n", ComposerEditUserInput)
		a2.syncFieldsFromComposerDoc(doc2)

		r16ClickBackendOptionRow(t, a2, sid2, beB2, "Backend B", "model-two")
		if a2.ai.input != "\n\n用户草稿" {
			t.Fatalf("extra user newlines after auto-sep were eaten: got %q, want %q", a2.ai.input, "\n\n用户草稿")
		}
	})

	t.Run("programmatic-prepend-and-voice-append-preserve-span-offsets", func(t *testing.T) {
		a, _, _, beB, sid := newR21ComposerHarness(t)
		a.ai.input = "user-draft"
		a.ai.lastObservedInput = a.ai.input
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		if !a.restoreQueuedPromptsToComposerTracked(sid, "", "", origin, []ai.QueuedPrompt{{ID: "q1", Text: "only-for-A21"}}) {
			t.Fatal("restore failed")
		}
		// Prepend schedule prefix & append voice transcript via ComposerDocument wrappers.
		a.prependComposerTextProgrammatic("请帮我在 Gode 创建定时任务：", ComposerEditProgram)
		a.appendComposerTextRaw(" 语音补充", ComposerEditUserInput)

		r16ClickBackendOptionRow(t, a, sid, beB, "Backend B", "model-two")
		if strings.Contains(a.ai.input, "only-for-A21") {
			t.Fatalf("programmatic prepend corrupted span offset: %q", a.ai.input)
		}
		if !strings.Contains(a.ai.input, "请帮我在 Gode 创建定时任务：") || !strings.Contains(a.ai.input, "user-draft 语音补充") {
			t.Fatalf("programmatic user text lost: %q", a.ai.input)
		}
	})

	t.Run("idempotent-quarantine-by-queueID", func(t *testing.T) {
		a, _, _, _, sid := newR21ComposerHarness(t)
		q1 := ai.QueuedPrompt{ID: "dup-qid-1", Text: "first-prompt"}
		addPendingReconfirmEntriesIdempotent(a.ai.mgr, sid, q1, q1)
		addPendingReconfirmEntriesIdempotent(a.ai.mgr, sid, q1)
		pend := a.ai.mgr.PendingReconfirmEntries(sid)
		if len(pend) != 1 || pend[0].ID != "dup-qid-1" {
			t.Fatalf("expected idempotent quarantine of 1 entry, got %+v", pend)
		}
	})

	t.Run("delayed-async-recovery-guarded-by-revision-and-session-key", func(t *testing.T) {
		a, _, _, _, sid := newR21ComposerHarness(t)
		q := r15TestUIQueue(t, a)
		doc := a.syncComposerDocFromFields(sid, nil)
		snap, _ := a.ai.mgr.SessionSnapshot(sid)
		origin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, nil)
		curKey := a.currentComposerSessionKey(sid)

		// Simulate an in-flight async send recorded at postClearRev, then user starts typing
		// a newer manual draft before the delayed pre-backend cancel callback runs.
		postClearRev := doc.Revision
		a.syncMu.Lock()
		a.ai.asyncSendSeq = map[string]uint64{sid: 1}
		a.ai.asyncSendOrigins = map[string]asyncSendOrigin{
			sid: {
				mgr:         a.ai.mgr,
				epoch:       curKey.SessionEpoch,
				sendSeq:     1,
				prompt:      "stale-async-prompt",
				origin:      origin,
				sessionKey:  curKey,
				composerRev: postClearRev,
			},
		}
		a.syncMu.Unlock()

		// User types a new manual draft, bumping ComposerDocument.Revision.
		a.setComposerTextProgrammatic("newer-manual-draft", ComposerEditUserInput)

		// Delayed async pre-backend cancel arrives via postUI.
		a.handleAsyncPreBackendCancel(a.ai.mgr, sid, "stale-async-prompt", nil, nil)
		r15TestPumpUI(t, q, func() bool { return len(a.ai.mgr.PendingReconfirmEntries(sid)) > 0 })

		if a.ai.input != "newer-manual-draft" {
			t.Fatalf("delayed async callback overwrote newer manual draft: got %q", a.ai.input)
		}
		pend := a.ai.mgr.PendingReconfirmEntries(sid)
		if len(pend) != 1 || pend[0].Text != "stale-async-prompt" {
			t.Fatalf("expected stale async prompt routed to pending, got %+v", pend)
		}
		_ = fmt.Sprintf("verified rev=%d", a.ai.composerDoc.Revision)
	})
}
