package ai

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHubCrossWindowEffectiveReviewAccess(t *testing.T) {
	hub := NewHub("")
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo-a")
	repoB := filepath.Join(tmp, "repo-b")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}
	repoALink := filepath.Join(tmp, "repo-a-link")
	if err := os.Symlink(repoA, repoALink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	var notifications atomic.Int32
	unsub := hub.Subscribe(func() {
		notifications.Add(1)
	})
	defer unsub()

	// Window 1 opens repoA alone => AccessManage.
	hub.RegisterWindow("win-1", repoA)
	if got := hub.EffectiveReviewAccess(repoA, "win-1"); got != AccessManage {
		t.Fatalf("win-1 solo access = %q, want %q", got, AccessManage)
	}
	// Another window inspecting repoA gets AccessReadOnlyPreview.
	if got := hub.EffectiveReviewAccess(repoA, "win-2"); got != AccessReadOnlyPreview {
		t.Fatalf("win-2 preview access = %q, want %q", got, AccessReadOnlyPreview)
	}

	// Window 2 opens repoA via symlink alias => win-1 (first primary owner) KEEPS AccessManage; win-2 gets AccessReadOnlyPreview!
	hub.RegisterWindow("win-2", repoALink)
	if got := hub.OwnerWindowForRoot(repoA); got != "win-1" {
		t.Fatalf("OwnerWindowForRoot(repoA) = %q, want win-1", got)
	}
	if got := hub.EffectiveReviewAccess(repoA, "win-1"); got != AccessManage {
		t.Fatalf("win-1 primary owner access after win-2 opens same repo = %q, want %q", got, AccessManage)
	}
	if got := hub.EffectiveReviewAccess(repoA, "win-2"); got != AccessReadOnlyPreview {
		t.Fatalf("win-2 access while win-1 owns same repo = %q, want %q", got, AccessReadOnlyPreview)
	}

	// Window 2 switches to repoB => both windows own their respective repos.
	hub.RegisterWindow("win-2", repoB)
	if got := hub.EffectiveReviewAccess(repoA, "win-1"); got != AccessManage {
		t.Fatalf("win-1 access after win-2 moved to repoB = %q, want %q", got, AccessManage)
	}
	if got := hub.EffectiveReviewAccess(repoB, "win-2"); got != AccessManage {
		t.Fatalf("win-2 access on repoB = %q, want %q", got, AccessManage)
	}

	// Window 2 re-opens repoA (win-1 still owns it); when win-1 closes, win-2 immediately becomes owner.
	hub.RegisterWindow("win-2", repoA)
	if got := hub.EffectiveReviewAccess(repoA, "win-2"); got != AccessReadOnlyPreview {
		t.Fatalf("expected win-2 preview while win-1 still owns repoA, got %q", got)
	}
	hub.UnregisterWindow("win-1")
	if got := hub.EffectiveReviewAccess(repoA, "win-2"); got != AccessManage {
		t.Fatalf("win-2 access after win-1 unregistered = %q, want %q", got, AccessManage)
	}
	if notifications.Load() < 4 {
		t.Fatalf("expected subscriber notifications on window changes, got %d", notifications.Load())
	}
}

func TestHubTargetsPersistenceAndDeepClone(t *testing.T) {
	dir := t.TempDir()
	hub := NewHub(dir)
	if hub.Scheduler() == nil || hub.Delegations() == nil {
		t.Fatal("Hub must initialize Scheduler and Delegations")
	}

	spec := makeVerifiedWorktreeTarget("base-sha-hub")
	hub.UpsertTarget(spec)

	// Mutating original pointer after UpsertTarget must NOT affect stored copy.
	spec.Title = "mutated-outside"
	spec.BufferVersions["main.go"] = 999
	got := hub.Target(spec.TargetID)
	if got == nil || got.Title != "Refactor handler" || got.BufferVersions["main.go"] != 7 {
		t.Fatalf("Hub failed to clone target on upsert: %+v", got)
	}

	// Mutating returned pointer must NOT affect stored copy.
	got.Title = "mutated-getter"
	if again := hub.Target(spec.TargetID); again.Title != "Refactor handler" {
		t.Fatalf("Hub failed to clone target on read: %q", again.Title)
	}

	// Reload fresh Hub from persistDir and verify target round-trips completely.
	reloaded := NewHub(dir)
	all := reloaded.Targets()
	if len(all) != 1 || all[0].TargetID != spec.TargetID || !all[0].IsDiskVerified("base-sha-hub") {
		t.Fatalf("reloaded targets mismatch: %+v", all)
	}

	// RemoveTarget persists deletion.
	reloaded.RemoveTarget(spec.TargetID)
	if reloaded.Target(spec.TargetID) != nil {
		t.Fatal("expected target to be removed")
	}
	reloaded2 := NewHub(dir)
	if len(reloaded2.Targets()) != 0 {
		t.Fatalf("expected 0 targets after persisted removal, got %d", len(reloaded2.Targets()))
	}
}

func TestHubSubscribeNoDeadlockAndConcurrency(t *testing.T) {
	hub := NewHub("")
	repo := t.TempDir()

	// Verify listener can safely re-enter Hub methods and unsubscribe itself without deadlocking.
	var calls atomic.Int32
	var unsub func()
	unsub = hub.Subscribe(func() {
		calls.Add(1)
		_ = hub.Targets()
		_ = hub.EffectiveReviewAccess(repo, "win-reentrant")
		unsub()
	})

	hub.RegisterWindow("win-reentrant", repo)
	hub.RegisterWindow("win-reentrant-2", repo)
	if calls.Load() != 1 {
		t.Fatalf("expected exactly 1 callback before self-unsubscribe, got %d", calls.Load())
	}

	// Concurrent stress test under -race.
	var wg sync.WaitGroup
	for i := range 8 {
		winID := "win-" + string(rune('a'+i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				u := hub.Subscribe(func() {
					_ = hub.EffectiveReviewAccess(repo, winID)
				})
				hub.RegisterWindow(winID, repo)
				tgt := makeVerifiedWorktreeTarget("base")
				tgt.TargetID = NewTargetID()
				hub.UpsertTarget(tgt)
				_ = hub.Targets()
				hub.RemoveTarget(tgt.TargetID)
				hub.UnregisterWindow(winID)
				u()
			}
		}()
	}
	wg.Wait()
}

func TestHubStartupReconcilesActiveAndQueuedTargets(t *testing.T) {
	dir := t.TempDir()
	hub := NewHub(dir)

	makeTarget := func(id string, st ExecutionState, ver int64) *TargetSpec {
		s := makeVerifiedWorktreeTarget("base-1")
		s.TargetID = id
		s.ExecState = st
		s.Version = ver
		s.UpdatedAt = time.Now().Add(-time.Minute)
		return s
	}

	hub.UpsertTarget(makeTarget("tgt-starting", ExecStarting, 1))
	hub.UpsertTarget(makeTarget("tgt-running", ExecRunning, 2))
	hub.UpsertTarget(makeTarget("tgt-stopping", ExecStopping, 3))
	hub.UpsertTarget(makeTarget("tgt-queued", ExecQueued, 4))
	hub.UpsertTarget(makeTarget("tgt-completed", ExecCompleted, 5))
	hub.UpsertTarget(makeTarget("tgt-failed", ExecFailed, 6))

	// Simulated process restart: NewHub(dir) MUST reconcile active/queued targets to ExecInterrupted and persist.
	reloaded := NewHub(dir)
	for _, tc := range []struct {
		id      string
		wantSt  ExecutionState
		wantVer int64
	}{
		{"tgt-starting", ExecInterrupted, 2},
		{"tgt-running", ExecInterrupted, 3},
		{"tgt-stopping", ExecInterrupted, 4},
		{"tgt-queued", ExecInterrupted, 5},
		{"tgt-completed", ExecCompleted, 5},
		{"tgt-failed", ExecFailed, 6},
	} {
		got := reloaded.Target(tc.id)
		if got == nil {
			t.Fatalf("missing target %s after reload", tc.id)
		}
		if got.ExecState != tc.wantSt || got.Version != tc.wantVer {
			t.Errorf("target %s after reload: state=%q ver=%d, want state=%q ver=%d",
				tc.id, got.ExecState, got.Version, tc.wantSt, tc.wantVer)
		}
	}

	// Second reload proves reconciliation was persisted to targets.json (no further version bumps).
	reloaded2 := NewHub(dir)
	if got := reloaded2.Target("tgt-running"); got == nil || got.ExecState != ExecInterrupted || got.Version != 3 {
		t.Fatalf("second reload tgt-running = %+v, want interrupted v3", got)
	}
}

