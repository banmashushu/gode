package ui

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	gp "gode/pkg/godeplugin"
)

type pageHarness struct {
	g       *gridPager
	s       *gridSource
	updates chan func()
}

func fixturePage(q gp.RangeRequest, rows, cols int) gp.RangeResult {
	p := gp.RangeResult{SessionID: q.SessionID, ViewID: q.ViewID, NodeID: q.NodeID, Revision: q.Revision, ViewVersion: q.ViewVersion, TotalRows: rows, TotalCols: cols, Columns: []gp.GridColumn{}, Rows: []gp.GridRow{}}
	for j := q.Col; j < min(cols, q.Col+q.Cols); j++ {
		p.Columns = append(p.Columns, gp.GridColumn{ID: fmt.Sprintf("c%d", j), Title: fmt.Sprint(j)})
	}
	for i := q.Row; i < min(rows, q.Row+q.Rows); i++ {
		row := gp.GridRow{ID: fmt.Sprintf("r%d", rows-i), Cells: []gp.GridCell{}}
		for _, col := range p.Columns {
			row.Cells = append(row.Cells, gp.GridCell{ColumnID: col.ID, Kind: "text", Value: fmt.Sprintf("%d/%s", i, col.ID)})
		}
		p.Rows = append(p.Rows, row)
	}
	return p
}

func newPageHarness(t *testing.T, query gridQuery) *pageHarness {
	t.Helper()
	h := &pageHarness{updates: make(chan func(), 128)}
	h.g = &gridPager{ctx: t.Context(), view: "left", revision: 7, version: 1, query: query, post: func(f func()) { h.updates <- f }}
	h.s = h.g.source("data")
	h.s.writable = true
	t.Cleanup(h.g.close)
	return h
}

func (h *pageHarness) drain(t *testing.T) {
	t.Helper()
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	for len(h.g.reads) > 0 || h.g.batch != nil {
		select {
		case f := <-h.updates:
			f()
		case <-timer.C:
			t.Fatalf("stuck request queue, %d pending", len(h.g.reads))
		}
	}
}

func TestGridPagerViewportCacheAndVersions(t *testing.T) {
	t.Parallel()
	h := newPageHarness(t, func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		return fixturePage(q, 100000, 100), nil
	})
	s := h.s
	s.Viewport(0, 0, 14, 5)
	h.drain(t)
	if r, c, ready := s.Size(); !ready || r != 100000 || c != 100 {
		t.Fatalf("unexpected shape %d,%d", r, c)
	}
	for i := range 40 {
		s.Viewport(i, 0, 14, 5)
	}
	if h.g.started != 1 {
		t.Fatalf("queries for unchanged page: %d", h.g.started)
	}
	for i := range 22 {
		s.Viewport(63+i*200, 14, 28, 8)
		h.drain(t)
		if len(s.pages) > gridCacheLimit || h.g.peak > 2 {
			t.Fatalf("unexpected cache %d peak %d", len(s.pages), h.g.peak)
		}
		r, cell, ok := s.Cell(63+i*200, 18)
		if !ok || r != fmt.Sprint("r", 100000-63-i*200) || cell.ColumnID != "c18" {
			t.Fatalf("missing viewport cell %q %+v %v", r, cell, ok)
		}
	}
	if _, _, ok := s.Cell(0, 0); ok {
		t.Fatal("unbounded cache")
	}
	h.g.setVersion(8, 1)
	if _, _, ok := s.Cell(63+21*200, 18); ok {
		t.Fatal("old revision still visible")
	}
	s.Viewport(0, 0, 10, 2)
	h.drain(t)
	if _, _, ok := s.Cell(0, 0); !ok {
		t.Fatal("failed to fetch new mapping")
	}
	h.g.setVersion(8, 2)
	if _, _, ok := s.Cell(0, 0); ok {
		t.Fatal("old mapping still visible")
	}
}

func TestGridPagerFastScrollCancelsAndRejectsLateReplies(t *testing.T) {
	t.Parallel()
	waiting := make(chan int, 2)
	continueRead := make(chan struct{})
	h := newPageHarness(t, func(ctx context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		if q.Row < 100 {
			waiting <- q.Row
			<-ctx.Done()
			<-continueRead
		}
		return fixturePage(q, 10000, 20), nil
	})
	h.s.Viewport(0, 0, 15, 10)
	<-waiting
	h.s.Viewport(400, 0, 15, 10)
	h.s.Viewport(800, 0, 15, 10)
	close(continueRead)
	h.drain(t)
	if _, _, ok := h.s.Cell(0, 0); ok {
		t.Fatal("late page resurrected")
	}
	if _, _, ok := h.s.Cell(800, 5); !ok {
		t.Fatalf("missing final view: %v", h.s.Problem())
	}
	if h.g.peak > 2 || h.g.canceled == 0 {
		t.Fatalf("peak %d canceled %d", h.g.peak, h.g.canceled)
	}
}

