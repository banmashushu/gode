package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/lsp"
)

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func offsetOfSubstring(t *testing.T, src, substr string) int {
	t.Helper()
	idx := strings.Index(src, substr)
	if idx < 0 {
		t.Fatalf("substring %q not found in source", substr)
	}
	return idx
}

func offsetOfLastSubstring(t *testing.T, src, substr string) int {
	t.Helper()
	idx := strings.LastIndex(src, substr)
	if idx < 0 {
		t.Fatalf("substring %q not found in source", substr)
	}
	return idx
}

func navAt(t *testing.T, eng *Engine, doc *Document, off int) *SmartNavResult {
	t.Helper()
	snap := doc.Buffer.Snapshot()
	return eng.astNavigateAtOffset(context.Background(), doc, snap, snap.Version(), off, "test")
}

func newTestEngine(t *testing.T, root string) *Engine {
	t.Helper()
	eng, err := New(root, "headless")
	if err != nil {
		t.Fatalf("New engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func TestIdentifierRangeAtSnapshot_UTF8AndEmoji(t *testing.T) {
	if s, e, sym := IdentifierRangeAtOffset(nil, 5); s != 0 || e != 0 || sym != "" {
		t.Fatalf("nil buf: got (%d,%d,%q)", s, e, sym)
	}

	src := "package demo\nconst 问候 = \"你好🚀\"; var targetVar = 123\n// 🚀🔥 comment\n"
	buf := editor.NewBuffer(src)
	snap := buf.Snapshot()

	// Chinese identifier.
	cnOff := offsetOfSubstring(t, src, "问候")
	s, e, sym := IdentifierRangeAtSnapshot(snap, cnOff+1) // middle byte of '问'
	if sym != "问候" || s != cnOff || e != cnOff+len("问候") {
		t.Fatalf("chinese ident: got (%d,%d,%q), want (%d,%d,%q)", s, e, sym, cnOff, cnOff+len("问候"), "问候")
	}

	// ASCII identifier after Chinese + 4-byte emoji.
	tvOff := offsetOfSubstring(t, src, "targetVar")
	s, e, sym = IdentifierRangeAtSnapshot(snap, tvOff+len("targetVar")) // immediately after identifier
	if sym != "targetVar" || s != tvOff || e != tvOff+len("targetVar") {
		t.Fatalf("after targetVar: got (%d,%d,%q), want (%d,%d,%q)", s, e, sym, tvOff, tvOff+len("targetVar"), "targetVar")
	}

	// Numeric literal rejected.
	numOff := offsetOfSubstring(t, src, "123")
	_, _, sym = IdentifierRangeAtSnapshot(snap, numOff+1)
	if sym != "" {
		t.Fatalf("numeric literal should return empty sym, got %q", sym)
	}

	// Cursor inside 4-byte emoji aligns cleanly to rune start and returns empty sym.
	emojiOff := offsetOfSubstring(t, src, "🚀")
	s, e, sym = IdentifierRangeAtSnapshot(snap, emojiOff+2)
	if sym != "" || s != emojiOff || e != emojiOff {
		t.Fatalf("inside emoji: got (%d,%d,%q), want (%d,%d,%q)", s, e, sym, emojiOff, emojiOff, "")
	}
}

func TestGoASTNav_SameFileScopesAndDecls(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "go.mod"), "module example.com/demo\n\ngo 1.22\n")
	mustWriteFile(t, filepath.Join(root, "sub", "sub.go"), "package sub\n\nfunc Hello() {}\n")

	mainSrc := `package main

import (
	"example.com/demo/sub"
)

const TopConst = 7

var TopVar = TopConst

type Runner interface {
	Run() error
}

type Worker struct {
	id int
}

func (w *Worker) Work(arg int) (out int) {
	local := arg + TopVar
	{
		local := local + 1 // RHS refers to outer local
		_ = local
	}
	if x := 10; x > 0 {
		_ = x
	}
	for i := 0; i < 3; i++ {
		_ = i
	}
	fn := func(p int) int {
		return p + local
	}
	_ = fn(out)
	sub.Hello()
	// TopConst inside comment
	_ = "TopVar inside string"
	return out
}
`
	mainPath := filepath.Join(root, "main.go")
	mustWriteFile(t, mainPath, mainSrc)

	eng := newTestEngine(t, root)
	doc, err := eng.GetOrOpenDocument(mainPath)
	if err != nil {
		t.Fatalf("open main.go: %v", err)
	}

	// 1. Import string literal -> sub/sub.go:1:1
	impOff := offsetOfSubstring(t, mainSrc, "example.com/demo/sub") + 3
	res := navAt(t, eng, doc, impOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil {
		t.Fatalf("import jump failed: %+v", res)
	}
	if !sameCleanDir(filepath.Dir(res.Direct.Path), filepath.Join(root, "sub")) || filepath.Base(res.Direct.Path) != "sub.go" || res.Direct.Line != 1 || res.Direct.Col != 1 {
		t.Fatalf("import target mismatch: %+v", res.Direct)
	}

	// 2. Self-declarations: const, var, interface, interface method, struct, method, field.
	for _, declCase := range []struct {
		name   string
		substr string
		offset int
	}{
		{"TopConst", "const TopConst", len("const ")},
		{"TopVar", "var TopVar", len("var ")},
		{"Runner", "type Runner", len("type ")},
		{"Run", "Run() error", 0},
		{"Worker", "type Worker", len("type ")},
		{"Work", ") Work(", len(") ")},
		{"id", "\tid int", 1},
	} {
		off := offsetOfSubstring(t, mainSrc, declCase.substr) + declCase.offset
		r := navAt(t, eng, doc, off)
		if !r.IsSelfDeclaration || r.Confidence != NavConfidenceExact || r.Direct == nil {
			t.Fatalf("self-decl %s: got %+v", declCase.name, r)
		}
	}

	// 3. Receiver type `Worker` in `func (w *Worker) Work` jumps to `type Worker`, NOT self-decl!
	recvTypeOff := offsetOfSubstring(t, mainSrc, "(w *Worker)") + len("(w *")
	res = navAt(t, eng, doc, recvTypeOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.IsSelfDeclaration {
		t.Fatalf("receiver type jump: got %+v", res)
	}
	wantWorkerLine := doc.Buffer.Pos(offsetOfSubstring(t, mainSrc, "type Worker")).Line + 1
	if res.Direct.Line != wantWorkerLine {
		t.Fatalf("receiver type line: got %d, want %d", res.Direct.Line, wantWorkerLine)
	}

	// 4. Inner-to-outer shadowing:
	//    In `local := local + 1`:
	//    - RHS `local` must jump to OUTER `local := arg + TopVar`!
	//    - `_ = local` inside inner block must jump to INNER `local := local + 1`!
	outerLocalLine := doc.Buffer.Pos(offsetOfSubstring(t, mainSrc, "local := arg")).Line + 1
	innerLocalLine := doc.Buffer.Pos(offsetOfSubstring(t, mainSrc, "local := local + 1")).Line + 1

	rhsLocalOff := offsetOfSubstring(t, mainSrc, "local := local + 1") + len("local := ")
	res = navAt(t, eng, doc, rhsLocalOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != outerLocalLine {
		t.Fatalf("RHS local should resolve to outer line %d, got %+v", outerLocalLine, res)
	}

	innerUseOff := offsetOfSubstring(t, mainSrc, "_ = local") + len("_ = ")
	res = navAt(t, eng, doc, innerUseOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != innerLocalLine {
		t.Fatalf("inner use of local should resolve to inner line %d, got %+v", innerLocalLine, res)
	}

	// 5. `if init`, `for init`, closure param `p`, outer capture `local`, param `arg`, named return `out`.
	checks := []struct {
		useSub  string
		useSkip int
		defSub  string
	}{
		{"_ = x", len("_ = "), "if x := 10"},
		{"_ = i", len("_ = "), "for i := 0"},
		{"return p + local", len("return "), "fn := func(p int)"},
		{"return p + local", len("return p + "), "local := arg"},
		{"arg + TopVar", 0, "Work(arg int)"},
		{"fn(out)", len("fn("), "(out int)"},
		{"arg + TopVar", len("arg + "), "var TopVar"},
		{"var TopVar = TopConst", len("var TopVar = "), "const TopConst"},
	}
	for _, tc := range checks {
		useOff := offsetOfSubstring(t, mainSrc, tc.useSub) + tc.useSkip
		wantLine := doc.Buffer.Pos(offsetOfSubstring(t, mainSrc, tc.defSub)).Line + 1
		r := navAt(t, eng, doc, useOff)
		if r.Confidence != NavConfidenceExact || r.Direct == nil || r.Direct.Line != wantLine {
			t.Fatalf("check %q: got %+v, want line %d", tc.useSub, r, wantLine)
		}
	}

	// 6. Comment and string literal should NOT jump.
	cmtOff := offsetOfSubstring(t, mainSrc, "// TopConst inside comment") + 3
	if r := navAt(t, eng, doc, cmtOff); r.Direct != nil || len(r.Choices) > 0 {
		t.Fatalf("comment should not jump, got %+v", r)
	}
	strOff := offsetOfSubstring(t, mainSrc, `"TopVar inside string"`) + 1
	if r := navAt(t, eng, doc, strOff); r.Direct != nil || len(r.Choices) > 0 {
		t.Fatalf("string literal should not jump, got %+v", r)
	}

	// 7. Immutable snapshot isolation: capture snapshot, mutate doc.Buffer, then navigate using old snap.
	oldSnap := doc.Buffer.Snapshot()
	oldVer := oldSnap.Version()
	useOff := offsetOfSubstring(t, mainSrc, "arg + TopVar") + len("arg + ")
	wantTopVarLine := oldSnap.Pos(offsetOfSubstring(t, mainSrc, "var TopVar")).Line + 1
	doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: "package main\n// completely replaced\n"})
	res = eng.astNavigateAtOffset(context.Background(), doc, oldSnap, oldVer, useOff, "snapshot_test")
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != wantTopVarLine {
		t.Fatalf("snapshot isolation broken (read mutated doc.Buffer?): got %+v, want line %d", res, wantTopVarLine)
	}
}

func TestGoASTNav_WhiteBoxAndBlackBoxTests(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "go.mod"), "module example.com/pkgtest\n\ngo 1.22\n")

	prodSrc := `package foo

type repo struct{}

func (r *repo) saveInternal() {}

func internalHelper() int { return 1 }

func ExportedAPI() int { return internalHelper() }
`
	whiteBoxTestSrc := `package foo

import "testing"

func TestWhiteBox(t *testing.T) {
	r := &repo{}
	r.saveInternal()
	_ = internalHelper()
	_ = testFixtureHelper()
}
`
	whiteBoxHelperSrc := `package foo

func testFixtureHelper() int { return 42 }
`
	blackBoxTestSrc := `package foo_test

import (
	"testing"

	"example.com/pkgtest/foo"
)

func TestBlackBox(t *testing.T) {
	_ = foo.ExportedAPI()
	_ = blackBoxHelper()
	_ = internalHelper() // should NOT resolve across foo_test -> foo!
}
`
	blackBoxHelperSrc := `package foo_test

func blackBoxHelper() int { return 99 }
`
	prodPath := filepath.Join(root, "foo", "foo.go")
	wbPath := filepath.Join(root, "foo", "foo_test.go")
	wbHelpPath := filepath.Join(root, "foo", "helpers_test.go")
	bbPath := filepath.Join(root, "foo", "ext_test.go")
	bbHelpPath := filepath.Join(root, "foo", "ext_helpers_test.go")

	mustWriteFile(t, prodPath, prodSrc)
	mustWriteFile(t, wbPath, whiteBoxTestSrc)
	mustWriteFile(t, wbHelpPath, whiteBoxHelperSrc)
	mustWriteFile(t, bbPath, blackBoxTestSrc)
	mustWriteFile(t, bbHelpPath, blackBoxHelperSrc)

	eng := newTestEngine(t, root)
	wbDoc, err := eng.GetOrOpenDocument(wbPath)
	if err != nil {
		t.Fatalf("open white-box test: %v", err)
	}
	bbDoc, err := eng.GetOrOpenDocument(bbPath)
	if err != nil {
		t.Fatalf("open black-box test: %v", err)
	}
	prodDoc, err := eng.GetOrOpenDocument(prodPath)
	if err != nil {
		t.Fatalf("open prod file: %v", err)
	}

	// White-box test -> unexported method in foo.go
	off := offsetOfSubstring(t, whiteBoxTestSrc, "r.saveInternal()") + 2
	res := navAt(t, eng, wbDoc, off)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(prodPath) {
		t.Fatalf("white-box unexported method jump failed: %+v", res)
	}

	// White-box test -> unexported func in foo.go
	off = offsetOfSubstring(t, whiteBoxTestSrc, "internalHelper()")
	res = navAt(t, eng, wbDoc, off)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(prodPath) {
		t.Fatalf("white-box unexported func jump failed: %+v", res)
	}

	// White-box test -> sibling test helper in helpers_test.go
	off = offsetOfSubstring(t, whiteBoxTestSrc, "testFixtureHelper()")
	res = navAt(t, eng, wbDoc, off)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(wbHelpPath) {
		t.Fatalf("white-box test helper jump failed: %+v", res)
	}

	// Open unsaved buffer in e.docs preferred over disk for sibling files!
	wbHelpDoc, err := eng.GetOrOpenDocument(wbHelpPath)
	if err != nil {
		t.Fatalf("open helpers_test.go: %v", err)
	}
	wbHelpDoc.Buffer.EditRemote(editor.Edit{
		Start: 0,
		End:   wbHelpDoc.Buffer.Len(),
		Text:  "package foo\n\n\n\nfunc testFixtureHelper() int { return 100 }\n",
	})
	res = navAt(t, eng, wbDoc, off)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != 5 {
		t.Fatalf("open sibling buffer should take precedence (want line 5), got %+v", res)
	}

	// Black-box test -> foo.ExportedAPI via import
	off = offsetOfSubstring(t, blackBoxTestSrc, "foo.ExportedAPI()") + len("foo.")
	res = navAt(t, eng, bbDoc, off)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(prodPath) {
		t.Fatalf("black-box imported symbol jump failed: %+v", res)
	}

	// Black-box test -> sibling black-box helper
	off = offsetOfSubstring(t, blackBoxTestSrc, "blackBoxHelper()")
	res = navAt(t, eng, bbDoc, off)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(bbHelpPath) {
		t.Fatalf("black-box sibling helper jump failed: %+v", res)
	}

	// Black-box test must NOT resolve unqualified internalHelper from package foo!
	off = offsetOfSubstring(t, blackBoxTestSrc, "internalHelper()")
	res = navAt(t, eng, bbDoc, off)
	if res.Direct != nil {
		t.Fatalf("black-box test must not jump to package foo's unexported func, got %+v", res)
	}

	// Production file must NOT resolve to test-only declarations.
	prodDoc.Buffer.EditRemote(editor.Edit{
		Start: prodDoc.Buffer.Len(),
		End:   prodDoc.Buffer.Len(),
		Text:  "\nfunc badRef() { _ = testFixtureHelper() }\n",
	})
	badOff := offsetOfSubstring(t, prodDoc.Buffer.String(), "testFixtureHelper()")
	res = navAt(t, eng, prodDoc, badOff)
	if res.Direct != nil {
		t.Fatalf("prod file must not jump to *_test.go declaration, got %+v", res)
	}
}

