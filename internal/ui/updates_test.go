package ui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	mygoui "github.com/egoist/mygo/ui"

	"gode/internal/buildinfo"
	"gode/internal/config"
	"gode/internal/engine"
)

func TestAboutSettingsAndUpdateBanner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	buildinfo.SetChangelog("# Changelog\n\n## v0.3.0 (2026-12-06)\n\n- Initial release")

	app := NewApp(eng, "MCP: ready", filepath.Join(dir, "settings.json"))
	app.updateChecked = true
	app.updateResult = buildinfo.UpdateResult{
		Current:      "v0.3.0",
		Latest:       "v0.4.0",
		ReleaseURL:   "https://github.com/banmashushu/gode/releases/tag/v0.4.0",
		ReleaseNotes: "- Faster gopls indexing\n- Improved split editor",
		AssetName:    "gode-0.4.0-darwin-arm64.zip",
		AssetURL:     "https://github.com/banmashushu/gode/releases/download/v0.4.0/gode-0.4.0-darwin-arm64.zip",
		ChecksumURL:  "https://github.com/banmashushu/gode/releases/download/v0.4.0/SHA256SUMS.txt",
		HasUpdate:    true,
	}
	app.openSettings("about")

	tester := mygoui.NewTester(app.view, 1280, 820)
	tester.Frame()

	if app.settingsPage != "about" || !app.settingsOpen {
		t.Fatalf("expected settings About page open, got open=%v page=%q", app.settingsOpen, app.settingsPage)
	}
	if !tester.HasText("↑ v0.4.0") {
		t.Fatalf("expected status bar update pill for v0.4.0")
	}
	if !tester.HasText("新版本可用：v0.4.0") {
		t.Fatalf("expected About page new version banner")
	}
	if !tester.HasText("一键下载并更新") {
		t.Fatalf("expected one-click self-update button when AssetURL is present")
	}
}

func isolateRelaunchState(t *testing.T) (sessFile string) {
	t.Helper()
	winRegMu.Lock()
	savedApps := windowApps
	savedOrder := windowOrder
	savedFocused := lastFocusedWin
	savedPrimary := primaryApp
	windowApps = map[*mygo.Window]*App{}
	windowOrder = nil
	lastFocusedWin = nil
	primaryApp = nil
	winRegMu.Unlock()

	sessFile = filepath.Join(t.TempDir(), "open_windows.json")
	prevSave := saveOpenWindowsFunc
	saveOpenWindowsFunc = func(ws []string) error {
		return config.SaveOpenWindowsTo(sessFile, ws)
	}
	prevQuitting := appQuitting.Swap(false)
	prevRestoring := restoringWindows.Swap(false)
	prevRestoringBg := restoringBackgroundWindows.Swap(false)
	prevDisabled := windowSessionDisabled.Swap(false)
	prevRelaunch := relaunchAppFunc
	prevQuit := quitAppFunc
	prevForceExit := forceExitAppFunc
	prevDelay := relaunchWatchdogDelay
	relaunchWatchdogDelay = 0
	stopRelaunchWatchdog()
	relaunchStarted.Store(false)

	t.Cleanup(func() {
		stopRelaunchWatchdog()
		relaunchStarted.Store(false)
		relaunchAppFunc = prevRelaunch
		quitAppFunc = prevQuit
		forceExitAppFunc = prevForceExit
		relaunchWatchdogDelay = prevDelay
		saveOpenWindowsFunc = prevSave
		appQuitting.Store(prevQuitting)
		restoringWindows.Store(prevRestoring)
		restoringBackgroundWindows.Store(prevRestoringBg)
		windowSessionDisabled.Store(prevDisabled)
		winRegMu.Lock()
		windowApps = savedApps
		windowOrder = savedOrder
		lastFocusedWin = savedFocused
		primaryApp = savedPrimary
		winRegMu.Unlock()
		stopGoplsMemLoop()
	})
	return sessFile
}

