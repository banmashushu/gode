package workflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/ai"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gotools"
)

func writeModuleFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
}

func TestRunChecksDetectsCompileErrorAndTestMainFailureInTwoPackageRepo(t *testing.T) {
	t.Run("one passes one compile error", func(t *testing.T) {
		dir := t.TempDir()
		writeModuleFiles(t, dir, map[string]string{
			"go.mod": "module example.com/wfcompile\n\ngo 1.22\n",
			"pkga/a_test.go": `package pkga

import "testing"

func TestPassA(t *testing.T) {}
`,
			"pkgb/b.go": `package pkgb

func Broken( {
`,
			"pkgb/b_test.go": `package pkgb

import "testing"

func TestB(t *testing.T) {}
`,
		})

		res, err := RunChecks(context.Background(), nil, CheckRequest{
			RunVet:      false,
			RunTests:    true,
			Package:     "./...",
			WorktreeDir: dir,
		})
		if err != nil {
			t.Fatalf("RunChecks returned unexpected error: %v", err)
		}
		if res.OK {
			t.Fatalf("expected res.OK == false when pkgb fails to compile, got %+v", res)
		}
		if res.TestReport == nil || !res.TestReport.HasFailure() {
			t.Fatalf("expected TestReport.HasFailure() == true, got %+v", res.TestReport)
		}
		if res.FailureLog == "" || res.Summary == "" {
			t.Fatalf("expected non-empty FailureLog and Summary, got summary=%q log=%q", res.Summary, res.FailureLog)
		}
		if !strings.Contains(res.FailureLog, "pkgb") {
			t.Fatalf("expected FailureLog to mention pkgb, got %q", res.FailureLog)
		}
	})

	t.Run("one passes one TestMain fails", func(t *testing.T) {
		dir := t.TempDir()
		writeModuleFiles(t, dir, map[string]string{
			"go.mod": "module example.com/wftestmain\n\ngo 1.22\n",
			"pkga/a_test.go": `package pkga

import "testing"

func TestPassA(t *testing.T) {}
`,
			"pkgb/b_test.go": `package pkgb

import (
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	fmt.Println("db init failed in TestMain")
	os.Exit(1)
}

func TestB(t *testing.T) {}
`,
		})

		res, err := RunChecks(context.Background(), nil, CheckRequest{
			RunVet:      false,
			RunTests:    true,
			Package:     "./...",
			WorktreeDir: dir,
		})
		if err != nil {
			t.Fatalf("RunChecks returned unexpected error: %v", err)
		}
		if res.OK {
			t.Fatalf("expected res.OK == false when pkgb TestMain exits 1, got %+v", res)
		}
		if res.TestReport == nil || !res.TestReport.HasFailure() {
			t.Fatalf("expected TestReport.HasFailure() == true, got %+v", res.TestReport)
		}
		if !strings.Contains(res.FailureLog, "pkgb") || !strings.Contains(res.FailureLog, "exit") {
			t.Fatalf("expected FailureLog to include failed package and exit status, got %q", res.FailureLog)
		}
		if !strings.Contains(res.Summary, "pkgb") {
			t.Fatalf("expected Summary to mention failed package pkgb, got %q", res.Summary)
		}
	})

	t.Run("vet with mod readonly and passing tests", func(t *testing.T) {
		dir := t.TempDir()
		writeModuleFiles(t, dir, map[string]string{
			"go.mod": "module example.com/wfclean\n\ngo 1.22\n",
			"pkga/a.go": `package pkga

func Add(a, b int) int { return a + b }
`,
			"pkga/a_test.go": `package pkga

import "testing"

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Fatal("wrong sum")
	}
}
`,
		})

		res, err := RunChecks(context.Background(), nil, CheckRequest{
			RunVet:      true,
			RunTests:    true,
			Package:     "./...",
			WorktreeDir: dir,
		})
		if err != nil {
			t.Fatalf("RunChecks unexpected error: %v", err)
		}
		if !res.OK {
			t.Fatalf("expected clean module to pass vet + tests, got summary=%q log=%q", res.Summary, res.FailureLog)
		}
	})
}

type stubTestReportSvc struct {
	engine.Service
	rep *gotools.TestReport
}

func (s *stubTestReportSvc) RunTests(context.Context, gotools.TestRequest) (*gotools.TestReport, error) {
	return s.rep, nil
}