func TestGoASTNav_Huge3MiBTestBig(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "go.mod"), "module example.com/bigtest\n\ngo 1.22\n")

	var sb strings.Builder
	sb.Grow(3400 * 1024)
	sb.WriteString(`package bigtest

import (
	"fmt"
	"testing"
)

const rawBefore = ` + "`" + `
func FakeTopBefore() {
	var x = 1
}
` + "`" + `

type BigRepo struct{}

func (r *BigRepo) Save() error { return nil }

func topHelper() string { return "ok" }

func shadowedHelper() string { return "top" }

func TestBig(t *testing.T) {
	startLocal := &BigRepo{}
	_ = startLocal.Save()
	_ = topHelper()
	_ = fmt.Sprintf("%s", "start")
	t.Log("start")

	cases := []struct {
		name string
		body string
		fn   func()
	}{
`)
	// First ~1.5 MiB of table-driven test cases + fake `func` inside raw strings.
	entryLine := "\t\t{name: \"case_padding_entry_0123456789\", body: `func FakeInsideRaw() { helper() }`, fn: func() { _ = topHelper() }},\n"
	for sb.Len() < 1600*1024 {
		sb.WriteString(entryLine)
	}
	// Middle target inside a closure inside the 3 MiB slice literal.
	sb.WriteString("\t\t{name: \"mid_target\", body: `func FakeMidRaw() {}`, fn: func() {\n")
	sb.WriteString("\t\t\tmidLocal := &BigRepo{}\n")
	sb.WriteString("\t\t\t_ = midLocal.Save()\n")
	sb.WriteString("\t\t\t_ = topHelper()\n")
	sb.WriteString("\t\t}},\n")

	// Second ~1.6 MiB so the end of TestBig is > 3 MiB past `func TestBig`.
	for sb.Len() < 3250*1024 {
		sb.WriteString(entryLine)
	}
	sb.WriteString(`	}
	_ = cases
	endLocal := &BigRepo{}
	_ = endLocal.Save()
	_ = topHelper()
	_ = fmt.Sprintf("%d", len(cases))
	t.Log("end")
	_ = totallyMissingSymbolInHugeFile()
}

func TestShadowHuge(t *testing.T) {
	shadowedHelper := func() string { return "local" }
	_ = shadowedHelper
	pad := []string{
`)
	padLine := "\t\t\"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\",\n"
	for i := 0; i < 3000; i++ {
		sb.WriteString(padLine)
	}
	sb.WriteString(`	}
	_ = pad
	_ = shadowedHelper()
}
`)
	bigSrc := sb.String()
	if len(bigSrc) <= 3<<20 {
		t.Fatalf("expected > 3 MiB file, got %d bytes", len(bigSrc))
	}

	bigPath := filepath.Join(root, "big_test.go")
	mustWriteFile(t, bigPath, bigSrc)

	eng := newTestEngine(t, root)
	doc, err := eng.GetOrOpenDocument(bigPath)
	if err != nil {
		t.Fatalf("open big_test.go: %v", err)
	}

	wantSaveLine := doc.Buffer.Pos(offsetOfSubstring(t, bigSrc, "func (r *BigRepo) Save()")).Line + 1
	wantTopHelperLine := doc.Buffer.Pos(offsetOfSubstring(t, bigSrc, "func topHelper()")).Line + 1
	wantTestBigLine := doc.Buffer.Pos(offsetOfSubstring(t, bigSrc, "func TestBig(t *testing.T)")).Line + 1

	// Cold jump at START of 3 MiB TestBig.
	t0 := time.Now()
	startHelperOff := offsetOfSubstring(t, bigSrc, "_ = topHelper()\n\t_ = fmt.Sprintf(\"%s\", \"start\")") + 4
	res := navAt(t, eng, doc, startHelperOff)
	coldDur := time.Since(t0)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != wantTopHelperLine {
		t.Fatalf("start topHelper failed: %+v (want line %d)", res, wantTopHelperLine)
	}

	// Verify fake functions inside raw strings were NOT indexed as top-level decls.
	entries, cacheBytes := eng.astCacheStats()
	if entries < 1 || cacheBytes <= 0 {
		t.Fatalf("expected cached index for big_test.go, got entries=%d bytes=%d", entries, cacheBytes)
	}
	srcIdx, _ := eng.getOrIndexSourceSnapshot(context.Background(), bigPath, doc, doc.Buffer.Snapshot(), doc.Buffer.Version(), time.Now().Add(time.Second))
	for _, d := range srcIdx.decls {
		if d.Name == "FakeTopBefore" || d.Name == "FakeInsideRaw" || d.Name == "FakeMidRaw" {
			t.Fatalf("fake func inside raw string was wrongly indexed: %+v", d)
		}
	}

	// Hot jump at START: startLocal.Save()
	startSaveOff := offsetOfSubstring(t, bigSrc, "_ = startLocal.Save()") + len("_ = startLocal.")
	res = navAt(t, eng, doc, startSaveOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != wantSaveLine {
		t.Fatalf("start startLocal.Save failed: %+v (want line %d)", res, wantSaveLine)
	}

	// Hot jump at MIDDLE (~1.6 MiB into TestBig): midLocal.Save() and topHelper()!
	tHot := time.Now()
	midSaveOff := offsetOfSubstring(t, bigSrc, "_ = midLocal.Save()") + len("_ = midLocal.")
	res = navAt(t, eng, doc, midSaveOff)
	hotDur := time.Since(tHot)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != wantSaveLine {
		t.Fatalf("middle midLocal.Save failed: %+v (want line %d)", res, wantSaveLine)
	}
	midHelperOff := offsetOfSubstring(t, bigSrc, "_ = midLocal.Save()\n\t\t\t_ = topHelper()") + len("_ = midLocal.Save()\n\t\t\t_ = ")
	res = navAt(t, eng, doc, midHelperOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != wantTopHelperLine {
		t.Fatalf("middle topHelper failed: %+v (want line %d)", res, wantTopHelperLine)
	}

	// Hot jump at END (> 3 MiB past `func TestBig`): endLocal.Save(), topHelper(), fmt.Sprintf, param `t`!
	endSaveOff := offsetOfSubstring(t, bigSrc, "_ = endLocal.Save()") + len("_ = endLocal.")
	res = navAt(t, eng, doc, endSaveOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != wantSaveLine {
		t.Fatalf("end endLocal.Save failed: %+v (want line %d)", res, wantSaveLine)
	}

	endHelperOff := offsetOfSubstring(t, bigSrc, "_ = endLocal.Save()\n\t_ = topHelper()") + len("_ = endLocal.Save()\n\t_ = ")
	res = navAt(t, eng, doc, endHelperOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != wantTopHelperLine {
		t.Fatalf("end topHelper failed: %+v (want line %d)", res, wantTopHelperLine)
	}

	endFmtOff := offsetOfSubstring(t, bigSrc, `fmt.Sprintf("%d", len(cases))`) + len("fmt.")
	res = navAt(t, eng, doc, endFmtOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || !strings.Contains(filepath.ToSlash(res.Direct.Path), "/src/fmt/") {
		t.Fatalf("end fmt.Sprintf failed: %+v", res)
	}

	endTOff := offsetOfSubstring(t, bigSrc, `t.Log("end")`)
	res = navAt(t, eng, doc, endTOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != wantTestBigLine {
		t.Fatalf("end param t failed: %+v (want line %d)", res, wantTestBigLine)
	}

	// Self-declaration on TestBig.
	testBigNameOff := offsetOfSubstring(t, bigSrc, "func TestBig(") + len("func ")
	res = navAt(t, eng, doc, testBigNameOff)
	if !res.IsSelfDeclaration || res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != wantTestBigLine {
		t.Fatalf("TestBig self-decl failed: %+v", res)
	}

	// Earlier-body shadowing in huge function MUST downgrade to NavConfidenceCandidate (never auto-jump!).
	shadowCallOff := offsetOfLastSubstring(t, bigSrc, "_ = shadowedHelper()") + 4
	res = navAt(t, eng, doc, shadowCallOff)
	if res.Direct != nil || res.Confidence != NavConfidenceCandidate || len(res.Choices) == 0 {
		t.Fatalf("shadowed huge-func symbol must downgrade to candidate, got %+v", res)
	}

	// Unresolvable symbol in large file returns non-empty StopReason.
	missOff := offsetOfSubstring(t, bigSrc, "totallyMissingSymbolInHugeFile()")
	res = navAt(t, eng, doc, missOff)
	if res.Direct != nil || len(res.Choices) != 0 || res.StopReason == "" {
		t.Fatalf("expected clean StopReason on huge-file miss, got %+v", res)
	}

	t.Logf("3MiB TestBig metrics: size=%d bytes, cold=%v, hot=%v, cacheEntries=%d, cacheBytes=%d",
		len(bigSrc), coldDur, hotDur, entries, cacheBytes)
}

func TestGoASTNav_GoWorkAndGoModReplacePrecedence(t *testing.T) {
	root := t.TempDir()

	// Create go.work and two local replacement targets for example.com/lib, plus a go.work use module.
	workFile := filepath.Join(root, "go.work")
	mustWriteFile(t, workFile, `go 1.22

use (
	./app
	./shared
)

replace example.com/lib => ./lib_from_work
`)
	mustWriteFile(t, filepath.Join(root, "lib_from_work", "go.mod"), "module example.com/lib\n\ngo 1.22\n")
	workLibPath := filepath.Join(root, "lib_from_work", "lib.go")
	mustWriteFile(t, workLibPath, "package lib\n\nfunc Greet() string { return \"from_work\" }\n")

	mustWriteFile(t, filepath.Join(root, "lib_from_mod", "go.mod"), "module example.com/lib\n\ngo 1.22\n")
	modLibPath := filepath.Join(root, "lib_from_mod", "lib.go")
	mustWriteFile(t, modLibPath, "package lib\n\nfunc Greet() string { return \"from_mod\" }\n")

	mustWriteFile(t, filepath.Join(root, "shared", "go.mod"), "module example.com/shared\n\ngo 1.22\n")
	sharedPath := filepath.Join(root, "shared", "shared.go")
	mustWriteFile(t, sharedPath, "package shared\n\nfunc Util() {}\n")

	// Also test unambiguous GOMODCACHE with uppercase module path escaping!
	modCache := filepath.Join(root, "modcache")
	cachedPkgPath := filepath.Join(modCache, "github.com", "!acme!corp", "!widget@v1.2.3", "sub", "widget.go")
	mustWriteFile(t, cachedPkgPath, "package sub\n\nfunc BuildWidget() {}\n")

	mustWriteFile(t, filepath.Join(root, "app", "go.mod"), `module example.com/app

go 1.22

require (
	example.com/lib v1.0.0
	github.com/AcmeCorp/Widget v1.2.3
)

replace example.com/lib => ../lib_from_mod
`)
	appSrc := `package main

import (
	"example.com/lib"
	"example.com/shared"
	"github.com/AcmeCorp/Widget/sub"
)

func main() {
	_ = lib.Greet()
	shared.Util()
	sub.BuildWidget()
}
`
	appPath := filepath.Join(root, "app", "main.go")
	mustWriteFile(t, appPath, appSrc)

	t.Setenv("GOMODCACHE", modCache)
	t.Setenv("GOWORK", workFile)

	eng := newTestEngine(t, root)
	doc, err := eng.GetOrOpenDocument(appPath)
	if err != nil {
		t.Fatalf("open app/main.go: %v", err)
	}

	greetOff := offsetOfSubstring(t, appSrc, "lib.Greet()") + len("lib.")

	// 1. With active go.work: go.work replace overrides go.mod replace!
	res := navAt(t, eng, doc, greetOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(workLibPath) {
		t.Fatalf("go.work active: expected %s, got %+v", workLibPath, res)
	}

	// 2. With active go.work: `use ./shared` resolves `shared.Util()`.
	utilOff := offsetOfSubstring(t, appSrc, "shared.Util()") + len("shared.")
	res = navAt(t, eng, doc, utilOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(sharedPath) {
		t.Fatalf("go.work use dir: expected %s, got %+v", sharedPath, res)
	}

	// 3. Unambiguous GOMODCACHE with uppercase escaping resolves `sub.BuildWidget()`.
	widgetOff := offsetOfSubstring(t, appSrc, "sub.BuildWidget()") + len("sub.")
	res = navAt(t, eng, doc, widgetOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(cachedPkgPath) {
		t.Fatalf("GOMODCACHE escaped path: expected %s, got %+v", cachedPkgPath, res)
	}

	// 4. With GOWORK="" (auto-discovery walking up from app/main.go to root/go.work): go.work replace still overrides go.mod!
	t.Setenv("GOWORK", "")
	res = navAt(t, eng, doc, greetOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(workLibPath) {
		t.Fatalf("GOWORK auto-discovery: expected %s, got %+v", workLibPath, res)
	}

	// 5. With GOWORK=off: go.mod replace takes effect instead of go.work!
	t.Setenv("GOWORK", "off")
	res = navAt(t, eng, doc, greetOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(modLibPath) {
		t.Fatalf("GOWORK=off: expected %s, got %+v", modLibPath, res)
	}
}

func TestGoASTNav_VendorConsistencyAndModReadonly(t *testing.T) {
	t.Setenv("GOWORK", "off")

	setupMod := func(t *testing.T, goModVer, vendorTxtVer string) (eng *Engine, doc *Document, callOff int, vendorFile, cacheFile string) {
		t.Helper()
		root := t.TempDir()
		modCache := filepath.Join(root, "modcache")
		t.Setenv("GOMODCACHE", modCache)

		modDir := filepath.Join(root, "proj")
		mustWriteFile(t, filepath.Join(modDir, "go.mod"), fmt.Sprintf("module example.com/proj\n\ngo 1.22\n\nrequire example.com/dep %s\n", goModVer))
		mustWriteFile(t, filepath.Join(modDir, "vendor", "modules.txt"), fmt.Sprintf("# example.com/dep %s\n## explicit; go 1.22\nexample.com/dep\n", vendorTxtVer))

		vendorFile = filepath.Join(modDir, "vendor", "example.com", "dep", "dep.go")
		mustWriteFile(t, vendorFile, "package dep\n\nfunc Ping() string { return \"vendor\" }\n")

		cacheFile = filepath.Join(modCache, "example.com", "dep@"+goModVer, "dep.go")
		mustWriteFile(t, cacheFile, "package dep\n\nfunc Ping() string { return \"cache\" }\n")

		mainSrc := "package main\n\nimport \"example.com/dep\"\n\nfunc main() { _ = dep.Ping() }\n"
		mainPath := filepath.Join(modDir, "main.go")
		mustWriteFile(t, mainPath, mainSrc)

		eng = newTestEngine(t, modDir)
		var err error
		doc, err = eng.GetOrOpenDocument(mainPath)
		if err != nil {
			t.Fatalf("open main.go: %v", err)
		}
		return eng, doc, offsetOfSubstring(t, mainSrc, "dep.Ping()") + len("dep."), vendorFile, cacheFile
	}

	t.Run("consistent vendor used when no -mod=readonly", func(t *testing.T) {
		t.Setenv("GOFLAGS", "")
		eng, doc, off, vendorFile, _ := setupMod(t, "v1.0.0", "v1.0.0")
		res := navAt(t, eng, doc, off)
		if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(vendorFile) {
			t.Fatalf("expected consistent vendor %s, got %+v", vendorFile, res)
		}
	})

	t.Run("GOFLAGS -mod=readonly bypasses vendor", func(t *testing.T) {
		t.Setenv("GOFLAGS", "-mod=readonly")
		eng, doc, off, vendorFile, cacheFile := setupMod(t, "v1.0.0", "v1.0.0")
		res := navAt(t, eng, doc, off)
		if res.Confidence != NavConfidenceExact || res.Direct == nil {
			t.Fatalf("expected fallback to GOMODCACHE, got %+v", res)
		}
		if filepath.Clean(res.Direct.Path) == filepath.Clean(vendorFile) {
			t.Fatalf("must NOT pick vendor when -mod=readonly is set")
		}
		if filepath.Clean(res.Direct.Path) != filepath.Clean(cacheFile) {
			t.Fatalf("expected GOMODCACHE %s, got %s", cacheFile, res.Direct.Path)
		}
	})

	t.Run("inconsistent vendor/modules.txt never picks stale vendor", func(t *testing.T) {
		t.Setenv("GOFLAGS", "")
		eng, doc, off, vendorFile, cacheFile := setupMod(t, "v1.2.0", "v1.0.0")
		res := navAt(t, eng, doc, off)
		if res.Confidence != NavConfidenceExact || res.Direct == nil {
			t.Fatalf("expected fallback to GOMODCACHE v1.2.0, got %+v", res)
		}
		if filepath.Clean(res.Direct.Path) == filepath.Clean(vendorFile) {
			t.Fatalf("must NOT pick stale inconsistent vendor file %s", vendorFile)
		}
		if filepath.Clean(res.Direct.Path) != filepath.Clean(cacheFile) {
			t.Fatalf("expected GOMODCACHE %s, got %s", cacheFile, res.Direct.Path)
		}
	})

	t.Run("Engine vendorNeedsReadonly bypasses vendor", func(t *testing.T) {
		t.Setenv("GOFLAGS", "")
		eng, doc, off, vendorFile, cacheFile := setupMod(t, "v1.0.0", "v1.0.0")
		eng.vendorMu.Lock()
		eng.vendorChecked = true
		eng.vendorNeedsReadonly = true
		eng.vendorMu.Unlock()

		res := navAt(t, eng, doc, off)
		if res.Confidence != NavConfidenceExact || res.Direct == nil {
			t.Fatalf("expected fallback to GOMODCACHE, got %+v", res)
		}
		if filepath.Clean(res.Direct.Path) == filepath.Clean(vendorFile) {
			t.Fatalf("must NOT pick vendor when Engine.vendorNeedsReadonly is true")
		}
		if filepath.Clean(res.Direct.Path) != filepath.Clean(cacheFile) {
			t.Fatalf("expected GOMODCACHE %s, got %s", cacheFile, res.Direct.Path)
		}
	})
}

func TestGoASTNav_BuildConstraintsAndHostFilenames(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "go.mod"), "module example.com/btags\n\ngo 1.22\n")

	foreignOS := "windows"
	if runtime.GOOS == "windows" {
		foreignOS = "linux"
	}

	hostFile := filepath.Join(root, fmt.Sprintf("plat_%s.go", runtime.GOOS))
	foreignFile := filepath.Join(root, fmt.Sprintf("plat_%s.go", foreignOS))
	mustWriteFile(t, hostFile, "package btags\n\nfunc PlatformInit() string { return \"host\" }\n")
	mustWriteFile(t, foreignFile, "package btags\n\nfunc PlatformInit() string { return \"foreign\" }\n")

	defaultTagFile := filepath.Join(root, "mode_default.go")
	customTagFile := filepath.Join(root, "mode_custom.go")
	ignoreFile := filepath.Join(root, "mode_ignore.go")

	mustWriteFile(t, defaultTagFile, "//go:build !specialmode\n\npackage btags\n\nfunc ModeName() string { return \"default\" }\n")
	mustWriteFile(t, customTagFile, "//go:build specialmode\n\npackage btags\n\nfunc ModeName() string { return \"special\" }\n")
	mustWriteFile(t, ignoreFile, "//go:build ignore\n\npackage btags\n\nfunc ModeName() string { return \"ignored\" }\nfunc PlatformInit() string { return \"ignored\" }\n")

	normalCallerSrc := "package btags\n\nfunc useNormal() {\n\t_ = PlatformInit()\n\t_ = ModeName()\n}\n"
	normalCallerPath := filepath.Join(root, "caller.go")
	mustWriteFile(t, normalCallerPath, normalCallerSrc)

	specialCallerSrc := "//go:build specialmode\n\npackage btags\n\nfunc useSpecial() {\n\t_ = ModeName()\n}\n"
	specialCallerPath := filepath.Join(root, "caller_special.go")
	mustWriteFile(t, specialCallerPath, specialCallerSrc)

	eng := newTestEngine(t, root)
	normalDoc, err := eng.GetOrOpenDocument(normalCallerPath)
	if err != nil {
		t.Fatalf("open caller.go: %v", err)
	}
	specialDoc, err := eng.GetOrOpenDocument(specialCallerPath)
	if err != nil {
		t.Fatalf("open caller_special.go: %v", err)
	}

	// 1. Host OS suffix wins over foreign OS suffix (and ignore).
	platOff := offsetOfSubstring(t, normalCallerSrc, "PlatformInit()")
	res := navAt(t, eng, normalDoc, platOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(hostFile) {
		t.Fatalf("expected host file %s, got %+v", hostFile, res)
	}

	// 2. From normal file: `!specialmode` wins over `specialmode` and `ignore`.
	modeOff := offsetOfSubstring(t, normalCallerSrc, "ModeName()")
	res = navAt(t, eng, normalDoc, modeOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(defaultTagFile) {
		t.Fatalf("expected default tag file %s, got %+v", defaultTagFile, res)
	}

	// 3. From `//go:build specialmode` file: `specialmode` wins over `!specialmode` and `ignore`.
	spModeOff := offsetOfSubstring(t, specialCallerSrc, "ModeName()")
	res = navAt(t, eng, specialDoc, spModeOff)
	if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(customTagFile) {
		t.Fatalf("expected custom tag file %s, got %+v", customTagFile, res)
	}
}

func TestGoASTNav_ReceiverInferenceAndConservativeCandidates(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "go.mod"), "module example.com/recv\n\ngo 1.22\n")

	extPkgPath := filepath.Join(root, "ext", "ext.go")
	mustWriteFile(t, extPkgPath, `package ext

type ExtStore struct{}

func (e *ExtStore) Save() error { return nil }

func NewExtStore() *ExtStore { return &ExtStore{} }
`)

	mainSrc := `package main

import "example.com/recv/ext"

type Saver interface {
	Save() error
}

type Closer interface {
	Close() error
}

type SaveCloser interface {
	Saver
	Closer
}

type Alpha struct{}

type AlphaAlias = Alpha

func (a *Alpha) Save() error { return nil }

type Beta struct{}

func (b *Beta) Save() error { return nil }

type UniqueOnly struct{}

func (u *UniqueOnly) OnlyOneMethod() {}

type BaseSvc struct {
	embeddedRepo *Beta
}

func (b *BaseSvc) BasePing() {}

type Service struct {
	BaseSvc
	repo *Alpha
}

func (s *Service) GetRepo() *Alpha { return s.repo }

func pair() (*Alpha, *Beta) { return nil, nil }

func alphaAndErr() (*Alpha, error) { return nil, nil }

func groupedRet() (x, y *Beta) { return nil, nil }

func demo(s *Service, sc SaveCloser, ma AlphaAlias, unknown any) {
	// 1. Field chain s.repo.Save() -> Alpha.Save
	_ = s.repo.Save()

	// 1b. Chained method call s.GetRepo().Save() -> Alpha.Save
	_ = s.GetRepo().Save()

	// 1c. 1-level embedded interface method sc.Close() -> Closer.Close
	_ = sc.Close()

	// 1d. Type alias ma.Save() -> Alpha.Save
	_ = ma.Save()

	// 2. 1-level embedded struct field chain s.embeddedRepo.Save() -> Beta.Save
	_ = s.embeddedRepo.Save()

	// 3. 1-level embedded method s.BasePing() -> BaseSvc.BasePing
	s.BasePing()

	// 4. Exact multi-return index: _, repo := pair() -> Beta.Save (index 1!)
	_, repo := pair()
	_ = repo.Save()

	// 5. Multi-return index 1 is error (NOT Alpha!): must NOT blindly pick first non-error!
	_, errVal := alphaAndErr()
	_ = errVal.Save()

	// 6. Grouped named returns (x, y *Beta) -> index 1 is *Beta!
	_, gy := groupedRet()
	_ = gy.Save()

	// 7. Cross-package constructor inference: es := ext.NewExtStore(); es.Save()
	es := ext.NewExtStore()
	_ = es.Save()

	// 8. new(T) and composite literal inference
	nb := new(Beta)
	_ = nb.Save()
	_ = (&Alpha{}).Save()

	// 9. Unknown receiver with ONLY 1 matching method in workspace -> MUST still be NavConfidenceCandidate!
	unknown.OnlyOneMethod()

	// 10. Unknown receiver with multiple methods -> sorted same-pkg > prod > test > interface!
	unknown.Save()
}
`
	mainPath := filepath.Join(root, "main.go")
	mustWriteFile(t, mainPath, mainSrc)

	mockTestPath := filepath.Join(root, "mock_test.go")
	mustWriteFile(t, mockTestPath, `package main

type MockRepo struct{}

func (m *MockRepo) Save() error { return nil }
`)

	eng := newTestEngine(t, root)
	doc, err := eng.GetOrOpenDocument(mainPath)
	if err != nil {
		t.Fatalf("open main.go: %v", err)
	}

	alphaSaveLine := doc.Buffer.Pos(offsetOfSubstring(t, mainSrc, "func (a *Alpha) Save()")).Line + 1
	betaSaveLine := doc.Buffer.Pos(offsetOfSubstring(t, mainSrc, "func (b *Beta) Save()")).Line + 1
	basePingLine := doc.Buffer.Pos(offsetOfSubstring(t, mainSrc, "func (b *BaseSvc) BasePing()")).Line + 1
	onlyOneLine := doc.Buffer.Pos(offsetOfSubstring(t, mainSrc, "func (u *UniqueOnly) OnlyOneMethod()")).Line + 1

	expectExactLine := func(label, snippet string, skip int, wantPath string, wantLine int) {
		t.Helper()
		off := offsetOfSubstring(t, mainSrc, snippet) + skip
		res := navAt(t, eng, doc, off)
		if res.Confidence != NavConfidenceExact || res.Direct == nil {
			t.Fatalf("%s: expected NavConfidenceExact, got %+v", label, res)
		}
		if filepath.Clean(res.Direct.Path) != filepath.Clean(wantPath) || res.Direct.Line != wantLine {
			t.Fatalf("%s: got %s:%d, want %s:%d", label, res.Direct.Path, res.Direct.Line, wantPath, wantLine)
		}
	}

	expectExactLine("s.repo.Save", "_ = s.repo.Save()", len("_ = s.repo."), mainPath, alphaSaveLine)
	expectExactLine("s.GetRepo().Save", "_ = s.GetRepo().Save()", len("_ = s.GetRepo()."), mainPath, alphaSaveLine)
	closerLine := doc.Buffer.Pos(offsetOfSubstring(t, mainSrc, "Close() error")).Line + 1
	expectExactLine("embedded interface sc.Close", "_ = sc.Close()", len("_ = sc."), mainPath, closerLine)
	expectExactLine("type alias ma.Save", "_ = ma.Save()", len("_ = ma."), mainPath, alphaSaveLine)
	expectExactLine("s.embeddedRepo.Save", "_ = s.embeddedRepo.Save()", len("_ = s.embeddedRepo."), mainPath, betaSaveLine)
	expectExactLine("s.BasePing", "\ts.BasePing()", len("\ts."), mainPath, basePingLine)
	expectExactLine("_, repo := pair(); repo.Save", "_ = repo.Save()", len("_ = repo."), mainPath, betaSaveLine)
	expectExactLine("groupedRet gy.Save", "_ = gy.Save()", len("_ = gy."), mainPath, betaSaveLine)
	expectExactLine("ext.NewExtStore es.Save", "_ = es.Save()", len("_ = es."), extPkgPath, 5)
	expectExactLine("new(Beta) nb.Save", "_ = nb.Save()", len("_ = nb."), mainPath, betaSaveLine)
	expectExactLine("(&Alpha{}).Save", "_ = (&Alpha{}).Save()", len("_ = (&Alpha{})."), mainPath, alphaSaveLine)

	// Case 5: errVal is index 1 (error), NOT *Alpha! Must NEVER return Exact jump to Alpha.Save!
	errSaveOff := offsetOfSubstring(t, mainSrc, "errVal.Save()") + len("errVal.")
	res := navAt(t, eng, doc, errSaveOff)
	if res.Direct != nil || res.Confidence == NavConfidenceExact {
		t.Fatalf("errVal (index 1 = error) must NOT auto-jump to Alpha.Save, got %+v", res)
	}

	// Case 9: Unknown receiver with ONLY 1 matching method MUST return NavConfidenceCandidate and Direct==nil!
	unkOneOff := offsetOfSubstring(t, mainSrc, "unknown.OnlyOneMethod()") + len("unknown.")
	res = navAt(t, eng, doc, unkOneOff)
	if res.Direct != nil || res.Confidence != NavConfidenceCandidate || len(res.Choices) != 1 {
		t.Fatalf("unknown receiver single match must be candidate-only, got %+v", res)
	}
	if res.Choices[0].Location.Line != onlyOneLine {
		t.Fatalf("unknown receiver choice line: got %d, want %d", res.Choices[0].Location.Line, onlyOneLine)
	}

	// Case 10: Unknown receiver multiple matches -> sorted: same-pkg prod > imported prod > interface (test excluded from prod file's same-pkg, so let's also verify from a white-box test!).
	unkSaveOff := offsetOfSubstring(t, mainSrc, "unknown.Save()") + len("unknown.")
	res = navAt(t, eng, doc, unkSaveOff)
	if res.Direct != nil || res.Confidence != NavConfidenceCandidate {
		t.Fatalf("unknown.Save must be candidate-only, got %+v", res)
	}
	if len(res.Choices) < 4 {
		t.Fatalf("expected >= 4 choices (Alpha, Beta, ext.ExtStore, Saver), got %d: %+v", len(res.Choices), res.Choices)
	}
	// First 2 should be same-pkg concrete prod methods (Alpha, Beta), then imported ext.ExtStore, last Saver interface.
	if filepath.Clean(res.Choices[0].Location.Path) != filepath.Clean(mainPath) || res.Choices[0].Kind != "impl" {
		t.Fatalf("choice[0] should be same-pkg prod impl, got %+v", res.Choices[0])
	}
	if filepath.Clean(res.Choices[2].Location.Path) != filepath.Clean(extPkgPath) || res.Choices[2].Kind != "impl" {
		t.Fatalf("choice[2] should be imported prod impl, got %+v", res.Choices[2])
	}
	last := res.Choices[len(res.Choices)-1]
	if last.Kind != "interface" {
		t.Fatalf("last choice should be interface, got %+v", last)
	}

	// Also verify same-pkg prod > same-pkg test > imported prod > interface from a white-box test file!
	wbSrc := "package main\n\nimport \"example.com/recv/ext\"\n\nfunc useUnk(x any) { _ = ext.NewExtStore; x.Save() }\n"
	wbPath := filepath.Join(root, "unk_test.go")
	mustWriteFile(t, wbPath, wbSrc)
	wbDoc, err := eng.GetOrOpenDocument(wbPath)
	if err != nil {
		t.Fatalf("open unk_test.go: %v", err)
	}
	res = navAt(t, eng, wbDoc, offsetOfSubstring(t, wbSrc, "x.Save()")+2)
	if res.Direct != nil || res.Confidence != NavConfidenceCandidate || len(res.Choices) != 5 {
		t.Fatalf("expected 5 choices from white-box test, got %+v", res)
	}
	// Order: Alpha (same-pkg prod), Beta (same-pkg prod), MockRepo (same-pkg test), ExtStore (imported prod), Saver (interface).
	if res.Choices[2].Kind != "test" || filepath.Clean(res.Choices[2].Location.Path) != filepath.Clean(mockTestPath) {
		t.Fatalf("choice[2] should be same-pkg test mock, got %+v", res.Choices[2])
	}
	if filepath.Clean(res.Choices[3].Location.Path) != filepath.Clean(extPkgPath) {
		t.Fatalf("choice[3] should be imported prod, got %+v", res.Choices[3])
	}
	if res.Choices[4].Kind != "interface" {
		t.Fatalf("choice[4] should be interface, got %+v", res.Choices[4])
	}
}

func TestGoASTNav_ChineseAndEmojiColumnAccuracy(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "go.mod"), "module example.com/utf8col\n\ngo 1.22\n")

	src := "package utf8col\n\n" +
		"const 前缀 = \"你好世界🚀🎉\"; var targetVar = 42\n" +
		"/* 中文🚀注释 */ var 配置项 = targetVar\n" +
		"func demo() {\n" +
		"\t/* 🔥中文前缀 */ _ = targetVar\n" +
		"\t/* 🎉测试 */ _ = 配置项\n" +
		"}\n"

	filePath := filepath.Join(root, "utf8.go")
	mustWriteFile(t, filePath, src)

	eng := newTestEngine(t, root)
	doc, err := eng.GetOrOpenDocument(filePath)
	if err != nil {
		t.Fatalf("open utf8.go: %v", err)
	}
	snap := doc.Buffer.Snapshot()

	verifyCol := func(label, useSnippet string, useSkip int, wantName string, wantDeclOff int) {
		t.Helper()
		off := offsetOfSubstring(t, src, useSnippet) + useSkip
		res := navAt(t, eng, doc, off)
		if res.Confidence != NavConfidenceExact || res.Direct == nil {
			t.Fatalf("%s: expected exact jump, got %+v", label, res)
		}
		gotOff := snap.Offset(editor.Pos{Line: res.Direct.Line - 1, Col: res.Direct.Col - 1})
		if gotOff != wantDeclOff {
			t.Fatalf("%s: round-trip offset got %d (line=%d col=%d), want %d", label, gotOff, res.Direct.Line, res.Direct.Col, wantDeclOff)
		}
		lineText := snap.Line(res.Direct.Line - 1)
		if !strings.HasPrefix(lineText[res.Direct.Col-1:], wantName) {
			t.Fatalf("%s: line slice at col %d is %q, does not start with %q", label, res.Direct.Col, lineText[res.Direct.Col-1:], wantName)
		}
	}

	verifyCol("ASCII target after Chinese+emoji", "/* 🔥中文前缀 */ _ = targetVar", len("/* 🔥中文前缀 */ _ = "), "targetVar", offsetOfSubstring(t, src, "var targetVar")+len("var "))
	verifyCol("Chinese ident after emoji", "/* 🎉测试 */ _ = 配置项", len("/* 🎉测试 */ _ = "), "配置项", offsetOfSubstring(t, src, "var 配置项")+len("var "))
}

func TestGoASTNav_CacheInvalidationEvictionAndConcurrency(t *testing.T) {
	t.Run("invalidation on buffer edit", func(t *testing.T) {
		root := t.TempDir()
		mustWriteFile(t, filepath.Join(root, "go.mod"), "module example.com/cacheinv\n\ngo 1.22\n")
		src := "package cacheinv\n\nfunc caller() { helper() }\n\nfunc helper() {}\n"
		p := filepath.Join(root, "a.go")
		mustWriteFile(t, p, src)

		eng := newTestEngine(t, root)
		doc, err := eng.GetOrOpenDocument(p)
		if err != nil {
			t.Fatalf("open a.go: %v", err)
		}
		callOff := offsetOfSubstring(t, src, "helper()")
		res := navAt(t, eng, doc, callOff)
		if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != 5 {
			t.Fatalf("initial jump: got %+v, want line 5", res)
		}

		// Edit buffer to insert 4 blank lines before `func helper()`, bumping version.
		insertAt := offsetOfSubstring(t, src, "func helper()")
		doc.Buffer.EditRemote(editor.Edit{Start: insertAt, End: insertAt, Text: "\n\n\n\n"})

		res = navAt(t, eng, doc, callOff)
		if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != 9 {
			t.Fatalf("post-edit jump should invalidate cache and hit line 9, got %+v", res)
		}
	})

	t.Run("dual entry and byte eviction bounds", func(t *testing.T) {
		var cache goASTNavCache

		// 1. Entry bound: insert 300 small entries -> capped at 256.
		for i := 0; i < 300; i++ {
			path := fmt.Sprintf("/tmp/fake/f_%03d.go", i)
			idx := &goASTFileIndex{
				path:    path,
				pkgName: "p",
				decls:   []goASTDecl{{Name: fmt.Sprintf("Fn%d", i), Kind: "func"}},
			}
			cache.put(path, false, nil, 0, 1, 64, idx)
		}
		entries, totalBytes := cache.stats()
		if entries > astMaxCacheEntries {
			t.Fatalf("entry count %d exceeded max %d", entries, astMaxCacheEntries)
		}
		if entries != astMaxCacheEntries {
			t.Fatalf("expected %d entries, got %d", astMaxCacheEntries, entries)
		}
		if totalBytes <= 0 || totalBytes > astMaxCacheBytes {
			t.Fatalf("unexpected totalBytes=%d", totalBytes)
		}
		// Oldest entry (f_000.go) must have been evicted; newest (f_299.go) must remain.
		if _, ok := cache.get("/tmp/fake/f_000.go", false, nil, 0, 1, 64); ok {
			t.Fatalf("oldest entry should have been evicted by LRU")
		}
		if _, ok := cache.get("/tmp/fake/f_299.go", false, nil, 0, 1, 64); !ok {
			t.Fatalf("newest entry should remain in cache")
		}

		// 2. Byte bound: insert 100 heavy entries (~100 KiB each = ~10 MiB total) -> evicted well below 256 entries so totalBytes <= 4 MiB!
		var byteCache goASTNavCache
		bigPreview := strings.Repeat("x", 150)
		for i := 0; i < 100; i++ {
			decls := make([]goASTDecl, 400)
			for j := range decls {
				decls[j] = goASTDecl{
					Name:    fmt.Sprintf("Decl_%d_%d", i, j),
					Kind:    "func",
					Preview: bigPreview,
				}
			}
			path := fmt.Sprintf("/tmp/heavy/h_%03d.go", i)
			byteCache.put(path, false, nil, 0, 1, 100000, &goASTFileIndex{
				path:    path,
				pkgName: "heavy",
				decls:   decls,
			})
		}
		bEntries, bBytes := byteCache.stats()
		if bBytes > astMaxCacheBytes {
			t.Fatalf("cache bytes %d exceeded 4 MiB limit %d", bBytes, astMaxCacheBytes)
		}
		if bEntries >= 100 || bEntries == 0 {
			t.Fatalf("expected byte-driven eviction (0 < entries < 100), got entries=%d bytes=%d", bEntries, bBytes)
		}
		t.Logf("byte eviction stats: entries=%d, bytes=%d (limit=%d)", bEntries, bBytes, astMaxCacheBytes)
	})

	t.Run("concurrent navigation and buffer edits under -race", func(t *testing.T) {
		root := t.TempDir()
		mustWriteFile(t, filepath.Join(root, "go.mod"), "module example.com/race\n\ngo 1.22\n")
		mustWriteFile(t, filepath.Join(root, "sib.go"), "package race\n\nfunc SibFunc() int { return 7 }\n")
		src := "package race\n\nfunc run() {\n\t_ = SibFunc()\n}\n"
		p := filepath.Join(root, "main.go")
		mustWriteFile(t, p, src)

		eng := newTestEngine(t, root)
		doc, err := eng.GetOrOpenDocument(p)
		if err != nil {
			t.Fatalf("open main.go: %v", err)
		}

		var wg sync.WaitGroup
		for g := 0; g < 10; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 25; i++ {
					snap := doc.Buffer.Snapshot()
					text := snap.String()
					if idx := strings.Index(text, "SibFunc()"); idx >= 0 {
						res := eng.astNavigateAtOffset(context.Background(), doc, snap, snap.Version(), idx+1, "race")
						if res == nil {
							t.Errorf("goroutine %d: nil result", id)
							return
						}
					}
					_, _ = eng.astCacheStats()
				}
			}(g)
		}

		// Concurrent editor mutator appending harmless comments.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				n := doc.Buffer.Len()
				doc.Buffer.EditRemote(editor.Edit{Start: n, End: n, Text: fmt.Sprintf("// edit %d\n", i)})
			}
		}()

		wg.Wait()
	})
}

func TestGoASTNav_AliasCycleNoStackOverflow(t *testing.T) {
	if os.Getenv("GODE_PROBE_ALIAS_CYCLE") == "1" {
		root := t.TempDir()
		src := "package sample\ntype A = B\ntype B = A\nfunc demo(x A) { x.Repo.Save() }\n"
		p := filepath.Join(root, "sample.go")
		mustWriteFile(t, p, src)
		eng := newTestEngine(t, root)
		doc, err := eng.GetOrOpenDocumentDeferredLSP(p)
		if err != nil {
			t.Fatal(err)
		}
		debug.SetMaxStack(1 << 20)
		_ = navAt(t, eng, doc, strings.LastIndex(src, "Save")+1)
		return
	}

	// 1. Package-level cyclic type aliases under tight 1 MiB stack cap in isolated subprocess.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestGoASTNav_AliasCycleNoStackOverflow$", "-test.v")
	cmd.Env = append(os.Environ(), "GODE_PROBE_ALIAS_CYCLE=1", "GOTRACEBACK=single")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cyclic type alias overflowed or failed: %v\n%s", err, string(out))
	}

	// 2. Local cyclic aliases and cyclic struct embeddings must also terminate cleanly.
	root := t.TempDir()
	src := `package sample

type NodeA struct {
	*NodeB
}
type NodeB struct {
	*NodeA
}

func demo(n *NodeA) {
	n.Missing.Save()
	type LA = LB
	type LB = LA
	var lx LA
	lx.Save()
}
`
	p := filepath.Join(root, "cycles.go")
	mustWriteFile(t, p, src)
	eng := newTestEngine(t, root)
	doc, err := eng.GetOrOpenDocumentDeferredLSP(p)
	if err != nil {
		t.Fatal(err)
	}
	r1 := navAt(t, eng, doc, offsetOfSubstring(t, src, "n.Missing.Save()")+len("n.Missing."))
	if r1.Direct != nil {
		t.Fatalf("cyclic embed should not produce exact jump, got %+v", r1)
	}
	r2 := navAt(t, eng, doc, offsetOfSubstring(t, src, "lx.Save()")+len("lx."))
	if r2.Direct != nil {
		t.Fatalf("local cyclic alias should not produce exact jump, got %+v", r2)
	}
}

func TestGoASTNav_CacheReopenNoCollision(t *testing.T) {
	root := t.TempDir()
	mainPath := filepath.Join(root, "main.go")
	targetPath := filepath.Join(root, "target.go")
	mainSrc := "package demo\nfunc f(){ helper() }\n"
	contentA := "package demo\nfunc helper(){}\nfunc second(){}\n"
	contentB := "package demo\nfunc second(){}\nfunc helper(){}\n"
	if len(contentA) != len(contentB) {
		t.Fatalf("expected equal lengths for collision stress test")
	}
	mustWriteFile(t, mainPath, mainSrc)
	mustWriteFile(t, targetPath, contentA)

	eng := newTestEngine(t, root)
	mainDoc, err := eng.GetOrOpenDocumentDeferredLSP(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	one, err := eng.GetOrOpenDocumentDeferredLSP(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	off := strings.Index(mainSrc, "helper")
	res1 := navAt(t, eng, mainDoc, off)
	if res1.Confidence != NavConfidenceExact || res1.Direct == nil || res1.Direct.Line != 2 {
		t.Fatalf("initial jump: want line 2, got %+v", res1)
	}

	// Close target.go, overwrite with same-length different content, reopen (new *Document at version 0).
	eng.CloseDocument(targetPath)
	mustWriteFile(t, targetPath, contentB)
	two, err := eng.GetOrOpenDocumentDeferredLSP(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if one == two || two.Buffer.Version() != 0 {
		t.Fatalf("expected fresh document at version 0 (same=%v ver=%d)", one == two, two.Buffer.Version())
	}

	res2 := navAt(t, eng, mainDoc, off)
	if res2.Confidence != NavConfidenceExact || res2.Direct == nil || res2.Direct.Line != 3 {
		t.Fatalf("reopened target.go reused stale cache entry: want line 3, got %+v", res2)
	}
}

func TestGoASTNav_CacheSingleHugeLineMemoryCap(t *testing.T) {
	var cache goASTNavCache
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	for i := 0; i < 5; i++ {
		p := fmt.Sprintf("/tmp/memcap/%c.go", rune('a'+i))
		src := []byte("package demo\nconst Payload=\"" + strings.Repeat("x", 2<<20) + "\"\n")
		idx := indexGoFileLarge(context.Background(), p, src, time.Now().Add(3*time.Second))
		if idx == nil || len(idx.decls) == 0 {
			t.Fatalf("failed to index huge single-line file %d", i)
		}
		if len(idx.decls[0].Preview) > astMaxPreviewBytes {
			t.Fatalf("preview exceeded max %d: len=%d", astMaxPreviewBytes, len(idx.decls[0].Preview))
		}
		cache.put(p, true, nil, 0, 0, int64(len(src)), idx)
	}

	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	n, est := cache.stats()
	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("entries=%d estimated=%d retainedDelta=%d", n, est, retained)
	if n != 5 {
		t.Fatalf("expected 5 entries, got %d", n)
	}
	// Before fix, 5 x 2 MiB single-line strings pinned ~10.45 MiB in Preview substrings!
	if retained > 1<<20 {
		t.Fatalf("cache pinned huge backing arrays: retained delta %d bytes (estimated %d)", retained, est)
	}
	runtime.KeepAlive(&cache)
}

func TestGoASTNav_CRLFSmallAndLarge(t *testing.T) {
	pad := strings.Repeat("// 123456789abcdefghijklmnop\n", 110000)

	t.Run("small CRLF open file", func(t *testing.T) {
		root := t.TempDir()
		src := strings.ReplaceAll("package demo\n\n// x\n// x\nfunc helper(){}\nfunc f(){helper()}\n", "\n", "\r\n")
		p := filepath.Join(root, "a.go")
		mustWriteFile(t, p, src)
		eng := newTestEngine(t, root)
		doc, err := eng.GetOrOpenDocumentDeferredLSP(p)
		if err != nil {
			t.Fatal(err)
		}
		off := strings.LastIndex(doc.Buffer.String(), "helper")
		res := navAt(t, eng, doc, off)
		if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != 5 || res.Direct.Col != 6 {
			t.Fatalf("small CRLF jump failed: got %+v, want line 5 col 6", res)
		}
	})

	t.Run("large CRLF open file cold and warm", func(t *testing.T) {
		root := t.TempDir()
		src := strings.ReplaceAll("package demo\nfunc helper(){}\nfunc f(){\n"+pad+"helper()\n}\n", "\n", "\r\n")
		p := filepath.Join(root, "big.go")
		mustWriteFile(t, p, src)
		eng := newTestEngine(t, root)
		doc, err := eng.GetOrOpenDocumentDeferredLSP(p)
		if err != nil {
			t.Fatal(err)
		}
		off := strings.LastIndex(doc.Buffer.String(), "helper")
		// Cold cache miss.
		res1 := navAt(t, eng, doc, off)
		if res1.Confidence != NavConfidenceExact || res1.Direct == nil || res1.Direct.Line != 2 || res1.Direct.Col != 6 {
			t.Fatalf("large CRLF cold jump failed: got %+v, want line 2 col 6", res1)
		}
		// Warm cache hit (srcBytes == nil, uses snap.Slice).
		res2 := navAt(t, eng, doc, off)
		if res2.Confidence != NavConfidenceExact || res2.Direct == nil || res2.Direct.Line != 2 || res2.Direct.Col != 6 {
			t.Fatalf("large CRLF warm jump failed: got %+v, want line 2 col 6", res2)
		}
	})

	t.Run("CRLF sibling file on disk", func(t *testing.T) {
		root := t.TempDir()
		sibPath := filepath.Join(root, "sib.go")
		mainPath := filepath.Join(root, "main.go")
		mustWriteFile(t, sibPath, "package demo\r\n\r\nfunc Helper() {}\r\n")
		mustWriteFile(t, mainPath, "package demo\r\nfunc f() { Helper() }\r\n")
		eng := newTestEngine(t, root)
		doc, err := eng.GetOrOpenDocumentDeferredLSP(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		off := strings.Index(doc.Buffer.String(), "Helper")
		res := navAt(t, eng, doc, off)
		if res.Confidence != NavConfidenceExact || res.Direct == nil || filepath.Clean(res.Direct.Path) != filepath.Clean(sibPath) || res.Direct.Line != 3 || res.Direct.Col != 6 {
			t.Fatalf("CRLF sibling jump failed: got %+v, want %s:3:6", res, sibPath)
		}
	})
}

func TestGoASTNav_AccuracyAndConservativeDowngrade(t *testing.T) {
	base := "package demo\ntype A struct{}\ntype B struct{}\nfunc(A) Save(){}\nfunc(B) Save(){}\n"
	pad := strings.Repeat("// 123456789abcdefghijklmnop\n", 110000)

	cases := []struct {
		name          string
		src           string
		sym           string
		wantExactLine int  // >0 => must be NavConfidenceExact at this line; 0 => must NOT auto-jump (either nil or Candidate)
		wantNoJump    bool // true => Direct must be nil and Choices must be empty
		wantCandidate bool // true => Direct must be nil and Confidence == NavConfidenceCandidate
	}{
		{
			name:          "method-vs-free",
			src:           base + "func Save(){}\nfunc main(){ Save() }\n",
			sym:           "Save",
			wantExactLine: 6,
		},
		{
			name:          "shadow-call",
			src:           base + "func pair()(int,A){return 0,A{}}\nfunc f(){ pair:=func()(int,B){return 0,B{}}; _, repo := pair(); repo.Save() }\n",
			sym:           "Save",
			wantExactLine: 5,
		},
		{
			name:          "shadow-call-unknown-callable-downgrades",
			src:           base + "func pair()(int,A){return 0,A{}}\nfunc getFn() any { return nil }\nfunc f(){ pair:=getFn(); _, repo := pair(); repo.Save() }\n",
			sym:           "Save",
			wantCandidate: true,
		},
		{
			name:          "local-type-alias",
			src:           base + "func f(){ type A = B; var repo A; repo.Save() }\n",
			sym:           "Save",
			wantExactLine: 5,
		},
		{
			name:          "local-defined-type-shadows-package-type",
			src:           base + "func f(){ type A struct{}; var repo A; repo.Save() }\n",
			sym:           "Save",
			wantCandidate: true,
		},
		{
			name:          "local-var-shadow",
			src:           base + "func f(){var repo A; tmp:=repo; { var repo B; _=repo; tmp.Save() } }\n",
			sym:           "Save",
			wantExactLine: 4,
		},
		{
			name:          "same-block-short-redecl",
			src:           base + "func f(){\nrepo:=A{}\nrepo, err:= A{},0\n_=err\nrepo.Save()\n}\n",
			sym:           "repo",
			wantExactLine: 7,
		},
		{
			name:          "same-block-param-short-redecl",
			src:           base + "func f(repo A){\nrepo, err := A{}, 0\n_=err\nrepo.Save()\n}\n",
			sym:           "repo",
			wantExactLine: 6,
		},
		{
			name:          "field-literal-elided-slice",
			src:           base + "var Key = 1\ntype Item struct{Key int}\nvar rows=[]Item{{Key: 123}}\n",
			sym:           "Key",
			wantExactLine: 7,
		},
		{
			name:          "field-literal-elided-map-value",
			src:           base + "var Key = 1\ntype Item struct{Key int}\nvar rows=map[string]Item{\"a\": {Key: 123}}\n",
			sym:           "Key",
			wantExactLine: 7,
		},
		{
			name:          "map-key-literal-still-resolves-var",
			src:           base + "var Key = 1\ntype Item struct{Key int}\nvar m=map[int]string{Key: \"ok\"}\n",
			sym:           "Key",
			wantExactLine: 6,
		},
		{
			name:       "raw-text-in-large",
			src:        base + "func helper(){}\nconst fake = " + "`func helper() {}`" + "\n" + pad,
			sym:        "helper",
			wantNoJump: true,
		},
		{
			name:       "comment-in-large",
			src:        base + "func helper(){}\n// func helper() {}\n" + pad,
			sym:        "helper",
			wantNoJump: true,
		},
		{
			name:          "line-directive",
			src:           "package demo\n//line virtual.go:888\nfunc helper(){}\nfunc f(){helper()}\n",
			sym:           "helper",
			wantExactLine: 3,
		},
		{
			name:          "huge-closure-shadow",
			src:           base + "func helper(){}\nfunc f(){\nfn := func(helper func()){\n" + pad + "helper()\n}\nfn(nil)\n}\n",
			sym:           "helper",
			wantCandidate: true,
		},
		{
			name:          "huge-grouped-var-shadow",
			src:           base + "func helper(){}\nfunc f(){\nvar (\nhelper = func(){}\n)\n" + pad + "helper()\n}\n",
			sym:           "helper",
			wantCandidate: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			p := filepath.Join(root, "a.go")
			mustWriteFile(t, p, tc.src)
			eng := newTestEngine(t, root)
			doc, err := eng.GetOrOpenDocumentDeferredLSP(p)
			if err != nil {
				t.Fatal(err)
			}
			off := strings.LastIndex(doc.Buffer.String(), tc.sym)
			res := navAt(t, eng, doc, off)
			switch {
			case tc.wantExactLine > 0:
				if res.Confidence != NavConfidenceExact || res.Direct == nil || res.Direct.Line != tc.wantExactLine {
					t.Fatalf("want exact line %d, got direct=%+v confidence=%s choices=%d stop=%q",
						tc.wantExactLine, res.Direct, res.Confidence, len(res.Choices), res.StopReason)
				}
			case tc.wantNoJump:
				if res.Direct != nil || len(res.Choices) > 0 {
					t.Fatalf("want no jump, got direct=%+v confidence=%s choices=%d", res.Direct, res.Confidence, len(res.Choices))
				}
			case tc.wantCandidate:
				if res.Direct != nil || res.Confidence != NavConfidenceCandidate || len(res.Choices) == 0 {
					t.Fatalf("want conservative candidate downgrade, got direct=%+v confidence=%s choices=%d",
						res.Direct, res.Confidence, len(res.Choices))
				}
			}
		})
	}
}

func TestGoASTNav_GoListBuildAndModuleParity(t *testing.T) {
	modes := []string{
		"work-replace",
		"module-replace",
		"vendor-auto-replace",
		"mod-readonly",
		"missing-explicit",
		"cgo-off",
		"custom-tag",
		"platform",
		"tag-negative",
		"work-vendor",
		"work-other-replace",
		"build-arch",
	}

	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			app := filepath.Join(root, "app")
			src := "package demo\nimport \"example.com/dep\"\nfunc f(){dep.Run()}\n"
			t.Setenv("GOFLAGS", "")
			t.Setenv("GOWORK", "off")
			t.Setenv("CGO_ENABLED", "0")
			t.Setenv("GOMODCACHE", filepath.Join(root, "cache"))
			dep := filepath.Join(root, "dep")
			other := filepath.Join(root, "other")
			otherMod := filepath.Join(other, "go.mod")
			mustWriteFile(t, filepath.Join(dep, "go.mod"), "module example.com/dep\n\ngo 1.24\n")
			mustWriteFile(t, filepath.Join(dep, "go.go"), "package dep\nfunc Run(){}\n")
			mustWriteFile(t, otherMod, "module example.com/dep\n\ngo 1.24\n")
			mustWriteFile(t, filepath.Join(other, "go.go"), "package dep\nfunc Run(){}\n")
			mod := "module example.com/demo\n\ngo 1.24\n\nrequire example.com/dep v1.0.0\nreplace example.com/dep => ../dep\n"

			runGo := func(args ...string) (string, error) {
				c := exec.Command("go", args...)
				c.Dir = app
				out, err := c.CombinedOutput()
				return strings.TrimSpace(string(out)), err
			}
			goListArgs := []string{"list", "-f", "{{.Dir}}", "example.com/dep"}

			if strings.HasPrefix(mode, "work-") {
				text := "go 1.24\nuse ./app\n"
				if mode == "work-replace" {
					text += "replace example.com/dep => ./other\n"
				}
				if mode == "work-other-replace" {
					text += "use ./other\n"
					mod = "module example.com/demo\n\ngo 1.24\n\nrequire example.com/dep v1.0.0\n"
					mustWriteFile(t, otherMod, "module example.com/other\n\ngo 1.24\nreplace example.com/dep => ../dep\n")
					mustWriteFile(t, filepath.Join(root, "cache", "example.com", "dep@v1.0.0", "copy.go"), "package dep\nfunc Run(){}\n")
				}
				work := filepath.Join(root, "go.work")
				mustWriteFile(t, work, text)
				t.Setenv("GOWORK", work)
			}
			if mode == "missing-explicit" {
				mod = "module example.com/demo\n\ngo 1.24\n\nrequire example.com/dep v1.0.0\n"
				mustWriteFile(t, filepath.Join(app, "vendor", "modules.txt"), "# example.com/dep v1.0.0\nexample.com/dep\n")
				mustWriteFile(t, filepath.Join(app, "vendor", "example.com", "dep", "vendored.go"), "package dep\nfunc Run(){}\n")
			}

			archTag := "amd64.v1"
			if runtime.GOARCH == "arm64" {
				archTag = "arm64.v8.0"
			}
			tags := map[string]string{
				"cgo-off":      "cgo",
				"custom-tag":   "integration",
				"tag-negative": "integration",
				"platform":     "linux",
				"build-arch":   archTag,
			}
			if tag := tags[mode]; tag != "" {
				mod = "module example.com/demo\n\ngo 1.24\n"
				src = "package demo\nfunc f(){ Run() }\n"
				goListArgs = []string{"list", "-f", "{{join .GoFiles \",\"}}", "."}
				if mode == "custom-tag" {
					goListArgs = []string{"list", "-tags=integration", "-f", "{{join .GoFiles \",\"}}", "."}
				}
				if mode == "tag-negative" {
					t.Setenv("GOFLAGS", "-tags=integration")
				}
				if mode == "platform" {
					mustWriteFile(t, filepath.Join(app, "on_linux_arm64.go"), "package demo\nfunc Run(){}\n")
					mustWriteFile(t, filepath.Join(app, "off_darwin_arm64.go"), "package demo\nfunc Run(){}\n")
					mustWriteFile(t, filepath.Join(app, "off_windows_amd64.go"), "package demo\nfunc Run(){}\n")
					mustWriteFile(t, filepath.Join(app, "off_linux_amd64.go"), "package demo\nfunc Run(){}\n")
					mustWriteFile(t, filepath.Join(app, "off_darwin_amd64.go"), "package demo\nfunc Run(){}\n")
				} else {
					mustWriteFile(t, filepath.Join(app, "on.go"), "//go:build "+tag+"\n\npackage demo\nfunc Run(){}\n")
					mustWriteFile(t, filepath.Join(app, "off.go"), "//go:build !"+tag+"\n\npackage demo\nfunc Run(){}\n")
				}
			}

			p := filepath.Join(app, "main.go")
			mustWriteFile(t, p, src)
			mustWriteFile(t, filepath.Join(app, "go.mod"), mod)

			switch mode {
			case "mod-readonly", "vendor-auto-replace":
				if out, err := runGo("mod", "vendor"); err != nil {
					t.Fatalf("go mod vendor: %s %v", out, err)
				}
				if mode == "mod-readonly" {
					t.Setenv("GOFLAGS", "-mod=readonly")
				}
			case "work-vendor":
				if out, err := runGo("work", "vendor"); err != nil {
					t.Fatalf("go work vendor: %s %v", out, err)
				}
			}

			eng := newTestEngine(t, app)
			if mode == "custom-tag" {
				cfg := lsp.GoplsConfig()
				cfg.ExtraBuildFlags = []string{"-tags=integration"}
				eng.ConfigureLSPs([]lsp.ServerConfig{cfg})
			}
			doc, err := eng.GetOrOpenDocumentDeferredLSP(p)
			if err != nil {
				t.Fatal(err)
			}
			nav := navAt(t, eng, doc, strings.Index(src, "Run"))
			out, err := runGo(goListArgs...)
			t.Logf("mode=%s go list=%q err=%v nav=%+v conf=%s", mode, out, err, nav.Direct, nav.Confidence)

			if mode == "missing-explicit" {
				if err == nil {
					t.Fatalf("expected go list to fail on missing ## explicit")
				}
				if nav.Direct != nil && nav.Confidence == NavConfidenceExact {
					t.Fatalf("must NOT claim exact target on inconsistent vendor missing ## explicit: %+v", nav)
				}
				return
			}
			if err != nil {
				t.Fatalf("go list failed unexpectedly: %s (%v)", out, err)
			}
			if nav.Direct == nil || nav.Confidence != NavConfidenceExact {
				t.Fatalf("expected NavConfidenceExact matching go list %q, got direct=%+v conf=%s choices=%d",
					out, nav.Direct, nav.Confidence, len(nav.Choices))
			}
			if tags[mode] != "" {
				if !strings.Contains(out, filepath.Base(nav.Direct.Path)) {
					t.Fatalf("nav chose %s, not in go list %q", nav.Direct.Path, out)
				}
			} else if !sameCleanDir(filepath.Dir(nav.Direct.Path), out) {
				t.Fatalf("nav dir %s != go list dir %s", filepath.Dir(nav.Direct.Path), out)
			}
		})
	}

	// Unknown architecture micro-level tag without explicit GOAMD64/GOARM64 must downgrade to Candidate!
	t.Run("unknown-arch-microlevel-downgrades-to-candidate", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("GOFLAGS", "")
		t.Setenv("GOAMD64", "")
		t.Setenv("GOARM64", "")
		unknownTag := "amd64.v3"
		if runtime.GOARCH == "arm64" {
			unknownTag = "arm64.v8.2"
		}
		mustWriteFile(t, filepath.Join(root, "go.mod"), "module example.com/micro\n\ngo 1.24\n")
		mustWriteFile(t, filepath.Join(root, "on.go"), "//go:build "+unknownTag+"\n\npackage micro\nfunc Run(){}\n")
		mustWriteFile(t, filepath.Join(root, "off.go"), "//go:build !"+unknownTag+"\n\npackage micro\nfunc Run(){}\n")
		mainSrc := "package micro\nfunc f(){ Run() }\n"
		p := filepath.Join(root, "main.go")
		mustWriteFile(t, p, mainSrc)

		eng := newTestEngine(t, root)
		doc, err := eng.GetOrOpenDocumentDeferredLSP(p)
		if err != nil {
			t.Fatal(err)
		}
		res := navAt(t, eng, doc, strings.Index(mainSrc, "Run"))
		if res.Direct != nil || res.Confidence != NavConfidenceCandidate || len(res.Choices) != 2 {
			t.Fatalf("expected conservative candidate downgrade with 2 choices for unknown %s, got %+v", unknownTag, res)
		}
	})

	// Conflicting workspace use-module replaces without go.work override must not claim exact.
	t.Run("work-conflicting-use-replaces-never-exact", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("GOFLAGS", "")
		t.Setenv("GOMODCACHE", filepath.Join(root, "cache"))
		work := filepath.Join(root, "go.work")
		t.Setenv("GOWORK", work)
		mustWriteFile(t, work, "go 1.24\nuse (\n\t./app\n\t./other\n)\n")
		mustWriteFile(t, filepath.Join(root, "dep1", "go.mod"), "module example.com/dep\n\ngo 1.24\n")
		mustWriteFile(t, filepath.Join(root, "dep1", "d.go"), "package dep\nfunc Run(){}\n")
		mustWriteFile(t, filepath.Join(root, "dep2", "go.mod"), "module example.com/dep\n\ngo 1.24\n")
		mustWriteFile(t, filepath.Join(root, "dep2", "d.go"), "package dep\nfunc Run(){}\n")
		mustWriteFile(t, filepath.Join(root, "app", "go.mod"), "module example.com/app\n\ngo 1.24\nrequire example.com/dep v1.0.0\nreplace example.com/dep => ../dep1\n")
		mustWriteFile(t, filepath.Join(root, "other", "go.mod"), "module example.com/other\n\ngo 1.24\nreplace example.com/dep => ../dep2\n")
		src := "package app\nimport \"example.com/dep\"\nfunc f(){ dep.Run() }\n"
		p := filepath.Join(root, "app", "main.go")
		mustWriteFile(t, p, src)

		eng := newTestEngine(t, filepath.Join(root, "app"))
		doc, err := eng.GetOrOpenDocumentDeferredLSP(p)
		if err != nil {
			t.Fatal(err)
		}
		res := navAt(t, eng, doc, strings.Index(src, "Run"))
		if res.Direct != nil && res.Confidence == NavConfidenceExact {
			t.Fatalf("conflicting use-module replaces must not claim exact, got %+v", res)
		}
	})
}
