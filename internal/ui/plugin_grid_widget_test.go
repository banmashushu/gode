package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"gode/internal/theme"
	gp "gode/pkg/godeplugin"
)

// A virtual provider with a non-positional row ID and a computed display.
// Never materialize its 10 million cells, even when testing select-all.
type widgetGridFixture struct {
	tt                                                *ui.Tester
	widget                                            nativeGridWidget
	node                                              gp.Node
	rows, cols                                        int
	sparse                                            bool
	trackPointer                                      bool
	tips                                              map[gridPoint]string
	missing, locked, readOnly, busy, loading, focused bool
	rev, view                                         uint64
	requests, cells, headers                          int
	viewport                                          [4]int
	problem                                           error
	actions                                           []string
}

func (f *widgetGridFixture) Size() (int, int, bool) { return f.rows, f.cols, !f.loading }
func (f *widgetGridFixture) Column(col int) (gp.GridColumn, bool) {
	f.headers++
	return gp.GridColumn{ID: fmt.Sprintf("f%d", col+8), Title: fmt.Sprintf("Field %d", col+1)}, !f.missing && col >= 0 && col < f.cols
}
func (f *widgetGridFixture) Cell(row, col int) (string, gp.GridCell, bool) {
	f.cells++
	if f.missing || row < 0 || col < 0 || row >= f.rows || col >= f.cols {
		return "", gp.GridCell{}, false
	}
	cell := gp.GridCell{ColumnID: fmt.Sprintf("f%d", col+8), Kind: "text", Value: fmt.Sprintf("%d,%d", row, col), ReadOnly: f.locked}
	cell.Tip = f.tips[gridPoint{row, col}]
	if row == 0 && col == 0 {
		cell.Value, cell.Display, cell.Kind = "=2+2", "four", "formula"
	} else if f.sparse && (row+col)%20 != 0 {
		cell.Value, cell.Kind = "", "blank"
	}
	return fmt.Sprintf("r%d", 700000-row), cell, true
}
func (f *widgetGridFixture) Viewport(r, c, h, w int) { f.requests++; f.viewport = [4]int{r, c, h, w} }
func (f *widgetGridFixture) Problem() error          { return f.problem }
func (f *widgetGridFixture) Retry()                  { f.problem = nil }
func (f *widgetGridFixture) Copy(r, c, h, w int) error {
	f.actions = append(f.actions, fmt.Sprint("copy ", r, c, h, w))
	return nil
}
func (f *widgetGridFixture) Clear(r, c, h, w int) error {
	f.actions = append(f.actions, fmt.Sprint("clear ", r, c, h, w))
	return nil
}
func (f *widgetGridFixture) Paste(r, c int, s string) error {
	f.actions = append(f.actions, fmt.Sprint("paste ", r, c, " ", s))
	return nil
}
func (f *widgetGridFixture) Version() (uint64, uint64) { return f.rev, f.view }
func (f *widgetGridFixture) emit(id, typ string, raw json.RawMessage) {
	f.actions = append(f.actions, id+" "+typ+" "+string(raw))
}
func newWidgetGridFixture() *widgetGridFixture {
	return widgetGridPane(640, 360, false)
}

