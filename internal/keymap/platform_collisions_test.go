package keymap

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

// simulatedPlatforms are the desktops Gode ships on. MyGo maps ⌘ (ui.Cmd) to
// Super on macOS and to Ctrl on Linux and Windows, where every ⌘/⌃ pair of a
// macOS keymap collapses into one Ctrl combo.
var simulatedPlatforms = []struct {
	name      string
	cmd       ui.Modifiers
	ctrlIsCmd bool
}{
	{"darwin", ui.Super, false},
	{"linux", ui.Ctrl, true},
	{"windows", ui.Ctrl, true},
}

// withCmd runs fn with ui.Cmd set to cmd, as on the simulated platform.
func withCmd(cmd ui.Modifiers, fn func()) {
	orig := ui.Cmd
	ui.Cmd = cmd
	defer func() { ui.Cmd = orig }()
	fn()
}

type combo struct {
	mods ui.Modifiers
	key  ui.Key
}

func (k combo) String() string {
	var parts []string
	for _, m := range []struct {
		bit  ui.Modifiers
		name string
	}{{ui.Ctrl, "Ctrl"}, {ui.Alt, "Alt"}, {ui.Shift, "Shift"}, {ui.Super, "Super"}} {
		if k.mods&m.bit != 0 {
			parts = append(parts, m.name)
		}
	}
	return strings.Join(append(parts, keyToString(k.key)), "+")
}

func edIntent(cmd editor.Command) string { return "editor:" + cmd.String() }

// fixedShortcut mirrors a hard-coded (non-keymap) shortcut of
// internal/ui/app.go handleShortcuts or internal/ui/editor_view.go
// editorBindings. intent names what it does — the ActionID it aliases, or an
// "app:"/"editor:" tag — so the same intent twice on one combo is no conflict.
// TestFixedShortcutTableMatchesSource keeps this table in sync with the code.
type fixedShortcut struct {
	stroke   string
	intent   string
	ideaOnly bool
	macOnly  bool
}

var fixedAppShortcuts = []fixedShortcut{
	{"⌘P", string(ActionSearchEverywhere), false, false},
	{"⌘O", "app:OpenFolder", false, false},
	{"⇧⌘N", "app:OpenFolderInNewWindow", false, false},
	{"⇧⌘P", string(ActionCommandPalette), false, false},
	{"⇧⌘A", string(ActionCommandPalette), false, false},
	{"⌘E", "app:RecentFiles", false, false},
	{"⇧⌘E", "app:RecentFiles", false, false},
	{"⌥Space", string(ActionQuickDefinition), false, false},
	{"⌘2", string(ActionShowBookmarks), true, false},
	{"⌘[", string(ActionBack), true, false},
	{"⌘]", string(ActionForward), true, false},
	{"⌥⌘F", string(ActionReplace), false, false},
	{"⇧⌘R", string(ActionReplaceInPath), false, false},
	{"⌘Z", edIntent(editor.Undo), false, false}, // Diff view undo
	{"⇧⌘Z", edIntent(editor.Redo), false, false},
	{"⇧⌘[", "app:MoveTabLeft", false, false},
	{"⇧⌘]", "app:MoveTabRight", false, false},
	{"⌘\\", "app:SplitEditor", false, false},
	{"⌘W", "app:CloseTab", false, false},
	{"⌘S", "app:Save", false, false},
	{"⇧⌘S", "app:SaveAll", false, false},
	{"⌥⇧⌘T", "app:ReopenClosedTab", false, false},
	{"⌥⌘F7", string(ActionFindUsages), false, false},
	{"⌃⌘H", string(ActionTypeHierarchy), false, true},
	{"⌘-", "app:Fold", false, false},
	{"⌘=", "app:Unfold", false, false},
	{"⌥⌘↑", edIntent(editor.AddCursorAbove), false, false},
	{"⌥⌘↓", edIntent(editor.AddCursorBelow), false, false},
	{"Esc", "app:DismissPopup", false, false},
}

// protectedEditingCommands are the platform-standard editing keys of Linux and
// Windows (MyGo's PC editor defaults) that no preset or hard-coded shortcut may
// take: Ctrl+←/→ word moves, Ctrl+Shift+←/→ word selection, Ctrl+Backspace /
// Ctrl+Delete word deletion, Ctrl+Z / Ctrl+Y / Ctrl+Shift+Z undo and redo, and
// the clipboard keys.
var protectedEditingCommands = []editor.Command{
	editor.MoveWordLeft, editor.MoveWordRight,
	editor.SelectWordLeft, editor.SelectWordRight,
	editor.DeleteWordLeft, editor.DeleteWordRight,
	editor.Undo, editor.Redo,
	editor.Cut, editor.Copy, editor.Paste, editor.SelectAll,
}