func TestHubVersionCASAndPersistRollback(t *testing.T) {
	dir := t.TempDir()
	hub := NewHub(dir)

	v1 := makeVerifiedWorktreeTarget("base-cas")
	v1.TargetID = "tgt-cas"
	v1.RunID = "run-a"
	v1.Version = 1
	v1.Title = "v1"

	// CAS insert requires expectedVersion == 0.
	if err := hub.UpsertTargetCAS(v1, 1); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("CAS insert with expectedVersion=1 got %v, want ErrVersionConflict", err)
	}
	if err := hub.UpsertTargetCAS(v1, 0); err != nil {
		t.Fatalf("CAS insert with expectedVersion=0 failed: %v", err)
	}

	// CAS update v1 -> v2 succeeds; stale v1 overwrite MUST fail.
	v2 := v1.Clone()
	v2.Version = 2
	v2.Title = "v2"
	if err := hub.UpsertTargetCAS(v2, 1); err != nil {
		t.Fatalf("CAS v1->v2 failed: %v", err)
	}
	if err := hub.UpsertTargetCAS(v2, 1); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale CAS expectedVersion=1 got %v, want ErrVersionConflict", err)
	}

	// Stale version regression for same RunID MUST be rejected by UpsertTargetErr, UpsertTargetCAS, and UpsertTarget.
	if err := hub.UpsertTargetErr(v1); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("UpsertTargetErr v1 over v2 got %v, want ErrVersionConflict", err)
	}
	if err := hub.UpsertTargetCAS(v1, 2); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("UpsertTargetCAS v1 over v2 got %v, want ErrVersionConflict", err)
	}
	hub.UpsertTarget(v1)
	if got := hub.Target("tgt-cas"); got == nil || got.Version != 2 || got.Title != "v2" {
		t.Fatalf("UpsertTarget allowed stale v1 over v2: %+v", got)
	}

	// Different RunID MUST be rejected by UpsertTargetErr/UpsertTargetCAS; intentional rotation uses ReplaceTargetRun!
	newRun := v1.Clone()
	newRun.RunID = "run-b"
	newRun.Version = 3
	newRun.Title = "run-b-v3"
	if err := hub.UpsertTargetErr(newRun); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("UpsertTargetErr with different RunID got %v, want ErrVersionConflict", err)
	}
	if err := hub.ReplaceTargetRun(newRun, "run-a", 2); err != nil {
		t.Fatalf("ReplaceTargetRun failed: %v", err)
	}

	// Persist failure rollback: replace targets.json with a directory to force atomic rename EISDIR error.
	targetsFile := filepath.Join(dir, "targets.json")
	if err := os.Remove(targetsFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(targetsFile, 0o755); err != nil {
		t.Fatal(err)
	}

	var notified atomic.Int32
	unsub := hub.Subscribe(func() { notified.Add(1) })
	defer unsub()

	badUpdate := newRun.Clone()
	badUpdate.Version = 4
	badUpdate.Title = "should-rollback"
	if err := hub.UpsertTargetErr(badUpdate); err == nil {
		t.Fatal("expected persist error from UpsertTargetErr when targets.json is a directory")
	}
	if got := hub.Target("tgt-cas"); got == nil || got.Version != 3 || got.Title != "run-b-v3" {
		t.Fatalf("UpsertTargetErr did not roll back in-memory state on persist failure: %+v", got)
	}

	badInsert := makeVerifiedWorktreeTarget("base-cas")
	badInsert.TargetID = "tgt-new-rollback"
	if err := hub.UpsertTargetCAS(badInsert, 0); err == nil {
		t.Fatal("expected persist error from UpsertTargetCAS on insert")
	}
	if got := hub.Target("tgt-new-rollback"); got != nil {
		t.Fatalf("UpsertTargetCAS did not roll back inserted target on persist failure: %+v", got)
	}

	if err := hub.RemoveTargetErr("tgt-cas"); err == nil {
		t.Fatal("expected persist error from RemoveTargetErr")
	}
	if got := hub.Target("tgt-cas"); got == nil || got.Title != "run-b-v3" {
		t.Fatalf("RemoveTargetErr did not roll back deletion on persist failure: %+v", got)
	}
	if notified.Load() != 0 {
		t.Fatalf("failed persisted writes must not notify listeners, got %d", notified.Load())
	}
}

func TestHubMultiRootAccessAndCrossWindowAttention(t *testing.T) {
	hub := NewHub("")
	tmp := t.TempDir()
	rootA := filepath.Join(tmp, "root-a")
	rootB := filepath.Join(tmp, "root-b")
	rootC := filepath.Join(tmp, "root-c")
	for _, d := range []string{rootA, rootB, rootC} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	rootBLink := filepath.Join(tmp, "root-b-link")
	if err := os.Symlink(rootB, rootBLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	// Register multi-root window owning both rootA and rootB (with duplicate symlink).
	hub.RegisterWindowRoots("win-multi", []string{rootA, rootB, rootBLink})
	if roots := hub.WindowRoots("win-multi"); len(roots) != 2 {
		t.Fatalf("WindowRoots deduplicated len = %d, want 2 (%v)", len(roots), roots)
	}
	if got := hub.EffectiveReviewAccess(rootA, "win-other"); got != AccessReadOnlyPreview {
		t.Fatalf("win-other on rootA = %q, want %q", got, AccessReadOnlyPreview)
	}
	if got := hub.EffectiveReviewAccess(rootBLink, "win-other"); got != AccessReadOnlyPreview {
		t.Fatalf("win-other on secondary rootB symlink = %q, want %q", got, AccessReadOnlyPreview)
	}
	if got := hub.EffectiveReviewAccess(rootC, "win-other"); got != AccessManage {
		t.Fatalf("win-other on unowned rootC = %q, want %q", got, AccessManage)
	}
	if got := hub.EffectiveReviewAccess(rootB, "win-multi"); got != AccessManage {
		t.Fatalf("win-multi solo on its own secondary rootB = %q, want %q", got, AccessManage)
	}

	// Cross-window attention publishing, deep cloning, change-only notifications, and cleanup on unregister.
	var notifications atomic.Int32
	unsub := hub.Subscribe(func() { notifications.Add(1) })
	defer unsub()

	att1 := WindowAttention{
		WindowID:         "win-multi",
		PendingApprovals: 2,
		PendingQuestions: 1,
		SnoozedCount:     1,
		BlockedSessions:  map[string]string{"s1": "approval", "s2": "question"},
	}
	hub.PublishWindowAttention(att1)
	// Mutating caller map must not affect Hub state.
	att1.BlockedSessions["s1"] = "mutated"
	if notifications.Load() != 1 {
		t.Fatalf("expected 1 notification after first publish, got %d", notifications.Load())
	}
	// Publishing identical state does not spam listeners.
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-multi",
		PendingApprovals: 2,
		PendingQuestions: 1,
		SnoozedCount:     1,
		BlockedSessions:  map[string]string{"s1": "approval", "s2": "question"},
	})
	if notifications.Load() != 1 {
		t.Fatalf("expected no duplicate notification for unchanged attention, got %d", notifications.Load())
	}

	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-other",
		PendingApprovals: 1,
		PendingQuestions: 2,
		SnoozedCount:     3,
		BlockedSessions:  map[string]string{"s3": "snoozed"},
	})
	if notifications.Load() != 2 {
		t.Fatalf("expected 2 notifications after second window publish, got %d", notifications.Load())
	}

	atts := hub.WindowAttentions()
	if len(atts) != 2 || atts[0].WindowID != "win-multi" || atts[0].BlockedSessions["s1"] != "approval" {
		t.Fatalf("WindowAttentions = %+v", atts)
	}
	if pending, snoozed := hub.TotalCrossWindowAttention("win-multi"); pending != 3 || snoozed != 3 {
		t.Fatalf("TotalCrossWindowAttention(exclude win-multi) = (%d, %d), want (3, 3)", pending, snoozed)
	}
	if pending, snoozed := hub.TotalCrossWindowAttention("win-other"); pending != 3 || snoozed != 1 {
		t.Fatalf("TotalCrossWindowAttention(exclude win-other) = (%d, %d), want (3, 1)", pending, snoozed)
	}
	if pending, snoozed := hub.TotalCrossWindowAttention(""); pending != 6 || snoozed != 4 {
		t.Fatalf("TotalCrossWindowAttention(all) = (%d, %d), want (6, 4)", pending, snoozed)
	}

	// UnregisterWindow removes both roots AND attention and notifies listeners.
	hub.UnregisterWindow("win-multi")
	if got := hub.EffectiveReviewAccess(rootB, "win-other"); got != AccessManage {
		t.Fatalf("win-other on rootB after win-multi closed = %q, want %q", got, AccessManage)
	}
	if pending, snoozed := hub.TotalCrossWindowAttention("win-other"); pending != 0 || snoozed != 0 {
		t.Fatalf("expected win-multi attention cleaned up on UnregisterWindow, got (%d, %d)", pending, snoozed)
	}
	if notifications.Load() != 3 {
		t.Fatalf("expected notification on UnregisterWindow, got %d", notifications.Load())
	}
}

