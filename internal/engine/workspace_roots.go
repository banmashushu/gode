package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"weak"

	"gode/internal/fsident"
	"gode/internal/gitidentity"
)

var (
	rootsVersionMu   sync.Mutex
	rootsVersionSeq  uint64
	rootsVersionByID = make(map[weak.Pointer[Engine]]uint64)
)

func bumpEngineRootsVersionLocked(e *Engine) uint64 {
	if e == nil {
		return 0
	}
	wp := weak.Make(e)
	rootsVersionMu.Lock()
	defer rootsVersionMu.Unlock()
	rootsVersionSeq++
	v := rootsVersionSeq
	if _, existed := rootsVersionByID[wp]; !existed {
		runtime.AddCleanup(e, func(k weak.Pointer[Engine]) {
			rootsVersionMu.Lock()
			delete(rootsVersionByID, k)
			rootsVersionMu.Unlock()
		}, wp)
	}
	rootsVersionByID[wp] = v
	return v
}

// WorkspaceRootsVersion returns the monotonic workspace roots registration
// version for this Engine, advancing on every AddWorkspaceRoot and
// RemoveWorkspaceRoot mutation.
func (e *Engine) WorkspaceRootsVersion() uint64 {
	if e == nil {
		return 0
	}
	e.rootsMu.RLock()
	defer e.rootsMu.RUnlock()
	return e.workspaceRootsVersionLocked()
}

func (e *Engine) workspaceRootsVersionLocked() uint64 {
	if e == nil {
		return 0
	}
	wp := weak.Make(e)
	rootsVersionMu.Lock()
	v := rootsVersionByID[wp]
	rootsVersionMu.Unlock()
	return v
}

func (e *Engine) workspaceRootsWithVersion() ([]WorkspaceRoot, uint64) {
	if e == nil {
		return nil, 0
	}
	e.rootsMu.RLock()
	out := make([]WorkspaceRoot, len(e.roots))
	copy(out, e.roots)
	ver := e.workspaceRootsVersionLocked()
	e.rootsMu.RUnlock()
	if len(out) == 0 && e.rootDir != "" {
		return []WorkspaceRoot{{Name: workspaceRootBaseName(e.rootDir), Dir: e.rootDir}}, ver
	}
	return out, ver
}

// WorkspaceRoot represents one top-level project directory attached to the
// current Engine (roots[0] is the primary root; roots[1..] are additional
// folders attached in multi-root workspace mode).
type WorkspaceRoot struct {
	Name      string      `json:"name"` // Unique display/virtual-path alias (never contains '/')
	Dir       string      `json:"dir"`  // Clean absolute path on disk
	identity  os.FileInfo // Directory identity at attach time, before any symlink retargeting.
	attachSeq uint64      // Monotonic attach sequence assigned on AddWorkspaceRoot (0 for primary root).
}

// WorkspaceRoots returns a snapshot copy of all directories attached to this Engine.
func (e *Engine) WorkspaceRoots() []WorkspaceRoot {
	e.rootsMu.RLock()
	out := make([]WorkspaceRoot, len(e.roots))
	copy(out, e.roots)
	e.rootsMu.RUnlock()
	if len(out) == 0 && e.rootDir != "" {
		return []WorkspaceRoot{{Name: workspaceRootBaseName(e.rootDir), Dir: e.rootDir}}
	}
	return out
}

// IsMultiRoot reports whether more than one root folder is attached to the workspace.
func (e *Engine) IsMultiRoot() bool {
	e.rootsMu.RLock()
	n := len(e.roots)
	e.rootsMu.RUnlock()
	return n > 1
}

// ExtraRootDirs returns the clean absolute paths of attached secondary folders (roots[1..]).
func (e *Engine) ExtraRootDirs() []string {
	roots := e.WorkspaceRoots()
	if len(roots) <= 1 {
		return nil
	}
	out := make([]string, 0, len(roots)-1)
	for _, r := range roots[1:] {
		out = append(out, r.Dir)
	}
	return out
}

func workspaceRootBaseName(dir string) string {
	base := strings.TrimSpace(filepath.Base(filepath.Clean(dir)))
	base = strings.ReplaceAll(base, "/", "_")
	base = strings.ReplaceAll(base, "\\", "_")
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "workspace"
	}
	return base
}

func uniqueWorkspaceRootName(dir string, existing []WorkspaceRoot) string {
	taken := make(map[string]bool, len(existing))
	for _, r := range existing {
		taken[strings.ToLower(r.Name)] = true
	}
	base := workspaceRootBaseName(dir)
	if !taken[strings.ToLower(base)] {
		return base
	}
	parent := strings.TrimSpace(filepath.Base(filepath.Dir(filepath.Clean(dir))))
	parent = strings.ReplaceAll(parent, "/", "_")
	parent = strings.ReplaceAll(parent, "\\", "_")
	if parent != "" && parent != "." && parent != string(filepath.Separator) {
		cand := fmt.Sprintf("%s (%s)", base, parent)
		if !taken[strings.ToLower(cand)] {
			return cand
		}
	}
	for i := 2; i <= 999; i++ {
		cand := fmt.Sprintf("%s (%d)", base, i)
		if !taken[strings.ToLower(cand)] {
			return cand
		}
	}
	return base
}

func joinRawDirRel(base, rel string) string {
	if rel == "" {
		return base
	}
	if filepath.IsAbs(rel) {
		return rel
	}
	if base == "" {
		return rel
	}
	last := base[len(base)-1]
	if os.IsPathSeparator(last) || last == '/' {
		return base + rel
	}
	return base + string(os.PathSeparator) + rel
}

func splitTrailingGoEllipsis(p string) (base string, hasEllipsis bool) {
	if p == "..." {
		return "", true
	}
	if p == "./..." || p == `.`+string(os.PathSeparator)+`...` {
		return ".", true
	}
	if strings.HasSuffix(p, "/...") || strings.HasSuffix(p, `\...`) {
		return p[:len(p)-4], true
	}
	return p, false
}

func formatLocalGoPkg(localRel string, hasEllipsis bool) string {
	if hasEllipsis {
		if localRel == "" {
			return "./..."
		}
		return "./" + localRel + "/..."
	}
	if localRel == "" {
		return "."
	}
	return "./" + localRel
}

func firstPathSegment(p string) string {
	s := filepath.ToSlash(p)
	s = strings.TrimPrefix(s, "./")
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		return s[:idx]
	}
	return s
}

func sameDirPath(a, b string) bool {
	if isEmptyEnginePath(a) || isEmptyEnginePath(b) {
		return false
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(ia, ib)
	}
	if (errA == nil && os.IsNotExist(errB)) || (errB == nil && os.IsNotExist(errA)) {
		return false
	}
	ra, okA := canonicalizePathWithAncestors(a)
	rb, okB := canonicalizePathWithAncestors(b)
	if okA && okB && !isEmptyEnginePath(ra) && !isEmptyEnginePath(rb) {
		return ra == rb
	}
	if !containsEngineDotDot(a) && !containsEngineDotDot(b) {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return a == b
}

func pathWithinDir(dir, target string) (string, bool) {
	dir = filepath.Clean(dir)
	target = filepath.Clean(target)
	rel, err := filepath.Rel(dir, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	return filepath.ToSlash(rel), true
}

// RootForAbsPath returns the owning WorkspaceRoot (longest lexical prefix match
// for clean paths without "..", falling back to physical canonical match for
// indirect/canonicalized paths) and the root-local slash-separated relative
// path ("" if absPath equals the root itself). Preserving lexical relative
// paths beneath a matched root lets callers such as CheckWorkspaceFileWrite and
// chatPatchTarget detect symlinks inside a root rather than silently rewriting
// them. Multi-root selectors (ResolveWorkspaceRoot / ResolveRootAndPackage /
// ResolveGitTarget) resolve symlinks and ".." physically first via
// matchWorkspaceRootByAbsPath.
func (e *Engine) rootForAbsPathInList(roots []WorkspaceRoot, absPath string) (WorkspaceRoot, string, bool) {
	if isEmptyEnginePath(absPath) || !filepath.IsAbs(absPath) {
		return WorkspaceRoot{}, "", false
	}
	if !containsEngineDotDot(absPath) {
		clean := filepath.Clean(absPath)
		var best WorkspaceRoot
		var bestRel string
		bestLen := -1
		for _, r := range roots {
			if rel, ok := pathWithinDir(r.Dir, clean); ok {
				if len(r.Dir) > bestLen {
					best = r
					bestRel = rel
					bestLen = len(r.Dir)
				}
			}
		}
		if bestLen >= 0 {
			return best, bestRel, true
		}
	}
	return e.matchWorkspaceRootByAbsPath(roots, absPath)
}

func (e *Engine) RootForAbsPath(absPath string) (WorkspaceRoot, string, bool) {
	if isEmptyEnginePath(absPath) || !filepath.IsAbs(absPath) {
		return WorkspaceRoot{}, "", false
	}
	return e.rootForAbsPathInList(e.WorkspaceRoots(), absPath)
}

// RootDirForPath returns the owning workspace root directory for absPath,
// falling back to the primary root e.rootDir when absPath is outside all roots.
func (e *Engine) RootDirForPath(absPath string) string {
	if r, _, ok := e.RootForAbsPath(absPath); ok {
		return r.Dir
	}
	return e.rootDir
}

// IsWorkspaceRootRel reports whether a virtual relative path names a top-level
// attached workspace root directory in multi-root mode (e.g. "harbor" or "gode").
func (e *Engine) IsWorkspaceRootRel(rel string) (WorkspaceRoot, bool) {
	roots := e.WorkspaceRoots()
	if len(roots) <= 1 {
		return WorkspaceRoot{}, false
	}
	clean := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(rel)), "/")
	if clean == "" || strings.Contains(clean, "/") {
		return WorkspaceRoot{}, false
	}
	for _, r := range roots {
		if r.Name == clean {
			return r, true
		}
	}
	return WorkspaceRoot{}, false
}

