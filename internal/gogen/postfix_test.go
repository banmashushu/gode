package gogen

import (
	"strings"
	"testing"
)

// parseCursor splits a test fixture containing a single `|` cursor marker into
// (srcBytes, cursorOffset).
func parseCursor(t *testing.T, fixture string) ([]byte, int) {
	t.Helper()
	idx := strings.IndexByte(fixture, '|')
	if idx < 0 {
		t.Fatalf("fixture missing '|' cursor marker:\n%s", fixture)
	}
	if strings.IndexByte(fixture[idx+1:], '|') >= 0 {
		t.Fatalf("fixture has multiple '|' cursor markers:\n%s", fixture)
	}
	clean := fixture[:idx] + fixture[idx+1:]
	return []byte(clean), idx
}

func applyCandidate(src []byte, cursorOffset int, c PostfixCandidate) (result string, caretOffset int) {
	var b strings.Builder
	b.Write(src[:c.ExprStart])
	b.WriteString(c.RenderedText)
	b.Write(src[cursorOffset:])
	return b.String(), c.ExprStart + c.CaretDelta
}

func findCandidate(t *testing.T, cands []PostfixCandidate, id string) PostfixCandidate {
	t.Helper()
	for _, c := range cands {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("candidate %q not found in %#v", id, cands)
	return PostfixCandidate{}
}

func TestMatchPostfix_All11SuffixesAndCaret(t *testing.T) {
	fixture := "package p\n\nfunc f() error {\n\t\tusers.|\n}\n"
	src, cur := parseCursor(t, fixture)

	cands := MatchPostfix(src, cur)
	wantOrder := []string{"if", "else", "nn", "nil", "err", "for", "forr", "var", "return", "len", "print"}
	if len(cands) != len(wantOrder) {
		t.Fatalf("MatchPostfix() returned %d candidates, want %d", len(cands), len(wantOrder))
	}

	for i, id := range wantOrder {
		c := cands[i]
		if c.ID != id || c.Suffix != id {
			t.Errorf("cand[%d] = (%q, %q), want %q", i, c.ID, c.Suffix, id)
		}
		if c.Expr != "users" {
			t.Errorf("cand[%s].Expr = %q, want %q", id, c.Expr, "users")
		}
		if strings.ContainsRune(c.RenderedText, '│') {
			t.Errorf("cand[%s].RenderedText contains literal caret marker: %q", id, c.RenderedText)
		}
		if c.CaretDelta < 0 || c.CaretDelta > len(c.RenderedText) {
			t.Errorf("cand[%s].CaretDelta = %d out of bounds [0, %d]", id, c.CaretDelta, len(c.RenderedText))
		}
		if c.DotOffset != cur-1 {
			t.Errorf("cand[%s].DotOffset = %d, want %d", id, c.DotOffset, cur-1)
		}
	}

	// Verify exact rendered text + caret positions for every suffix.
	cases := []struct {
		id          string
		wantWithBar string // RenderedText with '|' at CaretDelta
		wantImport  string
	}{
		{"if", "if users {\n\t\t\t|\n\t\t}", ""},
		{"else", "if !users {\n\t\t\t|\n\t\t}", ""},
		{"nn", "if users != nil {\n\t\t\t|\n\t\t}", ""},
		{"nil", "if users == nil {\n\t\t\t|\n\t\t}", ""},
		{"err", "if users != nil {\n\t\t\treturn users|\n\t\t}", ""},
		{"for", "for i := 0; i < users; i++ {\n\t\t\t|\n\t\t}", ""},
		{"forr", "for _, user := range users {\n\t\t\t|\n\t\t}", ""},
		{"var", "v| := users", ""},
		{"return", "return users|", ""},
		{"len", "len(users)|", ""},
		{"print", `fmt.Printf("%+v\n", users)|`, "fmt"},
	}

	for _, tc := range cases {
		c := findCandidate(t, cands, tc.id)
		gotWithBar := c.RenderedText[:c.CaretDelta] + "|" + c.RenderedText[c.CaretDelta:]
		if gotWithBar != tc.wantWithBar {
			t.Errorf("[%s] rendered+caret =\n%q\nwant:\n%q", tc.id, gotWithBar, tc.wantWithBar)
		}
		if c.AutoImportPkg != tc.wantImport {
			t.Errorf("[%s] AutoImportPkg = %q, want %q", tc.id, c.AutoImportPkg, tc.wantImport)
		}
	}
}

func TestMatchPostfix_PrefixFiltering(t *testing.T) {
	src, cur := parseCursor(t, "package p\nfunc f() {\n\titems.F|\n}\n")
	cands := MatchPostfix(src, cur)
	if len(cands) != 2 || cands[0].ID != "for" || cands[1].ID != "forr" {
		t.Fatalf("prefix 'F' got %#v, want [for, forr]", cands)
	}

	src2, cur2 := parseCursor(t, "package p\nfunc f() {\n\titems.n|\n}\n")
	cands2 := MatchPostfix(src2, cur2)
	if len(cands2) != 2 || cands2[0].ID != "nn" || cands2[1].ID != "nil" {
		t.Fatalf("prefix 'n' got %#v, want [nn, nil]", cands2)
	}

	src3, cur3 := parseCursor(t, "package p\nfunc f() {\n\titems.xyz|\n}\n")
	if got := MatchPostfix(src3, cur3); len(got) != 0 {
		t.Fatalf("unknown prefix 'xyz' got %#v, want empty", got)
	}
}

func TestMatchPostfix_ErrReturnSignatures(t *testing.T) {
	tests := []struct {
		name        string
		fixture     string
		wantWithBar string
	}{
		{
			name:        "single error with plain ident",
			fixture:     "package p\nfunc f() error {\n\terr.err|\n}\n",
			wantWithBar: "if err != nil {\n\t\treturn err|\n\t}",
		},
		{
			name:        "single error with call expr",
			fixture:     "package p\nfunc f() error {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn err|\n\t}",
		},
		{
			name:        "pointer and error",
			fixture:     "package p\ntype Order struct{}\nfunc f() (*Order, error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn nil, err|\n\t}",
		},
		{
			name:        "primitives and error",
			fixture:     "package p\nfunc f() (int, string, bool, error) {\n\terr.err|\n}\n",
			wantWithBar: "if err != nil {\n\t\treturn 0, \"\", false, err|\n\t}",
		},
		{
			name:        "struct value and error",
			fixture:     "package p\ntype User struct{}\nfunc f() (User, error) {\n\terr.err|\n}\n",
			wantWithBar: "if err != nil {\n\t\treturn User{}, err|\n\t}",
		},
		{
			name:        "named returns",
			fixture:     "package p\nfunc f() (res int, err error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn 0, err|\n\t}",
		},
		{
			name:        "grouped named returns",
			fixture:     "package p\nfunc f() (a, b int, err error) {\n\tparseErr.err|\n}\n",
			wantWithBar: "if parseErr != nil {\n\t\treturn 0, 0, parseErr|\n\t}",
		},
		{
			name:        "no return values",
			fixture:     "package p\nfunc f() {\n\terr.err|\n}\n",
			wantWithBar: "if err != nil {\n\t\t|\n\t}",
		},
		{
			name:        "non-error return only",
			fixture:     "package p\nfunc f() int {\n\terr.err|\n}\n",
			wantWithBar: "if err != nil {\n\t\t|\n\t}",
		},
		{
			name: "inner FuncLit wins over outer FuncDecl",
			fixture: `package p
func outer() error {
	fn := func() (string, error) {
		doWork().err|
	}
	_ = fn
	return nil
}
`,
			wantWithBar: "if err := doWork(); err != nil {\n\t\t\treturn \"\", err|\n\t\t}",
		},
		{
			name: "same-file named basic and slice types",
			fixture: `package p
type Status int
type Items []string
func f() (Status, Items, error) {
	save().err|
}
`,
			wantWithBar: "if err := save(); err != nil {\n\t\treturn 0, nil, err|\n\t}",
		},
		{
			name: "generic function type param",
			fixture: `package p
func load[T any]() (T, error) {
	fetch().err|
}
`,
			wantWithBar: "if err := fetch(); err != nil {\n\t\treturn *new(T), err|\n\t}",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src, cur := parseCursor(t, tc.fixture)
			cands := MatchPostfix(src, cur)
			c := findCandidate(t, cands, "err")
			gotWithBar := c.RenderedText[:c.CaretDelta] + "|" + c.RenderedText[c.CaretDelta:]
			if gotWithBar != tc.wantWithBar {
				t.Errorf("got:\n%q\nwant:\n%q", gotWithBar, tc.wantWithBar)
			}
		})
	}
}

