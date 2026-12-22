package ui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/plugins/sfsymbols"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/ai"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/keymap"
	"gode/internal/theme"
)

type treeDragEntry struct {
	RelPath string
	IsDir   bool
}

type treeDragItem struct {
	RelPath string
	IsDir   bool
	Items   []treeDragEntry // non-empty when dragging multiple selected items together
}

var iconSortOrder = theme.IconSpec{
	SFName:   "arrow.up.arrow.down",
	Weight:   sfsymbols.Regular,
	Fallback: ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="m21 16-4 4-4-4"/><path d="M17 20V4"/><path d="m3 8 4-4 4 4"/><path d="M7 4v16"/></svg>`)),
}

var iconExtLibLock = theme.IconSpec{
	SFName:   "lock.fill",
	Weight:   sfsymbols.Regular,
	Fallback: ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect width="16" height="11" x="4" y="11" rx="2"/><path d="M8 11V7a4 4 0 0 1 8 0v4"/></svg>`)),
}

type cachedModEntry struct {
	modUnix int64
	at      time.Time
}

var (
	treeModMu       sync.RWMutex
	treeModCache    = map[string]cachedModEntry{}
	treeModCacheGen uint64

	treeMemoMu sync.Mutex
	treeMemos  = map[*App]*fileTreeMemo{}
)

type fileTreeMemoKey struct {
	rootDir        string
	rootsSig       uint64
	filesLen       int
	firstFile      string
	lastFile       string
	dirsLen        int
	gitBranch      string
	gitConflicts   int
	gitStaged      int
	gitUnstaged    int
	gitIgnored     int
	filter         string
	sortByModTime  bool
	compactFolders bool
	modGen         uint64
}

func computeRootsSig(roots []engine.WorkspaceRoot) uint64 {
	var h uint64 = 14695981039346656037
	for _, r := range roots {
		for i := 0; i < len(r.Name); i++ {
			h ^= uint64(r.Name[i])
			h *= 1099511628211
		}
		h ^= 0xff
		h *= 1099511628211
		for i := 0; i < len(r.Dir); i++ {
			h ^= uint64(r.Dir[i])
			h *= 1099511628211
		}
	}
	return h ^ (uint64(len(roots)) * 1099511628211)
}

const (
	treePadTop          float32 = 2
	treeRowHeight       float32 = 24
	treeRootRowHeight   float32 = 26
	treeVirtualOverscan         = 8
)

type fileTreeMemo struct {
	key         fileTreeMemoKey
	nodes       []*treeNode
	expandedSig uint64
	filterAct   bool
	flat        []flatTreeRow
	rowOffsets  []float32
}

func buildTreeRowOffsets(flat []flatTreeRow) []float32 {
	offsets := make([]float32, len(flat)+1)
	var y float32
	for i, item := range flat {
		offsets[i] = y
		if item.node.isDir && item.node.isWorkspaceRoot {
			y += treeRootRowHeight
		} else {
			y += treeRowHeight
		}
	}
	offsets[len(flat)] = y
	return offsets
}

// treeVisibleRowRange computes the visible half-open row slice [first, last)
// for the file tree using precomputed cumulative row offsets (O(log N)).
func treeVisibleRowRange(offsets []float32, scrollY, viewH, padTop float32, overscan int) (first, last int) {
	total := len(offsets) - 1
	if total <= 0 {
		return 0, 0
	}
	if viewH <= 0 {
		viewH = 640
	}
	visTop := scrollY - padTop
	if visTop < 0 {
		visTop = 0
	}
	visBot := visTop + viewH

	first = sort.Search(total, func(i int) bool {
		return offsets[i+1] > visTop
	})
	last = sort.Search(total, func(i int) bool {
		return offsets[i] >= visBot
	})
	if first >= total || last <= first {
		first = 0
		last = sort.Search(total, func(i int) bool {
			return offsets[i] >= viewH
		})
		if last <= 0 {
			last = min(total, 1)
		}
	}
	first -= overscan
	if first < 0 {
		first = 0
	}
	last += overscan
	if last > total {
		last = total
	}
	return first, last
}

// ensureTreeOffsetVisible adjusts st.Y minimally so the row spanning
// [rowTop, rowBot) lies inside the viewport, returning the effective scrollY.
func ensureTreeOffsetVisible(st *ui.ScrollState, rowTop, rowBot, padTop, viewH float32) float32 {
	if st == nil {
		return 0
	}
	sy := st.Y
	if viewH <= 0 || rowBot <= rowTop {
		return sy
	}
	top := padTop + rowTop
	bot := padTop + rowBot
	if top < sy {
		target := top - padTop
		if target < 0 {
			target = 0
		}
		st.Y = target
		return target
	}
	if bot > sy+viewH {
		target := bot - viewH + padTop
		if target < 0 {
			target = 0
		}
		st.Y = target
		return target
	}
	return sy
}

func computeExpandedSig(m map[string]bool) uint64 {
	var h uint64 = 14695981039346656037
	var count uint64
	for k, v := range m {
		if !v {
			continue
		}
		count++
		var kh uint64 = 14695981039346656037
		for i := 0; i < len(k); i++ {
			kh ^= uint64(k[i])
			kh *= 1099511628211
		}
		h ^= kh
	}
	return h ^ (count * 1099511628211)
}

func (a *App) cachedVisibleFileTree() ([]*treeNode, []flatTreeRow, bool) {
	nodes, flat, _, filterActive := a.cachedVisibleFileTreeWithOffsets()
	return nodes, flat, filterActive
}

func (a *App) cachedVisibleFileTreeWithOffsets() ([]*treeNode, []flatTreeRow, []float32, bool) {
	firstF, lastF := "", ""
	if n := len(a.files); n > 0 {
		firstF = a.files[0].RelPath
		lastF = a.files[n-1].RelPath
	}
	treeModMu.RLock()
	gen := treeModCacheGen
	treeModMu.RUnlock()

	roots := a.eng.WorkspaceRoots()
	mergedGit := a.mergedTreeGitStatus()
	key := fileTreeMemoKey{
		rootDir:        a.eng.RootDir(),
		rootsSig:       computeRootsSig(roots),
		filesLen:       len(a.files),
		firstFile:      firstF,
		lastFile:       lastF,
		dirsLen:        len(a.workspaceDirs),
		gitBranch:      mergedGit.Branch,
		gitConflicts:   len(mergedGit.Conflicts),
		gitStaged:      len(mergedGit.Staged),
		gitUnstaged:    len(mergedGit.Unstaged),
		gitIgnored:     len(mergedGit.Ignored),
		filter:         a.treeFilter,
		sortByModTime:  a.fileTreeSortByModTime,
		compactFolders: a.fileTreeCompactFolders,
		modGen:         gen,
	}
	filterActive := strings.TrimSpace(a.treeFilter) != ""
	expSig := computeExpandedSig(a.expandedDirs)

	treeMemoMu.Lock()
	memo := treeMemos[a]
	if memo == nil {
		if len(treeMemos) > 32 {
			clear(treeMemos)
		}
		memo = &fileTreeMemo{}
		treeMemos[a] = memo
	}
	treeRebuilt := false
	if memo.nodes == nil || memo.key != key {
		memo.nodes = buildFileTreeWithRoots(a.files, a.workspaceDirs, mergedGit, a.treeFilter, roots, a.fileTreeSortByModTime, a.fileTreeCompactFolders)
		memo.key = key
		treeRebuilt = true
	}
	if treeRebuilt || memo.flat == nil || memo.expandedSig != expSig || memo.filterAct != filterActive {
		memo.flat = flattenVisibleTree(memo.nodes, a.expandedDirs, filterActive)
		memo.rowOffsets = buildTreeRowOffsets(memo.flat)
		memo.expandedSig = expSig
		memo.filterAct = filterActive
	}
	nodes, flat, offsets := memo.nodes, memo.flat, memo.rowOffsets
	treeMemoMu.Unlock()
	return nodes, flat, offsets, filterActive
}

func cachedPathModTime(absPath string) int64 {
	if absPath == "" {
		return 0
	}
	now := time.Now()
	treeModMu.RLock()
	if e, ok := treeModCache[absPath]; ok && now.Sub(e.at) < 2*time.Second {
		treeModMu.RUnlock()
		return e.modUnix
	}
	treeModMu.RUnlock()

	var mod int64
	if info, err := os.Stat(absPath); err == nil {
		mod = info.ModTime().UnixNano()
	}
	treeModMu.Lock()
	if len(treeModCache) > 8000 {
		treeModCache = map[string]cachedModEntry{}
	}
	treeModCache[absPath] = cachedModEntry{modUnix: mod, at: now}
	treeModMu.Unlock()
	return mod
}

func invalidateTreeModTimeCache() {
	treeModMu.Lock()
	treeModCache = map[string]cachedModEntry{}
	treeModCacheGen++
	treeModMu.Unlock()
}

type treeNode struct {
	name             string
	segments         []string // >1 when middle directories are compacted (e.g. "consumer / handler")
	relPath          string   // full slash-separated path of the leaf dir or file
	isDir            bool
	isWorkspaceRoot  bool   // top-level project root folder in multi-root workspace mode
	isPrimaryRoot    bool   // roots[0] in multi-root workspace mode
	workspaceRootDir string // clean abs path on disk when isWorkspaceRoot
	entry            *engine.FileEntry
	children         []*treeNode
	errors           int
	modified         bool   // unsaved in-memory buffer edit
	gitCode          string // "C" conflict, "M" modified/renamed, "A" added/untracked
	ignored          bool   // matched by .gitignore
	modTime          int64  // unix nano modtime (populated when sorting by modification time)
}

type flatTreeRow struct {
	node  *treeNode
	depth int
	open  bool
}

// treeGitPriority orders folder Git status bubbling: conflict > modified > added.
func treeGitPriority(code string) int {
	switch code {
	case "C":
		return 3
	case "M":
		return 2
	case "A":
		return 1
	default:
		return 0
	}
}

func mapGitStatusToTreeCode(st git.FileStatus) string {
	if st.Conflict || st.Code == "U" && !st.Unstaged {
		return "C"
	}
	switch st.Code {
	case "A", "U", "?":
		return "A"
	case "M", "R", "D":
		return "M"
	default:
		return "M"
	}
}

// buildFileTree converts workspace files, directories, and Git status/ignored maps
// into a Winc-style sorted tree with bubbled folder Git dots and Compact Middle Folders.
func buildFileTree(files []engine.FileEntry, dirs []string, gs git.StatusSnapshot, filter string) []*treeNode {
	return buildFileTreeOrdered(files, dirs, gs, filter, "", false, true)
}

func buildFileTreeOrdered(files []engine.FileEntry, dirs []string, gs git.StatusSnapshot, filter, rootDir string, sortByModTime, compactFolders bool) []*treeNode {
	filter = strings.ToLower(strings.TrimSpace(filter))
	root := &treeNode{isDir: true}
	dirMap := map[string]*treeNode{"": root}

	// Index Git status by normalized slash path.
	gitByPath := make(map[string]string, len(gs.Conflicts)+len(gs.Staged)+len(gs.Unstaged))
	putGit := func(rel, code string) {
		rel = strings.TrimSuffix(filepath.ToSlash(rel), "/")
		if rel == "" {
			return
		}
		if treeGitPriority(code) > treeGitPriority(gitByPath[rel]) {
			gitByPath[rel] = code
		}
	}
	for _, s := range gs.Conflicts {
		putGit(s.RelPath, "C")
	}
	for _, s := range gs.Staged {
		putGit(s.RelPath, mapGitStatusToTreeCode(s))
	}
	for _, s := range gs.Unstaged {
		putGit(s.RelPath, mapGitStatusToTreeCode(s))
	}

	isIgnoredPath := func(rel string) bool {
		if len(gs.Ignored) == 0 {
			return false
		}
		rel = strings.TrimSuffix(filepath.ToSlash(rel), "/")
		if gs.Ignored[rel] {
			return true
		}
		// Check ancestor ignored directories (e.g. .codegraph/foo)
		for idx := strings.LastIndexByte(rel, '/'); idx > 0; idx = strings.LastIndexByte(rel[:idx], '/') {
			if gs.Ignored[rel[:idx]] {
				return true
			}
		}
		return false
	}

	ensureDir := func(dirPath string) *treeNode {
		dirPath = strings.TrimSuffix(filepath.ToSlash(dirPath), "/")
		if dirPath == "" || dirPath == "." {
			return root
		}
		if n, ok := dirMap[dirPath]; ok {
			return n
		}
		parts := strings.Split(dirPath, "/")
		cur := root
		accum := ""
		for _, part := range parts {
			if part == "" {
				continue
			}
			if accum == "" {
				accum = part
			} else {
				accum += "/" + part
			}
			next, ok := dirMap[accum]
			if !ok {
				var mt int64
				if sortByModTime && rootDir != "" {
					mt = cachedPathModTime(filepath.Join(rootDir, filepath.FromSlash(accum)))
				}
				next = &treeNode{
					name:     part,
					segments: []string{part},
					relPath:  accum,
					isDir:    true,
					gitCode:  gitByPath[accum],
					ignored:  isIgnoredPath(accum),
					modTime:  mt,
				}
				dirMap[accum] = next
				cur.children = append(cur.children, next)
			}
			cur = next
		}
		return cur
	}

	// Include empty and top-level directories when not filtering by filename.
	if filter == "" {
		for _, d := range dirs {
			ensureDir(d)
		}
	}

	for i := range files {
		f := &files[i]
		rel := filepath.ToSlash(f.RelPath)
		if filter != "" && !strings.Contains(strings.ToLower(rel), filter) {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(rel))
		if dir == "." {
			dir = ""
		}
		parent := ensureDir(dir)
		var leafMod int64
		if sortByModTime {
			leafMod = cachedPathModTime(f.AbsPath)
		}
		leaf := &treeNode{
			name:     filepath.Base(rel),
			relPath:  rel,
			isDir:    false,
			entry:    f,
			errors:   f.Errors,
			modified: f.Modified,
			gitCode:  gitByPath[rel],
			ignored:  isIgnoredPath(rel),
			modTime:  leafMod,
		}
		if leaf.gitCode == "" && leaf.modified {
			leaf.gitCode = "M"
		}
		parent.children = append(parent.children, leaf)
	}

	// Sort (directories first; by modtime desc or alphabetical) and bubble errors, dirty, Git status, and latest modtime up.
	var sortAndAggregate func(n *treeNode) (int, bool, string, int64)
	sortAndAggregate = func(n *treeNode) (int, bool, string, int64) {
		if !n.isDir {
			return n.errors, n.modified, n.gitCode, n.modTime
		}
		errs := 0
		mod := false
		bestGit := n.gitCode
		maxMod := n.modTime
		for _, ch := range n.children {
			ce, cm, cg, cmt := sortAndAggregate(ch)
			errs += ce
			if cm {
				mod = true
			}
			if treeGitPriority(cg) > treeGitPriority(bestGit) {
				bestGit = cg
			}
			if cmt > maxMod {
				maxMod = cmt
			}
		}
		n.errors = errs
		n.modified = mod
		n.gitCode = bestGit
		n.modTime = maxMod
		sort.Slice(n.children, func(i, j int) bool {
			if n.children[i].isDir != n.children[j].isDir {
				return n.children[i].isDir
			}
			if sortByModTime && n.children[i].modTime != n.children[j].modTime {
				return n.children[i].modTime > n.children[j].modTime
			}
			return strings.ToLower(n.children[i].name) < strings.ToLower(n.children[j].name)
		})
		return errs, mod, bestGit, maxMod
	}
	sortAndAggregate(root)

	// Optional Compact Middle Folders (OFF by default so folders show clean 1-level
	// hierarchy like `request` -> `v1` instead of glued `request / v1`).
	if compactFolders && filter == "" {
		var compact func(list []*treeNode) []*treeNode
		compact = func(list []*treeNode) []*treeNode {
			for i, n := range list {
				if !n.isDir {
					continue
				}
				n.children = compact(n.children)
				if n.isWorkspaceRoot {
					list[i] = n
					continue
				}
				for !n.ignored && len(n.segments) < 3 && len(n.children) == 1 && n.children[0].isDir && !n.children[0].ignored && len(n.segments)+len(n.children[0].segments) <= 3 {
					child := n.children[0]
					n.segments = append(n.segments, child.segments...)
					n.name = strings.Join(n.segments, " / ")
					n.relPath = child.relPath
					n.children = child.children
					n.errors = child.errors
					n.modified = child.modified
					if treeGitPriority(child.gitCode) > treeGitPriority(n.gitCode) {
						n.gitCode = child.gitCode
					}
				}
				list[i] = n
			}
			return list
		}
		root.children = compact(root.children)
	}

	return root.children
}

