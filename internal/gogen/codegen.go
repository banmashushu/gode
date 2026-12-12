package gogen

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// StructField describes a field inside a Go struct declaration.
type StructField struct {
	Name           string
	TypeExpr       string
	TagRaw         string // raw tag literal as written in source (e.g. "`json:\"id\"`"), or ""
	Line1          int    // 1-based line number of the field
	StartOffset    int    // byte offset where the field/identifier starts
	EndOffset      int    // byte offset where the field ends
	TagStartOffset int    // byte offset of tag literal start (0 if no tag)
	TagEndOffset   int    // byte offset of tag literal end (0 if no tag)
	Embedded       bool
}

// StructInfo describes a named Go struct declaration located around an offset.
type StructInfo struct {
	Name              string
	TypeParams        string // optional generic type parameter list, e.g. "[T any]"
	TypeParamNames    string // optional generic type argument list, e.g. "[T]"
	StartOffset       int
	EndOffset         int
	InsertAfterOffset int
	Fields            []StructField
}

// FuncParam describes a single parameter or return value of a Go function.
type FuncParam struct {
	Name     string
	TypeExpr string
}

// FuncTypeParam describes a generic type parameter on a function or receiver.
type FuncTypeParam struct {
	Name       string
	Constraint string
}

// FuncInfo describes a Go function or method declaration located around an offset.
type FuncInfo struct {
	Name           string
	TypeParams     []FuncTypeParam // function type params, e.g. func Sum[T int | float64](...)
	RecvTypeParams []FuncTypeParam // generic receiver type params, e.g. func (s *Stack[T]) Push(...)
	RecvName       string
	RecvType       string
	RecvBase       string
	RecvPointer    bool
	RecvNonStruct  bool // true if receiver base type is declared in the same file as a non-composite type
	Params         []FuncParam
	Results        []FuncParam
	HasError       bool
	StartOffset    int
	EndOffset      int
}

// StructTagOptions configures batch struct-tag generation in ApplyStructTags.
type StructTagOptions struct {
	Keys      []string // e.g. "json", "yaml", "db", "gorm", "validate"
	CaseStyle string   // "snake", "camel", "pascal", "kebab" (defaults to "snake")
	OmitEmpty bool
	OmitZero  bool
	Overwrite bool
}

// InterfaceMethodSig represents a single method signature extracted from an interface.
type InterfaceMethodSig struct {
	Name    string
	Params  string // parameter list without outer parentheses
	Results string // return list as written (e.g. "error", "(int, error)", or "")
}

// FieldTagRenamePlan describes a struct-tag update synchronized with renaming a struct field.
type FieldTagRenamePlan struct {
	OldFieldName   string
	NewFieldName   string
	OldTag         string
	NewTag         string
	TagStartOffset int
	TagEndOffset   int
	UpdatedKeys    []string
}

// InspectStructAtOffset finds the enclosing `type Name struct { ... }` declaration
// containing byte offset in src.
func InspectStructAtOffset(src []byte, offset int) (*StructInfo, bool) {
	if len(src) == 0 || offset < 0 || offset > len(src) {
		return nil, false
	}

	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.ParseComments|parser.SkipObjectResolution)
	if f == nil {
		return nil, false
	}

	var best *StructInfo
	bestSpan := len(src) + 1

	ast.Inspect(f, func(n ast.Node) bool {
		gd, ok := n.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			return true
		}
		gdStart := fset.Position(gd.Pos()).Offset
		gdEnd := fset.Position(gd.End()).Offset
		grouped := gd.Lparen.IsValid()

		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name == nil || ts.Assign.IsValid() {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}

			startOff := gdStart
			endOff := gdEnd
			if grouped {
				startOff = fset.Position(ts.Pos()).Offset
				endOff = fset.Position(ts.End()).Offset
			}
			if offset < startOff || offset > endOff {
				continue
			}

			span := endOff - startOff
			if span < bestSpan {
				bestSpan = span
				info := buildStructInfo(fset, src, ts, st, startOff, endOff, gdEnd)
				best = &info
			}
		}
		return true
	})

	if best == nil {
		return nil, false
	}
	return best, true
}

func buildStructInfo(fset *token.FileSet, src []byte, ts *ast.TypeSpec, st *ast.StructType, startOff, endOff, insertAfter int) StructInfo {
	info := StructInfo{
		Name:              ts.Name.Name,
		StartOffset:       startOff,
		EndOffset:         endOff,
		InsertAfterOffset: insertAfter,
	}
	if ts.TypeParams != nil && len(ts.TypeParams.List) > 0 {
		info.TypeParams = sliceNode(fset, src, ts.TypeParams)
		var tpNames []string
		for _, field := range ts.TypeParams.List {
			for _, id := range field.Names {
				tpNames = append(tpNames, id.Name)
			}
		}
		if len(tpNames) > 0 {
			info.TypeParamNames = "[" + strings.Join(tpNames, ", ") + "]"
		}
	}

	if st.Fields == nil {
		return info
	}
	for _, field := range st.Fields.List {
		typeExpr := sliceNode(fset, src, field.Type)
		fieldEnd := fset.Position(field.End()).Offset
		tagRaw := ""
		tagStart, tagEnd := 0, 0
		if field.Tag != nil {
			tagRaw = field.Tag.Value
			tagStart = fset.Position(field.Tag.Pos()).Offset
			tagEnd = fset.Position(field.Tag.End()).Offset
		}

		if len(field.Names) == 0 {
			pos := fset.Position(field.Pos())
			info.Fields = append(info.Fields, StructField{
				Name:           embeddedFieldName(field.Type),
				TypeExpr:       typeExpr,
				TagRaw:         tagRaw,
				Line1:          pos.Line,
				StartOffset:    pos.Offset,
				EndOffset:      fieldEnd,
				TagStartOffset: tagStart,
				TagEndOffset:   tagEnd,
				Embedded:       true,
			})
			continue
		}

		for _, ident := range field.Names {
			pos := fset.Position(ident.Pos())
			info.Fields = append(info.Fields, StructField{
				Name:           ident.Name,
				TypeExpr:       typeExpr,
				TagRaw:         tagRaw,
				Line1:          pos.Line,
				StartOffset:    pos.Offset,
				EndOffset:      fieldEnd,
				TagStartOffset: tagStart,
				TagEndOffset:   tagEnd,
				Embedded:       false,
			})
		}
	}
	return info
}

func embeddedFieldName(expr ast.Expr) string {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.Ident:
			return e.Name
		case *ast.SelectorExpr:
			return e.Sel.Name
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		default:
			return ""
		}
	}
	return ""
}

// GenerateConstructor builds a formatted `func New<Struct>(...) *<Struct>` (or value)
// constructor for the selected fields of info, prefixed with "\n\n" for insertion at
// info.InsertAfterOffset. If selectedFields is nil, all struct fields are included;
// if selectedFields is a non-nil empty slice, a zero-argument constructor is generated.
func GenerateConstructor(info StructInfo, selectedFields []string, returnPointer bool) (code string, insertOffset int) {
	var fields []StructField
	if selectedFields == nil {
		fields = info.Fields
	} else {
		selected := make(map[string]bool, len(selectedFields))
		for _, name := range selectedFields {
			selected[name] = true
		}
		for _, f := range info.Fields {
			if selected[f.Name] {
				fields = append(fields, f)
			}
		}
	}

	ctorName := constructorName(info.Name)
	reserved := make(map[string]bool, len(goPredeclaredIdents)+len(fields)+4)
	for id := range goPredeclaredIdents {
		reserved[id] = true
	}
	if info.Name != "" {
		reserved[info.Name] = true
	}
	if ctorName != "" {
		reserved[ctorName] = true
	}
	collectStructTypeParamReserved(info.TypeParams, info.TypeParamNames, reserved)
	for _, f := range fields {
		if f.Name == "" || f.Name == "_" {
			continue
		}
		collectTypeExprIdentsFromString(f.TypeExpr, reserved)
	}

	usedParams := make(map[string]bool, len(reserved)+len(fields))
	for id := range reserved {
		usedParams[id] = true
	}

	var paramDecls []string
	var fieldInits []string

	for _, f := range fields {
		if f.Name == "" || f.Name == "_" {
			continue
		}
		pName := uniqueConstructorParamName(safeParamName(f.Name), usedParams, reserved)
		paramDecls = append(paramDecls, fmt.Sprintf("%s %s", pName, f.TypeExpr))
		fieldInits = append(fieldInits, fmt.Sprintf("\t\t%s: %s,", f.Name, pName))
	}

	retType := info.Name + info.TypeParamNames
	litPrefix := info.Name + info.TypeParamNames
	if returnPointer {
		retType = "*" + retType
		litPrefix = "&" + litPrefix
	}

	var buf strings.Builder
	fmt.Fprintf(&buf, "func %s%s(%s) %s {\n", ctorName, info.TypeParams, strings.Join(paramDecls, ", "), retType)
	if len(fieldInits) == 0 {
		fmt.Fprintf(&buf, "\treturn %s{}\n", litPrefix)
	} else {
		fmt.Fprintf(&buf, "\treturn %s{\n", litPrefix)
		for _, line := range fieldInits {
			buf.WriteString(line)
			buf.WriteByte('\n')
		}
		buf.WriteString("\t}\n")
	}
	buf.WriteString("}\n")

	formatted := formatGoSnippet(buf.String())
	return "\n\n" + strings.TrimRight(formatted, "\n"), info.InsertAfterOffset
}

func constructorName(structName string) string {
	if structName == "" {
		return "New"
	}
	runes := []rune(structName)
	if unicode.IsUpper(runes[0]) {
		return "New" + structName
	}
	runes[0] = unicode.ToUpper(runes[0])
	return "new" + string(runes)
}

func safeParamName(fieldName string) string {
	p := ConvertCase(fieldName, "camel")
	if p == "" {
		p = "v"
	}
	if repl, isKw := keywordParamReplacements[p]; isKw {
		return repl
	}
	return p
}

var keywordParamReplacements = map[string]string{
	"break":       "brk",
	"case":        "cs",
	"chan":        "ch",
	"const":       "c",
	"continue":    "cont",
	"default":     "def",
	"defer":       "d",
	"else":        "el",
	"fallthrough": "ft",
	"for":         "f",
	"func":        "fn",
	"go":          "g",
	"goto":        "gt",
	"if":          "cond",
	"import":      "imp",
	"interface":   "iface",
	"map":         "m",
	"package":     "pkg",
	"range":       "rng",
	"return":      "ret",
	"select":      "sel",
	"struct":      "st",
	"switch":      "sw",
	"type":        "typ",
	"var":         "v",
}

