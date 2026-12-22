package plugins

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"gode/internal/secrets"
	"gode/pkg/godeplugin"
)

// ConfigProvider supplies dynamic workspace/app context and plugin settings to Manager.
type ConfigProvider interface {
	GodeVersion() string
	Locale() string
	WorkspaceRoots() []string
	PluginEnabled(pluginID string) bool
	PluginConfig(pluginID string) map[string]string
	PluginSecretRefs(pluginID string) map[string]string
}

// SidebarContribution pairs a plugin ID with one contributed sidebar view.
type SidebarContribution struct {
	PluginID string
	View     godeplugin.SidebarViewContribution
}

// CommandEntry pairs a plugin ID with one contributed Command Palette entry.
type CommandEntry struct {
	PluginID string
	Command  godeplugin.CommandContribution
}

// StatusBarEntry pairs a plugin ID with its current status pill info.
type StatusBarEntry struct {
	PluginID   string
	ID         string
	Label      string
	StatusText string
	Connected  bool
	State      InstanceState
}

// PluginSnapshot is a read-only summary used by Settings / Marketplace UI.
type PluginSnapshot struct {
	Manifest   godeplugin.Manifest
	Dir        string
	Source     PluginSource
	Enabled    bool
	Trusted    bool
	State      InstanceState
	LastError  string
	StatusText string
	Connected  bool
}

// Catalog revisions are per manager. Provider handles must also be unique
// across open windows, even if both managers are on their first revision.
var nextInstanceGeneration atomic.Uint64

// Manager discovers, supervises, and routes requests across installed Gode plugins.
type Manager struct {
	development       map[string]*catalogPlugin
	pendingDev        *DevelopmentChange
	deferReload       bool
	rootEpoch         atomic.Uint64
	reloadMu          sync.Mutex
	mu                sync.RWMutex
	closed            atomic.Bool
	catalogVersion    atomic.Uint64
	userDir           string
	devDirs           []string
	bundledDirs       []string
	assets            *AssetCache
	cfgProvider       ConfigProvider
	postNotification  func(func())
	onNotify          func(pluginID string, n godeplugin.HostNotifyParams)
	onPersistState    func(pluginID string, st godeplugin.HostPersistStateParams)
	onChange          func()
	onInvalidate      func(*EditorSession, godeplugin.Invalidation)
	registry          *ExtensionRegistry
	editorSessions    map[*EditorSession]struct{}
	hostCapabilities  []string
	rendererPref      string
	rendererOverrides map[string]string
	extensionGrants   func(string, PluginSource, godeplugin.Manifest) ([]string, bool)
	toolIndex         map[string]*catalogPlugin
}

// ManagerOptions configures plugin discovery directories and callbacks.
type ManagerOptions struct {
	// HostCapabilities lists only features the embedding host implements.
	// An empty list advertises v1 only.
	HostCapabilities []string
	// ExtensionGrants is the explicit trust decision for new-style development
	// and bundled packages. A nil callback grants neither trust nor permissions.
	ExtensionGrants func(dir string, source PluginSource, manifest godeplugin.Manifest) (permissions []string, trusted bool)
	UserPluginsDir  string
	DevDirs         []string
	BundledDirs     []string
	AssetCacheDir   string
	ConfigProvider  ConfigProvider
	// PostNotification schedules delivery on the consumer's thread. A callback
	// queued for an obsolete plugin process is discarded before delivery.
	PostNotification func(func())
	OnNotify         func(pluginID string, n godeplugin.HostNotifyParams)
	OnPersistState   func(pluginID string, st godeplugin.HostPersistStateParams)
	OnChange         func()
	OnInvalidate     func(*EditorSession, godeplugin.Invalidation)
}

// DefaultUserPluginsDir returns ~/.config/gode/plugins.
func DefaultUserPluginsDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "gode", "plugins")
}

