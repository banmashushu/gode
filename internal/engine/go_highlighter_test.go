package engine

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui/editor"
)

func tokenKindForSubstring(t *testing.T, line string, toks []editor.Token, sub string) editor.TokenKind {
	t.Helper()
	return tokenKindForOccurrence(t, line, toks, sub, 0)
}

func tokenKindForOccurrence(t *testing.T, line string, toks []editor.Token, sub string, occ int) editor.TokenKind {
	t.Helper()
	searchFrom := 0
	idx := -1
	for i := 0; i <= occ; i++ {
		rel := strings.Index(line[searchFrom:], sub)
		if rel < 0 {
			t.Fatalf("occurrence %d of %q not found in line %q", occ, sub, line)
		}
		idx = searchFrom + rel
		searchFrom = idx + len(sub)
	}
	end := idx + len(sub)
	pos := 0
	for _, tok := range toks {
		if idx >= pos && end <= tok.End {
			return tok.Kind
		}
		pos = tok.End
	}
	t.Fatalf("substring %q (occ %d) [%d:%d] split or missing in tokens %+v for line %q", sub, occ, idx, end, toks, line)
	return editor.TokenText
}

func findLineIndex(t *testing.T, src, needle string) int {
	t.Helper()
	for i, line := range strings.Split(src, "\n") {
		if strings.Contains(line, needle) {
			return i
		}
	}
	t.Fatalf("line containing %q not found", needle)
	return -1
}

func highlightSyncForTest(t *testing.T, src string) (editor.Snapshot, editor.Highlighter) {
	t.Helper()
	lang := EditorLanguageForText("test.go", src)
	if lang == nil || lang.Highlighter == nil {
		t.Fatalf("expected enhanced Go language with AST Highlighter, got %+v", lang)
	}
	buf := editor.NewBuffer(src)
	buf.SetLanguage(lang)
	snap := buf.Snapshot()
	h := lang.Highlighter(snap, func() {})
	if !h.Highlight(snap.LineCount()-1, time.Second) {
		t.Fatalf("expected sync Highlight to complete for small test file (%d bytes)", snap.Len())
	}
	return snap, h
}

func assertValidTokensForLine(t *testing.T, line string, toks []editor.Token) {
	t.Helper()
	prev := 0
	for _, tok := range toks {
		if tok.End <= prev || tok.End > len(line) {
			t.Fatalf("invalid token End=%d (prev=%d, len=%d) in %+v for line %q", tok.End, prev, len(line), toks, line)
		}
		if tok.End < len(line) && !utf8.RuneStart(line[tok.End]) {
			t.Fatalf("token End=%d splits UTF-8 rune in line %q (toks=%+v)", tok.End, line, toks)
		}
		prev = tok.End
	}
	if len(line) > 0 && prev != len(line) {
		t.Fatalf("tokens cover %d of %d bytes for line %q (toks=%+v)", prev, len(line), line, toks)
	}
}

func TestGoASTHighlighterHighlightsCustomTypesAndConstants(t *testing.T) {
	src := `package stream

import "net/http"

type StreamObjectType string

const (
	StreamObjectTypeItemFamily    StreamObjectType = "item_family"
	StreamObjectTypeModifier      StreamObjectType = "modifier"
	StreamObjectTypeModifierGroup StreamObjectType = "modifier_group"
)

type Handler struct {
	Kind   StreamObjectType
	Client *http.Client
}

func NewHandler(k StreamObjectType, req *http.Request) (*Handler, error) {
	items := make([]StreamObjectType, 0)
	_ = append(items, StreamObjectType("custom"), StreamObjectTypeItemFamily)
	return &Handler{Kind: k}, nil
}
`
	snap, h := highlightSyncForTest(t, src)

	check := func(line0 int, sub string, want editor.TokenKind) {
		t.Helper()
		line := snap.Line(line0)
		toks, final := h.Tokens(line0, line, nil)
		if !final {
			t.Fatalf("line %d expected final=true", line0)
		}
		assertValidTokensForLine(t, line, toks)
		got := tokenKindForSubstring(t, line, toks, sub)
		if got != want {
			t.Errorf("line %d (%q) substring %q: got TokenKind=%v, want %v (toks=%+v)", line0, line, sub, got, want, toks)
		}
	}

	// type StreamObjectType string
	check(4, "type", editor.TokenKeyword)
	check(4, "StreamObjectType", editor.TokenType)
	check(4, "string", editor.TokenType)

	// const block: constant names + custom type + string literal
	check(7, "StreamObjectTypeItemFamily", editor.TokenConstant)
	{
		line := snap.Line(7)
		toks, _ := h.Tokens(7, line, nil)
		if got := tokenKindForOccurrence(t, line, toks, "StreamObjectType", 1); got != editor.TokenType {
			t.Errorf("line 7 type reference StreamObjectType: got %v, want TokenType (%+v)", got, toks)
		}
	}
	check(7, `"item_family"`, editor.TokenString)
	check(8, "StreamObjectTypeModifier", editor.TokenConstant)
	check(9, "StreamObjectTypeModifierGroup", editor.TokenConstant)

	// struct declaration: struct name, field property, field custom & qualified types
	check(12, "Handler", editor.TokenType)
	check(13, "Kind", editor.TokenProperty)
	check(13, "StreamObjectType", editor.TokenType)
	check(14, "Client", editor.TokenProperty)
	{
		line := snap.Line(14)
		toks, _ := h.Tokens(14, line, nil)
		if got := tokenKindForOccurrence(t, line, toks, "Client", 1); got != editor.TokenType {
			t.Errorf("line 14 qualified type *http.Client: got %v, want TokenType (%+v)", got, toks)
		}
	}

	// function signature: func name, custom param type, qualified type, return type
	check(17, "NewHandler", editor.TokenFunction)
	check(17, "StreamObjectType", editor.TokenType)
	check(17, "Request", editor.TokenType)
	{
		line := snap.Line(17)
		toks, _ := h.Tokens(17, line, nil)
		if got := tokenKindForOccurrence(t, line, toks, "Handler", 1); got != editor.TokenType {
			t.Errorf("line 17 return type *Handler: got %v, want TokenType (%+v)", got, toks)
		}
	}
	check(17, "error", editor.TokenType)

	// make([]StreamObjectType, 0) & type conversion StreamObjectType("custom") & const ref
	check(18, "StreamObjectType", editor.TokenType)
	check(19, "StreamObjectType", editor.TokenType)
	check(19, "StreamObjectTypeItemFamily", editor.TokenConstant)

	// CompositeLit type & field key
	check(20, "Handler", editor.TokenType)
	check(20, "Kind", editor.TokenProperty)
}

