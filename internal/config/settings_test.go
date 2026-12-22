package config

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"gode/internal/lsp"
	"gode/internal/mcpconfig"
	"gode/internal/theme"
)

func TestForgetRecentWorkspacePreservesOtherFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	raw := []byte(`{"recent_workspaces":["one","two"],"future":{"key":"value"},"ai":{"generate_follow_ups":true}}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := ForgetRecentWorkspace(path, "one")
	if err != nil || !slices.Equal(got, []string{"two"}) {
		t.Fatalf("recent entries = %v, err = %v", got, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var settings struct{ Future map[string]string }
	if json.Unmarshal(data, &settings) != nil || settings.Future["key"] != "value" || !Load(path).AI.GenerateFollowUps {
		t.Fatal("lost an unrelated setting")
	}
	if Default().AI.GenerateFollowUps {
		t.Fatal("model follow-ups should require opt-in")
	}
}

func TestBuildLSPConfigsDefaultsIncludeBuiltins(t *testing.T) {
	cfg := Default()
	servers := cfg.BuildLSPConfigs()

	keys := make([]string, 0, len(servers))
	for _, s := range servers {
		keys = append(keys, s.CanonicalKey())
	}
	for _, want := range []string{"go", "typescript", "python", "rust", "java"} {
		if !slices.Contains(keys, want) {
			t.Fatalf("expected built-in LSP %q in %v", want, keys)
		}
	}
}

func TestBuildLSPConfigsCustomOverridesDisableAndPersistence(t *testing.T) {
	disabled := false
	enabled := true

	cfg := Default()
	cfg.LSPServers = map[string]LSPServerSetting{
		"java": {
			Enabled: &disabled,
		},
		"python": {
			Enabled: &enabled,
			Name:    "my-py-lsp",
			Command: "/opt/bin/pyright-langserver",
			Args:    []string{"--stdio"},
			Settings: map[string]any{
				"python": map[string]any{"analysis": map[string]any{"typeCheckingMode": "basic"}},
			},
		},
		"zig": {
			Enabled:    &enabled,
			Command:    "zls",
			Extensions: []string{"zig", ".zon"},
		},
	}

	path := filepath.Join(t.TempDir(), "settings.json")
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded := Load(path)
	servers := loaded.BuildLSPConfigs()

	byKey := map[string]struct {
		name string
		cmd  string
		args []string
		exts []string
	}{}
	for _, s := range servers {
		byKey[s.CanonicalKey()] = struct {
			name string
			cmd  string
			args []string
			exts []string
		}{s.Name, s.Command, s.Args, s.Extensions}
	}

	if _, ok := byKey["java"]; ok {
		t.Fatalf("expected java LSP to be disabled")
	}
	py, ok := byKey["python"]
	if !ok || py.name != "my-py-lsp" || py.cmd != "/opt/bin/pyright-langserver" || !slices.Equal(py.args, []string{"--stdio"}) {
		t.Fatalf("unexpected python override: %+v", py)
	}
	zig, ok := byKey["zig"]
	if !ok || zig.cmd != "zls" || !slices.Equal(zig.exts, []string{".zig", ".zon"}) {
		t.Fatalf("unexpected custom zig server: %+v", zig)
	}
}

func TestSettingsRoundTripAtomicAndThemeMigration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")

	// 1. Legacy JSON without theme_mode should migrate cleanly into dark + ember.
	if err := os.WriteFile(path, []byte(`{"theme":"ember","font_size":14}`), 0o644); err != nil {
		t.Fatalf("write legacy settings: %v", err)
	}
	legacy := Load(path)
	if legacy.Theme != theme.Ember {
		t.Fatalf("legacy.Theme = %q, want ember", legacy.Theme)
	}
	if legacy.ThemeMode != "dark" || legacy.DarkTheme != "ember" {
		t.Fatalf("legacy theme migration got mode=%q dark=%q, want dark/ember", legacy.ThemeMode, legacy.DarkTheme)
	}
	if got := legacy.EffectiveTheme(false); got != "ember" {
		t.Fatalf("EffectiveTheme(false) = %q, want ember", got)
	}
	if !legacy.HotExit || !legacy.RestoreLastWorkspace || !legacy.RememberWindowBounds || !legacy.TerminalShellIntegration {
		t.Fatalf("expected default-true flags to be enabled for legacy JSON")
	}
	if !legacy.ModuleEnabled("git") || !legacy.ModuleEnabled("terminal") || !legacy.ModuleEnabled("lsp") {
		t.Fatalf("expected all modules enabled by default")
	}

	// 2. Full settings round-trip including turning default-true flags OFF.
	cfg := Default()
	cfg.ThemeMode = "system"
	cfg.LightTheme = "paper"
	cfg.DarkTheme = "tokyo"
	cfg.Locale = "en"
	cfg.AutoSave = true
	cfg.HotExit = false
	cfg.RestoreLastWorkspace = false
	cfg.RememberWindowBounds = false
	cfg.FontThicken = false
	cfg.LineNumbers = "relative"
	cfg.CursorShape = "block"
	cfg.Whitespace = "selection"
	cfg.TabSize = 2
	cfg.InsertSpaces = true
	cfg.DiffStyle = "inline"
	cfg.DiffIgnoreWhitespace = true
	cfg.DefaultShell = "/opt/homebrew/bin/fish"
	cfg.TerminalPrompt = "❯ "
	cfg.TerminalFontWeight = "semibold"
	cfg.TerminalCursorStyle = "underline"
	cfg.TerminalCursorBlink = true
	cfg.TerminalShellIntegration = false
	cfg.SetModuleEnabled("git", false)

	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Verify atomic save left no temp files behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "settings.json" {
		t.Fatalf("unexpected files in dir after atomic Save: %v", entries)
	}

	got := Load(path)
	if got.EffectiveTheme(false) != "paper" || got.EffectiveTheme(true) != "tokyo" {
		t.Fatalf("EffectiveTheme system pair = (%q, %q), want (paper, tokyo)", got.EffectiveTheme(false), got.EffectiveTheme(true))
	}
	if got.Locale != "en" || !got.AutoSave || got.HotExit || got.RestoreLastWorkspace || got.RememberWindowBounds || got.FontThicken {
		t.Fatalf("unexpected bool/locale fields after reload: %+v", got)
	}
	if got.LineNumbers != "relative" || got.CursorShape != "block" || got.Whitespace != "selection" || got.TabSize != 2 || !got.InsertSpaces {
		t.Fatalf("unexpected editor fields after reload: %+v", got)
	}
	if got.DiffStyle != "inline" || !got.DiffIgnoreWhitespace {
		t.Fatalf("unexpected diff fields after reload: style=%q ignoreWS=%v", got.DiffStyle, got.DiffIgnoreWhitespace)
	}
	if got.DefaultShell != "/opt/homebrew/bin/fish" || got.TerminalPrompt != "❯ " || got.TerminalFontWeight != "semibold" || got.TerminalCursorStyle != "underline" || !got.TerminalCursorBlink || got.TerminalShellIntegration {
		t.Fatalf("unexpected terminal fields after reload: %+v", got)
	}
	if got.ModuleEnabled("git") || !got.ModuleEnabled("terminal") {
		t.Fatalf("unexpected ModuleEnabled state: git=%v terminal=%v", got.ModuleEnabled("git"), got.ModuleEnabled("terminal"))
	}
}

func TestSessionHotExitRoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()

	want := WorkspaceSession{
		OpenFiles:           []string{"main.go", "README.md"},
		ActiveFile:          "main.go",
		Cursors:             map[string]CursorPos{"main.go": {Line: 12, Col: 4}},
		UnsavedBuffers:      map[string]string{"main.go": "package main\n// unsaved hot exit"},
		WindowWidth:         1440,
		WindowHeight:        900,
		SidebarWidth:        260,
		TerminalHeight:      280,
		GitLogHeight:        240,
		GitLogOpen:          true,
		TerminalOpen:        true,
		TerminalDockedRight: true,
		SplitRightTabs:      []string{"README.md"},
		ActiveSplitTab:      "README.md",
	}
	if err := SaveSession(ws, want); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	got := LoadSession(ws)
	if got == nil {
		t.Fatalf("LoadSession returned nil")
	}
	if got.UnsavedBuffers["main.go"] != want.UnsavedBuffers["main.go"] {
		t.Fatalf("UnsavedBuffers mismatch: %+v", got.UnsavedBuffers)
	}
	if got.WindowWidth != 1440 || got.WindowHeight != 900 || got.TerminalHeight != 280 || got.GitLogHeight != 240 {
		t.Fatalf("unexpected bounds: %+v", got)
	}
	if !got.GitLogOpen || !got.TerminalOpen || !got.TerminalDockedRight || got.ActiveSplitTab != "README.md" {
		t.Fatalf("unexpected layout flags: %+v", got)
	}
}

func TestDetectProjectRunConfigsMultiLanguage(t *testing.T) {
	root := t.TempDir()

	// Go project with cmd/api
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cmd", "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cmd", "api", "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Node project with pnpm
	if err := os.WriteFile(filepath.Join(root, "pnpm-lock.yaml"), []byte("lockfileVersion: 9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"scripts":{"dev":"vite","build":"vite build","test":"vitest"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Rust project
	if err := os.WriteFile(filepath.Join(root, "Cargo.toml"), []byte("[package]\nname = \"demo\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Python project with uv
	if err := os.WriteFile(filepath.Join(root, "uv.lock"), []byte("version = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pyproject.toml"), []byte("[project]\nname = \"demo\"\n[project.scripts]\nserve = \"demo:main\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Makefile
	if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(".PHONY: build test\nFOO := bar\nbuild:\n\tgo build ./...\ntest:\n\tgo test ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	detected := DetectProjectRunConfigs(root)
	cmds := make([]string, 0, len(detected))
	for _, rc := range detected {
		if !rc.AutoDetected {
			t.Errorf("expected AutoDetected=true for %+v", rc)
		}
		cmds = append(cmds, rc.ShellCommand())
	}
	joined := strings.Join(cmds, "\n")
	for _, want := range []string{
		"go run ./cmd/api",
		"go test -v ./...",
		"go build ./...",
		"pnpm run dev",
		"cargo run",
		"uv run pytest",
		"uv run serve",
		"make build",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected detected command %q in:\n%s", want, joined)
		}
	}

	// Verify generalized RunConfig helpers.
	custom := RunConfig{
		Name:        "Custom Tool",
		Kind:        "command",
		Command:     "mytool",
		CommandArgs: []string{"--flag", "hello world"},
		CommandEnv:  []string{"FOO=bar"},
		WorkingDir:  "sub",
	}
	if custom.EffectiveKind() != "command" || custom.EffectiveWorkDir() != "sub" {
		t.Fatalf("unexpected effective helpers: %+v", custom)
	}
	if got := custom.ShellCommand(); got != `FOO=bar mytool --flag "hello world"` {
		t.Fatalf("ShellCommand = %q", got)
	}
}

func TestAutoSaveAndFormatterSettingsPersistenceAndMigration(t *testing.T) {
	dir := t.TempDir()

	// Legacy config with only auto_save: true migrates cleanly to afterDelay.
	legacyPath := filepath.Join(dir, "legacy.json")
	if err := os.WriteFile(legacyPath, []byte(`{"auto_save": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	migrated := Load(legacyPath)
	if migrated.EffectiveAutoSaveMode() != "afterDelay" {
		t.Fatalf("expected legacy auto_save=true to migrate to afterDelay, got %q", migrated.EffectiveAutoSaveMode())
	}
	if migrated.EffectiveAutoSaveDelayMs() != 1000 {
		t.Fatalf("expected default delay 1000ms, got %d", migrated.EffectiveAutoSaveDelayMs())
	}
	if !migrated.FmtOnAutoSave || !migrated.FormatOrganizeImports {
		t.Fatalf("expected FmtOnAutoSave and FormatOrganizeImports defaults to be true")
	}

	// Explicit AutoSaveMode + Formatters round-trip cleanly.
	cfgPath := filepath.Join(dir, "settings.json")
	cfg := Default()
	cfg.AutoSaveMode = "onFocusChange"
	cfg.AutoSaveDelayMs = 2000
	cfg.FmtOnAutoSave = false
	cfg.SetFormatter("go", "goimports")
	cfg.SetFormatter("web", "prettier")
	cfg.SetFormatter("python", "auto") // auto removes map entry
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got := Load(cfgPath)
	if got.EffectiveAutoSaveMode() != "onFocusChange" || !got.AutoSave {
		t.Fatalf("expected onFocusChange + AutoSave=true, got mode=%q auto=%v", got.AutoSaveMode, got.AutoSave)
	}
	if got.EffectiveAutoSaveDelayMs() != 2000 || got.FmtOnAutoSave {
		t.Fatalf("expected delay=2000 and FmtOnAutoSave=false, got delay=%d fmt=%v", got.AutoSaveDelayMs, got.FmtOnAutoSave)
	}
	if got.FormatterFor("go") != "goimports" || got.FormatterFor("web") != "prettier" || got.FormatterFor("python") != "auto" {
		t.Fatalf("unexpected formatters map: %+v", got.Formatters)
	}
}

func TestGoplsMemoryProfileExcludeAndScopedDirsPersistence(t *testing.T) {
	cfg := Default()
	if cfg.EffectiveGoplsMemoryProfile() != "balanced" {
		t.Fatalf("default GoplsMemoryProfile = %q, want balanced", cfg.EffectiveGoplsMemoryProfile())
	}
	if cfg.EffectiveGoplsMemLimit() != "1GiB" {
		t.Fatalf("default EffectiveGoplsMemLimit = %q, want 1GiB", cfg.EffectiveGoplsMemLimit())
	}

	cases := map[string]string{
		"low":         "768MiB",
		"balanced":    "1GiB",
		"performance": "2GiB",
		"unlimited":   "off",
	}
	for prof, wantLimit := range cases {
		cfg.GoplsMemoryProfile = prof
		if got := cfg.EffectiveGoplsMemLimit(); got != wantLimit {
			t.Fatalf("profile %q -> EffectiveGoplsMemLimit() = %q, want %q", prof, got, wantLimit)
		}
	}

	wsA := filepath.Join(t.TempDir(), "repo-a")
	wsB := filepath.Join(t.TempDir(), "repo-b")
	cfg.GoplsMemoryProfile = "low"
	cfg.GoplsExcludeDirs = []string{"gen", "mock/out"}
	cfg.SetScopedDirsForWorkspace(wsA, []string{"cmd/serve", "app", "./app/", "pkg"})

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded := Load(cfgPath)
	if loaded.EffectiveGoplsMemoryProfile() != "low" || loaded.EffectiveGoplsMemLimit() != "768MiB" {
		t.Fatalf("loaded profile=%q limit=%q", loaded.GoplsMemoryProfile, loaded.EffectiveGoplsMemLimit())
	}
	if !slices.Equal(loaded.GoplsExcludeDirs, []string{"gen", "mock/out"}) {
		t.Fatalf("loaded GoplsExcludeDirs = %v", loaded.GoplsExcludeDirs)
	}
	wantScoped := []string{"app", "cmd/serve", "pkg"}
	if got := loaded.ScopedDirsForWorkspace(wsA); !slices.Equal(got, wantScoped) {
		t.Fatalf("ScopedDirsForWorkspace(wsA) = %v, want %v", got, wantScoped)
	}
	if got := loaded.ScopedDirsForWorkspace(wsB); len(got) != 0 {
		t.Fatalf("ScopedDirsForWorkspace(wsB) = %v, want empty", got)
	}

	var goCfgAFound, goCfgBFound bool
	for _, s := range loaded.BuildLSPConfigsForWorkspace(wsA) {
		if s.CanonicalKey() == "go" {
			goCfgAFound = true
			if s.MemoryLimit != "768MiB" {
				t.Fatalf("go ServerConfig.MemoryLimit = %q, want 768MiB", s.MemoryLimit)
			}
			if !slices.Equal(s.ExtraExcludeDirs, []string{"gen", "mock/out"}) {
				t.Fatalf("go ServerConfig.ExtraExcludeDirs = %v", s.ExtraExcludeDirs)
			}
			if !slices.Equal(s.ScopedDirs, wantScoped) {
				t.Fatalf("go ServerConfig.ScopedDirs = %v, want %v", s.ScopedDirs, wantScoped)
			}
		}
	}
	for _, s := range loaded.BuildLSPConfigsForWorkspace(wsB) {
		if s.CanonicalKey() == "go" {
			goCfgBFound = true
			if len(s.ScopedDirs) != 0 {
				t.Fatalf("wsB go ServerConfig.ScopedDirs = %v, want empty", s.ScopedDirs)
			}
		}
	}
	if !goCfgAFound || !goCfgBFound {
		t.Fatalf("expected built-in go LSP server config in BuildLSPConfigsForWorkspace")
	}
}

func TestGitFavoriteBranchesToggleRenameRemoveAndPersistence(t *testing.T) {
	cfg := Default()
	repoA := t.TempDir()
	repoB := t.TempDir()

	// Star local & remote branches with the same short suffix; must stay separate.
	if !cfg.ToggleFavoriteBranch(repoA, "develop", false) {
		t.Fatalf("expected ToggleFavoriteBranch(develop, local) = true")
	}
	if !cfg.ToggleFavoriteBranch(repoA, "origin/develop", true) {
		t.Fatalf("expected ToggleFavoriteBranch(origin/develop, remote) = true")
	}
	if !cfg.ToggleFavoriteBranch(repoA, "feat/auth/oauth", false) {
		t.Fatalf("expected ToggleFavoriteBranch(feat/auth/oauth, local) = true")
	}

	if !cfg.IsFavoriteBranch(repoA, "develop", false) || cfg.IsFavoriteBranch(repoA, "develop", true) {
		t.Fatalf("expected local develop starred and remote develop unstarred")
	}
	if !cfg.IsFavoriteBranch(repoA, "origin/develop", true) || cfg.IsFavoriteBranch(repoA, "origin/develop", false) {
		t.Fatalf("expected remote origin/develop starred and local origin/develop unstarred")
	}
	if cfg.IsFavoriteBranch(repoB, "develop", false) {
		t.Fatalf("favorites must be scoped per repository")
	}

	// Rename migrates favorite flag cleanly.
	cfg.RenameFavoriteBranch(repoA, "feat/auth/oauth", "feat/auth/oidc")
	if cfg.IsFavoriteBranch(repoA, "feat/auth/oauth", false) || !cfg.IsFavoriteBranch(repoA, "feat/auth/oidc", false) {
		t.Fatalf("expected RenameFavoriteBranch to move star from oauth to oidc")
	}

	// Round-trip save & reload.
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded := Load(cfgPath)
	if !loaded.IsFavoriteBranch(repoA, "develop", false) ||
		!loaded.IsFavoriteBranch(repoA, "origin/develop", true) ||
		!loaded.IsFavoriteBranch(repoA, "feat/auth/oidc", false) {
		t.Fatalf("favorites lost after Save/Load: %+v", loaded.GitFavoriteBranches)
	}

	// Unstar + Remove prunes empty repo key.
	if loaded.ToggleFavoriteBranch(repoA, "develop", false) {
		t.Fatalf("expected second toggle to unstar develop")
	}
	loaded.RemoveFavoriteBranch(repoA, "origin/develop", true)
	loaded.RemoveFavoriteBranch(repoA, "feat/auth/oidc", false)
	if len(loaded.GitFavoriteBranches) != 0 {
		t.Fatalf("expected empty repo favorites map after removing all, got %+v", loaded.GitFavoriteBranches)
	}
}

func TestGoplsBgHibernateSecPersistence(t *testing.T) {
	def := Default()
	if def.EffectiveGoplsBgHibernateSec() != 300 {
		t.Fatalf("default EffectiveGoplsBgHibernateSec = %d, want 300", def.EffectiveGoplsBgHibernateSec())
	}

	// Unset (0) falls back to 300s; -1 disables background hibernation.
	var zero Settings
	if zero.EffectiveGoplsBgHibernateSec() != 300 {
		t.Fatalf("zero EffectiveGoplsBgHibernateSec = %d, want 300", zero.EffectiveGoplsBgHibernateSec())
	}
	def.GoplsBgHibernateSec = -1
	if def.EffectiveGoplsBgHibernateSec() != 0 || def.EffectiveGoplsBgHibernateDuration() != 0 {
		t.Fatalf("expected -1 to disable bg hibernate, got sec=%d dur=%v", def.EffectiveGoplsBgHibernateSec(), def.EffectiveGoplsBgHibernateDuration())
	}

	// Persist disabled (-1) and custom (600) across Save/Load.
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	if err := Save(cfgPath, def); err != nil {
		t.Fatalf("Save disabled: %v", err)
	}
	if loaded := Load(cfgPath); loaded.EffectiveGoplsBgHibernateSec() != 0 {
		t.Fatalf("expected disabled bg hibernate to survive Save/Load, got %d", loaded.EffectiveGoplsBgHibernateSec())
	}

	def.GoplsBgHibernateSec = 600
	if err := Save(cfgPath, def); err != nil {
		t.Fatalf("Save 600: %v", err)
	}
	if loaded := Load(cfgPath); loaded.EffectiveGoplsBgHibernateSec() != 600 {
		t.Fatalf("expected 600s bg hibernate after Save/Load, got %d", loaded.EffectiveGoplsBgHibernateSec())
	}
}

func TestOpenWindowsSessionSaveLoadAndSanitize(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	dirC := t.TempDir()
	missing := filepath.Join(t.TempDir(), "deleted-repo")

	sessPath := filepath.Join(t.TempDir(), "open_windows.json")
	if err := SaveOpenWindowsTo(sessPath, []string{"/", dirB, dirA, dirB, missing, dirC}); err != nil {
		t.Fatalf("SaveOpenWindowsTo: %v", err)
	}
	got := LoadOpenWindowsFrom(sessPath)
	want := []string{filepath.Clean(dirB), filepath.Clean(dirA), filepath.Clean(dirC)}
	if !slices.Equal(got, want) {
		t.Fatalf("LoadOpenWindowsFrom = %v, want %v", got, want)
	}
}

func TestGoplsStaticcheckAndCompositeLiteralTypesPersistence(t *testing.T) {
	def := Default()
	if def.GoplsStaticcheck {
		t.Fatalf("default GoplsStaticcheck = true, want false")
	}
	if def.GoplsCompositeLiteralTypes {
		t.Fatalf("default GoplsCompositeLiteralTypes = true, want false")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")

	// Legacy JSON omitting these keys should keep both false.
	if err := os.WriteFile(path, []byte(`{"inlay_hints":true}`), 0o644); err != nil {
		t.Fatalf("write legacy settings: %v", err)
	}
	legacy := Load(path)
	if legacy.GoplsStaticcheck || legacy.GoplsCompositeLiteralTypes {
		t.Fatalf("expected legacy JSON to default gopls flags to false, got staticcheck=%v compositeLiteralTypes=%v",
			legacy.GoplsStaticcheck, legacy.GoplsCompositeLiteralTypes)
	}

	// Enable both, save, and reload.
	cfg := Default()
	cfg.GoplsStaticcheck = true
	cfg.GoplsCompositeLiteralTypes = true
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save enabled: %v", err)
	}
	loaded := Load(path)
	if !loaded.GoplsStaticcheck || !loaded.GoplsCompositeLiteralTypes {
		t.Fatalf("expected both gopls flags true after round-trip, got staticcheck=%v compositeLiteralTypes=%v",
			loaded.GoplsStaticcheck, loaded.GoplsCompositeLiteralTypes)
	}

	// Mixed state (staticcheck=false, compositeLiteralTypes=true) round-trips cleanly.
	cfg.GoplsStaticcheck = false
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save mixed: %v", err)
	}
	mixed := Load(path)
	if mixed.GoplsStaticcheck || !mixed.GoplsCompositeLiteralTypes {
		t.Fatalf("expected mixed gopls flags (false, true), got staticcheck=%v compositeLiteralTypes=%v",
			mixed.GoplsStaticcheck, mixed.GoplsCompositeLiteralTypes)
	}
}

