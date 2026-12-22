package ui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
)

func TestGitIndexLockSidebarBannerAndToastUnlockRetry(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "main.go")
	runGit("commit", "-m", "init")
	runGit("branch", "develop")

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.showSidebar = true
	app.sidebarTab = 2 // Git sidebar

	lockPath, err := app.gitRepo.IndexLockPath(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	app.refreshGit()

	tt := ui.NewTester(app.view, 1280, 800)
	tt.Frame()

	// 1. Git sidebar banner detects stale .git/index.lock and offers "移除锁".
	if !tt.HasText("检测到锁文件 (.git/index.lock)") || !tt.HasText("移除锁") {
		t.Fatalf("expected stale lock banner in Git sidebar; texts=%v", tt.Texts())
	}

	// 2. Checkout fails with index.lock error and shows actionable "清理锁并重试" toast.
	app.runGitOp("切换分支 develop", func(ctx context.Context) error {
		return app.gitRepo.Checkout(ctx, "develop")
	})
	tt.Frame()
	if !tt.HasText("清理锁并重试") {
		t.Fatalf("expected '清理锁并重试' toast action button; texts=%v", tt.Texts())
	}

	// 3. Clicking "清理锁并重试" removes .git/index.lock, retries checkout, and switches to develop!
	if err := tt.Click("清理锁并重试"); err != nil {
		t.Fatalf("click '清理锁并重试': %v", err)
	}
	tt.Frame()
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("expected index.lock removed after unlock-and-retry")
	}
	if app.gitStatus.Branch != "develop" {
		t.Fatalf("expected active branch 'develop' after unlock-and-retry, got %q", app.gitStatus.Branch)
	}
	if tt.HasText("检测到锁文件 (.git/index.lock)") {
		t.Fatalf("lock banner should disappear once lock is cleared")
	}

	// 4. Recreate lock and clear it directly from the sidebar banner button "移除锁".
	if err := os.WriteFile(lockPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	app.refreshGit()
	tt.Frame()
	if !tt.HasText("移除锁") {
		t.Fatalf("expected sidebar lock banner after recreating lock")
	}
	if err := tt.Click("移除锁"); err != nil {
		t.Fatalf("click sidebar '移除锁': %v", err)
	}
	tt.Frame()
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("expected index.lock removed after clicking sidebar '移除锁'")
	}
	if tt.HasText("检测到锁文件 (.git/index.lock)") {
		t.Fatalf("lock banner should disappear after clicking '移除锁'")
	}
}
