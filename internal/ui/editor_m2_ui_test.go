package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/theme"
)

func findPostfixCompletion(t *testing.T, items []editor.Completion, suffix string) editor.Completion {
	t.Helper()
	for _, it := range items {
		if it.Label == suffix && strings.HasPrefix(it.Detail, "postfix ·") {
			return it
		}
	}
	t.Fatalf("postfix completion %q not found in %+v", suffix, items)
	return editor.Completion{}
}

func TestEditorM2PostfixAtomicExpansionAndSingleUndo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := theme.Resolve(theme.Dark, true)

	t.Run("err_partial_prefix_via_editor_pane_hook", func(t *testing.T) {
		origSrc := strings.Join([]string{
			"package demo",
			"",
			"type Order struct{}",
			"",
			"func save() error { return nil }",
			"",
			"func foo() (*Order, error) {",
			"\tsave().er",
			"\treturn nil, nil",
			"}",
		}, "\n") + "\n"

		app, ws := newEditorM1TestApp(t, map[string]string{
			"go.mod":  "module example.com/demo\n\ngo 1.24\n",
			"main.go": origSrc,
		})
		mainPath := filepath.Join(ws, "main.go")
		app.openFileTab(mainPath)
		tab := app.currentTab()
		if tab == nil {
			t.Fatal("expected active tab")
		}
		st := tab.editor

		offset := strings.Index(origSrc, "save().er") + len("save().er")
		st.Select(offset, offset)
		compVer := tab.doc.Buffer.Version()
		tab.lastVersion = compVer

		items, err := app.eng.Complete(ctx, tab.doc, offset)
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		errItem := findPostfixCompletion(t, items, "err")
		cand, ok := app.eng.LookupPostfixCandidate(tab.doc.AbsPath, compVer, errItem.Label, errItem.Detail)
		if !ok {
			t.Fatal("LookupPostfixCandidate failed for .err")
		}

		// Render one frame with MyGo completion popup open so RenderCompletions populates tab.comp*.
		st.ShowCompletions(cand.DotOffset+1, items)
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() {
				app.editorPane(c, p, tab)
			})
		}, 1000, 600)
		tt.Frame()
		if !tab.compOpen || tab.compSelLabel != "err" || tab.compSelDetail != errItem.Detail {
			t.Fatalf("expected completion state tracked: open=%v label=%q detail=%q", tab.compOpen, tab.compSelLabel, tab.compSelDetail)
		}

		// Simulate MyGo's completion popup accepting "err" (replaces "er" -> "err" and closes popup).
		tab.doc.Buffer.Edit(editor.Edit{Start: cand.DotOffset + 1, End: offset, Text: errItem.Insert})
		st.Select(cand.DotOffset+1+len(errItem.Insert), cand.DotOffset+1+len(errItem.Insert))
		st.ShowCompletions(-1, nil)

		// Next frame must detect completion accept, collapse MyGo's suffix edit, and atomically expand.
		tt.Frame()

		wantExpanded := strings.Join([]string{
			"package demo",
			"",
			"type Order struct{}",
			"",
			"func save() error { return nil }",
			"",
			"func foo() (*Order, error) {",
			"\tif err := save(); err != nil {",
			"\t\treturn nil, err",
			"\t}",
			"\treturn nil, nil",
			"}",
		}, "\n") + "\n"
		if got := tab.doc.Buffer.String(); got != wantExpanded {
			t.Fatalf("expanded buffer mismatch:\ngot:\n%s\nwant:\n%s", got, wantExpanded)
		}
		if got, want := st.Cursor(), cand.ExprStart+cand.CaretDelta; got != want {
			t.Fatalf("caret after .err = %d, want %d", got, want)
		}

		// Real struct field must never be misidentified as a postfix template.
		if app.tryApplyPostfixCompletion(tab, st, tab.doc.Buffer.Version(), "err", "error") {
			t.Fatal("real struct field Detail='error' must not trigger postfix expansion")
		}

		// A SINGLE Undo() must cleanly restore the exact pre-expansion buffer (`save().er`)!
		if !tab.doc.Buffer.Undo() {
			t.Fatal("expected Undo() to succeed")
		}
		if got := tab.doc.Buffer.String(); got != origSrc {
			t.Fatalf("buffer after single Undo() mismatch:\ngot:\n%s\nwant:\n%s", got, origSrc)
		}
	})

	t.Run("exact_suffix_err_enter_and_escape", func(t *testing.T) {
		origSrc := strings.Join([]string{
			"package demo",
			"",
			"type Order struct{}",
			"",
			"func foo(err error) (*Order, error) {",
			"\terr.err",
			"\treturn nil, nil",
			"}",
		}, "\n") + "\n"

		app, ws := newEditorM1TestApp(t, map[string]string{
			"go.mod":  "module example.com/demo\n\ngo 1.24\n",
			"main.go": origSrc,
		})
		app.openFileTab(filepath.Join(ws, "main.go"))
		tab := app.currentTab()
		st := tab.editor

		offset := strings.Index(origSrc, "err.err") + len("err.err")
		st.Select(offset, offset)
		compVer := tab.doc.Buffer.Version()
		items, err := app.eng.Complete(ctx, tab.doc, offset)
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		errItem := findPostfixCompletion(t, items, "err")
		cand, ok := app.eng.LookupPostfixCandidate(tab.doc.AbsPath, compVer, errItem.Label, errItem.Detail)
		if !ok {
			t.Fatal("LookupPostfixCandidate failed for err.err")
		}

		tt := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() {
				app.editorPane(c, p, tab)
			})
		}, 1000, 600)

		// Escape dismisses popup without expanding exact-suffix `err.err`.
		st.ShowCompletions(cand.DotOffset+1, items)
		tt.Frame()
		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		if got := tab.doc.Buffer.String(); got != origSrc {
			t.Fatalf("Escape on err.err must not expand buffer, got:\n%s", got)
		}

		// Re-open popup and press Enter: even though typed ("err") == Insert ("err"),
		// exact-suffix postfix expands cleanly and undoes in a single step.
		st.ShowCompletions(cand.DotOffset+1, items)
		tt.Frame()
		tt.Key(0, ui.KeyEnter)
		tt.Frame()

		wantExpanded := strings.Join([]string{
			"package demo",
			"",
			"type Order struct{}",
			"",
			"func foo(err error) (*Order, error) {",
			"\tif err != nil {",
			"\t\treturn nil, err",
			"\t}",
			"\treturn nil, nil",
			"}",
		}, "\n") + "\n"
		if got := tab.doc.Buffer.String(); got != wantExpanded {
			t.Fatalf("err.err expansion mismatch:\ngot:\n%s\nwant:\n%s", got, wantExpanded)
		}
		if got, want := st.Cursor(), cand.ExprStart+cand.CaretDelta; got != want {
			t.Fatalf("caret after err.err = %d, want %d", got, want)
		}
		if !tab.doc.Buffer.Undo() {
			t.Fatal("expected Undo() to succeed for err.err")
		}
		if got := tab.doc.Buffer.String(); got != origSrc {
			t.Fatalf("err.err after single Undo() mismatch:\ngot:\n%s\nwant:\n%s", got, origSrc)
		}
	})

	t.Run("nn_and_forr_atomic_and_single_undo", func(t *testing.T) {
		cases := []struct {
			name        string
			src         string
			marker      string
			suffix      string
			wantContain string
		}{
			{
				name:        "nn",
				src:         "package demo\n\nfunc f(order *int) {\n\torder.n\n}\n",
				marker:      "order.n",
				suffix:      "nn",
				wantContain: "\tif order != nil {\n\t\t\n\t}\n",
			},
			{
				name:        "forr",
				src:         "package demo\n\nfunc f(orders []int) {\n\torders.for\n}\n",
				marker:      "orders.for",
				suffix:      "forr",
				wantContain: "\tfor _, order := range orders {\n\t\t\n\t}\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				app, ws := newEditorM1TestApp(t, map[string]string{
					"go.mod":  "module example.com/demo\n\ngo 1.24\n",
					"main.go": tc.src,
				})
				app.openFileTab(filepath.Join(ws, "main.go"))
				tab := app.currentTab()
				st := tab.editor

				offset := strings.Index(tc.src, tc.marker) + len(tc.marker)
				st.Select(offset, offset)
				compVer := tab.doc.Buffer.Version()
				items, err := app.eng.Complete(ctx, tab.doc, offset)
				if err != nil {
					t.Fatalf("Complete: %v", err)
				}
				it := findPostfixCompletion(t, items, tc.suffix)
				cand, ok := app.eng.LookupPostfixCandidate(tab.doc.AbsPath, compVer, it.Label, it.Detail)
				if !ok {
					t.Fatalf("LookupPostfixCandidate failed for .%s", tc.suffix)
				}

				// Simulate MyGo replacing typed prefix with suffix before hook fires.
				tab.doc.Buffer.Edit(editor.Edit{Start: cand.DotOffset + 1, End: offset, Text: it.Insert})
				st.Select(cand.DotOffset+1+len(it.Insert), cand.DotOffset+1+len(it.Insert))

				if !app.tryApplyPostfixCompletion(tab, st, compVer, it.Label, it.Detail) {
					t.Fatalf("tryApplyPostfixCompletion returned false for .%s", tc.suffix)
				}
				if got := tab.doc.Buffer.String(); !strings.Contains(got, tc.wantContain) {
					t.Fatalf(".%s expanded buffer missing %q:\n%s", tc.suffix, tc.wantContain, got)
				}
				if got, want := st.Cursor(), cand.ExprStart+cand.CaretDelta; got != want {
					t.Fatalf("caret after .%s = %d, want %d", tc.suffix, got, want)
				}

				if !tab.doc.Buffer.Undo() {
					t.Fatalf("expected single Undo() to succeed for .%s", tc.suffix)
				}
				if got := tab.doc.Buffer.String(); got != tc.src {
					t.Fatalf(".%s buffer after single Undo() mismatch:\ngot:\n%s\nwant:\n%s", tc.suffix, got, tc.src)
				}
			})
		}
	})

	t.Run("print_auto_import_fmt_and_single_undo", func(t *testing.T) {
		origSrc := strings.Join([]string{
			"package demo",
			"",
			"func show(v int) {",
			"\tv.pr",
			"}",
		}, "\n") + "\n"

		app, ws := newEditorM1TestApp(t, map[string]string{
			"go.mod":  "module example.com/demo\n\ngo 1.24\n",
			"main.go": origSrc,
		})
		app.openFileTab(filepath.Join(ws, "main.go"))
		tab := app.currentTab()
		st := tab.editor

		offset := strings.Index(origSrc, "v.pr") + len("v.pr")
		st.Select(offset, offset)
		compVer := tab.doc.Buffer.Version()
		items, err := app.eng.Complete(ctx, tab.doc, offset)
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		printItem := findPostfixCompletion(t, items, "print")
		cand, ok := app.eng.LookupPostfixCandidate(tab.doc.AbsPath, compVer, printItem.Label, printItem.Detail)
		if !ok {
			t.Fatal("LookupPostfixCandidate failed for .print")
		}
		if cand.AutoImportPkg != "fmt" {
			t.Fatalf("expected AutoImportPkg='fmt', got %q", cand.AutoImportPkg)
		}

		// Simulate MyGo replacing "pr" -> "print" before hook fires.
		tab.doc.Buffer.Edit(editor.Edit{Start: cand.DotOffset + 1, End: offset, Text: printItem.Insert})
		st.Select(cand.DotOffset+1+len(printItem.Insert), cand.DotOffset+1+len(printItem.Insert))

		if !app.tryApplyPostfixCompletion(tab, st, compVer, printItem.Label, printItem.Detail) {
			t.Fatal("tryApplyPostfixCompletion returned false for .print")
		}

		gotExpanded := tab.doc.Buffer.String()
		if !strings.Contains(gotExpanded, `import "fmt"`) {
			t.Fatalf("expected auto-imported fmt in buffer:\n%s", gotExpanded)
		}
		wantCall := `fmt.Printf("%+v\n", v)`
		if !strings.Contains(gotExpanded, wantCall) {
			t.Fatalf("expected %q in buffer:\n%s", wantCall, gotExpanded)
		}
		wantCaret := strings.Index(gotExpanded, wantCall) + cand.CaretDelta
		if got := st.Cursor(); got != wantCaret {
			t.Fatalf("caret after .print = %d, want %d (expanded:\n%s)", got, wantCaret, gotExpanded)
		}

		// A SINGLE Undo() must revert BOTH `fmt.Printf(...)` AND `import "fmt"`, restoring `v.pr`!
		if !tab.doc.Buffer.Undo() {
			t.Fatal("expected single Undo() to succeed for .print")
		}
		if got := tab.doc.Buffer.String(); got != origSrc {
			t.Fatalf(".print buffer after single Undo() mismatch:\ngot:\n%s\nwant:\n%s", got, origSrc)
		}
	})

	t.Run("space_dismiss_never_expands_and_local_filter_enter_expands", func(t *testing.T) {
		origSrc := strings.Join([]string{
			"package demo",
			"",
			"func save() error { return nil }",
			"",
			"func run() error {",
			"\tsave().",
			"\treturn nil",
			"}",
		}, "\n") + "\n"

		app, ws := newEditorM1TestApp(t, map[string]string{
			"go.mod":  "module example.com/demo\n\ngo 1.24\n",
			"main.go": origSrc,
		})
		app.openFileTab(filepath.Join(ws, "main.go"))
		tab := app.currentTab()
		st := tab.editor

		dotAfter := strings.Index(origSrc, "save().") + len("save().")
		st.Select(dotAfter, dotAfter)
		items, err := app.eng.Complete(ctx, tab.doc, dotAfter)
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		errItem := findPostfixCompletion(t, items, "err")
		st.ShowCompletions(dotAfter, items)

		tt := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() {
				app.editorPane(c, p, tab)
			})
		}, 1000, 600)
		tt.Frame()

		// Typing "er" locally filters the already-open MyGo popup without re-calling OnCompletion.
		tt.Type("er")
		tt.Frame()
		if !tab.compOpen || tab.compSelLabel != "err" || tab.compSelDetail != errItem.Detail {
			t.Fatalf("expected filtered popup on 'err': open=%v label=%q detail=%q", tab.compOpen, tab.compSelLabel, tab.compSelDetail)
		}
		preExpand := tab.doc.Buffer.String()
		if !strings.Contains(preExpand, "\tsave().er\n") {
			t.Fatalf("expected save().er before Enter, got:\n%s", preExpand)
		}

		// Pressing Enter expands cleanly via live fallback and single Undo restores save().er.
		tt.Key(0, ui.KeyEnter)
		tt.Frame()
		if got := tab.doc.Buffer.String(); !strings.Contains(got, "if err := save(); err != nil {\n\t\treturn err\n\t}") {
			t.Fatalf("expected .err expansion after local filter + Enter, got:\n%s", got)
		}
		if !tab.doc.Buffer.Undo() {
			t.Fatal("expected single Undo() to succeed")
		}
		if got := tab.doc.Buffer.String(); got != preExpand {
			t.Fatalf("single Undo() after local-filter Enter mismatch:\ngot:\n%s\nwant:\n%s", got, preExpand)
		}

		// Typing a space to dismiss popup must NEVER trigger postfix expansion.
		curOff := strings.Index(preExpand, "save().er") + len("save().er")
		st.Select(curOff, curOff)
		st.ShowCompletions(dotAfter, items)
		tt.Frame()
		tt.Type(" ")
		tt.Frame()
		if got := tab.doc.Buffer.String(); strings.Contains(got, "if err :=") {
			t.Fatalf("typing space to dismiss popup must not trigger postfix expansion:\n%s", got)
		}
	})
}

