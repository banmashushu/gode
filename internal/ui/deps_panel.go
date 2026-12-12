package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/deps"
	"gode/internal/theme"
)

const (
	depsGraphLoadTimeout = 60 * time.Second
	depsUpdatesTimeout   = 90 * time.Second
	depsVulnsTimeout     = 2 * time.Minute
	depsActionTimeout    = 10 * time.Minute
	depsUpgradeTimeout   = 3 * time.Minute
	depsMaxOutputBytes   = 256 * 1024
	depsStreamFlushGap   = 80 * time.Millisecond
)

func (a *App) ensureDepsState() {
	if a.depsGraphs == nil {
		a.depsGraphs = make(map[string]*deps.DependencyGraph)
	}
	if a.depsLoading == nil {
		a.depsLoading = make(map[string]bool)
	}
	if a.depsErrors == nil {
		a.depsErrors = make(map[string]string)
	}
	if a.depsExpandedNodes == nil {
		a.depsExpandedNodes = make(map[string]bool)
	}
	if a.depsActiveProfiles == nil {
		a.depsActiveProfiles = make(map[string]map[string]bool)
	}
}

func depsModuleKey(mod deps.ModuleDescriptor) string {
	if p := strings.TrimSpace(mod.ManifestPath); p != "" {
		return p
	}
	if r := strings.TrimSpace(mod.RootDir); r != "" {
		return r
	}
	return strings.TrimSpace(mod.ProviderID) + ":" + strings.TrimSpace(mod.Name)
}

func flattenDepsModules(mods []deps.ModuleDescriptor) []deps.ModuleDescriptor {
	if len(mods) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(mods))
	var out []deps.ModuleDescriptor
	var walk func(list []deps.ModuleDescriptor)
	walk = func(list []deps.ModuleDescriptor) {
		for _, m := range list {
			key := depsModuleKey(m)
			if key != "" && !seen[key] {
				seen[key] = true
				out = append(out, m)
			}
			if len(m.Children) > 0 {
				walk(m.Children)
			}
		}
	}
	walk(mods)
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// syncDepsToolchainEnv wires the Engine's per-provider environment override hook
// from the persisted Go and Maven/Java toolchain settings (snapshotted on the UI
// thread so background provider calls never race with Settings edits).
func (a *App) syncDepsToolchainEnv() {
	if a.eng == nil {
		return
	}
	goEnv := a.cfg.GoToolchainEnv()
	mavenEnv := a.cfg.MavenToolchainEnv()
	if s := strings.TrimSpace(a.cfg.MavenSettingsPath); s != "" {
		if mavenEnv == nil {
			mavenEnv = make(map[string]string, 2)
		}
		mavenEnv["MAVEN_SETTINGS_PATH"] = s
	}
	if r := strings.TrimSpace(a.cfg.MavenRepoLocal); r != "" {
		if mavenEnv == nil {
			mavenEnv = make(map[string]string, 2)
		}
		mavenEnv["MAVEN_REPO_LOCAL"] = r
	}
	gradleEnv := a.cfg.MavenToolchainEnv()
	a.eng.SetDepsEnvProvider(func(providerID string) map[string]string {
		switch strings.ToLower(strings.TrimSpace(providerID)) {
		case "go":
			return cloneStringMap(goEnv)
		case "maven":
			return cloneStringMap(mavenEnv)
		case "gradle":
			return cloneStringMap(gradleEnv)
		default:
			return nil
		}
	})
}

// refreshDepsModules runs fast pure-Go manifest detection (<5ms), immediately loads
// any on-disk cached dependency graph snapshots for instant startup display, and
// optionally kicks off background graph reloads for every detected module.
func (a *App) refreshDepsModules(loadGraphs bool) {
	if a.eng == nil {
		return
	}
	a.ensureDepsState()
	a.syncDepsToolchainEnv()

	mods := a.eng.DepsDetectModules()
	a.depsModules = mods

	flat := flattenDepsModules(mods)
	for _, mod := range flat {
		key := depsModuleKey(mod)
		if key == "" {
			continue
		}
		if a.depsGraphs[key] == nil {
			if cached, ok := a.eng.DepsCachedGraph(mod); ok && cached != nil {
				a.depsGraphs[key] = cached
			}
		}
		if loadGraphs {
			a.loadDepsGraphAsync(mod)
		}
	}
}

// loadDepsGraphAsync resolves a fresh DependencyGraph for mod off the UI thread,
// preserving any previously fetched LatestVersion / Vulns decorations for unchanged
// dependency versions.
func (a *App) loadDepsGraphAsync(mod deps.ModuleDescriptor) {
	if a.eng == nil {
		return
	}
	a.ensureDepsState()
	key := depsModuleKey(mod)
	if key == "" {
		return
	}
	a.depsLoading[key] = true
	delete(a.depsErrors, key)

	eng := a.eng
	depsSeq := a.depsSeq
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), depsGraphLoadTimeout)
		defer cancel()
		graph, err := eng.DepsLoadGraph(ctx, mod)
		a.postUI(func() {
			if a.eng != eng || a.depsSeq != depsSeq {
				return
			}
			a.ensureDepsState()
			a.depsLoading[key] = false
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				a.depsErrors[key] = err.Error()
				return
			}
			delete(a.depsErrors, key)
			if graph != nil {
				if prev := a.depsGraphs[key]; prev != nil {
					preserveGraphDecorations(prev, graph)
				}
				a.depsGraphs[key] = graph
			}
		})
	}()
}

// depsStreamWriter throttles streaming build output onto the UI thread without
// retaining any ui.Context or ui.Element references.
type depsStreamWriter struct {
	app            *App
	seq            uint64
	mu             sync.Mutex
	buf            strings.Builder
	lastFlush      time.Time
	flushScheduled bool
	timer          *time.Timer
	stopped        bool
}

func newDepsStreamWriter(app *App, seq uint64) *depsStreamWriter {
	return &depsStreamWriter{
		app: app,
		seq: seq,
	}
}

func (w *depsStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	if w.buf.Len()+len(p) > depsMaxOutputBytes {
		cur := w.buf.String() + string(p)
		if len(cur) > depsMaxOutputBytes {
			cur = cur[len(cur)-depsMaxOutputBytes:]
			if nl := strings.IndexByte(cur, '\n'); nl >= 0 && nl+1 < len(cur) {
				cur = cur[nl+1:]
			}
		}
		w.buf.Reset()
		w.buf.WriteString(cur)
	} else {
		_, _ = w.buf.Write(p)
	}
	if !w.stopped && !w.flushScheduled {
		w.flushScheduled = true
		elapsed := time.Since(w.lastFlush)
		if elapsed >= depsStreamFlushGap {
			w.lastFlush = time.Now()
			snapshot := w.buf.String()
			w.flushScheduled = false
			w.mu.Unlock()
			w.publish(snapshot)
			return len(p), nil
		}
		delay := depsStreamFlushGap - elapsed
		w.timer = time.AfterFunc(delay, w.flushTimerFired)
	}
	w.mu.Unlock()
	return len(p), nil
}

func (w *depsStreamWriter) flushTimerFired() {
	w.mu.Lock()
	w.flushScheduled = false
	w.timer = nil
	if w.stopped {
		w.mu.Unlock()
		return
	}
	w.lastFlush = time.Now()
	snapshot := w.buf.String()
	w.mu.Unlock()
	w.publish(snapshot)
}

func (w *depsStreamWriter) publish(snapshot string) {
	app := w.app
	seq := w.seq
	app.postUI(func() {
		if seq != app.depsActionSeq {
			return
		}
		app.depsActionOutput = snapshot
	})
}

