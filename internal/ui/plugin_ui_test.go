package ui

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/plugins"
	"gode/internal/workflow"
	"gode/pkg/godeplugin"
)

func TestPluginTabsMutualExclusionAndWorkflowDefaults(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "", cfgPath)
	defer app.closePlugins()

	// 1. Default settings include official marketplace registry and "branch" workflow mode.
	if app.cfg.Plugins.DefaultWorkflowMode != "branch" {
		t.Fatalf("expected default workflow mode 'branch', got %q", app.cfg.Plugins.DefaultWorkflowMode)
	}
	if len(app.cfg.Plugins.Registries) == 0 || app.cfg.Plugins.Registries[0].URL != config.DefaultOfficialRegistryURL {
		t.Fatalf("expected official marketplace registry configured, got %+v", app.cfg.Plugins.Registries)
	}

	// 2. Opening a plugin tab clears activeDiffKey and activates the plugin tab.
	app.activeDiffKey = "diff:main.go"
	pt := &pluginDocTab{Key: "pdoc:gode-plugin://gode.atlassian/jira/PROJ-1", URI: "gode-plugin://gode.atlassian/jira/PROJ-1", PluginID: "gode.atlassian", Title: "PROJ-1"}
	app.plugins.tabs = append(app.plugins.tabs, pt)
	app.activatePluginTab(pt.Key)
	if app.activeDiffKey != "" || app.activePluginTab() != pt {
		t.Fatalf("activatePluginTab failed: diff=%q plugin=%v", app.activeDiffKey, app.activePluginTab())
	}
	app.closePluginTab(pt.Key)
	if app.activePluginTab() != nil || len(app.plugins.tabs) != 0 {
		t.Fatalf("closePluginTab failed: remaining=%d", len(app.plugins.tabs))
	}

	// 3. One-click workflow modal defaults to ModeNewBranch with all suggested attachments selected.
	app.openPluginWorkflowModal("gode.atlassian", &godeplugin.WorkflowLaunchSpec{
		Title:           "PROJ-123 Refund Guard",
		IssueKey:        "PROJ-123",
		SuggestedBranch: "feat/PROJ-123-refund-guard",
		Prompt:          "Implement refund guard",
		Attachments: []godeplugin.WorkflowAttachmentSpec{
			{Kind: "jira_issue", Label: "PROJ-123", Content: "desc", Selected: true},
			{Kind: "confluence_doc", Label: "Design Spec", Content: "spec", Selected: true},
		},
	})
	if !app.plugins.wfModal.Open || app.plugins.wfModal.Mode != workflow.ModeNewBranch {
		t.Fatalf("expected workflow modal open in ModeNewBranch, got open=%v mode=%s", app.plugins.wfModal.Open, app.plugins.wfModal.Mode)
	}
	if !app.hasBlockingModal() {
		t.Fatal("expected hasBlockingModal=true when workflow modal is open")
	}
	if len(app.plugins.wfModal.SelectedAtt) != 2 || !app.plugins.wfModal.SelectedAtt[0] || !app.plugins.wfModal.SelectedAtt[1] {
		t.Fatalf("expected both Jira and Confluence attachments selected, got %v", app.plugins.wfModal.SelectedAtt)
	}
	app.plugins.wfModal.Open = false

	// 4. Command palette includes Plugin Marketplace entry.
	cmds := app.buildPaletteCommands()
	foundMarket := false
	for _, c := range cmds {
		if c.ID == "plugins-marketplace" {
			foundMarket = true
			break
		}
	}
	if !foundMarket {
		t.Fatal("expected plugins-marketplace command in Command Palette")
	}

	// 5. Permission descriptions are human-readable.
	if desc := describePluginPermission(app, "network:https://*.atlassian.net"); !strings.Contains(desc, "atlassian.net") {
		t.Fatalf("unexpected network permission description: %q", desc)
	}
}

