package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/fsident"
	"gode/internal/lsp"
)

// ListWorkspaceDirs returns relative slash-separated paths of directories in the
// workspace across all attached roots (including empty folders and skipped
// top-level folders like .codegraph or node_modules, excluding .git) so the
// explorer shows the exact real folder structure.
func (e *Engine) ListWorkspaceDirs() []string {
	roots := e.WorkspaceRoots()
	multi := len(roots) > 1
	var dirs []string
	for _, r := range roots {
		if multi {
			dirs = append(dirs, r.Name)
		}
		if len(dirs) >= maxWorkspaceWalkEntries {
			break
		}
		_ = filepath.WalkDir(r.Dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() || path == r.Dir {
				return nil
			}
			if len(dirs) >= maxWorkspaceWalkEntries {
				return filepath.SkipAll
			}
			name := d.Name()
			if name == ".git" {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(r.Dir, path)
			if err != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if multi {
				relSlash = r.Name + "/" + relSlash
			}
			dirs = append(dirs, relSlash)
			if shouldSkipWorkspaceDir(r.Dir, name) {
				return filepath.SkipDir
			}
			return nil
		})
	}
	return dirs
}

func (e *Engine) ensureWithinRoot(relPath string) (string, string, error) {
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return "", "", errors.New("名称不能为空")
	}
	roots := e.WorkspaceRoots()
	multi := len(roots) > 1

	var targetRoot WorkspaceRoot
	var abs string
	matchedRoot := false

	if filepath.IsAbs(relPath) {
		// Absolute paths are honored as-is (MCP agents often pass them) and must still
		// land inside one of the workspace roots; never re-root them under e.rootDir.
		abs = filepath.Clean(relPath)
		if r, localRel, ok := e.RootForAbsPath(abs); ok {
			if localRel == "" {
				return "", "", errors.New("不能直接操作工作区根目录")
			}
			targetRoot = r
			matchedRoot = true
		}
	} else {
		slash := strings.TrimPrefix(filepath.ToSlash(relPath), "./")
		slash = strings.TrimSuffix(slash, "/")
		if multi {
			head, rest, hasRest := strings.Cut(slash, "/")
			for _, r := range roots {
				if head == r.Name {
					if !hasRest || strings.TrimSpace(rest) == "" {
						return "", "", errors.New("不能直接操作工作区根目录")
					}
					targetRoot = r
					abs = filepath.Clean(filepath.Join(r.Dir, filepath.FromSlash(rest)))
					matchedRoot = true
					break
				}
			}
		}
		if !matchedRoot {
			targetRoot = roots[0]
			abs = filepath.Clean(filepath.Join(targetRoot.Dir, filepath.FromSlash(relPath)))
			matchedRoot = true
		}
	}
	if !matchedRoot {
		return "", "", errors.New("路径超出当前工作区范围")
	}

	rel, err := filepath.Rel(targetRoot.Dir, abs)
	if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		return "", "", errors.New("路径超出当前工作区范围")
	}
	// Rebuild from the root so case-insensitive matches (Windows) keep canonical casing.
	abs = filepath.Join(targetRoot.Dir, rel)
	if err := ensureParentResolvesWithinDir(targetRoot.Dir, abs); err != nil {
		return "", "", err
	}
	virtRel := filepath.ToSlash(rel)
	if multi {
		virtRel = targetRoot.Name + "/" + virtRel
	}
	return abs, virtRel, nil
}

// ensureParentResolvesWithinDir rejects paths whose parent directory chain escapes
// rootDir through a symlink (e.g. `link -> /outside` makes `link/x` lexically
// "inside" but physically outside). Only the parent chain is resolved: the final
// element is left alone so renaming or deleting a symlink entry affects just the link.
// Both sides are resolved so roots behind symlinks (macOS /var -> /private/var) match.
func ensureParentResolvesWithinDir(rootDir, abs string) error {
	realRoot, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		return fmt.Errorf("无法解析工作区根目录: %w", err)
	}
	existing := filepath.Dir(abs)
	for {
		if _, statErr := os.Lstat(existing); statErr == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		existing = parent
	}
	realParent, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return fmt.Errorf("无法解析路径: %w", err)
	}
	rel, err := filepath.Rel(realRoot, realParent)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return errors.New("路径经符号链接指向工作区之外，已拒绝操作")
	}
	return nil
}

// ErrFilePreconditionFailed is returned when a verified file create, rename,
// or delete mutation detects that the source, destination, parent chain, or
// workspace root drifted from the pre-approved precondition.
var ErrFilePreconditionFailed = errors.New("file mutation precondition failed")

// FileSourcePrecondition freezes the physical identity and entry kind of an
// existing source entry for verified delete and rename operations.
type FileSourcePrecondition struct {
	Root           RootIdentity
	MustExist      bool
	ExpectedInfo   os.FileInfo // Lstat FileInfo for os.SameFile (catches swap-delete & rename-atomic)
	ExpectedIsDir  bool
	ExpectedLink   bool
	ExpectedTarget string // os.Readlink when ExpectedLink is true
}

// FileDestPrecondition freezes the target workspace root and non-existence
// requirement for verified create and rename destination paths.
type FileDestPrecondition struct {
	Root         RootIdentity
	MustNotExist bool // dangling symlink counts as occupied
}

// CaptureFileSourcePrecondition captures an immutable source precondition for
// path (requiring the entry to exist right now via os.Lstat inside its owning
// registered workspace root).
func (e *Engine) CaptureFileSourcePrecondition(path string) (FileSourcePrecondition, error) {
	if e == nil {
		return FileSourcePrecondition{}, errors.New("workspace engine unavailable")
	}
	abs, _, err := e.ensureWithinRoot(path)
	if err != nil {
		return FileSourcePrecondition{}, err
	}
	rootID, err := e.CaptureRootIdentityForPath(abs)
	if err != nil {
		return FileSourcePrecondition{}, err
	}
	if err := e.VerifyLeafPathInRootIdentity(abs, rootID); err != nil {
		return FileSourcePrecondition{}, err
	}
	linfo, err := fsident.Lstat(abs)
	if err != nil {
		return FileSourcePrecondition{}, fmt.Errorf("%w: source path %s: %w", ErrFilePreconditionFailed, path, err)
	}
	isLink := linfo.Mode()&os.ModeSymlink != 0
	var target string
	if isLink {
		target, err = os.Readlink(abs)
		if err != nil {
			return FileSourcePrecondition{}, fmt.Errorf("%w: readlink %s: %w", ErrFilePreconditionFailed, path, err)
		}
	}
	return FileSourcePrecondition{
		Root:           rootID,
		MustExist:      true,
		ExpectedInfo:   linfo,
		ExpectedIsDir:  !isLink && linfo.IsDir(),
		ExpectedLink:   isLink,
		ExpectedTarget: target,
	}, nil
}

