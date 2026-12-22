package engine

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/lsp"
)

// WorkspaceChange summarizes disk-level workspace changes detected by the FS watcher.
type WorkspaceChange struct {
	TreeChanged   bool
	GitChanged    bool
	ReloadedFiles []string
}

type fileStamp struct {
	modNano int64
	size    int64
	isDir   bool
}

const (
	defaultWatchDebounce = 120 * time.Millisecond
	defaultWatchMaxDelay = 500 * time.Millisecond
	defaultPollInterval  = 1200 * time.Millisecond
)

// SetWorkspaceChangeHook registers a callback invoked whenever external disk changes
// (file create/modify/delete or git HEAD/index updates) are detected.
func (e *Engine) SetWorkspaceChangeHook(fn func(WorkspaceChange)) {
	e.listenersMu.Lock()
	e.onWorkspaceChange = fn
	e.listenersMu.Unlock()
}

func (e *Engine) notifyWorkspaceChange(ch WorkspaceChange) {
	e.listenersMu.RLock()
	fn := e.onWorkspaceChange
	e.listenersMu.RUnlock()
	if fn != nil {
		fn(ch)
	}
}

// StartWatcher launches a native OS background filesystem & Git watcher backed by
// mygo.WatchFiles (with automatic polling fallback if the native backend is
// unavailable or hits watch limits). It hot-reloads unmodified open buffers,
// notifies active LSP servers via workspace/didChangeWatchedFiles, and refreshes
// the GUI tree & Git status (including linked git worktrees).
func (e *Engine) StartWatcher(interval time.Duration) {
	e.servicesMu.Lock()
	defer e.servicesMu.Unlock()
	if e.shuttingDown {
		return
	}
	pollInterval := interval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	debounce := defaultWatchDebounce
	if interval > 0 && interval < debounce {
		debounce = interval
	}
	maxDelay := defaultWatchMaxDelay
	if maxDelay < debounce {
		maxDelay = debounce
	}

	e.watchMu.Lock()
	if e.watchStop != nil {
		e.watchMu.Unlock()
		return
	}
	stop := make(chan struct{})
	e.watchStop = stop
	e.watchInterval = interval
	e.watchMu.Unlock()

	go func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()

		if ok := e.runNativeWatcher(ctx, debounce, maxDelay); ok || ctx.Err() != nil {
			return
		}
		// Fallback to lightweight snapshot polling when native watching is
		// unsupported or exceeds OS watch limits.
		e.runPollingWatcher(ctx, pollInterval)
	}()
}

// StopWatcher stops the background filesystem watcher if running.
func (e *Engine) StopWatcher() {
	e.watchMu.Lock()
	stop := e.watchStop
	e.watchStop = nil
	e.watchMu.Unlock()
	if stop != nil {
		close(stop)
	}
}

func (e *Engine) restartWatcherIfRunning() {
	e.watchMu.Lock()
	running := e.watchStop != nil
	interval := e.watchInterval
	e.watchMu.Unlock()
	if !running {
		return
	}
	e.StopWatcher()
	e.StartWatcher(interval)
}

