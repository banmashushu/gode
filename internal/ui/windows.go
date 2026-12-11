package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/theme"
)

var (
	winRegMu                   sync.Mutex
	windowApps                 = map[*mygo.Window]*App{}
	windowOrder                []*mygo.Window
	lastFocusedWin             *mygo.Window
	primaryApp                 *App
	menuInstalled              bool
	appQuitting                atomic.Bool
	restoringWindows           atomic.Bool
	restoringBackgroundWindows atomic.Bool
	windowSessionDisabled      atomic.Bool
	saveOpenWindowsFunc        = config.SaveOpenWindows
	focusWindowFunc            = func(w *mygo.Window) {
		if w != nil && !w.IsDestroyed() {
			restoreAndFocus(w)
		}
	}
)

func restoreAndFocus(w interface {
	IsMinimized() bool
	Restore()
	Focus()
}) {
	if w.IsMinimized() {
		w.Restore()
	}
	w.Focus()
}

func canonicalWorkspaceKey(dir string) string {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." {
		return ""
	}
	if abs, err := filepath.Abs(clean); err == nil {
		clean = filepath.Clean(abs)
	}
	if eval, err := filepath.EvalSymlinks(clean); err == nil && strings.TrimSpace(eval) != "" {
		clean = filepath.Clean(eval)
	}
	return clean
}

// liveWindowAppLocked returns an editor that still owns this native window.
// Callers hold winRegMu and route open requests on the UI thread.
func liveWindowAppLocked(w *mygo.Window) *App {
	if w == nil || w.IsDestroyed() {
		return nil
	}
	app := windowApps[w]
	if app == nil || app.win != w || app.eng == nil {
		return nil
	}
	return app
}

// FocusExistingWindow brings an already-open Gode workspace window for dir to
// the foreground instead of opening a duplicate window / second gopls process.
func FocusExistingWindow(dir string) bool {
	target := canonicalWorkspaceKey(dir)
	if target == "" {
		return false
	}
	winRegMu.Lock()
	var match *mygo.Window
	for _, w := range windowOrder {
		app := liveWindowAppLocked(w)
		if app == nil {
			continue
		}
		if canonicalWorkspaceKey(app.eng.RootDir()) == target {
			match = w
			break
		}
	}
	winRegMu.Unlock()
	if match == nil {
		return false
	}
	markWindowFocused(match)
	focusWindowFunc(match)
	return true
}

// MarkAppQuitting freezes the saved open-windows snapshot so closing windows
// sequentially during Cmd+Q / SIGTERM preserves every open project window.
func MarkAppQuitting() {
	appQuitting.Store(true)
	persistOpenWindowsSnapshot()
}

func clearAppQuitting() {
	appQuitting.Store(false)
}

func collectOpenWindowWorkspacesLocked() []string {
	if len(windowApps) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(windowApps))
	out := make([]string, 0, len(windowApps))
	addWin := func(w *mygo.Window) {
		if w == nil {
			return
		}
		app := windowApps[w]
		if app == nil || app.eng == nil {
			return
		}
		root := filepath.Clean(app.eng.RootDir())
		if root == "" || seen[root] {
			return
		}
		seen[root] = true
		out = append(out, root)
	}
	// Put the most recently focused window first so it restores as the active window.
	addWin(lastFocusedWin)
	for _, w := range windowOrder {
		addWin(w)
	}
	return out
}

func persistOpenWindowsSnapshot() {
	if restoringWindows.Load() || windowSessionDisabled.Load() {
		return
	}
	winRegMu.Lock()
	roots := collectOpenWindowWorkspacesLocked()
	winRegMu.Unlock()
	if len(roots) == 0 {
		return
	}
	_ = saveOpenWindowsFunc(roots)
}

