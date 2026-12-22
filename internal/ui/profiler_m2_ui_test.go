package ui

import (
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/gotools"
	"gode/internal/theme"
)

func TestProfilerM2ComputeFlameLayoutGeometry(t *testing.T) {
	t.Parallel()
	hot := &gotools.FlameNode{
		Name:  "example.com/app.Hot",
		Short: "app.Hot",
		Pkg:   "example.com/app",
		Self:  400,
		Total: 400,
	}
	warm := &gotools.FlameNode{
		Name:  "example.com/app.Warm",
		Short: "app.Warm",
		Pkg:   "example.com/app",
		Self:  200,
		Total: 200,
	}
	mainRun := &gotools.FlameNode{
		Name:     "example.com/app.Run",
		Short:    "app.Run",
		Pkg:      "example.com/app",
		Self:     0,
		Total:    600,
		Children: []*gotools.FlameNode{hot, warm},
	}
	stdlibNode := &gotools.FlameNode{
		Name:     "runtime.mallocgc",
		Short:    "runtime.mallocgc",
		Pkg:      "runtime",
		Self:     399,
		Total:    399,
		IsStdlib: true,
	}
	tinyNode := &gotools.FlameNode{
		Name:  "example.com/app.Tiny",
		Short: "app.Tiny",
		Pkg:   "example.com/app",
		Self:  1,
		Total: 1,
	}
	root := &gotools.FlameNode{
		Name:     "root",
		Short:    "root",
		Total:    1000,
		Children: []*gotools.FlameNode{mainRun, stdlibNode, tinyNode},
	}

	bounds := ui.Rect{X: 10, Y: 20, W: 1000, H: 200}
	step := flameRowHeight + flameRowGap

	// 1. Bottom-up (!icicle): root at bottom, children stacked upwards, tiny (<1.5px) pruned.
	bottomHits := computeFlameLayout(root, bounds, false)
	byNode := make(map[*gotools.FlameNode]flameHitRect, len(bottomHits))
	for _, h := range bottomHits {
		byNode[h.Node] = h
	}
	if _, exists := byNode[tinyNode]; exists {
		t.Fatalf("expected tiny node (width 1.0px < 1.5px) to be pruned from layout")
	}
	if len(bottomHits) != 5 {
		t.Fatalf("expected 5 layout cells (root + 2 depth1 + 2 depth2), got %d", len(bottomHits))
	}

	rHit := byNode[root]
	runHit := byNode[mainRun]
	stdHit := byNode[stdlibNode]
	hotHit := byNode[hot]
	warmHit := byNode[warm]

	if rHit.Rect.X != 10 || rHit.Rect.W != 1000 || rHit.Rect.H != flameRowHeight {
		t.Fatalf("unexpected root rect: %+v", rHit.Rect)
	}
	wantRootY := bounds.Y + bounds.H - flameRowHeight
	if math.Abs(float64(rHit.Rect.Y-wantRootY)) > 0.01 {
		t.Fatalf("bottom-up root Y=%.2f, want %.2f", rHit.Rect.Y, wantRootY)
	}
	if math.Abs(float64(runHit.Rect.Y-(wantRootY-step))) > 0.01 {
		t.Fatalf("bottom-up depth-1 Y=%.2f, want %.2f", runHit.Rect.Y, wantRootY-step)
	}
	if math.Abs(float64(hotHit.Rect.Y-(wantRootY-2*step))) > 0.01 {
		t.Fatalf("bottom-up depth-2 Y=%.2f, want %.2f", hotHit.Rect.Y, wantRootY-2*step)
	}

	// Verify proportional widths and adjacent sibling placement.
	if math.Abs(float64(runHit.Rect.W-600)) > 0.01 || math.Abs(float64(stdHit.Rect.W-399)) > 0.01 {
		t.Fatalf("unexpected depth-1 widths: run=%.2f std=%.2f", runHit.Rect.W, stdHit.Rect.W)
	}
	if math.Abs(float64(stdHit.Rect.X-(runHit.Rect.X+runHit.Rect.W))) > 0.01 {
		t.Fatalf("expected sibling stdlib X=%.2f to follow mainRun right edge %.2f", stdHit.Rect.X, runHit.Rect.X+runHit.Rect.W)
	}
	if math.Abs(float64(hotHit.Rect.W-400)) > 0.01 || math.Abs(float64(warmHit.Rect.W-200)) > 0.01 {
		t.Fatalf("unexpected depth-2 widths: hot=%.2f warm=%.2f", hotHit.Rect.W, warmHit.Rect.W)
	}
	if math.Abs(float64(hotHit.Rect.W/warmHit.Rect.W-2.0)) > 0.01 {
		t.Fatalf("expected hot/warm width ratio 2.0, got %.3f", hotHit.Rect.W/warmHit.Rect.W)
	}

	// 2. Top-down (icicle): root at top, children stacked downwards.
	icicleHits := computeFlameLayout(root, bounds, true)
	byNodeIcicle := make(map[*gotools.FlameNode]flameHitRect, len(icicleHits))
	for _, h := range icicleHits {
		byNodeIcicle[h.Node] = h
	}
	if math.Abs(float64(byNodeIcicle[root].Rect.Y-bounds.Y)) > 0.01 {
		t.Fatalf("icicle root Y=%.2f, want %.2f", byNodeIcicle[root].Rect.Y, bounds.Y)
	}
	if math.Abs(float64(byNodeIcicle[mainRun].Rect.Y-(bounds.Y+step))) > 0.01 {
		t.Fatalf("icicle depth-1 Y=%.2f, want %.2f", byNodeIcicle[mainRun].Rect.Y, bounds.Y+step)
	}
	if math.Abs(float64(byNodeIcicle[hot].Rect.Y-(bounds.Y+2*step))) > 0.01 {
		t.Fatalf("icicle depth-2 Y=%.2f, want %.2f", byNodeIcicle[hot].Rect.Y, bounds.Y+2*step)
	}

	// 3. Semantic color helper verification (search, diff regression/speedup/neutral, stdlib vs app).
	pal := theme.Resolve(theme.Dark, true)
	if c := flameNodeColor(pal, hot, 1000, false, "Hot"); c != ui.Hex("#D946EF") {
		t.Fatalf("expected search highlight magenta #D946EF, got %+v", c)
	}
	appCol1 := flameNodeColor(pal, hot, 1000, false, "")
	appCol2 := flameNodeColor(pal, warm, 1000, false, "")
	if appCol1 != appCol2 {
		t.Fatalf("expected deterministic FNV color for same Pkg, got %+v vs %+v", appCol1, appCol2)
	}
	if appCol1.R <= appCol1.B {
		t.Fatalf("expected warm flame hue (R > B) for app code, got %+v", appCol1)
	}
	stdCol := flameNodeColor(pal, stdlibNode, 1000, false, "")
	if stdCol.B < stdCol.R {
		t.Fatalf("expected cool slate/blue hue (B >= R) for stdlib, got %+v", stdCol)
	}

	regSmall := &gotools.FlameNode{Name: "regSmall", Total: 100, Diff: 50}
	regBig := &gotools.FlameNode{Name: "regBig", Total: 800, Diff: 800}
	spdNode := &gotools.FlameNode{Name: "spd", Total: 400, Diff: -400}
	neuNode := &gotools.FlameNode{Name: "neu", Total: 100, Diff: 0}

	cRegSmall := flameNodeColor(pal, regSmall, 1000, true, "")
	cRegBig := flameNodeColor(pal, regBig, 1000, true, "")
	cSpd := flameNodeColor(pal, spdNode, 1000, true, "")
	cNeu := flameNodeColor(pal, neuNode, 1000, true, "")
	if cRegBig.R <= cRegBig.G || cRegBig.R <= cRegBig.B {
		t.Fatalf("expected red regression color in diff mode, got %+v", cRegBig)
	}
	if cRegBig.G >= cRegSmall.G {
		t.Fatalf("expected larger regression to have deeper red (lower G), big=%+v small=%+v", cRegBig, cRegSmall)
	}
	if cSpd.G <= cSpd.R || cSpd.G <= cSpd.B {
		t.Fatalf("expected green speedup color in diff mode, got %+v", cSpd)
	}
	if cNeu != ui.Hex("#475569") {
		t.Fatalf("expected dark neutral slate #475569, got %+v", cNeu)
	}
}

