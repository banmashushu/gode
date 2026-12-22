package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

func r21StageGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=R21Test",
		"GIT_AUTHOR_EMAIL=r21@example.invalid",
		"GIT_COMMITTER_NAME=R21Test",
		"GIT_COMMITTER_EMAIL=r21@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git -C %s %v failed: %v\n%s", dir, args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func r21StageStagedNames(t *testing.T, dir string) []string {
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

func r21StageInitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r21StageGit(t, dir, "init", "-b", "main")
	r21StageGit(t, dir, "config", "user.name", "R21Test")
	r21StageGit(t, dir, "config", "user.email", "r21@example.invalid")
	r21WriteFile(t, filepath.Join(dir, "seed.txt"), "seed\n")
	r21StageGit(t, dir, "add", "--", "seed.txt")
	r21StageGit(t, dir, "commit", "-qm", "init")
}

func r21WriteFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestR21UnifiedPathWalkerAndStaticPreflight(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	cases := []struct {
		name      string
		setup     func(t *testing.T, x, y string) (root string, paths []string)
		wantErr   bool
		wantStagX []string
		wantStagY []string
	}{
		{
			name: "not-dir",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"other/../one"}
			},
			wantErr: true,
		},
		{
			name: "not-dir-link",
			setup: func(t *testing.T, x, y string) (string, []string) {
				if runtime.GOOS == "windows" {
					t.Skip("symlink test")
				}
				if err := os.Symlink("other", filepath.Join(x, "link")); err != nil {
					t.Fatal(err)
				}
				return "", []string{"link/../one"}
			},
			wantErr: true,
		},
		{
			name: "mid-loop",
			setup: func(t *testing.T, x, y string) (string, []string) {
				if runtime.GOOS == "windows" {
					t.Skip("symlink test")
				}
				if err := os.Symlink(filepath.Join(y, "other")+"/../../main", filepath.Join(x, "link")); err != nil {
					t.Fatal(err)
				}
				return "", []string{"link/one"}
			},
			wantErr: true,
		},
		{
			name: "symlink-embeds-file-dotdot-inside-same-root",
			setup: func(t *testing.T, x, y string) (string, []string) {
				if runtime.GOOS == "windows" {
					t.Skip("symlink test")
				}
				if err := os.Symlink("other/..", filepath.Join(x, "link")); err != nil {
					t.Fatal(err)
				}
				return "", []string{"link/one"}
			},
			wantErr: true,
		},
		{
			name: "symlink-escapes-to-parent-and-returns-in-user-path",
			setup: func(t *testing.T, x, y string) (string, []string) {
				if runtime.GOOS == "windows" {
					t.Skip("symlink test")
				}
				if err := os.Symlink(filepath.Dir(x), filepath.Join(x, "parentlink")); err != nil {
					t.Fatal(err)
				}
				return "", []string{"parentlink/main/one"}
			},
			wantErr: true,
		},
		{
			name: "symlink-trailing-slash-rejected",
			setup: func(t *testing.T, x, y string) (string, []string) {
				if runtime.GOOS == "windows" {
					t.Skip("symlink test")
				}
				if err := os.MkdirAll(filepath.Join(x, "sub"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("sub", filepath.Join(x, "sublink")); err != nil {
					t.Fatal(err)
				}
				return "", []string{"sublink/"}
			},
			wantErr: true,
		},
		{
			name: "missing-prefix",
			setup: func(t *testing.T, x, y string) (string, []string) {
				if runtime.GOOS == "windows" {
					t.Skip("symlink test")
				}
				if err := os.Symlink("missing/../.", filepath.Join(x, "link")); err != nil {
					t.Fatal(err)
				}
				return "", []string{"link/one"}
			},
			wantErr: true,
		},
		{
			name: "virtual-traverse",
			setup: func(t *testing.T, x, y string) (string, []string) {
				if runtime.GOOS == "windows" {
					t.Skip("symlink test")
				}
				if err := os.Symlink(y, filepath.Join(x, "link")); err != nil {
					t.Fatal(err)
				}
				return "", []string{"one", "main/link/two"}
			},
			wantErr: true,
		},
		{
			name: "cross-missing",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"one", "peer/no-such-path"}
			},
			wantErr: true,
		},
		{
			name: "missing-first",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"peer/no-such-path", "one"}
			},
			wantErr: true,
		},
		{
			name: "blank-in-peer",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"one", "peer/  "}
			},
			wantErr: true,
		},
		{
			name: "blank-abs-missing",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"one", filepath.Join(y, "  ")}
			},
			wantErr: true,
		},
		{
			name: "second-invalid",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"one", "peer/two/child"}
			},
			wantErr: true,
		},
		{
			name: "cross-empty",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"one", ""}
			},
			wantErr: true,
		},
		{
			name: "cross-invalid",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"one", "peer/../main/other"}
			},
			wantErr: true,
		},
		{
			name: "explicit-alias",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "main", []string{"peer/two"}
			},
			wantErr: true,
		},
		{
			name: "ignored-caught-in-preflight",
			setup: func(t *testing.T, x, y string) (string, []string) {
				r21WriteFile(t, filepath.Join(y, ".gitignore"), "two\n")
				return "", []string{"one", "peer/two"}
			},
			wantErr: true,
		},
		{
			name: "good-multi-repo",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"one", "peer/two"}
			},
			wantStagX: []string{"one"},
			wantStagY: []string{"two"},
		},
		{
			name: "good-multi-repo-reversed-order",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"peer/two", "one"}
			},
			wantStagX: []string{"one"},
			wantStagY: []string{"two"},
		},
		{
			name: "abs-multi-repo",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{filepath.Join(x, "one"), filepath.Join(y, "two")}
			},
			wantStagX: []string{"one"},
			wantStagY: []string{"two"},
		},
		{
			name: "whole-peer-dot",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "", []string{"peer/."}
			},
			wantStagY: []string{"other", "two"},
		},
		{
			name: "dotted-root-peer",
			setup: func(t *testing.T, x, y string) (string, []string) {
				return "peer", []string{"./"}
			},
			wantStagY: []string{"other", "two"},
		},
		{
			name: "deleted-file",
			setup: func(t *testing.T, x, y string) (string, []string) {
				r21WriteFile(t, filepath.Join(y, "dead"), "gone\n")
				r21StageGit(t, y, "add", "--", "dead")
				r21StageGit(t, y, "commit", "-qm", "dead")
				if err := os.Remove(filepath.Join(y, "dead")); err != nil {
					t.Fatal(err)
				}
				return "", []string{"one", "peer/dead"}
			},
			wantStagX: []string{"one"},
			wantStagY: []string{"dead"},
		},
		{
			name: "deleted-dir-descendants",
			setup: func(t *testing.T, x, y string) (string, []string) {
				r21WriteFile(t, filepath.Join(y, "olddir", "nested", "a.txt"), "a\n")
				r21WriteFile(t, filepath.Join(y, "olddir", "nested", "b.txt"), "b\n")
				r21StageGit(t, y, "add", "--", "olddir")
				r21StageGit(t, y, "commit", "-qm", "olddir")
				if err := os.RemoveAll(filepath.Join(y, "olddir")); err != nil {
					t.Fatal(err)
				}
				return "", []string{"one", "peer/olddir"}
			},
			wantStagX: []string{"one"},
			wantStagY: []string{"olddir/nested/a.txt", "olddir/nested/b.txt"},
		},
		{
			name: "dangling-leaf-symlink",
			setup: func(t *testing.T, x, y string) (string, []string) {
				if runtime.GOOS == "windows" {
					t.Skip("symlink test")
				}
				if err := os.Symlink("missing", filepath.Join(x, "link")); err != nil {
					t.Fatal(err)
				}
				return "", []string{"link"}
			},
			wantStagX: []string{"link"},
		},
		{
			name: "literal-glob-filename",
			setup: func(t *testing.T, x, y string) (string, []string) {
				if runtime.GOOS == "windows" {
					t.Skip("glob char filename on Windows")
				}
				r21WriteFile(t, filepath.Join(x, "*.txt"), "literal\n")
				return "", []string{"*.txt"}
			},
			wantStagX: []string{"*.txt"},
		},
		{
			name: "existing-whitespace-file-in-peer",
			setup: func(t *testing.T, x, y string) (string, []string) {
				if runtime.GOOS == "windows" {
					t.Skip("whitespace filename on Windows")
				}
				r21WriteFile(t, filepath.Join(y, "  "), "spaces\n")
				return "", []string{"one", "peer/  "}
			},
			wantStagX: []string{"one"},
			wantStagY: []string{"  "},
		},
		{
			name: "nested-real-dir-same-name-as-sibling-root",
			setup: func(t *testing.T, x, y string) (string, []string) {
				r21WriteFile(t, filepath.Join(x, "peer", "two"), "local\n")
				return "main", []string{"peer/two"}
			},
			wantStagX: []string{"peer/two"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			x := filepath.Join(base, "main")
			y := filepath.Join(base, "peer")
			r21StageInitRepo(t, x)
			r21StageInitRepo(t, y)
			r21WriteFile(t, filepath.Join(x, "one"), "one\n")
			r21WriteFile(t, filepath.Join(x, "other"), "x\n")
			r21WriteFile(t, filepath.Join(y, "two"), "two\n")
			r21WriteFile(t, filepath.Join(y, "other"), "y\n")

			rootSel, paths := tc.setup(t, x, y)

			eng, err := New(x, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)
			if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
				t.Fatal(err)
			}

			err = eng.GitStage(context.Background(), paths, rootSel)
			gotX := r21StageStagedNames(t, x)
			gotY := r21StageStagedNames(t, y)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (X=%q Y=%q)", gotX, gotY)
				}
				if len(gotX) != 0 || len(gotY) != 0 {
					t.Fatalf("rejected GitStage mutated index: X=%q Y=%q", gotX, gotY)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(gotX, tc.wantStagX) || !slices.Equal(gotY, tc.wantStagY) {
				t.Fatalf("staged X=%q Y=%q, want X=%q Y=%q", gotX, gotY, tc.wantStagX, tc.wantStagY)
			}
		})
	}
}