// buildFileTreeWithRoots wraps buildFileTreeOrdered with multi-root project
// headers: top-level attached roots keep attachment order, show project root
// styling, and are never compacted into their single child directory.
func buildFileTreeWithRoots(files []engine.FileEntry, dirs []string, gs git.StatusSnapshot, filter string, roots []engine.WorkspaceRoot, sortByModTime, compactFolders bool) []*treeNode {
	primaryDir := ""
	if len(roots) > 0 {
		primaryDir = roots[0].Dir
	}
	if len(roots) <= 1 {
		return buildFileTreeOrdered(files, dirs, gs, filter, primaryDir, sortByModTime, compactFolders)
	}
	// Never compact top-level root nodes into their children; run buildFileTreeOrdered
	// with compactFolders=false and apply compaction only inside each root's children.
	nodes := buildFileTreeOrdered(files, dirs, gs, filter, primaryDir, sortByModTime, false)
	byName := make(map[string]*treeNode, len(nodes))
	for _, n := range nodes {
		byName[n.relPath] = n
	}
	ordered := make([]*treeNode, 0, len(roots))
	filterTrim := strings.TrimSpace(filter)
	for i, r := range roots {
		n, ok := byName[r.Name]
		if !ok {
			if filterTrim != "" {
				continue
			}
			n = &treeNode{
				name:     r.Name,
				segments: []string{r.Name},
				relPath:  r.Name,
				isDir:    true,
			}
		}
		n.isWorkspaceRoot = true
		n.isPrimaryRoot = i == 0
		n.workspaceRootDir = r.Dir
		if compactFolders && filterTrim == "" {
			var compact func(list []*treeNode) []*treeNode
			compact = func(list []*treeNode) []*treeNode {
				for idx, ch := range list {
					if !ch.isDir {
						continue
					}
					ch.children = compact(ch.children)
					for !ch.ignored && len(ch.segments) < 3 && len(ch.children) == 1 && ch.children[0].isDir && !ch.children[0].ignored && len(ch.segments)+len(ch.children[0].segments) <= 3 {
						sub := ch.children[0]
						ch.segments = append(ch.segments, sub.segments...)
						ch.name = strings.Join(ch.segments, " / ")
						ch.relPath = sub.relPath
						ch.children = sub.children
						ch.errors = sub.errors
						ch.modified = sub.modified
						if treeGitPriority(sub.gitCode) > treeGitPriority(ch.gitCode) {
							ch.gitCode = sub.gitCode
						}
					}
					list[idx] = ch
				}
				return list
			}
			n.children = compact(n.children)
		}
		ordered = append(ordered, n)
	}
	return ordered
}

// flattenVisibleTree produces the exact ordered visible rows so Auto-Follow can
// compute the target vertical scroll offset accurately.
func flattenVisibleTree(nodes []*treeNode, expanded map[string]bool, filterActive bool) []flatTreeRow {
	var out []flatTreeRow
	var walk func(list []*treeNode, depth int)
	walk = func(list []*treeNode, depth int) {
		for _, n := range list {
			if n.isDir {
				open := filterActive || expanded[n.relPath]
				out = append(out, flatTreeRow{node: n, depth: depth, open: open})
				if open {
					walk(n.children, depth+1)
				}
			} else {
				out = append(out, flatTreeRow{node: n, depth: depth})
			}
		}
	}
	walk(nodes, 0)
	return out
}

// expandAncestors ensures every parent directory of relPath is expanded in the tree.
func (a *App) expandAncestors(relPath string) {
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	if rel == "" || strings.HasPrefix(rel, "..") || strings.Contains(rel, "!/") {
		return
	}
	dir := filepath.ToSlash(filepath.Dir(rel))
	if dir == "." || dir == "" {
		return
	}
	parts := strings.Split(dir, "/")
	accum := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		if accum == "" {
			accum = part
		} else {
			accum += "/" + part
		}
		a.expandedDirs[accum] = true
	}
}

// revealFileInTree expands all parent folders of relPath and schedules a smooth
// scroll of the sidebar file tree directly to that file ("跳转到别的文件会跟着过去").
func (a *App) revealFileInTree(relPath string) {
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	if rel == "" || strings.HasPrefix(rel, "..") || strings.Contains(rel, "!/") {
		return
	}
	a.expandAncestors(rel)
	a.treeSelectedDir = filepath.ToSlash(filepath.Dir(rel))
	if a.treeSelectedDir == "." {
		a.treeSelectedDir = ""
	}
	a.pendingTreeReveal = rel
}

// collapseAllTreeDirs collapses every expanded directory in the explorer.
func (a *App) collapseAllTreeDirs() {
	a.expandedDirs = make(map[string]bool)
	a.treeScroll.ScrollTo(0, 0, ui.Smooth)
}

func (a *App) treeTargetDir() string {
	if a.treeSelectedDir != "" {
		return a.treeSelectedDir
	}
	if rel := a.activeRelPath(); rel != "" && !strings.HasPrefix(rel, "..") && !strings.Contains(rel, "!/") {
		dir := filepath.ToSlash(filepath.Dir(rel))
		if dir != "." {
			return dir
		}
	}
	if a.eng != nil && a.eng.IsMultiRoot() {
		if roots := a.eng.WorkspaceRoots(); len(roots) > 0 {
			return roots[0].Name
		}
	}
	return ""
}

func (a *App) beginTreeCreate(mode, parentDir string) {
	a.focusSidebar(sidebarFiles)
	if parentDir != "" {
		a.expandAncestors(parentDir + "/_")
		a.expandedDirs[parentDir] = true
		a.pendingTreeFocusScroll = filepath.ToSlash(parentDir)
	}
	a.treeEditMode = mode // "new_file" or "new_folder"
	a.treeEditTarget = parentDir
	a.treeEditValue = ""
	a.treeEditErr = ""
}

func (a *App) beginTreeRename(relPath string) {
	a.focusSidebar(sidebarFiles)
	a.treeEditMode = "rename"
	a.treeEditTarget = filepath.ToSlash(relPath)
	a.treeEditValue = filepath.Base(relPath)
	a.treeEditErr = ""
	a.pendingTreeFocusScroll = a.treeEditTarget
}

func (a *App) commitTreeEdit() {
	name := strings.TrimSpace(a.treeEditValue)
	if name == "" {
		a.treeEditMode = ""
		a.treeEditErr = ""
		return
	}
	switch a.treeEditMode {
	case "new_file":
		rel := name
		if a.treeEditTarget != "" {
			rel = a.treeEditTarget + "/" + name
		}
		abs, err := a.eng.CreateFile(rel)
		if err != nil {
			a.treeEditErr = err.Error()
			return
		}
		a.pushFSUndo(fsUndoEntry{
			Kind:    fsUndoCreate,
			Label:   a.tr("新建文件 ", "New File ") + filepath.Base(rel),
			Creates: []fsCreateRecord{{RelPath: rel, IsDir: false}},
		})
		a.treeEditMode = ""
		a.treeEditErr = ""
		a.refreshFiles()
		a.refreshGit()
		a.openFileTab(abs)
		a.statusMsg = "已新建文件 " + rel
	case "new_folder":
		rel := name
		if a.treeEditTarget != "" {
			rel = a.treeEditTarget + "/" + name
		}
		if _, err := a.eng.CreateDir(rel); err != nil {
			a.treeEditErr = err.Error()
			return
		}
		a.pushFSUndo(fsUndoEntry{
			Kind:    fsUndoCreate,
			Label:   a.tr("新建目录 ", "New Folder ") + filepath.Base(rel),
			Creates: []fsCreateRecord{{RelPath: rel, IsDir: true}},
		})
		a.treeEditMode = ""
		a.treeEditErr = ""
		a.expandAncestors(rel + "/_")
		a.expandedDirs[rel] = true
		a.treeSelectedDir = rel
		a.refreshFiles()
		a.refreshGit()
		a.statusMsg = "已新建目录 " + rel
	case "rename":
		oldRel := a.treeEditTarget
		parent := filepath.ToSlash(filepath.Dir(oldRel))
		newRel := name
		if parent != "." && parent != "" {
			newRel = parent + "/" + name
		}
		oldAbs := a.resolveTreeAbsPath(oldRel)
		isDir := false
		if info, statErr := os.Lstat(oldAbs); statErr == nil {
			isDir = info.IsDir()
		}
		if _, err := a.renameTreeEntry(oldRel, newRel, isDir); err != nil {
			a.treeEditErr = err.Error()
			return
		}
		if oldRel != newRel {
			label := fmt.Sprintf(a.tr("重命名 %s → %s", "Rename %s → %s"), filepath.Base(oldRel), filepath.Base(newRel))
			entryID := a.pushFSUndo(fsUndoEntry{
				Kind:  fsUndoMove,
				Label: label,
				Moves: []fsMoveRecord{{OldRel: oldRel, NewRel: newRel, IsDir: isDir}},
			})
			a.notifyUndoableFSToast(a.tr("已重命名", "Renamed"), fmt.Sprintf("%s → %s", oldRel, newRel), entryID)
		}
		a.treeEditMode = ""
		a.treeEditErr = ""
		a.focusFileTree()
		a.refreshFiles()
		a.refreshGit()
		a.revealFileInTree(newRel)
		a.statusMsg = fmt.Sprintf("已重命名为 %s", newRel)
	}
}

func (a *App) ensureTreeSelectedMap() map[string]bool {
	if a.treeSelected == nil {
		a.treeSelected = make(map[string]bool)
	}
	return a.treeSelected
}

func (a *App) clearTreeSelection() {
	if a.treeSelected != nil {
		clear(a.treeSelected)
	}
	a.treeAnchorRel = ""
	a.treeFocusedRel = ""
}

func (a *App) setSingleTreeSelection(rel string, isDir bool) {
	rel = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(rel)), "/")
	m := a.ensureTreeSelectedMap()
	clear(m)
	if rel != "" {
		m[rel] = true
	}
	a.treeAnchorRel = rel
	a.treeFocusedRel = rel
	if isDir {
		a.treeSelectedDir = rel
	} else {
		dir := filepath.ToSlash(filepath.Dir(rel))
		if dir == "." {
			dir = ""
		}
		a.treeSelectedDir = dir
	}
}

func (a *App) seedInitialTreeAnchor(flat []flatTreeRow, excludeRel string) {
	if len(a.treeSelected) > 0 {
		return
	}
	seed := a.treeFocusedRel
	if seed == "" {
		seed = filepath.ToSlash(a.activeRelPath())
	}
	if seed == "" || seed == excludeRel {
		return
	}
	for _, item := range flat {
		if item.node.relPath == seed {
			a.ensureTreeSelectedMap()[seed] = true
			if a.treeAnchorRel == "" {
				a.treeAnchorRel = seed
			}
			return
		}
	}
}

func (a *App) toggleTreeSelection(flat []flatTreeRow, rel string, isDir bool) {
	rel = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(rel)), "/")
	if rel == "" {
		return
	}
	a.seedInitialTreeAnchor(flat, rel)
	m := a.ensureTreeSelectedMap()
	if m[rel] {
		delete(m, rel)
	} else {
		m[rel] = true
	}
	a.treeFocusedRel = rel
	if m[rel] || a.treeAnchorRel == "" {
		a.treeAnchorRel = rel
	}
	if isDir {
		a.treeSelectedDir = rel
	} else {
		dir := filepath.ToSlash(filepath.Dir(rel))
		if dir == "." {
			dir = ""
		}
		a.treeSelectedDir = dir
	}
}

func (a *App) selectTreeRange(flat []flatTreeRow, targetRel string, additive bool) {
	targetRel = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(targetRel)), "/")
	if targetRel == "" || len(flat) == 0 {
		return
	}
	targetIdx := -1
	anchorIdx := -1
	anchorRel := a.treeAnchorRel
	if anchorRel == "" {
		anchorRel = a.treeFocusedRel
	}
	if anchorRel == "" {
		anchorRel = filepath.ToSlash(a.activeRelPath())
	}
	for i, item := range flat {
		if item.node.relPath == targetRel {
			targetIdx = i
		}
		if anchorRel != "" && item.node.relPath == anchorRel {
			anchorIdx = i
		}
	}
	if targetIdx < 0 {
		return
	}
	if anchorIdx < 0 {
		anchorIdx = targetIdx
		anchorRel = targetRel
	}
	a.treeAnchorRel = anchorRel
	a.treeFocusedRel = targetRel
	m := a.ensureTreeSelectedMap()
	if !additive {
		clear(m)
	}
	lo, hi := anchorIdx, targetIdx
	if lo > hi {
		lo, hi = hi, lo
	}
	for i := lo; i <= hi; i++ {
		if a.treeRowBulkSelectable(flat[i].node) {
			m[flat[i].node.relPath] = true
		}
	}
	if flat[targetIdx].node.isDir {
		a.treeSelectedDir = targetRel
	} else {
		dir := filepath.ToSlash(filepath.Dir(targetRel))
		if dir == "." {
			dir = ""
		}
		a.treeSelectedDir = dir
	}
}

func (a *App) selectAllVisibleTree(flat []flatTreeRow) {
	if len(flat) == 0 {
		return
	}
	m := a.ensureTreeSelectedMap()
	clear(m)
	for _, item := range flat {
		if a.treeRowBulkSelectable(item.node) {
			m[item.node.relPath] = true
		}
	}
	if a.treeAnchorRel == "" {
		a.treeAnchorRel = flat[0].node.relPath
	}
	if a.treeFocusedRel == "" {
		a.treeFocusedRel = flat[len(flat)-1].node.relPath
	}
}

// treeRowBulkSelectable reports whether ⌘A / Shift-range selection may include the
// row. While a filter is active every folder is force-expanded and shown only as a
// container of matching files; selecting it would make batch delete remove the whole
// folder, including files hidden by the filter, so folders are skipped then.
func (a *App) treeRowBulkSelectable(n *treeNode) bool {
	if n == nil || n.isWorkspaceRoot {
		return false
	}
	return !n.isDir || strings.TrimSpace(a.treeFilter) == ""
}

// unsavedTabsAffectedByDelete counts open tabs with unsaved edits that deleting
// relPaths (files, or folders with everything inside them) would close and discard.
func (a *App) unsavedTabsAffectedByDelete(relPaths []string) int {
	if a.eng == nil || len(relPaths) == 0 {
		return 0
	}
	count := 0
	for abs, tab := range a.tabs {
		if !tab.modified() {
			continue
		}
		for _, rel := range relPaths {
			target := a.resolveTreeAbsPath(rel)
			if abs == target || strings.HasPrefix(abs, target+string(filepath.Separator)) {
				count++
				break
			}
		}
	}
	return count
}

