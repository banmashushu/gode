package ui

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/theme"
)

func TestDepsM3SidebarRenderingFilteringAndOutputDrawer(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/demo\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	// Detect real Go module in temp workspace without launching external processes.
	app.refreshDepsModules(false)
	if len(app.depsModules) != 1 {
		t.Fatalf("expected 1 detected Go module, got %d (%+v)", len(app.depsModules), app.depsModules)
	}
	if app.depsModules[0].ProviderID != "go" || app.depsModules[0].Name != "example.com/demo" {
		t.Fatalf("unexpected detected module: %+v", app.depsModules[0])
	}
	// Attach synthetic Profiles so the Profiles + Skip Tests bar renders as well.
	app.depsModules[0].Profiles = []string{"dev", "prod"}
	mod := app.depsModules[0]

	// Inject synthetic DependencyGraph with direct, indirect, outdated, and vulnerable nodes.
	vuln := deps.VulnAlert{
		ID:           "GO-2025-1234",
		Aliases:      []string{"CVE-2025-9999"},
		Summary:      "Remote input validation flaw in demo dependency",
		Module:       "github.com/spf13/cobra",
		FoundVersion: "v1.7.0",
		FixedVersion: "v1.8.1",
		CallStack:    []string{"example.com/demo.main", "github.com/spf13/cobra.Execute"},
	}
	graph := &deps.DependencyGraph{
		ProviderID: "go",
		Module:     mod,
		Env: deps.ToolchainEnv{
			Tool:     "go",
			Version:  "1.24.1",
			Home:     "/usr/local/go",
			CacheDir: "/tmp/gomodcache",
			Vars: map[string]string{
				"GOPROXY": "https://goproxy.cn,direct",
			},
		},
		Nodes: []*deps.DependencyNode{
			{
				ID:            "github.com/spf13/cobra",
				Name:          "github.com/spf13/cobra",
				Version:       "v1.7.0",
				LatestVersion: "v1.8.1",
				Direct:        true,
				Scope:         "direct",
				LocalPath:     ws,
				Vulns:         []deps.VulnAlert{vuln},
				Children: []*deps.DependencyNode{
					{
						ID:      "github.com/inconshreveable/mousetrap",
						Name:    "github.com/inconshreveable/mousetrap",
						Version: "v1.1.0",
						Direct:  false,
						Scope:   "indirect",
					},
				},
			},
			{
				ID:      "golang.org/x/sync",
				Name:    "golang.org/x/sync",
				Version: "v0.9.0",
				Direct:  true,
				Scope:   "direct",
			},
			{
				ID:      "gopkg.in/yaml.v3",
				Name:    "gopkg.in/yaml.v3",
				Version: "v3.0.1",
				Direct:  false,
				Scope:   "indirect",
			},
		},
		Vulns: []deps.VulnAlert{vuln},
	}
	app.depsGraphs[mod.ManifestPath] = graph

	// Verify vulnerability tooltip formatting includes CVE ID, alias, summary, fixed version & callstack.
	tip := formatVulnAlertsTooltip([]deps.VulnAlert{vuln})
	for _, want := range []string{"GO-2025-1234", "CVE-2025-9999", "Remote input validation flaw", "Fixed: v1.8.1", "cobra.Execute"} {
		if !strings.Contains(tip, want) {
			t.Fatalf("expected vuln tooltip to contain %q, got:\n%s", want, tip)
		}
	}

	pal := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.depsSidebarBody(c, pal)
		})
	}, 320, 760)
	tt.Frame()
	tt.Frame()

	// 1. Verify top toolbar, toolchain chip, provider badge, profiles, actions, deps, outdated & CVE badges.
	for _, want := range []string{
		"直接依赖",
		"检查更新",
		"安全审计",
		"离线 (-o)",
		"Go 1.24.1 · GOPROXY=https://goproxy.cn,direct",
		"GO",
		"example.com/demo",
		"Profiles",
		"dev",
		"prod",
		"Skip Tests",
		"Lifecycle / Actions",
		"Sync / Tidy (go mod tidy)",
		"Dependencies",
		"github.com/spf13/cobra",
		"v1.7.0",
		"↑ v1.8.1",
		"⚠ 1",
		"golang.org/x/sync",
		"gopkg.in/yaml.v3",
		"indirect",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected deps sidebar to contain %q; texts=%v", want, tt.Texts())
		}
	}

	// 2. Verify Direct-only toggle hides indirect dependencies.
	if err := tt.Click("直接依赖"); err != nil {
		t.Fatalf("click 直接依赖: %v", err)
	}
	tt.Frame()
	if !app.depsDirectOnly {
		t.Fatalf("expected app.depsDirectOnly=true after click")
	}
	if tt.HasText("gopkg.in/yaml.v3") {
		t.Fatalf("expected indirect dep gopkg.in/yaml.v3 to be hidden when direct-only is enabled")
	}
	if !tt.HasText("github.com/spf13/cobra") || !tt.HasText("golang.org/x/sync") {
		t.Fatalf("expected direct deps to remain visible when direct-only is enabled")
	}

	// Toggle Direct-only back off and verify indirect dep returns.
	if err := tt.Click("直接依赖"); err != nil {
		t.Fatalf("click 直接依赖 (off): %v", err)
	}
	tt.Frame()
	if app.depsDirectOnly {
		t.Fatalf("expected app.depsDirectOnly=false after second click")
	}
	if !tt.HasText("gopkg.in/yaml.v3") {
		t.Fatalf("expected indirect dep gopkg.in/yaml.v3 visible again after disabling direct-only")
	}

	// 3. Verify profile & option toggles update App state cleanly.
	if err := tt.Click("dev"); err != nil {
		t.Fatalf("click dev profile: %v", err)
	}
	tt.Frame()
	if !app.depsActiveProfiles[mod.ManifestPath]["dev"] {
		t.Fatalf("expected profile 'dev' active")
	}
	if err := tt.Click("Skip Tests"); err != nil {
		t.Fatalf("click Skip Tests: %v", err)
	}
	tt.Frame()
	if !app.depsSkipTests {
		t.Fatalf("expected app.depsSkipTests=true")
	}
	if err := tt.Click("离线 (-o)"); err != nil {
		t.Fatalf("click 离线 (-o): %v", err)
	}
	tt.Frame()
	if !app.depsOffline {
		t.Fatalf("expected app.depsOffline=true")
	}

	// 4. Verify search query filters the dependency list (and matching transitive children auto-expand).
	app.depsFilterQuery = "sync"
	tt.Frame()
	if !tt.HasText("golang.org/x/sync") {
		t.Fatalf("expected matching dep golang.org/x/sync under filter 'sync'")
	}
	if tt.HasText("github.com/spf13/cobra") || tt.HasText("gopkg.in/yaml.v3") {
		t.Fatalf("expected non-matching deps hidden under filter 'sync'; texts=%v", tt.Texts())
	}

	// Transitive child query auto-expands parent to surface the child match.
	app.depsFilterQuery = "mousetrap"
	tt.Frame()
	if !tt.HasText("github.com/spf13/cobra") || !tt.HasText("github.com/inconshreveable/mousetrap") {
		t.Fatalf("expected transitive child match to auto-expand parent; texts=%v", tt.Texts())
	}
	app.depsFilterQuery = ""
	tt.Frame()

	// 5. Verify Toolchain Env chip opens Settings on the LSP/Toolchain page.
	if err := tt.Click("Go 1.24.1 · GOPROXY=https://goproxy.cn,direct"); err != nil {
		t.Fatalf("click toolchain chip: %v", err)
	}
	tt.Frame()
	if !app.settingsOpen || app.settingsPage != "lsp" {
		t.Fatalf("expected toolchain chip click to open settings lsp page, got open=%v page=%q", app.settingsOpen, app.settingsPage)
	}
	app.settingsOpen = false

	// 6. Verify Action Output drawer renders and clears cleanly.
	app.depsActionRunning = false
	app.depsActionTitle = "example.com/demo · Sync / Tidy (go mod tidy)"
	app.depsActionOutput = "go: downloading golang.org/x/sync v0.9.0\ngo mod tidy completed."
	tt.Frame()
	for _, want := range []string{
		"example.com/demo · Sync / Tidy (go mod tidy)",
		"go mod tidy completed.",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected action output drawer to render %q; texts=%v", want, tt.Texts())
		}
	}

	// Click clear/close button and verify drawer disappears without panicking.
	if err := tt.Click("清空并关闭输出"); err != nil {
		t.Fatalf("click clear output button: %v", err)
	}
	tt.Frame()
	tt.Frame()
	if app.depsActionOutput != "" || app.depsActionTitle != "" {
		t.Fatalf("expected action output cleared, got title=%q out=%q", app.depsActionTitle, app.depsActionOutput)
	}
	if tt.HasText("go mod tidy completed.") {
		t.Fatalf("expected cleared output drawer to disappear; texts=%v", tt.Texts())
	}

	// Also verify running state renders Cancel button and invokes cancel callback cleanly.
	canceled := false
	app.depsActionRunning = true
	app.depsActionTitle = "example.com/demo · Running..."
	app.depsActionOutput = "building..."
	app.depsActionCancel = func() { canceled = true }
	tt.Frame()
	if !tt.HasText("取消") {
		t.Fatalf("expected Cancel button while action is running; texts=%v", tt.Texts())
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("click Cancel button: %v", err)
	}
	tt.Frame()
	if !canceled {
		t.Fatalf("expected Cancel button to invoke depsActionCancel")
	}
}