func (w *depsStreamWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *depsStreamWriter) Stop() {
	w.mu.Lock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.flushScheduled = false
	w.mu.Unlock()
}

func (a *App) cancelDepsAction() {
	if a.depsActionCancel != nil {
		a.depsActionCancel()
		a.depsActionCancel = nil
	}
}

func (a *App) activeProfilesForModule(mod deps.ModuleDescriptor) []string {
	key := depsModuleKey(mod)
	pm := a.depsActiveProfiles[key]
	if len(pm) == 0 {
		return nil
	}
	var out []string
	for _, prof := range mod.Profiles {
		if pm[prof] {
			out = append(out, prof)
		}
	}
	var extra []string
	for prof, on := range pm {
		if on && !slices.Contains(out, prof) {
			extra = append(extra, prof)
		}
	}
	sort.Strings(extra)
	return append(out, extra...)
}

// runDepsActionAsync cancels any in-flight build action, streams live command output
// into the collapsible action output drawer, reloads the module's dependency graph on
// success, invalidates cached external libraries, and notifies via toast.
func (a *App) runDepsActionAsync(mod deps.ModuleDescriptor, action deps.BuildAction) {
	if a.eng == nil || strings.TrimSpace(action.ID) == "" {
		return
	}
	a.ensureDepsState()
	a.syncDepsToolchainEnv()
	a.cancelDepsAction()

	a.depsActionSeq++
	seq := a.depsActionSeq
	ctx, cancel := context.WithTimeout(context.Background(), depsActionTimeout)
	a.depsActionCancel = cancel

	title := strings.TrimSpace(action.Label)
	if title == "" {
		title = action.ID
	}
	if mod.Name != "" {
		title = mod.Name + " · " + title
	}
	a.depsActionRunning = true
	a.depsActionTitle = title
	a.depsActionOutput = ""
	a.depsExpandedNodes["drawer:output"] = true
	a.statusMsg = a.tr("正在执行构建任务: ", "Running build action: ") + title

	opts := deps.ActionOpts{
		Profiles:  a.activeProfilesForModule(mod),
		SkipTests: a.depsSkipTests,
		Offline:   a.depsOffline,
	}
	eng := a.eng
	writer := newDepsStreamWriter(a, seq)

	go func() {
		defer cancel()
		err := eng.DepsRunAction(ctx, mod, action.ID, opts, writer)
		writer.Stop()
		finalOut := writer.String()

		a.postUI(func() {
			if a.eng != eng || seq != a.depsActionSeq {
				return
			}
			a.depsActionRunning = false
			a.depsActionCancel = nil
			a.depsActionOutput = finalOut

			if err != nil {
				if errors.Is(err, context.Canceled) {
					if a.depsActionOutput != "" && !strings.HasSuffix(a.depsActionOutput, "\n") {
						a.depsActionOutput += "\n"
					}
					a.depsActionOutput += a.tr("[已取消]", "[Cancelled]")
					a.statusMsg = a.tr("已取消构建任务: ", "Cancelled build action: ") + title
					return
				}
				if a.depsActionOutput != "" && !strings.HasSuffix(a.depsActionOutput, "\n") {
					a.depsActionOutput += "\n"
				}
				a.depsActionOutput += "ERROR: " + err.Error()
				a.statusMsg = fmt.Sprintf(a.tr("构建任务失败 (%s): %v", "Build action failed (%s): %v"), title, err)
				a.notifyToast(a.tr("构建任务失败", "Build Action Failed"), fmt.Sprintf("%s: %v", title, err), "error")
				return
			}

			a.invalidateExternalLibraries(true)
			if a.manifestDirtyPaths != nil && mod.ManifestPath != "" {
				delete(a.manifestDirtyPaths, mod.ManifestPath)
			}
			a.loadDepsGraphAsync(mod)
			a.statusMsg = a.tr("构建任务完成: ", "Build action completed: ") + title
			a.notifyToast(a.tr("构建任务完成", "Build Action Completed"), title, "success")
		})
	}()
}

// checkDepsUpdatesAsync queries every detected module off the UI thread for newer
// dependency versions, merges LatestVersion onto matching DependencyNodes, and shows
// a summary toast.
func (a *App) checkDepsUpdatesAsync() {
	if a.eng == nil || a.depsUpdatingUpdates {
		return
	}
	a.ensureDepsState()
	a.syncDepsToolchainEnv()

	mods := flattenDepsModules(a.depsModules)
	if len(mods) == 0 {
		a.refreshDepsModules(false)
		mods = flattenDepsModules(a.depsModules)
	}
	if len(mods) == 0 {
		a.notifyToast(a.tr("未检测到构建模块", "No Build Modules Detected"), a.tr("当前工作区未发现受支持的构建清单", "No supported build manifests found in workspace"), "info")
		return
	}

	a.depsUpdatingUpdates = true
	a.statusMsg = a.tr("正在检查依赖更新...", "Checking dependency updates...")
	eng := a.eng
	depsSeq := a.depsSeq

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), depsUpdatesTimeout)
		defer cancel()

		type modUpdateRes struct {
			key      string
			outdated []deps.OutdatedDep
		}
		var (
			results []modUpdateRes
			errs    []string
		)
		for _, mod := range mods {
			if ctx.Err() != nil {
				break
			}
			outdated, err := eng.DepsCheckUpdates(ctx, mod)
			if err != nil {
				if errors.Is(err, deps.ErrNotSupported) {
					continue
				}
				errs = append(errs, fmt.Sprintf("%s: %v", mod.Name, err))
				continue
			}
			results = append(results, modUpdateRes{
				key:      depsModuleKey(mod),
				outdated: outdated,
			})
		}

		a.postUI(func() {
			if a.eng != eng || a.depsSeq != depsSeq {
				return
			}
			a.ensureDepsState()
			a.depsUpdatingUpdates = false

			totalOutdated := 0
			seenOutdated := make(map[string]bool)
			for _, res := range results {
				if g := a.depsGraphs[res.key]; g != nil {
					applyOutdatedToGraph(g, res.outdated)
				}
				for _, o := range res.outdated {
					if o.ID == "" || o.Latest == "" || o.Latest == o.Current {
						continue
					}
					tok := res.key + "\x00" + o.ID
					if !seenOutdated[tok] {
						seenOutdated[tok] = true
						totalOutdated++
					}
				}
			}

			if len(errs) > 0 && totalOutdated == 0 && len(results) == 0 {
				a.statusMsg = a.tr("检查更新失败: ", "Update check failed: ") + errs[0]
				a.notifyToast(a.tr("检查依赖更新失败", "Update Check Failed"), errs[0], "error")
				return
			}
			if totalOutdated > 0 {
				msg := fmt.Sprintf(a.tr("共发现 %d 个可升级依赖，点击绿色 ↑ 徽标即可升级", "Found %d outdated dependenc(ies); click a green ↑ badge to upgrade"), totalOutdated)
				a.statusMsg = msg
				a.notifyToast(a.tr("发现依赖更新", "Updates Available"), msg, "info")
				return
			}
			msg := a.tr("所有已检测模块的依赖均为最新版本", "All detected dependencies are up to date")
			a.statusMsg = msg
			a.notifyToast(a.tr("依赖均为最新", "Dependencies Up to Date"), msg, "success")
		})
	}()
}

