package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/theme"
)

type fakeWave2BDepsProvider struct {
	id       string
	manifest string
	loadCh   chan deps.ModuleDescriptor
	graph    *deps.DependencyGraph
}

func (f *fakeWave2BDepsProvider) ID() string          { return f.id }
func (f *fakeWave2BDepsProvider) DisplayName() string { return "Fake " + f.id }

func (f *fakeWave2BDepsProvider) Detect(rootDir string) ([]deps.ModuleDescriptor, bool) {
	mp := filepath.Join(rootDir, f.manifest)
	if _, err := os.Stat(mp); err != nil {
		return nil, false
	}
	return []deps.ModuleDescriptor{{
		ProviderID:   f.id,
		Name:         "example.com/demo-" + f.id,
		RootDir:      filepath.Dir(mp),
		ManifestPath: mp,
	}}, true
}

func (f *fakeWave2BDepsProvider) LoadGraph(_ context.Context, mod deps.ModuleDescriptor) (*deps.DependencyGraph, error) {
	if f.loadCh != nil {
		select {
		case f.loadCh <- mod:
		default:
		}
	}
	if f.graph != nil {
		return f.graph, nil
	}
	return &deps.DependencyGraph{
		ProviderID: f.id,
		Module:     mod,
		Nodes: []*deps.DependencyNode{
			{ID: "github.com/pkg/errors", Name: "github.com/pkg/errors", Version: "v0.9.1", Direct: true, Scope: "direct"},
		},
	}, nil
}

func (f *fakeWave2BDepsProvider) Actions(_ deps.ModuleDescriptor) []deps.BuildAction {
	return []deps.BuildAction{{ID: "tidy", Label: "Tidy", Group: "sync"}}
}

func (f *fakeWave2BDepsProvider) RunAction(_ context.Context, _ deps.ModuleDescriptor, _ string, _ deps.ActionOpts, _ io.Writer) error {
	return nil
}

func (f *fakeWave2BDepsProvider) CheckUpdates(_ context.Context, _ deps.ModuleDescriptor) ([]deps.OutdatedDep, error) {
	return nil, deps.ErrNotSupported
}

func (f *fakeWave2BDepsProvider) CheckVulns(_ context.Context, _ deps.ModuleDescriptor) ([]deps.VulnAlert, error) {
	return nil, deps.ErrNotSupported
}

func (f *fakeWave2BDepsProvider) UpgradeDep(_ context.Context, _ deps.ModuleDescriptor, _, _ string, _ io.Writer) error {
	return deps.ErrNotSupported
}

func (f *fakeWave2BDepsProvider) ExternalLibraries(_ context.Context, _ deps.ModuleDescriptor) ([]deps.ExternalLibRoot, error) {
	return nil, nil
}

