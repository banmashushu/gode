package ui

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

type scheduleBar struct {
	task, first, last, lane int
}

// Pack visible intervals only. Dates are inclusive ISO dates, but columns
// are the workdays supplied by the plugin, so a weekend consumes no width.
func scheduleBars(s *godeplugin.ScheduleView) ([]scheduleBar, int) {
	bars := make([]scheduleBar, 0, len(s.Tasks))
	for i, task := range s.Tasks {
		if task.StartDate == "" || task.EndDate == "" {
			continue
		}
		first, last := -1, -1
		for j, day := range s.Days {
			if day.Date >= task.StartDate && day.Date <= task.EndDate {
				if first < 0 {
					first = j
				}
				last = j
			}
		}
		if first >= 0 {
			bars = append(bars, scheduleBar{task: i, first: first, last: last})
		}
	}
	// Earliest start first permits optimal lane reuse. Prefer longer bars
	// on top when several tasks start on the same day.
	slices.SortStableFunc(bars, func(a, b scheduleBar) int {
		if a.first != b.first {
			return a.first - b.first
		}
		return b.last - a.last
	})
	var ends []int
	for i, bar := range bars {
		lane := 0
		for lane < len(ends) && ends[lane] >= bar.first {
			lane++
		}
		if lane == len(ends) {
			ends = append(ends, bar.last)
		} else {
			ends[lane] = bar.last
		}
		bars[i].lane = lane
	}
	return bars, len(ends)
}

func scheduleHours(hours float64) string {
	n := math.Round(hours*10) / 10
	if n == 0 {
		return "0h"
	}
	return strconv.FormatFloat(n, 'f', -1, 64) + "h"
}

func scheduleRange(s *godeplugin.ScheduleView) string {
	if len(s.Days) == 0 {
		return ""
	}
	from, err := time.Parse(time.DateOnly, s.Days[0].Date)
	if err != nil {
		return s.Days[0].Date
	}
	if s.Period == "month" {
		return from.Format(tr("2006年1月", "January 2006"))
	}
	full := tr("2006年1月2日", "Jan 2, 2006")
	to, err := time.Parse(time.DateOnly, s.Days[len(s.Days)-1].Date)
	if err != nil || from.Equal(to) {
		return from.Format(full)
	}
	if from.Year() != to.Year() {
		return from.Format(full) + " – " + to.Format(full)
	}
	end := tr("1月2日", "Jan 2, 2006")
	if from.Month() == to.Month() {
		end = tr("2日", "2, 2006")
	}
	return from.Format(tr("2006年1月2日", "Jan 2")) + " – " + to.Format(end)
}

func (a *App) pluginScheduleView(c *ui.Context, p theme.Palette, pt *pluginDocTab) {
	doc := pt.View
	s := doc.Schedule
	page := ui.Scroll(c.Key("schedule:" + pt.Key)).Grow(1).MinHeight(0).FillWidth().Clip()
	page.Children(func() {
		ui.Column(c).FillWidth().Padding(16, 16, 24, 16).Gap(16).Children(func() {
			a.scheduleToolbar(c, p, pt)
			if pt.Err != "" {
				ui.Text(c, pt.Err).FontSize(12).TextColor(p.Error).Wrap()
			}
			if len(doc.Meta) > 0 {
				ui.Row(c).FillWidth().Wrap().GapY(10).Children(func() {
					for i, m := range doc.Meta {
						col := ui.Column(c.Key(i)).Grow(1).Basis(104).Padding(0, 12).Gap(3)
						if i > 0 {
							col.BorderWidth(0, 0, 0, 1).BorderColor(p.Border)
						}
						col.Children(func() {
							_, fg := pluginToneColors(p, m.Tone)
							if m.Tone == "" {
								fg = p.Text
							}
							ui.Text(c, m.Label).FontSize(11.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…").Tooltip(m.Label)
							ui.Text(c, m.Value).FontSize(22).Bold().TextColor(fg).FontFeatures("tnum").SingleLine().Ellipsis("…").Tooltip(m.Value)
						})
					}
				})
			}
			if len(s.Days) > 0 {
				a.scheduleChart(c, p, pt.PluginID, s)
				scheduleLegend(c, p)
			} else {
				ui.Text(c, tr("当前时段没有工作日", "No working days in this period")).FontSize(12).TextColor(p.TextMuted)
			}
			if len(s.Pending) > 0 {
				open := ui.Local(page, "pending", func() bool { return false })
				ui.Collapsible(c.Key("pending"), fmt.Sprintf(tr("待补全 (%d)", "Needs details (%d)"), len(s.Pending)), open, func() {
					for i, item := range s.Pending {
						row := ui.ButtonBase(c.Key(i)).FillWidth().Gap(10).Padding(5, 8).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
						if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							ui.Text(c, item.ID).FontSize(11.5).TextColor(p.Accent).Shrink(0)
							ui.Text(c, item.Title).FontSize(12).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(item.Title)
							ui.Text(c, item.Subtitle).FontSize(11).TextColor(p.Warning).MaxWidthPercent(44).SingleLine().Ellipsis("…").Tooltip(item.Subtitle)
						})
						if row.Clicked() && ((item.ClickAction != nil && strings.TrimSpace(item.ClickAction.ID) != "") || item.DocumentURI != "") {
							a.openLinkedPluginItem(pt.PluginID, item)
						}
					}
				}).FillWidth()
			}
		})
	})
}

