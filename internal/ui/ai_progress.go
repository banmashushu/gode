package ui

import (
	"fmt"
	"math"
	"strings"

	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/theme"
)

// The context meter is separate from task completion. Exact counts live
// in its tooltip, accessible label and context details popover.
func agentContextRing(c *ui.Context, p theme.Palette, color ui.Color, pct int) {
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	ui.Box(c).Width(16).Height(16).Draw(func(pt *ui.Painter, r ui.Rect) {
		pt.Stroke(ui.Rect{X: r.X + 1, Y: r.Y + 1, W: 14, H: 14}, p.TextMuted.Alpha(.36), 7, 2)
		if pct <= 0 {
			return
		}
		var points [41][2]float32
		n := (pct*40 + 99) / 100
		for i := 0; i <= n; i++ {
			angle := float64(i)*2*math.Pi*float64(pct)/(float64(n)*100) - math.Pi/2
			points[i] = [2]float32{r.X + 8 + 7*float32(math.Cos(angle)), r.Y + 8 + 7*float32(math.Sin(angle))}
		}
		pt.StrokePolyline(points[:n+1], 2, color)
	})
}

// Avoid interleaving raw checklist or plan-mode tool updates with their
// structured cards. Keep failures visible, and leave transcripts intact for export.
func visibleProgressBlocks(blocks []ai.ContentBlock, hideChecklist, hidePlanTools bool) []ai.ContentBlock {
	var out []ai.ContentBlock
	for i, b := range blocks {
		if t := b.Tool; t != nil && !t.IsError {
			skip := false
			if ai.IsPlanToolName(t.Name) {
				skip = hideChecklist
			} else {
				switch strings.ToLower(t.Name) {
				case "taskcreate", "taskupdate", "tasklist", "taskget":
					skip = hideChecklist
				case "enterplanmode", "exitplanmode":
					skip = hidePlanTools
				}
			}
			if skip {
				if out == nil {
					out = make([]ai.ContentBlock, 0, len(blocks))
					out = append(out, blocks[:i]...)
				}
				continue
			}
		}
		if out != nil {
			out = append(out, b)
		}
	}
	if out != nil {
		return out
	}
	return blocks
}

func agentProgressBar(c *ui.Context, p theme.Palette, done, total int, fillColor ui.Color) {
	if total <= 0 {
		return
	}
	ratio := float32(done) / float32(total)
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	ui.Box(c).FillWidth().Height(2.5).Draw(func(pt *ui.Painter, r ui.Rect) {
		pt.Fill(r, p.Border.Alpha(0.55), 1.25)
		if ratio > 0 {
			w := r.W * ratio
			if w < 4 {
				w = min(4, r.W)
			}
			pt.Fill(ui.Rect{X: r.X, Y: r.Y, W: w, H: r.H}, fillColor, 1.25)
		}
	})
}

func (a *App) progressIcon(c *ui.Context, p theme.Palette, status string, live bool) {
	if !live && status == "in_progress" {
		status = "interrupted"
	}
	ui.Box(c).Width(16).Height(16).Center().Shrink(0).Children(func() {
		switch status {
		case "in_progress":
			loading.Ring(c, loading.Options{Size: 14, Color: p.Text.Alpha(.8)}).Label(a.tr("进行中", "In progress"))
		case "done":
			ui.Box(c).Size(14, 14).Center().Radius(7).Background(p.TextMuted.Alpha(.85)).Children(func() {
				theme.DrawIcon(c, theme.IconCheck, 10, p.CardBg)
			})
		case "failed":
			theme.DrawIcon(c, theme.IconErrorCircle, 14, p.Error)
		case "cancelled", "interrupted":
			theme.DrawIcon(c, theme.IconStop, 12.5, p.TextDim)
		default:
			ui.Box(c).Width(13.5).Height(13.5).Draw(func(pt *ui.Painter, r ui.Rect) {
				pt.StrokeDashed(r, p.TextMuted.Alpha(.78), 6.75, 1.3)
			})
		}
	})
}