func TestMarketplaceInstallPermissionModalInteractive(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	app := NewApp(eng, "", filepath.Join(t.TempDir(), "settings.json"))
	defer app.closePlugins()

	app.openSettings("plugins")
	app.plugins.market.LoadedOnce = true
	app.plugins.market.SubTab = "discover"
	app.plugins.market.Entries = []plugins.MarketplaceEntry{
		{
			RegistryID:   "local",
			RegistryName: "Local",
			Plugin: plugins.RegistryPlugin{
				ID:      "gode.atlassian",
				Name:    "Atlassian Cloud",
				Latest:  "0.1.0",
				Summary: "Confluence & Jira",
			},
			LatestVersion: &plugins.RegistryVersion{
				Version:     "0.1.0",
				Permissions: []string{"network:https://*.atlassian.net", "workflow:run"},
			},
		},
	}

	tt := ui.NewTester(app.view, 1420, 900)
	tt.Frame()
	if err := tt.Click("安装"); err != nil {
		t.Fatalf("Click 安装 failed: %v", err)
	}
	if !app.plugins.permConfirm.Open {
		t.Fatal("expected permConfirm.Open=true after clicking 安装")
	}
	tt.Frame()
	if !tt.HasText("授权并安装") {
		t.Fatalf("expected 授权并安装 visible in permission modal; texts=%v", tt.Texts())
	}
	if !app.settingsOpen {
		t.Fatal("expected settingsModal to remain open behind permConfirm")
	}
	var confirmed bool
	app.plugins.permConfirm.OnConfirm = func() { confirmed = true }
	if err := tt.Click("授权并安装"); err != nil {
		t.Fatalf("Click 授权并安装 failed: %v", err)
	}
	if !confirmed || app.plugins.permConfirm.Open {
		t.Fatalf("expected confirmed=true and modal closed, got confirmed=%v open=%v", confirmed, app.plugins.permConfirm.Open)
	}
}

// TestHelperUIPluginProcess acts as a self-contained stdio-rpc plugin subprocess
// when invoked with GODE_UI_TEST_HELPER_PLUGIN=1.
func TestHelperUIPluginProcess(t *testing.T) {
	if os.Getenv("GODE_UI_TEST_HELPER_PLUGIN") != "1" {
		return
	}
	h := &mockAtlassianPluginHandler{}
	if err := godeplugin.ServeStdio(context.Background(), h); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

type mockAtlassianPluginHandler struct {
	godeplugin.BaseHandler
	mu   sync.Mutex
	cfg  map[string]string
	secs map[string]string
}

func testMockPNGBytes() []byte {
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: 37, G: 99, B: 235, A: 255})
		}
	}
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func (m *mockAtlassianPluginHandler) Initialize(_ context.Context, p godeplugin.InitParams) (godeplugin.InitResult, error) {
	m.mu.Lock()
	m.cfg = p.Config
	m.secs = p.Secrets
	m.mu.Unlock()
	return godeplugin.InitResult{Name: "Atlassian Cloud (Confluence & Jira)", Version: "0.1.0", ProtocolVersion: godeplugin.ProtocolVersion, StatusText: "未登录"}, nil
}

func (m *mockAtlassianPluginHandler) ConfigChanged(_ context.Context, p godeplugin.ConfigChangedParams) error {
	m.mu.Lock()
	m.cfg = p.Config
	m.secs = p.Secrets
	m.mu.Unlock()
	return nil
}

func (m *mockAtlassianPluginHandler) TestConnection(_ context.Context) (godeplugin.TestConnectionResult, error) {
	m.mu.Lock()
	site := m.cfg["siteURL"]
	email := m.cfg["email"]
	tok := m.secs["apiToken"]
	m.mu.Unlock()
	if site == "" || email == "" || tok == "" {
		return godeplugin.TestConnectionResult{OK: false, Message: "缺少配置"}, nil
	}
	return godeplugin.TestConnectionResult{OK: true, Account: "Zhang Chuan", Message: "连接成功：Zhang Chuan（Jira + Confluence 可用）"}, nil
}

