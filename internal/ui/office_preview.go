package ui

import (
	"errors"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/docfmt"
	"gode/internal/theme"
)

// Parsers behind the background preview loaders; tests swap them to exercise failures.
var (
	previewParseXLSX  = docfmt.ParseXLSX
	previewParseDOCX  = docfmt.ParseDOCX
	previewInspectPDF = docfmt.InspectPDF
	previewParseJSONL = docfmt.ParseJSONL
)

// recoverPreview runs a preview loader, turning a panic in a parser of an
// untrusted file into an error the preview shows, rather than a crash of the IDE.
func recoverPreview[T any](load func() (T, error)) (out T, err error) {
	defer func() {
		if r := recover(); r != nil {
			var zero T
			out, err = zero, fmt.Errorf("preview parser crashed: %v", r)
		}
	}()
	return load()
}

func isXLSXFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".xlsx", ".xlsm":
		return true
	default:
		return false
	}
}

func isDOCXFile(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".docx")
}

func isPDFFile(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".pdf")
}

func isJSONLFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jsonl", ".ndjson":
		return true
	default:
		return false
	}
}

// --- Cached Async States for Office & PDF Viewers ---

type xlsxSheetUI struct {
	listState    ui.ListState
	sort         ui.SortOrder
	selectedRow  int
	filter       string
	cachedFilter string
	colWidths    []float32
	colNumeric   []bool
	rawRows      []csvRow
	filteredRows []csvRow
	sortedRows   []csvRow
	sortedOrder  ui.SortOrder
	sortedDirty  bool
}

type xlsxViewerState struct {
	mu          sync.Mutex
	loading     bool
	loaded      bool
	modUnixNano int64
	fileSize    int64
	loadErr     string
	workbook    *docfmt.SpreadsheetWorkbook
	activeSheet int
	sheets      []*xlsxSheetUI
}

type docxViewerState struct {
	mu          sync.Mutex
	loading     bool
	loaded      bool
	modUnixNano int64
	fileSize    int64
	loadErr     string
	doc         *docfmt.DocxDocument

	// mdOpts renders this document's Markdown: never loading images and only
	// following web links, since the text comes from an untrusted file.
	mdOpts      *markdown.Options
	mdPaletteID theme.ID
	mdDark      bool
	mdFontSize  float32
}

type pdfPageKey struct {
	page  int
	scale int // scale * 100
}

// maxCachedPDFPages caps the rendered PDF pages kept in RAM per file.
const maxCachedPDFPages = 6

type pdfViewerState struct {
	mu          sync.Mutex
	loadingInfo bool
	loadedInfo  bool
	modUnixNano int64
	fileSize    int64
	loadErr     string
	info        docfmt.PDFInfo

	currentPage int
	zoom        float32
	fitMode     bool

	// gen counts file versions; renders of an older one are discarded.
	gen       uint64
	rendering map[pdfPageKey]bool
	pages     map[pdfPageKey]*ui.Bitmap
	pageOrder []pdfPageKey
	// pageErrs keeps failed renders of this file version, shown until the file changes.
	pageErrs map[pdfPageKey]string
}

func fileModSig(absPath string) (int64, int64) {
	st, err := os.Stat(absPath)
	if err != nil {
		return 0, 0
	}
	return st.ModTime().UnixNano(), st.Size()
}

func buildSheetUI(sh *docfmt.SpreadsheetSheet) *xlsxSheetUI {
	su := &xlsxSheetUI{
		selectedRow: -1,
		sortedDirty: true,
	}
	if sh == nil {
		return su
	}
	nCols := len(sh.Headers)
	// Rows share the parsed (sparse) cells: the table reads missing trailing
	// cells as empty, so nothing is copied or padded here.
	su.rawRows = make([]csvRow, 0, len(sh.Rows))
	for i, r := range sh.Rows {
		su.rawRows = append(su.rawRows, csvRow{origIdx: i + 1, cells: r})
	}
	su.colWidths = make([]float32, nCols)
	su.colNumeric = make([]bool, nCols)
	sampleLimit := min(len(su.rawRows), 80)
	for col := 0; col < nCols; col++ {
		maxRunes := utf8.RuneCountInString(sh.Headers[col])
		numCount, nonEmpty := 0, 0
		for rIdx := 0; rIdx < sampleLimit; rIdx++ {
			var cell string
			if cells := su.rawRows[rIdx].cells; col < len(cells) {
				cell = cells[col]
			}
			if rc := utf8.RuneCountInString(cell); rc > maxRunes {
				maxRunes = rc
			}
			if strings.TrimSpace(cell) != "" {
				nonEmpty++
				if _, ok := parseCSVNumber(cell); ok {
					numCount++
				}
			}
		}
		w := float32(maxRunes)*8.0 + 32
		if w < 92 {
			w = 92
		}
		if w > 280 {
			w = 280
		}
		su.colWidths[col] = w
		su.colNumeric[col] = nonEmpty > 0 && numCount == nonEmpty
	}
	return su
}