// VirtualRelPath formats absPath as a workspace-relative slash path:
//   - Single-root mode: path relative to rootDir (e.g. "cmd/main.go")
//   - Multi-root mode: "<rootAlias>/<localRel>" (e.g. "gode/cmd/main.go") or "<rootAlias>"
//
// Paths outside all attached roots fall back to relative-to-primary-root.
func (e *Engine) VirtualRelPath(absPath string) string {
	clean := safeCleanEnginePath(absPath)
	roots := e.WorkspaceRoots()
	if len(roots) <= 1 {
		rel, err := filepath.Rel(e.rootDir, clean)
		if err != nil {
			return clean
		}
		return filepath.ToSlash(rel)
	}
	if r, localRel, ok := e.RootForAbsPath(absPath); ok {
		if localRel == "" {
			return r.Name
		}
		return r.Name + "/" + localRel
	}
	rel, err := filepath.Rel(e.rootDir, clean)
	if err != nil {
		return clean
	}
	return filepath.ToSlash(rel)
}

// AddWorkspaceRoot attaches an additional project directory to the live Engine.
// Returns (root, true, nil) when newly added, or (existing, false, nil) if already present.
func (e *Engine) AddWorkspaceRoot(dir string) (WorkspaceRoot, bool, error) {
	if isEmptyEnginePath(dir) {
		return WorkspaceRoot{}, false, errors.New("目录路径不能为空")
	}
	var absDir string
	if containsEngineDotDot(dir) {
		rawAbs := makeAbsRawEnginePath(dir)
		resolved, ok := canonicalizePathWithAncestors(rawAbs)
		if !ok || isEmptyEnginePath(resolved) {
			return WorkspaceRoot{}, false, fmt.Errorf("resolve workspace root %q: cannot resolve path physically", dir)
		}
		absDir = resolved
	} else {
		var err error
		absDir, err = filepath.Abs(dir)
		if err != nil {
			return WorkspaceRoot{}, false, fmt.Errorf("resolve workspace root: %w", err)
		}
		absDir = filepath.Clean(absDir)
	}
	info, err := fsident.Stat(absDir)
	if err != nil {
		return WorkspaceRoot{}, false, fmt.Errorf("无法打开目录: %w", err)
	}
	if !info.IsDir() {
		absDir = filepath.Dir(absDir)
		info, err = fsident.Stat(absDir)
		if err != nil {
			return WorkspaceRoot{}, false, err
		}
	}

	e.rootsMu.Lock()
	for _, r := range e.roots {
		if sameDirPath(r.Dir, absDir) {
			e.rootsMu.Unlock()
			return r, false, nil
		}
	}
	ver := bumpEngineRootsVersionLocked(e)
	root := WorkspaceRoot{
		Name:      uniqueWorkspaceRootName(absDir, e.roots),
		Dir:       absDir,
		identity:  info,
		attachSeq: ver,
	}
	e.roots = append(e.roots, root)
	e.rootsMu.Unlock()

	e.refreshOpenDocRelPaths()
	e.invalidateEditorConfigCache()
	e.restartWatcherIfRunning()
	e.notifyChange()
	return root, true, nil
}

// UnsavedFileInDirectory also checks editor buffers opened by diffs and
// agent tools, even when the document has no visible editor tab.
// Documents whose owning physical root has drifted are evicted/detached so a
// swapped repository never inherits stale unsaved buffers from a previous root.
func (e *Engine) UnsavedFileInDirectory(dir string) string {
	type cand struct {
		path   string
		doc    *Document
		origin DocumentOrigin
		ver    uint64
	}
	e.mu.RLock()
	var cands []cand
	for path, doc := range e.docs {
		if doc != nil && doc.Buffer != nil && doc.Buffer.Modified() {
			if _, ok := pathWithinDir(dir, path); ok {
				doc.mu.Lock()
				orig := doc.origin
				doc.mu.Unlock()
				cands = append(cands, cand{
					path:   path,
					doc:    doc,
					origin: orig,
					ver:    doc.Buffer.Version(),
				})
			}
		}
	}
	e.mu.RUnlock()
	for _, c := range cands {
		if c.doc.IsDetached() || e.verifyDocumentOrigin(c.origin, c.path) != nil {
			e.evictDriftedDocument(c.path, c.doc, c.origin, c.ver)
			continue
		}
		if c.doc.Buffer.Modified() {
			return c.path
		}
	}
	return ""
}

// RemoveWorkspaceRoot detaches a previously added secondary project folder from
// the workspace (closing open docs and per-root LSP clients belonging to it).
// The primary root (roots[0]) cannot be detached; switch workspace instead.
func (e *Engine) RemoveWorkspaceRoot(dir string) error {
	if isEmptyEnginePath(dir) {
		return errors.New("目录路径不能为空")
	}
	var absDir string
	if containsEngineDotDot(dir) {
		rawAbs := makeAbsRawEnginePath(dir)
		if resolved, ok := canonicalizePathWithAncestors(rawAbs); ok && !isEmptyEnginePath(resolved) {
			absDir = resolved
		} else {
			absDir = rawAbs
		}
	} else {
		var err error
		absDir, err = filepath.Abs(dir)
		if err != nil {
			absDir = filepath.Clean(dir)
		}
		absDir = filepath.Clean(absDir)
	}

	var removed WorkspaceRoot
	e.rootsMu.Lock()
	idx := -1
	for i, r := range e.roots {
		if sameDirPath(r.Dir, absDir) {
			idx = i
			break
		}
	}
	if idx < 0 {
		e.rootsMu.Unlock()
		return errors.New("该目录不在当前工作区中")
	}
	if idx == 0 {
		e.rootsMu.Unlock()
		return errors.New("无法移除主项目根目录")
	}
	removed = e.roots[idx]
	e.roots = append(e.roots[:idx], e.roots[idx+1:]...)
	bumpEngineRootsVersionLocked(e)
	e.rootsMu.Unlock()

	// A symlink in a retained root may have referred to this mount.
	e.releaseEditorFiles(nil, removed.Dir)

	// Close open documents & clear diagnostics inside the removed root.
	prefix := removed.Dir + string(os.PathSeparator)
	e.mu.RLock()
	var toClose []string
	for k := range e.docs {
		if k == removed.Dir || strings.HasPrefix(k, prefix) {
			toClose = append(toClose, k)
		}
	}
	e.mu.RUnlock()
	for _, k := range toClose {
		e.CloseDocument(k)
	}
	e.mu.Lock()
	for k := range e.diags {
		if k == removed.Dir || strings.HasPrefix(k, prefix) {
			delete(e.diags, k)
		}
	}
	aiRemoved := false
	for k := range e.aiEdited {
		if k == removed.Dir || strings.HasPrefix(k, prefix) {
			delete(e.aiEdited, k)
			aiRemoved = true
		}
	}
	for k := range e.aiBaselines {
		if k == removed.Dir || strings.HasPrefix(k, prefix) {
			delete(e.aiBaselines, k)
			aiRemoved = true
		}
	}
	e.mu.Unlock()
	if aiRemoved {
		e.scheduleCheckpointSave()
	}

	e.closeLSPsForRoot(removed.Dir)
	e.refreshOpenDocRelPaths()
	e.invalidateEditorConfigCache()
	e.restartWatcherIfRunning()
	e.notifyChange()
	return nil
}

// ListWorkspaceRoots implements engine.Service, returning all directories attached to this workspace.
func (e *Engine) ListWorkspaceRoots(_ context.Context) ([]WorkspaceRoot, error) {
	return e.WorkspaceRoots(), nil
}