// checkDepsVulnsAsync runs vulnerability checks across detected modules off the UI
// thread, attaches matching VulnAlerts onto DependencyNodes, and shows a summary toast.
func (a *App) checkDepsVulnsAsync() {
	if a.eng == nil || a.depsCheckingVulns {
		return
	}
	a.ensureDepsState()
	a.syncDepsToolchainEnv()

	mods := flattenDepsModules(a.depsModules)
	if len(mods) == 0 {
		a.refreshDepsModules(false)
		mods = flattenDepsModules(a.depsModules)
	}
	if len(mods) == 0 {
		a.notifyToast(a.tr("未检测到构建模块", "No Build Modules Detected"), a.tr("当前工作区未发现受支持的构建清单", "No supported build manifests found in workspace"), "info")
		return
	}

	a.depsCheckingVulns = true
	a.statusMsg = a.tr("正在运行安全漏洞审计...", "Running vulnerability audit...")
	eng := a.eng
	depsSeq := a.depsSeq

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), depsVulnsTimeout)
		defer cancel()

		type modVulnRes struct {
			key    string
			alerts []deps.VulnAlert
		}
		var (
			results      []modVulnRes
			errs         []string
			anySupported bool
		)
		for _, mod := range mods {
			if ctx.Err() != nil {
				break
			}
			alerts, err := eng.DepsCheckVulns(ctx, mod)
			if err != nil {
				if errors.Is(err, deps.ErrNotSupported) {
					continue
				}
				errs = append(errs, fmt.Sprintf("%s: %v", mod.Name, err))
				continue
			}
			anySupported = true
			results = append(results, modVulnRes{
				key:    depsModuleKey(mod),
				alerts: alerts,
			})
		}

		a.postUI(func() {
			if a.eng != eng || a.depsSeq != depsSeq {
				return
			}
			a.ensureDepsState()
			a.depsCheckingVulns = false

			totalAlerts := 0
			seenAlerts := make(map[string]bool)
			for _, res := range results {
				if g := a.depsGraphs[res.key]; g != nil {
					applyVulnsToGraph(g, res.alerts)
				}
				for _, al := range res.alerts {
					tok := res.key + "\x00" + al.ID + "\x00" + al.Module
					if !seenAlerts[tok] {
						seenAlerts[tok] = true
						totalAlerts++
					}
				}
			}

			if len(errs) > 0 && !anySupported {
				a.statusMsg = a.tr("安全审计失败: ", "Vulnerability audit failed: ") + errs[0]
				a.notifyToast(a.tr("安全漏洞审计失败", "Vulnerability Audit Failed"), errs[0], "error")
				return
			}
			if !anySupported {
				msg := a.tr("当前检测到的构建系统暂不支持内置安全审计", "No detected provider supports built-in vulnerability auditing")
				a.statusMsg = msg
				a.notifyToast(a.tr("安全审计提示", "Vulnerability Audit"), msg, "info")
				return
			}
			if totalAlerts > 0 {
				msg := fmt.Sprintf(a.tr("共检出 %d 条安全漏洞告警，悬停红色 ⚠ 徽标查看详情", "Detected %d vulnerability alert(s); hover red ⚠ badges for details"), totalAlerts)
				a.statusMsg = msg
				a.notifyToast(a.tr("发现安全漏洞", "Vulnerabilities Found"), msg, "warning")
				return
			}
			msg := a.tr("未发现已知可达安全漏洞", "No known reachable vulnerabilities found")
			a.statusMsg = msg
			a.notifyToast(a.tr("安全审计通过", "Security Audit Clean"), msg, "success")
		})
	}()
}

// upgradeDepAsync upgrades depID to latestVer off the UI thread, streaming progress
// into the build output drawer and reloading the module graph upon completion.
func (a *App) upgradeDepAsync(mod deps.ModuleDescriptor, depID, latestVer string) {
	depID = strings.TrimSpace(depID)
	latestVer = strings.TrimSpace(latestVer)
	if a.eng == nil || depID == "" {
		return
	}
	a.ensureDepsState()
	a.syncDepsToolchainEnv()
	a.cancelDepsAction()

	a.depsActionSeq++
	seq := a.depsActionSeq
	ctx, cancel := context.WithTimeout(context.Background(), depsUpgradeTimeout)
	a.depsActionCancel = cancel

	displayVer := latestVer
	if displayVer == "" {
		displayVer = "latest"
	}
	title := fmt.Sprintf(a.tr("升级 %s → %s", "Upgrade %s → %s"), depID, displayVer)
	a.depsActionRunning = true
	a.depsActionTitle = title
	a.depsActionOutput = ""
	a.depsExpandedNodes["drawer:output"] = true
	a.statusMsg = a.tr("正在升级依赖: ", "Upgrading dependency: ") + depID + "@" + displayVer

	eng := a.eng
	writer := newDepsStreamWriter(a, seq)

	go func() {
		defer cancel()
		err := eng.DepsUpgrade(ctx, mod, depID, latestVer, writer)
		writer.Stop()
		finalOut := writer.String()

		a.postUI(func() {
			if a.eng != eng || seq != a.depsActionSeq {
				return
			}
			a.depsActionRunning = false
			a.depsActionCancel = nil
			a.depsActionOutput = finalOut

			if err != nil {
				if errors.Is(err, context.Canceled) {
					a.statusMsg = a.tr("已取消依赖升级: ", "Cancelled dependency upgrade: ") + depID
					return
				}
				if a.depsActionOutput != "" && !strings.HasSuffix(a.depsActionOutput, "\n") {
					a.depsActionOutput += "\n"
				}
				a.depsActionOutput += "ERROR: " + err.Error()
				a.statusMsg = fmt.Sprintf(a.tr("依赖升级失败 (%s): %v", "Dependency upgrade failed (%s): %v"), depID, err)
				a.notifyToast(a.tr("升级依赖失败", "Dependency Upgrade Failed"), fmt.Sprintf("%s: %v", depID, err), "error")
				return
			}

			a.invalidateExternalLibraries(true)
			a.loadDepsGraphAsync(mod)
			msg := depID + "@" + displayVer
			a.statusMsg = a.tr("依赖已升级: ", "Dependency upgraded: ") + msg
			a.notifyToast(a.tr("依赖升级成功", "Dependency Upgraded"), msg, "success")
		})
	}()
}

// preserveGraphDecorations carries over LatestVersion and Vulns from prev onto next
// when a dependency's resolved version has not changed.
func preserveGraphDecorations(prev, next *deps.DependencyGraph) {
	if prev == nil || next == nil {
		return
	}
	type prevDeco struct {
		version string
		latest  string
		vulns   []deps.VulnAlert
	}
	decoByID := make(map[string]prevDeco)
	seen := make(map[*deps.DependencyNode]bool)
	var collect func(nodes []*deps.DependencyNode)
	collect = func(nodes []*deps.DependencyNode) {
		for _, n := range nodes {
			if n == nil || seen[n] {
				continue
			}
			seen[n] = true
			if n.ID != "" && (n.LatestVersion != "" || len(n.Vulns) > 0) {
				decoByID[n.ID] = prevDeco{
					version: n.Version,
					latest:  n.LatestVersion,
					vulns:   slices.Clone(n.Vulns),
				}
			}
			if len(n.Children) > 0 {
				collect(n.Children)
			}
		}
	}
	collect(prev.Nodes)

	if len(decoByID) == 0 && len(prev.Vulns) == 0 {
		return
	}
	seenNext := make(map[*deps.DependencyNode]bool)
	var apply func(nodes []*deps.DependencyNode)
	apply = func(nodes []*deps.DependencyNode) {
		for _, n := range nodes {
			if n == nil || seenNext[n] {
				continue
			}
			seenNext[n] = true
			if d, ok := decoByID[n.ID]; ok {
				if n.LatestVersion == "" && d.latest != "" && d.latest != n.Version {
					n.LatestVersion = d.latest
				}
				if len(n.Vulns) == 0 && len(d.vulns) > 0 && d.version == n.Version {
					n.Vulns = slices.Clone(d.vulns)
				}
			}
			if len(n.Children) > 0 {
				apply(n.Children)
			}
		}
	}
	apply(next.Nodes)
	if len(next.Vulns) == 0 && len(prev.Vulns) > 0 {
		next.Vulns = slices.Clone(prev.Vulns)
	}
}