func TestHubRejectsEqualVersionOverwriteAndStaleRunID(t *testing.T) {
	dir := t.TempDir()
	hub := NewHub(dir)

	base := makeVerifiedWorktreeTarget("base-r2")
	base.TargetID = "tgt-eq"
	base.RunID = "run-1"
	base.Version = 5
	if err := hub.UpsertTargetCASRun(base, "", 0); err != nil {
		t.Fatalf("initial insert failed: %v", err)
	}

	// TestRound2VersionEquality: Writer A and Writer B both read v5.
	writerA := hub.Target("tgt-eq")
	writerB := hub.Target("tgt-eq")

	// Writer A marks CleanupPending (v6) and commits via CAS.
	writerA.CleanupState = CleanupPending
	writerA.Version = 6
	if err := hub.UpsertTargetCAS(writerA, 5); err != nil {
		t.Fatalf("writerA v5->v6 CAS failed: %v", err)
	}

	// Writer B also produces v6 (equal version!) trying to write CleanupNone -> MUST be rejected!
	writerB.CleanupState = CleanupNone
	writerB.Version = 6
	if err := hub.UpsertTargetErr(writerB); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("equal-version UpsertTargetErr got %v, want ErrVersionConflict", err)
	}
	if err := hub.UpsertTargetCAS(writerB, 5); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale expectedVersion CAS got %v, want ErrVersionConflict", err)
	}
	if err := hub.UpsertTargetCAS(writerB, 6); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("equal-version UpsertTargetCAS got %v, want ErrVersionConflict", err)
	}
	if err := hub.UpsertTargetCASRun(writerB, "run-1", 6); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("equal-version UpsertTargetCASRun got %v, want ErrVersionConflict", err)
	}
	if got := hub.Target("tgt-eq"); got == nil || got.CleanupState != CleanupPending || got.Version != 6 {
		t.Fatalf("CleanupPending was clobbered: %+v", got)
	}

	// TestPlusDelayedCompletion: delayed callback with stale RunID (even with higher Version!) MUST be rejected.
	staleRun := writerA.Clone()
	staleRun.RunID = "run-stale"
	staleRun.Version = 99
	staleRun.CleanupState = CleanupNone
	if err := hub.UpsertTargetErr(staleRun); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale RunID UpsertTargetErr got %v, want ErrVersionConflict", err)
	}
	if err := hub.UpsertTargetCAS(staleRun, 6); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale RunID UpsertTargetCAS got %v, want ErrVersionConflict", err)
	}
	if err := hub.UpsertTargetCASRun(staleRun, "run-1", 6); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale RunID UpsertTargetCASRun got %v, want ErrVersionConflict", err)
	}
	if err := hub.UpsertTargetCASRun(writerA, "run-wrong", 6); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("mismatched expectedRunID UpsertTargetCASRun got %v, want ErrVersionConflict", err)
	}

	// UpsertTargetCASRun succeeds when RunID, expectedVersion, and strict Version increment all match.
	v7 := hub.Target("tgt-eq")
	v7.CleanupState = CleanupFailed
	v7.Version = 7
	if err := hub.UpsertTargetCASRun(v7, "run-1", 6); err != nil {
		t.Fatalf("UpsertTargetCASRun v6->v7 failed: %v", err)
	}

	// ReplaceTargetRun validates expectedPrevRunID, expectedPrevVersion, and Version > current, with persist rollback.
	rotated := v7.Clone()
	rotated.RunID = "run-2"
	rotated.Version = 7 // non-increasing must fail
	if err := hub.ReplaceTargetRun(rotated, "run-1", 7); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("ReplaceTargetRun non-increasing version got %v, want ErrVersionConflict", err)
	}
	rotated.Version = 8
	if err := hub.ReplaceTargetRun(rotated, "run-wrong", 7); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("ReplaceTargetRun wrong prev RunID got %v, want ErrVersionConflict", err)
	}
	if err := hub.ReplaceTargetRun(rotated, "run-1", 6); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("ReplaceTargetRun wrong prev Version got %v, want ErrVersionConflict", err)
	}
	if err := hub.ReplaceTargetRun(rotated, "run-1", 7); err != nil {
		t.Fatalf("ReplaceTargetRun valid rotation failed: %v", err)
	}
	if got := hub.Target("tgt-eq"); got == nil || got.RunID != "run-2" || got.Version != 8 {
		t.Fatalf("after ReplaceTargetRun got %+v, want run-2 v8", got)
	}

	// Verify ReplaceTargetRun rolls back cleanly on persist failure.
	targetsFile := filepath.Join(dir, "targets.json")
	if err := os.Remove(targetsFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(targetsFile, 0o755); err != nil {
		t.Fatal(err)
	}
	rotatedFail := hub.Target("tgt-eq")
	rotatedFail.RunID = "run-3"
	rotatedFail.Version = 9
	if err := hub.ReplaceTargetRun(rotatedFail, "run-2", 8); err == nil {
		t.Fatal("expected persist error from ReplaceTargetRun")
	}
	if got := hub.Target("tgt-eq"); got == nil || got.RunID != "run-2" || got.Version != 8 {
		t.Fatalf("ReplaceTargetRun did not roll back on persist error: %+v", got)
	}
}

func TestHubRestartReconcilesVerifyingAndCleanupPending(t *testing.T) {
	dir := t.TempDir()
	existingWT := filepath.Join(t.TempDir(), "wt-still-there")
	if err := os.MkdirAll(existingWT, 0o755); err != nil {
		t.Fatal(err)
	}
	missingWT := filepath.Join(t.TempDir(), "wt-gone")

	hub := NewHub(dir)

	verifying := makeVerifiedWorktreeTarget("base-1")
	verifying.TargetID = "tgt-verifying"
	verifying.VerifyState = VerifyVerifying
	verifying.Version = 4
	hub.UpsertTarget(verifying)

	cleanupExists := makeVerifiedWorktreeTarget("base-1")
	cleanupExists.TargetID = "tgt-cleanup-exists"
	cleanupExists.Workdir = existingWT
	cleanupExists.CleanupState = CleanupPending
	cleanupExists.Availability = AvailAvailable
	cleanupExists.Version = 7
	hub.UpsertTarget(cleanupExists)

	cleanupMissing := makeVerifiedWorktreeTarget("base-1")
	cleanupMissing.TargetID = "tgt-cleanup-missing"
	cleanupMissing.Workdir = missingWT
	cleanupMissing.CleanupState = CleanupPending
	cleanupMissing.Availability = AvailAvailable
	cleanupMissing.Version = 9
	hub.UpsertTarget(cleanupMissing)

	// Simulated restart: reconcile VerifyVerifying -> VerifyStale (nil snapshot) and CleanupPending -> CleanupFailed.
	reloaded := NewHub(dir)

	gotV := reloaded.Target("tgt-verifying")
	if gotV == nil || gotV.VerifyState != VerifyStale || gotV.LastVerifySnapshot != nil || gotV.Version != 5 {
		t.Fatalf("reloaded verifying target = %+v, want VerifyStale, nil snapshot, v5", gotV)
	}

	gotCE := reloaded.Target("tgt-cleanup-exists")
	if gotCE == nil || gotCE.CleanupState != CleanupFailed || gotCE.CleanupErr != "上次清理因进程退出中断，请重新核对后重试" ||
		gotCE.Availability != AvailAvailable || gotCE.Version != 8 {
		t.Fatalf("reloaded cleanup-exists target = %+v, want CleanupFailed + AvailAvailable + v8", gotCE)
	}
	if _, err := os.Stat(existingWT); err != nil {
		t.Fatalf("startup reconciliation must NEVER auto-delete existing worktree: %v", err)
	}

	gotCM := reloaded.Target("tgt-cleanup-missing")
	if gotCM == nil || gotCM.CleanupState != CleanupFailed || gotCM.CleanupErr != "上次清理因进程退出中断，请重新核对后重试" ||
		gotCM.Availability != AvailMissing || gotCM.Version != 10 {
		t.Fatalf("reloaded cleanup-missing target = %+v, want CleanupFailed + AvailMissing + v10", gotCM)
	}

	// Second reload confirms reconciliation persisted with no further version bumps.
	reloaded2 := NewHub(dir)
	if got := reloaded2.Target("tgt-verifying"); got == nil || got.Version != 5 {
		t.Fatalf("second reload tgt-verifying = %+v, want v5", got)
	}
	if got := reloaded2.Target("tgt-cleanup-exists"); got == nil || got.Version != 8 {
		t.Fatalf("second reload tgt-cleanup-exists = %+v, want v8", got)
	}
	if got := reloaded2.Target("tgt-cleanup-missing"); got == nil || got.Version != 10 || got.Availability != AvailMissing {
		t.Fatalf("second reload tgt-cleanup-missing = %+v, want AvailMissing v10", got)
	}
}

