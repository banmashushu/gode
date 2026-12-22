package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
)

func scheduleReviewApp(t *testing.T) *App {
	t.Helper()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	return app
}

func TestScheduledSidebarRendersOnlyCachedTasks(t *testing.T) {
	t.Parallel()
	app := scheduleReviewApp(t)
	path := filepath.Join(t.TempDir(), "schedule-files")
	service := app.workspaceScheduleStore()
	service.store = ai.NewScheduledStore(path, app.eng.RootDir())
	app.ai.show = true
	app.ai.popover = "schedules"
	tt := ui.NewTester(app.view, 1200, 700)
	tt.Frame()
	app.ai.popover = ""
	tt.Frame()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("render touched the schedules directory: %v", err)
	}

	// A real window must return to its event loop even when another process
	// holds the storage lock. Cancel before dispatch to this synthetic window.
	app.win = &mygo.Window{}
	wait := make(chan struct{})
	started := make(chan struct{})
	called := make(chan struct{})
	go func() {
		app.scheduleIO(service, func() { close(started); <-wait }, func() {})
		close(called)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start")
	}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("UI call waited for disk worker")
	}
	service.cancel()
	close(wait)
	app.win = nil
}

func TestScheduleEnableValidatesPersistedBackend(t *testing.T) {
	t.Parallel()
	app := scheduleReviewApp(t)
	store := app.workspaceScheduleStore().store
	task, err := store.SaveTask(ai.ScheduledTask{Name: "Paused", Prompt: "Check tests", BackendID: "missing", Mode: ai.ModeAgent, Approval: ai.ApprovalReview, Frequency: ai.ScheduleDaily, FirstAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	app.setAIScheduleEnabled(task.ID, true, func(e error) { err = e })
	if err == nil || !strings.Contains(err.Error(), "后端") {
		t.Fatalf("enabled an unavailable backend: %v", err)
	}
	tasks, _, err := store.Snapshot()
	if err != nil || tasks[0].Enabled {
		t.Fatalf("unexpected persisted state: %+v %v", tasks, err)
	}
}

func TestScheduledQuestionEscapePreservesForegroundAndPreviewNavigation(t *testing.T) {
	t.Parallel()
	app := scheduleReviewApp(t)
	app.ai.mgr = ai.NewManager(app.eng, ai.NewSessionStore(t.TempDir()), nil)
	root := t.TempDir()
	sess := ai.NewDraftSession(root, "test", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
	sess.Messages = []ai.Message{{ID: "u", Role: "user", Text: "Find main.go", Done: true}}
	app.ai.mgr.PutSession(sess)
	app.ai.show = true
	app.ai.popover = "schedules"
	app.ai.schedules = aiScheduleView{page: "history"}
	app.ai.lastScrollSess = "foreground-scroll"
	app.ai.questionCustomInput = "foreground answer"
	run := ai.ScheduledRun{ID: "r", SessionID: sess.ID, ExecutionRoot: root, TaskName: "Review", Status: ai.RunRunning}
	app.viewScheduleRun(run)
	app.files = []engine.FileEntry{{RelPath: "main.go", AbsPath: filepath.Join(app.eng.RootDir(), "main.go")}}
	if _, ok := app.resolveAICodeLink("main.go:1"); ok {
		t.Fatal("worktree markdown targeted original workspace")
	}
	app.openAIFileLink("main.go:1")
	if app.currentTab() != nil {
		t.Fatal("worktree tool opened a file in the original workspace")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := app.ai.mgr.Broker().RequestQuestion(ctx, ai.PendingQuestion{SessionID: sess.ID, Question: "Which file?"})
		finished <- err
	}()
	for app.ai.mgr.PendingQuestion(sess.ID) == nil && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 300, 700)
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("Escape did not skip the scheduled question")
	}
	if app.ai.schedules.page != "transcript" || app.ai.questionCustomInput != "foreground answer" || app.ai.lastScrollSess != "foreground-scroll" {
		t.Fatal("scheduled preview changed foreground conversation state")
	}
}

func TestScheduledApprovalToastOpensCorrectRun(t *testing.T) {
	t.Parallel()
	app := scheduleReviewApp(t)
	app.ai.mgr = ai.NewManager(app.eng, ai.NewSessionStore(t.TempDir()), nil)
	s := app.workspaceScheduleStore()
	sess := ai.NewDraftSession(app.eng.RootDir(), "backend", ai.BackendOpenAICompat, "", ai.ModeAgent, ai.ApprovalReview)
	sess.Messages = []ai.Message{{Role: "user", ID: "u", Text: "Review", Done: true}}
	app.ai.mgr.PutSession(sess)
	run := ai.ScheduledRun{ID: "1", SessionID: sess.ID, TaskName: "Daily checks", Status: ai.RunRunning}
	app.applyScheduleSnapshot(s, scheduleSnapshot{runs: []ai.ScheduledRun{run}})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() {
		_ = app.ai.mgr.Broker().Request(ctx, ai.PendingApproval{SessionID: sess.ID, Verb: "执行测试", ToolName: "go_test_run", Reason: "Requires your approval before executing the tests in the selected workspace."})
	}()
	for app.ai.mgr.PendingApproval(sess.ID) == nil && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	app.notifyScheduleApproval()
	app.notifyScheduleApproval()
	count := 0
	for _, toast := range app.pendingToasts {
		if toast.Action == "查看请求" {
			count++
			toast.OnAction()
		}
	}
	if count != 1 || !app.ai.show || app.ai.schedules.transcriptID != sess.ID || app.ai.schedules.page != "transcript" {
		t.Fatalf("approval notifications or destination wrong: %d, %s", count, app.ai.schedules.page)
	}
	tt := ui.NewTester(func(c *ui.Context) { app.aiSidebarView(c, app.activePalette(c)) }, 300, 760)
	tt.Frame()
	if !tt.HasText("Requires your approval") {
		t.Fatal("approval reason missing at narrow width")
	}
	app.ai.mgr.ResolveApproval(sess.ID, ai.DecisionDeny)
}

func TestCancelledScheduleSourceScanPreservesRunningState(t *testing.T) {
	t.Parallel()
	app := scheduleReviewApp(t)
	s := app.workspaceScheduleStore()
	item := ai.ExternalSchedule{Task: ai.ScheduledTask{Name: "history", Source: "codex", ExternalID: "t"}, Runs: []ai.ScheduledRun{{ExternalID: "r", Status: ai.RunRunning}}}
	if err := s.store.UpsertExternal(item.Task, item.Runs); err != nil {
		t.Fatal(err)
	}
	s.cancel()
	if _, err := s.syncSources(true); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	_, runs, err := s.store.Snapshot()
	if err != nil || len(runs) != 1 || runs[0].Status != ai.RunRunning {
		t.Fatalf("changed history after cancellation: %+v %v", runs, err)
	}
}

func TestAcceptedScheduleSaveDrainsOnOriginalWorkspace(t *testing.T) {
	t.Parallel()
	app := scheduleReviewApp(t)
	old := app.workspaceScheduleStore()
	app.win = &mygo.Window{}
	started, release := make(chan struct{}), make(chan struct{})
	after := make(chan struct{}, 1)
	app.changeSchedule(func(store *ai.ScheduledStore) error {
		close(started)
		<-release
		_, err := store.SaveTask(ai.ScheduledTask{Name: "Keep in original", Prompt: "Summarize", BackendID: "test", Mode: ai.ModeAgent, Approval: ai.ApprovalReview, Frequency: ai.ScheduleDaily, FirstAt: time.Now().Add(time.Hour)})
		return err
	}, func(error) { after <- struct{}{} })
	<-started
	app.detachWorkspaceSchedules()
	replacement := app.workspaceScheduleStore()
	replacement.store = ai.NewScheduledStore(t.TempDir(), t.TempDir())
	drained := make(chan struct{})
	go func() { old.close(); close(drained) }()
	select {
	case <-drained:
		t.Fatal("closed while a confirmed save was pending")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case <-drained:
	case <-time.After(3 * time.Second):
		t.Fatal("accepted save failed to drain")
	}
	old.drainUIIO()
	if old.startUIIO() {
		t.Fatal("closing workspace admitted new I/O")
	}
	if tasks, _, err := old.store.Snapshot(); err != nil || len(tasks) != 1 || tasks[0].Name != "Keep in original" {
		t.Fatalf("save missing from original workspace: %+v %v", tasks, err)
	}
	if tasks, _, err := replacement.store.Snapshot(); err != nil || len(tasks) != 0 {
		t.Fatalf("old save reached replacement workspace: %+v %v", tasks, err)
	}
	select {
	case <-after:
		t.Fatal("applied stale result after closing original workspace")
	default:
	}
	app.win = nil
}

func TestIdleSchedulePollPublishesOnlyChangedSnapshots(t *testing.T) {
	t.Parallel()
	app := scheduleReviewApp(t)
	s := app.workspaceScheduleStore()
	var last schedulePoll
	published := 0
	observe := func(_ []ai.ExternalSchedule, snapshot scheduleSnapshot, _ error) {
		published++
		app.applyScheduleSnapshot(s, snapshot)
	}
	s.pollSources(false, &last, observe)
	s.pollSources(false, &last, observe)
	if published != 1 {
		t.Fatalf("idle polling posted %d updates", published)
	}
	store := s.store
	task, err := store.SaveTask(ai.ScheduledTask{Name: "Other window", Prompt: "Check", BackendID: "test", Mode: ai.ModeAgent, Approval: ai.ApprovalReview, Frequency: ai.ScheduleDaily, FirstAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	s.pollSources(false, &last, observe)
	old := last.snapshot
	s.pollSources(false, &last, observe)
	if published != 2 || len(app.ai.schedules.tasks) != 1 {
		t.Fatal("missed cross-window update or repeated an unchanged update")
	}
	if err := store.DeleteTask(task.ID); err != nil {
		t.Fatal(err)
	}
	s.pollSources(false, &last, observe)
	app.applyScheduleSnapshot(s, old)
	if published != 3 || len(app.ai.schedules.tasks) != 0 {
		t.Fatal("out-of-order snapshot resurrected a deleted task")
	}
}
