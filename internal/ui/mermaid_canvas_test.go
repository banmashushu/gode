package ui

import (
	"math"
	"testing"

	"github.com/egoist/mygo/ui"
	"gode/internal/diagram"
	"gode/internal/theme"
)

func TestMermaidCanvasGesturesAndHit(t *testing.T) {
	t.Parallel()
	scene := &diagram.Scene{Width: 600, Height: 320, Items: []diagram.Item{
		{Shape: diagram.Box, Bounds: diagram.Rect{X: 120, Y: 92, W: 60, H: 36}, Fill: diagram.Accent, Line: 7, ID: "test"},
	}}
	var view diagramViewport
	navigated := 0
	tt := ui.NewTester(func(c *ui.Context) {
		view.canvas(c, theme.Resolve(theme.Light, false), scene, func(line int) { navigated = line })
	}, 600, 420)
	tt.Frame()
	x, y := view.project(150, 110)
	tt.Pinch(x, y, 2)
	u, v := view.project(150, 110)
	if math.Abs(float64(x-u))+math.Abs(float64(y-v)) > .25 || view.scale < 1.8 {
		t.Fatalf("pinch lost focus: %v %v => %v %v (%v)", x, y, u, v, view.scale)
	}
	tt.Press(x, y)
	tt.Move(x-40, y-30)
	tt.Release(x-40, y-30)
	if navigated != 0 {
		t.Fatal("drag followed a source link")
	}
	u, v = view.project(150, 110)
	if math.Abs(float64(x-u-40)) > .25 || math.Abs(float64(y-v-30)) > .25 {
		t.Fatalf("pan failed: %v %v => %v %v", x, y, u, v)
	}
	tt.ClickAt(u, v)
	if navigated != 7 {
		t.Fatalf("clicked line %d", navigated)
	}
}