// CaptureFileDestPrecondition captures an immutable destination precondition
// for path (requiring the destination not to exist via os.Lstat, treating
// dangling symlinks as occupied).
func (e *Engine) CaptureFileDestPrecondition(path string) (FileDestPrecondition, error) {
	if e == nil {
		return FileDestPrecondition{}, errors.New("workspace engine unavailable")
	}
	abs, _, err := e.ensureWithinRoot(path)
	if err != nil {
		return FileDestPrecondition{}, err
	}
	rootID, err := e.CaptureRootIdentityForPath(abs)
	if err != nil {
		return FileDestPrecondition{}, err
	}
	if err := e.VerifyLeafPathInRootIdentity(abs, rootID); err != nil {
		return FileDestPrecondition{}, err
	}
	if _, lerr := os.Lstat(abs); lerr == nil {
		return FileDestPrecondition{}, fmt.Errorf("%w: destination already exists: %s (%w)", ErrFilePreconditionFailed, filepath.Base(abs), os.ErrExist)
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return FileDestPrecondition{}, fmt.Errorf("%w: stat destination %s: %w", ErrFilePreconditionFailed, path, lerr)
	}
	return FileDestPrecondition{
		Root:         rootID,
		MustNotExist: true,
	}, nil
}

// sameSourceEntry reports whether cur is still the entry captured in want.
//
// Linux filesystems may give a new entry the inode number of one just removed,
// so os.SameFile alone can accept a replacement. A symlink cannot be edited in
// place, so a different modification time also proves it was replaced. Regular
// files are exempt because saving them is legitimate, and Windows is exempt
// because its file IDs are not reused this way.
func sameSourceEntry(want, cur os.FileInfo) bool {
	if !os.SameFile(want, cur) {
		return false
	}
	if runtime.GOOS == "windows" || want.Mode()&os.ModeSymlink == 0 {
		return true
	}
	return want.ModTime().Equal(cur.ModTime())
}

func (e *Engine) verifyFileSourcePrecondition(abs string, src FileSourcePrecondition) (os.FileInfo, error) {
	if !src.Root.Active || src.Root.DirInfo == nil || isEmptyEnginePath(src.Root.CanonDir) {
		return nil, fmt.Errorf("%w: missing active source root identity", ErrFilePreconditionFailed)
	}
	if err := e.VerifyRootIdentity(src.Root); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFilePreconditionFailed, err)
	}
	if filepath.Clean(abs) == filepath.Clean(src.Root.RawDir) || filepath.Clean(abs) == filepath.Clean(src.Root.CanonDir) {
		return nil, fmt.Errorf("%w: cannot mutate workspace root directory directly", ErrFilePreconditionFailed)
	}
	if err := e.VerifyLeafPathInRootIdentity(abs, src.Root); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFilePreconditionFailed, err)
	}
	if err := ensureParentResolvesWithinDir(src.Root.RawDir, abs); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFilePreconditionFailed, err)
	}
	curLstat, err := os.Lstat(abs)
	if err != nil {
		return nil, fmt.Errorf("%w: source unavailable: %w", ErrFilePreconditionFailed, err)
	}
	if src.ExpectedInfo == nil {
		return nil, fmt.Errorf("%w: missing expected source FileInfo", ErrFilePreconditionFailed)
	}
	curIsLink := curLstat.Mode()&os.ModeSymlink != 0
	curIsDir := !curIsLink && curLstat.IsDir()
	if curIsLink != src.ExpectedLink {
		return nil, fmt.Errorf("%w: source symlink kind changed for %s", ErrFilePreconditionFailed, filepath.Base(abs))
	}
	if curIsDir != src.ExpectedIsDir {
		return nil, fmt.Errorf("%w: source entry kind changed for %s", ErrFilePreconditionFailed, filepath.Base(abs))
	}
	if src.ExpectedLink {
		curTarget, rErr := os.Readlink(abs)
		if rErr != nil {
			return nil, fmt.Errorf("%w: readlink source %s: %w", ErrFilePreconditionFailed, filepath.Base(abs), rErr)
		}
		if curTarget != src.ExpectedTarget {
			return nil, fmt.Errorf("%w: source symlink target changed for %s", ErrFilePreconditionFailed, filepath.Base(abs))
		}
	}
	if !sameSourceEntry(src.ExpectedInfo, curLstat) {
		return nil, fmt.Errorf("%w: source physical identity changed for %s", ErrFilePreconditionFailed, filepath.Base(abs))
	}
	return curLstat, nil
}

func (e *Engine) verifyFileDestPrecondition(abs string, dest FileDestPrecondition, requireAbsent bool) error {
	if !dest.Root.Active || dest.Root.DirInfo == nil || isEmptyEnginePath(dest.Root.CanonDir) {
		return fmt.Errorf("%w: missing active destination root identity", ErrFilePreconditionFailed)
	}
	if err := e.VerifyRootIdentity(dest.Root); err != nil {
		return fmt.Errorf("%w: %w", ErrFilePreconditionFailed, err)
	}
	if filepath.Clean(abs) == filepath.Clean(dest.Root.RawDir) || filepath.Clean(abs) == filepath.Clean(dest.Root.CanonDir) {
		return fmt.Errorf("%w: cannot target workspace root directory directly", ErrFilePreconditionFailed)
	}
	if err := e.VerifyLeafPathInRootIdentity(abs, dest.Root); err != nil {
		return fmt.Errorf("%w: %w", ErrFilePreconditionFailed, err)
	}
	if err := ensureParentResolvesWithinDir(dest.Root.RawDir, abs); err != nil {
		return fmt.Errorf("%w: %w", ErrFilePreconditionFailed, err)
	}
	if dest.MustNotExist || requireAbsent {
		if _, lerr := os.Lstat(abs); lerr == nil {
			return fmt.Errorf("%w: destination already exists: %s (%w)", ErrFilePreconditionFailed, filepath.Base(abs), os.ErrExist)
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return fmt.Errorf("%w: stat destination %s: %w", ErrFilePreconditionFailed, filepath.Base(abs), lerr)
		}
	}
	return nil
}

