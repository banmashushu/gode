package engine

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"gode/internal/dap"
)

func byLineMap(lines []InlineDebugLine) map[int][]InlineDebugVar {
	m := make(map[int][]InlineDebugVar, len(lines))
	for _, l := range lines {
		m[l.Line] = l.Vars
	}
	return m
}

func varNames(vars []InlineDebugVar) []string {
	out := make([]string, len(vars))
	for i, v := range vars {
		out[i] = v.Name
	}
	return out
}

func assertLineNames(t *testing.T, got map[int][]InlineDebugVar, line int, want ...string) {
	t.Helper()
	vars, ok := got[line]
	if len(want) == 0 {
		if ok && len(vars) > 0 {
			t.Fatalf("line %d: expected no inline vars, got %v", line, varNames(vars))
		}
		return
	}
	if !ok {
		t.Fatalf("line %d: expected vars %v, got none (all lines: %v)", line, want, got)
	}
	actual := varNames(vars)
	if len(actual) != len(want) {
		t.Fatalf("line %d: got vars %v, want %v", line, actual, want)
	}
	for i := range want {
		if actual[i] != want[i] {
			t.Fatalf("line %d: got vars %v, want %v", line, actual, want)
		}
	}
}

func TestMapDebugInlineReceiverParamsVarAssignRangeAndFutureCutoff(t *testing.T) {
	src := strings.Join([]string{
		"package demo",                  // 1
		"",                              // 2
		"type Svc struct{ id int }",     // 3
		"",                              // 4
		"func (s *Svc) Process(",        // 5
		"	items []int,",                 // 6
		"	ch <-chan string,",            // 7
		"	anyVal any,",                  // 8
		") (out int) {",                 // 9
		"	var total int",                // 10
		"	bonus := 5",                   // 11
		"	total = bonus",                // 12
		"	for i, v := range items {",    // 13
		"		total += v",                  // 14
		"		_ = i",                       // 15
		"	}",                            // 16
		"	switch tv := anyVal.(type) {", // 17
		"	case int:",                    // 18
		"		total += tv",                 // 19
		"	}",                            // 20
		"	select {",                     // 21
		"	case msg := <-ch:",            // 22
		"		_ = msg",                     // 23
		"	default:",                     // 24
		"	}",                            // 25
		"	out = total + bonus",          // 26 <-- pausedLine1
		"	after := out * 2",             // 27 (> pausedLine1)
		"	total = after",                // 28 (> pausedLine1)
		"	return out",                   // 29 (> pausedLine1)
		"}",                             // 30
	}, "\n")

	vars := []dap.Variable{
		{Name: "s", Value: "*Svc{id: 7}", Type: "*demo.Svc"},
		{Name: "items", Value: "[]int{1, 2}", Type: "[]int"},
		{Name: "ch", Value: "chan string", Type: "<-chan string"},
		{Name: "anyVal", Value: "3", Type: "any"},
		{Name: "out", Value: "0", Type: "int"},
		{Name: "total", Value: "11", Type: "int"},
		{Name: "bonus", Value: "5", Type: "int"},
		{Name: "i", Value: "1", Type: "int"},
		{Name: "v", Value: "2", Type: "int"},
		{Name: "tv", Value: "3", Type: "int"},
		{Name: "msg", Value: `"ok"`, Type: "string"},
		{Name: "after", Value: "0", Type: "int"},
	}

	const pausedLine1 = 26
	lines := MapDebugInlineVars([]byte(src), pausedLine1, vars)

	// Verify strictly ascending line order and no line > pausedLine1.
	for idx, l := range lines {
		if l.Line > pausedLine1 {
			t.Fatalf("line %d exceeds pausedLine1 %d: %+v", l.Line, pausedLine1, l)
		}
		if idx > 0 && l.Line <= lines[idx-1].Line {
			t.Fatalf("lines not strictly sorted: %+v", lines)
		}
	}

	got := byLineMap(lines)
	assertLineNames(t, got, 5, "s")
	assertLineNames(t, got, 6, "items")
	assertLineNames(t, got, 7, "ch")
	assertLineNames(t, got, 8, "anyVal")
	assertLineNames(t, got, 9, "out")
	assertLineNames(t, got, 10, "total")
	assertLineNames(t, got, 11, "bonus")
	assertLineNames(t, got, 12, "total")
	assertLineNames(t, got, 13, "i", "v")
	assertLineNames(t, got, 14, "total")
	assertLineNames(t, got, 17, "tv")
	assertLineNames(t, got, 19, "total")
	assertLineNames(t, got, 22, "msg")
	assertLineNames(t, got, 26, "out", "total", "bonus")
	assertLineNames(t, got, 27)
	assertLineNames(t, got, 28)
	assertLineNames(t, got, 29)

	// Verify "after" (declared strictly after pausedLine1) was NOT leaked onto pausedLine1.
	for _, v := range got[26] {
		if v.Name == "after" {
			t.Fatalf("future-declared variable 'after' leaked onto pausedLine1")
		}
	}
	// Verify Type and FullValue are propagated.
	if got[5][0].Type != "*demo.Svc" || got[5][0].FullValue != "*Svc{id: 7}" {
		t.Fatalf("unexpected receiver var metadata: %+v", got[5][0])
	}
}

