package gotools

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParsePprofRawMultiStackInlinedAndStdlib(t *testing.T) {
	raw := `PeriodType: cpu nanoseconds
Period: 10000000
Time: 2026-12-11 14:31:24.850784 +0800 +08
Duration: 703ms
Samples:
samples/count cpu/nanoseconds
          3   30000000: 1 2 3 4
          2   20000000: 5 3 4
          5   50000000: 6 7 4
Locations
     1: 0x100cbf9cf M=1 compress/flate.NewWriter /usr/local/go/src/compress/flate/deflate.go:827:0 s=826
             compress/gzip.(*Writer).Write /usr/local/go/src/compress/gzip/gzip.go:199:0 s=147
     2: 0x100d00100 M=1 github.com/acme/app/parser.(*Parser).Parse /work/app/parser/parse.go:42:0 s=30
     3: 0x100d00200 M=1 github.com/acme/app/server.Handle /work/app/server/handler.go:88:0 s=70
     4: 0x100d00300 M=1 main.main /work/app/main.go:15:0 s=10
     5: 0x100bd4e2f M=1 runtime.mallocgc /usr/local/go/src/runtime/malloc.go:1131:0 s=1067
     6: 0x100e00100 M=1 slices.SortFunc[[]github.com/acme/app.Item,github.com/acme/app.Item] /usr/local/go/src/slices/zsortanyfunc.go:12:0 s=10
     7: 0x100e00200 M=1 github.com/acme/app/server.SortItems /work/app/server/sort.go:25:0 s=20
Mappings
1: 0x100b58000/0x100e50000/0x0 /tmp/app.test [FN]
`

	fg, err := ParsePprofRaw(raw, false)
	if err != nil {
		t.Fatalf("ParsePprofRaw failed: %v", err)
	}
	if fg.IsDiff {
		t.Fatalf("expected IsDiff=false")
	}
	if fg.SampleType != "cpu/nanoseconds" {
		t.Fatalf("expected SampleType cpu/nanoseconds, got %q", fg.SampleType)
	}
	if fg.SampleUnit != "ns" {
		t.Fatalf("expected SampleUnit ns, got %q", fg.SampleUnit)
	}
	if fg.Total != 100000000 {
		t.Fatalf("expected Total=100000000, got %d", fg.Total)
	}
	// Stack 1: main.main -> server.Handle -> Parser.Parse -> gzip.Write -> flate.NewWriter (depth 5)
	if fg.MaxDepth != 5 {
		t.Fatalf("expected MaxDepth=5, got %d", fg.MaxDepth)
	}

	if len(fg.Root.Children) != 1 || fg.Root.Children[0].Name != "main.main" {
		t.Fatalf("expected single child main.main, got %+v", fg.Root.Children)
	}
	mainNode := fg.Root.Children[0]
	if mainNode.Total != 100000000 || mainNode.Self != 0 || mainNode.IsStdlib {
		t.Fatalf("unexpected mainNode: %+v", mainNode)
	}
	if mainNode.File != "/work/app/main.go" || mainNode.Line != 15 {
		t.Fatalf("unexpected mainNode location: %s:%d", mainNode.File, mainNode.Line)
	}

	// Children of main.main must be deterministically sorted by Name:
	// github.com/acme/app/server.Handle < github.com/acme/app/server.SortItems
	if len(mainNode.Children) != 2 {
		t.Fatalf("expected 2 children of main.main, got %d", len(mainNode.Children))
	}
	handle := mainNode.Children[0]
	sortItems := mainNode.Children[1]
	if handle.Name != "github.com/acme/app/server.Handle" || sortItems.Name != "github.com/acme/app/server.SortItems" {
		t.Fatalf("unexpected sorted children: %q, %q", handle.Name, sortItems.Name)
	}
	if handle.Total != 50000000 || handle.Short != "server.Handle" || handle.Pkg != "github.com/acme/app/server" || handle.IsStdlib {
		t.Fatalf("unexpected handle node: %+v", handle)
	}

	// Verify inlined location 1 expanded outer (gzip.Write) -> inner leaf (flate.NewWriter).
	if len(handle.Children) != 2 {
		t.Fatalf("expected 2 children of handle, got %d", len(handle.Children))
	}
	parserNode := handle.Children[0]
	mallocNode := handle.Children[1]
	if parserNode.Name != "github.com/acme/app/parser.(*Parser).Parse" || parserNode.Total != 30000000 || parserNode.Self != 0 {
		t.Fatalf("unexpected parserNode: %+v", parserNode)
	}
	if mallocNode.Name != "runtime.mallocgc" || mallocNode.Self != 20000000 || mallocNode.Total != 20000000 || !mallocNode.IsStdlib {
		t.Fatalf("unexpected mallocNode: %+v", mallocNode)
	}
	if len(parserNode.Children) != 1 {
		t.Fatalf("expected gzip.Write under parserNode, got %+v", parserNode.Children)
	}
	gzipNode := parserNode.Children[0]
	if gzipNode.Name != "compress/gzip.(*Writer).Write" || gzipNode.Short != "gzip.(*Writer).Write" || gzipNode.Pkg != "compress/gzip" || !gzipNode.IsStdlib {
		t.Fatalf("unexpected gzipNode: %+v", gzipNode)
	}
	if gzipNode.Self != 0 || gzipNode.Total != 30000000 || gzipNode.Line != 199 {
		t.Fatalf("unexpected gzipNode metrics/line: %+v", gzipNode)
	}
	if len(gzipNode.Children) != 1 {
		t.Fatalf("expected flate.NewWriter under gzipNode, got %+v", gzipNode.Children)
	}
	flateNode := gzipNode.Children[0]
	if flateNode.Name != "compress/flate.NewWriter" || flateNode.Self != 30000000 || flateNode.Total != 30000000 || flateNode.Line != 827 || !flateNode.IsStdlib {
		t.Fatalf("unexpected flateNode: %+v", flateNode)
	}

	// Verify generic stdlib frame parsing.
	if len(sortItems.Children) != 1 {
		t.Fatalf("expected 1 child under sortItems, got %d", len(sortItems.Children))
	}
	genericNode := sortItems.Children[0]
	if genericNode.Pkg != "slices" || !genericNode.IsStdlib || !strings.HasPrefix(genericNode.Short, "slices.SortFunc[") {
		t.Fatalf("unexpected generic stdlib node: pkg=%q short=%q isStdlib=%v", genericNode.Pkg, genericNode.Short, genericNode.IsStdlib)
	}
}