func findFlatTreeRow(flat []flatTreeRow, rel string) int {
	if rel == "" {
		return -1
	}
	for i, it := range flat {
		if it.node.relPath == rel {
			return i
		}
	}
	return -1
}

// selectedTreePaths returns currently selected relative paths in visible tree order
// (plus any still-existing selected paths hidden inside collapsed directories).
func (a *App) selectedTreePaths(flat []flatTreeRow) []string {
	if len(a.treeSelected) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(a.treeSelected))
	out := make([]string, 0, len(a.treeSelected))
	for _, it := range flat {
		rel := it.node.relPath
		if a.treeSelected[rel] && !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	if len(out) < len(a.treeSelected) {
		known := make(map[string]bool, len(a.files)+len(a.workspaceDirs))
		for i := range a.files {
			known[filepath.ToSlash(a.files[i].RelPath)] = true
		}
		for _, d := range a.workspaceDirs {
			known[strings.TrimSuffix(filepath.ToSlash(d), "/")] = true
		}
		var extras []string
		for rel := range a.treeSelected {
			if !seen[rel] && known[rel] {
				extras = append(extras, rel)
			}
		}
		sort.Strings(extras)
		out = append(out, extras...)
	}
	return out
}

// dedupeNestedRelPaths removes duplicate paths and omits any child path already
// covered by a selected ancestor directory so batch delete/move never double-acts.
func dedupeNestedRelPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(paths))
	norm := make([]string, 0, len(paths))
	for _, raw := range paths {
		p := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(raw)), "/")
		if p == "" || p == "." || seen[p] {
			continue
		}
		seen[p] = true
		norm = append(norm, p)
	}
	sort.Slice(norm, func(i, j int) bool {
		if len(norm[i]) != len(norm[j]) {
			return len(norm[i]) < len(norm[j])
		}
		return norm[i] < norm[j]
	})
	out := make([]string, 0, len(norm))
	for _, p := range norm {
		covered := false
		for _, kept := range out {
			if strings.HasPrefix(p, kept+"/") {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, p)
		}
	}
	return out
}

func (a *App) isTreeRelDir(rel string, flat []flatTreeRow) bool {
	if idx := findFlatTreeRow(flat, rel); idx >= 0 {
		return flat[idx].node.isDir
	}
	if a.eng != nil {
		if info, err := os.Stat(a.resolveTreeAbsPath(rel)); err == nil {
			return info.IsDir()
		}
	}
	return false
}

func (a *App) makeTreeDragItem(n *treeNode, flat []flatTreeRow) treeDragItem {
	item := treeDragItem{RelPath: n.relPath, IsDir: n.isDir}
	if len(a.treeSelected) > 1 && a.treeSelected[n.relPath] {
		targets := dedupeNestedRelPaths(a.selectedTreePaths(flat))
		if len(targets) > 1 {
			entries := make([]treeDragEntry, 0, len(targets))
			for _, rel := range targets {
				entries = append(entries, treeDragEntry{
					RelPath: rel,
					IsDir:   a.isTreeRelDir(rel, flat),
				})
			}
			item.Items = entries
		}
	}
	return item
}

func (a *App) requestDeleteTreePaths(relPaths []string) {
	var filtered []string
	skippedRoot := false
	for _, rel := range relPaths {
		if a.eng != nil {
			if _, isRoot := a.eng.IsWorkspaceRootRel(rel); isRoot {
				skippedRoot = true
				continue
			}
		}
		filtered = append(filtered, rel)
	}
	targets := dedupeNestedRelPaths(filtered)
	if len(targets) == 0 {
		if skippedRoot {
			a.statusMsg = a.tr("不能删除工作区根目录，请右键选择「从工作区移除」", "Cannot delete a workspace root; right-click and choose Remove from Workspace")
		}
		return
	}
	a.treeDeleteTargets = targets
	a.treeDeleteConfirm = true
}

func (a *App) deleteTreePath(relPath string) {
	a.deleteTreePaths([]string{relPath})
}

func (a *App) deleteTreePaths(relPaths []string) {
	targets := dedupeNestedRelPaths(relPaths)
	if len(targets) == 0 {
		return
	}
	deleted := 0
	var errs []string
	for _, relPath := range targets {
		cleanAbs := a.resolveTreeAbsPath(relPath)
		if err := a.eng.DeletePath(relPath); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", filepath.Base(relPath), err))
			continue
		}
		deleted++
		// Close exact file tab AND any open tabs nested inside a deleted directory.
		prefix := cleanAbs + string(filepath.Separator)
		var toClose []string
		for abs := range a.tabs {
			if abs == cleanAbs || strings.HasPrefix(abs, prefix) {
				toClose = append(toClose, abs)
			}
		}
		for _, abs := range toClose {
			a.closeTab(abs)
			delete(a.tabs, abs)
		}
		// Keep split pane tabs consistent too.
		if len(a.splitOpenOrder) > 0 {
			kept := a.splitOpenOrder[:0]
			for _, abs := range a.splitOpenOrder {
				if abs == cleanAbs || strings.HasPrefix(abs, prefix) {
					continue
				}
				kept = append(kept, abs)
			}
			a.splitOpenOrder = kept
		}
		if a.splitAbs == cleanAbs || strings.HasPrefix(a.splitAbs, prefix) {
			if len(a.splitOpenOrder) > 0 {
				a.splitAbs = a.splitOpenOrder[len(a.splitOpenOrder)-1]
			} else {
				a.splitAbs = ""
				a.splitEditor = nil
				a.splitAppliedDiagsInit = false
				a.splitAppliedDiags = nil
				a.splitAppliedDiagsAbs = ""
				a.splitOpen = false
			}
		}

		// Prune expanded & selection maps for the deleted path and any children.
		relPrefix := relPath + "/"
		for k := range a.expandedDirs {
			if k == relPath || strings.HasPrefix(k, relPrefix) {
				delete(a.expandedDirs, k)
			}
		}
		for k := range a.treeSelected {
			if k == relPath || strings.HasPrefix(k, relPrefix) {
				delete(a.treeSelected, k)
			}
		}
		if a.treeSelectedDir == relPath || strings.HasPrefix(a.treeSelectedDir, relPrefix) {
			a.treeSelectedDir = ""
		}
		if a.treeAnchorRel == relPath || strings.HasPrefix(a.treeAnchorRel, relPrefix) {
			a.treeAnchorRel = ""
		}
		if a.treeFocusedRel == relPath || strings.HasPrefix(a.treeFocusedRel, relPrefix) {
			a.treeFocusedRel = ""
		}
	}

	invalidateTreeModTimeCache()
	a.refreshFiles()
	a.refreshGit()

	switch {
	case len(errs) > 0 && deleted == 0:
		a.statusMsg = a.tr("删除失败: ", "Delete failed: ") + strings.Join(errs, "; ")
		a.notifyToast(a.tr("删除失败", "Delete Failed"), strings.Join(errs, "; "), "error")
	case len(errs) > 0:
		msg := fmt.Sprintf(a.tr("已删除 %d 项，%d 项失败", "Deleted %d, %d failed"), deleted, len(errs))
		a.statusMsg = msg
		a.notifyToast(msg, strings.Join(errs, "; "), "warning")
	case deleted == 1:
		a.statusMsg = a.tr("已删除 ", "Deleted ") + targets[0]
	default:
		msg := fmt.Sprintf(a.tr("已删除 %d 个项目", "Deleted %d items"), deleted)
		a.statusMsg = msg
		a.notifyToast(a.tr("批量删除完成", "Batch Delete Complete"), msg, "success")
	}
}

func (a *App) treeDeleteConfirmModal(c *ui.Context, p theme.Palette) {
	if !a.treeDeleteConfirm || len(a.treeDeleteTargets) == 0 {
		a.treeDeleteConfirm = false
		a.treeDeleteTargets = nil
		return
	}
	targets := a.treeDeleteTargets
	confirmDelete := func() {
		toDelete := append([]string(nil), a.treeDeleteTargets...)
		a.treeDeleteConfirm = false
		a.treeDeleteTargets = nil
		a.deleteTreePaths(toDelete)
	}
	cancelDelete := func() {
		a.treeDeleteConfirm = false
		a.treeDeleteTargets = nil
	}

	wincFloatingCard(c, p, &a.treeDeleteConfirm, 440, func() {
		body := ui.Column(c.Key("tree-del-modal")).FillWidth().Padding(16, 18).Gap(10).Focusable().AutoFocus()
		if body.OverlayShortcut(0, ui.KeyEnter) {
			confirmDelete()
			return
		}
		body.Children(func() {
			title := fmt.Sprintf(a.tr("确认删除选中的 %d 个项目？", "Delete %d selected items?"), len(targets))
			if len(targets) == 1 {
				title = fmt.Sprintf(a.tr("确认删除「%s」？", "Delete %q?"), filepath.Base(targets[0]))
			}
			ui.Text(c, title).FontSize(13.5).Bold().TextColor(p.Text)
			ui.Text(c, a.tr("删除后无法撤回，文件夹将连同其全部子文件一并从磁盘移除。", "This permanently removes the selected files and folders from disk.")).
				FontSize(11.5).TextColor(p.TextMuted)
			if unsaved := a.unsavedTabsAffectedByDelete(targets); unsaved > 0 {
				ui.Text(c, fmt.Sprintf(a.tr("%d 个受影响的已打开文件有未保存的更改，删除后这些更改将被丢弃。",
					"%d affected open file(s) have unsaved changes that will be discarded."), unsaved)).
					FontSize(11.5).Bold().TextColor(p.Error)
			}

			ui.Scroll(c.Key("tree-del-preview")).MaxHeight(180).FillWidth().
				Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
				ui.Column(c).Padding(6, 8).Gap(4).FillWidth().Children(func() {
					for _, rel := range targets {
						r := rel
						isDir := a.isTreeRelDir(r, nil)
						ui.Row(c.Key("del-item:" + r)).Height(22).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
							if isDir {
								theme.DrawIcon(c, theme.IconFolder, 13, p.TextMuted)
							} else {
								theme.DrawFileIcon(c, filepath.Base(r), p)
							}
							ui.Text(c, r).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						})
					}
				})
			})

			ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Text(c, a.tr("Enter 确认 · Esc 取消", "Enter to delete · Esc to cancel")).
					FontSize(10.5).TextColor(p.TextDim).Grow(1)
				if wincPillBtn(c, p, "tree-del-cancel", a.tr("取消", "Cancel"), false) {
					cancelDelete()
				}
				delLabel := a.tr("确认删除", "Delete")
				if len(targets) > 1 {
					delLabel = fmt.Sprintf(a.tr("删除 %d 项", "Delete %d"), len(targets))
				}
				if wincDangerBtn(c, p, "tree-del-confirm", delLabel) {
					confirmDelete()
				}
			})
		})
	})
	if !a.treeDeleteConfirm {
		a.treeDeleteTargets = nil
	}
}

func canDropSingleTreeEntry(relPath string, isDir bool, dstDir string) bool {
	src := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(relPath)), "/")
	dst := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(dstDir)), "/")
	if src == "" {
		return false
	}
	srcParent := filepath.ToSlash(filepath.Dir(src))
	if srcParent == "." {
		srcParent = ""
	}
	if srcParent == dst {
		return false
	}
	if isDir {
		if dst == src || strings.HasPrefix(dst, src+"/") {
			return false
		}
	}
	return true
}

func canDropTreeItem(item treeDragItem, dstDir string) bool {
	if len(item.Items) > 0 {
		anyValid := false
		for _, sub := range item.Items {
			if canDropSingleTreeEntry(sub.RelPath, sub.IsDir, dstDir) {
				anyValid = true
			}
		}
		return anyValid
	}
	return canDropSingleTreeEntry(item.RelPath, item.IsDir, dstDir)
}

func remapMovedAbsPath(p, oldAbs, newAbs string, isDir bool) (string, bool) {
	clean := filepath.Clean(p)
	if clean == oldAbs {
		return newAbs, true
	}
	if isDir {
		prefix := oldAbs + string(filepath.Separator)
		if strings.HasPrefix(clean, prefix) {
			return filepath.Join(newAbs, strings.TrimPrefix(clean, prefix)), true
		}
	}
	return p, false
}

func (a *App) moveTreeItemToDir(item treeDragItem, dstDir string) {
	if !canDropTreeItem(item, dstDir) {
		return
	}
	if len(item.Items) > 1 {
		dstDir = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(dstDir)), "/")
		var moves []fsMoveRecord
		var errs []string
		for _, sub := range item.Items {
			if !canDropSingleTreeEntry(sub.RelPath, sub.IsDir, dstDir) {
				continue
			}
			subSrc := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(sub.RelPath)), "/")
			subDst := filepath.Base(subSrc)
			if dstDir != "" {
				subDst = dstDir + "/" + subDst
			}
			if err := a.moveSingleTreeEntry(subSrc, sub.IsDir, dstDir); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", filepath.Base(subSrc), err))
			} else {
				moves = append(moves, fsMoveRecord{OldRel: subSrc, NewRel: subDst, IsDir: sub.IsDir})
			}
		}
		moved := len(moves)
		if dstDir != "" && moved > 0 {
			a.expandAncestors(dstDir + "/_")
			a.expandedDirs[dstDir] = true
		}
		a.clearTreeSelection()
		invalidateTreeModTimeCache()
		a.refreshFiles()
		a.refreshGit()
		destLabel := a.tr("根目录", "root")
		if dstDir != "" {
			destLabel = dstDir
		}
		var entryID uint64
		if moved > 0 {
			label := fmt.Sprintf(a.tr("移动 %d 项 → %s", "Move %d items → %s"), moved, destLabel)
			entryID = a.pushFSUndo(fsUndoEntry{
				Kind:  fsUndoMove,
				Label: label,
				Moves: moves,
			})
			a.focusFileTree()
		}
		if len(errs) > 0 {
			msg := fmt.Sprintf(a.tr("已移动 %d 项，%d 项失败", "Moved %d, %d failed"), moved, len(errs))
			a.statusMsg = msg
			a.notifyToast(msg, strings.Join(errs, "; "), "warning")
		} else if moved > 0 {
			msg := fmt.Sprintf(a.tr("已移动 %d 项 → %s", "Moved %d items → %s"), moved, destLabel)
			a.statusMsg = msg
			a.notifyUndoableFSToast(a.tr("批量移动完成", "Items Moved"), msg, entryID)
		}
		return
	}

	srcRel := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(item.RelPath)), "/")
	dstDir = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(dstDir)), "/")
	base := filepath.Base(srcRel)
	dstRel := base
	if dstDir != "" {
		dstRel = dstDir + "/" + base
	}
	if err := a.moveSingleTreeEntry(srcRel, item.IsDir, dstDir); err != nil {
		a.statusMsg = a.tr("移动失败: ", "Move failed: ") + err.Error()
		a.notifyToast(a.tr("移动失败", "Move Failed"), err.Error(), "error")
		return
	}
	if dstDir != "" {
		a.expandAncestors(dstDir + "/_")
		a.expandedDirs[dstDir] = true
	}
	destLabel := a.tr("根目录", "root")
	if dstDir != "" {
		destLabel = dstDir
	}
	entryID := a.pushFSUndo(fsUndoEntry{
		Kind:  fsUndoMove,
		Label: fmt.Sprintf(a.tr("移动 %s → %s", "Move %s → %s"), base, destLabel),
		Moves: []fsMoveRecord{{OldRel: srcRel, NewRel: dstRel, IsDir: item.IsDir}},
	})
	a.focusFileTree()
	invalidateTreeModTimeCache()
	a.refreshFiles()
	a.refreshGit()
	a.revealFileInTree(dstRel)
	a.statusMsg = fmt.Sprintf(a.tr("已移动 %s → %s（%s 可撤销）", "Moved %s → %s (%s to undo)"), base, destLabel, keymap.DisplayStroke("⌘Z"))
	a.notifyUndoableFSToast(a.tr("文件已移动", "Item Moved"), fmt.Sprintf("%s → %s", srcRel, dstRel), entryID)
}

