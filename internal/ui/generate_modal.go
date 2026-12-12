package ui

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/gogen"
	"gode/internal/keymap"
	"gode/internal/theme"
)

var genTagKeyOrder = []string{"json", "yaml", "db", "gorm", "validate"}

func intervalDistance(offset, start, end int) int {
	if offset < start {
		return start - offset
	}
	if offset > end {
		return offset - end
	}
	return 0
}

// findNearestGoStruct inspects the active Go file's AST and returns the struct
// declaration nearest to offset when the cursor isn't directly inside a struct.
func findNearestGoStruct(src []byte, offset int) *gogen.StructInfo {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if f == nil {
		return nil
	}
	bestDist := -1
	bestNameOff := -1
	bestBefore := false
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name == nil {
				continue
			}
			if _, isStruct := ts.Type.(*ast.StructType); !isStruct {
				continue
			}
			startOff := fset.Position(ts.Pos()).Offset
			endOff := fset.Position(ts.End()).Offset
			dist := intervalDistance(offset, startOff, endOff)
			isBefore := endOff <= offset
			if bestDist < 0 || dist < bestDist || (dist == bestDist && isBefore && !bestBefore) {
				bestDist = dist
				bestNameOff = fset.Position(ts.Name.Pos()).Offset
				bestBefore = isBefore
			}
		}
	}
	if bestNameOff < 0 {
		return nil
	}
	st, _ := gogen.InspectStructAtOffset(src, bestNameOff)
	return st
}

// findNearestGoFunc inspects the active Go file's AST and returns the function
// or method declaration nearest to offset when the cursor isn't inside one.
func findNearestGoFunc(src []byte, offset int) *gogen.FuncInfo {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if f == nil {
		return nil
	}
	bestDist := -1
	bestNameOff := -1
	bestBefore := false
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Name == nil {
			continue
		}
		startOff := fset.Position(fd.Pos()).Offset
		endOff := fset.Position(fd.End()).Offset
		dist := intervalDistance(offset, startOff, endOff)
		isBefore := endOff <= offset
		if bestDist < 0 || dist < bestDist || (dist == bestDist && isBefore && !bestBefore) {
			bestDist = dist
			bestNameOff = fset.Position(fd.Name.Pos()).Offset
			bestBefore = isBefore
		}
	}
	if bestNameOff < 0 {
		return nil
	}
	fn, _ := gogen.InspectFuncAtOffset(src, bestNameOff)
	return fn
}

// openGenerateModal opens the GoLand-style ⌘N Code Generation dialog for the
// active Go editor tab, inspecting the enclosing struct and function at cursor
// (falling back to the nearest struct / function in the file if outside one).
func (a *App) openGenerateModal(tab *editorTab) {
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil {
		msg := "代码生成 (⌘N) 目前支持 Go 文件"
		a.notifyToast(msg, "", "info")
		a.statusMsg = msg
		return
	}
	if a.warnExternalReadOnly(tab.doc) {
		return
	}
	if tab.doc.LanguageID != "go" {
		msg := "代码生成 (⌘N) 目前支持 Go 文件"
		a.notifyToast(msg, "", "info")
		a.statusMsg = msg
		return
	}

	src := []byte(tab.doc.Buffer.String())
	off := 0
	if tab.editor != nil {
		off = tab.editor.Cursor()
	}
	if off < 0 {
		off = 0
	} else if off > len(src) {
		off = len(src)
	}

	st, _ := gogen.InspectStructAtOffset(src, off)
	stFallback := false
	if st == nil {
		if nearest := findNearestGoStruct(src, off); nearest != nil {
			st = nearest
			stFallback = true
		}
	}
	fn, _ := gogen.InspectFuncAtOffset(src, off)
	fnFallback := false
	if fn == nil {
		if nearest := findNearestGoFunc(src, off); nearest != nil {
			fn = nearest
			fnFallback = true
		}
	}

	a.genModalOpen = true
	a.genModalStep = "menu"
	a.genDoc = tab.doc
	a.genOffset = off
	a.genAnchor = a.captureCaretAnchor(tab.doc, off)
	a.genStruct = st
	a.genFunc = fn
	a.genStructFallback = stFallback
	a.genFuncFallback = fnFallback

	a.genCtorFields = make(map[string]bool)
	if st != nil {
		for _, f := range st.Fields {
			if !f.Embedded && f.Name != "" && f.Name != "_" {
				a.genCtorFields[f.Name] = true
			}
		}
	}
	a.genCtorPointer = true

	a.genIfaceQuery = ""
	a.genIfaceItems = nil
	a.genIfaceLoading = false
	a.genIfaceErr = ""
	a.genIfaceSelIdx = 0
	a.genIfacePointer = true
	a.genIfaceSeq++

	a.genTestTestify = false

	a.genTagKeys = map[string]bool{"json": true}
	a.genTagCase = "snake"
	a.genTagOmitEmpty = false
	a.genTagOmitZero = false
	a.genTagOverwrite = false

	rootDir := ""
	if a.eng != nil {
		rootDir = a.eng.RootDirForPath(tab.doc.AbsPath)
	}
	major, minor := gogen.DetectGoModVersion(rootDir)
	if major == 0 && tab.doc.AbsPath != "" {
		major, minor = gogen.DetectGoModVersion(filepath.Dir(tab.doc.AbsPath))
	}
	a.genTagGo124Plus = major > 1 || (major == 1 && minor >= 24)
}

func (a *App) generateModal(c *ui.Context, p theme.Palette) {
	if !a.genModalOpen {
		return
	}
	if a.genModalStep == "" {
		a.genModalStep = "menu"
	}

	wincDialog(c, p, &a.genModalOpen, 520, 440, true, func() {
		ui.Column(c.Key("gen-modal-root")).Fill().Children(func() {
			a.generateModalHeader(c, p)

			switch a.genModalStep {
			case "constructor":
				a.generateConstructorStep(c, p)
			case "interface":
				a.generateInterfaceStep(c, p)
			case "table_test":
				a.generateTableTestStep(c, p)
			case "struct_tags":
				a.generateStructTagsStep(c, p)
			default:
				a.generateMenuStep(c, p)
			}
		})
	})
}