func TestHubOwnerWindowPrimaryTakesPrecedenceOverSecondary(t *testing.T) {
	hub := NewHub("")
	tmp := t.TempDir()
	rootA := filepath.Join(tmp, "a-repo")
	rootB := filepath.Join(tmp, "b-repo")
	rootZ := filepath.Join(tmp, "z-repo")
	for _, d := range []string{rootA, rootB, rootZ} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// TestEdgeSharedRoot: Window 1 mounts [A, B] (A primary, B secondary); Window 2 mounts [B] (B primary).
	hub.RegisterWindowRoots("win-1", []string{rootA, rootB})
	hub.RegisterWindowRoots("win-2", []string{rootB})

	if owner := hub.OwnerWindowForRoot(rootB); owner != "win-2" {
		t.Fatalf("OwnerWindowForRoot(B) = %q, want win-2 (primary beats secondary)", owner)
	}
	if got := hub.EffectiveReviewAccess(rootB, "win-2"); got != AccessManage {
		t.Fatalf("win-2 access on primary B = %q, want %q", got, AccessManage)
	}
	if got := hub.EffectiveReviewAccess(rootB, "win-1"); got != AccessReadOnlyPreview {
		t.Fatalf("win-1 access on secondary B = %q, want %q", got, AccessReadOnlyPreview)
	}
	if owner := hub.OwnerWindowForRoot(rootA); owner != "win-1" {
		t.Fatalf("OwnerWindowForRoot(A) = %q, want win-1", owner)
	}
	if got := hub.EffectiveReviewAccess(rootA, "win-1"); got != AccessManage {
		t.Fatalf("win-1 access on primary A = %q, want %q", got, AccessManage)
	}
	if got := hub.EffectiveReviewAccess(rootA, "win-2"); got != AccessReadOnlyPreview {
		t.Fatalf("win-2 access on A = %q, want %q", got, AccessReadOnlyPreview)
	}

	// Primary root must follow input order (first non-empty root), NOT alphabetical order.
	hub.RegisterWindowRoots("win-3", []string{rootZ, rootA})
	if owner := hub.OwnerWindowForRoot(rootZ); owner != "win-3" {
		t.Fatalf("OwnerWindowForRoot(Z) = %q, want win-3 (first input root is primary despite z > a)", owner)
	}
	if owner := hub.OwnerWindowForRoot(rootA); owner != "win-1" {
		t.Fatalf("OwnerWindowForRoot(A) = %q, want win-1", owner)
	}

	// When primary owner win-2 closes, secondary mount win-1 deterministically becomes owner of B!
	hub.UnregisterWindow("win-2")
	if owner := hub.OwnerWindowForRoot(rootB); owner != "win-1" {
		t.Fatalf("OwnerWindowForRoot(B) after win-2 closed = %q, want win-1", owner)
	}
	if got := hub.EffectiveReviewAccess(rootB, "win-1"); got != AccessManage {
		t.Fatalf("win-1 access on B after win-2 closed = %q, want %q", got, AccessManage)
	}
}

