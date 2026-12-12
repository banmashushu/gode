package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gode/internal/deps"
	"gode/internal/lsp"
)

var _ DepsController = (*Engine)(nil)

// DepsManager returns the underlying build and dependency Manager.
func (e *Engine) DepsManager() *deps.Manager {
	return e.depsMgr
}

// RegisterDepsProvider registers an additional build ecosystem provider (such as Maven,
// Gradle, Node, Cargo, or Python) with the Engine's dependency manager.
func (e *Engine) RegisterDepsProvider(p deps.BuildProvider) {
	if e.depsMgr == nil || p == nil {
		return
	}
	e.depsMgr.Register(p)
}

// SetDepsEnvProvider configures a callback supplying per-provider environment overrides
// (for example GOPROXY, GOPRIVATE, GOROOT, JAVA_HOME, or MAVEN_OPTS).
func (e *Engine) SetDepsEnvProvider(fn func(providerID string) map[string]string) {
	e.depsEnvMu.Lock()
	e.depsEnvFn = fn
	e.depsEnvMu.Unlock()
}

func (e *Engine) depsEnvFor(providerID string) map[string]string {
	e.depsEnvMu.RLock()
	fn := e.depsEnvFn
	e.depsEnvMu.RUnlock()
	if fn == nil {
		return nil
	}
	raw := fn(providerID)
	if len(raw) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(raw))
	for k, v := range raw {
		cloned[k] = v
	}
	return cloned
}

// DepsDetectModules scans all mounted workspace roots and returns discovered build
// modules deduplicated by canonical ManifestPath.
func (e *Engine) DepsDetectModules() []deps.ModuleDescriptor {
	if e.depsMgr == nil {
		return nil
	}
	roots := e.WorkspaceRoots()
	seen := make(map[string]bool)
	var out []deps.ModuleDescriptor
	for _, r := range roots {
		for _, mod := range e.depsMgr.DetectAll(r.Dir) {
			key := canonicalDepsPathKey(mod.ManifestPath)
			if key == "" {
				key = mod.ProviderID + "\x00" + canonicalDepsPathKey(mod.RootDir)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, mod)
		}
	}
	return out
}

// DepsCachedGraph loads the last cached DependencyGraph snapshot for mod, if present.
func (e *Engine) DepsCachedGraph(mod deps.ModuleDescriptor) (*deps.DependencyGraph, bool) {
	if e.depsMgr == nil {
		return nil, false
	}
	return e.depsMgr.LoadCachedGraph(mod)
}

