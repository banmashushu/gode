package ui

import (
	"encoding/csv"
	"fmt"
	"hash/fnv"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
	"weak"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/docfmt"
	"gode/internal/lsp"
	"gode/internal/theme"
)

const mediaUIStateKey = "\x00gode_media_ui_state"

type mediaAsset struct {
	src     ui.ImageSource
	width   float32
	height  float32
	sizeB   int64
	isSVG   bool
	loadErr string

	// Per-file image zoom state.
	zoom    float32
	fitMode bool

	// Internal per-App preview state attached only on mediaUIStateKey.
	uiState *mediaPreviewState
}

type mediaPreviewState struct {
	mdOpts      *markdown.Options
	mdBaseDir   string
	mdPath      string
	mdLinks     markdownLinkCache
	mdDoc       markdownDocument
	diagrams    diagramCache
	mdPaletteID theme.ID
	mdDark      bool
	mdFontSize  float32
	mdTOCOpen   bool

	csvTables map[string]*csvTableState
	xlsxDocs  map[string]*xlsxViewerState
	docxDocs  map[string]*docxViewerState
	pdfDocs   map[string]*pdfViewerState
	pdfRender *docfmt.PDFRenderer // one serialized page renderer for all PDF tabs
}

type csvRow struct {
	origIdx int // 1-based data row number
	cells   []string
}

type csvTableState struct {
	listState    ui.ListState
	sort         ui.SortOrder
	selectedRow  int
	rawSource    bool
	filter       string
	cachedFilter string
	filteredRows []csvRow

	cachedHash uint64
	cachedLen  int
	delim      rune
	isJSONL    bool
	headers    []string
	colWidths  []float32
	colNumeric []bool
	rawRows    []csvRow
	parseWarn  string

	sortedRows  []csvRow
	sortedOrder ui.SortOrder
	sortedDirty bool

	// JSONL parses off the UI thread, once per buffer version (main thread only).
	jsonlBuf       weak.Pointer[editor.Buffer]
	jsonlVer       uint64
	jsonlReady     bool
	jsonlLoading   bool
	jsonlTruncated bool
}

var imageZoomLevels = []float32{0.25, 0.5, 0.75, 1.0, 1.25, 1.5, 2.0, 3.0, 4.0, 6.0, 8.0}

func isImageFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".svg":
		return true
	default:
		return false
	}
}

func isCSVFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".csv", ".tsv":
		return true
	default:
		return false
	}
}

func isPreviewableTable(path string) bool {
	return isCSVFile(path) || isJSONLFile(path) || isXLSXFile(path)
}

func isMediaPreviewFile(path string) bool {
	return isImageFile(path) || isCSVFile(path) || isJSONLFile(path) || isXLSXFile(path) || isDOCXFile(path) || isPDFFile(path)
}

func isMarkdownFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".markdown", ".mdx", ".mmd", ".mermaid":
		return true
	default:
		return false
	}
}

func (a *App) mediaState() *mediaPreviewState {
	if a.mediaCache == nil {
		a.mediaCache = make(map[string]*mediaAsset)
	}
	entry, ok := a.mediaCache[mediaUIStateKey]
	if !ok || entry == nil || entry.uiState == nil {
		entry = &mediaAsset{
			uiState: &mediaPreviewState{
				csvTables: make(map[string]*csvTableState),
			},
		}
		a.mediaCache[mediaUIStateKey] = entry
	}
	return entry.uiState
}

func (a *App) loadMediaAsset(absPath string) *mediaAsset {
	if a.mediaCache == nil {
		a.mediaCache = make(map[string]*mediaAsset)
	}
	if cached, ok := a.mediaCache[absPath]; ok {
		return cached
	}
	asset := &mediaAsset{
		zoom:    1.0,
		fitMode: true,
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		asset.loadErr = err.Error()
		a.mediaCache[absPath] = asset
		return asset
	}
	asset.sizeB = int64(len(data))
	if strings.EqualFold(filepath.Ext(absPath), ".svg") {
		asset.isSVG = true
		svg, sErr := ui.ParseSVG(data)
		if sErr != nil {
			asset.loadErr = sErr.Error()
		} else {
			asset.src = svg
			asset.width, asset.height = svg.Size()
		}
	} else {
		bm, bErr := ui.DecodeBitmap(data)
		if bErr != nil {
			asset.loadErr = bErr.Error()
		} else {
			asset.src = bm
			w, h := bm.Size()
			asset.width, asset.height = float32(w), float32(h)
		}
	}
	a.mediaCache[absPath] = asset
	return asset
}