func TestQAWave2BManifestSyncRefreshesDepsSidebar(t *testing.T) {
	t.Parallel()
	app, ws := newEditorM1TestApp(t, map[string]string{
		"go.mod":                "module example.com/demo-go\n\ngo 1.24\n",
		"main.go":               "package main\n\nfunc main() {}\n",
		"frontend/package.json": `{"name":"web","version":"1.0.0"}` + "\n",
	})

	goLoadCh := make(chan deps.ModuleDescriptor, 4)
	nodeLoadCh := make(chan deps.ModuleDescriptor, 4)
	app.eng.RegisterDepsProvider(&fakeWave2BDepsProvider{
		id:       "go",
		manifest: "go.mod",
		loadCh:   goLoadCh,
	})
	app.eng.RegisterDepsProvider(&fakeWave2BDepsProvider{
		id:       "node",
		manifest: filepath.Join("frontend", "package.json"),
		loadCh:   nodeLoadCh,
	})

	goModPath := filepath.Clean(filepath.Join(ws, "go.mod"))
	app.ensureDepsState()
	app.extLibsLoaded = true
	app.depsGraphs[goModPath] = &deps.DependencyGraph{
		ProviderID: "go",
		Nodes:      []*deps.DependencyNode{{ID: "stale/mod", Name: "stale/mod", Version: "v0.0.1"}},
	}
	app.depsGraphs["/removed/module/go.mod"] = &deps.DependencyGraph{ProviderID: "go"}
	app.depsErrors[goModPath] = "stale error"

	// Sync error must NOT reload graphs or clear stale error state into loading.
	app.finishManifestSyncOnUI(goModPath, ws, "go", "go.mod", "", false, errors.New("network offline"))
	if app.extLibsLoaded {
		t.Fatal("expected extLibsLoaded invalidated even on sync error")
	}
	if app.depsLoading[goModPath] {
		t.Fatal("failed sync must not kick off deps graph reload")
	}

	// Sync success must prune removed modules and reload the synced module's dependency graph.
	app.extLibsLoaded = true
	app.finishManifestSyncOnUI(goModPath, ws, "go", "go.mod", "", false, nil)

	if app.extLibsLoaded {
		t.Fatal("expected extLibsLoaded=false after manifest sync")
	}
	if _, stillHasRemoved := app.depsGraphs["/removed/module/go.mod"]; stillHasRemoved {
		t.Fatal("expected removed module graph pruned from depsGraphs")
	}
	if !app.depsLoading[goModPath] {
		t.Fatalf("expected synced module %q marked depsLoading=true (loading=%+v)", goModPath, app.depsLoading)
	}
	if _, hasErr := app.depsErrors[goModPath]; hasErr {
		t.Fatalf("expected stale deps error cleared for %q", goModPath)
	}

	select {
	case mod := <-goLoadCh:
		if filepath.Clean(mod.ManifestPath) != goModPath {
			t.Fatalf("expected LoadGraph for %q, got %q", goModPath, mod.ManifestPath)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Dependencies sidebar LoadGraph refresh after manifest sync")
	}

	// Unrelated provider (node) must NOT be needlessly reloaded when syncing go.mod.
	select {
	case mod := <-nodeLoadCh:
		t.Fatalf("unexpected LoadGraph reload for unrelated provider %+v when syncing go.mod", mod)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestQAWave2BPostfixLiveMultiCharAndExactSuffixUndo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := theme.Resolve(theme.Dark, true)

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

	wantExpanded := strings.Join([]string{
		"package demo",
		"",
		"func save() error { return nil }",
		"",
		"func run() error {",
		"\tif err := save(); err != nil {",
		"\t\treturn err",
		"\t}",
		"\treturn nil",
		"}",
	}, "\n") + "\n"

	t.Run("typing_2_chars_after_dot_er_accepts_err", func(t *testing.T) {
		for _, acceptKey := range []struct {
			name string
			key  ui.Key
		}{
			{"enter", ui.KeyEnter},
			{"tab", ui.KeyTab},
		} {
			t.Run(acceptKey.name, func(t *testing.T) {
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

				// Type 2 suffix chars after '.' ("er"), let popup filter to "err", then simulate
				// stale compVer behind by >1 version (proving the old curVer==compVer||compVer+1 cap is gone).
				tt.Type("er")
				tt.Frame()
				if !tab.compOpen || tab.compSelLabel != "err" || tab.compSelDetail != errItem.Detail {
					t.Fatalf("expected popup filtered to err: open=%v label=%q detail=%q", tab.compOpen, tab.compSelLabel, tab.compSelDetail)
				}
				preExpand := tab.doc.Buffer.String()
				if !strings.Contains(preExpand, "\tsave().er\n") {
					t.Fatalf("expected save().er before accept, got:\n%s", preExpand)
				}
				if tab.compVer >= 2 {
					tab.compVer -= 2
				}

				tt.Key(0, acceptKey.key)
				tt.Frame()

				if got := tab.doc.Buffer.String(); got != wantExpanded {
					t.Fatalf("expanded buffer mismatch after .er + %s:\ngot:\n%s\nwant:\n%s", acceptKey.name, got, wantExpanded)
				}
				if !tab.doc.Buffer.Undo() {
					t.Fatalf("expected Undo() to succeed after .er + %s", acceptKey.name)
				}
				if got := tab.doc.Buffer.String(); got != preExpand {
					t.Fatalf("single Undo() after .er + %s mismatch:\ngot:\n%s\nwant:\n%s", acceptKey.name, got, preExpand)
				}
			})
		}
	})

	t.Run("typing_all_3_chars_err_enter_tab_and_undo_restores_err_intact", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			key             ui.Key
			frameBeforeKey  bool
			extraTypedBatch string
		}{
			{"enter_without_frame_after_last_r", ui.KeyEnter, false, "r"},
			{"tab_without_frame_after_last_r", ui.KeyTab, false, "r"},
			{"enter_with_frame_after_last_r", ui.KeyEnter, true, "r"},
			{"tab_with_frame_after_last_r", ui.KeyTab, true, "r"},
			{"enter_typing_2_chars_rr_without_frame", ui.KeyEnter, false, "rr"},
		} {
			t.Run(tc.name, func(t *testing.T) {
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

				if tc.extraTypedBatch == "rr" {
					// Type "e", wait a frame, select "err", then type remaining "rr" in one batch
					// so curVer == compVer + 2 and user manually typed all 3 chars of "err".
					tt.Type("e")
					tt.Frame()
					tab.compOpen = true
					tab.compSelLabel = errItem.Label
					tab.compSelDetail = errItem.Detail
					tt.Type("rr")
				} else {
					// Type "er" -> frame tracks popup on "err", then user manually types final "r".
					tt.Type("er")
					tt.Frame()
					if !tab.compOpen || tab.compSelLabel != "err" {
						t.Fatalf("expected popup on err after typing er: open=%v label=%q", tab.compOpen, tab.compSelLabel)
					}
					tt.Type("r")
					if tc.frameBeforeKey {
						tt.Frame()
					}
				}

				preExpand := tab.doc.Buffer.String()
				if !strings.Contains(preExpand, "\tsave().err\n") {
					t.Fatalf("expected save().err before accept, got:\n%s", preExpand)
				}

				tt.Key(0, tc.key)
				tt.Frame()

				if got := tab.doc.Buffer.String(); got != wantExpanded {
					t.Fatalf("%s expanded buffer mismatch:\ngot:\n%s\nwant:\n%s", tc.name, got, wantExpanded)
				}

				// Pressing Undo (Cmd+Z) MUST restore `save().err` intact — NEVER `save().er`!
				if !tab.doc.Buffer.Undo() {
					t.Fatalf("%s: expected Undo() to succeed", tc.name)
				}
				if got := tab.doc.Buffer.String(); got != preExpand {
					t.Fatalf("%s: single Undo() must restore save().err intact!\ngot:\n%s\nwant:\n%s", tc.name, got, preExpand)
				}
			})
		}
	})
}

