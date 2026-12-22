package ui

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/egoist/mygo/ui"
	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

func (v *nativeSurfaceView) Render(c *ui.Context, p theme.Palette, root *godeplugin.Node, readOnly, busy bool, emit nativeSurfaceEmitter) {
	v.Sync(root, readOnly)
	if root == nil {
		return
	}
	if v.requestFocus && v.focusID == "" {
		// Prefer an editable field, then copyable text. A form without
		// either takes focus on its first enabled control.
		for _, f := range v.order {
			if f.kind == "input" && !f.disabled {
				v.focusID = f.id
				if f.editable {
					break
				}
			}
		}
	}
	layout := root
	if ime := v.composition; ime != nil {
		if ime.field.visible && ime.field.editable {
			layout = &ime.layout
		} else {
			v.composition = nil
		}
	}
	v.orphanedGridDrafts(c, p)
	v.orphanedCanvasDrafts(c, p)
	fullHeight := len(v.gridOrder) > 0 || isFullHeightRoot(layout)
	if fullHeight {
		// Full-height roots (grid, split, canvas, bitmap) own their own scroll/viewport.
		v.gridEmit = emit
		ui.Column(c.Key(v)).Bind(&v.gridRoot).FillWidth().Grow(1).MinWidth(0).MinHeight(0).Clip().Children(func() {
			v.drawPendingLinkConfirm(c, p)
			for _, f := range v.unavailable {
				v.unavailableDraft(c, p, f, busy)
			}
			v.drawNodeLayout(c, p, layout, false, busy, true)
		})
		v.gridEmit = nil
	} else {
		ui.Column(c.Key(v)).FillWidth().Grow(1).MinWidth(0).MinHeight(0).Clip().Children(func() {
			v.drawPendingLinkConfirm(c, p)
			ui.Scroll(c.Key("native-scroll")).TrackScroll(&v.scroll).FillWidth().Grow(1).MinHeight(0).Clip().Children(func() {
				ui.Column(c).FillWidth().Shrink(0).Padding(12).Gap(10).Children(func() {
					for _, f := range v.unavailable {
						v.unavailableDraft(c, p, f, busy)
					}
					v.drawNodeLayout(c, p, layout, false, busy && v.pending == nil, false)
				})
			})
		})
	}
	if layout != root && v.composition == nil {
		c.Invalidate()
	}
	if !busy && v.pending == nil && v.composition == nil {
		if _, err := v.dispatch(emit, false); err != nil {
			c.Invalidate()
		}
	}
}

// A replacement tree can remove a control or revoke edit access. Keep the
// value available to copy; hiding it would leave a dirty, unsavable view.
func (v *nativeSurfaceView) unavailableDraft(c *ui.Context, p theme.Palette, f *nativeField, busy bool) {
	ui.Column(c.Key(f)).FillWidth().Gap(5).Padding(8).Radius(theme.RadiusRow).Background(p.Warning.Alpha(.08)).Children(func() {
		ui.Text(c, fmt.Sprintf(tr("%s 已无法编辑，请复制需要保留的内容。", "%s is no longer editable. Copy any changes you need to keep."), f.label)).
			Role(ui.RoleAlert).TextColor(p.Warning).FillWidth()
		ui.Text(c, fmt.Sprint(f.value())).FillWidth().Selectable()
		if ui.Button(c, tr("放弃此草稿", "Discard draft")).AlignSelf(ui.Start).Disabled(busy || v.pending != nil).Clicked() {
			f.restore(f.base)
		}
	})
}

func nativeTone(p theme.Palette, tone string) ui.Color {
	switch tone {
	case "muted":
		return p.TextMuted
	case "accent":
		return p.Accent
	case "warning":
		return p.Warning
	case "success":
		return p.Success
	case "error":
		return p.Error
	}
	return p.Text
}

func (v *nativeSurfaceView) drawNode(c *ui.Context, p theme.Palette, n *godeplugin.Node, inRow, frozen bool) {
	v.drawNodeLayout(c, p, n, inRow, frozen, len(v.gridOrder) > 0)
}