func (a *App) generateModalHeader(c *ui.Context, p theme.Palette) {
	inSubStep := a.genModalStep != "" && a.genModalStep != "menu"

	title := "代码生成 (Generate)"
	switch a.genModalStep {
	case "constructor":
		if a.genStruct != nil {
			title = fmt.Sprintf("生成构造函数 · %s", genConstructorDisplayName(a.genStruct.Name))
		} else {
			title = "生成构造函数"
		}
	case "interface":
		if a.genStruct != nil {
			title = fmt.Sprintf("实现接口 · %s", a.genStruct.Name)
		} else {
			title = "实现接口 (Implement Interface)"
		}
	case "table_test":
		if a.genFunc != nil {
			title = fmt.Sprintf("生成表驱动测试 · %s", genFuncDisplayName(a.genFunc))
		} else {
			title = "生成表驱动测试 (Table-Driven Test)"
		}
	case "struct_tags":
		if a.genStruct != nil {
			title = fmt.Sprintf("批量生成 / 修改 Struct Tags · %s", a.genStruct.Name)
		} else {
			title = "批量生成 / 修改 Struct Tags"
		}
	}

	ui.Row(c.Key("gen-header")).Height(42).Shrink(0).Padding(0, 14).Gap(8).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		if inSubStep {
			backBtn := ui.Row(c.Key("gen-back")).Height(24).Padding(0, 7).Gap(3).Center().
				Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
			if backBtn.Hovered() {
				backBtn.Background(p.Hover)
			}
			backBtn.Children(func() {
				theme.DrawIcon(c, theme.IconBack, 12, p.TextMuted)
				ui.Text(c, "返回").FontSize(11).TextColor(p.TextMuted).SingleLine()
			})
			if backBtn.Clicked() {
				a.genModalStep = "menu"
			}
		} else {
			theme.DrawIcon(c, theme.IconCode, 14, p.Accent)
		}

		ui.Text(c, title).FontSize(12.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")

		if !inSubStep {
			hint := a.shortcutHint(keymap.ActionGenerate)
			if hint != "" {
				ui.Row(c.Key("gen-shortcut-badge")).Height(20).Padding(0, 6).Center().Radius(4).
					Background(p.Hover).Shrink(0).Children(func() {
					ui.Text(c, hint).FontSize(10).TextColor(p.TextDim).SingleLine()
				})
			}
		}

		if wincIconBtn(c, p, "gen-close", theme.IconClose, 22, false, false, "关闭") {
			a.genModalOpen = false
		}
	})
}

func (a *App) generateMenuStep(c *ui.Context, p theme.Palette) {
	hasStruct := a.genStruct != nil
	hasFunc := a.genFunc != nil

	ctorTitle := "生成构造函数 (Constructor)"
	ctorSub := "当前文件未找到 struct 定义"
	structPrefix := ""
	if a.genStructFallback {
		structPrefix = "最近 "
	}
	funcPrefix := ""
	if a.genFuncFallback {
		funcPrefix = "最近 "
	}
	if hasStruct {
		ctorTitle = fmt.Sprintf("生成构造函数 %s", genConstructorDisplayName(a.genStruct.Name))
		ctorSub = fmt.Sprintf("%sstruct %s (%d 字段) · 选择初始化字段与返回类型 (*T / T)", structPrefix, a.genStruct.Name, len(a.genStruct.Fields))
	}

	ifaceSub := "当前文件未找到 struct 定义"
	if hasStruct {
		ifaceSub = fmt.Sprintf("为%s struct %s 搜索工作区接口并自动生成缺失方法存根", structPrefix, a.genStruct.Name)
	}

	testSub := "当前文件未找到函数或方法定义"
	if hasFunc {
		testSub = fmt.Sprintf("为%s %s 生成 GoLand 风格表驱动单元测试 (*_test.go)", funcPrefix, genFuncDisplayName(a.genFunc))
	}

	tagsSub := "当前文件未找到 struct 定义"
	if hasStruct {
		tagsSub = fmt.Sprintf("为%s struct %s 批量生成或更新 json / yaml / db / gorm / validate 标签", structPrefix, a.genStruct.Name)
	}

	type menuItem struct {
		key      string
		icon     theme.IconSpec
		title    string
		sub      string
		badge    string
		enabled  bool
		onSelect func()
	}

	items := []menuItem{
		{
			key:     "ctor",
			icon:    theme.IconPlus,
			title:   ctorTitle,
			sub:     ctorSub,
			badge:   "Constructor",
			enabled: hasStruct,
			onSelect: func() {
				a.genModalStep = "constructor"
			},
		},
		{
			key:     "iface",
			icon:    theme.IconBraces,
			title:   "实现接口 (Implement Interface)",
			sub:     ifaceSub,
			badge:   "Interface",
			enabled: hasStruct,
			onSelect: func() {
				a.genModalStep = "interface"
				a.genIfaceQuery = ""
				a.genIfaceSelIdx = 0
				a.queryGenerateInterfaces("", false)
			},
		},
		{
			key:     "table_test",
			icon:    theme.IconTest,
			title:   "生成表驱动测试 (Table-Driven Test)",
			sub:     testSub,
			badge:   "Test",
			enabled: hasFunc,
			onSelect: func() {
				a.genModalStep = "table_test"
			},
		},
		{
			key:     "struct_tags",
			icon:    theme.IconSliders,
			title:   "批量生成 / 修改 Struct Tags",
			sub:     tagsSub,
			badge:   "Tags",
			enabled: hasStruct,
			onSelect: func() {
				a.genModalStep = "struct_tags"
			},
		},
	}

	ui.Column(c.Key("gen-menu-body")).FillWidth().Grow(1).MinHeight(0).Padding(14).Gap(8).Children(func() {
		for _, it := range items {
			item := it
			row := ui.Row(c.Key("gen-menu-row:"+item.key)).FillWidth().Height(66).Padding(0, 12).Gap(10).
				AlignItems(ui.Center).Radius(theme.RadiusBar).BorderWidth(1).BorderColor(p.Border).
				Background(p.CardBg).Transition(theme.HoverTransition())
			if item.enabled {
				row.Cursor(ui.CursorPointer)
				if row.Hovered() {
					row.Background(p.Hover).BorderColor(p.Accent.Alpha(0.55))
				}
			} else {
				row.Background(p.GroupBg.Alpha(0.55))
			}

			row.Children(func() {
				iconBg := p.Accent.Alpha(0.14)
				iconFg := p.Accent
				titleCol := p.Text
				subCol := p.TextMuted
				if !item.enabled {
					iconBg = p.Hover.Alpha(0.6)
					iconFg = p.TextDim
					titleCol = p.TextDim
					subCol = p.TextDim
				}
				ui.Row(c.Key("gen-menu-ic:" + item.key)).Width(30).Height(30).Shrink(0).Center().
					Radius(6).Background(iconBg).Children(func() {
					theme.DrawIcon(c, item.icon, 15, iconFg)
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(3).Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, item.title).FontSize(12.5).Bold().TextColor(titleCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(iconBg).Shrink(0).Children(func() {
							ui.Text(c, item.badge).FontSize(9.5).Bold().TextColor(iconFg).SingleLine()
						})
					})
					ui.Text(c, item.sub).FontSize(11).TextColor(subCol).SingleLine().Ellipsis("…")
				})
				if item.enabled {
					theme.DrawIcon(c, theme.IconChevR, 13, p.TextDim)
				}
			})

			if item.enabled && row.Clicked() {
				item.onSelect()
			}
		}
	})

	fileLabel := ""
	if a.genDoc != nil {
		fileLabel = filepath.Base(a.genDoc.RelPath)
	}
	ui.Row(c.Key("gen-menu-footer")).Height(46).Shrink(0).Padding(0, 14).Gap(8).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		ctxHint := "当前文件: " + fileLabel
		if hasStruct && hasFunc {
			ctxHint = fmt.Sprintf("%s · struct %s · func %s", fileLabel, a.genStruct.Name, a.genFunc.Name)
		} else if hasStruct {
			ctxHint = fmt.Sprintf("%s · struct %s", fileLabel, a.genStruct.Name)
		} else if hasFunc {
			ctxHint = fmt.Sprintf("%s · func %s", fileLabel, a.genFunc.Name)
		}
		ui.Text(c, ctxHint).FontSize(10.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if wincPillBtn(c, p, "gen-menu-cancel", "关闭", false) {
			a.genModalOpen = false
		}
	})
}

