package ui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/dap"
	"gode/internal/engine"
	"gode/internal/keymap"
	"gode/internal/lsp"
	"gode/internal/theme"
)

func newEditorM1TestApp(t *testing.T, files map[string]string) (*App, string) {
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

func TestEditorM1InlineDebugVarsMultiLineAST(t *testing.T) {
	t.Parallel()
	src := strings.Join([]string{
		"package demo",                    // L1
		"",                                // L2
		"func Compute(a, b int) int {",    // L3
		"\tsum := a + b",                  // L4
		"\tlabel := \"ok\"",               // L5
		"\tif label != \"\" && sum > 0 {", // L6 (paused)
		"\t\treturn sum",                  // L7
		"\t}",                             // L8
		"\tfuture := 99",                  // L9 (after paused line)
		"\treturn future",                 // L10
		"}",                               // L11
	}, "\n") + "\n"

	app, ws := newEditorM1TestApp(t, map[string]string{
		"go.mod":  "module example.com/demo\n\ngo 1.24\n",
		"main.go": src,
	})
	mainPath := filepath.Join(ws, "main.go")
	app.openFileTab(mainPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	snap := &dap.Snapshot{
		State:       "paused",
		CurrentPath: tab.doc.AbsPath,
		CurrentLine: 6,
		Variables: []dap.Variable{
			{Name: "a", Value: "10", Type: "int"},
			{Name: "b", Value: "32", Type: "int"},
			{Name: "sum", Value: "42", Type: "int"},
			{Name: "label", Value: `"ok"`, Type: "string"},
			{Name: "future", Value: "99", Type: "int"},
		},
	}

	p := theme.Resolve(theme.Dark, true)
	curSnap := snap
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.editorPaneWithDebug(c, p, tab, curSnap)
		})
	}, 1100, 620)

	tt.Frame()
	firstKey := tab.inlineDbgCacheKey
	if firstKey == "" {
		t.Fatal("expected inlineDbgCacheKey to be populated when paused")
	}
	if len(tab.inlineDbgLines) < 3 {
		t.Fatalf("expected AST inline debug vars across >=3 lines, got %+v", tab.inlineDbgLines)
	}

	byLine := make(map[int]string, len(tab.inlineDbgLines))
	for _, il := range tab.inlineDbgLines {
		byLine[il.Line] = engine.FormatInlineDebugLine(il.Vars)
	}
	if !strings.Contains(byLine[3], "a = 10") || !strings.Contains(byLine[3], "b = 32") {
		t.Fatalf("expected params a,b on line 3, got %q (all=%+v)", byLine[3], byLine)
	}
	if !strings.Contains(byLine[4], "sum = 42") {
		t.Fatalf("expected sum on line 4, got %q", byLine[4])
	}
	if !strings.Contains(byLine[5], `label = "ok"`) {
		t.Fatalf("expected label on line 5, got %q", byLine[5])
	}
	if _, hasFuture := byLine[9]; hasFuture {
		t.Fatalf("variable declared after paused line must not appear on line 9: %+v", byLine)
	}

	// Verify built editor.Inlay slice uses distinct line-end offsets and Trailing+Ellipsis.
	inlays := buildInlineDebugInlays(tab, curSnap)
	if len(inlays) != len(tab.inlineDbgLines) {
		t.Fatalf("expected %d inlays, got %d", len(tab.inlineDbgLines), len(inlays))
	}
	seenOff := make(map[int]bool, len(inlays))
	for i, inl := range inlays {
		wantOff := tab.doc.Buffer.Offset(editor.Pos{Line: tab.inlineDbgLines[i].Line - 1, Col: 1 << 20})
		if inl.Offset != wantOff {
			t.Fatalf("inlay[%d] offset=%d, want line-end %d", i, inl.Offset, wantOff)
		}
		if !inl.Trailing || inl.Ellipsis != "…" {
			t.Fatalf("inlay[%d] expected Trailing=true and Ellipsis='…', got %+v", i, inl)
		}
		if seenOff[inl.Offset] {
			t.Fatalf("duplicate inlay offset %d", inl.Offset)
		}
		seenOff[inl.Offset] = true
	}

	// Second frame with identical snapshot reuses cache key cleanly.
	tt.Frame()
	if tab.inlineDbgCacheKey != firstKey {
		t.Fatalf("expected cache key stable across identical frames: %q vs %q", tab.inlineDbgCacheKey, firstKey)
	}

	// Updating a variable value invalidates cache and refreshes inline text.
	curSnap = &dap.Snapshot{
		State:       "paused",
		CurrentPath: tab.doc.AbsPath,
		CurrentLine: 6,
		Variables: []dap.Variable{
			{Name: "a", Value: "10", Type: "int"},
			{Name: "b", Value: "32", Type: "int"},
			{Name: "sum", Value: "100", Type: "int"},
			{Name: "label", Value: `"ok"`, Type: "string"},
		},
	}
	tt.Frame()
	if tab.inlineDbgCacheKey == firstKey {
		t.Fatal("expected cache key to invalidate when variable value changes")
	}
	foundUpdated := false
	for _, il := range tab.inlineDbgLines {
		if il.Line == 4 && strings.Contains(engine.FormatInlineDebugLine(il.Vars), "sum = 100") {
			foundUpdated = true
		}
	}
	if !foundUpdated {
		t.Fatalf("expected updated sum = 100 on line 4, got %+v", tab.inlineDbgLines)
	}

	// Returning to idle clears cached inline debug state cleanly.
	curSnap = &dap.Snapshot{State: "idle"}
	tt.Frame()
	if tab.inlineDbgCacheKey != "" || len(tab.inlineDbgLines) != 0 {
		t.Fatalf("expected idle debug state to clear cached inline debug lines, got key=%q lines=%+v", tab.inlineDbgCacheKey, tab.inlineDbgLines)
	}
}

