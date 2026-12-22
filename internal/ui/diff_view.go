package ui

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/keymap"
	"gode/internal/theme"
)

// --- Race-free bounded caches for 60fps syntax diff & expandable unchanged lines ---

type diffTokenCacheKey struct {
	lang string
	line string
}

var (
	diffTokenCacheMu sync.RWMutex
	diffTokenCache   = make(map[diffTokenCacheKey][]editor.Token, 512)
)

func tokenizeLineCached(langName string, tok editor.Tokenizer, line string) []editor.Token {
	if tok == nil || line == "" {
		return nil
	}
	key := diffTokenCacheKey{lang: langName, line: line}
	diffTokenCacheMu.RLock()
	cached, ok := diffTokenCache[key]
	diffTokenCacheMu.RUnlock()
	if ok {
		return cached
	}
	toks, _ := tok.Tokenize(line, 0, nil)
	cp := append([]editor.Token(nil), toks...)
	diffTokenCacheMu.Lock()
	if len(diffTokenCache) >= 8192 {
		clear(diffTokenCache)
	}
	diffTokenCache[key] = cp
	diffTokenCacheMu.Unlock()
	return cp
}

const (
	diffDefaultViewportH float32 = 900
	diffViewportOverscan float32 = 360
)

func diffScrollViewport(scrollEl ui.Element, scrollSt *ui.ScrollState) (visTop, visBottom float32) {
	viewH := scrollEl.Bounds().H
	if viewH <= 0 {
		viewH = diffDefaultViewportH
	}
	var sy float32
	if scrollSt != nil {
		sy = scrollSt.Y
	}
	visTop = sy - diffViewportOverscan
	if visTop < 0 {
		visTop = 0
	}
	visBottom = sy + viewH + diffViewportOverscan
	return visTop, visBottom
}

// visibleRowRange computes the half-open slice index range [start, end) of fixed-height
// rows starting at baseY that intersect the viewport [visTop, visBottom).
func visibleRowRange(baseY, rowH float32, count int, visTop, visBottom float32) (start, end int) {
	if count <= 0 || rowH <= 0 {
		return 0, 0
	}
	blockEnd := baseY + float32(count)*rowH
	if blockEnd <= visTop || baseY >= visBottom {
		return 0, 0
	}
	start = 0
	if visTop > baseY {
		start = int((visTop - baseY) / rowH)
	}
	end = count
	if visBottom < blockEnd {
		end = int((visBottom-baseY)/rowH) + 1
	}
	if start < 0 {
		start = 0
	}
	if end > count {
		end = count
	}
	if start >= end {
		return 0, 0
	}
	return start, end
}

func lookupBlameLine(blames []git.BlameLine, lineNum int) *git.BlameLine {
	if len(blames) == 0 || lineNum <= 0 {
		return nil
	}
	if idx := lineNum - 1; idx >= 0 && idx < len(blames) && blames[idx].Line == lineNum {
		return &blames[idx]
	}
	i := sort.Search(len(blames), func(i int) bool { return blames[i].Line >= lineNum })
	if i < len(blames) && blames[i].Line == lineNum {
		return &blames[i]
	}
	return nil
}

type diffScrollKey struct {
	app *App
	key string
}

var (
	diffScrollMu  sync.Mutex
	diffScrollMap = make(map[diffScrollKey]*ui.ScrollState, 16)
)

func (a *App) diffScrollState(key string) *ui.ScrollState {
	diffScrollMu.Lock()
	defer diffScrollMu.Unlock()
	k := diffScrollKey{app: a, key: key}
	if st, ok := diffScrollMap[k]; ok {
		return st
	}
	if len(diffScrollMap) > 256 {
		clear(diffScrollMap)
	}
	st := &ui.ScrollState{}
	diffScrollMap[k] = st
	return st
}

type diffFileLinesEntry struct {
	oldLines  []string
	newLines  []string
	oldTokens [][]editor.Token
	newTokens [][]editor.Token
	loading   bool
	loaded    bool
}

type diffFileLinesKey struct {
	root     string
	relPath  string
	oldPath  string
	leftRef  string
	rightRef string
	staged   bool
}

func diffFileLinesKeyForTab(root string, dt *diffTab, res *git.FileDiffResult) (diffFileLinesKey, bool) {
	if root == "" || res == nil || res.RelPath == "" {
		return diffFileLinesKey{}, false
	}
	rel := filepath.ToSlash(res.RelPath)
	oldP := filepath.ToSlash(res.OldPath)
	if oldP == "" {
		oldP = rel
	}
	if dt != nil {
		switch dt.Kind {
		case diffTabCommitFile, diffTabCommit:
			if dt.CommitSHA != "" {
				leftRef := dt.ParentSHA
				if leftRef == "" {
					leftRef = "__empty__"
				}
				return diffFileLinesKey{
					root:     root,
					relPath:  rel,
					oldPath:  oldP,
					leftRef:  leftRef,
					rightRef: dt.CommitSHA,
				}, true
			}
		case diffTabCompareRefs:
			if dt.CompareBase != "" && dt.CompareTarget != "" {
				return diffFileLinesKey{
					root:     root,
					relPath:  rel,
					oldPath:  oldP,
					leftRef:  dt.CompareBase,
					rightRef: dt.CompareTarget,
				}, true
			}
		}
	}
	staged := res.Staged
	if dt != nil && dt.Kind == diffTabFile {
		staged = dt.Staged
	}
	return diffFileLinesKey{root: root, relPath: rel, staged: staged}, true
}

func (a *App) peekDiffFileLinesForTab(dt *diffTab, res *git.FileDiffResult) (oldLines, newLines []string, loaded bool) {
	oldLines, newLines, _, _, loaded = a.peekDiffFileTokensForTab(dt, res)
	return oldLines, newLines, loaded
}

func (a *App) peekDiffFileTokensForTab(dt *diffTab, res *git.FileDiffResult) (oldLines, newLines []string, oldTokens, newTokens [][]editor.Token, loaded bool) {
	if a.gitRepo == nil {
		return nil, nil, nil, nil, false
	}
	key, ok := diffFileLinesKeyForTab(a.gitRepo.Root(), dt, res)
	if !ok {
		return nil, nil, nil, nil, false
	}
	diffFileLinesMu.RLock()
	e := diffFileLinesMap[key]
	if e != nil && e.loaded {
		oldLines, newLines, oldTokens, newTokens, loaded = e.oldLines, e.newLines, e.oldTokens, e.newTokens, true
	}
	diffFileLinesMu.RUnlock()
	return oldLines, newLines, oldTokens, newTokens, loaded
}

func (a *App) requestDiffFileLinesForTab(dt *diffTab, res *git.FileDiffResult) {
	if a.gitRepo == nil || res == nil || res.RelPath == "" {
		return
	}
	key, ok := diffFileLinesKeyForTab(a.gitRepo.Root(), dt, res)
	if !ok {
		return
	}
	if key.leftRef == "" && key.rightRef == "" {
		a.requestDiffFileLines(res.RelPath, key.staged)
		return
	}

	diffFileLinesMu.Lock()
	if e, exists := diffFileLinesMap[key]; exists && (e.loaded || e.loading) {
		diffFileLinesMu.Unlock()
		return
	}
	if len(diffFileLinesMap) > 64 {
		clear(diffFileLinesMap)
	}
	diffFileLinesMap[key] = &diffFileLinesEntry{loading: true}
	diffFileLinesMu.Unlock()

	repo := a.gitRepo
	fetch := func() ([]string, []string, [][]editor.Token, [][]editor.Token) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var oldText, newText string
		if key.leftRef != "" && key.leftRef != "__empty__" {
			oldText, _ = repo.ShowFileAtRef(ctx, key.leftRef, key.oldPath)
		}
		if key.rightRef != "" {
			newText, _ = repo.ShowFileAtRef(ctx, key.rightRef, key.relPath)
		}
		oldPath := key.oldPath
		if oldPath == "" {
			oldPath = key.relPath
		}
		return splitFileLines(oldText), splitFileLines(newText),
			tokenizeSourceLinesCached(oldPath, oldText),
			tokenizeSourceLinesCached(key.relPath, newText)
	}

	if a.isHeadless() {
		oldL, newL, oldT, newT := fetch()
		diffFileLinesMu.Lock()
		diffFileLinesMap[key] = &diffFileLinesEntry{oldLines: oldL, newLines: newL, oldTokens: oldT, newTokens: newT, loaded: true}
		diffFileLinesMu.Unlock()
		return
	}
	go func() {
		oldL, newL, oldT, newT := fetch()
		diffFileLinesMu.Lock()
		diffFileLinesMap[key] = &diffFileLinesEntry{oldLines: oldL, newLines: newL, oldTokens: oldT, newTokens: newT, loaded: true}
		diffFileLinesMu.Unlock()
		a.postUI(func() {})
	}()
}

var (
	diffFileLinesMu  sync.RWMutex
	diffFileLinesMap = make(map[diffFileLinesKey]*diffFileLinesEntry, 32)
)

func invalidateDiffFileLines(root, relPath string) {
	diffFileLinesMu.Lock()
	defer diffFileLinesMu.Unlock()
	rel := filepath.ToSlash(relPath)
	delete(diffFileLinesMap, diffFileLinesKey{root: root, relPath: rel, staged: false})
	delete(diffFileLinesMap, diffFileLinesKey{root: root, relPath: rel, staged: true})
}

func (a *App) peekDiffFileLines(relPath string, staged bool) (oldLines, newLines []string, loaded bool) {
	oldLines, newLines, _, _, loaded = a.peekDiffFileTokens(relPath, staged)
	return oldLines, newLines, loaded
}

func (a *App) peekDiffFileTokens(relPath string, staged bool) (oldLines, newLines []string, oldTokens, newTokens [][]editor.Token, loaded bool) {
	if a.gitRepo == nil || relPath == "" {
		return nil, nil, nil, nil, false
	}
	key := diffFileLinesKey{root: a.gitRepo.Root(), relPath: filepath.ToSlash(relPath), staged: staged}
	diffFileLinesMu.RLock()
	e := diffFileLinesMap[key]
	if e != nil && e.loaded {
		oldLines, newLines, oldTokens, newTokens, loaded = e.oldLines, e.newLines, e.oldTokens, e.newTokens, true
	}
	diffFileLinesMu.RUnlock()
	return oldLines, newLines, oldTokens, newTokens, loaded
}

// requestDiffFileLines loads old (HEAD) and new (working/open buffer) lines off the UI thread
// when the user expands unchanged context bars in a Diff tab.
func (a *App) requestDiffFileLines(relPath string, staged bool) {
	if a.gitRepo == nil || relPath == "" {
		return
	}
	rel := filepath.ToSlash(relPath)
	root := a.gitRepo.Root()
	key := diffFileLinesKey{root: root, relPath: rel, staged: staged}

	diffFileLinesMu.Lock()
	if e, ok := diffFileLinesMap[key]; ok && (e.loaded || e.loading) {
		diffFileLinesMu.Unlock()
		return
	}
	if len(diffFileLinesMap) > 64 {
		clear(diffFileLinesMap)
	}
	entry := &diffFileLinesEntry{loading: true}
	diffFileLinesMap[key] = entry
	diffFileLinesMu.Unlock()

	// Snapshot open buffer text if present (instant, zero disk I/O).
	var openBufText string
	var hasOpenBuf bool
	if a.eng != nil {
		abs := filepath.Clean(filepath.Join(a.activeGitRootDir(), filepath.FromSlash(rel)))
		if t, ok := a.tabs[abs]; ok && t != nil && t.doc != nil && !t.doc.Meta().BinaryFile {
			openBufText = t.doc.Buffer.String()
			hasOpenBuf = true
		}
	}
	repo := a.gitRepo
	fetch := func() ([]string, []string, [][]editor.Token, [][]editor.Token) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		headText, _ := repo.ShowHEADFile(ctx, rel)
		oldLines := splitFileLines(headText)
		var newText string
		if hasOpenBuf && !staged {
			newText = openBufText
		} else {
			abs := filepath.Join(repo.Root(), filepath.FromSlash(rel))
			if data, err := os.ReadFile(abs); err == nil {
				newText = string(data)
			} else {
				newText = headText
			}
		}
		return oldLines, splitFileLines(newText),
			tokenizeSourceLinesCached(rel, headText),
			tokenizeSourceLinesCached(rel, newText)
	}

	if a.isHeadless() {
		oldL, newL, oldT, newT := fetch()
		diffFileLinesMu.Lock()
		diffFileLinesMap[key] = &diffFileLinesEntry{oldLines: oldL, newLines: newL, oldTokens: oldT, newTokens: newT, loaded: true}
		diffFileLinesMu.Unlock()
		return
	}
	go func() {
		oldL, newL, oldT, newT := fetch()
		diffFileLinesMu.Lock()
		diffFileLinesMap[key] = &diffFileLinesEntry{oldLines: oldL, newLines: newL, oldTokens: oldT, newTokens: newT, loaded: true}
		diffFileLinesMu.Unlock()
		a.postUI(func() {})
	}()
}

func splitFileLines(text string) []string {
	if text == "" {
		return nil
	}
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return strings.Split(norm, "\n")
}

// --- Syntax Highlighting for Diff Lines ---

func tokenizerForPath(relPath string) (string, editor.Tokenizer) {
	if relPath == "" {
		return "", nil
	}
	lang := editor.LanguageFor(filepath.Base(relPath))
	if lang == nil || lang.Tokenizer == nil {
		return "", nil
	}
	return lang.Name, lang.Tokenizer
}

func mixTokenColor(fg, bg ui.Color, t float32) ui.Color {
	mix := func(f, b uint8) uint8 {
		v := float32(b) + (float32(f)-float32(b))*t + 0.5
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v)
	}
	return ui.Color{
		R: mix(fg.R, bg.R),
		G: mix(fg.G, bg.G),
		B: mix(fg.B, bg.B),
		A: 255,
	}
}

func tokenColorForKind(kind editor.TokenKind, p theme.Palette) (col ui.Color, italic bool, weight int) {
	switch kind {
	case editor.TokenKeyword, editor.TokenEscape, editor.TokenTag:
		return p.SynKeyword, false, 0
	case editor.TokenType, editor.TokenAttribute:
		return p.SynType, false, 0
	case editor.TokenFunction:
		return p.SynFunc, false, 0
	case editor.TokenProperty:
		return mixTokenColor(p.SynFunc, p.SynText, 0.45), false, 0
	case editor.TokenString, editor.TokenRegexp, editor.TokenCode:
		return p.SynString, false, 0
	case editor.TokenNumber, editor.TokenConstant:
		return p.SynNumber, false, 0
	case editor.TokenComment:
		return p.SynComment, true, 0
	case editor.TokenOperator, editor.TokenPunctuation:
		return p.TextMuted, false, 0
	case editor.TokenHeading:
		return p.Warning, false, 600
	case editor.TokenStrong:
		return p.SynText, false, 600
	case editor.TokenEmphasis:
		return p.SynText, true, 0
	case editor.TokenLink:
		return p.Accent, false, 0
	case editor.TokenMeta:
		return p.AIViolet, false, 0
	case editor.TokenInserted:
		return p.GitAdd, false, 0
	case editor.TokenDeleted, editor.TokenInvalid:
		return p.Error, false, 0
	default:
		return p.SynText, false, 0
	}
}

// --- Bounded LRU Full-Source Line Tokenizer Cache (Go AST + Stateful Multi-Line Lexer) ---

const (
	sourceTokensMaxEntries = 64
	sourceTokensMaxBytes   = 16 * 1024 * 1024
	sourceTokensMaxLineLen = 10000
)

type sourceTokensCacheKey struct {
	langKey string
	hash    [32]byte
	size    int
}

type sourceTokensCacheEntry struct {
	key    sourceTokensCacheKey
	tokens [][]editor.Token
	bytes  int
}

var (
	sourceTokensMu         sync.Mutex
	sourceTokensMap        = make(map[sourceTokensCacheKey]*list.Element, sourceTokensMaxEntries)
	sourceTokensLRU        = list.New()
	sourceTokensTotalBytes int
)

func estimateSourceTokensBytes(lines [][]editor.Token) int {
	n := len(lines)*24 + 128
	for _, toks := range lines {
		n += len(toks) * 16
	}
	return n
}

// tokenizeSourceLinesCached tokenizes a full source file line-by-line and caches the
// resulting [][]editor.Token in a bounded LRU cache (<= 64 files, <= 16 MB).
//
// For .go files it runs engine.HighlightGoSource so custom types, constants, struct
// fields, generics, and multi-line comments/strings highlight identically to the main
// Go editor. For all other languages with a MyGo tokenizer it threads lexer state
// sequentially across every line so multi-line /* ... */ comments, triple-quoted
// strings, and template literals never break across line boundaries.
func tokenizeSourceLinesCached(path, content string) [][]editor.Token {
	if content == "" {
		return nil
	}
	isGo := strings.EqualFold(filepath.Ext(path), ".go")
	var (
		langKey string
		tok     editor.Tokenizer
	)
	if isGo {
		langKey = ".go"
	} else {
		langKey, tok = tokenizerForPath(path)
		if tok == nil {
			return nil
		}
	}

	norm := content
	if strings.Contains(norm, "\r\n") {
		norm = strings.ReplaceAll(norm, "\r\n", "\n")
	}
	key := sourceTokensCacheKey{
		langKey: langKey,
		hash:    sha256.Sum256([]byte(norm)),
		size:    len(norm),
	}

	sourceTokensMu.Lock()
	if elem, ok := sourceTokensMap[key]; ok {
		sourceTokensLRU.MoveToFront(elem)
		toks := elem.Value.(*sourceTokensCacheEntry).tokens
		sourceTokensMu.Unlock()
		return toks
	}
	sourceTokensMu.Unlock()

	var out [][]editor.Token
	if isGo {
		out = engine.HighlightGoSource(norm)
	} else {
		lines := strings.Split(norm, "\n")
		out = make([][]editor.Token, len(lines))
		var state uint64
		scratch := make([]editor.Token, 0, 32)
		for i, line := range lines {
			if len(line) > sourceTokensMaxLineLen {
				out[i] = []editor.Token{{End: len(line), Kind: editor.TokenText}}
				continue
			}
			scratch, state = tok.Tokenize(line, state, scratch[:0])
			if len(line) == 0 {
				continue
			}
			cp := make([]editor.Token, len(scratch))
			copy(cp, scratch)
			out[i] = cp
		}
	}

	estBytes := estimateSourceTokensBytes(out)
	if estBytes <= sourceTokensMaxBytes {
		sourceTokensMu.Lock()
		if elem, ok := sourceTokensMap[key]; ok {
			sourceTokensLRU.MoveToFront(elem)
		} else {
			for sourceTokensLRU.Len() >= sourceTokensMaxEntries ||
				(sourceTokensTotalBytes+estBytes > sourceTokensMaxBytes && sourceTokensLRU.Len() > 0) {
				back := sourceTokensLRU.Back()
				if back == nil {
					break
				}
				old := back.Value.(*sourceTokensCacheEntry)
				delete(sourceTokensMap, old.key)
				sourceTokensTotalBytes -= old.bytes
				sourceTokensLRU.Remove(back)
			}
			ent := &sourceTokensCacheEntry{key: key, tokens: out, bytes: estBytes}
			elem := sourceTokensLRU.PushFront(ent)
			sourceTokensMap[key] = elem
			sourceTokensTotalBytes += estBytes
		}
		sourceTokensMu.Unlock()
	}

	return out
}

func lookupDiffLineTokens(lines []string, tokens [][]editor.Token, lineNum1 int, text string) []editor.Token {
	if lineNum1 <= 0 {
		return nil
	}
	idx := lineNum1 - 1
	if idx < 0 || idx >= len(lines) || idx >= len(tokens) {
		return nil
	}
	if lines[idx] != text {
		return nil
	}
	return tokens[idx]
}

type diffHunkFallbackTokens struct {
	oldByLine map[int]struct {
		text   string
		tokens []editor.Token
	}
	newByLine map[int]struct {
		text   string
		tokens []editor.Token
	}
}

func (f *diffHunkFallbackTokens) lookup(isOld bool, lineNum1 int, text string) []editor.Token {
	if f == nil || lineNum1 <= 0 {
		return nil
	}
	m := f.newByLine
	if isOld {
		m = f.oldByLine
	}
	if ent, ok := m[lineNum1]; ok && ent.text == text {
		return ent.tokens
	}
	return nil
}

// buildDiffHunkFallbackTokens tokenizes hunk lines via tokenizeSourceLinesCached when full
// repository file contents are not yet loaded (or when rendering synthetic diffs without gitRepo).
func buildDiffHunkFallbackTokens(path string, res *git.FileDiffResult) *diffHunkFallbackTokens {
	if res == nil || len(res.Hunks) == 0 || path == "" {
		return nil
	}
	type numberedLine struct {
		num  int
		text string
	}
	var oldRecs, newRecs []numberedLine
	for _, h := range res.Hunks {
		oldCtxStart := max(1, h.OldStart-len(h.CtxBefore))
		newCtxStart := max(1, h.NewStart-len(h.CtxBefore))
		for ci, dl := range h.CtxBefore {
			oldRecs = append(oldRecs, numberedLine{num: oldCtxStart + ci, text: dl.Text})
			newRecs = append(newRecs, numberedLine{num: newCtxStart + ci, text: dl.Text})
		}
		for li, dl := range h.LeftLines {
			num := dl.Num
			if num <= 0 {
				num = h.OldStart + li
			}
			oldRecs = append(oldRecs, numberedLine{num: num, text: dl.Text})
		}
		for ri, dl := range h.RightLines {
			num := dl.Num
			if num <= 0 {
				num = h.NewStart + ri
			}
			newRecs = append(newRecs, numberedLine{num: num, text: dl.Text})
		}
		oldAfterStart := h.OldStart + len(h.LeftLines)
		newAfterStart := h.NewStart + len(h.RightLines)
		for ci, dl := range h.CtxAfter {
			oldRecs = append(oldRecs, numberedLine{num: oldAfterStart + ci, text: dl.Text})
			newRecs = append(newRecs, numberedLine{num: newAfterStart + ci, text: dl.Text})
		}
	}

	buildSide := func(recs []numberedLine) map[int]struct {
		text   string
		tokens []editor.Token
	} {
		if len(recs) == 0 {
			return nil
		}
		lines := make([]string, len(recs))
		for i, r := range recs {
			lines[i] = r.text
		}
		toks := tokenizeSourceLinesCached(path, strings.Join(lines, "\n"))
		if len(toks) == 0 {
			return nil
		}
		out := make(map[int]struct {
			text   string
			tokens []editor.Token
		}, len(recs))
		for i, r := range recs {
			if i < len(toks) {
				out[r.num] = struct {
					text   string
					tokens []editor.Token
				}{text: r.text, tokens: toks[i]}
			}
		}
		return out
	}

	return &diffHunkFallbackTokens{
		oldByLine: buildSide(oldRecs),
		newByLine: buildSide(newRecs),
	}
}