// DefaultAssetCacheDir returns ~/.config/gode/cache/plugins.
func DefaultAssetCacheDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "gode", "cache", "plugins")
}

// DefaultBundledPluginDirs returns candidate directories where bundled or locally-built
// official plugins may live relative to the executable or working directory.
func DefaultBundledPluginDirs() []string {
	var dirs []string
	seen := map[string]bool{}
	add := func(d string) {
		if d == "" {
			return
		}
		abs, err := filepath.Abs(d)
		if err != nil || seen[abs] {
			return
		}
		seen[abs] = true
		dirs = append(dirs, abs)
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		// macOS .app bundle: Contents/MacOS/gode -> Contents/Resources/plugins
		add(filepath.Join(exeDir, "..", "Resources", "plugins"))
		// Linux / Windows portable layout: <dir>/plugins
		add(filepath.Join(exeDir, "plugins"))
	}
	if cwd, err := os.Getwd(); err == nil {
		add(filepath.Join(cwd, "build", "plugins"))
	}
	return dirs
}

// NewManager initializes a Manager and performs initial plugin discovery.
func NewManager(opts ManagerOptions) *Manager {
	if opts.UserPluginsDir == "" {
		opts.UserPluginsDir = DefaultUserPluginsDir()
	}
	if opts.AssetCacheDir == "" {
		opts.AssetCacheDir = DefaultAssetCacheDir()
	}
	m := &Manager{
		userDir:          opts.UserPluginsDir,
		devDirs:          append([]string(nil), opts.DevDirs...),
		bundledDirs:      append([]string(nil), opts.BundledDirs...),
		assets:           NewAssetCache(opts.AssetCacheDir),
		cfgProvider:      opts.ConfigProvider,
		onNotify:         opts.OnNotify,
		onPersistState:   opts.OnPersistState,
		onChange:         opts.OnChange,
		onInvalidate:     opts.OnInvalidate,
		registry:         &ExtensionRegistry{},
		hostCapabilities: godeplugin.NegotiateCapabilities(opts.HostCapabilities, opts.HostCapabilities),
		postNotification: opts.PostNotification,
		extensionGrants:  opts.ExtensionGrants,
	}
	installationWindows.Store(weak.Make(m), struct{}{})
	m.Reload()
	return m
}

// UserPluginsDir returns the directory where marketplace plugins are installed.
func (m *Manager) UserPluginsDir() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.userDir
}

// SetDevDirs updates local development plugin directories and rescans.
func (m *Manager) SetDevDirs(dirs []string) {
	m.mu.Lock()
	m.devDirs = append([]string(nil), dirs...)
	m.mu.Unlock()
	m.Reload()
}

// Reload rescans plugin directories in priority order (installed > dev > bundled),
// keeping already-running unchanged plugins alive while adding/removing changed ones.
func (m *Manager) Reload() {
	if m.reload() && m.onChange != nil {
		m.onChange()
	}
}