func (e *Engine) matchWorkspaceRootByAbsPath(roots []WorkspaceRoot, rawAbs string) (WorkspaceRoot, string, bool) {
	if isEmptyEnginePath(rawAbs) || !filepath.IsAbs(rawAbs) {
		return WorkspaceRoot{}, "", false
	}
	// Resolve symlinks and ".." physically FIRST (never calling lexical
	// filepath.Clean on rawAbs beforehand) so indirect paths like
	// "base/link/../app" map to their true physical target and symlinks
	// pointing outside registered roots are never falsely matched by lexical
	// prefix.
	canonAbs, okCanon := canonicalizePathWithAncestors(rawAbs)
	if !okCanon || isEmptyEnginePath(canonAbs) {
		return WorkspaceRoot{}, "", false
	}
	if !leadsToSameFile(rawAbs, canonAbs) {
		return WorkspaceRoot{}, "", false
	}
	var best WorkspaceRoot
	var bestRel string
	bestLen := -1
	for _, r := range roots {
		canonRoot, okRoot := canonicalizePathWithAncestors(r.Dir)
		if !okRoot || isEmptyEnginePath(canonRoot) {
			continue
		}
		if rel, ok := pathWithinDir(canonRoot, canonAbs); ok {
			if len(canonRoot) > bestLen {
				best = r
				bestRel = rel
				bestLen = len(canonRoot)
			}
		}
	}
	if bestLen >= 0 {
		return best, bestRel, true
	}
	return WorkspaceRoot{}, "", false
}

func pathWithinRootOrCanonical(rootDir, absPath string) (string, bool) {
	canonRoot, okRoot := canonicalizePathWithAncestors(rootDir)
	canonAbs, okAbs := canonicalizePathWithAncestors(absPath)
	if !okRoot || !okAbs || isEmptyEnginePath(canonRoot) || isEmptyEnginePath(canonAbs) {
		return "", false
	}
	if !leadsToSameFile(absPath, canonAbs) {
		return "", false
	}
	return pathWithinDir(canonRoot, canonAbs)
}

func workspaceRootNamesList(roots []WorkspaceRoot) string {
	names := make([]string, 0, len(roots))
	for _, r := range roots {
		names = append(names, r.Name)
	}
	return strings.Join(names, ", ")
}

// ResolveWorkspaceRoot resolves an optional root selector (empty for primary root,
// root alias such as "beta", clean/symlink root directory, any absolute path inside
// a root, or a virtual relative path prefixed with "<rootName>/") into a WorkspaceRoot.
// Symlinks and ".." segments are resolved physically BEFORE matching registered roots,
// and paths resolving outside all registered roots are rejected.
func (e *Engine) ResolveWorkspaceRoot(selector string) (WorkspaceRoot, error) {
	roots := e.WorkspaceRoots()
	if len(roots) == 0 {
		return WorkspaceRoot{}, errors.New("workspace has no root directory")
	}
	if isEmptyEnginePath(selector) {
		return roots[0], nil
	}
	// Match raw absolute paths (preserving trailing/leading spaces like ".../app "
	// or symlink ".../link ") BEFORE trimming whitespace, and never fall back to
	// trimming an unmatched absolute path onto a sibling root like ".../app".
	if filepath.IsAbs(selector) {
		if r, _, ok := e.matchWorkspaceRootByAbsPath(roots, selector); ok {
			return r, nil
		}
		return WorkspaceRoot{}, fmt.Errorf("unknown workspace root %q (available: %s)", selector, workspaceRootNamesList(roots))
	}

	// Leading-whitespace-padded absolute path (preserving any trailing space).
	if trimLeft := strings.TrimLeft(selector, " \t\r\n"); filepath.IsAbs(trimLeft) {
		if r, _, ok := e.matchWorkspaceRootByAbsPath(roots, trimLeft); ok {
			return r, nil
		}
		return WorkspaceRoot{}, fmt.Errorf("unknown workspace root %q (available: %s)", selector, workspaceRootNamesList(roots))
	}

	// Check raw virtual relative "<rootName>/<rest>" before trimming so trailing
	// spaces inside <rest> are preserved and resolved physically.
	rawSlash := filepath.ToSlash(selector)
	rawTrimmed := strings.TrimPrefix(rawSlash, "./")
	if idx := strings.IndexByte(rawTrimmed, '/'); idx > 0 {
		prefix := rawTrimmed[:idx]
		rest := rawTrimmed[idx+1:]
		for _, r := range roots {
			if r.Name == prefix || strings.EqualFold(r.Name, prefix) {
				if rest == "" || rest == "." {
					return r, nil
				}
				cand := joinRawDirRel(r.Dir, filepath.FromSlash(rest))
				if matched, _, ok := e.matchWorkspaceRootByAbsPath(roots, cand); ok {
					return matched, nil
				}
				return WorkspaceRoot{}, fmt.Errorf("workspace root %q resolves outside registered roots (available: %s)", selector, workspaceRootNamesList(roots))
			}
		}
	}

	sel := strings.TrimSpace(selector)
	if sel == "" || sel == "." {
		return roots[0], nil
	}
	cleanSlash := strings.TrimSuffix(filepath.ToSlash(sel), "/")
	// 1. Exact alias match.
	for _, r := range roots {
		if r.Name == cleanSlash {
			return r, nil
		}
	}
	// 2. Case-insensitive alias match.
	for _, r := range roots {
		if strings.EqualFold(r.Name, cleanSlash) {
			return r, nil
		}
	}
	// 3. Trimmed virtual relative path prefixed with "<rootName>/..." (or "./<rootName>/...").
	trimmed := strings.TrimPrefix(cleanSlash, "./")
	if idx := strings.IndexByte(trimmed, '/'); idx > 0 {
		prefix := trimmed[:idx]
		rest := trimmed[idx+1:]
		for _, r := range roots {
			if r.Name == prefix || strings.EqualFold(r.Name, prefix) {
				if rest == "" || rest == "." {
					return r, nil
				}
				cand := joinRawDirRel(r.Dir, filepath.FromSlash(rest))
				if matched, _, ok := e.matchWorkspaceRootByAbsPath(roots, cand); ok {
					return matched, nil
				}
				return WorkspaceRoot{}, fmt.Errorf("workspace root %q resolves outside registered roots (available: %s)", selector, workspaceRootNamesList(roots))
			}
		}
	}
	// 4. Relative filesystem path (e.g. "./link/../app") resolved physically
	// against the primary root when it refers to an existing directory/symlink.
	if strings.ContainsAny(selector, "/\\") || containsEngineDotDot(selector) {
		cand := joinRawDirRel(roots[0].Dir, filepath.FromSlash(rawSlash))
		if _, statErr := os.Stat(cand); statErr == nil {
			if matched, _, ok := e.matchWorkspaceRootByAbsPath(roots, cand); ok {
				return matched, nil
			}
			return WorkspaceRoot{}, fmt.Errorf("workspace root %q resolves outside registered roots (available: %s)", selector, workspaceRootNamesList(roots))
		}
	}
	return WorkspaceRoot{}, fmt.Errorf("unknown workspace root %q (available: %s)", selector, workspaceRootNamesList(roots))
}

func resolvePkgInTargetRoot(target WorkspaceRoot, rawPkg string) (string, error) {
	if isEmptyEnginePath(rawPkg) {
		return "", nil
	}
	rawIsAbs := filepath.IsAbs(rawPkg)
	pkg := rawPkg
	if !rawIsAbs {
		trimLeft := strings.TrimLeft(rawPkg, " \t\r\n")
		if filepath.IsAbs(trimLeft) {
			pkg = trimLeft
			rawIsAbs = true
		} else {
			pkg = strings.TrimSpace(rawPkg)
		}
	}
	if pkg == "" {
		return "", nil
	}
	if rawIsAbs {
		basePath, hasEllipsis := splitTrailingGoEllipsis(pkg)
		localRel, ok := pathWithinRootOrCanonical(target.Dir, basePath)
		if !ok {
			return "", fmt.Errorf("package path %q resolves outside workspace root %q", rawPkg, target.Name)
		}
		return formatLocalGoPkg(localRel, hasEllipsis), nil
	}

	slash := filepath.ToSlash(pkg)
	trimmed := strings.TrimPrefix(slash, "./")
	if trimmed == target.Name {
		return ".", nil
	}
	if strings.HasPrefix(trimmed, target.Name+"/") {
		rest := strings.TrimPrefix(trimmed, target.Name+"/")
		if rest == "" || rest == "." {
			return ".", nil
		}
		if rest == "..." {
			return "./...", nil
		}
		pkg = "./" + rest
	}

	if pkg == "." || pkg == "./..." || pkg == "..." {
		return pkg, nil
	}
	relBase, hasEllipsis := splitTrailingGoEllipsis(pkg)
	if relBase == "" || relBase == "." {
		return formatLocalGoPkg("", hasEllipsis), nil
	}
	isFSRel := strings.HasPrefix(pkg, "./") || strings.HasPrefix(pkg, "../") || pkg == ".." || containsEngineDotDot(relBase)
	if !isFSRel {
		firstSeg := firstPathSegment(relBase)
		if firstSeg != "" {
			if _, lErr := os.Lstat(joinRawDirRel(target.Dir, firstSeg)); lErr == nil {
				isFSRel = true
			}
		}
	}
	if isFSRel {
		cand := joinRawDirRel(target.Dir, filepath.FromSlash(relBase))
		localRel, ok := pathWithinRootOrCanonical(target.Dir, cand)
		if !ok {
			return "", fmt.Errorf("package path %q resolves outside workspace root %q", rawPkg, target.Name)
		}
		return formatLocalGoPkg(localRel, hasEllipsis), nil
	}
	return pkg, nil
}

