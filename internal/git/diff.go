package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// WordSpan marks a sub-range within a line that changed (word/char level diff).
type WordSpan struct {
	Text    string
	Changed bool
}

// DiffLine is one line on either the left (old) or right (new) side of a hunk.
type DiffLine struct {
	Num     int
	Text    string
	Spans   []WordSpan
	Checked bool
}

// DiffHunk is a semantic hunk in Winc's Side-by-Side Bezier Ribbon Diff.
// For line-level operations (StageLines, UnstageLines, RevertLines), selectable
// change line indices within a hunk are ordered as:
//   - [0 .. len(LeftLines)-1]: deleted ("-") lines in LeftLines
//   - [len(LeftLines) .. len(LeftLines)+len(RightLines)-1]: added ("+") lines in RightLines
type DiffHunk struct {
	ID                int
	Kind              string // "mod" (Blue), "add" (Green), "del" (Gray)
	OldStart          int
	OldCount          int
	NewStart          int
	NewCount          int
	Header            string
	CtxBefore         []DiffLine
	LeftLines         []DiffLine
	RightLines        []DiffLine
	CtxAfter          []DiffLine
	Checked           bool
	Reverted          bool
	LeftNoNewline     bool
	RightNoNewline    bool
	CtxAfterNoNewline bool
}

// FileDiffResult holds parsed hunks and +/- summary for one file.
type FileDiffResult struct {
	RelPath string
	OldPath string // Non-empty for renamed files
	Status  string // "M", "A", "D", "R", "U"
	Staged  bool
	Binary  bool
	Added   int
	Deleted int
	Hunks   []DiffHunk
}

// FileDiffData is an alias for FileDiffResult used in multi-file diff APIs.
type FileDiffData = FileDiffResult

// LineStat holds added/deleted line counts for a single changed file.
type LineStat struct {
	Added   int
	Deleted int
	Binary  bool
}

// DiffOptions configures diff generation behavior.
type DiffOptions struct {
	IgnoreWhitespace bool // Passes -w (--ignore-all-space)
	ContextLines     int  // Number of unified context lines (default 3)
}

const (
	maxUntrackedStatFiles = 200
	maxUntrackedStatBytes = 1 << 20 // 1 MiB
	maxUntrackedDiffBytes = 512 << 10
)

// NumStat returns per-file added/deleted line counts for staged (index vs HEAD)
// and unstaged (working tree vs index, plus capped untracked text files) changes.
func (r *Repo) NumStat(ctx context.Context) (staged map[string]LineStat, unstaged map[string]LineStat, err error) {
	if !hasGitRepoOnDisk(r.root) {
		return make(map[string]LineStat), make(map[string]LineStat), nil
	}
	var (
		stagedOut   string
		stagedErr   error
		unstagedOut string
		unstagedErr error
		lsOut       string
		lsErr       error
		wg          sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		stagedOut, stagedErr = r.run(ctx, "--no-optional-locks", "-c", "core.quotepath=false", "diff", "--cached", "--numstat", "-z")
	}()
	go func() {
		defer wg.Done()
		unstagedOut, unstagedErr = r.run(ctx, "--no-optional-locks", "-c", "core.quotepath=false", "diff", "--numstat", "-z")
	}()
	go func() {
		defer wg.Done()
		lsOut, lsErr = r.run(ctx, "--no-optional-locks", "-c", "core.quotepath=false", "ls-files", "--others", "--exclude-standard", "-z")
	}()
	wg.Wait()

	if stagedErr == nil {
		staged = parseNumStatZ(stagedOut)
	} else {
		staged = make(map[string]LineStat)
		err = stagedErr
	}

	if unstagedErr == nil {
		unstaged = parseNumStatZ(unstagedOut)
	} else {
		unstaged = make(map[string]LineStat)
		if err == nil {
			err = unstagedErr
		}
	}

	// Include untracked files in unstaged stats, capped so large/binary files never stall.
	if lsErr == nil && lsOut != "" {
		count := 0
		for _, raw := range strings.Split(lsOut, "\x00") {
			if raw == "" {
				continue
			}
			if count >= maxUntrackedStatFiles {
				break
			}
			count++
			rel := filepath.ToSlash(raw)
			if _, exists := unstaged[rel]; exists {
				continue
			}
			stat, ok := countUntrackedFileStat(filepath.Join(r.root, filepath.FromSlash(rel)))
			if ok {
				unstaged[rel] = stat
			}
		}
	}

	return staged, unstaged, err
}

func parseNumStatZ(out string) map[string]LineStat {
	res := make(map[string]LineStat)
	if out == "" {
		return res
	}
	tokens := strings.Split(out, "\x00")
	for i := 0; i < len(tokens); {
		tok := tokens[i]
		if tok == "" {
			i++
			continue
		}
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) < 3 {
			i++
			continue
		}
		var st LineStat
		if parts[0] == "-" || parts[1] == "-" {
			st.Binary = true
		} else {
			st.Added, _ = strconv.Atoi(parts[0])
			st.Deleted, _ = strconv.Atoi(parts[1])
		}
		if parts[2] == "" {
			// Rename format with -z: "<add>\t<del>\t\0<old>\0<new>\0"
			if i+2 < len(tokens) {
				rel := filepath.ToSlash(tokens[i+2])
				if rel != "" {
					res[rel] = st
				}
			}
			i += 3
			continue
		}
		res[filepath.ToSlash(parts[2])] = st
		i++
	}
	return res
}

func countUntrackedFileStat(absPath string) (LineStat, bool) {
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() {
		return LineStat{}, false
	}
	if info.Size() == 0 {
		return LineStat{Added: 0}, true
	}
	if info.Size() > maxUntrackedStatBytes {
		return LineStat{Binary: true}, true
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return LineStat{}, false
	}
	if isBinaryData(data) {
		return LineStat{Binary: true}, true
	}
	lines := bytes.Count(data, []byte{'\n'})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		lines++
	}
	return LineStat{Added: lines}, true
}

func isBinaryData(data []byte) bool {
	sample := data
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	return bytes.IndexByte(sample, 0) >= 0
}

// FileDiff runs `git diff -U3` (against HEAD/index) and parses structured hunks
// with inline word-level diff spans for Winc's Bezier Ribbon Diff view.
func (r *Repo) FileDiff(ctx context.Context, relPath string, staged bool) (*FileDiffResult, error) {
	return r.FileDiffWithOptions(ctx, relPath, staged, DiffOptions{})
}

