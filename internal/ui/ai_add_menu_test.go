package ui

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
)

const addMenuLabel = "添加文件、上下文或命令"

func openAddMenu(t *testing.T, tt *ui.Tester) {
	t.Helper()
	chatClick(t, tt, addMenuLabel)
	if tt.Menu() == nil {
		t.Fatal("the + button opened no menu")
	}
}

func chooseAdd(t *testing.T, tt *ui.Tester, path ...string) {
	t.Helper()
	openAddMenu(t, tt)
	if err := tt.ChooseMenuItem(path...); err != nil {
		t.Fatalf("choose %q: %v (%q)", path, err, tt.Menu())
	}
	tt.Frame()
}

func TestAddMenuReplacesComposerIcons(t *testing.T) {
	app := chatTestApp(t)
	tt := ui.NewTester(app.view, 1280, 800)
	for _, w := range []float32{300, 380, 500} {
		app.ai.width = w
		tt.Frame()
		tt.Advance(300 * time.Millisecond)
		for _, label := range []string{"/", "@", "选择图片或文件"} {
			if _, ok := tt.Find(label); ok {
				t.Errorf("width %g still shows %q beside the menu", w, label)
			}
		}
		openAddMenu(t, tt)
		want := []string{"添加图片或文件", "添加文件夹到工作区", "-", "上下文", "斜杠命令", "插件", "-", "权限模式"}
		if got := tt.Menu(); !slices.Equal(got, want) {
			t.Errorf("width %g menu = %q, want %q", w, got, want)
		}
		item, _ := tt.Find("添加图片或文件")
		button, _ := tt.Find(addMenuLabel)
		if item.Y+item.H > button.Y || item.X < 0 || item.X+item.W > 1280 {
			t.Errorf("width %g: item at %+v is not above the button at %+v", w, item, button)
		}
		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		if tt.Menu() != nil {
			t.Fatal("Escape left the menu open")
		}
	}
}

func TestAddMenuOpensCommandsAndContext(t *testing.T) {
	app := chatTestApp(t)
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	app.ai.input = "草稿"
	tt.Frame()

	chooseAdd(t, tt, "斜杠命令")
	if app.ai.popover != "slash" || !tt.HasText("/model") {
		t.Fatalf("slash commands did not open: %q", app.ai.popover)
	}
	tt.Key(0, ui.KeyDown)
	if app.ai.slashIdx != 1 {
		t.Errorf("Down moved the command to %d; the composer has no focus", app.ai.slashIdx)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()

	chooseAdd(t, tt, "上下文")
	if app.ai.popover != "at" {
		t.Fatalf("context picker did not open: %q", app.ai.popover)
	}
	tt.Type("main")
	tt.Frame()
	if app.ai.atQuery != "main" || app.ai.input != "草稿" {
		t.Errorf("typed into query %q, draft %q; want the picker's search", app.ai.atQuery, app.ai.input)
	}
}

func TestAddMenuPermissionMode(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	app.applyAIPermissionPolicy(s.ID, ai.ApprovalReview)
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	chooseAdd(t, tt, "权限模式", "自动放行")
	if snap := app.currentAISessionSnapshot(); snap == nil || snap.Approval != ai.ApprovalAuto {
		t.Fatalf("permission not applied: %+v", snap)
	}
}

func TestAddMenuPlugins(t *testing.T) {
	app, _ := newRailTestApp(t)
	app.ai.show, app.ai.width = true, 470
	app.plugins.market.LoadedOnce = true
	dir := t.TempDir()
	railManifest(t, dir, 0)
	app.plugins.mgr.SetDevDirs([]string{dir})
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	chooseAdd(t, tt, "插件", "Tool 000")
	if app.sidebarTab != sidebarPlugins || app.navigation.page != "plugin:demo.plug000" {
		t.Errorf("sidebar %d shows %q, want the plugin", app.sidebarTab, app.navigation.page)
	}
	chooseAdd(t, tt, "插件", "管理插件…")
	if !app.settingsOpen || app.settingsPage != "plugins" {
		t.Fatalf("plugin settings did not open: %v %q", app.settingsOpen, app.settingsPage)
	}
}

func TestAddMenuFolderJoinsWorkspace(t *testing.T) {
	app := chatTestApp(t)
	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ready := make(chan func(), 1)
	app.ai.fileDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
		if !opts.Directory || opts.Multiple {
			t.Errorf("expected a folder dialog, got %+v", opts)
		}
		app.testPostUIHook = func(f func()) {
			select {
			case ready <- f:
			default:
			}
		}
		return []string{dir}, nil
	}
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	chooseAdd(t, tt, "添加文件夹到工作区")
	select {
	case apply := <-ready:
		apply()
	case <-time.After(3 * time.Second):
		t.Fatal("no folder was chosen")
	}
	if roots := app.eng.WorkspaceRoots(); len(roots) != 2 || filepath.Base(roots[1].Dir) != "shared" {
		t.Fatalf("folder not in the workspace: %+v", roots)
	}
}

