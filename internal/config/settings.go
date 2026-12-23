package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gode/internal/filereplace"
	"gode/internal/lsp"
	"gode/internal/mcpconfig"
	"gode/internal/theme"
)

// LSPServerSetting lets users override a built-in language server (go, typescript,
// python, rust, java) or register a custom language server in ~/.config/gode/settings.json.
type LSPServerSetting struct {
	Enabled     *bool          `json:"enabled,omitempty"`
	Name        string         `json:"name,omitempty"`
	Command     string         `json:"command,omitempty"`
	Args        []string       `json:"args,omitempty"`
	LanguageIDs []string       `json:"language_ids,omitempty"`
	Extensions  []string       `json:"extensions,omitempty"`
	RootMarkers []string       `json:"root_markers,omitempty"`
	InitOptions map[string]any `json:"init_options,omitempty"`
	Settings    map[string]any `json:"settings,omitempty"`
}

// Settings holds Gode's persistent user preferences stored at
// ~/.config/gode/settings.json.
type Settings struct {
	// Appearance
	Theme       theme.ID `json:"theme"`
	ThemeMode   string   `json:"theme_mode,omitempty"`  // "system", "light", "dark"
	LightTheme  string   `json:"light_theme,omitempty"` // default "light"
	DarkTheme   string   `json:"dark_theme,omitempty"`  // default "dark"
	Locale      string   `json:"locale,omitempty"`      // "zh-Hans" or "en"
	FontFamily  string   `json:"font_family"`
	FontSize    float32  `json:"font_size"`
	FontThicken bool     `json:"font_thicken"`
	Minimap     bool     `json:"minimap"`

	// Window & Session Behavior
	AutoSave             bool   `json:"auto_save,omitempty"`
	AutoSaveMode         string `json:"auto_save_mode,omitempty"`     // "off", "afterDelay", "onFocusChange"
	AutoSaveDelayMs      int    `json:"auto_save_delay_ms,omitempty"` // default 1000 ms
	FmtOnAutoSave        bool   `json:"fmt_on_auto_save"`             // run formatter during auto-save (silently skips syntax errors)
	HotExit              bool   `json:"hot_exit"`
	RestoreLastWorkspace bool   `json:"restore_last_workspace"`
	RememberWindowBounds bool   `json:"remember_window_bounds"`

	// Editor
	StickyScroll        bool   `json:"sticky_scroll"`
	SoftWrap            bool   `json:"soft_wrap"`
	Ligatures           bool   `json:"ligatures"`
	SmoothCaret         bool   `json:"smooth_caret"`
	AutoFollowTree      bool   `json:"auto_follow_tree"`
	LineNumbers         string `json:"line_numbers,omitempty"` // "on", "relative", "off"
	CursorShape         string `json:"cursor_shape,omitempty"` // "bar", "block", "underline"
	Whitespace          string `json:"whitespace,omitempty"`   // "none", "selection", "all"
	TabSize             int    `json:"tab_size,omitempty"`     // default 4
	InsertSpaces        bool   `json:"insert_spaces,omitempty"`
	MarkdownDefaultMode string `json:"markdown_default_mode,omitempty"` // "preview", "split", "source"
	MarkdownMaxWidth    bool   `json:"markdown_max_width"`              // centered 780px reading column in preview

	// Go, LSP & Formatting
	AutoModReadonly            bool                        `json:"auto_mod_readonly"`
	SmartJumpImpl              bool                        `json:"smart_jump_impl"`
	FmtOnSave                  bool                        `json:"fmt_on_save"`
	FormatOrganizeImports      bool                        `json:"format_organize_imports"`
	Formatters                 map[string]string           `json:"formatters,omitempty"` // language group ("go","web","python","rust","java") -> "auto"|"lsp"|"none"|<tool>|<custom cmd>
	InlayHints                 bool                        `json:"inlay_hints"`
	TestCodeLens               bool                        `json:"test_code_lens"`
	ErrorLens                  bool                        `json:"error_lens"`
	LSPServers                 map[string]LSPServerSetting `json:"lsp_servers,omitempty"`
	GoplsMemoryProfile         string                      `json:"gopls_memory_profile,omitempty"`          // "low" (768MiB), "balanced" (1GiB), "performance" (2GiB), "unlimited"
	GoplsBgHibernateSec        int                         `json:"gopls_bg_hibernate_sec,omitempty"`        // Background unfocused window gopls auto-hibernate timeout in seconds (0=default 300s, -1=off)
	GoplsExcludeDirs           []string                    `json:"gopls_exclude_dirs,omitempty"`            // Extra directoryFilters exclusions for gopls
	GoplsStaticcheck           bool                        `json:"gopls_staticcheck,omitempty"`             // Enables gopls staticcheck analyzers (default false to preserve low memory)
	GoplsCompositeLiteralTypes bool                        `json:"gopls_composite_literal_types,omitempty"` // Enables gopls compositeLiteralTypes inlay hints (default false)
	WorkspaceScopedDirs        map[string][]string         `json:"workspace_scoped_dirs,omitempty"`         // Per-workspace scoped top-level dirs for gopls

	// Build Systems & Toolchains
	GoProxy           string `json:"go_proxy,omitempty"`            // optional GOPROXY override
	GoPrivate         string `json:"go_private,omitempty"`          // optional GOPRIVATE override
	GoRootOverride    string `json:"go_root_override,omitempty"`    // optional custom GOROOT path
	MavenSettingsPath string `json:"maven_settings_path,omitempty"` // optional custom Maven settings.xml path
	MavenRepoLocal    string `json:"maven_repo_local,omitempty"`    // optional custom -Dmaven.repo.local path
	JavaHomeOverride  string `json:"java_home_override,omitempty"`  // optional custom JAVA_HOME path

	// Debug & Terminal
	InlineDebugVars          bool   `json:"inline_debug_vars"`
	PanelDockRight           bool   `json:"panel_dock_right"`
	DefaultShell             string `json:"default_shell,omitempty"`
	TerminalPrompt           string `json:"terminal_prompt,omitempty"`
	TerminalFontWeight       string `json:"terminal_font_weight,omitempty"`  // "normal", "medium", "semibold"
	TerminalCursorStyle      string `json:"terminal_cursor_style,omitempty"` // "bar", "block", "underline"
	TerminalCursorBlink      bool   `json:"terminal_cursor_blink,omitempty"`
	TerminalShellIntegration bool   `json:"terminal_shell_integration"`

	// Git
	DiffStyle               string              `json:"diff_style"` // "split", "inline", or legacy "unified"
	DiffIgnoreWhitespace    bool                `json:"diff_ignore_whitespace,omitempty"`
	InlineBlame             bool                `json:"inline_blame"`
	GutterBlame             bool                `json:"gutter_blame"`
	GitAutoFetch            bool                `json:"git_auto_fetch"`
	GitAutoFetchIntervalSec int                 `json:"git_auto_fetch_interval_sec"`
	GitBranchSort           string              `json:"git_branch_sort,omitempty"`       // "name" (natural A-Z) or "recent" (latest commit)
	GitPullStrategy         string              `json:"git_pull_strategy,omitempty"`     // "ask", "merge", "rebase", "ff-only"
	GitGroupByDir           bool                `json:"git_group_by_dir"`                // IDEA-style compacted directory tree in Git changes & commit files
	GitFavoriteBranches     map[string][]string `json:"git_favorite_branches,omitempty"` // Per-repository IDEA-style favorite branches ("local:<name>" or "remote:<name>")
	GitPRHosts              []PRHostConfig      `json:"git_pr_hosts,omitempty"`          // Git/PR hosting provider authentication & API endpoint overrides
	UsagesGroupByDir        bool                `json:"usages_group_by_dir"`             // IDEA-style compacted directory tree in Find Usages panel

	// Passenger MCP (global local HTTP/SSE gateway + Unix socket IPC)
	MCPMode     string `json:"mcp_mode"`           // "Ask", "Auto", or "Deny"
	MCPPort     int    `json:"mcp_port,omitempty"` // Default 64345; -1 disables the HTTP/SSE gateway
	FollowAgent bool   `json:"follow_agent"`

	// Built-in AI Agent Sidebar (native Coding Agent)
	AI AIAgentSettings `json:"ai,omitempty"`

	// Plugin System & Marketplace (subprocesses, per-plugin config, registries)
	Plugins PluginSettings `json:"plugins,omitempty"`

	// Modules (all enabled when key is absent or false)
	DisabledModules map[string]bool `json:"disabled_modules,omitempty"`

	// Keymap (preset + custom overrides, e.g. imported from GoLand/IDEA XML)
	KeymapPreset    string            `json:"keymap_preset"` // "idea", "winc", "vscode"
	KeymapOverrides map[string]string `json:"keymap_overrides,omitempty"`
	KeymapImportSrc string            `json:"keymap_import_src,omitempty"`

	// Workspace history for Winc Project Switcher
	RecentWorkspaces []string `json:"recent_workspaces,omitempty"`
}