func TestParsePprofRawMemDefaultColumnAndLabels(t *testing.T) {
	raw := `PeriodType: space bytes
Period: 524288
Samples:
alloc_objects/count alloc_space/bytes[dflt] inuse_objects/count inuse_space/bytes
          2     671020          0          0: 1 2
                bytes:[270336]
        256     525312        256     525312: 3 2
                bytes:[2048]
Locations
     1: 0x1001 M=1 net/http.(*conn).serve /usr/local/go/src/net/http/server.go:2000:0 s=1900
     2: 0x1002 M=1 main.main /app/main.go:10:0 s=8
     3: 0x1003 M=1 encoding/json.Marshal /usr/local/go/src/encoding/json/encode.go:160:0 s=155
Mappings
1: 0x1000/0x2000/0x0 /tmp/bin [FN]
`

	fg, err := ParsePprofRaw(raw, false)
	if err != nil {
		t.Fatalf("ParsePprofRaw mem failed: %v", err)
	}
	if fg.SampleType != "alloc_space/bytes" || fg.SampleUnit != "bytes" {
		t.Fatalf("expected alloc_space/bytes (bytes), got %q (%q)", fg.SampleType, fg.SampleUnit)
	}
	if fg.Total != 671020+525312 {
		t.Fatalf("expected Total=%d, got %d", 671020+525312, fg.Total)
	}
	mainNode := fg.Root.Children[0]
	if len(mainNode.Children) != 2 {
		t.Fatalf("expected 2 children, got %d", len(mainNode.Children))
	}
	if !mainNode.Children[0].IsStdlib || !mainNode.Children[1].IsStdlib {
		t.Fatalf("expected encoding/json and net/http to be stdlib")
	}
}