func filterCSVRows(raw []csvRow, query string) []csvRow {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return raw
	}
	out := make([]csvRow, 0, min(len(raw), 128))
	for _, r := range raw {
		for _, cell := range r.cells {
			if strings.Contains(strings.ToLower(cell), q) {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

func (su *xlsxSheetUI) ensureFilteredAndSorted() []csvRow {
	if su.cachedFilter != su.filter || su.filteredRows == nil {
		su.filteredRows = filterCSVRows(su.rawRows, su.filter)
		su.cachedFilter = su.filter
		su.sortedDirty = true
	}
	if su.sortedDirty || su.sortedOrder != su.sort {
		su.sortedRows = sortCSVRows(su.filteredRows, su.sort)
		su.sortedOrder = su.sort
		su.sortedDirty = false
	}
	return su.sortedRows
}

func (a *App) ensureXLSXState(absPath string) *xlsxViewerState {
	ms := a.mediaState()
	if ms.xlsxDocs == nil {
		ms.xlsxDocs = make(map[string]*xlsxViewerState)
	}
	st, ok := ms.xlsxDocs[absPath]
	if !ok {
		st = &xlsxViewerState{}
		ms.xlsxDocs[absPath] = st
	}
	modNano, sz := fileModSig(absPath)

	st.mu.Lock()
	needLoad := !st.loading && (!st.loaded || st.modUnixNano != modNano || st.fileSize != sz)
	if needLoad {
		st.loading = true
		st.modUnixNano = modNano
		st.fileSize = sz
	}
	st.mu.Unlock()

	if needLoad {
		loadFn := func() {
			var sheetsUI []*xlsxSheetUI
			wb, err := recoverPreview(func() (*docfmt.SpreadsheetWorkbook, error) {
				wb, err := previewParseXLSX(absPath)
				if err == nil && wb != nil {
					sheetsUI = make([]*xlsxSheetUI, len(wb.Sheets))
					for i, sh := range wb.Sheets {
						sheetsUI[i] = buildSheetUI(sh)
					}
				}
				return wb, err
			})
			if err == nil && wb == nil {
				err = fmt.Errorf("no readable worksheets found in workbook")
			}
			st.mu.Lock()
			st.loading = false
			st.loaded = true
			if err != nil {
				st.loadErr = err.Error()
				st.workbook = nil
				st.sheets = nil
			} else {
				st.loadErr = ""
				st.workbook = wb
				st.sheets = sheetsUI
				if st.activeSheet >= len(wb.Sheets) {
					st.activeSheet = 0
				}
			}
			st.mu.Unlock()
			a.postUI(func() {})
		}
		if a.isHeadless() {
			loadFn()
		} else if !a.winClosed.Load() {
			go loadFn()
		}
	}
	return st
}

// xlsxPreviewPane renders multi-sheet Excel (.xlsx / .xlsm) workbooks inside MyGo's
// virtualized ui.Table with live search, sortable columns, row inspector, CSV copy/export,
// and an Excel-style bottom worksheet switcher.
func (a *App) xlsxPreviewPane(c *ui.Context, p theme.Palette, tab *editorTab) {
	absPath := tab.doc.AbsPath
	st := a.ensureXLSXState(absPath)

	st.mu.Lock()
	loading := st.loading
	loadErr := st.loadErr
	wb := st.workbook
	activeIdx := st.activeSheet
	sheetsUI := st.sheets
	fileSize := st.fileSize
	st.mu.Unlock()

	ui.Column(c.Key("xlsx-root:" + absPath)).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
		// Top Header Bar
		ui.Row(c).Height(36).Shrink(0).Padding(0, 12).Gap(8).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, filepath.Base(tab.doc.RelPath)).FontSize(12.5).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
			ui.Row(c).Height(19).Padding(0, 6).Shrink(0).Center().Radius(4).Background(ui.Hex("#16A34A").Alpha(0.16)).Children(func() {
				ui.Text(c, "XLSX").FontSize(10).Bold().TextColor(ui.Hex("#16A34A")).SingleLine()
			})

			var curSheet *docfmt.SpreadsheetSheet
			var curUI *xlsxSheetUI
			if wb != nil && activeIdx >= 0 && activeIdx < len(wb.Sheets) && activeIdx < len(sheetsUI) {
				curSheet = wb.Sheets[activeIdx]
				curUI = sheetsUI[activeIdx]
			}
			if curSheet != nil {
				badge := fmt.Sprintf(a.tr("%d 行 · %d 列", "%d rows · %d cols"), len(curSheet.Rows), len(curSheet.Headers))
				ui.Row(c).Height(20).Padding(0, 8).Shrink(0).Center().Radius(4).Background(p.Hover).Children(func() {
					ui.Text(c, badge).FontSize(11).TextColor(p.TextMuted).FontFeatures("tnum").SingleLine()
				})
				if curSheet.Truncated {
					notice := fmt.Sprintf(a.tr("已截断 · 显示 %d 行", "Truncated · showing %d rows"), len(curSheet.Rows))
					ui.Text(c, notice).FontSize(10.5).TextColor(p.Warning).SingleLine().Tooltip(curSheet.Notice)
				}
				if wb.Notice != "" {
					ui.Text(c, a.tr("部分工作表未显示", "Some sheets omitted")).FontSize(10.5).TextColor(p.Warning).SingleLine().Tooltip(wb.Notice)
				}
			} else if fileSize > 0 {
				ui.Text(c, formatBytes(fileSize)).FontSize(11).TextColor(p.TextDim).SingleLine()
			}

			ui.Box(c).Grow(1)

			if curUI != nil {
				ui.SearchField(c.Key(fmt.Sprintf("xlsx-search:%s:%d", absPath, activeIdx)), &curUI.filter).
					Width(180).Placeholder(a.tr("筛选单元格...", "Filter cells..."))
			}
			a.renderBuiltInPluginEditorBtn(c, p, absPath)
			if curSheet != nil {
				if wincPillBtn(c, p, "xlsx-copy-csv", a.tr("复制 CSV", "Copy CSV"), false) {
					c.WriteClipboard(docfmt.SheetToCSV(curSheet))
					a.notifyToast(a.tr("已复制 CSV", "CSV Copied"), curSheet.Name, "info")
				}
			}
			if wincPillBtn(c, p, "xlsx-open-ext", a.tr("外部打开", "Open Externally"), false) {
				openFileExternally(absPath)
			}
		})

		if loading && wb == nil {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(10).Children(func() {
				wincSpinner(c, 22, p.Accent)
				ui.Text(c, a.tr("正在解析 Excel 工作簿…", "Parsing Excel workbook…")).FontSize(12.5).TextColor(p.TextMuted)
			})
			return
		}
		if loadErr != "" || wb == nil || len(wb.Sheets) == 0 {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(8).Padding(24).Children(func() {
				ui.Text(c, a.tr("无法解析此 Excel 文件", "Unable to parse Excel workbook")).FontSize(13.5).Bold().TextColor(p.Text)
				if loadErr != "" {
					ui.Text(c, loadErr).FontSize(11.5).TextColor(p.Error)
				}
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					a.renderBuiltInPluginEditorBtn(c, p, absPath)
					if wincPillBtn(c, p, "xlsx-err-ext", a.tr("使用外部程序打开", "Open Externally"), true) {
						openFileExternally(absPath)
					}
				})
			})
			return
		}

		if activeIdx < 0 || activeIdx >= len(wb.Sheets) {
			activeIdx = 0
		}
		sheet := wb.Sheets[activeIdx]
		su := sheetsUI[activeIdx]
		rows := su.ensureFilteredAndSorted()

		// Selected Row Inspector bar (displays full untruncated key:value pairs for the selected row)
		if su.selectedRow >= 0 && su.selectedRow < len(rows) {
			sel := rows[su.selectedRow]
			a.renderSelectedRowInspector(c, p, fmt.Sprintf("xlsx-insp:%s:%d", absPath, activeIdx), sheet.Headers, sel, ",")
		}

		if len(sheet.Headers) == 0 {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(6).Children(func() {
				ui.Text(c, a.tr("当前工作表为空", "This worksheet is empty")).FontSize(13).Bold().TextColor(p.Text)
				if sheet.Notice != "" {
					ui.Text(c, sheet.Notice).FontSize(11.5).TextColor(p.Warning)
				}
			})
		} else {
			cols := make([]ui.TableColumn, 0, len(sheet.Headers)+1)
			cols = append(cols, ui.TableColumn{
				Title:    "#",
				ID:       "__row__",
				Width:    54,
				MinWidth: 42,
				MaxWidth: 88,
				Align:    ui.End,
				Fixed:    true,
			})
			for i, h := range sheet.Headers {
				align := ui.Start
				if i < len(su.colNumeric) && su.colNumeric[i] {
					align = ui.End
				}
				w := float32(120)
				if i < len(su.colWidths) && su.colWidths[i] > 0 {
					w = su.colWidths[i]
				}
				cols = append(cols, ui.TableColumn{
					Title:    h,
					ID:       fmt.Sprintf("col-%d", i),
					Width:    w,
					MinWidth: 68,
					MaxWidth: 560,
					Align:    align,
					Sortable: true,
				})
			}

			services := c.Services()
			su.listState.Selected = &su.selectedRow
			su.listState.Sort = &su.sort
			su.listState.RowHeight = 27
			su.listState.Key = func(row int) any {
				if row >= 0 && row < len(rows) {
					return rows[row].origIdx
				}
				return row
			}
			su.listState.CellMenu = func(m *ui.Menu, row, col int) {
				if row < 0 || row >= len(rows) {
					return
				}
				if col > 0 && col-1 < len(rows[row].cells) {
					val := rows[row].cells[col-1]
					if m.Item(a.tr("复制单元格", "Copy Cell")).Chosen() {
						services.WriteClipboard(val)
						a.notifyToast(a.tr("已复制单元格", "Copied Cell"), val, "info")
					}
				}
				if m.Item(a.tr("复制整行", "Copy Row")).Chosen() {
					services.WriteClipboard(strings.Join(rows[row].cells, "\t"))
					a.notifyToast(a.tr("已复制整行", "Copied Row"), fmt.Sprintf("Row %d", rows[row].origIdx), "info")
				}
				m.Separator()
				if m.Item(a.tr("复制当前工作表为 CSV", "Copy Sheet as CSV")).Chosen() {
					services.WriteClipboard(docfmt.SheetToCSV(sheet))
					a.notifyToast(a.tr("已复制工作表 CSV", "Copied Sheet CSV"), sheet.Name, "info")
				}
			}

			tbl := ui.Table(c.Key(fmt.Sprintf("xlsx-tbl:%s:%d", absPath, activeIdx)), &su.listState, cols, len(rows), func(row, col int) {
				if row < 0 || row >= len(rows) {
					return
				}
				if col == 0 {
					ui.Textf(c, "%d", rows[row].origIdx).FontSize(11).TextColor(p.TextDim).FontFeatures("tnum").SingleLine()
					return
				}
				val := ""
				if col-1 < len(rows[row].cells) {
					val = rows[row].cells[col-1]
				}
				if val == "" {
					ui.Text(c, "—").FontSize(12).TextColor(p.TextDim).SingleLine()
					return
				}
				ui.Text(c, val).FontSize(12).TextColor(p.Text).SingleLine().Ellipsis("…")
			}).Grow(1).FillWidth().Label(sheet.Name)

			if tbl.Changed() && su.sortedOrder != su.sort {
				su.sortedDirty = true
			}
		}

		// Bottom Excel-style Worksheet Tabs Switcher
		ui.Row(c).Height(32).Shrink(0).Padding(0, 10).Gap(6).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
			ui.Textf(c, a.tr("工作表 (%d)", "Sheets (%d)"), len(wb.Sheets)).FontSize(11).TextColor(p.TextDim).Shrink(0)
			ui.ScrollHorizontal(c.Key("xlsx-sheets:" + absPath)).Scrollbars(false).Grow(1).MinWidth(0).FillHeight().Gap(4).AlignItems(ui.Center).Children(func() {
				for si, sh := range wb.Sheets {
					idx := si
					isAct := idx == activeIdx
					btn := ui.Row(c.Key(fmt.Sprintf("xlsx-sh:%s:%d", absPath, idx))).Height(24).Padding(0, 10).Gap(5).
						Shrink(0).AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
					fg := p.TextMuted
					if isAct {
						btn.Background(p.CardBg).BorderWidth(1).BorderColor(p.Accent.Alpha(0.55))
						fg = p.Text
					} else if btn.Hovered() {
						btn.Background(p.Hover)
						fg = p.Text
					}
					btn.Children(func() {
						lbl := ui.Text(c, sh.Name).FontSize(11.5).TextColor(fg).SingleLine()
						if isAct {
							lbl.Bold()
						}
						ui.Textf(c, "%d", len(sh.Rows)).FontSize(10).TextColor(p.TextDim).FontFeatures("tnum").SingleLine()
					})
					if btn.Clicked() {
						st.mu.Lock()
						st.activeSheet = idx
						st.mu.Unlock()
					}
				}
			})
			if strings.TrimSpace(su.filter) != "" {
				ui.Textf(c, a.tr("筛选命中 %d / %d", "Matched %d / %d"), len(rows), len(su.rawRows)).
					FontSize(11).TextColor(p.Accent).FontFeatures("tnum").Shrink(0)
			}
		})
	})
}