func TestProfilerM2FlamegraphInteractionsAndDiffUI(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/fm2\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {\n\tRun()\n}\n\nfunc Run() {\n\tHotWork()\n}\n",
		"hot.go":  "package main\n\nfunc HotWork() int {\n\tsum := 0\n\tfor i := 0; i < 100; i++ {\n\t\tsum += i\n\t}\n\treturn sum\n}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	hotAbs := filepath.Clean(filepath.Join(ws, "hot.go"))
	mainAbs := filepath.Clean(filepath.Join(ws, "main.go"))

	hotNode := &gotools.FlameNode{
		Name:  "example.com/fm2.HotWork",
		Short: "fm2.HotWork",
		Pkg:   "example.com/fm2",
		File:  hotAbs,
		Line:  8,
		Self:  600_000_000,
		Total: 600_000_000,
	}
	mallocNode := &gotools.FlameNode{
		Name:     "runtime.mallocgc",
		Short:    "runtime.mallocgc",
		Pkg:      "runtime",
		File:     "runtime/malloc.go",
		Line:     900,
		Self:     300_000_000,
		Total:    300_000_000,
		IsStdlib: true,
	}
	runNode := &gotools.FlameNode{
		Name:     "example.com/fm2.Run",
		Short:    "fm2.Run",
		Pkg:      "example.com/fm2",
		File:     mainAbs,
		Line:     7,
		Self:     100_000_000,
		Total:    1_000_000_000,
		Children: []*gotools.FlameNode{hotNode, mallocNode},
	}
	rootNode := &gotools.FlameNode{
		Name:     "root",
		Short:    "root",
		Total:    1_000_000_000,
		Children: []*gotools.FlameNode{runNode},
	}

	profOld := &gotools.ProfileReport{
		ID:          "prof-1",
		Label:       "baseline-v1",
		Kind:        "cpu",
		ProfilePath: filepath.Join(ws, "base.prof"),
		CapturedAt:  time.Now().Add(-2 * time.Minute),
	}
	profCurr := &gotools.ProfileReport{
		ID:              "prof-2",
		Label:           "current-v2",
		Kind:            "cpu",
		Target:          ".",
		ProfilePath:     filepath.Join(ws, "curr.prof"),
		CapturedAt:      time.Now(),
		Summary:         "Total: 1.00s",
		FlameRoot:       rootNode,
		FlameSampleType: "cpu/nanoseconds",
		FlameSampleUnit: "ns",
		Top: []gotools.ProfileEntry{
			{Flat: "600ms", FlatPct: "60.0%", SumPct: "60.0%", Cum: "600ms", CumPct: "60.0%", Function: "example.com/fm2.HotWork", File: "hot.go", Line: 8},
		},
	}
	profHist := []*gotools.ProfileReport{profOld, profCurr}

	pal := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.profilerPanelViewWithData(c, pal, profCurr, profHist, nil)
		})
	}, 1220, 560)
	tt.Frame()
	tt.Frame() // second frame populates committed bounds -> app.profFlameHits

	// 1. Default tab is Flamegraph when FlameRoot != nil, showing tabs & Diff Baseline pill.
	for _, want := range []string{"火焰图 (Flamegraph)", "Top 热点列表", "Benchmarks 对比", "火焰图 ↑", "基线对比:", "baseline-v1"} {
		if !tt.HasText(want) {
			t.Fatalf("expected flamegraph view to contain %q; texts=%v", want, tt.Texts())
		}
	}
	canvasRect, ok := tt.Find("火焰图画布")
	if !ok || canvasRect.W <= 0 || canvasRect.H <= 0 {
		t.Fatalf("expected flamegraph canvas rect, got ok=%v rect=%+v", ok, canvasRect)
	}
	if len(app.profFlameHits) != 4 {
		t.Fatalf("expected 4 hit rects in profFlameHits, got %d", len(app.profFlameHits))
	}

	findHitCenter := func(target *gotools.FlameNode) (float32, float32) {
		t.Helper()
		cr, found := tt.Find("火焰图画布")
		if !found {
			t.Fatalf("canvas rect not found")
		}
		for _, h := range app.profFlameHits {
			if h.Node == target {
				return cr.X + h.Rect.X + h.Rect.W/2, cr.Y + h.Rect.Y + h.Rect.H/2
			}
		}
		t.Fatalf("hit rect for node %q not found in %d hits", target.Name, len(app.profFlameHits))
		return 0, 0
	}

	// 2. Search match % badge.
	app.profFlameSearch = "HotWork"
	tt.Frame()
	if !tt.HasText("匹配 60.0%") {
		t.Fatalf("expected search match badge '匹配 60.0%%'; texts=%v", tt.Texts())
	}
	if err := tt.Click("✕"); err != nil {
		t.Fatalf("click clear search: %v", err)
	}
	tt.Frame()
	if app.profFlameSearch != "" {
		t.Fatalf("expected profFlameSearch cleared, got %q", app.profFlameSearch)
	}

	// 3. Hover updates profFlameHovered & Inspector strip.
	hx, hy := findHitCenter(hotNode)
	tt.Move(hx, hy)
	tt.Frame()
	if app.profFlameHovered != hotNode {
		t.Fatalf("expected hover on HotWork, got %v", app.profFlameHovered)
	}
	for _, want := range []string{"example.com/fm2.HotWork", "hot.go:8", "跳转源码"} {
		if !tt.HasText(want) {
			t.Fatalf("expected inspector strip to show %q; texts=%v", want, tt.Texts())
		}
	}

	// 4. Single-click zooms into HotWork & shows zoom breadcrumb + Reset Zoom.
	tt.ClickAt(hx, hy)
	tt.Frame()
	tt.Frame()
	if len(app.profFlameZoomPath) != 2 || app.profFlameZoomPath[1] != hotNode.Name {
		t.Fatalf("expected zoom path [Run, HotWork], got %v", app.profFlameZoomPath)
	}
	if !tt.HasText("重置缩放") || !tt.HasText("fm2.HotWork") {
		t.Fatalf("expected breadcrumb and '重置缩放' button; texts=%v", tt.Texts())
	}

	// Reset zoom restores full tree.
	if err := tt.Click("重置缩放"); err != nil {
		t.Fatalf("click 重置缩放: %v", err)
	}
	tt.Frame()
	tt.Frame()
	if len(app.profFlameZoomPath) != 0 {
		t.Fatalf("expected empty zoom path after reset, got %v", app.profFlameZoomPath)
	}

	// 5. Double-click on HotWork jumps directly to hot.go:8!
	tt.Advance(1 * time.Second)
	hx, hy = findHitCenter(hotNode)
	tt.ClickAt(hx, hy)
	tt.ClickAt(hx, hy)
	tt.Frame()
	if app.activeAbs != hotAbs {
		t.Fatalf("expected double-click jump to %q, got activeAbs=%q (status=%q)", hotAbs, app.activeAbs, app.statusMsg)
	}
	if curTab := app.currentTab(); curTab == nil || curTab.editor.CursorPos().Line != 7 {
		t.Fatalf("expected cursor at 0-based line 7 (1-based line 8), got %+v", curTab)
	}

	// Reset zoom, hover Run, and click Inspector's "跳转源码" button -> jumps to main.go:7.
	app.profFlameZoomPath = nil
	app.profFlameHovered = nil
	tt.Frame()
	tt.Frame()
	rx, ry := findHitCenter(runNode)
	tt.Move(rx, ry)
	tt.Frame()
	if err := tt.Click("跳转源码"); err != nil {
		t.Fatalf("click 跳转源码: %v", err)
	}
	tt.Frame()
	if app.activeAbs != mainAbs {
		t.Fatalf("expected inspector jump to %q, got %q", mainAbs, app.activeAbs)
	}
	if curTab := app.currentTab(); curTab == nil || curTab.editor.CursorPos().Line != 6 {
		t.Fatalf("expected cursor at 0-based line 6 (1-based line 7), got %+v", curTab)
	}

	// 6. Toggle Icicle mode flips layout direction cleanly.
	if app.profFlameIcicle {
		t.Fatalf("expected default bottom-up flamegraph mode")
	}
	if err := tt.Click("火焰图 ↑"); err != nil {
		t.Fatalf("click layout toggle: %v", err)
	}
	tt.Frame()
	tt.Frame()
	if !app.profFlameIcicle || !tt.HasText("冰柱图 ↓") {
		t.Fatalf("expected icicle mode active with label '冰柱图 ↓'; icicle=%v texts=%v", app.profFlameIcicle, tt.Texts())
	}
	var rootY, hotY float32
	for _, h := range app.profFlameHits {
		if h.Node == rootNode {
			rootY = h.Rect.Y
		}
		if h.Node == hotNode {
			hotY = h.Rect.Y
		}
	}
	if !(rootY < hotY) {
		t.Fatalf("expected icicle mode rootY (%.1f) < hotY (%.1f)", rootY, hotY)
	}
	if err := tt.Click("冰柱图 ↓"); err != nil {
		t.Fatalf("click icicle toggle back: %v", err)
	}
	tt.Frame()
	tt.Frame()
	if app.profFlameIcicle {
		t.Fatalf("expected flamegraph bottom-up restored")
	}

	// 7. Profile Diff mode renders diff legend, signed diff inspector, and exits cleanly.
	diffHot := &gotools.FlameNode{
		Name:  "example.com/fm2.HotWork",
		Short: "fm2.HotWork",
		Pkg:   "example.com/fm2",
		File:  hotAbs,
		Line:  8,
		Self:  250_000_000,
		Total: 250_000_000,
		Diff:  250_000_000,
	}
	diffFast := &gotools.FlameNode{
		Name:  "example.com/fm2.FastPath",
		Short: "fm2.FastPath",
		Pkg:   "example.com/fm2",
		Self:  100_000_000,
		Total: 100_000_000,
		Diff:  -100_000_000,
	}
	diffRoot := &gotools.FlameNode{
		Name:     "root",
		Short:    "root",
		Total:    350_000_000,
		Diff:     150_000_000,
		Children: []*gotools.FlameNode{diffHot, diffFast},
	}
	app.profDiffBasePath = profOld.ProfilePath
	app.profDiffGraph = &gotools.FlameGraph{
		Root:       diffRoot,
		SampleType: "cpu/nanoseconds",
		SampleUnit: "ns",
		Total:      350_000_000,
		MaxDepth:   1,
		IsDiff:     true,
	}
	tt.Frame()
	tt.Frame()
	for _, want := range []string{"+变慢", "-变快", "退出 Diff", "Diff: +150.0ms"} {
		if !tt.HasText(want) {
			t.Fatalf("expected diff mode UI text %q; texts=%v", want, tt.Texts())
		}
	}
	if err := tt.Click("退出 Diff"); err != nil {
		t.Fatalf("click 退出 Diff: %v", err)
	}
	tt.Frame()
	if app.profDiffGraph != nil || app.profDiffBasePath != "" {
		t.Fatalf("expected diff state cleared after exiting Diff mode")
	}
}

