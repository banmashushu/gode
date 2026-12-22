package ui

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/plugins"
	"gode/internal/theme"
)

func TestPluginRendererPreferenceSettingsUIAndOverrides(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	a, _ := newMediaTestApp(t, map[string][]byte{"main.go": []byte("package main\n")})
	t.Cleanup(a.closePlugins)
	a.cfgPath = filepath.Join(t.TempDir(), "settings.json")
	a.syncPluginConfigSnapshot()

	tt := ui.NewTester(func(c *ui.Context) {
		p := theme.Resolve(theme.Dark, true)
		a.settingsPluginsInstalledTab(c, p)
	}, 960, 720)
	tt.Frame()

	// Default is "plugin" (empty in settings).
	prov := appPluginConfigProvider{st: &a.plugins}
	if got := plugins.NormalizeRendererPreference(prov.RendererPreference("gode.canvas/canvas")); got != plugins.RendererPreferencePlugin {
		t.Fatalf("initial pref = %q, want plugin", got)
	}

	// Click "优先原生渲染" pill in Installed settings tab.
	clickByText := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatalf("click %q failed: %v; visible: %v", label, err, tt.Texts())
		}
		tt.Frame()
	}

	clickByText(a.tr("优先原生渲染", "Prefer Native"))
	if a.cfg.Plugins.RendererPreference != plugins.RendererPreferenceNative {
		t.Fatalf("RendererPreference = %q, want native", a.cfg.Plugins.RendererPreference)
	}
	if got := prov.RendererPreference("gode.canvas/canvas"); got != plugins.RendererPreferenceNative {
		t.Fatalf("provider pref = %q, want native", got)
	}

	// Per-provider override wins over global preference.
	a.setProviderRendererOverride("gode.canvas/canvas", plugins.RendererPreferenceWebView)
	a.setProviderRendererOverride("gode.atlassian/jira_workspace", plugins.RendererPreferenceNative)
	if got := prov.RendererPreference("gode.canvas/canvas"); got != plugins.RendererPreferenceWebView {
		t.Fatalf("overridden pref = %q, want webview", got)
	}

	// Uninstalling a single plugin clears only its overrides.
	a.clearPluginRendererOverrides("gode.atlassian")
	if _, ok := a.cfg.Plugins.RendererOverrides["gode.atlassian/jira_workspace"]; ok {
		t.Fatal("expected gode.atlassian override to be cleared")
	}
	if got := a.cfg.Plugins.RendererOverrides["gode.canvas/canvas"]; got != plugins.RendererPreferenceWebView {
		t.Fatalf("expected gode.canvas override preserved, got %q", got)
	}

	// Reset button in Settings clears remaining per-view overrides.
	tt.Frame()
	clickByText(a.tr("清除单项覆盖 (1)", "Reset Per-View Overrides (1)"))
	if len(a.cfg.Plugins.RendererOverrides) != 0 {
		t.Fatalf("expected overrides cleared, got %+v", a.cfg.Plugins.RendererOverrides)
	}
	if got := prov.RendererPreference("gode.canvas/canvas"); got != plugins.RendererPreferenceNative {
		t.Fatalf("after reset pref = %q, want global native", got)
	}

	// Switch back to Plugin Default.
	clickByText(a.tr("按插件默认", "Plugin Default"))
	if a.cfg.Plugins.RendererPreference != "" {
		t.Fatalf("expected empty RendererPreference for default, got %q", a.cfg.Plugins.RendererPreference)
	}
}
