package gotools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/gitidentity"
)

func runWatchGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func buildGotoolsTargets(id gitidentity.GitExecutionIdentity) []DirWatchTarget {
	idTargets := id.WatchTargets()
	var sharedVerifier func() error
	out := make([]DirWatchTarget, 0, len(idTargets))
	for _, wt := range idTargets {
		if wt.Role == gitidentity.WatchRoleSharedReftable {
			if sharedVerifier == nil {
				sharedVerifier = id.NewSharedReftableVerifier()
			}
			out = append(out, DirWatchTarget{
				GitHeadPath:  wt.Path,
				Role:         WatchRoleSharedReftable,
				VerifyShared: sharedVerifier,
			})
			continue
		}
		out = append(out, DirWatchTarget{
			RawDir:      wt.RawDir,
			CanonDir:    wt.CanonDir,
			GitHeadPath: wt.Path,
			Role:        WatchRoleCritical,
		})
	}
	return out
}

func initReftableLinkedFixture(t *testing.T) (root, wt, oidA, oidB string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "repo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", root, "init", "-q", "-b", "main", "--ref-format=reftable")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("git reftable unsupported: %v (%s)", err, string(out))
	}
	runWatchGit(t, root, "config", "user.name", "Test")
	runWatchGit(t, root, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runWatchGit(t, root, "add", ".")
	runWatchGit(t, root, "commit", "-qm", "c1")
	oidA = runWatchGit(t, root, "rev-parse", "HEAD")

	runWatchGit(t, root, "checkout", "-qb", "peer")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runWatchGit(t, root, "add", ".")
	runWatchGit(t, root, "commit", "-qm", "c2")
	oidB = runWatchGit(t, root, "rev-parse", "HEAD")
	runWatchGit(t, root, "checkout", "-q", "main")

	wt = filepath.Join(base, "linked")
	runWatchGit(t, root, "worktree", "add", "-qb", "attached", wt, oidA)
	return root, wt, oidA, oidB
}