type sourcePreviewCacheEntry struct {
	absPath  string
	langPath string
	bufVer   uint64
	fromTab  bool
	modTime  int64
	size     int64
	lines    []string
	tokens   [][]editor.Token
}

var (
	sourcePreviewMu    sync.Mutex
	sourcePreviewCache = make(map[string]*sourcePreviewCacheEntry, 16)
)

// sourcePreviewLinesAndTokens returns a ctxRadius-padded slice of lines around targetLine (1-based)
// together with full-file Go AST / stateful multi-line lexer tokens for Breakpoints and Hierarchy
// source previews, cached per (absPath, bufferVersion) or (absPath, mtime, size).
func (a *App) sourcePreviewLinesAndTokens(absPath, relPath string, targetLine, ctxRadius int) (lines []string, tokens [][]editor.Token, startLine1 int) {
	langPath := relPath
	if langPath == "" {
		langPath = absPath
	}

	sliceWindow := func(allLines []string, allTokens [][]editor.Token) ([]string, [][]editor.Token, int) {
		if len(allLines) == 0 {
			return nil, nil, max(1, targetLine)
		}
		start0 := max(0, targetLine-1-ctxRadius)
		end0 := min(len(allLines)-1, targetLine-1+ctxRadius)
		if start0 > end0 {
			return nil, nil, start0 + 1
		}
		winLines := allLines[start0 : end0+1]
		var winTokens [][]editor.Token
		if len(allTokens) > start0 {
			tokEnd := min(len(allTokens), end0+1)
			winTokens = allTokens[start0:tokEnd]
		}
		return winLines, winTokens, start0 + 1
	}

	cleanAbs := filepath.Clean(absPath)
	var openTab *editorTab
	if a != nil && a.tabs != nil {
		if t, ok := a.tabs[absPath]; ok && t != nil && t.doc != nil && !t.doc.Meta().BinaryFile {
			openTab = t
		} else if t, ok := a.tabs[cleanAbs]; ok && t != nil && t.doc != nil && !t.doc.Meta().BinaryFile {
			openTab = t
		}
	}

	if openTab != nil && openTab.doc.Buffer != nil {
		ver := openTab.doc.Buffer.Version()
		cacheKey := openTab.doc.AbsPath
		sourcePreviewMu.Lock()
		ent := sourcePreviewCache[cacheKey]
		if ent != nil && ent.fromTab && ent.bufVer == ver && ent.langPath == langPath {
			allL, allT := ent.lines, ent.tokens
			sourcePreviewMu.Unlock()
			return sliceWindow(allL, allT)
		}
		sourcePreviewMu.Unlock()

		src := openTab.doc.Buffer.String()
		norm := src
		if strings.Contains(norm, "\r\n") {
			norm = strings.ReplaceAll(norm, "\r\n", "\n")
		}
		allL := strings.Split(norm, "\n")
		allT := tokenizeSourceLinesCached(langPath, norm)

		sourcePreviewMu.Lock()
		if len(sourcePreviewCache) >= 32 {
			clear(sourcePreviewCache)
		}
		sourcePreviewCache[cacheKey] = &sourcePreviewCacheEntry{
			absPath:  cacheKey,
			langPath: langPath,
			bufVer:   ver,
			fromTab:  true,
			lines:    allL,
			tokens:   allT,
		}
		sourcePreviewMu.Unlock()
		return sliceWindow(allL, allT)
	}

	var mtime, fsize int64
	if st, sErr := os.Stat(absPath); sErr == nil {
		mtime = st.ModTime().UnixNano()
		fsize = st.Size()
	}
	sourcePreviewMu.Lock()
	ent := sourcePreviewCache[absPath]
	if ent != nil && !ent.fromTab && ent.modTime == mtime && ent.size == fsize && ent.langPath == langPath && len(ent.lines) > 0 {
		allL, allT := ent.lines, ent.tokens
		sourcePreviewMu.Unlock()
		return sliceWindow(allL, allT)
	}
	sourcePreviewMu.Unlock()

	data, err := os.ReadFile(absPath)
	if err != nil {
		return []string{"(无法读取源文件)"}, nil, max(1, targetLine)
	}
	norm := strings.ReplaceAll(string(data), "\r\n", "\n")
	allL := strings.Split(norm, "\n")
	allT := tokenizeSourceLinesCached(langPath, norm)

	sourcePreviewMu.Lock()
	if len(sourcePreviewCache) >= 32 {
		clear(sourcePreviewCache)
	}
	sourcePreviewCache[absPath] = &sourcePreviewCacheEntry{
		absPath:  absPath,
		langPath: langPath,
		fromTab:  false,
		modTime:  mtime,
		size:     fsize,
		lines:    allL,
		tokens:   allT,
	}
	sourcePreviewMu.Unlock()
	return sliceWindow(allL, allT)
}

// renderSyntaxDiffLine renders one line of code with MyGo Tokenizer syntax highlighting
// while preserving word-level diff background highlights in a single RichText element.
func renderSyntaxDiffLine(c *ui.Context, p theme.Palette, tok editor.Tokenizer, line string, spans []git.WordSpan, wordBg ui.Color, font ui.Font) {
	renderSyntaxDiffLineNamed(c, p, "", tok, line, spans, wordBg, font)
}

func renderSyntaxDiffLineNamed(c *ui.Context, p theme.Palette, langName string, tok editor.Tokenizer, line string, spans []git.WordSpan, wordBg ui.Color, font ui.Font) {
	var tokens []editor.Token
	if tok != nil && line != "" && len(line) <= 400 {
		if langName != "" {
			tokens = tokenizeLineCached(langName, tok, line)
		} else {
			tokens, _ = tok.Tokenize(line, 0, nil)
		}
	}
	renderSyntaxDiffLineTokens(c, p, tokens, line, spans, wordBg, font)
}

func renderSyntaxDiffLineTokens(c *ui.Context, p theme.Palette, tokens []editor.Token, line string, spans []git.WordSpan, wordBg ui.Color, font ui.Font) {
	fam := font.Family
	if fam == "" {
		fam = "monospace"
	}
	sz := font.Size
	if sz <= 0 {
		sz = 12.5
	}
	if line == "" {
		ui.Text(c, " ").Font(fam).FontSize(sz).TextColor(p.SynText).SingleLine()
		return
	}

	applyTextStyle := func(el ui.Element) {
		el.Font(fam).FontSize(sz).SingleLine()
		if font.Features != "" {
			el.FontFeatures(strings.Split(font.Features, ",")...)
		}
	}

	// Fast plain fallback for unknown languages or very long minified lines (>400 bytes).
	if len(tokens) == 0 || len(line) > 400 {
		if len(spans) == 0 || wordBg == ui.Transparent {
			applyTextStyle(ui.Text(c, strings.ReplaceAll(line, "\t", "    ")).TextColor(p.SynText))
			return
		}
		uiSpans := make([]ui.Span, 0, len(spans))
		for _, sp := range spans {
			if sp.Text == "" {
				continue
			}
			s := ui.Span{
				Text:  strings.ReplaceAll(sp.Text, "\t", "    "),
				Color: p.SynText,
			}
			if sp.Changed {
				s.Background = wordBg
				s.Radius = 2
			}
			uiSpans = append(uiSpans, s)
		}
		if len(uiSpans) == 0 {
			applyTextStyle(ui.Text(c, " ").TextColor(p.SynText))
			return
		}
		applyTextStyle(ui.RichText(c, uiSpans...))
		return
	}

	// Build normalized syntax byte segments covering [0, len(line)).
	type synSeg struct {
		start int
		end   int
		kind  editor.TokenKind
	}
	synSegs := make([]synSeg, 0, len(tokens)+1)
	prev := 0
	for _, tk := range tokens {
		end := tk.End
		if end <= prev {
			continue
		}
		if end > len(line) {
			end = len(line)
		}
		synSegs = append(synSegs, synSeg{start: prev, end: end, kind: tk.Kind})
		prev = end
		if prev >= len(line) {
			break
		}
	}
	if prev < len(line) {
		synSegs = append(synSegs, synSeg{start: prev, end: len(line), kind: editor.TokenText})
	}

	// Build word-diff highlight byte segments when spans align with line.
	type wordSeg struct {
		start   int
		end     int
		changed bool
	}
	var wordSegs []wordSeg
	if len(spans) > 0 && wordBg != ui.Transparent {
		off := 0
		for _, sp := range spans {
			n := len(sp.Text)
			if n == 0 {
				continue
			}
			wordSegs = append(wordSegs, wordSeg{start: off, end: off + n, changed: sp.Changed})
			off += n
		}
		if off != len(line) {
			wordSegs = nil
		}
	}
	if len(wordSegs) == 0 {
		wordSegs = []wordSeg{{start: 0, end: len(line), changed: false}}
	}

	// Two-pointer merge of syntax segments and word-diff highlight spans.
	uiSpans := make([]ui.Span, 0, len(synSegs)+len(wordSegs))
	si, wi, pos := 0, 0, 0
	for pos < len(line) && si < len(synSegs) && wi < len(wordSegs) {
		sSeg := synSegs[si]
		wSeg := wordSegs[wi]
		nextEnd := min(sSeg.end, wSeg.end)
		if nextEnd > pos {
			col, italic, weight := tokenColorForKind(sSeg.kind, p)
			us := ui.Span{
				Text:   strings.ReplaceAll(line[pos:nextEnd], "\t", "    "),
				Color:  col,
				Italic: italic,
				Weight: weight,
			}
			if wSeg.changed && wordBg != ui.Transparent {
				us.Background = wordBg
				us.Radius = 2
			}
			uiSpans = append(uiSpans, us)
			pos = nextEnd
		}
		if nextEnd == sSeg.end {
			si++
		}
		if nextEnd == wSeg.end {
			wi++
		}
	}
	if len(uiSpans) == 0 {
		applyTextStyle(ui.Text(c, strings.ReplaceAll(line, "\t", "    ")).TextColor(p.SynText))
		return
	}
	applyTextStyle(ui.RichText(c, uiSpans...))
}

func (a *App) diffCodeFont() ui.Font {
	liga := "liga=0,calt=0"
	if a.cfg.Ligatures {
		liga = "liga,calt"
	}
	sz := a.cfg.FontSize - 0.5
	if sz < 10 {
		sz = 12
	}
	return ui.Font{
		Family:   a.cfg.FontFamily,
		Size:     sz,
		Features: liga,
		Thicken:  a.cfg.FontThicken,
	}
}

func (a *App) headShortSHA() string {
	if sha := strings.TrimSpace(a.gitStatus.HeadSHA); sha != "" {
		return sha
	}
	for _, cm := range a.gitCommits {
		for _, d := range cm.Decorations {
			if d.IsHead || d.Kind == "head" {
				return cm.SHA
			}
		}
	}
	return "HEAD"
}

// --- Legacy & Tab Git Diff Loading ---

// loadGitDiff loads structured hunks (with word-level spans) for Winc's Bezier Ribbon Diff.
func (a *App) loadGitDiff(relPath string, staged bool) {
	if a.gitRepo == nil || relPath == "" {
		return
	}
	rel := filepath.ToSlash(relPath)
	a.gitDiffRelPath = rel
	a.gitDiffStaged = staged
	a.gitDiffFocusHunk = 0
	ignoreWS := a.cfg.DiffIgnoreWhitespace
	repo := a.gitRepo
	invalidateDiffFileLines(repo.Root(), rel)

	fetch := func() (*git.FileDiffResult, []git.BlameLine, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		res, err := repo.FileDiffWithOptions(ctx, rel, staged, git.DiffOptions{
			IgnoreWhitespace: ignoreWS,
		})
		blames, _ := repo.BlameFile(ctx, rel)
		return res, blames, err
	}
	syncMatchingTabs := func(res *git.FileDiffResult) {
		for _, dt := range a.diffTabs {
			if dt.Kind == diffTabFile && dt.RelPath == rel && dt.Staged == staged {
				dt.Result = res
				dt.Loading = false
				dt.Err = ""
			}
		}
	}
	if a.isHeadless() {
		res, blames, err := fetch()
		if err == nil {
			a.gitDiffResult = res
			syncMatchingTabs(res)
		}
		a.gitBlameByFile[rel] = blames
		return
	}
	go func() {
		res, blames, err := fetch()
		a.postUI(func() {
			if a.gitRepo != repo || rel != a.gitDiffRelPath || staged != a.gitDiffStaged {
				return
			}
			if err != nil {
				a.statusMsg = a.tr("Diff 加载失败: ", "Diff load failed: ") + err.Error()
				return
			}
			a.gitDiffResult = res
			a.gitBlameByFile[rel] = blames
			syncMatchingTabs(res)
		})
	}()
}

// ensureBlameForFile asynchronously loads git blame for the active editor file.
func (a *App) ensureBlameForFile(relPath string) []git.BlameLine {
	if a.gitRepo == nil || !a.gitStatus.IsRepo || relPath == "" {
		return nil
	}
	if lines, ok := a.gitBlameByFile[relPath]; ok {
		return lines
	}
	if a.gitBlameLoading[relPath] {
		return nil
	}
	repo := a.gitRepo
	a.gitBlameLoading[relPath] = true
	if a.isHeadless() {
		blames, _ := repo.BlameFile(context.Background(), relPath)
		a.gitBlameByFile[relPath] = blames
		a.gitBlameLoading[relPath] = false
		return blames
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		blames, _ := repo.BlameFile(ctx, relPath)
		a.postUI(func() {
			if a.gitRepo != repo {
				return
			}
			a.gitBlameByFile[relPath] = blames
			a.gitBlameLoading[relPath] = false
		})
	}()
	return nil
}

type diffUndoEntry struct {
	Seq     uint64
	RelPath string
	Label   string
	Before  git.FileStateSnapshot
	After   git.FileStateSnapshot
	// IndexOnly marks stage/unstage records: undo/redo restore only the index
	// and never rewrite the working tree.
	IndexOnly bool
}

const diffHistoryLimit = 50

var diffUndoSeq atomic.Uint64

// errDiffStateChanged means the file no longer matches the state an undo/redo
// record expects, so restoring it would destroy later edits.
var errDiffStateChanged = errors.New("file changed since the diff action")

// diffOpBusyMap holds the Apps that have a diff op, undo or redo in flight so a
// held or repeated ⌘Z can never run two restores concurrently. Entries only
// live while an op runs.
var (
	diffOpBusyMu  sync.Mutex
	diffOpBusyMap = make(map[*App]bool, 2)
)

// beginDiffOp marks a diff op as in flight; it returns false if one already is.
func (a *App) beginDiffOp() bool {
	diffOpBusyMu.Lock()
	defer diffOpBusyMu.Unlock()
	if diffOpBusyMap[a] {
		return false
	}
	diffOpBusyMap[a] = true
	return true
}

func (a *App) endDiffOp() {
	diffOpBusyMu.Lock()
	defer diffOpBusyMu.Unlock()
	delete(diffOpBusyMap, a)
}

func (a *App) isDiffOpBusy() bool {
	diffOpBusyMu.Lock()
	defer diffOpBusyMu.Unlock()
	return diffOpBusyMap[a]
}

func (a *App) unsavedDiffTargetMsg() string {
	return a.tr("文件有未保存的修改，请先保存或撤销后再操作", "The file has unsaved changes. Save or revert them first.")
}

// refuseDiffOp reports why a diff action was not run.
func (a *App) refuseDiffOp(title, msg string) {
	a.statusMsg = msg
	a.notifyToast(title, msg, "warning")
}

// diffDirDiscardConfirm asks before a discard permanently deletes an untracked
// directory (which cannot be snapshotted for undo); done runs on the UI thread.
// Tests replace it.
var diffDirDiscardConfirm = func(a *App, relPath string, done func(ok bool)) {
	win := a.windowSnapshot()
	if win == nil {
		done(false)
		return
	}
	title := a.tr("永久删除目录", "Permanently Delete Folder")
	msg := fmt.Sprintf(a.tr("确定要放弃「%s」中的全部更改吗？", "Discard all changes in %q?"), relPath)
	detail := a.tr("该目录及其中所有未跟踪的文件将被永久删除，此操作无法撤回。",
		"The folder and every untracked file in it will be permanently deleted. This cannot be undone.")
	btnDelete := a.tr("永久删除", "Delete Permanently")
	btnCancel := a.tr("取消", "Cancel")
	go func() {
		res, err := mygo.Dialog.Message(mygo.MessageOptions{
			Parent:             win,
			Type:               mygo.MessageWarning,
			Title:              title,
			Message:            msg,
			Detail:             detail,
			Buttons:            []string{btnDelete, btnCancel},
			DefaultButton:      1,
			CancelButton:       1,
			DestructiveButtons: []int{0},
		})
		ok := err == nil && res.Button == 0
		a.postUI(func() { done(ok) })
	}()
}

// diffOpRewritesWorktree reports whether a diff action label rewrites the
// working-tree file (revert/discard) rather than only the index.
func diffOpRewritesWorktree(label string) bool {
	lower := strings.ToLower(label)
	return strings.Contains(label, "还原") || strings.Contains(label, "回退") || strings.Contains(label, "放弃") ||
		strings.Contains(lower, "revert") || strings.Contains(lower, "discard")
}

// diffTargetAbsPaths returns the absolute paths relPath (relative to the Git
// root) may be open under: the Git root can differ from the workspace root.
func (a *App) diffTargetAbsPaths(relPath string) []string {
	var out []string
	if a.gitRepo != nil {
		out = append(out, filepath.Clean(filepath.Join(a.gitRepo.Root(), filepath.FromSlash(relPath))))
	}
	if activeGit := a.activeGitRootDir(); activeGit != "" {
		out = append(out, filepath.Clean(filepath.Join(activeGit, filepath.FromSlash(relPath))))
	}
	if a.eng != nil {
		out = append(out, filepath.Clean(filepath.Join(a.eng.RootDir(), filepath.FromSlash(relPath))))
	}
	return out
}

// diffTargetHasUnsavedBuffer reports whether relPath, or any file under it, is
// open in an editor tab or live-editable diff tab with unsaved edits.
func (a *App) diffTargetHasUnsavedBuffer(relPath string) bool {
	if relPath == "" {
		return false
	}
	for _, target := range a.diffTargetAbsPaths(relPath) {
		if a.eng != nil && a.eng.EditorFileOwned(target) {
			return true
		}
		prefix := target + string(filepath.Separator)
		for abs, t := range a.tabs {
			if !t.modified() {
				continue
			}
			if abs == target || strings.HasPrefix(abs, prefix) {
				return true
			}
		}
		for _, dt := range a.diffTabs {
			if dt == nil || dt.EditDoc == nil || !dt.EditDoc.Buffer.Modified() {
				continue
			}
			abs := filepath.Clean(dt.EditDoc.AbsPath)
			if abs == target || strings.HasPrefix(abs, prefix) {
				return true
			}
		}
	}
	return false
}

func (a *App) diffTargetIsDir(relPath string) bool {
	if relPath == "" || a.gitRepo == nil {
		return false
	}
	info, err := os.Lstat(filepath.Join(a.gitRepo.Root(), filepath.FromSlash(relPath)))
	return err == nil && info.IsDir()
}

// diffHistoryScope returns which records a diff context may undo/redo: every
// file for the All Changes tab, otherwise only the focused file's records.
func (a *App) diffHistoryScope(dt *diffTab) (all bool, rel string) {
	switch {
	case dt == nil:
		if a.activeDiffKey == "" {
			return false, filepath.ToSlash(a.gitDiffRelPath)
		}
		return false, ""
	case dt.Kind == diffTabAllChanges:
		return true, ""
	case dt.Kind == diffTabFile:
		return false, filepath.ToSlash(dt.RelPath)
	}
	return false, ""
}

// latestDiffHistory returns the newest record in stack that dt may act on.
func (a *App) latestDiffHistory(stack []diffUndoEntry, dt *diffTab) (diffUndoEntry, bool) {
	all, rel := a.diffHistoryScope(dt)
	for i := len(stack) - 1; i >= 0; i-- {
		if all || (rel != "" && stack[i].RelPath == rel) {
			return stack[i], true
		}
	}
	return diffUndoEntry{}, false
}

// latestDiffUndoFor returns the newest undo record for relPath only; it never
// falls back to another file's record.
func (a *App) latestDiffUndoFor(relPath string) (diffUndoEntry, bool) {
	if relPath == "" {
		return diffUndoEntry{}, false
	}
	return a.latestDiffHistory(a.diffUndoStack, &diffTab{Kind: diffTabFile, RelPath: relPath})
}

func withoutDiffEntry(stack []diffUndoEntry, seq uint64) []diffUndoEntry {
	out := make([]diffUndoEntry, 0, len(stack))
	for _, e := range stack {
		if e.Seq != seq {
			out = append(out, e)
		}
	}
	return out
}

func withDiffEntry(stack []diffUndoEntry, e diffUndoEntry) []diffUndoEntry {
	out := append(append(make([]diffUndoEntry, 0, len(stack)+1), stack...), e)
	if len(out) > diffHistoryLimit {
		out = out[len(out)-diffHistoryLimit:]
	}
	return out
}

func editorBufferBytes(buf *editor.Buffer) []byte {
	if buf == nil {
		return nil
	}
	var sb strings.Builder
	_, _ = buf.WriteTo(&sb)
	return []byte(sb.String())
}

