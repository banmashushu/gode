package gotools

import (
	"math"
	"strings"
	"testing"
)

func TestParseBenchmarkOutputMultiPackageNoCollision(t *testing.T) {
	raw := `goos: darwin
goarch: arm64
pkg: example.com/mod/alpha
cpu: Apple M4
BenchmarkWork-8    	   10000	     100.0 ns/op	     128 B/op	       2 allocs/op
BenchmarkWork-8    	   10000	     101.0 ns/op	     128 B/op	       2 allocs/op
BenchmarkWork-8    	   10000	      99.0 ns/op	     128 B/op	       2 allocs/op
PASS
ok  	example.com/mod/alpha	0.412s
goos: darwin
goarch: arm64
pkg: example.com/mod/beta
cpu: Apple M4
BenchmarkWork-8    	   10000	     500.0 ns/op	     512 B/op	       8 allocs/op
BenchmarkWork-8    	   10000	     502.0 ns/op	     512 B/op	       8 allocs/op
BenchmarkWork-8    	   10000	     498.0 ns/op	     512 B/op	       8 allocs/op
PASS
ok  	example.com/mod/beta	0.621s
`

	entries := ParseBenchmarkOutput(raw)
	if len(entries) != 2 {
		t.Fatalf("expected 2 distinct entries for colliding BenchmarkWork-8 across 2 packages, got %d: %+v", len(entries), entries)
	}

	if entries[0].Package != "example.com/mod/alpha" || entries[0].Name != "alpha · BenchmarkWork-8" {
		t.Fatalf("entries[0] = {pkg:%q name:%q}, want alpha", entries[0].Package, entries[0].Name)
	}
	if len(entries[0].Metrics["ns/op"].Samples) != 3 || math.Abs(entries[0].Metrics["ns/op"].Median-100.0) > 1e-9 {
		t.Fatalf("alpha samples merged or wrong: %+v", entries[0].Metrics["ns/op"])
	}

	if entries[1].Package != "example.com/mod/beta" || entries[1].Name != "beta · BenchmarkWork-8" {
		t.Fatalf("entries[1] = {pkg:%q name:%q}, want beta", entries[1].Package, entries[1].Name)
	}
	if len(entries[1].Metrics["ns/op"].Samples) != 3 || math.Abs(entries[1].Metrics["ns/op"].Median-500.0) > 1e-9 {
		t.Fatalf("beta samples merged or wrong: %+v", entries[1].Metrics["ns/op"])
	}

	// Colliding trailing package basenames (service/util vs worker/util) expand to unique suffixes.
	sameTailRaw := `pkg: example.com/service/util
BenchmarkHash-8    1000    10.0 ns/op
pkg: example.com/worker/util
BenchmarkHash-8    1000    50.0 ns/op
`
	sameTail := ParseBenchmarkOutput(sameTailRaw)
	if len(sameTail) != 2 || sameTail[0].Name != "service/util · BenchmarkHash-8" || sameTail[1].Name != "worker/util · BenchmarkHash-8" {
		t.Fatalf("unexpected suffix disambiguation: %+v", sameTail)
	}

	// Single-package output without pkg: preserves bare benchmark name for backward compatibility.
	singleRaw := "BenchmarkSolo-8   1000   42.0 ns/op\nBenchmarkSolo-8   1000   44.0 ns/op\n"
	single := ParseBenchmarkOutput(singleRaw)
	if len(single) != 1 || single[0].Package != "" || single[0].Name != "BenchmarkSolo-8" {
		t.Fatalf("single-package backward compatibility broken: %+v", single)
	}
}