func TestRelaunchAfterUpdatePreservesMultiWindowRestoreAndDeduplicates(t *testing.T) {
	sessFile := isolateRelaunchState(t)

	wsA := t.TempDir()
	wsB := t.TempDir()
	engA, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatalf("engineA: %v", err)
	}
	t.Cleanup(func() { engA.Close() })
	engB, err := engine.New(wsB, "gui")
	if err != nil {
		t.Fatalf("engineB: %v", err)
	}
	t.Cleanup(func() { engB.Close() })

	appA := NewApp(engA, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, appA)
	appA.cfg.RestoreLastWorkspace = true
	appB := NewApp(engB, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, appB)
	appB.cfg.RestoreLastWorkspace = true

	winA := &mygo.Window{}
	winB := &mygo.Window{}
	registerWindowApp(winA, appA)
	registerWindowApp(winB, appB)
	markWindowFocused(winA)

	var relaunchDirs []string
	quitCalls := 0
	relaunchAppFunc = func(dir string) error {
		relaunchDirs = append(relaunchDirs, dir)
		return nil
	}
	quitAppFunc = func() {
		quitCalls++
		// Simulate windows closing sequentially during mygo.App.Quit().
		unregisterWindowApp(winB)
		unregisterWindowApp(winA)
	}

	appA.relaunchAfterUpdate()
	// Duplicate click must be ignored once relaunch is in flight.
	appA.relaunchAfterUpdate()

	if len(relaunchDirs) != 1 {
		t.Fatalf("relaunchAppFunc called %d times, want 1", len(relaunchDirs))
	}
	if relaunchDirs[0] != "" {
		t.Fatalf("relaunchAppFunc dir = %q, want empty string for multi-window restore", relaunchDirs[0])
	}
	if quitCalls != 1 {
		t.Fatalf("quitAppFunc called %d times, want 1", quitCalls)
	}
	if !appQuitting.Load() {
		t.Fatalf("expected appQuitting=true after relaunchAfterUpdate")
	}
	wantSaved := []string{filepath.Clean(wsA), filepath.Clean(wsB)}
	if got := config.LoadOpenWindowsFrom(sessFile); !slices.Equal(got, wantSaved) {
		t.Fatalf("open_windows.json = %v, want preserved %v", got, wantSaved)
	}
}

func TestRelaunchAfterUpdateSingleWorkspaceWhenRestoreDisabled(t *testing.T) {
	_ = isolateRelaunchState(t)

	ws := t.TempDir()
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.RestoreLastWorkspace = false

	var gotDir string
	quitCalls := 0
	relaunchAppFunc = func(dir string) error {
		gotDir = dir
		return nil
	}
	quitAppFunc = func() { quitCalls++ }

	app.relaunchAfterUpdate()

	if gotDir != eng.RootDir() {
		t.Fatalf("relaunchAppFunc dir = %q, want %q", gotDir, eng.RootDir())
	}
	if quitCalls != 1 {
		t.Fatalf("quitAppFunc calls = %d, want 1", quitCalls)
	}
}

func TestRelaunchAfterUpdateRollbackOnError(t *testing.T) {
	_ = isolateRelaunchState(t)

	ws := t.TempDir()
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	quitCalls := 0
	relaunchAppFunc = func(string) error {
		return errors.New("helper spawn denied")
	}
	quitAppFunc = func() { quitCalls++ }

	app.relaunchAfterUpdate()

	if quitCalls != 0 {
		t.Fatalf("expected quitAppFunc not to be called on relaunch error, got %d", quitCalls)
	}
	if app.updateRelaunching {
		t.Fatalf("expected updateRelaunching reset to false on error")
	}
	if relaunchStarted.Load() {
		t.Fatalf("expected relaunchStarted reset to false on error")
	}
	if appQuitting.Load() {
		t.Fatalf("expected appQuitting cleared to false on error")
	}
	if !strings.Contains(app.updateActionErr, "helper spawn denied") {
		t.Fatalf("expected updateActionErr to report failure, got %q", app.updateActionErr)
	}
}

func TestDetachAllTerminalsClearsState(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.termSessions = []*termSession{{id: 1, name: "zsh"}}
	app.activeTermID = 1
	app.termSplitOpen = true
	app.termSplitID = 1
	app.termSearchOpen = true
	app.termSearchQuery = "abc"

	detached := app.detachAllTerminals()
	if len(detached) != 1 || detached[0].id != 1 {
		t.Fatalf("detached = %#v, want 1 session", detached)
	}
	if len(app.termSessions) != 0 || app.activeTermID != 0 || app.termSplitOpen || app.termSearchOpen || app.termSearchQuery != "" {
		t.Fatalf("expected terminal UI state cleared after detachAllTerminals")
	}
	closeTerminalSessions(detached)
}