// syncOpenBufferFromDisk reloads an open, unmodified editor or live-editable
// diff buffer from disk. Buffers with unsaved edits are never touched
// (EditRemote bypasses undo).
func (a *App) syncOpenBufferFromDisk(relPath string) {
	if a.eng == nil || relPath == "" {
		return
	}
	abs := filepath.Clean(filepath.Join(a.activeGitRootDir(), filepath.FromSlash(relPath)))
	if a.sourceLocked(abs) {
		return
	}
	var docs []*engine.Document
	seen := make(map[*engine.Document]bool, 2)
	if t, ok := a.tabs[abs]; ok && t != nil && t.doc != nil && !t.doc.Meta().BinaryFile && !t.doc.Buffer.Modified() {
		docs = append(docs, t.doc)
		seen[t.doc] = true
	}
	for _, dt := range a.diffTabs {
		if dt != nil && dt.EditDoc != nil && filepath.Clean(dt.EditDoc.AbsPath) == abs &&
			!dt.EditDoc.Meta().BinaryFile && !dt.EditDoc.Buffer.Modified() && !seen[dt.EditDoc] {
			docs = append(docs, dt.EditDoc)
			seen[dt.EditDoc] = true
		}
	}
	if len(docs) == 0 {
		return
	}
	data, rErr := os.ReadFile(abs)
	if rErr != nil {
		return
	}
	diskText := string(data)
	for _, doc := range docs {
		if !bytes.Equal(data, editorBufferBytes(doc.Buffer)) {
			doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: diskText})
			doc.Buffer.MarkSaved()
		}
	}
	if t, ok := a.tabs[abs]; ok && t != nil && t.doc != nil {
		t.lastVersion = t.doc.Buffer.Version()
	}
	for _, dt := range a.diffTabs {
		if dt != nil && dt.EditDoc != nil && filepath.Clean(dt.EditDoc.AbsPath) == abs {
			dt.EditLastVer = dt.EditDoc.Buffer.Version()
		}
	}
}

func (a *App) reloadAllMatchingDiffTabs(dt *diffTab, relPath string) {
	reloaded := false
	relSlash := filepath.ToSlash(relPath)
	for _, tab := range a.diffTabs {
		if tab == nil {
			continue
		}
		if tab == dt || tab.Kind == diffTabAllChanges || (relSlash != "" && filepath.ToSlash(tab.RelPath) == relSlash) {
			if tab.SelectedLines != nil {
				clear(tab.SelectedLines)
			}
			a.loadGitDiffIntoTab(tab)
			if tab == dt {
				reloaded = true
			}
		}
	}
	if dt != nil && !reloaded {
		if dt.SelectedLines != nil {
			clear(dt.SelectedLines)
		}
		a.loadGitDiffIntoTab(dt)
	}
	if a.gitDiffRelPath != "" && (relSlash == "" || filepath.ToSlash(a.gitDiffRelPath) == relSlash) {
		a.loadGitDiff(a.gitDiffRelPath, a.gitDiffStaged)
	}
}

// undoDiffOp restores the Before snapshot of the focused file's latest diff action.
func (a *App) undoDiffOp(dt *diffTab) {
	a.applyDiffHistory(dt, true)
}

// redoDiffOp re-applies the After snapshot of the focused file's latest undone action.
func (a *App) redoDiffOp(dt *diffTab) {
	a.applyDiffHistory(dt, false)
}

// undoDiffOpKey / redoDiffOpKey serve ⌘Z / ⇧⌘Z and ignore key auto-repeat.
func (a *App) undoDiffOpKey(dt *diffTab, repeated bool) {
	if !repeated {
		a.undoDiffOp(dt)
	}
}

func (a *App) redoDiffOpKey(dt *diffTab, repeated bool) {
	if !repeated {
		a.redoDiffOp(dt)
	}
}

// applyDiffHistory undoes (or redoes) one record in scope of dt. The record is
// only applied when the file still equals the state the record left behind
// (entry.After for undo, entry.Before for redo), stage/unstage records restore
// only the index, and the record leaves its stack only after a successful
// restore.
func (a *App) applyDiffHistory(dt *diffTab, undo bool) {
	if a.gitRepo == nil {
		return
	}
	stack, title := a.diffRedoStack, a.tr("无法重做", "Cannot Redo")
	if undo {
		stack, title = a.diffUndoStack, a.tr("无法撤回", "Cannot Undo")
	}
	entry, ok := a.latestDiffHistory(stack, dt)
	if !ok {
		return
	}
	if !entry.IndexOnly && a.diffTargetHasUnsavedBuffer(entry.RelPath) {
		a.refuseDiffOp(title, a.unsavedDiffTargetMsg())
		return
	}
	if !a.beginDiffOp() {
		a.statusMsg = a.tr("上一个差异操作仍在进行中，请稍候", "Another diff action is still running")
		return
	}
	expect, target := entry.Before, entry.After
	if undo {
		expect, target = entry.After, entry.Before
	}
	repo := a.gitRepo
	repoRoot := repo.Root()
	execFn := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cur, err := repo.CaptureFileState(ctx, entry.RelPath)
		if err != nil {
			return err
		}
		if entry.IndexOnly {
			if !cur.IndexEqual(expect) {
				return errDiffStateChanged
			}
			return repo.RestoreIndexState(ctx, target)
		}
		if !cur.Equal(expect) {
			return errDiffStateChanged
		}
		return repo.RestoreFileState(ctx, target)
	}
	afterDone := func(err error) {
		a.endDiffOp()
		a.finishDiffHistory(dt, entry, undo, repoRoot, err)
	}
	if a.isHeadless() {
		afterDone(execFn())
		return
	}
	go func() {
		err := execFn()
		if a.winClosed.Load() {
			a.endDiffOp()
			return
		}
		a.postUI(func() {
			afterDone(err)
		})
	}()
}

func (a *App) finishDiffHistory(dt *diffTab, entry diffUndoEntry, undo bool, repoRoot string, err error) {
	if a.gitRepo == nil || a.gitRepo.Root() != repoRoot {
		return
	}
	switch {
	case errors.Is(err, errDiffStateChanged) && undo:
		a.refuseDiffOp(a.tr("无法撤回", "Cannot Undo"),
			fmt.Sprintf(a.tr("「%s」之后文件已被修改，无法撤回", "The file changed after %q; cannot undo"), entry.Label))
		return
	case errors.Is(err, errDiffStateChanged):
		a.refuseDiffOp(a.tr("无法重做", "Cannot Redo"),
			fmt.Sprintf(a.tr("撤回之后文件已被修改，无法重做「%s」", "The file changed since the undo; cannot redo %q"), entry.Label))
		return
	case err != nil && undo:
		a.statusMsg = a.tr("撤回失败: ", "Undo failed: ") + err.Error()
		a.notifyToast(a.tr("撤回失败", "Undo Failed"), err.Error(), "error")
		return
	case err != nil:
		a.statusMsg = a.tr("重做失败: ", "Redo failed: ") + err.Error()
		a.notifyToast(a.tr("重做失败", "Redo Failed"), err.Error(), "error")
		return
	}
	if undo {
		a.diffUndoStack = withoutDiffEntry(a.diffUndoStack, entry.Seq)
		a.diffRedoStack = withDiffEntry(a.diffRedoStack, entry)
	} else {
		a.diffRedoStack = withoutDiffEntry(a.diffRedoStack, entry.Seq)
		a.diffUndoStack = withDiffEntry(a.diffUndoStack, entry)
	}
	invalidateDiffFileLines(repoRoot, entry.RelPath)
	a.syncOpenBufferFromDisk(entry.RelPath)
	a.reloadAllMatchingDiffTabs(dt, entry.RelPath)
	a.requestFilesRefresh()
	a.refreshGitStatusOnly()
	detail := entry.Label + " · " + filepath.Base(entry.RelPath)
	if undo {
		a.statusMsg = fmt.Sprintf(a.tr("已撤回「%s」", "Undid %q"), entry.Label)
		a.notifyToast(a.tr("已撤回差异操作", "Diff Action Undone"), detail, "info")
		return
	}
	a.statusMsg = fmt.Sprintf(a.tr("已重做「%s」", "Redid %q"), entry.Label)
	a.notifyToast(a.tr("已重做差异操作", "Diff Action Redone"), detail, "info")
}

// runDiffGitOp executes a hunk/line/file git operation off the UI thread, records a
// lossless before/after file+index snapshot for multi-step Undo/Redo (⌘Z / ⇧⌘Z),
// refreshes git status, reloads the active diffTab, and clears stale line selections.
//
// Revert/discard actions are refused while the file has unsaved editor edits,
// and discarding a directory (which cannot be snapshotted, so is never undoable)
// first asks for explicit confirmation.
func (a *App) runDiffGitOp(dt *diffTab, relPath string, label string, fn func(ctx context.Context) error) {
	if a.gitRepo == nil {
		return
	}
	relSlash := filepath.ToSlash(relPath)
	if diffOpRewritesWorktree(label) && a.diffTargetIsDir(relSlash) {
		diffDirDiscardConfirm(a, relSlash, func(ok bool) {
			if !ok {
				a.statusMsg = label + a.tr("已取消", " cancelled")
				return
			}
			a.startDiffGitOp(dt, relSlash, label, fn)
		})
		return
	}
	a.startDiffGitOp(dt, relSlash, label, fn)
}

func (a *App) startDiffGitOp(dt *diffTab, relSlash string, label string, fn func(ctx context.Context) error) {
	rewrites := diffOpRewritesWorktree(label)
	if rewrites && a.diffTargetHasUnsavedBuffer(relSlash) {
		a.refuseDiffOp(label+a.tr("未执行", " not run"), a.unsavedDiffTargetMsg())
		return
	}
	if !a.beginDiffOp() {
		a.statusMsg = a.tr("上一个差异操作仍在进行中，请稍候", "Another diff action is still running")
		return
	}
	a.statusMsg = label + "..."
	repo := a.gitRepo
	repoRoot := repo.Root()
	execFn := func() (*diffUndoEntry, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// Only paths CaptureFileState can snapshot faithfully get an undo record.
		var before git.FileStateSnapshot
		canUndo := false
		if relSlash != "" {
			snap, err := repo.CaptureFileState(ctx, relSlash)
			before, canUndo = snap, err == nil
		}
		if err := fn(ctx); err != nil {
			return nil, err
		}
		if !canUndo {
			return nil, nil
		}
		after, err := repo.CaptureFileState(ctx, relSlash)
		if err != nil || after.Equal(before) {
			return nil, nil
		}
		return &diffUndoEntry{
			Seq:       diffUndoSeq.Add(1),
			RelPath:   relSlash,
			Label:     label,
			Before:    before,
			After:     after,
			IndexOnly: !rewrites,
		}, nil
	}
	afterDone := func(undoRec *diffUndoEntry, err error) {
		a.endDiffOp()
		a.finishDiffGitOp(dt, relSlash, label, repoRoot, undoRec, err)
	}

	if a.isHeadless() {
		rec, err := execFn()
		afterDone(rec, err)
		return
	}
	go func() {
		rec, err := execFn()
		if a.winClosed.Load() {
			a.endDiffOp()
			return
		}
		a.postUI(func() {
			afterDone(rec, err)
		})
	}()
}

func (a *App) finishDiffGitOp(dt *diffTab, relSlash, label, repoRoot string, undoRec *diffUndoEntry, err error) {
	if a.gitRepo == nil || a.gitRepo.Root() != repoRoot {
		return
	}
	if err != nil {
		a.statusMsg = label + a.tr("失败: ", " failed: ") + err.Error()
		a.notifyToast(label+a.tr("失败", " failed"), err.Error(), "error")
		return
	}
	if undoRec != nil {
		a.diffUndoStack = withDiffEntry(a.diffUndoStack, *undoRec)
		a.diffRedoStack = nil
	}
	a.statusMsg = label + a.tr("完成", " complete")
	if relSlash != "" {
		invalidateDiffFileLines(repoRoot, relSlash)
		a.syncOpenBufferFromDisk(relSlash)
		if diffOpRewritesWorktree(label) && dt == nil {
			a.optimisticallyRemoveUnstagedPaths(repoRoot, relSlash)
		}
	}
	a.reloadAllMatchingDiffTabs(dt, relSlash)
	a.requestFilesRefresh()
	a.refreshGitStatusOnly()
	if !diffOpRewritesWorktree(label) || relSlash == "" {
		return
	}
	if undoRec == nil {
		a.statusMsg = label + a.tr("完成（无法撤回）", " complete (cannot be undone)")
		return
	}
	a.notifyToast(label+a.tr("完成", " complete"), fmt.Sprintf(a.tr("按 %s 或点击 Diff 栏「撤回」可恢复更改", "Press %s or click Undo in Diff bar to restore"), keymap.DisplayStroke("⌘Z")), "info")
}

// --- IDEA-Style Live-Editable Diff Support (editor.DiffView) ---

func (a *App) diffTabHasStagedEntry(relPath string) bool {
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	if rel == "" {
		return false
	}
	for _, s := range a.gitStatus.Staged {
		if filepath.ToSlash(s.RelPath) == rel {
			return true
		}
	}
	return false
}

func (a *App) ensureEditableDiffState(dt *diffTab) bool {
	if dt == nil || dt.Kind != diffTabFile || dt.Staged || dt.RelPath == "" || a.eng == nil {
		return false
	}
	if dt.Result != nil && (dt.Result.Binary || dt.Result.Status == "D") {
		return false
	}
	abs := filepath.Clean(filepath.Join(a.activeGitRootDir(), filepath.FromSlash(dt.RelPath)))
	if dt.EditDoc == nil || filepath.Clean(dt.EditDoc.AbsPath) != abs {
		if _, err := os.Stat(abs); err != nil {
			return false
		}
		doc, err := a.eng.GetOrOpenDocument(abs)
		if err != nil || doc == nil || doc.Meta().BinaryFile {
			return false
		}
		dt.EditDoc = doc
		dt.EditLastVer = doc.Buffer.Version()
	}
	if dt.EditDoc.Meta().BinaryFile || a.sourceLocked(dt.EditDoc.AbsPath) {
		return false
	}
	if dt.EditDiff == nil {
		oldBuf := newDiffBaseBuffer(dt.RelPath, dt.EditBaseText)
		dt.EditDiff = &editor.DiffState{
			Old:           oldBuf,
			New:           dt.EditDoc.Buffer,
			Editable:      true,
			HunkActions:   true,
			Inline:        editor.DiffInlineWordAlt,
			Indicators:    editor.DiffBars,
			ContextLines:  3,
			ScrollPastEnd: true,
		}
	} else {
		if dt.EditDiff.New != dt.EditDoc.Buffer {
			dt.EditDiff.New = dt.EditDoc.Buffer
		}
		if dt.EditDiff.Old == nil {
			dt.EditDiff.Old = newDiffBaseBuffer(dt.RelPath, dt.EditBaseText)
		}
	}
	return true
}

func newDiffBaseBuffer(relPath, text string) *editor.Buffer {
	buf := editor.NewBuffer(text)
	if lang := engine.EditorLanguageForText(filepath.Base(relPath), text); lang != nil {
		buf.SetLanguage(lang)
	}
	return buf
}

func (a *App) syncEditableDiffTabBase(dt *diffTab, baseText, baseSrc string) {
	if dt == nil || dt.Kind != diffTabFile || dt.Staged {
		return
	}
	dt.EditBaseText = baseText
	dt.EditBaseSource = baseSrc
	dt.EditBaseLoaded = true
	if !a.ensureEditableDiffState(dt) {
		return
	}
	if dt.EditDiff.Old == nil || dt.EditDiff.Old.String() != baseText {
		dt.EditDiff.Old = newDiffBaseBuffer(dt.RelPath, baseText)
	}
}

func (a *App) isDiffTabEditableEligible(dt *diffTab) bool {
	if dt == nil || dt.Kind != diffTabFile || dt.Staged || dt.RelPath == "" || a.eng == nil {
		return false
	}
	if dt.Result != nil && (dt.Result.Binary || dt.Result.Status == "D") {
		return false
	}
	if !dt.EditBaseLoaded {
		return false
	}
	return a.ensureEditableDiffState(dt)
}

// isDiffTabEditableActive reports whether dt is currently rendering the IDEA-style
// live-editable editor.DiffView (not PatchMode, not the zero-diff Undo CTA screen).
func (a *App) isDiffTabEditableActive(dt *diffTab) bool {
	if dt == nil || dt.PatchMode || !a.isDiffTabEditableEligible(dt) {
		return false
	}
	if dt.EditForceShow || dt.EditDoc.Buffer.Modified() || dt.EditDiff.Comparing() {
		return true
	}
	if len(dt.EditDiff.Hunks()) > 0 {
		return true
	}
	if dt.Result != nil && len(dt.Result.Hunks) > 0 {
		return true
	}
	return false
}

func (a *App) saveEditableDiffTabSync(dt *diffTab) error {
	if dt == nil || dt.EditDoc == nil || a.eng == nil {
		return nil
	}
	if err := a.eng.SaveFile(context.Background(), dt.EditDoc.AbsPath); err != nil {
		a.statusMsg = a.tr("保存失败: ", "Save failed: ") + err.Error()
		a.notifyToast(a.tr("保存失败", "Save Failed"), err.Error(), "error")
		return err
	}
	dt.EditLastVer = dt.EditDoc.Buffer.Version()
	if tab, ok := a.tabs[dt.EditDoc.AbsPath]; ok && tab != nil {
		tab.lastVersion = dt.EditLastVer
	}
	a.statusMsg = a.tr("已保存 ", "Saved ") + dt.RelPath
	a.requestFilesRefresh()
	a.refreshGitStatusOnly()
	return nil
}

func (a *App) saveEditableDiffTab(dt *diffTab) {
	if dt == nil || dt.EditDoc == nil || a.eng == nil {
		return
	}
	if a.cfg.FmtOnSave && !a.isHeadless() {
		doc := dt.EditDoc
		eng := a.eng
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), lspFormatTimeout)
			defer cancel()
			_, _ = eng.FormatFile(ctx, doc.AbsPath)
			saveErr := eng.SaveFile(ctx, doc.AbsPath)
			a.postUI(func() {
				if a.eng != eng {
					return
				}
				if saveErr != nil {
					a.statusMsg = a.tr("保存失败: ", "Save failed: ") + saveErr.Error()
					a.notifyToast(a.tr("保存失败", "Save Failed"), saveErr.Error(), "error")
					return
				}
				dt.EditLastVer = doc.Buffer.Version()
				if tab, ok := a.tabs[doc.AbsPath]; ok && tab != nil {
					tab.lastVersion = dt.EditLastVer
				}
				a.statusMsg = a.tr("已格式化并保存 ", "Formatted & saved ") + dt.RelPath
				a.requestFilesRefresh()
				a.refreshGitStatusOnly()
				a.loadGitDiffIntoTab(dt)
			})
		}()
		return
	}
	if err := a.saveEditableDiffTabSync(dt); err == nil {
		a.loadGitDiffIntoTab(dt)
	}
}

func (a *App) configureEditableDiffView(p theme.Palette, dt *diffTab) {
	d := dt.EditDiff
	if d == nil || dt.EditDoc == nil {
		return
	}
	d.Editable = true
	d.HunkActions = true
	d.Wrap = a.cfg.SoftWrap
	d.Layout = editor.DiffLayout(a.diffLayout)
	d.Inline = editor.DiffInlineWordAlt
	d.Indicators = editor.DiffBars
	d.Theme = p.BuildEditorTheme()
	d.Font = a.diffCodeFont()
	tabSize := a.cfg.TabSize
	if tabSize <= 0 {
		tabSize = 4
	}
	if a.eng != nil {
		tabSize = a.editorConfigForTab(nil, dt.EditDoc.AbsPath).EffectiveTabSize(tabSize)
	}
	d.TabSize = tabSize
	d.Bindings = a.editorBindings()
	d.ExpandUnchanged = dt.ExpandedGaps["fold-all"]
	d.RenderHunkActions = func(c *ui.Context, bar ui.Element, ha *editor.DiffHunkActions) {
		bar.Row().Gap(4).AlignItems(ui.Center)
		bar.Children(func() {
			btn := ui.Row(c.Key(fmt.Sprintf("ediff-rev-%d", ha.Index))).Height(20).Padding(0, 7).Gap(4).
				AlignItems(ui.Center).Radius(4).Background(p.PopupBg).BorderWidth(1).BorderColor(p.PopupBorder).
				Cursor(ui.CursorPointer).
				Tooltip(fmt.Sprintf(a.tr("将左侧基准内容还原到此改动块（%s 可撤回）", "Revert hunk to base (%s to undo)"), keymap.DisplayStroke("⌘Z"))).
				Transition(theme.HoverTransition())
			if btn.Hovered() {
				btn.Background(p.Hover).BorderColor(p.Accent.Alpha(0.5))
			}
			btn.Children(func() {
				ui.Text(c, "↩ "+a.tr("还原", "Revert")).FontSize(10.5).Bold().TextColor(p.Text).SingleLine()
			})
			if btn.Clicked() {
				a.revertEditableDiffHunk(dt, ha)
			}
		})
	}
}

// revertEditableDiffHunk reverts one hunk in IDEA-style live-editable diff and
// immediately persists the exact reverted bytes to disk (without reformatting
// unrelated lines) so Git Changes / status updates immediately. Buffer Undo
// stays intact across SaveFile/MarkSaved, and a diffUndoEntry is also recorded
// so ⌘Z / "撤回" works cleanly even after reverting the final hunk.
func (a *App) revertEditableDiffHunk(dt *diffTab, ha *editor.DiffHunkActions) {
	if dt == nil || ha == nil || dt.EditDoc == nil || a.eng == nil {
		return
	}
	beforeBytes := editorBufferBytes(dt.EditDoc.Buffer)
	ha.Revert()
	afterBytes := editorBufferBytes(dt.EditDoc.Buffer)

	if err := a.saveEditableDiffTabSync(dt); err != nil {
		return
	}
	if a.gitRepo != nil && dt.RelPath != "" {
		invalidateDiffFileLines(a.gitRepo.Root(), dt.RelPath)
		if dt.EditDiff != nil && dt.EditDiff.Old != nil && bytes.Equal(afterBytes, []byte(dt.EditDiff.Old.String())) {
			a.optimisticallyRemoveUnstagedPaths(a.gitRepo.Root(), dt.RelPath)
		}
	}
	a.reloadAllMatchingDiffTabs(dt, dt.RelPath)
	if !bytes.Equal(beforeBytes, afterBytes) {
		a.recordEditableDiffRevertUndo(dt.RelPath, beforeBytes, afterBytes)
	}
	a.statusMsg = fmt.Sprintf(a.tr("已还原改动块并保存（按 %s 可撤回）", "Reverted hunk & saved (%s to undo)"),
		keymap.DisplayStroke("⌘Z"))
}

