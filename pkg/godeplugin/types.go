// Package godeplugin defines the Protocol v1 wire types, stdio JSON-RPC 2.0
// framing, and server SDK shared between Gode's plugin host (internal/plugins)
// and out-of-process Go plugins (such as cmd/gode-plugin-atlassian).
package godeplugin

import "encoding/json"

// ProtocolVersion is the current wire protocol version negotiated during plugin/initialize.
const ProtocolVersion = 1

// Well-known JSON-RPC 2.0 method names for Gode Plugin Protocol v1.
const (
	MethodInitialize       = "plugin/initialize"
	MethodConfigChanged    = "plugin/configChanged"
	MethodShutdown         = "plugin/shutdown"
	MethodTestConn         = "plugin/testConnection"
	MethodViewQuery        = "view/query"
	MethodDocumentOpen     = "document/open"
	MethodAssetResolve     = "asset/resolve"
	MethodActionExecute    = "action/execute"
	MethodMCPListTools     = "mcp/listTools"
	MethodMCPCallTool      = "mcp/callTool"
	MethodHostNotify       = "host/notify"
	MethodHostPersistState = "host/persistState"
)

// Manifest describes a Gode plugin stored in gode-plugin.json.
type Manifest struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	Publisher   string            `json:"publisher,omitempty"`
	Description string            `json:"description,omitempty"`
	Category    string            `json:"category,omitempty"`
	Tags        []string          `json:"tags,omitempty"`
	Homepage    string            `json:"homepage,omitempty"`
	Engines     EngineConstraint  `json:"engines,omitempty"`
	Runtime     RuntimeSpec       `json:"runtime"`
	Permissions []string          `json:"permissions,omitempty"`
	Contributes ContributesSpec   `json:"contributes,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// EngineConstraint declares host version and protocol requirements.
type EngineConstraint struct {
	Gode     string `json:"gode,omitempty"`     // e.g. ">=0.6.13" or "0.6.13"
	Protocol int    `json:"protocol,omitempty"` // default 1
}

// RuntimeSpec declares how Gode starts a plugin.
type RuntimeSpec struct {
	// Kind is "stdio-rpc" for out-of-process JSON-RPC plugins or "declarative"
	// for zero-process bundles (themes, skills, static config).
	Kind  string            `json:"kind"`
	Entry map[string]string `json:"entry,omitempty"` // "<goos>-<goarch>" or "any" -> relative executable path
	Args  []string          `json:"args,omitempty"`
}

// ContributesSpec declares all UI, command, settings, and capability hooks provided by a plugin.
type ContributesSpec struct {
	SidebarViews    []SidebarViewContribution  `json:"sidebarViews,omitempty"`
	Commands        []CommandContribution      `json:"commands,omitempty"`
	StatusBar       []StatusBarContribution    `json:"statusBar,omitempty"`
	SettingsSchema  []SettingField             `json:"settingsSchema,omitempty"`
	SettingsActions []ActionButton             `json:"settingsActions,omitempty"` // rendered in Settings -> Plugins config panel
	URLHosts        []string                   `json:"urlHosts,omitempty"`        // optional hint for intercepting links
	Editors         []EditorContribution       `json:"editors,omitempty"`
	Panels          []PanelContribution        `json:"panels,omitempty"`
	Menus           []MenuContribution         `json:"menus,omitempty"`
	Keybindings     []KeybindingContribution   `json:"keybindings,omitempty"`
	Subscriptions   []SubscriptionContribution `json:"subscriptions,omitempty"`
}

// SidebarViewContribution registers a plugin sidebar tab in Gode's left sidebar island.
type SidebarViewContribution struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Icon  string `json:"icon,omitempty"` // logical icon name mapped by Gode host
}

// CommandContribution registers a command in Gode's Command Palette.
type CommandContribution struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Category string `json:"category,omitempty"`
}

// StatusBarContribution registers a quiet pill in Gode's bottom status bar.
type StatusBarContribution struct {
	ID        string `json:"id"`
	Label     string `json:"label,omitempty"`
	Alignment string `json:"alignment,omitempty"` // "left" or "right"
}

// SettingField declares one field rendered automatically in Settings -> Plugins.
type SettingField struct {
	Key         string            `json:"key"`
	Label       string            `json:"label"`
	Type        string            `json:"type"` // "string", "url", "secret", "bool", "enum", "multiline"
	Default     string            `json:"default,omitempty"`
	Placeholder string            `json:"placeholder,omitempty"`
	Description string            `json:"description,omitempty"`
	Options     []string          `json:"options,omitempty"`  // for Type == "enum"
	ShowWhen    map[string]string `json:"showWhen,omitempty"` // conditional visibility by config key=value
	Required    bool              `json:"required,omitempty"`
}

// InitParams is sent by Gode in plugin/initialize.
type InitParams struct {
	ProtocolVersion  int               `json:"protocolVersion"`
	HostCapabilities []string          `json:"hostCapabilities,omitempty"`
	GodeVersion      string            `json:"godeVersion"`
	Locale           string            `json:"locale"`
	WorkspaceRoots   []string          `json:"workspaceRoots,omitempty"`
	Config           map[string]string `json:"config,omitempty"`
	Secrets          map[string]string `json:"secrets,omitempty"` // resolved in-memory by host, never persisted by plugin
}

// InitResult is returned by plugin/initialize.
type InitResult struct {
	// Optional inventory when surface.providers/1 was negotiated. IDs are
	// local to this plugin. Grants still come exclusively from the host.
	SurfaceProviders map[string]SurfaceOptions `json:"surfaceProviders,omitempty"`
	Name             string                    `json:"name"`
	Version          string                    `json:"version"`
	ProtocolVersion  int                       `json:"protocolVersion"`
	Capabilities     []string                  `json:"capabilities,omitempty"`
	StatusText       string                    `json:"statusText,omitempty"`
	Connected        bool                      `json:"connected,omitempty"`
}

// ConfigChangedParams pushes updated config + resolved secrets without restarting the plugin.
type ConfigChangedParams struct {
	Config  map[string]string `json:"config,omitempty"`
	Secrets map[string]string `json:"secrets,omitempty"`
}

// TestConnectionResult reports connection test status from plugin/testConnection.
type TestConnectionResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
	Account string `json:"account,omitempty"`
}

// ViewQueryParams requests items for a declarative plugin sidebar view.
type ViewQueryParams struct {
	// Options is non-nil when the host supports the optional sidebar controls.
	Options  *ViewOptions `json:"options,omitempty"`
	Cursor   string       `json:"cursor,omitempty"`
	ViewID   string       `json:"viewId"`
	Tab      string       `json:"tab,omitempty"`
	Query    string       `json:"query,omitempty"`
	FilterID string       `json:"filterId,omitempty"`
	ParentID string       `json:"parentId,omitempty"`
	Refresh  bool         `json:"refresh,omitempty"`
}

// ViewQueryResult describes a declarative native sidebar view rendered by MyGo.
type ViewQueryResult struct {
	// Local views (favorites, history) are recomputed without remote reads.
	Local             bool          `json:"local,omitempty"`
	Controls          *ViewControls `json:"controls,omitempty"`
	NextCursor        string        `json:"nextCursor,omitempty"`
	CacheSeconds      int           `json:"cacheSeconds,omitempty"`
	Problem           string        `json:"problem,omitempty"`
	SearchPlaceholder string        `json:"searchPlaceholder,omitempty"`
	Tabs              []ViewTab     `json:"tabs,omitempty"`
	ActiveTab         string        `json:"activeTab,omitempty"`
	Filters           []ViewFilter  `json:"filters,omitempty"`
	ActiveFilt        string        `json:"activeFilter,omitempty"`
	Items             []ViewItem    `json:"items,omitempty"`
	StatusText        string        `json:"statusText,omitempty"`
	EmptyState        *EmptyState   `json:"emptyState,omitempty"`
}

// ViewTab is a sub-tab inside a plugin sidebar (e.g., Jira / Confluence).
type ViewTab struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// ViewFilter is a filter chip rendered below the sidebar search input.
type ViewFilter struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// ViewItem is one tree/list row rendered natively by Gode's sidebar.
type ViewItem struct {
	Card        *ViewCard     `json:"card,omitempty"`
	Section     *ViewSection  `json:"section,omitempty"`
	QuickAction *ActionButton `json:"quickAction,omitempty"`
	ClickAction *ActionButton `json:"clickAction,omitempty"`
	// OpenFilter switches to a different filter in the same view.
	OpenFilter string `json:"openFilter,omitempty"`
	// Rank groups items across pages. Equal ranks retain server order.
	Rank           int             `json:"rank,omitempty"`
	ID             string          `json:"id"`
	Title          string          `json:"title"`
	Subtitle       string          `json:"subtitle,omitempty"`
	Badge          string          `json:"badge,omitempty"`
	BadgeTone      string          `json:"badgeTone,omitempty"` // "", "accent", "ok", "warn", "error"
	Icon           string          `json:"icon,omitempty"`
	HasChildren    bool            `json:"hasChildren,omitempty"`
	DocumentURI    string          `json:"documentUri,omitempty"`
	ContextActions []ContextAction `json:"contextActions,omitempty"`
}

// ContextAction is a right-click or row action exposed on a ViewItem.
type ContextAction struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Icon    string `json:"icon,omitempty"`
	Payload string `json:"payload,omitempty"`
}

// EmptyState is rendered when a sidebar view has no items (e.g., unconfigured credentials).
type EmptyState struct {
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	ActionID    string `json:"actionId,omitempty"`
	ActionLabel string `json:"actionLabel,omitempty"`
}

// DocumentOpenParams opens or refreshes a plugin virtual document tab.
type DocumentOpenParams struct {
	URI     string `json:"uri"`
	Refresh bool   `json:"refresh,omitempty"`
}

// DocumentView describes a rich native virtual document tab rendered by Gode.
type DocumentView struct {
	Details      *DocumentDetails `json:"details,omitempty"`
	URI          string           `json:"uri"`
	TabTitle     string           `json:"tabTitle"`
	Title        string           `json:"title"`
	KindBadge    string           `json:"kindBadge,omitempty"`
	ExternalURL  string           `json:"externalUrl,omitempty"`
	Meta         []MetaItem       `json:"meta,omitempty"`
	Actions      []ActionButton   `json:"actions,omitempty"`
	MarkdownBody string           `json:"markdownBody"`
	LinkedItems  []LinkedItem     `json:"linkedItems,omitempty"`
	Comments     []CommentItem    `json:"comments,omitempty"`
	Schedule     *ScheduleView    `json:"schedule,omitempty"` // Optional native timeline, with MarkdownBody as fallback.
}

// ScheduleView describes a single person's plan. Dates are inclusive local
// calendar dates (YYYY-MM-DD), and durations are in hours within this view.
type ScheduleView struct {
	Period  string         `json:"period"`
	Today   string         `json:"today"`
	Days    []ScheduleDay  `json:"days"`
	Tasks   []ScheduleTask `json:"tasks"`
	Pending []LinkedItem   `json:"pending,omitempty"`
}

type ScheduleDay struct {
	Date        string  `json:"date"`
	DocumentURI string  `json:"documentUri,omitempty"`
	Planned     float64 `json:"planned"`
	Capacity    float64 `json:"capacity"`
	Incomplete  bool    `json:"incomplete,omitempty"`
}

type ScheduleTask struct {
	Detail      string        `json:"detail,omitempty"`
	ID          string        `json:"id"`
	Title       string        `json:"title"`
	Status      string        `json:"status"`
	Tone        string        `json:"tone,omitempty"`
	DocumentURI string        `json:"documentUri,omitempty"`
	ClickAction *ActionButton `json:"clickAction,omitempty"`
	StartDate   string        `json:"startDate"`
	EndDate     string        `json:"endDate"`
	Hours       float64       `json:"hours"`
	Incomplete  bool          `json:"incomplete,omitempty"`
}

// MetaItem is a key-value pill shown in the virtual document header.
type MetaItem struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Tone  string `json:"tone,omitempty"` // "", "accent", "ok", "warn", "error"
}

// ActionButton is a toolbar button on a virtual document tab.
type ActionButton struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Icon    string `json:"icon,omitempty"`
	Primary bool   `json:"primary,omitempty"`
	Payload string `json:"payload,omitempty"`
}

// LinkedItem is a related document/issue displayed alongside the main body.
type LinkedItem struct {
	SidebarTab      string        `json:"sidebarTab,omitempty"`
	ID              string        `json:"id,omitempty"`
	Title           string        `json:"title"`
	Subtitle        string        `json:"subtitle,omitempty"`
	DocumentURI     string        `json:"documentUri"`
	ClickAction     *ActionButton `json:"clickAction,omitempty"`
	ExternalURL     string        `json:"externalUrl,omitempty"`
	AutoAttachForAI bool          `json:"autoAttachForAI,omitempty"`
}

// CommentItem is a rendered comment entry at the bottom of a document view.
type CommentItem struct {
	ID        string `json:"id,omitempty"`
	Author    string `json:"author"`
	CreatedAt string `json:"createdAt,omitempty"`
	Markdown  string `json:"markdown"`
}

// AssetResolveParams requests authenticated binary bytes for an inline image or media asset.
type AssetResolveParams struct {
	URL string `json:"url"`
}

// AssetResolveResult returns base64-encoded media bytes for host caching and display.
type AssetResolveResult struct {
	MimeType   string `json:"mimeType"`
	DataBase64 string `json:"dataBase64"`
}

// ActionExecuteParams invokes a plugin command, document button, or context menu action.
type ActionExecuteParams struct {
	Context *ActionContext `json:"context,omitempty"`
	// A capable host can open the UI first, then repeat this read-only
	// context request with DeferContext false if ContextPending is set.
	DeferContext bool              `json:"deferContext,omitempty"`
	ActionID     string            `json:"actionId"`
	DocumentURI  string            `json:"documentUri,omitempty"`
	ItemID       string            `json:"itemId,omitempty"`
	Payload      string            `json:"payload,omitempty"`
	FormValues   map[string]string `json:"formValues,omitempty"`
}

// ActionExecuteResult tells Gode how to react to a completed plugin action.
type ActionExecuteResult struct {
	OpenSurface *SurfaceTarget `json:"openSurface,omitempty"`
	// Update a local toggle without refreshing the open document.
	QuickAction                *ActionButton       `json:"quickAction,omitempty"`
	RefreshTabs                []string            `json:"refreshTabs,omitempty"`
	ContextPending             bool                `json:"contextPending,omitempty"`
	InvalidateDocumentPrefixes []string            `json:"invalidateDocumentPrefixes,omitempty"`
	Toast                      string              `json:"toast,omitempty"`
	ToastTone                  string              `json:"toastTone,omitempty"` // "info", "ok", "warn", "error"
	CopyText                   string              `json:"copyText,omitempty"`
	OpenURL                    string              `json:"openUrl,omitempty"`
	OpenDocumentURI            string              `json:"openDocumentUri,omitempty"`
	RefreshDocument            bool                `json:"refreshDocument,omitempty"`
	RefreshView                bool                `json:"refreshView,omitempty"`
	OpenSettings               bool                `json:"openSettings,omitempty"`
	InvokeAI                   *InvokeAISpec       `json:"invokeAi,omitempty"`
	OpenWorkflowDialog         *WorkflowLaunchSpec `json:"openWorkflowDialog,omitempty"`
	OpenPromptForm             *PromptFormSpec     `json:"openPromptForm,omitempty"`
}

// InvokeAISpec sends prompt + structured context attachments directly to Gode's AI sidebar.
type InvokeAISpec struct {
	Prompt      string                   `json:"prompt"`
	Attachments []WorkflowAttachmentSpec `json:"attachments,omitempty"`
	AutoSend    bool                     `json:"autoSend,omitempty"`
}

// WorkflowLaunchSpec pre-populates Gode's "One-Click Execute Task & Run Tests" confirmation modal.
type WorkflowLaunchSpec struct {
	Title           string                   `json:"title"`
	IssueKey        string                   `json:"issueKey,omitempty"`
	SuggestedBranch string                   `json:"suggestedBranch,omitempty"`
	Prompt          string                   `json:"prompt"`
	Attachments     []WorkflowAttachmentSpec `json:"attachments,omitempty"`
	LinkedDocs      []LinkedItem             `json:"linkedDocs,omitempty"`
	DefaultTestPkg  string                   `json:"defaultTestPkg,omitempty"`
	PostActionID    string                   `json:"postActionId,omitempty"` // optional plugin action to write back summary
}

// WorkflowAttachmentSpec is one context attachment fed to Gode's AI sidebar or WorkflowRunner.
type WorkflowAttachmentSpec struct {
	Kind     string `json:"kind"` // e.g. "jira_issue", "confluence_doc"
	Label    string `json:"label"`
	URI      string `json:"uri,omitempty"`
	Content  string `json:"content"`
	Selected bool   `json:"selected"`
}

// PromptFormSpec asks the Gode UI host to render a native modal form and call action/execute back.
type PromptFormSpec struct {
	Title          string            `json:"title"`
	Description    string            `json:"description,omitempty"`
	SubmitLabel    string            `json:"submitLabel,omitempty"`
	SubmitActionID string            `json:"submitActionId"`
	DocumentURI    string            `json:"documentUri,omitempty"`
	Payload        string            `json:"payload,omitempty"`
	Fields         []PromptFormField `json:"fields"`
}

// PromptFormField defines one input control inside a PromptFormSpec modal.
type PromptFormField struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Type        string   `json:"type"` // "string", "multiline", "enum"
	Default     string   `json:"default,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
	Options     []string `json:"options,omitempty"`
	Required    bool     `json:"required,omitempty"`
}

