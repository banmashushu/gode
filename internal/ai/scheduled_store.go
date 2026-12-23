package ai

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gode/internal/config"
	"gode/internal/filereplace"
	"gode/internal/ipc"
)

type ScheduleExecutionTarget string

const (
	ScheduleWorkspace ScheduleExecutionTarget = "workspace"
	ScheduleWorktree  ScheduleExecutionTarget = "worktree"
)

type ScheduleFrequency string

const (
	ScheduleOnce   ScheduleFrequency = "once"
	ScheduleDaily  ScheduleFrequency = "daily"
	ScheduleWeekly ScheduleFrequency = "weekly"
	ScheduleSource ScheduleFrequency = "source"
)

// ScheduledTask stores the prompt and assistant settings independently of the chat it was created in.
type ScheduledTask struct {
	Permission      SchedulePermission      `json:"permission,omitempty"`
	ExecutionTarget ScheduleExecutionTarget `json:"execution_target,omitempty"`
	ID              string                  `json:"id"`
	Name            string                  `json:"name"`
	Prompt          string                  `json:"prompt"`
	BackendID       string                  `json:"backend_id"`
	Model           string                  `json:"model,omitempty"`
	Effort          string                  `json:"effort,omitempty"`
	ServiceTier     string                  `json:"service_tier,omitempty"`
	ScopeRoot       string                  `json:"scope_root,omitempty"`
	Mode            AgentMode               `json:"mode"`
	Approval        ApprovalPolicy          `json:"approval"`
	Frequency       ScheduleFrequency       `json:"frequency"`
	FirstAt         time.Time               `json:"first_at"`
	NextAt          time.Time               `json:"next_at"`
	Enabled         bool                    `json:"enabled"`
	Source          string                  `json:"source,omitempty"`
	ExternalID      string                  `json:"external_id,omitempty"`
	SourceSchedule  string                  `json:"source_schedule,omitempty"`
	LocalSourceRule string                  `json:"local_source_rule,omitempty"`
	SourceWorkspace string                  `json:"source_workspace,omitempty"`
	ChatProposalID  string                  `json:"chat_proposal_id,omitempty"`
}

func (t ScheduledTask) Origin() string {
	if t.Source != "" {
		return t.Source
	}
	return "gode"
}

type RunStatus string

const (
	RunRunning     RunStatus = "running"
	RunSucceeded   RunStatus = "succeeded"
	RunFailed      RunStatus = "failed"
	RunInterrupted RunStatus = "interrupted"
	RunUnknown     RunStatus = "unknown"
	RunSkipped     RunStatus = "skipped"
)

