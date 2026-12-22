package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/config"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/gogen"
	"gode/internal/gotools"
	"gode/internal/theme"
)

func TestQAWave2AWorkspaceSwitchResetsStateAndExtLibsUnwedged(t *testing.T) {
	t.Parallel()
	ws1 := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/ws1\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	ws2 := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/ws2\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})

	eng, err := engine.New(ws1, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	// Populate dirty state across deps, extLibs (including in-flight loading!),
	// hierarchy, profiler diff, benchstat, generate modal, and rename modal.
	app.depsGraphs["stale-mod"] = &deps.DependencyGraph{}
	app.depsLoading["stale-mod"] = true
	app.depsErrors["stale-mod"] = "stale error"
	app.depsFilterQuery = "gin"
	app.manifestDirtyPaths = map[string]bool{filepath.Join(ws1, "go.mod"): true}

	app.extLibsRoots = []deps.ExternalLibRoot{{ProviderID: "go", Label: "Old SDK", Path: ws1}}
	app.extLibsLoaded = true
	app.extLibsLoading = true // simulate an in-flight load before workspace switch
	app.extLibsNodeOpen = map[string]bool{"old": true}
	app.extLibsDirCache = map[string][]engine.ExternalDirEntry{"old": {{Name: "a.go"}}}

	app.hierMode = "type"
	app.hierSymbol = "OldType"
	app.profDiffBasePath = "/tmp/old.pprof"
	app.profDiffGraph = &gotools.FlameGraph{}
	app.profFlameZoomPath = []string{"main"}
	app.benchBaseID = "run-1"
	app.benchCurrID = "run-2"
	app.benchPkgInput = "./pkg/..."
	app.genModalOpen = true
	app.renameOpen = true

	prevExtSeq := app.extLibsSeq
	prevDepsSeq := app.depsSeq

	app.switchWorkspace(ws2)

	if app.extLibsLoading {
		t.Fatalf("expected extLibsLoading reset to false on workspace switch")
	}
	if app.extLibsLoaded {
		t.Fatalf("expected extLibsLoaded reset to false on workspace switch")
	}
	if len(app.extLibsRoots) != 0 || len(app.extLibsDirCache) != 0 || len(app.extLibsNodeOpen) != 0 {
		t.Fatalf("expected extLibs caches cleared on switch: roots=%d cache=%d open=%d",
			len(app.extLibsRoots), len(app.extLibsDirCache), len(app.extLibsNodeOpen))
	}
	if app.extLibsSeq <= prevExtSeq {
		t.Fatalf("expected extLibsSeq bumped: before=%d after=%d", prevExtSeq, app.extLibsSeq)
	}
	if app.depsSeq <= prevDepsSeq {
		t.Fatalf("expected depsSeq bumped: before=%d after=%d", prevDepsSeq, app.depsSeq)
	}
	if len(app.depsGraphs) != 0 || len(app.depsLoading) != 0 || len(app.depsErrors) != 0 || len(app.manifestDirtyPaths) != 0 {
		t.Fatalf("expected stale deps maps cleared on switch")
	}
	if app.depsFilterQuery != "" {
		t.Fatalf("expected depsFilterQuery reset, got %q", app.depsFilterQuery)
	}
	if app.hierMode != "" || app.hierSymbol != "" {
		t.Fatalf("expected hierarchy state reset, got mode=%q sym=%q", app.hierMode, app.hierSymbol)
	}
	if app.profDiffGraph != nil || app.profDiffBasePath != "" || len(app.profFlameZoomPath) != 0 {
		t.Fatalf("expected profiler diff/zoom state reset")
	}
	if app.benchBaseID != "" || app.benchCurrID != "" || app.benchPkgInput != "" {
		t.Fatalf("expected benchstat state reset, got base=%q curr=%q pkg=%q", app.benchBaseID, app.benchCurrID, app.benchPkgInput)
	}
	if app.genModalOpen || app.renameOpen {
		t.Fatalf("expected modals closed on workspace switch")
	}

	// Verify fresh depsModules detection ran for ws2.
	foundWS2 := false
	for _, m := range flattenDepsModules(app.depsModules) {
		if m.Name == "example.com/ws2" {
			foundWS2 = true
		}
		if m.Name == "example.com/ws1" {
			t.Fatalf("stale ws1 module leaked into ws2 depsModules: %+v", app.depsModules)
		}
	}
	if !foundWS2 {
		t.Fatalf("expected fresh refreshDepsModules to detect example.com/ws2, got %+v", app.depsModules)
	}
}

