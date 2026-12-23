package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gode/internal/mcpconfig"
	"gode/internal/theme"
)

func writeSettingsFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func saveChanges(t *testing.T, path string, base Baseline, cfg Settings) Baseline {
	t.Helper()
	next, err := SaveChanges(path, base, cfg)
	if err != nil {
		t.Fatalf("SaveChanges: %v", err)
	}
	return next
}

// Two windows load the same file. Whatever one of them saves has to survive a
// later save by the other, which still holds the old values in memory.
func TestSaveChangesKeepsOtherWindowsEdits(t *testing.T) {
	path := writeSettingsFile(t, `{
  "theme": "dark", "theme_mode": "dark", "dark_theme": "dark",
  "disabled_modules": {"lsp": true},
  "plugins": {"configs": {"demo.old": {"site": "old"}}, "secret_refs": {"demo.old": {"token": "keychain:old"}}}
}`)
	a, baseA := LoadWithBaseline(path)
	b, baseB := LoadWithBaseline(path)

	a.DarkTheme, a.Theme = "nord", "nord"
	a.DisabledModules = map[string]bool{}
	a.Plugins.Configs = map[string]map[string]string{
		"demo.old":       {"site": "old"},
		"gode.atlassian": {"authMode": "oauth"},
	}
	a.Plugins.SecretRefs = map[string]map[string]string{"gode.atlassian": {"oauthAccessToken": "keychain:new"}}
	baseA = saveChanges(t, path, baseA, a)

	b.TabSize = 2
	b.Plugins.Configs["demo.old"]["site"] = "changed by b"
	baseB = saveChanges(t, path, baseB, b)

	got := Load(path)
	if got.Theme != "nord" || got.DarkTheme != "nord" {
		t.Errorf("window B put the old theme back: theme=%q dark=%q", got.Theme, got.DarkTheme)
	}
	if got.Plugins.Configs["gode.atlassian"]["authMode"] != "oauth" ||
		got.Plugins.SecretRefs["gode.atlassian"]["oauthAccessToken"] != "keychain:new" {
		t.Errorf("window B dropped the plugin login: %+v", got.Plugins)
	}
	if len(got.Plugins.SecretRefs["demo.old"]) != 0 || got.DisabledModules["lsp"] {
		t.Errorf("window B restored entries window A removed: refs=%v disabled=%v", got.Plugins.SecretRefs, got.DisabledModules)
	}
	if got.TabSize != 2 || got.Plugins.Configs["demo.old"]["site"] != "changed by b" {
		t.Errorf("window B lost its own edits: tab=%d configs=%v", got.TabSize, got.Plugins.Configs)
	}

	// Each window only repeats what it changed since its own last save.
	a.FontSize = 18
	saveChanges(t, path, baseA, a)
	b.Theme, b.DarkTheme = "tokyo", "tokyo"
	saveChanges(t, path, baseB, b)
	got = Load(path)
	if got.FontSize != 18 || got.TabSize != 2 || got.DarkTheme != "tokyo" {
		t.Errorf("later saves: font=%v tab=%d dark=%q", got.FontSize, got.TabSize, got.DarkTheme)
	}
}

// Clearing a value removes its key from the file, so it must count as an edit.
func TestSaveChangesRemovesClearedValues(t *testing.T) {
	path := writeSettingsFile(t, `{"theme":"dark","go_proxy":"https://old.proxy","auto_save":true,
  "keymap_overrides":{"run":"F5"},"plugins":{"future":1,"disabled":{"demo":true}}}`)
	cfg, base := LoadWithBaseline(path)
	cfg.GoProxy = ""
	cfg.AutoSaveMode = "off"
	cfg.KeymapOverrides = map[string]string{}
	cfg.Plugins.Disabled = map[string]bool{}
	saveChanges(t, path, base, cfg)

	got := Load(path)
	if got.GoProxy != "" || got.AutoSaveMode != "off" || got.AutoSave || len(got.KeymapOverrides) != 0 || got.Plugins.Disabled["demo"] {
		t.Errorf("cleared values came back: %+v", got)
	}
	if raw, _ := os.ReadFile(path); !strings.Contains(string(raw), `"future"`) {
		t.Errorf("dropped a field this version does not know:\n%s", raw)
	}
}