func (a *App) scheduleToolbar(c *ui.Context, p theme.Palette, pt *pluginDocTab) {
	doc := pt.View
	actions := make(map[string]godeplugin.ActionButton, len(doc.Actions))
	for _, act := range doc.Actions {
		actions[act.ID] = act
	}
	send := func(act godeplugin.ActionButton) {
		a.executePluginAction(pt.PluginID, godeplugin.ActionExecuteParams{
			ActionID: act.ID, DocumentURI: doc.URI, Payload: act.Payload,
		})
	}
	ui.Row(c).FillWidth().Wrap().Gap(8).Children(func() {
		ui.Text(c, doc.Title).Grow(1).Basis(162).MinWidth(0).FontSize(18).Bold().TextColor(p.Text).SingleLine().Ellipsis("…").Tooltip(doc.Title)
		if act, ok := actions["workload_today"]; ok && wincPillBtn(c, p, act.ID, act.Label, false) {
			send(act)
		}
		ui.Row(c).Gap(3).Children(func() {
			if act, ok := actions["workload_prev"]; ok && wincIconBtn(c, p, act.ID, theme.IconBack, 26, false, false, act.Label) {
				send(act)
			}
			ui.Text(c, scheduleRange(doc.Schedule)).FontSize(12.5).TextColor(p.Text).FontFeatures("tnum").SingleLine()
			if act, ok := actions["workload_next"]; ok && wincIconBtn(c, p, act.ID, theme.IconForward, 26, false, false, act.Label) {
				send(act)
			}
		})
		var opts []wincSegOption
		for _, id := range []string{"workload_day", "workload_week", "workload_month"} {
			if act, ok := actions[id]; ok {
				opts = append(opts, wincSegOption{Value: id, Label: act.Label})
			}
		}
		if len(opts) > 0 {
			wincSegControl(c, p, "schedule-period", "workload_"+doc.Schedule.Period, opts, func(id string) { send(actions[id]) })
		}
		for _, act := range doc.Actions {
			switch act.ID {
			case "workload_today", "workload_prev", "workload_next", "workload_day", "workload_week", "workload_month":
				continue
			case "refresh":
				if pt.Loading {
					wincSpinner(c, 16, p.Accent)
				} else if wincIconBtn(c, p, act.ID, theme.IconRefresh, 26, false, false, act.Label) {
					send(act)
				}
			default:
				if wincPillBtn(c, p, act.ID, act.Label, act.Primary) {
					send(act)
				}
			}
		}
	})
}

const (
	scheduleDateH  = 36
	scheduleCellH  = 29
	scheduleLabelW = 92
)