var goPredeclaredTypes = map[string]bool{
	"any":        true,
	"bool":       true,
	"byte":       true,
	"comparable": true,
	"complex64":  true,
	"complex128": true,
	"error":      true,
	"float32":    true,
	"float64":    true,
	"int":        true,
	"int8":       true,
	"int16":      true,
	"int32":      true,
	"int64":      true,
	"rune":       true,
	"string":     true,
	"uint":       true,
	"uint8":      true,
	"uint16":     true,
	"uint32":     true,
	"uint64":     true,
	"uintptr":    true,
}

var goPredeclaredIdents = map[string]bool{
	"any":        true,
	"append":     true,
	"bool":       true,
	"byte":       true,
	"cap":        true,
	"clear":      true,
	"close":      true,
	"comparable": true,
	"complex":    true,
	"complex64":  true,
	"complex128": true,
	"copy":       true,
	"delete":     true,
	"error":      true,
	"false":      true,
	"float32":    true,
	"float64":    true,
	"imag":       true,
	"int":        true,
	"int8":       true,
	"int16":      true,
	"int32":      true,
	"int64":      true,
	"iota":       true,
	"len":        true,
	"make":       true,
	"max":        true,
	"min":        true,
	"new":        true,
	"nil":        true,
	"panic":      true,
	"print":      true,
	"println":    true,
	"real":       true,
	"recover":    true,
	"rune":       true,
	"string":     true,
	"true":       true,
	"uint":       true,
	"uint8":      true,
	"uint16":     true,
	"uint32":     true,
	"uint64":     true,
	"uintptr":    true,
}

var reservedParamAliases = map[string]string{
	"config": "cfg",
	"error":  "err",
	"string": "str",
	"bool":   "flag",
	"len":    "length",
	"cap":    "capacity",
}

func uniqueConstructorParamName(base string, used, reserved map[string]bool) string {
	if !used[base] && token.Lookup(base) == token.IDENT {
		used[base] = true
		return base
	}
	if reserved[base] {
		if alias, ok := reservedParamAliases[base]; ok && !used[alias] && token.Lookup(alias) == token.IDENT {
			used[alias] = true
			return alias
		}
		valBase := base + "Val"
		if !used[valBase] && token.Lookup(valBase) == token.IDENT {
			used[valBase] = true
			return valBase
		}
		return uniqueParamName(valBase, used)
	}
	return uniqueParamName(base, used)
}

func collectStructTypeParamReserved(typeParamsStr, typeParamNamesStr string, out map[string]bool) {
	if tp := strings.TrimSpace(typeParamsStr); tp != "" {
		fset := token.NewFileSet()
		f, _ := parser.ParseFile(fset, "", "package p\nfunc _"+tp+"()\n", parser.SkipObjectResolution)
		if f != nil {
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Type == nil || fd.Type.TypeParams == nil {
					continue
				}
				for _, field := range fd.Type.TypeParams.List {
					for _, id := range field.Names {
						if id != nil && id.Name != "" && id.Name != "_" {
							out[id.Name] = true
						}
					}
					collectTypeExprIdents(field.Type, out)
				}
			}
		}
	}
	if names := strings.TrimSpace(typeParamNamesStr); names != "" {
		inner := strings.TrimSuffix(strings.TrimPrefix(names, "["), "]")
		for _, part := range strings.Split(inner, ",") {
			name := strings.TrimSpace(part)
			if name != "" && name != "_" {
				out[name] = true
			}
		}
	}
}

func collectTypeExprIdentsFromString(typeExpr string, out map[string]bool) {
	t := strings.TrimSpace(typeExpr)
	if t == "" {
		return
	}
	t = strings.TrimSpace(strings.TrimPrefix(t, "..."))
	if t == "" {
		return
	}
	if expr, err := parser.ParseExpr(t); err == nil && expr != nil {
		collectTypeExprIdents(expr, out)
		return
	}
	fset := token.NewFileSet()
	if f, _ := parser.ParseFile(fset, "", "package p\ntype _ "+t+"\n", parser.SkipObjectResolution); f != nil {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					collectTypeExprIdents(ts.Type, out)
				}
			}
		}
	}
}

func collectTypeExprIdents(expr ast.Expr, out map[string]bool) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.Ident:
		if e.Name != "" && e.Name != "_" {
			out[e.Name] = true
		}
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok && id.Name != "" && id.Name != "_" {
			out[id.Name] = true
		}
	case *ast.StarExpr:
		collectTypeExprIdents(e.X, out)
	case *ast.ParenExpr:
		collectTypeExprIdents(e.X, out)
	case *ast.Ellipsis:
		collectTypeExprIdents(e.Elt, out)
	case *ast.ArrayType:
		collectTypeExprIdents(e.Len, out)
		collectTypeExprIdents(e.Elt, out)
	case *ast.MapType:
		collectTypeExprIdents(e.Key, out)
		collectTypeExprIdents(e.Value, out)
	case *ast.ChanType:
		collectTypeExprIdents(e.Value, out)
	case *ast.IndexExpr:
		collectTypeExprIdents(e.X, out)
		collectTypeExprIdents(e.Index, out)
	case *ast.IndexListExpr:
		collectTypeExprIdents(e.X, out)
		for _, idx := range e.Indices {
			collectTypeExprIdents(idx, out)
		}
	case *ast.FuncType:
		if e.Params != nil {
			for _, f := range e.Params.List {
				collectTypeExprIdents(f.Type, out)
			}
		}
		if e.Results != nil {
			for _, f := range e.Results.List {
				collectTypeExprIdents(f.Type, out)
			}
		}
	case *ast.StructType:
		if e.Fields != nil {
			for _, f := range e.Fields.List {
				collectTypeExprIdents(f.Type, out)
			}
		}
	case *ast.InterfaceType:
		if e.Methods != nil {
			for _, f := range e.Methods.List {
				collectTypeExprIdents(f.Type, out)
			}
		}
	case *ast.UnaryExpr:
		collectTypeExprIdents(e.X, out)
	case *ast.BinaryExpr:
		collectTypeExprIdents(e.X, out)
		collectTypeExprIdents(e.Y, out)
	}
}

func uniqueParamName(base string, used map[string]bool) string {
	if !used[base] {
		used[base] = true
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s%d", base, i)
		if !used[cand] {
			used[cand] = true
			return cand
		}
	}
}

// InspectFuncAtOffset finds the Go function or method declaration containing byte offset.
func InspectFuncAtOffset(src []byte, offset int) (*FuncInfo, bool) {
	if len(src) == 0 || offset < 0 || offset > len(src) {
		return nil, false
	}

	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if f == nil {
		return nil, false
	}

	typeSpecs := make(map[string]*ast.TypeSpec)
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil {
				typeSpecs[ts.Name.Name] = ts
			}
		}
	}

	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Name == nil {
			continue
		}
		startOff := fset.Position(fd.Pos()).Offset
		endOff := fset.Position(fd.End()).Offset
		if offset < startOff || offset > endOff {
			continue
		}

		info := &FuncInfo{
			Name:        fd.Name.Name,
			StartOffset: startOff,
			EndOffset:   endOff,
		}

		if fd.Type.TypeParams != nil {
			for _, field := range fd.Type.TypeParams.List {
				cExpr := sliceNode(fset, src, field.Type)
				for _, id := range field.Names {
					info.TypeParams = append(info.TypeParams, FuncTypeParam{
						Name:       id.Name,
						Constraint: cExpr,
					})
				}
			}
		}

		if fd.Recv != nil && len(fd.Recv.List) > 0 {
			rf := fd.Recv.List[0]
			if len(rf.Names) > 0 && rf.Names[0].Name != "_" {
				info.RecvName = rf.Names[0].Name
			}
			info.RecvType = sliceNode(fset, src, rf.Type)
			info.RecvBase = receiverBaseTypeName(rf.Type)
			_, info.RecvPointer = rf.Type.(*ast.StarExpr)

			recvTPNames := extractReceiverTypeParamNames(rf.Type)
			if len(recvTPNames) > 0 {
				var declConstraints []string
				if ts := typeSpecs[info.RecvBase]; ts != nil && ts.TypeParams != nil {
					for _, field := range ts.TypeParams.List {
						cExpr := sliceNode(fset, src, field.Type)
						count := len(field.Names)
						if count == 0 {
							count = 1
						}
						for i := 0; i < count; i++ {
							declConstraints = append(declConstraints, cExpr)
						}
					}
				}
				for i, name := range recvTPNames {
					constraint := "any"
					if i < len(declConstraints) && strings.TrimSpace(declConstraints[i]) != "" {
						constraint = declConstraints[i]
					}
					info.RecvTypeParams = append(info.RecvTypeParams, FuncTypeParam{
						Name:       name,
						Constraint: constraint,
					})
				}
			}
			if ts := typeSpecs[info.RecvBase]; ts != nil && ts.Type != nil {
				switch ts.Type.(type) {
				case *ast.StructType, *ast.ArrayType, *ast.MapType:
					info.RecvNonStruct = false
				default:
					info.RecvNonStruct = true
				}
			}
		}

		if fd.Type.Params != nil {
			info.Params = expandFieldListParams(fset, src, fd.Type.Params)
		}
		if fd.Type.Results != nil {
			info.Results = expandFieldListParams(fset, src, fd.Type.Results)
		}
		if len(info.Results) > 0 && strings.TrimSpace(info.Results[len(info.Results)-1].TypeExpr) == "error" {
			info.HasError = true
		}

		return info, true
	}

	return nil, false
}

func extractReceiverTypeParamNames(expr ast.Expr) []string {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			if id, ok := e.Index.(*ast.Ident); ok && id.Name != "" && id.Name != "_" {
				return []string{id.Name}
			}
			return nil
		case *ast.IndexListExpr:
			var out []string
			for _, idx := range e.Indices {
				if id, ok := idx.(*ast.Ident); ok && id.Name != "" && id.Name != "_" {
					out = append(out, id.Name)
				}
			}
			return out
		default:
			return nil
		}
	}
	return nil
}

func expandFieldListParams(fset *token.FileSet, src []byte, fl *ast.FieldList) []FuncParam {
	var out []FuncParam
	for _, field := range fl.List {
		tExpr := sliceNode(fset, src, field.Type)
		if len(field.Names) == 0 {
			out = append(out, FuncParam{TypeExpr: tExpr})
			continue
		}
		for _, ident := range field.Names {
			out = append(out, FuncParam{
				Name:     ident.Name,
				TypeExpr: tExpr,
			})
		}
	}
	return out
}