func formatBytes(b int64) string {
	switch {
	case b >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func stepZoom(current float32, dir int) float32 {
	if dir > 0 {
		for _, z := range imageZoomLevels {
			if z > current+0.01 {
				return z
			}
		}
		return imageZoomLevels[len(imageZoomLevels)-1]
	}
	for i := len(imageZoomLevels) - 1; i >= 0; i-- {
		if imageZoomLevels[i] < current-0.01 {
			return imageZoomLevels[i]
		}
	}
	return imageZoomLevels[0]
}

// drawCheckerboard paints a subtle theme-aware transparency grid behind
// PNG/WebP/SVG previews, clipped to the visible viewport for smooth zooming.
func drawCheckerboard(painter *ui.Painter, r ui.Rect, dark bool) {
	if r.W <= 0 || r.H <= 0 {
		return
	}
	colA := ui.Hex("#FFFFFF")
	colB := ui.Hex("#E7EAF0")
	if dark {
		colA = ui.Hex("#262A33")
		colB = ui.Hex("#1E2129")
	}
	painter.Clip(r, theme.RadiusIsland, func() {
		painter.Fill(r, colA, 0)
		const tile float32 = 10

		minX, minY := r.X, r.Y
		maxX, maxY := r.X+r.W, r.Y+r.H
		if vis := painter.Visible(); vis.W > 0 && vis.H > 0 {
			if vis.X > minX {
				minX = vis.X
			}
			if vis.Y > minY {
				minY = vis.Y
			}
			if vis.X+vis.W < maxX {
				maxX = vis.X + vis.W
			}
			if vis.Y+vis.H < maxY {
				maxY = vis.Y + vis.H
			}
		}
		if minX >= maxX || minY >= maxY {
			return
		}

		startCol := int((minX - r.X) / tile)
		if startCol < 0 {
			startCol = 0
		}
		startRow := int((minY - r.Y) / tile)
		if startRow < 0 {
			startRow = 0
		}

		for row := startRow; ; row++ {
			y := r.Y + float32(row)*tile
			if y >= maxY {
				break
			}
			h := tile
			if y+h > r.Y+r.H {
				h = r.Y + r.H - y
			}
			for col := startCol; ; col++ {
				x := r.X + float32(col)*tile
				if x >= maxX {
					break
				}
				if (row+col)%2 == 1 {
					w := tile
					if x+w > r.X+r.W {
						w = r.X + r.W - x
					}
					painter.Fill(ui.Rect{X: x, Y: y, W: w, H: h}, colB, 0)
				}
			}
		}
	})
}

func mediaToolbarBtn(c *ui.Context, p theme.Palette, key, label string, active bool, tip string) bool {
	btn := ui.Row(c.Key(key)).Height(24).Padding(0, 8).Center().Radius(theme.RadiusRow).
		Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
	if tip != "" {
		btn.Tooltip(tip).Label(tip)
	}
	fg := p.Text
	if active {
		btn.Background(p.CurrentFile).BorderWidth(1).BorderColor(p.Accent.Alpha(0.5))
		fg = p.Accent
	} else if btn.Hovered() {
		btn.Background(p.Hover)
	}
	btn.Children(func() {
		txt := ui.Text(c, label).FontSize(11).TextColor(fg).NoWrap()
		if active {
			txt.Bold()
		}
	})
	return btn.Clicked()
}

// mediaPreviewPane renders GPU-accelerated image/SVG previews (with zoom &
// checkerboard backdrop) and delegates CSV/TSV files to the native ui.Table viewer.
func (a *App) mediaPreviewPane(c *ui.Context, p theme.Palette, tab *editorTab) {
	if isXLSXFile(tab.doc.AbsPath) {
		a.xlsxPreviewPane(c, p, tab)
		return
	}
	if isDOCXFile(tab.doc.AbsPath) {
		a.docxPreviewPane(c, p, tab)
		return
	}
	if isPDFFile(tab.doc.AbsPath) {
		a.pdfPreviewPane(c, p, tab)
		return
	}
	if isCSVFile(tab.doc.AbsPath) || isJSONLFile(tab.doc.AbsPath) {
		a.csvPreviewPane(c, p, tab)
		return
	}

	asset := a.loadMediaAsset(tab.doc.AbsPath)
	if asset.zoom <= 0 {
		asset.zoom = 1.0
		asset.fitMode = true
	}

	extBadge := strings.ToUpper(strings.TrimPrefix(filepath.Ext(tab.doc.AbsPath), "."))

	ui.Column(c.Key("media-root:" + tab.doc.AbsPath)).Grow(1).FillWidth().Children(func() {
		// Top info bar
		ui.Row(c).Height(32).Padding(0, 12).Gap(10).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, filepath.Base(tab.doc.RelPath)).FontSize(12).Bold().TextColor(p.Text)
			if extBadge != "" {
				ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(p.Hover).Children(func() {
					ui.Text(c, extBadge).FontSize(10).Bold().TextColor(p.TextMuted)
				})
			}
			if asset.width > 0 && asset.height > 0 {
				ui.Textf(c, "%.0f × %.0f px", asset.width, asset.height).FontSize(11).TextColor(p.TextMuted)
			}
			ui.Text(c, formatBytes(asset.sizeB)).FontSize(11).TextColor(p.TextDim)
			ui.Box(c).Grow(1)
			if asset.isSVG {
				if wincPillBtn(c, p, "svg-toggle-src", a.tr("切换 SVG 源码", "SVG Source"), a.svgSourceMode) {
					a.svgSourceMode = !a.svgSourceMode
				}
			}
		})

		if asset.isSVG && a.svgSourceMode {
			a.editorPane(c, p, tab)
			return
		}

		if asset.loadErr != "" || asset.src == nil {
			ui.Column(c).Grow(1).Center().Gap(6).Children(func() {
				ui.Text(c, a.tr("无法预览此媒体文件", "Unable to preview this media file")).FontSize(13).Bold().TextColor(p.Text)
				ui.Text(c, asset.loadErr).FontSize(11.5).TextColor(p.Error)
			})
			return
		}

		natW, natH := asset.width, asset.height
		if natW <= 0 || natH <= 0 {
			natW, natH = 320, 320
		}
		const maxFitSide float32 = 640
		fitScale := float32(1.0)
		if natW > maxFitSide || natH > maxFitSide {
			fitScale = maxFitSide / max(natW, natH)
		}
		effScale := asset.zoom
		if asset.fitMode {
			effScale = fitScale
		}
		if effScale < 0.1 {
			effScale = 0.1
		}
		if effScale > 8.0 {
			effScale = 8.0
		}
		dispW, dispH := natW*effScale, natH*effScale

		// Viewport container with scrollable checkerboard image canvas + floating zoom toolbar
		ui.Column(c.Key("media-viewport:" + tab.doc.AbsPath)).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
			ui.Scroll(c.Key("media-scroll:" + tab.doc.AbsPath)).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
				ui.Column(c).FillWidth().Padding(28, 28, 72, 28).Center().Children(func() {
					frame := ui.Box(c.Key("media-frame:" + tab.doc.AbsPath)).Padding(12).Radius(theme.RadiusIsland).
						BorderWidth(1).BorderColor(p.Border).Clip()
					frame.Draw(func(painter *ui.Painter, r ui.Rect) {
						drawCheckerboard(painter, r, p.Dark)
					})
					frame.Children(func() {
						ui.Image(c, asset.src).Width(dispW).Height(dispH)
					})
				})
			})

			// Floating zoom & metadata toolbar pill
			ui.Row(c.Key("media-float-wrap:" + tab.doc.AbsPath)).Absolute().Left(0).Right(0).Bottom(14).
				PassThrough().Justify(ui.Center).Children(func() {
				shadowAlpha := float32(0.32)
				if !p.Dark {
					shadowAlpha = 0.14
				}
				ui.Row(c.Key("media-float-bar")).Height(34).Padding(0, 8).Gap(4).AlignItems(ui.Center).
					Radius(theme.RadiusBar).Background(p.PopupBg).BorderWidth(1).BorderColor(p.PopupBorder).
					Shadow(0, 6, 18, 0, ui.RGBA(0, 0, 0, shadowAlpha)).Children(func() {
					if mediaToolbarBtn(c, p, "img-zoom-out", "−", false, a.tr("缩小", "Zoom Out")) {
						asset.fitMode = false
						asset.zoom = stepZoom(effScale, -1)
					}
					pctLabel := fmt.Sprintf("%.0f%%", effScale*100)
					isOneToOne := !asset.fitMode && effScale >= 0.99 && effScale <= 1.01
					if mediaToolbarBtn(c, p, "img-zoom-100", pctLabel, isOneToOne, a.tr("重置为 100%", "Reset to 100%")) {
						asset.fitMode = false
						asset.zoom = 1.0
					}
					if mediaToolbarBtn(c, p, "img-zoom-in", "+", false, a.tr("放大", "Zoom In")) {
						asset.fitMode = false
						asset.zoom = stepZoom(effScale, +1)
					}
					if mediaToolbarBtn(c, p, "img-zoom-fit", a.tr("适应", "Fit"), asset.fitMode, a.tr("适应视图", "Fit to View")) {
						asset.fitMode = true
						asset.zoom = 1.0
					}
					wincSep(c, p)
					metaText := formatBytes(asset.sizeB)
					if asset.width > 0 && asset.height > 0 {
						metaText = fmt.Sprintf("%.0f×%.0f · %s", asset.width, asset.height, metaText)
					}
					ui.Text(c, metaText).FontSize(10.5).TextColor(p.TextMuted).Padding(0, 4).NoWrap()
				})
			})
		})
	})
}