func widgetGridPane(width, height int, sparse bool) *widgetGridFixture {
	f := &widgetGridFixture{rows: 100000, cols: 100, rev: 1, view: 1, sparse: sparse}
	f.node = gp.Node{ID: "sheet", Type: "grid", Props: gp.NodeProps{Editable: true}, Events: []string{"grid.edit", "grid.sort", "grid.filter", "grid.insertRow", "grid.deleteRow", "grid.insertColumn", "grid.deleteColumn", "grid.renameColumn"}}
	f.tt = ui.NewTester(func(c *ui.Context) {
		p := theme.Resolve(theme.System, c.Theme().Dark)
		c.SetTheme(p.BuildUITheme())
		root := ui.Column(c).Fill()
		if f.trackPointer {
			// The app observes window-relative pointer coordinates to position
			// navigation popups. Reproduce that ancestor in the widget test.
			root.PointerPosition()
		}
		root.Children(func() { f.widget.Render(c, p, &f.node, f, f.readOnly, f.busy, f.emit) })
		f.focused = f.widget.Focused(c)
	}, width, height)
	f.widget.Focus()
	f.tt.Frame()
	return f
}
func (f *widgetGridFixture) want(t *testing.T, actions ...string) {
	t.Helper()
	if !slices.Equal(f.actions, actions) {
		t.Fatalf("actions %q, want %q", f.actions, actions)
	}
}
func (f *widgetGridFixture) center(t *testing.T, label string) (float32, float32) {
	t.Helper()
	r, ok := f.tt.Find(label)
	if !ok {
		t.Fatalf("missing %q in %v", label, f.tt.Texts())
	}
	return r.X + r.W/2, r.Y + r.H/2
}

func TestNativeGridWidgetVirtualizesBothAxes(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	if !f.focused || !f.tt.HasText("four") || !f.tt.HasText("Field 1") {
		t.Fatalf("initial viewport: %v", f.tt.Texts())
	}
	f.cells, f.headers = 0, 0
	f.tt.Frame()
	if f.cells > 200 || f.headers > 30 || f.viewport[2] <= 0 || f.viewport[3] <= 0 || f.viewport[2] >= 50 || f.viewport[3] >= 20 {
		t.Fatalf("unbounded geometry: %v, cell reads %d, headers %d", f.viewport, f.cells, f.headers)
	}
	x, y := f.center(t, "B2")
	f.tt.Scroll(x, y, 1600, 5000)
	f.tt.Frame()
	if f.viewport[0] < 100 || f.viewport[1] < 8 || f.tt.HasText("four") {
		t.Fatalf("scroll left old viewport %v / %v", f.viewport, f.tt.Texts())
	}
	f.tt.Key(ui.Cmd, ui.KeyEnd)
	f.tt.Key(ui.Cmd, ui.KeyC)
	f.want(t, "copy 99999 99 1 1")
	if !f.tt.HasText("99999,99") || f.viewport[0]+f.viewport[2] != f.rows || f.viewport[1]+f.viewport[3] != f.cols {
		t.Fatalf("keyboard did not reveal final cell: %v, %v", f.viewport, f.tt.Texts())
	}
	f.tt.Command("selectAll")
	f.tt.Command("copy")
	f.want(t, "copy 99999 99 1 1", "copy 0 0 100000 100")
}

func TestNativeGridWidgetEdgeScrollBuildsOnce(t *testing.T) {
	t.Parallel()
	for _, sparse := range []bool{false, true} {
		for _, hit := range []struct {
			label        string
			dx, dy, axis int
		}{
			{"B3", 29, 117, 0}, {"B10", 29, 117, 0}, {"B18", 29, 117, 0},
			{"A10", 288, 0, 1}, {"F10", 288, 0, 1},
		} {
			t.Run(fmt.Sprintf("%s/sparse=%t", hit.label, sparse), func(t *testing.T) {
				f := widgetGridPane(1024, 640, sparse)
				f.trackPointer = true
				f.tt.Frame()
				x, y := f.center(t, hit.label)
				f.tt.Move(x, y)
				for _, direction := range []int{1, -1} {
					if direction < 0 {
						f.tt.Key(ui.Cmd, ui.KeyEnd)
					}
					for i := range 12 {
						f.tt.Advance(time.Second / 60)
						before, prev := f.requests, f.viewport[hit.axis]
						f.tt.Scroll(x, y, float32(hit.dx*direction), float32(hit.dy*direction))
						if (f.viewport[hit.axis]-prev)*direction <= 0 {
							t.Fatalf("step %d did not move the viewport", i)
						}
						if n := f.requests - before; n != 1 {
							t.Fatalf("direction %d, step %d requested the viewport %d times for one scroll", direction, i, n)
						}
					}
				}
			})
		}
	}
}