// GenerateTableTest builds a GoLand-style table-driven Go unit test for fn.
// When pkgName is non-empty, a complete formatted test file (package + imports +
// test function) is returned; when pkgName is empty, only the formatted test
// function declaration is returned alongside its required imports.
func GenerateTableTest(fn FuncInfo, pkgName string, useTestify bool) (code string, testFuncName string, imports []string) {
	testFuncName = buildTestFuncName(fn.RecvBase, fn.Name)

	allTypeParams := make([]FuncTypeParam, 0, len(fn.RecvTypeParams)+len(fn.TypeParams))
	allTypeParams = append(allTypeParams, fn.RecvTypeParams...)
	allTypeParams = append(allTypeParams, fn.TypeParams...)
	tpSub, todoParams := inferTypeParamSubstitutions(allTypeParams)

	nonErrResults := fn.Results
	if fn.HasError && len(nonErrResults) > 0 {
		nonErrResults = nonErrResults[:len(nonErrResults)-1]
	}
	resolvedResultTypes := make([]string, len(nonErrResults))
	for i, r := range nonErrResults {
		resolvedResultTypes[i] = substituteTypeParams(r.TypeExpr, tpSub)
	}

	needsReflect := false
	if !useTestify {
		for _, rt := range resolvedResultTypes {
			if !isSimpleComparableType(rt) {
				needsReflect = true
				break
			}
		}
	}

	imports = []string{"testing"}
	if needsReflect {
		imports = append(imports, "reflect")
	}
	if useTestify {
		imports = append(imports, "github.com/stretchr/testify/require")
	}

	// Reserve standard table struct field names to avoid collisions.
	usedFields := map[string]bool{"name": true}
	if fn.HasError {
		usedFields["wantErr"] = true
	}

	wantNames := make([]string, len(nonErrResults))
	for i := range nonErrResults {
		wn := "want"
		if i > 0 {
			wn = fmt.Sprintf("want%d", i)
		}
		wantNames[i] = uniqueParamName(wn, usedFields)
	}

	type structFieldDecl struct {
		name string
		typ  string
	}
	var fields []structFieldDecl
	fields = append(fields, structFieldDecl{name: "name", typ: "string"})

	recvField := ""
	recvDefaultInit := ""
	if fn.RecvBase != "" {
		baseRecv := fn.RecvName
		if baseRecv == "" || baseRecv == "_" {
			baseRecv = "recv"
		}
		recvField = uniqueParamName(baseRecv, usedFields)
		recvTyp := fn.RecvType
		if recvTyp == "" {
			recvTyp = fn.RecvBase
			if fn.RecvPointer {
				recvTyp = "*" + recvTyp
			}
		}
		recvTyp = substituteTypeParams(recvTyp, tpSub)
		fields = append(fields, structFieldDecl{name: recvField, typ: recvTyp})
		if fn.RecvPointer && len(fn.RecvTypeParams) > 0 {
			bareRecv := strings.TrimPrefix(strings.TrimSpace(recvTyp), "*")
			if fn.RecvNonStruct {
				recvDefaultInit = "new(" + bareRecv + ")"
			} else {
				recvDefaultInit = "&" + bareRecv + "{}"
			}
		}
	}

	var callArgs []string
	for i, p := range fn.Params {
		pName := p.Name
		if pName == "" || pName == "_" {
			pName = fmt.Sprintf("arg%d", i)
		}
		pName = uniqueParamName(pName, usedFields)

		fieldType := p.TypeExpr
		argExpr := "tt." + pName
		if strings.HasPrefix(fieldType, "...") {
			fieldType = "[]" + strings.TrimPrefix(fieldType, "...")
			argExpr += "..."
		}
		fieldType = substituteTypeParams(fieldType, tpSub)
		fields = append(fields, structFieldDecl{name: pName, typ: fieldType})
		callArgs = append(callArgs, argExpr)
	}

	for i := range nonErrResults {
		fields = append(fields, structFieldDecl{name: wantNames[i], typ: resolvedResultTypes[i]})
	}
	if fn.HasError {
		fields = append(fields, structFieldDecl{name: "wantErr", typ: "bool"})
	}

	callTarget := fn.Name
	if recvField != "" {
		callTarget = "tt." + recvField + "." + fn.Name
	} else if len(fn.TypeParams) > 0 {
		typeArgs := make([]string, len(fn.TypeParams))
		for i, tp := range fn.TypeParams {
			typeArgs[i] = tpSub[tp.Name]
		}
		callTarget = fmt.Sprintf("%s[%s]", fn.Name, strings.Join(typeArgs, ", "))
	}
	callExpr := fmt.Sprintf("%s(%s)", callTarget, strings.Join(callArgs, ", "))

	var fnBuf strings.Builder
	fmt.Fprintf(&fnBuf, "func %s(t *testing.T) {\n", testFuncName)
	if len(todoParams) > 0 {
		fmt.Fprintf(&fnBuf, "\t// TODO: replace placeholder type argument(s) (%s) with concrete type(s) satisfying their constraints.\n", strings.Join(todoParams, ", "))
	}
	fnBuf.WriteString("\ttests := []struct {\n")
	for _, f := range fields {
		fmt.Fprintf(&fnBuf, "\t\t%s %s\n", f.name, f.typ)
	}
	fnBuf.WriteString("\t}{\n")
	fnBuf.WriteString("\t\t{\n\t\t\tname: \"default\",\n")
	if recvDefaultInit != "" {
		fmt.Fprintf(&fnBuf, "\t\t\t%s: %s,\n", recvField, recvDefaultInit)
	}
	fnBuf.WriteString("\t\t},\n")
	fnBuf.WriteString("\t}\n")
	fnBuf.WriteString("\tfor _, tt := range tests {\n")
	fnBuf.WriteString("\t\tt.Run(tt.name, func(t *testing.T) {\n")

	gotNames := make([]string, len(nonErrResults))
	for i := range nonErrResults {
		if i == 0 {
			gotNames[i] = "got"
		} else {
			gotNames[i] = fmt.Sprintf("got%d", i)
		}
	}

	var lhs []string
	lhs = append(lhs, gotNames...)
	if fn.HasError {
		lhs = append(lhs, "err")
	}

	if len(lhs) == 0 {
		fmt.Fprintf(&fnBuf, "\t\t\t%s\n", callExpr)
	} else {
		fmt.Fprintf(&fnBuf, "\t\t\t%s := %s\n", strings.Join(lhs, ", "), callExpr)
	}

	if fn.HasError {
		if useTestify {
			fnBuf.WriteString("\t\t\tif tt.wantErr {\n")
			fnBuf.WriteString("\t\t\t\trequire.Error(t, err)\n")
			fnBuf.WriteString("\t\t\t\treturn\n")
			fnBuf.WriteString("\t\t\t}\n")
			fnBuf.WriteString("\t\t\trequire.NoError(t, err)\n")
		} else {
			fmt.Fprintf(&fnBuf, "\t\t\tif (err != nil) != tt.wantErr {\n")
			fmt.Fprintf(&fnBuf, "\t\t\t\tt.Fatalf(\"%s() error = %%v, wantErr %%v\", err, tt.wantErr)\n", fn.Name)
			fnBuf.WriteString("\t\t\t}\n")
			if len(nonErrResults) > 0 {
				fnBuf.WriteString("\t\t\tif tt.wantErr {\n\t\t\t\treturn\n\t\t\t}\n")
			}
		}
	}

	for i := range nonErrResults {
		gn := gotNames[i]
		wn := wantNames[i]
		if useTestify {
			fmt.Fprintf(&fnBuf, "\t\t\trequire.Equal(t, tt.%s, %s)\n", wn, gn)
		} else if isSimpleComparableType(resolvedResultTypes[i]) {
			fmt.Fprintf(&fnBuf, "\t\t\tif %s != tt.%s {\n", gn, wn)
			fmt.Fprintf(&fnBuf, "\t\t\t\tt.Errorf(\"%s() = %%v, want %%v\", %s, tt.%s)\n", fn.Name, gn, wn)
			fnBuf.WriteString("\t\t\t}\n")
		} else {
			fmt.Fprintf(&fnBuf, "\t\t\tif !reflect.DeepEqual(%s, tt.%s) {\n", gn, wn)
			fmt.Fprintf(&fnBuf, "\t\t\t\tt.Errorf(\"%s() = %%v, want %%v\", %s, tt.%s)\n", fn.Name, gn, wn)
			fnBuf.WriteString("\t\t\t}\n")
		}
	}

	fnBuf.WriteString("\t\t})\n")
	fnBuf.WriteString("\t}\n")
	fnBuf.WriteString("}\n")

	if strings.TrimSpace(pkgName) == "" {
		return formatGoSnippet(fnBuf.String()), testFuncName, imports
	}

	var fileBuf strings.Builder
	fmt.Fprintf(&fileBuf, "package %s\n\n", strings.TrimSpace(pkgName))
	writeImportBlock(&fileBuf, imports)
	fileBuf.WriteByte('\n')
	fileBuf.WriteString(fnBuf.String())

	formatted, err := format.Source([]byte(fileBuf.String()))
	if err != nil {
		return fileBuf.String(), testFuncName, imports
	}
	return string(formatted), testFuncName, imports
}

func buildTestFuncName(recvBase, funcName string) string {
	target := funcName
	if recvBase != "" {
		target = recvBase + "_" + funcName
	}
	if target == "" {
		return "Test"
	}
	runes := []rune(target)
	if unicode.IsUpper(runes[0]) {
		return "Test" + target
	}
	return "Test_" + target
}

func isSimpleComparableType(typeExpr string) bool {
	t := strings.TrimSpace(typeExpr)
	if t == "" {
		return false
	}
	if strings.HasPrefix(t, "*") {
		return false
	}
	switch t {
	case "bool", "string",
		"int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
		"byte", "rune",
		"float32", "float64",
		"complex64", "complex128":
		return true
	default:
		return false
	}
}