// Escape belongs to the menu on top, never to the request under it.
func TestAddMenuEscapeKeepsApproval(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	decision := showCommandRequest(t, app, ai.PendingApproval{SessionID: s.ID, ToolName: "Bash", Category: "exec", Provider: "ACP",
		Command: &ai.CommandContext{Text: "pwd", Directory: app.eng.RootDir(), TargetDir: app.eng.RootDir(), Project: "demo"}})
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	openAddMenu(t, tt)
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	select {
	case d := <-decision:
		t.Fatalf("Escape in the menu answered the request with %v", d)
	case <-time.After(50 * time.Millisecond):
	}
	if tt.Menu() != nil || app.ai.mgr.PendingApproval(s.ID) == nil {
		t.Fatal("Escape should close the menu and keep the request")
	}
}

func TestAttachShortcutInComposer(t *testing.T) {
	app := chatTestApp(t)
	opened := make(chan bool, 2)
	app.ai.fileDialog = func(mygo.OpenDialogOptions) ([]string, error) { opened <- true; return nil, nil }
	tt := ui.NewTester(app.view, 1440, 900)
	app.ai.focusComposerEnd = true
	tt.Frame()
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyU)
	select {
	case <-opened:
	case <-time.After(3 * time.Second):
		t.Fatal("⌘U opened no file dialog")
	}
}

// The + menu lists commands beside a draft, which none of them may drop.
func TestSlashCommandKeepsDraft(t *testing.T) {
	app := chatTestApp(t)
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	app.ai.input = "草稿"
	tt.Frame()
	chooseAdd(t, tt, "斜杠命令")
	s := app.currentAISessionSnapshot()
	commands := app.refreshAISlashCommands("")
	app.ai.slashIdx = slices.IndexFunc(commands, func(c ai.SlashCommand) bool { return c.Name == "plan" })
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if snap := app.currentAISessionSnapshot(); snap.Mode != ai.ModePlan || len(snap.Messages) != 0 || app.ai.input != "草稿" || app.ai.popover != "" {
		t.Fatalf("mode %q, %d messages, draft %q, popover %q", snap.Mode, len(snap.Messages), app.ai.input, app.ai.popover)
	}
	for name, want := range map[string]string{"model": "草稿", "mcp": "草稿", "new": "草稿", "deploy": "/deploy 草稿"} {
		app.setComposerTextProgrammatic("草稿", ComposerEditProgram)
		item := ai.SlashCommand{Name: name, Source: "builtin"}
		if name == "deploy" {
			item.Source = "project"
		}
		app.activateSlashCommandItem(*s, item)
		if app.ai.input != want {
			t.Errorf("/%s left %q, want %q", name, app.ai.input, want)
		}
	}
	// A command being typed is not a draft.
	app.setComposerTextProgrammatic("/mod", ComposerEditProgram)
	app.activateSlashCommandItem(*s, ai.SlashCommand{Name: "model", Source: "builtin"})
	if app.ai.input != "" {
		t.Errorf("a typed command left %q", app.ai.input)
	}
}