func (a *App) generateConstructorStep(c *ui.Context, p theme.Palette) {
	if a.genStruct == nil {
		a.generateMissingContextView(c, p, "未检测到 struct 定义，请返回菜单重试。")
		return
	}
	if a.genCtorFields == nil {
		a.genCtorFields = make(map[string]bool)
	}

	st := a.genStruct
	var selectableFields []gogen.StructField
	for _, f := range st.Fields {
		if f.Name != "" && f.Name != "_" {
			selectableFields = append(selectableFields, f)
		}
	}

	selected := a.selectedConstructorFields()
	previewCode, _ := gogen.GenerateConstructor(*st, selected, a.genCtorPointer)

	ui.Column(c.Key("gen-ctor-body")).FillWidth().Grow(1).MinHeight(0).Padding(10, 14).Gap(8).Children(func() {
		// Top controls: Select All / None + Pointer/Value toggle
		ui.Row(c.Key("gen-ctor-controls")).FillWidth().Height(28).Shrink(0).Gap(6).AlignItems(ui.Center).Children(func() {
			if wincPillBtn(c, p, "gen-ctor-all", "全选", false) {
				for _, f := range selectableFields {
					a.genCtorFields[f.Name] = true
				}
			}
			if wincPillBtn(c, p, "gen-ctor-none", "清空", false) {
				clear(a.genCtorFields)
			}
			ui.Box(c).Grow(1)
			ui.Text(c, "返回:").FontSize(11).TextColor(p.TextMuted).Shrink(0)
			if wincPillBtn(c, p, "gen-ctor-ptr", "*T (指针)", a.genCtorPointer) {
				a.genCtorPointer = true
			}
			if wincPillBtn(c, p, "gen-ctor-val", "T (值)", !a.genCtorPointer) {
				a.genCtorPointer = false
			}
		})

		// Field checkboxes list
		ui.Scroll(c.Key("gen-ctor-fields-scroll")).FillWidth().Height(124).Shrink(0).
			Background(p.CardBg).Radius(6).BorderWidth(1).BorderColor(p.Border).Children(func() {
			if len(selectableFields) == 0 {
				ui.Column(c).FillWidth().Padding(16).Center().Children(func() {
					ui.Text(c, "该结构体没有可初始化的命名字段，将生成零参构造函数").FontSize(11.5).TextColor(p.TextDim)
				})
				return
			}
			ui.Column(c).FillWidth().Padding(5, 6).Gap(2).Children(func() {
				for _, fld := range selectableFields {
					f := fld
					checked := a.genCtorFields[f.Name]
					row := ui.Row(c.Key("gen-ctor-fld:"+f.Name)).FillWidth().Height(26).Padding(0, 8).Gap(8).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
					if checked {
						row.Background(p.Accent.Alpha(0.10))
					} else if row.Hovered() {
						row.Background(p.Hover)
					}
					var chkClicked bool
					row.Children(func() {
						if wincMicroCheckbox(c, p, "gen-ctor-chk:"+f.Name, checked, f.Name) {
							chkClicked = true
							a.genCtorFields[f.Name] = !checked
						}
						ui.Text(c, f.Name).FontSize(12).Bold().TextColor(p.Text).SingleLine()
						ui.Text(c, f.TypeExpr).FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if f.Embedded {
							ui.Row(c).Height(16).Padding(0, 5).Center().Radius(4).Background(p.Hover).Shrink(0).Children(func() {
								ui.Text(c, "嵌入").FontSize(9.5).TextColor(p.TextDim).SingleLine()
							})
						}
					})
					if row.Clicked() && !chkClicked {
						a.genCtorFields[f.Name] = !checked
					}
				}
			})
		})

		// Live code preview
		ui.Text(c, "代码预览").FontSize(11).Bold().TextColor(p.TextMuted).Shrink(0)
		a.generateCodePreviewBox(c, p, "gen-ctor-preview", strings.TrimSpace(previewCode))
	})

	ui.Row(c.Key("gen-ctor-footer")).Height(46).Shrink(0).Padding(0, 14).Gap(8).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		ui.Textf(c, "已选 %d / %d 个字段", len(selected), len(selectableFields)).
			FontSize(11).TextColor(p.TextDim).Grow(1).SingleLine()
		if wincPillBtn(c, p, "gen-ctor-cancel", "取消", false) {
			a.genModalOpen = false
		}
		if genActionBtn(c, p, "gen-ctor-insert", "插入构造函数", true, false) {
			a.applyGenerateConstructor()
		}
	})
}

func (a *App) selectedConstructorFields() []string {
	out := make([]string, 0)
	if a.genStruct == nil {
		return out
	}
	for _, f := range a.genStruct.Fields {
		if f.Name == "" || f.Name == "_" {
			continue
		}
		if a.genCtorFields[f.Name] {
			out = append(out, f.Name)
		}
	}
	return out
}