type stubDepsProvider struct {
	id      string
	lastEnv map[string]string
}

func (s *stubDepsProvider) ID() string                                    { return s.id }
func (s *stubDepsProvider) DisplayName() string                           { return s.id }
func (s *stubDepsProvider) Detect(string) ([]deps.ModuleDescriptor, bool) { return nil, false }
func (s *stubDepsProvider) LoadGraph(context.Context, deps.ModuleDescriptor) (*deps.DependencyGraph, error) {
	return nil, nil
}
func (s *stubDepsProvider) ExternalLibraries(context.Context, deps.ModuleDescriptor) ([]deps.ExternalLibRoot, error) {
	return nil, nil
}
func (s *stubDepsProvider) Actions(deps.ModuleDescriptor) []deps.BuildAction {
	return []deps.BuildAction{{ID: "noop", Label: "Noop"}}
}
func (s *stubDepsProvider) RunAction(_ context.Context, _ deps.ModuleDescriptor, _ string, opts deps.ActionOpts, _ io.Writer) error {
	s.lastEnv = cloneStringMap(opts.Env)
	return nil
}
func (s *stubDepsProvider) CheckUpdates(context.Context, deps.ModuleDescriptor) ([]deps.OutdatedDep, error) {
	return nil, nil
}

func TestDepsM3GraphDecorationMergeAndToolchainEnv(t *testing.T) {
	t.Parallel()
	// 1. Verify applyOutdatedToGraph, applyVulnsToGraph, and preserveGraphDecorations.
	oldGraph := &deps.DependencyGraph{
		Nodes: []*deps.DependencyNode{
			{ID: "mod/a", Name: "mod/a", Version: "v1.0.0", Direct: true},
			{ID: "mod/b", Name: "mod/b", Version: "v2.0.0", Direct: true},
		},
	}
	applyOutdatedToGraph(oldGraph, []deps.OutdatedDep{
		{ID: "mod/a", Current: "v1.0.0", Latest: "v1.2.0", Direct: true},
		{ID: "mod/b", Current: "v2.0.0", Latest: "v2.1.0", Direct: true},
	})
	applyVulnsToGraph(oldGraph, []deps.VulnAlert{
		{ID: "GO-2025-0001", Module: "mod/a", FoundVersion: "v1.0.0", FixedVersion: "v1.2.0"},
	})
	if oldGraph.Nodes[0].LatestVersion != "v1.2.0" || len(oldGraph.Nodes[0].Vulns) != 1 {
		t.Fatalf("expected outdated+vuln applied to mod/a, got %+v", oldGraph.Nodes[0])
	}

	// Reload where mod/a was upgraded to v1.2.0 (stale LatestVersion/Vulns must clear)
	// while mod/b stayed at v2.0.0 (LatestVersion v2.1.0 must be preserved).
	reloaded := &deps.DependencyGraph{
		Nodes: []*deps.DependencyNode{
			{ID: "mod/a", Name: "mod/a", Version: "v1.2.0", Direct: true},
			{ID: "mod/b", Name: "mod/b", Version: "v2.0.0", Direct: true},
		},
	}
	preserveGraphDecorations(oldGraph, reloaded)
	if reloaded.Nodes[0].LatestVersion != "" || len(reloaded.Nodes[0].Vulns) != 0 {
		t.Fatalf("expected upgraded mod/a to drop stale decorations, got %+v", reloaded.Nodes[0])
	}
	if reloaded.Nodes[1].LatestVersion != "v2.1.0" {
		t.Fatalf("expected unchanged mod/b to preserve LatestVersion=v2.1.0, got %q", reloaded.Nodes[1].LatestVersion)
	}

	// 2. Verify syncDepsToolchainEnv passes GoToolchainEnv to "go" and MavenToolchainEnv to "maven"/"gradle".
	ws := writeWorkspace(t, map[string]string{
		"go.mod": "module example.com/envtest\n\ngo 1.24\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	goStub := &stubDepsProvider{id: "go"}
	mvnStub := &stubDepsProvider{id: "maven"}
	grdStub := &stubDepsProvider{id: "gradle"}
	eng.RegisterDepsProvider(goStub)
	eng.RegisterDepsProvider(mvnStub)
	eng.RegisterDepsProvider(grdStub)

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.GoProxy = "https://goproxy.cn,direct"
	app.cfg.GoPrivate = "corp.example.com/*"
	app.cfg.GoRootOverride = "/custom/goroot"
	app.cfg.JavaHomeOverride = "/custom/jdk21"
	app.syncDepsToolchainEnv()

	if err := eng.DepsRunAction(context.Background(), deps.ModuleDescriptor{ProviderID: "go"}, "noop", deps.ActionOpts{}, io.Discard); err != nil {
		t.Fatalf("go DepsRunAction: %v", err)
	}
	if goStub.lastEnv["GOPROXY"] != "https://goproxy.cn,direct" ||
		goStub.lastEnv["GOPRIVATE"] != "corp.example.com/*" ||
		goStub.lastEnv["GOROOT"] != "/custom/goroot" {
		t.Fatalf("unexpected go toolchain env: %+v", goStub.lastEnv)
	}

	if err := eng.DepsRunAction(context.Background(), deps.ModuleDescriptor{ProviderID: "maven"}, "noop", deps.ActionOpts{}, io.Discard); err != nil {
		t.Fatalf("maven DepsRunAction: %v", err)
	}
	if mvnStub.lastEnv["JAVA_HOME"] != "/custom/jdk21" {
		t.Fatalf("unexpected maven toolchain env: %+v", mvnStub.lastEnv)
	}

	if err := eng.DepsRunAction(context.Background(), deps.ModuleDescriptor{ProviderID: "gradle"}, "noop", deps.ActionOpts{}, io.Discard); err != nil {
		t.Fatalf("gradle DepsRunAction: %v", err)
	}
	if grdStub.lastEnv["JAVA_HOME"] != "/custom/jdk21" {
		t.Fatalf("unexpected gradle toolchain env: %+v", grdStub.lastEnv)
	}
}

func TestDepsM3SettingsToolchainPersistence(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/tc\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "Ask", cfgPath)
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	// Render the full settingsGoLSPPage in a tall viewport so all toolchain inputs are directly interactive.
	pal := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Scroll(c).Fill().Children(func() {
			ui.Column(c).FillWidth().Padding(16).Gap(12).Children(func() {
				app.settingsGoLSPPage(c, pal)
			})
		})
	}, 900, 1400)
	tt.Frame()

	for _, want := range []string{
		"构建与依赖工具链 (Build Systems & Toolchains)",
		"GOPROXY",
		"GOPRIVATE",
		"GOROOT",
		"Maven settings.xml",
		"Maven 本地仓库",
		"JAVA_HOME",
		"保存并应用",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expected settings Go/LSP page to contain %q; texts=%v", want, tt.Texts())
		}
	}

	typeInto := func(inputLabel, text string) {
		t.Helper()
		if err := tt.Click(inputLabel); err != nil {
			t.Fatalf("click input %q: %v", inputLabel, err)
		}
		tt.Frame()
		tt.Type(text)
		tt.Frame()
	}

	typeInto("GOPROXY 输入", "https://goproxy.cn,direct")
	typeInto("GOPRIVATE 输入", "corp.example.com/*")
	typeInto("Maven settings.xml 输入", "/opt/corp/settings.xml")

	if err := tt.Click("保存并应用"); err != nil {
		t.Fatalf("click 保存并应用: %v", err)
	}
	tt.Frame()

	if app.cfg.GoProxy != "https://goproxy.cn,direct" {
		t.Fatalf("app.cfg.GoProxy = %q, want %q", app.cfg.GoProxy, "https://goproxy.cn,direct")
	}
	if app.cfg.GoPrivate != "corp.example.com/*" {
		t.Fatalf("app.cfg.GoPrivate = %q, want %q", app.cfg.GoPrivate, "corp.example.com/*")
	}
	if app.cfg.MavenSettingsPath != "/opt/corp/settings.xml" {
		t.Fatalf("app.cfg.MavenSettingsPath = %q, want %q", app.cfg.MavenSettingsPath, "/opt/corp/settings.xml")
	}
	if len(app.pendingToasts) == 0 {
		t.Fatalf("expected save confirmation toast to be queued")
	}

	// Reload persisted settings.json from disk and verify values survived serialization.
	reloaded := config.Load(cfgPath)
	if reloaded.GoProxy != "https://goproxy.cn,direct" {
		t.Fatalf("persisted GoProxy = %q, want %q", reloaded.GoProxy, "https://goproxy.cn,direct")
	}
	if reloaded.GoPrivate != "corp.example.com/*" {
		t.Fatalf("persisted GoPrivate = %q, want %q", reloaded.GoPrivate, "corp.example.com/*")
	}
	if reloaded.MavenSettingsPath != "/opt/corp/settings.xml" {
		t.Fatalf("persisted MavenSettingsPath = %q, want %q", reloaded.MavenSettingsPath, "/opt/corp/settings.xml")
	}
}