func applyOutdatedToGraph(g *deps.DependencyGraph, outdated []deps.OutdatedDep) {
	if g == nil {
		return
	}
	latestByID := make(map[string]string, len(outdated))
	for _, o := range outdated {
		if o.ID != "" && o.Latest != "" {
			latestByID[o.ID] = o.Latest
		}
	}
	seen := make(map[*deps.DependencyNode]bool)
	var visit func(nodes []*deps.DependencyNode)
	visit = func(nodes []*deps.DependencyNode) {
		for _, n := range nodes {
			if n == nil || seen[n] {
				continue
			}
			seen[n] = true
			if latest, ok := latestByID[n.ID]; ok && latest != n.Version {
				n.LatestVersion = latest
			} else {
				n.LatestVersion = ""
			}
			if len(n.Children) > 0 {
				visit(n.Children)
			}
		}
	}
	visit(g.Nodes)
}

func applyVulnsToGraph(g *deps.DependencyGraph, alerts []deps.VulnAlert) {
	if g == nil {
		return
	}
	g.Vulns = slices.Clone(alerts)
	byMod := make(map[string][]deps.VulnAlert)
	for _, al := range alerts {
		key := strings.TrimSpace(al.Module)
		if key != "" {
			byMod[key] = append(byMod[key], al)
		}
	}
	seen := make(map[*deps.DependencyNode]bool)
	var visit func(nodes []*deps.DependencyNode)
	visit = func(nodes []*deps.DependencyNode) {
		for _, n := range nodes {
			if n == nil || seen[n] {
				continue
			}
			seen[n] = true
			n.Vulns = nil
			if list := byMod[n.ID]; len(list) > 0 {
				n.Vulns = slices.Clone(list)
			} else if n.Name != "" && n.Name != n.ID {
				if list := byMod[n.Name]; len(list) > 0 {
					n.Vulns = slices.Clone(list)
				}
			}
			if len(n.Children) > 0 {
				visit(n.Children)
			}
		}
	}
	visit(g.Nodes)
}

// depsSidebarBody renders the M3 Dependencies & Build sidebar panel.
func (a *App) depsSidebarBody(c *ui.Context, p theme.Palette) {
	a.ensureDepsState()

	// 1. Compact top toolbar
	ui.Row(c.Key("deps-toolbar")).FillWidth().Padding(4, 8, 3, 8).Gap(4).Wrap().AlignItems(ui.Center).Children(func() {
		if wincIconBtn(c, p, "deps-reload-btn", theme.IconRefresh, 22, false, false,
			a.tr("重新检测模块并刷新依赖图", "Reload modules & dependency graphs")) {
			a.refreshDepsModules(true)
		}

		// Direct-only filter toggle pill
		if depsTogglePill(c, p, "deps-direct-toggle", a.tr("直接依赖", "Direct"), a.depsDirectOnly, p.Accent,
			a.tr("仅显示直接依赖，隐藏间接传递依赖", "Show direct dependencies only")) {
			a.depsDirectOnly = !a.depsDirectOnly
		}

		// Check updates button
		if depsActionPill(c, p, "deps-check-updates", a.tr("检查更新", "Updates"), a.depsUpdatingUpdates, p.Success,
			a.tr("查询各模块可升级的依赖版本", "Check for outdated dependencies")) {
			a.checkDepsUpdatesAsync()
		}

		// Security vulnerability audit button
		if depsActionPill(c, p, "deps-check-vulns", a.tr("安全审计", "Vuln"), a.depsCheckingVulns, p.Error,
			a.tr("运行漏洞扫描（如 govulncheck）", "Run vulnerability audit")) {
			a.checkDepsVulnsAsync()
		}

		// Offline (-o) toggle pill
		if depsTogglePill(c, p, "deps-offline-toggle", a.tr("离线 (-o)", "Offline (-o)"), a.depsOffline, p.Warning,
			a.tr("离线模式执行构建动作 (GOPROXY=off / -o)", "Run build actions in offline mode (-o)")) {
			a.depsOffline = !a.depsOffline
		}
	})

	// 2. Search / Filter input
	ui.Row(c.Key("deps-filter-row")).FillWidth().Padding(2, 8, 4, 8).Gap(4).AlignItems(ui.Center).Children(func() {
		ui.SearchField(c.Key("deps-filter-input"), &a.depsFilterQuery).Grow(1).
			Placeholder(a.tr("筛选依赖 / 任务...", "Filter dependencies / tasks..."))
	})

	// 3. Toolchain Env chip (shown when any loaded graph reports Env.Tool or Env.Version)
	if env, ok := a.primaryDepsToolchainEnv(); ok {
		chipLabel, chipTip := a.formatToolchainChip(env)
		ui.Row(c.Key("deps-toolchain-chip")).FillWidth().Padding(0, 8, 4, 8).Children(func() {
			pill := ui.Row(c.Key("deps-toolchain-pill")).FillWidth().Height(22).Padding(0, 7).Gap(5).
				AlignItems(ui.Center).Radius(theme.RadiusRow).Background(p.GroupBg.Alpha(0.75)).
				BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer).
				Tooltip(chipTip).Transition(theme.HoverTransition())
			if pill.Hovered() {
				pill.Background(p.Hover).BorderColor(p.Accent.Alpha(0.45))
			}
			pill.Children(func() {
				theme.DrawIcon(c, theme.IconGear, 11, p.Accent)
				ui.Text(c, chipLabel).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			})
			if pill.Clicked() {
				a.openSettings("lsp")
			}
		})
	}

	// 4. Scrollable Module Tree
	q := strings.ToLower(strings.TrimSpace(a.depsFilterQuery))
	ui.Scroll(c.Key("deps-tree-scroll")).Grow(1).FillWidth().TrackScroll(&a.depsScroll).Children(func() {
		ui.Column(c).FillWidth().Padding(2, 6, 8, 6).Gap(4).Children(func() {
			if len(a.depsModules) == 0 {
				ui.Column(c.Key("deps-empty-state")).FillWidth().Padding(24, 12).Gap(8).Center().Children(func() {
					theme.DrawIcon(c, theme.IconCube, 22, p.TextDim)
					ui.Text(c, a.tr("未检测到构建模块", "No Build Modules Detected")).
						FontSize(12).Bold().TextColor(p.TextMuted)
					ui.Text(c, a.tr("自动支持 Go (go.mod / go.work)、Maven (pom.xml) 等项目清单", "Supports Go (go.mod / go.work), Maven (pom.xml), and more")).
						FontSize(10.5).TextColor(p.TextDim).Wrap()
					if wincPillBtn(c, p, "deps-empty-detect", a.tr("重新检测", "Detect Modules"), false) {
						a.refreshDepsModules(true)
					}
				})
				return
			}

			for idx, mod := range a.depsModules {
				a.renderDepsModule(c, p, mod, fmt.Sprintf("%d", idx), 0, q)
			}
		})
	})

	// 5. Bottom collapsible Action Output drawer
	if a.depsActionRunning || a.depsActionOutput != "" {
		a.renderDepsActionOutputDrawer(c, p)
	}
}

