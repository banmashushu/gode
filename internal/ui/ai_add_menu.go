package ui

import (
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/theme"
)

// permissionPolicy is a permission a conversation can have, as its settings
// and the + menu of the composer list it.
type permissionPolicy struct {
	policy      ai.ApprovalPolicy
	label, flag string
}

func (a *App) permissionPolicies() []permissionPolicy {
	return []permissionPolicy{
		{ai.ApprovalReview, a.tr("缓冲审阅（推荐）", "Buffer Review"), "acceptEdits"},
		{ai.ApprovalAuto, a.tr("自动放行", "Auto-Approve"), "auto"},
		{ai.ApprovalBypass, a.tr("跳过确认 (YOLO)", "Bypass"), "bypassPermissions"},
		{ai.ApprovalReadOnly, a.tr("不询问（仅安全）", "Don't Ask"), "dontAsk"},
	}
}

// permissionLabel is the short name of what sess may do now.
func (a *App) permissionLabel(sess ai.Session) string {
	switch sess.Mode {
	case ai.ModePlan:
		return "Plan"
	case ai.ModeAsk:
		return "Ask"
	}
	return permissionShortLabel(a.effectiveSessionApproval(sess), a.cfg.Locale == "en")
}

var menuIcons sync.Map // *ui.SVG → ui.MenuIcon

// menuIcon is ic for a menu item, made once.
func menuIcon(ic theme.IconSpec) ui.MenuIcon {
	if made, ok := menuIcons.Load(ic.Fallback); ok {
		return made.(ui.MenuIcon)
	}
	icon, err := mygo.NewMenuIconSVG(ic.Fallback, true)
	if err != nil {
		return nil
	}
	made, _ := menuIcons.LoadOrStore(ic.Fallback, ui.MenuIcon(icon))
	return made.(ui.MenuIcon)
}

// aiAddMenuButton is the + of the composer: one menu for what can be added to
// a message and how it runs. Typing / or @ opens the same lists directly.
func (a *App) aiAddMenuButton(c *ui.Context, p theme.Palette, sess ai.Session) {
	btn := ui.Row(c.Key("ai-add-menu")).Width(26).Height(24).Shrink(0).Center().Radius(theme.RadiusRow).
		Transition(theme.HoverTransition()).Role(ui.RoleButton).Label(a.tr("添加文件、上下文或命令", "Add files, context or commands"))
	if a.ai.filePick != nil {
		btn.Disabled(true).Children(func() { loading.Arc(c, loading.Options{Size: 13, Color: p.Accent}) })
		return
	}
	btn.Cursor(ui.CursorPointer)
	fg := p.TextMuted
	if a.ai.addMenuOpen {
		btn.Background(p.Selected)
		fg = p.Text
	} else {
		btn.Tooltip(a.tr("添加文件、上下文或命令", "Add files, context or commands"))
		if btn.Hovered() {
			btn.Background(p.Hover)
			fg = p.Text
		}
	}
	btn.Children(func() { theme.DrawIcon(c, theme.IconPlus, 15, fg) })
	btn.PopoverMenuButton(func(m *ui.Menu) { a.aiAddMenu(m, sess) },
		ui.PopoverMenuButtonOptions{At: ui.AnchorTopStart, Self: ui.AnchorBottomStart, Open: &a.ai.addMenuOpen})
}

func (a *App) aiAddMenu(m *ui.Menu, sess ai.Session) {
	if m.Item(a.tr("添加图片或文件", "Add files or photos")).Icon(menuIcon(theme.IconAttachment)).Shortcut(ui.Cmd, ui.KeyU).Chosen() {
		a.pickAIAttachments()
	}
	if m.Item(a.tr("添加文件夹到工作区", "Add folder to workspace")).Icon(menuIcon(theme.IconFolder)).
		Tooltip(a.tr("AI 也可以访问加入的文件夹", "The agent can access it too")).Chosen() {
		a.pickFolderAndAddToWorkspace()
	}
	m.Separator()
	if m.Item(a.tr("上下文", "Context")).Icon(menuIcon(theme.IconMention)).Trailing("@").Chosen() {
		a.ai.popover = "at"
		a.ai.atQuery = ""
		a.ai.atFromTyping = false
	}
	if m.Item(a.tr("斜杠命令", "Slash commands")).Icon(menuIcon(theme.IconSlash)).Trailing("/").Chosen() {
		a.ai.popover = "slash"
		a.ai.slashIdx = 0
		a.ai.slashDirty = true
		a.ai.focusComposerEnd = true // its keys choose the command
	}
	m.Submenu(a.tr("插件", "Plugins"), func(m *ui.Menu) {
		installed := a.toolCatalog().primary
		for _, t := range installed {
			if m.Item(t.plugin).ID(t.ref.PluginID).Icon(menuIcon(t.glyph())).Chosen() {
				a.focusSidebar(sidebarPlugins)
				a.centerPage("plugin:" + t.ref.PluginID)
			}
		}
		if len(installed) > 0 {
			m.Separator()
		}
		if m.Item(a.tr("管理插件…", "Manage plugins…")).Chosen() {
			a.openSettings("plugins")
		}
	}).Icon(menuIcon(theme.IconPlug))
	m.Separator()
	m.Submenu(a.tr("权限模式", "Permission mode"), func(m *ui.Menu) {
		now, locked := a.effectiveSessionApproval(sess), a.isSessionContractReadOnly(sess)
		for _, pol := range a.permissionPolicies() {
			if m.Item(pol.label).Radio(now == pol.policy).Disabled(locked && pol.policy != ai.ApprovalReadOnly).Chosen() {
				a.applyAIPermissionPolicy(sess.ID, pol.policy)
			}
		}
	}).Icon(menuIcon(theme.IconPermission)).Trailing(a.permissionLabel(sess))
}
