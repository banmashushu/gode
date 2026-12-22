package ui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/plugins"
	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

func newRailTestApp(t *testing.T) (*App, *ui.Tester) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	eng, err := engine.New(root, "test")
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(eng, "", filepath.Join(t.TempDir(), "settings.json"))
	// Rail fixtures below simulate user-approved tools. Grant only their
	// test declarations. The normal app must not implicitly trust DevDirs.
	app.closePlugins()
	base := t.TempDir()
	app.plugins.mgr = plugins.NewManager(plugins.ManagerOptions{
		UserPluginsDir: base, AssetCacheDir: t.TempDir(),
		ConfigProvider: appPluginConfigProvider{st: &app.plugins},
		ExtensionGrants: func(_ string, src plugins.PluginSource, mf godeplugin.Manifest) ([]string, bool) {
			fixture := strings.HasPrefix(mf.ID, "demo.plug") && mf.Runtime.Kind == "declarative" ||
				mf.ID == "gode.atlassian" && mf.Runtime.Entry["any"] == "dummy"
			return nil, src == plugins.SourceDev && fixture && len(mf.Permissions) == 0
		},
	})
	app.plugins.installer = plugins.NewInstaller(base, app.plugins.mgr)
	app.syncPluginMCPBridge()
	t.Cleanup(func() {
		app.stopAllTimers()
		app.closePlugins()
		app.ai.mgr.Close()
		app.cleanupPerAppCaches()
		eng.Close()
	})
	app.cfg.Theme = theme.Dark
	app.ai.show = false
	app.sidebarWidth = 180
	app.showSidebar = true
	app.cfg.Locale = "zh-Hans"
	SetUILocale("zh-Hans")
	tt := ui.NewTester(app.view, 1120, 720)
	return app, tt
}

func railManifest(t *testing.T, root string, i int) {
	t.Helper()
	id := fmt.Sprintf("demo.plug%03d", i)
	label := fmt.Sprintf("Tool %03d", i)
	mf := godeplugin.Manifest{ID: id, Name: label, Version: "1.0.0", Category: "productivity",
		Runtime:     godeplugin.RuntimeSpec{Kind: "declarative"},
		Contributes: godeplugin.ContributesSpec{SidebarViews: []godeplugin.SidebarViewContribution{{ID: "main", Title: label, Icon: "clock"}}}}
	if i == 0 {
		mf.Category = "collaboration"
		mf.Contributes.Commands = []godeplugin.CommandContribution{{ID: "demo.workload", Title: "Tool 000: 我的工时与任务", Category: "Tool 000"}}
	}
	data, err := json.Marshal(mf)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gode-plugin.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
}

func railClick(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	if err := tt.Click(name); err != nil {
		t.Fatalf("click %q: %v", name, err)
	}
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
}

func TestActivityRailKeepsToolsWhenCollapsed(t *testing.T) {
	a, tt := newRailTestApp(t)
	for _, mode := range []theme.ID{theme.Dark, theme.Light} {
		a.cfg.Theme = mode
		tt.SetDark(mode == theme.Dark)
		a.cfg.ThemeMode = string(mode)
		a.showSidebar = false
		tt.Frame()
		tt.Advance(400 * time.Millisecond)
		for _, label := range []string{"文件资源管理器", "项目全文搜索", "变更与版本控制", "依赖与构建 (Dependencies)", "插件中心", "设置"} {
			box, ok := tt.Find(label)
			if !ok || box.W < 24 || box.H < 22 || box.X < 0 || box.X+box.W > theme.IslandMargin+42 {
				t.Fatalf("%s: missing or clipped %q in collapsed rail: %+v", mode, label, box)
			}
		}
		railClick(t, tt, "插件中心")
		if !a.showSidebar || !tt.HasText("插件市场") {
			t.Fatalf("%s: center did not open in narrow sidebar", mode)
		}
		railClick(t, tt, "插件中心")
		if a.showSidebar {
			t.Fatal("clicking the active rail button should collapse the drawer")
		}
		railClick(t, tt, "变更与版本控制")
		if !a.showSidebar || a.sidebarTab != 2 || a.plugins.activeSidebarKey != "" {
			t.Fatal("cannot reach Git from collapsed plugin center")
		}
	}
}

