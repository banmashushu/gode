package gogen

import (
	"cmp"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
)

// IfaceCandidateKind classifies a Go declaration eligible for GoLand-style
// interface implementation gutter icons (↑ Implements / ↓ Implemented By).
type IfaceCandidateKind string

const (
	CandidateInterface       IfaceCandidateKind = "interface"        // interface type decl -> ↓ Implemented By
	CandidateInterfaceMethod IfaceCandidateKind = "interface_method" // method inside interface -> ↓ Implemented By
	CandidateConcreteType    IfaceCandidateKind = "concrete_type"    // struct or named non-interface type -> ↑ Implements
	CandidateMethod          IfaceCandidateKind = "method"           // func (r T) M(...) -> ↑ Implements
)

// IfaceCandidate describes a scanned type, interface, or method identifier
// with 0-based line/column coordinates suitable for LSP implementation queries.
type IfaceCandidate struct {
	Kind      IfaceCandidateKind
	Name      string // symbol name (e.g. "Reader", "Read", "Server", "ServeHTTP")
	OwnerName string // enclosing interface or receiver type name for methods
	Line0     int    // 0-based line
	Col0      int    // 0-based UTF-8 column of the identifier (suitable for LSP position)
	Offset    int    // byte offset of identifier start
}

// ScanInterfaceCandidates performs a fast local AST scan of a Go source file
// (with parser.SkipObjectResolution) and extracts all interface declarations,
// explicit interface methods, concrete named types (excluding pure type aliases),
// and receiver methods sorted by ascending (Line0, Col0).
//
// Partial AST results are returned even when src contains minor syntax errors.
func ScanInterfaceCandidates(src []byte) []IfaceCandidate {
	if len(src) == 0 {
		return nil
	}

	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if f == nil {
		return nil
	}

	var out []IfaceCandidate
	add := func(kind IfaceCandidateKind, ident *ast.Ident, owner string) {
		if ident == nil || ident.Name == "" || ident.Name == "_" || !ident.Pos().IsValid() {
			return
		}
		pos := fset.Position(ident.Pos())
		if pos.Line <= 0 || pos.Column <= 0 {
			return
		}
		out = append(out, IfaceCandidate{
			Kind:      kind,
			Name:      ident.Name,
			OwnerName: owner,
			Line0:     pos.Line - 1,
			Col0:      pos.Column - 1,
			Offset:    pos.Offset,
		})
	}

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil || ts.Name.Name == "" || ts.Name.Name == "_" {
					continue
				}
				// Skip pure type aliases (e.g. type A = B).
				if ts.Assign.IsValid() {
					continue
				}
				if ts.Type == nil {
					continue
				}
				if _, isBad := ts.Type.(*ast.BadExpr); isBad {
					continue
				}

				if iface, ok := ts.Type.(*ast.InterfaceType); ok {
					add(CandidateInterface, ts.Name, "")
					if iface.Methods != nil {
						for _, field := range iface.Methods.List {
							if len(field.Names) == 0 {
								continue
							}
							if _, isFunc := field.Type.(*ast.FuncType); !isFunc {
								continue
							}
							for _, mname := range field.Names {
								add(CandidateInterfaceMethod, mname, ts.Name.Name)
							}
						}
					}
					continue
				}

				add(CandidateConcreteType, ts.Name, "")
			}

		case *ast.FuncDecl:
			if d.Recv == nil || len(d.Recv.List) == 0 || d.Name == nil {
				continue
			}
			recvName := receiverBaseTypeName(d.Recv.List[0].Type)
			if recvName == "" {
				continue
			}
			add(CandidateMethod, d.Name, recvName)
		}
	}

	slices.SortFunc(out, func(a, b IfaceCandidate) int {
		if c := cmp.Compare(a.Line0, b.Line0); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Col0, b.Col0); c != 0 {
			return c
		}
		return cmp.Compare(a.Offset, b.Offset)
	})
	return out
}

// receiverBaseTypeName unwraps pointer, parenthesized, and generic index expressions
// from a method receiver type expression (e.g. *Repo[T, K] -> "Repo").
func receiverBaseTypeName(expr ast.Expr) string {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.Ident:
			if e.Name == "_" {
				return ""
			}
			return e.Name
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