func TestHubWindowAttentionPreservesSnoozedQuestionKindAndRepo(t *testing.T) {
	hub := NewHub("")
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo-a")
	repoB := filepath.Join(tmp, "repo-b")
	for _, d := range []string{repoA, repoB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	repoBLink := filepath.Join(tmp, "repo-b-link")
	if err := os.Symlink(repoB, repoBLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	var notifications atomic.Int32
	unsub := hub.Subscribe(func() { notifications.Add(1) })
	defer unsub()

	att := WindowAttention{
		WindowID:         "win-b8",
		PendingApprovals: 1,
		PendingQuestions: 0,
		SnoozedApprovals: 1,
		SnoozedQuestions: 2,
		BlockedSessions: map[string]string{
			"s-app":        "approval",
			"s-app-snooze": "approval_snoozed",
			"s-q-snooze":   "question_snoozed",
		},
		BlockedSessionRepos: map[string]string{
			"s-app":        repoA,
			"s-app-snooze": repoBLink,
			"s-q-snooze":   repoB,
		},
	}
	hub.PublishWindowAttention(att)
	// Mutating caller maps must not leak into Hub state.
	att.BlockedSessions["s-q-snooze"] = "mutated"
	att.BlockedSessionRepos["s-q-snooze"] = "/mutated"

	if notifications.Load() != 1 {
		t.Fatalf("expected 1 notification, got %d", notifications.Load())
	}

	atts := hub.WindowAttentions()
	if len(atts) != 1 {
		t.Fatalf("WindowAttentions len = %d, want 1", len(atts))
	}
	got := atts[0]
	if got.SnoozedApprovals != 1 || got.SnoozedQuestions != 2 || got.SnoozedCount != 3 {
		t.Fatalf("snoozed counts = (approvals=%d, questions=%d, total=%d), want (1, 2, 3)",
			got.SnoozedApprovals, got.SnoozedQuestions, got.SnoozedCount)
	}
	if got.BlockedSessions["s-app-snooze"] != "approval_snoozed" || got.BlockedSessions["s-q-snooze"] != "question_snoozed" {
		t.Fatalf("BlockedSessions did not preserve distinct snoozed kinds: %+v", got.BlockedSessions)
	}
	wantRepoB := canonicalDir(repoB)
	if got.BlockedSessionRepos["s-app"] != canonicalDir(repoA) ||
		got.BlockedSessionRepos["s-app-snooze"] != wantRepoB ||
		got.BlockedSessionRepos["s-q-snooze"] != wantRepoB {
		t.Fatalf("BlockedSessionRepos mismatch: %+v, want repoB=%q", got.BlockedSessionRepos, wantRepoB)
	}
	if pending, snoozed := hub.TotalCrossWindowAttention("win-other"); pending != 1 || snoozed != 3 {
		t.Fatalf("TotalCrossWindowAttention = (%d, %d), want (1, 3)", pending, snoozed)
	}

	// Publishing unchanged attention MUST NOT emit duplicate notifications.
	hub.PublishWindowAttention(got)
	if notifications.Load() != 1 {
		t.Fatalf("unchanged publish spammed listener: notifications=%d", notifications.Load())
	}

	// Changing ONLY BlockedSessionRepos MUST notify listeners.
	updated := got.Clone()
	updated.BlockedSessionRepos["s-q-snooze"] = repoA
	hub.PublishWindowAttention(updated)
	if notifications.Load() != 2 {
		t.Fatalf("changing BlockedSessionRepos did not notify: notifications=%d", notifications.Load())
	}
}

func TestHubRestartClearsActiveVerifyOpIDOnVerifyingTarget(t *testing.T) {
	dir := t.TempDir()
	hub := NewHub(dir)

	verifyingOp := NewVerifyOpID()
	verifying := makeVerifiedWorktreeTarget("base-p05")
	verifying.TargetID = "tgt-verifying-op"
	verifying.OriginBaseCommitSHA = "origin-p05-1"
	verifying.WorktreeInstanceID = "wt-inst-p05-1"
	verifying.VerifyState = VerifyVerifying
	verifying.ActiveVerifyOpID = verifyingOp
	verifying.Version = 3
	hub.UpsertTarget(verifying)

	passedOp := NewVerifyOpID()
	passed := makeVerifiedWorktreeTarget("base-p05")
	passed.TargetID = "tgt-passed-op"
	passed.OriginBaseCommitSHA = "origin-p05-2"
	passed.WorktreeInstanceID = "wt-inst-p05-2"
	passed.VerifyState = VerifyPassed
	passed.ActiveVerifyOpID = ""
	passed.LastVerifySnapshot.VerifyOpID = passedOp
	passed.Version = 6
	hub.UpsertTarget(passed)

	stray := makeVerifiedWorktreeTarget("base-p05")
	stray.TargetID = "tgt-stray-op"
	stray.VerifyState = VerifyFailed
	stray.ActiveVerifyOpID = NewVerifyOpID()
	stray.LastVerifySnapshot = nil
	stray.Version = 2
	hub.UpsertTarget(stray)

	// Simulated restart: verifying target becomes VerifyStale with ActiveVerifyOpID cleared and LastVerifySnapshot nil;
	// OriginBaseCommitSHA and WorktreeInstanceID are preserved; passed target keeps its snapshot VerifyOpID.
	reloaded := NewHub(dir)

	gotV := reloaded.Target("tgt-verifying-op")
	if gotV == nil {
		t.Fatal("missing tgt-verifying-op after reload")
	}
	if gotV.VerifyState != VerifyStale || gotV.ActiveVerifyOpID != "" || gotV.LastVerifySnapshot != nil || gotV.Version != 4 {
		t.Fatalf("reloaded verifying target = (state=%q op=%q snap=%v ver=%d), want (stale, empty, nil, 4)",
			gotV.VerifyState, gotV.ActiveVerifyOpID, gotV.LastVerifySnapshot, gotV.Version)
	}
	if gotV.OriginBaseCommitSHA != "origin-p05-1" || gotV.WorktreeInstanceID != "wt-inst-p05-1" {
		t.Fatalf("reloaded verifying target lost immutable fields: origin=%q inst=%q",
			gotV.OriginBaseCommitSHA, gotV.WorktreeInstanceID)
	}

	gotP := reloaded.Target("tgt-passed-op")
	if gotP == nil || gotP.VerifyState != VerifyPassed || gotP.Version != 6 ||
		gotP.LastVerifySnapshot == nil || gotP.LastVerifySnapshot.VerifyOpID != passedOp ||
		gotP.OriginBaseCommitSHA != "origin-p05-2" || gotP.WorktreeInstanceID != "wt-inst-p05-2" {
		t.Fatalf("reloaded passed target mismatch: %+v", gotP)
	}

	gotS := reloaded.Target("tgt-stray-op")
	if gotS == nil || gotS.VerifyState != VerifyFailed || gotS.ActiveVerifyOpID != "" || gotS.Version != 3 {
		t.Fatalf("reloaded stray-op target = (state=%q op=%q ver=%d), want (failed, empty, 3)",
			gotS.VerifyState, gotS.ActiveVerifyOpID, gotS.Version)
	}

	// Second reload confirms cleared ActiveVerifyOpID persisted cleanly with no extra version bumps.
	reloaded2 := NewHub(dir)
	if got := reloaded2.Target("tgt-verifying-op"); got == nil || got.ActiveVerifyOpID != "" || got.Version != 4 {
		t.Fatalf("second reload tgt-verifying-op = %+v, want empty op v4", got)
	}
	if got := reloaded2.Target("tgt-stray-op"); got == nil || got.ActiveVerifyOpID != "" || got.Version != 3 {
		t.Fatalf("second reload tgt-stray-op = %+v, want empty op v3", got)
	}
}

func TestHubDropsLateWindowAttentionAfterUnregisterAndStaleEpoch(t *testing.T) {
	hub := NewHub("")
	repoA := t.TempDir()
	repoB := t.TempDir()

	var notifications atomic.Int32
	unsub := hub.Subscribe(func() { notifications.Add(1) })
	defer unsub()

	// Unregistered window reports epoch 0.
	if ep := hub.WindowEpoch("win-1"); ep != 0 {
		t.Fatalf("unregistered WindowEpoch = %d, want 0", ep)
	}
	if ep := hub.WindowEpoch("   "); ep != 0 {
		t.Fatalf("blank WindowEpoch = %d, want 0", ep)
	}

	// Register win-1 -> receives monotonic epoch ep1 > 0.
	hub.RegisterWindowRoots("win-1", []string{repoA})
	ep1 := hub.WindowEpoch("win-1")
	if ep1 == 0 {
		t.Fatal("registered WindowEpoch must be > 0")
	}

	// Updating roots while still registered keeps the same registration epoch.
	hub.RegisterWindowRoots("win-1", []string{repoA, repoB})
	if got := hub.WindowEpoch("win-1"); got != ep1 {
		t.Fatalf("updating roots on active window changed epoch from %d to %d", ep1, got)
	}

	// Publishing attention with matching ep1 succeeds and notifies listeners.
	beforeNotify := notifications.Load()
	attEp1 := WindowAttention{
		WindowID:         "win-1",
		Epoch:            ep1,
		PendingApprovals: 2,
		BlockedSessions:  map[string]string{"s1": "approval"},
	}
	if cloned := attEp1.Clone(); cloned.Epoch != ep1 {
		t.Fatalf("WindowAttention.Clone lost Epoch: got %d, want %d", cloned.Epoch, ep1)
	}
	hub.PublishWindowAttention(attEp1)
	if notifications.Load() != beforeNotify+1 {
		t.Fatalf("expected notification for live ep1 publish, got %d (before=%d)", notifications.Load(), beforeNotify)
	}
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 2 {
		t.Fatalf("TotalCrossWindowAttention = %d, want 2", pending)
	}
	// Identical content publish with same epoch does not spam listeners.
	hub.PublishWindowAttention(attEp1)
	if notifications.Load() != beforeNotify+1 {
		t.Fatalf("duplicate content publish spammed listeners: got %d", notifications.Load())
	}

	// Unregister win-1: clears attention and resets live WindowEpoch to 0.
	hub.UnregisterWindow("win-1")
	if ep := hub.WindowEpoch("win-1"); ep != 0 {
		t.Fatalf("WindowEpoch after unregister = %d, want 0", ep)
	}
	if pending, snoozed := hub.TotalCrossWindowAttention("win-other"); pending != 0 || snoozed != 0 {
		t.Fatalf("attention not cleared on unregister: (%d, %d)", pending, snoozed)
	}

	// TestFourthLateAttention (Case 1): late publish with stale ep1 after UnregisterWindow MUST be dropped silently!
	afterUnregNotify := notifications.Load()
	hub.PublishWindowAttention(attEp1)
	if notifications.Load() != afterUnregNotify {
		t.Fatalf("dropped late ep1 publish must not notify listeners: got %d, want %d", notifications.Load(), afterUnregNotify)
	}
	if atts := hub.WindowAttentions(); len(atts) != 0 {
		t.Fatalf("late ep1 attention resurrected orphaned entry: %+v", atts)
	}

	// TestFourthLateAttention (Case 2): late publish with Epoch == 0 after UnregisterWindow MUST ALSO be dropped silently!
	attZero := WindowAttention{
		WindowID:         "win-1",
		Epoch:            0,
		PendingApprovals: 1,
		PendingQuestions: 1,
		BlockedSessions:  map[string]string{"s-late": "question"},
	}
	hub.PublishWindowAttention(attZero)
	if notifications.Load() != afterUnregNotify {
		t.Fatalf("dropped late epoch-0 publish must not notify listeners: got %d, want %d", notifications.Load(), afterUnregNotify)
	}
	if atts := hub.WindowAttentions(); len(atts) != 0 {
		t.Fatalf("late epoch-0 attention resurrected orphaned entry: %+v", atts)
	}

	// Backward compatibility: synthetic never-registered/never-unregistered window ID with Epoch == 0 is still accepted,
	// while a bogus non-zero Epoch for an unregistered window is dropped.
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-synthetic",
		Epoch:            999,
		PendingApprovals: 1,
	})
	if len(hub.WindowAttentions()) != 0 {
		t.Fatalf("non-zero epoch for unregistered synthetic window must be dropped: %+v", hub.WindowAttentions())
	}
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-synthetic",
		Epoch:            0,
		PendingApprovals: 1,
	})
	if pending, _ := hub.TotalCrossWindowAttention("win-1"); pending != 1 {
		t.Fatalf("synthetic epoch-0 window attention should be accepted for backwards compatibility, got pending=%d", pending)
	}
	// Once win-synthetic is unregistered, subsequent epoch-0 publishes for it are dropped too.
	hub.UnregisterWindow("win-synthetic")
	beforeSynthDrop := notifications.Load()
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-synthetic",
		Epoch:            0,
		PendingApprovals: 3,
	})
	if notifications.Load() != beforeSynthDrop || len(hub.WindowAttentions()) != 0 {
		t.Fatalf("post-unregister synthetic epoch-0 publish should be dropped, atts=%+v", hub.WindowAttentions())
	}

	// Re-registration assigns a strictly newer epoch ep2 > ep1.
	hub.RegisterWindowRoots("win-1", []string{repoB})
	ep2 := hub.WindowEpoch("win-1")
	if ep2 <= ep1 {
		t.Fatalf("re-registered WindowEpoch = %d, want > %d", ep2, ep1)
	}

	// Stale ep1 publish against re-registered win-1 MUST be dropped silently!
	beforeStaleDrop := notifications.Load()
	hub.PublishWindowAttention(attEp1)
	if notifications.Load() != beforeStaleDrop || len(hub.WindowAttentions()) != 0 {
		t.Fatalf("stale ep1 publish must be dropped after re-registration, atts=%+v", hub.WindowAttentions())
	}

	// Current ep2 publish MUST be accepted!
	attEp2 := WindowAttention{
		WindowID:         "win-1",
		Epoch:            ep2,
		PendingQuestions: 3,
		BlockedSessions:  map[string]string{"s2": "question"},
	}
	hub.PublishWindowAttention(attEp2)
	if notifications.Load() != beforeStaleDrop+1 {
		t.Fatalf("live ep2 publish did not notify listeners: got %d", notifications.Load())
	}
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 3 {
		t.Fatalf("TotalCrossWindowAttention after ep2 publish = %d, want 3", pending)
	}

	// Stale ep1 empty clear MUST NOT wipe out live ep2 attention!
	beforeStaleClear := notifications.Load()
	hub.PublishWindowAttention(WindowAttention{WindowID: "win-1", Epoch: ep1})
	if notifications.Load() != beforeStaleClear {
		t.Fatalf("stale ep1 clear must not notify listeners")
	}
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 3 {
		t.Fatalf("stale ep1 clear clobbered live ep2 attention: pending=%d, want 3", pending)
	}

	// Epoch-tracked / re-registered window MUST drop Epoch == 0 publishes silently!
	beforeZeroDrop := notifications.Load()
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-1",
		Epoch:            0,
		PendingApprovals: 4,
	})
	if notifications.Load() != beforeZeroDrop {
		t.Fatalf("epoch-0 publish on re-registered epoch-tracked window must not notify listeners")
	}
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 3 {
		t.Fatalf("epoch-0 publish on re-registered epoch-tracked window must be dropped, got pending=%d want 3", pending)
	}

	// Concurrent -race stress test racing register, unregister, and late attention publishes.
	var wg sync.WaitGroup
	for i := range 6 {
		wid := "race-win-" + string(rune('a'+i))
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 40 {
				hub.RegisterWindowRoots(wid, []string{repoA})
				ep := hub.WindowEpoch(wid)
				hub.PublishWindowAttention(WindowAttention{WindowID: wid, Epoch: ep, PendingApprovals: 1})
				hub.UnregisterWindow(wid)
				// Late stale publishes immediately after unregister must leave no orphan.
				hub.PublishWindowAttention(WindowAttention{WindowID: wid, Epoch: ep, PendingApprovals: 2})
				hub.PublishWindowAttention(WindowAttention{WindowID: wid, Epoch: 0, PendingApprovals: 2})
			}
		}()
		go func() {
			defer wg.Done()
			for range 40 {
				_ = hub.WindowAttentions()
				_, _ = hub.TotalCrossWindowAttention("")
				_ = hub.WindowEpoch(wid)
			}
		}()
	}
	wg.Wait()
	for i := range 6 {
		wid := "race-win-" + string(rune('a'+i))
		if hub.WindowEpoch(wid) != 0 {
			t.Fatalf("window %s still registered after race loop", wid)
		}
		for _, att := range hub.WindowAttentions() {
			if att.WindowID == wid {
				t.Fatalf("orphaned attention survived after unregister for %s: %+v", wid, att)
			}
		}
	}
}

