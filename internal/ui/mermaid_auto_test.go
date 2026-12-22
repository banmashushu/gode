package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
)

func TestMermaidAutoNativeByDefault(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		"gantt\n    Plan :a, 2026-12-11, 1d",
		"flowchart LR\nA --> B",
		"graph TD\nA --> B",
		"sequenceDiagram\nA->>+B: ping\nB-->>-A: pong",
		"mindmap\n  root((Plan))\n    Tasks",
		"pie showData title 进度\n    \"完成\" : 3\n    \"待办\" : 1",
		"timeline\n    title 发布\n    section 验收\n    周五 : 打包\n         : 测试\n    周一 : 上线",
		"journey\n    title 试用\n    section 预览\n      打开: 5: 甲, 乙\n      调整: 2: 甲",
		"classDiagram\n    class Repo {\n        +String name\n        +save()\n    }\n    Store <|-- Repo",
		"erDiagram\n    USER ||--o{ TASK : owns\n    USER {\n        int id PK\n    }",
		"stateDiagram-v2\n    [*] --> Idle\n    Idle --> Busy : start\n    Busy --> Idle : done\n    Idle --> [*]",
		"xychart\n    x-axis [a, b, c]\n    y-axis 0 --> 10\n    bar [2, 3, 4]\n    line [3, 5, 8]",
		"xychart-beta\n    x-axis [a, b, c]\n    bar [2, 3, 4]",
	} {
		t.Run(strings.Fields(src)[0], func(t *testing.T) {
			a := &App{}
			tt := ui.NewTester(func(c *ui.Context) {
				a.markdownPreviewView(c, theme.Resolve(theme.Light, false), src, "chart.mmd")
			}, 840, 520)
			tt.Frame()
			if !tt.HasText(tr("Mermaid 原生图表", "Native Mermaid diagram")) || len(a.mediaState().diagrams.recent) != 1 {
				t.Fatalf("did not render natively on open: %v", tt.Texts())
			}
			clickDiagramControl(t, tt, tr("兼容预览", "Compatible"))
			if !tt.HasText(tr("恢复自动", "Auto")) || !tt.HasText(strings.Fields(src)[0]) {
				t.Fatalf("missing manual fallback or original source without WebView: %v", tt.Texts())
			}
			clickDiagramControl(t, tt, tr("恢复自动", "Auto"))
			nativeCanvasBounds(t, tt)
		})
	}
}

func TestMermaidAutoFallbackFollowsEdits(t *testing.T) {
	t.Parallel()
	a := &App{}
	source := "flowchart LR\nA --> B"
	tt := ui.NewTester(func(c *ui.Context) {
		a.markdownPreviewView(c, theme.Resolve(theme.Dark, true), source, "chart.mermaid")
	}, 860, 640)
	tt.Frame()
	nativeCanvasBounds(t, tt)
	for _, src := range []string{
		"gitGraph\n    commit",
		"pie\n    \"A\": 1\n    \"A\": 2",
		"timeline TD\n    Monday : First",
		"journey\n    Open: 2.5: A",
		"classDiagram\n    namespace App {\n        class Repo\n    }",
		"erDiagram\n    USER {\n        int id PK\n    }\n    style USER fill:#f9f",
		"stateDiagram-v2\n    Busy --> Busy : wait",
		"xychart-beta\n    x-axis [a, b, c]\n    bar [2, 3]",
		"flowchart LR\nA --> B\nB --> A",
		"flowchart TD\nsubgraph Group\nA --> B\nend",
		"sequenceDiagram\npar One\nA->>B: ping\nend",
		"gantt\ndateFormat DD-MM-YYYY\nA :a, 14-12-2026, 2d",
		"mindmap\n  root((Plan))\n    child\n    ::icon(fa fa-book)",
	} {
		source = src
		for range 4 {
			tt.Frame()
			if !tt.HasText(tr("自动兼容", "Auto fallback")) || !tt.HasText("WebView") ||
				!tt.HasText(strings.Fields(src)[0]) || tt.HasText(tr("查看大图", "Open viewer")) {
				t.Fatalf("expected stable fallback and source for %q: %v", src, tt.Texts())
			}
		}
		source = "flowchart LR\nA --> C"
		tt.Frame()
		nativeCanvasBounds(t, tt)
	}
	for _, src := range []string{"gantt\nBroken :x, after missing, 1d", "pie\n\"oops\": NaN", "journey\nOpen: x: A", strings.Repeat("x", 256*1024+1)} {
		source = src
		tt.Frame()
		if tt.HasText(tr("自动兼容", "Auto fallback")) || tt.HasText("WebView") || tt.HasText(tr("查看大图", "Open viewer")) {
			t.Fatal("invalid or oversized diagram requested WebView or kept stale geometry")
		}
	}
}

