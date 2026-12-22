package ui

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/gotools"
	"gode/internal/keymap"
)

func TestPowerFeaturesEndToEnd(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mustWrite := func(rel string, data []byte) {
		t.Helper()
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("go.mod", []byte("module example.com/pwr\n\ngo 1.24\n"))
	mustWrite("cmd/app/main.go", []byte("package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hello\")\n}\n"))
	mustWrite("a.go", []byte("package pwr\n\nfunc A() int {\n\treturn 1\n}\n"))
	mustWrite("b.go", []byte("package pwr\n\nfunc B() int {\n\treturn 2\n}\n"))
	mustWrite("README.md", []byte("# Gode Docs\n\n- Bullet item\n\n```go\nfmt.Println(\"hi\")\n```\n"))
	mustWrite("logo.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64"><circle cx="32" cy="32" r="24" fill="#78AEF2"/></svg>`))

	// Tiny valid PNG image for GPU media preview test
	img := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	img.SetNRGBA(4, 4, color.NRGBA{R: 120, G: 174, B: 242, A: 255})
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, img)
	mustWrite("sample.png", pngBuf.Bytes())

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	tt := ui.NewTester(app.view, 1360, 840)
	tt.Frame()

	aAbs := filepath.Clean(filepath.Join(ws, "a.go"))
	bAbs := filepath.Clean(filepath.Join(ws, "b.go"))
	mdAbs := filepath.Clean(filepath.Join(ws, "README.md"))
	pngAbs := filepath.Clean(filepath.Join(ws, "sample.png"))
	svgAbs := filepath.Clean(filepath.Join(ws, "logo.svg"))

	// 1. Workspace review includes unassigned files and per-file actions.
	app.openFileTab(aAbs)
	app.openFileTab(bAbs)
	app.tabs[aAbs].doc.Buffer.EditRemote(editor.Edit{Start: 0, End: 0, Text: "// AI edited A\n"})
	eng.MarkAgentEdited(aAbs)
	eng.MarkAgentEdited(bAbs)
	tt.Frame()

	if spans := eng.AgentEditedLineRanges(aAbs); len(spans) == 0 {
		t.Fatalf("expected non-empty AI edited line spans for a.go")
	}
	if !tt.HasText("工作区审阅 (2)") {
		t.Fatalf("expected topbar 工作区审阅 (2) queue pill")
	}
	if err := tt.Click("工作区审阅 (2)"); err != nil {
		t.Fatalf("Click AI queue pill: %v", err)
	}
	tt.Frame()
	if !app.aiReviewOpen || !tt.HasText("未关联对话") {
		t.Fatal("missing unassigned edits in workspace review")
	}
	for _, name := range []string{"a.go", "b.go"} {
		chatClick(t, tt, "接受 "+name)
	}
	if len(eng.AgentEditedFiles()) != 0 {
		t.Fatal("per-file acceptance did not clear pending reviews")
	}
	if app.aiReviewOpen {
		chatClick(t, tt, "完成")
	}

	// 2. Bookmarks (toggle + show modal via active platform keymap)
	app.openFileTab(aAbs)
	tt.Frame()
	bmMods, bmKey := testActionStroke(t, app, keymap.ActionToggleBookmark)
	tt.Key(bmMods, bmKey)
	tt.Frame()
	if len(app.bookmarks) != 1 {
		t.Fatalf("expected 1 bookmark after %s, got %d", keymap.FormatStroke(bmMods, bmKey), len(app.bookmarks))
	}
	showMods, showKey := testActionStroke(t, app, keymap.ActionShowBookmarks)
	tt.Key(showMods, showKey)
	tt.Frame()
	if !app.bookmarksOpen || !tt.HasText("书签列表") {
		t.Fatalf("expected Bookmarks modal open on %s", keymap.FormatStroke(showMods, showKey))
	}
	app.bookmarksOpen = false
	tt.Frame()

	// 3. Tab Reordering (moveTab)
	origFirst := app.openOrder[0]
	app.moveTab(origFirst, +1)
	if app.openOrder[1] != origFirst {
		t.Fatalf("expected moveTab(+1) to shift tab right")
	}

	// 4. Coverage Profile Parser
	rawCov := "mode: set\nexample.com/pwr/a.go:3.14,5.2 1 1\nexample.com/pwr/b.go:3.14,5.2 1 0\n"
	covMap, pct := gotools.ParseCoverProfile(rawCov)
	if pct < 49.9 || pct > 50.1 {
		t.Fatalf("expected 50.0%% coverage, got %.2f%%", pct)
	}
	if !covMap["example.com/pwr/a.go"][4] || covMap["example.com/pwr/b.go"][4] {
		t.Fatalf("unexpected line coverage flags: %+v", covMap)
	}

	// 5. Markdown Preview & PNG/SVG Media Previews render cleanly without error
	app.openFileTab(mdAbs)
	app.mdPreviewMode = 1
	tt.Frame()
	if !tt.HasText("Gode Docs") {
		t.Fatalf("expected Markdown preview to render heading 'Gode Docs'")
	}
	app.openFileTab(pngAbs)
	tt.Frame()
	if !tt.HasText("16 × 16 px") {
		t.Fatalf("expected PNG media preview header showing 16 × 16 px")
	}
	app.openFileTab(svgAbs)
	tt.Frame()
	if !tt.HasText("切换 SVG 源码") {
		t.Fatalf("expected SVG media preview with source toggle")
	}

	// 6. package main func main() renders GoLand-style emerald ▶ gutter button + anchored Run/Debug popup!
	mainAbs := filepath.Clean(filepath.Join(ws, "cmd", "app", "main.go"))
	app.openFileTab(mainAbs)
	tt.Frame()
	tt.Frame() // second frame uses laid-out TextX() and Rect()
	tab := app.currentTab()
	runnables := app.collectGutterRunnables(tab)
	if len(runnables) != 1 || runnables[0].Kind != "main" {
		t.Fatalf("expected 1 main gutter runnable, got %+v", runnables)
	}
	if err := tt.Click("Run / Debug 'main'"); err != nil {
		t.Fatalf("Click GoLand gutter ▶ button: %v", err)
	}
	tt.Frame()
	if !app.gutterRunMenuOpen || !tt.HasText("Run 'go run ./cmd/app'") || !tt.HasText("Debug './cmd/app'") {
		t.Fatalf("expected GoLand gutter popup with Run and Debug actions")
	}
}

func TestTier1DogfoodFeaturesEndToEnd(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("go.mod", "module example.com/t1\n\ngo 1.24\n")
	mustWrite("one.go", "package t1\n\nfunc One() string {\n\treturn \"OLD_TOKEN\"\n}\n")
	mustWrite("two.go", "package t1\n\nfunc Two() string {\n\treturn \"OLD_TOKEN\"\n}\n")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	tt := ui.NewTester(app.view, 1360, 840)
	tt.Frame()

	oneAbs := filepath.Clean(filepath.Join(ws, "one.go"))
	twoAbs := filepath.Clean(filepath.Join(ws, "two.go"))

	// 1. Right split pane has ALL callbacks bound & toggles breakpoints live!
	app.openFileTab(oneAbs)
	app.openInSplit(twoAbs)
	tt.Frame()
	if app.splitEditor == nil || app.splitEditor.OnCompletion == nil || app.splitEditor.OnHover == nil ||
		app.splitEditor.OnDefinition == nil || app.splitEditor.OnGutterClick == nil || app.splitEditor.ContextMenu == nil {
		t.Fatalf("expected splitEditor to have full editor callbacks bound")
	}
	app.splitEditor.OnGutterClick(2)
	if bps := eng.BreakpointsForFile(twoAbs); len(bps) != 1 || bps[0].Line != 3 {
		t.Fatalf("expected splitEditor gutter click to set breakpoint at line 3, got %+v", bps)
	}

	// 2. Run Configurations modal & Args/Env parsing
	args := config.SplitArgs(`--config "dev cfg.yaml" -v`)
	if len(args) != 3 || args[1] != "dev cfg.yaml" {
		t.Fatalf("SplitArgs unexpected: %+v", args)
	}
	envMap := config.ParseEnvMap("APP_ENV=local;DEBUG=1")
	if envMap["APP_ENV"] != "local" || envMap["DEBUG"] != "1" {
		t.Fatalf("ParseEnvMap unexpected: %+v", envMap)
	}
	app.openRunConfigModal(&config.RunConfig{Name: "Dev Server", Mode: "debug", Package: ".", Args: "--port=8080", Env: "ENV=dev"})
	tt.Frame()
	if !tt.HasText("运行与调试配置") || !tt.HasText("Dev Server") {
		t.Fatalf("expected Run Configurations modal open with Dev Server")
	}
	app.runConfigOpen = false
	tt.Frame()

	// 3. Global Replace in Files (⇧⌘R) updates BOTH open buffer (one.go) AND closed file (two.go)!
	app.closeTab(twoAbs)
	tt.Frame()
	tt.Key(ui.Cmd|ui.Shift, ui.KeyR)
	tt.Frame()
	if !app.searchDialogOpen || !app.searchReplaceOpen {
		t.Fatalf("expected Shift+Cmd+R to open Search dialog in Replace mode")
	}
	files, replaced, err := eng.WorkspaceReplace(context.Background(), engine.SearchRequest{Query: "OLD_TOKEN"}, "NEW_TOKEN", "")
	if err != nil || files != 2 || replaced != 2 {
		t.Fatalf("expected WorkspaceReplace 2 files / 2 replacements, got files=%d replaced=%d err=%v", files, replaced, err)
	}
	if !strings.Contains(app.tabs[oneAbs].doc.Buffer.String(), "NEW_TOKEN") {
		t.Fatalf("expected open buffer one.go updated with NEW_TOKEN")
	}
	twoDisk, _ := os.ReadFile(twoAbs)
	if !strings.Contains(string(twoDisk), "NEW_TOKEN") {
		t.Fatalf("expected closed file two.go updated on disk with NEW_TOKEN")
	}
	app.searchDialogOpen = false
	tt.Frame()

	// 4. Recent Files (⌘E) remembers closed file two.go and reopens it!
	app.openFileTab(twoAbs)
	app.closeTab(twoAbs)
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyE)
	tt.Frame()
	if !app.recentFilesOpen || !tt.HasText("已关闭") {
		t.Fatalf("expected Cmd+E Recent Files modal showing closed file two.go")
	}
	app.recentFilesOpen = false
	tt.Frame()

	// 5. Quick Definition Peek renders snippet cleanly!
	app.peekDefOpen = true
	app.peekDefPath = oneAbs
	app.peekDefRelPath = "one.go"
	app.peekDefLine = 3
	app.peekDefTitle = "one.go:3"
	app.peekDefLines = readPeekSnippet(oneAbs, 3, 5)
	tt.Frame()
	if !tt.HasText("one.go:3") || !tt.HasText("打开并跳转") {
		t.Fatalf("expected Quick Definition Peek modal to render header and jump button")
	}
}