// Scans and swaps are serialized. A scan never starts plugin code or holds
// the catalog lock across filesystem access, user callbacks, or process I/O.
func (m *Manager) reload() bool {
	unlock, err := installationLock(context.Background(), m.userDir, catalogLockName, false, false)
	if err != nil {
		return false
	}
	defer unlock()
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	if m.closed.Load() {
		return false
	}

	m.mu.Lock()
	if m.pendingDev != nil {
		m.deferReload = true
		m.mu.Unlock()
		return false
	}
	overlays := maps.Clone(m.development)
	userDir := m.userDir
	devDirs := slices.Clone(m.devDirs)
	bundledDirs := slices.Clone(m.bundledDirs)
	old := m.registry
	m.mu.Unlock()
	version := old.Version + 1
	hostVersion := "dev"
	if m.cfgProvider != nil {
		hostVersion = m.cfgProvider.GodeVersion()
	}
	records := loadInstalledRecords(userDir)
	found := make(map[string]*catalogPlugin)
	for id, active := range overlays {
		if active.workspace == m.primaryWorkspace() {
			found[id] = active
		}
	}
	var issues []ManifestDiagnostic
	report := func(dir string, src PluginSource, err error) {
		issues = append(issues, ManifestDiagnostic{Dir: dir, Source: src, Message: err.Error()})
	}
	discover := func(dir string, src PluginSource) {
		mf, err := LoadManifest(dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				report(dir, src, err)
			}
			return
		}
		if found[mf.ID] != nil {
			return
		}
		hash, err := extensionPackageDigest(mf, dir, hostVersion)
		if err != nil {
			report(dir, src, err)
			return
		}

		p := &catalogPlugin{manifest: mf, dir: dir, source: src, webDigest: hash}
		if src == SourceInstalled {
			p.record = records[mf.ID]
		}
		if mf.Contributes.HasExtensions() {
			p.workspace = m.primaryWorkspace()
		}
		if src == SourceInstalled && hash != "" && records[mf.ID].WebDigest != hash {
			report(dir, src, errors.New("WebView 资源与安装记录不符，请重新安装。页面已停用"))
			p.webDigest = ""
		}
		p.permissions, p.trusted = m.grants(p, records[mf.ID])
		// The same version can have a new manifest in development. Permission
		// or source changes must also invalidate old handles and callbacks.
		if prev := old.plugins[mf.ID]; prev != nil && !prev.instance.retired.Load() && reflect.DeepEqual(prev.record, p.record) && prev.dir == dir && prev.source == src && prev.trusted == p.trusted &&
			prev.workspace == p.workspace && prev.webDigest == p.webDigest && slices.Equal(prev.permissions, p.permissions) && reflect.DeepEqual(prev.manifest, mf) {
			found[mf.ID] = prev
			return
		}
		p.generation = nextInstanceGeneration.Add(1)
		m.bindInstance(p)
		found[mf.ID] = p
	}
	scanRoot := func(root string, src PluginSource) {
		if strings.TrimSpace(root) == "" {
			return
		}
		// Development roots can designate one package rather than a directory of packages.
		if _, err := os.Stat(filepath.Join(root, ManifestFilename)); err == nil {
			discover(root, src)
			return
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				report(root, src, err)
			}
			return
		}
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && e.Name() != "cache" {
				discover(filepath.Join(root, e.Name()), src)
			}
		}
	}
	scanRoot(userDir, SourceInstalled)
	for _, d := range devDirs {
		scanRoot(d, SourceDev)
	}
	for _, d := range bundledDirs {
		scanRoot(d, SourceBundled)
	}

	next := newRegistry(version, found, issues, m.isEnabled)
	m.mu.Lock()
	if m.closed.Load() {
		m.mu.Unlock()
		return false
	}
	var toStop []*catalogPlugin
	for id, prev := range old.plugins {
		if found[id] != prev {
			prev.instance.retire()
			delete(m.development, id)
			toStop = append(toStop, prev)
		}
	}
	m.publishLocked(next)
	m.mu.Unlock()
	for _, prev := range toStop {
		prev.stopRuntime()
	}
	return true
}

func (m *Manager) publishLocked(r *ExtensionRegistry) {
	m.registry = r
	m.catalogVersion.Store(r.Version)
	m.toolIndex = nil
}