// DepsLoadGraph resolves a fresh DependencyGraph for mod and persists it to disk cache.
func (e *Engine) DepsLoadGraph(ctx context.Context, mod deps.ModuleDescriptor) (*deps.DependencyGraph, error) {
	if e.depsMgr == nil {
		return nil, errors.New("deps manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return e.depsMgr.LoadGraph(ctx, mod)
}

// DepsExternalLibraries detects modules across all mounted workspace roots and aggregates
// their read-only external SDK and library roots.
func (e *Engine) DepsExternalLibraries(ctx context.Context) ([]deps.ExternalLibRoot, error) {
	if e.depsMgr == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	mods := e.DepsDetectModules()
	if len(mods) == 0 {
		return nil, nil
	}
	return e.depsMgr.ExternalLibraries(ctx, mods)
}

// DepsActions returns the build/dependency actions exposed by mod's provider.
func (e *Engine) DepsActions(mod deps.ModuleDescriptor) []deps.BuildAction {
	if e.depsMgr == nil {
		return nil
	}
	return e.depsMgr.Actions(mod)
}

// DepsRunAction executes actionID for mod with configured environment overrides, streaming
// combined output to out, and notifies relevant LSP servers when the action declares
// NeedsLSPReload.
func (e *Engine) DepsRunAction(ctx context.Context, mod deps.ModuleDescriptor, actionID string, opts deps.ActionOpts, out io.Writer) error {
	if e.depsMgr == nil {
		return errors.New("deps manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if overrides := e.depsEnvFor(mod.ProviderID); len(overrides) > 0 {
		merged := make(map[string]string, len(overrides)+len(opts.Env))
		for k, v := range overrides {
			merged[k] = v
		}
		for k, v := range opts.Env {
			merged[k] = v
		}
		opts.Env = merged
	}

	needsLSPReload := false
	for _, act := range e.depsMgr.Actions(mod) {
		if act.ID == actionID {
			needsLSPReload = act.NeedsLSPReload
			break
		}
	}

	if err := e.depsMgr.RunAction(ctx, mod, actionID, opts, out); err != nil {
		return err
	}

	if needsLSPReload {
		e.notifyLSPAfterDepsChange(mod)
	}
	e.notifyChange()
	return nil
}

// DepsCheckUpdates queries mod's provider for dependencies with newer versions available.
func (e *Engine) DepsCheckUpdates(ctx context.Context, mod deps.ModuleDescriptor) ([]deps.OutdatedDep, error) {
	if e.depsMgr == nil {
		return nil, errors.New("deps manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return e.depsMgr.CheckUpdates(ctx, mod)
}

// DepsCheckVulns runs a vulnerability audit for mod if supported by its provider.
func (e *Engine) DepsCheckVulns(ctx context.Context, mod deps.ModuleDescriptor) ([]deps.VulnAlert, error) {
	if e.depsMgr == nil {
		return nil, errors.New("deps manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return e.depsMgr.CheckVulns(ctx, mod)
}

// DepsUpgrade upgrades depID to version via mod's provider and notifies relevant LSP servers
// upon success.
func (e *Engine) DepsUpgrade(ctx context.Context, mod deps.ModuleDescriptor, depID, version string, out io.Writer) error {
	if e.depsMgr == nil {
		return errors.New("deps manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := e.depsMgr.UpgradeDep(ctx, mod, depID, version, out); err != nil {
		return err
	}
	e.notifyLSPAfterDepsChange(mod)
	e.notifyChange()
	return nil
}

// DepsList implements DepsController by detecting workspace modules (optionally scoped to root),
// loading each module's dependency graph, and optionally merging available latest versions.
func (e *Engine) DepsList(ctx context.Context, root string, includeUpdates bool) ([]*deps.DependencyGraph, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	mods, err := e.selectDepsModules(root, "")
	if err != nil {
		return nil, err
	}
	if len(mods) == 0 {
		return nil, nil
	}

	var (
		graphs []*deps.DependencyGraph
		errs   []error
	)
	for _, mod := range mods {
		if err := ctx.Err(); err != nil {
			return graphs, err
		}
		g, lErr := e.DepsLoadGraph(ctx, mod)
		if lErr != nil {
			errs = append(errs, lErr)
			continue
		}
		if g == nil {
			continue
		}
		if includeUpdates {
			outdated, uErr := e.DepsCheckUpdates(ctx, mod)
			if uErr != nil {
				if ctx.Err() != nil {
					return graphs, ctx.Err()
				}
				e.Log("warn", "Deps", "检查依赖更新失败", uErr.Error())
			} else if len(outdated) > 0 {
				mergeOutdatedIntoGraph(g, outdated)
			}
		}
		graphs = append(graphs, g)
	}
	return graphs, errors.Join(errs...)
}

// DepsSync implements DepsController by resolving a module matching root/providerID, selecting
// the requested or default sync action ("tidy" for Go, or the first "sync" action for other
// providers), executing it, and returning the captured command output.
func (e *Engine) DepsSync(ctx context.Context, root, providerID, actionID string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	mods, err := e.selectDepsModules(root, providerID)
	if err != nil {
		return "", err
	}
	if len(mods) == 0 {
		return "", fmt.Errorf("no build module found for root %q provider %q", root, providerID)
	}

	mod := mods[0]
	act := strings.TrimSpace(actionID)
	if act == "" {
		actions := e.DepsActions(mod)
		for _, a := range actions {
			if strings.EqualFold(a.Group, "sync") {
				act = a.ID
				break
			}
		}
		if act == "" && len(actions) > 0 {
			act = actions[0].ID
		}
		if act == "" && strings.EqualFold(mod.ProviderID, "go") {
			act = "tidy"
		}
		if act == "" {
			return "", fmt.Errorf("no default sync action available for provider %q", mod.ProviderID)
		}
	}

	var buf bytes.Buffer
	runErr := e.DepsRunAction(ctx, mod, act, deps.ActionOpts{}, &buf)
	return buf.String(), runErr
}

// DepsVulnCheck implements DepsController by auditing vulnerabilities across matching modules
// and returning deduplicated, deterministically sorted alerts.
func (e *Engine) DepsVulnCheck(ctx context.Context, root, providerID string) ([]deps.VulnAlert, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	mods, err := e.selectDepsModules(root, providerID)
	if err != nil {
		return nil, err
	}
	if len(mods) == 0 {
		return nil, nil
	}

	type alertKey struct {
		id      string
		module  string
		version string
	}
	seen := make(map[alertKey]bool)
	var (
		all             []deps.VulnAlert
		errs            []error
		notSupportedErr error
		anySupported    bool
	)
	explicitProvider := strings.TrimSpace(providerID) != ""

	for _, mod := range mods {
		if err := ctx.Err(); err != nil {
			return all, err
		}
		alerts, vErr := e.DepsCheckVulns(ctx, mod)
		if vErr != nil {
			if errors.Is(vErr, deps.ErrNotSupported) && !explicitProvider && len(mods) > 1 {
				if notSupportedErr == nil {
					notSupportedErr = vErr
				}
				continue
			}
			errs = append(errs, vErr)
			continue
		}
		anySupported = true
		for _, a := range alerts {
			key := alertKey{id: a.ID, module: a.Module, version: a.FoundVersion}
			if seen[key] {
				continue
			}
			seen[key] = true
			all = append(all, a)
		}
	}

	if !anySupported && len(errs) == 0 && notSupportedErr != nil {
		return nil, notSupportedErr
	}

	sort.Slice(all, func(i, j int) bool {
		if all[i].ID != all[j].ID {
			return all[i].ID < all[j].ID
		}
		if all[i].Module != all[j].Module {
			return all[i].Module < all[j].Module
		}
		return all[i].FoundVersion < all[j].FoundVersion
	})
	return all, errors.Join(errs...)
}

func (e *Engine) selectDepsModules(root, providerID string) ([]deps.ModuleDescriptor, error) {
	mods := e.DepsDetectModules()

	if sel := strings.TrimSpace(root); sel != "" {
		var (
			filterDir     string
			exactManifest string
			matchedByName bool
		)
		if filepath.IsAbs(sel) {
			cleanSel := filepath.Clean(sel)
			if _, err := e.ResolveWorkspaceRoot(cleanSel); err != nil {
				return nil, err
			}
			if info, statErr := os.Stat(cleanSel); statErr == nil && !info.IsDir() {
				exactManifest = canonicalDepsPathKey(cleanSel)
			} else {
				filterDir = cleanSel
			}
		} else {
			cleanSlash := strings.TrimSuffix(filepath.ToSlash(sel), "/")
			wsRoot, wsErr := e.ResolveWorkspaceRoot(sel)
			if wsErr == nil && (cleanSlash == "." || strings.EqualFold(wsRoot.Name, cleanSlash)) {
				filterDir = wsRoot.Dir
			} else {
				allMods := flattenDepsModules(mods)
				for _, m := range allMods {
					if m.Name == sel {
						matchedByName = true
						break
					}
				}
				if matchedByName {
					filtered := make([]deps.ModuleDescriptor, 0, len(allMods))
					for _, m := range allMods {
						if m.Name == sel {
							filtered = append(filtered, m)
						}
					}
					mods = filtered
				} else {
					resolvedAbs := ""
					var resolvedInfo os.FileInfo
					if absRel, _, rErr := e.ResolvePath(sel); rErr == nil && !e.IsExternalPath(absRel) {
						if info, statErr := os.Stat(absRel); statErr == nil {
							resolvedAbs = absRel
							resolvedInfo = info
						}
					}
					if resolvedAbs == "" && wsErr == nil {
						trimmed := strings.TrimPrefix(cleanSlash, "./")
						if head, rest, ok := strings.Cut(trimmed, "/"); ok && rest != "" && strings.EqualFold(head, wsRoot.Name) {
							cand := filepath.Clean(filepath.Join(wsRoot.Dir, filepath.FromSlash(rest)))
							if _, inRoot := pathWithinDir(wsRoot.Dir, cand); inRoot && !e.IsExternalPath(cand) {
								if info, statErr := os.Stat(cand); statErr == nil {
									resolvedAbs = cand
									resolvedInfo = info
								}
							}
						}
					}
					if resolvedAbs != "" {
						if resolvedInfo.IsDir() {
							filterDir = resolvedAbs
						} else {
							exactManifest = canonicalDepsPathKey(resolvedAbs)
						}
					} else if wsErr != nil {
						return nil, wsErr
					} else {
						return nil, fmt.Errorf("path %q not found in workspace", sel)
					}
				}
			}
		}

		if exactManifest != "" {
			mods = filterDepsModulesByExactManifest(mods, exactManifest)
		} else if filterDir != "" {
			mods = filterDepsModulesByDir(mods, filterDir)
		}
	}

	if pid := strings.ToLower(strings.TrimSpace(providerID)); pid != "" {
		filtered := make([]deps.ModuleDescriptor, 0, len(mods))
		for _, m := range mods {
			if strings.EqualFold(m.ProviderID, pid) {
				filtered = append(filtered, m)
			}
		}
		mods = filtered
	}

	return mods, nil
}

func canonicalDepsModuleKey(m deps.ModuleDescriptor) string {
	pid := strings.ToLower(strings.TrimSpace(m.ProviderID))
	if mk := canonicalDepsPathKey(m.ManifestPath); mk != "" {
		return pid + "\x00" + mk
	}
	return pid + "\x00" + canonicalDepsPathKey(m.RootDir)
}

func flattenDepsModules(mods []deps.ModuleDescriptor) []deps.ModuleDescriptor {
	seen := make(map[string]bool, len(mods))
	out := make([]deps.ModuleDescriptor, 0, len(mods))
	var visit func(list []deps.ModuleDescriptor)
	visit = func(list []deps.ModuleDescriptor) {
		for _, m := range list {
			key := canonicalDepsModuleKey(m)
			if !seen[key] {
				seen[key] = true
				out = append(out, m)
			}
			if len(m.Children) > 0 {
				visit(m.Children)
			}
		}
	}
	visit(mods)
	return out
}

func filterDepsModulesByExactManifest(mods []deps.ModuleDescriptor, exactManifest string) []deps.ModuleDescriptor {
	all := flattenDepsModules(mods)
	filtered := make([]deps.ModuleDescriptor, 0, 1)
	for _, m := range all {
		if canonicalDepsPathKey(m.ManifestPath) == exactManifest {
			filtered = append(filtered, m)
		}
	}
	return filtered
}

func filterDepsModulesByDir(mods []deps.ModuleDescriptor, filterDir string) []deps.ModuleDescriptor {
	seen := make(map[string]bool)
	var out []deps.ModuleDescriptor
	var visit func(list []deps.ModuleDescriptor)
	visit = func(list []deps.ModuleDescriptor) {
		for _, m := range list {
			if dirContainsPath(filterDir, m.RootDir) {
				key := canonicalDepsModuleKey(m)
				if !seen[key] {
					seen[key] = true
					out = append(out, m)
				}
				continue
			}
			if len(m.Children) > 0 {
				visit(m.Children)
			}
		}
	}
	visit(mods)
	return out
}

func (e *Engine) notifyLSPAfterDepsChange(mod deps.ModuleDescriptor) {
	pid := strings.ToLower(strings.TrimSpace(mod.ProviderID))
	if pid == "go" {
		e.vendorMu.Lock()
		e.vendorChecked = false
		e.vendorMu.Unlock()
	}

	paths := collectDepsChangedFiles(mod)
	if len(paths) == 0 {
		return
	}

	events := make([]lsp.FileEvent, 0, len(paths))
	for _, p := range paths {
		e.hotReloadCleanBuffer(p)
		events = append(events, lsp.FileEvent{
			URI:  lsp.PathToURI(p),
			Type: lsp.FileChanged,
		})
	}

	targetServerKey := lspServerKeyForDepsProvider(pid)
	modRoot := e.RootDirForPath(mod.RootDir)
	clients := e.activeLSPsForDepsReload(targetServerKey, modRoot)
	for _, c := range clients {
		_ = c.DidChangeWatchedFiles(events)
		if targetServerKey == "java" && strings.TrimSpace(mod.ManifestPath) != "" {
			_ = c.JavaProjectConfigurationUpdate(lsp.PathToURI(mod.ManifestPath))
		}
	}
}

func lspServerKeyForDepsProvider(providerID string) string {
	switch strings.ToLower(strings.TrimSpace(providerID)) {
	case "go":
		return "go"
	case "maven", "gradle", "java":
		return "java"
	case "node":
		return "typescript"
	case "cargo":
		return "rust"
	case "python":
		return "python"
	default:
		return ""
	}
}

func (e *Engine) activeLSPsForDepsReload(serverKey, rootDir string) []*lsp.Client {
	if serverKey == "" {
		return e.allActiveLSPs()
	}

	e.lspMu.RLock()
	defer e.lspMu.RUnlock()

	var scoped []*lsp.Client
	var fallback []*lsp.Client
	seenScoped := make(map[*lsp.Client]bool)
	seenFallback := make(map[*lsp.Client]bool)

	for _, ent := range e.lspEntries {
		if ent == nil || ent.client == nil || ent.serverKey != serverKey {
			continue
		}
		entRoot := ent.rootDir
		if entRoot == "" {
			entRoot = e.rootDir
		}
		if rootDir != "" && sameDirPath(entRoot, rootDir) {
			if !seenScoped[ent.client] {
				seenScoped[ent.client] = true
				scoped = append(scoped, ent.client)
			}
		}
		if !seenFallback[ent.client] {
			seenFallback[ent.client] = true
			fallback = append(fallback, ent.client)
		}
	}

	if len(scoped) > 0 {
		return scoped
	}
	return fallback
}

func collectDepsChangedFiles(mod deps.ModuleDescriptor) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string, mustExist bool) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if mustExist {
			info, err := os.Stat(clean)
			if err != nil || info.IsDir() {
				return
			}
		}
		if seen[clean] {
			return
		}
		seen[clean] = true
		out = append(out, clean)
	}

	var addManifests func(m deps.ModuleDescriptor)
	addManifests = func(m deps.ModuleDescriptor) {
		add(m.ManifestPath, false)
		for _, child := range m.Children {
			addManifests(child)
		}
	}
	addManifests(mod)

	rootDir := strings.TrimSpace(mod.RootDir)
	if rootDir == "" && mod.ManifestPath != "" {
		rootDir = filepath.Dir(mod.ManifestPath)
	}
	if rootDir != "" {
		switch strings.ToLower(strings.TrimSpace(mod.ProviderID)) {
		case "go":
			add(filepath.Join(rootDir, "go.mod"), true)
			add(filepath.Join(rootDir, "go.sum"), true)
			add(filepath.Join(rootDir, "go.work"), true)
			add(filepath.Join(rootDir, "go.work.sum"), true)
			add(filepath.Join(rootDir, "vendor", "modules.txt"), true)
		case "maven":
			add(filepath.Join(rootDir, "pom.xml"), true)
		case "gradle":
			add(filepath.Join(rootDir, "build.gradle"), true)
			add(filepath.Join(rootDir, "build.gradle.kts"), true)
			add(filepath.Join(rootDir, "settings.gradle"), true)
			add(filepath.Join(rootDir, "settings.gradle.kts"), true)
		case "cargo":
			add(filepath.Join(rootDir, "Cargo.toml"), true)
			add(filepath.Join(rootDir, "Cargo.lock"), true)
		case "node":
			add(filepath.Join(rootDir, "package.json"), true)
			add(filepath.Join(rootDir, "package-lock.json"), true)
			add(filepath.Join(rootDir, "pnpm-lock.yaml"), true)
			add(filepath.Join(rootDir, "yarn.lock"), true)
		case "python":
			add(filepath.Join(rootDir, "pyproject.toml"), true)
			add(filepath.Join(rootDir, "requirements.txt"), true)
		}
	}
	return out
}

func mergeOutdatedIntoGraph(g *deps.DependencyGraph, outdated []deps.OutdatedDep) {
	if g == nil || len(outdated) == 0 {
		return
	}
	latestByID := make(map[string]string, len(outdated))
	for _, o := range outdated {
		if o.ID != "" && o.Latest != "" {
			latestByID[o.ID] = o.Latest
		}
	}
	if len(latestByID) == 0 {
		return
	}
	seen := make(map[*deps.DependencyNode]bool)
	var visit func(nodes []*deps.DependencyNode)
	visit = func(nodes []*deps.DependencyNode) {
		for _, n := range nodes {
			if n == nil || seen[n] {
				continue
			}
			seen[n] = true
			if latest, ok := latestByID[n.ID]; ok {
				n.LatestVersion = latest
			}
			if len(n.Children) > 0 {
				visit(n.Children)
			}
		}
	}
	visit(g.Nodes)
}

func canonicalDepsPathKey(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	if eval, err := filepath.EvalSymlinks(p); err == nil {
		p = filepath.Clean(eval)
	}
	return filepath.ToSlash(p)
}

func dirContainsPath(parent, child string) bool {
	if strings.TrimSpace(parent) == "" || strings.TrimSpace(child) == "" {
		return false
	}
	if sameDirPath(parent, child) {
		return true
	}
	if _, ok := pathWithinDir(parent, child); ok {
		return true
	}
	realParent, err1 := filepath.EvalSymlinks(parent)
	realChild, err2 := filepath.EvalSymlinks(child)
	if err1 == nil && err2 == nil {
		_, ok := pathWithinDir(filepath.Clean(realParent), filepath.Clean(realChild))
		return ok
	}
	return false
}
