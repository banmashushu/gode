package engine

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/dap"
	"gode/internal/gogen"
	"gode/internal/gotools"
)

const (
	postfixDetailPrefix = "postfix ·"
	maxProfileHistory   = 10
	maxBenchHistory     = 10
)

type postfixCacheEntry struct {
	DocVer     uint64
	Candidates []gogen.PostfixCandidate
}

func (e *Engine) setPostfixCache(absPath string, docVer uint64, cands []gogen.PostfixCandidate) {
	clean := filepath.Clean(absPath)
	e.postfixMu.Lock()
	if len(cands) == 0 {
		delete(e.postfixCache, clean)
	} else {
		if e.postfixCache == nil {
			e.postfixCache = make(map[string]postfixCacheEntry)
		}
		e.postfixCache[clean] = postfixCacheEntry{
			DocVer:     docVer,
			Candidates: slices.Clone(cands),
		}
	}
	e.postfixMu.Unlock()
}

func (e *Engine) clearPostfixCache(absPath string) {
	clean := filepath.Clean(absPath)
	e.postfixMu.Lock()
	delete(e.postfixCache, clean)
	e.postfixMu.Unlock()
}

// LookupPostfixCandidate looks up a cached Go postfix completion candidate for
// absPath at docVer matching both label (Suffix) and detail. Detail must begin
// with "postfix ·" so real struct fields (e.g. `err`, `len`) are never
// misidentified as postfix templates.
func (e *Engine) LookupPostfixCandidate(absPath string, docVer uint64, label, detail string) (gogen.PostfixCandidate, bool) {
	if !strings.HasPrefix(detail, postfixDetailPrefix) {
		return gogen.PostfixCandidate{}, false
	}
	clean := filepath.Clean(absPath)
	e.postfixMu.Lock()
	ent, ok := e.postfixCache[clean]
	if !ok || ent.DocVer != docVer {
		e.postfixMu.Unlock()
		return gogen.PostfixCandidate{}, false
	}
	cands := ent.Candidates
	e.postfixMu.Unlock()

	for _, c := range cands {
		if c.Suffix == label && c.Detail == detail {
			return c, true
		}
	}
	return gogen.PostfixCandidate{}, false
}

func mergePostfixCompletions(lspItems []editor.Completion, src []byte, offset int, cands []gogen.PostfixCandidate) []editor.Completion {
	if len(cands) == 0 {
		return lspItems
	}

	typedPrefix := ""
	dot := cands[0].DotOffset
	if dot >= 0 && dot+1 <= offset && offset <= len(src) {
		typedPrefix = string(src[dot+1 : offset])
	}

	seen := make(map[string]bool, len(lspItems)+len(cands))
	lspHasExact := false
	for _, it := range lspItems {
		seen[it.Label+"\x00"+it.Detail] = true
		if typedPrefix != "" && strings.EqualFold(it.Label, typedPrefix) {
			lspHasExact = true
		}
	}

	var exactPostfix, otherPostfix []editor.Completion
	for _, c := range cands {
		key := c.Suffix + "\x00" + c.Detail
		if seen[key] {
			continue
		}
		seen[key] = true
		comp := editor.Completion{
			Label:  c.Suffix,
			Detail: c.Detail,
			Insert: c.Suffix,
			Kind:   editor.CompletionSnippet,
		}
		if typedPrefix != "" && strings.EqualFold(c.Suffix, typedPrefix) {
			exactPostfix = append(exactPostfix, comp)
		} else {
			otherPostfix = append(otherPostfix, comp)
		}
	}

	if len(exactPostfix) == 0 && len(otherPostfix) == 0 {
		return lspItems
	}
	if len(lspItems) == 0 {
		out := make([]editor.Completion, 0, len(exactPostfix)+len(otherPostfix))
		out = append(out, exactPostfix...)
		out = append(out, otherPostfix...)
		return out
	}

	out := make([]editor.Completion, 0, len(lspItems)+len(exactPostfix)+len(otherPostfix))
	if !lspHasExact && len(exactPostfix) > 0 {
		out = append(out, exactPostfix...)
		out = append(out, lspItems...)
		out = append(out, otherPostfix...)
		return out
	}
	out = append(out, lspItems...)
	out = append(out, exactPostfix...)
	out = append(out, otherPostfix...)
	return out
}

// EnsureImportForGoFile ensures importPath (e.g. "fmt") is imported in a Go
// document using a lightweight pure-Go AST edit without needing gopls.
// Returns (true, nil) if the import was inserted, or (false, nil) if already
// imported or the document is not a Go file.
func (e *Engine) EnsureImportForGoFile(ctx context.Context, doc *Document, importPath string) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	if doc == nil || doc.Buffer == nil {
		return false, errors.New("document is nil")
	}
	if doc.ExternalReadOnly {
		return false, ErrReadOnlyExternal
	}
	release, err := e.reserveSourceWrite(doc.AbsPath)
	if err != nil {
		return false, err
	}
	defer release()
	if doc.Meta().BinaryFile {
		return false, fmt.Errorf("cannot edit binary file %s", doc.GetRelPath())
	}
	if doc.LanguageID != "go" {
		return false, nil
	}
	importPath = strings.Trim(strings.TrimSpace(importPath), `"`)
	if importPath == "" {
		return false, errors.New("import path is required")
	}

	src := doc.Buffer.String()
	start, end, repl, added, err := planGoImportInsert(src, importPath)
	if err != nil || !added {
		return false, err
	}

	doc.Buffer.EditRemote(editor.Edit{
		Start: start,
		End:   end,
		Text:  repl,
	})
	e.syncDocToLSP(doc)
	e.notifyChange()
	return true, nil
}

