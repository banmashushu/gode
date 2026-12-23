package ui

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/theme"
)

type attachmentDialog func(mygo.OpenDialogOptions) ([]string, error)

type attachmentPick struct {
	session string
	cancel  context.CancelFunc
}

func (a *App) cancelAttachmentPick() {
	if pick := a.ai.filePick; pick != nil {
		pick.cancel()
		a.ai.filePick = nil
	}
}

func (a *App) attachmentPickerButton(c *ui.Context, p theme.Palette) {
	label := a.tr("选择图片或文件", "Attach images or files")
	btn := ui.Row(c.Key("ai-img-attach")).Width(23).Height(22).Shrink(0).Center().Radius(5).
		Role(ui.RoleButton).Label(label).Tooltip(a.tr("选择图片或文件（可多选）", "Attach images or files (multiple selection)"))
	if a.ai.filePick != nil {
		btn.Disabled(true).Children(func() { loading.Arc(c, loading.Options{Size: 13, Color: p.Accent}) })
		return
	}
	btn.Cursor(ui.CursorPointer)
	if btn.Hovered() {
		btn.Background(p.Hover)
	}
	btn.Children(func() { theme.DrawIcon(c, theme.IconAttachment, 14, p.TextMuted) })
	if btn.Clicked() {
		a.pickAIAttachments()
	}
}

func (a *App) pickAIAttachments() {
	if a.ai.filePick != nil || a.ai.activeID == "" {
		return
	}
	eng := a.eng
	pick := &attachmentPick{session: a.ai.activeID}
	a.ai.filePick = pick
	if !a.pickAttachments(pick, func() bool { return a.ai.filePick == pick }, func(selected []ai.ContextAttachment) {
		a.ai.filePick = nil
		if a.eng != eng || a.ai.activeID != pick.session || !a.ai.show {
			return
		}
		for _, att := range selected {
			a.addAIAttachment(att)
		}
	}) {
		a.ai.filePick = nil
		return
	}
	a.ai.popover = ""
}

// pickAttachments asks for files and reads them, and calls done with them
// while pick is wanted. Both the native sheet and document extraction stay
// off the render path.
func (a *App) pickAttachments(pick *attachmentPick, wanted func() bool, done func([]ai.ContextAttachment)) bool {
	open := a.ai.fileDialog
	win := a.windowSnapshot()
	if open == nil {
		if win == nil {
			return false
		}
		open = mygo.Dialog.Open
	}
	opts := mygo.OpenDialogOptions{
		Parent: win, Multiple: true,
		Title:       a.tr("选择图片或文件", "Attach images or files"),
		ButtonLabel: a.tr("添加", "Attach"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	pick.cancel = cancel
	go func() {
		defer cancel()
		paths, err := open(opts)
		var failures []string
		if err != nil {
			failures = append(failures, err.Error())
		}
		selected, failed := readAttachments(ctx, paths)
		if ctx.Err() != nil {
			return
		}
		a.postUI(func() {
			if !wanted() {
				return
			}
			for i, att := range selected {
				if att.Kind == "file" && a.eng != nil {
					if _, _, ok := a.eng.RootForAbsPath(att.Path); ok {
						selected[i].Label = a.eng.VirtualRelPath(att.Path)
					}
				}
			}
			done(selected)
			if failures = append(failures, failed...); len(failures) > 0 {
				a.notifyToast(a.tr("部分附件无法添加", "Could not attach files"), strings.Join(failures, "\n"), "error")
			}
		})
	}()
	return true
}

func readAttachments(ctx context.Context, paths []string) (read []ai.ContextAttachment, failures []string) {
	for _, path := range paths {
		if ctx.Err() != nil {
			return read, failures
		}
		if strings.TrimSpace(path) == "" {
			continue
		}
		att, err := ai.NewPickedAttachment(path)
		if err != nil {
			failures = append(failures, filepath.Base(path)+" · "+err.Error())
			continue
		}
		read = append(read, att)
	}
	return read, failures
}

func (a *App) fileAttachmentLabel(att ai.ContextAttachment) string {
	if att.PathOnly {
		return a.tr("仅路径 · ", "Path only · ") + att.Label
	}
	if att.Truncated {
		return a.tr("已截断 · ", "Truncated · ") + att.Label
	}
	return att.Label
}
