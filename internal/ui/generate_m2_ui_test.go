package ui

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/gogen"
	"gode/internal/keymap"
)

func newGenerateM2TestApp(t *testing.T, files map[string]string) (*App, string) {
	t.Helper()
	prevLocale := UILocale()
	SetUILocale("zh-Hans")
	t.Cleanup(func() { SetUILocale(prevLocale) })

	ws := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	eng, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	return app, ws
}

func newGenerateModalTester(app *App) *ui.Tester {
	return ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		c.SetTheme(p.BuildUITheme())
		ui.Box(c).Fill().Children(func() {
			app.generateModal(c, p)
		})
	}, 900, 640)
}

func mustParseGoSource(t *testing.T, src string) {
	t.Helper()
	fset := token.NewFileSet()
	if _, err := parser.ParseFile(fset, "test.go", src, parser.ParseComments); err != nil {
		t.Fatalf("generated Go source failed to parse: %v\n--- source ---\n%s", err, src)
	}
}

func TestGenerateM2NonGoFileShowsToast(t *testing.T) {
	app, ws := newGenerateM2TestApp(t, map[string]string{
		"README.md": "# Hello\n",
	})
	app.openFileTab(filepath.Join(ws, "README.md"))
	app.pendingToasts = nil

	app.openGenerateModal(app.currentTab())

	if app.genModalOpen {
		t.Fatalf("expected generate modal to stay closed for non-Go file")
	}
	if len(app.pendingToasts) == 0 || !strings.Contains(app.pendingToasts[len(app.pendingToasts)-1].Title, "代码生成 (⌘N) 目前支持 Go 文件") {
		t.Fatalf("expected friendly Go-only toast, got %+v", app.pendingToasts)
	}
}