// Old files only have `theme`. The values derived from it have to be stored,
// or changing the mode later would lose the chosen dark theme.
func TestSaveChangesStoresMigratedValues(t *testing.T) {
	path := writeSettingsFile(t, `{"theme":"nord"}`)
	cfg, base := LoadWithBaseline(path)
	base = saveChanges(t, path, base, cfg)
	cfg.ThemeMode, cfg.Theme = "light", theme.Light
	saveChanges(t, path, base, cfg)
	if got := Load(path); got.ThemeMode != "light" || got.DarkTheme != "nord" {
		t.Errorf("mode=%q dark=%q", got.ThemeMode, got.DarkTheme)
	}
}

func TestSaveChangesWithoutUsableFile(t *testing.T) {
	t.Run("missing file gets every preference", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "new", "settings.json")
		cfg, base := LoadWithBaseline(path)
		cfg.FontSize = 17
		base = saveChanges(t, path, base, cfg)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		cfg.TabSize = 8
		saveChanges(t, path, base, cfg)
		if got := Load(path); got.FontSize != 17 || got.TabSize != 8 || got.AI.DefaultBackend != "claude_cli" {
			t.Errorf("font=%v tab=%d backend=%q", got.FontSize, got.TabSize, got.AI.DefaultBackend)
		}
	})
	t.Run("a file that could not be read at startup is not reset", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "settings.json")
		if err := os.Mkdir(path, 0o755); err != nil { // reading a directory fails everywhere
			t.Fatal(err)
		}
		cfg, base := LoadWithBaseline(path)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"theme":"nord","dark_theme":"nord","theme_mode":"dark"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg.TabSize = 2
		saveChanges(t, path, base, cfg)
		if got := Load(path); got.DarkTheme != "nord" || got.TabSize != 2 {
			t.Errorf("defaults replaced the saved settings: dark=%q tab=%d", got.DarkTheme, got.TabSize)
		}
	})
	t.Run("a file with trailing data is not reset once repaired", func(t *testing.T) {
		const good = `{"theme":"nord","dark_theme":"nord","theme_mode":"dark","auto_save_mode":"onFocusChange"}`
		path := writeSettingsFile(t, good+"}")
		cfg, base := LoadWithBaseline(path)
		if err := os.WriteFile(path, []byte(good), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg.TabSize = 2
		saveChanges(t, path, base, cfg)
		if got := Load(path); got.DarkTheme != "nord" || got.AutoSaveMode != "onFocusChange" || got.TabSize != 2 {
			t.Errorf("dark=%q auto save=%q tab=%d", got.DarkTheme, got.AutoSaveMode, got.TabSize)
		}
	})
	t.Run("a file recreated by adding an MCP server gets the rest back", func(t *testing.T) {
		path := writeSettingsFile(t, `{"theme":"nord","dark_theme":"nord","theme_mode":"dark"}`)
		cfg, base := LoadWithBaseline(path)
		base = saveChanges(t, path, base, cfg)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if _, _, err := UpsertManagedMCPServer(path, mcpconfig.ManagedServer{ID: "m1", ServerSpec: mcpconfig.ServerSpec{
			Name: "one", Transport: mcpconfig.TransportHTTP, URL: "https://one.example/mcp"}}, 0); err != nil {
			t.Fatal(err)
		}
		cfg.TabSize = 2
		saveChanges(t, path, base, cfg)
		if got := Load(path); got.DarkTheme != "nord" || got.TabSize != 2 || len(got.AI.ManagedMCPServers) != 1 {
			t.Errorf("dark=%q tab=%d servers=%d", got.DarkTheme, got.TabSize, len(got.AI.ManagedMCPServers))
		}
	})
	t.Run("invalid JSON is left alone", func(t *testing.T) {
		path := writeSettingsFile(t, `{"theme":`)
		cfg, base := LoadWithBaseline(path)
		cfg.TabSize = 2
		if _, err := SaveChanges(path, base, cfg); err == nil {
			t.Error("saved over a file that cannot be parsed")
		}
		if raw, _ := os.ReadFile(path); string(raw) != `{"theme":` {
			t.Errorf("file changed: %s", raw)
		}
	})
}

