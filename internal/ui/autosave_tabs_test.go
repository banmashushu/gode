package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
)

func TestAutoSaveOnFocusChangeFormatsAndSaves(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	pathA := filepath.Join(ws, "alpha.go")
	pathB := filepath.Join(ws, "beta.go")
	_ = os.WriteFile(pathA, []byte("package demo\n\nfunc Alpha() {}\n"), 0o644)
	_ = os.WriteFile(pathB, []byte("package demo\n\nfunc Beta() {}\n"), 0o644)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	app.cfg.AutoSaveMode = "onFocusChange"
	app.cfg.FmtOnSave = true
	app.cfg.FmtOnAutoSave = true
	app.cfg.SetFormatter("go", "gofmt")
	app.persistSettings()

	app.openFileTab(pathA)
	tabA := app.currentTab()
	if tabA == nil {
		t.Fatalf("expected active tab alpha.go")
	}

	// Write unformatted Go into alpha.go buffer (dirty).
	unformatted := "package demo\n\nfunc   Alpha(x   int)int{\nreturn x\n}\n"
	tabA.doc.Buffer.EditRemote(editor.Edit{Start: 0, End: tabA.doc.Buffer.Len(), Text: unformatted})
	if !tabA.doc.Buffer.Modified() {
		t.Fatalf("expected alpha.go buffer to be modified")
	}

	// Switching to beta.go should auto-format & auto-save alpha.go on focus change!
	app.openFileTab(pathB)

	if tabA.doc.Buffer.Modified() {
		t.Fatalf("expected alpha.go to be saved after tab switch in onFocusChange mode")
	}
	diskBytes, err := os.ReadFile(pathA)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(diskBytes), "func Alpha(x int) int {") {
		t.Fatalf("expected alpha.go on disk to be formatted with gofmt, got:\n%s", string(diskBytes))
	}
}

func TestAutoSaveAfterDelayFormatsAndSaves(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	pathA := filepath.Join(ws, "delayed.go")
	_ = os.WriteFile(pathA, []byte("package demo\n\nfunc Delayed() {}\n"), 0o644)

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	app.cfg.AutoSaveMode = "afterDelay"
	app.cfg.AutoSaveDelayMs = 200
	app.cfg.FmtOnSave = true
	app.cfg.FmtOnAutoSave = true
	app.cfg.SetFormatter("go", "gofmt")
	app.persistSettings()
	defer app.stopAllTimers()

	app.openFileTab(pathA)
	tab := app.currentTab()
	tab.doc.Buffer.EditRemote(editor.Edit{
		Start: 0,
		End:   tab.doc.Buffer.Len(),
		Text:  "package demo\n\nfunc  Delayed(a int,b int)int{\nreturn a+b\n}\n",
	})
	app.scheduleLSPSync(tab.doc)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !tab.doc.Buffer.Modified() {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if tab.doc.Buffer.Modified() {
		t.Fatalf("expected delayed.go to auto-save after 200ms delay")
	}
	diskBytes, err := os.ReadFile(pathA)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(diskBytes), "func Delayed(a int, b int) int {") {
		t.Fatalf("expected delayed.go to be formatted on auto-save, got:\n%s", string(diskBytes))
	}
}

func TestTabBarAutoScrollsActiveTabIntoView(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	paths := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		p := filepath.Join(ws, fmt.Sprintf("long_service_handler_module_%02d.go", i))
		_ = os.WriteFile(p, []byte("package demo\n"), 0o644)
		paths = append(paths, p)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	for _, p := range paths {
		app.openFileTab(p)
	}

	tt := ui.NewTester(app.view, 960, 720)
	// First frames lay out all 12 overflowing tabs and auto-scroll right to the last active tab.
	for i := 0; i < 4; i++ {
		tt.Frame()
		tt.Advance(200 * time.Millisecond)
	}
	if app.tabBarScroll.MaxX <= 50 {
		t.Fatalf("expected overflowing tab strip (MaxX > 50), got MaxX=%v", app.tabBarScroll.MaxX)
	}
	if app.tabBarScroll.X <= 0 {
		t.Fatalf("expected active last tab to auto-scroll tab strip right (X > 0), got X=%v (MaxX=%v)", app.tabBarScroll.X, app.tabBarScroll.MaxX)
	}

	// Switch back to the first tab (far left) -> tab bar must auto-scroll back to X == 0!
	app.openFileTab(paths[0])
	for i := 0; i < 4; i++ {
		tt.Frame()
		tt.Advance(200 * time.Millisecond)
	}
	if app.tabBarScroll.X > 2 {
		t.Fatalf("expected activating first tab to auto-scroll tab strip back to left edge (X <= 2), got X=%v", app.tabBarScroll.X)
	}

	// Also verify the new Formatting settings page renders cleanly with zero panics.
	app.openSettings("formatting")
	tt.Frame()
	if !app.settingsOpen || app.settingsPage != "formatting" {
		t.Fatalf("expected formatting settings page to open")
	}
}