func (v *nativeSurfaceView) drawNodeLayout(c *ui.Context, p theme.Palette, n *godeplugin.Node, inRow, frozen, bounded bool) {
	if n.Type == "grid" {
		ui.Column(c.Key(n.ID)).MinWidth(0).MinHeight(0).Grow(cmp.Or(n.Props.Grow, 1)).Clip().Children(func() {
			v.drawGrid(c, p, n, frozen)
		})
		return
	}
	switch n.Type {
	case "card", "badge", "divider", "progress", "markdown", "image", "split", "list", "tree":
		v.drawWidgetNode(c, p, n, inRow, frozen, bounded)
		return
	case "canvas":
		v.drawCanvasNode(c, p, n, inRow, frozen, bounded)
		return
	case "bitmap":
		v.drawBitmapNode(c, p, n, inRow, frozen, bounded)
		return
	}
	var box ui.Element
	if n.Type == "row" {
		box = ui.Row(c.Key(n.ID)).Wrap().AlignItems(ui.Start)
	} else {
		box = ui.Column(c.Key(n.ID))
	}
	if bounded && (godeplugin.HasGrid(n) || godeplugin.HasCanvas(n) || godeplugin.HasBitmap(n) || hasFullHeightWidget(n)) {
		box.Grow(cmp.Or(n.Props.Grow, 1)).MinWidth(0).MinHeight(0).Clip()
	} else if inRow && n.Type == "button" && n.Props.Grow == 0 {
		box.MaxWidthPercent(100).AlignSelf(ui.End)
	} else if inRow {
		box.Basis(140).Grow(cmp.Or(n.Props.Grow, 1)).MinWidth(0)
	} else {
		box.FillWidth().Shrink(0)
	}
	switch n.Type {
	case "column", "row":
		box.Gap(n.Props.Gap).Padding(n.Props.Padding).Children(func() {
			for i := range n.Children {
				v.drawNodeLayout(c, p, &n.Children[i], n.Type == "row", frozen, bounded)
			}
		})
	case "text":
		box.Children(func() {
			ui.Text(c, n.Props.Text).TextColor(nativeTone(p, n.Props.Tone)).FillWidth().Selectable()
		})
	default:
		f := v.fields[n.ID]
		if f != nil && f.visible && f.kind == n.Type {
			box.Gap(4).Children(func() { v.drawControl(c, p, n, f, !frozen && f.editable) })
		}
	}
}

