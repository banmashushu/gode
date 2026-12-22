package ui

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
)

// Both context menus share the registry-only lookup. Drawing the menu must
// never start a process, read a document or grant any authority.
func (a *App) openWithMenu(m *ui.Menu, path string) {
	if a.plugins.mgr == nil || path == "" {
		return
	}
	candidates := a.plugins.mgr.Registry().MatchEditors(path)
	if len(candidates) == 0 {
		return
	}
	m.Submenu(a.tr("打开方式", "Open With"), func(sub *ui.Menu) {
		current := "builtin"
		if t := a.tabs[path]; t != nil && t.surface != nil {
			current = t.surface.plugin.QualifiedID()
		}
		suffix := a.editorSuffix(path)
		choices := func(items *ui.Menu, scope, selected string) {
			prefix := ""
			if scope != "" {
				prefix = a.tr("始终使用 ", "Always use ")
			}
			if items.Item(prefix + a.tr("内置编辑器", "Built-in Editor")).Checked(selected == "builtin").Chosen() {
				a.chooseFileEditor(path, "builtin", false, scope)
			}
			for _, provider := range candidates {
				id, title := provider.QualifiedID(), provider.Value.Title
				mode, _, err := a.plugins.mgr.EditorAccess(provider.ExtensionRef, path, false)
				label := prefix + title + " · " + provider.PluginID
				if err != nil {
					label += a.tr("（未授权或不兼容）", " (unapproved or incompatible)")
				}
				if items.Item(label).Checked(selected == id).Disabled(err != nil).Chosen() {
					a.chooseFileEditor(path, id, false, scope)
				}
				if scope == "" && mode == "edit" && items.Item(title+a.tr("（只读）", " (read-only)")).Chosen() {
					a.chooseFileEditor(path, id, true, "")
				}
			}
		}
		choices(sub, "", current)
		sub.Separator()
		sub.Submenu(a.tr("工作区默认", "Workspace Default")+" · "+suffix, func(sm *ui.Menu) {
			choices(sm, "workspace", a.plugins.editorDefaults[suffix])
			if sm.Item(a.tr("跟随用户设置", "Use User Default")).Checked(a.plugins.editorDefaults[suffix] == "").Chosen() {
				delete(a.plugins.editorDefaults, suffix)
				a.saveSession()
			}
		})
		sub.Submenu(a.tr("用户默认", "User Default")+" · "+suffix, func(sm *ui.Menu) {
			choices(sm, "user", a.cfg.Plugins.EditorDefaults[suffix])
		})
	})
}

// renderBuiltInPluginEditorBtn renders a quick-switch button inside built-in
// read-only preview bars (e.g. CSV/TSV/XLSX) when an approved plugin editor
// is available for absPath.
func (a *App) renderBuiltInPluginEditorBtn(c *ui.Context, p theme.Palette, absPath string) {
	cand, mode, name, ok := a.matchingPluginEditor(absPath)
	if !ok {
		return
	}
	label := a.tr("用 "+name+" 打开", "Open with "+name)
	if mode == "edit" {
		label = a.tr("用 "+name+" 编辑", "Edit with "+name)
	}
	tip := fmt.Sprintf(
		a.tr("切换到 %s（%s）· 右键文件或标签可设为默认", "Switch to %s (%s) · Right-click file or tab to set as default"),
		cand.Value.Title, cand.PluginID,
	)
	btn := ui.Row(c.Key("preview-plugin-edit:"+absPath)).Height(24).Padding(0, 10).Gap(5).Center().Shrink(0).
		Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(label).Tooltip(tip).
		Background(p.Accent.Alpha(0.14)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.45)).
		Transition(theme.HoverTransition())
	if btn.Hovered() {
		btn.Background(p.Accent.Alpha(0.24)).BorderColor(p.Accent.Alpha(0.70))
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(11.5).Bold().TextColor(p.Accent).SingleLine()
	})
	if btn.Clicked() {
		a.chooseFileEditor(absPath, cand.QualifiedID(), false, "")
	}
}

func (a *App) visibleFileEditor(c *ui.Context, tab *editorTab) (*editorTab, int) {
	if a.activeDiffKey != "" || a.page != 0 || a.plugins.activeTabKey != "" || a.pr.activeTabKey != "" {
		return nil, 0
	}
	if a.splitOpen {
		t := a.tabs[a.splitAbs]
		if t != nil && t.surface != nil && t.surface.views[1].controls.Focused(c) {
			return t, 1
		}
		if t != nil && t.surface == nil && a.splitEditor != nil && a.splitEditor.Focused() {
			return nil, 0
		}
	}
	if tab != nil && tab.surface != nil {
		return tab, 0
	}
	return nil, 0
}

