package keymap

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestParseIdeaXMLAndStrokeRoundTrip(t *testing.T) {
	xmlData := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<keymap version="1" name="macOS copy" parent="Mac OS X 10.5+">
  <action id="GotoDeclaration">
    <keyboard-shortcut first-keystroke="meta B" />
  </action>
  <action id="FindInPath">
    <keyboard-shortcut first-keystroke="shift meta F" />
  </action>
  <action id="Back">
    <keyboard-shortcut first-keystroke="meta OPEN_BRACKET" />
  </action>
  <action id="ReformatCode">
    <keyboard-shortcut first-keystroke="meta alt L" />
  </action>
  <action id="RecentFiles">
    <keyboard-shortcut first-keystroke="meta E" />
  </action>
  <action id="FindUsages">
    <keyboard-shortcut first-keystroke="alt F7" />
  </action>
  <action id="UnknownCustomAction">
    <keyboard-shortcut first-keystroke="meta K" />
  </action>
</keymap>`)

	res, err := ParseIdeaXML(xmlData, "macOS copy.xml")
	if err != nil {
		t.Fatalf("ParseIdeaXML failed: %v", err)
	}
	if res.KeymapName != "macOS copy" {
		t.Fatalf("KeymapName = %q, want macOS copy", res.KeymapName)
	}
	if res.MappedCount != 6 {
		t.Fatalf("MappedCount = %d, want 6 (overrides=%v)", res.MappedCount, res.Overrides)
	}
	want := map[string]string{
		string(ActionGotoDeclaration):  "⌘B",
		string(ActionFindInPath):       "⇧⌘F",
		string(ActionBack):             "⌘[",
		string(ActionReformatCode):     "⌥⌘L",
		string(ActionSearchEverywhere): "⌘E",
		string(ActionFindUsages):       "⌥F7",
	}
	for k, v := range want {
		if res.Overrides[k] != v {
			t.Errorf("override[%s] = %q, want %q", k, res.Overrides[k], v)
		}
	}

	mods, key, ok := ParseStroke("⇧⌘F")
	if !ok || mods != (ui.Shift|ui.Cmd) || key != ui.KeyF {
		t.Fatalf("ParseStroke(⇧⌘F) = (%v, %v, %v)", mods, key, ok)
	}
	mods, key, ok = ParseStroke("⌘[")
	if !ok || mods != ui.Cmd || key != ui.KeyBracketLeft {
		t.Fatalf("ParseStroke(⌘[) = (%v, %v, %v)", mods, key, ok)
	}
	mods, key, ok = ParseStroke("⌃`")
	if !ok || mods != ui.Ctrl || key != ui.KeyBackquote {
		t.Fatalf("ParseStroke(⌃`) = (%v, %v, %v)", mods, key, ok)
	}
}

func TestConflictDetection(t *testing.T) {
	resolved := Resolve("idea", map[string]string{
		string(ActionFind): "⌘B", // Conflicts with GotoDeclaration
	})
	conflicts := FindConflicts(resolved)
	if len(conflicts["⌘B"]) != 2 {
		t.Fatalf("expected 2 conflicting actions on ⌘B, got %v", conflicts)
	}
}

// TestFindConflictsComparesParsedCombos: strokes spelled differently but
// pressing the same keys conflict — modifier order always, and ⌃X vs ⌘X on
// Linux/Windows, where ⌘ is Ctrl (as overrides or IDEA XML imports of
// "control"/"meta" produce).
func TestFindConflictsComparesParsedCombos(t *testing.T) {
	bindings := []Binding{
		{ID: ActionRunProject, Stroke: "⌃R"},
		{ID: ActionReplace, Stroke: "⌘R"},
		{ID: ActionFindInPath, Stroke: "⌘⇧F"},
		{ID: ActionReplaceInPath, Stroke: "⇧⌘F"},
		{ID: ActionFind, Stroke: "⌘F"},
		{ID: ActionGotoLine, Stroke: ""},
		{ID: ActionGotoSymbol, Stroke: ""},
	}
	withCmd(ui.Ctrl, func() {
		c := FindConflicts(bindings)
		for _, s := range []string{"⌃R", "⌘R", "⌘⇧F", "⇧⌘F"} {
			if len(c[s]) != 2 {
				t.Errorf("Linux/Windows: conflicts[%q] = %v, want 2 actions", s, c[s])
			}
		}
		if _, ok := c["⌘F"]; ok || len(c) != 4 {
			t.Errorf("Linux/Windows: unexpected conflicts %v", c)
		}
		imported := Resolve("idea", map[string]string{string(ActionRunProject): "⌃F"})
		if got := FindConflicts(imported)["⌃F"]; !slices.Contains(got, ActionFind) {
			t.Errorf("Linux/Windows: imported Run ⌃F should conflict with Find ⌘F, got %v", got)
		}
	})
	withCmd(ui.Super, func() {
		c := FindConflicts(bindings)
		if len(c["⌘⇧F"]) != 2 || len(c["⇧⌘F"]) != 2 {
			t.Errorf("macOS: ⌘⇧F and ⇧⌘F should conflict, got %v", c)
		}
		if _, ok := c["⌃R"]; ok {
			t.Errorf("macOS: ⌃R and ⌘R are different keys, got %v", c)
		}
	})
}