func (a *App) renderSelectedRowInspector(c *ui.Context, p theme.Palette, key string, headers []string, row csvRow, sep string) {
	var parts []string
	for i, val := range row.cells {
		if strings.TrimSpace(val) == "" {
			continue
		}
		h := fmt.Sprintf("Col %d", i+1)
		if i < len(headers) && headers[i] != "" {
			h = headers[i]
		}
		parts = append(parts, h+": "+val)
	}
	summary := strings.Join(parts, "  ·  ")
	if summary == "" {
		summary = a.tr("（空行）", "(empty row)")
	}
	ui.Row(c.Key(key)).Height(28).Padding(0, 12).Gap(8).AlignItems(ui.Center).
		Background(p.CurrentFile.Alpha(0.45)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Textf(c, "#%d", row.origIdx).FontSize(11).Bold().TextColor(p.Accent).FontFeatures("tnum").Shrink(0)
		ui.ScrollHorizontal(c.Key(key + ":scroll")).Scrollbars(false).Grow(1).MinWidth(0).FillHeight().AlignItems(ui.Center).Children(func() {
			ui.Text(c, summary).FontSize(11.5).TextColor(p.Text).SingleLine()
		})
		if wincPillBtn(c, p, key+":copy", a.tr("复制行", "Copy Row"), false) {
			c.WriteClipboard(strings.Join(row.cells, sep))
			a.notifyToast(a.tr("已复制整行", "Row Copied"), fmt.Sprintf("#%d", row.origIdx), "info")
		}
	})
}

