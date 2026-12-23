package engine

import (
	"bytes"
	"context"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
	"weak"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/gogen"
)

const (
	astMaxCacheEntries     = 256
	astMaxCacheBytes       = 4 << 20 // 4 MiB
	astRegularFileMaxBytes = 256 << 10
	astFullFuncMaxBytes    = 128 << 10
	astHugeWindowBefore    = 32 << 10
	astHugeWindowAfter     = 8 << 10
	astCandidateMaxFiles   = 200
	astMaxRecvInferDepth   = 4
	astMaxTypeResolveDepth = 8
	astMaxDiskReadBytes    = 32 << 20
	astMaxPreviewBytes     = 160
	astMaxBuildHeaderBytes = 4096
	astMaxIdentBytes       = 256
	astMaxTypeExprBytes    = 256
	astMaxImportPathBytes  = 512
	astLargeSkipMinBytes   = 512
)

// Time limits that keep a jump responsive. Only tests change them.
var (
	astLargeScanBudget = 150 * time.Millisecond
	astCandidateBudget = 80 * time.Millisecond
)

// goASTNavCache holds bounded per-file Go declaration and import metadata
// for fast conservative local navigation. Its zero value is ready to use.
type goASTNavCache struct {
	mu         sync.Mutex
	entries    map[string]*goASTCacheEntry
	head, tail *goASTCacheEntry // intrusive LRU: head = most recent, tail = least recent
	totalBytes int64
	maxEntries int
	maxBytes   int64
}

type goASTCacheEntry struct {
	key         string
	fromOpenDoc bool
	hasDocPtr   bool
	docWeak     weak.Pointer[Document]
	docVer      uint64
	modNano     int64
	size        int64
	estBytes    int64
	index       *goASTFileIndex
	prev, next  *goASTCacheEntry
}

type goASTImport struct {
	Alias        string
	Path         string
	DefaultName  string
	StartOff     int
	EndOff       int
	PathStartOff int
	PathEndOff   int
	Line         int
	Col          int
}

type goASTDecl struct {
	Name          string
	Kind          string // "func", "method", "type", "interface", "struct", "const", "var", "iface_method", "field"
	ReceiverType  string // base receiver type name for methods (stripped of * and generics)
	ParentType    string // enclosing struct/interface type name for fields and interface methods
	IsInterface   bool
	IsAlias       bool // true for `type A = B`
	StartOff      int
	EndOff        int
	BodyStartOff  int // offset of '{' for funcs/methods, -1 if none
	NameStartOff  int
	Line          int // 1-based line
	Col           int // 1-based UTF-8 byte column from start of line
	Preview       string
	TypeExpr      string
	ReturnTypes   []string
	EmbeddedTypes []string
}

type goASTFileIndex struct {
	path           string
	pkgName        string
	buildHeader    string
	imports        []goASTImport
	decls          []goASTDecl
	topDeclIndices []int // indices into decls for top-level declarations, sorted by StartOff
	largeSkipSpans [][2]int
	incomplete     bool
	stopReason     string
}

func (c *goASTNavCache) limitsLocked() (int, int64) {
	maxEnt := c.maxEntries
	if maxEnt <= 0 {
		maxEnt = astMaxCacheEntries
	}
	maxB := c.maxBytes
	if maxB <= 0 {
		maxB = astMaxCacheBytes
	}
	return maxEnt, maxB
}

func (c *goASTNavCache) stats() (entries int, totalBytes int64) {
	c.mu.Lock()
	entries = len(c.entries)
	totalBytes = c.totalBytes
	c.mu.Unlock()
	return entries, totalBytes
}

func (c *goASTNavCache) get(cleanAbs string, fromOpenDoc bool, docPtr *Document, docVer uint64, modNano, size int64) (*goASTFileIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return nil, false
	}
	ent, ok := c.entries[cleanAbs]
	if !ok || ent.fromOpenDoc != fromOpenDoc || ent.docVer != docVer || ent.modNano != modNano || ent.size != size {
		return nil, false
	}
	if fromOpenDoc {
		if docPtr != nil {
			if !ent.hasDocPtr || ent.docWeak.Value() != docPtr {
				return nil, false
			}
		} else if ent.hasDocPtr {
			return nil, false
		}
	}
	c.moveToFrontLocked(ent)
	return ent.index, true
}

func (c *goASTNavCache) put(cleanAbs string, fromOpenDoc bool, docPtr *Document, docVer uint64, modNano, size int64, idx *goASTFileIndex) {
	if idx == nil || idx.incomplete {
		return
	}
	sanitizeASTFileIndex(idx)
	cleanKey := strings.Clone(cleanAbs)
	est := estimateASTIndexBytes(idx) + int64(len(cleanKey))
	c.mu.Lock()
	defer c.mu.Unlock()
	maxEnt, maxB := c.limitsLocked()
	if old, ok := c.entries[cleanKey]; ok {
		c.removeLocked(old)
	}
	if est > maxB {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]*goASTCacheEntry)
	}
	ent := &goASTCacheEntry{
		key:         cleanKey,
		fromOpenDoc: fromOpenDoc,
		docVer:      docVer,
		modNano:     modNano,
		size:        size,
		estBytes:    est,
		index:       idx,
	}
	if fromOpenDoc && docPtr != nil {
		ent.hasDocPtr = true
		ent.docWeak = weak.Make(docPtr)
	}
	c.entries[cleanKey] = ent
	c.pushFrontLocked(ent)
	c.totalBytes += est
	for len(c.entries) > maxEnt || c.totalBytes > maxB {
		if c.tail == nil {
			break
		}
		c.removeLocked(c.tail)
	}
}

func (c *goASTNavCache) pushFrontLocked(ent *goASTCacheEntry) {
	ent.prev = nil
	ent.next = c.head
	if c.head != nil {
		c.head.prev = ent
	} else {
		c.tail = ent
	}
	c.head = ent
}

func (c *goASTNavCache) moveToFrontLocked(ent *goASTCacheEntry) {
	if c.head == ent {
		return
	}
	if ent.prev != nil {
		ent.prev.next = ent.next
	}
	if ent.next != nil {
		ent.next.prev = ent.prev
	}
	if c.tail == ent {
		c.tail = ent.prev
	}
	c.pushFrontLocked(ent)
}

func (c *goASTNavCache) removeLocked(ent *goASTCacheEntry) {
	delete(c.entries, ent.key)
	c.totalBytes -= ent.estBytes
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
	if ent.prev != nil {
		ent.prev.next = ent.next
	} else {
		c.head = ent.next
	}
	if ent.next != nil {
		ent.next.prev = ent.prev
	} else {
		c.tail = ent.prev
	}
	ent.prev = nil
	ent.next = nil
}

func cloneClamped(s string, maxBytes int) string {
	if s == "" {
		return ""
	}
	return truncateUTF8(s, maxBytes)
}

func sanitizeASTFileIndex(idx *goASTFileIndex) {
	if idx == nil {
		return
	}
	idx.path = strings.Clone(idx.path)
	idx.pkgName = cloneClamped(idx.pkgName, astMaxIdentBytes)
	idx.buildHeader = cloneClamped(idx.buildHeader, astMaxBuildHeaderBytes)
	idx.stopReason = cloneClamped(idx.stopReason, astMaxPreviewBytes)
	for i := range idx.imports {
		imp := &idx.imports[i]
		imp.Alias = cloneClamped(imp.Alias, astMaxIdentBytes)
		imp.Path = cloneClamped(imp.Path, astMaxImportPathBytes)
		imp.DefaultName = cloneClamped(imp.DefaultName, astMaxIdentBytes)
	}
	for i := range idx.decls {
		d := &idx.decls[i]
		d.Name = cloneClamped(d.Name, astMaxIdentBytes)
		d.ReceiverType = cloneClamped(d.ReceiverType, astMaxTypeExprBytes)
		d.ParentType = cloneClamped(d.ParentType, astMaxIdentBytes)
		d.Preview = cloneClamped(d.Preview, astMaxPreviewBytes)
		d.TypeExpr = cloneClamped(d.TypeExpr, astMaxTypeExprBytes)
		for j := range d.ReturnTypes {
			d.ReturnTypes[j] = cloneClamped(d.ReturnTypes[j], astMaxTypeExprBytes)
		}
		d.ReturnTypes = slices.Clip(d.ReturnTypes)
		for j := range d.EmbeddedTypes {
			d.EmbeddedTypes[j] = cloneClamped(d.EmbeddedTypes[j], astMaxTypeExprBytes)
		}
		d.EmbeddedTypes = slices.Clip(d.EmbeddedTypes)
	}
	idx.imports = slices.Clip(idx.imports)
	idx.decls = slices.Clip(idx.decls)
	idx.topDeclIndices = slices.Clip(idx.topDeclIndices)
	idx.largeSkipSpans = slices.Clip(idx.largeSkipSpans)
}

func estimateASTIndexBytes(idx *goASTFileIndex) int64 {
	if idx == nil {
		return 0
	}
	var n int64 = 192
	n += int64(len(idx.path) + len(idx.pkgName) + len(idx.buildHeader) + len(idx.stopReason))
	n += int64(cap(idx.imports)) * 104
	for _, imp := range idx.imports {
		n += int64(len(imp.Alias) + len(imp.Path) + len(imp.DefaultName))
	}
	n += int64(cap(idx.decls)) * 184
	for _, d := range idx.decls {
		n += int64(len(d.Name) + len(d.Kind) + len(d.ReceiverType) + len(d.ParentType) + len(d.Preview) + len(d.TypeExpr))
		n += int64(cap(d.ReturnTypes)) * 16
		for _, rt := range d.ReturnTypes {
			n += int64(len(rt))
		}
		n += int64(cap(d.EmbeddedTypes)) * 16
		for _, et := range d.EmbeddedTypes {
			n += int64(len(et))
		}
	}
	n += int64(cap(idx.topDeclIndices)) * 8
	n += int64(cap(idx.largeSkipSpans)) * 16
	return n
}

func (e *Engine) astCacheStats() (entries int, bytes int64) {
	if e == nil {
		return 0, 0
	}
	return e.goASTNav.stats()
}

// IdentifierRangeAtOffset returns the byte span [start, end) and symbol text
// of the identifier under byte offset in buf. When offset is not on an
// identifier, start and end both equal the clamped offset and sym is empty.
func IdentifierRangeAtOffset(buf *editor.Buffer, offset int) (start, end int, sym string) {
	if buf == nil {
		return 0, 0, ""
	}
	return IdentifierRangeAtSnapshot(buf.Snapshot(), offset)
}

// IdentifierRangeAtSnapshot returns the byte span [start, end) and symbol text
// of the identifier under byte offset in snap (UTF-8 / emoji safe).
func IdentifierRangeAtSnapshot(snap editor.Snapshot, offset int) (start, end int, sym string) {
	n := snap.Len()
	if n == 0 {
		return 0, 0, ""
	}
	if offset < 0 {
		offset = 0
	}
	if offset > n {
		offset = n
	}
	lineIdx := snap.LineOf(offset)
	lineStart := snap.LineStart(lineIdx)
	line := snap.Line(lineIdx)
	col := offset - lineStart
	if col < 0 {
		col = 0
	}
	if col > len(line) {
		col = len(line)
	}
	isIdentRune := func(r rune) bool {
		return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
	}
	// Align col to a valid UTF-8 rune boundary if offset landed inside a multi-byte rune.
	snappedInsideRune := false
	for col > 0 && col < len(line) && !utf8.RuneStart(line[col]) {
		col--
		snappedInsideRune = true
	}
	pos := col
	// If cursor is immediately after an identifier (e.g. at '(' or end of line), step back one rune.
	// Do not step back into a preceding identifier if offset was inside a multi-byte non-identifier rune (e.g. an emoji).
	if pos == len(line) {
		if pos > 0 {
			r, sz := utf8.DecodeLastRuneInString(line[:pos])
			if isIdentRune(r) {
				pos -= sz
			} else {
				return lineStart + col, lineStart + col, ""
			}
		} else {
			return lineStart + col, lineStart + col, ""
		}
	} else {
		r, _ := utf8.DecodeRuneInString(line[pos:])
		if !isIdentRune(r) {
			if !snappedInsideRune && pos > 0 {
				pr, psz := utf8.DecodeLastRuneInString(line[:pos])
				if isIdentRune(pr) {
					pos -= psz
				} else {
					return lineStart + col, lineStart + col, ""
				}
			} else {
				return lineStart + col, lineStart + col, ""
			}
		}
	}
	s := pos
	for s > 0 {
		r, sz := utf8.DecodeLastRuneInString(line[:s])
		if !isIdentRune(r) {
			break
		}
		s -= sz
	}
	ePos := pos
	for ePos < len(line) {
		r, sz := utf8.DecodeRuneInString(line[ePos:])
		if !isIdentRune(r) {
			break
		}
		ePos += sz
	}
	if ePos <= s {
		return lineStart + col, lineStart + col, ""
	}
	// Reject numeric literals (Go identifiers cannot begin with a Unicode digit).
	firstR, _ := utf8.DecodeRuneInString(line[s:ePos])
	if unicode.IsDigit(firstR) {
		return lineStart + col, lineStart + col, ""
	}
	return lineStart + s, lineStart + ePos, line[s:ePos]
}

// astNavigateAtOffset performs conservative local Go AST navigation strictly on
// the passed immutable snapshot snap without reading doc.Buffer.
func (e *Engine) astNavigateAtOffset(ctx context.Context, doc *Document, snap editor.Snapshot, docVer uint64, offset int, reason string) *SmartNavResult {
	if ctx == nil {
		ctx = context.Background()
	}
	baseRes := &SmartNavResult{
		Source:         NavSourceAST,
		FallbackReason: reason,
	}
	if doc == nil || snap.Len() == 0 {
		return baseRes
	}
	if doc.LanguageID != "" && doc.LanguageID != "go" {
		return baseRes
	}
	if err := ctx.Err(); err != nil {
		baseRes.StopReason = "canceled"
		return baseRes
	}
	cleanAbs := filepath.Clean(doc.AbsPath)
	if offset < 0 {
		offset = 0
	}
	if offset > snap.Len() {
		offset = snap.Len()
	}

	deadline := time.Now().Add(astLargeScanBudget)
	isLarge := snap.Len() > astRegularFileMaxBytes
	srcIdx, srcBytes := e.getOrIndexSourceSnapshot(ctx, cleanAbs, doc, snap, docVer, deadline)
	if srcIdx == nil {
		_, _, sym := IdentifierRangeAtSnapshot(snap, offset)
		baseRes.Symbol = sym
		if ctx.Err() != nil {
			baseRes.StopReason = "canceled"
		} else if isLarge {
			baseRes.StopReason = "failed to scan large Go file"
		}
		return baseRes
	}
	if srcIdx.incomplete {
		_, _, sym := IdentifierRangeAtSnapshot(snap, offset)
		baseRes.Symbol = sym
		baseRes.StopReason = srcIdx.stopReason
		if baseRes.StopReason == "" {
			baseRes.StopReason = "scan budget exceeded"
		}
		return baseRes
	}

	activeTags := e.activeBuildTagsForHeader(srcIdx.buildHeader)

	// Form A: cursor inside an `import "..."` string literal.
	for _, imp := range srcIdx.imports {
		if offset >= imp.PathStartOff && offset <= imp.PathEndOff && imp.Path != "" {
			baseRes.Symbol = imp.Path
			dir, exact := e.resolveGoImportDirStrict(imp.Path, filepath.Dir(cleanAbs))
			if exact && dir != "" {
				if firstFile := e.firstNonTestGoFileInDir(ctx, dir, activeTags); firstFile != "" {
					loc := LocationInfo{
						Path:    firstFile,
						RelPath: e.virtualRelPathSafe(firstFile),
						Line:    1,
						Col:     1,
						Preview: e.readFirstLinePreview(firstFile),
					}
					baseRes.Direct = &loc
					baseRes.Confidence = NavConfidenceExact
					return baseRes
				}
			}
			if isLarge {
				baseRes.StopReason = "import package could not be uniquely resolved"
			}
			return baseRes
		}
	}

	identStart, identEnd, sym := IdentifierRangeAtSnapshot(snap, offset)
	baseRes.Symbol = sym
	if sym == "" || isGoKeyword(sym) {
		return baseRes
	}

	// Reject clicks inside huge recorded raw strings or block comments.
	if offsetInSkipSpans(identStart, srcIdx.largeSkipSpans) {
		return baseRes
	}

	// Form B (fast path): cursor on a top-level declaration name (func, method, type, const, var, field, iface_method).
	for i := range srcIdx.decls {
		d := &srcIdx.decls[i]
		if d.Name == sym && d.NameStartOff == identStart {
			loc := e.declLocation(cleanAbs, d)
			baseRes.Direct = &loc
			baseRes.IsSelfDeclaration = true
			baseRes.Confidence = NavConfidenceExact
			return baseRes
		}
	}

	var res *SmartNavResult
	if !isLarge {
		if srcBytes == nil {
			srcBytes = snapshotBytes(snap)
		}
		res = e.astNavigateRegularFile(ctx, cleanAbs, snap, srcBytes, srcIdx, activeTags, identStart, identEnd, sym, reason)
	} else {
		res = e.astNavigateLargeFile(ctx, cleanAbs, snap, srcBytes, srcIdx, activeTags, identStart, identEnd, sym, reason, deadline)
	}
	if res == nil {
		res = baseRes
	}
	if isLarge && res.Direct == nil && len(res.Choices) == 0 && res.StopReason == "" {
		if ctx.Err() != nil {
			res.StopReason = "canceled"
		} else if time.Now().After(deadline) {
			res.StopReason = "scan budget exceeded"
		} else {
			res.StopReason = "symbol not found in local AST"
		}
	}
	return res
}

func (e *Engine) virtualRelPathSafe(absPath string) string {
	if e == nil {
		return filepath.Base(absPath)
	}
	return e.VirtualRelPath(absPath)
}

func (e *Engine) declLocation(absPath string, d *goASTDecl) LocationInfo {
	clean := filepath.Clean(absPath)
	return LocationInfo{
		Path:    clean,
		RelPath: e.virtualRelPathSafe(clean),
		Line:    d.Line,
		Col:     d.Col,
		Preview: d.Preview,
	}
}

func snapshotBytes(snap editor.Snapshot) []byte {
	n := snap.Len()
	if n == 0 {
		return nil
	}
	// Read LF-normalized snapshot chunks so byte offsets match snap.Len(),
	// snap.Slice(), snap.Pos(), and IdentifierRangeAtSnapshot even for CRLF files.
	out := make([]byte, 0, n)
	snap.Chunks(0, n, func(text string) bool {
		out = append(out, text...)
		return true
	})
	return out
}

func (e *Engine) getOrIndexSourceSnapshot(ctx context.Context, cleanAbs string, doc *Document, snap editor.Snapshot, docVer uint64, deadline time.Time) (*goASTFileIndex, []byte) {
	size := int64(snap.Len())
	if e != nil {
		if idx, ok := e.goASTNav.get(cleanAbs, true, doc, docVer, 0, size); ok {
			return idx, nil
		}
	}
	src := snapshotBytes(snap)
	var idx *goASTFileIndex
	if len(src) <= astRegularFileMaxBytes {
		idx = indexGoFileFull(cleanAbs, src)
	} else {
		idx = indexGoFileLarge(ctx, cleanAbs, src, deadline)
	}
	if e != nil && idx != nil && !idx.incomplete {
		e.goASTNav.put(cleanAbs, true, doc, docVer, 0, size, idx)
	}
	return idx, src
}

func (e *Engine) getOrIndexGoFile(ctx context.Context, absPath string, deadline time.Time) *goASTFileIndex {
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	cleanAbs := filepath.Clean(absPath)

	// Prefer open document buffer snapshot over disk.
	var openDoc *Document
	if e != nil {
		e.mu.RLock()
		openDoc = e.docs[cleanAbs]
		e.mu.RUnlock()
	}
	if openDoc != nil && openDoc.Buffer != nil {
		sibSnap := openDoc.Buffer.Snapshot()
		ver := sibSnap.Version()
		size := int64(sibSnap.Len())
		if e != nil {
			if idx, ok := e.goASTNav.get(cleanAbs, true, openDoc, ver, 0, size); ok {
				return idx
			}
		}
		if size > astMaxDiskReadBytes {
			return nil
		}
		src := snapshotBytes(sibSnap)
		var idx *goASTFileIndex
		if len(src) <= astRegularFileMaxBytes {
			idx = indexGoFileFull(cleanAbs, src)
		} else {
			idx = indexGoFileLarge(ctx, cleanAbs, src, deadline)
		}
		if e != nil && idx != nil && !idx.incomplete {
			e.goASTNav.put(cleanAbs, true, openDoc, ver, 0, size, idx)
		}
		return idx
	}

	st, err := os.Stat(cleanAbs)
	if err != nil || st.IsDir() || st.Size() > astMaxDiskReadBytes {
		return nil
	}
	modNano := st.ModTime().UnixNano()
	size := st.Size()
	if e != nil {
		if idx, ok := e.goASTNav.get(cleanAbs, false, nil, 0, modNano, size); ok {
			return idx
		}
	}
	src, err := os.ReadFile(cleanAbs)
	if err != nil {
		return nil
	}
	var idx *goASTFileIndex
	if len(src) <= astRegularFileMaxBytes {
		idx = indexGoFileFull(cleanAbs, src)
	} else {
		idx = indexGoFileLarge(ctx, cleanAbs, src, deadline)
	}
	if e != nil && idx != nil && !idx.incomplete {
		e.goASTNav.put(cleanAbs, false, nil, 0, modNano, size, idx)
	}
	return idx
}

// ---------------------------------------------------------------------------
// File Indexers (Regular <= 256 KiB and Large > 256 KiB)
// ---------------------------------------------------------------------------

func extractBuildHeaderBytes(src []byte) string {
	var b strings.Builder
	b.Grow(256)
	lines := 0
	pos := 0
	for pos < len(src) && lines < 64 && b.Len() < astMaxBuildHeaderBytes {
		nl := bytes.IndexByte(src[pos:], '\n')
		var line []byte
		if nl < 0 {
			line = src[pos:]
			pos = len(src)
		} else {
			line = src[pos : pos+nl]
			pos += nl + 1
		}
		lines++
		trimmed := bytes.TrimSpace(line)
		isPkg := bytes.HasPrefix(trimmed, []byte("package ")) || bytes.HasPrefix(trimmed, []byte("package\t"))
		rem := astMaxBuildHeaderBytes - b.Len() - 1
		if rem <= 0 {
			break
		}
		if len(line) > rem {
			line = line[:rem]
		}
		b.Write(line)
		b.WriteByte('\n')
		if isPkg {
			break
		}
	}
	return strings.Clone(b.String())
}

func linePreviewAtOffset(src []byte, off int) string {
	if off < 0 {
		off = 0
	}
	if off > len(src) {
		off = len(src)
	}
	start := off
	for start > 0 && src[start-1] != '\n' {
		start--
	}
	// Skip leading horizontal whitespace so we only copy a tiny bounded prefix,
	// never allocating or pinning a multi-MiB single-line backing array.
	for start < len(src) && (src[start] == ' ' || src[start] == '\t' || src[start] == '\r') {
		start++
	}
	limit := min(len(src), start+astMaxPreviewBytes+8)
	end := start
	for end < limit && src[end] != '\n' && src[end] != '\r' {
		end++
	}
	line := strings.TrimSpace(string(src[start:end]))
	return truncateUTF8(line, astMaxPreviewBytes)
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return strings.Clone(s)
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.Clone(s[:cut])
}

func indexGoFileFull(cleanAbs string, src []byte) *goASTFileIndex {
	idx := &goASTFileIndex{
		path:        cleanAbs,
		buildHeader: extractBuildHeaderBytes(src),
	}
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, cleanAbs, src, parser.SkipObjectResolution)
	if f == nil {
		return idx
	}
	if f.Name != nil {
		idx.pkgName = f.Name.Name
	}
	for _, imp := range f.Imports {
		if imp == nil || imp.Path == nil {
			continue
		}
		unq, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		pStart := fset.PositionFor(imp.Path.Pos(), false)
		pEnd := fset.PositionFor(imp.Path.End(), false)
		sStart := fset.PositionFor(imp.Pos(), false)
		sEnd := fset.PositionFor(imp.End(), false)
		alias := ""
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		idx.imports = append(idx.imports, goASTImport{
			Alias:        alias,
			Path:         unq,
			DefaultName:  gogen.DefaultImportPkgName(unq),
			StartOff:     sStart.Offset,
			EndOff:       sEnd.Offset,
			PathStartOff: pStart.Offset,
			PathEndOff:   pEnd.Offset,
			Line:         sStart.Line,
			Col:          sStart.Column,
		})
	}

	appendTopDecl := func(d goASTDecl) {
		idx.topDeclIndices = append(idx.topDeclIndices, len(idx.decls))
		idx.decls = append(idx.decls, d)
	}

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil || d.Name.Name == "_" {
				continue
			}
			dStart := fset.PositionFor(d.Pos(), false).Offset
			dEnd := fset.PositionFor(d.End(), false).Offset
			nPos := fset.PositionFor(d.Name.Pos(), false)
			bodyOff := -1
			if d.Body != nil && d.Body.Lbrace.IsValid() {
				bodyOff = fset.PositionFor(d.Body.Lbrace, false).Offset
			}
			kind := "func"
			recvType := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = "method"
				recvType = recvBaseTypeName(d.Recv.List[0].Type)
			}
			appendTopDecl(goASTDecl{
				Name:         d.Name.Name,
				Kind:         kind,
				ReceiverType: recvType,
				StartOff:     dStart,
				EndOff:       dEnd,
				BodyStartOff: bodyOff,
				NameStartOff: nPos.Offset,
				Line:         nPos.Line,
				Col:          nPos.Column,
				Preview:      linePreviewAtOffset(src, nPos.Offset),
				ReturnTypes:  extractFuncReturnTypes(d.Type),
			})

		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			genStart := fset.PositionFor(d.Pos(), false).Offset
			genEnd := fset.PositionFor(d.End(), false).Offset
			for _, spec := range d.Specs {
				switch sp := spec.(type) {
				case *ast.TypeSpec:
					if sp.Name == nil || sp.Name.Name == "_" {
						continue
					}
					spStart := fset.PositionFor(sp.Pos(), false).Offset
					spEnd := fset.PositionFor(sp.End(), false).Offset
					if !d.Lparen.IsValid() {
						spStart = genStart
						spEnd = genEnd
					}
					nPos := fset.PositionFor(sp.Name.Pos(), false)
					kind := "type"
					isIface := false
					var embeds []string
					var children []goASTDecl

					switch t := sp.Type.(type) {
					case *ast.InterfaceType:
						kind = "interface"
						isIface = true
						if t.Methods != nil {
							for _, fld := range t.Methods.List {
								if len(fld.Names) == 0 {
									if emb := exprTypeString(fld.Type); emb != "" {
										embeds = append(embeds, emb)
									}
									continue
								}
								var retTypes []string
								if ft, ok := fld.Type.(*ast.FuncType); ok {
									retTypes = extractFuncReturnTypes(ft)
								}
								for _, nm := range fld.Names {
									if nm == nil || nm.Name == "_" {
										continue
									}
									mPos := fset.PositionFor(nm.Pos(), false)
									children = append(children, goASTDecl{
										Name:         nm.Name,
										Kind:         "iface_method",
										ParentType:   sp.Name.Name,
										IsInterface:  true,
										StartOff:     fset.PositionFor(fld.Pos(), false).Offset,
										EndOff:       fset.PositionFor(fld.End(), false).Offset,
										BodyStartOff: -1,
										NameStartOff: mPos.Offset,
										Line:         mPos.Line,
										Col:          mPos.Column,
										Preview:      linePreviewAtOffset(src, mPos.Offset),
										ReturnTypes:  retTypes,
									})
								}
							}
						}
					case *ast.StructType:
						kind = "struct"
						if t.Fields != nil {
							for _, fld := range t.Fields.List {
								tStr := exprTypeString(fld.Type)
								if len(fld.Names) == 0 {
									if tStr != "" {
										embeds = append(embeds, tStr)
									}
									continue
								}
								for _, nm := range fld.Names {
									if nm == nil || nm.Name == "_" {
										continue
									}
									fPos := fset.PositionFor(nm.Pos(), false)
									children = append(children, goASTDecl{
										Name:         nm.Name,
										Kind:         "field",
										ParentType:   sp.Name.Name,
										StartOff:     fset.PositionFor(fld.Pos(), false).Offset,
										EndOff:       fset.PositionFor(fld.End(), false).Offset,
										BodyStartOff: -1,
										NameStartOff: fPos.Offset,
										Line:         fPos.Line,
										Col:          fPos.Column,
										Preview:      linePreviewAtOffset(src, fPos.Offset),
										TypeExpr:     tStr,
									})
								}
							}
						}
					}

					appendTopDecl(goASTDecl{
						Name:          sp.Name.Name,
						Kind:          kind,
						IsInterface:   isIface,
						IsAlias:       sp.Assign.IsValid(),
						StartOff:      spStart,
						EndOff:        spEnd,
						BodyStartOff:  -1,
						NameStartOff:  nPos.Offset,
						Line:          nPos.Line,
						Col:           nPos.Column,
						Preview:       linePreviewAtOffset(src, nPos.Offset),
						TypeExpr:      exprTypeString(sp.Type),
						EmbeddedTypes: embeds,
					})
					idx.decls = append(idx.decls, children...)

				case *ast.ValueSpec:
					spStart := fset.PositionFor(sp.Pos(), false).Offset
					spEnd := fset.PositionFor(sp.End(), false).Offset
					if !d.Lparen.IsValid() {
						spStart = genStart
						spEnd = genEnd
					}
					kind := "var"
					if d.Tok == token.CONST {
						kind = "const"
					}
					explicitType := exprTypeString(sp.Type)
					for i, nm := range sp.Names {
						if nm == nil || nm.Name == "_" {
							continue
						}
						nPos := fset.PositionFor(nm.Pos(), false)
						tStr := explicitType
						if tStr == "" && i < len(sp.Values) {
							tStr = simpleExprTypeString(sp.Values[i])
						}
						appendTopDecl(goASTDecl{
							Name:         nm.Name,
							Kind:         kind,
							StartOff:     spStart,
							EndOff:       spEnd,
							BodyStartOff: -1,
							NameStartOff: nPos.Offset,
							Line:         nPos.Line,
							Col:          nPos.Column,
							Preview:      linePreviewAtOffset(src, nPos.Offset),
							TypeExpr:     tStr,
						})
					}
				}
			}
		}
	}

	sanitizeASTFileIndex(idx)
	return idx
}

// goToken represents one non-comment Go token from go/scanner.
type goToken struct {
	pos token.Pos
	tok token.Token
	lit string
	off int
}