func (m *Manager) grants(p *catalogPlugin, rec InstalledRecord) ([]string, bool) {
	mf := p.manifest
	if !mf.Contributes.HasExtensions() {
		// Legacy installs can predate explicit approvals. Never interpret
		// old declarations as consent for new document or page access.
		perms := mf.Permissions
		if p.source == SourceDev {
			if m.extensionGrants == nil {
				return nil, false
			}
			granted, ok := m.extensionGrants(p.dir, p.source, cloneManifest(mf))
			if !ok || len(PermissionDiff(granted, perms)) > 0 {
				return nil, false
			}
		}
		if p.source == SourceInstalled && rec.ID != "" {
			perms = rec.GrantedPermissions
		}
		return slices.DeleteFunc(slices.Clone(perms), isExtensionPermission), true
	}
	var approved []string
	if p.source == SourceInstalled {
		if !rec.ExtensionsApproved || rec.Version != mf.Version || filepath.Clean(p.dir) != filepath.Join(m.userDir, mf.ID) {
			return nil, false
		}
		approved = rec.GrantedPermissions
	} else {
		if m.extensionGrants == nil {
			return nil, false
		}
		grants, ok := m.extensionGrants(p.dir, p.source, cloneManifest(mf))
		if !ok {
			return nil, false
		}
		approved = grants
	}
	var effective []string
	for _, perm := range mf.Permissions {
		if slices.Contains(approved, perm) {
			effective = append(effective, perm)
		}
	}
	return effective, true
}

func (m *Manager) bindInstance(p *catalogPlugin) {
	id := p.manifest.ID
	p.instance = NewInstance(cloneManifest(p.manifest), p.dir, p.source, func() godeplugin.InitParams {
		return m.buildInitParams(p)
	}, func(_ string, n godeplugin.HostNotifyParams) {
		if m.onNotify != nil && m.current(p) {
			m.onNotify(id, n)
		}
	})
	p.instance.postNotification = m.postNotification
	if p.source == SourceInstalled {
		p.instance.pinStart = func() (func(), error) { return m.pinInstallation(p) }
	}
	if p.development != nil {
		p.instance.privateHome = p.development.home
		p.instance.debugAttach = p.development.debug
	}
	p.hints.manager, p.hints.owner = m, p
	p.instance.invalidate = p.hints.invalidate
	p.instance.authorizeStart = func() error {
		if !p.trusted {
			return fmt.Errorf("plugin %s has not been approved", id)
		}
		if (!m.current(p) && !m.preparing(p)) || !m.installationCurrent(p) {
			return fmt.Errorf("plugin %s is disabled or no longer registered", id)
		}
		return nil
	}
	if p.development == nil {
		p.instance.SetPersistStateHandler(func(_ string, st godeplugin.HostPersistStateParams) { m.handlePersistState(p, st) })
	}
}

func (m *Manager) current(p *catalogPlugin) bool {
	return !m.closed.Load() && !p.instance.retired.Load() && m.snapshot().plugins[p.manifest.ID] == p && m.isEnabled(p.manifest.ID) &&
		(p.development == nil && !p.manifest.Contributes.HasExtensions() || p.workspace == m.primaryWorkspace())
}

func (m *Manager) buildInitParams(owner *catalogPlugin) godeplugin.InitParams {
	pluginID := owner.manifest.ID
	p := godeplugin.InitParams{ProtocolVersion: godeplugin.ProtocolVersion, GodeVersion: "dev", Locale: "zh-Hans"}
	extended := owner.manifest.Contributes.HasExtensions()
	if extended {
		p.HostCapabilities = slices.Clone(m.hostCapabilities)
		p.HostCapabilities = slices.DeleteFunc(p.HostCapabilities, func(cap string) bool {
			switch cap {
			case godeplugin.CapabilityWorkspaceList:
				return !hasPermission(owner.permissions, godeplugin.PermissionWorkspaceRead)
			case godeplugin.CapabilityWorkspacePick:
				return !hasPermission(owner.permissions, godeplugin.PermissionDocumentRead)
			case godeplugin.CapabilityStorage:
				return !hasPermission(owner.permissions, godeplugin.PermissionStorage)
			case godeplugin.CapabilityWebView:
				return owner.webDigest == "" || !hasPermission(owner.permissions, godeplugin.PermissionWebView)
			}
			return false
		})
	}
	if m.cfgProvider != nil {
		if v := m.cfgProvider.GodeVersion(); v != "" {
			p.GodeVersion = v
		}
		if loc := m.cfgProvider.Locale(); loc != "" {
			p.Locale = loc
		}
		if owner.development != nil {
			return p
		}
		if !extended || hasPermission(owner.permissions, "workspace:read") && !slices.Contains(m.hostCapabilities, godeplugin.CapabilityWorkspaceList) {
			p.WorkspaceRoots = m.cfgProvider.WorkspaceRoots()
		}
		p.Config = m.cfgProvider.PluginConfig(pluginID)
		if !extended || hasPermission(owner.permissions, "secrets:read-write") {
			p.Secrets = m.resolvePluginSecrets(pluginID)
		}
	}
	return p
}

