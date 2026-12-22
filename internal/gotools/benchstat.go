package gotools

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// BenchRunRequest configures a multi-sample `go test -bench` execution.
type BenchRunRequest struct {
	Package     string `json:"package"`    // default "."
	Bench       string `json:"bench"`      // default "."
	Count       int    `json:"count"`      // default 6
	BenchTime   string `json:"bench_time"` // optional e.g. "200ms"
	ModReadonly bool   `json:"mod_readonly"`
	Label       string `json:"label"` // snapshot label e.g. "baseline" / "after-opt"
}

// BenchMetricStats summarizes repeated samples for a single benchmark metric.
type BenchMetricStats struct {
	Name    string    `json:"name"` // "ns/op", "B/op", "allocs/op"
	Unit    string    `json:"unit"`
	Samples []float64 `json:"samples"`
	Mean    float64   `json:"mean"`
	Median  float64   `json:"median"`
	StdDev  float64   `json:"stddev"`
}

// BenchEntry holds aggregated metrics across `-count=N` runs for one benchmark name.
type BenchEntry struct {
	Package string                      `json:"package,omitempty"` // e.g. "example.com/mod/pkg"
	Name    string                      `json:"name"`              // e.g. "BenchmarkParse-12"
	Metrics map[string]BenchMetricStats `json:"metrics"`
}

// BenchSnapshot is a persisted or in-memory capture of a benchmark run.
type BenchSnapshot struct {
	ID         string       `json:"id"`
	Label      string       `json:"label"`
	Package    string       `json:"package"`
	CapturedAt time.Time    `json:"captured_at"`
	Entries    []BenchEntry `json:"entries"`
	Raw        string       `json:"raw,omitempty"`
}

// BenchMetricDelta captures the statistical comparison for one metric between baseline and current snapshots.
type BenchMetricDelta struct {
	Metric      string  `json:"metric"` // "ns/op", "B/op", "allocs/op"
	BaseMedian  float64 `json:"base_median"`
	CurrMedian  float64 `json:"curr_median"`
	DeltaPct    float64 `json:"delta_pct"`   // e.g. -18.5 (faster) or +24.2 (slower)
	PValue      float64 `json:"p_value"`     // two-tailed Mann-Whitney U (Wilcoxon rank-sum) p-value (1.0 if N < 2)
	Significant bool    `json:"significant"` // p < 0.05 && |deltaPct| >= 1.0 && rank direction matches median
	Status      string  `json:"status"`      // "faster", "slower", "same", "na"
}

// BenchComparisonRow holds per-metric regression deltas for a single benchmark.
type BenchComparisonRow struct {
	Package string             `json:"package,omitempty"`
	Name    string             `json:"name"`
	Deltas  []BenchMetricDelta `json:"deltas"` // ordered: ns/op, B/op, allocs/op
}

var standardBenchMetrics = []string{"ns/op", "B/op", "allocs/op"}

type benchSeriesKey struct {
	pkg  string
	name string
}

const benchPkgSeparator = " · "

// ParseBenchmarkOutput parses standard `go test -bench -benchmem -count=N` output
// into per-benchmark statistical summaries (Mean, Median, StdDev per metric).
// Tracks `pkg: <importpath>` lines so multi-package `./...` runs never merge
// same-named benchmarks across different packages while preserving single-package
// backward compatibility.
func ParseBenchmarkOutput(raw string) []BenchEntry {
	type metricSamples map[string][]float64
	order := make([]benchSeriesKey, 0)
	byKey := make(map[benchSeriesKey]metricSamples)
	currentPkg := ""

	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, "pkg:"); ok {
			currentPkg = strings.TrimSpace(rest)
			continue
		}
		if !strings.HasPrefix(line, "Benchmark") {
			continue
		}
		fields := strings.Fields(line)
		// Minimum valid benchmark line: BenchmarkName  iterations  value  unit
		if len(fields) < 4 {
			continue
		}
		name := fields[0]
		iters, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || iters <= 0 {
			continue
		}

		key := benchSeriesKey{pkg: currentPkg, name: name}
		ms, exists := byKey[key]
		for i := 2; i+1 < len(fields); i += 2 {
			val, err := strconv.ParseFloat(fields[i], 64)
			if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
				break
			}
			unit := fields[i+1]
			if unit == "" {
				break
			}
			if !exists {
				ms = make(metricSamples)
				byKey[key] = ms
				order = append(order, key)
				exists = true
			}
			ms[unit] = append(ms[unit], val)
		}
	}

	distinctPkgs := make([]string, 0)
	seenPkg := make(map[string]bool)
	for _, k := range order {
		if k.pkg != "" && !seenPkg[k.pkg] {
			seenPkg[k.pkg] = true
			distinctPkgs = append(distinctPkgs, k.pkg)
		}
	}
	var pkgLabels map[string]string
	if len(distinctPkgs) > 1 {
		pkgLabels = shortestUniquePkgLabels(distinctPkgs)
	}

	entries := make([]BenchEntry, 0, len(order))
	for _, k := range order {
		ms := byKey[k]
		metrics := make(map[string]BenchMetricStats, len(ms))
		for unit, samples := range ms {
			metrics[unit] = computeBenchMetricStats(unit, samples)
		}
		displayName := k.name
		if len(pkgLabels) > 0 && k.pkg != "" {
			displayName = pkgLabels[k.pkg] + benchPkgSeparator + k.name
		}
		entries = append(entries, BenchEntry{
			Package: k.pkg,
			Name:    displayName,
			Metrics: metrics,
		})
	}
	return entries
}