func openVerifiedParentRoot(root RootIdentity, absPath string, createParents bool) (rootHandle *os.Root, parentHandle *os.Root, relParent string, base string, err error) {
	if !root.Active || root.DirInfo == nil || isEmptyEnginePath(root.CanonDir) {
		return nil, nil, "", "", fmt.Errorf("%w: missing active root identity", ErrFilePreconditionFailed)
	}
	parentDir := filepath.Dir(absPath)
	canonParent, ok := canonicalizePathWithAncestors(parentDir)
	if !ok || isEmptyEnginePath(canonParent) {
		return nil, nil, "", "", fmt.Errorf("%w: cannot resolve parent directory for %s", ErrFilePreconditionFailed, absPath)
	}
	relParent, within := pathWithinDir(root.CanonDir, canonParent)
	if !within {
		return nil, nil, "", "", fmt.Errorf("%w: parent directory escapes root %s", ErrFilePreconditionFailed, root.RootID)
	}
	rh, err := os.OpenRoot(root.CanonDir)
	if err != nil {
		return nil, nil, "", "", err
	}
	curRootInfo, statErr := rh.Stat(".")
	if statErr != nil || !curRootInfo.IsDir() || !os.SameFile(curRootInfo, root.DirInfo) {
		_ = rh.Close()
		return nil, nil, "", "", fmt.Errorf("%w: workspace root %s directory identity changed", ErrFilePreconditionFailed, root.RootID)
	}
	base = filepath.Base(absPath)
	if relParent == "" {
		return rh, rh, "", base, nil
	}
	relFS := filepath.FromSlash(relParent)
	if createParents {
		if mkErr := rh.MkdirAll(relFS, 0o755); mkErr != nil {
			_ = rh.Close()
			return nil, nil, "", "", mkErr
		}
	}
	ph, err := rh.OpenRoot(relFS)
	if err != nil {
		_ = rh.Close()
		return nil, nil, "", "", err
	}
	if pInfo, pErr := os.Stat(parentDir); pErr == nil {
		phInfo, phErr := ph.Stat(".")
		if phErr != nil || !pInfo.IsDir() || !os.SameFile(pInfo, phInfo) {
			_ = ph.Close()
			_ = rh.Close()
			return nil, nil, "", "", fmt.Errorf("%w: parent directory identity changed for %s", ErrFilePreconditionFailed, base)
		}
	}
	return rh, ph, relParent, base, nil
}

func closeVerifiedHandles(rootHandle, parentHandle *os.Root) {
	if parentHandle != nil && parentHandle != rootHandle {
		_ = parentHandle.Close()
	}
	if rootHandle != nil {
		_ = rootHandle.Close()
	}
}

func joinRootRel(relParent, base string) string {
	if relParent == "" {
		return base
	}
	return filepath.Join(filepath.FromSlash(relParent), base)
}

// CheckWorkspaceFileWrite also checks the final symlink, because writing a file
// follows the link (unlike renaming or deleting the directory entry).
func (e *Engine) CheckWorkspaceFileWrite(path string) error {
	abs, _, err := e.ensureWithinRoot(path)
	if err != nil {
		return err
	}
	if e.EditorFileOwned(abs) {
		return ErrEditorFileOwned
	}
	if doc, ok := e.verifyCachedDocForPath(abs); ok && doc != nil && doc.sourceStale.Load() {
		return fmt.Errorf("%w: reopen the file before editing", ErrEditorFileConflict)
	}
	info, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil // an unsaved buffer may have no file yet
	}
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return err
	}
	target, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return err
	}
	for _, root := range e.WorkspaceRoots() {
		dir, err := filepath.EvalSymlinks(root.Dir)
		if err == nil {
			if _, ok := pathWithinDir(dir, target); ok {
				return nil
			}
		}
	}
	return fmt.Errorf("file symlink points outside the workspace: %s", path)
}

// CreateFileVerified atomically creates a brand-new file with content under
// Engine's exclusive file mutation guard, verifying dest.Root and parent chain
// before and after creating missing parent directories and using O_CREATE|O_EXCL
// on a verified directory handle so existing files and dangling symlinks are
// never overwritten.
func (e *Engine) CreateFileVerified(ctx context.Context, path, content string, dest FileDestPrecondition) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	abs, _, err := e.ensureWithinRoot(path)
	if err != nil {
		return "", err
	}
	if err := e.verifyFileDestPrecondition(abs, dest, true); err != nil {
		return "", err
	}
	if e.EditorFileOwned(abs) {
		return "", ErrEditorFileOwned
	}
	release, err := e.reserveSourceWrite(abs)
	if err != nil {
		return "", err
	}
	defer release()

	unlockMut, err := e.lockFSMutation(ctx)
	if err != nil {
		return "", err
	}
	if err := e.verifyFileDestPrecondition(abs, dest, true); err != nil {
		unlockMut()
		return "", err
	}
	if e.EditorFileOwned(abs) {
		unlockMut()
		return "", ErrEditorFileOwned
	}
	rootH, parentH, _, base, err := openVerifiedParentRoot(dest.Root, abs, true)
	if err != nil {
		unlockMut()
		return "", err
	}
	// Re-verify parent chain and destination non-existence after MkdirAll.
	if err := e.verifyFileDestPrecondition(abs, dest, true); err != nil {
		closeVerifiedHandles(rootH, parentH)
		unlockMut()
		return "", err
	}
	f, err := parentH.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		closeVerifiedHandles(rootH, parentH)
		unlockMut()
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("%w: destination already exists: %s (%w)", ErrFilePreconditionFailed, base, err)
		}
		return "", err
	}
	var writeErr error
	if len(content) > 0 {
		_, writeErr = f.Write([]byte(content))
	}
	closeErr := f.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = parentH.Remove(base)
		closeVerifiedHandles(rootH, parentH)
		unlockMut()
		return "", writeErr
	}
	closeVerifiedHandles(rootH, parentH)
	unlockMut()

	e.notifyChange()
	return abs, nil
}

