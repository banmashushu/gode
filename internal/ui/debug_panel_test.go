package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/dap"
	"gode/internal/engine"
	"gode/internal/theme"
)

func TestDebugPanelAllStatesRenderCleanly(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/harborlike\n\ngo 1.24\n")
	write("cmd/web/main.go", "package main\nfunc main() {}\n")
	write("cmd/worker/main.go", "package main\nfunc main() {}\n")
	write("app/service/svc.go", "package service\nfunc Run() {}\n")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	app.cfg.Locale = "zh-Hans"
	app.showBottom = true
	app.bottomTab = bottomDebug
	app.lastDebugCfg = &dap.LaunchConfig{Mode: "debug", Program: "./cmd/web"}
	app.lastDebugLabel = "./cmd/web"

	p := theme.Resolve(theme.Dark, true)
	var curSnap *dap.Snapshot
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.debugPanelView(c, p, curSnap)
		})
	}, 1080, 420)

	// 1. Idle state discovers ./cmd/web and ./cmd/worker automatically
	curSnap = &dap.Snapshot{State: "idle"}
	tt.Frame()
	if !tt.HasText("调试主程序 ./cmd/web") || !tt.HasText("调试主程序 ./cmd/worker") {
		t.Fatalf("expected discovered main package buttons in idle debug panel")
	}

	// 2. Starting state shows compiling banner & cancel button
	curSnap = &dap.Snapshot{
		State:   "starting",
		Mode:    "debug",
		Program: "./cmd/web",
		Output:  []string{"正在编译并启动 Delve (debug · ./cmd/web)..."},
	}
	tt.Frame()
	if !tt.HasText("取消启动") || !tt.HasText("正在编译并启动 ./cmd/web (debug)...") {
		t.Fatalf("expected starting banner and cancel button")
	}

	// 3. Error state shows actionable error banner + retry/copy/back buttons
	curSnap = &dap.Snapshot{
		State:   "error",
		Mode:    "debug",
		Program: "./cmd/web",
		Error:   "dap launch: Build error: undefined: Foo",
		Output:  []string{"Build Error: go build ./cmd/web", "./cmd/web/main.go:10: undefined: Foo"},
	}
	tt.Frame()
	if !tt.HasText("Delve 调试启动失败") || !tt.HasText("重新调试") || !tt.HasText("复制错误") || !tt.HasText("返回启动页") {
		t.Fatalf("expected error banner and recovery buttons in error debug state")
	}

	// 4. Exited state keeps persistent toolbar (never dead-ends the user)
	curSnap = &dap.Snapshot{
		State:   "exited",
		Mode:    "debug",
		Program: "./cmd/web",
		Output:  []string{"result: 42", "Process 1234 has exited with status 0"},
	}
	tt.Frame()
	if !tt.HasText("已退出") || !tt.HasText("重新调试") || !tt.HasText("返回启动页") || !tt.HasText("result: 42") {
		t.Fatalf("expected persistent restart toolbar and program stdout in exited debug state")
	}
}