func TestCompareBenchmarksMultiPackage(t *testing.T) {
	baseRaw := strings.Join([]string{
		"pkg: example.com/mod/alpha",
		"BenchmarkWork-8   10000   100.0 ns/op   128 B/op   2 allocs/op",
		"BenchmarkWork-8   10000   101.0 ns/op   128 B/op   2 allocs/op",
		"BenchmarkWork-8   10000    99.0 ns/op   128 B/op   2 allocs/op",
		"BenchmarkWork-8   10000   100.5 ns/op   128 B/op   2 allocs/op",
		"BenchmarkWork-8   10000    99.5 ns/op   128 B/op   2 allocs/op",
		"BenchmarkWork-8   10000   100.0 ns/op   128 B/op   2 allocs/op",
		"pkg: example.com/mod/beta",
		"BenchmarkWork-8   10000   500.0 ns/op   512 B/op   8 allocs/op",
		"BenchmarkWork-8   10000   501.0 ns/op   512 B/op   8 allocs/op",
		"BenchmarkWork-8   10000   499.0 ns/op   512 B/op   8 allocs/op",
		"BenchmarkWork-8   10000   500.5 ns/op   512 B/op   8 allocs/op",
		"BenchmarkWork-8   10000   499.5 ns/op   512 B/op   8 allocs/op",
		"BenchmarkWork-8   10000   500.0 ns/op   512 B/op   8 allocs/op",
	}, "\n")

	currRaw := strings.Join([]string{
		"pkg: example.com/mod/alpha",
		"BenchmarkWork-8   10000    70.0 ns/op   128 B/op   2 allocs/op",
		"BenchmarkWork-8   10000    71.0 ns/op   128 B/op   2 allocs/op",
		"BenchmarkWork-8   10000    69.0 ns/op   128 B/op   2 allocs/op",
		"BenchmarkWork-8   10000    70.5 ns/op   128 B/op   2 allocs/op",
		"BenchmarkWork-8   10000    69.5 ns/op   128 B/op   2 allocs/op",
		"BenchmarkWork-8   10000    70.0 ns/op   128 B/op   2 allocs/op",
		"pkg: example.com/mod/beta",
		"BenchmarkWork-8   10000   700.0 ns/op   512 B/op   8 allocs/op",
		"BenchmarkWork-8   10000   701.0 ns/op   512 B/op   8 allocs/op",
		"BenchmarkWork-8   10000   699.0 ns/op   512 B/op   8 allocs/op",
		"BenchmarkWork-8   10000   700.5 ns/op   512 B/op   8 allocs/op",
		"BenchmarkWork-8   10000   699.5 ns/op   512 B/op   8 allocs/op",
		"BenchmarkWork-8   10000   700.0 ns/op   512 B/op   8 allocs/op",
	}, "\n")

	baseSnap := &BenchSnapshot{ID: "base", Entries: ParseBenchmarkOutput(baseRaw)}
	currSnap := &BenchSnapshot{ID: "curr", Entries: ParseBenchmarkOutput(currRaw)}

	rows := CompareBenchmarks(baseSnap, currSnap)
	if len(rows) != 2 {
		t.Fatalf("expected 2 multi-package comparison rows, got %d: %+v", len(rows), rows)
	}
	if rows[0].Package != "example.com/mod/alpha" || rows[0].Name != "alpha · BenchmarkWork-8" ||
		rows[0].Deltas[0].Status != "faster" || math.Abs(rows[0].Deltas[0].DeltaPct-(-30.0)) > 1e-6 {
		t.Fatalf("unexpected alpha row: %+v", rows[0])
	}
	if rows[1].Package != "example.com/mod/beta" || rows[1].Name != "beta · BenchmarkWork-8" ||
		rows[1].Deltas[0].Status != "slower" || math.Abs(rows[1].Deltas[0].DeltaPct-40.0) > 1e-6 {
		t.Fatalf("unexpected beta row: %+v", rows[1])
	}

	// Comparing multi-package base against single-package curr (alpha only) matches alpha cleanly and marks beta na.
	alphaOnlyCurr := &BenchSnapshot{
		ID: "curr-alpha",
		Entries: ParseBenchmarkOutput(strings.Join([]string{
			"pkg: example.com/mod/alpha",
			"BenchmarkWork-8   10000   70.0 ns/op   128 B/op   2 allocs/op",
			"BenchmarkWork-8   10000   71.0 ns/op   128 B/op   2 allocs/op",
			"BenchmarkWork-8   10000   69.0 ns/op   128 B/op   2 allocs/op",
			"BenchmarkWork-8   10000   70.5 ns/op   128 B/op   2 allocs/op",
			"BenchmarkWork-8   10000   69.5 ns/op   128 B/op   2 allocs/op",
			"BenchmarkWork-8   10000   70.0 ns/op   128 B/op   2 allocs/op",
		}, "\n")),
	}
	partialRows := CompareBenchmarks(baseSnap, alphaOnlyCurr)
	if len(partialRows) != 2 {
		t.Fatalf("expected 2 rows for partial package comparison, got %d", len(partialRows))
	}
	if partialRows[0].Deltas[0].Status != "faster" || partialRows[1].Deltas[0].Status != "na" {
		t.Fatalf("unexpected partial package comparison: %+v", partialRows)
	}
}