func TestGridPagerAdaptivePageAndPermanentError(t *testing.T) {
	t.Parallel()
	h := newPageHarness(t, func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		if q.Rows*q.Cols > 256 {
			return gp.RangeResult{}, &gp.RPCError{Code: gp.CodeLimit, Message: "too large"}
		}
		return fixturePage(q, 100, 16), nil
	})
	h.s.Viewport(0, 0, 20, 6)
	h.drain(t)
	if _, _, ok := h.s.Cell(2, 5); !ok || h.g.started < 2 {
		t.Fatalf("did not reduce declined page: %v", h.s.Problem())
	}
	h.g.setVersion(9, 1)
	h.g.query = func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		return gp.RangeResult{}, &gp.RPCError{Code: gp.CodeLimit, Message: "single cell too large"}
	}
	h.s.Viewport(0, 0, 1, 1)
	h.drain(t)
	if h.s.Problem() == nil || h.g.started > 20 {
		t.Fatalf("unbounded retry: %d, %v", h.g.started, h.s.Problem())
	}
	prev := h.g.started
	for range 35 {
		h.s.Viewport(0, 0, 1, 1)
	}
	if h.g.started != prev {
		t.Fatal("automatically repeated permanent error")
	}
	h.g.query = func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		return fixturePage(q, 100, 16), nil
	}
	h.s.Retry()
	h.drain(t)
	if _, _, ok := h.s.Cell(0, 0); !ok || h.s.Problem() != nil {
		t.Fatal("explicit retry failed")
	}
}

func TestGridPagerCrossPageIdentityAndEmptyDimensions(t *testing.T) {
	t.Parallel()
	h := newPageHarness(t, func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		p := fixturePage(q, 100, 40)
		if q.Col > 0 {
			p.Rows[0].ID = "another-row"
		}
		return p, nil
	})
	h.s.Viewport(0, 0, 10, 3)
	h.drain(t)
	h.s.Viewport(0, 15, 8, 3)
	h.drain(t)
	if h.s.Problem() == nil {
		t.Fatal("accepted contradictory row ID")
	}
	h.g.setVersion(0, 2)
	h.g.query = func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) { return fixturePage(q, 0, 4), nil }
	h.s.Viewport(0, 0, 1, 1)
	h.drain(t)
	if r, c, ok := h.s.Size(); !ok || r != 0 || c != 4 {
		t.Fatal("header-only grid not ready")
	}
	h.g.setVersion(0, 3)
	h.g.query = func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		return gp.RangeResult{}, errors.New("query failed")
	}
	h.s.Viewport(0, 0, 1, 1)
	h.drain(t)
	if h.s.Problem() == nil {
		t.Fatal("no feedback on query failure")
	}
}

func TestGridPagerRechecksAuthorizationOnDelivery(t *testing.T) {
	t.Parallel()
	h := newPageHarness(t, func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		return fixturePage(q, 100, 16), nil
	})
	allowed := true
	h.g.authorized = func() bool { return allowed }
	h.s.Viewport(0, 0, 10, 10)
	select {
	case deliver := <-h.updates:
		allowed = false
		deliver()
	case <-time.After(2 * time.Second):
		t.Fatal("no pending reply")
	}
	if h.s.ready || len(h.s.pages) != 0 || len(h.g.reads) != 0 {
		t.Fatal("retired process published cells or was queried again")
	}
}

func TestGridPagerViewWideBudget(t *testing.T) {
	t.Parallel()
	h := newPageHarness(t, func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		return fixturePage(q, 4000, 16), nil
	})
	b := h.g.source("second")
	for i := range 15 {
		h.s.Viewport(i*100, 0, 6, 2)
		b.Viewport(i*100+3, 0, 6, 2)
		h.drain(t)
		if h.g.peak > 2 || len(h.s.pages)+len(b.pages) > gridCacheLimit {
			t.Fatalf("unbounded view: %d+%d", len(h.s.pages), len(b.pages))
		}
		if _, _, ok := b.Cell(i*100+3, 0); !ok {
			t.Fatal("missing visible cell")
		}
	}
}

func TestGridPagerSameVersionRefreshReplacesPage(t *testing.T) {
	t.Parallel()
	h := newPageHarness(t, func(_ context.Context, q gp.RangeRequest) (gp.RangeResult, error) { return fixturePage(q, 32, 8), nil })
	h.s.Viewport(0, 0, 5, 5)
	h.drain(t)
	if !h.s.ready {
		t.Fatal("no page")
	}
	h.g.setVersion(7, 1)
	if h.s.ready || len(h.s.pages) > 0 {
		t.Fatal("explicit refresh retained previous data")
	}
}

func TestGridPagerCanceledBeforeServiceResponse(t *testing.T) {
	t.Parallel()
	block := make(chan struct{})
	canceled := make(chan struct{})
	h := newPageHarness(t, func(ctx context.Context, q gp.RangeRequest) (gp.RangeResult, error) {
		close(block)
		<-ctx.Done()
		close(canceled)
		return fixturePage(q, 100, 20), nil
	})
	h.s.Viewport(0, 0, 10, 4)
	select {
	case <-block:
	case <-time.After(time.Second):
		t.Fatal("read did not start")
	}
	h.g.close()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("detaching the grid did not cancel the read")
	}
	h.drain(t)
	if len(h.s.pages) != 0 {
		t.Fatal("a closed pane received new data")
	}
}
