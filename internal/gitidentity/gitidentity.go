package gitidentity

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gode/internal/fsident"
)

// HeadState classifies a repository's HEAD status explicitly so corrupted
// metadata, unsupported ref formats, and truly unborn branches can never be
// conflated via empty strings.
type HeadState uint8

const (
	HeadNoRepo HeadState = iota
	HeadUnborn
	HeadBranch
	HeadDetached
)

// Identity captures authoritative Git directory, worktree, ref-format, branch,
// unborn/detached state, commit OID, and kernel watch paths for a canonical
// directory.
type Identity struct {
	DotGitPath            string
	DotGitInfo            os.FileInfo
	GitDir                string // Canonical absolute path to gitdir
	GitDirInfo            os.FileInfo
	DotGitRaw             string // Raw first line of linked worktree ".git" pointer file ("" for main repo)
	CommonDir             string // Canonical absolute path to git common dir
	CommonDirInfo         os.FileInfo
	WorktreeID            string // Value of <gitDir>/gode-wt-instance when present
	RefFormat             string // "files" or "reftable"
	State                 HeadState
	Branch                string // Short branch name (without "refs/heads/") for HeadBranch or HeadUnborn
	SymbolicRef           string // Full symbolic ref (e.g. "refs/heads/main") for HeadBranch or HeadUnborn
	CommitOID             string // 40/64-char hex commit OID for HeadBranch/HeadDetached; "" iff HeadUnborn/HeadNoRepo
	HeadWatch             string // Primary kernel watch path (<gitDir>/HEAD or <gitDir>/reftable/tables.list)
	TablesListPath        string // <gitDir>/reftable/tables.list when reftable
	TablesListInfo        os.FileInfo
	TablesListBytes       []byte
	CommonTablesListPath  string // <commonDir>/reftable/tables.list when reftable and commonDir != gitDir
	CommonTablesListInfo  os.FileInfo
	CommonTablesListBytes []byte
}

func firstLineRawNoCRLF(data []byte) string {
	s := string(data)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = s[:idx]
	}
	return s
}

func nonEmptyPath(p string) string {
	if p == "" {
		return ""
	}
	if strings.TrimSpace(p) == "" {
		if _, err := os.Lstat(p); err != nil {
			return ""
		}
	}
	return p
}

// IsHexOID reports whether s is a valid 40-char SHA-1 or 64-char SHA-256 hex OID.
func IsHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ReadWorktreeInstanceMarker reads the optional Gode worktree instance stamp
// from <gitDir>/gode-wt-instance.
func ReadWorktreeInstanceMarker(gitDir string) string {
	if nonEmptyPath(gitDir) == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(gitDir, "gode-wt-instance"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(firstLineRawNoCRLF(raw))
}

// ResolveGitDir locates and validates the .git directory or linked worktree
// pointer for canonDir without losing significant whitespace in paths.
// When no .git entry exists anywhere up to the filesystem root and
// requireRootDotGit is false, returns (found=false, err=nil).
func ResolveGitDir(canonDir string, requireRootDotGit bool) (dotGitPath, gitDir string, gitDirInfo os.FileInfo, dotGitFileRaw string, found bool, err error) {
	cur := filepath.Clean(canonDir)
	for {
		cand := filepath.Join(cur, ".git")
		_, lErr := os.Lstat(cand)
		if lErr != nil {
			if os.IsNotExist(lErr) {
				if requireRootDotGit {
					return "", "", nil, "", false, fmt.Errorf("stat %q: %w", cand, lErr)
				}
				parent := filepath.Dir(cur)
				if parent == cur {
					return "", "", nil, "", false, nil
				}
				cur = parent
				continue
			}
			return "", "", nil, "", true, fmt.Errorf("stat %q: %w", cand, lErr)
		}
		st, statErr := os.Stat(cand)
		if statErr != nil {
			return "", "", nil, "", true, fmt.Errorf("stat %q: %w", cand, statErr)
		}
		if st.IsDir() {
			eval, evalErr := filepath.EvalSymlinks(cand)
			if evalErr != nil || nonEmptyPath(eval) == "" {
				return "", "", nil, "", true, fmt.Errorf("resolve canonical git dir %q: %w", cand, evalErr)
			}
			cleanGitDir := filepath.Clean(eval)
			gdInfo, gdErr := fsident.Stat(cleanGitDir)
			if gdErr != nil || !gdInfo.IsDir() || !os.SameFile(st, gdInfo) {
				return "", "", nil, "", true, fmt.Errorf("git dir %q physical identity mismatch", cleanGitDir)
			}
			return cand, cleanGitDir, gdInfo, "", true, nil
		}
		rawBytes, readErr := os.ReadFile(cand)
		if readErr != nil {
			return "", "", nil, "", true, fmt.Errorf("read %q: %w", cand, readErr)
		}
		line := firstLineRawNoCRLF(rawBytes)
		if !strings.HasPrefix(line, "gitdir:") {
			return "", "", nil, "", true, fmt.Errorf("invalid .git pointer file %q", cand)
		}
		// Strip only leading space/tab after "gitdir:" so trailing spaces in
		// directory names (e.g. ".../app ") are preserved verbatim.
		target := strings.TrimLeft(line[len("gitdir:"):], " \t")
		if target == "" {
			return "", "", nil, "", true, fmt.Errorf("empty gitdir pointer in %q", cand)
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(cur, target)
		}
		eval, evalErr := filepath.EvalSymlinks(target)
		if evalErr != nil || nonEmptyPath(eval) == "" {
			return "", "", nil, "", true, fmt.Errorf("resolve canonical gitdir %q: %w", target, evalErr)
		}
		cleanGitDir := filepath.Clean(eval)
		gdInfo, gdErr := fsident.Stat(cleanGitDir)
		if gdErr != nil || !gdInfo.IsDir() {
			return "", "", nil, "", true, fmt.Errorf("gitdir %q is not an accessible directory", cleanGitDir)
		}
		if revBytes, revErr := os.ReadFile(filepath.Join(cleanGitDir, "gitdir")); revErr == nil {
			revTarget := firstLineRawNoCRLF(revBytes)
			if revTarget != "" {
				if !filepath.IsAbs(revTarget) {
					revTarget = filepath.Join(cleanGitDir, revTarget)
				}
				revInfo, revStatErr := os.Stat(revTarget)
				if revStatErr != nil || !os.SameFile(st, revInfo) {
					return "", "", nil, "", true, fmt.Errorf("worktree reverse gitdir pointer %q does not match %q", revTarget, cand)
				}
			}
		}
		return cand, cleanGitDir, gdInfo, line, true, nil
	}
}

func resolveCommonDirFast(gitDir string) string {
	raw, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return gitDir
	}
	line := firstLineRawNoCRLF(raw)
	if line == "" {
		return gitDir
	}
	target := line
	if !filepath.IsAbs(target) {
		target = filepath.Join(gitDir, target)
	}
	if eval, evalErr := filepath.EvalSymlinks(target); evalErr == nil && nonEmptyPath(eval) != "" {
		return filepath.Clean(eval)
	}
	return filepath.Clean(target)
}

func isDirPresent(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func isReftableRepo(gitDir, commonDir, rawHeadLine string) bool {
	if strings.TrimSpace(rawHeadLine) == "ref: refs/heads/.invalid" {
		return true
	}
	if isDirPresent(filepath.Join(gitDir, "reftable")) {
		return true
	}
	if commonDir != "" && commonDir != gitDir && isDirPresent(filepath.Join(commonDir, "reftable")) {
		return true
	}
	return false
}

func resolveFilesHeadOIDFast(gitDir, commonDir, headLine string) (oid string, found bool, err error) {
	if !strings.HasPrefix(headLine, "ref:") {
		trimmed := strings.TrimSpace(headLine)
		if IsHexOID(trimmed) {
			return trimmed, true, nil
		}
		return "", false, fmt.Errorf("unrecognized HEAD content %q", headLine)
	}
	refName := strings.TrimSpace(strings.TrimPrefix(headLine, "ref:"))
	if refName == "" {
		return "", false, fmt.Errorf("empty ref in HEAD")
	}
	seenRef := map[string]bool{refName: true}
	for depth := 0; depth < 8; depth++ {
		refRel := filepath.FromSlash(refName)
		candidates := []string{filepath.Join(gitDir, refRel)}
		if commonDir != gitDir {
			candidates = append(candidates, filepath.Join(commonDir, refRel))
		}
		resolvedSym := false
		for _, cand := range candidates {
			b, rErr := os.ReadFile(cand)
			if rErr != nil {
				continue
			}
			val := strings.TrimSpace(firstLineRawNoCRLF(b))
			if strings.HasPrefix(val, "ref:") {
				nextRef := strings.TrimSpace(strings.TrimPrefix(val, "ref:"))
				if nextRef == "" || seenRef[nextRef] {
					return "", false, fmt.Errorf("invalid symbolic ref loop at %q", refName)
				}
				seenRef[nextRef] = true
				refName = nextRef
				resolvedSym = true
				break
			}
			if IsHexOID(val) {
				return val, true, nil
			}
			return "", false, fmt.Errorf("invalid OID %q in ref %q", val, cand)
		}
		if resolvedSym {
			continue
		}
		packedDirs := []string{commonDir}
		if commonDir != gitDir {
			packedDirs = append(packedDirs, gitDir)
		}
		for _, pdir := range packedDirs {
			b, pErr := os.ReadFile(filepath.Join(pdir, "packed-refs"))
			if pErr != nil {
				continue
			}
			for _, pl := range strings.Split(string(b), "\n") {
				pl = strings.TrimSpace(strings.TrimRight(pl, "\r"))
				if pl == "" || strings.HasPrefix(pl, "#") || strings.HasPrefix(pl, "^") {
					continue
				}
				fields := strings.Fields(pl)
				if len(fields) >= 2 && fields[1] == refName && IsHexOID(fields[0]) {
					return fields[0], true, nil
				}
			}
		}
		return "", false, nil
	}
	return "", false, fmt.Errorf("symbolic ref resolution exceeded max depth")
}

func runReadOnlyGit(dir string, args ...string) (stdout, stderr string, exitCode int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	env := os.Environ()
	filtered := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_OPTIONAL_LOCKS=") || strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "GIT_WORK_TREE=") {
			continue
		}
		filtered = append(filtered, kv)
	}
	filtered = append(filtered, "GIT_OPTIONAL_LOCKS=0")
	cmd.Env = filtered
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	if runErr == nil {
		return outBuf.String(), errBuf.String(), 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return outBuf.String(), errBuf.String(), exitErr.ExitCode(), runErr
	}
	return outBuf.String(), errBuf.String(), -1, runErr
}

func snapshotTablesList(p string) (string, os.FileInfo, []byte) {
	if p == "" {
		return "", nil, nil
	}
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return "", nil, nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", nil, nil
	}
	return p, fi, b
}

// TablesListUnchanged performs an O(1) stat + read check on a reftable
// tables.list file to confirm no ref updates occurred since pin capture.
func TablesListUnchanged(path string, origInfo os.FileInfo, origBytes []byte) bool {
	if path == "" || origInfo == nil {
		return false
	}
	curInfo, err := os.Stat(path)
	if err != nil || curInfo.IsDir() || !os.SameFile(origInfo, curInfo) {
		return false
	}
	curBytes, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return bytes.Equal(origBytes, curBytes)
}

func populateReftableWatches(id *Identity) {
	p1, fi1, b1 := snapshotTablesList(filepath.Join(id.GitDir, "reftable", "tables.list"))
	id.TablesListPath = p1
	id.TablesListInfo = fi1
	id.TablesListBytes = b1
	if id.CommonDir != "" && id.CommonDir != id.GitDir {
		p2, fi2, b2 := snapshotTablesList(filepath.Join(id.CommonDir, "reftable", "tables.list"))
		id.CommonTablesListPath = p2
		id.CommonTablesListInfo = fi2
		id.CommonTablesListBytes = b2
	}
	switch {
	case id.TablesListPath != "":
		id.HeadWatch = id.TablesListPath
	case isDirPresent(filepath.Join(id.GitDir, "reftable")):
		id.HeadWatch = filepath.Join(id.GitDir, "reftable")
	case id.CommonTablesListPath != "":
		id.HeadWatch = id.CommonTablesListPath
	default:
		id.HeadWatch = filepath.Join(id.GitDir, "HEAD")
	}
}

