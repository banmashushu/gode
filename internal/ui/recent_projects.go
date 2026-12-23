package ui

import (
	"path/filepath"
	"slices"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/theme"
)

func (a *App) recentRemoveButton(c *ui.Context, p theme.Palette, path string) bool {
	label := a.tr("从最近项目移除 ", "Remove from recents ") + filepath.Base(path)
	if !wincIconBtn(c, p, "forget-recent:"+path, theme.IconClose, 21, false, false, label) {
		return false
	}
	a.forgetRecentProject(path)
	return true
}

// An empty path clears history, including older entries outside the welcome
// screen's five rows. Open windows and their session files are independent.
func (a *App) forgetRecentProject(path string) bool {
	recent, err := config.ForgetRecentWorkspace(a.cfgPath, path)
	if err != nil {
		a.notifyToast(a.tr("无法更新最近项目", "Could not update recent projects"), err.Error(), "error")
		return false
	}
	a.adoptRecentWorkspaces(recent)
	// Another window saving its preferences must not put old entries back.
	for _, other := range snapshotWindowApps() {
		if other != nil && other != a && other.cfgPath == a.cfgPath {
			entries := slices.Clone(recent)
			other.postUI(func() { other.adoptRecentWorkspaces(entries) })
		}
	}
	return true
}

// adoptRecentWorkspaces takes over a list that is already in the file.
func (a *App) adoptRecentWorkspaces(recent []string) {
	a.cfg.RecentWorkspaces = recent
	a.alreadySaved("recent_workspaces")
}

func (a *App) clearRecentsDialog(c *ui.Context, p theme.Palette) {
	wincDialog(c, p, &a.clearRecentsOpen, 384, 0, true, func() {
		ui.Column(c).FillWidth().Padding(16).Gap(12).Children(func() {
			ui.Text(c, a.tr("清空最近项目？", "Clear recent projects?")).Bold().TextColor(p.Text)
			ui.Text(c, a.tr("将移除全部最近项目记录。已打开的窗口、项目文件和对话都会保留。",
				"Remove all recent entries. Open windows, project files and conversations will be kept.")).Wrap().TextColor(p.TextMuted)
			ui.Row(c).FillWidth().Gap(8).Children(func() {
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "cancel-clear-recents", a.tr("取消", "Cancel"), false) {
					a.clearRecentsOpen = false
				}
				if wincPillBtn(c, p, "confirm-clear-recents", a.tr("确认清空", "Clear all"), true) && a.forgetRecentProject("") {
					a.clearRecentsOpen = false
				}
			})
		})
	})
}