func (a *App) applyGenerateConstructor() {
	if a.genDoc == nil || a.genDoc.Buffer == nil || a.genStruct == nil {
		return
	}
	if a.warnExternalReadOnly(a.genDoc) {
		a.genModalOpen = false
		return
	}
	doc := a.genDoc
	selected := a.selectedConstructorFields()
	code, insertOff := gogen.GenerateConstructor(*a.genStruct, selected, a.genCtorPointer)

	bufLen := doc.Buffer.Len()
	if insertOff < 0 {
		insertOff = 0
	}
	if insertOff > bufLen {
		insertOff = bufLen
	}

	doc.Buffer.Edit(editor.Edit{
		Start: insertOff,
		End:   insertOff,
		Text:  code,
	})
	a.syncGeneratedDoc(doc)

	leadingNewlines := 0
	for leadingNewlines < len(code) && code[leadingNewlines] == '\n' {
		leadingNewlines++
	}
	caretOff := min(insertOff+leadingNewlines, doc.Buffer.Len())
	if tab := a.tabForGeneratedDoc(doc); tab != nil && tab.editor != nil {
		tab.editor.GoTo(doc.Buffer.Pos(caretOff))
	}

	ctorName := genConstructorDisplayName(a.genStruct.Name)
	a.genModalOpen = false
	a.statusMsg = fmt.Sprintf("已插入构造函数 %s", ctorName)
	a.notifyToast("已生成构造函数", ctorName, "success")
}

func (a *App) queryGenerateInterfaces(query string, debounce bool) {
	a.genIfaceSeq++
	seq := a.genIfaceSeq
	a.genIfaceLoading = true
	a.genIfaceErr = ""

	if a.win == nil {
		if a.eng == nil {
			a.genIfaceLoading = false
			a.genIfaceErr = "语言引擎尚未就绪"
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), lspWorkspaceSymbolTimeout)
		defer cancel()
		items, err := a.eng.WorkspaceSymbols(ctx, query)
		a.genIfaceLoading = false
		if err != nil {
			a.genIfaceErr = err.Error()
			return
		}
		a.genIfaceItems = filterInterfaceSymbols(items)
		a.genIfaceSelIdx = 0
		return
	}

	win := a.win
	if debounce {
		q := query
		time.AfterFunc(180*time.Millisecond, func() {
			win.Update(func() {
				if a.genIfaceSeq != seq || !a.genModalOpen || a.genModalStep != "interface" {
					return
				}
				a.runGenerateInterfaceQueryAsync(q, seq)
			})
		})
		return
	}
	a.runGenerateInterfaceQueryAsync(query, seq)
}

func (a *App) runGenerateInterfaceQueryAsync(query string, seq uint64) {
	eng := a.eng
	win := a.win
	if eng == nil || win == nil {
		a.genIfaceLoading = false
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), lspWorkspaceSymbolTimeout)
		defer cancel()
		items, err := eng.WorkspaceSymbols(ctx, query)
		win.Update(func() {
			if a.genIfaceSeq != seq {
				return
			}
			a.genIfaceLoading = false
			if err != nil {
				a.genIfaceErr = err.Error()
				return
			}
			a.genIfaceItems = filterInterfaceSymbols(items)
			a.genIfaceSelIdx = 0
		})
	}()
}

func filterInterfaceSymbols(items []engine.SymbolEntry) []engine.SymbolEntry {
	var out []engine.SymbolEntry
	for _, it := range items {
		if strings.EqualFold(it.Kind, "Interface") {
			out = append(out, it)
		}
	}
	return out
}

func (a *App) generateInterfaceStep(c *ui.Context, p theme.Palette) {
	if a.genStruct == nil {
		a.generateMissingContextView(c, p, "未检测到 struct 定义，请返回菜单重试。")
		return
	}

	items := a.genIfaceItems
	if len(items) > 60 {
		items = items[:60]
	}
	if len(items) == 0 {
		a.genIfaceSelIdx = 0
	} else if a.genIfaceSelIdx >= len(items) {
		a.genIfaceSelIdx = 0
	} else if a.genIfaceSelIdx < 0 {
		a.genIfaceSelIdx = len(items) - 1
	}

	if len(items) > 0 {
		if c.Shortcut(0, ui.KeyDown) {
			a.genIfaceSelIdx = (a.genIfaceSelIdx + 1) % len(items)
		}
		if c.Shortcut(0, ui.KeyUp) {
			a.genIfaceSelIdx = (a.genIfaceSelIdx - 1 + len(items)) % len(items)
		}
	}

	ui.Column(c.Key("gen-iface-body")).FillWidth().Grow(1).MinHeight(0).Padding(10, 14).Gap(8).Children(func() {
		// Search input + pointer/value receiver toggle
		ui.Row(c.Key("gen-iface-top")).FillWidth().Gap(8).AlignItems(ui.Center).Shrink(0).Children(func() {
			prevQ := a.genIfaceQuery
			inp := ui.TextInput(c.Key("gen-iface-query"), &a.genIfaceQuery).Grow(1).AutoFocus().
				Placeholder("搜索工作区接口名称 (gopls)...")
			if inp.Submitted() {
				a.queryGenerateInterfaces(a.genIfaceQuery, false)
			} else if a.genIfaceQuery != prevQ {
				a.queryGenerateInterfaces(a.genIfaceQuery, true)
			}
			if wincPillBtn(c, p, "gen-iface-ptr", "*T 指针", a.genIfacePointer) {
				a.genIfacePointer = true
			}
			if wincPillBtn(c, p, "gen-iface-val", "T 值", !a.genIfacePointer) {
				a.genIfacePointer = false
			}
		})

		// Matching interfaces list
		ui.Scroll(c.Key("gen-iface-list")).FillWidth().Grow(1).MinHeight(0).
			Background(p.CardBg).Radius(6).BorderWidth(1).BorderColor(p.Border).Children(func() {
			ui.Column(c).FillWidth().Padding(6).Gap(2).Children(func() {
				if a.genIfaceLoading {
					ui.Text(c, "正在向 gopls 搜索工作区接口...").FontSize(11.5).TextColor(p.TextMuted).Padding(10)
					return
				}
				if a.genIfaceErr != "" {
					ui.Text(c, "⚠ "+a.genIfaceErr).FontSize(11.5).TextColor(p.Error).Padding(10)
					return
				}
				if len(items) == 0 {
					ui.Text(c, "未找到匹配的接口，请输入关键词搜索工作区 interface 定义").FontSize(11.5).TextColor(p.TextDim).Padding(10)
					return
				}
				for i, sym := range items {
					idx := i
					s := sym
					sel := idx == a.genIfaceSelIdx
					row := ui.Row(c.Key(fmt.Sprintf("gen-iface-%d-%s-%d", idx, s.Name, s.StartLine))).
						FillWidth().Height(30).Padding(0, 8).Gap(8).AlignItems(ui.Center).
						Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
					if sel {
						row.Background(p.Selected)
					} else if row.Hovered() {
						row.Background(p.Hover)
					}
					row.Children(func() {
						ui.Row(c).Width(18).Height(18).Shrink(0).Center().Radius(4).
							Background(p.Accent.Alpha(0.16)).Children(func() {
							ui.Text(c, "I").FontSize(10).Bold().TextColor(p.Accent)
						})
						label := fmt.Sprintf("%s · %s:%d", s.Name, s.Signature, s.StartLine)
						txt := ui.Text(c, label).FontSize(11.5).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if sel {
							txt.Bold().TextColor(p.Text)
						} else {
							txt.TextColor(p.TextMuted)
						}
					})
					if row.Clicked() {
						a.genIfaceSelIdx = idx
					}
					if row.DoubleClicked() {
						a.genIfaceSelIdx = idx
						a.applyGenerateInterfaceStubs()
					}
				}
			})
		})
	})

	canApply := len(items) > 0 && !a.genIfaceLoading
	ui.Row(c.Key("gen-iface-footer")).Height(46).Shrink(0).Padding(0, 14).Gap(8).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		hint := "未选中接口"
		if len(items) > 0 {
			hint = fmt.Sprintf("已选: %s (%d 个接口)", items[a.genIfaceSelIdx].Name, len(items))
		}
		ui.Text(c, hint).FontSize(11).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if wincPillBtn(c, p, "gen-iface-cancel", "取消", false) {
			a.genModalOpen = false
		}
		if genActionBtn(c, p, "gen-iface-apply", "生成接口方法存根", true, !canApply) {
			a.applyGenerateInterfaceStubs()
		}
	})
}

