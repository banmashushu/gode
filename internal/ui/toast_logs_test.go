package ui

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
)

func newToastTestApp(t *testing.T) *App {
	t.Helper()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	return app
}

func TestErrorAndWarningToastClickOpensErrorLogs(t *testing.T) {
	t.Parallel()
	app := newToastTestApp(t)
	app.showGitLog = true
	app.showBottom = false
	app.logsFilter = "all"

	const title = "gode.atlassian"
	const detail = `状态变更失败: Atlassian API POST /rest/api/3/issue/YAAS-21699/transitions 返回 400: {"errorMessages":["字段解决方案是必填字段。","字段任务分类是必填字段。"],"errors":{}}`
	app.notifyToast(title, detail, "error")

	if len(app.pendingToasts) != 1 {
		t.Fatalf("expected 1 pending toast, got %d", len(app.pendingToasts))
	}
	toast := app.pendingToasts[0]
	if toast.Action != "" {
		t.Fatalf("error toast should not show a redundant action button, got %q", toast.Action)
	}
	if toast.OnAction == nil {
		t.Fatal("error toast must attach OnAction to open logs panel")
	}

	tt := ui.NewTester(app.view, 1200, 760)
	tt.Frame()

	if !tt.HasText(title) {
		t.Fatalf("expected toast title %q to be visible; texts=%v", title, tt.Texts())
	}
	if tt.HasText("查看日志") || tt.HasText("View Log") {
		t.Fatal("error toast should not render a redundant View Log text button")
	}

	// Verify the toast body and close button have valid, non-overlapping bounds inside <= 380px.
	titleBox, ok := tt.Find(title)
	if !ok || titleBox.W <= 0 || titleBox.H <= 0 {
		t.Fatalf("expected valid toast title bounds, got ok=%v box=%+v", ok, titleBox)
	}
	closeBox, ok := tt.Find("关闭通知")
	if !ok || closeBox.W <= 0 || closeBox.H <= 0 {
		t.Fatalf("expected valid toast close button bounds, got ok=%v box=%+v", ok, closeBox)
	}
	if titleBox.X+titleBox.W > closeBox.X+1 {
		t.Fatalf("toast title %+v overlaps close button %+v", titleBox, closeBox)
	}
	if closeBox.X+closeBox.W-titleBox.X > 380 {
		t.Fatalf("toast exceeds 380px max width: title=%+v close=%+v", titleBox, closeBox)
	}

	// Clicking the toast body opens Bottom Logs -> Errors, switches away from Git Log,
	// marks logs as read, and dismisses the toast.
	if err := tt.Click(title); err != nil {
		t.Fatalf("clicking error toast body failed: %v", err)
	}
	tt.Frame()

	if !app.showBottom || app.bottomTab != bottomLogs {
		t.Fatalf("expected bottom logs panel open, got showBottom=%v bottomTab=%d", app.showBottom, app.bottomTab)
	}
	if app.logsFilter != "errors" {
		t.Fatalf("expected logsFilter=errors, got %q", app.logsFilter)
	}
	if app.showGitLog {
		t.Fatal("expected showGitLog closed in bottom-dock mode when opening logs panel")
	}
	if total, unread := app.eng.ErrorLogCount(); total != 1 || unread != 0 {
		t.Fatalf("expected ErrorLogCount=(1, 0) after opening logs, got (%d, %d)", total, unread)
	}
	if !tt.HasText(detail) {
		t.Fatalf("expected full error detail visible inside logs panel; texts=%v", tt.Texts())
	}
}

func TestToastCloseButtonDoesNotOpenLogs(t *testing.T) {
	t.Parallel()
	app := newToastTestApp(t)
	app.showBottom = false

	app.notifyToast("语音输入失败", "系统听写服务未启用 (201)。", "warning")
	tt := ui.NewTester(app.view, 1200, 760)
	tt.Frame()

	if err := tt.Click("关闭通知"); err != nil {
		t.Fatalf("clicking toast close button failed: %v", err)
	}
	tt.Frame()

	if app.showBottom {
		t.Fatal("clicking toast close button must not open bottom logs panel")
	}
	if tt.HasText("语音输入失败") {
		t.Fatal("expected toast to be dismissed after clicking close button")
	}
}

func TestInfoAndSuccessToastsDoNotAttachLogAction(t *testing.T) {
	t.Parallel()
	app := newToastTestApp(t)
	app.notifyToast("已保存", "config.json", "success")
	app.notifyToast("已切换模式", "Plan", "info")

	if len(app.pendingToasts) != 2 {
		t.Fatalf("expected 2 toasts, got %d", len(app.pendingToasts))
	}
	for _, toast := range app.pendingToasts {
		if toast.OnAction != nil {
			t.Fatalf("expected %s toast to have nil OnAction", toast.Type)
		}
	}
}

func TestExplicitActionToastRetainsActionButton(t *testing.T) {
	t.Parallel()
	app := newToastTestApp(t)
	called := false
	app.pendingToasts = append(app.pendingToasts, ui.Toast{
		Title:       "已移动文件",
		Description: "foo.go -> bar.go",
		Type:        "success",
		Action:      "撤销",
		OnAction: func() {
			called = true
		},
	})

	tt := ui.NewTester(app.view, 1200, 760)
	tt.Frame()

	if !tt.HasText("撤销") {
		t.Fatal("expected explicit Action button text to render")
	}
	if err := tt.Click("撤销"); err != nil {
		t.Fatalf("clicking explicit Action button failed: %v", err)
	}
	if !called {
		t.Fatal("expected explicit OnAction callback to fire")
	}
	if app.showBottom {
		t.Fatal("explicit Action toast must not open logs panel")
	}
}
