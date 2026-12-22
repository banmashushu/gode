package ui

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/diagram"
	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

func TestMermaidNativeStandaloneControls(t *testing.T) {
	t.Parallel()
	const src = "flowchart LR\n    A[读取] --> B[写入]"
	app, dir := newMediaTestApp(t, map[string][]byte{"demo.mmd": []byte(src)})
	t.Cleanup(app.closePlugins)
	app.openFileTab(filepath.Join(dir, "demo.mmd"))
	app.mdPreviewMode = 1
	app.showSidebar, app.ai.show = false, false
	tt := ui.NewTester(app.view, 1440, 830)
	tt.Frame()
	if _, outline := tt.Find(tr("目录", "Outline")); !tt.HasText(tr("Mermaid 原生图表", "Native Mermaid diagram")) || outline {
		t.Fatalf("expected a native diagram and no Markdown outline: %v", tt.Texts())
	}
	if err := tt.Click(tr("复制", "Copy")); err != nil || tt.Clipboard() != src {
		t.Fatalf("copied %q, want original file (%v)", tt.Clipboard(), err)
	}
	if !tt.HasText(tr("适应", "Fit")) || !tt.HasText(tr("兼容预览", "Compatible")) {
		t.Fatalf("missing native controls: %v", tt.Texts())
	}
	for _, action := range []string{"+", tr("适应", "Fit"), tr("图表源码", "Diagram source")} {
		if err := tt.Click(action); err != nil {
			t.Fatal(err)
		}
	}
	tt.Frame()
	if !tt.HasText("flowchart LR") {
		t.Fatal("source should remain available")
	}
}

func TestMermaidNativeSourceNavigation(t *testing.T) {
	t.Parallel()
	const chart = "flowchart LR\n    A[开始] --> B[结束]\n"
	for _, tc := range []struct {
		file, src, label string
		line             int
	}{
		{"chart.mermaid", chart, "开始", 2},
		{"notes.md", "# 设计\n\n正文\n\n```mermaid\n" + chart + "```\n", "开始", 7},
		{"pie.md", "# 排期\n\n```mermaid\npie\n%% keep the offset\n\"完成\": 3\n\"待办\": 1\n```\n", "待办", 7},
		{"events.md", "# 发布\n\n```mermaid\ntimeline\n周五 : 打包\n    : 测试\n```\n", "测试", 6},
		{"journey.mmd", "journey\n  section 预览\n  打开: 5: 甲, 乙\n  调整: 2: 甲", "2", 4},
		{"class.mmd", "classDiagram\n class Repo {\n +String name\n +save()\n }\n Store <|-- Repo", "+save()", 4},
		{"entity.mermaid", "erDiagram\n USER ||--o{ TASK : owns\n USER {\n int id PK\n }", "PK", 4},
		{"state.mmd", "stateDiagram-v2\n [*] --> Idle\n Idle --> Busy : start\n Busy --> Idle : done\n Idle --> [*]", "done", 4},
		{"metrics.mmd", "xychart-beta\n x-axis [a, b, c]\n y-axis 0 --> 10\n bar [2, 3, 4]\n line [3, 5, 8]", "", 5},
	} {
		t.Run(tc.file, func(t *testing.T) {
			app, dir := newMediaTestApp(t, map[string][]byte{tc.file: []byte(tc.src)})
			t.Cleanup(app.closePlugins)
			path := filepath.Join(dir, tc.file)
			app.openFileTab(path)
			app.mdPreviewMode = 1
			app.showSidebar, app.ai.show = false, false
			tt := ui.NewTester(app.view, 1420, 800)
			tt.Frame()
			area, ok := tt.Find(tr("Mermaid 原生图表", "Native Mermaid diagram"))
			entries := app.mediaState().diagrams.recent
			if !ok || len(entries) != 1 {
				t.Fatalf("missing canvas or cached scene: %v %d", area, len(entries))
			}
			sc := entries[0].scene
			var hit diagram.Rect
			for _, it := range sc.Items {
				if (tc.label != "" && it.Shape == diagram.Label && it.Text == tc.label) ||
					(tc.label == "" && it.Shape == diagram.Ellipse) {
					hit = it.Bounds
					break
				}
			}
			if hit.W <= 0 {
				t.Fatalf("missing click target %q", tc.label)
			}
			origin := app.localDiagram(0, 0)
			tt.ClickAt(area.X+(area.W-sc.Width)/2+hit.X+hit.W/2, area.Y+(area.H-sc.Height)/2+hit.Y+hit.H/2)
			tt.Frame()
			if app.mdPreviewMode != 2 || app.currentTab().editor.CursorPos().Line != tc.line-1 {
				t.Fatalf("wanted split at source line %d, got mode %d and cursor %v", tc.line, app.mdPreviewMode, app.currentTab().editor.CursorPos())
			}
			if !tt.HasText(tr("兼容预览", "Compatible")) {
				t.Fatal("source jump lost native mode")
			}
			app.currentTab().doc.Buffer.EditRemote(editor.Edit{Text: "%% edit\n"})
			if app.jumpToDiagram(origin, 2) {
				t.Fatal("navigated a stale diagram")
			}
		})
	}
}