type goTokenReader struct {
	ctx         context.Context
	deadline    time.Time
	src         []byte
	baseOff     int
	eof         bool
	f           *token.File
	sc          scanner.Scanner
	hasPeek     bool
	peeked      goToken
	count       int
	aborted     bool
	stopMsg     string
	skips       [][2]int
	lastLineOff int
	lastLineNo  int
}

func newGoTokenReader(ctx context.Context, cleanAbs string, src []byte, deadline time.Time) *goTokenReader {
	fset := token.NewFileSet()
	tf := fset.AddFile(cleanAbs, fset.Base(), len(src))
	r := &goTokenReader{
		ctx:        ctx,
		deadline:   deadline,
		src:        src,
		f:          tf,
		lastLineNo: 1,
	}
	r.sc.Init(tf, src, nil, scanner.ScanComments)
	return r
}

func (r *goTokenReader) resetAt(startOff int) {
	r.hasPeek = false
	r.baseOff = startOff
	if startOff >= len(r.src) {
		r.eof = true
		return
	}
	sub := r.src[startOff:]
	fset := token.NewFileSet()
	tf := fset.AddFile("", fset.Base(), len(sub))
	r.f = tf
	r.sc.Init(tf, sub, nil, scanner.ScanComments)
}

func (r *goTokenReader) readOne() goToken {
	if r.aborted || r.eof {
		return goToken{tok: token.EOF}
	}
	for {
		r.count++
		if r.count&8191 == 0 {
			if r.ctx != nil && r.ctx.Err() != nil {
				r.aborted = true
				r.stopMsg = "canceled"
				return goToken{tok: token.EOF}
			}
			if !r.deadline.IsZero() && time.Now().After(r.deadline) {
				r.aborted = true
				r.stopMsg = "scan budget exceeded"
				return goToken{tok: token.EOF}
			}
		}
		pos, tok, lit := r.sc.Scan()
		if tok == token.EOF {
			r.eof = true
			return goToken{pos: pos, tok: token.EOF, off: len(r.src)}
		}
		off := r.baseOff + r.f.Offset(pos)
		if tok == token.COMMENT {
			if len(lit) >= astLargeSkipMinBytes && strings.HasPrefix(lit, "/*") {
				r.skips = append(r.skips, [2]int{off, off + len(lit)})
			}
			continue
		}
		if tok == token.STRING && len(lit) >= astLargeSkipMinBytes && strings.HasPrefix(lit, "`") {
			r.skips = append(r.skips, [2]int{off, off + len(lit)})
		}
		return goToken{
			pos: pos,
			tok: tok,
			lit: lit,
			off: off,
		}
	}
}

var newlineByteSlice = []byte{'\n'}
var blockCommentCloseBytes = []byte("*/")

func (r *goTokenReader) lineCol(off int) (line, col int) {
	if off < 0 {
		off = 0
	}
	if off > len(r.src) {
		off = len(r.src)
	}
	if off >= r.lastLineOff {
		r.lastLineNo += bytes.Count(r.src[r.lastLineOff:off], newlineByteSlice)
		r.lastLineOff = off
		line = r.lastLineNo
	} else {
		line = bytes.Count(r.src[:off], newlineByteSlice) + 1
	}
	lastNL := bytes.LastIndexByte(r.src[:off], '\n')
	col = off - lastNL
	return line, col
}

// skipBracedBodyFrom advances past a Go '{ ... }' block starting at lbraceOff
// using zero-allocation byte scanning that faithfully honors Go strings, raw
// backtick strings, rune literals, line comments, and block comments.
func (r *goTokenReader) skipBracedBodyFrom(lbraceOff int) int {
	src := r.src
	n := len(src)
	if lbraceOff < 0 || lbraceOff >= n || src[lbraceOff] != '{' {
		return n
	}
	depth := 1
	i := lbraceOff + 1
	nextCheck := i + 65536
	for i < n && depth > 0 {
		if i >= nextCheck {
			nextCheck = i + 65536
			if r.ctx != nil && r.ctx.Err() != nil {
				r.aborted = true
				r.stopMsg = "canceled"
				r.eof = true
				return n
			}
			if !r.deadline.IsZero() && time.Now().After(r.deadline) {
				r.aborted = true
				r.stopMsg = "scan budget exceeded"
				r.eof = true
				return n
			}
		}
		switch src[i] {
		case '{':
			depth++
			i++
		case '}':
			depth--
			i++
		case '`':
			start := i
			end := bytes.IndexByte(src[i+1:], '`')
			if end < 0 {
				if n-start >= astLargeSkipMinBytes {
					r.skips = append(r.skips, [2]int{start, n})
				}
				i = n
			} else {
				closePos := i + 1 + end + 1
				if closePos-start >= astLargeSkipMinBytes {
					r.skips = append(r.skips, [2]int{start, closePos})
				}
				i = closePos
			}
		case '"':
			i++
			for i < n {
				c := src[i]
				if c == '\\' {
					i += 2
					continue
				}
				if c == '"' || c == '\n' {
					i++
					break
				}
				i++
			}
		case '\'':
			i++
			for i < n {
				c := src[i]
				if c == '\\' {
					i += 2
					continue
				}
				if c == '\'' || c == '\n' {
					i++
					break
				}
				i++
			}
		case '/':
			if i+1 < n && src[i+1] == '/' {
				nl := bytes.IndexByte(src[i+2:], '\n')
				if nl < 0 {
					i = n
				} else {
					i = i + 2 + nl + 1
				}
			} else if i+1 < n && src[i+1] == '*' {
				start := i
				end := bytes.Index(src[i+2:], blockCommentCloseBytes)
				if end < 0 {
					if n-start >= astLargeSkipMinBytes {
						r.skips = append(r.skips, [2]int{start, n})
					}
					i = n
				} else {
					closePos := i + 2 + end + 2
					if closePos-start >= astLargeSkipMinBytes {
						r.skips = append(r.skips, [2]int{start, closePos})
					}
					i = closePos
				}
			} else {
				i++
			}
		default:
			i++
		}
	}
	r.resetAt(i)
	return i
}

// skipBalancedFast skips tokens from depth 1 (just after openTok) until the
// matching closeTok without calling token.File.Position on skipped tokens.
func (r *goTokenReader) skipBalancedFast(openTok, closeTok token.Token) goToken {
	depth := 1
	var last goToken
	for depth > 0 {
		tk := r.next()
		if tk.tok == token.EOF {
			return tk
		}
		last = tk
		if tk.tok == openTok {
			depth++
		} else if tk.tok == closeTok {
			depth--
		}
	}
	return last
}

func (r *goTokenReader) peek() goToken {
	if !r.hasPeek {
		r.peeked = r.readOne()
		r.hasPeek = true
	}
	return r.peeked
}

func (r *goTokenReader) next() goToken {
	if r.hasPeek {
		r.hasPeek = false
		return r.peeked
	}
	return r.readOne()
}

func indexGoFileLarge(ctx context.Context, cleanAbs string, src []byte, deadline time.Time) *goASTFileIndex {
	idx := &goASTFileIndex{
		path:        cleanAbs,
		buildHeader: extractBuildHeaderBytes(src),
	}
	r := newGoTokenReader(ctx, cleanAbs, src, deadline)

	appendTopDecl := func(d goASTDecl) {
		idx.topDeclIndices = append(idx.topDeclIndices, len(idx.decls))
		idx.decls = append(idx.decls, d)
	}

	skipBalanced := func(openTok, closeTok token.Token) goToken {
		return r.skipBalancedFast(openTok, closeTok)
	}

	for {
		tk := r.next()
		if tk.tok == token.EOF {
			break
		}
		switch tk.tok {
		case token.PACKAGE:
			if nxt := r.peek(); nxt.tok == token.IDENT {
				r.next()
				idx.pkgName = nxt.lit
			}

		case token.IMPORT:
			if r.peek().tok == token.LPAREN {
				r.next()
				for {
					p := r.peek()
					if p.tok == token.EOF || p.tok == token.RPAREN {
						if p.tok == token.RPAREN {
							r.next()
						}
						break
					}
					if p.tok == token.SEMICOLON {
						r.next()
						continue
					}
					if imp, ok := scanOneImportSpec(r); ok {
						idx.imports = append(idx.imports, imp)
					} else {
						r.next()
					}
				}
			} else {
				if imp, ok := scanOneImportSpec(r); ok {
					idx.imports = append(idx.imports, imp)
				}
			}

		case token.FUNC:
			declStart := tk.off
			recvType := ""
			kind := "func"
			if r.peek().tok == token.LPAREN {
				kind = "method"
				recvType = scanReceiverBaseType(r)
			}
			nameTok := r.peek()
			if nameTok.tok != token.IDENT {
				continue
			}
			r.next()
			// Optional type parameters [...]
			if r.peek().tok == token.LBRACK {
				r.next()
				skipBalanced(token.LBRACK, token.RBRACK)
			}
			// Parameter list (...)
			if r.peek().tok == token.LPAREN {
				r.next()
				skipBalanced(token.LPAREN, token.RPAREN)
			}
			// Scan return types up to '{' or ';'
			retTypes := scanReturnTypesFromTokens(r)
			bodyOff := -1
			endOff := nameTok.off + len(nameTok.lit)
			if r.peek().tok == token.LBRACE {
				lb := r.next()
				bodyOff = lb.off
				endOff = r.skipBracedBodyFrom(lb.off)
			} else if r.peek().tok == token.SEMICOLON {
				semi := r.next()
				endOff = semi.off
			}
			if nameTok.lit != "_" {
				line, col := r.lineCol(nameTok.off)
				appendTopDecl(goASTDecl{
					Name:         nameTok.lit,
					Kind:         kind,
					ReceiverType: recvType,
					StartOff:     declStart,
					EndOff:       endOff,
					BodyStartOff: bodyOff,
					NameStartOff: nameTok.off,
					Line:         line,
					Col:          col,
					Preview:      linePreviewAtOffset(src, nameTok.off),
					ReturnTypes:  retTypes,
				})
			}

		case token.TYPE:
			scanTypeDeclLarge(r, src, tk.off, appendTopDecl, func(child goASTDecl) {
				idx.decls = append(idx.decls, child)
			})

		case token.VAR, token.CONST:
			kind := "var"
			if tk.tok == token.CONST {
				kind = "const"
			}
			scanValueDeclLarge(r, src, tk.off, kind, appendTopDecl)

		case token.LBRACE:
			r.skipBracedBodyFrom(tk.off)
		case token.LPAREN:
			skipBalanced(token.LPAREN, token.RPAREN)
		}
	}

	idx.largeSkipSpans = r.skips
	if r.aborted {
		idx.incomplete = true
		idx.stopReason = r.stopMsg
	}
	sanitizeASTFileIndex(idx)
	return idx
}

func scanOneImportSpec(r *goTokenReader) (goASTImport, bool) {
	first := r.peek()
	alias := ""
	startOff := first.off
	line, col := r.lineCol(first.off)
	if first.tok == token.IDENT || first.tok == token.PERIOD {
		r.next()
		if first.tok == token.PERIOD {
			alias = "."
		} else {
			alias = first.lit
		}
	}
	pathTok := r.peek()
	if pathTok.tok != token.STRING {
		return goASTImport{}, false
	}
	r.next()
	unq, err := strconv.Unquote(pathTok.lit)
	if err != nil {
		return goASTImport{}, false
	}
	return goASTImport{
		Alias:        alias,
		Path:         unq,
		DefaultName:  gogen.DefaultImportPkgName(unq),
		StartOff:     startOff,
		EndOff:       pathTok.off + len(pathTok.lit),
		PathStartOff: pathTok.off,
		PathEndOff:   pathTok.off + len(pathTok.lit),
		Line:         line,
		Col:          col,
	}, true
}

func scanReceiverBaseType(r *goTokenReader) string {
	// Assumes peek is '('.
	r.next()
	depth := 1
	brackDepth := 0
	var lastIdentBeforeBrack string
	for depth > 0 {
		tk := r.next()
		if tk.tok == token.EOF {
			break
		}
		switch tk.tok {
		case token.LPAREN:
			depth++
		case token.RPAREN:
			depth--
		case token.LBRACK:
			brackDepth++
		case token.RBRACK:
			if brackDepth > 0 {
				brackDepth--
			}
		case token.IDENT:
			if depth == 1 && brackDepth == 0 {
				lastIdentBeforeBrack = tk.lit
			}
		}
	}
	if lastIdentBeforeBrack == "_" {
		return ""
	}
	return lastIdentBeforeBrack
}

func scanReturnTypesFromTokens(r *goTokenReader) []string {
	p := r.peek()
	if p.tok == token.LBRACE || p.tok == token.SEMICOLON || p.tok == token.EOF {
		return nil
	}
	if p.tok == token.LPAREN {
		// Parse parenthesized result list: (a, b *T, err error) or (*T, error)
		r.next()
		var groups [][]goToken
		var cur []goToken
		depth := 1
		brack := 0
		brace := 0
		for depth > 0 {
			tk := r.next()
			if tk.tok == token.EOF {
				break
			}
			switch tk.tok {
			case token.LPAREN:
				depth++
				cur = append(cur, tk)
			case token.RPAREN:
				depth--
				if depth == 0 {
					if len(cur) > 0 {
						groups = append(groups, cur)
					}
				} else {
					cur = append(cur, tk)
				}
			case token.LBRACK:
				brack++
				cur = append(cur, tk)
			case token.RBRACK:
				if brack > 0 {
					brack--
				}
				cur = append(cur, tk)
			case token.LBRACE:
				brace++
				cur = append(cur, tk)
			case token.RBRACE:
				if brace > 0 {
					brace--
				}
				cur = append(cur, tk)
			case token.COMMA:
				if depth == 1 && brack == 0 && brace == 0 {
					groups = append(groups, cur)
					cur = nil
				} else {
					cur = append(cur, tk)
				}
			default:
				cur = append(cur, tk)
			}
		}
		return parseResultGroupsFromTokens(groups)
	}
	// Single unparenthesized return type up to '{' or ';' at depth 0.
	var toks []goToken
	paren, brack, brace := 0, 0, 0
	for {
		tk := r.peek()
		if tk.tok == token.EOF {
			break
		}
		if paren == 0 && brack == 0 && brace == 0 && (tk.tok == token.LBRACE || tk.tok == token.SEMICOLON) {
			break
		}
		r.next()
		switch tk.tok {
		case token.LPAREN:
			paren++
		case token.RPAREN:
			if paren > 0 {
				paren--
			}
		case token.LBRACK:
			brack++
		case token.RBRACK:
			if brack > 0 {
				brack--
			}
		case token.LBRACE:
			brace++
		case token.RBRACE:
			if brace > 0 {
				brace--
			}
		}
		toks = append(toks, tk)
	}
	if len(toks) == 0 {
		return nil
	}
	return []string{tokensToTypeString(toks)}
}

func parseResultGroupsFromTokens(groups [][]goToken) []string {
	if len(groups) == 0 {
		return nil
	}
	// Detect named return lists (where at least one group starts with `name <type>`).
	// Wait: in Go, either ALL parameters/results are named or NONE are named.
	// A group of `[IDENT]` followed by a later group `[IDENT, <type...>]` means grouped names `a, b *T`!
	// Walk from right to left to propagate the type to grouped preceding single-ident names.
	isNamed := false
	for _, g := range groups {
		if len(g) >= 2 && g[0].tok == token.IDENT && g[1].tok != token.PERIOD && g[1].tok != token.LBRACK {
			isNamed = true
			break
		}
	}
	out := make([]string, len(groups))
	if !isNamed {
		for i, g := range groups {
			out[i] = tokensToTypeString(g)
		}
		return out
	}
	lastType := ""
	for i := len(groups) - 1; i >= 0; i-- {
		g := groups[i]
		if len(g) >= 2 && g[0].tok == token.IDENT {
			lastType = tokensToTypeString(g[1:])
			out[i] = lastType
		} else if len(g) == 1 && g[0].tok == token.IDENT {
			out[i] = lastType
		} else {
			lastType = tokensToTypeString(g)
			out[i] = lastType
		}
	}
	return out
}

func tokensToTypeString(toks []goToken) string {
	if len(toks) == 0 {
		return ""
	}
	var b strings.Builder
	brackDepth := 0
	for i, tk := range toks {
		switch tk.tok {
		case token.MUL:
			if brackDepth == 0 {
				b.WriteByte('*')
			}
		case token.LBRACK:
			// Distinguish slice `[]T` (preserve) from generic args `T[int]` (strip).
			if b.Len() == 0 || strings.HasSuffix(b.String(), "*") || strings.HasSuffix(b.String(), "]") {
				b.WriteByte('[')
			} else {
				brackDepth++
			}
		case token.RBRACK:
			if brackDepth > 0 {
				brackDepth--
			} else {
				b.WriteByte(']')
			}
		case token.PERIOD:
			if brackDepth == 0 {
				b.WriteByte('.')
			}
		case token.IDENT:
			if brackDepth == 0 {
				b.WriteString(tk.lit)
			}
		case token.MAP:
			if brackDepth == 0 && i == 0 {
				return "map"
			}
		case token.CHAN:
			if brackDepth == 0 && i == 0 {
				return "chan"
			}
		case token.FUNC:
			if brackDepth == 0 && i == 0 {
				return "func"
			}
		case token.STRUCT:
			if brackDepth == 0 && i == 0 {
				return "struct"
			}
		case token.INTERFACE:
			if brackDepth == 0 && i == 0 {
				return "interface"
			}
		}
	}
	return b.String()
}

func scanTypeDeclLarge(r *goTokenReader, src []byte, keywordOff int, addTop func(goASTDecl), addChild func(goASTDecl)) {
	grouped := false
	if r.peek().tok == token.LPAREN {
		grouped = true
		r.next()
	}
	for {
		p := r.peek()
		if p.tok == token.EOF {
			return
		}
		if grouped {
			if p.tok == token.RPAREN {
				r.next()
				return
			}
			if p.tok == token.SEMICOLON {
				r.next()
				continue
			}
		}
		if p.tok != token.IDENT {
			if !grouped {
				return
			}
			r.next()
			continue
		}
		nameTok := r.next()
		specStart := nameTok.off
		if !grouped {
			specStart = keywordOff
		}
		// Optional type params [...]
		if r.peek().tok == token.LBRACK {
			r.next()
			skipBalancedReader(r, token.LBRACK, token.RBRACK)
		}
		isAlias := false
		if r.peek().tok == token.ASSIGN {
			isAlias = true
			r.next()
		}
		kind := "type"
		isIface := false
		var typeExpr string
		var embeds []string
		var children []goASTDecl
		endOff := nameTok.off + len(nameTok.lit)

		switch r.peek().tok {
		case token.STRUCT:
			kind = "struct"
			r.next()
			if r.peek().tok == token.LBRACE {
				r.next()
				endOff, embeds, children = scanStructBodyLarge(r, src, nameTok.lit)
			}
		case token.INTERFACE:
			kind = "interface"
			isIface = true
			r.next()
			if r.peek().tok == token.LBRACE {
				r.next()
				endOff, embeds, children = scanInterfaceBodyLarge(r, src, nameTok.lit)
			}
		default:
			// Consume type expression until ';' or ')' (if grouped) at depth 0.
			var tToks []goToken
			paren, brack, brace := 0, 0, 0
			for {
				tk := r.peek()
				if tk.tok == token.EOF {
					break
				}
				if paren == 0 && brack == 0 && brace == 0 && (tk.tok == token.SEMICOLON || (grouped && tk.tok == token.RPAREN)) {
					break
				}
				r.next()
				endOff = tk.off + max(1, len(tk.lit))
				switch tk.tok {
				case token.LPAREN:
					paren++
				case token.RPAREN:
					if paren > 0 {
						paren--
					}
				case token.LBRACK:
					brack++
				case token.RBRACK:
					if brack > 0 {
						brack--
					}
				case token.LBRACE:
					brace++
				case token.RBRACE:
					if brace > 0 {
						brace--
					}
				}
				tToks = append(tToks, tk)
			}
			typeExpr = tokensToTypeString(tToks)
		}

		if nameTok.lit != "_" {
			line, col := r.lineCol(nameTok.off)
			addTop(goASTDecl{
				Name:          nameTok.lit,
				Kind:          kind,
				IsInterface:   isIface,
				IsAlias:       isAlias,
				StartOff:      specStart,
				EndOff:        endOff,
				BodyStartOff:  -1,
				NameStartOff:  nameTok.off,
				Line:          line,
				Col:           col,
				Preview:       linePreviewAtOffset(src, nameTok.off),
				TypeExpr:      typeExpr,
				EmbeddedTypes: embeds,
			})
			for _, ch := range children {
				addChild(ch)
			}
		}
		if !grouped {
			if r.peek().tok == token.SEMICOLON {
				r.next()
			}
			return
		}
	}
}

func scanStructBodyLarge(r *goTokenReader, src []byte, parentType string) (endOff int, embeds []string, children []goASTDecl) {
	depth := 1
	var lineToks []goToken
	flushField := func() {
		if len(lineToks) == 0 {
			return
		}
		// Strip trailing struct tag string literal.
		toks := lineToks
		if len(toks) > 1 && toks[len(toks)-1].tok == token.STRING {
			toks = toks[:len(toks)-1]
		}
		if len(toks) == 0 {
			lineToks = nil
			return
		}
		// Embedded field: `*T`, `T`, `pkg.T`, `*pkg.T`, `T[X]` (but NOT `items []T` or `items [4]T`).
		isEmbedded := false
		if toks[0].tok == token.MUL {
			isEmbedded = true
		} else if len(toks) == 1 && toks[0].tok == token.IDENT {
			isEmbedded = true
		} else if len(toks) >= 2 && toks[0].tok == token.IDENT {
			if toks[1].tok == token.PERIOD {
				isEmbedded = true
			} else if toks[1].tok == token.LBRACK && toks[len(toks)-1].tok == token.RBRACK && len(toks) >= 3 && toks[2].tok != token.RBRACK {
				isEmbedded = true
			}
		}
		if isEmbedded {
			if ts := tokensToTypeString(toks); ts != "" {
				embeds = append(embeds, ts)
			}
			lineToks = nil
			return
		}
		// Named fields: `a, b Type`
		var names []goToken
		idx := 0
		for idx < len(toks) && toks[idx].tok == token.IDENT {
			names = append(names, toks[idx])
			idx++
			if idx < len(toks) && toks[idx].tok == token.COMMA {
				idx++
				continue
			}
			break
		}
		tStr := tokensToTypeString(toks[idx:])
		fEnd := toks[len(toks)-1].off + max(1, len(toks[len(toks)-1].lit))
		for _, nm := range names {
			if nm.lit == "_" {
				continue
			}
			line, col := r.lineCol(nm.off)
			children = append(children, goASTDecl{
				Name:         nm.lit,
				Kind:         "field",
				ParentType:   parentType,
				StartOff:     toks[0].off,
				EndOff:       fEnd,
				BodyStartOff: -1,
				NameStartOff: nm.off,
				Line:         line,
				Col:          col,
				Preview:      linePreviewAtOffset(src, nm.off),
				TypeExpr:     tStr,
			})
		}
		lineToks = nil
	}

	for depth > 0 {
		tk := r.next()
		if tk.tok == token.EOF {
			endOff = len(src)
			break
		}
		switch tk.tok {
		case token.LBRACE:
			depth++
			lineToks = append(lineToks, tk)
		case token.RBRACE:
			depth--
			if depth == 0 {
				flushField()
				endOff = tk.off + 1
			} else {
				lineToks = append(lineToks, tk)
			}
		case token.SEMICOLON:
			if depth == 1 {
				flushField()
			} else {
				lineToks = append(lineToks, tk)
			}
		default:
			lineToks = append(lineToks, tk)
		}
	}
	return endOff, embeds, children
}

func scanInterfaceBodyLarge(r *goTokenReader, src []byte, parentType string) (endOff int, embeds []string, children []goASTDecl) {
	for {
		p := r.peek()
		if p.tok == token.EOF {
			return len(src), embeds, children
		}
		if p.tok == token.RBRACE {
			rb := r.next()
			return rb.off + 1, embeds, children
		}
		if p.tok == token.SEMICOLON {
			r.next()
			continue
		}
		if p.tok == token.IDENT {
			nameTok := r.next()
			if r.peek().tok == token.LPAREN {
				// Interface method: Name(params) returns
				r.next()
				skipBalancedReader(r, token.LPAREN, token.RPAREN)
				// Scan return types up to ';' or '}'
				var retTypes []string
				if r.peek().tok != token.SEMICOLON && r.peek().tok != token.RBRACE {
					retTypes = scanIfaceReturnTypesFromTokens(r)
				}
				mEnd := nameTok.off + len(nameTok.lit)
				if r.peek().tok == token.SEMICOLON {
					mEnd = r.next().off
				}
				if nameTok.lit != "_" {
					line, col := r.lineCol(nameTok.off)
					children = append(children, goASTDecl{
						Name:         nameTok.lit,
						Kind:         "iface_method",
						ParentType:   parentType,
						IsInterface:  true,
						StartOff:     nameTok.off,
						EndOff:       mEnd,
						BodyStartOff: -1,
						NameStartOff: nameTok.off,
						Line:         line,
						Col:          col,
						Preview:      linePreviewAtOffset(src, nameTok.off),
						ReturnTypes:  retTypes,
					})
				}
				continue
			}
			// Embedded interface or type constraint: `Other` or `pkg.Other`
			toks := []goToken{nameTok}
			paren, brack, brace := 0, 0, 0
			for {
				tk := r.peek()
				if tk.tok == token.EOF {
					break
				}
				if paren == 0 && brack == 0 && brace == 0 && (tk.tok == token.SEMICOLON || tk.tok == token.RBRACE) {
					break
				}
				r.next()
				switch tk.tok {
				case token.LPAREN:
					paren++
				case token.RPAREN:
					if paren > 0 {
						paren--
					}
				case token.LBRACK:
					brack++
				case token.RBRACK:
					if brack > 0 {
						brack--
					}
				case token.LBRACE:
					brace++
				case token.RBRACE:
					if brace > 0 {
						brace--
					}
				}
				toks = append(toks, tk)
			}
			if ts := tokensToTypeString(toks); ts != "" {
				embeds = append(embeds, ts)
			}
			continue
		}
		// Other constraint tokens (e.g. `~int | ~string`): skip until ';' or '}' at depth 0.
		if p.tok == token.LBRACE {
			r.next()
			skipBalancedReader(r, token.LBRACE, token.RBRACE)
		} else {
			r.next()
		}
	}
}

func scanIfaceReturnTypesFromTokens(r *goTokenReader) []string {
	if r.peek().tok == token.LPAREN {
		return scanReturnTypesFromTokens(r)
	}
	var toks []goToken
	paren, brack, brace := 0, 0, 0
	for {
		tk := r.peek()
		if tk.tok == token.EOF {
			break
		}
		if paren == 0 && brack == 0 && brace == 0 && (tk.tok == token.SEMICOLON || tk.tok == token.RBRACE) {
			break
		}
		r.next()
		switch tk.tok {
		case token.LPAREN:
			paren++
		case token.RPAREN:
			if paren > 0 {
				paren--
			}
		case token.LBRACK:
			brack++
		case token.RBRACK:
			if brack > 0 {
				brack--
			}
		case token.LBRACE:
			brace++
		case token.RBRACE:
			if brace > 0 {
				brace--
			}
		}
		toks = append(toks, tk)
	}
	if len(toks) == 0 {
		return nil
	}
	return []string{tokensToTypeString(toks)}
}

func scanValueDeclLarge(r *goTokenReader, src []byte, keywordOff int, kind string, addTop func(goASTDecl)) {
	grouped := false
	if r.peek().tok == token.LPAREN {
		grouped = true
		r.next()
	}
	for {
		p := r.peek()
		if p.tok == token.EOF {
			return
		}
		if grouped {
			if p.tok == token.RPAREN {
				r.next()
				return
			}
			if p.tok == token.SEMICOLON {
				r.next()
				continue
			}
		}
		if p.tok != token.IDENT {
			if !grouped {
				return
			}
			r.next()
			continue
		}
		specStart := p.off
		if !grouped {
			specStart = keywordOff
		}
		var names []goToken
		for r.peek().tok == token.IDENT {
			names = append(names, r.next())
			if r.peek().tok == token.COMMA {
				r.next()
				continue
			}
			break
		}
		// Collect optional explicit type before '=' / ';' / ')'
		var typeToks []goToken
		paren, brack, brace := 0, 0, 0
		seenAssign := false
		endOff := specStart
		if len(names) > 0 {
			last := names[len(names)-1]
			endOff = last.off + len(last.lit)
		}
		for {
			tk := r.peek()
			if tk.tok == token.EOF {
				break
			}
			if paren == 0 && brack == 0 && brace == 0 {
				if tk.tok == token.SEMICOLON || (grouped && tk.tok == token.RPAREN) {
					break
				}
				if tk.tok == token.ASSIGN && !seenAssign {
					seenAssign = true
					r.next()
					continue
				}
			}
			r.next()
			endOff = tk.off + max(1, len(tk.lit))
			switch tk.tok {
			case token.LPAREN:
				paren++
			case token.RPAREN:
				if paren > 0 {
					paren--
				}
			case token.LBRACK:
				brack++
			case token.RBRACK:
				if brack > 0 {
					brack--
				}
			case token.LBRACE:
				brace++
			case token.RBRACE:
				if brace > 0 {
					brace--
				}
			}
			if !seenAssign {
				typeToks = append(typeToks, tk)
			}
		}
		tStr := tokensToTypeString(typeToks)
		for _, nm := range names {
			if nm.lit == "_" {
				continue
			}
			line, col := r.lineCol(nm.off)
			addTop(goASTDecl{
				Name:         nm.lit,
				Kind:         kind,
				StartOff:     specStart,
				EndOff:       endOff,
				BodyStartOff: -1,
				NameStartOff: nm.off,
				Line:         line,
				Col:          col,
				Preview:      linePreviewAtOffset(src, nm.off),
				TypeExpr:     tStr,
			})
		}
		if !grouped {
			if r.peek().tok == token.SEMICOLON {
				r.next()
			}
			return
		}
	}
}

func skipBalancedReader(r *goTokenReader, openTok, closeTok token.Token) {
	depth := 1
	for depth > 0 {
		tk := r.next()
		if tk.tok == token.EOF {
			return
		}
		if tk.tok == openTok {
			depth++
		} else if tk.tok == closeTok {
			depth--
		}
	}
}