func TestQAWave2BInterfaceGutterSplitPaneNoThrashAndErrorRetry(t *testing.T) {
	p := theme.Resolve(theme.Dark, true)

	var b strings.Builder
	b.WriteString("package demo\n\n")
	b.WriteString("type TopRunner interface {\n") // line0 = 2
	b.WriteString("\tRun() error\n")
	b.WriteString("}\n\n")
	for i := 1; i <= 70; i++ {
		fmt.Fprintf(&b, "func pad%03d() int {\n\treturn %d\n}\n\n", i, i)
	}
	bottomLine0 := strings.Count(b.String(), "\n")
	b.WriteString("type BottomRunner interface {\n")
	b.WriteString("\tStop() error\n")
	b.WriteString("}\n\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&b, "func tail%03d() int {\n\treturn %d\n}\n\n", i, i)
	}
	src := b.String()

	t.Run("split_pane_same_file_no_thrash_and_merges_marks", func(t *testing.T) {
		origDebounce := ifaceGutterDebounce
		origCooldown := ifaceGutterRetryCooldown
		origQuery := ifaceGutterQueryFunc
		origReady := ifaceGutterReadyFunc
		origPostUI := ifaceGutterPostUIFunc
		t.Cleanup(func() {
			ifaceGutterDebounce = origDebounce
			ifaceGutterRetryCooldown = origCooldown
			ifaceGutterQueryFunc = origQuery
			ifaceGutterReadyFunc = origReady
			ifaceGutterPostUIFunc = origPostUI
		})

		var (
			uiMu    sync.Mutex
			uiQueue []func()
			qMu     sync.Mutex
			queried []ifaceLineSpan
		)
		drainUI := func() {
			for {
				uiMu.Lock()
				if len(uiQueue) == 0 {
					uiMu.Unlock()
					return
				}
				fns := uiQueue
				uiQueue = nil
				uiMu.Unlock()
				for _, fn := range fns {
					fn()
				}
			}
		}

		ifaceGutterDebounce = 25 * time.Millisecond
		ifaceGutterRetryCooldown = 60 * time.Millisecond
		ifaceGutterReadyFunc = func(_ *App, _ *engine.Document) bool { return true }
		ifaceGutterPostUIFunc = func(_ *App, fn func()) {
			uiMu.Lock()
			uiQueue = append(uiQueue, fn)
			uiMu.Unlock()
		}
		ifaceGutterQueryFunc = func(_ context.Context, _ *engine.Engine, doc *engine.Document, first0, last0 int) (map[int]engine.IfaceGutterMark, error) {
			qMu.Lock()
			queried = append(queried, ifaceLineSpan{first: first0, last: last0})
			qMu.Unlock()
			out := make(map[int]engine.IfaceGutterMark)
			if first0 <= 2+25 && last0+25 >= 2 {
				out[2] = engine.IfaceGutterMark{
					Line0:     2,
					Direction: "down",
					Symbol:    "TopRunner",
					Count:     1,
					Targets:   []engine.LocationInfo{{Path: doc.AbsPath, RelPath: doc.RelPath, Line: 3, Col: 6}},
				}
			}
			if first0 <= bottomLine0+25 && last0+25 >= bottomLine0 {
				out[bottomLine0] = engine.IfaceGutterMark{
					Line0:     bottomLine0,
					Direction: "down",
					Symbol:    "BottomRunner",
					Count:     1,
					Targets:   []engine.LocationInfo{{Path: doc.AbsPath, RelPath: doc.RelPath, Line: bottomLine0 + 1, Col: 6}},
				}
			}
			return out, nil
		}

		app, ws := newEditorM1TestApp(t, map[string]string{
			"go.mod":  "module example.com/demo\n\ngo 1.24\n",
			"main.go": src,
		})
		mainPath := filepath.Join(ws, "main.go")
		app.openFileTab(mainPath)
		app.openInSplit(mainPath)
		tab := app.currentTab()
		if tab == nil || app.splitEditor == nil {
			t.Fatal("expected primary tab and splitEditor")
		}

		// Scroll primary to top and split pane to BottomRunner (far disjoint viewport!).
		tab.editor.ScrollTo(0)
		app.splitEditor.ScrollTo(bottomLine0 - 2)

		tt := ui.NewTester(func(c *ui.Context) {
			drainUI()
			ui.Row(c).Fill().Children(func() {
				ui.Column(c).Grow(1).FillHeight().Children(func() {
					app.editorPane(c, p, tab)
				})
				ui.Column(c).Grow(1).FillHeight().Children(func() {
					app.splitEditorPane(c, p)
				})
			})
		}, 1280, 640)

		// First 2 frames converge primary + split visible ranges and schedule ONE merged job.
		tt.Frame()
		tt.Frame()
		seqConverged := tab.ifaceMarksSeq
		if seqConverged == 0 {
			t.Fatal("expected interface gutter schedule seq > 0 after warmup frames")
		}

		// Rendering 10 consecutive frames across 50ms must NOT thrash-cancel the timer!
		for i := 0; i < 10; i++ {
			time.Sleep(6 * time.Millisecond)
			tt.Frame()
			if tab.ifaceMarksSeq != seqConverged {
				t.Fatalf("split-pane thrashing detected on frame %d: ifaceMarksSeq jumped %d -> %d (visKey=%q)",
					i, seqConverged, tab.ifaceMarksSeq, tab.ifaceMarksVisKey)
			}
		}

		// Wait for debounce timer + query completion and drain UI callbacks.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			drainUI()
			if len(tab.ifaceMarks) == 2 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		tt.Frame()

		if _, ok := tab.ifaceMarks[2]; !ok {
			t.Fatalf("expected primary viewport mark at line 2 merged into tab.ifaceMarks, got %+v", tab.ifaceMarks)
		}
		if _, ok := tab.ifaceMarks[bottomLine0]; !ok {
			t.Fatalf("expected split viewport mark at line %d merged into tab.ifaceMarks, got %+v", bottomLine0, tab.ifaceMarks)
		}
		qMu.Lock()
		nQueries := len(queried)
		qMu.Unlock()
		if nQueries < 2 {
			t.Fatalf("expected disjoint primary & split ranges to both be queried, got %d queries", nQueries)
		}
	})

	t.Run("transient_error_clears_visKey_and_recovers_after_cooldown", func(t *testing.T) {
		origDebounce := ifaceGutterDebounce
		origCooldown := ifaceGutterRetryCooldown
		origQuery := ifaceGutterQueryFunc
		origReady := ifaceGutterReadyFunc
		origPostUI := ifaceGutterPostUIFunc
		t.Cleanup(func() {
			ifaceGutterDebounce = origDebounce
			ifaceGutterRetryCooldown = origCooldown
			ifaceGutterQueryFunc = origQuery
			ifaceGutterReadyFunc = origReady
			ifaceGutterPostUIFunc = origPostUI
		})

		var (
			uiMu    sync.Mutex
			uiQueue []func()
			calls   atomic.Int32
		)
		drainUI := func() {
			for {
				uiMu.Lock()
				if len(uiQueue) == 0 {
					uiMu.Unlock()
					return
				}
				fns := uiQueue
				uiQueue = nil
				uiMu.Unlock()
				for _, fn := range fns {
					fn()
				}
			}
		}

		ifaceGutterDebounce = 15 * time.Millisecond
		ifaceGutterRetryCooldown = 60 * time.Millisecond
		ifaceGutterReadyFunc = func(_ *App, _ *engine.Document) bool { return true }
		ifaceGutterPostUIFunc = func(_ *App, fn func()) {
			uiMu.Lock()
			uiQueue = append(uiQueue, fn)
			uiMu.Unlock()
		}
		ifaceGutterQueryFunc = func(_ context.Context, _ *engine.Engine, doc *engine.Document, _, _ int) (map[int]engine.IfaceGutterMark, error) {
			n := calls.Add(1)
			if n == 1 {
				return nil, context.DeadlineExceeded
			}
			return map[int]engine.IfaceGutterMark{
				2: {
					Line0:     2,
					Direction: "down",
					Symbol:    "TopRunner",
					Count:     1,
					Targets:   []engine.LocationInfo{{Path: doc.AbsPath, RelPath: doc.RelPath, Line: 3, Col: 6}},
				},
			}, nil
		}

		app, ws := newEditorM1TestApp(t, map[string]string{
			"go.mod":  "module example.com/demo\n\ngo 1.24\n",
			"main.go": src,
		})
		app.openFileTab(filepath.Join(ws, "main.go"))
		tab := app.currentTab()

		tt := ui.NewTester(func(c *ui.Context) {
			drainUI()
			ui.Column(c).Fill().Children(func() {
				app.editorPane(c, p, tab)
			})
		}, 1000, 600)

		tt.Frame()
		// Wait for initial failing query to execute and deliver its UI callback.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			drainUI()
			if calls.Load() >= 1 && tab.ifaceMarksVisKey == "" && tab.ifaceMarksTimer == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 initial query call, got %d", calls.Load())
		}
		if tab.ifaceMarksVisKey != "" {
			t.Fatalf("expected visKey cleared after transient error, got %q", tab.ifaceMarksVisKey)
		}

		// During the backoff cooldown, rendering frames must NOT spin or reschedule immediately.
		seqAfterErr := tab.ifaceMarksSeq
		tt.Frame()
		tt.Frame()
		if tab.ifaceMarksSeq != seqAfterErr {
			t.Fatalf("expected retry backoff to prevent spinning during cooldown: seq %d -> %d", seqAfterErr, tab.ifaceMarksSeq)
		}

		// Once cooldown elapses, the next frame must automatically retry and recover marks!
		time.Sleep(75 * time.Millisecond)
		tt.Frame()
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			drainUI()
			if len(tab.ifaceMarks) == 1 && tab.ifaceMarksVisKey != "" {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if calls.Load() < 2 {
			t.Fatalf("expected retry query after cooldown, calls=%d", calls.Load())
		}
		if _, ok := tab.ifaceMarks[2]; !ok {
			t.Fatalf("expected recovered interface mark at line 2 after retry, got %+v", tab.ifaceMarks)
		}
		if tab.ifaceMarksVisKey == "" {
			t.Fatal("expected visKey cached once retry succeeded")
		}
	})
}