func (a *App) applyGenerateInterfaceStubs() {
	if a.genDoc == nil || a.genDoc.Buffer == nil || a.genStruct == nil || len(a.genIfaceItems) == 0 || a.eng == nil {
		return
	}
	if a.warnExternalReadOnly(a.genDoc) {
		a.genModalOpen = false
		return
	}
	selIdx := a.genIfaceSelIdx
	if selIdx < 0 || selIdx >= len(a.genIfaceItems) {
		selIdx = 0
	}
	sym := a.genIfaceItems[selIdx]
	absPath := sym.Signature
	if !filepath.IsAbs(absPath) {
		absPath = a.resolveTreeAbsPath(sym.Signature)
	}
	ifaceLoc := engine.LocationInfo{
		Path:    filepath.Clean(absPath),
		RelPath: sym.Signature,
		Line:    sym.StartLine,
		Col:     1,
	}

	doc := a.genDoc
	structInfo := *a.genStruct
	recvType := structInfo.Name + structInfo.TypeParamNames
	ptrRecv := a.genIfacePointer
	ifaceName := sym.Name
	eng := a.eng

	finish := func(stubs string, neededImports []string, err error) {
		a.genIfaceLoading = false
		if err != nil {
			a.genIfaceErr = err.Error()
			a.notifyToast("生成接口存根失败", err.Error(), "error")
			return
		}
		if strings.TrimSpace(stubs) == "" {
			a.genModalOpen = false
			msg := fmt.Sprintf("%s 已实现接口 %s 的所有方法", structInfo.Name, ifaceName)
			a.statusMsg = msg
			a.notifyToast("无需生成存根", msg, "info")
			return
		}
		if a.warnExternalReadOnly(doc) {
			a.genModalOpen = false
			return
		}

		insertText := "\n\n" + strings.TrimRight(stubs, "\n")
		insertOff := structInfo.InsertAfterOffset
		bufLen := doc.Buffer.Len()
		if insertOff < 0 {
			insertOff = 0
		}
		if insertOff > bufLen {
			insertOff = bufLen
		}
		doc.Buffer.Edit(editor.Edit{
			Start: insertOff,
			End:   insertOff,
			Text:  insertText,
		})
		caretOff := min(insertOff+2, doc.Buffer.Len())
		// Insert any cross-package imports AFTER stub insertion so structInfo.InsertAfterOffset
		// stays exact, then shift caretOff by any bytes inserted above it.
		if len(neededImports) > 0 && eng != nil {
			beforeImpLen := doc.Buffer.Len()
			for _, imp := range neededImports {
				_, _ = eng.EnsureImportForGoFile(context.Background(), doc, imp)
			}
			delta := doc.Buffer.Len() - beforeImpLen
			caretOff = max(0, min(caretOff+delta, doc.Buffer.Len()))
		}
		a.syncGeneratedDoc(doc)

		if tab := a.tabForGeneratedDoc(doc); tab != nil && tab.editor != nil {
			tab.editor.GoTo(doc.Buffer.Pos(caretOff))
		}

		a.genModalOpen = false
		msg := fmt.Sprintf("已为 %s 生成接口 %s 方法存根", structInfo.Name, ifaceName)
		a.statusMsg = msg
		a.notifyToast("已生成接口方法存根", fmt.Sprintf("%s → %s", structInfo.Name, ifaceName), "success")
	}

	if a.win == nil {
		ctx, cancel := context.WithTimeout(context.Background(), lspRefactorTimeout)
		defer cancel()
		stubs, neededImports, err := eng.ImplementInterfaceStubsWithImports(ctx, doc, recvType, ptrRecv, ifaceLoc, ifaceName)
		finish(stubs, neededImports, err)
		return
	}

	a.genIfaceLoading = true
	a.genIfaceErr = ""
	win := a.win
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), lspRefactorTimeout)
		defer cancel()
		stubs, neededImports, err := eng.ImplementInterfaceStubsWithImports(ctx, doc, recvType, ptrRecv, ifaceLoc, ifaceName)
		win.Update(func() {
			finish(stubs, neededImports, err)
		})
	}()
}

