package ai

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// isEmptyFSPath reports whether p is empty or consists solely of whitespace
// that does not correspond to an actual filesystem entry. Legitimate paths
// containing leading or trailing whitespace (e.g. ".../repo ") are preserved
// verbatim and never trimmed.
func isEmptyFSPath(p string) bool {
	if p == "" {
		return true
	}
	if strings.TrimSpace(p) == "" {
		_, err := os.Lstat(p)
		return err != nil
	}
	return false
}

func rawFSPath(p string) string {
	if isEmptyFSPath(p) {
		return ""
	}
	return p
}

func containsDotDot(p string) bool {
	for start := 0; start < len(p); {
		for start < len(p) && (os.IsPathSeparator(p[start]) || p[start] == '/') {
			start++
		}
		end := start
		for end < len(p) && !os.IsPathSeparator(p[end]) && p[end] != '/' {
			end++
		}
		if end > start && p[start:end] == ".." {
			return true
		}
		start = end
	}
	return false
}

// safeCleanFSPath cleans p without stripping leading/trailing whitespace and
// without lexically collapsing "<symlink>/.." into the wrong parent directory.
func safeCleanFSPath(p string) string {
	if isEmptyFSPath(p) {
		return ""
	}
	cleaned := filepath.Clean(p)
	if !containsDotDot(p) {
		return cleaned
	}
	if sameCanonicalWorkspaceDir(p, cleaned) {
		return cleaned
	}
	if canon := canonicalSchedulePath(p); canon != "" {
		return canon
	}
	return cleaned
}

// makeAbsRawPath makes p absolute without calling filepath.Clean, so any
// "<symlink>/.." segments remain intact for OS symlink resolution.
func makeAbsRawPath(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if runtime.GOOS == "windows" {
		if vol := filepath.VolumeName(p); vol != "" {
			if volBase, err := filepath.Abs(vol + "."); err == nil && volBase != "" {
				rest := p[len(vol):]
				if strings.HasSuffix(volBase, string(filepath.Separator)) {
					return volBase + rest
				}
				return volBase + string(filepath.Separator) + rest
			}
			return p
		}
		if os.IsPathSeparator(p[0]) {
			if wd, err := os.Getwd(); err == nil && wd != "" {
				if vol := filepath.VolumeName(wd); vol != "" {
					return vol + p
				}
			}
			return p
		}
	}
	wd, err := os.Getwd()
	if err != nil || wd == "" {
		return p
	}
	if strings.HasSuffix(wd, string(filepath.Separator)) {
		return wd + p
	}
	return wd + string(filepath.Separator) + p
}

// splitRawPathLast splits off the final raw path component without invoking
// filepath.Clean or filepath.Dir, preserving "<symlink>/.." prefixes and
// leading/trailing whitespace in component names.
func splitRawPathLast(p string) (parent, base string, ok bool) {
	volLen := len(filepath.VolumeName(p))
	rootEnd := volLen
	for rootEnd < len(p) && os.IsPathSeparator(p[rootEnd]) {
		rootEnd++
	}
	end := len(p)
	for end > rootEnd && os.IsPathSeparator(p[end-1]) {
		end--
	}
	if end <= rootEnd {
		return "", "", false
	}
	sep := end - 1
	for sep >= rootEnd && !os.IsPathSeparator(p[sep]) {
		sep--
	}
	base = p[sep+1 : end]
	if sep < rootEnd {
		parent = p[:rootEnd]
	} else {
		pEnd := sep
		for pEnd > rootEnd && os.IsPathSeparator(p[pEnd-1]) {
			pEnd--
		}
		parent = p[:pEnd]
	}
	if parent == "" {
		return "", "", false
	}
	return parent, base, true
}

