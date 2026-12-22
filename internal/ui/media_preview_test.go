package ui

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/gotools"
	"gode/internal/theme"
)

func newMediaTestApp(t *testing.T, files map[string][]byte) (*App, string) {
	t.Helper()
	ws := t.TempDir()
	for rel, data := range files {
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	return app, ws
}

func TestI18nLocaleSwitching(t *testing.T) {
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	if got := UILocale(); got != "zh-Hans" {
		t.Fatalf("default UILocale() = %q, want zh-Hans", got)
	}
	if got := tr("表格", "Table"); got != "表格" {
		t.Fatalf("tr(zh) = %q, want 表格", got)
	}

	var nilApp *App
	if got := nilApp.tr("源码", "Source"); got != "源码" {
		t.Fatalf("App.tr(zh) = %q, want 源码", got)
	}

	SetUILocale("en")
	if got := UILocale(); got != "en" {
		t.Fatalf("UILocale() = %q, want en", got)
	}
	if got := tr("表格", "Table"); got != "Table" {
		t.Fatalf("tr(en) = %q, want Table", got)
	}
	if got := nilApp.tr("源码", "Source"); got != "Source" {
		t.Fatalf("App.tr(en) = %q, want Source", got)
	}

	SetUILocale("EN-US")
	if UILocale() != "en" {
		t.Fatalf("expected EN-US to resolve to en, got %q", UILocale())
	}

	SetUILocale("zh-CN")
	if UILocale() != "zh-Hans" {
		t.Fatalf("expected zh-CN to resolve to zh-Hans, got %q", UILocale())
	}

	// Verify thread-safety under concurrent reads & writes.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if (id+j)%2 == 0 {
					SetUILocale("en")
				} else {
					SetUILocale("zh-Hans")
				}
				_ = UILocale()
				_ = tr("中文", "English")
			}
		}(i)
	}
	wg.Wait()
}