func (m *Manager) resolvePluginSecrets(pluginID string) map[string]string {
	if m.cfgProvider == nil {
		return nil
	}
	refs := m.cfgProvider.PluginSecretRefs(pluginID)
	if len(refs) == 0 {
		return nil
	}
	out := make(map[string]string, len(refs))
	for k, ref := range refs {
		if v, err := secrets.Resolve(secrets.ServicePlugins, ref); err == nil && v != "" {
			out[k] = v
		}
	}
	return out
}

func (m *Manager) isEnabled(pluginID string) bool {
	if m.cfgProvider == nil {
		return true
	}
	return m.cfgProvider.PluginEnabled(pluginID)
}

// Instance returns the supervised Instance for pluginID, if discovered.
func (m *Manager) Instance(pluginID string) (*Instance, bool) {
	p := m.snapshot().plugins[pluginID]
	if p == nil {
		return nil, false
	}
	return p.instance, true
}

// CatalogVersion changes when discovery replaces the set of plugin manifests.
// Consumers also invalidate their snapshot on changes to enablement settings.
func (m *Manager) CatalogVersion() uint64 { return m.catalogVersion.Load() }

func (m *Manager) snapshot() *ExtensionRegistry {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.registry
}

// Registry returns the registration indexes of a single catalog revision.
func (m *Manager) Registry() ExtensionRegistry { return *m.snapshot() }

// PluginCount includes disabled installations without copying their manifests.
func (m *Manager) PluginCount() int { return len(m.snapshot().ordered) }

// List retains the v1 settings and marketplace API.
func (m *Manager) List() []PluginSnapshot { return m.snapshot().List() }

// List pairs the immutable declarations with live enablement and process state.
func (r ExtensionRegistry) List() []PluginSnapshot {
	out := make([]PluginSnapshot, 0, len(r.ordered))
	for _, p := range r.ordered {
		st, lastErr := p.instance.State()
		status, connected := p.instance.StatusInfo()
		out = append(out, PluginSnapshot{Manifest: cloneManifest(p.manifest), Dir: p.dir, Source: p.source,
			Enabled: r.enabled(p.manifest.ID), Trusted: p.trusted, State: st, LastError: lastErr, StatusText: status, Connected: connected})
	}
	return out
}

func (m *Manager) SidebarContributions() []SidebarContribution {
	r := m.snapshot()
	var out []SidebarContribution
	for _, e := range r.SidebarViews.entries {
		if !r.plugins[e.PluginID].trusted || !r.enabled(e.PluginID) {
			continue
		}
		out = append(out, SidebarContribution{PluginID: e.PluginID, View: e.Value})
	}
	return out
}

func (m *Manager) CommandEntries() []CommandEntry {
	r := m.snapshot()
	var out []CommandEntry
	for _, e := range r.Commands.entries {
		if !r.plugins[e.PluginID].trusted || !r.enabled(e.PluginID) {
			continue
		}
		out = append(out, CommandEntry{PluginID: e.PluginID, Command: e.Value})
	}
	return out
}