func TestMermaidEditUndoRestoresNativeAndManualOverridesExpire(t *testing.T) {
	t.Parallel()
	const src = "pie showData\n\"完成\":3\n\"待办\":1"
	app, dir := newMediaTestApp(t, map[string][]byte{"status.mmd": []byte(src)})
	t.Cleanup(app.closePlugins)
	path := filepath.Join(dir, "status.mmd")
	app.openFileTab(path)
	app.mdPreviewMode = 1
	app.showSidebar, app.ai.show = false, false
	tt := ui.NewTester(app.view, 1350, 790)
	tt.Frame()
	nativeCanvasBounds(t, tt)
	initial := app.mediaState().diagrams.recent[0].scene
	buf := app.currentTab().doc.Buffer
	buf.Edit(editor.Edit{Start: buf.Len(), End: buf.Len(), Text: "\n\"完成\":2"})
	tt.Frame()
	if !tt.HasText(tr("自动兼容", "Auto fallback")) || tt.HasText(tr("查看大图", "Open viewer")) {
		t.Fatal("duplicate section did not replace the old scene")
	}
	clickDiagramControl(t, tt, tr("仅原生", "Native only"))
	if !buf.Undo() {
		t.Fatal("failed to undo the duplicate")
	}
	tt.Frame()
	nativeCanvasBounds(t, tt)
	if tt.HasText(tr("恢复自动", "Auto")) || app.mediaState().diagrams.recent[0].scene != initial {
		t.Fatal("undo did not restore cached automatic native drawing")
	}
	if !buf.Redo() {
		t.Fatal("failed to restore the unsupported section")
	}
	tt.Frame()
	if !tt.HasText(tr("自动兼容", "Auto fallback")) {
		t.Fatal("redo did not return to automatic compatibility mode")
	}
}

func TestMermaidNativeCacheAndUnsupportedInput(t *testing.T) {
	t.Parallel()
	var cache diagramCache
	var req diagramRequest
	k := diagramKey{source: "sequenceDiagram\nA->>+B: 读取\nB-->>-A: 返回", width: 450}
	req.start(nil, &cache, k)
	if req.scene == nil || req.err != nil {
		t.Fatalf("initial render: %v", req.err)
	}
	first := req.scene
	for range 120 {
		req.start(nil, &cache, k)
	}
	if req.scene != first {
		t.Fatal("unchanged source relaid out")
	}
	var other diagramRequest
	other.start(nil, &cache, k)
	if other.scene != first {
		t.Fatal("identical diagram should reuse immutable geometry")
	}
	k.width = 940
	req.start(nil, &cache, k)
	if req.scene == nil || req.scene == first {
		t.Fatal("new width did not reflow")
	}
	for _, src := range []string{"gantt\nT :id, after missing, 1d", "gitGraph\n    commit", strings.Repeat("x", diagram.MaxSourceBytes+1)} {
		k.source = src
		req.start(nil, &cache, k)
		if req.err == nil || req.scene != nil {
			t.Fatalf("invalid input %.24q left old drawing", src)
		}
	}
	if len(cache.recent) != 1 {
		t.Fatal("invalid results or redundant resolutions retained")
	}
}

