package godeplugin

import (
	"regexp"
	"slices"
)

// Platform capabilities are optional and versioned independently of the
// stdio protocol. Listing a renderer in a manifest does not grant access.
const (
	CapabilitySurface       = "surface/1"
	CapabilityEditor        = "editor/1"
	CapabilityPanel         = "panel/1"
	CapabilityNative        = "ui.native/1"
	CapabilityGrid          = "ui.grid/1"
	CapabilityWidgets       = "ui.widgets/1"
	CapabilityCanvas        = "ui.canvas/1"
	CapabilityBitmap        = "ui.bitmap/1"
	CapabilityBitmapSHM     = "ui.bitmap.shm/1"
	CapabilityWebView       = "ui.webview/1"
	CapabilityMenus         = "menus/1"
	CapabilityKeybindings   = "keybindings/1"
	CapabilityEvents        = "events/1"
	CapabilityWorkspaceList = "workspace.list/1"
	CapabilityWorkspacePick = "workspace.pick/1"
	CapabilityStorage       = "storage/1"
	CapabilityAction        = "action/1"
	CapabilityTabsClose     = "ui.tabs.close/1"

	PermissionDocumentRead  = "document:read"
	PermissionDocumentWrite = "document:write"
	PermissionWebView       = "ui:webview"
	PermissionWorkspaceRead = "workspace:read"
	PermissionStorage       = "storage:read-write"
)

// RendererSpec describes one candidate in the provider's preferred order.
type RendererSpec struct {
	Kind      string   `json:"kind"` // native or webview
	Entry     string   `json:"entry,omitempty"`
	Requires  []string `json:"requires,omitempty"`
	Resources []string `json:"resources,omitempty"` // Explicit UI asset paths, relative to the package.
}

// EditorContribution declares file selectors, not a default file association.
type EditorContribution struct {
	ID         string         `json:"id"`
	Title      string         `json:"title"`
	Extensions []string       `json:"extensions"`
	Source     string         `json:"source"` // text or bytes
	Access     string         `json:"access"` // read or edit
	Renderers  []RendererSpec `json:"renderers"`
}

// PanelContribution declares a view without implicit document access.
type PanelContribution struct {
	ID        string         `json:"id"`
	Title     string         `json:"title"`
	Location  string         `json:"location"`
	Renderers []RendererSpec `json:"renderers"`
}

// MenuContribution connects a provider to a command in this same manifest.
type MenuContribution struct {
	Location string `json:"location"`
	Target   string `json:"target"`
	Command  string `json:"command"`
}

// KeybindingContribution is scoped to the focused provider.
type KeybindingContribution struct {
	Target  string `json:"target"`
	Command string `json:"command"`
	Key     string `json:"key"`
}

// SubscriptionContribution requests a host event within a named scope.
type SubscriptionContribution struct {
	Topic string `json:"topic"`
	Scope string `json:"scope"`
}

// HasExtensions distinguishes legacy v1 manifests from the surface contract.
// A present but empty editor or panel list still requires validation.
func (c ContributesSpec) HasExtensions() bool {
	return c.Editors != nil || c.Panels != nil || c.Menus != nil || c.Keybindings != nil || c.Subscriptions != nil
}

var capabilityName = regexp.MustCompile(`^[a-z][a-z0-9.-]*/[1-9][0-9]*$`)

// ValidCapability accepts versioned names including future, unknown capabilities.
func ValidCapability(name string) bool { return capabilityName.MatchString(name) }

// NegotiateCapabilities returns only exact, mutually supported versions.
// A newer major does not imply support for an older one.
func NegotiateCapabilities(host, plugin []string) []string {
	var agreed []string
	for _, capability := range host {
		if ValidCapability(capability) && slices.Contains(plugin, capability) {
			agreed = append(agreed, capability)
		}
	}
	slices.Sort(agreed)
	return slices.Compact(agreed)
}