func TestGoASTHighlighterPreservesStringsAndComments(t *testing.T) {
	src := `package p

type Foo struct{}

func f() {
	// Foo is mentioned in a comment
	s := "Foo should stay a string"
	_ = s
}
`
	snap, h := highlightSyncForTest(t, src)

	commentLine := snap.Line(5)
	toks, _ := h.Tokens(5, commentLine, nil)
	if got := tokenKindForSubstring(t, commentLine, toks, "Foo"); got != editor.TokenComment {
		t.Fatalf("expected Foo inside comment to remain TokenComment, got %v", got)
	}

	strLine := snap.Line(6)
	toks, _ = h.Tokens(6, strLine, nil)
	if got := tokenKindForSubstring(t, strLine, toks, "Foo"); got != editor.TokenString {
		t.Fatalf("expected Foo inside string to remain TokenString, got %v", got)
	}
}

func TestGoASTHighlighterGenericCallsAndInstantiations(t *testing.T) {
	src := `package p

import (
	"net/http"
	"slices"
)

const KeyConst = "k"

type Box[T any] struct {
	Val T
}

type MyGeneric[T any] []T
type MyPair[K comparable, V any] map[K]V

func Map[T any](xs []T) []T { return xs }
func Map2[T, U any](xs []T) []U { return nil }
func foo[T any](x any) {}
func helper[T any]() {}

func useGenerics[T ~int](xs []int, m map[string]int, req *http.Request, i int) T {
	_ = Map[int](xs)
	_ = Map2[int, string](xs)
	_ = slices.Clone[int](xs)
	foo[http.Request](req)
	foo[Box[int]](xs)
	helper[T]()
	_ = MyGeneric[int](xs)
	_ = MyPair[string, int](m)
	fn1 := slices.Clone[int]
	fn2 := Map2[int, string]
	_, _ = fn1, fn2

	handlers := []func(int){}
	handlers[i](1)
	handlers[0](2)
	dispatch := map[string]func(int){}
	dispatch[KeyConst](3)
	return T(i)
}
`
	snap, h := highlightSyncForTest(t, src)
	check := func(needle, sub string, occ int, want editor.TokenKind) {
		t.Helper()
		ln := findLineIndex(t, src, needle)
		line := snap.Line(ln)
		toks, final := h.Tokens(ln, line, nil)
		if !final {
			t.Fatalf("line %d expected final=true", ln)
		}
		assertValidTokensForLine(t, line, toks)
		got := tokenKindForOccurrence(t, line, toks, sub, occ)
		if got != want {
			t.Errorf("line %q sub %q (occ %d): got %v, want %v (toks=%+v)", line, sub, occ, got, want, toks)
		}
	}

	// Single-arg generic calls
	check("_ = Map[int](xs)", "Map", 0, editor.TokenFunction)
	check("_ = Map[int](xs)", "int", 0, editor.TokenType)
	check("_ = slices.Clone[int](xs)", "Clone", 0, editor.TokenFunction)
	check("_ = slices.Clone[int](xs)", "int", 0, editor.TokenType)
	check("foo[http.Request](req)", "foo", 0, editor.TokenFunction)
	check("foo[http.Request](req)", "Request", 0, editor.TokenType)
	check("foo[Box[int]](xs)", "foo", 0, editor.TokenFunction)
	check("foo[Box[int]](xs)", "Box", 0, editor.TokenType)
	check("foo[Box[int]](xs)", "int", 0, editor.TokenType)
	check("helper[T]()", "helper", 0, editor.TokenFunction)
	check("helper[T]()", "T", 0, editor.TokenType)

	// Multi-arg generic call
	check("_ = Map2[int, string](xs)", "Map2", 0, editor.TokenFunction)
	check("_ = Map2[int, string](xs)", "int", 0, editor.TokenType)
	check("_ = Map2[int, string](xs)", "string", 0, editor.TokenType)

	// Generic type conversions
	check("_ = MyGeneric[int](xs)", "MyGeneric", 0, editor.TokenType)
	check("_ = MyGeneric[int](xs)", "int", 0, editor.TokenType)
	check("_ = MyPair[string, int](m)", "MyPair", 0, editor.TokenType)
	check("_ = MyPair[string, int](m)", "string", 0, editor.TokenType)
	check("_ = MyPair[string, int](m)", "int", 0, editor.TokenType)

	// Standalone generic function value instantiations
	check("fn1 := slices.Clone[int]", "Clone", 0, editor.TokenFunction)
	check("fn1 := slices.Clone[int]", "int", 0, editor.TokenType)
	check("fn2 := Map2[int, string]", "Map2", 0, editor.TokenFunction)
	check("fn2 := Map2[int, string]", "int", 0, editor.TokenType)
	check("fn2 := Map2[int, string]", "string", 0, editor.TokenType)

	// Negative cases: indexing slice/map of functions must NOT be miscolored as generic calls
	check("handlers[i](1)", "handlers", 0, editor.TokenVariable)
	check("handlers[i](1)", "i", 0, editor.TokenVariable)
	check("handlers[0](2)", "handlers", 0, editor.TokenVariable)
	check("handlers[0](2)", "0", 0, editor.TokenNumber)
	check("dispatch[KeyConst](3)", "dispatch", 0, editor.TokenVariable)
	check("dispatch[KeyConst](3)", "KeyConst", 0, editor.TokenConstant)

	// Generic type param conversion T(i)
	check("return T(i)", "T", 0, editor.TokenType)
}