// ResolveRootAndPackage resolves an optional root selector and Go package pattern
// (such as "./...", "./sub", "beta/...", "./beta/sub", or an absolute path inside a root)
// into the owning WorkspaceRoot and root-local package pattern. Symlinks and ".."
// segments are resolved physically BEFORE matching registered roots, and paths
// resolving outside all registered roots are rejected.
func (e *Engine) ResolveRootAndPackage(rootSelector, pkg string) (WorkspaceRoot, string, error) {
	if !isEmptyEnginePath(rootSelector) {
		target, err := e.ResolveWorkspaceRoot(rootSelector)
		if err != nil {
			return WorkspaceRoot{}, "", err
		}
		localPkg, err := resolvePkgInTargetRoot(target, pkg)
		if err != nil {
			return WorkspaceRoot{}, "", err
		}
		return target, localPkg, nil
	}

	roots := e.WorkspaceRoots()
	if len(roots) == 0 {
		return WorkspaceRoot{}, strings.TrimSpace(pkg), errors.New("workspace has no root directory")
	}
	if isEmptyEnginePath(pkg) {
		return roots[0], "", nil
	}

	// Absolute path: resolve physically FIRST and reject if outside all registered roots.
	if filepath.IsAbs(pkg) {
		basePath, hasEllipsis := splitTrailingGoEllipsis(pkg)
		if r, localRel, ok := e.matchWorkspaceRootByAbsPath(roots, basePath); ok {
			return r, formatLocalGoPkg(localRel, hasEllipsis), nil
		}
		return WorkspaceRoot{}, "", fmt.Errorf("package path %q is outside registered workspace roots (available: %s)", pkg, workspaceRootNamesList(roots))
	}
	if trimLeft := strings.TrimLeft(pkg, " \t\r\n"); filepath.IsAbs(trimLeft) {
		basePath, hasEllipsis := splitTrailingGoEllipsis(trimLeft)
		if r, localRel, ok := e.matchWorkspaceRootByAbsPath(roots, basePath); ok {
			return r, formatLocalGoPkg(localRel, hasEllipsis), nil
		}
		return WorkspaceRoot{}, "", fmt.Errorf("package path %q is outside registered workspace roots (available: %s)", pkg, workspaceRootNamesList(roots))
	}

	pkgTrim := strings.TrimSpace(pkg)
	if pkgTrim == "" || pkgTrim == "." || pkgTrim == "./..." || pkgTrim == "..." {
		return roots[0], pkgTrim, nil
	}

	// In multi-root mode, allow agents to pass "<rootName>", "./<rootName>",
	// "<rootName>/...", "./<rootName>/...", or "<rootName>/pkg/sub" directly in pkg,
	// while verifying any symlink/".." segment physically stays inside registered roots.
	if len(roots) > 1 {
		slash := filepath.ToSlash(pkgTrim)
		trimmed := strings.TrimPrefix(slash, "./")
		for _, r := range roots {
			if trimmed == r.Name {
				return r, ".", nil
			}
			if strings.HasPrefix(trimmed, r.Name+"/") {
				rest := strings.TrimPrefix(trimmed, r.Name+"/")
				if rest == "" || rest == "." {
					return r, ".", nil
				}
				if rest == "..." {
					return r, "./...", nil
				}
				restBase, hasEllipsis := splitTrailingGoEllipsis(rest)
				cand := joinRawDirRel(r.Dir, filepath.FromSlash(restBase))
				needPhysCheck := containsEngineDotDot(restBase)
				if !needPhysCheck {
					if firstSeg := firstPathSegment(restBase); firstSeg != "" {
						if _, lErr := os.Lstat(joinRawDirRel(r.Dir, firstSeg)); lErr == nil {
							needPhysCheck = true
						}
					}
				}
				if needPhysCheck {
					matched, localRel, ok := e.matchWorkspaceRootByAbsPath(roots, cand)
					if !ok {
						return WorkspaceRoot{}, "", fmt.Errorf("package path %q resolves outside registered workspace roots (available: %s)", pkg, workspaceRootNamesList(roots))
					}
					return matched, formatLocalGoPkg(localRel, hasEllipsis), nil
				}
				return r, formatLocalGoPkg(restBase, hasEllipsis), nil
			}
		}
	}

	// Relative filesystem path against primary root: resolve symlinks and ".."
	// physically before root matching so "./link/../app" selects the true
	// physical root and "./link-external" is rejected.
	relBase, hasEllipsis := splitTrailingGoEllipsis(pkgTrim)
	isFSRel := strings.HasPrefix(pkgTrim, "./") || strings.HasPrefix(pkgTrim, "../") || pkgTrim == ".." || containsEngineDotDot(relBase)
	if !isFSRel && relBase != "" {
		if firstSeg := firstPathSegment(relBase); firstSeg != "" {
			if _, lErr := os.Lstat(joinRawDirRel(roots[0].Dir, firstSeg)); lErr == nil {
				isFSRel = true
			}
		}
	}
	if isFSRel && relBase != "" && relBase != "." {
		cand := joinRawDirRel(roots[0].Dir, filepath.FromSlash(relBase))
		matched, localRel, ok := e.matchWorkspaceRootByAbsPath(roots, cand)
		if !ok {
			return WorkspaceRoot{}, "", fmt.Errorf("package path %q resolves outside registered workspace roots (available: %s)", pkg, workspaceRootNamesList(roots))
		}
		return matched, formatLocalGoPkg(localRel, hasEllipsis), nil
	}

	return roots[0], pkgTrim, nil
}

func trimTrailingSeparatorsKeepRoot(p string) string {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	for len(rest) > 1 && (rest[len(rest)-1] == '/' || rest[len(rest)-1] == filepath.Separator) {
		rest = rest[:len(rest)-1]
	}
	return vol + rest
}

func sameCanonicalRootDir(a, b string) bool {
	ca, okA := canonicalizePathWithAncestors(a)
	cb, okB := canonicalizePathWithAncestors(b)
	if !okA || !okB || isEmptyEnginePath(ca) || isEmptyEnginePath(cb) {
		return false
	}
	return ca == cb
}

func (e *Engine) lexicalWorkspaceRootForAbs(roots []WorkspaceRoot, rawAbs string) (WorkspaceRoot, bool) {
	if isEmptyEnginePath(rawAbs) || !filepath.IsAbs(rawAbs) || containsEngineDotDot(rawAbs) {
		return WorkspaceRoot{}, false
	}
	cleanAbs := safeCleanEnginePath(rawAbs)
	var best WorkspaceRoot
	bestLen := -1
	for _, r := range roots {
		rClean := safeCleanEnginePath(r.Dir)
		if rClean == "" {
			continue
		}
		if _, ok := pathWithinDir(rClean, cleanAbs); ok && len(rClean) > bestLen {
			best = r
			bestLen = len(rClean)
		}
		if canonRoot, okCanon := canonicalizePathWithAncestors(r.Dir); okCanon && canonRoot != rClean {
			if _, ok := pathWithinDir(canonRoot, cleanAbs); ok && len(canonRoot) > bestLen {
				best = r
				bestLen = len(canonRoot)
			}
		}
	}
	if bestLen >= 0 {
		return best, true
	}
	return WorkspaceRoot{}, false
}

// resolveGitAbsPathPreservingLeafSymlink resolves an absolute candidate path
// for Git operations by walking parent components physically (never lexically
// folding "<symlink>/..") while preserving leaf symlinks via os.Lstat.
func (e *Engine) resolveGitAbsPathPreservingLeafSymlink(roots []WorkspaceRoot, targetFilter *WorkspaceRoot, rawAbs string, origArg string) (WorkspaceRoot, string, error) {
	if isEmptyEnginePath(rawAbs) || !filepath.IsAbs(rawAbs) {
		return WorkspaceRoot{}, "", fmt.Errorf("path %q is outside registered workspace roots", origArg)
	}
	canonRoots := make([]string, len(roots))
	for i, r := range roots {
		if c, ok := canonicalizePathWithAncestors(r.Dir); ok {
			canonRoots[i] = c
		}
	}
	wr, err := e.walkGitPath(context.Background(), roots, canonRoots, targetFilter, -1, rawAbs, origArg)
	if err != nil {
		return WorkspaceRoot{}, "", err
	}
	return wr.Root, wr.LocalRel, nil
}