func TestQAWave2AMultiRootAddRemoveRefreshesDepsAndExtLibs(t *testing.T) {
	t.Parallel()
	ws1 := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/root1\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	ws2 := writeWorkspace(t, map[string]string{
		"go.mod": "module example.com/root2\n\ngo 1.24\n",
		"lib.go": "package lib\n",
	})

	eng, err := engine.New(ws1, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	app.extLibsLoaded = true
	app.extLibsDirCache = map[string][]engine.ExternalDirEntry{"cached": {{Name: "x.go"}}}

	app.addFolderToWorkspace(ws2)

	if app.extLibsLoaded {
		t.Fatalf("expected addFolderToWorkspace to invalidate extLibsLoaded")
	}
	if len(app.extLibsDirCache) != 0 {
		t.Fatalf("expected addFolderToWorkspace to clear extLibsDirCache")
	}
	modNames := make(map[string]bool)
	for _, m := range flattenDepsModules(app.depsModules) {
		modNames[m.Name] = true
	}
	if !modNames["example.com/root1"] || !modNames["example.com/root2"] {
		t.Fatalf("expected both root1 and root2 detected after addFolderToWorkspace, got %v", modNames)
	}

	// Mark extLibs loaded again and seed a cached graph for ws2 before removing ws2.
	app.extLibsLoaded = true
	app.extLibsDirCache = map[string][]engine.ExternalDirEntry{"cached2": {{Name: "y.go"}}}
	ws2ModPath := filepath.Join(ws2, "go.mod")
	app.depsGraphs[ws2ModPath] = &deps.DependencyGraph{}

	app.removeFolderFromWorkspace(ws2)

	if app.extLibsLoaded {
		t.Fatalf("expected removeFolderFromWorkspace to invalidate extLibsLoaded")
	}
	if len(app.extLibsDirCache) != 0 {
		t.Fatalf("expected removeFolderFromWorkspace to clear extLibsDirCache")
	}
	if _, exists := app.depsGraphs[ws2ModPath]; exists {
		t.Fatalf("expected removed root graph entry pruned from depsGraphs")
	}
	for _, m := range flattenDepsModules(app.depsModules) {
		if m.Name == "example.com/root2" {
			t.Fatalf("expected removed root2 absent from depsModules, got %+v", app.depsModules)
		}
	}
}

func TestQAWave2AGenerateModalReadOnlyFallbackAndCrossPkgImports(t *testing.T) {
	// 1. Read-only external file must refuse opening Generate modal with warning toast.
	app, ws := newGenerateM2TestApp(t, map[string]string{
		"go.mod": "module demo/genqa\n\ngo 1.24\n",
		"pkg/iface/store.go": strings.Join([]string{
			"package iface",
			"",
			"import (",
			"\t\"context\"",
			"\t\"io\"",
			")",
			"",
			"type Store interface {",
			"\tSave(ctx context.Context, r io.Reader) error",
			"}",
			"",
		}, "\n"),
		"pkg/impl/mem.go": strings.Join([]string{
			"package impl",
			"",
			"type Runner interface {",
			"\tRun() error",
			"}",
			"",
			"type MemStore struct {",
			"\tName string",
			"}",
			"",
			"func Helper(x int) int {",
			"\treturn x + 1",
			"}",
			"",
		}, "\n"),
	})

	memPath := filepath.Join(ws, "pkg", "impl", "mem.go")
	app.openFileTab(memPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	// Simulate ExternalReadOnly on the open doc.
	tab.doc.ExternalReadOnly = true
	app.pendingToasts = nil
	app.openGenerateModal(tab)
	if app.genModalOpen {
		t.Fatalf("expected openGenerateModal to reject ExternalReadOnly document")
	}
	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type != "warning" {
		t.Fatalf("expected warning toast for ExternalReadOnly document, got %+v", app.pendingToasts)
	}
	tab.doc.ExternalReadOnly = false

	// 2. Cursor on interface declaration (not inside a struct or func) falls back to nearest struct & nearest func.
	src := tab.doc.Buffer.String()
	ifaceOff := strings.Index(src, "Run() error")
	tab.editor.GoTo(tab.doc.Buffer.Pos(ifaceOff))
	app.openGenerateModal(tab)
	if !app.genModalOpen {
		t.Fatalf("expected generate modal open when cursor is on interface")
	}
	if app.genStruct == nil || app.genStruct.Name != "MemStore" || !app.genStructFallback {
		t.Fatalf("expected fallback to nearest struct MemStore, got struct=%+v fallback=%v", app.genStruct, app.genStructFallback)
	}
	if app.genFunc == nil || app.genFunc.Name != "Helper" || !app.genFuncFallback {
		t.Fatalf("expected fallback to nearest func Helper, got func=%+v fallback=%v", app.genFunc, app.genFuncFallback)
	}

	// Also verify blank line at top of file falls back cleanly.
	tab.editor.GoTo(editor.Pos{Line: 1, Col: 0})
	app.openGenerateModal(tab)
	if app.genStruct == nil || app.genStruct.Name != "MemStore" || !app.genStructFallback {
		t.Fatalf("expected blank-line fallback to MemStore, got %+v fallback=%v", app.genStruct, app.genStructFallback)
	}

	// 3. Cross-package Implement Interface inserts stubs AND auto-adds required imports ("context", "io").
	app.genModalStep = "interface"
	app.genIfaceItems = []engine.SymbolEntry{
		{Name: "Store", Kind: "Interface", Signature: filepath.Join("pkg", "iface", "store.go"), StartLine: 8, Tag: "I"},
	}
	app.genIfaceSelIdx = 0
	app.genIfacePointer = true
	app.applyGenerateInterfaceStubs()

	got := tab.doc.Buffer.String()
	mustParseGoSource(t, got)
	for _, want := range []string{
		`"context"`,
		`"io"`,
		"func (m *MemStore) Save(ctx context.Context, r io.Reader) error",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected cross-package stub + auto-import %q in buffer:\n%s", want, got)
		}
	}
}

func TestQAWave2ARenameReadOnlyUsageSiteSyncAndUndoCoherence(t *testing.T) {
	modelSrc := strings.Join([]string{
		"package demo",
		"",
		"type User struct {",
		"\tUserName string `json:\"user_name\" yaml:\"user_name\"`",
		"}",
		"",
	}, "\n")
	usageSrc := strings.Join([]string{
		"package demo",
		"",
		"func Greet(u User) string {",
		"\treturn u.UserName",
		"}",
		"",
	}, "\n")

	app, ws := newGenerateM2TestApp(t, map[string]string{
		"go.mod":     "module demo/renqa\n\ngo 1.24\n",
		"model.go":   modelSrc,
		"handler.go": usageSrc,
	})
	modelPath := filepath.Join(ws, "model.go")
	handlerPath := filepath.Join(ws, "handler.go")

	// 1. Read-only guard blocks openRenameSymbol with warning toast.
	app.openFileTab(handlerPath)
	handlerTab := app.currentTab()
	handlerTab.doc.ExternalReadOnly = true
	app.pendingToasts = nil
	app.openRenameSymbol(handlerTab.doc, strings.Index(usageSrc, "UserName"))
	if app.renameOpen {
		t.Fatalf("expected openRenameSymbol to reject ExternalReadOnly document")
	}
	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type != "warning" {
		t.Fatalf("expected warning toast for ExternalReadOnly rename, got %+v", app.pendingToasts)
	}
	handlerTab.doc.ExternalReadOnly = false

	// 2. Usage-site rename resolving cross-file declaration tag target (when model.go is closed on disk).
	usageOff := strings.Index(usageSrc, "UserName")
	app.renameSeq++
	seq := app.renameSeq
	app.renameOpen = true
	app.renameDoc = handlerTab.doc
	app.renameOffset = usageOff
	app.renameOldName = "UserName"
	app.renameNewName = "DisplayName"
	app.renameHasStructTag = false
	app.renameSyncTags = false

	app.applyResolvedRenameTagTarget(handlerTab.doc, seq, []resolvedRenameDeclCandidate{
		{
			absPath:  modelPath,
			line:     4,
			col:      2,
			diskSrc:  []byte(modelSrc),
			hasBytes: true,
		},
	})
	if !app.renameHasStructTag || !app.renameSyncTags {
		t.Fatalf("expected usage-site lookup to enable struct tag sync, has=%v sync=%v", app.renameHasStructTag, app.renameSyncTags)
	}
	if app.renameTagTargetAbs != modelPath {
		t.Fatalf("expected renameTagTargetAbs=%s, got %s", modelPath, app.renameTagTargetAbs)
	}

	// Render renameModal and check cross-file filename + live tag preview.
	tester := ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		c.SetTheme(p.BuildUITheme())
		ui.Box(c).Fill().Children(func() {
			app.renameModal(c, p)
		})
	}, 760, 480)
	tester.Frame()
	joined := strings.Join(tester.Texts(), "\n")
	if !strings.Contains(joined, "model.go") {
		t.Fatalf("expected cross-file declaration filename model.go in renameModal, texts=%q", joined)
	}
	wantPreview := "`json:\"user_name\" yaml:\"user_name\"` → `json:\"display_name\" yaml:\"display_name\"`"
	if !strings.Contains(joined, wantPreview) {
		t.Fatalf("expected live tag preview %q in renameModal, texts=%q", wantPreview, joined)
	}

	// Verify closed-file tag sync updates disk file cleanly after rename edits it.
	plan, ok := gogen.InspectStructFieldRename([]byte(modelSrc), lineColToByteOffset([]byte(modelSrc), 4, 2), "DisplayName")
	if !ok || plan == nil {
		t.Fatalf("expected valid FieldTagRenamePlan for UserName -> DisplayName")
	}
	renamedModel := strings.Replace(modelSrc, "UserName", "DisplayName", 1)
	if err := os.WriteFile(modelPath, []byte(renamedModel), 0o644); err != nil {
		t.Fatalf("write simulated renamed model.go: %v", err)
	}
	fieldLine0 := byteOffsetLine0([]byte(modelSrc), plan.TagStartOffset)
	if !app.applyStructTagRenameSyncToClosedFile(modelPath, fieldLine0, plan) {
		t.Fatalf("expected applyStructTagRenameSyncToClosedFile to succeed")
	}
	diskAfter, err := os.ReadFile(modelPath)
	if err != nil {
		t.Fatalf("read model.go after sync: %v", err)
	}
	if !strings.Contains(string(diskAfter), "DisplayName string `json:\"display_name\" yaml:\"display_name\"`") {
		t.Fatalf("expected synced tag in closed model.go, got:\n%s", string(diskAfter))
	}

	// 3. Undo coherence: applyStructTagRenameSync uses EditRemote (no separate local undo step).
	if err := os.WriteFile(modelPath, []byte(modelSrc), 0o644); err != nil {
		t.Fatalf("restore model.go: %v", err)
	}
	app.openFileTab(modelPath)
	modelTab := app.currentTab()
	nameOff := strings.Index(modelSrc, "UserName")
	modelTab.doc.Buffer.EditRemote(editor.Edit{Start: nameOff, End: nameOff + len("UserName"), Text: "DisplayName"})
	if !app.applyStructTagRenameSync(modelTab.doc, fieldLine0, plan) {
		t.Fatalf("expected applyStructTagRenameSync on open doc to succeed")
	}
	if modelTab.doc.Buffer.CanUndo() {
		t.Fatalf("expected EditRemote tag sync to stay undo-coherent with RenameAtOffset (no split tag-only undo step)")
	}
}