func TestMapDebugInlineNestedClosureIsolation(t *testing.T) {
	src := strings.Join([]string{
		"package demo",                  // 1
		"",                              // 2
		"func outer() {",                // 3
		"	x := 1",                       // 4
		"	fn := func(p int) {",          // 5
		"		x := 99",                     // 6
		"		y := x + p",                  // 7
		"		_ = y",                       // 8
		"	}",                            // 9
		"	_ = fn",                       // 10
		"	_ = x",                        // 11
		"}",                             // 12
		"",                              // 13
		"var pkgFn = func(k int) int {", // 14
		"	m := k + 1",                   // 15
		"	return m",                     // 16
		"}",                             // 17
	}, "\n")

	t.Run("outer_not_hijacked_by_inner_closure", func(t *testing.T) {
		vars := []dap.Variable{
			{Name: "x", Value: "1", Type: "int"},
			{Name: "fn", Value: "func(int)", Type: "func(int)"},
		}
		lines := MapDebugInlineVars([]byte(src), 10, vars)
		got := byLineMap(lines)

		assertLineNames(t, got, 4, "x")
		assertLineNames(t, got, 5, "fn")
		assertLineNames(t, got, 6) // inner closure x := 99 MUST NOT be annotated
		assertLineNames(t, got, 7)
		assertLineNames(t, got, 10, "fn")
		assertLineNames(t, got, 11) // > pausedLine1
	})

	t.Run("paused_inside_inner_closure", func(t *testing.T) {
		vars := []dap.Variable{
			{Name: "p", Value: "10", Type: "int"},
			{Name: "x", Value: "99", Type: "int"},
			{Name: "y", Value: "109", Type: "int"},
		}
		lines := MapDebugInlineVars([]byte(src), 7, vars)
		got := byLineMap(lines)

		assertLineNames(t, got, 4) // outer x := 1 MUST NOT be annotated
		assertLineNames(t, got, 5, "p")
		assertLineNames(t, got, 6, "x")
		assertLineNames(t, got, 7, "y", "x", "p")
		assertLineNames(t, got, 8)
	})

	t.Run("package_level_func_lit", func(t *testing.T) {
		vars := []dap.Variable{
			{Name: "k", Value: "4", Type: "int"},
			{Name: "m", Value: "5", Type: "int"},
		}
		lines := MapDebugInlineVars([]byte(src), 16, vars)
		got := byLineMap(lines)

		assertLineNames(t, got, 14, "k")
		assertLineNames(t, got, 15, "m")
		assertLineNames(t, got, 16, "m")
	})
}