func (v *nativeSurfaceView) drawControl(c *ui.Context, p theme.Palette, n *godeplugin.Node, f *nativeField, edit bool) {
	var control, caption ui.Element
	if (f.kind == "input" || f.kind == "select") && n.Props.Label != "" {
		caption = ui.Text(c, f.label).FontSize(12).TextColor(p.TextMuted).FillWidth()
	}
	switch f.kind {
	case "input":
		// A save elsewhere in the document can temporarily freeze the
		// form. Let the IME finish locally without unlocking any events.
		keepIME := f.composing && f.editable
		before := f.text
		control = ui.TextInput(c.Key(f), &f.text).FillWidth().MinWidth(0).Placeholder(n.Props.Placeholder).Disabled(f.disabled).ReadOnly(!edit && !keepIME)
		f.inputQueued = false
		// TextInput consumes undo before window shortcuts. Route the key
		// and native Edit-menu commands to the shared document history.
		// The menu also queued a local text edit, so suppress that copy.
		if f.menuHistory {
			f.text = before
			f.menuHistory = false
		}
		if edit {
			control.OnTextKey(func(k ui.TextKey) bool {
				switch {
				case k.Key == ui.KeyZ && k.Mods == ui.Cmd:
					v.history = "undo"
				case k.Key == ui.KeyZ && k.Mods == ui.Cmd|ui.Shift, k.Key == ui.KeyY && k.Mods == ui.Cmd:
					v.history = "redo"
				default:
					return false
				}
				return true
			}).ObserveInput(func(ev ui.InputEvent) {
				// Window close and tab menus can run between the native input
				// and the build that copies that input to f.text.
				if ev.Kind == ui.InputText || ev.Kind == ui.InputCompose ||
					ev.Kind == ui.InputKeyDown && (ev.Key == ui.KeyDelete || ev.Key == ui.KeyBackspace) ||
					ev.Kind == ui.InputCommand && (ev.Text == "paste" || ev.Text == "pasteAndMatchStyle" || ev.Text == "cut" || ev.Text == "delete") {
					f.inputQueued = true
				}
				if ev.Kind == ui.InputCommand && !f.composing && (ev.Text == "undo" || ev.Text == "redo") {
					v.history = ev.Text
					f.menuHistory = true
				}
			})
		}
		if composing := control.Composing(); composing != f.composing {
			f.composing = composing
			if composing {
				v.composition = &nativeComposition{field: f, layout: *v.root}
			} else if v.composition != nil && v.composition.field == f {
				v.composition = nil
			}
		}
	case "toggle":
		control = ui.Checkbox(c.Key(f), &f.on, f.label).Disabled(!edit).MaxWidthPercent(100)
	case "select":
		control = nativeSelect(c, p, n, f, edit)
	case "button":
		control = ui.Button(c.Key(f), "").Disabled(!edit || v.action != nil).MaxWidthPercent(100).AlignSelf(ui.Start)
		control.Children(func() {
			ui.Text(c, n.Props.Text).TextColor(nativeTone(p, n.Props.Tone)).MinWidth(0)
		})
		if control.Clicked() && edit && v.action == nil {
			v.action = &nativeInteraction{id: f.id, typ: "activate"}
		}
	case "tabs":
		control = v.drawTabs(c, p, n, f, edit && v.action == nil)
	}
	if f.kind != "tabs" {
		control.Label(f.label)
	}
	if caption.Valid() {
		control.LabelledBy(caption)
	}
	v.controlFocus(c, control, f, edit)
	if edit && (f.kind == "input" || f.kind == "toggle" || f.kind == "select") {
		submitted := v.submitted(f)
		if control.Changed() {
			f.conflict, f.problem = false, ""
			f.queued = f.kind != "input" && f.value() != submitted
		}
		if !f.composing && control.Shortcut(0, ui.KeyEscape) {
			f.restore(submitted)
		} else if f.kind == "input" && !f.composing && !f.conflict && (control.Submitted() || control.FocusLeft() && f.problem == "") {
			f.queued = f.value() != submitted
		}
	}
	if f.problem != "" {
		msg := ui.Text(c, f.problem).Role(ui.RoleAlert).TextColor(p.Error).FontSize(12).FillWidth()
		control.Invalid(true).ErrorMessage(msg)
	}
}

func (v *nativeSurfaceView) controlFocus(c *ui.Context, control ui.Element, f *nativeField, edit bool) {
	if v.requestFocus && !f.disabled && (v.focusID == f.id || v.focusID == "" && edit) {
		control.Focus()
		v.requestFocus = false
	} else if !v.requestFocus && f.focusedControl != 0 && f.focusedControl != control.ID() && v.Focused(c) {
		// MyGo keys include the parent. Moving a stable node to a new
		// group changes its widget identity, but not its input or caret.
		control.Focus()
		if f.kind == "input" {
			control.SetTextSelection(f.selectionStart, f.selectionEnd)
		}
	}
	f.focusedControl = 0
	if control.Focused() {
		f.focusedControl = control.ID()
		if f.kind == "input" {
			f.selectionStart, f.selectionEnd = control.TextSelection()
		}
	}
}