// FileDiffWithOptions runs `git diff` for a single file with configurable options
// such as whitespace-ignore (`-w`) and custom context line count.
func (r *Repo) FileDiffWithOptions(ctx context.Context, relPath string, staged bool, opts DiffOptions) (*FileDiffResult, error) {
	rel := filepath.ToSlash(relPath)
	ctxLines := opts.ContextLines
	if ctxLines <= 0 {
		ctxLines = 3
	}
	args := []string{"--no-optional-locks", "-c", "core.quotepath=false", "diff", fmt.Sprintf("-U%d", ctxLines), "--no-color"}
	if opts.IgnoreWhitespace {
		args = append(args, "-w")
	}
	if staged {
		args = append(args, "--cached")
	}
	args = append(args, "--", literalPathspec(rel))
	out, err := r.run(ctx, args...)
	if err != nil {
		return nil, err
	}

	// If untracked file has no git diff output, synthesize an all-added hunk.
	if strings.TrimSpace(out) == "" && !staged {
		if ls, _ := r.run(ctx, "ls-files", "--", literalPathspec(rel)); strings.TrimSpace(ls) == "" {
			if synth, ok := r.synthesizeUntrackedDiff(rel); ok {
				return &synth, nil
			}
		}
		return &FileDiffResult{RelPath: rel, Staged: staged}, nil
	}

	files := parseMultiFileDiff(out, staged)
	if len(files) > 0 {
		res := files[0]
		if res.RelPath == "" {
			res.RelPath = rel
		}
		return &res, nil
	}

	res := &FileDiffResult{RelPath: rel, Staged: staged}
	hunks := parseUnifiedDiff(out)
	for i := range hunks {
		res.Added += len(hunks[i].RightLines)
		res.Deleted += len(hunks[i].LeftLines)
	}
	res.Hunks = hunks
	return res, nil
}

// RawDiff returns the raw unified Git diff text for staged or unstaged working-tree
// changes (falling back to short status + untracked file summaries when untracked
// files are the only working-tree changes), useful for AI Commit Message generation.
func (r *Repo) RawDiff(ctx context.Context, staged bool) (string, error) {
	args := []string{"--no-optional-locks", "-c", "core.quotepath=false", "diff", "-U3", "--no-color"}
	if staged {
		args = append(args, "--cached")
	}
	out, err := r.run(ctx, args...)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(out) != "" || staged {
		return out, nil
	}
	// Include untracked files when unstaged diff is empty.
	lsOut, lErr := r.run(ctx, "-c", "core.quotepath=false", "ls-files", "--others", "--exclude-standard", "-z")
	if lErr != nil || lsOut == "" {
		return out, nil
	}
	var sb strings.Builder
	count := 0
	for _, raw := range strings.Split(lsOut, "\x00") {
		if raw == "" {
			continue
		}
		if count >= 12 || sb.Len() > 10*1024 {
			break
		}
		count++
		rel := filepath.ToSlash(raw)
		fmt.Fprintf(&sb, "diff --git a/%s b/%s\nnew file\n--- /dev/null\n+++ b/%s\n", rel, rel, rel)
		if abs, pErr := safeRepoFilePath(r.root, rel); pErr == nil {
			if f, oErr := os.Open(abs); oErr == nil {
				buf := make([]byte, 8192)
				n, _ := f.Read(buf)
				_ = f.Close()
				chunk := buf[:n]
				if isBinaryData(chunk) {
					sb.WriteString("Binary files /dev/null and b/" + rel + " differ\n")
				} else {
					preview := string(chunk)
					if runes := []rune(preview); len(runes) > 1500 {
						preview = string(runes[:1500]) + "\n..."
					}
					for _, ln := range strings.Split(preview, "\n") {
						sb.WriteString("+" + ln + "\n")
					}
				}
			}
		}
	}
	return sb.String(), nil
}

// AllChangesDiff returns parsed per-file diffs for all staged or unstaged changes
// (including untracked files when staged == false), suitable for unified multi-file diff tabs.
func (r *Repo) AllChangesDiff(ctx context.Context, staged bool, ignoreWS bool) ([]FileDiffData, error) {
	args := []string{"--no-optional-locks", "-c", "core.quotepath=false", "diff", "-U3", "--no-color"}
	if ignoreWS {
		args = append(args, "-w")
	}
	if staged {
		args = append(args, "--cached")
	}
	out, err := r.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	files := parseMultiFileDiff(out, staged)

	if !staged {
		seen := make(map[string]bool, len(files))
		for _, f := range files {
			seen[f.RelPath] = true
		}
		if lsOut, lErr := r.run(ctx, "-c", "core.quotepath=false", "ls-files", "--others", "--exclude-standard", "-z"); lErr == nil && lsOut != "" {
			count := 0
			for _, raw := range strings.Split(lsOut, "\x00") {
				if raw == "" {
					continue
				}
				if count >= maxUntrackedStatFiles {
					break
				}
				count++
				rel := filepath.ToSlash(raw)
				if seen[rel] {
					continue
				}
				if synth, ok := r.synthesizeUntrackedDiff(rel); ok {
					files = append(files, synth)
				}
			}
		}
	}
	return files, nil
}

// StashDiff returns the raw unified diff and parsed per-file diffs for a stash ref
// (defaults to "stash@{0}" if stashRef is empty), including untracked files in the stash.
func (r *Repo) StashDiff(ctx context.Context, stashRef string) (string, []FileDiffData, error) {
	ref := strings.TrimSpace(stashRef)
	if ref == "" {
		ref = "stash@{0}"
	}
	out, err := r.run(ctx, "-c", "core.quotepath=false", "stash", "show", "-p", "--include-untracked", "--no-color", ref)
	if err != nil {
		// Fallback without --include-untracked if git rejects it for a stash without 3rd parent.
		out2, err2 := r.run(ctx, "-c", "core.quotepath=false", "stash", "show", "-p", "--no-color", ref)
		if err2 != nil {
			return "", nil, err
		}
		out = out2
	}
	return out, parseMultiFileDiff(out, false), nil
}

// CompareRefsDiff returns parsed per-file diffs comparing baseRef to targetRef
// (`git diff baseRef..targetRef`), used for IDEA-style "Compare with Current".
func (r *Repo) CompareRefsDiff(ctx context.Context, baseRef, targetRef string, ignoreWS bool) ([]FileDiffData, error) {
	baseRef = strings.TrimSpace(baseRef)
	targetRef = strings.TrimSpace(targetRef)
	if baseRef == "" || targetRef == "" {
		return nil, fmt.Errorf("both base and target refs are required")
	}
	args := []string{"-c", "core.quotepath=false", "diff", "-U3", "--no-color"}
	if ignoreWS {
		args = append(args, "-w")
	}
	args = append(args, baseRef+".."+targetRef, "--")
	out, err := r.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	return parseMultiFileDiff(out, false), nil
}