// defaultEditorKeys returns MyGo's default single-key bindings of cmds on the
// current (simulated) platform.
func defaultEditorKeys(cmds ...editor.Command) map[combo]editor.Command {
	want := map[editor.Command]bool{}
	for _, c := range cmds {
		want[c] = true
	}
	out := map[combo]editor.Command{}
	for _, b := range editor.DefaultBindings() {
		if b.ThenKey == 0 && want[b.Command] {
			out[combo{b.Mods, b.Key}] = b.Command
		}
	}
	return out
}

type shortcutClaim struct {
	intent string
	source string
}

// shortcutClaims lists who claims each combo for preset on the current
// (simulated) platform: preset bindings, hard-coded app shortcuts and, where
// ctrlIsCmd, the protected platform editing keys.
func shortcutClaims(t *testing.T, preset string, ctrlIsCmd bool) (map[combo][]shortcutClaim, []combo) {
	t.Helper()
	claims := map[combo][]shortcutClaim{}
	var order []combo
	add := func(stroke, intent, source string) {
		mods, key, ok := ParseStroke(stroke)
		if !ok {
			t.Errorf("%s: unparseable stroke %q", source, stroke)
			return
		}
		k := combo{mods, key}
		if _, seen := claims[k]; !seen {
			order = append(order, k)
		}
		claims[k] = append(claims[k], shortcutClaim{intent, source})
	}
	for _, b := range baseBindingsForPlatform(preset, ctrlIsCmd) {
		add(b.Stroke, string(b.ID), fmt.Sprintf("preset %s[%s]", b.ID, b.Stroke))
	}
	for _, f := range fixedAppShortcuts {
		if f.ideaOnly && preset != "idea" {
			continue
		}
		if f.macOnly && ctrlIsCmd {
			continue
		}
		add(f.stroke, f.intent, fmt.Sprintf("hard-coded %s[%s]", f.intent, f.stroke))
	}
	if ctrlIsCmd {
		for k, cmd := range defaultEditorKeys(protectedEditingCommands...) {
			if _, seen := claims[k]; !seen {
				order = append(order, k)
			}
			claims[k] = append(claims[k], shortcutClaim{edIntent(cmd), "platform editing key " + cmd.String()})
		}
	}
	return claims, order
}

// TestShortcutCollisionsAcrossPlatforms enumerates every preset binding, the
// hard-coded shortcuts of app.go / editor_view.go and the platform-standard
// editing keys on macOS, Linux and Windows, and fails on any combo claimed by
// two different actions.
func TestShortcutCollisionsAcrossPlatforms(t *testing.T) {
	for _, plat := range simulatedPlatforms {
		withCmd(plat.cmd, func() {
			if plat.ctrlIsCmd {
				protected := defaultEditorKeys(protectedEditingCommands...)
				for _, k := range []combo{
					{ui.Ctrl, ui.KeyLeft}, {ui.Ctrl, ui.KeyRight},
					{ui.Ctrl | ui.Shift, ui.KeyLeft}, {ui.Ctrl | ui.Shift, ui.KeyRight},
					{ui.Ctrl, ui.KeyBackspace}, {ui.Ctrl, ui.KeyY},
				} {
					if _, ok := protected[k]; !ok {
						t.Fatalf("[%s] MyGo's PC editor defaults no longer bind %s; update protectedEditingCommands", plat.name, k)
					}
				}
			}
			for _, p := range Presets() {
				claims, order := shortcutClaims(t, p.ID, plat.ctrlIsCmd)
				var lines []string
				for _, k := range order {
					intents := map[string]bool{}
					var sources []string
					for _, c := range claims[k] {
						intents[c.intent] = true
						sources = append(sources, c.source)
					}
					if len(intents) > 1 {
						lines = append(lines, fmt.Sprintf("  %s: %s", k, strings.Join(sources, " vs ")))
					}
				}
				if len(lines) > 0 {
					sort.Strings(lines)
					t.Errorf("[%s/%s] %d shortcut collisions:\n%s", plat.name, p.ID, len(lines), strings.Join(lines, "\n"))
				}
			}
		})
	}
}

