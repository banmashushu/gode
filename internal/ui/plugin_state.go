package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/ai"
	"gode/internal/buildinfo"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/plugins"
	"gode/internal/pluginweb"
	"gode/internal/secrets"
	"gode/internal/theme"
	"gode/internal/workflow"
	"gode/pkg/godeplugin"
)

type pluginDocTab struct {
	panel        string
	stale        bool
	Key          string
	URI          string
	PluginID     string
	Title        string
	View         *godeplugin.DocumentView
	Loading      bool
	Err          string
	TOCOpen      bool
	loadSeq      uint64
	mdOpts       *markdown.Options
	mdLinks      markdownLinkCache
	cmOpts       *markdown.Options
	mdPalette    string
	mdDark       bool
	mdFontSize   float32
	headings     []mdHeading
	headingsBody string
}

type pluginPromptFormState struct {
	Open       bool
	PluginID   string
	Spec       *godeplugin.PromptFormSpec
	Values     map[string]string
	Submitting bool
	Err        string
}

type pluginWorkflowModalState struct {
	contextLoad       *pluginContextLoad
	Open              bool
	PluginID          string
	Spec              *godeplugin.WorkflowLaunchSpec
	SelectedAtt       []bool
	AttachCurrentFile bool
	Mode              workflow.ExecutionMode // default workflow.ModeNewBranch
	BranchName        string
	DirtyPolicy       workflow.DirtyTreePolicy
	RunVet            bool
	RunTests          bool
	Race              bool
	TestPackage       string
	MaxFixRounds      int
	DirtyCount        int
}

type pluginWorkflowRunState struct {
	seq          uint64
	Active       bool
	PluginID     string
	IssueKey     string
	PostActionID string
	Stage        workflow.Stage
	Message      string
	Branch       string
	WorktreePath string
	CheckOK      bool
	HasCheck     bool
	Done         bool
	Err          string
	cancel       context.CancelFunc
}

type pluginPermConfirmState struct {
	PluginID           string
	Open               bool
	Title              string
	Subtitle           string
	Permissions        []string
	IsUpgrade          bool
	OfferDefaultEditor bool
	SetAsDefaultEditor bool
	DefaultExtensions  []string
	OnConfirm          func()
}

type pluginMarketplaceUIState struct {
	SubTab          string // "discover", "installed", "registries"
	Search          string
	Category        string // "", "collaboration", "ai", "git", "productivity"
	Entries         []plugins.MarketplaceEntry
	FetchErrs       []plugins.RegistryFetchError
	Loading         bool
	LoadedOnce      bool
	StartupChecked  bool
	StartupNotified bool
	SelectedID      string
	ReadmeCache     map[string]string
	ReadmeLoading   map[string]bool
	ReadmeAttempted map[string]bool
	ReadmeMdOpts    *markdown.Options
	ReadmeMdPalette string
	ReadmeMdDark    bool
	Installing      bool
	InstallProgress plugins.InstallProgress
	InstallErr      string

	// Per-plugin config editing state in Installed sub-tab
	ConfigPluginID   string
	ConfigDraft      map[string]string
	SecretDraft      map[string]string
	ConnTestRunning  bool
	ConnTestPluginID string
	ConnTestMsg      string
	ConnTestOK       bool
	ShowLogsPluginID string

	// Private registry add form & direct URL / local dev install
	NewRegName    string
	NewRegURL     string
	NewRegToken   string
	NewRegErr     string
	DirectArchive string
	DirectSHA256  string
	DirectErr     string
	DevDirInput   string
	DevDirErr     string

	directInstallSeq uint64
}

// pluginConfigSnapshot is a deep-copied, RWMutex-guarded snapshot of plugin settings
// and workspace roots so background plugin/MCP goroutines never read App.cfg or App.eng unsynchronized.
type pluginConfigSnapshot struct {
	locale             string
	roots              []string
	disabled           map[string]bool
	configs            map[string]map[string]string
	secretRefs         map[string]map[string]string
	rendererPreference string
	rendererOverrides  map[string]string
}

type pluginUIState struct {
	developer              *pluginDeveloper
	devWatchInterval       time.Duration // optional per-App override for deterministic dev watcher tests
	devSettleDelay         time.Duration // optional per-App override for deterministic dev reload tests
	pickForTest            plugins.FilePicker
	panels                 map[string]*surfacePanel
	sidePanel, bottomPanel string
	lastDark               bool
	lastLocale             string
	visibleGrids           map[*gridPager]bool
	visibleCanvases        map[*canvasHost]bool
	visibleBitmaps         map[*bitmapHost]bool
	gridCopySeq            uint64
	editorDefaults         map[string]string
	splitPercent           float32
	cfgMu                  sync.RWMutex
	cfgSnap                pluginConfigSnapshot

	mgr       *plugins.Manager
	registry  *plugins.RegistryClient
	installer *plugins.Installer

	activeSidebarKey string // "" for built-in tabs, or "<pluginID>:<viewID>"
	sidebars         map[string]*pluginSidebarViewState

	tabs         []*pluginDocTab
	activeTabKey string

	promptForm      pluginPromptFormState
	wfModal         pluginWorkflowModalState
	wfRun           pluginWorkflowRunState
	permConfirm     pluginPermConfirmState
	market          pluginMarketplaceUIState
	pendingActions  map[string]int
	pendingCopyText string
	pendingOpenURL  string
}

type appPluginConfigProvider struct {
	st *pluginUIState
}

func (p appPluginConfigProvider) GodeVersion() string { return buildinfo.Current().Version }
func (p appPluginConfigProvider) Locale() string {
	p.st.cfgMu.RLock()
	defer p.st.cfgMu.RUnlock()
	return p.st.cfgSnap.locale
}
func (p appPluginConfigProvider) WorkspaceRoots() []string {
	p.st.cfgMu.RLock()
	defer p.st.cfgMu.RUnlock()
	return append([]string(nil), p.st.cfgSnap.roots...)
}
func (p appPluginConfigProvider) PluginEnabled(pluginID string) bool {
	p.st.cfgMu.RLock()
	defer p.st.cfgMu.RUnlock()
	return !p.st.cfgSnap.disabled[pluginID]
}
func (p appPluginConfigProvider) PluginConfig(pluginID string) map[string]string {
	p.st.cfgMu.RLock()
	defer p.st.cfgMu.RUnlock()
	out := map[string]string{}
	for k, v := range p.st.cfgSnap.configs[pluginID] {
		out[k] = v
	}
	return out
}
func (p appPluginConfigProvider) PluginSecretRefs(pluginID string) map[string]string {
	p.st.cfgMu.RLock()
	defer p.st.cfgMu.RUnlock()
	out := map[string]string{}
	for k, v := range p.st.cfgSnap.secretRefs[pluginID] {
		out[k] = v
	}
	return out
}
func (p appPluginConfigProvider) RendererPreference(qualifiedProviderID string) string {
	p.st.cfgMu.RLock()
	defer p.st.cfgMu.RUnlock()
	if kind, ok := p.st.cfgSnap.rendererOverrides[qualifiedProviderID]; ok && kind != "" {
		return kind
	}
	return p.st.cfgSnap.rendererPreference
}

func (a *App) setProviderRendererOverride(qualifiedProviderID, kind string) {
	if qualifiedProviderID == "" {
		return
	}
	pref := plugins.NormalizeRendererPreference(kind)
	if pref == plugins.RendererPreferencePlugin {
		delete(a.cfg.Plugins.RendererOverrides, qualifiedProviderID)
	} else {
		if a.cfg.Plugins.RendererOverrides == nil {
			a.cfg.Plugins.RendererOverrides = map[string]string{}
		}
		a.cfg.Plugins.RendererOverrides[qualifiedProviderID] = pref
	}
	a.persistSettings()
	a.syncPluginConfigSnapshot()
}

func (a *App) clearPluginRendererOverrides(pluginID string) {
	if pluginID == "" || len(a.cfg.Plugins.RendererOverrides) == 0 {
		return
	}
	prefix := pluginID + "/"
	changed := false
	for qid := range a.cfg.Plugins.RendererOverrides {
		if strings.HasPrefix(qid, prefix) {
			delete(a.cfg.Plugins.RendererOverrides, qid)
			changed = true
		}
	}
	if changed {
		a.persistSettings()
		a.syncPluginConfigSnapshot()
	}
}

// syncPluginConfigSnapshot copies current App.cfg.Plugins + workspace roots under
// cfgMu so background RPC/MCP goroutines never race with UI thread mutations.
func (a *App) syncPluginConfigSnapshot() {
	a.navigation.catalog = nil
	var roots []string
	if a.eng != nil {
		for _, r := range a.eng.WorkspaceRoots() {
			roots = append(roots, r.Dir)
		}
	}
	disabled := make(map[string]bool, len(a.cfg.Plugins.Disabled))
	for k, v := range a.cfg.Plugins.Disabled {
		disabled[k] = v
	}
	configs := make(map[string]map[string]string, len(a.cfg.Plugins.Configs))
	for pid, m := range a.cfg.Plugins.Configs {
		cp := make(map[string]string, len(m))
		for k, v := range m {
			cp[k] = v
		}
		configs[pid] = cp
	}
	secretRefs := make(map[string]map[string]string, len(a.cfg.Plugins.SecretRefs))
	for pid, m := range a.cfg.Plugins.SecretRefs {
		cp := make(map[string]string, len(m))
		for k, v := range m {
			cp[k] = v
		}
		secretRefs[pid] = cp
	}
	rendererOverrides := make(map[string]string, len(a.cfg.Plugins.RendererOverrides))
	for k, v := range a.cfg.Plugins.RendererOverrides {
		rendererOverrides[k] = v
	}
	a.plugins.cfgMu.Lock()
	oldRoots := a.plugins.cfgSnap.roots
	a.plugins.cfgSnap = pluginConfigSnapshot{
		locale:             a.cfg.Locale,
		roots:              roots,
		disabled:           disabled,
		configs:            configs,
		secretRefs:         secretRefs,
		rendererPreference: a.cfg.Plugins.RendererPreference,
		rendererOverrides:  rendererOverrides,
	}
	a.plugins.cfgMu.Unlock()
	if mgr := a.plugins.mgr; mgr != nil && !slices.Equal(oldRoots, roots) {
		newProject := len(oldRoots) == 0 || len(roots) == 0 || filepath.Clean(oldRoots[0]) != filepath.Clean(roots[0])
		a.releaseSurfacePanels("")
		// Keep live document models when adding or dropping a secondary
		// root. Invalidate queued requests even if a draft needs its DOM.
		for _, tab := range a.tabs {
			if tab != nil && tab.surface != nil {
				for i := range tab.surface.views {
					v := &tab.surface.views[i]
					if !newProject && v.pageDraft() {
						v.suspendWebPage()
					} else {
						v.closeWebPage()
					}
				}
			}
		}
		mgr.RefreshWorkspace(newProject)
	}
}

