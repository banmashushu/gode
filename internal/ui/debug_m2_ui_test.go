package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/dap"
	"gode/internal/engine"
	"gode/internal/theme"
)

func newDebugM2TestApp(t *testing.T, files map[string]string) (*App, *engine.Engine, string) {
	t.Helper()
	if files == nil {
		files = map[string]string{
			"go.mod":  "module example.com/dbgm2\n\ngo 1.24\n",
			"main.go": "package main\n\nfunc main() {\n\tprintln(\"m2\")\n}\n",
		}
	}
	ws := writeWorkspace(t, files)
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")
	return app, eng, ws
}

func TestDebugM2ProcessPickerModalFilterAndBadges(t *testing.T) {
	t.Parallel()
	app, _, _ := newDebugM2TestApp(t, nil)
	app.procPickerOpen = true
	app.procPickerLoading = false
	app.procPickerItems = []dap.ProcessInfo{
		{
			PID:         4201,
			PPID:        1,
			Name:        "api-server",
			Cmdline:     "/work/dbgm2/bin/api-server --port=8080",
			InWorkspace: true,
			IsGo:        true,
		},
		{
			PID:         5302,
			PPID:        1,
			Name:        "worker-svc",
			Cmdline:     "/opt/bin/worker-svc --queue=orders",
			InWorkspace: false,
			IsGo:        true,
		},
		{
			PID:         6403,
			PPID:        1,
			Name:        "redis-server",
			Cmdline:     "/usr/local/bin/redis-server 127.0.0.1:6379",
			InWorkspace: false,
			IsGo:        false,
		},
	}

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Box(c).Fill().Children(func() {
			app.processPickerModal(c, p)
		})
	}, 960, 640)
	tt.Frame()

	// All 3 processes + Workspace and Go badges + manual fallback render cleanly.
	for _, want := range []string{"4201", "api-server", "Workspace", "Go", "5302", "worker-svc", "6403", "redis-server", "手动 Attach"} {
		if !tt.HasText(want) {
			t.Fatalf("expected processPickerModal to render %q, texts=%v", want, tt.Texts())
		}
	}

	// Filter by name isolates api-server and keeps Workspace & Go pills.
	app.procPickerQuery = "api-server"
	tt.Frame()
	if !tt.HasText("api-server") || !tt.HasText("Workspace") || !tt.HasText("Go") {
		t.Fatalf("expected api-server with Workspace & Go pills after name filter, texts=%v", tt.Texts())
	}
	if tt.HasText("worker-svc") || tt.HasText("redis-server") {
		t.Fatalf("expected non-matching processes filtered out, texts=%v", tt.Texts())
	}

	// Filter by PID isolates 5302 (Go only, no Workspace badge).
	app.procPickerQuery = "5302"
	tt.Frame()
	if !tt.HasText("worker-svc") || !tt.HasText("Go") {
		t.Fatalf("expected worker-svc with Go badge after PID filter, texts=%v", tt.Texts())
	}
	if tt.HasText("Workspace") || tt.HasText("api-server") || tt.HasText("redis-server") {
		t.Fatalf("expected only PID 5302 without Workspace badge, texts=%v", tt.Texts())
	}

	// Filter by cmdline isolates redis-server (neither Workspace nor Go).
	app.procPickerQuery = "6379"
	tt.Frame()
	if !tt.HasText("redis-server") {
		t.Fatalf("expected redis-server matched by cmdline, texts=%v", tt.Texts())
	}
	if tt.HasText("Workspace") || tt.HasText("Go") || tt.HasText("api-server") {
		t.Fatalf("expected redis-server without Go/Workspace badges, texts=%v", tt.Texts())
	}

	// Clicking a row sets attachPIDInput, closes the modal, and configures local attach with HideSystemGoroutines=true.
	app.procPickerQuery = "api-server"
	tt.Frame()
	if err := tt.Click("Attach PID"); err != nil {
		t.Fatalf("Click Attach PID: %v (texts=%v)", err, tt.Texts())
	}
	tt.Frame()
	if app.procPickerOpen {
		t.Fatal("expected procPickerOpen=false after clicking Attach PID")
	}
	if app.attachPIDInput != "4201" {
		t.Fatalf("attachPIDInput = %q, want 4201", app.attachPIDInput)
	}
	if app.lastDebugCfg == nil || app.lastDebugCfg.Mode != "attach" || app.lastDebugCfg.ProcessID != 4201 || !app.lastDebugCfg.ShouldHideSystemGoroutines() {
		t.Fatalf("unexpected lastDebugCfg after local process attach: %+v", app.lastDebugCfg)
	}
}