func TestMermaidNativeImmutableGeometryAcrossThemes(t *testing.T) {
	t.Parallel()
	a := &App{}
	pal := theme.Resolve(theme.Dark, true)
	const src = "```mermaid\nmindmap\n  root((计划))\n    测试\n    验收\n```"
	tt := ui.NewTester(func(c *ui.Context) { a.markdownPreviewView(c, pal, src, "preview.md") }, 590, 470)
	tt.Frame()
	if len(a.mediaState().diagrams.recent) != 1 {
		t.Fatal("missing mind map")
	}
	old := a.mediaState().diagrams.recent[0].scene
	pal = theme.Resolve(theme.Light, false)
	tt.Frame()
	if a.mediaState().diagrams.recent[0].scene != old || !tt.HasText(tr("兼容预览", "Compatible")) {
		t.Fatal("recreated or lost canvas on palette change")
	}
}

func TestMermaidNativeReadOnlyFallback(t *testing.T) {
	t.Parallel()
	app := &App{}
	pt := &pluginDocTab{Key: "test", View: &godeplugin.DocumentView{
		MarkdownBody: "# Preview\n\n```mermaid\ngitGraph\n    commit\n```\n",
	}}
	pal := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) { app.pluginDocTabView(c, pal, pt) }, 770, 520)
	tt.Frame()
	if !tt.HasText(tr("自动兼容", "Auto fallback")) || !tt.HasText("gitGraph") {
		t.Fatalf("expected automatic fallback with no system WebView: %v", tt.Texts())
	}
	clickDiagramControl(t, tt, tr("仅原生", "Native only"))
	if !tt.HasText("gitGraph") || !tt.HasText(tr("暂不支持", "Unsupported")) || app.currentTab() != nil {
		t.Fatalf("expected diagnostic and readable source: %v", tt.Texts())
	}
	clickDiagramControl(t, tt, tr("恢复自动", "Auto"))
	if !tt.HasText(tr("自动兼容", "Auto fallback")) {
		t.Fatal("did not restore automatic selection")
	}
}

func TestMermaidNativeOffscreenAndOversize(t *testing.T) {
	t.Parallel()
	app := &App{}
	pal := theme.Resolve(theme.Dark, true)
	source := "flowchart LR\nA --> B"
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Scroll(c).Fill().Children(func() {
			app.diagramPanel(c, pal, source, diagramOrigin{}, nil)
			ui.Box(c).Height(2400)
		})
	}, 760, 450)
	tt.Frame()
	if !tt.HasText(tr("适应", "Fit")) {
		t.Fatal("missing visible scene")
	}
	sc := app.mediaState().diagrams.recent[0].scene
	tt.Scroll(420, 350, 0, 1800)
	tt.Frame()
	if tt.HasText(tr("适应", "Fit")) {
		t.Fatal("offscreen canvas still mounted")
	}
	tt.Scroll(420, 350, 0, -1800)
	tt.Frame()
	if !tt.HasText(tr("适应", "Fit")) || app.mediaState().diagrams.recent[0].scene != sc {
		t.Fatal("scene did not return from cache")
	}
	source = strings.Repeat("x", diagram.MaxSourceBytes+1)
	tt.Frame()
	if tt.HasText(tr("适应", "Fit")) || !tt.HasText("256 KiB") {
		t.Fatal("oversized edit kept old drawing controls")
	}
}