func planGoImportInsert(src, importPath string) (start, end int, repl string, added bool, err error) {
	fset := token.NewFileSet()
	f, parseErr := parser.ParseFile(fset, "", src, parser.ImportsOnly|parser.ParseComments)
	if f == nil || !f.Package.IsValid() || f.Name == nil {
		if parseErr != nil {
			return 0, 0, "", false, fmt.Errorf("parse go imports: %w", parseErr)
		}
		return 0, 0, "", false, errors.New("invalid go file: missing package clause")
	}

	// Idempotent check: skip if importPath is already imported (excluding blank `_` imports).
	for _, imp := range f.Imports {
		if imp.Path == nil {
			continue
		}
		unquoted, uErr := strconv.Unquote(imp.Path.Value)
		if uErr != nil || unquoted != importPath {
			continue
		}
		if imp.Name != nil && imp.Name.Name == "_" {
			continue
		}
		return 0, 0, "", false, nil
	}

	var firstGrouped *ast.GenDecl
	var firstSingle *ast.GenDecl
	var lastCgo *ast.GenDecl
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			continue
		}
		if isCgoImportDecl(gd) {
			lastCgo = gd
			continue
		}
		if gd.Lparen.IsValid() && gd.Rparen.IsValid() {
			if firstGrouped == nil {
				firstGrouped = gd
			}
		} else if len(gd.Specs) > 0 {
			if firstSingle == nil {
				firstSingle = gd
			}
		}
	}

	quoted := strconv.Quote(importPath)
	newIsStd := isStdlibImportPath(importPath)

	// Case 1: Existing grouped `import (...)` block.
	if firstGrouped != nil {
		lparenOff := fset.Position(firstGrouped.Lparen).Offset
		rparenOff := fset.Position(firstGrouped.Rparen).Offset
		if lparenOff < 0 || rparenOff < lparenOff || rparenOff >= len(src) {
			if parseErr != nil {
				return 0, 0, "", false, fmt.Errorf("parse go imports: %w", parseErr)
			}
			return 0, 0, "", false, errors.New("malformed grouped import offsets")
		}
		if len(firstGrouped.Specs) == 0 {
			return lparenOff, rparenOff + 1, "(\n\t" + quoted + "\n)", true, nil
		}
		if fset.Position(firstGrouped.Lparen).Line == fset.Position(firstGrouped.Rparen).Line {
			// Single-line grouped import such as `import ("os")`: expand cleanly.
			block, ok := buildMergedGroupedImport(fset, src, firstGrouped.Specs, importPath, quoted, newIsStd)
			if !ok {
				if parseErr != nil {
					return 0, 0, "", false, fmt.Errorf("parse go imports: %w", parseErr)
				}
				return 0, 0, "", false, errors.New("malformed grouped import spec offsets")
			}
			return lparenOff, rparenOff + 1, block, true, nil
		}

		var stdSpecs, thirdSpecs []*ast.ImportSpec
		for _, s := range firstGrouped.Specs {
			is, ok := s.(*ast.ImportSpec)
			if !ok || is.Path == nil {
				continue
			}
			p, uErr := strconv.Unquote(is.Path.Value)
			if uErr != nil {
				continue
			}
			if isStdlibImportPath(p) {
				stdSpecs = append(stdSpecs, is)
			} else {
				thirdSpecs = append(thirdSpecs, is)
			}
		}

		if newIsStd {
			if len(stdSpecs) > 0 {
				for _, s := range stdSpecs {
					p, _ := strconv.Unquote(s.Path.Value)
					if p > importPath {
						pos := importSpecLineStart(fset, src, s)
						return pos, pos, "\t" + quoted + "\n", true, nil
					}
				}
				pos := importSpecLineEnd(fset, src, stdSpecs[len(stdSpecs)-1])
				return pos, pos, "\n\t" + quoted, true, nil
			}
			if len(thirdSpecs) > 0 {
				pos := importSpecLineStart(fset, src, thirdSpecs[0])
				return pos, pos, "\t" + quoted + "\n\n", true, nil
			}
		} else {
			if len(thirdSpecs) > 0 {
				for _, s := range thirdSpecs {
					p, _ := strconv.Unquote(s.Path.Value)
					if p > importPath {
						pos := importSpecLineStart(fset, src, s)
						return pos, pos, "\t" + quoted + "\n", true, nil
					}
				}
				pos := importSpecLineEnd(fset, src, thirdSpecs[len(thirdSpecs)-1])
				return pos, pos, "\n\t" + quoted, true, nil
			}
			if len(stdSpecs) > 0 {
				pos := importSpecLineEnd(fset, src, stdSpecs[len(stdSpecs)-1])
				return pos, pos, "\n\n\t" + quoted, true, nil
			}
		}

		// Fallback: insert right before closing ')'.
		return rparenOff, rparenOff, "\t" + quoted + "\n", true, nil
	}

	// Case 2: Existing single ungrouped `import "pkg"` -> convert to grouped `import (...)`.
	if firstSingle != nil {
		spec, ok := firstSingle.Specs[0].(*ast.ImportSpec)
		if ok && spec.Path != nil {
			existingPath, uErr := strconv.Unquote(spec.Path.Value)
			if uErr != nil {
				if parseErr != nil {
					return 0, 0, "", false, fmt.Errorf("parse go imports: %w", parseErr)
				}
				return 0, 0, "", false, fmt.Errorf("malformed import path: %w", uErr)
			}
			if !firstSingle.Pos().IsValid() || !firstSingle.End().IsValid() || !spec.Pos().IsValid() {
				if parseErr != nil {
					return 0, 0, "", false, fmt.Errorf("parse go imports: %w", parseErr)
				}
				return 0, 0, "", false, errors.New("malformed import declaration positions")
			}
			existingIsStd := isStdlibImportPath(existingPath)
			declStart := fset.Position(firstSingle.Pos()).Offset
			declEnd := fset.Position(firstSingle.End()).Offset
			if spec.Comment != nil && spec.Comment.End().IsValid() {
				if cEnd := fset.Position(spec.Comment.End()).Offset; cEnd > declEnd && cEnd <= len(src) {
					declEnd = cEnd
				}
			}
			specStart := fset.Position(spec.Pos()).Offset
			if declStart < 0 || declStart > specStart {
				if parseErr != nil {
					return 0, 0, "", false, fmt.Errorf("parse go imports: %w", parseErr)
				}
				return 0, 0, "", false, errors.New("malformed import declaration offsets")
			}
			rawSpec, ok := safeSlice(src, specStart, declEnd)
			if !ok {
				if parseErr != nil {
					return 0, 0, "", false, fmt.Errorf("parse go imports: %w", parseErr)
				}
				return 0, 0, "", false, errors.New("malformed import spec offsets")
			}
			existingRaw := strings.TrimSpace(rawSpec)
			if existingRaw == "" {
				if parseErr != nil {
					return 0, 0, "", false, fmt.Errorf("parse go imports: %w", parseErr)
				}
				return 0, 0, "", false, errors.New("empty import spec")
			}

			var b strings.Builder
			b.WriteString("import (\n")
			switch {
			case existingIsStd == newIsStd && importPath < existingPath:
				b.WriteString("\t" + quoted + "\n")
				b.WriteString("\t" + existingRaw + "\n")
			case existingIsStd == newIsStd:
				b.WriteString("\t" + existingRaw + "\n")
				b.WriteString("\t" + quoted + "\n")
			case newIsStd:
				b.WriteString("\t" + quoted + "\n\n")
				b.WriteString("\t" + existingRaw + "\n")
			default:
				b.WriteString("\t" + existingRaw + "\n\n")
				b.WriteString("\t" + quoted + "\n")
			}
			b.WriteString(")")
			return declStart, declEnd, b.String(), true, nil
		}
	}

	// Case 3: No non-cgo import block exists yet -> insert after package (or cgo import).
	if !f.Name.End().IsValid() {
		if parseErr != nil {
			return 0, 0, "", false, fmt.Errorf("parse go imports: %w", parseErr)
		}
		return 0, 0, "", false, errors.New("invalid go file: package name position invalid")
	}
	anchor := fset.Position(f.Name.End()).Offset
	if lastCgo != nil && lastCgo.End().IsValid() {
		if cgoEnd := fset.Position(lastCgo.End()).Offset; cgoEnd >= 0 && cgoEnd <= len(src) {
			anchor = cgoEnd
		}
	}
	if anchor < 0 || anchor > len(src) {
		if parseErr != nil {
			return 0, 0, "", false, fmt.Errorf("parse go imports: %w", parseErr)
		}
		return 0, 0, "", false, errors.New("malformed package clause offsets")
	}
	lineEnd := anchor
	for lineEnd < len(src) && src[lineEnd] != '\n' {
		lineEnd++
	}
	rest := src[lineEnd:]
	var insert string
	switch {
	case rest == "":
		insert = "\n\nimport " + quoted + "\n"
	case rest == "\n" || strings.HasPrefix(rest, "\n\n"):
		insert = "\n\nimport " + quoted
	default:
		insert = "\n\nimport " + quoted + "\n"
	}
	return lineEnd, lineEnd, insert, true, nil
}