func TestRunChecksHandlesTruncatedAndNilReports(t *testing.T) {
	t.Run("truncated report fails", func(t *testing.T) {
		svc := &stubTestReportSvc{
			rep: &gotools.TestReport{
				Passed:         3,
				Truncated:      true,
				FailedPackages: []string{"example.com/huge"},
				ExitCode:       1,
				ExitErr:        "exit status 1",
			},
		}
		res, err := RunChecks(context.Background(), svc, CheckRequest{RunTests: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OK {
			t.Fatalf("expected OK=false for truncated report")
		}
		if !strings.Contains(res.Summary, "截断") || !strings.Contains(res.FailureLog, "截断") {
			t.Fatalf("expected Summary and FailureLog to mention truncation: summary=%q log=%q", res.Summary, res.FailureLog)
		}
		if !strings.Contains(res.Summary, "example.com/huge") || !strings.Contains(res.Summary, "exit status 1") {
			t.Fatalf("expected Summary to include FailedPackages and ExitErr: %q", res.Summary)
		}
	})

	t.Run("nil report fails", func(t *testing.T) {
		svc := &stubTestReportSvc{rep: nil}
		res, err := RunChecks(context.Background(), svc, CheckRequest{RunTests: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OK {
			t.Fatalf("expected OK=false when TestReport is nil")
		}
		if res.FailureLog == "" || res.Summary == "" {
			t.Fatalf("expected diagnostic FailureLog and Summary for nil report")
		}
	})
}

type emptyWorktreeSvc struct {
	fakeWorkflowSvc
}

func (f *emptyWorktreeSvc) GitCreateWorktree(_ context.Context, opts git.CreateWorktreeOptions, _ string) (string, error) {
	return "", nil
}

func TestRunnerWorktreeModeFailsFastWhenWorkdirEmpty(t *testing.T) {
	svc := &emptyWorktreeSvc{}
	aiCalled := false

	res := Run(context.Background(), svc, RunSpec{
		Prompt: "implement change in worktree",
		Git: GitPrepOptions{
			Mode:       ModeWorktree,
			BranchName: "feat/isolated-wt",
		},
		RunTests: true,
		RunAITurn: func(_ context.Context, _ string, _ []ai.ContextAttachment, _ string) error {
			aiCalled = true
			return nil
		},
	})

	if res.Stage != StageFailed || res.Err == nil {
		t.Fatalf("expected StageFailed with error when worktree dir is empty, got stage=%s err=%v", res.Stage, res.Err)
	}
	if aiCalled {
		t.Fatalf("RunAITurn must not be invoked against main workspace when worktree preparation yields empty workdir")
	}
}

func TestRunChecksRejectsDiskPassWhenLiveBuffersDirty(t *testing.T) {
	t.Run("real engine live dirty buffer fails disk check", func(t *testing.T) {
		dir := t.TempDir()
		writeModuleFiles(t, dir, map[string]string{
			"go.mod": "module example.com/wflivedirty\n\ngo 1.22\n",
			"mathx/add.go": `package mathx

func Add(a, b int) int { return a + b }
`,
			"mathx/add_test.go": `package mathx

import "testing"

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatal("wrong sum")
	}
}
`,
		})

		eng, err := engine.New(dir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()

		ctx := context.Background()
		if _, err := eng.EditFile(ctx, engine.EditRequest{
			Path:    "mathx/add.go",
			OldText: "return a + b",
			NewText: "return a - b",
			Save:    false,
		}); err != nil {
			t.Fatalf("EditFile dirty buffer: %v", err)
		}

		res, err := RunChecks(ctx, eng, CheckRequest{
			RunVet:   false,
			RunTests: true,
			Package:  "./...",
		})
		if err != nil {
			t.Fatalf("RunChecks unexpected error: %v", err)
		}
		if res.OK {
			t.Fatalf("expected RunChecks OK=false when live buffer is dirty during disk test run, got %+v", res)
		}
		if len(res.DirtyBuffers) != 1 || res.DirtyBuffers[0] != "mathx/add.go" {
			t.Fatalf("expected DirtyBuffers=[mathx/add.go], got %v", res.DirtyBuffers)
		}
		wantMsg := "Live 缓冲区存在未保存改动（未参与磁盘测试），磁盘测试结果不可作为通过依据"
		if !strings.Contains(res.Summary, wantMsg) || !strings.Contains(res.FailureLog, wantMsg) {
			t.Fatalf("expected dirty live buffer explanation in Summary and FailureLog:\nsummary=%q\nlog=%q", res.Summary, res.FailureLog)
		}
	})

	t.Run("stub empty verify mode with dirty buffers fails", func(t *testing.T) {
		svc := &stubTestReportSvc{
			rep: &gotools.TestReport{
				Passed:       3,
				VerifyMode:   "",
				DirtyBuffers: []string{"pkg/a.go"},
			},
		}
		res, err := RunChecks(context.Background(), svc, CheckRequest{RunTests: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OK {
			t.Fatalf("expected OK=false when DirtyBuffers non-empty and VerifyMode empty")
		}
		if len(res.DirtyBuffers) != 1 || res.DirtyBuffers[0] != "pkg/a.go" {
			t.Fatalf("expected DirtyBuffers=[pkg/a.go], got %v", res.DirtyBuffers)
		}
	})

	t.Run("complete temp_snapshot with dirty buffers passes", func(t *testing.T) {
		svc := &stubTestReportSvc{
			rep: &gotools.TestReport{
				Passed:       3,
				VerifyMode:   "temp_snapshot",
				DirtyBuffers: []string{"pkg/a.go"},
			},
		}
		res, err := RunChecks(context.Background(), svc, CheckRequest{RunTests: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.OK {
			t.Fatalf("expected complete temp_snapshot report to pass RunChecks, got summary=%q log=%q", res.Summary, res.FailureLog)
		}
	})
}

func TestRunChecksRejectsIncompleteSnapshotAndNoTests(t *testing.T) {
	t.Run("incomplete snapshot fails with warnings", func(t *testing.T) {
		svc := &stubTestReportSvc{
			rep: &gotools.TestReport{
				Passed:             2,
				VerifyMode:         "temp_snapshot",
				SnapshotIncomplete: true,
				SnapshotWarnings:   []string{"跳过超大文件 testdata/large.bin (33 MiB > 32 MiB 上限)"},
			},
		}
		res, err := RunChecks(context.Background(), svc, CheckRequest{RunTests: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OK {
			t.Fatalf("expected OK=false for incomplete snapshot, got %+v", res)
		}
		if !res.SnapshotIncomplete {
			t.Fatalf("expected CheckResult.SnapshotIncomplete == true")
		}
		if !strings.Contains(res.FailureLog, "testdata/large.bin") || !strings.Contains(res.Summary, "testdata/large.bin") {
			t.Fatalf("expected snapshot warning in Summary & FailureLog:\nsummary=%q\nlog=%q", res.Summary, res.FailureLog)
		}
	})

	t.Run("no tests flag fails", func(t *testing.T) {
		svc := &stubTestReportSvc{
			rep: &gotools.TestReport{
				Passed:     0,
				Skipped:    1,
				NoTests:    true,
				VerifyMode: "disk",
			},
		}
		res, err := RunChecks(context.Background(), svc, CheckRequest{RunTests: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OK {
			t.Fatalf("expected OK=false when NoTests == true")
		}
		if !res.NoTests {
			t.Fatalf("expected CheckResult.NoTests == true")
		}
		wantMsg := "未执行任何有效测试用例，不能判定验证通过"
		if !strings.Contains(res.Summary, wantMsg) || !strings.Contains(res.FailureLog, wantMsg) {
			t.Fatalf("expected no-tests message in Summary & FailureLog:\nsummary=%q\nlog=%q", res.Summary, res.FailureLog)
		}
	})

	t.Run("real package with no test files fails RunChecks", func(t *testing.T) {
		dir := t.TempDir()
		writeModuleFiles(t, dir, map[string]string{
			"go.mod": "module example.com/wfnotests\n\ngo 1.22\n",
			"empty/empty.go": `package empty

func Zero() int { return 0 }
`,
		})
		res, err := RunChecks(context.Background(), nil, CheckRequest{
			RunVet:      false,
			RunTests:    true,
			Package:     "./...",
			WorktreeDir: dir,
		})
		if err != nil {
			t.Fatalf("RunChecks unexpected error: %v", err)
		}
		if res.OK {
			t.Fatalf("expected OK=false for module with zero test files, got %+v", res)
		}
		if !res.NoTests {
			t.Fatalf("expected CheckResult.NoTests == true, got %+v", res)
		}
	})
}

type midRunDirtyStubSvc struct {
	engine.Service
	mu    sync.Mutex
	dirty []engine.DirtyBufferInfo
}

func (s *midRunDirtyStubSvc) DirtyFilesInDir(string) []engine.DirtyBufferInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]engine.DirtyBufferInfo(nil), s.dirty...)
}

func (s *midRunDirtyStubSvc) RunTests(context.Context, gotools.TestRequest) (*gotools.TestReport, error) {
	// Simulate a live buffer becoming dirty AFTER tests started, while the
	// test runner itself only returned a stale pre-run empty DirtyBuffers list.
	s.mu.Lock()
	s.dirty = []engine.DirtyBufferInfo{{RelPath: "mathx/add.go", Version: 2}}
	s.mu.Unlock()
	return &gotools.TestReport{
		Passed:     1,
		VerifyMode: "disk",
	}, nil
}

func TestRunChecksFailsWhenLiveBufferBecomesDirtyMidRun(t *testing.T) {
	t.Run("real engine live buffer edited mid-run fails RunChecks", func(t *testing.T) {
		dir := t.TempDir()
		writeModuleFiles(t, dir, map[string]string{
			"go.mod": "module example.com/wfmidrundirty\n\ngo 1.22\n",
			"mathx/add.go": `package mathx

func Add(a, b int) int { return a + b }
`,
			"mathx/add_test.go": `package mathx

import "testing"

func TestAdd(t *testing.T) {
	t.Log("executing TestAdd")
	if Add(2, 3) != 5 {
		t.Fatal("wrong sum")
	}
}
`,
		})

		eng, err := engine.New(dir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()

		ctx := context.Background()
		if _, err := eng.OpenFile(ctx, "mathx/add.go", 1, 1); err != nil {
			t.Fatalf("OpenFile mathx/add.go: %v", err)
		}

		var editOnce sync.Once
		var editErr error
		res, err := RunChecks(ctx, eng, CheckRequest{
			RunVet:   false,
			RunTests: true,
			Package:  "./...",
			OnTestLine: func(_ string) {
				editOnce.Do(func() {
					_, editErr = eng.EditFile(ctx, engine.EditRequest{
						Path:    "mathx/add.go",
						OldText: "return a + b",
						NewText: "return a - b",
						Save:    false,
					})
				})
			},
		})
		if err != nil {
			t.Fatalf("RunChecks unexpected error: %v", err)
		}
		if editErr != nil {
			t.Fatalf("mid-run EditFile failed: %v", editErr)
		}
		if res.OK {
			t.Fatalf("expected RunChecks OK=false when live buffer became dirty mid-run, got %+v", res)
		}
		if !res.SnapshotIncomplete {
			t.Fatalf("expected SnapshotIncomplete=true when live buffer mutated mid-run, got %+v", res)
		}
		if len(res.DirtyBuffers) != 1 || res.DirtyBuffers[0] != "mathx/add.go" {
			t.Fatalf("expected DirtyBuffers=[mathx/add.go], got %v", res.DirtyBuffers)
		}
		if !strings.Contains(res.FailureLog, "测试执行期间 Live 缓冲区发生了未保存修改，结果已失效") {
			t.Fatalf("expected mid-run dirty warning in FailureLog, got %q", res.FailureLog)
		}
	})

	t.Run("stub runner with stale empty DirtyBuffers still fails via post-run DirtyFilesInDir check", func(t *testing.T) {
		svc := &midRunDirtyStubSvc{}
		res, err := RunChecks(context.Background(), svc, CheckRequest{
			RunVet:   false,
			RunTests: true,
			Package:  "./...",
		})
		if err != nil {
			t.Fatalf("RunChecks unexpected error: %v", err)
		}
		if res.OK {
			t.Fatalf("expected RunChecks OK=false when post-run DirtyFilesInDir reports dirty buffer, got %+v", res)
		}
		if !res.SnapshotIncomplete {
			t.Fatalf("expected SnapshotIncomplete=true when dirty state changed mid-run, got %+v", res)
		}
		if len(res.DirtyBuffers) != 1 || res.DirtyBuffers[0] != "mathx/add.go" {
			t.Fatalf("expected DirtyBuffers=[mathx/add.go], got %v", res.DirtyBuffers)
		}
	})
}

type reportDriftStubSvc struct {
	fakeWorkflowSvc
	runTestsCalls atomic.Int32
}

func (s *reportDriftStubSvc) RunTests(context.Context, gotools.TestRequest) (*gotools.TestReport, error) {
	s.runTestsCalls.Add(1)
	return &gotools.TestReport{
		Passed:             1,
		VerifyMode:         "disk",
		SnapshotIncomplete: true,
		SnapshotWarnings:   []string{"测试执行期间目标物理目录已变更，结果已失效: test root physical directory changed during execution"},
	}, nil
}

func TestR15WorkflowRunnerHaltsAutoFixOnPhysicalDirDrift(t *testing.T) {
	t.Run("swap-during-test-text-only", func(t *testing.T) {
		base := t.TempDir()
		origDir := filepath.Join(base, "original")
		peerDir := filepath.Join(base, "replacement")
		backupDir := filepath.Join(base, "original-backup")
		readyFile := filepath.Join(base, "ready")
		finishFile := filepath.Join(base, "finish")
		markerFile := filepath.Join(base, "replacement-test-ran")

		writeModuleFiles(t, origDir, map[string]string{
			"go.mod": "module example.com/r15orig\n\ngo 1.22\n",
			"demo_test.go": fmt.Sprintf(`package demo

import (
	"os"
	"testing"
	"time"
)

func TestOriginalGate(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(%q); err == nil {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("timed out waiting for finish signal")
}
`, readyFile, finishFile),
		})
		writeModuleFiles(t, peerDir, map[string]string{
			"go.mod": "module example.com/r15peer\n\ngo 1.22\n",
			"demo_test.go": fmt.Sprintf(`package demo

import (
	"os"
	"testing"
)

func TestReplacementShouldNeverRun(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ran"), 0o600); err != nil {
		t.Fatal(err)
	}
}
`, markerFile),
		})

		eng, err := engine.New(origDir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		var aiCalls atomic.Int32
		var mu sync.Mutex
		var events []ProgressEvent
		var swapped atomic.Bool

		t.Cleanup(func() {
			if swapped.Load() {
				_ = os.Rename(origDir, peerDir)
				_ = os.Rename(backupDir, origDir)
			}
		})

		swapDone := make(chan error, 1)
		go func() {
			deadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(readyFile); err == nil {
					if err := os.Rename(origDir, backupDir); err != nil {
						swapDone <- fmt.Errorf("move orig to backup: %w", err)
						return
					}
					if err := os.Rename(peerDir, origDir); err != nil {
						_ = os.Rename(backupDir, origDir)
						swapDone <- fmt.Errorf("move peer to orig: %w", err)
						return
					}
					swapped.Store(true)
					if err := os.WriteFile(finishFile, []byte("go"), 0o600); err != nil {
						swapDone <- fmt.Errorf("write finish: %w", err)
						return
					}
					swapDone <- nil
					return
				}
				select {
				case <-ctx.Done():
					swapDone <- ctx.Err()
					return
				case <-time.After(2 * time.Millisecond):
				}
			}
			swapDone <- errors.New("timed out waiting for ready signal")
		}()

		res := Run(ctx, eng, RunSpec{
			Prompt: "implement change",
			Git: GitPrepOptions{
				Mode: ModeCurrentBranch,
				Root: origDir,
			},
			RunTests:     true,
			TestPackage:  "./...",
			MaxFixRounds: 2,
			RunAITurn: func(_ context.Context, _ string, _ []ai.ContextAttachment, _ string) error {
				aiCalls.Add(1)
				return nil
			},
			OnProgress: func(ev ProgressEvent) {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			},
		})

		if swapErr := <-swapDone; swapErr != nil {
			t.Fatalf("swap helper failed: %v", swapErr)
		}

		if res.Stage != StageFailed {
			t.Fatalf("expected StageFailed on physical directory drift, got stage=%s err=%v summary=%q", res.Stage, res.Err, res.Summary)
		}
		if !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
			t.Fatalf("expected ErrWorkdirIdentityDrifted, got err=%v", res.Err)
		}
		if !res.Check.DirIdentityDrifted {
			t.Fatalf("expected Check.DirIdentityDrifted == true, got %+v", res.Check)
		}
		if res.Check.OK {
			t.Fatalf("expected Check.OK == false, got %+v", res.Check)
		}
		if !res.Check.SnapshotIncomplete {
			t.Fatalf("expected Check.SnapshotIncomplete == true, got %+v", res.Check)
		}
		if strings.TrimSpace(res.Check.DirIdentityErr) == "" {
			t.Fatalf("expected non-empty Check.DirIdentityErr, got %+v", res.Check)
		}
		if res.FixAttempts != 0 {
			t.Fatalf("expected 0 auto-fix attempts on directory drift, got %d", res.FixAttempts)
		}
		if got := aiCalls.Load(); got != 1 {
			t.Fatalf("expected AI to be called exactly once (0 auto-fix retries), got %d", got)
		}
		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatalf("replacement repository tests MUST NOT run; marker file exists (stat err=%v)", err)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Stage == StageAutoFixing {
				t.Fatalf("workflow MUST NOT emit StageAutoFixing after physical directory drift: %+v", events)
			}
			if ev.Stage == StageReviewReady {
				t.Fatalf("workflow MUST NOT emit StageReviewReady after physical directory drift: %+v", events)
			}
		}
		if len(events) == 0 || events[len(events)-1].Stage != StageFailed {
			t.Fatalf("expected final progress event to be StageFailed, got %+v", events)
		}
		lastEv := events[len(events)-1]
		if lastEv.CheckResult == nil || lastEv.CheckResult.OK || !lastEv.CheckResult.DirIdentityDrifted {
			t.Fatalf("expected final StageFailed progress event to carry drifted CheckResult, got %+v", lastEv.CheckResult)
		}
	})

	t.Run("swap-before-initial-check", func(t *testing.T) {
		base := t.TempDir()
		origDir := filepath.Join(base, "original")
		peerDir := filepath.Join(base, "replacement")
		backupDir := filepath.Join(base, "original-backup")
		markerFile := filepath.Join(base, "replacement-test-ran")

		writeModuleFiles(t, origDir, map[string]string{
			"go.mod": "module example.com/r15origpre\n\ngo 1.22\n",
			"demo_test.go": `package demo

import "testing"

func TestOrig(t *testing.T) {}
`,
		})
		writeModuleFiles(t, peerDir, map[string]string{
			"go.mod": "module example.com/r15peerpre\n\ngo 1.22\n",
			"demo_test.go": fmt.Sprintf(`package demo

import (
	"os"
	"testing"
)

func TestReplacementShouldNeverRun(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ran"), 0o600); err != nil {
		t.Fatal(err)
	}
}
`, markerFile),
		})

		eng, err := engine.New(origDir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()

		var aiCalls atomic.Int32
		var mu sync.Mutex
		var events []ProgressEvent
		var swapped atomic.Bool

		t.Cleanup(func() {
			if swapped.Load() {
				_ = os.Rename(origDir, peerDir)
				_ = os.Rename(backupDir, origDir)
			}
		})

		res := Run(context.Background(), eng, RunSpec{
			Prompt: "implement change",
			Git: GitPrepOptions{
				Mode: ModeCurrentBranch,
				Root: origDir,
			},
			RunVet:       true,
			RunTests:     true,
			TestPackage:  "./...",
			MaxFixRounds: 2,
			RunAITurn: func(_ context.Context, _ string, _ []ai.ContextAttachment, _ string) error {
				aiCalls.Add(1)
				if err := os.Rename(origDir, backupDir); err != nil {
					return err
				}
				if err := os.Rename(peerDir, origDir); err != nil {
					_ = os.Rename(backupDir, origDir)
					return err
				}
				swapped.Store(true)
				return nil
			},
			OnProgress: func(ev ProgressEvent) {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			},
		})

		if res.Stage != StageFailed {
			t.Fatalf("expected StageFailed when repo swapped before initial check, got stage=%s err=%v", res.Stage, res.Err)
		}
		if !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
			t.Fatalf("expected ErrWorkdirIdentityDrifted, got err=%v", res.Err)
		}
		if !res.Check.DirIdentityDrifted || res.Check.OK {
			t.Fatalf("expected Check.DirIdentityDrifted=true and OK=false, got %+v", res.Check)
		}
		if res.FixAttempts != 0 {
			t.Fatalf("expected 0 auto-fix attempts, got %d", res.FixAttempts)
		}
		if got := aiCalls.Load(); got != 1 {
			t.Fatalf("expected AI called only once, got %d", got)
		}
		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatalf("RunChecks MUST NOT run replacement repo tests; marker exists (stat err=%v)", err)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Stage == StageRunningChecks || ev.Stage == StageAutoFixing || ev.Stage == StageReviewReady {
				t.Fatalf("unexpected stage %s after pre-check directory swap: %+v", ev.Stage, events)
			}
		}
	})

	t.Run("swap-during-autofix-turn-blocks-retry-checks", func(t *testing.T) {
		base := t.TempDir()
		origDir := filepath.Join(base, "original")
		peerDir := filepath.Join(base, "replacement")
		backupDir := filepath.Join(base, "original-backup")
		markerFile := filepath.Join(base, "replacement-test-ran")

		writeModuleFiles(t, origDir, map[string]string{
			"go.mod": "module example.com/r15origfix\n\ngo 1.22\n",
			"mathx/add.go": `package mathx

func Add(a, b int) int { return a - b }
`,
			"mathx/add_test.go": `package mathx

import "testing"

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatalf("got %d want 5", Add(2, 3))
	}
}
`,
		})
		writeModuleFiles(t, peerDir, map[string]string{
			"go.mod": "module example.com/r15peerfix\n\ngo 1.22\n",
			"demo_test.go": fmt.Sprintf(`package demo

import (
	"os"
	"testing"
)

func TestReplacementShouldNeverRun(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ran"), 0o600); err != nil {
		t.Fatal(err)
	}
}
`, markerFile),
		})

		eng, err := engine.New(origDir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()

		var aiCalls atomic.Int32
		var swapped atomic.Bool
		t.Cleanup(func() {
			if swapped.Load() {
				_ = os.Rename(origDir, peerDir)
				_ = os.Rename(backupDir, origDir)
			}
		})

		res := Run(context.Background(), eng, RunSpec{
			Prompt: "fix add",
			Git: GitPrepOptions{
				Mode: ModeCurrentBranch,
				Root: origDir,
			},
			RunTests:     true,
			TestPackage:  "./...",
			MaxFixRounds: 2,
			RunAITurn: func(_ context.Context, _ string, _ []ai.ContextAttachment, _ string) error {
				call := aiCalls.Add(1)
				if call == 2 {
					if err := os.Rename(origDir, backupDir); err != nil {
						return err
					}
					if err := os.Rename(peerDir, origDir); err != nil {
						_ = os.Rename(backupDir, origDir)
						return err
					}
					swapped.Store(true)
				}
				return nil
			},
		})

		if res.Stage != StageFailed {
			t.Fatalf("expected StageFailed when repo swapped during auto-fix turn, got stage=%s err=%v", res.Stage, res.Err)
		}
		if !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
			t.Fatalf("expected ErrWorkdirIdentityDrifted, got err=%v", res.Err)
		}
		if !res.Check.DirIdentityDrifted || res.Check.OK {
			t.Fatalf("expected Check.DirIdentityDrifted=true and OK=false, got %+v", res.Check)
		}
		if got := aiCalls.Load(); got != 2 {
			t.Fatalf("expected 2 AI calls (initial + 1 autofix, halted before 2nd check), got %d", got)
		}
		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatalf("retry RunChecks MUST NOT run replacement repo tests; marker exists (stat err=%v)", err)
		}
	})

	t.Run("runchecks-with-initial-dir-pin-never-rebaselines", func(t *testing.T) {
		base := t.TempDir()
		origDir := filepath.Join(base, "original")
		peerDir := filepath.Join(base, "replacement")
		backupDir := filepath.Join(base, "original-backup")
		markerFile := filepath.Join(base, "replacement-test-ran")

		writeModuleFiles(t, origDir, map[string]string{
			"go.mod": "module example.com/r15pinorig\n\ngo 1.22\n",
			"demo_test.go": `package demo

import "testing"

func TestOrig(t *testing.T) {}
`,
		})
		writeModuleFiles(t, peerDir, map[string]string{
			"go.mod": "module example.com/r15pinpeer\n\ngo 1.22\n",
			"demo_test.go": fmt.Sprintf(`package demo

import (
	"os"
	"testing"
)

func TestReplacementShouldNeverRun(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ran"), 0o600); err != nil {
		t.Fatal(err)
	}
}
`, markerFile),
		})

		pin, err := CaptureDirIdentityPin(origDir)
		if err != nil {
			t.Fatalf("CaptureDirIdentityPin: %v", err)
		}
		if err := os.Rename(origDir, backupDir); err != nil {
			t.Fatalf("rename orig->backup: %v", err)
		}
		if err := os.Rename(peerDir, origDir); err != nil {
			t.Fatalf("rename peer->orig: %v", err)
		}
		defer func() {
			_ = os.Rename(origDir, peerDir)
			_ = os.Rename(backupDir, origDir)
		}()

		res, runErr := RunChecks(context.Background(), nil, CheckRequest{
			RunVet:        true,
			RunTests:      true,
			Package:       "./...",
			WorktreeDir:   origDir,
			InitialDirPin: &pin,
		})
		if !errors.Is(runErr, ErrWorkdirIdentityDrifted) {
			t.Fatalf("expected ErrWorkdirIdentityDrifted from RunChecks with stale InitialDirPin, got %v", runErr)
		}
		if res.OK || !res.DirIdentityDrifted || !res.SnapshotIncomplete || strings.TrimSpace(res.DirIdentityErr) == "" {
			t.Fatalf("expected drifted CheckResult, got %+v", res)
		}
		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatalf("RunChecks MUST NOT run replacement tests when InitialDirPin drifted; marker exists (stat err=%v)", err)
		}
	})

	t.Run("engine-report-drift-halts-even-if-restored", func(t *testing.T) {
		svc := &reportDriftStubSvc{}
		var aiCalls atomic.Int32
		res := Run(context.Background(), svc, RunSpec{
			Prompt: "implement change",
			Git: GitPrepOptions{
				Mode: ModeCurrentBranch,
			},
			RunTests:     true,
			MaxFixRounds: 2,
			RunAITurn: func(_ context.Context, _ string, _ []ai.ContextAttachment, _ string) error {
				aiCalls.Add(1)
				return nil
			},
		})
		if res.Stage != StageFailed {
			t.Fatalf("expected StageFailed when Engine TestReport indicates directory drift, got stage=%s err=%v", res.Stage, res.Err)
		}
		if !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
			t.Fatalf("expected ErrWorkdirIdentityDrifted, got %v", res.Err)
		}
		if !res.Check.DirIdentityDrifted || res.Check.OK || !res.Check.SnapshotIncomplete {
			t.Fatalf("expected drifted CheckResult, got %+v", res.Check)
		}
		if res.FixAttempts != 0 {
			t.Fatalf("expected 0 fix attempts, got %d", res.FixAttempts)
		}
		if got := aiCalls.Load(); got != 1 {
			t.Fatalf("expected 1 AI call, got %d", got)
		}
		if got := svc.runTestsCalls.Load(); got != 1 {
			t.Fatalf("expected 1 RunTests call (0 retries), got %d", got)
		}
	})

	t.Run("stable-dir-normal-test-failure-still-retries", func(t *testing.T) {
		dir := t.TempDir()
		writeModuleFiles(t, dir, map[string]string{
			"go.mod": "module example.com/r15stable\n\ngo 1.22\n",
			"mathx/add.go": `package mathx

func Add(a, b int) int { return a - b }
`,
			"mathx/add_test.go": `package mathx

import "testing"

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatalf("got %d want 5", Add(2, 3))
	}
}
`,
		})

		eng, err := engine.New(dir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()

		var aiCalls atomic.Int32
		var prompts []string
		var mu sync.Mutex
		var sawAutoFixing bool

		res := Run(context.Background(), eng, RunSpec{
			Prompt: "implement Add",
			Git: GitPrepOptions{
				Mode: ModeCurrentBranch,
				Root: dir,
			},
			RunVet:       true,
			RunTests:     true,
			TestPackage:  "./...",
			MaxFixRounds: 2,
			RunAITurn: func(_ context.Context, prompt string, _ []ai.ContextAttachment, _ string) error {
				call := aiCalls.Add(1)
				mu.Lock()
				prompts = append(prompts, prompt)
				mu.Unlock()
				if call == 2 {
					fixed := "package mathx\n\nfunc Add(a, b int) int { return a + b }\n"
					return os.WriteFile(filepath.Join(dir, "mathx", "add.go"), []byte(fixed), 0o644)
				}
				return nil
			},
			OnProgress: func(ev ProgressEvent) {
				if ev.Stage == StageAutoFixing {
					mu.Lock()
					sawAutoFixing = true
					mu.Unlock()
				}
			},
		})

		if res.Stage != StageReviewReady || res.Err != nil {
			t.Fatalf("expected StageReviewReady without error on stable dir auto-fix, got stage=%s err=%v summary=%q", res.Stage, res.Err, res.Summary)
		}
		if !res.Check.OK || res.Check.DirIdentityDrifted {
			t.Fatalf("expected Check.OK=true and DirIdentityDrifted=false, got %+v", res.Check)
		}
		if res.FixAttempts != 1 {
			t.Fatalf("expected 1 auto-fix attempt, got %d", res.FixAttempts)
		}
		if got := aiCalls.Load(); got != 2 {
			t.Fatalf("expected 2 AI calls (initial + 1 autofix), got %d", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if !sawAutoFixing {
			t.Fatalf("expected StageAutoFixing progress event during normal retry")
		}
		if len(prompts) != 2 || !strings.Contains(prompts[1], "TestAdd") {
			t.Fatalf("expected second AI prompt to contain failed test TestAdd, got %v", prompts)
		}
	})
}

func r16Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func r16InitGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	r16Git(t, dir, "init", "-b", "main")
	r16Git(t, dir, "config", "user.email", "r16@example.invalid")
	r16Git(t, dir, "config", "user.name", "R16 Test")
	if err := os.WriteFile(filepath.Join(dir, "value.txt"), []byte("initial\n"), 0o644); err != nil {
		t.Fatalf("write value.txt: %v", err)
	}
	r16Git(t, dir, "add", ".")
	r16Git(t, dir, "commit", "-m", "initial commit")
}

type r16PausedGitEngine struct {
	*engine.Engine
	afterStatus func()
}

func (e *r16PausedGitEngine) GitStatus(ctx context.Context, root string) (*git.StatusSnapshot, error) {
	st, err := e.Engine.GitStatus(ctx, root)
	if e.afterStatus != nil {
		e.afterStatus()
	}
	return st, err
}

type r16PausedBufferEngine struct {
	*engine.Engine
	afterVersions func()
}

func (e *r16PausedBufferEngine) BufferVersionsInDir(dir string) map[string]uint64 {
	res := e.Engine.BufferVersionsInDir(dir)
	if e.afterVersions != nil {
		e.afterVersions()
	}
	return res
}

func r16WriteMarkerModule(t *testing.T, dir, marker string, fail bool) {
	t.Helper()
	writeModuleFiles(t, dir, map[string]string{
		"go.mod": "module example.com/r16marker\n\ngo 1.24\n",
		"demo_test.go": fmt.Sprintf(`package demo

import (
	"os"
	"testing"
)

func TestMarker(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ran"), 0o600); err != nil {
		t.Fatal(err)
	}
	if %t {
		t.Fatal("fixture failure")
	}
}
`, marker, fail),
	})
}

func TestR16GitPrepAbortsWithoutMutatingReplacementRepo(t *testing.T) {
	for _, mode := range []string{"stable", "branch", "stash", "worktree", "current", "alias", "mid-prep-after-status"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			origDir := filepath.Join(base, "one")
			peerDir := filepath.Join(base, "two")
			r16InitGitRepo(t, origDir)
			r16InitGitRepo(t, peerDir)

			entry := origDir
			if mode == "alias" {
				entry = filepath.Join(base, "entry")
				if err := os.Symlink(origDir, entry); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			}

			execMode := ModeNewBranch
			dirtyPolicy := DirtyPolicyFail
			switch mode {
			case "worktree":
				execMode = ModeWorktree
			case "current":
				execMode = ModeCurrentBranch
			case "stash":
				dirtyPolicy = DirtyPolicyStashAndBranch
				if err := os.WriteFile(filepath.Join(peerDir, "value.txt"), []byte("uncommitted-peer\n"), 0o644); err != nil {
					t.Fatalf("write peer uncommitted: %v", err)
				}
			case "mid-prep-after-status":
				dirtyPolicy = DirtyPolicyStashAndBranch
				if err := os.WriteFile(filepath.Join(origDir, "value.txt"), []byte("uncommitted-orig\n"), 0o644); err != nil {
					t.Fatalf("write orig uncommitted: %v", err)
				}
				if err := os.WriteFile(filepath.Join(peerDir, "value.txt"), []byte("uncommitted-peer\n"), 0o644); err != nil {
					t.Fatalf("write peer uncommitted: %v", err)
				}
			}

			eng, err := engine.New(entry, "headless")
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			pin, err := CaptureDirIdentityPin(entry)
			if err != nil {
				t.Fatalf("CaptureDirIdentityPin: %v", err)
			}

			var swapped atomic.Bool
			swap := func() {
				if !swapped.CompareAndSwap(false, true) {
					return
				}
				if mode == "alias" {
					if err := os.Rename(entry, entry+".was"); err != nil {
						t.Fatalf("rename alias: %v", err)
					}
					if err := os.Symlink(peerDir, entry); err != nil {
						t.Fatalf("repoint alias: %v", err)
					}
				} else {
					if err := os.Rename(origDir, origDir+".was"); err != nil {
						t.Fatalf("move orig: %v", err)
					}
					if err := os.Rename(peerDir, origDir); err != nil {
						t.Fatalf("move peer: %v", err)
					}
				}
			}
			restore := func() {
				if !swapped.CompareAndSwap(true, false) {
					return
				}
				if mode == "alias" {
					_ = os.Remove(entry)
					_ = os.Rename(entry+".was", entry)
				} else {
					_ = os.Rename(origDir, peerDir)
					_ = os.Rename(origDir+".was", origDir)
				}
			}
			defer restore()

			var svc engine.Service = eng
			if mode == "mid-prep-after-status" {
				svc = &r16PausedGitEngine{
					Engine:      eng,
					afterStatus: swap,
				}
			}

			const branchName = "r16-task"
			var aiCalls atomic.Int32
			res := Run(context.Background(), svc, RunSpec{
				Title:         "r16 prep guard",
				Prompt:        "implement task",
				InitialDirPin: &pin,
				Git: GitPrepOptions{
					Mode:        execMode,
					BranchName:  branchName,
					DirtyPolicy: dirtyPolicy,
					Root:        entry,
				},
				RunAITurn: func(context.Context, string, []ai.ContextAttachment, string) error {
					aiCalls.Add(1)
					return nil
				},
				OnProgress: func(ev ProgressEvent) {
					if ev.Stage == StagePreparingGit && mode != "stable" && mode != "mid-prep-after-status" {
						swap()
					}
				},
			})

			restore()

			origBranch := r16Git(t, origDir, "branch", "--show-current")
			peerBranch := r16Git(t, peerDir, "branch", "--show-current")
			peerTaskRef := r16Git(t, peerDir, "branch", "--list", branchName)
			peerStash := r16Git(t, peerDir, "stash", "list")
			peerWTList := r16Git(t, peerDir, "worktree", "list", "--porcelain")
			peerValBytes, _ := os.ReadFile(filepath.Join(peerDir, "value.txt"))

			if mode == "stable" {
				if res.Stage != StageReviewReady || res.Err != nil {
					t.Fatalf("stable control failed: stage=%s err=%v", res.Stage, res.Err)
				}
				if origBranch != branchName || peerBranch != "main" || aiCalls.Load() != 1 {
					t.Fatalf("stable control mismatch: orig=%q peer=%q ai=%d", origBranch, peerBranch, aiCalls.Load())
				}
				return
			}

			if res.Stage != StageFailed || !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
				t.Fatalf("mode=%s: expected StageFailed + ErrWorkdirIdentityDrifted, got stage=%s err=%v", mode, res.Stage, res.Err)
			}
			if aiCalls.Load() != 0 {
				t.Fatalf("mode=%s: expected 0 AI calls, got %d", mode, aiCalls.Load())
			}
			if peerBranch != "main" || peerTaskRef != "" || peerStash != "" {
				t.Fatalf("mode=%s: replacement repo git state was mutated! branch=%q ref=%q stash=%q", mode, peerBranch, peerTaskRef, peerStash)
			}
			if strings.Contains(peerWTList, branchName) {
				t.Fatalf("mode=%s: replacement repo created worktree for %q:\n%s", mode, branchName, peerWTList)
			}
			if (mode == "stash" || mode == "mid-prep-after-status") && string(peerValBytes) != "uncommitted-peer\n" {
				t.Fatalf("mode=%s: replacement repo uncommitted file was clobbered: %q", mode, string(peerValBytes))
			}
		})
	}
}

func TestR16WorkflowProgressCallbacksAndExecDirPinContext(t *testing.T) {
	t.Run("stage-running-ai-worktree-move-halts-zero-ai-calls", func(t *testing.T) {
		for _, fallback := range []bool{false, true} {
			name := "explicit-worktree"
			if fallback {
				name = "dirty-fallback-worktree"
			}
			t.Run(name, func(t *testing.T) {
				base := t.TempDir()
				rootDir := filepath.Join(base, "root")
				peerWT := filepath.Join(base, "peer-wt")
				r16InitGitRepo(t, rootDir)
				r16Git(t, rootDir, "worktree", "add", "-q", "-b", "other-branch", peerWT, "HEAD")

				mode := ModeWorktree
				dirtyPolicy := DirtyPolicyFail
				if fallback {
					mode = ModeNewBranch
					dirtyPolicy = DirtyPolicyUseWorktree
					if err := os.WriteFile(filepath.Join(rootDir, "value.txt"), []byte("dirty-root\n"), 0o644); err != nil {
						t.Fatalf("write dirty root: %v", err)
					}
				}

				eng, err := engine.New(rootDir, "headless")
				if err != nil {
					t.Fatalf("engine.New: %v", err)
				}
				defer eng.Close()
				eng.ConfigureLSPs(nil)

				var aiCalls atomic.Int32
				var swapped atomic.Bool
				res := Run(context.Background(), eng, RunSpec{
					Title:  "r16 wt move",
					Prompt: "edit in wt",
					Git: GitPrepOptions{
						Mode:        mode,
						BranchName:  "task16-wt",
						DirtyPolicy: dirtyPolicy,
						Root:        rootDir,
					},
					RunAITurn: func(context.Context, string, []ai.ContextAttachment, string) error {
						aiCalls.Add(1)
						return nil
					},
					OnProgress: func(ev ProgressEvent) {
						if ev.Stage == StageRunningAI && ev.WorktreePath != "" && swapped.CompareAndSwap(false, true) {
							saved := ev.WorktreePath + ".orig"
							r16Git(t, rootDir, "worktree", "move", ev.WorktreePath, saved)
							r16Git(t, rootDir, "worktree", "move", peerWT, ev.WorktreePath)
						}
					},
				})

				if !swapped.Load() {
					t.Fatalf("expected StageRunningAI progress callback to trigger worktree move")
				}
				if res.Stage != StageFailed || !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
					t.Fatalf("expected StageFailed + ErrWorkdirIdentityDrifted, got stage=%s err=%v", res.Stage, res.Err)
				}
				if aiCalls.Load() != 0 {
					t.Fatalf("expected 0 AI calls after worktree moved during StageRunningAI, got %d", aiCalls.Load())
				}
			})
		}
	})

	t.Run("stage-auto-fixing-swap-halts-zero-retry-ai-calls", func(t *testing.T) {
		base := t.TempDir()
		origDir := filepath.Join(base, "orig")
		peerDir := filepath.Join(base, "peer")
		origMarker := filepath.Join(base, "orig-ran")
		peerMarker := filepath.Join(base, "peer-ran")
		r16WriteMarkerModule(t, origDir, origMarker, true)
		r16WriteMarkerModule(t, peerDir, peerMarker, false)

		eng, err := engine.New(origDir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		var swapped atomic.Bool
		defer func() {
			if swapped.Load() {
				_ = os.Rename(origDir, peerDir)
				_ = os.Rename(origDir+".was", origDir)
			}
		}()

		var aiCalls atomic.Int32
		res := Run(context.Background(), eng, RunSpec{
			Title:        "r16 autofix callback swap",
			Prompt:       "fix code",
			Git:          GitPrepOptions{Mode: ModeCurrentBranch, Root: origDir},
			RunTests:     true,
			TestPackage:  "./...",
			MaxFixRounds: 2,
			RunAITurn: func(context.Context, string, []ai.ContextAttachment, string) error {
				aiCalls.Add(1)
				return nil
			},
			OnProgress: func(ev ProgressEvent) {
				if ev.Stage == StageAutoFixing && swapped.CompareAndSwap(false, true) {
					if err := os.Rename(origDir, origDir+".was"); err != nil {
						t.Fatalf("move orig: %v", err)
					}
					if err := os.Rename(peerDir, origDir); err != nil {
						t.Fatalf("move peer: %v", err)
					}
				}
			},
		})

		if !swapped.Load() {
			t.Fatalf("expected StageAutoFixing progress callback to trigger swap")
		}
		if res.Stage != StageFailed || !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
			t.Fatalf("expected StageFailed + ErrWorkdirIdentityDrifted, got stage=%s err=%v", res.Stage, res.Err)
		}
		if aiCalls.Load() != 1 || res.FixAttempts != 0 {
			t.Fatalf("expected exactly 1 AI call and 0 executed fix attempts, got ai=%d fixes=%d", aiCalls.Load(), res.FixAttempts)
		}
		if _, err := os.Stat(peerMarker); !os.IsNotExist(err) {
			t.Fatalf("replacement repo tests must never run, stat err=%v", err)
		}
	})

	t.Run("exec-dir-pin-and-git-prep-exposed-in-turn-context", func(t *testing.T) {
		base := t.TempDir()
		rootDir := filepath.Join(base, "root")
		r16InitGitRepo(t, rootDir)

		eng, err := engine.New(rootDir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		var gotPin DirIdentityPin
		var gotPinOK bool
		var gotPrep GitPrepResult
		var gotPrepOK bool
		var gotWorkdir string

		res := Run(context.Background(), eng, RunSpec{
			Title:  "r16 turn ctx",
			Prompt: "check ctx",
			Git: GitPrepOptions{
				Mode:       ModeWorktree,
				BranchName: "r16-wt-pin",
				Root:       rootDir,
			},
			RunAITurn: func(tctx context.Context, _ string, _ []ai.ContextAttachment, workdir string) error {
				gotWorkdir = workdir
				gotPin, gotPinOK = ExecDirPinFromContext(tctx)
				gotPrep, gotPrepOK = GitPrepResultFromContext(tctx)
				return nil
			},
		})
		if res.Stage != StageReviewReady || res.Err != nil {
			t.Fatalf("expected StageReviewReady, got stage=%s err=%v", res.Stage, res.Err)
		}
		if !gotPinOK || !gotPin.Active() {
			t.Fatalf("expected active ExecDirPin in RunAITurn context")
		}
		if !gotPrepOK || gotPrep.Mode != ModeWorktree || gotPrep.Branch != "r16-wt-pin" || gotPrep.WorktreePath != gotWorkdir {
			t.Fatalf("unexpected GitPrepResult in context: ok=%v prep=%+v workdir=%q", gotPrepOK, gotPrep, gotWorkdir)
		}
		wtInfo, err := os.Stat(gotWorkdir)
		if err != nil {
			t.Fatalf("stat workdir: %v", err)
		}
		if gotPin.StartRawInfo() == nil || gotPin.StartCanonInfo() == nil {
			t.Fatalf("expected non-nil StartRawInfo and StartCanonInfo")
		}
		if !os.SameFile(gotPin.StartRawInfo(), wtInfo) || !os.SameFile(gotPin.StartCanonInfo(), wtInfo) {
			t.Fatalf("ExecDirPin FileInfo must match prepared worktree inode")
		}
		if err := gotPin.Verify(); err != nil {
			t.Fatalf("ExecDirPin.Verify on stable worktree failed: %v", err)
		}
	})
}

func TestR16CheckStartNeverExecutesReplacementTests(t *testing.T) {
	for _, kind := range []string{"stable", "engine", "workdir", "alias", "runner", "engine-direct-pin", "engine-snapshot-pin"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			origDir := filepath.Join(base, "project")
			peerDir := filepath.Join(base, "replacement")
			markerOrig := filepath.Join(base, "orig-marker")
			markerPeer := filepath.Join(base, "peer-marker")
			r16WriteMarkerModule(t, origDir, markerOrig, false)
			r16WriteMarkerModule(t, peerDir, markerPeer, false)

			raw := origDir
			if kind == "alias" {
				raw = filepath.Join(base, "link")
				if err := os.Symlink(origDir, raw); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			}

			eng, err := engine.New(raw, "headless")
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			pin, err := CaptureDirIdentityPin(raw)
			if err != nil {
				t.Fatalf("CaptureDirIdentityPin: %v", err)
			}

			var swapped atomic.Bool
			swap := func() {
				if !swapped.CompareAndSwap(false, true) {
					return
				}
				if err := os.Rename(raw, raw+".was"); err != nil {
					t.Fatalf("rename raw: %v", err)
				}
				if kind == "alias" {
					if err := os.Symlink(peerDir, raw); err != nil {
						t.Fatalf("repoint alias: %v", err)
					}
				} else {
					if err := os.Rename(peerDir, raw); err != nil {
						t.Fatalf("rename peer: %v", err)
					}
				}
			}
			defer func() {
				if swapped.Load() {
					if kind == "alias" {
						_ = os.Remove(raw)
					} else {
						_ = os.Rename(raw, peerDir)
					}
					_ = os.Rename(raw+".was", raw)
				}
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			if kind == "engine-direct-pin" || kind == "engine-snapshot-pin" {
				swap()
				pinCtx := engine.WithTestDirPin(ctx, pin.RawDir(), pin.CanonPath(), pin.StartRawInfo(), pin.StartCanonInfo())
				var rep *gotools.TestReport
				var runErr error
				if kind == "engine-direct-pin" {
					rep, runErr = eng.RunTestsInRoot(pinCtx, raw, gotools.TestRequest{Package: "./...", ModReadonly: true})
				} else {
					rep, runErr = eng.RunTestsWithTempSnapshot(pinCtx, raw, gotools.TestRequest{Package: "./...", ModReadonly: true})
				}
				if !errors.Is(runErr, gotools.ErrDirIdentityDrifted) {
					t.Fatalf("%s: expected gotools.ErrDirIdentityDrifted, got %v", kind, runErr)
				}
				if rep == nil || !rep.SnapshotIncomplete || rep.PassedVerificationGate() {
					t.Fatalf("%s: expected failed incomplete report, got %+v", kind, rep)
				}
				if _, err := os.Stat(markerPeer); !os.IsNotExist(err) {
					t.Fatalf("%s: replacement test MUST NOT execute (marker stat err=%v)", kind, err)
				}
				return
			}

			wrapped := &r16PausedBufferEngine{
				Engine: eng,
				afterVersions: func() {
					if kind != "stable" {
						swap()
					}
				},
			}

			var checkRes CheckResult
			var runErr error
			if kind == "runner" {
				r := Run(ctx, wrapped, RunSpec{
					Title:         "r16 check start",
					Prompt:        "noop",
					InitialDirPin: &pin,
					Git:           GitPrepOptions{Mode: ModeCurrentBranch, Root: raw},
					RunTests:      true,
					TestPackage:   "./...",
					MaxFixRounds:  1,
					RunAITurn:     func(context.Context, string, []ai.ContextAttachment, string) error { return nil },
				})
				checkRes = r.Check
				runErr = r.Err
				if r.Stage != StageFailed {
					t.Fatalf("runner: expected StageFailed, got %s", r.Stage)
				}
			} else {
				req := CheckRequest{
					RunTests:      true,
					Package:       "./...",
					Root:          raw,
					InitialDirPin: &pin,
				}
				if kind == "workdir" {
					req.WorktreeDir = raw
				}
				checkRes, runErr = RunChecks(ctx, wrapped, req)
			}

			_, origErr := os.Stat(markerOrig)
			_, peerErr := os.Stat(markerPeer)
			if kind == "stable" {
				if runErr != nil || !checkRes.OK || origErr != nil || peerErr == nil {
					t.Fatalf("stable control failed: err=%v ok=%v origErr=%v peerErr=%v", runErr, checkRes.OK, origErr, peerErr)
				}
				return
			}
			if peerErr == nil {
				t.Fatalf("%s: replacement repository tests executed before drift abort!", kind)
			}
			if checkRes.OK || !checkRes.DirIdentityDrifted || !errors.Is(runErr, ErrWorkdirIdentityDrifted) {
				t.Fatalf("%s: expected drifted failure with ErrWorkdirIdentityDrifted, got ok=%v drift=%v err=%v", kind, checkRes.OK, checkRes.DirIdentityDrifted, runErr)
			}
		})
	}
}

func TestR16MidTestSwapThenRestoreFailsClosed(t *testing.T) {
	for _, kind := range []string{"workdir", "engine-disk", "engine-snapshot"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			origDir := filepath.Join(base, "orig")
			peerDir := filepath.Join(base, "peer")
			readyFile := filepath.Join(base, "ready")
			finishFile := filepath.Join(base, "finish")
			peerMarker := filepath.Join(base, "peer-ran")

			writeModuleFiles(t, origDir, map[string]string{
				"go.mod": "module example.com/r16restoreorig\n\ngo 1.24\n",
				"demo_test.go": fmt.Sprintf(`package demo

import (
	"os"
	"testing"
	"time"
)

func TestSlowGate(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(%q); err == nil {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("timed out waiting for finish")
}
`, readyFile, finishFile),
			})
			r16WriteMarkerModule(t, peerDir, peerMarker, false)

			eng, err := engine.New(origDir, "headless")
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			pin, err := CaptureDirIdentityPin(origDir)
			if err != nil {
				t.Fatalf("CaptureDirIdentityPin: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			swapDone := make(chan error, 1)
			go func() {
				deadline := time.Now().Add(15 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(readyFile); err == nil {
						if err := os.Rename(origDir, origDir+".saved"); err != nil {
							swapDone <- err
							return
						}
						if err := os.Rename(peerDir, origDir); err != nil {
							_ = os.Rename(origDir+".saved", origDir)
							swapDone <- err
							return
						}
						// Hold the swapped state briefly so the active mid-test watcher
						// detects the transient replacement, then restore origDir BEFORE
						// allowing the test binary to exit.
						time.Sleep(35 * time.Millisecond)
						if err := os.Rename(origDir, peerDir); err != nil {
							swapDone <- err
							return
						}
						if err := os.Rename(origDir+".saved", origDir); err != nil {
							swapDone <- err
							return
						}
						if err := os.WriteFile(finishFile, []byte("done"), 0o600); err != nil {
							swapDone <- err
							return
						}
						swapDone <- nil
						return
					}
					select {
					case <-ctx.Done():
						swapDone <- ctx.Err()
						return
					case <-time.After(2 * time.Millisecond):
					}
				}
				swapDone <- errors.New("timed out waiting for readyFile")
			}()

			switch kind {
			case "workdir":
				res, runErr := RunChecks(ctx, nil, CheckRequest{
					RunTests:      true,
					Package:       "./...",
					WorktreeDir:   origDir,
					InitialDirPin: &pin,
				})
				if swapErr := <-swapDone; swapErr != nil {
					t.Fatalf("swap/restore failed: %v", swapErr)
				}
				if err := pin.Verify(); err != nil {
					t.Fatalf("fixture error: original dir should be restored, got %v", err)
				}
				if res.OK || !res.DirIdentityDrifted || !res.SnapshotIncomplete || !errors.Is(runErr, ErrWorkdirIdentityDrifted) {
					t.Fatalf("workdir swap-then-restore must fail closed: ok=%v drift=%v incomplete=%v err=%v", res.OK, res.DirIdentityDrifted, res.SnapshotIncomplete, runErr)
				}
			case "engine-disk":
				res, runErr := RunChecks(ctx, eng, CheckRequest{
					RunTests:      true,
					Package:       "./...",
					Root:          origDir,
					InitialDirPin: &pin,
				})
				if swapErr := <-swapDone; swapErr != nil {
					t.Fatalf("swap/restore failed: %v", swapErr)
				}
				if err := pin.Verify(); err != nil {
					t.Fatalf("fixture error: original dir should be restored, got %v", err)
				}
				if res.OK || !res.DirIdentityDrifted || !res.SnapshotIncomplete || !errors.Is(runErr, ErrWorkdirIdentityDrifted) {
					t.Fatalf("engine-disk swap-then-restore must fail closed: ok=%v drift=%v incomplete=%v err=%v", res.OK, res.DirIdentityDrifted, res.SnapshotIncomplete, runErr)
				}
			case "engine-snapshot":
				pinCtx := engine.WithTestDirPin(ctx, pin.RawDir(), pin.CanonPath(), pin.StartRawInfo(), pin.StartCanonInfo())
				rep, runErr := eng.RunTestsWithTempSnapshot(pinCtx, origDir, gotools.TestRequest{Package: "./...", ModReadonly: true})
				if swapErr := <-swapDone; swapErr != nil {
					t.Fatalf("swap/restore failed: %v", swapErr)
				}
				if err := pin.Verify(); err != nil {
					t.Fatalf("fixture error: original dir should be restored, got %v", err)
				}
				if !errors.Is(runErr, gotools.ErrDirIdentityDrifted) || rep == nil || !rep.SnapshotIncomplete || rep.PassedVerificationGate() {
					t.Fatalf("engine-snapshot swap-then-restore must fail closed: err=%v rep=%+v", runErr, rep)
				}
			}
			if _, err := os.Stat(peerMarker); !os.IsNotExist(err) {
				t.Fatalf("replacement marker must not exist: stat err=%v", err)
			}
		})
	}
}

func TestR16EngineLastTestReportPhysicalDirInvalidation(t *testing.T) {
	t.Run("inplace-swap-invalidates-cached-report", func(t *testing.T) {
		base := t.TempDir()
		origDir := filepath.Join(base, "orig")
		peerDir := filepath.Join(base, "peer")
		r16WriteMarkerModule(t, origDir, filepath.Join(base, "orig-m"), false)
		r16WriteMarkerModule(t, peerDir, filepath.Join(base, "peer-m"), true)

		eng, err := engine.New(origDir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		rep, err := eng.RunTestsInRoot(context.Background(), origDir, gotools.TestRequest{Package: "./...", ModReadonly: true})
		if err != nil || rep == nil || !rep.PassedVerificationGate() {
			t.Fatalf("expected passing RunTestsInRoot, got rep=%+v err=%v", rep, err)
		}
		if cached := eng.LastTestReport(); cached == nil || !cached.PassedVerificationGate() {
			t.Fatalf("expected cached passing report before swap, got %+v", cached)
		}

		if err := os.Rename(origDir, origDir+".was"); err != nil {
			t.Fatalf("move orig: %v", err)
		}
		if err := os.Rename(peerDir, origDir); err != nil {
			t.Fatalf("move peer: %v", err)
		}
		defer func() {
			_ = os.Rename(origDir, peerDir)
			_ = os.Rename(origDir+".was", origDir)
		}()

		if cached := eng.LastTestReport(); cached != nil {
			t.Fatalf("expected LastTestReport() == nil after physical directory swap, got %+v", cached)
		}

		// Legacy SetLastTestReport must also refuse to publish a stale report onto a drifted engine.
		eng.SetLastTestReport(rep)
		if cached := eng.LastTestReport(); cached != nil {
			t.Fatalf("expected SetLastTestReport to refuse caching after physical directory swap, got %+v", cached)
		}
	})

	t.Run("symlink-retarget-invalidates-cached-report", func(t *testing.T) {
		base := t.TempDir()
		origDir := filepath.Join(base, "orig")
		peerDir := filepath.Join(base, "peer")
		alias := filepath.Join(base, "alias")
		r16WriteMarkerModule(t, origDir, filepath.Join(base, "orig-m"), false)
		r16WriteMarkerModule(t, peerDir, filepath.Join(base, "peer-m"), true)
		if err := os.Symlink(origDir, alias); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		eng, err := engine.New(alias, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		rep, err := eng.RunTestsInRoot(context.Background(), alias, gotools.TestRequest{Package: "./...", ModReadonly: true})
		if err != nil || rep == nil || !rep.PassedVerificationGate() {
			t.Fatalf("expected passing RunTestsInRoot via alias, got rep=%+v err=%v", rep, err)
		}
		if cached := eng.LastTestReport(); cached == nil || !cached.PassedVerificationGate() {
			t.Fatalf("expected cached passing report before retarget, got %+v", cached)
		}

		if err := os.Remove(alias); err != nil {
			t.Fatalf("remove alias: %v", err)
		}
		if err := os.Symlink(peerDir, alias); err != nil {
			t.Fatalf("retarget alias: %v", err)
		}
		if cached := eng.LastTestReport(); cached != nil {
			t.Fatalf("expected LastTestReport() == nil after symlink retarget, got %+v", cached)
		}
	})

	t.Run("set-last-tests-with-pin-and-invalidate", func(t *testing.T) {
		base := t.TempDir()
		origDir := filepath.Join(base, "orig")
		peerDir := filepath.Join(base, "peer")
		if err := os.MkdirAll(origDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(peerDir, 0o755); err != nil {
			t.Fatal(err)
		}

		eng, err := engine.New(origDir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		pin, err := CaptureDirIdentityPin(origDir)
		if err != nil {
			t.Fatalf("CaptureDirIdentityPin: %v", err)
		}

		passRep := &gotools.TestReport{Passed: 2, VerifyMode: "disk"}
		if !eng.SetLastTestsWithPin(passRep, pin.RawDir(), pin.CanonPath(), pin.StartRawInfo(), pin.StartCanonInfo()) {
			t.Fatalf("expected SetLastTestsWithPin to succeed while pin is valid")
		}
		if cached := eng.LastTestReport(); cached != passRep {
			t.Fatalf("expected cached report to match passRep, got %+v", cached)
		}

		eng.InvalidateLastTests()
		if cached := eng.LastTestReport(); cached != nil {
			t.Fatalf("expected InvalidateLastTests to clear cache, got %+v", cached)
		}

		// Re-populate with valid pin, then swap directory and verify both LastTestReport and SetLastTestsWithPin fail closed.
		if !eng.SetLastTestsWithPin(passRep, pin.RawDir(), pin.CanonPath(), pin.StartRawInfo(), pin.StartCanonInfo()) {
			t.Fatalf("expected SetLastTestsWithPin to succeed before swap")
		}
		if err := os.Rename(origDir, origDir+".was"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(peerDir, origDir); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = os.Rename(origDir, peerDir)
			_ = os.Rename(origDir+".was", origDir)
		}()

		if cached := eng.LastTestReport(); cached != nil {
			t.Fatalf("expected LastTestReport() == nil after swap, got %+v", cached)
		}
		if eng.SetLastTestsWithPin(passRep, pin.RawDir(), pin.CanonPath(), pin.StartRawInfo(), pin.StartCanonInfo()) {
			t.Fatalf("expected SetLastTestsWithPin to return false when pin drifted")
		}
		if cached := eng.LastTestReport(); cached != nil {
			t.Fatalf("expected cache to remain nil after rejected SetLastTestsWithPin, got %+v", cached)
		}
	})
}

func r17WriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func r17FileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func r17WaitFile(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if r17FileExists(path) {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return r17FileExists(path)
}

func r17WriteHoldingTestModule(t *testing.T, dir, startedFile, allowExitFile, doneFile, sideEffectFile string) {
	t.Helper()
	r17WriteFile(t, filepath.Join(dir, "go.mod"), "module example.com/r17child\n\ngo 1.24\n")
	code := fmt.Sprintf(`package sample

import (
	"os"
	"testing"
	"time"
)

func TestHoldForSignal(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Log("r17-child-ready")
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		if _, err := os.Stat(%q); err == nil {
			if err := os.WriteFile(%q, []byte("wrote-after-release"), 0o600); err != nil {
				t.Error(err)
			}
			_ = os.WriteFile(%q, []byte("done"), 0o600)
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("timed out waiting for release signal")
}
`, startedFile, allowExitFile, sideEffectFile, doneFile)
	r17WriteFile(t, filepath.Join(dir, "hold_test.go"), code)
}

// TestR17ProcessGroupKillsTestChildBeforeReturn verifies P0-4: when a test run
// is canceled or aborted due to physical directory drift or symlink retargeting,
// the entire process group (including compiled `*.test` child binaries) is
// terminated and reaped BEFORE RunChecks/RunTests returns so no orphan child
// can mutate files after locks are released.
func TestR17ProcessGroupKillsTestChildBeforeReturn(t *testing.T) {
	for _, mode := range []string{"stable", "cancel", "engine", "workdir", "snapshot", "gotools", "symlink-retarget"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			origDir := filepath.Join(base, "original")
			peerDir := filepath.Join(base, "alternate")
			started := filepath.Join(base, "started")
			afterReturn := filepath.Join(base, "caller-returned")
			childDone := filepath.Join(base, "child-done")
			peerMarker := filepath.Join(base, "peer-ran")

			entryDir := origDir
			if mode == "symlink-retarget" {
				entryDir = filepath.Join(base, "entry-link")
				if err := os.MkdirAll(origDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(origDir, entryDir); err != nil {
					t.Fatal(err)
				}
			}

			sideEffect := filepath.Join(entryDir, "post-return-write.txt")
			r17WriteHoldingTestModule(t, origDir, started, afterReturn, childDone, sideEffect)
			r16WriteMarkerModule(t, peerDir, peerMarker, false)

			eng, err := engine.New(entryDir, "headless")
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			pin, err := CaptureDirIdentityPin(entryDir)
			if err != nil {
				t.Fatalf("CaptureDirIdentityPin: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			done := make(chan struct{})
			var runErr error
			var rep *gotools.TestReport
			var checkRes CheckResult
			go func() {
				defer close(done)
				switch mode {
				case "gotools":
					rep, runErr = gotools.RunTests(
						gotools.WithTestDirIdentityGuard(ctx, pin.Verify),
						entryDir,
						gotools.TestRequest{Package: "./...", ModReadonly: true},
					)
				case "snapshot":
					rep, runErr = eng.RunTestsWithTempSnapshot(ctx, entryDir, gotools.TestRequest{Package: "./...", ModReadonly: true})
				default:
					req := CheckRequest{
						Root:          entryDir,
						RunTests:      true,
						Package:       "./...",
						InitialDirPin: &pin,
					}
					if mode == "workdir" {
						req.WorktreeDir = entryDir
					}
					checkRes, runErr = RunChecks(ctx, eng, req)
					rep = checkRes.TestReport
				}
			}()

			if !r17WaitFile(started, 12*time.Second) {
				cancel()
				<-done
				t.Fatalf("%s: child test binary never started (err=%v)", mode, runErr)
			}

			switch mode {
			case "stable":
				r17WriteFile(t, afterReturn, "ok")
			case "cancel":
				cancel()
			case "symlink-retarget":
				if err := os.Rename(entryDir, entryDir+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(peerDir, entryDir); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.Rename(origDir, origDir+".bak"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(peerDir, origDir); err != nil {
					t.Fatal(err)
				}
			}

			select {
			case <-done:
			case <-time.After(6 * time.Second):
				r17WriteFile(t, afterReturn, "emergency")
				<-done
				t.Fatalf("%s: caller did not terminate promptly", mode)
			}

			wroteBeforeReturn := r17FileExists(sideEffect)
			if mode != "stable" {
				r17WriteFile(t, afterReturn, "caller-returned")
			}
			childAliveAfterReturn := r17WaitFile(childDone, 500*time.Millisecond)
			wroteAfterReturn := r17FileExists(sideEffect)
			gate := rep != nil && rep.PassedVerificationGate()

			if mode == "stable" {
				if !wroteBeforeReturn || !gate || runErr != nil {
					t.Fatalf("stable control failed: wroteBefore=%v gate=%v err=%v", wroteBeforeReturn, gate, runErr)
				}
				return
			}
			if gate || r17FileExists(peerMarker) {
				t.Fatalf("%s: unexpected pass or replacement run (gate=%v peer=%v err=%v)", mode, gate, r17FileExists(peerMarker), runErr)
			}
			if childAliveAfterReturn || wroteAfterReturn {
				t.Fatalf("%s: orphan test child survived after return! childDone=%v sideEffect=%v", mode, childAliveAfterReturn, wroteAfterReturn)
			}
		})
	}
}

// TestR17WorktreeBranchPinDetectsMidCheckCheckoutAndRestore verifies P0-5:
// DirIdentityPin pins worktree/branch GitDir + HEAD identity across RunChecks,
// pre-start, runtime kernel watching, and post-check so switching to another
// branch (or detached HEAD) — even if restored mid-check — fails closed and
// never executes non-target branch tests, while same-branch commits still pass.
func TestR17WorktreeBranchPinDetectsMidCheckCheckoutAndRestore(t *testing.T) {
	writeBranchModule := func(t *testing.T, dir, marker string, fail bool) {
		t.Helper()
		r17WriteFile(t, filepath.Join(dir, "go.mod"), "module example.com/r17branch\n\ngo 1.24\n")
		code := fmt.Sprintf(`package sample

import (
	"os"
	"testing"
)

func TestBranchMarker(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ran"), 0o600); err != nil {
		t.Fatal(err)
	}
	if %t {
		t.Fatal("intended branch test fails")
	}
}
`, marker, fail)
		r17WriteFile(t, filepath.Join(dir, "branch_test.go"), code)
		r16Git(t, dir, "add", ".")
		r16Git(t, dir, "commit", "-qm", "branch fixture")
	}

	findWT := func(t *testing.T, root, branch string) string {
		t.Helper()
		out := r16Git(t, root, "worktree", "list", "--porcelain")
		for _, block := range strings.Split(out, "\n\n") {
			if strings.Contains(block, "refs/heads/"+branch) {
				for _, line := range strings.Split(block, "\n") {
					if strings.HasPrefix(line, "worktree ") {
						return strings.TrimPrefix(line, "worktree ")
					}
				}
			}
		}
		t.Fatalf("worktree for branch %q not found in:\n%s", branch, out)
		return ""
	}

	for _, tc := range []string{"stable", "switch", "restore", "fallback-switch", "fallback-restore", "detach", "same-branch-ff", "new-branch-switch"} {
		t.Run(tc, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "repo")
			r16InitGitRepo(t, root)
			origMarker := filepath.Join(base, "orig-ran")
			altMarker := filepath.Join(base, "alt-ran")

			writeBranchModule(t, root, origMarker, true)
			r16Git(t, root, "checkout", "-qb", "alt")
			writeBranchModule(t, root, altMarker, false)
			altSHA := r16Git(t, root, "rev-parse", "HEAD")
			r16Git(t, root, "checkout", "-q", "main")

			mode := ModeWorktree
			dirtyPolicy := DirtyPolicyFail
			if strings.HasPrefix(tc, "fallback") {
				mode = ModeNewBranch
				dirtyPolicy = DirtyPolicyUseWorktree
				r17WriteFile(t, filepath.Join(root, "dirty.txt"), "dirty\n")
			} else if tc == "new-branch-switch" {
				mode = ModeNewBranch
			}

			eng, err := engine.New(root, "headless")
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			var mutated atomic.Bool
			res := Run(context.Background(), eng, RunSpec{
				Title:        "r17 branch pin " + tc,
				Prompt:       "work",
				Git:          GitPrepOptions{Mode: mode, BranchName: "task-17", DirtyPolicy: dirtyPolicy, Root: root},
				RunTests:     true,
				TestPackage:  "./...",
				MaxFixRounds: 0,
				RunAITurn:    func(context.Context, string, []ai.ContextAttachment, string) error { return nil },
				OnProgress: func(ev ProgressEvent) {
					if ev.Stage != StageRunningChecks || !mutated.CompareAndSwap(false, true) {
						return
					}
					targetDir := root
					if mode == ModeWorktree || strings.HasPrefix(tc, "fallback") {
						targetDir = findWT(t, root, "task-17")
					}
					switch tc {
					case "stable":
					case "same-branch-ff":
						r16Git(t, targetDir, "merge", "--ff-only", "alt")
					case "detach":
						r16Git(t, targetDir, "checkout", "-q", "--detach", altSHA)
					case "switch", "fallback-switch", "new-branch-switch":
						r16Git(t, targetDir, "checkout", "-q", "alt")
					case "restore", "fallback-restore":
						r16Git(t, targetDir, "checkout", "-q", "alt")
					}
				},
			})

			switch tc {
			case "stable":
				if res.Check.DirIdentityDrifted || res.Check.OK || !r17FileExists(origMarker) || r17FileExists(altMarker) {
					t.Fatalf("stable control unexpected: stage=%s ok=%v drift=%v orig=%v alt=%v err=%v",
						res.Stage, res.Check.OK, res.Check.DirIdentityDrifted, r17FileExists(origMarker), r17FileExists(altMarker), res.Err)
				}
			case "same-branch-ff":
				if res.Check.DirIdentityDrifted || res.Stage != StageReviewReady || !res.Check.OK {
					t.Fatalf("same-branch fast-forward commit should pass without drift: stage=%s ok=%v drift=%v err=%v",
						res.Stage, res.Check.OK, res.Check.DirIdentityDrifted, res.Err)
				}
			default:
				if r17FileExists(altMarker) {
					t.Fatalf("%s: non-target branch alt tests MUST NOT execute!", tc)
				}
				if res.Stage != StageFailed || res.Check.OK || !res.Check.DirIdentityDrifted || !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
					t.Fatalf("%s: expected StageFailed + DirIdentityDrifted + ErrWorkdirIdentityDrifted, got stage=%s ok=%v drift=%v err=%v",
						tc, res.Stage, res.Check.OK, res.Check.DirIdentityDrifted, res.Err)
				}
			}
		})
	}

	t.Run("mid-check-checkout-and-restore-caught-by-head-watch", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "repo")
		r16InitGitRepo(t, root)
		ready := filepath.Join(base, "ready")
		finish := filepath.Join(base, "finish")

		r17WriteFile(t, filepath.Join(root, "go.mod"), "module example.com/r17midhead\n\ngo 1.24\n")
		code := fmt.Sprintf(`package sample

import (
	"os"
	"testing"
	"time"
)

func TestWaitBranchSwap(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); {
		if _, err := os.Stat(%q); err == nil {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timeout")
}
`, ready, finish)
		r17WriteFile(t, filepath.Join(root, "wait_test.go"), code)
		r16Git(t, root, "add", ".")
		r16Git(t, root, "commit", "-qm", "wait test")
		r16Git(t, root, "branch", "alt")

		wtDir := filepath.Join(base, "wt-task17")
		r16Git(t, root, "worktree", "add", "-q", "-b", "task-17", wtDir, "HEAD")

		pin, err := CaptureWorktreeDirIdentityPin(wtDir, "task-17")
		if err != nil {
			t.Fatalf("CaptureWorktreeDirIdentityPin: %v", err)
		}
		if !pin.HasGitIdentityPin() || pin.ExpectedBranch() != "task-17" || pin.GitHeadPath() == "" {
			t.Fatalf("unexpected pin state: hasGit=%v branch=%q head=%q", pin.HasGitIdentityPin(), pin.ExpectedBranch(), pin.GitHeadPath())
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		done := make(chan struct{})
		var checkRes CheckResult
		var runErr error
		go func() {
			defer close(done)
			checkRes, runErr = RunChecks(ctx, nil, CheckRequest{
				RunTests:      true,
				Package:       "./...",
				WorktreeDir:   wtDir,
				InitialDirPin: &pin,
			})
		}()

		if !r17WaitFile(ready, 12*time.Second) {
			cancel()
			<-done
			t.Fatalf("test never signaled ready (err=%v)", runErr)
		}

		// Rapidly checkout alt AND immediately checkout task-17 back!
		r16Git(t, wtDir, "checkout", "-q", "alt")
		r16Git(t, wtDir, "checkout", "-q", "task-17")
		r17WriteFile(t, finish, "ok")

		<-done
		if err := pin.Verify(); err != nil {
			t.Fatalf("expected restored branch to satisfy post-hoc pin.Verify: %v", err)
		}
		if checkRes.OK || !checkRes.DirIdentityDrifted || !errors.Is(runErr, ErrWorkdirIdentityDrifted) {
			t.Fatalf("mid-check branch switch-then-restore MUST fail closed: ok=%v drift=%v err=%v", checkRes.OK, checkRes.DirIdentityDrifted, runErr)
		}
	})

	t.Run("detached-head-pin-enforces-detached", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "repo")
		r16InitGitRepo(t, root)
		wtDir := filepath.Join(base, "wt-detached")
		r16Git(t, root, "worktree", "add", "-q", "--detach", wtDir, "HEAD")

		pin, err := CaptureWorktreeDirIdentityPin(wtDir, "")
		if err != nil {
			t.Fatalf("CaptureWorktreeDirIdentityPin detached: %v", err)
		}
		if !pin.ExpectedDetached() || pin.ExpectedBranch() != "" {
			t.Fatalf("expected detached pin, got detached=%v branch=%q", pin.ExpectedDetached(), pin.ExpectedBranch())
		}
		if err := pin.Verify(); err != nil {
			t.Fatalf("Verify on unchanged detached HEAD failed: %v", err)
		}

		r16Git(t, wtDir, "checkout", "-qb", "switched-branch")
		if err := pin.Verify(); !errors.Is(err, ErrWorkdirIdentityDrifted) {
			t.Fatalf("expected ErrWorkdirIdentityDrifted after leaving detached HEAD, got %v", err)
		}
	})
}

// TestR17SubMillisecondTransientSwapDetectedByKernelEventWatch verifies P1-3:
// OS kernel event watching (kqueue on macOS / inotify on Linux) catches even
// sub-millisecond swap-then-restore (and symlink retarget-then-restore) 10/10
// times while producing zero false positives on normal test file writes.
func TestR17SubMillisecondTransientSwapDetectedByKernelEventWatch(t *testing.T) {
	for _, viaEngine := range []bool{false, true} {
		label := "workdir"
		if viaEngine {
			label = "engine"
		}
		for iter := 0; iter < 5; iter++ {
			t.Run(fmt.Sprintf("%s-brief-%d", label, iter+1), func(t *testing.T) {
				base := t.TempDir()
				origDir := filepath.Join(base, "module")
				peerDir := filepath.Join(base, "other")
				ready := filepath.Join(base, "ready")
				readNow := filepath.Join(base, "read")
				readDone := filepath.Join(base, "result")
				finish := filepath.Join(base, "finish")

				r17WriteFile(t, filepath.Join(origDir, "go.mod"), "module example.com/r17transient\n\ngo 1.24\n")
				r17WriteFile(t, filepath.Join(origDir, "testdata", "value"), "original")
				r17WriteFile(t, filepath.Join(peerDir, "testdata", "value"), "substitute")
				code := fmt.Sprintf(`package sample

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestReadData(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(wd, "testdata", "value")
	wait := func(p string) {
		for until := time.Now().Add(8 * time.Second); time.Now().Before(until); {
			if _, err := os.Stat(p); err == nil {
				return
			}
			runtime.Gosched()
		}
		t.Fatalf("timeout waiting for %%s", p)
	}
	_ = os.WriteFile(%q, []byte("ready"), 0o600)
	wait(%q)
	val, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(%q, val, 0o600)
	wait(%q)
	if string(val) != "substitute" {
		t.Fatal("original value fails")
	}
}
`, ready, readNow, readDone, finish)
				r17WriteFile(t, filepath.Join(origDir, "transient_test.go"), code)

				eng, err := engine.New(origDir, "headless")
				if err != nil {
					t.Fatalf("engine.New: %v", err)
				}
				defer eng.Close()
				eng.ConfigureLSPs(nil)

				pin, err := CaptureDirIdentityPin(origDir)
				if err != nil {
					t.Fatalf("CaptureDirIdentityPin: %v", err)
				}

				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()

				req := CheckRequest{
					Root:          origDir,
					RunTests:      true,
					Package:       "./...",
					InitialDirPin: &pin,
				}
				if !viaEngine {
					req.WorktreeDir = origDir
				}

				done := make(chan struct{})
				var res CheckResult
				var runErr error
				go func() {
					defer close(done)
					res, runErr = RunChecks(ctx, eng, req)
				}()

				if !r17WaitFile(ready, 12*time.Second) {
					cancel()
					<-done
					t.Fatalf("test never reached ready (err=%v)", runErr)
				}

				// Perform an instant sub-millisecond swap-read-restore!
				if err := os.Rename(origDir, origDir+"-orig"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(peerDir, origDir); err != nil {
					t.Fatal(err)
				}
				r17WriteFile(t, readNow, "go")
				for until := time.Now().Add(300 * time.Millisecond); !r17FileExists(readDone) && time.Now().Before(until); {
				}
				if err := os.Rename(origDir, peerDir); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(origDir+"-orig", origDir); err != nil {
					t.Fatal(err)
				}
				r17WriteFile(t, finish, "done")

				<-done
				if res.OK || !res.DirIdentityDrifted || !errors.Is(runErr, ErrWorkdirIdentityDrifted) {
					readVal, _ := os.ReadFile(readDone)
					t.Fatalf("sub-millisecond swap-then-restore MUST be detected! read=%q ok=%v drift=%v err=%v",
						string(readVal), res.OK, res.DirIdentityDrifted, runErr)
				}
			})
		}
	}

	t.Run("stable-internal-test-writes-zero-false-positives", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "stable-mod")
		r17WriteFile(t, filepath.Join(root, "go.mod"), "module example.com/r17stablewrites\n\ngo 1.24\n")
		r17WriteFile(t, filepath.Join(root, "write_test.go"), `package sample

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInternalFileWrites(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(wd, "scratch-sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(sub, "temp.txt")
	if err := os.WriteFile(f, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f, filepath.Join(sub, "renamed.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
}
`)
		eng, err := engine.New(root, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		pin, err := CaptureDirIdentityPin(root)
		if err != nil {
			t.Fatalf("CaptureDirIdentityPin: %v", err)
		}
		res, err := RunChecks(context.Background(), eng, CheckRequest{
			RunVet:        true,
			RunTests:      true,
			Package:       "./...",
			Root:          root,
			InitialDirPin: &pin,
		})
		if err != nil || !res.OK || res.DirIdentityDrifted {
			t.Fatalf("expected stable internal test writes to pass with 0 false positives, got ok=%v drift=%v err=%v summary=%q",
				res.OK, res.DirIdentityDrifted, err, res.Summary)
		}
	})
}

// TestR17TrailingSpaceProjectRootWorksInWorkflowAndWorkspaceRoots verifies P1-4:
// a legitimate project directory with a trailing space (e.g. "app ") works
// cleanly across Engine root resolution, multi-root attachment, symlink aliases,
// and CurrentBranch / NewBranch / Worktree workflows without colliding with a
// sibling "app" directory.
func TestR17TrailingSpaceProjectRootWorksInWorkflowAndWorkspaceRoots(t *testing.T) {
	initModuleRepo := func(t *testing.T, dir, marker string, fail bool) {
		t.Helper()
		r16InitGitRepo(t, dir)
		r17WriteFile(t, filepath.Join(dir, "go.mod"), "module example.com/r17space\n\ngo 1.24\n")
		code := fmt.Sprintf(`package app

import (
	"os"
	"testing"
)

func TestSpaceRoot(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ran"), 0o600); err != nil {
		t.Fatal(err)
	}
	if %t {
		t.Fatal("sibling repo fails")
	}
}
`, marker, fail)
		r17WriteFile(t, filepath.Join(dir, "space_test.go"), code)
		r16Git(t, dir, "add", ".")
		r16Git(t, dir, "commit", "-qm", "module")
	}

	t.Run("workspace-root-resolution-preserves-trailing-space", func(t *testing.T) {
		base := t.TempDir()
		spaceDir := filepath.Join(base, "app ")
		plainDir := filepath.Join(base, "app")
		if err := os.MkdirAll(spaceDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(plainDir, 0o755); err != nil {
			t.Fatal(err)
		}

		// Single root with "app" only MUST NOT accept unmatched "app ".
		engPlain, err := engine.New(plainDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer engPlain.Close()
		engPlain.ConfigureLSPs(nil)
		if _, err := engPlain.ResolveWorkspaceRoot(spaceDir); err == nil {
			t.Fatalf("ResolveWorkspaceRoot(%q) must not trim and match sibling %q", spaceDir, plainDir)
		}

		// Adding "app " as a second root keeps both roots distinct.
		addedRoot, added, err := engPlain.AddWorkspaceRoot(spaceDir)
		if err != nil || !added {
			t.Fatalf("AddWorkspaceRoot(%q) = (%+v, %v, %v)", spaceDir, addedRoot, added, err)
		}
		if addedRoot.Dir != spaceDir {
			t.Fatalf("expected preserved trailing-space Dir %q, got %q", spaceDir, addedRoot.Dir)
		}
		gotSpace, err := engPlain.ResolveWorkspaceRoot(spaceDir)
		if err != nil || gotSpace.Dir != spaceDir {
			t.Fatalf("ResolveWorkspaceRoot(%q) = (%+v, %v)", spaceDir, gotSpace, err)
		}
		gotPlain, err := engPlain.ResolveWorkspaceRoot(plainDir)
		if err != nil || gotPlain.Dir != plainDir {
			t.Fatalf("ResolveWorkspaceRoot(%q) = (%+v, %v)", plainDir, gotPlain, err)
		}
		gotRP, pkg, err := engPlain.ResolveRootAndPackage(spaceDir, "./...")
		if err != nil || gotRP.Dir != spaceDir || pkg != "./..." {
			t.Fatalf("ResolveRootAndPackage(%q) = (%+v, %q, %v)", spaceDir, gotRP, pkg, err)
		}
		gotGitRoot, rel, err := engPlain.ResolveGitTarget(spaceDir, filepath.Join(spaceDir, "go.mod"))
		if err != nil || gotGitRoot.Dir != spaceDir || rel != "go.mod" {
			t.Fatalf("ResolveGitTarget(%q) = (%+v, %q, %v)", spaceDir, gotGitRoot, rel, err)
		}
		if err := engPlain.RemoveWorkspaceRoot(spaceDir); err != nil {
			t.Fatalf("RemoveWorkspaceRoot(%q): %v", spaceDir, err)
		}
		if len(engPlain.WorkspaceRoots()) != 1 || engPlain.WorkspaceRoots()[0].Dir != plainDir {
			t.Fatalf("unexpected remaining roots after removing trailing-space root: %+v", engPlain.WorkspaceRoots())
		}
	})

	for _, tc := range []string{"current", "branch", "worktree", "two-roots", "raw-alias"} {
		t.Run(tc, func(t *testing.T) {
			base := t.TempDir()
			spaceDir := filepath.Join(base, "app ")
			plainDir := filepath.Join(base, "app")
			intendedMark := filepath.Join(base, "intended")
			peerMark := filepath.Join(base, "peer")

			initModuleRepo(t, spaceDir, intendedMark, false)
			initModuleRepo(t, plainDir, peerMark, true)

			entry := spaceDir
			if tc == "raw-alias" {
				entry = filepath.Join(base, "link ")
				if err := os.Symlink(spaceDir, entry); err != nil {
					t.Fatal(err)
				}
			}

			eng, err := engine.New(entry, "headless")
			if err != nil {
				t.Fatalf("engine.New(%q): %v", entry, err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			if tc == "two-roots" {
				if _, added, err := eng.AddWorkspaceRoot(plainDir); err != nil || !added {
					t.Fatalf("AddWorkspaceRoot(plain): added=%v err=%v", added, err)
				}
			}

			pin, err := CaptureDirIdentityPin(entry)
			if err != nil {
				t.Fatalf("CaptureDirIdentityPin(%q): %v", entry, err)
			}

			mode := ModeCurrentBranch
			switch tc {
			case "branch":
				mode = ModeNewBranch
			case "worktree":
				mode = ModeWorktree
			}

			res := Run(context.Background(), eng, RunSpec{
				Title:         "r17 trailing space " + tc,
				Prompt:        "noop",
				InitialDirPin: &pin,
				Git: GitPrepOptions{
					Mode:       mode,
					BranchName: "task17-space",
					Root:       entry,
				},
				RunVet:       true,
				RunTests:     true,
				TestPackage:  "./...",
				MaxFixRounds: 0,
				RunAITurn:    func(context.Context, string, []ai.ContextAttachment, string) error { return nil },
			})

			if res.Err != nil || res.Stage != StageReviewReady || !res.Check.OK || res.Check.DirIdentityDrifted {
				t.Fatalf("%s: expected StageReviewReady + OK on trailing-space project %q, got stage=%s ok=%v drift=%v err=%v summary=%q",
					tc, entry, res.Stage, res.Check.OK, res.Check.DirIdentityDrifted, res.Err, res.Summary)
			}
			if !r17FileExists(intendedMark) {
				t.Fatalf("%s: intended project tests did not run", tc)
			}
			if r17FileExists(peerMark) {
				t.Fatalf("%s: sibling project %q tests MUST NOT run", tc, plainDir)
			}
			if gotPeerBranch := r16Git(t, plainDir, "branch", "--list", "task17-space"); gotPeerBranch != "" {
				t.Fatalf("%s: sibling repo %q must remain untouched, found branch %q", tc, plainDir, gotPeerBranch)
			}
		})
	}
}

func TestR18EngineRunGoCheckVetProcessGroupKillsDescendantsAndPropagatesCancel(t *testing.T) {
	for _, tc := range []string{"cancel", "swap", "control"} {
		t.Run(tc, func(t *testing.T) {
			base := t.TempDir()
			origDir := filepath.Join(base, "repo")
			movedDir := filepath.Join(base, "repo-moved")
			altDir := filepath.Join(base, "repo-alt")
			startMark := filepath.Join(base, "vet.started")
			releaseGate := filepath.Join(base, "vet.release")
			recordFile := filepath.Join(base, "vet-record.txt")
			toolexecBin := filepath.Join(base, "toolexec.sh")

			writeModuleFiles(t, origDir, map[string]string{
				"go.mod": "module example.com/r18vet\n\ngo 1.22\n",
				"a.go":   "package r18vet\n\nfunc V() int { return 1 }\n",
			})
			r16InitGitRepo(t, origDir)

			writeModuleFiles(t, altDir, map[string]string{
				"go.mod": "module example.com/r18vetalt\n\ngo 1.22\n",
				"a.go":   "package r18vetalt\n\nfunc V() int { return 2 }\n",
			})
			r16InitGitRepo(t, altDir)

			wrapper := fmt.Sprintf(`#!/bin/sh
TOOL="$1"
shift
"$TOOL" "$@"
RC=$?
case "$TOOL" in
  *vet)
    if [ ! -f "%s" ]; then
      printf '%%s\n' "$$" > "%s"
      while [ ! -f "%s" ]; do
        sleep 0.01
      done
      printf 'late-write-pid=%%s\n' "$$" > "%s"
    fi
    ;;
esac
exit $RC
`, startMark, startMark, releaseGate, recordFile)
			if err := os.WriteFile(toolexecBin, []byte(wrapper), 0o755); err != nil {
				t.Fatal(err)
			}

			t.Setenv("GOFLAGS", "-toolexec="+toolexecBin)

			eng, err := engine.New(origDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			pin, err := CaptureDirIdentityPin(origDir)
			if err != nil {
				t.Fatal(err)
			}

			done := make(chan RunResult, 1)
			go func() {
				done <- Run(ctx, eng, RunSpec{
					Title:         "r18 vet " + tc,
					Prompt:        "noop",
					InitialDirPin: &pin,
					Git: GitPrepOptions{
						Mode: ModeCurrentBranch,
						Root: origDir,
					},
					RunVet:       true,
					RunTests:     false,
					TestPackage:  "./...",
					MaxFixRounds: 0,
					RunAITurn:    func(context.Context, string, []ai.ContextAttachment, string) error { return nil },
				})
			}()

			deadline := time.Now().Add(10 * time.Second)
			for !r17FileExists(startMark) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if !r17FileExists(startMark) {
				_ = os.WriteFile(releaseGate, []byte("go"), 0o600)
				cancel()
				<-done
				t.Fatalf("%s: vet toolexec wrapper did not start", tc)
			}

			switch tc {
			case "cancel":
				cancel()
			case "swap":
				if err := os.Rename(origDir, movedDir); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(altDir, origDir); err != nil {
					t.Fatal(err)
				}
			case "control":
				if err := os.WriteFile(releaseGate, []byte("go"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			res := <-done
			if tc == "control" {
				if res.Stage != StageReviewReady || !res.Check.OK || res.Err != nil {
					t.Fatalf("control: expected StageReviewReady + OK, got stage=%s ok=%v err=%v", res.Stage, res.Check.OK, res.Err)
				}
				if !r17FileExists(recordFile) {
					t.Fatalf("control: expected vet wrapper record to be written before return")
				}
				return
			}

			// Release gate AFTER workflow.Run returned: any surviving descendant would write recordFile!
			if err := os.WriteFile(releaseGate, []byte("go"), 0o600); err != nil {
				t.Fatal(err)
			}
			time.Sleep(120 * time.Millisecond)
			if r17FileExists(recordFile) {
				raw, _ := os.ReadFile(recordFile)
				t.Fatalf("%s: surviving vet descendant wrote after workflow returned: %q", tc, string(raw))
			}

			if tc == "cancel" {
				if res.Stage != StageCanceled || !errors.Is(res.Err, context.Canceled) {
					t.Fatalf("cancel: expected StageCanceled + context.Canceled (never StageReviewReady), got stage=%s ok=%v err=%v",
						res.Stage, res.Check.OK, res.Err)
				}
			} else {
				if res.Stage != StageFailed || !res.Check.DirIdentityDrifted || !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
					t.Fatalf("swap: expected StageFailed + DirIdentityDrifted, got stage=%s drift=%v err=%v",
						res.Stage, res.Check.DirIdentityDrifted, res.Err)
				}
			}
		})
	}
}

func TestR18CurrentBranchAndKeepCurrentFallbackPinGitBranchAndHEAD(t *testing.T) {
	for _, tc := range []string{"current-switch", "current-restore", "fallback-restore", "non-git-control"} {
		t.Run(tc, func(t *testing.T) {
			base := t.TempDir()
			repoDir := filepath.Join(base, "repo")
			peerMark := filepath.Join(base, "peer.ran")

			if tc == "non-git-control" {
				writeModuleFiles(t, repoDir, map[string]string{
					"go.mod": "module example.com/r18nongit\n\ngo 1.22\n",
					"a_test.go": `package r18nongit

import "testing"

func TestOK(t *testing.T) {}
`,
				})
				eng, err := engine.New(repoDir, "headless")
				if err != nil {
					t.Fatal(err)
				}
				defer eng.Close()
				eng.ConfigureLSPs(nil)

				res := Run(context.Background(), eng, RunSpec{
					Title:        "non-git control",
					Prompt:       "noop",
					Git:          GitPrepOptions{Mode: ModeCurrentBranch, Root: repoDir},
					RunVet:       true,
					RunTests:     true,
					TestPackage:  "./...",
					MaxFixRounds: 0,
					RunAITurn:    func(context.Context, string, []ai.ContextAttachment, string) error { return nil },
				})
				if res.Stage != StageReviewReady || !res.Check.OK || res.Err != nil {
					t.Fatalf("non-git-control: expected StageReviewReady + OK, got stage=%s ok=%v err=%v", res.Stage, res.Check.OK, res.Err)
				}
				return
			}

			writeModuleFiles(t, repoDir, map[string]string{
				"go.mod": "module example.com/r18branch\n\ngo 1.22\n",
				"a_test.go": `package r18branch

import "testing"

func TestMainBranchFails(t *testing.T) {
	t.Fatal("main branch must fail")
}
`,
			})
			r16InitGitRepo(t, repoDir)
			mainBranch := strings.TrimSpace(r16Git(t, repoDir, "rev-parse", "--abbrev-ref", "HEAD"))

			// Create peer branch whose test writes peerMark and passes.
			r16Git(t, repoDir, "checkout", "-b", "peer")
			writeModuleFiles(t, repoDir, map[string]string{
				"a_test.go": fmt.Sprintf(`package r18branch

import (
	"os"
	"testing"
)

func TestPeerBranchPasses(t *testing.T) {
	_ = os.WriteFile(%q, []byte("peer"), 0o600)
}
`, peerMark),
			})
			r16Git(t, repoDir, "add", "-A")
			r16Git(t, repoDir, "commit", "-m", "peer passing test")
			r16Git(t, repoDir, "checkout", mainBranch)

			if tc == "fallback-restore" {
				// Make tree dirty so ModeNewBranch + DirtyPolicyKeepCurrent falls back to current branch!
				if err := os.WriteFile(filepath.Join(repoDir, "dirty.txt"), []byte("dirty\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			eng, err := engine.New(repoDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			mode := ModeCurrentBranch
			var dirtyPol DirtyTreePolicy
			if tc == "fallback-restore" {
				mode = ModeNewBranch
				dirtyPol = DirtyPolicyKeepCurrent
			}

			switched := false
			res := Run(context.Background(), eng, RunSpec{
				Title:  "r18 branch " + tc,
				Prompt: "noop",
				Git: GitPrepOptions{
					Mode:        mode,
					BranchName:  "feat/r18-new",
					DirtyPolicy: dirtyPol,
					Root:        repoDir,
				},
				RunVet:       false,
				RunTests:     true,
				TestPackage:  "./...",
				MaxFixRounds: 0,
				RunAITurn:    func(context.Context, string, []ai.ContextAttachment, string) error { return nil },
				OnProgress: func(ev ProgressEvent) {
					if ev.Stage == StageRunningChecks && !switched {
						switched = true
						r16Git(t, repoDir, "checkout", "peer")
						if tc == "current-restore" || tc == "fallback-restore" {
							// Keep on peer long enough for Gate to catch it; never let peer test pass!
						}
					}
				},
			})
			if tc == "current-restore" || tc == "fallback-restore" {
				r16Git(t, repoDir, "checkout", mainBranch)
			}

			if res.Stage != StageFailed || res.Check.OK || !res.Check.DirIdentityDrifted || !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
				t.Fatalf("%s: expected StageFailed + DirIdentityDrifted, got stage=%s ok=%v drift=%v err=%v",
					tc, res.Stage, res.Check.OK, res.Check.DirIdentityDrifted, res.Err)
			}
			if r17FileExists(peerMark) {
				t.Fatalf("%s: peer branch test MUST NOT have executed!", tc)
			}
			if cached := eng.LastTestReport(); cached != nil && cached.PassedVerificationGate() {
				t.Fatalf("%s: eng.LastTestReport() must not cache passing report", tc)
			}
		})
	}
}

func TestR18MultiRootSelectorResolvesSymlinkDotDotPhysically(t *testing.T) {
	base := t.TempDir()
	dirX := filepath.Join(base, "app")
	dirY := filepath.Join(base, "sub", "app")
	leafY := filepath.Join(base, "sub", "leaf")
	dirYSpace := filepath.Join(base, "sub", "app ")
	dirUnreg := filepath.Join(base, "unregistered")
	markX := filepath.Join(base, "ran-x")
	markY := filepath.Join(base, "ran-y")
	markYSpace := filepath.Join(base, "ran-y-space")

	makeMod := func(dir, modName, mark string) {
		writeModuleFiles(t, dir, map[string]string{
			"go.mod": "module " + modName + "\n\ngo 1.22\n",
			"a_test.go": fmt.Sprintf(`package app

import (
	"os"
	"testing"
)

func TestRun(t *testing.T) {
	_ = os.WriteFile(%q, []byte("ok"), 0o600)
}
`, mark),
		})
	}
	makeMod(dirX, "example.com/modx", markX)
	makeMod(dirY, "example.com/mody", markY)
	makeMod(dirYSpace, "example.com/modyspace", markYSpace)
	if err := os.MkdirAll(leafY, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirUnreg, 0o755); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(base, "link")
	if err := os.Symlink(leafY, link); err != nil {
		t.Fatal(err)
	}
	extLinkInX := filepath.Join(dirX, "link-external")
	if err := os.Symlink(dirUnreg, extLinkInX); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(dirX, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.ConfigureLSPs(nil)
	if _, _, err := eng.AddWorkspaceRoot(dirY); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.AddWorkspaceRoot(dirYSpace); err != nil {
		t.Fatal(err)
	}

	// 1. base/link/../app resolves physically to Y (base/sub/app), NEVER X (base/app).
	rawDotDot := link + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "app"
	rep, err := eng.RunTests(context.Background(), gotools.TestRequest{Root: rawDotDot, Package: "./..."})
	if err != nil || rep == nil || !rep.PassedVerificationGate() {
		t.Fatalf("dotdot RunTests(%q): rep=%+v err=%v", rawDotDot, rep, err)
	}
	if !r17FileExists(markY) || r17FileExists(markX) {
		t.Fatalf("dotdot ran wrong module: ranX=%v ranY=%v", r17FileExists(markX), r17FileExists(markY))
	}

	// 2. Trailing-space variant base/link/../app  resolves physically to dirYSpace.
	rawDotDotSpace := link + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "app "
	repSpace, err := eng.RunTests(context.Background(), gotools.TestRequest{Root: rawDotDotSpace, Package: "./..."})
	if err != nil || repSpace == nil || !repSpace.PassedVerificationGate() {
		t.Fatalf("dotdot-space RunTests(%q): rep=%+v err=%v", rawDotDotSpace, repSpace, err)
	}
	if !r17FileExists(markYSpace) || r17FileExists(markX) {
		t.Fatalf("dotdot-space ran wrong module: ranX=%v ranYSpace=%v", r17FileExists(markX), r17FileExists(markYSpace))
	}

	// 3. Symlink inside X pointing to unregistered external directory MUST be rejected.
	if _, err := eng.ResolveWorkspaceRoot(extLinkInX); err == nil {
		t.Fatalf("expected ResolveWorkspaceRoot(%q) pointing outside registered roots to fail", extLinkInX)
	}
	if _, _, err := eng.ResolveRootAndPackage(extLinkInX, "./..."); err == nil {
		t.Fatalf("expected ResolveRootAndPackage(%q) pointing outside registered roots to fail", extLinkInX)
	}
	if _, _, err := eng.ResolveRootAndPackage("", "./link-external"); err == nil {
		t.Fatalf("expected ResolveRootAndPackage relative ./link-external pointing outside registered roots to fail")
	}
}

func TestR18EngineProfileDirPinWatchAndCacheInvalidation(t *testing.T) {
	base := t.TempDir()
	origDir := filepath.Join(base, "prof-orig")
	movedDir := filepath.Join(base, "prof-moved")
	altDir := filepath.Join(base, "prof-alt")
	startedFile := filepath.Join(base, "bench.started")
	releaseFile := filepath.Join(base, "bench.release")
	lateMark := filepath.Join(origDir, "late-bench-write.txt")

	writeModuleFiles(t, origDir, map[string]string{
		"go.mod": "module example.com/r18prof\n\ngo 1.22\n",
		"bench_test.go": fmt.Sprintf(`package r18prof

import (
	"os"
	"testing"
	"time"
)

func BenchmarkSignal(b *testing.B) {
	if _, err := os.Stat(%q); os.IsNotExist(err) {
		_ = os.WriteFile(%q, []byte("started"), 0o600)
		for {
			if _, err := os.Stat(%q); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = os.WriteFile(%q, []byte("wrote-after-gate"), 0o600)
	}
	for i := 0; i < b.N; i++ {
		_ = i * i
	}
}
`, startedFile, startedFile, releaseFile, lateMark),
	})
	writeModuleFiles(t, altDir, map[string]string{
		"go.mod": "module example.com/r18profalt\n\ngo 1.22\n",
	})

	eng, err := engine.New(origDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.ConfigureLSPs(nil)

	done := make(chan error, 1)
	go func() {
		_, runErr := eng.RunProfile(context.Background(), gotools.ProfileRequest{
			Kind:      "cpu",
			Package:   ".",
			Bench:     "BenchmarkSignal",
			BenchTime: "1x",
		})
		done <- runErr
	}()

	deadline := time.Now().Add(10 * time.Second)
	for !r17FileExists(startedFile) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !r17FileExists(startedFile) {
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		<-done
		t.Fatal("benchmark did not start")
	}

	if err := os.Rename(origDir, movedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(altDir, origDir); err != nil {
		t.Fatal(err)
	}

	profErr := <-done
	if !errors.Is(profErr, gotools.ErrDirIdentityDrifted) {
		t.Fatalf("expected ErrDirIdentityDrifted from RunProfile on mid-run swap, got %v", profErr)
	}
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if r17FileExists(lateMark) {
		t.Fatalf("benchmark process wrote into replacement directory at %s after drift!", lateMark)
	}
	if cached := eng.LastProfileReport(); cached != nil {
		t.Fatalf("expected LastProfileReport() == nil after drift, got %+v", cached)
	}
}

func TestR18MultiHopSymlinkIntermediateSwapDetectedByDirWatch(t *testing.T) {
	base := t.TempDir()
	modOrig := filepath.Join(base, "mod-orig")
	modAlt := filepath.Join(base, "mod-alt")
	middle := filepath.Join(base, "middle")
	entry := filepath.Join(base, "entry")
	if err := os.MkdirAll(modOrig, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(modAlt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(modOrig, middle); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(middle, entry); err != nil {
		t.Fatal(err)
	}

	canonOrig, err := filepath.EvalSymlinks(entry)
	if err != nil {
		t.Fatal(err)
	}
	w, err := gotools.StartDirEventWatch(entry, canonOrig, "")
	if err != nil {
		t.Fatalf("StartDirEventWatch multi-hop: %v", err)
	}
	defer w.Close()

	// Transient sub-millisecond swap-and-restore of the intermediate hop `middle`!
	tmpLink := filepath.Join(base, "middle.tmp")
	if err := os.Symlink(modAlt, tmpLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpLink, middle); err != nil {
		t.Fatal(err)
	}
	restoreLink := filepath.Join(base, "middle.restore")
	if err := os.Symlink(modOrig, restoreLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(restoreLink, middle); err != nil {
		t.Fatal(err)
	}

	select {
	case evErr := <-w.Events():
		if !errors.Is(evErr, gotools.ErrDirIdentityDrifted) {
			t.Fatalf("expected ErrDirIdentityDrifted from intermediate hop swap, got %v", evErr)
		}
	case <-time.After(2 * time.Second):
		if drainErr := w.DrainCheck(); !errors.Is(drainErr, gotools.ErrDirIdentityDrifted) {
			t.Fatalf("DirEventWatch missed transient intermediate symlink hop swap (drainErr=%v)", drainErr)
		}
	}
}

func TestR18SetLastTestReportWithGitPinInvalidatesOnBranchOrWorktreeDrift(t *testing.T) {
	t.Run("branch-switch-after-publish", func(t *testing.T) {
		dir := t.TempDir()
		writeModuleFiles(t, dir, map[string]string{
			"go.mod": "module example.com/r18cache\n\ngo 1.22\n",
			"a.go":   "package r18cache\n",
		})
		r16InitGitRepo(t, dir)
		r16Git(t, dir, "branch", "other-branch")

		eng, err := engine.New(dir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		pin, err := CaptureDirIdentityPin(dir)
		if err != nil {
			t.Fatal(err)
		}
		gitPin, err := pin.WithGitBranchPin("")
		if err != nil {
			t.Fatal(err)
		}
		rep := &gotools.TestReport{Passed: 1}
		if !eng.SetLastTestReportWithGitPin(rep, gitPin.RawDir(), gitPin.CanonPath(), gitPin.StartRawInfo(), gitPin.StartCanonInfo(), gitPin.GitDir(), gitPin.ExpectedBranch(), gitPin.ExpectedDetached(), gitPin.WorktreeInstanceID()) {
			t.Fatal("expected SetLastTestReportWithGitPin to accept valid report")
		}
		if got := eng.LastTestReport(); got == nil || !got.PassedVerificationGate() {
			t.Fatalf("expected cached passing report before branch switch, got %+v", got)
		}

		// Switch branch after publish -> LastTestReport MUST immediately clear and return nil!
		r16Git(t, dir, "checkout", "other-branch")
		if got := eng.LastTestReport(); got != nil {
			t.Fatalf("expected LastTestReport() == nil after post-publish branch switch, got %+v", got)
		}
	})

	t.Run("worktree-replaced-after-publish", func(t *testing.T) {
		base := t.TempDir()
		mainDir := filepath.Join(base, "main")
		wtDir := filepath.Join(base, "wt")
		movedWT := filepath.Join(base, "wt-moved")
		writeModuleFiles(t, mainDir, map[string]string{
			"go.mod": "module example.com/r18wtcache\n\ngo 1.22\n",
			"a.go":   "package r18wtcache\n",
		})
		r16InitGitRepo(t, mainDir)
		r16Git(t, mainDir, "worktree", "add", "-b", "wt-branch", wtDir)

		eng, err := engine.New(mainDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		wtPin, err := CaptureWorktreeDirIdentityPin(wtDir, "wt-branch")
		if err != nil {
			t.Fatal(err)
		}
		rep := &gotools.TestReport{Passed: 1}
		if !eng.SetLastTestReportWithGitPin(rep, wtPin.RawDir(), wtPin.CanonPath(), wtPin.StartRawInfo(), wtPin.StartCanonInfo(), wtPin.GitDir(), wtPin.ExpectedBranch(), wtPin.ExpectedDetached(), wtPin.WorktreeInstanceID()) {
			t.Fatal("expected SetLastTestReportWithGitPin to accept worktree report")
		}
		if got := eng.LastTestReport(); got == nil || !got.PassedVerificationGate() {
			t.Fatalf("expected cached passing worktree report before replacement, got %+v", got)
		}

		// Replace worktree dir with empty dir while mainDir stays untouched!
		if err := os.Rename(wtDir, movedWT); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(wtDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if got := eng.LastTestReport(); got != nil {
			t.Fatalf("expected LastTestReport() == nil after worktree replacement, got %+v", got)
		}
	})
}

// R19 P0-3: Source branch/HEAD changes during StagePreparingGit MUST fail closed
// across ModeNewBranch, ModeWorktree, DirtyPolicyUseWorktree,
// DirtyPolicyStashAndBranch, clean DirtyPolicyKeepCurrent, and detached switches
// with 0 stashes, 0 new branches/worktrees, 0 AI calls, and 0 peer tests.
func TestR19GitPrepFreezesSourceBranchAndBaseCommit(t *testing.T) {
	type tcSpec struct {
		name        string
		mode        ExecutionMode
		dirtyPolicy DirtyTreePolicy
		makeDirty   bool
		switchTo    string // "", "peer", "detached"
		wantPass    bool
	}
	cases := []tcSpec{
		{name: "stable-new-branch", mode: ModeNewBranch, switchTo: "", wantPass: true},
		{name: "new-branch-switch-peer", mode: ModeNewBranch, switchTo: "peer"},
		{name: "worktree-switch-peer", mode: ModeWorktree, switchTo: "peer"},
		{name: "dirty-use-wt-switch-peer", mode: ModeNewBranch, dirtyPolicy: DirtyPolicyUseWorktree, makeDirty: true, switchTo: "peer"},
		{name: "dirty-stash-switch-peer", mode: ModeNewBranch, dirtyPolicy: DirtyPolicyStashAndBranch, makeDirty: true, switchTo: "peer"},
		{name: "clean-keep-current-switch-peer", mode: ModeNewBranch, dirtyPolicy: DirtyPolicyKeepCurrent, switchTo: "peer"},
		{name: "new-branch-switch-detached", mode: ModeNewBranch, switchTo: "detached"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			mainMarker := filepath.Join(t.TempDir(), "ran-main")
			peerMarker := filepath.Join(t.TempDir(), "ran-peer")
			writeModuleFiles(t, repo, map[string]string{
				"go.mod": "module example.com/r19base\n\ngo 1.22\n",
				"val_test.go": fmt.Sprintf(`package r19base
import (
	"os"
	"testing"
)
func TestBranch(t *testing.T) {
	_ = os.WriteFile(%q, []byte("main"), 0o644)
}
`, mainMarker),
			})
			r16InitGitRepo(t, repo)
			mainSHA := strings.TrimSpace(r16Git(t, repo, "rev-parse", "HEAD"))
			r16Git(t, repo, "checkout", "-b", "peer")
			writeModuleFiles(t, repo, map[string]string{
				"val_test.go": fmt.Sprintf(`package r19base
import (
	"os"
	"testing"
)
func TestBranch(t *testing.T) {
	_ = os.WriteFile(%q, []byte("peer"), 0o644)
}
`, peerMarker),
			})
			r16Git(t, repo, "add", ".")
			r16Git(t, repo, "commit", "-m", "peer commit")
			peerSHA := strings.TrimSpace(r16Git(t, repo, "rev-parse", "HEAD"))
			r16Git(t, repo, "checkout", "main")
			if tc.makeDirty {
				if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("local-dirty\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			eng, err := engine.New(repo, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			initPin, err := CaptureGitBaseDirPinIfRepo(repo)
			if err != nil {
				t.Fatalf("CaptureGitBaseDirPinIfRepo: %v", err)
			}
			if initPin.HeadOID() != mainSHA {
				t.Fatalf("HeadOID = %q, want %q", initPin.HeadOID(), mainSHA)
			}

			var aiCalls atomic.Int32
			var switched atomic.Bool
			res := Run(context.Background(), eng, RunSpec{
				Title:         "r19-base-freeze",
				Prompt:        "noop",
				InitialDirPin: &initPin,
				Git: GitPrepOptions{
					Mode:        tc.mode,
					BranchName:  "task19",
					DirtyPolicy: tc.dirtyPolicy,
				},
				RunTests: true,
				RunAITurn: func(ctx context.Context, prompt string, atts []ai.ContextAttachment, workdir string) error {
					aiCalls.Add(1)
					return nil
				},
				OnProgress: func(ev ProgressEvent) {
					if ev.Stage == StagePreparingGit && tc.switchTo != "" && switched.CompareAndSwap(false, true) {
						if tc.switchTo == "peer" {
							r16Git(t, repo, "checkout", "peer")
						} else {
							r16Git(t, repo, "checkout", "--detach", peerSHA)
						}
					}
				},
			})

			if tc.wantPass {
				if res.Stage != StageReviewReady || !res.Check.OK || aiCalls.Load() != 1 {
					t.Fatalf("%s: expected StageReviewReady pass with 1 AI call, got stage=%s ok=%v ai=%d err=%v",
						tc.name, res.Stage, res.Check.OK, aiCalls.Load(), res.Err)
				}
				if _, err := os.Stat(mainMarker); err != nil {
					t.Fatalf("%s: expected main test to run, err=%v", tc.name, err)
				}
				if _, err := os.Stat(peerMarker); !os.IsNotExist(err) {
					t.Fatalf("%s: peer test unexpectedly ran", tc.name)
				}
				return
			}

			if res.Stage != StageFailed || !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
				t.Fatalf("%s: expected StageFailed with ErrWorkdirIdentityDrifted, got stage=%s err=%v", tc.name, res.Stage, res.Err)
			}
			if aiCalls.Load() != 0 {
				t.Fatalf("%s: expected 0 AI calls, got %d", tc.name, aiCalls.Load())
			}
			if _, err := os.Stat(peerMarker); !os.IsNotExist(err) {
				t.Fatalf("%s: peer test ran after source branch switch!", tc.name)
			}
			if stashes := strings.TrimSpace(r16Git(t, repo, "stash", "list")); stashes != "" {
				t.Fatalf("%s: unexpected git stash created: %q", tc.name, stashes)
			}
			if branches := strings.TrimSpace(r16Git(t, repo, "branch", "--list", "task19")); branches != "" {
				t.Fatalf("%s: unexpected branch task19 created: %q", tc.name, branches)
			}
		})
	}
}

// R19 P0-4: GitStage MUST preserve Git's leaf-symlink semantics so staging a
// single symlink inside X pointing to Y (or to a file in Y, or to X itself)
// NEVER expands into staging Y's files or X's whole repository.
func TestR19GitStagePreservesLeafSymlinkAndNeverExpandsToSiblingRepo(t *testing.T) {
	base := t.TempDir()
	repoX := filepath.Join(base, "repoX")
	repoY := filepath.Join(base, "repoY")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{repoX, repoY, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoX, "a.txt"), []byte("a1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoX, "other.txt"), []byte("o1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoY, "note.txt"), []byte("n1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoY, "value.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "ext.txt"), []byte("ext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r16InitGitRepo(t, repoX)
	r16InitGitRepo(t, repoY)

	// Make unstaged edits in BOTH X and Y.
	if err := os.WriteFile(filepath.Join(repoX, "a.txt"), []byte("a2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoX, "other.txt"), []byte("o2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoY, "note.txt"), []byte("n2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoY, "value.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repoY, filepath.Join(repoX, "request-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repoY, "note.txt"), filepath.Join(repoX, "link-to-y-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repoX, filepath.Join(repoX, "link-to-self")); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(repoX, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.ConfigureLSPs(nil)
	if _, _, err := eng.AddWorkspaceRoot(repoY); err != nil {
		t.Fatal(err)
	}

	resetStage := func() {
		r16Git(t, repoX, "reset")
		r16Git(t, repoY, "reset")
	}
	stagedNames := func(dir string) string {
		return strings.TrimSpace(r16Git(t, dir, "diff", "--cached", "--name-only"))
	}

	for _, tc := range []struct {
		name      string
		root      string
		path      string
		wantErr   bool
		wantStagX string
		wantStagY string
	}{
		{name: "relative-symlink-to-Y", path: "request-link", wantStagX: "request-link"},
		{name: "virtual-symlink-to-Y", path: "repoX/request-link", wantStagX: "request-link"},
		{name: "abs-symlink-to-Y", path: filepath.Join(repoX, "request-link"), wantStagX: "request-link"},
		{name: "symlink-to-Y-file", path: "link-to-y-file", wantStagX: "link-to-y-file"},
		{name: "symlink-to-self", path: "link-to-self", wantStagX: "link-to-self"},
		{name: "traverse-symlink-into-Y-rejected", path: "request-link/note.txt", wantErr: true},
		{name: "outside-unregistered-rejected", path: filepath.Join(outside, "ext.txt"), wantErr: true},
		{name: "explicit-cross-root-rejected", root: "repoX", path: "repoY/note.txt", wantErr: true},
		{name: "direct-file-in-X", path: "a.txt", wantStagX: "a.txt"},
		{name: "direct-virtual-file-in-Y", path: "repoY/note.txt", wantStagY: "note.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStage()
			err := eng.GitStage(context.Background(), []string{tc.path}, tc.root)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("%s: expected error, got nil (stagedX=%q stagedY=%q)", tc.name, stagedNames(repoX), stagedNames(repoY))
				}
				if stagedNames(repoX) != "" || stagedNames(repoY) != "" {
					t.Fatalf("%s: rejected stage mutated index: X=%q Y=%q", tc.name, stagedNames(repoX), stagedNames(repoY))
				}
				return
			}
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", tc.name, err)
			}
			if gotX, gotY := stagedNames(repoX), stagedNames(repoY); gotX != tc.wantStagX || gotY != tc.wantStagY {
				t.Fatalf("%s: stagedX=%q stagedY=%q; want X=%q Y=%q", tc.name, gotX, gotY, tc.wantStagX, tc.wantStagY)
			}
		})
	}
}

// R19 P1-4: Trailing-space sibling projects (".../app" vs ".../app ") MUST
// partition into distinct pprof snapshot directories so pruning in one never
// deletes the other's .prof files, and missing .prof files MUST invalidate
// Engine.LastProfileReport() and be pruned from Engine.ProfileHistory().
func TestR19ProfileSnapshotDirIsolatesTrailingSpaceSiblingsAndInvalidatesMissing(t *testing.T) {
	base := t.TempDir()
	appA := filepath.Join(base, "app")
	appSpace := filepath.Join(base, "app ")
	for _, dir := range []string{appA, appSpace} {
		writeModuleFiles(t, dir, map[string]string{
			"go.mod": "module example.com/r19prof\n\ngo 1.22\n",
			"bench_test.go": `package r19prof
import "testing"
func BenchmarkAlloc(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = make([]byte, 256)
	}
}
`,
		})
	}

	engA, err := engine.New(appA, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer engA.Close()
	engA.ConfigureLSPs(nil)

	engSpace, err := engine.New(appSpace, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer engSpace.Close()
	engSpace.ConfigureLSPs(nil)

	repA, err := engA.RunProfile(context.Background(), gotools.ProfileRequest{
		Kind:      "mem",
		Package:   ".",
		Bench:     "BenchmarkAlloc",
		BenchTime: "1x",
	})
	if err != nil || repA == nil || repA.ProfilePath == "" {
		t.Fatalf("engA.RunProfile failed: rep=%+v err=%v", repA, err)
	}
	if _, err := os.Stat(repA.ProfilePath); err != nil {
		t.Fatalf("engA profile missing right after capture: %v", err)
	}

	// Capture 11 snapshots in trailing-space sibling ("app ") to trigger maxProfileSnapshots=10 pruning!
	var spaceDir string
	for i := 0; i < 11; i++ {
		repS, err := engSpace.RunProfile(context.Background(), gotools.ProfileRequest{
			Kind:      "mem",
			Package:   ".",
			Bench:     "BenchmarkAlloc",
			BenchTime: "1x",
		})
		if err != nil || repS == nil || repS.ProfilePath == "" {
			t.Fatalf("engSpace.RunProfile #%d failed: rep=%+v err=%v", i, repS, err)
		}
		spaceDir = filepath.Dir(repS.ProfilePath)
	}

	if filepath.Dir(repA.ProfilePath) == spaceDir {
		t.Fatalf("trailing-space sibling projects shared profile snapshot dir %q", spaceDir)
	}
	if _, err := os.Stat(repA.ProfilePath); err != nil {
		t.Fatalf("app's profile snapshot was pruned by sibling 'app ': %v", err)
	}
	if got := engA.LastProfileReport(); got == nil || got.ProfilePath != repA.ProfilePath {
		t.Fatalf("engA.LastProfileReport() = %+v; want %q", got, repA.ProfilePath)
	}
	if hist := engA.ProfileHistory(); len(hist) != 1 {
		t.Fatalf("engA.ProfileHistory() len = %d; want 1", len(hist))
	}

	// Manually removing the backing .prof file MUST invalidate LastProfileReport and prune ProfileHistory.
	if err := os.Remove(repA.ProfilePath); err != nil {
		t.Fatal(err)
	}
	if got := engA.LastProfileReport(); got != nil {
		t.Fatalf("expected LastProfileReport() == nil after backing .prof removal, got %+v", got)
	}
	if hist := engA.ProfileHistory(); len(hist) != 0 {
		t.Fatalf("expected ProfileHistory() empty after backing .prof removal, got %d entries", len(hist))
	}
}

// R20 P0-4/P0-5/P0-6: ResolveGitStageTargets and Engine.GitStage MUST walk
// parent components physically without lexical folding, check Git index for
// deleted alias-colliding entries, and reject empty/bogus whitespace paths.
func TestR20GitStageRejectsTraversalAliasAndEmptyPaths(t *testing.T) {
	base := t.TempDir()
	repoX := filepath.Join(base, "app")
	repoY := filepath.Join(base, "sibling")
	leafY := filepath.Join(repoY, "leaf")
	if err := os.MkdirAll(repoX, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(leafY, 0o755); err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{
		filepath.Join(repoX, "note.txt"):  "x1\n",
		filepath.Join(repoX, "alias"):     "x-alias-1\n",
		filepath.Join(repoY, "value.txt"): "y1\n",
		filepath.Join(repoY, "note.txt"):  "yn1\n",
		filepath.Join(leafY, "leaf.txt"):  "leaf1\n",
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(leafY, filepath.Join(repoX, "bridge")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repoY, "value.txt"), filepath.Join(repoY, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repoY, filepath.Join(repoX, "sibling")); err != nil {
		t.Fatal(err)
	}
	r16InitGitRepo(t, repoX)
	r16InitGitRepo(t, repoY)

	// Mutate both repos, delete committed X/sibling symlink, and create literal " " file.
	if err := os.WriteFile(filepath.Join(repoX, "note.txt"), []byte("x2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoX, "alias"), []byte("x-alias-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoX, " "), []byte("space\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repoX, "sibling")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoY, "value.txt"), []byte("y2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoY, "note.txt"), []byte("yn2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(repoX, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.ConfigureLSPs(nil)
	if _, _, err := eng.AddWorkspaceRoot(repoY); err != nil {
		t.Fatal(err)
	}

	resetStage := func() {
		r16Git(t, repoX, "reset")
		r16Git(t, repoY, "reset")
	}
	stagedZ := func(dir string) []string {
		cmd := exec.Command("git", "-C", dir, "diff", "--cached", "--name-only", "-z")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git diff --cached -z in %s: %v", dir, err)
		}
		if len(out) == 0 {
			return nil
		}
		parts := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
		return parts
	}

	for _, tc := range []struct {
		name      string
		root      string
		paths     []string
		wantErr   bool
		wantStagX []string
		wantStagY []string
	}{
		{name: "empty-primary", paths: []string{""}, wantErr: true},
		{name: "empty-sibling", root: "sibling", paths: []string{""}, wantErr: true},
		{name: "blank-missing", paths: []string{"   "}, wantErr: true},
		{name: "literal-space-file", paths: []string{" "}, wantStagX: []string{" "}},
		{name: "cross-leaf-filtered", root: "app", paths: []string{"bridge/../alias"}, wantErr: true},
		{name: "cross-leaf-unfiltered", paths: []string{"bridge/../value.txt"}, wantErr: true},
		{name: "cross-abs-dir", paths: []string{repoX + "/bridge/.."}, wantErr: true},
		{name: "deleted-alias-symlink", paths: []string{"sibling"}, wantStagX: []string{"sibling"}},
		{name: "deleted-alias-dotted", paths: []string{"./sibling"}, wantStagX: []string{"sibling"}},
		{name: "virtual-sibling-file", paths: []string{"sibling/value.txt"}, wantStagY: []string{"value.txt"}},
		{name: "explicit-sibling-dot", root: "sibling", paths: []string{"."}, wantStagY: []string{"note.txt", "value.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStage()
			err := eng.GitStage(context.Background(), tc.paths, tc.root)
			gotX, gotY := stagedZ(repoX), stagedZ(repoY)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("%s: expected error, got nil (X=%q Y=%q)", tc.name, gotX, gotY)
				}
				if len(gotX) != 0 || len(gotY) != 0 {
					t.Fatalf("%s: rejected stage mutated index: X=%q Y=%q", tc.name, gotX, gotY)
				}
				return
			}
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", tc.name, err)
			}
			if strings.Join(gotX, "|") != strings.Join(tc.wantStagX, "|") || strings.Join(gotY, "|") != strings.Join(tc.wantStagY, "|") {
				t.Fatalf("%s: staged X=%q Y=%q, want X=%q Y=%q", tc.name, gotX, gotY, tc.wantStagX, tc.wantStagY)
			}
		})
	}
}

// R20 P0-7: Workflow DirIdentityPin MUST probe reftable repositories
// authoritatively (never reading ".invalid" from placeholder HEAD) and freeze
// truly unborn branches across StagePreparingGit.
func TestR20ReftableAndUnbornSourceBranchFrozenAcrossPrep(t *testing.T) {
	t.Run("reftable", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "reftable-repo")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		initCmd := exec.Command("git", "init", "--ref-format=reftable", "-b", "main", dir)
		if out, err := initCmd.CombinedOutput(); err != nil {
			t.Skipf("git init --ref-format=reftable not supported in this environment: %v (%s)", err, string(out))
		}
		r16Git(t, dir, "config", "user.name", "Test")
		r16Git(t, dir, "config", "user.email", "test@example.com")
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/rt\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "rt_test.go"), []byte("package rt\nimport \"testing\"\nfunc TestRT(t *testing.T) {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r16Git(t, dir, "add", ".")
		r16Git(t, dir, "commit", "-m", "main init")
		r16Git(t, dir, "checkout", "-b", "peer")
		if err := os.WriteFile(filepath.Join(dir, "peer.txt"), []byte("peer\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r16Git(t, dir, "add", ".")
		r16Git(t, dir, "commit", "-m", "peer commit")
		r16Git(t, dir, "checkout", "main")

		pin, err := CaptureGitBaseDirPinIfRepo(dir)
		if err != nil {
			t.Fatalf("CaptureGitBaseDirPinIfRepo(reftable): %v", err)
		}
		if pin.ExpectedBranch() != "main" {
			t.Fatalf("reftable ExpectedBranch = %q, want %q", pin.ExpectedBranch(), "main")
		}
		if !pin.HasGitHeadOIDPin() || pin.HeadOID() == "" {
			t.Fatalf("reftable expected frozen commit OID, got has=%v oid=%q", pin.HasGitHeadOIDPin(), pin.HeadOID())
		}
		if err := pin.Verify(); err != nil {
			t.Fatalf("stable reftable Verify failed: %v", err)
		}
		r16Git(t, dir, "checkout", "peer")
		if err := pin.Verify(); !errors.Is(err, ErrWorkdirIdentityDrifted) {
			t.Fatalf("expected ErrWorkdirIdentityDrifted after reftable branch switch, got %v", err)
		}
	})

	t.Run("unborn-frozen-during-prep", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "unborn-repo")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		r16Git(t, dir, "init", "-b", "empty")
		r16Git(t, dir, "config", "user.name", "Test")
		r16Git(t, dir, "config", "user.email", "test@example.com")
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/ub\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		pin, err := CaptureGitBaseDirPinIfRepo(dir)
		if err != nil {
			t.Fatalf("CaptureGitBaseDirPinIfRepo(unborn): %v", err)
		}
		if pin.ExpectedBranch() != "empty" || !pin.ExpectedUnborn() || !pin.HasGitHeadOIDPin() {
			t.Fatalf("unborn pin = (branch=%q unborn=%v hasOIDPin=%v)", pin.ExpectedBranch(), pin.ExpectedUnborn(), pin.HasGitHeadOIDPin())
		}
		if err := pin.Verify(); err != nil {
			t.Fatalf("stable unborn Verify failed: %v", err)
		}

		// Acquiring a commit during preparation MUST fail closed.
		r16Git(t, dir, "add", ".")
		r16Git(t, dir, "commit", "-m", "unexpected peer commit")
		if err := pin.Verify(); !errors.Is(err, ErrWorkdirIdentityDrifted) {
			t.Fatalf("expected ErrWorkdirIdentityDrifted when unborn branch acquired commit during prep, got %v", err)
		}
		// After prep completes (WithoutHeadOIDCheck), commits on the pinned branch are allowed.
		execPin := pin.WithoutHeadOIDCheck()
		if err := execPin.Verify(); err != nil {
			t.Fatalf("execPin after WithoutHeadOIDCheck should allow legitimate first commit: %v", err)
		}
	})
}

// R20 P0-8: Engine.RunBenchmarkSnapshot MUST run inside a guarded process group
// pinned to the physical directory and Git branch, aborting without writing
// output or caching into BenchHistory on directory swap, branch switch, or cancel.
func TestR20BenchmarkSnapshotGuardedAgainstDirSwapBranchSwitchAndCancel(t *testing.T) {
	writeBenchProj := func(dir, pidFile, gateFile, markerFile string) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/benchguard\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		src := fmt.Sprintf(`package benchguard
import (
	"fmt"
	"os"
	"testing"
	"time"
)
func BenchmarkGuarded(b *testing.B) {
	_ = os.WriteFile(%q, []byte(fmt.Sprintf("%%d", os.Getpid())), 0o644)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(%q); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = os.WriteFile(%q, []byte("wrote"), 0o644)
	for i := 0; i < b.N; i++ {
		_ = i * 2
	}
}
`, pidFile, gateFile, markerFile)
		if err := os.WriteFile(filepath.Join(dir, "bench_test.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for _, mode := range []string{"stable", "swap", "branch", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			tmp := t.TempDir()
			appDir := filepath.Join(tmp, "app")
			otherDir := filepath.Join(tmp, "other")
			pidFile := filepath.Join(tmp, "pid.txt")
			gateFile := filepath.Join(tmp, "gate.txt")
			markerFile := filepath.Join(tmp, "marker.txt")
			writeBenchProj(appDir, pidFile, gateFile, markerFile)
			r16InitGitRepo(t, appDir)
			r16Git(t, appDir, "checkout", "-b", "peer")
			r16Git(t, appDir, "checkout", "main")
			if err := os.MkdirAll(otherDir, 0o755); err != nil {
				t.Fatal(err)
			}

			eng, err := engine.New(appDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if mode == "stable" {
				if err := os.WriteFile(gateFile, []byte("go"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			done := make(chan error, 1)
			go func() {
				_, runErr := eng.RunBenchmarkSnapshot(ctx, gotools.BenchRunRequest{
					Package:   ".",
					Bench:     "^BenchmarkGuarded$",
					Count:     1,
					BenchTime: "1x",
					Label:     mode,
				})
				done <- runErr
			}()

			if mode != "stable" {
				deadline := time.Now().Add(15 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(pidFile); err == nil {
						break
					}
					time.Sleep(15 * time.Millisecond)
				}
				if _, err := os.Stat(pidFile); err != nil {
					t.Fatalf("%s: benchmark process did not start", mode)
				}
				switch mode {
				case "swap":
					moved := filepath.Join(tmp, "moved")
					if err := os.Rename(appDir, moved); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(otherDir, appDir); err != nil {
						t.Fatal(err)
					}
				case "branch":
					r16Git(t, appDir, "checkout", "peer")
				case "cancel":
					cancel()
				}
			}

			runErr := <-done
			if mode != "stable" {
				_ = os.WriteFile(gateFile, []byte("go"), 0o644)
				time.Sleep(150 * time.Millisecond)
			}

			if mode == "stable" {
				if runErr != nil {
					t.Fatalf("stable RunBenchmarkSnapshot failed: %v", runErr)
				}
				if len(eng.BenchHistory()) != 1 {
					t.Fatalf("stable BenchHistory len = %d, want 1", len(eng.BenchHistory()))
				}
				return
			}
			if runErr == nil {
				t.Fatalf("%s: expected error, got nil", mode)
			}
			if len(eng.BenchHistory()) != 0 {
				t.Fatalf("%s: failed/drifted snapshot leaked into BenchHistory (%d entries)", mode, len(eng.BenchHistory()))
			}
			if _, statErr := os.Stat(markerFile); statErr == nil {
				t.Fatalf("%s: benchmark process survived guard/cancel and wrote marker", mode)
			}
		})
	}
}

// R21 P0-6: Detached HEAD MUST continue freezing its exact commit OID across
// StagePrep AND StageExecution (ForExecution / WithoutHeadOIDCheck), while
// named branches and unborn branches allow legitimate commits on the SAME
// SymbolicRef after preparation completes.
func TestR21DetachedHEADFrozenAcrossWorkflowExecutionAndUnbornFirstCommit(t *testing.T) {
	writeCommitModule := func(dir, markerPath string) {
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/r21wf\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		src := fmt.Sprintf(`package r21wf
import (
	"os"
	"testing"
)
func TestMarker(t *testing.T) {
	if err := os.WriteFile(%q, []byte("ran"), 0o644); err != nil {
		t.Fatal(err)
	}
}
`, markerPath)
		if err := os.WriteFile(filepath.Join(dir, "wf_test.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	initTwoCommitRepo := func(t *testing.T, dir, refFormat, markerA, markerB string) (oidA, oidB string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("git", "-C", dir, "init", "-q", "-b", "main", "--ref-format="+refFormat)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("git init --ref-format=%s unsupported: %v (%s)", refFormat, err, string(out))
		}
		r16Git(t, dir, "config", "user.name", "Test")
		r16Git(t, dir, "config", "user.email", "test@example.com")
		writeCommitModule(dir, markerA)
		r16Git(t, dir, "add", ".")
		r16Git(t, dir, "commit", "-qm", "commit-a")
		oidA = strings.TrimSpace(r16Git(t, dir, "rev-parse", "HEAD"))

		r16Git(t, dir, "checkout", "-qb", "peer")
		writeCommitModule(dir, markerB)
		r16Git(t, dir, "add", ".")
		r16Git(t, dir, "commit", "-qm", "commit-b")
		oidB = strings.TrimSpace(r16Git(t, dir, "rev-parse", "HEAD"))
		r16Git(t, dir, "checkout", "-q", "main")
		return oidA, oidB
	}

	for _, refFmt := range []string{"files", "reftable"} {
		t.Run(refFmt+"/detached-current-switch-after-ai-rejected", func(t *testing.T) {
			tmp := t.TempDir()
			repo := filepath.Join(tmp, "repo")
			markerA := filepath.Join(tmp, "markerA")
			markerB := filepath.Join(tmp, "markerB")
			oidA, oidB := initTwoCommitRepo(t, repo, refFmt, markerA, markerB)
			r16Git(t, repo, "checkout", "-q", "--detach", oidA)

			pin, err := CaptureGitBaseDirPinIfRepo(repo)
			if err != nil {
				t.Fatalf("CaptureGitBaseDirPinIfRepo: %v", err)
			}
			if !pin.ExpectedDetached() || pin.HeadOID() != oidA || !pin.HasGitHeadOIDPin() {
				t.Fatalf("expected detached OID pin %q, got detached=%v oid=%q has=%v", oidA, pin.ExpectedDetached(), pin.HeadOID(), pin.HasGitHeadOIDPin())
			}
			if execPin := pin.WithoutHeadOIDCheck(); !execPin.ExpectedDetached() || execPin.HeadOID() != oidA || !execPin.HasGitHeadOIDPin() {
				t.Fatalf("WithoutHeadOIDCheck MUST preserve detached OID pin %q, got detached=%v oid=%q has=%v", oidA, execPin.ExpectedDetached(), execPin.HeadOID(), execPin.HasGitHeadOIDPin())
			}

			eng, err := engine.New(repo, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			res := Run(context.Background(), eng, RunSpec{
				Title:         "detached-switch",
				Prompt:        "noop",
				InitialDirPin: &pin,
				Git: GitPrepOptions{
					Mode: ModeCurrentBranch,
					Root: repo,
				},
				RunVet:       false,
				RunTests:     true,
				TestPackage:  ".",
				MaxFixRounds: 0,
				RunAITurn: func(ctx context.Context, _ string, _ []ai.ContextAttachment, _ string) error {
					// Simulate HEAD switching from detached commit A to detached commit B during/after AI turn.
					r16Git(t, repo, "checkout", "-q", "--detach", oidB)
					return nil
				},
			})

			if res.Stage != StageFailed || res.Check.OK || !errors.Is(res.Err, ErrWorkdirIdentityDrifted) {
				t.Fatalf("expected StageFailed with ErrWorkdirIdentityDrifted, got stage=%s ok=%v err=%v", res.Stage, res.Check.OK, res.Err)
			}
			if _, err := os.Stat(markerA); err == nil {
				t.Fatal("markerA should not have been written")
			}
			if _, err := os.Stat(markerB); err == nil {
				t.Fatal("switched detached commit B test MUST NOT execute")
			}
			if pin.WithoutHeadOIDCheck().Verify() == nil {
				t.Fatal("pin.WithoutHeadOIDCheck().Verify() MUST fail after detached A->B")
			}
		})

		t.Run(refFmt+"/detached-worktree-pin-freezes-oid", func(t *testing.T) {
			tmp := t.TempDir()
			repo := filepath.Join(tmp, "repo")
			markerA := filepath.Join(tmp, "markerA")
			markerB := filepath.Join(tmp, "markerB")
			oidA, oidB := initTwoCommitRepo(t, repo, refFmt, markerA, markerB)

			wt := filepath.Join(tmp, "wt-detached")
			r16Git(t, repo, "worktree", "add", "-q", "--detach", wt, oidA)
			wtPin, err := CaptureWorktreeDirIdentityPin(wt, "")
			if err != nil {
				t.Fatalf("CaptureWorktreeDirIdentityPin: %v", err)
			}
			if !wtPin.ExpectedDetached() || wtPin.HeadOID() != oidA {
				t.Fatalf("wtPin detached=%v oid=%q, want true/%q", wtPin.ExpectedDetached(), wtPin.HeadOID(), oidA)
			}
			if err := wtPin.Verify(); err != nil {
				t.Fatalf("wtPin.Verify on A failed: %v", err)
			}
			r16Git(t, wt, "checkout", "-q", "--detach", oidB)
			if err := wtPin.Verify(); !errors.Is(err, ErrWorkdirIdentityDrifted) {
				t.Fatalf("wtPin.Verify MUST reject detached A->B, got %v", err)
			}
		})

		t.Run(refFmt+"/unborn-first-commit-allowed-and-unborn-switch-rejected", func(t *testing.T) {
			tmp := t.TempDir()
			repo := filepath.Join(tmp, "repo")
			markerA := filepath.Join(tmp, "markerA")
			markerB := filepath.Join(tmp, "markerB")
			initTwoCommitRepo(t, repo, refFmt, markerA, markerB)
			r16Git(t, repo, "symbolic-ref", "HEAD", "refs/heads/unborn")

			pin, err := CaptureGitBaseDirPinIfRepo(repo)
			if err != nil {
				t.Fatalf("CaptureGitBaseDirPinIfRepo(unborn): %v", err)
			}
			eng, err := engine.New(repo, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			// Legitimate first commit on the SAME unborn branch during AI turn MUST succeed!
			res := Run(context.Background(), eng, RunSpec{
				Title:         "unborn-first",
				Prompt:        "noop",
				InitialDirPin: &pin,
				Git: GitPrepOptions{
					Mode: ModeCurrentBranch,
					Root: repo,
				},
				RunTests:     true,
				TestPackage:  ".",
				MaxFixRounds: 0,
				RunAITurn: func(ctx context.Context, _ string, _ []ai.ContextAttachment, _ string) error {
					r16Git(t, repo, "commit", "--allow-empty", "-qm", "first")
					return nil
				},
			})
			if res.Stage != StageReviewReady || !res.Check.OK || res.Err != nil {
				t.Fatalf("expected StageReviewReady/Check.OK on unborn first commit, got stage=%s ok=%v err=%v", res.Stage, res.Check.OK, res.Err)
			}
			if _, err := os.Stat(markerA); err != nil {
				t.Fatalf("expected intended test markerA written: %v", err)
			}

			// Switching to a DIFFERENT unborn branch after prep MUST fail closed!
			r16Git(t, repo, "symbolic-ref", "HEAD", "refs/heads/unborn-two")
			pin2, err := CaptureGitBaseDirPinIfRepo(repo)
			if err != nil {
				t.Fatalf("CaptureGitBaseDirPinIfRepo(unborn-two): %v", err)
			}
			res2 := Run(context.Background(), eng, RunSpec{
				Title:         "unborn-switch",
				Prompt:        "noop",
				InitialDirPin: &pin2,
				Git: GitPrepOptions{
					Mode: ModeCurrentBranch,
					Root: repo,
				},
				RunTests:     true,
				TestPackage:  ".",
				MaxFixRounds: 0,
				RunAITurn: func(ctx context.Context, _ string, _ []ai.ContextAttachment, _ string) error {
					r16Git(t, repo, "symbolic-ref", "HEAD", "refs/heads/unborn-other")
					return nil
				},
			})
			if res2.Stage != StageFailed || res2.Check.OK || !errors.Is(res2.Err, ErrWorkdirIdentityDrifted) {
				t.Fatalf("expected unborn switch to fail with ErrWorkdirIdentityDrifted, got stage=%s ok=%v err=%v", res2.Stage, res2.Check.OK, res2.Err)
			}
		})

		t.Run(refFmt+"/named-branch-commit-allowed-after-prep", func(t *testing.T) {
			tmp := t.TempDir()
			repo := filepath.Join(tmp, "repo")
			markerA := filepath.Join(tmp, "markerA")
			markerB := filepath.Join(tmp, "markerB")
			initTwoCommitRepo(t, repo, refFmt, markerA, markerB)

			pin, err := CaptureGitBaseDirPinIfRepo(repo)
			if err != nil {
				t.Fatalf("CaptureGitBaseDirPinIfRepo: %v", err)
			}
			eng, err := engine.New(repo, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)

			res := Run(context.Background(), eng, RunSpec{
				Title:         "named-commit",
				Prompt:        "noop",
				InitialDirPin: &pin,
				Git: GitPrepOptions{
					Mode: ModeCurrentBranch,
					Root: repo,
				},
				RunTests:     true,
				TestPackage:  ".",
				MaxFixRounds: 0,
				RunAITurn: func(ctx context.Context, _ string, _ []ai.ContextAttachment, _ string) error {
					r16Git(t, repo, "commit", "--allow-empty", "-qm", "advance main")
					return nil
				},
			})
			if res.Stage != StageReviewReady || !res.Check.OK || res.Err != nil {
				t.Fatalf("expected named branch commit after prep to succeed, got stage=%s ok=%v err=%v", res.Stage, res.Check.OK, res.Err)
			}
		})
	}
}