func registerWindowApp(win *mygo.Window, app *App) {
	winRegMu.Lock()
	windowApps[win] = app
	found := false
	for _, w := range windowOrder {
		if w == win {
			found = true
			break
		}
	}
	if !found {
		windowOrder = append(windowOrder, win)
	}
	if !restoringBackgroundWindows.Load() || lastFocusedWin == nil {
		lastFocusedWin = win
	}
	if primaryApp == nil {
		primaryApp = app
	}
	winRegMu.Unlock()
	persistOpenWindowsSnapshot()
	ensureGoplsMemLoopRunning()
}

func markWindowFocused(win *mygo.Window) {
	if win == nil {
		return
	}
	winRegMu.Lock()
	app, ok := windowApps[win]
	if ok {
		lastFocusedWin = win
	}
	winRegMu.Unlock()
	if ok && app != nil && app.mcpGateway != nil && app.eng != nil {
		app.mcpGateway.Registry().MarkFocused(app.eng)
	}
	if !appQuitting.Load() {
		persistOpenWindowsSnapshot()
	}
}

func unregisterWindowApp(win *mygo.Window) {
	winRegMu.Lock()
	app := windowApps[win]
	delete(windowApps, win)
	for i, w := range windowOrder {
		if w == win {
			windowOrder = append(windowOrder[:i], windowOrder[i+1:]...)
			break
		}
	}
	if lastFocusedWin == win {
		if len(windowOrder) > 0 {
			lastFocusedWin = windowOrder[len(windowOrder)-1]
		} else {
			lastFocusedWin = nil
		}
	}
	remaining := len(windowApps)
	if primaryApp == app {
		primaryApp = nil
		if len(windowOrder) > 0 {
			primaryApp = windowApps[windowOrder[0]]
		}
	}
	winRegMu.Unlock()

	// Only shrink the persisted open-windows list when the user explicitly closed
	// an individual window while other windows stay open. During Cmd+Q (appQuitting)
	// or when closing the very last window (remaining == 0), preserve the snapshot
	// so the next launch restores the full set of projects.
	if !appQuitting.Load() && remaining > 0 {
		persistOpenWindowsSnapshot()
	}
	if remaining == 0 {
		stopGoplsMemLoop()
	} else {
		triggerGoplsMemorySample(true)
	}
}

func snapshotWindowApps() []*App {
	winRegMu.Lock()
	defer winRegMu.Unlock()
	if len(windowApps) == 0 {
		return nil
	}
	out := make([]*App, 0, len(windowApps))
	for _, app := range windowApps {
		if app != nil {
			out = append(out, app)
		}
	}
	return out
}

func appForMenuWindow(win *mygo.Window) *App {
	winRegMu.Lock()
	defer winRegMu.Unlock()
	if win != nil {
		if app, ok := windowApps[win]; ok {
			return app
		}
	}
	return primaryApp
}