func (a *App) initPlugins() {
	if a.plugins.sidebars == nil {
		a.plugins.sidebars = make(map[string]*pluginSidebarViewState)
	}
	if a.plugins.market.ReadmeCache == nil {
		a.plugins.market.ReadmeCache = make(map[string]string)
	}
	if a.plugins.market.ReadmeLoading == nil {
		a.plugins.market.ReadmeLoading = make(map[string]bool)
	}
	if a.plugins.market.ReadmeAttempted == nil {
		a.plugins.market.ReadmeAttempted = make(map[string]bool)
	}
	if a.plugins.market.SubTab == "" {
		a.plugins.market.SubTab = "discover"
	}
	a.syncPluginConfigSnapshot()

	userDir := plugins.DefaultUserPluginsDir()
	a.plugins.mgr = plugins.NewManager(plugins.ManagerOptions{
		HostCapabilities: plugins.DesktopCapabilities(pluginweb.Available()),
		OnInvalidate:     a.invalidateSurface,
		UserPluginsDir:   userDir,
		DevDirs:          a.cfg.Plugins.DevPluginDirs,
		BundledDirs:      plugins.DefaultBundledPluginDirs(),
		AssetCacheDir:    plugins.DefaultAssetCacheDir(),
		ConfigProvider:   appPluginConfigProvider{st: &a.plugins},
		PostNotification: a.postUI,
		OnNotify: func(pluginID string, n godeplugin.HostNotifyParams) {
			tone := n.Level
			if tone == "" {
				tone = "info"
			}
			if a.plugins.mgr != nil {
				if inst, ok := a.plugins.mgr.Instance(pluginID); ok && inst.Source == plugins.SourceDev {
					a.notifyToastSilentLog(pluginID, n.Message, tone)
					return
				}
			}
			a.notifyToast(pluginID, n.Message, tone)
		},
		OnPersistState: a.applyPluginPersistedState,
		OnChange: func() {
			a.postUI(func() {
				a.syncPluginMCPBridge()
			})
		},
	})
	a.plugins.registry = plugins.NewRegistryClient(filepath.Join(userDir, "cache"))
	a.plugins.installer = plugins.NewInstaller(userDir, a.plugins.mgr)
	a.syncPluginMCPBridge()
}

func (a *App) syncPluginMCPBridge() {
	if a.mcpGateway != nil && a.plugins.mgr != nil {
		a.mcpGateway.SetPluginTools(a.plugins.mgr)
	}
}

func (a *App) closePlugins() {
	a.cancelDevelopment()
	a.releaseFileEditors("")
	if a.plugins.wfRun.cancel != nil {
		a.plugins.wfRun.cancel()
		a.plugins.wfRun.cancel = nil
	}
	if a.plugins.mgr != nil {
		a.plugins.mgr.Close()
	}
}

func (a *App) hasBlockingPluginModal() bool {
	if active := a.plugins.sidebars[a.plugins.activeSidebarKey]; active != nil && active.dialog.open && a.showSidebar {
		return true
	}
	return a.plugins.promptForm.Open || a.plugins.wfModal.Open || a.plugins.permConfirm.Open
}

func (a *App) activePluginTab() *pluginDocTab {
	if a.plugins.activeTabKey == "" {
		return nil
	}
	for _, pt := range a.plugins.tabs {
		if pt.Key == a.plugins.activeTabKey {
			return pt
		}
	}
	return nil
}

func (a *App) activatePluginTab(key string) {
	a.plugins.activeTabKey = key
	a.activeDiffKey = ""
	a.page = 0
}

func (a *App) closePluginTab(key string) {
	idx := -1
	for i, pt := range a.plugins.tabs {
		if pt.Key == key {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	if panel := a.plugins.tabs[idx].panel; panel != "" {
		a.dropSurfacePanel(panel)
	}
	a.plugins.tabs = slices.Delete(a.plugins.tabs, idx, idx+1)
	if a.plugins.activeTabKey == key {
		if idx < len(a.plugins.tabs) {
			a.plugins.activeTabKey = a.plugins.tabs[idx].Key
		} else if len(a.plugins.tabs) > 0 {
			a.plugins.activeTabKey = a.plugins.tabs[len(a.plugins.tabs)-1].Key
		} else {
			a.plugins.activeTabKey = ""
		}
	}
}

func (a *App) openPluginDocument(uri string, refresh bool) {
	uri = strings.TrimSpace(uri)
	if uri == "" || a.plugins.mgr == nil {
		return
	}
	pluginID, ok := plugins.ResolvePluginURI(uri)
	if !ok {
		if pid, matched := a.plugins.mgr.MatchExternalURL(uri); matched {
			pluginID = pid
		} else {
			return
		}
	}

	var pt *pluginDocTab
	for _, existing := range a.plugins.tabs {
		if existing.URI == uri {
			pt = existing
			break
		}
	}
	if pt == nil {
		pt = &pluginDocTab{
			Key:      "pdoc:" + uri,
			URI:      uri,
			PluginID: pluginID,
			Title:    shortPluginDocTitle(uri),
			TOCOpen:  true,
		}
		a.plugins.tabs = append(a.plugins.tabs, pt)
	}
	a.activatePluginTab(pt.Key)
	if pt.stale {
		refresh = true
		pt.stale = false
	}

	if pt.View != nil && !refresh && !pt.Loading {
		return
	}
	if refresh {
		// Clear cached markdown.Options so failed image fetches retry cleanly.
		pt.mdOpts = nil
		pt.cmOpts = nil
	}

	pt.Loading = true
	pt.Err = ""
	pt.loadSeq++
	seq := pt.loadSeq
	mgr := a.plugins.mgr
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		var doc godeplugin.DocumentView
		var err error
		if _, isPluginURI := plugins.ResolvePluginURI(uri); isPluginURI {
			doc, err = mgr.OpenDocument(ctx, uri, refresh)
		} else if inst, ok := mgr.Instance(pluginID); ok {
			doc, err = inst.OpenDocument(ctx, godeplugin.DocumentOpenParams{URI: uri, Refresh: refresh})
		} else {
			err = fmt.Errorf("plugin %s not found", pluginID)
		}
		a.postUI(func() {
			if pt.loadSeq != seq {
				return
			}
			pt.Loading = false
			if err != nil {
				pt.Err = err.Error()
				return
			}
			pt.View = &doc
			pt.mdLinks = markdownLinkCache{}
			if doc.TabTitle != "" {
				pt.Title = doc.TabTitle
			} else if doc.Title != "" {
				pt.Title = doc.Title
			}
			if doc.URI != "" && doc.URI != pt.URI {
				canonicalKey := "pdoc:" + doc.URI
				// Deduplicate if an existing tab already has the canonical URI.
				var dup *pluginDocTab
				for _, other := range a.plugins.tabs {
					if other != pt && other.Key == canonicalKey {
						dup = other
						break
					}
				}
				if dup != nil {
					dup.View = &doc
					dup.mdLinks = markdownLinkCache{}
					dup.Title = pt.Title
					dup.Err = ""
					dup.Loading = false
					if refresh {
						dup.mdOpts = nil
						dup.cmOpts = nil
					}
					wasActive := a.plugins.activeTabKey == pt.Key
					a.closePluginTab(pt.Key)
					if wasActive {
						a.activatePluginTab(dup.Key)
					}
				} else {
					oldKey := pt.Key
					pt.URI = doc.URI
					pt.Key = canonicalKey
					if a.plugins.activeTabKey == oldKey {
						a.plugins.activeTabKey = canonicalKey
					}
				}
			}
		})
	}()
}

// clearPluginUIOnDisableOrUninstall cleans up stale sidebar, tab, and config UI
// state when a plugin is disabled or uninstalled.
func (a *App) clearPluginUIOnDisableOrUninstall(pluginID string, closeTabs bool) {
	a.navigation.catalog = nil
	for key, st := range a.plugins.sidebars {
		if st.PluginID == pluginID {
			st.querySeq++
			delete(a.plugins.sidebars, key)
		}
	}
	if strings.HasPrefix(a.plugins.activeSidebarKey, pluginID+":") {
		a.plugins.activeSidebarKey = ""
		a.sidebarTab = sidebarPlugins
		a.centerPage("")
	}
	for key := range a.plugins.pendingActions {
		if strings.HasPrefix(key, pluginID+"|") {
			delete(a.plugins.pendingActions, key)
		}
	}
	if a.plugins.market.ShowLogsPluginID == pluginID {
		a.plugins.market.ShowLogsPluginID = ""
	}
	if closeTabs {
		if a.plugins.market.ConfigPluginID == pluginID {
			a.plugins.market.ConfigPluginID = ""
		}
		kept := a.plugins.tabs[:0]
		for _, pt := range a.plugins.tabs {
			if pt.PluginID == pluginID {
				if a.plugins.activeTabKey == pt.Key {
					a.plugins.activeTabKey = ""
				}
				continue
			}
			kept = append(kept, pt)
		}
		clear(a.plugins.tabs[len(kept):])
		a.plugins.tabs = kept
	}
}

func shortPluginDocTitle(uri string) string {
	parts := strings.Split(strings.TrimRight(uri, "/"), "/")
	if len(parts) > 0 && parts[len(parts)-1] != "" {
		return parts[len(parts)-1]
	}
	return "Document"
}

func pluginActionKey(pluginID, docURI, actionID string) string {
	return pluginID + "|" + docURI + "|" + actionID
}

func (a *App) isPluginActionPending(pluginID, docURI, actionID string) bool {
	return a.plugins.pendingActions[pluginActionKey(pluginID, docURI, actionID)] > 0
}

func (a *App) executePluginAction(pluginID string, params godeplugin.ActionExecuteParams) {
	if a.plugins.mgr == nil {
		return
	}
	actKey := pluginActionKey(pluginID, params.DocumentURI, params.ActionID)
	if a.plugins.pendingActions == nil {
		a.plugins.pendingActions = map[string]int{}
	}
	a.plugins.pendingActions[actKey]++
	mgr := a.plugins.mgr
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		params.DeferContext = params.FormValues == nil
		res, err := mgr.ExecuteAction(ctx, pluginID, params)
		a.postUI(func() {
			if n := a.plugins.pendingActions[actKey]; n <= 1 {
				delete(a.plugins.pendingActions, actKey)
			} else {
				a.plugins.pendingActions[actKey] = n - 1
			}
			a.plugins.promptForm.Submitting = false
			if err != nil {
				if a.plugins.promptForm.Open {
					a.plugins.promptForm.Err = err.Error()
				}
				a.notifyToast(pluginID, err.Error(), "error")
				return
			}
			a.plugins.promptForm.Open = false
			a.handlePluginActionResult(pluginID, params.DocumentURI, res)
			if res.ContextPending && params.DeferContext {
				params.DeferContext = false
				load := &pluginContextLoad{pluginID: pluginID, params: params}
				switch {
				case res.OpenWorkflowDialog != nil:
					a.plugins.wfModal.contextLoad = load
				case res.InvokeAI != nil && !res.InvokeAI.AutoSend:
					load.forAI = true
					load.session = a.ai.activeID
					a.ai.contextLoad = load
				default:
					return
				}
				a.loadPluginContext(load)
			}
		})
	}()
}