// ResolveGitTarget resolves an optional root selector and file path (virtual relative,
// root-local relative, or absolute) into the target WorkspaceRoot and clean repo-local
// slash relative path for Git operations, preserving Git's leaf-symlink semantics
// and physically validating every parent component against cross-root traversal.
func (e *Engine) ResolveGitTarget(rootSelector, pathOrRel string) (WorkspaceRoot, string, error) {
	roots := e.WorkspaceRoots()
	if len(roots) == 0 {
		return WorkspaceRoot{}, "", errors.New("workspace has no root directory")
	}
	canonRoots := make([]string, len(roots))
	for i, r := range roots {
		if c, ok := canonicalizePathWithAncestors(r.Dir); ok {
			canonRoots[i] = c
		}
	}
	ctx := context.Background()

	if !isEmptyEnginePath(rootSelector) {
		target, err := e.ResolveWorkspaceRoot(rootSelector)
		if err != nil {
			return WorkspaceRoot{}, "", err
		}
		targetIdx := -1
		for i, r := range roots {
			if sameCanonicalRootDir(r.Dir, target.Dir) {
				targetIdx = i
				break
			}
		}
		if pathOrRel == "" {
			return target, "", nil
		}
		if strings.TrimSpace(pathOrRel) == "" {
			if onDisk, inIdx, _, _ := entryExistsOnDiskOrIndex(ctx, target.Dir, pathOrRel, false); onDisk || inIdx {
				return target, filepath.ToSlash(pathOrRel), nil
			}
			return target, "", nil
		}
		if filepath.IsAbs(pathOrRel) {
			return e.resolveGitAbsPathPreservingLeafSymlink(roots, &target, pathOrRel, pathOrRel)
		}
		relRaw := stripLeadingDotSlashRaw(pathOrRel)
		if relRaw == "" || isExplicitDotWholeRepo(relRaw) {
			return target, "", nil
		}
		slash := filepath.ToSlash(relRaw)
		if slash == target.Name || slash == target.Name+"/" {
			onDisk, inIdx, _, _ := entryExistsOnDiskOrIndex(ctx, target.Dir, target.Name, false)
			if !onDisk && !inIdx {
				return target, "", nil
			}
		}
		if strings.HasPrefix(slash, target.Name+"/") {
			rest := strings.TrimPrefix(slash, target.Name+"/")
			onDisk, inIdx, _, _ := entryExistsOnDiskOrIndex(ctx, target.Dir, target.Name, false)
			if !onDisk && !inIdx {
				if rest == "" || rest == "." {
					return target, "", nil
				}
				relRaw = filepath.FromSlash(rest)
			}
		} else if idx := strings.IndexByte(slash, '/'); idx > 0 {
			prefix := slash[:idx]
			for _, other := range roots {
				if other.Name == prefix && !sameCanonicalRootDir(other.Dir, target.Dir) {
					onDisk, inIdx, _, _ := entryExistsOnDiskOrIndex(ctx, target.Dir, prefix, false)
					if !onDisk && !inIdx {
						return WorkspaceRoot{}, "", fmt.Errorf("path %q belongs to workspace root %q, outside %q", pathOrRel, other.Name, target.Name)
					}
				}
			}
		}
		if targetIdx < 0 {
			cand := joinRawDirRel(target.Dir, relRaw)
			return e.resolveGitAbsPathPreservingLeafSymlink(roots, &target, cand, pathOrRel)
		}
		wr, err := e.walkGitPath(ctx, roots, canonRoots, &target, targetIdx, relRaw, pathOrRel)
		if err != nil {
			return WorkspaceRoot{}, "", err
		}
		return wr.Root, wr.LocalRel, nil
	}

	if pathOrRel == "" {
		return roots[0], "", nil
	}
	if strings.TrimSpace(pathOrRel) == "" {
		if onDisk, inIdx, _, _ := entryExistsOnDiskOrIndex(ctx, roots[0].Dir, pathOrRel, false); onDisk || inIdx {
			return roots[0], filepath.ToSlash(pathOrRel), nil
		}
		return roots[0], "", nil
	}
	if filepath.IsAbs(pathOrRel) {
		return e.resolveGitAbsPathPreservingLeafSymlink(roots, nil, pathOrRel, pathOrRel)
	}
	relRaw := stripLeadingDotSlashRaw(pathOrRel)
	if relRaw == "" || isExplicitDotWholeRepo(relRaw) {
		return roots[0], "", nil
	}
	slash := filepath.ToSlash(relRaw)
	if idx := strings.IndexByte(slash, '/'); idx > 0 {
		prefix := slash[:idx]
		rest := slash[idx+1:]
		for i := range roots {
			if roots[i].Name == prefix {
				primaryOnDisk, primarySubInIdx, _, _ := entryExistsOnDiskOrIndex(ctx, roots[0].Dir, slash, false)
				primaryHeadOnDisk, _, _, _ := entryExistsOnDiskOrIndex(ctx, roots[0].Dir, prefix, false)
				if !primaryOnDisk && !primarySubInIdx && !primaryHeadOnDisk {
					if rest == "" || rest == "." {
						return roots[i], "", nil
					}
					rCopy := roots[i]
					wr, err := e.walkGitPath(ctx, roots, canonRoots, &rCopy, i, filepath.FromSlash(rest), pathOrRel)
					if err != nil {
						return WorkspaceRoot{}, "", err
					}
					return wr.Root, wr.LocalRel, nil
				}
			}
		}
	} else {
		for i := range roots {
			if roots[i].Name == slash {
				onDisk, inIdx, _, _ := entryExistsOnDiskOrIndex(ctx, roots[0].Dir, slash, false)
				if !onDisk && !inIdx {
					return roots[i], "", nil
				}
			}
		}
	}
	wr, err := e.walkGitPath(ctx, roots, canonRoots, nil, 0, relRaw, pathOrRel)
	if err != nil {
		return WorkspaceRoot{}, "", err
	}
	return wr.Root, wr.LocalRel, nil
}

// refreshOpenDocRelPaths updates cached doc.RelPath on all open Documents when
// transitioning between single-root and multi-root modes.
func (e *Engine) refreshOpenDocRelPaths() {
	e.mu.RLock()
	docs := make([]*Document, 0, len(e.docs))
	for _, d := range e.docs {
		docs = append(docs, d)
	}
	e.mu.RUnlock()
	for _, d := range docs {
		newRel := e.VirtualRelPath(d.AbsPath)
		d.SetRelPath(newRel)
	}
}

// RootIdentity captures the immutable physical filesystem and Git-admin
// identity of a workspace root at a point in time, without freezing commit OIDs
// or branch names so normal file edits and named-branch commits remain valid
// while directory replacement, symlink retargeting, Git repo swapping, or
// remove-and-readd under the same alias/path are reliably detected.
type RootIdentity struct {
	RootID             string      // canonical root alias / Name
	RootsVersion       uint64      // Engine.WorkspaceRootsVersion() at capture time
	RawDir             string      // raw registered root path
	CanonDir           string      // canonical physical path via EvalSymlinks
	DirInfo            os.FileInfo // os.SameFile baseline for CanonDir / RawDir
	HasGit             bool        // true iff root had Git metadata at capture time
	DotGitInfo         os.FileInfo // os.Lstat baseline of .git entry
	GitDir             string      // canonical resolved Git admin directory
	CommonDir          string      // canonical resolved Git common directory
	WorktreeInstanceID string      // Gode worktree instance marker if present
	Active             bool        // true iff populated by CaptureRootIdentity

	attachSeq     uint64
	registered    bool
	engineRef     *Engine
	rawDirInfo    os.FileInfo
	dotGitPath    string
	dotGitRaw     string
	gitDirInfo    os.FileInfo
	commonDirInfo os.FileInfo
}

func sameOptionalFileInfo(a, b os.FileInfo) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return os.SameFile(a, b)
}

func resolveRootCommonDir(gitDir string) (string, os.FileInfo) {
	if isEmptyEnginePath(gitDir) {
		return "", nil
	}
	commonDir := gitDir
	if raw, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		if rel := strings.TrimSpace(string(raw)); rel != "" {
			cand := rel
			if !filepath.IsAbs(cand) {
				cand = filepath.Join(gitDir, cand)
			}
			if eval, eErr := filepath.EvalSymlinks(cand); eErr == nil && !isEmptyEnginePath(eval) {
				commonDir = filepath.Clean(eval)
			} else {
				commonDir = filepath.Clean(cand)
			}
		}
	}
	info, _ := fsident.Stat(commonDir)
	return commonDir, info
}

