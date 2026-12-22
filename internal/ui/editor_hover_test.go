package ui

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/lsp"
)

func TestEditorHoverLongDocumentation(t *testing.T) {
	t.Parallel()
	for _, split := range []bool{false, true} {
		name := "main"
		if split {
			name = "split"
		}
		t.Run(name, func(t *testing.T) {
			src := strings.Repeat("line\n", 10) + strings.Repeat(" ", 31) + "ResponseRecorder\n" + strings.Repeat("line\n", 60)
			a, dir := newMediaTestApp(t, map[string][]byte{"source.txt": []byte(src)})
			t.Cleanup(a.closePlugins)
			a.showSidebar, a.ai.show, a.cfg.Minimap = false, !split, false
			a.ai.width = 420
			path := filepath.Join(dir, "source.txt")
			a.openFileTab(path)
			st, pane := a.currentTab().editor, &a.lastEditorRect
			if split {
				a.openInSplit(path)
				st, pane = a.splitEditor, &a.lastSplitEditorRect
			}
			start := strings.Index(src, "ResponseRecorder")
			body := "```go\ntype ResponseRecorder struct {\n" +
				strings.Repeat("    // A long field description for a recorded HTTP response.\n", 42) +
				"    Code int\n}\n```\n\n---\n\n[ResponseWriter](file:///http/server.go#96,6)\n\nEnd of documentation."
			st.OnHover = func(request editor.HoverRequest) {
				if request.Offset >= start && request.Offset < start+len("ResponseRecorder") {
					st.ShowHover(start, start+len("ResponseRecorder"), body, nil)
				}
			}
			tt := ui.NewTester(a.view, 1020, 520)
			tt.Frame()
			tt.Frame()
			caret, ok := st.Rect(start)
			if !ok {
				t.Fatal("hover target not visible")
			}
			tt.Move(pane.X+caret.X+4, pane.Y+caret.Y+caret.H/2)
			tt.Advance(time.Second)
			label := a.tr("悬浮文档", "Hover documentation")
			r, ok := tt.Find(label)
			if !ok || r.W <= 0 || r.H <= 0 || r.X < pane.X-1 || r.X+r.W > pane.X+pane.W+1 || r.Y < 0 || r.Y+r.H > 520 || r.H > pane.H*0.75 {
				t.Fatalf("hover %+v (visible %v) outside editor %+v", r, ok, *pane)
			}
			if !tt.HasText("ResponseRecorder struct") || tt.HasText("```go") || tt.HasText("file:///http/server.go") {
				t.Fatalf("expected rendered documentation: %q", tt.Texts())
			}
			scroll := st.ScrollY()
			tt.Move(r.X+25, r.Y+36)
			tt.Advance(time.Second)
			tt.Scroll(r.X+25, r.Y+36, 0, 10000)
			tt.Frame()
			end, found := tt.Find("End of documentation.")
			if !found || end.Y < r.Y || end.Y+end.H > r.Y+r.H+1 || st.ScrollY() != scroll {
				t.Fatalf("cannot reach end inside hover %+v: end %+v (found %t), editor scrolled %v -> %v", r, end, found, scroll, st.ScrollY())
			}
			tt.Move(5, 10)
			tt.Advance(time.Second)
			if _, shown := tt.Find(label); shown {
				t.Fatal("hover stayed visible after leaving the editor")
			}
			st.ShowHover(0, 4, "Short hover.", nil)
			tt.Frame()
			short, ok := tt.Find(label)
			if !ok || short.H >= r.H || !tt.HasText("Short hover.") {
				t.Fatalf("short hover should fit content: %+v", short)
			}
			st.Run(editor.Cancel)
			tt.Frame()
			if _, shown := tt.Find(label); shown {
				t.Fatal("Escape did not dismiss the hover")
			}
		})
	}
}