// --- Native Word (.docx) Viewer ---

func (a *App) ensureDOCXState(absPath string) *docxViewerState {
	ms := a.mediaState()
	if ms.docxDocs == nil {
		ms.docxDocs = make(map[string]*docxViewerState)
	}
	st, ok := ms.docxDocs[absPath]
	if !ok {
		st = &docxViewerState{}
		ms.docxDocs[absPath] = st
	}
	modNano, sz := fileModSig(absPath)

	st.mu.Lock()
	needLoad := !st.loading && (!st.loaded || st.modUnixNano != modNano || st.fileSize != sz)
	if needLoad {
		st.loading = true
		st.modUnixNano = modNano
		st.fileSize = sz
	}
	st.mu.Unlock()

	if needLoad {
		loadFn := func() {
			doc, err := recoverPreview(func() (*docfmt.DocxDocument, error) { return previewParseDOCX(absPath) })
			if err == nil && doc == nil {
				err = fmt.Errorf("empty docx document")
			}
			st.mu.Lock()
			st.loading = false
			st.loaded = true
			if err != nil {
				st.loadErr = err.Error()
				st.doc = nil
			} else {
				st.loadErr = ""
				st.doc = doc
			}
			st.mu.Unlock()
			a.postUI(func() {})
		}
		if a.isHeadless() {
			loadFn()
		} else if !a.winClosed.Load() {
			go loadFn()
		}
	}
	return st
}