func TestNativeGridWidgetTooltipTracksScrolledCell(t *testing.T) {
	t.Parallel()
	f := widgetGridPane(1024, 640, true)
	f.trackPointer = true
	f.tips = map[gridPoint]string{{2, 1}: "first cell hint", {6, 1}: "next cell hint", {0, 0}: "formula hint"}
	f.tt.Frame()
	v, ok := f.tt.Access("A1")
	if !ok || v.Role != ui.RoleCell || v.Description != "formula hint" || !v.Selected {
		t.Fatalf("missing selected cell or description: %+v", v)
	}
	tx, ty := f.center(t, "four")
	f.tt.Move(tx, ty)
	f.tt.Advance(time.Second)
	if !f.tt.HasText("formula hint") {
		t.Fatal("text intercepted its cell's tooltip")
	}
	x, y := f.center(t, "B3")
	f.tt.Move(x, y)
	f.tt.Advance(time.Second)
	if !f.tt.HasText("first cell hint") {
		t.Fatal("missing tooltip on an empty cell")
	}
	f.tt.Scroll(x, y, 0, 4*gridCellHeight)
	f.tt.Advance(time.Second)
	if f.tt.HasText("first cell hint") || !f.tt.HasText("next cell hint") {
		t.Fatal("tooltip did not follow the cell under the pointer")
	}
	f.tt.ClickAt(x, y)
	f.tt.Command("copy")
	f.want(t, "copy 6 1 1 1")
	f.tt.Move(f.center(t, "C7"))
	f.tt.Advance(time.Second)
	if f.tt.HasText("next cell hint") {
		t.Fatal("stale tooltip over a plain cell")
	}
	f.tt.ClickAt(f.center(t, "C7"))
	if v, ok := f.tt.Access("C7"); !ok || v.Role != ui.RoleCell || v.ColumnIndex != 4 || !v.Selected || v.Disabled {
		t.Fatalf("plain cell lost its accessible role, column or selection: %+v", v)
	}
}

func TestNativeGridWidgetRectangularSelectionAndClipboard(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	x, y := f.center(t, "C4")
	x1, y1 := f.center(t, "B2")
	f.tt.Press(x, y)
	f.tt.Move(x1, y1)
	f.tt.Release(x1, y1)
	f.tt.Command("copy")
	f.tt.SetClipboard("a\tb\nc\td")
	f.tt.Key(ui.Cmd, ui.KeyV)
	f.tt.Key(0, ui.KeyDelete)
	f.want(t, "copy 1 1 3 2", "paste 1 1 a\tb\nc\td", "clear 1 1 3 2")
	f.actions = nil
	f.tt.Key(0, ui.KeyTab)
	f.tt.Key(ui.Shift, ui.KeyDown)
	f.tt.Key(ui.Shift, ui.KeyLeft)
	f.tt.Key(ui.Cmd, ui.KeyC)
	f.tt.Key(0, ui.KeyEscape)
	f.tt.Command("copy")
	f.want(t, "copy 1 1 2 2", "copy 2 1 1 1")
}

