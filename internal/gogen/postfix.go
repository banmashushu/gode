package gogen

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"strings"
	"unicode"
)

// PostfixCandidate describes a single Go postfix completion rewrite (e.g.
// `save().err` -> `if err := save(); err != nil { return ... }`).
// Applying the completion replaces src[ExprStart:cursorOffset] with RenderedText
// and places the caret at ExprStart + CaretDelta.
type PostfixCandidate struct {
	ID            string // e.g. "if", "else", "nn", "nil", "err", "for", "forr", "var", "return", "len", "print"
	Suffix        string // e.g. "err" (used as editor.Completion.Label)
	Detail        string // e.g. "postfix · if err != nil { return ... }"
	Expr          string // extracted left-hand expression, e.g. "save()"
	ExprStart     int    // byte offset in src where Expr begins (atomic Buffer.Edit start)
	DotOffset     int    // byte offset of '.'
	RenderedText  string // exact replacement text (with tabs matching current line indentation!)
	CaretDelta    int    // byte offset relative to ExprStart where caret should land after insertion
	AutoImportPkg string // e.g. "fmt" for .print
}

// MatchPostfix inspects src at cursorOffset and returns all matching Go postfix
// completion candidates (filtered case-insensitively by the suffix typed after '.').
// Returns nil if cursorOffset is inside a string/rune literal or comment, or if
// there is no valid Go expression before '.'.
func MatchPostfix(src []byte, cursorOffset int) []PostfixCandidate {
	if cursorOffset <= 0 || cursorOffset > len(src) {
		return nil
	}

	// Find trailing [a-zA-Z]* prefix and the '.' immediately before it on the current line.
	lineStart := lineStartOf(src, cursorOffset)
	prefixStart := cursorOffset
	for prefixStart > lineStart && isASCIILetter(src[prefixStart-1]) {
		prefixStart--
	}
	if prefixStart <= lineStart || src[prefixStart-1] != '.' {
		return nil
	}
	dotOffset := prefixStart - 1
	// Reject '..' or '...' (variadic ellipsis).
	if dotOffset > lineStart && src[dotOffset-1] == '.' {
		return nil
	}
	// Require a non-whitespace character immediately before '.'.
	if dotOffset <= lineStart || isHorizontalSpace(src[dotOffset-1]) {
		return nil
	}

	// Reject if cursor lies inside a string, raw string, rune literal, or comment.
	if lexStateAt(src, cursorOffset) != lexNormal {
		return nil
	}

	typedPrefix := string(src[prefixStart:cursorOffset])

	expr, exprNode, exprStart, atStmtStart, ok := extractPostfixExpr(src, lineStart, dotOffset)
	if !ok {
		return nil
	}

	exprLineStart := lineStartOf(src, exprStart)
	indent := leadingIndent(src, exprLineStart)

	lowerPrefix := strings.ToLower(typedPrefix)
	matches := func(suffix string) bool {
		return lowerPrefix == "" || strings.HasPrefix(suffix, lowerPrefix)
	}

	// Lazily inspect enclosing function only if ".err" is allowed and matches the typed prefix.
	var errRendered, errDetail string
	var errCaret int
	if atStmtStart && matches("err") {
		errRendered, errCaret, errDetail = renderErrPostfix(src, expr, exprNode, exprStart, dotOffset, cursorOffset, indent)
	}

	type tmplSpec struct {
		id         string
		suffix     string
		detail     string
		autoImport string
		stmtOnly   bool
		build      func() (string, int)
	}

	shortExpr := compactPreview(expr, 24)
	itemVar := singularLoopVar(expr)
	negExpr := negateExpr(expr, exprNode)

	specs := []tmplSpec{
		{
			id:       "if",
			suffix:   "if",
			detail:   fmt.Sprintf("postfix · if %s { ... }", shortExpr),
			stmtOnly: true,
			build: func() (string, int) {
				return renderWithCaret("if "+expr+" {\n"+indent+"\t", "\n"+indent+"}")
			},
		},
		{
			id:       "else",
			suffix:   "else",
			detail:   fmt.Sprintf("postfix · if %s { ... }", compactPreview(negExpr, 24)),
			stmtOnly: true,
			build: func() (string, int) {
				return renderWithCaret("if "+negExpr+" {\n"+indent+"\t", "\n"+indent+"}")
			},
		},
		{
			id:       "nn",
			suffix:   "nn",
			detail:   fmt.Sprintf("postfix · if %s != nil { ... }", shortExpr),
			stmtOnly: true,
			build: func() (string, int) {
				return renderWithCaret("if "+expr+" != nil {\n"+indent+"\t", "\n"+indent+"}")
			},
		},
		{
			id:       "nil",
			suffix:   "nil",
			detail:   fmt.Sprintf("postfix · if %s == nil { ... }", shortExpr),
			stmtOnly: true,
			build: func() (string, int) {
				return renderWithCaret("if "+expr+" == nil {\n"+indent+"\t", "\n"+indent+"}")
			},
		},
		{
			id:       "err",
			suffix:   "err",
			detail:   errDetail,
			stmtOnly: true,
			build: func() (string, int) {
				return errRendered, errCaret
			},
		},
		{
			id:       "for",
			suffix:   "for",
			detail:   fmt.Sprintf("postfix · for i := 0; i < %s; i++ { ... }", shortExpr),
			stmtOnly: true,
			build: func() (string, int) {
				return renderWithCaret("for i := 0; i < "+expr+"; i++ {\n"+indent+"\t", "\n"+indent+"}")
			},
		},
		{
			id:       "forr",
			suffix:   "forr",
			detail:   fmt.Sprintf("postfix · for _, %s := range %s { ... }", itemVar, shortExpr),
			stmtOnly: true,
			build: func() (string, int) {
				return renderWithCaret("for _, "+itemVar+" := range "+expr+" {\n"+indent+"\t", "\n"+indent+"}")
			},
		},
		{
			id:       "var",
			suffix:   "var",
			detail:   fmt.Sprintf("postfix · v := %s", shortExpr),
			stmtOnly: true,
			build: func() (string, int) {
				return renderWithCaret("v", " := "+expr)
			},
		},
		{
			id:       "return",
			suffix:   "return",
			detail:   fmt.Sprintf("postfix · return %s", shortExpr),
			stmtOnly: true,
			build: func() (string, int) {
				return renderWithCaret("return "+expr, "")
			},
		},
		{
			id:       "len",
			suffix:   "len",
			detail:   fmt.Sprintf("postfix · len(%s)", shortExpr),
			stmtOnly: false,
			build: func() (string, int) {
				return renderWithCaret("len("+expr+")", "")
			},
		},
		{
			id:         "print",
			suffix:     "print",
			detail:     fmt.Sprintf("postfix · fmt.Printf(\"%%+v\\n\", %s)", shortExpr),
			autoImport: "fmt",
			stmtOnly:   true,
			build: func() (string, int) {
				return renderWithCaret(`fmt.Printf("%+v\n", `+expr+")", "")
			},
		},
	}

	var out []PostfixCandidate
	for _, s := range specs {
		if s.stmtOnly && !atStmtStart {
			continue
		}
		if !matches(s.suffix) {
			continue
		}
		rendered, caret := s.build()
		out = append(out, PostfixCandidate{
			ID:            s.id,
			Suffix:        s.suffix,
			Detail:        s.detail,
			Expr:          expr,
			ExprStart:     exprStart,
			DotOffset:     dotOffset,
			RenderedText:  rendered,
			CaretDelta:    caret,
			AutoImportPkg: s.autoImport,
		})
	}
	return out
}