func (a *App) docxPreviewPane(c *ui.Context, p theme.Palette, tab *editorTab) {
	absPath := tab.doc.AbsPath
	st := a.ensureDOCXState(absPath)

	st.mu.Lock()
	loading := st.loading
	loadErr := st.loadErr
	doc := st.doc
	fileSize := st.fileSize
	st.mu.Unlock()

	ui.Column(c.Key("docx-root:" + absPath)).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
		ui.Row(c).Height(36).Shrink(0).Padding(0, 12).Gap(8).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, filepath.Base(tab.doc.RelPath)).FontSize(12.5).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
			ui.Row(c).Height(19).Padding(0, 6).Shrink(0).Center().Radius(4).Background(ui.Hex("#2563EB").Alpha(0.16)).Children(func() {
				ui.Text(c, "DOCX").FontSize(10).Bold().TextColor(ui.Hex("#2563EB")).SingleLine()
			})
			if doc != nil {
				meta := fmt.Sprintf(a.tr("%d 段 · %d 表格 · %s", "%d paragraphs · %d tables · %s"), doc.Paragraphs, doc.Tables, formatBytes(fileSize))
				ui.Text(c, meta).FontSize(11).TextColor(p.TextMuted).SingleLine()
				if doc.Truncated {
					ui.Text(c, a.tr("文档过长，已截断显示", "Long document truncated")).FontSize(10.5).TextColor(p.Warning).SingleLine()
				}
			}
			ui.Box(c).Grow(1)
			if doc != nil && doc.Text != "" {
				if wincPillBtn(c, p, "docx-copy", a.tr("复制正文", "Copy Text"), false) {
					c.WriteClipboard(doc.Text)
					a.notifyToast(a.tr("已复制文档内容", "Document Text Copied"), filepath.Base(absPath), "info")
				}
			}
			if wincPillBtn(c, p, "docx-ext", a.tr("外部打开", "Open Externally"), false) {
				openFileExternally(absPath)
			}
		})

		if loading && doc == nil {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(10).Children(func() {
				wincSpinner(c, 22, p.Accent)
				ui.Text(c, a.tr("正在解析 Word 文档…", "Parsing Word document…")).FontSize(12.5).TextColor(p.TextMuted)
			})
			return
		}
		if loadErr != "" || doc == nil {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(8).Children(func() {
				ui.Text(c, a.tr("无法解析此 Word 文档", "Unable to parse Word document")).FontSize(13.5).Bold().TextColor(p.Text)
				if loadErr != "" {
					ui.Text(c, loadErr).FontSize(11.5).TextColor(p.Error)
				}
				if wincPillBtn(c, p, "docx-err-ext", a.tr("使用外部程序打开", "Open Externally"), true) {
					openFileExternally(absPath)
				}
			})
			return
		}
		if strings.TrimSpace(doc.Markdown) == "" {
			ui.Column(c).Grow(1).FillWidth().Center().Children(func() {
				ui.Text(c, a.tr("空 Word 文档", "Empty Word document")).FontSize(13).TextColor(p.TextMuted)
			})
			return
		}
		a.docxMarkdownView(c, p, st, doc.Markdown, absPath)
	})
}

