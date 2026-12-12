package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui/editor"
)

const (
	maxGoASTHighlightBytes = 512 * 1024
	goASTSyncParseMaxBytes = 16 * 1024
	goASTMinSyncBudget     = time.Millisecond
	goMaxTokenizeLineLen   = 10000
)

var (
	enhancedGoLangOnce sync.Once
	enhancedGoLang     *editor.Language
)

// EditorLanguageForText resolves the editor.Language for filename/text, upgrading
// Go files with Gode's pure-Go AST highlighter so user-defined types, qualified
// types, constants, struct fields, and generic type parameters highlight accurately
// like GoLand without waiting on gopls.
func EditorLanguageForText(filename, text string) *editor.Language {
	lang := editor.LanguageForText(filename, text)
	if lang == nil {
		lang = editor.LanguageFor(filepath.Base(filename))
	}
	if lang != nil && lang.Name == "Go" {
		return enhancedGoLanguage(lang)
	}
	return lang
}

func enhancedGoLanguage(base *editor.Language) *editor.Language {
	enhancedGoLangOnce.Do(func() {
		cloned := *base
		baseTok := base.Tokenizer
		cloned.Highlighter = func(text editor.Snapshot, invalidate func()) editor.Highlighter {
			return newGoASTHighlighter(text, baseTok, invalidate)
		}
		enhancedGoLang = &cloned
	})
	return enhancedGoLang
}

func baseGoTokenizer() editor.Tokenizer {
	if lang := editor.LanguageFor("main.go"); lang != nil {
		return lang.Tokenizer
	}
	return nil
}

// HighlightGoSource tokenizes a full Go source string line-by-line using MyGo's
// stateful Go lexer (preserving multi-line /* ... */ comments and raw strings)
// and overlays Gode's pure-Go AST semantic tokens on every line.
//
// The returned slice has one []editor.Token entry per '\n'-delimited line of src
// (matching strings.Split(src, "\n")). It is stateless and safe for concurrent
// use by Diff, Merge, Hierarchy/Breakpoint previews, and Minimap renderers.
func HighlightGoSource(src string) [][]editor.Token {
	lines := strings.Split(src, "\n")
	out := make([][]editor.Token, len(lines))
	tok := baseGoTokenizer()

	var overlays map[int][]goTokOverlay
	if len(src) <= maxGoASTHighlightBytes {
		overlays = collectGoASTOverlays(src)
	}

	var state uint64
	baseBuf := make([]editor.Token, 0, 32)
	for i, line := range lines {
		if tok == nil {
			if len(line) > 0 {
				out[i] = []editor.Token{{End: len(line), Kind: editor.TokenText}}
			}
			continue
		}
		if len(line) > goMaxTokenizeLineLen {
			out[i] = []editor.Token{{End: len(line), Kind: editor.TokenText}}
			continue
		}
		baseBuf, state = tok.Tokenize(line, state, baseBuf[:0])
		if len(line) == 0 {
			continue
		}
		ovs := overlays[i]
		if len(ovs) == 0 {
			copied := make([]editor.Token, len(baseBuf))
			copy(copied, baseBuf)
			out[i] = copied
			continue
		}
		out[i] = mergeGoTokenOverlays(make([]editor.Token, 0, len(baseBuf)+len(ovs)), baseBuf, ovs, line)
	}
	return out
}

type goTokOverlay struct {
	start int // 0-based byte offset within line
	end   int // exclusive 0-based byte offset within line
	kind  editor.TokenKind
}

type goASTHighlighter struct {
	baseMu     sync.Mutex
	text       editor.Snapshot
	base       editor.Highlighter
	invalidate func()

	mu          sync.Mutex
	gen         uint64
	overlayGen  uint64
	overlays    map[int][]goTokOverlay
	inFlightGen uint64
	pendingGen  uint64
	pendingTxt  editor.Snapshot
	workerBusy  bool
}

func newGoASTHighlighter(text editor.Snapshot, baseTok editor.Tokenizer, invalidate func()) *goASTHighlighter {
	var base editor.Highlighter
	if baseTok != nil {
		base = editor.NewTokenHighlighter(baseTok, text)
	}
	return &goASTHighlighter{
		text:       text,
		base:       base,
		invalidate: invalidate,
		gen:        1,
	}
}

func (h *goASTHighlighter) Edit(old, next editor.Snapshot, changes []editor.Change) {
	h.baseMu.Lock()
	if h.base != nil {
		h.base.Edit(old, next, changes)
	}
	h.text = next

	h.mu.Lock()
	h.gen++
	h.overlays = shiftGoASTOverlays(h.overlays, old, next, changes)
	h.mu.Unlock()
	h.baseMu.Unlock()
}