type lexState uint8

const (
	lexNormal lexState = iota
	lexLineComment
	lexBlockComment
	lexString
	lexRawString
	lexRune
)

// lexStateAt determines the Go lexical state at byte offset pos in src.
func lexStateAt(src []byte, pos int) lexState {
	if pos > len(src) {
		pos = len(src)
	}
	state := lexNormal
	for i := 0; i < pos; i++ {
		c := src[i]
		switch state {
		case lexNormal:
			switch c {
			case '/':
				if i+1 < pos {
					switch src[i+1] {
					case '/':
						state = lexLineComment
						i++
					case '*':
						state = lexBlockComment
						i++
					}
				}
			case '"':
				state = lexString
			case '`':
				state = lexRawString
			case '\'':
				state = lexRune
			}
		case lexLineComment:
			if c == '\n' {
				state = lexNormal
			}
		case lexBlockComment:
			if c == '*' && i+1 < pos && src[i+1] == '/' {
				state = lexNormal
				i++
			}
		case lexString:
			if c == '\\' {
				i++ // skip escaped character
			} else if c == '"' || c == '\n' {
				state = lexNormal
			}
		case lexRawString:
			if c == '`' {
				state = lexNormal
			}
		case lexRune:
			if c == '\\' {
				i++ // skip escaped character
			} else if c == '\'' || c == '\n' {
				state = lexNormal
			}
		}
	}
	return state
}

type scannedToken struct {
	tok    token.Token
	lit    string
	offset int // absolute byte offset in src
}

