package godeplugin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"strings"
	"testing"
)

func tinyPNGData(t *testing.T) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestValidateWidgetsRequiresCapabilityAndEnforcesConstraints(t *testing.T) {
	half := 0.5
	view := ViewResult{
		Revision:    0,
		ViewVersion: 1,
		Root: &Node{
			ID: "root", Type: "split",
			Props: NodeProps{Split: &SplitProps{Direction: "horizontal", Ratio: 0.35}},
			Children: []Node{
				{
					ID: "left-card", Type: "card",
					Props: NodeProps{Card: &CardProps{Title: "Explorer", Subtitle: "Schema"}},
					Children: []Node{
						{
							ID: "tree1", Type: "tree",
							Props: NodeProps{
								Tree: &TreeProps{
									Selected: "n2",
									Nodes: []TreeNode{
										{ID: "n1", Title: "Root", Expanded: true, Children: []TreeNode{{ID: "n2", Title: "Child"}}},
									},
								},
							},
							Events: []string{"tree.select", "tree.toggle", "tree.activate"},
						},
					},
				},
				{
					ID: "right-col", Type: "column",
					Children: []Node{
						{ID: "b1", Type: "badge", Props: NodeProps{Text: "READY", Tone: "success"}},
						{ID: "d1", Type: "divider", Props: NodeProps{Divider: &DividerProps{Direction: "horizontal"}}},
						{ID: "p1", Type: "progress", Props: NodeProps{Progress: &ProgressProps{Value: &half, Label: "Sync"}}},
						{ID: "m1", Type: "markdown", Props: NodeProps{Markdown: &MarkdownProps{Text: "# Hello\n[link](https://example.com)"}}},
						{ID: "i1", Type: "image", Props: NodeProps{Image: &ImageProps{Data: tinyPNGData(t), Width: 32, Height: 32, Fit: "contain"}}},
						{
							ID: "l1", Type: "list",
							Props: NodeProps{
								List: &ListProps{
									Selected:   "it1",
									Searchable: true,
									Items:      []ListItem{{ID: "it1", Title: "Item 1", Badge: "ok"}},
								},
							},
							Events: []string{"list.select", "list.activate"},
						},
					},
				},
			},
		},
	}

	// Legacy ValidateView and missing ui.widgets/1 must reject widget controls.
	if err := ValidateView(view); err == nil {
		t.Fatal("legacy ValidateView should reject widget controls")
	}
	if err := ValidateViewWithCapabilities(view, []string{CapabilityNative}); err == nil {
		t.Fatal("missing ui.widgets/1 should reject widget controls")
	}
	if err := ValidateViewWithCapabilities(view, []string{CapabilityNative, CapabilityWidgets}); err != nil {
		t.Fatalf("valid widget tree rejected: %v", err)
	}

	// Clone must deep-copy all widget sub-structs and nested slices.
	cloned := cloneControl(*view.Root)
	view.Root.Children[0].Children[0].Props.Tree.Nodes[0].Children[0].Title = "MUTATED"
	view.Root.Children[1].Children[5].Props.List.Items[0].Title = "MUTATED"
	*view.Root.Children[1].Children[2].Props.Progress.Value = 0.99
	if cloned.Children[0].Children[0].Props.Tree.Nodes[0].Children[0].Title != "Child" ||
		cloned.Children[1].Children[5].Props.List.Items[0].Title != "Item 1" ||
		*cloned.Children[1].Children[2].Props.Progress.Value != 0.5 {
		t.Fatal("cloneControl did not deep-copy widget properties")
	}
}