func TestPluginCenterDiscoversManyWithoutAddingRailButtons(t *testing.T) {
	a, tt := newRailTestApp(t)
	dir := t.TempDir()
	for n := 0; n < 100; n++ {
		railManifest(t, dir, n)
	}
	a.plugins.mgr.SetDevDirs([]string{dir})
	tt.Frame()
	if _, ok := tt.Find("Tool 000"); ok {
		t.Error("installing a plugin must not add an unrequested rail button")
	}
	railClick(t, tt, "插件中心")
	if !tt.HasText("100") || !tt.HasText("协作与文档") {
		t.Fatal("installed plugin groups/count missing")
	}
	tt.Type("工时")
	tt.Frame()
	if !tt.HasText("我的工时与任务") {
		t.Fatal("search missed a manifest command before first plugin launch")
	}
	railClick(t, tt, "固定到竖栏 · 我的工时与任务")
	railClick(t, tt, "文件资源管理器")
	box, ok := tt.Find("我的工时与任务")
	if !ok || box.W < 24 || box.X > 42 {
		t.Fatalf("pinned command not accessible: %v", box)
	}
	if err := tt.RightClick("我的工时与任务"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(tt.Menu(), ","), "取消固定") {
		t.Fatalf("missing unpin action: %v", tt.Menu())
	}
	tt.CloseMenu()
	a.cfg.Plugins.Disabled["demo.plug000"] = true
	a.syncPluginConfigSnapshot()
	tt.Frame()
	if _, ok := tt.Find("我的工时与任务"); ok {
		t.Error("disabled commands must disappear")
	}
}

func TestRailSessionIsolated(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	a, tt := newRailTestApp(t)
	a.cfgPath = config.DefaultPath()
	dir := t.TempDir()
	railManifest(t, dir, 0)
	a.plugins.mgr.SetDevDirs([]string{dir})
	tt.Frame()
	railClick(t, tt, "插件中心")
	tt.Type("Tool 000")
	tt.Frame()
	railClick(t, tt, "固定到竖栏 · Tool 000")
	a.saveSession()
	sess := config.LoadSession(a.eng.RootDir())
	b, other := newRailTestApp(t)
	b.plugins.mgr.SetDevDirs([]string{dir})
	b.restoreSession(sess)
	other.Frame()
	if r, ok := other.Find("Tool 000"); !ok || r.W < 24 || r.X > 42 {
		t.Fatalf("pin not restored: %+v", r)
	}
}

func TestPluginCenterNarrowTabsAndViewPin(t *testing.T) {
	a, tt := newRailTestApp(t)
	dir := t.TempDir()
	railManifest(t, dir, 0)
	a.plugins.mgr.SetDevDirs([]string{dir})
	st := a.ensurePluginSidebarState("demo.plug000", "main")
	st.LoadedOnce = true
	st.Tab = "jira"
	st.Result = &godeplugin.ViewQueryResult{Tabs: []godeplugin.ViewTab{{ID: "jira", Label: "Jira"}, {ID: "confluence", Label: "Confluence"}, {ID: "workload", Label: "工时"}}, ActiveTab: "jira",
		Filters: []godeplugin.ViewFilter{{ID: "me", Label: "我的任务"}}, Items: []godeplugin.ViewItem{{ID: "key", Title: "工单示例"}}}
	a.plugins.activeSidebarKey = "demo.plug000:main"
	tt.Frame()
	railClick(t, tt, "切换插件标签")
	if !strings.Contains(strings.Join(tt.Menu(), ","), "工时") {
		t.Fatalf("narrow selector did not offer all tabs: %v", tt.Menu())
	}
	tt.CloseMenu()
	for _, label := range []string{"刷新", "插件配置", "固定到竖栏 · Tool 000", "我的任务", "工单示例"} {
		b, ok := tt.Find(label)
		if !ok || b.W < 10 || b.X+b.W > 242 {
			t.Fatalf("missing or clipped in 180px drawer: %q %v", label, b)
		}
	}
	if _, dup := tt.Find("固定到竖栏 · Jira"); dup {
		t.Fatal("sub-tab pin should be merged into the header pin menu instead of rendering a second pin button")
	}
	railClick(t, tt, "固定到竖栏 · Tool 000")
	if err := tt.ChooseMenuItem("固定到竖栏 · Jira"); err != nil {
		t.Fatalf("choose sub-tab pin from unified menu: %v (menu=%v)", err, tt.Menu())
	}
	tt.Frame()
	railClick(t, tt, "文件资源管理器")
	railClick(t, tt, "Jira")
	if a.plugins.activeSidebarKey != "demo.plug000:main" || !tt.HasText("工单示例") {
		t.Fatal("pinned sub-tab didn't restore the view")
	}
	a.sidebarWidth = 300
	tt.Frame()
	tt.Advance(time.Second)
	if !tt.HasText("Confluence") || !tt.HasText("工时") {
		t.Fatal("wide layout should offer clickable tabs")
	}
}