// docxMarkdownView shows a DOCX's Markdown with options of its own: unlike a
// Markdown file's, they load no images (a //host/share path would make Windows
// connect to that host) and follow web links only, never local files.
func (a *App) docxMarkdownView(c *ui.Context, p theme.Palette, st *docxViewerState, md, absPath string) {
	opts := a.ensureDOCXMarkdownOptions(c.Services(), p, st)
	ui.Scroll(c.Key("docx-md-scroll:" + absPath)).Grow(1).MinWidth(0).MinHeight(0).FillWidth().Clip().Children(func() {
		ui.Row(c).FillWidth().Justify(ui.Center).Padding(22, 28).Children(func() {
			ui.Column(c).Grow(1).MaxWidth(780).MinWidth(0).Children(func() {
				markdown.View(c.Key("docx-md-view:"+absPath), md, opts).FillWidth()
			})
		})
	})
}

func (a *App) ensureDOCXMarkdownOptions(services ui.Services, p theme.Palette, st *docxViewerState) *markdown.Options {
	bodySize := float32(a.cfg.FontSize)
	if bodySize <= 0 {
		bodySize = 13.5
	}
	if st.mdOpts == nil {
		st.mdOpts = &markdown.Options{} // LoadImage stays nil: images show as their descriptions.
	}
	opts := st.mdOpts
	if opts.Theme == nil || st.mdPaletteID != p.ID || st.mdDark != p.Dark || st.mdFontSize != bodySize {
		opts.Theme = buildMarkdownTheme(p, bodySize)
		st.mdPaletteID = p.ID
		st.mdDark = p.Dark
		st.mdFontSize = bodySize
	}
	opts.OnLink = func(rawURL string) {
		dest := strings.TrimSpace(rawURL)
		lower := strings.ToLower(dest)
		switch {
		case strings.HasPrefix(dest, "#"):
			opts.Anchor = dest
			opts.AnchorVersion++
		case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "mailto:"):
			services.OpenURL(dest)
		}
	}
	return opts
}

// --- Native PDF Viewer (HiDPI CoreGraphics on macOS, Metadata Fallback Elsewhere) ---

func (a *App) ensurePDFState(absPath string) *pdfViewerState {
	ms := a.mediaState()
	if ms.pdfDocs == nil {
		ms.pdfDocs = make(map[string]*pdfViewerState)
	}
	st, ok := ms.pdfDocs[absPath]
	if !ok {
		st = &pdfViewerState{
			currentPage: 1,
			zoom:        1.0,
			fitMode:     true,
			rendering:   make(map[pdfPageKey]bool),
			pages:       make(map[pdfPageKey]*ui.Bitmap),
			pageErrs:    make(map[pdfPageKey]string),
		}
		ms.pdfDocs[absPath] = st
	}
	modNano, sz := fileModSig(absPath)

	st.mu.Lock()
	needInfo := !st.loadingInfo && (!st.loadedInfo || st.modUnixNano != modNano || st.fileSize != sz)
	if needInfo {
		// A new file version: forget its pages, failures and renders in flight.
		st.loadingInfo = true
		st.modUnixNano = modNano
		st.fileSize = sz
		st.gen++
		st.pages = make(map[pdfPageKey]*ui.Bitmap)
		st.pageOrder = nil
		st.pageErrs = make(map[pdfPageKey]string)
		st.rendering = make(map[pdfPageKey]bool)
	}
	st.mu.Unlock()

	if needInfo {
		loadFn := func() {
			info, err := recoverPreview(func() (docfmt.PDFInfo, error) { return previewInspectPDF(absPath) })
			st.mu.Lock()
			st.loadingInfo = false
			st.loadedInfo = true
			if err != nil {
				st.loadErr = err.Error()
			} else {
				st.loadErr = ""
				st.info = info
				if st.currentPage < 1 {
					st.currentPage = 1
				}
				if info.PageCount > 0 && st.currentPage > info.PageCount {
					st.currentPage = info.PageCount
				}
			}
			st.mu.Unlock()
			a.postUI(func() {})
		}
		if a.isHeadless() {
			loadFn()
		} else if !a.winClosed.Load() {
			go loadFn()
		}
	}
	return st
}