func (a *App) moveSingleTreeEntry(srcRel string, isDir bool, dstDir string) error {
	srcRel = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(srcRel)), "/")
	dstDir = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(dstDir)), "/")
	base := filepath.Base(srcRel)
	dstRel := base
	if dstDir != "" {
		dstRel = dstDir + "/" + base
	}
	_, err := a.renameTreeEntry(srcRel, dstRel, isDir)
	return err
}

func revealInOSFileManager(absPath string) {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("open", "-R", absPath).Start()
	case "linux":
		_ = exec.Command("xdg-open", filepath.Dir(absPath)).Start()
	}
}

func projectMonogram(name string) string {
	clean := strings.TrimSpace(name)
	if clean == "" {
		return "GO"
	}
	runes := []rune(clean)
	if len(runes) >= 2 {
		return strings.ToUpper(string(runes[:2]))
	}
	return strings.ToUpper(string(runes[0]))
}

// sidebarView is the resizable drawer. Its navigation stays in the rail, and
// workspace switcher + sidebar toggle live in the unified top bar.
func (a *App) sidebarView(c *ui.Context, p theme.Palette) {
	ui.Column(c).Fill().Background(p.CardBg).Radius(theme.RadiusIsland).
		BorderWidth(1).BorderColor(p.Border).Clip().Children(func() {
		if pid, vid, ok := strings.Cut(a.plugins.activeSidebarKey, ":"); ok && pid != "" {
			a.pluginSidebarBody(c, p, pid, vid)
			return
		}
		if a.sidebarTab == sidebarAgents {
			a.agentsSidebarView(c, p)
			return
		}
		if a.sidebarTab == sidebarPlugins {
			if key := a.plugins.sidePanel; key != "" {
				a.surfacePanelView(c, p, key)
				return
			}
			a.pluginCenter(c, p)
			return
		}
		a.sidebarToolbar(c, p)
		switch a.sidebarTab {
		case sidebarFiles:
			a.explorerSidebarBody(c, p)
		case sidebarSearch:
			a.searchSidebarBody(c, p)
		case sidebarGit:
			a.changesSidebarBody(c, p)
		case sidebarDependencies:
			a.depsSidebarBody(c, p)
		}
	})
}

func (a *App) projectSwitcherButton(c *ui.Context, p theme.Palette, maxW float32) {
	wsRoots := a.eng.WorkspaceRoots()
	projName := filepath.Base(a.eng.RootDir())
	mono := projectMonogram(projName)
	projTip := a.eng.RootDir()
	if len(wsRoots) > 1 {
		projName = a.tr("工作区", "Workspace")
		names := make([]string, 0, len(wsRoots))
		for _, r := range wsRoots {
			names = append(names, r.Name)
		}
		projTip = strings.Join(names, " · ")
	}
	badgeBg := ui.Hex("#C2C8D4")
	badgeFg := ui.Hex("#1B1E24")
	if !p.Dark {
		badgeBg = ui.Hex("#D8DDE6")
		badgeFg = ui.Hex("#24272E")
	}

	projBtn := ui.Row(c.Key("sb-proj-btn")).Height(26).MinWidth(0).Padding(0, 5, 0, 3).Gap(5).
		AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
		Tooltip(projTip).Transition(theme.HoverTransition())
	if maxW > 0 {
		projBtn.MaxWidth(maxW)
	}
	if projBtn.Hovered() {
		projBtn.Background(p.Hover)
	}
	projBtn.Children(func() {
		// Winc circular 20x20 project monogram avatar (e.g. `HA harbor ⌄`)
		if len(wsRoots) > 1 {
			theme.DrawIcon(c, theme.IconFolder, 14, p.Accent)
		} else {
			ui.Row(c).Width(20).Height(20).Shrink(0).Center().Radius(10).Background(badgeBg).Children(func() {
				ui.Text(c, mono).FontSize(9).Bold().TextColor(badgeFg).SingleLine()
			})
		}
		ui.Text(c, projName).FontSize(12.5).Bold().TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
		if len(wsRoots) > 1 {
			ui.Row(c).Height(16).Padding(0, 4).Shrink(0).Center().Radius(8).Background(p.Accent.Alpha(0.16)).Children(func() {
				ui.Textf(c, a.tr("%d 个项目", "%d projects"), len(wsRoots)).FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
			})
		}
		theme.DrawIcon(c, theme.IconChevD, 11, p.TextDim)
	})
	projBtn.ContextMenu(func(m *ui.Menu) {
		if m.Item(a.tr("添加文件夹到当前工作区...", "Add Folder to Workspace...")).Chosen() {
			a.pickFolderAndAddToWorkspace()
		}
		m.Separator()
		followLbl := "开启切换文件自动跟随"
		if a.cfg.AutoFollowTree {
			followLbl = "✓ 切换文件时自动跟随定位"
		}
		if m.Item(followLbl).Chosen() {
			a.cfg.AutoFollowTree = !a.cfg.AutoFollowTree
			a.persistSettings()
		}
		filterLbl := "显示文件名过滤条"
		if a.treeFilterOpen {
			filterLbl = "隐藏文件名过滤条"
		}
		if m.Item(filterLbl).Chosen() {
			a.treeFilterOpen = !a.treeFilterOpen
			if !a.treeFilterOpen {
				a.treeFilter = ""
			}
		}
		sortLbl := a.tr("按修改时间排序", "Sort by Modified Time")
		if a.fileTreeSortByModTime {
			sortLbl = a.tr("✓ 按修改时间排序（点击恢复按名称）", "✓ Sorted by Modified Time (Click for Name)")
		}
		if m.Item(sortLbl).Chosen() {
			a.fileTreeSortByModTime = !a.fileTreeSortByModTime
			invalidateTreeModTimeCache()
		}
		compactLbl := a.tr("合并单子目录 (Compact Folders)", "Compact Middle Folders")
		if a.fileTreeCompactFolders {
			compactLbl = a.tr("✓ 合并单子目录 (Compact Folders)", "✓ Compact Middle Folders")
		}
		if m.Item(compactLbl).Chosen() {
			a.fileTreeCompactFolders = !a.fileTreeCompactFolders
			invalidateTreeModTimeCache()
		}
		m.Separator()
		if m.Item("复制工作区路径").Chosen() {
			c.WriteClipboard(a.eng.RootDir())
			a.statusMsg = "已复制工作区路径"
		}
		if m.Item("在访达中显示工作区").Chosen() {
			revealInOSFileManager(a.eng.RootDir())
		}
	})
	if projBtn.Clicked() {
		a.openProjectPicker()
	}
}

func (a *App) sidebarToolbar(c *ui.Context, p theme.Palette) {
	ui.Row(c).Height(36).Shrink(0).FillWidth().Padding(0, 8, 0, 10).Gap(3).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		if a.sidebarWidth >= 200 || a.sidebarTab != sidebarFiles {
			ui.Text(c, a.sidebarTitle(a.sidebarTab)).SingleLine().MinWidth(0).Ellipsis("…").FontSize(12).Bold().TextColor(p.Text)
		}
		ui.Box(c).Grow(1)
		ui.Row(c).Gap(2).AlignItems(ui.Center).Shrink(0).Children(func() {
			if a.sidebarTab == 0 {
				if wincIconBtn(c, p, "sb-new-file", theme.IconNewFile, 22, a.treeEditMode == "new_file", false, "新建文件") {
					a.beginTreeCreate("new_file", a.treeTargetDir())
				}
				if wincIconBtn(c, p, "sb-new-dir", theme.IconNewFolder, 22, a.treeEditMode == "new_folder", false, "新建目录") {
					a.beginTreeCreate("new_folder", a.treeTargetDir())
				}
				if wincIconBtn(c, p, "sb-refresh", theme.IconClock, 22, false, false, "刷新文件树与 Git 状态") {
					invalidateTreeModTimeCache()
					a.refreshFiles()
					a.refreshGit()
					a.statusMsg = "已刷新工作区与 Git 状态"
				}
				if wincIconBtn(c, p, "sb-collapse", theme.IconCollapseAll, 22, false, false, "全部折叠目录") {
					a.collapseAllTreeDirs()
					a.statusMsg = "已折叠全部目录"
				}
				if wincIconBtn(c, p, "sb-locate", theme.IconLocate, 22, false, false, "定位并跟随当前打开的文件") {
					if rel := a.activeRelPath(); rel != "" {
						a.revealFileInTree(rel)
						a.statusMsg = "已定位至 " + rel
					}
				}
			} else {
				if wincIconBtn(c, p, "sb-refresh", theme.IconClock, 22, false, false, "刷新") {
					invalidateTreeModTimeCache()
					a.refreshFiles()
					a.refreshGit()
				}
			}
		})
	})

}

type treeRenderBatch struct {
	multiDragEntries []treeDragEntry
	cutSet           map[string]bool
	agentEditedSet   map[string]bool
}

func (a *App) prepareTreeRenderBatch(flat []flatTreeRow, selectedPaths []string) treeRenderBatch {
	var batch treeRenderBatch
	if len(selectedPaths) > 1 {
		targets := dedupeNestedRelPaths(selectedPaths)
		if len(targets) > 1 {
			isDirByRel := make(map[string]bool, len(targets))
			for _, it := range flat {
				if a.treeSelected[it.node.relPath] {
					isDirByRel[it.node.relPath] = it.node.isDir
				}
			}
			entries := make([]treeDragEntry, 0, len(targets))
			for _, rel := range targets {
				isDir, ok := isDirByRel[rel]
				if !ok {
					isDir = a.isTreeRelDir(rel, flat)
				}
				entries = append(entries, treeDragEntry{
					RelPath: rel,
					IsDir:   isDir,
				})
			}
			batch.multiDragEntries = entries
		}
	}
	if a.treeClipCut && len(a.treeClipPaths) > 0 {
		batch.cutSet = make(map[string]bool, len(a.treeClipPaths))
		for _, p := range a.treeClipPaths {
			batch.cutSet[p] = true
		}
	}
	if a.eng != nil {
		if edited := a.eng.AgentEditedFiles(); len(edited) > 0 {
			batch.agentEditedSet = make(map[string]bool, len(edited))
			for _, abs := range edited {
				batch.agentEditedSet[abs] = true
			}
		}
	}
	return batch
}

func (b treeRenderBatch) dragItemFor(n *treeNode, selected map[string]bool) treeDragItem {
	item := treeDragItem{RelPath: n.relPath, IsDir: n.isDir}
	if len(b.multiDragEntries) > 1 && selected[n.relPath] {
		item.Items = b.multiDragEntries
	}
	return item
}

func (b treeRenderBatch) isCut(relPath string) bool {
	if len(b.cutSet) == 0 {
		return false
	}
	clean := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(relPath)), "/")
	return b.cutSet[clean]
}

func (b treeRenderBatch) isAgentEdited(absPath string) bool {
	if len(b.agentEditedSet) == 0 {
		return false
	}
	return b.agentEditedSet[filepath.Clean(absPath)]
}