func TestMatchPostfix_ForrSingularNames(t *testing.T) {
	tests := []struct {
		expr    string
		wantVar string
	}{
		{"users", "user"},
		{"items", "item"},
		{"req.Items", "item"},
		{"entries", "entry"},
		{"boxes", "box"},
		{"statuses", "status"},
		{"userIDs", "userID"},
		{"types", "v"},
		{"status", "v"},
		{"data", "v"},
		{"[]int{1, 2}", "v"},
	}

	for _, tc := range tests {
		fixture := "package p\nfunc f() {\n\t" + tc.expr + ".forr|\n}\n"
		src, cur := parseCursor(t, fixture)
		cands := MatchPostfix(src, cur)
		c := findCandidate(t, cands, "forr")
		wantPrefix := "for _, " + tc.wantVar + " := range " + tc.expr + " {"
		if !strings.HasPrefix(c.RenderedText, wantPrefix) {
			t.Errorf("expr=%q -> got %q, want prefix %q", tc.expr, c.RenderedText, wantPrefix)
		}
	}
}

func TestMatchPostfix_ComplexExpressionsAndDelimiters(t *testing.T) {
	tests := []struct {
		name     string
		fixture  string
		suffix   string
		wantExpr string
		wantLine string // full resulting file text
	}{
		{
			name:     "nested call with parens inside string",
			fixture:  "package p\nfunc f() {\n\tgetUser(ctx, \"a(b\", m[k]).nn|\n}\n",
			suffix:   "nn",
			wantExpr: `getUser(ctx, "a(b", m[k])`,
			wantLine: "package p\nfunc f() {\n\tif getUser(ctx, \"a(b\", m[k]) != nil {\n\t\t\n\t}\n}\n",
		},
		{
			name:     "return delimiter before len",
			fixture:  "package p\nfunc f() int {\n\treturn items.len|\n}\n",
			suffix:   "len",
			wantExpr: "items",
			wantLine: "package p\nfunc f() int {\n\treturn len(items)\n}\n",
		},
		{
			name:     "define delimiter before len",
			fixture:  "package p\nfunc f() {\n\tn := items.len|\n}\n",
			suffix:   "len",
			wantExpr: "items",
			wantLine: "package p\nfunc f() {\n\tn := len(items)\n}\n",
		},
		{
			name:     "call arg delimiter after comma",
			fixture:  "package p\nfunc f() {\n\tfmt.Println(a, items.len|)\n}\n",
			suffix:   "len",
			wantExpr: "items",
			wantLine: "package p\nfunc f() {\n\tfmt.Println(a, len(items))\n}\n",
		},
		{
			name:     "channel send delimiter",
			fixture:  "package p\nfunc f() {\n\tch <- items.len|\n}\n",
			suffix:   "len",
			wantExpr: "items",
			wantLine: "package p\nfunc f() {\n\tch <- len(items)\n}\n",
		},
		{
			name:     "channel receive expression",
			fixture:  "package p\nfunc f() {\n\t<-ch.nn|\n}\n",
			suffix:   "nn",
			wantExpr: "<-ch",
			wantLine: "package p\nfunc f() {\n\tif <-ch != nil {\n\t\t\n\t}\n}\n",
		},
		{
			name:     "composite literal var",
			fixture:  "package p\nfunc f() {\n\tUser{Name: \"a\"}.var|\n}\n",
			suffix:   "var",
			wantExpr: `User{Name: "a"}`,
			wantLine: "package p\nfunc f() {\n\tv := User{Name: \"a\"}\n}\n",
		},
		{
			name:     "binary expr else wraps parens",
			fixture:  "package p\nfunc f() {\n\ta && b.else|\n}\n",
			suffix:   "else",
			wantExpr: "a && b",
			wantLine: "package p\nfunc f() {\n\tif !(a && b) {\n\t\t\n\t}\n}\n",
		},
		{
			name:     "string literal allowed after closing quote",
			fixture:  "package p\nfunc f() {\n\t\"hello\".len|\n}\n",
			suffix:   "len",
			wantExpr: `"hello"`,
			wantLine: "package p\nfunc f() {\n\tlen(\"hello\")\n}\n",
		},
		{
			name:     "after block comment allowed",
			fixture:  "package p\nfunc f() {\n\t/* ok */ flag.if|\n}\n",
			suffix:   "if",
			wantExpr: "flag",
			wantLine: "package p\nfunc f() {\n\t/* ok */ if flag {\n\t\t\n\t}\n}\n",
		},
		{
			name:     "func literal IIFE",
			fixture:  "package p\nfunc f() {\n\tfunc() int { return 1 }().var|\n}\n",
			suffix:   "var",
			wantExpr: "func() int { return 1 }()",
			wantLine: "package p\nfunc f() {\n\tv := func() int { return 1 }()\n}\n",
		},
		{
			name:     "multiline call expression",
			fixture:  "package p\nfunc f() error {\n\tsave(\n\t\tctx,\n\t).err|\n}\n",
			suffix:   "err",
			wantExpr: "save(\n\t\tctx,\n\t)",
			wantLine: "package p\nfunc f() error {\n\tif err := save(\n\t\tctx,\n\t); err != nil {\n\t\treturn err\n\t}\n}\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src, cur := parseCursor(t, tc.fixture)
			cands := MatchPostfix(src, cur)
			c := findCandidate(t, cands, tc.suffix)
			if c.Expr != tc.wantExpr {
				t.Errorf("Expr = %q, want %q", c.Expr, tc.wantExpr)
			}
			got, _ := applyCandidate(src, cur, c)
			if got != tc.wantLine {
				t.Errorf("applied result =\n%q\nwant:\n%q", got, tc.wantLine)
			}
		})
	}
}

