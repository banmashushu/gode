package ui

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	gp "gode/pkg/godeplugin"
)

func TestGridClipboardPreservesQuotedCells(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		clip       string
		rows, cols int
		values     []string
	}{
		{"a\tb\r\nc\t\r\n", 2, 2, []string{"a", "b", "c", ""}},
		{"\"a\tb\"\t\"c\"\"d\"\n\"a\r\nb\"\t=SUM(A1)", 2, 2, []string{"a\tb", "c\"d", "a\r\nb", "=SUM(A1)"}},
		{"009\r\n\r\n02\n", 3, 1, []string{"009", "", "02"}},
		{"\t\t", 1, 3, []string{"", "", ""}},
		{"", 1, 1, []string{""}},
	} {
		rows, cols, values, err := parseGridClipboard(tc.clip)
		if err != nil || rows != tc.rows || cols != tc.cols || !slices.Equal(values, tc.values) {
			t.Fatalf("%q => %dx%d %q %v", tc.clip, rows, cols, values, err)
		}
		reencoded, err := encodeGridClipboard(values, cols)
		if err != nil {
			t.Fatal(err)
		}
		r, c, again, err := parseGridClipboard(reencoded)
		if err != nil || r != rows || c != cols || !slices.Equal(again, values) {
			t.Fatalf("lossy clipboard %q => %q", reencoded, again)
		}
	}
	for _, bad := range []string{"a\tb\nc", "\"never closed", strings.Repeat("x", gp.MaxGridPageBytes+1), strings.Repeat("x\t", gp.MaxGridEdits), "nul\x00"} {
		if _, _, _, err := parseGridClipboard(bad); err == nil {
			t.Fatalf("accepted invalid clipboard length %d", len(bad))
		}
	}
}

func TestGridClipboardAtomicPasteCrossesPagesAndUsesStableIDs(t *testing.T) {
	t.Parallel()
	h := newPageHarness(t, func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		if q.Rows > 100 {
			return gp.RangeResult{}, &gp.RPCError{Code: gp.CodeLimit, Message: "shrink"}
		}
		return fixturePage(q, 1000, 150), nil
	})
	h.s.Viewport(0, 0, 15, 10)
	h.drain(t)
	var batch gp.GridEditPayload
	var copied string
	finished := 0
	h.g.finish = func(id string, write bool, data []byte, err error) {
		finished++
		if err != nil {
			t.Errorf("completion: %v", err)
			return
		}
		if id != "data" {
			t.Fatal(id)
		}
		if write {
			if err = json.Unmarshal(data, &batch); err != nil {
				t.Fatal(err)
			}
		} else {
			copied = string(data)
		}
	}
	if err := h.s.Paste(63, 15, "0001\t=1+1\r\n3\t\"four\nlines\""); err != nil {
		t.Fatal(err)
	}
	h.drain(t)
	if finished != 1 || len(batch.Edits) != 4 || batch.Edits[0] != (gp.GridEdit{RowID: "r937", ColumnID: "c15", Kind: "text", Value: "0001"}) ||
		batch.Edits[1].Kind != "text" || batch.Edits[1].Value != "=1+1" || batch.Edits[3].RowID != "r936" || batch.Edits[3].ColumnID != "c16" || batch.Edits[3].Value != "four\nlines" {
		t.Fatalf("transaction: %+v", batch)
	}
	if err := h.s.Copy(63, 15, 2, 2); err != nil {
		t.Fatal(err)
	}
	h.drain(t)
	if copied != "63/c15\t63/c16\n64/c15\t64/c16" {
		t.Fatalf("clipboard %q", copied)
	}
	if err := h.s.Clear(0, 0, 400, 25); err != nil {
		t.Fatal(err)
	}
	h.drain(t)
	if len(batch.Edits) != 10000 || batch.Edits[9999].Kind != "blank" || finished != 3 {
		t.Fatalf("batch length %d finished=%d", len(batch.Edits), finished)
	}
	if err := h.s.Clear(0, 0, 401, 25); err == nil {
		t.Fatal("accepted too many cells")
	}
	if err := h.s.Paste(999, 149, "1\t2"); err == nil {
		t.Fatal("out-of-range paste was partially accepted")
	}
	h.s.writable = false
	if err := h.s.Paste(1, 1, "x"); err == nil {
		t.Fatal("read-only paste")
	}
}

func TestGridClipboardRejectsPartialOrInconsistentBatch(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"locked", "changed", "reused", "error"} {
		t.Run(mode, func(t *testing.T) {
			h := newPageHarness(t, func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
				p := fixturePage(q, 700, 100)
				if q.Row >= gridPageRows {
					switch mode {
					case "locked":
						p.Rows[0].Cells[0].ReadOnly = true
					case "changed":
						p.TotalRows++
					case "reused":
						p.Rows[0].ID = "r700"
					case "error":
						return gp.RangeResult{}, errors.New("page failed")
					}
				}
				return p, nil
			})
			h.s.Viewport(0, 0, 4, 4)
			h.drain(t)
			calls := 0
			h.g.finish = func(_ string, _ bool, data []byte, err error) {
				calls++
				if err == nil || data != nil {
					t.Fatal("partial edits escaped")
				}
			}
			if err := h.s.Clear(0, 0, 201, 2); err != nil {
				t.Fatal(err)
			}
			h.drain(t)
			if calls != 1 || h.s.Problem() == nil {
				t.Fatal("no visible failure")
			}
		})
	}
}

func TestGridClipboardRejectsIDFromOutsideSelection(t *testing.T) {
	t.Parallel()
	for _, axis := range []string{"row", "column"} {
		t.Run(axis, func(t *testing.T) {
			h := newPageHarness(t, func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
				page := fixturePage(q, 100, 50)
				if axis == "row" && q.Row >= gridPageRows {
					page.Rows[0].ID = "r100"
				} // row zero, not in selection
				if axis == "column" && q.Col >= gridPageCols {
					page.Columns[0].ID = "c0"
					for i := range page.Rows {
						page.Rows[i].Cells[0].ColumnID = "c0"
					}
				}
				return page, nil
			})
			h.s.Viewport(0, 0, 5, 3)
			h.drain(t)
			finished := false
			h.g.finish = func(_ string, _ bool, data []byte, err error) {
				finished = true
				if data != nil || err == nil {
					t.Fatal("page remapped edit outside selection")
				}
			}
			text := "1\t2"
			if axis == "row" {
				text = "1\n2"
			}
			if err := h.s.Paste(gridPageRows-1, gridPageCols-1, text); err != nil {
				t.Fatal(err)
			}
			h.drain(t)
			if !finished {
				t.Fatal("no result")
			}
		})
	}
}

func TestGridClipboardPreservesSingleBlank(t *testing.T) {
	t.Parallel()
	clip, err := encodeGridClipboard([]string{""}, 1)
	if err != nil || clip == "" {
		t.Fatalf("blank cell became an empty system clipboard: %v", err)
	}
	r, c, v, err := parseGridClipboard(clip)
	if err != nil || r != 1 || c != 1 || len(v) != 1 || v[0] != "" {
		t.Fatal("single blank not recoverable")
	}
}
