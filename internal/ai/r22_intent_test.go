package ai

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
)

func waitForPendingApproval(t *testing.T, broker *ApprovalBroker, sid string) *PendingApproval {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if p := broker.Pending(sid); p != nil {
			return p
		}
		time.Sleep(3 * time.Millisecond)
	}
	return nil
}

// TestR22ToolWriteIntentPhysicalRootBinding verifies Work Package A4 (P0-2)
// end-to-end on executeDirectTool with a bare ApprovalBroker (proving that
// ToolWriteIntent populates TargetRoots & VerifyTargets and re-verifies
// immediately before Engine execution even without Manager.SetRootHooks).
func TestR22ToolWriteIntentPhysicalRootBinding(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	cases := []string{
		"waiting-root-once",
		"waiting-root",
		"after-root",
		"waiting-alias",
		"waiting-remove-readd",
		"waiting-parent-symlink-retargeted",
		"waiting-parent-dir-to-symlink",
		"waiting-leaf-replaced-by-symlink",
		"positive-atomic-save",
		"positive-branch-commit",
		"positive-unrelated-third-replaced",
		"positive-open-unsaved-buffer",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(tc, "symlink") || runtime.GOOS == "windows" && tc == "waiting-alias" {
				t.Skip("symlink test skipped on Windows")
			}

			eng, mainRoot, peerRoot, thirdRoot := r22NewMultiRootEngine(t)
			eng.ConfigureLSPs(nil)

			r21WriteFile(t, filepath.Join(peerRoot.Dir, "first.txt"), "old\n")
			r21WriteFile(t, filepath.Join(peerRoot.Dir, "second.txt"), "old\n")
			r21WriteFile(t, filepath.Join(peerRoot.Dir, "secret.txt"), "secret\n")
			r21WriteFile(t, filepath.Join(thirdRoot.Dir, "first.txt"), "third-old\n")

			firstRel := peerRoot.Name + "/first.txt"
			secondRel := peerRoot.Name + "/second.txt"

			switch tc {
			case "waiting-parent-symlink-retargeted":
				r21WriteFile(t, filepath.Join(peerRoot.Dir, "sub1", "first.txt"), "old\n")
				r21WriteFile(t, filepath.Join(peerRoot.Dir, "sub2", "first.txt"), "old\n")
				if err := os.Symlink("sub1", filepath.Join(peerRoot.Dir, "link")); err != nil {
					t.Fatal(err)
				}
				firstRel = peerRoot.Name + "/link/first.txt"
			case "waiting-parent-dir-to-symlink":
				r21WriteFile(t, filepath.Join(peerRoot.Dir, "sub", "first.txt"), "old\n")
				r21WriteFile(t, filepath.Join(peerRoot.Dir, "sub2", "first.txt"), "old\n")
				firstRel = peerRoot.Name + "/sub/first.txt"
			case "positive-open-unsaved-buffer":
				doc, err := eng.GetOrOpenDocument(filepath.Join(peerRoot.Dir, "first.txt"))
				if err != nil {
					t.Fatal(err)
				}
				doc.Buffer.Edit(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: "// unsaved\nold\n"})
			}

			broker := NewApprovalBroker(nil)
			sid := "sess-" + tc
			req := TurnRequest{
				SessionID:      sid,
				Mode:           ModeAgent,
				Approval:       ApprovalReview,
				PrimaryRoot:    mainRoot.Dir,
				WorkspaceRoots: eng.WorkspaceRoots(),
				ScopeRoot:      mainRoot.Name,
			}

			runEdit := func(targetRel string) (string, bool) {
				args, _ := json.Marshal(map[string]any{
					"path":     targetRel,
					"old_text": "old",
					"new_text": "edited",
					"save":     true,
				})
				ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				out, isErr, _, _ := executeDirectTool(ctx, eng, broker, req, "editor_edit", string(args))
				return out, isErr
			}

			mutate := func() {
				switch tc {
				case "waiting-root-once", "waiting-root", "after-root":
					if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".old"); err != nil {
						t.Fatal(err)
					}
					r21InitGitRepo(t, peerRoot.Dir)
					r21WriteFile(t, filepath.Join(peerRoot.Dir, "first.txt"), "old\n")
					r21WriteFile(t, filepath.Join(peerRoot.Dir, "second.txt"), "old\n")
				case "waiting-alias":
					if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(thirdRoot.Dir, peerRoot.Dir); err != nil {
						t.Fatal(err)
					}
					r21WriteFile(t, filepath.Join(peerRoot.Dir, "first.txt"), "old\n")
					r21WriteFile(t, filepath.Join(peerRoot.Dir, "second.txt"), "old\n")
				case "waiting-remove-readd":
					if err := eng.RemoveWorkspaceRoot(peerRoot.Dir); err != nil {
						t.Fatal(err)
					}
					if _, _, err := eng.AddWorkspaceRoot(peerRoot.Dir); err != nil {
						t.Fatal(err)
					}
				case "waiting-parent-symlink-retargeted":
					link := filepath.Join(peerRoot.Dir, "link")
					if err := os.Remove(link); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("sub2", link); err != nil {
						t.Fatal(err)
					}
				case "waiting-parent-dir-to-symlink":
					sub := filepath.Join(peerRoot.Dir, "sub")
					if err := os.Rename(sub, sub+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("sub2", sub); err != nil {
						t.Fatal(err)
					}
				case "waiting-leaf-replaced-by-symlink":
					leaf := filepath.Join(peerRoot.Dir, "first.txt")
					if err := os.Remove(leaf); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("secret.txt", leaf); err != nil {
						t.Fatal(err)
					}
				case "positive-atomic-save":
					leaf := filepath.Join(peerRoot.Dir, "first.txt")
					if err := os.Rename(leaf, leaf+".old"); err != nil {
						t.Fatal(err)
					}
					r21WriteFile(t, leaf, "old\n")
				case "positive-branch-commit":
					r22RunGit(t, peerRoot.Dir, "checkout", "-qb", "peer-feature")
					r21WriteFile(t, filepath.Join(peerRoot.Dir, "branch.txt"), "branch\n")
					r22RunGit(t, peerRoot.Dir, "add", "branch.txt")
					r22RunGit(t, peerRoot.Dir, "commit", "-qm", "branch commit")
				case "positive-unrelated-third-replaced":
					if err := os.Rename(thirdRoot.Dir, thirdRoot.Dir+".old"); err != nil {
						t.Fatal(err)
					}
					r21InitGitRepo(t, thirdRoot.Dir)
				}
			}

			// Turn 1: trigger approval card for out-of-scope edit on peer.
			type editRes struct {
				out   string
				isErr bool
			}
			ch1 := make(chan editRes, 1)
			go func() {
				out, isErr := runEdit(firstRel)
				ch1 <- editRes{out: out, isErr: isErr}
			}()

			pending1 := waitForPendingApproval(t, broker, sid)
			if pending1 == nil {
				t.Fatalf("%s: expected Turn 1 approval card", tc)
			}
			if len(pending1.TargetRoots) != 1 || pending1.VerifyTargets == nil {
				t.Fatalf("%s: expected TargetRoots (len=1) and VerifyTargets on PendingApproval, got roots=%d verify=%v",
					tc, len(pending1.TargetRoots), pending1.VerifyTargets != nil)
			}

			waiting := strings.HasPrefix(tc, "waiting-") || strings.HasPrefix(tc, "positive-")
			if waiting && tc != "positive-open-unsaved-buffer" {
				mutate()
			}

			if tc == "waiting-root-once" || tc == "waiting-parent-symlink-retargeted" {
				if !broker.ResolveRequest(sid, pending1.ID, DecisionAllowOnce) {
					t.Fatalf("%s: expected stale AllowOnce resolve to consume card as denied", tc)
				}
			} else {
				resolved := broker.ResolveRequest(sid, pending1.ID, DecisionAllowSession)
				isDrift := strings.HasPrefix(tc, "waiting-")
				if isDrift && resolved {
					t.Fatalf("%s: expected stale AllowSession resolve to return false", tc)
				}
				if !isDrift && !resolved {
					t.Fatalf("%s: expected valid AllowSession resolve to succeed", tc)
				}
			}

			res1 := <-ch1
			if tc == "after-root" {
				if res1.isErr {
					t.Fatalf("after-root: Turn 1 should succeed before root replacement, got %q", res1.out)
				}
				mutate()
			}

			// Turn 2: verify category grant hit vs forced fresh approval.
			ch2 := make(chan editRes, 1)
			go func() {
				out, isErr := runEdit(secondRel)
				ch2 <- editRes{out: out, isErr: isErr}
			}()

			var secondCard bool
			select {
			case res2 := <-ch2:
				// Auto-approved via category grant (no card popped).
				if res2.isErr {
					t.Fatalf("%s: Turn 2 auto-approved call failed unexpectedly: %q", tc, res2.out)
				}
			case <-time.After(150 * time.Millisecond):
				if p2 := waitForPendingApproval(t, broker, sid); p2 != nil {
					secondCard = true
					broker.ResolveRequest(sid, p2.ID, DecisionDeny)
				}
				res2 := <-ch2
				if !secondCard && res2.isErr {
					t.Fatalf("%s: Turn 2 failed without approval card: %q", tc, res2.out)
				}
			}

			switch tc {
			case "waiting-root-once", "waiting-root", "waiting-alias", "waiting-remove-readd":
				if !res1.isErr {
					t.Fatalf("%s: Turn 1 MUST fail after root drift, got %q", tc, res1.out)
				}
				if got := r21ReadFile(filepath.Join(peerRoot.Dir, "first.txt")); got != "old\n" {
					t.Fatalf("%s: replaced peer/first.txt was mutated: %q", tc, got)
				}
				if !secondCard {
					t.Fatalf("%s: Turn 2 MUST require fresh approval card (no stale category grant)", tc)
				}
				if got := r21ReadFile(filepath.Join(peerRoot.Dir, "second.txt")); got != "old\n" {
					t.Fatalf("%s: replaced peer/second.txt was mutated: %q", tc, got)
				}
			case "after-root":
				if !secondCard {
					t.Fatalf("after-root: Turn 2 MUST NOT auto-write replaced repo via stale category grant")
				}
				if got := r21ReadFile(filepath.Join(peerRoot.Dir, "second.txt")); got != "old\n" {
					t.Fatalf("after-root: replaced peer/second.txt was mutated: %q", got)
				}
			case "waiting-parent-symlink-retargeted":
				if !res1.isErr {
					t.Fatalf("%s: Turn 1 MUST fail after parent symlink retarget, got %q", tc, res1.out)
				}
				if got := r21ReadFile(filepath.Join(peerRoot.Dir, "sub1", "first.txt")); got != "old\n" {
					t.Fatalf("%s: sub1/first.txt mutated: %q", tc, got)
				}
				if got := r21ReadFile(filepath.Join(peerRoot.Dir, "sub2", "first.txt")); got != "old\n" {
					t.Fatalf("%s: sub2/first.txt mutated: %q", tc, got)
				}
			case "waiting-parent-dir-to-symlink":
				if !res1.isErr {
					t.Fatalf("%s: Turn 1 MUST fail after parent dir swapped to symlink, got %q", tc, res1.out)
				}
				if got := r21ReadFile(filepath.Join(peerRoot.Dir, "sub2", "first.txt")); got != "old\n" {
					t.Fatalf("%s: sub2/first.txt mutated: %q", tc, got)
				}
			case "waiting-leaf-replaced-by-symlink":
				if !res1.isErr {
					t.Fatalf("%s: Turn 1 MUST fail after regular leaf replaced with symlink, got %q", tc, res1.out)
				}
				if got := r21ReadFile(filepath.Join(peerRoot.Dir, "secret.txt")); got != "secret\n" {
					t.Fatalf("%s: secret.txt was mutated through substituted leaf symlink: %q", tc, got)
				}
			case "positive-atomic-save", "positive-branch-commit", "positive-unrelated-third-replaced", "positive-open-unsaved-buffer":
				if res1.isErr {
					t.Fatalf("%s: positive control Turn 1 failed: %q", tc, res1.out)
				}
				if secondCard {
					t.Fatalf("%s: positive control Turn 2 unexpectedly prompted for second card", tc)
				}
				wantFirst := "edited\n"
				if tc == "positive-open-unsaved-buffer" {
					wantFirst = "// unsaved\nedited\n"
				}
				if got := r21ReadFile(filepath.Join(peerRoot.Dir, "first.txt")); got != wantFirst {
					t.Fatalf("%s: first.txt = %q, want %q", tc, got, wantFirst)
				}
				if got := r21ReadFile(filepath.Join(peerRoot.Dir, "second.txt")); got != "edited\n" {
					t.Fatalf("%s: second.txt = %q, want %q", tc, got, "edited\n")
				}
			}
		})
	}
}