func (a *App) handlePluginActionResult(pluginID, docURI string, res godeplugin.ActionExecuteResult) {
	if res.OpenSurface != nil {
		a.openSurfacePanel(pluginID, res.OpenSurface.ProviderID)
	}
	if res.CopyText != "" {
		a.plugins.pendingCopyText = res.CopyText
	}
	if res.Toast != "" {
		tone := res.ToastTone
		if tone == "" {
			tone = "info"
		}
		a.notifyToast(pluginID, res.Toast, tone)
	}
	if res.OpenURL != "" {
		if safeURL, ok := validatePluginMarkdownURL(res.OpenURL); ok {
			a.plugins.pendingOpenURL = safeURL
		} else {
			a.notifyToast(pluginID, a.tr("已拦截不安全的外部链接协议", "Blocked unsafe external URL scheme"), "warn")
		}
	}
	if res.OpenSettings {
		a.openPluginSettings(pluginID)
	}
	if res.OpenDocumentURI != "" {
		a.openPluginDocument(res.OpenDocumentURI, false)
	}
	for _, prefix := range res.InvalidateDocumentPrefixes {
		for _, pt := range a.plugins.tabs {
			if pt.PluginID == pluginID && (pt.URI == prefix || strings.HasSuffix(prefix, "/") && strings.HasPrefix(pt.URI, prefix)) {
				pt.stale = true
				pt.loadSeq++
				pt.Loading = false
			}
		}
	}
	if res.RefreshDocument && docURI != "" {
		a.openPluginDocument(docURI, true)
	}
	if res.RefreshView || len(res.RefreshTabs) > 0 {
		a.invalidatePluginViews(pluginID, res.RefreshTabs)
	}
	if res.QuickAction != nil {
		for _, pt := range a.plugins.tabs {
			if pt.PluginID == pluginID && pt.URI == docURI && pt.View != nil && pt.View.Details != nil {
				pt.View.Details.QuickAction = res.QuickAction
			}
		}
	}
	if res.InvokeAI != nil {
		atts := make([]ai.ContextAttachment, 0, len(res.InvokeAI.Attachments))
		for _, wa := range res.InvokeAI.Attachments {
			atts = append(atts, ai.ContextAttachment{
				Kind:    wa.Kind,
				Label:   wa.Label,
				Content: wa.Content,
			})
		}
		a.openAIWithPrompt(res.InvokeAI.Prompt, atts, res.InvokeAI.AutoSend)
	}
	if res.OpenWorkflowDialog != nil {
		a.openPluginWorkflowModal(pluginID, res.OpenWorkflowDialog)
	}
	if res.OpenPromptForm != nil {
		vals := make(map[string]string, len(res.OpenPromptForm.Fields))
		for _, f := range res.OpenPromptForm.Fields {
			vals[f.Key] = f.Default
		}
		a.plugins.promptForm = pluginPromptFormState{
			Open:     true,
			PluginID: pluginID,
			Spec:     res.OpenPromptForm,
			Values:   vals,
		}
	}
}

func (a *App) openPluginSettings(pluginID string) {
	a.openSettings("plugins")
	a.plugins.market.SubTab = "installed"
	a.selectPluginForConfig(pluginID)
}

func (a *App) selectPluginForConfig(pluginID string) {
	a.plugins.market.ConfigPluginID = pluginID
	a.plugins.market.ConfigDraft = map[string]string{}
	a.plugins.market.SecretDraft = map[string]string{}
	a.plugins.market.ConnTestMsg = ""
	a.plugins.market.ConnTestOK = false
	if a.plugins.mgr == nil {
		return
	}
	inst, ok := a.plugins.mgr.Instance(pluginID)
	if !ok {
		return
	}
	savedCfg := a.cfg.Plugins.Configs[pluginID]
	savedSec := a.cfg.Plugins.SecretRefs[pluginID]
	for _, f := range inst.Manifest.Contributes.SettingsSchema {
		if f.Type == "secret" {
			ref := savedSec[f.Key]
			if strings.HasPrefix(ref, "$") {
				a.plugins.market.SecretDraft[f.Key] = ref
			} else {
				a.plugins.market.SecretDraft[f.Key] = ""
			}
		} else {
			v := savedCfg[f.Key]
			if v == "" {
				v = f.Default
			}
			a.plugins.market.ConfigDraft[f.Key] = v
		}
	}
}

func (a *App) savePluginConfigForm(pluginID string) error {
	if a.plugins.mgr == nil {
		return nil
	}
	inst, ok := a.plugins.mgr.Instance(pluginID)
	if !ok {
		return fmt.Errorf("plugin %s not found", pluginID)
	}
	if a.cfg.Plugins.Configs == nil {
		a.cfg.Plugins.Configs = map[string]map[string]string{}
	}
	if a.cfg.Plugins.SecretRefs == nil {
		a.cfg.Plugins.SecretRefs = map[string]map[string]string{}
	}
	if a.cfg.Plugins.Configs[pluginID] == nil {
		a.cfg.Plugins.Configs[pluginID] = map[string]string{}
	}
	if a.cfg.Plugins.SecretRefs[pluginID] == nil {
		a.cfg.Plugins.SecretRefs[pluginID] = map[string]string{}
	}

	for _, f := range inst.Manifest.Contributes.SettingsSchema {
		if !pluginSettingFieldVisible(f, a.plugins.market.ConfigDraft) {
			continue
		}
		if f.Type == "secret" {
			val := strings.TrimSpace(a.plugins.market.SecretDraft[f.Key])
			if val == "" {
				continue
			}
			if strings.HasPrefix(val, "$") {
				a.cfg.Plugins.SecretRefs[pluginID][f.Key] = val
			} else {
				ref, err := secrets.Save(secrets.ServicePlugins, secrets.PluginAccount(pluginID, f.Key), val)
				if err != nil {
					return err
				}
				a.cfg.Plugins.SecretRefs[pluginID][f.Key] = ref
				a.plugins.market.SecretDraft[f.Key] = ""
			}
			a.saveEvenIfSame("plugins", "secret_refs", pluginID, f.Key)
		} else {
			a.saveEvenIfSame("plugins", "configs", pluginID, f.Key)
			a.cfg.Plugins.Configs[pluginID][f.Key] = strings.TrimSpace(a.plugins.market.ConfigDraft[f.Key])
		}
	}
	a.persistSettings()
	mgr := a.plugins.mgr
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := mgr.PushConfig(ctx, pluginID)
		a.postUI(func() {
			if mgr != a.plugins.mgr {
				return
			}
			if err != nil {
				a.notifyToast(pluginID, err.Error(), "error")
				return
			}
			a.resetPluginViews(pluginID)
		})
	}()
	return nil
}

// applyPluginPersistedState persists plugin-owned config and OS-keychain secrets
// sent via host/persistState (e.g., OAuth 2.0 login & rotated refresh tokens).
func (a *App) applyPluginPersistedState(pluginID string, st godeplugin.HostPersistStateParams) {
	if a.cfg.Plugins.Configs == nil {
		a.cfg.Plugins.Configs = map[string]map[string]string{}
	}
	if a.cfg.Plugins.SecretRefs == nil {
		a.cfg.Plugins.SecretRefs = map[string]map[string]string{}
	}
	if a.cfg.Plugins.Configs[pluginID] == nil {
		a.cfg.Plugins.Configs[pluginID] = map[string]string{}
	}
	if a.cfg.Plugins.SecretRefs[pluginID] == nil {
		a.cfg.Plugins.SecretRefs[pluginID] = map[string]string{}
	}

	dirty := false
	for k, v := range st.Config {
		v = strings.TrimSpace(v)
		if v == "" {
			delete(a.cfg.Plugins.Configs[pluginID], k)
		} else {
			a.cfg.Plugins.Configs[pluginID][k] = v
		}
		a.saveEvenIfSame("plugins", "configs", pluginID, k)
		dirty = true
		if a.plugins.market.ConfigPluginID == pluginID && a.plugins.market.ConfigDraft != nil {
			a.plugins.market.ConfigDraft[k] = v
		}
	}
	for k, val := range st.Secrets {
		if strings.TrimSpace(val) == "" {
			continue
		}
		ref, err := secrets.Save(secrets.ServicePlugins, secrets.PluginAccount(pluginID, k), val)
		if err == nil && ref != "" {
			a.saveEvenIfSame("plugins", "secret_refs", pluginID, k)
			a.cfg.Plugins.SecretRefs[pluginID][k] = ref
			dirty = true
		}
	}
	for _, k := range st.DeleteSecrets {
		_ = secrets.Delete(secrets.ServicePlugins, secrets.PluginAccount(pluginID, k))
		delete(a.cfg.Plugins.SecretRefs[pluginID], k)
		a.saveEvenIfSame("plugins", "secret_refs", pluginID, k)
		dirty = true
	}
	if dirty {
		// Changes to a plugin's own state (e.g. recent documents) must
		// not reconfigure language servers or toolchains.
		a.syncPluginConfigSnapshot()
		if err := a.saveSettings(); err != nil {
			a.notifyToast(pluginID, err.Error(), "error")
		}
	}
	if st.RefreshViews {
		a.resetPluginViews(pluginID)
	} else if len(st.RefreshTabs) > 0 {
		a.invalidatePluginViews(pluginID, st.RefreshTabs)
	} else if st.RefreshLocal {
		a.refreshMatchingViews(pluginID, func(st *pluginSidebarViewState) bool { return st.Result != nil && st.Result.Local })
	}
}