func TestEditorM1ASTSelectionExtendAndShrink(t *testing.T) {
	t.Parallel()
	src := "package demo\n\nfunc Calc(x int) int {\n\tvalue := x + 1\n\treturn value\n}\n"
	app, ws := newEditorM1TestApp(t, map[string]string{
		"go.mod":  "module example.com/demo\n\ngo 1.24\n",
		"calc.go": src,
	})
	calcPath := filepath.Join(ws, "calc.go")
	app.openFileTab(calcPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}
	st := tab.editor

	// Ensure ActionExtendSelection & ActionShrinkSelection are NOT in editorDirectCommands
	// and map to editor.NoCommand on st.Bindings so app-level dispatch handles AST selection.
	if _, direct := editorDirectCommands[keymap.ActionExtendSelection]; direct {
		t.Fatal("ActionExtendSelection must not be in editorDirectCommands")
	}
	if _, direct := editorDirectCommands[keymap.ActionShrinkSelection]; direct {
		t.Fatal("ActionShrinkSelection must not be in editorDirectCommands")
	}
	extMods, extKey := testActionStroke(t, app, keymap.ActionExtendSelection)
	shrMods, shrKey := testActionStroke(t, app, keymap.ActionShrinkSelection)
	foundExtNoCmd, foundShrNoCmd := false, false
	for _, b := range app.editorBindings() {
		if b.Mods == extMods && b.Key == extKey && b.Command == editor.NoCommand {
			foundExtNoCmd = true
		}
		if b.Mods == shrMods && b.Key == shrKey && b.Command == editor.NoCommand {
			foundShrNoCmd = true
		}
	}
	if !foundExtNoCmd || !foundShrNoCmd {
		t.Fatalf("expected Extend/Shrink strokes bound to editor.NoCommand (ext=%v shr=%v)", foundExtNoCmd, foundShrNoCmd)
	}

	// Prepare nested AST selection spans around "value" on line 4.
	wordStart := strings.Index(src, "value := x + 1")
	wordEnd := wordStart + len("value")
	stmtStart := wordStart
	stmtEnd := wordStart + len("value := x + 1")
	funcStart := strings.Index(src, "func Calc")
	funcEnd := strings.LastIndex(src, "}") + 1
	caret := wordStart + 2 // inside "value"

	st.Select(caret, caret)
	app.selRangeStack = []engine.SelectionSpan{
		{StartOffset: wordStart, EndOffset: wordEnd},
		{StartOffset: stmtStart, EndOffset: stmtEnd},
		{StartOffset: funcStart, EndOffset: funcEnd},
	}
	app.selRangeDocAbs = tab.doc.AbsPath
	app.selRangeDocVer = tab.doc.Buffer.Version()
	app.selRangeBaseStart = caret
	app.selRangeBaseEnd = caret
	app.selRangeIdx = -1

	// Step outward through all 3 AST spans.
	app.extendASTSelection(tab, st)
	if s, e := normalizedSelection(st); s != wordStart || e != wordEnd || app.selRangeIdx != 0 {
		t.Fatalf("extend #1 = [%d,%d] idx=%d, want [%d,%d] idx=0", s, e, app.selRangeIdx, wordStart, wordEnd)
	}
	app.extendASTSelection(tab, st)
	if s, e := normalizedSelection(st); s != stmtStart || e != stmtEnd || app.selRangeIdx != 1 {
		t.Fatalf("extend #2 = [%d,%d] idx=%d, want [%d,%d] idx=1", s, e, app.selRangeIdx, stmtStart, stmtEnd)
	}
	app.extendASTSelection(tab, st)
	if s, e := normalizedSelection(st); s != funcStart || e != funcEnd || app.selRangeIdx != 2 {
		t.Fatalf("extend #3 = [%d,%d] idx=%d, want [%d,%d] idx=2", s, e, app.selRangeIdx, funcStart, funcEnd)
	}
	// Clamped at outermost span.
	app.extendASTSelection(tab, st)
	if s, e := normalizedSelection(st); s != funcStart || e != funcEnd || app.selRangeIdx != 2 {
		t.Fatalf("extend #4 (clamped) = [%d,%d] idx=%d, want [%d,%d] idx=2", s, e, app.selRangeIdx, funcStart, funcEnd)
	}

	// Step inward back to original caret base selection.
	app.shrinkASTSelection(tab, st)
	if s, e := normalizedSelection(st); s != stmtStart || e != stmtEnd || app.selRangeIdx != 1 {
		t.Fatalf("shrink #1 = [%d,%d] idx=%d, want [%d,%d] idx=1", s, e, app.selRangeIdx, stmtStart, stmtEnd)
	}
	app.shrinkASTSelection(tab, st)
	if s, e := normalizedSelection(st); s != wordStart || e != wordEnd || app.selRangeIdx != 0 {
		t.Fatalf("shrink #2 = [%d,%d] idx=%d, want [%d,%d] idx=0", s, e, app.selRangeIdx, wordStart, wordEnd)
	}
	app.shrinkASTSelection(tab, st)
	if s, e := normalizedSelection(st); s != caret || e != caret || app.selRangeIdx != -1 {
		t.Fatalf("shrink #3 (base restore) = [%d,%d] idx=%d, want [%d,%d] idx=-1", s, e, app.selRangeIdx, caret, caret)
	}

	// Re-extending from restored base reuses cached stack synchronously.
	app.extendASTSelection(tab, st)
	if s, e := normalizedSelection(st); s != wordStart || e != wordEnd || app.selRangeIdx != 0 {
		t.Fatalf("re-extend from base = [%d,%d] idx=%d, want [%d,%d] idx=0", s, e, app.selRangeIdx, wordStart, wordEnd)
	}

	// Fallback when stack is empty (no LSP ready): uses MyGo SelectLarger / SelectSmaller.
	app.selRangeStack = nil
	app.selRangeIdx = -1
	st.Select(caret, caret)
	app.extendASTSelection(tab, st)
	if s, e := normalizedSelection(st); s == e || tab.doc.Buffer.Slice(s, e) != "value" {
		t.Fatalf("fallback extendASTSelection selected %q [%d,%d], want \"value\"", tab.doc.Buffer.Slice(s, e), s, e)
	}
	app.shrinkASTSelection(tab, st)
	if s, e := normalizedSelection(st); s != e {
		t.Fatalf("fallback shrinkASTSelection left [%d,%d], want collapsed caret", s, e)
	}
}