func TestQAWave2AExternalReadOnlyGuardsAllEditPaths(t *testing.T) {
	origSrc := "package ext\n\nfunc Foo() string {\n\treturn \"hello\"\n}\n"
	app, ws := newGenerateM2TestApp(t, map[string]string{
		"go.mod": "module demo/ro\n\ngo 1.24\n",
		"ext.go": origSrc,
	})
	extPath := filepath.Join(ws, "ext.go")
	app.openFileTab(extPath)
	tab := app.currentTab()
	tab.doc.ExternalReadOnly = true

	// 1. Find & Replace / Replace All (overlays.go)
	app.findBarOpen = true
	app.findReplaceOpen = true
	app.findQuery = "hello"
	app.findReplaceText = "mutated"
	app.pendingToasts = nil

	tt := ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		c.SetTheme(p.BuildUITheme())
		ui.Box(c).Fill().Children(func() {
			app.editorFindBar(c, p, tab)
		})
	}, 720, 200)
	tt.Frame()
	if err := tt.Click("替换"); err != nil {
		t.Fatalf("click 替换: %v", err)
	}
	tt.Frame()
	if tab.doc.Buffer.String() != origSrc {
		t.Fatalf("Find Replace mutated ExternalReadOnly buffer")
	}
	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type != "warning" {
		t.Fatalf("expected warning toast on Replace in ExternalReadOnly buffer")
	}

	app.pendingToasts = nil
	if err := tt.Click("全部"); err != nil {
		t.Fatalf("click 全部: %v", err)
	}
	tt.Frame()
	if tab.doc.Buffer.String() != origSrc {
		t.Fatalf("Find Replace All mutated ExternalReadOnly buffer")
	}
	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type != "warning" {
		t.Fatalf("expected warning toast on Replace All in ExternalReadOnly buffer")
	}

	// 2. Inline AI Edit (ai_inline_edit.go)
	app.pendingToasts = nil
	app.openInlineAIEdit(nil)
	if app.inlineAI.open {
		t.Fatalf("expected openInlineAIEdit blocked on ExternalReadOnly doc")
	}
	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type != "warning" {
		t.Fatalf("expected warning toast on openInlineAIEdit")
	}

	// 3. FIM Ghost Completion accept (ai_inline_edit.go)
	app.fim = fimGhostState{
		active:  true,
		absPath: tab.doc.AbsPath,
		offset:  len(origSrc),
		bufVer:  tab.doc.Buffer.Version(),
		text:    "// ghost\n",
	}
	app.pendingToasts = nil
	if app.acceptFIMGhostCompletion(tab) {
		t.Fatalf("expected acceptFIMGhostCompletion blocked on ExternalReadOnly doc")
	}
	if tab.doc.Buffer.String() != origSrc {
		t.Fatalf("FIM ghost completion mutated ExternalReadOnly buffer")
	}

	// 4. AI Sidebar Apply Code (ai_sidebar.go)
	app.pendingToasts = nil
	app.applyMarkdownCodeToActiveEditor("package mutated\n")
	if tab.doc.Buffer.String() != origSrc {
		t.Fatalf("applyMarkdownCodeToActiveEditor mutated ExternalReadOnly buffer")
	}
	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type != "warning" {
		t.Fatalf("expected warning toast on applyMarkdownCodeToActiveEditor")
	}
}

