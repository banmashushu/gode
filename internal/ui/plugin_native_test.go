package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

type nativeTestForm struct {
	tt                      *ui.Tester
	view                    nativeSurfaceView
	root                    godeplugin.Node
	events                  []string
	busy, readOnly, focused bool
}

func nativeTestInput(id, label, text string) godeplugin.Node {
	return godeplugin.Node{ID: id, Type: "input", Props: godeplugin.NodeProps{Label: label, Value: text}, Events: []string{"change"}}
}

func newNativeTestForm(children ...godeplugin.Node) *nativeTestForm {
	f := &nativeTestForm{root: godeplugin.Node{ID: "root", Type: "column", Props: godeplugin.NodeProps{Gap: 8}, Children: children}}
	f.tt = ui.NewTester(func(c *ui.Context) {
		p := theme.Resolve(theme.System, c.Theme().Dark)
		c.SetTheme(p.BuildUITheme())
		ui.Column(c).Fill().Children(func() {
			f.view.Render(c, p, &f.root, f.readOnly, f.busy, f.emit)
		})
		f.focused = f.view.Focused(c)
	}, 420, 320)
	f.tt.Frame()
	return f
}

func (f *nativeTestForm) emit(id, typ string, payload json.RawMessage) {
	f.events = append(f.events, id+" "+typ+" "+string(payload))
}

func (f *nativeTestForm) check(t *testing.T, events ...string) {
	t.Helper()
	if !slices.Equal(f.events, events) {
		t.Fatalf("events %q, want %q", f.events, events)
	}
}

func TestNativeSurfaceCompositionReorderAndRejection(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("one", "标题", "old"), nativeTestInput("two", "名称", ""))
	f.view.Focus("one")
	f.tt.Frame()
	if !f.focused || !f.tt.Focused("标题") {
		t.Fatalf("expected focus on first control, got %v", f.tt.Texts())
	}
	f.tt.Command("selectAll")
	f.tt.Compose("bei", 3)
	slices.Reverse(f.root.Children)
	f.tt.Frame()
	f.tt.Key(0, ui.KeyEnter)
	if _, err := f.view.Flush(f.emit); err == nil {
		t.Fatal("save allowed incomplete IME input")
	}
	f.check(t)
	f.tt.Type("北京")
	if !f.view.Dirty() {
		t.Fatal("unsubmitted input was not marked dirty")
	}
	f.check(t)
	f.tt.Key(0, ui.KeyEnter)
	const edit = "one change {\"value\":\"北京\"}"
	f.check(t, edit)
	if pending, err := f.view.Flush(f.emit); !pending || err != nil {
		t.Fatalf("save did not wait for the edit: %v %v", pending, err)
	}
	f.view.Resolve("one", errors.New("Unsupported city"))
	f.tt.Frame()
	if !f.view.Dirty() || !f.tt.HasText("Unsupported city") {
		t.Fatal("the validation error and draft must remain visible")
	}
	f.tt.Key(0, ui.KeyTab)
	f.tt.Frame()
	f.check(t, edit)
	f.view.Focus("one")
	f.tt.Frame()
	f.tt.Key(0, ui.KeyEnd)
	f.tt.Type("市")
	f.tt.Key(0, ui.KeyTab)
	f.check(t, edit, "one change {\"value\":\"北京市\"}")
	f.view.Resolve("one", nil)
	f.root.Children[1].Props.Value = "北京市"
	f.tt.Frame()
	if f.view.Dirty() || f.tt.HasText("Unsupported city") {
		t.Fatal("accepted draft or stale inline error survived the next view")
	}
}

func TestNativeSurfaceFlushProtectsNewerDraft(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("path", "路径", ""))
	f.view.Focus("")
	f.tt.Frame()
	f.tt.Type("draft")
	if pending, err := f.view.Flush(f.emit); !pending || err != nil {
		t.Fatalf("save did not submit dirty input: %v %v", pending, err)
	}
	const first = "path change {\"value\":\"draft\"}"
	f.check(t, first)
	f.busy = true
	f.tt.Frame()
	f.tt.Type(" two")
	f.tt.Key(0, ui.KeyEnter)
	f.view.Resolve("other", nil)
	f.tt.Frame()
	f.check(t, first)
	f.busy = false
	f.view.Resolve("path", nil)
	f.root.Children[0].Props.Value = "DRAFT"
	f.view.Sync(&f.root, false)
	f.tt.Frame()
	f.check(t, first, "path change {\"value\":\"draft two\"}")
	f.view.Resolve("path", nil)
	f.root.Children[0].Props.Value = "new value"
	f.tt.Frame()
	if pending, err := f.view.Flush(f.emit); err != nil || pending || f.view.Dirty() {
		t.Fatalf("save repeated a completed edit: pending=%v, err=%v", pending, err)
	}
	f.tt.Command("selectAll")
	f.tt.Command("copy")
	if value := f.tt.Clipboard(); value != "new value" {
		t.Fatalf("plugin-normalized value did not reach the field, got %q", value)
	}
}