func (idx *goASTFileIndex) findEnclosingTopDecl(offset int) *goASTDecl {
	if idx == nil || len(idx.topDeclIndices) == 0 {
		return nil
	}
	// Binary search for the last top-level decl with StartOff <= offset.
	lo, hi := 0, len(idx.topDeclIndices)-1
	pos := -1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		d := &idx.decls[idx.topDeclIndices[mid]]
		if d.StartOff <= offset {
			pos = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if pos < 0 {
		return nil
	}
	// Walk back over grouped decls sharing overlapping ranges (e.g. `var a, b`).
	for i := pos; i >= 0; i-- {
		d := &idx.decls[idx.topDeclIndices[i]]
		if d.StartOff <= offset && offset < d.EndOff {
			return d
		}
		if d.EndOff < offset {
			break
		}
	}
	return nil
}

func offsetInSkipSpans(off int, spans [][2]int) bool {
	if len(spans) == 0 {
		return false
	}
	lo, hi := 0, len(spans)-1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		sp := spans[mid]
		if off < sp[0] {
			hi = mid - 1
		} else if off >= sp[1] {
			lo = mid + 1
		} else {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// AST Navigation (Regular Files & Large Files)
// ---------------------------------------------------------------------------

type goScopeContext struct {
	engine       *Engine
	ctx          context.Context
	sourceAbs    string
	sourceSnap   editor.Snapshot
	sourceIdx    *goASTFileIndex
	activeTags   map[string]bool
	fset         *token.FileSet
	astOffsetSub int // origOff = astOff - astOffsetSub
	nodeStack    []ast.Node
	cursorOff    int // in AST coordinates
	headerDecl   *ast.FuncDecl
	headerFset   *token.FileSet
	headerSub    int // origOff = headerAstOff - headerSub
	deadline     time.Time
}

func (sc *goScopeContext) astOffToOrig(astOff int) int {
	return astOff - sc.astOffsetSub
}

func (sc *goScopeContext) origLocation(origOff int) LocationInfo {
	if origOff < 0 {
		origOff = 0
	}
	if origOff > sc.sourceSnap.Len() {
		origOff = sc.sourceSnap.Len()
	}
	p := sc.sourceSnap.Pos(origOff)
	line := p.Line + 1
	col := p.Col + 1
	preview := ""
	if p.Line >= 0 && p.Line < sc.sourceSnap.LineCount() {
		preview = truncateUTF8(strings.TrimSpace(strings.TrimSuffix(sc.sourceSnap.Line(p.Line), "\r")), astMaxPreviewBytes)
	}
	return LocationInfo{
		Path:    sc.sourceAbs,
		RelPath: sc.engine.virtualRelPathSafe(sc.sourceAbs),
		Line:    line,
		Col:     col,
		Preview: preview,
	}
}

func (e *Engine) astNavigateRegularFile(
	ctx context.Context,
	cleanAbs string,
	snap editor.Snapshot,
	src []byte,
	srcIdx *goASTFileIndex,
	activeTags map[string]bool,
	identStart, identEnd int,
	sym, reason string,
) *SmartNavResult {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, cleanAbs, src, parser.SkipObjectResolution)
	if f == nil {
		return nil
	}
	stack := findASTPathAtOffset(fset, f, identStart)
	if len(stack) == 0 {
		// Cursor is likely inside a comment or non-import string literal.
		return &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
	}
	ident, ok := stack[len(stack)-1].(*ast.Ident)
	if !ok || ident.Name != sym {
		return &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
	}

	sc := &goScopeContext{
		engine:     e,
		ctx:        ctx,
		sourceAbs:  cleanAbs,
		sourceSnap: snap,
		sourceIdx:  srcIdx,
		activeTags: activeTags,
		fset:       fset,
		nodeStack:  stack,
		cursorOff:  identStart,
		deadline:   time.Now().Add(astLargeScanBudget),
	}
	return e.resolveIdentInScopeContext(sc, ident, identStart, sym, reason, true, nil)
}

func snapSliceBytes(snap editor.Snapshot, src []byte, start, end int) []byte {
	n := snap.Len()
	if start < 0 {
		start = 0
	}
	if end > n {
		end = n
	}
	if end <= start {
		return nil
	}
	if src != nil && end <= len(src) {
		return src[start:end]
	}
	return []byte(snap.Slice(start, end))
}

func (e *Engine) astNavigateLargeFile(
	ctx context.Context,
	cleanAbs string,
	snap editor.Snapshot,
	src []byte,
	srcIdx *goASTFileIndex,
	activeTags map[string]bool,
	identStart, identEnd int,
	sym, reason string,
	deadline time.Time,
) *SmartNavResult {
	pkgName := srcIdx.pkgName
	if pkgName == "" {
		pkgName = "main"
	}
	snapLen := snap.Len()

	enclosing := srcIdx.findEnclosingTopDecl(identStart)

	// Case 1: Enclosing function with body <= 128 KiB -> parse exact [StartOff, EndOff) slice.
	if enclosing != nil && (enclosing.Kind == "func" || enclosing.Kind == "method") &&
		enclosing.StartOff >= 0 && enclosing.EndOff <= snapLen && enclosing.EndOff-enclosing.StartOff <= astFullFuncMaxBytes {
		funcSlice := snapSliceBytes(snap, src, enclosing.StartOff, enclosing.EndOff)
		prefix := "package " + pkgName + "\n"
		snippet := make([]byte, 0, len(prefix)+len(funcSlice))
		snippet = append(snippet, prefix...)
		snippet = append(snippet, funcSlice...)

		fset := token.NewFileSet()
		f, _ := parser.ParseFile(fset, cleanAbs, snippet, parser.SkipObjectResolution)
		if f != nil {
			astSub := len(prefix) - enclosing.StartOff
			astCursor := identStart + astSub
			stack := findASTPathAtOffset(fset, f, astCursor)
			if len(stack) == 0 {
				return &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
			}
			if ident, ok := stack[len(stack)-1].(*ast.Ident); ok && ident.Name == sym {
				sc := &goScopeContext{
					engine:       e,
					ctx:          ctx,
					sourceAbs:    cleanAbs,
					sourceSnap:   snap,
					sourceIdx:    srcIdx,
					activeTags:   activeTags,
					fset:         fset,
					astOffsetSub: astSub,
					nodeStack:    stack,
					cursorOff:    astCursor,
					deadline:     deadline,
				}
				return e.resolveIdentInScopeContext(sc, ident, identStart, sym, reason, true, nil)
			}
			return &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
		}
	}

	// Case 2: Huge function (body > 128 KiB), e.g., 3 MiB TestBig at start, middle, or end!
	if enclosing != nil && (enclosing.Kind == "func" || enclosing.Kind == "method") && enclosing.BodyStartOff >= 0 {
		return e.astNavigateHugeFunc(ctx, cleanAbs, snap, src, srcIdx, enclosing, activeTags, identStart, identEnd, sym, reason, deadline)
	}

	// Case 3: Cursor outside functions (e.g. top-level var/const/type or comments).
	// Case 3a: Enclosing non-func declaration <= 128 KiB -> parse its exact slice with go/parser
	// so comments/strings are rejected and composite literals / selectors resolve accurately.
	if enclosing != nil && (enclosing.Kind == "var" || enclosing.Kind == "const" || enclosing.Kind == "type" || enclosing.Kind == "struct" || enclosing.Kind == "interface") &&
		enclosing.StartOff >= 0 && enclosing.EndOff <= snapLen && enclosing.EndOff-enclosing.StartOff <= astFullFuncMaxBytes {
		declSlice := snapSliceBytes(snap, src, enclosing.StartOff, enclosing.EndOff)
		kw := enclosing.Kind
		if kw == "struct" || kw == "interface" {
			kw = "type"
		}
		trimmed := bytes.TrimLeft(declSlice, " \t\r\n")
		needsKw := !(bytes.HasPrefix(trimmed, []byte(kw+" ")) || bytes.HasPrefix(trimmed, []byte(kw+"\t")) || bytes.HasPrefix(trimmed, []byte(kw+"(")))
		prefix := "package " + pkgName + "\n"
		if needsKw {
			prefix += kw + " "
		}
		snippet := make([]byte, 0, len(prefix)+len(declSlice)+1)
		snippet = append(snippet, prefix...)
		snippet = append(snippet, declSlice...)
		snippet = append(snippet, '\n')

		fset := token.NewFileSet()
		f, _ := parser.ParseFile(fset, cleanAbs, snippet, parser.SkipObjectResolution)
		if f != nil {
			astSub := len(prefix) - enclosing.StartOff
			astCursor := identStart + astSub
			stack := findASTPathAtOffset(fset, f, astCursor)
			if len(stack) == 0 {
				return &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
			}
			if ident, ok := stack[len(stack)-1].(*ast.Ident); ok && ident.Name == sym {
				sc := &goScopeContext{
					engine:       e,
					ctx:          ctx,
					sourceAbs:    cleanAbs,
					sourceSnap:   snap,
					sourceIdx:    srcIdx,
					activeTags:   activeTags,
					fset:         fset,
					astOffsetSub: astSub,
					nodeStack:    stack,
					cursorOff:    astCursor,
					deadline:     deadline,
				}
				return e.resolveIdentInScopeContext(sc, ident, identStart, sym, reason, true, nil)
			}
			// Cursor landed on a non-identifier AST node (e.g. BasicLit string/raw string).
			return &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
		}
	}

	// Verify lexically that identStart is an actual Go identifier token (not inside a
	// line comment, block comment, or string/raw-string literal).
	if !isOffsetGoIdentAtTopLevel(snap, src, srcIdx, identStart, sym) {
		return &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
	}

	lookbackStart := max(0, identStart-1024)
	lookbackSeg := snapSliceBytes(snap, src, lookbackStart, identStart)
	selExpr, isSelector := extractSelectorBeforeOffset(lookbackSeg, 0, len(lookbackSeg))
	if isSelector && selExpr != nil {
		sc := &goScopeContext{
			engine:     e,
			ctx:        ctx,
			sourceAbs:  cleanAbs,
			sourceSnap: snap,
			sourceIdx:  srcIdx,
			activeTags: activeTags,
			deadline:   deadline,
		}
		return e.resolveSelectorExpr(sc, selExpr, sym, reason, true, nil)
	}
	sc := &goScopeContext{
		engine:     e,
		ctx:        ctx,
		sourceAbs:  cleanAbs,
		sourceSnap: snap,
		sourceIdx:  srcIdx,
		activeTags: activeTags,
		deadline:   deadline,
	}
	return e.resolvePackageOrImportIdent(sc, identStart, sym, reason, true, nil)
}

// isOffsetGoIdentAtTopLevel scans a clean lexical window ending at identStart's
// line with go/scanner to verify identStart is a real token.IDENT (not inside a
// comment, string literal, or raw string literal).
func isOffsetGoIdentAtTopLevel(snap editor.Snapshot, src []byte, srcIdx *goASTFileIndex, identStart int, sym string) bool {
	if offsetInSkipSpans(identStart, srcIdx.largeSkipSpans) {
		return false
	}
	snapLen := snap.Len()
	if identStart < 0 || identStart >= snapLen {
		return false
	}
	winStart := max(0, identStart-4096)
	// Prefer starting at the end of the nearest preceding top-level declaration
	// (guaranteed clean lexical boundary) when within astHugeWindowBefore.
	if srcIdx != nil && len(srcIdx.topDeclIndices) > 0 {
		lo, hi := 0, len(srcIdx.topDeclIndices)-1
		pos := -1
		for lo <= hi {
			mid := lo + (hi-lo)/2
			d := &srcIdx.decls[srcIdx.topDeclIndices[mid]]
			if d.StartOff <= identStart {
				pos = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		if pos >= 0 {
			d := &srcIdx.decls[srcIdx.topDeclIndices[pos]]
			if d.EndOff <= identStart && identStart-d.EndOff <= astHugeWindowBefore {
				winStart = d.EndOff
			} else if d.StartOff <= identStart && identStart-d.StartOff <= astHugeWindowBefore {
				winStart = d.StartOff
			}
		}
	}
	// Never start inside a recorded huge skip span.
	for _, sp := range srcIdx.largeSkipSpans {
		if winStart >= sp[0] && winStart < sp[1] {
			winStart = min(identStart, sp[1])
			break
		}
	}
	winEnd := min(snapLen, identStart+len(sym)+256)
	raw := snapSliceBytes(snap, src, winStart, winEnd)
	relCursor := identStart - winStart
	if relCursor < 0 || relCursor >= len(raw) {
		return false
	}
	// Snap end to end of cursor's line so comments/strings on that line terminate cleanly.
	if nl := bytes.IndexByte(raw[relCursor:], '\n'); nl >= 0 {
		raw = raw[:relCursor+nl+1]
	}

	cleanStart := 0
	for attempt := 0; attempt < 2; attempt++ {
		if cleanStart > relCursor || cleanStart >= len(raw) {
			return false
		}
		seg := raw[cleanStart:]
		target := relCursor - cleanStart
		fset := token.NewFileSet()
		tf := fset.AddFile("", fset.Base(), len(seg))
		var sc scanner.Scanner
		sc.Init(tf, seg, nil, scanner.ScanComments)

		strayBacktick := -1
		for {
			pos, tok, lit := sc.Scan()
			if tok == token.EOF {
				break
			}
			off := tf.Offset(pos)
			tokEnd := off + max(1, len(lit))
			if tok == token.COMMENT || tok == token.CHAR {
				if target >= off && target < tokEnd {
					return false
				}
				continue
			}
			if tok == token.STRING {
				if target >= off && target < tokEnd {
					if attempt == 0 && strings.HasPrefix(lit, "`") && !strings.HasSuffix(lit, "`") && off < target {
						strayBacktick = off + 1
						break
					}
					return false
				}
				continue
			}
			if tok == token.IDENT && off == target && lit == sym {
				return true
			}
			if off > target {
				break
			}
		}
		if strayBacktick > 0 {
			cleanStart += strayBacktick
			continue
		}
		return false
	}
	return false
}

func (e *Engine) astNavigateHugeFunc(
	ctx context.Context,
	cleanAbs string,
	snap editor.Snapshot,
	src []byte,
	srcIdx *goASTFileIndex,
	enclosing *goASTDecl,
	activeTags map[string]bool,
	identStart, identEnd int,
	sym, reason string,
	deadline time.Time,
) *SmartNavResult {
	pkgName := srcIdx.pkgName
	if pkgName == "" {
		pkgName = "main"
	}
	snapLen := snap.Len()

	// 1. Parse function signature header: [enclosing.StartOff, enclosing.BodyStartOff) + " {}\n".
	var headerDecl *ast.FuncDecl
	var headerFset *token.FileSet
	headerSub := 0
	if enclosing.StartOff >= 0 && enclosing.BodyStartOff > enclosing.StartOff && enclosing.BodyStartOff <= snapLen {
		sigSlice := snapSliceBytes(snap, src, enclosing.StartOff, enclosing.BodyStartOff)
		prefix := "package " + pkgName + "\n"
		sigBuf := make([]byte, 0, len(prefix)+len(sigSlice)+4)
		sigBuf = append(sigBuf, prefix...)
		sigBuf = append(sigBuf, sigSlice...)
		sigBuf = append(sigBuf, " {}\n"...)
		hf := token.NewFileSet()
		if parsed, _ := parser.ParseFile(hf, cleanAbs, sigBuf, parser.SkipObjectResolution); parsed != nil {
			for _, d := range parsed.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok {
					headerDecl = fd
					headerFset = hf
					headerSub = len(prefix) - enclosing.StartOff
					break
				}
			}
		}
	}

	// If cursor is inside the function signature itself (before BodyStartOff):
	if identStart < enclosing.BodyStartOff && headerDecl != nil && headerFset != nil {
		astCursor := identStart + headerSub
		stack := findASTPathAtOffset(headerFset, headerDecl, astCursor)
		if len(stack) > 0 {
			if ident, ok := stack[len(stack)-1].(*ast.Ident); ok && ident.Name == sym {
				sc := &goScopeContext{
					engine:       e,
					ctx:          ctx,
					sourceAbs:    cleanAbs,
					sourceSnap:   snap,
					sourceIdx:    srcIdx,
					activeTags:   activeTags,
					fset:         headerFset,
					astOffsetSub: headerSub,
					nodeStack:    stack,
					cursorOff:    astCursor,
					headerDecl:   headerDecl,
					headerFset:   headerFset,
					headerSub:    headerSub,
					deadline:     deadline,
				}
				return e.resolveIdentInScopeContext(sc, ident, identStart, sym, reason, true, nil)
			}
		}
	}

	// 2. Build a clean local window [winStart, winEnd) inside the function body around identStart
	// without materializing the entire multi-MiB snapshot on warm cache hits.
	bodyStart := enclosing.BodyStartOff + 1
	bodyEnd := enclosing.EndOff - 1
	if bodyEnd < bodyStart || bodyEnd > snapLen {
		bodyEnd = snapLen
	}
	winStart := max(bodyStart, identStart-astHugeWindowBefore)
	winEnd := min(bodyEnd, identEnd+astHugeWindowAfter)

	// Avoid landing inside a recorded large raw string or block comment.
	for _, sp := range srcIdx.largeSkipSpans {
		if winStart >= sp[0] && winStart < sp[1] {
			winStart = min(identStart, sp[1])
			break
		}
	}

	// Slice just the local window (+ small trailing pad to snap winEnd to EOL).
	rawEnd := min(bodyEnd, winEnd+512)
	winRaw := snapSliceBytes(snap, src, winStart, rawEnd)
	relIdent := identStart - winStart
	relWinEnd := winEnd - winStart
	if relWinEnd > len(winRaw) {
		relWinEnd = len(winRaw)
	}
	// Snap winStart forward to start of next line when not at bodyStart.
	relStart := 0
	if winStart > bodyStart && relIdent > 0 && relIdent <= len(winRaw) {
		if nl := bytes.IndexByte(winRaw[:relIdent], '\n'); nl >= 0 {
			relStart = nl + 1
		}
	}
	// Snap winEnd forward to end of line.
	if relWinEnd < len(winRaw) {
		if nl := bytes.IndexByte(winRaw[relWinEnd:], '\n'); nl >= 0 {
			relWinEnd += nl
		}
	}

	// Refine relStart within winRaw using go/scanner.
	cleanRelStart, closers, cursorInNonCode := prepareCleanWindow(winRaw, relStart, relWinEnd, relIdent)
	if cursorInNonCode {
		return &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
	}
	cleanWinStart := winStart + cleanRelStart

	// Lazy earlier-body shadow checker: only materializes [bodyStart, stopOff) when
	// resolving a symbol declared outside the local window.
	var cachedEarlier []byte
	cachedEarlierEnd := -1
	makeShadowChecker := func(stopOff int) func(string) (bool, bool) {
		return func(name string) (unshadowed bool, timedOut bool) {
			if stopOff <= bodyStart {
				return true, false
			}
			var region []byte
			if src != nil && stopOff <= len(src) {
				region = src[bodyStart:stopOff]
			} else {
				if cachedEarlierEnd != stopOff {
					cachedEarlier = []byte(snap.Slice(bodyStart, stopOff))
					cachedEarlierEnd = stopOff
				}
				region = cachedEarlier
			}
			mayShadow, completed := earlierBodyMayShadow(region, 0, len(region), name, deadline, ctx)
			if !completed {
				return false, true
			}
			return !mayShadow, false
		}
	}
	shadowChecker := makeShadowChecker(cleanWinStart)

	// Try parsing wrapped local window with go/parser.
	prefix := "package " + pkgName + "\nfunc _gode_win() {\n"
	winSeg := winRaw[cleanRelStart:relWinEnd]
	var winBuf bytes.Buffer
	winBuf.Grow(len(prefix) + len(winSeg) + len(closers) + 8)
	winBuf.WriteString(prefix)
	winBuf.Write(winSeg)
	winBuf.WriteByte('\n')
	winBuf.WriteString(closers)
	winBuf.WriteString("\n}\n")

	winFset := token.NewFileSet()
	winFile, _ := parser.ParseFile(winFset, cleanAbs, winBuf.Bytes(), parser.SkipObjectResolution)
	winSub := len(prefix) - cleanWinStart
	astCursor := identStart + winSub

	if winFile != nil {
		stack := findASTPathAtOffset(winFset, winFile, astCursor)
		if len(stack) > 0 {
			if ident, ok := stack[len(stack)-1].(*ast.Ident); ok && ident.Name == sym {
				sc := &goScopeContext{
					engine:       e,
					ctx:          ctx,
					sourceAbs:    cleanAbs,
					sourceSnap:   snap,
					sourceIdx:    srcIdx,
					activeTags:   activeTags,
					fset:         winFset,
					astOffsetSub: winSub,
					nodeStack:    stack,
					cursorOff:    astCursor,
					headerDecl:   headerDecl,
					headerFset:   headerFset,
					headerSub:    headerSub,
					deadline:     deadline,
				}
				return e.resolveIdentInScopeContext(sc, ident, identStart, sym, reason, cleanWinStart <= bodyStart, shadowChecker)
			}
		}
	}

	// Second attempt for mid-composite-literal closures (e.g. `{name: "c50000", fn: func() { x := 1; x.Save() }}`
	// in the middle of a 3 MiB table-driven slice): find the innermost enclosing `{` before cursor in
	// [cleanRelStart, relIdent) and parse that focused block cleanly.
	if innerRelStart, innerIsFuncLit := findInnermostEnclosingBlockStart(winRaw, cleanRelStart, relIdent); innerRelStart > cleanRelStart {
		innerStart := winStart + innerRelStart
		innerSeg := winRaw[innerRelStart:relWinEnd]
		innerClosers := computeMatchingClosers(innerSeg)
		var innerPrefix string
		var innerSuffix string
		if innerIsFuncLit {
			innerPrefix = "package " + pkgName + "\nvar _ = "
			innerSuffix = "\n" + innerClosers + "\n"
		} else {
			innerPrefix = "package " + pkgName + "\nfunc _gode_inner() "
			innerSuffix = "\n" + innerClosers + "\n"
		}
		var ib bytes.Buffer
		ib.Grow(len(innerPrefix) + len(innerSeg) + len(innerSuffix))
		ib.WriteString(innerPrefix)
		ib.Write(innerSeg)
		ib.WriteString(innerSuffix)
		iFset := token.NewFileSet()
		iFile, _ := parser.ParseFile(iFset, cleanAbs, ib.Bytes(), parser.SkipObjectResolution)
		iSub := len(innerPrefix) - innerStart
		iCursor := identStart + iSub
		if iFile != nil {
			stack := findASTPathAtOffset(iFset, iFile, iCursor)
			if len(stack) > 0 {
				if ident, ok := stack[len(stack)-1].(*ast.Ident); ok && ident.Name == sym {
					sc := &goScopeContext{
						engine:       e,
						ctx:          ctx,
						sourceAbs:    cleanAbs,
						sourceSnap:   snap,
						sourceIdx:    srcIdx,
						activeTags:   activeTags,
						fset:         iFset,
						astOffsetSub: iSub,
						nodeStack:    stack,
						cursorOff:    iCursor,
						headerDecl:   headerDecl,
						headerFset:   headerFset,
						headerSub:    headerSub,
						deadline:     deadline,
					}
					return e.resolveIdentInScopeContext(sc, ident, identStart, sym, reason, false, makeShadowChecker(innerStart))
				}
			}
		}
	}

	// Fallback if local window was mid-composite-literal and didn't produce a clean statement wrapper.
	sc := &goScopeContext{
		engine:     e,
		ctx:        ctx,
		sourceAbs:  cleanAbs,
		sourceSnap: snap,
		sourceIdx:  srcIdx,
		activeTags: activeTags,
		headerDecl: headerDecl,
		headerFset: headerFset,
		headerSub:  headerSub,
		deadline:   deadline,
	}

	if selExpr, isSelector := extractSelectorBeforeOffset(winRaw, cleanRelStart, relIdent); isSelector && selExpr != nil {
		return e.resolveSelectorExpr(sc, selExpr, sym, reason, cleanWinStart <= bodyStart, shadowChecker)
	}

	// Check function signature header params/receiver/named returns.
	if headerDecl != nil && headerFset != nil {
		if hLoc, hOff, ok := findDeclInFuncSignature(sc, headerDecl, headerFset, headerSub, sym); ok {
			unshadowed, timedOut := shadowChecker(sym)
			res := &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
			if hOff == identStart {
				res.Direct = &hLoc
				res.IsSelfDeclaration = true
				res.Confidence = NavConfidenceExact
				return res
			}
			if unshadowed {
				res.Direct = &hLoc
				res.Confidence = NavConfidenceExact
			} else {
				res.Choices = []NavChoice{{Location: hLoc, Kind: "def"}}
				res.Confidence = NavConfidenceCandidate
				if timedOut {
					res.StopReason = "scan budget exceeded"
				}
			}
			return res
		}
	}

	return e.resolvePackageOrImportIdent(sc, identStart, sym, reason, cleanWinStart <= bodyStart, shadowChecker)
}

// prepareCleanWindow scans src[winStart:winEnd] with go/scanner to:
//  1. Detect if cursor is inside a comment or string literal (cursorInNonCode=true).
//  2. Recover from a stray backtick raw string straddling winStart.
//  3. Find the last unmatched closing delimiter ('}', ')', ']') before identStart
//     and advance cleanStart right after it so wrapping in `func _gode_win() {` parses cleanly.
//  4. Compute matching closing delimiters needed at winEnd.
func prepareCleanWindow(src []byte, winStart, winEnd, identStart int) (cleanStart int, closers string, cursorInNonCode bool) {
	cleanStart = winStart
	for attempt := 0; attempt < 2; attempt++ {
		if cleanStart >= winEnd || cleanStart > identStart {
			return cleanStart, "", false
		}
		seg := src[cleanStart:winEnd]
		relCursor := identStart - cleanStart
		fset := token.NewFileSet()
		tf := fset.AddFile("", fset.Base(), len(seg))
		var sc scanner.Scanner
		sc.Init(tf, seg, nil, scanner.ScanComments)

		var openStack []byte
		lastReset := -1
		strayBacktickEnd := -1
		inNonCode := false

		for {
			pos, tok, lit := sc.Scan()
			if tok == token.EOF {
				break
			}
			off := tf.Offset(pos)
			tokEnd := off + max(1, len(lit))
			if tok == token.COMMENT {
				if relCursor >= off && relCursor < tokEnd {
					inNonCode = true
				}
				continue
			}
			if tok == token.STRING || tok == token.CHAR {
				if relCursor >= off && relCursor < tokEnd {
					// If attempt==0 and this is an unterminated raw string starting at a stray
					// closing backtick before relCursor, retry starting after that backtick.
					if attempt == 0 && tok == token.STRING && strings.HasPrefix(lit, "`") && !strings.HasSuffix(lit, "`") && off < relCursor {
						strayBacktickEnd = off + 1
						break
					}
					inNonCode = true
				}
				continue
			}
			switch tok {
			case token.LBRACE:
				openStack = append(openStack, '}')
			case token.LPAREN:
				openStack = append(openStack, ')')
			case token.LBRACK:
				openStack = append(openStack, ']')
			case token.RBRACE, token.RPAREN, token.RBRACK:
				expected := byte('}')
				if tok == token.RPAREN {
					expected = ')'
				} else if tok == token.RBRACK {
					expected = ']'
				}
				if len(openStack) > 0 && openStack[len(openStack)-1] == expected {
					openStack = openStack[:len(openStack)-1]
				} else if off < relCursor {
					openStack = openStack[:0]
					lastReset = off + 1
				}
			}
		}

		if strayBacktickEnd > 0 {
			cleanStart += strayBacktickEnd
			continue
		}
		if inNonCode {
			return cleanStart, "", true
		}
		if lastReset > 0 {
			nextStart := cleanStart + lastReset
			// Advance past trailing commas/newlines/whitespace after the unmatched closer.
			for nextStart < identStart && (src[nextStart] == ',' || src[nextStart] == ';' || src[nextStart] == ' ' || src[nextStart] == '\t' || src[nextStart] == '\r' || src[nextStart] == '\n') {
				nextStart++
			}
			cleanStart = nextStart
			// Recompute matching closers for the trimmed cleanStart..winEnd.
			closers = computeMatchingClosers(src[cleanStart:winEnd])
			return cleanStart, closers, false
		}
		var b strings.Builder
		for i := len(openStack) - 1; i >= 0; i-- {
			b.WriteByte(openStack[i])
		}
		return cleanStart, b.String(), false
	}
	return cleanStart, "", false
}

func computeMatchingClosers(seg []byte) string {
	fset := token.NewFileSet()
	tf := fset.AddFile("", fset.Base(), len(seg))
	var sc scanner.Scanner
	sc.Init(tf, seg, nil, 0)
	var stack []byte
	for {
		_, tok, _ := sc.Scan()
		if tok == token.EOF {
			break
		}
		switch tok {
		case token.LBRACE:
			stack = append(stack, '}')
		case token.LPAREN:
			stack = append(stack, ')')
		case token.LBRACK:
			stack = append(stack, ']')
		case token.RBRACE:
			if len(stack) > 0 && stack[len(stack)-1] == '}' {
				stack = stack[:len(stack)-1]
			}
		case token.RPAREN:
			if len(stack) > 0 && stack[len(stack)-1] == ')' {
				stack = stack[:len(stack)-1]
			}
		case token.RBRACK:
			if len(stack) > 0 && stack[len(stack)-1] == ']' {
				stack = stack[:len(stack)-1]
			}
		}
	}
	var b strings.Builder
	for i := len(stack) - 1; i >= 0; i-- {
		b.WriteByte(stack[i])
	}
	return b.String()
}

// findInnermostEnclosingBlockStart scans src[winStart:identStart] with go/scanner
// to locate the innermost unclosed '{' (or its preceding `func(...)` header) that
// encloses identStart.
func findInnermostEnclosingBlockStart(src []byte, winStart, identStart int) (startOff int, isFuncLit bool) {
	if identStart <= winStart || winStart < 0 || identStart > len(src) {
		return -1, false
	}
	seg := src[winStart:identStart]
	fset := token.NewFileSet()
	tf := fset.AddFile("", fset.Base(), len(seg))
	var sc scanner.Scanner
	sc.Init(tf, seg, nil, 0)

	var toks []goToken
	var braceIdxStack []int
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		idx := len(toks)
		toks = append(toks, goToken{tok: tok, lit: lit, off: tf.Offset(pos)})
		if tok == token.LBRACE {
			braceIdxStack = append(braceIdxStack, idx)
		} else if tok == token.RBRACE && len(braceIdxStack) > 0 {
			braceIdxStack = braceIdxStack[:len(braceIdxStack)-1]
		}
	}
	if len(braceIdxStack) == 0 {
		return -1, false
	}
	bIdx := braceIdxStack[len(braceIdxStack)-1]
	// Walk backwards from '{' to check if it belongs to a `func(...) ... {` literal.
	paren := 0
	for i := bIdx - 1; i >= 0; i-- {
		switch toks[i].tok {
		case token.RPAREN:
			paren++
		case token.LPAREN:
			if paren > 0 {
				paren--
			} else {
				return winStart + toks[bIdx].off, false
			}
		case token.FUNC:
			if paren == 0 {
				return winStart + toks[i].off, true
			}
		case token.SEMICOLON, token.LBRACE, token.RBRACE, token.COLON, token.COMMA, token.ASSIGN, token.DEFINE:
			if paren == 0 {
				return winStart + toks[bIdx].off, false
			}
		}
	}
	return winStart + toks[bIdx].off, false
}

// earlierBodyMayShadow scans src[bodyStart:winStart] using SIMD bytes.Index for
// any occurrence of ident that appears in a declaration position (:=, var, const,
// type, closure param, or var/const block entry). Respects ctx and deadline.
func earlierBodyMayShadow(src []byte, bodyStart, winStart int, ident string, deadline time.Time, ctx context.Context) (mayShadow bool, completed bool) {
	if winStart <= bodyStart || ident == "" {
		return false, true
	}
	needle := []byte(ident)
	region := src[bodyStart:winStart]
	pos := 0
	checks := 0
	for pos < len(region) {
		checks++
		if checks&63 == 0 {
			if ctx != nil && ctx.Err() != nil {
				return false, false
			}
			if !deadline.IsZero() && time.Now().After(deadline) {
				return false, false
			}
		}
		idx := bytes.Index(region[pos:], needle)
		if idx < 0 {
			return false, true
		}
		abs := pos + idx
		end := abs + len(needle)
		pos = end

		// Verify whole-identifier UTF-8 boundaries.
		if abs > 0 {
			r, _ := utf8.DecodeLastRune(region[:abs])
			if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
				continue
			}
		}
		if end < len(region) {
			r, _ := utf8.DecodeRune(region[end:])
			if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
				continue
			}
		}

		// Fast zero-allocation exclusion: inside a Go function body, an identifier
		// immediately followed (ignoring spaces/tabs) by '(' or '.' can never be a
		// var/const/type/short-decl/param declaration of that identifier.
		j := end
		for j < len(region) && (region[j] == ' ' || region[j] == '\t') {
			j++
		}
		if j < len(region) && (region[j] == '(' || region[j] == '.') {
			continue
		}

		// Extract the containing line and check with go/scanner whether ident could be declared here.
		lineStart := abs
		for lineStart > 0 && region[lineStart-1] != '\n' {
			lineStart--
		}
		lineEnd := end
		for lineEnd < len(region) && region[lineEnd] != '\n' {
			lineEnd++
		}
		if lineMayDeclareIdent(region[lineStart:lineEnd], abs-lineStart, ident) {
			return true, true
		}
	}
	return false, true
}