// CommitFileDiff returns the parsed diff of a single file within a historical commit
// (compared against its first parent, or the empty tree for root commits). Pass oldPath
// when the file was renamed in that commit so git -M detects the rename cleanly.
func (r *Repo) CommitFileDiff(ctx context.Context, sha, relPath, oldPath string, opts DiffOptions) (*FileDiffResult, error) {
	sha = strings.TrimSpace(sha)
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	oldP := filepath.ToSlash(strings.TrimSpace(oldPath))
	if sha == "" || rel == "" {
		return nil, fmt.Errorf("commit SHA and file path are required")
	}
	ctxLines := opts.ContextLines
	if ctxLines <= 0 {
		ctxLines = 3
	}
	args := []string{
		"-c", "core.quotepath=false",
		"show", "-m", "--first-parent", "-M", "-p", "--format=",
		fmt.Sprintf("-U%d", ctxLines), "--no-color",
	}
	if opts.IgnoreWhitespace {
		args = append(args, "-w")
	}
	args = append(args, sha, "--", literalPathspec(rel))
	if oldP != "" && oldP != rel {
		args = append(args, literalPathspec(oldP))
	}
	out, err := r.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	files := parseMultiFileDiff(out, false)
	for i := range files {
		if files[i].RelPath == rel {
			res := files[i]
			if res.OldPath == "" && oldP != "" && oldP != rel {
				res.OldPath = oldP
			}
			return &res, nil
		}
	}
	if len(files) > 0 {
		res := files[0]
		if res.RelPath == "" {
			res.RelPath = rel
		}
		if res.OldPath == "" && oldP != "" && oldP != rel {
			res.OldPath = oldP
		}
		return &res, nil
	}
	st := "M"
	if oldP != "" && oldP != rel {
		st = "R"
	}
	return &FileDiffResult{RelPath: rel, OldPath: oldP, Status: st}, nil
}

// CommitDiff returns parsed per-file diffs for every changed file in a historical commit
// (compared against its first parent, or the empty tree for root commits).
func (r *Repo) CommitDiff(ctx context.Context, sha string, ignoreWS bool) ([]FileDiffData, error) {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return nil, fmt.Errorf("commit SHA is required")
	}
	args := []string{
		"-c", "core.quotepath=false",
		"show", "-m", "--first-parent", "-M", "-p", "--format=",
		"-U3", "--no-color",
	}
	if ignoreWS {
		args = append(args, "-w")
	}
	args = append(args, sha)
	out, err := r.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	return parseMultiFileDiff(out, false), nil
}

func (r *Repo) synthesizeUntrackedDiff(rel string) (FileDiffResult, bool) {
	abs := filepath.Join(r.root, filepath.FromSlash(rel))
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		return FileDiffResult{}, false
	}
	res := FileDiffResult{RelPath: rel, Status: "U", Staged: false}
	if info.Size() == 0 {
		return res, true
	}
	if info.Size() > maxUntrackedDiffBytes {
		res.Binary = true
		return res, true
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return FileDiffResult{}, false
	}
	if isBinaryData(data) {
		res.Binary = true
		return res, true
	}
	noNewline := len(data) > 0 && data[len(data)-1] != '\n'
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	h := DiffHunk{
		ID:             0,
		Kind:           "add",
		OldStart:       1,
		OldCount:       0,
		NewStart:       1,
		NewCount:       len(lines),
		Checked:        true,
		RightNoNewline: noNewline,
	}
	for i, l := range lines {
		h.RightLines = append(h.RightLines, DiffLine{
			Num:     i + 1,
			Text:    l,
			Spans:   []WordSpan{{Text: l, Changed: true}},
			Checked: true,
		})
	}
	res.Added = len(lines)
	res.Hunks = []DiffHunk{h}
	return res, true
}

// ErrSnapshotUnsupported reports a path CaptureFileState cannot snapshot
// faithfully (a directory, socket, device, unmerged entry, ...). Callers must
// not offer undo for operations on such paths.
var ErrSnapshotUnsupported = errors.New("path cannot be snapshotted for undo")

// literalPathspec makes git match rel exactly, so names such as "a[1].go"
// never act as glob or magic pathspecs that also hit "a1.go".
func literalPathspec(rel string) string {
	return ":(literal)" + rel
}

func cleanSnapshotRel(relPath string) string {
	return filepath.ToSlash(strings.TrimPrefix(filepath.Clean(relPath), "./"))
}

// FileStateSnapshot captures the exact working-tree bytes and Git index blob
// entry for a single repository-relative file so any Diff hunk/line/file action
// (revert, stage, unstage) can be undone and redone losslessly.
type FileStateSnapshot struct {
	RelPath    string
	WorkExists bool
	WorkBytes  []byte
	WorkMode   os.FileMode
	// WorkSymlink marks a symbolic link; LinkTarget then holds its target and
	// WorkBytes/WorkMode are unused.
	WorkSymlink bool
	LinkTarget  string
	InIndex     bool
	IndexMode   string
	IndexHash   string
}

// WorkEqual reports whether both snapshots hold the same working-tree state.
func (s FileStateSnapshot) WorkEqual(o FileStateSnapshot) bool {
	if s.RelPath != o.RelPath || s.WorkExists != o.WorkExists {
		return false
	}
	if !s.WorkExists {
		return true
	}
	if s.WorkSymlink || o.WorkSymlink {
		return s.WorkSymlink == o.WorkSymlink && s.LinkTarget == o.LinkTarget
	}
	return s.WorkMode == o.WorkMode && bytes.Equal(s.WorkBytes, o.WorkBytes)
}

// IndexEqual reports whether both snapshots hold the same stage-0 index entry.
func (s FileStateSnapshot) IndexEqual(o FileStateSnapshot) bool {
	if s.RelPath != o.RelPath || s.InIndex != o.InIndex {
		return false
	}
	return !s.InIndex || (s.IndexMode == o.IndexMode && s.IndexHash == o.IndexHash)
}

// Equal reports whether both snapshots describe the same worktree and index state.
func (s FileStateSnapshot) Equal(o FileStateSnapshot) bool {
	return s.WorkEqual(o) && s.IndexEqual(o)
}

// CaptureFileState snapshots both the working-tree content and the Git index
// entry for relPath without modifying repository state. It returns an error
// wrapping ErrSnapshotUnsupported for anything it cannot restore faithfully.
func (r *Repo) CaptureFileState(ctx context.Context, relPath string) (FileStateSnapshot, error) {
	rel := cleanSnapshotRel(relPath)
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return FileStateSnapshot{}, fmt.Errorf("%w: invalid path %q", ErrSnapshotUnsupported, relPath)
	}
	work, err := r.captureWorkTree(rel)
	if err != nil {
		return work, err
	}
	return r.captureIndexEntry(ctx, work)
}

func (r *Repo) captureWorkTree(rel string) (FileStateSnapshot, error) {
	snap := FileStateSnapshot{RelPath: rel, WorkMode: 0o644}
	abs := filepath.Join(r.root, filepath.FromSlash(rel))
	info, err := os.Lstat(abs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return snap, nil
	case err != nil:
		return snap, err
	case info.Mode()&os.ModeSymlink != 0:
		target, lErr := os.Readlink(abs)
		if lErr != nil {
			return snap, lErr
		}
		snap.WorkExists, snap.WorkSymlink, snap.LinkTarget = true, true, target
		return snap, nil
	case !info.Mode().IsRegular():
		return snap, fmt.Errorf("%w: %s is not a regular file (%v)", ErrSnapshotUnsupported, rel, info.Mode().Type())
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return snap, err
	}
	snap.WorkExists, snap.WorkBytes = true, data
	if perm := info.Mode().Perm(); perm != 0 {
		snap.WorkMode = perm
	}
	return snap, nil
}