func TestFilterBilingualReleaseMarkdownAndChangelog(t *testing.T) {
	t.Parallel()
	bilingual := strings.Join([]string{
		"### 中文",
		"",
		"- **修复重启卡死**：支持退出后原子替换 `.app` 包。",
		"```bash",
		"### English",
		"echo inside-code-fence",
		"```",
		"",
		"### English",
		"",
		"- **Fix Restart Hang**: Atomic post-exit `.app` bundle swap.",
		"",
		"### Downloads & Installation",
		"",
		"- Download `gode.dmg`.",
	}, "\n")

	zh, isBi := filterBilingualReleaseMarkdown(bilingual, "zh")
	if !isBi {
		t.Fatalf("expected bilingual detection=true")
	}
	if !strings.Contains(zh, "修复重启卡死") || !strings.Contains(zh, "echo inside-code-fence") || !strings.Contains(zh, "Downloads & Installation") {
		t.Fatalf("unexpected zh output:\n%s", zh)
	}
	if strings.Contains(zh, "Fix Restart Hang") {
		t.Fatalf("expected English section omitted in zh mode, got:\n%s", zh)
	}

	en, isBi := filterBilingualReleaseMarkdown(bilingual, "en")
	if !isBi || !strings.Contains(en, "Fix Restart Hang") || strings.Contains(en, "修复重启卡死") {
		t.Fatalf("unexpected en output:\n%s", en)
	}

	all, isBi := filterBilingualReleaseMarkdown(bilingual, "all")
	if !isBi || !strings.Contains(all, "修复重启卡死") || !strings.Contains(all, "Fix Restart Hang") {
		t.Fatalf("unexpected all output:\n%s", all)
	}

	single, isBi := filterBilingualReleaseMarkdown("- Single language note", "zh")
	if isBi || single != "- Single language note" {
		t.Fatalf("expected single-language notes untouched, got isBi=%v text=%q", isBi, single)
	}

	// Build a 7-version changelog to verify default cap (5) and full expansion.
	var cl strings.Builder
	cl.WriteString("# Changelog\n\n")
	for v := 7; v >= 1; v-- {
		fmt.Fprintf(&cl, "## v0.6.%d (2026-12-10)\n\n### 中文\n\n- 中文条目 %d\n\n### English\n\n- English item %d\n\n", v, v, v)
	}
	shortCL, total, hasBi := formatChangelogMarkdown(cl.String(), "zh", false)
	if total != 7 || !hasBi {
		t.Fatalf("formatChangelogMarkdown(short) total=%d hasBi=%v, want 7/true", total, hasBi)
	}
	if !strings.Contains(shortCL, "中文条目 7") || !strings.Contains(shortCL, "中文条目 3") {
		t.Fatalf("expected latest 5 releases in collapsed changelog:\n%s", shortCL)
	}
	if strings.Contains(shortCL, "中文条目 2") || strings.Contains(shortCL, "English item 7") {
		t.Fatalf("unexpected hidden release or English text in collapsed zh changelog:\n%s", shortCL)
	}

	fullCL, total, _ := formatChangelogMarkdown(cl.String(), "en", true)
	if total != 7 || !strings.Contains(fullCL, "English item 1") || strings.Contains(fullCL, "中文条目 1") {
		t.Fatalf("expected all 7 English releases in expanded changelog:\n%s", fullCL)
	}
}

