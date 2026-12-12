package config

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gode/internal/theme"
)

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