// PRHostConfig configures authentication and optional API endpoint overrides
// for a Git hosting provider (GitHub.com, GitHub Enterprise, etc.).
// TokenRef stores "$ENV_VAR" or "keychain:<account>" — never plaintext secrets.
type PRHostConfig struct {
	ID          string `json:"id"`
	Provider    string `json:"provider,omitempty"`     // default "github"
	Host        string `json:"host"`                   // e.g. "github.com", "gh-personal", or "git.corp.com"
	OwnerFilter string `json:"owner_filter,omitempty"` // optional owner/org filter (e.g. "banmashushu" vs "chowbus")
	APIBaseURL  string `json:"api_base_url,omitempty"` // optional override for GHE, e.g. "https://git.corp.com/api/v3"
	TokenRef    string `json:"token_ref,omitempty"`    // "$ENV_VAR" or "keychain:<account>"
}

// MatchPRHost selects the most specific PRHostConfig matching the given
// canonical host, optional SSH hostAlias, and repository owner (case-insensitive).
// Precedence: owner+hostAlias > owner+host > owner-prefix+hostAlias > owner-prefix+host > hostAlias > host.
func (s *Settings) MatchPRHost(host, hostAlias, owner string) (PRHostConfig, bool) {
	if s == nil || len(s.GitPRHosts) == 0 {
		return PRHostConfig{}, false
	}
	normHost := strings.ToLower(strings.TrimSpace(host))
	normAlias := strings.ToLower(strings.TrimSpace(hostAlias))
	normOwner := strings.Trim(strings.ToLower(strings.TrimSpace(owner)), "/")
	if normHost == "" && normAlias == "" {
		return PRHostConfig{}, false
	}

	var (
		best      PRHostConfig
		bestScore int
	)
	for _, cfg := range s.GitPRHosts {
		cfgHost := strings.ToLower(strings.TrimSpace(cfg.Host))
		if cfgHost == "" {
			continue
		}
		matchedAlias := normAlias != "" && cfgHost == normAlias
		matchedHost := normHost != "" && cfgHost == normHost
		if !matchedAlias && !matchedHost {
			continue
		}

		distinctAlias := matchedAlias && normAlias != normHost
		cfgOwner := strings.Trim(strings.ToLower(strings.TrimSpace(cfg.OwnerFilter)), "/")

		var score int
		if cfgOwner != "" {
			if normOwner == "" {
				continue
			}
			switch {
			case cfgOwner == normOwner:
				if distinctAlias {
					score = 6
				} else {
					score = 5
				}
			case strings.HasPrefix(normOwner, cfgOwner+"/"):
				if distinctAlias {
					score = 4
				} else {
					score = 3
				}
			default:
				continue
			}
		} else {
			if distinctAlias {
				score = 2
			} else {
				score = 1
			}
		}

		if score > bestScore {
			bestScore = score
			best = cfg
		}
	}
	if bestScore == 0 {
		return PRHostConfig{}, false
	}
	return best, true
}

// AIProviderPreset defines one direct-API LLM backend preset (OpenAI-compatible
// or Anthropic Messages). Secrets are stored in macOS Keychain ("keychain:<id>")
// or referenced via environment variable ("$OPENAI_API_KEY"), never plaintext JSON.
type AIProviderPreset struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Protocol string            `json:"protocol"` // "openai" (covers OpenAI/DeepSeek/Gemini/Ollama/OneAPI) or "anthropic"
	BaseURL  string            `json:"base_url"`
	Model    string            `json:"model"`
	KeyRef   string            `json:"key_ref,omitempty"` // "$ENV_VAR" or "keychain:<id>"; empty for keyless local Ollama
	Headers  map[string]string `json:"headers,omitempty"`
}

// CustomACPConfig defines a user-registered ACP (Agent Client Protocol) CLI backend
// in addition to auto-discovered CLIs (Antigravity, Cursor Agent, Codex ACP, etc.).
type CustomACPConfig struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// AIAgentSettings configures Gode's built-in right-hand AI Agent sidebar,
// intentionally isolated from external Passenger MCP settings (MCPMode).
type AIAgentSettings struct {
	ClaudeAutoCompact       map[string]string         `json:"claude_auto_compact,omitempty"`      // per-model CLI overrides for interactive chats
	DefaultBackend          string                    `json:"default_backend,omitempty"`          // "claude_cli", "acp:<id>", or preset ID
	DefaultMode             string                    `json:"default_mode,omitempty"`             // "agent", "plan", "ask"
	DefaultApproval         string                    `json:"default_approval,omitempty"`         // "review", "auto", "bypass", or "dontAsk"
	BackendModels           map[string]string         `json:"backend_models,omitempty"`           // last chosen model per CLI backend ID (e.g. "claude_cli", "acp:antigravity", "acp:codex-acp")
	AutoCollapseTreeOnSmall *bool                     `json:"auto_collapse_tree_small,omitempty"` // nil defaults to true (< 1360px window width)
	Presets                 []AIProviderPreset        `json:"presets,omitempty"`
	DisabledCLIs            map[string]bool           `json:"disabled_clis,omitempty"`       // local CLI backend IDs explicitly disabled by user ("claude_cli" or "acp:<id>")
	CustomACPs              []CustomACPConfig         `json:"custom_acps,omitempty"`         // user-added ACP CLI commands
	FIMEnabled              bool                      `json:"fim_enabled,omitempty"`         // editor AI ghost-text inline completion (uses direct API/Ollama preset)
	GenerateFollowUps       bool                      `json:"generate_follow_ups,omitempty"` // opt in to one extra model call per interactive answer
	FIMPresetID             string                    `json:"fim_preset_id,omitempty"`       // optional preset ID for FIM (empty = first available direct preset)
	ChatFontSize            float32                   `json:"chat_font_size,omitempty"`      // AI sidebar conversation font size in px (default 12.5, range 10..22)
	ManagedMCPServers       []mcpconfig.ManagedServer `json:"managed_mcp_servers,omitempty"` // Gode-managed external MCP servers for multi-client distribution
}

// AI sidebar chat font size bounds and default.
const (
	DefaultAIChatFontSize float32 = 12.5
	MinAIChatFontSize     float32 = 10.0
	MaxAIChatFontSize     float32 = 22.0
)

// PluginRegistryConfig describes one official or private plugin marketplace index URL.
type PluginRegistryConfig struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	Enabled  bool   `json:"enabled"`
	TokenRef string `json:"token_ref,omitempty"` // optional private registry Bearer token ("keychain:..." or "$ENV_VAR")
}

// PluginSettings stores non-secret plugin configuration, enabled state,
// local development plugin directories, and marketplace registry sources.
type PluginSettings struct {
	EditorDefaults      map[string]string            `json:"editor_defaults,omitempty"`
	RendererPreference  string                       `json:"renderer_preference,omitempty"` // "" / "plugin" (default), "native", or "webview"
	RendererOverrides   map[string]string            `json:"renderer_overrides,omitempty"`  // "<pluginID>/<providerID>" -> "native" | "webview"
	Disabled            map[string]bool              `json:"disabled,omitempty"`
	Configs             map[string]map[string]string `json:"configs,omitempty"`
	SecretRefs          map[string]map[string]string `json:"secret_refs,omitempty"`
	DevPluginDirs       []string                     `json:"dev_plugin_dirs,omitempty"`
	Registries          []PluginRegistryConfig       `json:"registries,omitempty"`
	DefaultWorkflowMode string                       `json:"default_workflow_mode,omitempty"` // "branch" (default) or "worktree"
}

// DefaultOfficialRegistryURL is Gode's official Git-backed static plugin registry index.
const DefaultOfficialRegistryURL = "https://raw.githubusercontent.com/banmashushu/gode-plugins/main/index.json"

// DefaultPluginSettings returns default plugin marketplace settings with the
// official registry configured and current-workspace new-branch workflow default.
func DefaultPluginSettings() PluginSettings {
	return PluginSettings{
		Disabled:            map[string]bool{},
		Configs:             map[string]map[string]string{},
		SecretRefs:          map[string]map[string]string{},
		DefaultWorkflowMode: "branch",
		Registries: []PluginRegistryConfig{
			{
				ID:      "official",
				Name:    "Gode 官方插件市场",
				URL:     DefaultOfficialRegistryURL,
				Enabled: true,
			},
		},
	}
}

// DefaultAISettings returns sensible defaults for the built-in AI Agent sidebar:
// auto-discovered local Coding CLIs (Claude Code / ACP) plus OpenAI-compatible & Ollama presets.
func DefaultAISettings() AIAgentSettings {
	autoCollapse := true
	return AIAgentSettings{
		DefaultBackend:          "claude_cli",
		DefaultMode:             "agent",
		DefaultApproval:         "review",
		AutoCollapseTreeOnSmall: &autoCollapse,
		ChatFontSize:            DefaultAIChatFontSize,
		Presets: []AIProviderPreset{
			{
				ID:       "openai",
				Name:     "OpenAI 兼容",
				Protocol: "openai",
				BaseURL:  "https://api.openai.com/v1",
				Model:    "gpt-5",
				KeyRef:   "$OPENAI_API_KEY",
			},
			{
				ID:       "ollama",
				Name:     "Ollama 本地模型",
				Protocol: "openai",
				BaseURL:  "http://127.0.0.1:11434/v1",
				Model:    "qwen2.5-coder:14b",
				KeyRef:   "",
			},
		},
	}
}