func TestParsePprofRawDiffBaseSignedAggregation(t *testing.T) {
	// Simulates real `go tool pprof -diff_base=base.prof -raw curr.prof` where
	// base samples have negative values, `pprof::base:[true]` labels, and distinct location IDs.
	raw := `PeriodType: cpu nanoseconds
Period: 10000000
Samples:
samples/count cpu/nanoseconds
         25  250000000: 1 2
          5   50000000: 3 2
          8   80000000: 4 2
        -10 -100000000: 10 11
                pprof::base:[true]
        -20 -200000000: 12 11
                pprof::base:[true]
         -8  -80000000: 13 11
                pprof::base:[true]
Locations
     1: 0x1001 M=1 example.com/app.SlowerFunc /app/work.go:10:0 s=10
     2: 0x1002 M=1 example.com/app.Run /app/work.go:5:0 s=5
     3: 0x1003 M=1 example.com/app.FasterFunc /app/work.go:20:0 s=20
     4: 0x1004 M=1 example.com/app.UnchangedFunc /app/work.go:30:0 s=30
    10: 0x2001 M=1 example.com/app.SlowerFunc /app/work.go:10:0 s=10
    11: 0x2002 M=1 example.com/app.Run /app/work.go:5:0 s=5
    12: 0x2003 M=1 example.com/app.FasterFunc /app/work.go:20:0 s=20
    13: 0x2004 M=1 example.com/app.UnchangedFunc /app/work.go:30:0 s=30
Mappings
1: 0x1000/0x3000/0x0 /tmp/app.test [FN]
`

	fg, err := ParsePprofRaw(raw, true)
	if err != nil {
		t.Fatalf("ParsePprofRaw diff failed: %v", err)
	}
	if !fg.IsDiff {
		t.Fatalf("expected IsDiff=true")
	}
	if fg.Total != 300000000 {
		t.Fatalf("expected magnitude Total=300000000, got %d", fg.Total)
	}
	if fg.Root.Diff != 0 {
		t.Fatalf("expected net root Diff=0 (+150ms and -150ms cancel), got %d", fg.Root.Diff)
	}
	if len(fg.Root.Children) != 1 {
		t.Fatalf("expected 1 child (Run), got %d", len(fg.Root.Children))
	}
	runNode := fg.Root.Children[0]
	if runNode.Total != 300000000 || runNode.Diff != 0 {
		t.Fatalf("unexpected Run node: total=%d diff=%d", runNode.Total, runNode.Diff)
	}
	// UnchangedFunc cancelled out (+80ms - 80ms = 0) and should be pruned, leaving FasterFunc & SlowerFunc.
	if len(runNode.Children) != 2 {
		t.Fatalf("expected 2 changed children (FasterFunc, SlowerFunc), got %d", len(runNode.Children))
	}
	faster := runNode.Children[0]
	slower := runNode.Children[1]
	if faster.Name != "example.com/app.FasterFunc" || faster.Diff != -150000000 || faster.SelfDiff != -150000000 || faster.Total != 150000000 || faster.Self != 150000000 {
		t.Fatalf("unexpected FasterFunc: %+v", faster)
	}
	if slower.Name != "example.com/app.SlowerFunc" || slower.Diff != 150000000 || slower.SelfDiff != 150000000 || slower.Total != 150000000 || slower.Self != 150000000 {
		t.Fatalf("unexpected SlowerFunc: %+v", slower)
	}
}