func (a *App) progressStatus(status string, live bool) string {
	switch status {
	case "failed":
		return a.tr("失败", "Failed")
	case "cancelled":
		return a.tr("已取消", "Cancelled")
	case "interrupted":
		return a.tr("未完成", "Incomplete")
	case "done":
		return a.tr("已完成", "Done")
	case "in_progress":
		if live {
			return a.tr("进行中", "Running")
		}
		return a.tr("未完成", "Incomplete")
	default:
		return a.tr("待处理", "Pending")
	}
}

// The checklist hides raw plan updates, but the provider may have supplied
// a short overview (`intro` or `explanation`) in an update call.
func planIntroduction(blocks []ai.ContentBlock) string {
	for i := len(blocks) - 1; i >= 0; i-- {
		t := blocks[i].Tool
		if t == nil || t.IsError || !ai.IsPlanToolName(t.Name) {
			continue
		}
		if intro := ai.ParsePlanIntroFromJSON([]byte(t.InputJSON)); intro != "" {
			return intro
		}
	}
	return ""
}

func (a *App) agentProgressCard(c *ui.Context, p theme.Palette, msg ai.Message, live bool) {
	key := msg.ID
	if a.ai.progressExpanded == nil {
		a.ai.progressExpanded = make(map[string]bool)
	}
	expanded, custom := a.ai.progressExpanded[key]
	if !custom {
		expanded = true
	}
	steps := msg.PlanSteps
	done := 0
	current := ""
	for _, s := range steps {
		if s.Status == "done" {
			done++
		}
		if s.Status == "in_progress" && current == "" {
			current = s.Title
		}
	}
	total := len(steps)
	title := a.tr("计划", "Plan")
	if total == 0 {
		title = a.tr("子代理", "Subagents")
		total = len(msg.Subagents)
		for _, r := range msg.Subagents {
			if r.Status == "done" {
				done++
			} else if r.Status == "in_progress" && current == "" {
				current = r.Title
			}
		}
	}
	if current == "" && done < total {
		for _, s := range steps {
			if s.Status != "done" {
				current = s.Title
				break
			}
		}
	}
	if current == "" && done == total {
		current = a.tr("已完成", "Completed")
	}
	issue := ""
	for _, child := range msg.Subagents {
		if child.Status == "failed" || child.Status == "cancelled" || child.Status == "interrupted" {
			issue = a.progressStatus(child.Status, live)
			break
		}
	}
	for _, step := range steps {
		if step.Status == "failed" || step.Status == "cancelled" || step.Status == "interrupted" {
			issue = a.progressStatus(step.Status, live)
			break
		}
	}
	if issue != "" && !live {
		if done < total && current != "" {
			current = issue + " · " + current
		} else {
			current = issue
		}
	}
	label := fmt.Sprintf("%s %d/%d", title, done, total)
	labelColor := p.Text
	if issue != "" {
		labelColor = p.Warning
	}
	intro := ""
	if len(steps) > 0 {
		intro = strings.TrimSpace(msg.PlanIntro)
		if intro == "" {
			intro = planIntroduction(msg.Blocks)
		}
	}
	introSize := a.aiChatFontSize()
	stepSize := max(float32(11), a.aiChatFontSize()-0.5)
	ui.Column(c.Key("agent-progress-"+key)).FillWidth().Gap(10).Padding(13, 15).
		Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Radius(12).Children(func() {
		headerAlign := ui.Center
		if expanded && intro != "" {
			headerAlign = ui.Start
		}
		h := ui.Row(c.Key("toggle")).MinHeight(20).FillWidth().Gap(8).AlignItems(headerAlign).Cursor(ui.CursorPointer).
			Role(ui.RoleButton).Label(label).Expanded(expanded).Focusable().Unselectable()
		h.Children(func() {
			if expanded && intro != "" {
				ui.Text(c, intro).FontSize(introSize).TextColor(p.Text).Grow(1).MinWidth(0).LineHeight(1.5).Wrap()
			} else {
				ui.Text(c, label).FontSize(stepSize).TextColor(labelColor).SingleLine().Shrink(0)
				collapsedPreview := current
				if collapsedPreview == "" {
					collapsedPreview = intro
				}
				if !expanded && collapsedPreview != "" {
					ui.Text(c, collapsedPreview).FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(collapsedPreview)
				} else {
					ui.Box(c).Grow(1)
				}
			}
			if len(steps) > 0 && len(msg.Subagents) > 0 {
				theme.DrawIcon(c, theme.IconSubagent, 12, p.TextMuted)
				ui.Textf(c, a.tr("%d 个子代理", "%d agents"), len(msg.Subagents)).FontSize(10.5).TextColor(p.TextMuted).MinWidth(0).SingleLine().Ellipsis("…")
			}
			if expanded && intro != "" {
				ui.Box(c).Padding(4, 0, 0, 0).Shrink(0).Children(func() {
					activityChevron(c, p, expanded)
				})
			} else {
				activityChevron(c, p, expanded)
			}
		})
		if h.Clicked() {
			a.ai.progressExpanded[key] = !expanded
			a.pauseAIStreamAutoScroll()
			h.ScrollIntoView()
		}
		if !expanded {
			return
		}
		if len(steps) > 0 {
			topPad := float32(0)
			if intro != "" {
				topPad = 2
			}
			ui.Column(c.Key("steps")).FillWidth().Padding(topPad, 0, 0, 0).Gap(8).Children(func() {
				for i, s := range steps {
					ui.Row(c.Key(fmt.Sprintf("step-%d", i))).FillWidth().Gap(9).AlignItems(ui.Start).Unselectable().Children(func() {
						ui.Box(c).Padding(2, 0, 0, 0).Shrink(0).Children(func() {
							a.progressIcon(c, p, s.Status, live)
						})
						col := p.TextMuted
						if s.Status == "in_progress" && live {
							col = p.Text
						} else if s.Status == "failed" {
							col = p.Error
						}
						statusLabel := a.progressStatus(s.Status, live)
						ui.Text(c, s.Title).Grow(1).MinWidth(0).FontSize(stepSize).LineHeight(1.45).TextColor(col).Wrap().Tooltip(statusLabel)
						if s.Status == "failed" || s.Status == "cancelled" || s.Status == "interrupted" || s.Status == "in_progress" && !live {
							ui.Text(c, statusLabel).FontSize(10.5).TextColor(col).SingleLine().Shrink(0)
						}
					})
				}
			})
		}
		if len(steps) > 0 && len(msg.Subagents) > 0 {
			ui.Box(c).Height(1).FillWidth().Background(p.Border)
		}
		for _, r := range msg.Subagents {
			a.subagentRow(c, p, key, r, live)
		}
	})
}