// runNativeWatcher runs mygo.WatchFiles on all attached workspace roots (plus any
// linked git worktree gitdir/commondir). Returns true if it exited cleanly due to
// ctx cancellation, or false if the caller should fall back to polling.
func (e *Engine) runNativeWatcher(ctx context.Context, debounce, maxDelay time.Duration) bool {
	roots := e.WorkspaceRoots()
	primaryDir := e.rootDir
	if len(roots) > 0 {
		primaryDir = roots[0].Dir
	}
	rootWatcher, err := mygo.WatchFiles(ctx, primaryDir, mygo.FileWatchOptions{
		Recursive: true,
		Debounce:  debounce,
		MaxDelay:  maxDelay,
		Ignore: func(relPath string, isDir bool) bool {
			return shouldIgnoreWatchedPath(primaryDir, relPath, isDir)
		},
	})
	if err != nil {
		return false
	}
	defer rootWatcher.Close()

	subCtx, subCancel := context.WithCancel(ctx)
	var subWG sync.WaitGroup
	defer func() {
		subCancel()
		subWG.Wait()
	}()

	attachGitWatchers := func(dir string) {
		if gitDir, commonDir, isLinked := resolveGitDirs(dir); isLinked && gitDir != "" {
			e.startLinkedGitWatcher(subCtx, &subWG, gitDir, debounce, maxDelay, isWatchedGitRelPath)
			if commonDir != "" && filepath.Clean(commonDir) != filepath.Clean(gitDir) {
				e.startLinkedGitWatcher(subCtx, &subWG, commonDir, debounce, maxDelay, isWatchedGitCommonRelPath)
			}
		}
	}
	attachGitWatchers(primaryDir)

	// Watch every attached secondary workspace root concurrently on subCtx.
	for _, r := range roots[1:] {
		extraDir := r.Dir
		attachGitWatchers(extraDir)
		w, wErr := mygo.WatchFiles(subCtx, extraDir, mygo.FileWatchOptions{
			Recursive: true,
			Debounce:  debounce,
			MaxDelay:  maxDelay,
			Ignore: func(relPath string, isDir bool) bool {
				return shouldIgnoreWatchedPath(extraDir, relPath, isDir)
			},
		})
		if wErr != nil {
			continue
		}
		subWG.Add(1)
		go func(dir string, watcher *mygo.FileWatcher) {
			defer subWG.Done()
			defer watcher.Close()
			for {
				batch, err := watcher.Next(subCtx)
				if err != nil {
					return
				}
				if len(batch) == 0 {
					continue
				}
				ch, lspEvents := e.processNativeFileEventsForRoot(dir, batch)
				if len(lspEvents) > 0 {
					for _, client := range e.allActiveLSPs() {
						_ = client.DidChangeWatchedFiles(lspEvents)
					}
				}
				if ch.TreeChanged || ch.GitChanged || len(ch.ReloadedFiles) > 0 {
					e.notifyWorkspaceChange(ch)
					e.notifyChange()
				}
			}
		}(extraDir, w)
	}

	for {
		batch, err := rootWatcher.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return true
			}
			return false
		}
		if len(batch) == 0 {
			continue
		}
		ch, lspEvents := e.processNativeFileEventsForRoot(primaryDir, batch)
		if len(lspEvents) > 0 {
			for _, client := range e.allActiveLSPs() {
				_ = client.DidChangeWatchedFiles(lspEvents)
			}
		}
		if ch.TreeChanged || ch.GitChanged || len(ch.ReloadedFiles) > 0 {
			e.notifyWorkspaceChange(ch)
			e.notifyChange()
		}
	}
}

func (e *Engine) startLinkedGitWatcher(
	ctx context.Context,
	wg *sync.WaitGroup,
	dir string,
	debounce, maxDelay time.Duration,
	allowFn func(relPath string, isDir bool) bool,
) {
	w, err := mygo.WatchFiles(ctx, dir, mygo.FileWatchOptions{
		Recursive: true,
		Debounce:  debounce,
		MaxDelay:  maxDelay,
		Ignore: func(relPath string, isDir bool) bool {
			return !allowFn(relPath, isDir)
		},
	})
	if err != nil {
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer w.Close()
		for {
			batch, err := w.Next(ctx)
			if err != nil {
				return
			}
			if len(batch) == 0 {
				continue
			}
			e.notifyWorkspaceChange(WorkspaceChange{GitChanged: true})
			e.notifyChange()
		}
	}()
}

func (e *Engine) processNativeFileEvents(batch []mygo.FileEvent) (WorkspaceChange, []lsp.FileEvent) {
	return e.processNativeFileEventsForRoot(e.rootDir, batch)
}