func inferTypeParamSubstitutions(params []FuncTypeParam) (sub map[string]string, todoParams []string) {
	if len(params) == 0 {
		return nil, nil
	}
	allNames := make(map[string]bool, len(params))
	for _, tp := range params {
		if tp.Name != "" {
			allNames[tp.Name] = true
		}
	}
	sub = make(map[string]string, len(params))
	pending := make([]FuncTypeParam, 0, len(params))

	for _, tp := range params {
		if tp.Name == "" {
			continue
		}
		if _, exists := sub[tp.Name]; exists {
			continue
		}
		concrete, needsTodo, deferred := inferConstraintConcreteType(tp.Constraint, sub, allNames)
		if deferred {
			pending = append(pending, tp)
			continue
		}
		sub[tp.Name] = concrete
		if needsTodo {
			todoParams = append(todoParams, tp.Name)
		}
	}

	// Second pass for constraints referencing sibling type params (e.g. [S ~[]E, E any]).
	for pass := 0; pass < len(pending)+1 && len(pending) > 0; pass++ {
		var nextPending []FuncTypeParam
		progressed := false
		for _, tp := range pending {
			concrete, needsTodo, deferred := inferConstraintConcreteType(tp.Constraint, sub, allNames)
			if deferred {
				nextPending = append(nextPending, tp)
				continue
			}
			sub[tp.Name] = concrete
			if needsTodo {
				todoParams = append(todoParams, tp.Name)
			}
			progressed = true
		}
		pending = nextPending
		if !progressed {
			break
		}
	}
	for _, tp := range pending {
		sub[tp.Name] = "any"
		todoParams = append(todoParams, tp.Name)
	}
	return sub, todoParams
}

func inferConstraintConcreteType(constraint string, resolved map[string]string, allParams map[string]bool) (concrete string, needsTodo bool, deferred bool) {
	c := strings.TrimSpace(constraint)
	if c == "" || c == "any" || c == "comparable" {
		return "int", false, false
	}
	expr, err := parser.ParseExpr(c)
	if err != nil || expr == nil {
		// Fall back to parsing as an interface constraint element.
		fset := token.NewFileSet()
		if f, _ := parser.ParseFile(fset, "", "package p\ntype _ interface { "+c+" }\n", parser.SkipObjectResolution); f != nil {
			if gd, ok := f.Decls[0].(*ast.GenDecl); ok && len(gd.Specs) > 0 {
				if ts, ok := gd.Specs[0].(*ast.TypeSpec); ok {
					if it, ok := ts.Type.(*ast.InterfaceType); ok && it.Methods != nil && len(it.Methods.List) == 1 && len(it.Methods.List[0].Names) == 0 {
						expr = it.Methods.List[0].Type
					}
				}
			}
		}
	}
	if expr == nil {
		return "any", true, false
	}
	return inferConstraintExpr(expr, c, resolved, allParams)
}

func inferConstraintExpr(expr ast.Expr, raw string, resolved map[string]string, allParams map[string]bool) (string, bool, bool) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return inferConstraintExpr(e.X, strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(raw), "("), ")")), resolved, allParams)
	case *ast.UnaryExpr:
		if e.Op == token.TILDE {
			innerRaw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "~"))
			return inferConstraintExpr(e.X, innerRaw, resolved, allParams)
		}
	case *ast.BinaryExpr:
		if e.Op == token.OR {
			var terms []ast.Expr
			var flatten func(ast.Expr)
			flatten = func(x ast.Expr) {
				if bin, ok := x.(*ast.BinaryExpr); ok && bin.Op == token.OR {
					flatten(bin.X)
					flatten(bin.Y)
					return
				}
				terms = append(terms, x)
			}
			flatten(e)
			anyDeferred := false
			for _, term := range terms {
				termRaw := formatExprString(term)
				c, todo, def := inferConstraintExpr(term, termRaw, resolved, allParams)
				if def {
					anyDeferred = true
					continue
				}
				if !todo && c != "" {
					return c, false, false
				}
			}
			if anyDeferred {
				return "", false, true
			}
			return "any", true, false
		}
	case *ast.Ident:
		switch e.Name {
		case "any", "comparable":
			return "int", false, false
		case "bool", "string",
			"int", "int8", "int16", "int32", "int64",
			"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
			"byte", "rune",
			"float32", "float64",
			"complex64", "complex128",
			"error":
			return e.Name, false, false
		default:
			if sub, ok := resolved[e.Name]; ok {
				return sub, false, false
			}
			if allParams[e.Name] {
				return "", false, true
			}
			return "any", true, false
		}
	case *ast.SelectorExpr:
		if pkg, ok := e.X.(*ast.Ident); ok {
			switch pkg.Name + "." + e.Sel.Name {
			case "cmp.Ordered", "constraints.Ordered", "constraints.Signed", "constraints.Integer":
				return "int", false, false
			case "constraints.Unsigned":
				return "uint", false, false
			case "constraints.Float":
				return "float64", false, false
			case "constraints.Complex":
				return "complex128", false, false
			}
		}
		return "any", true, false
	case *ast.InterfaceType:
		if e.Methods == nil || len(e.Methods.List) == 0 {
			return "int", false, false
		}
		for _, field := range e.Methods.List {
			if len(field.Names) > 0 {
				return "any", true, false
			}
		}
		anyDeferred := false
		for _, field := range e.Methods.List {
			c, todo, def := inferConstraintExpr(field.Type, formatExprString(field.Type), resolved, allParams)
			if def {
				anyDeferred = true
				continue
			}
			if !todo && c != "" {
				return c, false, false
			}
		}
		if anyDeferred {
			return "", false, true
		}
		return "any", true, false
	case *ast.ArrayType, *ast.MapType, *ast.StarExpr, *ast.ChanType, *ast.FuncType, *ast.StructType:
		refs := make(map[string]bool)
		collectTypeExprIdents(e, refs)
		for name := range refs {
			if allParams[name] {
				if _, ok := resolved[name]; !ok {
					return "", false, true
				}
			}
		}
		tStr := strings.TrimSpace(raw)
		if tStr == "" {
			tStr = formatExprString(e)
		}
		tStr = strings.TrimSpace(strings.TrimPrefix(tStr, "~"))
		return substituteTypeParams(tStr, resolved), false, false
	}
	return "any", true, false
}

func formatExprString(expr ast.Expr) string {
	if expr == nil {
		return ""
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, token.NewFileSet(), expr); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

func substituteTypeParams(typeExpr string, tpSub map[string]string) string {
	if len(tpSub) == 0 || strings.TrimSpace(typeExpr) == "" {
		return typeExpr
	}
	prefix := ""
	inner := typeExpr
	if strings.HasPrefix(strings.TrimSpace(inner), "...") {
		idx := strings.Index(inner, "...")
		prefix = inner[:idx+3]
		inner = inner[idx+3:]
	}

	const header = "package p\ntype _ "
	full := header + inner + "\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", full, parser.SkipObjectResolution)
	if err != nil || f == nil || len(f.Decls) == 0 {
		return typeExpr
	}
	gd, ok := f.Decls[0].(*ast.GenDecl)
	if !ok || len(gd.Specs) == 0 {
		return typeExpr
	}
	ts, ok := gd.Specs[0].(*ast.TypeSpec)
	if !ok || ts.Type == nil {
		return typeExpr
	}

	type textEdit struct {
		start int
		end   int
		text  string
	}
	baseOff := len(header)
	var edits []textEdit

	var walk func(ast.Expr)
	walk = func(expr ast.Expr) {
		if expr == nil {
			return
		}
		switch e := expr.(type) {
		case *ast.Ident:
			if repl, ok := tpSub[e.Name]; ok {
				s := fset.Position(e.Pos()).Offset - baseOff
				en := fset.Position(e.End()).Offset - baseOff
				if s >= 0 && en >= s && en <= len(inner) {
					edits = append(edits, textEdit{start: s, end: en, text: repl})
				}
			}
		case *ast.SelectorExpr:
			// Package qualifier and selected symbol are never type parameters.
		case *ast.StarExpr:
			walk(e.X)
		case *ast.ParenExpr:
			walk(e.X)
		case *ast.Ellipsis:
			walk(e.Elt)
		case *ast.ArrayType:
			walk(e.Elt)
		case *ast.MapType:
			walk(e.Key)
			walk(e.Value)
		case *ast.ChanType:
			walk(e.Value)
		case *ast.IndexExpr:
			walk(e.X)
			walk(e.Index)
		case *ast.IndexListExpr:
			walk(e.X)
			for _, idx := range e.Indices {
				walk(idx)
			}
		case *ast.FuncType:
			if e.Params != nil {
				for _, field := range e.Params.List {
					walk(field.Type)
				}
			}
			if e.Results != nil {
				for _, field := range e.Results.List {
					walk(field.Type)
				}
			}
		case *ast.StructType:
			if e.Fields != nil {
				for _, field := range e.Fields.List {
					walk(field.Type)
				}
			}
		case *ast.InterfaceType:
			if e.Methods != nil {
				for _, field := range e.Methods.List {
					walk(field.Type)
				}
			}
		case *ast.UnaryExpr:
			walk(e.X)
		case *ast.BinaryExpr:
			walk(e.X)
			walk(e.Y)
		}
	}
	walk(ts.Type)

	if len(edits) == 0 {
		return typeExpr
	}
	slices.SortFunc(edits, func(a, b textEdit) int {
		if a.start != b.start {
			return b.start - a.start
		}
		return b.end - a.end
	})
	buf := []byte(inner)
	for _, e := range edits {
		var next bytes.Buffer
		next.Write(buf[:e.start])
		next.WriteString(e.text)
		next.Write(buf[e.end:])
		buf = next.Bytes()
	}
	return prefix + string(buf)
}

func writeImportBlock(buf *strings.Builder, imports []string) {
	if len(imports) == 0 {
		return
	}
	if len(imports) == 1 {
		fmt.Fprintf(buf, "import %q\n", imports[0])
		return
	}
	var stdlib, thirdParty []string
	for _, imp := range imports {
		if strings.Contains(imp, ".") {
			thirdParty = append(thirdParty, imp)
		} else {
			stdlib = append(stdlib, imp)
		}
	}
	buf.WriteString("import (\n")
	for _, imp := range stdlib {
		fmt.Fprintf(buf, "\t%q\n", imp)
	}
	if len(stdlib) > 0 && len(thirdParty) > 0 {
		buf.WriteByte('\n')
	}
	for _, imp := range thirdParty {
		fmt.Fprintf(buf, "\t%q\n", imp)
	}
	buf.WriteString(")\n")
}