func TestSessionDebugStateRoundTripAndBackwardCompat(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()

	// 1. Legacy session JSON without any debug_* keys loads cleanly.
	legacyPath := sessionPath(ws)
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(legacyPath, []byte(`{"open_files":["main.go"],"active_file":"main.go"}`+"\n"), 0o644); err != nil {
		t.Fatalf("write legacy session: %v", err)
	}
	legacy := LoadSession(ws)
	if legacy == nil {
		t.Fatalf("LoadSession returned nil for legacy session")
	}
	if legacy.ActiveFile != "main.go" || !slices.Equal(legacy.OpenFiles, []string{"main.go"}) {
		t.Fatalf("legacy fields lost: %+v", legacy)
	}
	if len(legacy.DebugWatches) != 0 || len(legacy.DebugBreakpoints) != 0 ||
		legacy.DebugBreakpointsMuted || len(legacy.DebugExceptionFilters) != 0 {
		t.Fatalf("expected empty debug defaults for legacy session, got %+v", legacy)
	}

	// 2. Full debug state round-trip including Enabled=true, Enabled=false, and Enabled=nil.
	enabledTrue := true
	enabledFalse := false
	want := WorkspaceSession{
		OpenFiles:             []string{"main.go", "pkg/worker.go"},
		ActiveFile:            "main.go",
		DebugWatches:          []string{"len(items)", "req.Context().Err()"},
		DebugBreakpointsMuted: true,
		DebugExceptionFilters: []string{"panic", "unhandled"},
		DebugBreakpoints: []SavedBreakpoint{
			{
				Path:         "main.go",
				Line:         42,
				Enabled:      &enabledTrue,
				Condition:    "i > 10",
				HitCondition: "== 3",
				Source:       "user",
			},
			{
				Path:       "pkg/worker.go",
				Line:       88,
				Enabled:    &enabledFalse,
				LogMessage: "processing {id}",
			},
			{
				Path: "pkg/worker.go",
				Line: 105,
			},
		},
	}
	if err := SaveSession(ws, want); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	got := LoadSession(ws)
	if got == nil {
		t.Fatalf("LoadSession returned nil")
	}
	if !slices.Equal(got.DebugWatches, want.DebugWatches) {
		t.Fatalf("DebugWatches = %v, want %v", got.DebugWatches, want.DebugWatches)
	}
	if !got.DebugBreakpointsMuted {
		t.Fatalf("DebugBreakpointsMuted = false, want true")
	}
	if !slices.Equal(got.DebugExceptionFilters, want.DebugExceptionFilters) {
		t.Fatalf("DebugExceptionFilters = %v, want %v", got.DebugExceptionFilters, want.DebugExceptionFilters)
	}
	if len(got.DebugBreakpoints) != len(want.DebugBreakpoints) {
		t.Fatalf("len(DebugBreakpoints) = %d, want %d", len(got.DebugBreakpoints), len(want.DebugBreakpoints))
	}
	bp0 := got.DebugBreakpoints[0]
	if bp0.Path != "main.go" || bp0.Line != 42 || bp0.Enabled == nil || !*bp0.Enabled ||
		bp0.Condition != "i > 10" || bp0.HitCondition != "== 3" || bp0.Source != "user" {
		t.Fatalf("bp[0] mismatch: %+v", bp0)
	}
	bp1 := got.DebugBreakpoints[1]
	if bp1.Path != "pkg/worker.go" || bp1.Line != 88 || bp1.Enabled == nil || *bp1.Enabled ||
		bp1.LogMessage != "processing {id}" {
		t.Fatalf("bp[1] mismatch: %+v", bp1)
	}
	bp2 := got.DebugBreakpoints[2]
	if bp2.Path != "pkg/worker.go" || bp2.Line != 105 || bp2.Enabled != nil ||
		bp2.Condition != "" || bp2.HitCondition != "" || bp2.LogMessage != "" || bp2.Source != "" {
		t.Fatalf("bp[2] mismatch: %+v", bp2)
	}
}