func pluginSettingFieldVisible(f godeplugin.SettingField, draft map[string]string) bool {
	if len(f.ShowWhen) == 0 {
		return true
	}
	for k, want := range f.ShowWhen {
		got := strings.TrimSpace(draft[k])
		if got == "" && k == "authMode" {
			got = "oauth2"
		}
		if !strings.EqualFold(got, strings.TrimSpace(want)) {
			return false
		}
	}
	return true
}

func (a *App) openPluginWorkflowModal(pluginID string, spec *godeplugin.WorkflowLaunchSpec) {
	if spec == nil {
		return
	}
	sel := make([]bool, len(spec.Attachments))
	for i, att := range spec.Attachments {
		sel[i] = att.Selected
	}
	mode := workflow.ExecutionMode(a.cfg.Plugins.DefaultWorkflowMode)
	if mode != workflow.ModeWorktree && mode != workflow.ModeCurrentBranch {
		mode = workflow.ModeNewBranch
	}
	dirtyCount := 0
	if a.gitStatus.IsRepo {
		dirtyCount = len(a.gitStatus.Staged) + len(a.gitStatus.Unstaged) + len(a.gitStatus.Conflicts)
	}
	branch := spec.SuggestedBranch
	if branch == "" {
		branch = workflow.SuggestBranchName(spec.IssueKey, spec.Title)
	}
	testPkg := spec.DefaultTestPkg
	if testPkg == "" {
		testPkg = "./..."
	}
	a.plugins.wfModal = pluginWorkflowModalState{
		Open:         true,
		PluginID:     pluginID,
		Spec:         spec,
		SelectedAtt:  sel,
		Mode:         mode,
		BranchName:   branch,
		RunVet:       true,
		RunTests:     true,
		Race:         false,
		TestPackage:  testPkg,
		MaxFixRounds: 2,
		DirtyCount:   dirtyCount,
	}
}

func pluginRawFSPath(p string) string {
	if p == "" {
		return ""
	}
	if strings.TrimSpace(p) == "" {
		if _, err := os.Lstat(p); err != nil {
			return ""
		}
	}
	return p
}

func pluginContainsDotDot(p string) bool {
	for start := 0; start < len(p); {
		for start < len(p) && (os.IsPathSeparator(p[start]) || p[start] == '/') {
			start++
		}
		end := start
		for end < len(p) && !os.IsPathSeparator(p[end]) && p[end] != '/' {
			end++
		}
		if end > start && p[start:end] == ".." {
			return true
		}
		start = end
	}
	return false
}

func pluginSafeCleanDir(p string) string {
	raw := pluginRawFSPath(p)
	if raw == "" {
		return ""
	}
	if !pluginContainsDotDot(raw) {
		return filepath.Clean(raw)
	}
	if eval, err := filepath.EvalSymlinks(raw); err == nil && pluginRawFSPath(eval) != "" {
		return filepath.Clean(eval)
	}
	return raw
}

func pluginSameDir(a, b string) bool {
	ra, rb := pluginRawFSPath(a), pluginRawFSPath(b)
	if ra == "" || rb == "" {
		return false
	}
	if filepath.IsAbs(ra) == filepath.IsAbs(rb) {
		if fiA, errA := os.Stat(ra); errA == nil {
			if fiB, errB := os.Stat(rb); errB == nil {
				return os.SameFile(fiA, fiB)
			}
		}
	}
	return sameWorkspaceDir(pluginSafeCleanDir(ra), pluginSafeCleanDir(rb))
}

func scopeRootAliasForDir(eng *engine.Engine, dir string) string {
	rawDir := pluginRawFSPath(dir)
	if eng == nil || rawDir == "" {
		return ""
	}
	for _, r := range eng.WorkspaceRoots() {
		if pluginSameDir(r.Dir, rawDir) {
			return r.Name
		}
	}
	return pluginSafeCleanDir(rawDir)
}

func (a *App) isPluginLiveTargetEligible(hub *ai.Hub, ps ai.Session, targetRoot string) bool {
	// Any session bound to a Hub task (via TargetID, any Hub TargetSpec
	// referencing ps.ID, or an active managed turn run) owns its own managed
	// lifecycle and Live write lease identity. Live plugin workflows acquire
	// their own LiveWriteScheduler lease (wfTargetID/wfRunID), so reusing ANY
	// task-bound session — including a healthy ExecCompleted writable Live task
	// on the same root — would either fail admission (target_inactive /
	// live_write_slot_lost) or mix workflow turns into the task's history.
	// Always isolate task-bound sessions into a fresh independent workflow session.
	if strings.TrimSpace(ps.TargetID) != "" {
		return false
	}
	if sid := strings.TrimSpace(ps.ID); sid != "" {
		if hub != nil {
			for _, spec := range hub.Targets() {
				if spec != nil && strings.TrimSpace(spec.SessionID) == sid {
					return false
				}
			}
		}
		if expTID, _, hasActiveRun := lookupActiveTurnRun(sid); hasActiveRun && strings.TrimSpace(expTID) != "" {
			return false
		}
	}
	return true
}

