package ui

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/dap"
	"gode/internal/engine"
	"gode/internal/theme"
)

func waitCondition(t *testing.T, timeout time.Duration, desc string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestBreakpointsModalM1ControlsAndSpecEditing(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/bpm1\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {\n\tx := 1\n\ty := x + 1\n\tz := y + 1\n\tw := z + 1\n\tv := w + 1\n\t_ = v\n}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()
	mainPath := filepath.Join(ws, "main.go")
	for _, line := range []int{5, 9} {
		if _, err := eng.ToggleBreakpoint(ctx, mainPath, line, "", "user"); err != nil {
			t.Fatal(err)
		}
	}

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	tt := ui.NewTester(app.view, 1280, 820)
	app.openBreakpointsModal()
	tt.Frame()

	// Select main.go:9 first, then toggle main.go:5's enable checkbox without losing selection on line 9.
	if err := tt.Click("main.go:9"); err != nil {
		t.Fatalf("Click main.go:9: %v (texts=%v)", err, tt.Texts())
	}
	tt.Frame()
	if app.bpCondKey != mainPath+":9" {
		t.Fatalf("expected selection on line 9, got %q", app.bpCondKey)
	}

	if err := tt.Click("启用/禁用断点 main.go:5"); err != nil {
		t.Fatalf("Click enable checkbox for line 5: %v", err)
	}
	tt.Frame()
	if app.bpCondKey != mainPath+":9" {
		t.Fatalf("toggling line 5 checkbox must not steal selection from line 9, got %q", app.bpCondKey)
	}
	bps, _ := eng.ListBreakpoints(ctx)
	byLine := map[int]engine.Breakpoint{}
	for _, bp := range bps {
		byLine[bp.Line] = bp
	}
	if byLine[5].IsEnabled() || !byLine[9].IsEnabled() {
		t.Fatalf("expected line 5 disabled and line 9 enabled, got line5=%v line9=%v", byLine[5].IsEnabled(), byLine[9].IsEnabled())
	}

	// Re-enable line 5 via checkbox.
	if err := tt.Click("启用/禁用断点 main.go:5"); err != nil {
		t.Fatalf("re-enable line 5 checkbox: %v", err)
	}
	tt.Frame()
	bps, _ = eng.ListBreakpoints(ctx)
	for _, bp := range bps {
		if bp.Line == 5 && !bp.IsEnabled() {
			t.Fatalf("expected line 5 re-enabled after second checkbox click")
		}
	}

	// Toggle Mute All on and off.
	if err := tt.Click("静音全部断点 (Mute All)"); err != nil {
		t.Fatalf("Click Mute All: %v", err)
	}
	waitCondition(t, 2*time.Second, "BreakpointsMuted=true", func() bool {
		return eng.BreakpointsMuted()
	})
	tt.Frame()
	if !tt.HasText("已全局静音") {
		t.Fatalf("expected muted status indicator in Breakpoints modal")
	}
	if err := tt.Click("静音全部断点 (Mute All)"); err != nil {
		t.Fatalf("Click Mute All (unmute): %v", err)
	}
	waitCondition(t, 2*time.Second, "BreakpointsMuted=false", func() bool {
		return !eng.BreakpointsMuted()
	})
	tt.Frame()

	// Toggle Break on Panic on and off.
	if err := tt.Click("在 Panic 时中断 (Break on Panic)"); err != nil {
		t.Fatalf("Click Break on Panic: %v", err)
	}
	wantPanic := []string{"runtime-fatal-throw", "unrecovered-panic"}
	waitCondition(t, 2*time.Second, "panic exception filters enabled", func() bool {
		return slices.Equal(eng.ExceptionBreakFilters(), wantPanic)
	})
	tt.Frame()
	if err := tt.Click("在 Panic 时中断 (Break on Panic)"); err != nil {
		t.Fatalf("Click Break on Panic (disable): %v", err)
	}
	waitCondition(t, 2*time.Second, "panic exception filters cleared", func() bool {
		return len(eng.ExceptionBreakFilters()) == 0
	})
	tt.Frame()

	// Edit Condition + HitCondition + LogMessage on line 9 and apply.
	app.bpCondInput = "x > 5"
	app.bpHitCondInput = ">= 3"
	app.bpLogMsgInput = "hit x={x}"
	tt.Frame()
	if err := tt.Click("保存断点配置"); err != nil {
		t.Fatalf("Click 保存断点配置: %v", err)
	}
	tt.Frame()

	bps, _ = eng.ListBreakpoints(ctx)
	byLine = map[int]engine.Breakpoint{}
	for _, bp := range bps {
		byLine[bp.Line] = bp
	}
	bp9 := byLine[9]
	if bp9.Condition != "x > 5" || bp9.HitCondition != ">= 3" || bp9.LogMessage != "hit x={x}" {
		t.Fatalf("unexpected saved breakpoint spec on line 9: %+v", bp9)
	}
	if !tt.HasText("LOG") || !tt.HasText("#") || !tt.HasText("?") {
		t.Fatalf("expected LOG, #, and ? pills for configured breakpoint, texts=%v", tt.Texts())
	}

	// Switching to line 5 and back to line 9 reloads all 3 inputs accurately.
	if err := tt.Click("main.go:5"); err != nil {
		t.Fatalf("Click main.go:5: %v", err)
	}
	tt.Frame()
	if app.bpCondInput != "" || app.bpHitCondInput != "" || app.bpLogMsgInput != "" {
		t.Fatalf("expected empty inputs on line 5, got (%q, %q, %q)", app.bpCondInput, app.bpHitCondInput, app.bpLogMsgInput)
	}
	if err := tt.Click("main.go:9"); err != nil {
		t.Fatalf("Click main.go:9 reload: %v", err)
	}
	tt.Frame()
	if app.bpCondInput != "x > 5" || app.bpHitCondInput != ">= 3" || app.bpLogMsgInput != "hit x={x}" {
		t.Fatalf("expected reloaded inputs on line 9, got (%q, %q, %q)", app.bpCondInput, app.bpHitCondInput, app.bpLogMsgInput)
	}
}

func TestDebugPanelM1WatchToolbarMuteAndSetVariableUI(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/dbgm1\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {\n\tcount := 7\n\t_ = count\n}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()
	mainPath := filepath.Join(ws, "main.go")
	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")
	app.showBottom = true
	app.bottomTab = bottomDebug
	app.debugSubTab = "debugger"

	p := theme.Resolve(theme.Dark, true)
	curSnap := &dap.Snapshot{
		State:       "paused",
		StopReason:  "breakpoint",
		Mode:        "debug",
		Program:     ".",
		CurrentPath: mainPath,
		CurrentLine: 4,
		Stack: []dap.StackFrame{
			{ID: 1, Name: "main.main", Path: mainPath, RelPath: "main.go", Line: 4},
		},
		Variables: []dap.Variable{
			{Name: "user", Value: `User{Name: "alice"}`, Type: "User", EvaluateName: "user", Ref: 200, ParentRef: 100},
			{Name: "count", Value: "7", Type: "int", EvaluateName: "count", ParentRef: 100},
			{Name: "~r0", Value: "nil", Type: "error", ParentRef: 100},
		},
	}

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.debugPanelView(c, p, curSnap)
		})
	}, 1180, 520)
	tt.Frame()

	// 1. Quick Mute Breakpoints toggle right in debug toolbar.
	if err := tt.Click("静音断点"); err != nil {
		t.Fatalf("Click toolbar 静音断点: %v (texts=%v)", err, tt.Texts())
	}
	waitCondition(t, 2*time.Second, "toolbar mute on", func() bool { return eng.BreakpointsMuted() })
	tt.Frame()
	if err := tt.Click("静音断点"); err != nil {
		t.Fatalf("Click toolbar 静音断点 (unmute): %v", err)
	}
	waitCondition(t, 2*time.Second, "toolbar mute off", func() bool { return !eng.BreakpointsMuted() })
	tt.Frame()

	// 2. Add a watch expression via the Watch header input + button and verify rendered value from dbg.Watches.
	app.dbgWatchAddInput = "len(items)"
	tt.Frame()
	if err := tt.Click("添加 Watch 表达式"); err != nil {
		t.Fatalf("Click add watch button: %v", err)
	}
	waitCondition(t, 2*time.Second, "watch added to engine", func() bool {
		ws, _ := eng.DebugWatches(ctx)
		return slices.Equal(ws, []string{"len(items)"})
	})
	if app.dbgWatchAddInput != "" {
		t.Fatalf("expected dbgWatchAddInput cleared after add, got %q", app.dbgWatchAddInput)
	}

	curSnap.Watches = []dap.Variable{
		{Name: "len(items)", Value: "42", Type: "int", EvaluateName: "len(items)", Ref: 300},
	}
	app.varChildren[300] = []dap.Variable{
		{Name: "cap", Value: "64", Type: "int", EvaluateName: "cap(items)", ParentRef: 300},
	}
	tt.Frame()
	if !tt.HasText("Watch (1)") || !tt.HasText("len(items)") || !tt.HasText("42") {
		t.Fatalf("expected rendered watch header and evaluated value, texts=%v", tt.Texts())
	}

	// Expanding a compound watch reuses the recursive drawVar child tree.
	if err := tt.Click("len(items)"); err != nil {
		t.Fatalf("Click expandable watch row: %v", err)
	}
	tt.Frame()
	if !app.expandedVars[300] || !tt.HasText("cap") || !tt.HasText("64") {
		t.Fatalf("expected expanded watch child fields via drawVar, expanded=%v texts=%v", app.expandedVars[300], tt.Texts())
	}

	// Double-clicking a watch row opens the full value inspector modal.
	if r, ok := tt.Find("42"); !ok {
		t.Fatalf("expected watch value 42 in layout")
	} else {
		cx, cy := r.X+r.W/2, r.Y+r.H/2
		tt.ClickAt(cx, cy)
		tt.ClickAt(cx, cy)
		tt.Frame()
		if !app.debugVarModal.open || app.debugVarModal.name != "len(items)" {
			t.Fatalf("expected double-clicking watch row to open debugVarModal for len(items), got open=%v name=%q",
				app.debugVarModal.open, app.debugVarModal.name)
		}
		app.debugVarModal.open = false
		tt.Frame()
	}

	// Edit watch expression via context menu (cancel, then update).
	if err := tt.RightClick("len(items)"); err != nil {
		t.Fatalf("RightClick watch row: %v", err)
	}
	if err := tt.ChooseMenuItem("编辑表达式 (Edit)"); err != nil {
		t.Fatalf("ChooseMenuItem 编辑表达式 (Edit) (menu=%v): %v", tt.Menu(), err)
	}
	tt.Frame()
	if !app.dbgWatchEditActive || app.dbgWatchEditIdx != 0 || app.dbgWatchEditInput != "len(items)" {
		t.Fatalf("unexpected watch edit state: active=%v idx=%d input=%q", app.dbgWatchEditActive, app.dbgWatchEditIdx, app.dbgWatchEditInput)
	}
	if err := tt.Click("取消编辑 Watch"); err != nil {
		t.Fatalf("Click cancel watch edit: %v", err)
	}
	tt.Frame()
	if app.dbgWatchEditActive {
		t.Fatalf("expected watch edit canceled")
	}

	if err := tt.RightClick("len(items)"); err != nil {
		t.Fatalf("RightClick watch row (edit save): %v", err)
	}
	if err := tt.ChooseMenuItem("编辑表达式 (Edit)"); err != nil {
		t.Fatalf("ChooseMenuItem edit (2): %v", err)
	}
	tt.Frame()
	app.dbgWatchEditInput = "cap(items)"
	tt.Frame()
	if err := tt.Click("保存 Watch 表达式"); err != nil {
		t.Fatalf("Click save watch edit: %v", err)
	}
	waitCondition(t, 2*time.Second, "watch updated to cap(items)", func() bool {
		ws, _ := eng.DebugWatches(ctx)
		return slices.Equal(ws, []string{"cap(items)"})
	})

	// Remove watch via context menu.
	curSnap.Watches = []dap.Variable{
		{Name: "cap(items)", Value: "64", Type: "int", EvaluateName: "cap(items)"},
	}
	tt.Frame()
	if err := tt.RightClick("cap(items)"); err != nil {
		t.Fatalf("RightClick updated watch row: %v", err)
	}
	if err := tt.ChooseMenuItem("移除 Watch"); err != nil {
		t.Fatalf("ChooseMenuItem 移除 Watch (menu=%v): %v", tt.Menu(), err)
	}
	waitCondition(t, 2*time.Second, "watch removed", func() bool {
		ws, _ := eng.DebugWatches(ctx)
		return len(ws) == 0
	})
	tt.Frame()
	if !tt.HasText("Watch (0)") {
		t.Fatalf("expected Watch (0) after removal, texts=%v", tt.Texts())
	}

	// 3. Trigger "加入 Watch" from Variable ContextMenu (expands collapsed Watch section too).
	app.dbgWatchCollapsed = true
	tt.Frame()
	if err := tt.RightClick("user"); err != nil {
		t.Fatalf("RightClick variable user: %v", err)
	}
	if err := tt.ChooseMenuItem("加入 Watch"); err != nil {
		t.Fatalf("ChooseMenuItem 加入 Watch (menu=%v): %v", tt.Menu(), err)
	}
	tt.Frame()
	waitCondition(t, 2*time.Second, "variable added to watch", func() bool {
		ws, _ := eng.DebugWatches(ctx)
		return slices.Equal(ws, []string{"user"})
	})
	if app.dbgWatchCollapsed {
		t.Fatalf("expected Watch section auto-expanded after 加入 Watch")
	}

	// Adding the watch runs asynchronously. Render the confirmed engine
	// state before the tester looks up the updated header in the last frame.
	tt.Frame()
	if err := tt.Click("Watch (1)"); err != nil {
		t.Fatalf("Click Watch (1) collapse: %v", err)
	}
	tt.Frame()
	if !app.dbgWatchCollapsed {
		t.Fatalf("expected Watch section collapsed after header click")
	}
	if err := tt.Click("Watch (1)"); err != nil {
		t.Fatalf("Click Watch (1) expand: %v", err)
	}
	tt.Frame()
	if app.dbgWatchCollapsed {
		t.Fatalf("expected Watch section expanded after second header click")
	}

	// 4. Return value (~r0) must disable "修改值 (Set Value)", while local variable "count" activates inline editor cleanly.
	if err := tt.RightClick("~r0"); err != nil {
		t.Fatalf("RightClick return value ~r0: %v", err)
	}
	if err := tt.ChooseMenuItem("修改值 (Set Value)"); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected 修改值 (Set Value) disabled for return value ~r0, got err=%v", err)
	}
	tt.CloseMenu()
	tt.Frame()

	if err := tt.RightClick("count"); err != nil {
		t.Fatalf("RightClick variable count: %v", err)
	}
	if err := tt.ChooseMenuItem("修改值 (Set Value)"); err != nil {
		t.Fatalf("ChooseMenuItem 修改值 (Set Value) (menu=%v): %v", tt.Menu(), err)
	}
	tt.Frame()
	if app.dbgEditVarKey != "var-1-count" || app.dbgEditVarParentRef != 100 || app.dbgEditVarName != "count" || app.dbgEditVarInput != "7" {
		t.Fatalf("unexpected inline edit state: key=%q parentRef=%d name=%q input=%q",
			app.dbgEditVarKey, app.dbgEditVarParentRef, app.dbgEditVarName, app.dbgEditVarInput)
	}
	if app.dbgEditVarFocusPending {
		t.Fatalf("expected dbgEditVarFocusPending consumed on first rendered edit frame")
	}

	// Escape cancels inline value edit cleanly.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.dbgEditVarKey != "" {
		t.Fatalf("expected Esc to cancel inline value edit, key=%q", app.dbgEditVarKey)
	}

	// Re-open inline edit, change value, and submit via confirm button.
	if err := tt.RightClick("count"); err != nil {
		t.Fatalf("RightClick variable count (submit): %v", err)
	}
	if err := tt.ChooseMenuItem("修改值 (Set Value)"); err != nil {
		t.Fatalf("ChooseMenuItem 修改值 (Set Value) (2): %v", err)
	}
	tt.Frame()
	app.dbgEditVarInput = "99"
	tt.Frame()
	if err := tt.Click("确认修改值"); err != nil {
		t.Fatalf("Click 确认修改值: %v", err)
	}
	tt.Frame()
	if app.dbgEditVarKey != "" {
		t.Fatalf("expected inline value edit closed after confirm click, key=%q", app.dbgEditVarKey)
	}
}

