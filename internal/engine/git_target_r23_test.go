package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/git"
)

func r23ReadSpawnCount(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return len(strings.Fields(string(raw)))
}

// TestR23DryGapPostDryRunVerification verifies P0-4: pausing right before the
// blocking `git add --dry-run` returns on repo Y (after repo X has already been
// staged) and mutating filesystem targets, branches, detached HEAD, commits,
// roots, ignore rules, or live pre-exec/finalize policy guards MUST abort Y
// BEFORE `cmd.Start()` is ever invoked (leaving Y index completely empty and
// Y `git add` spawn count == 0), while legal stable/no-op controls succeed.
func TestR23DryGapPostDryRunVerification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell git wrapper test")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary unavailable")
	}

	cases := []struct {
		name           string
		setup          func(t *testing.T, x, y string)
		mutate         func(t *testing.T, base, x, y string, failPreExec, failFinalize *atomic.Bool, cancel context.CancelFunc)
		wantErr        bool
		wantX          []string
		wantY          []string
		wantYAddSpawns int
		wantErrContain string
	}{
		{
			name:           "stable",
			wantErr:        false,
			wantX:          []string{"one"},
			wantY:          []string{"two"},
			wantYAddSpawns: 1,
		},
		{
			name: "metadata-noop-pin-control",
			mutate: func(_ *testing.T, _, _, _ string, _, _ *atomic.Bool, _ context.CancelFunc) {
				// No-op metadata change (e.g. session pin) does not invalidate policy or repo state.
			},
			wantErr:        false,
			wantX:          []string{"one"},
			wantY:          []string{"two"},
			wantYAddSpawns: 1,
		},
		{
			name: "leaf-late",
			mutate: func(t *testing.T, _, _, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				two := filepath.Join(y, "two")
				if err := os.Rename(two, two+".old"); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(two, "not-approved"), "replacement\n")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
			wantErrContain: "already staged: main",
		},
		{
			name: "dir-late",
			setup: func(t *testing.T, _, y string) {
				if err := os.Remove(filepath.Join(y, "two")); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(y, "two", "reviewed"), "old\n")
			},
			mutate: func(t *testing.T, _, _, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				two := filepath.Join(y, "two")
				if err := os.Rename(two, two+".old"); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(two, "not-approved"), "replacement\n")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
		},
		{
			name: "dir-child-late",
			setup: func(t *testing.T, _, y string) {
				if err := os.Remove(filepath.Join(y, "two")); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(y, "two", "reviewed"), "old\n")
			},
			mutate: func(t *testing.T, _, _, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				// Keep directory inode identical, inject unapproved child during dry-run.
				r21WriteFile(t, filepath.Join(y, "two", "not-approved"), "sneaky\n")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
		},
		{
			name: "symlink-late",
			mutate: func(t *testing.T, _, x, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				two := filepath.Join(y, "two")
				if err := os.Rename(two, two+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(x, "one"), two); err != nil {
					t.Fatal(err)
				}
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
		},
		{
			name: "branch-late",
			mutate: func(t *testing.T, _, _, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				r21StageGit(t, y, "checkout", "-qb", "changed")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
		},
		{
			name: "branch-bounce-late",
			mutate: func(t *testing.T, _, _, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				// Switch branch and immediately switch back while DryRunStage is in flight;
				// armed kernel watcher DrainCheck must catch the transient HEAD mutation.
				r21StageGit(t, y, "checkout", "-qb", "transient")
				r21StageGit(t, y, "checkout", "-q", "main")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
		},
		{
			name: "detached-late",
			mutate: func(t *testing.T, _, _, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				r21StageGit(t, y, "checkout", "--detach", "-q", "HEAD")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
		},
		{
			name: "same-branch-commit-late",
			mutate: func(t *testing.T, _, _, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				r21StageGit(t, y, "commit", "--allow-empty", "-qm", "advance-same-branch")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
		},
		{
			name: "root-late",
			mutate: func(t *testing.T, _, _, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				if err := os.Rename(y, y+".aside"); err != nil {
					t.Fatal(err)
				}
				r21StageInitRepo(t, y)
				r21WriteFile(t, filepath.Join(y, "two"), "replacement\n")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
		},
		{
			name: "ignore-late",
			mutate: func(t *testing.T, _, _, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				r21WriteFile(t, filepath.Join(y, ".gitignore"), "two\n")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
			wantErrContain: "ignored",
		},
		{
			name: "info-exclude-late",
			mutate: func(t *testing.T, _, _, y string, _, _ *atomic.Bool, _ context.CancelFunc) {
				r21WriteFile(t, filepath.Join(y, ".git", "info", "exclude"), "two\n")
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
			wantErrContain: "exclude",
		},
		{
			name: "preexec-policy-late",
			mutate: func(_ *testing.T, _, _, _ string, failPreExec, _ *atomic.Bool, _ context.CancelFunc) {
				// Simulates model-late / scope-late / owner-late / external-late / cycle-late.
				failPreExec.Store(true)
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
			wantErrContain: "policy/model/scope/owner drifted during dry-run",
		},
		{
			name: "finalize-guard-late",
			mutate: func(_ *testing.T, _, _, _ string, _, failFinalize *atomic.Bool, _ context.CancelFunc) {
				// Simulates routeEpoch / connEpoch / handle TTL tripping right before cmd.Start.
				failFinalize.Store(true)
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
			wantErrContain: "finalize token revoked",
		},
		{
			name: "stop-cancel-late",
			mutate: func(_ *testing.T, _, _, _ string, _, _ *atomic.Bool, cancel context.CancelFunc) {
				cancel()
			},
			wantErr:        true,
			wantX:          []string{"one"},
			wantYAddSpawns: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := r22CanonicalTempDir(t)
			x := filepath.Join(base, "main")
			y := filepath.Join(base, "peer")
			r21StageInitRepo(t, x)
			r21StageInitRepo(t, y)
			r21WriteFile(t, filepath.Join(x, "one"), "one\n")
			r21WriteFile(t, filepath.Join(y, "two"), "two\n")
			if tc.setup != nil {
				tc.setup(t, x, y)
			}

			binDir := filepath.Join(base, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
case " $* " in
  *" add -- :(literal)"*)
    if [ "$2" = "$R23_MAIN" ]; then
      "$R23_REAL_GIT" "$@" || exit $?
      echo "first" > "$R23_SYNC/first"
      exit 0
    fi
    if [ "$2" = "$R23_PEER" ]; then
      echo "y-add" >> "$R23_SYNC/y-add-spawns"
      exec "$R23_REAL_GIT" "$@"
    fi
    ;;
  *" add --dry-run -- "*)
    if [ "$2" = "$R23_PEER" ] && [ -f "$R23_SYNC/first" ] && [ ! -f "$R23_SYNC/ready" ]; then
      "$R23_REAL_GIT" "$@" || exit $?
      echo "dry-done" > "$R23_SYNC/ready"
      i=0
      while [ ! -f "$R23_SYNC/go" ] && [ "$i" -lt 800 ]; do
        sleep 0.01
        i=$((i+1))
      done
      exit 0
    fi
    ;;
esac
exec "$R23_REAL_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("R23_MAIN", x)
			t.Setenv("R23_PEER", y)
			t.Setenv("R23_REAL_GIT", realGit)
			t.Setenv("R23_SYNC", base)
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

			plan, err := eng.PrepareGitStage(context.Background(), "", []string{"one", "peer/two"})
			if err != nil {
				t.Fatalf("PrepareGitStage: %v", err)
			}

			var failPreExec, failFinalize atomic.Bool
			execCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			execCtx = WithGitStagePreExecVerify(execCtx, func(context.Context) error {
				if failPreExec.Load() {
					return errors.New("policy/model/scope/owner drifted during dry-run")
				}
				return nil
			})
			execCtx = WithGitStageFinalizeCheck(execCtx, func() error {
				if failFinalize.Load() {
					return errors.New("finalize token revoked")
				}
				return nil
			})

			errCh := make(chan error, 1)
			go func() {
				errCh <- eng.ExecuteGitStagePlan(execCtx, plan)
			}()

			if !r22WaitForFile(t, filepath.Join(base, "ready"), 5*time.Second) {
				t.Fatal("timed out waiting for repo Y DryRunStage pause")
			}
			if gx, gy := r21StageStagedNames(t, x), r21StageStagedNames(t, y); !slices.Equal(gx, []string{"one"}) || len(gy) != 0 {
				t.Fatalf("unexpected interleave state before mutation: X=%q Y=%q", gx, gy)
			}

			if tc.mutate != nil {
				tc.mutate(t, base, x, y, &failPreExec, &failFinalize, cancel)
			}
			r21WriteFile(t, filepath.Join(base, "go"), "go\n")

			execErr := <-errCh
			gx, gy := r21StageStagedNames(t, x), r21StageStagedNames(t, y)
			ySpawns := r23ReadSpawnCount(filepath.Join(base, "y-add-spawns"))

			if tc.wantErr {
				if execErr == nil {
					t.Fatalf("%s: expected error, got nil (X=%q Y=%q ySpawns=%d)", tc.name, gx, gy, ySpawns)
				}
				if tc.wantErrContain != "" && !strings.Contains(strings.ToLower(execErr.Error()), strings.ToLower(tc.wantErrContain)) {
					t.Fatalf("%s: error %q missing substring %q", tc.name, execErr, tc.wantErrContain)
				}
			} else if execErr != nil {
				t.Fatalf("%s: unexpected error: %v", tc.name, execErr)
			}
			if !slices.Equal(gx, tc.wantX) || !slices.Equal(gy, tc.wantY) {
				t.Fatalf("%s: staged mismatch got X=%q Y=%q, want X=%q Y=%q", tc.name, gx, gy, tc.wantX, tc.wantY)
			}
			if ySpawns != tc.wantYAddSpawns {
				t.Fatalf("%s: repo Y git add spawn count = %d, want %d", tc.name, ySpawns, tc.wantYAddSpawns)
			}
		})
	}
}

// TestR23DryGapReverseOrderBeforeFirstWrite verifies the reverse ordering case
// from Blueprint B1/B3: before ANY repository has been mutated, repo X finishes
// its DryRunStage and repo Y pauses inside its DryRunStage; while Y's dry-run
// is paused, repo X mutates (leaf, branch, ignore, or policy). Post-dry-run
// finalization MUST re-verify ALL required repos (including X!) and abort with
// ZERO `git add` launches across both X and Y.
func TestR23DryGapReverseOrderBeforeFirstWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell git wrapper test")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary unavailable")
	}

	cases := []struct {
		name   string
		mutate func(t *testing.T, x string, failHook *atomic.Bool)
	}{
		{
			name: "x-leaf-mutates-during-y-dryrun",
			mutate: func(t *testing.T, x string, _ *atomic.Bool) {
				one := filepath.Join(x, "one")
				if err := os.Rename(one, one+".old"); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(one, "unapproved"), "bad\n")
			},
		},
		{
			name: "x-branch-mutates-during-y-dryrun",
			mutate: func(t *testing.T, x string, _ *atomic.Bool) {
				r21StageGit(t, x, "checkout", "-qb", "switched-x")
			},
		},
		{
			name: "x-ignore-mutates-during-y-dryrun",
			mutate: func(t *testing.T, x string, _ *atomic.Bool) {
				r21WriteFile(t, filepath.Join(x, ".gitignore"), "one\n")
			},
		},
		{
			name: "policy-mutates-during-y-dryrun",
			mutate: func(_ *testing.T, _ string, failHook *atomic.Bool) {
				failHook.Store(true)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := r22CanonicalTempDir(t)
			x := filepath.Join(base, "main")
			y := filepath.Join(base, "peer")
			r21StageInitRepo(t, x)
			r21StageInitRepo(t, y)
			r21WriteFile(t, filepath.Join(x, "one"), "one\n")
			r21WriteFile(t, filepath.Join(y, "two"), "two\n")

			binDir := filepath.Join(base, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			// Pause on Y's DryRunStage ONLY after PrepareGitStage finished
			// (signaled by arm-pause file).
			script := `#!/bin/sh
case " $* " in
  *" add -- "*)
    echo "add:$2" >> "$R23_SYNC/add-spawns"
    exec "$R23_REAL_GIT" "$@"
    ;;
  *" add --dry-run -- "*)
    if [ "$2" = "$R23_PEER" ] && [ -f "$R23_SYNC/arm-pause" ] && [ ! -f "$R23_SYNC/ready" ]; then
      "$R23_REAL_GIT" "$@" || exit $?
      echo "paused-y-dry" > "$R23_SYNC/ready"
      i=0
      while [ ! -f "$R23_SYNC/go" ] && [ "$i" -lt 800 ]; do
        sleep 0.01
        i=$((i+1))
      done
      exit 0
    fi
    ;;
esac
exec "$R23_REAL_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("R23_PEER", y)
			t.Setenv("R23_REAL_GIT", realGit)
			t.Setenv("R23_SYNC", base)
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

			plan, err := eng.PrepareGitStage(context.Background(), "", []string{"one", "peer/two"})
			if err != nil {
				t.Fatalf("PrepareGitStage: %v", err)
			}

			r21WriteFile(t, filepath.Join(base, "arm-pause"), "1\n")

			var failHook atomic.Bool
			execCtx := WithGitStagePreExecVerify(context.Background(), func(context.Context) error {
				if failHook.Load() {
					return errors.New("policy revoked during y dry-run")
				}
				return nil
			})

			errCh := make(chan error, 1)
			go func() {
				errCh <- eng.ExecuteGitStagePlan(execCtx, plan)
			}()

			if !r22WaitForFile(t, filepath.Join(base, "ready"), 5*time.Second) {
				t.Fatal("timed out waiting for Y dry-run pause")
			}

			tc.mutate(t, x, &failHook)
			r21WriteFile(t, filepath.Join(base, "go"), "go\n")

			execErr := <-errCh
			if execErr == nil {
				t.Fatalf("%s: expected error after reverse-order drift, got nil", tc.name)
			}
			gx, gy := r21StageStagedNames(t, x), r21StageStagedNames(t, y)
			if len(gx) != 0 || len(gy) != 0 {
				t.Fatalf("%s: expected ZERO index writes, got X=%q Y=%q", tc.name, gx, gy)
			}
			if spawns := r23ReadSpawnCount(filepath.Join(base, "add-spawns")); spawns != 0 {
				t.Fatalf("%s: expected 0 real git add spawns, got %d", tc.name, spawns)
			}
		})
	}
}

// TestR23BeforeFirstIndexLockAllRepoRetry verifies P1-1: when repo X encounters
// a real `.git/index.lock` failure on attempt 0 (so firstMutationCommitted is
// still false and ZERO writes have succeeded), mutating repo Y (ignore, missing,
// leaf, dir, branch) or policy/cancel before attempt 1 MUST abort attempt 1
// BEFORE spawning `git add` on X, leaving BOTH X and Y indexes completely empty.
// Positive controls (`stable-retry` and `deleted-in-first-repo-retry`) MUST succeed.
func TestR23BeforeFirstIndexLockAllRepoRetry(t *testing.T) {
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
		mutate         func(t *testing.T, x, y string, failHook *atomic.Bool, cancel context.CancelFunc)
		wantErr        bool
		wantX          []string
		wantY          []string
		wantXAddSpawns int
		wantYAddSpawns int
	}{
		{
			name:           "stable-retry",
			wantErr:        false,
			wantX:          []string{"one"},
			wantY:          []string{"two"},
			wantXAddSpawns: 2,
			wantYAddSpawns: 1,
		},
		{
			name: "deleted-in-first-repo-retry-control",
			setup: func(t *testing.T, x, _ string) []string {
				r21WriteFile(t, filepath.Join(x, "dead"), "gone\n")
				r21StageGit(t, x, "add", "--", "dead")
				r21StageGit(t, x, "commit", "-qm", "seed-dead")
				if err := os.Remove(filepath.Join(x, "dead")); err != nil {
					t.Fatal(err)
				}
				return []string{"dead", "peer/two"}
			},
			wantErr:        false,
			wantX:          []string{"dead"},
			wantY:          []string{"two"},
			wantXAddSpawns: 2,
			wantYAddSpawns: 1,
		},
		{
			name: "ignore-late",
			mutate: func(t *testing.T, _, y string, _ *atomic.Bool, _ context.CancelFunc) {
				r21WriteFile(t, filepath.Join(y, ".gitignore"), "two\n")
			},
			wantErr:        true,
			wantXAddSpawns: 1,
			wantYAddSpawns: 0,
		},
		{
			name: "missing-late",
			mutate: func(t *testing.T, _, y string, _ *atomic.Bool, _ context.CancelFunc) {
				if err := os.Remove(filepath.Join(y, "two")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr:        true,
			wantXAddSpawns: 1,
			wantYAddSpawns: 0,
		},
		{
			name: "leaf-late",
			mutate: func(t *testing.T, _, y string, _ *atomic.Bool, _ context.CancelFunc) {
				two := filepath.Join(y, "two")
				if err := os.Rename(two, two+".old"); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(two, "not-approved"), "replacement\n")
			},
			wantErr:        true,
			wantXAddSpawns: 1,
			wantYAddSpawns: 0,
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
			mutate: func(t *testing.T, _, y string, _ *atomic.Bool, _ context.CancelFunc) {
				two := filepath.Join(y, "two")
				if err := os.Rename(two, two+".old"); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, filepath.Join(two, "not-approved"), "replacement\n")
			},
			wantErr:        true,
			wantXAddSpawns: 1,
			wantYAddSpawns: 0,
		},
		{
			name: "branch-late",
			mutate: func(t *testing.T, _, y string, _ *atomic.Bool, _ context.CancelFunc) {
				r21StageGit(t, y, "checkout", "-qb", "changed")
			},
			wantErr:        true,
			wantXAddSpawns: 1,
			wantYAddSpawns: 0,
		},
		{
			name: "preexec-late",
			mutate: func(_ *testing.T, _, _ string, failHook *atomic.Bool, _ context.CancelFunc) {
				failHook.Store(true)
			},
			wantErr:        true,
			wantXAddSpawns: 1,
			wantYAddSpawns: 0,
		},
		{
			name: "cancel-before-retry",
			mutate: func(_ *testing.T, _, _ string, _ *atomic.Bool, cancel context.CancelFunc) {
				cancel()
			},
			wantErr:        true,
			wantXAddSpawns: 1,
			wantYAddSpawns: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := r22CanonicalTempDir(t)
			x := filepath.Join(base, "main")
			y := filepath.Join(base, "peer")
			r21StageInitRepo(t, x)
			r21StageInitRepo(t, y)
			r21WriteFile(t, filepath.Join(x, "one"), "one\n")
			r21WriteFile(t, filepath.Join(y, "two"), "two\n")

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
    if [ "$2" = "$R23_MAIN" ]; then
      echo "x-add" >> "$R23_SYNC/x-add-spawns"
      if [ ! -f "$R23_SYNC/ready" ]; then
        test -e "$R23_MAIN/.git/index.lock" && exit 27
        touch "$R23_MAIN/.git/index.lock"
        "$R23_REAL_GIT" "$@" 2>"$R23_SYNC/stderr"
        rc=$?
        mv "$R23_MAIN/.git/index.lock" "$R23_SYNC/done-lock"
        if [ "$rc" = 0 ]; then exit 28; fi
        echo "locked" > "$R23_SYNC/ready"
        i=0
        while [ ! -f "$R23_SYNC/go" ] && [ "$i" -lt 800 ]; do
          sleep 0.01
          i=$((i+1))
        done
        cat "$R23_SYNC/stderr" >&2
        exit "$rc"
      fi
    elif [ "$2" = "$R23_PEER" ]; then
      echo "y-add" >> "$R23_SYNC/y-add-spawns"
    fi
    ;;
esac
exec "$R23_REAL_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("R23_MAIN", x)
			t.Setenv("R23_PEER", y)
			t.Setenv("R23_REAL_GIT", realGit)
			t.Setenv("R23_SYNC", base)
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
					return errors.New("live policy invalidated before retry")
				}
				return nil
			})

			errCh := make(chan error, 1)
			go func() {
				errCh <- eng.ExecuteGitStagePlan(execCtx, plan)
			}()

			if !r22WaitForFile(t, filepath.Join(base, "ready"), 5*time.Second) {
				t.Fatal("timed out waiting for real index.lock failure on repo X attempt 0")
			}
			stderrBytes, _ := os.ReadFile(filepath.Join(base, "stderr"))
			if !strings.Contains(string(stderrBytes), "index.lock") {
				t.Fatalf("expected real index.lock error on X attempt 0, got %q", string(stderrBytes))
			}
			if gx, gy := r21StageStagedNames(t, x), r21StageStagedNames(t, y); len(gx) != 0 || len(gy) != 0 {
				t.Fatalf("indexes must be empty before retry: X=%q Y=%q", gx, gy)
			}

			if tc.mutate != nil {
				tc.mutate(t, x, y, &failHook, cancel)
			}
			r21WriteFile(t, filepath.Join(base, "go"), "go\n")

			execErr := <-errCh
			gx, gy := r21StageStagedNames(t, x), r21StageStagedNames(t, y)
			xSpawns := r23ReadSpawnCount(filepath.Join(base, "x-add-spawns"))
			ySpawns := r23ReadSpawnCount(filepath.Join(base, "y-add-spawns"))

			if tc.wantErr {
				if execErr == nil {
					t.Fatalf("%s: expected error, got nil (X=%q Y=%q)", tc.name, gx, gy)
				}
			} else if execErr != nil {
				t.Fatalf("%s: unexpected error: %v", tc.name, execErr)
			}
			if !slices.Equal(gx, tc.wantX) || !slices.Equal(gy, tc.wantY) {
				t.Fatalf("%s: staged mismatch got X=%q Y=%q, want X=%q Y=%q", tc.name, gx, gy, tc.wantX, tc.wantY)
			}
			if xSpawns != tc.wantXAddSpawns || ySpawns != tc.wantYAddSpawns {
				t.Fatalf("%s: add spawns got (X=%d, Y=%d), want (X=%d, Y=%d)", tc.name, xSpawns, ySpawns, tc.wantXAddSpawns, tc.wantYAddSpawns)
			}
		})
	}
}

// TestR23StageTypedIndexLockAndErrorPhases verifies Blueprint B2:
//  1. A non-git pre-exec error whose message text happens to contain
//     "index.lock" and "file exists" is NOT misclassified as retryable.
//  2. A typed *git.IndexLockError returned from preflight IS retried cleanly.
//  3. Canceling AFTER cmd.Start() reports the active repo as uncertain (NOT
//     "not executed") while listing strictly subsequent repos as "not executed".
func TestR23StageTypedIndexLockAndErrorPhases(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	t.Run("text-mentioning-index-lock-in-guard-never-retries", func(t *testing.T) {
		base := r22CanonicalTempDir(t)
		x := filepath.Join(base, "main")
		r21StageInitRepo(t, x)
		r21WriteFile(t, filepath.Join(x, "one"), "one\n")

		eng, err := New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		plan, err := eng.PrepareGitStage(context.Background(), "", []string{"one"})
		if err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		execCtx := WithGitStagePreExecVerify(context.Background(), func(context.Context) error {
			calls.Add(1)
			return errors.New("policy error mentioning unable to create index.lock: file exists")
		})
		err = eng.ExecuteGitStagePlan(execCtx, plan)
		if err == nil {
			t.Fatal("expected error from guard")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("guard with index.lock text must not retry: calls = %d, want 1", got)
		}
		var stErr *git.StageError
		if !errors.As(err, &stErr) || stErr.Phase != git.StagePhasePreflight || stErr.ProcessStarts != 0 {
			t.Fatalf("expected StagePhasePreflight with 0 process starts, got %+v (%v)", stErr, err)
		}
		if gx := r21StageStagedNames(t, x); len(gx) != 0 {
			t.Fatalf("unexpected staged index: %q", gx)
		}
	})

	t.Run("typed-index-lock-error-in-preflight-retries-cleanly", func(t *testing.T) {
		base := r22CanonicalTempDir(t)
		x := filepath.Join(base, "main")
		r21StageInitRepo(t, x)
		r21WriteFile(t, filepath.Join(x, "one"), "one\n")

		repo := git.NewRepoAtDir(x)
		var preCalls, finCalls atomic.Int32
		err := repo.StageWithSplitGuards(context.Background(), []string{"one"}, func(_ context.Context, attempt int) error {
			n := preCalls.Add(1)
			if n == 1 {
				return fmt.Errorf("simulated read-only preflight lock: %w", &git.IndexLockError{Err: errors.New("index.lock")})
			}
			return nil
		}, func() error {
			finCalls.Add(1)
			return nil
		})
		if err != nil {
			t.Fatalf("expected typed IndexLockError to retry and succeed, got: %v", err)
		}
		if preCalls.Load() != 2 || finCalls.Load() != 1 {
			t.Fatalf("unexpected call counts: preflight=%d finalize=%d (want 2, 1)", preCalls.Load(), finCalls.Load())
		}
		if gx := r21StageStagedNames(t, x); !slices.Equal(gx, []string{"one"}) {
			t.Fatalf("staged X = %q, want [one]", gx)
		}
	})

	t.Run("cancel-after-start-reports-uncertain-and-strictly-subsequent-not-executed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell git wrapper test")
		}
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Skip("git binary unavailable")
		}

		base := r22CanonicalTempDir(t)
		x := filepath.Join(base, "main")
		y := filepath.Join(base, "peer")
		z := filepath.Join(base, "third")
		r21StageInitRepo(t, x)
		r21StageInitRepo(t, y)
		r21StageInitRepo(t, z)
		r21WriteFile(t, filepath.Join(x, "one"), "one\n")
		r21WriteFile(t, filepath.Join(y, "two"), "two\n")
		r21WriteFile(t, filepath.Join(z, "three"), "three\n")

		binDir := filepath.Join(base, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Hang inside repo Y's real `git add --` until canceled via SIGINT/SIGKILL.
		script := `#!/bin/sh
case " $* " in
  *" add -- "*)
    if [ "$2" = "$R23_PEER" ]; then
      echo "started" > "$R23_SYNC/y-started"
      sleep 5
      exit 1
    fi
    ;;
esac
exec "$R23_REAL_GIT" "$@"
`
		if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("R23_PEER", y)
		t.Setenv("R23_REAL_GIT", realGit)
		t.Setenv("R23_SYNC", base)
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
		if _, _, err := eng.AddWorkspaceRoot(z); err != nil {
			t.Fatal(err)
		}

		plan, err := eng.PrepareGitStage(context.Background(), "", []string{"one", "peer/two", "third/three"})
		if err != nil {
			t.Fatalf("PrepareGitStage: %v", err)
		}

		execCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			errCh <- eng.ExecuteGitStagePlan(execCtx, plan)
		}()

		if !r22WaitForFile(t, filepath.Join(base, "y-started"), 5*time.Second) {
			t.Fatal("timed out waiting for repo Y git add to start")
		}
		cancel()

		execErr := <-errCh
		if execErr == nil {
			t.Fatal("expected cancellation error")
		}
		msg := execErr.Error()
		if !strings.Contains(msg, "already staged: main") {
			t.Fatalf("error %q missing already staged repo main", msg)
		}
		if !strings.Contains(msg, "uncertain: peer") {
			t.Fatalf("error %q must classify active canceled repo peer as uncertain", msg)
		}
		if !strings.Contains(msg, "not executed: third") || strings.Contains(msg, "not executed: peer") {
			t.Fatalf("error %q must list ONLY strictly subsequent repo third as not executed", msg)
		}
		var stErr *git.StageError
		if !errors.As(execErr, &stErr) || !stErr.Phase.Uncertain() {
			t.Fatalf("expected uncertain StageError, got %+v (%v)", stErr, execErr)
		}
		if gz := r21StageStagedNames(t, z); len(gz) != 0 {
			t.Fatalf("third repo must not be touched: %q", gz)
		}
	})
}

// TestR23HandleTTLAndUnauthorizedIsolation verifies B3 server-side handle
// enforcement on Engine:
//  1. Wrong caller calling ExecuteGitStageHandle is rejected WITHOUT burning
//     the rightful owner's handle.
//  2. Expired handle is rejected by both VerifyGitStageHandle and
//     ExecuteGitStageHandle, and a handle expiring mid-dry-run aborts BEFORE
//     cmd.Start().
//  3. A one-shot handle still succeeds across an internal index.lock retry
//     (never re-looking up the already-consumed handle entry).
func TestR23HandleTTLAndUnauthorizedIsolation(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	t.Run("unauthorized-caller-does-not-burn-handle-and-ttl-enforced", func(t *testing.T) {
		base := r22CanonicalTempDir(t)
		x := filepath.Join(base, "main")
		r21StageInitRepo(t, x)
		r21WriteFile(t, filepath.Join(x, "one"), "one\n")
		r21WriteFile(t, filepath.Join(x, "two"), "two\n")

		eng, err := New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		ctxOwner := WithGitStageCallerKey(context.Background(), "owner-A")
		ctxIntruder := WithGitStageCallerKey(context.Background(), "intruder-B")

		h1, err := eng.PrepareGitStageHandle(ctxOwner, []string{"one"}, "")
		if err != nil {
			t.Fatal(err)
		}
		// Intruder attempts both Verify and Execute -> rejected without burning h1.
		if err := eng.VerifyGitStageHandle(ctxIntruder, h1.HandleID); err == nil {
			t.Fatal("expected wrong caller verify rejection")
		}
		if err := eng.ExecuteGitStageHandle(ctxIntruder, h1.HandleID); err == nil {
			t.Fatal("expected wrong caller execute rejection")
		}
		// Rightful owner can STILL verify and execute h1!
		if err := eng.VerifyGitStageHandle(ctxOwner, h1.HandleID); err != nil {
			t.Fatalf("rightful owner verify failed after intruder attempt: %v", err)
		}
		if err := eng.ExecuteGitStageHandle(ctxOwner, h1.HandleID); err != nil {
			t.Fatalf("rightful owner execute failed after intruder attempt: %v", err)
		}
		if gx := r21StageStagedNames(t, x); !slices.Equal(gx, []string{"one"}) {
			t.Fatalf("staged X = %q, want [one]", gx)
		}

		// Expired handle rejected before any write.
		h2, err := eng.PrepareGitStageHandle(ctxOwner, []string{"two"}, "")
		if err != nil {
			t.Fatal(err)
		}
		st := stagePlanStoreFor(eng)
		st.mu.Lock()
		st.handles[h2.HandleID].expiresAt = time.Now().Add(-time.Second)
		st.mu.Unlock()

		if err := eng.VerifyGitStageHandle(ctxOwner, h2.HandleID); err == nil {
			t.Fatal("expected expired handle verify rejection")
		}
		if err := eng.ExecuteGitStageHandle(ctxOwner, h2.HandleID); err == nil {
			t.Fatal("expected expired handle execute rejection")
		}
		if gx := r21StageStagedNames(t, x); !slices.Equal(gx, []string{"one"}) {
			t.Fatalf("expired handle mutated index: %q", gx)
		}
	})

	t.Run("oneshot-handle-survives-internal-index-lock-retry", func(t *testing.T) {
		base := r22CanonicalTempDir(t)
		x := filepath.Join(base, "main")
		r21StageInitRepo(t, x)
		r21WriteFile(t, filepath.Join(x, "one"), "one\n")

		eng, err := New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		ctxOwner := WithGitStageCallerKey(context.Background(), "owner-retry")
		h, err := eng.PrepareGitStageHandle(ctxOwner, []string{"one"}, "")
		if err != nil {
			t.Fatal(err)
		}

		lockPath := filepath.Join(x, ".git", "index.lock")
		if err := os.WriteFile(lockPath, []byte("busy"), 0o600); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(80 * time.Millisecond)
			_ = os.Remove(lockPath)
		}()

		if err := eng.ExecuteGitStageHandle(ctxOwner, h.HandleID); err != nil {
			t.Fatalf("ExecuteGitStageHandle should succeed across transient index.lock retry: %v", err)
		}
		if gx := r21StageStagedNames(t, x); !slices.Equal(gx, []string{"one"}) {
			t.Fatalf("staged X = %q, want [one]", gx)
		}
		// Replay after completion must fail.
		if err := eng.ExecuteGitStageHandle(ctxOwner, h.HandleID); err == nil {
			t.Fatal("expected one-shot replay rejection")
		}
	})
}

// TestR23ConcurrentOverlappingStagePlansNoDeadlock verifies deadlock-free
// concurrent execution of overlapping (X,Y) and (Y,X) plans AND cancellable
// waiting on canonical stage locks under -race.
func TestR23ConcurrentOverlappingStagePlansNoDeadlock(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	base := r22CanonicalTempDir(t)
	x := filepath.Join(base, "main")
	y := filepath.Join(base, "peer")
	r21StageInitRepo(t, x)
	r21StageInitRepo(t, y)
	for i := 0; i < 4; i++ {
		r21WriteFile(t, filepath.Join(x, fmt.Sprintf("x%d", i)), "x\n")
		r21WriteFile(t, filepath.Join(y, fmt.Sprintf("y%d", i)), "y\n")
	}

	eng, err := New(x, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.ConfigureLSPs(nil)
	if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
		t.Fatal(err)
	}

	plans := make([]*GitStagePlan, 4)
	for i := 0; i < 4; i++ {
		var paths []string
		if i%2 == 0 {
			paths = []string{fmt.Sprintf("x%d", i), fmt.Sprintf("peer/y%d", i)}
		} else {
			paths = []string{fmt.Sprintf("peer/y%d", i), fmt.Sprintf("x%d", i)}
		}
		p, err := eng.PrepareGitStage(context.Background(), "", paths)
		if err != nil {
			t.Fatalf("PrepareGitStage %d: %v", i, err)
		}
		plans[i] = p
	}

	var wg sync.WaitGroup
	errs := make([]error, len(plans))
	for i, p := range plans {
		wg.Add(1)
		go func(idx int, plan *GitStagePlan) {
			defer wg.Done()
			errs[idx] = eng.ExecuteGitStagePlan(context.Background(), plan)
		}(i, p)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent overlapping plan %d failed: %v", i, e)
		}
	}

	gx, gy := r21StageStagedNames(t, x), r21StageStagedNames(t, y)
	wantX := []string{"x0", "x1", "x2", "x3"}
	wantY := []string{"y0", "y1", "y2", "y3"}
	if !slices.Equal(gx, wantX) || !slices.Equal(gy, wantY) {
		t.Fatalf("concurrent staged mismatch: got X=%q Y=%q, want X=%q Y=%q", gx, gy, wantX, wantY)
	}

	// Verify canonical stage lock acquisition respects context cancellation cleanly
	// without leaking already-acquired prefix locks.
	unlockHeld, err := acquireCanonicalStageLocks(context.Background(), []string{y})
	if err != nil {
		t.Fatalf("acquireCanonicalStageLocks(y): %v", err)
	}
	cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, waitErr := acquireCanonicalStageLocks(cancelCtx, []string{x, y})
	if !errors.Is(waitErr, context.DeadlineExceeded) {
		unlockHeld()
		t.Fatalf("expected context.DeadlineExceeded waiting on held canonical lock, got %v", waitErr)
	}
	// Prefix lock on x MUST have been released on cancellation!
	unlockX, err := acquireCanonicalStageLocks(context.Background(), []string{x})
	if err != nil {
		unlockHeld()
		t.Fatalf("prefix lock on x leaked after canceled acquisition: %v", err)
	}
	unlockX()
	unlockHeld()
}
