package ui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/secrets"
	"gode/pkg/godeplugin"
)

func newSettingsTestWindow(t *testing.T, cfgPath string) *App {
	t.Helper()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := NewApp(eng, "", cfgPath)
	cleanupTestApp(t, app)
	return app
}

// openTestWindows makes the apps see each other as open windows and runs what
// they post to the UI thread at once.
func openTestWindows(t *testing.T, apps ...*App) {
	t.Helper()
	for _, app := range apps {
		win := new(mygo.Window)
		registerWindowApp(win, app)
		t.Cleanup(func() { unregisterWindowApp(win) })
		app.setTestPostUIHook(func(fn func()) { fn() })
	}
}

// saveFromAnotherProcess changes the file without the open windows noticing.
func saveFromAnotherProcess(t *testing.T, cfgPath string, edit func(*config.Settings)) {
	t.Helper()
	cfg, base := config.LoadWithBaseline(cfgPath)
	edit(&cfg)
	if _, err := config.SaveChanges(cfgPath, base, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestSavingOneWindowKeepsTheOthersThemeAndPluginLogin(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	a, b := newSettingsTestWindow(t, cfgPath), newSettingsTestWindow(t, cfgPath)

	a.selectTheme("nord", true)
	a.setThemeMode("dark")
	a.cfg.Plugins.Configs["gode.atlassian"] = map[string]string{"authMode": "oauth"}
	a.cfg.Plugins.SecretRefs["gode.atlassian"] = map[string]string{"oauthAccessToken": "keychain:demo"}
	a.persistSettings()

	b.cfg.TabSize = 2
	b.persistSettings()
	b.setClaudeAutoCompact("demo-model", "auto")

	got := config.Load(cfgPath)
	if got.DarkTheme != "nord" || got.ThemeMode != "dark" {
		t.Errorf("theme lost: mode=%q dark=%q", got.ThemeMode, got.DarkTheme)
	}
	if got.Plugins.Configs["gode.atlassian"]["authMode"] != "oauth" || got.Plugins.SecretRefs["gode.atlassian"]["oauthAccessToken"] == "" {
		t.Errorf("plugin login lost: %+v", got.Plugins)
	}
	if got.TabSize != 2 || got.AI.ClaudeAutoCompact["demo-model"] != "auto" {
		t.Errorf("second window's own changes lost: tab=%d compact=%v", got.TabSize, got.AI.ClaudeAutoCompact)
	}
}

// A window opened before a logout still holds the old references. Logging in
// again there yields the same ones, which have to reach the file regardless.
func TestLoginAndThemeChosenInAnOlderWindowAreSaved(t *testing.T) {
	restore := secrets.SetBackendForTest(&memPRSecretBackend{})
	t.Cleanup(restore)
	const id = "gode.atlassian"
	login := godeplugin.HostPersistStateParams{
		Config:  map[string]string{"authMode": "oauth2", "oauthAccountName": "demo"},
		Secrets: map[string]string{"oauthAccessToken": "token"},
	}
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	first := newSettingsTestWindow(t, cfgPath)
	first.applyPluginPersistedState(id, login)
	a, b := newSettingsTestWindow(t, cfgPath), newSettingsTestWindow(t, cfgPath)

	a.applyPluginPersistedState(id, godeplugin.HostPersistStateParams{
		Config:        map[string]string{"authMode": "", "oauthAccountName": ""},
		DeleteSecrets: []string{"oauthAccessToken"},
	})
	a.selectTheme("nord", true)
	if got := config.Load(cfgPath).Plugins; got.Configs[id]["authMode"] != "" || len(got.SecretRefs[id]) != 0 {
		t.Fatalf("logout not saved: %+v", got)
	}

	b.applyPluginPersistedState(id, login)
	b.selectTheme("dark", true)
	got := config.Load(cfgPath)
	if got.Plugins.Configs[id]["authMode"] != "oauth2" || got.Plugins.Configs[id]["oauthAccountName"] != "demo" || got.Plugins.SecretRefs[id]["oauthAccessToken"] == "" {
		t.Errorf("new login not saved: %+v", got.Plugins)
	}
	if got.DarkTheme != "dark" {
		t.Errorf("chosen theme not saved: %q", got.DarkTheme)
	}
}

func TestReopenedProjectStaysInRecentsAfterClearing(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	a, b := newSettingsTestWindow(t, cfgPath), newSettingsTestWindow(t, cfgPath)
	if !a.forgetRecentProject("") {
		t.Fatal("could not clear recents")
	}
	b.adoptRecentWorkspaces(nil) // what forgetRecentProject posts to other windows
	ws := a.eng.RootDir()
	config.RecordRecentWorkspace(&a.cfg, ws)
	a.persistSettings()
	b.cfg.TabSize = 2
	b.persistSettings()
	if got := config.Load(cfgPath).RecentWorkspaces; len(got) != 1 || filepath.Base(got[0]) != filepath.Base(ws) {
		t.Errorf("got %v, want only %s", got, ws)
	}
}

// An App without a settings path must not fall back to the user's real file,
// and the tests must not see the real home directory in the first place.
func TestAppsWithoutSettingsPathLeaveUserSettingsAlone(t *testing.T) {
	if !homeIsTemporary() {
		t.Fatalf("tests save to the real settings at %s", config.DefaultPath())
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	path := config.DefaultPath()
	want := `{"theme":"nord"}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: config.Default()}
	a.persistSettings()
	a.setClaudeAutoCompact("demo-model", "auto")
	if raw, _ := os.ReadFile(path); string(raw) != want {
		t.Errorf("default settings were overwritten:\n%s", raw)
	}
}

// A window that failed to read the settings holds the default permission mode.
// Saving some other preference there must not loosen the mode elsewhere.
func TestSavingOtherPreferencesDoesNotSpreadMCPMode(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	a, b := newSettingsTestWindow(t, cfgPath), newSettingsTestWindow(t, cfgPath)
	openTestWindows(t, a, b)
	a.cfg.MCPMode = "Deny"
	a.persistSettings()
	if b.cfg.MCPMode != "Deny" {
		t.Fatalf("changed mode not shared: %q", b.cfg.MCPMode)
	}

	broken, base := config.LoadWithBaseline(t.TempDir()) // a directory cannot be read
	b.cfg, b.cfgBase = broken, base
	b.cfg.TabSize = 2
	b.persistSettings()
	if got := config.Load(cfgPath); a.cfg.MCPMode != "Deny" || got.MCPMode != "Deny" || got.TabSize != 2 {
		t.Errorf("window=%q file=%q tab=%d", a.cfg.MCPMode, got.MCPMode, got.TabSize)
	}
}

// A window that takes over a value from another one has not edited it, so its
// next save must not put that value back over a newer one.
func TestSharedPreferencesAreNotSavedAsOwnEdits(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	a := newSettingsTestWindow(t, cfgPath)
	saveFromAnotherProcess(t, cfgPath, func(s *config.Settings) { s.AI.ClaudeAutoCompact = map[string]string{"m2": "auto"} })
	b := newSettingsTestWindow(t, cfgPath)
	openTestWindows(t, a, b)

	a.cfg.MCPMode = "Auto"
	a.persistSettings()
	a.setClaudeAutoCompact("m1", "auto")
	a.setAIChatFontSize(15)
	a.setGoplsBgHibernateSec(60)
	a.setGenerateFollowUps(true)
	if b.cfg.MCPMode != "Auto" || len(b.cfg.AI.ClaudeAutoCompact) != 2 || b.cfg.AI.ChatFontSize != 15 || b.cfg.GoplsBgHibernateSec != 60 || !b.cfg.AI.GenerateFollowUps {
		t.Fatalf("not shared: mode=%q compact=%v font=%v hibernate=%d follow-ups=%v", b.cfg.MCPMode,
			b.cfg.AI.ClaudeAutoCompact, b.cfg.AI.ChatFontSize, b.cfg.GoplsBgHibernateSec, b.cfg.AI.GenerateFollowUps)
	}

	saveFromAnotherProcess(t, cfgPath, func(s *config.Settings) {
		s.MCPMode = "Deny"
		s.AI.ClaudeAutoCompact = map[string]string{"m1": "100000", "m2": "auto"}
		s.AI.ChatFontSize = 18
		s.GoplsBgHibernateSec = 120
		s.AI.GenerateFollowUps = false
	})
	b.cfg.TabSize = 2
	b.persistSettings()
	got := config.Load(cfgPath)
	if got.MCPMode != "Deny" || got.AI.ClaudeAutoCompact["m1"] != "100000" || got.AI.ClaudeAutoCompact["m2"] != "auto" ||
		got.AI.ChatFontSize != 18 || got.GoplsBgHibernateSec != 120 || got.AI.GenerateFollowUps || got.TabSize != 2 {
		t.Errorf("newer values replaced: mode=%q compact=%v font=%v hibernate=%d follow-ups=%v tab=%d", got.MCPMode,
			got.AI.ClaudeAutoCompact, got.AI.ChatFontSize, got.GoplsBgHibernateSec, got.AI.GenerateFollowUps, got.TabSize)
	}
}

func TestResetThemesReplacesAnotherWindowsChoice(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	a, b := newSettingsTestWindow(t, cfgPath), newSettingsTestWindow(t, cfgPath)
	a.setThemeMode("dark")
	b.selectTheme("nord", true)
	a.resetThemes()
	if got := config.Load(cfgPath); got.ThemeMode != "system" || got.DarkTheme != "dark" || got.LightTheme != "light" {
		t.Errorf("mode=%q dark=%q light=%q", got.ThemeMode, got.DarkTheme, got.LightTheme)
	}
}

// The window that logs out may have been opened before the login.
func TestLogoutInAnOlderWindowIsSaved(t *testing.T) {
	t.Cleanup(secrets.SetBackendForTest(&memPRSecretBackend{}))
	const id = "gode.atlassian"
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	a, b := newSettingsTestWindow(t, cfgPath), newSettingsTestWindow(t, cfgPath)
	b.applyPluginPersistedState(id, godeplugin.HostPersistStateParams{
		Config:  map[string]string{"authMode": "oauth2", "site": "demo"},
		Secrets: map[string]string{"oauthAccessToken": "token", "other": "token"},
	})
	a.applyPluginPersistedState(id, godeplugin.HostPersistStateParams{
		Config:        map[string]string{"authMode": ""},
		DeleteSecrets: []string{"oauthAccessToken"},
	})
	got := config.Load(cfgPath).Plugins
	if cfg, refs := got.Configs[id], got.SecretRefs[id]; len(cfg) != 1 || cfg["site"] != "demo" || len(refs) != 1 || refs["other"] == "" {
		t.Errorf("configs=%v refs=%v", cfg, refs)
	}
}

// Presets made from the same template must keep their own API keys: one stored
// for a preset may never be sent to the address of another, neither when two
// windows add one each nor when a window still shows a preset deleted elsewhere.
func TestPresetsFromOneTemplateKeepTheirOwnKeys(t *testing.T) {
	t.Cleanup(secrets.SetBackendForTest(&memPRSecretBackend{}))
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	add := func(app *App, url, key string) {
		app.startNewAIPresetDraft("custom", "Demo", url, "m", "")
		app.ai.presetKeyInput = key
	}
	check := func(app *App, url, wantKey string) {
		t.Helper()
		for _, preset := range app.cfg.AI.Presets {
			if preset.BaseURL == url {
				if key, _ := secrets.Resolve(secrets.ServiceAI, preset.KeyRef); key != wantKey {
					t.Errorf("%s gets key %q, want %q", url, key, wantKey)
				}
				return
			}
		}
		t.Errorf("%s is gone", url)
	}
	a, b := newSettingsTestWindow(t, cfgPath), newSettingsTestWindow(t, cfgPath)
	add(a, "https://company.example", "company-key")
	draft, err := a.buildEffectiveDraftPreset() // what "Test" does
	if err != nil {
		t.Fatal(err)
	}
	a.ai.presetDraft, a.ai.presetKeyInput = draft, ""
	add(b, "https://proxy.example", "proxy-key")
	b.saveAIPresetDraft()
	a.saveAIPresetDraft()

	reopened := newSettingsTestWindow(t, cfgPath)
	check(reopened, "https://company.example", "company-key")
	check(reopened, "https://proxy.example", "proxy-key")

	reopened.cfg.AI.Presets = slices.DeleteFunc(slices.Clone(reopened.cfg.AI.Presets), func(preset config.AIProviderPreset) bool {
		return preset.BaseURL == "https://company.example" && ai.DeleteAPIKey(preset.KeyRef) == nil
	})
	reopened.persistSettings()
	add(reopened, "https://new.example", "new-key")
	reopened.saveAIPresetDraft()
	check(a, "https://company.example", "")
	check(reopened, "https://new.example", "new-key")
}

// The editor shows a $VARIABLE, so emptying the field removes it. A key in the
// keychain is not shown, and an empty field keeps it.
func TestClearingPresetKeyInEditor(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	a := newSettingsTestWindow(t, cfgPath)
	a.cfg.AI.Presets = []config.AIProviderPreset{
		{ID: "env", Name: "Env", BaseURL: "https://env.example", KeyRef: "$OPENAI_API_KEY"},
		{ID: "stored", Name: "Stored", BaseURL: "https://stored.example", KeyRef: "keychain:stored"},
	}
	for i := range a.cfg.AI.Presets {
		a.editAIPreset(i)
		if shown := a.ai.presetKeyInput; (shown != "") != (i == 0) {
			t.Fatalf("editor shows key %q for preset %d", shown, i)
		}
		a.ai.presetKeyInput = ""
		a.saveAIPresetDraft()
	}
	got := config.Load(cfgPath).AI.Presets
	if len(got) != 2 || got[0].KeyRef != "" || got[1].KeyRef != "keychain:stored" {
		t.Errorf("got %+v", got)
	}
}

// Trying out a $VARIABLE does not give up the key in the keychain.
func TestTestingPresetKeepsItsStoredKey(t *testing.T) {
	t.Setenv("GODE_TEST_PRESET_KEY", "")
	a := newSettingsTestWindow(t, filepath.Join(t.TempDir(), "settings.json"))
	a.cfg.AI.Presets = []config.AIProviderPreset{{ID: "stored", Name: "Stored", BaseURL: "https://stored.example.invalid", KeyRef: "keychain:stored"}}
	a.editAIPreset(0)
	a.ai.presetKeyInput = "$GODE_TEST_PRESET_KEY"
	a.testAIPresetDraft()
	a.ai.presetKeyInput = ""
	a.saveAIPresetDraft()
	if got := a.cfg.AI.Presets[0].KeyRef; got != "keychain:stored" {
		t.Errorf("key reference is %q", got)
	}
}

// Saving goes to the preset that was opened, or adds the new one, even if
// another preset was deleted in the meantime.
func TestDeletingPresetWhileEditingAnother(t *testing.T) {
	names := func(a *App) string {
		var out []string
		for _, preset := range config.Load(a.cfgPath).AI.Presets {
			out = append(out, preset.ID+"="+preset.Name)
		}
		return strings.Join(out, " ")
	}
	for _, tc := range []struct {
		edit, remove int
		want         string
	}{
		{edit: 1, remove: 0, want: "two=Edited three=Three"},
		{edit: 1, remove: 2, want: "one=One two=Edited"},
		{edit: 3, remove: 0, want: "two=Two three=Three new=Edited"},
	} {
		a := newSettingsTestWindow(t, filepath.Join(t.TempDir(), "settings.json"))
		a.cfg.AI.Presets = []config.AIProviderPreset{
			{ID: "one", Name: "One", BaseURL: "https://one.example"},
			{ID: "two", Name: "Two", BaseURL: "https://two.example"},
			{ID: "three", Name: "Three", BaseURL: "https://three.example"},
		}
		if tc.edit < len(a.cfg.AI.Presets) {
			a.editAIPreset(tc.edit)
		} else {
			a.openAIPresetEditor(tc.edit, config.AIProviderPreset{ID: "new", BaseURL: "https://new.example"})
		}
		a.ai.presetDraft.Name = "Edited"
		a.deleteAIPreset(tc.remove)
		a.saveAIPresetDraft()
		if got := names(a); got != tc.want {
			t.Errorf("edit %d, delete %d: got %q, want %q", tc.edit, tc.remove, got, tc.want)
		}
	}
}