func (a *App) primaryDepsToolchainEnv() (deps.ToolchainEnv, bool) {
	for _, mod := range flattenDepsModules(a.depsModules) {
		if g := a.depsGraphs[depsModuleKey(mod)]; g != nil {
			if strings.TrimSpace(g.Env.Tool) != "" || strings.TrimSpace(g.Env.Version) != "" {
				return g.Env, true
			}
		}
	}
	// Deterministic fallback if a graph was populated directly into depsGraphs.
	keys := make([]string, 0, len(a.depsGraphs))
	for k := range a.depsGraphs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		g := a.depsGraphs[k]
		if g != nil && (strings.TrimSpace(g.Env.Tool) != "" || strings.TrimSpace(g.Env.Version) != "") {
			return g.Env, true
		}
	}
	return deps.ToolchainEnv{}, false
}

func (a *App) formatToolchainChip(env deps.ToolchainEnv) (label, tooltip string) {
	tool := formatToolchainToolName(env.Tool)
	ver := strings.TrimSpace(env.Version)
	head := strings.TrimSpace(tool + " " + ver)
	if head == "" {
		head = a.tr("工具链", "Toolchain")
	}

	extra := ""
	if proxy := strings.TrimSpace(env.Vars["GOPROXY"]); proxy != "" {
		extra = "GOPROXY=" + proxy
	} else if strings.EqualFold(env.Tool, "go") && strings.TrimSpace(a.cfg.GoProxy) != "" {
		extra = "GOPROXY=" + strings.TrimSpace(a.cfg.GoProxy)
	} else if home := strings.TrimSpace(env.Home); home != "" {
		extra = filepath.Base(home)
	}
	label = head
	if extra != "" {
		label += " · " + extra
	}

	var tipLines []string
	tipLines = append(tipLines, head)
	if env.Home != "" {
		tipLines = append(tipLines, "HOME: "+env.Home)
	}
	if env.CacheDir != "" {
		tipLines = append(tipLines, "CACHE: "+env.CacheDir)
	}
	if len(env.Vars) > 0 {
		var keys []string
		for k := range env.Vars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if v := strings.TrimSpace(env.Vars[k]); v != "" {
				tipLines = append(tipLines, k+"="+v)
			}
		}
	}
	tipLines = append(tipLines, a.tr("点击打开构建与工具链设置", "Click to open build & toolchain settings"))
	return label, strings.Join(tipLines, "\n")
}

func formatToolchainToolName(tool string) string {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "go":
		return "Go"
	case "maven", "mvn":
		return "Maven"
	case "gradle":
		return "Gradle"
	case "cargo", "rust":
		return "Cargo"
	case "node", "npm", "pnpm", "yarn":
		return "Node"
	case "python", "pip", "uv":
		return "Python"
	default:
		return strings.TrimSpace(tool)
	}
}

func depsProviderBadge(providerID string, p theme.Palette) (code string, col ui.Color) {
	pick := func(darkHex, lightHex string) ui.Color {
		if p.Dark {
			return ui.Hex(darkHex)
		}
		return ui.Hex(lightHex)
	}
	switch strings.ToLower(strings.TrimSpace(providerID)) {
	case "go":
		return "GO", pick("#4AD4F2", "#00799A")
	case "maven":
		return "MVN", pick("#D48CF0", "#8635A6")
	case "gradle":
		return "GRD", pick("#50D1BD", "#0F7B6C")
	case "cargo":
		return "RS", pick("#EC8A62", "#B53E0B")
	case "node":
		return "NPM", pick("#5FBFA0", "#147D5B")
	case "python":
		return "PY", pick("#73ADFF", "#265EA6")
	default:
		up := strings.ToUpper(strings.TrimSpace(providerID))
		if len(up) > 4 {
			up = up[:4]
		}
		if up == "" {
			up = "MOD"
		}
		return up, p.Accent
	}
}