func (a *App) recordEditableDiffRevertUndo(relPath string, beforeBytes, afterBytes []byte) {
	if a.gitRepo == nil || strings.TrimSpace(relPath) == "" {
		return
	}
	relSlash := filepath.ToSlash(relPath)
	repo := a.gitRepo
	label := a.tr("还原改动块", "Revert Hunk")
	beforeCopy := append([]byte(nil), beforeBytes...)
	afterCopy := append([]byte(nil), afterBytes...)
	capture := func() *diffUndoEntry {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		afterSnap, err := repo.CaptureFileState(ctx, relSlash)
		if err != nil || !afterSnap.WorkExists || !bytes.Equal(afterSnap.WorkBytes, afterCopy) {
			return nil
		}
		beforeSnap := afterSnap
		beforeSnap.WorkBytes = beforeCopy
		if beforeSnap.Equal(afterSnap) {
			return nil
		}
		return &diffUndoEntry{
			Seq:       diffUndoSeq.Add(1),
			RelPath:   relSlash,
			Label:     label,
			Before:    beforeSnap,
			After:     afterSnap,
			IndexOnly: false,
		}
	}
	apply := func(rec *diffUndoEntry) {
		if rec == nil || a.gitRepo != repo {
			return
		}
		a.diffUndoStack = withDiffEntry(a.diffUndoStack, *rec)
		a.diffRedoStack = nil
	}
	if a.isHeadless() {
		apply(capture())
		return
	}
	go func() {
		rec := capture()
		if rec == nil {
			return
		}
		a.postUI(func() {
			apply(rec)
		})
	}()
}

// --- Independent Diff Tab View (Single-File, All Changes, Stash) ---

func (a *App) diffTabView(c *ui.Context, p theme.Palette, dt *diffTab) {
	if dt == nil {
		return
	}
	if dt.ExpandedGaps == nil {
		dt.ExpandedGaps = make(map[string]bool)
	}
	if dt.SelectedLines == nil {
		dt.SelectedLines = make(map[string]map[int]bool)
	}

	if dt.Kind == diffTabAllChanges || dt.Kind == diffTabStash || dt.Kind == diffTabCompareRefs || dt.Kind == diffTabCommit {
		a.renderMultiFileDiffTab(c, p, dt)
		return
	}

	// Single-file Diff Tab
	readOnly := dt.Kind == diffTabCommitFile || dt.Kind == diffTabCompare
	res := dt.Result
	editEligible := a.isDiffTabEditableEligible(dt)
	editActive := editEligible && a.isDiffTabEditableActive(dt)

	if editActive {
		a.configureEditableDiffView(p, dt)
		if ver := dt.EditDoc.Buffer.Version(); ver != dt.EditLastVer {
			dt.EditLastVer = ver
			if tab, ok := a.tabs[dt.EditDoc.AbsPath]; ok && tab != nil {
				tab.lastVersion = ver
			}
			a.scheduleLSPSync(dt.EditDoc)
		}
	}

	totalHunks := 0
	if editActive {
		totalHunks = len(dt.EditDiff.Hunks())
		if curH, _ := dt.EditDiff.CurrentHunk(); curH >= 0 && curH < totalHunks {
			dt.FocusHunk = curH
		}
	} else if res != nil {
		totalHunks = len(res.Hunks)
	}
	if dt.FocusHunk >= totalHunks {
		dt.FocusHunk = 0
	}
	if dt.FocusHunk < 0 {
		dt.FocusHunk = 0
	}

	scrollSt := a.diffScrollState(dt.Key)
	allExpanded := dt.ExpandedGaps["fold-all"]

	// Precompute hunk Y anchors only for non-editable Bezier Ribbon rendering.
	inlineMode := a.diffLayout == 1
	var bands []diffRibbonBand
	var totalH float32
	var hunkLayouts []diffHunkPlan
	if !editActive && res != nil && len(res.Hunks) > 0 {
		hunkLayouts, bands, totalH = a.planFileDiffLayout(dt, res, readOnly, inlineMode)
	}

	// Single clean 28px Winc/IDEA Diff Sub-Header
	a.renderDiffSubHeader(c, p, dt, res, totalHunks, bands, scrollSt, allExpanded, editEligible, editActive)

	if dt.Loading && res == nil && !editActive {
		ui.Column(c).Grow(1).Center().Gap(6).Children(func() {
			ui.Text(c, a.tr("正在加载差异...", "Loading diff...")).FontSize(12.5).TextColor(p.TextMuted)
		})
		return
	}
	if dt.Err != "" {
		ui.Column(c).Grow(1).Center().Gap(6).Padding(20).Children(func() {
			ui.Text(c, a.tr("差异加载失败", "Failed to load diff")).FontSize(13.5).Bold().TextColor(p.Error)
			ui.Text(c, dt.Err).FontSize(11.5).TextColor(p.TextMuted)
		})
		return
	}
	if editActive {
		editor.DiffView(c.Key("edit-diff:"+dt.Key), dt.EditDiff).Grow(1).FillWidth().MinHeight(0)
		return
	}
	if res == nil || (len(res.Hunks) == 0 && !res.Binary) {
		ui.Column(c).Grow(1).Center().Gap(10).Children(func() {
			if dt.Kind == diffTabCommitFile {
				if res != nil && res.Status == "R" && res.OldPath != "" && res.OldPath != res.RelPath {
					ui.Text(c, a.tr("纯重命名（内容无变更）", "Pure rename (no content changes)")).FontSize(14).Bold().TextColor(p.Text)
					ui.Text(c, res.OldPath+" → "+res.RelPath).FontSize(12).TextColor(p.TextMuted)
				} else {
					ui.Text(c, a.tr("此提交中该文件无文本差异", "No textual differences in this commit")).FontSize(14).Bold().TextColor(p.Text)
					ui.Textf(c, "%s · %s", dt.CommitShort, dt.RelPath).FontSize(12).TextColor(p.TextMuted)
				}
				return
			}
			ui.Text(c, a.tr("与 HEAD 相比无差异", "No differences from HEAD")).FontSize(14).Bold().TextColor(p.Text)
			ui.Text(c, a.tr("所有更改已提交、暂存或还原，点击左侧 Git 面板的任意文件查看差异。", "No pending changes in this file.")).
				FontSize(12).TextColor(p.TextMuted)
			ui.Row(c).Gap(8).AlignItems(ui.Center).Padding(4, 0, 0, 0).Children(func() {
				if lastUndo, ok := a.latestDiffUndoFor(dt.RelPath); ok {
					lbl := fmt.Sprintf(a.tr("↩ 撤回「%s」(%s)", "↩ Undo %q (%s)"), lastUndo.Label, keymap.DisplayStroke("⌘Z"))
					if wincPillBtn(c, p, "dh-empty-undo:"+dt.Key, lbl, true) {
						a.undoDiffOp(dt)
					}
				}
				if editEligible {
					if wincPillBtn(c, p, "dh-empty-edit:"+dt.Key, a.tr("进入编辑对比", "Open Editable Diff"), false) {
						dt.PatchMode = false
						dt.EditForceShow = true
					}
				}
			})
		})
		return
	}
	if res.Binary {
		ui.Column(c).Grow(1).Center().Gap(6).Children(func() {
			theme.DrawIcon(c, theme.IconFile, 22, p.TextDim)
			ui.Text(c, a.tr("二进制文件 · 无法按行对比差异", "Binary file — text diff unavailable")).FontSize(13).Bold().TextColor(p.Text)
			ui.Text(c, res.RelPath).FontSize(11.5).TextColor(p.TextMuted)
		})
		return
	}

	// Main diff content + Right-Edge 8px Diff Overview Bar
	ui.Row(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
		scrollEl := ui.Scroll(c.Key("diff-scroll:" + dt.Key)).TrackScroll(scrollSt).Grow(1).MinWidth(0).FillHeight()
		visTop, visBottom := diffScrollViewport(scrollEl, scrollSt)
		scrollEl.Children(func() {
			if inlineMode {
				a.renderFileInlineDiff(c, p, dt, res, 0, hunkLayouts, readOnly, visTop, visBottom)
			} else {
				a.renderFileSplitBezierDiff(c, p, dt, res, 0, hunkLayouts, bands, totalH, readOnly, visTop, visBottom)
			}
		})
		a.renderDiffOverviewBar(c, p, "ov:"+dt.Key, bands, totalH, dt.FocusHunk, scrollSt)
	})
}

func resOrEmptyHunks(res *git.FileDiffResult) []git.DiffHunk {
	if res == nil {
		return nil
	}
	return res.Hunks
}

// renderDiffSubHeader renders Winc/IDEA's signature single clean 28px Diff Sub-Header:
// Left pane: 🔒 HEAD · <shortSHA> <relPath> (or 暂存区 / 父提交)
// Right pane: 工作区 (editable, with dirty dot + Save button) + 1/N + +Added −Deleted + crisp icon toolbar.
func (a *App) renderDiffSubHeader(
	c *ui.Context,
	p theme.Palette,
	dt *diffTab,
	res *git.FileDiffResult,
	totalHunks int,
	bands []diffRibbonBand,
	scrollSt *ui.ScrollState,
	allExpanded bool,
	editEligible bool,
	editActive bool,
) {
	targetRepo := a.gitRepo
	rel := dt.RelPath
	if rel == "" && res != nil {
		rel = res.RelPath
	}
	added, deleted := 0, 0
	if editActive && dt.EditDiff != nil {
		added, deleted = dt.EditDiff.Stats()
	} else if res != nil {
		added, deleted = res.Added, res.Deleted
	}
	isCommitFile := dt.Kind == diffTabCommitFile
	isReadOnly := isCommitFile || dt.Kind == diffTabCompare
	isDirty := editActive && dt.EditDoc != nil && dt.EditDoc.Buffer.Modified()
	shortSHA := a.headShortSHA()

	ui.Row(c.Key("diff-subhdr:"+dt.Key)).Height(28).FillWidth().Padding(0, 10).Gap(8).
		AlignItems(ui.Center).Background(p.CardBg).
		BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		// Left half: 🔒 HEAD · <sha> <relPath> (or Parent Commit / Index)
		ui.Row(c).Grow(1).MinWidth(0).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "🔒").FontSize(10.5).TextColor(p.TextDim)
			if isCommitFile {
				leftRefLbl := dt.ParentShort
				if leftRefLbl == "" {
					leftRefLbl = a.tr("初始提交", "Initial")
				}
				ui.Text(c, leftRefLbl).FontSize(11.5).Bold().TextColor(p.Text).FontFeatures("tnum").SingleLine()
				leftPath := dt.OldPath
				if leftPath == "" && res != nil && res.OldPath != "" {
					leftPath = res.OldPath
				}
				if leftPath == "" {
					leftPath = rel
				}
				if leftPath != "" {
					ui.Text(c, leftPath).FontSize(11).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				}
			} else if dt.Kind == diffTabCompare {
				leftName := ""
				if res != nil {
					leftName = res.OldPath
				}
				ui.Text(c, leftName).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			} else {
				if dt.Staged {
					ui.Text(c, "HEAD").FontSize(11.5).Bold().TextColor(p.Text)
				} else if dt.EditBaseSource == "index" && a.diffTabHasStagedEntry(rel) {
					ui.Text(c, a.tr("暂存区", "Index")).FontSize(11.5).Bold().TextColor(p.Text)
				} else {
					ui.Text(c, "HEAD").FontSize(11.5).Bold().TextColor(p.Text)
				}
				if !(!dt.Staged && dt.EditBaseSource == "index" && a.diffTabHasStagedEntry(rel)) && shortSHA != "" && shortSHA != "HEAD" {
					ui.Text(c, "· "+shortSHA).FontSize(11).TextColor(p.TextMuted).FontFeatures("tnum")
				}
				if rel != "" {
					ui.Text(c, rel).FontSize(11).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				}
			}
		})

		// Right half: 工作区 / Commit SHA + hunk index + stats + borderless action icons
		ui.Row(c).Grow(1).MinWidth(0).Gap(6).AlignItems(ui.Center).Children(func() {
			if isCommitFile {
				ui.Text(c, dt.CommitShort).FontSize(11.5).Bold().TextColor(p.Accent).FontFeatures("tnum").SingleLine()
				if dt.CommitSubject != "" {
					ui.Text(c, dt.CommitSubject).FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(dt.CommitSubject)
				} else {
					ui.Box(c).Grow(1)
				}
				if diffMicroTextBtn(c, p, "dh-all-commit:"+dt.Key, a.tr("整次提交", "Full Commit"), false, a.tr("查看此次提交的所有文件差异", "View all changed files in this commit")) {
					a.openCommitDiffTab(dt.CommitSHA, dt.CommitShort, dt.ParentSHA, dt.CommitSubject)
				}
			} else if dt.Kind == diffTabCompare {
				ui.Text(c, filepath.Base(rel)).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			} else {
				rightLabel := a.tr("工作区", "Working Tree")
				if dt.Staged {
					rightLabel = a.tr("暂存区", "Index")
				}
				ui.Text(c, rightLabel).FontSize(11.5).Bold().TextColor(p.Text)
				if editActive {
					if isDirty {
						ui.Box(c).Width(6).Height(6).Radius(3).Background(p.Warning).Shrink(0)
					} else {
						ui.Text(c, a.tr("可编辑", "Editable")).FontSize(10).TextColor(p.TextDim).SingleLine()
					}
				}
				ui.Box(c).Grow(1)
			}

			if totalHunks > 0 {
				ui.Textf(c, "%d/%d", dt.FocusHunk+1, totalHunks).FontSize(11).TextColor(p.TextMuted).FontFeatures("tnum")
			}
			if res != nil || editActive {
				ui.Textf(c, "+%d", added).FontSize(11).Bold().TextColor(p.GitAdd).FontFeatures("tnum")
				ui.Textf(c, "−%d", deleted).FontSize(11).Bold().TextColor(p.Error).FontFeatures("tnum")
			}

			// Save button when right-hand editable buffer has unsaved changes
			if isDirty {
				if diffMicroAccentBtn(c, p, "dh-save:"+dt.Key, a.tr("保存", "Save"), fmt.Sprintf(a.tr("保存修改 (%s)", "Save edits (%s)"), keymap.DisplayStroke("⌘S"))) {
					a.saveEditableDiffTab(dt)
				}
			}

			// Undo / Redo Git diff operations (for PatchMode / staged / zero-diff CTA)
			if !isReadOnly && !editActive {
				if lastUndo, ok := a.latestDiffUndoFor(rel); ok {
					tip := fmt.Sprintf(a.tr("撤回「%s」(%s)", "Undo %q (%s)"), lastUndo.Label, keymap.DisplayStroke("⌘Z"))
					if diffMicroTextBtn(c, p, "dh-undo:"+dt.Key, "↩ "+a.tr("撤回", "Undo"), true, tip) {
						a.undoDiffOp(dt)
					}
				}
				if _, ok := a.latestDiffHistory(a.diffRedoStack, dt); ok {
					if diffMicroTextBtn(c, p, "dh-redo:"+dt.Key, "↪ "+a.tr("重做", "Redo"), false, fmt.Sprintf(a.tr("重做上次撤回的差异操作 (%s)", "Redo last undone diff action (%s)"), keymap.DisplayStroke("⇧⌘Z"))) {
						a.redoDiffOp(dt)
					}
				}
			}

			// Prev / Next File stepper (IDEA-style review across changed files in the same Diff tab!)
			var fileCurIdx, fileTotal int
			var stepDiffFile func(delta int)
			if dt.Kind == diffTabFile && rel != "" {
				var bucket []git.FileStatus
				if dt.Staged {
					bucket = a.gitStatus.Staged
				} else {
					var tracked, untracked []git.FileStatus
					for _, f := range a.gitStatus.Unstaged {
						if f.Code == "U" || f.Code == "?" {
							untracked = append(untracked, f)
						} else {
							tracked = append(tracked, f)
						}
					}
					bucket = append(tracked, untracked...)
				}
				fileCurIdx = -1
				for i, f := range bucket {
					if filepath.ToSlash(f.RelPath) == rel {
						fileCurIdx = i
						break
					}
				}
				if fileCurIdx >= 0 && len(bucket) > 1 {
					fileTotal = len(bucket)
					stagedFlag := dt.Staged
					stepDiffFile = func(delta int) {
						next := (fileCurIdx + delta + len(bucket)) % len(bucket)
						a.openDiffTab(bucket[next].RelPath, stagedFlag)
					}
				}
			} else if isCommitFile && rel != "" && len(a.gitSelectedFiles) > 1 &&
				(a.gitSelectedSHA == dt.CommitShort || a.gitSelectedSHA == dt.CommitSHA) {
				files := a.gitSelectedFiles
				fileCurIdx = -1
				for i, f := range files {
					if filepath.ToSlash(f.RelPath) == rel {
						fileCurIdx = i
						break
					}
				}
				if fileCurIdx >= 0 {
					fileTotal = len(files)
					sha, short, parent, subj := dt.CommitSHA, dt.CommitShort, dt.ParentSHA, dt.CommitSubject
					stepDiffFile = func(delta int) {
						next := (fileCurIdx + delta + len(files)) % len(files)
						nf := files[next]
						a.openCommitFileDiffTab(sha, short, parent, subj, nf.RelPath, nf.OldPath)
					}
				}
			}
			if stepDiffFile != nil && fileTotal > 1 {
				if c.Shortcut(ui.Cmd|ui.Alt, ui.KeyBracketLeft) {
					stepDiffFile(-1)
				} else if c.Shortcut(ui.Cmd|ui.Alt, ui.KeyBracketRight) {
					stepDiffFile(1)
				}
				ui.Row(c.Key("dh-filenav:" + dt.Key)).Gap(2).AlignItems(ui.Center).Shrink(0).Children(func() {
					if diffMicroTextBtn(c, p, "dh-fprev:"+dt.Key, "◀", false, a.tr("上一个变更文件 (⌥⌘[)", "Previous Changed File (⌥⌘[)")) {
						stepDiffFile(-1)
					}
					ui.Textf(c, "%d/%d", fileCurIdx+1, fileTotal).FontSize(10.5).TextColor(p.TextDim).FontFeatures("tnum").SingleLine()
					if diffMicroTextBtn(c, p, "dh-fnext:"+dt.Key, "▶", false, a.tr("下一个变更文件 (⌥⌘])", "Next Changed File (⌥⌘])")) {
						stepDiffFile(1)
					}
				})
			}

			// Pin preview Diff tab if desired (double-clicking a file also opens pinned directly)
			if dt.Key == previewDiffTabKey {
				if diffMicroTextBtn(c, p, "dh-pin:"+dt.Key, a.tr("固定", "Pin"), false, a.tr("固定此差异标签页，避免切文件时复用覆盖", "Pin this diff tab so clicking another file keeps it open")) {
					a.pinPreviewDiffTab(dt)
				}
			}

			// Jump to source file (when not deleted in this commit)
			if rel != "" && a.eng != nil && (res == nil || res.Status != "D") {
				if wincIconBtn(c, p, "dh-open:"+dt.Key, theme.IconOpenExternal, 22, false, false, a.tr("跳转到源文件", "Open source file")) {
					abs := filepath.Clean(filepath.Join(a.activeGitRootDir(), filepath.FromSlash(rel)))
					if _, statErr := os.Stat(abs); statErr == nil {
						a.openFileTab(abs)
					} else {
						a.notifyToast(a.tr("文件在当前工作区不存在", "File Not Found in Working Tree"), rel, "info")
					}
				}
			}

			// Prev / Next hunk
			if totalHunks > 0 {
				if diffMicroTextBtn(c, p, "dh-prev:"+dt.Key, "↑", false, a.tr("上一处改动", "Previous hunk")) {
					dt.FocusHunk = (dt.FocusHunk - 1 + totalHunks) % totalHunks
					if editActive && dt.EditDiff != nil {
						dt.EditDiff.GoToHunk(dt.FocusHunk)
						dt.EditDiff.Focus()
					} else if dt.FocusHunk < len(bands) {
						scrollSt.Y = max(0, bands[dt.FocusHunk].ry0-36)
					}
				}
				if diffMicroTextBtn(c, p, "dh-next:"+dt.Key, "↓", false, a.tr("下一处改动", "Next hunk")) {
					dt.FocusHunk = (dt.FocusHunk + 1) % totalHunks
					if editActive && dt.EditDiff != nil {
						dt.EditDiff.GoToHunk(dt.FocusHunk)
						dt.EditDiff.Focus()
					} else if dt.FocusHunk < len(bands) {
						scrollSt.Y = max(0, bands[dt.FocusHunk].ry0-36)
					}
				}
			}

			// Fold / Expand unchanged lines toggle
			if dt.Kind != diffTabCompare {
				if wincIconBtn(c, p, "dh-fold:"+dt.Key, theme.IconCollapseAll, 22, allExpanded, false, a.tr("展开/折叠未更改代码", "Expand / collapse unchanged lines")) {
					next := !allExpanded
					dt.ExpandedGaps["fold-all"] = next
					if editActive && dt.EditDiff != nil {
						if next {
							dt.EditDiff.ExpandAll()
						} else {
							dt.EditDiff.CollapseAll()
						}
					} else if next && res != nil {
						a.requestDiffFileLinesForTab(dt, res)
					}
				}
			}

			// Mode switch between IDEA Live-Editable Diff and Patch/Line-Checkbox Mode
			if editEligible {
				if dt.PatchMode {
					if diffMicroTextBtn(c, p, "dh-edit-mode:"+dt.Key, a.tr("编辑模式", "Edit"), true, a.tr("切换回 IDEA 可编辑并排对比模式", "Switch to IDEA live-editable diff")) {
						dt.PatchMode = false
					}
				} else {
					if diffMicroTextBtn(c, p, "dh-patch-mode:"+dt.Key, a.tr("逐行勾选", "Lines"), false, a.tr("切换为逐行勾选暂存 / Git Blame 视图", "Switch to line-checkbox staging & Git Blame")) {
						if isDirty {
							_ = a.saveEditableDiffTabSync(dt)
						}
						dt.PatchMode = true
						a.loadGitDiffIntoTab(dt)
					}
				}
			}

			// Ignore Whitespace toggle (persists & reloads diff; applies in Patch/Commit/Staged views)
			if dt.Kind != diffTabCompare && !editActive {
				if diffMicroTextBtn(c, p, "dh-ws:"+dt.Key, "WS", a.cfg.DiffIgnoreWhitespace, a.tr("忽略空白差异 (-w)", "Ignore whitespace (-w)")) {
					a.cfg.DiffIgnoreWhitespace = !a.cfg.DiffIgnoreWhitespace
					a.persistSettings()
					if dt.Key == "__legacy__" {
						a.loadGitDiff(rel, dt.Staged)
					} else {
						a.loadGitDiffIntoTab(dt)
					}
				}
			}

			// Split / Inline toggle (persists a.cfg.DiffStyle!)
			if wincIconBtn(c, p, "dh-split:"+dt.Key, theme.IconSplit, 22, a.diffLayout == 0, false, a.tr("切换并排 / 行内视图", "Toggle Split / Inline view")) {
				if a.diffLayout == 0 {
					a.diffLayout = 1
					a.cfg.DiffStyle = "inline"
				} else {
					a.diffLayout = 0
					a.cfg.DiffStyle = "split"
				}
				a.persistSettings()
			}

			// Blame toggle (working-tree/staged diffs only; switches to PatchMode when enabled from Edit mode)
			if !isReadOnly {
				blameActive := a.cfg.GutterBlame && !editActive
				if diffMicroTextBtn(c, p, "dh-blame:"+dt.Key, "Blame", blameActive, a.tr("在 Diff 左侧显示 Git Blame", "Toggle Git Blame in Diff")) {
					if editActive {
						if isDirty {
							_ = a.saveEditableDiffTabSync(dt)
						}
						dt.PatchMode = true
						a.cfg.GutterBlame = true
						a.persistSettings()
						if rel != "" {
							a.ensureBlameForFile(rel)
						}
						a.loadGitDiffIntoTab(dt)
					} else {
						a.cfg.GutterBlame = !a.cfg.GutterBlame
						a.persistSettings()
						if a.cfg.GutterBlame && rel != "" {
							a.ensureBlameForFile(rel)
						}
					}
				}
			}

			// Refresh
			if dt.Kind != diffTabCompare {
				if wincIconBtn(c, p, "dh-ref:"+dt.Key, theme.IconRefresh, 22, false, false, a.tr("刷新差异", "Refresh diff")) {
					if rel != "" && a.gitRepo != nil && !isCommitFile {
						invalidateDiffFileLines(a.gitRepo.Root(), rel)
					}
					if dt.Key == "__legacy__" {
						a.loadGitDiff(rel, dt.Staged)
					} else {
						a.loadGitDiffIntoTab(dt)
					}
				}
			}

			// Stage / Unstage whole file (working-tree/staged diffs only)
			hasChanges := (res != nil && (len(res.Hunks) > 0 || res.Binary)) || (editActive && (totalHunks > 0 || isDirty))
			if !isReadOnly && rel != "" && hasChanges {
				if dt.Staged {
					if diffMicroTextBtn(c, p, "dh-unstage-file:"+dt.Key, a.tr("取消暂存", "Unstage"), false, a.tr("取消暂存此文件", "Unstage file")) {
						targetRel := rel
						var opTab *diffTab
						if dt.Key != "__legacy__" {
							opTab = dt
						}
						a.runDiffGitOp(opTab, targetRel, a.tr("取消暂存 ", "Unstage ")+filepath.Base(targetRel), func(ctx context.Context) error {
							return targetRepo.UnstageFileExact(ctx, targetRel)
						})
					}
				} else {
					if diffMicroAccentBtn(c, p, "dh-stage-file:"+dt.Key, a.tr("暂存", "Stage"), a.tr("暂存此文件（如有未保存编辑将先自动保存）", "Stage file (auto-saves unsaved edits first)")) {
						if isDirty {
							if err := a.saveEditableDiffTabSync(dt); err != nil {
								return
							}
						}
						targetRel := rel
						var opTab *diffTab
						if dt.Key != "__legacy__" {
							opTab = dt
						}
						a.runDiffGitOp(opTab, targetRel, a.tr("暂存 ", "Stage ")+filepath.Base(targetRel), func(ctx context.Context) error {
							return targetRepo.StageFileExact(ctx, targetRel)
						})
					}
				}
			}
		})
	})
}

