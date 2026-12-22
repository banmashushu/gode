package engine

import (
	"context"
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
)

func r22CanonicalTempDir(t *testing.T) string {
	t.Helper()
	raw := t.TempDir()
	if real, err := filepath.EvalSymlinks(raw); err == nil && real != "" {
		return real
	}
	return raw
}

func r22WaitForFile(t *testing.T, path string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func TestR22GitStagePreflightIgnoreDriftZeroMutation(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	cases := []struct {
		name       string
		paths      []string
		mutate     func(t *testing.T, x, y string)
		errContain string
	}{
		{
			name:  "ignore-after-second-repo",
			paths: []string{"one", "peer/two"},
			mutate: func(t *testing.T, _, y string) {
				r21WriteFile(t, filepath.Join(y, ".gitignore"), "two\n")
			},
			errContain: "ignored",
		},
		{
			name:  "ignore-after-first-repo",
			paths: []string{"peer/two", "one"},
			mutate: func(t *testing.T, _, y string) {
				r21WriteFile(t, filepath.Join(y, ".gitignore"), "two\n")
			},
			errContain: "ignored",
		},
		{
			name:  "ignore-info-exclude-after-prepare",
			paths: []string{"one", "peer/two"},
			mutate: func(t *testing.T, _, y string) {
				r21WriteFile(t, filepath.Join(y, ".git", "info", "exclude"), "two\n")
			},
			errContain: "ignored",
		},
		{
			name:  "same-branch-commit-requires-reapproval",
			paths: []string{"one", "peer/two"},
			mutate: func(t *testing.T, _, y string) {
				r21StageGit(t, y, "commit", "--allow-empty", "-qm", "advance-head")
			},
			errContain: "re-approval required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := r22CanonicalTempDir(t)
			x := filepath.Join(base, "main")
			y := filepath.Join(base, "peer")
			r21StageInitRepo(t, x)
			r21StageInitRepo(t, y)
			r21WriteFile(t, filepath.Join(x, "one"), "1\n")
			r21WriteFile(t, filepath.Join(y, "two"), "2\n")

			eng, err := New(x, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)
			if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
				t.Fatal(err)
			}

			ctx := WithGitStageCallerKey(context.Background(), "r22-owner")
			plan, err := eng.PrepareGitStage(ctx, "", tc.paths)
			if err != nil {
				t.Fatalf("PrepareGitStage: %v", err)
			}
			handle, err := eng.PrepareGitStageHandle(ctx, tc.paths, "")
			if err != nil {
				t.Fatalf("PrepareGitStageHandle: %v", err)
			}

			tc.mutate(t, x, y)

			verPlanErr := plan.Verify(ctx)
			if verPlanErr == nil {
				t.Fatalf("expected plan.Verify to fail after %s", tc.name)
			}
			if tc.errContain != "" && !strings.Contains(strings.ToLower(verPlanErr.Error()), strings.ToLower(tc.errContain)) {
				t.Fatalf("plan.Verify error %q does not contain %q", verPlanErr, tc.errContain)
			}

			if err := eng.VerifyGitStageHandle(ctx, handle.HandleID); err == nil {
				t.Fatalf("expected VerifyGitStageHandle to fail after %s", tc.name)
			}
			if err := eng.ExecuteGitStagePlan(ctx, plan); err == nil {
				t.Fatalf("expected ExecuteGitStagePlan to fail after %s", tc.name)
			}
			if err := eng.ExecuteGitStageHandle(ctx, handle.HandleID); err == nil {
				t.Fatalf("expected ExecuteGitStageHandle to fail after %s", tc.name)
			}

			gx, gy := r21StageStagedNames(t, x), r21StageStagedNames(t, y)
			if len(gx) != 0 || len(gy) != 0 {
				t.Fatalf("expected ZERO index mutations on preflight failure, got X=%q Y=%q", gx, gy)
			}
		})
	}
}

