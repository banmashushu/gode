package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gode/internal/lsp"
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
	UsagesGroupByDir        bool                `json:"usages_group_by_dir"`             // IDEA-style compacted directory tree in Find Usages panel

	// Passenger MCP (global local HTTP/SSE gateway + Unix socket IPC)
	MCPMode     string `json:"mcp_mode"`           // "Ask", "Auto", or "Deny"
	MCPPort     int    `json:"mcp_port,omitempty"` // Default 64345; -1 disables the HTTP/SSE gateway
	FollowAgent bool   `json:"follow_agent"`

	// Built-in AI Agent Sidebar (native Coding Agent)
	AI AIAgentSettings `json:"ai,omitempty"`

	// Modules (all enabled when key is absent or false)
	DisabledModules map[string]bool `json:"disabled_modules,omitempty"`

	// Keymap (preset + custom overrides, e.g. imported from GoLand/IDEA XML)
	KeymapPreset    string            `json:"keymap_preset"` // "idea", "winc", "vscode"
	KeymapOverrides map[string]string `json:"keymap_overrides,omitempty"`
	KeymapImportSrc string            `json:"keymap_import_src,omitempty"`

	// Workspace history for Winc Project Switcher
	RecentWorkspaces []string `json:"recent_workspaces,omitempty"`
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
	DefaultBackend          string             `json:"default_backend,omitempty"`          // "claude_cli", "acp:<id>", or preset ID
	DefaultMode             string             `json:"default_mode,omitempty"`             // "agent", "plan", "ask"
	DefaultApproval         string             `json:"default_approval,omitempty"`         // "review", "auto", "bypass", or "dontAsk"
	BackendModels           map[string]string  `json:"backend_models,omitempty"`           // last chosen model per CLI backend ID (e.g. "claude_cli", "acp:antigravity", "acp:codex-acp")
	AutoCollapseTreeOnSmall *bool              `json:"auto_collapse_tree_small,omitempty"` // nil defaults to true (< 1360px window width)
	Presets                 []AIProviderPreset `json:"presets,omitempty"`
	DisabledCLIs            map[string]bool    `json:"disabled_clis,omitempty"` // local CLI backend IDs explicitly disabled by user ("claude_cli" or "acp:<id>")
	CustomACPs              []CustomACPConfig  `json:"custom_acps,omitempty"`   // user-added ACP CLI commands
	FIMEnabled              bool               `json:"fim_enabled,omitempty"`   // editor AI ghost-text inline completion (uses direct API/Ollama preset)
	FIMPresetID             string             `json:"fim_preset_id,omitempty"` // optional preset ID for FIM (empty = first available direct preset)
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
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// Save writes settings atomically to path using temp-file + fsync + rename.
func Save(path string, cfg Settings) error {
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