func (a *App) subagentRow(c *ui.Context, p theme.Palette, key string, r ai.SubagentRun, live bool) {
	id := "subagent-" + key + "-" + r.ID
	open := a.ai.progressExpanded[id]
	title := r.Title
	if title == "" {
		title = r.Kind
	}
	if title == "" {
		title = a.tr("子代理", "Subagent")
	}
	detail := r.Result
	if detail == "" {
		detail = r.Detail
	}
	fontSize := max(float32(10.5), a.aiChatFontSize()-1)
	row := ui.Row(c.Key(id)).FillWidth().Gap(7).AlignItems(ui.Center).Padding(3, 0).Unselectable()
	if detail != "" {
		row.Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(title)
		if row.Hovered() {
			row.Background(p.Hover).Radius(4)
		}
	}
	row.Children(func() {
		a.progressIcon(c, p, r.Status, live)
		var role string
		switch strings.ToLower(r.Kind) {
		case "gode-worker", "worker":
			role = a.tr("执行", "Worker")
		case "gode-research", "explore", "explorer":
			role = a.tr("调查", "Explore")
		}
		if role != "" {
			ui.Text(c, role).FontSize(10.5).TextColor(p.AIViolet).SingleLine().Shrink(0)
		}
		ui.Text(c, title).FontSize(fontSize).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(strings.TrimSpace(r.Kind + " " + title))
		hint := a.progressStatus(r.Status, live)
		if r.Status == "in_progress" && live && r.Detail != "" {
			hint = r.Detail
		}
		ui.Text(c, hint).FontSize(10.5).TextColor(p.TextMuted).MaxWidth(90).SingleLine().Ellipsis("…").Tooltip(hint)
		if detail != "" {
			ic := theme.IconChevR
			if open {
				ic = theme.IconChevD
			}
			theme.DrawIcon(c, ic, 9, p.TextMuted)
		}
	})
	if row.Clicked() && detail != "" {
		a.ai.progressExpanded[id] = !open
		a.pauseAIStreamAutoScroll()
		row.ScrollIntoView()
	}
	if open && detail != "" {
		ui.Column(c.Key(id+"-details")).FillWidth().Padding(2, 6, 5, 23).Children(func() {
			ui.Text(c, detail).FontSize(fontSize).TextColor(p.TextMuted).Wrap()
		})
	}
}