// captureIndexEntry records the stage-0 entry of snap.RelPath. Unmerged entries
// and directories in the index cannot be restored by a single cacheinfo, so
// they are rejected.
func (r *Repo) captureIndexEntry(ctx context.Context, snap FileStateSnapshot) (FileStateSnapshot, error) {
	rel := snap.RelPath
	out, err := r.run(ctx, "ls-files", "--stage", "-z", "--", literalPathspec(rel))
	if err != nil {
		return snap, fmt.Errorf("read index entry for %s: %w", rel, err)
	}
	for _, rec := range strings.Split(out, "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if path != rel {
			return snap, fmt.Errorf("%w: %s is a directory in the index", ErrSnapshotUnsupported, rel)
		}
		if len(fields) < 3 || fields[2] != "0" {
			return snap, fmt.Errorf("%w: %s has unmerged index entries", ErrSnapshotUnsupported, rel)
		}
		snap.InIndex, snap.IndexMode, snap.IndexHash = true, fields[0], fields[1]
	}
	return snap, nil
}

// RestoreFileState restores both the Git index blob and working-tree bytes from
// a snapshot captured by CaptureFileState.
func (r *Repo) RestoreFileState(ctx context.Context, snap FileStateSnapshot) error {
	if err := r.RestoreIndexState(ctx, snap); err != nil {
		return err
	}
	return r.restoreWorkTree(snap)
}

// RestoreIndexState restores only the Git index entry recorded in snap and
// never touches the working tree (used to undo/redo stage and unstage).
func (r *Repo) RestoreIndexState(ctx context.Context, snap FileStateSnapshot) error {
	rel := cleanSnapshotRel(snap.RelPath)
	if rel == "" || rel == "." {
		return errors.New("empty relPath in file state snapshot")
	}
	if snap.InIndex && snap.IndexMode != "" && snap.IndexHash != "" {
		// --cacheinfo takes a plain path, not a pathspec.
		if _, err := r.run(ctx, "update-index", "--add", "--cacheinfo", snap.IndexMode, snap.IndexHash, rel); err != nil {
			return fmt.Errorf("restore index for %s: %w", rel, err)
		}
		return nil
	}
	if _, err := r.run(ctx, "rm", "--cached", "--force", "--ignore-unmatch", "--quiet", "--", literalPathspec(rel)); err != nil {
		return fmt.Errorf("remove index entry for %s: %w", rel, err)
	}
	return nil
}

// restoreWorkTree writes the snapshot's working-tree state back to disk. It
// never writes through a symlink and never removes a directory.
func (r *Repo) restoreWorkTree(snap FileStateSnapshot) error {
	rel := cleanSnapshotRel(snap.RelPath)
	abs := filepath.Join(r.root, filepath.FromSlash(rel))
	cur, statErr := os.Lstat(abs)
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return statErr
	}
	if exists && cur.IsDir() {
		return fmt.Errorf("cannot restore %s: it is now a directory", rel)
	}
	if !snap.WorkExists {
		if !exists {
			return nil
		}
		return os.Remove(abs)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	if exists && (snap.WorkSymlink || cur.Mode()&os.ModeSymlink != 0) {
		if err := os.Remove(abs); err != nil {
			return err
		}
	}
	if snap.WorkSymlink {
		return os.Symlink(snap.LinkTarget, abs)
	}
	mode := snap.WorkMode
	if mode == 0 {
		mode = 0o644
	}
	if err := os.WriteFile(abs, snap.WorkBytes, mode); err != nil {
		return err
	}
	// WriteFile keeps the permissions of an existing file; restore them explicitly.
	return os.Chmod(abs, mode)
}

// StageFileExact stages relPath, matching it literally (never as a glob).
func (r *Repo) StageFileExact(ctx context.Context, relPath string) error {
	_, err := r.run(ctx, "add", "--", literalPathspec(filepath.ToSlash(relPath)))
	return err
}

// UnstageFileExact resets relPath in the index to HEAD, matching it literally.
func (r *Repo) UnstageFileExact(ctx context.Context, relPath string) error {
	_, err := r.run(ctx, "reset", "HEAD", "--", literalPathspec(filepath.ToSlash(relPath)))
	return err
}

// DiscardFileExact restores a tracked file from the index, or cleans an
// untracked file/directory, matching relPath literally (never as a glob).
func (r *Repo) DiscardFileExact(ctx context.Context, relPath string) error {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(relPath)))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(relPath) {
		return fmt.Errorf("refusing to discard unsafe path %q", relPath)
	}
	spec := literalPathspec(clean)
	if ls, err := r.run(ctx, "ls-files", "--error-unmatch", "--", spec); err != nil || strings.TrimSpace(ls) == "" {
		_, cErr := r.run(ctx, "clean", "-fd", "--", spec)
		return cErr
	}
	_, err := r.run(ctx, "checkout", "--", spec)
	return err
}

