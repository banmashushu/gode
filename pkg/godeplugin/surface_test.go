package godeplugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func sampleControls() *Node {
	return &Node{ID: "form", Type: "column", Children: []Node{
		{ID: "value", Type: "input", Events: []string{"change"}, Props: NodeProps{Value: "8080"}},
		{ID: "enabled", Type: "toggle", Events: []string{"change"}, Props: NodeProps{Value: false}},
		{ID: "action", Type: "button", Events: []string{"activate"}, Props: NodeProps{Text: "Add"}},
		{ID: "os", Type: "select", Events: []string{"change"}, Props: NodeProps{Options: []Option{{"one", "First"}}, Value: "one"}},
		{ID: "tabs", Type: "tabs", Events: []string{"select"}, Props: NodeProps{Items: []Option{{"main", "Main"}}, Selected: "main"}},
	}}
}

func TestNativeViewContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Node)
		code int
	}{
		{"supported", func(*Node) {}, 0},
		{"unknown control", func(n *Node) { n.Type = "future-control" }, CodeUnsupported},
		{"bad tone", func(n *Node) { n.Props.Tone = "javascript" }, CodeValidation},
		{"repeated id", func(n *Node) { n.Children[0].ID = n.ID }, CodeValidation},
		{"empty id", func(n *Node) { n.ID = " " }, CodeValidation},
		{"invalid toggle", func(n *Node) { n.Children[1].Props.Value = "true" }, CodeValidation},
		{"bad option", func(n *Node) { n.Children[3].Props.Value = "two" }, CodeValidation},
		{"tab event", func(n *Node) { n.Children[4].Events = []string{"openURL"} }, CodeValidation},
		{"inline script", func(n *Node) { n.Children[2].Events = []string{"openURL"} }, CodeValidation},
		{"leaf children", func(n *Node) { n.Type = "text" }, CodeValidation},
		{"negative layout", func(n *Node) { n.Props.Gap = -5 }, CodeValidation},
		{"deep", func(n *Node) {
			for i := range MaxViewDepth {
				n.Children = []Node{{Type: "row", ID: fmt.Sprint(i)}}
				n = &n.Children[0]
			}
		}, CodeLimit},
		{"many", func(n *Node) {
			n.Children = make([]Node, MaxViewNodes)
			for i := range n.Children {
				n.Children[i] = Node{ID: fmt.Sprint(i), Type: "text"}
			}
		}, CodeLimit},
		{"huge", func(n *Node) { n.Children[0].Props.Value = strings.Repeat("a", MaxViewBytes) }, CodeLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := sampleControls()
			tc.edit(root)
			err := ValidateView(ViewResult{ViewVersion: 1, Root: root})
			var rpc *RPCError
			if tc.code == 0 && err != nil || tc.code != 0 && (!errors.As(err, &rpc) || rpc.Code != tc.code) {
				t.Fatalf("want %d, got %v", tc.code, err)
			}
		})
	}
}

func TestNativeEventContract(t *testing.T) {
	root := sampleControls()
	for _, tc := range []struct {
		node, typ, body string
		readOnly, valid bool
	}{
		{"value", "change", `{"value":"abc"}`, false, true},
		{"value", "change", `{"value":"abc"}`, true, false},
		{"value", "change", `{"value":false}`, false, false},
		{"value", "change", `{"value":"x","exec":"anything"}`, false, false},
		{"enabled", "change", `{"value":false}`, false, true},
		{"enabled", "change", `{"value":null}`, false, false},
		{"os", "change", `{"value":"two"}`, false, false},
		{"os", "change", `{"value":"one"}`, false, true},
		{"tabs", "select", `{"id":"main"}`, true, true},
		{"action", "activate", "", false, true},
		{"action", "activate", "", true, false},
		{"missing", "change", `{"value":"abc"}`, false, false},
		{"value", "activate", "", false, false},
		{"", "undo", "", false, true},
		{"", "redo", "", true, false},
	} {
		err := ValidateEvent(root, EventRequest{NodeID: tc.node, Type: tc.typ, Payload: json.RawMessage(tc.body)}, tc.readOnly)
		if (err == nil) != tc.valid {
			t.Errorf("event %+v: %v", tc, err)
		}
	}
}

func TestValidateClosableTabs(t *testing.T) {
	validRoot := &Node{
		ID:   "root",
		Type: "column",
		Children: []Node{{
			ID:     "open_tabs",
			Type:   "tabs",
			Events: []string{"select", "tabs.close"},
			Props: NodeProps{
				Selected: "a",
				Closable: true,
				Items: []Option{
					{ID: "a", Title: "First"},
					{ID: "b", Title: "Second"},
				},
			},
		}},
	}
	if err := ValidateView(ViewResult{ViewVersion: 1, Root: validRoot}); err != nil {
		t.Fatalf("closable tabs view rejected: %v", err)
	}
	if err := ValidateEvent(validRoot, EventRequest{NodeID: "open_tabs", Type: "tabs.close", Payload: json.RawMessage(`{"id":"b"}`)}, false); err != nil {
		t.Fatalf("valid tabs.close rejected: %v", err)
	}
	if err := ValidateEvent(validRoot, EventRequest{NodeID: "open_tabs", Type: "tabs.close", Payload: json.RawMessage(`{"id":"b"}`)}, true); err == nil {
		t.Fatal("read-only mode allowed tabs.close")
	}
	nonClosable := &Node{
		ID:   "root",
		Type: "column",
		Children: []Node{{
			ID:     "open_tabs",
			Type:   "tabs",
			Events: []string{"select", "tabs.close"},
			Props: NodeProps{
				Selected: "a",
				Items:    []Option{{ID: "a", Title: "First"}},
			},
		}},
	}
	if err := ValidateEvent(nonClosable, EventRequest{NodeID: "open_tabs", Type: "tabs.close", Payload: json.RawMessage(`{"id":"a"}`)}, false); err == nil {
		t.Fatal("non-closable tabs allowed tabs.close")
	}
	badSelect := &Node{
		ID:   "root",
		Type: "column",
		Children: []Node{{
			ID:     "sel",
			Type:   "select",
			Events: []string{"change"},
			Props: NodeProps{
				Value:    "a",
				Closable: true,
				Options:  []Option{{ID: "a", Title: "A"}},
			},
		}},
	}
	if err := ValidateView(ViewResult{ViewVersion: 1, Root: badSelect}); err == nil {
		t.Fatal("select with Closable=true should be rejected")
	}
}
