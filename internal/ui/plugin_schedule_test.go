package ui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/plugins"
	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

func TestPluginScheduleBars(t *testing.T) {
	t.Parallel()
	s := &godeplugin.ScheduleView{
		Days: []godeplugin.ScheduleDay{
			{Date: "2026-12-18"}, {Date: "2026-12-21"}, {Date: "2026-12-22"},
		},
		Tasks: []godeplugin.ScheduleTask{
			{StartDate: "2026-12-21", EndDate: "2026-12-25"}, // runs off the right
			{StartDate: "2026-12-17", EndDate: "2026-12-18"}, // runs off the left
			{StartDate: "2026-12-18", EndDate: "2026-12-21"}, // spans a weekend
			{StartDate: "2026-12-22", EndDate: "2026-12-22"}, // reuses lane 0
			{StartDate: "2026-12-19", EndDate: "2026-12-20"}, // hidden weekend
			{StartDate: "2026-12-14", EndDate: "2026-12-16"},
			{StartDate: "2026-12-23", EndDate: "2026-12-24"},
			{StartDate: "2026-12-21"},
		},
	}
	bars, lanes := scheduleBars(s)
	want := []scheduleBar{
		{task: 2, first: 0, last: 1, lane: 0},
		{task: 1, first: 0, last: 0, lane: 1},
		{task: 0, first: 1, last: 2, lane: 1},
		{task: 3, first: 2, last: 2, lane: 0},
	}
	if lanes != 2 || !slices.Equal(bars, want) {
		t.Fatalf("got %d lanes, bars %+v, want 2 lanes, bars %+v", lanes, bars, want)
	}
}

func TestPluginScheduleDocument(t *testing.T) {
	const prefix = "gode-plugin://test.schedule/"
	s := &godeplugin.ScheduleView{
		Period: "week", Today: "2026-12-14",
		Days: []godeplugin.ScheduleDay{
			{Date: "2026-12-14", DocumentURI: prefix + "day", Planned: 10.5, Capacity: 8},
			{Date: "2026-12-15", Planned: 2, Capacity: 8, Incomplete: true},
		},
		Tasks: []godeplugin.ScheduleTask{
			{ID: "A-1", Title: "Release", Status: "Active", Tone: "accent", DocumentURI: prefix + "issue", StartDate: "2026-12-13", EndDate: "2026-12-15", Hours: 12.5},
			{ID: "A-2", Title: "Review", Incomplete: true, StartDate: "2026-12-15", EndDate: "2026-12-15"},
		},
		Pending: []godeplugin.LinkedItem{{ID: "A-2", Title: "Review", Subtitle: "Needs estimate", DocumentURI: prefix + "pending"}},
	}
	doc := &godeplugin.DocumentView{
		URI: prefix + "week", Title: "My schedule", Meta: []godeplugin.MetaItem{{Label: "Total", Value: "≥12.5h"}},
		MarkdownBody: "Fallback body", Schedule: s,
	}
	pt := &pluginDocTab{Key: doc.URI, URI: doc.URI, View: doc}
	app := &App{}
	// Preload the targets so clicks exercise document navigation without RPC.
	app.plugins.mgr = &plugins.Manager{}
	for _, key := range []string{"issue", "day", "pending"} {
		app.plugins.tabs = append(app.plugins.tabs, &pluginDocTab{Key: key, URI: prefix + key, View: &godeplugin.DocumentView{}})
	}
	p := theme.Resolve(theme.Dark, true)
	tt := ui.NewTester(func(c *ui.Context) { app.pluginDocTabView(c, p, pt) }, 760, 640)
	tt.Frame()
	for _, label := range []string{"My schedule", "≥12.5h", "-2.5h", "≥2h", "≤6h", "Release", "12.5h", tr("待估", "TBD")} {
		if !tt.HasText(label) {
			t.Fatalf("missing %q in %v", label, tt.Texts())
		}
	}
	if tt.HasText("Fallback body") || tt.HasText("Needs estimate") {
		t.Fatal("schedule rendered the Markdown fallback or expanded pending items by default")
	}
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
		tt.Advance(300 * time.Millisecond)
		tt.Frame()
	}
	click("14")
	if app.plugins.activeTabKey != "day" {
		t.Fatal("date did not open day document")
	}
	click("Release")
	if app.plugins.activeTabKey != "issue" {
		t.Fatal("bar did not open task")
	}
	click(tr("待补全 (1)", "Needs details (1)"))
	click("Needs estimate")
	if app.plugins.activeTabKey != "pending" {
		t.Fatal("pending item did not open task")
	}
}

func TestPluginScheduleMonthScroll(t *testing.T) {
	t.Parallel()
	s := &godeplugin.ScheduleView{Period: "month", Today: "2026-12-14"}
	for day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); day.Month() == time.December; day = day.AddDate(0, 0, 1) {
		if day.Weekday() != time.Sunday && day.Weekday() != time.Saturday {
			s.Days = append(s.Days, godeplugin.ScheduleDay{Date: day.Format(time.DateOnly), Capacity: 8})
		}
	}
	s.Tasks = []godeplugin.ScheduleTask{{Title: strings.Repeat("long ", 50), StartDate: s.Today, EndDate: s.Today}}
	pt := &pluginDocTab{View: &godeplugin.DocumentView{Schedule: s}}
	app := &App{}
	p := theme.Resolve(theme.Light, false)
	tt := ui.NewTester(func(c *ui.Context) { app.pluginDocTabView(c, p, pt) }, 540, 500)
	tt.Frame()
	rect := func(label string) ui.Rect {
		t.Helper()
		r, ok := tt.Find(label)
		if !ok {
			t.Fatalf("missing %q in %v", label, tt.Texts())
		}
		return r
	}
	title := tr("计划工时", "Planned")
	left, now, next := rect(title).X, rect("14").X, rect("15").X
	if now <= left || next >= 540 || next-now < 100 {
		t.Fatalf("expected today's column centered and readable, got x positions %v, %v, %v", left, now, next)
	}
	tt.Scroll(260, 200, 80, 0)
	tt.Frame()
	if rect(title).X != left || rect("14").X >= now {
		t.Fatal("scroll must move day cells while leaving row labels fixed")
	}
}
