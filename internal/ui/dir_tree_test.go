package ui

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
)

func TestBuildCompactDirTreeCompactsMiddleDirsAndCountsTotals(t *testing.T) {
	t.Parallel()
	paths := []string{
		".agents/rules/a.md",
		".agents/rules/b.md",
		"app/dao/auto_rule.go",
		"app/service/user.go",
		"cmd/migrate/export.go",
		"AGENTS1.md",
	}
	tree := buildCompactDirTree(paths, func(s string) string { return s }, false)
	if tree.Total != len(paths) {
		t.Fatalf("root Total = %d, want %d", tree.Total, len(paths))
	}
	if len(tree.Items) != 1 || tree.Items[0] != "AGENTS1.md" {
		t.Fatalf("root Items = %v, want [AGENTS1.md]", tree.Items)
	}
	if len(tree.Dirs) != 3 {
		t.Fatalf("expected 3 top-level dirs (.agents/rules, app, cmd/migrate), got %d", len(tree.Dirs))
	}
	if tree.Dirs[0].Name != ".agents/rules" || tree.Dirs[0].Total != 2 {
		t.Fatalf("dir[0] = (%q, %d), want (.agents/rules, 2)", tree.Dirs[0].Name, tree.Dirs[0].Total)
	}
	if tree.Dirs[1].Name != "app" || len(tree.Dirs[1].Dirs) != 2 || tree.Dirs[1].Total != 2 {
		t.Fatalf("dir[1] = (%q, subdirs=%d, total=%d), want (app, 2, 2)", tree.Dirs[1].Name, len(tree.Dirs[1].Dirs), tree.Dirs[1].Total)
	}
	if tree.Dirs[2].Name != "cmd/migrate" || tree.Dirs[2].Total != 1 {
		t.Fatalf("dir[2] = (%q, %d), want (cmd/migrate, 1)", tree.Dirs[2].Name, tree.Dirs[2].Total)
	}
}

func TestUsagesPanelSplitSashAndDirectoryGrouping(t *testing.T) {
	t.Parallel()
	ws := writeWorkspace(t, map[string]string{
		"go.mod":                "module example.com/usagesdir\n\ngo 1.22\n",
		"app/dao/auto_rule.go":  "package dao\n\nfunc NewAutoRuleDaoImpl(database Database) {}\n",
		"app/dao/department.go": "package dao\n\nfunc NewDepartmentDaoImpl(database Database) {}\n",
		"cmd/serve/main.go":     "package main\n\nfunc run(database Database) {}\n",
		"README.md":             "Database docs\n",
	})
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.showSidebar = false
	app.showBottom = true
	app.bottomTab = bottomUsages
	app.usagesSymbol = "Database"
	app.usagesItems = []engine.UsageItem{
		{
			Kind: "call",
			Location: engine.LocationInfo{
				Path:    filepath.Join(ws, "app/dao/auto_rule.go"),
				RelPath: "app/dao/auto_rule.go",
				Line:    3,
				Col:     35,
				Preview: "func NewAutoRuleDaoImpl(database Database) {}",
			},
		},
		{
			Kind: "call",
			Location: engine.LocationInfo{
				Path:    filepath.Join(ws, "app/dao/department.go"),
				RelPath: "app/dao/department.go",
				Line:    3,
				Col:     37,
				Preview: "func NewDepartmentDaoImpl(database Database) {}",
			},
		},
		{
			Kind: "call",
			Location: engine.LocationInfo{
				Path:    filepath.Join(ws, "cmd/serve/main.go"),
				RelPath: "cmd/serve/main.go",
				Line:    3,
				Col:     21,
				Preview: "func run(database Database) {}",
			},
		},
	}
	app.usagesDataSeq++
	app.usagesSelIdx = 0

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// Default UsagesGroupByDir=true groups into compacted folders app/dao and cmd/serve.
	if !tt.HasText("app/dao") || !tt.HasText("cmd/serve") || !tt.HasText("auto_rule.go") {
		t.Fatalf("expected compacted dirs app/dao, cmd/serve and file auto_rule.go in Usages panel")
	}

	// Clicking folder app/dao collapses its children (department.go disappears from Usages list).
	if err := tt.Click("app/dao"); err != nil {
		t.Fatalf("click app/dao folder: %v", err)
	}
	tt.Frame()
	if !app.usagesCollapsed["dir:app/dao"] || tt.HasText("department.go") {
		t.Fatalf("expected app/dao collapsed and department.go hidden, collapsed=%v", app.usagesCollapsed)
	}
	// Clicking app/dao again re-expands it.
	if err := tt.Click("app/dao"); err != nil {
		t.Fatalf("re-click app/dao folder: %v", err)
	}
	tt.Frame()
	if app.usagesCollapsed["dir:app/dao"] || !tt.HasText("department.go") {
		t.Fatalf("expected app/dao re-expanded and department.go visible, collapsed=%v", app.usagesCollapsed)
	}

	// Clicking "按目录" chip toggles to flat list mode.
	if err := tt.Click("按目录"); err != nil {
		t.Fatalf("click 按目录 chip: %v", err)
	}
	tt.Frame()
	if app.cfg.UsagesGroupByDir {
		t.Fatalf("expected UsagesGroupByDir=false after clicking 按目录 chip")
	}
	if !tt.HasText("app/dao/auto_rule.go:3") {
		t.Fatalf("expected flat path app/dao/auto_rule.go:3 in flat mode")
	}

	// Dragging the left/right vertical sash resizes usagesListWidth smoothly.
	startW := app.usagesListWidth
	if startW <= 0 {
		t.Fatalf("expected initialized usagesListWidth > 0, got %v", startW)
	}
	// Find the left column's right edge where usages-split-sash sits.
	// Left sidebar (~250px) + usagesListWidth puts the sash right next to the list column.
	listRect, ok := tt.Find("Usages of Database (3)")
	if !ok {
		t.Fatalf("expected Usages header rect")
	}
	// Press on the sash between list and preview and drag +90px right.
	sashX := listRect.X + startW - 6
	sashY := listRect.Y + 80
	// Probe exact sash hit within ±24px (accounts for header left padding).
	dragged := false
	for dx := float32(-20); dx <= 24; dx += 4 {
		wBefore := app.usagesListWidth
		tt.Press(sashX+dx, sashY)
		tt.Move(sashX+dx+90, sashY)
		tt.Release(sashX+dx+90, sashY)
		tt.Frame()
		if app.usagesListWidth > wBefore+40 {
			dragged = true
			break
		}
	}
	if !dragged {
		t.Fatalf("expected dragging usages-split-sash to increase usagesListWidth beyond %v, got %v", startW, app.usagesListWidth)
	}
}