func (a *App) fileEditorShortcuts(c *ui.Context, t *editorTab, pane int) {
	switch {
	case c.Shortcut(ui.Cmd|ui.Shift, ui.KeyS):
		a.saveAllTabs()
	case c.Shortcut(ui.Cmd, ui.KeyS):
		a.saveFileEditor(t, "", false)
	case c.Shortcut(ui.Cmd, ui.KeyW):
		if pane == 1 {
			a.closeSplitTab(t.doc.AbsPath)
		} else {
			a.requestCloseTab(t.doc.AbsPath)
		}
	case c.Shortcut(ui.Cmd|ui.Shift, ui.KeyZ) && !c.ShortcutRepeated():
		a.fileEditorHistory(t, pane, "redo")
	case c.Shortcut(ui.Cmd, ui.KeyZ) && !c.ShortcutRepeated():
		a.fileEditorHistory(t, pane, "undo")
	default:
		return
	}
	c.Invalidate()
}

func (a *App) editorRecoveryBanner(c *ui.Context, p theme.Palette, t *editorTab) {
	rec := t.editorRecovery
	if rec == nil || t.surface != nil {
		return
	}
	ui.Row(c.Key("file-recovery:"+t.doc.AbsPath)).FillWidth().Padding(7, 12).Gap(8).AlignItems(ui.Center).Background(p.Warning.Alpha(.1)).Children(func() {
		ui.Text(c, a.tr("发现未保存的插件编辑副本", "Unsaved plugin recovery copy")+" · "+rec.SavedAt.Local().Format("2006-01-02 15:04")).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").TextColor(p.Text).FontSize(12)
		if ui.Button(c, a.tr("查看", "Review")).Disabled(t.modified()).Clicked() {
			a.reviewEditorRecovery(t)
		}
		if wincIconBtn(c, p, "hide-recovery", theme.IconClose, 20, false, false, a.tr("保留副本并隐藏提示", "Keep the copy and hide this message")) {
			t.editorRecovery = nil
		}
	})
}

func (a *App) fileEditorPane(c *ui.Context, p theme.Palette, t *editorTab, pane int) {
	e := t.surface
	if e == nil {
		return
	}
	v := &e.views[pane]
	ctx := c.Key(v)
	container := ui.Column(ctx).Fill().MinHeight(0).MinWidth(0).Clip()
	if e.session != nil {
		a.surfaceShortcuts(ctx, container, e, pane)
		container.ContextMenu(func(m *ui.Menu) { a.surfaceActionsMenu(m, e.command(pane, "editor.context")) })
	}
	container.Children(func() {
		a.fileEditorToolbar(ctx, p, t, pane)
		if t.surface != e {
			return
		}
		if e.recovery != nil {
			a.fileEditorRecoveryCard(ctx, p, t)
			return
		}
		if e.session == nil {
			ui.Column(ctx).Fill().Center().Children(func() {
				ui.Text(ctx, a.tr("正在打开编辑器…", "Opening editor…")).TextColor(p.TextMuted)
			})
			return
		}
		a.refreshSurfaceIfReady(t)
		disconnected := !e.session.Alive() || e.refreshFailed
		if e.conflict || disconnected || e.problem != "" {
			a.fileEditorWarning(ctx, p, t, disconnected)
			if t.surface != e {
				return
			}
		}
		if v.tree.Root != nil {
			a.renderSurface(ctx, p, t, pane, e.busy || disconnected)
		} else if !e.busy && pane == 1 {
			if ui.Button(ctx, a.tr("重新加载分栏", "Retry Split View")).Clicked() {
				a.ensureSplitFileEditor(t)
			}
		}
	})
}