func TestMapDebugInlineLineCapDedupeAndTruncation(t *testing.T) {
	src := strings.Join([]string{
		"package demo",                    // 1
		"",                                // 2
		"func work() {",                   // 3
		"	a, b, c, d, e := 1, 2, 3, 4, 5", // 4
		"	zhExact := \"\"",                // 5
		"	zhLong := \"\"",                 // 6
		"	multi := \"\"",                  // 7
		"	_ = a + b + a + c",              // 8 <-- pausedLine1
		"	_, _, _, _, _ = d, e, zhExact, zhLong, multi", // 9
		"}", // 10
	}, "\n")

	exact28ASCII := strings.Repeat("a", 28)
	longASCII := strings.Repeat("b", 40)
	exact28Chinese := strings.Repeat("中", 28) // 28 runes, 84 bytes
	longChinese := "中文调试信息展示超过二十八个字符应该被安全截断且不破坏编码"
	multilineVal := "line1\r\nline2\tindented\nline3"

	vars := []dap.Variable{
		{Name: "a", Value: exact28ASCII, Type: "string"},
		{Name: "b", Value: longASCII, Type: "string"},
		{Name: "c", Value: "3", Type: "int"},
		{Name: "d", Value: "4", Type: "int"},
		{Name: "e", Value: "5", Type: "int"},
		{Name: "zhExact", Value: exact28Chinese, Type: "string"},
		{Name: "zhLong", Value: longChinese, Type: "string"},
		{Name: "multi", Value: multilineVal, Type: "string"},
	}

	lines := MapDebugInlineVars([]byte(src), 8, vars)
	got := byLineMap(lines)

	// Line 4 has 5 bindings -> capped at 3 in source order, and d/e must not spill onto pausedLine1.
	assertLineNames(t, got, 4, "a", "b", "c")
	// Line 8 has duplicate reference to 'a' -> deduplicated in left-to-right order.
	assertLineNames(t, got, 8, "a", "b", "c")

	// Exact 28 ASCII runes: not truncated.
	if got[4][0].Value != exact28ASCII || got[4][0].FullValue != exact28ASCII {
		t.Fatalf("exact 28 ASCII should not be truncated: %+v", got[4][0])
	}

	// 40 ASCII runes: truncated to 28 runes ending with "…", FullValue preserved.
	bVar := got[4][1]
	if utf8.RuneCountInString(bVar.Value) != 28 || !strings.HasSuffix(bVar.Value, "…") {
		t.Fatalf("long ASCII value not truncated to 28 runes with ellipsis: %q (runes=%d)", bVar.Value, utf8.RuneCountInString(bVar.Value))
	}
	if bVar.FullValue != longASCII {
		t.Fatalf("FullValue altered: got %q, want %q", bVar.FullValue, longASCII)
	}

	// Exact 28 Chinese runes (84 bytes): MUST NOT be truncated.
	zhExactVar := got[5][0]
	if zhExactVar.Value != exact28Chinese {
		t.Fatalf("exact 28 Chinese runes should not be truncated: got %q (runes=%d)", zhExactVar.Value, utf8.RuneCountInString(zhExactVar.Value))
	}

	// >28 Chinese runes: rune-safe truncation to 28 runes with "…", valid UTF-8, FullValue intact.
	zhLongVar := got[6][0]
	if !utf8.ValidString(zhLongVar.Value) {
		t.Fatalf("truncated Chinese string is not valid UTF-8: %q", zhLongVar.Value)
	}
	if utf8.RuneCountInString(zhLongVar.Value) != 28 || !strings.HasSuffix(zhLongVar.Value, "…") {
		t.Fatalf("long Chinese string not truncated to 28 runes with ellipsis: %q (runes=%d)", zhLongVar.Value, utf8.RuneCountInString(zhLongVar.Value))
	}
	wantZhPrefix := string([]rune(longChinese)[:27]) + "…"
	if zhLongVar.Value != wantZhPrefix {
		t.Fatalf("unexpected Chinese truncation: got %q, want %q", zhLongVar.Value, wantZhPrefix)
	}
	if zhLongVar.FullValue != longChinese {
		t.Fatalf("Chinese FullValue altered: got %q, want %q", zhLongVar.FullValue, longChinese)
	}

	// Multiline/tab sanitization in Value, FullValue preserved verbatim.
	multiVar := got[7][0]
	if multiVar.Value != "line1 line2 indented line3" {
		t.Fatalf("unexpected sanitized multiline value: %q", multiVar.Value)
	}
	if multiVar.FullValue != multilineVal {
		t.Fatalf("multiline FullValue altered: got %q, want %q", multiVar.FullValue, multilineVal)
	}
}