// --- Multi-File Diff View (All Changes & Stash) ---

func (a *App) renderMultiFileDiffTab(c *ui.Context, p theme.Palette, dt *diffTab) {
	targetRepo := a.gitRepo
	files := dt.MultiFiles
	totalAdded, totalDeleted, totalHunks := 0, 0, 0
	for i := range files {
		totalAdded += files[i].Added
		totalDeleted += files[i].Deleted
		totalHunks += len(files[i].Hunks)
	}
	readOnly := dt.Kind == diffTabStash || dt.Kind == diffTabCompareRefs || dt.Kind == diffTabCommit
	scrollSt := a.diffScrollState(dt.Key)
	allExpanded := dt.ExpandedGaps["fold-all"]

	// Clean 28px Multi-File Diff Sub-Header
	ui.Row(c.Key("diff-multi-hdr:"+dt.Key)).Height(28).FillWidth().Padding(0, 10).Gap(8).
		AlignItems(ui.Center).Background(p.CardBg).
		BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Row(c).Grow(1).MinWidth(0).Gap(6).AlignItems(ui.Center).Children(func() {
			if dt.Kind == diffTabCommit {
				theme.DrawIcon(c, theme.IconHistory, 12, p.Accent)
				hdr := fmt.Sprintf("%s · %s (%d %s)", a.tr("提交", "Commit"), dt.CommitShort, len(files), a.tr("个文件", "files"))
				if dt.CommitSubject != "" {
					hdr = fmt.Sprintf("%s · %s · %s (%d %s)", a.tr("提交", "Commit"), dt.CommitShort, dt.CommitSubject, len(files), a.tr("个文件", "files"))
				}
				ui.Text(c, hdr).FontSize(11.5).Bold().TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(dt.CommitSubject)
			} else if dt.Kind == diffTabCompareRefs {
				theme.DrawIcon(c, theme.IconDiff, 12, p.Accent)
				ui.Textf(c, "%s · %s ↔ %s (%d %s)", a.tr("分支对比", "Compare"), dt.CompareBase, dt.CompareTarget, len(files), a.tr("个文件", "files")).
					FontSize(11.5).Bold().TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
			} else if dt.Kind == diffTabStash {
				theme.DrawIcon(c, theme.IconStash, 12, p.Accent)
				ui.Textf(c, "%s · %s (%d %s)", a.tr("储藏", "Stash"), dt.StashRef, len(files), a.tr("个文件", "files")).
					FontSize(11.5).Bold().TextColor(p.Text)
			} else if dt.Staged {
				theme.DrawIcon(c, theme.IconDiff, 12, p.GitAdd)
				ui.Textf(c, "%s (%d %s)", a.tr("已暂存更改", "Staged Changes"), len(files), a.tr("个文件", "files")).
					FontSize(11.5).Bold().TextColor(p.Text)
			} else {
				theme.DrawIcon(c, theme.IconDiff, 12, p.Accent)
				ui.Textf(c, "%s (%d %s)", a.tr("所有更改", "All Changes"), len(files), a.tr("个文件", "files")).
					FontSize(11.5).Bold().TextColor(p.Text)
			}
		})

		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			if totalHunks > 0 {
				ui.Textf(c, "%d %s", totalHunks, a.tr("处改动", "hunks")).FontSize(11).TextColor(p.TextMuted).FontFeatures("tnum")
			}
			ui.Textf(c, "+%d", totalAdded).FontSize(11).Bold().TextColor(p.GitAdd).FontFeatures("tnum")
			ui.Textf(c, "−%d", totalDeleted).FontSize(11).Bold().TextColor(p.Error).FontFeatures("tnum")

			if wincIconBtn(c, p, "dm-fold:"+dt.Key, theme.IconCollapseAll, 22, allExpanded, false, a.tr("展开/折叠未更改代码", "Expand / collapse unchanged lines")) {
				next := !allExpanded
				dt.ExpandedGaps["fold-all"] = next
				if next {
					for i := range files {
						a.requestDiffFileLinesForTab(dt, &files[i])
					}
				}
			}
			if dt.Kind != diffTabStash {
				if diffMicroTextBtn(c, p, "dm-ws:"+dt.Key, "WS", a.cfg.DiffIgnoreWhitespace, a.tr("忽略空白差异 (-w)", "Ignore whitespace (-w)")) {
					a.cfg.DiffIgnoreWhitespace = !a.cfg.DiffIgnoreWhitespace
					a.persistSettings()
					a.loadGitDiffIntoTab(dt)
				}
			}
			if wincIconBtn(c, p, "dm-split:"+dt.Key, theme.IconSplit, 22, a.diffLayout == 0, false, a.tr("切换并排 / 行内视图", "Toggle Split / Inline view")) {
				if a.diffLayout == 0 {
					a.diffLayout = 1
					a.cfg.DiffStyle = "inline"
				} else {
					a.diffLayout = 0
					a.cfg.DiffStyle = "split"
				}
				a.persistSettings()
			}
			if last, ok := a.latestDiffHistory(a.diffUndoStack, dt); ok {
				tip := fmt.Sprintf(a.tr("撤回「%s」(%s)", "Undo %q (%s)"), last.Label, keymap.DisplayStroke("⌘Z"))
				if diffMicroTextBtn(c, p, "dm-undo:"+dt.Key, "↩ "+a.tr("撤回", "Undo"), true, tip) {
					a.undoDiffOp(dt)
				}
			}
			if _, ok := a.latestDiffHistory(a.diffRedoStack, dt); ok {
				if diffMicroTextBtn(c, p, "dm-redo:"+dt.Key, "↪ "+a.tr("重做", "Redo"), false, fmt.Sprintf(a.tr("重做 (%s)", "Redo (%s)"), keymap.DisplayStroke("⇧⌘Z"))) {
					a.redoDiffOp(dt)
				}
			}
			if wincIconBtn(c, p, "dm-ref:"+dt.Key, theme.IconRefresh, 22, false, false, a.tr("刷新差异", "Refresh diff")) {
				a.loadGitDiffIntoTab(dt)
			}
			if dt.Kind == diffTabAllChanges && len(files) > 0 {
				if dt.Staged {
					if diffMicroTextBtn(c, p, "dm-unstage-all:"+dt.Key, a.tr("全部取消暂存", "Unstage All"), false, a.tr("取消暂存所有文件", "Unstage all files")) {
						a.runDiffGitOp(dt, "", a.tr("全部取消暂存", "Unstage all"), func(ctx context.Context) error {
							return targetRepo.UnstageAll(ctx)
						})
					}
				} else {
					if diffMicroAccentBtn(c, p, "dm-stage-all:"+dt.Key, a.tr("全部暂存", "Stage All"), a.tr("暂存所有更改", "Stage all changes")) {
						a.runDiffGitOp(dt, "", a.tr("全部暂存", "Stage all"), func(ctx context.Context) error {
							return targetRepo.StageAll(ctx)
						})
					}
				}
			}
		})
	})

	if dt.Loading && len(files) == 0 {
		ui.Column(c).Grow(1).Center().Children(func() {
			ui.Text(c, a.tr("正在加载所有更改...", "Loading all changes...")).FontSize(12.5).TextColor(p.TextMuted)
		})
		return
	}
	if dt.Err != "" {
		ui.Column(c).Grow(1).Center().Gap(6).Padding(20).Children(func() {
			ui.Text(c, a.tr("差异加载失败", "Failed to load diff")).FontSize(13.5).Bold().TextColor(p.Error)
			ui.Text(c, dt.Err).FontSize(11.5).TextColor(p.TextMuted)
		})
		return
	}
	if len(files) == 0 {
		ui.Column(c).Grow(1).Center().Gap(10).Children(func() {
			if dt.Kind == diffTabCommit {
				ui.Text(c, a.tr("此提交无文件差异", "No file differences in this commit")).FontSize(14).Bold().TextColor(p.Text)
				ui.Textf(c, "%s · %s", dt.CommitShort, dt.CommitSubject).FontSize(12).TextColor(p.TextMuted)
			} else if dt.Kind == diffTabCompareRefs {
				ui.Text(c, a.tr("两个分支之间无文件差异", "No differences between branches")).FontSize(14).Bold().TextColor(p.Text)
				ui.Textf(c, "%s ↔ %s", dt.CompareBase, dt.CompareTarget).FontSize(12).TextColor(p.TextMuted)
			} else {
				ui.Text(c, a.tr("工作区干净，暂无更改", "Working tree is clean")).FontSize(14).Bold().TextColor(p.Text)
				ui.Text(c, a.tr("修改任意文件后，此处将统一汇总展示所有文件差异。", "Modified files will appear here as a unified diff stream.")).
					FontSize(12).TextColor(p.TextMuted)
			}
			if last, ok := a.latestDiffHistory(a.diffUndoStack, dt); ok {
				lbl := fmt.Sprintf(a.tr("↩ 撤回「%s」(%s)", "↩ Undo %q (%s)"), last.Label, keymap.DisplayStroke("⌘Z"))
				if wincPillBtn(c, p, "dm-empty-undo:"+dt.Key, lbl, true) {
					a.undoDiffOp(dt)
				}
			}
		})
		return
	}

	// Precompute aggregate layout & overview bands across all files for O(visible) virtualization.
	inlineMode := a.diffLayout == 1
	type fileEntryPlan struct {
		file      *git.FileDiffData
		collapsed bool
		layouts   []diffHunkPlan
		bands     []diffRibbonBand
		y0        float32
		bodyY0    float32
		bodyH     float32
		entryH    float32
	}
	plans := make([]fileEntryPlan, len(files))
	var aggBands []diffRibbonBand
	var aggY float32
	for fi := range files {
		f := &files[fi]
		collapseKey := "collapse-file:" + f.RelPath
		collapsed := dt.ExpandedGaps[collapseKey]
		y0 := aggY
		bodyY0 := y0 + 30 // 30px collapsible file header bar
		ep := fileEntryPlan{file: f, collapsed: collapsed, y0: y0, bodyY0: bodyY0}
		if !collapsed && !f.Binary && len(f.Hunks) > 0 {
			ep.layouts, ep.bands, ep.bodyH = a.planFileDiffLayout(dt, f, readOnly, inlineMode)
			for _, b := range ep.bands {
				aggBands = append(aggBands, diffRibbonBand{
					hunkIdx: b.hunkIdx,
					kind:    b.kind,
					ly0:     bodyY0 + b.ly0,
					ly1:     bodyY0 + b.ly1,
					ry0:     bodyY0 + b.ry0,
					ry1:     bodyY0 + b.ry1,
				})
			}
		} else if !collapsed && f.Binary {
			ep.bodyH = 28
		}
		ep.entryH = 30 + ep.bodyH
		aggY = y0 + ep.entryH
		plans[fi] = ep
	}
	if aggY < 40 {
		aggY = 40
	}

	ui.Row(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
		scrollEl := ui.Scroll(c.Key("diff-mscroll:" + dt.Key)).TrackScroll(scrollSt).Grow(1).MinWidth(0).FillHeight()
		visTop, visBottom := diffScrollViewport(scrollEl, scrollSt)
		scrollEl.Children(func() {
			ui.Column(c).FillWidth().Padding(0, 0, 28, 0).Children(func() {
				var pendingSpacer float32
				flushSpacer := func() {
					if pendingSpacer > 0 {
						ui.Box(c).Height(pendingSpacer).FillWidth()
						pendingSpacer = 0
					}
				}
				for fi := range plans {
					ep := plans[fi]
					if ep.y0+ep.entryH <= visTop || ep.y0 >= visBottom {
						pendingSpacer += ep.entryH
						continue
					}
					flushSpacer()

					f := ep.file
					collapseKey := "collapse-file:" + f.RelPath

					// Collapsible file header bar
					hdr := ui.Row(c.Key(fmt.Sprintf("mf-hdr-%d:%s", fi, f.RelPath))).
						Height(30).FillWidth().Padding(0, 10).Gap(7).AlignItems(ui.Center).
						Background(p.GroupBg).BorderWidth(1, 0, 1, 0).BorderColor(p.Border).
						Cursor(ui.CursorPointer)
					if hdr.Hovered() {
						hdr.Background(p.Hover)
					}
					var actClicked bool
					hdr.Children(func() {
						chev := theme.IconChevD
						if ep.collapsed {
							chev = theme.IconChevR
						}
						theme.DrawIcon(c, chev, 10, p.TextDim)

						statusCode := f.Status
						if statusCode == "" {
							statusCode = "M"
						}
						statusCol := a.treeGitColor(p, statusCode, false)
						ui.Text(c, statusCode).FontSize(10.5).Bold().TextColor(statusCol).Width(12)
						theme.DrawFileIcon(c, filepath.Base(f.RelPath), p)
						dispPath := f.RelPath
						if f.OldPath != "" && f.OldPath != f.RelPath {
							dispPath = f.OldPath + " → " + f.RelPath
						}
						ui.Text(c, dispPath).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(dispPath)
						ui.Textf(c, "+%d", f.Added).FontSize(10.5).Bold().TextColor(p.GitAdd).FontFeatures("tnum")
						ui.Textf(c, "−%d", f.Deleted).FontSize(10.5).Bold().TextColor(p.Error).FontFeatures("tnum")

						if a.eng != nil && f.Status != "D" {
							if wincIconBtn(c, p, fmt.Sprintf("mf-open-%d:%s", fi, f.RelPath), theme.IconOpenExternal, 20, false, false, a.tr("跳转到源文件", "Open source file")) {
								actClicked = true
								abs := filepath.Clean(filepath.Join(a.activeGitRootDir(), filepath.FromSlash(f.RelPath)))
								if _, statErr := os.Stat(abs); statErr == nil {
									a.openFileTab(abs)
								} else {
									a.notifyToast(a.tr("文件在当前工作区不存在", "File Not Found in Working Tree"), f.RelPath, "info")
								}
							}
						}
						if dt.Kind == diffTabAllChanges {
							relCopy := f.RelPath
							if dt.Staged {
								if diffMicroTextBtn(c, p, fmt.Sprintf("mf-unstg-%d:%s", fi, f.RelPath), a.tr("取消暂存", "Unstage"), false, a.tr("取消暂存此文件", "Unstage file")) {
									actClicked = true
									a.runDiffGitOp(dt, relCopy, a.tr("取消暂存 ", "Unstage ")+filepath.Base(relCopy), func(ctx context.Context) error {
										return targetRepo.UnstageFileExact(ctx, relCopy)
									})
								}
							} else {
								if diffMicroAccentBtn(c, p, fmt.Sprintf("mf-stg-%d:%s", fi, f.RelPath), a.tr("暂存", "Stage"), a.tr("暂存此文件", "Stage file")) {
									actClicked = true
									a.runDiffGitOp(dt, relCopy, a.tr("暂存 ", "Stage ")+filepath.Base(relCopy), func(ctx context.Context) error {
										return targetRepo.StageFileExact(ctx, relCopy)
									})
								}
							}
						}
					})
					if hdr.Clicked() && !actClicked {
						dt.ExpandedGaps[collapseKey] = !ep.collapsed
					}

					if ep.collapsed {
						continue
					}
					if f.Binary {
						ui.Row(c).Height(28).FillWidth().Padding(0, 16).AlignItems(ui.Center).Background(p.CardBg).Children(func() {
							ui.Text(c, a.tr("二进制文件 · 无法按行显示文本差异", "Binary file — text diff unavailable")).
								FontSize(11).TextColor(p.TextDim)
						})
						continue
					}
					if len(f.Hunks) == 0 {
						continue
					}
					localVisTop := visTop - ep.bodyY0
					localVisBottom := visBottom - ep.bodyY0
					if ep.bodyH <= localVisTop || 0 >= localVisBottom {
						pendingSpacer += ep.bodyH
						continue
					}
					if inlineMode {
						a.renderFileInlineDiff(c, p, dt, f, fi, ep.layouts, readOnly, localVisTop, localVisBottom)
					} else {
						a.renderFileSplitBezierDiff(c, p, dt, f, fi, ep.layouts, ep.bands, ep.bodyH, readOnly, localVisTop, localVisBottom)
					}
				}
				flushSpacer()
			})
		})
		a.renderDiffOverviewBar(c, p, "ov:"+dt.Key, aggBands, aggY, -1, scrollSt)
	})
}

// --- Shared Pixel-Exact Layout Planner & Split/Inline Renderers ---

type diffRibbonBand struct {
	hunkIdx int
	kind    string
	ly0     float32
	ly1     float32
	ry0     float32
	ry1     float32
}

type diffGapSpec struct {
	key       string
	count     int
	oldFrom   int // 1-based inclusive
	newFrom   int // 1-based inclusive
	expanded  bool
	oldLines  []string // full file lines reference (indexed by oldFrom-1+i)
	newLines  []string // full file lines reference (indexed by newFrom-1+i)
	showLines int
}

type diffHunkPlan struct {
	gapBefore diffGapSpec
	selKey    string
	selCount  int
	selBarH   float32
	leftY0    float32
	leftH     float32
	rightY0   float32
	rightH    float32
	inlineY0  float32
	inlineH   float32
}