func (a *App) scheduleChart(c *ui.Context, p theme.Palette, pluginID string, s *godeplugin.ScheduleView) {
	bars, lanes := scheduleBars(s)
	cols := []ui.Track{ui.Fixed(scheduleLabelW)}
	for range s.Days {
		cols = append(cols, ui.Fr(1))
	}
	rows := []ui.Track{ui.Fixed(scheduleDateH + 3*scheduleCellH), ui.Fixed(10)}
	for range max(lanes, 1) {
		rows = append(rows, ui.Fixed(46))
	}
	rows = append(rows, ui.Fixed(15))

	// A single grid keeps the headers and task spans aligned when the
	// editor resizes. Pin the labels while scrolling across a month.
	sc := ui.ScrollHorizontal(c.Key("chart")).FillWidth().Shrink(0).KeepScrollbars(true).
		BorderWidth(1).BorderColor(p.Border).Radius(theme.RadiusCard).Clip()
	// Horizontal scrolling gives children unbounded width. Size the grid
	// from the viewport, never from the longest task title.
	viewW := sc.Bounds().W
	if viewW == 0 && sc.Bounds().H == 0 {
		c.Invalidate()
	}
	sc.Children(func() {
		ui.Grid(c).Width(max(viewW-2, float32(scheduleLabelW+len(s.Days)*120))).Shrink(0).
			ColumnTracks(cols...).RowTracks(rows...).Children(func() {
			for i, day := range s.Days {
				today := day.Date == s.Today
				line := p.Border
				bg := ui.Transparent
				if today {
					bg = p.Accent.Alpha(0.1)
					line = p.Accent
				}
				ui.Box(c).ColumnStart(i+2).RowStart(2).RowSpan(-1).Background(bg).
					BorderWidth(0, 0, 0, 1).BorderColor(line)
				head := ui.Column(c.Key(day.Date)).ColumnStart(i+2).RowStart(1).Sticky().Top(0).ZIndex(2).
					Background(p.CardBg).BorderWidth(0, 0, 0, 1).BorderColor(line)
				if today && s.Period == "month" && head.Bounds().W == 0 {
					head.ScrollIntoView(ui.ScrollIntoViewOptions{Inline: ui.ScrollCenter})
				}
				head.Children(func() { a.scheduleDay(c, p, day, today) })
			}
			ui.Column(c).ColumnStart(1).RowStart(1).Sticky().Left(0).Top(0).ZIndex(4).Background(p.GroupBg).Children(func() {
				for i, label := range []string{tr("日期", "Date"), tr("计划工时", "Planned"), tr("剩余工时", "Remaining"), tr("可用工时", "Capacity")} {
					h := float32(scheduleCellH)
					if i == 0 {
						h = scheduleDateH
					}
					ui.Row(c).Height(h).FillWidth().Padding(0, 10).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
						ui.Text(c, label).FontSize(12).TextColor(p.Text).SingleLine()
					})
				}
			})
			ui.Column(c).ColumnStart(1).RowStart(2).RowSpan(-1).Sticky().Left(0).ZIndex(3).
				Padding(16, 10).Background(p.GroupBg).Children(func() {
				ui.Text(c, tr("任务排期", "Tasks")).FontSize(12).Bold().TextColor(p.Text)
			})
			if len(bars) == 0 {
				ui.Row(c).ColumnStart(2).ColumnSpan(-1).RowStart(3).Padding(0, 14).Children(func() {
					ui.Text(c, tr("暂无排期任务", "No scheduled tasks")).FontSize(12).TextColor(p.TextMuted)
				})
			}
			for _, bar := range bars {
				ui.Box(c.Key(bar.task)).ColumnStart(2+bar.first).ColumnSpan(bar.last-bar.first+1).
					RowStart(3+bar.lane).Padding(7, 5).Children(func() {
					a.scheduleTask(c, p, pluginID, s.Tasks[bar.task], viewW)
				})
			}
		})
	})
}

func (a *App) scheduleDay(c *ui.Context, p theme.Palette, day godeplugin.ScheduleDay, today bool) {
	date, err := time.Parse(time.DateOnly, day.Date)
	weekday, dayNum := "", day.Date
	if err == nil {
		weekday = tr("周"+string([]rune("日一二三四五六")[date.Weekday()]), date.Format("Mon"))
		dayNum = strconv.Itoa(date.Day())
	}
	head := ui.ButtonBase(c).FillWidth().Height(scheduleDateH).Gap(5).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Tooltip(day.Date)
	if day.DocumentURI != "" {
		head.Cursor(ui.CursorPointer)
	}
	if today {
		head.Background(p.Accent.Alpha(0.12))
	}
	if head.Hovered() && day.DocumentURI != "" {
		head.Background(p.Selected)
	}
	head.Children(func() {
		ui.Text(c, weekday).FontSize(13).Bold().TextColor(p.Text)
		num := ui.Row(c).Center().Height(24)
		fg := p.Text
		if today {
			num.Width(24).Radius(12).Background(p.AccentFill)
			fg = p.OnAccent
		}
		num.Children(func() { ui.Text(c, dayNum).FontSize(13).Bold().TextColor(fg).FontFeatures("tnum") })
	})
	if head.Clicked() && day.DocumentURI != "" {
		a.openPluginDocument(day.DocumentURI, false)
	}

	planned, left := scheduleHours(day.Planned), scheduleHours(day.Capacity-day.Planned)
	tint := p.Success
	if day.Incomplete {
		tint = p.Warning
		if day.Planned > 0 {
			planned, left = "≥"+planned, "≤"+left
		} else {
			planned, left = tr("待估", "TBD"), "—"
		}
	}
	if day.Planned > day.Capacity+1e-8 {
		tint = p.Error
	}
	cell := func(value string, fg, bg ui.Color, bold bool) {
		ui.Row(c).Height(scheduleCellH).FillWidth().Center().Background(bg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			txt := ui.Text(c, value).FontSize(13).TextColor(fg).FontFeatures("tnum").SingleLine()
			if bold {
				txt.Bold().FontSize(14)
			}
		})
	}
	cell(planned, p.Text, tint.Alpha(0.26), true)
	cell(left, tint, tint.Alpha(0.10), true)
	bg := ui.Transparent
	if today {
		bg = p.Accent.Alpha(0.1)
	}
	cell(scheduleHours(day.Capacity), p.TextMuted, bg, false)
}