// ApplyStructTags adds or updates struct tags on all exported non-embedded fields
// of the target struct info, preserving unrelated tags and comments, and formats
// the resulting Go source with go/format.Source.
func ApplyStructTags(src []byte, info StructInfo, opts StructTagOptions) ([]byte, error) {
	keys := normalizeTagKeys(opts.Keys)
	if len(keys) == 0 {
		out := make([]byte, len(src))
		copy(out, src)
		return out, nil
	}
	caseStyle := normalizeCaseStyle(opts.CaseStyle)

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse source for struct tags: %w", err)
	}

	targetStruct := findMatchingStructType(fset, f, info)
	if targetStruct == nil || targetStruct.Fields == nil {
		return nil, fmt.Errorf("struct %q not found", info.Name)
	}

	type byteEdit struct {
		start int
		end   int
		text  string
	}
	var edits []byteEdit

	for _, field := range targetStruct.Fields.List {
		// Skip embedded fields.
		if len(field.Names) == 0 {
			continue
		}

		// Single-name field (common case).
		if len(field.Names) == 1 {
			name := field.Names[0].Name
			if !ast.IsExported(name) {
				continue
			}
			newTag, changed := buildUpdatedFieldTag(name, field.Tag, keys, caseStyle, opts)
			if !changed {
				continue
			}
			if field.Tag != nil {
				edits = append(edits, byteEdit{
					start: fset.Position(field.Tag.Pos()).Offset,
					end:   fset.Position(field.Tag.End()).Offset,
					text:  newTag,
				})
			} else {
				typeEnd := fset.Position(field.Type.End()).Offset
				edits = append(edits, byteEdit{
					start: typeEnd,
					end:   typeEnd,
					text:  " " + newTag,
				})
			}
			continue
		}

		// Multi-name field (e.g. `FirstName, LastName string`): expand into individual
		// tagged lines if any field is exported so every field gets its own tag.
		hasExported := false
		for _, id := range field.Names {
			if ast.IsExported(id.Name) {
				hasExported = true
				break
			}
		}
		if !hasExported {
			continue
		}

		typeExpr := sliceNode(fset, src, field.Type)
		var lines []string
		anyChanged := false
		for _, id := range field.Names {
			if !ast.IsExported(id.Name) {
				line := id.Name + " " + typeExpr
				if field.Tag != nil {
					line += " " + field.Tag.Value
				}
				lines = append(lines, line)
				continue
			}
			newTag, changed := buildUpdatedFieldTag(id.Name, field.Tag, keys, caseStyle, opts)
			if changed {
				anyChanged = true
			}
			if newTag != "" {
				lines = append(lines, id.Name+" "+typeExpr+" "+newTag)
			} else {
				lines = append(lines, id.Name+" "+typeExpr)
			}
		}
		if !anyChanged {
			continue
		}
		fieldStart := fset.Position(field.Pos()).Offset
		fieldEnd := fset.Position(field.End()).Offset
		edits = append(edits, byteEdit{
			start: fieldStart,
			end:   fieldEnd,
			text:  strings.Join(lines, "\n"),
		})
	}

	if len(edits) == 0 {
		formatted, fmtErr := format.Source(src)
		if fmtErr != nil {
			out := make([]byte, len(src))
			copy(out, src)
			return out, nil
		}
		return formatted, nil
	}

	// Apply edits in descending byte-offset order.
	slices.SortFunc(edits, func(a, b byteEdit) int {
		if a.start != b.start {
			return b.start - a.start
		}
		return b.end - a.end
	})

	buf := make([]byte, len(src))
	copy(buf, src)
	for _, e := range edits {
		var next bytes.Buffer
		next.Grow(len(buf) - (e.end - e.start) + len(e.text))
		next.Write(buf[:e.start])
		next.WriteString(e.text)
		next.Write(buf[e.end:])
		buf = next.Bytes()
	}

	formatted, err := format.Source(buf)
	if err != nil {
		return nil, fmt.Errorf("format struct tags output: %w", err)
	}
	return formatted, nil
}

func findMatchingStructType(fset *token.FileSet, f *ast.File, info StructInfo) *ast.StructType {
	var fallback *ast.StructType
	var exact *ast.StructType

	ast.Inspect(f, func(n ast.Node) bool {
		if exact != nil {
			return false
		}
		gd, ok := n.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			return true
		}
		gdStart := fset.Position(gd.Pos()).Offset
		grouped := gd.Lparen.IsValid()
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name == nil || ts.Name.Name != info.Name || ts.Assign.IsValid() {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			specStart := gdStart
			if grouped {
				specStart = fset.Position(ts.Pos()).Offset
			}
			if info.StartOffset > 0 && specStart == info.StartOffset {
				exact = st
				return false
			}
			if fallback == nil {
				fallback = st
			}
		}
		return true
	})

	if exact != nil {
		return exact
	}
	return fallback
}

func normalizeTagKeys(keys []string) []string {
	seen := make(map[string]bool, len(keys))
	var out []string
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

func normalizeCaseStyle(style string) string {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "camel", "camelcase":
		return "camel"
	case "pascal", "pascalcase":
		return "pascal"
	case "kebab", "kebab-case", "kebabcase":
		return "kebab"
	default:
		return "snake"
	}
}

func buildUpdatedFieldTag(fieldName string, existing *ast.BasicLit, keys []string, caseStyle string, opts StructTagOptions) (string, bool) {
	var entries []structTagEntry
	oldRaw := ""
	if existing != nil {
		oldRaw = existing.Value
		unquoted, err := strconv.Unquote(oldRaw)
		if err == nil {
			entries = parseStructTagEntries(unquoted)
		}
	}

	indexByKey := make(map[string]int, len(entries))
	for i, e := range entries {
		if _, exists := indexByKey[e.Key]; !exists {
			indexByKey[e.Key] = i
		}
	}

	changed := false
	for _, key := range keys {
		val := formatTagValueForKey(key, fieldName, caseStyle, opts)
		if idx, exists := indexByKey[key]; exists {
			if !opts.Overwrite {
				continue
			}
			if entries[idx].Value != val {
				entries[idx].Value = val
				changed = true
			}
			continue
		}
		indexByKey[key] = len(entries)
		entries = append(entries, structTagEntry{Key: key, Value: val})
		changed = true
	}

	if !changed {
		return oldRaw, false
	}
	return formatStructTagEntries(entries), true
}

func formatTagValueForKey(key, fieldName, caseStyle string, opts StructTagOptions) string {
	cased := ConvertCase(fieldName, caseStyle)
	switch key {
	case "json":
		val := cased
		if opts.OmitEmpty {
			val += ",omitempty"
		}
		if opts.OmitZero {
			val += ",omitzero"
		}
		return val
	case "gorm":
		return "column:" + cased
	case "validate":
		return "required"
	case "db":
		return cased
	default:
		if opts.OmitEmpty {
			return cased + ",omitempty"
		}
		return cased
	}
}

type structTagEntry struct {
	Key   string
	Value string
}

// parseStructTagEntries parses a Go struct tag string (without outer backticks)
// following reflect.StructTag rules while preserving exact key order.
func parseStructTagEntries(tag string) []structTagEntry {
	var out []structTagEntry
	for tag != "" {
		// Skip leading spaces.
		i := 0
		for i < len(tag) && tag[i] == ' ' {
			i++
		}
		tag = tag[i:]
		if tag == "" {
			break
		}

		// Scan key up to ':'.
		i = 0
		for i < len(tag) && tag[i] > ' ' && tag[i] != ':' && tag[i] != '"' && tag[i] != 0x7f {
			i++
		}
		if i == 0 || i+1 >= len(tag) || tag[i] != ':' || tag[i+1] != '"' {
			break
		}
		key := tag[:i]
		tag = tag[i+1:]

		// Scan quoted value.
		i = 1
		for i < len(tag) && tag[i] != '"' {
			if tag[i] == '\\' {
				i++
			}
			i++
		}
		if i >= len(tag) {
			break
		}
		qvalue := tag[:i+1]
		tag = tag[i+1:]

		val, err := strconv.Unquote(qvalue)
		if err != nil {
			break
		}
		out = append(out, structTagEntry{Key: key, Value: val})
	}
	return out
}

func formatStructTagEntries(entries []structTagEntry) string {
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, e.Key+":"+strconv.Quote(e.Value))
	}
	joined := strings.Join(parts, " ")
	if strings.ContainsRune(joined, '`') {
		return strconv.Quote(joined)
	}
	return "`" + joined + "`"
}

// DetectGoModVersion walks upward from dir looking for go.mod and parses its
// `go <major>.<minor>[.<patch>]` directive. Returns (0, 0) if not found.
func DetectGoModVersion(dir string) (major, minor int) {
	if strings.TrimSpace(dir) == "" {
		return 0, 0
	}
	cur, err := filepath.Abs(dir)
	if err != nil {
		cur = dir
	}
	if st, err := os.Stat(cur); err == nil && !st.IsDir() {
		cur = filepath.Dir(cur)
	}

	for {
		modPath := filepath.Join(cur, "go.mod")
		if data, err := os.ReadFile(modPath); err == nil {
			return parseGoModVersionBytes(data)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return 0, 0
		}
		cur = parent
	}
}

func parseGoModVersionBytes(data []byte) (int, int) {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if !strings.HasPrefix(line, "go ") && !strings.HasPrefix(line, "go\t") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "go" {
			continue
		}
		ver := strings.TrimPrefix(fields[1], "go")
		parts := strings.Split(ver, ".")
		if len(parts) < 2 {
			continue
		}
		maj, err1 := strconv.Atoi(parts[0])
		min, err2 := strconv.Atoi(parts[1])
		if err1 == nil && err2 == nil && maj > 0 && min >= 0 {
			return maj, min
		}
	}
	return 0, 0
}

// BuildInterfaceAssertionLine builds a canonical Go compile-time interface
// satisfaction check line: `var _ <ifaceExpr> = (*<structName>)(nil)`.
func BuildInterfaceAssertionLine(structName, ifaceExpr string) string {
	structName = strings.TrimPrefix(strings.TrimSpace(structName), "*")
	ifaceExpr = strings.TrimSpace(ifaceExpr)
	return fmt.Sprintf("var _ %s = (*%s)(nil)", ifaceExpr, structName)
}

// InterfaceFileSource holds a single Go source file contributing to interface
// resolution (typically all same-package files in the interface's directory).
type InterfaceFileSource struct {
	Path string
	Src  []byte
}

// InterfaceExtractOptions configures cross-file, cross-package, and embedded
// interface method extraction.
type InterfaceExtractOptions struct {
	// QualifyPkg, if non-empty, qualifies unqualified non-predeclared type
	// identifiers in extracted method signatures with `<QualifyPkg>.`.
	QualifyPkg string
	// TargetSelfImportPath, if non-empty, strips package qualifiers that refer
	// back to the target struct's own package import path.
	TargetSelfImportPath string
	// TargetImports maps import path -> local package alias already imported in
	// the target file (used to align package qualifiers).
	TargetImports map[string]string
	// ResolveQualifiedEmbedded optionally resolves a qualified embedded interface
	// (e.g. `io.Reader`), returning its extracted methods and per-method import
	// requirements.
	ResolveQualifiedEmbedded func(importPath, pkgName, ifaceName string) InterfaceExtractResult
}