func TestDepsM3MultiModuleAndEmptyStateRendering(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"README.md": "# empty workspace\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")

	pal := theme.Resolve(theme.Light, false)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.depsSidebarBody(c, pal)
		})
	}, 260, 680)
	tt.Frame()

	// Empty state renders cleanly when no modules are detected.
	if !tt.HasText("未检测到构建模块") {
		t.Fatalf("expected empty state message; texts=%v", tt.Texts())
	}

	// Populate a multi-module Maven parent + child descriptor to test nested rendering & badges.
	childMod := deps.ModuleDescriptor{
		ProviderID:   "maven",
		Name:         "demo-api",
		Version:      "1.0.0",
		RootDir:      filepath.Join(ws, "demo-api"),
		ManifestPath: filepath.Join(ws, "demo-api", "pom.xml"),
	}
	parentMod := deps.ModuleDescriptor{
		ProviderID:   "maven",
		Name:         "demo-parent",
		Version:      "1.0.0",
		RootDir:      ws,
		ManifestPath: filepath.Join(ws, "pom.xml"),
		Children:     []deps.ModuleDescriptor{childMod},
	}
	app.depsModules = []deps.ModuleDescriptor{parentMod}
	app.depsGraphs[childMod.ManifestPath] = &deps.DependencyGraph{
		ProviderID: "maven",
		Module:     childMod,
		Nodes: []*deps.DependencyNode{
			{ID: "org.junit:junit-jupiter", Name: "junit-jupiter", Version: "5.11.0", Direct: true, Scope: "test"},
		},
	}
	tt.Frame()

	for _, want := range []string{"MVN", "demo-parent", "demo-api"} {
		if !tt.HasText(want) {
			t.Fatalf("expected multi-module view to contain %q; texts=%v", want, tt.Texts())
		}
	}

	// Expand child module and verify its test-scoped dependency renders.
	if err := tt.Click("demo-api"); err != nil {
		t.Fatalf("click child module demo-api: %v", err)
	}
	tt.Frame()
	if !tt.HasText("junit-jupiter") || !tt.HasText("test") {
		t.Fatalf("expected expanded child module dep junit-jupiter (test); texts=%v", tt.Texts())
	}
}

