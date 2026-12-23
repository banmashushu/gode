package ui

import (
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/diagram"
	"gode/internal/engine"
	"gode/internal/theme"
)

func newLargeFilePerfTestApp(t *testing.T, files map[string]string) (*App, string) {
	t.Helper()
	ws := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	return app, ws
}

func TestHashTrimmedLineMatchesStdFNV1a(t *testing.T) {
	t.Parallel()
	cases := []string{
		"",
		"   \t\r\n  ",
		"package main",
		"\t  func Example(x int) int { return x + 1 }  \r\n",
		"   // 中文注释与 Unicode 🚀   ",
		strings.Repeat("ab", 512),
	}
	for _, s := range cases {
		h := fnv.New64a()
		_, _ = h.Write([]byte(strings.TrimSpace(s)))
		want := h.Sum64()
		if got := hashTrimmedLine(s); got != want {
			t.Fatalf("hashTrimmedLine(%q) = %#x, want %#x", s, got, want)
		}
	}
}

func TestMinimapLargeFileAsyncNonBlockingAndSampled(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	sb.WriteString("package big\n\n")
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&sb, "func Fn%04d(x int) int { return x + %d } // line %d\n", i, i, i)
	}
	src := sb.String()

	app, ws := newLargeFilePerfTestApp(t, map[string]string{
		"go.mod": "module example.com/big\n\ngo 1.24\n",
		"big.go": src,
	})
	absPath := filepath.Join(ws, "big.go")
	app.openFileTab(absPath)
	tab := app.currentTab()
	if tab == nil || tab.doc == nil {
		t.Fatal("expected opened tab for big.go")
	}

	// Provide a modified DiffBase to also exercise minimapChangedLinesAsync.
	baseSrc := strings.Replace(src, "package big", "package oldbig", 1)
	tab.editor.DiffBase = editor.NewBuffer(baseSrc)

	events := make(chan func(), 16)
	app.hasLiveWindow.Store(true)
	app.winMu.Lock()
	app.testPostUIHook = func(fn func()) { events <- fn }
	app.winMu.Unlock()
	t.Cleanup(func() {
		app.hasLiveWindow.Store(false)
		app.winMu.Lock()
		app.testPostUIHook = nil
		app.winMu.Unlock()
	})

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Row(c).Fill().Children(func() {
			app.editorMinimapView(c, p, tab, tab.editor, nil)
		})
	}, 160, 600)

	// Frame 1 must not block synchronously computing full-file AST tokens or diff hashes.
	tt.Frame()

	// Wait for background minimap tokenization + diff hashing to post UI wakeups.
	deadline := time.After(5 * time.Second)
	var cachedEntry *minimapCacheEntry
	var cachedDiff map[int]byte
	postUICount := 0
	for cachedEntry == nil || len(cachedDiff) == 0 {
		select {
		case fn := <-events:
			postUICount++
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for async minimap postUI callbacks (entry=%v, diffLen=%d, postUI=%d)", cachedEntry != nil, len(cachedDiff), postUICount)
		}
		minimapCacheMu.Lock()
		cachedEntry = minimapCacheMap[absPath]
		if d := minimapDiffMap[absPath]; d != nil {
			cachedDiff = d.changed
		}
		minimapCacheMu.Unlock()
	}
	if postUICount < 1 {
		t.Fatalf("expected async minimap work to notify via postUI, got count=%d", postUICount)
	}

	if !cachedEntry.sampled {
		t.Fatalf("expected 5000-line minimap cache entry to use sampled mode, got full-file tokens (len=%d)", len(cachedEntry.tokens))
	}
	if cachedEntry.tokens != nil {
		t.Fatalf("expected nil full-file tokens for 5000-line file, got %d lines", len(cachedEntry.tokens))
	}
	if len(cachedEntry.lines) == 0 || len(cachedEntry.lines) > 420 {
		t.Fatalf("expected 1..420 sampled cached lines, got %d", len(cachedEntry.lines))
	}
	hasKeyword := false
	for _, segs := range cachedEntry.lines {
		for _, seg := range segs {
			if seg.kind == editor.TokenKeyword {
				hasKeyword = true
				break
			}
		}
		if hasKeyword {
			break
		}
	}
	if !hasKeyword {
		t.Fatal("expected async sampled minimap segments to include syntax-highlighted TokenKeyword")
	}
	if cachedDiff[0] != 'M' {
		t.Fatalf("expected async minimap diff to mark line 0 as 'M', got %v", cachedDiff)
	}

	// Frame 2 should hit the populated caches cleanly with no errors.
	tt.Frame()
}