func TestR22GitStageMultiRepoLateDriftBetweenRepos(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell git wrapper test")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary unavailable")
	}

	cases := []struct {
		name           string
		setup          func(t *testing.T, x, y string) []string
		mutate         func(t *testing.T, base, x, y string, eng *Engine, failHook *atomic.Bool, cancel context.CancelFunc)
		wantErr        bool
		wantX          []string
		wantY          []string
		wantErrContain string
	}{
		{
			name:    "stable",
			wantErr: false,
			wantX:   []string{"one"},
			wantY:   []string{"two"},
		},
		{
			name: "deleted-in-first-repo-positive-control",
			setup: func(t *testing.T, x, y string) []string {
				r21WriteFile(t, filepath.Join(x, "dead"), "gone\n")
				r21StageGit(t, x, "add", "--", "dead")
				r21StageGit(t, x, "commit", "-qm", "add-dead")
				if err := os.Remove(filepath.Join(x, "dead")); err != nil {
					t.Fatal(err)
				}
				return []string{"dead", "peer/two"}
			},
			wantErr: false,
			wantX:   []string{"dead"},
			wantY:   []string{"two"},
		},
		{
			name: "leaf-late",
			mutate: func(t *testing.T, _, _, y string, _ *Engine, _ *atomic.Bool, _ context.CancelFunc) {
				two := filepath.Join(y, "two")
				if err := os.Rename(two, two+".old"); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(two, "not-approved"), "injected\n")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantErrContain: "already staged: main",
		},
		{
			name: "dir-late",
			setup: func(t *testing.T, _, y string) []string {
				if err := os.Remove(filepath.Join(y, "two")); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(y, "two", "reviewed"), "old\n")
				return []string{"one", "peer/two"}
			},
			mutate: func(t *testing.T, _, _, y string, _ *Engine, _ *atomic.Bool, _ context.CancelFunc) {
				two := filepath.Join(y, "two")
				if err := os.Rename(two, two+".old"); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(two, "not-approved"), "injected\n")
			},
			wantErr: true,
			wantX:   []string{"one"},
		},
		{
			name: "symlink-late",
			mutate: func(t *testing.T, _, x, y string, _ *Engine, _ *atomic.Bool, _ context.CancelFunc) {
				two := filepath.Join(y, "two")
				if err := os.Rename(two, two+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(x, "one"), two); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
			wantX:   []string{"one"},
		},
		{
			name: "branch-late",
			mutate: func(t *testing.T, _, _, y string, _ *Engine, _ *atomic.Bool, _ context.CancelFunc) {
				r21StageGit(t, y, "checkout", "-qb", "changed")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantErrContain: "re-approval required",
		},
		{
			name: "ignore-late",
			mutate: func(t *testing.T, _, _, y string, _ *Engine, _ *atomic.Bool, _ context.CancelFunc) {
				r21WriteFile(t, filepath.Join(y, ".gitignore"), "two\n")
			},
			wantErr: true,
			wantX:   []string{"one"},
		},
		{
			name: "root-table-late",
			mutate: func(t *testing.T, base, _, _ string, eng *Engine, _ *atomic.Bool, _ context.CancelFunc) {
				z := filepath.Join(base, "third")
				r21StageInitRepo(t, z)
				if _, _, err := eng.AddWorkspaceRoot(z); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
			wantX:   []string{"one"},
		},
		{
			name: "preexec-hook-late",
			mutate: func(t *testing.T, _, _, _ string, _ *Engine, failHook *atomic.Bool, _ context.CancelFunc) {
				failHook.Store(true)
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantErrContain: "live route/policy drifted",
		},
		{
			name: "cancel-late",
			mutate: func(t *testing.T, _, _, _ string, _ *Engine, _ *atomic.Bool, cancel context.CancelFunc) {
				cancel()
			},
			wantErr: true,
			wantX:   []string{"one"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := r22CanonicalTempDir(t)
			x := filepath.Join(base, "main")
			y := filepath.Join(base, "peer")
			r21StageInitRepo(t, x)
			r21StageInitRepo(t, y)
			r21WriteFile(t, filepath.Join(x, "one"), "1\n")
			r21WriteFile(t, filepath.Join(y, "two"), "2\n")

			paths := []string{"one", "peer/two"}
			if tc.setup != nil {
				paths = tc.setup(t, x, y)
			}

			binDir := filepath.Join(base, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
case " $* " in
  *" add -- "*)
    if [ "$2" = "$R22_WAIT_REPO" ] && [ ! -f "$R22_SYNC/ready" ]; then
      "$R22_REAL_GIT" "$@" || exit $?
      echo "staged" > "$R22_SYNC/ready"
      i=0
      while [ ! -f "$R22_SYNC/go" ] && [ "$i" -lt 800 ]; do
        sleep 0.01
        i=$((i+1))
      done
      exit 0
    fi
    ;;
esac
exec "$R22_REAL_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("R22_WAIT_REPO", x)
			t.Setenv("R22_REAL_GIT", realGit)
			t.Setenv("R22_SYNC", base)
			t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

			eng, err := New(x, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)
			if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
				t.Fatal(err)
			}

			plan, err := eng.PrepareGitStage(context.Background(), "", paths)
			if err != nil {
				t.Fatalf("PrepareGitStage: %v", err)
			}

			var failHook atomic.Bool
			execCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			execCtx = WithGitStagePreExecVerify(execCtx, func(context.Context) error {
				if failHook.Load() {
					return errors.New("live route/policy drifted")
				}
				return nil
			})

			errCh := make(chan error, 1)
			go func() {
				errCh <- eng.ExecuteGitStagePlan(execCtx, plan)
			}()

			if !r22WaitForFile(t, filepath.Join(base, "ready"), 5*time.Second) {
				t.Fatal("timed out waiting for repo X staging pause")
			}
			// Verify repo X staged while repo Y has NOT been touched yet.
			if gy := r21StageStagedNames(t, y); len(gy) != 0 {
				t.Fatalf("repo Y unexpectedly staged before release: %q", gy)
			}

			if tc.mutate != nil {
				tc.mutate(t, base, x, y, eng, &failHook, cancel)
			}
			r21WriteFile(t, filepath.Join(base, "go"), "go\n")

			execErr := <-errCh
			gx, gy := r21StageStagedNames(t, x), r21StageStagedNames(t, y)
			if tc.wantErr {
				if execErr == nil {
					t.Fatalf("expected error for %s, got nil (X=%q Y=%q)", tc.name, gx, gy)
				}
				if tc.wantErrContain != "" && !strings.Contains(execErr.Error(), tc.wantErrContain) {
					t.Fatalf("error %q missing expected substring %q", execErr, tc.wantErrContain)
				}
			} else if execErr != nil {
				t.Fatalf("unexpected error for %s: %v", tc.name, execErr)
			}
			if !slices.Equal(gx, tc.wantX) || !slices.Equal(gy, tc.wantY) {
				t.Fatalf("%s staged mismatch: got X=%q Y=%q, want X=%q Y=%q", tc.name, gx, gy, tc.wantX, tc.wantY)
			}
		})
	}
}

func TestR22GitStageIndexLockRetryGuard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell git wrapper test")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary unavailable")
	}

	cases := []struct {
		name           string
		mutate         func(t *testing.T, y string, failHook *atomic.Bool, cancel context.CancelFunc)
		wantErr        bool
		wantAddSpawns  int
		wantY          []string
		wantErrContain string
	}{
		{
			name:          "stable-retry",
			wantErr:       false,
			wantAddSpawns: 2,
			wantY:         []string{"two"},
		},
		{
			name: "branch-late",
			mutate: func(t *testing.T, y string, _ *atomic.Bool, _ context.CancelFunc) {
				r21StageGit(t, y, "checkout", "-qb", "changed")
			},
			wantErr:        true,
			wantAddSpawns:  1,
			wantErrContain: "re-approval required",
		},
		{
			name: "leaf-late",
			mutate: func(t *testing.T, y string, _ *atomic.Bool, _ context.CancelFunc) {
				two := filepath.Join(y, "two")
				if err := os.Rename(two, two+".old"); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(two, "not-approved"), "injected\n")
			},
			wantErr:       true,
			wantAddSpawns: 1,
		},
		{
			name: "symlink-late",
			mutate: func(t *testing.T, y string, _ *atomic.Bool, _ context.CancelFunc) {
				two := filepath.Join(y, "two")
				if err := os.Rename(two, two+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("seed.txt", two); err != nil {
					t.Fatal(err)
				}
			},
			wantErr:       true,
			wantAddSpawns: 1,
		},
		{
			name: "ignore-late",
			mutate: func(t *testing.T, y string, _ *atomic.Bool, _ context.CancelFunc) {
				r21WriteFile(t, filepath.Join(y, ".gitignore"), "two\n")
			},
			wantErr:        true,
			wantAddSpawns:  1,
			wantErrContain: "ignored",
		},
		{
			name: "preexec-hook-late",
			mutate: func(t *testing.T, _ string, failHook *atomic.Bool, _ context.CancelFunc) {
				failHook.Store(true)
			},
			wantErr:        true,
			wantAddSpawns:  1,
			wantErrContain: "policy drifted before retry",
		},
		{
			name: "cancel-late",
			mutate: func(t *testing.T, _ string, _ *atomic.Bool, cancel context.CancelFunc) {
				cancel()
			},
			wantErr:       true,
			wantAddSpawns: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := r22CanonicalTempDir(t)
			y := filepath.Join(base, "peer")
			r21StageInitRepo(t, y)
			r21WriteFile(t, filepath.Join(y, "two"), "2\n")

			binDir := filepath.Join(base, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
case " $* " in
  *" add -- "*)
    if [ "$2" = "$R22_LOCK_REPO" ]; then
      echo "add" >> "$R22_SYNC/add-spawns"
      if [ ! -f "$R22_SYNC/ready" ]; then
        test -e "$R22_LOCK_REPO/.git/index.lock" && exit 27
        touch "$R22_LOCK_REPO/.git/index.lock"
        "$R22_REAL_GIT" "$@" 2>"$R22_SYNC/stderr"
        rc=$?
        mv "$R22_LOCK_REPO/.git/index.lock" "$R22_SYNC/done-lock"
        if [ "$rc" = 0 ]; then exit 28; fi
        echo "locked" > "$R22_SYNC/ready"
        i=0
        while [ ! -f "$R22_SYNC/go" ] && [ "$i" -lt 800 ]; do
          sleep 0.01
          i=$((i+1))
        done
        cat "$R22_SYNC/stderr" >&2
        exit "$rc"
      fi
    fi
    ;;
esac
exec "$R22_REAL_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("R22_LOCK_REPO", y)
			t.Setenv("R22_REAL_GIT", realGit)
			t.Setenv("R22_SYNC", base)
			t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

			eng, err := New(y, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			plan, err := eng.PrepareGitStage(context.Background(), "", []string{"two"})
			if err != nil {
				t.Fatalf("PrepareGitStage: %v", err)
			}

			var failHook atomic.Bool
			execCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			execCtx = WithGitStagePreExecVerify(execCtx, func(context.Context) error {
				if failHook.Load() {
					return errors.New("policy drifted before retry")
				}
				return nil
			})

			errCh := make(chan error, 1)
			go func() {
				errCh <- eng.ExecuteGitStagePlan(execCtx, plan)
			}()

			if !r22WaitForFile(t, filepath.Join(base, "ready"), 5*time.Second) {
				t.Fatal("timed out waiting for real index.lock contention on attempt 0")
			}
			stderrRaw, _ := os.ReadFile(filepath.Join(base, "stderr"))
			if !strings.Contains(string(stderrRaw), "index.lock") {
				t.Fatalf("expected real git index.lock error, got %q", string(stderrRaw))
			}

			if tc.mutate != nil {
				tc.mutate(t, y, &failHook, cancel)
			}
			r21WriteFile(t, filepath.Join(base, "go"), "go\n")

			execErr := <-errCh
			gy := r21StageStagedNames(t, y)
			spawnsRaw, _ := os.ReadFile(filepath.Join(base, "add-spawns"))
			spawnCount := len(strings.Fields(string(spawnsRaw)))

			if tc.wantErr {
				if execErr == nil {
					t.Fatalf("expected error for %s, got nil (Y=%q, spawns=%d)", tc.name, gy, spawnCount)
				}
				if tc.wantErrContain != "" && !strings.Contains(strings.ToLower(execErr.Error()), strings.ToLower(tc.wantErrContain)) {
					t.Fatalf("error %q missing expected substring %q", execErr, tc.wantErrContain)
				}
			} else if execErr != nil {
				t.Fatalf("unexpected error for %s: %v", tc.name, execErr)
			}
			if spawnCount != tc.wantAddSpawns {
				t.Fatalf("%s git add spawn count = %d, want %d", tc.name, spawnCount, tc.wantAddSpawns)
			}
			if !slices.Equal(gy, tc.wantY) {
				t.Fatalf("%s staged Y=%q, want %q", tc.name, gy, tc.wantY)
			}
		})
	}
}