func TestNativeGridWidgetEditUsesRawValueAndStableID(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	x, y := f.center(t, "A1")
	f.tt.ClickAt(x, y)
	f.tt.ClickAt(x, y)
	f.tt.Command("selectAll")
	f.tt.Command("copy")
	if f.tt.Clipboard() != "=2+2" {
		t.Fatalf("editing must use raw value: %q", f.tt.Clipboard())
	}
	f.tt.Type("=1+2")
	if !f.widget.Dirty() {
		t.Fatal("save would miss draft")
	}
	if ok, err := f.widget.Flush(f.emit); !ok || err != nil {
		t.Fatalf("save: pending=%v err=%v", ok, err)
	}
	const edit = `sheet grid.edit {"edits":[{"rowId":"r700000","columnId":"f8","kind":"formula","value":"=1+2"}]}`
	f.want(t, edit)
	if ok, err := f.widget.Flush(f.emit); !ok || err != nil {
		t.Fatalf("pending save: %v %v", ok, err)
	}
	f.widget.Resolve(errors.New("Invalid sum"))
	f.tt.Frame()
	if !f.widget.Dirty() || !f.tt.HasText("Invalid sum") {
		t.Fatalf("failed edit was lost: %v", f.tt.Texts())
	}
	f.tt.Key(0, ui.KeyTab)
	f.want(t, edit, edit)
	f.widget.Resolve(nil)
	f.rev++
	f.tt.Frame()
	if f.widget.Dirty() {
		t.Fatal("accepted edit still dirty")
	}
	f.tt.Command("copy")
	f.want(t, edit, edit, "copy 0 1 1 1")
}

func TestNativeGridWidgetCompositionAndHistory(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.tt.Key(0, ui.KeyRight)
	f.tt.Compose("bei", 3)
	if ok, err := f.widget.Flush(f.emit); ok || err == nil || !f.widget.Dirty() {
		t.Fatalf("saved preedit, pending=%v err=%v", ok, err)
	}
	f.tt.Type("北京")
	f.tt.Key(ui.Cmd, ui.KeyZ)
	if f.widget.TakeHistory() != "undo" || f.widget.TakeHistory() != "" {
		t.Fatal("undo did not route to document once")
	}
	f.tt.Command("redo")
	if f.widget.TakeHistory() != "redo" {
		t.Fatal("redo did not route to document")
	}
	f.tt.Key(0, ui.KeyEnter)
	f.want(t, `sheet grid.edit {"edits":[{"rowId":"r700000","columnId":"f9","kind":"text","value":"北京"}]}`)
	f.widget.Resolve(nil)
	f.tt.Frame()
	f.tt.Type("draft")
	f.tt.Key(0, ui.KeyEscape)
	if f.widget.Dirty() {
		t.Fatal("Escape should only drop local edit")
	}
	f.tt.Command("copy")
	f.want(t, `sheet grid.edit {"edits":[{"rowId":"r700000","columnId":"f9","kind":"text","value":"北京"}]}`, "copy 1 1 1 1")
}

func TestNativeGridWidgetRetainsStaleDraft(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"revision", "view", "read-only", "disabled", "undeclared"} {
		t.Run(mode, func(t *testing.T) {
			f := newWidgetGridFixture()
			f.tt.Type("unsaved")
			switch mode {
			case "revision":
				f.rev++
			case "view":
				f.view++
			case "read-only":
				f.readOnly = true
			case "disabled":
				f.node.Props.Disabled = true
			case "undeclared":
				f.node.Events = nil
			}
			f.tt.Frame()
			if ok, err := f.widget.Flush(f.emit); ok || err == nil || !f.widget.Dirty() {
				t.Fatalf("wrong target or lost draft: %v %v", ok, err)
			}
			f.tt.Command("selectAll")
			f.tt.Command("copy")
			if f.tt.Clipboard() != "unsaved" {
				t.Fatalf("draft not copyable: %q", f.tt.Clipboard())
			}
			f.widget.Reset()
			f.tt.Frame()
			if f.widget.Dirty() {
				t.Fatal("reset retained stale draft")
			}
			f.want(t)
		})
	}
}

func TestNativeGridWidgetPreventsUnavailableEdits(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"read-only", "not-editable", "cell", "loading", "disabled", "undeclared", "busy"} {
		t.Run(mode, func(t *testing.T) {
			f := newWidgetGridFixture()
			switch mode {
			case "read-only":
				f.readOnly = true
			case "not-editable":
				f.node.Props.Editable = false
			case "cell":
				f.locked = true
			case "loading":
				f.missing = true
			case "disabled":
				f.node.Props.Disabled = true
			case "undeclared":
				f.node.Events = nil
			case "busy":
				f.busy = true
			}
			f.tt.Frame()
			f.tt.Type("blocked")
			f.tt.SetClipboard("x")
			f.tt.Command("paste")
			f.tt.Key(0, ui.KeyBackspace)
			f.tt.Key(0, ui.KeyEnter)
			if f.widget.Dirty() {
				t.Fatal("unavailable cell became dirty")
			}
			f.want(t)
		})
	}
}