// csvPreviewPane renders CSV/TSV files inside MyGo's virtualized ui.Table with
// sortable & resizable columns, row/column metrics, and instant raw-source toggle.
func (a *App) csvPreviewPane(c *ui.Context, p theme.Palette, tab *editorTab) {
	ms := a.mediaState()
	absPath := tab.doc.AbsPath
	st, ok := ms.csvTables[absPath]
	if !ok {
		st = &csvTableState{
			selectedRow: -1,
			sortedDirty: true,
		}
		ms.csvTables[absPath] = st
	}

	if isJSONLFile(absPath) {
		// While the source is being edited, parse once the table is shown again.
		if !st.rawSource || !st.jsonlReady {
			a.ensureJSONLParsed(st, tab.doc.Buffer)
		}
	} else {
		st.ensureParsed(absPath, tab.doc.Buffer.String())
	}

	formatTag := "CSV"
	if st.isJSONL {
		formatTag = "JSONL"
	} else if st.delim == '\t' {
		formatTag = "TSV"
	}

	ui.Column(c.Key("csv-root:" + absPath)).Grow(1).FillWidth().Children(func() {
		// Header bar
		ui.Row(c).Height(34).Padding(0, 12).Gap(8).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, filepath.Base(tab.doc.RelPath)).FontSize(12.5).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
			ui.Row(c).Height(19).Padding(0, 6).Shrink(0).Center().Radius(4).Background(p.Hover).Children(func() {
				ui.Text(c, formatTag).FontSize(10).Bold().TextColor(p.Accent).SingleLine()
			})
			badge := fmt.Sprintf(a.tr("%d 行 · %d 列", "%d rows · %d cols"), len(st.rawRows), len(st.headers))
			ui.Row(c).Height(20).Padding(0, 8).Shrink(0).Center().Radius(4).Background(p.Hover).Children(func() {
				ui.Text(c, badge).FontSize(10.5).TextColor(p.TextMuted).FontFeatures("tnum").SingleLine()
			})
			if st.isJSONL && st.jsonlTruncated {
				ui.Text(c, a.tr("已截断", "Truncated")).FontSize(10.5).TextColor(p.Warning).Tooltip(st.parseWarn).SingleLine()
			} else if st.parseWarn != "" {
				ui.Text(c, a.tr("部分行已容错解析", "Parsed with recovery")).FontSize(10.5).TextColor(p.Warning).Tooltip(st.parseWarn).SingleLine()
			}
			ui.Box(c).Grow(1)
			if !st.rawSource {
				ui.SearchField(c.Key("csv-search:"+absPath), &st.filter).Width(170).
					Placeholder(a.tr("筛选单元格...", "Filter cells..."))
			}
			a.renderBuiltInPluginEditorBtn(c, p, absPath)
			if wincPillBtn(c, p, "csv-mode-table", a.tr("表格", "Table"), !st.rawSource) {
				st.rawSource = false
			}
			if wincPillBtn(c, p, "csv-mode-src", a.tr("源码", "Source"), st.rawSource) {
				st.rawSource = true
			}
		})

		if st.rawSource {
			a.editorPane(c, p, tab)
			return
		}

		if len(st.headers) == 0 {
			ui.Column(c).Grow(1).Center().Gap(6).Children(func() {
				if st.isJSONL && st.jsonlLoading {
					wincSpinner(c, 22, p.Accent)
					ui.Text(c, a.tr("正在解析 JSONL…", "Parsing JSONL…")).FontSize(12.5).TextColor(p.TextMuted)
					return
				}
				ui.Text(c, a.tr("空表格文件", "Empty table file")).FontSize(13).Bold().TextColor(p.Text)
				if st.parseWarn != "" {
					ui.Text(c, st.parseWarn).FontSize(11.5).TextColor(p.Error)
				}
				ui.Text(c, a.tr("切换到「源码」视图可编辑内容。", "Switch to Source view to edit this file.")).
					FontSize(11.5).TextColor(p.TextMuted)
			})
			return
		}

		st.ensureSorted()
		rows := st.sortedRows

		if st.selectedRow >= 0 && st.selectedRow < len(rows) {
			sep := ","
			if st.delim == '\t' || st.isJSONL {
				sep = "\t"
			}
			a.renderSelectedRowInspector(c, p, "csv-insp:"+absPath, st.headers, rows[st.selectedRow], sep)
		}

		cols := make([]ui.TableColumn, 0, len(st.headers)+1)
		cols = append(cols, ui.TableColumn{
			Title:    "#",
			ID:       "__row__",
			Width:    52,
			MinWidth: 40,
			MaxWidth: 84,
			Align:    ui.End,
			Fixed:    true,
		})
		for i, h := range st.headers {
			align := ui.Start
			if i < len(st.colNumeric) && st.colNumeric[i] {
				align = ui.End
			}
			w := float32(120)
			if i < len(st.colWidths) && st.colWidths[i] > 0 {
				w = st.colWidths[i]
			}
			cols = append(cols, ui.TableColumn{
				Title:    h,
				ID:       fmt.Sprintf("col-%d", i),
				Width:    w,
				MinWidth: 64,
				MaxWidth: 520,
				Align:    align,
				Sortable: true,
			})
		}

		services := c.Services()
		st.listState.Selected = &st.selectedRow
		st.listState.Sort = &st.sort
		st.listState.RowHeight = 26
		st.listState.Key = func(row int) any {
			if row >= 0 && row < len(rows) {
				return rows[row].origIdx
			}
			return row
		}
		st.listState.CellMenu = func(m *ui.Menu, row, col int) {
			if row < 0 || row >= len(rows) {
				return
			}
			if col > 0 && col-1 < len(rows[row].cells) {
				val := rows[row].cells[col-1]
				if m.Item(a.tr("复制单元格", "Copy Cell")).Chosen() {
					services.WriteClipboard(val)
					a.statusMsg = a.tr("已复制单元格内容", "Copied cell value")
				}
			}
			if m.Item(a.tr("复制整行", "Copy Row")).Chosen() {
				sep := ","
				if st.delim == '\t' {
					sep = "\t"
				}
				services.WriteClipboard(strings.Join(rows[row].cells, sep))
				a.statusMsg = a.tr("已复制整行数据", "Copied table row")
			}
		}

		tbl := ui.Table(c.Key("csv-table:"+absPath), &st.listState, cols, len(rows), func(row, col int) {
			if row < 0 || row >= len(rows) {
				return
			}
			if col == 0 {
				ui.Textf(c, "%d", rows[row].origIdx).FontSize(11).TextColor(p.TextDim).SingleLine()
				return
			}
			val := ""
			if col-1 < len(rows[row].cells) {
				val = rows[row].cells[col-1]
			}
			if val == "" {
				ui.Text(c, "—").FontSize(11.5).TextColor(p.TextDim).SingleLine()
				return
			}
			ui.Text(c, val).FontSize(11.5).TextColor(p.Text).SingleLine().Ellipsis("…")
		}).Grow(1).FillWidth().Label(filepath.Base(tab.doc.RelPath))

		if tbl.Changed() && st.sortedOrder != st.sort {
			st.sortedDirty = true
		}
	})
}