func (a *App) renderDepsModule(c *ui.Context, p theme.Palette, mod deps.ModuleDescriptor, pathIdx string, depth int, q string) {
	modKey := depsModuleKey(mod)
	expandKey := "mod:" + modKey
	expanded, hasExp := a.depsExpandedNodes[expandKey]
	if !hasExp {
		expanded = depth == 0
	}
	if q != "" {
		expanded = true
	}

	graph := a.depsGraphs[modKey]
	isLoading := a.depsLoading[modKey]
	errMsg := a.depsErrors[modKey]
	badgeCode, badgeCol := depsProviderBadge(mod.ProviderID, p)

	indent := float32(depth) * 12

	ui.Column(c.Key("deps-mod-wrap:" + pathIdx + ":" + modKey)).FillWidth().Gap(2).Children(func() {
		// Module header row
		hdr := ui.Row(c.Key("deps-mod-hdr:"+pathIdx+":"+modKey)).FillWidth().Height(25).
			Padding(0, 6, 0, 4+indent).Gap(5).AlignItems(ui.Center).
			Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
			Tooltip(mod.ManifestPath).Transition(theme.HoverTransition())
		if hdr.Hovered() {
			hdr.Background(p.Hover)
		}
		hdr.Children(func() {
			chev := theme.IconChevR
			if expanded {
				chev = theme.IconChevD
			}
			theme.DrawIcon(c, chev, 11, p.TextDim)

			// Provider badge pill (GO / MVN / GRD / RS / NPM / PY)
			ui.Row(c).Height(16).Padding(0, 4).Center().Radius(3).Shrink(0).
				Background(badgeCol.Alpha(0.16)).Children(func() {
				ui.Text(c, badgeCode).FontSize(8.8).Bold().TextColor(badgeCol).SingleLine()
			})

			name := mod.Name
			if name == "" {
				name = filepath.Base(mod.RootDir)
			}
			ui.Text(c, name).FontSize(12).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")

			if mod.Version != "" {
				ui.Text(c, mod.Version).FontSize(10).TextColor(p.TextMuted).Shrink(0).SingleLine()
			}
			if isLoading {
				wincSpinner(c, 11, p.Accent)
			}
		})
		hdr.ContextMenu(func(m *ui.Menu) {
			if mod.ManifestPath != "" {
				if m.Item(a.tr("打开清单文件", "Open Manifest File")).Chosen() {
					a.openFileTab(mod.ManifestPath)
				}
			}
			if m.Item(a.tr("重新加载依赖图", "Reload Dependency Graph")).Chosen() {
				a.loadDepsGraphAsync(mod)
			}
			if target := mod.ManifestPath; target != "" {
				if m.Item(a.tr("在访达中显示", "Reveal in File Manager")).Chosen() {
					revealInOSFileManager(target)
				}
			} else if mod.RootDir != "" {
				if m.Item(a.tr("在访达中显示", "Reveal in File Manager")).Chosen() {
					revealInOSFileManager(mod.RootDir)
				}
			}
			m.Separator()
			if m.Item(a.tr("复制模块名", "Copy Module Name")).Chosen() {
				c.WriteClipboard(mod.Name)
				a.statusMsg = a.tr("已复制模块名: ", "Copied module name: ") + mod.Name
			}
		})
		if hdr.Clicked() {
			a.depsExpandedNodes[expandKey] = !expanded
		}

		if !expanded {
			return
		}

		// Error banner if graph loading failed
		if errMsg != "" {
			ui.Row(c.Key("deps-mod-err:"+pathIdx+":"+modKey)).FillWidth().
				Padding(4, 8, 4, 16+indent).Gap(6).AlignItems(ui.Center).
				Radius(theme.RadiusRow).Background(p.Error.Alpha(0.10)).Children(func() {
				ui.Text(c, errMsg).FontSize(10.5).TextColor(p.Error).Grow(1).MinWidth(0).Wrap()
			})
		}

		// Profiles bar (when len(mod.Profiles) > 0) + Skip Tests toggle (always visible for Maven/Gradle)
		provLower := strings.ToLower(strings.TrimSpace(mod.ProviderID))
		if len(mod.Profiles) > 0 || provLower == "maven" || provLower == "gradle" {
			skipTip := a.tr("构建时跳过测试 (-DskipTests)", "Skip tests during build actions (-DskipTests)")
			if provLower == "gradle" {
				skipTip = a.tr("构建时跳过测试 (-x test)", "Skip tests during build actions (-x test)")
			}
			ui.Row(c.Key("deps-prof-bar:"+pathIdx+":"+modKey)).FillWidth().
				Padding(2, 6, 3, 16+indent).Gap(4).Wrap().AlignItems(ui.Center).Children(func() {
				if len(mod.Profiles) > 0 {
					ui.Text(c, "Profiles").FontSize(10).Bold().TextColor(p.TextDim).Shrink(0)
					pm := a.depsActiveProfiles[modKey]
					for _, prof := range mod.Profiles {
						active := pm != nil && pm[prof]
						if depsTogglePill(c, p, "deps-prof:"+pathIdx+":"+modKey+":"+prof, prof, active, p.Accent,
							fmt.Sprintf(a.tr("切换 Profile: %s", "Toggle Profile: %s"), prof)) {
							if a.depsActiveProfiles[modKey] == nil {
								a.depsActiveProfiles[modKey] = make(map[string]bool)
							}
							a.depsActiveProfiles[modKey][prof] = !active
						}
					}
				}
				if depsTogglePill(c, p, "deps-skiptests:"+pathIdx+":"+modKey, "Skip Tests", a.depsSkipTests, p.Warning, skipTip) {
					a.depsSkipTests = !a.depsSkipTests
				}
			})
		}

		// Child modules (go.work members, Maven <modules>, etc.)
		for cIdx, child := range mod.Children {
			a.renderDepsModule(c, p, child, fmt.Sprintf("%s.%d", pathIdx, cIdx), depth+1, q)
		}

		// Lifecycle / Actions collapsible group
		var actions []deps.BuildAction
		if a.eng != nil {
			actions = a.eng.DepsActions(mod)
		}
		filteredActions := filterDepsActions(actions, q)
		if len(actions) > 0 && (q == "" || len(filteredActions) > 0) {
			actGroupKey := "act:" + modKey
			actOpen, hasActOpen := a.depsExpandedNodes[actGroupKey]
			if !hasActOpen {
				actOpen = depth == 0
			}
			if q != "" {
				actOpen = true
			}
			actHdr := ui.Row(c.Key("deps-act-hdr:"+pathIdx+":"+modKey)).FillWidth().Height(22).
				Padding(0, 6, 0, 14+indent).Gap(4).AlignItems(ui.Center).
				Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
			if actHdr.Hovered() {
				actHdr.Background(p.Hover)
			}
			actHdr.Children(func() {
				chev := theme.IconChevR
				if actOpen {
					chev = theme.IconChevD
				}
				theme.DrawIcon(c, chev, 10, p.TextDim)
				ui.Text(c, a.tr("Lifecycle / Actions", "Lifecycle / Actions")).
					FontSize(11).Bold().TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine()
				ui.Textf(c, "%d", len(filteredActions)).FontSize(10).TextColor(p.TextDim).Shrink(0)
			})
			if actHdr.Clicked() {
				a.depsExpandedNodes[actGroupKey] = !actOpen
			}

			if actOpen {
				for _, act := range filteredActions {
					action := act
					row := ui.Row(c.Key("deps-act:"+pathIdx+":"+modKey+":"+action.ID)).FillWidth().Height(23).
						Padding(0, 6, 0, 26+indent).Gap(6).AlignItems(ui.Center).
						Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
						Tooltip(action.Description).Transition(theme.HoverTransition())
					hovered := row.Hovered()
					if hovered {
						row.Background(p.Hover)
					}
					row.Children(func() {
						playCol := p.Accent
						if hovered {
							playCol = p.Success
						}
						theme.DrawIcon(c, theme.IconPlay, 9.5, playCol)
						ui.Text(c, action.Label).FontSize(11.5).TextColor(p.Text).
							Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if action.Group != "" {
							ui.Text(c, action.Group).FontSize(9.5).TextColor(p.TextDim).Shrink(0).SingleLine()
						}
					})
					if row.Clicked() {
						a.runDepsActionAsync(mod, action)
					}
				}
			}
		}

		// Dependencies collapsible group
		depGroupKey := "deps:" + modKey
		depOpen, hasDepOpen := a.depsExpandedNodes[depGroupKey]
		if !hasDepOpen {
			depOpen = true
		}
		if q != "" {
			depOpen = true
		}

		var allNodes []*deps.DependencyNode
		if graph != nil {
			allNodes = graph.Nodes
		}
		visibleNodes := filterDepsNodes(allNodes, a.depsDirectOnly, q)

		depHdr := ui.Row(c.Key("deps-grp-hdr:"+pathIdx+":"+modKey)).FillWidth().Height(22).
			Padding(0, 6, 0, 14+indent).Gap(4).AlignItems(ui.Center).
			Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
		if depHdr.Hovered() {
			depHdr.Background(p.Hover)
		}
		depHdr.Children(func() {
			chev := theme.IconChevR
			if depOpen {
				chev = theme.IconChevD
			}
			theme.DrawIcon(c, chev, 10, p.TextDim)
			ui.Text(c, a.tr("Dependencies", "Dependencies")).
				FontSize(11).Bold().TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine()
			if graph != nil {
				if len(visibleNodes) != len(allNodes) {
					ui.Textf(c, "%d/%d", len(visibleNodes), len(allNodes)).FontSize(10).TextColor(p.TextDim).Shrink(0)
				} else {
					ui.Textf(c, "%d", len(visibleNodes)).FontSize(10).TextColor(p.TextDim).Shrink(0)
				}
			} else if isLoading {
				ui.Text(c, a.tr("加载中...", "Loading...")).FontSize(10).TextColor(p.TextDim).Shrink(0)
			}
		})
		if depHdr.Clicked() {
			a.depsExpandedNodes[depGroupKey] = !depOpen
		}

		if depOpen {
			if graph == nil {
				msg := a.tr("暂无依赖图快照，点击刷新加载", "No dependency graph loaded; click reload")
				if isLoading {
					msg = a.tr("正在解析依赖图...", "Resolving dependency graph...")
				}
				ui.Row(c.Key("deps-grp-empty:"+pathIdx+":"+modKey)).FillWidth().Padding(3, 8, 3, 28+indent).Children(func() {
					ui.Text(c, msg).FontSize(10.5).TextColor(p.TextDim).SingleLine().Ellipsis("…")
				})
			} else if len(visibleNodes) == 0 {
				msg := a.tr("无外部依赖", "No dependencies")
				if len(allNodes) > 0 {
					msg = a.tr("无匹配依赖项", "No matching dependencies")
				}
				ui.Row(c.Key("deps-grp-none:"+pathIdx+":"+modKey)).FillWidth().Padding(3, 8, 3, 28+indent).Children(func() {
					ui.Text(c, msg).FontSize(10.5).TextColor(p.TextDim).SingleLine().Ellipsis("…")
				})
			} else {
				for nIdx, fn := range visibleNodes {
					a.renderDepsNode(c, p, mod, fn, fmt.Sprintf("%s/%d", pathIdx, nIdx), depth+1, q)
				}
			}
		}
	})
}

type filteredDepNode struct {
	node          *deps.DependencyNode
	children      []filteredDepNode
	matchedBranch bool
}

func filterDepsActions(actions []deps.BuildAction, q string) []deps.BuildAction {
	if q == "" {
		return actions
	}
	var out []deps.BuildAction
	for _, act := range actions {
		if strings.Contains(strings.ToLower(act.Label), q) ||
			strings.Contains(strings.ToLower(act.ID), q) ||
			strings.Contains(strings.ToLower(act.Group), q) ||
			strings.Contains(strings.ToLower(act.Description), q) {
			out = append(out, act)
		}
	}
	return out
}