func TestDisplayStrokePerPlatform(t *testing.T) {
	cases := []struct{ stroke, mac, pc string }{
		{"⇧⌘F8", "⇧⌘F8", "Ctrl+Shift+F8"},
		{"⌥⌘←", "⌥⌘←", "Ctrl+Alt+Left"},
		{"⌘⌫", "⌘⌫", "Ctrl+Backspace"},
		{"⌃⇧Del", "⌃⇧Del", "Ctrl+Shift+Delete"},
		{"⌃PgDn", "⌃PgDn", "Ctrl+PageDown"},
		{"⌃⌥⇧J", "⌃⌥⇧J", "Ctrl+Alt+Shift+J"},
		{"⌘9", "⌘9", "Ctrl+9"},
		{"F3", "F3", "F3"},
		{"bogus", "bogus", "bogus"},
	}
	for _, tc := range cases {
		if got := displayStroke(tc.stroke, false); got != tc.mac {
			t.Errorf("macOS displayStroke(%q) = %q, want %q", tc.stroke, got, tc.mac)
		}
		if got := displayStroke(tc.stroke, true); got != tc.pc {
			t.Errorf("Linux/Windows displayStroke(%q) = %q, want %q", tc.stroke, got, tc.pc)
		}
	}
	withCmd(ui.Ctrl, func() {
		if got := DisplayStroke("⌥⌘R"); got != "Ctrl+Alt+R" {
			t.Errorf("DisplayStroke(⌥⌘R) with ui.Cmd == Ctrl = %q", got)
		}
	})
}

func TestNavigationKeysRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		stroke string
		mods   ui.Modifiers
		key    ui.Key
		idea   string
	}{
		{"⌃PgUp", ui.Ctrl, ui.KeyPageUp, "control PAGE_UP"},
		{"⌃PgDn", ui.Ctrl, ui.KeyPageDown, "control PAGE_DOWN"},
		{"⇧Home", ui.Shift, ui.KeyHome, "shift HOME"},
		{"⌥End", ui.Alt, ui.KeyEnd, "alt END"},
	} {
		mods, key, ok := ParseStroke(tc.stroke)
		if !ok || mods != tc.mods || key != tc.key {
			t.Errorf("ParseStroke(%q) = (%v, %v, %v)", tc.stroke, mods, key, ok)
		}
		if got := FormatStroke(tc.mods, tc.key); got != tc.stroke {
			t.Errorf("FormatStroke = %q, want %q", got, tc.stroke)
		}
		if got := convertIdeaKeystroke(tc.idea); got != tc.stroke {
			t.Errorf("convertIdeaKeystroke(%q) = %q, want %q", tc.idea, got, tc.stroke)
		}
	}
}