func TestGoASTHighlighterCompositeAndParenTypeConversions(t *testing.T) {
	src := `package p

import "net/http"

const MaxSize = 8

type MyType int
type MyKey string
type MyVal int

func conversions(x any, p *int, ch chan MyType, m map[MyKey]MyVal, f func(MyType) MyVal, fnPtr *func(int)) {
	_ = []MyType(nil)
	_ = [MaxSize]MyType{}
	_ = (*MyType)(p)
	_ = (*http.Client)(nil)
	_ = (<-chan MyType)(ch)
	_ = (map[MyKey]MyVal)(m)
	_ = map[MyKey]MyVal(m)
	_ = (func(MyType) MyVal)(f)
	_ = struct{ Field MyType }(struct{ Field MyType }{})
	_ = interface{ Do(MyType) }(x)
	(*fnPtr)(1)
}
`
	snap, h := highlightSyncForTest(t, src)
	check := func(needle, sub string, occ int, want editor.TokenKind) {
		t.Helper()
		ln := findLineIndex(t, src, needle)
		line := snap.Line(ln)
		toks, _ := h.Tokens(ln, line, nil)
		assertValidTokensForLine(t, line, toks)
		got := tokenKindForOccurrence(t, line, toks, sub, occ)
		if got != want {
			t.Errorf("line %q sub %q (occ %d): got %v, want %v (toks=%+v)", line, sub, occ, got, want, toks)
		}
	}

	check("_ = []MyType(nil)", "MyType", 0, editor.TokenType)
	check("_ = [MaxSize]MyType{}", "MaxSize", 0, editor.TokenConstant)
	check("_ = [MaxSize]MyType{}", "MyType", 0, editor.TokenType)
	check("_ = (*MyType)(p)", "MyType", 0, editor.TokenType)
	check("_ = (*http.Client)(nil)", "Client", 0, editor.TokenType)
	check("_ = (<-chan MyType)(ch)", "MyType", 0, editor.TokenType)
	check("_ = (map[MyKey]MyVal)(m)", "MyKey", 0, editor.TokenType)
	check("_ = (map[MyKey]MyVal)(m)", "MyVal", 0, editor.TokenType)
	check("_ = map[MyKey]MyVal(m)", "MyKey", 0, editor.TokenType)
	check("_ = map[MyKey]MyVal(m)", "MyVal", 0, editor.TokenType)
	check("_ = (func(MyType) MyVal)(f)", "MyType", 0, editor.TokenType)
	check("_ = (func(MyType) MyVal)(f)", "MyVal", 0, editor.TokenType)
	check("_ = struct{ Field MyType }", "Field", 0, editor.TokenProperty)
	check("_ = struct{ Field MyType }", "MyType", 0, editor.TokenType)
	check("_ = interface{ Do(MyType) }", "Do", 0, editor.TokenFunction)
	check("_ = interface{ Do(MyType) }", "MyType", 0, editor.TokenType)
	// Dereferenced function pointer variable must remain TokenVariable, NOT TokenType!
	check("(*fnPtr)(1)", "fnPtr", 0, editor.TokenVariable)
}