func TestNativeSurfaceNeverReplaysRemovedOrReadOnlyDraft(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("name", "名称", "initial"))
	f.view.Focus("name")
	f.tt.Frame()
	f.tt.Type("!")
	f.root.Children = nil
	f.tt.Frame()
	if pending, err := f.view.Flush(f.emit); pending || err == nil || !f.view.Dirty() {
		t.Fatalf("save lost a detached draft or sent a removed control: %v %v", pending, err)
	}
	f.root.Children = []godeplugin.Node{nativeTestInput("name", "名称", "updated")}
	f.root.Props.ReadOnly = true
	f.tt.Frame()
	if pending, err := f.view.Flush(f.emit); pending || err == nil || !f.view.Dirty() {
		t.Fatalf("save bypassed ancestor write protection: %v %v", pending, err)
	}
	f.view.Reset()
	f.tt.Frame()
	if f.view.Dirty() {
		t.Fatal("discard left uncommitted data")
	}
	f.check(t)
}

func nativeTestWidgets() []godeplugin.Node {
	items := []godeplugin.Option{{ID: "a", Title: "First"}, {ID: "b", Title: "Second"}}
	return []godeplugin.Node{
		{ID: "tabs", Type: "tabs", Events: []string{"select"}, Props: godeplugin.NodeProps{Items: items, Selected: "a"}},
		{ID: "switch", Type: "toggle", Events: []string{"change"}, Props: godeplugin.NodeProps{Label: "Enabled", Value: false}},
		{ID: "pick", Type: "select", Events: []string{"change"}, Props: godeplugin.NodeProps{Label: "Mode", Options: []godeplugin.Option{{ID: "x", Title: "Same"}, {ID: "y", Title: "Same"}}, Value: "x"}},
		{ID: "run", Type: "button", Events: []string{"activate"}, Props: godeplugin.NodeProps{Text: "Run", Tone: "accent"}},
	}
}

func (f *nativeTestForm) click(t *testing.T, label string) {
	t.Helper()
	if err := f.tt.Click(label); err != nil {
		t.Fatalf("%v in %v", err, f.tt.Texts())
	}
}

func TestNativeSurfaceTypedEventsAndKeyboard(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestWidgets()...)
	f.click(t, "Enabled")
	const change = "switch change {\"value\":true}"
	f.check(t, change)
	f.view.Resolve("switch", errors.New("not allowed"))
	f.tt.Frame()
	if !f.view.Dirty() || !f.tt.HasText("not allowed") {
		t.Fatal("failed toggle must be preserved")
	}
	if pending, err := f.view.Flush(f.emit); !pending || err != nil {
		t.Fatalf("explicit retry of toggle failed: %v %v", pending, err)
	}
	f.check(t, change, change)
	f.view.Resolve("switch", nil)
	f.root.Children[1].Props.Value = true
	f.view.Focus("pick")
	f.tt.Frame()
	f.tt.Key(0, ui.KeyDown)
	f.tt.Key(0, ui.KeyEnd)
	f.tt.Key(0, ui.KeyEnter)
	const selectID = "pick change {\"value\":\"y\"}"
	f.check(t, change, change, selectID)
	f.view.Resolve("pick", nil)
	f.root.Children[2].Props.Value = "y"
	f.tt.Frame()
	f.click(t, "Run")
	f.check(t, change, change, selectID, "run activate ")
	f.view.Resolve("run", nil)
	f.view.Focus("tabs")
	f.tt.Frame()
	f.tt.Key(0, ui.KeyRight)
	f.check(t, change, change, selectID, "run activate ", "tabs select {\"id\":\"b\"}")
	if f.view.Dirty() {
		t.Fatal("view selection must not dirty a document")
	}
}