// shortestUniquePkgLabels maps each Go import path to the shortest trailing
// slash-delimited suffix that uniquely identifies it within pkgs.
func shortestUniquePkgLabels(pkgs []string) map[string]string {
	segs := make(map[string][]string, len(pkgs))
	depth := make(map[string]int, len(pkgs))
	for _, p := range pkgs {
		parts := strings.Split(p, "/")
		segs[p] = parts
		depth[p] = 1
	}
	labelFor := func(p string) string {
		parts := segs[p]
		d := depth[p]
		if d >= len(parts) {
			return p
		}
		return strings.Join(parts[len(parts)-d:], "/")
	}
	for {
		counts := make(map[string]int, len(pkgs))
		for _, p := range pkgs {
			counts[labelFor(p)]++
		}
		expanded := false
		for _, p := range pkgs {
			if counts[labelFor(p)] > 1 && depth[p] < len(segs[p]) {
				depth[p]++
				expanded = true
			}
		}
		if !expanded {
			break
		}
	}
	out := make(map[string]string, len(pkgs))
	for _, p := range pkgs {
		out[p] = labelFor(p)
	}
	return out
}

func rawBenchEntryName(e BenchEntry) string {
	if e.Package != "" {
		if idx := strings.Index(e.Name, benchPkgSeparator); idx > 0 {
			return e.Name[idx+len(benchPkgSeparator):]
		}
	}
	return e.Name
}

func computeBenchMetricStats(unit string, samples []float64) BenchMetricStats {
	copied := make([]float64, len(samples))
	copy(copied, samples)
	mean, stddev := meanAndSampleStdDev(copied)
	median := computeMedian(copied)
	return BenchMetricStats{
		Name:    unit,
		Unit:    unit,
		Samples: copied,
		Mean:    mean,
		Median:  median,
		StdDev:  stddev,
	}
}

func computeMedian(samples []float64) float64 {
	n := len(samples)
	if n == 0 {
		return 0
	}
	sorted := make([]float64, n)
	copy(sorted, samples)
	sort.Float64s(sorted)
	mid := n / 2
	if n%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2.0
}

func meanAndSampleStdDev(samples []float64) (mean, stddev float64) {
	n := len(samples)
	if n == 0 {
		return 0, 0
	}
	var sum float64
	for _, x := range samples {
		sum += x
	}
	mean = sum / float64(n)
	if n < 2 {
		return mean, 0
	}
	var sumSq float64
	for _, x := range samples {
		d := x - mean
		sumSq += d * d
	}
	variance := sumSq / float64(n-1)
	if variance < 0 {
		variance = 0
	}
	return mean, math.Sqrt(variance)
}