func (a *App) generateTableTestStep(c *ui.Context, p theme.Palette) {
	if a.genFunc == nil {
		a.generateMissingContextView(c, p, "未检测到函数或方法定义，请返回菜单重试。")
		return
	}

	testAbs := a.targetTableTestPath()
	exists := a.tableTestFileExists(testAbs)
	modeLabel := "新建"
	if exists {
		modeLabel = "追加"
	}

	previewCode, testFuncName, _ := gogen.GenerateTableTest(*a.genFunc, "", a.genTestTestify)

	ui.Column(c.Key("gen-test-body")).FillWidth().Grow(1).MinHeight(0).Padding(10, 14).Gap(8).Children(func() {
		// Target file & function summary
		ui.Row(c.Key("gen-test-target")).FillWidth().Padding(7, 10).Gap(8).AlignItems(ui.Center).
			Radius(6).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Shrink(0).Children(func() {
			theme.DrawIcon(c, theme.IconTest, 13.5, p.Success)
			ui.Text(c, testFuncName).FontSize(12).Bold().TextColor(p.Text).SingleLine()
			ui.Box(c).Grow(1)
			ui.Textf(c, "%s (%s)", filepath.Base(testAbs), modeLabel).FontSize(11).TextColor(p.TextMuted).SingleLine()
		})

		// Assertion library toggle
		ui.Row(c.Key("gen-test-style")).FillWidth().Height(28).Shrink(0).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "断言风格:").FontSize(11.5).TextColor(p.TextMuted).Shrink(0)
			if wincPillBtn(c, p, "gen-test-stdlib", "Go stdlib (testing)", !a.genTestTestify) {
				a.genTestTestify = false
			}
			if wincPillBtn(c, p, "gen-test-testify", "testify/require", a.genTestTestify) {
				a.genTestTestify = true
			}
		})

		// Live code preview
		ui.Text(c, "代码预览").FontSize(11).Bold().TextColor(p.TextMuted).Shrink(0)
		a.generateCodePreviewBox(c, p, "gen-test-preview", strings.TrimSpace(previewCode))
	})

	ui.Row(c.Key("gen-test-footer")).Height(46).Shrink(0).Padding(0, 14).Gap(8).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		ui.Text(c, filepath.Base(testAbs)).FontSize(11).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if wincPillBtn(c, p, "gen-test-cancel", "取消", false) {
			a.genModalOpen = false
		}
		if genActionBtn(c, p, "gen-test-apply", "生成并打开测试文件", true, false) {
			a.applyGenerateTableTest()
		}
	})
}

func (a *App) targetTableTestPath() string {
	if a.genDoc == nil {
		return ""
	}
	srcAbs := filepath.Clean(a.genDoc.AbsPath)
	if strings.HasSuffix(srcAbs, "_test.go") {
		return srcAbs
	}
	return strings.TrimSuffix(srcAbs, ".go") + "_test.go"
}

func (a *App) tableTestFileExists(testAbs string) bool {
	if testAbs == "" {
		return false
	}
	if _, ok := a.tabs[testAbs]; ok {
		return true
	}
	_, err := os.Stat(testAbs)
	return err == nil
}

func (a *App) applyGenerateTableTest() {
	if a.genDoc == nil || a.genDoc.Buffer == nil || a.genFunc == nil {
		return
	}
	if a.warnExternalReadOnly(a.genDoc) {
		a.genModalOpen = false
		return
	}
	testAbs := a.targetTableTestPath()
	if testAbs == "" {
		return
	}
	if a.eng != nil {
		if err := a.eng.CheckWorkspaceFileWrite(testAbs); err != nil {
			a.notifyToast("无法写入测试文件", err.Error(), "error")
			a.statusMsg = "无法写入测试文件: " + err.Error()
			return
		}
	}

	pkgName := extractGoPackageName(a.genDoc.Buffer.String())
	exists := a.tableTestFileExists(testAbs)

	var testFuncName string
	if !exists {
		fullCode, fnName, _ := gogen.GenerateTableTest(*a.genFunc, pkgName, a.genTestTestify)
		testFuncName = fnName
		if err := os.WriteFile(testAbs, []byte(fullCode), 0o644); err != nil {
			a.notifyToast("创建测试文件失败", err.Error(), "error")
			a.statusMsg = "创建测试文件失败: " + err.Error()
			return
		}
		a.refreshFiles()
		a.openFileTab(testAbs)
	} else {
		a.openFileTab(testAbs)
		testTab := a.tabs[testAbs]
		if testTab == nil || testTab.doc == nil || testTab.doc.Buffer == nil {
			a.notifyToast("打开测试文件失败", filepath.Base(testAbs), "error")
			return
		}
		wasDirty := testTab.doc.Buffer.Modified()
		if strings.TrimSpace(testTab.doc.Buffer.String()) == "" {
			fullCode, fnName, _ := gogen.GenerateTableTest(*a.genFunc, pkgName, a.genTestTestify)
			testFuncName = fnName
			testTab.doc.Buffer.Edit(editor.Edit{
				Start: 0,
				End:   testTab.doc.Buffer.Len(),
				Text:  fullCode,
			})
		} else {
			fnCode, fnName, reqImports := gogen.GenerateTableTest(*a.genFunc, "", a.genTestTestify)
			testFuncName = fnName
			if a.eng != nil {
				for _, imp := range reqImports {
					_, _ = a.eng.EnsureImportForGoFile(context.Background(), testTab.doc, imp)
				}
			}
			curText := testTab.doc.Buffer.String()
			prefix := "\n\n"
			if strings.HasSuffix(curText, "\n\n") {
				prefix = ""
			} else if strings.HasSuffix(curText, "\n") {
				prefix = "\n"
			}
			appendText := prefix + strings.TrimRight(fnCode, "\n") + "\n"
			endOff := testTab.doc.Buffer.Len()
			testTab.doc.Buffer.Edit(editor.Edit{
				Start: endOff,
				End:   endOff,
				Text:  appendText,
			})
		}
		if !wasDirty && a.eng != nil {
			_ = a.eng.SaveFile(context.Background(), testAbs)
		} else {
			a.syncGeneratedDoc(testTab.doc)
		}
	}

	targetLine := 1
	if testTab := a.tabs[testAbs]; testTab != nil && testTab.doc != nil && testTab.doc.Buffer != nil {
		if ln := findLastGoFuncLine1(testTab.doc.Buffer.String(), testFuncName); ln > 0 {
			targetLine = ln
		}
	}
	a.navigateTo(testAbs, targetLine, 1)

	a.genModalOpen = false
	msg := fmt.Sprintf("已生成表驱动测试 %s (%s)", testFuncName, filepath.Base(testAbs))
	a.statusMsg = msg
	a.notifyToast("已生成表驱动测试", fmt.Sprintf("%s · %s", testFuncName, filepath.Base(testAbs)), "success")
}