// SamePhysicalRoot reports whether id and other refer to the exact same
// physical workspace root directory, registration generation (when registered),
// and Git-admin identity (without requiring identical branch or commit OID).
func (id RootIdentity) SamePhysicalRoot(other RootIdentity) bool {
	if !id.Active || !other.Active {
		return false
	}
	if id.DirInfo == nil || other.DirInfo == nil {
		return false
	}
	if isEmptyEnginePath(id.CanonDir) || id.CanonDir != other.CanonDir {
		return false
	}
	if !os.SameFile(id.DirInfo, other.DirInfo) {
		return false
	}
	if id.registered && other.registered {
		if id.RootID != other.RootID || id.attachSeq != other.attachSeq {
			return false
		}
	}
	if id.HasGit != other.HasGit {
		return false
	}
	if !id.HasGit {
		return true
	}
	if id.GitDir != other.GitDir || id.CommonDir != other.CommonDir || id.WorktreeInstanceID != other.WorktreeInstanceID {
		return false
	}
	if id.dotGitPath != other.dotGitPath || id.dotGitRaw != other.dotGitRaw {
		return false
	}
	if !sameOptionalFileInfo(id.DotGitInfo, other.DotGitInfo) ||
		!sameOptionalFileInfo(id.gitDirInfo, other.gitDirInfo) ||
		!sameOptionalFileInfo(id.commonDirInfo, other.commonDirInfo) {
		return false
	}
	return true
}

func (e *Engine) findRegisteredRootForSelector(roots []WorkspaceRoot, selector string) (WorkspaceRoot, bool) {
	if isEmptyEnginePath(selector) || len(roots) == 0 {
		return WorkspaceRoot{}, false
	}
	if !filepath.IsAbs(selector) {
		trimmed := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(selector)), "/")
		for _, r := range roots {
			if r.Name == selector || r.Name == trimmed {
				return r, true
			}
		}
		return WorkspaceRoot{}, false
	}
	// Exact lexical match BEFORE physical canonical match so a symlinked root
	// entry (e.g. peer -> third) still resolves to its own registered entry.
	cleanSel := safeCleanEnginePath(selector)
	for _, r := range roots {
		if safeCleanEnginePath(r.Dir) == cleanSel {
			return r, true
		}
	}
	for _, r := range roots {
		if sameDirPath(r.Dir, selector) || sameCanonicalRootDir(r.Dir, selector) {
			return r, true
		}
	}
	return WorkspaceRoot{}, false
}

const maxRootSnapshotAttempts = 3

func (e *Engine) captureRootIdentityPhysical(rootID, rawDir string, rootsVer, attachSeq uint64, registered bool) (RootIdentity, error) {
	phys, err := gitidentity.CapturePhysical(rawDir)
	if err != nil {
		return RootIdentity{}, err
	}
	id := RootIdentity{
		RootID:       rootID,
		RootsVersion: rootsVer,
		RawDir:       rawDir,
		CanonDir:     phys.CanonDir(),
		DirInfo:      phys.CanonDirInfo(),
		Active:       true,
		attachSeq:    attachSeq,
		registered:   registered,
		engineRef:    e,
		rawDirInfo:   phys.RawDirInfo(),
	}

	dotGitPath, gitDir, gitDirInfo, dotGitRaw, found, gitErr := gitidentity.ResolveGitDir(id.CanonDir, false)
	if gitErr != nil {
		return RootIdentity{}, fmt.Errorf("capture git identity for root %q: %w", rawDir, gitErr)
	}
	if found {
		dotGitInfo, lErr := fsident.Lstat(dotGitPath)
		if lErr != nil {
			return RootIdentity{}, fmt.Errorf("stat .git metadata for root %q: %w", rawDir, lErr)
		}
		commonDir, commonDirInfo := resolveRootCommonDir(gitDir)
		id.HasGit = true
		id.dotGitPath = dotGitPath
		id.DotGitInfo = dotGitInfo
		id.dotGitRaw = dotGitRaw
		id.GitDir = gitDir
		id.gitDirInfo = gitDirInfo
		id.CommonDir = commonDir
		id.commonDirInfo = commonDirInfo
		id.WorktreeInstanceID = gitidentity.ReadWorktreeInstanceMarker(gitDir)
	}
	return id, nil
}

// CaptureWorkspaceRootsSnapshot atomically snapshots every currently registered
// workspace root on e together with the exact WorkspaceRootsVersion under which
// all physical captures were taken. Retries up to 3 times if roots change
// concurrently during initial capture and fails explicitly on any error.
func (e *Engine) CaptureWorkspaceRootsSnapshot() ([]RootIdentity, uint64, error) {
	if e == nil {
		return nil, 0, errors.New("workspace engine unavailable")
	}
	for attempt := 0; attempt < maxRootSnapshotAttempts; attempt++ {
		wsRoots, ver := e.workspaceRootsWithVersion()
		if len(wsRoots) == 0 {
			return nil, 0, errors.New("workspace has no root directory")
		}
		out := make([]RootIdentity, 0, len(wsRoots))
		for _, r := range wsRoots {
			id, err := e.captureRootIdentityPhysical(r.Name, r.Dir, ver, r.attachSeq, true)
			if err != nil {
				return nil, 0, err
			}
			out = append(out, id)
		}
		if e.WorkspaceRootsVersion() == ver {
			return out, ver, nil
		}
	}
	return nil, 0, errors.New("workspace roots changed concurrently during snapshot capture")
}

// CaptureAllRegisteredRootIdentities atomically snapshots all registered
// workspace roots and returns them alongside the snapshot's WorkspaceRootsVersion.
func (e *Engine) CaptureAllRegisteredRootIdentities() ([]RootIdentity, uint64, error) {
	return e.CaptureWorkspaceRootsSnapshot()
}

// strictRegisteredRootMatch compares two registered RootIdentities owned by eng
// across every registration, path, filesystem entity, and Git-admin field.
func strictRegisteredRootMatch(eng *Engine, a, b RootIdentity) bool {
	if eng == nil || !a.Active || !b.Active || !a.registered || !b.registered {
		return false
	}
	if a.engineRef != eng || b.engineRef != eng {
		return false
	}
	if a.RootID != b.RootID || a.attachSeq != b.attachSeq {
		return false
	}
	if isEmptyEnginePath(a.RawDir) || safeCleanEnginePath(a.RawDir) != safeCleanEnginePath(b.RawDir) {
		return false
	}
	if isEmptyEnginePath(a.CanonDir) || a.CanonDir != b.CanonDir {
		return false
	}
	if a.DirInfo == nil || b.DirInfo == nil || !os.SameFile(a.DirInfo, b.DirInfo) {
		return false
	}
	if !sameOptionalFileInfo(a.rawDirInfo, b.rawDirInfo) {
		return false
	}
	if a.HasGit != b.HasGit {
		return false
	}
	if !a.HasGit {
		return true
	}
	if a.dotGitPath != b.dotGitPath || a.dotGitRaw != b.dotGitRaw {
		return false
	}
	if !sameOptionalFileInfo(a.DotGitInfo, b.DotGitInfo) {
		return false
	}
	if a.GitDir != b.GitDir || a.CommonDir != b.CommonDir || a.WorktreeInstanceID != b.WorktreeInstanceID {
		return false
	}
	if !sameOptionalFileInfo(a.gitDirInfo, b.gitDirInfo) || !sameOptionalFileInfo(a.commonDirInfo, b.commonDirInfo) {
		return false
	}
	return true
}

// VerifyRootInSet strictly verifies that target is an active, registered root
// belonging to this exact Engine instance, matches an entry in allowed across
// Engine reference, RootID, attachSeq, RawDir, CanonDir, DirInfo (os.SameFile),
// .git metadata, GitDir, CommonDir, and WorktreeInstanceID, AND passes live
// e.VerifyRootIdentity(target).
func (e *Engine) VerifyRootInSet(target RootIdentity, allowed []RootIdentity) error {
	if e == nil {
		return errors.New("workspace engine unavailable")
	}
	if !target.Active || !target.registered {
		return errors.New("target root identity is inactive or unregistered")
	}
	if target.engineRef != e {
		return errors.New("target root identity belongs to a different workspace engine")
	}
	if len(allowed) == 0 {
		return fmt.Errorf("workspace root %q is outside empty allowed root set", target.RootID)
	}
	matched := false
	for _, cand := range allowed {
		if strictRegisteredRootMatch(e, target, cand) {
			matched = true
			break
		}
	}
	if !matched {
		return fmt.Errorf("workspace root %q is not in the authorized root snapshot", target.RootID)
	}
	return e.VerifyRootIdentity(target)
}