func TestNativeGridWidgetReadOnlySortFilter(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.readOnly = true
	f.tt.Frame()
	if err := f.tt.Click("Field 2"); err != nil {
		t.Fatal(err)
	}
	const sort = `sheet grid.sort {"columnId":"f9","direction":"asc"}`
	f.want(t, sort)
	f.widget.Resolve(nil)
	f.node.Props.SortColumn, f.node.Props.SortDirection = "f9", "asc"
	f.view++
	f.tt.Frame()
	if err := f.tt.Click(tr("筛选", "Filter")); err != nil {
		t.Fatal(err)
	}
	f.tt.Type("Lake")
	f.tt.Key(0, ui.KeyEnter)
	f.want(t, sort, `sheet grid.filter {"query":"Lake"}`)
	if f.widget.Dirty() {
		t.Fatal("view changes dirtied the file")
	}
}

func TestNativeGridWidgetStructureMenus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ title, event string }{
		{tr("在上方插入行", "Insert row above"), `grid.insertRow {"rowId":"r699999","position":"before"}`},
		{tr("删除行", "Delete row"), `grid.deleteRow {"rowId":"r699999"}`},
		{tr("在右侧插入列", "Insert column right"), `grid.insertColumn {"columnId":"f9","position":"after"}`},
		{tr("删除列", "Delete column"), `grid.deleteColumn {"columnId":"f9"}`},
		{tr("重命名列", "Rename column"), `grid.renameColumn {"columnId":"f9","title":"Cost"}`},
	} {
		t.Run(tc.title, func(t *testing.T) {
			f := newWidgetGridFixture()
			if err := f.tt.RightClick("B2"); err != nil {
				t.Fatal(err)
			}
			if err := f.tt.ChooseMenuItem(tc.title); err != nil {
				t.Fatalf("%v in %v", err, f.tt.Menu())
			}
			if tc.title == tr("重命名列", "Rename column") {
				f.tt.Command("selectAll")
				f.tt.Type("Cost")
				f.tt.Key(0, ui.KeyEnter)
			}
			f.want(t, "sheet "+tc.event)
		})
	}
}

func TestNativeGridWidgetEmptyAndRetry(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.loading = true
	f.requests = 0
	f.problem = errors.New("page offline")
	f.tt.Frame()
	if !f.tt.HasText("page offline") || f.requests == 0 || f.viewport[0] != 0 || f.viewport[1] != 0 {
		t.Fatalf("no bootstrap or error: %v %v", f.viewport, f.tt.Texts())
	}
	if err := f.tt.Click(tr("重试", "Retry")); err != nil || f.problem != nil {
		t.Fatalf("retry: %v %v", err, f.problem)
	}
	f.loading = false
	f.rows, f.cols = 0, 0
	f.tt.Frame()
	if err := f.tt.Click(tr("表格操作", "Grid actions")); err != nil {
		t.Fatal(err)
	}
	if err := f.tt.ChooseMenuItem(tr("在下方插入行", "Insert row below")); err != nil {
		t.Fatal(err)
	}
	f.want(t, `sheet grid.insertRow {"position":"after"}`)
}

func TestNativeGridWidgetDraftVersionCheckedBeforeNextFrame(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.tt.Type("手动输入")
	f.view++
	if sent, err := f.widget.Flush(f.emit); sent || err == nil || !f.widget.Dirty() {
		t.Fatalf("sent stale edit: %v %v", sent, err)
	}
	f.want(t)
}