func (m *mockAtlassianPluginHandler) QueryView(_ context.Context, p godeplugin.ViewQueryParams) (godeplugin.ViewQueryResult, error) {
	tabs := []godeplugin.ViewTab{
		{ID: "jira", Label: "Jira"},
		{ID: "confluence", Label: "Confluence"},
	}
	if p.Tab == "confluence" {
		if p.ParentID == "space:sp-eng" {
			return godeplugin.ViewQueryResult{
				Tabs:      tabs,
				ActiveTab: "confluence",
				Items: []godeplugin.ViewItem{
					{ID: "page:998877", Title: "技术方案：订单退款幂等设计 V2", Icon: "book", DocumentURI: "gode-plugin://gode.atlassian/confluence/998877"},
				},
			}, nil
		}
		return godeplugin.ViewQueryResult{
			Tabs:      tabs,
			ActiveTab: "confluence",
			Items: []godeplugin.ViewItem{
				{ID: "space:sp-eng", Title: "Engineering 研发架构", Icon: "folder", HasChildren: true},
			},
		}, nil
	}
	return godeplugin.ViewQueryResult{
		Tabs:      tabs,
		ActiveTab: "jira",
		Filters: []godeplugin.ViewFilter{
			{ID: "my_open", Label: "指派给我"},
			{ID: "sprint", Label: "当前迭代"},
			{ID: "recent", Label: "最近更新"},
		},
		ActiveFilt: "my_open",
		Items: []godeplugin.ViewItem{
			{ID: "jira:PROJ-123", Title: "PROJ-123 实现订单退款幂等校验", Subtitle: "Story · High", Badge: "In Progress", Icon: "issue", DocumentURI: "gode-plugin://gode.atlassian/jira/PROJ-123"},
		},
	}, nil
}

func (m *mockAtlassianPluginHandler) OpenDocument(_ context.Context, p godeplugin.DocumentOpenParams) (godeplugin.DocumentView, error) {
	if strings.Contains(p.URI, "/confluence/") {
		return godeplugin.DocumentView{
			URI:          "gode-plugin://gode.atlassian/confluence/998877",
			TabTitle:     "技术方案：订单退款幂等设计 V2",
			Title:        "技术方案：订单退款幂等设计 V2",
			KindBadge:    "Confluence",
			MarkdownBody: "## 架构设计\n\n![退款幂等链路图.png](gode-asset://gode.atlassian/media?url=https%3A%2F%2Facme.atlassian.net%2Fwiki%2Fdownload%2Farch.png)\n",
		}, nil
	}
	return godeplugin.DocumentView{
		URI:          "gode-plugin://gode.atlassian/jira/PROJ-123",
		TabTitle:     "PROJ-123",
		Title:        "PROJ-123 实现订单退款幂等校验",
		KindBadge:    "Story",
		MarkdownBody: "## 背景与目标\n\n需要为退款接口增加幂等键校验。\n",
		Actions: []godeplugin.ActionButton{
			{ID: "run_task", Label: "一键执行任务", Primary: true, Payload: "PROJ-123"},
		},
		LinkedItems: []godeplugin.LinkedItem{
			{ID: "998877", Title: "技术方案：订单退款幂等设计 V2", DocumentURI: "gode-plugin://gode.atlassian/confluence/998877", AutoAttachForAI: true},
		},
	}, nil
}

func (m *mockAtlassianPluginHandler) ResolveAsset(_ context.Context, p godeplugin.AssetResolveParams) (godeplugin.AssetResolveResult, error) {
	if strings.Contains(p.URL, "evil.example.com") {
		return godeplugin.AssetResolveResult{}, fmt.Errorf("安全策略已拦截非同源地址")
	}
	return godeplugin.AssetResolveResult{
		MimeType:   "image/png",
		DataBase64: base64.StdEncoding.EncodeToString(testMockPNGBytes()),
	}, nil
}

func (m *mockAtlassianPluginHandler) ExecuteAction(_ context.Context, p godeplugin.ActionExecuteParams) (godeplugin.ActionExecuteResult, error) {
	if p.ActionID == "run_task" {
		return godeplugin.ActionExecuteResult{
			OpenWorkflowDialog: &godeplugin.WorkflowLaunchSpec{
				Title:           "PROJ-123 实现订单退款幂等校验",
				IssueKey:        "PROJ-123",
				SuggestedBranch: "feat/PROJ-123-refund-idempotency",
				Prompt:          "实现订单退款幂等校验",
				Attachments: []godeplugin.WorkflowAttachmentSpec{
					{Kind: "jira_issue", Label: "Jira PROJ-123", Content: "desc", Selected: true},
					{Kind: "confluence_doc", Label: "技术方案：订单退款幂等设计 V2", Content: "spec", Selected: true},
				},
			},
		}, nil
	}
	return godeplugin.ActionExecuteResult{}, nil
}