func TestQAWave2ASettingsToolchainDebounceAndPropagation(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/tcdebounce\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "Ask", cfgPath)
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	// Seed extLibs cache so we can assert propagation clears it when toolchain commits.
	app.extLibsLoaded = true
	app.extLibsDirCache = map[string][]engine.ExternalDirEntry{"k": {{Name: "a.go"}}}

	pal := theme.Resolve(theme.Dark, true)
	cardTT := ui.NewTester(func(c *ui.Context) {
		ui.Scroll(c).Fill().Children(func() {
			ui.Column(c).FillWidth().Padding(16).Gap(12).Children(func() {
				app.settingsToolchainCard(c, pal)
			})
		})
	}, 900, 900)
	cardTT.Frame()

	// 1. Typing into GOPROXY must be debounced (NOT persisted per keystroke or restarting LSP immediately).
	if err := cardTT.Click("GOPROXY 输入"); err != nil {
		t.Fatalf("click GOPROXY input: %v", err)
	}
	cardTT.Frame()
	cardTT.Type("https://proxy.corp.example,direct")
	cardTT.Frame()

	if !app.toolchainDirty {
		t.Fatalf("expected toolchainDirty=true while debounce timer is pending")
	}
	onDiskBefore := config.Load(cfgPath)
	if onDiskBefore.GoProxy != "" {
		t.Fatalf("expected typing to be debounced (not persisted per keystroke), got on-disk GoProxy=%q", onDiskBefore.GoProxy)
	}
	if !app.extLibsLoaded {
		t.Fatalf("expected extLibsLoaded untouched before toolchain debounce commits")
	}

	// 2. Closing Settings modal via Esc flushes pending debounced toolchain edits immediately
	//    AND propagates invalidation to External Libraries!
	app.settingsOpen = true
	app.settingsPage = "lsp"
	modalTT := ui.NewTester(func(c *ui.Context) {
		ui.Box(c).Fill().Children(func() {
			app.settingsModal(c, pal)
		})
	}, 1000, 760)
	modalTT.Frame()
	modalTT.Key(0, ui.KeyEscape)
	modalTT.Frame()

	if app.settingsOpen {
		t.Fatalf("expected Esc to close settings modal")
	}
	if app.toolchainDirty {
		t.Fatalf("expected closing settings modal to flush toolchainDirty")
	}
	onDiskAfter := config.Load(cfgPath)
	if onDiskAfter.GoProxy != "https://proxy.corp.example,direct" {
		t.Fatalf("expected flushed GoProxy persisted to settings.json, got %q", onDiskAfter.GoProxy)
	}
	if app.extLibsLoaded {
		t.Fatalf("expected toolchain commit to invalidate extLibsLoaded")
	}
	if len(app.extLibsDirCache) != 0 {
		t.Fatalf("expected toolchain commit to clear extLibsDirCache")
	}

	// 3. Pressing Enter inside a toolchain field commits immediately with confirmation toast.
	app.extLibsLoaded = true
	app.extLibsDirCache = map[string][]engine.ExternalDirEntry{"k2": {{Name: "b.go"}}}
	app.pendingToasts = nil
	if err := cardTT.Click("GOROOT 输入"); err != nil {
		t.Fatalf("click GOROOT input: %v", err)
	}
	cardTT.Frame()
	cardTT.Type("/opt/custom/go")
	cardTT.Frame()
	if !app.toolchainDirty {
		t.Fatalf("expected toolchainDirty=true after editing GOROOT before Enter")
	}
	cardTT.Key(0, ui.KeyEnter)
	cardTT.Frame()
	if app.toolchainDirty {
		t.Fatalf("expected Enter to immediately commit toolchainDirty")
	}
	if app.extLibsLoaded || len(app.extLibsDirCache) != 0 {
		t.Fatalf("expected Enter commit to invalidate external libraries cache")
	}
	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type != "success" {
		t.Fatalf("expected success toast on Enter commit, got %+v", app.pendingToasts)
	}
	if reloaded := config.Load(cfgPath); reloaded.GoRootOverride != "/opt/custom/go" {
		t.Fatalf("expected Enter-committed GoRootOverride=/opt/custom/go on disk, got %q", reloaded.GoRootOverride)
	}
}