func TestNativeGridWidgetFocusLossAndStaleDraft(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.tt.Key(0, ui.KeyRight)
	f.tt.Type("00012")
	if err := f.tt.Click("C3"); err != nil {
		t.Fatal(err)
	}
	const edit = `sheet grid.edit {"edits":[{"rowId":"r700000","columnId":"f9","kind":"text","value":"00012"}]}`
	f.want(t, edit)
	f.widget.Resolve(nil)
	f.tt.Frame()
	f.tt.Command("copy")
	f.want(t, edit, "copy 2 2 1 1")
	f.tt.Type("new")
	f.view++
	f.tt.Frame()
	f.tt.Key(0, ui.KeyEscape)
	if f.widget.Dirty() {
		t.Fatal("unable to abandon stale draft")
	}
	f.want(t, edit, "copy 2 2 1 1")
}

func TestNativeGridWidgetRetainsScrollOnRefresh(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.tt.Key(ui.Cmd, ui.KeyEnd)
	f.tt.Type("x")
	f.tt.Key(0, ui.KeyEnter)
	f.widget.Resolve(nil)
	f.rev++
	f.loading = true
	f.tt.Frame()
	if f.viewport[0] < 99000 || f.viewport[1] < 90 {
		t.Fatalf("requested unrelated origin: %v", f.viewport)
	}
	f.loading = false
	f.tt.Frame()
	if !f.tt.HasText("99998,98") || f.viewport[0] < 99000 || f.viewport[1] < 90 {
		t.Fatalf("scroll reset during update: %v", f.viewport)
	}
}

func TestNativeGridWidgetFirstColumnAndRowInsertion(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.rows, f.cols = 0, 0
	f.tt.Frame()
	if err := f.tt.Click(tr("表格操作", "Grid actions")); err != nil {
		t.Fatal(err)
	}
	if err := f.tt.ChooseMenuItem(tr("在右侧插入列", "Insert column right")); err != nil {
		t.Fatal(err)
	}
	f.want(t, `sheet grid.insertColumn {"position":"after"}`)
}

func TestNativeGridWidgetHeaderOnlyScrollAndMenu(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.rows = 0
	f.node.Events = []string{"grid.insertColumn", "grid.renameColumn"}
	f.tt.Frame()
	f.tt.Scroll(200, 120, 2000, 0)
	f.tt.Frame()
	if f.viewport[1] < 8 {
		t.Fatalf("cannot reach later headers %v", f.viewport)
	}
	col := fmt.Sprint("Field ", f.viewport[1]+2)
	if err := f.tt.RightClick(col); err != nil {
		t.Fatal(err)
	}
	if err := f.tt.ChooseMenuItem(tr("重命名列", "Rename column")); err != nil {
		t.Fatal(err)
	}
	f.tt.Type("ID")
	f.tt.Key(0, ui.KeyEnter)
	f.want(t, fmt.Sprintf(`sheet grid.renameColumn {"columnId":"f%d","title":"ID"}`, f.viewport[1]+9))
}

func TestNativeGridWidgetNarrowEditorAndLongMultilineValue(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.tt.SetSize(280, 280)
	f.tt.SetDark(true)
	f.tt.Frame()
	label := tr("单元格值", "Cell value")
	r, ok := f.tt.Find(label)
	if !ok || r.W < 80 || r.X+r.W > 280 {
		t.Fatalf("raw value hidden in a narrow pane: %+v", r)
	}
	if err := f.tt.Click(label); err != nil {
		t.Fatal(err)
	}
	f.tt.Command("selectAll")
	raw := "001\n" + strings.Repeat("上海", 180) + "\n000"
	f.tt.Type(raw)
	f.tt.Scroll(150, 200, 800, 4200)
	f.tt.Command("selectAll")
	f.tt.Command("copy")
	if f.tt.Clipboard() != raw {
		t.Fatalf("scroll or preview altered editor contents: %q", f.tt.Clipboard())
	}
	if pending, err := f.widget.Flush(f.emit); !pending || err != nil {
		t.Fatalf("flush: %v %v", pending, err)
	}
	if len(f.actions) != 1 || !strings.Contains(f.actions[0], `"rowId":"r700000","columnId":"f8"`) || !strings.Contains(f.actions[0], strings.Repeat("上海", 180)) {
		t.Fatalf("truncated or misdirected edit: %v", f.actions)
	}
}