// DiscardFilesExact discards multiple paths in batched git invocations instead
// of spawning ls-files + checkout/clean per file. Every path is validated and
// passed as a literal pathspec so glob-like names never match sibling files.
func (r *Repo) DiscardFilesExact(ctx context.Context, relPaths ...string) error {
	if len(relPaths) == 0 {
		return nil
	}
	cleaned := make([]string, 0, len(relPaths))
	seen := make(map[string]struct{}, len(relPaths))
	for _, rp := range relPaths {
		clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(rp)))
		if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(rp) {
			return fmt.Errorf("refusing to discard unsafe path %q", rp)
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		cleaned = append(cleaned, clean)
	}
	if len(cleaned) == 1 {
		return r.DiscardFileExact(ctx, cleaned[0])
	}

	const batchSize = 200
	trackedSet := make(map[string]bool, len(cleaned))
	var trackedAll []string
	for i := 0; i < len(cleaned); i += batchSize {
		end := i + batchSize
		if end > len(cleaned) {
			end = len(cleaned)
		}
		args := make([]string, 0, 3+(end-i))
		args = append(args, "-c", "core.quotepath=false", "ls-files", "-z", "--")
		for _, p := range cleaned[i:end] {
			args = append(args, literalPathspec(p))
		}
		out, err := r.run(ctx, args...)
		if err != nil {
			// Fall back to per-file discard if batched ls-files unexpectedly fails.
			for _, p := range cleaned {
				if dErr := r.DiscardFileExact(ctx, p); dErr != nil {
					return dErr
				}
			}
			return nil
		}
		for _, raw := range strings.Split(out, "\x00") {
			if raw == "" {
				continue
			}
			sl := filepath.ToSlash(raw)
			trackedSet[sl] = true
			trackedAll = append(trackedAll, sl)
		}
	}

	var tracked, untracked []string
	for _, p := range cleaned {
		isTracked := trackedSet[p]
		if !isTracked {
			prefix := p + "/"
			for _, tp := range trackedAll {
				if strings.HasPrefix(tp, prefix) {
					isTracked = true
					break
				}
			}
		}
		if isTracked {
			tracked = append(tracked, p)
		} else {
			untracked = append(untracked, p)
		}
	}

	for i := 0; i < len(tracked); i += batchSize {
		end := i + batchSize
		if end > len(tracked) {
			end = len(tracked)
		}
		args := make([]string, 0, 2+(end-i))
		args = append(args, "checkout", "--")
		for _, p := range tracked[i:end] {
			args = append(args, literalPathspec(p))
		}
		if _, err := r.run(ctx, args...); err != nil {
			return err
		}
	}
	for i := 0; i < len(untracked); i += batchSize {
		end := i + batchSize
		if end > len(untracked) {
			end = len(untracked)
		}
		args := make([]string, 0, 3+(end-i))
		args = append(args, "clean", "-fd", "--")
		for _, p := range untracked[i:end] {
			args = append(args, literalPathspec(p))
		}
		if _, err := r.run(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

// ShowHEADFile reads the file content from HEAD.
func (r *Repo) ShowHEADFile(ctx context.Context, relPath string) (string, error) {
	return r.ShowFileAtRef(ctx, "HEAD", relPath)
}

// ShowIndexFile reads the staged (index) blob for relPath (`git show :<rel>`).
// For unstaged working-tree diffs this matches the exact left-hand base of `git diff`.
func (r *Repo) ShowIndexFile(ctx context.Context, relPath string) (string, error) {
	rel := filepath.ToSlash(strings.TrimPrefix(filepath.Clean(relPath), "./"))
	if rel == "" || rel == "." {
		return "", fmt.Errorf("file path is required")
	}
	return r.run(ctx, "show", ":"+rel)
}

// ShowFileAtRef reads the file content at a specific Git ref/commit (e.g. "HEAD", "<sha>", "<parent>").
func (r *Repo) ShowFileAtRef(ctx context.Context, ref, relPath string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("git ref is required")
	}
	rel := filepath.ToSlash(strings.TrimPrefix(filepath.Clean(relPath), "./"))
	if rel == "" || rel == "." {
		return "", fmt.Errorf("file path is required")
	}
	return r.run(ctx, "show", ref+":"+rel)
}

// RevertHunk restores a single DiffHunk in the working tree by reverse-applying a unified patch.
func (r *Repo) RevertHunk(ctx context.Context, relPath string, h DiffHunk) error {
	sel := allHunkLineIndices(h)
	patch, err := buildReversePartialPatch(filepath.ToSlash(relPath), h, sel)
	if err != nil {
		return err
	}
	_, err = r.runWithStdin(ctx, patch, "apply", "-R", "--unidiff-zero", "-")
	return err
}

// StageHunk stages the checked lines of a DiffHunk into the Git index.
func (r *Repo) StageHunk(ctx context.Context, relPath string, h DiffHunk) error {
	var sel []int
	for i, l := range h.LeftLines {
		if l.Checked || !hasAnyCheckedInfo(h) {
			sel = append(sel, i)
		}
	}
	for j, l := range h.RightLines {
		if l.Checked || !hasAnyCheckedInfo(h) {
			sel = append(sel, len(h.LeftLines)+j)
		}
	}
	if len(sel) == 0 {
		return nil
	}
	rel := filepath.ToSlash(relPath)
	isUntracked := false
	if ls, _ := r.run(ctx, "ls-files", "--", literalPathspec(rel)); strings.TrimSpace(ls) == "" {
		isUntracked = true
	}
	patch, err := buildForwardPartialPatch(rel, h, sel, isUntracked)
	if err != nil {
		return err
	}
	_, err = r.runWithStdin(ctx, patch, "apply", "--cached", "--unidiff-zero", "-")
	return err
}

func hasAnyCheckedInfo(h DiffHunk) bool {
	for _, l := range h.LeftLines {
		if l.Checked {
			return true
		}
	}
	for _, l := range h.RightLines {
		if l.Checked {
			return true
		}
	}
	return false
}

// StageLines stages only the selected change lines within hunkIdx of relPath into the Git index.
// Line indices are ordered as [0..len(LeftLines)-1] for "-" lines followed by
// [len(LeftLines)..len(LeftLines)+len(RightLines)-1] for "+" lines.
func (r *Repo) StageLines(ctx context.Context, relPath string, hunkIdx int, selectedLineIdxs []int) error {
	rel := filepath.ToSlash(relPath)
	diff, err := r.FileDiff(ctx, rel, false)
	if err != nil {
		return err
	}
	if hunkIdx < 0 || hunkIdx >= len(diff.Hunks) {
		return fmt.Errorf("hunk index %d out of range (0..%d)", hunkIdx, len(diff.Hunks)-1)
	}
	h := diff.Hunks[hunkIdx]
	selSet := normalizeSelectedIndices(h, selectedLineIdxs)
	if len(selSet) == 0 {
		return fmt.Errorf("no valid lines selected in hunk %d", hunkIdx)
	}

	// If staging the entire deletion of a deleted file, stage the removal directly.
	if diff.Status == "D" && len(diff.Hunks) == 1 && len(selSet) == len(h.LeftLines) && len(h.RightLines) == 0 {
		return r.StageFileExact(ctx, rel)
	}

	patch, err := buildForwardPartialPatchFromSet(rel, h, selSet, diff.Status == "U")
	if err != nil {
		return err
	}
	_, err = r.runWithStdin(ctx, patch, "apply", "--cached", "--unidiff-zero", "-")
	return err
}

// UnstageHunk removes all changes in hunkIdx of relPath from the Git index while
// keeping the working tree untouched.
func (r *Repo) UnstageHunk(ctx context.Context, relPath string, hunkIdx int) error {
	rel := filepath.ToSlash(relPath)
	diff, err := r.FileDiff(ctx, rel, true)
	if err != nil {
		return err
	}
	if hunkIdx < 0 || hunkIdx >= len(diff.Hunks) {
		return fmt.Errorf("hunk index %d out of range (0..%d)", hunkIdx, len(diff.Hunks)-1)
	}
	return r.UnstageLines(ctx, rel, hunkIdx, allHunkLineIndices(diff.Hunks[hunkIdx]))
}

// UnstageLines removes only the selected staged lines in hunkIdx of relPath from the Git index.
func (r *Repo) UnstageLines(ctx context.Context, relPath string, hunkIdx int, selectedLineIdxs []int) error {
	rel := filepath.ToSlash(relPath)
	diff, err := r.FileDiff(ctx, rel, true)
	if err != nil {
		return err
	}
	if hunkIdx < 0 || hunkIdx >= len(diff.Hunks) {
		return fmt.Errorf("hunk index %d out of range (0..%d)", hunkIdx, len(diff.Hunks)-1)
	}
	h := diff.Hunks[hunkIdx]
	selSet := normalizeSelectedIndices(h, selectedLineIdxs)
	if len(selSet) == 0 {
		return fmt.Errorf("no valid lines selected in hunk %d", hunkIdx)
	}

	// If unstaging all lines of a newly-added staged file, remove it from the index.
	if diff.Status == "A" && len(diff.Hunks) == 1 && len(h.LeftLines) == 0 && len(selSet) == len(h.RightLines) {
		if _, rmErr := r.run(ctx, "rm", "--cached", "--quiet", "--", literalPathspec(rel)); rmErr == nil {
			return nil
		}
		return r.UnstageFileExact(ctx, rel)
	}
	// If unstaging all lines of a newly-deleted staged file, restore it in the index from HEAD.
	if diff.Status == "D" && len(diff.Hunks) == 1 && len(h.RightLines) == 0 && len(selSet) == len(h.LeftLines) {
		return r.UnstageFileExact(ctx, rel)
	}

	patch, err := buildReversePartialPatchFromSet(rel, h, selSet)
	if err != nil {
		return err
	}
	_, err = r.runWithStdin(ctx, patch, "apply", "--cached", "-R", "--unidiff-zero", "-")
	return err
}

// RevertLines reverts only the selected unstaged lines in hunkIdx of relPath in the working tree.
func (r *Repo) RevertLines(ctx context.Context, relPath string, hunkIdx int, selectedLineIdxs []int) error {
	rel := filepath.ToSlash(relPath)
	diff, err := r.FileDiff(ctx, rel, false)
	if err != nil {
		return err
	}
	if hunkIdx < 0 || hunkIdx >= len(diff.Hunks) {
		return fmt.Errorf("hunk index %d out of range (0..%d)", hunkIdx, len(diff.Hunks)-1)
	}
	h := diff.Hunks[hunkIdx]
	selSet := normalizeSelectedIndices(h, selectedLineIdxs)
	if len(selSet) == 0 {
		return fmt.Errorf("no valid lines selected in hunk %d", hunkIdx)
	}

	// Untracked file: if reverting all lines, remove the file completely.
	if diff.Status == "U" && len(diff.Hunks) == 1 && len(h.LeftLines) == 0 && len(selSet) == len(h.RightLines) {
		return r.DiscardFileExact(ctx, rel)
	}
	// Deleted tracked file: restore all or selected deleted lines to disk.
	if diff.Status == "D" && len(diff.Hunks) == 1 && len(h.RightLines) == 0 {
		if len(selSet) == len(h.LeftLines) {
			return r.DiscardFileExact(ctx, rel)
		}
		var restored []string
		for i, l := range h.LeftLines {
			if selSet[i] {
				restored = append(restored, l.Text)
			}
		}
		abs, err := safeRepoFilePath(r.root, rel)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return err
		}
		content := strings.Join(restored, "\n")
		if len(restored) > 0 && !h.LeftNoNewline {
			content += "\n"
		}
		return os.WriteFile(abs, []byte(content), 0o644)
	}

	patch, err := buildReversePartialPatchFromSet(rel, h, selSet)
	if err != nil {
		return err
	}
	_, err = r.runWithStdin(ctx, patch, "apply", "-R", "--unidiff-zero", "-")
	return err
}