func TestBreakpointsModalPanicFilterLegacyAndErrorToast(t *testing.T) {
	// 1. hasPanicBreakFilter recognizes real Delve IDs and legacy runtime.fatalpanic alias.
	if !hasPanicBreakFilter([]string{"runtime-fatal-throw"}) {
		t.Fatal("expected runtime-fatal-throw to enable panic break filter")
	}
	if !hasPanicBreakFilter([]string{"unrecovered-panic"}) {
		t.Fatal("expected unrecovered-panic to enable panic break filter")
	}
	if !hasPanicBreakFilter([]string{"runtime.fatalpanic"}) {
		t.Fatal("expected legacy runtime.fatalpanic alias to be recognized")
	}
	if hasPanicBreakFilter(nil) || hasPanicBreakFilter([]string{"other-filter"}) {
		t.Fatal("unexpected panic break filter match for empty/unrelated filters")
	}

	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/bperr\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {\n\tx := 1\n\t_ = x\n}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()
	mainPath := filepath.Join(ws, "main.go")
	if _, err := eng.ToggleBreakpoint(ctx, mainPath, 4, "", "user"); err != nil {
		t.Fatal(err)
	}
	// Seed legacy filter ID from an older session; toggling off and back on must save the real Delve filter IDs.
	if err := eng.SetExceptionBreakFilters(ctx, []string{"runtime.fatalpanic"}); err != nil {
		t.Fatal(err)
	}

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	tt := ui.NewTester(app.view, 1280, 820)
	app.openBreakpointsModal()
	tt.Frame()

	// Legacy filter is active -> first click disables it, second click enables canonical Delve filter IDs.
	if err := tt.Click("在 Panic 时中断 (Break on Panic)"); err != nil {
		t.Fatalf("Click Break on Panic (disable legacy): %v", err)
	}
	waitCondition(t, 2*time.Second, "legacy panic filter cleared", func() bool {
		return len(eng.ExceptionBreakFilters()) == 0
	})
	tt.Frame()

	if err := tt.Click("在 Panic 时中断 (Break on Panic)"); err != nil {
		t.Fatalf("Click Break on Panic (enable canonical): %v", err)
	}
	wantPanic := []string{"runtime-fatal-throw", "unrecovered-panic"}
	waitCondition(t, 2*time.Second, "canonical panic filters enabled", func() bool {
		return slices.Equal(eng.ExceptionBreakFilters(), wantPanic)
	})
	tt.Frame()

	// 2. When UpdateBreakpointSpec fails (e.g. unverified condition/hitCondition/logMessage from Delve),
	// breakpointsModal MUST show an error toast and NEVER a green success toast.
	prevUpdate := updateBreakpointSpecFunc
	t.Cleanup(func() { updateBreakpointSpecFunc = prevUpdate })
	updateBreakpointSpecFunc = func(_ *engine.Engine, _ string, _ int, _ *bool, _, _, _ string) error {
		return errors.New("breakpoint unverified: invalid condition syntax")
	}

	app.pendingToasts = nil
	app.bpCondInput = "x ==="
	tt.Frame()
	if err := tt.Click("保存断点配置"); err != nil {
		t.Fatalf("Click 保存断点配置 (error path): %v", err)
	}
	tt.Frame()
	if !tt.HasText("更新断点配置失败") || !tt.HasText("invalid condition syntax") {
		t.Fatalf("expected rendered error toast with Delve validation message, texts=%v", tt.Texts())
	}
	if tt.HasText("已保存断点配置") {
		t.Fatalf("unexpected green success toast when UpdateBreakpointSpec failed, texts=%v", tt.Texts())
	}
	logs := eng.Logs()
	foundErrLog := false
	for _, entry := range logs {
		if entry.Level == "error" && entry.Title == "更新断点配置失败" && strings.Contains(entry.Detail, "invalid condition syntax") {
			foundErrLog = true
			break
		}
	}
	if !foundErrLog {
		t.Fatalf("expected error toast logged with level=error, got logs=%+v", logs)
	}

	// Restoring real UpdateBreakpointSpec emits a success toast on valid save.
	updateBreakpointSpecFunc = prevUpdate
	app.pendingToasts = nil
	app.bpCondInput = "x > 0"
	tt.Frame()
	if err := tt.Click("保存断点配置"); err != nil {
		t.Fatalf("Click 保存断点配置 (success path): %v", err)
	}
	tt.Frame()
	if !tt.HasText("已保存断点配置") {
		t.Fatalf("expected rendered success toast after valid breakpoint save, texts=%v", tt.Texts())
	}
}