func (m *Manager) StatusBarEntries() []StatusBarEntry {
	r := m.snapshot()
	var out []StatusBarEntry
	for _, e := range r.StatusBar.entries {
		p := r.plugins[e.PluginID]
		if !p.trusted || !r.enabled(e.PluginID) {
			continue
		}
		st, _ := p.instance.State()
		status, connected := p.instance.StatusInfo()
		label := e.Value.Label
		if label == "" {
			label = p.manifest.Name
		}
		out = append(out, StatusBarEntry{PluginID: e.PluginID, ID: e.ID, Label: label, State: st, StatusText: status, Connected: connected})
	}
	return out
}

// PushConfig notifies a running plugin that its settings/secrets changed.
func (m *Manager) PushConfig(ctx context.Context, pluginID string) error {
	p := m.snapshot().plugins[pluginID]
	if p == nil {
		return fmt.Errorf("plugin %s not installed", pluginID)
	}
	if !p.trusted || !m.current(p) {
		return fmt.Errorf("plugin %s is disabled or untrusted", pluginID)
	}
	init := m.buildInitParams(p)
	return p.instance.PushConfig(ctx, init.Config, init.Secrets)
}

// StopPlugin stops one plugin subprocess cleanly (e.g. when disabled or before upgrade).
func (m *Manager) StopPlugin(pluginID string) error {
	inst, ok := m.Instance(pluginID)
	if !ok {
		return nil
	}
	return inst.Stop()
}

// DetachForSwap removes pluginID from Manager and stops its process so Installer
// can atomically swap files on disk without concurrent callers restarting the old binary.
func (m *Manager) DetachForSwap(pluginID string) error {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	if m.developmentBusy(pluginID) {
		return ErrEditorInUse
	}
	return m.detachLocked(pluginID)
}

// beginSwap prevents a concurrent scan from putting an old instance back
// between detaching it and replacing its directory. Rescan after a rollback
// as well, so the previous installation becomes available again.
func (m *Manager) beginSwap(pluginID string) (func(), error) {
	m.reloadMu.Lock()
	if m.developmentBusy(pluginID) {
		m.reloadMu.Unlock()
		return nil, ErrEditorInUse
	}
	_ = m.detachLocked(pluginID)
	return m.reloadMu.Unlock, nil
}

func (m *Manager) detachLocked(pluginID string) error {
	m.mu.Lock()
	old := m.registry
	p := old.plugins[pluginID]
	if p == nil {
		m.mu.Unlock()
		return nil
	}
	p.instance.retire()
	kept := maps.Clone(old.plugins)
	delete(kept, pluginID)
	m.publishLocked(newRegistry(old.Version+1, kept, old.diagnostics, m.isEnabled))
	m.mu.Unlock()
	return p.instance.Stop()
}

// EffectivePermissions returns a copy. Removed instances cannot inherit their
// replacement's grants even when the ID is reused.
func (m *Manager) EffectivePermissions(inst *Instance) []string {
	if inst == nil {
		return nil
	}
	p := m.snapshot().plugins[inst.Manifest.ID]
	if p == nil || p.instance != inst {
		return nil
	}
	return slices.Clone(p.permissions)
}

// Close shuts down all running plugin subprocesses and prevents future spawns.
func (m *Manager) Close() {
	if m.closed.Swap(true) {
		return
	}
	installationWindows.Delete(weak.Make(m))
	m.mu.RLock()
	pending := m.pendingDev
	m.mu.RUnlock()
	if pending != nil {
		pending.Abort()
	}
	m.mu.Lock()
	old := m.registry
	for _, p := range old.ordered {
		p.instance.retire()
	}
	for session := range m.editorSessions {
		session.stopped.Store(true)
		if session.stopPages != nil {
			session.stopPages()
		}
		session.closeSHMBuffersForView("", false)
		session.releasePackage()
	}
	m.editorSessions = nil
	m.development = nil
	m.publishLocked(newRegistry(old.Version+1, nil, nil, m.isEnabled))
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, p := range old.ordered {
		wg.Go(p.stopRuntime)
	}
	wg.Wait()
}