// InterfaceExtractResult holds extracted interface method signatures together
// with per-method import requirements.
type InterfaceExtractResult struct {
	Methods        []InterfaceMethodSig
	UsedSelfPkg    bool
	MethodUsedSelf map[string]bool     // method name -> true if it references QualifyPkg
	MethodImports  map[string][]string // method name -> external import paths referenced by that method
}

// ExtractInterfaceMethods parses ifaceSrc and extracts all method signatures
// belonging to interface ifaceName (including methods inherited from same-file
// embedded interfaces).
func ExtractInterfaceMethods(ifaceSrc []byte, ifaceName string) []InterfaceMethodSig {
	if len(ifaceSrc) == 0 || strings.TrimSpace(ifaceName) == "" {
		return nil
	}
	res := ExtractInterfaceMethodsFromFiles(
		[]InterfaceFileSource{{Src: ifaceSrc}},
		ifaceName,
		InterfaceExtractOptions{},
	)
	return res.Methods
}

// ExtractInterfaceMethodsFromFiles parses one or more Go source files belonging
// to the interface's package, expands same-file, cross-file, and (when a
// resolver is provided) qualified embedded interfaces, and optionally qualifies
// unqualified non-predeclared types with opts.QualifyPkg.
func ExtractInterfaceMethodsFromFiles(files []InterfaceFileSource, ifaceName string, opts InterfaceExtractOptions) InterfaceExtractResult {
	var result InterfaceExtractResult
	ifaceName = strings.TrimSpace(ifaceName)
	if len(files) == 0 || ifaceName == "" {
		return result
	}

	type parsedIfaceFile struct {
		fset    *token.FileSet
		src     []byte
		imports map[string]string // local qualifier -> import path
	}
	type ifaceDecl struct {
		file       *parsedIfaceFile
		ifaceType  *ast.InterfaceType
		typeParams map[string]bool
	}
	type aliasDecl struct {
		file *parsedIfaceFile
		expr ast.Expr
	}

	ifaces := make(map[string]ifaceDecl)
	aliases := make(map[string]aliasDecl)

	for _, fs := range files {
		if len(fs.Src) == 0 {
			continue
		}
		fset := token.NewFileSet()
		f, _ := parser.ParseFile(fset, fs.Path, fs.Src, parser.SkipObjectResolution)
		if f == nil {
			continue
		}
		pf := &parsedIfaceFile{
			fset:    fset,
			src:     fs.Src,
			imports: parseASTFileImportMap(f),
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil {
					continue
				}
				if it, ok := ts.Type.(*ast.InterfaceType); ok {
					if _, exists := ifaces[ts.Name.Name]; !exists {
						tpSet := make(map[string]bool)
						if ts.TypeParams != nil {
							for _, field := range ts.TypeParams.List {
								for _, id := range field.Names {
									if id != nil && id.Name != "" && id.Name != "_" {
										tpSet[id.Name] = true
									}
								}
							}
						}
						ifaces[ts.Name.Name] = ifaceDecl{
							file:       pf,
							ifaceType:  it,
							typeParams: tpSet,
						}
					}
					continue
				}
				if ts.Assign.IsValid() && ts.Type != nil {
					if _, exists := aliases[ts.Name.Name]; !exists {
						aliases[ts.Name.Name] = aliasDecl{file: pf, expr: ts.Type}
					}
				}
			}
		}
	}

	visited := make(map[string]bool)
	seenMethods := make(map[string]bool)
	result.MethodUsedSelf = make(map[string]bool)
	result.MethodImports = make(map[string][]string)

	var resolveEmbeddedExpr func(pf *parsedIfaceFile, expr ast.Expr)
	var collect func(name string, decl ifaceDecl)

	resolveEmbeddedExpr = func(pf *parsedIfaceFile, expr ast.Expr) {
		for expr != nil {
			switch e := expr.(type) {
			case *ast.ParenExpr:
				expr = e.X
			case *ast.IndexExpr:
				expr = e.X
			case *ast.IndexListExpr:
				expr = e.X
			default:
				goto doneUnwrap
			}
		}
	doneUnwrap:
		switch e := expr.(type) {
		case *ast.Ident:
			if embedded, exists := ifaces[e.Name]; exists {
				collect(e.Name, embedded)
			} else if al, exists := aliases[e.Name]; exists && !visited["alias:"+e.Name] {
				visited["alias:"+e.Name] = true
				resolveEmbeddedExpr(al.file, al.expr)
			}
		case *ast.SelectorExpr:
			if opts.ResolveQualifiedEmbedded == nil || pf == nil {
				return
			}
			pkgId, ok := e.X.(*ast.Ident)
			if !ok || pkgId.Name == "" || e.Sel == nil || e.Sel.Name == "" {
				return
			}
			impPath := pf.imports[pkgId.Name]
			if impPath == "" {
				return
			}
			key := "ext:" + impPath + "." + e.Sel.Name
			if visited[key] {
				return
			}
			visited[key] = true
			extRes := opts.ResolveQualifiedEmbedded(impPath, pkgId.Name, e.Sel.Name)
			for _, m := range extRes.Methods {
				if m.Name == "" || seenMethods[m.Name] {
					continue
				}
				seenMethods[m.Name] = true
				result.Methods = append(result.Methods, m)
				if imps := extRes.MethodImports[m.Name]; len(imps) > 0 {
					result.MethodImports[m.Name] = append(result.MethodImports[m.Name], imps...)
				}
			}
		}
	}

	collect = func(name string, decl ifaceDecl) {
		if decl.ifaceType == nil || decl.ifaceType.Methods == nil || visited[name] {
			return
		}
		visited[name] = true
		for _, field := range decl.ifaceType.Methods.List {
			if len(field.Names) == 0 {
				resolveEmbeddedExpr(decl.file, field.Type)
				continue
			}
			ft, ok := field.Type.(*ast.FuncType)
			if !ok {
				continue
			}
			usedSelf := false
			impSet := make(map[string]bool)
			params := extractQualifiedFieldListInner(decl.file.fset, decl.file.src, ft.Params, decl.file.imports, decl.typeParams, opts, &usedSelf, impSet)
			results := extractQualifiedResultsText(decl.file.fset, decl.file.src, ft.Results, decl.file.imports, decl.typeParams, opts, &usedSelf, impSet)

			var methodImps []string
			for imp := range impSet {
				methodImps = append(methodImps, imp)
			}
			slices.Sort(methodImps)

			for _, mname := range field.Names {
				if mname == nil || mname.Name == "" || seenMethods[mname.Name] {
					continue
				}
				seenMethods[mname.Name] = true
				result.Methods = append(result.Methods, InterfaceMethodSig{
					Name:    mname.Name,
					Params:  params,
					Results: results,
				})
				if usedSelf {
					result.UsedSelfPkg = true
					result.MethodUsedSelf[mname.Name] = true
				}
				if len(methodImps) > 0 {
					result.MethodImports[mname.Name] = slices.Clone(methodImps)
				}
			}
		}
	}

	if target, ok := ifaces[ifaceName]; ok {
		collect(ifaceName, target)
	} else if al, ok := aliases[ifaceName]; ok {
		visited["alias:"+ifaceName] = true
		resolveEmbeddedExpr(al.file, al.expr)
	}
	return result
}

func parseASTFileImportMap(f *ast.File) map[string]string {
	out := make(map[string]string, len(f.Imports))
	for _, imp := range f.Imports {
		if imp.Path == nil {
			continue
		}
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || impPath == "" {
			continue
		}
		localName := ""
		if imp.Name != nil {
			if imp.Name.Name == "_" || imp.Name.Name == "." {
				continue
			}
			localName = imp.Name.Name
		} else {
			localName = DefaultImportPkgName(impPath)
		}
		if localName != "" {
			out[localName] = impPath
		}
	}
	return out
}

// DefaultImportPkgName derives the conventional Go package identifier from an
// import path (e.g. "net/http" -> "http", "github.com/foo/bar/v2" -> "bar",
// "gopkg.in/yaml.v3" -> "yaml").
func DefaultImportPkgName(importPath string) string {
	p := strings.Trim(strings.TrimSpace(importPath), "/")
	if p == "" {
		return ""
	}
	segs := strings.Split(p, "/")
	last := segs[len(segs)-1]
	if isMajorVersionSegment(last) && len(segs) >= 2 {
		last = segs[len(segs)-2]
	}
	if dot := strings.LastIndexByte(last, '.'); dot > 0 && isMajorVersionSegment(last[dot+1:]) {
		last = last[:dot]
	}
	return last
}