func TestNativeGridWidgetBlankCellStaysText(t *testing.T) {
	t.Parallel()
	f := widgetGridPane(640, 360, true)
	f.tt.Key(0, ui.KeyRight)
	f.tt.Type("=not-a-formula")
	f.tt.Key(0, ui.KeyEnter)
	f.want(t, `sheet grid.edit {"edits":[{"rowId":"r700000","columnId":"f9","kind":"text","value":"=not-a-formula"}]}`)
}

// The headless renderer with an in-memory provider. Excludes RPC latency
// and page decoding so a renderer regression can be isolated.
func BenchmarkNativeGridWidgetSparse(b *testing.B) {
	var samples [240]time.Duration
	var first time.Duration
	for b.Loop() {
		start := time.Now()
		f := widgetGridPane(1024, 640, true)
		first += time.Since(start)
		for i := range samples {
			start = time.Now()
			f.tt.Scroll(450, 350, 29, 117)
			samples[i] = time.Since(start)
		}
		if f.viewport[0] < 900 || f.viewport[1] < 40 {
			b.Fatalf("lost scroll: %v", f.viewport)
		}
	}
	slices.Sort(samples[:])
	b.ReportMetric(float64(first)/float64(b.N)/1e6, "ms/first")
	b.ReportMetric(float64(samples[227])/1e6, "ms/p95")
	b.ReportMetric(float64(samples[239])/1e6, "ms/max")
}

func TestNativeGridWidgetBurstBeforeRawEditorTakesFocus(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	// Consecutive key events may be delivered before MyGo builds the
	// replacement text editor and moves the keyboard focus to it.
	for _, s := range []string{"0", "0", "3", "中文"} {
		if !f.widget.input(ui.InputEvent{Kind: ui.InputText, Text: s}, ui.Services{}) {
			t.Fatal("input not captured")
		}
	}
	f.tt.Frame()
	if _, err := f.widget.Flush(f.emit); err != nil {
		t.Fatal(err)
	}
	f.want(t, `sheet grid.edit {"edits":[{"rowId":"r700000","columnId":"f8","kind":"formula","value":"003中文"}]}`)
}

func TestNativeGridWidgetFocusAfterSave(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.tt.Type("fresh")
	f.tt.Frame()
	if !f.tt.Focused(tr("单元格值", "Cell value")) {
		t.Fatal("draft editor did not get focus")
	}
	if pending, err := f.widget.Flush(f.emit); !pending || err != nil {
		t.Fatalf("save: %v %v", pending, err)
	}
	f.busy = true
	f.tt.Frame()
	f.widget.Resolve(nil)
	f.rev++
	f.busy = false
	f.tt.Frame()
	f.tt.Key(0, ui.KeyRight)
	if f.widget.cursor.col != 1 || !f.focused {
		t.Fatalf("save lost keyboard focus: %+v", f.widget.cursor)
	}
}
func TestNativeGridWidgetSaveDoesNotStealFilterFocus(t *testing.T) {
	t.Parallel()
	f := newWidgetGridFixture()
	f.tt.Type("fresh")
	f.tt.Frame()
	if err := f.tt.Click(tr("筛选", "Filter")); err != nil {
		t.Fatal(err)
	}
	f.widget.Resolve(nil)
	f.rev++
	f.tt.Frame()
	if !f.tt.Focused(tr("筛选", "Filter")) {
		t.Fatal("save stole focus from the filter")
	}
}