// RunBenchmarkSnapshot runs `go test -run=^$ -bench=<bench> -benchmem -count=<count> <pkg>`
// inside an isolated OS process group guarded by any TestDirIdentityGuard and
// TestDirWatchTarget attached to ctx, returning the parsed BenchSnapshot.
func RunBenchmarkSnapshot(ctx context.Context, rootDir string, req BenchRunRequest) (*BenchSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if dirGuard := testDirIdentityGuardFromContext(ctx); dirGuard != nil {
		if driftErr := dirGuard(); driftErr != nil {
			return nil, wrapDirIdentityDriftErr(driftErr)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	pkg := strings.TrimSpace(req.Package)
	if pkg == "" {
		pkg = "."
	}
	if strings.HasPrefix(pkg, "-") {
		return nil, fmt.Errorf("invalid go package pattern %q", pkg)
	}
	bench := strings.TrimSpace(req.Bench)
	if bench == "" {
		bench = "."
	}
	count := req.Count
	if count <= 0 {
		count = 6
	}
	benchTime := strings.TrimSpace(req.BenchTime)

	args := []string{"test"}
	if req.ModReadonly {
		args = append(args, "-mod=readonly")
	}
	args = append(args, "-run=^$", "-bench="+bench, "-benchmem", fmt.Sprintf("-count=%d", count))
	if benchTime != "" {
		args = append(args, "-benchtime="+benchTime)
	}
	args = append(args, pkg)

	out, err := RunCommandInDirWithGuard(ctx, rootDir, "go", args...)
	if err != nil {
		if errors.Is(err, ErrDirIdentityDrifted) || errors.Is(err, ErrProcessGroupCleanupFailed) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, fmt.Errorf("benchmark run failed: %v\n%s", err, strings.TrimSpace(string(out)))
	}
	if dirGuard := testDirIdentityGuardFromContext(ctx); dirGuard != nil {
		if driftErr := dirGuard(); driftErr != nil {
			return nil, wrapDirIdentityDriftErr(driftErr)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	raw := string(out)
	now := time.Now()
	return &BenchSnapshot{
		ID:         fmt.Sprintf("bench-%s", now.UTC().Format("20060102-150405.000000000")),
		Label:      strings.TrimSpace(req.Label),
		Package:    pkg,
		CapturedAt: now,
		Entries:    ParseBenchmarkOutput(raw),
		Raw:        raw,
	}, nil
}

// CompareBenchmarks compares a baseline and current BenchSnapshot using median deltas
// and two-tailed Mann-Whitney U (Wilcoxon rank-sum) significance testing.
func CompareBenchmarks(base, curr *BenchSnapshot) []BenchComparisonRow {
	if base == nil || curr == nil {
		return nil
	}

	basePkgs := distinctEntryPackages(base.Entries)
	currPkgs := distinctEntryPackages(curr.Entries)
	// Match by (Package, rawName) whenever both snapshots carry package metadata
	// or either snapshot spans multiple packages; fall back to rawName alone for
	// single-package snapshots where one side omits `pkg:` headers.
	usePkgKey := (len(basePkgs) > 0 && len(currPkgs) > 0) || len(basePkgs) > 1 || len(currPkgs) > 1

	keyOf := func(e BenchEntry) benchSeriesKey {
		rawName := rawBenchEntryName(e)
		if usePkgKey {
			return benchSeriesKey{pkg: e.Package, name: rawName}
		}
		return benchSeriesKey{name: rawName}
	}

	baseMap := make(map[benchSeriesKey]BenchEntry, len(base.Entries))
	currMap := make(map[benchSeriesKey]BenchEntry, len(curr.Entries))
	order := make([]benchSeriesKey, 0, len(base.Entries)+len(curr.Entries))
	seen := make(map[benchSeriesKey]bool, len(base.Entries)+len(curr.Entries))

	for _, e := range base.Entries {
		k := keyOf(e)
		baseMap[k] = e
		if !seen[k] {
			seen[k] = true
			order = append(order, k)
		}
	}
	for _, e := range curr.Entries {
		k := keyOf(e)
		currMap[k] = e
		if !seen[k] {
			seen[k] = true
			order = append(order, k)
		}
	}

	allPkgs := make([]string, 0, len(basePkgs)+len(currPkgs))
	seenPkg := make(map[string]bool)
	for _, p := range basePkgs {
		if !seenPkg[p] {
			seenPkg[p] = true
			allPkgs = append(allPkgs, p)
		}
	}
	for _, p := range currPkgs {
		if !seenPkg[p] {
			seenPkg[p] = true
			allPkgs = append(allPkgs, p)
		}
	}
	var pkgLabels map[string]string
	if len(allPkgs) > 1 {
		pkgLabels = shortestUniquePkgLabels(allPkgs)
	}

	rows := make([]BenchComparisonRow, 0, len(order))
	for _, k := range order {
		be, hasBase := baseMap[k]
		ce, hasCurr := currMap[k]

		rowPkg := k.pkg
		if rowPkg == "" {
			if hasBase && be.Package != "" {
				rowPkg = be.Package
			} else if hasCurr && ce.Package != "" {
				rowPkg = ce.Package
			}
		}
		displayName := k.name
		if len(pkgLabels) > 0 && rowPkg != "" {
			displayName = pkgLabels[rowPkg] + benchPkgSeparator + k.name
		}

		metricOrder := collectOrderedMetrics(be.Metrics, ce.Metrics)
		deltas := make([]BenchMetricDelta, 0, len(metricOrder))
		for _, m := range metricOrder {
			var bStat, cStat BenchMetricStats
			var okB, okC bool
			if hasBase && be.Metrics != nil {
				bStat, okB = be.Metrics[m]
			}
			if hasCurr && ce.Metrics != nil {
				cStat, okC = ce.Metrics[m]
			}
			deltas = append(deltas, compareMetric(m, bStat, okB && len(bStat.Samples) > 0, cStat, okC && len(cStat.Samples) > 0))
		}
		rows = append(rows, BenchComparisonRow{
			Package: rowPkg,
			Name:    displayName,
			Deltas:  deltas,
		})
	}
	return rows
}

func distinctEntryPackages(entries []BenchEntry) []string {
	var out []string
	seen := make(map[string]bool)
	for _, e := range entries {
		if e.Package != "" && !seen[e.Package] {
			seen[e.Package] = true
			out = append(out, e.Package)
		}
	}
	return out
}

func collectOrderedMetrics(baseMetrics, currMetrics map[string]BenchMetricStats) []string {
	metrics := make([]string, 0, len(standardBenchMetrics)+2)
	seen := make(map[string]bool, len(standardBenchMetrics)+2)
	for _, m := range standardBenchMetrics {
		metrics = append(metrics, m)
		seen[m] = true
	}
	var extras []string
	for m := range baseMetrics {
		if !seen[m] {
			seen[m] = true
			extras = append(extras, m)
		}
	}
	for m := range currMetrics {
		if !seen[m] {
			seen[m] = true
			extras = append(extras, m)
		}
	}
	sort.Strings(extras)
	return append(metrics, extras...)
}

func compareMetric(metric string, baseStat BenchMetricStats, hasBase bool, currStat BenchMetricStats, hasCurr bool) BenchMetricDelta {
	delta := BenchMetricDelta{
		Metric: metric,
		PValue: 1.0,
		Status: "na",
	}
	if hasBase {
		delta.BaseMedian = baseStat.Median
	}
	if hasCurr {
		delta.CurrMedian = currStat.Median
	}
	if !hasBase || !hasCurr {
		return delta
	}

	bMed := baseStat.Median
	cMed := currStat.Median
	switch {
	case bMed == 0 && cMed == 0:
		delta.DeltaPct = 0
	case bMed == 0 && cMed > 0:
		delta.DeltaPct = 100.0
	case bMed == 0 && cMed < 0:
		delta.DeltaPct = -100.0
	default:
		delta.DeltaPct = (cMed - bMed) / math.Abs(bMed) * 100.0
	}

	pVal, uDir := mannWhitneyUTest(baseStat.Samples, currStat.Samples)
	delta.PValue = pVal
	dirConsistent := (delta.DeltaPct < 0 && uDir < 0) || (delta.DeltaPct > 0 && uDir > 0)
	delta.Significant = delta.PValue < 0.05 && math.Abs(delta.DeltaPct) >= 1.0 && dirConsistent
	if !delta.Significant {
		delta.Status = "same"
		return delta
	}

	higherIsBetter := strings.HasSuffix(metric, "/s")
	if higherIsBetter {
		if delta.DeltaPct > 0 {
			delta.Status = "faster"
		} else {
			delta.Status = "slower"
		}
	} else {
		if delta.DeltaPct < 0 {
			delta.Status = "faster"
		} else {
			delta.Status = "slower"
		}
	}
	return delta
}

// mannWhitneyUPValue computes the two-tailed Mann-Whitney U (Wilcoxon rank-sum)
// p-value comparing baseline sample a against current sample b.
// Returns 1.0 if either sample has fewer than 2 observations.
func mannWhitneyUPValue(a, b []float64) float64 {
	p, _ := mannWhitneyUTest(a, b)
	return p
}

// mannWhitneyUTest computes the two-tailed Mann-Whitney U (Wilcoxon rank-sum)
// test between baseline sample a and current sample b, returning (pValue, dir)
// where dir is -1 when b stochastically tends smaller than a, +1 when b tends
// larger than a, and 0 when tied.
//
// Ties are assigned average ranks (midranks). When there are no ties and both
// sample sizes are <= 20, the exact two-tailed p-value is computed via dynamic
// programming; otherwise the tie-corrected normal approximation with 0.5
// continuity correction is used.
func mannWhitneyUTest(a, b []float64) (pValue float64, dir int) {
	n1, n2 := len(a), len(b)
	if n1 < 2 || n2 < 2 {
		return 1.0, 0
	}

	// Deterministic zero-variance metrics (e.g. B/op, allocs/op): identical
	// constants yield p=1.0; strictly distinct constants yield p=0.0.
	aConst, aVal := isConstantSample(a)
	bConst, bVal := isConstantSample(b)
	if aConst && bConst {
		scale := math.Max(math.Max(math.Abs(aVal), math.Abs(bVal)), 1.0)
		if math.Abs(aVal-bVal) <= 1e-15*scale {
			return 1.0, 0
		}
		if bVal < aVal {
			return 0.0, -1
		}
		return 0.0, 1
	}

	type rankedObs struct {
		val   float64
		group uint8 // 0 = a (baseline), 1 = b (current)
	}
	nTotal := n1 + n2
	obs := make([]rankedObs, 0, nTotal)
	for _, v := range a {
		obs = append(obs, rankedObs{val: v, group: 0})
	}
	for _, v := range b {
		obs = append(obs, rankedObs{val: v, group: 1})
	}
	sort.Slice(obs, func(i, j int) bool {
		return obs[i].val < obs[j].val
	})

	var (
		r1      float64
		tieSum  float64
		hasTies bool
	)
	for i := 0; i < nTotal; {
		j := i + 1
		for j < nTotal && obs[j].val == obs[i].val {
			j++
		}
		avgRank := 0.5 * (float64(i+1) + float64(j))
		if t := j - i; t > 1 {
			hasTies = true
			tf := float64(t)
			tieSum += tf*tf*tf - tf
		}
		for k := i; k < j; k++ {
			if obs[k].group == 0 {
				r1 += avgRank
			}
		}
		i = j
	}

	n1f := float64(n1)
	n2f := float64(n2)
	u1 := r1 - n1f*(n1f+1.0)/2.0
	u2 := n1f*n2f - u1
	mu := n1f * n2f / 2.0

	switch {
	case u1 > mu:
		dir = -1 // baseline ranks higher -> current tends smaller
	case u1 < mu:
		dir = 1 // baseline ranks lower -> current tends larger
	default:
		dir = 0
	}

	uMin := math.Min(u1, u2)
	if !hasTies && n1 <= 20 && n2 <= 20 {
		p := mannWhitneyExactTwoTailedP(n1, n2, int(math.Round(uMin)))
		return clampUnit(p), dir
	}

	nf := float64(nTotal)
	sigma2 := (n1f * n2f / 12.0) * ((nf + 1.0) - tieSum/(nf*(nf-1.0)))
	if sigma2 <= 0 || math.IsNaN(sigma2) {
		return 1.0, 0
	}
	diff := math.Abs(u1 - mu)
	if diff == 0 {
		return 1.0, 0
	}
	z := math.Max(0, diff-0.5) / math.Sqrt(sigma2)
	p := math.Erfc(z / math.Sqrt2)
	return clampUnit(p), dir
}

func isConstantSample(xs []float64) (bool, float64) {
	if len(xs) == 0 {
		return false, 0
	}
	first := xs[0]
	scale := math.Max(math.Abs(first), 1.0)
	for _, x := range xs[1:] {
		if math.Abs(x-first) > 1e-15*scale {
			return false, 0
		}
	}
	return true, first
}

// mannWhitneyExactTwoTailedP computes the exact two-tailed p-value 2*P(U <= u)
// for sample sizes n1 and n2 with no ties via dynamic programming on the
// rank-sum count recurrence C(i, j, k) = C(i, j-1, k) + C(i-1, j, k-j).
func mannWhitneyExactTwoTailedP(n1, n2, u int) float64 {
	if n1 <= 0 || n2 <= 0 {
		return 1.0
	}
	if u < 0 {
		return 0.0
	}
	maxU := n1 * n2
	if u >= maxU || u > maxU/2 {
		return 1.0
	}

	width := u + 1
	prev := make([][]float64, n2+1)
	curr := make([][]float64, n2+1)
	for j := 0; j <= n2; j++ {
		prev[j] = make([]float64, width)
		curr[j] = make([]float64, width)
		prev[j][0] = 1.0
	}

	for i := 1; i <= n1; i++ {
		for k := 0; k < width; k++ {
			curr[0][k] = 0
		}
		curr[0][0] = 1.0
		for j := 1; j <= n2; j++ {
			for k := 0; k < width; k++ {
				val := curr[j-1][k]
				if k >= j {
					val += prev[j][k-j]
				}
				curr[j][k] = val
			}
		}
		prev, curr = curr, prev
	}

	var tail float64
	for k := 0; k <= u; k++ {
		tail += prev[n2][k]
	}
	total := binomialFloat64(n1+n2, n1)
	if total <= 0 {
		return 1.0
	}
	return clampUnit(2.0 * tail / total)
}

func binomialFloat64(n, k int) float64 {
	if k < 0 || k > n {
		return 0
	}
	if k > n-k {
		k = n - k
	}
	res := 1.0
	for i := 1; i <= k; i++ {
		res = res * float64(n-k+i) / float64(i)
	}
	return res
}

// studentTTwoTailedP computes P(|T| >= |t|) for Student's t-distribution with df degrees of freedom.
// Uses the exact regularized incomplete beta identity: p = I_{df/(df+t^2)}(df/2, 1/2).
func studentTTwoTailedP(t, df float64) float64 {
	t = math.Abs(t)
	if math.IsNaN(t) || math.IsNaN(df) || df <= 0 {
		return 1.0
	}
	if t == 0 {
		return 1.0
	}
	if math.IsInf(t, 1) {
		return 0.0
	}
	// For very large df, normal approximation avoids precision loss in 1 - df/(df+t^2).
	if df > 1e7 || math.IsInf(df, 1) {
		p := math.Erfc(t / math.Sqrt2)
		return clampUnit(p)
	}
	x := df / (df + t*t)
	p := regularizedBeta(x, df/2.0, 0.5)
	return clampUnit(p)
}

func clampUnit(v float64) float64 {
	if math.IsNaN(v) {
		return 1.0
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// regularizedBeta computes the regularized incomplete beta function I_x(a, b)
// using the log-gamma prefactor and Lentz's modified continued fraction algorithm.
func regularizedBeta(x, a, b float64) float64 {
	if x <= 0 {
		return 0
	}
	if x >= 1 {
		return 1
	}
	lgAB, _ := math.Lgamma(a + b)
	lgA, _ := math.Lgamma(a)
	lgB, _ := math.Lgamma(b)
	bt := math.Exp(lgAB - lgA - lgB + a*math.Log(x) + b*math.Log(1.0-x))
	if x < (a+1.0)/(a+b+2.0) {
		return bt * betaCF(a, b, x) / a
	}
	return 1.0 - bt*betaCF(b, a, 1.0-x)/b
}

func betaCF(a, b, x float64) float64 {
	const (
		maxIter = 200
		eps     = 3e-14
		fpMin   = 1e-300
	)
	qab := a + b
	qap := a + 1.0
	qam := a - 1.0
	c := 1.0
	d := 1.0 - qab*x/qap
	if math.Abs(d) < fpMin {
		d = fpMin
	}
	d = 1.0 / d
	h := d
	for m := 1; m <= maxIter; m++ {
		mf := float64(m)
		m2 := 2.0 * mf

		// Even step.
		aa := mf * (b - mf) * x / ((qam + m2) * (a + m2))
		d = 1.0 + aa*d
		if math.Abs(d) < fpMin {
			d = fpMin
		}
		c = 1.0 + aa/c
		if math.Abs(c) < fpMin {
			c = fpMin
		}
		d = 1.0 / d
		h *= d * c

		// Odd step.
		aa = -(a + mf) * (qab + mf) * x / ((a + m2) * (qap + m2))
		d = 1.0 + aa*d
		if math.Abs(d) < fpMin {
			d = fpMin
		}
		c = 1.0 + aa/c
		if math.Abs(c) < fpMin {
			c = fpMin
		}
		d = 1.0 / d
		del := d * c
		h *= del
		if math.Abs(del-1.0) < eps {
			break
		}
	}
	return h
}