// pdfRenderer returns the App's single PDF page renderer, shared by all PDF tabs
// so that paging through several files never renders more than one page at once.
func (a *App) pdfRenderer() *docfmt.PDFRenderer {
	ms := a.mediaState()
	if ms.pdfRender == nil {
		ms.pdfRender = docfmt.NewPDFRenderer(nil)
	}
	return ms.pdfRender
}

// ensurePDFPageBitmap returns the page's bitmap, whether it is still being
// rendered, and the error of a failed render. A failure is kept for this
// version of the file: frames show it instead of rendering the page again.
func (a *App) ensurePDFPageBitmap(absPath string, st *pdfViewerState, page int, scale float64) (*ui.Bitmap, bool, string) {
	key := pdfPageKey{page: page, scale: int(scale * 100)}
	st.mu.Lock()
	if bm, ok := st.pages[key]; ok {
		st.mu.Unlock()
		return bm, false, ""
	}
	if msg, failed := st.pageErrs[key]; failed {
		st.mu.Unlock()
		return nil, false, msg
	}
	if st.rendering[key] {
		st.mu.Unlock()
		return nil, true, ""
	}
	st.rendering[key] = true
	gen := st.gen
	req := docfmt.PDFRenderRequest{Path: absPath, ModUnixNano: st.modUnixNano, Size: st.fileSize, Page: page, Scale: scale}
	st.mu.Unlock()

	req.Done = func(img *image.RGBA, err error) {
		st.storePDFPage(gen, key, img, err)
		a.postUI(func() {})
	}
	if a.isHeadless() {
		a.pdfRenderer().Render(req)
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.pages[key], false, st.pageErrs[key]
	}
	if a.winClosed.Load() {
		return nil, false, ""
	}
	a.pdfRenderer().Submit(req)
	return nil, true, ""
}

// storePDFPage records a render of file version gen, dropping it if the file changed since.
func (st *pdfViewerState) storePDFPage(gen uint64, key pdfPageKey, img *image.RGBA, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if gen != st.gen {
		return
	}
	delete(st.rendering, key)
	switch {
	case errors.Is(err, docfmt.ErrPDFRenderDropped):
		// A newer page was asked for first; this one is asked for again if still shown.
	case err != nil:
		st.pageErrs[key] = err.Error()
	case img == nil:
		st.pageErrs[key] = "PDF rendering is not available on this platform"
	default:
		st.pages[key] = ui.NewBitmap(img)
		st.pageOrder = append(st.pageOrder, key)
		for len(st.pageOrder) > maxCachedPDFPages {
			evict := st.pageOrder[0]
			st.pageOrder = st.pageOrder[1:]
			delete(st.pages, evict)
		}
	}
}

