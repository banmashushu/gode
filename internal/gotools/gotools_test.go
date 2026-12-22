package gotools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunTestsAndProfileRejectFlagInjectionAndPathTraversal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	if _, err := RunTests(ctx, dir, TestRequest{Package: "-exec=sh -c echo"}); err == nil {
		t.Fatalf("expected RunTests to reject leading '-' package flag injection")
	}
	if _, err := RunProfile(ctx, dir, ProfileRequest{Kind: "../../../../tmp/pwn", Package: "."}); err == nil {
		t.Fatalf("expected RunProfile to reject non-allowlisted profile kind with path traversal")
	}
	if _, err := RunProfile(ctx, dir, ProfileRequest{Kind: "cpu", Package: "-exec=sh -c echo"}); err == nil {
		t.Fatalf("expected RunProfile to reject leading '-' package flag injection")
	}
	if _, err := RunProfile(ctx, dir, ProfileRequest{URL: "-output=/tmp/pwn"}); err == nil {
		t.Fatalf("expected RunProfile to reject leading '-' pprof URL flag injection")
	}
}

func TestSplitPprofFuncLocationWithSpacesAndInline(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantFn   string
		wantFile string
		wantLine int
	}{
		{
			name:     "unix path with spaces",
			raw:      "example.com/app/pkg.(*Server).Handle /Users/me/My Project/pkg/server.go:142",
			wantFn:   "example.com/app/pkg.(*Server).Handle",
			wantFile: "/Users/me/My Project/pkg/server.go",
			wantLine: 142,
		},
		{
			name:     "unix path with spaces and inline tag",
			raw:      "runtime.mallocgc /Users/me/My  Work  Dir/runtime/malloc.go:1131 (inline)",
			wantFn:   "runtime.mallocgc",
			wantFile: "/Users/me/My  Work  Dir/runtime/malloc.go",
			wantLine: 1131,
		},
		{
			name:     "windows path with spaces",
			raw:      `main.work C:\Users\My User\My Project\main.go:42`,
			wantFn:   "main.work",
			wantFile: `C:\Users\My User\My Project\main.go`,
			wantLine: 42,
		},
		{
			name:     "windows forward slash path with spaces",
			raw:      "main.work D:/My Projects/app/main.go:7",
			wantFn:   "main.work",
			wantFile: "D:/My Projects/app/main.go",
			wantLine: 7,
		},
		{
			name:     "relative path with spaces",
			raw:      "example.com/app.Run pkg/my dir/work.go:18",
			wantFn:   "example.com/app.Run",
			wantFile: "pkg/my dir/work.go",
			wantLine: 18,
		},
		{
			name:     "cpp demangled signature with spaces and spaced path",
			raw:      "std::vector<int, std::allocator<int> >::push_back(int const&) /Users/me/My Project/vec.cc:99",
			wantFn:   "std::vector<int, std::allocator<int> >::push_back(int const&)",
			wantFile: "/Users/me/My Project/vec.cc",
			wantLine: 99,
		},
		{
			name:     "function without file location",
			raw:      "runtime.systemstack",
			wantFn:   "runtime.systemstack",
			wantFile: "",
			wantLine: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fn, file, line := splitPprofFuncLocation(tc.raw)
			if fn != tc.wantFn || file != tc.wantFile || line != tc.wantLine {
				t.Fatalf("splitPprofFuncLocation(%q) = (%q, %q, %d), want (%q, %q, %d)",
					tc.raw, fn, file, line, tc.wantFn, tc.wantFile, tc.wantLine)
			}
		})
	}
}

func TestParsePprofTopLinePreservesSpacedPaths(t *testing.T) {
	line := "  120ms 40.00% 40.00%   150ms 50.00%  example.com/app.Handle /Users/me/My  Spaced  Workspace/pkg/handler.go:88 (inline)"
	got, ok := parsePprofTopLine(line)
	if !ok {
		t.Fatalf("expected parsePprofTopLine to succeed")
	}
	if got.Flat != "120ms" || got.FlatPct != "40.00%" || got.SumPct != "40.00%" || got.Cum != "150ms" || got.CumPct != "50.00%" {
		t.Fatalf("unexpected numeric columns: %+v", got)
	}
	if got.Function != "example.com/app.Handle" || got.File != "/Users/me/My  Spaced  Workspace/pkg/handler.go" || got.Line != 88 {
		t.Fatalf("unexpected parsed function/location: %+v", got)
	}
}