// CreateFile creates a new empty file (and any missing parent dirs) in the workspace.
func (e *Engine) CreateFile(relPath string) (string, error) {
	abs, _, err := e.ensureWithinRoot(relPath)
	if err != nil {
		return "", err
	}
	if _, statErr := os.Lstat(abs); statErr == nil {
		return "", fmt.Errorf("已存在同名文件或目录: %s", filepath.Base(abs))
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}
	rootID, err := e.CaptureRootIdentityForPath(abs)
	if err != nil {
		return "", err
	}
	return e.CreateFileVerified(context.Background(), abs, "", FileDestPrecondition{
		Root:         rootID,
		MustNotExist: true,
	})
}

// DuplicateFile copies an existing file to a sibling copy (e.g. foo.go -> foo_copy.go).
func (e *Engine) DuplicateFile(relPath string) (string, error) {
	srcAbs, srcRel, err := e.ensureWithinRoot(relPath)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(srcAbs)
	if err != nil {
		return "", err
	}
	dir := filepath.ToSlash(filepath.Dir(srcRel))
	if dir == "." {
		dir = ""
	}
	base := filepath.Base(srcRel)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 1; i <= 99; i++ {
		suffix := "_copy"
		if i > 1 {
			suffix = fmt.Sprintf("_copy%d", i)
		}
		candName := stem + suffix + ext
		candRel := candName
		if dir != "" {
			candRel = dir + "/" + candName
		}
		candAbs, _, cErr := e.ensureWithinRoot(candRel)
		if cErr != nil {
			return "", cErr
		}
		if _, statErr := os.Lstat(candAbs); os.IsNotExist(statErr) {
			if err := os.WriteFile(candAbs, data, 0o644); err != nil {
				return "", err
			}
			e.notifyChange()
			return candAbs, nil
		}
	}
	return "", errors.New("无法生成唯一副本文件名")
}

// CreateDir creates a new directory (recursively) in the workspace.
func (e *Engine) CreateDir(relPath string) (string, error) {
	abs, _, err := e.ensureWithinRoot(relPath)
	if err != nil {
		return "", err
	}
	if _, statErr := os.Lstat(abs); statErr == nil {
		return "", fmt.Errorf("已存在同名目录或文件: %s", filepath.Base(abs))
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	e.notifyChange()
	return abs, nil
}

// CopyPath copies a file or directory recursively within the workspace, refusing
// to overwrite an existing destination or copy a directory into itself.
func (e *Engine) CopyPath(srcRel, dstRel string) (string, error) {
	srcAbs, _, err := e.ensureWithinRoot(srcRel)
	if err != nil {
		return "", err
	}
	dstAbs, _, err := e.ensureWithinRoot(dstRel)
	if err != nil {
		return "", err
	}
	if srcAbs == dstAbs {
		return "", fmt.Errorf("目标路径与源路径相同: %s", filepath.Base(dstAbs))
	}
	if _, statErr := os.Lstat(dstAbs); statErr == nil {
		return "", fmt.Errorf("目标已存在: %s", filepath.Base(dstAbs))
	}
	info, err := os.Lstat(srcAbs)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		srcPrefix := srcAbs + string(os.PathSeparator)
		if strings.HasPrefix(dstAbs, srcPrefix) {
			return "", errors.New("不能将目录复制到其自身子目录中")
		}
		if err := copyDirRecursive(srcAbs, dstAbs); err != nil {
			_ = os.RemoveAll(dstAbs)
			return "", err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(dstAbs), 0o755); err != nil {
			return "", err
		}
		if err := copySingleEntry(srcAbs, dstAbs, info); err != nil {
			return "", err
		}
	}
	e.notifyChange()
	return dstAbs, nil
}

func copySingleEntry(srcAbs, dstAbs string, info fs.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(srcAbs)
		if err != nil {
			return err
		}
		return os.Symlink(target, dstAbs)
	}
	data, err := os.ReadFile(srcAbs)
	if err != nil {
		return err
	}
	perm := info.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	return os.WriteFile(dstAbs, data, perm)
}

func copyDirRecursive(srcDir, dstDir string) error {
	srcInfo, err := os.Lstat(srcDir)
	if err != nil {
		return err
	}
	perm := srcInfo.Mode().Perm()
	if perm == 0 {
		perm = 0o755
	}
	if err := os.MkdirAll(dstDir, perm); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		name := ent.Name()
		if name == ".git" {
			continue
		}
		sPath := filepath.Join(srcDir, name)
		dPath := filepath.Join(dstDir, name)
		info, err := os.Lstat(sPath)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if err := copyDirRecursive(sPath, dPath); err != nil {
				return err
			}
		} else {
			if err := copySingleEntry(sPath, dPath, info); err != nil {
				return err
			}
		}
	}
	return nil
}

