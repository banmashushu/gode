package ai

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gode/internal/engine"
)

func TestCanonicalSchedulePathRecoversCaseAndMissingLeaf(t *testing.T) {
	root := t.TempDir()
	mixed := filepath.Join(root, "MixedCaseDir")
	if err := os.MkdirAll(mixed, 0o755); err != nil {
		t.Fatal(err)
	}
	want := canonicalSchedulePath(mixed)
	wantBase := "MixedCaseDir"
	if runtime.GOOS == "windows" {
		wantBase = "mixedcasedir"
	}
	if filepath.Base(want) != wantBase {
		t.Fatalf("expected %s basename, got %q", wantBase, want)
	}
	lower := filepath.Join(root, "mixedcasedir")
	if info1, err1 := os.Stat(mixed); err1 == nil {
		if info2, err2 := os.Stat(lower); err2 == nil && os.SameFile(info1, info2) {
			if got := canonicalSchedulePath(lower); got != want {
				t.Fatalf("case-insensitive canonicalSchedulePath(%q) = %q, want %q", lower, got, want)
			}
			missing := filepath.Join(lower, "future", "leaf")
			wantMissing := filepath.Join(want, "future", "leaf")
			if got := canonicalSchedulePath(missing); got != wantMissing {
				t.Fatalf("missing leaf canonicalSchedulePath(%q) = %q, want %q", missing, got, wantMissing)
			}
		}
	}
}

func TestScheduleAliasAdoptsOldStoreWithoutMovingWorktrees(t *testing.T) {
	base, real := canonicalSchedulePath(t.TempDir()), canonicalSchedulePath(t.TempDir())
	alias := filepath.Join(t.TempDir(), "project-link")
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	oldDir := filepath.Join(base, workspaceHash(alias))
	if err := os.MkdirAll(oldDir, 0700); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(oldDir, "worktrees", "old")
	if err := os.MkdirAll(worktree, 0700); err != nil {
		t.Fatal(err)
	}
	old := scheduleState{Version: 3, Tasks: []ScheduledTask{{ID: "a", Mode: ModePlan, Approval: ApprovalAuto}}, Runs: []ScheduledRun{{ID: "r", ExecutionRoot: worktree, Status: RunSucceeded}}}
	if err := writeScheduledState(oldDir, old); err != nil {
		t.Fatal(err)
	}
	byAlias := NewScheduledStore(base, alias)
	byReal := NewScheduledStore(base, real)
	if byAlias.dir != byReal.dir {
		t.Fatal("alias has a separate runner directory")
	}
	tasks, runs, err := byAlias.Snapshot()
	if err != nil || len(tasks) != 1 || tasks[0].Permission != ScheduleReadOnly || len(runs) != 1 || runs[0].ExecutionRoot != worktree {
		t.Fatalf("adoption: %+v %+v %v", tasks, runs, err)
	}
	if _, err := os.Stat(worktree); err != nil {
		t.Fatal(err)
	}
	if owner, err := byReal.AcquireRunner(time.Now()); !owner || err != nil {
		t.Fatalf("real lock: %v, %v", owner, err)
	}
	defer byReal.ReleaseRunner()
	if owner, err := byAlias.AcquireRunner(time.Now()); owner || err != nil {
		t.Fatalf("second owner: %v, %v", owner, err)
	}
	if err := byReal.DeleteTask("a"); err != nil {
		t.Fatal(err)
	}
	tasks, _, err = NewScheduledStore(base, alias).Snapshot()
	if err != nil || len(tasks) != 0 {
		t.Fatalf("migration resurrected a deleted task: %+v %v", tasks, err)
	}
	marker, err := readScheduledState(oldDir)
	if err != nil || marker.Version != scheduleStoreVersion || marker.MigratedTo != filepath.Base(byReal.dir) {
		t.Fatalf("old binary still allowed: %+v %v", marker, err)
	}
}

func TestScheduleDualAliasStoreReportsConflict(t *testing.T) {
	base, real := canonicalSchedulePath(t.TempDir()), canonicalSchedulePath(t.TempDir())
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Skip(err)
	}
	s := NewScheduledStore(base, alias)
	for _, dir := range []string{s.dir, filepath.Join(base, workspaceHash(alias))} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := writeScheduledState(dir, scheduleState{Version: 3, Tasks: []ScheduledTask{{ID: dir}}}); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := s.Snapshot()
	if err == nil || !strings.Contains(err.Error(), "both schedule stores") {
		t.Fatalf("conflict was hidden: %v", err)
	}
	for _, dir := range []string{s.dir, filepath.Join(base, workspaceHash(alias))} {
		data, err := readScheduledState(dir)
		if err != nil || len(data.Tasks) != 1 || data.Tasks[0].ID != dir {
			t.Fatalf("overwrote %s", dir)
		}
	}
}