func TestEditorHoverSourceLinkAndCopy(t *testing.T) {
	t.Parallel()
	a, dir := newMediaTestApp(t, map[string][]byte{
		"source.txt":      []byte("Symbol\n"),
		"http server.txt": []byte("one\ntwo\n   ResponseWriter\n"),
	})
	t.Cleanup(a.closePlugins)
	a.showSidebar, a.ai.show = false, false
	a.openFileTab(filepath.Join(dir, "source.txt"))
	st := a.currentTab().editor
	tt := ui.NewTester(a.view, 900, 560)
	tt.SetLocale("en")
	tt.Frame()
	target := filepath.Join(dir, "http server.txt")
	st.ShowHover(0, 6, "```go\ntype Symbol struct{}\n```\n\n[ResponseWriter]("+lsp.PathToURI(target)+"#3,4)", nil)
	tt.Frame()
	if err := tt.Click("Copy"); err != nil {
		t.Fatalf("copy hover code: %v, %q", err, tt.Texts())
	}
	if got := strings.TrimSpace(tt.Clipboard()); got != "type Symbol struct{}" {
		t.Fatalf("copied %q", got)
	}
	tt.Frame()
	link, ok := tt.Find("ResponseWriter")
	if !ok {
		t.Fatal("missing source link")
	}
	tt.ClickAt(link.X+15, link.Y+link.H/2)
	tt.Frame()
	if tab := a.currentTab(); tab.doc.AbsPath != target || tab.editor.CursorPos() != (editor.Pos{Line: 2, Col: 3}) {
		t.Fatalf("source link opened %q at %+v (status %q)", tab.doc.AbsPath, tab.editor.CursorPos(), a.statusMsg)
	}
}

func TestEditorHoverDiagnosticAndEscape(t *testing.T) {
	t.Parallel()
	st := &editor.State{Buffer: editor.NewBuffer("symbol")}
	a := &App{}
	st.RenderHover = func(c *ui.Context, panel ui.Element, h *editor.HoverCard) {
		a.renderEditorHover(c, panel, st, h, "")
	}
	tt := ui.NewTester(func(c *ui.Context) { editor.View(c, st).Fill().AutoFocus() }, 410, 250)
	tt.Frame()
	st.SetDiagnostics(st.Buffer.Version(), []editor.Diagnostic{{Start: 0, End: 6, Message: "Missing type", Source: "check", Severity: editor.SeverityWarning}})
	st.Run(editor.ShowHover)
	tt.Frame()
	if !tt.HasText("Missing type (check)") {
		t.Fatalf("missing diagnostic: %v", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if tt.HasText("Missing type (check)") {
		t.Fatal("diagnostics stayed visible after Escape")
	}
}

func TestEditorHoverClipsAtPanelEdge(t *testing.T) {
	t.Parallel()
	st := &editor.State{Buffer: editor.NewBuffer("symbol")}
	a := &App{}
	st.RenderHover = func(c *ui.Context, panel ui.Element, h *editor.HoverCard) {
		a.renderEditorHover(c, panel, st, h, "")
	}
	tt := ui.NewTester(func(c *ui.Context) { editor.View(c, st).Fill() }, 430, 330)
	tt.SetDark(true)
	tt.Frame()
	// The empty area below the popup must stay untouched, even if the
	// wrapped documentation is several screens taller than the window.
	before := bytes.Clone(tt.Image().Pix)
	st.ShowHover(0, 6, "```go\n"+strings.Repeat("func LongName() string\n", 120)+"```", nil)
	tt.Frame()
	card, ok := tt.Find(a.tr("悬浮文档", "Hover documentation"))
	if !ok || !tt.HasText("LongName") {
		t.Fatal("missing long hover")
	}
	img := tt.Image()
	first := int(card.Y+card.H+40) * img.Stride // exclude the shadow
	if first >= len(before) || !bytes.Equal(before[first:], img.Pix[first:]) {
		t.Fatal("hover content painted below the popup")
	}
	tt.SetSize(260, 210)
	tt.Frame()
	card, ok = tt.Find(a.tr("悬浮文档", "Hover documentation"))
	if !ok || card.X < 0 || card.Y < 0 || card.X+card.W > 260 || card.Y+card.H > 210 {
		t.Fatalf("hover escaped the resized window: %+v", card)
	}
}