// ShouldAutoCollapseTreeOnSmall reports whether opening the AI sidebar should
// automatically collapse the left file tree on narrow windows (< 1360px).
func (a AIAgentSettings) ShouldAutoCollapseTreeOnSmall() bool {
	return a.AutoCollapseTreeOnSmall == nil || *a.AutoCollapseTreeOnSmall
}

// EffectiveBackend returns the configured default backend ID ("claude_cli" when unset).
func (a AIAgentSettings) EffectiveBackend() string {
	if s := strings.TrimSpace(a.DefaultBackend); s != "" {
		return s
	}
	return "claude_cli"
}

// EffectiveMode returns "agent", "plan", or "ask" (defaulting to "agent").
func (a AIAgentSettings) EffectiveMode() string {
	switch strings.ToLower(strings.TrimSpace(a.DefaultMode)) {
	case "plan":
		return "plan"
	case "ask":
		return "ask"
	default:
		return "agent"
	}
}

// EffectiveApproval returns "review", "auto", "bypass", or "dontAsk" (defaulting to "review").
func (a AIAgentSettings) EffectiveApproval() string {
	switch strings.ToLower(strings.TrimSpace(a.DefaultApproval)) {
	case "auto":
		return "auto"
	case "bypass", "bypasspermissions":
		return "bypass"
	case "dontask", "readonly":
		return "dontAsk"
	default:
		return "review"
	}
}

// EffectiveChatFontSize returns the configured AI sidebar conversation font size
// in px, defaulting to DefaultAIChatFontSize (12.5) when unset or out of range.
func (a AIAgentSettings) EffectiveChatFontSize() float32 {
	if a.ChatFontSize < MinAIChatFontSize || a.ChatFontSize > MaxAIChatFontSize {
		return DefaultAIChatFontSize
	}
	return a.ChatFontSize
}

// Default returns confirmed Gode defaults (夜航 Dark / system-aware light+dark pair,
// GoLand/IDEA keymap, Hot Exit enabled, Ask MCP guard).
func Default() Settings {
	return Settings{
		Theme:                      theme.Dark,
		ThemeMode:                  "system",
		LightTheme:                 string(theme.Light),
		DarkTheme:                  string(theme.Dark),
		Locale:                     "zh-Hans",
		FontFamily:                 "JetBrains Mono",
		FontSize:                   13,
		FontThicken:                true,
		Minimap:                    true,
		AutoSave:                   false,
		AutoSaveMode:               "",
		AutoSaveDelayMs:            1000,
		FmtOnAutoSave:              true,
		HotExit:                    true,
		RestoreLastWorkspace:       true,
		RememberWindowBounds:       true,
		StickyScroll:               true,
		SoftWrap:                   false,
		Ligatures:                  true,
		SmoothCaret:                true,
		AutoFollowTree:             true,
		LineNumbers:                "on",
		CursorShape:                "bar",
		Whitespace:                 "none",
		TabSize:                    4,
		InsertSpaces:               false,
		MarkdownDefaultMode:        "preview",
		MarkdownMaxWidth:           true,
		AutoModReadonly:            true,
		SmartJumpImpl:              true,
		FmtOnSave:                  true,
		FormatOrganizeImports:      true,
		Formatters:                 map[string]string{},
		InlayHints:                 true,
		TestCodeLens:               true,
		ErrorLens:                  true,
		InlineDebugVars:            true,
		PanelDockRight:             false,
		DefaultShell:               "",
		TerminalPrompt:             "",
		TerminalFontWeight:         "normal",
		TerminalCursorStyle:        "bar",
		TerminalCursorBlink:        false,
		TerminalShellIntegration:   true,
		DiffStyle:                  "split",
		DiffIgnoreWhitespace:       false,
		InlineBlame:                true,
		GutterBlame:                false,
		GitAutoFetch:               true,
		GitAutoFetchIntervalSec:    180,
		GitGroupByDir:              true,
		GitFavoriteBranches:        map[string][]string{},
		UsagesGroupByDir:           true,
		MCPMode:                    "Ask",
		AI:                         DefaultAISettings(),
		Plugins:                    DefaultPluginSettings(),
		FollowAgent:                true,
		DisabledModules:            map[string]bool{},
		KeymapPreset:               "idea",
		KeymapOverrides:            map[string]string{},
		LSPServers:                 map[string]LSPServerSetting{},
		GoplsMemoryProfile:         "balanced",
		GoplsBgHibernateSec:        300,
		GoplsStaticcheck:           false,
		GoplsCompositeLiteralTypes: false,
		WorkspaceScopedDirs:        map[string][]string{},
	}
}

// DefaultMCPPort is the default localhost port for Gode's global multi-window
// MCP Streamable HTTP (/mcp) and SSE (/sse) gateway (mirroring IDEA's fixed MCP port).
const DefaultMCPPort = 64345

// EffectiveMCPPort returns the configured localhost port for Gode's global MCP
// HTTP/SSE gateway, or 0 when explicitly disabled (MCPPort < 0).
func (s Settings) EffectiveMCPPort() int {
	if s.MCPPort < 0 {
		return 0
	}
	if s.MCPPort == 0 {
		return DefaultMCPPort
	}
	if s.MCPPort < 1024 || s.MCPPort > 65535 {
		return DefaultMCPPort
	}
	return s.MCPPort
}

// EffectiveGitAutoFetchIntervalSec returns the normalized background auto-fetch
// interval in seconds (default 180s = 3 minutes, clamped to [30s, 3600s]).
func (s Settings) EffectiveGitAutoFetchIntervalSec() int {
	sec := s.GitAutoFetchIntervalSec
	if sec <= 0 {
		return 180
	}
	if sec < 30 {
		return 30
	}
	if sec > 3600 {
		return 3600
	}
	return sec
}

// EffectiveGitPullStrategy returns the normalized Git pull strategy:
// "ask", "merge", "rebase", or "ff-only" (defaulting to "ask").
func (s Settings) EffectiveGitPullStrategy() string {
	switch strings.ToLower(strings.TrimSpace(s.GitPullStrategy)) {
	case "merge":
		return "merge"
	case "rebase":
		return "rebase"
	case "ff-only":
		return "ff-only"
	case "ask":
		return "ask"
	default:
		return "ask"
	}
}

// EffectiveTheme resolves the concrete theme ID to render based on ThemeMode,
// LightTheme, DarkTheme, legacy Theme, and the OS dark-mode flag.
func (s Settings) EffectiveTheme(systemDark bool) string {
	lightID := strings.TrimSpace(s.LightTheme)
	if lightID == "" {
		lightID = string(theme.Light)
	}
	darkID := strings.TrimSpace(s.DarkTheme)
	if darkID == "" {
		darkID = string(theme.Dark)
	}

	switch strings.ToLower(strings.TrimSpace(s.ThemeMode)) {
	case "light":
		return lightID
	case "dark":
		return darkID
	case "system":
		if systemDark {
			return darkID
		}
		return lightID
	default:
		// Legacy struct constructed directly with Theme set and empty ThemeMode.
		if legacy := strings.TrimSpace(string(s.Theme)); legacy != "" && legacy != string(theme.System) {
			return legacy
		}
		if systemDark {
			return darkID
		}
		return lightID
	}
}

// ModuleEnabled reports whether the named optional module (e.g. "git", "terminal",
// "lsp", "debug", "mcp") is enabled. Missing keys default to enabled (true).
func (s Settings) ModuleEnabled(name string) bool {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" || len(s.DisabledModules) == 0 {
		return true
	}
	return !s.DisabledModules[key]
}

// SetModuleEnabled enables or disables the named module cleanly without leaving
// redundant false entries in DisabledModules.
func (s *Settings) SetModuleEnabled(name string, enabled bool) {
	if s == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return
	}
	if enabled {
		delete(s.DisabledModules, key)
		return
	}
	if s.DisabledModules == nil {
		s.DisabledModules = map[string]bool{}
	}
	s.DisabledModules[key] = true
}

// DefaultPath returns ~/.config/gode/settings.json.
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "gode-settings.json")
	}
	return filepath.Join(home, ".config", "gode", "settings.json")
}