func tokenKindAtSubstring(t *testing.T, line string, toks []editor.Token, substr string) editor.TokenKind {
	t.Helper()
	idx := strings.Index(line, substr)
	if idx < 0 {
		t.Fatalf("substring %q not found in %q", substr, line)
	}
	end := idx + len(substr)
	prev := 0
	for _, tk := range toks {
		if tk.End <= prev {
			continue
		}
		if idx >= prev && end <= tk.End {
			return tk.Kind
		}
		prev = tk.End
	}
	t.Fatalf("substring %q [%d,%d) not covered cleanly in line %q tokens=%+v", substr, idx, end, line, toks)
	return editor.TokenText
}

func TestQAWave2BGoASTAndStatefulLexerSecondaryViews(t *testing.T) {
	t.Parallel()
	t.Run("tokenColorForKind_matches_BuildEditorTheme_TokenProperty", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			p    theme.Palette
		}{
			{"dark", theme.Resolve(theme.Dark, true)},
			{"light", theme.Resolve(theme.Light, false)},
		} {
			et := tc.p.BuildEditorTheme()
			wantCol := et.Tokens[editor.TokenProperty].Color
			gotCol, italic, weight := tokenColorForKind(editor.TokenProperty, tc.p)
			if gotCol != wantCol || italic || weight != 0 {
				t.Fatalf("%s: tokenColorForKind(TokenProperty) = (%+v, %v, %d), want (%+v, false, 0)",
					tc.name, gotCol, italic, weight, wantCol)
			}
			if gotCol == tc.p.SynText {
				t.Fatalf("%s: TokenProperty must be visually distinct from default SynText", tc.name)
			}
		}
	})

	t.Run("tokenizeSourceLinesCached_go_ast_and_multiline_comments", func(t *testing.T) {
		goSrc := strings.Join([]string{
			"package billing",                     // 0
			"",                                    // 1
			"type OrderStatus int",                // 2
			"",                                    // 3
			"const StatusPending OrderStatus = 1", // 4
			"",                                    // 5
			"type CustomOrder struct {",           // 6
			"\tOrderID string",                    // 7
			"\tStatus  OrderStatus",               // 8
			"}",                                   // 9
			"",                                    // 10
			"/*",                                  // 11
			"type FakeTypeInComment struct{}",     // 12
			"*/",                                  // 13
			"",                                    // 14
			"func MakeOrder() CustomOrder {",      // 15
			"\treturn CustomOrder{",               // 16
			"\t\tOrderID: \"A-1\",",               // 17
			"\t\tStatus:  StatusPending,",         // 18
			"\t}",                                 // 19
			"}",                                   // 20
		}, "\n") + "\n"

		lines := strings.Split(goSrc, "\n")
		toks1 := tokenizeSourceLinesCached("billing/order.go", goSrc)
		if len(toks1) != len(lines) {
			t.Fatalf("expected %d token lines, got %d", len(lines), len(toks1))
		}

		if k := tokenKindAtSubstring(t, lines[4], toks1[4], "StatusPending"); k != editor.TokenConstant {
			t.Fatalf("const StatusPending = %v, want TokenConstant", k)
		}
		if k := tokenKindAtSubstring(t, lines[4], toks1[4], "OrderStatus"); k != editor.TokenType {
			t.Fatalf("custom type OrderStatus = %v, want TokenType", k)
		}
		if k := tokenKindAtSubstring(t, lines[7], toks1[7], "OrderID"); k != editor.TokenProperty {
			t.Fatalf("struct field decl OrderID = %v, want TokenProperty", k)
		}
		if k := tokenKindAtSubstring(t, lines[8], toks1[8], "OrderStatus"); k != editor.TokenType {
			t.Fatalf("struct field type OrderStatus = %v, want TokenType", k)
		}
		if k := tokenKindAtSubstring(t, lines[12], toks1[12], "FakeTypeInComment"); k != editor.TokenComment {
			t.Fatalf("multi-line block comment middle line = %v, want TokenComment", k)
		}
		if k := tokenKindAtSubstring(t, lines[15], toks1[15], "CustomOrder"); k != editor.TokenType {
			t.Fatalf("return type CustomOrder = %v, want TokenType", k)
		}
		if k := tokenKindAtSubstring(t, lines[17], toks1[17], "OrderID"); k != editor.TokenProperty {
			t.Fatalf("struct literal key OrderID = %v, want TokenProperty", k)
		}
		if k := tokenKindAtSubstring(t, lines[18], toks1[18], "Status"); k != editor.TokenProperty {
			t.Fatalf("struct literal key Status = %v, want TokenProperty", k)
		}
		if k := tokenKindAtSubstring(t, lines[18], toks1[18], "StatusPending"); k != editor.TokenConstant {
			t.Fatalf("struct literal value StatusPending = %v, want TokenConstant", k)
		}

		// Calling again with unchanged content hits LRU cache and returns the same slice backing array.
		toks2 := tokenizeSourceLinesCached("other/copy.go", goSrc)
		if len(toks2) != len(toks1) || &toks2[0] != &toks1[0] {
			t.Fatal("expected second tokenizeSourceLinesCached call to hit cache")
		}

		// Populate > sourceTokensMaxEntries distinct files and confirm LRU stays bounded.
		for i := 0; i < sourceTokensMaxEntries+12; i++ {
			_ = tokenizeSourceLinesCached("gen.go", fmt.Sprintf("package p\nconst C%d = %d\n", i, i))
		}
		sourceTokensMu.Lock()
		nCached := len(sourceTokensMap)
		totalB := sourceTokensTotalBytes
		sourceTokensMu.Unlock()
		if nCached > sourceTokensMaxEntries || totalB > sourceTokensMaxBytes {
			t.Fatalf("source token LRU exceeded bounds: entries=%d (max %d), bytes=%d (max %d)",
				nCached, sourceTokensMaxEntries, totalB, sourceTokensMaxBytes)
		}
	})

	t.Run("tokenizeSourceLinesCached_non_go_stateful_multiline_comment", func(t *testing.T) {
		tsSrc := strings.Join([]string{
			"/*",
			"const insideComment = 42;",
			"*/",
			"const outside = 42;",
		}, "\n") + "\n"
		lines := strings.Split(tsSrc, "\n")
		toks := tokenizeSourceLinesCached("src/demo.ts", tsSrc)
		if len(toks) != len(lines) {
			t.Fatalf("expected %d token lines for TS, got %d", len(lines), len(toks))
		}
		if k := tokenKindAtSubstring(t, lines[1], toks[1], "insideComment"); k != editor.TokenComment {
			t.Fatalf("TS line inside /* */ = %v, want TokenComment", k)
		}
		if k := tokenKindAtSubstring(t, lines[3], toks[3], "const"); k != editor.TokenKeyword {
			t.Fatalf("TS line after */ = %v, want TokenKeyword", k)
		}
	})

	t.Run("all_7_secondary_views_render_with_full_source_tokens", func(t *testing.T) {
		ws := t.TempDir()
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, string(out))
			}
		}
		runGit("init", "-b", "main")
		runGit("config", "core.autocrlf", "false")
		runGit("config", "user.name", "tester")
		runGit("config", "user.email", "tester@gode.dev")

		goMod := "module example.com/secviews\n\ngo 1.24\n"
		v1 := strings.Join([]string{
			"package secviews",
			"",
			"type OrderStatus int",
			"const StatusOK OrderStatus = 1",
			"type Order struct {",
			"\tStatus OrderStatus",
			"}",
			"/*",
			"comment body line v1",
			"*/",
			"func Make() Order {",
			"\treturn Order{Status: StatusOK}",
			"}",
		}, "\n") + "\n"
		v2 := strings.Replace(v1, "comment body line v1", "comment body line v2", 1)

		goAbs := filepath.Join(ws, "order.go")
		if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte(goMod), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goAbs, []byte(v1), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "go.mod", "order.go")
		runGit("commit", "-m", "init")
		if err := os.WriteFile(goAbs, []byte(v2), 0o644); err != nil {
			t.Fatal(err)
		}

		eng, err := engine.New(ws, "gui")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		t.Cleanup(func() { _ = eng.Close() })

		app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
		cleanupTestApp(t, app)
		app.cfg.Minimap = true
		app.openFileTab(goAbs)
		tab := app.currentTab()
		p := theme.Resolve(theme.Dark, true)

		// View 5 & 6 helper: sourcePreviewLinesAndTokens preserves full-file Go AST & multi-line comments
		// even for a narrow preview window centered on line 9 (middle of /* ... */) and line 12 (Order literal).
		pvCommentLines, pvCommentToks, pvCommentStart := app.sourcePreviewLinesAndTokens(goAbs, "order.go", 9, 0)
		if pvCommentStart != 9 || len(pvCommentLines) != 1 || len(pvCommentToks) != 1 {
			t.Fatalf("unexpected comment preview window: start=%d lines=%v toks=%v", pvCommentStart, pvCommentLines, pvCommentToks)
		}
		if k := tokenKindAtSubstring(t, pvCommentLines[0], pvCommentToks[0], "comment body line v2"); k != editor.TokenComment {
			t.Fatalf("preview line 9 inside /* */ = %v, want TokenComment", k)
		}
		pvLitLines, pvLitToks, _ := app.sourcePreviewLinesAndTokens(goAbs, "order.go", 12, 0)
		if k := tokenKindAtSubstring(t, pvLitLines[0], pvLitToks[0], "Status"); k != editor.TokenProperty {
			t.Fatalf("preview line 12 struct literal key Status = %v, want TokenProperty", k)
		}
		if k := tokenKindAtSubstring(t, pvLitLines[0], pvLitToks[0], "StatusOK"); k != editor.TokenConstant {
			t.Fatalf("preview line 12 constant StatusOK = %v, want TokenConstant", k)
		}

		// View 7: Minimap entry produces Go AST & multi-line comment segments.
		mmEnt := minimapPrepareEntry(tab.doc.Buffer, tab.doc.AbsPath, tab.doc.RelPath, tab.doc.Buffer.Version())
		commentSegs := minimapTokenizeLineWithEntry(tab.doc.Buffer, mmEnt, nil, 8)
		if len(commentSegs) == 0 || commentSegs[0].kind != editor.TokenComment {
			t.Fatalf("minimap line 8 inside /* */ = %+v, want TokenComment", commentSegs)
		}
		litSegs := minimapTokenizeLineWithEntry(tab.doc.Buffer, mmEnt, nil, 11)
		hasProp, hasConst := false, false
		for _, s := range litSegs {
			if s.kind == editor.TokenProperty {
				hasProp = true
			}
			if s.kind == editor.TokenConstant {
				hasConst = true
			}
		}
		if !hasProp || !hasConst {
			t.Fatalf("minimap line 11 expected TokenProperty + TokenConstant, got %+v", litSegs)
		}

		// Views 1 & 2: Side-by-side Bezier Diff + Unified Diff.
		app.openDiffTab("order.go", false)
		dt := app.activeDiffTab()
		if dt == nil || dt.Result == nil {
			t.Fatal("expected diff tab result for order.go")
		}
		ttDiff := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() {
				app.diffTabView(c, p, dt)
			})
		}, 1200, 620)
		app.diffLayout = 0 // Side-by-side Bezier Diff
		ttDiff.Frame()
		app.diffLayout = 1 // Unified Diff
		ttDiff.Frame()

		// View 3: Legacy diffCodeRow.
		app.gitDiffRelPath = "order.go"
		app.gitDiffStaged = false
		ttLegacy := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() {
				app.diffCodeRow(c, p, "leg-1", git.DiffLine{Num: 9, Text: "comment body line v2"}, "add", false, false, nil)
				app.diffCodeRow(c, p, "leg-2", git.DiffLine{Num: 12, Text: "\treturn Order{Status: StatusOK}"}, "", false, false, nil)
			})
		}, 900, 200)
		ttLegacy.Frame()

		// View 4: 3-Way Merge Conflict Resolver.
		v3 := strings.Replace(v1, "comment body line v1", "comment body line v3", 1)
		app.ideaMergeFile = git.BuildThreeWayMerge("order.go", "main", "feature", v1, v2, v3)
		app.ideaMergeRelPath = "order.go"
		app.ideaMergeOpen = true
		ttMerge := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() {
				app.ideaMergeModal(c, p)
			})
		}, 1280, 760)
		ttMerge.Frame()
		stMerge := app.ideaMergeState()
		if len(stMerge.leftTokens) < 12 || len(stMerge.rightTokens) < 12 {
			t.Fatalf("expected cached full-source merge pane tokens, got left=%d right=%d", len(stMerge.leftTokens), len(stMerge.rightTokens))
		}
		if k := tokenKindAtSubstring(t, "comment body line v2", stMerge.leftTokens[8], "comment body line v2"); k != editor.TokenComment {
			t.Fatalf("merge left pane line 8 = %v, want TokenComment", k)
		}
		if k := tokenKindAtSubstring(t, "\treturn Order{Status: StatusOK}", stMerge.rightTokens[11], "Status"); k != editor.TokenProperty {
			t.Fatalf("merge right pane line 11 Status = %v, want TokenProperty", k)
		}

		// View 5: Breakpoints Modal Source Preview.
		_, _ = eng.ToggleBreakpoint(context.Background(), goAbs, 12, "", "user")
		app.openBreakpointsModal()
		ttBP := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() {
				app.breakpointsModal(c, p)
			})
		}, 1100, 680)
		ttBP.Frame()

		// View 6: Call / Type Hierarchy Source Preview.
		node := engine.HierarchyNode{
			Key: "fn:Make", Name: "Make", Kind: "Function",
			Path: goAbs, RelPath: "order.go", Line: 12, Col: 2,
		}
		app.hierMode = "call"
		app.hierRoots = []engine.HierarchyNode{node}
		app.hierSelectedKey = node.Key
		app.hierSelectedNode = &node
		ttHier := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() {
				app.hierarchyPanelView(c, p)
			})
		}, 1100, 480)
		ttHier.Frame()
	})
}