func allHunkLineIndices(h DiffHunk) []int {
	total := len(h.LeftLines) + len(h.RightLines)
	out := make([]int, total)
	for i := range out {
		out[i] = i
	}
	return out
}

func normalizeSelectedIndices(h DiffHunk, idxs []int) map[int]bool {
	total := len(h.LeftLines) + len(h.RightLines)
	sel := make(map[int]bool, len(idxs))
	for _, idx := range idxs {
		if idx >= 0 && idx < total {
			sel[idx] = true
		}
	}
	return sel
}

func buildForwardPartialPatch(relPath string, h DiffHunk, selectedIdxs []int, newFile bool) (string, error) {
	sel := normalizeSelectedIndices(h, selectedIdxs)
	return buildForwardPartialPatchFromSet(relPath, h, sel, newFile)
}

// buildForwardPartialPatchFromSet constructs a unified patch transforming the OLD side
// into OLD + selected changes (unselected "-" becomes context, unselected "+" is omitted).
func buildForwardPartialPatchFromSet(relPath string, h DiffHunk, sel map[int]bool, newFile bool) (string, error) {
	if len(sel) == 0 {
		return "", fmt.Errorf("no lines selected")
	}
	var body strings.Builder
	oldCount := 0
	newCount := 0

	anyRightSel := false
	for j := range h.RightLines {
		if sel[len(h.LeftLines)+j] {
			anyRightSel = true
			break
		}
	}

	for _, cl := range h.CtxBefore {
		body.WriteString(" " + cl.Text + "\n")
		oldCount++
		newCount++
	}
	for i, l := range h.LeftLines {
		isLastLeft := i == len(h.LeftLines)-1
		if sel[i] {
			body.WriteString("-" + l.Text + "\n")
			oldCount++
			if h.LeftNoNewline && isLastLeft {
				body.WriteString("\\ No newline at end of file\n")
			}
		} else if h.LeftNoNewline && isLastLeft && anyRightSel {
			body.WriteString("-" + l.Text + "\n")
			body.WriteString("\\ No newline at end of file\n")
			body.WriteString("+" + l.Text + "\n")
			oldCount++
			newCount++
		} else {
			body.WriteString(" " + l.Text + "\n")
			oldCount++
			newCount++
			if h.LeftNoNewline && isLastLeft {
				body.WriteString("\\ No newline at end of file\n")
			}
		}
	}
	for j, l := range h.RightLines {
		if sel[len(h.LeftLines)+j] {
			body.WriteString("+" + l.Text + "\n")
			newCount++
			if h.RightNoNewline && j == len(h.RightLines)-1 {
				body.WriteString("\\ No newline at end of file\n")
			}
		}
	}
	for i, cl := range h.CtxAfter {
		body.WriteString(" " + cl.Text + "\n")
		oldCount++
		newCount++
		if h.CtxAfterNoNewline && i == len(h.CtxAfter)-1 {
			body.WriteString("\\ No newline at end of file\n")
		}
	}

	if newFile {
		return fmt.Sprintf("diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n%s",
			relPath, relPath, relPath, newCount, body.String()), nil
	}

	baseStart := h.OldStart - len(h.CtxBefore)
	if baseStart < 1 {
		baseStart = 1
	}
	oldStart := baseStart
	newStart := baseStart
	if oldCount == 0 {
		oldStart = baseStart - 1
		if oldStart < 0 {
			oldStart = 0
		}
	}
	if newCount == 0 {
		newStart = baseStart - 1
		if newStart < 0 {
			newStart = 0
		}
	}
	return fmt.Sprintf("--- a/%s\n+++ b/%s\n@@ -%d,%d +%d,%d @@\n%s",
		relPath, relPath, oldStart, oldCount, newStart, newCount, body.String()), nil
}

func buildReversePartialPatch(relPath string, h DiffHunk, selectedIdxs []int) (string, error) {
	sel := normalizeSelectedIndices(h, selectedIdxs)
	return buildReversePartialPatchFromSet(relPath, h, sel)
}

