package ui

import (
	"encoding/json"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

func TestPluginTimeActionIsOptIn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, details string
		actionable    bool
	}{
		{"legacy", `{"estimate":"2h","progress":0.5}`, false},
		{"undeclared", `{"estimate":"2h","progressActionId":"other"}`, false},
		{"no estimate", `{"progressActionId":"add-time"}`, true},
		{"zero progress", `{"progressActionId":"add-time","estimate":"2h","spent":"0m","remaining":"2h"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var details godeplugin.DocumentDetails
			if err := json.Unmarshal([]byte(tc.details), &details); err != nil {
				t.Fatal(err)
			}
			doc := &godeplugin.DocumentView{
				Actions: []godeplugin.ActionButton{{ID: "refresh"}, {ID: "add-time", Label: "登记工时", Payload: "DEMO-1"}},
				Details: &details,
			}
			app := &App{}
			var clicks []godeplugin.ActionButton
			tt := ui.NewTester(func(c *ui.Context) {
				if act := app.pluginTimeDetails(c, theme.Resolve(theme.Dark, true), doc); act != nil {
					clicks = append(clicks, *act)
				}
			}, 214, 340)
			if got := tt.HasText("登记工时"); got != tc.actionable {
				t.Fatalf("unexpected worklog action: %v", tt.Texts())
			}
			if tc.actionable {
				box, ok := tt.Find(tr("工时", "Time") + " · 登记工时")
				if !ok || box.W < 165 || box.H < 28 {
					t.Fatalf("time section is not an accessible target: %+v", box)
				}
				tt.ClickAt(box.X+12, box.Y+box.H*0.55)
				if len(clicks) != 1 || clicks[0].ID != "add-time" || clicks[0].Payload != "DEMO-1" {
					t.Fatalf("expected one declared action, got %v", clicks)
				}
			} else {
				tt.ClickAt(20, 20)
				if len(clicks) != 0 {
					t.Fatalf("read-only details triggered an action: %v", clicks)
				}
			}
		})
	}
}

func TestPluginDocActionButtonBusyBlocksDuplicateClicks(t *testing.T) {
	t.Parallel()
	app := &App{}
	p := theme.Resolve(theme.Dark, true)
	pt := &pluginDocTab{
		Key:      "pdoc:gode-plugin://gode.atlassian/jira/YAAS-21699",
		URI:      "gode-plugin://gode.atlassian/jira/YAAS-21699",
		PluginID: "gode.atlassian",
		Title:    "YAAS-21699",
		View: &godeplugin.DocumentView{
			URI:       "gode-plugin://gode.atlassian/jira/YAAS-21699",
			TabTitle:  "YAAS-21699",
			Title:     "YAAS-21699 Demo",
			KindBadge: "Jira · 子任务",
			Details:   &godeplugin.DocumentDetails{Heading: "详情"},
			Actions: []godeplugin.ActionButton{
				{ID: "transition", Label: "变更状态", Payload: "YAAS-21699"},
				{ID: "refresh", Label: "刷新", Payload: "YAAS-21699"},
			},
		},
	}

	var busyClicks int
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Gap(8).Children(func() {
			app.pluginDetailsHeader(c, p, pt)
			if wincPillBtnBusy(c, p, "probe-btn", "测试按钮", true, app.isPluginActionPending(pt.PluginID, pt.URI, "transition")) {
				busyClicks++
			}
		})
	}, 900, 260)
	tt.Frame()

	// Not busy: clicking probe-btn fires.
	tt.Click("测试按钮")
	tt.Frame()
	if busyClicks != 1 {
		t.Fatalf("expected 1 click when idle, got %d", busyClicks)
	}

	// Mark transition pending: spinner renders cleanly and clicks are ignored.
	app.plugins.pendingActions = map[string]int{
		pluginActionKey(pt.PluginID, pt.URI, "transition"): 1,
	}
	pt.Loading = true
	tt.Frame()
	tt.Click("测试按钮")
	tt.Click("变更状态")
	tt.Click("刷新")
	tt.Frame()
	if busyClicks != 1 {
		t.Fatalf("expected clicks to be ignored while busy, got %d", busyClicks)
	}

	// Unloading plugin clears pending action entries.
	app.clearPluginUIOnDisableOrUninstall(pt.PluginID, false)
	if app.isPluginActionPending(pt.PluginID, pt.URI, "transition") {
		t.Fatal("expected pendingActions to be cleared when plugin is disabled")
	}
}