func nonOverwritingRenameVerified(srcRoot, dstRoot RootIdentity, oldAbs, newAbs string, curOldLstat os.FileInfo, src FileSourcePrecondition) error {
	isLink := curOldLstat.Mode()&os.ModeSymlink != 0
	isDir := !isLink && curOldLstat.IsDir()

	srcRootH, srcParentH, srcRelParent, srcBase, err := openVerifiedParentRoot(srcRoot, oldAbs, false)
	if err != nil {
		return err
	}
	defer closeVerifiedHandles(srcRootH, srcParentH)

	dstRootH, dstParentH, dstRelParent, dstBase, err := openVerifiedParentRoot(dstRoot, newAbs, true)
	if err != nil {
		return err
	}
	defer closeVerifiedHandles(dstRootH, dstParentH)

	curSrcInfo, err := srcParentH.Lstat(srcBase)
	if err != nil {
		return fmt.Errorf("%w: source vanished: %w", ErrFilePreconditionFailed, err)
	}
	if !sameSourceEntry(src.ExpectedInfo, curSrcInfo) {
		return fmt.Errorf("%w: source physical identity changed for %s", ErrFilePreconditionFailed, srcBase)
	}
	if _, dstErr := dstParentH.Lstat(dstBase); dstErr == nil {
		return fmt.Errorf("%w: destination already exists: %s (%w)", ErrFilePreconditionFailed, dstBase, os.ErrExist)
	} else if !errors.Is(dstErr, os.ErrNotExist) {
		return fmt.Errorf("%w: stat destination %s: %w", ErrFilePreconditionFailed, dstBase, dstErr)
	}

	srcRelFromRoot := joinRootRel(srcRelParent, srcBase)
	dstRelFromRoot := joinRootRel(dstRelParent, dstBase)
	canonSrcPath := filepath.Join(srcRoot.CanonDir, srcRelFromRoot)
	canonDstPath := filepath.Join(dstRoot.CanonDir, dstRelFromRoot)
	sameCanonRoot := srcRoot.CanonDir == dstRoot.CanonDir

	if isLink {
		curTarget, rErr := os.Readlink(canonSrcPath)
		if rErr != nil {
			return fmt.Errorf("%w: readlink source %s: %w", ErrFilePreconditionFailed, srcBase, rErr)
		}
		if src.ExpectedLink && curTarget != src.ExpectedTarget {
			return fmt.Errorf("%w: source symlink target changed for %s", ErrFilePreconditionFailed, srcBase)
		}
		// os.Symlink atomically fails with EEXIST if canonDstPath exists
		// (including a regular file, directory, or dangling symlink).
		if sErr := os.Symlink(curTarget, canonDstPath); sErr != nil {
			if errors.Is(sErr, os.ErrExist) {
				return fmt.Errorf("%w: destination already exists: %s (%w)", ErrFilePreconditionFailed, dstBase, sErr)
			}
			return sErr
		}
		if rmErr := srcParentH.Remove(srcBase); rmErr != nil {
			_ = dstParentH.Remove(dstBase)
			return rmErr
		}
		return nil
	}

	if isDir {
		if _, inside := pathWithinDir(canonSrcPath, canonDstPath); inside {
			return errors.New("不能将目录移动到其自身子目录中")
		}
		if _, dstErr := dstParentH.Lstat(dstBase); dstErr == nil {
			return fmt.Errorf("%w: destination already exists: %s (%w)", ErrFilePreconditionFailed, dstBase, os.ErrExist)
		} else if !errors.Is(dstErr, os.ErrNotExist) {
			return fmt.Errorf("%w: stat destination %s: %w", ErrFilePreconditionFailed, dstBase, dstErr)
		}
		if sameCanonRoot {
			return srcRootH.Rename(srcRelFromRoot, dstRelFromRoot)
		}
		return os.Rename(canonSrcPath, canonDstPath)
	}

	// Regular file: use atomic hard-link + remove so destination is never overwritten.
	var linkErr error
	if sameCanonRoot {
		linkErr = srcRootH.Link(srcRelFromRoot, dstRelFromRoot)
	} else {
		linkErr = os.Link(canonSrcPath, canonDstPath)
	}
	if linkErr == nil {
		if rmErr := srcParentH.Remove(srcBase); rmErr != nil {
			_ = dstParentH.Remove(dstBase)
			return rmErr
		}
		return nil
	}
	if errors.Is(linkErr, os.ErrExist) {
		return fmt.Errorf("%w: destination already exists: %s (%w)", ErrFilePreconditionFailed, dstBase, linkErr)
	}
	// Fallback (e.g. EXDEV across filesystems or filesystems lacking hard links):
	// re-verify source identity and destination absence under fsMutMu before rename.
	if curSrc2, err2 := srcParentH.Lstat(srcBase); err2 != nil || !sameSourceEntry(src.ExpectedInfo, curSrc2) {
		return fmt.Errorf("%w: source changed during rename of %s", ErrFilePreconditionFailed, srcBase)
	}
	if _, dstErr := dstParentH.Lstat(dstBase); dstErr == nil {
		return fmt.Errorf("%w: destination already exists: %s (%w)", ErrFilePreconditionFailed, dstBase, os.ErrExist)
	} else if !errors.Is(dstErr, os.ErrNotExist) {
		return fmt.Errorf("%w: stat destination %s: %w", ErrFilePreconditionFailed, dstBase, dstErr)
	}
	if sameCanonRoot {
		return srcRootH.Rename(srcRelFromRoot, dstRelFromRoot)
	}
	return os.Rename(canonSrcPath, canonDstPath)
}

func (e *Engine) docMatchesRootForMutation(doc *Document, root RootIdentity) bool {
	if doc == nil || doc.IsDetached() {
		return false
	}
	if !root.Active {
		return true
	}
	orig := doc.Origin()
	if !orig.HasRoot {
		return false
	}
	if orig.Root.registered && root.registered {
		return strictRegisteredRootMatch(e, orig.Root, root)
	}
	return orig.Root.SamePhysicalRoot(root)
}