// buildReversePartialPatchFromSet constructs a unified patch intended for `git apply -R`
// against the NEW side (unselected "-" is omitted, selected "-" is emitted as "-",
// selected "+" is emitted as "+", unselected "+" becomes context " ").
func buildReversePartialPatchFromSet(relPath string, h DiffHunk, sel map[int]bool) (string, error) {
	if len(sel) == 0 {
		return "", fmt.Errorf("no lines selected")
	}
	var body strings.Builder
	oldCount := 0
	newCount := 0

	for _, cl := range h.CtxBefore {
		body.WriteString(" " + cl.Text + "\n")
		oldCount++
		newCount++
	}
	for i, l := range h.LeftLines {
		if sel[i] {
			body.WriteString("-" + l.Text + "\n")
			oldCount++
			if h.LeftNoNewline && i == len(h.LeftLines)-1 {
				body.WriteString("\\ No newline at end of file\n")
			}
		}
	}
	for j, l := range h.RightLines {
		if sel[len(h.LeftLines)+j] {
			body.WriteString("+" + l.Text + "\n")
			newCount++
		} else {
			body.WriteString(" " + l.Text + "\n")
			oldCount++
			newCount++
		}
		if h.RightNoNewline && j == len(h.RightLines)-1 {
			body.WriteString("\\ No newline at end of file\n")
		}
	}
	for i, cl := range h.CtxAfter {
		body.WriteString(" " + cl.Text + "\n")
		oldCount++
		newCount++
		if h.CtxAfterNoNewline && i == len(h.CtxAfter)-1 {
			body.WriteString("\\ No newline at end of file\n")
		}
	}

	targetStart := h.NewStart - len(h.CtxBefore)
	if targetStart < 1 {
		targetStart = 1
	}
	oldStart := targetStart
	newStart := targetStart
	if oldCount == 0 {
		oldStart = targetStart - 1
		if oldStart < 0 {
			oldStart = 0
		}
	}
	if newCount == 0 {
		newStart = targetStart - 1
		if newStart < 0 {
			newStart = 0
		}
	}
	return fmt.Sprintf("--- a/%s\n+++ b/%s\n@@ -%d,%d +%d,%d @@\n%s",
		relPath, relPath, oldStart, oldCount, newStart, newCount, body.String()), nil
}

func parseMultiFileDiff(diffText string, staged bool) []FileDiffResult {
	if strings.TrimSpace(diffText) == "" {
		return nil
	}
	lines := strings.Split(diffText, "\n")
	var sections [][]string
	var cur []string
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			if len(cur) > 0 {
				sections = append(sections, cur)
			}
			cur = []string{line}
			continue
		}
		if len(cur) > 0 {
			cur = append(cur, line)
		}
	}
	if len(cur) > 0 {
		sections = append(sections, cur)
	}

	results := make([]FileDiffResult, 0, len(sections))
	for _, sec := range sections {
		res := parseSingleFileDiffSection(sec, staged)
		if res.RelPath != "" {
			results = append(results, res)
		}
	}
	return results
}

func parseSingleFileDiffSection(sec []string, staged bool) FileDiffResult {
	res := FileDiffResult{
		Status: "M",
		Staged: staged,
	}
	var oldPath, newPath string
	var renameFrom, renameTo string
	var headerOld, headerNew string

	if len(sec) > 0 && strings.HasPrefix(sec[0], "diff --git ") {
		headerOld, headerNew = parseDiffGitHeaderPaths(sec[0])
	}

	for _, line := range sec {
		switch {
		case strings.HasPrefix(line, "new file mode "):
			res.Status = "A"
		case strings.HasPrefix(line, "deleted file mode "):
			res.Status = "D"
		case strings.HasPrefix(line, "rename from "):
			renameFrom = cleanDiffPath(strings.TrimPrefix(line, "rename from "))
			res.Status = "R"
		case strings.HasPrefix(line, "rename to "):
			renameTo = cleanDiffPath(strings.TrimPrefix(line, "rename to "))
			res.Status = "R"
		case strings.HasPrefix(line, "--- "):
			p := strings.TrimPrefix(line, "--- ")
			if p != "/dev/null" {
				oldPath = cleanDiffPath(strings.TrimPrefix(p, "a/"))
			}
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimPrefix(line, "+++ ")
			if p != "/dev/null" {
				newPath = cleanDiffPath(strings.TrimPrefix(p, "b/"))
			}
		case strings.HasPrefix(line, "Binary files ") || strings.HasPrefix(line, "GIT binary patch"):
			res.Binary = true
		case strings.HasPrefix(line, "@@ "):
			// Stop scanning file headers once hunks begin.
			goto parseHunks
		}
	}

parseHunks:
	switch {
	case renameTo != "":
		res.RelPath = renameTo
		res.OldPath = renameFrom
	case newPath != "":
		res.RelPath = newPath
		if oldPath != "" && oldPath != newPath {
			res.OldPath = oldPath
		}
	case oldPath != "":
		res.RelPath = oldPath
	case headerNew != "":
		res.RelPath = headerNew
		if headerOld != "" && headerOld != headerNew {
			res.OldPath = headerOld
		}
	default:
		res.RelPath = headerOld
	}

	if !res.Binary {
		hunks := parseUnifiedDiffLines(sec)
		for i := range hunks {
			res.Added += len(hunks[i].RightLines)
			res.Deleted += len(hunks[i].LeftLines)
		}
		res.Hunks = hunks
	}
	return res
}

func parseDiffGitHeaderPaths(line string) (oldP, newP string) {
	rest := strings.TrimPrefix(line, "diff --git ")
	// Handle quoted paths like `"a/foo" "b/foo"` or unquoted `a/foo b/foo`.
	if strings.HasPrefix(rest, "\"a/") {
		if idx := strings.Index(rest, "\" \"b/"); idx > 0 {
			oldP = cleanDiffPath(strings.TrimPrefix(rest[1:idx], "a/"))
			newP = cleanDiffPath(strings.TrimSuffix(rest[idx+5:], "\""))
			return oldP, newP
		}
	}
	if strings.HasPrefix(rest, "a/") {
		body := rest[2:]
		// Fast path for non-renamed files (including paths with spaces): `<p> b/<p>`.
		const sep = " b/"
		if len(body) > len(sep) && (len(body)-len(sep))%2 == 0 {
			half := (len(body) - len(sep)) / 2
			if body[half:half+len(sep)] == sep && body[:half] == body[half+len(sep):] {
				p := cleanDiffPath(body[:half])
				return p, p
			}
		}
		if idx := strings.Index(body, sep); idx >= 0 {
			return cleanDiffPath(body[:idx]), cleanDiffPath(body[idx+len(sep):])
		}
	}
	return "", ""
}

func cleanDiffPath(p string) string {
	p = strings.TrimSpace(p)
	if len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"' {
		if uq, err := strconv.Unquote(p); err == nil {
			p = uq
		}
	}
	return filepath.ToSlash(p)
}