func TestSettingsLSPEnglishFormattingAndErrorStatus(t *testing.T) {
	ws := writeWorkspace(t, map[string]string{
		"go.mod":  "module example.com/lspen\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "Ask", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	prevLocale := UILocale()
	t.Cleanup(func() { SetUILocale(prevLocale) })
	app.cfg.Locale = "en"
	SetUILocale("en")

	pal := theme.Resolve(theme.Dark, true)
	for _, tc := range []struct {
		name   string
		render func(c *ui.Context)
	}{
		{"editor", func(c *ui.Context) { app.settingsEditorPage(c, pal) }},
		{"lsp", func(c *ui.Context) { app.settingsGoLSPPage(c, pal) }},
	} {
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Scroll(c).Fill().Children(func() {
				ui.Column(c).FillWidth().Padding(16).Gap(12).Children(func() {
					tc.render(c)
				})
			})
		}, 900, 1400)
		tt.Frame()
		for _, txt := range tt.Texts() {
			if strings.Contains(txt, "%!(") {
				t.Fatalf("%s settings page rendered malformed English fmt string: %q", tc.name, txt)
			}
		}
	}

	for _, errStatus := range []string{
		"error: workspace load failed",
		"Error: failed to initialize",
		"failed to start",
		"disconnected",
		"unavailable (missing binary)",
		"not installed",
	} {
		if !isLSPErrorStatus(errStatus) {
			t.Fatalf("expected isLSPErrorStatus(%q) == true", errStatus)
		}
	}
	for _, nonErrStatus := range []string{
		"ready",
		"ready (-mod=readonly)",
		"idle",
		"starting...",
		"indexing...",
		"disabled",
	} {
		if isLSPErrorStatus(nonErrStatus) {
			t.Fatalf("expected isLSPErrorStatus(%q) == false", nonErrStatus)
		}
	}
}