func writeTestFiles(t *testing.T, root string, files map[string]string) {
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

func TestTestReportHasFailure(t *testing.T) {
	var nilRep *TestReport
	if !nilRep.HasFailure() {
		t.Fatalf("expected nil TestReport.HasFailure() == true")
	}
	if (&TestReport{Passed: 2, VerifyMode: "disk"}).HasFailure() {
		t.Fatalf("expected clean passing report HasFailure() == false")
	}
	cases := []struct {
		name string
		rep  *TestReport
	}{
		{"failed case", &TestReport{Failed: 1}},
		{"build err", &TestReport{Passed: 1, BuildErr: "compile error"}},
		{"exit err", &TestReport{Passed: 1, ExitErr: "exit status 1"}},
		{"failed package", &TestReport{Passed: 1, FailedPackages: []string{"example.com/b"}}},
		{"truncated", &TestReport{Passed: 1, Truncated: true}},
		{"non-zero exit code", &TestReport{Passed: 1, ExitCode: 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.rep.HasFailure() {
				t.Fatalf("expected HasFailure() == true for %+v", tc.rep)
			}
		})
	}
}

func TestRunTestsDetectsPackageTestMainFailureAlongsidePassingPackage(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"go.mod": "module example.com/twopkg\n\ngo 1.22\n",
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
	fmt.Println("testmain bootstrap failed")
	os.Exit(1)
}

func TestNeverRuns(t *testing.T) {}
`,
	})

	rep, err := RunTests(context.Background(), dir, TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTests unexpected error: %v", err)
	}
	if !rep.HasFailure() {
		t.Fatalf("expected rep.HasFailure() == true, got %+v", rep)
	}
	if rep.Passed != 1 || rep.Failed != 0 {
		t.Fatalf("expected Passed=1 Failed=0, got Passed=%d Failed=%d", rep.Passed, rep.Failed)
	}
	if len(rep.FailedPackages) == 0 {
		t.Fatalf("expected non-empty FailedPackages, got %+v", rep)
	}
	foundB := false
	for _, p := range rep.FailedPackages {
		if strings.HasSuffix(p, "/pkgb") {
			foundB = true
		}
	}
	if !foundB {
		t.Fatalf("expected pkgb in FailedPackages, got %v", rep.FailedPackages)
	}
	if rep.ExitCode == 0 {
		t.Fatalf("expected non-zero ExitCode, got 0 (report=%+v)", rep)
	}
	if rep.ExitErr == "" {
		t.Fatalf("expected non-empty ExitErr")
	}
	if !strings.Contains(rep.BuildErr, "testmain bootstrap failed") {
		t.Fatalf("expected TestMain output captured in BuildErr, got %q", rep.BuildErr)
	}
	if rep.VerifyMode != "disk" {
		t.Fatalf("expected default VerifyMode=disk, got %q", rep.VerifyMode)
	}
}

func TestRunTestsDetectsBuildErrorAlongsidePassingPackage(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"go.mod": "module example.com/builderr\n\ngo 1.22\n",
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

	rep, err := RunTests(context.Background(), dir, TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTests unexpected error: %v", err)
	}
	if !rep.HasFailure() {
		t.Fatalf("expected rep.HasFailure() == true, got %+v", rep)
	}
	if rep.BuildErr == "" {
		t.Fatalf("expected non-empty BuildErr for compile error in pkgb, got %+v", rep)
	}
	if len(rep.FailedPackages) == 0 {
		t.Fatalf("expected FailedPackages to include pkgb, got %+v", rep)
	}
	if rep.ExitCode == 0 {
		t.Fatalf("expected non-zero ExitCode, got 0")
	}
}

func TestRunTestsNormalFailureKeepsBuildErrEmpty(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"go.mod": "module example.com/normfail\n\ngo 1.22\n",
		"pkga/a_test.go": `package pkga

import "testing"

func TestPassA(t *testing.T) {}
`,
		"pkgb/b_test.go": `package pkgb

import "testing"

func TestFailB(t *testing.T) {
	t.Fatal("boom")
}
`,
	})

	rep, err := RunTests(context.Background(), dir, TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTests unexpected error: %v", err)
	}
	if !rep.HasFailure() {
		t.Fatalf("expected HasFailure() == true")
	}
	if rep.Passed != 1 || rep.Failed != 1 {
		t.Fatalf("expected Passed=1 Failed=1, got Passed=%d Failed=%d", rep.Passed, rep.Failed)
	}
	if rep.BuildErr != "" {
		t.Fatalf("expected empty BuildErr for ordinary test case failure, got %q", rep.BuildErr)
	}
	if len(rep.FailedPackages) != 1 || !strings.HasSuffix(rep.FailedPackages[0], "/pkgb") {
		t.Fatalf("expected FailedPackages=[.../pkgb], got %v", rep.FailedPackages)
	}
	if rep.ExitCode == 0 || rep.ExitErr == "" {
		t.Fatalf("expected non-zero ExitCode and non-empty ExitErr, got code=%d err=%q", rep.ExitCode, rep.ExitErr)
	}
}

func TestRunTestsContextTimeoutAndCancel(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"go.mod": "module example.com/slowpkg\n\ngo 1.22\n",
		"slow/slow_test.go": `package slow

import (
	"testing"
	"time"
)

func TestSlow(t *testing.T) {
	time.Sleep(10 * time.Second)
}
`,
	})

	t.Run("timeout during test run", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		rep, err := RunTests(ctx, dir, TestRequest{Package: "./..."})
		if err == nil {
			t.Fatalf("expected timeout error, got nil (report=%+v)", rep)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if !rep.HasFailure() {
			t.Fatalf("expected rep.HasFailure() == true, got %+v", rep)
		}
		if rep != nil && rep.ExitErr == "" {
			t.Fatalf("expected non-empty ExitErr on timed-out report, got %+v", rep)
		}
	})

	t.Run("already canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rep, err := RunTests(ctx, dir, TestRequest{Package: "./..."})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if !rep.HasFailure() {
			t.Fatalf("expected rep.HasFailure() == true, got %+v", rep)
		}
		if rep == nil || rep.ExitErr == "" {
			t.Fatalf("expected non-nil report with ExitErr, got %+v", rep)
		}
		if rep.EffectiveCommand == "" {
			t.Fatalf("expected EffectiveCommand populated even on canceled run")
		}
	})
}

func TestTestReportPassedVerificationGate(t *testing.T) {
	var nilRep *TestReport
	if nilRep.PassedVerificationGate() {
		t.Fatalf("expected nil report PassedVerificationGate() == false")
	}
	if !(&TestReport{Passed: 1, VerifyMode: "temp_snapshot"}).PassedVerificationGate() {
		t.Fatalf("expected clean passing report PassedVerificationGate() == true")
	}
	blocked := []struct {
		name string
		rep  *TestReport
	}{
		{"zero passed", &TestReport{Passed: 0}},
		{"no tests flag", &TestReport{Passed: 1, NoTests: true}},
		{"snapshot incomplete", &TestReport{Passed: 2, SnapshotIncomplete: true}},
		{"failed case", &TestReport{Passed: 1, Failed: 1}},
		{"build err", &TestReport{Passed: 1, BuildErr: "compile error"}},
		{"truncated", &TestReport{Passed: 1, Truncated: true}},
		{"skipped only", &TestReport{Passed: 0, Skipped: 1, NoTests: true}},
	}
	for _, tc := range blocked {
		t.Run(tc.name, func(t *testing.T) {
			if tc.rep.PassedVerificationGate() {
				t.Fatalf("expected PassedVerificationGate() == false for %+v", tc.rep)
			}
		})
	}
}

func TestRunTestsEmptyPackageMarksNoTestsAndFailsGate(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"go.mod": "module example.com/emptypkg\n\ngo 1.22\n",
		"empty/empty.go": `package empty

func Value() int { return 42 }
`,
	})

	rep, err := RunTests(context.Background(), dir, TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTests unexpected error: %v", err)
	}
	if rep.HasFailure() {
		t.Fatalf("expected HasFailure() == false for [no test files], got %+v", rep)
	}
	if !rep.NoTests {
		t.Fatalf("expected NoTests == true for package with no test files, got %+v", rep)
	}
	if rep.Passed != 0 {
		t.Fatalf("expected Passed == 0, got %d", rep.Passed)
	}
	if rep.PassedVerificationGate() {
		t.Fatalf("expected PassedVerificationGate() == false when NoTests == true, got %+v", rep)
	}
}

func TestRunTestsSkippedOnlyMarksNoTestsAndFailsGate(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"go.mod": "module example.com/skiponly\n\ngo 1.22\n",
		"skipx/skip_test.go": `package skipx

import "testing"

func TestOnlySkipped(t *testing.T) {
	t.Skip("skipped on purpose")
}
`,
	})

	rep, err := RunTests(context.Background(), dir, TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTests unexpected error: %v", err)
	}
	if rep.HasFailure() {
		t.Fatalf("expected HasFailure() == false for skipped-only run, got %+v", rep)
	}
	if rep.Passed != 0 || rep.Skipped != 1 {
		t.Fatalf("expected Passed=0 Skipped=1, got Passed=%d Skipped=%d", rep.Passed, rep.Skipped)
	}
	if !rep.NoTests {
		t.Fatalf("expected NoTests == true for 0 passed / 1 skipped, got %+v", rep)
	}
	if rep.PassedVerificationGate() {
		t.Fatalf("expected PassedVerificationGate() == false for skipped-only run, got %+v", rep)
	}
}

func TestRunTestsRecordsEffectiveCommand(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"go.mod": "module example.com/effcmd\n\ngo 1.22\n",
		"pkga/a_test.go": `package pkga

import "testing"

func TestA(t *testing.T) {}
`,
		"pkgb/b_test.go": `package pkgb

import "testing"

func TestB(t *testing.T) {}
`,
	})

	rep, err := RunTests(context.Background(), dir, TestRequest{
		Packages: []string{"./pkga", "./pkgb"},
	})
	if err != nil {
		t.Fatalf("RunTests unexpected error: %v", err)
	}
	if !rep.PassedVerificationGate() || rep.Passed != 2 {
		t.Fatalf("expected 2 passing tests and gate=true, got %+v", rep)
	}
	want := "go test -json -count=1 ./pkga ./pkgb"
	if rep.EffectiveCommand != want {
		t.Fatalf("EffectiveCommand = %q, want %q", rep.EffectiveCommand, want)
	}

	// Reject shell metacharacters and empty package arguments.
	for _, bad := range [][]string{
		{""},
		{"./pkga", ""},
		{"./pkga; echo pwn"},
		{"./pkga && true"},
		{"-race"},
	} {
		if _, err := RunTests(context.Background(), dir, TestRequest{Packages: bad}); err == nil {
			t.Fatalf("expected RunTests to reject invalid Packages=%v", bad)
		}
	}
}

func TestParseGoTestCommandPreservesAllowedFlagsAndRejectsUnsupported(t *testing.T) {
	t.Run("empty defaults to ./...", func(t *testing.T) {
		flags, pkgs, race, err := ParseGoTestCommand("   ")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(flags) != 0 || race || len(pkgs) != 1 || pkgs[0] != "./..." {
			t.Fatalf("got flags=%v pkgs=%v race=%v, want flags=[] pkgs=[./...] race=false", flags, pkgs, race)
		}
	})

	t.Run("bare validated packages allowed", func(t *testing.T) {
		flags, pkgs, race, err := ParseGoTestCommand("./pkga ./pkgb")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(flags) != 0 || race || len(pkgs) != 2 || pkgs[0] != "./pkga" || pkgs[1] != "./pkgb" {
			t.Fatalf("got flags=%v pkgs=%v race=%v", flags, pkgs, race)
		}
	})

	t.Run("allowlisted flags parsed and canonicalized", func(t *testing.T) {
		raw := `go test -json -mod=readonly -v -short -failfast -count 2 -tags "alpha beta" -run TestAlpha -skip TestNever -timeout 30s -parallel 2 -race .`
		flags, pkgs, race, err := ParseGoTestCommand(raw)
		if err != nil {
			t.Fatalf("ParseGoTestCommand unexpected error: %v", err)
		}
		if !race {
			t.Fatalf("expected race == true")
		}
		if len(pkgs) != 1 || pkgs[0] != "." {
			t.Fatalf("expected pkgs=[.], got %v", pkgs)
		}
		wantFlags := []string{
			"-mod=readonly",
			"-v",
			"-short",
			"-failfast",
			"-count=2",
			"-tags=alpha beta",
			"-run=TestAlpha",
			"-skip=TestNever",
			"-timeout=30s",
			"-parallel=2",
		}
		if strings.Join(flags, "\x00") != strings.Join(wantFlags, "\x00") {
			t.Fatalf("flags = %q, want %q", flags, wantFlags)
		}
	})

	t.Run("unsupported flags and shell syntax explicitly rejected", func(t *testing.T) {
		badCases := []string{
			"go test -exec=sh .",
			"go test -exec sh .",
			"go test -o /tmp/testbin .",
			"go test -coverprofile=/tmp/cov.out .",
			"go test -bench=. .",
			"go test -unknownflag .",
			"go test -json=false .",
			"go test -mod=bogus .",
			"go test -mod",
			"go test -count=-1 .",
			"go test -parallel=0 .",
			"go test -timeout=notaduration .",
			"go test -run [unclosed .",
			"go test -tags= .",
			"go test -tags=-bad .",
			"go vet ./...",
			"go",
			"bash -c 'echo ok'",
			"make test",
			"go test . ; echo pwn",
			"go test . | cat",
			"go test . && true",
			"go test $(id)",
			"go test `id`",
			"go test . > out.txt",
			"go test .\necho pwn",
			`go test -tags "unclosed .`,
		}
		for _, raw := range badCases {
			if flags, pkgs, race, err := ParseGoTestCommand(raw); err == nil {
				t.Fatalf("expected ParseGoTestCommand(%q) to fail, got flags=%v pkgs=%v race=%v", raw, flags, pkgs, race)
			}
		}
	})

	t.Run("RunTests preserves flags in EffectiveCommand and executes them honestly", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFiles(t, dir, map[string]string{
			"go.mod": "module example.com/flagtest\n\ngo 1.22\n",
			"tagged_test.go": `//go:build customtag

package flagtest

import "testing"

func TestTaggedShort(t *testing.T) {
	if !testing.Short() {
		t.Fatal("expected -short flag to be active")
	}
}

func TestOtherSkippedByRun(t *testing.T) {
	t.Fatal("TestOtherSkippedByRun should not execute when -run=TestTaggedShort is set")
}
`,
		})

		flags, pkgs, race, err := ParseGoTestCommand("go test -mod=readonly -v -short -tags=customtag -run=TestTaggedShort .")
		if err != nil {
			t.Fatalf("ParseGoTestCommand: %v", err)
		}
		rep, err := RunTests(context.Background(), dir, TestRequest{
			Packages:   pkgs,
			ExtraFlags: flags,
			Race:       race,
		})
		if err != nil {
			t.Fatalf("RunTests unexpected error: %v", err)
		}
		if !rep.PassedVerificationGate() || rep.Passed != 1 || rep.Failed != 0 {
			t.Fatalf("expected 1 passing test with preserved flags, got %+v", rep)
		}
		wantCmd := "go test -json -mod=readonly -v -short -tags=customtag -run=TestTaggedShort -count=1 ."
		if rep.EffectiveCommand != wantCmd {
			t.Fatalf("EffectiveCommand = %q, want %q", rep.EffectiveCommand, wantCmd)
		}

		// Re-parsing EffectiveCommand must be idempotent (no duplicate -json/-count/-mod).
		flags2, pkgs2, race2, err := ParseGoTestCommand(rep.EffectiveCommand)
		if err != nil {
			t.Fatalf("ParseGoTestCommand(EffectiveCommand): %v", err)
		}
		rep2, err := RunTests(context.Background(), dir, TestRequest{
			Packages:   pkgs2,
			ExtraFlags: flags2,
			Race:       race2,
		})
		if err != nil {
			t.Fatalf("second RunTests: %v", err)
		}
		if rep2.EffectiveCommand != wantCmd {
			t.Fatalf("idempotent EffectiveCommand = %q, want %q", rep2.EffectiveCommand, wantCmd)
		}

		// Direct RunTests calls must also reject unsupported ExtraFlags.
		if _, err := RunTests(context.Background(), dir, TestRequest{
			Packages:   []string{"."},
			ExtraFlags: []string{"-exec=sh"},
		}); err == nil {
			t.Fatalf("expected RunTests to reject unsupported ExtraFlags -exec=sh")
		}
	})
}