func TestGitSidebarDirectoryGroupingAndFolderStage(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	runGitForUI(t, ws, "init", "-b", "main")
	runGitForUI(t, ws, "config", "user.name", "Tester")
	runGitForUI(t, ws, "config", "user.email", "tester@example.com")
	// Commit baseline files in .agents/ and cmd/ so git status lists individual nested files
	// (matching real repos like harbor where directories contain tracked + untracked files).
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("go.mod", "module example.com/gitdir\n\ngo 1.22\n")
	mustWrite(".agents/rules/base.md", "base\n")
	mustWrite("cmd/migrate/base.go", "package main\n")
	runGitForUI(t, ws, "add", ".")
	runGitForUI(t, ws, "commit", "-m", "init")

	mustWrite(".agents/rules/api.md", "api rules\n")
	mustWrite(".agents/rules/dao.md", "dao rules\n")
	mustWrite("cmd/migrate/export.go", "package main\n")
	mustWrite("AGENTS1.md", "root notes\n")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.showSidebar = true
	app.sidebarTab = 2 // Git sidebar
	app.refreshGit()

	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	// Default GitGroupByDir=true renders compacted folders .agents/rules and cmd/migrate plus root AGENTS1.md.
	if !tt.HasText(".agents/rules") || !tt.HasText("cmd/migrate") || !tt.HasText("api.md") || !tt.HasText("AGENTS1.md") {
		t.Fatalf("expected compacted Git directory tree (.agents/rules, cmd/migrate, api.md, AGENTS1.md)")
	}

	// Clicking .agents/rules collapses api.md & dao.md; clicking again expands them.
	if err := tt.Click(".agents/rules"); err != nil {
		t.Fatalf("click .agents/rules folder: %v", err)
	}
	tt.Frame()
	if tt.HasText("api.md") {
		t.Fatalf("expected api.md hidden after collapsing .agents/rules")
	}
	if err := tt.Click(".agents/rules"); err != nil {
		t.Fatalf("re-click .agents/rules folder: %v", err)
	}
	tt.Frame()
	if !tt.HasText("api.md") {
		t.Fatalf("expected api.md visible after re-expanding .agents/rules")
	}

	// Clicking the folder's micro checkbox stages BOTH files inside .agents/rules in one shot!
	if err := tt.Click("暂存此目录全部文件"); err != nil {
		t.Fatalf("click directory stage checkbox: %v", err)
	}
	tt.Frame()
	if len(app.gitStatus.Staged) != 2 {
		t.Fatalf("expected 2 staged files from .agents/rules directory checkbox, got %d (%+v)", len(app.gitStatus.Staged), app.gitStatus.Staged)
	}

	// Toggling GitGroupByDir off switches back to flat file list without folder rows.
	app.cfg.GitGroupByDir = false
	tt.Frame()
	if tt.HasText("cmd/migrate") && !tt.HasText("export.go") {
		t.Fatalf("expected flat file list when GitGroupByDir=false")
	}
}