func TestEnsureTabOutlineAsyncAndCollapsedLazy(t *testing.T) {
	t.Parallel()
	app, ws := newLargeFilePerfTestApp(t, map[string]string{
		"go.mod":  "module example.com/out\n\ngo 1.24\n",
		"main.go": "package main\n\ntype Service struct{}\n\nfunc (s *Service) Handle() {}\n\nfunc main() {}\n",
	})
	absPath := filepath.Join(ws, "main.go")
	app.openFileTab(absPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	events := make(chan func(), 8)
	app.hasLiveWindow.Store(true)
	app.setTestPostUIHook(postUICallbackQueue(events, func(poster runtime.Frame) bool {
		return strings.Contains(poster.Function, ".ensureTabOutline.")
	}))
	t.Cleanup(func() {
		app.hasLiveWindow.Store(false)
		app.setTestPostUIHook(nil)
	})

	// Other parts of the app post callbacks at any time; they must not count.
	app.postUI(func() {})

	// 1. Collapsed Outline sidebar must NOT trigger ensureTabOutline.
	app.outlineOpen = false
	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.outlineSectionView(c, p)
		})
	}, 260, 400)
	tt.Frame()

	if tab.outlineLoading || tab.outlineLoaded {
		t.Fatalf("collapsed outline triggered loading (loading=%v, loaded=%v)", tab.outlineLoading, tab.outlineLoaded)
	}
	select {
	case <-events:
		t.Fatal("collapsed outline must not schedule background postUI callback")
	default:
	}

	// 2. Calling ensureTabOutline in async mode returns immediately and delivers symbols via postUI.
	initial := app.ensureTabOutline(tab)
	if len(initial) != 0 {
		t.Fatalf("expected nil/empty outline synchronously before async delivery, got %d symbols", len(initial))
	}
	if !tab.outlineLoading || tab.outlineLoaded {
		t.Fatalf("expected outlineLoading=true and outlineLoaded=false while in-flight (loading=%v, loaded=%v)", tab.outlineLoading, tab.outlineLoaded)
	}

	select {
	case fn := <-events:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async ensureTabOutline postUI callback")
	}

	if tab.outlineLoading || !tab.outlineLoaded {
		t.Fatalf("expected outlineLoading=false and outlineLoaded=true after postUI (loading=%v, loaded=%v)", tab.outlineLoading, tab.outlineLoaded)
	}
	if len(tab.outline) < 3 {
		t.Fatalf("expected >= 3 parsed outline symbols, got %+v", tab.outline)
	}

	// 3. Expanding Outline and rendering symbolPickerModal with cached virtualization works cleanly.
	app.outlineOpen = true
	tt.Frame()

	app.openSymbolPicker()
	app.symbolPickerQuery = "Handle"
	ttModal := ui.NewTester(func(c *ui.Context) {
		ui.Box(c).Fill().Children(func() {
			app.symbolPickerModal(c, p)
		})
	}, 900, 600)
	ttModal.Frame()
	if app.symbolPickerCacheQuery != "handle" || len(app.symbolPickerCacheItems) != 1 {
		t.Fatalf("expected symbolPicker cache populated for query 'handle', got query=%q len=%d",
			app.symbolPickerCacheQuery, len(app.symbolPickerCacheItems))
	}
}

func TestEditorPaneSkipsRedundantSetInlaysAndDiagnostics(t *testing.T) {
	t.Parallel()
	app, ws := newLargeFilePerfTestApp(t, map[string]string{
		"go.mod":  "module example.com/inlay\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {\n\tprintln(\"hi\")\n}\n",
	})
	app.cfg.InlayHints = false
	app.cfg.ErrorLens = false
	app.cfg.InlineBlame = false
	app.cfg.Minimap = false

	absPath := filepath.Join(ws, "main.go")
	app.openFileTab(absPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.editorPane(c, p, tab)
		})
	}, 900, 500)

	// Frame 1 initializes appliedInlaysInit and appliedDiagsInit.
	tt.Frame()
	if !tab.appliedInlaysInit {
		t.Fatal("expected tab.appliedInlaysInit to be true after first frame")
	}
	if !tab.appliedDiagsInit {
		t.Fatal("expected tab.appliedDiagsInit to be true after first frame")
	}

	rPlain, okPlain := tab.editor.Rect(1)
	if !okPlain {
		t.Fatal("expected valid editor.State.Rect(1) after first frame")
	}

	// Inject a direct sentinel inlay & diagnostic on tab.editor without mutating app state.
	// If frame 2 skips redundant SetInlays / SetDiagnostics calls, both sentinels remain untouched.
	tab.editor.SetInlays([]editor.Inlay{{Offset: 0, Text: "SENTINEL_INLAY_PROBE"}})
	rWithSentinel, okSentinel := tab.editor.Rect(1)
	if !okSentinel || rWithSentinel.X <= rPlain.X {
		t.Fatalf("expected sentinel inlay to shift Rect(1).X right (plain=%v, sentinel=%v, ok=%v)", rPlain.X, rWithSentinel.X, okSentinel)
	}
	ver := tab.doc.Buffer.Version()
	tab.editor.SetDiagnostics(ver, []editor.Diagnostic{{Start: 0, End: 7, Severity: editor.SeverityWarning, Message: "sentinel-diag"}})

	// Frame 2: inlays and diagnostics are unchanged from app's perspective.
	tt.Frame()

	rAfterSkip, okAfterSkip := tab.editor.Rect(1)
	if !okAfterSkip || rAfterSkip.X != rWithSentinel.X {
		t.Fatalf("redundant SetInlays wiped sentinel inlay: got X=%v, want %v", rAfterSkip.X, rWithSentinel.X)
	}
	if diags := tab.editor.Diagnostics(); len(diags) != 1 || diags[0].Message != "sentinel-diag" {
		t.Fatalf("redundant SetDiagnostics overwrote sentinel diagnostic: got %+v", diags)
	}

	// Frame 3: change inlays -> SetInlays MUST run and replace the sentinel.
	app.cfg.InlayHints = true
	tab.lspInlays = []editor.Inlay{{Offset: 0, Text: "x"}}
	tt.Frame()

	rAfterUpdate, okAfterUpdate := tab.editor.Rect(1)
	if !okAfterUpdate || rAfterUpdate.X >= rWithSentinel.X {
		t.Fatalf("expected updated inlay to replace longer sentinel (updated X=%v, sentinel X=%v)", rAfterUpdate.X, rWithSentinel.X)
	}
	if len(tab.appliedInlays) != 1 || tab.appliedInlays[0].Text != "x" {
		t.Fatalf("expected tab.appliedInlays updated to ['x'], got %+v", tab.appliedInlays)
	}
}