func TestProfilerM2BenchstatTabUI(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/benchui\n\ngo 1.24\n",
		"main.go": "package benchui\n\nfunc Work() int { return 1 }\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	baseRaw := strings.Join([]string{
		"BenchmarkParse-8    1000000    1002 ns/op    256 B/op    4 allocs/op",
		"BenchmarkParse-8    1000000     998 ns/op    256 B/op    4 allocs/op",
		"BenchmarkParse-8    1000000    1001 ns/op    256 B/op    4 allocs/op",
		"BenchmarkParse-8    1000000     999 ns/op    256 B/op    4 allocs/op",
		"BenchmarkParse-8    1000000    1000 ns/op    256 B/op    4 allocs/op",
		"BenchmarkParse-8    1000000    1000 ns/op    256 B/op    4 allocs/op",
		"BenchmarkFormat-8   5000000     201 ns/op     64 B/op    1 allocs/op",
		"BenchmarkFormat-8   5000000     199 ns/op     64 B/op    1 allocs/op",
		"BenchmarkFormat-8   5000000     200 ns/op     64 B/op    1 allocs/op",
		"BenchmarkFormat-8   5000000     200 ns/op     64 B/op    1 allocs/op",
		"BenchmarkFormat-8   5000000     202 ns/op     64 B/op    1 allocs/op",
		"BenchmarkFormat-8   5000000     198 ns/op     64 B/op    1 allocs/op",
		"BenchmarkStable-8   2000000     500 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     502 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     498 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     501 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     499 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     500 ns/op    128 B/op    2 allocs/op",
	}, "\n")

	currRaw := strings.Join([]string{
		"BenchmarkParse-8    1000000     701 ns/op    128 B/op    2 allocs/op",
		"BenchmarkParse-8    1000000     699 ns/op    128 B/op    2 allocs/op",
		"BenchmarkParse-8    1000000     700 ns/op    128 B/op    2 allocs/op",
		"BenchmarkParse-8    1000000     702 ns/op    128 B/op    2 allocs/op",
		"BenchmarkParse-8    1000000     698 ns/op    128 B/op    2 allocs/op",
		"BenchmarkParse-8    1000000     700 ns/op    128 B/op    2 allocs/op",
		"BenchmarkFormat-8   5000000     321 ns/op    128 B/op    2 allocs/op",
		"BenchmarkFormat-8   5000000     319 ns/op    128 B/op    2 allocs/op",
		"BenchmarkFormat-8   5000000     320 ns/op    128 B/op    2 allocs/op",
		"BenchmarkFormat-8   5000000     322 ns/op    128 B/op    2 allocs/op",
		"BenchmarkFormat-8   5000000     318 ns/op    128 B/op    2 allocs/op",
		"BenchmarkFormat-8   5000000     320 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     501 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     499 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     500 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     502 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     498 ns/op    128 B/op    2 allocs/op",
		"BenchmarkStable-8   2000000     500 ns/op    128 B/op    2 allocs/op",
	}, "\n")

	snap1 := &gotools.BenchSnapshot{
		ID:         "bench-1",
		Label:      "baseline",
		Package:    ".",
		CapturedAt: time.Now().Add(-1 * time.Minute),
		Entries:    gotools.ParseBenchmarkOutput(baseRaw),
	}
	snap2 := &gotools.BenchSnapshot{
		ID:         "bench-2",
		Label:      "after-opt",
		Package:    ".",
		CapturedAt: time.Now(),
		Entries:    gotools.ParseBenchmarkOutput(currRaw),
	}

	var hist []*gotools.BenchSnapshot
	pal := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.profilerPanelViewWithData(c, pal, nil, nil, hist)
		})
	}, 1220, 520)
	tt.Frame()

	// Switch to Benchmarks tab via segmented header switcher.
	if err := tt.Click("Benchmarks 对比"); err != nil {
		t.Fatalf("click Benchmarks 对比 tab: %v (texts=%v)", err, tt.Texts())
	}
	tt.Frame()
	if app.profViewTab != "bench" {
		t.Fatalf("expected profViewTab='bench', got %q", app.profViewTab)
	}
	if !tt.HasText("运行基准快照") || !tt.HasText("Go benchstat 基准对比就绪") {
		t.Fatalf("expected empty benchstat comparator view; texts=%v", tt.Texts())
	}

	// 1. Single snapshot view renders Median ± StdDev and comparison hint.
	hist = []*gotools.BenchSnapshot{snap1}
	tt.Frame()
	for _, want := range []string{
		"ns/op (Median ± StdDev)",
		"BenchmarkParse-8",
		"BenchmarkFormat-8",
		"再运行一次基准快照即可启用 benchstat 回归对比",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected single-snapshot bench UI to contain %q; texts=%v", want, tt.Texts())
		}
	}

	// 2. Two-snapshot comparison view auto-selects Base & Current and renders faster/slower/same badges.
	hist = []*gotools.BenchSnapshot{snap1, snap2}
	tt.Frame()
	if app.benchBaseID != "bench-1" || app.benchCurrID != "bench-2" {
		t.Fatalf("expected auto-selection base=bench-1 curr=bench-2, got base=%q curr=%q", app.benchBaseID, app.benchCurrID)
	}
	for _, want := range []string{
		"Baseline:",
		"Current:",
		"baseline",
		"after-opt",
		"BenchmarkParse-8",
		"BenchmarkFormat-8",
		"BenchmarkStable-8",
		"faster",
		"slower",
		"same",
		"-30.0%",
		"+60.0%",
		"p<0.001",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected 2-snapshot benchstat comparison UI to contain %q; texts=%v", want, tt.Texts())
		}
	}

	// Swap Baseline <-> Current flips selection and delta signs.
	if err := tt.Click("⇄ 交换"); err != nil {
		t.Fatalf("click ⇄ 交换: %v", err)
	}
	tt.Frame()
	if app.benchBaseID != "bench-2" || app.benchCurrID != "bench-1" {
		t.Fatalf("expected swapped base=bench-2 curr=bench-1, got base=%q curr=%q", app.benchBaseID, app.benchCurrID)
	}
	if !tt.HasText("+42.9%") {
		t.Fatalf("expected reversed delta +42.9%% for BenchmarkParse-8 after swap; texts=%v", tt.Texts())
	}
}