func TestSearchFlameMatchTotalNoDoubleCount(t *testing.T) {
	root := &FlameNode{
		Name:  "root",
		Short: "root",
		Total: 100,
		Children: []*FlameNode{
			{
				Name:  "main.main",
				Short: "main.main",
				Total: 100,
				Children: []*FlameNode{
					{
						Name:  "github.com/acme/app/parser.Parse",
						Short: "parser.Parse",
						Pkg:   "github.com/acme/app/parser",
						File:  "/app/parser/parse.go",
						Self:  10,
						Total: 70,
						Children: []*FlameNode{
							{
								Name:  "github.com/acme/app/parser.ParseToken",
								Short: "parser.ParseToken",
								Pkg:   "github.com/acme/app/parser",
								Self:  40,
								Total: 40,
							},
							{
								Name:  "github.com/acme/app/lexer.Next",
								Short: "lexer.Next",
								Pkg:   "github.com/acme/app/lexer",
								Self:  20,
								Total: 20,
							},
						},
					},
					{
						Name:  "github.com/acme/app/http.ParseHeader",
						Short: "http.ParseHeader",
						Pkg:   "github.com/acme/app/http",
						Self:  20,
						Total: 20,
					},
					{
						Name:  "runtime.markroot",
						Short: "runtime.markroot",
						Pkg:   "runtime",
						Self:  10,
						Total: 10,
					},
				},
			},
		},
	}

	// Both parser.Parse (70) and its child parser.ParseToken (40) match "parse",
	// plus sibling http.ParseHeader (20). Non-overlapping total must be 70 + 20 = 90 (NOT 130).
	total, pct := SearchFlameMatchTotal(root, "PARSE")
	if total != 90 || math.Abs(pct-90.0) > 1e-9 {
		t.Fatalf("expected matched=(90, 90.0%%), got (%d, %.2f%%)", total, pct)
	}

	// Querying "root" must NOT match the synthetic root wrapper; only runtime.markroot (10) matches.
	total, pct = SearchFlameMatchTotal(root, "root")
	if total != 10 || math.Abs(pct-10.0) > 1e-9 {
		t.Fatalf("expected matched=(10, 10.0%%) for query 'root', got (%d, %.2f%%)", total, pct)
	}

	// Empty query and nil root return 0, 0.
	if m, p := SearchFlameMatchTotal(root, "   "); m != 0 || p != 0 {
		t.Fatalf("expected (0, 0) for blank query, got (%d, %f)", m, p)
	}
	if m, p := SearchFlameMatchTotal(nil, "parse"); m != 0 || p != 0 {
		t.Fatalf("expected (0, 0) for nil root, got (%d, %f)", m, p)
	}
}

func TestFormatFlameValue(t *testing.T) {
	cases := []struct {
		val  int64
		unit string
		want string
	}{
		{0, "ns", "0ns"},
		{500, "ns", "500ns"},
		{12500, "ns", "12.5us"},
		{12400000, "ns", "12.4ms"},
		{1200000000, "ns", "1.20s"},
		{-12400000, "ns", "-12.4ms"},
		{0, "bytes", "0B"},
		{512, "bytes", "512B"},
		{128 * 1024, "bytes", "128KB"},
		{1536, "bytes", "1.5KB"},
		{4404019, "bytes", "4.2MB"},
		{1342177280, "bytes", "1.25GB"},
		{-4404019, "bytes", "-4.2MB"},
		{0, "count", "0"},
		{42, "count", "42"},
		{1500, "count", "1.5K"},
		{2500000, "count", "2.5M"},
	}
	for _, tc := range cases {
		if got := FormatFlameValue(tc.val, tc.unit); got != tc.want {
			t.Errorf("FormatFlameValue(%d, %q) = %q, want %q", tc.val, tc.unit, got, tc.want)
		}
	}
}

func TestStudentTTwoTailedPReferenceValues(t *testing.T) {
	// Verified two-tailed critical values from standard Student's t-distribution tables.
	cases := []struct {
		tVal  float64
		df    float64
		wantP float64
		tol   float64
	}{
		{0.0, 10, 1.0, 1e-12},
		{1.0, 1, 0.5, 1e-12},
		{12.7062047364, 1, 0.05, 1e-6},
		{4.3026527299, 2, 0.05, 1e-6},
		{2.5705818366, 5, 0.05, 1e-6},
		{2.2281388519, 10, 0.05, 1e-6},
		{3.1692726726, 10, 0.01, 1e-6},
		{2.0422724563, 30, 0.05, 1e-6},
		{1.9839715184, 100, 0.05, 1e-6},
		{1.9599639845, 1e9, 0.05, 1e-6},
	}
	for _, tc := range cases {
		got := studentTTwoTailedP(tc.tVal, tc.df)
		if math.Abs(got-tc.wantP) > tc.tol {
			t.Errorf("studentTTwoTailedP(t=%g, df=%g) = %.10f, want %.10f (tol %g)", tc.tVal, tc.df, got, tc.wantP, tc.tol)
		}
	}
}