func (e *Engine) processNativeFileEventsForRoot(rootDir string, batch []mygo.FileEvent) (WorkspaceChange, []lsp.FileEvent) {
	var ch WorkspaceChange
	var events []lsp.FileEvent
	reloadedSeen := make(map[string]bool)
	var touched []string
	invalidateEditorCfg := false

	for _, ev := range batch {
		rel := strings.TrimPrefix(ev.Path, "./")
		if rel == "" || rel == "." {
			if ev.Op == mygo.FileHint {
				ch.TreeChanged = true
				ch.GitChanged = true
				invalidateEditorCfg = true
			}
			continue
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git/") {
			ch.GitChanged = true
			continue
		}

		abs := filepath.Clean(filepath.Join(rootDir, filepath.FromSlash(rel)))
		if strings.EqualFold(filepath.Base(abs), ".editorconfig") {
			invalidateEditorCfg = true
		}
		if !ev.IsDir {
			touched = append(touched, abs)
		}
		switch ev.Op {
		case mygo.FileCreate:
			ch.TreeChanged = true
			ch.GitChanged = true
			if !ev.IsDir {
				events = append(events, lsp.FileEvent{URI: lsp.PathToURI(abs), Type: lsp.FileCreated})
				if reloaded := e.hotReloadCleanBuffer(abs); reloaded != "" && !reloadedSeen[reloaded] {
					reloadedSeen[reloaded] = true
					ch.ReloadedFiles = append(ch.ReloadedFiles, reloaded)
				}
			}
		case mygo.FileWrite:
			ch.GitChanged = true
			if !ev.IsDir {
				events = append(events, lsp.FileEvent{URI: lsp.PathToURI(abs), Type: lsp.FileChanged})
				if reloaded := e.hotReloadCleanBuffer(abs); reloaded != "" && !reloadedSeen[reloaded] {
					reloadedSeen[reloaded] = true
					ch.ReloadedFiles = append(ch.ReloadedFiles, reloaded)
				}
			}
		case mygo.FileRemove:
			ch.TreeChanged = true
			ch.GitChanged = true
			if !ev.IsDir {
				events = append(events, lsp.FileEvent{URI: lsp.PathToURI(abs), Type: lsp.FileDeleted})
			}
		case mygo.FileRename:
			ch.TreeChanged = true
			ch.GitChanged = true
			if !ev.IsDir {
				if ev.OldPath != "" {
					oldAbs := filepath.Clean(filepath.Join(rootDir, filepath.FromSlash(ev.OldPath)))
					if strings.EqualFold(filepath.Base(oldAbs), ".editorconfig") {
						invalidateEditorCfg = true
					}
					touched = append(touched, oldAbs)
					events = append(events, lsp.FileEvent{URI: lsp.PathToURI(oldAbs), Type: lsp.FileDeleted})
				}
				events = append(events, lsp.FileEvent{URI: lsp.PathToURI(abs), Type: lsp.FileCreated})
				if reloaded := e.hotReloadCleanBuffer(abs); reloaded != "" && !reloadedSeen[reloaded] {
					reloadedSeen[reloaded] = true
					ch.ReloadedFiles = append(ch.ReloadedFiles, reloaded)
				}
			}
		case mygo.FileHint:
			ch.TreeChanged = true
			ch.GitChanged = true
			invalidateEditorCfg = true
		}
	}
	if invalidateEditorCfg {
		e.invalidateEditorConfigCache()
	}
	if len(touched) > 0 && e.ReconcileAgentEditsOnDisk(touched...) {
		ch.TreeChanged = true
	}
	return ch, events
}

func shouldIgnoreWatchedPath(rootDir, relPath string, isDir bool) bool {
	relPath = strings.TrimPrefix(relPath, "./")
	if relPath == "" || relPath == "." {
		return false
	}
	base := path.Base(relPath)
	if base == ".DS_Store" {
		return true
	}
	if relPath == ".git" {
		// Allow entering .git directory (or watching .git worktree pointer file);
		// heavy subdirectories like .git/objects are pruned below.
		return false
	}
	if strings.HasPrefix(relPath, ".git/") {
		sub := strings.TrimPrefix(relPath, ".git/")
		return !isWatchedGitRelPath(sub, isDir)
	}
	if isDir {
		if shouldSkipWorkspaceDir(rootDir, base) {
			return true
		}
		switch base {
		case "vendor", "dist", "build", "target":
			return true
		}
	}
	return false
}

func isWatchedGitRelPath(sub string, isDir bool) bool {
	sub = strings.TrimPrefix(sub, "/")
	if sub == "" || sub == "." {
		return true
	}
	if isDir {
		return sub == "refs" || strings.HasPrefix(sub, "refs/")
	}
	if strings.HasSuffix(sub, ".lock") {
		return false
	}
	if strings.HasPrefix(sub, "refs/") {
		return true
	}
	switch sub {
	case "HEAD", "index", "packed-refs",
		"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "FETCH_HEAD", "ORIG_HEAD":
		return true
	default:
		return false
	}
}

func isWatchedGitCommonRelPath(sub string, isDir bool) bool {
	sub = strings.TrimPrefix(sub, "/")
	if sub == "" || sub == "." {
		return true
	}
	if isDir {
		return sub == "refs" || strings.HasPrefix(sub, "refs/")
	}
	if strings.HasSuffix(sub, ".lock") {
		return false
	}
	return sub == "packed-refs" || strings.HasPrefix(sub, "refs/")
}