func TestMatchPostfix_RejectInvalidContexts(t *testing.T) {
	rejects := []struct {
		name    string
		fixture string
	}{
		{"inside double-quoted string", "package p\nfunc f() {\n\ts := \"hello.if|\"\n}\n"},
		{"inside escaped string", "package p\nfunc f() {\n\ts := \"hi \\\"foo.if|\"\n}\n"},
		{"inside raw string", "package p\nfunc f() {\n\ts := `multi\nline.if|`\n}\n"},
		{"inside rune literal", "package p\nfunc f() {\n\tr := 'a.if|'\n}\n"},
		{"inside line comment", "package p\nfunc f() {\n\t// flag.if|\n}\n"},
		{"inside block comment", "package p\nfunc f() {\n\t/* flag.if| */\n}\n"},
		{"bare dot at line start", "package p\nfunc f() {\n\t.if|\n}\n"},
		{"space before dot", "package p\nfunc f() {\n\tflag .if|\n}\n"},
		{"double dot", "package p\nfunc f() {\n\tflag..if|\n}\n"},
		{"ellipsis", "package p\nfunc f() {\n\targs...if|\n}\n"},
		{"package decl", "package foo.if|\n"},
		{"type decl", "package p\ntype Foo.if|\n"},
		{"var decl", "package p\nvar x.if|\n"},
		{"func decl", "package p\nfunc foo.if|\n"},
		{"method decl", "package p\nfunc (s *S) Foo.if|\n"},
		{"bare slice type", "package p\nfunc f() {\n\t[]int.forr|\n}\n"},
		{"bare map type", "package p\nfunc f() {\n\tmap[string]int.forr|\n}\n"},
		{"bare struct type", "package p\nfunc f() {\n\tstruct{}.var|\n}\n"},
		{"dangling operator", "package p\nfunc f() {\n\t1 + .if|\n}\n"},
	}

	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			src, cur := parseCursor(t, tc.fixture)
			if got := MatchPostfix(src, cur); len(got) != 0 {
				t.Errorf("expected nil/empty for %s, got %#v", tc.name, got)
			}
		})
	}
}

