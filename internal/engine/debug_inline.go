package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"

	"gode/internal/dap"
)

const (
	maxVarsPerLine      = 3
	maxFallbackVars     = 4
	maxInlineValueRunes = 28
)

// InlineDebugVar represents a single variable value rendered inline at the end of a source line.
type InlineDebugVar struct {
	Name      string
	Value     string // truncated display value (<= 28 runes with "…")
	FullValue string // full un-truncated value for hover/tooltip
	Type      string
}

// InlineDebugLine holds the inline debug variables mapped to a 1-based source line.
type InlineDebugLine struct {
	Line int // 1-based
	Vars []InlineDebugVar
}

// MapDebugInlineVars uses go/ast to scan the enclosing Go function containing pausedLine1
// and maps already-fetched Delve variables onto their declaration, parameter, range, or
// assignment lines (strictly at or before pausedLine1, with fallback to pausedLine1 for
// unmatched locals). Zero extra DAP round-trips are performed.
func MapDebugInlineVars(src []byte, pausedLine1 int, vars []dap.Variable) []InlineDebugLine {
	if pausedLine1 <= 0 || len(vars) == 0 {
		return nil
	}

	lookup := buildVarLookup(vars)
	if len(lookup.normalList) == 0 && len(lookup.pseudoList) == 0 {
		return nil
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if err != nil || file == nil {
		return fallbackInlineVars(pausedLine1, lookup, maxFallbackVars)
	}

	tokFile := fset.File(file.Package)
	if tokFile == nil {
		return fallbackInlineVars(pausedLine1, lookup, maxFallbackVars)
	}
	lineOf := func(pos token.Pos) int {
		if !pos.IsValid() {
			return 0
		}
		return tokFile.PositionFor(pos, false).Line
	}

	enclosing := findEnclosingFunc(file, pausedLine1, lineOf)
	if enclosing == nil {
		return fallbackInlineVars(pausedLine1, lookup, maxFallbackVars)
	}

	// If only Delve internal pseudo-variables (e.g. ~r0) exist, they cannot match
	// Go AST identifiers; show them on pausedLine1 directly.
	if len(lookup.byName) == 0 {
		return fallbackInlineVars(pausedLine1, lookup, maxVarsPerLine)
	}

	lineHits := make(map[int]map[string]token.Pos)
	matched := make(map[string]bool, len(lookup.byName))
	futureBound := make(map[string]bool)

	addHit := func(line int, name string, pos token.Pos) {
		if line <= 0 || line > pausedLine1 {
			return
		}
		matched[name] = true
		perLine := lineHits[line]
		if perLine == nil {
			perLine = make(map[string]token.Pos, 4)
			lineHits[line] = perLine
		}
		if prev, exists := perLine[name]; !exists || pos < prev {
			perLine[name] = pos
		}
	}

	recordBinding := func(id *ast.Ident) {
		if id == nil || id.Name == "" || id.Name == "_" {
			return
		}
		if _, ok := lookup.byName[id.Name]; !ok {
			return
		}
		line := lineOf(id.Pos())
		if line <= 0 {
			return
		}
		if line > pausedLine1 {
			futureBound[id.Name] = true
			return
		}
		addHit(line, id.Name, id.Pos())
	}

	recordFieldList := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			for _, name := range field.Names {
				recordBinding(name)
			}
		}
	}

	recordPausedRef := func(id *ast.Ident) {
		if id == nil || id.Name == "" || id.Name == "_" {
			return
		}
		if _, ok := lookup.byName[id.Name]; !ok {
			return
		}
		if lineOf(id.Pos()) == pausedLine1 {
			addHit(pausedLine1, id.Name, id.Pos())
		}
	}

	var body *ast.BlockStmt
	switch fn := enclosing.(type) {
	case *ast.FuncDecl:
		recordFieldList(fn.Recv)
		if fn.Type != nil {
			recordFieldList(fn.Type.Params)
			recordFieldList(fn.Type.Results)
		}
		body = fn.Body
	case *ast.FuncLit:
		if fn.Type != nil {
			recordFieldList(fn.Type.Params)
			recordFieldList(fn.Type.Results)
		}
		body = fn.Body
	}

	var walk func(node ast.Node)
	walk = func(node ast.Node) {
		if node == nil {
			return
		}
		ast.Inspect(node, func(cur ast.Node) bool {
			if cur == nil {
				return false
			}
			switch x := cur.(type) {
			case *ast.FuncLit:
				// Skip nested closures so inner bindings/refs never pollute outer lines.
				return false

			case *ast.GenDecl:
				if x.Tok != token.VAR {
					return false
				}
				for _, spec := range x.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, name := range vs.Names {
						recordBinding(name)
					}
					for _, val := range vs.Values {
						walk(val)
					}
				}
				return false

			case *ast.AssignStmt:
				// Handles :=, =, compound assignments, if/for/switch init,
				// type switch Assign (v := x.(type)), and select CommClause receive.
				for _, lhs := range x.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						recordBinding(id)
					}
				}
				return true

			case *ast.RangeStmt:
				if id, ok := x.Key.(*ast.Ident); ok {
					recordBinding(id)
				}
				if id, ok := x.Value.(*ast.Ident); ok {
					recordBinding(id)
				}
				return true

			case *ast.IncDecStmt:
				if id, ok := x.X.(*ast.Ident); ok {
					recordBinding(id)
				}
				return true

			case *ast.TypeSwitchStmt:
				walk(x.Init)
				walk(x.Assign)
				if x.Body != nil {
					for _, stmt := range x.Body.List {
						cc, ok := stmt.(*ast.CaseClause)
						if !ok {
							continue
						}
						// Skip cc.List because type switch cases hold type expressions.
						for _, bodyStmt := range cc.Body {
							walk(bodyStmt)
						}
					}
				}
				return false

			case *ast.SelectorExpr:
				// Walk receiver X; skip field/method name Sel.
				walk(x.X)
				return false

			case *ast.TypeAssertExpr:
				walk(x.X)
				return false

			case *ast.CompositeLit:
				structLike := isStructLikeCompositeType(x.Type)
				for _, elt := range x.Elts {
					if structLike {
						if kv, ok := elt.(*ast.KeyValueExpr); ok {
							walk(kv.Value)
							continue
						}
					}
					walk(elt)
				}
				return false

			case *ast.LabeledStmt:
				walk(x.Stmt)
				return false

			case *ast.BranchStmt:
				return false

			case *ast.StructType, *ast.InterfaceType, *ast.FuncType, *ast.MapType, *ast.ChanType, *ast.ArrayType:
				return false

			case *ast.Ident:
				recordPausedRef(x)
				return false
			}
			return true
		})
	}

	if body != nil {
		walk(body)
	}

	// Collect unmatched locals (not bound/referenced <= pausedLine1 and not solely
	// declared after pausedLine1) for fallback onto pausedLine1.
	var unmatched []InlineDebugVar
	for _, iv := range lookup.normalList {
		if !matched[iv.Name] && !futureBound[iv.Name] {
			unmatched = append(unmatched, iv)
		}
	}

	if len(lineHits) == 0 && len(unmatched) == 0 {
		return nil
	}

	lines := make([]int, 0, len(lineHits)+1)
	hasPaused := false
	for line := range lineHits {
		lines = append(lines, line)
		if line == pausedLine1 {
			hasPaused = true
		}
	}
	if !hasPaused && len(unmatched) > 0 {
		lines = append(lines, pausedLine1)
	}
	sort.Ints(lines)

	type lineHit struct {
		name string
		pos  token.Pos
	}

	result := make([]InlineDebugLine, 0, len(lines))
	for _, line := range lines {
		perLine := lineHits[line]
		var lineVars []InlineDebugVar
		if len(perLine) > 0 {
			hits := make([]lineHit, 0, len(perLine))
			for name, pos := range perLine {
				hits = append(hits, lineHit{name: name, pos: pos})
			}
			sort.Slice(hits, func(i, j int) bool {
				if hits[i].pos != hits[j].pos {
					return hits[i].pos < hits[j].pos
				}
				return hits[i].name < hits[j].name
			})
			if len(hits) > maxVarsPerLine {
				hits = hits[:maxVarsPerLine]
			}
			lineVars = make([]InlineDebugVar, 0, maxVarsPerLine)
			for _, h := range hits {
				lineVars = append(lineVars, lookup.byName[h.name])
			}
		}
		if line == pausedLine1 && len(unmatched) > 0 && len(lineVars) < maxVarsPerLine {
			need := maxVarsPerLine - len(lineVars)
			if need > len(unmatched) {
				need = len(unmatched)
			}
			lineVars = append(lineVars, unmatched[:need]...)
		}
		if len(lineVars) > 0 {
			result = append(result, InlineDebugLine{
				Line: line,
				Vars: lineVars,
			})
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// FormatInlineDebugLine renders a line's variables as "   a = 1, b = \"hi\"".
func FormatInlineDebugLine(vars []InlineDebugVar) string {
	if len(vars) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("   ")
	for i, v := range vars {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(v.Name)
		b.WriteString(" = ")
		b.WriteString(v.Value)
	}
	return b.String()
}

type varLookup struct {
	byName     map[string]InlineDebugVar
	normalList []InlineDebugVar
	pseudoList []InlineDebugVar
}

func buildVarLookup(vars []dap.Variable) varLookup {
	res := varLookup{
		byName: make(map[string]InlineDebugVar, len(vars)),
	}
	seenPseudo := make(map[string]struct{})
	for _, v := range vars {
		if v.Name == "" || v.Name == "_" {
			continue
		}
		if strings.HasPrefix(v.Name, "~") {
			if _, dup := seenPseudo[v.Name]; !dup {
				seenPseudo[v.Name] = struct{}{}
				res.pseudoList = append(res.pseudoList, makeInlineDebugVar(v))
			}
			continue
		}
		if _, dup := res.byName[v.Name]; dup {
			continue
		}
		iv := makeInlineDebugVar(v)
		res.byName[v.Name] = iv
		res.normalList = append(res.normalList, iv)
	}
	return res
}

func fallbackInlineVars(pausedLine1 int, lookup varLookup, limit int) []InlineDebugLine {
	if pausedLine1 <= 0 || limit <= 0 {
		return nil
	}
	src := lookup.normalList
	if len(src) == 0 {
		src = lookup.pseudoList
	}
	if len(src) == 0 {
		return nil
	}
	if len(src) > limit {
		src = src[:limit]
	}
	out := make([]InlineDebugVar, len(src))
	copy(out, src)
	return []InlineDebugLine{{
		Line: pausedLine1,
		Vars: out,
	}}
}

func makeInlineDebugVar(v dap.Variable) InlineDebugVar {
	return InlineDebugVar{
		Name:      v.Name,
		Value:     truncateInlineValue(v.Value, maxInlineValueRunes),
		FullValue: v.Value,
		Type:      v.Type,
	}
}

func sanitizeSingleLine(s string) string {
	if !strings.ContainsAny(s, "\r\n\t") {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return s
}

func truncateInlineValue(s string, maxRunes int) string {
	clean := sanitizeSingleLine(s)
	if maxRunes <= 0 {
		return ""
	}
	if len(clean) <= maxRunes {
		return clean
	}
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}

// findEnclosingFunc returns the innermost *ast.FuncDecl or *ast.FuncLit whose
// [startLine, endLine] span contains pausedLine1.
func findEnclosingFunc(file *ast.File, pausedLine1 int, lineOf func(token.Pos) int) ast.Node {
	var best ast.Node
	var bestSpan token.Pos

	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Body == nil || !x.Pos().IsValid() || !x.End().IsValid() {
				return false
			}
			start := lineOf(x.Pos())
			end := lineOf(x.End())
			if pausedLine1 < start || pausedLine1 > end {
				return false
			}
			span := x.End() - x.Pos()
			if best == nil || span < bestSpan {
				best = x
				bestSpan = span
			}
			return true

		case *ast.FuncLit:
			if x.Body == nil || !x.Pos().IsValid() || !x.End().IsValid() {
				return false
			}
			start := lineOf(x.Pos())
			end := lineOf(x.End())
			if pausedLine1 < start || pausedLine1 > end {
				return false
			}
			span := x.End() - x.Pos()
			if best == nil || span < bestSpan {
				best = x
				bestSpan = span
			}
			return true

		case *ast.GenDecl:
			if !x.Pos().IsValid() || !x.End().IsValid() {
				return false
			}
			if pausedLine1 < lineOf(x.Pos()) || pausedLine1 > lineOf(x.End()) {
				return false
			}
			return true

		case *ast.BlockStmt:
			if !x.Pos().IsValid() || !x.End().IsValid() {
				return false
			}
			if pausedLine1 < lineOf(x.Pos()) || pausedLine1 > lineOf(x.End()) {
				return false
			}
			return true
		}
		return true
	})

	return best
}

func isStructLikeCompositeType(expr ast.Expr) bool {
	switch expr.(type) {
	case *ast.StructType, *ast.Ident, *ast.SelectorExpr, *ast.IndexExpr, *ast.IndexListExpr:
		return true
	default:
		return false
	}
}