// resolveGitDirs inspects <rootDir>/.git. For a standard repo, gitDir and
// commonDir are both <rootDir>/.git with isLinked=false. For a linked worktree
// (where .git is a file containing `gitdir: <path>`), gitDir is the resolved
// worktree git directory, commonDir is the shared repo .git directory (when
// commondir is present), and isLinked=true.
func resolveGitDirs(rootDir string) (gitDir, commonDir string, isLinked bool) {
	dotGit := filepath.Join(rootDir, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return "", "", false
	}
	if info.IsDir() {
		return filepath.Clean(dotGit), filepath.Clean(dotGit), false
	}
	f, err := os.Open(dotGit)
	if err != nil {
		return "", "", false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", "", false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if len(line) >= 7 && strings.EqualFold(line[:7], "gitdir:") {
			target := strings.TrimSpace(line[7:])
			if target == "" {
				return "", "", false
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(rootDir, filepath.FromSlash(target))
			}
			target = filepath.Clean(target)
			if st, sErr := os.Stat(target); sErr != nil || !st.IsDir() {
				return "", "", false
			}
			common := target
			if cData, cErr := os.ReadFile(filepath.Join(target, "commondir")); cErr == nil {
				cRaw := strings.TrimSpace(string(cData))
				if cRaw != "" {
					if !filepath.IsAbs(cRaw) {
						cRaw = filepath.Join(target, filepath.FromSlash(cRaw))
					}
					cRaw = filepath.Clean(cRaw)
					if st, sErr := os.Stat(cRaw); sErr == nil && st.IsDir() {
						common = cRaw
					}
				}
			}
			return target, common, true
		}
	}
	return "", "", false
}

func (e *Engine) runPollingWatcher(ctx context.Context, interval time.Duration) {
	prevFiles, prevGit := e.scanWorkspaceSnapshot()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			curFiles, curGit := e.scanWorkspaceSnapshot()
			ch, events := e.diffWorkspaceSnapshots(prevFiles, curFiles, prevGit, curGit)
			prevFiles, prevGit = curFiles, curGit
			if len(events) > 0 {
				for _, client := range e.allActiveLSPs() {
					_ = client.DidChangeWatchedFiles(events)
				}
			}
			if ch.TreeChanged || ch.GitChanged || len(ch.ReloadedFiles) > 0 {
				e.notifyWorkspaceChange(ch)
				e.notifyChange()
			}
		}
	}
}

func (e *Engine) scanWorkspaceSnapshot() (map[string]fileStamp, [3]fileStamp) {
	snap := make(map[string]fileStamp, 256)
	var gitStamps [3]fileStamp
	for _, r := range e.WorkspaceRoots() {
		rootDir := r.Dir
		if len(snap) < maxWorkspaceWalkEntries {
			_ = filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if path == rootDir {
					return nil
				}
				if len(snap) >= maxWorkspaceWalkEntries {
					return filepath.SkipAll
				}
				name := d.Name()
				if d.IsDir() {
					if name == ".git" {
						return filepath.SkipDir
					}
					info, iErr := d.Info()
					if iErr == nil {
						snap[filepath.Clean(path)] = fileStamp{
							modNano: info.ModTime().UnixNano(),
							isDir:   true,
						}
					}
					if shouldSkipWorkspaceDir(rootDir, name) || name == "vendor" {
						return filepath.SkipDir
					}
					return nil
				}
				if name == ".DS_Store" {
					return nil
				}
				info, iErr := d.Info()
				if iErr != nil {
					return nil
				}
				snap[filepath.Clean(path)] = fileStamp{
					modNano: info.ModTime().UnixNano(),
					size:    info.Size(),
				}
				return nil
			})
		}

		// Fold HEAD, index, and packed-refs stamps across all attached roots.
		gitDir, commonDir, _ := resolveGitDirs(rootDir)
		if gitDir != "" {
			targets := [3]string{
				filepath.Join(gitDir, "HEAD"),
				filepath.Join(gitDir, "index"),
				filepath.Join(commonDir, "packed-refs"),
			}
			for idx, p := range targets {
				if info, err := os.Stat(p); err == nil {
					gitStamps[idx].modNano ^= info.ModTime().UnixNano()
					gitStamps[idx].size += info.Size()
				}
			}
		}
	}
	return snap, gitStamps
}