func isMajorVersionSegment(seg string) bool {
	if len(seg) < 2 || seg[0] != 'v' {
		return false
	}
	for i := 1; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func extractQualifiedFieldListInner(
	fset *token.FileSet,
	src []byte,
	fl *ast.FieldList,
	fileImports map[string]string,
	typeParams map[string]bool,
	opts InterfaceExtractOptions,
	usedSelf *bool,
	impSet map[string]bool,
) string {
	if fl == nil || len(fl.List) == 0 {
		return ""
	}
	start, end := -1, -1
	if fl.Opening.IsValid() && fl.Closing.IsValid() {
		start = fset.Position(fl.Opening).Offset + 1
		end = fset.Position(fl.Closing).Offset
	} else if fl.Pos().IsValid() && fl.End().IsValid() {
		start = fset.Position(fl.Pos()).Offset
		end = fset.Position(fl.End()).Offset
	}
	if start < 0 || end < start || end > len(src) {
		return ""
	}
	return strings.TrimSpace(applyTypeQualificationToFieldList(fset, src, start, end, fl, fileImports, typeParams, opts, usedSelf, impSet))
}

func extractQualifiedResultsText(
	fset *token.FileSet,
	src []byte,
	fl *ast.FieldList,
	fileImports map[string]string,
	typeParams map[string]bool,
	opts InterfaceExtractOptions,
	usedSelf *bool,
	impSet map[string]bool,
) string {
	if fl == nil || len(fl.List) == 0 || !fl.Pos().IsValid() || !fl.End().IsValid() {
		return ""
	}
	start := fset.Position(fl.Pos()).Offset
	end := fset.Position(fl.End()).Offset
	if start < 0 || end < start || end > len(src) {
		return ""
	}
	return strings.TrimSpace(applyTypeQualificationToFieldList(fset, src, start, end, fl, fileImports, typeParams, opts, usedSelf, impSet))
}

func applyTypeQualificationToFieldList(
	fset *token.FileSet,
	src []byte,
	baseStart, baseEnd int,
	fl *ast.FieldList,
	fileImports map[string]string,
	typeParams map[string]bool,
	opts InterfaceExtractOptions,
	usedSelf *bool,
	impSet map[string]bool,
) string {
	type textEdit struct {
		start int
		end   int
		text  string
	}
	var edits []textEdit

	var walkType func(ast.Expr)
	walkType = func(expr ast.Expr) {
		if expr == nil {
			return
		}
		switch e := expr.(type) {
		case *ast.Ident:
			if e.Name == "" || e.Name == "_" || goPredeclaredIdents[e.Name] || typeParams[e.Name] {
				return
			}
			if opts.QualifyPkg == "" {
				return
			}
			pos := fset.Position(e.Pos()).Offset
			if pos >= baseStart && pos <= baseEnd {
				edits = append(edits, textEdit{
					start: pos - baseStart,
					end:   pos - baseStart,
					text:  opts.QualifyPkg + ".",
				})
				*usedSelf = true
			}
		case *ast.SelectorExpr:
			pkgId, ok := e.X.(*ast.Ident)
			if !ok || pkgId.Name == "" {
				return
			}
			impPath := fileImports[pkgId.Name]
			if impPath == "" {
				return
			}
			if opts.TargetSelfImportPath != "" && impPath == opts.TargetSelfImportPath {
				s := fset.Position(pkgId.Pos()).Offset
				selPos := fset.Position(e.Sel.Pos()).Offset
				if s >= baseStart && selPos >= s && selPos <= baseEnd {
					edits = append(edits, textEdit{
						start: s - baseStart,
						end:   selPos - baseStart,
						text:  "",
					})
				}
				return
			}
			impSet[impPath] = true
			if targetAlias, hasTarget := opts.TargetImports[impPath]; hasTarget && targetAlias != "" && targetAlias != "_" {
				if targetAlias == "." {
					s := fset.Position(pkgId.Pos()).Offset
					selPos := fset.Position(e.Sel.Pos()).Offset
					if s >= baseStart && selPos >= s && selPos <= baseEnd {
						edits = append(edits, textEdit{start: s - baseStart, end: selPos - baseStart, text: ""})
					}
				} else if targetAlias != pkgId.Name {
					s := fset.Position(pkgId.Pos()).Offset
					en := fset.Position(pkgId.End()).Offset
					if s >= baseStart && en >= s && en <= baseEnd {
						edits = append(edits, textEdit{start: s - baseStart, end: en - baseStart, text: targetAlias})
					}
				}
			} else if defPkg := DefaultImportPkgName(impPath); defPkg != "" && defPkg != pkgId.Name && token.Lookup(defPkg) == token.IDENT {
				s := fset.Position(pkgId.Pos()).Offset
				en := fset.Position(pkgId.End()).Offset
				if s >= baseStart && en >= s && en <= baseEnd {
					edits = append(edits, textEdit{start: s - baseStart, end: en - baseStart, text: defPkg})
				}
			}
		case *ast.StarExpr:
			walkType(e.X)
		case *ast.ParenExpr:
			walkType(e.X)
		case *ast.Ellipsis:
			walkType(e.Elt)
		case *ast.ArrayType:
			walkType(e.Len)
			walkType(e.Elt)
		case *ast.MapType:
			walkType(e.Key)
			walkType(e.Value)
		case *ast.ChanType:
			walkType(e.Value)
		case *ast.IndexExpr:
			walkType(e.X)
			walkType(e.Index)
		case *ast.IndexListExpr:
			walkType(e.X)
			for _, idx := range e.Indices {
				walkType(idx)
			}
		case *ast.FuncType:
			if e.Params != nil {
				for _, f := range e.Params.List {
					walkType(f.Type)
				}
			}
			if e.Results != nil {
				for _, f := range e.Results.List {
					walkType(f.Type)
				}
			}
		case *ast.StructType:
			if e.Fields != nil {
				for _, f := range e.Fields.List {
					walkType(f.Type)
				}
			}
		case *ast.InterfaceType:
			if e.Methods != nil {
				for _, f := range e.Methods.List {
					walkType(f.Type)
				}
			}
		case *ast.UnaryExpr:
			walkType(e.X)
		case *ast.BinaryExpr:
			walkType(e.X)
			walkType(e.Y)
		}
	}

	for _, field := range fl.List {
		walkType(field.Type)
	}

	raw := string(src[baseStart:baseEnd])
	if len(edits) == 0 {
		return raw
	}
	slices.SortFunc(edits, func(a, b textEdit) int {
		if a.start != b.start {
			return b.start - a.start
		}
		return b.end - a.end
	})
	buf := []byte(raw)
	for _, e := range edits {
		var next bytes.Buffer
		next.Write(buf[:e.start])
		next.WriteString(e.text)
		next.Write(buf[e.end:])
		buf = next.Bytes()
	}
	return string(buf)
}

// GenerateMethodStubs generates formatted Go method stubs implementing methods
// on recvType (with pointer or value receiver), choosing a non-colliding
// receiver name when the default or requested name conflicts with method
// parameters, named results, type names, or package qualifiers.
func GenerateMethodStubs(recvName, recvType string, pointerRecv bool, methods []InterfaceMethodSig) string {
	if len(methods) == 0 {
		return ""
	}
	cleanType := strings.TrimPrefix(strings.TrimSpace(recvType), "*")
	if cleanType == "" {
		return ""
	}

	blocked := make(map[string]bool, len(goPredeclaredIdents)+len(methods)*4)
	for id := range goPredeclaredIdents {
		blocked[id] = true
	}
	collectTypeExprIdentsFromString(cleanType, blocked)
	for _, m := range methods {
		collectMethodSignatureIdents(m, blocked)
	}

	recvName = chooseSafeReceiverName(recvName, cleanType, blocked)

	recvExpr := cleanType
	if pointerRecv {
		recvExpr = "*" + cleanType
	}

	var buf strings.Builder
	for i, m := range methods {
		if i > 0 {
			buf.WriteByte('\n')
		}
		resPart := ""
		if r := strings.TrimSpace(m.Results); r != "" {
			resPart = " " + r
		}
		fmt.Fprintf(&buf, "func (%s %s) %s(%s)%s {\n\tpanic(\"implement me\")\n}\n",
			recvName, recvExpr, m.Name, strings.TrimSpace(m.Params), resPart)
	}

	return formatGoSnippet(buf.String())
}

func collectMethodSignatureIdents(m InterfaceMethodSig, out map[string]bool) {
	resPart := ""
	if r := strings.TrimSpace(m.Results); r != "" {
		resPart = " " + r
	}
	stub := fmt.Sprintf("package p\nfunc _(%s)%s\n", strings.TrimSpace(m.Params), resPart)
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", stub, parser.SkipObjectResolution)
	if f == nil {
		return
	}
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Type == nil {
			continue
		}
		collectFieldListIdents(fd.Type.Params, out)
		collectFieldListIdents(fd.Type.Results, out)
	}
}

func collectFieldListIdents(fl *ast.FieldList, out map[string]bool) {
	if fl == nil {
		return
	}
	for _, field := range fl.List {
		for _, id := range field.Names {
			if id != nil && id.Name != "" && id.Name != "_" {
				out[id.Name] = true
			}
		}
		collectTypeExprIdents(field.Type, out)
	}
}

func chooseSafeReceiverName(preferred, cleanType string, blocked map[string]bool) string {
	isOK := func(cand string) bool {
		return cand != "" && cand != "_" && !blocked[cand] && token.Lookup(cand) == token.IDENT
	}
	preferred = strings.TrimSpace(preferred)
	if preferred == "" {
		preferred = defaultReceiverName(cleanType)
	}
	if isOK(preferred) {
		return preferred
	}

	base := cleanType
	if idx := strings.IndexByte(base, '['); idx >= 0 {
		base = base[:idx]
	}
	words := splitIdentifierWords(base)
	if len(words) >= 2 {
		var initBuf strings.Builder
		for _, w := range words {
			for _, r := range w {
				if unicode.IsLetter(r) {
					initBuf.WriteRune(unicode.ToLower(r))
					break
				}
			}
		}
		if cand := initBuf.String(); len(cand) >= 2 && isOK(cand) {
			return cand
		}
	}

	for _, cand := range []string{"rcv", "recv", "self", "this"} {
		if isOK(cand) {
			return cand
		}
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("rcv%d", i)
		if isOK(cand) {
			return cand
		}
	}
}

func defaultReceiverName(typeName string) string {
	// Strip generic brackets if present.
	if idx := strings.IndexByte(typeName, '['); idx >= 0 {
		typeName = typeName[:idx]
	}
	for _, r := range typeName {
		if unicode.IsLetter(r) {
			return string(unicode.ToLower(r))
		}
	}
	return "r"
}

var syncableTagKeys = map[string]bool{
	"json":         true,
	"yaml":         true,
	"db":           true,
	"gorm":         true,
	"xml":          true,
	"toml":         true,
	"mapstructure": true,
	"form":         true,
}