func TestMannWhitneyUExactAndTiesReferenceValues(t *testing.T) {
	// Exact two-tailed p-values without ties from standard Mann-Whitney U tables.
	cases := []struct {
		name  string
		a     []float64
		b     []float64
		wantP float64
		tol   float64
	}{
		{
			name:  "n=3 vs 3 separated (2/20 = 0.10)",
			a:     []float64{10, 11, 12},
			b:     []float64{1, 2, 3},
			wantP: 2.0 / 20.0,
			tol:   1e-12,
		},
		{
			name:  "n=4 vs 4 separated (2/70)",
			a:     []float64{10, 11, 12, 13},
			b:     []float64{1, 2, 3, 4},
			wantP: 2.0 / 70.0,
			tol:   1e-12,
		},
		{
			name:  "n=5 vs 5 separated (2/252)",
			a:     []float64{10, 11, 12, 13, 14},
			b:     []float64{1, 2, 3, 4, 5},
			wantP: 2.0 / 252.0,
			tol:   1e-12,
		},
		{
			name:  "n=6 vs 6 separated (2/924)",
			a:     []float64{10, 11, 12, 13, 14, 15},
			b:     []float64{1, 2, 3, 4, 5, 6},
			wantP: 2.0 / 924.0,
			tol:   1e-12,
		},
		{
			name:  "n=6 vs 6 U=5 (2*19/924)",
			a:     []float64{4, 7, 8, 10, 11, 12}, // ranks 4,7,8,10,11,12 -> R1=52, U1=31, U2=5
			b:     []float64{1, 2, 3, 5, 6, 9},
			wantP: 38.0 / 924.0,
			tol:   1e-12,
		},
		{
			name:  "identical overlapping distributions with ties",
			a:     []float64{10, 20, 30, 40, 50, 60},
			b:     []float64{10, 20, 30, 40, 50, 60},
			wantP: 1.0,
			tol:   1e-12,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mannWhitneyUPValue(tc.a, tc.b)
			if math.Abs(got-tc.wantP) > tc.tol {
				t.Fatalf("mannWhitneyUPValue = %.12f, want %.12f (tol %g)", got, tc.wantP, tc.tol)
			}
		})
	}
}

func TestCompareBenchmarksExtremeOutlierConsistency(t *testing.T) {
	// 1. Speedup with one massive GC/preemption outlier in current (N=8):
	//    base median = 100, curr median = 80.5 (-19.5% faster), while curr mean = 6320 (63x larger!).
	//    Welch's t-test was blinded/inverted by the outlier (mean moved +6220% in opposite direction);
	//    Mann-Whitney U must confirm the significant speedup matching the median.
	baseFast := computeBenchMetricStats("ns/op", []float64{100, 101, 99, 100, 102, 98, 101, 99})
	currFastWithOutlier := computeBenchMetricStats("ns/op", []float64{80, 81, 79, 80, 82, 78, 81, 50000})

	deltaFast := compareMetric("ns/op", baseFast, true, currFastWithOutlier, true)
	if deltaFast.DeltaPct >= -15.0 {
		t.Fatalf("expected median DeltaPct around -19.5%%, got %.2f%%", deltaFast.DeltaPct)
	}
	if !deltaFast.Significant || deltaFast.PValue >= 0.05 || deltaFast.Status != "faster" {
		t.Fatalf("expected Mann-Whitney U to confirm significant speedup despite extreme outlier, got %+v", deltaFast)
	}

	// 2. Regression with one massive outlier in baseline (N=8):
	//    base median = 100.5 (mean = 6338), curr median = 125 (+24.4% slower, mean = 125 << 6338!).
	//    Mann-Whitney U must report significant "slower" matching median direction.
	baseWithOutlier := computeBenchMetricStats("ns/op", []float64{100, 101, 99, 100, 102, 98, 101, 50000})
	currSlow := computeBenchMetricStats("ns/op", []float64{125, 126, 124, 125, 127, 123, 126, 124})

	deltaSlow := compareMetric("ns/op", baseWithOutlier, true, currSlow, true)
	if deltaSlow.DeltaPct <= 20.0 {
		t.Fatalf("expected median DeltaPct around +24.4%%, got %.2f%%", deltaSlow.DeltaPct)
	}
	if !deltaSlow.Significant || deltaSlow.PValue >= 0.05 || deltaSlow.Status != "slower" {
		t.Fatalf("expected Mann-Whitney U to confirm significant slowdown despite baseline outlier, got %+v", deltaSlow)
	}

	// 3. Single outlier when median is unchanged must remain "same" (not significant).
	baseFlat := computeBenchMetricStats("ns/op", []float64{100, 100, 100, 100, 100, 100, 100, 100})
	currFlatOutlier := computeBenchMetricStats("ns/op", []float64{100, 100, 100, 100, 100, 100, 100, 50000})

	deltaSame := compareMetric("ns/op", baseFlat, true, currFlatOutlier, true)
	if deltaSame.DeltaPct != 0 || deltaSame.Significant || deltaSame.Status != "same" {
		t.Fatalf("expected single outlier with unchanged median to be same, got %+v", deltaSame)
	}
}