func TestMapDebugInlinePausedLineReferences(t *testing.T) {
	t.Run("return_expression_refs", func(t *testing.T) {
		src := strings.Join([]string{
			"package demo",                     // 1
			"",                                 // 2
			"func sum(total, bonus int) int {", // 3
			"	return total + bonus",            // 4 <-- pausedLine1
			"}",                                // 5
		}, "\n")

		vars := []dap.Variable{
			{Name: "total", Value: "40", Type: "int"},
			{Name: "bonus", Value: "2", Type: "int"},
		}
		lines := MapDebugInlineVars([]byte(src), 4, vars)
		got := byLineMap(lines)

		assertLineNames(t, got, 3, "total", "bonus")
		assertLineNames(t, got, 4, "total", "bonus")
	})

	t.Run("skips_selector_field_struct_key_and_labels", func(t *testing.T) {
		src := strings.Join([]string{
			"package demo",                    // 1
			"",                                // 2
			"type User struct{ name string }", // 3
			"",                                // 4
			"func inspect(user User, userName string) {", // 5
			"	name := \"unrelated\"",                     // 6
			"	loop := 1",                                 // 7
			"	u := User{name: userName}",                 // 8 <-- pausedLine1 case A
			"	_ = user.name",                             // 9 <-- pausedLine1 case B
			"loop:",                                      // 10
			"	for range []int{1} {",                      // 11
			"		break loop",                               // 12 <-- pausedLine1 case C
			"	}",                                         // 13
			"	_, _, _ = name, loop, u",                   // 14
			"}",                                          // 15
		}, "\n")

		vars := []dap.Variable{
			{Name: "user", Value: `User{name: "bob"}`},
			{Name: "userName", Value: `"alice"`},
			{Name: "name", Value: `"unrelated"`},
			{Name: "loop", Value: "1"},
			{Name: "u", Value: `User{name: "alice"}`},
		}

		// Line 8: struct literal key "name" must not match local var "name".
		gotA := byLineMap(MapDebugInlineVars([]byte(src), 8, vars))
		assertLineNames(t, gotA, 8, "u", "userName")

		// Line 9: selector field ".name" must not match local var "name", only "user".
		gotB := byLineMap(MapDebugInlineVars([]byte(src), 9, vars))
		assertLineNames(t, gotB, 9, "user")

		// Line 12: branch label "loop" must not match local var "loop".
		gotC := byLineMap(MapDebugInlineVars([]byte(src), 12, vars))
		assertLineNames(t, gotC, 12)
	})

	t.Run("map_literal_key_is_matched", func(t *testing.T) {
		src := strings.Join([]string{
			"package demo", // 1
			"",             // 2
			"func mk(k string, v int) map[string]int {", // 3
			"	return map[string]int{k: v}",              // 4 <-- pausedLine1
			"}",                                         // 5
		}, "\n")

		vars := []dap.Variable{
			{Name: "k", Value: `"foo"`},
			{Name: "v", Value: "7"},
		}
		got := byLineMap(MapDebugInlineVars([]byte(src), 4, vars))
		assertLineNames(t, got, 4, "k", "v")
	})
}

func TestMapDebugInlineUnmatchedLocalsAndPseudoVars(t *testing.T) {
	src := strings.Join([]string{
		"package demo",        // 1
		"",                    // 2
		"func f(a int) int {", // 3
		"	b := a + 1",         // 4
		"	return b",           // 5 <-- pausedLine1
		"}",                   // 6
	}, "\n")

	t.Run("unmatched_captured_local_falls_back_to_paused_line", func(t *testing.T) {
		vars := []dap.Variable{
			{Name: "a", Value: "1"},
			{Name: "b", Value: "2"},
			{Name: "captured", Value: `"env"`},
			{Name: "~r0", Value: "2"},
			{Name: "", Value: "ignored"},
			{Name: "_", Value: "ignored"},
		}
		got := byLineMap(MapDebugInlineVars([]byte(src), 5, vars))
		assertLineNames(t, got, 3, "a")
		assertLineNames(t, got, 4, "b")
		// On line 5: source-referenced "b" comes first, then unmatched "captured"; "~r0" skipped.
		assertLineNames(t, got, 5, "b", "captured")
	})

	t.Run("only_pseudo_vars_shown_on_paused_line", func(t *testing.T) {
		vars := []dap.Variable{
			{Name: "~r0", Value: "42", Type: "int"},
		}
		got := byLineMap(MapDebugInlineVars([]byte(src), 5, vars))
		assertLineNames(t, got, 5, "~r0")
	})

	t.Run("empty_vars_or_invalid_line", func(t *testing.T) {
		if got := MapDebugInlineVars([]byte(src), 5, nil); len(got) != 0 {
			t.Fatalf("expected nil for empty vars, got %+v", got)
		}
		if got := MapDebugInlineVars([]byte(src), 0, []dap.Variable{{Name: "a", Value: "1"}}); len(got) != 0 {
			t.Fatalf("expected nil for pausedLine1=0, got %+v", got)
		}
	})
}