func (a *App) explorerSidebarBody(c *ui.Context, p theme.Palette) {
	// Optional compact filter bar (hidden by default to match Winc's ultra-clean tree)
	if a.treeFilterOpen {
		ui.Row(c).Padding(2, 8, 4, 8).Gap(4).AlignItems(ui.Center).Children(func() {
			ui.SearchField(c, &a.treeFilter).Grow(1).AutoFocus().Placeholder("筛选文件...")
			if wincIconBtn(c, p, "tree-filter-close", theme.IconClose, 20, false, false, "关闭筛选") {
				a.treeFilter = ""
				a.treeFilterOpen = false
			}
		})
	}

	_, flat, rowOffsets, filterActive := a.cachedVisibleFileTreeWithOffsets()

	// Inline creation bar at root if creating in root directory
	if (a.treeEditMode == "new_file" || a.treeEditMode == "new_folder") && a.treeEditTarget == "" {
		a.inlineTreeInputRow(c, p, 0)
	}

	activeRel := filepath.ToSlash(a.activeRelPath())
	var selectedPaths []string
	if len(a.treeSelected) > 1 {
		selectedPaths = a.selectedTreePaths(flat)
	}

	// Compact multi-selection action bar when 2+ files/folders are selected.
	if len(selectedPaths) > 1 {
		ui.Row(c.Key("tree-multi-bar")).Height(28).Shrink(0).Padding(0, 8).Gap(6).AlignItems(ui.Center).
			Background(p.Accent.Alpha(0.10)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Textf(c, a.tr("已选 %d 项", "%d selected"), len(selectedPaths)).
				FontSize(11).Bold().TextColor(p.Accent).Grow(1).MinWidth(0).SingleLine()
			delBtn := ui.Row(c.Key("tree-multi-del")).Height(20).Padding(0, 7).Gap(4).AlignItems(ui.Center).
				Radius(4).Background(p.Error.Alpha(0.14)).Cursor(ui.CursorPointer).
				Tooltip(fmt.Sprintf(a.tr("删除所选项目 (%s / Delete)", "Delete selected items (%s / Delete)"), keymap.DisplayStroke("⌘⌫")))
			if delBtn.Hovered() {
				delBtn.Background(p.Error.Alpha(0.24))
			}
			delBtn.Children(func() {
				ui.Text(c, a.tr("删除", "Delete")).FontSize(10.5).Bold().TextColor(p.Error).SingleLine()
			})
			if delBtn.Clicked() {
				a.requestDeleteTreePaths(selectedPaths)
			}
			if wincIconBtn(c, p, "tree-multi-clear", theme.IconClose, 20, false, false, a.tr("取消多选 (Esc)", "Clear Selection (Esc)")) {
				a.clearTreeSelection()
			}
		})
	}

	treeScrollEl := ui.Scroll(c.Key("tree-root-drop")).Grow(1).FillWidth().Focusable()
	if a.pendingFocusTree {
		treeScrollEl.Focus(ui.FocusOptions{PreventScroll: true})
		a.pendingFocusTree = false
	}
	treeFocused := treeScrollEl.FocusWithin()

	// File tree Undo/Redo (⌘Z / ⇧⌘Z) works even when the tree is currently empty.
	if a.treeEditMode == "" && !a.hasBlockingModal() {
		if treeScrollEl.Shortcut(ui.Cmd|ui.Shift, ui.KeyZ) && !c.ShortcutRepeated() {
			a.redoWorkspaceFS()
		} else if treeScrollEl.Shortcut(ui.Cmd, ui.KeyZ) && !c.ShortcutRepeated() {
			a.undoWorkspaceFS()
		} else if ui.Cmd == ui.Ctrl && treeScrollEl.Shortcut(ui.Ctrl, ui.KeyY) && !c.ShortcutRepeated() {
			a.redoWorkspaceFS()
		}
	}

	// Keyboard multi-selection, navigation, clipboard (⌘C/⌘X/⌘V/⌘D), new file/folder,
	// rename, and batch delete shortcuts while the file tree is focused.
	if a.treeEditMode == "" && !a.hasBlockingModal() && len(flat) > 0 {
		moveTreeFocus := func(delta int, extend bool) {
			curIdx := -1
			curRel := a.treeFocusedRel
			if curRel == "" {
				curRel = activeRel
			}
			for i, it := range flat {
				if it.node.relPath == curRel {
					curIdx = i
					break
				}
			}
			var nextIdx int
			if curIdx < 0 {
				if delta >= 0 {
					nextIdx = 0
				} else {
					nextIdx = len(flat) - 1
				}
			} else {
				nextIdx = curIdx + delta
				if nextIdx < 0 {
					nextIdx = 0
				} else if nextIdx >= len(flat) {
					nextIdx = len(flat) - 1
				}
			}
			target := flat[nextIdx].node
			if extend {
				if a.treeAnchorRel == "" && curIdx >= 0 {
					a.treeAnchorRel = flat[curIdx].node.relPath
				}
				a.selectTreeRange(flat, target.relPath, false)
			} else {
				a.setSingleTreeSelection(target.relPath, target.isDir)
			}
			a.pendingTreeFocusScroll = target.relPath
		}

		targetTreeDir := func() string {
			if idx := findFlatTreeRow(flat, a.treeFocusedRel); idx >= 0 {
				n := flat[idx].node
				if n.isDir {
					return n.relPath
				}
				parent := filepath.ToSlash(filepath.Dir(n.relPath))
				if parent == "." {
					return ""
				}
				return parent
			}
			return a.treeSelectedDir
		}
		activeTargets := func() []string {
			targets := a.selectedTreePaths(flat)
			if len(targets) == 0 && a.treeFocusedRel != "" {
				targets = []string{a.treeFocusedRel}
			}
			return targets
		}

		if treeScrollEl.Shortcut(ui.Cmd, ui.KeyA) {
			a.selectAllVisibleTree(flat)
		}
		if treeScrollEl.Shortcut(0, ui.KeyEscape) {
			if a.treeClipCut && len(a.treeClipPaths) > 0 {
				a.clearTreeClipboard()
				a.statusMsg = a.tr("已取消剪切", "Cut canceled")
			} else if len(a.treeSelected) > 0 {
				a.clearTreeSelection()
			}
		}
		if treeScrollEl.Shortcut(0, ui.KeyDown) {
			moveTreeFocus(+1, false)
		}
		if treeScrollEl.Shortcut(0, ui.KeyUp) {
			moveTreeFocus(-1, false)
		}
		if treeScrollEl.Shortcut(ui.Shift, ui.KeyDown) {
			moveTreeFocus(+1, true)
		}
		if treeScrollEl.Shortcut(ui.Shift, ui.KeyUp) {
			moveTreeFocus(-1, true)
		}
		if treeScrollEl.Shortcut(0, ui.KeyRight) {
			if idx := findFlatTreeRow(flat, a.treeFocusedRel); idx >= 0 {
				it := flat[idx]
				if it.node.isDir {
					if !it.open {
						a.expandedDirs[it.node.relPath] = true
					} else if idx+1 < len(flat) && flat[idx+1].depth > it.depth {
						child := flat[idx+1].node
						a.setSingleTreeSelection(child.relPath, child.isDir)
						a.pendingTreeFocusScroll = child.relPath
					}
				}
			}
		}
		if treeScrollEl.Shortcut(0, ui.KeyLeft) {
			if idx := findFlatTreeRow(flat, a.treeFocusedRel); idx >= 0 {
				it := flat[idx]
				if it.node.isDir && it.open {
					a.expandedDirs[it.node.relPath] = false
				} else if it.depth > 0 {
					for j := idx - 1; j >= 0; j-- {
						if flat[j].node.isDir && flat[j].depth < it.depth {
							parent := flat[j].node
							a.setSingleTreeSelection(parent.relPath, true)
							a.pendingTreeFocusScroll = parent.relPath
							break
						}
					}
				}
			}
		}
		if treeScrollEl.Shortcut(0, ui.KeyEnter) || treeScrollEl.Shortcut(ui.Cmd, ui.KeyDown) {
			if idx := findFlatTreeRow(flat, a.treeFocusedRel); idx >= 0 {
				n := flat[idx].node
				if n.isDir {
					a.expandedDirs[n.relPath] = !flat[idx].open
				} else if n.entry != nil {
					a.openFileTab(n.entry.AbsPath)
					a.pendingFocusEditorAbs = filepath.Clean(n.entry.AbsPath)
				}
			}
		}
		if treeScrollEl.Shortcut(0, ui.KeySpace) {
			if idx := findFlatTreeRow(flat, a.treeFocusedRel); idx >= 0 {
				n := flat[idx].node
				if !n.isDir && n.entry != nil {
					a.openFilePreview(n.entry.AbsPath)
					a.suppressAutoFocusAbs = filepath.Clean(n.entry.AbsPath)
				}
			}
		}
		if treeScrollEl.Shortcut(ui.Cmd, ui.KeyBackspace) ||
			treeScrollEl.Shortcut(0, ui.KeyDelete) ||
			treeScrollEl.Shortcut(0, ui.KeyBackspace) {
			if targets := activeTargets(); len(targets) > 0 {
				a.requestDeleteTreePaths(targets)
			}
		}
		if treeScrollEl.Shortcut(0, ui.KeyF2) || treeScrollEl.Shortcut(ui.Shift, ui.KeyF6) {
			if targets := activeTargets(); len(targets) == 1 {
				a.beginTreeRename(targets[0])
			}
		}
		if treeScrollEl.Shortcut(ui.Cmd, ui.KeyC) {
			if targets := activeTargets(); len(targets) > 0 {
				a.copyTreeSelection(c, targets)
			}
		}
		if treeScrollEl.Shortcut(ui.Cmd, ui.KeyX) {
			if targets := activeTargets(); len(targets) > 0 {
				a.cutTreeSelection(targets)
			}
		}
		if treeScrollEl.Shortcut(ui.Cmd, ui.KeyV) {
			if len(a.treeClipPaths) > 0 {
				a.pasteTreeClipboard(targetTreeDir())
			}
		}
		if treeScrollEl.Shortcut(ui.Cmd, ui.KeyD) {
			if targets := activeTargets(); len(targets) == 1 {
				a.duplicateTreePath(targets[0])
			}
		}
		if treeScrollEl.Shortcut(ui.Cmd, ui.KeyN) {
			a.beginTreeCreate("new_file", targetTreeDir())
		}
		if treeScrollEl.Shortcut(ui.Alt|ui.Cmd, ui.KeyN) {
			a.beginTreeCreate("new_folder", targetTreeDir())
		}
		if treeScrollEl.Shortcut(ui.Alt|ui.Cmd, ui.KeyC) {
			if targets := activeTargets(); len(targets) > 0 {
				c.WriteClipboard(strings.Join(targets, "\n"))
				a.statusMsg = fmt.Sprintf(a.tr("已复制 %d 个相对路径", "Copied %d relative path(s)"), len(targets))
			}
		}
		if treeScrollEl.Shortcut(ui.Shift|ui.Alt|ui.Cmd, ui.KeyC) {
			if targets := activeTargets(); len(targets) > 0 {
				absList := make([]string, 0, len(targets))
				for _, rel := range targets {
					absList = append(absList, a.resolveTreeAbsPath(rel))
				}
				c.WriteClipboard(strings.Join(absList, "\n"))
				a.statusMsg = fmt.Sprintf(a.tr("已复制 %d 个绝对路径", "Copied %d absolute path(s)"), len(absList))
			}
		}
	}

	if dragItem, overRoot := ui.DragOver[treeDragItem](treeScrollEl); overRoot && canDropTreeItem(dragItem, "") {
		treeScrollEl.BorderWidth(1).BorderColor(p.Accent.Alpha(0.55))
	}
	treeScrollEl.ContextMenu(func(m *ui.Menu) {
		if m.Item("新建文件").Trailing(keymap.DisplayStroke("⌘N")).Chosen() {
			a.beginTreeCreate("new_file", "")
		}
		if m.Item("新建目录").Trailing(keymap.DisplayStroke("⌥⌘N")).Chosen() {
			a.beginTreeCreate("new_folder", "")
		}
		if len(a.treeClipPaths) > 0 {
			pasteLbl := a.tr("粘贴到根目录", "Paste into Root")
			if a.treeClipCut {
				pasteLbl = a.tr("移动到根目录", "Move into Root")
			}
			if m.Item(pasteLbl).Trailing(keymap.DisplayStroke("⌘V")).Chosen() {
				a.pasteTreeClipboard("")
			}
		}
		if len(a.fsUndoStack) > 0 || len(a.fsRedoStack) > 0 {
			m.Separator()
			if len(a.fsUndoStack) > 0 {
				top := a.fsUndoStack[len(a.fsUndoStack)-1]
				if m.Item(a.tr("撤销：", "Undo: ") + top.Label).Trailing(keymap.DisplayStroke("⌘Z")).Chosen() {
					a.undoWorkspaceFS()
				}
			}
			if len(a.fsRedoStack) > 0 {
				top := a.fsRedoStack[len(a.fsRedoStack)-1]
				if m.Item(a.tr("重做：", "Redo: ") + top.Label).Trailing(keymap.DisplayStroke("⇧⌘Z")).Chosen() {
					a.redoWorkspaceFS()
				}
			}
		}
		m.Separator()
		if m.Item("刷新文件树与 Git 状态").Chosen() {
			invalidateTreeModTimeCache()
			a.refreshFiles()
			a.refreshGit()
			a.statusMsg = "已刷新工作区与 Git 状态"
		}
		if m.Item("全部折叠目录").Chosen() {
			a.collapseAllTreeDirs()
		}
		m.Separator()
		if m.Item(a.tr("添加文件夹到工作区...", "Add Folder to Workspace...")).Chosen() {
			a.pickFolderAndAddToWorkspace()
		}
		if m.Item("切换项目 / 打开目录...").Chosen() {
			a.openProjectPicker()
		}
		if m.Item("在访达中显示工作区").Chosen() {
			revealInOSFileManager(a.eng.RootDir())
		}
	})
	// Apply programmatic reveal & keyboard focus scroll BEFORE TrackScroll so
	// adoptScroll immediately adopts the updated offset on the same frame and
	// the virtualized window includes the newly focused/edited row.
	viewH := treeScrollEl.Bounds().H
	if viewH <= 0 {
		viewH = 640
	}
	if a.pendingTreeReveal != "" {
		for idx, item := range flat {
			if !item.node.isDir && item.node.relPath == a.pendingTreeReveal && idx+1 < len(rowOffsets) {
				targetY := rowOffsets[idx] - viewH*0.35
				if targetY < 0 {
					targetY = 0
				}
				a.treeScroll.ScrollTo(0, targetY, ui.Smooth)
				break
			}
		}
		a.pendingTreeReveal = ""
	}
	if a.pendingTreeFocusScroll != "" {
		if idx := findFlatTreeRow(flat, a.pendingTreeFocusScroll); idx >= 0 && idx+1 < len(rowOffsets) {
			ensureTreeOffsetVisible(&a.treeScroll, rowOffsets[idx], rowOffsets[idx+1], treePadTop, viewH)
		}
		a.pendingTreeFocusScroll = ""
	}
	treeScrollEl.TrackScroll(&a.treeScroll)
	scrollY := a.treeScroll.Y

	batch := a.prepareTreeRenderBatch(flat, selectedPaths)
	var dirDropHandled bool
	treeScrollEl.Children(func() {
		if len(flat) == 0 && !filterActive && a.treeEditMode == "" {
			ui.Column(c).FillWidth().Padding(24, 14).Center().Gap(10).Children(func() {
				theme.DrawIcon(c, theme.IconFolder, 22, p.TextDim)
				ui.Text(c, "当前工作区为空").FontSize(12).Bold().TextColor(p.TextMuted)
				ui.Text(c, "选择一个本地项目文件夹即可开始编码").FontSize(11).TextColor(p.TextDim)
				if wincPillBtn(c, p, "tree-empty-open", fmt.Sprintf("打开文件夹... (%s)", keymap.DisplayStroke("⌘O")), true) {
					a.pickFolderAndSwitch()
				}
				if wincPillBtn(c, p, "tree-empty-newwin", fmt.Sprintf("新窗口打开项目 (%s)", keymap.DisplayStroke("⇧⌘N")), false) {
					a.pickFolderAndOpenNewWindow()
				}
			})
			return
		}
		first, last := treeVisibleRowRange(rowOffsets, scrollY, viewH, treePadTop, treeVirtualOverscan)
		if a.treeEditMode != "" && a.treeEditTarget != "" {
			if editIdx := findFlatTreeRow(flat, a.treeEditTarget); editIdx >= 0 && (editIdx < first || editIdx >= last) {
				if c.Shortcut(0, ui.KeyEscape) {
					a.treeEditMode = ""
					a.treeEditErr = ""
				}
			}
		}
		totalH := float32(0)
		if len(rowOffsets) > 0 {
			totalH = rowOffsets[len(rowOffsets)-1]
		}
		ui.Column(c).Padding(treePadTop, 6, 10, 6).Gap(0).FillWidth().Children(func() {
			if first > 0 {
				ui.Box(c.Key("tree-top-spacer")).Height(rowOffsets[first]).Shrink(0).FillWidth()
			}
			for i := first; i < last; i++ {
				item := flat[i]
				n := item.node
				depth := item.depth

				// Inline rename replaces the target row in-place
				if a.treeEditMode == "rename" && a.treeEditTarget == n.relPath {
					a.inlineTreeInputRow(c, p, depth)
					continue
				}

				if n.isDir {
					if a.renderTreeDirRow(c, p, n, depth, item.open, flat, treeScrollEl, treeFocused, batch) {
						dirDropHandled = true
					}
					// If creating inside this folder, render inline input as its first child!
					if (a.treeEditMode == "new_file" || a.treeEditMode == "new_folder") && a.treeEditTarget == n.relPath {
						a.inlineTreeInputRow(c, p, depth+1)
					}
					continue
				}

				a.renderTreeFileRow(c, p, n, depth, activeRel == n.relPath, flat, treeScrollEl, treeFocused, batch)
			}
			if last < len(flat) {
				botH := totalH - rowOffsets[last]
				if botH > 0 {
					ui.Box(c.Key("tree-bot-spacer")).Height(botH).Shrink(0).FillWidth()
				}
			}
		})
	})
	if !dirDropHandled {
		if dropped, ok := ui.Drop[treeDragItem](treeScrollEl); ok {
			a.moveTreeItemToDir(dropped, "")
		}
	}

	// Pinned collapsible External Libraries section directly above Outline
	a.externalLibrariesTreeSection(c, p)

	// Collapsible Winc Outline section at bottom of Explorer Island
	a.outlineSectionView(c, p)
}

func (a *App) inlineTreeInputRow(c *ui.Context, p theme.Palette, depth int) {
	indent := float32(8 + depth*14)
	placeholder := "输入新文件名 (Enter 确认, Esc 取消)"
	ic := theme.IconFile
	if a.treeEditMode == "new_folder" {
		placeholder = "输入新目录名 (Enter 确认, Esc 取消)"
		ic = theme.IconFolder
	} else if a.treeEditMode == "rename" {
		placeholder = "输入新名称..."
	}

	if c.Shortcut(0, ui.KeyEscape) {
		a.treeEditMode = ""
		a.treeEditErr = ""
		return
	}
	if c.Shortcut(0, ui.KeyEnter) {
		a.commitTreeEdit()
		return
	}

	var submitted bool
	ui.Column(c.Key("tree-inline-edit")).Padding(2, 6, 2, indent).Gap(2).Children(func() {
		borderCol := p.Accent
		if a.treeEditErr != "" {
			borderCol = p.Error
		}
		ui.Row(c).Height(25).Padding(0, 6).Gap(6).AlignItems(ui.Center).
			Radius(theme.RadiusRow).Background(p.Hover).BorderWidth(1).BorderColor(borderCol).Children(func() {
			theme.DrawIcon(c, ic, 12.5, p.Accent)
			inp := ui.TextInputBase(c, &a.treeEditValue).Grow(1).AutoFocus().Placeholder(placeholder)
			if inp.Submitted() {
				submitted = true
			}
		})
		if a.treeEditErr != "" {
			ui.Text(c, a.treeEditErr).FontSize(10).TextColor(p.Error).Padding(0, 4)
		}
	})
	if submitted {
		a.commitTreeEdit()
	}
}