func TestGoASTHighlighterLexicalScopingShadowingAndLocalDecls(t *testing.T) {
	src := `package p

const Status = "ok"
const Loop = 1

type Resp struct {
	Status string
}

type Srv struct{}
type GenBox[T ~int] struct{ V T }

func (Status *Srv) RecvShadow() {
	_ = Status // recv_shadow
}

func (b *GenBox[T]) GenericMethodZero() T {
	return T(0) // method_t_conv
}

func ParamShadow(Status string) {
	_ = Status // param_shadow
}

func NamedResultShadow() (Status string) {
	Status = "changed" // result_shadow
	return Status
}

func BlockAndStmtShadow(items []string, anyVal any, ch1, ch2 chan string) {
	_ = Status // outer_const_before
	{
		var Status = Status // var_init_rhs_const
		_ = Status          // var_shadowed
	}
	{
		Status := Status // short_init_rhs_const
		_ = Status       // short_shadowed
	}
	if Status := "ifv"; Status != "" {
		_ = Status // if_body_shadow
	} else {
		_ = Status // if_else_shadow
	}
	for Status := 0; Status < 1; Status++ {
		_ = Status // for_shadow
	}
	for Status := range items {
		_ = Status // range_key_shadow
	}
	for _, Status := range items {
		_ = Status // range_val_shadow
	}
	switch Status := anyVal.(type) {
	case Resp:
		_ = Status // typeswitch_shadow
	}
	select {
	case Status := <-ch1:
		_ = Status // select_case1_shadow
	case <-ch2:
		_ = Status // select_case2_outer_const
	}
	fn := func(Status int) {
		_ = Status // funclit_shadow
	}
	_ = fn
	_ = Status // outer_const_restored

	// Function-local const and type declarations
	const LocalConst = 42
	type LocalID int
	_ = LocalConst          // local_const_ref
	_ = LocalID(LocalConst) // local_type_conv

	// Struct literal field key sharing a name with file-level const
	_ = Resp{Status: Status} // struct_key_vs_const_val

Loop:
	for {
		break Loop
	}
}
`
	snap, h := highlightSyncForTest(t, src)
	check := func(needle, sub string, occ int, want editor.TokenKind) {
		t.Helper()
		ln := findLineIndex(t, src, needle)
		line := snap.Line(ln)
		toks, _ := h.Tokens(ln, line, nil)
		assertValidTokensForLine(t, line, toks)
		got := tokenKindForOccurrence(t, line, toks, sub, occ)
		if got != want {
			t.Errorf("line %q sub %q (occ %d): got %v, want %v (toks=%+v)", line, sub, occ, got, want, toks)
		}
	}

	// Receiver, generic method type param, param, named result
	check("// recv_shadow", "Status", 0, editor.TokenVariable)
	check("// method_t_conv", "T", 0, editor.TokenType)
	check("// param_shadow", "Status", 0, editor.TokenVariable)
	check("// result_shadow", "Status", 0, editor.TokenVariable)

	// Outer const before/after blocks
	check("// outer_const_before", "Status", 0, editor.TokenConstant)
	check("// outer_const_restored", "Status", 0, editor.TokenConstant)

	// var Status = Status: LHS is var, RHS is outer const!
	check("// var_init_rhs_const", "Status", 0, editor.TokenVariable)
	check("// var_init_rhs_const", "Status", 1, editor.TokenConstant)
	check("// var_shadowed", "Status", 0, editor.TokenVariable)

	// Status := Status: LHS is var, RHS is outer const!
	check("// short_init_rhs_const", "Status", 0, editor.TokenVariable)
	check("// short_init_rhs_const", "Status", 1, editor.TokenConstant)
	check("// short_shadowed", "Status", 0, editor.TokenVariable)

	// Control-flow scopes
	check("// if_body_shadow", "Status", 0, editor.TokenVariable)
	check("// if_else_shadow", "Status", 0, editor.TokenVariable)
	check("// for_shadow", "Status", 0, editor.TokenVariable)
	check("// range_key_shadow", "Status", 0, editor.TokenVariable)
	check("// range_val_shadow", "Status", 0, editor.TokenVariable)
	check("case Resp:", "Resp", 0, editor.TokenType)
	check("// typeswitch_shadow", "Status", 0, editor.TokenVariable)
	check("// select_case1_shadow", "Status", 0, editor.TokenVariable)
	check("// select_case2_outer_const", "Status", 0, editor.TokenConstant)
	check("// funclit_shadow", "Status", 0, editor.TokenVariable)

	// Function-local const and type
	check("const LocalConst = 42", "LocalConst", 0, editor.TokenConstant)
	check("type LocalID int", "LocalID", 0, editor.TokenType)
	check("// local_const_ref", "LocalConst", 0, editor.TokenConstant)
	check("// local_type_conv", "LocalID", 0, editor.TokenType)
	check("// local_type_conv", "LocalConst", 0, editor.TokenConstant)

	// Struct literal key always TokenProperty, value still TokenConstant
	check("// struct_key_vs_const_val", "Resp", 0, editor.TokenType)
	check("// struct_key_vs_const_val", "Status", 0, editor.TokenProperty)
	check("// struct_key_vs_const_val", "Status", 1, editor.TokenConstant)

	// Label sharing name with const must NOT be TokenConstant
	check("Loop:", "Loop", 0, editor.TokenVariable)
	check("break Loop", "Loop", 0, editor.TokenVariable)
}