// extractPostfixExpr walks backward from dotOffset across balanced (), [], {}
// stopping at Go expression boundaries, validates the extracted expression
// with go/parser.ParseExpr, and reports whether the expression begins at a
// statement boundary (allowing statement-level templates).
func extractPostfixExpr(src []byte, lineStart, dotOffset int) (string, ast.Expr, int, bool, bool) {
	windowStart := lineStart
	// Allow multiline balanced calls / composite literals when '.' immediately follows ')', ']', or '}'.
	lastByte := src[dotOffset-1]
	if lastByte == ')' || lastByte == ']' || lastByte == '}' {
		candStart := walkBackLines(src, lineStart, 32, 4096)
		if lexStateAt(src, candStart) == lexNormal {
			windowStart = candStart
		}
	}

	window := src[windowStart:dotOffset]
	fset := token.NewFileSet()
	tf := fset.AddFile("", fset.Base(), len(window))
	var sc scanner.Scanner
	sc.Init(tf, window, nil, scanner.ScanComments)

	var toks []scannedToken
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		relOff := tf.Offset(pos)
		// Drop synthetic EOF semicolon inserted by go/scanner.
		if tok == token.SEMICOLON && relOff >= len(window) {
			continue
		}
		toks = append(toks, scannedToken{
			tok:    tok,
			lit:    lit,
			offset: windowStart + relOff,
		})
	}
	// Strip trailing auto-inserted newline semicolons if any.
	for len(toks) > 0 && toks[len(toks)-1].tok == token.SEMICOLON && toks[len(toks)-1].lit == "\n" {
		toks = toks[:len(toks)-1]
	}
	if len(toks) == 0 {
		return "", nil, 0, false, false
	}
	// Reject numeric literals as postfix receivers (e.g. `1.e`, `42.i`, `3.14`, `a + 1.e`).
	if isNumericLiteralToken(toks[len(toks)-1].tok) {
		return "", nil, 0, false, false
	}

	parenDepth, brackDepth, braceDepth := 0, 0, 0
	inNested := func() bool {
		return parenDepth > 0 || brackDepth > 0 || braceDepth > 0
	}

	exprLineStart := lineStart
	startIdx := 0
	stopTok := token.ILLEGAL
	stopped := false

	for i := len(toks) - 1; i >= 0; i-- {
		t := toks[i]
		if !inNested() && t.offset < exprLineStart {
			startIdx = i + 1
			stopped = true
			break
		}

		switch t.tok {
		case token.RPAREN:
			parenDepth++
			continue
		case token.RBRACK:
			brackDepth++
			continue
		case token.RBRACE:
			braceDepth++
			continue
		case token.LPAREN:
			if parenDepth > 0 {
				parenDepth--
				if !inNested() {
					exprLineStart = lineStartOf(src, t.offset)
				}
				continue
			}
			startIdx = i + 1
			stopTok = t.tok
			stopped = true
		case token.LBRACK:
			if brackDepth > 0 {
				brackDepth--
				if !inNested() {
					exprLineStart = lineStartOf(src, t.offset)
				}
				continue
			}
			startIdx = i + 1
			stopTok = t.tok
			stopped = true
		case token.LBRACE:
			if braceDepth > 0 {
				braceDepth--
				if !inNested() {
					exprLineStart = lineStartOf(src, t.offset)
				}
				continue
			}
			startIdx = i + 1
			stopTok = t.tok
			stopped = true
		}
		if stopped {
			break
		}
		if inNested() {
			continue
		}

		if isExprBoundaryToken(t.tok) {
			startIdx = i + 1
			stopTok = t.tok
			stopped = true
			break
		}

		// Channel send `ch <- val` vs channel receive `<-ch`.
		if t.tok == token.ARROW {
			if prev := prevNonCommentTokenOnLine(toks, i, exprLineStart); prev != nil && canEndExpr(prev.tok) {
				startIdx = i + 1
				stopTok = t.tok
				stopped = true
				break
			}
		}
	}

	if parenDepth != 0 || brackDepth != 0 || braceDepth != 0 {
		return "", nil, 0, false, false
	}
	if startIdx >= len(toks) {
		return "", nil, 0, false, false
	}
	// Reject declaration headers (e.g. `package foo.if`, `type Bar.if`, `var x.if`, `func foo.if`, `func (r T) Foo.if`).
	if isDeclStopToken(stopTok) {
		return "", nil, 0, false, false
	}
	if toks[startIdx].tok == token.FUNC {
		// Only allow valid func literal / IIFE expressions like `func() int { return 1 }().var`;
		// never strip `func` or `func (r T)` to match a function/method declaration name.
		candStart := toks[startIdx].offset
		raw := strings.TrimSpace(string(src[candStart:dotOffset]))
		if raw != "" {
			if node, err := parser.ParseExpr(raw); err == nil && isValidParsedExpr(node) {
				atStmt := isStatementStartContext(src, toks, startIdx, candStart)
				return raw, node, candStart, atStmt, true
			}
		}
		return "", nil, 0, false, false
	}

	// Validate the extracted expression with go/parser.ParseExpr.
	// If the full span fails (e.g. missing paren earlier on the line), try
	// advancing across depth-0 token boundaries to find the longest valid suffix.
	pDepth, bDepth, cDepth := 0, 0, 0
	for candIdx := startIdx; candIdx < len(toks); candIdx++ {
		if pDepth == 0 && bDepth == 0 && cDepth == 0 && toks[candIdx].tok != token.COMMENT {
			// Do not strip past a declaration header keyword.
			if candIdx > startIdx && isDeclStopToken(toks[candIdx-1].tok) {
				return "", nil, 0, false, false
			}
			candStart := toks[candIdx].offset
			raw := strings.TrimSpace(string(src[candStart:dotOffset]))
			if raw != "" {
				if node, err := parser.ParseExpr(raw); err == nil {
					if isBareTypeExpr(node) {
						return "", nil, 0, false, false
					}
					if isValidParsedExpr(node) {
						atStmt := isStatementStartContext(src, toks, candIdx, candStart)
						return raw, node, candStart, atStmt, true
					}
				}
			}
		}
		switch toks[candIdx].tok {
		case token.LPAREN:
			pDepth++
		case token.RPAREN:
			pDepth--
		case token.LBRACK:
			bDepth++
		case token.RBRACK:
			bDepth--
		case token.LBRACE:
			cDepth++
		case token.RBRACE:
			cDepth--
		}
	}

	return "", nil, 0, false, false
}

// isStatementDelimiterToken reports whether tok can immediately precede the
// start of a Go statement (permitting statement-level postfix templates like
// `.if`, `.for`, `.forr`, `.err`, `.var`, `.return`, `.print`).
func isStatementDelimiterToken(tok token.Token) bool {
	switch tok {
	case token.ILLEGAL, // start of line / no preceding token on line
		token.SEMICOLON,
		token.LBRACE,
		token.RBRACE,
		token.COLON:
		return true
	default:
		return false
	}
}

// isExprBoundaryToken reports tokens that delimit an expression on the left
// during backward scanning (including statement delimiters as well as
// expression-context prefixes such as `return`, `:=`, `=`, `,`, `if`, etc.).
func isExprBoundaryToken(tok token.Token) bool {
	switch tok {
	case token.SEMICOLON,
		token.COMMENT,
		token.COMMA,
		token.COLON,
		token.ASSIGN,
		token.DEFINE,
		token.ADD_ASSIGN,
		token.SUB_ASSIGN,
		token.MUL_ASSIGN,
		token.QUO_ASSIGN,
		token.REM_ASSIGN,
		token.AND_ASSIGN,
		token.OR_ASSIGN,
		token.XOR_ASSIGN,
		token.SHL_ASSIGN,
		token.SHR_ASSIGN,
		token.AND_NOT_ASSIGN,
		token.INC,
		token.DEC,
		token.ELLIPSIS,
		token.RETURN,
		token.GO,
		token.DEFER,
		token.IF,
		token.ELSE,
		token.FOR,
		token.SWITCH,
		token.SELECT,
		token.CASE,
		token.DEFAULT,
		token.VAR,
		token.CONST,
		token.TYPE,
		token.RANGE,
		token.PACKAGE,
		token.IMPORT,
		token.BREAK,
		token.CONTINUE,
		token.GOTO,
		token.FALLTHROUGH:
		return true
	default:
		return false
	}
}