func TestHubOwnershipEpochIncrementsOnWindowRegisterAndUnregister(t *testing.T) {
	hub := NewHub("")
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo-a")
	repoB := filepath.Join(tmp, "repo-b")
	for _, d := range []string{repoA, repoB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if got := hub.OwnershipEpoch(); got != 0 {
		t.Fatalf("initial OwnershipEpoch = %d, want 0", got)
	}

	// Register win-1 on repoA -> increments epoch.
	hub.RegisterWindow("win-1", repoA)
	e1 := hub.OwnershipEpoch()
	if e1 != 1 {
		t.Fatalf("OwnershipEpoch after first register = %d, want 1", e1)
	}

	// Idempotent re-registration with identical roots and primary root does NOT increment.
	hub.RegisterWindow("win-1", repoA)
	if got := hub.OwnershipEpoch(); got != e1 {
		t.Fatalf("idempotent RegisterWindow bumped OwnershipEpoch: got %d, want %d", got, e1)
	}

	// Adding a secondary root increments epoch.
	hub.RegisterWindowRoots("win-1", []string{repoA, repoB})
	e2 := hub.OwnershipEpoch()
	if e2 <= e1 {
		t.Fatalf("adding secondary root did not increment OwnershipEpoch: %d -> %d", e1, e2)
	}

	// Swapping primary root (same sorted root set, different windowPrimaryRoot) MUST increment epoch!
	hub.RegisterWindowRoots("win-1", []string{repoB, repoA})
	e3 := hub.OwnershipEpoch()
	if e3 <= e2 {
		t.Fatalf("changing primary root did not increment OwnershipEpoch: %d -> %d", e2, e3)
	}

	// Registering win-2 increments epoch.
	hub.RegisterWindow("win-2", repoA)
	e4 := hub.OwnershipEpoch()
	if e4 <= e3 {
		t.Fatalf("registering second window did not increment OwnershipEpoch: %d -> %d", e3, e4)
	}

	// Publishing attention does NOT alter ownership epoch.
	hub.PublishWindowAttention(WindowAttention{WindowID: "win-1", Epoch: hub.WindowEpoch("win-1"), PendingApprovals: 1})
	if got := hub.OwnershipEpoch(); got != e4 {
		t.Fatalf("PublishWindowAttention bumped OwnershipEpoch: got %d, want %d", got, e4)
	}

	// Unregistering an unknown window does NOT alter ownership epoch.
	hub.UnregisterWindow("win-does-not-exist")
	if got := hub.OwnershipEpoch(); got != e4 {
		t.Fatalf("UnregisterWindow(unknown) bumped OwnershipEpoch: got %d, want %d", got, e4)
	}

	// Unregistering win-1 increments epoch.
	hub.UnregisterWindow("win-1")
	e5 := hub.OwnershipEpoch()
	if e5 <= e4 {
		t.Fatalf("UnregisterWindow(win-1) did not increment OwnershipEpoch: %d -> %d", e4, e5)
	}

	// Duplicate UnregisterWindow(win-1) does NOT increment epoch again.
	hub.UnregisterWindow("win-1")
	if got := hub.OwnershipEpoch(); got != e5 {
		t.Fatalf("duplicate UnregisterWindow bumped OwnershipEpoch: got %d, want %d", got, e5)
	}

	// Unregistering win-2 increments epoch.
	hub.UnregisterWindow("win-2")
	e6 := hub.OwnershipEpoch()
	if e6 <= e5 {
		t.Fatalf("UnregisterWindow(win-2) did not increment OwnershipEpoch: %d -> %d", e5, e6)
	}

	// Concurrent -race monotonicity check.
	var wg sync.WaitGroup
	for i := range 6 {
		wid := "own-win-" + string(rune('a'+i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			var prev uint64
			for range 30 {
				hub.RegisterWindowRoots(wid, []string{repoA, repoB})
				cur := hub.OwnershipEpoch()
				if cur < prev {
					t.Errorf("OwnershipEpoch regressed: %d < %d", cur, prev)
				}
				prev = cur
				hub.UnregisterWindow(wid)
				cur = hub.OwnershipEpoch()
				if cur < prev {
					t.Errorf("OwnershipEpoch regressed after unregister: %d < %d", cur, prev)
				}
				prev = cur
			}
		}()
	}
	wg.Wait()
}

func TestR5RootOwnershipEpochIgnoresUnrelatedProjectAndDetectsTransientTakeover(t *testing.T) {
	// Nil Hub / nil TargetSpec / blank dir safety.
	var nilHub *Hub
	if got := nilHub.RootOwnershipEpoch("/tmp/repo"); got != 0 {
		t.Fatalf("nil Hub RootOwnershipEpoch = %d, want 0", got)
	}
	if rEp, wEp := nilHub.TargetOwnershipEpochs(nil); rEp != 0 || wEp != 0 {
		t.Fatalf("nil Hub TargetOwnershipEpochs = (%d, %d), want (0, 0)", rEp, wEp)
	}

	hub := NewHub("")
	if got := hub.RootOwnershipEpoch("   "); got != 0 {
		t.Fatalf("blank RootOwnershipEpoch = %d, want 0", got)
	}
	if rEp, wEp := hub.TargetOwnershipEpochs(nil); rEp != 0 || wEp != 0 {
		t.Fatalf("nil spec TargetOwnershipEpochs = (%d, %d), want (0, 0)", rEp, wEp)
	}

	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo")
	repoAPrefix := filepath.Join(tmp, "repo-extra") // shares prefix with repoA, MUST NOT overlap!
	repoOther := filepath.Join(tmp, "other-project")
	wtNested := filepath.Join(repoA, ".worktrees", "wt-nested")
	wtExternal := filepath.Join(tmp, "wt-external")
	for _, d := range []string{repoA, repoAPrefix, repoOther, wtNested, wtExternal} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	repoALink := filepath.Join(tmp, "repo-link")
	if err := os.Symlink(repoA, repoALink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	nestedSpec := makeVerifiedWorktreeTarget("base-r5")
	nestedSpec.RepoCanonicalID = repoA
	nestedSpec.Workdir = wtNested

	extSpec := makeVerifiedWorktreeTarget("base-r5")
	extSpec.RepoCanonicalID = repoA
	extSpec.Workdir = wtExternal

	// 1. winA registers repoA -> advances repoA and nested wtNested epochs, leaves external wtExternal at 0.
	hub.RegisterWindow("win-a", repoA)
	baseRepoEp, baseNestedEp := hub.TargetOwnershipEpochs(nestedSpec)
	baseExtRepoEp, baseExtWdEp := hub.TargetOwnershipEpochs(extSpec)
	if baseRepoEp == 0 || baseNestedEp != baseRepoEp {
		t.Fatalf("expected nested target epochs to reflect repoA owner: repo=%d nested=%d", baseRepoEp, baseNestedEp)
	}
	if baseExtRepoEp != baseRepoEp || baseExtWdEp != 0 {
		t.Fatalf("expected external target epochs = (%d, 0), got (%d, %d)", baseRepoEp, baseExtRepoEp, baseExtWdEp)
	}
	if got := hub.RootOwnershipEpoch(repoALink); got != baseRepoEp {
		t.Fatalf("symlink RootOwnershipEpoch = %d, want %d", got, baseRepoEp)
	}

	// 2. Opening & closing completely unrelated project MUST NOT advance repoA / wtNested / wtExternal epochs!
	globalBefore := hub.OwnershipEpoch()
	hub.RegisterWindow("win-other", repoOther)
	if hub.OwnershipEpoch() <= globalBefore {
		t.Fatal("expected global OwnershipEpoch to advance on unrelated window register")
	}
	if rEp, wEp := hub.TargetOwnershipEpochs(nestedSpec); rEp != baseRepoEp || wEp != baseNestedEp {
		t.Fatalf("unrelated project register bumped nested epochs: (%d, %d) != (%d, %d)", rEp, wEp, baseRepoEp, baseNestedEp)
	}
	if rEp, wEp := hub.TargetOwnershipEpochs(extSpec); rEp != baseExtRepoEp || wEp != baseExtWdEp {
		t.Fatalf("unrelated project register bumped external epochs: (%d, %d) != (%d, %d)", rEp, wEp, baseExtRepoEp, baseExtWdEp)
	}
	hub.UnregisterWindow("win-other")
	if rEp, wEp := hub.TargetOwnershipEpochs(nestedSpec); rEp != baseRepoEp || wEp != baseNestedEp {
		t.Fatalf("unrelated project unregister bumped nested epochs: (%d, %d) != (%d, %d)", rEp, wEp, baseRepoEp, baseNestedEp)
	}

	// 3. Prefix-collision sibling directory (/tmp/.../repo-extra vs /tmp/.../repo) MUST NOT overlap!
	hub.RegisterWindow("win-prefix", repoAPrefix)
	hub.UnregisterWindow("win-prefix")
	if rEp, wEp := hub.TargetOwnershipEpochs(nestedSpec); rEp != baseRepoEp || wEp != baseNestedEp {
		t.Fatalf("prefix-sibling register/unregister bumped repo epochs: (%d, %d) != (%d, %d)", rEp, wEp, baseRepoEp, baseNestedEp)
	}

	// 4. Secondary preview window opening/closing repoA while win-a retains ownership MUST NOT bump repoA epoch.
	hub.RegisterWindow("win-preview", repoA)
	if hub.OwnerWindowForRoot(repoA) != "win-a" {
		t.Fatalf("expected win-a to keep ownership of repoA")
	}
	if rEp, wEp := hub.TargetOwnershipEpochs(nestedSpec); rEp != baseRepoEp || wEp != baseNestedEp {
		t.Fatalf("non-owning preview window bumped repoA epochs: (%d, %d) != (%d, %d)", rEp, wEp, baseRepoEp, baseNestedEp)
	}
	hub.UnregisterWindow("win-preview")
	if rEp, wEp := hub.TargetOwnershipEpochs(nestedSpec); rEp != baseRepoEp || wEp != baseNestedEp {
		t.Fatalf("closing non-owning preview window bumped repoA epochs: (%d, %d) != (%d, %d)", rEp, wEp, baseRepoEp, baseNestedEp)
	}

	// 5. RotateWindowEpoch MUST NOT alter OwnershipEpoch or per-root epochs!
	globalBeforeRotate := hub.OwnershipEpoch()
	if newEp := hub.RotateWindowEpoch("win-a"); newEp == 0 {
		t.Fatal("expected RotateWindowEpoch on registered win-a to return non-zero epoch")
	}
	if hub.OwnershipEpoch() != globalBeforeRotate {
		t.Fatalf("RotateWindowEpoch bumped global OwnershipEpoch: %d -> %d", globalBeforeRotate, hub.OwnershipEpoch())
	}
	if rEp, wEp := hub.TargetOwnershipEpochs(nestedSpec); rEp != baseRepoEp || wEp != baseNestedEp {
		t.Fatalf("RotateWindowEpoch bumped per-root epochs: (%d, %d) != (%d, %d)", rEp, wEp, baseRepoEp, baseNestedEp)
	}

	// 6. Transient takeover-and-release of external worktree MUST bump workdirEpoch (even though AccessManage is restored!).
	hub.RegisterWindow("win-b", wtExternal)
	midExtRepoEp, midExtWdEp := hub.TargetOwnershipEpochs(extSpec)
	if midExtRepoEp != baseExtRepoEp || midExtWdEp <= baseExtWdEp {
		t.Fatalf("takeover of wtExternal: epochs=(%d, %d), want (%d, >%d)", midExtRepoEp, midExtWdEp, baseExtRepoEp, baseExtWdEp)
	}
	hub.UnregisterWindow("win-b")
	if got := EffectiveDeleteAccess(hub, extSpec, "win-a"); got != AccessManage {
		t.Fatalf("expected win-a to regain AccessManage after win-b released wtExternal, got %q", got)
	}
	afterExtRepoEp, afterExtWdEp := hub.TargetOwnershipEpochs(extSpec)
	if afterExtRepoEp != baseExtRepoEp || afterExtWdEp <= midExtWdEp {
		t.Fatalf("release of wtExternal must bump workdirEpoch again for transient takeover detection: (%d, %d), want (%d, >%d)",
			afterExtRepoEp, afterExtWdEp, baseExtRepoEp, midExtWdEp)
	}

	// 7. Transient takeover-and-release of nested worktree inside repoA MUST be detected on BOTH wtNested and repoA!
	hub.RegisterWindow("win-b", wtNested)
	midNestedRepoEp, midNestedWdEp := hub.TargetOwnershipEpochs(nestedSpec)
	if midNestedWdEp <= baseNestedEp || midNestedRepoEp <= baseRepoEp {
		t.Fatalf("takeover of nested wtNested must bump both epochs: (%d, %d), want > (%d, %d)",
			midNestedRepoEp, midNestedWdEp, baseRepoEp, baseNestedEp)
	}
	hub.UnregisterWindow("win-b")
	afterNestedRepoEp, afterNestedWdEp := hub.TargetOwnershipEpochs(nestedSpec)
	if afterNestedWdEp <= midNestedWdEp || afterNestedRepoEp <= midNestedRepoEp {
		t.Fatalf("release of nested wtNested must bump both epochs again: (%d, %d), want > (%d, %d)",
			afterNestedRepoEp, afterNestedWdEp, midNestedRepoEp, midNestedWdEp)
	}

	// 8. Parent root repoA changing owner (win-a -> win-b) MUST bump nested child wtNested epoch!
	hub.RegisterWindow("win-b", repoA)
	hub.UnregisterWindow("win-a")
	if owner := hub.OwnerWindowForRoot(repoA); owner != "win-b" {
		t.Fatalf("expected win-b to take ownership of repoA, got %q", owner)
	}
	parentTakeoverRepoEp, parentTakeoverNestedEp := hub.TargetOwnershipEpochs(nestedSpec)
	if parentTakeoverRepoEp <= afterNestedRepoEp || parentTakeoverNestedEp <= afterNestedWdEp {
		t.Fatalf("parent repoA owner change must advance nested wtNested epoch: (%d, %d), want > (%d, %d)",
			parentTakeoverRepoEp, parentTakeoverNestedEp, afterNestedRepoEp, afterNestedWdEp)
	}
}

func TestR5WindowEpochRotatesOnPrimaryRootSwitchAndRejectsEpoch0AfterProtocolOrReRegister(t *testing.T) {
	// Nil Hub / blank / unregistered RotateWindowEpoch returns 0 safely.
	var nilHub *Hub
	if ep := nilHub.RotateWindowEpoch("win-1"); ep != 0 {
		t.Fatalf("nil Hub RotateWindowEpoch = %d, want 0", ep)
	}

	hub := NewHub("")
	repoA := t.TempDir()
	repoB := t.TempDir()
	repoC := t.TempDir()

	var notifications atomic.Int32
	unsub := hub.Subscribe(func() { notifications.Add(1) })
	defer unsub()

	if ep := hub.RotateWindowEpoch("   "); ep != 0 {
		t.Fatalf("blank RotateWindowEpoch = %d, want 0", ep)
	}
	if ep := hub.RotateWindowEpoch("win-unregistered"); ep != 0 {
		t.Fatalf("unregistered RotateWindowEpoch = %d, want 0", ep)
	}
	if notifications.Load() != 0 {
		t.Fatalf("no-op RotateWindowEpoch must not notify listeners, got %d", notifications.Load())
	}

	// 1. Register win-1 on repoA and establish epoch protocol by publishing with ep1.
	hub.RegisterWindowRoots("win-1", []string{repoA})
	ep1 := hub.WindowEpoch("win-1")
	if ep1 == 0 {
		t.Fatal("expected non-zero WindowEpoch on register")
	}
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-1",
		Epoch:            ep1,
		PendingQuestions: 1,
		BlockedSessions:  map[string]string{"s-repo-a": "question"},
	})
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 1 {
		t.Fatalf("expected pending=1 after valid ep1 publish, got %d", pending)
	}

	// Once win-1 has established epoch protocol (Epoch > 0), Epoch == 0 MUST be dropped silently!
	beforeProtoZero := notifications.Load()
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-1",
		Epoch:            0,
		PendingApprovals: 9,
	})
	if notifications.Load() != beforeProtoZero {
		t.Fatal("epoch-0 publish on epoch-tracked window must not notify listeners")
	}
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 1 {
		t.Fatalf("epoch-0 publish overwrote epoch-tracked attention: pending=%d, want 1", pending)
	}

	// 2. Adding a secondary root while keeping primary root repoA preserves ep1 and existing attention.
	hub.RegisterWindowRoots("win-1", []string{repoA, repoC})
	if got := hub.WindowEpoch("win-1"); got != ep1 {
		t.Fatalf("adding secondary root changed WindowEpoch from %d to %d", ep1, got)
	}
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 1 {
		t.Fatalf("adding secondary root unexpectedly cleared attention: pending=%d", pending)
	}

	// 3. Switching primary root (repoA -> repoB) WITHOUT UnregisterWindow MUST rotate epoch and clear stale attention!
	beforeSwitch := notifications.Load()
	hub.RegisterWindowRoots("win-1", []string{repoB})
	ep2 := hub.WindowEpoch("win-1")
	if ep2 <= ep1 {
		t.Fatalf("switching primary root did not rotate WindowEpoch: %d -> %d", ep1, ep2)
	}
	if notifications.Load() <= beforeSwitch {
		t.Fatal("switching primary root must notify listeners of cleared stale attention")
	}
	if pending, snoozed := hub.TotalCrossWindowAttention("win-other"); pending != 0 || snoozed != 0 {
		t.Fatalf("switching primary root did not clear stale attention: (%d, %d)", pending, snoozed)
	}

	// Late publish from old repoA with stale ep1 OR Epoch == 0 MUST be dropped silently!
	afterSwitch := notifications.Load()
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-1",
		Epoch:            ep1,
		PendingQuestions: 1,
		BlockedSessions:  map[string]string{"s-repo-a": "question"},
	})
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-1",
		Epoch:            0,
		PendingQuestions: 1,
		BlockedSessions:  map[string]string{"s-repo-a": "question"},
	})
	if notifications.Load() != afterSwitch || len(hub.WindowAttentions()) != 0 {
		t.Fatalf("stale ep1 or epoch-0 resurrected attention after primary root switch: notify=%d atts=%+v",
			notifications.Load(), hub.WindowAttentions())
	}

	// Fresh publish with new ep2 IS accepted!
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-1",
		Epoch:            ep2,
		PendingApprovals: 2,
		BlockedSessions:  map[string]string{"s-repo-b": "approval"},
	})
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 2 {
		t.Fatalf("expected pending=2 for ep2 publish, got %d", pending)
	}

	// 4. RotateWindowEpoch advances epoch, clears attention, notifies listeners, and does NOT bump ownership epochs!
	ownerBefore := hub.OwnershipEpoch()
	rootBefore := hub.RootOwnershipEpoch(repoB)
	notifyBeforeRotate := notifications.Load()
	ep3 := hub.RotateWindowEpoch("win-1")
	if ep3 <= ep2 {
		t.Fatalf("RotateWindowEpoch returned %d, want > %d", ep3, ep2)
	}
	if hub.WindowEpoch("win-1") != ep3 {
		t.Fatalf("WindowEpoch after RotateWindowEpoch = %d, want %d", hub.WindowEpoch("win-1"), ep3)
	}
	if notifications.Load() != notifyBeforeRotate+1 {
		t.Fatalf("RotateWindowEpoch clearing attention should notify once: before=%d after=%d", notifyBeforeRotate, notifications.Load())
	}
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 0 {
		t.Fatalf("RotateWindowEpoch did not clear stale attention: pending=%d", pending)
	}
	if hub.OwnershipEpoch() != ownerBefore || hub.RootOwnershipEpoch(repoB) != rootBefore {
		t.Fatalf("RotateWindowEpoch must NOT bump ownership epochs: global %d->%d root %d->%d",
			ownerBefore, hub.OwnershipEpoch(), rootBefore, hub.RootOwnershipEpoch(repoB))
	}
	// Rotating again when attention is already empty advances epoch without spurious notifications.
	notifyNoAttn := notifications.Load()
	ep4 := hub.RotateWindowEpoch("win-1")
	if ep4 <= ep3 || notifications.Load() != notifyNoAttn {
		t.Fatalf("RotateWindowEpoch without attention: ep=%d (want >%d), notify=%d (want %d)", ep4, ep3, notifications.Load(), notifyNoAttn)
	}
	// Stale ep2/ep3 and epoch-0 dropped; live ep4 accepted.
	hub.PublishWindowAttention(WindowAttention{WindowID: "win-1", Epoch: ep2, PendingApprovals: 1})
	hub.PublishWindowAttention(WindowAttention{WindowID: "win-1", Epoch: ep3, PendingApprovals: 1})
	hub.PublishWindowAttention(WindowAttention{WindowID: "win-1", Epoch: 0, PendingApprovals: 1})
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 0 {
		t.Fatalf("stale/zero publish succeeded after RotateWindowEpoch: pending=%d", pending)
	}
	hub.PublishWindowAttention(WindowAttention{WindowID: "win-1", Epoch: ep4, PendingQuestions: 3})
	if pending, _ := hub.TotalCrossWindowAttention("win-other"); pending != 3 {
		t.Fatalf("live ep4 publish failed: pending=%d, want 3", pending)
	}

	// 5. Legacy window (first registration, even with global windowEpochSeq > 1) still accepts Epoch == 0
	// UNTIL it unregisters/re-registers or rotates — then Epoch == 0 MUST be rejected!
	hub.RegisterWindow("win-legacy", repoA)
	if hub.WindowEpoch("win-legacy") <= 1 {
		t.Fatalf("expected global windowEpochSeq > 1 for win-legacy, got %d", hub.WindowEpoch("win-legacy"))
	}
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-legacy",
		Epoch:            0,
		PendingApprovals: 1,
	})
	if pending, _ := hub.TotalCrossWindowAttention("win-1"); pending != 1 {
		t.Fatalf("first-registration legacy window must remain compatible with epoch-0, got pending=%d", pending)
	}

	// Unregister and re-register win-legacy (reusing window ID without ever publishing Epoch > 0).
	hub.UnregisterWindow("win-legacy")
	hub.RegisterWindow("win-legacy", repoB)
	legEp2 := hub.WindowEpoch("win-legacy")
	beforeLegDrop := notifications.Load()
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-legacy",
		Epoch:            0,
		PendingApprovals: 5,
	})
	if notifications.Load() != beforeLegDrop {
		t.Fatal("re-registered window must drop epoch-0 silently without notifying")
	}
	if pending, _ := hub.TotalCrossWindowAttention("win-1"); pending != 0 {
		t.Fatalf("re-registered window accepted late epoch-0 publish: pending=%d, want 0", pending)
	}
	// Live epoch on re-registered win-legacy IS accepted.
	hub.PublishWindowAttention(WindowAttention{
		WindowID:         "win-legacy",
		Epoch:            legEp2,
		PendingApprovals: 2,
	})
	if pending, _ := hub.TotalCrossWindowAttention("win-1"); pending != 2 {
		t.Fatalf("re-registered window rejected its live epoch %d: pending=%d, want 2", legEp2, pending)
	}

	// 6. Clearing primary root (RegisterWindowRoots(win, nil)) also rotates epoch and clears attention.
	hub.RegisterWindow("win-clear", repoA)
	clearEp1 := hub.WindowEpoch("win-clear")
	hub.PublishWindowAttention(WindowAttention{WindowID: "win-clear", Epoch: clearEp1, PendingQuestions: 1})
	hub.RegisterWindowRoots("win-clear", nil)
	clearEp2 := hub.WindowEpoch("win-clear")
	if clearEp2 <= clearEp1 {
		t.Fatalf("clearing primary root must rotate WindowEpoch: %d -> %d", clearEp1, clearEp2)
	}
	hub.PublishWindowAttention(WindowAttention{WindowID: "win-clear", Epoch: clearEp1, PendingQuestions: 1})
	hub.PublishWindowAttention(WindowAttention{WindowID: "win-clear", Epoch: 0, PendingQuestions: 1})
	for _, att := range hub.WindowAttentions() {
		if att.WindowID == "win-clear" {
			t.Fatalf("stale attention survived after clearing primary root: %+v", att)
		}
	}
}
