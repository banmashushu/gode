package ui

import (
	"fmt"
	"time"

	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/theme"
)

// The manager owns liveness. Never infer it from assistant prose or old logs.
func (a *App) aiTurnActivity(c *ui.Context, p theme.Palette, msg ai.Message) {
	tasks := msg.BackgroundTasks
	label := a.tr("正在处理", "Working")
	detail := ""
	if len(tasks) > 0 {
		active, failed := 0, 0
		for _, task := range tasks {
			switch task.Status {
			case "in_progress":
				active++
				if detail == "" {
					detail = task.Title
				}
			case "failed":
				failed++
			}
		}
		if active > 0 {
			label = fmt.Sprintf(a.tr("后台运行中 · %d 项", "Running in background · %d"), active)
		} else {
			label = a.tr("等待 Claude 汇总", "Waiting for Claude")
		}
		if failed > 0 {
			detail = fmt.Sprintf(a.tr("%d 项失败", "%d failed"), failed)
		}
	} else if n := len(msg.Blocks); n > 0 {
		last := msg.Blocks[n-1]
		switch {
		case last.Tool != nil && last.Tool.Running:
			detail = last.Tool.DisplayVerb
		case last.Type == "thinking":
			label = a.tr("正在思考", "Thinking")
		}
	}
	if msg.RecoveryReason != "" {
		if len(tasks) > 0 {
			detail = label
		} else {
			detail = msg.RecoveryReason
		}
		label = a.tr("主 Agent 正在恢复 · 1/1", "Recovering · 1/1")
	}
	key := "activity-" + msg.ID
	expanded := a.ai.progressExpanded[key]
	ui.Column(c.Key(key)).FillWidth().Shrink(0).Background(p.GroupBg.Alpha(.82)).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Unselectable().Children(func() {
		hdr := ui.Row(c.Key("status")).FillWidth().Height(30).Padding(0, 10).Gap(7).AlignItems(ui.Center)
		if len(tasks) > 0 {
			hdr.Role(ui.RoleButton).Label(label).Cursor(ui.CursorPointer)
			if hdr.Hovered() {
				hdr.Background(p.Hover.Alpha(.55))
			}
		}
		hdr.Children(func() {
			loading.Arc(c, loading.Options{Size: 12, Color: p.AIViolet})
			ui.Text(c, label).FontSize(11).Bold().TextColor(p.AIViolet).SingleLine().Shrink(0)
			ui.Text(c, detail).Grow(1).MinWidth(0).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…").Tooltip(detail)
			if !msg.CreatedAt.IsZero() {
				ui.Text(c, formatScheduleElapsed(c.Now().Sub(msg.CreatedAt))).FontSize(10.5).TextColor(p.TextDim).SingleLine().Shrink(0).Tooltip(a.tr("本轮用时", "Turn elapsed"))
				c.After(time.Second)
			}
			if len(tasks) > 0 {
				icon := theme.IconChevR
				if expanded {
					icon = theme.IconChevD
				}
				theme.DrawIcon(c, icon, 10, p.TextMuted)
			}
		})
		if len(tasks) > 0 && hdr.Clicked() {
			if a.ai.progressExpanded == nil {
				a.ai.progressExpanded = make(map[string]bool)
			}
			a.ai.progressExpanded[key] = !expanded
		}
		if !expanded || len(tasks) == 0 {
			return
		}
		ui.Scroll(c.Key("jobs")).FillWidth().MaxHeight(132).Children(func() {
			for _, task := range tasks {
				ui.Row(c.Key(task.ID)).FillWidth().Height(25).AlignItems(ui.Center).Gap(6).Padding(0, 10).Children(func() {
					a.progressIcon(c, p, task.Status, true)
					kind := a.tr("子代理", "Agent")
					if task.Kind == "local_bash" {
						kind = a.tr("命令", "Command")
					}
					ui.Text(c, kind).FontSize(10.5).TextColor(p.TextDim).SingleLine().Shrink(0)
					title := task.Title
					if title == "" {
						title = task.ID
					}
					ui.Text(c, title).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").FontSize(11).TextColor(p.Text).Tooltip(title)
					ui.Text(c, a.progressStatus(task.Status, true)).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Shrink(0).Tooltip(task.Detail)
				})
			}
		})
	})
}