func TestGoASTHighlighterCompositeLitAndArrayLen(t *testing.T) {
	src := `package p

const (
	MaxSize  = 16
	KeyConst = "k"
	IdxConst = 0
	Status   = "ok"
)

type Headers map[string]string
type AliasHeaders = Headers
type Items []int
type Buf [MaxSize]byte
type Resp struct {
	Status string
}

func literals(keyVar string, idxVar int, b [MaxSize]byte) {
	var arr [MaxSize + 1]int
	_ = Headers{keyVar: "v1", KeyConst: "v2"}
	_ = AliasHeaders{keyVar: "v1"}
	_ = Items{idxVar: 1, IdxConst: 2}
	_ = map[string]map[string]int{"a": {keyVar: 1}}
	_ = []Headers{{keyVar: "v"}}
	_ = []Resp{{Status: Status}}
	_ = []*Resp{{Status: "err"}}
	_ = map[string]*Resp{"a": {Status: "err"}}
	_ = []UnknownExternal{{keyVar: 1}}
	_, _ = arr, b
}
`
	snap, h := highlightSyncForTest(t, src)
	check := func(needle, sub string, occ int, want editor.TokenKind) {
		t.Helper()
		ln := findLineIndex(t, src, needle)
		line := snap.Line(ln)
		toks, _ := h.Tokens(ln, line, nil)
		assertValidTokensForLine(t, line, toks)
		got := tokenKindForOccurrence(t, line, toks, sub, occ)
		if got != want {
			t.Errorf("line %q sub %q (occ %d): got %v, want %v (toks=%+v)", line, sub, occ, got, want, toks)
		}
	}

	// ArrayType length constants
	check("type Buf [MaxSize]byte", "MaxSize", 0, editor.TokenConstant)
	check("func literals(", "MaxSize", 0, editor.TokenConstant)
	check("var arr [MaxSize + 1]int", "MaxSize", 0, editor.TokenConstant)

	// Named map/slice composite literals must NOT treat keys as struct TokenProperty
	check(`_ = Headers{keyVar: "v1", KeyConst: "v2"}`, "Headers", 0, editor.TokenType)
	check(`_ = Headers{keyVar: "v1", KeyConst: "v2"}`, "keyVar", 0, editor.TokenVariable)
	check(`_ = Headers{keyVar: "v1", KeyConst: "v2"}`, "KeyConst", 0, editor.TokenConstant)
	check(`_ = AliasHeaders{keyVar: "v1"}`, "keyVar", 0, editor.TokenVariable)
	check(`_ = Items{idxVar: 1, IdxConst: 2}`, "idxVar", 0, editor.TokenVariable)
	check(`_ = Items{idxVar: 1, IdxConst: 2}`, "IdxConst", 0, editor.TokenConstant)

	// Nested untyped map/slice literals must NOT miscolor variable keys as TokenProperty
	check(`_ = map[string]map[string]int{"a": {keyVar: 1}}`, "keyVar", 0, editor.TokenVariable)
	check(`_ = []Headers{{keyVar: "v"}}`, "keyVar", 0, editor.TokenVariable)
	check(`_ = []UnknownExternal{{keyVar: 1}}`, "keyVar", 0, editor.TokenVariable)

	// Nested untyped struct literals (known struct or pointer-to-struct) DO mark keys as TokenProperty
	check(`_ = []Resp{{Status: Status}}`, "Status", 0, editor.TokenProperty)
	check(`_ = []Resp{{Status: Status}}`, "Status", 1, editor.TokenConstant)
	check(`_ = []*Resp{{Status: "err"}}`, "Status", 0, editor.TokenProperty)
	check(`_ = map[string]*Resp{"a": {Status: "err"}}`, "Status", 0, editor.TokenProperty)
}