func lineMayDeclareIdent(line []byte, identRelOff int, ident string) bool {
	fset := token.NewFileSet()
	tf := fset.AddFile("", fset.Base(), len(line))
	var sc scanner.Scanner
	sc.Init(tf, line, nil, 0)

	var toks []goToken
	targetIdx := -1
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		// Drop auto-inserted semicolons, but keep explicit ';' statement separators.
		if tok == token.SEMICOLON && lit != ";" {
			continue
		}
		off := tf.Offset(pos)
		if tok == token.IDENT && lit == ident && off == identRelOff {
			targetIdx = len(toks)
		}
		toks = append(toks, goToken{tok: tok, lit: lit, off: off})
	}
	if targetIdx < 0 {
		// Occurrence was inside a comment or string literal on this line.
		return false
	}

	isTypeStartToken := func(t token.Token) bool {
		switch t {
		case token.IDENT, token.MUL, token.LBRACK, token.MAP, token.CHAN,
			token.FUNC, token.STRUCT, token.INTERFACE, token.ELLIPSIS, token.ARROW:
			return true
		}
		return false
	}

	// 1. Check for enclosing `func(...)` parameter or named return declaration on the
	// same line (e.g. `fn := func(helper func()) {`, `go func(a, helper int) {`,
	// `var f = func() (helper int) {`). Find the nearest preceding `func` with no
	// `{` between it and targetIdx.
	lastFuncIdx := -1
	for i := targetIdx - 1; i >= 0; i-- {
		if toks[i].tok == token.LBRACE || toks[i].tok == token.SEMICOLON {
			break
		}
		if toks[i].tok == token.FUNC {
			lastFuncIdx = i
			break
		}
	}
	if lastFuncIdx >= 0 {
		// Inside a `func(...)` signature before `{`: if targetIdx is preceded by `(` or `,`
		// and followed by `,` or any type-start token, it may declare a param or named return.
		prevTok := toks[targetIdx-1].tok
		if (prevTok == token.LPAREN || prevTok == token.COMMA) && targetIdx+1 < len(toks) {
			nextTok := toks[targetIdx+1].tok
			if nextTok == token.COMMA || isTypeStartToken(nextTok) {
				return true
			}
		}
	}

	// 2. Check for `var`, `const`, or `type` declaration keyword in the same statement
	// before targetIdx (without `=`, `:=`, or `{` between that keyword and targetIdx).
	lastDeclKw := -1
	for i := targetIdx - 1; i >= 0; i-- {
		switch toks[i].tok {
		case token.SEMICOLON, token.LBRACE, token.ASSIGN, token.DEFINE:
			i = 0 // stop searching before statement/RHS boundary
		case token.VAR, token.CONST, token.TYPE:
			lastDeclKw = i
			i = 0
		}
	}
	if lastDeclKw >= 0 {
		return true
	}

	// 3. Check for `:=` after targetIdx in the same statement (before `{` or explicit `;`).
	for i := targetIdx + 1; i < len(toks); i++ {
		if toks[i].tok == token.DEFINE {
			return true
		}
		if toks[i].tok == token.LBRACE || toks[i].tok == token.SEMICOLON {
			break
		}
	}

	// 4. Check for `var ( ... )` / `const ( ... )` / `type ( ... )` or multi-line
	// `func(\n  helper func(),\n)` parameter lines.
	atStmtStart := targetIdx == 0 || toks[targetIdx-1].tok == token.SEMICOLON
	if atStmtStart && targetIdx+1 < len(toks) {
		nextTok := toks[targetIdx+1].tok
		if nextTok == token.ASSIGN || nextTok == token.COMMA || isTypeStartToken(nextTok) {
			return true
		}
	}
	if targetIdx > 0 && toks[targetIdx-1].tok == token.COMMA && targetIdx+1 < len(toks) {
		nextTok := toks[targetIdx+1].tok
		if nextTok != token.MUL && isTypeStartToken(nextTok) {
			return true
		}
		if nextTok == token.MUL && targetIdx+2 < len(toks) && isTypeStartToken(toks[targetIdx+2].tok) {
			// Distinguish `a int, helper *T` from multiplication inside call args `foo(a, helper * x)`
			// conservatively: if no `(` precedes targetIdx on this line, it may be a multi-line param.
			hasOpenParen := false
			for i := 0; i < targetIdx; i++ {
				if toks[i].tok == token.LPAREN {
					hasOpenParen = true
					break
				}
			}
			if !hasOpenParen {
				return true
			}
		}
	}

	return false
}

// ---------------------------------------------------------------------------
// AST Path & Scope Resolution
// ---------------------------------------------------------------------------

func findASTPathAtOffset(fset *token.FileSet, root ast.Node, off int) []ast.Node {
	var best []ast.Node
	bestSpan := -1
	var cur []ast.Node
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			if len(cur) > 0 {
				cur = cur[:len(cur)-1]
			}
			return false
		}
		if !n.Pos().IsValid() || !n.End().IsValid() {
			cur = append(cur, n)
			return true
		}
		s := fset.PositionFor(n.Pos(), false).Offset
		e := fset.PositionFor(n.End(), false).Offset
		if off < s || off >= e {
			return false
		}
		cur = append(cur, n)
		span := e - s
		if len(best) == 0 || len(cur) > len(best) || (len(cur) == len(best) && (bestSpan < 0 || span < bestSpan)) {
			best = append(best[:0], cur...)
			bestSpan = span
		}
		return true
	})
	return best
}

func (sc *goScopeContext) atASTNode(n ast.Node) *goScopeContext {
	if sc == nil || sc.fset == nil || len(sc.nodeStack) == 0 || n == nil || !n.Pos().IsValid() {
		return sc
	}
	root := sc.nodeStack[0]
	if root == nil || !root.Pos().IsValid() || !root.End().IsValid() {
		return sc
	}
	pos := sc.fset.PositionFor(n.Pos(), false)
	if !pos.IsValid() {
		return sc
	}
	rootStart := sc.fset.PositionFor(root.Pos(), false).Offset
	rootEnd := sc.fset.PositionFor(root.End(), false).Offset
	if pos.Offset < rootStart || pos.Offset >= rootEnd {
		return sc
	}
	stack := findASTPathAtOffset(sc.fset, root, pos.Offset)
	if len(stack) == 0 {
		return sc
	}
	cp := *sc
	cp.nodeStack = stack
	cp.cursorOff = pos.Offset
	return &cp
}

func isPackageLevelSymbol(d *goASTDecl) bool {
	return d != nil && d.ParentType == "" && d.ReceiverType == "" && d.Kind != "method"
}

type localVarBinding struct {
	name          string
	origOff       int
	typeExpr      ast.Expr // explicit type if any (or TypeSpec.Type)
	initExpr      ast.Expr // RHS initializer expr (single or multi-return call)
	assignIdx     int      // index in multi-return LHS (-1 if 1-to-1)
	multiLHS      bool     // true if len(LHS) > 1 && len(RHS) == 1
	rangeKey      bool     // true if range key
	rangeVal      bool     // true if range value
	rangeX        ast.Expr // range expression
	typeSwVar     bool     // true if type switch `v := x.(type)`
	caseType      ast.Expr // single case clause type for type switch
	fromShortDecl bool     // true if declared via `:=`
	isTypeSpec    bool     // true if declared via local `type T ...`
	isTypeAlias   bool     // true if declared via local `type T = ...`
	fromHeader    bool     // true if AST nodes belong to sc.headerFset instead of sc.fset
}

func (e *Engine) resolveIdentInScopeContext(
	sc *goScopeContext,
	ident *ast.Ident,
	origIdentStart int,
	sym, reason string,
	fullFuncParsed bool,
	shadowChecker func(string) (unshadowed bool, timedOut bool),
) *SmartNavResult {
	// Check parent node to detect selector `X.Sel` or composite literal field key `T{Field: val}`.
	var parent ast.Node
	if len(sc.nodeStack) >= 2 {
		parent = sc.nodeStack[len(sc.nodeStack)-2]
	}

	// Form C: Selector `X.Sel` (cursor on `Sel`).
	if sel, ok := parent.(*ast.SelectorExpr); ok && sel.Sel == ident {
		return e.resolveSelectorExpr(sc, sel.X, sym, reason, fullFuncParsed, shadowChecker)
	}

	// Composite literal key `T{Field: val}` or elided `[]T{{Field: val}}`:
	// resolve as a struct field when the composite literal is a struct (or stop/downgrade
	// conservatively when unknown so struct field keys NEVER jump to package-level vars).
	if kv, ok := parent.(*ast.KeyValueExpr); ok && kv.Key == ident {
		if len(sc.nodeStack) >= 3 {
			if cl, ok := sc.nodeStack[len(sc.nodeStack)-3].(*ast.CompositeLit); ok {
				if res, handled := e.resolveCompositeLitKey(sc, cl, len(sc.nodeStack)-3, sym, reason); handled {
					return res
				}
			}
		}
	}

	// Form D: Unqualified identifier.
	// 1. Inner-to-outer local declarations in enclosing function AST.
	if b, ok := findLocalBindingInStack(sc, sym); ok {
		loc := sc.origLocation(b.origOff)
		return &SmartNavResult{
			Symbol:            sym,
			Direct:            &loc,
			IsSelfDeclaration: b.origOff == origIdentStart,
			Source:            NavSourceAST,
			Confidence:        NavConfidenceExact,
			FallbackReason:    reason,
		}
	}

	// 2. Function signature header (when parsing a huge function window separately from its header).
	if sc.headerDecl != nil && sc.headerFset != nil {
		if hLoc, hOff, ok := findDeclInFuncSignature(sc, sc.headerDecl, sc.headerFset, sc.headerSub, sym); ok {
			res := &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
			if hOff == origIdentStart {
				res.Direct = &hLoc
				res.IsSelfDeclaration = true
				res.Confidence = NavConfidenceExact
				return res
			}
			if fullFuncParsed || shadowChecker == nil {
				res.Direct = &hLoc
				res.Confidence = NavConfidenceExact
				return res
			}
			unshadowed, timedOut := shadowChecker(sym)
			if unshadowed {
				res.Direct = &hLoc
				res.Confidence = NavConfidenceExact
			} else {
				res.Choices = []NavChoice{{Location: hLoc, Kind: "def"}}
				res.Confidence = NavConfidenceCandidate
				if timedOut {
					res.StopReason = "scan budget exceeded"
				}
			}
			return res
		}
	}

	// 3. Package-level (same-file, same-package, import qualifier, dot-import).
	return e.resolvePackageOrImportIdent(sc, origIdentStart, sym, reason, fullFuncParsed, shadowChecker)
}

func (e *Engine) resolveCompositeLitKey(sc *goScopeContext, cl *ast.CompositeLit, clStackIdx int, sym, reason string) (*SmartNavResult, bool) {
	emptyRes := &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}

	// Determine the composite literal's type expression (explicit or elided from enclosing slice/array/map literal).
	litType := cl.Type
	var namedElemType *goResolvedType
	if litType == nil {
		var elidedKind string
		litType, namedElemType, elidedKind = e.inferElidedCompositeLitType(sc, clStackIdx, 0)
		if elidedKind == "map" || elidedKind == "array" {
			// Key is a map key or slice/array index expression -> fall through to normal identifier lookup.
			return nil, false
		}
		if litType == nil && namedElemType == nil {
			// Unknown elided composite literal type: could be struct or map/array; never auto-jump to a package var!
			return emptyRes, true
		}
	}

	if litType != nil {
		unwrapped := unwrapPointerAndParens(litType)
		switch t := unwrapped.(type) {
		case *ast.ArrayType, *ast.MapType:
			// Slice/array index key or map key expression -> normal identifier resolution.
			return nil, false
		case *ast.StructType:
			// Inline anonymous struct literal `struct{ Key int }{Key: 1}` or `[]struct{ Key int }{{Key: 1}}`.
			if loc, ok := findFieldInASTStructType(sc, t, sym); ok {
				return &SmartNavResult{
					Symbol:         sym,
					Direct:         &loc,
					Source:         NavSourceAST,
					Confidence:     NavConfidenceExact,
					FallbackReason: reason,
				}, true
			}
			return emptyRes, true
		case *ast.Ident:
			// Check local struct type declaration first (e.g. `type localItem struct{ Key int }`).
			if b, ok := findLocalBindingInStack(sc, t.Name); ok && b.isTypeSpec && !b.isTypeAlias {
				if st, ok := b.typeExpr.(*ast.StructType); ok {
					if loc, found := findFieldInASTStructType(sc, st, sym); found {
						return &SmartNavResult{
							Symbol:         sym,
							Direct:         &loc,
							Source:         NavSourceAST,
							Confidence:     NavConfidenceExact,
							FallbackReason: reason,
						}, true
					}
					return emptyRes, true
				}
				if _, isArr := b.typeExpr.(*ast.ArrayType); isArr {
					return nil, false
				}
				if _, isMap := b.typeExpr.(*ast.MapType); isMap {
					return nil, false
				}
				return emptyRes, true
			}
		}
	}

	var recvType goResolvedType
	var resolved bool
	if namedElemType != nil {
		recvType = *namedElemType
		resolved = true
	} else if litType != nil {
		recvType, resolved = e.resolveTypeExprInScope(litType, sc, nil, 0)
	}
	if !resolved {
		// Unresolvable composite literal type: conservatively avoid jumping to an unrelated package var.
		return emptyRes, true
	}

	kind := e.classifyResolvedTypeKind(sc.ctx, recvType, sc.sourceAbs, sc.sourceIdx, sc.activeTags, sc.deadline, nil, 0)
	switch kind {
	case "map", "array":
		// Named map or slice/array type (`type MyMap map[int]string`): key is a value/index expr!
		return nil, false
	case "struct":
		matches := e.lookupStructFieldOnType(sc.ctx, recvType, sym, sc.sourceAbs, sc.sourceIdx, sc.activeTags, sc.deadline, nil, 0)
		if len(matches) == 1 {
			loc := matches[0].loc
			if evalBuildConstraints(matches[0].declFileIdx.buildHeader, sc.activeTags) == triUnknown {
				return &SmartNavResult{
					Symbol:         sym,
					Choices:        []NavChoice{{Location: loc, Kind: declChoiceKind(&matches[0].decl, loc.RelPath)}},
					Source:         NavSourceAST,
					Confidence:     NavConfidenceCandidate,
					FallbackReason: reason,
				}, true
			}
			return &SmartNavResult{
				Symbol:         sym,
				Direct:         &loc,
				Source:         NavSourceAST,
				Confidence:     NavConfidenceExact,
				FallbackReason: reason,
			}, true
		}
		if len(matches) > 1 {
			choices := make([]NavChoice, 0, len(matches))
			for _, m := range matches {
				choices = append(choices, NavChoice{Location: m.loc, Kind: declChoiceKind(&m.decl, m.loc.RelPath)})
			}
			return &SmartNavResult{
				Symbol:         sym,
				Choices:        choices,
				Source:         NavSourceAST,
				Confidence:     NavConfidenceCandidate,
				FallbackReason: reason,
			}, true
		}
		return emptyRes, true
	default:
		// Unknown underlying kind: never jump with Exact to an unrelated variable.
		return emptyRes, true
	}
}

func unwrapPointerAndParens(expr ast.Expr) ast.Expr {
	for expr != nil {
		switch t := expr.(type) {
		case *ast.ParenExpr:
			expr = t.X
		case *ast.StarExpr:
			expr = t.X
		default:
			return expr
		}
	}
	return nil
}

func findFieldInASTStructType(sc *goScopeContext, st *ast.StructType, fieldName string) (LocationInfo, bool) {
	if sc == nil || sc.fset == nil || st == nil || st.Fields == nil {
		return LocationInfo{}, false
	}
	for _, fld := range st.Fields.List {
		if len(fld.Names) == 0 {
			// Embedded field inside inline struct.
			tName := stripGenericArgs(strings.TrimLeft(exprTypeString(fld.Type), "*"))
			if dot := strings.LastIndexByte(tName, '.'); dot >= 0 {
				tName = tName[dot+1:]
			}
			if tName == fieldName && fld.Type.Pos().IsValid() {
				origOff := sc.astOffToOrig(sc.fset.PositionFor(fld.Type.Pos(), false).Offset)
				return sc.origLocation(origOff), true
			}
			continue
		}
		for _, nm := range fld.Names {
			if nm != nil && nm.Name == fieldName && nm.Pos().IsValid() {
				origOff := sc.astOffToOrig(sc.fset.PositionFor(nm.Pos(), false).Offset)
				return sc.origLocation(origOff), true
			}
		}
	}
	return LocationInfo{}, false
}

// inferElidedCompositeLitType walks up sc.nodeStack from an untyped composite
// literal (`cl.Type == nil`, e.g. `[]Item{{Key: 123}}` or `map[string]Item{"a": {Key: 123}}`)
// to determine the element/key type.
func (e *Engine) inferElidedCompositeLitType(sc *goScopeContext, clStackIdx int, depth int) (ast.Expr, *goResolvedType, string) {
	if clStackIdx <= 0 || depth > astMaxRecvInferDepth {
		return nil, nil, ""
	}
	cl, ok := sc.nodeStack[clStackIdx].(*ast.CompositeLit)
	if !ok {
		return nil, nil, ""
	}
	parent := sc.nodeStack[clStackIdx-1]

	var outerCL *ast.CompositeLit
	var outerCLIdx int
	isMapKey := false
	isKVVal := false

	switch p := parent.(type) {
	case *ast.CompositeLit:
		outerCL = p
		outerCLIdx = clStackIdx - 1
	case *ast.KeyValueExpr:
		if clStackIdx < 2 {
			return nil, nil, ""
		}
		ocl, ok := sc.nodeStack[clStackIdx-2].(*ast.CompositeLit)
		if !ok {
			return nil, nil, ""
		}
		outerCL = ocl
		outerCLIdx = clStackIdx - 2
		isMapKey = p.Key == cl
		isKVVal = p.Value == cl
	default:
		return nil, nil, ""
	}

	outerTypeExpr := outerCL.Type
	var outerNamed *goResolvedType
	if outerTypeExpr == nil {
		var outerKind string
		outerTypeExpr, outerNamed, outerKind = e.inferElidedCompositeLitType(sc, outerCLIdx, depth+1)
		if outerTypeExpr == nil && outerNamed == nil {
			_ = outerKind
			return nil, nil, ""
		}
	}

	if outerTypeExpr != nil {
		switch ot := unwrapPointerAndParens(outerTypeExpr).(type) {
		case *ast.ArrayType:
			if ot.Elt != nil && !isMapKey {
				elt := unwrapPointerAndParens(ot.Elt)
				switch elt.(type) {
				case *ast.MapType:
					return elt, nil, "map"
				case *ast.ArrayType:
					return elt, nil, "array"
				default:
					return elt, nil, ""
				}
			}
			return nil, nil, ""
		case *ast.MapType:
			var target ast.Expr
			if isMapKey {
				target = ot.Key
			} else if isKVVal {
				target = ot.Value
			}
			if target != nil {
				elt := unwrapPointerAndParens(target)
				switch elt.(type) {
				case *ast.MapType:
					return elt, nil, "map"
				case *ast.ArrayType:
					return elt, nil, "array"
				default:
					return elt, nil, ""
				}
			}
			return nil, nil, ""
		}
		if rt, ok := e.resolveTypeExprInScope(outerTypeExpr, sc, nil, 0); ok {
			outerNamed = &rt
		}
	}

	// Named slice type (`type Items []Item; var rows = Items{{Key: 123}}`):
	if outerNamed != nil && !isMapKey {
		if elemRT, elemKind, ok := e.resolveNamedSliceElemType(sc.ctx, *outerNamed, sc.sourceAbs, sc.sourceIdx, sc.activeTags, sc.deadline, nil, 0); ok {
			if elemKind != "" {
				return nil, nil, elemKind
			}
			return nil, &elemRT, ""
		}
	}
	return nil, nil, ""
}

func (e *Engine) resolveNamedSliceElemType(
	ctx context.Context,
	rt goResolvedType,
	sourceAbs string,
	sourceIdx *goASTFileIndex,
	activeTags map[string]bool,
	deadline time.Time,
	visited map[string]bool,
	depth int,
) (goResolvedType, string, bool) {
	if depth > astMaxTypeResolveDepth || rt.pkgDir == "" || rt.typeName == "" {
		return goResolvedType{}, "", false
	}
	if visited == nil {
		visited = make(map[string]bool)
	}
	key := typeVisitKey(rt)
	if visited[key] {
		return goResolvedType{}, "", false
	}
	visited[key] = true

	files := e.filesForResolvedType(ctx, rt, sourceAbs, sourceIdx, activeTags, deadline)
	for _, pf := range files {
		for i := range pf.decls {
			d := &pf.decls[i]
			if d.ParentType != "" || d.Name != rt.typeName || d.Kind != "type" || d.TypeExpr == "" {
				continue
			}
			if strings.HasPrefix(d.TypeExpr, "[]") {
				elemExpr := strings.TrimPrefix(d.TypeExpr, "[]")
				if strings.HasPrefix(elemExpr, "[") {
					return goResolvedType{}, "array", true
				}
				if elemExpr == "map" {
					return goResolvedType{}, "map", true
				}
				if elemRT, ok := e.resolveTypeStringInFile(elemExpr, pf, activeTags, deadline); ok {
					return elemRT, "", true
				}
				return goResolvedType{}, "", false
			}
			if nextRT, ok := e.resolveTypeStringInFile(d.TypeExpr, pf, activeTags, deadline); ok {
				return e.resolveNamedSliceElemType(ctx, nextRT, sourceAbs, sourceIdx, activeTags, deadline, visited, depth+1)
			}
		}
	}
	return goResolvedType{}, "", false
}

func (e *Engine) classifyResolvedTypeKind(
	ctx context.Context,
	rt goResolvedType,
	sourceAbs string,
	sourceIdx *goASTFileIndex,
	activeTags map[string]bool,
	deadline time.Time,
	visited map[string]bool,
	depth int,
) string {
	if depth > astMaxTypeResolveDepth || rt.pkgDir == "" || rt.typeName == "" {
		return ""
	}
	if visited == nil {
		visited = make(map[string]bool)
	}
	key := typeVisitKey(rt)
	if visited[key] {
		return ""
	}
	visited[key] = true

	files := e.filesForResolvedType(ctx, rt, sourceAbs, sourceIdx, activeTags, deadline)
	for _, pf := range files {
		for i := range pf.decls {
			d := &pf.decls[i]
			if d.ParentType != "" || d.Name != rt.typeName {
				continue
			}
			switch d.Kind {
			case "struct":
				return "struct"
			case "interface":
				return "interface"
			case "type":
				if d.TypeExpr == "map" {
					return "map"
				}
				if strings.HasPrefix(d.TypeExpr, "[") {
					return "array"
				}
				if d.TypeExpr != "" {
					if nextRT, ok := e.resolveTypeStringInFile(d.TypeExpr, pf, activeTags, deadline); ok {
						return e.classifyResolvedTypeKind(ctx, nextRT, sourceAbs, sourceIdx, activeTags, deadline, visited, depth+1)
					}
				}
			}
		}
	}
	return ""
}

func (e *Engine) lookupStructFieldOnType(
	ctx context.Context,
	rt goResolvedType,
	fieldName string,
	sourceAbs string,
	sourceIdx *goASTFileIndex,
	activeTags map[string]bool,
	deadline time.Time,
	visited map[string]bool,
	depth int,
) []memberMatch {
	if depth > astMaxTypeResolveDepth || rt.pkgDir == "" || rt.typeName == "" {
		return nil
	}
	if visited == nil {
		visited = make(map[string]bool)
	}
	key := typeVisitKey(rt)
	if visited[key] {
		return nil
	}
	visited[key] = true

	files := e.filesForResolvedType(ctx, rt, sourceAbs, sourceIdx, activeTags, deadline)
	var direct []memberMatch
	seen := make(map[string]bool)
	var typeDecl *goASTDecl
	var typeFile *goASTFileIndex

	for _, pf := range files {
		for i := range pf.decls {
			d := &pf.decls[i]
			if d.ParentType == "" && d.Name == rt.typeName && (d.Kind == "struct" || d.Kind == "type") {
				typeDecl = d
				typeFile = pf
			}
			if d.Kind == "field" && d.ParentType == rt.typeName && d.Name == fieldName {
				loc := e.declLocation(pf.path, d)
				k := locKey(loc)
				if !seen[k] {
					seen[k] = true
					direct = append(direct, memberMatch{loc: loc, decl: *d, declFileIdx: pf})
				}
			}
		}
	}
	if len(direct) > 0 {
		return direct
	}
	if typeDecl == nil || typeFile == nil {
		return nil
	}
	if typeDecl.Kind == "type" && typeDecl.TypeExpr != "" {
		if nextRT, ok := e.resolveTypeStringInFile(typeDecl.TypeExpr, typeFile, activeTags, deadline); ok {
			return e.lookupStructFieldOnType(ctx, nextRT, fieldName, sourceAbs, sourceIdx, activeTags, deadline, visited, depth+1)
		}
	}
	// Check direct embedded type names (`Outer{Inner: Inner{}}`).
	for _, embExpr := range typeDecl.EmbeddedTypes {
		embType, ok := e.resolveTypeStringInFile(embExpr, typeFile, activeTags, deadline)
		if !ok || embType.typeName != fieldName {
			continue
		}
		embFiles := e.filesForResolvedType(ctx, embType, sourceAbs, sourceIdx, activeTags, deadline)
		for _, ef := range embFiles {
			for i := range ef.decls {
				d := &ef.decls[i]
				if d.ParentType == "" && d.Name == embType.typeName && (d.Kind == "struct" || d.Kind == "interface" || d.Kind == "type") {
					loc := e.declLocation(ef.path, d)
					k := locKey(loc)
					if !seen[k] {
						seen[k] = true
						direct = append(direct, memberMatch{loc: loc, decl: *d, declFileIdx: ef})
					}
				}
			}
		}
	}
	return direct
}