func (h *goASTHighlighter) Highlight(last int, budget time.Duration) bool {
	start := time.Now()

	h.baseMu.Lock()
	baseReady := true
	if h.base != nil {
		baseReady = h.base.Highlight(last, budget)
	}
	snap := h.text
	remaining := budget - time.Since(start)

	h.mu.Lock()
	curGen := h.gen
	if h.overlayGen == curGen {
		h.mu.Unlock()
		h.baseMu.Unlock()
		return baseReady
	}
	if snap.Len() > maxGoASTHighlightBytes {
		h.overlays = nil
		h.overlayGen = curGen
		h.pendingGen = 0
		h.pendingTxt = editor.Snapshot{}
		h.mu.Unlock()
		h.baseMu.Unlock()
		return baseReady
	}
	canSync := snap.Len() <= goASTSyncParseMaxBytes && remaining >= goASTMinSyncBudget
	if !canSync {
		if !h.workerBusy || h.inFlightGen != curGen {
			h.pendingGen = curGen
			h.pendingTxt = snap
		}
		if !h.workerBusy {
			h.workerBusy = true
			go h.runAsyncWorker()
		}
		h.mu.Unlock()
		h.baseMu.Unlock()
		return false
	}
	h.mu.Unlock()
	h.baseMu.Unlock()

	parsed := collectGoASTOverlays(snap.String())

	h.mu.Lock()
	ready := false
	if h.gen == curGen {
		h.overlays = parsed
		h.overlayGen = curGen
		ready = true
	} else {
		ready = h.overlayGen == h.gen
	}
	h.mu.Unlock()
	return baseReady && ready
}

func (h *goASTHighlighter) runAsyncWorker() {
	for {
		h.mu.Lock()
		gen := h.pendingGen
		snap := h.pendingTxt
		if gen == 0 || gen == h.overlayGen || gen != h.gen {
			h.inFlightGen = 0
			h.pendingGen = 0
			h.pendingTxt = editor.Snapshot{}
			h.workerBusy = false
			h.mu.Unlock()
			return
		}
		h.inFlightGen = gen
		h.pendingGen = 0
		h.pendingTxt = editor.Snapshot{}
		h.mu.Unlock()

		var parsed map[int][]goTokOverlay
		if snap.Len() <= maxGoASTHighlightBytes {
			parsed = collectGoASTOverlays(snap.String())
		}

		var shouldInvalidate bool
		h.mu.Lock()
		if h.gen == gen {
			h.overlays = parsed
			h.overlayGen = gen
			shouldInvalidate = true
		}
		h.inFlightGen = 0
		more := h.pendingGen != 0 && h.pendingGen == h.gen && h.pendingGen != h.overlayGen
		if !more {
			h.pendingGen = 0
			h.pendingTxt = editor.Snapshot{}
			h.workerBusy = false
		}
		h.mu.Unlock()

		if shouldInvalidate && h.invalidate != nil {
			h.invalidate()
		}
		if !more {
			return
		}
	}
}

func (h *goASTHighlighter) Tokens(i int, text string, dst []editor.Token) ([]editor.Token, bool) {
	h.baseMu.Lock()
	if h.base == nil {
		h.baseMu.Unlock()
		if len(text) > 0 {
			dst = append(dst, editor.Token{End: len(text), Kind: editor.TokenText})
		}
		return dst, true
	}
	baseToks, baseFinal := h.base.Tokens(i, text, nil)
	h.baseMu.Unlock()

	h.mu.Lock()
	ovs := h.overlays[i]
	astReady := h.overlayGen == h.gen
	h.mu.Unlock()

	final := baseFinal && astReady
	if len(ovs) == 0 || len(text) == 0 {
		return append(dst, baseToks...), final
	}
	return mergeGoTokenOverlays(dst, baseToks, ovs, text), final
}

type goLineChangeSpan struct {
	oldStart int
	oldEnd   int
	delta    int
}