// TestOccurrenceSelectionReachable checks that multi-cursor Select Next and
// Select All Occurrences stay usable in every preset on every platform: the
// keys editor_view.go adds after the keymap's (OccurrenceSelectionStrokes)
// must not collapse into one combo, and each command
// must keep at least one key (its extra or MyGo's default) that no preset
// binding or hard-coded shortcut takes first.
func TestOccurrenceSelectionReachable(t *testing.T) {
	for _, plat := range simulatedPlatforms {
		withCmd(plat.cmd, func() {
			nextStroke, allStroke := occurrenceSelectionStrokes(plat.ctrlIsCmd)
			nm, nk, ok1 := ParseStroke(nextStroke)
			am, ak, ok2 := ParseStroke(allStroke)
			if !ok1 || !ok2 {
				t.Fatalf("[%s] unparseable occurrence strokes %q / %q", plat.name, nextStroke, allStroke)
			}
			next, all := combo{nm, nk}, combo{am, ak}
			if next == all {
				t.Errorf("[%s] Select Next %q and Select All Occurrences %q collapse into %s", plat.name, nextStroke, allStroke, next)
			}
			defaults := defaultEditorKeys(editor.SelectNext, editor.SelectAllMatches)
			for _, p := range Presets() {
				claims, _ := shortcutClaims(t, p.ID, plat.ctrlIsCmd)
				for _, tc := range []struct {
					cmd   editor.Command
					extra combo
				}{{editor.SelectNext, next}, {editor.SelectAllMatches, all}} {
					candidates := []combo{tc.extra}
					for k, c := range defaults {
						if c == tc.cmd {
							candidates = append(candidates, k)
						}
					}
					reachable := false
					var taken []string
					for _, k := range candidates {
						if len(claims[k]) == 0 {
							reachable = true
							break
						}
						taken = append(taken, fmt.Sprintf("%s (%s)", k, claims[k][0].source))
					}
					if !reachable {
						t.Errorf("[%s/%s] %s has no free key: %s", plat.name, p.ID, tc.cmd, strings.Join(taken, ", "))
					}
				}
			}
		})
	}
}

var (
	reShortcutCall = regexp.MustCompile(`c\.Shortcut\(([^,()]+),\s*ui\.(Key\w+)\)`)
	reEditorAdd    = regexp.MustCompile(`add\(([^,()]+),\s*ui\.(Key\w+),\s*editor\.(\w+)\)`)
)

// funcBody returns the source of the function starting with header in path.
func funcBody(t *testing.T, path, header string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	src := string(data)
	start := strings.Index(src, header)
	if start < 0 {
		t.Fatalf("%s: %q not found", path, header)
	}
	body := src[start:]
	if end := strings.Index(body[len(header):], "\nfunc "); end >= 0 {
		body = body[:len(header)+end]
	}
	return body
}

// sourceCombo converts a Go expression pair as `ui.Cmd|ui.Shift`, `KeyF3`
// into a combo.
func sourceCombo(t *testing.T, modsExpr, keyName string) combo {
	t.Helper()
	var mods ui.Modifiers
	for _, tok := range strings.Split(modsExpr, "|") {
		switch strings.TrimSpace(tok) {
		case "0":
		case "ui.Cmd":
			mods |= ui.Cmd
		case "ui.Ctrl":
			mods |= ui.Ctrl
		case "ui.Alt":
			mods |= ui.Alt
		case "ui.Shift":
			mods |= ui.Shift
		case "ui.Super":
			mods |= ui.Super
		default:
			t.Fatalf("unknown modifier expression %q", modsExpr)
		}
	}
	name := strings.TrimPrefix(keyName, "Key")
	special := map[string]ui.Key{
		"BracketLeft": ui.KeyBracketLeft, "BracketRight": ui.KeyBracketRight,
		"Backslash": ui.KeyBackslash, "Equal": ui.KeyEqual,
	}
	key, ok := special[name]
	if !ok {
		key = stringToKey(name)
	}
	if key == ui.KeyUnknown {
		t.Fatalf("unknown key %q", keyName)
	}
	return combo{mods, key}
}

// TestFixedShortcutTableMatchesSource fails when app.go handleShortcuts or
// editor_view.go editorBindings hard-code a shortcut that fixedAppShortcuts
// does not list, so the collision tests above cannot silently miss one.
func TestFixedShortcutTableMatchesSource(t *testing.T) {
	withCmd(ui.Super, func() {
		listed := map[combo]bool{}
		for _, f := range fixedAppShortcuts {
			mods, key, ok := ParseStroke(f.stroke)
			if !ok {
				t.Fatalf("unparseable fixed stroke %q", f.stroke)
			}
			listed[combo{mods, key}] = true
		}
		app := funcBody(t, "../ui/app.go", "func (a *App) handleShortcuts(")
		for _, m := range reShortcutCall.FindAllStringSubmatch(app, -1) {
			if k := sourceCombo(t, m[1], m[2]); !listed[k] {
				t.Errorf("app.go handleShortcuts hard-codes %s (%s) but fixedAppShortcuts does not list it", k, m[0])
			}
		}
		ed := funcBody(t, "../ui/editor_view.go", "func (a *App) editorBindings(")
		for _, m := range reEditorAdd.FindAllStringSubmatch(ed, -1) {
			k := sourceCombo(t, m[1], m[2])
			if m[3] != "NoCommand" {
				t.Errorf("editor_view.go binds %s to editor.%s directly (%s); route it through the keymap or the occurrence strokes", k, m[3], m[0])
				continue
			}
			if !listed[k] {
				t.Errorf("editor_view.go reserves %s (%s) but fixedAppShortcuts does not list it", k, m[0])
			}
		}
	})
}