// InspectStructFieldRename checks whether byte offset sits on a struct field's
// identifier name that carries syncable serialization tags (json, yaml, db, gorm,
// xml, toml, mapstructure, form). It infers each tag's casing style from the old
// field and tag names, rewrites the tag name for newFieldName while preserving
// options (e.g. `,omitempty`, `,omitzero`, `,string`, or gorm directives like
// `primaryKey`/`not null`/`type:...`) and skipping `"-"` tags.
func InspectStructFieldRename(src []byte, offset int, newFieldName string) (*FieldTagRenamePlan, bool) {
	newFieldName = strings.TrimSpace(newFieldName)
	if len(src) == 0 || offset < 0 || offset > len(src) || newFieldName == "" {
		return nil, false
	}

	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.ParseComments|parser.SkipObjectResolution)
	if f == nil {
		return nil, false
	}

	var foundStruct *ast.StructType
	var foundField *ast.Field
	var foundIdent *ast.Ident

	ast.Inspect(f, func(n ast.Node) bool {
		if foundIdent != nil {
			return false
		}
		st, ok := n.(*ast.StructType)
		if !ok || st.Fields == nil {
			return true
		}
		for _, field := range st.Fields.List {
			for _, ident := range field.Names {
				startOff := fset.Position(ident.Pos()).Offset
				endOff := fset.Position(ident.End()).Offset
				if offset >= startOff && offset <= endOff {
					foundStruct = st
					foundField = field
					foundIdent = ident
					return false
				}
			}
		}
		return true
	})

	if foundIdent == nil || foundField == nil || foundField.Tag == nil {
		return nil, false
	}
	oldFieldName := foundIdent.Name
	if oldFieldName == newFieldName {
		return nil, false
	}

	oldTagRaw := foundField.Tag.Value
	unquoted, err := strconv.Unquote(oldTagRaw)
	if err != nil {
		return nil, false
	}
	entries := parseStructTagEntries(unquoted)
	if len(entries) == 0 {
		return nil, false
	}

	var updatedKeys []string
	for i, e := range entries {
		if !syncableTagKeys[e.Key] {
			continue
		}
		if e.Key == "gorm" {
			newVal, changed := renameGormTagValue(e.Value, oldFieldName, newFieldName, foundStruct)
			if changed && newVal != e.Value {
				entries[i].Value = newVal
				updatedKeys = append(updatedKeys, e.Key)
			}
			continue
		}
		tagName, optionsPart := splitTagNameAndOptions(e.Value)
		if tagName == "" || tagName == "-" {
			continue
		}

		style := inferTagCaseStyle(oldFieldName, tagName, e.Key, foundStruct)
		newTagName := ConvertCase(newFieldName, style)
		if newTagName == "" {
			continue
		}
		newVal := newTagName + optionsPart
		if newVal != e.Value {
			entries[i].Value = newVal
			updatedKeys = append(updatedKeys, e.Key)
		}
	}

	if len(updatedKeys) == 0 {
		return nil, false
	}

	return &FieldTagRenamePlan{
		OldFieldName:   oldFieldName,
		NewFieldName:   newFieldName,
		OldTag:         oldTagRaw,
		NewTag:         formatStructTagEntries(entries),
		TagStartOffset: fset.Position(foundField.Tag.Pos()).Offset,
		TagEndOffset:   fset.Position(foundField.Tag.End()).Offset,
		UpdatedKeys:    updatedKeys,
	}, true
}

func renameGormTagValue(val, oldFieldName, newFieldName string, st *ast.StructType) (string, bool) {
	trimmedVal := strings.TrimSpace(val)
	if trimmedVal == "" || trimmedVal == "-" || strings.HasPrefix(trimmedVal, "-:") {
		return val, false
	}
	parts := strings.Split(val, ";")
	changed := false
	for i, seg := range parts {
		colonIdx := strings.IndexByte(seg, ':')
		if colonIdx < 0 {
			continue
		}
		keyPart := seg[:colonIdx]
		if !strings.EqualFold(strings.TrimSpace(keyPart), "column") {
			continue
		}
		valPart := seg[colonIdx+1:]
		colName := strings.TrimSpace(valPart)
		if colName == "" || colName == "-" {
			continue
		}
		if !matchesFieldNamingStyle(oldFieldName, colName) {
			continue
		}
		style := inferTagCaseStyle(oldFieldName, colName, "gorm", st)
		newColName := ConvertCase(newFieldName, style)
		if newColName == "" || newColName == colName {
			continue
		}
		// Preserve any whitespace around colName within this segment.
		leadWS := valPart[:len(valPart)-len(strings.TrimLeftFunc(valPart, unicode.IsSpace))]
		trailWS := valPart[len(strings.TrimRightFunc(valPart, unicode.IsSpace)):]
		parts[i] = keyPart + ":" + leadWS + newColName + trailWS
		changed = true
	}
	if !changed {
		return val, false
	}
	return strings.Join(parts, ";"), true
}

func matchesFieldNamingStyle(fieldName, tagName string) bool {
	if tagName == "" || fieldName == "" {
		return false
	}
	if tagName == fieldName || tagName == strings.ToLower(fieldName) {
		return true
	}
	for _, style := range []string{"snake", "camel", "pascal", "kebab"} {
		if ConvertCase(fieldName, style) == tagName {
			return true
		}
	}
	// Also allow Go-acronym-preserving camelCase (e.g. `UserID` -> `userID`).
	if lowerFirstAcronymSafe(fieldName) == tagName {
		return true
	}
	return false
}

func extractGormColumnName(val string) string {
	for _, seg := range strings.Split(val, ";") {
		colonIdx := strings.IndexByte(seg, ':')
		if colonIdx < 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(seg[:colonIdx]), "column") {
			return strings.TrimSpace(seg[colonIdx+1:])
		}
	}
	return ""
}

func splitTagNameAndOptions(val string) (name, opts string) {
	if idx := strings.IndexByte(val, ','); idx >= 0 {
		return val[:idx], val[idx:]
	}
	return val, ""
}

func inferTagCaseStyle(oldFieldName, tagName, key string, st *ast.StructType) string {
	// Explicit multi-word separator signals take top priority.
	if strings.Contains(tagName, "_") {
		return "snake"
	}
	if strings.Contains(tagName, "-") {
		return "kebab"
	}

	runes := []rune(tagName)
	if len(runes) == 0 {
		return "snake"
	}
	if unicode.IsUpper(runes[0]) {
		return "pascal"
	}
	// Starts lowercase and contains an uppercase letter -> camelCase (e.g. `userId`, `userID`, `httpServer`).
	for _, r := range runes[1:] {
		if unicode.IsUpper(r) {
			return "camel"
		}
	}

	// Single-word all-lowercase tag (e.g. `Name` -> `name`, `ID` -> `id`):
	// inspect sibling fields in the same struct for the same key to disambiguate style.
	if st != nil && st.Fields != nil {
		if siblingStyle := inferStyleFromSiblings(st, key); siblingStyle != "" {
			return siblingStyle
		}
	}

	return "snake"
}

func inferStyleFromSiblings(st *ast.StructType, key string) string {
	for _, field := range st.Fields.List {
		if field.Tag == nil || len(field.Names) != 1 {
			continue
		}
		unquoted, err := strconv.Unquote(field.Tag.Value)
		if err != nil {
			continue
		}
		for _, e := range parseStructTagEntries(unquoted) {
			if e.Key != key {
				continue
			}
			var name string
			if key == "gorm" {
				name = extractGormColumnName(e.Value)
			} else {
				name, _ = splitTagNameAndOptions(e.Value)
			}
			if name == "" || name == "-" {
				continue
			}
			if strings.Contains(name, "_") {
				return "snake"
			}
			if strings.Contains(name, "-") {
				return "kebab"
			}
			runes := []rune(name)
			if len(runes) > 0 && unicode.IsUpper(runes[0]) {
				return "pascal"
			}
			for _, r := range runes[1:] {
				if unicode.IsUpper(r) {
					return "camel"
				}
			}
		}
	}
	return ""
}

// ConvertCase converts a Go identifier into the requested casing style:
// "snake" (e.g. UserID -> user_id, HTTPServer -> http_server, URLPath -> url_path),
// "camel" (e.g. UserID -> userId, HTTPServer -> httpServer),
// "pascal" (e.g. user_id -> UserId, HTTPServer -> HTTPServer),
// or "kebab" (e.g. UserID -> user-id).
func ConvertCase(name, style string) string {
	words := splitIdentifierWords(name)
	if len(words) == 0 {
		return ""
	}

	switch normalizeCaseStyle(style) {
	case "snake":
		lower := make([]string, len(words))
		for i, w := range words {
			lower[i] = strings.ToLower(w)
		}
		return strings.Join(lower, "_")

	case "kebab":
		lower := make([]string, len(words))
		for i, w := range words {
			lower[i] = strings.ToLower(w)
		}
		return strings.Join(lower, "-")

	case "camel":
		var buf strings.Builder
		for i, w := range words {
			if i == 0 {
				buf.WriteString(strings.ToLower(w))
			} else {
				buf.WriteString(titleWord(w))
			}
		}
		return buf.String()

	case "pascal":
		var buf strings.Builder
		for _, w := range words {
			if isAllUpperAcronym(w) {
				buf.WriteString(w)
			} else {
				buf.WriteString(titleWord(w))
			}
		}
		return buf.String()

	default:
		return name
	}
}

// splitIdentifierWords splits camelCase, PascalCase, snake_case, kebab-case,
// and Go acronym identifiers (e.g. UserID, HTTPServer, URLPath, UserIDs,
// Base64Key) into logical word tokens.
func splitIdentifierWords(name string) []string {
	runes := []rune(name)
	if len(runes) == 0 {
		return nil
	}

	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, string(cur))
			cur = cur[:0]
		}
	}

	for i, r := range runes {
		if r == '_' || r == '-' || unicode.IsSpace(r) {
			flush()
			continue
		}
		if len(cur) > 0 {
			prev := cur[len(cur)-1]
			split := false
			switch {
			case (unicode.IsLower(prev) || unicode.IsDigit(prev)) && unicode.IsUpper(r):
				// lower -> Upper (user|ID) or digit -> Upper (Base64|Key)
				split = true
			case unicode.IsUpper(prev) && unicode.IsUpper(r) && i+1 < len(runes) && unicode.IsLower(runes[i+1]):
				// Acronym followed by word (HTTP|Server, URL|Path), but keep
				// pluralized acronyms like `IDs` / `URLs` together (`s` at word end).
				isPluralS := runes[i+1] == 's' && (i+2 >= len(runes) || !unicode.IsLower(runes[i+2]))
				if !isPluralS {
					split = true
				}
			}
			if split {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return words
}

func titleWord(w string) string {
	if w == "" {
		return ""
	}
	runes := []rune(strings.ToLower(w))
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func isAllUpperAcronym(w string) bool {
	if len(w) < 2 {
		return false
	}
	hasLetter := false
	for _, r := range w {
		if unicode.IsLetter(r) {
			hasLetter = true
			if !unicode.IsUpper(r) {
				return false
			}
		}
	}
	return hasLetter
}

func sliceNode(fset *token.FileSet, src []byte, node ast.Node) string {
	if node == nil || !node.Pos().IsValid() || !node.End().IsValid() {
		return ""
	}
	start := fset.Position(node.Pos()).Offset
	end := fset.Position(node.End()).Offset
	if start < 0 || end < start || end > len(src) {
		return ""
	}
	return string(src[start:end])
}

func formatGoSnippet(decls string) string {
	const header = "package p\n\n"
	formatted, err := format.Source([]byte(header + decls))
	if err != nil {
		return decls
	}
	out := strings.TrimPrefix(string(formatted), header)
	return strings.TrimLeft(out, "\n")
}