func TestNativeGridWidgetInCompoundSurface(t *testing.T) {
	t.Parallel()
	h := newPageHarness(t, func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) { return fixturePage(q, 100, 6), nil })
	grid := gp.Node{ID: "data", Type: "grid", Props: gp.NodeProps{Editable: true}, Events: []string{"grid.edit"}}
	form := gp.Node{ID: "form", Type: "column", Children: []gp.Node{
		{ID: "title", Type: "text", Props: gp.NodeProps{Text: "Inventory"}},
		{ID: "groups", Type: "tabs", Props: gp.NodeProps{Selected: "1", Items: []gp.Option{{ID: "1", Title: "Data"}, {ID: "2", Title: "Info"}}}, Events: []string{"select"}},
		grid,
	}}
	if err := gp.ValidateView(gp.ViewResult{ViewVersion: 1, Root: &form}); err != nil {
		t.Fatal(err)
	}
	v := nativeSurfaceView{pager: h.g}
	v.Focus("data")
	var events []string
	emit := func(node, typ string, payload json.RawMessage) { events = append(events, node+" "+typ) }
	tt := ui.NewTester(func(c *ui.Context) {
		p := theme.Resolve(theme.System, c.Theme().Dark)
		ui.Column(c).Fill().Children(func() { v.Render(c, p, &form, false, false, emit) })
	}, 850, 560)
	h.drain(t)
	tt.Frame()
	if !tt.HasText("Inventory") || !tt.HasText("0/c0") || !tt.HasText("Data") {
		t.Fatalf("controls missing from combined surface: %v", tt.Texts())
	}
	tt.Type("draft")
	if !v.Dirty() {
		t.Fatal("draft not tracked in combined grid")
	}
	form.Children = form.Children[:2]
	tt.Frame()
	if _, err := v.Flush(emit); err == nil || !v.Dirty() || !tt.HasText("draft") {
		t.Fatalf("removed draft lost: %v %v", err, tt.Texts())
	}
	if err := tt.Click(tr("放弃草稿", "Discard draft")); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if v.Dirty() || len(events) != 0 {
		t.Fatalf("action applied to removed grid: %v", events)
	}
}

func TestNativeGridWidgetSparseRowColors(t *testing.T) {
	t.Parallel()
	for _, dark := range []bool{false, true} {
		f := widgetGridPane(640, 360, true)
		f.tt.SetDark(dark)
		p := theme.Resolve(theme.System, dark)
		check := func(label string, want ui.Color) {
			t.Helper()
			x, y := f.center(t, label)
			got := f.tt.Image().RGBAAt(int(x), int(y))
			// The software renderer rounds premultiplied alpha to whole bytes.
			near := func(a, b uint8) bool { return max(a, b)-min(a, b) <= 1 }
			if !near(got.R, want.R) || !near(got.G, want.G) || !near(got.B, want.B) || got.A != want.A {
				t.Fatalf("dark=%v %s got %v, want %v", dark, label, got, want)
			}
		}
		stripe := p.Text.Alpha(.025).Over(p.CardBg)
		check("B1", p.CardBg)
		check("B2", stripe)
		if err := f.tt.Click("B2"); err != nil {
			t.Fatal(err)
		}
		check("B2", p.Accent.Alpha(.14).Over(p.CardBg))
		f.tt.Scroll(220, 140, gridCellWidth, 3*gridCellHeight)
		check("C5", p.CardBg)
		check("C6", stripe)
	}
}

func TestNativeGridWidgetTranslucentCardPreservesLayers(t *testing.T) {
	t.Parallel()
	var w nativeGridWidget
	p := theme.Resolve(theme.Light, false)
	p.CardBg = p.CardBg.Alpha(.5)
	paint := w.cellPaint(&p)
	if paint.stripe != p.Text.Alpha(.025) || paint.selection != p.Accent.Alpha(.14) {
		t.Fatal("translucent grid must blend with the actual backdrop")
	}
}