func TestEditorM1DocumentHighlightsTextBackgrounds(t *testing.T) {
	t.Parallel()
	src := "package demo\n\nfunc Double() int {\n\tcount := 1\n\treturn count + count\n}\n"
	app, ws := newEditorM1TestApp(t, map[string]string{
		"go.mod":    "module example.com/demo\n\ngo 1.24\n",
		"double.go": src,
	})
	filePath := filepath.Join(ws, "double.go")
	app.openFileTab(filePath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	writeOff := strings.Index(src, "count := 1")
	readOff1 := strings.Index(src, "count + count")
	readOff2 := strings.LastIndex(src, "count")

	tab.docHighlightKey = tab.doc.AbsPath + ":0:35"
	tab.docHighlights = []engine.HighlightSpan{
		{StartOffset: writeOff, EndOffset: writeOff + len("count"), Kind: lsp.HighlightWrite},
		{StartOffset: readOff1, EndOffset: readOff1 + len("count"), Kind: lsp.HighlightRead},
		{StartOffset: readOff2, EndOffset: readOff2 + len("count"), Kind: lsp.HighlightText},
	}

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.editorPane(c, p, tab)
		})
	}, 1100, 620)
	tt.Frame()

	bgs := tab.editor.TextBackgrounds
	if len(bgs) != 3 {
		t.Fatalf("expected 3 TextBackgrounds, got %d (%+v)", len(bgs), bgs)
	}
	wantWrite := p.Warning.Alpha(0.24)
	wantRead := p.Accent.Alpha(0.15)
	if bgs[0].Start != writeOff || bgs[0].End != writeOff+len("count") || bgs[0].Color != wantWrite {
		t.Fatalf("write highlight = %+v, want [%d,%d] %+v", bgs[0], writeOff, writeOff+len("count"), wantWrite)
	}
	if bgs[1].Start != readOff1 || bgs[1].Color != wantRead {
		t.Fatalf("read highlight = %+v, want start=%d %+v", bgs[1], readOff1, wantRead)
	}
	if bgs[2].Start != readOff2 || bgs[2].Color != wantRead {
		t.Fatalf("text highlight = %+v, want start=%d %+v", bgs[2], readOff2, wantRead)
	}
	if bgs[0].Color == bgs[1].Color {
		t.Fatal("expected distinct colors for write vs read document highlights")
	}

	// Editing the buffer advances Version and immediately clears stale highlights.
	tab.doc.Buffer.Edit(editor.Edit{Start: tab.doc.Buffer.Len(), End: tab.doc.Buffer.Len(), Text: "// edited\n"})
	tt.Frame()
	if len(tab.docHighlights) != 0 || len(tab.editor.TextBackgrounds) != 0 {
		t.Fatalf("expected stale docHighlights cleared after edit, got spans=%d bgs=%d", len(tab.docHighlights), len(tab.editor.TextBackgrounds))
	}
}

