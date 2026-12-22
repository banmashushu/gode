package plugins

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"gode/pkg/godeplugin"
)

const (
	// RendererPreferencePlugin follows the order declared in gode-plugin.json.
	RendererPreferencePlugin = "plugin"
	// RendererPreferenceNative prefers a compatible native renderer over webview.
	RendererPreferenceNative = "native"
	// RendererPreferenceWebView prefers a compatible webview renderer over native.
	RendererPreferenceWebView = "webview"
)

// NormalizeRendererPreference canonicalizes user or config renderer preference
// strings to RendererPreferenceNative, RendererPreferenceWebView, or
// RendererPreferencePlugin.
func NormalizeRendererPreference(pref string) string {
	switch strings.ToLower(strings.TrimSpace(pref)) {
	case RendererPreferenceNative:
		return RendererPreferenceNative
	case RendererPreferenceWebView:
		return RendererPreferenceWebView
	default:
		return RendererPreferencePlugin
	}
}

// RendererPreferenceProvider is an optional interface that a ConfigProvider may
// implement to supply global and per-provider renderer preferences ("native",
// "webview", or ""/"plugin").
type RendererPreferenceProvider interface {
	RendererPreference(qualifiedProviderID string) string
}

// ProviderActivation describes a successful capability handshake. It carries
// no document authority: resource grants and surface/open belong to the
// document controller, not to the registration API.
type ProviderActivation struct {
	ExtensionRef
	Mode     string // read, edit or panel
	Renderer godeplugin.RendererSpec
	// Optional declarations that survived this handshake. No handlers are
	// mounted or events sent as part of activation.
	Menus         []godeplugin.MenuContribution
	Keybindings   []godeplugin.KeybindingContribution
	Subscriptions []godeplugin.SubscriptionContribution
}

// SetRendererPreference sets the Manager's fallback global renderer preference
// ("plugin", "native", or "webview") used when ConfigProvider does not
// implement RendererPreferenceProvider.
func (m *Manager) SetRendererPreference(pref string) {
	m.mu.Lock()
	m.rendererPref = NormalizeRendererPreference(pref)
	m.mu.Unlock()
}

// SetRendererOverride pins or clears (when kind is "" or "plugin") a per-provider
// renderer preference for qualifiedProviderID ("<pluginID>/<providerID>").
func (m *Manager) SetRendererOverride(qualifiedProviderID, kind string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pref := NormalizeRendererPreference(kind)
	if pref == RendererPreferencePlugin {
		delete(m.rendererOverrides, qualifiedProviderID)
		return
	}
	if m.rendererOverrides == nil {
		m.rendererOverrides = make(map[string]string)
	}
	m.rendererOverrides[qualifiedProviderID] = pref
}