// Load reads settings from path, filling missing fields from Default() and
// seamlessly migrating legacy theme settings into ThemeMode/LightTheme/DarkTheme.
func Load(path string) Settings {
	cfg := Default()
	if path == "" {
		path = DefaultPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}

	// Clear ThemeMode & AutoSaveMode temporarily before unmarshal so legacy configs
	// that only stored `theme` or `auto_save: true` migrate cleanly.
	cfg.ThemeMode = ""
	cfg.AutoSaveMode = ""
	_ = json.Unmarshal(data, &cfg)

	if cfg.AutoSaveMode == "" {
		if cfg.AutoSave {
			cfg.AutoSaveMode = "afterDelay"
		} else {
			cfg.AutoSaveMode = "off"
		}
	}
	switch cfg.AutoSaveMode {
	case "off", "afterDelay", "onFocusChange":
	default:
		cfg.AutoSaveMode = "off"
	}
	cfg.AutoSave = cfg.AutoSaveMode != "off"
	if cfg.AutoSaveDelayMs < 200 || cfg.AutoSaveDelayMs > 30000 {
		cfg.AutoSaveDelayMs = 1000
	}

	if cfg.Theme == "" {
		cfg.Theme = theme.Dark
	}
	if cfg.ThemeMode == "" {
		switch cfg.Theme {
		case theme.System:
			cfg.ThemeMode = "system"
		default:
			if meta, ok := theme.LookupTheme(string(cfg.Theme)); ok {
				if meta.Dark {
					cfg.ThemeMode = "dark"
					if cfg.DarkTheme == string(theme.Dark) {
						cfg.DarkTheme = meta.ID
					}
				} else {
					cfg.ThemeMode = "light"
					if cfg.LightTheme == string(theme.Light) {
						cfg.LightTheme = meta.ID
					}
				}
			} else {
				cfg.ThemeMode = "system"
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(cfg.ThemeMode)) {
	case "system", "light", "dark":
		cfg.ThemeMode = strings.ToLower(strings.TrimSpace(cfg.ThemeMode))
	default:
		cfg.ThemeMode = "system"
	}
	if strings.TrimSpace(cfg.LightTheme) == "" {
		cfg.LightTheme = string(theme.Light)
	}
	if strings.TrimSpace(cfg.DarkTheme) == "" {
		cfg.DarkTheme = string(theme.Dark)
	}
	switch cfg.Locale {
	case "zh-Hans", "en":
	default:
		cfg.Locale = "zh-Hans"
	}
	if cfg.FontSize < 10 || cfg.FontSize > 24 {
		cfg.FontSize = 13
	}
	cfg.AI.ChatFontSize = cfg.AI.EffectiveChatFontSize()
	switch cfg.LineNumbers {
	case "on", "relative", "off":
	default:
		cfg.LineNumbers = "on"
	}
	switch cfg.CursorShape {
	case "bar", "block", "underline":
	default:
		cfg.CursorShape = "bar"
	}
	switch cfg.Whitespace {
	case "none", "selection", "all":
	default:
		cfg.Whitespace = "none"
	}
	if cfg.TabSize < 1 || cfg.TabSize > 16 {
		cfg.TabSize = 4
	}
	switch cfg.MarkdownDefaultMode {
	case "preview", "split", "source":
	default:
		cfg.MarkdownDefaultMode = "preview"
	}
	switch cfg.TerminalFontWeight {
	case "normal", "medium", "semibold":
	default:
		cfg.TerminalFontWeight = "normal"
	}
	switch cfg.TerminalCursorStyle {
	case "bar", "block", "underline":
	default:
		cfg.TerminalCursorStyle = "bar"
	}
	if cfg.KeymapPreset == "" {
		cfg.KeymapPreset = "idea"
	}
	if cfg.MCPMode == "" {
		cfg.MCPMode = "Ask"
	}
	switch cfg.DiffStyle {
	case "split", "inline", "unified":
	default:
		cfg.DiffStyle = "split"
	}
	switch strings.ToLower(strings.TrimSpace(cfg.GitBranchSort)) {
	case "name", "recent":
		cfg.GitBranchSort = strings.ToLower(strings.TrimSpace(cfg.GitBranchSort))
	default:
		cfg.GitBranchSort = "recent"
	}
	if strings.TrimSpace(cfg.GitPullStrategy) != "" {
		cfg.GitPullStrategy = cfg.EffectiveGitPullStrategy()
	}
	if cfg.KeymapOverrides == nil {
		cfg.KeymapOverrides = map[string]string{}
	}
	if cfg.LSPServers == nil {
		cfg.LSPServers = map[string]LSPServerSetting{}
	}
	if cfg.WorkspaceScopedDirs == nil {
		cfg.WorkspaceScopedDirs = map[string][]string{}
	}
	if cfg.GitFavoriteBranches == nil {
		cfg.GitFavoriteBranches = map[string][]string{}
	}
	cfg.GoplsMemoryProfile = cfg.EffectiveGoplsMemoryProfile()
	if cfg.Formatters == nil {
		cfg.Formatters = map[string]string{}
	}
	if cfg.DisabledModules == nil {
		cfg.DisabledModules = map[string]bool{}
	}
	if cfg.Plugins.Disabled == nil {
		cfg.Plugins.Disabled = map[string]bool{}
	}
	if cfg.Plugins.Configs == nil {
		cfg.Plugins.Configs = map[string]map[string]string{}
	}
	if cfg.Plugins.SecretRefs == nil {
		cfg.Plugins.SecretRefs = map[string]map[string]string{}
	}
	if cfg.Plugins.DefaultWorkflowMode == "" {
		cfg.Plugins.DefaultWorkflowMode = "branch"
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Plugins.RendererPreference)) {
	case "native", "webview":
		cfg.Plugins.RendererPreference = strings.ToLower(strings.TrimSpace(cfg.Plugins.RendererPreference))
	default:
		cfg.Plugins.RendererPreference = ""
	}
	if len(cfg.Plugins.RendererOverrides) > 0 {
		clean := make(map[string]string, len(cfg.Plugins.RendererOverrides))
		for k, v := range cfg.Plugins.RendererOverrides {
			v = strings.ToLower(strings.TrimSpace(v))
			if k != "" && (v == "native" || v == "webview") {
				clean[k] = v
			}
		}
		cfg.Plugins.RendererOverrides = clean
	}
	if len(cfg.Plugins.Registries) == 0 {
		cfg.Plugins.Registries = DefaultPluginSettings().Registries
	}
	if len(cfg.RecentWorkspaces) > 0 {
		filtered := cfg.RecentWorkspaces[:0]
		for _, item := range cfg.RecentWorkspaces {
			if !IsUnsafeWorkspaceDir(item) {
				filtered = append(filtered, filepath.Clean(item))
			}
		}
		cfg.RecentWorkspaces = filtered
	}
	return cfg
}

// EffectiveMarkdownMode maps MarkdownDefaultMode to UI mode index:
// 0 = Source, 1 = Preview, 2 = Split.
func (s Settings) EffectiveMarkdownMode() int {
	switch strings.ToLower(strings.TrimSpace(s.MarkdownDefaultMode)) {
	case "source":
		return 0
	case "split":
		return 2
	default:
		return 1
	}
}

// EffectiveAutoSaveMode returns the normalized auto-save strategy:
// "off", "afterDelay", or "onFocusChange".
func (s Settings) EffectiveAutoSaveMode() string {
	switch strings.TrimSpace(s.AutoSaveMode) {
	case "afterDelay", "onFocusChange", "off":
		return strings.TrimSpace(s.AutoSaveMode)
	default:
		if s.AutoSave {
			return "afterDelay"
		}
		return "off"
	}
}

// EffectiveAutoSaveDelayMs returns a safe debounce delay in milliseconds.
func (s Settings) EffectiveAutoSaveDelayMs() int {
	if s.AutoSaveDelayMs >= 200 && s.AutoSaveDelayMs <= 30000 {
		return s.AutoSaveDelayMs
	}
	return 1000
}

// FormatterFor returns the configured formatter ID for langGroup ("go", "web",
// "python", "rust", "java"), defaulting to "auto".
func (s Settings) FormatterFor(langGroup string) string {
	if s.Formatters == nil {
		return "auto"
	}
	v := strings.TrimSpace(s.Formatters[strings.ToLower(strings.TrimSpace(langGroup))])
	if v == "" {
		return "auto"
	}
	return v
}

// SetFormatter updates the formatter ID for langGroup, removing the key when set to "auto".
func (s *Settings) SetFormatter(langGroup, tool string) {
	if s == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(langGroup))
	if key == "" {
		return
	}
	val := strings.TrimSpace(tool)
	if val == "" || strings.EqualFold(val, "auto") {
		delete(s.Formatters, key)
		return
	}
	if s.Formatters == nil {
		s.Formatters = map[string]string{}
	}
	s.Formatters[key] = val
}

// IsUnsafeWorkspaceDir reports whether dir is a filesystem root or OS bundle
// directory that should never be auto-opened or remembered as a workspace.
func IsUnsafeWorkspaceDir(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return true
	}
	clean := filepath.Clean(dir)
	if filepath.Dir(clean) == clean {
		return true
	}
	slash := filepath.ToSlash(clean)
	if strings.Contains(slash, ".app/Contents") {
		return true
	}
	switch slash {
	case "/Applications", "/System", "/Library", "/Volumes", "/private", "/usr", "/bin", "/sbin", "/var", "/etc", "/dev":
		return true
	}
	return false
}

// writeFileAtomic writes data to a uniquely named temporary file in the same
// directory, syncs it to disk, closes it, and atomically renames it over path.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	_ = tmp.Chmod(perm)
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := filereplace.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

var settingsSaveMu sync.Mutex

// ErrManagedMCPVersionConflict indicates an optimistic-concurrency revision or
// identity collision while updating AI.ManagedMCPServers in settings.json.
var ErrManagedMCPVersionConflict = errors.New("managed MCP server version conflict")

var managedMCPCatalogVersion atomic.Uint64

// CurrentManagedMCPCatalogVersion returns the process-wide monotonic version
// incremented on every successful managed MCP catalog write.
func CurrentManagedMCPCatalogVersion() uint64 {
	return managedMCPCatalogVersion.Load()
}