func TestNativeSurfaceReadOnlyAndDisabledControls(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"document", "ancestor", "disabled", "undeclared", "busy"} {
		t.Run(mode, func(t *testing.T) {
			widgets := append(nativeTestWidgets(), nativeTestInput("name", "Name", ""))
			f := newNativeTestForm(widgets...)
			switch mode {
			case "document":
				f.readOnly = true
			case "ancestor":
				f.root.Props.ReadOnly = true
			case "disabled":
				f.root.Props.Disabled = true
			case "undeclared":
				for i := range widgets {
					widgets[i].Events = nil
				}
			case "busy":
				f.busy = true
			}
			f.view.Focus("name")
			f.tt.Frame()
			f.tt.Type("ignore this")
			f.tt.Key(0, ui.KeyEnter)
			for _, label := range []string{"Enabled", "Run", "Second"} {
				r, ok := f.tt.Find(label)
				if !ok {
					t.Fatalf("expected visible %q in %v", label, f.tt.Texts())
				}
				f.tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
			}
			if mode == "document" {
				f.check(t, "tabs select {\"id\":\"b\"}")
			} else {
				f.check(t)
			}
			if f.view.Dirty() {
				t.Fatal("inactive controls modified the document")
			}
		})
	}
}

func TestNativeSurfaceNarrowScrollAndFocus(t *testing.T) {
	t.Parallel()
	children := []godeplugin.Node{{ID: "info", Type: "text", Props: godeplugin.NodeProps{Tone: "warning", Text: "Require confirmation"}}, {ID: "row", Type: "row", Props: godeplugin.NodeProps{Gap: 6}, Children: []godeplugin.Node{nativeTestInput("a", "Left", ""), nativeTestInput("b", "Right", "")}}}
	for i := 0; i < 20; i++ {
		children = append(children, nativeTestInput(fmt.Sprint(i), fmt.Sprintf("Field %d", i), ""))
	}
	f := newNativeTestForm(children...)
	for _, dark := range []bool{true, false} {
		f.tt.SetDark(dark)
		f.tt.SetSize(165, 190)
		f.tt.Frame()
		if !f.tt.HasText("Require confirmation") {
			t.Fatal("text node is missing")
		}
		a, oka := f.tt.Find("Left")
		b, okb := f.tt.Find("Right")
		if !oka || !okb || b.X+b.W > 165 || a.Y >= b.Y {
			t.Fatalf("narrow row should stack its inputs: left=%+v right=%+v", a, b)
		}
		f.tt.SetSize(500, 190)
		f.tt.Frame()
		a, _ = f.tt.Find("Left")
		b, _ = f.tt.Find("Right")
		if a.X >= b.X || a.Y != b.Y {
			t.Fatalf("wide row should use both columns: %+v %+v", a, b)
		}
	}
	f.view.Focus("19")
	f.tt.Frame()
	if !f.tt.Focused("Field 19") {
		t.Fatal("focus did not reach the last field")
	}
	f.tt.Type("last")
	f.tt.Frame()
	r, _ := f.tt.Find("Field 19")
	if r.Y < 0 || r.Y >= 190 {
		t.Fatalf("focused field outside viewport: %+v", r)
	}
	f.tt.Key(0, ui.KeyEscape)
	if f.view.Dirty() {
		t.Fatal("Escape failed to cancel local edit")
	}
	f.check(t)
}

func TestNativeSurfaceBlurBeforeButtonAndCancelOnError(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		f := newNativeTestForm(nativeTestInput("user", "User", ""), nativeTestWidgets()[3])
		f.view.Focus("user")
		f.tt.Frame()
		f.tt.Type("alex")
		f.click(t, "Run")
		const edit = "user change {\"value\":\"alex\"}"
		f.check(t, edit)
		if fail {
			f.view.Resolve("user", errors.New("unavailable"))
			f.tt.Frame()
			f.check(t, edit)
			continue
		}
		f.view.Resolve("user", nil)
		f.root.Children[0].Props.Value = "alex"
		f.tt.Frame()
		f.check(t, edit, "run activate ")
	}
}

func TestNativeSurfaceDraftCannotOverwriteOtherViewOnBlur(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("a", "Value", ""), nativeTestInput("b", "Other", ""))
	f.view.Focus("a")
	f.tt.Frame()
	f.tt.Type("local")
	f.root.Children[0].Props.Value = "concurrent"
	f.tt.Frame()
	f.tt.Key(0, ui.KeyTab)
	f.check(t)
	if pending, err := f.view.Flush(f.emit); pending || err == nil {
		t.Fatalf("save replayed a stale value: %v %v", pending, err)
	}
	f.view.Focus("a")
	f.tt.Frame()
	f.tt.Key(0, ui.KeyEscape)
	f.tt.Command("selectAll")
	f.tt.Command("copy")
	if f.view.Dirty() || f.tt.Clipboard() != "concurrent" {
		t.Fatal("Escape should restore the latest value")
	}
	f.check(t)
}