func TestEditorM2InterfaceGutterRenderAndPerf1000Lines(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString("package demo\n")
	b.WriteString("\n")
	b.WriteString("// Runner executes jobs.\n")
	b.WriteString("type Runner interface {\n") // line0 = 3
	b.WriteString("\tRun() error\n")
	b.WriteString("}\n")
	b.WriteString("\n")
	b.WriteString("// LocalRunner implements Runner.\n")
	b.WriteString("type LocalRunner struct{}\n") // line0 = 8
	b.WriteString("\n")
	b.WriteString("func (LocalRunner) Run() error { return nil }\n")
	for i := 1; i <= 335; i++ {
		fmt.Fprintf(&b, "\nfunc helper%03d() int {\n\treturn %d\n}\n", i, i)
	}
	bigSrc := b.String()
	if lines := strings.Count(bigSrc, "\n"); lines < 1000 {
		t.Fatalf("expected >= 1000 lines, got %d", lines)
	}

	app, ws := newEditorM1TestApp(t, map[string]string{
		"go.mod":    "module example.com/demo\n\ngo 1.24\n",
		"main.go":   bigSrc,
		"iface.go":  "package demo\n\ntype Reader interface {\n\tRead(p []byte) (int, error)\n}\n",
		"impl_a.go": "package demo\n\ntype ImplA struct{}\n\nfunc (ImplA) Run() error { return nil }\n",
		"impl_b.go": "package demo\n\ntype ImplB struct{}\n\nfunc (ImplB) Run() error { return nil }\n",
	})

	mainPath := filepath.Join(ws, "main.go")
	ifacePath := filepath.Join(ws, "iface.go")
	implAPath := filepath.Join(ws, "impl_a.go")
	implBPath := filepath.Join(ws, "impl_b.go")

	app.openFileTab(mainPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	downMark := engine.IfaceGutterMark{
		Line0:     3,
		Direction: "down",
		Symbol:    "Runner",
		Count:     2,
		Targets: []engine.LocationInfo{
			{Path: implAPath, RelPath: "impl_a.go", Line: 3, Col: 6, Preview: "type ImplA struct{}"},
			{Path: implBPath, RelPath: "impl_b.go", Line: 3, Col: 6, Preview: "type ImplB struct{}"},
		},
		Choices: []engine.NavChoice{
			{Location: engine.LocationInfo{Path: implAPath, RelPath: "impl_a.go", Line: 3, Col: 6, Preview: "type ImplA struct{}"}, Kind: "impl"},
			{Location: engine.LocationInfo{Path: implBPath, RelPath: "impl_b.go", Line: 3, Col: 6, Preview: "type ImplB struct{}"}, Kind: "impl"},
		},
	}
	upMark := engine.IfaceGutterMark{
		Line0:     8,
		Direction: "up",
		Symbol:    "LocalRunner",
		Count:     1,
		Targets: []engine.LocationInfo{
			{Path: ifacePath, RelPath: "iface.go", Line: 3, Col: 6, Preview: "io.Reader"},
		},
	}

	// Populate both visible marks (lines 3 & 8) plus 100 off-screen marks across the 1000-line file.
	marks := map[int]engine.IfaceGutterMark{
		downMark.Line0: downMark,
		upMark.Line0:   upMark,
	}
	for ln := 40; ln < 990; ln += 10 {
		dir := "up"
		if ln%20 == 0 {
			dir = "down"
		}
		marks[ln] = engine.IfaceGutterMark{
			Line0:     ln,
			Direction: dir,
			Symbol:    fmt.Sprintf("Sym%d", ln),
			Count:     1,
			Targets:   []engine.LocationInfo{{Path: ifacePath, RelPath: "iface.go", Line: 3, Col: 6}},
		}
	}
	tab.ifaceMarks = marks
	tab.ifaceMarksVer = tab.doc.Buffer.Version()

	tt := ui.NewTester(app.view, 1280, 720)
	// Warmup frames so editor layout populates TextX() and VisibleLines().
	tt.Frame()
	tt.Frame()

	if !tt.HasText("↑") {
		t.Fatal("expected ↑ interface gutter badge to render")
	}
	if !tt.HasText("↓") {
		t.Fatal("expected ↓ interface gutter badge to render")
	}

	upTip := app.ifaceGutterTooltip(upMark)
	downTip := app.ifaceGutterTooltip(downMark)
	if !strings.Contains(upTip, "io.Reader") {
		t.Fatalf("expected ↑ tooltip to reference target interface, got %q", upTip)
	}
	if !strings.Contains(downTip, "2") {
		t.Fatalf("expected ↓ tooltip to include implementer count, got %q", downTip)
	}

	// Clicking a 1-target ↑ mark must jump directly to iface.go and push nav history.
	if err := tt.Click(upTip); err != nil {
		t.Fatalf("click ↑ mark (%q): %v", upTip, err)
	}
	tt.Frame()
	if app.activeAbs != filepath.Clean(ifacePath) {
		t.Fatalf("expected direct jump to %s, active=%s", filepath.Clean(ifacePath), app.activeAbs)
	}
	if app.navChoicesOpen {
		t.Fatal("1-target click must jump directly without opening navChoices")
	}
	if len(app.navBack) == 0 {
		t.Fatal("expected direct jump to push navigation history")
	}

	// Return to main.go and click the multi-target ↓ mark -> must open navChoices anchored beside gutter.
	app.openFileTab(mainPath)
	tt.Frame()
	tt.Frame()
	if err := tt.Click(downTip); err != nil {
		t.Fatalf("click ↓ mark (%q): %v", downTip, err)
	}
	tt.Frame()
	if !app.navChoicesOpen {
		t.Fatal("expected multi-target ↓ click to open navChoicesOpen")
	}
	if len(app.navChoices) != 2 || app.navChoicesSymbol != "Runner" || app.navChoicesParent {
		t.Fatalf("unexpected navChoices state: len=%d symbol=%q parent=%v", len(app.navChoices), app.navChoicesSymbol, app.navChoicesParent)
	}
	if !app.navChoicesAnchor.Valid {
		t.Fatalf("expected valid popupAnchor beside clicked gutter mark, got %+v", app.navChoicesAnchor)
	}
	app.closeNavChoices()

	// Measure UI build time on the 1000-line file with >100 populated interface gutter marks (< 5ms/frame).
	p := theme.Resolve(theme.Dark, true)
	var totalBuild time.Duration
	var buildCount int
	var measuring bool
	perfTT := ui.NewTester(func(c *ui.Context) {
		var start time.Time
		if measuring {
			start = time.Now()
		}
		ui.Column(c).Fill().Children(func() {
			app.editorPane(c, p, tab)
		})
		if measuring {
			totalBuild += time.Since(start)
			buildCount++
		}
	}, 1280, 720)
	perfTT.Frame()
	perfTT.Frame()

	measuring = true
	const sampleFrames = 20
	for range sampleFrames {
		perfTT.Frame()
	}
	if buildCount == 0 {
		t.Fatal("expected build callback to run during perf measurement")
	}
	avgBuild := totalBuild / time.Duration(buildCount)
	t.Logf("1000-line editorPane UI build time with %d ifaceMarks: avg=%v (%d builds)", len(tab.ifaceMarks), avgBuild, buildCount)
	if avgBuild >= 5*time.Millisecond {
		t.Fatalf("UI build time with 1000-line file and ifaceMarks too slow: avg=%v (want < 5ms)", avgBuild)
	}

	// Editing the buffer advances Version and immediately clears stale ifaceMarks.
	tab.doc.Buffer.Edit(editor.Edit{Start: tab.doc.Buffer.Len(), End: tab.doc.Buffer.Len(), Text: "// edit\n"})
	perfTT.Frame()
	if len(tab.ifaceMarks) != 0 {
		t.Fatalf("expected stale ifaceMarks cleared after buffer edit, got %d", len(tab.ifaceMarks))
	}
}