// ManagedMCPPullUpdate describes one atomic reverse-pull update to an existing
// managed MCP server entry, guarded by ExpectedRev.
type ManagedMCPPullUpdate struct {
	ID          string
	ExpectedRev int64
	Spec        mcpconfig.ServerSpec
	Provenance  *mcpconfig.Provenance
}

var (
	knownSettingsKeysOnce sync.Once
	knownSettingsJSONKeys map[string]bool
	knownAISettingsKeys   map[string]bool
)

func initKnownSettingsJSONKeys() {
	knownSettingsKeysOnce.Do(func() {
		knownSettingsJSONKeys = collectStructJSONKeys(reflect.TypeOf(Settings{}))
		knownAISettingsKeys = collectStructJSONKeys(reflect.TypeOf(AIAgentSettings{}))
	})
}

func collectStructJSONKeys(t reflect.Type) map[string]bool {
	keys := map[string]bool{}
	var walk func(rt reflect.Type)
	walk = func(rt reflect.Type) {
		for rt.Kind() == reflect.Ptr {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct {
			return
		}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if f.PkgPath != "" {
				continue
			}
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			if f.Anonymous && name == "" {
				walk(f.Type)
				continue
			}
			if name == "" {
				name = f.Name
			}
			keys[name] = true
		}
	}
	walk(t)
	return keys
}

func normalizeSettingsPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return DefaultPath()
	}
	return trimmed
}

func cloneManagedMCPServers(servers []mcpconfig.ManagedServer) []mcpconfig.ManagedServer {
	if len(servers) == 0 {
		return nil
	}
	out := make([]mcpconfig.ManagedServer, len(servers))
	for i, srv := range servers {
		out[i] = srv.Clone()
	}
	return out
}

type settingsRawDocument struct {
	root    map[string]json.RawMessage
	aiMap   map[string]json.RawMessage
	managed []mcpconfig.ManagedServer
	existed bool
	perm    os.FileMode
}

// readSettingsRawDocumentLocked reads settings.json strictly while preserving all
// unknown top-level and ai.* JSON fields. Unlike Load, it NEVER falls back to defaults
// on corrupt JSON or type-decode errors in "ai" / "ai.managed_mcp_servers".
// Caller MUST hold settingsSaveMu.
func readSettingsRawDocumentLocked(cfgPath string) (settingsRawDocument, error) {
	doc := settingsRawDocument{
		root:  map[string]json.RawMessage{},
		aiMap: map[string]json.RawMessage{},
		perm:  0o644,
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return doc, nil
		}
		return doc, fmt.Errorf("read existing settings %s: %w", cfgPath, err)
	}
	if info, statErr := os.Stat(cfgPath); statErr == nil && info.Mode().Perm() != 0 {
		doc.perm = info.Mode().Perm()
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return doc, nil
	}

	var root map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return doc, fmt.Errorf("read existing settings %s: %w", cfgPath, err)
	}
	if root == nil {
		return doc, fmt.Errorf("read existing settings %s: root must be a JSON object", cfgPath)
	}
	doc.root = root
	doc.existed = true

	if rawAI, hasAI := root["ai"]; hasAI && len(bytes.TrimSpace(rawAI)) > 0 {
		trimmedAI := bytes.TrimSpace(rawAI)
		if bytes.Equal(trimmedAI, []byte("null")) {
			return doc, fmt.Errorf("read existing settings %s: field \"ai\" must be a JSON object", cfgPath)
		}
		var aiMap map[string]json.RawMessage
		if err := json.Unmarshal(trimmedAI, &aiMap); err != nil {
			return doc, fmt.Errorf("read existing settings %s: decode \"ai\": %w", cfgPath, err)
		}
		if aiMap == nil {
			return doc, fmt.Errorf("read existing settings %s: field \"ai\" must be a JSON object", cfgPath)
		}
		doc.aiMap = aiMap

		if rawManaged, hasManaged := aiMap["managed_mcp_servers"]; hasManaged {
			trimmedManaged := bytes.TrimSpace(rawManaged)
			if len(trimmedManaged) > 0 && !bytes.Equal(trimmedManaged, []byte("null")) {
				var managed []mcpconfig.ManagedServer
				if err := json.Unmarshal(trimmedManaged, &managed); err != nil {
					return doc, fmt.Errorf("read existing settings %s: decode \"ai.managed_mcp_servers\": %w", cfgPath, err)
				}
				doc.managed = managed
			}
		}
	}
	return doc, nil
}

// writeSettingsManagedRawLocked patches ONLY ai.managed_mcp_servers inside doc and
// writes atomically while preserving every other top-level and ai.* JSON field.
// Caller MUST hold settingsSaveMu.
func writeSettingsManagedRawLocked(cfgPath string, doc settingsRawDocument, servers []mcpconfig.ManagedServer) error {
	if doc.root == nil {
		doc.root = map[string]json.RawMessage{}
	}
	if doc.aiMap == nil {
		doc.aiMap = map[string]json.RawMessage{}
	}
	if len(servers) == 0 {
		delete(doc.aiMap, "managed_mcp_servers")
	} else {
		rawManaged, err := json.Marshal(servers)
		if err != nil {
			return fmt.Errorf("marshal managed_mcp_servers: %w", err)
		}
		doc.aiMap["managed_mcp_servers"] = rawManaged
	}
	if len(doc.aiMap) == 0 {
		delete(doc.root, "ai")
	} else {
		rawAI, err := json.Marshal(doc.aiMap)
		if err != nil {
			return fmt.Errorf("marshal ai settings: %w", err)
		}
		doc.root["ai"] = rawAI
	}
	out, err := json.MarshalIndent(doc.root, "", "  ")
	if err != nil {
		return err
	}
	perm := doc.perm
	if perm == 0 {
		perm = 0o644
	}
	return writeFileAtomic(cfgPath, append(out, '\n'), perm)
}

// ValidateManagedMCPServersForPersistence ensures no managed MCP server with an
// invalid spec, internal Gode gateway leak, or raw plaintext credential is ever
// written to 0644 settings.json. Returned errors never contain plaintext secrets.
func ValidateManagedMCPServersForPersistence(servers []mcpconfig.ManagedServer) error {
	for i, srv := range servers {
		label := strings.TrimSpace(srv.Name)
		if label == "" {
			label = strings.TrimSpace(srv.ID)
		}
		if label == "" {
			label = fmt.Sprintf("#%d", i+1)
		}
		if leaks := mcpconfig.IsInternalGatewayLeak(srv.ServerSpec); len(leaks) > 0 {
			return fmt.Errorf("managed MCP server %q cannot persist Gode internal gateway reference (%s: %s)", label, leaks[0].Field, leaks[0].Reason)
		}
		if issues := mcpconfig.AuditCredentials(srv.ServerSpec); len(issues) > 0 {
			return fmt.Errorf("managed MCP server %q cannot persist plaintext credentials in settings.json (%s: %s)", label, issues[0].Field, issues[0].Reason)
		}
		if err := mcpconfig.ValidateServerSpec(srv.ServerSpec); err != nil {
			return fmt.Errorf("managed MCP server %q: %w", label, err)
		}
	}
	return nil
}

// UpsertManagedMCPServer atomically inserts (expectedRev == 0) or updates
// (expectedRev > 0) one managed MCP server record in settings.json under settingsSaveMu.
// Concurrent inserts of distinct servers from sibling windows both survive on disk;
// stale edits fail loudly with ErrManagedMCPVersionConflict.
func UpsertManagedMCPServer(cfgPath string, srv mcpconfig.ManagedServer, expectedRev int64) ([]mcpconfig.ManagedServer, uint64, error) {
	if expectedRev < 0 {
		return nil, 0, fmt.Errorf("%w: negative expected revision %d", ErrManagedMCPVersionConflict, expectedRev)
	}
	if err := ValidateManagedMCPServersForPersistence([]mcpconfig.ManagedServer{srv}); err != nil {
		return nil, 0, err
	}
	candidate := srv.Clone()
	candidate.ID = strings.TrimSpace(candidate.ID)
	if candidate.ID == "" {
		return nil, 0, fmt.Errorf("managed MCP server ID is empty")
	}
	candidate.Name = strings.TrimSpace(candidate.Name)
	cfgPath = normalizeSettingsPath(cfgPath)

	settingsSaveMu.Lock()
	defer settingsSaveMu.Unlock()

	doc, err := readSettingsRawDocumentLocked(cfgPath)
	if err != nil {
		return nil, 0, err
	}
	merged := cloneManagedMCPServers(doc.managed)

	if expectedRev == 0 {
		for _, existing := range merged {
			if strings.TrimSpace(existing.ID) == candidate.ID {
				return nil, 0, fmt.Errorf("%w: managed MCP server %q already exists (current rev %d)", ErrManagedMCPVersionConflict, candidate.ID, existing.ManagedRev)
			}
			if strings.TrimSpace(existing.Name) == candidate.Name {
				return nil, 0, fmt.Errorf("%w: managed MCP server name %q already exists", ErrManagedMCPVersionConflict, candidate.Name)
			}
		}
		if candidate.ManagedRev < 1 {
			candidate.ManagedRev = 1
		}
		merged = append(merged, candidate)
	} else {
		matchIdx := -1
		for i, existing := range merged {
			if strings.TrimSpace(existing.ID) == candidate.ID {
				matchIdx = i
				break
			}
		}
		if matchIdx < 0 {
			return nil, 0, fmt.Errorf("%w: managed MCP server %q not found on disk (expected rev %d)", ErrManagedMCPVersionConflict, candidate.ID, expectedRev)
		}
		if merged[matchIdx].ManagedRev != expectedRev {
			return nil, 0, fmt.Errorf("%w: managed MCP server %q revision mismatch (expected %d, disk %d)", ErrManagedMCPVersionConflict, candidate.ID, expectedRev, merged[matchIdx].ManagedRev)
		}
		for i, existing := range merged {
			if i == matchIdx {
				continue
			}
			if strings.TrimSpace(existing.Name) == candidate.Name {
				return nil, 0, fmt.Errorf("%w: managed MCP server name %q already exists", ErrManagedMCPVersionConflict, candidate.Name)
			}
		}
		candidate.ManagedRev = expectedRev + 1
		merged[matchIdx] = candidate
	}

	if err := ValidateManagedMCPServersForPersistence(merged); err != nil {
		return nil, 0, err
	}
	if err := writeSettingsManagedRawLocked(cfgPath, doc, merged); err != nil {
		return nil, 0, err
	}
	ver := managedMCPCatalogVersion.Add(1)
	return cloneManagedMCPServers(merged), ver, nil
}