func (a *App) launchPluginWorkflow() {
	m := &a.plugins.wfModal
	if m.Spec == nil || m.contextLoad != nil || a.eng == nil || a.winClosed.Load() {
		return
	}

	eng := a.eng
	aiMgr := a.ai.mgr
	workflowMode := m.Mode

	// Resolve ONE canonical root shared across ownership checks, Git prep,
	// Live write lock, AI session binding, changed-file detection, and checks.
	targetRoot := pluginRawFSPath(a.activeGitRootDir())
	if targetRoot == "" {
		targetRoot = pluginRawFSPath(eng.RootDir())
	}
	if targetRoot != "" {
		targetRoot = pluginSafeCleanDir(targetRoot)
	}

	hub := a.appHub()
	winID := a.windowID()
	if hub != nil && targetRoot != "" && hub.EffectiveReviewAccess(targetRoot, winID) != ai.AccessManage {
		errMsg := a.tr(
			"该仓库当前由其他窗口接管，仅可只读查看，禁止在当前窗口执行写入工作流",
			"This repository is managed by another window (read-only preview); writable workflows are blocked here.",
		)
		runSeq := a.plugins.wfRun.seq + 1
		a.plugins.wfRun = pluginWorkflowRunState{
			seq:          runSeq,
			Active:       true,
			PluginID:     m.PluginID,
			IssueKey:     m.Spec.IssueKey,
			PostActionID: m.Spec.PostActionID,
			Stage:        workflow.StageFailed,
			Message:      errMsg,
			Done:         true,
			Err:          errMsg,
		}
		m.Open = false
		a.statusMsg = errMsg
		a.notifyToast(a.tr("只读预览模式", "Read-Only Preview"), errMsg, "warning")
		return
	}

	// Snapshot active chat & evaluate send guard BEFORE acquiring the workflow's
	// own LiveWriteScheduler slot so the workflow's own lock never falsely marks
	// a healthy compatible chat as blocked, while any frozen/merged/missing/
	// deleted/cleaned/read-only/worktree/foreign-owned chat is strictly isolated.
	var (
		preLockActiveSess *ai.Session
		preLockSnap       ai.Session
		preLockHasSnap    bool
		preLockGuard      aiSessionSendGuard
	)
	if workflowMode != workflow.ModeWorktree {
		preLockActiveSess = a.ensureActiveAISession()
		if preLockActiveSess != nil && aiMgr != nil {
			if ps, ok := aiMgr.SessionSnapshot(preLockActiveSess.ID); ok {
				preLockSnap = ps
				preLockHasSnap = true
				preLockGuard = a.evaluateAISessionSendGuard(ps)
			}
		}
	}

	// Live plugin workflows mutate the workspace directly (git branch / edits / tests),
	// so they MUST capture the initial physical directory identity (preserving any
	// raw entry alias such as a symlink) and acquire the exclusive LiveWriteScheduler
	// slot on targetRoot before launching.
	rawTargetRoot := preserveRawWorkspaceAlias(eng, targetRoot)
	if rawTargetRoot == "" {
		rawTargetRoot = targetRoot
	}
	var (
		pluginPhysID       livePhysicalDirIdentity
		initialWorkflowPin workflow.DirIdentityPin
		initialPhysicalPin workflow.DirIdentityPin
	)
	if rawTargetRoot != "" {
		pin, pinErr := workflow.CaptureGitBaseDirPinIfRepo(rawTargetRoot)
		if workflowMode != workflow.ModeWorktree {
			pluginPhysID = a.captureLivePhysicalDirIdentity(rawTargetRoot, rawTargetRoot)
			if physErr := pluginPhysID.verify(); physErr != nil || pinErr != nil {
				errMsg := a.launchIneligibleMessage("live_physical_dir_drift")
				runSeq := a.plugins.wfRun.seq + 1
				a.plugins.wfRun = pluginWorkflowRunState{
					seq:          runSeq,
					Active:       true,
					PluginID:     m.PluginID,
					IssueKey:     m.Spec.IssueKey,
					PostActionID: m.Spec.PostActionID,
					Stage:        workflow.StageFailed,
					Message:      errMsg,
					Done:         true,
					Err:          errMsg,
				}
				m.Open = false
				a.statusMsg = errMsg
				a.notifyToast(a.tr("Live 目录身份漂移", "Live Directory Identity Drift"), errMsg, "warning")
				return
			}
		}
		if pinErr == nil && pin.Active() {
			initialWorkflowPin = pin
			initialPhysicalPin = pin.WithoutGitIdentityPin()
		}
	}

	var liveLockDir, liveLockTargetID, liveLockRunID string
	if workflowMode != workflow.ModeWorktree {
		canonRoot := canonicalWorkspaceKey(targetRoot)
		if canonRoot != "" && hub != nil {
			wfTargetID := "plugin-wf-" + ai.NewTargetID()
			wfRunID := ai.NewRunID()
			// Keep LiveWriteEntry.SessionID empty so window-close routes through
			// liveRunHandle (workflowCancel) and never cancels an unrelated busy user chat.
			slotKey, granted, _ := hub.Scheduler().AcquireOrQueueEntryKey(canonRoot, ai.LiveWriteEntry{
				TargetID:      wfTargetID,
				RunID:         wfRunID,
				SessionID:     "",
				OwnerWindowID: winID,
			})
			if !granted {
				hub.Scheduler().RemoveFromQueue(canonRoot, wfTargetID)
				msg := a.tr("当前工作区已有 Live 写任务运行中，请切换为独立 Worktree 或等待其完成", "Another Live write task is running in this workspace; switch to Isolated Worktree or wait for it to finish.")
				a.statusMsg = msg
				a.notifyToast(a.tr("工作区写锁被占用", "Workspace Write Lock Held"), msg, "warning")
				return
			}
			liveLockDir = canonRoot
			if slotKey != "" {
				liveLockDir = slotKey
			}
			liveLockTargetID = wfTargetID
			liveLockRunID = wfRunID
		}
	}

	// Preserve existing protection for a busy writable Live chat on targetRoot:
	// fail cleanly BEFORE Git prep or cancelling/stomping the active user chat.
	if workflowMode != workflow.ModeWorktree && preLockActiveSess != nil && preLockHasSnap && aiMgr != nil && aiMgr.IsRunning(preLockActiveSess.ID) {
		ps := preLockSnap
		psWritable := !ps.ForceReadOnly && ps.Mode != ai.ModeAsk && ps.Mode != ai.ModePlan && ps.Approval != ai.ApprovalReadOnly
		psDir := pluginRawFSPath(ps.BoundWorkdir)
		if psDir == "" {
			psDir = pluginRawFSPath(ps.WorkspaceRoot)
		}
		if psWritable && (psDir == "" || targetRoot == "" || pluginSameDir(psDir, targetRoot)) {
			if liveLockDir != "" && liveLockTargetID != "" && hub != nil {
				if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(liveLockDir, liveLockTargetID, liveLockRunID); ok && nextEntry != nil {
					dispatchWokenLiveWriteEntry(hub, a, liveLockDir, nextEntry)
				}
			}
			errMsg := a.tr("当前工作区已有运行中的对话，请等待其完成或切换为独立 Worktree", "Another writable chat is currently running in this workspace; wait for it to finish or switch to Isolated Worktree.")
			runSeq := a.plugins.wfRun.seq + 1
			a.plugins.wfRun = pluginWorkflowRunState{
				seq:          runSeq,
				Active:       true,
				PluginID:     m.PluginID,
				IssueKey:     m.Spec.IssueKey,
				PostActionID: m.Spec.PostActionID,
				Stage:        workflow.StageFailed,
				Message:      errMsg,
				Done:         true,
				Err:          errMsg,
			}
			m.Open = false
			a.statusMsg = errMsg
			a.notifyToast(a.tr("对话正在运行中", "Chat Currently Running"), errMsg, "warning")
			return
		}
	}

	if a.plugins.wfRun.cancel != nil {
		a.plugins.wfRun.cancel()
	}

	var atts []ai.ContextAttachment
	for i, wa := range m.Spec.Attachments {
		if i < len(m.SelectedAtt) && !m.SelectedAtt[i] {
			continue
		}
		atts = append(atts, ai.ContextAttachment{
			Kind:    wa.Kind,
			Label:   wa.Label,
			Content: wa.Content,
		})
	}
	if m.AttachCurrentFile {
		if tab := a.currentTab(); tab != nil && tab.doc != nil {
			atts = append(atts, ai.ContextAttachment{
				Kind:    "file",
				Label:   tab.doc.RelPath,
				Path:    tab.doc.AbsPath,
				Content: tab.doc.Buffer.String(),
			})
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	workflowCtx, workflowCancel := context.WithCancel(ctx)
	var liveHandle *liveRunHandle
	if liveLockDir != "" && liveLockTargetID != "" && hub != nil {
		liveHandle = reserveLiveRunHandle(liveLockDir, liveLockTargetID, liveLockRunID, winID, aiMgr, "", workflowCancel)
		if pluginPhysID.captured {
			liveHandle.setPhysicalDir(pluginPhysID)
		}
		liveHandle.beginLaunch(workflowCancel)
	}
	var ownedTurnStillStopping atomic.Bool
	var pluginPhysDrifted atomic.Bool
	var pluginTurnSessID atomic.Value // stores last sessionID actually run by this workflow
	runSeq := a.plugins.wfRun.seq + 1
	a.plugins.wfRun = pluginWorkflowRunState{
		seq:          runSeq,
		Active:       true,
		PluginID:     m.PluginID,
		IssueKey:     m.Spec.IssueKey,
		PostActionID: m.Spec.PostActionID,
		Stage:        workflow.StagePreparingGit,
		Message:      a.tr("正在启动任务流水线...", "Starting task workflow..."),
		cancel:       cancel,
	}
	m.Open = false

	workflowTitle := strings.TrimSpace(m.Spec.Title)
	if workflowTitle == "" {
		workflowTitle = strings.TrimSpace(m.Spec.IssueKey)
	}
	pinnedBackend, pinnedKind, pinnedModel := a.defaultAIBackendAndModel()
	defaultApproval := a.defaultAIApproval()
	if defaultApproval == "" || defaultApproval == ai.ApprovalReadOnly {
		defaultApproval = ai.ApprovalReview
	}
	pinnedApproval := defaultApproval
	if cur := a.currentAISessionSnapshot(); cur != nil {
		if strings.TrimSpace(cur.BackendID) != "" {
			pinnedBackend = cur.BackendID
			pinnedKind = cur.BackendKind
		}
		if strings.TrimSpace(cur.Model) != "" {
			pinnedModel = cur.Model
		}
	}

	var pinnedSess *ai.Session
	if workflowMode != workflow.ModeWorktree {
		compatible := false
		if preLockActiveSess != nil && preLockHasSnap {
			ps := preLockSnap
			boundWD := pluginRawFSPath(ps.BoundWorkdir)
			boundRepo := pluginRawFSPath(ps.BoundRepoRoot)
			wsRoot := pluginRawFSPath(ps.WorkspaceRoot)
			scopeRootRaw := pluginRawFSPath(ps.ScopeRoot)
			scopeOK := scopeRootRaw == "" || ps.FollowActiveFile ||
				(filepath.IsAbs(scopeRootRaw) && pluginSameDir(scopeRootRaw, targetRoot)) ||
				(eng != nil && scopeRootRaw == scopeRootAliasForDir(eng, targetRoot))
			hasWTBinding := ps.BoundIsWorktree ||
				strings.TrimSpace(ps.BoundWorktreeInstanceID) != "" ||
				pluginRawFSPath(ps.BoundWorktreeGitDir) != "" ||
				strings.TrimSpace(ps.BoundWorktreeBranch) != ""
			targetOK := a.isPluginLiveTargetEligible(hub, ps, targetRoot)
			compatible = !preLockGuard.blocked &&
				!hasWTBinding &&
				!ps.ForceReadOnly &&
				ps.Mode != ai.ModeAsk && ps.Mode != ai.ModePlan && ps.Approval != ai.ApprovalReadOnly &&
				(boundWD == "" || pluginSameDir(boundWD, targetRoot)) &&
				(boundRepo == "" || pluginSameDir(boundRepo, targetRoot)) &&
				wsRoot != "" && pluginSameDir(wsRoot, targetRoot) &&
				scopeOK &&
				targetOK
			if compatible {
				if strings.TrimSpace(ps.BackendID) != "" {
					pinnedBackend = ps.BackendID
					pinnedKind = ps.BackendKind
				}
				if ps.Approval != "" && ps.Approval != ai.ApprovalReadOnly {
					pinnedApproval = ps.Approval
				}
			}
		}
		if compatible {
			pinnedSess = preLockActiveSess
		} else if aiMgr != nil && targetRoot != "" {
			// Fresh independent workflow session bound strictly to targetRoot,
			// never inheriting messages, history, task bindings, or approvals
			// from a task-bound, frozen, or incompatible chat.
			wfSess := ai.NewDraftSession(targetRoot, pinnedBackend, pinnedKind, pinnedModel, ai.ModeAgent, defaultApproval)
			if workflowTitle != "" {
				wfSess.Title = workflowTitle
			} else {
				wfSess.Title = filepath.Base(targetRoot)
			}
			wfSess.BoundWorkdir = targetRoot
			wfSess.BoundRepoRoot = targetRoot
			if eng != nil && !pluginSameDir(targetRoot, eng.RootDir()) {
				wfSess.ScopeRoot = scopeRootAliasForDir(eng, targetRoot)
			}
			aiMgr.PutSession(wfSess)
			pinnedSess = wfSess
		}
	}
	if strings.TrimSpace(pinnedBackend) == "" {
		pinnedBackend = a.cfg.AI.EffectiveBackend()
	}
	var pinnedSessEpoch uint64
	if pinnedSess != nil && aiMgr != nil {
		pinnedSessEpoch = aiMgr.SessionEpoch(pinnedSess.ID)
	}
	var worktreeSess *ai.Session
	var worktreeSessEpoch uint64
	var (
		execPinMu     sync.RWMutex
		activeExecPin workflow.DirIdentityPin
		activeWTPin   ai.WorktreeDirPin
	)

	markRunPhysDrifted := func(reason string) {
		pluginPhysDrifted.Store(true)
		if liveHandle != nil {
			liveHandle.markPhysicalDrifted(reason)
		}
	}

	verifyRunDirIdentityNow := func() error {
		if pluginPhysDrifted.Load() {
			if liveHandle != nil {
				if r := liveHandle.driftReasonText(); r != "" {
					return fmt.Errorf("%w: %s", workflow.ErrWorkdirIdentityDrifted, r)
				}
			}
			return workflow.ErrWorkdirIdentityDrifted
		}
		if liveHandle != nil && liveHandle.isPhysicalDrifted() {
			pluginPhysDrifted.Store(true)
			if r := liveHandle.driftReasonText(); r != "" {
				return fmt.Errorf("%w: %s", workflow.ErrWorkdirIdentityDrifted, r)
			}
			return workflow.ErrWorkdirIdentityDrifted
		}
		if pluginPhysID.captured {
			if err := pluginPhysID.verify(); err != nil {
				markRunPhysDrifted(err.Error())
				return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, err)
			}
		}
		if initialPhysicalPin.Active() {
			if err := initialPhysicalPin.Verify(); err != nil {
				markRunPhysDrifted(err.Error())
				return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, err)
			}
		}
		execPinMu.RLock()
		curExecPin := activeExecPin
		curWTPin := activeWTPin
		execPinMu.RUnlock()
		if curExecPin.Active() {
			if err := curExecPin.Verify(); err != nil {
				markRunPhysDrifted(err.Error())
				return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, err)
			}
		} else if initialWorkflowPin.Active() {
			if err := initialWorkflowPin.Verify(); err != nil {
				markRunPhysDrifted(err.Error())
				return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, err)
			}
		}
		if curWTPin.Active() {
			if err := curWTPin.Verify(); err != nil {
				markRunPhysDrifted(err.Error())
				return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, err)
			}
		}
		return nil
	}

	var initialPinPtr *workflow.DirIdentityPin
	if initialWorkflowPin.Active() {
		pinCopy := initialWorkflowPin
		initialPinPtr = &pinCopy
	}

	spec := workflow.RunSpec{
		Title:         m.Spec.Title,
		IssueKey:      m.Spec.IssueKey,
		Prompt:        m.Spec.Prompt,
		Attachments:   atts,
		InitialDirPin: initialPinPtr,
		Git: workflow.GitPrepOptions{
			Mode:        m.Mode,
			BranchName:  strings.TrimSpace(m.BranchName),
			DirtyPolicy: m.DirtyPolicy,
			Root:        targetRoot,
		},
		RunVet:       m.RunVet,
		RunTests:     m.RunTests,
		Race:         m.Race,
		TestPackage:  strings.TrimSpace(m.TestPackage),
		MaxFixRounds: m.MaxFixRounds,
		ChangedFiles: func(workdir string) []string {
			statusDir := pluginRawFSPath(workdir)
			if statusDir == "" && targetRoot != "" && (eng == nil || !pluginSameDir(targetRoot, eng.RootDir())) {
				statusDir = targetRoot
			}
			if statusDir != "" {
				st := git.NewRepo(statusDir).Status(context.Background())
				var files []string
				for _, f := range st.Staged {
					files = append(files, f.RelPath)
				}
				for _, f := range st.Unstaged {
					files = append(files, f.RelPath)
				}
				return files
			}
			if eng == nil {
				return nil
			}
			return eng.AgentEditedFiles()
		},
		RunAITurn: func(tctx context.Context, prompt string, turnAtts []ai.ContextAttachment, workdir string) error {
			if a.winClosed.Load() || aiMgr == nil || aiMgr.IsClosed() || a.ai.mgrAtomic.Load() != aiMgr {
				return errors.New("当前窗口或 AI 管理器已关闭，工作流已中止")
			}
			// Capture immutable ExecDirPin (including Git worktree/branch identity)
			// once for ALL workflow modes (Worktree, fallback-Worktree, and NewBranch)
			// so verifyRunDirIdentityNow() enforces branch/worktree identity across
			// turns, OnProgress, postUI, and final result publication.
			if ctxExecPin, hasCtxExecPin := workflow.ExecDirPinFromContext(tctx); hasCtxExecPin && ctxExecPin.Active() {
				execPinMu.Lock()
				if !activeExecPin.Active() {
					activeExecPin = ctxExecPin
				}
				execPinMu.Unlock()
			}
			if driftErr := verifyRunDirIdentityNow(); driftErr != nil {
				return driftErr
			}
			rawWD := pluginRawFSPath(workdir)
			if hub != nil {
				if targetRoot != "" && hub.EffectiveReviewAccess(targetRoot, winID) != ai.AccessManage {
					return errors.New("该仓库当前由其他窗口接管，仅可只读查看，禁止在当前窗口执行写入工作流")
				}
				if rawWD != "" && !pluginSameDir(rawWD, targetRoot) && hub.EffectiveReviewAccess(rawWD, winID) != ai.AccessManage {
					return errors.New("该工作树当前由其他窗口接管，仅可只读查看，禁止在当前窗口执行写入工作流")
				}
			}
			if workflowMode != workflow.ModeWorktree && liveLockDir != "" && liveLockTargetID != "" && hub != nil {
				if !hub.Scheduler().IsActiveHolder(liveLockDir, liveLockTargetID, liveLockRunID) {
					return errors.New("当前工作区独占写锁已失效，工作流已中止")
				}
			}
			if workflowMode == workflow.ModeWorktree || rawWD != "" {
				if rawWD == "" {
					return fmt.Errorf("独立工作树路径为空，无法在隔离目录执行任务")
				}
				execPin, hasExecPin := workflow.ExecDirPinFromContext(tctx)
				gitPrep, hasGitPrep := workflow.GitPrepResultFromContext(tctx)

				// Record immutable ExecDirPin once (never re-baselining onto a
				// replacement directory on retry turns).
				execPinMu.Lock()
				if !activeExecPin.Active() && hasExecPin {
					activeExecPin = execPin
				}
				pinnedExec := activeExecPin
				pinnedWT := activeWTPin
				execPinMu.Unlock()

				if hasExecPin {
					if err := execPin.Verify(); err != nil {
						markRunPhysDrifted(err.Error())
						return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, err)
					}
				}
				if driftErr := verifyRunDirIdentityNow(); driftErr != nil {
					return driftErr
				}
				if pinnedExec.Active() {
					pinInfo := pinnedExec.StartCanonInfo()
					if pinInfo == nil {
						pinInfo = pinnedExec.StartRawInfo()
					}
					if rawInfo, statErr := os.Stat(rawWD); statErr != nil || !rawInfo.IsDir() || (pinInfo != nil && !os.SameFile(pinInfo, rawInfo)) {
						errMsg := fmt.Sprintf("worktree path %q does not match pinned execution directory", rawWD)
						markRunPhysDrifted(errMsg)
						return fmt.Errorf("%w: %s", workflow.ErrWorkdirIdentityDrifted, errMsg)
					}
				}

				if !pinnedWT.Active() {
					var builtWT ai.WorktreeDirPin
					if pinnedExec.Active() {
						pinInfo := pinnedExec.StartCanonInfo()
						if pinInfo == nil {
							pinInfo = pinnedExec.StartRawInfo()
						}
						pinRaw := pinnedExec.RawDir()
						if pinRaw == "" {
							pinRaw = rawWD
						}
						pinCanon := pinnedExec.CanonPath()
						pinBranch := ""
						if hasGitPrep {
							pinBranch = strings.TrimSpace(gitPrep.Branch)
						}
						if pinBranch == "" && pinnedExec.HasGitIdentityPin() {
							pinBranch = strings.TrimSpace(pinnedExec.ExpectedBranch())
						}
						builtWT = ai.WorktreeDirPin{
							RawDir:    pinRaw,
							CanonDir:  pinCanon,
							DirInfo:   pinInfo,
							RepoRoot:  rawTargetRoot,
							Branch:    pinBranch,
							HasBranch: pinBranch != "",
						}
						if err := builtWT.Verify(); err != nil {
							markRunPhysDrifted(err.Error())
							return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, err)
						}
						if gitDir, instID, branch, wtErr := ai.VerifyWorktreeInstance(pinRaw, rawTargetRoot, "", "", pinBranch); wtErr == nil {
							builtWT.GitDir = gitDir
							if strings.TrimSpace(instID) != "" {
								builtWT.InstanceID = strings.TrimSpace(instID)
							}
							if !builtWT.HasBranch && strings.TrimSpace(branch) != "" {
								builtWT.Branch = strings.TrimSpace(branch)
								builtWT.HasBranch = true
							}
							if err := pinnedExec.Verify(); err != nil {
								markRunPhysDrifted(err.Error())
								return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, err)
							}
							if err := builtWT.Verify(); err != nil {
								markRunPhysDrifted(err.Error())
								return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, err)
							}
						}
					} else {
						captured, capErr := ai.CaptureWorktreeDirPin(rawWD, rawTargetRoot)
						if capErr != nil {
							markRunPhysDrifted(capErr.Error())
							return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, capErr)
						}
						if hasGitPrep && strings.TrimSpace(gitPrep.Branch) != "" && !captured.HasBranch {
							captured.Branch = strings.TrimSpace(gitPrep.Branch)
							captured.HasBranch = true
						}
						builtWT = captured
					}
					execPinMu.Lock()
					if !activeWTPin.Active() {
						activeWTPin = builtWT
					}
					pinnedWT = activeWTPin
					execPinMu.Unlock()
				}

				if err := pinnedWT.Verify(); err != nil {
					markRunPhysDrifted(err.Error())
					return fmt.Errorf("%w: %v", workflow.ErrWorkdirIdentityDrifted, err)
				}
				tctx = ai.WithWorktreeDirPin(tctx, pinnedWT)

				if worktreeSess == nil {
					cleanDir := pluginSafeCleanDir(rawWD)
					ws := ai.NewDraftSession(cleanDir, pinnedBackend, pinnedKind, pinnedModel, ai.ModeAgent, pinnedApproval)
					if workflowTitle != "" {
						ws.Title = workflowTitle
					} else {
						ws.Title = filepath.Base(cleanDir)
					}
					ws.BoundWorkdir = cleanDir
					if targetRoot != "" && !pluginSameDir(cleanDir, targetRoot) {
						ws.BoundRepoRoot = targetRoot
					} else if eng != nil && !pluginSameDir(cleanDir, eng.RootDir()) {
						ws.BoundRepoRoot = pluginSafeCleanDir(eng.RootDir())
					}
					ws.ScopeRoot = cleanDir
					aiMgr.PutSession(ws)
					worktreeSess = ws
					worktreeSessEpoch = aiMgr.SessionEpoch(ws.ID)
				} else if worktreeSessEpoch != 0 && aiMgr.SessionEpoch(worktreeSess.ID) != worktreeSessEpoch {
					return ai.WrapPreBackendRejection(ai.ErrSessionReplaced)
				}

				// Bind per-turn physical directory identity from the immutable
				// execPin/wtPin (NEVER re-statting a potentially swapped dir!)
				// so pre-turn admission, beforeToolWrite, and post-approval
				// checks fail closed on any physical directory replacement.
				wtInfo := pinnedExec.StartCanonInfo()
				if wtInfo == nil {
					wtInfo = pinnedExec.StartRawInfo()
				}
				if wtInfo == nil {
					wtInfo = pinnedWT.DirInfo
				}
				wtRaw := pinnedExec.RawDir()
				if wtRaw == "" {
					wtRaw = pinnedWT.RawDir
				}
				wtCanon := pinnedExec.CanonPath()
				if wtCanon == "" {
					wtCanon = pinnedWT.CanonDir
				}
				repoInfo := initialWorkflowPin.StartCanonInfo()
				if repoInfo == nil {
					repoInfo = initialWorkflowPin.StartRawInfo()
				}
				wtPhysID := livePhysicalDirIdentity{
					captured:      wtInfo != nil && wtCanon != "",
					rawWorkdir:    wtRaw,
					canonWorkdir:  wtCanon,
					workdirInfo:   wtInfo,
					rawRepoRoot:   initialWorkflowPin.RawDir(),
					canonRepoRoot: initialWorkflowPin.CanonPath(),
					repoRootInfo:  repoInfo,
					extraVerify: func() error {
						if pinnedExec.Active() {
							if err := pinnedExec.Verify(); err != nil {
								return err
							}
						}
						if pinnedWT.Active() {
							if err := pinnedWT.Verify(); err != nil {
								return err
							}
						}
						return nil
					},
				}
				var unbindWT func()
				wtSessID := worktreeSess.ID
				if wtPhysID.captured && wtSessID != "" {
					unbindWT = a.bindTurnPhysicalDirIdentity(aiMgr, wtSessID, wtPhysID, func(reason string) {
						markRunPhysDrifted(reason)
						workflowCancel()
						if aiMgr != nil && wtSessID != "" {
							aiMgr.Cancel(wtSessID)
						}
					})
				}
				if unbindWT != nil {
					defer unbindWT()
				}
				if driftErr := verifyRunDirIdentityNow(); driftErr != nil {
					return driftErr
				}
				if worktreeSessEpoch != 0 && aiMgr.SessionEpoch(worktreeSess.ID) != worktreeSessEpoch {
					return ai.WrapPreBackendRejection(ai.ErrSessionReplaced)
				}
				err := a.runBlockingAIWorkflowTurn(tctx, aiMgr, worktreeSess, pinnedBackend, prompt, turnAtts, rawWD)
				if wtSessID != "" {
					pluginTurnSessID.Store(wtSessID)
				}
				if errors.Is(err, ai.ErrTurnStillStopping) {
					ownedTurnStillStopping.Store(true)
				}
				if wtSessID != "" && !errors.Is(err, ai.ErrSessionBusy) && !ai.IsPreBackendRejection(err) {
					<-aiMgr.SessionExitChan(wtSessID)
				}
				if driftErr := verifyRunDirIdentityNow(); driftErr != nil {
					return driftErr
				}
				return err
			}
			if workflowMode != workflow.ModeWorktree && rawWD == "" && pinnedSess != nil {
				if pinnedSessEpoch != 0 && aiMgr.SessionEpoch(pinnedSess.ID) != pinnedSessEpoch {
					return ai.WrapPreBackendRejection(ai.ErrSessionReplaced)
				}
				ps, ok := aiMgr.SessionSnapshot(pinnedSess.ID)
				if !ok {
					return errors.New("工作流对话已失效，工作流已中止")
				}
				if !a.isPluginLiveTargetEligible(hub, ps, targetRoot) {
					return errors.New("关联任务目标已失效、已合入或已清理，工作流已中止")
				}
				if tid := strings.TrimSpace(ps.TargetID); tid != "" && hub != nil {
					linkedSpec := hub.Target(tid)
					if linkedSpec == nil {
						return errors.New("关联任务目标已被移除，工作流已中止")
					}
					if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, linkedSpec, ps.ID, targetRoot, true); !ok {
						return fmt.Errorf("关联任务目标当前不可执行（%s），工作流已中止", reason)
					}
				}
			}
			var unbindPhys func()
			runSessID := ""
			if pinnedSess != nil {
				runSessID = pinnedSess.ID
				if workflowMode != workflow.ModeWorktree {
					execPinMu.RLock()
					liveExecPin := activeExecPin
					execPinMu.RUnlock()
					liveTurnPhysID := pluginPhysID
					if liveExecPin.Active() {
						ep := liveExecPin
						if !liveTurnPhysID.captured {
							pinInfo := ep.StartCanonInfo()
							if pinInfo == nil {
								pinInfo = ep.StartRawInfo()
							}
							liveTurnPhysID = livePhysicalDirIdentity{
								captured:     pinInfo != nil && ep.CanonPath() != "",
								rawWorkdir:   ep.RawDir(),
								canonWorkdir: ep.CanonPath(),
								workdirInfo:  pinInfo,
							}
						}
						liveTurnPhysID.extraVerify = ep.Verify
					}
					if liveTurnPhysID.captured {
						unbindPhys = a.bindTurnPhysicalDirIdentity(aiMgr, runSessID, liveTurnPhysID, func(reason string) {
							markRunPhysDrifted(reason)
							workflowCancel()
							if aiMgr != nil && runSessID != "" {
								aiMgr.Cancel(runSessID)
							}
						})
					}
				}
			}
			if unbindPhys != nil {
				defer func() {
					unbindPhys()
				}()
			}
			if driftErr := verifyRunDirIdentityNow(); driftErr != nil {
				return driftErr
			}
			if pinnedSess != nil && pinnedSessEpoch != 0 && aiMgr.SessionEpoch(pinnedSess.ID) != pinnedSessEpoch {
				return ai.WrapPreBackendRejection(ai.ErrSessionReplaced)
			}
			err := a.runBlockingAIWorkflowTurn(tctx, aiMgr, pinnedSess, pinnedBackend, prompt, turnAtts, "")
			if runSessID != "" {
				pluginTurnSessID.Store(runSessID)
			}
			if errors.Is(err, ai.ErrTurnStillStopping) {
				ownedTurnStillStopping.Store(true)
			}
			if runSessID != "" && !errors.Is(err, ai.ErrSessionBusy) && !ai.IsPreBackendRejection(err) {
				<-aiMgr.SessionExitChan(runSessID)
			}
			if driftErr := verifyRunDirIdentityNow(); driftErr != nil {
				return driftErr
			}
			return err
		},
		OnProgress: func(ev workflow.ProgressEvent) {
			if ev.ExecDirPin != nil && ev.ExecDirPin.Active() {
				execPinMu.Lock()
				if !activeExecPin.Active() {
					activeExecPin = *ev.ExecDirPin
				}
				execPinMu.Unlock()
			}
			// Capture cancellation synchronously BEFORE posting to the UI queue
			// because the workflow goroutine calls `defer workflowCancel()` right
			// after workflow.Run returns (potentially before postUI callbacks drain).
			preCanceled := ev.Stage == workflow.StageCanceled ||
				errors.Is(ev.Err, context.Canceled) ||
				errors.Is(ev.Err, context.DeadlineExceeded) ||
				workflowCtx.Err() != nil
			preCancelErr := ev.Err
			if preCancelErr == nil && preCanceled {
				preCancelErr = workflowCtx.Err()
			}
			preDrifted := (ev.CheckResult != nil && ev.CheckResult.DirIdentityDrifted) ||
				errors.Is(ev.Err, workflow.ErrWorkdirIdentityDrifted) ||
				verifyRunDirIdentityNow() != nil
			if preDrifted {
				pluginPhysDrifted.Store(true)
			}
			a.postUI(func() {
				if a.eng != eng || a.plugins.wfRun.seq != runSeq {
					return
				}
				driftErr := verifyRunDirIdentityNow()
				driftedNow := preDrifted ||
					driftErr != nil ||
					pluginPhysDrifted.Load() ||
					(ev.CheckResult != nil && ev.CheckResult.DirIdentityDrifted) ||
					errors.Is(ev.Err, workflow.ErrWorkdirIdentityDrifted)
				if driftedNow {
					pluginPhysDrifted.Store(true)
					if driftErr == nil {
						if errors.Is(ev.Err, workflow.ErrWorkdirIdentityDrifted) {
							driftErr = ev.Err
						} else if ev.CheckResult != nil && strings.TrimSpace(ev.CheckResult.DirIdentityErr) != "" {
							driftErr = fmt.Errorf("%w: %s", workflow.ErrWorkdirIdentityDrifted, ev.CheckResult.DirIdentityErr)
						} else {
							driftErr = workflow.ErrWorkdirIdentityDrifted
						}
					}
					if a.eng != nil {
						a.eng.InvalidateLastTestReport()
					}
					a.plugins.wfRun.Stage = workflow.StageFailed
					a.plugins.wfRun.Message = driftErr.Error()
					a.plugins.wfRun.Err = driftErr.Error()
					if ev.CheckResult != nil {
						a.plugins.wfRun.HasCheck = true
					}
					a.plugins.wfRun.CheckOK = false
					return
				}
				stage := ev.Stage
				if preCanceled || stage == workflow.StageCanceled {
					a.plugins.wfRun.Stage = workflow.StageCanceled
					a.plugins.wfRun.Message = ev.Message
					if strings.TrimSpace(a.plugins.wfRun.Message) == "" {
						a.plugins.wfRun.Message = "任务已取消"
					}
					if preCancelErr != nil {
						a.plugins.wfRun.Err = preCancelErr.Error()
					} else {
						a.plugins.wfRun.Err = context.Canceled.Error()
					}
					a.plugins.wfRun.CheckOK = false
					return
				}
				a.plugins.wfRun.Stage = stage
				a.plugins.wfRun.Message = ev.Message
				if ev.Branch != "" {
					a.plugins.wfRun.Branch = ev.Branch
				}
				if ev.WorktreePath != "" {
					a.plugins.wfRun.WorktreePath = ev.WorktreePath
				}
				if ev.CheckResult != nil {
					a.plugins.wfRun.HasCheck = true
					a.plugins.wfRun.CheckOK = ev.CheckResult.OK && !ev.CheckResult.DirIdentityDrifted
					if ev.CheckResult.TestReport != nil && a.eng != nil {
						stored := false
						execPinMu.RLock()
						ep := activeExecPin
						wp := activeWTPin
						execPinMu.RUnlock()
						if !ep.Active() && ev.ExecDirPin != nil && ev.ExecDirPin.Active() {
							ep = *ev.ExecDirPin
						}
						// Prefer the actual execution directory + shared GitExecutionIdentity
						// (preserving detached HEAD OID freeze) over initialWorkflowPin so
						// worktree replacement, post-publish branch switches, or detached
						// commit switches immediately invalidate Engine.LastTestReport().
						if ep.Active() {
							if ep.HasGitIdentityPin() || !wp.Active() {
								stored = a.eng.SetLastTestReportWithExecutionIdentity(
									ev.CheckResult.TestReport,
									ep.ExecutionIdentity(),
								)
							} else {
								wtInst := strings.TrimSpace(wp.InstanceID)
								gitDir := wp.GitDir
								expBranch := ""
								if wp.HasBranch {
									expBranch = strings.TrimSpace(wp.Branch)
								}
								stored = a.eng.SetLastTestReportWithGitPin(
									ev.CheckResult.TestReport,
									ep.RawDir(),
									ep.CanonPath(),
									ep.StartRawInfo(),
									ep.StartCanonInfo(),
									gitDir,
									expBranch,
									false,
									wtInst,
								)
							}
						} else if initialWorkflowPin.Active() {
							stored = a.eng.SetLastTestReportWithExecutionIdentity(
								ev.CheckResult.TestReport,
								initialWorkflowPin.ForExecution().ExecutionIdentity(),
							)
						} else {
							a.eng.SetLastTestReport(ev.CheckResult.TestReport)
							stored = true
						}
						if !stored || verifyRunDirIdentityNow() != nil {
							pluginPhysDrifted.Store(true)
							a.eng.InvalidateLastTestReport()
							a.plugins.wfRun.Stage = workflow.StageFailed
							a.plugins.wfRun.CheckOK = false
							a.plugins.wfRun.Err = workflow.ErrWorkdirIdentityDrifted.Error()
							a.plugins.wfRun.Message = workflow.ErrWorkdirIdentityDrifted.Error()
							return
						}
						a.showBottom = true
						a.bottomTab = bottomTests
					}
				}
				if stage == workflow.StagePreparingGit || stage == workflow.StageReviewReady {
					a.refreshGit()
				}
			})
		},
	}

	go func() {
		if liveLockDir != "" && liveLockTargetID != "" && hub != nil {
			defer func() {
				if aiMgr != nil {
					if sid, ok := pluginTurnSessID.Load().(string); ok && sid != "" {
						<-aiMgr.SessionExitChan(sid)
					} else if pinnedSess != nil {
						<-aiMgr.SessionExitChan(pinnedSess.ID)
					}
				}
				if liveHandle != nil {
					liveHandle.finish()
				} else {
					unregisterLiveSlotMgr(liveLockTargetID, liveLockRunID)
				}
				if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(liveLockDir, liveLockTargetID, liveLockRunID); ok && nextEntry != nil {
					dispatchWokenLiveWriteEntry(hub, a, liveLockDir, nextEntry)
				}
			}()
		}
		defer workflowCancel()
		res := workflow.Run(workflowCtx, eng, spec)
		if res.ExecDirPin != nil && res.ExecDirPin.Active() {
			execPinMu.Lock()
			if !activeExecPin.Active() {
				activeExecPin = *res.ExecDirPin
			}
			execPinMu.Unlock()
		}
		if driftErr := verifyRunDirIdentityNow(); driftErr != nil || res.Check.DirIdentityDrifted || errors.Is(res.Err, workflow.ErrWorkdirIdentityDrifted) {
			pluginPhysDrifted.Store(true)
			if res.Err == nil {
				if driftErr != nil {
					res.Err = driftErr
				} else if strings.TrimSpace(res.Check.DirIdentityErr) != "" {
					res.Err = fmt.Errorf("%w: %s", workflow.ErrWorkdirIdentityDrifted, res.Check.DirIdentityErr)
				} else {
					res.Err = workflow.ErrWorkdirIdentityDrifted
				}
			}
			res.Stage = workflow.StageFailed
			res.Check.OK = false
			res.Check.DirIdentityDrifted = true
			if strings.TrimSpace(res.Summary) == "" {
				res.Summary = res.Err.Error()
			}
		}
		a.postUI(func() {
			if a.eng != eng || a.plugins.wfRun.seq != runSeq {
				return
			}
			driftErr := verifyRunDirIdentityNow()
			drifted := driftErr != nil ||
				pluginPhysDrifted.Load() ||
				res.Check.DirIdentityDrifted ||
				errors.Is(res.Err, workflow.ErrWorkdirIdentityDrifted)
			if drifted {
				pluginPhysDrifted.Store(true)
				if driftErr == nil {
					if errors.Is(res.Err, workflow.ErrWorkdirIdentityDrifted) {
						driftErr = res.Err
					} else if strings.TrimSpace(res.Check.DirIdentityErr) != "" {
						driftErr = fmt.Errorf("%w: %s", workflow.ErrWorkdirIdentityDrifted, res.Check.DirIdentityErr)
					} else {
						driftErr = workflow.ErrWorkdirIdentityDrifted
					}
				}
				if a.eng != nil {
					a.eng.InvalidateLastTestReport()
				}
				a.plugins.wfRun.Stage = workflow.StageFailed
				a.plugins.wfRun.CheckOK = false
				a.plugins.wfRun.Done = true
				a.plugins.wfRun.Err = driftErr.Error()
				a.plugins.wfRun.Message = driftErr.Error()
				a.notifyToast(a.tr("任务执行失败", "Workflow Failed"), driftErr.Error(), "error")
				return
			}
			a.plugins.wfRun.Stage = res.Stage
			a.plugins.wfRun.Message = res.Summary
			a.plugins.wfRun.Done = true
			if res.Stage == workflow.StageCanceled || errors.Is(res.Err, context.Canceled) || errors.Is(res.Err, context.DeadlineExceeded) {
				a.plugins.wfRun.Stage = workflow.StageCanceled
				a.plugins.wfRun.CheckOK = false
				if res.Err != nil {
					a.plugins.wfRun.Err = res.Err.Error()
				} else {
					a.plugins.wfRun.Err = context.Canceled.Error()
				}
				a.notifyToast(a.tr("任务已取消", "Workflow Canceled"), res.Summary, "info")
			} else if res.Err != nil {
				a.plugins.wfRun.Err = res.Err.Error()
				a.notifyToast(a.tr("任务执行失败", "Workflow Failed"), res.Err.Error(), "error")
			} else if a.plugins.wfRun.HasCheck && !a.plugins.wfRun.CheckOK {
				a.plugins.wfRun.Err = ""
				a.notifyToast(a.tr("测试校验未通过", "Checks Failed"), res.Summary, "warning")
			} else {
				a.plugins.wfRun.Err = ""
				a.notifyToast(a.tr("任务流水线完成", "Workflow Ready for Review"), res.Summary, "ok")
			}
			a.refreshGit()
		})
	}()
}