// RenamePathVerified renames oldPath to newPath under Engine's exclusive file
// mutation guard after proving src matches the exact source entry on disk via
// os.Lstat + os.SameFile (+ Readlink for symlinks) and dest does not exist
// (treating dangling symlinks as occupied), without overwriting an existing
// destination.
func (e *Engine) RenamePathVerified(ctx context.Context, oldPath, newPath string, src FileSourcePrecondition, dest FileDestPrecondition) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	oldAbs, _, err := e.ensureWithinRoot(oldPath)
	if err != nil {
		return "", err
	}
	newAbs, newCleanRel, err := e.ensureWithinRoot(newPath)
	if err != nil {
		return "", err
	}
	// Always validate source precondition BEFORE any same-path check so a no-op
	// same-path rename cannot bypass source existence/identity verification.
	if _, err := e.verifyFileSourcePrecondition(oldAbs, src); err != nil {
		return "", err
	}
	if oldAbs != newAbs {
		if err := e.verifyFileDestPrecondition(newAbs, dest, true); err != nil {
			return "", err
		}
	}
	if e.EditorFileOwned(oldAbs) || e.EditorFileOwned(newAbs) {
		return "", ErrEditorFileOwned
	}

	release, err := e.reserveSourceWrite(oldAbs, newAbs)
	if err != nil {
		return "", err
	}
	defer release()

	unlockMut, err := e.lockFSMutation(ctx)
	if err != nil {
		return "", err
	}

	curOldLstat, err := e.verifyFileSourcePrecondition(oldAbs, src)
	if err != nil {
		unlockMut()
		return "", err
	}
	if oldAbs == newAbs {
		if err := e.verifyFileDestPrecondition(newAbs, dest, false); err != nil {
			unlockMut()
			return "", err
		}
		unlockMut()
		return newAbs, nil
	}
	if err := e.verifyFileDestPrecondition(newAbs, dest, true); err != nil {
		unlockMut()
		return "", err
	}
	if e.EditorFileOwned(oldAbs) || e.EditorFileOwned(newAbs) {
		unlockMut()
		return "", ErrEditorFileOwned
	}

	if err := nonOverwritingRenameVerified(src.Root, dest.Root, oldAbs, newAbs, curOldLstat, src); err != nil {
		unlockMut()
		return "", err
	}

	oldPrefix := oldAbs + string(os.PathSeparator)
	type movedDoc struct {
		oldAbs     string
		newAbs     string
		newRel     string
		oldURI     string
		oldClient  *lsp.Client
		doc        *Document
		wasActive  bool
		line, col  int
		oldLangID  string
		oldBuildTg string
		oldRootDir string
	}

	var toMove []movedDoc
	var aiRemap [][2]string

	e.mu.Lock()
	for k, doc := range e.docs {
		if k != oldAbs && !strings.HasPrefix(k, oldPrefix) {
			continue
		}
		if doc == nil || !e.docMatchesRootForMutation(doc, src.Root) {
			continue
		}
		targetAbs := newAbs
		targetRel := newCleanRel
		if k != oldAbs {
			suffix := strings.TrimPrefix(k, oldPrefix)
			targetAbs = filepath.Clean(filepath.Join(newAbs, suffix))
			targetRel = e.VirtualRelPath(targetAbs)
		}
		wasActive := e.activeFile == k
		doc.mu.Lock()
		oldClient := doc.lspClient
		oldURI := doc.URI
		oldLang := doc.LanguageID
		oldRootDir := src.Root.RawDir
		doc.lspClient = nil
		doc.lspVersion = 0
		doc.lastSyncedVer = 0
		doc.lspOpenGen = 0
		doc.mu.Unlock()
		toMove = append(toMove, movedDoc{
			oldAbs:     k,
			newAbs:     targetAbs,
			newRel:     targetRel,
			oldURI:     oldURI,
			oldClient:  oldClient,
			doc:        doc,
			wasActive:  wasActive,
			line:       e.cursorLine,
			col:        e.cursorCol,
			oldLangID:  oldLang,
			oldRootDir: oldRootDir,
		})
	}
	for _, m := range toMove {
		delete(e.docs, m.oldAbs)
		delete(e.compCache, m.oldAbs)
		if e.activeFile == m.oldAbs {
			e.activeFile = ""
			e.cursorLine = 0
			e.cursorCol = 0
		}
	}
	// Remap aiEdited & drop stale diagnostics for old paths.
	for k := range e.aiEdited {
		if k == oldAbs {
			aiRemap = append(aiRemap, [2]string{k, newAbs})
		} else if strings.HasPrefix(k, oldPrefix) {
			aiRemap = append(aiRemap, [2]string{k, filepath.Clean(filepath.Join(newAbs, strings.TrimPrefix(k, oldPrefix)))})
		}
	}
	for _, pair := range aiRemap {
		e.aiEdited[pair[1]] = e.aiEdited[pair[0]]
		delete(e.aiEdited, pair[0])
		if snap := e.aiBaselines[pair[0]]; snap != nil {
			delete(e.aiBaselines, pair[0])
			updated := *snap
			updated.AbsPath = pair[1]
			updated.RelPath = e.VirtualRelPath(pair[1])
			updated.claimPath = checkpointPath(pair[1])
			updated.root = dest.Root
			updated.hasRoot = dest.Root.Active
			e.aiBaselines[pair[1]] = &updated
		}
	}
	for k := range e.diags {
		if k == oldAbs || strings.HasPrefix(k, oldPrefix) {
			delete(e.diags, k)
		}
	}
	e.mu.Unlock()

	for i := range toMove {
		m := &toMove[i]
		m.oldBuildTg = e.docLSPBuildTags(m.doc)
		newOrigin, oErr := e.captureDocumentOrigin(m.newAbs)
		if oErr != nil {
			canonNew, _ := canonicalizePathWithAncestors(m.newAbs)
			newOrigin = DocumentOrigin{
				Kind:          DocOriginWorkspace,
				Root:          dest.Root,
				AbsPath:       m.newAbs,
				CanonicalPath: canonNew,
				HasRoot:       dest.Root.Active,
			}
		}
		newGen := e.docOpenGen.Add(1)
		newOrigin.OpenGeneration = newGen

		e.mu.Lock()
		// Never clobber a distinct live document already occupying m.newAbs.
		if existing := e.docs[m.newAbs]; existing == nil || existing == m.doc || existing.IsDetached() {
			m.doc.mu.Lock()
			m.doc.AbsPath = m.newAbs
			m.doc.RelPath = m.newRel
			m.doc.URI = lsp.PathToURI(m.newAbs)
			m.doc.LanguageID = e.detectLanguageIDForPath(m.newAbs)
			m.doc.origin = newOrigin
			m.doc.openGen = newGen
			m.doc.mu.Unlock()
			e.docs[m.newAbs] = m.doc
			if m.wasActive {
				e.activeFile = m.newAbs
				e.cursorLine = m.line
				e.cursorCol = m.col
			}
		}
		e.mu.Unlock()
	}

	unlockMut()

	if len(aiRemap) > 0 {
		e.scheduleCheckpointSave()
	}
	for _, m := range toMove {
		e.clearPostfixCache(m.oldAbs)
		e.clearGoIfaceCache(m.oldAbs)
		e.ifaceGutter.clearPath(m.oldAbs)
		e.releaseEditorFiles(m.doc, "")
		client := m.oldClient
		if client == nil && m.doc.smallText() {
			client = e.getLSPForLangInRootWithTags(m.oldLangID, m.oldRootDir, m.oldBuildTg)
		}
		if client != nil && m.oldURI != "" && !e.hasDifferentLiveDocOnClient(m.oldAbs, m.doc, client) {
			_ = client.DidClose(m.oldURI)
		}
		e.syncDocToLSP(m.doc)
	}

	if strings.EqualFold(filepath.Base(oldAbs), ".editorconfig") || strings.EqualFold(filepath.Base(newAbs), ".editorconfig") {
		e.invalidateEditorConfigCache()
	}
	e.notifyChange()
	return newAbs, nil
}

// RenamePath renames a file or directory within the workspace, closes old LSP
// document URIs, and updates open Document entries (including files nested
// inside a renamed directory). Non-existent sources return os.ErrNotExist.
func (e *Engine) RenamePath(oldRel, newRel string) (string, error) {
	oldAbs, _, err := e.ensureWithinRoot(oldRel)
	if err != nil {
		return "", err
	}
	newAbs, _, err := e.ensureWithinRoot(newRel)
	if err != nil {
		return "", err
	}
	srcPre, err := e.CaptureFileSourcePrecondition(oldAbs)
	if err != nil {
		return "", err
	}
	dstRoot, err := e.CaptureRootIdentityForPath(newAbs)
	if err != nil {
		return "", err
	}
	destPre := FileDestPrecondition{
		Root:         dstRoot,
		MustNotExist: oldAbs != newAbs,
	}
	return e.RenamePathVerified(context.Background(), oldAbs, newAbs, srcPre, destPre)
}