func filterDepsNodes(nodes []*deps.DependencyNode, directOnly bool, q string) []filteredDepNode {
	if len(nodes) == 0 {
		return nil
	}
	var walk func(list []*deps.DependencyNode, ancestors map[*deps.DependencyNode]bool) []filteredDepNode
	walk = func(list []*deps.DependencyNode, ancestors map[*deps.DependencyNode]bool) []filteredDepNode {
		var out []filteredDepNode
		for _, n := range list {
			if n == nil || ancestors[n] {
				continue
			}
			if directOnly && !n.Direct {
				continue
			}
			ancestors[n] = true
			children := walk(n.Children, ancestors)
			delete(ancestors, n)

			if q == "" {
				out = append(out, filteredDepNode{node: n, children: children})
				continue
			}
			selfMatch := depsNodeMatchesQuery(n, q)
			if selfMatch || len(children) > 0 {
				out = append(out, filteredDepNode{
					node:          n,
					children:      children,
					matchedBranch: len(children) > 0,
				})
			}
		}
		return out
	}
	return walk(nodes, make(map[*deps.DependencyNode]bool))
}

func depsNodeMatchesQuery(n *deps.DependencyNode, q string) bool {
	if n == nil || q == "" {
		return true
	}
	if strings.Contains(strings.ToLower(n.Name), q) ||
		strings.Contains(strings.ToLower(n.ID), q) ||
		strings.Contains(strings.ToLower(n.Group), q) ||
		strings.Contains(strings.ToLower(n.Version), q) ||
		strings.Contains(strings.ToLower(n.Scope), q) ||
		strings.Contains(strings.ToLower(n.LatestVersion), q) ||
		strings.Contains(strings.ToLower(n.Replace), q) {
		return true
	}
	for _, v := range n.Vulns {
		if strings.Contains(strings.ToLower(v.ID), q) || strings.Contains(strings.ToLower(v.Summary), q) {
			return true
		}
		for _, al := range v.Aliases {
			if strings.Contains(strings.ToLower(al), q) {
				return true
			}
		}
	}
	return false
}

func (a *App) renderDepsNode(c *ui.Context, p theme.Palette, mod deps.ModuleDescriptor, fn filteredDepNode, nodePath string, depth int, q string) {
	node := fn.node
	if node == nil {
		return
	}
	modKey := depsModuleKey(mod)
	nodeKey := "dep:" + modKey + ":" + nodePath + ":" + node.ID
	hasChildren := len(fn.children) > 0
	expanded := a.depsExpandedNodes[nodeKey]
	if q != "" && fn.matchedBranch {
		expanded = true
	}

	indent := float32(depth)*12 + 14
	displayName := node.Name
	if displayName == "" {
		displayName = node.ID
	}
	hasUpgrade := node.LatestVersion != "" && node.LatestVersion != node.Version
	vulnCount := len(node.Vulns)
	scopeLabel := depsNodeScopePill(node)

	rowTip := displayName
	if node.Version != "" {
		rowTip += " @" + node.Version
	}
	if node.Replace != "" {
		rowTip += " => " + node.Replace
	}

	badgeClicked := false
	row := ui.Row(c.Key(nodeKey)).FillWidth().Height(23).
		Padding(0, 6, 0, indent).Gap(4).AlignItems(ui.Center).
		Radius(theme.RadiusRow).Tooltip(rowTip).Transition(theme.HoverTransition())
	if hasChildren {
		row.Cursor(ui.CursorPointer)
	}
	if row.Hovered() {
		row.Background(p.Hover)
	}

	row.Children(func() {
		if hasChildren {
			chev := theme.IconChevR
			if expanded {
				chev = theme.IconChevD
			}
			theme.DrawIcon(c, chev, 9.5, p.TextDim)
		} else {
			ui.Box(c).Width(9.5).Height(9.5).Shrink(0)
		}

		// Dependency name
		nameCol := p.Text
		if !node.Direct && strings.EqualFold(node.Scope, "indirect") {
			nameCol = p.TextMuted
		}
		ui.Text(c, displayName).FontSize(11.5).TextColor(nameCol).
			Grow(1).MinWidth(0).SingleLine().Ellipsis("…")

		// Muted version
		if node.Version != "" {
			ui.Text(c, node.Version).FontSize(10).TextColor(p.TextMuted).Shrink(0).SingleLine()
		}

		// Scope pill (indirect / test / replace / provided / runtime / dev)
		if scopeLabel != "" {
			pillBg := p.Hover
			pillFg := p.TextDim
			if scopeLabel == "replace" {
				pillBg = p.Warning.Alpha(0.16)
				pillFg = p.Warning
			}
			ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3).Shrink(0).
				Background(pillBg).Children(func() {
				ui.Text(c, scopeLabel).FontSize(9).TextColor(pillFg).SingleLine()
			})
		}

		// Green upgrade badge `↑ <LatestVersion>` (clickable to upgrade!)
		if hasUpgrade {
			upgTip := fmt.Sprintf(a.tr("点击升级 %s 到 %s", "Click to upgrade %s to %s"), node.ID, node.LatestVersion)
			upgBtn := ui.Row(c.Key(nodeKey+":upg")).Height(16).Padding(0, 5).Center().Radius(8).Shrink(0).
				Background(p.Success.Alpha(0.16)).BorderWidth(1).BorderColor(p.Success.Alpha(0.40)).
				Cursor(ui.CursorPointer).Tooltip(upgTip).Transition(theme.HoverTransition())
			if upgBtn.Hovered() {
				upgBtn.Background(p.Success.Alpha(0.28))
			}
			upgBtn.Children(func() {
				ui.Text(c, "↑ "+node.LatestVersion).FontSize(9.5).Bold().TextColor(p.Success).SingleLine()
			})
			if upgBtn.Clicked() {
				badgeClicked = true
				a.upgradeDepAsync(mod, node.ID, node.LatestVersion)
			}
		}

		// Red CVE badge `⚠ <N>` (tooltip lists CVE ID, summary, fixed version & callstack!)
		if vulnCount > 0 {
			vulnTip := formatVulnAlertsTooltip(node.Vulns)
			ui.Row(c.Key(nodeKey+":vuln")).Height(16).Padding(0, 5).Center().Radius(8).Shrink(0).
				Background(p.Error.Alpha(0.16)).BorderWidth(1).BorderColor(p.Error.Alpha(0.45)).
				Tooltip(vulnTip).Children(func() {
				ui.Textf(c, "⚠ %d", vulnCount).FontSize(9.5).Bold().TextColor(p.Error).SingleLine()
			})
		}
	})

	// Right-click context menu
	row.ContextMenu(func(m *ui.Menu) {
		localSrc := strings.TrimSpace(node.SourcesPath)
		if localSrc == "" {
			localSrc = strings.TrimSpace(node.LocalPath)
		}
		if localSrc != "" {
			if m.Item(a.tr("打开本地源码", "Open Local Source")).Chosen() {
				a.openDepLocalSource(localSrc)
			}
		}
		if hasUpgrade {
			if m.Item(a.tr("升级到 ", "Upgrade to ") + node.LatestVersion).Chosen() {
				a.upgradeDepAsync(mod, node.ID, node.LatestVersion)
			}
		}
		if mod.ManifestPath != "" {
			if m.Item(a.tr("打开清单文件", "Open Manifest File")).Chosen() {
				a.openFileTab(mod.ManifestPath)
			}
		}
		m.Separator()
		if m.Item(a.tr("复制模块名", "Copy Module Name")).Chosen() {
			clip := node.ID
			if clip == "" {
				clip = node.Name
			}
			if node.Version != "" {
				clip += "@" + node.Version
			}
			c.WriteClipboard(clip)
			a.statusMsg = a.tr("已复制依赖坐标: ", "Copied dependency: ") + clip
		}
	})

	if !badgeClicked && hasChildren && row.Clicked() {
		a.depsExpandedNodes[nodeKey] = !expanded
	}

	if hasChildren && expanded {
		for idx, child := range fn.children {
			a.renderDepsNode(c, p, mod, child, fmt.Sprintf("%s.%d", nodePath, idx), depth+1, q)
		}
	}
}