func TestToolchainSettingsRoundTripAndEnvHelpers(t *testing.T) {
	// 1. Default & zero Settings have empty toolchain overrides and nil helper maps.
	def := Default()
	if env := def.GoToolchainEnv(); env != nil {
		t.Fatalf("Default().GoToolchainEnv() = %v, want nil", env)
	}
	if env := def.MavenToolchainEnv(); env != nil {
		t.Fatalf("Default().MavenToolchainEnv() = %v, want nil", env)
	}
	var zero Settings
	if env := zero.GoToolchainEnv(); env != nil {
		t.Fatalf("zero.GoToolchainEnv() = %v, want nil", env)
	}
	if env := zero.MavenToolchainEnv(); env != nil {
		t.Fatalf("zero.MavenToolchainEnv() = %v, want nil", env)
	}

	// Verify omitempty: saving Default() omits all 6 toolchain JSON keys.
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := Save(path, def); err != nil {
		t.Fatalf("Save default: %v", err)
	}
	rawDefault, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile default: %v", err)
	}
	var defaultJSON map[string]any
	if err := json.Unmarshal(rawDefault, &defaultJSON); err != nil {
		t.Fatalf("Unmarshal default JSON: %v", err)
	}
	toolchainKeys := []string{
		"go_proxy",
		"go_private",
		"go_root_override",
		"maven_settings_path",
		"maven_repo_local",
		"java_home_override",
	}
	for _, key := range toolchainKeys {
		if _, exists := defaultJSON[key]; exists {
			t.Fatalf("expected empty toolchain field %q to be omitted from JSON", key)
		}
	}

	// 2. Whitespace-only values yield nil helper maps.
	wsOnly := Settings{
		GoProxy:          "   ",
		GoPrivate:        "\t\n",
		GoRootOverride:   " ",
		JavaHomeOverride: "  \t ",
	}
	if env := wsOnly.GoToolchainEnv(); env != nil {
		t.Fatalf("whitespace GoToolchainEnv() = %v, want nil", env)
	}
	if env := wsOnly.MavenToolchainEnv(); env != nil {
		t.Fatalf("whitespace MavenToolchainEnv() = %v, want nil", env)
	}

	// 3. Partial overrides include only non-empty trimmed entries.
	partial := Settings{
		GoProxy:           "  https://goproxy.cn,direct  ",
		GoRootOverride:    " /opt/go1.24 ",
		MavenSettingsPath: "/opt/maven/settings.xml",
		MavenRepoLocal:    "/opt/maven/repo",
	}
	wantPartialGo := map[string]string{
		"GOPROXY": "https://goproxy.cn,direct",
		"GOROOT":  "/opt/go1.24",
	}
	if got := partial.GoToolchainEnv(); !maps.Equal(got, wantPartialGo) {
		t.Fatalf("partial.GoToolchainEnv() = %v, want %v", got, wantPartialGo)
	}
	if got := partial.MavenToolchainEnv(); got != nil {
		t.Fatalf("partial.MavenToolchainEnv() without JavaHomeOverride = %v, want nil", got)
	}

	// 4. Full JSON round-trip persistence + helper maps.
	cfg := Default()
	cfg.GoProxy = "https://proxy.golang.org,direct"
	cfg.GoPrivate = "github.com/acme/*,gitlab.acme.internal/*"
	cfg.GoRootOverride = "/opt/homebrew/opt/go/libexec"
	cfg.MavenSettingsPath = "/Users/dev/.m2/corp-settings.xml"
	cfg.MavenRepoLocal = "/Users/dev/.m2/corp-repo"
	cfg.JavaHomeOverride = "/Library/Java/JavaVirtualMachines/temurin-21.jdk/Contents/Home"

	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save full: %v", err)
	}
	rawFull, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile full: %v", err)
	}
	var fullJSON map[string]any
	if err := json.Unmarshal(rawFull, &fullJSON); err != nil {
		t.Fatalf("Unmarshal full JSON: %v", err)
	}
	for _, key := range toolchainKeys {
		if _, exists := fullJSON[key]; !exists {
			t.Fatalf("expected toolchain JSON key %q in saved settings", key)
		}
	}

	loaded := Load(path)
	if loaded.GoProxy != cfg.GoProxy ||
		loaded.GoPrivate != cfg.GoPrivate ||
		loaded.GoRootOverride != cfg.GoRootOverride ||
		loaded.MavenSettingsPath != cfg.MavenSettingsPath ||
		loaded.MavenRepoLocal != cfg.MavenRepoLocal ||
		loaded.JavaHomeOverride != cfg.JavaHomeOverride {
		t.Fatalf("toolchain fields mismatch after Save/Load:\ngot:  %+v\nwant: %+v", loaded, cfg)
	}

	wantGoEnv := map[string]string{
		"GOPROXY":   cfg.GoProxy,
		"GOPRIVATE": cfg.GoPrivate,
		"GOROOT":    cfg.GoRootOverride,
	}
	if got := loaded.GoToolchainEnv(); !maps.Equal(got, wantGoEnv) {
		t.Fatalf("loaded.GoToolchainEnv() = %v, want %v", got, wantGoEnv)
	}

	wantMavenEnv := map[string]string{
		"JAVA_HOME": cfg.JavaHomeOverride,
	}
	if got := loaded.MavenToolchainEnv(); !maps.Equal(got, wantMavenEnv) {
		t.Fatalf("loaded.MavenToolchainEnv() = %v, want %v", got, wantMavenEnv)
	}

	// 5. Clearing fields and saving restores nil helper maps.
	loaded.GoProxy = ""
	loaded.GoPrivate = ""
	loaded.GoRootOverride = ""
	loaded.MavenSettingsPath = ""
	loaded.MavenRepoLocal = ""
	loaded.JavaHomeOverride = ""
	if err := Save(path, loaded); err != nil {
		t.Fatalf("Save cleared: %v", err)
	}
	cleared := Load(path)
	if env := cleared.GoToolchainEnv(); env != nil {
		t.Fatalf("cleared.GoToolchainEnv() = %v, want nil", env)
	}
	if env := cleared.MavenToolchainEnv(); env != nil {
		t.Fatalf("cleared.MavenToolchainEnv() = %v, want nil", env)
	}
}