func scheduleStatus(c *ui.Context, p theme.Palette, tone string) {
	switch tone {
	case "ok":
		ui.Box(c).Size(13, 13).Shrink(0).Radius(7).Center().Background(p.Success).Children(func() {
			theme.DrawIcon(c, theme.IconCheck, 10, p.CardBg)
		})
	case "accent":
		ui.Box(c).Size(13, 13).Shrink(0).Radius(7).BorderWidth(1.5).BorderColor(p.Accent).Center().Children(func() {
			ui.Box(c).Size(6, 6).Radius(3).Background(p.Accent)
		})
	default:
		ui.Box(c).Size(13, 13).Shrink(0).Radius(7).BorderWidth(1).BorderColor(p.TextMuted).Background(p.Hover)
	}
}

func (a *App) scheduleTask(c *ui.Context, p theme.Palette, pluginID string, task godeplugin.ScheduleTask, viewW float32) {
	hours := scheduleHours(task.Hours)
	if task.Incomplete {
		hours = tr("待估", "TBD")
	}
	dates := task.StartDate
	if task.EndDate != task.StartDate {
		dates += " – " + task.EndDate
	}
	tip := strings.TrimSpace(task.ID+"  "+task.Title) + "\n" + strings.TrimSpace(task.Status+"  "+dates) + "\n" + tr("本期计划 ", "Planned this period ") + hours
	if task.Detail != "" {
		tip += "\n" + task.Detail
	}
	_, tint := pluginToneColors(p, task.Tone)
	bg := tint.Alpha(0.16)
	if task.Tone == "accent" {
		bg = p.AccentFill.Alpha(0.45)
	}
	bar := ui.ButtonBase(c).Fill().Justify(ui.Start).Padding(0, 7, 0, 0).Gap(6).Radius(5).Clip().BorderWidth(1).
		BorderColor(tint.Alpha(0.45)).Background(bg).Tooltip(tip).Label(tip)
	clickable := (task.ClickAction != nil && strings.TrimSpace(task.ClickAction.ID) != "") || task.DocumentURI != ""
	if clickable {
		bar.Cursor(ui.CursorPointer)
		if bar.Hovered() {
			bar.BorderColor(tint).Background(tint.Alpha(0.32))
		}
	}
	bar.Children(func() {
		ui.Box(c).Width(4).Shrink(0).FillHeight().Background(tint)
		ui.Row(c).Grow(1).MinWidth(0).MaxWidth(max(96, viewW-scheduleLabelW-30)).Sticky().Left(scheduleLabelW + 9).Gap(5).Children(func() {
			if task.Tone == "ok" || task.Tone == "accent" {
				scheduleStatus(c, p, task.Tone)
			}
			ui.Text(c, task.Title).FontSize(12).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			ui.Text(c, hours).FontSize(11.5).Bold().TextColor(p.Text).FontFeatures("tnum").Shrink(0)
		})
	})
	if bar.Clicked() {
		switch {
		case task.ClickAction != nil && strings.TrimSpace(task.ClickAction.ID) != "":
			a.executePluginAction(pluginID, godeplugin.ActionExecuteParams{
				ActionID:    task.ClickAction.ID,
				DocumentURI: task.DocumentURI,
				Payload:     task.ClickAction.Payload,
			})
		case task.DocumentURI != "":
			a.openPluginDocument(task.DocumentURI, false)
		}
	}
}

func scheduleLegend(c *ui.Context, p theme.Palette) {
	ui.Row(c).FillWidth().Wrap().Gap(18).Padding(0, 6).Children(func() {
		for i, label := range []string{tr("未开始", "To do"), tr("进行中", "In progress"), tr("已完成", "Done")} {
			ui.Row(c).Gap(7).Children(func() {
				scheduleStatus(c, p, []string{"", "accent", "ok"}[i])
				ui.Text(c, label).FontSize(11.5).TextColor(p.TextMuted)
			})
		}
	})
}