func TestQAWave2BStickyScrollNoDuplicateVisibleHeader(t *testing.T) {
	t.Parallel()
	p := theme.Resolve(theme.Dark, true)

	var b strings.Builder
	b.WriteString("package sticky\n\n")
	b.WriteString("// Header comment\n")
	b.WriteString("func LongWorker(input int) int {\n") // line 4 (1-based)
	for i := 1; i <= 85; i++ {
		fmt.Fprintf(&b, "\tinput += %d\n", i)
	}
	b.WriteString("\treturn input\n")
	b.WriteString("}\n\n") // closes at line 91
	b.WriteString("func TailHelper() int {\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&b, "\t_ = %d\n", i)
	}
	b.WriteString("\treturn 0\n}\n")

	app, ws := newEditorM1TestApp(t, map[string]string{
		"go.mod":    "module example.com/sticky\n\ngo 1.24\n",
		"worker.go": b.String(),
	})
	app.cfg.StickyScroll = true
	workerPath := filepath.Join(ws, "worker.go")
	app.openFileTab(workerPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	// Render ONLY stickyScrollView + editorPane so we can unambiguously inspect sticky header text
	// separately from editor canvas (editor.View paints code via GPU Draw, whereas stickyScrollView
	// renders explicit ui.Text widgets!).
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.editorPane(c, p, tab)
		})
	}, 1000, 460)

	// 1. Cursor is inside LongWorker (line 12), but viewport is at top (line 4 IS visible!).
	// Sticky Scroll MUST NOT duplicate the already-visible `func LongWorker` header!
	tab.editor.GoTo(editor.Pos{Line: 11, Col: 0})
	tab.editor.ScrollTo(0)
	tt.Frame()
	tt.Frame()
	if tt.HasText("func LongWorker") {
		t.Fatalf("sticky scroll duplicated visible header when scrolled to top; texts=%v", tt.Texts())
	}

	// 2. Scrolled so line 4 (0-based 3) is the exact first visible line -> still visible, MUST NOT duplicate!
	tab.editor.ScrollTo(3)
	tt.Frame()
	tt.Frame()
	if visFirst, _ := tab.editor.VisibleLines(); visFirst != 3 {
		t.Fatalf("setup: expected visFirst=3, got %d", visFirst)
	}
	if tt.HasText("func LongWorker") {
		t.Fatalf("sticky scroll duplicated header when StartLine == firstVisibleLine; texts=%v", tt.Texts())
	}

	// 3. Scrolled strictly past line 4 (0-based 18 -> 1-based line 19 > 4) -> header scrolled off top,
	// so Sticky Scroll MUST pin `func LongWorker`!
	tab.editor.ScrollTo(18)
	tt.Frame()
	tt.Frame()
	if !tt.HasText("func LongWorker") {
		t.Fatalf("expected sticky scroll to pin func LongWorker when scrolled past StartLine; texts=%v", tt.Texts())
	}

	// 4. Scrolled past the end of LongWorker (line 93 -> inside TailHelper, with TailHelper header visible):
	// LongWorker must unpin and TailHelper must not duplicate while visible!
	tab.editor.ScrollTo(92)
	tt.Frame()
	tt.Frame()
	if tt.HasText("func LongWorker") {
		t.Fatalf("expected LongWorker unpinned after scrolling past its EndLine; texts=%v", tt.Texts())
	}
}