func TestBuildLSPConfigsWiresToolchainEnv(t *testing.T) {
	cfg := Default()
	for _, sc := range cfg.BuildLSPConfigsForWorkspace(t.TempDir()) {
		if sc.CanonicalKey() == "go" && len(sc.Env) != 0 {
			t.Fatalf("expected default Go LSP config to have empty Env, got %v", sc.Env)
		}
		if sc.CanonicalKey() == "java" && len(sc.Env) != 0 {
			t.Fatalf("expected default Java LSP config to have empty Env, got %v", sc.Env)
		}
	}

	cfg.GoProxy = "https://goproxy.cn,direct"
	cfg.GoPrivate = "corp.example.com/*"
	cfg.GoRootOverride = "/opt/go1.24"
	cfg.JavaHomeOverride = "/opt/jdk21"

	var goCfg, javaCfg lsp.ServerConfig
	var foundGo, foundJava bool
	for _, sc := range cfg.BuildLSPConfigsForWorkspace(t.TempDir()) {
		switch sc.CanonicalKey() {
		case "go":
			goCfg = sc
			foundGo = true
		case "java":
			javaCfg = sc
			foundJava = true
		}
	}
	if !foundGo || !foundJava {
		t.Fatalf("expected go and java presets in BuildLSPConfigsForWorkspace (go=%v java=%v)", foundGo, foundJava)
	}
	wantGo := map[string]string{
		"GOPROXY":   "https://goproxy.cn,direct",
		"GOPRIVATE": "corp.example.com/*",
		"GOROOT":    "/opt/go1.24",
	}
	if !maps.Equal(goCfg.Env, wantGo) {
		t.Fatalf("goCfg.Env = %v, want %v", goCfg.Env, wantGo)
	}
	wantJava := map[string]string{
		"JAVA_HOME": "/opt/jdk21",
	}
	if !maps.Equal(javaCfg.Env, wantJava) {
		t.Fatalf("javaCfg.Env = %v, want %v", javaCfg.Env, wantJava)
	}
}