func TestParseBenchmarkOutputAndCompareBenchmarks(t *testing.T) {
	baseRaw := `goos: darwin
goarch: arm64
pkg: example.com/bench
cpu: Apple M4
BenchmarkFast-10      	   10000	     100.0 ns/op	     256 B/op	       4 allocs/op
BenchmarkFast-10      	   10000	     101.0 ns/op	     256 B/op	       4 allocs/op
BenchmarkFast-10      	   10000	      99.0 ns/op	     256 B/op	       4 allocs/op
BenchmarkFast-10      	   10000	     100.5 ns/op	     256 B/op	       4 allocs/op
BenchmarkFast-10      	   10000	      99.5 ns/op	     256 B/op	       4 allocs/op
BenchmarkFast-10      	   10000	     100.0 ns/op	     256 B/op	       4 allocs/op
BenchmarkSlow-10      	   10000	     100.0 ns/op	     128 B/op	       2 allocs/op
BenchmarkSlow-10      	   10000	     101.0 ns/op	     128 B/op	       2 allocs/op
BenchmarkSlow-10      	   10000	      99.0 ns/op	     128 B/op	       2 allocs/op
BenchmarkSlow-10      	   10000	     100.5 ns/op	     128 B/op	       2 allocs/op
BenchmarkSlow-10      	   10000	      99.5 ns/op	     128 B/op	       2 allocs/op
BenchmarkSlow-10      	   10000	     100.0 ns/op	     128 B/op	       2 allocs/op
BenchmarkNoisy-10     	   10000	     100.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkNoisy-10     	   10000	     130.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkNoisy-10     	   10000	      85.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkNoisy-10     	   10000	     120.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkNoisy-10     	   10000	      95.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkNoisy-10     	   10000	     110.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkPartial-10   	   10000	      50.0 ns/op	      64 B/op	       1 allocs/op
BenchmarkPartial-10   	   10000	      51.0 ns/op	      64 B/op	       1 allocs/op
BenchmarkSingle-10    	   10000	     200.0 ns/op
PASS
ok  	example.com/bench	1.234s
`

	currRaw := `goos: darwin
goarch: arm64
BenchmarkFast-10      	   10000	      80.0 ns/op	     128 B/op	       4 allocs/op
BenchmarkFast-10      	   10000	      81.0 ns/op	     128 B/op	       4 allocs/op
BenchmarkFast-10      	   10000	      79.0 ns/op	     128 B/op	       4 allocs/op
BenchmarkFast-10      	   10000	      80.5 ns/op	     128 B/op	       4 allocs/op
BenchmarkFast-10      	   10000	      79.5 ns/op	     128 B/op	       4 allocs/op
BenchmarkFast-10      	   10000	      80.0 ns/op	     128 B/op	       4 allocs/op
BenchmarkSlow-10      	   10000	     125.0 ns/op	     128 B/op	       3 allocs/op
BenchmarkSlow-10      	   10000	     124.0 ns/op	     128 B/op	       3 allocs/op
BenchmarkSlow-10      	   10000	     126.0 ns/op	     128 B/op	       3 allocs/op
BenchmarkSlow-10      	   10000	     125.5 ns/op	     128 B/op	       3 allocs/op
BenchmarkSlow-10      	   10000	     124.5 ns/op	     128 B/op	       3 allocs/op
BenchmarkSlow-10      	   10000	     125.0 ns/op	     128 B/op	       3 allocs/op
BenchmarkNoisy-10     	   10000	     105.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkNoisy-10     	   10000	     132.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkNoisy-10     	   10000	      88.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkNoisy-10     	   10000	     118.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkNoisy-10     	   10000	      92.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkNoisy-10     	   10000	     112.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkPartial-10   	   10000	      49.8 ns/op
BenchmarkPartial-10   	   10000	      50.2 ns/op
BenchmarkSingle-10    	   10000	     100.0 ns/op
`

	baseEntries := ParseBenchmarkOutput(baseRaw)
	if len(baseEntries) != 5 {
		t.Fatalf("expected 5 base entries, got %d", len(baseEntries))
	}
	fastNS := baseEntries[0].Metrics["ns/op"]
	if len(fastNS.Samples) != 6 || math.Abs(fastNS.Mean-100.0) > 1e-9 || math.Abs(fastNS.Median-100.0) > 1e-9 || fastNS.StdDev <= 0 {
		t.Fatalf("unexpected BenchmarkFast ns/op stats: %+v", fastNS)
	}
	fastBytes := baseEntries[0].Metrics["B/op"]
	if fastBytes.Median != 256 || fastBytes.StdDev != 0 {
		t.Fatalf("unexpected BenchmarkFast B/op stats: %+v", fastBytes)
	}

	baseSnap := &BenchSnapshot{ID: "base", Label: "baseline", Entries: baseEntries}
	currSnap := &BenchSnapshot{ID: "curr", Label: "after-opt", Entries: ParseBenchmarkOutput(currRaw)}

	rows := CompareBenchmarks(baseSnap, currSnap)
	if len(rows) != 5 {
		t.Fatalf("expected 5 comparison rows, got %d", len(rows))
	}

	findDelta := func(row BenchComparisonRow, metric string) BenchMetricDelta {
		for _, d := range row.Deltas {
			if d.Metric == metric {
				return d
			}
		}
		t.Fatalf("metric %q not found in row %q", metric, row.Name)
		return BenchMetricDelta{}
	}

	// Verify canonical metric ordering: ns/op, B/op, allocs/op.
	if rows[0].Deltas[0].Metric != "ns/op" || rows[0].Deltas[1].Metric != "B/op" || rows[0].Deltas[2].Metric != "allocs/op" {
		t.Fatalf("unexpected metric ordering: %+v", rows[0].Deltas)
	}

	// BenchmarkFast: ns/op -20% (faster, p<0.05), B/op 256->128 zero-variance -50% (faster, p=0), allocs/op 4->4 zero-variance (same, p=1).
	fastNSDelta := findDelta(rows[0], "ns/op")
	if fastNSDelta.Status != "faster" || !fastNSDelta.Significant || fastNSDelta.PValue >= 0.05 || math.Abs(fastNSDelta.DeltaPct-(-20.0)) > 1e-6 {
		t.Fatalf("expected BenchmarkFast ns/op faster -20%%, got %+v", fastNSDelta)
	}
	fastBDelta := findDelta(rows[0], "B/op")
	if fastBDelta.Status != "faster" || !fastBDelta.Significant || fastBDelta.PValue != 0 || math.Abs(fastBDelta.DeltaPct-(-50.0)) > 1e-6 {
		t.Fatalf("expected BenchmarkFast B/op zero-variance faster -50%%, got %+v", fastBDelta)
	}
	fastADelta := findDelta(rows[0], "allocs/op")
	if fastADelta.Status != "same" || fastADelta.Significant || fastADelta.PValue != 1.0 || fastADelta.DeltaPct != 0 {
		t.Fatalf("expected BenchmarkFast allocs/op zero-variance identical same, got %+v", fastADelta)
	}

	// BenchmarkSlow: ns/op +25% (slower, p<0.05), allocs/op 2->3 zero-variance +50% (slower, p=0).
	slowNSDelta := findDelta(rows[1], "ns/op")
	if slowNSDelta.Status != "slower" || !slowNSDelta.Significant || slowNSDelta.PValue >= 0.05 || math.Abs(slowNSDelta.DeltaPct-25.0) > 1e-6 {
		t.Fatalf("expected BenchmarkSlow ns/op slower +25%%, got %+v", slowNSDelta)
	}
	slowADelta := findDelta(rows[1], "allocs/op")
	if slowADelta.Status != "slower" || !slowADelta.Significant || slowADelta.PValue != 0 || math.Abs(slowADelta.DeltaPct-50.0) > 1e-6 {
		t.Fatalf("expected BenchmarkSlow allocs/op slower +50%%, got %+v", slowADelta)
	}

	// BenchmarkNoisy: overlapping noisy distributions -> p >= 0.05 -> same; 0->0 B/op -> same (not NaN/Inf).
	noisyNSDelta := findDelta(rows[2], "ns/op")
	if noisyNSDelta.Status != "same" || noisyNSDelta.Significant || noisyNSDelta.PValue < 0.05 {
		t.Fatalf("expected BenchmarkNoisy ns/op same with p>=0.05, got %+v", noisyNSDelta)
	}
	noisyBDelta := findDelta(rows[2], "B/op")
	if noisyBDelta.Status != "same" || noisyBDelta.DeltaPct != 0 || noisyBDelta.PValue != 1.0 || math.IsNaN(noisyBDelta.DeltaPct) {
		t.Fatalf("expected BenchmarkNoisy 0->0 B/op same, got %+v", noisyBDelta)
	}

	// BenchmarkPartial: B/op and allocs/op missing in curr -> status "na".
	partialBDelta := findDelta(rows[3], "B/op")
	if partialBDelta.Status != "na" || partialBDelta.Significant || partialBDelta.PValue != 1.0 {
		t.Fatalf("expected BenchmarkPartial missing B/op to be na, got %+v", partialBDelta)
	}
	partialADelta := findDelta(rows[3], "allocs/op")
	if partialADelta.Status != "na" || partialADelta.Significant || partialADelta.PValue != 1.0 {
		t.Fatalf("expected BenchmarkPartial missing allocs/op to be na, got %+v", partialADelta)
	}

	// BenchmarkSingle: N=1 < 2 -> p_value == 1.0, significant == false, status == "same".
	singleNSDelta := findDelta(rows[4], "ns/op")
	if singleNSDelta.PValue != 1.0 || singleNSDelta.Significant || singleNSDelta.Status != "same" || math.Abs(singleNSDelta.DeltaPct-(-50.0)) > 1e-6 {
		t.Fatalf("expected BenchmarkSingle N=1 p=1.0 same with -50%% delta, got %+v", singleNSDelta)
	}
}

