package engine

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/lsp"
)

const defaultMaxSearchResults = 2000

// SearchRequest configures a full-text workspace search.
type SearchRequest struct {
	Query            string `json:"query"`
	Root             string `json:"root,omitempty"` // optional workspace root alias or path to scope search
	CaseSensitive    bool   `json:"case_sensitive,omitempty"`
	Regex            bool   `json:"regex,omitempty"`
	WholeWord        bool   `json:"whole_word,omitempty"`
	FileMask         string `json:"file_mask,omitempty"`         // e.g. "*.go"
	PathGlob         string `json:"path_glob,omitempty"`         // e.g. "*.go,internal/**/*.go"
	RespectGitIgnore *bool  `json:"respect_gitignore,omitempty"` // nil defaults to true
	MaxResults       int    `json:"max_results,omitempty"`
}

// SearchOptions is a type alias for SearchRequest.
type SearchOptions = SearchRequest

// ShouldRespectGitIgnore reports whether .gitignore filtering is active (true when unset).
func (r SearchRequest) ShouldRespectGitIgnore() bool {
	return r.RespectGitIgnore == nil || *r.RespectGitIgnore
}

// BoolPtr returns a pointer to v (convenience helper for optional boolean flags).
func BoolPtr(v bool) *bool { return &v }

// SearchPreviewLine is a single line of surrounding context for Winc's preview pane.
type SearchPreviewLine struct {
	Line  int    `json:"line"`
	Text  string `json:"text"`
	IsHit bool   `json:"is_hit,omitempty"`
}

// SearchMatch describes one matching occurrence in the workspace.
type SearchMatch struct {
	AbsPath  string              `json:"abs_path"`
	RelPath  string              `json:"rel_path"`
	Line     int                 `json:"line"` // 1-based
	Col      int                 `json:"col"`  // 1-based byte offset
	MatchLen int                 `json:"match_len"`
	Text     string              `json:"text"`
	Preview  []SearchPreviewLine `json:"preview,omitempty"`
}