func TestPRHostConfigMatchAndPersistence(t *testing.T) {
	// 1. Nil receiver and empty list safely return no match.
	var nilSettings *Settings
	if _, ok := nilSettings.MatchPRHost("github.com", "", "banmashushu"); ok {
		t.Fatalf("nil Settings.MatchPRHost should return false")
	}
	def := Default()
	if _, ok := def.MatchPRHost("github.com", "", "banmashushu"); ok {
		t.Fatalf("empty GitPRHosts.MatchPRHost should return false")
	}

	// Verify git_pr_hosts is omitted from JSON when empty.
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := Save(path, def); err != nil {
		t.Fatalf("Save default: %v", err)
	}
	rawDef, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile default: %v", err)
	}
	var defJSON map[string]any
	if err := json.Unmarshal(rawDef, &defJSON); err != nil {
		t.Fatalf("Unmarshal default JSON: %v", err)
	}
	if _, exists := defJSON["git_pr_hosts"]; exists {
		t.Fatalf("expected empty git_pr_hosts to be omitted from JSON")
	}

	// 2. Specificity ordering: owner+alias > owner+host > owner-prefix > alias > host (case-insensitive).
	cfg := Default()
	cfg.GitPRHosts = []PRHostConfig{
		{
			ID:       "gh-generic",
			Provider: "github",
			Host:     "github.com",
			TokenRef: "$GITHUB_TOKEN",
		},
		{
			ID:       "gh-alias-only",
			Provider: "github",
			Host:     "gh-personal",
			TokenRef: "keychain:git:gh-personal",
		},
		{
			ID:          "gh-owner-host",
			Provider:    "github",
			Host:        "GitHub.COM",
			OwnerFilter: "BanMaShuShu",
			TokenRef:    "keychain:git:personal-owner",
		},
		{
			ID:          "gh-owner-alias",
			Provider:    "github",
			Host:        "GH-Personal",
			OwnerFilter: "banmashushu",
			TokenRef:    "keychain:git:personal-exact",
		},
		{
			ID:          "gh-work",
			Provider:    "github",
			Host:        "github.com",
			OwnerFilter: "chowbus",
			TokenRef:    "keychain:git:work",
		},
		{
			ID:          "ghe-corp-group",
			Provider:    "github",
			Host:        "git.corp.com",
			OwnerFilter: "platform",
			APIBaseURL:  "https://git.corp.com/api/v3",
			TokenRef:    "$CORP_GH_TOKEN",
		},
		{
			ID:          "ghe-corp-subgroup",
			Provider:    "github",
			Host:        "git.corp.com",
			OwnerFilter: "platform/core",
			APIBaseURL:  "https://git.corp.com/api/v3",
			TokenRef:    "$CORP_CORE_TOKEN",
		},
	}

	// Persistence round-trip.
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save with GitPRHosts: %v", err)
	}
	loaded := Load(path)
	if len(loaded.GitPRHosts) != len(cfg.GitPRHosts) {
		t.Fatalf("loaded len(GitPRHosts) = %d, want %d", len(loaded.GitPRHosts), len(cfg.GitPRHosts))
	}

	tests := []struct {
		name      string
		host      string
		hostAlias string
		owner     string
		wantID    string
		wantOK    bool
	}{
		{
			name:      "owner+alias beats owner+host, alias, and host",
			host:      "github.com",
			hostAlias: "gh-personal",
			owner:     "banmashushu",
			wantID:    "gh-owner-alias",
			wantOK:    true,
		},
		{
			name:      "owner+host beats unrelated alias and generic host",
			host:      "github.com",
			hostAlias: "gh-other-alias",
			owner:     "BANMASHUSHU",
			wantID:    "gh-owner-host",
			wantOK:    true,
		},
		{
			name:      "owner+host beats generic host when alias matches canonical",
			host:      "github.com",
			hostAlias: "github.com",
			owner:     "chowbus",
			wantID:    "gh-work",
			wantOK:    true,
		},
		{
			name:      "alias without owner filter beats generic host for different owner",
			host:      "github.com",
			hostAlias: "gh-personal",
			owner:     "other-org",
			wantID:    "gh-alias-only",
			wantOK:    true,
		},
		{
			name:      "alias without owner filter matches when owner is empty",
			host:      "github.com",
			hostAlias: "GH-PERSONAL",
			owner:     "",
			wantID:    "gh-alias-only",
			wantOK:    true,
		},
		{
			name:      "falls back to generic host when owner and alias do not match",
			host:      "github.com",
			hostAlias: "gh-unconfigured",
			owner:     "someone-else",
			wantID:    "gh-generic",
			wantOK:    true,
		},
		{
			name:      "nested group exact match beats top-level group prefix",
			host:      "git.corp.com",
			hostAlias: "",
			owner:     "platform/core",
			wantID:    "ghe-corp-subgroup",
			wantOK:    true,
		},
		{
			name:      "top-level group prefix matches subgroup when no exact subgroup rule exists",
			host:      "git.corp.com",
			hostAlias: "",
			owner:     "platform/payments",
			wantID:    "ghe-corp-group",
			wantOK:    true,
		},
		{
			name:      "group prefix does not match partial string without slash",
			host:      "git.corp.com",
			hostAlias: "",
			owner:     "platform-extra",
			wantOK:    false,
		},
		{
			name:      "unknown host returns false",
			host:      "gitlab.com",
			hostAlias: "",
			owner:     "banmashushu",
			wantOK:    false,
		},
		{
			name:      "empty host and alias returns false",
			host:      "",
			hostAlias: "",
			owner:     "banmashushu",
			wantOK:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := loaded.MatchPRHost(tc.host, tc.hostAlias, tc.owner)
			if ok != tc.wantOK {
				t.Fatalf("MatchPRHost(%q, %q, %q) ok=%v (got %+v), want ok=%v", tc.host, tc.hostAlias, tc.owner, ok, got, tc.wantOK)
			}
			if ok && got.ID != tc.wantID {
				t.Fatalf("MatchPRHost(%q, %q, %q) ID=%q, want %q", tc.host, tc.hostAlias, tc.owner, got.ID, tc.wantID)
			}
		})
	}

	// Verify APIBaseURL and TokenRef survived round-trip.
	corp, ok := loaded.MatchPRHost("git.corp.com", "", "platform/core")
	if !ok || corp.APIBaseURL != "https://git.corp.com/api/v3" || corp.TokenRef != "$CORP_CORE_TOKEN" {
		t.Fatalf("unexpected corp PRHostConfig after reload: %+v", corp)
	}
}

