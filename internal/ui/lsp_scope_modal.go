package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/dap"
	"gode/internal/engine"
	"gode/internal/lsp"
	"gode/internal/theme"
)

var debugStateForHibernateFunc = func(eng *engine.Engine) (*dap.Snapshot, error) {
	if eng == nil {
		return nil, nil
	}
	return eng.DebugState(context.Background())
}

func isActiveDebugState(state string) bool {
	switch state {
	case "starting", "running", "paused":
		return true
	default:
		return false
	}
}

func (a *App) hasActiveDebugSession() bool {
	if a.eng == nil {
		return false
	}
	dbg, err := debugStateForHibernateFunc(a.eng)
	return err == nil && dbg != nil && isActiveDebugState(dbg.State)
}

func (a *App) hasActiveBackgroundWork() bool {
	return a.hasActiveDebugSession() || (a.ai.mgr != nil && a.ai.mgr.AnyRunning())
}

type lspScopeDirEntry struct {
	Name    string
	HasGo   bool
	FileCnt int
}

const maxHotCleanLSPDocs = 8

func (a *App) isDeferringLSPUntilFocus() bool {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	return a.deferLSPUntilFocus
}

// syncLSPHotTabs keeps LSP textDocument/didOpen active only for the focused tab,
// visible split tab, dirty buffers, and up to maxHotCleanLSPDocs recent normal tabs,
// hibernating cold background tabs and unfocused build-tag files (like wire.go).
func (a *App) syncLSPHotTabs() {
	if a.eng == nil || a.isDeferringLSPUntilFocus() {
		return
	}
	var pinned []string
	if a.activeAbs != "" {
		pinned = append(pinned, a.activeAbs)
	}
	if a.splitOpen && a.splitAbs != "" && a.splitAbs != a.activeAbs {
		pinned = append(pinned, a.splitAbs)
	}
	a.eng.HibernateColdLSPDocs(pinned, a.tabMRU, maxHotCleanLSPDocs)
}

// reconfigureLSPs pushes workspace-aware LSP server settings (including gopls memory
// profile, extra directory exclusions, and per-workspace Scoped Workspace directories).
func (a *App) reconfigureLSPs() {
	if a.eng == nil {
		return
	}
	a.eng.ConfigureLSPs(a.cfg.BuildLSPConfigsForWorkspace(a.eng.RootDir()))
}

// setGoplsMemoryProfile switches the gopls soft GOMEMLIMIT tier and restarts
// this window's isolated gopls process so the new limit takes effect cleanly.
func (a *App) setGoplsMemoryProfile(profile string) {
	a.cfg.GoplsMemoryProfile = profile
	a.cfg.GoplsMemoryProfile = a.cfg.EffectiveGoplsMemoryProfile()
	a.persistSettings()
	syncGoplsPolicyToOtherWindows(a, a.cfg.GoplsMemoryProfile, a.cfg.GoplsBgHibernateSec)
	a.reconfigureLSPs()
	if a.eng != nil {
		a.eng.RestartLSP("go")
	}
	a.goplsRSSBytes = 0
	a.goplsProcCount = 0
	a.goplsRSSCheckedAt = time.Time{}
	triggerGoplsMemorySample(true)
	scheduleDelayedGoplsSample(1800 * time.Millisecond)
	a.notifyToast(
		a.tr("已更新 gopls 内存档位", "Updated gopls Memory Profile"),
		fmt.Sprintf("%s (%s)", a.goplsProfileLabel(a.cfg.GoplsMemoryProfile), a.cfg.EffectiveGoplsMemLimit()),
		"info",
	)
}

func (a *App) setGoplsBgHibernateSec(sec int) {
	a.cfg.GoplsBgHibernateSec = sec
	a.persistSettings()
	syncGoplsPolicyToOtherWindows(a, a.cfg.GoplsMemoryProfile, a.cfg.GoplsBgHibernateSec)
	// Re-arm any unfocused windows with the new timeout immediately.
	for _, other := range snapshotWindowApps() {
		if other == nil || other == a {
			continue
		}
		other.postUI(func() {
			other.syncMu.Lock()
			focused := other.winFocused
			other.syncMu.Unlock()
			if !focused {
				other.scheduleBackgroundGoplsHibernate()
			}
		})
	}
}

