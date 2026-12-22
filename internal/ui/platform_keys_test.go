package ui

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/keymap"
)

const platformKeysSource = "package x\n\nfunc A() {\n\tprintln(1)\n}\n\nfunc B() {\n\tprintln(2)\n}\n\nfunc C() {}\n"

var warmEditorDefaultBindingsOnce sync.Once

// ensureHostEditorDefaultBindings warms mygo/ui/editor's process-wide lazy
// defaultBindingList under the real host ui.Cmd before any test temporarily
// overrides ui.Cmd via simulateCmdKey, preventing test-order poisoning.
func ensureHostEditorDefaultBindings() {
	warmEditorDefaultBindingsOnce.Do(func() {
		st := &editor.State{Buffer: editor.NewBuffer("x")}
		tt := ui.NewTester(func(c *ui.Context) {
			editor.View(c.Key("warm-default-bindings"), st).Fill().AutoFocus()
		}, 120, 40)
		tt.Frame()
		tt.Key(0, ui.KeyEscape)
	})
}

// simulateCmdKey makes MyGo map ⌘ to cmd for the rest of the test: ui.Super as
// on macOS, ui.Ctrl as on Linux and Windows.
func simulateCmdKey(t *testing.T, cmd ui.Modifiers) {
	t.Helper()
	ensureHostEditorDefaultBindings()
	orig := ui.Cmd
	ui.Cmd = cmd
	t.Cleanup(func() { ui.Cmd = orig })
}

func simulatePCKeys(t *testing.T) { simulateCmdKey(t, ui.Ctrl) }