func (e *Engine) resolvePackageOrImportIdent(
	sc *goScopeContext,
	origIdentStart int,
	sym, reason string,
	fullFuncParsed bool,
	shadowChecker func(string) (unshadowed bool, timedOut bool),
) *SmartNavResult {
	res := &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}

	confirmShadow := func() (exact bool, timedOut bool) {
		if fullFuncParsed || shadowChecker == nil {
			return true, false
		}
		return shadowChecker(sym)
	}

	// 3a. Same-file top-level declarations (excluding methods which require a receiver).
	for i := range sc.sourceIdx.decls {
		d := &sc.sourceIdx.decls[i]
		if !isPackageLevelSymbol(d) || d.Name != sym {
			continue
		}
		loc := e.declLocation(sc.sourceAbs, d)
		if d.NameStartOff == origIdentStart {
			res.Direct = &loc
			res.IsSelfDeclaration = true
			res.Confidence = NavConfidenceExact
			return res
		}
		unshadowed, timedOut := confirmShadow()
		if unshadowed {
			res.Direct = &loc
			res.Confidence = NavConfidenceExact
		} else {
			res.Choices = []NavChoice{{Location: loc, Kind: declChoiceKind(d, loc.RelPath)}}
			res.Confidence = NavConfidenceCandidate
			if timedOut {
				res.StopReason = "scan budget exceeded"
			}
		}
		return res
	}

	// 3b. Same-package sibling files (respecting white-box / black-box test rules and build constraints).
	sibs := e.collectSamePackageIndices(sc.ctx, sc.sourceAbs, sc.sourceIdx, sc.activeTags, sc.deadline)
	var sibMatches []NavChoice
	sibUncertain := false
	seen := make(map[string]bool)
	for _, sib := range sibs {
		if sc.ctx != nil && sc.ctx.Err() != nil {
			res.StopReason = "canceled"
			return res
		}
		uncertain := evalBuildConstraints(sib.buildHeader, sc.activeTags) == triUnknown
		for i := range sib.decls {
			d := &sib.decls[i]
			if !isPackageLevelSymbol(d) || d.Name != sym {
				continue
			}
			loc := e.declLocation(sib.path, d)
			key := locKey(loc)
			if seen[key] {
				continue
			}
			seen[key] = true
			if uncertain {
				sibUncertain = true
			}
			sibMatches = append(sibMatches, NavChoice{Location: loc, Kind: declChoiceKind(d, loc.RelPath)})
		}
	}
	if len(sibMatches) == 1 && !sibUncertain {
		unshadowed, timedOut := confirmShadow()
		if unshadowed {
			loc := sibMatches[0].Location
			res.Direct = &loc
			res.Confidence = NavConfidenceExact
		} else {
			res.Choices = sibMatches
			res.Confidence = NavConfidenceCandidate
			if timedOut {
				res.StopReason = "scan budget exceeded"
			}
		}
		return res
	}
	if len(sibMatches) > 0 {
		res.Choices = sibMatches
		res.Confidence = NavConfidenceCandidate
		return res
	}

	// 3c. Cursor directly on an import qualifier identifier (e.g. clicking `fmt` in `fmt.Println`).
	if imp, ok := findImportByQualifier(sc.sourceIdx, sym); ok {
		loc := sc.origLocation(imp.StartOff)
		unshadowed, timedOut := confirmShadow()
		if unshadowed {
			res.Direct = &loc
			res.Confidence = NavConfidenceExact
		} else {
			res.Choices = []NavChoice{{Location: loc, Kind: "def"}}
			res.Confidence = NavConfidenceCandidate
			if timedOut {
				res.StopReason = "scan budget exceeded"
			}
		}
		return res
	}

	// 3d. Dot-imported packages (`import . "pkg/path"`).
	if ast.IsExported(sym) {
		var dotMatches []NavChoice
		dotUncertain := false
		allResolved := true
		for _, imp := range sc.sourceIdx.imports {
			if imp.Alias != "." {
				continue
			}
			dir, exact := e.resolveGoImportDirStrict(imp.Path, filepath.Dir(sc.sourceAbs))
			if !exact || dir == "" {
				allResolved = false
				continue
			}
			pkgFiles := e.collectTargetPackageIndices(sc.ctx, dir, false, "", sc.activeTags, sc.deadline)
			for _, pf := range pkgFiles {
				uncertain := evalBuildConstraints(pf.buildHeader, sc.activeTags) == triUnknown
				for i := range pf.decls {
					d := &pf.decls[i]
					if !isPackageLevelSymbol(d) || d.Name != sym {
						continue
					}
					loc := e.declLocation(pf.path, d)
					key := locKey(loc)
					if !seen[key] {
						seen[key] = true
						if uncertain {
							dotUncertain = true
						}
						dotMatches = append(dotMatches, NavChoice{Location: loc, Kind: declChoiceKind(d, loc.RelPath)})
					}
				}
			}
		}
		if len(dotMatches) == 1 && allResolved && !dotUncertain {
			unshadowed, timedOut := confirmShadow()
			if unshadowed {
				loc := dotMatches[0].Location
				res.Direct = &loc
				res.Confidence = NavConfidenceExact
			} else {
				res.Choices = dotMatches
				res.Confidence = NavConfidenceCandidate
				if timedOut {
					res.StopReason = "scan budget exceeded"
				}
			}
			return res
		}
		if len(dotMatches) > 0 {
			res.Choices = dotMatches
			res.Confidence = NavConfidenceCandidate
			return res
		}
	}

	return res
}

func findDeclInFuncSignature(sc *goScopeContext, fd *ast.FuncDecl, fset *token.FileSet, offsetSub int, sym string) (LocationInfo, int, bool) {
	if fd == nil || fset == nil {
		return LocationInfo{}, 0, false
	}
	checkList := func(fl *ast.FieldList) (LocationInfo, int, bool) {
		if fl == nil {
			return LocationInfo{}, 0, false
		}
		for _, fld := range fl.List {
			for _, nm := range fld.Names {
				if nm != nil && nm.Name == sym {
					origOff := fset.PositionFor(nm.Pos(), false).Offset - offsetSub
					return sc.origLocation(origOff), origOff, true
				}
			}
		}
		return LocationInfo{}, 0, false
	}
	if fd.Type != nil {
		if loc, off, ok := checkList(fd.Type.Results); ok {
			return loc, off, true
		}
		if loc, off, ok := checkList(fd.Type.Params); ok {
			return loc, off, true
		}
		if loc, off, ok := checkList(fd.Type.TypeParams); ok {
			return loc, off, true
		}
	}
	if loc, off, ok := checkList(fd.Recv); ok {
		return loc, off, true
	}
	return LocationInfo{}, 0, false
}

func findBindingInFuncSignature(fd *ast.FuncDecl, fset *token.FileSet, offsetSub int, sym string) (localVarBinding, bool) {
	if fd == nil || fset == nil {
		return localVarBinding{}, false
	}
	checkList := func(fl *ast.FieldList) (localVarBinding, bool) {
		if fl == nil {
			return localVarBinding{}, false
		}
		for _, fld := range fl.List {
			for _, nm := range fld.Names {
				if nm != nil && nm.Name == sym {
					return localVarBinding{
						name:      sym,
						origOff:   fset.PositionFor(nm.Pos(), false).Offset - offsetSub,
						typeExpr:  fld.Type,
						assignIdx: -1,
					}, true
				}
			}
		}
		return localVarBinding{}, false
	}
	if fd.Type != nil {
		if b, ok := checkList(fd.Type.Results); ok {
			return b, true
		}
		if b, ok := checkList(fd.Type.Params); ok {
			return b, true
		}
	}
	if b, ok := checkList(fd.Recv); ok {
		return b, true
	}
	return localVarBinding{}, false
}

// findLocalBindingInStack walks sc.nodeStack inner-to-outer looking for the
// innermost local declaration of sym visible at sc.cursorOff.
func findLocalBindingInStack(sc *goScopeContext, sym string) (localVarBinding, bool) {
	if sc == nil || sc.fset == nil || len(sc.nodeStack) == 0 {
		return localVarBinding{}, false
	}
	cursor := sc.cursorOff

	nodeRange := func(n ast.Node) (int, int) {
		if n == nil || !n.Pos().IsValid() || !n.End().IsValid() {
			return -1, -1
		}
		return sc.fset.PositionFor(n.Pos(), false).Offset, sc.fset.PositionFor(n.End(), false).Offset
	}
	inNode := func(n ast.Node) bool {
		s, e := nodeRange(n)
		return s >= 0 && cursor >= s && cursor < e
	}

	// Track enclosing single-type CaseClause for type switches.
	var activeCaseType ast.Expr

	for i := len(sc.nodeStack) - 1; i >= 0; i-- {
		node := sc.nodeStack[i]
		switch n := node.(type) {
		case *ast.CaseClause:
			if len(n.List) == 1 {
				activeCaseType = n.List[0]
			} else {
				activeCaseType = nil
			}
			if b, ok := searchStmtListForBinding(sc, n.Body, cursor, sym); ok {
				return b, true
			}

		case *ast.CommClause:
			if b, ok := searchStmtListForBinding(sc, n.Body, cursor, sym); ok {
				return b, true
			}
			if n.Comm != nil {
				if b, ok := bindingFromStmt(sc, n.Comm, cursor, sym, false); ok {
					return b, true
				}
			}

		case *ast.BlockStmt:
			if b, ok := searchStmtListForBinding(sc, n.List, cursor, sym); ok {
				// In Go, a short variable declaration `:=` in a function's top-level body
				// redeclares (assigns to) an existing parameter/receiver/named-return rather
				// than introducing a new variable.
				if b.fromShortDecl && i > 0 {
					switch fn := sc.nodeStack[i-1].(type) {
					case *ast.FuncDecl:
						if fn.Body == n {
							if sigB, ok := findBindingInFuncSignature(fn, sc.fset, sc.astOffsetSub, sym); ok {
								return sigB, true
							}
						}
					case *ast.FuncLit:
						if fn.Body == n && fn.Type != nil {
							if sigB, ok := bindingFromFieldList(sc, fn.Type.Results, sym); ok {
								return sigB, true
							}
							if sigB, ok := bindingFromFieldList(sc, fn.Type.Params, sym); ok {
								return sigB, true
							}
						}
					}
				}
				return b, true
			}

		case *ast.IfStmt:
			if n.Init != nil && !inNode(n.Init) {
				if b, ok := bindingFromStmt(sc, n.Init, cursor, sym, true); ok {
					return b, true
				}
			} else if n.Init != nil && inNode(n.Init) {
				if b, ok := bindingFromStmt(sc, n.Init, cursor, sym, false); ok {
					return b, true
				}
			}

		case *ast.ForStmt:
			if n.Init != nil && !inNode(n.Init) {
				if b, ok := bindingFromStmt(sc, n.Init, cursor, sym, true); ok {
					return b, true
				}
			} else if n.Init != nil && inNode(n.Init) {
				if b, ok := bindingFromStmt(sc, n.Init, cursor, sym, false); ok {
					return b, true
				}
			}

		case *ast.RangeStmt:
			if n.Tok == token.DEFINE && !inNode(n.X) {
				if id, ok := n.Key.(*ast.Ident); ok && id.Name == sym {
					return localVarBinding{
						name:      sym,
						origOff:   sc.astOffToOrig(sc.fset.PositionFor(id.Pos(), false).Offset),
						rangeKey:  true,
						rangeX:    n.X,
						assignIdx: -1,
					}, true
				}
				if id, ok := n.Value.(*ast.Ident); ok && id.Name == sym {
					return localVarBinding{
						name:      sym,
						origOff:   sc.astOffToOrig(sc.fset.PositionFor(id.Pos(), false).Offset),
						rangeVal:  true,
						rangeX:    n.X,
						assignIdx: -1,
					}, true
				}
			}

		case *ast.SwitchStmt:
			if n.Init != nil && !inNode(n.Init) {
				if b, ok := bindingFromStmt(sc, n.Init, cursor, sym, true); ok {
					return b, true
				}
			} else if n.Init != nil && inNode(n.Init) {
				if b, ok := bindingFromStmt(sc, n.Init, cursor, sym, false); ok {
					return b, true
				}
			}

		case *ast.TypeSwitchStmt:
			if n.Assign != nil {
				if as, ok := n.Assign.(*ast.AssignStmt); ok && as.Tok == token.DEFINE && len(as.Lhs) == 1 {
					if id, ok := as.Lhs[0].(*ast.Ident); ok && id.Name == sym {
						// In `switch v := x.(type)`, `v` is NOT in scope inside `x`.
						inRHS := len(as.Rhs) > 0 && inNode(as.Rhs[0])
						if !inRHS {
							return localVarBinding{
								name:      sym,
								origOff:   sc.astOffToOrig(sc.fset.PositionFor(id.Pos(), false).Offset),
								typeSwVar: true,
								caseType:  activeCaseType,
								assignIdx: -1,
							}, true
						}
					}
				}
			}
			if n.Init != nil && !inNode(n.Init) {
				if b, ok := bindingFromStmt(sc, n.Init, cursor, sym, true); ok {
					return b, true
				}
			}

		case *ast.FuncLit:
			if n.Type != nil {
				if b, ok := bindingFromFieldList(sc, n.Type.Results, sym); ok {
					return b, true
				}
				if b, ok := bindingFromFieldList(sc, n.Type.Params, sym); ok {
					return b, true
				}
			}

		case *ast.FuncDecl:
			if b, ok := findBindingInFuncSignature(n, sc.fset, sc.astOffsetSub, sym); ok {
				return b, true
			}
		}
	}
	return localVarBinding{}, false
}

func bindingFromFieldList(sc *goScopeContext, fl *ast.FieldList, sym string) (localVarBinding, bool) {
	if fl == nil {
		return localVarBinding{}, false
	}
	for _, fld := range fl.List {
		for _, nm := range fld.Names {
			if nm != nil && nm.Name == sym {
				return localVarBinding{
					name:      sym,
					origOff:   sc.astOffToOrig(sc.fset.PositionFor(nm.Pos(), false).Offset),
					typeExpr:  fld.Type,
					assignIdx: -1,
				}, true
			}
		}
	}
	return localVarBinding{}, false
}

func searchStmtListForBinding(sc *goScopeContext, stmts []ast.Stmt, cursor int, sym string) (localVarBinding, bool) {
	// Find last statement starting at or before cursor, then scan FORWARDS so
	// the FIRST declaration of sym in this lexical block wins (in Go, a later
	// `a, b := ...` in the same block assigns to the earlier `a`, rather than
	// declaring a new variable).
	limit := -1
	for i, st := range stmts {
		if st == nil || !st.Pos().IsValid() {
			continue
		}
		if sc.fset.PositionFor(st.Pos(), false).Offset <= cursor {
			limit = i
		} else {
			break
		}
	}
	for i := 0; i <= limit; i++ {
		st := stmts[i]
		if st == nil || !st.Pos().IsValid() || !st.End().IsValid() {
			continue
		}
		stEnd := sc.fset.PositionFor(st.End(), false).Offset
		strictlyBefore := stEnd <= cursor
		if b, ok := bindingFromStmt(sc, st, cursor, sym, strictlyBefore); ok {
			return b, true
		}
	}
	return localVarBinding{}, false
}

func bindingFromStmt(sc *goScopeContext, st ast.Stmt, cursor int, sym string, strictlyBefore bool) (localVarBinding, bool) {
	switch s := st.(type) {
	case *ast.AssignStmt:
		if s.Tok != token.DEFINE {
			return localVarBinding{}, false
		}
		for idx, lhs := range s.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok || id.Name != sym {
				continue
			}
			idStart := sc.fset.PositionFor(id.Pos(), false).Offset
			idEnd := sc.fset.PositionFor(id.End(), false).Offset
			// If cursor is on RHS of `x := x + 1`, `x` refers to outer scope, NOT this LHS!
			if !strictlyBefore && !(cursor >= idStart && cursor < idEnd) {
				return localVarBinding{}, false
			}
			b := localVarBinding{
				name:          sym,
				origOff:       sc.astOffToOrig(idStart),
				assignIdx:     idx,
				fromShortDecl: true,
			}
			if len(s.Lhs) == len(s.Rhs) && idx < len(s.Rhs) {
				b.initExpr = s.Rhs[idx]
				b.multiLHS = false
			} else if len(s.Rhs) == 1 && len(s.Lhs) > 1 {
				b.initExpr = s.Rhs[0]
				b.multiLHS = true
			}
			return b, true
		}

	case *ast.DeclStmt:
		gd, ok := s.Decl.(*ast.GenDecl)
		if !ok {
			return localVarBinding{}, false
		}
		for _, spec := range gd.Specs {
			switch sp := spec.(type) {
			case *ast.ValueSpec:
				for idx, nm := range sp.Names {
					if nm == nil || nm.Name != sym {
						continue
					}
					nmStart := sc.fset.PositionFor(nm.Pos(), false).Offset
					nmEnd := sc.fset.PositionFor(nm.End(), false).Offset
					if !strictlyBefore && !(cursor >= nmStart && cursor < nmEnd) {
						return localVarBinding{}, false
					}
					b := localVarBinding{
						name:      sym,
						origOff:   sc.astOffToOrig(nmStart),
						typeExpr:  sp.Type,
						assignIdx: idx,
					}
					if len(sp.Names) == len(sp.Values) && idx < len(sp.Values) {
						b.initExpr = sp.Values[idx]
						b.multiLHS = false
					} else if len(sp.Values) == 1 && len(sp.Names) > 1 {
						b.initExpr = sp.Values[0]
						b.multiLHS = true
					}
					return b, true
				}
			case *ast.TypeSpec:
				if sp.Name != nil && sp.Name.Name == sym {
					nmStart := sc.fset.PositionFor(sp.Name.Pos(), false).Offset
					nmEnd := sc.fset.PositionFor(sp.Name.End(), false).Offset
					if !strictlyBefore && !(cursor >= nmStart && cursor < nmEnd) {
						return localVarBinding{}, false
					}
					return localVarBinding{
						name:        sym,
						origOff:     sc.astOffToOrig(nmStart),
						typeExpr:    sp.Type,
						assignIdx:   -1,
						isTypeSpec:  true,
						isTypeAlias: sp.Assign.IsValid(),
					}, true
				}
			}
		}

	case *ast.LabeledStmt:
		return bindingFromStmt(sc, s.Stmt, cursor, sym, strictlyBefore)
	}
	return localVarBinding{}, false
}

// extractSelectorBeforeOffset lexes src[minStart:identStart] to check if identStart
// is immediately preceded by '.' and, if so, parses the receiver chain `X` via parser.ParseExpr.
func extractSelectorBeforeOffset(src []byte, minStart, identStart int) (ast.Expr, bool) {
	if identStart <= 0 || identStart > len(src) {
		return nil, false
	}
	if minStart < 0 {
		minStart = 0
	}
	// Limit backward lookback to 1 KiB.
	if identStart-minStart > 1024 {
		minStart = identStart - 1024
	}
	seg := src[minStart:identStart]
	fset := token.NewFileSet()
	tf := fset.AddFile("", fset.Base(), len(seg))
	var sc scanner.Scanner
	sc.Init(tf, seg, nil, 0)

	var toks []goToken
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.SEMICOLON {
			// Skip auto-inserted semicolons unless real `;`
			if lit == ";" {
				toks = append(toks, goToken{tok: tok, lit: lit, off: tf.Offset(pos)})
			}
			continue
		}
		toks = append(toks, goToken{tok: tok, lit: lit, off: tf.Offset(pos)})
	}
	if len(toks) < 2 || toks[len(toks)-1].tok != token.PERIOD {
		return nil, false
	}

	// Walk backwards from before the final '.' to find the start of the receiver expression X.
	dotIdx := len(toks) - 1
	endOff := toks[dotIdx].off
	i := dotIdx - 1
	startOff := -1
	paren, brack := 0, 0
	for i >= 0 {
		tk := toks[i]
		if paren > 0 || brack > 0 {
			switch tk.tok {
			case token.RPAREN:
				paren++
			case token.LPAREN:
				if paren > 0 {
					paren--
				}
			case token.RBRACK:
				brack++
			case token.LBRACK:
				if brack > 0 {
					brack--
				}
			}
			startOff = tk.off
			i--
			continue
		}
		switch tk.tok {
		case token.IDENT:
			startOff = tk.off
			i--
			if i >= 0 && toks[i].tok == token.PERIOD {
				i--
				continue
			}
			// Stop before non-dot token.
			i = -1
		case token.RPAREN:
			paren++
			startOff = tk.off
			i--
		case token.RBRACK:
			brack++
			startOff = tk.off
			i--
		default:
			i = -1
		}
	}
	if startOff < 0 || startOff >= endOff {
		return nil, false
	}
	exprSrc := strings.TrimSpace(string(seg[startOff:endOff]))
	if exprSrc == "" {
		return nil, false
	}
	expr, err := parser.ParseExpr(exprSrc)
	if err != nil || expr == nil {
		return nil, false
	}
	return expr, true
}

// ---------------------------------------------------------------------------
// Selector Resolution (`pkg.Symbol` & `recv.Member`) + Receiver Inference
// ---------------------------------------------------------------------------

type goResolvedType struct {
	pkgDir       string
	pkgName      string
	typeName     string
	fromTestFile bool
}

type memberMatch struct {
	loc         LocationInfo
	decl        goASTDecl
	declFileIdx *goASTFileIndex
}

func (e *Engine) resolveSelectorExpr(
	sc *goScopeContext,
	xExpr ast.Expr,
	sym, reason string,
	fullFuncParsed bool,
	shadowChecker func(string) (unshadowed bool, timedOut bool),
) *SmartNavResult {
	res := &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
	if xExpr == nil {
		return res
	}

	// Subcase C1: Check if X is a simple Ident matching an active import qualifier (and not shadowed by a local!).
	if xIdent, ok := xExpr.(*ast.Ident); ok {
		_, shadowedInWindow := findLocalBindingInStack(sc, xIdent.Name)
		if !shadowedInWindow && sc.headerDecl != nil && sc.headerFset != nil {
			_, shadowedInWindow = findBindingInFuncSignature(sc.headerDecl, sc.headerFset, sc.headerSub, xIdent.Name)
		}
		if !shadowedInWindow {
			if imp, isImp := e.findImportForQualifier(sc.ctx, sc.sourceIdx, xIdent.Name, filepath.Dir(sc.sourceAbs), sc.activeTags, sc.deadline); isImp {
				unshadowed := true
				timedOut := false
				if !fullFuncParsed && shadowChecker != nil {
					unshadowed, timedOut = shadowChecker(xIdent.Name)
				}
				targetDir, exactDir := e.resolveGoImportDirStrict(imp.Path, filepath.Dir(sc.sourceAbs))
				if !exactDir || targetDir == "" {
					return res
				}
				pkgFiles := e.collectTargetPackageIndices(sc.ctx, targetDir, false, "", sc.activeTags, sc.deadline)
				var matches []NavChoice
				anyUncertain := false
				seen := make(map[string]bool)
				for _, pf := range pkgFiles {
					uncertain := evalBuildConstraints(pf.buildHeader, sc.activeTags) == triUnknown
					for i := range pf.decls {
						d := &pf.decls[i]
						if !isPackageLevelSymbol(d) || d.Name != sym {
							continue
						}
						loc := e.declLocation(pf.path, d)
						key := locKey(loc)
						if seen[key] {
							continue
						}
						seen[key] = true
						if uncertain {
							anyUncertain = true
						}
						matches = append(matches, NavChoice{Location: loc, Kind: declChoiceKind(d, loc.RelPath)})
					}
				}
				if len(matches) == 1 && unshadowed && !anyUncertain {
					loc := matches[0].Location
					res.Direct = &loc
					res.Confidence = NavConfidenceExact
					return res
				}
				if len(matches) > 0 {
					res.Choices = matches
					res.Confidence = NavConfidenceCandidate
					if timedOut {
						res.StopReason = "scan budget exceeded"
					}
					return res
				}
				return res
			}
		}
	}

	// Subcase C2: Receiver expression `recv.Member`.
	recvType, recvFromLocalWindow, recvConfirmed := e.inferExprType(xExpr, sc, 0)
	if recvConfirmed {
		unshadowed := true
		timedOut := false
		if !fullFuncParsed && !recvFromLocalWindow && shadowChecker != nil {
			if rootName := rootIdentName(xExpr); rootName != "" {
				unshadowed, timedOut = shadowChecker(rootName)
			}
		}
		matches := e.lookupMemberOnType(sc.ctx, recvType, sym, sc.sourceAbs, sc.sourceIdx, sc.activeTags, sc.deadline)
		if len(matches) == 1 {
			loc := matches[0].loc
			uncertain := matches[0].declFileIdx != nil && evalBuildConstraints(matches[0].declFileIdx.buildHeader, sc.activeTags) == triUnknown
			if unshadowed && !uncertain {
				res.Direct = &loc
				res.Confidence = NavConfidenceExact
			} else {
				res.Choices = []NavChoice{{Location: loc, Kind: declChoiceKind(&matches[0].decl, loc.RelPath)}}
				res.Confidence = NavConfidenceCandidate
				if timedOut {
					res.StopReason = "scan budget exceeded"
				}
			}
			return res
		}
		if len(matches) > 1 {
			choices := make([]NavChoice, 0, len(matches))
			for _, m := range matches {
				choices = append(choices, NavChoice{Location: m.loc, Kind: declChoiceKind(&m.decl, m.loc.RelPath)})
			}
			res.Choices = choices
			res.Confidence = NavConfidenceCandidate
			return res
		}
		// Receiver type was confirmed, but member not found on it -> fall back to bounded candidate search (never Exact!).
	}

	// Unknown or ambiguous receiver -> bounded candidate search (ALWAYS NavConfidenceCandidate, NEVER Direct!).
	cands := e.searchMethodCandidates(sc.ctx, sc.sourceAbs, sc.sourceIdx, sym, sc.activeTags)
	if len(cands) > 0 {
		res.Choices = cands
		res.Confidence = NavConfidenceCandidate
	}
	return res
}

func rootIdentName(expr ast.Expr) string {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.Ident:
			return e.Name
		case *ast.SelectorExpr:
			expr = e.X
		case *ast.CallExpr:
			expr = e.Fun
		case *ast.ParenExpr:
			expr = e.X
		case *ast.StarExpr:
			expr = e.X
		case *ast.UnaryExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		default:
			return ""
		}
	}
	return ""
}

// inferExprType strictly infers the Go type of expr up to astMaxRecvInferDepth (4).
// Returns (resolvedType, derivedFromLocalWindow, ok).
func (e *Engine) inferExprType(expr ast.Expr, sc *goScopeContext, depth int) (goResolvedType, bool, bool) {
	if expr == nil || depth > astMaxRecvInferDepth {
		return goResolvedType{}, false, false
	}
	if sc.ctx != nil && sc.ctx.Err() != nil {
		return goResolvedType{}, false, false
	}

	switch ex := expr.(type) {
	case *ast.ParenExpr:
		return e.inferExprType(ex.X, sc, depth)
	case *ast.StarExpr:
		return e.inferExprType(ex.X, sc, depth)
	case *ast.UnaryExpr:
		if ex.Op == token.AND {
			return e.inferExprType(ex.X, sc, depth)
		}
		return goResolvedType{}, false, false

	case *ast.CompositeLit:
		if ex.Type == nil {
			return goResolvedType{}, false, false
		}
		rt, ok := e.resolveTypeExprInScope(ex.Type, sc, nil, 0)
		return rt, true, ok

	case *ast.CallExpr:
		return e.inferCallReturnType(ex, 0, true, sc, depth+1)

	case *ast.TypeAssertExpr:
		if ex.Type == nil {
			return goResolvedType{}, false, false
		}
		rt, ok := e.resolveTypeExprInScope(ex.Type, sc, nil, 0)
		return rt, true, ok

	case *ast.Ident:
		return e.inferIdentType(ex.Name, sc, depth)

	case *ast.SelectorExpr:
		// First check if ex.X is an imported package (`pkg.GlobalVar` or `pkg.MyType` method expr).
		if xId, ok := ex.X.(*ast.Ident); ok {
			_, localShadow := findLocalBindingInStack(sc, xId.Name)
			if !localShadow && sc.headerDecl != nil && sc.headerFset != nil {
				_, localShadow = findBindingInFuncSignature(sc.headerDecl, sc.headerFset, sc.headerSub, xId.Name)
			}
			if !localShadow {
				if imp, isImp := e.findImportForQualifier(sc.ctx, sc.sourceIdx, xId.Name, filepath.Dir(sc.sourceAbs), sc.activeTags, sc.deadline); isImp {
					targetDir, exactDir := e.resolveGoImportDirStrict(imp.Path, filepath.Dir(sc.sourceAbs))
					if !exactDir || targetDir == "" {
						return goResolvedType{}, false, false
					}
					pkgFiles := e.collectTargetPackageIndices(sc.ctx, targetDir, false, "", sc.activeTags, sc.deadline)
					for _, pf := range pkgFiles {
						for i := range pf.decls {
							d := &pf.decls[i]
							if !isPackageLevelSymbol(d) || d.Name != ex.Sel.Name {
								continue
							}
							switch d.Kind {
							case "struct", "interface", "type":
								return goResolvedType{pkgDir: targetDir, pkgName: pf.pkgName, typeName: d.Name}, false, true
							case "var", "const":
								if d.TypeExpr != "" {
									rt, ok := e.resolveTypeStringInFile(d.TypeExpr, pf, sc.activeTags, sc.deadline)
									return rt, false, ok
								}
							}
						}
					}
					return goResolvedType{}, false, false
				}
			}
		}

		// Otherwise ex.X is a receiver expression and ex.Sel is a struct field or embedded field.
		baseType, fromLocal, ok := e.inferExprType(ex.X, sc, depth+1)
		if !ok {
			return goResolvedType{}, false, false
		}
		fieldType, ok := e.resolveFieldTypeOnStruct(sc.ctx, baseType, ex.Sel.Name, sc.sourceAbs, sc.sourceIdx, sc.activeTags, sc.deadline)
		return fieldType, fromLocal, ok
	}

	return goResolvedType{}, false, false
}

func (e *Engine) inferIdentType(name string, sc *goScopeContext, depth int) (goResolvedType, bool, bool) {
	if name == "" || isGoBuiltinOrPredeclared(name) {
		return goResolvedType{}, false, false
	}

	// 1. Local binding in enclosing AST.
	if b, ok := findLocalBindingInStack(sc, name); ok {
		rt, ok := e.inferLocalBindingType(b, sc, depth+1)
		return rt, true, ok
	}

	// 2. Function signature header (huge function).
	if sc.headerDecl != nil && sc.headerFset != nil {
		if b, ok := findBindingInFuncSignature(sc.headerDecl, sc.headerFset, sc.headerSub, name); ok {
			b.fromHeader = true
			rt, ok := e.inferLocalBindingType(b, sc, depth+1)
			return rt, false, ok
		}
	}

	// 3. Same-file or same-package top-level var/const/type.
	allFiles := append([]*goASTFileIndex{sc.sourceIdx}, e.collectSamePackageIndices(sc.ctx, sc.sourceAbs, sc.sourceIdx, sc.activeTags, sc.deadline)...)
	for _, pf := range allFiles {
		for i := range pf.decls {
			d := &pf.decls[i]
			if !isPackageLevelSymbol(d) || d.Name != name {
				continue
			}
			switch d.Kind {
			case "struct", "interface", "type":
				return goResolvedType{
					pkgDir:       filepath.Dir(pf.path),
					pkgName:      pf.pkgName,
					typeName:     d.Name,
					fromTestFile: strings.HasSuffix(pf.path, "_test.go"),
				}, false, true
			case "var", "const":
				if d.TypeExpr != "" {
					rt, ok := e.resolveTypeStringInFile(d.TypeExpr, pf, sc.activeTags, sc.deadline)
					return rt, false, ok
				}
			}
		}
	}
	return goResolvedType{}, false, false
}