func TestR21GitStagePlanDriftAndHandles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	t.Run("switch-link-invalidates-plan", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test")
		}
		base := t.TempDir()
		x := filepath.Join(base, "main")
		r21StageInitRepo(t, x)
		r21WriteFile(t, filepath.Join(x, "sub1", "file"), "1\n")
		r21WriteFile(t, filepath.Join(x, "sub2", "file"), "2\n")
		link := filepath.Join(x, "link")
		if err := os.Symlink("sub1", link); err != nil {
			t.Fatal(err)
		}

		eng, err := New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		plan, err := eng.PrepareGitStage(context.Background(), "", []string{"link/file"})
		if err != nil {
			t.Fatalf("PrepareGitStage: %v", err)
		}
		if plan.PlanID() == "" || plan.Fingerprint() == "" {
			t.Fatalf("expected sealed plan ID and fingerprint")
		}
		if _, _, _, _, ok := plan.SingleRepoLiteralFiles(); ok {
			t.Fatalf("symlink-traversed plan must not be eligible for reusable CommandGrant")
		}
		if err := plan.Verify(context.Background()); err != nil {
			t.Fatalf("plan.Verify before switch: %v", err)
		}

		// Flip link from sub1 -> sub2.
		if err := os.Rename(link, link+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("sub2", link); err != nil {
			t.Fatal(err)
		}
		if err := plan.Verify(context.Background()); err == nil {
			t.Fatalf("expected plan.Verify to fail after symlink switch")
		}
		if err := eng.ExecuteGitStagePlan(context.Background(), plan); err == nil {
			t.Fatalf("expected ExecuteGitStagePlan to refuse after symlink switch")
		}
		if got := r21StageStagedNames(t, x); len(got) != 0 {
			t.Fatalf("index mutated after symlink switch: %q", got)
		}
	})

	t.Run("wait-root-and-detached-oid-drift", func(t *testing.T) {
		base := t.TempDir()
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

		plan, err := eng.PrepareGitStage(context.Background(), "", []string{"one", "peer/two"})
		if err != nil {
			t.Fatalf("PrepareGitStage: %v", err)
		}
		summary := plan.ApprovalSummary()
		if !strings.Contains(summary, "main: one") || !strings.Contains(summary, "peer: two") {
			t.Fatalf("expected multi-repo ApprovalSummary, got %q", summary)
		}

		// Replace repo Y in place with a fresh repo at the exact same path.
		if err := os.Rename(y, y+".old"); err != nil {
			t.Fatal(err)
		}
		r21StageInitRepo(t, y)
		r21WriteFile(t, filepath.Join(y, "two"), "replacement\n")

		if err := eng.ExecuteGitStagePlan(context.Background(), plan); err == nil {
			t.Fatalf("expected ExecuteGitStagePlan to fail after Y replacement")
		}
		if gx, gy := r21StageStagedNames(t, x), r21StageStagedNames(t, y); len(gx) != 0 || len(gy) != 0 {
			t.Fatalf("indexes mutated after Y replacement: X=%q Y=%q", gx, gy)
		}

		// Also verify detached HEAD OID drift invalidates a plan.
		r21WriteFile(t, filepath.Join(x, "c2.txt"), "c2\n")
		r21StageGit(t, x, "add", "--", "c2.txt")
		r21StageGit(t, x, "commit", "-qm", "c2")
		c1 := r21StageGit(t, x, "rev-parse", "HEAD~1")
		c2 := r21StageGit(t, x, "rev-parse", "HEAD")
		r21StageGit(t, x, "checkout", "--detach", c1)
		r21WriteFile(t, filepath.Join(x, "one"), "detached-mod\n")

		detPlan, err := eng.PrepareGitStage(context.Background(), "main", []string{"one"})
		if err != nil {
			t.Fatalf("PrepareGitStage(detached): %v", err)
		}
		r21StageGit(t, x, "checkout", "--detach", c2)
		if err := eng.ExecuteGitStagePlan(context.Background(), detPlan); err == nil {
			t.Fatalf("expected detached HEAD OID switch to invalidate plan")
		}
		if gx := r21StageStagedNames(t, x); len(gx) != 0 {
			t.Fatalf("detached HEAD drift mutated index: %q", gx)
		}
	})

	t.Run("server-owned-handle-oneshot-and-caller-bound", func(t *testing.T) {
		base := t.TempDir()
		x := filepath.Join(base, "main")
		r21StageInitRepo(t, x)
		r21WriteFile(t, filepath.Join(x, "one"), "1\n")

		eng, err := New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		ctxA := WithGitStageCallerKey(context.Background(), "caller-A")
		ctxB := WithGitStageCallerKey(context.Background(), "caller-B")

		h, err := eng.PrepareGitStageHandle(ctxA, []string{"one"}, "")
		if err != nil {
			t.Fatalf("PrepareGitStageHandle: %v", err)
		}
		// Forged handle rejected.
		if err := eng.ExecuteGitStageHandle(ctxA, "gsph-forged"); err == nil {
			t.Fatalf("expected forged handle rejection")
		}
		// Wrong caller rejected.
		if err := eng.VerifyGitStageHandle(ctxB, h.HandleID); err == nil {
			t.Fatalf("expected wrong caller VerifyGitStageHandle rejection")
		}
		if err := eng.ExecuteGitStageHandle(ctxB, h.HandleID); err == nil {
			t.Fatalf("expected wrong caller ExecuteGitStageHandle rejection")
		}
		// Valid caller executes once.
		if err := eng.ExecuteGitStageHandle(ctxA, h.HandleID); err != nil {
			t.Fatalf("ExecuteGitStageHandle(ctxA): %v", err)
		}
		// Second execution of one-shot handle MUST fail.
		if err := eng.ExecuteGitStageHandle(ctxA, h.HandleID); err == nil {
			t.Fatalf("expected one-shot handle replay rejection")
		}
		if gx := r21StageStagedNames(t, x); !slices.Equal(gx, []string{"one"}) {
			t.Fatalf("staged X = %q, want [one]", gx)
		}
	})

	t.Run("concurrent-swapped-repo-order-deadlock-free", func(t *testing.T) {
		base := t.TempDir()
		x := filepath.Join(base, "main")
		y := filepath.Join(base, "peer")
		r21StageInitRepo(t, x)
		r21StageInitRepo(t, y)
		r21WriteFile(t, filepath.Join(x, "one"), "1\n")
		r21WriteFile(t, filepath.Join(x, "two"), "2\n")
		r21WriteFile(t, filepath.Join(y, "a"), "a\n")
		r21WriteFile(t, filepath.Join(y, "b"), "b\n")

		eng, err := New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)
		if _, _, err := eng.AddWorkspaceRoot(y); err != nil {
			t.Fatal(err)
		}

		p1, err := eng.PrepareGitStage(context.Background(), "", []string{"one", "peer/a"})
		if err != nil {
			t.Fatal(err)
		}
		p2, err := eng.PrepareGitStage(context.Background(), "", []string{"peer/b", "two"})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() { defer wg.Done(); errs[0] = eng.ExecuteGitStagePlan(context.Background(), p1) }()
		go func() { defer wg.Done(); errs[1] = eng.ExecuteGitStagePlan(context.Background(), p2) }()
		wg.Wait()
		for i, e := range errs {
			if e != nil {
				t.Fatalf("concurrent plan %d failed: %v", i, e)
			}
		}
		gx, gy := r21StageStagedNames(t, x), r21StageStagedNames(t, y)
		if !slices.Equal(gx, []string{"one", "two"}) || !slices.Equal(gy, []string{"a", "b"}) {
			t.Fatalf("concurrent stage result X=%q Y=%q", gx, gy)
		}
	})

	t.Run("corrupted-git-index-error-propagates", func(t *testing.T) {
		base := t.TempDir()
		x := filepath.Join(base, "main")
		r21StageInitRepo(t, x)
		// Corrupt .git/index with invalid header bytes so git ls-files returns an error.
		if err := os.WriteFile(filepath.Join(x, ".git", "index"), []byte("NOT_A_GIT_INDEX"), 0o644); err != nil {
			t.Fatal(err)
		}
		eng, err := New(x, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		_, err = eng.PrepareGitStage(context.Background(), "", []string{"missing-file"})
		if err == nil {
			t.Fatalf("expected error on corrupted Git index")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "index") {
			t.Fatalf("expected propagated Git index error, got: %v", err)
		}
	})
}