func TestPruneProfileSnapshotsKeepsTenNewestAndPinned(t *testing.T) {
	dir := t.TempDir()
	baseTime := time.Now().Add(-1 * time.Hour)

	for i := 0; i < 13; i++ {
		name := fmt.Sprintf("20261211-0000%02d.000000000-cpu.prof", i)
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("prof"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	// Add an old pinned snapshot that must survive pruning.
	pinned := filepath.Join(dir, "20261210-000000.000000000-cpu.pinned.prof")
	if err := os.WriteFile(pinned, []byte("pinned"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTS := baseTime.Add(-24 * time.Hour)
	if err := os.Chtimes(pinned, oldTS, oldTS); err != nil {
		t.Fatal(err)
	}

	pruneProfileSnapshots(dir, maxProfileSnapshots)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 10 newest unpinned + 1 pinned = 11 files.
	if len(entries) != 11 {
		t.Fatalf("expected 11 remaining files (10 unpinned + 1 pinned), got %d", len(entries))
	}
	if _, err := os.Stat(pinned); err != nil {
		t.Fatalf("expected pinned snapshot to be preserved: %v", err)
	}
	// Oldest 3 unpinned (00, 01, 02) must be removed; 03..12 must remain.
	for i := 0; i < 3; i++ {
		p := filepath.Join(dir, fmt.Sprintf("20261211-0000%02d.000000000-cpu.prof", i))
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected old snapshot %s to be pruned", p)
		}
	}
	for i := 3; i < 13; i++ {
		p := filepath.Join(dir, fmt.Sprintf("20261211-0000%02d.000000000-cpu.prof", i))
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected recent snapshot %s to remain: %v", p, err)
		}
	}
}

func TestRunProfilePersistsProfPopulatesFlameRootAndSupportsDiffAndBenchstat(t *testing.T) {
	tmpMod := t.TempDir()
	t.Cleanup(func() {
		_ = os.RemoveAll(profileSnapshotDir(tmpMod))
	})

	if err := os.WriteFile(filepath.Join(tmpMod, "go.mod"), []byte("module example.com/proftest\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	benchSrc := `package proftest

import (
	"bytes"
	"compress/gzip"
	"testing"
)

var sink int

func compressPayload(n int) int {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	data := []byte("gode interactive flamegraph and benchstat regression test payload")
	for i := 0; i < n; i++ {
		_, _ = w.Write(data)
	}
	_ = w.Close()
	return buf.Len()
}

func BenchmarkCompress(b *testing.B) {
	for i := 0; i < b.N; i++ {
		sink = compressPayload(10)
	}
}
`
	if err := os.WriteFile(filepath.Join(tmpMod, "work_test.go"), []byte(benchSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. RunProfile (mem profile is fast & deterministic with guaranteed allocation samples).
	rep1, err := RunProfile(ctx, tmpMod, ProfileRequest{
		Kind:      "mem",
		Package:   ".",
		Bench:     "BenchmarkCompress",
		BenchTime: "100ms",
		Label:     "baseline",
	})
	if err != nil {
		t.Fatalf("RunProfile mem #1 failed: %v", err)
	}
	if rep1.ProfilePath == "" {
		t.Fatalf("expected non-empty ProfilePath")
	}
	if info, statErr := os.Stat(rep1.ProfilePath); statErr != nil || info.Size() == 0 {
		t.Fatalf("expected persisted .prof file at %q: err=%v", rep1.ProfilePath, statErr)
	}
	if !strings.HasPrefix(rep1.ProfilePath, profileSnapshotDir(tmpMod)) {
		t.Fatalf("expected ProfilePath %q inside snapshot dir %q", rep1.ProfilePath, profileSnapshotDir(tmpMod))
	}
	if rep1.ID != filepath.Base(rep1.ProfilePath) {
		t.Fatalf("expected ID=%q, got %q", filepath.Base(rep1.ProfilePath), rep1.ID)
	}
	if rep1.Label != "baseline" {
		t.Fatalf("expected Label=baseline, got %q", rep1.Label)
	}
	if rep1.CapturedAt.IsZero() {
		t.Fatalf("expected non-zero CapturedAt")
	}
	if rep1.FlameRoot == nil {
		t.Fatalf("expected FlameRoot to be populated")
	}
	if rep1.FlameRoot.Name != "root" || rep1.FlameRoot.Total <= 0 || len(rep1.FlameRoot.Children) == 0 {
		t.Fatalf("expected populated FlameRoot tree, got name=%q total=%d children=%d", rep1.FlameRoot.Name, rep1.FlameRoot.Total, len(rep1.FlameRoot.Children))
	}

	// 2. Capture a second profile and run BuildProfileDiff against the persisted snapshots.
	rep2, err := RunProfile(ctx, tmpMod, ProfileRequest{
		Kind:      "mem",
		Package:   ".",
		Bench:     "BenchmarkCompress",
		BenchTime: "150ms",
		Label:     "after",
	})
	if err != nil {
		t.Fatalf("RunProfile mem #2 failed: %v", err)
	}
	if rep2.ProfilePath == rep1.ProfilePath {
		t.Fatalf("expected distinct snapshot files for consecutive runs")
	}

	diffFG, err := BuildProfileDiff(ctx, tmpMod, rep1.ProfilePath, rep2.ProfilePath)
	if err != nil {
		t.Fatalf("BuildProfileDiff failed: %v", err)
	}
	if !diffFG.IsDiff || diffFG.Root == nil || diffFG.SampleUnit != "bytes" {
		t.Fatalf("unexpected diff FlameGraph: isDiff=%v root=%v unit=%q", diffFG.IsDiff, diffFG.Root != nil, diffFG.SampleUnit)
	}

	// 3. RunBenchmarkSnapshot & CompareBenchmarks end-to-end.
	snapA, err := RunBenchmarkSnapshot(ctx, tmpMod, BenchRunRequest{
		Package:   ".",
		Bench:     "BenchmarkCompress",
		Count:     3,
		BenchTime: "20ms",
		Label:     "run-a",
	})
	if err != nil {
		t.Fatalf("RunBenchmarkSnapshot failed: %v", err)
	}
	if len(snapA.Entries) != 1 {
		t.Fatalf("expected 1 benchmark entry, got %d (raw:\n%s)", len(snapA.Entries), snapA.Raw)
	}
	if len(snapA.Entries[0].Metrics["ns/op"].Samples) != 3 {
		t.Fatalf("expected 3 ns/op samples, got %d", len(snapA.Entries[0].Metrics["ns/op"].Samples))
	}
	if _, ok := snapA.Entries[0].Metrics["B/op"]; !ok {
		t.Fatalf("expected B/op metric from -benchmem")
	}
	if _, ok := snapA.Entries[0].Metrics["allocs/op"]; !ok {
		t.Fatalf("expected allocs/op metric from -benchmem")
	}
	rows := CompareBenchmarks(snapA, snapA)
	if len(rows) != 1 || rows[0].Deltas[0].Status != "same" {
		t.Fatalf("expected self-comparison to be same, got %+v", rows)
	}
}