func safeSlice(src string, start, end int) (string, bool) {
	if start < 0 || end < start || end > len(src) {
		return "", false
	}
	return src[start:end], true
}

func isCgoImportDecl(gd *ast.GenDecl) bool {
	if gd == nil || len(gd.Specs) != 1 {
		return false
	}
	is, ok := gd.Specs[0].(*ast.ImportSpec)
	if !ok || is.Path == nil {
		return false
	}
	p, err := strconv.Unquote(is.Path.Value)
	return err == nil && p == "C"
}

func isStdlibImportPath(importPath string) bool {
	return !strings.Contains(importPath, ".")
}

func importSpecLineStart(fset *token.FileSet, src string, spec *ast.ImportSpec) int {
	off := fset.Position(spec.Pos()).Offset
	if spec.Doc != nil && spec.Doc.Pos().IsValid() {
		off = fset.Position(spec.Doc.Pos()).Offset
	}
	if off < 0 {
		off = 0
	}
	if off > len(src) {
		off = len(src)
	}
	for off > 0 && src[off-1] != '\n' {
		off--
	}
	return off
}

func importSpecLineEnd(fset *token.FileSet, src string, spec *ast.ImportSpec) int {
	off := fset.Position(spec.End()).Offset
	if spec.Comment != nil && spec.Comment.End().IsValid() {
		if cEnd := fset.Position(spec.Comment.End()).Offset; cEnd > off {
			off = cEnd
		}
	}
	if off < 0 {
		off = 0
	}
	if off > len(src) {
		off = len(src)
	}
	for off < len(src) && src[off] != '\n' {
		off++
	}
	return off
}

func buildMergedGroupedImport(fset *token.FileSet, src string, specs []ast.Spec, newPath, newQuoted string, newIsStd bool) (string, bool) {
	type item struct {
		path string
		raw  string
	}
	var stds, thirds []item
	for _, s := range specs {
		is, ok := s.(*ast.ImportSpec)
		if !ok || is.Path == nil {
			continue
		}
		p, err := strconv.Unquote(is.Path.Value)
		if err != nil {
			continue
		}
		if !is.Pos().IsValid() || !is.End().IsValid() {
			return "", false
		}
		seg, ok := safeSlice(src, fset.Position(is.Pos()).Offset, fset.Position(is.End()).Offset)
		if !ok {
			return "", false
		}
		raw := strings.TrimSpace(seg)
		if raw == "" {
			return "", false
		}
		if isStdlibImportPath(p) {
			stds = append(stds, item{path: p, raw: raw})
		} else {
			thirds = append(thirds, item{path: p, raw: raw})
		}
	}
	insertSorted := func(list []item, it item) []item {
		idx := len(list)
		for i, cur := range list {
			if cur.path > it.path {
				idx = i
				break
			}
		}
		out := make([]item, 0, len(list)+1)
		out = append(out, list[:idx]...)
		out = append(out, it)
		out = append(out, list[idx:]...)
		return out
	}
	if newIsStd {
		stds = insertSorted(stds, item{path: newPath, raw: newQuoted})
	} else {
		thirds = insertSorted(thirds, item{path: newPath, raw: newQuoted})
	}

	var b strings.Builder
	b.WriteString("(\n")
	for _, it := range stds {
		b.WriteString("\t" + it.raw + "\n")
	}
	if len(stds) > 0 && len(thirds) > 0 {
		b.WriteByte('\n')
	}
	for _, it := range thirds {
		b.WriteString("\t" + it.raw + "\n")
	}
	b.WriteString(")")
	return b.String(), true
}

