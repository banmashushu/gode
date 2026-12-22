package ui

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/diagram"
	"gode/internal/theme"
)

func longSequence(rows int) string {
	var s strings.Builder
	s.WriteString("sequenceDiagram\nparticipant A as 编辑器\nparticipant B as 服务\n")
	for i := 1; i <= rows; i++ {
		fmt.Fprintf(&s, "A->>B: 第 %d 步\n", i)
	}
	return s.String()
}

func clickDiagramControl(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	if err := tt.Click(label); err != nil {
		t.Fatalf("click %q: %v", label, err)
	}
	tt.Frame()
}

func nativeCanvasBounds(t *testing.T, tt *ui.Tester) ui.Rect {
	t.Helper()
	r, ok := tt.Find(tr("Mermaid 原生图表", "Native Mermaid diagram"))
	if !ok || r.W == 0 || r.H == 0 {
		t.Fatal("no native canvas")
	}
	return r
}

func TestMermaidLongStandaloneWheelReachesLastMessage(t *testing.T) {
	t.Parallel()
	const n = 100
	a, dir := newMediaTestApp(t, map[string][]byte{"long.mmd": []byte(longSequence(n))})
	t.Cleanup(a.closePlugins)
	a.openFileTab(filepath.Join(dir, "long.mmd"))
	a.mdPreviewMode = 1
	a.showSidebar, a.ai.show = false, false
	tt := ui.NewTester(a.view, 1280, 680)
	tt.Frame()
	area := nativeCanvasBounds(t, tt)
	if area.Y+area.H > 680 {
		t.Fatalf("canvas overflows editor: %+v", area)
	}
	tt.Scroll(area.X+80, area.Y+100, 0, 100000)
	tt.Frame()
	if after := nativeCanvasBounds(t, tt); after.Y != area.Y {
		t.Fatalf("outer editor scrolled away: %v -> %v", area, after)
	}
	scene := a.mediaState().diagrams.recent[0].scene
	for _, item := range scene.Items {
		if item.Shape == diagram.Label && item.Text == "第 100 步" {
			b := item.Bounds
			tt.ClickAt(area.X+(area.W-scene.Width)/2+b.X+b.W/2, area.Y+area.H-scene.Height+b.Y+b.H/2)
			if got := a.currentTab().editor.CursorPos().Line + 1; got != n+3 {
				t.Fatalf("last message opened line %d, want %d", got, n+3)
			}
			return
		}
	}
	t.Fatal("missing final message")
}

func TestMermaidLongInlineExpansionAndScroll(t *testing.T) {
	t.Parallel()
	a := &App{}
	src := "# 说明\n\n```mermaid\n" + longSequence(80) + "```\n\n下方正文\n\n" + strings.Repeat("more text\n\n", 35)
	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) { a.markdownPreviewView(c, p, src, "long.md") }, 840, 720)
	tt.Frame()
	compact := nativeCanvasBounds(t, tt)
	// Clipping subtracts float32 edges. Fractional font metrics can round
	// both positions and heights differently as the canvas moves.
	const delta, tolerance = 46, 0.01
	tt.Scroll(350, compact.Y+55, 0, delta)
	if after := nativeCanvasBounds(t, tt); math.Abs(float64(compact.Y)-float64(after.Y)-delta) > tolerance {
		t.Fatalf("inline diagram stole the page scroll: %v -> %v", compact, after)
	}
	clickDiagramControl(t, tt, tr("展开长图", "Expand"))
	expanded := nativeCanvasBounds(t, tt)
	// Tester.Find clips the result to the window. Verify the document
	// extent by reaching the paragraph immediately after the last message.
	height := a.mediaState().diagrams.recent[0].scene.Height
	tt.Scroll(340, 300, 0, height-360)
	tt.Frame()
	if r, ok := tt.Find("下方正文"); !ok || r.H <= 0 || r.Y < expanded.Y+360 || r.Y > expanded.Y+410 {
		t.Fatalf("paragraph below %.1f DIP diagram at %v, canvas %v", height, r, expanded)
	}
	tt.Scroll(340, 300, 0, -(height - 360 - 1500))
	tt.Frame()
	if r, ok := tt.Find(tr("收起长图", "Collapse")); !ok || r.Y < 0 || r.Y > 100 {
		t.Fatalf("scroll lost collapse control: %v", r)
	}
	clickDiagramControl(t, tt, tr("收起长图", "Collapse"))
	if r := nativeCanvasBounds(t, tt); math.Abs(float64(r.H)-float64(compact.H)) > tolerance || r.Y < 0 || r.Y >= 300 {
		t.Fatalf("collapse lost the chart: %v -> %v", compact, r)
	}
}