func TestAboutPageRendersBilingualMarkdownAndSwitchesLanguage(t *testing.T) {
	prevLocale := UILocale()
	SetUILocale("zh-Hans")
	t.Cleanup(func() { SetUILocale(prevLocale) })

	prevCL := buildinfo.Changelog()
	t.Cleanup(func() { buildinfo.SetChangelog(prevCL) })

	dir := t.TempDir()
	eng, err := engine.New(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	// Create >20 lines of Chinese notes so we verify zero 18-line truncation.
	var notes strings.Builder
	notes.WriteString("### 中文\n\n")
	notes.WriteString("- **修复重启卡死**：退出后原子替换 `gode.app`。\n")
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&notes, "- 中文优化详情条目 %02d\n", i)
	}
	notes.WriteString("\n### English\n\n- **Fix Restart Hang**: Atomic post-exit swap for `gode.app`.\n")

	var cl strings.Builder
	cl.WriteString("# Changelog\n\n")
	for v := 7; v >= 1; v-- {
		fmt.Fprintf(&cl, "## v0.6.%d (2026-12-10)\n\n### 中文\n\n- 历史中文版本 %d\n\n### English\n\n- History English release %d\n\n", v, v, v)
	}
	buildinfo.SetChangelog(cl.String())

	app := NewApp(eng, "MCP: ready", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.updateChecked = true
	app.updateResult = buildinfo.UpdateResult{
		Current:      "v0.6.9",
		Latest:       "v0.6.10",
		ReleaseURL:   "https://github.com/banmashushu/gode/releases/tag/v0.6.10",
		ReleaseNotes: notes.String(),
		AssetName:    "gode-0.6.10-darwin-arm64.zip",
		AssetURL:     "https://github.com/banmashushu/gode/releases/download/v0.6.10/gode-0.6.10-darwin-arm64.zip",
		HasUpdate:    true,
	}
	app.openSettings("about")

	tester := mygoui.NewTester(app.view, 1280, 820)
	tester.Frame()

	joined := strings.Join(tester.Texts(), "\n")
	if strings.Contains(joined, "**修复重启卡死**") || strings.Contains(joined, "### 中文") {
		t.Fatalf("expected raw markdown syntax to be rendered natively, not shown literally; texts=%q", joined)
	}
	if !strings.Contains(joined, "修复重启卡死") || !strings.Contains(joined, "中文优化详情条目 20") {
		t.Fatalf("expected full Chinese release notes without 18-line truncation; texts=%q", joined)
	}
	if strings.Contains(joined, "Fix Restart Hang") {
		t.Fatalf("expected English section hidden by default on Chinese locale")
	}

	// Switch to English via the pill toggle.
	if err := tester.Click("English"); err != nil {
		t.Fatalf("click English pill: %v", err)
	}
	tester.Frame()
	joinedEN := strings.Join(tester.Texts(), "\n")
	if !strings.Contains(joinedEN, "Fix Restart Hang") || strings.Contains(joinedEN, "中文优化详情条目 20") {
		t.Fatalf("expected English release notes after clicking English pill; texts=%q", joinedEN)
	}

	// Switch to All (全部) via the pill toggle.
	if err := tester.Click("全部"); err != nil {
		t.Fatalf("click 全部 pill: %v", err)
	}
	tester.Frame()
	joinedAll := strings.Join(tester.Texts(), "\n")
	if !strings.Contains(joinedAll, "修复重启卡死") || !strings.Contains(joinedAll, "Fix Restart Hang") {
		t.Fatalf("expected both Chinese and English release notes in All mode")
	}

	// Reset explicit override and switch UI locale to English -> auto-defaults to English.
	app.about.notesLang = ""
	SetUILocale("en")
	tester.Frame()
	joinedAutoEN := strings.Join(tester.Texts(), "\n")
	if !strings.Contains(joinedAutoEN, "Fix Restart Hang") || strings.Contains(joinedAutoEN, "中文优化详情条目 20") {
		t.Fatalf("expected English locale to auto-select English release notes")
	}

	// Expand full changelog history beyond the default 5 versions by scrolling the Settings body.
	if strings.Contains(joinedAutoEN, "History English release 1") {
		t.Fatalf("expected oldest release collapsed by default")
	}
	var clickErr error
	for i := 0; i < 8; i++ {
		if clickErr = tester.Click("Show all releases (7 total)"); clickErr == nil {
			break
		}
		tester.Scroll(760, 460, 0, 240)
		tester.Frame()
	}
	if clickErr != nil {
		t.Fatalf("click expand changelog after scrolling: %v", clickErr)
	}
	tester.Frame()
	joinedExpanded := strings.Join(tester.Texts(), "\n")
	if !strings.Contains(joinedExpanded, "History English release 1") {
		t.Fatalf("expected oldest release visible after expanding full changelog")
	}
}

func TestAboutShowsRateLimitRecovery(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	app, _ := newMediaTestApp(t, map[string][]byte{"main.go": []byte("package main\n")})
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")
	app.openSettings("about")
	app.updateErr = updateCheckMessage(&buildinfo.RateLimitError{RetryAt: time.Date(2026, 12, 14, 16, 51, 57, 0, time.Local)})
	tt := mygoui.NewTester(app.view, 1120, 820)
	tt.Frame()
	if !tt.HasText("16:51:57") || !tt.HasText("打开发布页") || tt.HasText("当前已是最新版本") {
		t.Fatalf("missing recovery options: %q", tt.Texts())
	}
}