func isStatementStartContext(src []byte, toks []scannedToken, candIdx, candStart int) bool {
	candLineStart := lineStartOf(src, candStart)
	prevIdx := prevNonCommentTokenIndexOnLine(toks, candIdx, candLineStart)
	prevTok := token.ILLEGAL
	if prevIdx >= 0 {
		prevTok = toks[prevIdx].tok
	}
	if !isStatementDelimiterToken(prevTok) {
		return false
	}
	if isInsideUnclosedParenOrBracket(src, candStart) {
		return false
	}
	// Reject `if init; cond.if`, `for init; cond.if`, `switch init; tag.if` headers
	// where `;` separates an init clause rather than two block statements.
	if prevTok == token.SEMICOLON && isControlHeaderSemicolon(toks, prevIdx, candLineStart) {
		return false
	}
	// Reject `User{Name: x.if}` composite literal key-value colons.
	if prevTok == token.COLON && !isStatementLabelOrCaseColon(toks, prevIdx, candLineStart) {
		return false
	}
	return true
}

func prevNonCommentTokenIndexOnLine(toks []scannedToken, idx, lineStart int) int {
	for j := idx - 1; j >= 0; j-- {
		if toks[j].offset < lineStart {
			return -1
		}
		if toks[j].tok == token.COMMENT {
			continue
		}
		return j
	}
	return -1
}

func isControlHeaderSemicolon(toks []scannedToken, semiIdx, lineStart int) bool {
	braceDepth := 0
	for j := semiIdx - 1; j >= 0 && toks[j].offset >= lineStart; j-- {
		switch toks[j].tok {
		case token.RBRACE:
			braceDepth++
		case token.LBRACE:
			if braceDepth > 0 {
				braceDepth--
			} else {
				return false
			}
		case token.IF, token.FOR, token.SWITCH:
			if braceDepth == 0 {
				return true
			}
		}
	}
	return false
}

func isStatementLabelOrCaseColon(toks []scannedToken, colonIdx, lineStart int) bool {
	// Walk backward on the current line to the start of the current statement clause.
	clauseStart := -1
	braceDepth, parenDepth, brackDepth := 0, 0, 0
	for j := colonIdx - 1; j >= 0 && toks[j].offset >= lineStart; j-- {
		switch toks[j].tok {
		case token.RBRACE:
			braceDepth++
		case token.RPAREN:
			parenDepth++
		case token.RBRACK:
			brackDepth++
		case token.LBRACE:
			if braceDepth > 0 {
				braceDepth--
			} else {
				// Composite literal `T{Key: val}` vs block `{ lbl: stmt }`:
				// if `{` is preceded on this line by an expression/type token that can
				// start a composite literal (e.g. `User{`, `map[K]V{`, `[]T{`), reject.
				if beforeBrace := prevNonCommentTokenOnLine(toks, j, lineStart); beforeBrace != nil {
					switch beforeBrace.tok {
					case token.IDENT, token.RBRACK, token.RBRACE:
						return false
					}
				}
				clauseStart = j + 1
				goto doneScan
			}
		case token.LPAREN:
			if parenDepth > 0 {
				parenDepth--
			} else {
				return false
			}
		case token.LBRACK:
			if brackDepth > 0 {
				brackDepth--
			} else {
				return false
			}
		case token.SEMICOLON:
			if braceDepth == 0 && parenDepth == 0 && brackDepth == 0 {
				clauseStart = j + 1
				goto doneScan
			}
		}
	}
doneScan:
	if clauseStart < 0 {
		// First token on line.
		clauseStart = 0
		for clauseStart < colonIdx && toks[clauseStart].offset < lineStart {
			clauseStart++
		}
	}
	// Skip comments at clause start.
	for clauseStart < colonIdx && toks[clauseStart].tok == token.COMMENT {
		clauseStart++
	}
	if clauseStart >= colonIdx {
		return false
	}
	firstTok := toks[clauseStart].tok
	if firstTok == token.CASE || firstTok == token.DEFAULT {
		return true
	}
	// Plain Go label (`loop: stmt`) has a single identifier between clause start and `:`.
	if firstTok == token.IDENT {
		nonCommentCount := 0
		for j := clauseStart; j < colonIdx; j++ {
			if toks[j].tok != token.COMMENT {
				nonCommentCount++
			}
		}
		return nonCommentCount == 1
	}
	return false
}

func isInsideUnclosedParenOrBracket(src []byte, offset int) bool {
	if offset <= 0 {
		return false
	}
	lineStart := lineStartOf(src, offset)
	winStart := walkBackLines(src, lineStart, 64, 8192)
	if lexStateAt(src, winStart) != lexNormal {
		winStart = lineStart
	}
	window := src[winStart:offset]
	fset := token.NewFileSet()
	tf := fset.AddFile("", fset.Base(), len(window))
	var sc scanner.Scanner
	sc.Init(tf, window, nil, 0)

	var toks []token.Token
	for {
		_, tok, _ := sc.Scan()
		if tok == token.EOF {
			break
		}
		toks = append(toks, tok)
	}

	rp, rb, rc := 0, 0, 0
	for i := len(toks) - 1; i >= 0; i-- {
		switch toks[i] {
		case token.RPAREN:
			rp++
		case token.LPAREN:
			if rp > 0 {
				rp--
			} else {
				return true
			}
		case token.RBRACK:
			rb++
		case token.LBRACK:
			if rb > 0 {
				rb--
			} else {
				return true
			}
		case token.RBRACE:
			rc++
		case token.LBRACE:
			if rc > 0 {
				rc--
			} else {
				// Reached an enclosing block/brace before any unclosed '(' or '['.
				return false
			}
		}
	}
	return false
}

func isNumericLiteralToken(tok token.Token) bool {
	return tok == token.INT || tok == token.FLOAT || tok == token.IMAG
}