func TestProfilerM2FlamegraphDoubleClickWithJitterJumpsToOriginalFrame(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/fmjitter\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {\n\tRun()\n}\n\nfunc Run() {\n\tHotWork()\n}\n",
		"hot.go":  "package main\n\nfunc HotWork() {\n\tLeafWork()\n}\n",
		"leaf.go": "package main\n\nfunc LeafWork() int {\n\treturn 42\n}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	mainAbs := filepath.Clean(filepath.Join(ws, "main.go"))
	hotAbs := filepath.Clean(filepath.Join(ws, "hot.go"))
	leafAbs := filepath.Clean(filepath.Join(ws, "leaf.go"))

	leafNode := &gotools.FlameNode{
		Name:  "example.com/fmjitter.LeafWork",
		Short: "fmjitter.LeafWork",
		Pkg:   "example.com/fmjitter",
		File:  leafAbs,
		Line:  3,
		Self:  600_000_000,
		Total: 600_000_000,
	}
	hotNode := &gotools.FlameNode{
		Name:     "example.com/fmjitter.HotWork",
		Short:    "fmjitter.HotWork",
		Pkg:      "example.com/fmjitter",
		File:     hotAbs,
		Line:     3,
		Self:     200_000_000,
		Total:    800_000_000,
		Children: []*gotools.FlameNode{leafNode},
	}
	runNode := &gotools.FlameNode{
		Name:     "example.com/fmjitter.Run",
		Short:    "fmjitter.Run",
		Pkg:      "example.com/fmjitter",
		File:     mainAbs,
		Line:     7,
		Self:     200_000_000,
		Total:    1_000_000_000,
		Children: []*gotools.FlameNode{hotNode},
	}
	rootNode := &gotools.FlameNode{
		Name:     "root",
		Short:    "root",
		Total:    1_000_000_000,
		Children: []*gotools.FlameNode{runNode},
	}
	prof := &gotools.ProfileReport{
		ID:              "prof-jitter",
		Kind:            "cpu",
		FlameRoot:       rootNode,
		FlameSampleUnit: "ns",
	}

	pal := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.profilerPanelViewWithData(c, pal, prof, []*gotools.ProfileReport{prof}, nil)
		})
	}, 1220, 560)
	tt.Frame()
	tt.Frame()

	findCenter := func(target *gotools.FlameNode) (float32, float32) {
		t.Helper()
		cr, ok := tt.Find("火焰图画布")
		if !ok {
			t.Fatal("canvas rect not found")
		}
		for _, h := range app.profFlameHits {
			if h.Node == target {
				return cr.X + h.Rect.X + h.Rect.W/2, cr.Y + h.Rect.Y + h.Rect.H/2
			}
		}
		t.Fatalf("hit rect for %q not found", target.Name)
		return 0, 0
	}

	// 1. Click #1 on Run zooms into Run -> breadcrumb bar appears and a descendant (LeafWork/HotWork)
	// slides directly under the pointer at (rx, ry)!
	rx, ry := findCenter(runNode)
	tt.ClickAt(rx, ry)
	tt.Frame()
	tt.Frame()
	if len(app.profFlameZoomPath) != 1 || app.profFlameZoomPath[0] != runNode.Name {
		t.Fatalf("expected zoom into Run after click #1, got %v", app.profFlameZoomPath)
	}

	// Pointer jitters 2px within 120ms -> hover updates to the descendant frame that slid under the cursor!
	tt.Advance(120 * time.Millisecond)
	tt.Move(rx+2, ry+1)
	tt.Frame()
	if app.profFlameHovered == nil || app.profFlameHovered == runNode {
		t.Fatalf("expected post-zoom jitter move to hover a descendant frame instead of Run, got %v", app.profFlameHovered)
	}

	// Click #2 within <= 400ms must jump to Run (main.go:7), NOT the hovered descendant!
	tt.ClickAt(rx+2, ry+1)
	tt.Frame()
	if app.activeAbs != mainAbs {
		t.Fatalf("double-click after jitter jumped to %q, want original clicked frame %q (status=%q)", app.activeAbs, mainAbs, app.statusMsg)
	}
	if tab := app.currentTab(); tab == nil || tab.editor.CursorPos().Line != 6 {
		t.Fatalf("expected cursor on Run (0-based line 6 / line 7), got %+v", tab)
	}

	// 2. Waiting > 400ms after Click #1 treats Click #2 as a normal single-click zoom into the frame under cursor.
	app.profFlameZoomPath = nil
	app.profFlameHovered = nil
	tt.Advance(1 * time.Second)
	tt.Frame()
	tt.Frame()

	rx, ry = findCenter(runNode)
	tt.ClickAt(rx, ry)
	tt.Frame()
	tt.Frame()
	hxAfterZoom, hyAfterZoom := findCenter(hotNode)
	tt.Advance(600 * time.Millisecond)
	tt.ClickAt(hxAfterZoom, hyAfterZoom)
	tt.Frame()
	tt.Frame()
	if len(app.profFlameZoomPath) != 2 || app.profFlameZoomPath[1] != hotNode.Name {
		t.Fatalf("expected slow second click (>400ms) to zoom into child HotWork, got %v", app.profFlameZoomPath)
	}

	// 3. Double-clicking leaf LeafWork with a 2px jitter onto empty canvas after Zoom #1 still jumps to leaf.go:3.
	app.profFlameZoomPath = nil
	app.profFlameHovered = nil
	tt.Advance(1 * time.Second)
	tt.Frame()
	tt.Frame()

	lx, ly := findCenter(leafNode)
	tt.ClickAt(lx, ly)
	tt.Frame()
	tt.Frame()
	tt.Advance(100 * time.Millisecond)
	tt.Move(lx+2, ly-1) // empty canvas area above zoomed depth-0 LeafWork
	tt.Frame()
	tt.ClickAt(lx+2, ly-1)
	tt.Frame()
	if app.activeAbs != leafAbs {
		t.Fatalf("expected double-click on leaf frame with jitter to jump to %q, got %q", leafAbs, app.activeAbs)
	}
}