func (e *Engine) inferLocalBindingType(b localVarBinding, sc *goScopeContext, depth int) (goResolvedType, bool) {
	if depth > astMaxRecvInferDepth {
		return goResolvedType{}, false
	}
	// Local non-alias `type A ...` shadows package types and has no package-level methods.
	if b.isTypeSpec {
		if b.isTypeAlias && b.typeExpr != nil && !b.fromHeader {
			aliasSC := sc.atASTNode(b.typeExpr)
			visited := map[string]bool{"local\x00" + strconv.Itoa(b.origOff): true}
			return e.resolveTypeExprInScope(b.typeExpr, aliasSC, visited, 1)
		}
		return goResolvedType{}, false
	}
	if b.typeSwVar && b.caseType != nil {
		caseSC := sc
		if !b.fromHeader {
			caseSC = sc.atASTNode(b.caseType)
		}
		return e.resolveTypeExprInScope(b.caseType, caseSC, nil, 0)
	}
	if b.rangeVal && b.rangeX != nil {
		rangeSC := sc
		if !b.fromHeader {
			rangeSC = sc.atASTNode(b.rangeX)
		}
		return e.inferSliceElemType(b.rangeX, rangeSC, depth+1)
	}
	if b.typeExpr != nil {
		if b.fromHeader {
			return e.resolveHeaderTypeExpr(b.typeExpr, sc)
		}
		typeSC := sc.atASTNode(b.typeExpr)
		return e.resolveTypeExprInScope(b.typeExpr, typeSC, nil, 0)
	}
	if b.initExpr != nil {
		// Evaluate RHS at the binding's declaration offset and enclosing scope so
		// inner-block redeclarations cannot corrupt an outer binding's inferred type.
		initSC := sc
		if !b.fromHeader {
			initSC = sc.atASTNode(b.initExpr)
		}
		if b.multiLHS {
			// Exact multi-return index matching!
			switch rhs := b.initExpr.(type) {
			case *ast.CallExpr:
				rt, _, ok := e.inferCallReturnType(rhs, b.assignIdx, false, initSC, depth+1)
				return rt, ok
			case *ast.TypeAssertExpr:
				if b.assignIdx == 0 && rhs.Type != nil {
					return e.resolveTypeExprInScope(rhs.Type, initSC, nil, 0)
				}
				return goResolvedType{}, false
			default:
				return goResolvedType{}, false
			}
		}
		rt, _, ok := e.inferExprType(b.initExpr, initSC, depth+1)
		return rt, ok
	}
	return goResolvedType{}, false
}

func (e *Engine) resolveHeaderTypeExpr(expr ast.Expr, sc *goScopeContext) (goResolvedType, bool) {
	if expr == nil || sc == nil {
		return goResolvedType{}, false
	}
	unwrapped := unwrapPointerAndParens(expr)
	if id, ok := unwrapped.(*ast.Ident); ok && sc.headerDecl != nil && sc.headerDecl.Type != nil && sc.headerDecl.Type.TypeParams != nil {
		for _, fld := range sc.headerDecl.Type.TypeParams.List {
			for _, nm := range fld.Names {
				if nm != nil && nm.Name == id.Name {
					return goResolvedType{}, false
				}
			}
		}
	}
	return e.resolveTypeExprInFile(expr, sc.sourceIdx, sc.activeTags, sc.deadline)
}

func (e *Engine) inferSliceElemType(expr ast.Expr, sc *goScopeContext, depth int) (goResolvedType, bool) {
	if expr == nil || depth > astMaxRecvInferDepth {
		return goResolvedType{}, false
	}
	switch ex := expr.(type) {
	case *ast.CompositeLit:
		if arr, ok := ex.Type.(*ast.ArrayType); ok && arr.Elt != nil {
			return e.resolveTypeExprInScope(arr.Elt, sc, nil, 0)
		}
	case *ast.Ident:
		if b, ok := findLocalBindingInStack(sc, ex.Name); ok {
			if b.typeExpr != nil {
				if arr, ok := b.typeExpr.(*ast.ArrayType); ok && arr.Elt != nil {
					typeSC := sc.atASTNode(arr.Elt)
					return e.resolveTypeExprInScope(arr.Elt, typeSC, nil, 0)
				}
			}
			if b.initExpr != nil && !b.multiLHS {
				initSC := sc.atASTNode(b.initExpr)
				return e.inferSliceElemType(b.initExpr, initSC, depth+1)
			}
		}
	}
	return goResolvedType{}, false
}

func extractFuncTypeResultExprs(ft *ast.FuncType) []ast.Expr {
	if ft == nil || ft.Results == nil || len(ft.Results.List) == 0 {
		return nil
	}
	var out []ast.Expr
	for _, fld := range ft.Results.List {
		count := len(fld.Names)
		if count == 0 {
			count = 1
		}
		for i := 0; i < count; i++ {
			out = append(out, fld.Type)
		}
	}
	return out
}

func (e *Engine) resolveFuncTypeReturnSlot(
	ft *ast.FuncType,
	returnIdx int,
	requireSingleReturn bool,
	fnSC *goScopeContext,
	fromHeader bool,
) (goResolvedType, bool) {
	retExprs := extractFuncTypeResultExprs(ft)
	if requireSingleReturn && len(retExprs) != 1 {
		return goResolvedType{}, false
	}
	if returnIdx < 0 || returnIdx >= len(retExprs) || retExprs[returnIdx] == nil {
		return goResolvedType{}, false
	}
	if fromHeader {
		return e.resolveHeaderTypeExpr(retExprs[returnIdx], fnSC)
	}
	retSC := fnSC.atASTNode(retExprs[returnIdx])
	return e.resolveTypeExprInScope(retExprs[returnIdx], retSC, nil, 0)
}

// inferLocalCallableReturnType resolves the return type of a local variable or
// parameter holding a function (FuncLit or FuncType). Never falls through to
// package-level declarations.
func (e *Engine) inferLocalCallableReturnType(
	b localVarBinding,
	returnIdx int,
	requireSingleReturn bool,
	sc *goScopeContext,
	depth int,
) (goResolvedType, bool) {
	if depth > astMaxRecvInferDepth {
		return goResolvedType{}, false
	}
	if b.typeExpr != nil {
		if ft, ok := unwrapParensExpr(b.typeExpr).(*ast.FuncType); ok {
			return e.resolveFuncTypeReturnSlot(ft, returnIdx, requireSingleReturn, sc, b.fromHeader)
		}
		return goResolvedType{}, false
	}
	if b.initExpr != nil && !b.multiLHS && !b.fromHeader {
		initSC := sc.atASTNode(b.initExpr)
		switch rhs := unwrapParensExpr(b.initExpr).(type) {
		case *ast.FuncLit:
			return e.resolveFuncTypeReturnSlot(rhs.Type, returnIdx, requireSingleReturn, initSC, false)
		case *ast.Ident:
			if nextB, ok := findLocalBindingInStack(initSC, rhs.Name); ok {
				return e.inferLocalCallableReturnType(nextB, returnIdx, requireSingleReturn, initSC, depth+1)
			}
			if initSC.headerDecl != nil && initSC.headerFset != nil {
				if nextB, ok := findBindingInFuncSignature(initSC.headerDecl, initSC.headerFset, initSC.headerSub, rhs.Name); ok {
					nextB.fromHeader = true
					return e.inferLocalCallableReturnType(nextB, returnIdx, requireSingleReturn, initSC, depth+1)
				}
			}
		}
	}
	return goResolvedType{}, false
}

func unwrapParensExpr(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}

// inferCallReturnType resolves the exact return type at returnIdx of call.
// When requireSingleReturn is true (e.g. `x := fn()` or `fn().Save()`), the callee
// MUST have len(ReturnTypes) == 1. When false (multi-return `a, b := fn()`), returnIdx
// MUST strictly match `returnIdx < len(ReturnTypes)`. NEVER guesses "first non-error"!
func (e *Engine) inferCallReturnType(call *ast.CallExpr, returnIdx int, requireSingleReturn bool, sc *goScopeContext, depth int) (goResolvedType, bool, bool) {
	if call == nil || depth > astMaxRecvInferDepth || returnIdx < 0 {
		return goResolvedType{}, false, false
	}

	calleeExpr := unwrapParensExpr(call.Fun)

	// Immediate closure call `func() *T { ... }()`.
	if fl, ok := calleeExpr.(*ast.FuncLit); ok {
		rt, resolved := e.resolveFuncTypeReturnSlot(fl.Type, returnIdx, requireSingleReturn, sc, false)
		return rt, true, resolved
	}

	// Builtins `new(T)` and `make(T, ...)` (only when single-return and not shadowed).
	if id, ok := calleeExpr.(*ast.Ident); ok && requireSingleReturn && returnIdx == 0 {
		if (id.Name == "new" || id.Name == "make") && len(call.Args) >= 1 {
			_, localShadow := findLocalBindingInStack(sc, id.Name)
			if !localShadow && sc.headerDecl != nil && sc.headerFset != nil {
				_, localShadow = findBindingInFuncSignature(sc.headerDecl, sc.headerFset, sc.headerSub, id.Name)
			}
			if !localShadow {
				rt, ok := e.resolveTypeExprInScope(call.Args[0], sc, nil, 0)
				if ok {
					return rt, true, true
				}
			}
		}
	}

	// When callee is an unqualified Ident, check local scope FIRST!
	// A local variable/param or local type shadows any package-level func or type.
	if fnId, ok := calleeExpr.(*ast.Ident); ok {
		if b, found := findLocalBindingInStack(sc, fnId.Name); found {
			if b.isTypeSpec {
				if requireSingleReturn && returnIdx == 0 && len(call.Args) == 1 && b.isTypeAlias && b.typeExpr != nil {
					aliasSC := sc.atASTNode(b.typeExpr)
					visited := map[string]bool{"local\x00" + strconv.Itoa(b.origOff): true}
					rt, ok := e.resolveTypeExprInScope(b.typeExpr, aliasSC, visited, 1)
					return rt, true, ok
				}
				return goResolvedType{}, false, false
			}
			rt, ok := e.inferLocalCallableReturnType(b, returnIdx, requireSingleReturn, sc, depth+1)
			return rt, true, ok
		}
		if sc.headerDecl != nil && sc.headerFset != nil {
			if b, found := findBindingInFuncSignature(sc.headerDecl, sc.headerFset, sc.headerSub, fnId.Name); found {
				b.fromHeader = true
				rt, ok := e.inferLocalCallableReturnType(b, returnIdx, requireSingleReturn, sc, depth+1)
				return rt, false, ok
			}
		}
	}

	// Type conversion `T(x)` or `pkg.T(x)` (1 arg, single-return context).
	if requireSingleReturn && returnIdx == 0 && len(call.Args) == 1 {
		if rt, ok := e.resolveTypeExprIfDeclaredType(calleeExpr, sc); ok {
			return rt, true, true
		}
	}

	// Resolve callee declaration and its defining file index.
	var calleeDecl *goASTDecl
	var calleeFile *goASTFileIndex

	switch fn := calleeExpr.(type) {
	case *ast.Ident:
		// Same-file or same-package function (only reached when NOT locally shadowed).
		allFiles := append([]*goASTFileIndex{sc.sourceIdx}, e.collectSamePackageIndices(sc.ctx, sc.sourceAbs, sc.sourceIdx, sc.activeTags, sc.deadline)...)
		for _, pf := range allFiles {
			for i := range pf.decls {
				d := &pf.decls[i]
				if d.Kind == "func" && d.Name == fn.Name {
					calleeDecl = d
					calleeFile = pf
					break
				}
			}
			if calleeDecl != nil {
				break
			}
		}

	case *ast.SelectorExpr:
		// Either `pkg.Fn(...)` or `recv.Method(...)`.
		isPkgCall := false
		if xId, ok := fn.X.(*ast.Ident); ok {
			_, localShadow := findLocalBindingInStack(sc, xId.Name)
			if !localShadow && sc.headerDecl != nil && sc.headerFset != nil {
				_, localShadow = findBindingInFuncSignature(sc.headerDecl, sc.headerFset, sc.headerSub, xId.Name)
			}
			if !localShadow {
				if imp, isImp := e.findImportForQualifier(sc.ctx, sc.sourceIdx, xId.Name, filepath.Dir(sc.sourceAbs), sc.activeTags, sc.deadline); isImp {
					isPkgCall = true
					targetDir, exactDir := e.resolveGoImportDirStrict(imp.Path, filepath.Dir(sc.sourceAbs))
					if exactDir && targetDir != "" {
						pkgFiles := e.collectTargetPackageIndices(sc.ctx, targetDir, false, "", sc.activeTags, sc.deadline)
						for _, pf := range pkgFiles {
							for i := range pf.decls {
								d := &pf.decls[i]
								if d.Kind == "func" && d.Name == fn.Sel.Name {
									calleeDecl = d
									calleeFile = pf
									break
								}
							}
							if calleeDecl != nil {
								break
							}
						}
					}
				}
			}
		}
		if !isPkgCall {
			recvType, _, ok := e.inferExprType(fn.X, sc, depth+1)
			if ok {
				matches := e.lookupMemberOnType(sc.ctx, recvType, fn.Sel.Name, sc.sourceAbs, sc.sourceIdx, sc.activeTags, sc.deadline)
				if len(matches) == 1 && (matches[0].decl.Kind == "method" || matches[0].decl.Kind == "iface_method") {
					dCopy := matches[0].decl
					calleeDecl = &dCopy
					calleeFile = matches[0].declFileIdx
				}
			}
		}
	}

	if calleeDecl == nil || calleeFile == nil {
		return goResolvedType{}, false, false
	}
	if requireSingleReturn && len(calleeDecl.ReturnTypes) != 1 {
		return goResolvedType{}, false, false
	}
	if returnIdx >= len(calleeDecl.ReturnTypes) {
		return goResolvedType{}, false, false
	}
	retTypeStr := calleeDecl.ReturnTypes[returnIdx]
	if retTypeStr == "" {
		return goResolvedType{}, false, false
	}
	rt, ok := e.resolveTypeStringInFile(retTypeStr, calleeFile, sc.activeTags, sc.deadline)
	return rt, true, ok
}

func (e *Engine) resolveTypeExprIfDeclaredType(expr ast.Expr, sc *goScopeContext) (goResolvedType, bool) {
	switch t := unwrapParensExpr(expr).(type) {
	case *ast.Ident:
		if isGoBuiltinOrPredeclared(t.Name) {
			return goResolvedType{}, false
		}
		// Respect local shadowing (local type alias, local defined type, or local var/func).
		if b, ok := findLocalBindingInStack(sc, t.Name); ok {
			if b.isTypeSpec && b.isTypeAlias && b.typeExpr != nil {
				aliasSC := sc.atASTNode(b.typeExpr)
				visited := map[string]bool{"local\x00" + strconv.Itoa(b.origOff): true}
				return e.resolveTypeExprInScope(b.typeExpr, aliasSC, visited, 1)
			}
			return goResolvedType{}, false
		}
		if sc.headerDecl != nil && sc.headerFset != nil {
			if _, ok := findBindingInFuncSignature(sc.headerDecl, sc.headerFset, sc.headerSub, t.Name); ok {
				return goResolvedType{}, false
			}
		}
		allFiles := append([]*goASTFileIndex{sc.sourceIdx}, e.collectSamePackageIndices(sc.ctx, sc.sourceAbs, sc.sourceIdx, sc.activeTags, sc.deadline)...)
		for _, pf := range allFiles {
			for i := range pf.decls {
				d := &pf.decls[i]
				if d.ParentType == "" && d.Name == t.Name && (d.Kind == "type" || d.Kind == "struct" || d.Kind == "interface") {
					return goResolvedType{
						pkgDir:       filepath.Dir(pf.path),
						pkgName:      pf.pkgName,
						typeName:     d.Name,
						fromTestFile: strings.HasSuffix(pf.path, "_test.go"),
					}, true
				}
			}
		}
	case *ast.SelectorExpr:
		if xId, ok := t.X.(*ast.Ident); ok {
			if _, localShadow := findLocalBindingInStack(sc, xId.Name); localShadow {
				return goResolvedType{}, false
			}
			if imp, isImp := e.findImportForQualifier(sc.ctx, sc.sourceIdx, xId.Name, filepath.Dir(sc.sourceAbs), sc.activeTags, sc.deadline); isImp {
				targetDir, exactDir := e.resolveGoImportDirStrict(imp.Path, filepath.Dir(sc.sourceAbs))
				if exactDir && targetDir != "" {
					pkgFiles := e.collectTargetPackageIndices(sc.ctx, targetDir, false, "", sc.activeTags, sc.deadline)
					for _, pf := range pkgFiles {
						for i := range pf.decls {
							d := &pf.decls[i]
							if d.ParentType == "" && d.Name == t.Sel.Name && (d.Kind == "type" || d.Kind == "struct" || d.Kind == "interface") {
								return goResolvedType{pkgDir: targetDir, pkgName: pf.pkgName, typeName: d.Name}, true
							}
						}
					}
				}
			}
		}
	}
	return goResolvedType{}, false
}

// resolveTypeExprInScope resolves a type expression respecting enclosing local
// type declarations (e.g. `type A = B` or local defined types) before falling
// back to file/package-level type resolution, with strict cycle protection.
func (e *Engine) resolveTypeExprInScope(expr ast.Expr, sc *goScopeContext, visited map[string]bool, depth int) (goResolvedType, bool) {
	if expr == nil || sc == nil || depth > astMaxTypeResolveDepth {
		return goResolvedType{}, false
	}
	inner := expr
	for inner != nil {
		switch t := inner.(type) {
		case *ast.ParenExpr:
			inner = t.X
		case *ast.StarExpr:
			inner = t.X
		case *ast.IndexExpr:
			inner = t.X
		case *ast.IndexListExpr:
			inner = t.X
		default:
			goto resolvedInner
		}
	}
resolvedInner:
	switch t := inner.(type) {
	case *ast.Ident:
		if isGoBuiltinOrPredeclared(t.Name) {
			return goResolvedType{}, false
		}
		if b, ok := findLocalBindingInStack(sc, t.Name); ok {
			if b.isTypeSpec && b.isTypeAlias && b.typeExpr != nil {
				if visited == nil {
					visited = make(map[string]bool)
				}
				vKey := "local\x00" + strconv.Itoa(b.origOff)
				if visited[vKey] {
					return goResolvedType{}, false
				}
				visited[vKey] = true
				aliasSC := sc.atASTNode(b.typeExpr)
				return e.resolveTypeExprInScope(b.typeExpr, aliasSC, visited, depth+1)
			}
			// Local defined type or non-type binding shadows package-level type.
			return goResolvedType{}, false
		}
		if sc.headerDecl != nil && sc.headerFset != nil {
			if _, ok := findBindingInFuncSignature(sc.headerDecl, sc.headerFset, sc.headerSub, t.Name); ok {
				return goResolvedType{}, false
			}
			if sc.headerDecl.Type != nil && sc.headerDecl.Type.TypeParams != nil {
				for _, fld := range sc.headerDecl.Type.TypeParams.List {
					for _, nm := range fld.Names {
						if nm != nil && nm.Name == t.Name {
							return goResolvedType{}, false
						}
					}
				}
			}
		}
		// Check enclosing FuncDecl type params inside sc.nodeStack too.
		for i := len(sc.nodeStack) - 1; i >= 0; i-- {
			if fd, ok := sc.nodeStack[i].(*ast.FuncDecl); ok && fd.Type != nil && fd.Type.TypeParams != nil {
				for _, fld := range fd.Type.TypeParams.List {
					for _, nm := range fld.Names {
						if nm != nil && nm.Name == t.Name {
							return goResolvedType{}, false
						}
					}
				}
				break
			}
		}
	case *ast.SelectorExpr:
		if xId, ok := t.X.(*ast.Ident); ok {
			if _, localShadow := findLocalBindingInStack(sc, xId.Name); localShadow {
				return goResolvedType{}, false
			}
			if sc.headerDecl != nil && sc.headerFset != nil {
				if _, localShadow := findBindingInFuncSignature(sc.headerDecl, sc.headerFset, sc.headerSub, xId.Name); localShadow {
					return goResolvedType{}, false
				}
			}
		}
	}
	return e.resolveTypeExprInFile(expr, sc.sourceIdx, sc.activeTags, sc.deadline)
}

func typeVisitKey(rt goResolvedType) string {
	return filepath.Clean(rt.pkgDir) + "\x00" + rt.pkgName + "\x00" + rt.typeName
}

func (e *Engine) resolveTypeExprInFile(expr ast.Expr, fileIdx *goASTFileIndex, activeTags map[string]bool, deadline time.Time) (goResolvedType, bool) {
	tStr := exprTypeString(expr)
	return e.resolveTypeStringInFile(tStr, fileIdx, activeTags, deadline)
}

func (e *Engine) resolveTypeStringInFile(typeStr string, fileIdx *goASTFileIndex, activeTags map[string]bool, deadline time.Time) (goResolvedType, bool) {
	if fileIdx == nil {
		return goResolvedType{}, false
	}
	s := strings.TrimSpace(typeStr)
	for strings.HasPrefix(s, "*") {
		s = strings.TrimSpace(s[1:])
	}
	// Reject unnamed composite types like []T, map, chan, func, struct, interface.
	if s == "" || strings.HasPrefix(s, "[") || s == "map" || s == "chan" || s == "func" || s == "struct" || s == "interface" {
		return goResolvedType{}, false
	}
	s = stripGenericArgs(s)
	if dot := strings.IndexByte(s, '.'); dot > 0 {
		qual := s[:dot]
		tName := s[dot+1:]
		if tName == "" || strings.ContainsRune(tName, '.') {
			return goResolvedType{}, false
		}
		imp, ok := e.findImportForQualifier(context.Background(), fileIdx, qual, filepath.Dir(fileIdx.path), activeTags, deadline)
		if !ok {
			return goResolvedType{}, false
		}
		targetDir, exactDir := e.resolveGoImportDirStrict(imp.Path, filepath.Dir(fileIdx.path))
		if !exactDir || targetDir == "" {
			return goResolvedType{}, false
		}
		return goResolvedType{
			pkgDir:   targetDir,
			pkgName:  imp.DefaultName,
			typeName: tName,
		}, true
	}
	if isGoBuiltinOrPredeclared(s) {
		return goResolvedType{}, false
	}
	return goResolvedType{
		pkgDir:       filepath.Dir(fileIdx.path),
		pkgName:      fileIdx.pkgName,
		typeName:     s,
		fromTestFile: strings.HasSuffix(fileIdx.path, "_test.go"),
	}, true
}

func (e *Engine) resolveFieldTypeOnStruct(
	ctx context.Context,
	baseType goResolvedType,
	fieldName string,
	sourceAbs string,
	sourceIdx *goASTFileIndex,
	activeTags map[string]bool,
	deadline time.Time,
) (goResolvedType, bool) {
	return e.resolveFieldTypeOnStructVisited(ctx, baseType, fieldName, sourceAbs, sourceIdx, activeTags, deadline, 0, 0, make(map[string]bool))
}

func (e *Engine) resolveFieldTypeOnStructVisited(
	ctx context.Context,
	baseType goResolvedType,
	fieldName string,
	sourceAbs string,
	sourceIdx *goASTFileIndex,
	activeTags map[string]bool,
	deadline time.Time,
	embedDepth int,
	aliasDepth int,
	visited map[string]bool,
) (goResolvedType, bool) {
	if embedDepth > 1 || aliasDepth > astMaxTypeResolveDepth || baseType.pkgDir == "" || baseType.typeName == "" {
		return goResolvedType{}, false
	}
	if visited == nil {
		visited = make(map[string]bool)
	}
	vKey := typeVisitKey(baseType)
	if visited[vKey] {
		return goResolvedType{}, false
	}
	visited[vKey] = true

	files := e.filesForResolvedType(ctx, baseType, sourceAbs, sourceIdx, activeTags, deadline)
	var typeDecl *goASTDecl
	var typeFile *goASTFileIndex

	// 1. Direct named field on baseType.
	for _, pf := range files {
		for i := range pf.decls {
			d := &pf.decls[i]
			if d.Kind == "field" && d.ParentType == baseType.typeName && d.Name == fieldName && d.TypeExpr != "" {
				return e.resolveTypeStringInFile(d.TypeExpr, pf, activeTags, deadline)
			}
			if d.ParentType == "" && d.Name == baseType.typeName && (d.Kind == "struct" || d.Kind == "type") {
				typeDecl = d
				typeFile = pf
			}
		}
	}
	if typeDecl == nil || typeFile == nil {
		return goResolvedType{}, false
	}
	visited[filepath.Clean(baseType.pkgDir)+"\x00"+typeFile.pkgName+"\x00"+baseType.typeName] = true

	// Follow type alias `type A = B` with cycle protection and bounded depth.
	if typeDecl.IsAlias && typeDecl.TypeExpr != "" {
		if aliased, ok := e.resolveTypeStringInFile(typeDecl.TypeExpr, typeFile, activeTags, deadline); ok {
			return e.resolveFieldTypeOnStructVisited(ctx, aliased, fieldName, sourceAbs, sourceIdx, activeTags, deadline, embedDepth, aliasDepth+1, visited)
		}
	}

	// 2. Embedded struct field accessed directly by its type name (`s.EmbeddedRepo`) or 1-level promoted field.
	for _, embExpr := range typeDecl.EmbeddedTypes {
		embType, ok := e.resolveTypeStringInFile(embExpr, typeFile, activeTags, deadline)
		if !ok {
			continue
		}
		if embType.typeName == fieldName {
			return embType, true
		}
		if ft, ok := e.resolveFieldTypeOnStructVisited(ctx, embType, fieldName, sourceAbs, sourceIdx, activeTags, deadline, embedDepth+1, aliasDepth, visited); ok {
			return ft, true
		}
	}
	return goResolvedType{}, false
}

func (e *Engine) lookupMemberOnType(
	ctx context.Context,
	recvType goResolvedType,
	memberName string,
	sourceAbs string,
	sourceIdx *goASTFileIndex,
	activeTags map[string]bool,
	deadline time.Time,
) []memberMatch {
	return e.lookupMemberOnTypeDepth(ctx, recvType, memberName, sourceAbs, sourceIdx, activeTags, deadline, 0, 0, make(map[string]bool))
}

func (e *Engine) lookupMemberOnTypeDepth(
	ctx context.Context,
	recvType goResolvedType,
	memberName string,
	sourceAbs string,
	sourceIdx *goASTFileIndex,
	activeTags map[string]bool,
	deadline time.Time,
	embedDepth int,
	aliasDepth int,
	visited map[string]bool,
) []memberMatch {
	if embedDepth > 1 || aliasDepth > astMaxTypeResolveDepth || recvType.pkgDir == "" || recvType.typeName == "" {
		return nil
	}
	if visited == nil {
		visited = make(map[string]bool)
	}
	vKey := typeVisitKey(recvType)
	if visited[vKey] {
		return nil
	}
	visited[vKey] = true

	files := e.filesForResolvedType(ctx, recvType, sourceAbs, sourceIdx, activeTags, deadline)
	var direct []memberMatch
	seen := make(map[string]bool)
	var typeDecl *goASTDecl
	var typeFile *goASTFileIndex

	for _, pf := range files {
		for i := range pf.decls {
			d := &pf.decls[i]
			if d.ParentType == "" && d.Name == recvType.typeName && (d.Kind == "struct" || d.Kind == "interface" || d.Kind == "type") {
				typeDecl = d
				typeFile = pf
			}
			matched := false
			switch d.Kind {
			case "method":
				matched = d.ReceiverType == recvType.typeName && d.Name == memberName
			case "field", "iface_method":
				matched = d.ParentType == recvType.typeName && d.Name == memberName
			}
			if matched {
				loc := e.declLocation(pf.path, d)
				key := locKey(loc)
				if !seen[key] {
					seen[key] = true
					direct = append(direct, memberMatch{loc: loc, decl: *d, declFileIdx: pf})
				}
			}
		}
	}
	if len(direct) > 0 {
		return direct
	}
	if typeDecl == nil || typeFile == nil {
		return nil
	}
	visited[filepath.Clean(recvType.pkgDir)+"\x00"+typeFile.pkgName+"\x00"+recvType.typeName] = true

	// Follow type alias `type Alias = Target` with cycle protection.
	if typeDecl.IsAlias && typeDecl.TypeExpr != "" {
		if aliased, ok := e.resolveTypeStringInFile(typeDecl.TypeExpr, typeFile, activeTags, deadline); ok {
			return e.lookupMemberOnTypeDepth(ctx, aliased, memberName, sourceAbs, sourceIdx, activeTags, deadline, embedDepth, aliasDepth+1, visited)
		}
	}

	// Check embedded field name match (`s.BaseRepo` jumps to `type BaseRepo`) and 1-level embedded members.
	var promoted []memberMatch
	for _, embExpr := range typeDecl.EmbeddedTypes {
		embType, ok := e.resolveTypeStringInFile(embExpr, typeFile, activeTags, deadline)
		if !ok {
			continue
		}
		if embType.typeName == memberName {
			embFiles := e.filesForResolvedType(ctx, embType, sourceAbs, sourceIdx, activeTags, deadline)
			for _, ef := range embFiles {
				for i := range ef.decls {
					d := &ef.decls[i]
					if d.ParentType == "" && d.Name == embType.typeName && (d.Kind == "struct" || d.Kind == "interface" || d.Kind == "type") {
						loc := e.declLocation(ef.path, d)
						key := locKey(loc)
						if !seen[key] {
							seen[key] = true
							promoted = append(promoted, memberMatch{loc: loc, decl: *d, declFileIdx: ef})
						}
					}
				}
			}
			continue
		}
		sub := e.lookupMemberOnTypeDepth(ctx, embType, memberName, sourceAbs, sourceIdx, activeTags, deadline, embedDepth+1, aliasDepth, visited)
		for _, m := range sub {
			key := locKey(m.loc)
			if !seen[key] {
				seen[key] = true
				promoted = append(promoted, m)
			}
		}
	}
	return promoted
}

func (e *Engine) filesForResolvedType(
	ctx context.Context,
	rt goResolvedType,
	sourceAbs string,
	sourceIdx *goASTFileIndex,
	activeTags map[string]bool,
	deadline time.Time,
) []*goASTFileIndex {
	sourceDir := filepath.Dir(sourceAbs)
	if sameCleanDir(rt.pkgDir, sourceDir) && (rt.pkgName == "" || rt.pkgName == sourceIdx.pkgName) {
		out := []*goASTFileIndex{sourceIdx}
		out = append(out, e.collectSamePackageIndices(ctx, sourceAbs, sourceIdx, activeTags, deadline)...)
		return out
	}
	includeTests := rt.fromTestFile || strings.HasSuffix(rt.pkgName, "_test")
	return e.collectTargetPackageIndices(ctx, rt.pkgDir, includeTests, rt.pkgName, activeTags, deadline)
}