func TestQAWave2ATypeHierarchyCtrlHAndMacFallback(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod": "module example.com/hierkey\n\ngo 1.24\n",
		"types.go": strings.Join([]string{
			"package hierkey",
			"",
			"type Reader interface {",
			"\tRead() string",
			"}",
			"",
			"type Impl struct{}",
			"",
		}, "\n"),
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.KeymapPreset = "idea"
	app.persistSettings()

	typesPath := filepath.Join(ws, "types.go")
	app.openFileTab(typesPath)
	tab := app.currentTab()
	origText := tab.doc.Buffer.String()

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()

	// Focus the active code editor and place caret inside "Reader".
	tt.ClickAt(620, 240)
	tt.Frame()
	if !tab.editor.Focused() {
		t.Fatalf("expected editor focused after click")
	}
	tab.editor.GoTo(tab.doc.Buffer.Pos(strings.Index(origText, "Reader") + 2))
	tt.Frame()

	// 1. ⌃H (Ctrl+H) must trigger Type Hierarchy and NOT delete a character via Emacs Backspace!
	tt.Key(ui.Ctrl, ui.KeyH)
	tt.Frame()

	if tab.doc.Buffer.String() != origText {
		t.Fatalf("Ctrl+H mutated editor buffer (Emacs Backspace leak)!\ngot:\n%s", tab.doc.Buffer.String())
	}
	if app.hierMode != "type" || !app.showBottom || app.bottomTab != bottomHierarchy {
		t.Fatalf("expected Ctrl+H to open Type Hierarchy bottom panel, got mode=%q showBottom=%v bottomTab=%d",
			app.hierMode, app.showBottom, app.bottomTab)
	}

	// 2. On macOS (ui.Cmd != ui.Ctrl), verify ⌃⌘H secondary alias still opens Type Hierarchy
	//    even when a ui.TextInput (such as the Find bar) has focus!
	if ui.Cmd != ui.Ctrl {
		app.showBottom = false
		app.hierMode = ""
		app.openFindBar(false)
		tt.Frame()
		tt.Key(ui.Ctrl|ui.Cmd, ui.KeyH)
		tt.Frame()
		if app.hierMode != "type" || !app.showBottom || app.bottomTab != bottomHierarchy {
			t.Fatalf("expected ⌃⌘H macOS fallback to open Type Hierarchy even when Find TextInput is focused, got mode=%q showBottom=%v bottomTab=%d",
				app.hierMode, app.showBottom, app.bottomTab)
		}
	}
}