func TestNativeMarkdownPreviewAndLinks(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	if !isMarkdownFile("README.md") || !isMarkdownFile("docs.markdown") || !isMarkdownFile("page.mdx") {
		t.Fatalf("expected .md, .markdown, .mdx to be recognized as Markdown")
	}

	mdSrc := stringsJoinLines(
		"---",
		"title: Gode Guide",
		"---",
		"",
		"# Gode Native Markdown",
		"",
		"See [Go Website](https://go.dev), [Open Code](a.go:3), and [Unsafe](javascript:alert(1)).",
		"",
		"| Component | Status |",
		"| --- | --- |",
		"| Markdown | Native |",
		"| CSV | Table |",
		"",
		"```go",
		`func Hello() string { return "world" }`,
		"```",
		"",
		"![logo](logo.svg)",
	)

	app, ws := newMediaTestApp(t, map[string][]byte{
		"go.mod":   []byte("module example.com/mdtest\n\ngo 1.24\n"),
		"a.go":     []byte("package mdtest\n\nfunc Target() int {\n\treturn 42\n}\n"),
		"logo.svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24"><rect width="24" height="24" fill="#78AEF2"/></svg>`),
		"GUIDE.md": []byte(mdSrc),
	})

	mdAbs := filepath.Clean(filepath.Join(ws, "GUIDE.md"))
	aAbs := filepath.Clean(filepath.Join(ws, "a.go"))

	tt := ui.NewTester(app.view, 1360, 840)
	app.openFileTab(mdAbs)
	app.mdPreviewMode = 1
	tt.Frame()
	tt.Frame()

	for _, want := range []string{"Gode Native Markdown", "Component", "Native", `func Hello() string { return "world" }`} {
		if !tt.HasText(want) {
			t.Fatalf("expected native markdown.View to render %q; texts=%q", want, tt.Texts())
		}
	}

	// Clicking external https link opens it via window Services.OpenURL.
	if err := tt.Click("Go Website"); err != nil {
		t.Fatalf("Click external link: %v", err)
	}
	if got := tt.OpenedURLs(); !slices.Equal(got, []string{"https://go.dev"}) {
		t.Fatalf("OpenedURLs() = %q, want [https://go.dev]", got)
	}

	// Unsafe javascript: link must be ignored.
	if err := tt.Click("Unsafe"); err != nil {
		t.Fatalf("Click unsafe link: %v", err)
	}
	if got := tt.OpenedURLs(); len(got) != 1 {
		t.Fatalf("expected javascript: link not to open URL, got %q", got)
	}

	// Clicking local file:line link opens a.go in Gode's editor.
	if err := tt.Click("Open Code"); err != nil {
		t.Fatalf("Click local link: %v", err)
	}
	tt.Frame()
	if app.activeAbs != aAbs {
		t.Fatalf("expected local markdown link to open %q, got activeAbs=%q", aAbs, app.activeAbs)
	}

	// Exercise Split mode and Source mode back on GUIDE.md without panicking.
	app.openFileTab(mdAbs)
	app.mdPreviewMode = 2
	tt.Frame()
	app.mdPreviewMode = 0
	tt.Frame()
}

func TestCSVTablePreviewAndSorting(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	if !isCSVFile("metrics.csv") || !isCSVFile("data.tsv") || !isPreviewableTable("metrics.csv") || !isMediaPreviewFile("metrics.csv") {
		t.Fatalf("expected CSV/TSV predicates to return true")
	}

	csvData := stringsJoinLines(
		`Service,LatencyMs,Region`,
		`auth,120,"us-east, primary"`,
		`billing,12,eu-west`,
		`search,45,`,
	)
	tsvData := "Key\tCount\nalpha\t7\nbeta\t2\n"
	brokenCSV := "ColA,ColB\n\"unterminated,quote\n1,2,3\n"

	app, ws := newMediaTestApp(t, map[string][]byte{
		"go.mod":      []byte("module example.com/csvtest\n\ngo 1.24\n"),
		"metrics.csv": []byte(csvData),
		"data.tsv":    []byte(tsvData),
		"broken.csv":  []byte(brokenCSV),
		"empty.csv":   []byte(""),
	})

	csvAbs := filepath.Clean(filepath.Join(ws, "metrics.csv"))
	tsvAbs := filepath.Clean(filepath.Join(ws, "data.tsv"))
	brokenAbs := filepath.Clean(filepath.Join(ws, "broken.csv"))
	emptyAbs := filepath.Clean(filepath.Join(ws, "empty.csv"))

	tt := ui.NewTester(app.view, 1360, 840)
	app.openFileTab(csvAbs)
	tt.Frame()
	tt.Frame()

	for _, want := range []string{"CSV", "3 行 · 3 列", "Service", "LatencyMs", "Region", "auth", "billing", "us-east, primary"} {
		if !tt.HasText(want) {
			t.Fatalf("expected CSV table preview to show %q; texts=%q", want, tt.Texts())
		}
	}

	// Verify numeric-aware sorting via header click on LatencyMs.
	if err := tt.Click("LatencyMs"); err != nil {
		t.Fatalf("Click LatencyMs column header: %v", err)
	}
	tt.Frame()
	tt.Frame()

	st := app.mediaState().csvTables[csvAbs]
	if st == nil {
		t.Fatalf("expected csvTableState cached for %s", csvAbs)
	}
	if st.sort.Column != "col-1" || st.sort.Descending {
		t.Fatalf("expected ascending sort on col-1 after first header click, got %+v", st.sort)
	}
	if len(st.sortedRows) != 3 || st.sortedRows[0].cells[1] != "12" || st.sortedRows[2].cells[1] != "120" {
		t.Fatalf("expected numeric ascending order [12, 45, 120], got %+v", st.sortedRows)
	}

	// Second header click reverses sort to descending.
	if err := tt.Click("LatencyMs"); err != nil {
		t.Fatalf("Second click LatencyMs column header: %v", err)
	}
	tt.Frame()
	tt.Frame()
	if !st.sort.Descending || st.sortedRows[0].cells[1] != "120" || st.sortedRows[2].cells[1] != "12" {
		t.Fatalf("expected numeric descending order [120, 45, 12], got sort=%+v rows=%+v", st.sort, st.sortedRows)
	}

	// Quick toggle to Raw Source and back to Table view.
	if err := tt.Click("源码"); err != nil {
		t.Fatalf("Click CSV source toggle: %v", err)
	}
	tt.Frame()
	if !st.rawSource {
		t.Fatalf("expected CSV viewer to enter rawSource mode")
	}
	if err := tt.Click("表格"); err != nil {
		t.Fatalf("Click CSV table toggle: %v", err)
	}
	tt.Frame()
	if st.rawSource {
		t.Fatalf("expected CSV viewer to return to Table mode")
	}

	// TSV auto-detection & rendering.
	app.openFileTab(tsvAbs)
	tt.Frame()
	if !tt.HasText("TSV") || !tt.HasText("2 行 · 2 列") || !tt.HasText("alpha") {
		t.Fatalf("expected TSV table preview to render cleanly; texts=%q", tt.Texts())
	}

	// Malformed quotes & empty CSV must render gracefully without panicking.
	app.openFileTab(brokenAbs)
	tt.Frame()
	app.openFileTab(emptyAbs)
	tt.Frame()
	if !tt.HasText("空表格文件") {
		t.Fatalf("expected empty CSV placeholder")
	}
}

func TestImageZoomAndCheckerboardPreview(t *testing.T) {
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	// Transparent PNG with a single colored pixel in the center.
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	img.SetNRGBA(16, 16, color.NRGBA{R: 120, G: 174, B: 242, A: 200})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}

	app, ws := newMediaTestApp(t, map[string][]byte{
		"go.mod":    []byte("module example.com/imgtest\n\ngo 1.24\n"),
		"alpha.png": pngBuf.Bytes(),
		"icon.svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="48" height="48"><circle cx="24" cy="24" r="20" fill="#78AEF2"/></svg>`),
	})

	pngAbs := filepath.Clean(filepath.Join(ws, "alpha.png"))
	svgAbs := filepath.Clean(filepath.Join(ws, "icon.svg"))

	tt := ui.NewTester(app.view, 1360, 840)
	app.openFileTab(pngAbs)
	tt.Frame()
	tt.Frame()

	for _, want := range []string{"32 × 32 px", "100%", "适应"} {
		if !tt.HasText(want) {
			t.Fatalf("expected image preview to show %q; texts=%q", want, tt.Texts())
		}
	}

	// Zoom in (+), reset (100%), zoom out (−), and fit (适应).
	if err := tt.Click("+"); err != nil {
		t.Fatalf("Click zoom in: %v", err)
	}
	tt.Frame()
	if !tt.HasText("125%") {
		t.Fatalf("expected 125%% after zoom in; texts=%q", tt.Texts())
	}

	if err := tt.Click("−"); err != nil {
		t.Fatalf("Click zoom out: %v", err)
	}
	tt.Frame()
	if !tt.HasText("100%") {
		t.Fatalf("expected 100%% after zoom out; texts=%q", tt.Texts())
	}

	if err := tt.Click("适应"); err != nil {
		t.Fatalf("Click fit button: %v", err)
	}
	tt.Frame()
	if asset := app.mediaCache[pngAbs]; asset == nil || !asset.fitMode {
		t.Fatalf("expected fitMode=true after clicking Fit")
	}

	// Switch to Light theme and English locale, then verify SVG preview & labels.
	app.cfg.Theme = theme.Light
	SetUILocale("en")
	app.openFileTab(svgAbs)
	tt.Frame()
	if !tt.HasText("SVG Source") || !tt.HasText("Fit") {
		t.Fatalf("expected English image/SVG preview labels; texts=%q", tt.Texts())
	}
}