func TestTabBarCloseOverflowingTabsNeverBouncesBack(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	paths := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		p := filepath.Join(ws, fmt.Sprintf("long_service_handler_module_%02d.go", i))
		_ = os.WriteFile(p, []byte("package demo\n"), 0o644)
		paths = append(paths, p)
	}
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	app.showSidebar = false
	for _, p := range paths {
		app.openFileTab(p)
	}
	tt := ui.NewTester(app.view, 960, 720)
	stepFrames := func() {
		for i := 0; i < 4; i++ {
			tt.Frame()
			tt.Advance(100 * time.Millisecond)
		}
	}
	stepFrames()

	// 1. Opening 12 overflowing tabs must reveal the entire rightmost active tab (X == MaxX, not clipped by 48px!).
	if app.tabBarScroll.MaxX <= 50 {
		t.Fatalf("expected overflowing tab strip, got MaxX=%.1f", app.tabBarScroll.MaxX)
	}
	if app.tabBarScroll.X < app.tabBarScroll.MaxX-2 {
		t.Fatalf("expected rightmost active tab fully visible (X≈MaxX), got X=%.1f MaxX=%.1f", app.tabBarScroll.X, app.tabBarScroll.MaxX)
	}

	// 2. Active is #10 (main.go); click × on rightmost #11 (panic.go) -> must stay at right edge with zero bounce.
	app.openFileTab(paths[10])
	stepFrames()
	if r, ok := tt.Find(filepath.Base(paths[11])); !ok {
		t.Fatalf("expected rightmost tab #11 visible before closing")
	} else {
		cx, cy := r.X+r.W+12, r.Y+r.H/2
		tt.Move(cx, cy)
		tt.Frame()
		tt.ClickAt(cx, cy)
		stepFrames()
	}
	if len(app.openOrder) != 11 {
		t.Fatalf("expected 11 tabs after closing #11, got %d", len(app.openOrder))
	}
	if app.activeAbs != paths[10] {
		t.Fatalf("expected active tab to stay #10, got %s", filepath.Base(app.activeAbs))
	}
	if app.tabBarScroll.X < app.tabBarScroll.MaxX-2 {
		t.Fatalf("closing rightmost non-active tab bounced left: X=%.1f MaxX=%.1f", app.tabBarScroll.X, app.tabBarScroll.MaxX)
	}

	// 3. Click × on active rightmost #10 -> switches to adjacent #9 and stays at right edge (zero bounce!).
	if r, ok := tt.Find(filepath.Base(paths[10])); !ok {
		t.Fatalf("expected active tab #10 visible before closing")
	} else {
		cx, cy := r.X+r.W+12, r.Y+r.H/2
		tt.Move(cx, cy)
		tt.Frame()
		tt.ClickAt(cx, cy)
		stepFrames()
	}
	if len(app.openOrder) != 10 || app.activeAbs != paths[9] {
		t.Fatalf("expected 10 tabs and active #9, got len=%d active=%s", len(app.openOrder), filepath.Base(app.activeAbs))
	}
	if app.tabBarScroll.X < app.tabBarScroll.MaxX-2 {
		t.Fatalf("closing active rightmost tab bounced left: X=%.1f MaxX=%.1f", app.tabBarScroll.X, app.tabBarScroll.MaxX)
	}

	// 4. Close non-active #8 while #9 is active -> stays at right edge with zero bounce!
	if r, ok := tt.Find(filepath.Base(paths[8])); !ok {
		t.Fatalf("expected tab #8 visible before closing")
	} else {
		cx, cy := r.X+r.W+12, r.Y+r.H/2
		tt.Move(cx, cy)
		tt.Frame()
		tt.ClickAt(cx, cy)
		stepFrames()
	}
	if len(app.openOrder) != 9 || app.activeAbs != paths[9] {
		t.Fatalf("expected 9 tabs and active #9, got len=%d active=%s", len(app.openOrder), filepath.Base(app.activeAbs))
	}
	if app.tabBarScroll.X < app.tabBarScroll.MaxX-2 {
		t.Fatalf("closing middle tab bounced left: X=%.1f MaxX=%.1f", app.tabBarScroll.X, app.tabBarScroll.MaxX)
	}
}