func nativeSelect(c *ui.Context, p theme.Palette, n *godeplugin.Node, f *nativeField, edit bool) ui.Element {
	title := f.text
	for _, opt := range n.Props.Options {
		if opt.ID == f.text {
			title = opt.Title
			break
		}
	}
	sel := ui.SelectBase(c.Key(f), &f.text)
	trigger := sel.Trigger.Value(title).Disabled(!edit).FillWidth().MinWidth(0).Padding(6, 10).Gap(5).
		Background(p.GroupBg).Border(1, p.Border).Radius(theme.RadiusRow)
	trigger.Children(func() {
		ui.Text(c, title).SingleLine().Ellipsis("…").Grow(1).MinWidth(0).Tooltip(title)
		theme.DrawIcon(c, theme.IconChevD, 12, p.TextMuted)
	})
	if !edit {
		sel.SetOpen(false)
	}
	sel.Popup(func(panel ui.Element) {
		_, h := c.Size()
		panel.Background(p.PopupBg).Border(1, p.PopupBorder).Radius(theme.RadiusRow).Padding(4)
		ui.Scroll(c).MaxHeight(min(260, h*0.45)).FillWidth().Children(func() {
			for _, opt := range n.Props.Options {
				c.Key(opt.ID)
				item := sel.Item(opt.ID).Padding(5, 8).FillWidth().Shrink(0).Radius(theme.RadiusRow)
				if item.Highlighted() {
					item.Background(p.Selected)
				} else if opt.ID == f.text {
					item.Background(p.GroupBg)
				}
				item.Children(func() { ui.Text(c, opt.Title).MinWidth(0).TextColor(p.Text) })
			}
		})
	})
	return trigger
}

func (v *nativeSurfaceView) drawTabs(c *ui.Context, p theme.Palette, n *godeplugin.Node, f *nativeField, edit bool) ui.Element {
	index := 0
	for i, opt := range n.Props.Items {
		if opt.ID == n.Props.Selected {
			index = i
			break
		}
	}
	hasClosable := n.Props.Closable
	showClose := hasClosable && slices.Contains(n.Events, "tabs.close")
	var selected ui.Element
	closedID := ""
	ui.ScrollHorizontal(c.Key(f)).FillWidth().Height(32).Clip().Children(func() {
		tabs := ui.TabsBase(c, &index, len(n.Props.Items))
		tabs.List.Label(f.label).Gap(4).AlignItems(ui.Center).Children(func() {
			for i, opt := range n.Props.Items {
				c.Key(opt.ID)
				active := i == index
				tab := tabs.Tab(i).Height(30).Gap(6).AlignItems(ui.Center).Disabled(!edit).Radius(theme.RadiusRow)
				if showClose {
					tab.Padding(0, 6, 0, 10)
				} else {
					tab.Padding(0, 10)
				}
				hovered := tab.Hovered()
				if hasClosable {
					if active {
						selected = tab
						tab.Background(p.Accent.Alpha(.14)).BorderWidth(1).BorderColor(p.Accent.Alpha(.45)).TextColor(p.Accent)
					} else if hovered {
						tab.Background(p.Hover).BorderWidth(1).BorderColor(p.Border).TextColor(p.Text)
					} else {
						tab.Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).TextColor(p.TextMuted)
					}
				} else {
					if active {
						selected = tab
						tab.Background(p.Accent.Alpha(.13)).TextColor(p.Accent)
					} else if hovered {
						tab.Background(p.Hover)
					}
				}
				tab.Children(func() {
					ui.Text(c, opt.Title).SingleLine()
					if showClose {
						closeBox := ui.Row(c.Key("tab-close:" + opt.ID)).Width(16).Height(16).Shrink(0).Center().Radius(4).Cursor(ui.CursorPointer)
						if edit && closeBox.Hovered() {
							closeBox.Background(p.Hover)
						}
						closeBox.Children(func() {
							col := p.TextDim
							if active || hovered {
								col = p.TextMuted
							}
							if edit && closeBox.Hovered() {
								col = p.Text
							}
							theme.DrawIcon(c, theme.IconClose, 9.5, col)
						})
						if edit && closeBox.Clicked() {
							closedID = opt.ID
						}
					}
				})
			}
		})
		if closedID != "" && edit && showClose {
			v.action = &nativeInteraction{f.id, "tabs.close", closedID}
		} else if tabs.List.Changed() && edit && slices.Contains(n.Events, "select") {
			v.action = &nativeInteraction{f.id, "select", n.Props.Items[index].ID}
		}
	})
	return selected
}