func TestMermaidAutoMixedBlocks(t *testing.T) {
	t.Parallel()
	a := &App{}
	const pie = "```mermaid\npie\n\"A\":1\n```\n\n"
	const src = "# Mixed\n\n" + pie + pie + "```mermaid\ngitGraph\n    commit\n```\n\n```go\nvar x = 2\n```"
	tt := ui.NewTester(func(c *ui.Context) {
		a.markdownPreviewView(c, theme.Resolve(theme.Light, false), src, "mixed.md")
	}, 930, 1500)
	tt.Frame()
	if !tt.HasText(tr("自动兼容", "Auto fallback")) || !tt.HasText("gitGraph") || !tt.HasText("var x = 2") || len(a.mediaState().diagrams.recent) != 1 {
		t.Fatalf("unexpected mixed blocks: %v", tt.Texts())
	}
	nativeCanvasBounds(t, tt)
	clickDiagramControl(t, tt, tr("兼容预览", "Compatible"))
	if !tt.HasText(tr("自动兼容", "Auto fallback")) || !tt.HasText(tr("恢复自动", "Auto")) || !tt.HasText(tr("兼容预览", "Compatible")) || !tt.HasText("pie") {
		t.Fatal("overriding one block changed another")
	}
	clickDiagramControl(t, tt, tr("恢复自动", "Auto"))
	if tt.HasText("pie") || !tt.HasText("gitGraph") {
		t.Fatal("restoring automatic rendering affected the fallback block")
	}
}

func TestMermaidAutoFallbackDoesNotRestartOnResize(t *testing.T) {
	t.Parallel()
	var cache diagramCache
	var req diagramRequest
	key := diagramKey{source: "flowchart LR\nA --> B\nB --> A", width: 790}
	req.start(nil, &cache, key)
	if !diagramAuto.useWebView(req.err) {
		t.Fatal("expected compatibility preview for a cycle")
	}
	generation := req.generation
	key.width = 410
	req.start(nil, &cache, key)
	if req.generation != generation {
		t.Fatal("restarted a syntax fallback on resize")
	}
	key.source = "flowchart LR\nA --> B"
	req.start(nil, &cache, key)
	if req.scene == nil || diagramAuto.useWebView(req.err) {
		t.Fatal("an edit should retry native rendering")
	}
}

func TestMermaidAutoLimitsTakePriority(t *testing.T) {
	t.Parallel()
	a := &App{}
	var src string
	tt := ui.NewTester(func(c *ui.Context) {
		a.markdownPreviewView(c, theme.Resolve(theme.Light, false), src, "large.mmd")
	}, 850, 530)
	for _, header := range []string{"pie", "gitGraph"} {
		src = header + "\n" + strings.Repeat("\"a\":1\n", 4100)
		tt.Frame()
		if !tt.HasText(tr("图表超过限制", "Diagram limit exceeded")) || tt.HasText(tr("自动兼容", "Auto fallback")) || tt.HasText("WebView") {
			t.Fatalf("%s bypassed resource checks before dispatch", header)
		}
	}
}

func TestMermaidUnclosedFenceStaysSource(t *testing.T) {
	t.Parallel()
	a := &App{}
	src := "```mermaid\npie\n    \"Done\": 1\n"
	tt := ui.NewTester(func(c *ui.Context) {
		a.markdownPreviewView(c, theme.Resolve(theme.Light, false), src, "stream.md")
	}, 820, 650)
	tt.Frame()
	if !tt.HasText("Done") || tt.HasText("WebView") || len(a.mediaState().diagrams.recent) != 0 {
		t.Fatalf("unfinished code fence started rendering: %v", tt.Texts())
	}
	src += "```\n"
	tt.Frame()
	nativeCanvasBounds(t, tt)
}

func TestMermaidLateResultsAfterEditsAndClose(t *testing.T) {
	t.Parallel()
	// Run the real renderer, holding only its delivery to the UI thread.
	updates := make(chan func(), 8)
	a := &App{testPostUIHook: func(f func()) { updates <- f }}
	src := "pie\n\"Done\": 1"
	open := true
	tt := ui.NewTester(func(c *ui.Context) {
		if open {
			a.markdownPreviewView(c, theme.Resolve(theme.Light, false), src, "draft.mmd")
		}
	}, 820, 620)
	next := func() func() {
		t.Helper()
		select {
		case f := <-updates:
			return f
		case <-time.After(5 * time.Second):
			t.Fatal("diagram result did not reach the window queue")
			return nil
		}
	}
	tt.Frame()
	if len(a.mediaState().diagrams.recent) != 0 {
		t.Fatal("rendering bypassed the window queue")
	}
	stale := next()
	src = "gitGraph\n    commit"
	tt.Frame()
	next()()
	stale()
	tt.Frame()
	if !tt.HasText(tr("自动兼容", "Auto fallback")) || len(a.mediaState().diagrams.recent) != 0 {
		t.Fatal("late native result replaced compatibility preview")
	}
	src = "timeline\n    Monday : Shipped"
	tt.Frame()
	afterClose := next()
	open = false
	tt.Frame()
	afterClose()
	if len(a.mediaState().diagrams.recent) != 0 {
		t.Fatal("closed diagram accepted a stale scene")
	}
}