func TestDebugM2RemoteAttachModalSavesGoRemoteRunConfig(t *testing.T) {
	t.Parallel()
	app, _, ws := newDebugM2TestApp(t, nil)
	app.openRemoteAttachModal()

	if !app.remoteAttachOpen {
		t.Fatal("expected remoteAttachOpen=true after openRemoteAttachModal")
	}
	if app.remoteAttachAddr != "127.0.0.1:2345" {
		t.Fatalf("default remoteAttachAddr = %q, want 127.0.0.1:2345", app.remoteAttachAddr)
	}
	wantRoot := ws
	if resolved, err := filepath.EvalSymlinks(ws); err == nil && resolved != "" {
		wantRoot = filepath.Clean(resolved)
	}
	if wantSub := wantRoot + "=/app"; app.remoteAttachSubPaths != wantSub {
		t.Fatalf("default remoteAttachSubPaths = %q, want %q", app.remoteAttachSubPaths, wantSub)
	}

	app.remoteAttachAddr = "10.0.0.12:40000"
	app.remoteAttachSubPaths = "/local/repo=/app; /local/vendor=/go/pkg/mod"

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Box(c).Fill().Children(func() {
			app.remoteAttachModal(c, p)
		})
	}, 960, 640)
	tt.Frame()

	if !tt.HasText("dlv debug --headless --listen=:2345 --api-version=2 --accept-multiclient") {
		t.Fatalf("expected headless dlv hint in remoteAttachModal, texts=%v", tt.Texts())
	}

	if err := tt.Click("保存为运行配置"); err != nil {
		t.Fatalf("Click 保存为运行配置: %v (texts=%v)", err, tt.Texts())
	}
	tt.Frame()

	if len(app.runConfigs.Configs) != 1 {
		t.Fatalf("expected 1 saved RunConfig, got %d: %+v", len(app.runConfigs.Configs), app.runConfigs.Configs)
	}
	saved := app.runConfigs.Configs[0]
	if saved.EffectiveKind() != "go-remote" || saved.Mode != "remote" {
		t.Fatalf("unexpected saved kind/mode: %+v", saved)
	}
	if saved.RemoteAddr != "10.0.0.12:40000" {
		t.Fatalf("saved.RemoteAddr = %q, want 10.0.0.12:40000", saved.RemoteAddr)
	}
	wantMaps := []config.DebugPathMapping{
		{From: "/local/repo", To: "/app"},
		{From: "/local/vendor", To: "/go/pkg/mod"},
	}
	if !slices.Equal(saved.SubstitutePath, wantMaps) {
		t.Fatalf("saved.SubstitutePath = %+v, want %+v", saved.SubstitutePath, wantMaps)
	}
	if saved.HideSystemGoroutines == nil || !*saved.HideSystemGoroutines {
		t.Fatalf("expected HideSystemGoroutines=true by default, got %v", saved.HideSystemGoroutines)
	}
	if app.runConfigs.Active != saved.Name {
		t.Fatalf("expected active RunConfig %q, got %q", saved.Name, app.runConfigs.Active)
	}

	// Verify conversion from saved go-remote RunConfig to dap.LaunchConfig.
	lc := runConfigToLaunchConfig(saved)
	if lc.Mode != "remote" || lc.RemoteAddr != "10.0.0.12:40000" {
		t.Fatalf("unexpected LaunchConfig mode/addr: %+v", lc)
	}
	wantDAPMaps := []dap.PathMapping{
		{From: "/local/repo", To: "/app"},
		{From: "/local/vendor", To: "/go/pkg/mod"},
	}
	if !slices.Equal(lc.SubstitutePath, wantDAPMaps) {
		t.Fatalf("LaunchConfig.SubstitutePath = %+v, want %+v", lc.SubstitutePath, wantDAPMaps)
	}
	if !lc.ShouldHideSystemGoroutines() {
		t.Fatalf("expected LaunchConfig.ShouldHideSystemGoroutines()=true")
	}
}