// ResolvePluginURI extracts (pluginID, true) from "gode-plugin://<pluginID>/..." or "gode-asset://<pluginID>/...".
func ResolvePluginURI(rawURI string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil {
		return "", false
	}
	if u.Scheme != "gode-plugin" && u.Scheme != "gode-asset" {
		return "", false
	}
	host := strings.TrimSpace(u.Host)
	if host == "" {
		return "", false
	}
	return host, true
}

// OpenDocument routes a "gode-plugin://<pluginID>/..." URI to the owning plugin.
func (m *Manager) OpenDocument(ctx context.Context, uri string, refresh bool) (godeplugin.DocumentView, error) {
	pluginID, ok := ResolvePluginURI(uri)
	if !ok {
		return godeplugin.DocumentView{}, fmt.Errorf("invalid plugin document URI: %q", uri)
	}
	if !m.isEnabled(pluginID) {
		return godeplugin.DocumentView{}, fmt.Errorf("plugin %s is disabled", pluginID)
	}
	inst, ok := m.Instance(pluginID)
	if !ok {
		return godeplugin.DocumentView{}, fmt.Errorf("plugin %s is not installed", pluginID)
	}
	return inst.OpenDocument(ctx, godeplugin.DocumentOpenParams{URI: uri, Refresh: refresh})
}

// ResolveAsset fetches authenticated media bytes for a plugin asset URL, using
// AssetCache first and delegating cache misses to the plugin's asset/resolve RPC.
func (m *Manager) ResolveAsset(ctx context.Context, pluginID, rawURL string) ([]byte, error) {
	if pluginID == "" {
		if id, ok := ResolvePluginURI(rawURL); ok {
			pluginID = id
		}
	}
	if pluginID == "" {
		return nil, errors.New("plugin ID is required to resolve asset")
	}
	p := m.snapshot().plugins[pluginID]
	if p == nil || !p.trusted || !m.current(p) {
		return nil, fmt.Errorf("plugin %s is unavailable or untrusted", pluginID)
	}
	if cached, ok := m.assets.Get(pluginID, rawURL); ok {
		if !m.current(p) {
			return nil, errInstanceRetired
		}
		return cached, nil
	}
	res, err := p.instance.ResolveAsset(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(res.DataBase64)
	if err != nil {
		return nil, fmt.Errorf("decode asset base64: %w", err)
	}
	if len(raw) > MaxAssetBytes {
		return nil, fmt.Errorf("asset exceeds %d bytes", MaxAssetBytes)
	}
	if !m.current(p) {
		return nil, errInstanceRetired
	}
	_ = m.assets.Put(pluginID, rawURL, raw)
	return raw, nil
}

// ExecuteAction routes an action/execute call to pluginID.
func (m *Manager) ExecuteAction(ctx context.Context, pluginID string, params godeplugin.ActionExecuteParams) (godeplugin.ActionExecuteResult, error) {
	if !m.isEnabled(pluginID) {
		return godeplugin.ActionExecuteResult{}, fmt.Errorf("plugin %s is disabled", pluginID)
	}
	inst, ok := m.Instance(pluginID)
	if !ok {
		return godeplugin.ActionExecuteResult{}, fmt.Errorf("plugin %s is not installed", pluginID)
	}
	return inst.ExecuteAction(ctx, params)
}

// QueryView routes a view/query call to pluginID.
func (m *Manager) QueryView(ctx context.Context, pluginID string, params godeplugin.ViewQueryParams) (godeplugin.ViewQueryResult, error) {
	if !m.isEnabled(pluginID) {
		return godeplugin.ViewQueryResult{}, fmt.Errorf("plugin %s is disabled", pluginID)
	}
	inst, ok := m.Instance(pluginID)
	if !ok {
		return godeplugin.ViewQueryResult{}, fmt.Errorf("plugin %s is not installed", pluginID)
	}
	return inst.QueryView(ctx, params)
}

// TestConnection tests connectivity for pluginID.
func (m *Manager) TestConnection(ctx context.Context, pluginID string) (godeplugin.TestConnectionResult, error) {
	if m.closed.Load() {
		return godeplugin.TestConnectionResult{}, errors.New("plugin manager is closed")
	}
	if !m.isEnabled(pluginID) {
		return godeplugin.TestConnectionResult{}, fmt.Errorf("插件 %s 当前已禁用，请先启用后再测试连接", pluginID)
	}
	inst, ok := m.Instance(pluginID)
	if !ok {
		return godeplugin.TestConnectionResult{}, fmt.Errorf("plugin %s is not installed", pluginID)
	}
	return inst.TestConnection(ctx)
}

// MatchExternalURL checks whether any enabled plugin claims to handle an external
// HTTP(S) URL (via contributes.urlHosts or configured siteURL) so Gode's Markdown
// viewer can intercept and open it inside a native plugin tab instead of a browser.
func (m *Manager) MatchExternalURL(rawURL string) (pluginID string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	for _, p := range m.snapshot().ordered {
		if !p.trusted || !m.isEnabled(p.manifest.ID) {
			continue
		}
		for _, pattern := range p.manifest.Contributes.URLHosts {
			if matchHostPattern(host, pattern) {
				return p.manifest.ID, true
			}
		}
		if m.cfgProvider != nil {
			cfg := m.cfgProvider.PluginConfig(p.manifest.ID)
			for _, key := range []string{"siteURL", "jiraBaseURL", "confluenceBaseURL"} {
				if cu, err := url.Parse(strings.TrimSpace(cfg[key])); err == nil && strings.EqualFold(cu.Hostname(), host) {
					return p.manifest.ID, true
				}
			}
		}
	}
	return "", false
}

func matchHostPattern(host, pattern string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if pattern == "" {
		return false
	}
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:] // ".atlassian.net"
		return strings.HasSuffix(host, suffix) && len(host) > len(suffix)
	}
	return host == pattern
}

