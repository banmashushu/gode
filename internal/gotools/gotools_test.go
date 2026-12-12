package gotools

import (
	"context"
	"testing"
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