func TestMatchPostfix_StatementDelimitersAndNumericLiterals(t *testing.T) {
	// 1. Statement-level templates must NOT trigger in expression contexts.
	stmtRejects := []struct {
		name    string
		fixture string
	}{
		{"return x.if", "package p\nfunc f() bool {\n\treturn x.if|\n}\n"},
		{"return x.err", "package p\nfunc f() error {\n\treturn x.err|\n}\n"},
		{"return x.var", "package p\nfunc f() int {\n\treturn x.var|\n}\n"},
		{"return x.return", "package p\nfunc f() int {\n\treturn x.return|\n}\n"},
		{"return x.for", "package p\nfunc f() int {\n\treturn x.for|\n}\n"},
		{"return x.forr", "package p\nfunc f() int {\n\treturn x.forr|\n}\n"},
		{"return x.print", "package p\nfunc f() int {\n\treturn x.print|\n}\n"},
		{"call arg after comma foo(a, x.for)", "package p\nfunc f() {\n\tfoo(a, x.for|)\n}\n"},
		{"call arg after lparen foo(x.if)", "package p\nfunc f() {\n\tfoo(x.if|)\n}\n"},
		{"multiline call arg foo(\\n\\tx.if)", "package p\nfunc f() {\n\tfoo(\n\t\tx.if|\n\t)\n}\n"},
		{"if cond if x.if", "package p\nfunc f() {\n\tif x.if|\n}\n"},
		{"define rhs n := x.var", "package p\nfunc f() {\n\tn := x.var|\n}\n"},
		{"assign rhs n = x.err", "package p\nfunc f() {\n\tn = x.err|\n}\n"},
		{"if init semicolon header", "package p\nfunc f() {\n\tif a := 1; x.if|\n}\n"},
		{"struct literal key colon", "package p\nfunc f() {\n\tu := User{Name: x.if|}\n}\n"},
		{"slice colon", "package p\nfunc f() {\n\ty := s[i:x.if|]\n}\n"},
		// Numeric literals must NEVER trigger postfix completions.
		{"int literal 1.e", "package p\nfunc f() {\n\t1.e|\n}\n"},
		{"int literal 42.i", "package p\nfunc f() {\n\t42.i|\n}\n"},
		{"float literal 3.14", "package p\nfunc f() {\n\t3.14|\n}\n"},
		{"float literal 3.14.if", "package p\nfunc f() {\n\t3.14.if|\n}\n"},
		{"bare int dot 1.", "package p\nfunc f() {\n\t1.|\n}\n"},
		{"binary expr ending with int literal a + 1.e", "package p\nfunc f() {\n\tx := a + 1.e|\n}\n"},
		{"hex int literal 0xff.var", "package p\nfunc f() {\n\t0xff.var|\n}\n"},
		{"imag literal 1i.var", "package p\nfunc f() {\n\t1i.var|\n}\n"},
	}
	for _, tc := range stmtRejects {
		t.Run(tc.name, func(t *testing.T) {
			src, cur := parseCursor(t, tc.fixture)
			if got := MatchPostfix(src, cur); len(got) != 0 {
				t.Errorf("expected empty candidates for %s, got %#v", tc.name, got)
			}
		})
	}

	// 2. After `return items.|` (empty prefix), ONLY expression-level `.len` is offered.
	srcRet, curRet := parseCursor(t, "package p\nfunc f() int {\n\treturn items.|\n}\n")
	candsRet := MatchPostfix(srcRet, curRet)
	if len(candsRet) != 1 || candsRet[0].ID != "len" {
		t.Fatalf("after `return items.` expected only [len], got %#v", candsRet)
	}

	// 3. Valid statement-start delimiters (`;`, `{`, `:`, FuncLit inside call) MUST still trigger statement templates.
	stmtAllows := []struct {
		name    string
		fixture string
		suffix  string
	}{
		{"after semicolon", "package p\nfunc f() {\n\ta := 1; flag.if|\n}\n", "if"},
		{"after block lbrace", "package p\nfunc f() {\n\tif ok { flag.if| }\n}\n", "if"},
		{"after case colon", "package p\nfunc f(v int) {\n\tswitch v {\n\tcase 1: flag.if|\n\t}\n}\n", "if"},
		{"after default colon", "package p\nfunc f(v int) {\n\tswitch v {\n\tdefault: flag.if|\n\t}\n}\n", "if"},
		{"after label colon", "package p\nfunc f() {\n\tloop: flag.if|\n}\n", "if"},
		{"inside FuncLit within call parens", "package p\nfunc f() {\n\trun(\"x\", func() {\n\t\tflag.if|\n\t})\n}\n", "if"},
	}
	for _, tc := range stmtAllows {
		t.Run(tc.name, func(t *testing.T) {
			src, cur := parseCursor(t, tc.fixture)
			cands := MatchPostfix(src, cur)
			findCandidate(t, cands, tc.suffix)
		})
	}
}