func TestNativeSurfaceReversingInFlightToggle(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestWidgets()[1])
	f.click(t, "Enabled")
	f.busy = true
	f.tt.Frame()
	f.click(t, "Enabled")
	const first = "switch change {\"value\":true}"
	f.check(t, first)
	f.busy = false
	f.view.Resolve("switch", nil)
	f.root.Children[0].Props.Value = true
	f.tt.Frame()
	f.check(t, first, "switch change {\"value\":false}")
}

func TestNativeSurfacePointerSelectByID(t *testing.T) {
	t.Parallel()
	pick := nativeTestWidgets()[2]
	pick.Props.Options = []godeplugin.Option{{ID: "x", Title: "Online"}, {ID: "y", Title: "Offline"}}
	f := newNativeTestForm(pick)
	f.tt.SetSize(180, 230)
	f.tt.Frame()
	f.click(t, "Online")
	f.click(t, "Offline")
	f.check(t, "pick change {\"value\":\"y\"}")
	if pick.Props.Value != "x" {
		t.Fatal("view mutated the plugin's model")
	}
}

func TestNativeSurfaceDetachedDraftCanBeRecoveredAndDiscarded(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("key", "Key", ""))
	f.view.Focus("key")
	f.tt.Frame()
	f.tt.Type("unsent text")
	f.root.Children = nil
	f.tt.Frame()
	if !f.tt.HasText("Key") {
		t.Fatal("unavailable input is hidden with its unsaved value")
	}
	f.click(t, tr("放弃此草稿", "Discard draft"))
	if f.view.Dirty() {
		t.Fatal("detached draft still blocks saving")
	}
	f.check(t)
}

func TestNativeSurfaceReparentedFieldRetainsKeyboard(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("id", "Editable", ""))
	f.view.Focus("id")
	f.tt.Frame()
	f.tt.Type("same")
	f.root.Children = []godeplugin.Node{{ID: "newGroup", Type: "column", Children: f.root.Children}}
	f.tt.Frame()
	f.tt.Type(" field")
	f.tt.Key(0, ui.KeyEnter)
	f.check(t, "id change {\"value\":\"same field\"}")
}

func TestNativeSurfaceEscapeKeepsSubmittedValue(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("field", "Name", ""))
	f.view.Focus("field")
	f.tt.Frame()
	f.tt.Type("sent")
	f.tt.Key(0, ui.KeyEnter)
	f.tt.Type(" only local")
	f.tt.Key(0, ui.KeyEscape)
	f.view.Resolve("field", nil)
	f.root.Children[0].Props.Value = "sent"
	f.tt.Frame()
	if f.view.Dirty() {
		t.Fatal("cancelling a newer draft undid the pending edit")
	}
	f.check(t, "field change {\"value\":\"sent\"}")
}

func TestNativeSurfaceRowGivesFreeWidthToGrowingInput(t *testing.T) {
	t.Parallel()
	field := nativeTestInput("a", "Editable", "")
	field.Props.Grow = 1
	row := godeplugin.Node{ID: "line", Type: "row", Props: godeplugin.NodeProps{Gap: 8}, Children: []godeplugin.Node{field, nativeTestWidgets()[3]}}
	f := newNativeTestForm(row)
	label, _ := f.tt.Find("Editable")
	action, ok := f.tt.Find("Run")
	if !ok || action.X < 310 || action.X+action.W > 420 || action.Y <= label.Y+label.H {
		t.Fatalf("trailing button took space from the growing field or aligned with its caption: %v %v", label, action)
	}
	f.tt.SetSize(165, 175)
	f.tt.Frame()
	f.click(t, "Run")
	f.check(t, "run activate ")
}

func TestNativeSurfaceStaleQueuedActionIsNotSent(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("a", "Text", ""), nativeTestWidgets()[3])
	f.view.Focus("a")
	f.tt.Frame()
	f.tt.Type("ok")
	f.click(t, "Run")
	f.view.Resolve("a", nil)
	f.root.Children[0].Props.Value = "ok"
	f.root.Children[1].Props.Disabled = true
	f.tt.Frame()
	f.root.Children[1].Props.Disabled = false
	f.tt.Frame()
	f.check(t, "a change {\"value\":\"ok\"}")
}

func TestNativeSurfaceCompositionDuringStructuralRefresh(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("a", "Text", ""))
	f.view.Focus("a")
	f.tt.Frame()
	f.tt.Type("go")
	f.tt.Compose("tang", 4)
	next := godeplugin.Node{ID: "other", Type: "column", Children: f.root.Children}
	f.root = next
	f.tt.Frame()
	f.tt.Key(0, ui.KeyEnter)
	f.check(t)
	f.tt.Type("糖")
	f.tt.Key(0, ui.KeyEnter)
	f.check(t, "a change {\"value\":\"go糖\"}")
}