func (a *App) fileEditorToolbar(c *ui.Context, p theme.Palette, t *editorTab, pane int) {
	e := t.surface
	ready := e.session.Alive() && !e.refreshFailed && e.recovery == nil
	ui.Row(c.Key("toolbar")).FillWidth().Height(36).Shrink(0).AlignItems(ui.Center).Padding(0, 10).Gap(6).
		Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		picker := ui.Row(c.Key("editor-options")).AlignItems(ui.Center).Height(24).Padding(0, 5).Gap(5).Radius(theme.RadiusRow).
			Cursor(ui.CursorPointer).Label(a.tr("文件编辑器选项", "File Editor Options")).MinWidth(36).Tooltip(e.plugin.QualifiedID())
		if picker.Hovered() {
			picker.Background(p.Hover)
		}
		picker.Children(func() {
			theme.DrawIcon(c, theme.IconSliders, 13, p.Accent)
			label := e.plugin.Value.Title
			if label == "" {
				label = a.tr("恢复副本", "Recovery")
			}
			ui.Text(c, label).FontSize(12).Bold().MaxWidth(176).MinWidth(0).SingleLine().Ellipsis("…").TextColor(p.Text)
			theme.DrawIcon(c, theme.IconChevD, 10, p.TextDim)
		})
		picker.Menu(func(m *ui.Menu) {
			if ready && e.session.Renderer() == "webview" && m.Item(a.tr("重新加载离线页面", "Reload Offline Page")).Disabled(e.busy || e.views[pane].pageDraft()).Chosen() {
				e.views[pane].closeWebPage()
			}
			if target, ok := alternateRendererKind(e.session); ready && ok {
				switchLabel := a.tr("切换为原生渲染", "Switch to Native Renderer")
				if target == "webview" {
					switchLabel = a.tr("切换为 WebView 渲染", "Switch to WebView Renderer")
				}
				if m.Item(switchLabel).Disabled(e.modified() || e.busy).Chosen() {
					a.switchFileEditorRenderer(t, target)
				}
			}
			if m.Item(a.tr("使用内置编辑器", "Use Built-in Editor")).Disabled(e.modified() || e.busy).Chosen() {
				a.chooseFileEditor(t.doc.AbsPath, "builtin", false, "")
			}
			if m.Item(a.tr("在右侧分栏打开", "Open in Split Right")).Chosen() {
				a.openInSplit(t.doc.AbsPath)
			}
			if m.Item(a.tr("另存副本…", "Save a Copy…")).Disabled(!ready || e.readOnly || e.busy).Chosen() {
				a.chooseEditorCopy(t, false)
			}
			if m.Item(a.tr("从磁盘重新载入…", "Reload from Disk…")).Disabled(e.busy || e.recovery != nil).Chosen() {
				a.requestFileEditorReload(t)
			}
			if e.modified() && m.Item(a.tr("放弃修改并返回内置编辑器…", "Discard Changes and Use Built-in Editor…")).Disabled(e.busy).Chosen() {
				a.confirmEditorDiscard(t, func() { a.discardFileEditor(t, false) })
			}
			a.openWithMenu(m, t.doc.AbsPath)
			a.surfaceActionsMenu(m, e.command(pane, "editor.context"))
		})
		if ready && !e.readOnly && e.plugin.PluginID != "" {
			suffix := a.editorSuffix(t.doc.AbsPath)
			qid := e.plugin.QualifiedID()
			if suffix != "" && a.cfg.Plugins.EditorDefaults[suffix] != qid && a.plugins.editorDefaults[suffix] != qid {
				defLabel := a.tr("设为默认", "Set as Default")
				tip := fmt.Sprintf(a.tr("始终使用此插件打开 %s 文件", "Always open %s files with this plugin"), suffix)
				btn := ui.Row(c.Key("editor-set-default")).Height(22).Padding(0, 8).Center().Shrink(0).
					Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(defLabel).Tooltip(tip).
					Background(p.Hover).BorderWidth(1).BorderColor(p.Border).Transition(theme.HoverTransition())
				if btn.Hovered() {
					btn.Background(p.CurrentFile).BorderColor(p.Accent.Alpha(0.5))
				}
				btn.Children(func() {
					ui.Text(c, defLabel).FontSize(11).TextColor(p.TextMuted).SingleLine()
				})
				if btn.Clicked() {
					if a.cfg.Plugins.EditorDefaults == nil {
						a.cfg.Plugins.EditorDefaults = map[string]string{}
					}
					a.cfg.Plugins.EditorDefaults[suffix] = qid
					a.persistSettings()
					a.notifyToast(
						a.tr("已设为默认编辑器", "Default Editor Updated"),
						fmt.Sprintf("%s → %s", suffix, e.plugin.Value.Title),
						"ok",
					)
				}
			}
		}
		ui.Box(c).Grow(1)
		if ready {
			disabled := e.busy || e.modified()
			disabledTip := ""
			if e.modified() {
				disabledTip = a.tr("请先保存或放弃修改后再切换渲染模式", "Save or discard changes before switching renderer")
			}
			a.surfaceRendererSwitchBtn(c, p, e.session, disabled, disabledTip, func(kind string) {
				a.switchFileEditorRenderer(t, kind)
			})
			a.surfaceTitleActions(c, e, pane, "editor.title")
		}
		if e.reloading {
			ui.Text(c, a.tr("正在切换插件…", "Reloading plugin…")).TextColor(p.TextMuted).FontSize(12)
		} else if e.busy {
			ui.Text(c, "…").TextColor(p.TextDim).FontSize(13)
		}
		if e.readOnly {
			ui.Text(c, a.tr("只读", "Read-only")).TextColor(p.TextMuted).FontSize(11)
		} else if ready {
			if ui.Button(c, a.tr("撤销", "Undo")).Disabled(!e.canUndo()).Clicked() {
				a.fileEditorHistory(t, pane, "undo")
			}
			if ui.Button(c, a.tr("重做", "Redo")).Disabled(e.busy || !e.state.CanRedo).Clicked() {
				a.fileEditorHistory(t, pane, "redo")
			}
			if ui.Button(c, a.tr("保存", "Save")).Disabled(!t.modified() || e.conflict || e.request != nil).Clicked() {
				a.saveFileEditor(t, "", false)
			}
		}
	})
}