// SymbolEntry describes an outline / sticky-scroll symbol in a source file.
type SymbolEntry struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`      // "fn", "mt", "st", "if", "ty", "co"
	Tag       string `json:"tag"`       // "F", "M", "S", "I", "T", "C"
	Signature string `json:"signature"` // first line of declaration (for Sticky Scroll)
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// --- Lightweight .gitignore & glob matcher ---

type gitIgnoreRule struct {
	baseDir  string // slash-separated relative dir containing the .gitignore ("" for root)
	pattern  string
	negated  bool
	dirOnly  bool
	anchored bool
}

// GitIgnoreMatcher evaluates per-directory .gitignore files and .git/info/exclude.
type GitIgnoreMatcher struct {
	rootDir       string
	alwaysSkipDir map[string]bool

	mu        sync.RWMutex
	exclude   []gitIgnoreRule
	dirRules  map[string][]gitIgnoreRule // relDir ("" for root) -> parsed rules
	dirLoaded map[string]bool
}

var defaultSearchSkippedDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	".next":        true,
	"target":       true,
	".codegraph":   true,
	".venv":        true,
	"__pycache__":  true,
}

// NewGitIgnoreMatcher creates a .gitignore matcher rooted at rootDir, loading
// root .git/info/exclude and root .gitignore when present.
func NewGitIgnoreMatcher(rootDir string) *GitIgnoreMatcher {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		absRoot = filepath.Clean(rootDir)
	}
	m := &GitIgnoreMatcher{
		rootDir:       absRoot,
		alwaysSkipDir: defaultSearchSkippedDirs,
		dirRules:      make(map[string][]gitIgnoreRule),
		dirLoaded:     make(map[string]bool),
	}
	// Load .git/info/exclude (supports linked git worktrees via commonDir).
	if _, commonDir, _ := resolveGitDirs(absRoot); commonDir != "" {
		if data, err := os.ReadFile(filepath.Join(commonDir, "info", "exclude")); err == nil {
			m.exclude = parseGitIgnoreBytes("", data)
		}
	}
	m.ensureDirLoaded("")
	return m
}

func (m *GitIgnoreMatcher) ensureDirLoaded(relDir string) {
	relDir = strings.Trim(relDir, "/")
	if relDir == "." {
		relDir = ""
	}
	m.mu.RLock()
	loaded := m.dirLoaded[relDir]
	m.mu.RUnlock()
	if loaded {
		return
	}

	var gitignorePath string
	if relDir == "" {
		gitignorePath = filepath.Join(m.rootDir, ".gitignore")
	} else {
		gitignorePath = filepath.Join(m.rootDir, filepath.FromSlash(relDir), ".gitignore")
	}
	var rules []gitIgnoreRule
	if data, err := os.ReadFile(gitignorePath); err == nil {
		rules = parseGitIgnoreBytes(relDir, data)
	}

	m.mu.Lock()
	m.dirRules[relDir] = rules
	m.dirLoaded[relDir] = true
	m.mu.Unlock()
}

// Match reports whether relSlash (workspace-relative, slash-separated) should be
// ignored according to default skipped directories, .git/info/exclude, and any
// ancestor .gitignore files.
func (m *GitIgnoreMatcher) Match(relSlash string, isDir bool) bool {
	relSlash = strings.Trim(filepath.ToSlash(relSlash), "/")
	if relSlash == "" || relSlash == "." {
		return false
	}

	// Check built-in always-skipped directory names along the path.
	segs := strings.Split(relSlash, "/")
	for i, seg := range segs {
		segIsDir := isDir || i < len(segs)-1
		if segIsDir && m.alwaysSkipDir[seg] {
			return true
		}
	}

	// If any ancestor directory itself is ignored, everything beneath it is ignored.
	if len(segs) > 1 {
		prefix := ""
		for i := 0; i < len(segs)-1; i++ {
			if i == 0 {
				prefix = segs[i]
			} else {
				prefix += "/" + segs[i]
			}
			if m.matchSingle(prefix, true) {
				return true
			}
		}
	}

	return m.matchSingle(relSlash, isDir)
}

func (m *GitIgnoreMatcher) matchSingle(relSlash string, isDir bool) bool {
	// Collect ancestor directories from root ("") down to parent of relSlash.
	ancestors := []string{""}
	parent := path.Dir(relSlash)
	if parent != "." && parent != "" {
		parts := strings.Split(parent, "/")
		cur := ""
		for _, p := range parts {
			if cur == "" {
				cur = p
			} else {
				cur += "/" + p
			}
			ancestors = append(ancestors, cur)
		}
	}
	for _, dir := range ancestors {
		m.ensureDirLoaded(dir)
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	ignored := false
	for _, r := range m.exclude {
		if r.matches(relSlash, isDir) {
			ignored = !r.negated
		}
	}
	for _, dir := range ancestors {
		for _, r := range m.dirRules[dir] {
			if r.matches(relSlash, isDir) {
				ignored = !r.negated
			}
		}
	}
	return ignored
}

func parseGitIgnoreBytes(baseDir string, data []byte) []gitIgnoreRule {
	var rules []gitIgnoreRule
	lines := strings.Split(string(data), "\n")
	for _, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		if line == "" {
			continue
		}
		line = trimTrailingUnescapedSpaces(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}

		var r gitIgnoreRule
		r.baseDir = baseDir
		if strings.HasPrefix(line, "!") {
			r.negated = true
			line = line[1:]
		} else if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
			line = line[1:]
		}
		if line == "" {
			continue
		}
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			r.anchored = true
			line = strings.TrimLeft(line, "/")
		}
		if strings.Contains(line, "/") {
			r.anchored = true
		}
		if line == "" {
			continue
		}
		r.pattern = line
		rules = append(rules, r)
	}
	return rules
}

func trimTrailingUnescapedSpaces(s string) string {
	for len(s) > 0 && s[len(s)-1] == ' ' {
		if len(s) >= 2 && s[len(s)-2] == '\\' {
			// Replace escaped trailing "\ " with literal " ".
			return s[:len(s)-2] + " "
		}
		s = s[:len(s)-1]
	}
	return s
}

func (r gitIgnoreRule) matches(relSlash string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}
	sub := relSlash
	if r.baseDir != "" {
		prefix := r.baseDir + "/"
		if !strings.HasPrefix(relSlash, prefix) {
			return false
		}
		sub = strings.TrimPrefix(relSlash, prefix)
	}
	if sub == "" {
		return false
	}
	if r.anchored {
		return globMatchPath(r.pattern, sub)
	}
	// Unanchored rule (no slash): match against basename or full sub-path.
	return globMatchSegment(r.pattern, path.Base(sub)) || globMatchPath(r.pattern, sub)
}

// globMatchPath matches a slash-separated path against a glob pattern supporting
// ** (zero or more path segments), *, ?, and [...] character classes.
func globMatchPath(pattern, target string) bool {
	pattern = strings.Trim(pattern, "/")
	target = strings.Trim(target, "/")
	if pattern == "" {
		return target == ""
	}
	if !strings.Contains(pattern, "/") && !strings.Contains(target, "/") {
		return globMatchSegment(pattern, target)
	}

	pSegs := strings.Split(pattern, "/")
	tSegs := strings.Split(target, "/")

	// DP table: dp[i][j] = pSegs[i:] matches tSegs[j:].
	m, n := len(pSegs), len(tSegs)
	dp := make([]bool, (m+1)*(n+1))
	idx := func(i, j int) int { return i*(n+1) + j }
	dp[idx(m, n)] = true

	// Trailing "**" when pattern is simply "**" matches empty; for "foo/**",
	// require at least one child segment under foo unless target already ended.
	for i := m - 1; i >= 0; i-- {
		if pSegs[i] == "**" && !(i == m-1 && m > 1) {
			dp[idx(i, n)] = dp[idx(i+1, n)]
		}
	}

	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if pSegs[i] == "**" {
				if i == m-1 && m > 1 {
					// Trailing "foo/**": match 1 or more segments.
					dp[idx(i, j)] = dp[idx(i+1, j+1)] || dp[idx(i, j+1)]
				} else {
					// Leading or middle "**": match 0 or more segments.
					dp[idx(i, j)] = dp[idx(i+1, j)] || dp[idx(i, j+1)]
				}
			} else if globMatchSegment(pSegs[i], tSegs[j]) {
				dp[idx(i, j)] = dp[idx(i+1, j+1)]
			}
		}
	}
	return dp[idx(0, 0)]
}

// globMatchSegment matches a single path segment (no '/') supporting *, ?, [...], and \ escapes.
func globMatchSegment(pat, name string) bool {
	if pat == "*" || pat == "**" {
		return true
	}
	pi, ni := 0, 0
	starIdx, matchIdx := -1, 0

	for ni < len(name) {
		if pi < len(pat) {
			switch pat[pi] {
			case '\\':
				if pi+1 < len(pat) && pat[pi+1] == name[ni] {
					pi += 2
					ni++
					continue
				}
			case '?':
				_, sz := utf8.DecodeRuneInString(name[ni:])
				pi++
				ni += sz
				continue
			case '*':
				for pi < len(pat) && pat[pi] == '*' {
					pi++
				}
				starIdx = pi - 1
				matchIdx = ni
				continue
			case '[':
				if end, ok := matchCharClass(pat[pi:], name[ni:]); ok {
					_, sz := utf8.DecodeRuneInString(name[ni:])
					pi += end
					ni += sz
					continue
				}
			default:
				if pat[pi] == name[ni] {
					pi++
					ni++
					continue
				}
			}
		}
		if starIdx >= 0 {
			pi = starIdx + 1
			_, sz := utf8.DecodeRuneInString(name[matchIdx:])
			matchIdx += sz
			ni = matchIdx
			continue
		}
		return false
	}
	for pi < len(pat) && pat[pi] == '*' {
		pi++
	}
	return pi == len(pat)
}

func matchCharClass(pat, s string) (consumed int, matched bool) {
	if len(pat) < 2 || pat[0] != '[' || len(s) == 0 {
		return 0, false
	}
	r, _ := utf8.DecodeRuneInString(s)
	i := 1
	negated := false
	if i < len(pat) && (pat[i] == '!' || pat[i] == '^') {
		negated = true
		i++
	}
	hit := false
	for i < len(pat) {
		if pat[i] == ']' && i > 1 {
			if negated {
				return i + 1, !hit
			}
			return i + 1, hit
		}
		lo, loSz := utf8.DecodeRuneInString(pat[i:])
		i += loSz
		if i+1 < len(pat) && pat[i] == '-' && pat[i+1] != ']' {
			i++ // skip '-'
			hi, hiSz := utf8.DecodeRuneInString(pat[i:])
			i += hiSz
			if r >= lo && r <= hi {
				hit = true
			}
		} else if r == lo {
			hit = true
		}
	}
	return 0, false
}

// expandBraces expands `{a,b,c}` brace groups in a glob pattern (capped at 64).
func expandBraces(pattern string) []string {
	open := -1
	depth := 0
	closeIdx := -1
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '\\' {
			i++
			continue
		}
		if pattern[i] == '{' {
			if depth == 0 {
				open = i
			}
			depth++
		} else if pattern[i] == '}' && depth > 0 {
			depth--
			if depth == 0 {
				closeIdx = i
				break
			}
		}
	}
	if open < 0 || closeIdx < 0 {
		return []string{pattern}
	}

	prefix := pattern[:open]
	body := pattern[open+1 : closeIdx]
	suffix := pattern[closeIdx+1:]
	parts := splitCommaOutsideBraces(body)
	if len(parts) <= 1 {
		return []string{pattern}
	}

	var out []string
	for _, part := range parts {
		for _, exp := range expandBraces(prefix + part + suffix) {
			out = append(out, exp)
			if len(out) >= 64 {
				return out
			}
		}
	}
	return out
}

func splitCommaOutsideBraces(s string) []string {
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		switch s[i] {
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

type pathGlobFilter struct {
	include []string
	exclude []string
}

func compilePathGlobFilter(pathGlob, fileMask string) *pathGlobFilter {
	combined := strings.TrimSpace(pathGlob)
	mask := strings.TrimSpace(fileMask)
	if combined == "" && mask == "" {
		return nil
	}
	f := &pathGlobFilter{}
	addSpec := func(spec string) {
		for _, raw := range splitCommaOutsideBraces(spec) {
			p := strings.TrimSpace(raw)
			if p == "" {
				continue
			}
			neg := false
			if strings.HasPrefix(p, "!") {
				neg = true
				p = strings.TrimSpace(p[1:])
			}
			if p == "" {
				continue
			}
			p = filepath.ToSlash(p)
			for _, exp := range expandBraces(p) {
				if neg {
					f.exclude = append(f.exclude, exp)
				} else {
					f.include = append(f.include, exp)
				}
			}
		}
	}
	if combined != "" {
		addSpec(combined)
	}
	if mask != "" {
		addSpec(mask)
	}
	if len(f.include) == 0 && len(f.exclude) == 0 {
		return nil
	}
	return f
}

func (f *pathGlobFilter) match(relSlash string) bool {
	if f == nil {
		return true
	}
	matchOne := func(pat string) bool {
		if strings.Contains(pat, "/") || strings.Contains(pat, "**") {
			return globMatchPath(pat, relSlash)
		}
		return globMatchSegment(pat, path.Base(relSlash)) || globMatchPath(pat, relSlash)
	}
	if len(f.include) > 0 {
		ok := false
		for _, pat := range f.include {
			if matchOne(pat) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	for _, pat := range f.exclude {
		if matchOne(pat) {
			return false
		}
	}
	return true
}

// collectSearchFiles walks all attached workspace roots honoring each root's
// .gitignore (when enabled) and PathGlob/FileMask filters, returning files
// sorted deterministically by RelPath.
func (e *Engine) collectSearchFiles(ctx context.Context, req SearchRequest) ([]FileEntry, error) {
	respectIgnore := req.ShouldRespectGitIgnore()
	globFilter := compilePathGlobFilter(req.PathGlob, req.FileMask)
	allRoots := e.WorkspaceRoots()
	multi := len(allRoots) > 1
	roots := allRoots
	if strings.TrimSpace(req.Root) != "" {
		target, err := e.ResolveWorkspaceRoot(req.Root)
		if err != nil {
			return nil, err
		}
		roots = []WorkspaceRoot{target}
	}

	var entries []FileEntry
	for _, r := range roots {
		if len(entries) >= maxWorkspaceWalkEntries {
			break
		}
		var gi *GitIgnoreMatcher
		if respectIgnore {
			gi = NewGitIgnoreMatcher(r.Dir)
		}
		err := filepath.WalkDir(r.Dir, func(p string, d fs.DirEntry, walkErr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if walkErr != nil {
				return nil
			}
			if p == r.Dir {
				return nil
			}
			if len(entries) >= maxWorkspaceWalkEntries {
				return filepath.SkipAll
			}
			name := d.Name()
			rel, rErr := filepath.Rel(r.Dir, p)
			if rErr != nil {
				return nil
			}
			localSlash := filepath.ToSlash(rel)
			virtSlash := localSlash
			if multi {
				virtSlash = r.Name + "/" + localSlash
			}

			if d.IsDir() {
				if name == ".git" {
					return filepath.SkipDir
				}
				if respectIgnore {
					if gi.Match(localSlash, true) {
						return filepath.SkipDir
					}
				} else if shouldSkipWorkspaceDir(r.Dir, name) {
					return filepath.SkipDir
				}
				return nil
			}
			if name == ".DS_Store" || isIgnoredBinaryExt(filepath.Ext(name)) {
				return nil
			}
			if respectIgnore && gi.Match(localSlash, false) {
				return nil
			}
			if globFilter != nil && !globFilter.match(virtSlash) {
				return nil
			}
			entries = append(entries, FileEntry{
				RelPath: virtSlash,
				AbsPath: filepath.Clean(p),
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].RelPath < entries[j].RelPath })
	return entries, nil
}

// WorkspaceSearch performs parallel .gitignore-aware full-text or regex search
// across workspace files (reading live unsaved editor buffers when open) and
// reports every match per line with exact 1-based column and byte length.
func (e *Engine) WorkspaceSearch(ctx context.Context, req SearchRequest) ([]SearchMatch, error) {
	q := req.Query
	if strings.TrimSpace(q) == "" {
		return nil, nil
	}
	maxRes := req.MaxResults
	if maxRes <= 0 {
		maxRes = defaultMaxSearchResults
	}

	matcher, err := compileLineMatcher(q, req.CaseSensitive, req.Regex, req.WholeWord)
	if err != nil {
		return nil, err
	}

	files, err := e.collectSearchFiles(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}

	workers := runtime.NumCPU()
	if workers < 1 {
		workers = 1
	}
	if workers > 16 {
		workers = 16
	}
	if workers > len(files) {
		workers = len(files)
	}

	perFile := make([][]SearchMatch, len(files))
	var nextIdx atomic.Int64
	var totalFound atomic.Int64
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil || totalFound.Load() >= int64(maxRes) {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(files) {
					return
				}
				f := files[i]
				content := e.readFileTextForSearch(f.AbsPath)
				if content == "" {
					continue
				}
				hits := searchFileContent(f, content, matcher, maxRes)
				if len(hits) > 0 {
					perFile[i] = hits
					totalFound.Add(int64(len(hits)))
				}
			}
		}()
	}
	wg.Wait()

	results := make([]SearchMatch, 0, min(int(totalFound.Load()), maxRes))
	for _, list := range perFile {
		for _, m := range list {
			results = append(results, m)
			if len(results) >= maxRes {
				return results, ctx.Err()
			}
		}
	}
	return results, ctx.Err()
}

type lineMatcher struct {
	re            *regexp.Regexp
	fallbackRe    *regexp.Regexp
	needle        string
	caseSensitive bool
	wholeWord     bool
}

func compileLineMatcher(query string, caseSensitive, isRegex, wholeWord bool) (*lineMatcher, error) {
	if isRegex {
		pat := query
		if !caseSensitive {
			pat = "(?i)" + pat
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("invalid regex: %w", err)
		}
		return &lineMatcher{re: re, caseSensitive: caseSensitive, wholeWord: wholeWord}, nil
	}
	// For case-insensitive non-ASCII queries, use regex so byte offsets in the
	// original line stay exact even under Unicode case-folding length changes.
	if !caseSensitive && !isASCIIString(query) {
		re, err := regexp.Compile("(?i)" + regexp.QuoteMeta(query))
		if err != nil {
			return nil, err
		}
		return &lineMatcher{re: re, caseSensitive: false, wholeWord: wholeWord}, nil
	}
	needle := query
	var fallbackRe *regexp.Regexp
	if !caseSensitive {
		needle = strings.ToLower(query)
		fallbackRe = regexp.MustCompile("(?i)" + regexp.QuoteMeta(needle))
	}
	return &lineMatcher{
		fallbackRe:    fallbackRe,
		needle:        needle,
		caseSensitive: caseSensitive,
		wholeWord:     wholeWord,
	}, nil
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func matchesWholeWord(line string, start, end int) bool {
	if start < 0 || end > len(line) || start >= end {
		return false
	}
	firstRune, _ := utf8.DecodeRuneInString(line[start:end])
	if isWordRune(firstRune) && start > 0 {
		prevRune, _ := utf8.DecodeLastRuneInString(line[:start])
		if isWordRune(prevRune) {
			return false
		}
	}
	lastRune, _ := utf8.DecodeLastRuneInString(line[start:end])
	if isWordRune(lastRune) && end < len(line) {
		nextRune, _ := utf8.DecodeRuneInString(line[end:])
		if isWordRune(nextRune) {
			return false
		}
	}
	return true
}

func (m *lineMatcher) findAll(line string) [][2]int {
	if m.re != nil {
		locs := m.re.FindAllStringIndex(line, -1)
		if len(locs) == 0 {
			return nil
		}
		out := make([][2]int, 0, len(locs))
		for _, loc := range locs {
			s, e := loc[0], loc[1]
			if e <= s {
				continue
			}
			if m.wholeWord && !matchesWholeWord(line, s, e) {
				continue
			}
			out = append(out, [2]int{s, e - s})
		}
		return out
	}

	if m.needle == "" {
		return nil
	}
	hay := line
	if !m.caseSensitive {
		if isASCIIString(line) {
			hay = strings.ToLower(line)
		} else {
			// Fall back to pre-compiled case-insensitive regex on non-ASCII lines
			// so byte offsets into `line` remain exact without per-line recompilation.
			locs := m.fallbackRe.FindAllStringIndex(line, -1)
			var out [][2]int
			for _, loc := range locs {
				if m.wholeWord && !matchesWholeWord(line, loc[0], loc[1]) {
					continue
				}
				out = append(out, [2]int{loc[0], loc[1] - loc[0]})
			}
			return out
		}
	}

	var out [][2]int
	offset := 0
	nLen := len(m.needle)
	for offset <= len(hay)-nLen {
		at := strings.Index(hay[offset:], m.needle)
		if at < 0 {
			break
		}
		start := offset + at
		end := start + nLen
		if !m.wholeWord || matchesWholeWord(line, start, end) {
			out = append(out, [2]int{start, nLen})
		}
		offset = end
	}
	return out
}

func searchFileContent(f FileEntry, content string, matcher *lineMatcher, maxPerFile int) []SearchMatch {
	lines := strings.Split(content, "\n")
	var hits []SearchMatch
	for idx, rawLine := range lines {
		line := strings.TrimRight(rawLine, "\r")
		spans := matcher.findAll(line)
		if len(spans) == 0 {
			continue
		}
		ln := idx + 1
		trimmed := strings.TrimSpace(line)
		preview := buildPreviewLines(lines, idx, 4, 5)
		for _, sp := range spans {
			hits = append(hits, SearchMatch{
				AbsPath:  f.AbsPath,
				RelPath:  f.RelPath,
				Line:     ln,
				Col:      sp[0] + 1,
				MatchLen: sp[1],
				Text:     trimmed,
				Preview:  preview,
			})
			if len(hits) >= maxPerFile {
				return hits
			}
		}
	}
	return hits
}

// WorkspaceReplace performs safe global search-and-replace across open editor buffers
// (in-memory with undo) and closed workspace files (written to disk + synced to gopls).
// When onlyAbsPath is non-empty, only that file is updated.
func (e *Engine) WorkspaceReplace(ctx context.Context, req SearchRequest, replacement, onlyAbsPath string) (filesChanged, totalReplaced int, err error) {
	q := req.Query
	if strings.TrimSpace(q) == "" {
		return 0, 0, nil
	}
	var pat string
	if req.Regex {
		pat = q
	} else {
		pat = regexp.QuoteMeta(q)
	}
	if req.WholeWord {
		pat = `\b(?:` + pat + `)\b`
	}
	if !req.CaseSensitive {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid regex: %w", err)
	}

	var files []FileEntry
	onlyClean := ""
	if onlyAbsPath != "" {
		onlyClean = filepath.Clean(onlyAbsPath)
		files = []FileEntry{{AbsPath: onlyClean, RelPath: e.VirtualRelPath(onlyClean)}}
	} else {
		var err error
		files, err = e.collectSearchFiles(ctx, req)
		if err != nil {
			return 0, 0, err
		}
	}

	for _, f := range files {
		if ctx.Err() != nil {
			return filesChanged, totalReplaced, ctx.Err()
		}
		abs := filepath.Clean(f.AbsPath)
		if onlyClean != "" && abs != onlyClean {
			continue
		}
		content := e.readFileTextForSearch(abs)
		if content == "" {
			continue
		}
		matches := re.FindAllStringIndex(content, -1)
		if len(matches) == 0 {
			continue
		}
		var updated string
		if req.Regex {
			updated = re.ReplaceAllString(content, replacement)
		} else {
			updated = re.ReplaceAllLiteralString(content, replacement)
		}
		if updated == content {
			continue
		}

		if err := e.applySearchReplacement(abs, content, updated); err != nil {
			return filesChanged, totalReplaced, err
		}
		filesChanged++
		totalReplaced += len(matches)
	}
	if filesChanged > 0 {
		e.notifyChange()
	}
	return filesChanged, totalReplaced, nil
}

func (e *Engine) applySearchReplacement(abs, original, updated string) error {
	if err := e.CheckWorkspaceFileWrite(abs); err != nil {
		return err
	}
	release, err := e.reserveSourceWrite(abs)
	if err != nil {
		return err
	}
	defer release()
	// A plugin may have committed and closed between matching and reservation.
	if e.readFileTextForSearch(abs) != original {
		return ErrEditorFileConflict
	}
	if err := e.CheckWorkspaceFileWrite(abs); err != nil {
		return err
	}
	doc, _ := e.verifyCachedDocForPath(abs)
	if doc != nil {
		if err := e.verifyLiveDocument(doc); err != nil {
			return err
		}
		wasDirty := doc.Buffer.Modified()
		doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: updated})
		if !wasDirty {
			if err := e.saveDocument(doc); err != nil {
				return err
			}
		}
		e.syncDocToLSP(doc)
		return nil
	}
	origin, err := e.captureDocumentOrigin(abs)
	if err != nil {
		return err
	}
	unlockMut, err := e.lockFSMutation(context.Background())
	if err != nil {
		return err
	}
	if err := e.verifyDocumentOrigin(origin, abs); err != nil {
		unlockMut()
		return err
	}
	if err := e.CheckWorkspaceFileWrite(abs); err != nil {
		unlockMut()
		return err
	}
	var writeErr error
	if origin.HasRoot && !origin.externalSymlinkTarget {
		writeErr = writeFileInVerifiedRoot(origin.Root, abs, []byte(updated))
	} else {
		writeErr = os.WriteFile(abs, []byte(updated), 0o644)
	}
	unlockMut()
	if writeErr != nil {
		return writeErr
	}
	if client := e.getLSPForPath(abs); client != nil {
		_ = client.DidChangeWatchedFiles([]lsp.FileEvent{{
			URI:  lsp.PathToURI(abs),
			Type: lsp.FileChanged,
		}})
	}
	return nil
}

func (e *Engine) readFileTextForSearch(absPath string) string {
	clean := filepath.Clean(absPath)
	doc, ok := e.verifyCachedDocForPath(clean)
	if ok && doc != nil && doc.Buffer != nil {
		if !doc.smallText() || int64(doc.Buffer.Len()) > MaxLSPFileBytes {
			return ""
		}
		return doc.Buffer.String()
	}
	info, err := os.Stat(clean)
	if err != nil || info.IsDir() || info.Size() > MaxLSPFileBytes {
		return ""
	}
	data, err := os.ReadFile(clean)
	if err != nil {
		return ""
	}
	if IsBinaryBytes(data) {
		return ""
	}
	return string(data)
}

func buildPreviewLines(lines []string, hitIdx, before, after int) []SearchPreviewLine {
	start := hitIdx - before
	if start < 0 {
		start = 0
	}
	end := hitIdx + after + 1
	if end > len(lines) {
		end = len(lines)
	}
	out := make([]SearchPreviewLine, 0, end-start)
	for i := start; i < end; i++ {
		out = append(out, SearchPreviewLine{
			Line:  i + 1,
			Text:  strings.TrimRight(lines[i], "\r"),
			IsHit: i == hitIdx,
		})
	}
	return out
}

// DocumentOutline extracts symbols with [StartLine, EndLine] ranges for Outline
// and Sticky Scroll. Go files use instant go/parser AST extraction (0ms, works
// even before gopls warms up); other files query the LSP server.
func (e *Engine) DocumentOutline(ctx context.Context, path string) []SymbolEntry {
	abs, _, err := e.ResolvePath(path)
	if err != nil {
		return nil
	}
	text := e.readFileTextForSearch(abs)
	if strings.HasSuffix(strings.ToLower(abs), ".go") && text != "" {
		if syms := parseGoOutline(text); len(syms) > 0 {
			return syms
		}
	}
	client := e.getLSPForPath(abs)
	if client == nil {
		return nil
	}
	lspSyms, err := client.DocumentSymbols(ctx, lsp.PathToURI(abs))
	if err != nil || len(lspSyms) == 0 {
		return nil
	}
	var lines []string
	var openSnap *editor.Snapshot
	openDoc, _ := e.verifyCachedDocForPath(filepath.Clean(abs))
	if openDoc != nil && openDoc.Buffer != nil && !openDoc.Meta().BinaryFile {
		snap := openDoc.Buffer.Snapshot()
		openSnap = &snap
	} else if text != "" {
		lines = strings.Split(text, "\n")
	}
	out := make([]SymbolEntry, 0, len(lspSyms))
	for _, s := range lspSyms {
		sl := s.Range.Start.Line + 1
		el := s.Range.End.Line + 1
		sig := s.Name
		if openSnap != nil {
			if sl >= 1 && sl <= openSnap.LineCount() {
				sig = strings.TrimRight(openSnap.Line(sl-1), "\r")
			}
		} else if sl >= 1 && sl <= len(lines) {
			sig = strings.TrimRight(lines[sl-1], "\r")
		}
		kind, tag := mapLSPSymbolKind(s.Kind)
		out = append(out, SymbolEntry{
			Name:      s.Name,
			Kind:      kind,
			Tag:       tag,
			Signature: sig,
			StartLine: sl,
			EndLine:   el,
		})
	}
	return out
}

func lineSliceAt(src string, offset int) string {
	if len(src) == 0 || offset < 0 {
		return ""
	}
	if offset > len(src) {
		offset = len(src)
	}
	start := offset
	for start > 0 && src[start-1] != '\n' {
		start--
	}
	end := offset
	for end < len(src) && src[end] != '\n' {
		end++
	}
	if end > start && src[end-1] == '\r' {
		end--
	}
	return src[start:end]
}

func parseGoOutline(src string) []SymbolEntry {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "file.go", src, parser.SkipObjectResolution)
	if file == nil {
		_ = err
		return nil
	}

	var out []SymbolEntry
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			startPos := fset.Position(d.Pos())
			start := startPos.Line
			end := fset.Position(d.End()).Line
			name := d.Name.Name
			kind, tag := "fn", "F"
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind, tag = "mt", "M"
				if recvName := exprShortName(d.Recv.List[0].Type); recvName != "" {
					name = fmt.Sprintf("(%s).%s", recvName, d.Name.Name)
				}
			}
			out = append(out, SymbolEntry{
				Name:      name,
				Kind:      kind,
				Tag:       tag,
				Signature: lineSliceAt(src, startPos.Offset),
				StartLine: start,
				EndLine:   end,
			})
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				startPos := fset.Position(ts.Pos())
				start := startPos.Line
				end := fset.Position(ts.End()).Line
				kind, tag := "ty", "T"
				switch ts.Type.(type) {
				case *ast.StructType:
					kind, tag = "st", "S"
				case *ast.InterfaceType:
					kind, tag = "if", "I"
				}
				out = append(out, SymbolEntry{
					Name:      ts.Name.Name,
					Kind:      kind,
					Tag:       tag,
					Signature: lineSliceAt(src, startPos.Offset),
					StartLine: start,
					EndLine:   end,
				})
			}
		}
	}
	return out
}

func exprShortName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + exprShortName(t.X)
	case *ast.IndexExpr:
		return exprShortName(t.X)
	default:
		return ""
	}
}

func mapLSPSymbolKind(k int) (string, string) {
	switch k {
	case 11:
		return "if", "I"
	case 23, 5:
		return "st", "S"
	case 6:
		return "mt", "M"
	case 12:
		return "fn", "F"
	default:
		return "ty", "T"
	}
}

// OpenDocVersion returns the current in-memory buffer version for an open
// document (or 0 if the file is not currently open in the editor or its
// physical workspace root has drifted).
func (e *Engine) OpenDocVersion(absPath string) uint64 {
	if absPath == "" {
		return 0
	}
	clean := filepath.Clean(absPath)
	doc, ok := e.verifyCachedDocForPath(clean)
	if !ok || doc == nil || doc.Buffer == nil {
		return 0
	}
	return doc.Buffer.Version()
}

// PreviewLinesAt reads surrounding context lines around a 1-based line number
// for on-demand preview panes (e.g., docked Usages preview). Reading lazily
// keeps large cross-package Find Usages results fast instead of reading every
// file once per hit.
func (e *Engine) PreviewLinesAt(absPath string, line1, before, after int) []SearchPreviewLine {
	if absPath == "" || line1 < 1 {
		return nil
	}
	clean := filepath.Clean(absPath)
	doc, isOpen := e.verifyCachedDocForPath(clean)
	if isOpen && doc != nil && doc.Buffer != nil {
		if doc.Meta().BinaryFile {
			return nil
		}
		snap := doc.Buffer.Snapshot()
		total := snap.LineCount()
		hitIdx := line1 - 1
		if hitIdx >= total {
			return nil
		}
		start := max(0, hitIdx-before)
		end := min(total, hitIdx+after+1)
		out := make([]SearchPreviewLine, 0, end-start)
		for i := start; i < end; i++ {
			out = append(out, SearchPreviewLine{
				Line:  i + 1,
				Text:  strings.TrimRight(snap.Line(i), "\r"),
				IsHit: i == hitIdx,
			})
		}
		return out
	}

	text := e.readFileTextForSearch(clean)
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if line1-1 >= len(lines) {
		return nil
	}
	return buildPreviewLines(lines, line1-1, before, after)
}

// ReferencesAtOffset queries gopls textDocument/references for the symbol at
// offset, classifies each hit ("call" / "test" / "decl"), and orders production
// callers first. Multi-line context previews are fetched lazily via
// PreviewLinesAt only when a docked preview pane renders the selected item.
func (e *Engine) ReferencesAtOffset(ctx context.Context, doc *Document, offset int, includeDecl bool) (*UsageResult, error) {
	return e.ReferencesAtOffsetWithDefs(ctx, doc, offset, includeDecl, nil)
}

// ReferencesAtOffsetWithDefs behaves like ReferencesAtOffset, reusing knownDefs
// when the caller already resolved the symbol's definition (for example after
// SmartDefinitionAtOffset identifies IsSelfDeclaration) to skip a redundant
// textDocument/definition round-trip. Otherwise Definition runs in parallel
// with References.
func (e *Engine) ReferencesAtOffsetWithDefs(ctx context.Context, doc *Document, offset int, includeDecl bool, knownDefs []LocationInfo) (*UsageResult, error) {
	pos := offsetToLSPPos(doc.Buffer, offset)
	line, col := pos.Line+1, pos.Character+1
	sym := wordAtBufferOffset(doc.Buffer, offset)

	var (
		defCh     chan []LocationInfo
		defCancel context.CancelFunc
	)
	if len(knownDefs) == 0 {
		var defCtx context.Context
		defCtx, defCancel = context.WithCancel(ctx)
		defer defCancel()
		defCh = make(chan []LocationInfo, 1)
		go func() {
			defs, dErr := e.Definition(defCtx, doc.AbsPath, line, col)
			if dErr == nil {
				defCh <- defs
			} else {
				defCh <- nil
			}
		}()
	}

	locs, err := e.References(ctx, doc.AbsPath, line, col, includeDecl)
	if err != nil {
		if defCancel != nil {
			defCancel()
		}
		return nil, err
	}

	defs := knownDefs
	if defCh != nil {
		defs = <-defCh
	}

	// Build definition line lookup so declaration rows are badged clearly as "decl".
	defKeys := make(map[string]bool, len(defs))
	for _, d := range defs {
		defKeys[fmt.Sprintf("%s:%d", filepath.Clean(d.Path), d.Line)] = true
	}

	var calls, tests, decls []UsageItem
	seen := make(map[string]bool, len(locs))
	for _, loc := range locs {
		cleanPath := filepath.Clean(loc.Path)
		key := fmt.Sprintf("%s:%d:%d", cleanPath, loc.Line, loc.Col)
		if seen[key] {
			continue
		}
		seen[key] = true

		defKey := fmt.Sprintf("%s:%d", cleanPath, loc.Line)
		item := UsageItem{Location: loc}
		switch {
		case defKeys[defKey]:
			item.Kind = "decl"
			decls = append(decls, item)
		case isTestOrMockPath(loc.RelPath):
			item.Kind = "test"
			tests = append(tests, item)
		default:
			item.Kind = "call"
			calls = append(calls, item)
		}
	}

	items := make([]UsageItem, 0, len(calls)+len(tests)+len(decls))
	items = append(items, calls...)
	items = append(items, tests...)
	items = append(items, decls...)
	return &UsageResult{Symbol: sym, Items: items}, nil
}

func wordAtBufferOffset(buf *editor.Buffer, offset int) string {
	if buf == nil {
		return ""
	}
	snap := buf.Snapshot()
	n := snap.Len()
	if n == 0 {
		return ""
	}
	if offset < 0 {
		offset = 0
	}
	if offset > n {
		offset = n
	}
	pos := snap.Pos(offset)
	if pos.Line < 0 || pos.Line >= snap.LineCount() {
		return ""
	}
	line := snap.Line(pos.Line)
	if len(line) == 0 {
		return ""
	}
	col := pos.Col
	if col < 0 {
		col = 0
	}
	if col > len(line) {
		col = len(line)
	}
	isIdent := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
	}
	if col == len(line) {
		if !isIdent(line[col-1]) {
			return ""
		}
		col--
	} else if !isIdent(line[col]) {
		if col > 0 && isIdent(line[col-1]) {
			col--
		} else {
			return ""
		}
	}
	start, end := col, col
	for start > 0 && isIdent(line[start-1]) {
		start--
	}
	for end < len(line) && isIdent(line[end]) {
		end++
	}
	return line[start:end]
}

func wordAtOffset(src string, offset int) string {
	if len(src) == 0 {
		return ""
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= len(src) {
		offset = len(src) - 1
	}
	isIdent := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
	}
	if !isIdent(src[offset]) && offset > 0 && isIdent(src[offset-1]) {
		offset--
	}
	if !isIdent(src[offset]) {
		return ""
	}
	start, end := offset, offset
	for start > 0 && isIdent(src[start-1]) {
		start--
	}
	for end < len(src) && isIdent(src[end]) {
		end++
	}
	return src[start:end]
}