// DiscoverDebugProcesses enumerates local running processes that Delve can
// attach to, prioritizing Go processes belonging to this workspace.
func (e *Engine) DiscoverDebugProcesses(ctx context.Context) ([]dap.ProcessInfo, error) {
	return dap.DiscoverProcesses(ctx, e.rootDir)
}

// DebugDumpGoroutines fetches all goroutines and stack traces from the active
// debug session and formats a Go-panic-style text dump.
func (e *Engine) DebugDumpGoroutines(ctx context.Context) (string, error) {
	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil || !isDAPClientActive(dc) {
		return "", errors.New("no active debug session")
	}
	return dc.DumpGoroutines(ctx)
}

func (e *Engine) appendProfileHistoryLocked(rep *gotools.ProfileReport) {
	e.appendProfileHistoryWithPinLocked(rep, nil)
}

func (e *Engine) appendProfileHistoryWithPinLocked(rep *gotools.ProfileReport, pin *engineDirIdentityPin) {
	if rep == nil {
		return
	}
	for len(e.profileHistoryPins) < len(e.profileHistory) {
		e.profileHistoryPins = append(e.profileHistoryPins, nil)
	}
	e.profileHistory = append(e.profileHistory, rep)
	e.profileHistoryPins = append(e.profileHistoryPins, pin)
	if len(e.profileHistory) > maxProfileHistory {
		drop := len(e.profileHistory) - maxProfileHistory
		copy(e.profileHistory, e.profileHistory[drop:])
		copy(e.profileHistoryPins, e.profileHistoryPins[drop:])
		for i := maxProfileHistory; i < len(e.profileHistory); i++ {
			e.profileHistory[i] = nil
			e.profileHistoryPins[i] = nil
		}
		e.profileHistory = e.profileHistory[:maxProfileHistory]
		e.profileHistoryPins = e.profileHistoryPins[:maxProfileHistory]
	}
}

// ProfileHistory returns recent successful profile reports in chronological
// order (oldest to newest, up to 10 entries), pruning any entries whose local
// backing snapshot file has been removed from disk or whose pinned physical
// directory / Git execution identity (including detached OID) has drifted.
func (e *Engine) ProfileHistory() []*gotools.ProfileReport {
	e.toolsMu.RLock()
	if len(e.profileHistory) == 0 {
		e.toolsMu.RUnlock()
		return nil
	}
	snap := slices.Clone(e.profileHistory)
	pins := slices.Clone(e.profileHistoryPins)
	rootPin := e.rootDirPin
	e.toolsMu.RUnlock()

	valid := make([]*gotools.ProfileReport, 0, len(snap))
	validSet := make(map[*gotools.ProfileReport]bool, len(snap))
	stale := false
	for i, rep := range snap {
		var pin *engineDirIdentityPin
		if i < len(pins) {
			pin = pins[i]
		}
		checkPin := pin
		if checkPin == nil {
			checkPin = rootPin
		}
		pinOK := checkPin == nil || checkPin.verify() == nil
		if profileReportFileValid(rep) && pinOK {
			valid = append(valid, rep)
			validSet[rep] = true
		} else {
			stale = true
		}
	}
	if stale {
		e.toolsMu.Lock()
		for len(e.profileHistoryPins) < len(e.profileHistory) {
			e.profileHistoryPins = append(e.profileHistoryPins, nil)
		}
		kept := e.profileHistory[:0]
		keptPins := e.profileHistoryPins[:0]
		for i, rep := range e.profileHistory {
			var pin *engineDirIdentityPin
			if i < len(e.profileHistoryPins) {
				pin = e.profileHistoryPins[i]
			}
			keep := validSet[rep]
			if !keep {
				// Preserve brand-new entries appended concurrently while unlocked.
				known := false
				for _, old := range snap {
					if old == rep {
						known = true
						break
					}
				}
				if !known && profileReportFileValid(rep) && (pin == nil || pin.verify() == nil) {
					keep = true
				}
			}
			if keep {
				kept = append(kept, rep)
				keptPins = append(keptPins, pin)
			}
		}
		for i := len(kept); i < len(e.profileHistory); i++ {
			e.profileHistory[i] = nil
		}
		for i := len(keptPins); i < len(e.profileHistoryPins); i++ {
			e.profileHistoryPins[i] = nil
		}
		e.profileHistory = kept
		e.profileHistoryPins = keptPins
		e.toolsMu.Unlock()
	}
	if len(valid) == 0 {
		return nil
	}
	return valid
}

func (e *Engine) prepareToolExecutionPin(ctx context.Context, targetDir string) (execDir string, dirPin engineDirIdentityPin, err error) {
	normDir, resolvedDir, hasResolved := e.normalizeTargetDir(targetDir)
	execDir = normDir
	if hasResolved && resolvedDir != "" {
		execDir = resolvedDir
	}
	if ctxPin, hasPin := testDirPinFromContext(ctx); hasPin {
		if verifyErr := ctxPin.verifyTarget(targetDir, execDir); verifyErr != nil {
			return "", engineDirIdentityPin{}, fmt.Errorf("verify execution root %q: %w", targetDir, verifyErr)
		}
		dirPin = ctxPin
		if isEmptyEnginePath(dirPin.rawDir) && !isEmptyEnginePath(targetDir) {
			if reqInfo, statErr := os.Stat(targetDir); statErr == nil && reqInfo.IsDir() && os.SameFile(dirPin.startCanonInfo, reqInfo) {
				dirPin.rawDir = targetDir
				dirPin.startRawInfo = reqInfo
			}
		}
		if !dirPin.checkGitIdentity && hasEngineGitRepoMetadata(dirPin.startCanonPath) {
			if gitPin, gitErr := dirPin.withGitIdentity("", "", false, "", false); gitErr == nil {
				dirPin = gitPin
			}
		}
	} else {
		var pinErr error
		dirPin, pinErr = captureEngineExecutionPin(targetDir, execDir)
		if pinErr != nil {
			return "", engineDirIdentityPin{}, fmt.Errorf("verify execution root %q: %w", targetDir, pinErr)
		}
	}
	if preErr := dirPin.verify(); preErr != nil {
		return "", engineDirIdentityPin{}, preErr
	}
	return execDir, dirPin, nil
}