// DeleteManagedMCPServer atomically removes a single managed MCP server by ID under
// settingsSaveMu, checking expectedRev when > 0 and preserving all sibling records
// and unknown JSON fields.
func DeleteManagedMCPServer(cfgPath, id string, expectedRev int64) ([]mcpconfig.ManagedServer, uint64, error) {
	if expectedRev < 0 {
		return nil, 0, fmt.Errorf("%w: negative expected revision %d", ErrManagedMCPVersionConflict, expectedRev)
	}
	targetID := strings.TrimSpace(id)
	if targetID == "" {
		return nil, 0, fmt.Errorf("managed MCP server ID is empty")
	}
	cfgPath = normalizeSettingsPath(cfgPath)

	settingsSaveMu.Lock()
	defer settingsSaveMu.Unlock()

	doc, err := readSettingsRawDocumentLocked(cfgPath)
	if err != nil {
		return nil, 0, err
	}
	merged := cloneManagedMCPServers(doc.managed)

	matchIdx := -1
	for i, existing := range merged {
		if strings.TrimSpace(existing.ID) == targetID {
			matchIdx = i
			break
		}
	}
	if matchIdx < 0 {
		if expectedRev > 0 {
			return nil, 0, fmt.Errorf("%w: managed MCP server %q not found on disk (expected rev %d)", ErrManagedMCPVersionConflict, targetID, expectedRev)
		}
		return cloneManagedMCPServers(merged), CurrentManagedMCPCatalogVersion(), nil
	}
	if expectedRev > 0 && merged[matchIdx].ManagedRev != expectedRev {
		return nil, 0, fmt.Errorf("%w: managed MCP server %q revision mismatch (expected %d, disk %d)", ErrManagedMCPVersionConflict, targetID, expectedRev, merged[matchIdx].ManagedRev)
	}

	merged = append(merged[:matchIdx], merged[matchIdx+1:]...)
	if err := writeSettingsManagedRawLocked(cfgPath, doc, merged); err != nil {
		return nil, 0, err
	}
	ver := managedMCPCatalogVersion.Add(1)
	return cloneManagedMCPServers(merged), ver, nil
}

// ApplyPulledManagedMCPServers atomically applies reverse-pulled server updates
// against fresh on-disk records under settingsSaveMu. All ExpectedRev checks and
// credential/spec validations must succeed before anything is written to disk.
func ApplyPulledManagedMCPServers(cfgPath string, updates []ManagedMCPPullUpdate) ([]mcpconfig.ManagedServer, uint64, error) {
	cfgPath = normalizeSettingsPath(cfgPath)

	seenUpdateIDs := make(map[string]bool, len(updates))
	for _, upd := range updates {
		uid := strings.TrimSpace(upd.ID)
		if uid == "" {
			return nil, 0, fmt.Errorf("managed MCP pull update has empty ID")
		}
		if seenUpdateIDs[uid] {
			return nil, 0, fmt.Errorf("duplicate managed MCP pull update for ID %q", uid)
		}
		seenUpdateIDs[uid] = true
	}

	settingsSaveMu.Lock()
	defer settingsSaveMu.Unlock()

	doc, err := readSettingsRawDocumentLocked(cfgPath)
	if err != nil {
		return nil, 0, err
	}
	merged := cloneManagedMCPServers(doc.managed)
	if len(updates) == 0 {
		return cloneManagedMCPServers(merged), CurrentManagedMCPCatalogVersion(), nil
	}

	byID := make(map[string]int, len(merged))
	for i, existing := range merged {
		byID[strings.TrimSpace(existing.ID)] = i
	}

	for _, upd := range updates {
		uid := strings.TrimSpace(upd.ID)
		idx, ok := byID[uid]
		if !ok {
			return nil, 0, fmt.Errorf("%w: managed MCP server %q not found on disk", ErrManagedMCPVersionConflict, uid)
		}
		if merged[idx].ManagedRev != upd.ExpectedRev {
			return nil, 0, fmt.Errorf("%w: managed MCP server %q revision mismatch (expected %d, disk %d)", ErrManagedMCPVersionConflict, uid, upd.ExpectedRev, merged[idx].ManagedRev)
		}
		next := merged[idx].Clone()
		nextSpec := upd.Spec.Clone()
		if strings.TrimSpace(nextSpec.Name) == "" {
			nextSpec.Name = next.Name
		}
		next.ServerSpec = nextSpec
		if err := ValidateManagedMCPServersForPersistence([]mcpconfig.ManagedServer{next}); err != nil {
			return nil, 0, err
		}
		if upd.Provenance != nil {
			next.Provenance = upd.Provenance.Clone()
		}
		next.ManagedRev = upd.ExpectedRev + 1
		merged[idx] = next
	}

	seenNames := make(map[string]string, len(merged))
	for _, srv := range merged {
		name := strings.TrimSpace(srv.Name)
		if prevID, dup := seenNames[name]; dup && prevID != srv.ID {
			return nil, 0, fmt.Errorf("%w: managed MCP server name %q collides with %q", ErrManagedMCPVersionConflict, name, prevID)
		}
		seenNames[name] = srv.ID
	}

	if err := ValidateManagedMCPServersForPersistence(merged); err != nil {
		return nil, 0, err
	}
	if err := writeSettingsManagedRawLocked(cfgPath, doc, merged); err != nil {
		return nil, 0, err
	}
	ver := managedMCPCatalogVersion.Add(1)
	return cloneManagedMCPServers(merged), ver, nil
}

// SaveManagedMCPServers validates servers for secret-free persistence, strictly reads
// the latest settings.json from disk under settingsSaveMu, updates ONLY
// ai.managed_mcp_servers (preserving all other preferences and unknown JSON fields
// saved by sibling windows), and atomically writes the result.
func SaveManagedMCPServers(cfgPath string, servers []mcpconfig.ManagedServer) error {
	if err := ValidateManagedMCPServersForPersistence(servers); err != nil {
		return err
	}
	cfgPath = normalizeSettingsPath(cfgPath)

	settingsSaveMu.Lock()
	defer settingsSaveMu.Unlock()

	doc, err := readSettingsRawDocumentLocked(cfgPath)
	if err != nil {
		return err
	}
	cloned := cloneManagedMCPServers(servers)
	if err := writeSettingsManagedRawLocked(cfgPath, doc, cloned); err != nil {
		return err
	}
	managedMCPCatalogVersion.Add(1)
	return nil
}