func TestMatchPostfix_ErrZeroValuesForQualifiedAndGenericTypes(t *testing.T) {
	tests := []struct {
		name        string
		fixture     string
		wantWithBar string
	}{
		{
			name:        "io.Reader returns nil",
			fixture:     "package p\nimport \"io\"\nfunc f() (io.Reader, error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn nil, err|\n\t}",
		},
		{
			name:        "io.Writer and io.Closer return nil",
			fixture:     "package p\nimport \"io\"\nfunc f() (io.Writer, io.Closer, error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn nil, nil, err|\n\t}",
		},
		{
			name:        "context.Context returns nil",
			fixture:     "package p\nimport \"context\"\nfunc f() (context.Context, error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn nil, err|\n\t}",
		},
		{
			name:        "http.Handler and http.ResponseWriter return nil",
			fixture:     "package p\nimport \"net/http\"\nfunc f() (http.Handler, http.ResponseWriter, error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn nil, nil, err|\n\t}",
		},
		{
			name:        "aliased net/http Handler returns nil",
			fixture:     "package p\nimport stdhttp \"net/http\"\nfunc f() (stdhttp.Handler, error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn nil, err|\n\t}",
		},
		{
			name:        "fs.FS returns nil",
			fixture:     "package p\nimport \"io/fs\"\nfunc f() (fs.FS, error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn nil, err|\n\t}",
		},
		{
			name:        "time.Duration returns 0 and time.Time returns time.Time{}",
			fixture:     "package p\nimport \"time\"\nfunc f() (time.Duration, time.Time, error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn 0, time.Time{}, err|\n\t}",
		},
		{
			name:        "unknown qualified type uses *new(pkg.Type)",
			fixture:     "package p\nfunc f() (custom.Mystery, error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn *new(custom.Mystery), err|\n\t}",
		},
		{
			name:        "unknown generic type uses *new(Box[int])",
			fixture:     "package p\nfunc f() (Box[int], error) {\n\tsave().err|\n}\n",
			wantWithBar: "if err := save(); err != nil {\n\t\treturn *new(Box[int]), err|\n\t}",
		},
		{
			name: "same-file generic struct uses Box[int]{}",
			fixture: `package p
type Box[T any] struct{ V T }
func f() (Box[int], error) {
	save().err|
}
`,
			wantWithBar: "if err := save(); err != nil {\n\t\treturn Box[int]{}, err|\n\t}",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src, cur := parseCursor(t, tc.fixture)
			cands := MatchPostfix(src, cur)
			c := findCandidate(t, cands, "err")
			gotWithBar := c.RenderedText[:c.CaretDelta] + "|" + c.RenderedText[c.CaretDelta:]
			if gotWithBar != tc.wantWithBar {
				t.Errorf("got:\n%q\nwant:\n%q", gotWithBar, tc.wantWithBar)
			}
		})
	}

	// Verify that expanded `.err` snippets actually type-check with real stdlib interfaces,
	// scalar aliases, and cross-package/generic types.
	typeCheckFixture := `package p

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"time"
)

type Box[T any] interface{ Get() T }

func save() error { return nil }

func f() (io.Reader, context.Context, http.Handler, fs.FS, time.Duration, Box[int], error) {
	save().err|
	return nil, nil, nil, nil, 0, nil, nil
}
`
	src, cur := parseCursor(t, typeCheckFixture)
	c := findCandidate(t, MatchPostfix(src, cur), "err")
	expanded, _ := applyCandidate(src, cur, c)
	assertTypeChecksGoPackage(t, map[string]string{"p.go": expanded}, nil)
}