// Every window records the project it opens, so the list is merged by entry.
func TestSaveChangesMergesRecentWorkspaces(t *testing.T) {
	root := t.TempDir()
	dir := func(name string) string { return filepath.Join(root, name) }
	raw, _ := json.Marshal(map[string]any{"recent_workspaces": []string{dir("a"), dir("b")}})
	path := writeSettingsFile(t, string(raw))
	winA, baseA := LoadWithBaseline(path)
	winB, baseB := LoadWithBaseline(path)

	RecordRecentWorkspace(&winB, dir("c"))
	baseB = saveChanges(t, path, baseB, winB)
	if _, err := ForgetRecentWorkspace(path, dir("b")); err != nil {
		t.Fatal(err)
	}
	RecordRecentWorkspace(&winA, dir("d"))
	baseA = saveChanges(t, path, baseA, winA)
	if got, want := Load(path).RecentWorkspaces, []string{dir("d"), dir("c"), dir("a")}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// Opening a forgotten project again brings it back.
	RecordRecentWorkspace(&winB, dir("b"))
	saveChanges(t, path, baseB, winB)
	if got := Load(path).RecentWorkspaces; got[0] != dir("b") || len(got) != 4 {
		t.Errorf("reopened project not first: %v", got)
	}
	if _, err := ForgetRecentWorkspace(path, ""); err != nil {
		t.Fatal(err)
	}
	winA.RecentWorkspaces = nil
	saveChanges(t, path, baseA, winA)
	if got := Load(path).RecentWorkspaces; len(got) != 0 {
		t.Errorf("cleared list came back: %v", got)
	}
}

func TestSaveChangesIgnoresUnexpectedRecentWorkspaces(t *testing.T) {
	ws := t.TempDir()
	path := writeSettingsFile(t, `{"theme":"dark","recent_workspaces":[{"path":"/a"},["/b"],7]}`)
	cfg, base := LoadWithBaseline(path)
	RecordRecentWorkspace(&cfg, ws)
	saveChanges(t, path, base, cfg)
	if got := Load(path).RecentWorkspaces; !slices.Contains(got, ws) {
		t.Errorf("got %v", got)
	}
}