func (a *App) pdfPreviewPane(c *ui.Context, p theme.Palette, tab *editorTab) {
	absPath := tab.doc.AbsPath
	st := a.ensurePDFState(absPath)

	st.mu.Lock()
	loadingInfo := st.loadingInfo
	loadErr := st.loadErr
	info := st.info
	curPage := st.currentPage
	zoom := st.zoom
	fitMode := st.fitMode
	st.mu.Unlock()

	if curPage < 1 {
		curPage = 1
	}
	if zoom <= 0 {
		zoom = 1.0
	}

	ui.Column(c.Key("pdf-root:" + absPath)).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
		ui.Row(c).Height(36).Shrink(0).Padding(0, 12).Gap(8).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, filepath.Base(tab.doc.RelPath)).FontSize(12.5).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
			ui.Row(c).Height(19).Padding(0, 6).Shrink(0).Center().Radius(4).Background(ui.Hex("#DC2626").Alpha(0.16)).Children(func() {
				ui.Text(c, "PDF").FontSize(10).Bold().TextColor(ui.Hex("#DC2626")).SingleLine()
			})
			if info.PageCount > 0 {
				ui.Textf(c, a.tr("共 %d 页 · %s", "%d pages · %s"), info.PageCount, formatBytes(info.SizeBytes)).
					FontSize(11).TextColor(p.TextMuted).FontFeatures("tnum").SingleLine()
			}
			ui.Box(c).Grow(1)

			if info.CanRender && info.PageCount > 1 {
				if wincPillBtn(c, p, "pdf-prev", "‹", false) && curPage > 1 {
					st.mu.Lock()
					st.currentPage = curPage - 1
					st.mu.Unlock()
				}
				ui.Textf(c, "%d / %d", curPage, info.PageCount).FontSize(11.5).Bold().TextColor(p.Text).FontFeatures("tnum").SingleLine()
				if wincPillBtn(c, p, "pdf-next", "›", false) && curPage < info.PageCount {
					st.mu.Lock()
					st.currentPage = curPage + 1
					st.mu.Unlock()
				}
				wincSep(c, p)
			}
			if info.CanRender {
				if mediaToolbarBtn(c, p, "pdf-zout", "−", false, a.tr("缩小", "Zoom Out")) {
					st.mu.Lock()
					st.fitMode = false
					st.zoom = stepZoom(zoom, -1)
					st.mu.Unlock()
				}
				if mediaToolbarBtn(c, p, "pdf-zfit", a.tr("适应", "Fit"), fitMode, a.tr("适应宽度", "Fit Width")) {
					st.mu.Lock()
					st.fitMode = true
					st.zoom = 1.0
					st.mu.Unlock()
				}
				if mediaToolbarBtn(c, p, "pdf-zin", "+", false, a.tr("放大", "Zoom In")) {
					st.mu.Lock()
					st.fitMode = false
					st.zoom = stepZoom(zoom, +1)
					st.mu.Unlock()
				}
			}
			if wincPillBtn(c, p, "pdf-ext", a.tr("外部打开", "Open Externally"), false) {
				openFileExternally(absPath)
			}
		})

		if loadingInfo && !info.CanRender && info.PageCount == 0 {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(10).Children(func() {
				wincSpinner(c, 22, p.Accent)
				ui.Text(c, a.tr("正在读取 PDF 文档…", "Loading PDF document…")).FontSize(12.5).TextColor(p.TextMuted)
			})
			return
		}
		if loadErr != "" || !info.CanRender {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(10).Padding(24).Children(func() {
				theme.DrawIcon(c, theme.IconFile, 28, p.Error)
				ui.Text(c, filepath.Base(tab.doc.RelPath)).FontSize(14).Bold().TextColor(p.Text)
				if info.PageCount > 0 {
					ui.Textf(c, a.tr("PDF 文档 · %d 页 · %s", "PDF Document · %d pages · %s"), info.PageCount, formatBytes(info.SizeBytes)).
						FontSize(12).TextColor(p.TextMuted)
				}
				if loadErr != "" {
					ui.Text(c, loadErr).FontSize(11.5).TextColor(p.Error)
				}
				if wincPillBtn(c, p, "pdf-fallback-ext", a.tr("使用系统预览打开", "Open in System Viewer"), true) {
					openFileExternally(absPath)
				}
			})
			return
		}

		bm, rendering, pErr := a.ensurePDFPageBitmap(absPath, st, curPage, 2.0)
		if rendering || bm == nil {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(10).Children(func() {
				if pErr != "" {
					ui.Text(c, pErr).FontSize(12).TextColor(p.Error)
				} else {
					wincSpinner(c, 22, p.Accent)
					ui.Textf(c, a.tr("正在渲染第 %d 页…", "Rendering page %d…"), curPage).FontSize(12).TextColor(p.TextMuted)
				}
			})
			return
		}

		bw, bh := bm.Size()
		dispW, dispH := float32(bw)/2.0, float32(bh)/2.0
		if fitMode {
			const maxPageW float32 = 760
			if dispW > maxPageW {
				ratio := maxPageW / dispW
				dispW *= ratio
				dispH *= ratio
			}
		} else {
			dispW *= zoom
			dispH *= zoom
		}

		shadowA := float32(0.28)
		if !p.Dark {
			shadowA = 0.12
		}
		ui.Scroll(c.Key(fmt.Sprintf("pdf-scroll:%s:%d", absPath, curPage))).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
			ui.Column(c).FillWidth().Padding(24).Center().Children(func() {
				ui.Box(c).Radius(6).BorderWidth(1).BorderColor(p.Border).
					Shadow(0, 6, 20, 0, ui.RGBA(0, 0, 0, shadowA)).Clip().Children(func() {
					ui.Image(c, bm).Width(dispW).Height(dispH)
				})
			})
		})
	})
}