// VerifyPathInAllowedRoots resolves the live owning root for targetPath,
// verifies strict membership in allowed via VerifyRootInSet, and confirms
// targetPath stays physically within that root (preserving leaf symlinks when
// preserveLeaf is true).
func (e *Engine) VerifyPathInAllowedRoots(targetPath string, allowed []RootIdentity, preserveLeaf bool) (RootIdentity, error) {
	if e == nil {
		return RootIdentity{}, errors.New("workspace engine unavailable")
	}
	liveRoot, err := e.CaptureRootIdentityForPath(targetPath)
	if err != nil {
		return RootIdentity{}, err
	}
	if err := e.VerifyRootInSet(liveRoot, allowed); err != nil {
		return RootIdentity{}, err
	}
	if err := e.verifyPathInRootIdentity(targetPath, liveRoot, preserveLeaf); err != nil {
		return RootIdentity{}, err
	}
	return liveRoot, nil
}

// CaptureRootIdentity captures the physical filesystem and Git-admin identity
// of rootDir (either a registered workspace root alias/path or an absolute
// directory path) without freezing commit OIDs or branch names.
func (e *Engine) CaptureRootIdentity(rootDir string) (RootIdentity, error) {
	if isEmptyEnginePath(rootDir) {
		return RootIdentity{}, errors.New("workspace root directory is empty")
	}
	if e == nil {
		if !filepath.IsAbs(rootDir) {
			return RootIdentity{}, fmt.Errorf("unknown workspace root %q", rootDir)
		}
		rawDir := safeCleanEnginePath(rootDir)
		return e.captureRootIdentityPhysical(workspaceRootBaseName(rawDir), rawDir, 0, 0, false)
	}

	for attempt := 0; attempt < maxRootSnapshotAttempts; attempt++ {
		roots, ver := e.workspaceRootsWithVersion()
		var (
			rootID     string
			rawDir     string
			attachSeq  uint64
			registered bool
		)
		if matched, ok := e.findRegisteredRootForSelector(roots, rootDir); ok {
			rootID = matched.Name
			rawDir = matched.Dir
			attachSeq = matched.attachSeq
			registered = true
		} else {
			if !filepath.IsAbs(rootDir) {
				return RootIdentity{}, fmt.Errorf("unknown workspace root %q", rootDir)
			}
			rawDir = safeCleanEnginePath(rootDir)
			rootID = workspaceRootBaseName(rawDir)
		}
		id, err := e.captureRootIdentityPhysical(rootID, rawDir, ver, attachSeq, registered)
		if err != nil {
			return RootIdentity{}, err
		}
		if e.WorkspaceRootsVersion() == ver {
			return id, nil
		}
	}
	return RootIdentity{}, fmt.Errorf("workspace roots changed concurrently while capturing root %q", rootDir)
}

// CaptureRootIdentityForPath resolves the owning registered workspace root for
// targetPath (virtual relative "<rootAlias>/...", root-local relative, or
// absolute path) and returns its live RootIdentity.
func (e *Engine) CaptureRootIdentityForPath(targetPath string) (RootIdentity, error) {
	if e == nil {
		return RootIdentity{}, errors.New("workspace engine unavailable")
	}
	if isEmptyEnginePath(targetPath) {
		return RootIdentity{}, errors.New("target path is empty")
	}
	for attempt := 0; attempt < maxRootSnapshotAttempts; attempt++ {
		roots, ver := e.workspaceRootsWithVersion()
		if len(roots) == 0 {
			return RootIdentity{}, errors.New("workspace has no root directory")
		}
		var target WorkspaceRoot
		if filepath.IsAbs(targetPath) {
			r, _, ok := e.rootForAbsPathInList(roots, targetPath)
			if !ok {
				return RootIdentity{}, fmt.Errorf("path %q is outside registered workspace roots", targetPath)
			}
			target = r
		} else {
			target = roots[0]
			slash := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(targetPath), "./"))
			slash = strings.TrimPrefix(slash, "/")
			if len(roots) > 1 {
				alias, _, _ := strings.Cut(slash, "/")
				for _, r := range roots {
					if r.Name == alias || r.Name == slash {
						target = r
						break
					}
				}
			}
		}
		id, err := e.captureRootIdentityPhysical(target.Name, target.Dir, ver, target.attachSeq, true)
		if err != nil {
			return RootIdentity{}, err
		}
		if e.WorkspaceRootsVersion() == ver {
			return id, nil
		}
	}
	return RootIdentity{}, fmt.Errorf("workspace roots changed concurrently while capturing root for %q", targetPath)
}

// CaptureAllowedRootIdentities snapshots the effective workspace root alias and
// physical RootIdentities authorized by (scopeRoot, followActiveFile, activeFileRoot).
//   - When followActiveFile is true: freezes the single workspace root resolved
//     from activeFileRoot (falling back to roots[0]).
//   - When scopeRoot is non-empty: freezes that single registered root.
//   - When scopeRoot is empty ("All Projects") and !followActiveFile: snapshots
//     every currently registered root so later root additions/replacements never
//     silently widen prior queued items or approvals.
func (e *Engine) CaptureAllowedRootIdentities(scopeRoot string, followActiveFile bool, activeFileRoot string) (effectiveRootID string, roots []RootIdentity, err error) {
	if e == nil {
		return "", nil, errors.New("workspace engine unavailable")
	}
	for attempt := 0; attempt < maxRootSnapshotAttempts; attempt++ {
		wsRoots, ver := e.workspaceRootsWithVersion()
		if len(wsRoots) == 0 {
			return "", nil, errors.New("workspace has no root directory")
		}
		if followActiveFile {
			target := wsRoots[0]
			if len(wsRoots) > 1 && !isEmptyEnginePath(activeFileRoot) {
				if filepath.IsAbs(activeFileRoot) {
					if matched, _, ok := e.rootForAbsPathInList(wsRoots, activeFileRoot); ok {
						target = matched
					} else if matched, ok := e.findRegisteredRootForSelector(wsRoots, activeFileRoot); ok {
						target = matched
					}
				} else {
					slash := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(activeFileRoot), "./"))
					alias, _, _ := strings.Cut(slash, "/")
					for _, r := range wsRoots {
						if r.Name == activeFileRoot || r.Name == alias {
							target = r
							break
						}
					}
				}
			}
			id, capErr := e.captureRootIdentityPhysical(target.Name, target.Dir, ver, target.attachSeq, true)
			if capErr != nil {
				return "", nil, capErr
			}
			if e.WorkspaceRootsVersion() == ver {
				return target.Name, []RootIdentity{id}, nil
			}
			continue
		}
		if !isEmptyEnginePath(scopeRoot) {
			matched, ok := e.findRegisteredRootForSelector(wsRoots, scopeRoot)
			if !ok {
				return "", nil, fmt.Errorf("workspace root %q is no longer attached", scopeRoot)
			}
			id, capErr := e.captureRootIdentityPhysical(matched.Name, matched.Dir, ver, matched.attachSeq, true)
			if capErr != nil {
				return "", nil, capErr
			}
			if e.WorkspaceRootsVersion() == ver {
				return matched.Name, []RootIdentity{id}, nil
			}
			continue
		}
		// "All Projects": snapshot every currently registered root atomically under ver.
		out := make([]RootIdentity, 0, len(wsRoots))
		for _, r := range wsRoots {
			id, capErr := e.captureRootIdentityPhysical(r.Name, r.Dir, ver, r.attachSeq, true)
			if capErr != nil {
				return "", nil, capErr
			}
			out = append(out, id)
		}
		if e.WorkspaceRootsVersion() == ver {
			return "", out, nil
		}
	}
	return "", nil, errors.New("workspace roots changed concurrently during allowed roots capture")
}