func syncGoplsPolicyToOtherWindows(src *App, profile string, bgHibernateSec int) {
	for _, other := range snapshotWindowApps() {
		if other == nil || other == src {
			continue
		}
		other.postUI(func() {
			other.cfg.GoplsMemoryProfile = profile
			other.cfg.GoplsBgHibernateSec = bgHibernateSec
			other.alreadySaved("gopls_memory_profile")
			other.alreadySaved("gopls_bg_hibernate_sec")
			other.reconfigureLSPs()
		})
	}
}

func (a *App) goplsProfileLabel(profile string) string {
	switch profile {
	case "low":
		return a.tr("省内存 (768 MB)", "Low Memory (768 MB)")
	case "performance":
		return a.tr("高性能 (2 GB)", "Performance (2 GB)")
	case "unlimited":
		return a.tr("不限制", "Unlimited")
	default:
		return a.tr("均衡 (1 GB)", "Balanced (1 GB)")
	}
}

func (a *App) restartGoplsAndNotify() {
	if a.eng == nil {
		return
	}
	a.reconfigureLSPs()
	a.eng.RestartLSP("go")
	a.goplsRSSBytes = 0
	a.goplsProcCount = 0
	a.goplsRSSCheckedAt = time.Time{}
	triggerGoplsMemorySample(true)
	scheduleDelayedGoplsSample(1800 * time.Millisecond)
	a.notifyToast(
		a.tr("已重启本窗口 gopls", "Restarted Window gopls"),
		a.tr("已关闭旧进程释放内存，正在按需恢复当前文件索引", "Stopped old process to reclaim memory; restoring index on demand for active files"),
		"info",
	)
}

func (a *App) hibernateGopls(notify bool) {
	if a.eng == nil {
		return
	}
	closed := a.eng.HibernateLSP("go")
	a.goplsRSSBytes = 0
	a.goplsProcCount = 0
	a.goplsRSSCheckedAt = time.Time{}
	triggerGoplsMemorySample(true)
	scheduleDelayedGoplsSample(1800 * time.Millisecond)
	if notify && closed > 0 {
		a.notifyToast(
			a.tr("已休眠本窗口 gopls", "Hibernated Window gopls"),
			a.tr("已释放全部 gopls 常驻内存；切回编辑或点击状态栏即可从磁盘缓存快速唤醒", "Released all gopls RAM; focus or click the status bar to wake quickly from disk cache"),
			"info",
		)
	}
}

func (a *App) wakeGoplsNow() {
	if a.eng == nil {
		return
	}
	a.syncMu.Lock()
	a.deferLSPUntilFocus = false
	a.syncMu.Unlock()
	a.reconfigureLSPs()
	if tab := a.tabs[a.activeAbs]; tab != nil && tab.doc != nil && a.eng.LSPKeyForLanguage(tab.doc.LanguageID) == "go" {
		a.eng.EnsureLSPForDoc(tab.doc)
		a.syncLSPHotTabs()
	} else {
		for _, tab := range a.tabs {
			if tab != nil && tab.doc != nil && a.eng.LSPKeyForLanguage(tab.doc.LanguageID) == "go" {
				a.eng.EnsureLSPForDoc(tab.doc)
				a.syncLSPHotTabs()
				break
			}
		}
	}
	triggerGoplsMemorySample(true)
	scheduleDelayedGoplsSample(1800 * time.Millisecond)
}

func (a *App) onWindowFocus() {
	a.syncMu.Lock()
	a.winFocused = true
	wasDeferred := a.deferLSPUntilFocus
	a.deferLSPUntilFocus = false
	a.goplsBgDeferredByDebug = false
	if a.goplsBgTimer != nil {
		a.goplsBgTimer.Stop()
		a.goplsBgTimer = nil
	}
	a.syncMu.Unlock()
	if wasDeferred {
		a.syncLSPHotTabs()
	}
	a.wakeGoplsIfHibernated()
	triggerGoplsMemorySample(false)
}