// searchMethodCandidates searches same-package and imported workspace packages
// (bounded to astCandidateMaxFiles and astCandidateBudget) for methods / interface
// methods named sym. Results are ALWAYS NavConfidenceCandidate and sorted:
// same-pkg > prod > test > interface.
func (e *Engine) searchMethodCandidates(
	ctx context.Context,
	sourceAbs string,
	sourceIdx *goASTFileIndex,
	sym string,
	activeTags map[string]bool,
) []NavChoice {
	if sym == "" || isGoBuiltinOrPredeclared(sym) {
		return nil
	}
	deadline := time.Now().Add(astCandidateBudget)
	scanned := 0

	type rankedChoice struct {
		choice NavChoice
		tier   int
	}
	var items []rankedChoice
	seen := make(map[string]bool)

	scanIndex := func(idx *goASTFileIndex, samePkg bool) {
		if idx == nil {
			return
		}
		for i := range idx.decls {
			d := &idx.decls[i]
			if d.Name != sym {
				continue
			}
			if d.Kind != "method" && d.Kind != "iface_method" {
				continue
			}
			if !samePkg && !ast.IsExported(sym) {
				continue
			}
			loc := e.declLocation(idx.path, d)
			key := locKey(loc)
			if seen[key] {
				continue
			}
			seen[key] = true
			isTest := isTestOrMockPath(loc.RelPath) || strings.HasSuffix(idx.path, "_test.go")
			kind := declChoiceKind(d, loc.RelPath)
			tier := 0
			switch {
			case d.IsInterface:
				if samePkg {
					tier = 4
				} else {
					tier = 5
				}
			case samePkg && !isTest:
				tier = 0
			case samePkg && isTest:
				tier = 1
			case !samePkg && !isTest:
				tier = 2
			default:
				tier = 3
			}
			items = append(items, rankedChoice{
				choice: NavChoice{Location: loc, Kind: kind},
				tier:   tier,
			})
		}
	}

	// 1. Source file + same-package sibling files.
	scanIndex(sourceIdx, true)
	scanned++
	for _, sib := range e.collectSamePackageIndices(ctx, sourceAbs, sourceIdx, activeTags, deadline) {
		if scanned >= astCandidateMaxFiles || time.Now().After(deadline) || (ctx != nil && ctx.Err() != nil) {
			break
		}
		scanIndex(sib, true)
		scanned++
	}

	// 2. Imported workspace packages (only workspace/local packages, never scanning huge external trees).
	if ast.IsExported(sym) && scanned < astCandidateMaxFiles && time.Now().Before(deadline) {
		sourceDir := filepath.Dir(sourceAbs)
		visitedDirs := map[string]bool{filepath.Clean(sourceDir): true}
		for _, imp := range sourceIdx.imports {
			if scanned >= astCandidateMaxFiles || time.Now().After(deadline) || (ctx != nil && ctx.Err() != nil) {
				break
			}
			if imp.Alias == "_" || imp.Path == "" {
				continue
			}
			dir, exact := e.resolveGoImportDirStrict(imp.Path, sourceDir)
			if !exact || dir == "" {
				continue
			}
			cleanDir := filepath.Clean(dir)
			if visitedDirs[cleanDir] || !e.isWorkspaceOrLocalDir(cleanDir, sourceDir) {
				continue
			}
			visitedDirs[cleanDir] = true
			paths := e.collectDirGoPaths(cleanDir, false)
			for _, p := range paths {
				if scanned >= astCandidateMaxFiles || time.Now().After(deadline) || (ctx != nil && ctx.Err() != nil) {
					break
				}
				if !matchesHostFilename(filepath.Base(p)) {
					continue
				}
				pf := e.getOrIndexGoFile(ctx, p, deadline)
				scanned++
				if pf == nil || pf.incomplete || pf.pkgName == "" || strings.HasSuffix(pf.pkgName, "_test") {
					continue
				}
				if !matchesBuildConstraints(pf.buildHeader, activeTags) {
					continue
				}
				scanIndex(pf, false)
			}
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].tier != items[j].tier {
			return items[i].tier < items[j].tier
		}
		li, lj := items[i].choice.Location, items[j].choice.Location
		if li.Path != lj.Path {
			return li.Path < lj.Path
		}
		if li.Line != lj.Line {
			return li.Line < lj.Line
		}
		return li.Col < lj.Col
	})

	out := make([]NavChoice, len(items))
	for i, it := range items {
		out[i] = it.choice
	}
	return out
}

func (e *Engine) isWorkspaceOrLocalDir(dir, sourceDir string) bool {
	// Skip stdlib GOROOT and GOMODCACHE when doing unknown-receiver candidate search.
	if goroot := effectiveGOROOT(); goroot != "" {
		if _, within := pathWithinDir(goroot, dir); within {
			return false
		}
	}
	if modCache := effectiveGoModCache(); modCache != "" {
		if _, within := pathWithinDir(modCache, dir); within {
			return false
		}
	}
	if e != nil {
		for _, r := range e.WorkspaceRoots() {
			if _, within := pathWithinDir(r.Dir, dir); within {
				return true
			}
		}
	}
	if modRoot, _ := findNearestGoMod(sourceDir); modRoot != "" {
		if _, within := pathWithinDir(modRoot, dir); within {
			return true
		}
	}
	if gw := findAndParseGoWork(sourceDir); gw != nil {
		if _, within := pathWithinDir(gw.workDir, dir); within {
			return true
		}
		for _, u := range gw.uses {
			if _, within := pathWithinDir(u.dir, dir); within {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Same-Package & Target-Package Collection + Build Constraint Filtering
// ---------------------------------------------------------------------------

type triBool uint8

const (
	triFalse triBool = iota
	triTrue
	triUnknown
)

var goReleaseTagSet = func() map[string]bool {
	m := make(map[string]bool, len(build.Default.ReleaseTags))
	for _, t := range build.Default.ReleaseTags {
		m[t] = true
	}
	return m
}()

func effectiveGOOS() string {
	if v := strings.TrimSpace(os.Getenv("GOOS")); v != "" {
		return v
	}
	return runtime.GOOS
}

func effectiveGOARCH() string {
	if v := strings.TrimSpace(os.Getenv("GOARCH")); v != "" {
		return v
	}
	return runtime.GOARCH
}

func effectiveCgoEnabled(goos, goarch string) bool {
	if v := strings.TrimSpace(os.Getenv("CGO_ENABLED")); v != "" {
		return v == "1"
	}
	if goos != runtime.GOOS || goarch != runtime.GOARCH {
		return false
	}
	return build.Default.CgoEnabled
}

func isUnixGOOS(goos string) bool {
	switch goos {
	case "aix", "android", "darwin", "dragonfly", "freebsd", "hurd", "illumos", "ios", "linux", "netbsd", "openbsd", "solaris":
		return true
	}
	return false
}

func collectBuildTagsFromFlags(flags []string, out map[string]bool) {
	for i := 0; i < len(flags); i++ {
		f := strings.TrimSpace(flags[i])
		var val string
		switch {
		case strings.HasPrefix(f, "-tags="):
			val = strings.TrimPrefix(f, "-tags=")
		case strings.HasPrefix(f, "--tags="):
			val = strings.TrimPrefix(f, "--tags=")
		case (f == "-tags" || f == "--tags") && i+1 < len(flags):
			i++
			val = flags[i]
		}
		val = strings.Trim(val, `"'`)
		for _, part := range strings.FieldsFunc(val, func(r rune) bool { return r == ',' || r == ' ' }) {
			if part != "" {
				out[part] = true
			}
		}
	}
}

func collectBuildFlagsFromMapValue(raw any, out *[]string) {
	switch v := raw.(type) {
	case []string:
		*out = append(*out, v...)
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				*out = append(*out, s)
			}
		}
	}
}

func (e *Engine) collectGoBuildFlags() []string {
	var flags []string
	if gf := strings.TrimSpace(os.Getenv("GOFLAGS")); gf != "" {
		flags = append(flags, strings.Fields(gf)...)
	}
	if e != nil {
		e.lspMu.RLock()
		cfg, ok := e.lspConfigs["go"]
		e.lspMu.RUnlock()
		if ok {
			flags = append(flags, cfg.ExtraBuildFlags...)
			for _, m := range []map[string]any{cfg.InitOptions, cfg.Settings} {
				if m == nil {
					continue
				}
				collectBuildFlagsFromMapValue(m["buildFlags"], &flags)
				if nested, ok := m["gopls"].(map[string]any); ok {
					collectBuildFlagsFromMapValue(nested["buildFlags"], &flags)
				}
			}
		}
	}
	return flags
}

func (e *Engine) activeBuildTagsForHeader(headerSrc string) map[string]bool {
	tags := make(map[string]bool)
	for _, t := range extractGoBuildTags(headerSrc) {
		// Do not inject arch micro-level tags (e.g. arm64.v8.0, amd64.v3) as custom tags;
		// they are evaluated strictly by evalHostTagTri.
		if dot := strings.IndexByte(t, '.'); dot > 0 && knownGOARCH[t[:dot]] {
			continue
		}
		tags[t] = true
	}
	collectBuildTagsFromFlags(e.collectGoBuildFlags(), tags)
	return tags
}

func evalBuildConstraints(headerSrc string, activeTags map[string]bool) triBool {
	expr := parseGoBuildConstraint(headerSrc)
	if expr == nil {
		return triTrue
	}
	goos := effectiveGOOS()
	goarch := effectiveGOARCH()
	cgoOn := effectiveCgoEnabled(goos, goarch)
	return evalConstraintTri(expr, activeTags, goos, goarch, cgoOn)
}

func evalConstraintTri(expr constraint.Expr, activeTags map[string]bool, goos, goarch string, cgoOn bool) triBool {
	switch ex := expr.(type) {
	case *constraint.TagExpr:
		if activeTags[ex.Tag] {
			return triTrue
		}
		return evalHostTagTri(ex.Tag, goos, goarch, cgoOn)
	case *constraint.NotExpr:
		switch evalConstraintTri(ex.X, activeTags, goos, goarch, cgoOn) {
		case triTrue:
			return triFalse
		case triFalse:
			return triTrue
		default:
			return triUnknown
		}
	case *constraint.AndExpr:
		l := evalConstraintTri(ex.X, activeTags, goos, goarch, cgoOn)
		if l == triFalse {
			return triFalse
		}
		r := evalConstraintTri(ex.Y, activeTags, goos, goarch, cgoOn)
		if r == triFalse {
			return triFalse
		}
		if l == triTrue && r == triTrue {
			return triTrue
		}
		return triUnknown
	case *constraint.OrExpr:
		l := evalConstraintTri(ex.X, activeTags, goos, goarch, cgoOn)
		if l == triTrue {
			return triTrue
		}
		r := evalConstraintTri(ex.Y, activeTags, goos, goarch, cgoOn)
		if r == triTrue {
			return triTrue
		}
		if l == triFalse && r == triFalse {
			return triFalse
		}
		return triUnknown
	default:
		return triUnknown
	}
}

func evalHostTagTri(tag, goos, goarch string, cgoOn bool) triBool {
	if tag == goos || tag == goarch || tag == "gc" {
		return triTrue
	}
	if tag == "cgo" {
		if cgoOn {
			return triTrue
		}
		return triFalse
	}
	if tag == "unix" {
		if isUnixGOOS(goos) {
			return triTrue
		}
		return triFalse
	}
	if strings.HasPrefix(tag, "go1.") {
		if len(goReleaseTagSet) > 0 {
			if goReleaseTagSet[tag] {
				return triTrue
			}
			return triFalse
		}
		return triTrue
	}
	if dot := strings.IndexByte(tag, '.'); dot > 0 {
		arch := tag[:dot]
		feat := tag[dot+1:]
		if knownGOARCH[arch] {
			return evalArchFeatureTagTri(arch, feat, goarch)
		}
	}
	return triFalse
}

func evalArchFeatureTagTri(arch, feat, hostArch string) triBool {
	if arch != hostArch {
		return triFalse
	}
	switch arch {
	case "arm64":
		if feat == "v8.0" {
			return triTrue
		}
		reqMaj, reqMin, ok := parseArm64Level(feat)
		if !ok {
			return triUnknown
		}
		envVal := strings.TrimSpace(os.Getenv("GOARM64"))
		if envVal == "" {
			// Without explicit GOARM64, levels above baseline v8.0 depend on `go env GOARM64`.
			return triUnknown
		}
		basePart := strings.Split(envVal, ",")[0]
		curMaj, curMin, ok := parseArm64Level(basePart)
		if !ok {
			return triUnknown
		}
		if arm64LevelImplies(curMaj, curMin, reqMaj, reqMin) {
			return triTrue
		}
		return triFalse

	case "amd64":
		if feat == "v1" {
			return triTrue
		}
		reqLvl, ok := parseAmd64Level(feat)
		if !ok {
			return triUnknown
		}
		envVal := strings.TrimSpace(os.Getenv("GOAMD64"))
		if envVal == "" {
			// Without explicit GOAMD64, micro-levels v2..v4 are uncertain.
			return triUnknown
		}
		curLvl, ok := parseAmd64Level(envVal)
		if !ok {
			return triUnknown
		}
		if curLvl >= reqLvl {
			return triTrue
		}
		return triFalse

	case "arm":
		if feat == "5" {
			return triTrue
		}
		if envVal := strings.TrimSpace(os.Getenv("GOARM")); envVal != "" {
			base := strings.Split(envVal, ",")[0]
			reqN, err1 := strconv.Atoi(feat)
			curN, err2 := strconv.Atoi(base)
			if err1 == nil && err2 == nil {
				if curN >= reqN {
					return triTrue
				}
				return triFalse
			}
		}
		return triUnknown

	case "ppc64", "ppc64le":
		if feat == "power8" {
			return triTrue
		}
		if envVal := strings.TrimSpace(os.Getenv("GOPPC64")); envVal != "" {
			reqN, err1 := strconv.Atoi(strings.TrimPrefix(feat, "power"))
			curN, err2 := strconv.Atoi(strings.TrimPrefix(envVal, "power"))
			if err1 == nil && err2 == nil {
				if curN >= reqN {
					return triTrue
				}
				return triFalse
			}
		}
		return triUnknown

	case "riscv64":
		if feat == "rva20u64" {
			return triTrue
		}
		return triUnknown

	case "386":
		if feat == "387" {
			return triTrue
		}
		if envVal := strings.TrimSpace(os.Getenv("GO386")); envVal != "" {
			if envVal == feat {
				return triTrue
			}
			return triFalse
		}
		return triUnknown

	default:
		return triUnknown
	}
}

func parseAmd64Level(s string) (int, bool) {
	if !strings.HasPrefix(s, "v") || len(s) != 2 {
		return 0, false
	}
	n := int(s[1] - '0')
	if n < 1 || n > 4 {
		return 0, false
	}
	return n, true
}

func parseArm64Level(s string) (maj, min int, ok bool) {
	if !strings.HasPrefix(s, "v") {
		return 0, 0, false
	}
	parts := strings.Split(s[1:], ".")
	if len(parts) != 2 {
		return 0, 0, false
	}
	mj, err1 := strconv.Atoi(parts[0])
	mn, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || (mj != 8 && mj != 9) || mn < 0 || mn > 9 {
		return 0, 0, false
	}
	return mj, mn, true
}

func arm64LevelImplies(curMaj, curMin, reqMaj, reqMin int) bool {
	if curMaj == reqMaj {
		return curMin >= reqMin
	}
	// ARMv9.k includes ARMv8.(k+5) (capped at v8.9).
	if curMaj == 9 && reqMaj == 8 {
		impliedV8 := curMin + 5
		if impliedV8 > 9 {
			impliedV8 = 9
		}
		return impliedV8 >= reqMin
	}
	return false
}

func matchesBuildConstraints(headerSrc string, activeTags map[string]bool) bool {
	return evalBuildConstraints(headerSrc, activeTags) != triFalse
}

var knownGOOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "nacl": true, "netbsd": true,
	"openbsd": true, "plan9": true, "solaris": true, "wasip1": true,
	"windows": true, "zos": true,
}

var knownGOARCH = map[string]bool{
	"386": true, "amd64": true, "amd64p32": true, "arm": true,
	"armbe": true, "arm64": true, "arm64be": true, "loong64": true,
	"mips": true, "mipsle": true, "mips64": true, "mips64le": true,
	"mips64p32": true, "mips64p32le": true, "ppc": true, "ppc64": true,
	"ppc64le": true, "riscv": true, "riscv64": true, "s390": true,
	"s390x": true, "sparc": true, "sparc64": true, "wasm": true,
}

// matchesHostFilename implements Go's go/build filename GOOS/GOARCH suffix filtering.
func matchesHostFilename(baseName string) bool {
	if !strings.HasSuffix(baseName, ".go") {
		return false
	}
	if strings.HasPrefix(baseName, ".") || strings.HasPrefix(baseName, "_") {
		return false
	}
	stem := strings.TrimSuffix(baseName, ".go")
	stem = strings.TrimSuffix(stem, "_test")
	parts := strings.Split(stem, "_")
	if len(parts) < 2 {
		return true
	}
	goos := effectiveGOOS()
	goarch := effectiveGOARCH()
	last := parts[len(parts)-1]
	if len(parts) >= 3 {
		prev := parts[len(parts)-2]
		if knownGOOS[prev] && knownGOARCH[last] {
			return prev == goos && last == goarch
		}
	}
	if knownGOOS[last] {
		return last == goos
	}
	if knownGOARCH[last] {
		return last == goarch
	}
	return true
}

func (e *Engine) collectSamePackageIndices(
	ctx context.Context,
	sourceAbs string,
	sourceIdx *goASTFileIndex,
	activeTags map[string]bool,
	deadline time.Time,
) []*goASTFileIndex {
	if sourceIdx == nil || sourceIdx.pkgName == "" {
		return nil
	}
	sourceClean := filepath.Clean(sourceAbs)
	sourceDir := filepath.Dir(sourceClean)
	sourceIsTest := strings.HasSuffix(sourceClean, "_test.go")
	isBlackBoxTest := sourceIsTest && strings.HasSuffix(sourceIdx.pkgName, "_test")

	paths := e.collectDirGoPaths(sourceDir, sourceIsTest)
	var out []*goASTFileIndex
	for _, p := range paths {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			break
		}
		cleanP := filepath.Clean(p)
		if cleanP == sourceClean {
			continue
		}
		pIsTest := strings.HasSuffix(cleanP, "_test.go")
		if isBlackBoxTest && !pIsTest {
			continue
		}
		if !sourceIsTest && pIsTest {
			continue
		}
		if !matchesHostFilename(filepath.Base(cleanP)) {
			continue
		}
		idx := e.getOrIndexGoFile(ctx, cleanP, deadline)
		if idx == nil || idx.incomplete {
			continue
		}
		if idx.pkgName != sourceIdx.pkgName {
			continue
		}
		if !matchesBuildConstraints(idx.buildHeader, activeTags) {
			continue
		}
		out = append(out, idx)
	}
	return out
}

func (e *Engine) collectTargetPackageIndices(
	ctx context.Context,
	targetDir string,
	includeTests bool,
	expectedPkgName string,
	activeTags map[string]bool,
	deadline time.Time,
) []*goASTFileIndex {
	paths := e.collectDirGoPaths(targetDir, includeTests)
	var out []*goASTFileIndex
	resolvedPkg := expectedPkgName
	for _, p := range paths {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			break
		}
		if !matchesHostFilename(filepath.Base(p)) {
			continue
		}
		idx := e.getOrIndexGoFile(ctx, p, deadline)
		if idx == nil || idx.incomplete || idx.pkgName == "" {
			continue
		}
		if !includeTests && strings.HasSuffix(idx.pkgName, "_test") {
			continue
		}
		if !matchesBuildConstraints(idx.buildHeader, activeTags) {
			continue
		}
		if resolvedPkg != "" && idx.pkgName != resolvedPkg {
			continue
		}
		if resolvedPkg == "" {
			resolvedPkg = idx.pkgName
		}
		out = append(out, idx)
	}
	return out
}

func (e *Engine) firstNonTestGoFileInDir(ctx context.Context, dir string, activeTags map[string]bool) string {
	paths := e.collectDirGoPaths(dir, false)
	deadline := time.Now().Add(astLargeScanBudget)
	for _, p := range paths {
		if ctx != nil && ctx.Err() != nil {
			return ""
		}
		if !matchesHostFilename(filepath.Base(p)) {
			continue
		}
		idx := e.getOrIndexGoFile(ctx, p, deadline)
		if idx == nil || idx.incomplete || idx.pkgName == "" || strings.HasSuffix(idx.pkgName, "_test") {
			continue
		}
		if !matchesBuildConstraints(idx.buildHeader, activeTags) {
			continue
		}
		return filepath.Clean(p)
	}
	return ""
}

func (e *Engine) readFirstLinePreview(absPath string) string {
	lines := e.ReadDocumentLines(absPath, 1, 1)
	if len(lines) == 0 {
		return ""
	}
	return truncateUTF8(strings.TrimSpace(lines[0]), astMaxPreviewBytes)
}

func findImportByQualifier(idx *goASTFileIndex, qual string) (goASTImport, bool) {
	if idx == nil || qual == "" {
		return goASTImport{}, false
	}
	for _, imp := range idx.imports {
		if imp.Alias == qual && imp.Alias != "_" && imp.Alias != "." {
			return imp, true
		}
	}
	for _, imp := range idx.imports {
		if imp.Alias == "" && imp.DefaultName == qual {
			return imp, true
		}
	}
	return goASTImport{}, false
}

func (e *Engine) findImportForQualifier(
	ctx context.Context,
	idx *goASTFileIndex,
	qual, fromDir string,
	activeTags map[string]bool,
	deadline time.Time,
) (goASTImport, bool) {
	if imp, ok := findImportByQualifier(idx, qual); ok {
		return imp, true
	}
	if idx == nil || qual == "" {
		return goASTImport{}, false
	}
	// Fallback for unaliased imports whose declared `package` name differs from the last path segment
	// (e.g. directory `foo-bar` declaring `package foobar`).
	for _, imp := range idx.imports {
		if imp.Alias != "" || imp.Path == "" {
			continue
		}
		dir, exact := e.resolveGoImportDirStrict(imp.Path, fromDir)
		if !exact || dir == "" {
			continue
		}
		pkgFiles := e.collectTargetPackageIndices(ctx, dir, false, "", activeTags, deadline)
		if len(pkgFiles) > 0 && pkgFiles[0].pkgName == qual {
			return imp, true
		}
	}
	return goASTImport{}, false
}

// ---------------------------------------------------------------------------
// Strict 6-Tier Go Toolchain Import Resolution
// ---------------------------------------------------------------------------

type goModReplace struct {
	OldPath string
	OldVer  string
	NewPath string
	NewVer  string
	BaseDir string
}

type goModRequire struct {
	Path     string
	Version  string
	Indirect bool
}

type goModFileInfo struct {
	modRoot    string
	modulePath string
	replaces   []goModReplace
	requires   []goModRequire
}

type goWorkUse struct {
	dir     string
	modPath string
	modInfo *goModFileInfo
}

type goWorkInfo struct {
	workDir  string
	uses     []goWorkUse
	replaces []goModReplace
}

// resolveGoImportDirStrict resolves importPath from fromDir following strict Go toolchain precedence:
//   - In workspace mode (active go.work, GOWORK != "off"):
//     1. go.work `use` modules (longest module path prefix match)
//     2. Consistent workspace `<workDir>/vendor/` (overrides replace/modcache unless -mod=readonly/mod)
//     3. `go.work` replace directives (override use modules' replaces)
//     4. Combined `use` modules' `go.mod` replace directives (failing conservatively on conflicts)
//     5. Nearest `go.mod` module root + `e.WorkspaceRoots()` module roots
//     6. `GOROOT/src` (stdlib)
//     7. Unambiguous `GOMODCACHE`
//   - In module mode (no active go.work):
//     1. Nearest `go.mod` main module root
//     2. Consistent `<modRoot>/vendor/` (overrides replace/modcache unless -mod=readonly/mod)
//     3. Nearest `go.mod` replace directives
//     4. `e.WorkspaceRoots()` module roots
//     5. `GOROOT/src` (stdlib)
//     6. Unambiguous `GOMODCACHE`
func (e *Engine) resolveGoImportDirStrict(importPath, fromDir string) (string, bool) {
	importPath = strings.Trim(strings.TrimSpace(importPath), "/")
	if importPath == "" || importPath == "C" {
		return "", false
	}

	modInfo := findAndParseNearestGoMod(fromDir)
	reqVer := ""
	if modInfo != nil {
		_, reqVer = longestRequireMatch(modInfo.requires, importPath)
	}

	var modVerReplace *goModReplace
	var workInfo *goWorkInfo
	if strings.TrimSpace(os.Getenv("GOWORK")) != "off" {
		workInfo = findAndParseGoWork(fromDir)
	}

	if workInfo != nil {
		// Workspace Tier 1: go.work `use` directories (longest module path prefix match).
		bestLen := -1
		bestDir := ""
		ambiguous := false
		for _, u := range workInfo.uses {
			if u.modPath == "" {
				continue
			}
			if importPath == u.modPath || strings.HasPrefix(importPath, u.modPath+"/") {
				rel := strings.TrimPrefix(strings.TrimPrefix(importPath, u.modPath), "/")
				cand := u.dir
				if rel != "" {
					cand = filepath.Join(u.dir, filepath.FromSlash(rel))
				}
				if isExistingDir(cand) {
					if len(u.modPath) > bestLen {
						bestLen = len(u.modPath)
						bestDir = filepath.Clean(cand)
						ambiguous = false
					} else if len(u.modPath) == bestLen && !sameCleanDir(bestDir, cand) {
						ambiguous = true
					}
				}
			}
		}
		if ambiguous {
			return "", false
		}
		if bestDir != "" {
			return bestDir, true
		}

		// Workspace Tier 2: Consistent `<workDir>/vendor/` takes precedence over replaces/modcache.
		if e.isVendorValidForWork(workInfo, importPath) {
			vendorCand := filepath.Join(workInfo.workDir, "vendor", filepath.FromSlash(importPath))
			if isExistingDir(vendorCand) {
				return filepath.Clean(vendorCand), true
			}
		}

		// Collect reqVer across workspace use modules if not found in nearest modInfo.
		workReqMod, workReqVer, reqConflict := findWorkspaceRequireVersion(workInfo, modInfo, importPath)
		if reqVer == "" && !reqConflict {
			reqVer = workReqVer
		}

		// Workspace Tier 3: go.work replace directives (highest replace precedence).
		if dir, matched, modRepl := matchReplaceDirective(workInfo.replaces, workInfo.workDir, importPath, reqVer); matched {
			if modRepl != nil {
				modVerReplace = modRepl
			} else if dir != "" {
				return dir, true
			} else {
				// Matched a local replace whose target dir does not exist -> do not fall back.
				return "", false
			}
		}

		// Workspace Tier 4: Combined `use` modules' `go.mod` replace directives.
		if modVerReplace == nil {
			dir, matched, modRepl, conflict := matchWorkspaceUseReplaces(workInfo, modInfo, importPath, reqVer)
			if conflict {
				return "", false
			}
			if matched {
				if modRepl != nil {
					modVerReplace = modRepl
				} else if dir != "" {
					return dir, true
				} else {
					return "", false
				}
			}
		}

		// Workspace Tier 5: Nearest go.mod module root + e.WorkspaceRoots() module roots.
		if modVerReplace == nil {
			if dir, ok := resolveModuleRootMatch(modInfo, importPath); ok {
				return dir, true
			}
			if dir, found, ambig := e.resolveWorkspaceRootsMatch(importPath); ambig {
				return "", false
			} else if found {
				return dir, true
			}
		}

		// Workspace Tier 6: GOROOT/src (stdlib).
		if isStdlibImportPath(importPath) && modVerReplace == nil {
			if goroot := effectiveGOROOT(); goroot != "" {
				cand := filepath.Join(goroot, "src", filepath.FromSlash(importPath))
				if isExistingDir(cand) {
					return filepath.Clean(cand), true
				}
			}
		}

		// Workspace Tier 7: Unambiguous GOMODCACHE.
		if modCache := effectiveGoModCache(); modCache != "" && isExistingDir(modCache) {
			if modVerReplace != nil {
				rel := strings.TrimPrefix(strings.TrimPrefix(importPath, modVerReplace.OldPath), "/")
				if cand := modCachePackageDir(modCache, modVerReplace.NewPath, modVerReplace.NewVer, rel); cand != "" {
					return cand, true
				}
				return "", false
			}
			if !reqConflict && workReqMod != "" && workReqVer != "" {
				rel := strings.TrimPrefix(strings.TrimPrefix(importPath, workReqMod), "/")
				if cand := modCachePackageDir(modCache, workReqMod, workReqVer, rel); cand != "" {
					return cand, true
				}
			}
		}
		return "", false
	}

	// --- Module mode (no active go.work) ---

	// Tier 1: Nearest go.mod main module root (main module is never vendored).
	if dir, ok := resolveModuleRootMatch(modInfo, importPath); ok {
		return dir, true
	}

	// Tier 2: Consistent `<modRoot>/vendor/` takes precedence over replace/modcache unless -mod=readonly/mod.
	if modInfo != nil {
		if e.isVendorValidForMod(modInfo.modRoot, modInfo, importPath) {
			vendorCand := filepath.Join(modInfo.modRoot, "vendor", filepath.FromSlash(importPath))
			if isExistingDir(vendorCand) {
				return filepath.Clean(vendorCand), true
			}
		}
	}

	// Tier 3: Nearest go.mod replace directives.
	if modInfo != nil {
		if dir, matched, modRepl := matchReplaceDirective(modInfo.replaces, modInfo.modRoot, importPath, reqVer); matched {
			if modRepl != nil {
				modVerReplace = modRepl
			} else if dir != "" {
				return dir, true
			} else {
				// Matched local replace whose target dir does not exist -> never fall back to stale modcache.
				return "", false
			}
		}
	}

	// Tier 4: e.WorkspaceRoots() module roots (multi-root workspace without go.work).
	if modVerReplace == nil {
		if dir, found, ambig := e.resolveWorkspaceRootsMatch(importPath); ambig {
			return "", false
		} else if found {
			return dir, true
		}
	}

	// Tier 5: GOROOT/src (stdlib).
	if isStdlibImportPath(importPath) && modVerReplace == nil {
		if goroot := effectiveGOROOT(); goroot != "" {
			cand := filepath.Join(goroot, "src", filepath.FromSlash(importPath))
			if isExistingDir(cand) {
				return filepath.Clean(cand), true
			}
		}
	}

	// Tier 6: Unambiguous GOMODCACHE.
	if modCache := effectiveGoModCache(); modCache != "" && isExistingDir(modCache) {
		if modVerReplace != nil {
			rel := strings.TrimPrefix(strings.TrimPrefix(importPath, modVerReplace.OldPath), "/")
			if cand := modCachePackageDir(modCache, modVerReplace.NewPath, modVerReplace.NewVer, rel); cand != "" {
				return cand, true
			}
			return "", false
		}
		if modInfo != nil {
			if reqMod, ver := longestRequireMatch(modInfo.requires, importPath); reqMod != "" && ver != "" {
				// Confirm no conflicting replace exists in go.mod for reqMod.
				if _, hasRepl, _ := matchReplaceDirective(modInfo.replaces, modInfo.modRoot, importPath, ver); !hasRepl {
					rel := strings.TrimPrefix(strings.TrimPrefix(importPath, reqMod), "/")
					if cand := modCachePackageDir(modCache, reqMod, ver, rel); cand != "" {
						return cand, true
					}
				}
			}
		}
	}

	return "", false
}