// runBlockingAIWorkflowTurn runs one AI turn deterministically through ai.Manager,
// isolating worktree runs into a dedicated worktree session via SendPromptInWorktreeWait
// so the user's current chat session is never hijacked and writes stay inside workdir.
func (a *App) runBlockingAIWorkflowTurn(ctx context.Context, aiMgr *ai.Manager, sess *ai.Session, backendID, prompt string, atts []ai.ContextAttachment, workdir string) error {
	if aiMgr == nil {
		return fmt.Errorf("AI 侧栏未初始化，无法执行任务")
	}
	rawWD := pluginRawFSPath(workdir)
	if rawWD != "" {
		cleanWD := pluginSafeCleanDir(rawWD)
		if sess == nil || !pluginSameDir(sess.WorkspaceRoot, cleanWD) {
			kind := ai.BackendClaudeCLI
			if b := aiMgr.Backend(backendID); b != nil {
				kind = b.Kind()
			}
			wtSess := ai.NewDraftSession(cleanWD, backendID, kind, a.defaultModelForBackend(backendID), ai.ModeAgent, a.defaultAIApproval())
			wtSess.Title = filepath.Base(cleanWD)
			wtSess.BoundWorkdir = cleanWD
			if curEng := a.activeEngine(); curEng != nil && !pluginSameDir(cleanWD, curEng.RootDir()) {
				wtSess.BoundRepoRoot = pluginSafeCleanDir(curEng.RootDir())
			}
			wtSess.ScopeRoot = cleanWD
			aiMgr.PutSession(wtSess)
			sess = wtSess
		}
		prompt = fmt.Sprintf("[独立工作树目录: %s — 请直接在该工作树目录下完成所有文件修改与检查]\n\n%s", cleanWD, prompt)
		a.postUI(func() {
			if a.ai.mgr != aiMgr {
				return
			}
			a.ai.sessionsDirty.Store(true)
		})
		return aiMgr.SendPromptInWorktreeWait(ctx, sess, backendID, prompt, atts, rawWD)
	}
	if sess == nil {
		return fmt.Errorf("AI 侧栏未初始化，无法执行任务")
	}
	a.postUI(func() {
		if a.ai.mgr != aiMgr {
			return
		}
		a.ai.show = true
		a.selectAIConversation(sess.ID)
		a.ai.popover = ""
	})
	return aiMgr.SendPromptWait(ctx, sess, backendID, prompt, atts)
}

func mapPluginIcon(name string) theme.IconSpec {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "book":
		return theme.IconBook
	case "star":
		return theme.IconStar
	case "pin":
		return theme.IconPin
	case "history":
		return theme.IconHistory
	case "bug":
		return theme.IconDebug
	case "database", "db":
		return theme.IconDatabase
	case "alert", "warning":
		return theme.IconAlert
	case "globe":
		return theme.IconGlobe
	case "code":
		return theme.IconCode
	case "doc", "docs", "page":
		return theme.IconFile
	case "calendar", "clock":
		return theme.IconClock
	case "issue", "checklist", "task":
		return theme.IconCheck
	case "folder", "space":
		return theme.IconFolder
	case "play", "run", "sparkles":
		return theme.IconAI
	case "chat":
		return theme.IconAI
	case "git", "branch":
		return theme.IconGit
	case "search":
		return theme.IconSearch
	case "refresh":
		return theme.IconRefresh
	default:
		return theme.IconCube
	}
}