// MCPToolDef describes a tool exposed by a plugin to Gode's global MCP gateway & built-in AI backends.
type MCPToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Risk        string          `json:"risk,omitempty"` // "", "write", "exec"
	InputSchema json.RawMessage `json:"inputSchema"`
}

// MCPListToolsResult is returned by mcp/listTools.
type MCPListToolsResult struct {
	Tools []MCPToolDef `json:"tools"`
}

// MCPToolCallParams invokes a plugin-exposed MCP tool.
type MCPToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// MCPToolCallResult is returned by mcp/callTool.
type MCPToolCallResult struct {
	Content []MCPContentBlock `json:"content"`
	IsError bool              `json:"isError,omitempty"`
}

// MCPContentBlock is a text content block returned from an MCP tool call.
type MCPContentBlock struct {
	Type string `json:"type"` // "text"
	Text string `json:"text"`
}

// HostNotifyParams is sent as a JSON-RPC notification from plugin to host.
type HostNotifyParams struct {
	Level   string `json:"level,omitempty"` // "info", "ok", "warn", "error"
	Message string `json:"message"`
}

// HostPersistStateParams lets a plugin persist non-secret config fields and
// keychain-backed secrets within its own isolated namespace (e.g. OAuth 2.0
// access/refresh tokens and discovered cloudId/siteURL).
type HostPersistStateParams struct {
	RefreshLocal  bool              `json:"refreshLocal,omitempty"`
	RefreshTabs   []string          `json:"refreshTabs,omitempty"`
	Config        map[string]string `json:"config,omitempty"`
	Secrets       map[string]string `json:"secrets,omitempty"`
	DeleteSecrets []string          `json:"deleteSecrets,omitempty"`
	StatusText    string            `json:"statusText,omitempty"`
	Connected     *bool             `json:"connected,omitempty"`
	RefreshViews  bool              `json:"refreshViews,omitempty"`
}