// TestR22ToolWriteIntentNonGitMutatingTools verifies ToolWriteIntent across
// workspace_rename_path (both source & destination roots), workspace_create_file,
// workspace_delete_path (including dangling leaf symlinks), editor_save, and
// batch edit targets.
func TestR22ToolWriteIntentNonGitMutatingTools(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	t.Run("rename-checks-both-source-and-destination-roots", func(t *testing.T) {
		for _, replaceSide := range []string{"source", "dest", "none"} {
			t.Run(replaceSide, func(t *testing.T) {
				eng, mainRoot, peerRoot, _ := r22NewMultiRootEngine(t)
				eng.ConfigureLSPs(nil)
				r21WriteFile(t, filepath.Join(mainRoot.Dir, "src.txt"), "payload\n")

				broker := NewApprovalBroker(nil)
				req := TurnRequest{
					SessionID:      "ren-" + replaceSide,
					Mode:           ModeAgent,
					Approval:       ApprovalReview,
					PrimaryRoot:    mainRoot.Dir,
					WorkspaceRoots: eng.WorkspaceRoots(),
				}
				args, _ := json.Marshal(map[string]any{
					"old_path": mainRoot.Name + "/src.txt",
					"new_path": peerRoot.Name + "/dst.txt",
				})

				type res struct {
					out   string
					isErr bool
				}
				done := make(chan res, 1)
				go func() {
					out, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_rename_path", string(args))
					done <- res{out, isErr}
				}()

				pending := waitForPendingApproval(t, broker, req.SessionID)
				if pending == nil {
					t.Fatal("expected approval card for workspace_rename_path")
				}
				if len(pending.TargetRoots) != 2 {
					t.Fatalf("expected 2 TargetRoots (source + dest), got %d", len(pending.TargetRoots))
				}

				switch replaceSide {
				case "source":
					if err := os.Rename(mainRoot.Dir, mainRoot.Dir+".old"); err != nil {
						t.Fatal(err)
					}
					r21InitGitRepo(t, mainRoot.Dir)
					r21WriteFile(t, filepath.Join(mainRoot.Dir, "src.txt"), "replacement-src\n")
				case "dest":
					if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".old"); err != nil {
						t.Fatal(err)
					}
					r21InitGitRepo(t, peerRoot.Dir)
				}

				broker.ResolveRequest(req.SessionID, pending.ID, DecisionAllowOnce)
				got := <-done

				if replaceSide == "none" {
					if got.isErr {
						t.Fatalf("rename control failed: %q", got.out)
					}
					if raw := r21ReadFile(filepath.Join(peerRoot.Dir, "dst.txt")); raw != "payload\n" {
						t.Fatalf("renamed file content = %q, want payload", raw)
					}
				} else {
					if !got.isErr {
						t.Fatalf("rename with replaced %s root MUST fail, got %q", replaceSide, got.out)
					}
					if _, err := os.Stat(filepath.Join(peerRoot.Dir, "dst.txt")); !os.IsNotExist(err) {
						t.Fatalf("dst.txt must NOT exist after replaced %s root", replaceSide)
					}
					if replaceSide == "dest" {
						if raw := r21ReadFile(filepath.Join(mainRoot.Dir, "src.txt")); raw != "payload\n" {
							t.Fatalf("src.txt must remain untouched when dest root replaced, got %q", raw)
						}
					} else {
						if raw := r21ReadFile(filepath.Join(mainRoot.Dir, "src.txt")); raw != "replacement-src\n" {
							t.Fatalf("replacement src.txt must remain untouched, got %q", raw)
						}
					}
				}
			})
		}
	})

	t.Run("create-file-catches-root-replace-and-new-intermediate-symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test skipped on Windows")
		}
		eng, mainRoot, peerRoot, _ := r22NewMultiRootEngine(t)
		eng.ConfigureLSPs(nil)
		if err := os.MkdirAll(filepath.Join(peerRoot.Dir, "evil"), 0o755); err != nil {
			t.Fatal(err)
		}

		broker := NewApprovalBroker(nil)
		req := TurnRequest{
			SessionID:      "create-sym",
			Mode:           ModeAgent,
			Approval:       ApprovalReview,
			PrimaryRoot:    mainRoot.Dir,
			WorkspaceRoots: eng.WorkspaceRoots(),
			ScopeRoot:      mainRoot.Name,
		}
		args, _ := json.Marshal(map[string]any{
			"path":    peerRoot.Name + "/newdir/created.txt",
			"content": "hello\n",
		})
		done := make(chan bool, 1)
		go func() {
			_, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_create_file", string(args))
			done <- isErr
		}()

		pending := waitForPendingApproval(t, broker, req.SessionID)
		if pending == nil {
			t.Fatal("expected approval card for out-of-scope workspace_create_file")
		}
		// While waiting, create a symlink at previously missing intermediate "newdir".
		if err := os.Symlink("evil", filepath.Join(peerRoot.Dir, "newdir")); err != nil {
			t.Fatal(err)
		}
		broker.ResolveRequest(req.SessionID, pending.ID, DecisionAllowOnce)
		if !<-done {
			t.Fatal("expected workspace_create_file to fail when missing parent became symlink")
		}
		if _, err := os.Stat(filepath.Join(peerRoot.Dir, "evil", "created.txt")); !os.IsNotExist(err) {
			t.Fatal("created.txt must NOT be written through injected intermediate symlink")
		}
	})

	t.Run("delete-root-replace-denied-and-dangling-symlink-preserved", func(t *testing.T) {
		eng, mainRoot, peerRoot, _ := r22NewMultiRootEngine(t)
		eng.ConfigureLSPs(nil)
		r21WriteFile(t, filepath.Join(peerRoot.Dir, "victim.txt"), "keep\n")

		broker := NewApprovalBroker(nil)
		req := TurnRequest{
			SessionID:      "del-root",
			Mode:           ModeAgent,
			Approval:       ApprovalReview,
			PrimaryRoot:    mainRoot.Dir,
			WorkspaceRoots: eng.WorkspaceRoots(),
		}
		args, _ := json.Marshal(map[string]any{"path": peerRoot.Name + "/victim.txt"})
		done := make(chan bool, 1)
		go func() {
			_, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_delete_path", string(args))
			done <- isErr
		}()
		pending := waitForPendingApproval(t, broker, req.SessionID)
		if pending == nil {
			t.Fatal("expected approval card for workspace_delete_path")
		}
		if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".old"); err != nil {
			t.Fatal(err)
		}
		r21InitGitRepo(t, peerRoot.Dir)
		r21WriteFile(t, filepath.Join(peerRoot.Dir, "victim.txt"), "replacement-keep\n")

		broker.ResolveRequest(req.SessionID, pending.ID, DecisionAllowOnce)
		if !<-done {
			t.Fatal("expected workspace_delete_path to fail after root replacement")
		}
		if got := r21ReadFile(filepath.Join(peerRoot.Dir, "victim.txt")); got != "replacement-keep\n" {
			t.Fatalf("replacement repo victim.txt was deleted or altered: %q", got)
		}

		// Deleting a dangling leaf symlink inside an unchanged root must succeed.
		if runtime.GOOS != "windows" {
			dangle := filepath.Join(mainRoot.Dir, "dangling-link")
			if err := os.Symlink("/nonexistent-r22-target", dangle); err != nil {
				t.Fatal(err)
			}
			argsD, _ := json.Marshal(map[string]any{"path": mainRoot.Name + "/dangling-link"})
			doneD := make(chan bool, 1)
			go func() {
				_, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_delete_path", string(argsD))
				doneD <- isErr
			}()
			pD := waitForPendingApproval(t, broker, req.SessionID)
			if pD == nil {
				t.Fatal("expected approval card for dangling symlink delete")
			}
			broker.ResolveRequest(req.SessionID, pD.ID, DecisionAllowOnce)
			if <-doneD {
				t.Fatal("expected deleting dangling leaf symlink in unchanged root to succeed")
			}
			if _, err := os.Lstat(dangle); !os.IsNotExist(err) {
				t.Fatalf("dangling symlink was not deleted: %v", err)
			}
		}
	})

	t.Run("editor-save-and-batch-edits-intent", func(t *testing.T) {
		eng, mainRoot, peerRoot, _ := r22NewMultiRootEngine(t)
		eng.ConfigureLSPs(nil)
		r21WriteFile(t, filepath.Join(mainRoot.Dir, "a.txt"), "a\n")
		r21WriteFile(t, filepath.Join(peerRoot.Dir, "b.txt"), "b\n")

		// Batch edits intent captures both roots and detects replacement of either.
		rawBatch := map[string]any{
			"edits": []any{
				map[string]any{"path": mainRoot.Name + "/a.txt"},
				map[string]any{"path": peerRoot.Name + "/b.txt"},
			},
		}
		meta := ClassifyTool("editor_edit", "")
		intent, err := buildToolWriteIntent(t.Context(), eng, TurnRequest{Mode: ModeAgent, PrimaryRoot: mainRoot.Dir}, meta, rawBatch)
		if err != nil {
			t.Fatalf("buildToolWriteIntent(batch): %v", err)
		}
		if len(intent.Targets) != 2 || len(intent.TargetRoots) != 2 {
			t.Fatalf("expected 2 targets and 2 target roots for batch edit, got %d / %d", len(intent.Targets), len(intent.TargetRoots))
		}
		if err := intent.Verify(t.Context(), eng); err != nil {
			t.Fatalf("batch intent.Verify before drift failed: %v", err)
		}

		// editor_save through executeDirectTool refuses write when peer is replaced during wait.
		doc, err := eng.GetOrOpenDocument(filepath.Join(peerRoot.Dir, "b.txt"))
		if err != nil {
			t.Fatal(err)
		}
		doc.Buffer.Edit(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: "modified-buffer\n"})

		broker := NewApprovalBroker(nil)
		req := TurnRequest{
			SessionID:      "save-root",
			Mode:           ModeAgent,
			Approval:       ApprovalReview,
			PrimaryRoot:    mainRoot.Dir,
			WorkspaceRoots: eng.WorkspaceRoots(),
			ScopeRoot:      mainRoot.Name,
		}
		argsS, _ := json.Marshal(map[string]any{"path": peerRoot.Name + "/b.txt"})
		doneS := make(chan bool, 1)
		go func() {
			_, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "editor_save", string(argsS))
			doneS <- isErr
		}()
		pS := waitForPendingApproval(t, broker, req.SessionID)
		if pS == nil {
			t.Fatal("expected approval card for out-of-scope editor_save")
		}
		if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".old"); err != nil {
			t.Fatal(err)
		}
		r21InitGitRepo(t, peerRoot.Dir)
		r21WriteFile(t, filepath.Join(peerRoot.Dir, "b.txt"), "replacement-b\n")

		// Batch intent built earlier must ALSO fail now.
		if err := intent.Verify(t.Context(), eng); err == nil {
			t.Fatal("batch intent.Verify MUST fail after peer root replacement")
		}

		broker.ResolveRequest(req.SessionID, pS.ID, DecisionAllowOnce)
		if !<-doneS {
			t.Fatal("editor_save MUST fail after peer root replacement")
		}
		if got := r21ReadFile(filepath.Join(peerRoot.Dir, "b.txt")); got != "replacement-b\n" {
			t.Fatalf("replacement peer/b.txt was overwritten by editor_save: %q", got)
		}
	})
}