func contentHash64(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func detectCSVDelimiter(path, text string) rune {
	if strings.EqualFold(filepath.Ext(path), ".tsv") {
		return '\t'
	}
	for _, line := range strings.Split(text, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		tabs := strings.Count(trim, "\t")
		commas := strings.Count(trim, ",")
		if tabs > 0 && tabs > commas {
			return '\t'
		}
		break
	}
	return ','
}

func parseCSVNumber(s string) (float64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseCSVRecords(path, text string) (delim rune, headers []string, rows []csvRow, colWidths []float32, colNumeric []bool, warn string) {
	delim = detectCSVDelimiter(path, text)
	trimmed := strings.TrimPrefix(text, "\uFEFF") // strip UTF-8 BOM if present
	if strings.TrimSpace(trimmed) == "" {
		return delim, nil, nil, nil, nil, ""
	}

	r := csv.NewReader(strings.NewReader(trimmed))
	r.Comma = delim
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	var records [][]string
	var errCount int
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			if warn == "" {
				warn = err.Error()
			}
			errCount++
			if len(rec) > 0 {
				cp := make([]string, len(rec))
				copy(cp, rec)
				records = append(records, cp)
			}
			if errCount > 8 {
				break
			}
			continue
		}
		cp := make([]string, len(rec))
		copy(cp, rec)
		records = append(records, cp)
	}

	// Fallback line split if strict CSV reader yielded no usable rows on severely broken input.
	if len(records) == 0 && strings.TrimSpace(trimmed) != "" {
		sep := string(delim)
		for _, line := range strings.Split(trimmed, "\n") {
			line = strings.TrimRight(line, "\r")
			if line == "" {
				continue
			}
			records = append(records, strings.Split(line, sep))
		}
	}
	if len(records) == 0 {
		return delim, nil, nil, nil, nil, warn
	}

	maxCols := 0
	for _, rec := range records {
		if len(rec) > maxCols {
			maxCols = len(rec)
		}
	}
	if maxCols == 0 {
		return delim, nil, nil, nil, nil, warn
	}

	headers = make([]string, maxCols)
	for i := 0; i < maxCols; i++ {
		var h string
		if i < len(records[0]) {
			h = strings.TrimSpace(records[0][i])
		}
		if h == "" {
			h = fmt.Sprintf("Col %d", i+1)
		}
		headers[i] = h
	}

	rows = make([]csvRow, 0, max(0, len(records)-1))
	for i := 1; i < len(records); i++ {
		cells := make([]string, maxCols)
		copy(cells, records[i])
		rows = append(rows, csvRow{
			origIdx: i,
			cells:   cells,
		})
	}

	colWidths = make([]float32, maxCols)
	colNumeric = make([]bool, maxCols)
	sampleLimit := min(len(rows), 50)
	for col := 0; col < maxCols; col++ {
		maxRunes := utf8.RuneCountInString(headers[col])
		numCount := 0
		nonEmpty := 0
		for rIdx := 0; rIdx < sampleLimit; rIdx++ {
			cell := rows[rIdx].cells[col]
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
		w := float32(maxRunes)*7.8 + 30
		if w < 88 {
			w = 88
		}
		if w > 260 {
			w = 260
		}
		colWidths[col] = w
		colNumeric[col] = nonEmpty > 0 && numCount == nonEmpty
	}

	return delim, headers, rows, colWidths, colNumeric, warn
}

func (st *csvTableState) ensureParsed(path, text string) {
	h := contentHash64(text)
	if st.cachedLen == len(text) && st.cachedHash == h && (len(st.headers) > 0 || len(text) == 0) {
		return
	}
	st.isJSONL = false
	st.delim, st.headers, st.rawRows, st.colWidths, st.colNumeric, st.parseWarn = parseCSVRecords(path, text)
	st.cachedHash = h
	st.cachedLen = len(text)
	st.filteredRows = nil
	st.sortedDirty = true
}

// jsonlPreview is a JSONL buffer parsed into table rows.
type jsonlPreview struct {
	headers    []string
	rows       []csvRow
	colWidths  []float32
	colNumeric []bool
	warn       string
	truncated  bool
}

func parseJSONLPreview(text string) jsonlPreview {
	res, err := recoverPreview(func() (jsonlPreview, error) {
		sh, warn := previewParseJSONL(text)
		if sh == nil {
			return jsonlPreview{warn: warn}, nil
		}
		su := buildSheetUI(sh)
		return jsonlPreview{
			headers:    sh.Headers,
			rows:       su.rawRows,
			colWidths:  su.colWidths,
			colNumeric: su.colNumeric,
			warn:       warn,
			truncated:  sh.Truncated,
		}, nil
	})
	if err != nil {
		return jsonlPreview{warn: err.Error()}
	}
	return res
}

// ensureJSONLParsed parses a JSONL tab's buffer on a goroutine, once per
// version of the buffer: a frame costs a version check, not a hash of the
// whole text, and an empty or unparsable buffer is not parsed again each frame.
// The previous rows stay on screen while a newer version parses.
func (a *App) ensureJSONLParsed(st *csvTableState, buf *editor.Buffer) {
	st.isJSONL = true
	st.delim = ','
	key := weak.Make(buf)
	if st.jsonlLoading || (st.jsonlReady && st.jsonlBuf == key && st.jsonlVer == buf.Version()) {
		return
	}
	st.jsonlLoading = true
	snap := buf.Snapshot()
	headless := a.isHeadless()
	load := func() {
		res := parseJSONLPreview(snap.String())
		apply := func() {
			st.jsonlLoading = false
			st.jsonlReady = true
			st.jsonlBuf, st.jsonlVer = key, snap.Version()
			st.headers, st.rawRows = res.headers, res.rows
			st.colWidths, st.colNumeric = res.colWidths, res.colNumeric
			st.parseWarn, st.jsonlTruncated = res.warn, res.truncated
			st.filteredRows = nil
			st.sortedDirty = true
		}
		if headless {
			apply()
			return
		}
		a.postUI(apply)
	}
	if headless {
		load()
		return
	}
	go load()
}

func (st *csvTableState) ensureSorted() {
	if st.cachedFilter != st.filter || st.filteredRows == nil {
		st.filteredRows = filterCSVRows(st.rawRows, st.filter)
		st.cachedFilter = st.filter
		st.sortedDirty = true
	}
	if !st.sortedDirty && st.sortedOrder == st.sort && len(st.sortedRows) == len(st.filteredRows) {
		return
	}
	st.sortedRows = sortCSVRows(st.filteredRows, st.sort)
	st.sortedOrder = st.sort
	st.sortedDirty = false
}

func sortCSVRows(raw []csvRow, order ui.SortOrder) []csvRow {
	if order.Column == "" || !strings.HasPrefix(order.Column, "col-") {
		return raw
	}
	colIdx, err := strconv.Atoi(strings.TrimPrefix(order.Column, "col-"))
	if err != nil || colIdx < 0 {
		return raw
	}
	out := make([]csvRow, len(raw))
	copy(out, raw)
	sort.SliceStable(out, func(i, j int) bool {
		var aVal, bVal string
		if colIdx < len(out[i].cells) {
			aVal = out[i].cells[colIdx]
		}
		if colIdx < len(out[j].cells) {
			bVal = out[j].cells[colIdx]
		}
		cmp := compareCSVCell(aVal, bVal)
		if cmp == 0 {
			return out[i].origIdx < out[j].origIdx
		}
		if order.Descending {
			return cmp > 0
		}
		return cmp < 0
	})
	return out
}

func compareCSVCell(a, b string) int {
	aNum, aOK := parseCSVNumber(a)
	bNum, bOK := parseCSVNumber(b)
	if aOK && bOK {
		if aNum < bNum {
			return -1
		}
		if aNum > bNum {
			return 1
		}
		return 0
	}
	aLow, bLow := strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if aLow < bLow {
		return -1
	}
	if aLow > bLow {
		return 1
	}
	return strings.Compare(a, b)
}

type mdHeading struct {
	Level int
	Title string
	Slug  string
	Line  int // 1-based
}

func extractMarkdownHeadings(src string) []mdHeading {
	var out []mdHeading
	slugCount := map[string]int{}
	inFence := false
	lines := strings.Split(src, "\n")
	for i, raw := range lines {
		trim := strings.TrimSpace(raw)
		if strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || !strings.HasPrefix(trim, "#") {
			continue
		}
		lvl := 0
		for lvl < len(trim) && trim[lvl] == '#' {
			lvl++
		}
		if lvl < 1 || lvl > 4 || lvl >= len(trim) || trim[lvl] != ' ' {
			continue
		}
		title := strings.TrimSpace(strings.TrimRight(trim[lvl+1:], "# "))
		if title == "" {
			continue
		}
		slug := nextMarkdownHeadingSlug(title, slugCount)
		out = append(out, mdHeading{Level: lvl, Title: title, Slug: slug, Line: i + 1})
	}
	return out
}

func nextMarkdownHeadingSlug(title string, counts map[string]int) string {
	slug := markdownHeadingSlug(title)
	n := counts[slug]
	counts[slug]++
	if n > 0 {
		return fmt.Sprintf("%s-%d", slug, n)
	}
	return slug
}

func markdownHeadingSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r == ' ' || r == '-':
			b.WriteByte('-')
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r >= 0x80:
			b.WriteRune(r)
		}
	}
	return strings.Trim(b.String(), "-")
}