func isDeclStopToken(tok token.Token) bool {
	switch tok {
	case token.PACKAGE, token.IMPORT, token.TYPE, token.VAR, token.CONST,
		token.GOTO, token.BREAK, token.CONTINUE:
		return true
	default:
		return false
	}
}

func prevNonCommentTokenOnLine(toks []scannedToken, idx, lineStart int) *scannedToken {
	for j := idx - 1; j >= 0; j-- {
		if toks[j].offset < lineStart {
			return nil
		}
		if toks[j].tok == token.COMMENT {
			continue
		}
		return &toks[j]
	}
	return nil
}

func canEndExpr(tok token.Token) bool {
	switch tok {
	case token.IDENT, token.INT, token.FLOAT, token.IMAG, token.CHAR, token.STRING,
		token.RPAREN, token.RBRACK, token.RBRACE:
		return true
	default:
		return false
	}
}

func isBareTypeExpr(node ast.Expr) bool {
	switch node.(type) {
	case *ast.FuncType, *ast.StructType, *ast.InterfaceType,
		*ast.MapType, *ast.ChanType, *ast.ArrayType:
		return true
	default:
		return false
	}
}

func isValidParsedExpr(node ast.Expr) bool {
	if node == nil || isBareTypeExpr(node) {
		return false
	}
	if lit, ok := node.(*ast.BasicLit); ok && isNumericLiteralToken(lit.Kind) {
		return false
	}
	valid := true
	ast.Inspect(node, func(n ast.Node) bool {
		if _, isBad := n.(*ast.BadExpr); isBad {
			valid = false
			return false
		}
		return valid
	})
	return valid
}

// renderErrPostfix builds the smart `.err` template using the enclosing
// function's return signature (if any) and distinguishes plain error variables
// (e.g. `err.err`) from call/computed expressions (e.g. `save().err`).
func renderErrPostfix(src []byte, expr string, exprNode ast.Expr, exprStart, dotOffset, cursorOffset int, indent string) (rendered string, caretDelta int, detail string) {
	isExistingVar := isDirectErrorExpr(exprNode)
	errVar := "err"
	header := "if err := " + expr + "; err != nil {"
	if isExistingVar {
		errVar = expr
		header = "if " + expr + " != nil {"
	}

	retStmt := buildEnclosingErrorReturn(src, exprStart, dotOffset, cursorOffset, errVar)
	if retStmt == "" {
		rendered, caretDelta = renderWithCaret(header+"\n"+indent+"\t", "\n"+indent+"}")
		detail = fmt.Sprintf("postfix · %s ... }", header)
		return rendered, caretDelta, detail
	}

	rendered, caretDelta = renderWithCaret(header+"\n"+indent+"\t"+retStmt, "\n"+indent+"}")
	detail = fmt.Sprintf("postfix · %s %s }", header, retStmt)
	return rendered, caretDelta, detail
}

func isDirectErrorExpr(node ast.Expr) bool {
	switch e := node.(type) {
	case *ast.Ident, *ast.SelectorExpr, *ast.IndexExpr:
		return true
	case *ast.ParenExpr:
		return isDirectErrorExpr(e.X)
	default:
		return false
	}
}

type enclosingFuncInfo struct {
	fnType      *ast.FuncType
	typeParams  map[string]bool
	fileTypes   map[string]ast.Expr
	fileImports map[string]string
	src         []byte
	fset        *token.FileSet
}

func buildEnclosingErrorReturn(src []byte, exprStart, dotOffset, cursorOffset int, errVar string) string {
	info := findEnclosingFunc(src, exprStart, dotOffset, cursorOffset)
	if info == nil || info.fnType == nil || info.fnType.Results == nil || len(info.fnType.Results.List) == 0 {
		return ""
	}

	var resultTypes []ast.Expr
	for _, field := range info.fnType.Results.List {
		count := len(field.Names)
		if count == 0 {
			count = 1
		}
		for i := 0; i < count; i++ {
			resultTypes = append(resultTypes, field.Type)
		}
	}
	if len(resultTypes) == 0 {
		return ""
	}

	// Find the last return slot of type `error`.
	errIdx := -1
	for i := len(resultTypes) - 1; i >= 0; i-- {
		if ident, ok := resultTypes[i].(*ast.Ident); ok && ident.Name == "error" {
			errIdx = i
			break
		}
	}
	if errIdx < 0 {
		return ""
	}

	parts := make([]string, len(resultTypes))
	for i, rt := range resultTypes {
		if i == errIdx {
			parts[i] = errVar
		} else {
			parts[i] = zeroValueExpr(rt, info)
		}
	}
	return "return " + strings.Join(parts, ", ")
}

func findEnclosingFunc(src []byte, exprStart, dotOffset, cursorOffset int) *enclosingFuncInfo {
	// First mask only `.prefix` (preserves expression & statements cleanly);
	// fall back to masking `expr.prefix` if parsing finds no enclosing func.
	if info := parseEnclosingFunc(maskRangeWithSpaces(src, dotOffset, cursorOffset), cursorOffset); info != nil {
		return info
	}
	return parseEnclosingFunc(maskRangeWithSpaces(src, exprStart, cursorOffset), cursorOffset)
}

func maskRangeWithSpaces(src []byte, start, end int) []byte {
	if start < 0 {
		start = 0
	}
	if end > len(src) {
		end = len(src)
	}
	out := make([]byte, len(src))
	copy(out, src)
	for i := start; i < end; i++ {
		if out[i] != '\n' && out[i] != '\r' {
			out[i] = ' '
		}
	}
	return out
}