func (a *App) onWindowBlur() {
	a.syncMu.Lock()
	a.winFocused = false
	a.syncMu.Unlock()
	a.scheduleBackgroundGoplsHibernate()
}

func (a *App) scheduleBackgroundGoplsHibernate() {
	dur := a.cfg.EffectiveGoplsBgHibernateDuration()
	activeWork := dur > 0 && a.hasActiveBackgroundWork()
	a.syncMu.Lock()
	if a.goplsBgTimer != nil {
		a.goplsBgTimer.Stop()
		a.goplsBgTimer = nil
	}
	if dur <= 0 || a.winFocused {
		a.goplsBgDeferredByDebug = false
		a.syncMu.Unlock()
		return
	}
	if activeWork {
		// Defer background gopls hibernation while this window has an active
		// debug session or running AI agent turn; once background work stops,
		// syncBackgroundGoplsHibernateForDebug / syncBackgroundGoplsHibernateForActivity
		// starts a fresh idle countdown.
		a.goplsBgDeferredByDebug = true
		a.syncMu.Unlock()
		return
	}
	a.goplsBgDeferredByDebug = false
	a.goplsBgTimer = time.AfterFunc(dur, func() {
		a.postUI(func() {
			a.maybeHibernateBackgroundGopls()
		})
	})
	a.syncMu.Unlock()
}

func (a *App) syncBackgroundGoplsHibernateForDebug(debugActive bool) {
	if !debugActive && a.ai.mgr != nil && a.ai.mgr.AnyRunning() {
		debugActive = true
	}
	a.syncBackgroundGoplsHibernateState(debugActive)
}

func (a *App) syncBackgroundGoplsHibernateForActivity() {
	a.syncBackgroundGoplsHibernateState(a.hasActiveBackgroundWork())
}

func (a *App) syncBackgroundGoplsHibernateState(workActive bool) {
	dur := a.cfg.EffectiveGoplsBgHibernateDuration()
	a.syncMu.Lock()
	focused := a.winFocused
	if focused || dur <= 0 {
		a.goplsBgDeferredByDebug = false
		a.syncMu.Unlock()
		return
	}
	if workActive {
		if a.goplsBgTimer != nil {
			a.goplsBgTimer.Stop()
			a.goplsBgTimer = nil
		}
		a.goplsBgDeferredByDebug = true
		a.syncMu.Unlock()
		return
	}
	wasDeferred := a.goplsBgDeferredByDebug
	a.goplsBgDeferredByDebug = false
	a.syncMu.Unlock()
	if wasDeferred {
		a.scheduleBackgroundGoplsHibernate()
	}
}

func (a *App) maybeHibernateBackgroundGopls() {
	a.syncMu.Lock()
	focused := a.winFocused
	a.goplsBgTimer = nil
	a.syncMu.Unlock()
	if focused || a.eng == nil {
		return
	}
	if a.hasActiveBackgroundWork() {
		a.syncMu.Lock()
		if !a.winFocused {
			a.goplsBgDeferredByDebug = true
		}
		a.syncMu.Unlock()
		return
	}
	if !a.eng.HasActiveLSP("go") {
		return
	}
	a.hibernateGopls(false)
}

func (a *App) wakeGoplsIfHibernated() {
	if a.eng == nil {
		return
	}
	if tab := a.tabs[a.activeAbs]; tab != nil && tab.doc != nil && a.eng.LSPKeyForLanguage(tab.doc.LanguageID) == "go" {
		if _, st := a.eng.LSPStatusForDoc(tab.doc); st == "hibernated" {
			a.reconfigureLSPs()
			a.eng.EnsureLSPForDoc(tab.doc)
			a.syncLSPHotTabs()
			triggerGoplsMemorySample(true)
			scheduleDelayedGoplsSample(1800 * time.Millisecond)
		}
		return
	}
	if _, st := a.eng.LSPStatusForLanguage("go"); st == "hibernated" {
		a.wakeGoplsNow()
	}
}