func (m *Manager) handlePersistState(p *catalogPlugin, st godeplugin.HostPersistStateParams) {
	if m.onPersistState == nil || !p.trusted || !m.current(p) {
		return
	}
	pluginID := p.manifest.ID
	allowSecrets := hasPermission(p.permissions, "secrets:read-write")
	sanitized := godeplugin.HostPersistStateParams{
		RefreshLocal: st.RefreshLocal,
		RefreshTabs:  st.RefreshTabs,
		StatusText:   st.StatusText,
		Connected:    st.Connected,
		RefreshViews: st.RefreshViews,
	}
	if len(st.Config) > 0 {
		cfg := make(map[string]string, len(st.Config))
		for k, v := range st.Config {
			if !isSafeStateKey(k) || looksLikeSecretKey(k) {
				continue
			}
			cfg[k] = v
		}
		if len(cfg) > 0 {
			sanitized.Config = cfg
		}
	}
	if allowSecrets {
		if len(st.Secrets) > 0 {
			secs := make(map[string]string, len(st.Secrets))
			for k, v := range st.Secrets {
				if !isSafeStateKey(k) {
					continue
				}
				secs[k] = v
			}
			if len(secs) > 0 {
				sanitized.Secrets = secs
			}
		}
		for _, k := range st.DeleteSecrets {
			if isSafeStateKey(k) {
				sanitized.DeleteSecrets = append(sanitized.DeleteSecrets, k)
			}
		}
	}
	m.onPersistState(pluginID, sanitized)
}

func isSafeStateKey(k string) bool {
	if len(k) == 0 || len(k) > 64 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func looksLikeSecretKey(k string) bool {
	low := strings.ToLower(k)
	return strings.Contains(low, "secret") || strings.Contains(low, "token") || strings.Contains(low, "password")
}