func TestGoASTHighlighterEditInvalidatesStaleOverlaysImmediately(t *testing.T) {
	src := "package p\n\nconst MyConst = 1\n\nfunc f() {\n\t_ = MyConst\n}\n"
	lang := EditorLanguageForText("edit.go", src)
	buf := editor.NewBuffer(src)
	buf.SetLanguage(lang)
	oldSnap := buf.Snapshot()
	h := lang.Highlighter(oldSnap, func() {})
	if !h.Highlight(oldSnap.LineCount()-1, time.Second) {
		t.Fatalf("initial sync highlight failed")
	}

	// Verify line 5 has MyConst as TokenConstant before edit.
	toks, final := h.Tokens(5, oldSnap.Line(5), nil)
	if !final || tokenKindForSubstring(t, oldSnap.Line(5), toks, "MyConst") != editor.TokenConstant {
		t.Fatalf("expected MyConst TokenConstant before edit, got final=%v toks=%+v", final, toks)
	}

	// Edit line 5 in place: replace "\t_ = MyConst" with "\t// 你好" (different bytes & UTF-8!).
	line5Start := oldSnap.LineStart(5)
	line5End := oldSnap.LineEnd(5)
	replacement := "\t// 你好"
	buf.Edit(editor.Edit{Start: line5Start, End: line5End, Text: replacement})
	newSnap := buf.Snapshot()
	changes := []editor.Change{{
		OldStart: line5Start,
		OldEnd:   line5End,
		NewStart: line5Start,
		NewEnd:   line5Start + len(replacement),
	}}
	h.Edit(oldSnap, newSnap, changes)

	// Call Tokens() BEFORE Highlight() (simulating bracket matcher or immediate paint).
	// Must NOT apply stale pre-edit offsets and must report final=false!
	line5Text := newSnap.Line(5)
	toksAfterEdit, finalAfterEdit := h.Tokens(5, line5Text, nil)
	if finalAfterEdit {
		t.Fatalf("expected final=false immediately after Edit before Highlight")
	}
	assertValidTokensForLine(t, line5Text, toksAfterEdit)
	if got := tokenKindForSubstring(t, line5Text, toksAfterEdit, "// 你好"); got != editor.TokenComment {
		t.Fatalf("expected modified line to be TokenComment without stale overlay corruption, got %v (toks=%+v)", got, toksAfterEdit)
	}

	// Now insert a new line at line 1 and verify untouched line 2 shifts to line 3 cleanly.
	oldSnap2 := newSnap
	insertAt := oldSnap2.LineStart(1)
	insertText := "// inserted\n"
	buf.Edit(editor.Edit{Start: insertAt, End: insertAt, Text: insertText})
	newSnap2 := buf.Snapshot()
	h.Edit(oldSnap2, newSnap2, []editor.Change{{
		OldStart: insertAt,
		OldEnd:   insertAt,
		NewStart: insertAt,
		NewEnd:   insertAt + len(insertText),
	}})
	// Line 3 is now "const MyConst = 1" (shifted from line 2).
	line3Text := newSnap2.Line(3)
	toksShifted, _ := h.Tokens(3, line3Text, nil)
	assertValidTokensForLine(t, line3Text, toksShifted)
	if got := tokenKindForSubstring(t, line3Text, toksShifted, "MyConst"); got != editor.TokenConstant {
		t.Fatalf("expected shifted untouched line 3 to preserve MyConst TokenConstant, got %v (toks=%+v)", got, toksShifted)
	}

	// After Highlight(), final becomes true again.
	if !h.Highlight(newSnap2.LineCount()-1, time.Second) {
		t.Fatalf("expected Highlight to finish synchronously")
	}
	_, finalNow := h.Tokens(3, line3Text, nil)
	if !finalNow {
		t.Fatalf("expected final=true after Highlight")
	}
}

func TestMergeGoTokenOverlaysUTF8AndBoundsSafety(t *testing.T) {
	line := "\tconst 常量 = \"你好😀\" + MyConst"
	tok := baseGoTokenizer()
	baseToks, _ := tok.Tokenize(line, 0, nil)

	constIdx := strings.Index(line, "常量")
	myConstIdx := strings.Index(line, "MyConst")

	// Feed deliberately malformed / out-of-bounds / mid-UTF8-rune overlays (sorted by start).
	badOvs := []goTokOverlay{
		{start: -5, end: 3, kind: editor.TokenType},                      // negative start
		{start: constIdx + 1, end: constIdx + 4, kind: editor.TokenType}, // splits 3-byte UTF-8 runes in "常量"
		{start: 20, end: 18, kind: editor.TokenConstant},                 // inverted start > end
		{start: myConstIdx, end: myConstIdx + len("MyConst"), kind: editor.TokenConstant},
		{start: len(line) - 2, end: len(line) + 50, kind: editor.TokenType}, // extends past len(line)
	}
	merged := mergeGoTokenOverlays(nil, baseToks, badOvs, line)
	assertValidTokensForLine(t, line, merged)
	if got := tokenKindForSubstring(t, line, merged, "MyConst"); got != editor.TokenConstant {
		t.Fatalf("expected valid MyConst overlay to still apply, got %v (toks=%+v)", got, merged)
	}
	if got := tokenKindForSubstring(t, line, merged, `"你好😀"`); got != editor.TokenString {
		t.Fatalf("expected string literal to remain TokenString, got %v", got)
	}
}

