package ui

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/egoist/mygo/ui"

	gp "gode/pkg/godeplugin"
)

func makeWidgetTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 32, G: 128, B: 224, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPluginMarkdownURLValidation(t *testing.T) {
	t.Parallel()
	if got, ok := validatePluginMarkdownURL("https://example.com/docs?a=1"); !ok || got != "https://example.com/docs?a=1" {
		t.Fatalf("valid https URL rejected: %q %v", got, ok)
	}
	for _, bad := range []string{
		"",
		"mailto:test@example.com",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"https://user:pass@example.com/secret",
		"https://:443/",
		"/relative/path",
		`\\server\share\file`,
	} {
		if _, ok := validatePluginMarkdownURL(bad); ok {
			t.Errorf("unsafe markdown link accepted: %q", bad)
		}
	}
}

func TestDecodePluginRGBARejectsOversizedImageBeforeFullDecode(t *testing.T) {
	t.Parallel()
	okPNG := makeWidgetTestPNG(t, 16, 16)
	rgba, err := decodePluginRGBA(okPNG, []string{"png"}, 64, 1024)
	if err != nil || rgba.Bounds().Dx() != 16 || rgba.Bounds().Dy() != 16 {
		t.Fatalf("valid PNG failed: %v", err)
	}
	// Exceeds maxDim (8 < 16) -> rejected at DecodeConfig stage.
	if _, err := decodePluginRGBA(okPNG, []string{"png"}, 8, 1024); err == nil {
		t.Fatal("oversized dimension should be rejected")
	}
	// Exceeds maxPixels (100 < 256) -> rejected at DecodeConfig stage.
	if _, err := decodePluginRGBA(okPNG, []string{"png"}, 64, 100); err == nil {
		t.Fatal("oversized pixel count should be rejected")
	}
	// Format not in allowlist -> rejected.
	if _, err := decodePluginRGBA(okPNG, []string{"jpeg"}, 64, 1024); err == nil {
		t.Fatal("disallowed format should be rejected")
	}
}

func TestNativeWidgetsRenderSyncAndEmitNamespacedEvents(t *testing.T) {
	t.Parallel()
	half := 0.4
	imgB64 := base64.StdEncoding.EncodeToString(makeWidgetTestPNG(t, 8, 8))
	root := &gp.Node{
		ID: "root", Type: "split",
		Props: gp.NodeProps{Split: &gp.SplitProps{Direction: "horizontal", Ratio: 0.4}},
		Children: []gp.Node{
			{
				ID: "nav-card", Type: "card",
				Props: gp.NodeProps{Card: &gp.CardProps{Title: "Nodes", Subtitle: "Tree & List"}},
				Children: []gp.Node{
					{
						ID: "t1", Type: "tree",
						Props: gp.NodeProps{
							Tree: &gp.TreeProps{
								Selected: "n1",
								Nodes: []gp.TreeNode{
									{ID: "n1", Title: "Alpha", Expandable: true, Expanded: true, Children: []gp.TreeNode{{ID: "n2", Title: "Beta"}}},
								},
							},
						},
						Events: []string{"tree.select", "tree.toggle"},
					},
					{
						ID: "l1", Type: "list",
						Props: gp.NodeProps{
							List: &gp.ListProps{
								Selected: "row1",
								Items:    []gp.ListItem{{ID: "row1", Title: "First Row", Badge: "NEW"}, {ID: "row2", Title: "Second Row"}},
							},
						},
						Events: []string{"list.select"},
					},
				},
			},
			{
				ID: "detail", Type: "column",
				Children: []gp.Node{
					{ID: "b1", Type: "badge", Props: gp.NodeProps{Text: "LIVE", Tone: "success"}},
					{ID: "d1", Type: "divider", Props: gp.NodeProps{Divider: &gp.DividerProps{Direction: "horizontal"}}},
					{ID: "p1", Type: "progress", Props: gp.NodeProps{Progress: &gp.ProgressProps{Value: &half, Label: "Loading"}}},
					{ID: "m1", Type: "markdown", Props: gp.NodeProps{Markdown: &gp.MarkdownProps{Text: "## Heading\nBody text"}}},
					{ID: "i1", Type: "image", Props: gp.NodeProps{Image: &gp.ImageProps{Data: imgB64, Width: 24, Height: 24}}},
					{ID: "f1", Type: "input", Props: gp.NodeProps{Label: "Nested Name", Value: "hello"}, Events: []string{"change"}},
				},
			},
		},
	}

	var v nativeSurfaceView
	var emitted []struct {
		node, typ string
		payload   string
	}
	emit := func(nodeID, typ string, payload json.RawMessage) {
		emitted = append(emitted, struct {
			node, typ string
			payload   string
		}{nodeID, typ, string(payload)})
		v.Resolve(nodeID, nil)
	}
	app := &App{}
	tt := ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		ui.Column(c).Fill().Children(func() {
			v.Render(c, p, root, false, false, emit)
		})
	}, 960, 640)
	tt.Frame()

	// Verify syncNode recursed through split & card to discover nested input field f1.
	if f := v.fields["f1"]; f == nil || !f.visible || f.text != "hello" {
		t.Fatalf("syncNode did not discover nested input inside split/card: %+v", v.fields["f1"])
	}
	for _, want := range []string{"Nodes", "Alpha", "Beta", "First Row", "Second Row", "LIVE", "Loading", "40%"} {
		if !tt.HasText(want) {
			t.Fatalf("expected widget text %q, got %v", want, tt.Texts())
		}
	}

	// Click "Second Row" -> emits list.select with {"id":"row2"}.
	if err := tt.Click("Second Row"); err != nil {
		t.Fatalf("click list item: %v", err)
	}
	tt.Frame()
	if len(emitted) != 1 || emitted[0].node != "l1" || emitted[0].typ != "list.select" || emitted[0].payload != `{"id":"row2"}` {
		t.Fatalf("unexpected list event: %+v", emitted)
	}

	// Click "Beta" -> emits tree.select with {"id":"n2"}.
	if err := tt.Click("Beta"); err != nil {
		t.Fatalf("click tree node: %v", err)
	}
	tt.Frame()
	if len(emitted) != 2 || emitted[1].node != "t1" || emitted[1].typ != "tree.select" || emitted[1].payload != `{"id":"n2"}` {
		t.Fatalf("unexpected tree event: %+v", emitted)
	}
}
