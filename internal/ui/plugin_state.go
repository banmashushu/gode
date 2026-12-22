package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/ai"
	"gode/internal/buildinfo"
	"gode/internal/config"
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
	locale     string
	roots      []string
	disabled   map[string]bool
	configs    map[string]map[string]string
	secretRefs map[string]map[string]string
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
	a.plugins.cfgMu.Lock()
	oldRoots := a.plugins.cfgSnap.roots
	a.plugins.cfgSnap = pluginConfigSnapshot{
		locale:     a.cfg.Locale,
		roots:      roots,
		disabled:   disabled,
		configs:    configs,
		secretRefs: secretRefs,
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
		} else {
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
			if _, ok := a.cfg.Plugins.Configs[pluginID][k]; ok {
				delete(a.cfg.Plugins.Configs[pluginID], k)
				dirty = true
			}
		} else {
			a.cfg.Plugins.Configs[pluginID][k] = v
			dirty = true
		}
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
			a.cfg.Plugins.SecretRefs[pluginID][k] = ref
			dirty = true
		}
	}
	for _, k := range st.DeleteSecrets {
		_ = secrets.Delete(secrets.ServicePlugins, secrets.PluginAccount(pluginID, k))
		if _, ok := a.cfg.Plugins.SecretRefs[pluginID][k]; ok {
			delete(a.cfg.Plugins.SecretRefs[pluginID], k)
			dirty = true
		}
	}
	if dirty {
		// Changes to a plugin's own state (e.g. recent documents) must
		// not reconfigure language servers or toolchains.
		a.syncPluginConfigSnapshot()
		if a.cfgPath != "" {
			if err := config.SavePreservingManagedMCP(a.cfgPath, a.cfg); err != nil {
				a.notifyToast(pluginID, err.Error(), "error")
			}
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

func (a *App) launchPluginWorkflow() {
	m := &a.plugins.wfModal
	if m.Spec == nil || m.contextLoad != nil || a.eng == nil {
		return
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
	a.plugins.wfRun = pluginWorkflowRunState{
		Active:       true,
		PluginID:     m.PluginID,
		IssueKey:     m.Spec.IssueKey,
		PostActionID: m.Spec.PostActionID,
		Stage:        workflow.StagePreparingGit,
		Message:      a.tr("正在启动任务流水线...", "Starting task workflow..."),
		cancel:       cancel,
	}
	m.Open = false

	eng := a.eng
	aiMgr := a.ai.mgr
	pinnedSess := a.ensureActiveAISession()
	pinnedBackend := a.cfg.AI.EffectiveBackend()
	if pinnedSess != nil && strings.TrimSpace(pinnedSess.BackendID) != "" {
		pinnedBackend = pinnedSess.BackendID
	}

	spec := workflow.RunSpec{
		Title:       m.Spec.Title,
		IssueKey:    m.Spec.IssueKey,
		Prompt:      m.Spec.Prompt,
		Attachments: atts,
		Git: workflow.GitPrepOptions{
			Mode:        m.Mode,
			BranchName:  strings.TrimSpace(m.BranchName),
			DirtyPolicy: m.DirtyPolicy,
			Root:        a.activeGitRootDir(),
		},
		RunVet:       m.RunVet,
		RunTests:     m.RunTests,
		Race:         m.Race,
		TestPackage:  strings.TrimSpace(m.TestPackage),
		MaxFixRounds: m.MaxFixRounds,
		ChangedFiles: func(workdir string) []string {
			if strings.TrimSpace(workdir) != "" {
				st := git.NewRepo(workdir).Status(context.Background())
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
			return a.runBlockingAIWorkflowTurn(tctx, aiMgr, pinnedSess, pinnedBackend, prompt, turnAtts, workdir)
		},
		OnProgress: func(ev workflow.ProgressEvent) {
			a.postUI(func() {
				a.plugins.wfRun.Stage = ev.Stage
				a.plugins.wfRun.Message = ev.Message
				if ev.Branch != "" {
					a.plugins.wfRun.Branch = ev.Branch
				}
				if ev.WorktreePath != "" {
					a.plugins.wfRun.WorktreePath = ev.WorktreePath
				}
				if ev.CheckResult != nil {
					a.plugins.wfRun.HasCheck = true
					a.plugins.wfRun.CheckOK = ev.CheckResult.OK
					if ev.CheckResult.TestReport != nil && a.eng != nil {
						a.eng.SetLastTestReport(ev.CheckResult.TestReport)
						a.showBottom = true
						a.bottomTab = bottomTests
					}
				}
				if ev.Stage == workflow.StagePreparingGit || ev.Stage == workflow.StageReviewReady {
					a.refreshGit()
				}
			})
		},
	}

	go func() {
		res := workflow.Run(ctx, eng, spec)
		a.postUI(func() {
			a.plugins.wfRun.Stage = res.Stage
			a.plugins.wfRun.Message = res.Summary
			a.plugins.wfRun.Done = true
			if res.Err != nil {
				a.plugins.wfRun.Err = res.Err.Error()
				a.notifyToast(a.tr("任务执行失败", "Workflow Failed"), res.Err.Error(), "error")
			} else if a.plugins.wfRun.HasCheck && !a.plugins.wfRun.CheckOK {
				a.notifyToast(a.tr("测试校验未通过", "Checks Failed"), res.Summary, "warning")
			} else {
				a.notifyToast(a.tr("任务流水线完成", "Workflow Ready for Review"), res.Summary, "ok")
			}
			a.refreshGit()
		})
	}()
}

// runBlockingAIWorkflowTurn runs one AI turn deterministically through ai.Manager.SendPromptWait
// pinned to a single session across retries, cleanly canceling the AI backend on ctx.Done().
func (a *App) runBlockingAIWorkflowTurn(ctx context.Context, aiMgr *ai.Manager, sess *ai.Session, backendID, prompt string, atts []ai.ContextAttachment, workdir string) error {
	if aiMgr == nil || sess == nil {
		return fmt.Errorf("AI 侧栏未初始化，无法执行任务")
	}
	if workdir != "" {
		prompt = fmt.Sprintf("[独立工作树目录: %s — 请直接在该工作树目录下完成所有文件修改与检查]\n\n%s", workdir, prompt)
	}
	a.postUI(func() {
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