// Process-wide gopls memory coordinator: samples exact per-window PID tree RSS
// for all open Gode windows in a single `ps` pass and broadcasts fresh numbers
// to every window (so unfocused background windows never show stale readings,
// and unrelated editors' gopls processes are never mixed in).
var (
	goplsMemMu         sync.Mutex
	goplsMemLoopStop   chan struct{}
	goplsMemSampling   bool
	goplsMemLastSample time.Time
)

func ensureGoplsMemLoopRunning() {
	goplsMemMu.Lock()
	if goplsMemLoopStop != nil {
		goplsMemMu.Unlock()
		return
	}
	stop := make(chan struct{})
	goplsMemLoopStop = stop
	goplsMemMu.Unlock()

	go func() {
		ticker := time.NewTicker(8 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				triggerGoplsMemorySample(false)
			}
		}
	}()
}

func stopGoplsMemLoop() {
	goplsMemMu.Lock()
	stop := goplsMemLoopStop
	goplsMemLoopStop = nil
	goplsMemMu.Unlock()
	if stop != nil {
		close(stop)
	}
}

func scheduleDelayedGoplsSample(d time.Duration) {
	time.AfterFunc(d, func() {
		if len(snapshotWindowApps()) > 0 {
			triggerGoplsMemorySample(true)
		}
	})
}

func triggerGoplsMemorySample(force bool) {
	apps := snapshotWindowApps()
	if len(apps) == 0 {
		return
	}
	goplsMemMu.Lock()
	if goplsMemSampling {
		goplsMemMu.Unlock()
		return
	}
	if !force && !goplsMemLastSample.IsZero() && time.Since(goplsMemLastSample) < 8*time.Second {
		goplsMemMu.Unlock()
		return
	}
	goplsMemSampling = true
	goplsMemMu.Unlock()

	go func() {
		defer func() {
			goplsMemMu.Lock()
			goplsMemSampling = false
			goplsMemLastSample = time.Now()
			goplsMemMu.Unlock()
		}()
		sampleAllWindowsGoplsMemory(apps)
	}()
}

type windowGoplsMemSnapshot struct {
	app        *App
	winStats   lsp.GoplsMemoryStats
	totalRSS   int64
	totalProcs int
	activeWins int
}

func computeWindowsGoplsMemory(apps []*App) []windowGoplsMemSnapshot {
	type winPIDs struct {
		app  *App
		pids []int
	}
	entries := make([]winPIDs, 0, len(apps))
	var allPIDs []int
	for _, app := range apps {
		if app == nil {
			continue
		}
		eng := app.activeEngine()
		if eng == nil {
			continue
		}
		pids := eng.LSPPIDs("go")
		entries = append(entries, winPIDs{app: app, pids: pids})
		allPIDs = append(allPIDs, pids...)
	}

	var byPID map[int]lsp.GoplsMemoryStats
	if len(allPIDs) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		byPID = lsp.QueryProcessTreeMemory(ctx, allPIDs)
		cancel()
	}

	var (
		totalRSS   int64
		totalProcs int
		activeWins int
	)
	perWin := make([]lsp.GoplsMemoryStats, len(entries))
	for i, e := range entries {
		var st lsp.GoplsMemoryStats
		for _, pid := range e.pids {
			if m, ok := byPID[pid]; ok {
				st.TotalRSSBytes += m.TotalRSSBytes
				st.ProcessCount += m.ProcessCount
			}
		}
		perWin[i] = st
		if st.TotalRSSBytes > 0 {
			totalRSS += st.TotalRSSBytes
			totalProcs += st.ProcessCount
			activeWins++
		}
	}

	out := make([]windowGoplsMemSnapshot, len(entries))
	for i, e := range entries {
		out[i] = windowGoplsMemSnapshot{
			app:        e.app,
			winStats:   perWin[i],
			totalRSS:   totalRSS,
			totalProcs: totalProcs,
			activeWins: activeWins,
		}
	}
	return out
}