// DeletePathVerified deletes path under Engine's exclusive file mutation guard
// after proving src matches the exact source entry on disk via os.Lstat +
// os.SameFile (+ Readlink for symlinks), without following leaf symlinks.
func (e *Engine) DeletePathVerified(ctx context.Context, path string, src FileSourcePrecondition) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	abs, _, err := e.ensureWithinRoot(path)
	if err != nil {
		return err
	}
	if _, err := e.verifyFileSourcePrecondition(abs, src); err != nil {
		return err
	}
	if e.EditorFileOwned(abs) {
		return ErrEditorFileOwned
	}

	release, err := e.reserveSourceWrite(abs)
	if err != nil {
		return err
	}
	defer release()

	unlockMut, err := e.lockFSMutation(ctx)
	if err != nil {
		return err
	}

	curLstat, err := e.verifyFileSourcePrecondition(abs, src)
	if err != nil {
		unlockMut()
		return err
	}
	if e.EditorFileOwned(abs) {
		unlockMut()
		return ErrEditorFileOwned
	}

	rootH, parentH, _, base, err := openVerifiedParentRoot(src.Root, abs, false)
	if err != nil {
		unlockMut()
		return err
	}
	entInfo, lErr := parentH.Lstat(base)
	if lErr != nil || !sameSourceEntry(src.ExpectedInfo, entInfo) {
		closeVerifiedHandles(rootH, parentH)
		unlockMut()
		if lErr != nil {
			return fmt.Errorf("%w: source vanished: %w", ErrFilePreconditionFailed, lErr)
		}
		return fmt.Errorf("%w: source physical identity changed for %s", ErrFilePreconditionFailed, base)
	}
	var rmErr error
	if curLstat.Mode()&os.ModeSymlink != 0 || !curLstat.IsDir() {
		rmErr = parentH.Remove(base)
	} else {
		rmErr = parentH.RemoveAll(base)
	}
	closeVerifiedHandles(rootH, parentH)
	if rmErr != nil {
		unlockMut()
		return rmErr
	}

	closedDocs, aiRemoved := e.cleanupDeletedPathStateLocked(abs, &src.Root)
	unlockMut()

	e.finishDeletedPathCleanup(abs, closedDocs, aiRemoved)
	return nil
}

type deletedDocCleanup struct {
	abs       string
	doc       *Document
	client    *lsp.Client
	uri       string
	langID    string
	rootDir   string
	buildTags string
}

func (e *Engine) cleanupDeletedPathStateLocked(abs string, expectedRoot *RootIdentity) ([]deletedDocCleanup, bool) {
	prefix := abs + string(os.PathSeparator)
	var closedDocs []deletedDocCleanup
	var aiRemoved bool

	e.mu.Lock()
	for k, doc := range e.docs {
		if k != abs && !strings.HasPrefix(k, prefix) {
			continue
		}
		if expectedRoot != nil && doc != nil && !e.docMatchesRootForMutation(doc, *expectedRoot) {
			continue
		}
		delete(e.docs, k)
		delete(e.compCache, k)
		if e.activeFile == k {
			e.activeFile = ""
			e.cursorLine = 0
			e.cursorCol = 0
		}
		if doc != nil {
			doc.mu.Lock()
			client := doc.lspClient
			uri := doc.URI
			langID := doc.LanguageID
			rootDir := ""
			if doc.origin.HasRoot {
				rootDir = doc.origin.Root.RawDir
			}
			doc.lspClient = nil
			doc.lspVersion = 0
			doc.lastSyncedVer = 0
			doc.lspOpenGen = 0
			doc.mu.Unlock()
			closedDocs = append(closedDocs, deletedDocCleanup{
				abs:     k,
				doc:     doc,
				client:  client,
				uri:     uri,
				langID:  langID,
				rootDir: rootDir,
			})
		}
	}
	for k := range e.aiEdited {
		if k == abs || strings.HasPrefix(k, prefix) {
			delete(e.aiEdited, k)
			aiRemoved = true
		}
	}
	for k := range e.aiBaselines {
		if k == abs || strings.HasPrefix(k, prefix) {
			delete(e.aiBaselines, k)
			aiRemoved = true
		}
	}
	for k := range e.diags {
		if k == abs || strings.HasPrefix(k, prefix) {
			delete(e.diags, k)
		}
	}
	e.mu.Unlock()
	return closedDocs, aiRemoved
}

func (e *Engine) finishDeletedPathCleanup(abs string, closedDocs []deletedDocCleanup, aiRemoved bool) {
	for _, c := range closedDocs {
		e.clearPostfixCache(c.abs)
		e.clearGoIfaceCache(c.abs)
		e.ifaceGutter.clearPath(c.abs)
		e.releaseEditorFiles(c.doc, "")
		if c.doc.VirtualURI == "" {
			client := c.client
			if client == nil && c.doc.smallText() {
				client = e.getLSPForDoc(c.doc)
			}
			if client != nil && c.uri != "" && !e.hasDifferentLiveDocOnClient(c.abs, c.doc, client) {
				_ = client.DidClose(c.uri)
			}
			rootDir := c.rootDir
			if rootDir == "" {
				rootDir = e.RootDirForPath(c.abs)
			}
			e.maybeScheduleIdleLSPReapInRootWithTags(c.langID, rootDir, e.docLSPBuildTags(c.doc))
		}
	}
	if aiRemoved {
		e.scheduleCheckpointSave()
	}
	if strings.EqualFold(filepath.Base(abs), ".editorconfig") {
		e.invalidateEditorConfigCache()
	}
	e.notifyChange()
}