// shiftGoASTOverlays immediately drops overlays on any line touched by changes
// and shifts untouched lines by the cumulative line-count delta so Tokens()
// called before Highlight() never applies stale pre-edit offsets to modified lines.
func shiftGoASTOverlays(prev map[int][]goTokOverlay, old, next editor.Snapshot, changes []editor.Change) map[int][]goTokOverlay {
	if len(prev) == 0 || len(changes) == 0 || old.LineCount() == 0 || next.LineCount() == 0 {
		return nil
	}
	oldLen := old.Len()
	nextLen := next.Len()
	spans := make([]goLineChangeSpan, len(changes))
	for i, c := range changes {
		os := old.LineOf(clampInt(c.OldStart, 0, oldLen))
		oe := old.LineOf(clampInt(c.OldEnd, 0, oldLen))
		ns := next.LineOf(clampInt(c.NewStart, 0, nextLen))
		ne := next.LineOf(clampInt(c.NewEnd, 0, nextLen))
		spans[i] = goLineChangeSpan{
			oldStart: os,
			oldEnd:   oe,
			delta:    (ne - ns) - (oe - os),
		}
	}

	nextLines := next.LineCount()
	shifted := make(map[int][]goTokOverlay, len(prev))
	for oldLine, ovs := range prev {
		if len(ovs) == 0 {
			continue
		}
		delta := 0
		dropped := false
		for _, sp := range spans {
			if oldLine < sp.oldStart {
				break
			}
			if oldLine <= sp.oldEnd {
				dropped = true
				break
			}
			delta += sp.delta
		}
		if dropped {
			continue
		}
		newLine := oldLine + delta
		if newLine < 0 || newLine >= nextLines {
			continue
		}
		shifted[newLine] = ovs
	}
	if len(shifted) == 0 {
		return nil
	}
	return shifted
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func isValidUTF8Range(text string, start, end int) bool {
	if start < 0 || end <= start || end > len(text) {
		return false
	}
	if !utf8.RuneStart(text[start]) {
		return false
	}
	if end < len(text) && !utf8.RuneStart(text[end]) {
		return false
	}
	return true
}

func mergeGoTokenOverlays(dst, baseToks []editor.Token, ovs []goTokOverlay, text string) []editor.Token {
	lineLen := len(text)
	if lineLen == 0 {
		return dst
	}

	emit := func(end int, kind editor.TokenKind) {
		if end <= 0 {
			return
		}
		if end > lineLen {
			end = lineLen
		}
		if n := len(dst); n > 0 {
			if dst[n-1].End >= end {
				return
			}
			if dst[n-1].Kind == kind {
				dst[n-1].End = end
				return
			}
		}
		dst = append(dst, editor.Token{End: end, Kind: kind})
	}

	ovIdx := 0
	pos := 0
	for _, bt := range baseToks {
		tStart := pos
		tEnd := bt.End
		if tEnd > lineLen {
			tEnd = lineLen
		}
		if tEnd <= tStart {
			continue
		}
		pos = tEnd
		// Preserve comments, strings, escapes, numbers, keywords, operators verbatim.
		allowOverlay := bt.Kind == editor.TokenText || bt.Kind == editor.TokenVariable || bt.Kind == editor.TokenProperty || bt.Kind == editor.TokenFunction
		if !allowOverlay {
			emit(tEnd, bt.Kind)
			continue
		}
		for ovIdx < len(ovs) && ovs[ovIdx].end <= tStart {
			ovIdx++
		}
		cur := tStart
		j := ovIdx
		for j < len(ovs) && ovs[j].start < tEnd {
			ov := ovs[j]
			if !isValidUTF8Range(text, ov.start, ov.end) {
				j++
				continue
			}
			// On TokenFunction (e.g. lexer saw `TypeName(...)` or builtin `len` as
			// a struct field), only allow TokenType or TokenProperty overrides.
			if bt.Kind == editor.TokenFunction && ov.kind != editor.TokenType && ov.kind != editor.TokenProperty {
				j++
				continue
			}
			s := max(cur, ov.start)
			e := min(tEnd, ov.end)
			if !isValidUTF8Range(text, s, e) {
				j++
				continue
			}
			if s > cur {
				emit(s, bt.Kind)
			}
			if e > s {
				emit(e, ov.kind)
				cur = e
			}
			j++
		}
		if cur < tEnd {
			emit(tEnd, bt.Kind)
		}
		if pos >= lineLen {
			break
		}
	}
	if pos < lineLen {
		emit(lineLen, editor.TokenText)
	}
	return dst
}

type goSymKind uint8

const (
	goSymNone goSymKind = iota
	goSymVar
	goSymConst
	goSymType
	goSymFunc
	goSymPkg
)

type goLexScope struct {
	parent   *goLexScope
	symbols  map[string]goSymKind
	typeDefs map[string]ast.Expr
}

func pushGoScope(parent *goLexScope) *goLexScope {
	return &goLexScope{parent: parent}
}

func (s *goLexScope) declare(name string, kind goSymKind) {
	if name == "" || name == "_" {
		return
	}
	if s.symbols == nil {
		s.symbols = make(map[string]goSymKind, 4)
	}
	s.symbols[name] = kind
}

func (s *goLexScope) declareTypeDef(name string, typ ast.Expr) {
	if name == "" || name == "_" || typ == nil {
		return
	}
	if s.typeDefs == nil {
		s.typeDefs = make(map[string]ast.Expr, 2)
	}
	s.typeDefs[name] = typ
}

func (s *goLexScope) lookup(name string) goSymKind {
	for cur := s; cur != nil; cur = cur.parent {
		if k, ok := cur.symbols[name]; ok {
			return k
		}
	}
	return goSymNone
}

func (s *goLexScope) lookupTypeDef(name string) (ast.Expr, *goLexScope) {
	for cur := s; cur != nil; cur = cur.parent {
		if k, ok := cur.symbols[name]; ok {
			if k != goSymType {
				return nil, nil
			}
			if def, ok := cur.typeDefs[name]; ok {
				return def, cur
			}
			return nil, nil
		}
	}
	return nil, nil
}

func importLocalName(spec *ast.ImportSpec) string {
	if spec == nil {
		return ""
	}
	if spec.Name != nil {
		if spec.Name.Name == "_" || spec.Name.Name == "." {
			return ""
		}
		return spec.Name.Name
	}
	if spec.Path == nil {
		return ""
	}
	pathVal, err := strconv.Unquote(spec.Path.Value)
	if err != nil || pathVal == "" {
		return ""
	}
	parts := strings.Split(pathVal, "/")
	last := parts[len(parts)-1]
	// Handle major-version path suffixes like "example.com/pkg/v2".
	if len(parts) >= 2 && len(last) >= 2 && last[0] == 'v' && isAllDigits(last[1:]) {
		last = parts[len(parts)-2]
	}
	// Handle gopkg.in/yaml.v3 style suffixes.
	if dot := strings.IndexByte(last, '.'); dot > 0 {
		last = last[:dot]
	}
	return last
}

func isAllDigits(s string) bool {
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

func collectGoASTOverlays(src string) map[int][]goTokOverlay {
	if strings.TrimSpace(src) == "" {
		return nil
	}
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if file == nil {
		return nil
	}
	tf := fset.File(file.Pos())
	if tf == nil {
		return nil
	}

	// Build physical line start byte offsets so every ast.Ident maps cleanly to
	// its 0-based line and UTF-8 byte range within that line.
	lineStarts := []int{0}
	for i := 0; i < len(src); i++ {
		if src[i] == '\n' {
			lineStarts = append(lineStarts, i+1)
		}
	}

	fileScope := pushGoScope(nil)
	for _, imp := range file.Imports {
		if pkgName := importLocalName(imp); pkgName != "" {
			fileScope.declare(pkgName, goSymPkg)
		}
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, spec := range d.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil && ts.Name.Name != "_" {
						fileScope.declare(ts.Name.Name, goSymType)
						fileScope.declareTypeDef(ts.Name.Name, ts.Type)
					}
				}
			case token.CONST:
				for _, spec := range d.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						for _, n := range vs.Names {
							if n != nil && n.Name != "_" {
								fileScope.declare(n.Name, goSymConst)
							}
						}
					}
				}
			case token.VAR:
				for _, spec := range d.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						for _, n := range vs.Names {
							if n != nil && n.Name != "_" {
								fileScope.declare(n.Name, goSymVar)
							}
						}
					}
				}
			}
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name != nil && d.Name.Name != "_" && d.Name.Name != "init" {
				fileScope.declare(d.Name.Name, goSymFunc)
			}
		}
	}

	overlays := make(map[int][]goTokOverlay)
	markedPos := make(map[token.Pos]bool)

	markIdent := func(id *ast.Ident, kind editor.TokenKind) {
		if id == nil || id.Name == "" || id.Name == "_" || !id.Pos().IsValid() {
			return
		}
		off := tf.Offset(id.Pos())
		if off < 0 || off+len(id.Name) > len(src) {
			return
		}
		lineIdx := sort.Search(len(lineStarts), func(i int) bool { return lineStarts[i] > off }) - 1
		if lineIdx < 0 {
			return
		}
		lineEnd := len(src)
		if lineIdx+1 < len(lineStarts) {
			lineEnd = lineStarts[lineIdx+1] - 1
		}
		colStart := off - lineStarts[lineIdx]
		colEnd := colStart + len(id.Name)
		if colStart < 0 || colEnd > lineEnd-lineStarts[lineIdx] {
			return
		}
		markedPos[id.Pos()] = true
		overlays[lineIdx] = append(overlays[lineIdx], goTokOverlay{
			start: colStart,
			end:   colEnd,
			kind:  kind,
		})
	}

	var walk func(n ast.Node, scope *goLexScope, inConst bool, inTypeSwitchBody bool, expectedLitType ast.Expr)
	var markFieldList func(fl *ast.FieldList, scope *goLexScope, isStruct bool, isTypeParams bool)
	var markTypeExpr func(expr ast.Expr, scope *goLexScope)

	declareFieldNames := func(fl *ast.FieldList, scope *goLexScope, kind goSymKind) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			if field == nil {
				continue
			}
			for _, name := range field.Names {
				if name != nil {
					scope.declare(name.Name, kind)
				}
			}
		}
	}

	declareRecvTypeParams := func(fl *ast.FieldList, scope *goLexScope) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			if field == nil || field.Type == nil {
				continue
			}
			rt := field.Type
			for {
				switch u := rt.(type) {
				case *ast.StarExpr:
					rt = u.X
				case *ast.ParenExpr:
					rt = u.X
				default:
					goto unwrapped
				}
			}
		unwrapped:
			switch gt := rt.(type) {
			case *ast.IndexExpr:
				if id, ok := gt.Index.(*ast.Ident); ok {
					scope.declare(id.Name, goSymType)
				}
			case *ast.IndexListExpr:
				for _, idx := range gt.Indices {
					if id, ok := idx.(*ast.Ident); ok {
						scope.declare(id.Name, goSymType)
					}
				}
			}
		}
	}

	markFieldList = func(fl *ast.FieldList, scope *goLexScope, isStruct bool, isTypeParams bool) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			if field == nil {
				continue
			}
			for _, name := range field.Names {
				if isTypeParams {
					markIdent(name, editor.TokenType)
				} else if isStruct {
					markIdent(name, editor.TokenProperty)
				}
			}
			if field.Type != nil {
				markTypeExpr(field.Type, scope)
			}
		}
	}

	markTypeExpr = func(expr ast.Expr, scope *goLexScope) {
		if expr == nil {
			return
		}
		switch t := expr.(type) {
		case *ast.Ident:
			markIdent(t, editor.TokenType)
		case *ast.SelectorExpr:
			markIdent(t.Sel, editor.TokenType)
		case *ast.StarExpr:
			markTypeExpr(t.X, scope)
		case *ast.ArrayType:
			if t.Len != nil {
				walk(t.Len, scope, false, false, nil)
			}
			markTypeExpr(t.Elt, scope)
		case *ast.Ellipsis:
			markTypeExpr(t.Elt, scope)
		case *ast.MapType:
			markTypeExpr(t.Key, scope)
			markTypeExpr(t.Value, scope)
		case *ast.ChanType:
			markTypeExpr(t.Value, scope)
		case *ast.ParenExpr:
			markTypeExpr(t.X, scope)
		case *ast.UnaryExpr:
			markTypeExpr(t.X, scope)
		case *ast.BinaryExpr:
			markTypeExpr(t.X, scope)
			markTypeExpr(t.Y, scope)
		case *ast.IndexExpr:
			markTypeExpr(t.X, scope)
			markTypeExpr(t.Index, scope)
		case *ast.IndexListExpr:
			markTypeExpr(t.X, scope)
			for _, idx := range t.Indices {
				markTypeExpr(idx, scope)
			}
		case *ast.FuncType:
			fnScope := scope
			if t.TypeParams != nil {
				fnScope = pushGoScope(scope)
				declareFieldNames(t.TypeParams, fnScope, goSymType)
				markFieldList(t.TypeParams, fnScope, false, true)
			}
			markFieldList(t.Params, fnScope, false, false)
			markFieldList(t.Results, fnScope, false, false)
		case *ast.StructType:
			markFieldList(t.Fields, scope, true, false)
		case *ast.InterfaceType:
			if t.Methods == nil {
				return
			}
			for _, m := range t.Methods.List {
				if m == nil {
					continue
				}
				if len(m.Names) > 0 {
					for _, name := range m.Names {
						markIdent(name, editor.TokenFunction)
					}
					if m.Type != nil {
						markTypeExpr(m.Type, scope)
					}
				} else if m.Type != nil {
					markTypeExpr(m.Type, scope)
				}
			}
		}
	}

	markGenericCallee := func(target ast.Expr, scope *goLexScope) {
		switch tx := target.(type) {
		case *ast.Ident:
			if scope.lookup(tx.Name) == goSymType {
				markIdent(tx, editor.TokenType)
			} else {
				markIdent(tx, editor.TokenFunction)
			}
		case *ast.SelectorExpr:
			walk(tx.X, scope, false, false, nil)
			markIdent(tx.Sel, editor.TokenFunction)
		default:
			walk(target, scope, false, false, nil)
		}
	}

	walk = func(n ast.Node, scope *goLexScope, inConst bool, inTypeSwitchBody bool, expectedLitType ast.Expr) {
		if n == nil {
			return
		}
		switch node := n.(type) {
		case *ast.DeclStmt:
			walk(node.Decl, scope, false, false, nil)
			return
		case *ast.GenDecl:
			switch node.Tok {
			case token.TYPE:
				// Pre-declare all type specs in this block so mutually recursive local types resolve.
				for _, spec := range node.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil && ts.Name.Name != "_" {
						scope.declare(ts.Name.Name, goSymType)
						scope.declareTypeDef(ts.Name.Name, ts.Type)
					}
				}
				for _, spec := range node.Specs {
					walk(spec, scope, false, false, nil)
				}
			case token.CONST:
				for _, spec := range node.Specs {
					walk(spec, scope, true, false, nil)
				}
			case token.VAR:
				for _, spec := range node.Specs {
					walk(spec, scope, false, false, nil)
				}
			}
			return
		case *ast.TypeSpec:
			markIdent(node.Name, editor.TokenType)
			tsScope := scope
			if node.TypeParams != nil {
				tsScope = pushGoScope(scope)
				declareFieldNames(node.TypeParams, tsScope, goSymType)
				markFieldList(node.TypeParams, tsScope, false, true)
			}
			markTypeExpr(node.Type, tsScope)
			return
		case *ast.ValueSpec:
			if node.Type != nil {
				markTypeExpr(node.Type, scope)
			}
			// Walk initializer values BEFORE declaring LHS names into the local scope
			// so `var x = x` / `const x = x` evaluates RHS in the enclosing scope.
			for _, val := range node.Values {
				walk(val, scope, false, false, nil)
			}
			if inConst {
				for _, name := range node.Names {
					markIdent(name, editor.TokenConstant)
					if name != nil {
						scope.declare(name.Name, goSymConst)
					}
				}
			} else {
				for _, name := range node.Names {
					if name != nil {
						scope.declare(name.Name, goSymVar)
					}
				}
			}
			return
		case *ast.FuncDecl:
			markIdent(node.Name, editor.TokenFunction)
			fnScope := pushGoScope(scope)
			if node.Recv != nil {
				declareRecvTypeParams(node.Recv, fnScope)
				markFieldList(node.Recv, fnScope, false, false)
				declareFieldNames(node.Recv, fnScope, goSymVar)
			}
			if node.Type != nil {
				if node.Type.TypeParams != nil {
					declareFieldNames(node.Type.TypeParams, fnScope, goSymType)
					markFieldList(node.Type.TypeParams, fnScope, false, true)
				}
				markFieldList(node.Type.Params, fnScope, false, false)
				markFieldList(node.Type.Results, fnScope, false, false)
				declareFieldNames(node.Type.Params, fnScope, goSymVar)
				declareFieldNames(node.Type.Results, fnScope, goSymVar)
			}
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					walk(stmt, fnScope, false, false, nil)
				}
			}
			return
		case *ast.FuncLit:
			fnScope := pushGoScope(scope)
			if node.Type != nil {
				markFieldList(node.Type.Params, fnScope, false, false)
				markFieldList(node.Type.Results, fnScope, false, false)
				declareFieldNames(node.Type.Params, fnScope, goSymVar)
				declareFieldNames(node.Type.Results, fnScope, goSymVar)
			}
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					walk(stmt, fnScope, false, false, nil)
				}
			}
			return
		case *ast.BlockStmt:
			blockScope := pushGoScope(scope)
			for _, stmt := range node.List {
				walk(stmt, blockScope, false, false, nil)
			}
			return
		case *ast.AssignStmt:
			// Walk RHS before declaring `:=` LHS names so `Status := Status` marks RHS as const.
			for _, rhs := range node.Rhs {
				walk(rhs, scope, false, false, nil)
			}
			if node.Tok == token.DEFINE {
				for _, lhs := range node.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						scope.declare(id.Name, goSymVar)
					} else {
						walk(lhs, scope, false, false, nil)
					}
				}
			} else {
				for _, lhs := range node.Lhs {
					walk(lhs, scope, false, false, nil)
				}
			}
			return
		case *ast.IfStmt:
			ifScope := pushGoScope(scope)
			if node.Init != nil {
				walk(node.Init, ifScope, false, false, nil)
			}
			walk(node.Cond, ifScope, false, false, nil)
			walk(node.Body, ifScope, false, false, nil)
			if node.Else != nil {
				walk(node.Else, ifScope, false, false, nil)
			}
			return
		case *ast.ForStmt:
			forScope := pushGoScope(scope)
			if node.Init != nil {
				walk(node.Init, forScope, false, false, nil)
			}
			if node.Cond != nil {
				walk(node.Cond, forScope, false, false, nil)
			}
			if node.Post != nil {
				walk(node.Post, forScope, false, false, nil)
			}
			walk(node.Body, forScope, false, false, nil)
			return
		case *ast.RangeStmt:
			rangeScope := pushGoScope(scope)
			walk(node.X, rangeScope, false, false, nil)
			if node.Tok == token.DEFINE {
				if id, ok := node.Key.(*ast.Ident); ok {
					rangeScope.declare(id.Name, goSymVar)
				} else if node.Key != nil {
					walk(node.Key, rangeScope, false, false, nil)
				}
				if id, ok := node.Value.(*ast.Ident); ok {
					rangeScope.declare(id.Name, goSymVar)
				} else if node.Value != nil {
					walk(node.Value, rangeScope, false, false, nil)
				}
			} else {
				if node.Key != nil {
					walk(node.Key, rangeScope, false, false, nil)
				}
				if node.Value != nil {
					walk(node.Value, rangeScope, false, false, nil)
				}
			}
			walk(node.Body, rangeScope, false, false, nil)
			return
		case *ast.SwitchStmt:
			swScope := pushGoScope(scope)
			if node.Init != nil {
				walk(node.Init, swScope, false, false, nil)
			}
			if node.Tag != nil {
				walk(node.Tag, swScope, false, false, nil)
			}
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					walk(stmt, swScope, false, false, nil)
				}
			}
			return
		case *ast.TypeSwitchStmt:
			tsScope := pushGoScope(scope)
			if node.Init != nil {
				walk(node.Init, tsScope, false, false, nil)
			}
			if node.Assign != nil {
				walk(node.Assign, tsScope, false, false, nil)
			}
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					walk(stmt, tsScope, false, true, nil)
				}
			}
			return
		case *ast.SelectStmt:
			selScope := pushGoScope(scope)
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					walk(stmt, selScope, false, false, nil)
				}
			}
			return
		case *ast.CaseClause:
			for _, expr := range node.List {
				if inTypeSwitchBody {
					if id, ok := expr.(*ast.Ident); ok && id.Name == "nil" {
						continue
					}
					markTypeExpr(expr, scope)
				} else {
					walk(expr, scope, false, false, nil)
				}
			}
			caseScope := pushGoScope(scope)
			for _, stmt := range node.Body {
				walk(stmt, caseScope, false, false, nil)
			}
			return
		case *ast.CommClause:
			commScope := pushGoScope(scope)
			if node.Comm != nil {
				walk(node.Comm, commScope, false, false, nil)
			}
			for _, stmt := range node.Body {
				walk(stmt, commScope, false, false, nil)
			}
			return
		case *ast.LabeledStmt:
			// Do not walk Label as an expression ident (avoids coloring labels as constants).
			walk(node.Stmt, scope, false, false, nil)
			return
		case *ast.BranchStmt:
			// Do not walk Label as an expression ident.
			return
		case *ast.CompositeLit:
			if node.Type != nil {
				markTypeExpr(node.Type, scope)
			}
			litType := node.Type
			if litType == nil {
				litType = expectedLitType
			}
			resolved := resolveCompositeType(litType, scope)
			switch rt := resolved.(type) {
			case *ast.MapType:
				for _, elt := range node.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						walk(kv.Key, scope, false, false, rt.Key)
						walk(kv.Value, scope, false, false, rt.Value)
					} else {
						walk(elt, scope, false, false, rt.Value)
					}
				}
			case *ast.ArrayType:
				for _, elt := range node.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						walk(kv.Key, scope, false, false, nil)
						walk(kv.Value, scope, false, false, rt.Elt)
					} else {
						walk(elt, scope, false, false, rt.Elt)
					}
				}
			case *ast.StructType:
				for _, elt := range node.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if id, ok := kv.Key.(*ast.Ident); ok {
							markIdent(id, editor.TokenProperty)
						} else {
							walk(kv.Key, scope, false, false, nil)
						}
						walk(kv.Value, scope, false, false, nil)
					} else {
						walk(elt, scope, false, false, nil)
					}
				}
			default:
				// Explicit external/unresolved named type (e.g. http.Request{Method: "GET"} or
				// Resp{Status: "err"}) is treated as a struct literal. Untyped nested literals
				// (node.Type == nil) with unknown non-struct parent context do NOT assume struct.
				isStructLit := node.Type != nil
				for _, elt := range node.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok && isStructLit {
						if id, ok := kv.Key.(*ast.Ident); ok {
							markIdent(id, editor.TokenProperty)
						} else {
							walk(kv.Key, scope, false, false, nil)
						}
						walk(kv.Value, scope, false, false, nil)
					} else {
						walk(elt, scope, false, false, nil)
					}
				}
			}
			return
		case *ast.TypeAssertExpr:
			walk(node.X, scope, false, false, nil)
			if node.Type != nil {
				markTypeExpr(node.Type, scope)
			}
			return
		case *ast.CallExpr:
			switch fn := node.Fun.(type) {
			case *ast.Ident:
				if (fn.Name == "make" || fn.Name == "new") && len(node.Args) >= 1 && scope.lookup(fn.Name) == goSymNone {
					markTypeExpr(node.Args[0], scope)
					for _, arg := range node.Args[1:] {
						walk(arg, scope, false, false, nil)
					}
					return
				}
				if scope.lookup(fn.Name) == goSymType {
					markIdent(fn, editor.TokenType)
				}
			case *ast.IndexExpr:
				if canBeGenericTarget(fn.X, scope) && isCallGenericTypeArg(fn.Index, scope) {
					markGenericCallee(fn.X, scope)
					markTypeExpr(fn.Index, scope)
				} else {
					walk(fn.X, scope, false, false, nil)
					walk(fn.Index, scope, false, false, nil)
				}
			case *ast.IndexListExpr:
				markGenericCallee(fn.X, scope)
				for _, idx := range fn.Indices {
					markTypeExpr(idx, scope)
				}
			case *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.StructType, *ast.InterfaceType, *ast.FuncType:
				markTypeExpr(fn, scope)
			case *ast.StarExpr:
				if isTypeExprForConversion(fn, scope) {
					markTypeExpr(fn, scope)
				} else {
					walk(fn, scope, false, false, nil)
				}
			case *ast.ParenExpr:
				if isParenTypeConversion(fn, scope) {
					markTypeExpr(fn, scope)
				} else {
					walk(fn, scope, false, false, nil)
				}
			default:
				walk(node.Fun, scope, false, false, nil)
			}
			for _, arg := range node.Args {
				walk(arg, scope, false, false, nil)
			}
			return
		case *ast.IndexListExpr:
			// Standalone multi-arg generic instantiation (e.g. `f := Map[int, string]`).
			markGenericCallee(node.X, scope)
			for _, idx := range node.Indices {
				markTypeExpr(idx, scope)
			}
			return
		case *ast.IndexExpr:
			// Standalone unambiguous generic function/type value instantiation (e.g. `f := slices.Clone[int]`).
			if canBeGenericTarget(node.X, scope) && isStrictTypeExpr(node.Index, scope) {
				markGenericCallee(node.X, scope)
				markTypeExpr(node.Index, scope)
				return
			}
			walk(node.X, scope, false, false, nil)
			walk(node.Index, scope, false, false, nil)
			return
		case *ast.SelectorExpr:
			walk(node.X, scope, false, false, nil)
			return
		case *ast.Ident:
			if !markedPos[node.Pos()] && scope.lookup(node.Name) == goSymConst {
				markIdent(node, editor.TokenConstant)
			}
			return
		}

		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			walk(child, scope, false, false, nil)
			return false
		})
	}

	for _, decl := range file.Decls {
		walk(decl, fileScope, false, false, nil)
	}

	// Sort and deduplicate per-line overlays so mergeGoTokenOverlays runs in O(N).
	for lineIdx, list := range overlays {
		sort.Slice(list, func(i, j int) bool {
			if list[i].start != list[j].start {
				return list[i].start < list[j].start
			}
			return list[i].end < list[j].end
		})
		dedup := list[:0]
		for _, ov := range list {
			if len(dedup) > 0 && ov.start < dedup[len(dedup)-1].end {
				continue
			}
			dedup = append(dedup, ov)
		}
		overlays[lineIdx] = dedup
	}
	return overlays
}