func resolveModuleRootMatch(modInfo *goModFileInfo, importPath string) (string, bool) {
	if modInfo == nil || modInfo.modulePath == "" {
		return "", false
	}
	if importPath == modInfo.modulePath || strings.HasPrefix(importPath, modInfo.modulePath+"/") {
		rel := strings.TrimPrefix(strings.TrimPrefix(importPath, modInfo.modulePath), "/")
		cand := modInfo.modRoot
		if rel != "" {
			cand = filepath.Join(modInfo.modRoot, filepath.FromSlash(rel))
		}
		if isExistingDir(cand) {
			return filepath.Clean(cand), true
		}
	}
	return "", false
}

func (e *Engine) resolveWorkspaceRootsMatch(importPath string) (dir string, found bool, ambiguous bool) {
	if e == nil {
		return "", false, false
	}
	var rootMatches []string
	for _, r := range e.WorkspaceRoots() {
		rMod := findAndParseNearestGoMod(r.Dir)
		if cand, ok := resolveModuleRootMatch(rMod, importPath); ok {
			dup := false
			for _, existing := range rootMatches {
				if sameCleanDir(existing, cand) {
					dup = true
					break
				}
			}
			if !dup {
				rootMatches = append(rootMatches, cand)
			}
		}
	}
	if len(rootMatches) == 1 {
		return rootMatches[0], true, false
	}
	if len(rootMatches) > 1 {
		return "", false, true
	}
	return "", false, false
}

func findWorkspaceRequireVersion(workInfo *goWorkInfo, modInfo *goModFileInfo, importPath string) (modPath, ver string, conflict bool) {
	var allMods []*goModFileInfo
	seenRoots := make(map[string]bool)
	if modInfo != nil {
		allMods = append(allMods, modInfo)
		seenRoots[filepath.Clean(modInfo.modRoot)] = true
	}
	if workInfo != nil {
		for _, u := range workInfo.uses {
			if u.modInfo == nil {
				continue
			}
			cleanRoot := filepath.Clean(u.modInfo.modRoot)
			if seenRoots[cleanRoot] {
				continue
			}
			seenRoots[cleanRoot] = true
			allMods = append(allMods, u.modInfo)
		}
	}
	bestLen := -1
	for _, m := range allMods {
		mp, v := longestRequireMatch(m.requires, importPath)
		if mp == "" || v == "" {
			continue
		}
		if len(mp) > bestLen {
			bestLen = len(mp)
			modPath = mp
			ver = v
			conflict = false
		} else if len(mp) == bestLen && mp == modPath && v != ver {
			conflict = true
		}
	}
	return modPath, ver, conflict
}

func matchWorkspaceUseReplaces(workInfo *goWorkInfo, modInfo *goModFileInfo, importPath, reqVer string) (localDir string, matched bool, modRepl *goModReplace, conflict bool) {
	var allMods []*goModFileInfo
	seenRoots := make(map[string]bool)
	if workInfo != nil {
		for _, u := range workInfo.uses {
			if u.modInfo == nil {
				continue
			}
			cleanRoot := filepath.Clean(u.modInfo.modRoot)
			if seenRoots[cleanRoot] {
				continue
			}
			seenRoots[cleanRoot] = true
			allMods = append(allMods, u.modInfo)
		}
	}
	if modInfo != nil && !seenRoots[filepath.Clean(modInfo.modRoot)] {
		allMods = append(allMods, modInfo)
	}

	var bestRepl *goModReplace
	bestLen := -1
	bestExactVer := false

	for _, m := range allMods {
		r := bestReplaceForImport(m.replaces, importPath, reqVer)
		if r == nil {
			continue
		}
		exactVer := r.OldVer != "" && r.OldVer == reqVer
		switch {
		case len(r.OldPath) > bestLen || (len(r.OldPath) == bestLen && exactVer && !bestExactVer):
			cp := *r
			if cp.BaseDir == "" {
				cp.BaseDir = m.modRoot
			}
			bestRepl = &cp
			bestLen = len(r.OldPath)
			bestExactVer = exactVer
			conflict = false
		case len(r.OldPath) == bestLen && exactVer == bestExactVer && bestRepl != nil:
			baseA := bestRepl.BaseDir
			baseB := r.BaseDir
			if baseB == "" {
				baseB = m.modRoot
			}
			if !sameReplaceTarget(baseA, bestRepl.NewPath, bestRepl.NewVer, baseB, r.NewPath, r.NewVer) {
				conflict = true
			}
		}
	}
	if conflict {
		return "", false, nil, true
	}
	if bestRepl == nil {
		return "", false, nil, false
	}
	if bestRepl.NewVer != "" {
		return "", true, bestRepl, false
	}
	targetRoot := bestRepl.NewPath
	if !filepath.IsAbs(targetRoot) {
		targetRoot = filepath.Join(bestRepl.BaseDir, filepath.FromSlash(targetRoot))
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(importPath, bestRepl.OldPath), "/")
	cand := targetRoot
	if rel != "" {
		cand = filepath.Join(targetRoot, filepath.FromSlash(rel))
	}
	if isExistingDir(cand) {
		return filepath.Clean(cand), true, nil, false
	}
	return "", true, nil, false
}

func bestReplaceForImport(replaces []goModReplace, importPath, reqVer string) *goModReplace {
	var best *goModReplace
	bestLen := -1
	bestExactVer := false
	for i := range replaces {
		r := &replaces[i]
		if r.OldPath == "" {
			continue
		}
		if importPath != r.OldPath && !strings.HasPrefix(importPath, r.OldPath+"/") {
			continue
		}
		if r.OldVer != "" && reqVer != "" && r.OldVer != reqVer {
			continue
		}
		exactVer := r.OldVer != "" && r.OldVer == reqVer
		if len(r.OldPath) > bestLen || (len(r.OldPath) == bestLen && exactVer && !bestExactVer) {
			best = r
			bestLen = len(r.OldPath)
			bestExactVer = exactVer
		}
	}
	return best
}

func isExistingDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func effectiveGOROOT() string {
	if gr := strings.TrimSpace(os.Getenv("GOROOT")); gr != "" {
		return filepath.Clean(gr)
	}
	if gr := runtime.GOROOT(); gr != "" {
		return filepath.Clean(gr)
	}
	return ""
}

func effectiveGoModCache() string {
	if mc := strings.TrimSpace(os.Getenv("GOMODCACHE")); mc != "" {
		return filepath.Clean(mc)
	}
	if gp := strings.TrimSpace(os.Getenv("GOPATH")); gp != "" {
		parts := filepath.SplitList(gp)
		if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
			return filepath.Clean(filepath.Join(parts[0], "pkg", "mod"))
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Clean(filepath.Join(home, "go", "pkg", "mod"))
	}
	return ""
}

func modCachePackageDir(modCache, modPath, version, rel string) string {
	if modCache == "" || modPath == "" || version == "" {
		return ""
	}
	escMod := escapeGoModulePath(modPath)
	escVer := escapeGoModulePath(version)
	base := filepath.Join(modCache, filepath.FromSlash(escMod)+"@"+escVer)
	cand := base
	if rel != "" {
		cand = filepath.Join(base, filepath.FromSlash(rel))
	}
	if isExistingDir(cand) {
		return filepath.Clean(cand)
	}
	return ""
}

// escapeGoModulePath implements Go's module cache case-escaping rule
// (every uppercase ASCII letter 'A'..'Z' is encoded as '!' + lowercase).
func escapeGoModulePath(p string) string {
	var b strings.Builder
	b.Grow(len(p))
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func longestRequireMatch(reqs []goModRequire, importPath string) (modPath, ver string) {
	bestLen := -1
	for _, req := range reqs {
		if req.Path == "" || req.Version == "" {
			continue
		}
		if importPath == req.Path || strings.HasPrefix(importPath, req.Path+"/") {
			if len(req.Path) > bestLen {
				bestLen = len(req.Path)
				modPath = req.Path
				ver = req.Version
			}
		}
	}
	return modPath, ver
}

func matchReplaceDirective(replaces []goModReplace, baseDir, importPath, reqVer string) (localDir string, matched bool, modRepl *goModReplace) {
	var best *goModReplace
	bestLen := -1
	bestExactVer := false

	for i := range replaces {
		r := &replaces[i]
		if r.OldPath == "" {
			continue
		}
		if importPath != r.OldPath && !strings.HasPrefix(importPath, r.OldPath+"/") {
			continue
		}
		if r.OldVer != "" && reqVer != "" && r.OldVer != reqVer {
			continue
		}
		exactVer := r.OldVer != "" && r.OldVer == reqVer
		if len(r.OldPath) > bestLen || (len(r.OldPath) == bestLen && exactVer && !bestExactVer) {
			best = r
			bestLen = len(r.OldPath)
			bestExactVer = exactVer
		}
	}
	if best == nil {
		return "", false, nil
	}
	// Module@version replacement -> handled via GOMODCACHE in Tier 6.
	if best.NewVer != "" {
		cp := *best
		return "", true, &cp
	}
	// Local directory replacement.
	targetRoot := best.NewPath
	if !filepath.IsAbs(targetRoot) {
		targetRoot = filepath.Join(baseDir, filepath.FromSlash(targetRoot))
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(importPath, best.OldPath), "/")
	cand := targetRoot
	if rel != "" {
		cand = filepath.Join(targetRoot, filepath.FromSlash(rel))
	}
	if isExistingDir(cand) {
		return filepath.Clean(cand), true, nil
	}
	return "", true, nil
}

func (e *Engine) isVendorDisabledByFlags(roots ...string) bool {
	// 1. Check GOFLAGS and LSP Go buildFlags for explicit -mod=readonly or -mod=mod.
	flags := e.collectGoBuildFlags()
	for i := 0; i < len(flags); i++ {
		f := strings.TrimSpace(flags[i])
		if f == "-mod=readonly" || f == "--mod=readonly" || f == "-mod=mod" || f == "--mod=mod" {
			return true
		}
		if (f == "-mod" || f == "--mod") && i+1 < len(flags) {
			next := strings.TrimSpace(flags[i+1])
			if next == "readonly" || next == "mod" {
				return true
			}
		}
	}
	// 2. Check Engine's cached vendorNeedsReadonly & LSP status.
	if e != nil {
		if _, st := e.LSPStatusForLanguage("go"); strings.Contains(st, "-mod=readonly") {
			return true
		}
		if strings.Contains(e.LSPStatus(), "-mod=readonly") {
			return true
		}
		e.vendorMu.Lock()
		needsRO := e.vendorChecked && e.vendorNeedsReadonly
		e.vendorMu.Unlock()
		if needsRO {
			for _, r := range roots {
				if r != "" && sameDirPath(r, e.rootDir) {
					return true
				}
			}
		}
	}
	return false
}

func (e *Engine) isVendorValidForMod(modRoot string, modInfo *goModFileInfo, importPath string) bool {
	if modRoot == "" || modInfo == nil {
		return false
	}
	if e.isVendorDisabledByFlags(modRoot) {
		return false
	}
	return vendorModulesTxtConsistentForMod(modRoot, modInfo, importPath)
}

func (e *Engine) isVendorValidForWork(workInfo *goWorkInfo, importPath string) bool {
	if workInfo == nil || workInfo.workDir == "" {
		return false
	}
	roots := []string{workInfo.workDir}
	for _, u := range workInfo.uses {
		roots = append(roots, u.dir)
	}
	if e.isVendorDisabledByFlags(roots...) {
		return false
	}
	return vendorModulesTxtConsistentForWork(workInfo, importPath)
}

type vendorModEntry struct {
	version  string
	replNew  string
	replVer  string
	explicit bool
}

type parsedVendorTxt struct {
	isWorkspace bool
	mods        map[string]vendorModEntry
	pkgs        map[string]bool
}

func parseVendorModulesTxt(vendorRoot string) (*parsedVendorTxt, bool) {
	modTxtPath := filepath.Join(vendorRoot, "vendor", "modules.txt")
	data, err := os.ReadFile(modTxtPath)
	if err != nil {
		return nil, false
	}

	out := &parsedVendorTxt{
		mods: make(map[string]vendorModEntry),
		pkgs: make(map[string]bool),
	}
	curMod := ""

	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "##") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "##"))
			for _, part := range strings.Split(rest, ";") {
				ann := strings.TrimSpace(part)
				if ann == "workspace" && curMod == "" {
					out.isWorkspace = true
				} else if ann == "explicit" && curMod != "" {
					ent := out.mods[curMod]
					ent.explicit = true
					out.mods[curMod] = ent
				}
			}
			continue
		}
		if strings.HasPrefix(line, "# ") {
			fields := strings.Fields(strings.TrimPrefix(line, "# "))
			if len(fields) == 0 {
				curMod = ""
				continue
			}
			modPath := fields[0]
			arrowIdx := slices.Index(fields, "=>")
			// Trailing wildcard replace summary (`# old => new [ver]`) has arrowIdx == 1 (no version).
			// Do NOT overwrite the module section entry (which carries version & ## explicit).
			if arrowIdx == 1 {
				curMod = ""
				continue
			}
			ent := vendorModEntry{}
			if arrowIdx >= 2 {
				ent.version = fields[1]
				if arrowIdx+1 < len(fields) {
					ent.replNew = fields[arrowIdx+1]
				}
				if arrowIdx+2 < len(fields) {
					ent.replVer = fields[arrowIdx+2]
				}
			} else if len(fields) >= 2 {
				ent.version = fields[1]
			}
			out.mods[modPath] = ent
			curMod = modPath
			continue
		}
		if !strings.HasPrefix(line, "#") {
			out.pkgs[line] = true
		}
	}
	return out, true
}

func sameReplaceTarget(baseA, newA, verA, baseB, newB, verB string) bool {
	if verA != verB {
		return false
	}
	if verA != "" {
		return newA == newB
	}
	if newA == "" || newB == "" {
		return newA == newB
	}
	pA := newA
	if !filepath.IsAbs(pA) {
		pA = filepath.Join(baseA, filepath.FromSlash(pA))
	}
	pB := newB
	if !filepath.IsAbs(pB) {
		pB = filepath.Join(baseB, filepath.FromSlash(pB))
	}
	return sameCleanDir(pA, pB)
}

func vendorModulesTxtConsistentForMod(modRoot string, modInfo *goModFileInfo, importPath string) bool {
	vt, ok := parseVendorModulesTxt(modRoot)
	if !ok || vt.isWorkspace {
		return false
	}
	if !vt.pkgs[importPath] {
		return false
	}

	// Build replace map from go.mod for consistency verification.
	replByOld := make(map[string]goModReplace, len(modInfo.replaces))
	for _, r := range modInfo.replaces {
		cp := r
		if cp.BaseDir == "" {
			cp.BaseDir = modRoot
		}
		replByOld[r.OldPath] = cp
	}

	// Every direct require in go.mod must be present in vendor/modules.txt AND
	// marked with `## explicit`, and every matching module must agree on version
	// and replacement.
	for _, req := range modInfo.requires {
		vEnt, inVendor := vt.mods[req.Path]
		if !inVendor {
			if !req.Indirect {
				return false
			}
			continue
		}
		if !req.Indirect && !vEnt.explicit {
			return false
		}
		if repl, hasRepl := replByOld[req.Path]; hasRepl {
			if !sameReplaceTarget(modRoot, vEnt.replNew, vEnt.replVer, repl.BaseDir, repl.NewPath, repl.NewVer) {
				return false
			}
		} else {
			if vEnt.replNew != "" {
				return false
			}
			if vEnt.version != req.Version {
				return false
			}
		}
	}

	// Check no go.mod replace conflicts with vendor/modules.txt.
	for _, repl := range modInfo.replaces {
		if vEnt, inVendor := vt.mods[repl.OldPath]; inVendor {
			base := repl.BaseDir
			if base == "" {
				base = modRoot
			}
			if !sameReplaceTarget(modRoot, vEnt.replNew, vEnt.replVer, base, repl.NewPath, repl.NewVer) {
				return false
			}
		}
	}

	return true
}

func vendorModulesTxtConsistentForWork(workInfo *goWorkInfo, importPath string) bool {
	if workInfo == nil {
		return false
	}
	vt, ok := parseVendorModulesTxt(workInfo.workDir)
	if !ok || !vt.isWorkspace {
		return false
	}
	if !vt.pkgs[importPath] {
		return false
	}

	useModPaths := make(map[string]bool, len(workInfo.uses))
	for _, u := range workInfo.uses {
		if u.modPath != "" {
			useModPaths[u.modPath] = true
		}
	}

	// Build effective workspace replace map: go.work replaces override use modules' replaces.
	replByOld := make(map[string]goModReplace)
	workOverrides := make(map[string]bool, len(workInfo.replaces))
	for _, r := range workInfo.replaces {
		cp := r
		if cp.BaseDir == "" {
			cp.BaseDir = workInfo.workDir
		}
		replByOld[r.OldPath] = cp
		workOverrides[r.OldPath] = true
	}
	for _, u := range workInfo.uses {
		if u.modInfo == nil {
			continue
		}
		for _, r := range u.modInfo.replaces {
			if workOverrides[r.OldPath] {
				continue
			}
			cp := r
			if cp.BaseDir == "" {
				cp.BaseDir = u.modInfo.modRoot
			}
			if existing, exists := replByOld[r.OldPath]; exists {
				if !sameReplaceTarget(existing.BaseDir, existing.NewPath, existing.NewVer, cp.BaseDir, cp.NewPath, cp.NewVer) {
					return false
				}
			} else {
				replByOld[r.OldPath] = cp
			}
		}
	}

	// Verify every direct require across all use modules (excluding workspace use modules themselves)
	// is present and marked `## explicit` in vendor/modules.txt, with matching replacement.
	for _, u := range workInfo.uses {
		if u.modInfo == nil {
			continue
		}
		for _, req := range u.modInfo.requires {
			if useModPaths[req.Path] {
				continue
			}
			vEnt, inVendor := vt.mods[req.Path]
			if !inVendor {
				if !req.Indirect {
					return false
				}
				continue
			}
			if !req.Indirect && !vEnt.explicit {
				return false
			}
			if repl, hasRepl := replByOld[req.Path]; hasRepl {
				if !sameReplaceTarget(workInfo.workDir, vEnt.replNew, vEnt.replVer, repl.BaseDir, repl.NewPath, repl.NewVer) {
					return false
				}
			} else {
				if vEnt.replNew != "" {
					return false
				}
				if vEnt.version != req.Version {
					return false
				}
			}
		}
	}

	for oldPath, repl := range replByOld {
		if vEnt, inVendor := vt.mods[oldPath]; inVendor {
			if !sameReplaceTarget(workInfo.workDir, vEnt.replNew, vEnt.replVer, repl.BaseDir, repl.NewPath, repl.NewVer) {
				return false
			}
		}
	}

	return true
}

func findAndParseGoWork(fromDir string) *goWorkInfo {
	goworkEnv := strings.TrimSpace(os.Getenv("GOWORK"))
	if goworkEnv == "off" {
		return nil
	}
	var workFile string
	if goworkEnv != "" && goworkEnv != "auto" {
		if st, err := os.Stat(goworkEnv); err == nil && !st.IsDir() {
			workFile = filepath.Clean(goworkEnv)
		}
	} else {
		cur := filepath.Clean(fromDir)
		for {
			cand := filepath.Join(cur, "go.work")
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				workFile = cand
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	if workFile == "" {
		return nil
	}
	data, err := os.ReadFile(workFile)
	if err != nil {
		return nil
	}
	workDir := filepath.Dir(workFile)
	info := &goWorkInfo{workDir: workDir}

	block := "" // "", "use", "replace"
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := stripGoModComment(rawLine)
		if line == "" {
			continue
		}
		if block != "" {
			if line == ")" {
				block = ""
				continue
			}
			if strings.HasSuffix(line, ")") {
				line = strings.TrimSpace(strings.TrimSuffix(line, ")"))
				if line != "" {
					parseGoWorkDirectiveLine(info, block, line)
				}
				block = ""
				continue
			}
			parseGoWorkDirectiveLine(info, block, line)
			continue
		}
		switch {
		case line == "use (" || strings.HasPrefix(line, "use (") || strings.HasPrefix(line, "use("):
			rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "use"), "("))
			rest = strings.TrimSpace(strings.TrimPrefix(rest, "("))
			if strings.HasSuffix(rest, ")") {
				rest = strings.TrimSpace(strings.TrimSuffix(rest, ")"))
				if rest != "" {
					parseGoWorkDirectiveLine(info, "use", rest)
				}
			} else {
				if rest != "" {
					parseGoWorkDirectiveLine(info, "use", rest)
				}
				block = "use"
			}
		case strings.HasPrefix(line, "use ") || strings.HasPrefix(line, "use\t"):
			parseGoWorkDirectiveLine(info, "use", strings.TrimSpace(line[3:]))
		case line == "replace (" || strings.HasPrefix(line, "replace (") || strings.HasPrefix(line, "replace("):
			rest := strings.TrimSpace(strings.TrimPrefix(line, "replace"))
			rest = strings.TrimSpace(strings.TrimPrefix(rest, "("))
			if strings.HasSuffix(rest, ")") {
				rest = strings.TrimSpace(strings.TrimSuffix(rest, ")"))
				if rest != "" {
					parseGoWorkDirectiveLine(info, "replace", rest)
				}
			} else {
				if rest != "" {
					parseGoWorkDirectiveLine(info, "replace", rest)
				}
				block = "replace"
			}
		case strings.HasPrefix(line, "replace ") || strings.HasPrefix(line, "replace\t"):
			parseGoWorkDirectiveLine(info, "replace", strings.TrimSpace(line[7:]))
		}
	}
	return info
}

func parseGoWorkDirectiveLine(info *goWorkInfo, kind, line string) {
	switch kind {
	case "use":
		toks := splitGoModTokens(line)
		if len(toks) == 0 {
			return
		}
		p := toks[0]
		if !filepath.IsAbs(p) {
			p = filepath.Join(info.workDir, filepath.FromSlash(p))
		}
		p = filepath.Clean(p)
		modPath := ""
		var useMod *goModFileInfo
		if data, err := os.ReadFile(filepath.Join(p, "go.mod")); err == nil {
			useMod = parseGoModFileInfo(p, data)
			modPath = useMod.modulePath
		}
		info.uses = append(info.uses, goWorkUse{dir: p, modPath: modPath, modInfo: useMod})
	case "replace":
		if r, ok := parseReplaceLine(line); ok {
			r.BaseDir = info.workDir
			info.replaces = append(info.replaces, r)
		}
	}
}

func findAndParseNearestGoMod(fromDir string) *goModFileInfo {
	if strings.TrimSpace(fromDir) == "" {
		return nil
	}
	cur := filepath.Clean(fromDir)
	for {
		modFile := filepath.Join(cur, "go.mod")
		if data, err := os.ReadFile(modFile); err == nil {
			return parseGoModFileInfo(cur, data)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

func parseGoModFileInfo(modRoot string, data []byte) *goModFileInfo {
	info := &goModFileInfo{
		modRoot:    filepath.Clean(modRoot),
		modulePath: parseGoModModulePath(data),
	}
	block := "" // "", "require", "replace"
	for _, rawLine := range strings.Split(string(data), "\n") {
		indirect := strings.Contains(rawLine, "// indirect")
		line := stripGoModComment(rawLine)
		if line == "" {
			continue
		}
		if block != "" {
			if line == ")" {
				block = ""
				continue
			}
			if strings.HasSuffix(line, ")") {
				line = strings.TrimSpace(strings.TrimSuffix(line, ")"))
				if line != "" {
					parseGoModDirectiveLine(info, block, line, indirect)
				}
				block = ""
				continue
			}
			parseGoModDirectiveLine(info, block, line, indirect)
			continue
		}
		switch {
		case line == "require (" || strings.HasPrefix(line, "require (") || strings.HasPrefix(line, "require("):
			rest := strings.TrimSpace(strings.TrimPrefix(line, "require"))
			rest = strings.TrimSpace(strings.TrimPrefix(rest, "("))
			if strings.HasSuffix(rest, ")") {
				rest = strings.TrimSpace(strings.TrimSuffix(rest, ")"))
				if rest != "" {
					parseGoModDirectiveLine(info, "require", rest, indirect)
				}
			} else {
				if rest != "" {
					parseGoModDirectiveLine(info, "require", rest, indirect)
				}
				block = "require"
			}
		case strings.HasPrefix(line, "require ") || strings.HasPrefix(line, "require\t"):
			parseGoModDirectiveLine(info, "require", strings.TrimSpace(line[7:]), indirect)
		case line == "replace (" || strings.HasPrefix(line, "replace (") || strings.HasPrefix(line, "replace("):
			rest := strings.TrimSpace(strings.TrimPrefix(line, "replace"))
			rest = strings.TrimSpace(strings.TrimPrefix(rest, "("))
			if strings.HasSuffix(rest, ")") {
				rest = strings.TrimSpace(strings.TrimSuffix(rest, ")"))
				if rest != "" {
					parseGoModDirectiveLine(info, "replace", rest, false)
				}
			} else {
				if rest != "" {
					parseGoModDirectiveLine(info, "replace", rest, false)
				}
				block = "replace"
			}
		case strings.HasPrefix(line, "replace ") || strings.HasPrefix(line, "replace\t"):
			parseGoModDirectiveLine(info, "replace", strings.TrimSpace(line[7:]), false)
		}
	}
	return info
}

func parseGoModDirectiveLine(info *goModFileInfo, kind, line string, indirect bool) {
	switch kind {
	case "require":
		toks := splitGoModTokens(line)
		if len(toks) >= 2 {
			info.requires = append(info.requires, goModRequire{
				Path:     toks[0],
				Version:  toks[1],
				Indirect: indirect,
			})
		}
	case "replace":
		if r, ok := parseReplaceLine(line); ok {
			r.BaseDir = info.modRoot
			info.replaces = append(info.replaces, r)
		}
	}
}

func parseReplaceLine(line string) (goModReplace, bool) {
	toks := splitGoModTokens(line)
	arrow := slices.Index(toks, "=>")
	if arrow < 1 || arrow+1 >= len(toks) {
		return goModReplace{}, false
	}
	r := goModReplace{
		OldPath: toks[0],
		NewPath: toks[arrow+1],
	}
	if arrow >= 2 {
		r.OldVer = toks[1]
	}
	if arrow+2 < len(toks) {
		r.NewVer = toks[arrow+2]
	}
	return r, true
}

func stripGoModComment(raw string) string {
	inQuote := byte(0)
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inQuote != 0 {
			if c == '\\' && inQuote == '"' && i+1 < len(raw) {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '`' {
			inQuote = c
			continue
		}
		if c == '/' && i+1 < len(raw) && raw[i+1] == '/' {
			return strings.TrimSpace(raw[:i])
		}
	}
	return strings.TrimSpace(raw)
}

func splitGoModTokens(line string) []string {
	var out []string
	i := 0
	for i < len(line) {
		for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r') {
			i++
		}
		if i >= len(line) {
			break
		}
		if line[i] == '"' || line[i] == '`' {
			q := line[i]
			start := i
			i++
			for i < len(line) {
				if q == '"' && line[i] == '\\' && i+1 < len(line) {
					i += 2
					continue
				}
				if line[i] == q {
					i++
					break
				}
				i++
			}
			tok := line[start:i]
			if unq, err := strconv.Unquote(tok); err == nil {
				tok = unq
			}
			out = append(out, tok)
			continue
		}
		start := i
		for i < len(line) && line[i] != ' ' && line[i] != '\t' && line[i] != '\r' {
			i++
		}
		out = append(out, line[start:i])
	}
	return out
}

// ---------------------------------------------------------------------------
// AST Expression / Return Type & Misc Helpers
// ---------------------------------------------------------------------------

func extractFuncReturnTypes(ft *ast.FuncType) []string {
	if ft == nil || ft.Results == nil || len(ft.Results.List) == 0 {
		return nil
	}
	var out []string
	for _, fld := range ft.Results.List {
		tStr := exprTypeString(fld.Type)
		count := len(fld.Names)
		if count == 0 {
			count = 1
		}
		for i := 0; i < count; i++ {
			out = append(out, tStr)
		}
	}
	return out
}

func exprTypeString(expr ast.Expr) string {
	if expr == nil {
		return ""
	}
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		if inner := exprTypeString(t.X); inner != "" {
			return "*" + inner
		}
	case *ast.SelectorExpr:
		if xId, ok := t.X.(*ast.Ident); ok && t.Sel != nil {
			return xId.Name + "." + t.Sel.Name
		}
	case *ast.ParenExpr:
		return exprTypeString(t.X)
	case *ast.IndexExpr:
		return exprTypeString(t.X)
	case *ast.IndexListExpr:
		return exprTypeString(t.X)
	case *ast.ArrayType:
		if inner := exprTypeString(t.Elt); inner != "" {
			return "[]" + inner
		}
		return "[]"
	case *ast.MapType:
		return "map"
	case *ast.ChanType:
		return "chan"
	case *ast.FuncType:
		return "func"
	case *ast.StructType:
		return "struct"
	case *ast.InterfaceType:
		return "interface"
	}
	return ""
}

func simpleExprTypeString(expr ast.Expr) string {
	if expr == nil {
		return ""
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return simpleExprTypeString(e.X)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			if inner := simpleExprTypeString(e.X); inner != "" {
				return "*" + inner
			}
		}
	case *ast.CompositeLit:
		return exprTypeString(e.Type)
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && (id.Name == "new" || id.Name == "make") && len(e.Args) >= 1 {
			if inner := exprTypeString(e.Args[0]); inner != "" {
				if id.Name == "new" {
					return "*" + inner
				}
				return inner
			}
		}
	}
	return ""
}

func declChoiceKind(d *goASTDecl, relPath string) string {
	if d != nil && d.IsInterface {
		return "interface"
	}
	if isTestOrMockPath(relPath) {
		return "test"
	}
	if d != nil && d.Kind == "method" {
		return "impl"
	}
	return "def"
}

func locKey(loc LocationInfo) string {
	return filepath.Clean(loc.Path) + ":" + strconv.Itoa(loc.Line) + ":" + strconv.Itoa(loc.Col)
}

func isGoKeyword(s string) bool {
	switch s {
	case "break", "case", "chan", "const", "continue",
		"default", "defer", "else", "fallthrough", "for",
		"func", "go", "goto", "if", "import",
		"interface", "map", "package", "range", "return",
		"select", "struct", "switch", "type", "var":
		return true
	}
	return false
}

func isGoBuiltinOrPredeclared(s string) bool {
	switch s {
	case "any", "bool", "byte", "comparable",
		"complex64", "complex128", "error", "float32", "float64",
		"int", "int8", "int16", "int32", "int64",
		"rune", "string", "uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
		"true", "false", "iota", "nil",
		"append", "cap", "clear", "close", "complex", "copy", "delete",
		"imag", "len", "make", "max", "min", "new", "panic", "print", "println", "real", "recover":
		return true
	}
	return false
}
