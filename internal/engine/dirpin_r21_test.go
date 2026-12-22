package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gode/internal/gitidentity"
	"gode/internal/gotools"
)

func runEngR21Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initEngR21Repo(t *testing.T, dir, refFormat string) (oidA, oidB string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", dir, "init", "-q", "-b", "main", "--ref-format="+refFormat)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("git init --ref-format=%s unsupported: %v (%s)", refFormat, err, string(out))
	}
	runEngR21Git(t, dir, "config", "user.name", "Test")
	runEngR21Git(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/r21eng\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app_test.go"), []byte(`package r21eng

import "testing"

func TestCommitA(t *testing.T) {}

func BenchmarkWork(b *testing.B) {
	var x int
	for i := 0; i < b.N; i++ {
		x += i * i
	}
	_ = x
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	runEngR21Git(t, dir, "add", ".")
	runEngR21Git(t, dir, "commit", "-qm", "commit-a")
	oidA = runEngR21Git(t, dir, "rev-parse", "HEAD")

	runEngR21Git(t, dir, "checkout", "-qb", "peer")
	if err := os.WriteFile(filepath.Join(dir, "app_test.go"), []byte(`package r21eng

import "testing"

func TestCommitB(t *testing.T) {}

func BenchmarkWork(b *testing.B) {
	var x int
	for i := 0; i < b.N; i++ {
		x += i * 3
	}
	_ = x
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	runEngR21Git(t, dir, "add", ".")
	runEngR21Git(t, dir, "commit", "-qm", "commit-b")
	oidB = runEngR21Git(t, dir, "rev-parse", "HEAD")
	runEngR21Git(t, dir, "checkout", "-q", "main")
	return oidA, oidB
}

func TestR21EngineReftableLinkedWorktreeBenchmark(t *testing.T) {
	for _, refFmt := range []string{"files", "reftable"} {
		for _, mode := range []string{"unrelated", "switch-restore", "update-ref-bounce"} {
			if refFmt == "files" && mode == "update-ref-bounce" {
				// On files backend, loose refs/heads/attached is separate from HEAD;
				// this subcase specifically validates the reftable shared-table proof.
				continue
			}
			t.Run(refFmt+"/"+mode, func(t *testing.T) {
				base := t.TempDir()
				root := filepath.Join(base, "repo")
				oidA, oidB := initEngR21Repo(t, root, refFmt)

				wt := filepath.Join(base, "linked")
				runEngR21Git(t, root, "worktree", "add", "-qb", "attached", wt, oidA)

				ready := filepath.Join(base, "ready")
				release := filepath.Join(base, "release")
				late := filepath.Join(base, "late")
				benchSrc := fmt.Sprintf(`package r21eng
import (
	"os"
	"testing"
	"time"
)
func BenchmarkGated(b *testing.B) {
	if err := os.WriteFile(%q, []byte("1"), 0o600); err != nil {
		b.Fatal(err)
	}
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(%q); err == nil {
			if err := os.WriteFile(%q, []byte("1"), 0o600); err != nil {
				b.Fatal(err)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	b.Fatal("timeout")
}
`, ready, release, late)
				if err := os.WriteFile(filepath.Join(wt, "gated_bench_test.go"), []byte(benchSrc), 0o644); err != nil {
					t.Fatal(err)
				}

				eng, err := New(wt, "headless")
				if err != nil {
					t.Fatal(err)
				}
				defer eng.Close()
				eng.ConfigureLSPs(nil)

				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, runErr := eng.RunBenchmarkSnapshot(ctx, gotools.BenchRunRequest{
						Package:     ".",
						Bench:       "^BenchmarkGated$",
						BenchTime:   "1x",
						Count:       1,
						ModReadonly: true,
					})
					done <- runErr
				}()

				deadline := time.Now().Add(15 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(ready); err == nil {
						break
					}
					select {
					case runErr := <-done:
						t.Fatalf("benchmark exited before ready: %v", runErr)
					default:
					}
					time.Sleep(5 * time.Millisecond)
				}
				if _, err := os.Stat(ready); err != nil {
					t.Fatal("timeout waiting for benchmark start")
				}

				switch mode {
				case "unrelated":
					runEngR21Git(t, root, "branch", "unrelated-1", "HEAD")
					runEngR21Git(t, root, "branch", "unrelated-2", "HEAD")
				case "switch-restore":
					runEngR21Git(t, wt, "checkout", "-q", "peer")
					runEngR21Git(t, wt, "checkout", "-q", "attached")
				case "update-ref-bounce":
					runEngR21Git(t, root, "update-ref", "refs/heads/attached", oidB)
					runEngR21Git(t, root, "update-ref", "refs/heads/attached", oidA)
				}

				time.Sleep(250 * time.Millisecond)
				if err := os.WriteFile(release, []byte("go"), 0o600); err != nil {
					t.Fatal(err)
				}
				runErr := <-done
				time.Sleep(80 * time.Millisecond)

				_, lateErr := os.Stat(late)
				lateWrote := lateErr == nil
				histLen := len(eng.BenchHistory())

				if mode == "unrelated" {
					if runErr != nil || !lateWrote || histLen != 1 {
						t.Fatalf("%s/%s: expected benchmark to succeed and cache (err=%v late=%v hist=%d)", refFmt, mode, runErr, lateWrote, histLen)
					}
				} else {
					if !errors.Is(runErr, gotools.ErrDirIdentityDrifted) || lateWrote || histLen != 0 {
						t.Fatalf("%s/%s: expected drift rejection with no late write and empty history (err=%v late=%v hist=%d)", refFmt, mode, runErr, lateWrote, histLen)
					}
				}
			})
		}
	}
}

func TestR21EngineDetachedOIDPinningAcrossReportsAndHistory(t *testing.T) {
	for _, refFmt := range []string{"files", "reftable"} {
		t.Run(refFmt, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "repo")
			oidA, oidB := initEngR21Repo(t, repo, refFmt)
			runEngR21Git(t, repo, "checkout", "-q", "--detach", oidA)

			eng, err := New(repo, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			// 1. Capture detached execution identity on commit A and run tests, benchmark, and profile.
			execID, err := gitidentity.CaptureExecutionIdentity(repo, gitidentity.StageExecution, false)
			if err != nil {
				t.Fatalf("CaptureExecutionIdentity: %v", err)
			}
			pinCtx := WithTestDirExecutionIdentity(ctx, execID)

			rep, err := eng.RunTests(pinCtx, gotools.TestRequest{Package: "."})
			if err != nil || rep == nil || !rep.PassedVerificationGate() {
				t.Fatalf("RunTests on detached A failed: rep=%+v err=%v", rep, err)
			}
			if eng.LastTestReport() == nil {
				t.Fatal("expected LastTestReport cached on detached A")
			}

			if _, err := eng.RunBenchmarkSnapshot(pinCtx, gotools.BenchRunRequest{
				Package:   ".",
				Bench:     "^BenchmarkWork$",
				BenchTime: "10ms",
				Count:     1,
			}); err != nil {
				t.Fatalf("RunBenchmarkSnapshot on detached A failed: %v", err)
			}
			if len(eng.BenchHistory()) != 1 {
				t.Fatalf("BenchHistory len = %d, want 1", len(eng.BenchHistory()))
			}

			if _, err := eng.RunProfile(pinCtx, gotools.ProfileRequest{
				Kind:      "cpu",
				Package:   ".",
				Bench:     "^BenchmarkWork$",
				BenchTime: "20ms",
			}); err != nil {
				t.Fatalf("RunProfile on detached A failed: %v", err)
			}
			if eng.LastProfileReport() == nil || len(eng.ProfileHistory()) != 1 {
				t.Fatalf("expected profile cached on detached A (last=%v hist=%d)", eng.LastProfileReport() != nil, len(eng.ProfileHistory()))
			}

			// 2. Switch detached A -> detached B: ALL cached reports/histories MUST invalidate,
			//    and reusing pinCtx MUST fail closed!
			runEngR21Git(t, repo, "checkout", "-q", "--detach", oidB)

			if got := eng.LastTestReport(); got != nil {
				t.Fatalf("expected LastTestReport() == nil after detached A->B, got %+v", got)
			}
			if got := eng.LastProfileReport(); got != nil {
				t.Fatalf("expected LastProfileReport() == nil after detached A->B, got %+v", got)
			}
			if hist := eng.ProfileHistory(); len(hist) != 0 {
				t.Fatalf("expected ProfileHistory() empty after detached A->B, got %d", len(hist))
			}
			if hist := eng.BenchHistory(); len(hist) != 0 {
				t.Fatalf("expected BenchHistory() empty after detached A->B, got %d", len(hist))
			}
			if eng.SetLastTestReportWithExecutionIdentity(rep, execID) {
				t.Fatal("expected SetLastTestReportWithExecutionIdentity to reject drifted detached identity")
			}
			if _, err := eng.RunGoCheck(pinCtx, "vet", ".", ""); !errors.Is(err, gotools.ErrDirIdentityDrifted) {
				t.Fatalf("expected RunGoCheck with detached A pinCtx to fail on detached B, got %v", err)
			}
			if _, err := eng.RunTests(pinCtx, gotools.TestRequest{Package: "."}); !errors.Is(err, gotools.ErrDirIdentityDrifted) {
				t.Fatalf("expected RunTests with detached A pinCtx to fail on detached B, got %v", err)
			}

			// 3. Positive control: on a named branch, advancing commits on the SAME branch
			//    preserves BenchHistory for baseline vs after-opt comparison!
			runEngR21Git(t, repo, "checkout", "-q", "main")
			if _, err := eng.RunBenchmarkSnapshot(ctx, gotools.BenchRunRequest{
				Package:   ".",
				Bench:     "^BenchmarkWork$",
				BenchTime: "10ms",
				Count:     1,
				Label:     "baseline",
			}); err != nil {
				t.Fatalf("RunBenchmarkSnapshot on main failed: %v", err)
			}
			if err := os.WriteFile(filepath.Join(repo, "note.txt"), []byte("opt\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runEngR21Git(t, repo, "add", "note.txt")
			runEngR21Git(t, repo, "commit", "-qm", "opt commit")
			if hist := eng.BenchHistory(); len(hist) != 1 {
				t.Fatalf("same-branch commit must preserve BenchHistory for comparison, got %d", len(hist))
			}
		})
	}
}