// resolveCompositeType unwraps pointers, parens, generic type instantiations,
// and declared named type chains to return the underlying *ast.MapType,
// *ast.ArrayType, or *ast.StructType when known in scope.
func resolveCompositeType(expr ast.Expr, scope *goLexScope) ast.Expr {
	cur := expr
	curScope := scope
	for depth := 0; depth < 8 && cur != nil; depth++ {
		switch t := cur.(type) {
		case *ast.ParenExpr:
			cur = t.X
		case *ast.StarExpr:
			cur = t.X
		case *ast.IndexExpr:
			cur = t.X
		case *ast.IndexListExpr:
			cur = t.X
		case *ast.MapType, *ast.ArrayType, *ast.StructType:
			return cur
		case *ast.Ident:
			def, defScope := curScope.lookupTypeDef(t.Name)
			if def == nil {
				return nil
			}
			cur = def
			if defScope != nil {
				curScope = defScope
			}
		default:
			return nil
		}
	}
	return nil
}

// canBeGenericTarget reports whether expr can legally be the target of a Go
// generic instantiation (an identifier or package-qualified selector, never a
// local/package variable, constant, method on a value, or arbitrary expression).
func canBeGenericTarget(expr ast.Expr, scope *goLexScope) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		k := scope.lookup(e.Name)
		return k != goSymVar && k != goSymConst && !isPredeclaredGoValue(e.Name)
	case *ast.SelectorExpr:
		id, ok := e.X.(*ast.Ident)
		if !ok {
			return false
		}
		k := scope.lookup(id.Name)
		return k != goSymVar && k != goSymConst && !isPredeclaredGoValue(id.Name)
	default:
		return false
	}
}

