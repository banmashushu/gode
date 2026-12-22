package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/engine"
)

func appendTestGitConfig(dir, snippet string) error {
	cfgPath := filepath.Join(dir, ".git", "config")
	f, err := os.OpenFile(cfgPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, wErr := f.WriteString(snippet)
	cErr := f.Close()
	if wErr != nil {
		return wErr
	}
	return cErr
}

func initTestGitRepo(t testing.TB, dir string) bool {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		return false
	}
	run := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		return cmd.Run()
	}
	if err := run("init"); err != nil {
		return false
	}
	if err := appendTestGitConfig(dir, "\n[user]\n\tname = Test\n\temail = test@example.com\n"); err != nil {
		return false
	}
	if err := run("add", "."); err != nil {
		return false
	}
	if err := run("commit", "-m", "init"); err != nil {
		return false
	}
	return true
}

func TestMultiRootWorkspaceAttachSplitGitAndDetach(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	base := t.TempDir()
	projA := filepath.Join(base, "proj-a")
	projB := filepath.Join(base, "proj-b")

	writeFile := func(abs, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", abs, err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", abs, err)
		}
	}

	writeFile(filepath.Join(projA, "main.go"), "package main\nfunc main() { println(\"A\") }\n")
	writeFile(filepath.Join(projA, "pkg", "a.go"), "package pkg\nfunc A() {}\n")

	writeFile(filepath.Join(projB, "main.go"), "package main\nfunc main() { println(\"B\") }\n")
	writeFile(filepath.Join(projB, "sub", "b.go"), "package sub\nfunc B() {}\n")
	writeFile(filepath.Join(projB, "sub", "temp.go"), "package sub\nfunc Temp() {}\n")

	hasGit := initTestGitRepo(t, projA) && initTestGitRepo(t, projB)
	if hasGit {
		// Create distinct dirty files in both repos to test merged tree badges & auto-follow.
		writeFile(filepath.Join(projA, "pkg", "a.go"), "package pkg\nfunc A() { println(1) }\n")
		writeFile(filepath.Join(projB, "main.go"), "package main\nfunc main() { println(\"B-dirty\") }\n")
	}

	eng, err := engine.New(projA, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := config.Default()
	cfg.DisabledModules = map[string]bool{"lsp": true, "mcp": true}
	_ = config.Save(cfgPath, cfg)
	app := newApp(eng, "", cfgPath, false)
	app.showSidebar = true
	app.sidebarTab = 0

	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()

	// Attach proj-b into the same window.
	app.addFolderToWorkspace(projB)
	tt.Frame()

	if !app.eng.IsMultiRoot() {
		t.Fatalf("expected multi-root mode after addFolderToWorkspace")
	}
	if !tt.HasText("proj-a") || !tt.HasText("proj-b") || !tt.HasText("2 个项目") || !tt.HasText("工作区") {
		t.Fatalf("expected workspace count and both projects; texts=%q", tt.Texts())
	}

	// Open main.go from proj-a in primary pane and main.go from proj-b in right split pane.
	mainA := filepath.Clean(filepath.Join(projA, "main.go"))
	mainB := filepath.Clean(filepath.Join(projB, "main.go"))
	subB := filepath.Clean(filepath.Join(projB, "sub", "b.go"))
	app.openFileTab(mainA)
	app.openInSplit(mainB)
	tt.Frame()

	if app.activeAbs != mainA || app.splitAbs != mainB || !app.splitOpen {
		t.Fatalf("expected side-by-side split across proj-a and proj-b, got active=%q split=%q splitOpen=%v", app.activeAbs, app.splitAbs, app.splitOpen)
	}
	if got := app.activeProjectRoot(); filepath.Clean(got) != filepath.Clean(projA) {
		t.Fatalf("activeProjectRoot() = %q, want %q", got, projA)
	}

	// Open sub/b.go in primary pane -> activeProjectRoot & currentPkgPattern & activeGitRoot follow proj-b.
	app.openFileTab(subB)
	tt.Frame()
	if got := app.activeProjectRoot(); filepath.Clean(got) != filepath.Clean(projB) {
		t.Fatalf("activeProjectRoot() after opening proj-b/sub/b.go = %q, want %q", got, projB)
	}
	if got := app.currentPkgPattern(); got != "./sub" {
		t.Fatalf("currentPkgPattern() for proj-b/sub/b.go = %q, want %q", got, "./sub")
	}

	if hasGit {
		app.refreshGit()
		merged := app.mergedTreeGitStatus()
		var unstagedRels []string
		for _, f := range merged.Unstaged {
			unstagedRels = append(unstagedRels, f.RelPath)
		}
		hasA, hasB := false, false
		for _, r := range unstagedRels {
			if r == "proj-a/pkg/a.go" {
				hasA = true
			}
			if r == "proj-b/main.go" {
				hasB = true
			}
		}
		if !hasA || !hasB {
			t.Fatalf("expected mergedTreeGitStatus to include both repos' dirty files, got unstaged=%v", unstagedRels)
		}
		if filepath.Clean(app.activeGitRootDir()) != filepath.Clean(projB) {
			t.Fatalf("expected activeGitRoot to auto-follow proj-b, got %q", app.activeGitRootDir())
		}
		// Render Git sidebar in multi-root mode -> active repo is shown and the
		// status bar Git repository picker lists both proj-a and proj-b.
		app.sidebarTab = 2
		tt.Frame()
		if !tt.HasText("proj-b") {
			t.Fatalf("expected active Git repository proj-b in sidebar/status bar, texts=%q", tt.Texts())
		}
		chatClick(t, tt, "Git 操作仓库 proj-b")
		if !tt.HasText("proj-a") || !tt.HasText("proj-b") {
			t.Fatalf("expected Git repository picker to list proj-a and proj-b, texts=%q", tt.Texts())
		}
		app.gitRepoPickerOpen = false
		app.sidebarTab = 0
		tt.Frame()
	}

	// Root protection: requesting delete on a workspace root must NOT open delete confirmation.
	app.requestDeleteTreePaths([]string{"proj-b"})
	if app.treeDeleteConfirm {
		t.Fatalf("requestDeleteTreePaths must refuse to delete a workspace root directory")
	}

	// File deletion inside attached secondary project works cleanly.
	tempBAbs := filepath.Clean(filepath.Join(projB, "sub", "temp.go"))
	app.deleteTreePath("proj-b/sub/temp.go")
	if _, err := os.Stat(tempBAbs); !os.IsNotExist(err) {
		t.Fatalf("expected proj-b/sub/temp.go deleted from disk, err=%v", err)
	}

	// Project Picker modal shows attached roots & Add Folder action.
	app.openProjectPicker()
	tt.Frame()
	if !tt.HasText("切换到项目 proj-a") || !tt.HasText("切换到项目 proj-b") || !tt.HasText("+ 添加目录") || !tt.HasText("主目录") {
		t.Fatalf("expected multi-root sections in Project Picker modal, texts=%q", tt.Texts())
	}
	app.projectPickerOpen = false
	tt.Frame()

	// Detach proj-b -> closes proj-b tabs (primary + split), keeps proj-b on disk, restores single-root RelPath on proj-a.
	app.removeFolderFromWorkspace(projB)
	tt.Frame()
	if app.eng.IsMultiRoot() {
		t.Fatalf("expected single-root mode after detaching proj-b")
	}
	if _, stillOpen := app.tabs[mainB]; stillOpen {
		t.Fatalf("expected proj-b/main.go tab closed after detaching proj-b")
	}
	if _, stillOpen := app.tabs[subB]; stillOpen {
		t.Fatalf("expected proj-b/sub/b.go tab closed after detaching proj-b")
	}
	if app.splitAbs == mainB {
		t.Fatalf("expected split pane tab in proj-b cleared after detach")
	}
	if _, err := os.Stat(mainB); err != nil {
		t.Fatalf("detaching proj-b must leave proj-b/main.go intact on disk: %v", err)
	}
	if tabA := app.tabs[mainA]; tabA == nil || tabA.doc.RelPath != "main.go" {
		t.Fatalf("expected proj-a/main.go still open with single-root RelPath 'main.go', got %+v", tabA)
	}
}