// aiStickyLivePlanBar renders a compact Claude-Code-style pinned task progress
// strip above the composer while a turn is actively running with PlanSteps, so
// multi-step progress remains visible even when long output scrolls past.
func (a *App) aiStickyLivePlanBar(c *ui.Context, p theme.Palette, steps []ai.PlanStep) {
	if len(steps) == 0 {
		return
	}
	done := 0
	current := ""
	for _, s := range steps {
		if s.Status == "done" {
			done++
		}
		if s.Status == "in_progress" && current == "" {
			current = s.Title
		}
	}
	if current == "" {
		for _, s := range steps {
			if s.Status != "done" {
				current = s.Title
				break
			}
		}
	}
	if current == "" {
		current = a.tr("已完成", "Completed")
	}
	total := len(steps)
	barColor := p.AIViolet
	if done == total {
		barColor = p.Success
	}
	summaryLabel := fmt.Sprintf(a.tr("任务进度 %d/%d", "Tasks %d/%d"), done, total)

	ui.Column(c.Key("ai-sticky-live-plan")).FillWidth().Background(p.GroupBg.Alpha(0.82)).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Unselectable().Children(func() {
		hdr := ui.Row(c.Key("toggle")).FillWidth().Height(26).Padding(0, 10).Gap(6).
			AlignItems(ui.Center).Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(summaryLabel)
		if hdr.Hovered() {
			hdr.Background(p.Hover.Alpha(0.55))
		}
		hdr.Children(func() {
			if done < total {
				loading.Arc(c, loading.Options{Size: 11, Color: p.AIViolet})
			} else {
				theme.DrawIcon(c, theme.IconCheck, 11, p.Success)
			}
			ui.Text(c, summaryLabel).FontSize(10.5).Bold().TextColor(barColor).SingleLine().Shrink(0)
			ui.Text(c, current).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(current)
			chev := theme.IconChevR
			if a.ai.stickyPlanExpanded {
				chev = theme.IconChevD
			}
			theme.DrawIcon(c, chev, 9.5, p.TextMuted)
		})
		if hdr.Clicked() {
			a.ai.stickyPlanExpanded = !a.ai.stickyPlanExpanded
		}
		ui.Box(c).FillWidth().Padding(0, 10, 4, 10).Children(func() {
			agentProgressBar(c, p, done, total, barColor)
		})
		if a.ai.stickyPlanExpanded {
			stepSize := max(float32(10.5), a.aiChatFontSize()-1)
			ui.Column(c.Key("drawer")).FillWidth().Padding(2, 10, 7, 10).Gap(4).Children(func() {
				for i, s := range steps {
					ui.Row(c.Key(fmt.Sprintf("sticky-step-%d", i))).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						a.progressIcon(c, p, s.Status, true)
						col := p.TextMuted
						if s.Status == "in_progress" {
							col = p.Text
						} else if s.Status == "failed" {
							col = p.Error
						}
						ui.Text(c, s.Title).Grow(1).MinWidth(0).FontSize(stepSize).TextColor(col).SingleLine().Ellipsis("…").Tooltip(s.Title)
					})
				}
			})
		}
	})
}