func TestDebugPanelVarTreePreservesExpansionAcrossSetVariableAndResetsOnAsyncStop(t *testing.T) {
	ws := writeWorkspace(t, map[string]string{
		"go.mod":     "module example.com/dbgvars\n\ngo 1.24\n",
		"main.go":    "package main\n\nfunc main() {}\n",
		"handler.go": "package main\n\nfunc handleOrder() {}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")
	app.showBottom = true
	app.bottomTab = bottomDebug
	app.debugSubTab = "debugger"

	mainPath := filepath.Join(ws, "main.go")
	handlerPath := filepath.Join(ws, "handler.go")

	var (
		mu              sync.Mutex
		expandResponses = map[int][]dap.Variable{
			2001: {
				{Name: "TLS", Value: "TLSConfig{Port: 8080}", Type: "TLSConfig", EvaluateName: "cfg.TLS", Ref: 2002, ParentRef: 2001},
			},
			2002: {
				{Name: "Port", Value: "8080", Type: "int", EvaluateName: "cfg.TLS.Port", ParentRef: 2002},
			},
			1001: {
				{Name: "Email", Value: `"alice@example.com"`, Type: "string", EvaluateName: "user.Email", ParentRef: 1001},
			},
		}
		expandedCalls []int
		uiCallbacks   = make(chan func(), 32)
	)

	prevExpand := debugExpandVariableFunc
	prevPost := debugPostUIFunc
	t.Cleanup(func() {
		debugExpandVariableFunc = prevExpand
		debugPostUIFunc = prevPost
	})
	debugExpandVariableFunc = func(_ context.Context, _ *engine.Engine, ref int) ([]dap.Variable, error) {
		mu.Lock()
		defer mu.Unlock()
		expandedCalls = append(expandedCalls, ref)
		children := expandResponses[ref]
		return slices.Clone(children), nil
	}
	debugPostUIFunc = func(_ *App, fn func()) {
		uiCallbacks <- fn
	}

	drainUI := func(wantCount int) {
		t.Helper()
		for i := 0; i < wantCount; i++ {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for async UI callback %d/%d", i+1, wantCount)
			}
		}
	}

	p := theme.Resolve(theme.Dark, true)
	curSnap := &dap.Snapshot{
		State:           "paused",
		StopReason:      "breakpoint",
		Mode:            "debug",
		Program:         ".",
		StoppedThreadID: 1,
		ActiveFrameID:   100,
		CurrentPath:     mainPath,
		CurrentLine:     20,
		Stack: []dap.StackFrame{
			{ID: 100, Name: "main.main", Path: mainPath, RelPath: "main.go", Line: 20},
		},
		Variables: []dap.Variable{
			{Name: "cfg", Value: "Config{Port: 8080}", Type: "Config", EvaluateName: "cfg", Ref: 2001, ParentRef: 1000},
			{Name: "user", Value: `User{Email: "alice@example.com"}`, Type: "User", EvaluateName: "user", Ref: 1001, ParentRef: 1000},
		},
	}

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.debugPanelView(c, p, curSnap)
		})
	}, 1180, 560)
	tt.Frame()

	// Part A: Expand nested cfg -> TLS -> Port, then simulate SetVariable reallocating Delve Ref IDs (2001->3001, 2002->3002).
	if err := tt.Click("cfg"); err != nil {
		t.Fatalf("Click cfg: %v", err)
	}
	tt.Frame()
	drainUI(1)
	tt.Frame()
	if !tt.HasText("TLS") || !app.expandedVars[2001] {
		t.Fatalf("expected cfg expanded showing TLS, expanded=%v texts=%v", app.expandedVars, tt.Texts())
	}

	if err := tt.Click("TLS"); err != nil {
		t.Fatalf("Click TLS: %v", err)
	}
	tt.Frame()
	drainUI(1)
	tt.Frame()
	if !tt.HasText("Port") || !tt.HasText("8080") || !app.expandedVars[2002] {
		t.Fatalf("expected TLS expanded showing Port=8080, expanded=%v texts=%v", app.expandedVars, tt.Texts())
	}

	// Simulate SetVariable response refreshing dbg.Variables with brand-new Delve handles 3000/3001/3002.
	mu.Lock()
	expandResponses[3001] = []dap.Variable{
		{Name: "TLS", Value: "TLSConfig{Port: 9090}", Type: "TLSConfig", EvaluateName: "cfg.TLS", Ref: 3002, ParentRef: 3001},
	}
	expandResponses[3002] = []dap.Variable{
		{Name: "Port", Value: "9090", Type: "int", EvaluateName: "cfg.TLS.Port", ParentRef: 3002},
	}
	mu.Unlock()

	curSnap = &dap.Snapshot{
		State:           "paused",
		StopReason:      "breakpoint",
		Mode:            "debug",
		Program:         ".",
		StoppedThreadID: 1,
		ActiveFrameID:   100,
		CurrentPath:     mainPath,
		CurrentLine:     20,
		Stack: []dap.StackFrame{
			{ID: 100, Name: "main.main", Path: mainPath, RelPath: "main.go", Line: 20},
		},
		Variables: []dap.Variable{
			{Name: "cfg", Value: "Config{Port: 9090}", Type: "Config", EvaluateName: "cfg", Ref: 3001, ParentRef: 3000},
			{Name: "user", Value: `User{Email: "alice@example.com"}`, Type: "User", EvaluateName: "user", Ref: 1001, ParentRef: 3000},
		},
	}
	tt.Frame() // detects rootVarSig change, preserves path expansion, triggers fetch for new ref 3001
	drainUI(1)
	tt.Frame() // renders TLS with new ref 3002, automatically triggers fetch for 3002
	drainUI(1)
	tt.Frame()

	if !app.expandedVars[3001] || !app.expandedVars[3002] {
		t.Fatalf("expected nested cfg/TLS to stay expanded under new refs 3001/3002 after SetVariable, got %v", app.expandedVars)
	}
	if _, stale := app.varChildren[2001]; stale {
		t.Fatalf("expected old ref 2001 evicted from varChildren after SetVariable refresh")
	}
	if !tt.HasText("Port") || !tt.HasText("9090") || tt.HasText("8080") {
		t.Fatalf("expected refreshed nested value Port=9090 without collapsing tree, texts=%v", tt.Texts())
	}

	// Part B: Expand user (Ref: 1001), then simulate an async stop (e.g. MCP step / breakpoint hit
	// in another function) WITHOUT clicking any UI Step/Continue button, where Delve resets handles to 1001!
	if err := tt.Click("user"); err != nil {
		t.Fatalf("Click user: %v", err)
	}
	tt.Frame()
	drainUI(1)
	tt.Frame()
	if !tt.HasText("Email") || !tt.HasText(`"alice@example.com"`) {
		t.Fatalf("expected user expanded with Email before async stop, texts=%v", tt.Texts())
	}
	genBeforeStop := app.debugVarState().varGen

	curSnap = &dap.Snapshot{
		State:           "paused",
		StopReason:      "breakpoint",
		Mode:            "debug",
		Program:         ".",
		StoppedThreadID: 2,
		ActiveFrameID:   200,
		CurrentPath:     handlerPath,
		CurrentLine:     42,
		Stack: []dap.StackFrame{
			{ID: 200, Name: "main.handleOrder", Path: handlerPath, RelPath: "handler.go", Line: 42},
		},
		Variables: []dap.Variable{
			// Exact same Delve handle ID 1001 reused on the new stop!
			{Name: "order", Value: "Order{ID: 77}", Type: "Order", EvaluateName: "order", Ref: 1001, ParentRef: 1000},
		},
	}
	tt.Frame()

	if len(app.varChildren) != 0 {
		t.Fatalf("expected varChildren cleared on async stop change, got %+v", app.varChildren)
	}
	if app.expandedVars[1001] {
		t.Fatalf("expected unrelated variable 'order' with reused Ref=1001 to stay collapsed")
	}
	if tt.HasText("Email") || tt.HasText(`"alice@example.com"`) {
		t.Fatalf("stale children from previous stop collided onto reused Ref=1001, texts=%v", tt.Texts())
	}

	// Late async response from the previous stop generation must be ignored cleanly.
	app.applyDebugVarChildren(1001, genBeforeStop, []dap.Variable{
		{Name: "StaleField", Value: "stale", ParentRef: 1001},
	}, nil)
	if _, exists := app.varChildren[1001]; exists {
		t.Fatalf("stale applyDebugVarChildren from old varGen must be discarded")
	}

	// Part C: Returning/stepping within main.main at a new line with reused Ref=1001 clears stale
	// children and fetches fresh children for matching path "var:main.main/user".
	mu.Lock()
	expandResponses[1001] = []dap.Variable{
		{Name: "Email", Value: `"bob@example.com"`, Type: "string", EvaluateName: "user.Email", ParentRef: 1001},
	}
	mu.Unlock()

	curSnap = &dap.Snapshot{
		State:           "paused",
		StopReason:      "step",
		Mode:            "debug",
		Program:         ".",
		StoppedThreadID: 1,
		ActiveFrameID:   101,
		CurrentPath:     mainPath,
		CurrentLine:     25,
		Stack: []dap.StackFrame{
			{ID: 101, Name: "main.main", Path: mainPath, RelPath: "main.go", Line: 25},
		},
		Variables: []dap.Variable{
			{Name: "user", Value: `User{Email: "bob@example.com"}`, Type: "User", EvaluateName: "user", Ref: 1001, ParentRef: 1000},
		},
	}
	tt.Frame() // clears old cache and triggers fresh fetch for Ref=1001
	if tt.HasText(`"alice@example.com"`) {
		t.Fatalf("stale alice@example.com must not appear while refetching new stop children")
	}
	drainUI(1)
	tt.Frame()
	if !app.expandedVars[1001] || !tt.HasText(`"bob@example.com"`) {
		t.Fatalf("expected matching path var:main.main/user to refetch fresh bob@example.com, expanded=%v texts=%v", app.expandedVars, tt.Texts())
	}
}