// markdownPreviewScroll renders GFM Markdown using MyGo's native ui/markdown
// widget with Winc theme integration, TOC outline sidebar, interactive task
// checkboxes, clickable inline code links, relative images, and smart links.
func (a *App) markdownPreviewScroll(c *ui.Context, p theme.Palette, text string) {
	absPath := ""
	if tab := a.currentTab(); tab != nil && tab.doc != nil {
		absPath = tab.doc.AbsPath
	}
	a.markdownPreviewView(c, p, text, absPath)
}

func (a *App) previewBaseDir(absPath string) string {
	if absPath != "" {
		return filepath.Dir(absPath)
	} else if a.eng != nil {
		return a.eng.RootDir()
	}
	return ""
}

func (a *App) markdownPreviewView(c *ui.Context, p theme.Palette, text, absPath string) {
	baseDir := a.previewBaseDir(absPath)
	ms := a.mediaState()
	opts := a.ensureMarkdownOptions(c.Services(), p, baseDir, absPath)
	if ms.mdDoc.source != text {
		ms.mdDoc = markdownDocument{source: text}
	}
	if isMermaidFile(absPath) {
		sc := ui.Scroll(c.Key("mermaid-scroll:" + absPath)).Grow(1).MinHeight(0).FillWidth().Clip()
		sc.Children(func() {
			ui.Column(c).FillWidth().Padding(14).Children(func() {
				origin := a.localDiagram(0, 0)
				origin.paneHeight = sc.LayoutBounds().H - 28
				a.diagramPanel(c, p, text, origin, nil)
			})
		})
		return
	}
	ms.mdDoc.index(opts.Extensions)
	comments := a.previewComments(absPath, text, opts.Extensions, ms.mdDoc.prose)
	opts.Block, opts.AnchorBlock, opts.InlineMath = a.docCommentBlock(p, comments), comments.anchorBlock, nil
	if comments != nil && len(comments.ranges) > 0 {
		opts.InlineMath = comments.spotObject(func() { a.postUI(func() {}) })
	}
	scrollKey := "md-preview-scroll"
	viewKey := "md-view"
	if absPath != "" {
		scrollKey += ":" + absPath
		viewKey += ":" + absPath
	}

	renderDoc := func() {
		sc := ui.Scroll(c.Key(scrollKey)).Grow(1).MinWidth(0).MinHeight(0).Clip().FillHeight()
		body := func() {
			over := ui.Column(c).FillWidth() // the origin of what floats over the document
			over.Children(func() {
				root := ms.mdDoc.view(c, viewKey, opts, sc.Bounds(), comments)
				if comments != nil {
					a.docCommentOverlay(c, p, comments, root, over, sc.Bounds(), opts)
				}
			})
		}
		sc.Children(func() {
			if a.cfg.MarkdownMaxWidth {
				ui.Row(c).FillWidth().Justify(ui.Center).Padding(22, 28).Children(func() {
					ui.Column(c).Grow(1).MaxWidth(780).MinWidth(0).Children(body)
				})
			} else {
				ui.Column(c).FillWidth().Padding(20, 28).Children(body)
			}
		})
	}

	// The document keeps its place in one row, so that opening a panel beside
	// it keeps it scrolled where it is.
	row := ui.Row(c.Key("md-preview:" + absPath)).Grow(1).MinHeight(0).FillWidth().AlignItems(ui.Stretch).Clip()
	width := row.LayoutBounds().W
	row.Children(func() {
		renderDoc()
		if comments != nil && comments.open {
			panel := ui.Column(c.Key("comment-list")).Width(commentListW).Shrink(0).FillHeight().MinHeight(0).Clip().
				Background(p.GroupBg).BorderWidth(0, 0, 0, 1).BorderColor(p.Border)
			if width > 0 && width < commentBesideW {
				panel.Absolute().Top(0).Bottom(0).Right(0).ZIndex(8).Width(min(commentListW, width-24)).Shadow(-6, 0, 18, 0, ui.RGBA(0, 0, 0, .28))
			}
			panel.Children(func() { a.docCommentList(c, p, comments, opts) })
			return
		}
		if ms.mdTOCOpen && isMarkdownFile(absPath) {
			a.markdownOutline(c, p, absPath, opts)
		}
	})
}

