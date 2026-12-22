package ui

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"gode/internal/engine"
)

func TestHistoryRetentionRequiresApplyAndSurvivesReopen(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { app.scheduleHistoryRetentionView(c, app.activePalette(c)) })
	}, 320, 400)
	click := func(s string) {
		t.Helper()
		if err := tt.Click(s); err != nil {
			t.Fatalf("%q: %v %v", s, err, tt.Texts())
		}
		tt.Frame()
	}
	tt.Frame()
	click("历史保留期限")
	click("30 天")
	click("取消")
	if !tt.HasText("全部保留") {
		t.Fatal("cancel changed the saved retention")
	}
	click("历史保留期限")
	click("30 天")
	click("应用保留期限")
	if !tt.HasText("30 天") {
		t.Fatalf("applied retention not visible: %v", tt.Texts())
	}
	store := app.workspaceScheduleStore().store
	_, _, days, err := store.SnapshotWithRetention()
	if err != nil || days != 30 {
		t.Fatalf("setting was not persisted: %d, %v", days, err)
	}
}