func TestProfilerChartAndLoadingSpinners(t *testing.T) {
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	app, _ := newMediaTestApp(t, map[string][]byte{
		"go.mod":  []byte("module example.com/proftest\n\ngo 1.24\n"),
		"work.go": []byte("package proftest\n\nfunc Heavy() {}\n"),
	})

	sampleProf := &gotools.ProfileReport{
		Kind:    "cpu",
		Target:  "cpu.prof",
		Summary: "Total: 1.20s",
		Top: []gotools.ProfileEntry{
			{Flat: "420ms", FlatPct: "35.0%", SumPct: "35.0%", Cum: "600ms", CumPct: "50.0%", Function: "example.com/proftest.Heavy", File: "work.go", Line: 3},
			{Flat: "210ms", FlatPct: "17.5%", SumPct: "52.5%", Cum: "240ms", CumPct: "20.0%", Function: "runtime.mallocgc", File: "malloc.go", Line: 900},
			{Flat: "90ms", FlatPct: "7.5%", SumPct: "60.0%", Cum: "120ms", CumPct: "10.0%", Function: "encoding/json.(*decodeState).object"},
		},
	}

	zeroProf := &gotools.ProfileReport{
		Kind: "mem",
		Top: []gotools.ProfileEntry{
			{Flat: "0", FlatPct: "0%", SumPct: "0%", Cum: "0", CumPct: "0%", Function: "example.com/proftest.Zero"},
		},
	}

	pal := theme.Resolve(theme.Dark, true)
	activeProf := sampleProf
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.profilerTopChartView(c, pal, activeProf)
		})
	}, 960, 420)
	tt.Frame()
	tt.Frame()

	for _, want := range []string{"Top 热点函数分布", "Flat%", "Cum%", "#1 Heavy", "35%"} {
		if !tt.HasText(want) {
			t.Fatalf("expected pprof chart to render %q; texts=%q", want, tt.Texts())
		}
	}

	// Switch to zero-pct edge case and English locale — must never panic.
	SetUILocale("en")
	activeProf = zeroProf
	tt.Frame()
	if !tt.HasText("Top Functions Flame/Bar Chart") {
		t.Fatalf("expected English chart heading; texts=%q", tt.Texts())
	}

	// Exercise loading.Arc spinners in both Tests and Profiler panels while active.
	SetUILocale("zh-Hans")
	app.showBottom = true
	app.bottomTab = bottomTests
	app.testRunning = true
	app.testStreamLine = "=== RUN TestAlpha"
	appTT := ui.NewTester(app.view, 1360, 840)
	appTT.Frame()
	if !appTT.HasText("正在执行测试") {
		t.Fatalf("expected running tests banner with loading.Arc spinner")
	}

	app.testRunning = false
	app.bottomTab = bottomProfiler
	app.statusMsg = "正在采集 . (cpu)..."
	appTT.Frame()
	if !appTT.HasText("采样中...") {
		t.Fatalf("expected profiling banner with loading.Arc spinner")
	}
}

func stringsJoinLines(lines ...string) string {
	var b bytes.Buffer
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l)
	}
	return b.String()
}