func (a *App) markdownOutline(c *ui.Context, p theme.Palette, absPath string, opts *markdown.Options) {
	headings := a.mediaState().mdDoc.outline()
	if len(headings) == 0 {
		return
	}
	ui.Column(c.Key("md-toc:"+absPath)).Width(216).Shrink(0).FillHeight().MinHeight(0).Clip().
		Background(p.GroupBg).BorderWidth(0, 0, 0, 1).BorderColor(p.Border).Children(func() {
		ui.Row(c).Height(30).Shrink(0).Padding(0, 12).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, a.tr("目录大纲", "Outline")).FontSize(11).Bold().TextColor(p.TextMuted)
		})
		ui.Scroll(c.Key("md-toc-scroll:" + absPath)).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
			ui.Column(c).Padding(6, 6).Gap(2).FillWidth().Children(func() {
				for hi, hd := range headings {
					hItem := hd
					padL := float32(8 + (hItem.Level-1)*10)
					row := ui.Row(c.Key(fmt.Sprintf("md-toc-item:%d:%s", hi, hItem.Slug))).
						Height(24).Padding(0, 8, 0, padL).AlignItems(ui.Center).Radius(theme.RadiusRow).
						Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
					if row.Hovered() {
						row.Background(p.Hover)
					}
					row.Children(func() {
						col := p.TextMuted
						fs := float32(11.5)
						if hItem.Level == 1 {
							col = p.Text
							fs = 12
						}
						txt := ui.Text(c, hItem.Title).FontSize(fs).TextColor(col).SingleLine().Ellipsis("…")
						if hItem.Level == 1 {
							txt.Bold()
						}
					})
					if row.Clicked() {
						opts.Anchor = "#" + hItem.Slug
						opts.AnchorVersion++
						if tab, ok := a.tabs[absPath]; ok && tab != nil && tab.editor != nil {
							tab.editor.GoTo(editor.Pos{Line: max(0, hItem.Line-1), Col: 0})
						}
					}
				}
			})
		})
	})
}