func TestR22GitStagePreexistingTransientIndexLock(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	for _, drift := range []bool{false, true} {
		name := "stable-clears"
		if drift {
			name = "drifts-while-locked"
		}
		t.Run(name, func(t *testing.T) {
			base := r22CanonicalTempDir(t)
			y := filepath.Join(base, "peer")
			r21StageInitRepo(t, y)
			two := filepath.Join(y, "two")
			r21WriteFile(t, two, "2\n")

			eng, err := New(y, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			plan, err := eng.PrepareGitStage(context.Background(), "", []string{"two"})
			if err != nil {
				t.Fatalf("PrepareGitStage: %v", err)
			}

			// Create a real .git/index.lock BEFORE ExecuteGitStagePlan begins.
			lockPath := filepath.Join(y, ".git", "index.lock")
			if err := os.WriteFile(lockPath, []byte("external-writer"), 0o600); err != nil {
				t.Fatal(err)
			}
			go func() {
				time.Sleep(80 * time.Millisecond)
				if drift {
					_ = os.Rename(two, two+".old")
					_ = os.MkdirAll(two, 0o755)
					_ = os.WriteFile(filepath.Join(two, "not-approved"), []byte("bad\n"), 0o644)
				}
				_ = os.Remove(lockPath)
			}()

			execErr := eng.ExecuteGitStagePlan(context.Background(), plan)
			gy := r21StageStagedNames(t, y)
			if drift {
				if execErr == nil {
					t.Fatalf("expected error after drift during preexisting index.lock wait, got nil (Y=%q)", gy)
				}
				if len(gy) != 0 {
					t.Fatalf("drifted plan mutated index: Y=%q", gy)
				}
			} else {
				if execErr != nil {
					t.Fatalf("expected transient preexisting index.lock to recover cleanly, got: %v", execErr)
				}
				if !slices.Equal(gy, []string{"two"}) {
					t.Fatalf("staged Y=%q, want [two]", gy)
				}
			}
		})
	}
}

func TestR22WithGitStagePreExecVerifyChainsHooks(t *testing.T) {
	var order []string
	ctx := WithGitStagePreExecVerify(context.Background(), func(context.Context) error {
		order = append(order, "outer")
		return nil
	})
	ctx = WithGitStagePreExecVerify(ctx, func(context.Context) error {
		order = append(order, "inner")
		return nil
	})
	fn := gitStagePreExecVerifyFromContext(ctx)
	if fn == nil {
		t.Fatal("expected chained pre-exec verifier")
	}
	if err := fn(ctx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(order, []string{"outer", "inner"}) {
		t.Fatalf("execution order = %q, want [outer inner]", order)
	}

	outerErr := errors.New("outer failed")
	ctxFail := WithGitStagePreExecVerify(context.Background(), func(context.Context) error {
		return outerErr
	})
	innerCalled := false
	ctxFail = WithGitStagePreExecVerify(ctxFail, func(context.Context) error {
		innerCalled = true
		return nil
	})
	if err := gitStagePreExecVerifyFromContext(ctxFail)(ctxFail); !errors.Is(err, outerErr) {
		t.Fatalf("expected outerErr, got %v", err)
	}
	if innerCalled {
		t.Fatal("inner hook should not run after outer hook fails")
	}
}