// DeletePath removes a file or directory from the workspace and closes any open
// documents (including matching children for deleted directories). If the path
// is already absent on disk, GUI stale-tab cleanup still succeeds when matching
// open documents exist, while deleting a genuinely non-existent path returns
// os.ErrNotExist.
func (e *Engine) DeletePath(relPath string) error {
	abs, rel, err := e.ensureWithinRoot(relPath)
	if err != nil {
		return err
	}
	if _, lErr := os.Lstat(abs); lErr != nil {
		if errors.Is(lErr, os.ErrNotExist) {
			// Preserve GUI tab cleanup when a previously open file was removed outside Gode.
			prefix := abs + string(os.PathSeparator)
			e.mu.RLock()
			hasStaleOpen := false
			for k := range e.docs {
				if k == abs || strings.HasPrefix(k, prefix) {
					hasStaleOpen = true
					break
				}
			}
			e.mu.RUnlock()
			if !hasStaleOpen {
				return fmt.Errorf("路径不存在: %s (%w)", rel, os.ErrNotExist)
			}
			release, err := e.reserveSourceWrite(abs)
			if err != nil {
				return err
			}
			defer release()
			unlockMut, err := e.lockFSMutation(context.Background())
			if err != nil {
				return err
			}
			closedDocs, aiRemoved := e.cleanupDeletedPathStateLocked(abs, nil)
			unlockMut()
			e.finishDeletedPathCleanup(abs, closedDocs, aiRemoved)
			return nil
		}
		return lErr
	}
	srcPre, err := e.CaptureFileSourcePrecondition(abs)
	if err != nil {
		return err
	}
	return e.DeletePathVerified(context.Background(), abs, srcPre)
}

// MarkAgentEdited flags absPath as modified by an MCP AI Agent for Passenger's review banner.
func (e *Engine) MarkAgentEdited(absPath string) {
	e.MarkAgentEditedContext(context.Background(), absPath)
}

// MarkAgentEditedContext tracks LSP edits that pass through the tool service.
func (e *Engine) MarkAgentEditedContext(ctx context.Context, absPath string) {
	e.mu.RLock()
	id := e.reviewTurnIDLocked(ctx)
	var owner string
	for _, cp := range e.checkpoints {
		if cp.ID == id && cp.running {
			owner = cp.SessionID
			break
		}
	}
	e.mu.RUnlock()
	e.MarkAgentEditedForSession(absPath, owner)
}

// IsAgentEdited reports whether absPath has an unreviewed MCP AI edit.
func (e *Engine) IsAgentEdited(absPath string) bool {
	clean := filepath.Clean(absPath)
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.aiEdited[clean] != nil
}

// ClearAgentEdited accepts/dismisses the AI edit review banner for absPath.
func (e *Engine) ClearAgentEdited(absPath string) {
	e.clearAgentFileState(filepath.Clean(absPath))
	e.notifyChange()
}

// RevertAgentEdit restores absPath back to its pre-AI snapshot (preserving any
// unsaved user edits that existed before AI ran, or removing files created by AI)
// and clears the AI badge. Falls back to doc.Original if no snapshot was captured.
func (e *Engine) RevertAgentEdit(absPath string) error {
	clean := filepath.Clean(absPath)
	release, err := e.reserveSourceWrite(clean)
	if err != nil {
		return err
	}
	defer release()
	e.mu.RLock()
	snap := e.aiBaselines[clean]
	e.mu.RUnlock()
	if snap != nil {
		sc := *snap
		if err := e.restoreFileSnapshot(&sc); err != nil {
			return err
		}
		e.notifyChange()
		return nil
	}
	doc, ok := e.verifyCachedDocForPath(clean)
	if !ok || doc == nil {
		return errors.New("document not open")
	}
	origText := doc.Original.String()
	doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: origText})
	e.syncDocToLSP(doc)
	e.ClearAgentEdited(clean)
	return nil
}

// AgentEditedFiles returns all clean absolute paths currently awaiting AI review.
func (e *Engine) AgentEditedFiles() []string {
	return e.agentEditedFiles("")
}

// AgentReviewNavigation limits Next File to independently actionable edits
// while a conversation is open. Shared files are reviewed from the workspace.
func (e *Engine) AgentReviewNavigation(sessionID string) []string {
	if sessionID == "" {
		return nil
	}
	return e.agentEditedFiles(sessionID)
}

func (e *Engine) agentEditedFiles(sessionID string) []string {
	e.mu.RLock()
	out := make([]string, 0, len(e.aiEdited))
	for k, v := range e.aiEdited {
		if v != nil && (sessionID == "" || len(v.sessions) == 1 && v.sessions[0] == sessionID) {
			out = append(out, k)
		}
	}
	e.mu.RUnlock()
	sort.Strings(out)
	return out
}

// AcceptAllAgentEdits marks all pending AI-edited files as accepted.
func (e *Engine) AcceptAllAgentEdits() int {
	e.mu.Lock()
	n := len(e.aiEdited)
	for path := range e.aiEdited {
		if doc := e.docs[path]; doc != nil {
			doc.agentDiff = nil
		}
	}
	e.aiEdited = make(map[string]*agentReview)
	e.aiBaselines = make(map[string]*FileSnapshot)
	e.mu.Unlock()
	if n > 0 {
		e.scheduleCheckpointSave()
		e.notifyChange()
	}
	return n
}

// RevertAllAgentEdits restores every open AI-edited buffer back to its Original baseline.
func (e *Engine) RevertAllAgentEdits() (int, error) {
	files := e.AgentEditedFiles()
	reverted := 0
	var lastErr error
	for _, abs := range files {
		if err := e.RevertAgentEdit(abs); err != nil {
			lastErr = err
			if !errors.Is(err, ErrEditorFileOwned) {
				e.ClearAgentEdited(abs)
			}
		} else {
			reverted++
		}
	}
	return reverted, lastErr
}

// AgentEditedLineRanges computes exact contiguous 0-based line spans in doc.Buffer
// that were inserted or modified relative to the pre-AI snapshot baseline (falling
// back to doc.Original when no snapshot exists), so user's own unsaved edits are
// never confused with AI changes.
func (e *Engine) AgentEditedLineRanges(absPath string) [][2]int {
	d := e.agentFileDiff(absPath, false)
	if d == nil {
		return nil
	}
	return slices.Clone(d.ranges)
}

func diffChangedNewLineSpans(oldLines, newLines []string) [][2]int {
	return agentHunkRanges(computeAgentLineHunks(oldLines, newLines))
}

func agentHunkRanges(hunks []AgentHunk) [][2]int {
	var spans [][2]int
	for _, h := range hunks {
		if h.NewCount > 0 {
			spans = append(spans, [2]int{h.NewStart, h.NewStart + h.NewCount - 1})
		}
	}
	return spans
}