func (a *App) renderTreeIndentGuides(c *ui.Context, p theme.Palette, depth int) {
	if depth <= 0 {
		return
	}
	guideCol := p.Border.Alpha(0.75)
	if p.Dark {
		guideCol = p.Border.Alpha(0.9)
	}
	for lvl := 0; lvl < depth; lvl++ {
		x := float32(12 + lvl*16)
		ui.Box(c).Absolute().Left(x).Top(0).Bottom(0).Width(1).Background(guideCol)
	}
}

func (a *App) treeGitColor(p theme.Palette, code string, ignored bool) ui.Color {
	if ignored {
		return p.TextDim
	}
	switch code {
	case "C":
		return p.Error
	case "M":
		return p.GitMod
	case "A":
		return p.GitAdd
	default:
		return p.Text
	}
}

func (a *App) renderMultiSelectContextMenu(c *ui.Context, m *ui.Menu, targets []string, flat []flatTreeRow) {
	deduped := dedupeNestedRelPaths(targets)
	var fileAbs []string
	for _, rel := range targets {
		if idx := findFlatTreeRow(flat, rel); idx >= 0 && !flat[idx].node.isDir && flat[idx].node.entry != nil {
			fileAbs = append(fileAbs, flat[idx].node.entry.AbsPath)
		}
	}
	if len(fileAbs) > 0 {
		if m.Item(fmt.Sprintf(a.tr("打开选中的 %d 个文件", "Open %d Selected Files"), len(fileAbs))).Chosen() {
			for _, abs := range fileAbs {
				a.openFileTab(abs)
			}
		}
		m.Separator()
	}
	if m.Item(fmt.Sprintf(a.tr("剪切选中的 %d 项", "Cut %d Selected Items"), len(deduped))).Trailing(keymap.DisplayStroke("⌘X")).Chosen() {
		a.cutTreeSelection(deduped)
	}
	if m.Item(fmt.Sprintf(a.tr("复制选中的 %d 项", "Copy %d Selected Items"), len(deduped))).Trailing(keymap.DisplayStroke("⌘C")).Chosen() {
		a.copyTreeSelection(c, deduped)
	}
	m.Separator()
	if m.Item(fmt.Sprintf(a.tr("复制 %d 个相对路径", "Copy %d Relative Paths"), len(targets))).Chosen() {
		c.WriteClipboard(strings.Join(targets, "\n"))
		a.statusMsg = fmt.Sprintf(a.tr("已复制 %d 个相对路径", "Copied %d relative path(s)"), len(targets))
	}
	if m.Item(fmt.Sprintf(a.tr("复制 %d 个绝对路径", "Copy %d Absolute Paths"), len(targets))).Chosen() {
		absList := make([]string, 0, len(targets))
		for _, rel := range targets {
			absList = append(absList, a.resolveTreeAbsPath(rel))
		}
		c.WriteClipboard(strings.Join(absList, "\n"))
		a.statusMsg = fmt.Sprintf(a.tr("已复制 %d 个绝对路径", "Copied %d absolute path(s)"), len(targets))
	}
	m.Separator()
	if m.Item(fmt.Sprintf(a.tr("删除选中的 %d 项", "Delete %d Selected Items"), len(deduped))).Danger().Trailing(keymap.DisplayStroke("⌘⌫")).Chosen() {
		a.requestDeleteTreePaths(deduped)
	}
	m.Separator()
	if m.Item(a.tr("取消多选", "Clear Selection")).Chosen() {
		a.clearTreeSelection()
	}
}

func (a *App) renderTreeDirRow(c *ui.Context, p theme.Palette, n *treeNode, depth int, open bool, flat []flatTreeRow, treeScrollEl ui.Element, treeFocused bool, batch treeRenderBatch) bool {
	indent := float32(8 + depth*16)
	isMultiSel := a.treeSelected[n.relPath]
	isFocusedRow := treeFocused && a.treeFocusedRel == n.relPath
	isSelectedDir := !isMultiSel && len(a.treeSelected) == 0 && a.treeSelectedDir == n.relPath && a.activeRelPath() == ""

	row := ui.Row(c.Key("dir:"+n.relPath)).Height(treeRowHeight).Padding(0, 10, 0, indent).Gap(5).
		AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
	if !n.isWorkspaceRoot {
		row.Drag(batch.dragItemFor(n, a.treeSelected))
		if batch.isCut(n.relPath) {
			row.Opacity(0.5)
		}
	} else {
		row.Height(treeRootRowHeight)
	}

	dragOver := false
	if dragItem, over := ui.DragOver[treeDragItem](row); over && canDropTreeItem(dragItem, n.relPath) {
		dragOver = true
	}
	hovered := row.Hovered()
	if dragOver {
		row.Background(p.CurrentFile).BorderWidth(1).BorderColor(p.Accent)
	} else if isMultiSel {
		if p.Dark {
			row.Background(p.Accent.Alpha(0.24))
		} else {
			row.Background(p.Accent.Alpha(0.14))
		}
		if isFocusedRow && len(a.treeSelected) > 1 {
			row.BorderWidth(1).BorderColor(p.Accent.Alpha(0.55))
		}
	} else if isSelectedDir {
		row.Background(p.CurrentFile)
	} else if hovered {
		row.Background(p.Hover)
	}

	var actionClicked bool
	row.Children(func() {
		a.renderTreeIndentGuides(c, p, depth)
		chev := theme.IconChevR
		if open {
			chev = theme.IconChevD
		}
		theme.DrawIcon(c, chev, 12, p.TextMuted.Alpha(0.78))

		folderCol := p.TextMuted
		if n.ignored {
			folderCol = p.TextDim
		}
		if n.isWorkspaceRoot {
			ui.Row(c).Width(16).Height(16).Shrink(0).Center().Radius(4).Background(p.Accent.Alpha(0.16)).Children(func() {
				ui.Text(c, projectMonogram(n.name)).FontSize(8).Bold().TextColor(p.Accent).SingleLine()
			})
		} else {
			theme.DrawIcon(c, theme.IconFolder, 14, folderCol)
		}

		nameCol := a.treeGitColor(p, n.gitCode, n.ignored)
		if n.isWorkspaceRoot {
			ui.Text(c, n.name).FontSize(12.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			if a.sidebarWidth < 260 && n.isPrimaryRoot {
				ui.Text(c, a.tr("主目录", "Primary")).FontSize(10).TextColor(p.TextMuted).SingleLine()
			} else if st, ok := a.gitStatusByRoot[filepath.Clean(n.workspaceRootDir)]; a.sidebarWidth >= 260 && ok && st.IsRepo && st.Branch != "" {
				ui.Text(c, st.Branch).FontSize(10).TextColor(p.TextDim).MaxWidth(72).SingleLine().Ellipsis("…")
			}
		} else if len(n.segments) > 1 {
			// Compact middle folders: `.agents / skills` (muted `/`, Winc style!)
			ui.Row(c).Grow(1).MinWidth(0).Gap(3).AlignItems(ui.Center).Clip().Children(func() {
				for si, seg := range n.segments {
					if si > 0 {
						ui.Text(c, "/").FontSize(12).TextColor(p.TextDim)
					}
					ui.Text(c, seg).FontSize(12.5).TextColor(nameCol).SingleLine().Ellipsis("…")
				}
			})
		} else {
			ui.Text(c, n.name).FontSize(12.5).TextColor(nameCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		}

		if hovered {
			if a.renderTreeQuickAttachBtn(c, p, "dir-at:"+n.relPath, n.relPath) {
				actionClicked = true
				a.openAIWithPrompt("", []ai.ContextAttachment{{Kind: "root_scope", Label: n.relPath, Path: n.relPath}}, false)
			}
		}
		if n.errors > 0 {
			ui.Textf(c, "%d", n.errors).FontSize(10).Bold().TextColor(p.Error)
		} else if n.gitCode != "" && !n.ignored {
			// Crisp Winc 5px circular dot aligned on the right edge of changed folders
			ui.Box(c).Width(5).Height(5).Radius(2.5).Shrink(0).Background(a.treeGitColor(p, n.gitCode, false))
		}
	})

	row.ContextMenu(func(m *ui.Menu) {
		if len(a.treeSelected) > 1 && a.treeSelected[n.relPath] {
			a.renderMultiSelectContextMenu(c, m, a.selectedTreePaths(flat), flat)
			return
		}
		absDir := a.resolveTreeAbsPath(n.relPath)
		if m.Item("新建文件").Chosen() {
			a.beginTreeCreate("new_file", n.relPath)
		}
		if m.Item("新建子目录").Chosen() {
			a.beginTreeCreate("new_folder", n.relPath)
		}
		m.Separator()
		if m.Item("在此目录全局搜索").Chosen() {
			a.searchMask = n.relPath + "/*"
			a.openSearchDialog("")
		}
		if m.Item("在此目录打开新终端").Chosen() {
			a.showBottom = true
			a.bottomTab = bottomTerminal
			a.spawnTerminalSessionInDir("zsh · "+filepath.Base(absDir), absDir)
		}
		if !n.isWorkspaceRoot {
			if m.Item("运行此包 Go 测试").Chosen() {
				repoDir, localRel := a.gitRepoPathFor(absDir)
				pkg := "./..."
				if localRel != "" {
					pkg = "./" + localRel + "/..."
				}
				a.runTestsFilteredInRoot(repoDir, pkg, "")
			}
		} else {
			if st, ok := a.gitStatusByRoot[filepath.Clean(absDir)]; ok && st.IsRepo {
				if m.Item(a.tr("在 Git 面板查看此仓库", "Inspect Repo in Git Sidebar")).Chosen() {
					a.chooseGitRoot(absDir)
					a.focusSidebar(sidebarGit)
				}
			}
		}
		if a.gitStatus.IsRepo || n.isWorkspaceRoot {
			if m.Item(a.tr("查看目录提交历史", "View Folder History")).Chosen() {
				a.openFileHistory(filepath.ToSlash(n.relPath))
			}
		}
		m.Separator()
		if n.isWorkspaceRoot {
			rmLabel := a.tr("从工作区移除", "Remove Folder from Workspace")
			if n.isPrimaryRoot {
				rmLabel = a.tr("从工作区移除 (主项目)", "Remove Folder (Primary)")
			}
			if m.Item(rmLabel).Disabled(n.isPrimaryRoot).Chosen() {
				a.removeFolderFromWorkspace(absDir)
			}
		} else {
			if m.Item(a.tr("剪切", "Cut")).Trailing(keymap.DisplayStroke("⌘X")).Chosen() {
				a.cutTreeSelection([]string{n.relPath})
			}
			if m.Item(a.tr("复制", "Copy")).Trailing(keymap.DisplayStroke("⌘C")).Chosen() {
				a.copyTreeSelection(c, []string{n.relPath})
			}
			if len(a.treeClipPaths) > 0 {
				pasteLbl := a.tr("粘贴到此目录", "Paste Here")
				if a.treeClipCut {
					pasteLbl = a.tr("移动到此目录", "Move Here")
				}
				if m.Item(pasteLbl).Trailing(keymap.DisplayStroke("⌘V")).Chosen() {
					a.pasteTreeClipboard(n.relPath)
				}
			}
			if m.Item(a.tr("创建副本 (Duplicate)", "Duplicate")).Trailing(keymap.DisplayStroke("⌘D")).Chosen() {
				a.duplicateTreePath(n.relPath)
			}
			m.Separator()
			if m.Item("重命名").Trailing("F2").Chosen() {
				a.beginTreeRename(n.relPath)
			}
			if m.Item("删除目录").Danger().Trailing(keymap.DisplayStroke("⌘⌫")).Chosen() {
				a.requestDeleteTreePaths([]string{n.relPath})
			}
		}
		m.Separator()
		if m.Item("复制相对路径").Chosen() {
			c.WriteClipboard(n.relPath)
			a.statusMsg = "已复制 " + n.relPath
		}
		if m.Item("复制绝对路径").Chosen() {
			c.WriteClipboard(absDir)
			a.statusMsg = "已复制绝对路径"
		}
		if m.Item("在访达中显示").Chosen() {
			revealInOSFileManager(absDir)
		}
	})

	droppedHere := false
	if dropped, ok := ui.Drop[treeDragItem](row); ok {
		a.moveTreeItemToDir(dropped, n.relPath)
		droppedHere = true
	}

	if row.Clicked() && !actionClicked {
		mods := row.ClickModifiers()
		treeScrollEl.Focus(ui.FocusOptions{PreventScroll: true})
		switch {
		case mods&ui.Shift != 0:
			a.selectTreeRange(flat, n.relPath, mods&ui.Cmd != 0)
		case mods&ui.Cmd != 0:
			a.toggleTreeSelection(flat, n.relPath, true)
		default:
			a.expandedDirs[n.relPath] = !open
			a.setSingleTreeSelection(n.relPath, true)
		}
	}
	return droppedHere
}

func (a *App) renderTreeFileRow(c *ui.Context, p theme.Palette, n *treeNode, depth int, activeEditor bool, flat []flatTreeRow, treeScrollEl ui.Element, treeFocused bool, batch treeRenderBatch) {
	indent := float32(8 + depth*16 + 14)
	isMultiSel := a.treeSelected[n.relPath]
	isFocusedRow := treeFocused && a.treeFocusedRel == n.relPath
	highlightSelected := isMultiSel || (len(a.treeSelected) == 0 && activeEditor)

	row := ui.Row(c.Key("file:"+n.relPath)).Height(treeRowHeight).Padding(0, 10, 0, indent).Gap(6).
		AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
		Drag(batch.dragItemFor(n, a.treeSelected))
	if batch.isCut(n.relPath) {
		row.Opacity(0.5)
	}
	hovered := row.Hovered()
	if highlightSelected {
		if p.Dark {
			row.Background(p.Accent.Alpha(0.24))
		} else {
			row.Background(p.Accent.Alpha(0.14))
		}
		if isFocusedRow && len(a.treeSelected) > 1 {
			row.BorderWidth(1).BorderColor(p.Accent.Alpha(0.55))
		}
	} else if activeEditor {
		row.Background(p.CurrentFile)
	} else if hovered {
		row.Background(p.Hover)
	}

	var actionClicked bool
	row.Children(func() {
		a.renderTreeIndentGuides(c, p, depth)
		theme.DrawFileIcon(c, n.name, p)
		nameCol := a.treeGitColor(p, n.gitCode, n.ignored)
		if (highlightSelected || activeEditor) && n.gitCode == "" {
			nameCol = p.Text
		}
		ui.Text(c, n.name).FontSize(12.5).TextColor(nameCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if hovered {
			if a.renderTreeQuickAttachBtn(c, p, "file-at:"+n.relPath, n.relPath) {
				actionClicked = true
				a.openAIWithPrompt("", []ai.ContextAttachment{{Kind: "file", Label: n.relPath, Path: n.relPath}}, false)
			}
		}
		if n.entry != nil && batch.isAgentEdited(n.entry.AbsPath) {
			ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3).
				Background(p.AIViolet.Alpha(0.16)).BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.35)).Children(func() {
				ui.Text(c, "AI").FontSize(8.5).Bold().TextColor(p.AIViolet).SingleLine()
			})
		}
		if n.errors > 0 {
			ui.Textf(c, "%d", n.errors).FontSize(10).Bold().TextColor(p.Error)
		}
		if n.gitCode != "" && !n.ignored {
			letter := n.gitCode
			if letter == "A" {
				letter = "U"
			} else if letter == "C" {
				letter = "!"
			}
			ui.Text(c, letter).FontSize(10.5).TextColor(a.treeGitColor(p, n.gitCode, false))
		}
	})

	row.ContextMenu(func(m *ui.Menu) {
		if len(a.treeSelected) > 1 && a.treeSelected[n.relPath] {
			a.renderMultiSelectContextMenu(c, m, a.selectedTreePaths(flat), flat)
			return
		}
		parent := filepath.ToSlash(filepath.Dir(n.relPath))
		if parent == "." {
			parent = ""
		}
		if m.Item("打开文件").Chosen() {
			a.openFileTab(n.entry.AbsPath)
		}
		a.openWithMenu(m, n.entry.AbsPath)
		a.surfaceFileMenu(m, n.entry.AbsPath)
		if m.Item("在右侧分屏打开").Chosen() {
			a.openInSplit(n.entry.AbsPath)
		}
		if m.Item("✨ 添加到 AI 对话上下文 (@)").Chosen() {
			a.openAIWithPrompt("", []ai.ContextAttachment{{Kind: "file", Label: n.relPath, Path: n.relPath}}, false)
		}
		if m.Item("在所在目录新建文件").Chosen() {
			a.beginTreeCreate("new_file", parent)
		}
		if m.Item(a.tr("剪切", "Cut")).Trailing(keymap.DisplayStroke("⌘X")).Chosen() {
			a.cutTreeSelection([]string{n.relPath})
		}
		if m.Item(a.tr("复制", "Copy")).Trailing(keymap.DisplayStroke("⌘C")).Chosen() {
			a.copyTreeSelection(c, []string{n.relPath})
		}
		if len(a.treeClipPaths) > 0 {
			pasteLbl := a.tr("粘贴到所在目录", "Paste Here")
			if a.treeClipCut {
				pasteLbl = a.tr("移动到所在目录", "Move Here")
			}
			if m.Item(pasteLbl).Trailing(keymap.DisplayStroke("⌘V")).Chosen() {
				a.pasteTreeClipboard(parent)
			}
		}
		if m.Item("创建副本 (Duplicate)").Trailing(keymap.DisplayStroke("⌘D")).Chosen() {
			a.duplicateTreePath(n.relPath)
		}
		m.Separator()
		if m.Item("审阅文件 Diff").Chosen() {
			a.reviewWorkspaceFile(n.entry.AbsPath)
		}
		repoRoot, localRel := a.gitRepoPathFor(n.entry.AbsPath)
		fileHasGit := a.gitStatus.IsRepo
		if st, ok := a.gitStatusByRoot[filepath.Clean(repoRoot)]; ok && st.IsRepo {
			fileHasGit = true
		}
		if fileHasGit {
			if m.Item(a.tr("查看提交历史", "View File History")).Chosen() {
				a.openFileHistory(n.entry.AbsPath)
			}
		}
		if filepath.Ext(n.name) == ".go" {
			localParent := filepath.ToSlash(filepath.Dir(localRel))
			pkg := "."
			if localParent != "" && localParent != "." {
				pkg = "./" + localParent
			}
			if m.Item("运行所在包 Go 测试").Chosen() {
				a.runTestsFilteredInRoot(repoRoot, pkg, "")
			}
		}
		m.Separator()
		if m.Item("重命名").Chosen() {
			a.beginTreeRename(n.relPath)
		}
		if m.Item("删除文件").Danger().Trailing(keymap.DisplayStroke("⌘⌫")).Chosen() {
			a.requestDeleteTreePaths([]string{n.relPath})
		}
		m.Separator()
		if m.Item("复制相对路径").Chosen() {
			c.WriteClipboard(n.relPath)
			a.statusMsg = "已复制 " + n.relPath
		}
		if m.Item("复制绝对路径").Chosen() {
			c.WriteClipboard(n.entry.AbsPath)
			a.statusMsg = "已复制绝对路径"
		}
		if m.Item("复制文件名").Chosen() {
			c.WriteClipboard(n.name)
			a.statusMsg = "已复制 " + n.name
		}
		if m.Item("在访达中显示").Chosen() {
			revealInOSFileManager(n.entry.AbsPath)
		}
	})

	mods := row.ClickModifiers()
	if !actionClicked {
		if row.DoubleClicked() && mods&(ui.Cmd|ui.Shift) == 0 {
			a.setSingleTreeSelection(n.relPath, false)
			a.openFileTab(n.entry.AbsPath)
			a.pendingFocusEditorAbs = filepath.Clean(n.entry.AbsPath)
		} else if row.Clicked() {
			treeScrollEl.Focus(ui.FocusOptions{PreventScroll: true})
			switch {
			case mods&ui.Shift != 0:
				a.selectTreeRange(flat, n.relPath, mods&ui.Cmd != 0)
			case mods&ui.Cmd != 0:
				a.toggleTreeSelection(flat, n.relPath, false)
			default:
				a.setSingleTreeSelection(n.relPath, false)
				a.openFilePreview(n.entry.AbsPath)
				a.suppressAutoFocusAbs = filepath.Clean(n.entry.AbsPath)
			}
		}
	}
}

