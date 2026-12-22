package ui

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/engine"
)

func TestBranchFavoritesInBranchPickerAndGitLogTree(t *testing.T) {
	t.Parallel()
	_, ws, _ := setupBareAndLocalClones(t)
	runGitForUI(t, ws, "branch", "feat/team/oauth")
	runGitForUI(t, ws, "branch", "zeta-branch")
	runGitForUI(t, ws, "push", "-u", "origin", "feat/team/oauth")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	cfgPath := filepath.Join(t.TempDir(), "settings.json")
	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	app.refreshGit()

	tt := ui.NewTester(app.view, 1380, 860)

	// 1. Open Branch Picker and click the left-edge star button of "zeta-branch".
	app.openBranchPickerModal()
	tt.Frame()

	if err := tt.Click("收藏分支 (Add to Favorites): zeta-branch"); err != nil {
		t.Fatalf("Click star button for zeta-branch in Branch Picker: %v", err)
	}
	tt.Frame()

	if !app.isFavoriteBranch("zeta-branch", false) {
		t.Fatalf("expected zeta-branch to be favorited after clicking left-edge star button")
	}
	if app.branchPickerSelected != "" {
		t.Fatalf("clicking star button must NOT open Action Pane, got selected=%q", app.branchPickerSelected)
	}
	if !tt.HasText("收藏分支") {
		t.Fatalf("expected IDEA Favorites group ('收藏分支') rendered in Branch Picker")
	}

	// 2. Clicking the branch text opens the Action Pane with "取消收藏 (Remove from Favorites)".
	if err := tt.Click("zeta-branch"); err != nil {
		t.Fatalf("Click zeta-branch: %v", err)
	}
	tt.Frame()
	if app.branchPickerSelected != "zeta-branch" {
		t.Fatalf("expected zeta-branch selected in Action Pane, got %q", app.branchPickerSelected)
	}
	if !tt.HasText("取消收藏 (Remove from Favorites)") {
		t.Fatalf("expected '取消收藏 (Remove from Favorites)' in Branch Picker Action Pane")
	}

	// 3. Favorite a nested local branch & a remote branch and verify persistence on disk.
	app.toggleFavoriteBranch("feat/team/oauth", false)
	app.toggleFavoriteBranch("origin/feat/team/oauth", true)
	tt.Frame()

	if !tt.HasText("feat/team/oauth") {
		t.Fatalf("expected nested local branch full name 'feat/team/oauth' in Favorites group")
	}
	if !tt.HasText("origin/feat/team/oauth") {
		t.Fatalf("expected remote branch full name 'origin/feat/team/oauth' in Favorites group")
	}

	reloaded := config.Load(cfgPath)
	repoKey := app.favoriteBranchRepoKey()
	if !reloaded.IsFavoriteBranch(repoKey, "zeta-branch", false) ||
		!reloaded.IsFavoriteBranch(repoKey, "feat/team/oauth", false) ||
		!reloaded.IsFavoriteBranch(repoKey, "origin/feat/team/oauth", true) {
		t.Fatalf("expected favorites persisted to settings.json, got %+v", reloaded.GitFavoriteBranches)
	}

	// 4. Open Git Log panel -> verify Favorites section & star toggle isolation (does not change gitBranchFilter).
	app.branchPickerOpen = false
	app.gitLogHeight = 520
	app.openGitLogPanel()
	app.gitBranchFilter = "ALL"
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()

	if !tt.HasText("收藏") {
		t.Fatalf("expected Favorites group ('收藏') in Git Log Branch Tree")
	}
	if err := tt.Click("取消收藏 (Remove from Favorites): zeta-branch"); err != nil {
		t.Fatalf("Click star button for zeta-branch in Git Log Branch Tree: %v", err)
	}
	tt.Frame()

	if app.isFavoriteBranch("zeta-branch", false) {
		t.Fatalf("expected zeta-branch to be unstarred after clicking Git Log star button")
	}
	if app.gitBranchFilter != "ALL" {
		t.Fatalf("clicking star in Git Log tree must NOT change branch filter, got %q", app.gitBranchFilter)
	}

	// 5. Right-clicking the branch row in Git Log Branch Tree exposes "收藏分支 (Add to Favorites)".
	if err := tt.RightClick("收藏分支 (Add to Favorites): zeta-branch"); err != nil {
		t.Fatalf("RightClick zeta-branch row in Git Log Branch Tree: %v", err)
	}
	if err := tt.ChooseMenuItem("收藏分支 (Add to Favorites)"); err != nil {
		t.Fatalf("ChooseMenuItem Add to Favorites: %v (menu=%v)", err, tt.Menu())
	}
	tt.Frame()
	if !app.isFavoriteBranch("zeta-branch", false) {
		t.Fatalf("expected zeta-branch starred via right-click context menu")
	}

	// 6. Deleting a favorited local branch automatically removes its stale favorite entry.
	app.deleteLocalBranch("feat/team/oauth", true)
	if app.isFavoriteBranch("feat/team/oauth", false) {
		t.Fatalf("expected deleted local branch to be removed from favorites")
	}
}