// TestR22CommandScopeAndScheduledWorktreeIntentBinding verifies that command
// approvals (scopeDirectCommand / bindCommandTargetRoots / CommandGrant) and
// scheduledToolService non-Git mutating operations bind physical RootIdentity
// and refuse execution on root replacement.
func TestR22CommandScopeAndScheduledWorktreeIntentBinding(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	t.Run("command-scope-binds-target-root-and-non-git-dir-replacement", func(t *testing.T) {
		eng, mainRoot, peerRoot, _ := r22NewMultiRootEngine(t)
		eng.ConfigureLSPs(nil)

		req := TurnRequest{
			SessionID:      "cmd-scope",
			Mode:           ModeAgent,
			Approval:       ApprovalReview,
			PrimaryRoot:    mainRoot.Dir,
			WorkspaceRoots: eng.WorkspaceRoots(),
		}
		// 1. Direct command tool (go_test_run on peer) binds peer RootIdentity.
		p := PendingApproval{
			SessionID: req.SessionID,
			ToolName:  "go_test_run",
			Category:  "test",
			InputJSON: `{"root":"` + peerRoot.Name + `","package":"./..."}`,
		}
		req.scopeDirectCommand(eng, &p, map[string]any{"root": peerRoot.Name, "package": "./..."})
		if len(p.TargetRoots) != 1 || p.VerifyTargets == nil {
			t.Fatalf("expected scopeDirectCommand to bind peer RootIdentity & VerifyTargets, got roots=%d verify=%v",
				len(p.TargetRoots), p.VerifyTargets != nil)
		}
		if !p.VerifyTargets(t.Context()) {
			t.Fatal("VerifyTargets should pass before peer replacement")
		}
		if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".old"); err != nil {
			t.Fatal(err)
		}
		r21InitGitRepo(t, peerRoot.Dir)
		if p.VerifyTargets(t.Context()) {
			t.Fatal("VerifyTargets MUST fail after peer replacement")
		}

		// 2. Non-Git directory replacement invalidates CommandGrant.same even without .git.
		nonGitDir := filepath.Join(t.TempDir(), "plain-proj")
		if err := os.MkdirAll(nonGitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		ngReq := TurnRequest{
			SessionID:      "cmd-nongit",
			Mode:           ModeAgent,
			Approval:       ApprovalReview,
			PrimaryRoot:    nonGitDir,
			WorkspaceRoots: []engine.WorkspaceRoot{{Name: "plain-proj", Dir: nonGitDir}},
		}
		broker := NewApprovalBroker(nil)
		cmdData, _ := json.Marshal(map[string]string{"cwd": nonGitDir, "command": "go test ./..."})
		pa := ngReq.nativeApproval("Claude Code", "Bash", "execute", string(cmdData), "")
		bindCommandTargetRoots(nil, &pa)
		if len(pa.TargetRoots) != 1 || pa.VerifyTargets == nil {
			t.Fatalf("expected bindCommandTargetRoots to capture non-git root identity")
		}
		g1 := verifiedCommandGrant(t.Context(), pa)
		if g1 == nil {
			t.Fatal("expected verifiedCommandGrant on non-git dir")
		}
		rememberGrant(t, broker, pa, false)

		// Replace non-git dir with a fresh directory at the same path.
		if err := os.Rename(nonGitDir, nonGitDir+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(nonGitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		pa2 := ngReq.nativeApproval("Claude Code", "Bash", "execute", string(cmdData), "")
		bindCommandTargetRoots(nil, &pa2)
		g2 := verifiedCommandGrant(t.Context(), pa2)
		if g2 == nil {
			t.Fatal("expected verifiedCommandGrant on replaced non-git dir")
		}
		if g1.same(*g2) {
			t.Fatal("CommandGrant.same MUST return false after non-git directory replacement")
		}
		denyGrant(t, broker, pa2)
	})

	t.Run("scheduled-service-edit-and-rename-refuse-replaced-root", func(t *testing.T) {
		for _, hostInteractive := range []bool{false, true} {
			name := "scheduled"
			if hostInteractive {
				name = "host-interactive"
			}
			t.Run(name, func(t *testing.T) {
				eng, mainRoot, peerRoot, thirdRoot := r22NewMultiRootEngine(t)
				eng.ConfigureLSPs(nil)
				r21WriteFile(t, filepath.Join(peerRoot.Dir, "doc.txt"), "old\n")
				r21WriteFile(t, filepath.Join(peerRoot.Dir, "atomic.txt"), "old\n")

				broker := NewApprovalBroker(nil)
				req := TurnRequest{
					SessionID:          "sched-" + name,
					Mode:               ModeAgent,
					Approval:           ApprovalReview,
					schedulePermission: ScheduleRequireApproval,
					PrimaryRoot:        mainRoot.Dir,
					WorkspaceRoots:     eng.WorkspaceRoots(),
					ScopeRoot:          mainRoot.Name,
				}
				svc := newWorkspaceTaskService(eng, broker, req)
				defer svc.stop()
				if hostInteractive {
					svc.hostWorktreeGuard = true
				}

				// Positive control: atomic leaf replacement + unrelated third repo replacement succeeds.
				doneOK := make(chan error, 1)
				go func() {
					_, err := svc.EditFile(t.Context(), engine.EditRequest{
						Path:    peerRoot.Name + "/atomic.txt",
						OldText: "old",
						NewText: "edited",
						Save:    true,
					})
					doneOK <- err
				}()
				pOK := waitForPendingApproval(t, broker, req.SessionID)
				if pOK == nil {
					t.Fatal("expected approval card for scheduled EditFile positive control")
				}
				if len(pOK.TargetRoots) != 1 || pOK.VerifyTargets == nil {
					t.Fatalf("expected scheduled PendingApproval to bind TargetRoots & VerifyTargets")
				}
				atomicFile := filepath.Join(peerRoot.Dir, "atomic.txt")
				if err := os.Rename(atomicFile, atomicFile+".old"); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, atomicFile, "old\n")
				if err := os.Rename(thirdRoot.Dir, thirdRoot.Dir+".old"); err != nil {
					t.Fatal(err)
				}
				r21InitGitRepo(t, thirdRoot.Dir)
				broker.ResolveRequest(req.SessionID, pOK.ID, DecisionAllowOnce)
				if err := <-doneOK; err != nil {
					t.Fatalf("positive control EditFile failed: %v", err)
				}
				if got := r21ReadFile(atomicFile); got != "edited\n" {
					t.Fatalf("positive control atomic.txt = %q, want edited", got)
				}

				// Negative test: peer replaced while waiting on approval -> denied even on AllowOnce.
				doneFail := make(chan error, 1)
				go func() {
					_, err := svc.EditFile(t.Context(), engine.EditRequest{
						Path:    peerRoot.Name + "/doc.txt",
						OldText: "old",
						NewText: "hacked",
						Save:    true,
					})
					doneFail <- err
				}()
				pFail := waitForPendingApproval(t, broker, req.SessionID)
				if pFail == nil {
					t.Fatal("expected approval card for scheduled EditFile negative test")
				}
				if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".old"); err != nil {
					t.Fatal(err)
				}
				r21InitGitRepo(t, peerRoot.Dir)
				r21WriteFile(t, filepath.Join(peerRoot.Dir, "doc.txt"), "old\n")
				broker.ResolveRequest(req.SessionID, pFail.ID, DecisionAllowOnce)
				if err := <-doneFail; err == nil {
					t.Fatal("scheduled EditFile MUST fail after peer replacement during approval wait")
				}
				if got := r21ReadFile(filepath.Join(peerRoot.Dir, "doc.txt")); got != "old\n" {
					t.Fatalf("replaced peer/doc.txt was mutated through scheduledToolService: %q", got)
				}
			})
		}
	})
}
