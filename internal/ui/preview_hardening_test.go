package ui

import (
	"errors"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/docfmt"
)

func TestBuildSheetUIKeepsSheetRowsSparse(t *testing.T) {
	t.Parallel()
	sh := &docfmt.SpreadsheetSheet{
		Headers: []string{"a", "b", "c"},
		Rows:    [][]string{{"1"}, {"x", "y", "z"}},
	}
	su := buildSheetUI(sh)
	if len(su.rawRows) != 2 || len(su.colWidths) != 3 || len(su.colNumeric) != 3 {
		t.Fatalf("unexpected sheet UI shape: rows=%d widths=%d", len(su.rawRows), len(su.colWidths))
	}
	if got := len(su.rawRows[0].cells); got != 1 {
		t.Fatalf("expected the sparse row to stay 1 cell wide (padding is lazy), got %d", got)
	}
	if &su.rawRows[1].cells[0] != &sh.Rows[1][0] {
		t.Fatalf("expected the table rows to share the parsed rows instead of copying them")
	}
}

func TestXLSXPreviewShowsNoticeWhenWorkbookBudgetTruncates(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("zh-Hans")

	var sheet strings.Builder
	sheet.WriteString(`<worksheet><sheetData>`)
	for r := 1; r <= 15000; r++ {
		fmt.Fprintf(&sheet, `<row><c r="IV%d"><v>%d</v></c></row>`, r, r)
	}
	sheet.WriteString(`</sheetData></worksheet>`)
	xlsx := makeZipBytes(t, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Wide" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   sheet.String(),
	})
	app, ws := newMediaTestApp(t, map[string][]byte{"wide.xlsx": xlsx})
	tt := ui.NewTester(app.view, 1360, 860)
	app.openFileTab(filepath.Clean(filepath.Join(ws, "wide.xlsx")))
	tt.Frame()
	tt.Frame()
	if !tt.HasText("已截断") {
		t.Fatalf("expected a visible truncation notice; texts=%q", tt.Texts())
	}
}

type fakePDFPages struct {
	renders *int
	err     error
}

func (f *fakePDFPages) RenderPage(int, float64) (*image.RGBA, error) {
	*f.renders++
	return nil, f.err
}

func (f *fakePDFPages) Close() {}