func (m *Manager) rendererPreferenceFor(ref ExtensionRef) string {
	qid := ref.QualifiedID()
	if m.cfgProvider != nil {
		if rp, ok := m.cfgProvider.(RendererPreferenceProvider); ok {
			if pref := NormalizeRendererPreference(rp.RendererPreference(qid)); pref != RendererPreferencePlugin {
				return pref
			}
			// Fall through so explicit Manager-level overrides (used in tests)
			// still work if ConfigProvider returns default/"plugin".
		}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if pref, ok := m.rendererOverrides[qid]; ok {
		return NormalizeRendererPreference(pref)
	}
	return NormalizeRendererPreference(m.rendererPref)
}

// AvailableRenderers returns the compatible, authorized renderer kinds
// ("native", "webview") for ref in manifest declaration order. When the plugin
// process is running, it uses the provider's negotiated runtime capabilities;
// otherwise it checks against host capabilities.
func (m *Manager) AvailableRenderers(ref ExtensionRef, readOnly bool) []string {
	r := m.snapshot()
	p := r.plugins[ref.PluginID]
	if p == nil || p.generation != ref.Generation || !p.trusted || !m.current(p) {
		return nil
	}
	caps := m.hostCapabilities
	if runtimeCaps := p.instance.providerCapabilities(ref); len(runtimeCaps) > 0 {
		caps = runtimeCaps
	}
	_, compat, err := r.compatibleRenderers(ref, readOnly, caps)
	if err != nil {
		return nil
	}
	return rendererKinds(compat)
}

// ActivateProvider is the first operation that may start a provider process.
// Never use declarations supplied by the caller, even from a previous lookup.
func (m *Manager) ActivateProvider(ctx context.Context, ref ExtensionRef, readOnly bool) (ProviderActivation, error) {
	if err := ctx.Err(); err != nil {
		return ProviderActivation{}, err
	}
	r := m.snapshot()
	p := r.plugins[ref.PluginID]
	if p == nil || p.generation != ref.Generation || !m.current(p) {
		return ProviderActivation{}, fmt.Errorf("provider %q is disabled or no longer registered", ref.QualifiedID())
	}
	if !p.trusted {
		return ProviderActivation{}, fmt.Errorf("plugin %s has not been approved", ref.PluginID)
	}
	pref := m.rendererPreferenceFor(ref)
	if _, err := r.selectProviderWithPreference(ref, readOnly, m.hostCapabilities, pref); err != nil {
		return ProviderActivation{}, err
	}
	if err := p.instance.EnsureStarted(ctx); err != nil {
		return ProviderActivation{}, err
	}
	if !m.current(p) {
		return ProviderActivation{}, fmt.Errorf("plugin %s changed during initialization", ref.PluginID)
	}
	// A plugin can support fewer capabilities than either the host or the
	// manifest. Reconsider all renderers, not just the first static match.
	caps := p.instance.providerCapabilities(ref)
	active, err := r.selectProviderWithPreference(ref, readOnly, caps, pref)
	if err != nil {
		return ProviderActivation{}, err
	}
	// Keep the scope local to the selected provider. An editor and a panel
	// in the same package can contribute different bindings for one command.
	c := p.manifest.Contributes
	if slices.Contains(caps, godeplugin.CapabilityMenus) {
		for _, menu := range c.Menus {
			if menu.Target == ref.ID {
				active.Menus = append(active.Menus, menu)
			}
		}
	}
	if slices.Contains(caps, godeplugin.CapabilityKeybindings) {
		for _, binding := range c.Keybindings {
			if binding.Target == ref.ID {
				active.Keybindings = append(active.Keybindings, binding)
			}
		}
	}
	if slices.Contains(caps, godeplugin.CapabilityEvents) {
		for _, sub := range c.Subscriptions {
			if sub.Scope == "session" && active.Mode == "panel" || sub.Scope == "workspace" && !hasPermission(p.permissions, "workspace:read") {
				continue
			}
			active.Subscriptions = append(active.Subscriptions, sub)
		}
	}
	return active, nil
}

func (r *ExtensionRegistry) selectProvider(ref ExtensionRef, readOnly bool, caps []string) (ProviderActivation, error) {
	return r.selectProviderWithPreference(ref, readOnly, caps, RendererPreferencePlugin)
}

func (r *ExtensionRegistry) selectProviderWithPreference(ref ExtensionRef, readOnly bool, caps []string, pref string) (ProviderActivation, error) {
	mode, compat, err := r.compatibleRenderers(ref, readOnly, caps)
	if err != nil {
		return ProviderActivation{}, err
	}
	selected := compat[0]
	if normalized := NormalizeRendererPreference(pref); normalized != RendererPreferencePlugin {
		for _, renderer := range compat {
			if renderer.Kind == normalized {
				selected = renderer
				break
			}
		}
	}
	return ProviderActivation{ExtensionRef: ref, Mode: mode, Renderer: selected}, nil
}

func (r *ExtensionRegistry) compatibleRenderers(ref ExtensionRef, readOnly bool, caps []string) (string, []godeplugin.RendererSpec, error) {
	owner := r.plugins[ref.PluginID]
	mode, requires := "panel", godeplugin.CapabilityPanel
	var renderers []godeplugin.RendererSpec
	switch ref.Point {
	case "editors":
		if !hasPermission(owner.permissions, godeplugin.PermissionDocumentRead) {
			return "", nil, fmt.Errorf("editor %q requires document:read", ref.QualifiedID())
		}
		if e, ok := r.Editors.Lookup(ref.PluginID, ref.ID); ok {
			mode, requires = "read", godeplugin.CapabilityEditor
			if !readOnly && e.Value.Access == "edit" && hasPermission(owner.permissions, godeplugin.PermissionDocumentWrite) {
				mode = "edit"
			}
			renderers = e.Value.Renderers
		}
	case "panels":
		if panel, ok := r.Panels.Lookup(ref.PluginID, ref.ID); ok {
			renderers = panel.Value.Renderers
		}
	}
	if len(renderers) == 0 {
		return "", nil, fmt.Errorf("no provider %q for point %q", ref.QualifiedID(), ref.Point)
	}
	if !slices.Contains(caps, godeplugin.CapabilitySurface) || !slices.Contains(caps, requires) {
		return "", nil, fmt.Errorf("provider %q needs surface/1 and %s", ref.QualifiedID(), requires)
	}
	compat := make([]godeplugin.RendererSpec, 0, len(renderers))
	for _, renderer := range renderers {
		if renderer.Kind == "native" && !slices.Contains(caps, godeplugin.CapabilityNative) {
			continue
		}
		if renderer.Kind == "webview" && (owner.webDigest == "" || !slices.Contains(caps, godeplugin.CapabilityWebView) || !hasPermission(owner.permissions, godeplugin.PermissionWebView)) {
			continue
		}
		if slices.ContainsFunc(renderer.Requires, func(name string) bool { return !slices.Contains(caps, name) }) {
			continue
		}
		compat = append(compat, renderer)
	}
	if len(compat) == 0 {
		return "", nil, fmt.Errorf("provider %q has no compatible, authorized renderer", ref.QualifiedID())
	}
	return mode, compat, nil
}

func rendererKinds(specs []godeplugin.RendererSpec) []string {
	out := make([]string, 0, len(specs))
	for _, spec := range specs {
		if !slices.Contains(out, spec.Kind) {
			out = append(out, spec.Kind)
		}
	}
	return out
}