func TestDebugM2GoroutinesFilterSearchGroupingAndDumpModal(t *testing.T) {
	t.Parallel()
	app, _, ws := newDebugM2TestApp(t, nil)
	mainPath := filepath.Join(ws, "main.go")
	app.showBottom = true
	app.bottomTab = bottomDebug
	app.debugSubTab = "debugger"

	gors := []dap.Goroutine{
		{ID: 1, Name: "main.main (at main.go:10)", Location: "main.go:10"},
		{ID: 2, Name: "main.worker (at worker.go:42)", Location: "worker.go:42"},
		{ID: 3, Name: "main.worker (at worker.go:42)", Location: "worker.go:42"},
		{ID: 4, Name: "net/http.(*conn).serve (server.go:1900)", Location: "server.go:1900"},
		{ID: 5, Name: "runtime.gcBgMarkWorker", Location: "runtime/mgc.go:1200", IsSystem: true},
		{ID: 6, Name: "internal/poll.runtime_pollWait", Location: "runtime/netpoll.go:345"},
	}
	// Add extra user goroutines (>8) to verify flat mode does not blindly truncate at 8.
	for id := 10; id <= 19; id++ {
		gors = append(gors, dap.Goroutine{
			ID:       id,
			Name:     fmt.Sprintf("main.jobRunner (at runner.go:%d)", id),
			Location: fmt.Sprintf("runner.go:%d", id),
		})
	}

	snap := &dap.Snapshot{
		State:           "paused",
		StopReason:      "breakpoint",
		Mode:            "debug",
		Program:         ".",
		StoppedThreadID: 1,
		CurrentPath:     mainPath,
		CurrentLine:     4,
		Goroutines:      gors,
		Stack: []dap.StackFrame{
			{ID: 1, Name: "main.main", Path: mainPath, RelPath: "main.go", Line: 4},
		},
	}

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.debugPanelView(c, p, snap)
		})
	}, 1220, 620)
	tt.Frame()

	// 1. Default hides system/runtime goroutines (G5 runtime.gcBgMarkWorker & G6 internal/poll.*).
	if app.dbgShowSystemGoroutines {
		t.Fatal("dbgShowSystemGoroutines must default to false")
	}
	if tt.HasText("G5") || tt.HasText("runtime.gcBgMarkWorker") || tt.HasText("G6") {
		t.Fatalf("expected runtime goroutines hidden by default, texts=%v", tt.Texts())
	}
	if !tt.HasText("Goroutines (14/16)") || !tt.HasText("G1 · main.main") || !tt.HasText("G19") {
		t.Fatalf("expected 14 visible user goroutines including G19 (>8), texts=%v", tt.Texts())
	}
	if !tt.HasText("导出 Dump") || !tt.HasText("运行时协程") {
		t.Fatalf("expected toolbar 导出 Dump and 运行时协程 controls, texts=%v", tt.Texts())
	}

	// 2. Clicking toolbar "运行时协程" toggles dbgShowSystemGoroutines=true and reveals runtime.gcBgMarkWorker.
	if err := tt.Click("运行时协程"); err != nil {
		t.Fatalf("Click 运行时协程: %v", err)
	}
	tt.Frame()
	if !app.dbgShowSystemGoroutines {
		t.Fatal("expected dbgShowSystemGoroutines=true after clicking 运行时协程")
	}
	if !tt.HasText("Goroutines (16)") || !tt.HasText("G5") {
		t.Fatalf("expected G5 runtime.gcBgMarkWorker revealed when dbgShowSystemGoroutines=true, texts=%v", tt.Texts())
	}

	// Hide system goroutines again for clean grouping/search verification.
	if err := tt.Click("运行时协程"); err != nil {
		t.Fatalf("Click 运行时协程 (hide): %v", err)
	}
	tt.Frame()

	// 3. Search filter narrows by function / location / G#.
	app.dbgGoroutineSearch = "worker"
	tt.Frame()
	if !tt.HasText("Goroutines (2/16)") || !tt.HasText("G2") || !tt.HasText("G3") {
		t.Fatalf("expected search 'worker' to match G2 and G3, texts=%v", tt.Texts())
	}
	if tt.HasText("G1 ·") || tt.HasText("G4 ·") {
		t.Fatalf("expected non-matching goroutines filtered out by search, texts=%v", tt.Texts())
	}

	// Search by G# ID.
	app.dbgGoroutineSearch = "G4"
	tt.Frame()
	if !tt.HasText("Goroutines (1/16)") || !tt.HasText("G4") {
		t.Fatalf("expected search 'G4' to isolate G4, texts=%v", tt.Texts())
	}

	// 4. Grouping by function via "分组" toggle.
	app.dbgGoroutineSearch = ""
	tt.Frame()
	if err := tt.Click("分组"); err != nil {
		t.Fatalf("Click 分组: %v (texts=%v)", err, tt.Texts())
	}
	tt.Frame()
	if !app.dbgGoroutineGrouped {
		t.Fatal("expected dbgGoroutineGrouped=true after clicking 分组")
	}
	for _, want := range []string{"main.jobRunner (10)", "main.worker (2)", "main.main (1)", "net/http.(*conn).serve (1)", "G2", "G3"} {
		if !tt.HasText(want) {
			t.Fatalf("expected grouped goroutine header/chip %q, texts=%v", want, tt.Texts())
		}
	}

	// 5. Goroutine dump modal renders dump content, supports Save Dump File and Open in New Tab.
	dumpBody := strings.Join([]string{
		"# Goroutine Dump (2 goroutines) — 2026-12-11T00:00:00Z",
		"",
		"goroutine 1 [main.main]:",
		"  main.main()",
		"    /work/main.go:10",
		"",
		"goroutine 2 [main.worker]:",
		"  main.worker()",
		"    /work/worker.go:42",
	}, "\n")
	app.dbgDumpOpen = true
	app.dbgDumpLoading = false
	app.dbgDumpTitle = "Goroutine 堆栈快照 (12:00:00)"
	app.dbgDumpContent = dumpBody

	dumpTester := ui.NewTester(func(c *ui.Context) {
		ui.Box(c).Fill().Children(func() {
			app.goroutineDumpModal(c, p)
		})
	}, 960, 640)
	dumpTester.Frame()

	for _, want := range []string{"Goroutine 堆栈快照 (12:00:00)", "main.worker()", "/work/worker.go:42", "复制全部", "保存 Dump 文件", "在新标签页打开"} {
		if !dumpTester.HasText(want) {
			t.Fatalf("expected goroutineDumpModal to render %q, texts=%v", want, dumpTester.Texts())
		}
	}

	// Clicking "保存 Dump 文件" writes goroutines-*.txt into the workspace root.
	if err := dumpTester.Click("保存 Dump 文件"); err != nil {
		t.Fatalf("Click 保存 Dump 文件: %v", err)
	}
	dumpTester.Frame()
	savedFiles, globErr := filepath.Glob(filepath.Join(ws, "goroutines-*.txt"))
	if globErr != nil || len(savedFiles) != 1 {
		t.Fatalf("expected 1 saved dump file in workspace, got %v (err=%v)", savedFiles, globErr)
	}
	if savedData, err := os.ReadFile(savedFiles[0]); err != nil || string(savedData) != dumpBody {
		t.Fatalf("saved workspace dump file mismatch: err=%v content=%q", err, string(savedData))
	}

	// Clicking "在新标签页打开" writes dump file, closes modal, and activates the tab.
	if err := dumpTester.Click("在新标签页打开"); err != nil {
		t.Fatalf("Click 在新标签页打开: %v", err)
	}
	dumpTester.Frame()
	if app.dbgDumpOpen {
		t.Fatal("expected goroutineDumpModal closed after 在新标签页打开")
	}
	if app.activeAbs == "" || !strings.Contains(filepath.Base(app.activeAbs), "gode-goroutines-") {
		t.Fatalf("expected dump file opened in active tab, got activeAbs=%q", app.activeAbs)
	}
	t.Cleanup(func() { _ = os.Remove(app.activeAbs) })
	data, err := os.ReadFile(app.activeAbs)
	if err != nil || string(data) != dumpBody {
		t.Fatalf("opened dump tab content mismatch: err=%v content=%q", err, string(data))
	}
}

