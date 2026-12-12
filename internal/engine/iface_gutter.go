package engine

import (
	"context"
	"path/filepath"
	"slices"
	"sync"

	"gode/internal/gogen"
)

// MaxIfaceGutterFileLines is the line-count ceiling above which automatic
// viewport interface gutter scanning degrades cleanly to manual shortcuts.
const MaxIfaceGutterFileLines = 5000

const (
	ifaceGutterViewportPad    = 25
	ifaceGutterMaxConcurrency = 4
)

type ifaceScanCacheEntry struct {
	version    uint64
	candidates []gogen.IfaceCandidate
}

type ifaceMarksCacheEntry struct {
	version uint64
	// marks maps 0-based line -> resolved mark. Entries with Count == 0 cache
	// negative results so scrolling back does not re-query gopls for the same version.
	marks map[int]IfaceGutterMark
}

type ifaceGutterCache struct {
	mu    sync.Mutex
	scans map[string]ifaceScanCacheEntry
	marks map[string]ifaceMarksCacheEntry
}

func (c *ifaceGutterCache) clearPath(cleanAbs string) {
	c.mu.Lock()
	delete(c.scans, cleanAbs)
	delete(c.marks, cleanAbs)
	c.mu.Unlock()
}

func (c *ifaceGutterCache) getOrScan(cleanAbs string, version uint64, readSrc func() []byte) []gogen.IfaceCandidate {
	c.mu.Lock()
	if ent, ok := c.scans[cleanAbs]; ok && ent.version == version {
		cands := ent.candidates
		c.mu.Unlock()
		return cands
	}
	c.mu.Unlock()

	cands := gogen.ScanInterfaceCandidates(readSrc())

	c.mu.Lock()
	if c.scans == nil {
		c.scans = make(map[string]ifaceScanCacheEntry)
	}
	c.scans[cleanAbs] = ifaceScanCacheEntry{
		version:    version,
		candidates: cands,
	}
	c.mu.Unlock()
	return cands
}

func (c *ifaceGutterCache) uncachedInViewport(cleanAbs string, version uint64, cands []gogen.IfaceCandidate, viewStart, viewEnd int) []gogen.IfaceCandidate {
	c.mu.Lock()
	var resolved map[int]IfaceGutterMark
	if ent, ok := c.marks[cleanAbs]; ok && ent.version == version {
		resolved = ent.marks
	}
	var out []gogen.IfaceCandidate
	seenLine := make(map[int]bool)
	for _, cand := range cands {
		if cand.Line0 < viewStart || cand.Line0 > viewEnd {
			continue
		}
		if seenLine[cand.Line0] {
			continue
		}
		if resolved != nil {
			if _, cached := resolved[cand.Line0]; cached {
				seenLine[cand.Line0] = true
				continue
			}
		}
		seenLine[cand.Line0] = true
		out = append(out, cand)
	}
	c.mu.Unlock()
	return out
}

func (c *ifaceGutterCache) storeMarks(cleanAbs string, version uint64, resolved map[int]IfaceGutterMark) {
	if len(resolved) == 0 {
		return
	}
	c.mu.Lock()
	if c.marks == nil {
		c.marks = make(map[string]ifaceMarksCacheEntry)
	}
	ent, ok := c.marks[cleanAbs]
	if !ok || ent.version != version || ent.marks == nil {
		ent = ifaceMarksCacheEntry{
			version: version,
			marks:   make(map[int]IfaceGutterMark, len(resolved)),
		}
	}
	for line0, mark := range resolved {
		ent.marks[line0] = cloneIfaceGutterMark(mark)
	}
	c.marks[cleanAbs] = ent
	c.mu.Unlock()
}