func (a *App) openDepLocalSource(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	if err == nil && !info.IsDir() {
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".jar" && ext != ".zip" {
			a.openFileTab(path)
			return
		}
	}
	revealInOSFileManager(path)
	a.statusMsg = a.tr("已打开本地依赖源码位置: ", "Revealed local dependency source: ") + path
}

func depsNodeScopePill(node *deps.DependencyNode) string {
	if node == nil {
		return ""
	}
	if node.Replace != "" {
		return "replace"
	}
	scope := strings.ToLower(strings.TrimSpace(node.Scope))
	switch scope {
	case "", "direct", "compile":
		if !node.Direct && scope == "" {
			return "indirect"
		}
		return ""
	default:
		return scope
	}
}

// formatVulnAlertsTooltip builds a multi-line tooltip detailing CVE/OSV IDs, summaries,
// fixed versions, and reachable callstacks.
func formatVulnAlertsTooltip(alerts []deps.VulnAlert) string {
	if len(alerts) == 0 {
		return ""
	}
	var blocks []string
	for _, al := range alerts {
		var lines []string
		head := al.ID
		if len(al.Aliases) > 0 {
			head += " (" + strings.Join(al.Aliases, ", ") + ")"
		}
		if head != "" {
			lines = append(lines, head)
		}
		if s := strings.TrimSpace(al.Summary); s != "" {
			lines = append(lines, s)
		}
		if al.FixedVersion != "" {
			lines = append(lines, "Fixed: "+al.FixedVersion)
		}
		if len(al.CallStack) > 0 {
			frames := al.CallStack
			if len(frames) > 4 {
				frames = append(slices.Clone(frames[:4]), fmt.Sprintf("... (+%d)", len(al.CallStack)-4))
			}
			lines = append(lines, "CallStack: "+strings.Join(frames, " -> "))
		}
		if len(lines) > 0 {
			blocks = append(blocks, strings.Join(lines, "\n"))
		}
	}
	return strings.Join(blocks, "\n\n")
}

func (a *App) renderDepsActionOutputDrawer(c *ui.Context, p theme.Palette) {
	drawerOpen, ok := a.depsExpandedNodes["drawer:output"]
	if !ok {
		drawerOpen = true
	}

	ui.Column(c.Key("deps-output-drawer")).FillWidth().Shrink(0).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Background(p.CardBg).Children(func() {
		// Header bar
		title := strings.TrimSpace(a.depsActionTitle)
		if title == "" {
			title = a.tr("构建输出", "Build Output")
		}
		actionClicked := false
		hdr := ui.Row(c.Key("deps-out-hdr")).FillWidth().Height(26).Padding(0, 6).Gap(5).
			AlignItems(ui.Center).Background(p.GroupBg.Alpha(0.65)).Cursor(ui.CursorPointer)
		hdr.Children(func() {
			chev := theme.IconChevR
			if drawerOpen {
				chev = theme.IconChevD
			}
			theme.DrawIcon(c, chev, 10, p.TextDim)
			if a.depsActionRunning {
				wincSpinner(c, 10, p.Accent)
			} else {
				theme.DrawIcon(c, theme.IconTerm, 11, p.TextMuted)
			}
			ui.Text(c, title).FontSize(10.5).Bold().TextColor(p.Text).
				Grow(1).MinWidth(0).SingleLine().Ellipsis("…")

			if a.depsActionRunning {
				cancelBtn := ui.Row(c.Key("deps-out-cancel")).Height(18).Padding(0, 6).Center().
					Radius(4).Shrink(0).Background(p.Error.Alpha(0.14)).Cursor(ui.CursorPointer).
					Tooltip(a.tr("取消当前构建任务", "Cancel running build action"))
				if cancelBtn.Hovered() {
					cancelBtn.Background(p.Error.Alpha(0.24))
				}
				cancelBtn.Children(func() {
					ui.Text(c, a.tr("取消", "Cancel")).FontSize(10).Bold().TextColor(p.Error).SingleLine()
				})
				if cancelBtn.Clicked() {
					actionClicked = true
					a.cancelDepsAction()
				}
			}

			if wincIconBtn(c, p, "deps-out-clear", theme.IconClose, 18, false, false,
				a.tr("清空并关闭输出", "Clear & Close Output")) {
				actionClicked = true
				a.depsActionOutput = ""
				if !a.depsActionRunning {
					a.depsActionTitle = ""
				}
			}
		})
		if !actionClicked && hdr.Clicked() {
			a.depsExpandedNodes["drawer:output"] = !drawerOpen
		}

		if drawerOpen {
			outText := a.depsActionOutput
			if outText == "" && a.depsActionRunning {
				outText = a.tr("正在执行...", "Running...")
			}
			monoFont := a.cfg.FontFamily
			if monoFont == "" {
				monoFont = "Menlo"
			}
			ui.Scroll(c.Key("deps-out-scroll")).FillWidth().MaxHeight(130).
				Background(p.GroupBg.Alpha(0.35)).Padding(6, 8).Children(func() {
				ui.Text(c, outText).Font(monoFont).FontSize(10.5).TextColor(p.TextMuted).FillWidth().Wrap()
			})
		}
	})
}

func depsTogglePill(c *ui.Context, p theme.Palette, key, label string, active bool, activeCol ui.Color, tip string) bool {
	btn := ui.Row(c.Key(key)).Height(21).Padding(0, 6).Center().Radius(theme.RadiusRow).
		Shrink(0).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
	if tip != "" {
		btn.Tooltip(tip)
	}
	fg := p.TextMuted
	if active {
		btn.Background(activeCol.Alpha(0.16)).BorderWidth(1).BorderColor(activeCol.Alpha(0.45))
		fg = activeCol
	} else {
		btn.Background(p.Hover.Alpha(0.7)).BorderWidth(1).BorderColor(p.Border)
		if btn.Hovered() {
			btn.Background(p.Hover)
			fg = p.Text
		}
	}
	btn.Children(func() {
		txt := ui.Text(c, label).FontSize(10.5).TextColor(fg).SingleLine()
		if active {
			txt.Bold()
		}
	})
	return btn.Clicked()
}

func depsActionPill(c *ui.Context, p theme.Palette, key, label string, busy bool, accent ui.Color, tip string) bool {
	btn := ui.Row(c.Key(key)).Height(21).Padding(0, 6).Gap(4).Center().Radius(theme.RadiusRow).
		Shrink(0).Background(p.Hover.Alpha(0.7)).BorderWidth(1).BorderColor(p.Border).
		Transition(theme.HoverTransition())
	if tip != "" {
		btn.Tooltip(tip)
	}
	fg := p.TextMuted
	if busy {
		fg = accent
		btn.BorderColor(accent.Alpha(0.4))
	} else {
		btn.Cursor(ui.CursorPointer)
		if btn.Hovered() {
			btn.Background(p.Hover)
			fg = p.Text
		}
	}
	btn.Children(func() {
		if busy {
			wincSpinner(c, 9.5, accent)
		}
		ui.Text(c, label).FontSize(10.5).TextColor(fg).SingleLine()
	})
	if busy {
		return false
	}
	return btn.Clicked()
}