func TestGenerateM2ConstructorInsertsNewOrder(t *testing.T) {
	orderSrc := strings.Join([]string{
		"package shop",
		"",
		"type Base struct{}",
		"",
		"type Order struct {",
		"\tBase",
		"\tID           int64",
		"\tCustomerName string",
		"\tTotalCents   int",
		"}",
		"",
	}, "\n")

	app, ws := newGenerateM2TestApp(t, map[string]string{
		"go.mod":   "module demo/shop\n\ngo 1.24\n",
		"order.go": orderSrc,
	})
	orderPath := filepath.Join(ws, "order.go")
	app.openFileTab(orderPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	// Place cursor inside Order struct on the ID field line.
	idOff := strings.Index(orderSrc, "ID")
	tab.editor.GoTo(tab.doc.Buffer.Pos(idOff))

	app.openGenerateModal(tab)
	if !app.genModalOpen || app.genModalStep != "menu" {
		t.Fatalf("expected modal open on menu step, got open=%v step=%q", app.genModalOpen, app.genModalStep)
	}
	if app.genStruct == nil || app.genStruct.Name != "Order" {
		t.Fatalf("expected inspected struct Order, got %+v", app.genStruct)
	}
	if !app.genCtorFields["ID"] || !app.genCtorFields["CustomerName"] || !app.genCtorFields["TotalCents"] {
		t.Fatalf("expected all non-embedded fields pre-checked, got %+v", app.genCtorFields)
	}
	if app.genCtorFields["Base"] {
		t.Fatalf("expected embedded field Base to be unchecked by default")
	}

	tester := newGenerateModalTester(app)
	tester.Frame()

	// Enter constructor step from menu.
	if err := tester.Click("生成构造函数 NewOrder"); err != nil {
		t.Fatalf("click constructor menu item: %v", err)
	}
	tester.Frame()
	if app.genModalStep != "constructor" {
		t.Fatalf("expected step=constructor, got %q", app.genModalStep)
	}

	joined := strings.Join(tester.Texts(), "\n")
	if !strings.Contains(joined, "func NewOrder(id int64, customerName string, totalCents int) *Order") {
		t.Fatalf("expected live constructor preview in dialog, texts=%q", joined)
	}

	// Verify back-to-menu, re-enter, Select None/All, and value/pointer return toggles.
	if err := tester.Click("返回"); err != nil {
		t.Fatalf("click back to menu: %v", err)
	}
	tester.Frame()
	if app.genModalStep != "menu" {
		t.Fatalf("expected step=menu after back, got %q", app.genModalStep)
	}
	if err := tester.Click("生成构造函数 NewOrder"); err != nil {
		t.Fatalf("re-enter constructor step: %v", err)
	}
	tester.Frame()
	if err := tester.Click("T (值)"); err != nil {
		t.Fatalf("click value return toggle: %v", err)
	}
	tester.Frame()
	if app.genCtorPointer || !strings.Contains(strings.Join(tester.Texts(), "\n"), ") Order {") {
		t.Fatalf("expected value return preview ') Order {', pointer=%v", app.genCtorPointer)
	}
	if err := tester.Click("*T (指针)"); err != nil {
		t.Fatalf("click pointer return toggle: %v", err)
	}
	tester.Frame()
	if !app.genCtorPointer {
		t.Fatalf("expected genCtorPointer=true after toggle")
	}

	app.pendingToasts = nil
	if err := tester.Click("插入构造函数"); err != nil {
		t.Fatalf("click insert constructor: %v", err)
	}
	tester.Frame()

	if app.genModalOpen {
		t.Fatalf("expected modal to close after inserting constructor")
	}
	gotSrc := tab.doc.Buffer.String()
	mustParseGoSource(t, gotSrc)
	for _, want := range []string{
		"func NewOrder(id int64, customerName string, totalCents int) *Order {",
		"ID:           id,",
		"CustomerName: customerName,",
		"TotalCents:   totalCents,",
	} {
		if !strings.Contains(gotSrc, want) {
			t.Fatalf("expected generated constructor to contain %q\n--- buffer ---\n%s", want, gotSrc)
		}
	}
	if len(app.pendingToasts) == 0 || app.pendingToasts[len(app.pendingToasts)-1].Type != "success" {
		t.Fatalf("expected success toast after constructor insert, got %+v", app.pendingToasts)
	}
}

func TestGenerateM2TableDrivenTestCreatesAndAppends(t *testing.T) {
	calcSrc := strings.Join([]string{
		"package mathx",
		"",
		"func Calc(a, b int) (int, error) {",
		"\treturn a + b, nil",
		"}",
		"",
		"func Multiply(x, y int) int {",
		"\treturn x * y",
		"}",
		"",
	}, "\n")

	app, ws := newGenerateM2TestApp(t, map[string]string{
		"go.mod":  "module demo/mathx\n\ngo 1.24\n",
		"calc.go": calcSrc,
	})
	calcPath := filepath.Join(ws, "calc.go")
	testPath := filepath.Join(ws, "calc_test.go")
	app.openFileTab(calcPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	// 1. Place cursor inside Calc and generate new calc_test.go with stdlib testing.
	calcOff := strings.Index(calcSrc, "return a + b")
	tab.editor.GoTo(tab.doc.Buffer.Pos(calcOff))
	app.openGenerateModal(tab)
	if app.genFunc == nil || app.genFunc.Name != "Calc" {
		t.Fatalf("expected inspected func Calc, got %+v", app.genFunc)
	}

	tester := newGenerateModalTester(app)
	tester.Frame()
	if err := tester.Click("生成表驱动测试 (Table-Driven Test)"); err != nil {
		t.Fatalf("click table test menu item: %v", err)
	}
	tester.Frame()
	if app.genModalStep != "table_test" {
		t.Fatalf("expected step=table_test, got %q", app.genModalStep)
	}
	if !strings.Contains(strings.Join(tester.Texts(), "\n"), "func TestCalc(t *testing.T)") {
		t.Fatalf("expected TestCalc preview in table_test step")
	}

	app.pendingToasts = nil
	if err := tester.Click("生成并打开测试文件"); err != nil {
		t.Fatalf("click generate test button: %v", err)
	}
	tester.Frame()

	if app.genModalOpen {
		t.Fatalf("expected modal to close after generating test file")
	}
	if cur := app.currentTab(); cur == nil || cur.doc.AbsPath != testPath {
		t.Fatalf("expected active tab to switch to %s, got %v", testPath, cur)
	}
	diskBytes, err := os.ReadFile(testPath)
	if err != nil {
		t.Fatalf("expected %s to be created on disk: %v", testPath, err)
	}
	gotTest1 := string(diskBytes)
	mustParseGoSource(t, gotTest1)
	for _, want := range []string{"package mathx", `"testing"`, "func TestCalc(t *testing.T)"} {
		if !strings.Contains(gotTest1, want) {
			t.Fatalf("expected created calc_test.go to contain %q\n--- file ---\n%s", want, gotTest1)
		}
	}
	if cur := app.currentTab(); cur != nil {
		lineIdx := cur.editor.CursorPos().Line
		lines := strings.Split(cur.doc.Buffer.String(), "\n")
		if lineIdx < 0 || lineIdx >= len(lines) || !strings.Contains(lines[lineIdx], "func TestCalc(") {
			t.Fatalf("expected caret jumped to TestCalc line, got line %d: %q", lineIdx+1, lines[min(max(lineIdx, 0), len(lines)-1)])
		}
	}

	// 2. Return to calc.go, select Multiply, toggle testify/require, and append to existing calc_test.go.
	app.openFileTab(calcPath)
	tab = app.currentTab()
	mulOff := strings.Index(calcSrc, "return x * y")
	tab.editor.GoTo(tab.doc.Buffer.Pos(mulOff))
	app.openGenerateModal(tab)
	tester.Frame()

	if err := tester.Click("生成表驱动测试 (Table-Driven Test)"); err != nil {
		t.Fatalf("click table test menu item for Multiply: %v", err)
	}
	tester.Frame()
	if err := tester.Click("testify/require"); err != nil {
		t.Fatalf("click testify/require toggle: %v", err)
	}
	tester.Frame()
	if !app.genTestTestify {
		t.Fatalf("expected genTestTestify=true after toggle")
	}
	if err := tester.Click("生成并打开测试文件"); err != nil {
		t.Fatalf("click append test button: %v", err)
	}
	tester.Frame()

	appendedBytes, err := os.ReadFile(testPath)
	if err != nil {
		t.Fatalf("read appended calc_test.go: %v", err)
	}
	gotTest2 := string(appendedBytes)
	mustParseGoSource(t, gotTest2)
	for _, want := range []string{
		`"testing"`,
		`"github.com/stretchr/testify/require"`,
		"func TestCalc(t *testing.T)",
		"func TestMultiply(t *testing.T)",
		"require.Equal(",
	} {
		if !strings.Contains(gotTest2, want) {
			t.Fatalf("expected appended calc_test.go to contain %q\n--- file ---\n%s", want, gotTest2)
		}
	}
}

func TestGenerateM2StructTagsBatchWithOmitZero(t *testing.T) {
	userSrc := strings.Join([]string{
		"package model",
		"",
		"type UserProfile struct {",
		"\tUserID       int64",
		"\tDisplayName  string",
		"\tinternalNote string",
		"}",
		"",
	}, "\n")

	app, ws := newGenerateM2TestApp(t, map[string]string{
		"go.mod":  "module demo/model\n\ngo 1.24\n",
		"user.go": userSrc,
	})
	userPath := filepath.Join(ws, "user.go")
	app.openFileTab(userPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	off := strings.Index(userSrc, "DisplayName")
	tab.editor.GoTo(tab.doc.Buffer.Pos(off))

	app.openGenerateModal(tab)
	if !app.genTagGo124Plus {
		t.Fatalf("expected Go 1.24+ detected from go.mod")
	}

	tester := newGenerateModalTester(app)
	tester.Frame()
	if err := tester.Click("批量生成 / 修改 Struct Tags"); err != nil {
		t.Fatalf("click struct tags menu item: %v", err)
	}
	tester.Frame()
	if app.genModalStep != "struct_tags" {
		t.Fatalf("expected step=struct_tags, got %q", app.genModalStep)
	}

	joined := strings.Join(tester.Texts(), "\n")
	if !strings.Contains(joined, "Go 1.24+ 推荐") {
		t.Fatalf("expected Go 1.24+ badge in struct_tags step, texts=%q", joined)
	}

	// Enable yaml and omitzero (json + snake_case are defaults).
	if err := tester.Click("yaml"); err != nil {
		t.Fatalf("click yaml key checkbox: %v", err)
	}
	tester.Frame()
	if err := tester.Click("omitzero"); err != nil {
		t.Fatalf("click omitzero option: %v", err)
	}
	tester.Frame()
	if !app.genTagKeys["json"] || !app.genTagKeys["yaml"] || !app.genTagOmitZero || app.genTagCase != "snake" {
		t.Fatalf("unexpected tag state: keys=%+v case=%q omitzero=%v", app.genTagKeys, app.genTagCase, app.genTagOmitZero)
	}

	app.pendingToasts = nil
	if err := tester.Click("应用 Struct Tags"); err != nil {
		t.Fatalf("click apply struct tags: %v", err)
	}
	tester.Frame()

	if app.genModalOpen {
		t.Fatalf("expected modal to close after applying struct tags")
	}
	gotSrc := tab.doc.Buffer.String()
	mustParseGoSource(t, gotSrc)
	for _, want := range []string{
		"`json:\"user_id,omitzero\" yaml:\"user_id\"`",
		"`json:\"display_name,omitzero\" yaml:\"display_name\"`",
	} {
		if !strings.Contains(gotSrc, want) {
			t.Fatalf("expected buffer to contain %s\n--- buffer ---\n%s", want, gotSrc)
		}
	}
	if strings.Contains(gotSrc, "internal_note") {
		t.Fatalf("unexported field must not receive struct tags\n--- buffer ---\n%s", gotSrc)
	}

	// Single undo must cleanly restore original source.
	tab.doc.Buffer.Undo()
	if tab.doc.Buffer.String() != userSrc {
		t.Fatalf("expected single Undo to restore original buffer:\ngot:\n%s\nwant:\n%s", tab.doc.Buffer.String(), userSrc)
	}
}

func TestGenerateM2InterfaceStubsAndPaletteCommand(t *testing.T) {
	storeSrc := strings.Join([]string{
		"package store",
		"",
		"type Store interface {",
		"\tGet(id string) ([]byte, error)",
		"\tClose() error",
		"}",
		"",
	}, "\n")
	implSrc := strings.Join([]string{
		"package store",
		"",
		"type MemStore struct{}",
		"",
		"func (m *MemStore) Close() error { return nil }",
		"",
	}, "\n")

	app, ws := newGenerateM2TestApp(t, map[string]string{
		"go.mod":   "module demo/store\n\ngo 1.24\n",
		"store.go": storeSrc,
		"impl.go":  implSrc,
	})
	implPath := filepath.Join(ws, "impl.go")
	app.openFileTab(implPath)
	tab := app.currentTab()
	tab.editor.GoTo(tab.doc.Buffer.Pos(strings.Index(implSrc, "MemStore")))

	// Verify Command Palette includes "代码生成 (Generate...)" wired to ActionGenerate.
	cmds := app.buildPaletteCommands()
	var genCmd *paletteCommand
	for i := range cmds {
		if cmds[i].Title == "代码生成 (Generate...)" {
			genCmd = &cmds[i]
			break
		}
	}
	if genCmd == nil {
		t.Fatalf("expected Command Palette to include 代码生成 (Generate...)")
	}
	if genCmd.Shortcut != app.shortcutHint(keymap.ActionGenerate) {
		t.Fatalf("expected palette shortcut %q, got %q", app.shortcutHint(keymap.ActionGenerate), genCmd.Shortcut)
	}

	// Run command palette entry to open generate modal.
	genCmd.Run()
	if !app.genModalOpen || app.genStruct == nil || app.genStruct.Name != "MemStore" {
		t.Fatalf("expected palette command to open generate modal on MemStore, open=%v struct=%+v", app.genModalOpen, app.genStruct)
	}

	// Switch to interface step with mocked workspace interface search results.
	app.genModalStep = "interface"
	app.genIfaceLoading = false
	app.genIfaceErr = ""
	app.genIfaceItems = []engine.SymbolEntry{
		{Name: "Store", Kind: "Interface", Signature: "store.go", StartLine: 3, Tag: "I"},
	}
	app.genIfaceSelIdx = 0

	tester := newGenerateModalTester(app)
	tester.Frame()
	if !strings.Contains(strings.Join(tester.Texts(), "\n"), "Store · store.go:3") {
		t.Fatalf("expected matching interface row 'Store · store.go:3', texts=%q", strings.Join(tester.Texts(), "\n"))
	}

	if err := tester.Click("生成接口方法存根"); err != nil {
		t.Fatalf("click generate interface stubs: %v", err)
	}
	tester.Frame()

	gotImpl := tab.doc.Buffer.String()
	mustParseGoSource(t, gotImpl)
	if !strings.Contains(gotImpl, "func (m *MemStore) Get(id string) ([]byte, error)") {
		t.Fatalf("expected missing Get stub inserted\n--- buffer ---\n%s", gotImpl)
	}
	if strings.Count(gotImpl, "Close() error") != 1 {
		t.Fatalf("expected existing Close method not to be duplicated\n--- buffer ---\n%s", gotImpl)
	}
}

func TestRenameModalStructTagSyncPreviewAndApply(t *testing.T) {
	acctSrc := strings.Join([]string{
		"package account",
		"",
		"type Account struct {",
		"\tUserID string `json:\"user_id\" yaml:\"user_id\"`",
		"\tPlain  int",
		"}",
		"",
	}, "\n")

	app, ws := newGenerateM2TestApp(t, map[string]string{
		"go.mod":     "module demo/account\n\ngo 1.24\n",
		"account.go": acctSrc,
	})
	acctPath := filepath.Join(ws, "account.go")
	app.openFileTab(acctPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}

	// Field without struct tags must NOT enable tag sync.
	plainOff := strings.Index(acctSrc, "Plain")
	app.openRenameSymbol(tab.doc, plainOff)
	if app.renameHasStructTag || app.renameSyncTags {
		t.Fatalf("expected Plain field to have renameHasStructTag=false, got has=%v sync=%v", app.renameHasStructTag, app.renameSyncTags)
	}

	// Field with struct tags enables tag sync by default.
	userIDOff := strings.Index(acctSrc, "UserID")
	app.openRenameSymbol(tab.doc, userIDOff)
	if !app.renameHasStructTag || !app.renameSyncTags {
		t.Fatalf("expected UserID field to enable tag sync by default, got has=%v sync=%v", app.renameHasStructTag, app.renameSyncTags)
	}

	// Simulate prepared rename state where user typed AccountID.
	app.renameLoading = false
	app.renameErr = ""
	app.renameOldName = "UserID"
	app.renameNewName = "AccountID"

	tester := ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		c.SetTheme(p.BuildUITheme())
		ui.Box(c).Fill().Children(func() {
			app.renameModal(c, p)
		})
	}, 760, 480)
	tester.Frame()

	joined := strings.Join(tester.Texts(), "\n")
	wantPreview := "`json:\"user_id\" yaml:\"user_id\"` → `json:\"account_id\" yaml:\"account_id\"`"
	if !strings.Contains(joined, "同步更新 json/yaml/db struct tag") {
		t.Fatalf("expected struct tag sync checkbox in renameModal, texts=%q", joined)
	}
	if !strings.Contains(joined, wantPreview) {
		t.Fatalf("expected live tag preview %q in renameModal, texts=%q", wantPreview, joined)
	}

	// Unchecking hides preview; re-checking restores it.
	if err := tester.Click("同步更新 json/yaml/db struct tag"); err != nil {
		t.Fatalf("click tag sync toggle off: %v", err)
	}
	tester.Frame()
	if app.renameSyncTags {
		t.Fatalf("expected renameSyncTags=false after toggling off")
	}
	if strings.Contains(strings.Join(tester.Texts(), "\n"), wantPreview) {
		t.Fatalf("expected tag preview hidden when renameSyncTags=false")
	}
	if err := tester.Click("同步更新 json/yaml/db struct tag"); err != nil {
		t.Fatalf("click tag sync toggle on: %v", err)
	}
	tester.Frame()
	if !app.renameSyncTags {
		t.Fatalf("expected renameSyncTags=true after toggling back on")
	}

	// Verify post-rename tag synchronization applies cleanly on the renamed field line.
	plan, ok := gogen.InspectStructFieldRename([]byte(tab.doc.Buffer.String()), userIDOff, "AccountID")
	if !ok || plan == nil {
		t.Fatalf("expected valid FieldTagRenamePlan for UserID -> AccountID")
	}
	fieldLine0 := tab.doc.Buffer.Pos(plan.TagStartOffset).Line

	// Simulate gopls WorkspaceEdit renaming identifier UserID -> AccountID.
	tab.doc.Buffer.EditRemote(editor.Edit{
		Start: userIDOff,
		End:   userIDOff + len("UserID"),
		Text:  "AccountID",
	})

	if !app.applyStructTagRenameSync(tab.doc, fieldLine0, plan) {
		t.Fatalf("expected applyStructTagRenameSync to succeed")
	}

	gotSrc := tab.doc.Buffer.String()
	mustParseGoSource(t, gotSrc)
	wantLine := "AccountID string `json:\"account_id\" yaml:\"account_id\"`"
	if !strings.Contains(gotSrc, wantLine) {
		t.Fatalf("expected synced field line %q\n--- buffer ---\n%s", wantLine, gotSrc)
	}
}