func (a *App) planFileDiffLayout(dt *diffTab, res *git.FileDiffResult, readOnly bool, inlineMode bool) ([]diffHunkPlan, []diffRibbonBand, float32) {
	const lh = theme.CodeLineHeight
	const selBarH float32 = 28
	const inlineHdrH float32 = 24

	allExpanded := dt != nil && dt.ExpandedGaps["fold-all"]
	var oldFileLines, newFileLines []string
	var linesLoaded bool
	if dt != nil && len(dt.ExpandedGaps) > 0 {
		oldFileLines, newFileLines, linesLoaded = a.peekDiffFileLinesForTab(dt, res)
	}

	plans := make([]diffHunkPlan, len(res.Hunks))
	bands := make([]diffRibbonBand, 0, len(res.Hunks))
	var lY, rY, inY float32

	for hi, h := range res.Hunks {
		hLeftY0, hRightY0, hInY0 := lY, rY, inY

		curOldStart := h.OldStart - len(h.CtxBefore)
		curNewStart := h.NewStart - len(h.CtxBefore)
		if curOldStart < 1 {
			curOldStart = 1
		}
		if curNewStart < 1 {
			curNewStart = 1
		}

		var gap diffGapSpec
		if hi == 0 {
			gapCount := min(curOldStart-1, curNewStart-1)
			if gapCount > 0 {
				gap = diffGapSpec{
					key:     fmt.Sprintf("gap:%s:0", res.RelPath),
					count:   gapCount,
					oldFrom: 1,
					newFrom: 1,
				}
			}
		} else {
			prevH := res.Hunks[hi-1]
			prevOldEnd := prevH.OldStart + len(prevH.LeftLines) + len(prevH.CtxAfter) - 1
			prevNewEnd := prevH.NewStart + len(prevH.RightLines) + len(prevH.CtxAfter) - 1
			oldGap := curOldStart - prevOldEnd - 1
			newGap := curNewStart - prevNewEnd - 1
			gapCount := min(oldGap, newGap)
			if gapCount > 0 {
				gap = diffGapSpec{
					key:     fmt.Sprintf("gap:%s:%d", res.RelPath, hi),
					count:   gapCount,
					oldFrom: prevOldEnd + 1,
					newFrom: prevNewEnd + 1,
				}
			}
		}

		if gap.count > 0 {
			isExp := allExpanded || (dt != nil && dt.ExpandedGaps[gap.key])
			gap.expanded = isExp
			if isExp && linesLoaded {
				show := min(gap.count, 500) // safety cap for huge files
				gap.showLines = show
				gap.oldLines = gapLineSubslice(oldFileLines, gap.oldFrom, show)
				gap.newLines = gapLineSubslice(newFileLines, gap.newFrom, show)
				// 1 collapse header row + expanded unchanged lines
				gapH := lh + float32(show)*lh
				lY += gapH
				rY += gapH
				inY += gapH
			} else {
				// Collapsed fold bar row (exact 1 row height)
				lY += lh
				rY += lh
				inY += lh
			}
		}

		if !readOnly {
			inY += inlineHdrH
		}

		ctxBeforeH := float32(len(h.CtxBefore)) * lh
		lY += ctxBeforeH
		rY += ctxBeforeH
		inY += ctxBeforeH

		selKey := fmt.Sprintf("%s#%d", res.RelPath, hi)
		selCount := 0
		if !readOnly && dt != nil && dt.SelectedLines != nil {
			for _, v := range dt.SelectedLines[selKey] {
				if v {
					selCount++
				}
			}
		}
		var barH float32
		if selCount > 0 {
			barH = selBarH
			lY += barH
			rY += barH
		}

		ly0, ry0 := lY, rY
		inBandY0 := inY
		if len(h.LeftLines) > 0 {
			lH := float32(len(h.LeftLines)) * lh
			lY += lH
			inY += lH
		} else {
			lY += 2
		}
		if len(h.RightLines) > 0 {
			rH := float32(len(h.RightLines)) * lh
			rY += rH
			inY += rH
		} else {
			rY += 2
		}
		if inlineMode {
			bands = append(bands, diffRibbonBand{
				hunkIdx: hi,
				kind:    h.Kind,
				ly0:     inBandY0,
				ly1:     inY,
				ry0:     inBandY0,
				ry1:     inY,
			})
		} else {
			bands = append(bands, diffRibbonBand{
				hunkIdx: hi,
				kind:    h.Kind,
				ly0:     ly0,
				ly1:     lY,
				ry0:     ry0,
				ry1:     rY,
			})
		}

		ctxAfterH := float32(len(h.CtxAfter)) * lh
		lY += ctxAfterH
		rY += ctxAfterH
		inY += ctxAfterH

		plans[hi] = diffHunkPlan{
			gapBefore: gap,
			selKey:    selKey,
			selCount:  selCount,
			selBarH:   barH,
			leftY0:    hLeftY0,
			leftH:     lY - hLeftY0,
			rightY0:   hRightY0,
			rightH:    rY - hRightY0,
			inlineY0:  hInY0,
			inlineH:   inY - hInY0,
		}
	}

	if inlineMode {
		return plans, bands, inY + 20
	}
	totalH := max(lY, rY) + 24
	return plans, bands, totalH
}

func (a *App) renderFileSplitBezierDiff(
	c *ui.Context,
	p theme.Palette,
	dt *diffTab,
	res *git.FileDiffResult,
	fileIdx int,
	plans []diffHunkPlan,
	bands []diffRibbonBand,
	totalH float32,
	readOnly bool,
	visTop float32,
	visBottom float32,
) {
	targetRepo := a.gitRepo
	const lh = theme.CodeLineHeight
	rel := res.RelPath
	langName, tok := tokenizerForPath(rel)
	oldFileLines, newFileLines, oldFileTokens, newFileTokens, tokensLoaded := a.peekDiffFileTokensForTab(dt, res)
	if !tokensLoaded && a.gitRepo != nil {
		a.requestDiffFileLinesForTab(dt, res)
		oldFileLines, newFileLines, oldFileTokens, newFileTokens, tokensLoaded = a.peekDiffFileTokensForTab(dt, res)
	}
	var hunkFallback *diffHunkFallbackTokens
	if !tokensLoaded {
		hunkFallback = buildDiffHunkFallbackTokens(rel, res)
	}
	tokensForSide := func(isOld bool, lineNum1 int, text string) []editor.Token {
		if tokensLoaded {
			if isOld {
				if t := lookupDiffLineTokens(oldFileLines, oldFileTokens, lineNum1, text); len(t) > 0 {
					return t
				}
			} else {
				if t := lookupDiffLineTokens(newFileLines, newFileTokens, lineNum1, text); len(t) > 0 {
					return t
				}
			}
		}
		if hunkFallback != nil {
			if t := hunkFallback.lookup(isOld, lineNum1, text); len(t) > 0 {
				return t
			}
		}
		return nil
	}
	font := a.diffCodeFont()
	showBlame := a.cfg.GutterBlame
	var blames []git.BlameLine
	if showBlame {
		blames = a.gitBlameByFile[rel]
	}
	blameAt := func(ln int) *git.BlameLine {
		if !showBlame || len(blames) == 0 {
			return nil
		}
		return lookupBlameLine(blames, ln)
	}

	toggleGap := func(g diffGapSpec) {
		if dt == nil {
			return
		}
		next := !g.expanded
		if !next && dt.ExpandedGaps["fold-all"] {
			dt.ExpandedGaps["fold-all"] = false
		}
		dt.ExpandedGaps[g.key] = next
		if next {
			a.requestDiffFileLinesForTab(dt, res)
		}
	}

	toggleLineSel := func(selKey string, lineIdx int) {
		if dt == nil || readOnly {
			return
		}
		if dt.SelectedLines == nil {
			dt.SelectedLines = make(map[string]map[int]bool)
		}
		m := dt.SelectedLines[selKey]
		if m == nil {
			m = make(map[int]bool)
			dt.SelectedLines[selKey] = m
		}
		if m[lineIdx] {
			delete(m, lineIdx)
		} else {
			m[lineIdx] = true
		}
	}

	selectedSorted := func(selKey string) []int {
		if dt == nil || dt.SelectedLines == nil {
			return nil
		}
		var out []int
		for idx, on := range dt.SelectedLines[selKey] {
			if on {
				out = append(out, idx)
			}
		}
		sort.Ints(out)
		return out
	}

	isLineSelected := func(selKey string, lineIdx int) bool {
		if dt == nil || dt.SelectedLines == nil {
			return false
		}
		return dt.SelectedLines[selKey][lineIdx]
	}

	const centerW float32 = 52
	prefix := fmt.Sprintf("f%d:", fileIdx)
	tabKey := "__legacy__"
	if dt != nil && dt.Key != "" {
		tabKey = dt.Key
	}
	charW := font.Size * 0.64
	if charW < 6.5 {
		charW = 7.6
	}
	leftMinW, rightMinW := estimateDiffPaneWidths(res, plans, charW)

	renderSplitGutterRow := func(key string, dl git.DiffLine, kind string, numOnRight, selectable, checked bool, onToggle func()) {
		row := ui.Row(c.Key(key)).Height(theme.CodeLineHeight).FillWidth().AlignItems(ui.Center)
		bg, _ := diffRowColors(kind, checked, p)
		if bg != ui.Transparent {
			row.Background(bg)
		}
		renderChk := func() {
			ui.Row(c).Width(16).Shrink(0).Center().Children(func() {
				if !selectable {
					return
				}
				cb := ui.Row(c.Key(key + ":chk")).Width(13).Height(13).Center().Radius(3).
					BorderWidth(1).Cursor(ui.CursorPointer)
				if checked {
					cb.Background(p.AccentFill).BorderColor(p.Accent)
				} else if cb.Hovered() {
					cb.Background(p.Hover).BorderColor(p.Accent)
				} else {
					cb.BorderColor(p.TextDim.Alpha(0.65))
				}
				cb.Children(func() {
					if checked {
						theme.DrawIcon(c, theme.IconCheck, 8.5, p.OnAccent)
					}
				})
				if cb.Clicked() && onToggle != nil {
					onToggle()
				}
			})
		}
		renderNum := func() {
			ui.Row(c).Width(48).Shrink(0).Padding(0, 4).Justify(ui.End).Children(func() {
				if dl.Num > 0 {
					numCol := p.Gutter
					if kind != "" {
						numCol = p.GutterCur
					}
					ui.Textf(c, "%d", dl.Num).FontSize(10.5).TextColor(numCol).FontFeatures("tnum").SingleLine()
				}
			})
		}
		row.Children(func() {
			if numOnRight {
				renderNum()
				renderChk()
			} else {
				renderChk()
				renderNum()
			}
		})
	}

	renderSplitCodeRow := func(key string, dl git.DiffLine, lineNum1 int, isOld bool, kind string, checked bool, minW float32) {
		row := ui.Row(c.Key(key)).Height(theme.CodeLineHeight).MinWidth(minW).FillWidth().
			Padding(0, 8).AlignItems(ui.Center).Tooltip(dl.Text)
		bg, wordBg := diffRowColors(kind, checked, p)
		if bg != ui.Transparent {
			row.Background(bg)
		}
		if lineNum1 <= 0 {
			lineNum1 = dl.Num
		}
		lineToks := tokensForSide(isOld, lineNum1, dl.Text)
		row.Children(func() {
			if len(lineToks) > 0 {
				renderSyntaxDiffLineTokens(c, p, lineToks, dl.Text, dl.Spans, wordBg, font)
			} else {
				renderSyntaxDiffLineNamed(c, p, langName, tok, dl.Text, dl.Spans, wordBg, font)
			}
		})
	}

	renderSplitBlameRow := func(key string, bl *git.BlameLine, kind string, checked bool) {
		row := ui.Row(c.Key(key)).Height(theme.CodeLineHeight).FillWidth().Padding(0, 6).Gap(4).
			AlignItems(ui.Center).BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Clip()
		bg, _ := diffRowColors(kind, checked, p)
		if bg != ui.Transparent {
			row.Background(bg)
		}
		row.Children(func() {
			if bl != nil {
				ageCol := p.Accent
				if bl.AgeBucket == 1 {
					ageCol = p.GitAdd
				} else if bl.AgeBucket == 2 {
					ageCol = p.TextDim
				}
				ui.Box(c).Width(2).Height(16).Shrink(0).Background(ageCol)
				ui.Text(c, bl.Author).FontSize(10).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				ui.Text(c, bl.TimeAgo).FontSize(10).TextColor(p.TextDim).Shrink(0).SingleLine()
			}
		})
	}

	renderGapGutter := func(vc *diffVirtualCol, key string, g diffGapSpec, isLeft bool) {
		vc.emitBlock(c, lh, func() {
			bar := ui.Row(c.Key(key)).Height(lh).FillWidth().Center().
				Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Cursor(ui.CursorPointer)
			if bar.Hovered() {
				bar.Background(p.Hover)
			}
			bar.Children(func() {
				ui.Text(c, "↕").FontSize(11).TextColor(p.TextDim).SingleLine()
			})
			if bar.Clicked() {
				toggleGap(g)
			}
		})
		if g.expanded && g.showLines > 0 {
			startNum := g.newFrom
			if isLeft {
				startNum = g.oldFrom
			}
			vc.emitRows(c, g.showLines, lh, func(i int) {
				renderSplitGutterRow(fmt.Sprintf("%s-eg-%d", key, i), git.DiffLine{Num: startNum + i}, "", isLeft, false, false, nil)
			})
		}
	}

	renderGapCode := func(vc *diffVirtualCol, key string, g diffGapSpec, isLeft bool, minW float32) {
		vc.emitBlock(c, lh, func() {
			label := fmt.Sprintf("%d %s", g.count, a.tr("行未更改", "unchanged lines"))
			if g.expanded {
				label = a.tr("收起 ", "Collapse ") + label
			}
			bar := ui.Row(c.Key(key)).Height(lh).MinWidth(minW).FillWidth().Padding(0, 10).Gap(6).
				AlignItems(ui.Center).Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Cursor(ui.CursorPointer)
			if bar.Hovered() {
				bar.Background(p.Hover)
			}
			bar.Children(func() {
				ui.Text(c, label).FontSize(10.5).TextColor(p.TextDim).SingleLine()
			})
			if bar.Clicked() {
				toggleGap(g)
			}
		})
		if g.expanded && g.showLines > 0 {
			lines := g.newLines
			startNum := g.newFrom
			if isLeft {
				lines = g.oldLines
				startNum = g.oldFrom
			}
			vc.emitRows(c, g.showLines, lh, func(i int) {
				txt := ""
				if i < len(lines) {
					txt = lines[i]
				}
				renderSplitCodeRow(fmt.Sprintf("%s-ec-%d", key, i), git.DiffLine{Num: startNum + i, Text: txt}, startNum+i, isLeft, "", false, minW)
			})
		}
	}

	renderGapBlame := func(vc *diffVirtualCol, key string, g diffGapSpec) {
		vc.emitBlock(c, lh, func() {
			ui.Box(c.Key(key)).Height(lh).FillWidth().Background(p.GroupBg).
				BorderWidth(0, 1, 1, 0).BorderColor(p.Border)
		})
		if g.expanded && g.showLines > 0 {
			vc.emitRows(c, g.showLines, lh, func(i int) {
				renderSplitBlameRow(fmt.Sprintf("%s-eb-%d", key, i), blameAt(g.oldFrom+i), "", false)
			})
		}
	}

	ui.Row(c.Key(prefix + "split-row")).FillWidth().AlignItems(ui.Start).Children(func() {
		// LEFT PANE (HEAD / Old): optional pinned Blame + horizontally scrollable Code + right-pinned Gutter (all virtualized)!
		ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Start).Children(func() {
			if showBlame {
				ui.Column(c).Width(112).Shrink(0).Children(func() {
					vc := newDiffVirtualCol(visTop, visBottom, 0)
					for hi, h := range res.Hunks {
						pl := plans[hi]
						if pl.leftY0+pl.leftH <= visTop || pl.leftY0 >= visBottom {
							vc.skip(pl.leftH)
							continue
						}
						if pl.gapBefore.count > 0 {
							renderGapBlame(vc, fmt.Sprintf("%slgb-%d", prefix, hi), pl.gapBefore)
						}
						oldCtxStart := max(1, h.OldStart-len(h.CtxBefore))
						vc.emitRows(c, len(h.CtxBefore), lh, func(ci int) {
							renderSplitBlameRow(fmt.Sprintf("%slbb-%d-%d", prefix, hi, ci), blameAt(oldCtxStart+ci), "", false)
						})
						if pl.selCount > 0 {
							vc.emitBlock(c, pl.selBarH, func() {
								ui.Box(c).Height(28).FillWidth().Background(p.Accent.Alpha(0.10)).
									BorderWidth(1, 1, 1, 0).BorderColor(p.Accent.Alpha(0.26))
							})
						}
						if len(h.LeftLines) > 0 {
							leftLines := h.LeftLines
							hKind := h.Kind
							selKey := pl.selKey
							vc.emitRows(c, len(leftLines), lh, func(li int) {
								renderSplitBlameRow(fmt.Sprintf("%slbl-%d-%d", prefix, hi, li), blameAt(leftLines[li].Num), hKind, isLineSelected(selKey, li))
							})
						} else {
							vc.emitBlock(c, 2, func() {
								ui.Box(c).Height(2).FillWidth().Background(p.DiffAddEdge)
							})
						}
						oldAfterStart := h.OldStart + len(h.LeftLines)
						vc.emitRows(c, len(h.CtxAfter), lh, func(ci int) {
							renderSplitBlameRow(fmt.Sprintf("%slba-%d-%d", prefix, hi, ci), blameAt(oldAfterStart+ci), "", false)
						})
					}
					vc.flush(c)
				})
			}

			hxL := ui.ScrollHorizontal(c.Key(tabKey + ":" + prefix + "hx-l")).Grow(1).MinWidth(0)
			leftColW := max(leftMinW, hxL.Bounds().W)
			hxL.Children(func() {
				ui.Column(c).MinWidth(leftColW).Children(func() {
					vc := newDiffVirtualCol(visTop, visBottom, leftColW)
					for hi, h := range res.Hunks {
						pl := plans[hi]
						if pl.leftY0+pl.leftH <= visTop || pl.leftY0 >= visBottom {
							vc.skip(pl.leftH)
							continue
						}
						if pl.gapBefore.count > 0 {
							renderGapCode(vc, fmt.Sprintf("%slgapc-%d", prefix, hi), pl.gapBefore, true, leftColW)
						}
						oldCtxStart := max(1, h.OldStart-len(h.CtxBefore))
						vc.emitRows(c, len(h.CtxBefore), lh, func(ci int) {
							renderSplitCodeRow(fmt.Sprintf("%slcb-%d-%d", prefix, hi, ci), h.CtxBefore[ci], oldCtxStart+ci, true, "", false, leftColW)
						})
						if pl.selCount > 0 {
							hCopy := h
							vc.emitBlock(c, pl.selBarH, func() {
								a.renderDiffSelectionBarLeft(c, p, fmt.Sprintf("%slsel-%d", prefix, hi), dt, pl.selKey, hCopy, pl.selCount, leftColW)
							})
						}
						if len(h.LeftLines) > 0 {
							leftLines := h.LeftLines
							hKind := h.Kind
							selKey := pl.selKey
							oldStart := h.OldStart
							vc.emitRows(c, len(leftLines), lh, func(li int) {
								num := leftLines[li].Num
								if num <= 0 {
									num = oldStart + li
								}
								renderSplitCodeRow(fmt.Sprintf("%sll-%d-%d", prefix, hi, li), leftLines[li], num, true, hKind, isLineSelected(selKey, li), leftColW)
							})
						} else {
							vc.emitBlock(c, 2, func() {
								ui.Box(c).Height(2).MinWidth(leftColW).FillWidth().Background(p.DiffAddEdge)
							})
						}
						oldAfterStart := h.OldStart + len(h.LeftLines)
						vc.emitRows(c, len(h.CtxAfter), lh, func(ci int) {
							renderSplitCodeRow(fmt.Sprintf("%slca-%d-%d", prefix, hi, ci), h.CtxAfter[ci], oldAfterStart+ci, true, "", false, leftColW)
						})
					}
					vc.flush(c)
				})
			})

			ui.Column(c).Width(52).Shrink(0).BorderWidth(0, 0, 0, 1).BorderColor(p.Border.Alpha(0.45)).Children(func() {
				vc := newDiffVirtualCol(visTop, visBottom, 0)
				for hi, h := range res.Hunks {
					pl := plans[hi]
					if pl.leftY0+pl.leftH <= visTop || pl.leftY0 >= visBottom {
						vc.skip(pl.leftH)
						continue
					}
					if pl.gapBefore.count > 0 {
						renderGapGutter(vc, fmt.Sprintf("%slgapg-%d", prefix, hi), pl.gapBefore, true)
					}
					oldCtxStart := max(1, h.OldStart-len(h.CtxBefore))
					vc.emitRows(c, len(h.CtxBefore), lh, func(ci int) {
						dl := h.CtxBefore[ci]
						dl.Num = oldCtxStart + ci
						renderSplitGutterRow(fmt.Sprintf("%slgcb-%d-%d", prefix, hi, ci), dl, "", true, false, false, nil)
					})
					if pl.selCount > 0 {
						vc.emitBlock(c, pl.selBarH, func() {
							ui.Box(c).Height(28).FillWidth().Background(p.Accent.Alpha(0.10)).
								BorderWidth(1, 0, 1, 0).BorderColor(p.Accent.Alpha(0.26))
						})
					}
					if len(h.LeftLines) > 0 {
						leftLines := h.LeftLines
						hKind := h.Kind
						selKey := pl.selKey
						vc.emitRows(c, len(leftLines), lh, func(li int) {
							lineIdx := li
							checked := isLineSelected(selKey, lineIdx)
							renderSplitGutterRow(fmt.Sprintf("%slgl-%d-%d", prefix, hi, li), leftLines[li], hKind, true, !readOnly, checked, func() { toggleLineSel(selKey, lineIdx) })
						})
					} else {
						vc.emitBlock(c, 2, func() {
							ui.Box(c).Height(2).FillWidth().Background(p.DiffAddEdge)
						})
					}
					oldAfterStart := h.OldStart + len(h.LeftLines)
					vc.emitRows(c, len(h.CtxAfter), lh, func(ci int) {
						dl := h.CtxAfter[ci]
						dl.Num = oldAfterStart + ci
						renderSplitGutterRow(fmt.Sprintf("%slgca-%d-%d", prefix, hi, ci), dl, "", true, false, false, nil)
					})
				}
				vc.flush(c)
			})
		})

		// CENTER GPU BEZIER RIBBON (52px wide) + » Revert & □/☑ Stage/Unstage Hunk controls!
		ui.Box(c.Key(prefix+"ribbon")).Width(centerW).Height(totalH).Shrink(0).Background(p.CardBg).
			BorderWidth(0, 1, 0, 1).BorderColor(p.Border).Children(func() {
			visBands := make([]diffRibbonBand, 0, min(len(bands), 32))
			for _, b := range bands {
				if max(b.ly1, b.ry1) < visTop || min(b.ly0, b.ry0) > visBottom {
					continue
				}
				visBands = append(visBands, b)
			}
			canvas := ui.Box(c).Fill()
			canvas.Draw(func(pt *ui.Painter, r ui.Rect) {
				for _, b := range visBands {
					fill, edge := diffKindColors(b.kind, p)
					path := &ui.Path{}
					ly1 := max(b.ly1, b.ly0+2)
					ry1 := max(b.ry1, b.ry0+2)
					path.MoveTo(r.X, r.Y+b.ly0)
					path.CubeTo(r.X+r.W*0.55, r.Y+b.ly0, r.X+r.W*0.45, r.Y+b.ry0, r.X+r.W, r.Y+b.ry0)
					path.LineTo(r.X+r.W, r.Y+ry1)
					path.CubeTo(r.X+r.W*0.45, r.Y+ry1, r.X+r.W*0.55, r.Y+ly1, r.X, r.Y+ly1)
					path.Close()
					pt.FillPath(path, fill)
					pt.StrokePath(path, 1, edge)
				}
			})

			if !readOnly {
				for _, b := range visBands {
					h := res.Hunks[b.hunkIdx]
					hIdx := b.hunkIdx
					cy := (b.ly0+b.ly1+b.ry0+b.ry1)/4 - 9
					if cy < 2 {
						cy = 2
					}
					ui.Row(c.Key(fmt.Sprintf("%sribctrl-%d", prefix, hIdx))).Absolute().Left(5).Top(cy).Gap(4).Children(func() {
						var opTab *diffTab
						if dt != nil && dt.Key != "__legacy__" {
							opTab = dt
						}
						if !res.Staged {
							// » Revert whole hunk button
							revBtn := ui.Row(c.Key(fmt.Sprintf("%srev-%d", prefix, hIdx))).Width(19).Height(19).Center().
								Radius(4).Background(p.PopupBg).BorderWidth(1).BorderColor(p.PopupBorder).
								Cursor(ui.CursorPointer).Label(a.tr("» 还原此块改动", "» Revert hunk"))
							if revBtn.Hovered() {
								revBtn.BorderColor(p.Accent).Background(p.Hover)
							}
							revBtn.Children(func() {
								ui.Text(c, "»").FontSize(11).Bold().TextColor(p.Accent)
							})
							if revBtn.Clicked() {
								hCopy := h
								a.runDiffGitOp(opTab, rel, a.tr("还原改动块", "Revert hunk"), func(ctx context.Context) error {
									return targetRepo.RevertHunk(ctx, rel, hCopy)
								})
							}

							// □/☑ Stage whole hunk button
							stgBtn := ui.Row(c.Key(fmt.Sprintf("%sstgh-%d", prefix, hIdx))).Width(19).Height(19).Center().
								Radius(4).Background(p.PopupBg).BorderWidth(1).BorderColor(p.PopupBorder).
								Cursor(ui.CursorPointer).Label(a.tr("暂存此块改动 (Stage Hunk)", "Stage hunk"))
							if stgBtn.Hovered() {
								stgBtn.BorderColor(p.GitAdd).Background(p.DiffAddBg)
							}
							stgBtn.Children(func() {
								ui.Text(c, "□").FontSize(11).Bold().TextColor(p.GitAdd)
							})
							if stgBtn.Clicked() {
								hCopy := h
								a.runDiffGitOp(opTab, rel, a.tr("暂存改动块", "Stage hunk"), func(ctx context.Context) error {
									return targetRepo.StageHunk(ctx, rel, hCopy)
								})
							}
						} else {
							// ☑ Unstage whole hunk button
							unstgBtn := ui.Row(c.Key(fmt.Sprintf("%sunstgh-%d", prefix, hIdx))).Width(20).Height(19).Center().
								Radius(4).Background(p.DiffAddBg).BorderWidth(1).BorderColor(p.GitAdd.Alpha(0.5)).
								Cursor(ui.CursorPointer).Label(a.tr("取消暂存此块 (Unstage Hunk)", "Unstage hunk"))
							if unstgBtn.Hovered() {
								unstgBtn.BorderColor(p.Error).Background(p.DiffDelBg)
							}
							unstgBtn.Children(func() {
								ui.Text(c, "☑").FontSize(11).Bold().TextColor(p.GitAdd)
							})
							if unstgBtn.Clicked() {
								a.runDiffGitOp(opTab, rel, a.tr("取消暂存改动块", "Unstage hunk"), func(ctx context.Context) error {
									return targetRepo.UnstageHunk(ctx, rel, hIdx)
								})
							}
						}
					})
				}
			}
		})

		// RIGHT PANE (Working Tree / New): left-pinned Gutter + horizontally scrollable Code (both virtualized)!
		ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Start).Children(func() {
			ui.Column(c).Width(52).Shrink(0).BorderWidth(0, 1, 0, 0).BorderColor(p.Border.Alpha(0.45)).Children(func() {
				vc := newDiffVirtualCol(visTop, visBottom, 0)
				for hi, h := range res.Hunks {
					pl := plans[hi]
					if pl.rightY0+pl.rightH <= visTop || pl.rightY0 >= visBottom {
						vc.skip(pl.rightH)
						continue
					}
					if pl.gapBefore.count > 0 {
						renderGapGutter(vc, fmt.Sprintf("%srgapg-%d", prefix, hi), pl.gapBefore, false)
					}
					newCtxStart := max(1, h.NewStart-len(h.CtxBefore))
					vc.emitRows(c, len(h.CtxBefore), lh, func(ci int) {
						dl := h.CtxBefore[ci]
						dl.Num = newCtxStart + ci
						renderSplitGutterRow(fmt.Sprintf("%srgcb-%d-%d", prefix, hi, ci), dl, "", false, false, false, nil)
					})
					if pl.selCount > 0 {
						vc.emitBlock(c, pl.selBarH, func() {
							ui.Box(c).Height(28).FillWidth().Background(p.Accent.Alpha(0.10)).
								BorderWidth(1, 0, 1, 0).BorderColor(p.Accent.Alpha(0.26))
						})
					}
					if len(h.RightLines) > 0 {
						rightLines := h.RightLines
						leftLen := len(h.LeftLines)
						hKind := h.Kind
						selKey := pl.selKey
						vc.emitRows(c, len(rightLines), lh, func(ri int) {
							lineIdx := leftLen + ri
							checked := isLineSelected(selKey, lineIdx)
							renderSplitGutterRow(fmt.Sprintf("%srgl-%d-%d", prefix, hi, ri), rightLines[ri], hKind, false, !readOnly, checked, func() { toggleLineSel(selKey, lineIdx) })
						})
					} else {
						vc.emitBlock(c, 2, func() {
							ui.Box(c).Height(2).FillWidth().Background(p.DiffDelEdge)
						})
					}
					newAfterStart := h.NewStart + len(h.RightLines)
					vc.emitRows(c, len(h.CtxAfter), lh, func(ci int) {
						dl := h.CtxAfter[ci]
						dl.Num = newAfterStart + ci
						renderSplitGutterRow(fmt.Sprintf("%srgca-%d-%d", prefix, hi, ci), dl, "", false, false, false, nil)
					})
				}
				vc.flush(c)
			})

			hxR := ui.ScrollHorizontal(c.Key(tabKey + ":" + prefix + "hx-r")).Grow(1).MinWidth(0)
			rightColW := max(rightMinW, hxR.Bounds().W)
			hxR.Children(func() {
				ui.Column(c).MinWidth(rightColW).Children(func() {
					vc := newDiffVirtualCol(visTop, visBottom, rightColW)
					for hi, h := range res.Hunks {
						pl := plans[hi]
						if pl.rightY0+pl.rightH <= visTop || pl.rightY0 >= visBottom {
							vc.skip(pl.rightH)
							continue
						}
						if pl.gapBefore.count > 0 {
							renderGapCode(vc, fmt.Sprintf("%srgapc-%d", prefix, hi), pl.gapBefore, false, rightColW)
						}
						newCtxStart := max(1, h.NewStart-len(h.CtxBefore))
						vc.emitRows(c, len(h.CtxBefore), lh, func(ci int) {
							renderSplitCodeRow(fmt.Sprintf("%srcb-%d-%d", prefix, hi, ci), h.CtxBefore[ci], newCtxStart+ci, false, "", false, rightColW)
						})
						if pl.selCount > 0 {
							hIdx := hi
							vc.emitBlock(c, pl.selBarH, func() {
								a.renderDiffSelectionBarRight(c, p, fmt.Sprintf("%srsel-%d", prefix, hIdx), dt, rel, hIdx, res.Staged, pl.selKey, pl.selCount, selectedSorted, rightColW)
							})
						}
						if len(h.RightLines) > 0 {
							rightLines := h.RightLines
							leftLen := len(h.LeftLines)
							hKind := h.Kind
							selKey := pl.selKey
							newStart := h.NewStart
							vc.emitRows(c, len(rightLines), lh, func(ri int) {
								lineIdx := leftLen + ri
								num := rightLines[ri].Num
								if num <= 0 {
									num = newStart + ri
								}
								renderSplitCodeRow(fmt.Sprintf("%srl-%d-%d", prefix, hi, ri), rightLines[ri], num, false, hKind, isLineSelected(selKey, lineIdx), rightColW)
							})
						} else {
							vc.emitBlock(c, 2, func() {
								ui.Box(c).Height(2).MinWidth(rightColW).FillWidth().Background(p.DiffDelEdge)
							})
						}
						newAfterStart := h.NewStart + len(h.RightLines)
						vc.emitRows(c, len(h.CtxAfter), lh, func(ci int) {
							renderSplitCodeRow(fmt.Sprintf("%srca-%d-%d", prefix, hi, ci), h.CtxAfter[ci], newAfterStart+ci, false, "", false, rightColW)
						})
					}
					vc.flush(c)
				})
			})
		})
	})
}