func TestDebugM2IsDelveDebuggableAndRunConfigModalRemote(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		rc   config.RunConfig
		want bool
	}{
		{"go-remote with addr", config.RunConfig{Kind: "go-remote", RemoteAddr: "127.0.0.1:2345"}, true},
		{"go-remote inferred via Mode+RemoteAddr", config.RunConfig{Mode: "remote", RemoteAddr: "localhost:40000"}, true},
		{"go-remote empty addr", config.RunConfig{Kind: "go-remote", RemoteAddr: "   "}, false},
		{"go-run single pkg", config.RunConfig{Kind: "go-run", Package: "./cmd/web"}, true},
		{"go-test multi pkg", config.RunConfig{Kind: "go-test", Package: "./..."}, false},
		{"shell command", config.RunConfig{Kind: "command", Command: "make"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDelveDebuggable(tc.rc); got != tc.want {
				t.Fatalf("isDelveDebuggable(%+v) = %v, want %v", tc.rc, got, tc.want)
			}
		})
	}

	// Verify runConfigModal supports "远端 Delve" kind and syncs SubstitutePath via Format/ParseSubstitutePaths.
	app, _, _ := newDebugM2TestApp(t, nil)
	app.runConfigs.Configs = []config.RunConfig{
		{
			Name:       "Docker Remote",
			Kind:       "go-remote",
			Mode:       "remote",
			RemoteAddr: "127.0.0.1:2345",
			SubstitutePath: []config.DebugPathMapping{
				{From: "/Users/dev/app", To: "/app"},
			},
		},
	}
	app.runConfigs.Active = "Docker Remote"
	app.runConfigSelIdx = 0
	app.runConfigOpen = true
	app.runConfigSubPathsKey = ""

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Box(c).Fill().Children(func() {
			app.runConfigModal(c, p)
		})
	}, 960, 640)
	tt.Frame()

	if !tt.HasText("远端 Delve") || !tt.HasText("远端地址") || !tt.HasText("路径映射") || !tt.HasText("Debug 调试") {
		t.Fatalf("expected runConfigModal remote fields and Debug button, texts=%v", tt.Texts())
	}
	if app.runConfigSubPathsInput != "/Users/dev/app=/app" {
		t.Fatalf("runConfigSubPathsInput = %q, want /Users/dev/app=/app", app.runConfigSubPathsInput)
	}

	// Editing runConfigSubPathsInput syncs back into rc.SubstitutePath.
	app.runConfigSubPathsInput = "/Users/dev/app=/app; /Users/dev/lib=/lib"
	tt.Frame()
	want := []config.DebugPathMapping{
		{From: "/Users/dev/app", To: "/app"},
		{From: "/Users/dev/lib", To: "/lib"},
	}
	if !slices.Equal(app.runConfigs.Configs[0].SubstitutePath, want) {
		t.Fatalf("synced SubstitutePath = %+v, want %+v", app.runConfigs.Configs[0].SubstitutePath, want)
	}

	// Switching a Go Main config to "远端 Delve" sets Kind="go-remote", Mode="remote", and default RemoteAddr.
	app.runConfigs.Configs = append(app.runConfigs.Configs, config.RunConfig{
		Name:    "Local API",
		Kind:    "go-run",
		Mode:    "debug",
		Package: "./cmd/api",
	})
	app.runConfigSelIdx = 1
	app.runConfigSubPathsKey = ""
	tt.Frame()
	if err := tt.Click("远端 Delve"); err != nil {
		t.Fatalf("Click 远端 Delve kind pill: %v", err)
	}
	tt.Frame()
	switched := app.runConfigs.Configs[1]
	if switched.EffectiveKind() != "go-remote" || switched.Mode != "remote" || switched.RemoteAddr != "127.0.0.1:2345" {
		t.Fatalf("unexpected config after switching to 远端 Delve: %+v", switched)
	}
}