func TestLegacySchedulePermissionsAlwaysUseGuard(t *testing.T) {
	root := t.TempDir()
	host, err := engine.New(root, "gui")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	manager := NewManager(host, NewSessionStore(t.TempDir()), nil)
	backend := &OpenAICompatBackend{}
	manager.RegisterBackend(backend)
	r := ScheduledRunner{root: root, manager: manager, store: NewScheduledStore(t.TempDir(), root)}
	for _, tc := range []struct {
		mode     AgentMode
		approval ApprovalPolicy
		want     SchedulePermission
	}{
		{ModePlan, ApprovalBypass, ScheduleReadOnly}, {ModeAsk, ApprovalAuto, ScheduleReadOnly}, {ModeAgent, ApprovalReadOnly, ScheduleReadOnly},
		{ModeAgent, ApprovalReview, ScheduleRequireApproval}, {ModeAgent, ApprovalAuto, ScheduleAutomatic}, {ModeAgent, ApprovalBypass, ScheduleAutomatic},
	} {
		task := ScheduledTask{BackendID: backend.ID(), Mode: tc.mode, Approval: tc.approval}
		env, err := r.prepareEnvironment(context.Background(), task, ScheduledRun{ID: "sample", SessionID: "demo"})
		if err != nil || env == nil || env.permission != tc.want || env.service.req.schedulePermission != tc.want {
			t.Fatalf("unbounded legacy task %+v, env=%+v, err=%v", task, env, err)
		}
		env.close()
	}
	for _, source := range []string{ExternalSourceClaude, ExternalSourceCodex} {
		if err := r.store.UpsertExternal(ScheduledTask{Source: source, ExternalID: "a", Mode: ModeAgent, Approval: ApprovalBypass}, nil); err != nil {
			t.Fatal(err)
		}
	}
	tasks, _, err := r.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.Permission != ScheduleRequireApproval || task.Approval != ApprovalReview || task.Enabled {
			t.Fatalf("provider granted permissions: %+v", task)
		}
	}
}

func TestScheduledSessionLoadsThroughWorkspaceAlias(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Skip(err)
	}
	st := NewSessionStore(t.TempDir())
	s := NewDraftSession(alias, "fixture", BackendOpenAICompat, "", ModeAsk, ApprovalReadOnly)
	s.Messages = []Message{{Role: "user", Text: "hello"}}
	if err := st.Save(s); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load(root, s.ID)
	if err != nil || got.ID != s.ID {
		t.Fatalf("prior session unavailable %v %v", got, err)
	}
	if _, err := st.Load(t.TempDir(), s.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unrelated workspace's session returned: %v", err)
	}
	if err := st.Delete(root, s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Load(alias, s.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("alias deletion missed its session: %v", err)
	}
}

func TestScheduleIdentityOnCaseInsensitiveFilesystem(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(t.TempDir(), "MixedCaseProject")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(filepath.Dir(root), "mixedcaseproject")
	info, err := os.Stat(alias)
	if err != nil {
		t.Skip("case-sensitive filesystem")
	}
	orig, err := os.Stat(root)
	if err != nil || !os.SameFile(info, orig) {
		t.Skip("case-sensitive filesystem")
	}
	if NewScheduledStore(base, root).dir != NewScheduledStore(base, alias).dir {
		t.Fatal("case variants received different runner locks")
	}
}

func TestV3ActiveRunMustFinishBeforeNormalization(t *testing.T) {
	s := NewScheduledStore(t.TempDir(), t.TempDir())
	old, err := s.lock("runner-v3.lock", false)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	state := scheduleState{Version: 3, Tasks: []ScheduledTask{{ID: "a", Mode: ModeAgent, Approval: ApprovalBypass}}, Runs: []ScheduledRun{{ID: "run", TaskID: "a", Status: RunRunning}}}
	if err := writeScheduledState(s.dir, state); err != nil {
		t.Fatal(err)
	}
	if owner, err := s.AcquireRunner(time.Now()); owner || err == nil {
		t.Fatalf("v4 interrupted a v3 run: %v %v", owner, err)
	}
	state.Runs[0].Status = RunSucceeded
	if err := writeScheduledState(s.dir, state); err != nil {
		t.Fatal(err)
	}
	if owner, err := s.AcquireRunner(time.Now()); !owner || err != nil {
		t.Fatalf("cannot upgrade completed v3 run: %v %v", owner, err)
	}
	defer s.ReleaseRunner()
	got, err := s.read()
	if err != nil || got.Version != scheduleStoreVersion || got.Tasks[0].Permission != ScheduleAutomatic || got.Tasks[0].Approval != ApprovalAuto || got.Runs[0].Status != RunSucceeded {
		t.Fatalf("unexpected migration: %+v %v", got, err)
	}
}