func TestDebugSubTabsAutoSwitchANSIVirtualizationAndStackLinks(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	svcPath := filepath.Join(ws, "app", "service", "svc.go")
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svcPath, []byte("package service\n\nfunc Run() {\n\tprintln(\"hi\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	app.showBottom = true
	app.bottomTab = bottomDebug

	// 1. ANSI parser strips escape codes and splits SGR colored segments cleanly.
	p := theme.Resolve(theme.Dark, true)
	plain, segs := parseANSILine("\x1b[32mINFO\x1b[0m server listening on :8080", p)
	if plain != "INFO server listening on :8080" || strings.Contains(plain, "\x1b") {
		t.Fatalf("unexpected strip/parse plain text: %q", plain)
	}
	if len(segs) != 2 || segs[0].text != "INFO" || !segs[0].hasFg || segs[1].text != " server listening on :8080" {
		t.Fatalf("unexpected ANSI segments: %+v", segs)
	}

	// 2. extractGoSourceLoc handles relative paths, absolute paths, and key=value structured logs.
	if f, ln, ok := extractGoSourceLoc("2026-12-10 ERROR caller=app/service/svc.go:3: boom"); !ok || f != "app/service/svc.go" || ln != 3 {
		t.Fatalf("extractGoSourceLoc = (%q, %d, %v), want (app/service/svc.go, 3, true)", f, ln, ok)
	}

	// Build 3,000 log lines with ANSI + clickable stack trace on the final line.
	logs := make([]string, 3000)
	for i := range logs {
		logs[i] = fmt.Sprintf("\x1b[36m[INFO]\x1b[0m request log line %04d", i)
	}
	logs[2999] = "\x1b[31mERROR\x1b[0m panic at app/service/svc.go:3"

	var curSnap *dap.Snapshot
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.debugPanelView(c, p, curSnap)
		})
	}, 1180, 420)

	// 3. Running state defaults to full-width Console, auto-scrolls to bottom, and virtualizes off-screen rows.
	curSnap = &dap.Snapshot{
		State:   "running",
		Mode:    "debug",
		Program: "./cmd/web",
		Output:  logs,
	}
	tt.Frame()
	if app.debugSubTab != "console" {
		t.Fatalf("expected running state to default to console sub-tab, got %q", app.debugSubTab)
	}
	if !tt.HasText("panic at app/service/svc.go:3") {
		t.Fatalf("expected bottom log line to be visible via sticky-bottom follow")
	}
	if tt.HasText("request log line 0005") {
		t.Fatalf("expected off-screen top line 0005 to be virtualized (not rendered)")
	}

	// Clicking a log line with a resolved Go source reference navigates straight to that file!
	if err := tt.Click("ERROR"); err != nil {
		t.Fatalf("click stack link log line: %v", err)
	}
	tt.Frame()
	if filepath.Clean(app.activeAbs) != filepath.Clean(svcPath) {
		t.Fatalf("expected clicking stack log line to open %s, got %s", svcPath, app.activeAbs)
	}

	// Filtering narrows 3,000 lines to 1 exact match.
	app.debugConsoleQuery = "line 0777"
	tt.Frame()
	if !tt.HasText("request log line 0777") || !tt.HasText("1/3000") {
		t.Fatalf("expected filter to isolate line 0777 (1/3000)")
	}
	app.debugConsoleQuery = ""

	// 4. Hitting a breakpoint (paused) auto-switches to Debugger tab and shows Variables + Call Stack.
	curSnap = &dap.Snapshot{
		State:       "paused",
		StopReason:  "breakpoint",
		Mode:        "debug",
		Program:     "./cmd/web",
		CurrentPath: svcPath,
		CurrentLine: 3,
		Stack: []dap.StackFrame{
			{ID: 1, Name: "service.Run", Path: svcPath, RelPath: "app/service/svc.go", Line: 3},
		},
		Variables: []dap.Variable{
			{Name: "orderID", Value: "\"ORD-99\"", Type: "string"},
		},
		Output: logs,
	}
	tt.Frame()
	if app.debugSubTab != "debugger" {
		t.Fatalf("expected paused state to auto-switch to debugger sub-tab, got %q", app.debugSubTab)
	}
	if !tt.HasText("orderID") || !tt.HasText("service.Run") {
		t.Fatalf("expected Debugger tab to show variables and call stack")
	}

	// New output arriving while on Debugger shows unread badge (+2) on Console pill!
	curSnap.Output = append(append([]string(nil), logs...), "extra log A", "extra log B")
	tt.Frame()
	if !tt.HasText("+2") {
		t.Fatalf("expected unread badge +2 on Console pill while on Debugger tab")
	}

	// Clicking "并排" shows BOTH Debugger variables and Console logs side-by-side!
	if err := tt.Click("并排"); err != nil {
		t.Fatalf("click Split toggle: %v", err)
	}
	tt.Frame()
	if !app.debugSubTabSplit {
		t.Fatalf("expected debugSubTabSplit=true after clicking 并排")
	}
	if !tt.HasText("orderID") || !tt.HasText("extra log B") {
		t.Fatalf("expected Split view to render both Debugger variables and Console output (hasOrder=%v hasLogB=%v follow=%v scrollY=%.1f maxY=%.1f)",
			tt.HasText("orderID"), tt.HasText("extra log B"), app.debugConsoleFollow, app.debugConsoleScroll.Y, app.debugConsoleScroll.MaxY)
	}
}