func applyWindowGoplsMemSnapshot(snap windowGoplsMemSnapshot, now time.Time) {
	app := snap.app
	app.goplsRSSCheckedAt = now
	app.goplsRSSBytes = snap.winStats.TotalRSSBytes
	app.goplsProcCount = snap.winStats.ProcessCount
	app.goplsTotalRSSBytes = snap.totalRSS
	app.goplsTotalProcCount = snap.totalProcs
	app.goplsActiveWinCount = snap.activeWins
}

func sampleAllWindowsGoplsMemory(apps []*App) {
	snaps := computeWindowsGoplsMemory(apps)
	now := time.Now()
	for _, snap := range snaps {
		s := snap
		s.app.postUI(func() {
			applyWindowGoplsMemSnapshot(s, now)
		})
	}
}

// refreshGoplsRSSAsync triggers a throttled process-wide per-PID gopls RSS
// sample (falling back to single-app sampling in headless tests with no
// registered window manager).
func (a *App) refreshGoplsRSSAsync() {
	if a.windowSnapshot() == nil {
		return
	}
	if len(snapshotWindowApps()) > 0 {
		triggerGoplsMemorySample(false)
		return
	}
	if a.goplsRSSFetching || (!a.goplsRSSCheckedAt.IsZero() && time.Since(a.goplsRSSCheckedAt) < 8*time.Second) {
		return
	}
	a.goplsRSSFetching = true
	go func() {
		sampleAllWindowsGoplsMemory([]*App{a})
		a.postUI(func() {
			a.goplsRSSFetching = false
		})
	}()
}

func formatBgHibernateSecValue(sec int) string {
	if sec < 0 {
		return "-1"
	}
	if sec == 0 {
		return "300"
	}
	return strconv.Itoa(sec)
}

