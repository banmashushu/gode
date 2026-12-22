package godeplugin

import "testing"

func TestPluginActionEffectValidation(t *testing.T) {
	btnTree := &Node{
		ID:   "root",
		Type: "column",
		Children: []Node{
			{ID: "run", Type: "button", Props: NodeProps{Text: "Run"}, Events: []string{"activate"}},
			{ID: "lbl", Type: "text", Props: NodeProps{Text: "Label"}},
		},
	}
	ev := EventRequest{ViewID: "main", NodeID: "run", Type: "activate"}
	caps := []string{CapabilityAction}

	valid := []Effect{{
		ID:          "act1",
		Type:        "plugin.action",
		ActionID:    "run_task",
		Payload:     "YAAS-25083",
		DocumentURI: "gode-plugin://gode.atlassian/jira/YAAS-25083",
	}}
	if err := ValidateEffectsForTree(btnTree, ev, valid, caps); err != nil {
		t.Fatalf("expected valid plugin.action effect, got %v", err)
	}
	if err := ValidateEffectsForTree(btnTree, ev, valid, nil); err == nil {
		t.Fatal("expected unsupported capability error when action/1 is missing")
	}

	// Non-button activation must be rejected.
	if err := ValidateEffectsForTree(btnTree, EventRequest{ViewID: "main", NodeID: "lbl", Type: "activate"}, valid, caps); err == nil {
		t.Fatal("expected rejection for non-button node")
	}

	// Empty actionId or mixed fields must be rejected.
	invalidCases := []Effect{
		{ID: "a", Type: "plugin.action"},
		{ID: "a2", Type: "plugin.action", ActionID: "   "},
		{ID: "a3", Type: "plugin.action", ActionID: " run_task"},
		{ID: "b", Type: "plugin.action", ActionID: "bad\nid"},
		{ID: "b2", Type: "plugin.action", ActionID: "run_task", DocumentURI: "gode-plugin://bad\x00uri"},
		{ID: "b3", Type: "plugin.action", ActionID: "run_task", Payload: string([]byte{0xff, 0xfe})},
		{ID: "c", Type: "plugin.action", ActionID: "run_task", Key: "storage_key"},
		{ID: "d", Type: "plugin.action", ActionID: "run_task", RootID: "r1"},
	}
	for _, eff := range invalidCases {
		if err := eff.Validate(); err == nil {
			t.Errorf("expected validation error for %+v", eff)
		}
	}
}