// SavePreservingManagedMCP writes ordinary Settings preferences atomically under
// settingsSaveMu while splicing the latest on-disk ai.managed_mcp_servers and
// preserving all unknown top-level and ai.* JSON fields. Ordinary preference saves
// can never clobber concurrent managed MCP catalog edits.
func SavePreservingManagedMCP(path string, cfg Settings) error {
	initKnownSettingsJSONKeys()
	path = normalizeSettingsPath(path)

	settingsSaveMu.Lock()
	defer settingsSaveMu.Unlock()

	doc, err := readSettingsRawDocumentLocked(path)
	if err != nil {
		return err
	}
	if !doc.existed && len(cfg.AI.ManagedMCPServers) > 0 {
		if err := ValidateManagedMCPServersForPersistence(cfg.AI.ManagedMCPServers); err != nil {
			return err
		}
	}

	if cfg.AutoSaveMode == "" {
		if cfg.AutoSave {
			cfg.AutoSaveMode = "afterDelay"
		} else {
			cfg.AutoSaveMode = "off"
		}
	} else {
		cfg.AutoSave = cfg.EffectiveAutoSaveMode() != "off"
	}

	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	var cfgRoot map[string]json.RawMessage
	if err := json.Unmarshal(cfgBytes, &cfgRoot); err != nil {
		return err
	}
	if cfgRoot == nil {
		cfgRoot = map[string]json.RawMessage{}
	}

	// Preserve any unknown/unmodeled top-level fields from disk.
	for k, v := range doc.root {
		if !knownSettingsJSONKeys[k] {
			cfgRoot[k] = v
		}
	}

	// Merge "ai": preserve unknown ai.* fields and splice latest on-disk managed_mcp_servers.
	cfgAIMap := map[string]json.RawMessage{}
	if rawAI, ok := cfgRoot["ai"]; ok && len(bytes.TrimSpace(rawAI)) > 0 && !bytes.Equal(bytes.TrimSpace(rawAI), []byte("null")) {
		if err := json.Unmarshal(rawAI, &cfgAIMap); err != nil {
			return err
		}
	}
	for k, v := range doc.aiMap {
		if !knownAISettingsKeys[k] {
			cfgAIMap[k] = v
		}
	}
	if doc.existed {
		if rawDiskManaged, hasDiskManaged := doc.aiMap["managed_mcp_servers"]; hasDiskManaged && len(doc.managed) > 0 {
			cfgAIMap["managed_mcp_servers"] = rawDiskManaged
		} else {
			delete(cfgAIMap, "managed_mcp_servers")
		}
	}
	if len(cfgAIMap) == 0 {
		delete(cfgRoot, "ai")
	} else {
		rawAI, err := json.Marshal(cfgAIMap)
		if err != nil {
			return err
		}
		cfgRoot["ai"] = rawAI
	}

	out, err := json.MarshalIndent(cfgRoot, "", "  ")
	if err != nil {
		return err
	}
	perm := doc.perm
	if perm == 0 {
		perm = 0o644
	}
	return writeFileAtomic(path, append(out, '\n'), perm)
}

// Save writes settings atomically to path using temp-file + fsync + rename.
func Save(path string, cfg Settings) error {
	if len(cfg.AI.ManagedMCPServers) > 0 {
		if err := ValidateManagedMCPServersForPersistence(cfg.AI.ManagedMCPServers); err != nil {
			return err
		}
	}
	settingsSaveMu.Lock()
	defer settingsSaveMu.Unlock()
	return saveUnlocked(path, cfg)
}

func saveUnlocked(path string, cfg Settings) error {
	if path == "" {
		path = DefaultPath()
	}
	if cfg.AutoSaveMode == "" {
		if cfg.AutoSave {
			cfg.AutoSaveMode = "afterDelay"
		} else {
			cfg.AutoSaveMode = "off"
		}
	} else {
		cfg.AutoSave = cfg.EffectiveAutoSaveMode() != "off"
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'), 0o644)
}

// ForgetRecentWorkspace only rewrites recent_workspaces. Never replace the
// user's other settings with defaults if the file can't be read or decoded.
// An empty dir removes all recent entries.
func ForgetRecentWorkspace(path, dir string) ([]string, error) {
	if path == "" {
		path = DefaultPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, err
	}
	const key = "recent_workspaces"
	if settings[key] == nil {
		return nil, nil
	}
	var recent []string
	if err := json.Unmarshal(settings[key], &recent); err != nil {
		return nil, err
	}
	recent = slices.DeleteFunc(recent, func(item string) bool {
		return dir == "" || filepath.Clean(item) == filepath.Clean(dir)
	})
	if len(recent) == 0 {
		delete(settings, key)
	} else {
		settings[key], err = json.Marshal(recent)
		if err != nil {
			return nil, err
		}
	}
	data, err = json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return recent, writeFileAtomic(path, append(data, '\n'), info.Mode().Perm())
}

// RecordRecentWorkspace moves dir to the front of cfg.RecentWorkspaces (max 10).
func RecordRecentWorkspace(cfg *Settings, dir string) {
	if cfg == nil || dir == "" {
		return
	}
	abs, err := filepath.Abs(dir)
	if err == nil {
		dir = abs
	}
	dir = filepath.Clean(dir)
	if IsUnsafeWorkspaceDir(dir) {
		return
	}
	out := make([]string, 0, len(cfg.RecentWorkspaces)+1)
	out = append(out, dir)
	for _, item := range cfg.RecentWorkspaces {
		clean := filepath.Clean(item)
		if clean != "" && clean != dir {
			out = append(out, clean)
		}
		if len(out) >= 10 {
			break
		}
	}
	cfg.RecentWorkspaces = out
}

// EffectiveGoplsMemoryProfile returns the normalized gopls memory profile
// ("low", "balanced", "performance", or "unlimited").
func (s Settings) EffectiveGoplsMemoryProfile() string {
	switch strings.ToLower(strings.TrimSpace(s.GoplsMemoryProfile)) {
	case "low":
		return "low"
	case "performance":
		return "performance"
	case "unlimited", "off":
		return "unlimited"
	default:
		return "balanced"
	}
}

// EffectiveGoplsMemLimit maps GoplsMemoryProfile to a soft GOMEMLIMIT string.
func (s Settings) EffectiveGoplsMemLimit() string {
	switch s.EffectiveGoplsMemoryProfile() {
	case "low":
		return "768MiB"
	case "performance":
		return "2GiB"
	case "unlimited":
		return "off"
	default:
		return "1GiB"
	}
}

// EffectiveGoplsBgHibernateSec returns the background unfocused-window gopls
// auto-hibernation delay in seconds: 0 means disabled (stored as -1), unset (0)
// defaults to 300s (5 minutes), and positive values are clamped to [60, 3600].
func (s Settings) EffectiveGoplsBgHibernateSec() int {
	if s.GoplsBgHibernateSec < 0 {
		return 0
	}
	if s.GoplsBgHibernateSec == 0 {
		return 300
	}
	if s.GoplsBgHibernateSec < 60 {
		return 60
	}
	if s.GoplsBgHibernateSec > 3600 {
		return 3600
	}
	return s.GoplsBgHibernateSec
}

// EffectiveGoplsBgHibernateDuration returns the background auto-hibernate delay,
// or 0 when disabled.
func (s Settings) EffectiveGoplsBgHibernateDuration() time.Duration {
	sec := s.EffectiveGoplsBgHibernateSec()
	if sec <= 0 {
		return 0
	}
	return time.Duration(sec) * time.Second
}

// GoToolchainEnv returns non-empty Go toolchain environment overrides
// (GOPROXY, GOPRIVATE, GOROOT), or nil when none are configured.
func (s Settings) GoToolchainEnv() map[string]string {
	var env map[string]string
	set := func(key, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		if env == nil {
			env = make(map[string]string, 3)
		}
		env[key] = val
	}
	set("GOPROXY", s.GoProxy)
	set("GOPRIVATE", s.GoPrivate)
	set("GOROOT", s.GoRootOverride)
	return env
}

// MavenToolchainEnv returns non-empty Maven/Java toolchain environment
// overrides (JAVA_HOME), or nil when none are configured.
func (s Settings) MavenToolchainEnv() map[string]string {
	javaHome := strings.TrimSpace(s.JavaHomeOverride)
	if javaHome == "" {
		return nil
	}
	return map[string]string{
		"JAVA_HOME": javaHome,
	}
}

// ScopedDirsForWorkspace returns the configured scoped include directories for rootDir,
// or nil when full-repository indexing is active.
func (s Settings) ScopedDirsForWorkspace(rootDir string) []string {
	if len(s.WorkspaceScopedDirs) == 0 {
		return nil
	}
	clean := filepath.Clean(strings.TrimSpace(rootDir))
	if clean == "" || clean == "." {
		return nil
	}
	if dirs, ok := s.WorkspaceScopedDirs[clean]; ok && len(dirs) > 0 {
		return append([]string(nil), dirs...)
	}
	if abs, err := filepath.Abs(clean); err == nil {
		if dirs, ok := s.WorkspaceScopedDirs[filepath.Clean(abs)]; ok && len(dirs) > 0 {
			return append([]string(nil), dirs...)
		}
	}
	return nil
}

// SetScopedDirsForWorkspace stores (or clears when empty) scoped include directories for rootDir.
func (s *Settings) SetScopedDirsForWorkspace(rootDir string, dirs []string) {
	if s == nil {
		return
	}
	clean := filepath.Clean(strings.TrimSpace(rootDir))
	if clean == "" || clean == "." {
		return
	}
	if abs, err := filepath.Abs(clean); err == nil {
		clean = filepath.Clean(abs)
	}
	if s.WorkspaceScopedDirs == nil {
		s.WorkspaceScopedDirs = map[string][]string{}
	}
	var cleaned []string
	seen := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		d = strings.Trim(filepath.ToSlash(strings.TrimSpace(d)), "/")
		d = strings.TrimPrefix(d, "./")
		if d == "" || d == "." || strings.Contains(d, "..") || seen[d] {
			continue
		}
		seen[d] = true
		cleaned = append(cleaned, d)
	}
	if len(cleaned) == 0 {
		delete(s.WorkspaceScopedDirs, clean)
		return
	}
	sort.Strings(cleaned)
	s.WorkspaceScopedDirs[clean] = cleaned
}

// FavoriteBranchKey encodes a local or remote Git branch name for per-repo favorites storage.
func FavoriteBranchKey(name string, remote bool) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if remote {
		return "remote:" + name
	}
	return "local:" + name
}