func TestMermaidLongWideCanvasPan(t *testing.T) {
	t.Parallel()
	scene := &diagram.Scene{Width: 4000, Height: 2500}
	var view diagramViewport
	tt := ui.NewTester(func(c *ui.Context) {
		view.canvas(c, theme.Resolve(theme.Light, false), scene, func(int) {})
	}, 500, 800)
	tt.Frame()
	tt.Scroll(200, 200, 240, 0)
	tt.Frame()
	if view.x != -240 {
		t.Fatalf("horizontal touchpad scroll lost: %v", view.x)
	}
}

func TestMermaidLongViewerAndFit(t *testing.T) {
	t.Parallel()
	app := &App{}
	p := theme.Resolve(theme.Light, false)
	src := "```mermaid\n" + longSequence(100) + "```\n"
	tt := ui.NewTester(func(c *ui.Context) { app.markdownPreviewView(c, p, src, "notes.md") }, 1180, 820)
	tt.Frame()
	small := nativeCanvasBounds(t, tt)
	first := app.mediaState().diagrams.recent[0].scene
	clickDiagramControl(t, tt, tr("查看大图", "Open viewer"))
	big, ok := tt.Find(tr("Mermaid 大图", "Mermaid viewer"))
	if !ok || big.W <= small.W || big.H <= small.H {
		t.Fatalf("viewer did not use the window: %v => %v", small, big)
	}
	clickDiagramControl(t, tt, tr("全图", "Fit all"))
	if !tt.HasText(fmt.Sprintf("%.0f%%", 100*big.H/first.Height)) {
		t.Fatalf("did not fit vertical extent of scene %.1f in %.1f: %v", first.Height, big.H, tt.Texts())
	}
	clickDiagramControl(t, tt, tr("原始大小", "Actual size"))
	if !tt.HasText("100%") {
		t.Fatal("failed to restore original detail")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if _, ok := tt.Find(tr("Mermaid 大图", "Mermaid viewer")); ok {
		t.Fatal("Escape did not dismiss the viewer")
	}
	if got := nativeCanvasBounds(t, tt); got != small || app.mediaState().diagrams.recent[0].scene != first {
		t.Fatal("modal lost inline geometry or position")
	}
}

func TestMermaidLongSequencePinsParticipants(t *testing.T) {
	t.Parallel()
	res := renderNativeDiagram(diagramResult{key: diagramKey{source: longSequence(60), width: 600}})
	if res.err != nil {
		t.Fatal(res.err)
	}
	var v diagramViewport
	got := 0
	tt := ui.NewTester(func(c *ui.Context) {
		v.canvas(c, theme.Resolve(theme.Light, false), res.scene, func(line int) { got = line })
	}, 600, 690)
	tt.Frame()
	tt.Scroll(230, 200, 0, 940)
	var actor diagram.Rect
	for _, it := range res.scene.Items {
		if it.Text == "编辑器" {
			actor = it.Bounds
			break
		}
	}
	tt.ClickAt(actor.X+actor.W/2, actor.Y+actor.H/2)
	if got != 2 {
		t.Fatalf("pinned actor should point to source line 2, got %d", got)
	}
}