func parseEnclosingFunc(masked []byte, cursorOffset int) *enclosingFuncInfo {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", masked, parser.SkipObjectResolution)
	if f == nil {
		return nil
	}

	// Index same-file type declarations for accurate zero-value inference.
	fileTypes := make(map[string]ast.Expr)
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil && ts.Type != nil {
				fileTypes[ts.Name.Name] = ts.Type
			}
		}
	}

	var bestType *ast.FuncType
	var bestRecv *ast.FieldList
	bestStart := -1

	consider := func(fnType *ast.FuncType, recv *ast.FieldList, body *ast.BlockStmt) {
		if fnType == nil || body == nil || !body.Lbrace.IsValid() {
			return
		}
		lOff := fset.Position(body.Lbrace).Offset
		if cursorOffset < lOff {
			return
		}
		if body.Rbrace.IsValid() {
			rOff := fset.Position(body.Rbrace).Offset
			if cursorOffset > rOff {
				return
			}
		}
		if lOff >= bestStart {
			bestStart = lOff
			bestType = fnType
			bestRecv = recv
		}
	}

	ast.Inspect(f, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			consider(fn.Type, fn.Recv, fn.Body)
		case *ast.FuncLit:
			consider(fn.Type, nil, fn.Body)
		}
		return true
	})

	if bestType == nil {
		return nil
	}

	typeParams := make(map[string]bool)
	if bestType.TypeParams != nil {
		for _, field := range bestType.TypeParams.List {
			for _, name := range field.Names {
				typeParams[name.Name] = true
			}
		}
	}
	if bestRecv != nil && len(bestRecv.List) > 0 {
		collectReceiverTypeParams(bestRecv.List[0].Type, typeParams)
	}

	return &enclosingFuncInfo{
		fnType:      bestType,
		typeParams:  typeParams,
		fileTypes:   fileTypes,
		fileImports: parseASTFileImportMap(f),
		src:         masked,
		fset:        fset,
	}
}

func collectReceiverTypeParams(expr ast.Expr, out map[string]bool) {
	switch e := expr.(type) {
	case *ast.StarExpr:
		collectReceiverTypeParams(e.X, out)
	case *ast.ParenExpr:
		collectReceiverTypeParams(e.X, out)
	case *ast.IndexExpr:
		if id, ok := e.Index.(*ast.Ident); ok {
			out[id.Name] = true
		}
	case *ast.IndexListExpr:
		for _, idx := range e.Indices {
			if id, ok := idx.(*ast.Ident); ok {
				out[id.Name] = true
			}
		}
	}
}

func zeroValueExpr(expr ast.Expr, info *enclosingFuncInfo) string {
	return zeroValueExprDepth(expr, info, 0)
}

func zeroValueExprDepth(expr ast.Expr, info *enclosingFuncInfo, depth int) string {
	if expr == nil || depth > 4 {
		return "nil"
	}
	switch t := expr.(type) {
	case *ast.ParenExpr:
		return zeroValueExprDepth(t.X, info, depth+1)
	case *ast.StarExpr, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.InterfaceType:
		return "nil"
	case *ast.ArrayType:
		if t.Len == nil {
			return "nil"
		}
		return exprSource(info.fset, info.src, t) + "{}"
	case *ast.StructType:
		return exprSource(info.fset, info.src, t) + "{}"
	case *ast.Ident:
		if z, ok := builtinZeroValue(t.Name); ok {
			return z
		}
		if info.typeParams[t.Name] {
			return "*new(" + t.Name + ")"
		}
		if underlying, ok := info.fileTypes[t.Name]; ok {
			switch underlying.(type) {
			case *ast.StructType:
				return t.Name + "{}"
			case *ast.ArrayType:
				if at := underlying.(*ast.ArrayType); at.Len != nil {
					return t.Name + "{}"
				}
				return "nil"
			default:
				return zeroValueExprDepth(underlying, info, depth+1)
			}
		}
		// Unknown same-package type (declared in another file: could be an interface,
		// scalar alias, slice, or struct) — `*new(T)` compiles for every Go type.
		return "*new(" + t.Name + ")"
	case *ast.SelectorExpr:
		if z, ok := knownStdlibZeroValue(t, info); ok {
			return z
		}
		raw := exprSource(info.fset, info.src, t)
		if raw == "" {
			return "nil"
		}
		return "*new(" + raw + ")"
	case *ast.IndexExpr:
		if z, ok := instantiatedZeroValue(t, t.X, info); ok {
			return z
		}
		raw := exprSource(info.fset, info.src, t)
		if raw == "" {
			return "nil"
		}
		return "*new(" + raw + ")"
	case *ast.IndexListExpr:
		if z, ok := instantiatedZeroValue(t, t.X, info); ok {
			return z
		}
		raw := exprSource(info.fset, info.src, t)
		if raw == "" {
			return "nil"
		}
		return "*new(" + raw + ")"
	default:
		return "nil"
	}
}

func instantiatedZeroValue(fullExpr, baseExpr ast.Expr, info *enclosingFuncInfo) (string, bool) {
	id, ok := baseExpr.(*ast.Ident)
	if !ok {
		return "", false
	}
	underlying, ok := info.fileTypes[id.Name]
	if !ok {
		return "", false
	}
	switch u := underlying.(type) {
	case *ast.StructType:
		raw := exprSource(info.fset, info.src, fullExpr)
		if raw != "" {
			return raw + "{}", true
		}
	case *ast.StarExpr, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.InterfaceType:
		return "nil", true
	case *ast.ArrayType:
		if u.Len == nil {
			return "nil", true
		}
		raw := exprSource(info.fset, info.src, fullExpr)
		if raw != "" {
			return raw + "{}", true
		}
	}
	return "", false
}