func (a *App) generateStructTagsStep(c *ui.Context, p theme.Palette) {
	if a.genStruct == nil {
		a.generateMissingContextView(c, p, "未检测到 struct 定义，请返回菜单重试。")
		return
	}
	if a.genTagKeys == nil {
		a.genTagKeys = map[string]bool{"json": true}
	}
	if a.genTagCase == "" {
		a.genTagCase = "snake"
	}

	selectedKeys := a.selectedTagKeys()
	previewOpts := gogen.StructTagOptions{
		Keys:      selectedKeys,
		CaseStyle: a.genTagCase,
		OmitEmpty: a.genTagOmitEmpty,
		OmitZero:  a.genTagOmitZero,
		Overwrite: a.genTagOverwrite,
	}
	preview := buildStructTagPreview(a.genStruct, previewOpts)

	ui.Column(c.Key("gen-tags-body")).FillWidth().Grow(1).MinHeight(0).Padding(10, 14).Gap(8).Children(func() {
		// 1. Tag keys checkboxes
		ui.Text(c, "Tag Keys").FontSize(11).Bold().TextColor(p.TextMuted).Shrink(0)
		ui.Row(c.Key("gen-tags-keys-row")).FillWidth().Gap(10).AlignItems(ui.Center).Shrink(0).Children(func() {
			for _, k := range genTagKeyOrder {
				keyName := k
				checked := a.genTagKeys[keyName]
				itemRow := ui.Row(c.Key("gen-tag-key-row:"+keyName)).Height(24).Padding(0, 7).Gap(5).
					AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
					BorderWidth(1).BorderColor(p.Border).Background(p.CardBg)
				if checked {
					itemRow.Background(p.Accent.Alpha(0.12)).BorderColor(p.Accent.Alpha(0.5))
				} else if itemRow.Hovered() {
					itemRow.Background(p.Hover)
				}
				var chkClicked bool
				itemRow.Children(func() {
					if wincMicroCheckbox(c, p, "gen-tag-key-chk:"+keyName, checked, keyName) {
						chkClicked = true
						a.genTagKeys[keyName] = !checked
					}
					ui.Text(c, keyName).FontSize(11.5).TextColor(p.Text).SingleLine()
				})
				if itemRow.Clicked() && !chkClicked {
					a.genTagKeys[keyName] = !checked
				}
			}
		})

		// 2. Naming style pills
		ui.Text(c, "命名风格").FontSize(11).Bold().TextColor(p.TextMuted).Shrink(0)
		ui.Row(c.Key("gen-tags-case-row")).FillWidth().Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
			caseOpts := []struct {
				value string
				label string
			}{
				{value: "snake", label: "snake_case"},
				{value: "camel", label: "camelCase"},
				{value: "pascal", label: "PascalCase"},
			}
			for _, opt := range caseOpts {
				if wincPillBtn(c, p, "gen-tag-case:"+opt.value, opt.label, a.genTagCase == opt.value) {
					a.genTagCase = opt.value
				}
			}
		})

		// 3. Tag options
		ui.Text(c, "选项").FontSize(11).Bold().TextColor(p.TextMuted).Shrink(0)
		ui.Column(c.Key("gen-tags-opts")).FillWidth().Gap(5).Shrink(0).Children(func() {
			ui.Row(c.Key("gen-tags-opts-row1")).FillWidth().Gap(14).AlignItems(ui.Center).Children(func() {
				// omitempty
				oeRow := ui.Row(c.Key("gen-tag-omitempty-row")).Gap(6).AlignItems(ui.Center).Cursor(ui.CursorPointer)
				var oeChk bool
				oeRow.Children(func() {
					if wincMicroCheckbox(c, p, "gen-tag-omitempty-chk", a.genTagOmitEmpty, "omitempty") {
						oeChk = true
						a.genTagOmitEmpty = !a.genTagOmitEmpty
					}
					ui.Text(c, "omitempty").FontSize(11.5).TextColor(p.Text).SingleLine()
				})
				if oeRow.Clicked() && !oeChk {
					a.genTagOmitEmpty = !a.genTagOmitEmpty
				}

				// omitzero (+ Go 1.24+ badge)
				ozRow := ui.Row(c.Key("gen-tag-omitzero-row")).Gap(6).AlignItems(ui.Center).Cursor(ui.CursorPointer)
				var ozChk bool
				ozRow.Children(func() {
					if wincMicroCheckbox(c, p, "gen-tag-omitzero-chk", a.genTagOmitZero, "omitzero") {
						ozChk = true
						a.genTagOmitZero = !a.genTagOmitZero
					}
					ui.Text(c, "omitzero").FontSize(11.5).TextColor(p.Text).SingleLine()
					if a.genTagGo124Plus {
						ui.Row(c.Key("gen-tag-go124-badge")).Height(18).Padding(0, 6).Center().Radius(4).
							Background(p.Success.Alpha(0.16)).Shrink(0).Children(func() {
							ui.Text(c, "Go 1.24+ 推荐").FontSize(9.5).Bold().TextColor(p.Success).SingleLine()
						})
					}
				})
				if ozRow.Clicked() && !ozChk {
					a.genTagOmitZero = !a.genTagOmitZero
				}
			})

			// Overwrite existing tags
			owRow := ui.Row(c.Key("gen-tag-overwrite-row")).Gap(6).AlignItems(ui.Center).Cursor(ui.CursorPointer)
			var owChk bool
			owRow.Children(func() {
				if wincMicroCheckbox(c, p, "gen-tag-overwrite-chk", a.genTagOverwrite, "覆盖已有 Tag") {
					owChk = true
					a.genTagOverwrite = !a.genTagOverwrite
				}
				ui.Text(c, "覆盖已有 Tag").FontSize(11.5).TextColor(p.Text).SingleLine()
			})
			if owRow.Clicked() && !owChk {
				a.genTagOverwrite = !a.genTagOverwrite
			}
		})

		// 4. Live preview
		ui.Text(c, "效果预览").FontSize(11).Bold().TextColor(p.TextMuted).Shrink(0)
		a.generateCodePreviewBox(c, p, "gen-tags-preview", preview)
	})

	ui.Row(c.Key("gen-tags-footer")).Height(46).Shrink(0).Padding(0, 14).Gap(8).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		hint := "请至少选择一个 Tag Key"
		if len(selectedKeys) > 0 {
			hint = fmt.Sprintf("%s · %s", strings.Join(selectedKeys, ", "), a.genTagCase)
		}
		ui.Text(c, hint).FontSize(11).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if wincPillBtn(c, p, "gen-tags-cancel", "取消", false) {
			a.genModalOpen = false
		}
		if genActionBtn(c, p, "gen-tags-apply", "应用 Struct Tags", true, len(selectedKeys) == 0) {
			a.applyGenerateStructTags()
		}
	})
}