func TestDebugM2IdleViewAndToolbarOpenModals(t *testing.T) {
	t.Parallel()
	app, _, _ := newDebugM2TestApp(t, nil)
	app.showBottom = true
	app.bottomTab = bottomDebug
	snap := &dap.Snapshot{State: "idle"}

	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.debugPanelView(c, p, snap)
		})
	}, 1180, 480)
	tt.Frame()

	if !tt.HasText("选择进程") || !tt.HasText("远端 Delve") || !tt.HasText("运行时协程") {
		t.Fatalf("expected idle debug view/toolbar to render 选择进程, 远端 Delve, 运行时协程, texts=%v", tt.Texts())
	}

	if err := tt.Click("选择进程"); err != nil {
		t.Fatalf("Click 选择进程: %v", err)
	}
	tt.Frame()
	if !app.procPickerOpen {
		t.Fatal("expected procPickerOpen=true after clicking 选择进程")
	}

	if err := tt.Click("远端 Delve"); err != nil {
		t.Fatalf("Click 远端 Delve: %v", err)
	}
	tt.Frame()
	if !app.remoteAttachOpen {
		t.Fatal("expected remoteAttachOpen=true after clicking 远端 Delve")
	}
}

func TestDebugM2RemoteAttachCanonicalizesSymlinkedWorkspace(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	realWS := filepath.Join(base, "real-repo")
	if err := os.MkdirAll(realWS, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realWS, "go.mod"), []byte("module example.com/sym\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realWS, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	linkWS := filepath.Join(base, "symlink-repo")
	if err := os.Symlink(realWS, linkWS); err != nil {
		t.Skipf("symlinks unsupported in this environment: %v", err)
	}

	eng, err := engine.New(linkWS, "gui")
	if err != nil {
		t.Fatalf("engine.New(symlink): %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.openRemoteAttachModal()

	wantReal, err := filepath.EvalSymlinks(realWS)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wantSub := filepath.Clean(wantReal) + "=/app"
	if app.remoteAttachSubPaths != wantSub {
		t.Fatalf("remoteAttachSubPaths for symlinked workspace = %q, want canonical %q", app.remoteAttachSubPaths, wantSub)
	}
}