func TestProfilerM2RecaptureClearsStaleProfileDiffState(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/profrecap\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc Work() int { return 1 }\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	diffRoot := &gotools.FlameNode{
		Name:  "root",
		Short: "root",
		Total: 500_000_000,
		Diff:  200_000_000,
		Children: []*gotools.FlameNode{
			{Name: "old.Regressed", Short: "old.Regressed", Self: 500_000_000, Total: 500_000_000, Diff: 200_000_000},
		},
	}
	freshRoot := &gotools.FlameNode{
		Name:  "root",
		Short: "root",
		Total: 300_000_000,
		Children: []*gotools.FlameNode{
			{Name: "fresh.Work", Short: "fresh.Work", Self: 300_000_000, Total: 300_000_000},
		},
	}
	freshProf := &gotools.ProfileReport{
		ID:              "prof-fresh",
		Kind:            "cpu",
		FlameRoot:       freshRoot,
		FlameSampleUnit: "ns",
	}

	app.profDiffGraph = &gotools.FlameGraph{Root: diffRoot, SampleUnit: "ns", Total: 500_000_000, IsDiff: true}
	app.profDiffBasePath = filepath.Join(ws, "old-base.prof")
	app.profDiffErr = "stale diff error"
	app.profFlameZoomPath = []string{"old.Regressed"}
	app.profFlameHovered = diffRoot.Children[0]

	pal := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.profilerPanelViewWithData(c, pal, freshProf, []*gotools.ProfileReport{freshProf}, nil)
		})
	}, 1220, 560)
	tt.Frame()
	if !tt.HasText("退出 Diff") {
		t.Fatalf("expected Profile Diff active before recapture, texts=%v", tt.Texts())
	}

	// Starting a fresh profile capture immediately clears stale diff & zoom state so the new profile is shown.
	app.runCurrentPkgProfile("cpu")
	tt.Frame()
	if app.profDiffGraph != nil || app.profDiffBasePath != "" || app.profDiffErr != "" {
		t.Fatalf("expected stale diff state cleared on recapture, got graph=%v base=%q err=%q",
			app.profDiffGraph != nil, app.profDiffBasePath, app.profDiffErr)
	}
	if len(app.profFlameZoomPath) != 0 || app.profFlameHovered != nil {
		t.Fatalf("expected flame zoom/hover reset on recapture, got zoom=%v hover=%v", app.profFlameZoomPath, app.profFlameHovered)
	}
	if tt.HasText("退出 Diff") || tt.HasText("+变慢") {
		t.Fatalf("expected stale Profile Diff UI gone after recapture, texts=%v", tt.Texts())
	}
}