func (a *App) releaseMarkdownPreview(absPath string) {
	a.releaseDocComments(absPath)
	if asset := a.mediaCache[mediaUIStateKey]; asset != nil && asset.uiState != nil && asset.uiState.mdPath == absPath {
		asset.uiState.mdLinks = markdownLinkCache{}
		asset.uiState.mdDoc = markdownDocument{}
		asset.uiState.mdPath = ""
	}
}

func (a *App) ensureMarkdownOptions(services ui.Services, p theme.Palette, baseDir, absPath string) *markdown.Options {
	ms := a.mediaState()
	bodySize := float32(a.cfg.FontSize)
	if bodySize <= 0 {
		bodySize = 13.5
	}

	// Recreate Options when the base directory changes so cached relative images
	// never leak across Markdown documents in different folders.
	if ms.mdOpts == nil || ms.mdBaseDir != baseDir {
		opts := &markdown.Options{}
		opts.EnableFrontmatter()
		if baseDir != "" {
			opts.LoadImage = markdown.FileImages(baseDir)
		}
		ms.mdOpts = opts
		ms.mdBaseDir = baseDir
		ms.mdPaletteID = "" // force theme init
	}

	if ms.mdOpts.Theme == nil || ms.mdPaletteID != p.ID || ms.mdDark != p.Dark || ms.mdFontSize != bodySize {
		ms.mdOpts.Theme = buildMarkdownTheme(p, bodySize)
		a.bindMermaid(ms.mdOpts, p, true)
		ms.mdPaletteID = p.ID
		ms.mdDark = p.Dark
		ms.mdFontSize = bodySize
	}

	opts := ms.mdOpts
	opts.OnLink = func(rawURL string) {
		a.handleMarkdownLink(services, baseDir, opts, rawURL)
	}
	if ms.mdPath != absPath {
		ms.mdPath = absPath
		ms.mdLinks = markdownLinkCache{}
	}
	opts.CodeLink = a.markdownCodeLink(&ms.mdLinks, baseDir)
	if isMarkdownFile(absPath) {
		opts.OnTask = func(line int, checked bool) {
			a.toggleMarkdownTaskLine(absPath, line, checked)
		}
	} else {
		opts.OnTask = nil
	}
	return opts
}

func (a *App) toggleMarkdownTaskLine(absPath string, line1Based int, checked bool) {
	tab, ok := a.tabs[absPath]
	if !ok || tab == nil || tab.doc == nil || line1Based < 1 || a.warnExternalReadOnly(tab.doc) {
		return
	}
	lineIdx := line1Based - 1
	if lineIdx >= tab.doc.Buffer.LineCount() {
		return
	}
	lineText := tab.doc.Buffer.Line(lineIdx)
	var oldMark, newMark string
	if checked {
		oldMark, newMark = "[ ]", "[x]"
	} else {
		oldMark, newMark = "[x]", "[ ]"
		if !strings.Contains(lineText, oldMark) {
			oldMark = "[X]"
		}
	}
	idx := strings.Index(lineText, oldMark)
	if idx < 0 {
		return
	}
	start := tab.doc.Buffer.Offset(editor.Pos{Line: lineIdx, Col: idx})
	tab.doc.Buffer.EditRemote(editor.Edit{Start: start, End: start + len(oldMark), Text: newMark})
	a.scheduleLSPSync(tab.doc)
}