func TestQAWave2ASkipTestsAlwaysVisibleAndExtLibsPinnedFooter(t *testing.T) {
	t.Parallel()
	// 1. Skip Tests toggle must be visible for Maven without <profiles> and Gradle modules.
	ws := writeWorkspace(t, map[string]string{
		"README.md": "# demo\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	mavenMod := deps.ModuleDescriptor{
		ProviderID:   "maven",
		Name:         "plain-maven",
		RootDir:      ws,
		ManifestPath: filepath.Join(ws, "pom.xml"),
	}
	gradleMod := deps.ModuleDescriptor{
		ProviderID:   "gradle",
		Name:         "plain-gradle",
		RootDir:      ws,
		ManifestPath: filepath.Join(ws, "build.gradle"),
	}
	app.depsModules = []deps.ModuleDescriptor{mavenMod, gradleMod}
	app.depsGraphs[mavenMod.ManifestPath] = &deps.DependencyGraph{ProviderID: "maven"}
	app.depsGraphs[gradleMod.ManifestPath] = &deps.DependencyGraph{ProviderID: "gradle"}

	pal := theme.Resolve(theme.Dark, true)
	depsTT := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.depsSidebarBody(c, pal)
		})
	}, 280, 720)
	depsTT.Frame()

	skipCount := 0
	for _, txt := range depsTT.Texts() {
		if txt == "Skip Tests" {
			skipCount++
		}
	}
	if skipCount != 2 {
		t.Fatalf("expected Skip Tests visible on both Maven (no profiles) and Gradle modules (count=2), got %d; texts=%v", skipCount, depsTT.Texts())
	}
	if err := depsTT.Click("Skip Tests"); err != nil {
		t.Fatalf("click Skip Tests: %v", err)
	}
	depsTT.Frame()
	if !app.depsSkipTests {
		t.Fatalf("expected clicking Skip Tests to toggle app.depsSkipTests=true")
	}

	// 2. External Libraries pinned footer stays immediately visible and clickable
	//    above Outline even when the workspace contains many files.
	manyFiles := map[string]string{
		"go.mod": "module example.com/many\n\ngo 1.24\n",
	}
	for i := 0; i < 60; i++ {
		name := filepath.Join("pkg", "file_"+strings.Repeat("0", 2-len(string(rune('0'+i/10))))+string(rune('0'+i/10))+string(rune('0'+i%10))+".go")
		manyFiles[name] = "package pkg\n"
	}
	manyWS := writeWorkspace(t, manyFiles)
	manyEng, err := engine.New(manyWS, "gui")
	if err != nil {
		t.Fatalf("engine.New(manyWS): %v", err)
	}
	t.Cleanup(func() { _ = manyEng.Close() })

	manyApp := NewApp(manyEng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, manyApp)
	manyApp.cfg.Locale = "zh-Hans"
	manyApp.expandedDirs["pkg"] = true
	manyApp.extLibsLoaded = true
	manyApp.extLibsRoots = []deps.ExternalLibRoot{
		{ProviderID: "go", Label: "Go SDK", Kind: "dir", Path: manyWS, ReadOnly: true},
	}

	viewTT := ui.NewTester(manyApp.view, 1280, 720)
	viewTT.Frame()

	// Even with 60 expanded workspace files overflowing treeScrollEl, External Libraries
	// is pinned at the bottom above Outline and immediately clickable without scrolling!
	if !viewTT.HasText("External Libraries") || !viewTT.HasText("大纲") {
		t.Fatalf("expected both pinned External Libraries and Outline headers visible, texts=%v", viewTT.Texts())
	}
	if err := viewTT.Click("External Libraries"); err != nil {
		t.Fatalf("expected pinned External Libraries header to be immediately clickable without scrolling 60 files: %v", err)
	}
	viewTT.Frame()
	if !manyApp.extLibsExpanded {
		t.Fatalf("expected clicking pinned External Libraries header to expand it")
	}
	if !viewTT.HasText("Go SDK") {
		t.Fatalf("expected Go SDK visible after expanding pinned External Libraries footer")
	}
}