func (c *ifaceGutterCache) snapshot(cleanAbs string, version uint64) map[int]IfaceGutterMark {
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.marks[cleanAbs]
	if !ok || ent.version != version || len(ent.marks) == 0 {
		return nil
	}
	out := make(map[int]IfaceGutterMark)
	for line0, mark := range ent.marks {
		if mark.Count > 0 {
			out[line0] = cloneIfaceGutterMark(mark)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneIfaceGutterMark(m IfaceGutterMark) IfaceGutterMark {
	cp := m
	if len(m.Targets) > 0 {
		cp.Targets = slices.Clone(m.Targets)
	}
	if len(m.Choices) > 0 {
		cp.Choices = slices.Clone(m.Choices)
	}
	return cp
}

// QueryInterfaceGutterMarks resolves GoLand-style ↑/↓ interface implementation
// gutter marks lazily for candidates within [max(0, firstLine0-25), lastLine0+25].
//
// Files that are non-Go, large, binary, exceed MaxIfaceGutterFileLines, or have
// no active LSP client return (nil, nil) without blocking. Results (including
// negative results) are cached per (AbsPath, Buffer.Version, Line0) and returned
// as a snapshot of all cached non-empty marks for the document's current version.
func (e *Engine) QueryInterfaceGutterMarks(ctx context.Context, doc *Document, firstLine0, lastLine0 int) (map[int]IfaceGutterMark, error) {
	if doc == nil || doc.Buffer == nil || doc.LanguageID != "go" || doc.LargeFile || doc.BinaryFile {
		return nil, nil
	}
	snap := doc.Buffer.Snapshot()
	if snap.LineCount() > MaxIfaceGutterFileLines {
		return nil, nil
	}
	if e.getLSPForDoc(doc) == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if firstLine0 < 0 {
		firstLine0 = 0
	}
	if lastLine0 < firstLine0 {
		lastLine0 = firstLine0
	}
	viewStart := max(0, firstLine0-ifaceGutterViewportPad)
	viewEnd := lastLine0 + ifaceGutterViewportPad

	cleanPath := filepath.Clean(doc.AbsPath)
	docVer := snap.Version()

	cands := e.ifaceGutter.getOrScan(cleanPath, docVer, func() []byte {
		return []byte(snap.String())
	})
	uncached := e.ifaceGutter.uncachedInViewport(cleanPath, docVer, cands, viewStart, viewEnd)

	if len(uncached) > 0 {
		e.syncDocToLSP(doc)

		sem := make(chan struct{}, ifaceGutterMaxConcurrency)
		var wg sync.WaitGroup
		var resMu sync.Mutex
		resolved := make(map[int]IfaceGutterMark, len(uncached))

	dispatch:
		for _, cand := range uncached {
			select {
			case <-ctx.Done():
				break dispatch
			case sem <- struct{}{}:
			}

			wg.Add(1)
			go func(c gogen.IfaceCandidate) {
				defer func() {
					<-sem
					wg.Done()
				}()
				if ctx.Err() != nil {
					return
				}
				choicesRes, err := e.ImplementationChoicesAtOffset(ctx, doc, c.Offset)
				if err != nil || ctx.Err() != nil {
					return
				}
				mark := buildIfaceGutterMark(cleanPath, c, choicesRes)
				resMu.Lock()
				resolved[c.Line0] = mark
				resMu.Unlock()
			}(cand)
		}
		wg.Wait()

		// Only commit results if the buffer was not edited while queries ran.
		if len(resolved) > 0 && doc.Buffer.Version() == docVer {
			e.ifaceGutter.storeMarks(cleanPath, docVer, resolved)
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return e.ifaceGutter.snapshot(cleanPath, docVer), nil
}

func buildIfaceGutterMark(cleanDocPath string, cand gogen.IfaceCandidate, res *ImplChoicesResult) IfaceGutterMark {
	if res == nil || len(res.Choices) == 0 {
		return IfaceGutterMark{Line0: cand.Line0}
	}
	candLine1 := cand.Line0 + 1
	isSelf := func(loc LocationInfo) bool {
		return loc.Line == candLine1 && sameDirPath(loc.Path, cleanDocPath)
	}

	var kept []NavChoice
	var direction string

	switch cand.Kind {
	case gogen.CandidateInterface, gogen.CandidateInterfaceMethod:
		direction = "down"
		for _, ch := range res.Choices {
			if isSelf(ch.Location) {
				continue
			}
			if ch.Kind == "impl" || ch.Kind == "test" {
				kept = append(kept, ch)
			}
		}
	case gogen.CandidateConcreteType, gogen.CandidateMethod:
		direction = "up"
		var ifaces, others []NavChoice
		for _, ch := range res.Choices {
			if isSelf(ch.Location) {
				continue
			}
			if ch.Kind == "interface" {
				ifaces = append(ifaces, ch)
			} else if res.IsParentQuery || !isSelf(ch.Location) {
				others = append(others, ch)
			}
		}
		kept = make([]NavChoice, 0, len(ifaces)+len(others))
		kept = append(kept, ifaces...)
		kept = append(kept, others...)
	default:
		return IfaceGutterMark{Line0: cand.Line0}
	}

	if len(kept) == 0 {
		return IfaceGutterMark{Line0: cand.Line0}
	}

	targets := make([]LocationInfo, len(kept))
	for i, ch := range kept {
		targets[i] = ch.Location
	}
	return IfaceGutterMark{
		Line0:     cand.Line0,
		Direction: direction,
		Symbol:    cand.Name,
		Count:     len(kept),
		Targets:   targets,
		Choices:   kept,
	}
}