func installAppMenuBar() {
	winRegMu.Lock()
	if menuInstalled {
		winRegMu.Unlock()
		return
	}
	menuInstalled = true
	winRegMu.Unlock()

	mygo.App.SetMenu(mygo.NewMenu([]*mygo.MenuItem{
		{Role: mygo.RoleAppMenu},
		{
			Label: "文件",
			Submenu: []*mygo.MenuItem{
				{
					ID:          "file.open-folder",
					Label:       "打开文件夹...",
					Accelerator: "CmdOrCtrl+O",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						if app := appForMenuWindow(win); app != nil {
							app.pickFolderAndSwitch()
						}
					},
				},
				{
					ID:    "file.add-folder-workspace",
					Label: "添加文件夹到工作区...",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						if app := appForMenuWindow(win); app != nil {
							app.pickFolderAndAddToWorkspace()
						}
					},
				},
				{
					ID:          "file.new-window-folder",
					Label:       "在新窗口中打开文件夹...",
					Accelerator: "CmdOrCtrl+Shift+N",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						if app := appForMenuWindow(win); app != nil {
							app.pickFolderAndOpenNewWindow()
						}
					},
				},
				{
					ID:    "file.switch-project",
					Label: "切换最近项目...",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						if app := appForMenuWindow(win); app != nil && app.win != nil {
							app.win.Update(func() {
								app.openProjectPicker()
							})
						}
					},
				},
				mygo.Separator(),
				{
					ID:          "file.quick-open",
					Label:       "快速打开文件...",
					Accelerator: "CmdOrCtrl+P",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						if app := appForMenuWindow(win); app != nil && app.win != nil {
							app.win.Update(func() {
								app.openQuickOpen()
							})
						}
					},
				},
				mygo.Separator(),
				{
					ID:    "file.install-cli",
					Label: "安装 'gode' 命令行工具...",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						if app := appForMenuWindow(win); app != nil && app.win != nil {
							app.win.Update(func() {
								app.triggerInstallCLI()
							})
						}
					},
				},
				{
					ID:          "file.settings",
					Label:       "设置与语言服务器...",
					Accelerator: "CmdOrCtrl+,",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						if app := appForMenuWindow(win); app != nil && app.win != nil {
							app.win.Update(func() {
								app.openSettings("general")
							})
						}
					},
				},
			},
		},
		{Role: mygo.RoleEditMenu},
		{Role: mygo.RoleWindowMenu},
	}))
}

func syncNativeThemeSource(cfg config.Settings) {
	switch cfg.ThemeMode {
	case "light":
		mygo.Theme.SetSource(mygo.ThemeLight)
	case "dark":
		mygo.Theme.SetSource(mygo.ThemeDark)
	default:
		mygo.Theme.SetSource(mygo.ThemeSystem)
	}
}

func windowBackgroundColorForConfig(cfg config.Settings) string {
	lightPal := theme.Resolve(theme.ID(cfg.EffectiveTheme(false)), false)
	darkPal := theme.Resolve(theme.ID(cfg.EffectiveTheme(true)), true)
	hexOf := func(c ui.Color) string {
		return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B)
	}
	return fmt.Sprintf("light-dark(%s, %s)", hexOf(lightPal.FrameBg), hexOf(darkPal.FrameBg))
}

// OpenWorkspaceWindow creates and attaches a full independent Gode IDE window
// inside the running MyGo application, enabling simultaneous multi-project editing.
func OpenWorkspaceWindow(eng *engine.Engine, mcpLabel string, opts RunOptions) {
	_ = openWorkspaceWindow(eng, mcpLabel, opts)
}

func (a *App) openInitialFile(path string, line, col int) {
	if line > 0 || col > 0 {
		a.navigateTo(path, line, col)
		return
	}
	// A document-open event selects the restored tab without moving its caret.
	a.openFileTab(path)
}

