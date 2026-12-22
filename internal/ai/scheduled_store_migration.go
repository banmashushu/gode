package ai

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"gode/internal/git"
)

func canonicalSchedulePath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	path := git.CanonicalPath(abs)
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
		if git.SamePath(alias, canonical) {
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