func TestGoASTHighlighterAsyncLargeFileAndTightBudget(t *testing.T) {
	// Build a Go file larger than goASTSyncParseMaxBytes (16 KB) so Highlight uses async parse.
	var sb strings.Builder
	sb.WriteString("package large\n\ntype BigType struct{ Field int }\nconst BigConst = 123\n\n")
	for i := 0; i < 450; i++ {
		fmt.Fprintf(&sb, "func fn%03d(v BigType) int { return v.Field + BigConst + %d }\n", i, i)
	}
	src := sb.String()
	if len(src) <= goASTSyncParseMaxBytes {
		t.Fatalf("expected large test file > %d bytes, got %d", goASTSyncParseMaxBytes, len(src))
	}

	lang := EditorLanguageForText("large.go", src)
	buf := editor.NewBuffer(src)
	buf.SetLanguage(lang)
	snap := buf.Snapshot()

	invalidated := make(chan struct{}, 8)
	h := lang.Highlighter(snap, func() {
		select {
		case invalidated <- struct{}{}:
		default:
		}
	})

	// First Highlight must NOT block for a full parse and should report ready=false.
	if h.Highlight(50, 4*time.Millisecond) {
		t.Fatalf("expected large file Highlight to schedule async parse and return false")
	}
	_, finalBefore := h.Tokens(5, snap.Line(5), nil)
	if finalBefore {
		// Note: async worker could theoretically beat us on a very fast machine;
		// only assert that once invalidated arrives, everything is ready and accurate.
	}

	select {
	case <-invalidated:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for async AST highlighter invalidate callback")
	}

	if !h.Highlight(50, 4*time.Millisecond) {
		t.Fatalf("expected Highlight to report ready=true after async parse completed")
	}
	line5 := snap.Line(5)
	toks, final := h.Tokens(5, line5, nil)
	if !final {
		t.Fatalf("expected final=true after async parse completed")
	}
	assertValidTokensForLine(t, line5, toks)
	if got := tokenKindForSubstring(t, line5, toks, "BigType"); got != editor.TokenType {
		t.Errorf("line 5 BigType: got %v, want TokenType", got)
	}
	if got := tokenKindForSubstring(t, line5, toks, "BigConst"); got != editor.TokenConstant {
		t.Errorf("line 5 BigConst: got %v, want TokenConstant", got)
	}

	// Also verify tight budget (budget=0) forces async path even on a small file.
	smallSrc := "package small\nconst SmallConst = 1\nfunc f() { _ = SmallConst }\n"
	smallBuf := editor.NewBuffer(smallSrc)
	smallBuf.SetLanguage(lang)
	smallSnap := smallBuf.Snapshot()
	smallInv := make(chan struct{}, 4)
	sh := lang.Highlighter(smallSnap, func() {
		select {
		case smallInv <- struct{}{}:
		default:
		}
	})
	if sh.Highlight(smallSnap.LineCount()-1, 0) {
		t.Fatalf("expected budget=0 Highlight to defer to async worker and return false")
	}
	select {
	case <-smallInv:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for small-file tight-budget async invalidate")
	}
	if !sh.Highlight(smallSnap.LineCount()-1, 4*time.Millisecond) {
		t.Fatalf("expected Highlight ready=true after async parse")
	}
	line2 := smallSnap.Line(2)
	toks2, final2 := sh.Tokens(2, line2, nil)
	if !final2 || tokenKindForSubstring(t, line2, toks2, "SmallConst") != editor.TokenConstant {
		t.Fatalf("expected SmallConst TokenConstant (final=%v, toks=%+v)", final2, toks2)
	}
}