type diffVirtualCol struct {
	visTop        float32
	visBottom     float32
	minW          float32
	curY          float32
	pendingSpacer float32
}

func newDiffVirtualCol(visTop, visBottom, minW float32) *diffVirtualCol {
	return &diffVirtualCol{visTop: visTop, visBottom: visBottom, minW: minW}
}

func (vc *diffVirtualCol) flush(c *ui.Context) {
	if vc.pendingSpacer > 0 {
		box := ui.Box(c).Height(vc.pendingSpacer).FillWidth()
		if vc.minW > 0 {
			box.MinWidth(vc.minW)
		}
		vc.pendingSpacer = 0
	}
}

func (vc *diffVirtualCol) skip(h float32) {
	if h <= 0 {
		return
	}
	vc.pendingSpacer += h
	vc.curY += h
}

func (vc *diffVirtualCol) emitBlock(c *ui.Context, h float32, draw func()) {
	if h <= 0 {
		return
	}
	if vc.curY+h <= vc.visTop || vc.curY >= vc.visBottom {
		vc.pendingSpacer += h
		vc.curY += h
		return
	}
	vc.flush(c)
	draw()
	vc.curY += h
}

func (vc *diffVirtualCol) emitRows(c *ui.Context, count int, rowH float32, draw func(idx int)) {
	if count <= 0 || rowH <= 0 {
		return
	}
	blockH := float32(count) * rowH
	s, e := visibleRowRange(vc.curY, rowH, count, vc.visTop, vc.visBottom)
	if s >= e {
		vc.pendingSpacer += blockH
		vc.curY += blockH
		return
	}
	if s > 0 {
		vc.pendingSpacer += float32(s) * rowH
	}
	vc.flush(c)
	for i := s; i < e; i++ {
		draw(i)
	}
	if e < count {
		vc.pendingSpacer += float32(count-e) * rowH
	}
	vc.curY += blockH
}

func gapLineSubslice(lines []string, start1, count int) []string {
	if count <= 0 || len(lines) == 0 {
		return nil
	}
	start := start1 - 1
	if start < 0 {
		start = 0
	}
	if start >= len(lines) {
		return nil
	}
	end := min(len(lines), start+count)
	return lines[start:end]
}

func diffRowColors(kind string, checked bool, p theme.Palette) (bg, wordBg ui.Color) {
	switch kind {
	case "mod":
		bg, wordBg = p.DiffModBg, p.DiffModWord
	case "add":
		bg, wordBg = p.DiffAddBg, p.DiffAddWord
	case "del":
		bg, wordBg = p.DiffDelBg, p.DiffDelWord
	}
	if checked {
		bg = p.Accent.Alpha(0.18)
	}
	return bg, wordBg
}

func estimateDiffPaneWidths(res *git.FileDiffResult, plans []diffHunkPlan, charW float32) (leftW, rightW float32) {
	leftW, rightW = 360, 360
	measure := func(dst *float32, lines []git.DiffLine) {
		if len(lines) == 0 {
			return
		}
		texts := make([]string, len(lines))
		for i, l := range lines {
			texts[i] = l.Text
		}
		if w := estimateCodeWidth(texts, charW) + 24; w > *dst {
			*dst = w
		}
	}
	measureRaw := func(dst *float32, lines []string) {
		if len(lines) == 0 {
			return
		}
		if w := estimateCodeWidth(lines, charW) + 24; w > *dst {
			*dst = w
		}
	}
	for hi, h := range res.Hunks {
		if hi < len(plans) && plans[hi].gapBefore.expanded {
			measureRaw(&leftW, plans[hi].gapBefore.oldLines)
			measureRaw(&rightW, plans[hi].gapBefore.newLines)
		}
		measure(&leftW, h.CtxBefore)
		measure(&leftW, h.LeftLines)
		measure(&leftW, h.CtxAfter)
		measure(&rightW, h.CtxBefore)
		measure(&rightW, h.RightLines)
		measure(&rightW, h.CtxAfter)
	}
	return leftW, rightW
}

func (a *App) renderDiffSelectionBarLeft(c *ui.Context, p theme.Palette, key string, dt *diffTab, selKey string, h git.DiffHunk, selCount int, minW float32) {
	ui.Row(c.Key(key)).Height(28).MinWidth(minW).FillWidth().Padding(0, 10).Gap(6).AlignItems(ui.Center).
		Background(p.Accent.Alpha(0.10)).BorderWidth(1, 0, 1, 0).BorderColor(p.Accent.Alpha(0.26)).Children(func() {
		ui.Textf(c, a.tr("已选 %d 行", "%d selected"), selCount).FontSize(11).Bold().TextColor(p.Accent).FontFeatures("tnum").SingleLine()
		total := len(h.LeftLines) + len(h.RightLines)
		if selCount < total {
			if diffMicroTextBtn(c, p, key+"-all", a.tr("全选此块", "Select hunk"), false, "") {
				if dt.SelectedLines[selKey] == nil {
					dt.SelectedLines[selKey] = make(map[int]bool, total)
				}
				for i := 0; i < total; i++ {
					dt.SelectedLines[selKey][i] = true
				}
			}
		}
		if diffMicroTextBtn(c, p, key+"-clr", a.tr("清除", "Clear"), false, "") {
			delete(dt.SelectedLines, selKey)
		}
		ui.Box(c).Grow(1)
	})
}

func (a *App) renderDiffSelectionBarRight(
	c *ui.Context,
	p theme.Palette,
	key string,
	dt *diffTab,
	rel string,
	hunkIdx int,
	staged bool,
	selKey string,
	selCount int,
	selectedSorted func(string) []int,
	minW float32,
) {
	targetRepo := a.gitRepo
	var opTab *diffTab
	if dt != nil && dt.Key != "__legacy__" {
		opTab = dt
	}
	ui.Row(c.Key(key)).Height(28).MinWidth(minW).FillWidth().Padding(0, 10).Gap(6).AlignItems(ui.Center).
		Background(p.Accent.Alpha(0.10)).BorderWidth(1, 0, 1, 0).BorderColor(p.Accent.Alpha(0.26)).Children(func() {
		if staged {
			if diffMicroAccentBtn(c, p, key+"-unstg", fmt.Sprintf("%s (%d)", a.tr("取消暂存选中", "Unstage Selected"), selCount), "") {
				idxs := selectedSorted(selKey)
				a.runDiffGitOp(opTab, rel, a.tr("取消暂存选中行", "Unstage selected lines"), func(ctx context.Context) error {
					return targetRepo.UnstageLines(ctx, rel, hunkIdx, idxs)
				})
			}
		} else {
			if diffMicroAccentBtn(c, p, key+"-stg", fmt.Sprintf("%s (%d)", a.tr("暂存选中", "Stage Selected"), selCount), "") {
				idxs := selectedSorted(selKey)
				a.runDiffGitOp(opTab, rel, a.tr("暂存选中行", "Stage selected lines"), func(ctx context.Context) error {
					return targetRepo.StageLines(ctx, rel, hunkIdx, idxs)
				})
			}
			if diffMicroDangerBtn(c, p, key+"-rev", a.tr("回退选中", "Revert Selected")) {
				idxs := selectedSorted(selKey)
				a.runDiffGitOp(opTab, rel, a.tr("回退选中行", "Revert selected lines"), func(ctx context.Context) error {
					return targetRepo.RevertLines(ctx, rel, hunkIdx, idxs)
				})
			}
		}
		ui.Box(c).Grow(1)
	})
}