func (a *App) selectedTagKeys() []string {
	var out []string
	for _, k := range genTagKeyOrder {
		if a.genTagKeys[k] {
			out = append(out, k)
		}
	}
	return out
}

func (a *App) applyGenerateStructTags() {
	if a.genDoc == nil || a.genDoc.Buffer == nil || a.genStruct == nil {
		return
	}
	if a.warnExternalReadOnly(a.genDoc) {
		a.genModalOpen = false
		return
	}
	keys := a.selectedTagKeys()
	if len(keys) == 0 {
		a.notifyToast("请至少选择一个 Tag Key", "", "warning")
		return
	}

	doc := a.genDoc
	origSrc := []byte(doc.Buffer.String())
	opts := gogen.StructTagOptions{
		Keys:      keys,
		CaseStyle: a.genTagCase,
		OmitEmpty: a.genTagOmitEmpty,
		OmitZero:  a.genTagOmitZero,
		Overwrite: a.genTagOverwrite,
	}
	newSrc, err := gogen.ApplyStructTags(origSrc, *a.genStruct, opts)
	if err != nil {
		a.notifyToast("应用 Struct Tags 失败", err.Error(), "error")
		a.statusMsg = "应用 Struct Tags 失败: " + err.Error()
		return
	}

	var prevPos editor.Pos
	var hasTab bool
	if tab := a.tabForGeneratedDoc(doc); tab != nil && tab.editor != nil {
		prevPos = tab.editor.CursorPos()
		hasTab = true
	}

	doc.Buffer.Edit(editor.Edit{
		Start: 0,
		End:   doc.Buffer.Len(),
		Text:  string(newSrc),
	})
	if hasTab {
		if tab := a.tabForGeneratedDoc(doc); tab != nil && tab.editor != nil {
			tab.editor.GoTo(prevPos)
		}
	}
	a.syncGeneratedDoc(doc)

	a.genModalOpen = false
	summary := fmt.Sprintf("%s (%s)", a.genStruct.Name, strings.Join(keys, ", "))
	a.statusMsg = "已应用 Struct Tags: " + summary
	a.notifyToast("已应用 Struct Tags", summary, "success")
}

func (a *App) generateCodePreviewBox(c *ui.Context, p theme.Palette, key, code string) {
	ui.Scroll(c.Key(key)).FillWidth().Grow(1).MinHeight(0).
		Background(p.CardBg).Radius(6).BorderWidth(1).BorderColor(p.Border).Children(func() {
		ui.Column(c).FillWidth().Padding(8, 10).Children(func() {
			txt := ui.Text(c, code).FontSize(11).TextColor(p.Text).FillWidth()
			if a.cfg.FontFamily != "" {
				txt.Font(a.cfg.FontFamily)
			}
		})
	})
}

func (a *App) generateMissingContextView(c *ui.Context, p theme.Palette, msg string) {
	ui.Column(c.Key("gen-missing-ctx")).FillWidth().Grow(1).Center().Padding(20).Gap(10).Children(func() {
		ui.Text(c, msg).FontSize(12).TextColor(p.TextMuted)
		if wincPillBtn(c, p, "gen-missing-back", "返回菜单", false) {
			a.genModalStep = "menu"
		}
	})
}

func (a *App) syncGeneratedDoc(doc *engine.Document) {
	if doc == nil {
		return
	}
	if a.win == nil {
		if a.eng != nil {
			a.eng.SyncDocument(doc)
		}
		return
	}
	a.scheduleLSPSync(doc)
}

func (a *App) tabForGeneratedDoc(doc *engine.Document) *editorTab {
	if doc == nil {
		return nil
	}
	if tab, ok := a.tabs[doc.AbsPath]; ok && tab != nil {
		return tab
	}
	return a.currentTab()
}

func genActionBtn(c *ui.Context, p theme.Palette, key, label string, primary, disabled bool) bool {
	if !disabled {
		return wincPillBtn(c, p, key, label, primary)
	}
	btn := ui.Row(c.Key(key)).Height(24).Padding(0, 10).Gap(5).Center().Radius(theme.RadiusRow).
		Background(p.Hover.Alpha(0.6)).BorderWidth(1).BorderColor(p.Border)
	btn.Children(func() {
		ui.Text(c, label).FontSize(11.5).TextColor(p.TextDim)
	})
	return false
}

func genConstructorDisplayName(structName string) string {
	if structName == "" {
		return "New"
	}
	runes := []rune(structName)
	if unicode.IsUpper(runes[0]) {
		return "New" + structName
	}
	runes[0] = unicode.ToUpper(runes[0])
	return "new" + string(runes)
}

func genFuncDisplayName(fn *gogen.FuncInfo) string {
	if fn == nil {
		return ""
	}
	if fn.RecvBase != "" {
		return fn.RecvBase + "." + fn.Name
	}
	return fn.Name
}

func extractGoPackageName(src string) string {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.PackageClauseOnly)
	if f != nil && f.Name != nil && f.Name.Name != "" {
		return f.Name.Name
	}
	return "main"
}

func findLastGoFuncLine1(src, funcName string) int {
	if funcName == "" {
		return 0
	}
	needle := "func " + funcName + "("
	found := 0
	for i, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), needle) {
			found = i + 1
		}
	}
	return found
}

func buildStructTagPreview(st *gogen.StructInfo, opts gogen.StructTagOptions) string {
	if st == nil {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "package p\n\ntype %s%s struct {\n", st.Name, st.TypeParams)
	for _, f := range st.Fields {
		if f.Embedded {
			if f.TagRaw != "" {
				fmt.Fprintf(&sb, "\t%s %s\n", f.TypeExpr, f.TagRaw)
			} else {
				fmt.Fprintf(&sb, "\t%s\n", f.TypeExpr)
			}
			continue
		}
		if f.TagRaw != "" {
			fmt.Fprintf(&sb, "\t%s %s %s\n", f.Name, f.TypeExpr, f.TagRaw)
		} else {
			fmt.Fprintf(&sb, "\t%s %s\n", f.Name, f.TypeExpr)
		}
	}
	sb.WriteString("}\n")

	miniInfo := gogen.StructInfo{Name: st.Name}
	updated, err := gogen.ApplyStructTags([]byte(sb.String()), miniInfo, opts)
	if err != nil {
		return strings.TrimSpace(strings.TrimPrefix(sb.String(), "package p\n\n"))
	}
	return strings.TrimSpace(strings.TrimPrefix(string(updated), "package p\n\n"))
}