func TestGoASTHighlighterConcurrentEditHighlightTokensRace(t *testing.T) {
	// Build a file > 16 KB to actively exercise background async workers alongside
	// concurrent Edit, Highlight, and Tokens calls under -race.
	var sb strings.Builder
	sb.WriteString("package race\n\ntype Item struct{ ID int }\nconst Base = 10\n\n")
	for i := 0; i < 420; i++ {
		fmt.Fprintf(&sb, "func work%03d(it Item) int { return it.ID + Base + %d }\n", i, i)
	}
	baseSrc := sb.String()

	lang := EditorLanguageForText("race.go", baseSrc)
	buf := editor.NewBuffer(baseSrc)
	buf.SetLanguage(lang)
	snap := buf.Snapshot()

	var invCount atomic.Int64
	h := lang.Highlighter(snap, func() {
		invCount.Add(1)
	})

	var snapMu sync.RWMutex
	curSnap := snap

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Writer goroutine performing rapid edits (both async and sync trigger).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			snapMu.Lock()
			oldS := curSnap
			pos := oldS.LineStart(5)
			end := oldS.LineEnd(5)
			rep := fmt.Sprintf("func work000(it Item) int { return it.ID + Base + %d }", i)
			buf.Edit(editor.Edit{Start: pos, End: end, Text: rep})
			newS := buf.Snapshot()
			curSnap = newS
			snapMu.Unlock()

			h.Edit(oldS, newS, []editor.Change{{
				OldStart: pos,
				OldEnd:   end,
				NewStart: pos,
				NewEnd:   pos + len(rep),
			}})
			h.Highlight(20, 4*time.Millisecond)
		}
		close(stop)
	}()

	// Concurrent reader goroutines calling Highlight and Tokens continuously.
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				snapMu.RLock()
				s := curSnap
				snapMu.RUnlock()
				h.Highlight(min(s.LineCount()-1, 30), time.Millisecond)
				lineIdx := (id * 3) % s.LineCount()
				text := s.Line(lineIdx)
				toks, _ := h.Tokens(lineIdx, text, nil)
				assertValidTokensForLine(t, text, toks)
			}
		}(g)
	}

	wg.Wait()

	// Wait briefly for the final async parse to settle and verify accuracy.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snapMu.RLock()
		s := curSnap
		snapMu.RUnlock()
		if h.Highlight(20, 4*time.Millisecond) {
			line5 := s.Line(5)
			toks, final := h.Tokens(5, line5, nil)
			if final {
				assertValidTokensForLine(t, line5, toks)
				if got := tokenKindForSubstring(t, line5, toks, "Item"); got != editor.TokenType {
					t.Fatalf("after concurrent edits, Item got %v want TokenType", got)
				}
				if got := tokenKindForSubstring(t, line5, toks, "Base"); got != editor.TokenConstant {
					t.Fatalf("after concurrent edits, Base got %v want TokenConstant", got)
				}
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for final async highlight after concurrent edits (invalidations=%d)", invCount.Load())
}

func TestHighlightGoSourceHelperMultilineAndAST(t *testing.T) {
	src := strings.Join([]string{
		"package preview",
		"",
		"type Widget struct {",
		"\tName string",
		"}",
		"",
		"const DefaultName = \"w\"",
		"",
		"/*",
		"Widget and DefaultName inside block comment",
		"*/",
		"const RawDoc = `",
		"Widget and DefaultName inside raw string",
		"`",
		"",
		"func Build[T any](w *Widget) Widget {",
		"\treturn Widget{Name: DefaultName}",
		"}",
	}, "\n")

	all := HighlightGoSource(src)
	lines := strings.Split(src, "\n")
	if len(all) != len(lines) {
		t.Fatalf("len(all) = %d, want %d", len(all), len(lines))
	}
	for i, line := range lines {
		assertValidTokensForLine(t, line, all[i])
	}

	check := func(lineIdx int, sub string, want editor.TokenKind) {
		t.Helper()
		got := tokenKindForSubstring(t, lines[lineIdx], all[lineIdx], sub)
		if got != want {
			t.Errorf("line %d (%q) sub %q: got %v, want %v (toks=%+v)", lineIdx, lines[lineIdx], sub, got, want, all[lineIdx])
		}
	}

	check(2, "Widget", editor.TokenType)
	check(3, "Name", editor.TokenProperty)
	check(6, "DefaultName", editor.TokenConstant)
	// Multi-line block comment preserved
	check(9, "Widget", editor.TokenComment)
	check(9, "DefaultName", editor.TokenComment)
	// Multi-line raw string preserved
	check(11, "RawDoc", editor.TokenConstant)
	check(12, "Widget", editor.TokenString)
	check(12, "DefaultName", editor.TokenString)
	// AST tokens after multi-line constructs
	check(15, "Build", editor.TokenFunction)
	check(15, "T", editor.TokenType)
	check(15, "Widget", editor.TokenType)
	check(16, "Widget", editor.TokenType)
	check(16, "Name", editor.TokenProperty)
	check(16, "DefaultName", editor.TokenConstant)

	// Verify CRLF line endings align byte offsets cleanly.
	crlfSrc := "package p\r\ntype Foo struct{}\r\nvar _ Foo\r\n"
	crlfLines := strings.Split(crlfSrc, "\n")
	crlfToks := HighlightGoSource(crlfSrc)
	if len(crlfToks) != len(crlfLines) {
		t.Fatalf("CRLF len = %d, want %d", len(crlfToks), len(crlfLines))
	}
	assertValidTokensForLine(t, crlfLines[1], crlfToks[1])
	if got := tokenKindForSubstring(t, crlfLines[1], crlfToks[1], "Foo"); got != editor.TokenType {
		t.Fatalf("CRLF line 1 Foo: got %v, want TokenType", got)
	}
	if got := tokenKindForSubstring(t, crlfLines[2], crlfToks[2], "Foo"); got != editor.TokenType {
		t.Fatalf("CRLF line 2 Foo: got %v, want TokenType", got)
	}

	// Verify concurrent calls are race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := HighlightGoSource(src)
			if len(got) != len(lines) {
				t.Errorf("concurrent len=%d want %d", len(got), len(lines))
			}
		}()
	}
	wg.Wait()
}