// TestIdeaAliasesAreReachable: ParseIdeaXML matches Gode's own action IDs
// before aliases, so an alias keyed by one of them is dead code.
func TestIdeaAliasesAreReachable(t *testing.T) {
	for _, p := range Presets() {
		for _, b := range BaseBindings(p.ID) {
			if target, ok := ideaActionAliases[string(b.ID)]; ok {
				t.Errorf("alias %q -> %q is unreachable: %q is already a Gode action ID", b.ID, target, b.ID)
			}
		}
	}
	res, err := ParseIdeaXML([]byte(`<keymap name="x">
  <action id="ToggleLineBreakpoint"><keyboard-shortcut first-keystroke="meta F8"/></action>
  <action id="ViewBreakpoints"><keyboard-shortcut first-keystroke="shift meta F8"/></action>
  <action id="Vcs.Push"><keyboard-shortcut first-keystroke="shift meta K"/></action>
  <action id="ToggleBookmark"><keyboard-shortcut first-keystroke="F11"/></action>
  <action id="ShowBookmarks"><keyboard-shortcut first-keystroke="shift F11"/></action>
  <action id="CallHierarchy"><keyboard-shortcut first-keystroke="control alt H"/></action>
  <action id="TypeHierarchy"><keyboard-shortcut first-keystroke="control H"/></action>
  <action id="Generate"><keyboard-shortcut first-keystroke="meta N"/></action>
</keymap>`), "x.xml")
	if err != nil {
		t.Fatal(err)
	}
	want := map[ActionID]string{
		ActionToggleBreakpoint: "⌘F8",
		ActionViewBreakpoints:  "⇧⌘F8",
		ActionVcsPush:          "⇧⌘K",
		ActionToggleBookmark:   "F11",
		ActionShowBookmarks:    "⇧F11",
		ActionCallHierarchy:    "⌃⌥H",
		ActionTypeHierarchy:    "⌃H",
		ActionGenerate:         "⌘N",
	}
	for id, stroke := range want {
		if got := res.Overrides[string(id)]; got != stroke {
			t.Errorf("import %s = %q, want %q", id, got, stroke)
		}
	}
}

// TestPCOverridesUsePlatformKeys pins the Linux/Windows replacements of macOS
// strokes that would take platform editing keys or collide there.
func TestPCOverridesUsePlatformKeys(t *testing.T) {
	want := map[string]map[ActionID]string{
		"idea": {
			ActionPrevTab: "⌥←", ActionNextTab: "⌥→", ActionQuickDefinition: "⌃⇧I",
			ActionDeleteLine: "⌃⇧Del", ActionToggleBookmark: "F11", ActionShowBookmarks: "⇧F11",
		},
		"winc": {
			ActionPrevTab: "⌥←", ActionNextTab: "⌥→", ActionToggleBookmark: "F11", ActionShowBookmarks: "⇧F11",
		},
		"vscode": {
			ActionFindNext: "F3", ActionBack: "⌥←", ActionForward: "⌥→",
			ActionPrevTab: "⌃PgUp", ActionNextTab: "⌃PgDn",
			ActionExtendSelection: "⌥⇧→", ActionShrinkSelection: "⌥⇧←",
			ActionToggleBookmark: "⌃⌥K", ActionShowBookmarks: "⌘F3",
		},
	}
	for preset, strokes := range want {
		pc := map[ActionID]string{}
		for _, b := range baseBindingsForPlatform(preset, true) {
			pc[b.ID] = b.Stroke
		}
		for id, stroke := range strokes {
			if pc[id] != stroke {
				t.Errorf("%s on Linux/Windows: %s = %q, want %q", preset, id, pc[id], stroke)
			}
		}
	}
	// macOS keeps the authentic macOS strokes.
	mac := map[ActionID]string{}
	for _, b := range baseBindingsForPlatform("idea", false) {
		mac[b.ID] = b.Stroke
	}
	for id, stroke := range map[ActionID]string{
		ActionPrevTab: "⌃←", ActionQuickDefinition: "⌘Y", ActionDeleteLine: "⌘⌫",
		ActionToggleBookmark: "F3", ActionShowBookmarks: "⌘F3",
	} {
		if mac[id] != stroke {
			t.Errorf("idea on macOS: %s = %q, want %q", id, mac[id], stroke)
		}
	}
}

