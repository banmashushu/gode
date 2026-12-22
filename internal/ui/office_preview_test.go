package ui

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
)

func makeZipBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestOfficeFormatsXLSXDOCXJSONLPDFAndMarkdownTOC(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	xlsxBytes := makeZipBytes(t, map[string]string{
		"xl/workbook.xml": `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets>
    <sheet name="对账汇总" sheetId="1" r:id="rId1"/>
    <sheet name="异常明细" sheetId="2" r:id="rId2"/>
  </sheets>
</workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Target="worksheets/sheet1.xml"/>
  <Relationship Id="rId2" Target="worksheets/sheet2.xml"/>
</Relationships>`,
		"xl/worksheets/sheet1.xml": `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1"><c r="A1" t="inlineStr"><is><t>员工</t></is></c><c r="B1" t="inlineStr"><is><t>差额</t></is></c></row>
    <row r="2"><c r="A2" t="inlineStr"><is><t>张三</t></is></c><c r="B2"><v>12.5</v></c></row>
    <row r="3"><c r="A3" t="inlineStr"><is><t>李四</t></is></c><c r="B3"><v>0</v></c></row>
  </sheetData>
</worksheet>`,
		"xl/worksheets/sheet2.xml": `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1"><c r="A1" t="inlineStr"><is><t>订单号</t></is></c><c r="B1" t="inlineStr"><is><t>原因</t></is></c></row>
    <row r="2"><c r="A2" t="inlineStr"><is><t>ORD-9001</t></is></c><c r="B2" t="inlineStr"><is><t>跨时区班次</t></is></c></row>
  </sheetData>
</worksheet>`,
	})

	docxBytes := makeZipBytes(t, map[string]string{
		"word/document.xml": `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>架构设计方案</w:t></w:r></w:p>
    <w:p><w:r><w:t>原生解析 Word 文档段落与表格。</w:t></w:r></w:p>
  </w:body>
</w:document>`,
	})

	pdfBytes := []byte("%PDF-1.4\n" +
		"1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n" +
		"2 0 obj << /Type /Pages /Kids [3 0 R] /Count 1 >> endobj\n" +
		"3 0 obj << /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] >> endobj\n" +
		"xref\n0 4\n0000000000 65535 f \n0000000009 00000 n \n0000000058 00000 n \n0000000115 00000 n \n" +
		"trailer << /Size 4 /Root 1 0 R >>\nstartxref\n183\n%%EOF\n")

	jsonlBytes := []byte("{\"event\":\"sync\",\"status\":\"ok\",\"count\":42}\n{\"event\":\"diff\",\"status\":\"warn\",\"count\":3}\n")

	mdBytes := []byte("# 项目手册\n\n## 任务清单\n\n- [ ] 支持 Excel\n- [x] 支持 Markdown\n")

	app, ws := newMediaTestApp(t, map[string][]byte{
		"report.xlsx": xlsxBytes,
		"spec.docx":   docxBytes,
		"doc.pdf":     pdfBytes,
		"logs.jsonl":  jsonlBytes,
		"README.md":   mdBytes,
	})

	tt := ui.NewTester(app.view, 1360, 860)

	// 1. XLSX multi-sheet viewer renders sheet 1, switches to sheet 2, and filters cells.
	xlsxAbs := filepath.Clean(filepath.Join(ws, "report.xlsx"))
	app.openFileTab(xlsxAbs)
	tt.Frame()
	tt.Frame()
	for _, want := range []string{"XLSX", "对账汇总", "异常明细", "张三", "12.5"} {
		if !tt.HasText(want) {
			t.Fatalf("expected XLSX preview to show %q; texts=%q", want, tt.Texts())
		}
	}
	if err := tt.Click("异常明细"); err != nil {
		t.Fatalf("Click second worksheet tab: %v", err)
	}
	tt.Frame()
	for _, want := range []string{"ORD-9001", "跨时区班次"} {
		if !tt.HasText(want) {
			t.Fatalf("expected second XLSX sheet to show %q; texts=%q", want, tt.Texts())
		}
	}

	// 2. DOCX viewer renders headings and paragraphs natively.
	docxAbs := filepath.Clean(filepath.Join(ws, "spec.docx"))
	app.openFileTab(docxAbs)
	tt.Frame()
	tt.Frame()
	for _, want := range []string{"DOCX", "架构设计方案", "原生解析 Word 文档段落与表格。"} {
		if !tt.HasText(want) {
			t.Fatalf("expected DOCX preview to show %q; texts=%q", want, tt.Texts())
		}
	}

	// 3. JSONL viewer renders tabular columns and rows.
	jsonlAbs := filepath.Clean(filepath.Join(ws, "logs.jsonl"))
	app.openFileTab(jsonlAbs)
	tt.Frame()
	tt.Frame()
	for _, want := range []string{"JSONL", "event", "sync", "42"} {
		if !tt.HasText(want) {
			t.Fatalf("expected JSONL table preview to show %q; texts=%q", want, tt.Texts())
		}
	}

	// 4. PDF viewer inspects page count and renders cleanly without panics.
	pdfAbs := filepath.Clean(filepath.Join(ws, "doc.pdf"))
	app.openFileTab(pdfAbs)
	tt.Frame()
	tt.Frame()
	if !tt.HasText("PDF") {
		t.Fatalf("expected PDF badge in PDF preview; texts=%q", tt.Texts())
	}

	// 5. Markdown defaults to rendered Preview mode, shows TOC outline, and toggles task checkbox in buffer!
	mdAbs := filepath.Clean(filepath.Join(ws, "README.md"))
	app.openFileTab(mdAbs)
	tt.Frame()
	if app.mdPreviewMode != 1 {
		t.Fatalf("expected Markdown default preview mode=1, got %d", app.mdPreviewMode)
	}
	if !tt.HasText("项目手册") || !tt.HasText("支持 Excel") {
		t.Fatalf("expected default Markdown preview to render headings & tasks; texts=%q", tt.Texts())
	}
	// Open TOC outline sidebar
	app.mediaState().mdTOCOpen = true
	tt.Frame()
	if !tt.HasText("目录大纲") || !tt.HasText("任务清单") {
		t.Fatalf("expected Markdown TOC outline to render; texts=%q", tt.Texts())
	}
	// Interactive checkbox toggle updates live Markdown buffer cleanly
	app.toggleMarkdownTaskLine(mdAbs, 5, true)
	gotBuf := app.tabs[mdAbs].doc.Buffer.String()
	if !strings.Contains(gotBuf, "- [x] 支持 Excel") {
		t.Fatalf("expected toggleMarkdownTaskLine to check line 5, got:\n%s", gotBuf)
	}
	// 6. Long Markdown with TOC open must keep Markdown header pinned below top bar (never squashed/overlapped!)
	var longMD strings.Builder
	longMD.WriteString("# Long Doc\n\n")
	for i := 1; i <= 45; i++ {
		longMD.WriteString("## Section Heading\n\n- Line item one with `code/path.go`\n- Line item two\n\n")
	}
	longPath := filepath.Clean(filepath.Join(ws, "long.md"))
	if err := os.WriteFile(longPath, []byte(longMD.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	app.openFileTab(longPath)
	app.mediaState().mdTOCOpen = true
	tt.Frame()
	if hdr, ok := tt.Find("Markdown"); !ok {
		t.Fatalf("expected Markdown header badge visible for long.md")
	} else if hdr.Y < 38 || hdr.H < 10 {
		t.Fatalf("expected Markdown header pinned intact below top bar (Y>=38, H>=10), got rect=%+v", hdr)
	}
	// Ensure real temp file path isn't corrupted before explicit save
	if _, err := os.Stat(mdAbs); err != nil {
		t.Fatal(err)
	}
}