func parseUnifiedDiff(diffText string) []DiffHunk {
	return parseUnifiedDiffLines(strings.Split(diffText, "\n"))
}

func parseUnifiedDiffLines(rawLines []string) []DiffHunk {
	var hunks []DiffHunk
	id := 0
	i := 0
	for i < len(rawLines) {
		line := rawLines[i]
		if !strings.HasPrefix(line, "@@ ") {
			i++
			continue
		}
		oldStart, newStart := parseHunkHeader(line)
		i++
		oldNo, newNo := oldStart, newStart

		// Split each @@ block into contiguous change sub-hunks so Winc's Bezier
		// ribbons connect exact Blue/Green/Gray spans cleanly.
		var pendingCtx []DiffLine
		for i < len(rawLines) && !strings.HasPrefix(rawLines[i], "@@ ") && !strings.HasPrefix(rawLines[i], "diff --git ") {
			rl := rawLines[i]
			if rl == "" && i == len(rawLines)-1 {
				i++
				continue
			}
			if strings.HasPrefix(rl, `\ No newline`) {
				if len(hunks) > 0 && len(hunks[len(hunks)-1].CtxAfter) > 0 {
					hunks[len(hunks)-1].CtxAfterNoNewline = true
				}
				i++
				continue
			}
			if strings.HasPrefix(rl, " ") {
				text := rl[1:]
				ctxLine := DiffLine{Num: newNo, Text: text, Spans: []WordSpan{{Text: text}}}
				if len(hunks) > 0 && len(hunks[len(hunks)-1].CtxAfter) < 3 && len(pendingCtx) == 0 {
					hunks[len(hunks)-1].CtxAfter = append(hunks[len(hunks)-1].CtxAfter, ctxLine)
				} else {
					pendingCtx = append(pendingCtx, ctxLine)
				}
				oldNo++
				newNo++
				i++
				continue
			}
			if strings.HasPrefix(rl, "-") || strings.HasPrefix(rl, "+") {
				h := DiffHunk{
					ID:        id,
					OldStart:  oldNo,
					NewStart:  newNo,
					Header:    line,
					CtxBefore: pendingCtx,
					Checked:   true,
				}
				id++
				pendingCtx = nil
				lastSide := byte(0)
				for i < len(rawLines) {
					cl := rawLines[i]
					if strings.HasPrefix(cl, "-") {
						txt := cl[1:]
						h.LeftLines = append(h.LeftLines, DiffLine{Num: oldNo, Text: txt, Checked: true})
						oldNo++
						lastSide = '-'
						i++
						continue
					}
					if strings.HasPrefix(cl, "+") {
						txt := cl[1:]
						h.RightLines = append(h.RightLines, DiffLine{Num: newNo, Text: txt, Checked: true})
						newNo++
						lastSide = '+'
						i++
						continue
					}
					if strings.HasPrefix(cl, `\ No newline`) {
						if lastSide == '-' {
							h.LeftNoNewline = true
						} else if lastSide == '+' {
							h.RightNoNewline = true
						}
						i++
						continue
					}
					break
				}
				h.OldCount = len(h.LeftLines)
				h.NewCount = len(h.RightLines)
				switch {
				case len(h.LeftLines) > 0 && len(h.RightLines) > 0:
					h.Kind = "mod"
				case len(h.RightLines) > 0:
					h.Kind = "add"
				default:
					h.Kind = "del"
				}
				computeHunkWordDiff(&h)
				hunks = append(hunks, h)
				continue
			}
			i++
		}
	}
	return hunks
}

func parseHunkHeader(h string) (oldStart, newStart int) {
	// Format: @@ -138,4 +138,6 @@ optional function context
	// Restrict parsing strictly to the range between the opening and closing "@@"
	// so "-" or "+" tokens inside the trailing function context never corrupt line numbers.
	rangePart := h
	if strings.HasPrefix(rangePart, "@@") {
		rest := rangePart[2:]
		if end := strings.Index(rest, "@@"); end >= 0 {
			rangePart = rest[:end]
		}
	}
	parts := strings.Fields(rangePart)
	for _, p := range parts {
		if strings.HasPrefix(p, "-") {
			s := strings.Split(p[1:], ",")[0]
			oldStart, _ = strconv.Atoi(s)
		} else if strings.HasPrefix(p, "+") {
			s := strings.Split(p[1:], ",")[0]
			newStart, _ = strconv.Atoi(s)
		}
	}
	if oldStart <= 0 {
		oldStart = 1
	}
	if newStart <= 0 {
		newStart = 1
	}
	return oldStart, newStart
}

func computeHunkWordDiff(h *DiffHunk) {
	if h.Kind != "mod" {
		for i := range h.LeftLines {
			h.LeftLines[i].Spans = []WordSpan{{Text: h.LeftLines[i].Text, Changed: true}}
		}
		for i := range h.RightLines {
			h.RightLines[i].Spans = []WordSpan{{Text: h.RightLines[i].Text, Changed: true}}
		}
		return
	}
	pair := min(len(h.LeftLines), len(h.RightLines))
	for i := 0; i < pair; i++ {
		ls, rs := ComputeWordSpans(h.LeftLines[i].Text, h.RightLines[i].Text)
		h.LeftLines[i].Spans = ls
		h.RightLines[i].Spans = rs
	}
	for i := pair; i < len(h.LeftLines); i++ {
		h.LeftLines[i].Spans = []WordSpan{{Text: h.LeftLines[i].Text, Changed: true}}
	}
	for i := pair; i < len(h.RightLines); i++ {
		h.RightLines[i].Spans = []WordSpan{{Text: h.RightLines[i].Text, Changed: true}}
	}
}

// ComputeWordSpans computes inline character/word-level diff spans between a and b
// using common-prefix + common-suffix isolation (fast, zero-flicker, crisp on code).
func ComputeWordSpans(a, b string) (left []WordSpan, right []WordSpan) {
	if a == b {
		return []WordSpan{{Text: a}}, []WordSpan{{Text: b}}
	}
	ra, rb := []rune(a), []rune(b)
	pref := 0
	for pref < len(ra) && pref < len(rb) && ra[pref] == rb[pref] {
		pref++
	}
	suf := 0
	for suf < len(ra)-pref && suf < len(rb)-pref && ra[len(ra)-1-suf] == rb[len(rb)-1-suf] {
		suf++
	}

	build := func(r []rune) []WordSpan {
		var out []WordSpan
		if pref > 0 {
			out = append(out, WordSpan{Text: string(r[:pref]), Changed: false})
		}
		midEnd := len(r) - suf
		if midEnd > pref {
			out = append(out, WordSpan{Text: string(r[pref:midEnd]), Changed: true})
		}
		if suf > 0 {
			out = append(out, WordSpan{Text: string(r[midEnd:]), Changed: false})
		}
		if len(out) == 0 {
			out = []WordSpan{{Text: ""}}
		}
		return out
	}
	return build(ra), build(rb)
}