func TestProfilerM2BenchstatDynamicMetricColumns(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/benchdyn\n\ngo 1.24\n",
		"main.go": "package benchdyn\n\nfunc Work() int { return 1 }\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")
	app.profViewTab = "bench"

	baseRaw := strings.Join([]string{
		"BenchmarkStream-8   100000   1000 ns/op   100.00 MB/s   256 B/op   4 allocs/op   0.80 hit-rate   500.0 queries/s",
		"BenchmarkStream-8   100000   1002 ns/op   100.50 MB/s   256 B/op   4 allocs/op   0.81 hit-rate   501.0 queries/s",
		"BenchmarkStream-8   100000    998 ns/op    99.50 MB/s   256 B/op   4 allocs/op   0.79 hit-rate   499.0 queries/s",
		"BenchmarkStream-8   100000   1000 ns/op   100.00 MB/s   256 B/op   4 allocs/op   0.80 hit-rate   500.0 queries/s",
		"BenchmarkOther-8    200000    400 ns/op    64 B/op   1 allocs/op   25.0 p99-us",
		"BenchmarkOther-8    200000    402 ns/op    64 B/op   1 allocs/op   25.2 p99-us",
		"BenchmarkOther-8    200000    398 ns/op    64 B/op   1 allocs/op   24.8 p99-us",
		"BenchmarkOther-8    200000    400 ns/op    64 B/op   1 allocs/op   25.0 p99-us",
	}, "\n")
	currRaw := strings.Join([]string{
		"BenchmarkStream-8   100000    700 ns/op   150.00 MB/s   128 B/op   2 allocs/op   0.95 hit-rate   750.0 queries/s",
		"BenchmarkStream-8   100000    702 ns/op   150.50 MB/s   128 B/op   2 allocs/op   0.96 hit-rate   751.0 queries/s",
		"BenchmarkStream-8   100000    698 ns/op   149.50 MB/s   128 B/op   2 allocs/op   0.94 hit-rate   749.0 queries/s",
		"BenchmarkStream-8   100000    700 ns/op   150.00 MB/s   128 B/op   2 allocs/op   0.95 hit-rate   750.0 queries/s",
		"BenchmarkOther-8    200000    400 ns/op    64 B/op   1 allocs/op   15.0 p99-us",
		"BenchmarkOther-8    200000    402 ns/op    64 B/op   1 allocs/op   15.2 p99-us",
		"BenchmarkOther-8    200000    398 ns/op    64 B/op   1 allocs/op   14.8 p99-us",
		"BenchmarkOther-8    200000    400 ns/op    64 B/op   1 allocs/op   15.0 p99-us",
	}, "\n")

	snap1 := &gotools.BenchSnapshot{
		ID:         "dyn-1",
		Label:      "v1",
		Package:    ".",
		CapturedAt: time.Now().Add(-1 * time.Minute),
		Entries:    gotools.ParseBenchmarkOutput(baseRaw),
	}
	snap2 := &gotools.BenchSnapshot{
		ID:         "dyn-2",
		Label:      "v2",
		Package:    ".",
		CapturedAt: time.Now(),
		Entries:    gotools.ParseBenchmarkOutput(currRaw),
	}

	wantOrder := []string{"ns/op", "B/op", "allocs/op", "MB/s", "hit-rate", "p99-us", "queries/s"}
	if got := benchSnapshotMetricColumns(snap1); !slices.Equal(got, wantOrder) {
		t.Fatalf("benchSnapshotMetricColumns = %v, want %v", got, wantOrder)
	}
	rows := eng.CompareBenchmarks(snap1, snap2)
	if got := benchComparisonMetricColumns(rows); !slices.Equal(got, wantOrder) {
		t.Fatalf("benchComparisonMetricColumns = %v, want %v", got, wantOrder)
	}

	var hist []*gotools.BenchSnapshot
	pal := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.profilerPanelViewWithData(c, pal, nil, nil, hist)
		})
	}, 1600, 520)

	// 1. Single snapshot table renders dynamic MB/s and custom b.ReportMetric columns.
	hist = []*gotools.BenchSnapshot{snap1}
	tt.Frame()
	for _, want := range []string{
		"ns/op (Median ± StdDev)",
		"B/op (Median ± StdDev)",
		"allocs/op (Median ± StdDev)",
		"MB/s (Median ± StdDev)",
		"hit-rate (Median ± StdDev)",
		"p99-us (Median ± StdDev)",
		"queries/s (Median ± StdDev)",
		"100.00 MB/s",
		"—",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected single-snapshot dynamic bench table to contain %q; texts=%v", want, tt.Texts())
		}
	}

	// 2. Two-snapshot comparison table renders dynamic headers, MB/s delta, and custom b.ReportMetric deltas.
	hist = []*gotools.BenchSnapshot{snap1, snap2}
	tt.Frame()
	for _, want := range []string{
		"ns/op",
		"B/op",
		"allocs/op",
		"MB/s",
		"hit-rate",
		"p99-us",
		"queries/s",
		"100.00 MB/s → 150.00 MB/s",
		"+50.0%",
		"0.80 → 0.95",
		"25.00 → 15.00",
		"500.00 → 750.00",
		"—",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected comparison dynamic bench table to contain %q; texts=%v", want, tt.Texts())
		}
	}
}