func TestWidgetValidationRejectsMalformedInputs(t *testing.T) {
	caps := []string{CapabilityNative, CapabilityWidgets}
	nan := math.NaN()
	cases := map[string]*Node{
		"split-1-child":     {ID: "s", Type: "split", Children: []Node{{ID: "a", Type: "text", Props: NodeProps{Text: "x"}}}},
		"split-bad-ratio":   {ID: "s", Type: "split", Props: NodeProps{Split: &SplitProps{Ratio: 0.95}}, Children: []Node{{ID: "a", Type: "text"}, {ID: "b", Type: "text"}}},
		"progress-mutex":    {ID: "p", Type: "progress", Props: NodeProps{Progress: &ProgressProps{Indeterminate: true, Value: &nan}}},
		"progress-nan":      {ID: "p", Type: "progress", Props: NodeProps{Progress: &ProgressProps{Value: &nan}}},
		"markdown-too-big":  {ID: "m", Type: "markdown", Props: NodeProps{Markdown: &MarkdownProps{Text: strings.Repeat("a", MaxMarkdownBytes+1)}}},
		"markdown-tbl-oom":  {ID: "m", Type: "markdown", Props: NodeProps{Markdown: &MarkdownProps{Text: strings.Repeat("|a", 33) + "|\n" + strings.Repeat("|-", 33) + "|\n|1|\n"}}},
		"markdown-tbl-cell": {ID: "m", Type: "markdown", Props: NodeProps{Markdown: &MarkdownProps{Text: strings.Repeat("|a", 20) + "|\n" + strings.Repeat("|-", 20) + "|\n" + strings.Repeat("|1|\n", 210)}}},
		"image-bad-b64":     {ID: "i", Type: "image", Props: NodeProps{Image: &ImageProps{Data: "!!!not-base64"}}},
		"badge-empty":       {ID: "b", Type: "badge", Props: NodeProps{Text: "   "}},
		"list-bad-selected": {ID: "l", Type: "list", Props: NodeProps{List: &ListProps{Selected: "missing", Items: []ListItem{{ID: "a", Title: "A"}}}}},
		"tree-dup-id":       {ID: "t", Type: "tree", Props: NodeProps{Tree: &TreeProps{Nodes: []TreeNode{{ID: "x", Title: "A", Children: []TreeNode{{ID: "x", Title: "B"}}}}}}},
		"foreign-props":     {ID: "x", Type: "text", Props: NodeProps{Text: "hi", List: &ListProps{}}},
	}

	for name, root := range cases {
		if err := ValidateViewWithCapabilities(ViewResult{Revision: 0, ViewVersion: 1, Root: root}, caps); err == nil {
			t.Errorf("case %s: expected validation error", name)
		}
	}
}

func TestWidgetEventsRespectReadOnlyAndEffectIsolation(t *testing.T) {
	root := &Node{
		ID: "root", Type: "column",
		Children: []Node{
			{
				ID: "l1", Type: "list",
				Props:  NodeProps{List: &ListProps{Items: []ListItem{{ID: "it1", Title: "One"}}}},
				Events: []string{"list.select", "list.activate"},
			},
			{
				ID: "t1", Type: "tree",
				Props:  NodeProps{Tree: &TreeProps{Nodes: []TreeNode{{ID: "n1", Title: "Node", Expandable: true}}}},
				Events: []string{"tree.select", "tree.toggle", "tree.activate"},
			},
		},
	}
	payload := json.RawMessage(`{"id":"it1"}`)
	if err := ValidateEvent(root, EventRequest{NodeID: "l1", Type: "list.select", Payload: payload}, true); err != nil {
		t.Fatalf("list.select should be allowed in read-only mode: %v", err)
	}
	if err := ValidateEvent(root, EventRequest{NodeID: "l1", Type: "list.activate", Payload: payload}, true); err == nil {
		t.Fatal("list.activate must be rejected in read-only mode")
	}
	if err := ValidateEvent(root, EventRequest{NodeID: "l1", Type: "list.activate", Payload: payload}, false); err != nil {
		t.Fatalf("list.activate should be allowed in edit mode: %v", err)
	}
	if err := ValidateEvent(root, EventRequest{NodeID: "t1", Type: "tree.toggle", Payload: json.RawMessage(`{"id":"n1"}`)}, true); err != nil {
		t.Fatalf("tree.toggle should be allowed in read-only mode: %v", err)
	}
	if err := ValidateEffectsForTree(root, EventRequest{NodeID: "l1", Type: "list.activate", Payload: payload}, []Effect{{ID: "e1", Type: "workspace.list"}}, []string{CapabilityWorkspaceList}); err == nil {
		t.Fatal("list.activate must never authorize host effects")
	}
}
