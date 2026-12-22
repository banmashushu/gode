package ui

import (
	"context"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/git"
)

func TestPostUIDropsCallbacksAfterWindowCloseAndIsHeadlessStaysFalse(t *testing.T) {
	t.Parallel()
	app := &App{}

	if !app.isHeadless() {
		t.Fatalf("expected fresh App with no window or hook to report isHeadless()=true")
	}

	var (
		mu     sync.Mutex
		queued []func()
	)
	app.testPostUIHook = func(fn func()) {
		mu.Lock()
		queued = append(queued, fn)
		mu.Unlock()
	}

	if !app.isHeadless() {
		t.Fatalf("expected App with only testPostUIHook (no live window) to stay isHeadless()=true so unrelated headless tests stay synchronous")
	}

	var beforeRan, afterRan atomic.Bool
	app.postUI(func() {
		beforeRan.Store(true)
	})

	// Simulate attaching a live native window, then closing it.
	win := &mygo.Window{}
	app.setWindow(win)
	if app.windowSnapshot() != win {
		t.Fatalf("expected windowSnapshot() to return live window after setWindow")
	}
	if app.isHeadless() {
		t.Fatalf("expected isHeadless()=false while live window is attached")
	}

	app.markWindowClosed()

	if app.windowSnapshot() != nil {
		t.Fatalf("expected windowSnapshot()=nil after markWindowClosed")
	}
	if app.isHeadless() {
		t.Fatalf("expected isHeadless() to stay false after live window closes")
	}

	// Clear the test hook to verify isHeadless() STILL stays false once a real window was attached.
	app.winMu.Lock()
	app.testPostUIHook = nil
	app.winMu.Unlock()
	if app.isHeadless() {
		t.Fatalf("expected isHeadless() to stay false even with nil hook after setWindow+markWindowClosed")
	}

	// Re-install hook to verify callbacks queued AFTER close are never even enqueued.
	var lateEnqueued atomic.Bool
	app.winMu.Lock()
	app.testPostUIHook = func(fn func()) {
		lateEnqueued.Store(true)
		fn()
	}
	app.winMu.Unlock()

	app.postUI(func() {
		afterRan.Store(true)
	})
	if lateEnqueued.Load() || afterRan.Load() {
		t.Fatalf("expected postUI after markWindowClosed to drop callback immediately")
	}

	// Drain callbacks that were already queued BEFORE markWindowClosed; they must be skipped too.
	mu.Lock()
	toDrain := append([]func(){}, queued...)
	mu.Unlock()
	if len(toDrain) != 1 {
		t.Fatalf("expected 1 queued callback before close, got %d", len(toDrain))
	}
	for _, fn := range toDrain {
		fn()
	}
	if beforeRan.Load() {
		t.Fatalf("expected callback queued before markWindowClosed to be dropped when drained after close")
	}
}

func TestRequestFilesRefreshNilEngineDoesNotPanic(t *testing.T) {
	t.Parallel()
	app := &App{}
	// Headless with nil engine must not panic.
	app.requestFilesRefresh()

	// Live window with nil engine must not panic.
	app.setWindow(&mygo.Window{})
	app.requestFilesRefresh()

	// Closed window with nil engine must not panic.
	app.markWindowClosed()
	app.requestFilesRefresh()
}

func TestActiveEngineAndSetEngineConcurrentSafe(t *testing.T) {
	t.Parallel()
	engA, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatalf("engine.New A: %v", err)
	}
	defer engA.Close()

	engB, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatalf("engine.New B: %v", err)
	}
	defer engB.Close()

	app := NewApp(engA, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	var wg sync.WaitGroup
	wg.Add(4)

	// Writer goroutine simulating workspace switches.
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			switch i % 3 {
			case 0:
				app.setEngine(engA)
			case 1:
				app.setEngine(engB)
			default:
				app.setEngine(nil)
			}
		}
		app.setEngine(engA)
	}()

	// Concurrent readers calling activeEngine().
	for r := 0; r < 2; r++ {
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if e := app.activeEngine(); e != nil {
					_ = e.RootDir()
				}
			}
		}()
	}

	// Concurrent cross-window gopls memory sampler reading via activeEngine().
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			_ = computeWindowsGoplsMemory([]*App{app})
		}
	}()

	wg.Wait()
}

func TestResolveRepoRefForGitRepoUsesLockedPRHostConfigs(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	repoDir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGit("init")
	runGit("remote", "add", "origin", "https://git.corp.example/platform/core.git")

	repo := git.NewRepo(repoDir)
	app := &App{}
	app.cfg.GitPRHosts = []config.PRHostConfig{
		{
			ID:          "corp",
			Provider:    "github",
			Host:        "git.corp.example",
			OwnerFilter: "platform",
		},
	}
	app.syncPRAuthConfigs()

	ref, err := app.resolveRepoRefForGitRepo(context.Background(), repo)
	if err != nil {
		t.Fatalf("resolveRepoRefForGitRepo: %v", err)
	}
	if ref.Provider != "github" || ref.Host != "git.corp.example" || ref.Owner != "platform" || ref.Repo != "core" {
		t.Fatalf("unexpected resolved RepoRef: %+v", ref)
	}

	// Hammer resolveRepoRefForGitRepo from background goroutines while the UI thread
	// mutates app.cfg.GitPRHosts and syncs via syncPRAuthConfigs(). Under -race, any
	// unlocked read of app.cfg inside resolveRepoRefForGitRepo will fail immediately.
	var wg sync.WaitGroup
	ctx := context.Background()
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				got, err := app.resolveRepoRefForGitRepo(ctx, repo)
				if err != nil {
					t.Errorf("concurrent resolveRepoRefForGitRepo failed: %v", err)
					return
				}
				if got.Host != "git.corp.example" || got.Repo != "core" {
					t.Errorf("unexpected concurrent RepoRef: %+v", got)
					return
				}
			}
		}()
	}

	for i := 0; i < 50; i++ {
		if i%2 == 0 {
			app.cfg.GitPRHosts = []config.PRHostConfig{
				{ID: "corp", Provider: "github", Host: "git.corp.example", OwnerFilter: "platform"},
			}
		} else {
			app.cfg.GitPRHosts = nil
		}
		app.syncPRAuthConfigs()
	}

	wg.Wait()
}

func TestPersistSettingsIncrementsEditorBindingsGen(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	before := app.editorBindingsGen
	app.persistSettings()
	if app.editorBindingsGen != before+1 {
		t.Fatalf("expected editorBindingsGen to increment from %d to %d, got %d", before, before+1, app.editorBindingsGen)
	}
}

func TestAISlashAndFastModeSafeDuringConcurrentSessionMutation(t *testing.T) {
	t.Parallel()
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)

	sess := app.ensureActiveAISession()
	if sess == nil {
		t.Fatal("expected active AI session")
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			select {
			case <-done:
				return
			default:
			}
			app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
				if i%2 == 0 {
					s.Mode = ai.ModePlan
					s.ServiceTier = "fast"
					s.Model = "claude-sonnet-4-6"
				} else {
					s.Mode = ai.ModeAgent
					s.ServiceTier = ""
					s.Model = "gpt-5.4"
				}
			})
		}
	}()

	for i := 0; i < 100; i++ {
		_ = app.tryHandleSlashSubmit(sess, "nonexistent-slash-cmd", "")
		if snap, _, _, ok := app.ai.mgr.SnapshotSession(sess.ID); ok {
			app.setAIFastMode(snap, i%2 == 0)
		}
	}

	close(done)
	wg.Wait()
}