// renderFileInlineDiff renders syntax-highlighted inline (unified) diff with expandable gaps
// and line-level & hunk-level staging/revert controls, virtualized per hunk and per line.
func (a *App) renderFileInlineDiff(
	c *ui.Context,
	p theme.Palette,
	dt *diffTab,
	res *git.FileDiffResult,
	fileIdx int,
	plans []diffHunkPlan,
	readOnly bool,
	visTop float32,
	visBottom float32,
) {
	targetRepo := a.gitRepo
	const lh = theme.CodeLineHeight
	const inlineHdrH float32 = 24
	rel := res.RelPath
	langName, tok := tokenizerForPath(rel)
	oldFileLines, newFileLines, oldFileTokens, newFileTokens, tokensLoaded := a.peekDiffFileTokensForTab(dt, res)
	if !tokensLoaded && a.gitRepo != nil {
		a.requestDiffFileLinesForTab(dt, res)
		oldFileLines, newFileLines, oldFileTokens, newFileTokens, tokensLoaded = a.peekDiffFileTokensForTab(dt, res)
	}
	var hunkFallback *diffHunkFallbackTokens
	if !tokensLoaded {
		hunkFallback = buildDiffHunkFallbackTokens(rel, res)
	}
	tokensForInline := func(isOld bool, lineNum1 int, text string) []editor.Token {
		if tokensLoaded {
			if isOld {
				if t := lookupDiffLineTokens(oldFileLines, oldFileTokens, lineNum1, text); len(t) > 0 {
					return t
				}
			} else {
				if t := lookupDiffLineTokens(newFileLines, newFileTokens, lineNum1, text); len(t) > 0 {
					return t
				}
			}
		}
		if hunkFallback != nil {
			if t := hunkFallback.lookup(isOld, lineNum1, text); len(t) > 0 {
				return t
			}
		}
		return nil
	}
	font := a.diffCodeFont()
	prefix := fmt.Sprintf("uf%d:", fileIdx)

	toggleGap := func(g diffGapSpec) {
		if dt == nil {
			return
		}
		next := !g.expanded
		if !next && dt.ExpandedGaps["fold-all"] {
			dt.ExpandedGaps["fold-all"] = false
		}
		dt.ExpandedGaps[g.key] = next
		if next {
			a.requestDiffFileLinesForTab(dt, res)
		}
	}
	toggleLineSel := func(selKey string, lineIdx int) {
		if dt == nil || readOnly {
			return
		}
		if dt.SelectedLines == nil {
			dt.SelectedLines = make(map[string]map[int]bool)
		}
		m := dt.SelectedLines[selKey]
		if m == nil {
			m = make(map[int]bool)
			dt.SelectedLines[selKey] = m
		}
		if m[lineIdx] {
			delete(m, lineIdx)
		} else {
			m[lineIdx] = true
		}
	}
	selectedSorted := func(selKey string) []int {
		if dt == nil || dt.SelectedLines == nil {
			return nil
		}
		var out []int
		for idx, on := range dt.SelectedLines[selKey] {
			if on {
				out = append(out, idx)
			}
		}
		sort.Ints(out)
		return out
	}

	var opTab *diffTab
	if dt != nil && dt.Key != "__legacy__" {
		opTab = dt
	}
	tabKey := "__legacy__"
	if dt != nil && dt.Key != "" {
		tabKey = dt.Key
	}
	charW := font.Size * 0.64
	if charW < 6.5 {
		charW = 7.6
	}

	renderInlineGutter := func(key string, dl git.DiffLine, kind string, selectable, checked bool, onToggle func()) {
		row := ui.Row(c.Key(key)).Height(theme.CodeLineHeight).FillWidth().AlignItems(ui.Center)
		bg, _ := diffRowColors(kind, checked, p)
		if bg != ui.Transparent {
			row.Background(bg)
		}
		row.Children(func() {
			ui.Row(c).Width(16).Shrink(0).Center().Children(func() {
				if !selectable {
					return
				}
				cb := ui.Row(c.Key(key + ":chk")).Width(13).Height(13).Center().Radius(3).
					BorderWidth(1).Cursor(ui.CursorPointer)
				if checked {
					cb.Background(p.AccentFill).BorderColor(p.Accent)
				} else if cb.Hovered() {
					cb.Background(p.Hover).BorderColor(p.Accent)
				} else {
					cb.BorderColor(p.TextDim.Alpha(0.65))
				}
				cb.Children(func() {
					if checked {
						theme.DrawIcon(c, theme.IconCheck, 8.5, p.OnAccent)
					}
				})
				if cb.Clicked() && onToggle != nil {
					onToggle()
				}
			})
			ui.Row(c).Width(48).Shrink(0).Padding(0, 4).Justify(ui.End).Children(func() {
				if dl.Num > 0 {
					numCol := p.Gutter
					if kind != "" {
						numCol = p.GutterCur
					}
					ui.Textf(c, "%d", dl.Num).FontSize(10.5).TextColor(numCol).FontFeatures("tnum").SingleLine()
				}
			})
		})
	}

	renderInlineCode := func(key string, dl git.DiffLine, lineNum1 int, isOld bool, kind string, checked bool, minW float32) {
		row := ui.Row(c.Key(key)).Height(theme.CodeLineHeight).MinWidth(minW).FillWidth().
			Padding(0, 8).AlignItems(ui.Center).Tooltip(dl.Text)
		bg, wordBg := diffRowColors(kind, checked, p)
		if bg != ui.Transparent {
			row.Background(bg)
		}
		if lineNum1 <= 0 {
			lineNum1 = dl.Num
		}
		lineToks := tokensForInline(isOld, lineNum1, dl.Text)
		row.Children(func() {
			if len(lineToks) > 0 {
				renderSyntaxDiffLineTokens(c, p, lineToks, dl.Text, dl.Spans, wordBg, font)
			} else {
				renderSyntaxDiffLineNamed(c, p, langName, tok, dl.Text, dl.Spans, wordBg, font)
			}
		})
	}

	ui.Column(c.Key(prefix+"col")).FillWidth().Padding(0, 0, 20, 0).Children(func() {
		vc := newDiffVirtualCol(visTop, visBottom, 0)

		for hi, h := range res.Hunks {
			pl := plans[hi]
			if pl.inlineY0+pl.inlineH <= visTop || pl.inlineY0 >= visBottom {
				vc.skip(pl.inlineH)
				continue
			}
			if pl.gapBefore.count > 0 {
				g := pl.gapBefore
				vc.emitBlock(c, lh, func() {
					label := fmt.Sprintf("%d %s", g.count, a.tr("行未更改", "unchanged lines"))
					if g.expanded {
						label = a.tr("收起 ", "Collapse ") + label
					}
					bar := ui.Row(c.Key(fmt.Sprintf("%sgap-%d", prefix, hi))).
						Height(lh).FillWidth().Padding(0, 10).Gap(6).AlignItems(ui.Center).
						Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).
						Cursor(ui.CursorPointer)
					if bar.Hovered() {
						bar.Background(p.Hover)
					}
					bar.Children(func() {
						ui.Text(c, "↕").FontSize(11).TextColor(p.TextDim).SingleLine()
						ui.Text(c, label).FontSize(10.5).TextColor(p.TextDim).Grow(1).SingleLine()
					})
					if bar.Clicked() {
						toggleGap(g)
					}
				})
				if g.expanded && g.showLines > 0 {
					gapBodyY0 := vc.curY
					gapBodyH := float32(g.showLines) * lh
					vc.emitBlock(c, gapBodyH, func() {
						gapTop := visTop - gapBodyY0
						gapBottom := visBottom - gapBodyY0
						gapMinW := estimateCodeWidth(g.newLines, charW) + 24
						ui.Row(c).FillWidth().AlignItems(ui.Start).Children(func() {
							ui.Column(c).Width(52).Shrink(0).BorderWidth(0, 1, 0, 0).BorderColor(p.Border.Alpha(0.45)).Children(func() {
								gvc := newDiffVirtualCol(gapTop, gapBottom, 0)
								gvc.emitRows(c, g.showLines, lh, func(i int) {
									renderInlineGutter(fmt.Sprintf("%sgapg-%d-%d", prefix, hi, i), git.DiffLine{Num: g.newFrom + i}, "", false, false, nil)
								})
								gvc.flush(c)
							})
							hxG := ui.ScrollHorizontal(c.Key(fmt.Sprintf("%s:%sgaphx-%d", tabKey, prefix, hi))).Grow(1).MinWidth(0)
							gapColW := max(gapMinW, hxG.Bounds().W)
							hxG.Children(func() {
								ui.Column(c).MinWidth(gapColW).Children(func() {
									cvc := newDiffVirtualCol(gapTop, gapBottom, gapColW)
									cvc.emitRows(c, g.showLines, lh, func(i int) {
										txt := ""
										if i < len(g.newLines) {
											txt = g.newLines[i]
										}
										renderInlineCode(fmt.Sprintf("%sgapc-%d-%d", prefix, hi, i), git.DiffLine{Num: g.newFrom + i, Text: txt}, g.newFrom+i, false, "", false, gapColW)
									})
									cvc.flush(c)
								})
							})
						})
					})
				}
			}
			// Compact inline hunk header with hunk-level actions
			if !readOnly {
				hCopy := h
				hIdx := hi
				vc.emitBlock(c, inlineHdrH, func() {
					ui.Row(c.Key(fmt.Sprintf("%shhdr-%d", prefix, hIdx))).Height(inlineHdrH).FillWidth().
						Padding(0, 10).Gap(6).AlignItems(ui.Center).Background(p.GroupBg).
						BorderWidth(1, 0, 1, 0).BorderColor(p.Border).Children(func() {
						hdrTxt := hCopy.Header
						if hdrTxt == "" {
							hdrTxt = fmt.Sprintf("@@ -%d,%d +%d,%d @@", hCopy.OldStart, hCopy.OldCount, hCopy.NewStart, hCopy.NewCount)
						}
						ui.Text(c, hdrTxt).FontSize(10.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if pl.selCount > 0 {
							if res.Staged {
								if diffMicroAccentBtn(c, p, fmt.Sprintf("%sustgsel-%d", prefix, hIdx), fmt.Sprintf("%s (%d)", a.tr("取消暂存选中", "Unstage Selected"), pl.selCount), "") {
									idxs := selectedSorted(pl.selKey)
									a.runDiffGitOp(opTab, rel, a.tr("取消暂存选中行", "Unstage selected lines"), func(ctx context.Context) error {
										return targetRepo.UnstageLines(ctx, rel, hIdx, idxs)
									})
								}
							} else {
								if diffMicroAccentBtn(c, p, fmt.Sprintf("%sstgsel-%d", prefix, hIdx), fmt.Sprintf("%s (%d)", a.tr("暂存选中", "Stage Selected"), pl.selCount), "") {
									idxs := selectedSorted(pl.selKey)
									a.runDiffGitOp(opTab, rel, a.tr("暂存选中行", "Stage selected lines"), func(ctx context.Context) error {
										return targetRepo.StageLines(ctx, rel, hIdx, idxs)
									})
								}
								if diffMicroDangerBtn(c, p, fmt.Sprintf("%srevsel-%d", prefix, hIdx), a.tr("回退选中", "Revert Selected")) {
									idxs := selectedSorted(pl.selKey)
									a.runDiffGitOp(opTab, rel, a.tr("回退选中行", "Revert selected lines"), func(ctx context.Context) error {
										return targetRepo.RevertLines(ctx, rel, hIdx, idxs)
									})
								}
							}
						}
						if res.Staged {
							if diffMicroTextBtn(c, p, fmt.Sprintf("%suh-%d", prefix, hIdx), a.tr("取消暂存块", "Unstage Hunk"), false, "") {
								a.runDiffGitOp(opTab, rel, a.tr("取消暂存改动块", "Unstage hunk"), func(ctx context.Context) error {
									return targetRepo.UnstageHunk(ctx, rel, hIdx)
								})
							}
						} else {
							if diffMicroTextBtn(c, p, fmt.Sprintf("%srh-%d", prefix, hIdx), "» "+a.tr("还原块", "Revert"), false, "") {
								a.runDiffGitOp(opTab, rel, a.tr("还原改动块", "Revert hunk"), func(ctx context.Context) error {
									return targetRepo.RevertHunk(ctx, rel, hCopy)
								})
							}
							if diffMicroTextBtn(c, p, fmt.Sprintf("%ssh-%d", prefix, hIdx), "+ "+a.tr("暂存块", "Stage"), false, "") {
								a.runDiffGitOp(opTab, rel, a.tr("暂存改动块", "Stage hunk"), func(ctx context.Context) error {
									return targetRepo.StageHunk(ctx, rel, hCopy)
								})
							}
						}
					})
				})
			}

			bodyLines := len(h.CtxBefore) + len(h.LeftLines) + len(h.RightLines) + len(h.CtxAfter)
			if bodyLines > 0 {
				bodyY0 := vc.curY
				bodyH := float32(bodyLines) * lh
				hCopy := h
				hIdx := hi
				selKey := pl.selKey
				vc.emitBlock(c, bodyH, func() {
					localTop := visTop - bodyY0
					localBottom := visBottom - bodyY0
					hunkMinW := estimateHunkInlineWidth(hCopy, charW)
					ui.Row(c).FillWidth().AlignItems(ui.Start).Children(func() {
						ui.Column(c).Width(52).Shrink(0).BorderWidth(0, 1, 0, 0).BorderColor(p.Border.Alpha(0.45)).Children(func() {
							gvc := newDiffVirtualCol(localTop, localBottom, 0)
							gvc.emitRows(c, len(hCopy.CtxBefore), lh, func(ci int) {
								renderInlineGutter(fmt.Sprintf("%sugcb-%d-%d", prefix, hIdx, ci), hCopy.CtxBefore[ci], "", false, false, nil)
							})
							gvc.emitRows(c, len(hCopy.LeftLines), lh, func(li int) {
								lineIdx := li
								checked := dt != nil && dt.SelectedLines != nil && dt.SelectedLines[selKey][lineIdx]
								renderInlineGutter(fmt.Sprintf("%sugl-%d-%d", prefix, hIdx, li), hCopy.LeftLines[li], "del", !readOnly, checked, func() { toggleLineSel(selKey, lineIdx) })
							})
							leftLen := len(hCopy.LeftLines)
							gvc.emitRows(c, len(hCopy.RightLines), lh, func(ri int) {
								lineIdx := leftLen + ri
								checked := dt != nil && dt.SelectedLines != nil && dt.SelectedLines[selKey][lineIdx]
								renderInlineGutter(fmt.Sprintf("%sugr-%d-%d", prefix, hIdx, ri), hCopy.RightLines[ri], "add", !readOnly, checked, func() { toggleLineSel(selKey, lineIdx) })
							})
							gvc.emitRows(c, len(hCopy.CtxAfter), lh, func(ci int) {
								renderInlineGutter(fmt.Sprintf("%sugca-%d-%d", prefix, hIdx, ci), hCopy.CtxAfter[ci], "", false, false, nil)
							})
							gvc.flush(c)
						})

						hxU := ui.ScrollHorizontal(c.Key(fmt.Sprintf("%s:%shx-%d", tabKey, prefix, hIdx))).Grow(1).MinWidth(0)
						hunkColW := max(hunkMinW, hxU.Bounds().W)
						hxU.Children(func() {
							ui.Column(c).MinWidth(hunkColW).Children(func() {
								cvc := newDiffVirtualCol(localTop, localBottom, hunkColW)
								newCtxStart := max(1, hCopy.NewStart-len(hCopy.CtxBefore))
								cvc.emitRows(c, len(hCopy.CtxBefore), lh, func(ci int) {
									renderInlineCode(fmt.Sprintf("%sucb-%d-%d", prefix, hIdx, ci), hCopy.CtxBefore[ci], newCtxStart+ci, false, "", false, hunkColW)
								})
								cvc.emitRows(c, len(hCopy.LeftLines), lh, func(li int) {
									checked := dt != nil && dt.SelectedLines != nil && dt.SelectedLines[selKey][li]
									num := hCopy.LeftLines[li].Num
									if num <= 0 {
										num = hCopy.OldStart + li
									}
									renderInlineCode(fmt.Sprintf("%sul-%d-%d", prefix, hIdx, li), hCopy.LeftLines[li], num, true, "del", checked, hunkColW)
								})
								leftLen := len(hCopy.LeftLines)
								cvc.emitRows(c, len(hCopy.RightLines), lh, func(ri int) {
									lineIdx := leftLen + ri
									checked := dt != nil && dt.SelectedLines != nil && dt.SelectedLines[selKey][lineIdx]
									num := hCopy.RightLines[ri].Num
									if num <= 0 {
										num = hCopy.NewStart + ri
									}
									renderInlineCode(fmt.Sprintf("%sur-%d-%d", prefix, hIdx, ri), hCopy.RightLines[ri], num, false, "add", checked, hunkColW)
								})
								newAfterStart := hCopy.NewStart + len(hCopy.RightLines)
								cvc.emitRows(c, len(hCopy.CtxAfter), lh, func(ci int) {
									renderInlineCode(fmt.Sprintf("%suca-%d-%d", prefix, hIdx, ci), hCopy.CtxAfter[ci], newAfterStart+ci, false, "", false, hunkColW)
								})
								cvc.flush(c)
							})
						})
					})
				})
			}
		}
		vc.flush(c)
	})
}

func estimateHunkInlineWidth(h git.DiffHunk, charW float32) float32 {
	texts := make([]string, 0, len(h.CtxBefore)+len(h.LeftLines)+len(h.RightLines)+len(h.CtxAfter))
	for _, l := range h.CtxBefore {
		texts = append(texts, l.Text)
	}
	for _, l := range h.LeftLines {
		texts = append(texts, l.Text)
	}
	for _, l := range h.RightLines {
		texts = append(texts, l.Text)
	}
	for _, l := range h.CtxAfter {
		texts = append(texts, l.Text)
	}
	return estimateCodeWidth(texts, charW) + 24
}

// renderDiffOverviewBar paints Winc's 8px vertical Diff Overview Bar docked to the right edge
// with proportional green/blue/red hunk ticks and click-to-scroll.
func (a *App) renderDiffOverviewBar(
	c *ui.Context,
	p theme.Palette,
	key string,
	bands []diffRibbonBand,
	totalH float32,
	focusHunk int,
	scrollSt *ui.ScrollState,
) {
	bar := ui.Box(c.Key(key)).Width(8).FillHeight().Shrink(0).Background(p.CardBg).Cursor(ui.CursorPointer)
	bounds := bar.Bounds()
	if (bar.Clicked() || bar.Pressed()) && bounds.H > 0 && scrollSt != nil {
		if _, py, ok := bar.PointerPosition(); ok {
			ratio := py / bounds.H
			if ratio < 0 {
				ratio = 0
			}
			if ratio > 1 {
				ratio = 1
			}
			if scrollSt.MaxY > 0 {
				scrollSt.Y = ratio * scrollSt.MaxY
			} else if totalH > 0 {
				scrollSt.Y = ratio * totalH
			}
		}
	}

	type tick struct {
		y0   float32
		y1   float32
		col  ui.Color
		bold bool
	}
	ticks := make([]tick, 0, len(bands))
	if totalH > 0 {
		for _, b := range bands {
			y0 := min(b.ly0, b.ry0) / totalH
			y1 := max(b.ly1, b.ry1) / totalH
			col := p.GitMod
			switch b.kind {
			case "add":
				col = p.GitAdd
			case "del":
				col = p.GitDel
			}
			ticks = append(ticks, tick{
				y0:   y0,
				y1:   y1,
				col:  col,
				bold: b.hunkIdx == focusHunk,
			})
		}
	}

	bar.Draw(func(pt *ui.Painter, r ui.Rect) {
		if r.H <= 0 || len(ticks) == 0 {
			return
		}
		lastBucket := -1
		var lastCol ui.Color
		for _, tk := range ticks {
			ty := r.Y + tk.y0*r.H
			th := max(float32(4), (tk.y1-tk.y0)*r.H)
			if ty+th > r.Y+r.H {
				th = max(2, r.Y+r.H-ty)
			}
			bucket := int((ty - r.Y) * 0.5)
			if !tk.bold && th <= 4.5 && bucket == lastBucket && tk.col == lastCol {
				continue
			}
			lastBucket = bucket
			lastCol = tk.col
			cDraw := tk.col.Alpha(0.78)
			w := float32(3)
			x := r.X + 2.5
			if tk.bold {
				cDraw = tk.col
				w = 4
				x = r.X + 2
			}
			pt.Fill(ui.Rect{X: x, Y: ty, W: w, H: th}, cDraw, 1.5)
		}
	})
}

// --- Legacy Entry Point (a.page == 1 && a.activeDiffKey == "") ---

var (
	legacyDiffTabMu  sync.Mutex
	legacyDiffTabMap = make(map[*App]*diffTab, 8)
)

func (a *App) legacyDiffTabState(rel string, staged bool) *diffTab {
	legacyDiffTabMu.Lock()
	defer legacyDiffTabMu.Unlock()
	dt := legacyDiffTabMap[a]
	if dt == nil || dt.RelPath != rel || dt.Staged != staged {
		if len(legacyDiffTabMap) > 32 {
			clear(legacyDiffTabMap)
		}
		dt = &diffTab{
			Key:           "__legacy__",
			Kind:          diffTabFile,
			Title:         filepath.Base(rel),
			RelPath:       rel,
			Staged:        staged,
			ExpandedGaps:  make(map[string]bool),
			SelectedLines: make(map[string]map[int]bool),
		}
		legacyDiffTabMap[a] = dt
	}
	dt.Result = a.gitDiffResult
	dt.FocusHunk = a.gitDiffFocusHunk
	return dt
}

// wincBezierDiffView renders Winc's signature Side-by-Side Bezier Ribbon Git Diff
// even when triggered via legacy a.page == 1 without an explicit diffTab entry.
func (a *App) wincBezierDiffView(c *ui.Context, p theme.Palette, tab *editorTab) {
	rel := a.gitDiffRelPath
	if tab != nil {
		root, tabRel := a.gitRepoPathFor(tab.doc.AbsPath)
		if root != a.activeGitRootDir() {
			a.page = 0
			return
		}
		if rel != tabRel {
			rel = tabRel
			a.loadGitDiff(rel, false)
		}
	}
	dt := a.legacyDiffTabState(rel, a.gitDiffStaged)
	a.diffTabView(c, p, dt)
	a.gitDiffFocusHunk = dt.FocusHunk
}

// --- Syntax-Highlighted Diff Code Row + Mini Line Checkbox ---

func (a *App) diffSyntaxCodeRow(
	c *ui.Context,
	p theme.Palette,
	key string,
	dl git.DiffLine,
	kind string,
	numOnRight bool,
	showBlame bool,
	bl *git.BlameLine,
	langName string,
	tok editor.Tokenizer,
	font ui.Font,
	selectable bool,
	checked bool,
	onToggleCheck func(),
) {
	row := ui.Row(c.Key(key)).Height(theme.CodeLineHeight).FillWidth().AlignItems(ui.Center)
	var wordBg ui.Color
	switch kind {
	case "mod":
		row.Background(p.DiffModBg)
		wordBg = p.DiffModWord
	case "add":
		row.Background(p.DiffAddBg)
		wordBg = p.DiffAddWord
	case "del":
		row.Background(p.DiffDelBg)
		wordBg = p.DiffDelWord
	}
	if checked {
		row.Background(p.Accent.Alpha(0.18))
	}

	renderCheckbox := func() {
		ui.Row(c).Width(16).Shrink(0).Center().Children(func() {
			if !selectable {
				return
			}
			cb := ui.Row(c.Key(key + ":chk")).Width(13).Height(13).Center().Radius(3).
				BorderWidth(1).Cursor(ui.CursorPointer)
			if checked {
				cb.Background(p.AccentFill).BorderColor(p.Accent)
			} else if cb.Hovered() {
				cb.Background(p.Hover).BorderColor(p.Accent)
			} else {
				cb.BorderColor(p.TextDim.Alpha(0.65))
			}
			cb.Children(func() {
				if checked {
					theme.DrawIcon(c, theme.IconCheck, 8.5, p.OnAccent)
				}
			})
			if cb.Clicked() && onToggleCheck != nil {
				onToggleCheck()
			}
		})
	}

	renderNum := func() {
		ui.Row(c).Width(48).Shrink(0).Padding(0, 4).Justify(ui.End).Children(func() {
			if dl.Num > 0 {
				numCol := p.Gutter
				if kind != "" {
					numCol = p.GutterCur
				}
				ui.Textf(c, "%d", dl.Num).FontSize(10.5).TextColor(numCol).FontFeatures("tnum").SingleLine()
			}
		})
	}

	renderCode := func() {
		var lineToks []editor.Token
		if a.gitDiffRelPath != "" && dl.Num > 0 {
			oldL, newL, oldT, newT, loaded := a.peekDiffFileTokens(a.gitDiffRelPath, a.gitDiffStaged)
			if loaded {
				if kind == "del" || numOnRight {
					lineToks = lookupDiffLineTokens(oldL, oldT, dl.Num, dl.Text)
				} else {
					lineToks = lookupDiffLineTokens(newL, newT, dl.Num, dl.Text)
				}
			}
		}
		if len(lineToks) == 0 && strings.EqualFold(langName, "Go") && dl.Text != "" {
			if lines := tokenizeSourceLinesCached("inline.go", dl.Text); len(lines) > 0 {
				lineToks = lines[0]
			}
		}
		ui.Row(c).Grow(1).MinWidth(0).Padding(0, 8).AlignItems(ui.Center).Clip().Tooltip(dl.Text).Children(func() {
			if len(lineToks) > 0 {
				renderSyntaxDiffLineTokens(c, p, lineToks, dl.Text, dl.Spans, wordBg, font)
			} else {
				renderSyntaxDiffLineNamed(c, p, langName, tok, dl.Text, dl.Spans, wordBg, font)
			}
		})
	}

	row.Children(func() {
		if showBlame {
			ui.Row(c).Width(112).Shrink(0).Padding(0, 6).Gap(4).AlignItems(ui.Center).
				BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Children(func() {
				if bl != nil {
					ageCol := p.Accent
					if bl.AgeBucket == 1 {
						ageCol = p.GitAdd
					} else if bl.AgeBucket == 2 {
						ageCol = p.TextDim
					}
					ui.Box(c).Width(2).Height(16).Background(ageCol)
					ui.Text(c, bl.Author).FontSize(10).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					ui.Text(c, bl.TimeAgo).FontSize(10).TextColor(p.TextDim).SingleLine()
				}
			})
		}
		if numOnRight {
			renderCode()
			renderNum()
			renderCheckbox()
		} else {
			renderCheckbox()
			renderNum()
			renderCode()
		}
	})
}

// diffCodeRow preserved for backward compatibility with any external caller.
func (a *App) diffCodeRow(c *ui.Context, p theme.Palette, key string, dl git.DiffLine, kind string, numOnRight bool, showBlame bool, bl *git.BlameLine) {
	if a.gitRepo != nil && a.gitDiffRelPath != "" {
		if _, _, _, _, loaded := a.peekDiffFileTokens(a.gitDiffRelPath, a.gitDiffStaged); !loaded {
			a.requestDiffFileLines(a.gitDiffRelPath, a.gitDiffStaged)
		}
	}
	langName, tok := tokenizerForPath(a.gitDiffRelPath)
	a.diffSyntaxCodeRow(c, p, key, dl, kind, numOnRight, showBlame, bl, langName, tok, a.diffCodeFont(), false, false, nil)
}

func wincDiffFoldRow(c *ui.Context, p theme.Palette, key string) {
	ui.Row(c.Key(key)).Height(theme.CodeLineHeight).FillWidth().Center().Background(p.GroupBg).
		BorderWidth(1, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Text(c, "↕  "+tr("已折叠未变更代码", "Collapsed unchanged lines")).FontSize(10.5).TextColor(p.TextDim)
	})
}

func diffKindColors(kind string, p theme.Palette) (fill, edge ui.Color) {
	switch kind {
	case "add":
		return p.DiffAddBg, p.DiffAddEdge
	case "del":
		return p.DiffDelBg, p.DiffDelEdge
	default:
		return p.DiffModBg, p.DiffModEdge
	}
}

func diffMicroTextBtn(c *ui.Context, p theme.Palette, key, label string, active bool, tip string) bool {
	btn := ui.Row(c.Key(key)).Height(20).Padding(0, 6).Center().Radius(theme.RadiusRow).
		Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
	if tip != "" {
		btn.Label(tip)
	}
	fg := p.TextMuted
	if active {
		btn.Background(p.CurrentFile)
		fg = p.Accent
	} else if btn.Hovered() {
		btn.Background(p.Hover)
		fg = p.Text
	}
	btn.Children(func() {
		t := ui.Text(c, label).FontSize(10.5).TextColor(fg).SingleLine()
		if active {
			t.Bold()
		}
	})
	return btn.Clicked()
}

func diffMicroAccentBtn(c *ui.Context, p theme.Palette, key, label, tip string) bool {
	btn := ui.Row(c.Key(key)).Height(20).Padding(0, 8).Center().Radius(theme.RadiusRow).
		Background(p.AccentFill).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
	if tip != "" {
		btn.Label(tip)
	}
	if btn.Hovered() {
		btn.Background(p.Accent)
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(10.5).Bold().TextColor(p.OnAccent).SingleLine()
	})
	return btn.Clicked()
}

func diffMicroDangerBtn(c *ui.Context, p theme.Palette, key, label string) bool {
	btn := ui.Row(c.Key(key)).Height(20).Padding(0, 8).Center().Radius(theme.RadiusRow).
		Background(p.Error.Alpha(0.14)).BorderWidth(1).BorderColor(p.Error.Alpha(0.38)).
		Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
	if btn.Hovered() {
		btn.Background(p.Error.Alpha(0.24))
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(10.5).Bold().TextColor(p.Error).SingleLine()
	})
	return btn.Clicked()
}