func TestPresetsDifferentiatedAndConflictFree(t *testing.T) {
	byPreset := map[string]map[ActionID]string{}
	for _, p := range Presets() {
		bindings := BaseBindings(p.ID)
		if conflicts := FindConflicts(bindings); len(conflicts) > 0 {
			t.Errorf("preset %q has built-in conflicts: %v", p.ID, conflicts)
		}
		m := make(map[ActionID]string, len(bindings))
		for _, b := range bindings {
			if _, _, ok := ParseStroke(b.Stroke); !ok {
				t.Errorf("preset %q action %q has unparseable stroke %q", p.ID, b.ID, b.Stroke)
			}
			m[b.ID] = b.Stroke
		}
		byPreset[p.ID] = m
	}

	// Verify VS Code preset uses authentic VS Code shortcuts.
	vs := byPreset["vscode"]
	wantVS := map[ActionID]string{
		ActionSearchEverywhere: "⌘P",
		ActionCommandPalette:   "⇧⌘P",
		ActionToggleSidebar:    "⌘B",
		ActionToggleTerminal:   "⌃`",
		ActionGotoDeclaration:  "F12",
		ActionFindUsages:       "⇧F12",
		ActionRenameElement:    "F2",
		ActionFindInPath:       "⇧⌘F",
		ActionCheckinProject:   "⇧⌘G",
	}
	for id, want := range wantVS {
		if vs[id] != want {
			t.Errorf("vscode[%s] = %q, want %q", id, vs[id], want)
		}
	}

	// Verify VS Code and Winc are genuinely differentiated across multiple actions.
	winc := byPreset["winc"]
	diffs := 0
	for id, vsStroke := range vs {
		if winc[id] != vsStroke {
			diffs++
		}
	}
	if diffs < 10 {
		t.Fatalf("expected vscode and winc presets to differ significantly, only %d differences", diffs)
	}

	// Verify IDEA retains GoLand defaults.
	idea := byPreset["idea"]
	if idea[ActionGotoDeclaration] != "⌘B" || idea[ActionToggleSidebar] != "⌘1" || idea[ActionRenameElement] != "⇧F6" ||
		idea[ActionCallHierarchy] != "⌃⌥H" || idea[ActionTypeHierarchy] != "⌃H" || idea[ActionGenerate] != "⌘N" {
		t.Fatalf("idea preset lost GoLand defaults: %+v", idea)
	}
	if winc[ActionCallHierarchy] != "⌃⌥H" || winc[ActionTypeHierarchy] != "⌃H" || winc[ActionGenerate] != "⌘N" {
		t.Fatalf("winc preset unexpected hierarchy/generate strokes: call=%q type=%q generate=%q",
			winc[ActionCallHierarchy], winc[ActionTypeHierarchy], winc[ActionGenerate])
	}
	if vs[ActionCallHierarchy] != "⇧⌥H" || vs[ActionTypeHierarchy] != "⌃⌥H" || vs[ActionGenerate] != "⌃⌥N" {
		t.Fatalf("vscode preset unexpected hierarchy/generate strokes: call=%q type=%q generate=%q",
			vs[ActionCallHierarchy], vs[ActionTypeHierarchy], vs[ActionGenerate])
	}

	// Verify parsed (Modifiers, Key) tuples are 100% collision-free on BOTH
	// macOS (ui.Cmd == ui.Super) and Linux/Windows (ui.Cmd == ui.Ctrl).
	type parsedKey struct {
		mods ui.Modifiers
		key  ui.Key
	}
	parseWithCmd := func(stroke string, cmdMod ui.Modifiers) (parsedKey, bool) {
		origCmd := ui.Cmd
		ui.Cmd = cmdMod
		defer func() { ui.Cmd = origCmd }()
		m, k, ok := ParseStroke(stroke)
		return parsedKey{mods: m, key: k}, ok
	}
	for _, tc := range []struct {
		name      string
		ctrlIsCmd bool
		cmdMod    ui.Modifiers
	}{
		{"macOS", false, ui.Super},
		{"Linux/Windows", true, ui.Ctrl},
	} {
		for _, p := range Presets() {
			bindings := baseBindingsForPlatform(p.ID, tc.ctrlIsCmd)
			seen := map[parsedKey]ActionID{}
			for _, b := range bindings {
				pk, ok := parseWithCmd(b.Stroke, tc.cmdMod)
				if !ok {
					t.Errorf("[%s] preset %q action %q has unparseable stroke %q", tc.name, p.ID, b.ID, b.Stroke)
					continue
				}
				if prev, dup := seen[pk]; dup {
					t.Errorf("[%s] preset %q collision on %+v (%q): %s vs %s", tc.name, p.ID, pk, b.Stroke, prev, b.ID)
				}
				seen[pk] = b.ID
			}
		}
	}
}