func (a *App) fileEditorWarning(c *ui.Context, p theme.Palette, t *editorTab, disconnected bool) {
	e := t.surface
	msg := e.problem
	if disconnected {
		msg = a.tr("编辑器已断开或无法刷新，未提交的输入可能尚未备份。", "Editor disconnected or out of sync. Pending input may not be backed up.")
		if !e.backupTime.IsZero() {
			msg += " · " + e.backupTime.Local().Format("15:04:05")
		}
	} else if e.conflict {
		msg = a.tr("磁盘上的文件已改变。重新载入前，请先另存需要的修改。", "The file changed on disk. Save a copy of your changes before reloading.")
	}
	ui.Column(c.Key("notice")).FillWidth().Padding(8, 12).Gap(6).Background(p.Warning.Alpha(.09)).Children(func() {
		ui.Text(c, msg).TextColor(p.Text).Wrap().FontSize(12).Role(ui.RoleAlert)
		if e.refreshFailed && e.session.Alive() && e.problem != "" {
			ui.Text(c, e.problem).TextColor(p.Error).Wrap().FontSize(12)
		}
		ui.Row(c).Wrap().AlignItems(ui.Center).Gap(6).Children(func() {
			if e.refreshFailed && e.session.Alive() {
				if ui.Button(c, a.tr("刷新视图", "Retry View")).Disabled(e.busy).Clicked() {
					a.retryFileEditorView(t)
				}
				if !e.readOnly && ui.Button(c, a.tr("导出已确认修改…", "Export Confirmed Changes…")).Disabled(e.busy).Clicked() {
					a.chooseEditorCopy(t, false)
				}
			}
			if disconnected && t.modified() && ui.Button(c, a.tr("查看恢复副本", "Review Backup")).Disabled(e.busy).Clicked() {
				a.inspectFileEditorBackup(t)
			}
			if e.conflict && !e.readOnly && !disconnected && ui.Button(c, a.tr("另存副本…", "Save a Copy…")).Disabled(e.busy).Clicked() {
				a.chooseEditorCopy(t, false)
			}
			if disconnected || e.conflict {
				if ui.Button(c, a.tr("重新载入", "Reload")).Disabled(e.busy).Clicked() {
					a.requestFileEditorReload(t)
				}
				if !t.modified() && ui.Button(c, a.tr("内置编辑器", "Built-in Editor")).Disabled(e.busy).Clicked() {
					a.chooseFileEditor(t.doc.AbsPath, "builtin", false, "")
				}
			} else if ui.Button(c, a.tr("关闭提示", "Dismiss")).Clicked() {
				e.problem = ""
			}
		})
	})
}