func (a *App) renderTreeQuickAttachBtn(c *ui.Context, p theme.Palette, key, relPath string) bool {
	btn := ui.Row(c.Key(key)).Width(18).Height(18).Shrink(0).Center().Radius(4).
		Cursor(ui.CursorPointer).Role(ui.RoleButton).
		Label("@ " + relPath).
		Tooltip(a.tr("附加到右侧 AI 对话上下文 (@)", "Attach to Right AI context (@)")).
		Transition(theme.HoverTransition())
	fg := p.TextMuted
	if btn.Hovered() {
		btn.Background(p.AIViolet.Alpha(0.16))
		fg = p.AIViolet
	}
	btn.Children(func() {
		ui.Text(c, "@").FontSize(10.5).Bold().TextColor(fg).SingleLine()
	})
	return btn.Clicked()
}

const (
	extLibsMaxDepth    = 16
	extLibsMaxChildren = 400
)

// refreshExternalLibrariesAsync resolves external SDK and library roots off the UI thread
// and commits results + clears the lazy directory cache via a.postUI.
func (a *App) refreshExternalLibrariesAsync() {
	if a.eng == nil {
		a.extLibsSeq++
		a.extLibsLoading = false
		a.extLibsLoaded = true
		return
	}
	if a.extLibsLoading {
		return
	}
	a.extLibsSeq++
	seq := a.extLibsSeq
	a.extLibsLoading = true
	eng := a.eng
	rootDir := eng.RootDir()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		roots, _ := eng.DepsExternalLibraries(ctx)
		a.postUI(func() {
			if seq != a.extLibsSeq {
				return
			}
			a.extLibsLoading = false
			if a.eng != eng || eng.RootDir() != rootDir {
				return
			}
			a.extLibsRoots = roots
			a.extLibsLoaded = true
			a.extLibsDirCache = make(map[string][]engine.ExternalDirEntry)
		})
	}()
}

// invalidateExternalLibraries invalidates cached external libraries + lazy directory
// listings, bumps extLibsSeq so stale in-flight refreshes cannot overwrite or wedge
// extLibsLoading, and optionally kicks off a fresh async load if currently expanded.
func (a *App) invalidateExternalLibraries(refreshIfExpanded bool) {
	a.extLibsSeq++
	a.extLibsLoaded = false
	a.extLibsLoading = false
	a.extLibsDirCache = make(map[string][]engine.ExternalDirEntry)
	if refreshIfExpanded && a.extLibsExpanded {
		a.refreshExternalLibrariesAsync()
	}
}

func (a *App) toggleExtLibNode(nodeKey string) {
	if a.extLibsNodeOpen == nil {
		a.extLibsNodeOpen = make(map[string]bool)
	}
	a.extLibsNodeOpen[nodeKey] = !a.extLibsNodeOpen[nodeKey]
}

func effectiveExtLibKind(lib deps.ExternalLibRoot) string {
	if k := strings.ToLower(strings.TrimSpace(lib.Kind)); k != "" {
		return k
	}
	lower := strings.ToLower(strings.TrimSpace(lib.Path))
	if strings.HasSuffix(lower, ".jar") || strings.HasSuffix(lower, ".zip") {
		return "zip"
	}
	return "dir"
}

func extLibDirCacheKey(kind, rootPath, subPath string) string {
	return strings.ToLower(strings.TrimSpace(kind)) + "\x00" + filepath.Clean(strings.TrimSpace(rootPath)) + "\x00" + subPath
}

func (a *App) listExternalDirCached(kind, rootPath, subPath string) []engine.ExternalDirEntry {
	if a.eng == nil || strings.TrimSpace(rootPath) == "" {
		return nil
	}
	cacheKey := extLibDirCacheKey(kind, rootPath, subPath)
	if a.extLibsDirCache != nil {
		if entries, ok := a.extLibsDirCache[cacheKey]; ok {
			return entries
		}
	}
	entries, err := a.eng.ListExternalDir(kind, rootPath, subPath)
	if a.extLibsDirCache == nil {
		a.extLibsDirCache = make(map[string][]engine.ExternalDirEntry)
	}
	if err != nil || entries == nil {
		entries = []engine.ExternalDirEntry{}
	}
	a.extLibsDirCache[cacheKey] = entries
	return entries
}

func countExternalLibEntries(roots []deps.ExternalLibRoot) int {
	total := 0
	for _, r := range roots {
		if len(r.SubItems) > 0 {
			total += countExternalLibEntries(r.SubItems)
		} else {
			total++
		}
	}
	return total
}

func (a *App) externalLibrariesTreeSection(c *ui.Context, p theme.Palette) {
	ui.Column(c.Key("extlibs-section")).FillWidth().Shrink(0).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Gap(0).Children(func() {
		rootRow := ui.Row(c.Key("extlibs-root")).Height(28).Shrink(0).Padding(0, 10).Gap(5).
			AlignItems(ui.Center).Cursor(ui.CursorPointer).
			Tooltip("外部依赖库（只读）").Transition(theme.HoverTransition())
		if rootRow.Hovered() {
			rootRow.Background(p.Hover)
		}
		rootRow.Children(func() {
			chev := theme.IconChevR
			if a.extLibsExpanded {
				chev = theme.IconChevD
			}
			theme.DrawIcon(c, chev, 9, p.TextDim)
			theme.DrawIcon(c, theme.IconCube, 13, p.TextMuted)
			ui.Text(c, "External Libraries").FontSize(11.5).TextColor(p.TextMuted).
				Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			if a.extLibsLoading {
				wincSpinner(c, 10, p.TextDim)
			} else if a.extLibsLoaded || len(a.extLibsRoots) > 0 {
				if count := countExternalLibEntries(a.extLibsRoots); count > 0 {
					ui.Row(c).Height(15).Padding(0, 5).Shrink(0).Center().Radius(7.5).
						Background(p.Hover).Children(func() {
						ui.Textf(c, "%d", count).FontSize(9.5).TextColor(p.TextDim).SingleLine()
					})
				}
			}
			theme.DrawIcon(c, iconExtLibLock, 10, p.TextDim)
		})
		rootRow.ContextMenu(func(m *ui.Menu) {
			if m.Item("刷新外部库").Chosen() {
				a.invalidateExternalLibraries(false)
				a.refreshExternalLibrariesAsync()
			}
			if m.Item("折叠全部外部库").Chosen() {
				a.extLibsNodeOpen = make(map[string]bool)
			}
		})
		if rootRow.Clicked() {
			a.extLibsExpanded = !a.extLibsExpanded
			if a.extLibsExpanded && !a.extLibsLoaded && !a.extLibsLoading {
				a.refreshExternalLibrariesAsync()
			}
		}

		if !a.extLibsExpanded {
			return
		}

		ui.Scroll(c.Key("extlibs-body")).MaxHeight(260).FillWidth().Shrink(0).
			TrackScroll(&a.extLibsScroll).Children(func() {
			ui.Column(c.Key("extlibs-body-inner")).FillWidth().Padding(2, 6, 8, 6).Gap(0).Children(func() {
				if a.extLibsLoading && len(a.extLibsRoots) == 0 {
					ui.Row(c.Key("extlibs-loading")).Height(24).Padding(0, 10, 0, float32(8+16)).Gap(6).
						AlignItems(ui.Center).Children(func() {
						a.renderTreeIndentGuides(c, p, 1)
						wincSpinner(c, 10, p.TextDim)
						ui.Text(c, "正在加载外部依赖库...").FontSize(11.5).TextColor(p.TextDim).SingleLine()
					})
					return
				}

				if len(a.extLibsRoots) == 0 {
					ui.Row(c.Key("extlibs-empty")).Height(24).Padding(0, 10, 0, float32(8+16)).Gap(6).
						AlignItems(ui.Center).Children(func() {
						a.renderTreeIndentGuides(c, p, 1)
						ui.Text(c, "未检测到外部依赖库").FontSize(11.5).TextColor(p.TextDim).SingleLine()
					})
					return
				}

				for i, lib := range a.extLibsRoots {
					a.renderExternalLibRoot(c, p, lib, 1, "extlib", i)
				}
			})
		})
	})
}

func (a *App) renderExternalLibRoot(c *ui.Context, p theme.Palette, lib deps.ExternalLibRoot, depth int, keyPrefix string, idx int) {
	if depth > extLibsMaxDepth {
		return
	}
	kind := effectiveExtLibKind(lib)
	label := strings.TrimSpace(lib.Label)
	if label == "" && lib.Path != "" {
		label = filepath.Base(lib.Path)
	}
	if label == "" {
		label = "Library"
	}
	nodeKey := fmt.Sprintf("%s/%d|%s|%s|%s", keyPrefix, idx, kind, label, lib.Path)
	hasSubItems := len(lib.SubItems) > 0
	expandable := hasSubItems || strings.TrimSpace(lib.Path) != ""
	open := expandable && a.extLibsNodeOpen[nodeKey]

	indent := float32(8 + depth*16)
	tip := label + "（只读）"
	if lib.Path != "" {
		tip = lib.Path + "（只读）"
	}

	row := ui.Row(c.Key("extroot:"+nodeKey)).Height(24).Padding(0, 10, 0, indent).Gap(5).
		AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
		Tooltip(tip).Transition(theme.HoverTransition())
	if row.Hovered() {
		row.Background(p.Hover)
	}
	row.Children(func() {
		a.renderTreeIndentGuides(c, p, depth)
		if expandable {
			chev := theme.IconChevR
			if open {
				chev = theme.IconChevD
			}
			theme.DrawIcon(c, chev, 12, p.TextMuted.Alpha(0.78))
		}
		switch {
		case hasSubItems:
			theme.DrawIcon(c, theme.IconCube, 13.5, p.TextMuted)
		case kind == "zip":
			theme.DrawIcon(c, theme.IconStash, 13.5, p.TextMuted)
		default:
			theme.DrawIcon(c, theme.IconFolder, 13.5, p.TextMuted)
		}
		ui.Text(c, label).FontSize(12).TextColor(p.TextMuted).
			Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
	})
	if lib.Path != "" {
		row.ContextMenu(func(m *ui.Menu) {
			if kind == "dir" {
				if m.Item("在访达中显示").Chosen() {
					revealInOSFileManager(lib.Path)
				}
			}
			if m.Item("复制路径").Chosen() {
				c.WriteClipboard(lib.Path)
				a.statusMsg = "已复制路径"
			}
		})
	}
	if row.Clicked() && expandable {
		a.toggleExtLibNode(nodeKey)
	}

	if !open || depth >= extLibsMaxDepth {
		return
	}

	if hasSubItems {
		shown := lib.SubItems
		overflow := 0
		if len(shown) > extLibsMaxChildren {
			overflow = len(shown) - extLibsMaxChildren
			shown = shown[:extLibsMaxChildren]
		}
		for i, sub := range shown {
			a.renderExternalLibRoot(c, p, sub, depth+1, nodeKey, i)
		}
		if overflow > 0 {
			a.renderExternalOverflowRow(c, p, nodeKey, depth+1, overflow)
		}
		return
	}

	if strings.TrimSpace(lib.Path) != "" {
		a.renderExternalDirChildren(c, p, kind, lib.Path, "", depth+1, nodeKey)
	}
}