// Presets, agents, registries and Git hosts are lists of records with an id.
// One window adding, removing or editing an entry must not undo another's.
func TestSaveChangesMergesRecordsByID(t *testing.T) {
	path := writeSettingsFile(t, `{"theme":"dark","lsp_servers":{"zig":{"command":"zls"},"lua":{"command":"lua-ls"}},"ai":{"presets":[
  {"id":"one","name":"One","base_url":"https://one.example","model":"m1","key_ref":"$ONE"},
  {"id":"two","name":"Two","base_url":"https://two.example","model":"m2","key_ref":"$TWO"},
  {"id":"three","name":"Three","base_url":"https://three.example","model":"m3","key_ref":"$THREE"}]}}`)
	first, base := LoadWithBaseline(path)
	saveChanges(t, path, base, first) // every window saves once when it opens
	a, baseA := LoadWithBaseline(path)
	b, baseB := LoadWithBaseline(path)

	a.AI.Presets = append(slices.Delete(slices.Clone(a.AI.Presets), 1, 3),
		AIProviderPreset{ID: "new-a", Name: "A", KeyRef: "keychain:a"})
	a.AI.Presets[0].KeyRef = "$ONE_CHANGED"
	delete(a.LSPServers, "zig")
	saveChanges(t, path, baseA, a)

	b.AI.Presets[0].Model = "m1-new"
	b.AI.Presets[2].Model = "m3-new"
	b.AI.Presets = append(b.AI.Presets, AIProviderPreset{ID: "new-b", Name: "B", KeyRef: "keychain:b"})
	zig := b.LSPServers["zig"]
	zig.Args = []string{"--verbose"}
	b.LSPServers["zig"] = zig
	saveChanges(t, path, baseB, b)

	var disk struct {
		LSP map[string]LSPServerSetting `json:"lsp_servers"`
		AI  struct{ Presets []AIProviderPreset }
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range disk.AI.Presets {
		got = append(got, p.ID+" "+p.Model+" "+p.KeyRef)
	}
	want := []string{
		"one m1-new $ONE_CHANGED", // both windows' edits
		"new-a  keychain:a",       // added by A
		"three m3-new $THREE",     // deleted by A, then edited by B: complete, not just the model
		"new-b  keychain:b",       // added by B; "two" stays deleted
	}
	if !slices.Equal(got, want) {
		t.Errorf("presets:\n got %q\nwant %q", got, want)
	}
	if zig := disk.LSP["zig"]; zig.Command != "zls" || len(zig.Args) != 1 || disk.LSP["lua"].Command != "lua-ls" {
		t.Errorf("language servers: %+v", disk.LSP)
	}
}

// Deleting an entry removes all of it, including fields another window added
// after this one had loaded it. An entry both windows added under the same id
// is not a mix of the two either: one's API key would go to the other's URL.
func TestSaveChangesKeepsRecordsWhole(t *testing.T) {
	path := writeSettingsFile(t, `{"theme":"dark","lsp_servers":{"zig":{"command":"zls"}},
"git_pr_hosts":[{"id":"h1","host":"git.example"}],
"ai":{"custom_acps":[{"id":"c1","name":"C","command":"c"}],"presets":[
  {"id":"one","name":"One","base_url":"https://one.example","model":"m1","key_ref":"$ONE"},
  {"id":"two","name":"Two","base_url":"https://two.example","model":"m2"}]}}`)
	first, base := LoadWithBaseline(path)
	saveChanges(t, path, base, first)
	a, baseA := LoadWithBaseline(path)
	b, baseB := LoadWithBaseline(path)

	b.AI.Presets[1].Headers = map[string]string{"X-Demo": "1"}
	b.AI.CustomACPs[0].Args = []string{"--acp"}
	b.GitPRHosts[0].TokenRef = "keychain:h1"
	off := false
	zig := b.LSPServers["zig"]
	zig.Enabled, zig.Args = &off, []string{"-v"}
	b.LSPServers["zig"] = zig
	b.AI.Presets = append(b.AI.Presets, AIProviderPreset{ID: "custom", Name: "Company", BaseURL: "https://company.example", KeyRef: "keychain:custom"})
	saveChanges(t, path, baseB, b)

	a.AI.Presets = append(slices.Clone(a.AI.Presets[:1]), AIProviderPreset{ID: "custom", Name: "Proxy", BaseURL: "https://proxy.example"})
	a.AI.CustomACPs, a.GitPRHosts = nil, nil
	delete(a.LSPServers, "zig")
	saveChanges(t, path, baseA, a)

	root := readRoot(t, path)
	ai := root["ai"].(map[string]any)
	got, _ := json.Marshal([]any{root["lsp_servers"], root["git_pr_hosts"], ai["custom_acps"], ai["presets"].([]any)[1:]})
	want := `[null,null,null,[{"base_url":"https://proxy.example","id":"custom","model":"","name":"Proxy","protocol":""}]]`
	if string(got) != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
}

func TestSaveChangesKeepsNullValues(t *testing.T) {
	path := writeSettingsFile(t, `{"lsp_servers":{"zig":{"command":"zls","init_options":{"a":null,"b":[null]}}}}`)
	cfg, base := LoadWithBaseline(path)
	base = saveChanges(t, path, base, cfg)
	zig := cfg.LSPServers["zig"]
	zig.InitOptions = map[string]any{"a": nil, "b": []any{nil}, "c": nil}
	cfg.LSPServers = map[string]LSPServerSetting{"zig": zig}
	saveChanges(t, path, base, cfg)
	got, _ := json.Marshal(readRoot(t, path)["lsp_servers"].(map[string]any)["zig"].(map[string]any)["init_options"])
	if string(got) != `{"a":null,"b":[null],"c":null}` {
		t.Errorf("got %s", got)
	}
}

func readRoot(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	return root
}

// A value marked as edited is written even if the window held it all along,
// and removed from the file if the window does not have it.
func TestBaselineMarkEdited(t *testing.T) {
	path := writeSettingsFile(t, `{"theme":"dark","tab_size":4}`)
	first, base := LoadWithBaseline(path)
	saveChanges(t, path, base, first)
	a, baseA := LoadWithBaseline(path)
	b, baseB := LoadWithBaseline(path)
	b.TabSize = 2
	b.Plugins.Configs = map[string]map[string]string{"p": {"mode": "oauth", "site": "demo"}, "q": {"x": "1"}}
	saveChanges(t, path, baseB, b)

	before, _ := json.Marshal(baseA)
	edited := baseA.MarkEdited("tab_size").MarkEdited("plugins", "configs", "p", "mode").MarkEdited()
	if after, _ := json.Marshal(baseA); string(after) != string(before) {
		t.Errorf("original changed: %s", after)
	}
	saveChanges(t, path, edited, a)
	got := Load(path)
	if want := map[string]map[string]string{"p": {"site": "demo"}, "q": {"x": "1"}}; got.TabSize != 4 || !reflect.DeepEqual(got.Plugins.Configs, want) {
		t.Errorf("tab=%d configs=%v", got.TabSize, got.Plugins.Configs)
	}
}

// A value taken over from another window is not this window's own edit, so it
// must not replace what a third one saves later.
func TestBaselineMarkSaved(t *testing.T) {
	path := writeSettingsFile(t, `{"theme":"dark","mcp_mode":"Ask","ai":{"claude_auto_compact":{"old":"auto"}}}`)
	first, base := LoadWithBaseline(path)
	saveChanges(t, path, base, first)
	a, baseA := LoadWithBaseline(path)
	a.MCPMode = "Auto"
	a.AI.ClaudeAutoCompact = map[string]string{"new": "auto"}
	baseA = baseA.MarkSaved(a, "mcp_mode").MarkSaved(a, "ai", "claude_auto_compact", "new").MarkSaved(a, "ai", "claude_auto_compact", "old").MarkSaved(a)

	c, baseC := LoadWithBaseline(path)
	c.MCPMode = "Deny"
	c.AI.ClaudeAutoCompact = map[string]string{"old": "100000"}
	saveChanges(t, path, baseC, c)

	a.TabSize = 2
	saveChanges(t, path, baseA, a)
	got := Load(path)
	if got.MCPMode != "Deny" || got.TabSize != 2 || !reflect.DeepEqual(got.AI.ClaudeAutoCompact, map[string]string{"old": "100000"}) {
		t.Errorf("mode=%q tab=%d compact=%v", got.MCPMode, got.TabSize, got.AI.ClaudeAutoCompact)
	}
}

// Presets replace the default ones. One without an API key must not end up with
// the key of the default preset in its place, which would be sent to its URL.
func TestLoadDoesNotMixPresetsWithDefaults(t *testing.T) {
	path := writeSettingsFile(t, `{"theme":"dark",
"ai":{"presets":[{"id":"proxy","name":"Proxy","base_url":"https://proxy.example"},{"id":"bare"}]},
"plugins":{"registries":[{"id":"private","url":"https://plugins.example"}]}}`)
	presets := []AIProviderPreset{{ID: "proxy", Name: "Proxy", BaseURL: "https://proxy.example"}, {ID: "bare"}}
	registries := []PluginRegistryConfig{{ID: "private", URL: "https://plugins.example"}}
	for _, step := range []string{"first load", "after saving"} {
		cfg, base := LoadWithBaseline(path)
		if !reflect.DeepEqual(cfg.AI.Presets, presets) || !reflect.DeepEqual(cfg.Plugins.Registries, registries) {
			t.Errorf("%s: presets %+v, registries %+v", step, cfg.AI.Presets, cfg.Plugins.Registries)
		}
		saveChanges(t, path, base, cfg)
	}

	defaults := Default()
	for _, body := range []string{`{"theme":"dark"}`, `{"theme":"dark","ai":{},"plugins":{}}`, `not json`} {
		cfg := Load(writeSettingsFile(t, body))
		if !reflect.DeepEqual(cfg.AI.Presets, defaults.AI.Presets) || !reflect.DeepEqual(cfg.Plugins.Registries, defaults.Plugins.Registries) {
			t.Errorf("%s: defaults missing: %+v, %+v", body, cfg.AI.Presets, cfg.Plugins.Registries)
		}
	}
	if cfg := Load(writeSettingsFile(t, `{"ai":{"presets":[]}}`)); len(cfg.AI.Presets) != 0 {
		t.Errorf("empty list was filled: %+v", cfg.AI.Presets)
	}
}