func TestMermaidNativeModeScopedToDocument(t *testing.T) {
	t.Parallel()
	a := &App{}
	pal := theme.Resolve(theme.Dark, true)
	source := "```mermaid\nflowchart LR\nA --> B\n```\n"
	show := true
	tt := ui.NewTester(func(c *ui.Context) {
		if show {
			a.markdownPreviewView(c, pal, source, "notes.md")
		}
	}, 790, 500)
	tt.Frame()
	clickDiagramControl(t, tt, tr("兼容预览", "Compatible"))
	show = false
	tt.Frame()
	source = "```mermaid\nsequenceDiagram\nX->>Y: next\n```\n" + source
	show = true
	tt.Frame()
	tt.Frame()
	if tt.HasText(tr("恢复自动", "Auto")) || !tt.HasText(tr("Mermaid 原生图表", "Native Mermaid diagram")) {
		t.Fatal("old compatibility preference applied to a new chart in the same slot")
	}
}

func TestMermaidNativeReadOnlyClickStaysInPlugin(t *testing.T) {
	t.Parallel()
	app, dir := newMediaTestApp(t, map[string][]byte{"other.md": []byte("do not move\n")})
	t.Cleanup(app.closePlugins)
	path := filepath.Join(dir, "other.md")
	app.openFileTab(path)
	before := app.currentTab().editor.CursorPos()
	pt := &pluginDocTab{Key: "issue", View: &godeplugin.DocumentView{
		MarkdownBody: "```mermaid\nflowchart LR\nA[First] --> B[Next]\n```\n",
	}}
	tt := ui.NewTester(func(c *ui.Context) {
		app.pluginDocTabView(c, theme.Resolve(theme.Dark, true), pt)
	}, 840, 540)
	tt.Frame()
	r, ok := tt.Find(tr("Mermaid 原生图表", "Native Mermaid diagram"))
	if !ok || len(app.mediaState().diagrams.recent) != 1 {
		t.Fatal("no plugin diagram")
	}
	sc := app.mediaState().diagrams.recent[0].scene
	for _, it := range sc.Items {
		if it.Text == "Next" {
			tt.ClickAt(r.X+(r.W-sc.Width)/2+it.Bounds.X+it.Bounds.W/2, r.Y+(r.H-sc.Height)/2+it.Bounds.Y+it.Bounds.H/2)
			break
		}
	}
	tt.Frame()
	if !tt.HasText("A[First] --> B[Next]") || !tt.HasText(tr("返回图表", "Show diagram")) || app.activeAbs != path || app.currentTab().editor.CursorPos() != before {
		t.Fatal("plugin click did not stay in its own source")
	}
}

func TestMermaidNativeCacheEviction(t *testing.T) {
	t.Parallel()
	var cache diagramCache
	for i := range 20 {
		k := diagramKey{source: strings.Repeat("a", i+1), width: 500}
		cache.remember(diagramResult{key: k, scene: &diagram.Scene{Width: 500, Height: 200}})
	}
	if len(cache.recent) != 16 || cache.lookup(diagramKey{source: "a", width: 500}).scene != nil {
		t.Fatal("oldest scene should have been evicted")
	}
	cache.remember(diagramResult{key: diagramKey{source: "large"}, scene: &diagram.Scene{
		Items: []diagram.Item{{Text: strings.Repeat("a", 8<<20)}},
	}})
	if cache.lookup(diagramKey{source: "large"}).scene != nil {
		t.Fatal("oversized layout retained in the window cache")
	}
}

func TestMermaidCacheIncludesModelStorage(t *testing.T) {
	t.Parallel()
	var src strings.Builder
	src.WriteString("pie")
	for i := range 128 {
		fmt.Fprintf(&src, "\n\"%d\": 1", i)
	}
	m, err := diagram.Parse(src.String())
	if err != nil {
		t.Fatal(err)
	}
	// The drawing fits on its own, but its retained slice table and source
	// push the entry over the cache budget.
	scene := &diagram.Scene{Items: []diagram.Item{{Text: strings.Repeat("x", 8<<20-4096)}}}
	var cache diagramCache
	cache.remember(diagramResult{key: diagramKey{source: src.String()}, scene: scene, model: m})
	if len(cache.recent) != 0 {
		t.Fatal("model allocations were not charged against the cache")
	}
}
