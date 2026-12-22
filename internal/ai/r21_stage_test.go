package ai

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/engine"
)

func r21StageGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=R21AI",
		"GIT_AUTHOR_EMAIL=r21ai@example.invalid",
		"GIT_COMMITTER_NAME=R21AI",
		"GIT_COMMITTER_EMAIL=r21ai@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git -C %s %v failed: %v\n%s", dir, args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func r21StageStaged(t *testing.T, dir string) []string {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "diff", "--cached", "--name-only", "-z")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git diff --cached in %s: %v", dir, err)
	}
	if len(out) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func r21StageRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r21StageGitCmd(t, dir, "init", "-b", "main")
	r21StageGitCmd(t, dir, "config", "user.name", "R21AI")
	r21StageGitCmd(t, dir, "config", "user.email", "r21ai@example.invalid")
	r21WriteFile(t, filepath.Join(dir, "seed.txt"), "seed\n")
	r21StageGitCmd(t, dir, "add", "--", "seed.txt")
	r21StageGitCmd(t, dir, "commit", "-qm", "init")
}

func TestR21DirectToolsGitStageStrictValidationAndPlanBinding(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	t.Run("multi-type-cross-missing-blank-not-dir-link-mid-loop", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args any
			root string
			prep func(t *testing.T, x, y string)
		}{
			{
				name: "multi-type",
				args: []any{"one", nil, 123},
			},
			{
				name: "cross-missing",
				args: []any{"one", "peer/no-such-path"},
			},
			{
				name: "blank",
				args: []any{"one", "peer/  "},
			},
			{
				name: "not-dir",
				args: []any{"other/../one"},
			},
			{
				name: "not-dir-link",
				args: []any{"link/../one"},
				prep: func(t *testing.T, x, y string) {
					if runtime.GOOS == "windows" {
						t.Skip("symlink test")
					}
					if err := os.Symlink("other", filepath.Join(x, "link")); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "mid-loop",
				args: []any{"link/one"},
				prep: func(t *testing.T, x, y string) {
					if runtime.GOOS == "windows" {
						t.Skip("symlink test")
					}
					if err := os.Symlink(filepath.Join(y, "other")+"/../../main", filepath.Join(x, "link")); err != nil {
						t.Fatal(err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := t.TempDir()
				x := filepath.Join(base, "main")
				y := filepath.Join(base, "peer")
				r21StageRepo(t, x)
				r21StageRepo(t, y)
				r21WriteFile(t, filepath.Join(x, "one"), "one\n")
				r21WriteFile(t, filepath.Join(x, "other"), "x\n")
				r21WriteFile(t, filepath.Join(y, "two"), "two\n")
				r21WriteFile(t, filepath.Join(y, "other"), "y\n")
				if tc.prep != nil {
					tc.prep(t, x, y)
				}

				eng, err := engine.New(x, "headless")
				if err != nil {
					t.Fatal(err)
				}
				defer eng.Close()
				eng.ConfigureLSPs(nil)
				if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
					t.Fatal(err)
				}

				b := NewApprovalBroker(nil)
				req := TurnRequest{
					SessionID:      "s-r21",
					Mode:           ModeAgent,
					Approval:       ApprovalAuto,
					PrimaryRoot:    x,
					WorkspaceRoots: eng.WorkspaceRoots(),
				}
				rawArgs, _ := json.Marshal(map[string]any{"paths": tc.args, "root": tc.root})
				out, isErr, _, _ := executeDirectTool(t.Context(), eng, b, req, "git_stage", string(rawArgs))
				if !isErr {
					t.Fatalf("expected error for %s, got success: %s", tc.name, out)
				}
				if gx, gy := r21StageStaged(t, x), r21StageStaged(t, y); len(gx) != 0 || len(gy) != 0 {
					t.Fatalf("%s mutated index: X=%q Y=%q", tc.name, gx, gy)
				}
			})
		}
	})

	t.Run("switch-link-during-approval-wait", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test")
		}
		base := t.TempDir()
		x := filepath.Join(base, "main")
		r21StageRepo(t, x)
		r21WriteFile(t, filepath.Join(x, "sub1", "file"), "1\n")
		r21WriteFile(t, filepath.Join(x, "sub2", "file"), "2\n")
		link := filepath.Join(x, "link")
		if err := os.Symlink("sub1", link); err != nil {
			t.Fatal(err)
		}

		eng, err := engine.New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		b := NewApprovalBroker(nil)
		req := TurnRequest{
			SessionID:      "s-switch",
			Mode:           ModeAgent,
			Approval:       ApprovalReview,
			PrimaryRoot:    x,
			WorkspaceRoots: eng.WorkspaceRoots(),
		}
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		done := make(chan bool, 1)
		go func() {
			_, isErr, _, _ := executeDirectTool(ctx, eng, b, req, "git_stage", `{"paths":["link/file"]}`)
			done <- isErr
		}()

		var pending *PendingApproval
		for dl := time.Now().Add(4 * time.Second); time.Now().Before(dl); {
			if p := b.Pending("s-switch"); p != nil {
				pending = p
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if pending == nil {
			t.Fatal("expected pending approval card for switch-link")
		}
		if pending.PlanID == "" || pending.PlanFingerprint == "" {
			t.Fatalf("expected plan binding on pending card: %+v", pending)
		}
		if !strings.Contains(pending.Target, "sub1/file") {
			t.Fatalf("expected approval target to display resolved sub1/file, got %q", pending.Target)
		}

		// Flip link sub1 -> sub2 while card is open.
		if err := os.Rename(link, link+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("sub2", link); err != nil {
			t.Fatal(err)
		}

		accepted := b.ResolveRequest("s-switch", pending.ID, DecisionAllowOnce)
		if accepted {
			t.Fatalf("expected ResolveRequest to refuse stale switch-link plan")
		}
		if !<-done {
			t.Fatalf("expected executeDirectTool to fail after switch-link")
		}
		if gx := r21StageStaged(t, x); len(gx) != 0 {
			t.Fatalf("X index mutated after switch-link: %q", gx)
		}
	})

	t.Run("wait-root-during-approval-wait", func(t *testing.T) {
		base := t.TempDir()
		x := filepath.Join(base, "main")
		y := filepath.Join(base, "peer")
		r21StageRepo(t, x)
		r21StageRepo(t, y)
		r21WriteFile(t, filepath.Join(x, "one"), "1\n")
		r21WriteFile(t, filepath.Join(y, "two"), "2\n")

		eng, err := engine.New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)
		if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
			t.Fatal(err)
		}

		b := NewApprovalBroker(nil)
		req := TurnRequest{
			SessionID:      "s-wait-root",
			Mode:           ModeAgent,
			Approval:       ApprovalReview,
			PrimaryRoot:    x,
			WorkspaceRoots: eng.WorkspaceRoots(),
		}
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		done := make(chan bool, 1)
		go func() {
			_, isErr, _, _ := executeDirectTool(ctx, eng, b, req, "git_stage", `{"paths":["one","peer/two"]}`)
			done <- isErr
		}()

		var pending *PendingApproval
		for dl := time.Now().Add(4 * time.Second); time.Now().Before(dl); {
			if p := b.Pending("s-wait-root"); p != nil {
				pending = p
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if pending == nil {
			t.Fatal("expected pending approval card for wait-root")
		}
		if !strings.Contains(pending.Target, "main: one") || !strings.Contains(pending.Target, "peer: two") {
			t.Fatalf("expected multi-repo targets on approval card, got %q", pending.Target)
		}

		// Replace repo Y with a brand-new repo at the same path during approval wait.
		if err := os.Rename(y, y+".old"); err != nil {
			t.Fatal(err)
		}
		r21StageRepo(t, y)
		r21WriteFile(t, filepath.Join(y, "two"), "replacement\n")

		accepted := b.ResolveRequest("s-wait-root", pending.ID, DecisionAllowOnce)
		if accepted {
			t.Fatalf("expected ResolveRequest to refuse replaced Y repo")
		}
		if !<-done {
			t.Fatalf("expected executeDirectTool to fail after Y replacement")
		}
		if gx, gy := r21StageStaged(t, x), r21StageStaged(t, y); len(gx) != 0 || len(gy) != 0 {
			t.Fatalf("indexes mutated after wait-root: X=%q Y=%q", gx, gy)
		}
	})

	t.Run("wait-owner-and-wait-stable-controls", func(t *testing.T) {
		for _, tc := range []string{"wait-owner", "wait-stable"} {
			t.Run(tc, func(t *testing.T) {
				base := t.TempDir()
				x := filepath.Join(base, "main")
				y := filepath.Join(base, "peer")
				r21StageRepo(t, x)
				r21StageRepo(t, y)
				r21WriteFile(t, filepath.Join(x, "one"), "1\n")
				r21WriteFile(t, filepath.Join(y, "two"), "2\n")

				eng, err := engine.New(x, "headless")
				if err != nil {
					t.Fatal(err)
				}
				defer eng.Close()
				eng.ConfigureLSPs(nil)
				if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
					t.Fatal(err)
				}

				b := NewApprovalBroker(nil)
				var ownerLost atomic.Bool
				ctx := withBeforeToolWriteHook(t.Context(), func(_ string, _ string, paths []string) error {
					if ownerLost.Load() {
						return errors.New("window_ownership_lost")
					}
					if len(paths) < 2 {
						return errors.New("expected both repo write paths from plan")
					}
					return nil
				})
				req := TurnRequest{
					SessionID:      "s-" + tc,
					Mode:           ModeAgent,
					Approval:       ApprovalReview,
					PrimaryRoot:    x,
					WorkspaceRoots: eng.WorkspaceRoots(),
				}
				done := make(chan bool, 1)
				go func() {
					_, isErr, _, _ := executeDirectTool(ctx, eng, b, req, "git_stage", `{"paths":["one","peer/two"]}`)
					done <- isErr
				}()

				var pending *PendingApproval
				for dl := time.Now().Add(4 * time.Second); time.Now().Before(dl); {
					if p := b.Pending("s-" + tc); p != nil {
						pending = p
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
				if pending == nil {
					t.Fatal("expected pending approval")
				}
				if tc == "wait-owner" {
					ownerLost.Store(true)
				}
				if !b.ResolveRequest("s-"+tc, pending.ID, DecisionAllowOnce) {
					t.Fatalf("expected ResolveRequest acceptance for %s", tc)
				}
				isErr := <-done
				gx, gy := r21StageStaged(t, x), r21StageStaged(t, y)
				if tc == "wait-owner" {
					if !isErr || len(gx) != 0 || len(gy) != 0 {
						t.Fatalf("wait-owner failed: isErr=%v X=%q Y=%q", isErr, gx, gy)
					}
				} else {
					if isErr || !slices.Equal(gx, []string{"one"}) || !slices.Equal(gy, []string{"two"}) {
						t.Fatalf("wait-stable failed: isErr=%v X=%q Y=%q", isErr, gx, gy)
					}
				}
			})
		}
	})

	t.Run("live-write-scheduler-reuses-own-lease-and-blocks-foreign-holder", func(t *testing.T) {
		hub := NewHub(t.TempDir())
		restore := SetGlobalHubForTest(hub)
		defer restore()

		base := t.TempDir()
		x := filepath.Join(base, "main")
		y := filepath.Join(base, "peer")
		r21StageRepo(t, x)
		r21StageRepo(t, y)
		r21WriteFile(t, filepath.Join(x, "one"), "1\n")
		r21WriteFile(t, filepath.Join(y, "two"), "2\n")

		eng, err := engine.New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)
		if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
			t.Fatal(err)
		}

		// Caller session already holds X's live write lease (must reuse without deadlock!).
		xSlot, granted, _ := hub.Scheduler().AcquireOrQueueEntryKey(x, LiveWriteEntry{
			TargetID:  "caller-target",
			RunID:     "caller-run",
			SessionID: "sess-owner",
		})
		if !granted {
			t.Fatal("failed to acquire caller lease on X")
		}
		defer hub.Scheduler().CompleteRunAndTakeNext(xSlot, "caller-target", "caller-run")

		// Another session holds Y's live write lease -> multi-repo stage MUST fail cleanly with 0 mutations!
		ySlot, grantedY, _ := hub.Scheduler().AcquireOrQueueEntryKey(y, LiveWriteEntry{
			TargetID:  "foreign-target",
			RunID:     "foreign-run",
			SessionID: "sess-other",
		})
		if !grantedY {
			t.Fatal("failed to acquire foreign lease on Y")
		}

		req := TurnRequest{
			SessionID:      "sess-owner",
			Mode:           ModeAgent,
			Approval:       ApprovalAuto,
			PrimaryRoot:    x,
			WorkspaceRoots: eng.WorkspaceRoots(),
		}
		_, isErr, _, _ := executeDirectTool(t.Context(), eng, nil, req, "git_stage", `{"paths":["one","peer/two"]}`)
		if !isErr {
			t.Fatalf("expected error while foreign task holds Y write lease")
		}
		if gx, gy := r21StageStaged(t, x), r21StageStaged(t, y); len(gx) != 0 || len(gy) != 0 {
			t.Fatalf("index mutated despite foreign write lease: X=%q Y=%q", gx, gy)
		}

		// Release Y's foreign lease -> now caller reuses X's lease and acquires Y's lease cleanly!
		hub.Scheduler().CompleteRunAndTakeNext(ySlot, "foreign-target", "foreign-run")
		out, isErr, _, _ := executeDirectTool(t.Context(), eng, nil, req, "git_stage", `{"paths":["one","peer/two"]}`)
		if isErr {
			t.Fatalf("expected success after Y lease released, got: %s", out)
		}
		if gx, gy := r21StageStaged(t, x), r21StageStaged(t, y); !slices.Equal(gx, []string{"one"}) || !slices.Equal(gy, []string{"two"}) {
			t.Fatalf("expected both repos staged, got X=%q Y=%q", gx, gy)
		}
		// Caller's own lease on X must still be intact!
		if !hub.Scheduler().IsActiveHolder(xSlot, "caller-target", "caller-run") {
			t.Fatalf("caller's existing lease on X was unexpectedly released")
		}
	})

	t.Run("scheduled-service-never-bypasses-authorization-via-plan-or-handle", func(t *testing.T) {
		base := t.TempDir()
		x := filepath.Join(base, "main")
		r21StageRepo(t, x)
		r21WriteFile(t, filepath.Join(x, "one"), "1\n")

		eng, err := engine.New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		// Read-only scheduled service MUST deny PrepareGitStage, ExecuteGitStagePlan, and handles.
		roSvc := newWorktreeService(eng, nil, TurnRequest{
			SessionID: "sched-ro",
			Mode:      ModeAgent,
			Approval:  ApprovalReadOnly,
		}, eng)
		defer roSvc.stop()

		rawPlan, err := eng.PrepareGitStage(t.Context(), "", []string{"one"})
		if err != nil {
			t.Fatal(err)
		}
		if err := roSvc.ExecuteGitStagePlan(t.Context(), rawPlan); err == nil {
			t.Fatalf("read-only scheduledToolService executed raw Engine GitStagePlan without authorization")
		}
		if _, err := roSvc.PrepareGitStageHandle(t.Context(), []string{"one"}, ""); err == nil {
			t.Fatalf("read-only scheduledToolService issued a GitStagePlanHandle")
		}
		if gx := r21StageStaged(t, x); len(gx) != 0 {
			t.Fatalf("read-only scheduledToolService mutated index: %q", gx)
		}
	})

	t.Run("wait-alias-and-scheduled-switch-link-during-approval-wait", func(t *testing.T) {
		t.Run("wait-alias", func(t *testing.T) {
			base := t.TempDir()
			x := filepath.Join(base, "main")
			y := filepath.Join(base, "peer")
			r21StageRepo(t, x)
			r21StageRepo(t, y)
			r21WriteFile(t, filepath.Join(x, "one"), "1\n")
			r21WriteFile(t, filepath.Join(x, "peer", "two"), "local\n")
			r21WriteFile(t, filepath.Join(y, "two"), "remote\n")

			eng, err := engine.New(x, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)
			if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
				t.Fatal(err)
			}

			b := NewApprovalBroker(nil)
			req := TurnRequest{
				SessionID:      "s-wait-alias",
				Mode:           ModeAgent,
				Approval:       ApprovalReview,
				PrimaryRoot:    x,
				WorkspaceRoots: eng.WorkspaceRoots(),
			}
			done := make(chan bool, 1)
			go func() {
				_, isErr, _, _ := executeDirectTool(t.Context(), eng, b, req, "git_stage", `{"paths":["one","peer/two"]}`)
				done <- isErr
			}()

			var pending *PendingApproval
			for dl := time.Now().Add(4 * time.Second); time.Now().Before(dl); {
				if p := b.Pending("s-wait-alias"); p != nil {
					pending = p
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			if pending == nil {
				t.Fatal("expected pending approval card for wait-alias")
			}
			// Move X/peer away during approval wait so raw "peer/two" would now point to Y!
			if err := os.Rename(filepath.Join(x, "peer"), filepath.Join(x, "saved")); err != nil {
				t.Fatal(err)
			}
			if b.ResolveRequest("s-wait-alias", pending.ID, DecisionAllowOnce) {
				t.Fatalf("expected ResolveRequest to refuse wait-alias after X/peer moved")
			}
			if !<-done {
				t.Fatalf("expected executeDirectTool to fail on wait-alias")
			}
			if gx, gy := r21StageStaged(t, x), r21StageStaged(t, y); len(gx) != 0 || len(gy) != 0 {
				t.Fatalf("wait-alias mutated index: X=%q Y=%q", gx, gy)
			}
		})

		t.Run("scheduled-switch-link", func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("symlink test")
			}
			base := t.TempDir()
			x := filepath.Join(base, "main")
			r21StageRepo(t, x)
			r21WriteFile(t, filepath.Join(x, "sub1", "file"), "1\n")
			r21WriteFile(t, filepath.Join(x, "sub2", "file"), "2\n")
			link := filepath.Join(x, "link")
			if err := os.Symlink("sub1", link); err != nil {
				t.Fatal(err)
			}

			eng, err := engine.New(x, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			b := NewApprovalBroker(nil)
			svc := newWorktreeService(eng, b, TurnRequest{
				SessionID:          "sched-switch",
				Mode:               ModeAgent,
				Approval:           ApprovalReview,
				PrimaryRoot:        x,
				WorkspaceRoots:     eng.WorkspaceRoots(),
				schedulePermission: ScheduleRequireApproval,
			}, eng)
			defer svc.stop()

			done := make(chan error, 1)
			go func() {
				done <- svc.GitStage(t.Context(), []string{"link/file"}, "")
			}()

			var pending *PendingApproval
			for dl := time.Now().Add(4 * time.Second); time.Now().Before(dl); {
				if p := b.Pending("sched-switch"); p != nil {
					pending = p
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			if pending == nil {
				t.Fatal("expected pending approval card for scheduled switch-link")
			}
			if err := os.Rename(link, link+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("sub2", link); err != nil {
				t.Fatal(err)
			}
			if b.ResolveRequest("sched-switch", pending.ID, DecisionAllowOnce) {
				t.Fatalf("expected scheduled ResolveRequest to refuse switched symlink")
			}
			if err := <-done; err == nil {
				t.Fatalf("expected scheduled svc.GitStage to fail after symlink switch")
			}
			if gx := r21StageStaged(t, x); len(gx) != 0 {
				t.Fatalf("scheduled switch-link mutated index: %q", gx)
			}
		})
	})

	t.Run("positive-controls-via-direct-tools", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			root      string
			paths     []string
			prep      func(t *testing.T, x, y string)
			wantStagX []string
			wantStagY []string
		}{
			{
				name:      "multi-repo",
				paths:     []string{"one", "peer/two"},
				wantStagX: []string{"one"},
				wantStagY: []string{"two"},
			},
			{
				name:      "whole-peer",
				paths:     []string{"peer/."},
				wantStagY: []string{"other", "two"},
			},
			{
				name:  "deleted-file-and-dir",
				paths: []string{"one", "peer/dead", "peer/olddir"},
				prep: func(t *testing.T, x, y string) {
					r21WriteFile(t, filepath.Join(y, "dead"), "dead\n")
					r21WriteFile(t, filepath.Join(y, "olddir", "sub", "item.txt"), "item\n")
					r21StageGitCmd(t, y, "add", "--", "dead", "olddir")
					r21StageGitCmd(t, y, "commit", "-qm", "del-seed")
					if err := os.Remove(filepath.Join(y, "dead")); err != nil {
						t.Fatal(err)
					}
					if err := os.RemoveAll(filepath.Join(y, "olddir")); err != nil {
						t.Fatal(err)
					}
				},
				wantStagX: []string{"one"},
				wantStagY: []string{"dead", "olddir/sub/item.txt"},
			},
			{
				name:  "dangling-leaf-symlink",
				paths: []string{"dangle"},
				prep: func(t *testing.T, x, y string) {
					if runtime.GOOS == "windows" {
						t.Skip("symlink test")
					}
					if err := os.Symlink("missing", filepath.Join(x, "dangle")); err != nil {
						t.Fatal(err)
					}
				},
				wantStagX: []string{"dangle"},
			},
			{
				name:  "literal-glob-and-existing-whitespace",
				paths: []string{"*.txt", "peer/  "},
				prep: func(t *testing.T, x, y string) {
					if runtime.GOOS == "windows" {
						t.Skip("special filename test")
					}
					r21WriteFile(t, filepath.Join(x, "*.txt"), "glob\n")
					r21WriteFile(t, filepath.Join(y, "  "), "space\n")
				},
				wantStagX: []string{"*.txt"},
				wantStagY: []string{"  "},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := t.TempDir()
				x := filepath.Join(base, "main")
				y := filepath.Join(base, "peer")
				r21StageRepo(t, x)
				r21StageRepo(t, y)
				r21WriteFile(t, filepath.Join(x, "one"), "1\n")
				r21WriteFile(t, filepath.Join(y, "two"), "2\n")
				r21WriteFile(t, filepath.Join(y, "other"), "y\n")
				if tc.prep != nil {
					tc.prep(t, x, y)
				}
				eng, err := engine.New(x, "headless")
				if err != nil {
					t.Fatal(err)
				}
				defer eng.Close()
				eng.ConfigureLSPs(nil)
				if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
					t.Fatal(err)
				}
				req := TurnRequest{
					SessionID:      "s-pos-" + tc.name,
					Mode:           ModeAgent,
					Approval:       ApprovalAuto,
					PrimaryRoot:    x,
					WorkspaceRoots: eng.WorkspaceRoots(),
				}
				rawArgs, _ := json.Marshal(map[string]any{"paths": tc.paths, "root": tc.root})
				out, isErr, _, _ := executeDirectTool(t.Context(), eng, nil, req, "git_stage", string(rawArgs))
				if isErr {
					t.Fatalf("%s failed unexpectedly: %s", tc.name, out)
				}
				if gx, gy := r21StageStaged(t, x), r21StageStaged(t, y); !slices.Equal(gx, tc.wantStagX) || !slices.Equal(gy, tc.wantStagY) {
					t.Fatalf("%s staged X=%q Y=%q, want X=%q Y=%q", tc.name, gx, gy, tc.wantStagX, tc.wantStagY)
				}
			})
		}
	})
}