func normalizeFavoriteRepoKey(repoRoot string) string {
	clean := filepath.Clean(strings.TrimSpace(repoRoot))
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

func (s Settings) favoriteBranchRepoKeys(repoRoot string) []string {
	clean := filepath.Clean(strings.TrimSpace(repoRoot))
	if clean == "" || clean == "." {
		return nil
	}
	var keys []string
	add := func(k string) {
		if k == "" || k == "." {
			return
		}
		for _, existing := range keys {
			if existing == k {
				return
			}
		}
		keys = append(keys, k)
	}
	add(normalizeFavoriteRepoKey(clean))
	if abs, err := filepath.Abs(clean); err == nil {
		add(filepath.Clean(abs))
	}
	add(clean)
	return keys
}

// FavoriteBranchSet returns the set of favorited branch keys ("local:<name>" / "remote:<name>")
// configured for repoRoot.
func (s Settings) FavoriteBranchSet(repoRoot string) map[string]bool {
	if len(s.GitFavoriteBranches) == 0 {
		return nil
	}
	var set map[string]bool
	for _, repoKey := range s.favoriteBranchRepoKeys(repoRoot) {
		list, ok := s.GitFavoriteBranches[repoKey]
		if !ok || len(list) == 0 {
			continue
		}
		if set == nil {
			set = make(map[string]bool, len(list))
		}
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			// Support legacy bare branch names gracefully as local branches.
			if !strings.HasPrefix(item, "local:") && !strings.HasPrefix(item, "remote:") {
				item = "local:" + item
			}
			set[item] = true
		}
	}
	return set
}

// IsFavoriteBranch reports whether (name, remote) is starred for repoRoot.
func (s Settings) IsFavoriteBranch(repoRoot, name string, remote bool) bool {
	key := FavoriteBranchKey(name, remote)
	if key == "" {
		return false
	}
	set := s.FavoriteBranchSet(repoRoot)
	return set[key]
}

// ToggleFavoriteBranch adds or removes (name, remote) from repoRoot's favorite branches
// and returns the resulting favorite state.
func (s *Settings) ToggleFavoriteBranch(repoRoot, name string, remote bool) bool {
	if s == nil {
		return false
	}
	repoKey := normalizeFavoriteRepoKey(repoRoot)
	branchKey := FavoriteBranchKey(name, remote)
	if repoKey == "" || branchKey == "" {
		return false
	}
	set := s.FavoriteBranchSet(repoRoot)
	if set == nil {
		set = map[string]bool{}
	}
	nowFav := !set[branchKey]
	if nowFav {
		set[branchKey] = true
	} else {
		delete(set, branchKey)
	}
	s.writeFavoriteBranchSet(repoRoot, repoKey, set)
	return nowFav
}

// RenameFavoriteBranch migrates a local branch's favorite flag when the branch is renamed.
func (s *Settings) RenameFavoriteBranch(repoRoot, oldName, newName string) {
	if s == nil {
		return
	}
	repoKey := normalizeFavoriteRepoKey(repoRoot)
	oldKey := FavoriteBranchKey(oldName, false)
	newKey := FavoriteBranchKey(newName, false)
	if repoKey == "" || oldKey == "" || newKey == "" || oldKey == newKey {
		return
	}
	set := s.FavoriteBranchSet(repoRoot)
	if !set[oldKey] {
		return
	}
	delete(set, oldKey)
	set[newKey] = true
	s.writeFavoriteBranchSet(repoRoot, repoKey, set)
}

// RemoveFavoriteBranch removes (name, remote) from repoRoot's favorite branches if present.
func (s *Settings) RemoveFavoriteBranch(repoRoot, name string, remote bool) {
	if s == nil {
		return
	}
	repoKey := normalizeFavoriteRepoKey(repoRoot)
	branchKey := FavoriteBranchKey(name, remote)
	if repoKey == "" || branchKey == "" {
		return
	}
	set := s.FavoriteBranchSet(repoRoot)
	if !set[branchKey] {
		return
	}
	delete(set, branchKey)
	s.writeFavoriteBranchSet(repoRoot, repoKey, set)
}

func (s *Settings) writeFavoriteBranchSet(rawRoot, canonicalKey string, set map[string]bool) {
	if s.GitFavoriteBranches == nil {
		s.GitFavoriteBranches = map[string][]string{}
	}
	// Clean any alias keys (e.g. non-symlink-resolved path) so only canonicalKey remains.
	for _, k := range s.favoriteBranchRepoKeys(rawRoot) {
		if k != canonicalKey {
			delete(s.GitFavoriteBranches, k)
		}
	}
	if len(set) == 0 {
		delete(s.GitFavoriteBranches, canonicalKey)
		return
	}
	list := make([]string, 0, len(set))
	for k := range set {
		list = append(list, k)
	}
	sort.Strings(list)
	s.GitFavoriteBranches[canonicalKey] = list
}

// BuildLSPConfigs merges built-in presets (Go, TypeScript/JS, Python, Rust, Java)
// with custom overrides and extra language definitions from Settings.LSPServers.
func (s Settings) BuildLSPConfigs() []lsp.ServerConfig {
	return s.BuildLSPConfigsForWorkspace("")
}

// BuildLSPConfigsForWorkspace merges built-in presets with user overrides and
// applies gopls memory profile, extra directory exclusions, and per-workspace
// scoped include directories for rootDir.
func (s Settings) BuildLSPConfigsForWorkspace(rootDir string) []lsp.ServerConfig {
	builtins := lsp.BuiltinServerConfigs(s.AutoModReadonly)
	byKey := make(map[string]lsp.ServerConfig, len(builtins)+len(s.LSPServers))
	order := make([]string, 0, len(builtins)+len(s.LSPServers))
	for _, cfg := range builtins {
		key := cfg.CanonicalKey()
		if key == "go" {
			cfg.MemoryLimit = s.EffectiveGoplsMemLimit()
			cfg.GoplsStaticcheck = s.GoplsStaticcheck
			cfg.GoplsCompositeLiteralTypes = s.GoplsCompositeLiteralTypes
			if len(s.GoplsExcludeDirs) > 0 {
				cfg.ExtraExcludeDirs = append([]string(nil), s.GoplsExcludeDirs...)
			}
			if scoped := s.ScopedDirsForWorkspace(rootDir); len(scoped) > 0 {
				cfg.ScopedDirs = scoped
			}
			if goEnv := s.GoToolchainEnv(); len(goEnv) > 0 {
				cfg.Env = goEnv
			}
		} else if key == "java" {
			if javaEnv := s.MavenToolchainEnv(); len(javaEnv) > 0 {
				cfg.Env = javaEnv
			}
		}
		byKey[key] = cfg
		order = append(order, key)
	}

	disabled := make(map[string]bool)
	extraKeys := make([]string, 0)
	for rawKey, ov := range s.LSPServers {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		if key == "" {
			continue
		}
		if ov.Enabled != nil && !*ov.Enabled {
			disabled[key] = true
			continue
		}
		cfg, exists := byKey[key]
		if !exists {
			cfg = lsp.ServerConfig{
				LanguageID:  key,
				LanguageIDs: []string{key},
			}
			extraKeys = append(extraKeys, key)
		}
		if strings.TrimSpace(ov.Command) != "" {
			cfg.Command = strings.TrimSpace(ov.Command)
			if strings.TrimSpace(ov.Name) == "" && (!exists || cfg.Name == "" || cfg.Name != filepath.Base(cfg.Command)) {
				cfg.Name = filepath.Base(cfg.Command)
			}
			// When overriding Command on a preset without explicit Args, reset preset-specific args
			// (unless user provided Args explicitly).
			if ov.Args != nil {
				cfg.Args = append([]string(nil), ov.Args...)
			} else if exists {
				cfg.Args = nil
			}
		} else if ov.Args != nil {
			cfg.Args = append([]string(nil), ov.Args...)
		}
		if strings.TrimSpace(ov.Name) != "" {
			cfg.Name = strings.TrimSpace(ov.Name)
		}
		if len(ov.LanguageIDs) > 0 {
			cfg.LanguageIDs = append([]string(nil), ov.LanguageIDs...)
		}
		if len(ov.Extensions) > 0 {
			exts := make([]string, 0, len(ov.Extensions))
			for _, ext := range ov.Extensions {
				ext = strings.ToLower(strings.TrimSpace(ext))
				if ext == "" {
					continue
				}
				if !strings.HasPrefix(ext, ".") {
					ext = "." + ext
				}
				exts = append(exts, ext)
			}
			cfg.Extensions = exts
		}
		if len(ov.RootMarkers) > 0 {
			cfg.RootMarkers = append([]string(nil), ov.RootMarkers...)
		}
		if ov.InitOptions != nil {
			cfg.InitOptions = ov.InitOptions
		}
		if ov.Settings != nil {
			cfg.Settings = ov.Settings
		}
		if cfg.Name == "" {
			cfg.Name = cfg.Command
		}
		if cfg.Command != "" {
			byKey[key] = cfg
		}
	}

	sort.Strings(extraKeys)
	order = append(order, extraKeys...)

	out := make([]lsp.ServerConfig, 0, len(order))
	for _, key := range order {
		if disabled[key] {
			continue
		}
		if cfg, ok := byKey[key]; ok && strings.TrimSpace(cfg.Command) != "" {
			out = append(out, cfg)
		}
	}
	return out
}