func TestPluginMarketplaceAndAtlassianEndToEndUI(t *testing.T) {
	// Self-contained end-to-end UI test using our in-binary stdio-rpc helper plugin:
	// Settings -> OAuth 2.0 default UI -> switch to API Token -> Test Connection ->
	// Sidebar Jira/Confluence -> Virtual Doc Tab -> Linked Confluence Doc + AssetCache ->
	// One-Click Workflow Modal -> Cmd+W close plugin tab.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pluginDir := filepath.Join(t.TempDir(), "gode.atlassian")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mf := godeplugin.Manifest{
		ID:          "gode.atlassian",
		Name:        "Atlassian Cloud (Confluence & Jira)",
		Version:     "0.1.0",
		Publisher:   "banmashushu",
		Description: "Confluence & Jira integration",
		Runtime:     godeplugin.RuntimeSpec{Kind: "stdio-rpc", Entry: map[string]string{"any": "dummy"}},
		Permissions: []string{"network:https://*.atlassian.net", "secrets:read-write", "workflow:run"},
		Contributes: godeplugin.ContributesSpec{
			SidebarViews: []godeplugin.SidebarViewContribution{
				{ID: "atlassian.explorer", Title: "Atlassian", Icon: "book"},
			},
			SettingsActions: []godeplugin.ActionButton{
				{ID: "atlassian.oauthLogin", Label: "使用 Atlassian 账号登录 (OAuth 2.0)", Primary: true},
			},
			SettingsSchema: []godeplugin.SettingField{
				{Key: "authMode", Label: "认证方式", Type: "enum", Default: "oauth2", Options: []string{"oauth2", "api_token"}},
				{Key: "oauthProxyURL", Label: "OAuth 代理地址", Type: "url", ShowWhen: map[string]string{"authMode": "oauth2"}},
				{Key: "siteURL", Label: "站点地址", Type: "url", ShowWhen: map[string]string{"authMode": "api_token"}},
				{Key: "email", Label: "账号邮箱", Type: "string", ShowWhen: map[string]string{"authMode": "api_token"}},
				{Key: "apiToken", Label: "API Token", Type: "secret", ShowWhen: map[string]string{"authMode": "api_token"}},
			},
		},
	}
	mfJSON, _ := json.MarshalIndent(mf, "", "  ")
	if err := os.WriteFile(filepath.Join(pluginDir, "gode-plugin.json"), mfJSON, 0o644); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(workDir, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	t.Setenv("GODE_TEST_ATLASSIAN_E2E_TOKEN", "secret-demo-token")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// This exercises installed v1 settings with a mock process. Developer
	// directories have a separate, per-window trust decision.
	if err := os.CopyFS(filepath.Join(plugins.DefaultUserPluginsDir(), mf.ID), os.DirFS(pluginDir)); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "", cfgPath)
	defer app.closePlugins()

	var postMu sync.Mutex
	var postQ []func()
	app.testPostUIHook = func(fn func()) {
		postMu.Lock()
		postQ = append(postQ, fn)
		postMu.Unlock()
	}
	drainPosted := func() {
		for {
			postMu.Lock()
			if len(postQ) == 0 {
				postMu.Unlock()
				return
			}
			batch := postQ
			postQ = nil
			postMu.Unlock()
			for _, fn := range batch {
				fn()
			}
		}
	}

	inst, ok := app.plugins.mgr.Instance("gode.atlassian")
	if !ok {
		t.Fatal("expected gode.atlassian plugin instance discovered")
	}
	inst.SetTestCommand(exe, []string{"-test.run=TestHelperUIPluginProcess"}, []string{"GODE_UI_TEST_HELPER_PLUGIN=1"})

	tt := ui.NewTester(app.view, 1420, 900)
	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			drainPosted()
			tt.Frame()
			if cond() {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; texts=%v", desc, tt.Texts())
	}

	// 1. Open Settings -> Installed -> Configure -> verify default OAuth 2.0 UI
	app.openSettings("plugins")
	app.plugins.market.LoadedOnce = true
	app.plugins.market.SubTab = "installed"
	tt.Frame()
	if err := tt.Click("配置"); err != nil {
		t.Fatalf("Click 配置 failed: %v", err)
	}
	tt.Frame()
	if !tt.HasText("使用 Atlassian 账号登录 (OAuth 2.0)") {
		t.Fatalf("expected OAuth 2.0 sign-in button in Settings, texts=%v", tt.Texts())
	}

	// 2. Switch authMode to API Token via enum pill, fill credentials, and click 测试连接
	if err := tt.Click("API Token（邮箱 + 令牌）"); err != nil {
		t.Fatalf("Click API Token enum pill failed: %v", err)
	}
	tt.Frame()
	app.plugins.market.ConfigDraft["siteURL"] = "https://acme.atlassian.net"
	app.plugins.market.ConfigDraft["email"] = "alice@acme.com"
	app.plugins.market.SecretDraft["apiToken"] = "$GODE_TEST_ATLASSIAN_E2E_TOKEN"
	tt.Frame()
	tt.Scroll(800, 460, 0, 320)
	tt.Frame()
	if err := tt.Click("测试连接"); err != nil {
		t.Fatalf("Click 测试连接 failed: %v", err)
	}
	waitFor("connection test success", func() bool {
		return !app.plugins.market.ConnTestRunning && app.plugins.market.ConnTestOK && strings.Contains(app.plugins.market.ConnTestMsg, "Zhang Chuan")
	})

	// 3. Switch sidebar to Atlassian plugin -> verify Jira & Confluence sub-tabs
	app.settingsOpen = false
	app.plugins.activeSidebarKey = "gode.atlassian:atlassian.explorer"
	waitFor("Jira issues in sidebar", func() bool {
		return tt.HasText("PROJ-123 实现订单退款幂等校验")
	})
	if err := tt.Click("Confluence"); err != nil {
		t.Fatalf("Click Confluence tab failed: %v", err)
	}
	waitFor("Confluence space in sidebar", func() bool {
		return tt.HasText("Engineering 研发架构")
	})
	if err := tt.Click("Engineering 研发架构"); err != nil {
		t.Fatalf("Click Engineering space failed: %v", err)
	}
	waitFor("Confluence page under expanded space", func() bool {
		return tt.HasText("技术方案：订单退款幂等设计 V2")
	})

	// 4. Open Jira ticket tab PROJ-123
	if err := tt.Click("Jira"); err != nil {
		t.Fatalf("Click Jira tab failed: %v", err)
	}
	waitFor("Jira issues restored", func() bool {
		return tt.HasText("PROJ-123 实现订单退款幂等校验")
	})
	if err := tt.Click("PROJ-123 实现订单退款幂等校验"); err != nil {
		t.Fatalf("Click PROJ-123 failed: %v", err)
	}
	waitFor("Jira document view", func() bool {
		return app.activePluginTab() != nil &&
			app.activePluginTab().View != nil &&
			tt.HasText("背景与目标") &&
			tt.HasText("技术方案：订单退款幂等设计 V2") &&
			tt.HasText("一键执行任务")
	})

	// A refresh can redraw the previous view before the new document arrives.
	// A negative link result from that redraw must not survive the response.
	issue := app.activePluginTab()
	previous := issue.View
	app.openPluginDocument(issue.URI, true)
	tt.Frame()
	checkCodeLink(t, issue.mdOpts, "late.txt", "")
	if err := os.WriteFile(filepath.Join(workDir, "late.txt"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitFor("refreshed Jira document", func() bool { return issue.View != previous && !issue.Loading })
	checkCodeLink(t, issue.cmOpts, "late.txt", "late.txt")

	// 5. Open linked Confluence doc and verify ResolveAsset + SSRF block
	if err := tt.Click("技术方案：订单退款幂等设计 V2"); err != nil {
		t.Fatalf("Click linked Confluence doc failed: %v", err)
	}
	waitFor("Confluence document view", func() bool {
		pt := app.activePluginTab()
		return pt != nil && pt.View != nil && strings.Contains(pt.URI, "/confluence/") && tt.HasText("架构设计")
	})
	mdBody := app.activePluginTab().View.MarkdownBody
	idx := strings.Index(mdBody, "gode-asset://")
	if idx < 0 {
		t.Fatalf("expected gode-asset:// URL in MarkdownBody, got %q", mdBody)
	}
	end := strings.IndexAny(mdBody[idx:], ")\n ")
	assetURI := mdBody[idx : idx+end]
	gotPNG, err := app.plugins.mgr.ResolveAsset(context.Background(), "gode.atlassian", assetURI)
	if err != nil || !bytes.Equal(gotPNG, testMockPNGBytes()) {
		t.Fatalf("ResolveAsset mismatch: len=%d err=%v", len(gotPNG), err)
	}
	if _, err := app.plugins.mgr.ResolveAsset(context.Background(), "gode.atlassian", "gode-asset://gode.atlassian/media?url=https://evil.example.com/x.png"); err == nil {
		t.Fatal("expected SSRF cross-host URL to be rejected")
	}

	// 6. Trigger one-click workflow confirmation modal
	app.openPluginDocument("gode-plugin://gode.atlassian/jira/PROJ-123", false)
	tt.Frame()
	if err := tt.Click("一键执行任务"); err != nil {
		t.Fatalf("Click 一键执行任务 failed: %v", err)
	}
	waitFor("workflow launch modal", func() bool {
		return app.plugins.wfModal.Open && tt.HasText("当前工作区新建分支") && tt.HasText("独立 Git Worktree")
	})
	if app.plugins.wfModal.Mode != workflow.ModeNewBranch || len(app.plugins.wfModal.Spec.Attachments) < 2 {
		t.Fatalf("unexpected workflow modal state: mode=%s atts=%d", app.plugins.wfModal.Mode, len(app.plugins.wfModal.Spec.Attachments))
	}

	// 7. Close modal and verify Cmd+W closes active plugin tab cleanly
	app.plugins.wfModal.Open = false
	tt.Frame()
	tabsBefore := len(app.plugins.tabs)
	tt.Key(ui.Cmd, ui.KeyW)
	if len(app.plugins.tabs) != tabsBefore-1 {
		t.Fatalf("expected Cmd+W to close active plugin tab (%d -> %d), got %d", tabsBefore, tabsBefore-1, len(app.plugins.tabs))
	}
}

func TestPluginPromptFormModalSkipsRootPointerTrackingAndCachesDocHeadings(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	pt := &pluginDocTab{
		Key:      "pdoc:gode-plugin://gode.atlassian/jira/YAAS-24870",
		URI:      "gode-plugin://gode.atlassian/jira/YAAS-24870",
		PluginID: "gode.atlassian",
		Title:    "YAAS-24870",
		TOCOpen:  true,
		View: &godeplugin.DocumentView{
			URI:          "gode-plugin://gode.atlassian/jira/YAAS-24870",
			TabTitle:     "YAAS-24870",
			Title:        "YAAS-24870 Demo Issue",
			MarkdownBody: "# Overview\n\nSome text.\n\n## Details\n\nMore text.\n",
		},
	}
	app.plugins.tabs = []*pluginDocTab{pt}
	app.plugins.activeTabKey = pt.Key

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	if len(pt.headings) != 2 || pt.headingsBody != pt.View.MarkdownBody {
		t.Fatalf("expected 2 cached headings, got %d", len(pt.headings))
	}
	firstHeadingsPtr := &pt.headings[0]

	// Open the transition prompt modal and move the pointer across it.
	app.lastPointerX, app.lastPointerY, app.hasLastPointer = 100, 100, true
	app.plugins.promptForm = pluginPromptFormState{
		Open:     true,
		PluginID: "gode.atlassian",
		Spec: &godeplugin.PromptFormSpec{
			Title:       "变更 YAAS-24870 状态",
			Description: "确认后变更状态。",
			SubmitLabel: "确认变更",
			Fields: []godeplugin.PromptFormField{
				{Key: "transition", Label: "目标状态", Type: "enum", Options: []string{"4:重新打开 (待办)"}, Default: "4:重新打开 (待办)", Required: true},
			},
		},
		Values: map[string]string{"transition": "4:重新打开 (待办)"},
	}
	tt.Frame()
	tt.Move(640, 410)
	tt.Frame()
	if app.lastPointerX != 100 || app.lastPointerY != 100 {
		t.Fatalf("expected gode-root to skip PointerPosition while modal is open, got (%.0f, %.0f)", app.lastPointerX, app.lastPointerY)
	}
	if &pt.headings[0] != firstHeadingsPtr {
		t.Fatal("expected plugin doc headings slice to stay cached across frames")
	}

	// Dismissing via 取消 works cleanly.
	tt.Click("取消")
	tt.Frame()
	if app.plugins.promptForm.Open {
		t.Fatal("expected promptForm modal to close after clicking 取消")
	}
}