func TestMermaidCanvasZeroDimensionGuardsAndContextRingClamp(t *testing.T) {
	t.Parallel()
	pal := theme.Resolve(theme.Dark, true)
	zeroScenes := []*diagram.Scene{
		{Width: 0, Height: 0},
		{Width: 0, Height: 120},
		{Width: 120, Height: 0},
	}
	for i, scene := range zeroScenes {
		var vp diagramViewport
		vp.w, vp.h = 400, 300
		vp.scene = scene

		if s := vp.overviewScale(); math.IsNaN(float64(s)) || math.IsInf(float64(s), 0) || s <= 0 {
			t.Fatalf("scene[%d] overviewScale = %v, want finite > 0", i, s)
		}
		vp.zoom(0, 10, 10)
		vp.zoom(1.5, 10, 10)
		vp.fitAll()
		_ = vp.hit(10, 10)
		for name, val := range map[string]float32{"scale": vp.scale, "x": vp.x, "y": vp.y} {
			if math.IsNaN(float64(val)) || math.IsInf(float64(val), 0) {
				t.Fatalf("scene[%d] %s = %v, want finite", i, name, val)
			}
		}

		var renderVP diagramViewport
		tt := ui.NewTester(func(c *ui.Context) {
			renderVP.canvas(c, pal, scene, func(int) {})
		}, 400, 300)
		tt.Frame()
		for name, val := range map[string]float32{
			"scale": renderVP.scale, "x": renderVP.x, "y": renderVP.y, "w": renderVP.w, "h": renderVP.h,
		} {
			if math.IsNaN(float64(val)) || math.IsInf(float64(val), 0) {
				t.Fatalf("scene[%d] rendered %s = %v, want finite", i, name, val)
			}
		}
	}

	// Verify agentContextRing safely clamps out-of-range pct values (< 0 and > 100) without panicking.
	for _, pct := range []int{-100, -1, 0, 1, 50, 100, 101, 250} {
		pVal := pct
		tt := ui.NewTester(func(c *ui.Context) {
			agentContextRing(c, pal, pal.Accent, pVal)
		}, 64, 64)
		tt.Frame()
	}
}

func TestTabSupportsCodeLensChunkScanAndCache(t *testing.T) {
	t.Parallel()
	prefix := strings.Repeat("// pad line for rope chunk boundary crossing\n", 400)
	src := "package gen\n" + prefix + "//go:generate stringer -type=Mode\ntype Mode int\n"
	app, ws := newLargeFilePerfTestApp(t, map[string]string{
		"go.mod": "module example.com/gen\n\ngo 1.24\n",
		"gen.go": src,
	})
	absPath := filepath.Join(ws, "gen.go")
	app.openFileTab(absPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}
	if !tabSupportsCodeLens(tab) {
		t.Fatal("expected tabSupportsCodeLens to find //go:generate across rope chunks")
	}
	if !tab.supportsCodeLensInit || !tab.supportsCodeLensVal || tab.supportsCodeLensVer != tab.doc.Buffer.Version() {
		t.Fatalf("expected supportsCodeLens cache populated, got init=%v val=%v ver=%d",
			tab.supportsCodeLensInit, tab.supportsCodeLensVal, tab.supportsCodeLensVer)
	}
	// Replacing buffer content advances Version and invalidates the cache.
	tab.doc.Buffer.Edit(editor.Edit{Start: 0, End: tab.doc.Buffer.Len(), Text: "package gen\nfunc Plain() {}\n"})
	if tabSupportsCodeLens(tab) {
		t.Fatal("expected tabSupportsCodeLens to return false after removing //go:generate")
	}
	if tab.supportsCodeLensVal || tab.supportsCodeLensVer != tab.doc.Buffer.Version() {
		t.Fatalf("expected updated cache after edit, got val=%v ver=%d", tab.supportsCodeLensVal, tab.supportsCodeLensVer)
	}
}