func (e *Engine) diffWorkspaceSnapshots(
	prev, cur map[string]fileStamp,
	prevGit, curGit [3]fileStamp,
) (WorkspaceChange, []lsp.FileEvent) {
	var ch WorkspaceChange
	var events []lsp.FileEvent

	if prevGit != curGit {
		ch.GitChanged = true
	}

	// Detect created & modified entries.
	invalidateEditorCfg := false
	for abs, st := range cur {
		old, existed := prev[abs]
		if !existed {
			ch.TreeChanged = true
			ch.GitChanged = true
			if !st.isDir {
				if strings.EqualFold(filepath.Base(abs), ".editorconfig") {
					invalidateEditorCfg = true
				}
				events = append(events, lsp.FileEvent{URI: lsp.PathToURI(abs), Type: lsp.FileCreated})
			}
			continue
		}
		if !st.isDir && (st.modNano != old.modNano || st.size != old.size) {
			ch.GitChanged = true
			if strings.EqualFold(filepath.Base(abs), ".editorconfig") {
				invalidateEditorCfg = true
			}
			events = append(events, lsp.FileEvent{URI: lsp.PathToURI(abs), Type: lsp.FileChanged})
			if reloaded := e.hotReloadCleanBuffer(abs); reloaded != "" {
				ch.ReloadedFiles = append(ch.ReloadedFiles, reloaded)
			}
		}
	}

	// Detect deleted entries.
	for abs, old := range prev {
		if _, ok := cur[abs]; !ok {
			ch.TreeChanged = true
			ch.GitChanged = true
			if !old.isDir {
				if strings.EqualFold(filepath.Base(abs), ".editorconfig") {
					invalidateEditorCfg = true
				}
				events = append(events, lsp.FileEvent{URI: lsp.PathToURI(abs), Type: lsp.FileDeleted})
			}
		}
	}
	if invalidateEditorCfg {
		e.invalidateEditorConfigCache()
	}

	return ch, events
}

// hotReloadCleanBuffer reloads an open Document from disk ONLY when the user has no
// unsaved in-memory edits (never clobbering dirty user buffers!) AND the document's
// physical DocumentOrigin still belongs to the same workspace root.
func (e *Engine) hotReloadCleanBuffer(absPath string) string {
	doc, ok := e.verifyCachedDocForPath(absPath)
	if !ok || doc == nil {
		return ""
	}
	release, err := e.reserveSourceWrite(absPath)
	if err != nil {
		return ""
	}
	defer release()
	if err := e.verifyLiveDocument(doc); err != nil {
		return ""
	}
	if doc.Meta().BinaryFile || doc.Buffer.Modified() {
		return ""
	}
	verBefore := doc.Buffer.Version()
	data, err := os.ReadFile(absPath)
	if err != nil || IsBinaryBytes(data) {
		return ""
	}
	// Re-verify DocumentOrigin and buffer cleanliness after disk read so
	// root replacement or concurrent edits during I/O never clobber buffers.
	if err := e.verifyLiveDocument(doc); err != nil {
		return ""
	}
	if doc.Buffer.Modified() || doc.Buffer.Version() != verBefore {
		return ""
	}
	diskText := string(data)
	// editor.Buffer normalizes CRLF -> LF internally; compare normalized text so
	// Windows CRLF files do not trigger spurious reload loops on every watcher event.
	normDisk := strings.ReplaceAll(diskText, "\r\n", "\n")
	if normDisk == doc.Buffer.String() {
		return ""
	}
	wasLarge := doc.IsLargeFile()
	doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: diskText})
	reloadedVer := doc.Buffer.Version()
	if doc.Buffer.Version() == reloadedVer {
		doc.Buffer.MarkSaved()
		if doc.Buffer.Version() == reloadedVer {
			doc.Original.Reset(diskText)
		}
	}
	doc.setFileMetaWithSavedVer(int64(len(data)), false, reloadedVer)
	if IsLargeFile(int64(len(data))) {
		e.detachDocumentFromLSP(doc)
		if doc.VirtualURI == "" && doc.URI != "" {
			if client := e.getLSPForDoc(doc); client != nil {
				_ = client.DidChangeWatchedFiles([]lsp.FileEvent{{
					URI:  doc.URI,
					Type: lsp.FileChanged,
				}})
			}
		}
	} else {
		if wasLarge {
			e.EnsureLSPForDoc(doc)
		}
		e.syncDocToLSP(doc)
	}
	return doc.GetRelPath()
}