// scanTopLevelScopeDirs lists selectable top-level directories under rootDir for
// gopls Scoped Workspace focusing.
func scanTopLevelScopeDirs(rootDir string) []lspScopeDirEntry {
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return nil
	}
	skip := map[string]bool{
		".git": true, "node_modules": true, "vendor": true, "dist": true, "build": true,
		"target": true, ".next": true, ".venv": true, "venv": true, ".agents": true,
		".claude": true, ".cursor": true, ".idea": true, ".vscode": true, ".superpowers": true,
		".worktrees": true, ".cache": true, ".gode": true, ".codegraph": true,
		"docs": true, "changes": true, "coverage": true, "tmp": true, ".tmp": true,
	}
	var out []lspScopeDirEntry
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, ".") || skip[name] {
			continue
		}
		subPath := filepath.Join(rootDir, name)
		hasGo := false
		cnt := 0
		if subEnts, sErr := os.ReadDir(subPath); sErr == nil {
			for _, se := range subEnts {
				if !se.IsDir() {
					cnt++
					if strings.HasSuffix(se.Name(), ".go") {
						hasGo = true
					}
				} else if !strings.HasPrefix(se.Name(), ".") {
					// Peek one level deeper to detect Go packages like cmd/serve, app/service.
					if deep, dErr := os.ReadDir(filepath.Join(subPath, se.Name())); dErr == nil {
						for _, de := range deep {
							if !de.IsDir() && strings.HasSuffix(de.Name(), ".go") {
								hasGo = true
								break
							}
						}
					}
				}
			}
		}
		out = append(out, lspScopeDirEntry{
			Name:    name,
			HasGo:   hasGo,
			FileCnt: cnt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].HasGo != out[j].HasGo {
			return out[i].HasGo
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func (a *App) openLSPScopeModal() {
	if a.eng == nil {
		return
	}
	a.lspScopeDirs = scanTopLevelScopeDirs(a.eng.RootDir())
	a.lspScopeSelected = make(map[string]bool)
	for _, d := range a.cfg.ScopedDirsForWorkspace(a.eng.RootDir()) {
		a.lspScopeSelected[d] = true
	}
	a.lspScopeOpen = true
	a.refreshGoplsRSSAsync()
}

func (a *App) lspScopeModal(c *ui.Context, p theme.Palette) {
	if !a.lspScopeOpen || a.eng == nil {
		return
	}
	selectedCount := 0
	for _, v := range a.lspScopeSelected {
		if v {
			selectedCount++
		}
	}

	wincDialog(c, p, &a.lspScopeOpen, 520, 0, true, func() {
		ui.Column(c.Key("lsp-scope-modal")).FillWidth().Children(func() {
			// Header
			ui.Row(c).Height(42).Padding(0, 14).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconFolder, 14, p.Accent)
				ui.Text(c, a.tr("gopls 目录聚焦 (Scoped Workspace)", "gopls Scoped Workspace")).
					FontSize(13).Bold().TextColor(p.Text).Shrink(0)
				ui.Box(c).Grow(1)
				badgeLbl := a.tr("全仓库索引", "Full Repo")
				badgeBg := p.Hover
				badgeFg := p.TextMuted
				if selectedCount > 0 {
					badgeLbl = fmt.Sprintf(a.tr("聚焦 %d 个目录", "%d dir(s) scoped"), selectedCount)
					badgeBg = p.Accent.Alpha(0.16)
					badgeFg = p.Accent
				}
				ui.Row(c).Height(20).Padding(0, 7).Center().Radius(4).Background(badgeBg).Children(func() {
					ui.Text(c, badgeLbl).FontSize(10.5).Bold().TextColor(badgeFg).SingleLine()
				})
				if wincIconBtn(c, p, "lsp-scope-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.lspScopeOpen = false
				}
			})

			ui.Column(c).Padding(14, 16, 16, 16).Gap(10).FillWidth().Children(func() {
				ui.Text(c, a.tr(
					"勾选当前重点开发的顶层目录后，gopls 仅对这些目录执行全量工作区诊断与符号索引，未勾选目录仍支持按需跳转定义与补全，大仓库可节省 50%~75% 内存。全部不选则恢复全仓库索引。",
					"Select top-level directories to restrict workspace-wide gopls diagnostics and symbol indexing. Imported packages outside the scope still support go-to-definition and completion on demand, saving 50–75% RAM on large repos. Leave all unchecked for full-repo indexing.",
				)).FontSize(11.5).TextColor(p.TextMuted)

				// Live memory & hibernation summary bar
				totalOpen, activeLSP, hibernated, taggedViews := a.eng.ActiveLSPDocStats()
				ui.Row(c).FillWidth().Padding(7, 10).Gap(10).AlignItems(ui.Center).
					Radius(6).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
					memLbl := a.goplsProfileLabel(a.cfg.EffectiveGoplsMemoryProfile())
					if rss := lsp.FormatBytesShort(a.goplsRSSBytes); rss != "" {
						memLbl = fmt.Sprintf("gopls RSS: %s · %s", rss, memLbl)
					} else {
						memLbl = a.tr("内存档位: ", "Memory profile: ") + memLbl
					}
					ui.Text(c, memLbl).FontSize(11).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					docStat := fmt.Sprintf(a.tr("活跃 %d / 休眠 %d", "Active %d / Idle %d"), activeLSP, hibernated)
					if taggedViews > 0 {
						docStat += fmt.Sprintf(a.tr(" · 标签视图 %d", " · Tag Views %d"), taggedViews)
					}
					if totalOpen > 0 || taggedViews > 0 {
						ui.Text(c, docStat).FontSize(10.5).TextColor(p.TextDim).SingleLine()
					}
				})

				// Quick actions row
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
					ui.Text(c, a.tr("项目顶层目录", "Top-level directories")).FontSize(11).Bold().TextColor(p.TextMuted)
					ui.Box(c).Grow(1)
					if selectedCount > 0 {
						if diffMicroTextBtn(c, p, "lsp-scope-clear", a.tr("清空（恢复全仓库）", "Clear (Full Repo)"), false, "") {
							clear(a.lspScopeSelected)
						}
					}
					if diffMicroTextBtn(c, p, "lsp-scope-go-only", a.tr("仅勾选含 Go 目录", "Go Dirs Only"), false, "") {
						clear(a.lspScopeSelected)
						for _, d := range a.lspScopeDirs {
							if d.HasGo {
								a.lspScopeSelected[d.Name] = true
							}
						}
					}
				})

				// Scrollable directory checklist
				ui.Scroll(c.Key("lsp-scope-scroll")).FillWidth().MaxHeight(240).
					Background(p.CardBg).Radius(6).BorderWidth(1).BorderColor(p.Border).Children(func() {
					if len(a.lspScopeDirs) == 0 {
						ui.Column(c).FillWidth().Padding(20, 12).Center().Children(func() {
							ui.Text(c, a.tr("当前项目根目录下没有可选子目录", "No selectable subdirectories in workspace root")).
								FontSize(11.5).TextColor(p.TextDim)
						})
						return
					}
					ui.Column(c).FillWidth().Padding(5, 6).Gap(2).Children(func() {
						for _, item := range a.lspScopeDirs {
							d := item
							checked := a.lspScopeSelected[d.Name]
							row := ui.Row(c.Key("lsp-sc-dir:"+d.Name)).FillWidth().Height(27).Padding(0, 8).Gap(7).
								AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
								Transition(theme.HoverTransition())
							if checked {
								row.Background(p.Accent.Alpha(0.12))
							} else if row.Hovered() {
								row.Background(p.Hover)
							}
							var chkClicked bool
							row.Children(func() {
								if wincMicroCheckbox(c, p, "lsp-sc-chk:"+d.Name, checked, d.Name) {
									chkClicked = true
									if checked {
										delete(a.lspScopeSelected, d.Name)
									} else {
										a.lspScopeSelected[d.Name] = true
									}
								}
								icCol := p.TextMuted
								if checked {
									icCol = p.Accent
								}
								theme.DrawIcon(c, theme.IconFolder, 12.5, icCol)
								ui.Text(c, d.Name).FontSize(12).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								if d.HasGo {
									ui.Row(c).Height(16).Padding(0, 6).Center().Radius(4).Background(p.Accent.Alpha(0.14)).Shrink(0).Children(func() {
										ui.Text(c, "Go").FontSize(9.5).Bold().TextColor(p.Accent).SingleLine()
									})
								}
							})
							if row.Clicked() && !chkClicked {
								if checked {
									delete(a.lspScopeSelected, d.Name)
								} else {
									a.lspScopeSelected[d.Name] = true
								}
							}
						}
					})
				})

				// Footer
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Padding(4, 0, 0, 0).Children(func() {
					if wincPillBtn(c, p, "lsp-scope-restart-only", a.tr("仅重启 gopls", "Restart gopls"), false) {
						a.lspScopeOpen = false
						a.restartGoplsAndNotify()
					}
					ui.Box(c).Grow(1)
					if wincPillBtn(c, p, "lsp-scope-cancel", a.tr("取消", "Cancel"), false) {
						a.lspScopeOpen = false
					}
					if wincPillBtn(c, p, "lsp-scope-apply", a.tr("应用并重启 gopls", "Apply & Restart gopls"), true) {
						var chosen []string
						for _, d := range a.lspScopeDirs {
							if a.lspScopeSelected[d.Name] {
								chosen = append(chosen, d.Name)
							}
						}
						a.cfg.SetScopedDirsForWorkspace(a.eng.RootDir(), chosen)
						a.persistSettings()
						a.lspScopeOpen = false
						a.reconfigureLSPs()
						a.eng.RestartLSP("go")
						a.goplsRSSBytes = 0
						a.goplsProcCount = 0
						a.goplsRSSCheckedAt = time.Time{}
						triggerGoplsMemorySample(true)
						scheduleDelayedGoplsSample(1800 * time.Millisecond)
						if len(chosen) == 0 {
							a.notifyToast(a.tr("已恢复全仓库索引", "Restored Full-Repo Indexing"), "gopls", "info")
						} else {
							a.notifyToast(
								a.tr("已应用 gopls 目录聚焦", "Applied gopls Scoped Workspace"),
								strings.Join(chosen, ", "),
								"success",
							)
						}
					}
				})
			})
		})
	})
}

func parseCommaDirList(raw string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '\n'
	}) {
		s := strings.TrimSpace(part)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