// newPresetTestApp opens a workspace with a.go and b.go (b.go active) under
// preset, resolving the preset for the current (simulated) platform.
func newPresetTestApp(t *testing.T, preset string) (*App, *ui.Tester, string, string) {
	t.Helper()
	ws := t.TempDir()
	aPath, bPath := filepath.Join(ws, "a.go"), filepath.Join(ws, "b.go")
	for _, p := range []string{aPath, bPath} {
		if err := os.WriteFile(p, []byte(platformKeysSource), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module x\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	t.Cleanup(app.closeAllTerminals)
	app.cfg.KeymapPreset = preset
	app.bindings = keymap.Resolve(preset, nil)
	app.openFileTab(aPath)
	app.openFileTab(bPath)
	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	tt.ClickAt(620, 260)
	tt.Frame()
	if tab := app.currentTab(); tab == nil || !tab.editor.Focused() {
		t.Fatalf("expected the active editor to have keyboard focus")
	}
	return app, tt, aPath, bPath
}

// TestPCVSCodeF3FindsNextInsteadOfBookmark: on Linux/Windows VS Code's Find
// Next is F3, which the hard-coded F3 bookmark toggle used to swallow.
func TestPCVSCodeF3FindsNextInsteadOfBookmark(t *testing.T) {
	simulatePCKeys(t)
	app, tt, _, _ := newPresetTestApp(t, "vscode")
	app.openFindBar(false)
	app.findQuery = "func"
	tt.Frame()
	before, idx := len(app.bookmarks), app.findMatchIdx
	tt.Key(0, ui.KeyF3)
	tt.Frame()
	if len(app.bookmarks) != before {
		t.Fatalf("F3 toggled a bookmark in the VS Code preset on Linux/Windows (bookmarks %d -> %d)", before, len(app.bookmarks))
	}
	if app.findMatchIdx != idx+1 {
		t.Fatalf("F3 should run Find Next (match %d -> %d)", idx, app.findMatchIdx)
	}
}

// TestBookmarkShortcutsFollowKeymap: bookmarks go through the keymap — F3 /
// ⌘F3 on macOS as before; F11 / Shift+F11 (JetBrains) or Ctrl+Alt+K (VS Code)
// on Linux/Windows.
func TestBookmarkShortcutsFollowKeymap(t *testing.T) {
	for _, plat := range []struct {
		name string
		cmd  ui.Modifiers
		want map[string]string
	}{
		{"macOS", ui.Super, map[string]string{"idea": "F3", "winc": "F3", "vscode": "F3"}},
		{"PC", ui.Ctrl, map[string]string{"idea": "F11", "winc": "F11", "vscode": "Ctrl+Alt+K"}},
	} {
		for _, preset := range []string{"idea", "winc", "vscode"} {
			t.Run(plat.name+"/"+preset, func(t *testing.T) {
				simulateCmdKey(t, plat.cmd)
				app, tt, _, _ := newPresetTestApp(t, preset)
				if got := app.shortcutHint(keymap.ActionToggleBookmark); got != plat.want[preset] {
					t.Fatalf("Toggle Bookmark hint = %q, want %q", got, plat.want[preset])
				}
				mods, key := testActionStroke(t, app, keymap.ActionToggleBookmark)
				tt.Key(mods, key)
				tt.Frame()
				if len(app.bookmarks) != 1 {
					t.Fatalf("%s should toggle a bookmark, have %d", keymap.FormatStroke(mods, key), len(app.bookmarks))
				}
				mods, key = testActionStroke(t, app, keymap.ActionShowBookmarks)
				tt.Key(mods, key)
				tt.Frame()
				if !app.bookmarksOpen {
					t.Fatalf("%s should open the Bookmarks picker", keymap.FormatStroke(mods, key))
				}
			})
		}
	}
}

// TestPCCtrlArrowsKeepWordNavigation: Ctrl+←/→ (and Ctrl+Shift+←/→) move and
// select by words on Linux/Windows, so no preset may switch tabs with them.
func TestPCCtrlArrowsKeepWordNavigation(t *testing.T) {
	simulatePCKeys(t)
	for _, preset := range []string{"idea", "winc", "vscode"} {
		t.Run(preset, func(t *testing.T) {
			app, tt, aPath, bPath := newPresetTestApp(t, preset)
			for _, k := range []struct {
				mods ui.Modifiers
				key  ui.Key
			}{{ui.Ctrl, ui.KeyLeft}, {ui.Ctrl, ui.KeyRight}, {ui.Ctrl | ui.Shift, ui.KeyLeft}, {ui.Ctrl | ui.Shift, ui.KeyRight}} {
				tt.Key(k.mods, k.key)
				tt.Frame()
				if app.activeAbs != bPath {
					t.Fatalf("%s switched the active tab to %s; it must stay a word move/selection", keymap.FormatStroke(k.mods, k.key), filepath.Base(app.activeAbs))
				}
			}
			mods, key := testActionStroke(t, app, keymap.ActionPrevTab)
			tt.Key(mods, key)
			tt.Frame()
			if app.activeAbs != aPath {
				t.Fatalf("Previous Tab (%s) should switch to a.go, active=%s", keymap.FormatStroke(mods, key), filepath.Base(app.activeAbs))
			}
		})
	}
}

// TestPCVSCodeCtrlMinusFolds: VS Code's macOS Back (⌃-) became Ctrl+- on
// Linux/Windows, the same combo as Fold (⌘-), so Fold never fired.
func TestPCVSCodeCtrlMinusFolds(t *testing.T) {
	simulatePCKeys(t)
	app, tt, _, bPath := newPresetTestApp(t, "vscode")
	tab := app.currentTab()
	tab.editor.GoTo(editor.Pos{Line: 2, Col: 0}) // func A() {
	tt.Frame()
	tt.Key(ui.Ctrl, ui.KeyMinus)
	tt.Frame()
	if app.activeAbs != bPath {
		t.Fatalf("Ctrl+- navigated back to %s instead of folding", filepath.Base(app.activeAbs))
	}
	if !slices.Contains(tab.editor.Folded(), 2) {
		t.Fatalf("Ctrl+- should fold func A (folded lines %v)", tab.editor.Folded())
	}
}

// TestPCEditorBindingsKeepPlatformEditingKeys: on Linux/Windows the editor
// bindings must leave Ctrl+←/→, Ctrl+Shift+←/→, Ctrl+Backspace, Ctrl+Delete
// and Ctrl+Y to MyGo's PC defaults, and keep multi-cursor Select Next /
// Select All Occurrences on two distinct keys.
func TestPCEditorBindingsKeepPlatformEditingKeys(t *testing.T) {
	simulatePCKeys(t)
	type combo struct {
		m ui.Modifiers
		k ui.Key
	}
	protected := []combo{
		{ui.Ctrl, ui.KeyLeft}, {ui.Ctrl, ui.KeyRight},
		{ui.Ctrl | ui.Shift, ui.KeyLeft}, {ui.Ctrl | ui.Shift, ui.KeyRight},
		{ui.Ctrl, ui.KeyBackspace}, {ui.Ctrl, ui.KeyDelete}, {ui.Ctrl, ui.KeyY},
	}
	for _, preset := range []string{"idea", "winc", "vscode"} {
		t.Run(preset, func(t *testing.T) {
			app, _, _, _ := newPresetTestApp(t, preset)
			app.editorBindingsSig = ""
			byCombo := map[combo]editor.Command{}
			for _, b := range app.editorBindings() {
				if b.ThenKey == 0 {
					byCombo[combo{b.Mods, b.Key}] = b.Command
				}
			}
			for _, k := range protected {
				if cmd, ok := byCombo[k]; ok {
					t.Errorf("editor bindings take %s (as %s) away from the platform editing default", keymap.FormatStroke(k.m, k.k), cmd)
				}
			}
			var next, all []combo
			for k, cmd := range byCombo {
				switch cmd {
				case editor.SelectNext:
					next = append(next, k)
				case editor.SelectAllMatches:
					all = append(all, k)
				}
			}
			if len(next) == 0 || len(all) == 0 {
				t.Fatalf("multi-cursor keys missing: SelectNext on %v, SelectAllMatches on %v", next, all)
			}
		})
	}
}

// TestPCMultiCursorOccurrenceKeys: on Linux/Windows ⌃G / ⌃⌘G both became
// Ctrl+G, which IDEA's Find Next took; Alt+J / Ctrl+Alt+Shift+J select the
// next / all occurrences instead.
func TestPCMultiCursorOccurrenceKeys(t *testing.T) {
	simulatePCKeys(t)
	app, tt, _, _ := newPresetTestApp(t, "idea")
	tab := app.currentTab()
	start := tab.doc.Buffer.Offset(editor.Pos{Line: 2, Col: 0})
	tab.editor.Select(start, start+len("func"))
	tt.Frame()
	tt.Key(ui.Alt, ui.KeyJ)
	tt.Frame()
	if n := len(tab.editor.Selections()); n != 2 {
		t.Fatalf("Alt+J should add the next \"func\" occurrence, have %d selections", n)
	}
	tt.Key(ui.Ctrl|ui.Alt|ui.Shift, ui.KeyJ)
	tt.Frame()
	if n := len(tab.editor.Selections()); n != 3 {
		t.Fatalf("Ctrl+Alt+Shift+J should select all 3 \"func\" occurrences, have %d selections", n)
	}
}

// TestPCShortcutHintsUsePlatformText: hints follow the active preset and are
// spelled Ctrl+/Alt+/Shift+ on Linux/Windows.
func TestPCShortcutHintsUsePlatformText(t *testing.T) {
	simulatePCKeys(t)
	cases := []struct {
		preset string
		id     keymap.ActionID
		want   string
	}{
		{"idea", keymap.ActionGitLog, "Ctrl+9"},
		{"idea", keymap.ActionViewBreakpoints, "Ctrl+Shift+F8"},
		{"winc", keymap.ActionToggleBottomPanel, "Ctrl+Shift+J"},
		{"vscode", keymap.ActionViewBreakpoints, "Ctrl+Shift+F9"},
		{"winc", keymap.ActionBack, "Ctrl+Alt+Left"},
	}
	for _, tc := range cases {
		app := &App{bindings: keymap.Resolve(tc.preset, nil)}
		if got := app.shortcutHint(tc.id); got != tc.want {
			t.Errorf("%s shortcutHint(%s) = %q, want %q", tc.preset, tc.id, got, tc.want)
		}
	}
}

// TestPCSettingsKeymapShowsPlatformStrokes verifies Settings -> Keymap shows
// Ctrl+/Alt+/Shift+ text on Linux/Windows instead of macOS ⌘ glyphs, and lets
// the filter match that platform text.
func TestPCSettingsKeymapShowsPlatformStrokes(t *testing.T) {
	simulatePCKeys(t)
	app, tt, _, _ := newPresetTestApp(t, "idea")
	app.openSettings("keymap")
	app.settingsFilter = "Ctrl+Shift+F"
	tt.Frame()
	if !tt.HasText("Ctrl+Shift+F") {
		t.Fatalf("expected Settings Keymap to render Ctrl+Shift+F on PC")
	}
	if tt.HasText("⇧⌘F") {
		t.Fatalf("Settings Keymap must not display macOS glyph ⇧⌘F on Linux/Windows")
	}
}