func (a *App) fileEditorRecoveryCard(c *ui.Context, p theme.Palette, t *editorTab) {
	e, rec := t.surface, t.surface.recovery
	_, err := a.canRestoreEditor(t, rec)
	ui.Column(c.Key("recovery")).FillWidth().Padding(20).Gap(10).Children(func() {
		ui.Text(c, a.tr("发现未保存的编辑", "Unsaved edits found")).FontSize(16).Bold().TextColor(p.Text)
		ui.Text(c, fmt.Sprintf("%s · v%s · %s", rec.Provider, rec.Version, rec.SavedAt.Local().Format("2006-01-02 15:04:05"))).Wrap().FontSize(12).TextColor(p.TextMuted)
		ui.Text(c, a.tr("恢复将使用最后一次成功备份的内容。之后的输入可能缺失，保存前不会改动原文件。", "Restore loads the last successful backup. Later input may be missing. The original stays unchanged until you save.")).TextColor(p.Text).Wrap().FontSize(12)
		if err != nil {
			ui.Text(c, err.Error()).Wrap().TextColor(p.Warning).FontSize(12)
		}
		if e.problem != "" {
			ui.Text(c, e.problem).Wrap().TextColor(p.Error).FontSize(12)
		}
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			if ui.Button(c, a.tr("恢复", "Restore")).Disabled(err != nil || e.busy).Clicked() {
				a.restoreFileEditor(t)
			}
			if ui.Button(c, a.tr("另存副本…", "Save a Copy…")).Disabled(e.busy).Clicked() {
				a.chooseEditorCopy(t, true)
			}
		})
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			if ui.Button(c, a.tr("保留副本并返回", "Keep and Return")).Disabled(e.busy).Clicked() {
				if e.session != nil {
					e.recovery = nil
				} else {
					t.editorRecovery = rec
					a.releaseFileEditor(t, "clean")
				}
			}
			if ui.Button(c, a.tr("放弃副本…", "Discard Backup…")).Disabled(e.busy).Clicked() {
				a.confirmEditorDiscard(t, func() { a.discardFileEditor(t, false) })
			}
		})
	})
}

func (a *App) chooseEditorCopy(t *editorTab, recovery bool) {
	e, parent := t.surface, a.win
	path := t.doc.AbsPath
	ext := filepath.Ext(path)
	opts := mygo.SaveDialogOptions{Parent: parent, Title: a.tr("在工作区另存为新文件", "Save as a new file in this workspace"), DefaultPath: strings.TrimSuffix(path, ext) + "-copy" + ext}
	go func() {
		dst, err := mygo.Dialog.Save(opts)
		a.postUI(func() {
			if t.surface != e || e.busy {
				return
			}
			if err != nil {
				a.fileEditorNotice(t, err)
				return
			}
			if dst == "" {
				return
			}
			if recovery {
				a.exportFileEditorRecovery(t, dst)
			} else {
				a.saveFileEditor(t, dst, false)
			}
		})
	}()
}

func (a *App) requestFileEditorReload(t *editorTab) {
	e := t.surface
	reload := func() {
		if t.modified() {
			a.discardFileEditor(t, false)
		} else {
			a.releaseFileEditor(t, "reload")
		}
		if t.surface == nil {
			a.chooseFileEditor(t.doc.AbsPath, e.plugin.QualifiedID(), e.readOnly, "")
		}
	}
	if t.modified() {
		a.confirmEditorDiscard(t, reload)
	} else {
		reload()
	}
}

func (a *App) confirmEditorDiscard(t *editorTab, done func()) {
	e := t.surface
	opts := mygo.MessageOptions{Type: mygo.MessageWarning, Parent: a.win, Message: a.tr("放弃未保存的修改和恢复副本？", "Discard unsaved edits and the recovery copy?"), Detail: t.doc.RelPath,
		Buttons: []string{a.tr("放弃", "Discard"), a.tr("取消", "Cancel")}, DefaultButton: 1, CancelButton: 1, DestructiveButtons: []int{0}}
	go func() {
		result, err := mygo.Dialog.Message(opts)
		if err == nil && result.Button == 0 {
			a.postUI(func() {
				if t.surface == e && !e.busy {
					done()
				}
			})
		}
	}()
}

func (a *App) switchFileEditorRenderer(t *editorTab, kind string) {
	if t == nil || t.surface == nil {
		return
	}
	e := t.surface
	if e.busy || e.modified() {
		a.fileEditorNotice(t, fmt.Errorf("%s", a.tr("请先保存或放弃修改后再切换渲染模式。", "Save or discard changes before switching renderer.")))
		return
	}
	qid := e.plugin.QualifiedID()
	a.setProviderRendererOverride(qid, kind)
	a.chooseFileEditor(t.doc.AbsPath, qid, e.readOnly, "")
}