func TestEditorM1BreakpointGutterDisabledLogpointAndMuted(t *testing.T) {
	t.Parallel()
	src := strings.Join([]string{
		"package demo",
		"",
		"func Run(x int) int {",
		"\ta := x + 1", // L4: enabled conditional
		"\tb := a * 2", // L5
		"\tc := b + 3", // L6: disabled
		"\td := c - 1", // L7
		"\te := d + 4", // L8: logpoint
		"\tf := e * 2", // L9
		"\treturn f",   // L10: AI breakpoint
		"}",
	}, "\n") + "\n"

	app, ws := newEditorM1TestApp(t, map[string]string{
		"go.mod": "module example.com/demo\n\ngo 1.24\n",
		"run.go": src,
	})
	runPath := filepath.Join(ws, "run.go")
	ctx := context.Background()

	// L4: enabled conditional breakpoint
	if _, err := app.eng.ToggleBreakpoint(ctx, runPath, 4, "x > 0", "user"); err != nil {
		t.Fatal(err)
	}
	// L6: disabled breakpoint
	if _, err := app.eng.ToggleBreakpoint(ctx, runPath, 6, "", "user"); err != nil {
		t.Fatal(err)
	}
	if enabled, err := app.eng.ToggleBreakpointEnabled(runPath, 6); err != nil || enabled {
		t.Fatalf("ToggleBreakpointEnabled(L6) = (%v, %v), want (false, nil)", enabled, err)
	}
	// L8: enabled logpoint
	if _, err := app.eng.ToggleBreakpoint(ctx, runPath, 8, "", "user"); err != nil {
		t.Fatal(err)
	}
	if err := app.eng.UpdateBreakpointSpec(runPath, 8, nil, "", "", "d={d}"); err != nil {
		t.Fatal(err)
	}
	// L10: AI-placed normal breakpoint
	if _, err := app.eng.ToggleBreakpoint(ctx, runPath, 10, "", "ai"); err != nil {
		t.Fatal(err)
	}

	app.openFileTab(runPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	tt := ui.NewTester(app.view, 1280, 780)
	// Render several frames so layout rects populate and custom gutter overlays execute Draw/Tooltip/ContextMenu.
	tt.Frame()
	tt.Frame()
	tt.Frame()

	// Only enabled normal breakpoints (L4 -> line0 3, L10 -> line0 9) should receive solid red GutterMark.
	hasSolidMark := func(line0 int) bool {
		for _, m := range tab.editor.GutterMarks {
			if m.Line == line0 {
				return true
			}
		}
		return false
	}
	if !hasSolidMark(3) || !hasSolidMark(9) {
		t.Fatalf("expected solid GutterMarks on enabled normal lines 4 & 10, got %+v", tab.editor.GutterMarks)
	}
	if hasSolidMark(5) || hasSolidMark(7) {
		t.Fatalf("disabled (L6) and logpoint (L8) must NOT use solid GutterMarks, got %+v", tab.editor.GutterMarks)
	}

	// Verify openBreakpointsModalFor and rich tooltips for logpoint, disabled, conditional, and muted breakpoints.
	bps := app.eng.BreakpointsForFile(runPath)
	var condBP, disBP, logBP engine.Breakpoint
	for _, bp := range bps {
		switch bp.Line {
		case 4:
			condBP = bp
		case 6:
			disBP = bp
		case 8:
			logBP = bp
		}
	}
	if logBP.LogMessage != "d={d}" {
		t.Fatalf("expected logpoint at L8, got %+v", logBP)
	}
	if tip := app.breakpointTooltip(logBP, false); !strings.Contains(tip, "Logpoint: d={d}") {
		t.Fatalf("expected logpoint tooltip, got %q", tip)
	}
	if tip := app.breakpointTooltip(disBP, false); !strings.Contains(tip, "Disabled") {
		t.Fatalf("expected disabled tooltip, got %q", tip)
	}
	if tip := app.breakpointTooltip(condBP, true); !strings.Contains(tip, "Muted") || !strings.Contains(tip, "x > 0") {
		t.Fatalf("expected muted+condition tooltip, got %q", tip)
	}
	app.openBreakpointsModalFor(logBP)
	if !app.breakpointsOpen || app.bpCondKey != breakpointKey(logBP) || app.bpLogMsgInput != "d={d}" {
		t.Fatalf("openBreakpointsModalFor state mismatch: open=%v key=%q log=%q", app.breakpointsOpen, app.bpCondKey, app.bpLogMsgInput)
	}
	tt.Frame()
	app.breakpointsOpen = false
	tt.Frame()

	// Globally mute breakpoints -> zero solid red GutterMarks, renders hollow muted rings across frames without panic.
	if err := app.eng.SetBreakpointsMuted(ctx, true); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Frame()
	if len(tab.editor.GutterMarks) != 0 {
		t.Fatalf("expected 0 solid GutterMarks while globally muted, got %+v", tab.editor.GutterMarks)
	}

	// Unmute -> enabled normal marks return cleanly.
	if err := app.eng.SetBreakpointsMuted(ctx, false); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !hasSolidMark(3) || !hasSolidMark(9) {
		t.Fatalf("expected solid GutterMarks restored after unmute, got %+v", tab.editor.GutterMarks)
	}
}

func TestEditorM1CodeLensActionBarAndEligibility(t *testing.T) {
	t.Parallel()
	app, ws := newEditorM1TestApp(t, map[string]string{
		"go.mod":   "module example.com/demo\n\ngo 1.24\n",
		"go.work":  "go 1.24\n\nuse .\n",
		"gen.go":   "package demo\n\n//go:generate stringer -type=Mode\ntype Mode int\n",
		"plain.go": "package demo\n\nfunc Hello() {}\n",
	})

	open := func(rel string) *editorTab {
		app.openFileTab(filepath.Join(ws, rel))
		return app.currentTab()
	}
	modTab := open("go.mod")
	workTab := open("go.work")
	genTab := open("gen.go")
	plainTab := open("plain.go")

	if !tabSupportsCodeLens(modTab) || !tabSupportsCodeLens(workTab) || !tabSupportsCodeLens(genTab) {
		t.Fatalf("expected go.mod, go.work, and //go:generate file to support CodeLens")
	}
	if tabSupportsCodeLens(plainTab) {
		t.Fatalf("ordinary .go file without //go:generate must not trigger CodeLens")
	}

	// Populate 7 CodeLenses on go.mod and verify up to 6 clickable pills + "+1" overflow badge render.
	modTab.codeLenses = []engine.CodeLensInfo{
		{Line: 1, Title: "run go mod tidy", Command: "gopls.tidy"},
		{Line: 3, Title: "Check for upgrades", Command: "gopls.check_upgrades"},
		{Line: 4, Title: "Upgrade transitive", Command: "gopls.upgrade_dependency"},
		{Line: 5, Title: "Run govulncheck", Command: "gopls.run_govulncheck"},
		{Line: 6, Title: "GC details", Command: "gopls.gc_details"},
		{Line: 7, Title: "Reset vulncheck", Command: "gopls.reset_go_mod_diagnostics"},
		{Line: 8, Title: "Seventh hidden lens", Command: "gopls.extra"},
	}

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.editorPane(c, p, modTab)
		})
	}, 1280, 640)
	tt.Frame()

	if !tt.HasText("L1: run go mod tidy") || !tt.HasText("L3: Check for upgrades") {
		t.Fatal("expected CodeLens pills to render in the 24px action bar")
	}
	if !tt.HasText("+1") {
		t.Fatal("expected +1 overflow indicator when >6 CodeLenses are present")
	}
	if tt.HasText("Seventh hidden lens") {
		t.Fatal("expected CodeLens pill bar capped at 6 pills")
	}

	// Clearing lenses hides the bar cleanly on subsequent frames.
	modTab.codeLenses = nil
	tt.Frame()
	if tt.HasText("L1: run go mod tidy") {
		t.Fatal("expected CodeLens bar hidden when codeLenses is empty")
	}
}