func knownStdlibZeroValue(sel *ast.SelectorExpr, info *enclosingFuncInfo) (string, bool) {
	if sel == nil || sel.Sel == nil {
		return "", false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	if !ok || pkgIdent.Name == "" {
		return "", false
	}
	typeName := sel.Sel.Name
	raw := exprSource(info.fset, info.src, sel)

	// Prefer canonical import path when the file declares imports (handles aliased imports).
	if impPath := info.fileImports[pkgIdent.Name]; impPath != "" {
		if z, matched := stdlibZeroByImportAndType(impPath, typeName, raw); matched {
			return z, true
		}
	}
	// Fall back to standard package identifier when snippet omits import declarations.
	return stdlibZeroByPkgNameAndType(pkgIdent.Name, typeName, raw)
}

func stdlibZeroByImportAndType(impPath, typeName, raw string) (string, bool) {
	key := impPath + "." + typeName
	if stdlibNilTypes[key] {
		return "nil", true
	}
	if stdlibNumericTypes[key] {
		return "0", true
	}
	if stdlibStructTypes[key] && raw != "" {
		return raw + "{}", true
	}
	return "", false
}

func stdlibZeroByPkgNameAndType(pkgName, typeName, raw string) (string, bool) {
	impPath, ok := stdlibPkgNameToImport[pkgName]
	if !ok {
		return "", false
	}
	return stdlibZeroByImportAndType(impPath, typeName, raw)
}

var stdlibPkgNameToImport = map[string]string{
	"ast":      "go/ast",
	"big":      "math/big",
	"bytes":    "bytes",
	"cipher":   "crypto/cipher",
	"color":    "image/color",
	"context":  "context",
	"driver":   "database/sql/driver",
	"encoding": "encoding",
	"flag":     "flag",
	"fmt":      "fmt",
	"fs":       "io/fs",
	"hash":     "hash",
	"http":     "net/http",
	"image":    "image",
	"io":       "io",
	"json":     "encoding/json",
	"net":      "net",
	"netip":    "net/netip",
	"os":       "os",
	"reflect":  "reflect",
	"regexp":   "regexp",
	"slog":     "log/slog",
	"sort":     "sort",
	"sql":      "database/sql",
	"strings":  "strings",
	"sync":     "sync",
	"syscall":  "syscall",
	"time":     "time",
	"token":    "go/token",
	"types":    "go/types",
	"url":      "net/url",
}

var stdlibNilTypes = map[string]bool{
	"context.Context":            true,
	"context.CancelFunc":         true,
	"crypto/cipher.AEAD":         true,
	"crypto/cipher.Block":        true,
	"crypto/cipher.BlockMode":    true,
	"crypto/cipher.Stream":       true,
	"database/sql.Result":        true,
	"database/sql.Scanner":       true,
	"database/sql/driver.Conn":   true,
	"database/sql/driver.Driver": true,
	"database/sql/driver.Result": true,
	"database/sql/driver.Rows":   true,
	"database/sql/driver.Stmt":   true,
	"database/sql/driver.Tx":     true,
	"database/sql/driver.Value":  true,
	"database/sql/driver.Valuer": true,
	"encoding.BinaryMarshaler":   true,
	"encoding.BinaryUnmarshaler": true,
	"encoding.TextMarshaler":     true,
	"encoding.TextUnmarshaler":   true,
	"encoding/json.Marshaler":    true,
	"encoding/json.RawMessage":   true,
	"encoding/json.Unmarshaler":  true,
	"flag.Getter":                true,
	"flag.Value":                 true,
	"fmt.Formatter":              true,
	"fmt.GoStringer":             true,
	"fmt.ScanState":              true,
	"fmt.Scanner":                true,
	"fmt.State":                  true,
	"fmt.Stringer":               true,
	"go/ast.Decl":                true,
	"go/ast.Expr":                true,
	"go/ast.Node":                true,
	"go/ast.Spec":                true,
	"go/ast.Stmt":                true,
	"go/types.Object":            true,
	"go/types.Type":              true,
	"hash.Hash":                  true,
	"hash.Hash32":                true,
	"hash.Hash64":                true,
	"image.Image":                true,
	"image/color.Color":          true,
	"image/color.Model":          true,
	"io.ByteReader":              true,
	"io.ByteScanner":             true,
	"io.ByteWriter":              true,
	"io.Closer":                  true,
	"io.ReadCloser":              true,
	"io.ReadSeekCloser":          true,
	"io.ReadSeeker":              true,
	"io.ReadWriteCloser":         true,
	"io.ReadWriteSeeker":         true,
	"io.ReadWriter":              true,
	"io.Reader":                  true,
	"io.ReaderAt":                true,
	"io.ReaderFrom":              true,
	"io.RuneReader":              true,
	"io.RuneScanner":             true,
	"io.Seeker":                  true,
	"io.StringWriter":            true,
	"io.WriteCloser":             true,
	"io.WriteSeeker":             true,
	"io.Writer":                  true,
	"io.WriterAt":                true,
	"io.WriterTo":                true,
	"io/fs.DirEntry":             true,
	"io/fs.FS":                   true,
	"io/fs.File":                 true,
	"io/fs.FileInfo":             true,
	"io/fs.GlobFS":               true,
	"io/fs.ReadDirFS":            true,
	"io/fs.ReadDirFile":          true,
	"io/fs.ReadFileFS":           true,
	"io/fs.StatFS":               true,
	"io/fs.SubFS":                true,
	"net.Addr":                   true,
	"net.Conn":                   true,
	"net.Error":                  true,
	"net.HardwareAddr":           true,
	"net.IP":                     true,
	"net.IPMask":                 true,
	"net.Listener":               true,
	"net.PacketConn":             true,
	"net/http.CookieJar":         true,
	"net/http.File":              true,
	"net/http.FileSystem":        true,
	"net/http.Flusher":           true,
	"net/http.Handler":           true,
	"net/http.HandlerFunc":       true,
	"net/http.Header":            true,
	"net/http.Hijacker":          true,
	"net/http.ResponseWriter":    true,
	"net/http.RoundTripper":      true,
	"net/url.Values":             true,
	"os.DirEntry":                true,
	"os.FileInfo":                true,
	"os.Signal":                  true,
	"reflect.Type":               true,
	"sort.Interface":             true,
}

var stdlibNumericTypes = map[string]bool{
	"go/token.Pos":    true,
	"go/token.Token":  true,
	"io/fs.FileMode":  true,
	"log/slog.Level":  true,
	"net.Flags":       true,
	"os.FileMode":     true,
	"reflect.ChanDir": true,
	"reflect.Kind":    true,
	"syscall.Errno":   true,
	"syscall.Signal":  true,
	"time.Duration":   true,
	"time.Month":      true,
	"time.Weekday":    true,
}

var stdlibStructTypes = map[string]bool{
	"bytes.Buffer":             true,
	"database/sql.NullBool":    true,
	"database/sql.NullFloat64": true,
	"database/sql.NullInt32":   true,
	"database/sql.NullInt64":   true,
	"database/sql.NullString":  true,
	"database/sql.NullTime":    true,
	"go/token.Position":        true,
	"log/slog.Attr":            true,
	"log/slog.Record":          true,
	"log/slog.Value":           true,
	"math/big.Float":           true,
	"math/big.Int":             true,
	"math/big.Rat":             true,
	"net/netip.Addr":           true,
	"net/netip.AddrPort":       true,
	"net/netip.Prefix":         true,
	"net/url.URL":              true,
	"regexp.Regexp":            true,
	"strings.Builder":          true,
	"sync.Mutex":               true,
	"sync.Once":                true,
	"sync.RWMutex":             true,
	"sync.WaitGroup":           true,
	"time.Time":                true,
}

func builtinZeroValue(name string) (string, bool) {
	switch name {
	case "bool":
		return "false", true
	case "string":
		return `""`, true
	case "int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
		"byte", "rune",
		"float32", "float64",
		"complex64", "complex128":
		return "0", true
	case "any", "error":
		return "nil", true
	default:
		return "", false
	}
}

func exprSource(fset *token.FileSet, src []byte, node ast.Node) string {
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

func negateExpr(expr string, node ast.Expr) string {
	if _, isBin := node.(*ast.BinaryExpr); isBin {
		return "!(" + expr + ")"
	}
	return "!" + expr
}

func renderWithCaret(beforeCaret, afterCaret string) (string, int) {
	return beforeCaret + afterCaret, len(beforeCaret)
}

// singularLoopVar derives a clean singular Go variable name for `.forr`
// (e.g. `users` -> `user`, `req.Items` -> `item`, `entries` -> `entry`, fallback `v`).
func singularLoopVar(expr string) string {
	base := trailingIdentName(expr)
	if base == "" {
		return "v"
	}

	lower := strings.ToLower(base)
	// Do not strip 's' from words that are inherently singular or too short.
	if len(base) < 2 || !strings.HasSuffix(lower, "s") ||
		strings.HasSuffix(lower, "ss") ||
		strings.HasSuffix(lower, "us") ||
		strings.HasSuffix(lower, "is") {
		return "v"
	}

	var singular string
	switch {
	case len(base) > 4 && strings.HasSuffix(lower, "ies"):
		singular = base[:len(base)-3] + "y"
	case len(base) > 3 && (strings.HasSuffix(lower, "ses") ||
		strings.HasSuffix(lower, "xes") ||
		strings.HasSuffix(lower, "zes") ||
		strings.HasSuffix(lower, "ches") ||
		strings.HasSuffix(lower, "shes")):
		singular = base[:len(base)-2]
	default:
		singular = base[:len(base)-1]
	}

	singular = lowerFirstAcronymSafe(singular)
	if singular == "" || !isValidGoIdent(singular) || token.Lookup(singular) != token.IDENT {
		return "v"
	}
	return singular
}

func trailingIdentName(expr string) string {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return ""
	}
	// Only inspect plain identifiers or selector chains (e.g. `users`, `req.Items`).
	node, err := parser.ParseExpr(expr)
	if err != nil {
		return ""
	}
	switch e := node.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	default:
		return ""
	}
}