type ScheduledRun struct {
	ExecutionRoot string    `json:"execution_root,omitempty"`
	ID            string    `json:"id"`
	TaskID        string    `json:"task_id"`
	TaskName      string    `json:"task_name"`
	TaskSource    string    `json:"task_source,omitempty"`
	SessionID     string    `json:"session_id"`
	ScheduledAt   time.Time `json:"scheduled_at"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	Status        RunStatus `json:"status"`
	Error         string    `json:"error,omitempty"`
	ErrorZh       string    `json:"error_zh,omitempty"` // present only for Gode-generated messages
	Source        string    `json:"source,omitempty"`
	ExternalID    string    `json:"external_id,omitempty"`
	TranscriptID  string    `json:"transcript_id,omitempty"`
	Summary       string    `json:"summary,omitempty"`
}

const scheduleStoreVersion = 4

type scheduleState struct {
	MigratedTo    string          `json:"migrated_to,omitempty"`
	AdoptedFrom   []string        `json:"adopted_from,omitempty"`
	RetentionDays int             `json:"retention_days,omitempty"`
	Version       int             `json:"version"`
	Tasks         []ScheduledTask `json:"tasks"`
	Runs          []ScheduledRun  `json:"runs"`
}

// ScheduledStore uses a per-workspace transaction lock for edits and a separate,
// long-lived runner lock. The OS releases both when the process exits.
type ScheduledStore struct {
	dir           string
	workspaceRoot string
	legacyDirs    []string
	runnerMu      sync.Mutex
	runner        *os.File
}

func NewScheduledStore(baseDir, workspaceRoot string) *ScheduledStore {
	if baseDir == "" {
		baseDir = filepath.Join(filepath.Dir(config.DefaultPath()), "ai_schedules")
	}
	baseDir = canonicalSchedulePath(baseDir)
	root := canonicalSchedulePath(workspaceRoot)
	store := &ScheduledStore{dir: filepath.Join(baseDir, workspaceHash(root)), workspaceRoot: root}
	store.legacyDirs = legacyScheduleDirs(baseDir, workspaceRoot, root, store.dir)
	return store
}

func (s *ScheduledStore) lock(name string, wait bool) (*os.File, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	locked, err := lockScheduleFile(f, wait)
	if !locked {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (s *ScheduledStore) read() (scheduleState, error) {
	state, err := readScheduledState(s.dir)
	if err == nil && state.MigratedTo != "" {
		err = scheduleErrorf("schedule store moved to %s", "定时任务存储已迁移至 %s", state.MigratedTo)
	}
	for _, dir := range s.legacyDirs {
		if err != nil {
			break
		}
		state, err = s.adoptLegacyState(state, dir)
	}
	return state, err
}

func readScheduledState(dir string) (scheduleState, error) {
	var state scheduleState
	raw, err := os.ReadFile(filepath.Join(dir, "tasks.json"))
	if errors.Is(err, os.ErrNotExist) {
		return scheduleState{Version: scheduleStoreVersion}, nil
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return state, scheduleErrorf("read scheduled tasks: %w", "读取定时任务失败：%w", err)
	}
	if state.Version < 1 || state.Version > scheduleStoreVersion {
		return state, scheduleErrorf("unsupported scheduled task file version %d", "不支持的定时任务文件版本 %d", state.Version)
	}
	return state, nil
}

func (s *ScheduledStore) update(change func(*scheduleState) (bool, error)) error {
	return s.updateContext(context.Background(), change)
}

func (s *ScheduledStore) updateContext(ctx context.Context, change func(*scheduleState) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lock, err := s.lock("tasks.lock", true)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	state, err := s.read()
	if err != nil {
		return err
	}
	// Older runners ignore some execution restrictions. The shared transaction lock
	// prevents them from claiming newer tasks, and the version-specific runner lock
	// lets already-started legacy turns finish before the upgrade.
	upgrading := state.Version < scheduleStoreVersion
	if upgrading {
		if err := s.upgradeState(&state); err != nil {
			return err
		}
	}
	changed, err := change(&state)
	if err == nil && state.pruneHistory(time.Now()) {
		changed = true
	}
	if err != nil || (!changed && !upgrading) {
		return err
	}
	return writeScheduledStateContext(ctx, s.dir, state)
}

func writeScheduledState(dir string, state scheduleState) error {
	return writeScheduledStateContext(context.Background(), dir, state)
}

func writeScheduledStateContext(ctx context.Context, dir string, state scheduleState) error {
	f, err := os.CreateTemp(dir, ".tasks-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(state)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return filereplace.Rename(f.Name(), filepath.Join(dir, "tasks.json"))
}

func (s *ScheduledStore) Snapshot() ([]ScheduledTask, []ScheduledRun, error) {
	tasks, runs, _, err := s.SnapshotWithRetention()
	return tasks, runs, err
}

func (s *ScheduledStore) SnapshotWithRetention() ([]ScheduledTask, []ScheduledRun, int, error) {
	// Windows disallows replacing a file while os.ReadFile has it open.
	lock, err := s.lock("tasks.lock", true)
	if err != nil {
		return nil, nil, 0, err
	}
	state, err := s.read()
	_ = lock.Close() // Sort and filter the private snapshot outside the transaction.
	if err != nil {
		return nil, nil, 0, err
	}
	state.pruneHistory(time.Now())
	slices.SortStableFunc(state.Runs, func(a, b ScheduledRun) int {
		return runTime(b).Compare(runTime(a))
	})
	return state.Tasks, state.Runs, state.RetentionDays, nil
}

func runTime(run ScheduledRun) time.Time {
	if !run.StartedAt.IsZero() {
		return run.StartedAt
	}
	if !run.ScheduledAt.IsZero() {
		return run.ScheduledAt
	}
	return run.FinishedAt
}

func (s *ScheduledStore) SaveTask(task ScheduledTask) (ScheduledTask, error) {
	if err := task.applySchedulePermission(); err != nil {
		return ScheduledTask{}, err
	}
	if task.ExecutionTarget != "" && task.ExecutionTarget != ScheduleWorkspace && task.ExecutionTarget != ScheduleWorktree {
		return ScheduledTask{}, scheduleErrorf("unknown execution target %q", "未知的执行目录类型 %q", task.ExecutionTarget)
	}
	task.Name, task.Prompt = strings.TrimSpace(task.Name), strings.TrimSpace(task.Prompt)
	if task.Name == "" || task.Prompt == "" || strings.TrimSpace(task.BackendID) == "" {
		return ScheduledTask{}, scheduleErrorf("task name, prompt and backend are required", "请填写任务名称、指令并选择 AI 后端")
	}
	switch task.Frequency {
	case ScheduleOnce, ScheduleDaily, ScheduleWeekly:
		if task.FirstAt.IsZero() {
			return ScheduledTask{}, scheduleErrorf("first run time is required", "请填写首次执行时间")
		}
	case ScheduleSource:
		if task.ID == "" {
			return ScheduledTask{}, scheduleErrorf("only an imported task can use a source schedule", "只有导入的任务可以采用来源排期")
		}
	default:
		return ScheduledTask{}, scheduleErrorf("invalid schedule frequency %q", "无效的执行频率 %q", task.Frequency)
	}
	err := s.update(func(state *scheduleState) (bool, error) {
		if task.ID == "" {
			// A chat card can be confirmed concurrently in two windows or replayed after restart.
			if task.ChatProposalID != "" {
				for _, existing := range state.Tasks {
					if existing.ChatProposalID == task.ChatProposalID {
						task = existing
						return false, nil
					}
				}
			}
			task.ID = NewSessionID()
			task.FirstAt = task.FirstAt.In(time.Local)
			task.NextAt = task.FirstAt
			state.Tasks = append(state.Tasks, task)
			return true, nil
		}
		i := taskIndex(state, task.ID)
		if i < 0 {
			return false, scheduleErrorf("scheduled task %q does not exist", "定时任务 %q 不存在", task.ID)
		}
		old := state.Tasks[i]
		task.Source, task.ExternalID = old.Source, old.ExternalID
		task.ChatProposalID = old.ChatProposalID
		task.SourceSchedule, task.SourceWorkspace = old.SourceSchedule, old.SourceWorkspace
		task.LocalSourceRule = ""
		if task.Frequency == ScheduleSource {
			task.FirstAt = time.Time{}
			task.NextAt = old.NextAt
			if old.Frequency == ScheduleSource {
				task.LocalSourceRule = old.LocalSourceRule
			}
			rule := task
			if rule.LocalSourceRule != "" {
				rule.SourceSchedule = rule.LocalSourceRule
			}
			if !rule.SupportsSourceSchedule() {
				return false, scheduleErrorf("unsupported source schedule", "不支持此来源排期")
			}
			if !task.Enabled {
				task.NextAt = time.Time{}
			} else if !old.Enabled || old.Frequency != ScheduleSource || task.NextAt.IsZero() {
				if err := s.resumeSchedule(&task, time.Now()); err != nil {
					return false, err
				}
			}
		} else if !old.FirstAt.Equal(task.FirstAt) || old.Frequency != task.Frequency {
			task.FirstAt = task.FirstAt.In(time.Local)
			task.NextAt = task.FirstAt
		} else {
			task.NextAt = old.NextAt
			if task.Enabled && !old.Enabled {
				if err := s.resumeSchedule(&task, time.Now()); err != nil {
					return false, err
				}
			}
		}
		state.Tasks[i] = task
		return true, nil
	})
	if err != nil {
		return ScheduledTask{}, err
	}
	return task, nil
}

func taskIndex(state *scheduleState, id string) int {
	return slices.IndexFunc(state.Tasks, func(t ScheduledTask) bool { return t.ID == id })
}

// UpsertExternal imports a source task without enabling local execution. The
// source controls its provenance and run reports; local edits to the task survive refreshes.
func (s *ScheduledStore) UpsertExternal(task ScheduledTask, runs []ScheduledRun) error {
	return s.mergeExternal(context.Background(), task, runs, true)
}

// RefreshExternal ignores tasks that the user deleted or never imported.
func (s *ScheduledStore) RefreshExternal(task ScheduledTask, runs []ScheduledRun) error {
	return s.RefreshExternalContext(context.Background(), task, runs)
}

// RefreshExternalContext abandons a cancelled source scan even if it was waiting
// for another process to release the store lock.
func (s *ScheduledStore) RefreshExternalContext(ctx context.Context, task ScheduledTask, runs []ScheduledRun) error {
	return s.mergeExternal(ctx, task, runs, false)
}

func (s *ScheduledStore) mergeExternal(ctx context.Context, task ScheduledTask, runs []ScheduledRun, allowNew bool) error {
	task.Source = strings.TrimSpace(task.Source)
	task.ExternalID = strings.TrimSpace(task.ExternalID)
	if task.Source == "" || task.ExternalID == "" {
		return scheduleErrorf("external task source and ID are required", "导入任务需要来源和外部任务 ID")
	}
	for _, run := range runs {
		if strings.TrimSpace(run.ExternalID) == "" {
			return scheduleErrorf("external run ID is required", "导入执行记录需要外部执行 ID")
		}
	}
	return s.updateContext(ctx, func(state *scheduleState) (bool, error) {
		index := slices.IndexFunc(state.Tasks, func(t ScheduledTask) bool {
			return t.Source == task.Source && t.ExternalID == task.ExternalID
		})
		changed := false
		if index < 0 {
			if !allowNew {
				return false, nil
			}
			// Import a definition for review without accepting provider permissions.
			if task.Mode == ModeAsk || task.Mode == ModePlan || task.Approval == ApprovalReadOnly {
				task.SetPermission(ScheduleReadOnly)
			} else {
				task.SetPermission(ScheduleRequireApproval)
			}
			// Keep orphaned history attached when an explicitly deleted task is
			// imported again. IDs are scoped to the workspace's own store.
			digest := sha256.Sum256([]byte(task.Source + "\x00" + task.ExternalID))
			task.ID = fmt.Sprintf("external-%x", digest[:16])
			task.Enabled = false
			task.FirstAt, task.NextAt = time.Time{}, time.Time{}
			task.LocalSourceRule, task.Frequency = "", ""
			if task.SupportsSourceSchedule() {
				task.Frequency = ScheduleSource
			}
			state.Tasks = append(state.Tasks, task)
			index = len(state.Tasks) - 1
			changed = true
		} else {
			old := &state.Tasks[index]
			before := *old
			if task.SourceSchedule != "" {
				old.SourceSchedule = task.SourceSchedule
			}
			if task.SourceWorkspace != "" {
				old.SourceWorkspace = task.SourceWorkspace
			}
			if old.LocalSourceRule == "" && !old.Enabled && (old.Frequency == "" || old.Frequency == ScheduleSource) {
				old.Frequency = ""
				if old.SupportsSourceSchedule() {
					old.Frequency = ScheduleSource
				}
			}
			changed = before != *old
		}
		stored := state.Tasks[index]
		byExternalID := make(map[string]int, len(runs))
		for i, run := range state.Runs {
			if run.TaskID == stored.ID && run.Source == stored.Source {
				byExternalID[run.ExternalID] = i
			}
		}
		cutoff := historyCutoff(time.Now(), state.RetentionDays)
		for _, incoming := range runs {
			i, exists := byExternalID[incoming.ExternalID]
			if !exists && expiredHistory(incoming, cutoff) {
				continue
			}
			if !exists {
				i = len(state.Runs)
				byExternalID[incoming.ExternalID] = i
				state.Runs = append(state.Runs, ScheduledRun{
					ID: NewSessionID(), TaskID: stored.ID, TaskName: stored.Name,
					Source: stored.Source, ExternalID: incoming.ExternalID, Status: RunUnknown,
				})
				changed = true
			}
			old := &state.Runs[i]
			before := *old
			old.TaskSource = stored.Source
			mergeExternalRun(old, incoming)
			if before != *old {
				changed = true
			}
		}
		return changed, nil
	})
}

func mergeExternalRun(run *ScheduledRun, incoming ScheduledRun) {
	if incoming.TaskName != "" {
		run.TaskName = incoming.TaskName
	}
	if incoming.SessionID != "" {
		run.SessionID = incoming.SessionID
	}
	if incoming.TranscriptID != "" {
		run.TranscriptID = incoming.TranscriptID
	}
	if !incoming.StartedAt.IsZero() && !incoming.StartedAt.Equal(run.StartedAt) {
		run.StartedAt = incoming.StartedAt
	}
	if !incoming.ScheduledAt.IsZero() && !incoming.ScheduledAt.Equal(run.ScheduledAt) {
		run.ScheduledAt = incoming.ScheduledAt
	}
	// A partial or stale snapshot must not replace a known terminal outcome.
	switch incoming.Status {
	case RunSucceeded, RunSkipped, RunFailed, RunInterrupted:
		run.Status = incoming.Status
	case RunRunning:
		if run.Status != RunRunning && run.Status != RunUnknown {
			return
		}
		run.Status = RunRunning
	case RunUnknown:
		if run.Status == RunRunning {
			run.Status = RunUnknown
		} else if run.Status != RunUnknown {
			return
		}
	}
	if !incoming.FinishedAt.IsZero() && !incoming.FinishedAt.Equal(run.FinishedAt) {
		run.FinishedAt = incoming.FinishedAt
	}
	if incoming.Error != "" {
		run.Error = incoming.Error
	}
	if incoming.Summary != "" {
		run.Summary = incoming.Summary
	}
}

func (s *ScheduledStore) SetEnabled(id string, enabled bool, now time.Time) error {
	return s.SetEnabledChecked(id, enabled, now, nil)
}

// SetEnabledChecked validates the current stored settings under the same lock
// as activation so another window cannot change the backend between the two.
func (s *ScheduledStore) SetEnabledChecked(id string, enabled bool, now time.Time, validate func(ScheduledTask) error) error {
	return s.update(func(state *scheduleState) (bool, error) {
		i := taskIndex(state, id)
		if i < 0 {
			return false, scheduleErrorf("scheduled task %q does not exist", "定时任务 %q 不存在", id)
		}
		task := &state.Tasks[i]
		if task.Enabled == enabled {
			return false, nil
		}
		if enabled {
			if validate != nil {
				candidate := *task
				candidate.Enabled = true
				if err := validate(candidate); err != nil {
					return false, err
				}
			}
			if err := s.resumeSchedule(task, now); err != nil {
				return false, err
			}
		}
		task.Enabled = enabled
		return true, nil
	})
}

func (s *ScheduledStore) resumeSchedule(task *ScheduledTask, now time.Time) error {
	if task.Frequency == ScheduleSource {
		if strings.TrimSpace(s.workspaceRoot) == "" || strings.TrimSpace(task.Prompt) == "" || strings.TrimSpace(task.BackendID) == "" {
			return scheduleErrorf("a workspace, prompt and backend are required to enable a source schedule", "启用来源排期前，请确认工作区、任务指令和 AI 后端")
		}
		if task.LocalSourceRule == "" {
			task.LocalSourceRule = task.SourceSchedule
		}
		task.NextAt = nextSourceOccurrence(*task, now)
		if task.NextAt.IsZero() {
			return scheduleErrorf("source schedule has no supported future occurrence", "来源排期没有可执行的未来时间")
		}
		return nil
	}
	if task.FirstAt.IsZero() || task.Frequency == "" {
		return scheduleErrorf("configure a local schedule before enabling this task", "启用此任务前，请先配置本地排期")
	}
	if task.NextAt.After(now) {
		return nil
	}
	if task.Frequency == ScheduleOnce {
		return scheduleErrorf("set a new future time for this one-time task", "请为这个一次性任务设置新的未来执行时间")
	}
	_, task.NextAt = recurringSlots(*task, now, time.Local)
	return nil
}

func (s *ScheduledStore) DeleteTask(id string) error {
	return s.update(func(state *scheduleState) (bool, error) {
		i := taskIndex(state, id)
		if i < 0 {
			return false, nil
		}
		// After removing an external task we stop monitoring its live source.
		for j := range state.Runs {
			run := &state.Runs[j]
			if run.TaskID != id {
				continue
			}
			if run.TaskSource == "" {
				run.TaskSource = state.Tasks[i].Origin()
			}
			if run.Source != "" && run.Status == RunRunning {
				run.Status = RunUnknown
			}
		}
		state.Tasks = slices.Delete(state.Tasks, i, i+1)
		return true, nil
	})
}

// recurringSlots computes adjacent local calendar slots in constant time even
// after a long shutdown. A DST spring gap advances the missing time by the gap.
func recurringSlots(task ScheduledTask, now time.Time, location *time.Location) (previous, next time.Time) {
	local := now.In(location)
	first := task.FirstAt.In(location)
	// Use UTC only as a civil-date counter: even a completely skipped local
	// calendar date must advance when stepping to the next nominal slot.
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	step := 1
	if task.Frequency == ScheduleWeekly {
		step = 7
		daysSince := (int(day.Weekday()) - int(first.Weekday()) + 7) % 7
		day = day.AddDate(0, 0, -daysSince)
	}
	onDay := func(d time.Time) time.Time {
		h, m, sec := first.Clock()
		requested := time.Date(d.Year(), d.Month(), d.Day(), h, m, sec, first.Nanosecond(), time.UTC)
		at := time.Date(d.Year(), d.Month(), d.Day(), h, m, sec, first.Nanosecond(), location)
		actual := time.Date(at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), at.Second(), at.Nanosecond(), time.UTC)
		if gap := requested.Sub(actual); gap > 0 {
			at = at.Add(gap)
		}
		return at
	}
	for previous = onDay(day); previous.After(now); previous = onDay(day) {
		day = day.AddDate(0, 0, -step)
	}
	for {
		day = day.AddDate(0, 0, step)
		next = onDay(day)
		if next.After(now) {
			return previous, next
		}
		previous = next
	}
}

// AcquireRunner elects one window for the workspace. Only a newly elected owner
// may mark a previous owner's unfinished runs interrupted.
func (s *ScheduledStore) AcquireRunner(now time.Time) (bool, error) {
	s.runnerMu.Lock()
	defer s.runnerMu.Unlock()
	if s.runner != nil {
		return true, nil
	}
	lock, err := s.lock("runner-v4.lock", false)
	if err != nil || lock == nil {
		return false, err
	}
	err = s.update(func(state *scheduleState) (bool, error) {
		changed := false
		for i := range state.Runs {
			if run := &state.Runs[i]; run.Status == RunRunning && run.Source == "" {
				run.Status = RunInterrupted
				run.FinishedAt = now
				if filepath.IsLocal(run.ID) && filepath.Base(run.ID) == run.ID && run.ID != "." {
					if err := s.removeAbandonedEndpoints(run.ID, state.AdoptedFrom); err != nil {
						failure := scheduleErrorf("recover task socket: %w", "恢复任务套接字失败：%w", err)
						run.Error, run.ErrorZh = failure.Error(), ScheduleErrorText(failure, false)
					}
				}
				changed = true
			}
		}
		return changed, nil
	})
	if err != nil {
		_ = lock.Close()
		return false, err
	}
	s.runner = lock
	return true, nil
}

// Runs adopted from a path alias might have created their tool endpoint using
// the old store identity. Only ever probe keys belonging to this run.
func (s *ScheduledStore) removeAbandonedEndpoints(runID string, from []string) error {
	err := ipc.RemoveStaleSocket(filepath.Join(s.dir, "tools", runID))
	for _, id := range from {
		if len(id) == 16 && filepath.IsLocal(id) && filepath.Base(id) == id {
			err = errors.Join(err, ipc.RemoveStaleSocket(filepath.Join(filepath.Dir(s.dir), id, "tools", runID)))
		}
	}
	return err
}

func (s *ScheduledStore) ReleaseRunner() {
	s.runnerMu.Lock()
	defer s.runnerMu.Unlock()
	if s.runner != nil {
		_ = s.runner.Close()
		s.runner = nil
	}
}

// ClaimDue atomically records the run before any prompt can reach an AI backend.
// Recurring tasks coalesce missed slots to the latest due occurrence.
func (s *ScheduledStore) ClaimDue(now time.Time) (*ScheduledTask, *ScheduledRun, error) {
	s.runnerMu.Lock()
	defer s.runnerMu.Unlock()
	if s.runner == nil {
		return nil, nil, scheduleErrorf("scheduled task runner lock is required", "当前窗口尚未获得定时任务执行锁")
	}
	var claimed ScheduledTask
	var run ScheduledRun
	err := s.update(func(state *scheduleState) (bool, error) {
		if slices.ContainsFunc(state.Runs, func(run ScheduledRun) bool {
			return run.Source == "" && run.Status == RunRunning
		}) {
			return false, nil
		}
		index := -1
		for i, task := range state.Tasks {
			if task.Enabled && task.Frequency != "" && !task.NextAt.IsZero() && !task.NextAt.After(now) &&
				(index < 0 || task.NextAt.Before(state.Tasks[index].NextAt)) {
				index = i
			}
		}
		if index < 0 {
			return false, nil
		}
		t := &state.Tasks[index]
		claimed = *t
		scheduled := t.NextAt
		if t.Frequency == ScheduleOnce {
			t.Enabled = false
			t.NextAt = time.Time{}
		} else if t.Frequency == ScheduleSource {
			t.NextAt = nextSourceOccurrence(*t, now)
			t.Enabled = !t.NextAt.IsZero()
		} else {
			latest, next := recurringSlots(*t, now, time.Local)
			if latest.After(scheduled) {
				scheduled = latest
			}
			t.NextAt = next
		}
		if t.Enabled && !t.NextAt.After(now) {
			return false, scheduleErrorf("scheduled task %q has no advancing next occurrence", "定时任务 %q 无法计算下一次未来执行时间", t.Name)
		}
		run = ScheduledRun{
			ID: NewSessionID(), TaskID: t.ID, TaskName: t.Name, TaskSource: t.Origin(), SessionID: NewSessionID(),
			ScheduledAt: scheduled, StartedAt: now, Status: RunRunning,
		}
		if t.ExecutionTarget == ScheduleWorktree {
			// Persist the planned path with the claim. It survives a crash between checkout and the AI turn.
			run.ExecutionRoot = filepath.Join(s.dir, "worktrees", run.ID)
		}
		state.Runs = append(state.Runs, run)
		return true, nil
	})
	if err != nil || run.ID == "" {
		return nil, nil, err
	}
	return &claimed, &run, nil
}

func (s *ScheduledStore) FinishRun(id string, status RunStatus, detail string, now time.Time) error {
	return s.finishRun(id, status, detail, "", now)
}

func (s *ScheduledStore) finishRun(id string, status RunStatus, detail, detailZh string, now time.Time) error {
	switch status {
	case RunSucceeded, RunFailed, RunInterrupted:
	default:
		return scheduleErrorf("invalid final run status %q", "无效的执行结束状态 %q", status)
	}
	s.runnerMu.Lock()
	defer s.runnerMu.Unlock()
	if s.runner == nil {
		return scheduleErrorf("scheduled task runner lock is required", "当前窗口尚未获得定时任务执行锁")
	}
	return s.update(func(state *scheduleState) (bool, error) {
		for i := len(state.Runs) - 1; i >= 0; i-- {
			run := &state.Runs[i]
			if run.ID == id && run.Source == "" {
				if run.Status != RunRunning {
					return false, nil
				}
				run.Status, run.Error, run.ErrorZh, run.FinishedAt = status, detail, detailZh, now
				return true, nil
			}
		}
		return false, scheduleErrorf("scheduled run %q does not exist", "定时任务执行记录 %q 不存在", id)
	})
}