func evalCanonicalRawPath(raw string) string {
	if resolved, err := filepath.EvalSymlinks(raw); err == nil {
		return filepath.Clean(resolved)
	}
	cur := raw
	var tail []string
	for {
		parent, base, ok := splitRawPathLast(cur)
		if !ok {
			return filepath.Clean(raw)
		}
		tail = append(tail, base)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func canonicalSchedulePath(p string) string {
	if isEmptyFSPath(p) {
		return ""
	}
	raw := makeAbsRawPath(p)
	if runtime.GOOS == "darwin" {
		// APFS can be either case-sensitive or case-insensitive. Resolve
		// symlinks (including "<symlink>/..") and recover exact on-disk
		// spelling in O(1) via realpath(3) before any lexical Clean.
		if fast, ok := darwinCanonicalPath(raw); ok {
			return fast
		}
	}
	path := evalCanonicalRawPath(raw)
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	if runtime.GOOS == "darwin" {
		// APFS can be either case-sensitive or case-insensitive. Recover the
		// directory entry's actual spelling via O(1) fcntl(F_GETPATH), falling
		// back to per-segment directory inspection only if F_GETPATH fails.
		if resolved, ok := canonicalDarwinPath(path); ok {
			return resolved
		}
		parent := string(filepath.Separator)
		for _, part := range strings.Split(strings.TrimPrefix(path, parent), parent) {
			if part == "" {
				continue
			}
			want := filepath.Join(parent, part)
			info, err := os.Stat(want)
			if err == nil {
				entries, _ := os.ReadDir(parent)
				for _, entry := range entries {
					if entry.Name() == part {
						break
					}
					if strings.EqualFold(entry.Name(), part) {
						match, err := entry.Info()
						if err == nil && os.SameFile(info, match) {
							part = entry.Name()
							break
						}
					}
				}
			}
			parent = filepath.Join(parent, part)
		}
		path = parent
	}
	return path
}

func legacyScheduleDirs(base, opened, canonical, dir string) []string {
	var dirs []string
	add := func(path string) {
		old := filepath.Join(base, workspaceHash(path))
		if old != dir && !slices.Contains(dirs, old) {
			dirs = append(dirs, old)
		}
	}
	add(opened)
	// macOS commonly supplies /var and /tmp through Finder, and /private/...
	// through the shell. Discover either historical spelling on first open.
	if runtime.GOOS == "darwin" && strings.HasPrefix(canonical, "/private/") {
		alias := strings.TrimPrefix(canonical, "/private")
		if sameCanonicalWorkspaceDir(alias, canonical) {
			add(alias)
		}
	}
	return dirs
}

// Called while tasks.lock is held. A legacy writer cannot make another claim
// after the version bump, but one already executing must finish on its own.
func (s *ScheduledStore) upgradeState(state *scheduleState) error {
	if state.Version >= scheduleStoreVersion {
		return nil
	}
	if slices.ContainsFunc(state.Runs, func(r ScheduledRun) bool { return r.Source == "" && r.Status == RunRunning }) {
		name := fmt.Sprintf("runner-v%d.lock", state.Version)
		if state.Version == 1 {
			name = "runner.lock"
		}
		lease, err := s.lock(name, false)
		if err != nil {
			return err
		}
		if lease == nil {
			return scheduleErrorf("an older Gode task is still running; retry after it finishes", "旧版 Gode 的任务仍在执行，请等待本轮完成后重试")
		}
		_ = lease.Close()
	}
	for i := range state.Tasks {
		task := &state.Tasks[i]
		if task.Permission == "" {
			task.SetPermission(task.EffectivePermission())
		}
	}
	state.Version = scheduleStoreVersion
	return nil
}

func (s *ScheduledStore) adoptLegacyState(state scheduleState, legacyDir string) (scheduleState, error) {
	sourceID := filepath.Base(legacyDir)
	if slices.Contains(state.AdoptedFrom, sourceID) {
		return state, nil
	}
	if _, err := os.Stat(filepath.Join(legacyDir, "tasks.json")); errors.Is(err, os.ErrNotExist) {
		return state, nil
	} else if err != nil {
		return state, err
	}

	// Always lock the canonical directory first. Distinct aliases only ever
	// acquire their own old lock after that same canonical lock.
	old := ScheduledStore{dir: legacyDir}
	lock, err := old.lock("tasks.lock", true)
	if err != nil {
		return state, err
	}
	defer lock.Close()
	legacy, err := readScheduledState(old.dir)
	if err != nil {
		return state, err
	}
	targetID := filepath.Base(s.dir)
	if legacy.MigratedTo != "" && legacy.MigratedTo != targetID {
		return state, scheduleErrorf("schedule store %s was migrated to a different workspace (%s)", "任务存储 %s 已迁移至另一个工作区（%s）", old.dir, legacy.MigratedTo)
	}
	if len(legacy.Tasks) == 0 && len(legacy.Runs) == 0 && legacy.RetentionDays == 0 {
		return state, nil
	}
	if len(state.Tasks) > 0 || len(state.Runs) > 0 || state.RetentionDays != 0 {
		return state, scheduleErrorf("both schedule stores contain data; reconcile %s and %s before running tasks", "两处任务存储均有记录，请先核对 %s 和 %s，再启动任务", s.dir, old.dir)
	}
	if err := old.upgradeState(&legacy); err != nil {
		return state, err
	}
	// Disable old binaries before activating the canonical copy. Retain the old
	// data and its worktrees in place. The source/destination markers make a
	// partially completed migration safe to retry, including after task deletion.
	if legacy.MigratedTo == "" {
		legacy.MigratedTo = targetID
		if err := writeScheduledState(old.dir, legacy); err != nil {
			return state, err
		}
	}
	legacy.MigratedTo = ""
	legacy.AdoptedFrom = append(append([]string(nil), state.AdoptedFrom...), sourceID)
	if err := writeScheduledState(s.dir, legacy); err != nil {
		return state, err
	}
	return legacy, nil
}