func TestMultiRootSessionPersistence(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpHome, ".config"))

	base := t.TempDir()
	projA := filepath.Join(base, "ws-a")
	projB := filepath.Join(base, "ws-b")
	_ = os.MkdirAll(projA, 0o755)
	_ = os.MkdirAll(projB, 0o755)
	_ = os.WriteFile(filepath.Join(projA, "a.go"), []byte("package main\n"), 0o644)
	_ = os.WriteFile(filepath.Join(projB, "b.go"), []byte("package main\n"), 0o644)

	eng1, err := engine.New(projA, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	cfgPath := config.DefaultPath()
	cfg := config.Default()
	cfg.DisabledModules = map[string]bool{"lsp": true, "mcp": true}
	_ = config.Save(cfgPath, cfg)
	app1 := newApp(eng1, "", cfgPath, false)
	app1.addFolderToWorkspace(projB)
	app1.openFileTab(filepath.Join(projA, "a.go"))
	app1.openFileTab(filepath.Join(projB, "b.go"))
	app1.saveSession()
	_ = eng1.Close()

	// Reload in a brand-new Engine + App on projA -> extra root projB & both tabs restore!
	eng2, err := engine.New(projA, "headless")
	if err != nil {
		t.Fatalf("engine.New(2): %v", err)
	}
	defer eng2.Close()
	app2 := newApp(eng2, "", cfgPath, false)

	if !app2.eng.IsMultiRoot() {
		t.Fatalf("expected ExtraRoots restored from WorkspaceSession")
	}
	roots := app2.eng.WorkspaceRoots()
	if len(roots) != 2 || filepath.Clean(roots[1].Dir) != filepath.Clean(projB) {
		t.Fatalf("restored WorkspaceRoots = %+v, want [%s, %s]", roots, projA, projB)
	}
	if _, ok := app2.tabs[filepath.Clean(filepath.Join(projB, "b.go"))]; !ok {
		t.Fatalf("expected tab from attached root projB restored, open tabs=%v", app2.openOrder)
	}
}