func TestNativeSurfaceFocusFallbackAndReadOnlyCopy(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestWidgets()...)
	f.view.Focus("")
	f.tt.Frame()
	if !f.focused {
		t.Fatal("form without text fields did not receive keyboard focus")
	}
	f = newNativeTestForm(nativeTestInput("name", "Name", "Copy me"))
	f.readOnly = true
	f.view.Focus("")
	f.tt.Frame()
	f.tt.Command("selectAll")
	f.tt.Command("copy")
	f.tt.Type("discard")
	if f.tt.Clipboard() != "Copy me" || f.view.Dirty() {
		t.Fatal("read-only text must be focusable and copyable but immutable")
	}
	f.check(t)
}

func TestNativeSurfaceSplitViewsKeepDraftsPrivate(t *testing.T) {
	t.Parallel()
	var left, right nativeSurfaceView
	root := nativeTestInput("same", "Field", "")
	var edits []string
	tt := ui.NewTester(func(c *ui.Context) {
		p := theme.Resolve(theme.Light, false)
		ui.Row(c).Fill().Children(func() {
			for i, v := range []*nativeSurfaceView{&left, &right} {
				ui.Column(c.Key(i)).Grow(1).FillHeight().Children(func() {
					v.Render(c, p, &root, false, false, func(id, typ string, data json.RawMessage) {
						edits = append(edits, fmt.Sprintf("%d %s %s %s", i, id, typ, data))
					})
				})
			}
		})
	}, 440, 230)
	left.Focus("same")
	tt.Frame()
	tt.Type("left")
	if !left.Dirty() || right.Dirty() {
		t.Fatal("a draft leaked into the other view")
	}
	right.Focus("same")
	tt.Frame()
	tt.Type("right")
	tt.Key(0, ui.KeyEnter)
	if !slices.Equal(edits, []string{"0 same change {\"value\":\"left\"}", "1 same change {\"value\":\"right\"}"}) {
		t.Fatalf("split interactions did not reach their own view: %q", edits)
	}
}

func TestNativeSurfaceOversizeLocalEventIsNeverEmitted(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("value", "Value", ""))
	f.view.fields["value"].text = string(make([]byte, godeplugin.MaxViewBytes/4))
	pending, err := f.view.Flush(f.emit)
	if err == nil || pending || !f.view.Dirty() {
		t.Fatalf("oversize escaped JSON should remain a local draft: pending=%v err=%v", pending, err)
	}
	f.check(t)
}

func TestNativeSurfacePendingCompositionDoesNotUnlockBusyActions(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(nativeTestInput("a", "Text", ""), nativeTestWidgets()[3])
	f.view.Focus("a")
	f.tt.Frame()
	f.tt.Compose("yi", 2)
	f.busy = true
	f.tt.Frame()
	r, _ := f.tt.Find("Run")
	f.tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	f.tt.Compose("", 0)
	f.busy = false
	f.tt.Frame()
	f.check(t)
}

func TestNativeSurfaceClosableTabs(t *testing.T) {
	t.Parallel()
	f := newNativeTestForm(godeplugin.Node{
		ID:     "open_tabs",
		Type:   "tabs",
		Events: []string{"select", "tabs.close"},
		Props: godeplugin.NodeProps{
			Selected: "a",
			Closable: true,
			Items: []godeplugin.Option{
				{ID: "a", Title: "Issue-A"},
				{ID: "b", Title: "Issue-B"},
			},
		},
	})
	f.tt.Frame()
	rB, ok := f.tt.Find("Issue-B")
	if !ok {
		t.Fatalf("expected Issue-B tab in %v", f.tt.Texts())
	}
	// Clicking title selects Issue-B
	f.tt.ClickAt(rB.X+rB.W/2, rB.Y+rB.H/2)
	f.check(t, `open_tabs select {"id":"b"}`)
	f.view.Resolve("open_tabs", nil)
	f.root.Children[0].Props.Selected = "b"
	f.tt.Frame()

	// Clicking the inline close icon on the right of Issue-A emits tabs.close (not select!)
	rA, ok := f.tt.Find("Issue-A")
	if !ok {
		t.Fatalf("expected Issue-A tab in %v", f.tt.Texts())
	}
	// Close box sits 6px gap to the right of Issue-A text, 16px wide.
	f.tt.ClickAt(rA.X+rA.W+14, rA.Y+rA.H/2)
	f.check(t, `open_tabs select {"id":"b"}`, `open_tabs tabs.close {"id":"a"}`)
}