// RunProfileDiff runs `go tool pprof -diff_base=<baseProfPath> -raw <currProfPath>`
// under physical directory & Git identity protection and returns a signed
// differential FlameGraph (+slower / -faster).
func (e *Engine) RunProfileDiff(ctx context.Context, baseProfPath, currProfPath string) (*gotools.FlameGraph, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	execDir, dirPin, err := e.prepareToolExecutionPin(ctx, e.rootDir)
	if err != nil {
		return nil, err
	}
	runCtx := gotools.WithTestDirIdentityGuard(ctx, dirPin.verify)
	runCtx = dirPin.attachWatchTargets(runCtx)
	fg, err := gotools.BuildProfileDiff(runCtx, execDir, baseProfPath, currProfPath)
	postDirErr := dirPin.verify()
	if err != nil {
		if postDirErr != nil && !errors.Is(err, gotools.ErrDirIdentityDrifted) {
			return nil, fmt.Errorf("%w: %v", postDirErr, err)
		}
		return nil, err
	}
	if postDirErr != nil {
		return nil, postDirErr
	}
	return fg, nil
}

func (e *Engine) appendBenchHistoryLocked(snap *gotools.BenchSnapshot) {
	e.appendBenchHistoryWithPinLocked(snap, nil)
}

func (e *Engine) appendBenchHistoryWithPinLocked(snap *gotools.BenchSnapshot, pin *engineDirIdentityPin) {
	if snap == nil {
		return
	}
	for len(e.benchHistoryPins) < len(e.benchHistory) {
		e.benchHistoryPins = append(e.benchHistoryPins, nil)
	}
	e.benchHistory = append(e.benchHistory, snap)
	e.benchHistoryPins = append(e.benchHistoryPins, pin)
	if len(e.benchHistory) > maxBenchHistory {
		drop := len(e.benchHistory) - maxBenchHistory
		copy(e.benchHistory, e.benchHistory[drop:])
		copy(e.benchHistoryPins, e.benchHistoryPins[drop:])
		for i := maxBenchHistory; i < len(e.benchHistory); i++ {
			e.benchHistory[i] = nil
			e.benchHistoryPins[i] = nil
		}
		e.benchHistory = e.benchHistory[:maxBenchHistory]
		e.benchHistoryPins = e.benchHistoryPins[:maxBenchHistory]
	}
}