func openWorkspaceWindow(eng *engine.Engine, mcpLabel string, opts RunOptions) *mygo.Window {
	isRestoredBg := opts.RestoredBackground || restoringBackgroundWindows.Load()
	a := newAppWithOptions(eng, mcpLabel, config.DefaultPath(), true, isRestoredBg)
	a.mcpGateway = opts.MCPGateway
	a.syncAIBackends()
	a.onWorkspaceSwitch = opts.OnWorkspaceSwitch
	a.onOpenNewWindow = opts.OnOpenNewWindow
	a.onWindowClosed = opts.OnWindowClosed
	a.onInstallCLI = opts.OnInstallCLI
	if opts.DiffLeft != "" && opts.DiffRight != "" {
		a.openCompareDiffTab(opts.DiffLeft, opts.DiffRight)
	} else if opts.InitialFile != "" {
		a.openInitialFile(opts.InitialFile, opts.InitialLine, opts.InitialCol)
	}
	a.bindEngineHooks(eng)
	eng.StartWatcher(1200 * time.Millisecond)

	winW, winH := 1420, 900
	if a.cfg.RememberWindowBounds {
		if sess := config.LoadSession(eng.RootDir()); sess != nil {
			if sess.WindowWidth >= 900 && sess.WindowWidth <= 3840 {
				winW = int(sess.WindowWidth)
			}
			if sess.WindowHeight >= 600 && sess.WindowHeight <= 2160 {
				winH = int(sess.WindowHeight)
			}
		}
	}

	syncNativeThemeSource(a.cfg)
	title := fmt.Sprintf("Gode — %s", filepath.Base(eng.RootDir()))
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:                title,
		Width:                winW,
		Height:               winH,
		Hidden:               isRestoredBg,
		TitleBarStyle:        mygo.TitleBarHidden,
		TrafficLightPosition: &mygo.Point{X: 14, Y: 19},
		TitleBarHeight:       int(theme.TopBarHeight + theme.IslandMargin),
		BackgroundColor:      windowBackgroundColorForConfig(a.cfg),
		Content:              ui.View(a.view),
	})
	a.win = win
	registerWindowApp(win, a)
	a.startWorkspaceSchedules()

	win.OnFocus(func() {
		markWindowFocused(win)
		if a.mcpGateway != nil && a.eng != nil {
			a.mcpGateway.Registry().MarkFocused(a.eng)
		}
		a.onWindowFocus()
		a.refreshGitOnWindowFocus()
	})

	win.OnBlur(func() {
		a.onWindowBlur()
		a.maybeAutoSaveOnFocusLeave("")
	})

	win.OnClosed(func() {
		a.stopAllTimers()
		a.saveSession()
		terms := a.detachAllTerminals()
		aiMgr := a.ai.mgr
		schedules := a.detachWorkspaceSchedules()
		onClosed := a.onWindowClosed
		unregisterWindowApp(win)
		a.winMu.Lock()
		a.win = nil
		a.winMu.Unlock()
		a.cleanupPerAppCaches()
		if len(terms) > 0 || aiMgr != nil || schedules != nil {
			go func() {
				schedules.close()
				closeTerminalSessions(terms)
				if aiMgr != nil {
					aiMgr.Close()
				}
			}()
		}
		if onClosed != nil {
			onClosed()
		}
	})

	if isRestoredBg {
		win.ShowInactive()
	}

	// Populate file tree and Git state off the UI thread so every window opens immediately.
	initEng := a.eng
	go func() {
		files, err := initEng.ListFiles(context.Background(), "")
		dirs := initEng.ListWorkspaceDirs()
		a.postUI(func() {
			if a.eng != initEng {
				return
			}
			if err == nil {
				a.files = files
			}
			a.workspaceDirs = dirs
			if len(a.openOrder) == 0 {
				if initial := pickInitialFile(a.files); initial != "" {
					if a.isDeferringLSPUntilFocus() {
						a.openFileTabDeferredLSP(initial)
					} else {
						a.openFileTab(initial)
					}
				}
			}
		})
	}()
	a.refreshGit()
	a.scheduleGitAutoFetch()
	if !isRestoredBg {
		a.syncMu.Lock()
		a.startupUpdateTimer = time.AfterFunc(2500*time.Millisecond, func() {
			a.postUI(func() {
				a.checkForUpdatesAsync(false)
			})
		})
		a.syncMu.Unlock()
	}
	return win
}

// detachAllTerminals removes all embedded terminal sessions from UI state so
// their underlying PTYs can be closed off the AppKit main thread on window close.
func (a *App) detachAllTerminals() []*termSession {
	if len(a.termSessions) == 0 {
		return nil
	}
	sessions := a.termSessions
	a.termSessions = nil
	a.activeTermID = 0
	a.termSplitOpen = false
	a.termSplitID = 0
	a.termSearchOpen = false
	a.termSearchQuery = ""
	return sessions
}

func closeTerminalSessions(sessions []*termSession) {
	for _, s := range sessions {
		if s != nil && s.term != nil {
			_ = s.term.Close()
		}
	}
}