// isStrictTypeExpr recognizes expressions that are unambiguously types (never values).
func isStrictTypeExpr(expr ast.Expr, scope *goLexScope) bool {
	switch e := expr.(type) {
	case *ast.StarExpr, *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.StructType, *ast.InterfaceType, *ast.IndexListExpr:
		return true
	case *ast.ParenExpr:
		return isStrictTypeExpr(e.X, scope)
	case *ast.Ident:
		k := scope.lookup(e.Name)
		if k == goSymType {
			return true
		}
		if k != goSymNone {
			return false
		}
		return isPredeclaredGoType(e.Name)
	case *ast.IndexExpr:
		return canBeGenericTarget(e.X, scope) && isStrictTypeExpr(e.Index, scope)
	default:
		return false
	}
}

// isCallGenericTypeArg reports whether the single bracket argument of `X[Arg](...)`
// is a type argument (e.g. `Map[int](xs)`, `foo[http.Request](x)`, `foo[Box[int]](x)`,
// `helper[T]()`) rather than a slice/map index expression (`handlers[i](req)`, `fns[0]()`).
func isCallGenericTypeArg(expr ast.Expr, scope *goLexScope) bool {
	if isStrictTypeExpr(expr, scope) {
		return true
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return isCallGenericTypeArg(e.X, scope)
	case *ast.SelectorExpr:
		id, ok := e.X.(*ast.Ident)
		if !ok {
			return false
		}
		k := scope.lookup(id.Name)
		return k != goSymVar && k != goSymConst && !isPredeclaredGoValue(id.Name)
	case *ast.IndexExpr:
		return canBeGenericTarget(e.X, scope) && isCallGenericTypeArg(e.Index, scope)
	case *ast.Ident:
		k := scope.lookup(e.Name)
		if k == goSymType {
			return true
		}
		if k != goSymNone || isPredeclaredGoValue(e.Name) || isPredeclaredGoFunc(e.Name) {
			return false
		}
		// Unresolved ident on a non-var target (e.g. same-package type defined in another file).
		return true
	default:
		return false
	}
}