// RunBenchmarkSnapshot executes `go test -bench -benchmem -count=N` in the
// resolved workspace root inside an isolated OS process group guarded by
// physical directory & Git identity pins and kernel event watching. Results
// are recorded in benchmark history ONLY if identity verification succeeds
// before, during, and immediately prior to caching.
func (e *Engine) RunBenchmarkSnapshot(ctx context.Context, req gotools.BenchRunRequest) (*gotools.BenchSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target, localPkg, err := e.ResolveRootAndPackage("", req.Package)
	if err != nil {
		return nil, err
	}
	req.Package = localPkg

	execDir, dirPin, err := e.prepareToolExecutionPin(ctx, target.Dir)
	if err != nil {
		return nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if !req.ModReadonly && e.usesModReadonlyInDir(execDir) {
		req.ModReadonly = true
	}

	runCtx := gotools.WithTestDirIdentityGuard(ctx, dirPin.verify)
	runCtx = dirPin.attachWatchTargets(runCtx)
	snap, err := gotools.RunBenchmarkSnapshot(runCtx, execDir, req)
	postDirErr := dirPin.verify()
	if err != nil {
		if postDirErr != nil && !errors.Is(err, gotools.ErrDirIdentityDrifted) {
			return nil, fmt.Errorf("%w: %v", postDirErr, err)
		}
		return nil, err
	}
	if postDirErr != nil {
		return nil, postDirErr
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	pinCopy := dirPin
	e.toolsMu.Lock()
	if cacheDriftErr := pinCopy.verify(); cacheDriftErr != nil {
		e.toolsMu.Unlock()
		return nil, cacheDriftErr
	}
	e.appendBenchHistoryWithPinLocked(snap, &pinCopy)
	e.toolsMu.Unlock()
	e.notifyChange()
	return snap, nil
}

// BenchHistory returns recent benchmark snapshots in chronological order
// (oldest to newest, up to 10 entries), pruning any entries whose pinned
// physical directory or Git execution identity (including detached OID) has
// drifted.
func (e *Engine) BenchHistory() []*gotools.BenchSnapshot {
	e.toolsMu.RLock()
	if len(e.benchHistory) == 0 {
		e.toolsMu.RUnlock()
		return nil
	}
	snap := slices.Clone(e.benchHistory)
	pins := slices.Clone(e.benchHistoryPins)
	rootPin := e.rootDirPin
	e.toolsMu.RUnlock()

	valid := make([]*gotools.BenchSnapshot, 0, len(snap))
	validSet := make(map[*gotools.BenchSnapshot]bool, len(snap))
	stale := false
	for i, item := range snap {
		var pin *engineDirIdentityPin
		if i < len(pins) {
			pin = pins[i]
		}
		checkPin := pin
		if checkPin == nil {
			checkPin = rootPin
		}
		if checkPin == nil || checkPin.verify() == nil {
			valid = append(valid, item)
			validSet[item] = true
		} else {
			stale = true
		}
	}
	if stale {
		e.toolsMu.Lock()
		for len(e.benchHistoryPins) < len(e.benchHistory) {
			e.benchHistoryPins = append(e.benchHistoryPins, nil)
		}
		kept := e.benchHistory[:0]
		keptPins := e.benchHistoryPins[:0]
		for i, item := range e.benchHistory {
			var pin *engineDirIdentityPin
			if i < len(e.benchHistoryPins) {
				pin = e.benchHistoryPins[i]
			}
			keep := validSet[item]
			if !keep {
				known := false
				for _, old := range snap {
					if old == item {
						known = true
						break
					}
				}
				if !known && (pin == nil || pin.verify() == nil) {
					keep = true
				}
			}
			if keep {
				kept = append(kept, item)
				keptPins = append(keptPins, pin)
			}
		}
		for i := len(kept); i < len(e.benchHistory); i++ {
			e.benchHistory[i] = nil
		}
		for i := len(keptPins); i < len(e.benchHistoryPins); i++ {
			e.benchHistoryPins[i] = nil
		}
		e.benchHistory = kept
		e.benchHistoryPins = keptPins
		e.toolsMu.Unlock()
	}
	if len(valid) == 0 {
		return nil
	}
	return valid
}

// CompareBenchmarks compares a baseline and current benchmark snapshot using
// median percentage deltas and Welch's t-test significance testing.
func (e *Engine) CompareBenchmarks(base, curr *gotools.BenchSnapshot) []gotools.BenchComparisonRow {
	return gotools.CompareBenchmarks(base, curr)
}

// ImplementInterfaceStubs reads the interface declaration at ifaceLoc.Path
// (preferring any open live buffer before falling back to disk), expands
// same-file, cross-file, and resolvable qualified embedded interfaces,
// qualifies cross-package type references, filters out methods already declared
// on structName across doc's package, and returns formatted Go method stubs for
// the remaining missing methods.
func (e *Engine) ImplementInterfaceStubs(ctx context.Context, doc *Document, structName string, pointerRecv bool, ifaceLoc LocationInfo, ifaceName string) (string, error) {
	stubs, _, err := e.ImplementInterfaceStubsWithImports(ctx, doc, structName, pointerRecv, ifaceLoc, ifaceName)
	return stubs, err
}

// ImplementInterfaceStubsWithImports is like ImplementInterfaceStubs and also
// returns the sorted, deduplicated Go import paths required by qualified types
// in the generated stubs that are not yet imported by doc.
func (e *Engine) ImplementInterfaceStubsWithImports(ctx context.Context, doc *Document, structName string, pointerRecv bool, ifaceLoc LocationInfo, ifaceName string) (string, []string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
	}
	cleanStruct := strings.TrimPrefix(strings.TrimSpace(structName), "*")
	if cleanStruct == "" {
		return "", nil, errors.New("struct name is required")
	}
	rawIfaceName := strings.TrimSpace(ifaceName)
	bareIface := rawIfaceName
	explicitQualifier := ""
	if idx := strings.LastIndexByte(bareIface, '.'); idx >= 0 {
		explicitQualifier = strings.TrimSpace(bareIface[:idx])
		bareIface = strings.TrimSpace(bareIface[idx+1:])
	}
	if bareIface == "" {
		return "", nil, errors.New("interface name is required")
	}
	rawPath := strings.TrimSpace(ifaceLoc.Path)
	if rawPath == "" {
		return "", nil, errors.New("interface location path is required")
	}
	cleanIfacePath := filepath.Clean(rawPath)
	if !filepath.IsAbs(cleanIfacePath) {
		if resolved, _, err := e.ResolvePath(rawPath); err == nil {
			cleanIfacePath = resolved
		}
	}

	ifaceFiles, ifacePkgName, err := e.readPackageGoFilesForCodegen(cleanIfacePath)
	if err != nil {
		return "", nil, fmt.Errorf("read interface source %s: %w", cleanIfacePath, err)
	}

	var targetDir, targetPkgName, targetImportPath string
	var targetImports map[string]string
	if doc != nil {
		if doc.AbsPath != "" {
			targetDir = filepath.Clean(filepath.Dir(doc.AbsPath))
			targetImportPath = resolveGoImportPathForDir(targetDir)
		}
		if doc.Buffer != nil {
			docSrc := []byte(doc.Buffer.String())
			targetPkgName = parseGoPackageName(docSrc)
			targetImports = parseGoFileImportsByPath(docSrc)
		}
	}

	ifaceDir := filepath.Clean(filepath.Dir(cleanIfacePath))
	ifaceImportPath := resolveGoImportPathForDir(ifaceDir)

	samePkg := false
	if targetDir != "" {
		sameDir := sameCleanDir(targetDir, ifaceDir)
		samePkg = sameDir && (targetPkgName == "" || ifacePkgName == "" || targetPkgName == ifacePkgName)
	} else if doc == nil {
		// Without target document context, preserve unqualified behavior unless
		// caller provided an explicit cross-package qualifier different from nothing.
		samePkg = true
	}

	qualifyPkg := ""
	if !samePkg {
		if ifaceImportPath != "" {
			if alias, ok := targetImports[ifaceImportPath]; ok && alias != "" && alias != "_" {
				if alias != "." {
					qualifyPkg = alias
				}
			}
		}
		if qualifyPkg == "" && (ifaceImportPath == "" || targetImports[ifaceImportPath] != ".") {
			if ifacePkgName != "" {
				qualifyPkg = ifacePkgName
			} else if explicitQualifier != "" {
				qualifyPkg = explicitQualifier
			}
		}
	}

	const maxEmbedDepth = 8
	visitedEmbeds := make(map[string]bool)
	var buildExtractOpts func(curDir, curQualifyPkg string, depth int) gogen.InterfaceExtractOptions
	buildExtractOpts = func(curDir, curQualifyPkg string, depth int) gogen.InterfaceExtractOptions {
		opts := gogen.InterfaceExtractOptions{
			QualifyPkg:           curQualifyPkg,
			TargetSelfImportPath: targetImportPath,
			TargetImports:        targetImports,
		}
		if depth >= maxEmbedDepth {
			return opts
		}
		opts.ResolveQualifiedEmbedded = func(impPath, pkgName, embIfaceName string) gogen.InterfaceExtractResult {
			embDir := e.resolveGoPackageDir(impPath, curDir)
			if embDir == "" {
				return gogen.InterfaceExtractResult{}
			}
			visitKey := filepath.Clean(embDir) + "\x00" + embIfaceName
			if visitedEmbeds[visitKey] {
				return gogen.InterfaceExtractResult{}
			}
			visitedEmbeds[visitKey] = true

			embFiles, embPkgName := e.readDirPackageGoFilesForCodegen(embDir)
			if len(embFiles) == 0 {
				return gogen.InterfaceExtractResult{}
			}

			embSameAsTarget := targetDir != "" && sameCleanDir(targetDir, embDir) &&
				(targetPkgName == "" || embPkgName == "" || targetPkgName == embPkgName)
			embQualify := ""
			if !embSameAsTarget {
				if alias, ok := targetImports[impPath]; ok && alias != "" && alias != "_" {
					if alias != "." {
						embQualify = alias
					}
				} else if embPkgName != "" {
					embQualify = embPkgName
				} else if pkgName != "" {
					embQualify = pkgName
				}
			}

			subRes := gogen.ExtractInterfaceMethodsFromFiles(
				embFiles,
				embIfaceName,
				buildExtractOpts(embDir, embQualify, depth+1),
			)
			// Fold references to the embedded interface's own package into MethodImports.
			if !embSameAsTarget && impPath != "" {
				if subRes.MethodImports == nil {
					subRes.MethodImports = make(map[string][]string)
				}
				for mName, used := range subRes.MethodUsedSelf {
					if used {
						subRes.MethodImports[mName] = append(subRes.MethodImports[mName], impPath)
					}
				}
			}
			return subRes
		}
		return opts
	}

	extracted := gogen.ExtractInterfaceMethodsFromFiles(ifaceFiles, bareIface, buildExtractOpts(ifaceDir, qualifyPkg, 0))
	if len(extracted.Methods) == 0 {
		return "", nil, fmt.Errorf("interface %q not found or has no methods in %s", bareIface, filepath.Base(cleanIfacePath))
	}

	existing := e.existingMethodsForStructInPackage(doc, cleanStruct)

	missing := make([]gogen.InterfaceMethodSig, 0, len(extracted.Methods))
	neededSet := make(map[string]bool)
	for _, m := range extracted.Methods {
		if existing[m.Name] {
			continue
		}
		missing = append(missing, m)
		if !samePkg && extracted.MethodUsedSelf[m.Name] && ifaceImportPath != "" {
			neededSet[ifaceImportPath] = true
		}
		for _, imp := range extracted.MethodImports[m.Name] {
			if imp != "" {
				neededSet[imp] = true
			}
		}
	}
	if len(missing) == 0 {
		return "", nil, nil
	}

	var neededImports []string
	for imp := range neededSet {
		if targetImportPath != "" && imp == targetImportPath {
			continue
		}
		if _, already := targetImports[imp]; already {
			continue
		}
		neededImports = append(neededImports, imp)
	}
	slices.Sort(neededImports)

	return gogen.GenerateMethodStubs("", cleanStruct, pointerRecv, missing), neededImports, nil
}

func (e *Engine) readSourceBytesForCodegen(cleanAbs string) ([]byte, error) {
	e.mu.RLock()
	openDoc, ok := e.docs[cleanAbs]
	e.mu.RUnlock()
	if ok && openDoc != nil && openDoc.Buffer != nil {
		return []byte(openDoc.Buffer.String()), nil
	}
	return os.ReadFile(cleanAbs)
}

func (e *Engine) readPackageGoFilesForCodegen(anchorAbs string) ([]gogen.InterfaceFileSource, string, error) {
	anchorClean := filepath.Clean(anchorAbs)
	anchorSrc, err := e.readSourceBytesForCodegen(anchorClean)
	if err != nil {
		return nil, "", err
	}
	anchorPkg := parseGoPackageName(anchorSrc)
	anchorIsTest := strings.HasSuffix(anchorClean, "_test.go")

	out := []gogen.InterfaceFileSource{{Path: anchorClean, Src: anchorSrc}}
	seen := map[string]bool{anchorClean: true}

	dir := filepath.Dir(anchorClean)
	siblings := e.collectDirGoPaths(dir, anchorIsTest)
	for _, sibPath := range siblings {
		if seen[sibPath] {
			continue
		}
		seen[sibPath] = true
		src, rErr := e.readSourceBytesForCodegen(sibPath)
		if rErr != nil || len(src) == 0 || hasBuildIgnoreTag(src) {
			continue
		}
		if anchorPkg != "" {
			if pkg := parseGoPackageName(src); pkg != anchorPkg {
				continue
			}
		}
		out = append(out, gogen.InterfaceFileSource{Path: sibPath, Src: src})
	}
	return out, anchorPkg, nil
}

func (e *Engine) readDirPackageGoFilesForCodegen(dir string) ([]gogen.InterfaceFileSource, string) {
	paths := e.collectDirGoPaths(dir, false)
	if len(paths) == 0 {
		return nil, ""
	}
	var out []gogen.InterfaceFileSource
	pkgName := ""
	for _, p := range paths {
		src, err := e.readSourceBytesForCodegen(p)
		if err != nil || len(src) == 0 || hasBuildIgnoreTag(src) {
			continue
		}
		pkg := parseGoPackageName(src)
		if pkg == "" || strings.HasSuffix(pkg, "_test") {
			continue
		}
		if pkgName == "" {
			pkgName = pkg
		} else if pkg != pkgName {
			continue
		}
		out = append(out, gogen.InterfaceFileSource{Path: p, Src: src})
	}
	return out, pkgName
}

func (e *Engine) collectDirGoPaths(dir string, includeTests bool) []string {
	cleanDir := filepath.Clean(dir)
	seen := make(map[string]bool)
	var paths []string

	if entries, err := os.ReadDir(cleanDir); err == nil {
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if !strings.HasSuffix(name, ".go") {
				continue
			}
			if !includeTests && strings.HasSuffix(name, "_test.go") {
				continue
			}
			p := filepath.Clean(filepath.Join(cleanDir, name))
			if !seen[p] {
				seen[p] = true
				paths = append(paths, p)
			}
		}
	}

	// Include any unsaved/open buffers in the same directory.
	e.mu.RLock()
	for abs, d := range e.docs {
		if d == nil || d.Buffer == nil || !strings.HasSuffix(abs, ".go") {
			continue
		}
		if !includeTests && strings.HasSuffix(abs, "_test.go") {
			continue
		}
		cleanAbs := filepath.Clean(abs)
		if sameCleanDir(filepath.Dir(cleanAbs), cleanDir) && !seen[cleanAbs] {
			seen[cleanAbs] = true
			paths = append(paths, cleanAbs)
		}
	}
	e.mu.RUnlock()

	slices.Sort(paths)
	return paths
}