func buildMarkdownTheme(p theme.Palette, fontSize float32) *markdown.Theme {
	return &markdown.Theme{
		FontSize:            fontSize,
		Text:                p.Text,
		Muted:               p.TextMuted,
		Link:                p.Accent,
		Strong:              p.Text,
		Code:                p.SynText,
		CodeBackground:      p.GroupBg,
		QuoteBar:            p.Accent,
		QuoteText:           p.TextMuted,
		Rule:                p.Border,
		CodeBlockBackground: p.GroupBg,
		CodeBlockBorder:     p.Border,
		CodeBlockRadius:     theme.RadiusTab,
		CodeColors:          p.BuildEditorTheme(),
		TableBorder:         p.Border,
		TableHeader:         p.GroupBg,
		TableStripe:         p.Hover.Alpha(0.45),
		Checkbox:            p.Accent,
	}
}

func (a *App) handleMarkdownLink(services ui.Services, baseDir string, opts *markdown.Options, rawURL string) {
	dest := strings.TrimSpace(rawURL)
	if dest == "" {
		return
	}
	if strings.HasPrefix(dest, "#") {
		if opts != nil {
			opts.Anchor = dest
			opts.AnchorVersion++
		}
		return
	}

	lower := strings.ToLower(dest)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto:") {
		services.OpenURL(dest)
		return
	}
	// Reject other non-file schemes such as javascript:.
	if idx := strings.Index(dest, ":"); idx > 1 && !strings.HasPrefix(lower, "file:") {
		scheme := dest[:idx]
		if !strings.ContainsAny(scheme, "/\\.") && !isDigitsOnly(dest[idx+1:]) {
			// Check whether it's path:line:col before rejecting as scheme.
			if _, _, ok := splitTrailingLineCol(dest); !ok {
				return
			}
		}
	}

	targetPath, line, col := parseLocalFileLink(dest)
	if targetPath == "" {
		return
	}
	resolved := a.resolveMarkdownTarget(baseDir, targetPath)
	if resolved == "" {
		a.statusMsg = fmt.Sprintf(a.tr("未找到链接文件: %s", "Linked file not found: %s"), targetPath)
		return
	}
	a.pushHistory()
	a.navigateTo(resolved, line, col)
	a.statusMsg = fmt.Sprintf(a.tr("已打开 %s", "Opened %s"), filepath.Base(resolved))
}

func (a *App) resolveMarkdownTarget(baseDir, targetPath string) string {
	candidates := make([]string, 0, 3)
	if filepath.IsAbs(targetPath) {
		candidates = append(candidates, filepath.Clean(targetPath))
	} else {
		if baseDir != "" {
			candidates = append(candidates, filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(targetPath))))
		}
		if a.eng != nil {
			for _, r := range a.eng.WorkspaceRoots() {
				if r.Dir != "" {
					candidates = append(candidates, filepath.Clean(filepath.Join(r.Dir, filepath.FromSlash(targetPath))))
				}
			}
		}
	}
	for _, cand := range candidates {
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	if ws := a.resolveWorkspaceFile(targetPath); ws != "" {
		return ws
	}
	return ""
}

func parseLocalFileLink(raw string) (path string, line, col int) {
	line, col = 1, 1
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			// gopls links to declarations with a 1-based #line,column.
			if row, column, ok := strings.Cut(u.Fragment, ","); ok {
				l, lerr := strconv.Atoi(row)
				c, cerr := strconv.Atoi(column)
				if lerr == nil && cerr == nil && l > 0 && c > 0 {
					return lsp.URIToPath(s), l, c
				}
			}
			s = u.Path
		} else {
			s = strings.TrimPrefix(s, "file://")
		}
	} else if strings.HasPrefix(strings.ToLower(s), "file:") {
		s = strings.TrimPrefix(s, "file:")
	}

	// Strip optional #L12 or #fragment suffix.
	if hash := strings.IndexByte(s, '#'); hash >= 0 {
		frag := s[hash+1:]
		s = s[:hash]
		if strings.HasPrefix(frag, "L") || strings.HasPrefix(frag, "l") {
			if n, err := strconv.Atoi(strings.SplitN(frag[1:], "-", 2)[0]); err == nil && n > 0 {
				line = n
			}
		}
	}
	// Strip optional ?query suffix.
	if q := strings.IndexByte(s, '?'); q >= 0 {
		s = s[:q]
	}

	if unescaped, err := url.PathUnescape(s); err == nil {
		s = unescaped
	}

	if p, l, c, ok := splitPathLineCol(s); ok {
		s = p
		if l > 0 {
			line = l
		}
		if c > 0 {
			col = c
		}
	}
	return s, line, col
}

func splitTrailingLineCol(s string) (line, col int, ok bool) {
	_, l, c, ok := splitPathLineCol(s)
	return l, c, ok
}

func splitPathLineCol(s string) (path string, line, col int, ok bool) {
	idx := strings.LastIndexByte(s, ':')
	if idx <= 1 || idx >= len(s)-1 {
		return s, 0, 0, false
	}
	lastNum, err := strconv.Atoi(s[idx+1:])
	if err != nil || lastNum <= 0 {
		return s, 0, 0, false
	}
	head := s[:idx]
	// Check for optional path:line:col form.
	if idx2 := strings.LastIndexByte(head, ':'); idx2 > 1 && idx2 < len(head)-1 {
		if prevNum, err2 := strconv.Atoi(head[idx2+1:]); err2 == nil && prevNum > 0 {
			return head[:idx2], prevNum, lastNum, true
		}
	}
	return head, lastNum, 1, true
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