// isParenTypeConversion reports whether `(expr)(arg)` is a Go type conversion
// such as `(*MyType)(x)`, `(*http.Client)(p)`, `(<-chan T)(ch)`, `(func(T))(f)`,
// `(MyType)(x)`, rather than a parenthesized function call `(fnVar)(x)` or `(*fnPtr)(x)`.
func isParenTypeConversion(expr *ast.ParenExpr, scope *goLexScope) bool {
	var cur ast.Expr = expr
	for {
		p, ok := cur.(*ast.ParenExpr)
		if !ok {
			break
		}
		cur = p.X
	}
	switch inner := cur.(type) {
	case *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.StructType, *ast.InterfaceType, *ast.IndexListExpr:
		return true
	case *ast.StarExpr:
		return isTypeExprForConversion(inner.X, scope)
	case *ast.Ident:
		k := scope.lookup(inner.Name)
		if k == goSymType {
			return true
		}
		if k != goSymNone {
			return false
		}
		return isPredeclaredGoType(inner.Name)
	case *ast.IndexExpr:
		return canBeGenericTarget(inner.X, scope) && isCallGenericTypeArg(inner.Index, scope)
	default:
		return false
	}
}

func isTypeExprForConversion(expr ast.Expr, scope *goLexScope) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return isTypeExprForConversion(e.X, scope)
	case *ast.StarExpr:
		return isTypeExprForConversion(e.X, scope)
	case *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.StructType, *ast.InterfaceType, *ast.IndexListExpr:
		return true
	case *ast.IndexExpr:
		return canBeGenericTarget(e.X, scope) && isCallGenericTypeArg(e.Index, scope)
	case *ast.SelectorExpr:
		id, ok := e.X.(*ast.Ident)
		if !ok {
			return false
		}
		k := scope.lookup(id.Name)
		return k != goSymVar && k != goSymConst && !isPredeclaredGoValue(id.Name)
	case *ast.Ident:
		k := scope.lookup(e.Name)
		if k == goSymType {
			return true
		}
		if k != goSymNone || isPredeclaredGoValue(e.Name) || isPredeclaredGoFunc(e.Name) {
			return false
		}
		return true
	default:
		return false
	}
}

func isPredeclaredGoType(name string) bool {
	switch name {
	case "any", "bool", "byte", "comparable", "complex64", "complex128",
		"error", "float32", "float64",
		"int", "int8", "int16", "int32", "int64",
		"rune", "string",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr":
		return true
	}
	return false
}

func isPredeclaredGoValue(name string) bool {
	switch name {
	case "true", "false", "nil", "iota":
		return true
	}
	return false
}

func isPredeclaredGoFunc(name string) bool {
	switch name {
	case "append", "cap", "clear", "close", "complex", "copy", "delete",
		"imag", "len", "make", "max", "min", "new", "panic", "print",
		"println", "real", "recover":
		return true
	}
	return false
}