func TestAIChatFontSizeDefaultPersistenceAndValidation(t *testing.T) {
	def := Default()
	if def.AI.ChatFontSize != DefaultAIChatFontSize || def.AI.EffectiveChatFontSize() != DefaultAIChatFontSize {
		t.Fatalf("default AI chat font size = %v (effective %v), want %v", def.AI.ChatFontSize, def.AI.EffectiveChatFontSize(), DefaultAIChatFontSize)
	}

	path := filepath.Join(t.TempDir(), "settings.json")
	def.AI.ChatFontSize = 15.5
	if err := Save(path, def); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded := Load(path)
	if loaded.AI.ChatFontSize != 15.5 {
		t.Fatalf("loaded AI chat font size = %v, want 15.5", loaded.AI.ChatFontSize)
	}

	// Missing field in existing settings.json falls back to default 12.5.
	if err := os.WriteFile(path, []byte(`{"ai":{"default_backend":"claude_cli"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Load(path).AI.ChatFontSize; got != DefaultAIChatFontSize {
		t.Fatalf("missing ai.chat_font_size loaded as %v, want %v", got, DefaultAIChatFontSize)
	}

	// Out-of-range values normalize back to default.
	for _, raw := range []string{
		`{"ai":{"chat_font_size":0}}`,
		`{"ai":{"chat_font_size":4}}`,
		`{"ai":{"chat_font_size":48}}`,
	} {
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := Load(path).AI.ChatFontSize; got != DefaultAIChatFontSize {
			t.Fatalf("invalid %s loaded as %v, want %v", raw, got, DefaultAIChatFontSize)
		}
	}
}

func TestSaveManagedMCPServersBlocksPlaintextSecretsAndPreservesSiblingWindowSettings(t *testing.T) {
	const (
		rawHeaderSecret = "sk-live-header-secret-999"
		rawURLSecret    = "url-secret-token-888"
		rawArgJWT       = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig"
		rawEnvSecret    = "env-secret-pw-777"
	)

	badCases := []struct {
		name   string
		server mcpconfig.ManagedServer
	}{
		{
			name: "raw header secret",
			server: mcpconfig.ManagedServer{
				ID:         "m-hdr",
				ManagedRev: 1,
				ServerSpec: mcpconfig.ServerSpec{
					Name:      "hdr-leak",
					Transport: mcpconfig.TransportHTTP,
					URL:       "https://mcp.example.com/mcp",
					AuthMode:  mcpconfig.AuthHeader,
					Headers:   map[string]string{"Authorization": "Bearer " + rawHeaderSecret},
				},
			},
		},
		{
			name: "raw header secret smuggled under AuthNone",
			server: mcpconfig.ManagedServer{
				ID:         "m-smuggle",
				ManagedRev: 1,
				ServerSpec: mcpconfig.ServerSpec{
					Name:      "smuggle",
					Transport: mcpconfig.TransportHTTP,
					URL:       "https://mcp.example.com/mcp",
					AuthMode:  mcpconfig.AuthNone,
					Headers:   map[string]string{"Authorization": "Bearer " + rawHeaderSecret},
				},
			},
		},
		{
			name: "raw URL query secret",
			server: mcpconfig.ManagedServer{
				ID:         "m-url",
				ManagedRev: 1,
				ServerSpec: mcpconfig.ServerSpec{
					Name:      "url-leak",
					Transport: mcpconfig.TransportHTTP,
					URL:       "https://mcp.example.com/mcp?api_key=" + rawURLSecret,
				},
			},
		},
		{
			name: "raw arg JWT in unknown flag",
			server: mcpconfig.ManagedServer{
				ID:         "m-arg",
				ManagedRev: 1,
				ServerSpec: mcpconfig.ServerSpec{
					Name:      "arg-leak",
					Transport: mcpconfig.TransportStdio,
					Command:   "mcp-bin",
					Args:      []string{"--custom=" + rawArgJWT},
				},
			},
		},
		{
			name: "raw env secret",
			server: mcpconfig.ManagedServer{
				ID:         "m-env",
				ManagedRev: 1,
				ServerSpec: mcpconfig.ServerSpec{
					Name:      "env-leak",
					Transport: mcpconfig.TransportStdio,
					Command:   "mcp-bin",
					Env:       map[string]string{"API_TOKEN": rawEnvSecret},
				},
			},
		},
		{
			name: "internal gateway leak",
			server: mcpconfig.ManagedServer{
				ID:         "m-gw",
				ManagedRev: 1,
				ServerSpec: mcpconfig.ServerSpec{
					Name:      "gw-leak",
					Transport: mcpconfig.TransportHTTP,
					URL:       "http://127.0.0.1:64345/mcp",
				},
			},
		},
		{
			name: "invalid server spec",
			server: mcpconfig.ManagedServer{
				ID:         "m-bad",
				ManagedRev: 1,
				ServerSpec: mcpconfig.ServerSpec{
					Name:      "bad-scheme",
					Transport: mcpconfig.TransportHTTP,
					URL:       "ftp://mcp.example.com/mcp",
				},
			},
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "settings.json")
			// SaveManagedMCPServers must reject without creating settings.json.
			err := SaveManagedMCPServers(cfgPath, []mcpconfig.ManagedServer{tc.server})
			if err == nil {
				t.Fatalf("SaveManagedMCPServers(%s) succeeded, want error", tc.name)
			}
			for _, secret := range []string{rawHeaderSecret, rawURLSecret, rawArgJWT, rawEnvSecret} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaked plaintext secret %q: %v", secret, err)
				}
			}
			if _, statErr := os.Stat(cfgPath); !os.IsNotExist(statErr) {
				t.Fatalf("rejected SaveManagedMCPServers wrote settings.json on disk")
			}

			// Save(path, cfg) must ALSO reject when ManagedMCPServers contains secrets!
			cfg := Default()
			cfg.AI.ManagedMCPServers = []mcpconfig.ManagedServer{tc.server}
			if saveErr := Save(cfgPath, cfg); saveErr == nil {
				t.Fatalf("Save(%s) succeeded with unsafe ManagedMCPServers, want error", tc.name)
			}
		})
	}

	// Multi-window merge preservation: Window B modifies theme/font/MCPMode and saves;
	// Window A calls SaveManagedMCPServers and preserves Window B's edits cleanly!
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	winB := Default()
	winB.Theme = theme.Light
	winB.ThemeMode = "light"
	winB.FontSize = 16
	winB.MCPMode = "Auto"
	winB.GoProxy = "https://goproxy.cn,direct"
	if err := Save(cfgPath, winB); err != nil {
		t.Fatalf("Save winB: %v", err)
	}

	safeServers := []mcpconfig.ManagedServer{
		{
			ID:         "m-linear",
			ManagedRev: 2,
			ServerSpec: mcpconfig.ServerSpec{
				Name:      "linear",
				Transport: mcpconfig.TransportHTTP,
				URL:       "https://mcp.linear.app/mcp",
				AuthMode:  mcpconfig.AuthOAuth,
			},
		},
		{
			ID:         "m-devops",
			ManagedRev: 1,
			ServerSpec: mcpconfig.ServerSpec{
				Name:      "devops",
				Transport: mcpconfig.TransportHTTP,
				URL:       "https://mcp.devops.example/v1",
				AuthMode:  mcpconfig.AuthEnvRef,
				Headers:   map[string]string{"Authorization": "Bearer ${DEVOPS_TOKEN}"},
			},
		},
	}
	if err := SaveManagedMCPServers(cfgPath, safeServers); err != nil {
		t.Fatalf("SaveManagedMCPServers safe servers failed: %v", err)
	}

	reloaded := Load(cfgPath)
	if reloaded.Theme != theme.Light || reloaded.ThemeMode != "light" || reloaded.FontSize != 16 || reloaded.MCPMode != "Auto" || reloaded.GoProxy != "https://goproxy.cn,direct" {
		t.Fatalf("SaveManagedMCPServers overwrote sibling window settings: %+v", reloaded)
	}
	if len(reloaded.AI.ManagedMCPServers) != 2 || reloaded.AI.ManagedMCPServers[0].ID != "m-linear" || reloaded.AI.ManagedMCPServers[1].Headers["Authorization"] != "Bearer ${DEVOPS_TOKEN}" {
		t.Fatalf("ManagedMCPServers did not persist cleanly: %+v", reloaded.AI.ManagedMCPServers)
	}

	// Write failure must return an explicit error (never swallowed).
	blockerFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockerFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveManagedMCPServers(filepath.Join(blockerFile, "settings.json"), safeServers); err == nil {
		t.Fatalf("expected disk write error when parent path is a regular file, got nil")
	}

	// Corrupt existing settings.json must fail rather than silently wiping user config.
	corruptPath := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`{corrupt`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveManagedMCPServers(corruptPath, safeServers); err == nil {
		t.Fatalf("expected error on corrupt settings.json, got nil")
	}
}

func TestR3TransactionalManagedMCPConcurrentMergeConflictUnknownFieldsAndMalformedAI(t *testing.T) {
	t.Run("concurrent distinct inserts both survive and stale update conflicts", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "settings.json")
		initialJSON := `{
  "theme": "dark",
  "font_size": 15,
  "unknown_top_obj": { "keep": 42, "nested": ["a", "b"] },
  "ai": {
    "default_backend": "claude_cli",
    "unknown_ai_ext": { "vendor_flag": true },
    "managed_mcp_servers": [
      {
        "id": "m-seed",
        "managed_rev": 1,
        "name": "seed",
        "transport": "http",
        "url": "https://seed.example/mcp"
      }
    ]
  }
}
`
		if err := os.WriteFile(cfgPath, []byte(initialJSON), 0o644); err != nil {
			t.Fatal(err)
		}

		verBefore := CurrentManagedMCPCatalogVersion()
		foo := mcpconfig.ManagedServer{
			ID: "m-foo",
			ServerSpec: mcpconfig.ServerSpec{
				Name:      "foo",
				Transport: mcpconfig.TransportHTTP,
				URL:       "https://foo.example/mcp",
			},
		}
		bar := mcpconfig.ManagedServer{
			ID: "m-bar",
			ServerSpec: mcpconfig.ServerSpec{
				Name:      "bar",
				Transport: mcpconfig.TransportHTTP,
				URL:       "https://bar.example/mcp",
			},
		}

		// Two concurrent windows start from the same initial catalog and insert foo & bar.
		start := make(chan struct{})
		var (
			wg             sync.WaitGroup
			errFoo, errBar error
			verFoo, verBar uint64
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, verFoo, errFoo = UpsertManagedMCPServer(cfgPath, foo, 0)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, verBar, errBar = UpsertManagedMCPServer(cfgPath, bar, 0)
		}()
		close(start)
		wg.Wait()

		if errFoo != nil || errBar != nil {
			t.Fatalf("concurrent distinct inserts failed: errFoo=%v errBar=%v", errFoo, errBar)
		}
		if verFoo <= verBefore || verBar <= verBefore || verFoo == verBar {
			t.Fatalf("expected distinct monotonic catalog versions > %d, got foo=%d bar=%d", verBefore, verFoo, verBar)
		}

		reloaded := Load(cfgPath)
		byID := map[string]mcpconfig.ManagedServer{}
		for _, srv := range reloaded.AI.ManagedMCPServers {
			byID[srv.ID] = srv
		}
		if len(byID) != 3 || byID["m-seed"].ManagedRev != 1 || byID["m-foo"].ManagedRev != 1 || byID["m-bar"].ManagedRev != 1 {
			t.Fatalf("expected seed, foo, and bar all to survive on disk, got %+v", reloaded.AI.ManagedMCPServers)
		}

		// Duplicate name insert must be rejected with ErrManagedMCPVersionConflict.
		verPreDup := CurrentManagedMCPCatalogVersion()
		dupName := mcpconfig.ManagedServer{
			ID: "m-foo-2",
			ServerSpec: mcpconfig.ServerSpec{
				Name:      "foo",
				Transport: mcpconfig.TransportHTTP,
				URL:       "https://foo-dup.example/mcp",
			},
		}
		if _, _, err := UpsertManagedMCPServer(cfgPath, dupName, 0); !errors.Is(err, ErrManagedMCPVersionConflict) {
			t.Fatalf("expected ErrManagedMCPVersionConflict on duplicate name insert, got %v", err)
		}
		if CurrentManagedMCPCatalogVersion() != verPreDup {
			t.Fatalf("catalog version incremented on rejected insert")
		}

		// Concurrent update of same server ID: rev 1 -> rev 2 succeeds, second caller with stale rev 1 fails!
		fooV2 := byID["m-foo"].Clone()
		fooV2.URL = "https://foo-v2.example/mcp"
		merged, verUpd, err := UpsertManagedMCPServer(cfgPath, fooV2, 1)
		if err != nil {
			t.Fatalf("valid update rev 1->2 failed: %v", err)
		}
		if verUpd <= verPreDup {
			t.Fatalf("expected catalog version increment on update")
		}
		foundV2 := false
		for _, s := range merged {
			if s.ID == "m-foo" && s.ManagedRev == 2 && s.URL == "https://foo-v2.example/mcp" {
				foundV2 = true
			}
		}
		if !foundV2 {
			t.Fatalf("updated foo v2 not found in returned slice: %+v", merged)
		}

		fooStale := byID["m-foo"].Clone()
		fooStale.URL = "https://foo-stale.example/mcp"
		if _, _, err := UpsertManagedMCPServer(cfgPath, fooStale, 1); !errors.Is(err, ErrManagedMCPVersionConflict) {
			t.Fatalf("expected ErrManagedMCPVersionConflict on stale expectedRev=1, got %v", err)
		}
		// Winner's URL must remain intact on disk.
		reloadedAfterStale := Load(cfgPath)
		for _, s := range reloadedAfterStale.AI.ManagedMCPServers {
			if s.ID == "m-foo" && (s.URL != "https://foo-v2.example/mcp" || s.ManagedRev != 2) {
				t.Fatalf("stale update corrupted disk record: %+v", s)
			}
		}

		// DeleteManagedMCPServer: stale rev fails, matching rev removes ONLY target and preserves siblings.
		if _, _, err := DeleteManagedMCPServer(cfgPath, "m-foo", 1); !errors.Is(err, ErrManagedMCPVersionConflict) {
			t.Fatalf("expected ErrManagedMCPVersionConflict on stale delete rev, got %v", err)
		}
		afterDel, _, err := DeleteManagedMCPServer(cfgPath, "m-foo", 2)
		if err != nil {
			t.Fatalf("DeleteManagedMCPServer(m-foo, 2) failed: %v", err)
		}
		if len(afterDel) != 2 {
			t.Fatalf("expected 2 remaining servers after deleting m-foo, got %+v", afterDel)
		}

		// Verify unknown top-level and unknown ai.* fields survived every single transaction!
		rawBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		var rawDoc map[string]any
		if err := json.Unmarshal(rawBytes, &rawDoc); err != nil {
			t.Fatal(err)
		}
		if _, ok := rawDoc["unknown_top_obj"].(map[string]any); !ok {
			t.Fatalf("unknown_top_obj lost after transactions:\n%s", string(rawBytes))
		}
		aiObj, ok := rawDoc["ai"].(map[string]any)
		if !ok {
			t.Fatalf("ai object missing:\n%s", string(rawBytes))
		}
		if _, ok := aiObj["unknown_ai_ext"].(map[string]any); !ok {
			t.Fatalf("ai.unknown_ai_ext lost after transactions:\n%s", string(rawBytes))
		}
	})

	t.Run("ApplyPulledManagedMCPServers is atomic and preserves siblings and unknown fields", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "settings.json")
		raw := `{
  "future_flag": "yes",
  "ai": {
    "future_ai_key": 777,
    "managed_mcp_servers": [
      { "id": "m-a", "managed_rev": 2, "name": "a", "transport": "http", "url": "https://a-old.example/mcp" },
      { "id": "m-b", "managed_rev": 1, "name": "b", "transport": "http", "url": "https://b-old.example/mcp" },
      { "id": "m-sibling", "managed_rev": 1, "name": "sibling", "transport": "http", "url": "https://sibling.example/mcp" }
    ]
  }
}`
		if err := os.WriteFile(cfgPath, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Atomic rejection when second update has stale rev: NEITHER update may be persisted!
		if _, _, err := ApplyPulledManagedMCPServers(cfgPath, []ManagedMCPPullUpdate{
			{
				ID:          "m-a",
				ExpectedRev: 2,
				Spec:        mcpconfig.ServerSpec{Name: "a", Transport: mcpconfig.TransportHTTP, URL: "https://a-pulled.example/mcp"},
			},
			{
				ID:          "m-b",
				ExpectedRev: 99, // stale!
				Spec:        mcpconfig.ServerSpec{Name: "b", Transport: mcpconfig.TransportHTTP, URL: "https://b-pulled.example/mcp"},
			},
		}); !errors.Is(err, ErrManagedMCPVersionConflict) {
			t.Fatalf("expected ErrManagedMCPVersionConflict on atomic pull batch, got %v", err)
		}
		if got := Load(cfgPath).AI.ManagedMCPServers[0].URL; got != "https://a-old.example/mcp" {
			t.Fatalf("failed atomic pull batch partially modified m-a: %s", got)
		}

		// 2. Atomic rejection when an update contains plaintext secret: nothing written!
		if _, _, err := ApplyPulledManagedMCPServers(cfgPath, []ManagedMCPPullUpdate{
			{
				ID:          "m-a",
				ExpectedRev: 2,
				Spec:        mcpconfig.ServerSpec{Name: "a", Transport: mcpconfig.TransportHTTP, URL: "https://a-pulled.example/mcp"},
			},
			{
				ID:          "m-b",
				ExpectedRev: 1,
				Spec: mcpconfig.ServerSpec{
					Name:      "b",
					Transport: mcpconfig.TransportHTTP,
					URL:       "https://b-pulled.example/mcp",
					Headers:   map[string]string{"Authorization": "Bearer raw-secret-token-xyz"},
				},
			},
		}); err == nil {
			t.Fatalf("expected error on plaintext secret in pull update")
		}
		if got := Load(cfgPath).AI.ManagedMCPServers[0].URL; got != "https://a-old.example/mcp" {
			t.Fatalf("secret-rejected pull batch partially modified m-a: %s", got)
		}

		// 3. Valid batch updates m-a & m-b bumping revs while preserving m-sibling & unknown fields!
		prov := &mcpconfig.Provenance{FromScope: mcpconfig.ScopeUser, SourceFile: "/tmp/claude.json"}
		merged, _, err := ApplyPulledManagedMCPServers(cfgPath, []ManagedMCPPullUpdate{
			{
				ID:          "m-a",
				ExpectedRev: 2,
				Spec:        mcpconfig.ServerSpec{Name: "a", Transport: mcpconfig.TransportHTTP, URL: "https://a-pulled.example/mcp"},
				Provenance:  prov,
			},
			{
				ID:          "m-b",
				ExpectedRev: 1,
				Spec:        mcpconfig.ServerSpec{Name: "b", Transport: mcpconfig.TransportHTTP, URL: "https://b-pulled.example/mcp"},
			},
		})
		if err != nil {
			t.Fatalf("ApplyPulledManagedMCPServers failed: %v", err)
		}
		if len(merged) != 3 || merged[0].ManagedRev != 3 || merged[0].URL != "https://a-pulled.example/mcp" || merged[1].ManagedRev != 2 || merged[2].ID != "m-sibling" {
			t.Fatalf("unexpected pull result: %+v", merged)
		}
		rawAfter, _ := os.ReadFile(cfgPath)
		if !strings.Contains(string(rawAfter), `"future_flag"`) || !strings.Contains(string(rawAfter), `"future_ai_key"`) {
			t.Fatalf("ApplyPulledManagedMCPServers lost unknown JSON fields:\n%s", string(rawAfter))
		}
	})

	t.Run("SavePreservingManagedMCP preserves concurrent catalog edits and unknown JSON fields", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "settings.json")
		diskInit := `{
  "theme": "dark",
  "font_size": 13,
  "go_proxy": "https://old.proxy",
  "custom_top_unknown": { "v": 99 },
  "ai": {
    "default_backend": "claude_cli",
    "custom_ai_unknown": ["keep"],
    "managed_mcp_servers": [
      { "id": "m-concurrent", "managed_rev": 1, "name": "concurrent", "transport": "http", "url": "https://concurrent.example/mcp" }
    ]
  }
}`
		if err := os.WriteFile(cfgPath, []byte(diskInit), 0o644); err != nil {
			t.Fatal(err)
		}

		// Window A has stale empty ManagedMCPServers in memory, changes FontSize & clears GoProxy.
		winA := Default()
		winA.Theme = theme.Light
		winA.ThemeMode = "light"
		winA.FontSize = 18
		winA.GoProxy = ""
		winA.AI.ManagedMCPServers = nil

		if err := SavePreservingManagedMCP(cfgPath, winA); err != nil {
			t.Fatalf("SavePreservingManagedMCP failed: %v", err)
		}

		reloaded := Load(cfgPath)
		if reloaded.Theme != theme.Light || reloaded.FontSize != 18 || reloaded.GoProxy != "" {
			t.Fatalf("ordinary preferences not saved cleanly: theme=%s font=%v goproxy=%q", reloaded.Theme, reloaded.FontSize, reloaded.GoProxy)
		}
		if len(reloaded.AI.ManagedMCPServers) != 1 || reloaded.AI.ManagedMCPServers[0].ID != "m-concurrent" {
			t.Fatalf("SavePreservingManagedMCP clobbered concurrent ManagedMCPServers: %+v", reloaded.AI.ManagedMCPServers)
		}

		rawBytes, _ := os.ReadFile(cfgPath)
		var rawDoc map[string]any
		if err := json.Unmarshal(rawBytes, &rawDoc); err != nil {
			t.Fatal(err)
		}
		if _, ok := rawDoc["custom_top_unknown"].(map[string]any); !ok {
			t.Fatalf("SavePreservingManagedMCP dropped custom_top_unknown:\n%s", string(rawBytes))
		}
		aiObj := rawDoc["ai"].(map[string]any)
		if _, ok := aiObj["custom_ai_unknown"].([]any); !ok {
			t.Fatalf("SavePreservingManagedMCP dropped ai.custom_ai_unknown:\n%s", string(rawBytes))
		}

		// Also verify deleting the last server on disk is NOT resurrected by stale SavePreservingManagedMCP!
		if _, _, err := DeleteManagedMCPServer(cfgPath, "m-concurrent", 1); err != nil {
			t.Fatal(err)
		}
		winA.AI.ManagedMCPServers = []mcpconfig.ManagedServer{{
			ID:         "m-concurrent",
			ManagedRev: 1,
			ServerSpec: mcpconfig.ServerSpec{Name: "concurrent", Transport: mcpconfig.TransportHTTP, URL: "https://concurrent.example/mcp"},
		}}
		winA.FontSize = 19
		if err := SavePreservingManagedMCP(cfgPath, winA); err != nil {
			t.Fatalf("SavePreservingManagedMCP after delete failed: %v", err)
		}
		if after := Load(cfgPath); len(after.AI.ManagedMCPServers) != 0 || after.FontSize != 19 {
			t.Fatalf("SavePreservingManagedMCP resurrected deleted server or missed font update: %+v", after.AI.ManagedMCPServers)
		}
	})

	t.Run("malformed ai or managed_mcp_servers JSON type fails without resetting file", func(t *testing.T) {
		badBodies := []struct {
			name string
			body string
		}{
			{name: "ai is string", body: `{"theme":"dark","ai":"not-an-object"}`},
			{name: "ai is array", body: `{"theme":"dark","ai":[1,2,3]}`},
			{name: "ai is null", body: `{"theme":"dark","ai":null}`},
			{name: "managed_mcp_servers is string", body: `{"theme":"dark","ai":{"managed_mcp_servers":"bad"}}`},
			{name: "managed_mcp_servers is object", body: `{"theme":"dark","ai":{"managed_mcp_servers":{}}}`},
		}
		safeSrv := mcpconfig.ManagedServer{
			ID: "m-new",
			ServerSpec: mcpconfig.ServerSpec{
				Name:      "new-srv",
				Transport: mcpconfig.TransportHTTP,
				URL:       "https://new.example/mcp",
			},
		}

		for _, tc := range badBodies {
			t.Run(tc.name, func(t *testing.T) {
				cfgPath := filepath.Join(t.TempDir(), "settings.json")
				if err := os.WriteFile(cfgPath, []byte(tc.body), 0o644); err != nil {
					t.Fatal(err)
				}

				if _, _, err := UpsertManagedMCPServer(cfgPath, safeSrv, 0); err == nil {
					t.Fatalf("UpsertManagedMCPServer succeeded on %s", tc.name)
				}
				if _, _, err := DeleteManagedMCPServer(cfgPath, "m-new", 0); err == nil {
					t.Fatalf("DeleteManagedMCPServer succeeded on %s", tc.name)
				}
				if _, _, err := ApplyPulledManagedMCPServers(cfgPath, []ManagedMCPPullUpdate{{ID: "m-new", ExpectedRev: 1, Spec: safeSrv.ServerSpec}}); err == nil {
					t.Fatalf("ApplyPulledManagedMCPServers succeeded on %s", tc.name)
				}
				if err := SaveManagedMCPServers(cfgPath, []mcpconfig.ManagedServer{safeSrv}); err == nil {
					t.Fatalf("SaveManagedMCPServers succeeded on %s", tc.name)
				}
				if err := SavePreservingManagedMCP(cfgPath, Default()); err == nil {
					t.Fatalf("SavePreservingManagedMCP succeeded on %s", tc.name)
				}

				gotBytes, err := os.ReadFile(cfgPath)
				if err != nil {
					t.Fatal(err)
				}
				if string(gotBytes) != tc.body {
					t.Fatalf("malformed file was modified/reset on error:\ngot:  %s\nwant: %s", string(gotBytes), tc.body)
				}
			})
		}
	})
}