func (e *Engine) existingMethodsForStructInPackage(doc *Document, structName string) map[string]bool {
	if doc == nil {
		return nil
	}
	existing := make(map[string]bool)
	if doc.AbsPath != "" {
		if files, _, err := e.readPackageGoFilesForCodegen(doc.AbsPath); err == nil && len(files) > 0 {
			for _, f := range files {
				for m := range existingMethodsForStruct(f.Src, structName) {
					existing[m] = true
				}
			}
			return existing
		}
	}
	if doc.Buffer != nil {
		return existingMethodsForStruct([]byte(doc.Buffer.String()), structName)
	}
	return existing
}

func (e *Engine) resolveGoPackageDir(importPath, fromDir string) string {
	importPath = strings.Trim(strings.TrimSpace(importPath), "/")
	if importPath == "" {
		return ""
	}

	checkModRoot := func(startDir string) string {
		if startDir == "" {
			return ""
		}
		modRoot, modPath := findNearestGoMod(startDir)
		if modRoot == "" || modPath == "" {
			return ""
		}
		if importPath == modPath {
			return modRoot
		}
		if strings.HasPrefix(importPath, modPath+"/") {
			rel := strings.TrimPrefix(importPath, modPath+"/")
			cand := filepath.Join(modRoot, filepath.FromSlash(rel))
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				return cand
			}
		}
		vendorCand := filepath.Join(modRoot, "vendor", filepath.FromSlash(importPath))
		if st, err := os.Stat(vendorCand); err == nil && st.IsDir() {
			return vendorCand
		}
		return ""
	}

	if dir := checkModRoot(fromDir); dir != "" {
		return dir
	}
	for _, r := range e.WorkspaceRoots() {
		if dir := checkModRoot(r.Dir); dir != "" {
			return dir
		}
	}

	if goroot := runtime.GOROOT(); goroot != "" {
		cand := filepath.Join(goroot, "src", filepath.FromSlash(importPath))
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			return cand
		}
	}
	return ""
}

func resolveGoImportPathForDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	cleanDir, err := filepath.Abs(dir)
	if err != nil {
		cleanDir = filepath.Clean(dir)
	}
	if modRoot, modPath := findNearestGoMod(cleanDir); modRoot != "" && modPath != "" {
		if rel, rErr := filepath.Rel(modRoot, cleanDir); rErr == nil {
			relSlash := filepath.ToSlash(rel)
			// Check vendor/<importPath> directly under module root.
			if strings.HasPrefix(relSlash, "vendor/") {
				return strings.TrimPrefix(relSlash, "vendor/")
			}
			if modPath == "std" {
				if relSlash == "." {
					return ""
				}
				return relSlash
			}
			if relSlash == "." {
				return modPath
			}
			return modPath + "/" + relSlash
		}
	}
	if goroot := runtime.GOROOT(); goroot != "" {
		stdSrc := filepath.Join(goroot, "src")
		if rel, ok := pathWithinDir(stdSrc, cleanDir); ok && rel != "" && rel != "." {
			return filepath.ToSlash(rel)
		}
	}
	return ""
}

func findNearestGoMod(dir string) (modRoot, modPath string) {
	cur := filepath.Clean(dir)
	for {
		modFile := filepath.Join(cur, "go.mod")
		if data, err := os.ReadFile(modFile); err == nil {
			if mp := parseGoModModulePath(data); mp != "" {
				return cur, mp
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", ""
		}
		cur = parent
	}
}

func parseGoModModulePath(data []byte) string {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if !strings.HasPrefix(line, "module ") && !strings.HasPrefix(line, "module\t") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "module" {
			continue
		}
		mp := fields[1]
		if unq, err := strconv.Unquote(mp); err == nil {
			mp = unq
		}
		return strings.TrimSpace(mp)
	}
	return ""
}

func parseGoPackageName(src []byte) string {
	if len(src) == 0 {
		return ""
	}
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.PackageClauseOnly)
	if f == nil || f.Name == nil {
		return ""
	}
	return f.Name.Name
}

func parseGoFileImportsByPath(src []byte) map[string]string {
	if len(src) == 0 {
		return nil
	}
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.ImportsOnly)
	if f == nil || len(f.Imports) == 0 {
		return nil
	}
	out := make(map[string]string, len(f.Imports))
	for _, imp := range f.Imports {
		if imp.Path == nil {
			continue
		}
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || impPath == "" {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name == "_" {
				continue
			}
			out[impPath] = imp.Name.Name
		} else {
			out[impPath] = gogen.DefaultImportPkgName(impPath)
		}
	}
	return out
}

func sameCleanDir(dirA, dirB string) bool {
	a := filepath.Clean(dirA)
	b := filepath.Clean(dirB)
	if a == b {
		return true
	}
	realA, errA := filepath.EvalSymlinks(a)
	realB, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && filepath.Clean(realA) == filepath.Clean(realB)
}

func hasBuildIgnoreTag(src []byte) bool {
	for _, rawLine := range strings.Split(string(src), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "package ") || strings.HasPrefix(line, "package\t") {
			return false
		}
		if line == "//go:build ignore" || line == "// +build ignore" {
			return true
		}
	}
	return false
}

func existingMethodsForStruct(src []byte, structName string) map[string]bool {
	baseTarget := stripGenericArgs(strings.TrimPrefix(strings.TrimSpace(structName), "*"))
	if len(src) == 0 || baseTarget == "" {
		return nil
	}
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if f == nil {
		return nil
	}
	existing := make(map[string]bool)
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Recv == nil || len(fd.Recv.List) == 0 || fd.Name == nil {
			continue
		}
		if recvBaseTypeName(fd.Recv.List[0].Type) == baseTarget {
			existing[fd.Name.Name] = true
		}
	}
	return existing
}

func stripGenericArgs(typeName string) string {
	if idx := strings.IndexByte(typeName, '['); idx >= 0 {
		return strings.TrimSpace(typeName[:idx])
	}
	return strings.TrimSpace(typeName)
}

func recvBaseTypeName(expr ast.Expr) string {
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