func TestPDFPageFailureIsCachedUntilFileChanges(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "bad.pdf")
	if err := os.WriteFile(p, []byte("%PDF-1.4 broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &App{}
	renders := 0
	a.mediaState().pdfRender = docfmt.NewPDFRenderer(func(string) (docfmt.PDFPageSource, error) {
		return &fakePDFPages{renders: &renders, err: errors.New("PDF page 2 unavailable")}, nil
	})
	st := a.ensurePDFState(p)
	for i := 0; i < 3; i++ {
		bm, rendering, perr := a.ensurePDFPageBitmap(p, st, 2, 2.0)
		if bm != nil || rendering || !strings.Contains(perr, "page 2 unavailable") {
			t.Fatalf("frame %d: expected the cached failure, got bm=%v rendering=%v err=%q", i, bm != nil, rendering, perr)
		}
	}
	if renders != 1 {
		t.Fatalf("expected a failing page to be rendered once, rendered %d times", renders)
	}

	// A new version of the file is worth another try.
	if err := os.WriteFile(p, []byte("%PDF-1.4 broken, but rewritten"), 0o644); err != nil {
		t.Fatal(err)
	}
	st = a.ensurePDFState(p)
	_, _, _ = a.ensurePDFPageBitmap(p, st, 2, 2.0)
	if renders != 2 {
		t.Fatalf("expected one retry after the file changed, rendered %d times", renders)
	}
}

func TestDOCXPreviewNeverUsesImageLoadingMarkdownOptions(t *testing.T) {
	t.Parallel()
	docx := makeZipBytes(t, map[string]string{
		"word/document.xml": `<document><body>
<p><r><t>![x](//attacker.example/share/x.png)</t></r></p>
<p><r><t>hello docx</t></r></p>
</body></document>`,
	})
	app, ws := newMediaTestApp(t, map[string][]byte{"inj.docx": docx})
	tt := ui.NewTester(app.view, 1200, 800)
	docxPath := filepath.Clean(filepath.Join(ws, "inj.docx"))
	app.openFileTab(docxPath)
	tt.Frame()
	tt.Frame()
	if !tt.HasText("hello docx") || !tt.HasText("![x](//attacker.example/share/x.png)") {
		t.Fatalf("expected DOCX text rendered literally; texts=%q", tt.Texts())
	}
	ms := app.mediaState()
	if ms.mdOpts != nil && ms.mdOpts.LoadImage != nil {
		t.Fatalf("DOCX preview must not render through Markdown options that load images")
	}
	if st := ms.docxDocs[docxPath]; st == nil || st.mdOpts == nil || st.mdOpts.LoadImage != nil {
		t.Fatalf("expected DOCX-specific Markdown options without an image loader")
	}
}

func TestJSONLPreviewParsesOncePerBufferVersion(t *testing.T) {
	calls := 0
	orig := previewParseJSONL
	t.Cleanup(func() { previewParseJSONL = orig })
	previewParseJSONL = func(text string) (*docfmt.SpreadsheetSheet, string) {
		calls++
		return orig(text)
	}

	app, ws := newMediaTestApp(t, map[string][]byte{"blank.jsonl": []byte("\n   \n")})
	tt := ui.NewTester(app.view, 1200, 800)
	blank := filepath.Clean(filepath.Join(ws, "blank.jsonl"))
	app.openFileTab(blank)
	for i := 0; i < 4; i++ {
		tt.Frame()
	}
	if calls != 1 {
		t.Fatalf("expected one parse while the buffer is unchanged, got %d", calls)
	}

	app.tabs[blank].doc.Buffer.Set(`{"k":"v"}` + "\n")
	tt.Frame()
	tt.Frame()
	if calls != 2 {
		t.Fatalf("expected an edit to parse once more, got %d parses", calls)
	}
	if st := app.mediaState().csvTables[blank]; st == nil || len(st.headers) != 1 || st.headers[0] != "k" {
		t.Fatalf("expected the edited JSONL to be shown, state=%+v", st)
	}
}

func TestPreviewLoadersTurnParserPanicsIntoErrors(t *testing.T) {
	origX, origD, origP, origJ := previewParseXLSX, previewParseDOCX, previewInspectPDF, previewParseJSONL
	t.Cleanup(func() {
		previewParseXLSX, previewParseDOCX, previewInspectPDF, previewParseJSONL = origX, origD, origP, origJ
	})
	previewParseXLSX = func(string) (*docfmt.SpreadsheetWorkbook, error) { panic("xlsx boom") }
	previewParseDOCX = func(string) (*docfmt.DocxDocument, error) { panic("docx boom") }
	previewInspectPDF = func(string) (docfmt.PDFInfo, error) { panic("pdf boom") }
	previewParseJSONL = func(string) (*docfmt.SpreadsheetSheet, string) { panic("jsonl boom") }

	app, ws := newMediaTestApp(t, map[string][]byte{
		"a.xlsx":  []byte("x"),
		"a.docx":  []byte("x"),
		"a.pdf":   []byte("x"),
		"a.jsonl": []byte(`{"a":1}` + "\n"),
	})
	tt := ui.NewTester(app.view, 1200, 800)
	for _, tc := range []struct{ file, want string }{
		{"a.xlsx", "xlsx boom"},
		{"a.docx", "docx boom"},
		{"a.pdf", "pdf boom"},
		{"a.jsonl", "jsonl boom"},
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("%s: parser panic escaped the preview: %v", tc.file, r)
				}
			}()
			app.openFileTab(filepath.Clean(filepath.Join(ws, tc.file)))
			tt.Frame()
			tt.Frame()
		}()
		if !tt.HasText(tc.want) {
			t.Fatalf("%s: expected the parser failure %q shown; texts=%q", tc.file, tc.want, tt.Texts())
		}
	}
}