func (a *App) renderExternalOverflowRow(c *ui.Context, p theme.Palette, parentKey string, depth, overflow int) {
	indent := float32(8 + depth*16 + 14)
	ui.Row(c.Key("extmore:"+parentKey)).Height(22).Padding(0, 10, 0, indent).
		AlignItems(ui.Center).Children(func() {
		a.renderTreeIndentGuides(c, p, depth)
		ui.Textf(c, "... 还有 %d 项", overflow).FontSize(11).TextColor(p.TextDim).SingleLine()
	})
}

func (a *App) renderExternalDirChildren(c *ui.Context, p theme.Palette, kind, rootPath, subPath string, depth int, parentKey string) {
	if depth > extLibsMaxDepth {
		return
	}
	entries := a.listExternalDirCached(kind, rootPath, subPath)
	if len(entries) == 0 {
		indent := float32(8 + depth*16 + 14)
		ui.Row(c.Key("extempty:"+parentKey)).Height(22).Padding(0, 10, 0, indent).
			AlignItems(ui.Center).Children(func() {
			a.renderTreeIndentGuides(c, p, depth)
			ui.Text(c, "空目录").FontSize(11).TextColor(p.TextDim).SingleLine()
		})
		return
	}

	shown := entries
	overflow := 0
	if len(shown) > extLibsMaxChildren {
		overflow = len(shown) - extLibsMaxChildren
		shown = shown[:extLibsMaxChildren]
	}

	isDisk := strings.EqualFold(kind, "dir")
	for _, ent := range shown {
		entry := ent
		if entry.IsDir {
			dirKey := parentKey + "/d:" + entry.SubPath
			open := a.extLibsNodeOpen[dirKey]
			indent := float32(8 + depth*16)
			row := ui.Row(c.Key("extdir:"+dirKey)).Height(24).Padding(0, 10, 0, indent).Gap(5).
				AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
				Tooltip(entry.Path).Transition(theme.HoverTransition())
			if row.Hovered() {
				row.Background(p.Hover)
			}
			row.Children(func() {
				a.renderTreeIndentGuides(c, p, depth)
				chev := theme.IconChevR
				if open {
					chev = theme.IconChevD
				}
				theme.DrawIcon(c, chev, 12, p.TextMuted.Alpha(0.78))
				theme.DrawIcon(c, theme.IconFolder, 13.5, p.TextMuted)
				ui.Text(c, entry.Name).FontSize(12).TextColor(p.TextMuted).
					Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			})
			if isDisk {
				row.ContextMenu(func(m *ui.Menu) {
					if m.Item("在访达中显示").Chosen() {
						revealInOSFileManager(entry.Path)
					}
					if m.Item("复制路径").Chosen() {
						c.WriteClipboard(entry.Path)
						a.statusMsg = "已复制路径"
					}
				})
			} else {
				row.ContextMenu(func(m *ui.Menu) {
					if m.Item("复制路径").Chosen() {
						c.WriteClipboard(entry.Path)
						a.statusMsg = "已复制路径"
					}
				})
			}
			if row.Clicked() {
				a.toggleExtLibNode(dirKey)
			}
			if open && depth < extLibsMaxDepth {
				a.renderExternalDirChildren(c, p, kind, rootPath, entry.SubPath, depth+1, dirKey)
			}
			continue
		}

		active := a.activeAbs != "" && a.activeAbs == entry.Path
		indent := float32(8 + depth*16 + 14)
		row := ui.Row(c.Key("extfile:"+parentKey+"/f:"+entry.SubPath)).Height(24).Padding(0, 10, 0, indent).Gap(6).
			AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
			Tooltip(entry.Path).Transition(theme.HoverTransition())
		if active {
			if p.Dark {
				row.Background(p.Accent.Alpha(0.24))
			} else {
				row.Background(p.Accent.Alpha(0.14))
			}
		} else if row.Hovered() {
			row.Background(p.Hover)
		}
		row.Children(func() {
			a.renderTreeIndentGuides(c, p, depth)
			theme.DrawFileIcon(c, entry.Name, p)
			nameCol := p.TextMuted
			if active {
				nameCol = p.Text
			}
			ui.Text(c, entry.Name).FontSize(12).TextColor(nameCol).
				Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		})
		if isDisk {
			row.ContextMenu(func(m *ui.Menu) {
				if m.Item("在访达中显示").Chosen() {
					revealInOSFileManager(entry.Path)
				}
				if m.Item("复制路径").Chosen() {
					c.WriteClipboard(entry.Path)
					a.statusMsg = "已复制路径"
				}
			})
		} else {
			row.ContextMenu(func(m *ui.Menu) {
				if m.Item("复制路径").Chosen() {
					c.WriteClipboard(entry.Path)
					a.statusMsg = "已复制路径"
				}
			})
		}
		if row.Clicked() {
			a.openFileTab(entry.Path)
		}
	}

	if overflow > 0 {
		a.renderExternalOverflowRow(c, p, parentKey, depth, overflow)
	}
}

func (a *App) outlineSectionView(c *ui.Context, p theme.Palette) {
	tab := a.currentTab()
	var syms []engine.SymbolEntry
	curLine := 0
	if a.outlineOpen && tab != nil {
		syms = a.ensureTabOutline(tab)
		curLine = tab.editor.CursorPos().Line + 1
	}

	const (
		outlineViewH     float32 = 168
		outlinePadTop    float32 = 2
		outlineRowH      float32 = 23
		outlineRowGap    float32 = 1
		outlineRowStride float32 = outlineRowH + outlineRowGap
	)

	ui.Column(c).FillWidth().BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		head := ui.Row(c.Key("outline-head")).Height(28).Padding(0, 10).Gap(5).AlignItems(ui.Center).
			Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
		if head.Hovered() {
			head.Background(p.Hover)
		}
		head.Children(func() {
			chev := theme.IconChevR
			if a.outlineOpen {
				chev = theme.IconChevD
			}
			theme.DrawIcon(c, chev, 9, p.TextDim)
			ui.Text(c, a.tr("大纲", "Outline")).FontSize(11.5).TextColor(p.TextMuted).Grow(1)
			if a.outlineOpen && len(syms) > 0 {
				ui.Textf(c, "%d", len(syms)).FontSize(10.5).TextColor(p.TextDim)
			}
		})
		if head.Clicked() {
			a.outlineOpen = !a.outlineOpen
		}

		if a.outlineOpen {
			scrollEl := ui.Scroll(c.Key("outline-body")).Height(outlineViewH).FillWidth().
				TrackScroll(&a.outlineScroll).Transition(theme.TreeRevealTransition())
			viewH := scrollEl.Bounds().H
			if viewH <= 0 {
				viewH = outlineViewH
			}
			scrollY := a.outlineScroll.Y
			scrollEl.Children(func() {
				ui.Column(c).Padding(outlinePadTop, 6, 8, 6).Gap(outlineRowGap).FillWidth().Children(func() {
					if len(syms) == 0 {
						msg := "当前文件无可解析符号"
						if tab != nil && tab.outlineLoading {
							msg = "正在解析文件符号..."
						}
						ui.Text(c, msg).FontSize(11).TextColor(p.TextDim).Padding(6, 8)
						return
					}
					first, last := windowedRowRange(scrollY, viewH, outlinePadTop, outlineRowStride, len(syms), 4)
					if first > 0 {
						ui.Box(c.Key("out-top-spacer")).Height(float32(first)*outlineRowStride - outlineRowGap).Shrink(0).FillWidth()
					}
					for i := first; i < last; i++ {
						s := syms[i]
						active := curLine >= s.StartLine && curLine <= s.EndLine
						row := ui.Row(c.Key(fmt.Sprintf("out:%s:%d:%d", s.Name, s.StartLine, i))).
							Height(outlineRowH).Padding(0, 8).Gap(6).AlignItems(ui.Center).Radius(theme.RadiusRow).
							Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
						if active {
							row.Background(p.CurrentFile)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							tc := symbolTagColor(s.Kind, p)
							ui.Row(c).Width(15).Height(15).Center().Radius(3).Background(tc.Alpha(0.16)).Children(func() {
								ui.Text(c, s.Tag).FontSize(9.5).Bold().TextColor(tc)
							})
							lbl := ui.Text(c, s.Name).FontSize(11.5).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
							if active {
								lbl.Bold().TextColor(p.Text)
							} else {
								lbl.TextColor(p.TextMuted)
							}
							ui.Textf(c, ":%d", s.StartLine).FontSize(10).TextColor(p.TextDim)
						})
						row.ContextMenu(func(m *ui.Menu) {
							if m.Item("跳转到声明").Chosen() && tab != nil {
								a.pushHistory()
								a.navigateTo(tab.doc.AbsPath, s.StartLine, 1)
							}
							if m.Item("查找所有用法").Trailing(a.shortcutHint(keymap.ActionFindUsages)).Chosen() && tab != nil {
								off := tab.doc.Buffer.Offset(editor.Pos{Line: s.StartLine - 1, Col: 0})
								if idx := strings.Index(tab.doc.Buffer.Line(s.StartLine-1), s.Name); idx >= 0 {
									off += idx
								}
								a.findUsages(tab.doc, off)
							}
							if m.Item("跨文件重命名").Trailing(a.shortcutHint(keymap.ActionRenameElement)).Chosen() && tab != nil {
								off := tab.doc.Buffer.Offset(editor.Pos{Line: s.StartLine - 1, Col: 0})
								if idx := strings.Index(tab.doc.Buffer.Line(s.StartLine-1), s.Name); idx >= 0 {
									off += idx
								}
								a.openRenameSymbol(tab.doc, off)
							}
							m.Separator()
							if m.Item("复制符号名称").Chosen() {
								c.WriteClipboard(s.Name)
								a.statusMsg = "已复制 " + s.Name
							}
						})
						if row.Clicked() && tab != nil {
							a.pushHistory()
							a.navigateTo(tab.doc.AbsPath, s.StartLine, 1)
						}
					}
					if last < len(syms) {
						ui.Box(c.Key("out-bot-spacer")).Height(float32(len(syms)-last)*outlineRowStride - outlineRowGap).Shrink(0).FillWidth()
					}
				})
			})
		}
	})
}

func (a *App) searchSidebarBody(c *ui.Context, p theme.Palette) {
	prevQ, prevMask := a.searchQuery, a.searchMask
	ui.Column(c).Padding(8).Gap(6).Fill().Children(func() {
		ui.Row(c).Gap(4).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.SearchField(c, &a.searchQuery).Grow(1).Placeholder("全局全文搜索...")
			if searchOptChip(c, p, "sb-scase", "Aa", a.searchCase, a.tr("区分大小写", "Match Case")) {
				a.searchCase = !a.searchCase
				a.triggerWorkspaceSearch()
			}
			if searchOptChip(c, p, "sb-sword", "W", a.searchWholeWord, a.tr("全字匹配", "Match Whole Word")) {
				a.searchWholeWord = !a.searchWholeWord
				a.triggerWorkspaceSearch()
			}
			if searchOptChip(c, p, "sb-sregex", ".*", a.searchRegex, a.tr("正则", "Regex")) {
				a.searchRegex = !a.searchRegex
				a.triggerWorkspaceSearch()
			}
		})
		ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.TextInput(c, &a.searchMask).Grow(1).Placeholder(a.tr("文件过滤 如 *.go", "Glob e.g. *.go"))
			if searchOptChip(c, p, "sb-stree", a.tr("树形", "Tree"), a.searchTreeMode, a.tr("切换列表 / 树形分组视图", "Toggle List / Tree view")) {
				a.searchTreeMode = !a.searchTreeMode
			}
			if wincPillBtn(c, p, "sb-pop-search", a.tr("悬浮预览", "Popup"), false) {
				a.openSearchDialog("")
			}
		})
		if a.searchQuery != prevQ || a.searchMask != prevMask {
			a.triggerWorkspaceSearch()
		}

		status := a.tr("输入关键词搜索整个工作区", "Type keywords to search workspace")
		if a.searchErr != "" {
			status = "⚠ " + a.searchErr
		} else if a.searchRunning {
			status = a.tr("正在搜索...", "Searching...")
		} else if strings.TrimSpace(a.searchQuery) != "" {
			status = fmt.Sprintf(a.tr("找到 %d 处匹配", "%d matches"), len(a.searchResults))
		}
		ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
			if a.searchRunning {
				wincSpinner(c, 10, p.Accent)
			}
			ui.Text(c, status).FontSize(10.5).TextColor(p.TextDim)
		})

		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).Gap(3).Children(func() {
				if a.searchTreeMode {
					for _, dg := range groupSearchMatches(a.searchResults) {
						for _, fg := range dg.files {
							fkey := "sbf:" + fg.relPath
							collapsed := isSearchNodeCollapsed(a, fkey)
							fRow := ui.Row(c.Key(fkey)).Height(24).Padding(0, 6).Gap(5).AlignItems(ui.Center).
								Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
							if fRow.Hovered() {
								fRow.Background(p.Hover)
							}
							fRow.Children(func() {
								chev := theme.IconChevD
								if collapsed {
									chev = theme.IconChevR
								}
								theme.DrawIcon(c, chev, 8.5, p.TextDim)
								theme.DrawFileIcon(c, fg.base, p)
								ui.Text(c, fg.base).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								ui.Row(c).Height(15).Padding(0, 5).Center().Radius(7.5).Background(p.Accent.Alpha(0.16)).Children(func() {
									ui.Textf(c, "%d", len(fg.indices)).FontSize(9.5).Bold().TextColor(p.Accent)
								})
							})
							if fRow.Clicked() {
								toggleSearchNodeCollapsed(a, fkey)
							}
							if collapsed {
								continue
							}
							for _, idx := range fg.indices {
								hit := a.searchResults[idx]
								row := ui.Row(c.Key(fmt.Sprintf("sbst:%s:%d:%d", hit.RelPath, hit.Line, idx))).
									Height(22).Padding(0, 6, 0, 22).Gap(5).AlignItems(ui.Center).
									Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
								if row.Hovered() {
									row.Background(p.Hover)
								}
								row.Children(func() {
									ui.Textf(c, ":%d", hit.Line).FontSize(10).TextColor(p.TextDim)
									ui.Text(c, strings.TrimSpace(hit.Text)).FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								})
								if row.Clicked() {
									a.pushHistory()
									a.navigateTo(hit.AbsPath, hit.Line, hit.Col)
								}
							}
						}
					}
					return
				}

				for i, h := range a.searchResults {
					hit := h
					row := ui.Column(c.Key(fmt.Sprintf("sbs:%s:%d:%d", hit.RelPath, hit.Line, i))).
						Padding(5, 7).Gap(2).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
					if row.Hovered() {
						row.Background(p.Hover)
					}
					row.Children(func() {
						ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
							theme.DrawFileIcon(c, filepath.Base(hit.RelPath), p)
							ui.Text(c, filepath.Base(hit.RelPath)).FontSize(11.5).Bold().TextColor(p.Text).Grow(1)
							ui.Textf(c, ":%d", hit.Line).FontSize(10.5).TextColor(p.TextDim)
						})
						ui.Text(c, strings.TrimSpace(hit.Text)).FontSize(11).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
					})
					if row.Clicked() {
						a.pushHistory()
						a.navigateTo(hit.AbsPath, hit.Line, hit.Col)
					}
				}
			})
		})
	})
}