func TestMapDebugInlineFallbackSyntaxErrorAndNoEnclosingFunc(t *testing.T) {
	vars := []dap.Variable{
		{Name: "a", Value: "1", Type: "int"},
		{Name: "b", Value: "2", Type: "int"},
		{Name: "c", Value: "3", Type: "int"},
		{Name: "d", Value: "4", Type: "int"},
		{Name: "e", Value: "5", Type: "int"},
	}

	t.Run("syntax_error_fallback_up_to_4_vars", func(t *testing.T) {
		broken := []byte("package demo\nfunc broken( {\n\tx := ???\n")
		lines := MapDebugInlineVars(broken, 3, vars)
		if len(lines) != 1 || lines[0].Line != 3 {
			t.Fatalf("expected single fallback line 3, got %+v", lines)
		}
		assertLineNames(t, byLineMap(lines), 3, "a", "b", "c", "d")
	})

	t.Run("non_go_file_fallback", func(t *testing.T) {
		plain := []byte("not go source at all\njust plain text\n")
		lines := MapDebugInlineVars(plain, 2, vars)
		if len(lines) != 1 || lines[0].Line != 2 {
			t.Fatalf("expected single fallback line 2, got %+v", lines)
		}
		assertLineNames(t, byLineMap(lines), 2, "a", "b", "c", "d")
	})

	t.Run("no_enclosing_function_fallback", func(t *testing.T) {
		src := []byte("package demo\n\nvar top = 123\n\nfunc other() {\n\tx := 1\n\t_ = x\n}\n")
		lines := MapDebugInlineVars(src, 3, vars)
		if len(lines) != 1 || lines[0].Line != 3 {
			t.Fatalf("expected single fallback line 3, got %+v", lines)
		}
		assertLineNames(t, byLineMap(lines), 3, "a", "b", "c", "d")
	})

	t.Run("crlf_line_endings", func(t *testing.T) {
		crlf := "package demo\r\n\r\nfunc f(a int) int {\r\n\tb := a + 1\r\n\treturn b\r\n}\r\n"
		lines := MapDebugInlineVars([]byte(crlf), 5, []dap.Variable{
			{Name: "a", Value: "10"},
			{Name: "b", Value: "11"},
		})
		got := byLineMap(lines)
		assertLineNames(t, got, 3, "a")
		assertLineNames(t, got, 4, "b")
		assertLineNames(t, got, 5, "b")
	})
}

func TestMapDebugInlineFormat(t *testing.T) {
	if got := FormatInlineDebugLine(nil); got != "" {
		t.Fatalf("expected empty string for nil vars, got %q", got)
	}
	got := FormatInlineDebugLine([]InlineDebugVar{
		{Name: "a", Value: "1"},
		{Name: "b", Value: `"hi"`},
	})
	want := `   a = 1, b = "hi"`
	if got != want {
		t.Fatalf("FormatInlineDebugLine = %q, want %q", got, want)
	}
}

func BenchmarkMapDebugInlineVars500Lines(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("package bench\n\n")
	for fn := 0; fn < 45; fn++ {
		fmt.Fprintf(&sb, "func helper%d(a, b int) int {\n", fn)
		sb.WriteString("\tx := a + b\n")
		sb.WriteString("\ty := x * 2\n")
		sb.WriteString("\tfor i := 0; i < 3; i++ {\n")
		sb.WriteString("\t\ty += i\n")
		sb.WriteString("\t}\n")
		sb.WriteString("\tif y > 10 {\n")
		sb.WriteString("\t\ty -= 5\n")
		sb.WriteString("\t}\n")
		sb.WriteString("\treturn y\n")
		sb.WriteString("}\n")
	}
	src := []byte(sb.String())
	pausedLine := strings.Count(sb.String(), "\n") - 2
	vars := []dap.Variable{
		{Name: "a", Value: "12", Type: "int"},
		{Name: "b", Value: "34", Type: "int"},
		{Name: "x", Value: "46", Type: "int"},
		{Name: "y", Value: "90", Type: "int"},
		{Name: "i", Value: "2", Type: "int"},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lines := MapDebugInlineVars(src, pausedLine, vars)
		if len(lines) == 0 {
			b.Fatal("expected mapped lines")
		}
	}
}