// VerifyRootIdentity proves that id still matches its registered workspace root
// entry (when captured from an Engine) AND the exact physical directory inode,
// canonical symlink resolution, and Git-admin metadata on disk.
func (e *Engine) VerifyRootIdentity(id RootIdentity) error {
	if !id.Active || id.DirInfo == nil || isEmptyEnginePath(id.CanonDir) {
		return errors.New("root identity is inactive or incomplete")
	}
	checkEng := e
	if id.engineRef != nil {
		checkEng = id.engineRef
	}
	if checkEng != nil && id.registered {
		roots, _ := checkEng.workspaceRootsWithVersion()
		found := false
		for _, r := range roots {
			if r.Name != id.RootID {
				continue
			}
			if r.attachSeq != id.attachSeq {
				return fmt.Errorf("workspace root %q was removed and re-attached", id.RootID)
			}
			if safeCleanEnginePath(r.Dir) != safeCleanEnginePath(id.RawDir) {
				return fmt.Errorf("workspace root %q path changed (%q -> %q)", id.RootID, id.RawDir, r.Dir)
			}
			found = true
			break
		}
		if !found {
			return fmt.Errorf("workspace root %q is no longer attached", id.RootID)
		}
	}

	curCanonInfo, err := os.Stat(id.CanonDir)
	if err != nil {
		return fmt.Errorf("workspace root %q became inaccessible: %w", id.CanonDir, err)
	}
	if !curCanonInfo.IsDir() || !os.SameFile(id.DirInfo, curCanonInfo) {
		return fmt.Errorf("workspace root %q physical directory identity changed", id.CanonDir)
	}
	resolvedCanon, err := filepath.EvalSymlinks(id.CanonDir)
	if err != nil || filepath.Clean(resolvedCanon) != id.CanonDir {
		return fmt.Errorf("workspace root %q canonical path changed", id.CanonDir)
	}
	if !isEmptyEnginePath(id.RawDir) {
		curRawInfo, rawErr := os.Stat(id.RawDir)
		if rawErr != nil {
			return fmt.Errorf("workspace root path %q became inaccessible: %w", id.RawDir, rawErr)
		}
		if !curRawInfo.IsDir() || !os.SameFile(id.DirInfo, curRawInfo) {
			return fmt.Errorf("workspace root path %q directory identity changed", id.RawDir)
		}
		if id.rawDirInfo != nil && !os.SameFile(id.rawDirInfo, curRawInfo) {
			return fmt.Errorf("workspace root path %q physical identity drifted", id.RawDir)
		}
		resolvedRaw, rErr := filepath.EvalSymlinks(id.RawDir)
		if rErr != nil || filepath.Clean(resolvedRaw) != id.CanonDir {
			return fmt.Errorf("workspace root path %q symlink target changed (%q -> %q)", id.RawDir, id.CanonDir, resolvedRaw)
		}
	}

	curDotGitPath, curGitDir, curGitDirInfo, curDotGitRaw, found, gitErr := gitidentity.ResolveGitDir(id.CanonDir, false)
	if gitErr != nil {
		return fmt.Errorf("verify git metadata for root %q: %w", id.CanonDir, gitErr)
	}
	if id.HasGit {
		if !found {
			return fmt.Errorf("git metadata disappeared for root %q", id.CanonDir)
		}
		if id.dotGitPath != "" && curDotGitPath != id.dotGitPath {
			return fmt.Errorf("git metadata path changed for root %q (%q -> %q)", id.CanonDir, id.dotGitPath, curDotGitPath)
		}
		if id.DotGitInfo != nil {
			curDotInfo, lErr := os.Lstat(curDotGitPath)
			if lErr != nil || !os.SameFile(id.DotGitInfo, curDotInfo) {
				return fmt.Errorf(".git physical identity changed for root %q", id.CanonDir)
			}
		}
		if id.GitDir != "" && curGitDir != id.GitDir {
			return fmt.Errorf("git directory changed for root %q (%q -> %q)", id.CanonDir, id.GitDir, curGitDir)
		}
		if id.gitDirInfo != nil && (curGitDirInfo == nil || !os.SameFile(id.gitDirInfo, curGitDirInfo)) {
			return fmt.Errorf("git directory physical identity changed for root %q", id.CanonDir)
		}
		if id.dotGitRaw != "" && curDotGitRaw != id.dotGitRaw {
			return fmt.Errorf("worktree .git pointer changed for root %q", id.CanonDir)
		}
		curCommonDir, curCommonInfo := resolveRootCommonDir(curGitDir)
		if id.CommonDir != "" && curCommonDir != id.CommonDir {
			return fmt.Errorf("git common directory changed for root %q (%q -> %q)", id.CanonDir, id.CommonDir, curCommonDir)
		}
		if id.commonDirInfo != nil && (curCommonInfo == nil || !os.SameFile(id.commonDirInfo, curCommonInfo)) {
			return fmt.Errorf("git common directory physical identity changed for root %q", id.CanonDir)
		}
		curInst := gitidentity.ReadWorktreeInstanceMarker(curGitDir)
		if curInst != id.WorktreeInstanceID {
			return fmt.Errorf("worktree instance identity changed for root %q (%q -> %q)", id.CanonDir, id.WorktreeInstanceID, curInst)
		}
	} else if found {
		return fmt.Errorf("unexpected git repository appeared at root %q", id.CanonDir)
	}
	return nil
}

// leadsToSameFile reports whether raw, if it exists, is the same file as its
// resolved path. Saving usually replaces a file by renaming a new one over it.
// When that happens between the two lookups they see different files, so look
// again before reporting a mismatch.
func leadsToSameFile(raw, resolved string) bool {
	for range 5 {
		rawInfo, err := os.Stat(raw)
		if err != nil {
			return true
		}
		if info, err := os.Stat(resolved); err == nil && os.SameFile(rawInfo, info) {
			return true
		}
	}
	return false
}

// VerifyPathInRootIdentity verifies id AND proves that targetPath physically
// resolves inside id.CanonDir without escaping through symlinks or parent
// directory traversal.
func (e *Engine) VerifyPathInRootIdentity(targetPath string, id RootIdentity) error {
	return e.verifyPathInRootIdentity(targetPath, id, false)
}

// VerifyLeafPathInRootIdentity verifies id AND proves that targetPath sits
// inside id.CanonDir without parent escapes while preserving leaf symlinks
// (including valid dangling leaf symlinks for git_stage/delete/rename).
func (e *Engine) VerifyLeafPathInRootIdentity(targetPath string, id RootIdentity) error {
	return e.verifyPathInRootIdentity(targetPath, id, true)
}

func (e *Engine) verifyPathInRootIdentity(targetPath string, id RootIdentity, preserveLeaf bool) error {
	if err := e.VerifyRootIdentity(id); err != nil {
		return err
	}
	if isEmptyEnginePath(targetPath) {
		return errors.New("target path is empty")
	}
	absTarget := targetPath
	if !filepath.IsAbs(absTarget) {
		slash := filepath.ToSlash(strings.TrimPrefix(targetPath, "./"))
		if id.RootID != "" && (slash == id.RootID || slash == id.RootID+"/.") {
			absTarget = id.RawDir
		} else if id.RootID != "" && strings.HasPrefix(slash, id.RootID+"/") && (e == nil || e.IsMultiRoot()) {
			rest := strings.TrimPrefix(slash, id.RootID+"/")
			absTarget = joinRawDirRel(id.RawDir, filepath.FromSlash(rest))
		} else {
			absTarget = joinRawDirRel(id.RawDir, filepath.FromSlash(slash))
		}
	}
	if preserveLeaf {
		if linfo, lerr := os.Lstat(absTarget); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			parent := filepath.Dir(absTarget)
			canonParent, okP := canonicalizePathWithAncestors(parent)
			if !okP || isEmptyEnginePath(canonParent) {
				return fmt.Errorf("cannot resolve parent directory for %q", targetPath)
			}
			if _, withinP := pathWithinDir(id.CanonDir, canonParent); !withinP {
				return fmt.Errorf("parent directory of %q escapes root %q", targetPath, id.RootID)
			}
			if pInfo, pErr := os.Stat(parent); pErr == nil {
				cpInfo, cpErr := os.Stat(canonParent)
				if !pInfo.IsDir() || cpErr != nil || !os.SameFile(pInfo, cpInfo) {
					return fmt.Errorf("parent directory of %q physical identity mismatch", targetPath)
				}
			}
			return nil
		}
	}
	canonTarget, ok := canonicalizePathWithAncestors(absTarget)
	if !ok || isEmptyEnginePath(canonTarget) {
		return fmt.Errorf("cannot resolve target path %q physically", targetPath)
	}
	if _, within := pathWithinDir(id.CanonDir, canonTarget); !within {
		return fmt.Errorf("target path %q resolves outside root %q", targetPath, id.RootID)
	}
	if !leadsToSameFile(absTarget, canonTarget) {
		return fmt.Errorf("target path %q physical identity mismatch", targetPath)
	}
	// When targetPath resolves to the root directory itself (e.g. "." or
	// "<root>/."), its parent directory is outside id.CanonDir by definition.
	if filepath.Clean(canonTarget) == filepath.Clean(id.CanonDir) {
		return nil
	}
	parent := filepath.Dir(absTarget)
	if !isEmptyEnginePath(parent) {
		canonParent, okP := canonicalizePathWithAncestors(parent)
		if !okP || isEmptyEnginePath(canonParent) {
			return fmt.Errorf("cannot resolve parent directory for %q", targetPath)
		}
		if _, withinP := pathWithinDir(id.CanonDir, canonParent); !withinP {
			return fmt.Errorf("parent directory of %q escapes root %q", targetPath, id.RootID)
		}
		if pInfo, pErr := os.Stat(parent); pErr == nil {
			cpInfo, cpErr := os.Stat(canonParent)
			if !pInfo.IsDir() || cpErr != nil || !os.SameFile(pInfo, cpInfo) {
				return fmt.Errorf("parent directory of %q physical identity mismatch", targetPath)
			}
		}
	}
	return nil
}