func TestActivityRailDragAndUnpin(t *testing.T) {
	a, tt := newRailTestApp(t)
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		railManifest(t, dir, i)
	}
	a.plugins.mgr.SetDevDirs([]string{dir})
	tt.Frame()
	railClick(t, tt, "插件中心")
	railClick(t, tt, "全部 3")
	for i := 0; i < 3; i++ {
		railClick(t, tt, fmt.Sprintf("固定到竖栏 · Tool %03d", i))
	}
	railClick(t, tt, "文件资源管理器")
	find := func(index int) ui.Rect {
		r, ok := tt.Find(fmt.Sprintf("Tool %03d", index))
		if !ok || r.W < 24 || r.X > 42 {
			t.Fatalf("pinned button %d clipped: %v", index, r)
		}
		return r
	}
	start, end := find(0), find(2)
	tt.Press(start.X+12, start.Y+12)
	tt.Move(start.X+12, start.Y+26)
	tt.Move(end.X+12, end.Y+12)
	tt.Release(end.X+12, end.Y+12)
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	if find(0).Y <= find(2).Y {
		t.Fatalf("pin did not follow drop: %v", a.navigation.pins)
	}
	if err := tt.RightClick("Tool 000"); err != nil {
		t.Fatal(err)
	}
	if err := tt.ChooseMenuItem("上移"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if find(0).Y >= find(2).Y {
		t.Fatal("move up via context menu failed")
	}
	if err := tt.RightClick("Tool 000"); err != nil {
		t.Fatal(err)
	}
	if err := tt.ChooseMenuItem("取消固定"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if _, ok := tt.Find("Tool 000"); ok {
		t.Fatal("unpinned icon still on rail")
	}
}

func TestActivityRailShortcutOverridesPlugin(t *testing.T) {
	a, tt := newRailTestApp(t)
	dir := t.TempDir()
	railManifest(t, dir, 0)
	a.plugins.mgr.SetDevDirs([]string{dir})
	a.ensurePluginSidebarState("demo.plug000", "main").LoadedOnce = true
	a.plugins.activeSidebarKey = "demo.plug000:main"
	tt.Frame()
	a.beginTreeCreate("new_file", "")
	if a.plugins.activeSidebarKey != "" || a.sidebarTab != 0 || !a.showSidebar {
		t.Fatal("plugin obscures the new file input")
	}
}

func TestPluginCenterRestoresEmptyPinsAndFiltersMissingTools(t *testing.T) {
	a, _ := newRailTestApp(t)
	dir := t.TempDir()
	railManifest(t, dir, 0)
	a.plugins.mgr.SetDevDirs([]string{dir})
	a.restoreSession(&config.WorkspaceSession{})
	if len(a.navigation.pins) != 1 || a.navigation.pins[0].ViewID != "main" {
		t.Fatal("legacy user lost existing plugin")
	}
	a.restoreSession(&config.WorkspaceSession{SidebarPins: []config.PluginShortcut{}})
	if len(a.navigation.pins) != 0 {
		t.Fatal("deliberately unpinned toolbox populated after restore")
	}
	a.plugins.mgr.SetDevDirs(nil)
	a.openTool(config.PluginShortcut{PluginID: "demo.plug000", CommandID: "demo.workload"})
	if len(a.navigation.recent) != 0 {
		t.Fatal("removed command executed from stale reference")
	}
}

func TestActivityRailSurvivesMaximizedGitLog(t *testing.T) {
	a, tt := newRailTestApp(t)
	a.showGitLog = true
	a.gitLogMax = true
	tt.Frame()
	tt.Advance(time.Second)
	railClick(t, tt, "插件中心")
	if a.gitLogMax || !a.showSidebar || !tt.HasText("插件市场") {
		t.Fatal("plugin center unreachable from maximized log")
	}
}

func TestActivityRailResolvesViewsAndCommandsSeparately(t *testing.T) {
	a, tt := newRailTestApp(t)
	dir := t.TempDir()
	railManifest(t, dir, 0)
	a.plugins.mgr.SetDevDirs([]string{dir})
	st := a.ensurePluginSidebarState("demo.plug000", "main")
	st.LoadedOnce = true
	st.Result = &godeplugin.ViewQueryResult{ActiveTab: "workload", Tabs: []godeplugin.ViewTab{{ID: "workload", Label: "工时"}}}
	a.navigation.catalog = nil
	railClick(t, tt, "插件中心")
	tt.Type("工时")
	tt.Frame()
	rows := a.centerResults()
	if len(rows) < 2 || rows[0].ref.CommandID != "demo.workload" {
		t.Fatalf("expected the declared shortcut before panel matches: %+v", rows)
	}
	if !tt.HasText("命令 · Tool 000") || !tt.HasText("标签 · Tool 000") {
		t.Fatal("search results must distinguish commands from dynamic sub-tabs")
	}
}

func TestActivityRailSanitizesSessionShortcuts(t *testing.T) {
	a, _ := newRailTestApp(t)
	ref := config.PluginShortcut{PluginID: "demo.view", ViewID: "view"}
	a.restoreSession(&config.WorkspaceSession{SidebarPins: []config.PluginShortcut{ref, ref, {}, {PluginID: "wrong", TabID: "x"}, {PluginID: "mixed", CommandID: "y", ViewID: "x"}}})
	if len(a.navigation.pins) != 1 || a.navigation.pins[0] != ref {
		t.Fatalf("duplicate or invalid tool saved: %+v", a.navigation.pins)
	}
}

func TestPluginCenterLaunchesNativeTools(t *testing.T) {
	a, tt := newRailTestApp(t)
	dir := t.TempDir()
	mf := godeplugin.Manifest{ID: "gode.atlassian", Name: "Atlassian Cloud", Version: "0.2.0", Category: "collaboration",
		Runtime: godeplugin.RuntimeSpec{Kind: "stdio-rpc", Entry: map[string]string{"any": "dummy"}},
		Contributes: godeplugin.ContributesSpec{
			SidebarViews: []godeplugin.SidebarViewContribution{{ID: "atlassian.explorer", Title: "Atlassian", Icon: "book"}},
			Commands:     []godeplugin.CommandContribution{{ID: "run_task", Title: "测试快捷命令"}},
		}}
	data, err := json.Marshal(mf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gode-plugin.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
	a.plugins.mgr.SetDevDirs([]string{dir})
	inst, ok := a.plugins.mgr.Instance("gode.atlassian")
	if !ok {
		t.Fatal("missing test plugin")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	inst.SetTestCommand(exe, []string{"-test.run=^TestHelperUIPluginProcess$"}, []string{"GODE_UI_TEST_HELPER_PLUGIN=1"})
	events := make(chan func(), 64)
	a.testPostUIHook = func(fn func()) { events <- fn }
	wait := func(label string, ready func() bool) {
		t.Helper()
		timeout := time.After(8 * time.Second)
		for !ready() {
			select {
			case fn := <-events:
				fn()
				tt.Frame()
			case <-timeout:
				t.Fatalf("timeout %s: %v", label, tt.Texts())
			}
		}
	}
	tt.Frame()
	railClick(t, tt, "插件中心")
	tt.Type("Atlassian")
	tt.Key(0, ui.KeyEnter)
	wait("Jira", func() bool { return tt.HasText("PROJ-123") })
	railClick(t, tt, "切换插件标签")
	if err := tt.ChooseMenuItem("Confluence"); err != nil {
		t.Fatal(err)
	}
	wait("space", func() bool { return tt.HasText("Engineering 研发架构") })
	railClick(t, tt, "固定到竖栏 · Atlassian")
	if err := tt.ChooseMenuItem("固定到竖栏 · Confluence"); err != nil {
		t.Fatalf("choose Confluence pin from unified menu: %v (menu=%v)", err, tt.Menu())
	}
	tt.Frame()
	railClick(t, tt, "文件资源管理器")
	railClick(t, tt, "Confluence")
	if !tt.HasText("Engineering 研发架构") {
		t.Fatal("sub-tab pin lost the open plugin")
	}
	railClick(t, tt, "插件中心")
	tt.Type("快捷命令")
	tt.Frame()
	railClick(t, tt, "固定到竖栏 · 测试快捷命令")
	railClick(t, tt, "文件资源管理器")
	if a.plugins.wfModal.Open {
		t.Fatal("pinning a command must not run it")
	}
	railClick(t, tt, "测试快捷命令")
	wait("workflow", func() bool { return a.plugins.wfModal.Open && tt.HasText("独立 Git Worktree") })
}

func TestPluginNarrowFiltersAreReadable(t *testing.T) {
	a, tt := newRailTestApp(t)
	dir := t.TempDir()
	railManifest(t, dir, 0)
	a.plugins.mgr.SetDevDirs([]string{dir})
	st := a.ensurePluginSidebarState("demo.plug000", "main")
	st.LoadedOnce = true
	st.FilterID = "mine"
	st.Result = &godeplugin.ViewQueryResult{Filters: []godeplugin.ViewFilter{{ID: "mine", Label: "指派给我"}, {ID: "current", Label: "当前迭代"}, {ID: "visited", Label: "最近查看"}}}
	a.plugins.activeSidebarKey = "demo.plug000:main"
	tt.Frame()
	railClick(t, tt, "切换筛选条件")
	if !strings.Contains(strings.Join(tt.Menu(), ","), "最近查看") {
		t.Fatalf("missing narrow filter: %v", tt.Menu())
	}
	tt.CloseMenu()
}

func TestRailRevealsActivePinAmongMany(t *testing.T) {
	a, tt := newRailTestApp(t)
	dir := t.TempDir()
	for i := 0; i < 24; i++ {
		railManifest(t, dir, i)
		a.navigation.pins = append(a.navigation.pins, config.PluginShortcut{PluginID: fmt.Sprintf("demo.plug%03d", i), ViewID: "main"})
	}
	a.plugins.mgr.SetDevDirs([]string{dir})
	tt.SetSize(1000, 540)
	tt.Frame()
	for _, i := range []int{23, 0} {
		ref := a.navigation.pins[i]
		a.ensurePluginSidebarState(ref.PluginID, "main").LoadedOnce = true
		a.openTool(ref)
		tt.Frame()
		tt.Advance(time.Second)
		tt.Frame()
		rect, ok := tt.Find(fmt.Sprintf("Tool %03d", i))
		if !ok || rect.H < 25 || rect.X > 42 {
			t.Errorf("pin %d not shown after activation: %+v", i, rect)
		}
		if b, ok := tt.Find("插件中心"); !ok || b.H < 25 || b.Y+b.H > 540 {
			t.Fatalf("plugin center scrolled away: %+v", b)
		}
	}
}

func TestPluginCenterKeyboardSearchAndSingleInstall(t *testing.T) {
	a, tt := newRailTestApp(t)
	a.sidebarWidth = 180
	dir := t.TempDir()
	railManifest(t, dir, 0)
	a.plugins.mgr.SetDevDirs([]string{dir})
	a.ensurePluginSidebarState("demo.plug000", "main").LoadedOnce = true
	tt.Frame()
	railClick(t, tt, "插件中心")
	if !tt.HasText("Tool 000") {
		t.Error("single installed view hidden behind a category")
	}
	for i := 1; i < 12; i++ {
		railManifest(t, dir, i)
		a.ensurePluginSidebarState(fmt.Sprintf("demo.plug%03d", i), "main").LoadedOnce = true
	}
	a.plugins.mgr.SetDevDirs([]string{dir})
	tt.Frame()
	tt.Type("Tool 0")
	tt.Frame()
	tt.Key(0, ui.KeyDown)
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if a.plugins.activeSidebarKey != "demo.plug001:main" {
		t.Fatalf("keyboard selected wrong view %q", a.plugins.activeSidebarKey)
	}
	railClick(t, tt, "插件中心")
	if !tt.HasText("最近使用") || !tt.HasText("Tool 001") {
		t.Error("missing recent tool")
	}
	tt.Type("Tool 0")
	tt.Frame()
	tt.Type("missing")
	tt.Frame()
	if !tt.HasText("没有匹配") {
		t.Error("no empty search state")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !tt.HasText("按类别浏览") {
		t.Fatal("escape did not return to directory")
	}
}

func TestRailPreservesPluginAccessAfterReload(t *testing.T) {
	a, tt := newRailTestApp(t)
	dir := t.TempDir()
	railManifest(t, dir, 0)
	a.plugins.mgr.SetDevDirs([]string{dir})
	ref := config.PluginShortcut{PluginID: "demo.plug000", ViewID: "main"}
	a.ensurePluginSidebarState(ref.PluginID, ref.ViewID).LoadedOnce = true
	a.navigation.togglePin(ref)
	a.openTool(ref)
	tt.Frame()
	a.plugins.mgr.SetDevDirs(nil)
	tt.Frame()
	if a.plugins.activeSidebarKey != "" || !tt.HasText("插件市场") {
		t.Error("detached plugin still selected")
	}
	if _, ok := tt.Find("Tool 000"); ok {
		t.Error("detached view still shown")
	}
	a.plugins.mgr.SetDevDirs([]string{dir})
	tt.Frame()
	if r, ok := tt.Find("Tool 000"); !ok || r.X > 42 {
		t.Fatalf("restored view lost its pin: %+v", r)
	}
}