func lowerFirstAcronymSafe(s string) string {
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if !unicode.IsUpper(runes[0]) {
		return s
	}
	// If all uppercase (e.g. "ID" from "IDs"), lowercase everything.
	allUpper := true
	for _, r := range runes {
		if unicode.IsLetter(r) && !unicode.IsUpper(r) {
			allUpper = false
			break
		}
	}
	if allUpper {
		return strings.ToLower(s)
	}
	// Lowercase leading acronym run (e.g. "HTTPClient" -> "httpClient", "User" -> "user").
	i := 0
	for i < len(runes) && unicode.IsUpper(runes[i]) {
		if i > 0 && i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
			break
		}
		runes[i] = unicode.ToLower(runes[i])
		i++
	}
	return string(runes)
}

func isValidGoIdent(s string) bool {
	if s == "" || s == "_" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !unicode.IsLetter(r) && r != '_' {
				return false
			}
		} else {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
				return false
			}
		}
	}
	return true
}

func lineStartOf(src []byte, offset int) int {
	if offset > len(src) {
		offset = len(src)
	}
	for i := offset - 1; i >= 0; i-- {
		if src[i] == '\n' {
			return i + 1
		}
	}
	return 0
}

func walkBackLines(src []byte, lineStart, maxLines, maxBytes int) int {
	pos := lineStart
	lines := 0
	minPos := lineStart - maxBytes
	if minPos < 0 {
		minPos = 0
	}
	for pos > minPos && lines < maxLines {
		pos--
		if src[pos] == '\n' {
			lines++
		}
	}
	if pos > 0 && src[pos-1] != '\n' {
		// Advance to start of next full line so we don't slice mid-token.
		for pos < lineStart && src[pos] != '\n' {
			pos++
		}
		if pos < lineStart && src[pos] == '\n' {
			pos++
		}
	}
	return pos
}

func leadingIndent(src []byte, lineStart int) string {
	i := lineStart
	for i < len(src) && isHorizontalSpace(src[i]) {
		i++
	}
	return string(src[lineStart:i])
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isHorizontalSpace(b byte) bool {
	return b == ' ' || b == '\t'
}

func compactPreview(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}