func TestDiscoverJetBrainsKeymapsCrossPlatform(t *testing.T) {
	home := t.TempDir()
	appData := filepath.Join(t.TempDir(), "Roaming")
	xdg := filepath.Join(t.TempDir(), "xdg")

	paths := []string{
		filepath.Join(home, "Library", "Application Support", "JetBrains", "GoLand2025.1", "keymaps", "mac.xml"),
		filepath.Join(home, ".config", "JetBrains", "IntelliJIdea2024.3", "keymaps", "linux.xml"),
		filepath.Join(appData, "JetBrains", "GoLand2025.2", "keymaps", "win.xml"),
		filepath.Join(xdg, "JetBrains", "GoLand2024.2", "keymaps", "xdg.xml"),
	}
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("<keymap name=\"test\"/>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	found := discoverJetBrainsKeymapsIn(home, appData, xdg)
	for _, want := range paths {
		if !slices.Contains(found, filepath.Clean(want)) {
			t.Errorf("expected discovered keymaps to include %q, got %v", want, found)
		}
	}
}

func TestParseAndDisplayTextStrokes(t *testing.T) {
	cases := []struct {
		in       string
		cmd      ui.Modifiers
		wantMods ui.Modifiers
		wantKey  ui.Key
	}{
		{"Ctrl+Shift+F", ui.Ctrl, ui.Ctrl | ui.Shift, ui.KeyF},
		{"ctrl+alt+k", ui.Ctrl, ui.Ctrl | ui.Alt, ui.KeyK},
		{"Cmd+B", ui.Super, ui.Super, ui.KeyB},
		{"Cmd+B", ui.Ctrl, ui.Ctrl, ui.KeyB},
		{"Ctrl++", ui.Ctrl, ui.Ctrl, ui.KeyEqual},
		{"⌘↵", ui.Ctrl, ui.Ctrl, ui.KeyEnter},
	}
	for _, tc := range cases {
		m, k, ok := parseStroke(tc.in, tc.cmd)
		if !ok || m != tc.wantMods || k != tc.wantKey {
			t.Errorf("parseStroke(%q, %v) = (%v, %v, %v), want (%v, %v, true)",
				tc.in, tc.cmd, m, k, ok, tc.wantMods, tc.wantKey)
		}
	}
	if _, _, ok := parseStroke("Ctrl+", ui.Ctrl); ok {
		t.Fatalf("expected trailing modifier without key to fail parsing")
	}
	if got := displayStroke("⌘↵", true); got != "Ctrl+Enter" {
		t.Errorf("displayStroke(⌘↵, PC) = %q, want %q", got, "Ctrl+Enter")
	}
	if got := displayStroke("⌘↵", false); got != "⌘↵" {
		t.Errorf("displayStroke(⌘↵, macOS) = %q, want %q", got, "⌘↵")
	}
	if got := displayStroke("Ctrl+Shift+F8", true); got != "Ctrl+Shift+F8" {
		t.Errorf("displayStroke(Ctrl+Shift+F8, PC) = %q, want %q", got, "Ctrl+Shift+F8")
	}
}

func TestMultiAgentActionsPresentAndConflictFree(t *testing.T) {
	preserved := map[string]map[ActionID]string{
		"idea":   {ActionToggleSidebar: "⌘1", ActionToggleAI: "⌘I", ActionSendSelectionToAI: "⇧⌘L"},
		"vscode": {ActionToggleSidebar: "⌘B", ActionToggleAI: "⌘I", ActionSendSelectionToAI: "⇧⌘L"},
		"winc":   {ActionToggleSidebar: "⌥⌘S", ActionToggleAI: "⌘I", ActionSendSelectionToAI: "⇧⌘L"},
	}

	for _, plat := range []struct {
		name      string
		ctrlIsCmd bool
		cmd       ui.Modifiers
	}{
		{"macOS", false, ui.Super},
		{"Linux/Windows", true, ui.Ctrl},
	} {
		withCmd(plat.cmd, func() {
			for _, p := range Presets() {
				bindings := baseBindingsForPlatform(p.ID, plat.ctrlIsCmd)
				if conflicts := FindConflicts(bindings); len(conflicts) > 0 {
					t.Errorf("[%s] preset %q has conflicts: %v", plat.name, p.ID, conflicts)
				}
				byID := make(map[ActionID]string, len(bindings))
				for _, b := range bindings {
					byID[b.ID] = b.Stroke
				}
				for _, id := range []ActionID{ActionToggleAgents, ActionDelegateAgent} {
					stroke, ok := byID[id]
					if !ok || stroke == "" {
						t.Errorf("[%s] preset %q missing binding for %s", plat.name, p.ID, id)
						continue
					}
					if _, _, parsed := ParseStroke(stroke); !parsed {
						t.Errorf("[%s] preset %q action %s has unparseable stroke %q", plat.name, p.ID, id, stroke)
					}
				}
				for id, wantStroke := range preserved[p.ID] {
					if got := byID[id]; got != wantStroke {
						t.Errorf("[%s] preset %q action %s = %q, want preserved %q", plat.name, p.ID, id, got, wantStroke)
					}
				}
			}
		})
	}
}