func probeViaGit(canonDir string, id Identity) (Identity, error) {
	out, stderr, _, err := runReadOnlyGit(canonDir, "rev-parse", "--absolute-git-dir", "--git-common-dir")
	if err != nil {
		return Identity{}, fmt.Errorf("git rev-parse failed for %q: %v (%s)", canonDir, err, strings.TrimSpace(stderr))
	}
	lines := strings.Split(strings.TrimRight(out, "\r\n"), "\n")
	if len(lines) < 2 {
		return Identity{}, fmt.Errorf("unexpected git rev-parse output for %q: %q", canonDir, out)
	}
	rpGitDir := strings.TrimRight(lines[0], "\r")
	rpCommonDir := strings.TrimRight(lines[1], "\r")
	if !filepath.IsAbs(rpCommonDir) {
		rpCommonDir = filepath.Join(canonDir, rpCommonDir)
	}
	if eval, evalErr := filepath.EvalSymlinks(rpCommonDir); evalErr == nil && nonEmptyPath(eval) != "" {
		rpCommonDir = filepath.Clean(eval)
	} else {
		rpCommonDir = filepath.Clean(rpCommonDir)
	}
	rpGitInfo, statErr := os.Stat(rpGitDir)
	if statErr != nil || !rpGitInfo.IsDir() || (id.GitDirInfo != nil && !os.SameFile(id.GitDirInfo, rpGitInfo)) {
		return Identity{}, fmt.Errorf("git rev-parse git-dir %q does not match physical %q", rpGitDir, id.GitDir)
	}
	id.CommonDir = rpCommonDir
	if ci, cErr := os.Stat(rpCommonDir); cErr == nil && ci.IsDir() {
		id.CommonDirInfo = ci
	}

	// Determine authoritative ref format (supported in Git 2.45+; fall back cleanly on older Git).
	if fmtOut, _, fmtCode, fmtErr := runReadOnlyGit(canonDir, "rev-parse", "--show-ref-format"); fmtErr == nil && fmtCode == 0 {
		rf := strings.TrimSpace(fmtOut)
		if rf != "" {
			id.RefFormat = rf
		}
	}
	if id.RefFormat == "" {
		if isDirPresent(filepath.Join(id.GitDir, "reftable")) || isDirPresent(filepath.Join(id.CommonDir, "reftable")) {
			id.RefFormat = "reftable"
		} else {
			id.RefFormat = "files"
		}
	}
	if id.RefFormat != "files" && id.RefFormat != "reftable" {
		return Identity{}, fmt.Errorf("unsupported git ref format %q for %q", id.RefFormat, canonDir)
	}

	// Query symbolic-ref HEAD: exit 0 => symbolic branch ref, exit 1 => detached HEAD.
	symOut, symErr, symCode, symRunErr := runReadOnlyGit(canonDir, "symbolic-ref", "-q", "HEAD")
	detached := false
	symRef := ""
	branch := ""
	if symRunErr == nil && symCode == 0 {
		symRef = strings.TrimRight(symOut, "\r\n")
		const headsPrefix = "refs/heads/"
		if !strings.HasPrefix(symRef, headsPrefix) {
			return Identity{}, fmt.Errorf("HEAD points to non-branch symbolic ref %q in %q", symRef, canonDir)
		}
		branch = strings.TrimPrefix(symRef, headsPrefix)
		if branch == "" || branch == ".invalid" {
			return Identity{}, fmt.Errorf("invalid symbolic HEAD branch %q in %q", symRef, canonDir)
		}
	} else if symCode == 1 && strings.TrimSpace(symErr) == "" {
		detached = true
	} else {
		return Identity{}, fmt.Errorf("git symbolic-ref HEAD failed for %q (exit %d): %s", canonDir, symCode, strings.TrimSpace(symErr))
	}

	// Query HEAD^{commit} for the authoritative commit OID.
	oidOut, oidErr, oidCode, oidRunErr := runReadOnlyGit(canonDir, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if oidRunErr == nil && oidCode == 0 {
		oid := strings.TrimSpace(oidOut)
		if !IsHexOID(oid) {
			return Identity{}, fmt.Errorf("invalid HEAD commit OID %q in %q", oid, canonDir)
		}
		id.CommitOID = oid
		if detached {
			id.State = HeadDetached
			id.Branch = ""
			id.SymbolicRef = ""
		} else {
			id.State = HeadBranch
			id.Branch = branch
			id.SymbolicRef = symRef
		}
	} else {
		if detached {
			return Identity{}, fmt.Errorf("detached HEAD has no valid commit in %q: %s", canonDir, strings.TrimSpace(oidErr))
		}
		// Distinguish genuinely unborn branch from broken/corrupt refs via `git show-ref --exists`.
		_, srErr, srCode, srRunErr := runReadOnlyGit(canonDir, "show-ref", "--exists", "--", symRef)
		if srRunErr != nil && srCode == 2 {
			// Exit code 2 from `git show-ref --exists` guarantees the ref genuinely does not exist => unborn!
			id.State = HeadUnborn
			id.Branch = branch
			id.SymbolicRef = symRef
			id.CommitOID = ""
		} else if srRunErr != nil && srCode == 129 {
			// Older Git without `--exists`: verify via `show-ref --verify -q` AND `rev-parse --verify -q HEAD`.
			_, vErr, vCode, _ := runReadOnlyGit(canonDir, "show-ref", "--verify", "-q", symRef)
			_, hErr, hCode, _ := runReadOnlyGit(canonDir, "rev-parse", "--verify", "-q", "HEAD")
			if vCode == 1 && strings.TrimSpace(vErr) == "" && hCode == 1 && strings.TrimSpace(hErr) == "" {
				id.State = HeadUnborn
				id.Branch = branch
				id.SymbolicRef = symRef
				id.CommitOID = ""
			} else {
				return Identity{}, fmt.Errorf("cannot verify unborn state for %q in %q (show-ref=%d rev-parse=%d)", symRef, canonDir, vCode, hCode)
			}
		} else if srRunErr == nil && srCode == 0 {
			return Identity{}, fmt.Errorf("ref %q exists in %q yet HEAD^{commit} failed: %s", symRef, canonDir, strings.TrimSpace(oidErr))
		} else {
			return Identity{}, fmt.Errorf("git show-ref --exists %q failed in %q (exit %d): %s", symRef, canonDir, srCode, strings.TrimSpace(srErr))
		}
	}

	if id.RefFormat == "reftable" {
		populateReftableWatches(&id)
	} else {
		id.HeadWatch = filepath.Join(id.GitDir, "HEAD")
	}
	return id, nil
}

// Probe returns the authoritative Git identity for canonDir.
//   - If canonDir is outside any Git repository (and requireRootDotGit is false),
//     returns (Identity{State: HeadNoRepo}, nil).
//   - For standard `files` repos with a valid resolvable commit, uses a zero-subprocess
//     fast path.
//   - For `reftable` repos, unborn branches, or any non-trivial HEAD state, uses
//     authoritative read-only Git queries (GIT_OPTIONAL_LOCKS=0) and fails closed
//     on corrupted metadata or unsupported formats.
func Probe(canonDir string, requireRootDotGit bool) (Identity, error) {
	if nonEmptyPath(canonDir) == "" {
		return Identity{}, fmt.Errorf("empty canonical directory")
	}
	dotGitPath, gitDir, gitDirInfo, dotGitRaw, found, err := ResolveGitDir(canonDir, requireRootDotGit)
	if err != nil {
		return Identity{}, err
	}
	if !found {
		return Identity{State: HeadNoRepo}, nil
	}
	commonDir := resolveCommonDirFast(gitDir)
	dotGitInfo, _ := fsident.Lstat(dotGitPath)
	commonDirInfo, _ := fsident.Stat(commonDir)
	base := Identity{
		DotGitPath:    dotGitPath,
		DotGitInfo:    dotGitInfo,
		GitDir:        gitDir,
		GitDirInfo:    gitDirInfo,
		DotGitRaw:     dotGitRaw,
		CommonDir:     commonDir,
		CommonDirInfo: commonDirInfo,
		WorktreeID:    ReadWorktreeInstanceMarker(gitDir),
	}

	headPath := filepath.Join(gitDir, "HEAD")
	rawHeadBytes, headReadErr := os.ReadFile(headPath)
	rawHeadLine := ""
	if headReadErr == nil {
		rawHeadLine = firstLineRawNoCRLF(rawHeadBytes)
	} else if os.IsNotExist(headReadErr) && dotGitRaw == "" && !isDirPresent(filepath.Join(gitDir, "reftable")) {
		// A bare ".git" directory with no HEAD and no reftable (e.g. partial/dummy
		// fixture directory) is not a Git repository; treat as HeadNoRepo unless
		// requireRootDotGit explicitly demanded a valid worktree.
		if !requireRootDotGit {
			return Identity{State: HeadNoRepo}, nil
		}
		return Identity{}, fmt.Errorf("missing HEAD in %q: %w", gitDir, headReadErr)
	}

	// Reftable repos (or unreadable HEAD) MUST always take the authoritative Git path.
	if headReadErr != nil || isReftableRepo(gitDir, commonDir, rawHeadLine) {
		return probeViaGit(canonDir, base)
	}

	// Fast zero-subprocess path for standard `files` repos with resolved commits.
	const headsPrefix = "ref: refs/heads/"
	if strings.HasPrefix(rawHeadLine, headsPrefix) {
		branch := strings.TrimSpace(strings.TrimPrefix(rawHeadLine, headsPrefix))
		if branch != "" && branch != ".invalid" {
			oid, ok, oidErr := resolveFilesHeadOIDFast(gitDir, commonDir, rawHeadLine)
			if oidErr == nil && ok && IsHexOID(oid) {
				base.RefFormat = "files"
				base.State = HeadBranch
				base.Branch = branch
				base.SymbolicRef = "refs/heads/" + branch
				base.CommitOID = oid
				base.HeadWatch = headPath
				return base, nil
			}
		}
		// Unborn or unusual ref: confirm authoritatively via Git.
		return probeViaGit(canonDir, base)
	}

	trimmed := strings.TrimSpace(rawHeadLine)
	if IsHexOID(trimmed) {
		base.RefFormat = "files"
		base.State = HeadDetached
		base.CommitOID = trimmed
		base.HeadWatch = headPath
		return base, nil
	}

	// Fallback to authoritative Git query so any non-standard HEAD fails closed or resolves cleanly.
	return probeViaGit(canonDir, base)
}

// HasRepoEntry reports whether a real `.git` repository (a linked `.git`
// pointer file, or a `.git` directory containing `HEAD` or `reftable/`) exists
// for canonDir (or an ancestor directory). Unlike a swallowing helper, callers
// should follow up with Probe so corrupted/unsupported repos fail closed
// instead of looking like plain non-Git folders.
func HasRepoEntry(canonDir string) bool {
	if nonEmptyPath(canonDir) == "" {
		return false
	}
	_, gitDir, _, dotGitRaw, found, err := ResolveGitDir(canonDir, false)
	if err != nil {
		return true
	}
	if !found {
		return false
	}
	if dotGitRaw != "" {
		return true
	}
	if _, hErr := os.Lstat(filepath.Join(gitDir, "HEAD")); hErr == nil {
		return true
	}
	if isDirPresent(filepath.Join(gitDir, "reftable")) {
		return true
	}
	return false
}

// ResolveCommitOID resolves ref (e.g. "main", "HEAD", or a commit SHA) in
// canonDir to its canonical hex commit OID using read-only Git queries.
func ResolveCommitOID(canonDir, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", nil
	}
	out, stderr, code, err := runReadOnlyGit(canonDir, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil || code != 0 {
		return "", fmt.Errorf("resolve git ref %q in %q: %s", ref, canonDir, strings.TrimSpace(stderr))
	}
	oid := strings.TrimSpace(out)
	if !IsHexOID(oid) {
		return "", fmt.Errorf("invalid commit OID %q for ref %q in %q", oid, ref, canonDir)
	}
	return oid, nil
}

// ErrIdentityDrifted indicates that a captured GitExecutionIdentity no longer
// matches the live directory, .git metadata, worktree instance, branch, or
// commit OID required for its active Stage.
var ErrIdentityDrifted = errors.New("git execution identity drifted")

// ErrReftableParse indicates a binary format, framing, checksum, or structural
// error while parsing a Git reftable file or tables.list. Wrapping callers keep
// ErrReftableParse inspectable via errors.Is so reftable parse/corruption
// failures stay clearly distinguishable from physical directory replacement or
// ref mutations.
var ErrReftableParse = errors.New("reftable parse error")

// Stage distinguishes pre-execution Git preparation (where the source commit
// OID or unborn state must remain frozen) from active execution, approval,
// checks, and result caching (where a named branch or previously-unborn branch
// may legitimately advance commits on the same SymbolicRef, while detached
// HEAD continues freezing its exact commit OID).
type Stage uint8

const (
	StagePrep Stage = iota
	StageExecution
)

// WatchRole classifies a filesystem watch target emitted by GitExecutionIdentity.
type WatchRole uint8

const (
	// WatchRoleCritical latches fatal drift immediately on any kernel mutation.
	WatchRoleCritical WatchRole = iota
	// WatchRoleSharedReftable monitors a shared reftable tables.list; mutations
	// pause publication and require proof that no protected ref was touched.
	WatchRoleSharedReftable
)

// WatchTarget describes one role-tagged filesystem watch target derived from
// a GitExecutionIdentity.
type WatchTarget struct {
	RawDir   string
	CanonDir string
	Path     string
	Role     WatchRole
}

// GitExecutionIdentity is the single typed execution identity shared across
// workflow, engine, UI, and Git stage planning. It captures physical directory
// identity, .git metadata, GitDir, CommonDir, WorktreeInstanceID, ref storage
// format, HeadState, SymbolicRef, OID, Stage, and reftable snapshots.
type GitExecutionIdentity struct {
	active            bool
	rawDir            string
	canonDir          string
	rawDirInfo        os.FileInfo
	canonDirInfo      os.FileInfo
	requireRootDotGit bool

	hasGit                bool
	pinErr                error
	dotGitPath            string
	dotGitInfo            os.FileInfo
	gitDir                string
	gitDirInfo            os.FileInfo
	dotGitRaw             string
	commonDir             string
	commonDirInfo         os.FileInfo
	worktreeID            string
	refFormat             string
	headState             HeadState
	branch                string
	symbolicRef           string
	oid                   string
	stage                 Stage
	headWatch             string
	tablesListPath        string
	tablesListInfo        os.FileInfo
	tablesListBytes       []byte
	commonTablesListPath  string
	commonTablesListInfo  os.FileInfo
	commonTablesListBytes []byte
	sharedReftableSnap    *ReftableStackSnapshot
}

// CapturePhysical captures physical directory identity (without Git pinning)
// for rawDir. An empty rawDir returns an inactive zero value and nil error.
func CapturePhysical(rawDir string) (GitExecutionIdentity, error) {
	raw := nonEmptyPath(rawDir)
	if raw == "" {
		return GitExecutionIdentity{}, nil
	}
	rawInfo, err := os.Stat(raw)
	if err != nil {
		return GitExecutionIdentity{}, fmt.Errorf("stat workspace directory %q: %w", raw, err)
	}
	if !rawInfo.IsDir() {
		return GitExecutionIdentity{}, fmt.Errorf("workspace path %q is not a directory", raw)
	}
	canon, err := filepath.EvalSymlinks(raw)
	if err != nil || nonEmptyPath(canon) == "" {
		return GitExecutionIdentity{}, fmt.Errorf("resolve canonical path for %q: %w", raw, err)
	}
	canon = filepath.Clean(canon)
	canonInfo, err := os.Stat(canon)
	if err != nil {
		return GitExecutionIdentity{}, fmt.Errorf("stat canonical directory %q: %w", canon, err)
	}
	if !canonInfo.IsDir() || !os.SameFile(rawInfo, canonInfo) {
		return GitExecutionIdentity{}, fmt.Errorf("workspace directory %q does not match physical identity of %q", raw, canon)
	}
	return GitExecutionIdentity{
		active:       true,
		rawDir:       raw,
		canonDir:     canon,
		rawDirInfo:   rawInfo,
		canonDirInfo: canonInfo,
		headState:    HeadNoRepo,
	}, nil
}

// BuildPhysicalFromInfo builds a physical-only GitExecutionIdentity from
// pre-captured FileInfo metadata without re-statting a potentially swapped dir.
func BuildPhysicalFromInfo(rawDir, canonDir string, rawInfo, canonInfo os.FileInfo) GitExecutionIdentity {
	canon := nonEmptyPath(canonDir)
	if canon == "" || canonInfo == nil {
		return GitExecutionIdentity{}
	}
	return GitExecutionIdentity{
		active:       true,
		rawDir:       nonEmptyPath(rawDir),
		canonDir:     filepath.Clean(canon),
		rawDirInfo:   rawInfo,
		canonDirInfo: canonInfo,
		headState:    HeadNoRepo,
	}
}

// CaptureExecutionIdentity captures the physical directory identity and, when
// rawDir belongs to a Git repository (or requireRootDotGit is true), its
// authoritative GitExecutionIdentity for the requested Stage. Non-Git
// directories receive a physical-only HeadNoRepo identity when
// requireRootDotGit is false; broken/corrupt Git repos fail closed.
func CaptureExecutionIdentity(rawDir string, stage Stage, requireRootDotGit bool) (GitExecutionIdentity, error) {
	phys, err := CapturePhysical(rawDir)
	if err != nil || !phys.active {
		return phys, err
	}
	if !requireRootDotGit && !HasRepoEntry(phys.canonDir) {
		phys.stage = stage
		return phys, nil
	}
	return FromPhysicalWithGit(phys, stage, "", "", false, "", "", requireRootDotGit)
}

// FromPhysicalWithGit verifies phys, probes authoritative Git identity, checks
// all non-empty expectations (gitDir, branch, detached, OID, worktreeID), and
// returns a GitExecutionIdentity at stage. When HEAD is detached, its exact
// commit OID is always captured and enforced in both StagePrep and StageExecution.
func FromPhysicalWithGit(
	phys GitExecutionIdentity,
	stage Stage,
	expectedGitDir, expectedBranch string,
	expectedDetached bool,
	expectedOID, expectedWorktreeID string,
	requireRootDotGit bool,
) (GitExecutionIdentity, error) {
	if !phys.active {
		return GitExecutionIdentity{}, fmt.Errorf("cannot attach git identity to inactive GitExecutionIdentity")
	}
	if err := phys.verifyPhysical(); err != nil {
		return GitExecutionIdentity{}, err
	}
	probed, err := Probe(phys.canonDir, requireRootDotGit)
	if err != nil {
		return GitExecutionIdentity{}, fmt.Errorf("%w: resolve git identity for %q: %v", ErrIdentityDrifted, phys.canonDir, err)
	}
	if probed.State == HeadNoRepo {
		return GitExecutionIdentity{}, fmt.Errorf("%w: no git metadata found for %q", ErrIdentityDrifted, phys.canonDir)
	}
	if nonEmptyPath(expectedGitDir) != "" {
		expGD := filepath.Clean(expectedGitDir)
		if eval, evalErr := filepath.EvalSymlinks(expectedGitDir); evalErr == nil && nonEmptyPath(eval) != "" {
			expGD = filepath.Clean(eval)
		}
		if probed.GitDir != expGD {
			return GitExecutionIdentity{}, fmt.Errorf("%w: git directory identity changed for %q (%q -> %q)", ErrIdentityDrifted, phys.canonDir, expGD, probed.GitDir)
		}
	}
	expInst := strings.TrimSpace(expectedWorktreeID)
	if expInst != "" {
		if probed.WorktreeID != expInst {
			return GitExecutionIdentity{}, fmt.Errorf("%w: worktree instance identity changed for %q (got %q, want %q)", ErrIdentityDrifted, phys.canonDir, probed.WorktreeID, expInst)
		}
	} else {
		expInst = probed.WorktreeID
	}

	expBranch := strings.TrimSpace(expectedBranch)
	expOID := strings.TrimSpace(expectedOID)
	if expectedDetached {
		if probed.State != HeadDetached {
			return GitExecutionIdentity{}, fmt.Errorf("%w: git HEAD switched from detached HEAD to branch %q", ErrIdentityDrifted, probed.Branch)
		}
		if expOID != "" && probed.CommitOID != expOID {
			return GitExecutionIdentity{}, fmt.Errorf("%w: detached git HEAD commit changed for %q (got %q, want %q)", ErrIdentityDrifted, phys.canonDir, probed.CommitOID, expOID)
		}
	} else if expBranch != "" {
		if probed.State == HeadDetached || probed.Branch != expBranch {
			return GitExecutionIdentity{}, fmt.Errorf("%w: git branch mismatch at capture for %q (got %q [state=%d], want %q)", ErrIdentityDrifted, phys.canonDir, probed.Branch, probed.State, expBranch)
		}
		if expOID != "" && probed.CommitOID != expOID {
			return GitExecutionIdentity{}, fmt.Errorf("%w: git HEAD commit mismatch for %q (got %q, want %q)", ErrIdentityDrifted, phys.canonDir, probed.CommitOID, expOID)
		}
	} else if expOID != "" {
		if probed.CommitOID != expOID {
			return GitExecutionIdentity{}, fmt.Errorf("%w: git HEAD commit mismatch for %q (got %q, want %q)", ErrIdentityDrifted, phys.canonDir, probed.CommitOID, expOID)
		}
	}
	if probed.State == HeadDetached && !IsHexOID(probed.CommitOID) {
		return GitExecutionIdentity{}, fmt.Errorf("%w: detached HEAD has invalid commit OID %q in %q", ErrIdentityDrifted, probed.CommitOID, phys.canonDir)
	}

	next := phys.PhysicalOnly()
	next.requireRootDotGit = requireRootDotGit
	next.hasGit = true
	next.dotGitPath = probed.DotGitPath
	next.dotGitInfo = probed.DotGitInfo
	next.gitDir = probed.GitDir
	next.gitDirInfo = probed.GitDirInfo
	next.dotGitRaw = probed.DotGitRaw
	next.commonDir = probed.CommonDir
	next.commonDirInfo = probed.CommonDirInfo
	next.worktreeID = expInst
	next.refFormat = probed.RefFormat
	next.headState = probed.State
	next.branch = probed.Branch
	next.symbolicRef = probed.SymbolicRef
	next.oid = probed.CommitOID
	next.stage = stage
	next.headWatch = probed.HeadWatch
	next.tablesListPath = probed.TablesListPath
	next.tablesListInfo = probed.TablesListInfo
	next.tablesListBytes = append([]byte(nil), probed.TablesListBytes...)
	next.commonTablesListPath = probed.CommonTablesListPath
	next.commonTablesListInfo = probed.CommonTablesListInfo
	next.commonTablesListBytes = append([]byte(nil), probed.CommonTablesListBytes...)

	if next.refFormat == "reftable" {
		if sharedPath := next.SharedReftablePath(); sharedPath != "" {
			snap, snapErr := CaptureReftableStackSnapshot(sharedPath, next.ProtectedSharedRefs())
			if snapErr != nil {
				return GitExecutionIdentity{}, fmt.Errorf("%w: capture shared reftable baseline for %q: %w", ErrIdentityDrifted, sharedPath, snapErr)
			}
			next.sharedReftableSnap = snap
		}
	}
	return next, nil
}

// BuildFailedClosedGitIdentity creates an active GitExecutionIdentity that
// retains the expected constraints and always fails Verify() with ErrIdentityDrifted.
// Used when attaching a pin to a context whose workspace has already drifted.
func BuildFailedClosedGitIdentity(
	phys GitExecutionIdentity,
	stage Stage,
	gitDir, expectedBranch string,
	expectedDetached bool,
	expectedOID, wtInstanceID string,
	cause error,
) GitExecutionIdentity {
	next := phys.PhysicalOnly()
	next.hasGit = true
	next.stage = stage
	if nonEmptyPath(gitDir) != "" {
		cleanGD := filepath.Clean(gitDir)
		next.gitDir = cleanGD
		next.headWatch = filepath.Join(cleanGD, "HEAD")
	}
	if expectedDetached {
		next.headState = HeadDetached
		next.oid = strings.TrimSpace(expectedOID)
	} else if b := strings.TrimSpace(expectedBranch); b != "" {
		next.headState = HeadBranch
		next.branch = b
		next.symbolicRef = "refs/heads/" + b
		next.oid = strings.TrimSpace(expectedOID)
	}
	next.worktreeID = strings.TrimSpace(wtInstanceID)
	if cause != nil {
		next.pinErr = cause
	} else {
		next.pinErr = fmt.Errorf("git identity verification failed")
	}
	return next
}

// WithRawDir returns a copy with rawDir and rawInfo set (when empty).
func (id GitExecutionIdentity) WithRawDir(rawDir string, rawInfo os.FileInfo) GitExecutionIdentity {
	if !id.active {
		return id
	}
	next := id
	next.rawDir = nonEmptyPath(rawDir)
	next.rawDirInfo = rawInfo
	return next
}

// ForExecution transitions id from StagePrep to StageExecution:
//   - HeadNoRepo: retains physical directory identity.
//   - HeadUnborn: allows legitimate first commit on the SAME SymbolicRef.
//   - HeadBranch: allows commits advancing on the SAME SymbolicRef.
//   - HeadDetached: CONTINUES FREEZING THE EXACT COMMIT OID.
func (id GitExecutionIdentity) ForExecution() GitExecutionIdentity {
	if !id.active {
		return GitExecutionIdentity{}
	}
	next := id
	next.stage = StageExecution
	return next
}

// PhysicalOnly returns a copy enforcing only physical directory identity.
func (id GitExecutionIdentity) PhysicalOnly() GitExecutionIdentity {
	if !id.active {
		return GitExecutionIdentity{}
	}
	return GitExecutionIdentity{
		active:       true,
		rawDir:       id.rawDir,
		canonDir:     id.canonDir,
		rawDirInfo:   id.rawDirInfo,
		canonDirInfo: id.canonDirInfo,
		headState:    HeadNoRepo,
	}
}

// AdvanceDetachedOID performs an explicit, authorized one-shot OID transition
// for a detached-HEAD execution identity when an authorized workflow commit
// explicitly advances HEAD from expectedOldOID to newOID inside the same
// physical directory, GitDir, and WorktreeInstanceID.
func (id GitExecutionIdentity) AdvanceDetachedOID(expectedOldOID, newOID, expectedWorktreeID string) (GitExecutionIdentity, error) {
	if !id.active || !id.hasGit || id.headState != HeadDetached {
		return GitExecutionIdentity{}, fmt.Errorf("%w: detached OID advance requires active detached GitExecutionIdentity", ErrIdentityDrifted)
	}
	if strings.TrimSpace(expectedOldOID) == "" || id.oid != strings.TrimSpace(expectedOldOID) {
		return GitExecutionIdentity{}, fmt.Errorf("%w: detached OID advance source mismatch (got %q, want %q)", ErrIdentityDrifted, expectedOldOID, id.oid)
	}
	if !IsHexOID(strings.TrimSpace(newOID)) {
		return GitExecutionIdentity{}, fmt.Errorf("%w: invalid new detached commit OID %q", ErrIdentityDrifted, newOID)
	}
	if id.worktreeID != "" && strings.TrimSpace(expectedWorktreeID) != id.worktreeID {
		return GitExecutionIdentity{}, fmt.Errorf("%w: worktree instance mismatch during detached OID advance (got %q, want %q)", ErrIdentityDrifted, expectedWorktreeID, id.worktreeID)
	}
	if err := id.verifyPhysical(); err != nil {
		return GitExecutionIdentity{}, err
	}
	if err := id.verifyGitDirLinks(); err != nil {
		return GitExecutionIdentity{}, err
	}
	return FromPhysicalWithGit(id.PhysicalOnly(), id.stage, id.gitDir, "", true, strings.TrimSpace(newOID), id.worktreeID, id.requireRootDotGit)
}

// Active reports whether id holds a captured directory identity.
func (id GitExecutionIdentity) Active() bool { return id.active }

// Stage returns the active verification stage (StagePrep or StageExecution).
func (id GitExecutionIdentity) Stage() Stage { return id.stage }

// RawDir returns the raw directory path captured at creation time.
func (id GitExecutionIdentity) RawDir() string { return id.rawDir }

// CanonDir returns the canonical directory path captured at creation time.
func (id GitExecutionIdentity) CanonDir() string { return id.canonDir }

// RawDirInfo returns the os.FileInfo captured for RawDir.
func (id GitExecutionIdentity) RawDirInfo() os.FileInfo { return id.rawDirInfo }

// CanonDirInfo returns the os.FileInfo captured for CanonDir.
func (id GitExecutionIdentity) CanonDirInfo() os.FileInfo { return id.canonDirInfo }

// HasGit reports whether id enforces Git repository/worktree/HEAD identity.
func (id GitExecutionIdentity) HasGit() bool { return id.active && id.hasGit }

// DotGitPath returns the pinned .git entry path.
func (id GitExecutionIdentity) DotGitPath() string { return id.dotGitPath }

// DotGitInfo returns the os.FileInfo captured for DotGitPath.
func (id GitExecutionIdentity) DotGitInfo() os.FileInfo { return id.dotGitInfo }

// DotGitRaw returns the raw first line of a linked worktree .git pointer file.
func (id GitExecutionIdentity) DotGitRaw() string { return id.dotGitRaw }

// GitDir returns the canonical Git admin directory path.
func (id GitExecutionIdentity) GitDir() string { return id.gitDir }

// GitDirInfo returns the os.FileInfo captured for GitDir.
func (id GitExecutionIdentity) GitDirInfo() os.FileInfo { return id.gitDirInfo }

// CommonDir returns the canonical Git common directory path.
func (id GitExecutionIdentity) CommonDir() string { return id.commonDir }

// CommonDirInfo returns the os.FileInfo captured for CommonDir.
func (id GitExecutionIdentity) CommonDirInfo() os.FileInfo { return id.commonDirInfo }

// WorktreeInstanceID returns the pinned Gode worktree instance marker.
func (id GitExecutionIdentity) WorktreeInstanceID() string { return id.worktreeID }

// RefFormat returns the Git ref storage backend ("files" or "reftable").
func (id GitExecutionIdentity) RefFormat() string { return id.refFormat }

// HeadState returns the captured HEAD classification.
func (id GitExecutionIdentity) HeadState() HeadState { return id.headState }

// Branch returns the pinned short branch name ("" when detached or non-Git).
func (id GitExecutionIdentity) Branch() string { return id.branch }

// SymbolicRef returns the pinned full symbolic ref (e.g. "refs/heads/main").
func (id GitExecutionIdentity) SymbolicRef() string { return id.symbolicRef }

// OID returns the captured commit OID ("" when unborn or non-Git).
func (id GitExecutionIdentity) OID() string { return id.oid }

// IsDetached reports whether HEAD was captured in detached state.
func (id GitExecutionIdentity) IsDetached() bool {
	return id.active && id.hasGit && id.headState == HeadDetached
}

// IsUnborn reports whether HEAD was captured in unborn state.
func (id GitExecutionIdentity) IsUnborn() bool {
	return id.active && id.hasGit && id.headState == HeadUnborn
}

// EnforcesUnborn reports whether id currently requires HEAD to remain unborn.
func (id GitExecutionIdentity) EnforcesUnborn() bool {
	return id.active && id.hasGit && id.headState == HeadUnborn && id.stage == StagePrep
}

// EnforcesHeadOID reports whether id currently enforces a frozen HEAD state
// (exact commit OID or unborn constraint). Detached HEAD always enforces its
// exact commit OID in both StagePrep and StageExecution.
func (id GitExecutionIdentity) EnforcesHeadOID() bool {
	if !id.active || !id.hasGit {
		return false
	}
	if id.headState == HeadDetached {
		return id.oid != ""
	}
	if id.stage == StagePrep {
		return id.headState == HeadUnborn || id.oid != ""
	}
	return false
}

// FrozenOID returns the enforced commit OID when EnforcesHeadOID() is true
// and HEAD is not unborn, or "" otherwise.
func (id GitExecutionIdentity) FrozenOID() string {
	if !id.EnforcesHeadOID() || id.headState == HeadUnborn {
		return ""
	}
	return id.oid
}

// HeadWatchPath returns the primary HEAD watch path (<gitDir>/HEAD or
// <gitDir>/reftable/tables.list).
func (id GitExecutionIdentity) HeadWatchPath() string { return id.headWatch }

// TablesListPath returns <gitDir>/reftable/tables.list when reftable.
func (id GitExecutionIdentity) TablesListPath() string { return id.tablesListPath }

// CommonTablesListPath returns <commonDir>/reftable/tables.list for linked
// reftable worktrees when commonDir != gitDir.
func (id GitExecutionIdentity) CommonTablesListPath() string { return id.commonTablesListPath }

// IsLinkedWorktree reports whether this Git identity represents a linked
// worktree whose GitDir is distinct from CommonDir.
func (id GitExecutionIdentity) IsLinkedWorktree() bool {
	return id.active && id.hasGit && id.gitDir != "" && id.commonDir != "" && id.gitDir != id.commonDir
}

// CriticalHeadWatchPath returns the private HEAD watch path that MUST latch
// immediate fatal drift on any filesystem mutation:
//   - For `files` repos (main or linked): <gitDir>/HEAD.
//   - For linked `reftable` worktrees: private <gitDir>/reftable/tables.list
//     (which holds ONLY this worktree's HEAD and per-worktree refs).
//   - For main `reftable` worktrees (gitDir == commonDir): <gitDir>/HEAD
//     (while the shared <gitDir>/reftable/tables.list is watched via
//     WatchRoleSharedReftable with HEAD + SymbolicRef protected!).
func (id GitExecutionIdentity) CriticalHeadWatchPath() string {
	if !id.active || !id.hasGit {
		return ""
	}
	if id.refFormat == "reftable" {
		if id.IsLinkedWorktree() {
			if id.tablesListPath != "" {
				return id.tablesListPath
			}
			return id.headWatch
		}
		// Main reftable worktree: tables.list is shared across all worktrees,
		// so watch placeholder <gitDir>/HEAD as critical and tables.list as
		// WatchRoleSharedReftable protecting HEAD (+ SymbolicRef).
		if id.gitDir != "" {
			return filepath.Join(id.gitDir, "HEAD")
		}
		return ""
	}
	return id.headWatch
}

// SharedReftablePath returns the shared reftable tables.list path when the
// repository uses the reftable backend, or "" for files-backend / non-Git dirs.
func (id GitExecutionIdentity) SharedReftablePath() string {
	if !id.active || !id.hasGit || id.refFormat != "reftable" {
		return ""
	}
	if id.IsLinkedWorktree() {
		return id.commonTablesListPath
	}
	return id.tablesListPath
}

// ProtectedSharedRefs returns the ordered list of ref names stored in
// SharedReftablePath() that must never be touched while watching the shared
// reftable stack.
func (id GitExecutionIdentity) ProtectedSharedRefs() []string {
	if !id.active || !id.hasGit || id.refFormat != "reftable" {
		return nil
	}
	var refs []string
	// Main worktree stores its own HEAD inside the shared common reftable.
	if !id.IsLinkedWorktree() {
		refs = append(refs, "HEAD")
	}
	if id.symbolicRef != "" {
		refs = append(refs, id.symbolicRef)
	}
	return refs
}

// WatchTargets returns role-tagged filesystem watch targets distinguishing
// critical paths (directory inodes, .git, files HEAD, linked private reftable)
// from shared multi-worktree reftable tables.list paths.
func (id GitExecutionIdentity) WatchTargets() []WatchTarget {
	if !id.active {
		return nil
	}
	targets := []WatchTarget{{
		RawDir:   id.rawDir,
		CanonDir: id.canonDir,
		Path:     id.CriticalHeadWatchPath(),
		Role:     WatchRoleCritical,
	}}
	if shared := id.SharedReftablePath(); shared != "" {
		targets = append(targets, WatchTarget{
			Path: shared,
			Role: WatchRoleSharedReftable,
		})
	}
	return targets
}

// NewSharedReftableVerifier returns a concurrency-safe stateful verifier for
// WatchRoleSharedReftable events on id.SharedReftablePath(). On every shared
// reftable replacement it verifies:
//  1. Physical directory, .git metadata, gitDir, worktree instance, and
//     (for linked worktrees) private <gitDir>/reftable/tables.list are intact.
//  2. The reftable stack transition proves NO protected ref was touched (even
//     transiently or across auto-compaction, using exact per-ref update_index
//     and log block inspection).
//  3. Live GitExecutionIdentity.Verify() passes for id.Stage().
//
// When id is in StageExecution on a named or unborn branch (where commits
// advancing the SAME SymbolicRef before watch arming are legitimate), the
// watch-arm baseline is anchored to the verified state at arm time (never
// rebasing for StagePrep or HeadDetached, which freeze exact OID/unborn state).
//
// Returns nil when id has no shared reftable watch target.
func (id GitExecutionIdentity) NewSharedReftableVerifier() func() error {
	sharedPath := id.SharedReftablePath()
	if sharedPath == "" {
		return nil
	}
	protected := id.ProtectedSharedRefs()

	var (
		initErr         error
		armSnap         = id.sharedReftableSnap.clone()
		armPrivatePath  = id.tablesListPath
		armPrivateInfo  = id.tablesListInfo
		armPrivateBytes = append([]byte(nil), id.tablesListBytes...)
	)

	// For StageExecution on a named/unborn branch, legitimate commits on the
	// SAME SymbolicRef may have occurred (e.g. during an AI turn) before a
	// subprocess watch is armed. Anchor the subprocess watch baseline to the
	// verified current state (while NEVER rebasing StagePrep or HeadDetached).
	if id.stage == StageExecution && !id.EnforcesHeadOID() {
		if err := id.Verify(); err != nil {
			initErr = err
		} else {
			if id.IsLinkedWorktree() && id.tablesListPath != "" {
				p, fi, b := snapshotTablesList(id.tablesListPath)
				if p == "" || fi == nil {
					initErr = fmt.Errorf("%w: linked worktree private reftable %q unavailable at watch arm", ErrIdentityDrifted, id.tablesListPath)
				} else {
					armPrivatePath = p
					armPrivateInfo = fi
					armPrivateBytes = b
				}
			}
			if initErr == nil {
				freshSnap, snapErr := CaptureReftableStackSnapshot(sharedPath, protected)
				if snapErr != nil {
					initErr = fmt.Errorf("%w: capture shared reftable baseline at watch arm for %q: %w", ErrIdentityDrifted, sharedPath, snapErr)
				} else if err := id.Verify(); err != nil {
					initErr = err
				} else {
					armSnap = freshSnap
				}
			}
		}
	}

	var (
		mu   sync.Mutex
		snap = armSnap
	)
	return func() error {
		mu.Lock()
		defer mu.Unlock()

		if initErr != nil {
			return initErr
		}

		// 1. Verify physical dir, .git, gitDir, worktreeID, and private HEAD continuity.
		if err := id.verifyPhysical(); err != nil {
			return err
		}
		if err := id.verifyGitDirLinks(); err != nil {
			return err
		}
		if id.IsLinkedWorktree() && armPrivatePath != "" {
			if !TablesListUnchanged(armPrivatePath, armPrivateInfo, armPrivateBytes) {
				return fmt.Errorf("%w: linked worktree private reftable %q changed", ErrIdentityDrifted, armPrivatePath)
			}
		}

		// 2. Prove the shared reftable transition never touched any protected ref.
		if snap == nil {
			return fmt.Errorf("%w: missing baseline shared reftable snapshot for %q", ErrIdentityDrifted, sharedPath)
		}
		nextSnap, err := VerifySharedReftableTransition(snap, protected)
		if err != nil {
			return err
		}

		// 3. Authoritatively verify live GitExecutionIdentity for the active stage.
		if err := id.verifyLiveGitState(id.stage); err != nil {
			return err
		}
		snap = nextSnap
		return nil
	}
}

func (id GitExecutionIdentity) verifyPhysical() error {
	if !id.active {
		return nil
	}
	if id.canonDirInfo == nil || nonEmptyPath(id.canonDir) == "" {
		return fmt.Errorf("%w: missing baseline physical directory identity", ErrIdentityDrifted)
	}
	endCanonInfo, err := os.Stat(id.canonDir)
	if err != nil {
		return fmt.Errorf("%w: workspace directory %q became inaccessible during verification: %v", ErrIdentityDrifted, id.canonDir, err)
	}
	if !endCanonInfo.IsDir() || !os.SameFile(id.canonDirInfo, endCanonInfo) {
		return fmt.Errorf("%w: workspace directory %q physical directory changed during verification", ErrIdentityDrifted, id.canonDir)
	}
	if resolvedCanon, err := filepath.EvalSymlinks(id.canonDir); err != nil || filepath.Clean(resolvedCanon) != id.canonDir {
		return fmt.Errorf("%w: workspace directory %q canonical path changed during verification", ErrIdentityDrifted, id.canonDir)
	}
	if nonEmptyPath(id.rawDir) != "" {
		endRawInfo, rawErr := os.Stat(id.rawDir)
		if rawErr != nil {
			return fmt.Errorf("%w: workspace entry %q became inaccessible during verification: %v", ErrIdentityDrifted, id.rawDir, rawErr)
		}
		if !endRawInfo.IsDir() || !os.SameFile(id.canonDirInfo, endRawInfo) {
			return fmt.Errorf("%w: workspace entry %q changed physical directory during verification", ErrIdentityDrifted, id.rawDir)
		}
		if id.rawDirInfo != nil && !os.SameFile(id.rawDirInfo, endRawInfo) {
			return fmt.Errorf("%w: workspace entry %q physical identity drifted during verification", ErrIdentityDrifted, id.rawDir)
		}
		if resolvedRaw, err := filepath.EvalSymlinks(id.rawDir); err != nil || filepath.Clean(resolvedRaw) != id.canonDir {
			return fmt.Errorf("%w: workspace entry %q resolved path changed during verification (%q -> %q)", ErrIdentityDrifted, id.rawDir, id.canonDir, resolvedRaw)
		}
	}
	return nil
}

func (id GitExecutionIdentity) verifyGitDirLinks() error {
	if id.pinErr != nil {
		return fmt.Errorf("%w: %v", ErrIdentityDrifted, id.pinErr)
	}
	curDotGitPath, curGitDir, curGitDirInfo, curDotGitRaw, found, gitErr := ResolveGitDir(id.canonDir, id.requireRootDotGit)
	if gitErr != nil || !found {
		return fmt.Errorf("%w: git directory metadata became unavailable for %q: %v", ErrIdentityDrifted, id.canonDir, gitErr)
	}
	if id.dotGitPath != "" && curDotGitPath != id.dotGitPath {
		return fmt.Errorf("%w: git metadata path changed for %q (%q -> %q)", ErrIdentityDrifted, id.canonDir, id.dotGitPath, curDotGitPath)
	}
	if id.dotGitInfo != nil {
		if curDotInfo, lErr := os.Lstat(curDotGitPath); lErr != nil || !os.SameFile(id.dotGitInfo, curDotInfo) {
			return fmt.Errorf("%w: .git metadata physical identity changed for %q", ErrIdentityDrifted, id.canonDir)
		}
	}
	if id.gitDir != "" {
		expGitDir := id.gitDir
		if eval, evalErr := filepath.EvalSymlinks(id.gitDir); evalErr == nil && nonEmptyPath(eval) != "" {
			expGitDir = filepath.Clean(eval)
		}
		if curGitDir != expGitDir {
			return fmt.Errorf("%w: git directory identity changed for %q (%q -> %q)", ErrIdentityDrifted, id.canonDir, expGitDir, curGitDir)
		}
	}
	if id.gitDirInfo != nil && !os.SameFile(id.gitDirInfo, curGitDirInfo) {
		return fmt.Errorf("%w: git directory identity changed for %q", ErrIdentityDrifted, id.canonDir)
	}
	if id.dotGitRaw != "" && curDotGitRaw != id.dotGitRaw {
		return fmt.Errorf("%w: worktree .git pointer changed for %q", ErrIdentityDrifted, id.canonDir)
	}
	if id.worktreeID != "" {
		curInst := ReadWorktreeInstanceMarker(curGitDir)
		if curInst != id.worktreeID {
			return fmt.Errorf("%w: worktree instance identity changed for %q (got %q, want %q)", ErrIdentityDrifted, id.canonDir, curInst, id.worktreeID)
		}
	}
	return nil
}

func (id GitExecutionIdentity) verifyLiveGitState(stage Stage) error {
	curID, probeErr := Probe(id.canonDir, id.requireRootDotGit)
	if probeErr != nil || curID.State == HeadNoRepo {
		return fmt.Errorf("%w: git HEAD verification failed for %q: %v", ErrIdentityDrifted, id.canonDir, probeErr)
	}
	if id.refFormat != "" && curID.RefFormat != id.refFormat {
		return fmt.Errorf("%w: git ref format changed for %q (%q -> %q)", ErrIdentityDrifted, id.canonDir, id.refFormat, curID.RefFormat)
	}
	if id.commonDir != "" && curID.CommonDir != id.commonDir {
		return fmt.Errorf("%w: git common directory changed for %q (%q -> %q)", ErrIdentityDrifted, id.canonDir, id.commonDir, curID.CommonDir)
	}
	if id.commonDirInfo != nil && curID.CommonDirInfo != nil && !os.SameFile(id.commonDirInfo, curID.CommonDirInfo) {
		return fmt.Errorf("%w: git common directory physical identity changed for %q", ErrIdentityDrifted, id.canonDir)
	}

	switch id.headState {
	case HeadDetached:
		if curID.State != HeadDetached {
			return fmt.Errorf("%w: git HEAD switched from detached HEAD to branch %q", ErrIdentityDrifted, curID.Branch)
		}
		if id.oid == "" || curID.CommitOID != id.oid {
			return fmt.Errorf("%w: detached git HEAD commit changed during verification (got %q, want %q)", ErrIdentityDrifted, curID.CommitOID, id.oid)
		}
	case HeadUnborn:
		if curID.State == HeadDetached {
			return fmt.Errorf("%w: git branch changed from unborn %q to detached HEAD %q", ErrIdentityDrifted, id.branch, curID.CommitOID)
		}
		if curID.Branch != id.branch || (id.symbolicRef != "" && curID.SymbolicRef != id.symbolicRef) {
			return fmt.Errorf("%w: git branch changed during verification (got %q [state=%d], want %q)", ErrIdentityDrifted, curID.Branch, curID.State, id.branch)
		}
		if stage == StagePrep {
			if curID.State != HeadUnborn || curID.CommitOID != "" {
				return fmt.Errorf("%w: unborn branch %q unexpectedly acquired commit %q during verification", ErrIdentityDrifted, id.branch, curID.CommitOID)
			}
		}
		// In StageExecution, remaining HeadUnborn or becoming HeadBranch on the
		// exact same SymbolicRef is allowed.
	case HeadBranch:
		if curID.State != HeadBranch {
			return fmt.Errorf("%w: git branch changed during verification (got %q [state=%d], want %q)", ErrIdentityDrifted, curID.Branch, curID.State, id.branch)
		}
		if curID.Branch != id.branch || (id.symbolicRef != "" && curID.SymbolicRef != id.symbolicRef) {
			return fmt.Errorf("%w: git branch changed during verification (got %q [state=%d], want %q)", ErrIdentityDrifted, curID.Branch, curID.State, id.branch)
		}
		if stage == StagePrep && id.oid != "" && curID.CommitOID != id.oid {
			return fmt.Errorf("%w: git HEAD commit changed during verification (got %q, want %q)", ErrIdentityDrifted, curID.CommitOID, id.oid)
		}
	default:
		return fmt.Errorf("%w: invalid GitExecutionIdentity head state %d", ErrIdentityDrifted, id.headState)
	}
	return nil
}

// Verify checks physical directory, .git metadata, worktree instance, ref
// format, branch/unborn/detached state, and commit OID constraints for id.Stage().
func (id GitExecutionIdentity) Verify() error {
	return id.VerifyForStage(id.stage)
}

// VerifyForStage checks id against the live filesystem using the advance policy
// of stage. Once recognized as a Git repo, corrupted metadata never degrades
// back to HeadNoRepo.
func (id GitExecutionIdentity) VerifyForStage(stage Stage) error {
	if !id.active {
		return nil
	}
	if err := id.verifyPhysical(); err != nil {
		return err
	}
	if !id.hasGit {
		return nil
	}
	if err := id.verifyGitDirLinks(); err != nil {
		return err
	}
	// Fast O(1) check for reftable repos: if tables.list (and commonDir's
	// tables.list for linked worktrees) are physically identical to capture
	// time, no ref updates occurred.
	if id.refFormat == "reftable" && id.tablesListPath != "" && TablesListUnchanged(id.tablesListPath, id.tablesListInfo, id.tablesListBytes) {
		if id.commonTablesListPath == "" || TablesListUnchanged(id.commonTablesListPath, id.commonTablesListInfo, id.commonTablesListBytes) {
			return nil
		}
	}
	return id.verifyLiveGitState(stage)
}

// VerifyTargetDir verifies that targetDir resolves to the exact physical
// directory pinned by id.
func (id GitExecutionIdentity) VerifyTargetDir(targetDir string) error {
	if !id.active {
		return nil
	}
	target := nonEmptyPath(targetDir)
	if target == "" {
		return nil
	}
	info, err := os.Stat(target)
	if err != nil {
		return fmt.Errorf("%w: target directory %q became inaccessible during verification: %v", ErrIdentityDrifted, target, err)
	}
	if !info.IsDir() || !os.SameFile(id.canonDirInfo, info) {
		return fmt.Errorf("%w: target directory %q does not match pinned physical directory %q", ErrIdentityDrifted, target, id.canonDir)
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil || filepath.Clean(resolved) != id.canonDir {
		return fmt.Errorf("%w: target directory %q resolved path %q does not match pinned %q", ErrIdentityDrifted, target, resolved, id.canonDir)
	}
	return nil
}

// SameTarget reports whether id and other identify the same physical directory,
// Git admin/common directories, worktree instance, and HEAD identity under id's
// stage policy. Intended for staging plan and approval re-verification.
func (id GitExecutionIdentity) SameTarget(other GitExecutionIdentity) bool {
	if !id.active || !other.active {
		return false
	}
	if id.canonDir != other.canonDir || id.canonDirInfo == nil || other.canonDirInfo == nil || !os.SameFile(id.canonDirInfo, other.canonDirInfo) {
		return false
	}
	if id.hasGit != other.hasGit {
		return false
	}
	if !id.hasGit {
		return true
	}
	if id.gitDir != other.gitDir || id.gitDirInfo == nil || other.gitDirInfo == nil || !os.SameFile(id.gitDirInfo, other.gitDirInfo) {
		return false
	}
	if id.commonDir != other.commonDir || id.worktreeID != other.worktreeID || id.refFormat != other.refFormat {
		return false
	}
	switch id.headState {
	case HeadDetached:
		return other.headState == HeadDetached && id.oid != "" && id.oid == other.oid
	case HeadUnborn:
		if other.headState == HeadDetached || id.symbolicRef != other.symbolicRef {
			return false
		}
		if id.stage == StagePrep {
			return other.headState == HeadUnborn && other.oid == ""
		}
		return other.headState == HeadUnborn || other.headState == HeadBranch
	case HeadBranch:
		if other.headState != HeadBranch || id.symbolicRef != other.symbolicRef {
			return false
		}
		if id.stage == StagePrep && id.oid != "" {
			return id.oid == other.oid
		}
		return true
	default:
		return false
	}
}

// --- Pure-Go Git Reftable Binary Layout Parser & Proof Engine (D2) ---

// ReftableRefBaseline records the exact capture-time state and update_index of
// one protected ref inside a reftable stack.
type ReftableRefBaseline struct {
	Present     bool
	UpdateIndex uint64
	ValType     uint8
	OID         string
	PeeledOID   string
	Target      string
}

// ReftableStackSnapshot captures an immutable baseline of a reftable stack's
// tables.list and the exact update_index/value of all protected refs.
type ReftableStackSnapshot struct {
	TablesListPath  string
	TablesListInfo  os.FileInfo
	TablesListBytes []byte
	Tables          []string
	MaxUpdateIndex  uint64
	ProtectedRefs   map[string]ReftableRefBaseline
}

func (s *ReftableStackSnapshot) clone() *ReftableStackSnapshot {
	if s == nil {
		return nil
	}
	cp := &ReftableStackSnapshot{
		TablesListPath:  s.TablesListPath,
		TablesListInfo:  s.TablesListInfo,
		TablesListBytes: append([]byte(nil), s.TablesListBytes...),
		Tables:          append([]string(nil), s.Tables...),
		MaxUpdateIndex:  s.MaxUpdateIndex,
		ProtectedRefs:   make(map[string]ReftableRefBaseline, len(s.ProtectedRefs)),
	}
	for k, v := range s.ProtectedRefs {
		cp.ProtectedRefs[k] = v
	}
	return cp
}

type reftableRefEntry struct {
	name        string
	updateIndex uint64
	valType     uint8
	oid         string
	peeledOID   string
	target      string
}

type reftableLogEntry struct {
	name        string
	updateIndex uint64
	valType     uint8
}

type reftableTableData struct {
	minUpdateIndex uint64
	maxUpdateIndex uint64
	refs           []reftableRefEntry
	logs           []reftableLogEntry
}

// reftableHeader captures the validated v1/v2 header, footer, and section
// offsets of a single Git reftable file.
type reftableHeader struct {
	version        uint8
	hdrLen         int
	footerLen      int
	hashLen        int
	hashID         string
	blockSize      int
	minUpdateIndex uint64
	maxUpdateIndex uint64
	refIndexPos    int
	objPos         int
	objIDLen       int
	objIndexPos    int
	logPos         int
	logIndexPos    int
	payloadEnd     int
}

type reftableBlockSpan struct {
	pos      int
	end      int
	firstKey []byte
	lastKey  []byte
}

type reftableIndexRecord struct {
	lastKey  []byte
	childPos int
}

type reftableIndexBlock struct {
	pos      int
	end      int
	firstKey []byte
	lastKey  []byte
	records  []reftableIndexRecord
}

type reftableSectionLayout struct {
	present     bool
	start       int
	end         int
	dataType    byte
	indexRoot   int
	dataBlocks  []reftableBlockSpan
	indexBlocks []reftableIndexBlock
}

type reftableLayout struct {
	header reftableHeader
	refs   reftableSectionLayout
	objs   reftableSectionLayout
	logs   reftableSectionLayout
}

func parseTablesListBytes(data []byte) ([]string, error) {
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		name := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if name == "" {
			continue
		}
		if strings.ContainsAny(name, `/\`) || name == "." || name == ".." || strings.Contains(name, "..") {
			return nil, fmt.Errorf("%w: invalid reftable entry %q in tables.list", ErrReftableParse, name)
		}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: empty reftable tables.list", ErrReftableParse)
	}
	return out, nil
}

func decodeReftableVarint(buf []byte, pos int) (uint64, int, error) {
	if pos >= len(buf) {
		return 0, pos, fmt.Errorf("%w: truncated reftable varint", ErrReftableParse)
	}
	b := buf[pos]
	val := uint64(b & 0x7f)
	for b&0x80 != 0 {
		pos++
		if pos >= len(buf) {
			return 0, pos, fmt.Errorf("%w: truncated reftable varint continuation", ErrReftableParse)
		}
		if val > (math.MaxUint64>>7)-1 {
			return 0, pos, fmt.Errorf("%w: reftable varint overflow", ErrReftableParse)
		}
		b = buf[pos]
		val = ((val + 1) << 7) | uint64(b&0x7f)
	}
	return val, pos + 1, nil
}

func decodeUint24BE(buf []byte) int {
	return (int(buf[0]) << 16) | (int(buf[1]) << 8) | int(buf[2])
}

func parseReftableHeaderFooter(data []byte) (reftableHeader, error) {
	if len(data) < 24+68 || string(data[:4]) != "REFT" {
		return reftableHeader{}, fmt.Errorf("%w: invalid reftable header", ErrReftableParse)
	}
	ver := data[4]
	var hdr reftableHeader
	hdr.version = ver
	switch ver {
	case 1:
		hdr.hdrLen = 24
		hdr.hashLen = 20
		hdr.hashID = "sha1"
		hdr.footerLen = 68
	case 2:
		if len(data) < 28+72 {
			return reftableHeader{}, fmt.Errorf("%w: truncated reftable v2 file", ErrReftableParse)
		}
		hdr.hdrLen = 28
		hdr.footerLen = 72
		hdr.hashID = string(data[24:28])
		switch hdr.hashID {
		case "sha1":
			hdr.hashLen = 20
		case "s256":
			hdr.hashLen = 32
		default:
			return reftableHeader{}, fmt.Errorf("%w: unsupported reftable v2 hash id %q", ErrReftableParse, hdr.hashID)
		}
	default:
		return reftableHeader{}, fmt.Errorf("%w: unsupported reftable version %d", ErrReftableParse, ver)
	}

	hdr.blockSize = decodeUint24BE(data[5:8])
	hdr.minUpdateIndex = binary.BigEndian.Uint64(data[8:16])
	hdr.maxUpdateIndex = binary.BigEndian.Uint64(data[16:24])
	if hdr.minUpdateIndex > hdr.maxUpdateIndex {
		return reftableHeader{}, fmt.Errorf("%w: invalid reftable update index range [%d..%d]", ErrReftableParse, hdr.minUpdateIndex, hdr.maxUpdateIndex)
	}

	hdr.payloadEnd = len(data) - hdr.footerLen
	if hdr.payloadEnd < hdr.hdrLen {
		return reftableHeader{}, fmt.Errorf("%w: invalid reftable file length %d", ErrReftableParse, len(data))
	}
	footer := data[hdr.payloadEnd:]
	if !bytes.Equal(data[:hdr.hdrLen], footer[:hdr.hdrLen]) {
		return reftableHeader{}, fmt.Errorf("%w: reftable footer header mismatch", ErrReftableParse)
	}
	wantCRC := binary.BigEndian.Uint32(footer[hdr.footerLen-4:])
	gotCRC := crc32.ChecksumIEEE(footer[:hdr.footerLen-4])
	if gotCRC != wantCRC {
		return reftableHeader{}, fmt.Errorf("%w: reftable footer CRC mismatch (got 0x%08x, want 0x%08x)", ErrReftableParse, gotCRC, wantCRC)
	}

	refIdxOff := binary.BigEndian.Uint64(footer[hdr.hdrLen : hdr.hdrLen+8])
	objOffPacked := binary.BigEndian.Uint64(footer[hdr.hdrLen+8 : hdr.hdrLen+16])
	objOff := objOffPacked >> 5
	hdr.objIDLen = int(objOffPacked & 0x1f)
	objIdxOff := binary.BigEndian.Uint64(footer[hdr.hdrLen+16 : hdr.hdrLen+24])
	logOff := binary.BigEndian.Uint64(footer[hdr.hdrLen+24 : hdr.hdrLen+32])
	logIdxOff := binary.BigEndian.Uint64(footer[hdr.hdrLen+32 : hdr.hdrLen+40])

	validateOff := func(name string, off uint64) (int, error) {
		if off > uint64(hdr.payloadEnd) {
			return 0, fmt.Errorf("%w: reftable %s offset %d exceeds payload %d", ErrReftableParse, name, off, hdr.payloadEnd)
		}
		return int(off), nil
	}
	var err error
	if hdr.refIndexPos, err = validateOff("ref_index", refIdxOff); err != nil {
		return reftableHeader{}, err
	}
	if hdr.objPos, err = validateOff("obj", objOff); err != nil {
		return reftableHeader{}, err
	}
	if hdr.objIndexPos, err = validateOff("obj_index", objIdxOff); err != nil {
		return reftableHeader{}, err
	}
	if hdr.logPos, err = validateOff("log", logOff); err != nil {
		return reftableHeader{}, err
	}
	if hdr.logIndexPos, err = validateOff("log_index", logIdxOff); err != nil {
		return reftableHeader{}, err
	}

	if hdr.objPos == 0 {
		if hdr.objIDLen != 0 || hdr.objIndexPos != 0 {
			return reftableHeader{}, fmt.Errorf("%w: reftable obj metadata set without obj section (id_len=%d, index=%d)", ErrReftableParse, hdr.objIDLen, hdr.objIndexPos)
		}
	} else if hdr.objIDLen < 1 || hdr.objIDLen > hdr.hashLen {
		return reftableHeader{}, fmt.Errorf("%w: invalid reftable obj_id_len %d (hash_len=%d)", ErrReftableParse, hdr.objIDLen, hdr.hashLen)
	}

	if hdr.payloadEnd == hdr.hdrLen {
		if hdr.refIndexPos != 0 || hdr.objPos != 0 || hdr.objIndexPos != 0 || hdr.logPos != 0 || hdr.logIndexPos != 0 {
			return reftableHeader{}, fmt.Errorf("%w: non-zero footer offsets in empty reftable", ErrReftableParse)
		}
	}
	return hdr, nil
}

// parseReftableRestarts validates a block's 2-byte restart count and 3-byte
// big-endian restart offset table. raw holds the block body starting right
// after the 4-byte block header (or decompressed body for 'g' blocks), and
// relBase is the block-relative byte offset of raw[0] (hdrLen+4 for offset 0,
// else 4). Returns recEnd and restart indices relative to raw[0].
func parseReftableRestarts(raw []byte, relBase int) (int, []int, error) {
	if len(raw) < 2 {
		return 0, nil, fmt.Errorf("%w: truncated reftable block restart count", ErrReftableParse)
	}
	restartCnt := int(binary.BigEndian.Uint16(raw[len(raw)-2:]))
	if restartCnt == 0 {
		return 0, nil, fmt.Errorf("%w: reftable block has zero restarts", ErrReftableParse)
	}
	recEnd := len(raw) - 2 - restartCnt*3
	if recEnd <= 0 {
		return 0, nil, fmt.Errorf("%w: invalid reftable block restart count %d for body len %d", ErrReftableParse, restartCnt, len(raw))
	}
	restarts := make([]int, restartCnt)
	for k := 0; k < restartCnt; k++ {
		off := decodeUint24BE(raw[recEnd+k*3 : recEnd+k*3+3])
		idx := off - relBase
		if idx < 0 || idx >= recEnd {
			return 0, nil, fmt.Errorf("%w: reftable restart offset %d out of bounds [%d..%d)", ErrReftableParse, off, relBase, relBase+recEnd)
		}
		if k == 0 {
			if idx != 0 {
				return 0, nil, fmt.Errorf("%w: first reftable restart offset %d does not match first record %d", ErrReftableParse, off, relBase)
			}
		} else if idx <= restarts[k-1] {
			return 0, nil, fmt.Errorf("%w: non-increasing reftable restart offsets (%d <= %d)", ErrReftableParse, off, restarts[k-1]+relBase)
		}
		restarts[k] = idx
	}
	return recEnd, restarts, nil
}

// advanceUncompressedBlock computes the next block offset after an uncompressed
// block ('r', 'o', or 'i') starting at pos with length bLen inside a section
// ending at secEnd, verifying that all padding bytes are NUL (0x00).
// Per Git's reftable writer, non-'g' blocks are padded relative to their own
// block start (pos + blockSize) whenever another non-'g' block follows, and
// unpadded right before a 'g' section or the footer.
func advanceUncompressedBlock(data []byte, pos, bLen, blockSize, secEnd int) (int, error) {
	bEnd := pos + bLen
	if bEnd > secEnd {
		return 0, fmt.Errorf("%w: reftable block end %d exceeds section end %d", ErrReftableParse, bEnd, secEnd)
	}
	if bEnd == secEnd {
		return bEnd, nil
	}
	if blockSize == 0 || bLen >= blockSize {
		return bEnd, nil
	}
	padEnd := pos + blockSize
	if padEnd > secEnd {
		return 0, fmt.Errorf("%w: truncated reftable block padding at %d (need %d, section end %d)", ErrReftableParse, pos, padEnd, secEnd)
	}
	for p := bEnd; p < padEnd; p++ {
		if data[p] != 0 {
			return 0, fmt.Errorf("%w: non-zero reftable block padding byte 0x%02x at %d", ErrReftableParse, data[p], p)
		}
	}
	return padEnd, nil
}

func parseReftableIndexBlock(data []byte, pos, blockSize, secEnd int) (reftableIndexBlock, int, error) {
	if pos == 0 {
		return reftableIndexBlock{}, 0, fmt.Errorf("%w: reftable index block cannot start at offset 0", ErrReftableParse)
	}
	if pos+4 > secEnd {
		return reftableIndexBlock{}, 0, fmt.Errorf("%w: truncated reftable index block header at %d", ErrReftableParse, pos)
	}
	if data[pos] != 'i' {
		return reftableIndexBlock{}, 0, fmt.Errorf("%w: expected reftable index block 'i' at %d, got %q", ErrReftableParse, pos, data[pos])
	}
	bLen := decodeUint24BE(data[pos+1 : pos+4])
	bEnd := pos + bLen
	if bLen < 4+2 || bEnd > secEnd {
		return reftableIndexBlock{}, 0, fmt.Errorf("%w: invalid reftable index block length %d at %d", ErrReftableParse, bLen, pos)
	}
	raw := data[pos+4 : bEnd]
	recEnd, restarts, err := parseReftableRestarts(raw, 4)
	if err != nil {
		return reftableIndexBlock{}, 0, fmt.Errorf("index block at %d: %w", pos, err)
	}

	var (
		prevKey, curKey []byte
		firstKey        []byte
		records         []reftableIndexRecord
		restartIdx      int
	)
	for i := 0; i < recEnd; {
		isRestart := false
		if restartIdx < len(restarts) && i == restarts[restartIdx] {
			isRestart = true
			restartIdx++
		}
		pLenU, nextI, vErr := decodeReftableVarint(raw, i)
		if vErr != nil {
			return reftableIndexBlock{}, 0, vErr
		}
		i = nextI
		if isRestart && pLenU != 0 {
			return reftableIndexBlock{}, 0, fmt.Errorf("%w: reftable index restart at %d has non-zero prefix len %d", ErrReftableParse, pos, pLenU)
		}
		slvt, nextI, vErr := decodeReftableVarint(raw, i)
		if vErr != nil {
			return reftableIndexBlock{}, 0, vErr
		}
		i = nextI
		sLenU := slvt >> 3
		vType := uint8(slvt & 7)
		if vType != 0 {
			return reftableIndexBlock{}, 0, fmt.Errorf("%w: invalid reftable index value type %d at %d", ErrReftableParse, vType, pos)
		}
		if pLenU > uint64(len(prevKey)) || sLenU > uint64(recEnd-i) {
			return reftableIndexBlock{}, 0, fmt.Errorf("%w: invalid reftable index key prefix/suffix lengths at %d", ErrReftableParse, pos)
		}
		curKey = append(curKey[:0], prevKey[:int(pLenU)]...)
		curKey = append(curKey, raw[i:i+int(sLenU)]...)
		i += int(sLenU)
		if firstKey == nil {
			firstKey = append([]byte(nil), curKey...)
		} else if bytes.Compare(prevKey, curKey) >= 0 {
			return reftableIndexBlock{}, 0, fmt.Errorf("%w: non-increasing reftable index keys at %d", ErrReftableParse, pos)
		}
		prevKey, curKey = curKey, prevKey

		childPosU, nextI, vErr := decodeReftableVarint(raw, i)
		if vErr != nil {
			return reftableIndexBlock{}, 0, vErr
		}
		i = nextI
		if childPosU >= uint64(pos) {
			return reftableIndexBlock{}, 0, fmt.Errorf("%w: reftable index child offset %d not before block %d", ErrReftableParse, childPosU, pos)
		}
		records = append(records, reftableIndexRecord{
			lastKey:  append([]byte(nil), prevKey...),
			childPos: int(childPosU),
		})
	}
	if restartIdx != len(restarts) || firstKey == nil {
		return reftableIndexBlock{}, 0, fmt.Errorf("%w: reftable index block restart/record mismatch at %d", ErrReftableParse, pos)
	}
	nextPos, err := advanceUncompressedBlock(data, pos, bLen, blockSize, secEnd)
	if err != nil {
		return reftableIndexBlock{}, 0, err
	}
	return reftableIndexBlock{
		pos:      pos,
		end:      bEnd,
		firstKey: firstKey,
		lastKey:  append([]byte(nil), prevKey...),
		records:  records,
	}, nextPos, nil
}

// validateReftableIndexTree validates the single- or multi-level 'i' index tree
// of a section starting from its top-level root block(s) at sec.indexRoot:
//   - detects cycles, overlapping/duplicate children, and out-of-bounds pointers
//   - enforces strict key ordering and exact child lastKey agreement
//   - proves uniform level depth (no mixed 'i' and data children)
//   - proves 100% of data blocks and 100% of index blocks in the section are
//     covered with zero missing or orphaned blocks.
func validateReftableIndexTree(secName string, sec *reftableSectionLayout) error {
	if sec.indexRoot == 0 {
		if len(sec.indexBlocks) != 0 {
			return fmt.Errorf("%w: unexpected index blocks in unindexed %s section", ErrReftableParse, secName)
		}
		return nil
	}
	if len(sec.indexBlocks) == 0 {
		return fmt.Errorf("%w: %s section specifies index offset %d but contains no index blocks", ErrReftableParse, secName, sec.indexRoot)
	}
	dataByPos := make(map[int]reftableBlockSpan, len(sec.dataBlocks))
	for _, db := range sec.dataBlocks {
		dataByPos[db.pos] = db
	}
	idxByPos := make(map[int]int, len(sec.indexBlocks))
	for k, ib := range sec.indexBlocks {
		idxByPos[ib.pos] = k
	}
	rootStart, ok := idxByPos[sec.indexRoot]
	if !ok {
		return fmt.Errorf("%w: %s section index offset %d does not match any index block", ErrReftableParse, secName, sec.indexRoot)
	}

	// Git writes 1 or more consecutive top-level 'i' blocks starting at
	// indexRoot (stopping level construction when the top level fits in a
	// small number of blocks, e.g. <= 3).
	curLevel := sec.indexBlocks[rootStart:]
	visited := make(map[int]bool, len(sec.indexBlocks))
	for _, blk := range curLevel {
		visited[blk.pos] = true
	}

	for depth := 0; ; depth++ {
		if depth > 64 {
			return fmt.Errorf("%w: %s section index tree exceeded max depth", ErrReftableParse, secName)
		}
		for k := 1; k < len(curLevel); k++ {
			if bytes.Compare(curLevel[k-1].lastKey, curLevel[k].firstKey) >= 0 {
				return fmt.Errorf("%w: non-increasing keys across %s index blocks at %d and %d", ErrReftableParse, secName, curLevel[k-1].pos, curLevel[k].pos)
			}
		}
		var (
			nextIdxLevel []reftableIndexBlock
			leafOffsets  []int
			prevChildPos = -1
			prevRecKey   []byte
		)
		for _, blk := range curLevel {
			if len(blk.records) == 0 {
				return fmt.Errorf("%w: empty %s index block at %d", ErrReftableParse, secName, blk.pos)
			}
			for _, rec := range blk.records {
				if prevRecKey != nil && bytes.Compare(prevRecKey, rec.lastKey) >= 0 {
					return fmt.Errorf("%w: non-increasing keys across %s index records in block %d", ErrReftableParse, secName, blk.pos)
				}
				prevRecKey = rec.lastKey
				if rec.childPos <= prevChildPos {
					return fmt.Errorf("%w: non-monotonic or overlapping %s index child offset %d (prev %d) in block %d", ErrReftableParse, secName, rec.childPos, prevChildPos, blk.pos)
				}
				prevChildPos = rec.childPos

				if childIdx, isIdx := idxByPos[rec.childPos]; isIdx {
					if len(leafOffsets) > 0 {
						return fmt.Errorf("%w: mixed index and data children at same level of %s index", ErrReftableParse, secName)
					}
					if rec.childPos >= blk.pos {
						return fmt.Errorf("%w: %s index child %d is not before parent %d", ErrReftableParse, secName, rec.childPos, blk.pos)
					}
					if visited[rec.childPos] {
						return fmt.Errorf("%w: cycle or duplicate reference to %s index block %d", ErrReftableParse, secName, rec.childPos)
					}
					visited[rec.childPos] = true
					child := sec.indexBlocks[childIdx]
					if !bytes.Equal(rec.lastKey, child.lastKey) {
						return fmt.Errorf("%w: %s index record key mismatch for child index block %d", ErrReftableParse, secName, rec.childPos)
					}
					nextIdxLevel = append(nextIdxLevel, child)
				} else if childData, isData := dataByPos[rec.childPos]; isData {
					if len(nextIdxLevel) > 0 {
						return fmt.Errorf("%w: mixed data and index children at same level of %s index", ErrReftableParse, secName)
					}
					if rec.childPos >= blk.pos {
						return fmt.Errorf("%w: %s data child %d is not before parent %d", ErrReftableParse, secName, rec.childPos, blk.pos)
					}
					if !bytes.Equal(rec.lastKey, childData.lastKey) {
						return fmt.Errorf("%w: %s index record key mismatch for data block %d", ErrReftableParse, secName, rec.childPos)
					}
					leafOffsets = append(leafOffsets, rec.childPos)
				} else {
					return fmt.Errorf("%w: %s index block %d references unknown child offset %d", ErrReftableParse, secName, blk.pos, rec.childPos)
				}
			}
		}

		if len(nextIdxLevel) > 0 {
			curLevel = nextIdxLevel
			continue
		}
		if len(leafOffsets) != len(sec.dataBlocks) {
			return fmt.Errorf("%w: %s index covers %d data blocks, expected %d", ErrReftableParse, secName, len(leafOffsets), len(sec.dataBlocks))
		}
		for i, off := range leafOffsets {
			if off != sec.dataBlocks[i].pos {
				return fmt.Errorf("%w: %s index leaf %d points to %d, expected data block %d", ErrReftableParse, secName, i, off, sec.dataBlocks[i].pos)
			}
		}
		break
	}

	if len(visited) != len(sec.indexBlocks) {
		return fmt.Errorf("%w: %s section has %d unreachable index block(s)", ErrReftableParse, secName, len(sec.indexBlocks)-len(visited))
	}
	return nil
}

func parseReftableRefSection(data []byte, hdr reftableHeader, secStart, secEnd int, filterRefs map[string]bool) (reftableSectionLayout, []reftableRefEntry, error) {
	sec := reftableSectionLayout{
		present:   true,
		start:     secStart,
		end:       secEnd,
		dataType:  'r',
		indexRoot: hdr.refIndexPos,
	}
	var refs []reftableRefEntry
	pos := secStart
	inIndex := false
	for pos < secEnd {
		ho := 0
		if pos == 0 {
			ho = hdr.hdrLen
		}
		if pos+ho+4 > secEnd {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: truncated reftable ref section block header at %d", ErrReftableParse, pos)
		}
		bType := data[pos+ho]
		if bType == 'i' {
			if hdr.refIndexPos == 0 || len(sec.dataBlocks) == 0 {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: unexpected reftable block type 'i' in ref section at %d", ErrReftableParse, pos)
			}
			inIndex = true
			ib, nextPos, err := parseReftableIndexBlock(data, pos, hdr.blockSize, secEnd)
			if err != nil {
				return reftableSectionLayout{}, nil, err
			}
			sec.indexBlocks = append(sec.indexBlocks, ib)
			pos = nextPos
			continue
		}
		if bType != 'r' || inIndex {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: unexpected reftable block type %q in ref section at %d", ErrReftableParse, bType, pos)
		}
		bLen := decodeUint24BE(data[pos+ho+1 : pos+ho+4])
		bEnd := pos + bLen
		if bLen < ho+4+2 || bEnd > secEnd {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: invalid reftable ref block length %d at %d", ErrReftableParse, bLen, pos)
		}
		raw := data[pos+ho+4 : bEnd]
		recEnd, restarts, err := parseReftableRestarts(raw, ho+4)
		if err != nil {
			return reftableSectionLayout{}, nil, fmt.Errorf("ref block at %d: %w", pos, err)
		}

		var (
			prevKey, curKey []byte
			firstKey        []byte
			restartIdx      int
		)
		for i := 0; i < recEnd; {
			isRestart := false
			if restartIdx < len(restarts) && i == restarts[restartIdx] {
				isRestart = true
				restartIdx++
			}
			pLenU, nextI, vErr := decodeReftableVarint(raw, i)
			if vErr != nil {
				return reftableSectionLayout{}, nil, vErr
			}
			i = nextI
			if isRestart && pLenU != 0 {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: reftable ref restart at %d has non-zero prefix len %d", ErrReftableParse, pos, pLenU)
			}
			slvt, nextI, vErr := decodeReftableVarint(raw, i)
			if vErr != nil {
				return reftableSectionLayout{}, nil, vErr
			}
			i = nextI
			sLenU := slvt >> 3
			vType := uint8(slvt & 7)
			if pLenU > uint64(len(prevKey)) || sLenU > uint64(recEnd-i) {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: invalid reftable ref key prefix/suffix lengths at %d", ErrReftableParse, pos)
			}
			curKey = append(curKey[:0], prevKey[:int(pLenU)]...)
			curKey = append(curKey, raw[i:i+int(sLenU)]...)
			i += int(sLenU)
			if len(curKey) == 0 {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: empty reftable ref key at %d", ErrReftableParse, pos)
			}
			if firstKey == nil {
				firstKey = append([]byte(nil), curKey...)
			} else if bytes.Compare(prevKey, curKey) >= 0 {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: non-increasing reftable ref keys at %d", ErrReftableParse, pos)
			}
			prevKey, curKey = curKey, prevKey

			uiDelta, nextI, vErr := decodeReftableVarint(raw, i)
			if vErr != nil {
				return reftableSectionLayout{}, nil, vErr
			}
			i = nextI
			if uiDelta > math.MaxUint64-hdr.minUpdateIndex {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: reftable ref update index overflow", ErrReftableParse)
			}
			ui := hdr.minUpdateIndex + uiDelta
			if ui > hdr.maxUpdateIndex {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: reftable ref update index %d exceeds max %d", ErrReftableParse, ui, hdr.maxUpdateIndex)
			}

			var oidHex, peeledHex, target string
			switch vType {
			case 0:
				// Deletion tombstone
			case 1:
				if i+hdr.hashLen > recEnd {
					return reftableSectionLayout{}, nil, fmt.Errorf("%w: truncated reftable OID", ErrReftableParse)
				}
				if filterRefs == nil || filterRefs[string(prevKey)] {
					oidHex = hex.EncodeToString(raw[i : i+hdr.hashLen])
				}
				i += hdr.hashLen
			case 2:
				if i+2*hdr.hashLen > recEnd {
					return reftableSectionLayout{}, nil, fmt.Errorf("%w: truncated reftable peeled OID", ErrReftableParse)
				}
				if filterRefs == nil || filterRefs[string(prevKey)] {
					oidHex = hex.EncodeToString(raw[i : i+hdr.hashLen])
					peeledHex = hex.EncodeToString(raw[i+hdr.hashLen : i+2*hdr.hashLen])
				}
				i += 2 * hdr.hashLen
			case 3:
				tLenU, nextI, vErr := decodeReftableVarint(raw, i)
				if vErr != nil {
					return reftableSectionLayout{}, nil, vErr
				}
				i = nextI
				if tLenU > uint64(recEnd-i) {
					return reftableSectionLayout{}, nil, fmt.Errorf("%w: truncated reftable symref target", ErrReftableParse)
				}
				if filterRefs == nil || filterRefs[string(prevKey)] {
					target = string(raw[i : i+int(tLenU)])
				}
				i += int(tLenU)
			default:
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: unsupported reftable ref value type %d", ErrReftableParse, vType)
			}

			if filterRefs == nil || filterRefs[string(prevKey)] {
				refs = append(refs, reftableRefEntry{
					name:        string(prevKey),
					updateIndex: ui,
					valType:     vType,
					oid:         oidHex,
					peeledOID:   peeledHex,
					target:      target,
				})
			}
		}
		if restartIdx != len(restarts) || firstKey == nil {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: reftable ref block restart/record mismatch at %d", ErrReftableParse, pos)
		}
		if len(sec.dataBlocks) > 0 && bytes.Compare(sec.dataBlocks[len(sec.dataBlocks)-1].lastKey, firstKey) >= 0 {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: non-increasing reftable ref block key order at %d", ErrReftableParse, pos)
		}
		sec.dataBlocks = append(sec.dataBlocks, reftableBlockSpan{
			pos:      pos,
			end:      bEnd,
			firstKey: firstKey,
			lastKey:  append([]byte(nil), prevKey...),
		})
		nextPos, err := advanceUncompressedBlock(data, pos, bLen, hdr.blockSize, secEnd)
		if err != nil {
			return reftableSectionLayout{}, nil, err
		}
		pos = nextPos
	}
	if len(sec.dataBlocks) == 0 {
		return reftableSectionLayout{}, nil, fmt.Errorf("%w: empty reftable ref section", ErrReftableParse)
	}
	if err := validateReftableIndexTree("ref", &sec); err != nil {
		return reftableSectionLayout{}, nil, err
	}
	return sec, refs, nil
}

func parseReftableObjSection(data []byte, hdr reftableHeader, secStart, secEnd int, refBlockSet map[int]bool) (reftableSectionLayout, error) {
	sec := reftableSectionLayout{
		present:   true,
		start:     secStart,
		end:       secEnd,
		dataType:  'o',
		indexRoot: hdr.objIndexPos,
	}
	pos := secStart
	inIndex := false
	for pos < secEnd {
		if pos+4 > secEnd {
			return reftableSectionLayout{}, fmt.Errorf("%w: truncated reftable obj section block header at %d", ErrReftableParse, pos)
		}
		bType := data[pos]
		if bType == 'i' {
			if hdr.objIndexPos == 0 || len(sec.dataBlocks) == 0 {
				return reftableSectionLayout{}, fmt.Errorf("%w: unexpected reftable block type 'i' in obj section at %d", ErrReftableParse, pos)
			}
			inIndex = true
			ib, nextPos, err := parseReftableIndexBlock(data, pos, hdr.blockSize, secEnd)
			if err != nil {
				return reftableSectionLayout{}, err
			}
			sec.indexBlocks = append(sec.indexBlocks, ib)
			pos = nextPos
			continue
		}
		if bType != 'o' || inIndex {
			return reftableSectionLayout{}, fmt.Errorf("%w: unexpected reftable block type %q in obj section at %d", ErrReftableParse, bType, pos)
		}
		bLen := decodeUint24BE(data[pos+1 : pos+4])
		bEnd := pos + bLen
		if bLen < 4+2 || bEnd > secEnd {
			return reftableSectionLayout{}, fmt.Errorf("%w: invalid reftable obj block length %d at %d", ErrReftableParse, bLen, pos)
		}
		raw := data[pos+4 : bEnd]
		recEnd, restarts, err := parseReftableRestarts(raw, 4)
		if err != nil {
			return reftableSectionLayout{}, fmt.Errorf("obj block at %d: %w", pos, err)
		}

		var (
			prevKey, curKey []byte
			firstKey        []byte
			restartIdx      int
		)
		for i := 0; i < recEnd; {
			isRestart := false
			if restartIdx < len(restarts) && i == restarts[restartIdx] {
				isRestart = true
				restartIdx++
			}
			pLenU, nextI, vErr := decodeReftableVarint(raw, i)
			if vErr != nil {
				return reftableSectionLayout{}, vErr
			}
			i = nextI
			if isRestart && pLenU != 0 {
				return reftableSectionLayout{}, fmt.Errorf("%w: reftable obj restart at %d has non-zero prefix len %d", ErrReftableParse, pos, pLenU)
			}
			slvt, nextI, vErr := decodeReftableVarint(raw, i)
			if vErr != nil {
				return reftableSectionLayout{}, vErr
			}
			i = nextI
			sLenU := slvt >> 3
			cnt := slvt & 7
			if pLenU > uint64(len(prevKey)) || sLenU > uint64(recEnd-i) {
				return reftableSectionLayout{}, fmt.Errorf("%w: invalid reftable obj key prefix/suffix lengths at %d", ErrReftableParse, pos)
			}
			curKey = append(curKey[:0], prevKey[:int(pLenU)]...)
			curKey = append(curKey, raw[i:i+int(sLenU)]...)
			i += int(sLenU)
			if len(curKey) != hdr.objIDLen {
				return reftableSectionLayout{}, fmt.Errorf("%w: invalid reftable obj key len %d (want %d) at %d", ErrReftableParse, len(curKey), hdr.objIDLen, pos)
			}
			if firstKey == nil {
				firstKey = append([]byte(nil), curKey...)
			} else if bytes.Compare(prevKey, curKey) >= 0 {
				return reftableSectionLayout{}, fmt.Errorf("%w: non-increasing reftable obj keys at %d", ErrReftableParse, pos)
			}
			prevKey, curKey = curKey, prevKey

			if cnt == 0 {
				cnt, nextI, vErr = decodeReftableVarint(raw, i)
				if vErr != nil {
					return reftableSectionLayout{}, vErr
				}
				i = nextI
			}
			if cnt > uint64(recEnd-i) {
				return reftableSectionLayout{}, fmt.Errorf("%w: reftable obj offset count %d exceeds record bounds at %d", ErrReftableParse, cnt, pos)
			}
			var curOff uint64
			for k := uint64(0); k < cnt; k++ {
				delta, nextI, vErr := decodeReftableVarint(raw, i)
				if vErr != nil {
					return reftableSectionLayout{}, vErr
				}
				i = nextI
				if k == 0 {
					curOff = delta
				} else {
					if delta == 0 || delta > math.MaxUint64-curOff {
						return reftableSectionLayout{}, fmt.Errorf("%w: invalid reftable obj offset delta at %d", ErrReftableParse, pos)
					}
					curOff += delta
				}
				if curOff > uint64(math.MaxInt) || !refBlockSet[int(curOff)] {
					return reftableSectionLayout{}, fmt.Errorf("%w: reftable obj record references unknown ref block offset %d", ErrReftableParse, curOff)
				}
			}
		}
		if restartIdx != len(restarts) || firstKey == nil {
			return reftableSectionLayout{}, fmt.Errorf("%w: reftable obj block restart/record mismatch at %d", ErrReftableParse, pos)
		}
		if len(sec.dataBlocks) > 0 && bytes.Compare(sec.dataBlocks[len(sec.dataBlocks)-1].lastKey, firstKey) >= 0 {
			return reftableSectionLayout{}, fmt.Errorf("%w: non-increasing reftable obj block key order at %d", ErrReftableParse, pos)
		}
		sec.dataBlocks = append(sec.dataBlocks, reftableBlockSpan{
			pos:      pos,
			end:      bEnd,
			firstKey: firstKey,
			lastKey:  append([]byte(nil), prevKey...),
		})
		nextPos, err := advanceUncompressedBlock(data, pos, bLen, hdr.blockSize, secEnd)
		if err != nil {
			return reftableSectionLayout{}, err
		}
		pos = nextPos
	}
	if len(sec.dataBlocks) == 0 {
		return reftableSectionLayout{}, fmt.Errorf("%w: empty reftable obj section", ErrReftableParse)
	}
	if err := validateReftableIndexTree("obj", &sec); err != nil {
		return reftableSectionLayout{}, err
	}
	return sec, nil
}

func parseReftableLogSection(data []byte, hdr reftableHeader, secStart, secEnd int, filterRefs map[string]bool) (reftableSectionLayout, []reftableLogEntry, error) {
	sec := reftableSectionLayout{
		present:   true,
		start:     secStart,
		end:       secEnd,
		dataType:  'g',
		indexRoot: hdr.logIndexPos,
	}
	var logs []reftableLogEntry
	pos := secStart
	inIndex := false
	for pos < secEnd {
		ho := 0
		if pos == 0 {
			ho = hdr.hdrLen
		}
		if pos+ho+4 > secEnd {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: truncated reftable log section block header at %d", ErrReftableParse, pos)
		}
		bType := data[pos+ho]
		if bType == 'i' {
			if hdr.logIndexPos == 0 || len(sec.dataBlocks) == 0 {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: unexpected reftable block type 'i' in log section at %d", ErrReftableParse, pos)
			}
			inIndex = true
			ib, nextPos, err := parseReftableIndexBlock(data, pos, hdr.blockSize, secEnd)
			if err != nil {
				return reftableSectionLayout{}, nil, err
			}
			sec.indexBlocks = append(sec.indexBlocks, ib)
			pos = nextPos
			continue
		}
		if bType != 'g' || inIndex {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: unexpected reftable block type %q in log section at %d", ErrReftableParse, bType, pos)
		}
		uncompLen := decodeUint24BE(data[pos+ho+1 : pos+ho+4])
		if uncompLen < ho+4+2 {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: invalid reftable log block length %d at %d", ErrReftableParse, uncompLen, pos)
		}
		wantUncomp := uncompLen - (ho + 4)
		compSlice := data[pos+ho+4 : secEnd]
		if len(compSlice) == 0 {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: truncated reftable log zlib stream at %d", ErrReftableParse, pos)
		}
		br := bytes.NewReader(compSlice)
		zr, zErr := zlib.NewReader(br)
		if zErr != nil {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: open reftable log zlib stream at %d: %v", ErrReftableParse, pos, zErr)
		}
		raw, rErr := io.ReadAll(io.LimitReader(zr, int64(wantUncomp)+1))
		cErr := zr.Close()
		if rErr != nil {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: decompress reftable log block at %d: %v", ErrReftableParse, pos, rErr)
		}
		if cErr != nil {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: verify reftable log zlib trailer at %d: %v", ErrReftableParse, pos, cErr)
		}
		if len(raw) != wantUncomp {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: reftable log block uncompressed length mismatch at %d (got %d, want %d)", ErrReftableParse, pos, len(raw), wantUncomp)
		}
		consumed := len(compSlice) - br.Len()
		if consumed <= 0 || pos+ho+4+consumed > secEnd {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: reftable log block made invalid forward progress at %d", ErrReftableParse, pos)
		}
		bEnd := pos + ho + 4 + consumed

		recEnd, restarts, err := parseReftableRestarts(raw, ho+4)
		if err != nil {
			return reftableSectionLayout{}, nil, fmt.Errorf("log block at %d: %w", pos, err)
		}

		var (
			prevKey, curKey []byte
			firstKey        []byte
			restartIdx      int
		)
		for i := 0; i < recEnd; {
			isRestart := false
			if restartIdx < len(restarts) && i == restarts[restartIdx] {
				isRestart = true
				restartIdx++
			}
			pLenU, nextI, vErr := decodeReftableVarint(raw, i)
			if vErr != nil {
				return reftableSectionLayout{}, nil, vErr
			}
			i = nextI
			if isRestart && pLenU != 0 {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: reftable log restart at %d has non-zero prefix len %d", ErrReftableParse, pos, pLenU)
			}
			slvt, nextI, vErr := decodeReftableVarint(raw, i)
			if vErr != nil {
				return reftableSectionLayout{}, nil, vErr
			}
			i = nextI
			sLenU := slvt >> 3
			vType := uint8(slvt & 7)
			if pLenU > uint64(len(prevKey)) || sLenU > uint64(recEnd-i) {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: invalid reftable log key prefix/suffix lengths at %d", ErrReftableParse, pos)
			}
			curKey = append(curKey[:0], prevKey[:int(pLenU)]...)
			curKey = append(curKey, raw[i:i+int(sLenU)]...)
			i += int(sLenU)
			if len(curKey) < 10 || curKey[len(curKey)-9] != 0 {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: invalid reftable log key framing at %d", ErrReftableParse, pos)
			}
			if firstKey == nil {
				firstKey = append([]byte(nil), curKey...)
			} else if bytes.Compare(prevKey, curKey) >= 0 {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: non-increasing reftable log keys at %d", ErrReftableParse, pos)
			}
			prevKey, curKey = curKey, prevKey

			refKeyBytes := prevKey[:len(prevKey)-9]
			revUI := binary.BigEndian.Uint64(prevKey[len(prevKey)-8:])
			ui := ^revUI
			if ui > hdr.maxUpdateIndex {
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: reftable log update index %d exceeds max %d", ErrReftableParse, ui, hdr.maxUpdateIndex)
			}

			switch vType {
			case 0:
				// Explicit log deletion tombstone
			case 1:
				if i+2*hdr.hashLen > recEnd {
					return reftableSectionLayout{}, nil, fmt.Errorf("%w: truncated reftable log OIDs", ErrReftableParse)
				}
				i += 2 * hdr.hashLen
				// committer name, email
				for field := 0; field < 2; field++ {
					fLen, nextI, vErr := decodeReftableVarint(raw, i)
					if vErr != nil {
						return reftableSectionLayout{}, nil, vErr
					}
					i = nextI
					if fLen > uint64(recEnd-i) {
						return reftableSectionLayout{}, nil, fmt.Errorf("%w: truncated reftable log committer field", ErrReftableParse)
					}
					i += int(fLen)
				}
				// timestamp varint + 2-byte tz offset
				_, nextI, vErr := decodeReftableVarint(raw, i)
				if vErr != nil {
					return reftableSectionLayout{}, nil, vErr
				}
				i = nextI
				if i+2 > recEnd {
					return reftableSectionLayout{}, nil, fmt.Errorf("%w: truncated reftable log tz offset", ErrReftableParse)
				}
				i += 2
				// log message
				mLen, nextI, vErr := decodeReftableVarint(raw, i)
				if vErr != nil {
					return reftableSectionLayout{}, nil, vErr
				}
				i = nextI
				if mLen > uint64(recEnd-i) {
					return reftableSectionLayout{}, nil, fmt.Errorf("%w: truncated reftable log message", ErrReftableParse)
				}
				i += int(mLen)
			default:
				return reftableSectionLayout{}, nil, fmt.Errorf("%w: unsupported reftable log value type %d", ErrReftableParse, vType)
			}

			if filterRefs == nil || filterRefs[string(refKeyBytes)] {
				logs = append(logs, reftableLogEntry{
					name:        string(refKeyBytes),
					updateIndex: ui,
					valType:     vType,
				})
			}
		}
		if restartIdx != len(restarts) || firstKey == nil {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: reftable log block restart/record mismatch at %d", ErrReftableParse, pos)
		}
		if len(sec.dataBlocks) > 0 && bytes.Compare(sec.dataBlocks[len(sec.dataBlocks)-1].lastKey, firstKey) >= 0 {
			return reftableSectionLayout{}, nil, fmt.Errorf("%w: non-increasing reftable log block key order at %d", ErrReftableParse, pos)
		}
		sec.dataBlocks = append(sec.dataBlocks, reftableBlockSpan{
			pos:      pos,
			end:      bEnd,
			firstKey: firstKey,
			lastKey:  append([]byte(nil), prevKey...),
		})
		// 'g' log blocks are never padded to block_size; the next block ('g' or 'i')
		// begins immediately after the compressed zlib stream.
		pos = bEnd
	}
	if len(sec.dataBlocks) == 0 {
		return reftableSectionLayout{}, nil, fmt.Errorf("%w: empty reftable log section", ErrReftableParse)
	}
	if err := validateReftableIndexTree("log", &sec); err != nil {
		return reftableSectionLayout{}, nil, err
	}
	return sec, logs, nil
}

// parseReftableLayoutAndRecords parses and structurally validates a complete
// Git reftable file (v1 or v2), separating binary layout validation from
// transition policy decisions. Every section (ref, obj, log) and every level of
// every 'i' index tree is fully validated regardless of filterRefs.
func parseReftableLayoutAndRecords(data []byte, filterRefs map[string]bool) (*reftableLayout, *reftableTableData, error) {
	hdr, err := parseReftableHeaderFooter(data)
	if err != nil {
		return nil, nil, err
	}
	layout := &reftableLayout{header: hdr}
	tbl := &reftableTableData{
		minUpdateIndex: hdr.minUpdateIndex,
		maxUpdateIndex: hdr.maxUpdateIndex,
	}
	if hdr.payloadEnd == hdr.hdrLen {
		return layout, tbl, nil
	}

	firstType := data[hdr.hdrLen]
	switch firstType {
	case 'r':
		if hdr.logPos == 0 && hdr.logIndexPos != 0 {
			return nil, nil, fmt.Errorf("%w: reftable log_index_offset %d set without log section", ErrReftableParse, hdr.logIndexPos)
		}
		refEnd := hdr.payloadEnd
		if hdr.objPos > 0 {
			refEnd = hdr.objPos
		} else if hdr.logPos > 0 {
			refEnd = hdr.logPos
		}
		if refEnd <= hdr.hdrLen {
			return nil, nil, fmt.Errorf("%w: invalid reftable ref section end %d", ErrReftableParse, refEnd)
		}
		if hdr.refIndexPos > 0 && (hdr.refIndexPos <= hdr.hdrLen || hdr.refIndexPos >= refEnd) {
			return nil, nil, fmt.Errorf("%w: reftable ref_index_offset %d out of ref section bounds (%d..%d)", ErrReftableParse, hdr.refIndexPos, hdr.hdrLen, refEnd)
		}

		refSec, refs, rErr := parseReftableRefSection(data, hdr, 0, refEnd, filterRefs)
		if rErr != nil {
			return nil, nil, rErr
		}
		layout.refs = refSec
		tbl.refs = refs

		if hdr.objPos > 0 {
			objEnd := hdr.payloadEnd
			if hdr.logPos > 0 {
				objEnd = hdr.logPos
			}
			if hdr.objPos >= objEnd {
				return nil, nil, fmt.Errorf("%w: invalid reftable obj section bounds [%d..%d)", ErrReftableParse, hdr.objPos, objEnd)
			}
			if hdr.objIndexPos > 0 && (hdr.objIndexPos <= hdr.objPos || hdr.objIndexPos >= objEnd) {
				return nil, nil, fmt.Errorf("%w: reftable obj_index_offset %d out of obj section bounds (%d..%d)", ErrReftableParse, hdr.objIndexPos, hdr.objPos, objEnd)
			}
			refBlockSet := make(map[int]bool, len(refSec.dataBlocks))
			for _, db := range refSec.dataBlocks {
				refBlockSet[db.pos] = true
			}
			objSec, oErr := parseReftableObjSection(data, hdr, hdr.objPos, objEnd, refBlockSet)
			if oErr != nil {
				return nil, nil, oErr
			}
			layout.objs = objSec
		}

		if hdr.logPos > 0 {
			if hdr.logPos <= hdr.hdrLen || hdr.logPos >= hdr.payloadEnd {
				return nil, nil, fmt.Errorf("%w: invalid reftable log_offset %d", ErrReftableParse, hdr.logPos)
			}
			if hdr.logIndexPos > 0 && (hdr.logIndexPos <= hdr.logPos || hdr.logIndexPos >= hdr.payloadEnd) {
				return nil, nil, fmt.Errorf("%w: reftable log_index_offset %d out of log section bounds (%d..%d)", ErrReftableParse, hdr.logIndexPos, hdr.logPos, hdr.payloadEnd)
			}
			logSec, logs, lErr := parseReftableLogSection(data, hdr, hdr.logPos, hdr.payloadEnd, filterRefs)
			if lErr != nil {
				return nil, nil, lErr
			}
			layout.logs = logSec
			tbl.logs = logs
		}

	case 'g':
		// Log-only table starting at offset 0 (first block header at hdrLen).
		if hdr.refIndexPos != 0 || hdr.objPos != 0 || hdr.objIDLen != 0 || hdr.objIndexPos != 0 || hdr.logPos != 0 {
			return nil, nil, fmt.Errorf("%w: unexpected non-zero section offsets in log-only reftable", ErrReftableParse)
		}
		if hdr.logIndexPos > 0 && (hdr.logIndexPos <= hdr.hdrLen || hdr.logIndexPos >= hdr.payloadEnd) {
			return nil, nil, fmt.Errorf("%w: reftable log_index_offset %d out of log-only bounds (%d..%d)", ErrReftableParse, hdr.logIndexPos, hdr.hdrLen, hdr.payloadEnd)
		}
		logSec, logs, lErr := parseReftableLogSection(data, hdr, 0, hdr.payloadEnd, filterRefs)
		if lErr != nil {
			return nil, nil, lErr
		}
		layout.logs = logSec
		tbl.logs = logs

	default:
		return nil, nil, fmt.Errorf("%w: unexpected reftable first block type %q", ErrReftableParse, firstType)
	}

	return layout, tbl, nil
}

func parseReftableFile(path string, filterRefs map[string]bool) (*reftableTableData, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: read reftable %q: %w", ErrReftableParse, path, err)
	}
	return parseReftableBytes(data, filterRefs)
}

func parseReftableBytes(data []byte, filterRefs map[string]bool) (*reftableTableData, error) {
	_, tbl, err := parseReftableLayoutAndRecords(data, filterRefs)
	if err != nil {
		return nil, err
	}
	return tbl, nil
}

// CaptureReftableStackSnapshot reads tables.list and parses the reftable stack
// to record the stack's max update_index and the exact capture-time update_index
// and value of every ref in protectedRefs.
func CaptureReftableStackSnapshot(tablesListPath string, protectedRefs []string) (*ReftableStackSnapshot, error) {
	if nonEmptyPath(tablesListPath) == "" {
		return nil, fmt.Errorf("%w: empty reftable tables.list path", ErrReftableParse)
	}
	filter := make(map[string]bool, len(protectedRefs))
	for _, r := range protectedRefs {
		if r != "" {
			filter[r] = true
		}
	}
	dir := filepath.Dir(tablesListPath)
	for attempt := 0; attempt < 4; attempt++ {
		info, err := fsident.Stat(tablesListPath)
		if err != nil {
			return nil, fmt.Errorf("stat %q: %w", tablesListPath, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%w: %q is a directory", ErrReftableParse, tablesListPath)
		}
		rawBytes, err := os.ReadFile(tablesListPath)
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", tablesListPath, err)
		}
		tables, err := parseTablesListBytes(rawBytes)
		if err != nil {
			return nil, err
		}
		baselines := make(map[string]ReftableRefBaseline, len(filter))
		var maxUI uint64
		retry := false
		for _, name := range tables {
			td, pErr := parseReftableFile(filepath.Join(dir, name), filter)
			if pErr != nil {
				if errors.Is(pErr, os.ErrNotExist) && attempt < 3 && !TablesListUnchanged(tablesListPath, info, rawBytes) {
					retry = true
					break
				}
				return nil, pErr
			}
			if td.maxUpdateIndex > maxUI {
				maxUI = td.maxUpdateIndex
			}
			for _, rec := range td.refs {
				if rec.valType == 0 {
					baselines[rec.name] = ReftableRefBaseline{Present: false, UpdateIndex: rec.updateIndex}
				} else {
					baselines[rec.name] = ReftableRefBaseline{
						Present:     true,
						UpdateIndex: rec.updateIndex,
						ValType:     rec.valType,
						OID:         rec.oid,
						PeeledOID:   rec.peeledOID,
						Target:      rec.target,
					}
				}
			}
		}
		if retry {
			continue
		}
		return &ReftableStackSnapshot{
			TablesListPath:  tablesListPath,
			TablesListInfo:  info,
			TablesListBytes: rawBytes,
			Tables:          tables,
			MaxUpdateIndex:  maxUI,
			ProtectedRefs:   baselines,
		}, nil
	}
	return nil, fmt.Errorf("reftable %q changed continuously during snapshot capture", tablesListPath)
}

func isStringSlicePrefix(prefix, full []string) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		if prefix[i] != full[i] {
			return false
		}
	}
	return true
}

// VerifySharedReftableTransition compares prev against the current tables.list
// on disk and proves that NO ref in protectedRefs was touched (even transiently
// via switch-and-restore or update-ref bounce, and even across geometric
// auto-compaction). Fails closed on any ambiguity, parse failure, rollback, or
// unborn-ref compaction.
func VerifySharedReftableTransition(prev *ReftableStackSnapshot, protectedRefs []string) (*ReftableStackSnapshot, error) {
	if prev == nil || nonEmptyPath(prev.TablesListPath) == "" {
		return nil, fmt.Errorf("%w: missing baseline reftable snapshot", ErrIdentityDrifted)
	}
	filter := make(map[string]bool, len(protectedRefs))
	for _, r := range protectedRefs {
		if r != "" {
			filter[r] = true
		}
	}
	dir := filepath.Dir(prev.TablesListPath)

	for attempt := 0; attempt < 4; attempt++ {
		curInfo, err := fsident.Stat(prev.TablesListPath)
		if err != nil {
			return nil, fmt.Errorf("%w: shared reftable %q unavailable: %w", ErrIdentityDrifted, prev.TablesListPath, err)
		}
		if curInfo.IsDir() {
			return nil, fmt.Errorf("%w: shared reftable %q is a directory: %w", ErrIdentityDrifted, prev.TablesListPath, ErrReftableParse)
		}
		curBytes, err := os.ReadFile(prev.TablesListPath)
		if err != nil {
			return nil, fmt.Errorf("%w: read shared reftable %q: %v", ErrIdentityDrifted, prev.TablesListPath, err)
		}
		if prev.TablesListInfo != nil && os.SameFile(prev.TablesListInfo, curInfo) && bytes.Equal(prev.TablesListBytes, curBytes) {
			return prev, nil
		}

		newTables, err := parseTablesListBytes(curBytes)
		if err != nil {
			return nil, fmt.Errorf("%w: parse shared reftable tables.list %q: %w", ErrIdentityDrifted, prev.TablesListPath, err)
		}
		nextMaxUI := prev.MaxUpdateIndex
		retry := false

		if isStringSlicePrefix(prev.Tables, newTables) {
			// Uncompacted append: inspect every newly appended .ref table!
			for _, name := range newTables[len(prev.Tables):] {
				td, pErr := parseReftableFile(filepath.Join(dir, name), filter)
				if pErr != nil {
					if errors.Is(pErr, os.ErrNotExist) && attempt < 3 && !TablesListUnchanged(prev.TablesListPath, curInfo, curBytes) {
						retry = true
						break
					}
					return nil, fmt.Errorf("%w: parse appended reftable %q: %w", ErrIdentityDrifted, name, pErr)
				}
				if td.maxUpdateIndex < prev.MaxUpdateIndex {
					return nil, fmt.Errorf("%w: appended reftable %q update_index regressed (%d < %d)", ErrIdentityDrifted, name, td.maxUpdateIndex, prev.MaxUpdateIndex)
				}
				if td.maxUpdateIndex > nextMaxUI {
					nextMaxUI = td.maxUpdateIndex
				}
				for _, rec := range td.refs {
					return nil, fmt.Errorf("%w: shared reftable updated protected ref %q (update_index=%d)", ErrIdentityDrifted, rec.name, rec.updateIndex)
				}
				for _, lg := range td.logs {
					return nil, fmt.Errorf("%w: shared reftable logged mutation for protected ref %q (update_index=%d)", ErrIdentityDrifted, lg.name, lg.updateIndex)
				}
			}
			if retry {
				continue
			}
		} else {
			// Auto-compaction occurred: parse the full new stack and prove every
			// protected ref STILL carries its exact capture-time update_index and
			// value, with zero ref or log records above prev.MaxUpdateIndex.
			for r := range filter {
				base := prev.ProtectedRefs[r]
				if !base.Present {
					// Full compaction can discard deletion tombstones for a
					// transiently created-and-deleted unborn ref: fail closed.
					return nil, fmt.Errorf("%w: shared reftable compacted while protecting unborn ref %q", ErrIdentityDrifted, r)
				}
			}
			var stackMaxUI uint64
			latest := make(map[string]ReftableRefBaseline, len(filter))
			for _, name := range newTables {
				td, pErr := parseReftableFile(filepath.Join(dir, name), filter)
				if pErr != nil {
					if errors.Is(pErr, os.ErrNotExist) && attempt < 3 && !TablesListUnchanged(prev.TablesListPath, curInfo, curBytes) {
						retry = true
						break
					}
					return nil, fmt.Errorf("%w: parse compacted reftable %q: %w", ErrIdentityDrifted, name, pErr)
				}
				if td.maxUpdateIndex > stackMaxUI {
					stackMaxUI = td.maxUpdateIndex
				}
				for _, rec := range td.refs {
					if rec.updateIndex > prev.MaxUpdateIndex {
						return nil, fmt.Errorf("%w: shared reftable mutated protected ref %q at update_index %d (> %d)", ErrIdentityDrifted, rec.name, rec.updateIndex, prev.MaxUpdateIndex)
					}
					if rec.valType == 0 {
						latest[rec.name] = ReftableRefBaseline{Present: false, UpdateIndex: rec.updateIndex}
					} else {
						latest[rec.name] = ReftableRefBaseline{
							Present:     true,
							UpdateIndex: rec.updateIndex,
							ValType:     rec.valType,
							OID:         rec.oid,
							PeeledOID:   rec.peeledOID,
							Target:      rec.target,
						}
					}
				}
				for _, lg := range td.logs {
					if lg.updateIndex > prev.MaxUpdateIndex {
						return nil, fmt.Errorf("%w: shared reftable logged mutation for protected ref %q at update_index %d (> %d)", ErrIdentityDrifted, lg.name, lg.updateIndex, prev.MaxUpdateIndex)
					}
				}
			}
			if retry {
				continue
			}
			if stackMaxUI < prev.MaxUpdateIndex {
				return nil, fmt.Errorf("%w: shared reftable update_index regressed (%d < %d)", ErrIdentityDrifted, stackMaxUI, prev.MaxUpdateIndex)
			}
			for r := range filter {
				base := prev.ProtectedRefs[r]
				cur, ok := latest[r]
				if !ok || !cur.Present || cur.UpdateIndex != base.UpdateIndex || cur.ValType != base.ValType || cur.OID != base.OID || cur.PeeledOID != base.PeeledOID || cur.Target != base.Target {
					return nil, fmt.Errorf("%w: protected ref %q baseline mismatch after reftable compaction", ErrIdentityDrifted, r)
				}
			}
			nextMaxUI = stackMaxUI
		}

		next := prev.clone()
		next.TablesListInfo = curInfo
		next.TablesListBytes = curBytes
		next.Tables = newTables
		next.MaxUpdateIndex = nextMaxUI
		return next, nil
	}
	return nil, fmt.Errorf("%w: shared reftable %q changed continuously during verification", ErrIdentityDrifted, prev.TablesListPath)
}