func TestR21TieredDirWatchSharedReftable(t *testing.T) {
	t.Run("nil-verifier-fails-closed", func(t *testing.T) {
		root, wt, _, _ := initReftableLinkedFixture(t)
		_ = root
		id, err := gitidentity.CaptureExecutionIdentity(wt, gitidentity.StageExecution, true)
		if err != nil {
			t.Fatal(err)
		}
		_, err = StartDirEventWatchMulti([]DirWatchTarget{{
			GitHeadPath:  id.SharedReftablePath(),
			Role:         WatchRoleSharedReftable,
			VerifyShared: nil,
		}})
		if !errors.Is(err, ErrDirIdentityDrifted) {
			t.Fatalf("expected ErrDirIdentityDrifted for nil shared verifier, got %v", err)
		}
	})

	t.Run("unrelated-branch-rearms-and-stays-clean", func(t *testing.T) {
		root, wt, _, _ := initReftableLinkedFixture(t)
		id, err := gitidentity.CaptureExecutionIdentity(wt, gitidentity.StageExecution, true)
		if err != nil {
			t.Fatal(err)
		}
		w, err := StartDirEventWatchMulti(buildGotoolsTargets(id))
		if err != nil {
			t.Fatalf("StartDirEventWatchMulti: %v", err)
		}
		defer w.Close()

		// Create several unrelated branches in the main worktree (triggering
		// both uncompacted appends and auto-compaction).
		for i := 0; i < 5; i++ {
			runWatchGit(t, root, "branch", fmt.Sprintf("unrelated-%d", i), "HEAD")
			time.Sleep(40 * time.Millisecond)
			if err := w.WaitPending(); err != nil {
				t.Fatalf("unrelated branch %d caused drift: %v", i, err)
			}
		}
		if err := w.Drifted(); err != nil {
			t.Fatalf("unexpected Drifted error: %v", err)
		}
		if err := w.DrainCheck(); err != nil {
			t.Fatalf("unexpected DrainCheck error: %v", err)
		}
	})

	t.Run("linked-switch-and-restore-latches-critical", func(t *testing.T) {
		_, wt, _, _ := initReftableLinkedFixture(t)
		id, err := gitidentity.CaptureExecutionIdentity(wt, gitidentity.StageExecution, true)
		if err != nil {
			t.Fatal(err)
		}
		w, err := StartDirEventWatchMulti(buildGotoolsTargets(id))
		if err != nil {
			t.Fatalf("StartDirEventWatchMulti: %v", err)
		}
		defer w.Close()

		runWatchGit(t, wt, "checkout", "-q", "peer")
		runWatchGit(t, wt, "checkout", "-q", "attached")

		if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
			select {
			case evErr := <-w.Events():
				if !errors.Is(evErr, ErrDirIdentityDrifted) {
					t.Fatalf("expected ErrDirIdentityDrifted on Events, got %v", evErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for critical drift event on linked switch-and-restore")
			}
		}
		if err := w.DrainCheck(); !errors.Is(err, ErrDirIdentityDrifted) {
			t.Fatalf("expected ErrDirIdentityDrifted from DrainCheck, got %v", err)
		}
	})

	t.Run("shared-update-ref-bounce-latches-via-proof", func(t *testing.T) {
		root, wt, oidA, oidB := initReftableLinkedFixture(t)
		id, err := gitidentity.CaptureExecutionIdentity(wt, gitidentity.StageExecution, true)
		if err != nil {
			t.Fatal(err)
		}
		w, err := StartDirEventWatchMulti(buildGotoolsTargets(id))
		if err != nil {
			t.Fatalf("StartDirEventWatchMulti: %v", err)
		}
		defer w.Close()

		// Bounce refs/heads/attached from main worktree (B then back to A).
		runWatchGit(t, root, "update-ref", "refs/heads/attached", oidB)
		runWatchGit(t, root, "update-ref", "refs/heads/attached", oidA)

		if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
			select {
			case evErr := <-w.Events():
				if !errors.Is(evErr, ErrDirIdentityDrifted) {
					t.Fatalf("expected ErrDirIdentityDrifted on Events, got %v", evErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for shared reftable bounce drift event")
			}
		}
		if err := w.DrainCheck(); !errors.Is(err, ErrDirIdentityDrifted) {
			t.Fatalf("expected ErrDirIdentityDrifted from DrainCheck on bounce, got %v", err)
		}
	})

	t.Run("pending-verification-blocks-wait-until-complete", func(t *testing.T) {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			t.Skip("async kernel watcher test applies to darwin/linux")
		}
		root, wt, _, _ := initReftableLinkedFixture(t)
		id, err := gitidentity.CaptureExecutionIdentity(wt, gitidentity.StageExecution, true)
		if err != nil {
			t.Fatal(err)
		}
		realVerify := id.NewSharedReftableVerifier()
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var calls atomic.Int32

		targets := []DirWatchTarget{
			{
				RawDir:      id.RawDir(),
				CanonDir:    id.CanonDir(),
				GitHeadPath: id.CriticalHeadWatchPath(),
				Role:        WatchRoleCritical,
			},
			{
				GitHeadPath: id.SharedReftablePath(),
				Role:        WatchRoleSharedReftable,
				VerifyShared: func() error {
					if calls.Add(1) == 1 {
						select {
						case entered <- struct{}{}:
						default:
						}
						<-release
					}
					return realVerify()
				},
			},
		}
		w, err := StartDirEventWatchMulti(targets)
		if err != nil {
			t.Fatalf("StartDirEventWatchMulti: %v", err)
		}
		defer w.Close()

		runWatchGit(t, root, "branch", "unrelated-gate", "HEAD")
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("shared verifier was never invoked")
		}
		if !w.VerifyPending() {
			t.Fatal("expected VerifyPending() == true while verifier is blocked")
		}

		waitDone := make(chan error, 1)
		go func() {
			waitDone <- w.WaitPending()
		}()
		select {
		case err := <-waitDone:
			t.Fatalf("WaitPending returned prematurely before verifier finished: %v", err)
		case <-time.After(80 * time.Millisecond):
		}

		close(release)
		select {
		case err := <-waitDone:
			if err != nil {
				t.Fatalf("WaitPending returned unexpected error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("WaitPending did not unblock after verifier finished")
		}
		if err := w.DrainCheck(); err != nil {
			t.Fatalf("DrainCheck failed: %v", err)
		}
	})
}
