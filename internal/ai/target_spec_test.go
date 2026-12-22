package ai

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeVerifiedWorktreeTarget(baseSHA string) *TargetSpec {
	now := time.Now()
	spec := &TargetSpec{
		TargetID:           "tgt-wt-1",
		RunID:              "run-1",
		Version:            3,
		SessionID:          "sess-1",
		RepoCanonicalID:    "/repo/demo",
		RepoName:           "demo",
		Workdir:            "/tmp/wt-1",
		WorktreeInstanceID: "wt-inst-test",
		Title:              "Refactor handler",
		Provider:           "claude",
		Location:           LocationWorktree,
		Permission:         PermRequireApproval,
		ExecState:          ExecCompleted,
		Availability:       AvailAvailable,
		LandState:          LandNone,
		CleanupState:       CleanupNone,
		Branch:             "agent/refactor",
		BaseCommitSHA:      baseSHA,
		BaseIntegrated:     BoolPtr(true),
		HeadCommitSHA:      "head-sha-1",
		ChangesDigest:      "digest-abc",
		BufferDirty:        false,
		BufferVersions:     map[string]uint64{"main.go": 7},
		VerifyCmd:          "go test ./...",
		VerifyState:        VerifyPassed,
		UncommittedCount:   0,
		UntrackedCount:     0,
		UnmergedCommits:    3,
		TouchedFiles:       []string{"main.go"},
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	spec.LastVerifySnapshot = &VerificationSnapshot{
		TargetID:            spec.TargetID,
		RunID:               spec.RunID,
		Branch:              spec.Branch,
		BaseCommitSHA:       spec.BaseCommitSHA,
		BaseIntegrated:      BoolPtr(true),
		HeadCommitSHA:       spec.HeadCommitSHA,
		ChangesDigest:       spec.ChangesDigest,
		BufferVersions:      map[string]uint64{"main.go": 7},
		VerificationCommand: spec.VerifyCmd,
		VerifiedAt:          now,
		Mode:                VerifyModeDisk,
	}
	return spec
}

func TestTargetExecutionStateMethods(t *testing.T) {
	cases := []struct {
		state       ExecutionState
		active      bool
		terminal    bool
		cleanupSafe bool
	}{
		{ExecQueued, false, false, false},
		{ExecStarting, true, false, false},
		{ExecRunning, true, false, false},
		{ExecStopping, true, false, false},
		{ExecCompleted, false, true, true},
		{ExecFailed, false, true, true},
		{ExecCanceled, false, true, true},
		{ExecInterrupted, false, true, true},
		{ExecSkipped, false, true, true},
		{ExecUnknown, false, true, false}, // ExecUnknown MUST NOT be cleanup-safe
		{"", false, false, false},
	}
	for _, tc := range cases {
		if got := tc.state.IsActive(); got != tc.active {
			t.Errorf("state %q IsActive() = %v, want %v", tc.state, got, tc.active)
		}
		if got := tc.state.IsTerminal(); got != tc.terminal {
			t.Errorf("state %q IsTerminal() = %v, want %v", tc.state, got, tc.terminal)
		}
		if got := tc.state.IsCleanupSafeTerminal(); got != tc.cleanupSafe {
			t.Errorf("state %q IsCleanupSafeTerminal() = %v, want %v", tc.state, got, tc.cleanupSafe)
		}
	}
}

func TestTargetVerificationSnapshotAll7Fields(t *testing.T) {
	const baseSHA = "base-sha-1"

	base := makeVerifiedWorktreeTarget(baseSHA)
	if !base.HasValidVerifySnapshot(baseSHA) {
		t.Fatal("baseline snapshot should be valid")
	}
	if !base.IsDiskVerified(baseSHA) {
		t.Fatal("baseline snapshot should be disk-verified")
	}
	if base.IsTempSnapshotVerified(baseSHA) {
		t.Fatal("disk worktree snapshot must not be temp_snapshot-verified")
	}

	mutations := []struct {
		name        string
		repoBaseSHA string
		mutate      func(*TargetSpec)
	}{
		{"1_target_id", baseSHA, func(s *TargetSpec) { s.TargetID = "tgt-other" }},
		{"2_run_id", baseSHA, func(s *TargetSpec) { s.RunID = "run-other" }},
		{"2b_run_id_empty", baseSHA, func(s *TargetSpec) { s.RunID = ""; s.LastVerifySnapshot.RunID = "" }},
		{"2c_branch_changed", baseSHA, func(s *TargetSpec) { s.Branch = "agent/other-branch" }},
		{"2d_branch_missing_in_snapshot", baseSHA, func(s *TargetSpec) { s.LastVerifySnapshot.Branch = "" }},
		{"3a_base_commit_sha", baseSHA, func(s *TargetSpec) { s.BaseCommitSHA = "base-sha-2" }},
		{"3b_repo_base_sha_drift", "base-sha-moved", func(s *TargetSpec) {}},
		{"3c_repo_base_sha_empty", "", func(s *TargetSpec) {}},
		{"3d_repo_base_sha_whitespace", "   ", func(s *TargetSpec) {}},
		{"4_head_commit_sha", baseSHA, func(s *TargetSpec) { s.HeadCommitSHA = "head-sha-2" }},
		{"5_changes_digest", baseSHA, func(s *TargetSpec) { s.ChangesDigest = "digest-changed" }},
		{"5b_changes_digest_empty", baseSHA, func(s *TargetSpec) { s.ChangesDigest = ""; s.LastVerifySnapshot.ChangesDigest = "" }},
		{"6a_buffer_version_changed", baseSHA, func(s *TargetSpec) { s.BufferVersions["main.go"] = 8 }},
		{"6b_buffer_version_extra_key", baseSHA, func(s *TargetSpec) { s.BufferVersions["extra.go"] = 1 }},
		{"6c_buffer_version_missing_key", baseSHA, func(s *TargetSpec) { delete(s.BufferVersions, "main.go") }},
		{"7a_verify_cmd_changed", baseSHA, func(s *TargetSpec) { s.VerifyCmd = "go test -race ./..." }},
		{"7b_verify_cmd_empty", baseSHA, func(s *TargetSpec) { s.VerifyCmd = "" }},
		{"8_snapshot_incomplete", baseSHA, func(s *TargetSpec) { s.LastVerifySnapshot.SnapshotIncomplete = true }},
		{"9_no_tests", baseSHA, func(s *TargetSpec) { s.LastVerifySnapshot.NoTests = true }},
		{"10_temp_snapshot_mode_not_disk", baseSHA, func(s *TargetSpec) { s.LastVerifySnapshot.Mode = VerifyModeTempSnapshot }},
		{"verified_at_zero", baseSHA, func(s *TargetSpec) { s.LastVerifySnapshot.VerifiedAt = time.Time{} }},
		{"verify_state_stale", baseSHA, func(s *TargetSpec) { s.VerifyState = VerifyStale }},
		{"verify_state_failed", baseSHA, func(s *TargetSpec) { s.VerifyState = VerifyFailed }},
		{"snapshot_nil", baseSHA, func(s *TargetSpec) { s.LastVerifySnapshot = nil }},
	}

	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			s := makeVerifiedWorktreeTarget(baseSHA)
			tc.mutate(s)
			if s.HasValidVerifySnapshot(tc.repoBaseSHA) {
				t.Fatalf("expected HasValidVerifySnapshot to fail for %s", tc.name)
			}
			if s.IsDiskVerified(tc.repoBaseSHA) {
				t.Fatalf("expected IsDiskVerified to fail for %s", tc.name)
			}
		})
	}

	t.Run("temp_snapshot_vs_disk_separation", func(t *testing.T) {
		// Dirty live target verified via temp_snapshot: temp-verified only, NEVER disk-verified.
		liveDirtyTemp := makeVerifiedWorktreeTarget(baseSHA)
		liveDirtyTemp.Location = LocationLive
		liveDirtyTemp.DirtyBuffers = []string{"main.go"}
		liveDirtyTemp.LastVerifySnapshot.Mode = VerifyModeTempSnapshot
		if !liveDirtyTemp.IsTempSnapshotVerified(baseSHA) {
			t.Fatal("dirty live target with temp_snapshot mode should be IsTempSnapshotVerified")
		}
		if liveDirtyTemp.HasValidVerifySnapshot(baseSHA) || liveDirtyTemp.IsDiskVerified(baseSHA) {
			t.Fatal("dirty live target with temp_snapshot mode must NOT satisfy HasValidVerifySnapshot or IsDiskVerified")
		}

		// IsTempSnapshotVerified must also reject RunID, Branch, SnapshotIncomplete, NoTests, and BufferVersions drift.
		for _, tc := range []struct {
			name   string
			mutate func(*TargetSpec)
		}{
			{"run_id", func(s *TargetSpec) { s.RunID = "run-other" }},
			{"branch", func(s *TargetSpec) { s.Branch = "other-branch" }},
			{"snapshot_incomplete", func(s *TargetSpec) { s.LastVerifySnapshot.SnapshotIncomplete = true }},
			{"no_tests", func(s *TargetSpec) { s.LastVerifySnapshot.NoTests = true }},
			{"buffer_version", func(s *TargetSpec) { s.BufferVersions["main.go"] = 99 }},
		} {
			cur := liveDirtyTemp.Clone()
			tc.mutate(cur)
			if cur.IsTempSnapshotVerified(baseSHA) {
				t.Errorf("IsTempSnapshotVerified must reject %s", tc.name)
			}
		}

		// Dirty live target with disk snapshot is NOT disk-verified either.
		liveDirtyDisk := liveDirtyTemp.Clone()
		liveDirtyDisk.LastVerifySnapshot.Mode = VerifyModeDisk
		if liveDirtyDisk.HasValidVerifySnapshot(baseSHA) || liveDirtyDisk.IsDiskVerified(baseSHA) {
			t.Fatal("dirty live target must NOT be disk-verified even if snapshot mode is disk")
		}
		if liveDirtyDisk.IsTempSnapshotVerified(baseSHA) {
			t.Fatal("disk mode must NOT satisfy IsTempSnapshotVerified")
		}

		// Clean live target with temp_snapshot is neither disk nor temp_snapshot verified.
		liveCleanTemp := liveDirtyTemp.Clone()
		liveCleanTemp.BufferDirty = false
		liveCleanTemp.DirtyBuffers = nil
		if liveCleanTemp.IsTempSnapshotVerified(baseSHA) || liveCleanTemp.HasValidVerifySnapshot(baseSHA) || liveCleanTemp.IsDiskVerified(baseSHA) {
			t.Fatal("clean live target with temp_snapshot should require a fresh disk verification")
		}

		// Worktree with temp_snapshot mode cannot satisfy HasValidVerifySnapshot, IsDiskVerified, or CanMerge.
		wtTemp := makeVerifiedWorktreeTarget(baseSHA)
		wtTemp.LastVerifySnapshot.Mode = VerifyModeTempSnapshot
		if wtTemp.HasValidVerifySnapshot(baseSHA) || wtTemp.IsDiskVerified(baseSHA) || wtTemp.IsTempSnapshotVerified(baseSHA) {
			t.Fatal("worktree target with temp_snapshot should fail both disk and live temp checks")
		}
		if CanMerge(wtTemp, AccessManage, baseSHA, 0) {
			t.Fatal("worktree target with temp_snapshot must NOT be mergeable")
		}
	})
}

func TestTargetEligibilityFunctions(t *testing.T) {
	const baseSHA = "base-sha-1"

	t.Run("CanMerge_enforces_all_invariants", func(t *testing.T) {
		valid := makeVerifiedWorktreeTarget(baseSHA)
		if !CanMerge(valid, AccessManage, baseSHA, 0) {
			t.Fatal("expected valid worktree target to be mergeable")
		}
		if CanMerge(valid, AccessReadOnlyPreview, baseSHA, 0) {
			t.Fatal("preview access must not allow merge")
		}
		if CanMerge(valid, AccessManage, baseSHA, 1) {
			t.Fatal("blocking requests > 0 must block merge")
		}
		if CanMerge(valid, AccessManage, "other-base", 0) {
			t.Fatal("drifted repoBaseSHA must block merge")
		}
		if CanMerge(valid, AccessManage, "", 0) {
			t.Fatal("empty repoBaseSHA must block merge")
		}

		blockers := []struct {
			name   string
			mutate func(*TargetSpec)
		}{
			{"live_location", func(s *TargetSpec) { s.Location = LocationLive }},
			{"read_only_perm", func(s *TargetSpec) { s.Permission = PermReadOnly }},
			{"missing_avail", func(s *TargetSpec) { s.Availability = AvailMissing }},
			{"cleanup_pending", func(s *TargetSpec) { s.CleanupState = CleanupPending }},
			{"land_merged", func(s *TargetSpec) { s.LandState = LandMerged }},
			{"exec_running", func(s *TargetSpec) { s.ExecState = ExecRunning }},
			{"exec_failed", func(s *TargetSpec) { s.ExecState = ExecFailed }},
			{"verify_unverified", func(s *TargetSpec) { s.VerifyState = VerifyUnverified }},
			{"uncommitted_files", func(s *TargetSpec) { s.UncommittedCount = 1 }},
			{"untracked_files", func(s *TargetSpec) { s.UntrackedCount = 1 }},
			{"zero_unmerged_commits", func(s *TargetSpec) { s.UnmergedCommits = 0 }},
			{"snapshot_incomplete", func(s *TargetSpec) { s.LastVerifySnapshot.SnapshotIncomplete = true }},
			{"no_tests", func(s *TargetSpec) { s.LastVerifySnapshot.NoTests = true }},
			{"branch_mismatch", func(s *TargetSpec) { s.LastVerifySnapshot.Branch = "wrong" }},
			{"spec_base_integrated_nil", func(s *TargetSpec) { s.BaseIntegrated = nil }},
			{"spec_base_integrated_false", func(s *TargetSpec) { s.BaseIntegrated = BoolPtr(false) }},
			{"snap_base_integrated_nil", func(s *TargetSpec) { s.LastVerifySnapshot.BaseIntegrated = nil }},
			{"snap_base_integrated_false", func(s *TargetSpec) { s.LastVerifySnapshot.BaseIntegrated = BoolPtr(false) }},
		}
		for _, tc := range blockers {
			s := makeVerifiedWorktreeTarget(baseSHA)
			tc.mutate(s)
			if CanMerge(s, AccessManage, baseSHA, 0) {
				t.Errorf("CanMerge should be false when %s", tc.name)
			}
		}
	})

	t.Run("CanSend_CanVerify_CanPush", func(t *testing.T) {
		s := makeVerifiedWorktreeTarget(baseSHA)
		if !CanSend(s, AccessManage) || !CanVerify(s, AccessManage) || !CanPush(s, AccessManage) {
			t.Fatal("expected valid completed worktree to allow Send, Verify, Push")
		}
		if CanSend(s, AccessReadOnlyPreview) || CanVerify(s, AccessReadOnlyPreview) || CanPush(s, AccessReadOnlyPreview) {
			t.Fatal("preview access must block Send, Verify, Push")
		}

		// Read-only target can still receive prompts, but cannot Verify or Push.
		ro := s.Clone()
		ro.Permission = PermReadOnly
		if !CanSend(ro, AccessManage) {
			t.Fatal("read-only target should still accept Send")
		}
		if CanVerify(ro, AccessManage) {
			t.Fatal("read-only target must NOT allow Verify")
		}
		if CanPush(ro, AccessManage) {
			t.Fatal("read-only target must NOT allow Push")
		}

		// Empty workdir or queued/active states must block CanVerify.
		noDir := s.Clone()
		noDir.Workdir = "   "
		if CanVerify(noDir, AccessManage) {
			t.Fatal("empty workdir must block Verify")
		}
		for _, st := range []ExecutionState{ExecQueued, ExecStarting, ExecRunning, ExecStopping, ExecUnknown} {
			cur := s.Clone()
			cur.ExecState = st
			if CanVerify(cur, AccessManage) {
				t.Errorf("state %s must block Verify", st)
			}
		}

		// Stopping / Unknown block Send, Verify, Push.
		for _, st := range []ExecutionState{ExecStopping, ExecUnknown} {
			cur := s.Clone()
			cur.ExecState = st
			if CanSend(cur, AccessManage) || CanVerify(cur, AccessManage) || CanPush(cur, AccessManage) {
				t.Errorf("state %s must block Send/Verify/Push", st)
			}
		}

		// Verifying blocks Verify and Push.
		verifying := s.Clone()
		verifying.VerifyState = VerifyVerifying
		if CanVerify(verifying, AccessManage) || CanPush(verifying, AccessManage) {
			t.Fatal("VerifyVerifying must block Verify and Push")
		}

		// Dirty live target cannot Push.
		liveDirty := s.Clone()
		liveDirty.Location = LocationLive
		liveDirty.BufferDirty = true
		if CanPush(liveDirty, AccessManage) {
			t.Fatal("dirty live target must not allow Push")
		}
	})

	t.Run("CanDeleteWorktree", func(t *testing.T) {
		s := makeVerifiedWorktreeTarget(baseSHA)
		if !CanDeleteWorktree(s, AccessManage) {
			t.Fatal("completed available worktree should be deletable")
		}

		// CleanupFailed + AvailMissing is still eligible for retry cleanup.
		missingRetry := s.Clone()
		missingRetry.Availability = AvailMissing
		missingRetry.CleanupState = CleanupFailed
		missingRetry.ExecState = ExecFailed
		if !CanDeleteWorktree(missingRetry, AccessManage) {
			t.Fatal("missing worktree with CleanupFailed and safe terminal state should be deletable")
		}

		rejected := []struct {
			name   string
			access ReviewAccess
			mutate func(*TargetSpec)
		}{
			{"preview_access", AccessReadOnlyPreview, func(s *TargetSpec) {}},
			{"live_location", AccessManage, func(s *TargetSpec) { s.Location = LocationLive }},
			{"identity_mismatch", AccessManage, func(s *TargetSpec) { s.Availability = AvailIdentityMismatch }},
			{"locked", AccessManage, func(s *TargetSpec) { s.Availability = AvailLocked }},
			{"cleanup_pending", AccessManage, func(s *TargetSpec) { s.CleanupState = CleanupPending }},
			{"cleanup_cleaned", AccessManage, func(s *TargetSpec) { s.CleanupState = CleanupCleaned }},
			{"exec_unknown", AccessManage, func(s *TargetSpec) { s.ExecState = ExecUnknown }},
			{"exec_running", AccessManage, func(s *TargetSpec) { s.ExecState = ExecRunning }},
			{"exec_stopping", AccessManage, func(s *TargetSpec) { s.ExecState = ExecStopping }},
			{"exec_queued", AccessManage, func(s *TargetSpec) { s.ExecState = ExecQueued }},
			{"verifying", AccessManage, func(s *TargetSpec) { s.VerifyState = VerifyVerifying }},
		}
		for _, tc := range rejected {
			cur := s.Clone()
			tc.mutate(cur)
			if CanDeleteWorktree(cur, tc.access) {
				t.Errorf("CanDeleteWorktree should reject %s", tc.name)
			}
		}
	})
}

func TestTargetValidateDeleteWorktreeAndLifecycleMarks(t *testing.T) {
	s := makeVerifiedWorktreeTarget("base-1")
	s.UncommittedCount = 1
	s.UntrackedCount = 2
	s.UnmergedCommits = 3
	confirm := NewDeleteWorktreeConfirmation(s, true)
	if err := ValidateDeleteWorktree(s, AccessManage, confirm); err != nil {
		t.Fatalf("expected valid confirmation to pass, got: %v", err)
	}

	// Reject DeleteBranch == true when Availability == AvailMissing.
	missing := s.Clone()
	missing.Availability = AvailMissing
	missingConfirmDelBranch := NewDeleteWorktreeConfirmation(missing, true)
	if err := ValidateDeleteWorktree(missing, AccessManage, missingConfirmDelBranch); !errors.Is(err, ErrDeleteBranchUnavailable) {
		t.Fatalf("expected ErrDeleteBranchUnavailable, got %v", err)
	}
	missingConfirmKeepBranch := NewDeleteWorktreeConfirmation(missing, false)
	if err := ValidateDeleteWorktree(missing, AccessManage, missingConfirmKeepBranch); err != nil {
		t.Fatalf("expected AvailMissing with DeleteBranch=false to pass, got %v", err)
	}

	// Each of the 9 confirmation fields must trigger ErrDeleteWorktreeMismatch when mutated.
	mismatches := []struct {
		name   string
		mutate func(*DeleteWorktreeConfirmation)
	}{
		{"target_id", func(c *DeleteWorktreeConfirmation) { c.TargetID = "other" }},
		{"run_id", func(c *DeleteWorktreeConfirmation) { c.RunID = "run-999" }},
		{"version", func(c *DeleteWorktreeConfirmation) { c.Version++ }},
		{"availability", func(c *DeleteWorktreeConfirmation) { c.Availability = AvailMissing }},
		{"workdir", func(c *DeleteWorktreeConfirmation) { c.Workdir = "/tmp/other-wt" }},
		{"branch", func(c *DeleteWorktreeConfirmation) { c.Branch = "agent/other" }},
		{"uncommitted", func(c *DeleteWorktreeConfirmation) { c.UncommittedCount = 99 }},
		{"untracked", func(c *DeleteWorktreeConfirmation) { c.UntrackedCount = 99 }},
		{"unmerged", func(c *DeleteWorktreeConfirmation) { c.UnmergedCommits = 99 }},
	}
	for _, tc := range mismatches {
		c := NewDeleteWorktreeConfirmation(s, false)
		tc.mutate(&c)
		if err := ValidateDeleteWorktree(s, AccessManage, c); !errors.Is(err, ErrDeleteWorktreeMismatch) {
			t.Errorf("mismatch %s: got %v, want ErrDeleteWorktreeMismatch", tc.name, err)
		}
	}

	// Disallowed target states must return ErrDeleteWorktreeNotAllowed.
	for _, setup := range []func(*TargetSpec){
		func(x *TargetSpec) { x.Availability = AvailIdentityMismatch },
		func(x *TargetSpec) { x.Availability = AvailLocked },
		func(x *TargetSpec) { x.ExecState = ExecUnknown },
		func(x *TargetSpec) { x.CleanupState = CleanupPending },
	} {
		cur := s.Clone()
		setup(cur)
		c := NewDeleteWorktreeConfirmation(cur, false)
		if err := ValidateDeleteWorktree(cur, AccessManage, c); !errors.Is(err, ErrDeleteWorktreeNotAllowed) {
			t.Errorf("expected ErrDeleteWorktreeNotAllowed, got %v", err)
		}
	}

	// MarkCleanupFailed MUST NOT clobber AvailMissing and MUST bump Version.
	prevVersion := missing.Version
	MarkCleanupFailed(missing)
	if missing.CleanupState != CleanupFailed {
		t.Fatalf("CleanupState = %q, want %q", missing.CleanupState, CleanupFailed)
	}
	if missing.Availability != AvailMissing {
		t.Fatalf("MarkCleanupFailed mutated Availability to %q, must stay AvailMissing", missing.Availability)
	}
	if missing.Version != prevVersion+1 {
		t.Fatalf("Version = %d, want %d", missing.Version, prevVersion+1)
	}

	// MarkAbandonedCleaned MUST set LandAbandoned when LandNone, and PRESERVE LandMerged!
	abandoned := s.Clone()
	MarkAbandonedCleaned(abandoned)
	if abandoned.LandState != LandAbandoned {
		t.Fatalf("LandState = %q, want %q", abandoned.LandState, LandAbandoned)
	}
	if abandoned.CleanupState != CleanupCleaned {
		t.Fatalf("CleanupState = %q, want %q", abandoned.CleanupState, CleanupCleaned)
	}
	merged := s.Clone()
	merged.LandState = LandMerged
	MarkAbandonedCleaned(merged)
	if merged.LandState != LandMerged {
		t.Fatalf("MarkAbandonedCleaned clobbered LandMerged to %q", merged.LandState)
	}
	if merged.CleanupState != CleanupCleaned {
		t.Fatalf("CleanupState = %q, want %q", merged.CleanupState, CleanupCleaned)
	}
}

func TestDeleteWorktreeLiveAndAtomicCleanupEpoch(t *testing.T) {
	s := makeVerifiedWorktreeTarget("base-1")
	s.UncommittedCount = 1
	s.UntrackedCount = 2
	s.UnmergedCommits = 3

	live := LiveWorktreeSnapshot{
		Availability:       AvailAvailable,
		WorktreeInstanceID: s.WorktreeInstanceID,
		HeadSHA:            s.HeadCommitSHA,
		Branch:             s.Branch,
		StatusDigest:       s.ChangesDigest,
		UncommittedCount:   s.UncommittedCount,
		UntrackedCount:     s.UntrackedCount,
		UnmergedCommits:    s.UnmergedCommits,
		Occupied:           false,
	}
	confirm := NewDeleteWorktreeConfirmationWithLive(s, true, live)
	if err := ValidateDeleteWorktreeLive(s, AccessManage, confirm, live); err != nil {
		t.Fatalf("expected matching live snapshot to pass, got %v", err)
	}

	// TestAuditDeleteAfterChange: any live drift after opening the modal MUST fail with mismatch.
	liveDrifts := []struct {
		name   string
		mutate func(*LiveWorktreeSnapshot)
		want   error
	}{
		{"new_untracked_file", func(l *LiveWorktreeSnapshot) { l.UntrackedCount++ }, ErrDeleteWorktreeMismatch},
		{"new_uncommitted_change", func(l *LiveWorktreeSnapshot) { l.UncommittedCount++ }, ErrDeleteWorktreeMismatch},
		{"new_unmerged_commit", func(l *LiveWorktreeSnapshot) { l.UnmergedCommits++ }, ErrDeleteWorktreeMismatch},
		{"head_moved", func(l *LiveWorktreeSnapshot) { l.HeadSHA = "head-sha-new" }, ErrDeleteWorktreeMismatch},
		{"branch_switched", func(l *LiveWorktreeSnapshot) { l.Branch = "agent/other" }, ErrDeleteWorktreeMismatch},
		{"status_digest_changed", func(l *LiveWorktreeSnapshot) { l.StatusDigest = "digest-changed" }, ErrDeleteWorktreeMismatch},
		{"availability_changed", func(l *LiveWorktreeSnapshot) { l.Availability = AvailMissing }, ErrDeleteWorktreeMismatch},
		{"occupied_now", func(l *LiveWorktreeSnapshot) { l.Occupied = true }, ErrDeleteWorktreeNotAllowed},
	}
	for _, tc := range liveDrifts {
		t.Run(tc.name, func(t *testing.T) {
			drifted := live
			tc.mutate(&drifted)
			if err := ValidateDeleteWorktreeLive(s, AccessManage, confirm, drifted); !errors.Is(err, tc.want) {
				t.Fatalf("drift %s: got %v, want %v", tc.name, err, tc.want)
			}
		})
	}

	// Confirmation captured while occupied must also be rejected.
	occupiedConfirm := NewDeleteWorktreeConfirmationWithLive(s, false, LiveWorktreeSnapshot{
		Availability:       AvailAvailable,
		WorktreeInstanceID: s.WorktreeInstanceID,
		HeadSHA:            s.HeadCommitSHA,
		Branch:             s.Branch,
		StatusDigest:       s.ChangesDigest,
		UncommittedCount:   s.UncommittedCount,
		UntrackedCount:     s.UntrackedCount,
		UnmergedCommits:    s.UnmergedCommits,
		Occupied:           true,
	})
	if err := ValidateDeleteWorktreeLive(s, AccessManage, occupiedConfirm, live); !errors.Is(err, ErrDeleteWorktreeMismatch) {
		t.Fatalf("occupied confirmation should fail with ErrDeleteWorktreeMismatch, got %v", err)
	}

	// Atomic cleanup pending -> failed -> retry pending -> cleaned, preserving AvailMissing and LandMerged.
	missing := s.Clone()
	missing.Availability = AvailMissing
	if _, err := MarkCleanupPending(missing, missing.Version+1, missing.RunID, AccessManage); !errors.Is(err, ErrDeleteWorktreeMismatch) {
		t.Fatalf("wrong version must fail MarkCleanupPending, got %v", err)
	}
	if _, err := MarkCleanupPending(missing, missing.Version, "wrong-run", AccessManage); !errors.Is(err, ErrDeleteWorktreeMismatch) {
		t.Fatalf("wrong runID must fail MarkCleanupPending, got %v", err)
	}
	if _, err := MarkCleanupPending(missing, missing.Version, missing.RunID, AccessReadOnlyPreview); !errors.Is(err, ErrDeleteWorktreeNotAllowed) {
		t.Fatalf("preview access must fail MarkCleanupPending, got %v", err)
	}

	epoch1, err := MarkCleanupPending(missing, missing.Version, missing.RunID, AccessManage)
	if err != nil || epoch1 != 1 || missing.CleanupState != CleanupPending {
		t.Fatalf("MarkCleanupPending = (epoch=%d, err=%v, state=%q)", epoch1, err, missing.CleanupState)
	}
	// Wrong epoch or RunID cannot finalize.
	if err := FinalizeCleanupFailed(missing, missing.RunID, epoch1+1, "stale"); !errors.Is(err, ErrCleanupStateConflict) {
		t.Fatalf("stale epoch FinalizeCleanupFailed got %v, want ErrCleanupStateConflict", err)
	}
	if err := FinalizeCleanupFailed(missing, "wrong-run", epoch1, "stale"); !errors.Is(err, ErrCleanupStateConflict) {
		t.Fatalf("wrong run FinalizeCleanupFailed got %v, want ErrCleanupStateConflict", err)
	}
	if err := FinalizeCleanupFailed(missing, missing.RunID, epoch1, "permission denied"); err != nil {
		t.Fatalf("FinalizeCleanupFailed failed: %v", err)
	}
	if missing.CleanupState != CleanupFailed || missing.CleanupErr != "permission denied" || missing.Availability != AvailMissing {
		t.Fatalf("FinalizeCleanupFailed unexpected state: state=%q err=%q avail=%q", missing.CleanupState, missing.CleanupErr, missing.Availability)
	}

	// Retry cleanup on a LandMerged target: epoch increments to 2, stale epoch 1 rejected, LandMerged preserved!
	missing.LandState = LandMerged
	epoch2, err := MarkCleanupPending(missing, missing.Version, missing.RunID, AccessManage)
	if err != nil || epoch2 != 2 {
		t.Fatalf("retry MarkCleanupPending = (epoch=%d, err=%v), want (2, nil)", epoch2, err)
	}
	if err := FinalizeCleanupCleaned(missing, missing.RunID, epoch1); !errors.Is(err, ErrCleanupStateConflict) {
		t.Fatalf("stale epoch1 FinalizeCleanupCleaned got %v, want ErrCleanupStateConflict", err)
	}
	if err := FinalizeCleanupCleaned(missing, missing.RunID, epoch2); err != nil {
		t.Fatalf("FinalizeCleanupCleaned failed: %v", err)
	}
	if missing.CleanupState != CleanupCleaned || missing.LandState != LandMerged {
		t.Fatalf("FinalizeCleanupCleaned must preserve LandMerged: cleanup=%q land=%q", missing.CleanupState, missing.LandState)
	}

	// On an unmerged (LandNone) target, FinalizeCleanupCleaned sets LandAbandoned.
	unmerged := s.Clone()
	ep, err := MarkCleanupPending(unmerged, unmerged.Version, unmerged.RunID, AccessManage)
	if err != nil {
		t.Fatal(err)
	}
	if err := FinalizeCleanupCleaned(unmerged, unmerged.RunID, ep); err != nil {
		t.Fatal(err)
	}
	if unmerged.CleanupState != CleanupCleaned || unmerged.LandState != LandAbandoned {
		t.Fatalf("unmerged target cleanup=(%q, %q), want (cleaned, abandoned)", unmerged.CleanupState, unmerged.LandState)
	}
}

func TestTargetPromoteQueuedLiveToWorktree(t *testing.T) {
	src := makeVerifiedWorktreeTarget("old-base-sha")
	src.Location = LocationLive
	src.ExecState = ExecQueued
	src.BufferDirty = true
	src.BufferVersions = map[string]uint64{"a.go": 12}
	src.ChangesDigest = "live-dirty-digest"
	src.TouchedFiles = []string{"a.go", "b.go"}
	src.Version = 9
	origSrc := src.Clone()

	promoted, err := PromoteQueuedLiveToWorktree(src, "agent/promoted-1", "/tmp/promoted-wt", "fresh-repo-base")
	if err != nil {
		t.Fatalf("PromoteQueuedLiveToWorktree failed: %v", err)
	}

	// Must not mutate src.
	if src.Location != LocationLive || src.TargetID != origSrc.TargetID || src.RunID != origSrc.RunID ||
		src.Version != origSrc.Version || src.ChangesDigest != origSrc.ChangesDigest || src.LastVerifySnapshot == nil {
		t.Fatal("PromoteQueuedLiveToWorktree mutated source TargetSpec")
	}

	// Must create brand-new isolated worktree identity with fresh SessionID and zero inherited snapshot/diff/dirty state.
	if promoted.TargetID == "" || promoted.TargetID == src.TargetID {
		t.Fatalf("promoted TargetID = %q, want fresh ID distinct from %q", promoted.TargetID, src.TargetID)
	}
	if promoted.RunID == "" || promoted.RunID == src.RunID {
		t.Fatalf("promoted RunID = %q, want fresh ID distinct from %q", promoted.RunID, src.RunID)
	}
	if promoted.SessionID == "" || promoted.SessionID == src.SessionID {
		t.Fatalf("promoted SessionID = %q, want fresh session distinct from %q", promoted.SessionID, src.SessionID)
	}
	if promoted.Version != 1 {
		t.Fatalf("promoted Version = %d, want 1", promoted.Version)
	}
	if promoted.Location != LocationWorktree {
		t.Fatalf("promoted Location = %q, want %q", promoted.Location, LocationWorktree)
	}
	if promoted.BaseCommitSHA != "fresh-repo-base" || promoted.HeadCommitSHA != "fresh-repo-base" {
		t.Fatalf("promoted SHAs = (%q, %q), want fresh-repo-base", promoted.BaseCommitSHA, promoted.HeadCommitSHA)
	}
	if promoted.VerifyState != VerifyUnverified || promoted.LastVerifySnapshot != nil {
		t.Fatal("promoted target must not inherit verification state or snapshot")
	}
	if promoted.ChangesDigest != "" || promoted.BufferDirty || promoted.DirtyBuffers != nil || promoted.BufferVersions != nil || promoted.TouchedFiles != nil {
		t.Fatal("promoted target must not inherit live changes digest, dirty buffers, or touched files")
	}
	if promoted.DerivedFrom != src.TargetID {
		t.Fatalf("DerivedFrom = %q, want %q", promoted.DerivedFrom, src.TargetID)
	}

	// PromoteQueuedLiveToWorktreeWithBase returns both canceled old clone and fresh worktree spec.
	canceledOld, wtNew, err := PromoteQueuedLiveToWorktreeWithBase(src, "/tmp/promoted-wt-2", "agent/promoted-2", "real-head-sha-999")
	if err != nil {
		t.Fatalf("PromoteQueuedLiveToWorktreeWithBase failed: %v", err)
	}
	if src.ExecState != ExecQueued {
		t.Fatal("PromoteQueuedLiveToWorktreeWithBase must not mutate src in place")
	}
	if canceledOld.TargetID != src.TargetID || canceledOld.ExecState != ExecCanceled || canceledOld.Version != src.Version+1 {
		t.Fatalf("canceledOld unexpected: %+v", canceledOld)
	}
	if wtNew.SessionID == "" || wtNew.SessionID == src.SessionID || wtNew.BaseCommitSHA != "real-head-sha-999" || wtNew.HeadCommitSHA != "real-head-sha-999" {
		t.Fatalf("wtNew unexpected: %+v", wtNew)
	}

	// Reject non-live or non-queued targets.
	runningLive := src.Clone()
	runningLive.ExecState = ExecRunning
	if _, err := PromoteQueuedLiveToWorktree(runningLive, "b", "/tmp/wt", "sha"); !errors.Is(err, ErrPromoteRequiresQueuedLive) {
		t.Fatalf("expected error promoting running live target, got %v", err)
	}
	wtTarget := makeVerifiedWorktreeTarget("sha")
	wtTarget.ExecState = ExecQueued
	if _, err := PromoteQueuedLiveToWorktree(wtTarget, "b", "/tmp/wt", "sha"); !errors.Is(err, ErrPromoteRequiresQueuedLive) {
		t.Fatalf("expected error promoting worktree target, got %v", err)
	}
}

func TestLiveWriteSchedulerFIFOAndNoCutIn(t *testing.T) {
	sched := NewLiveWriteScheduler()
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(tmp, "repo-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	// First writer acquires via realDir.
	granted, pos := sched.AcquireOrQueue(realDir, "t1")
	if !granted || pos != 0 {
		t.Fatalf("t1 acquire = (%v, %d), want (true, 0)", granted, pos)
	}
	// Idempotent re-acquire by current holder succeeds.
	if g, p := sched.AcquireOrQueue(linkDir, "t1"); !g || p != 0 {
		t.Fatalf("t1 idempotent acquire via symlink = (%v, %d), want (true, 0)", g, p)
	}

	// Second writer via symlinked path MUST queue behind t1 (same canonical workdir).
	if g, p := sched.AcquireOrQueue(linkDir, "t2"); g || p != 1 {
		t.Fatalf("t2 acquire = (%v, %d), want (false, 1)", g, p)
	}
	if g, p := sched.AcquireOrQueue(realDir, "t3"); g || p != 2 {
		t.Fatalf("t3 acquire = (%v, %d), want (false, 2)", g, p)
	}
	// Duplicate queue call keeps original FIFO position.
	if g, p := sched.AcquireOrQueue(realDir, "t2"); g || p != 1 {
		t.Fatalf("t2 duplicate acquire = (%v, %d), want (false, 1)", g, p)
	}

	// Non-holder release must be ignored.
	if woken := sched.Release(realDir, "t2"); woken != "" {
		t.Fatalf("non-holder Release returned %q, want empty", woken)
	}
	if got := sched.Holder(realDir); got != "t1" {
		t.Fatalf("Holder = %q, want t1", got)
	}

	// Release t1 wakes FIFO head t2 atomically; neither t1 nor newcomer t4 can cut in.
	woken := sched.Release(realDir, "t1")
	if woken != "t2" {
		t.Fatalf("Release(t1) woke %q, want t2", woken)
	}
	if got := sched.Holder(linkDir); got != "t2" {
		t.Fatalf("Holder after handoff = %q, want t2", got)
	}
	if g, p := sched.AcquireOrQueue(realDir, "t4"); g || p != 2 {
		t.Fatalf("newcomer t4 cut-in check = (%v, %d), want (false, 2)", g, p)
	}
	if g, p := sched.AcquireOrQueue(realDir, "t1"); g || p != 3 {
		t.Fatalf("resumed t1 cut-in check = (%v, %d), want (false, 3)", g, p)
	}
	if want := []string{"t3", "t4", "t1"}; !slices.Equal(sched.Queue(realDir), want) {
		t.Fatalf("Queue = %v, want %v", sched.Queue(realDir), want)
	}

	// Remove middle queued item t4 without disturbing holder t2 or order [t3, t1].
	sched.RemoveFromQueue(linkDir, "t4")
	if want := []string{"t3", "t1"}; !slices.Equal(sched.Queue(realDir), want) {
		t.Fatalf("Queue after remove = %v, want %v", sched.Queue(realDir), want)
	}

	// Woken t2 confirming acquire succeeds immediately.
	if g, p := sched.AcquireOrQueue(realDir, "t2"); !g || p != 0 {
		t.Fatalf("woken t2 acquire = (%v, %d), want (true, 0)", g, p)
	}
	if w := sched.Release(realDir, "t2"); w != "t3" {
		t.Fatalf("Release(t2) woke %q, want t3", w)
	}
	if w := sched.Release(realDir, "t3"); w != "t1" {
		t.Fatalf("Release(t3) woke %q, want t1", w)
	}
	if w := sched.Release(realDir, "t1"); w != "" {
		t.Fatalf("Release(t1) woke %q, want empty", w)
	}
	if sched.Holder(realDir) != "" || len(sched.Queue(realDir)) != 0 {
		t.Fatal("expected empty scheduler after final release")
	}
}

func TestLiveWriteSchedulerConcurrentExclusivity(t *testing.T) {
	sched := NewLiveWriteScheduler()
	dir := t.TempDir()

	var active atomic.Int32
	var violations atomic.Int32
	const workers = 12
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		tid := NewTargetID()
		_ = i
		go func() {
			defer wg.Done()
			for {
				granted, _ := sched.AcquireOrQueue(dir, tid)
				if granted {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if cur := active.Add(1); cur > 1 {
				violations.Add(1)
			}
			time.Sleep(2 * time.Millisecond)
			active.Add(-1)
			sched.Release(dir, tid)
		}()
	}
	wg.Wait()
	if violations.Load() != 0 {
		t.Fatalf("detected %d concurrent live-write exclusivity violations", violations.Load())
	}
	if sched.Holder(dir) != "" || len(sched.Queue(dir)) != 0 {
		t.Fatalf("expected clean state after all workers released, holder=%q queue=%v", sched.Holder(dir), sched.Queue(dir))
	}
}

func TestLiveWriteSchedulerRichEntriesPromotionAfterHandoffAndWindowRelease(t *testing.T) {
	sched := NewLiveWriteScheduler()
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	e1 := LiveWriteEntry{TargetID: "t1", RunID: "r1", SessionID: "s1", Prompt: "prompt 1", OwnerWindowID: "win-a"}
	e2 := LiveWriteEntry{TargetID: "t2", RunID: "r2", SessionID: "s2", Prompt: "prompt 2", OwnerWindowID: "win-a"}
	e3 := LiveWriteEntry{TargetID: "t3", RunID: "r3", SessionID: "s3", Prompt: "prompt 3", OwnerWindowID: "win-b"}

	if granted, pos := sched.AcquireOrQueueEntry(dir1, e1); !granted || pos != 0 {
		t.Fatalf("e1 acquire = (%v, %d), want (true, 0)", granted, pos)
	}
	if granted, pos := sched.AcquireOrQueueEntry(dir1, e2); granted || pos != 1 {
		t.Fatalf("e2 acquire = (%v, %d), want (false, 1)", granted, pos)
	}
	if granted, pos := sched.AcquireOrQueueEntry(dir1, e3); granted || pos != 2 {
		t.Fatalf("e3 acquire = (%v, %d), want (false, 2)", granted, pos)
	}

	holder := sched.HolderEntry(dir1)
	if holder == nil || holder.TargetID != "t1" || holder.Prompt != "prompt 1" || holder.OwnerWindowID != "win-a" {
		t.Fatalf("HolderEntry = %+v", holder)
	}
	// Mutating returned copy must not affect internal holder.
	holder.Prompt = "mutated"
	if sched.HolderEntry(dir1).Prompt != "prompt 1" {
		t.Fatal("HolderEntry must return a copy")
	}

	// CancelQueued rejects active holder.
	if sched.CancelQueued(dir1, "t1") {
		t.Fatal("CancelQueued must return false for active holder")
	}

	// Atomic CompleteAndTakeNext promotes e2 to holder with zero handoff gap.
	next, ok := sched.CompleteAndTakeNext(dir1, "t1")
	if !ok || next == nil || next.TargetID != "t2" || next.Prompt != "prompt 2" || next.SessionID != "s2" {
		t.Fatalf("CompleteAndTakeNext = (%+v, %v), want e2", next, ok)
	}

	// TestAuditPromotionAfterHandoff: once e2 is handed off to holder, PromoteQueued MUST return (nil, false)
	// and MUST NOT leave a ghost canceled target as holder or remove it from holder.
	if promoted, ok := sched.PromoteQueued(dir1, "t2"); ok || promoted != nil {
		t.Fatalf("PromoteQueued after handoff = (%+v, %v), want (nil, false)", promoted, ok)
	}
	if sched.Holder(dir1) != "t2" {
		t.Fatalf("holder should still be t2, got %q", sched.Holder(dir1))
	}

	// PromoteQueued succeeds for still-queued e3.
	if promoted, ok := sched.PromoteQueued(dir1, "t3"); !ok || promoted == nil || promoted.TargetID != "t3" || promoted.Prompt != "prompt 3" {
		t.Fatalf("PromoteQueued(t3) = (%+v, %v), want e3", promoted, ok)
	}

	// ReleaseByWindow: win-a holds dir1 with queue [t4(win-a), t5(win-b)], and is queued on dir2 behind t6(win-b).
	sched.AcquireOrQueueEntry(dir1, LiveWriteEntry{TargetID: "t4", OwnerWindowID: "win-a", Prompt: "p4"})
	sched.AcquireOrQueueEntry(dir1, LiveWriteEntry{TargetID: "t5", OwnerWindowID: "win-b", Prompt: "p5"})
	sched.AcquireOrQueueEntry(dir2, LiveWriteEntry{TargetID: "t6", OwnerWindowID: "win-b", Prompt: "p6"})
	sched.AcquireOrQueueEntry(dir2, LiveWriteEntry{TargetID: "t7", OwnerWindowID: "win-a", Prompt: "p7"})

	woken := sched.ReleaseByWindow("win-a")
	if len(woken) != 1 || woken[0].TargetID != "t5" || woken[0].OwnerWindowID != "win-b" {
		t.Fatalf("ReleaseByWindow(win-a) woken = %+v, want [t5]", woken)
	}
	if sched.Holder(dir1) != "t5" || len(sched.Queue(dir1)) != 0 {
		t.Fatalf("dir1 state after ReleaseByWindow: holder=%q queue=%v", sched.Holder(dir1), sched.Queue(dir1))
	}
	if sched.Holder(dir2) != "t6" || len(sched.Queue(dir2)) != 0 {
		t.Fatalf("dir2 state after ReleaseByWindow: holder=%q queue=%v", sched.Holder(dir2), sched.Queue(dir2))
	}

	// Concurrent race between CompleteAndTakeNext and PromoteQueued: t_race must be claimed by AT MOST ONE side.
	for range 50 {
		raceDir := t.TempDir()
		sched.AcquireOrQueueEntry(raceDir, LiveWriteEntry{TargetID: "holder"})
		sched.AcquireOrQueueEntry(raceDir, LiveWriteEntry{TargetID: "waiter", Prompt: "work"})
		var handedOff, promoted atomic.Bool
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if n, ok := sched.CompleteAndTakeNext(raceDir, "holder"); ok && n != nil && n.TargetID == "waiter" {
				handedOff.Store(true)
			}
		}()
		go func() {
			defer wg.Done()
			if p, ok := sched.PromoteQueued(raceDir, "waiter"); ok && p != nil {
				promoted.Store(true)
			}
		}()
		wg.Wait()
		if handedOff.Load() && promoted.Load() {
			t.Fatal("waiter was BOTH handed off to live holder AND promoted to worktree")
		}
		if !handedOff.Load() && !promoted.Load() {
			t.Fatal("waiter was lost between CompleteAndTakeNext and PromoteQueued")
		}
	}
}

func TestVerificationStrictBaseSHAAndInvalidate(t *testing.T) {
	const baseSHA = "base-sha-strict"
	spec := makeVerifiedWorktreeTarget(baseSHA)

	// Empty or whitespace repoBaseSHA MUST NEVER bypass base commit validation.
	if spec.HasValidVerifySnapshot("") || spec.IsDiskVerified("") {
		t.Fatal("HasValidVerifySnapshot must reject empty repoBaseSHA")
	}
	if spec.HasValidVerifySnapshot("   ") || spec.IsDiskVerified("   ") {
		t.Fatal("HasValidVerifySnapshot must reject whitespace repoBaseSHA")
	}
	liveDirty := spec.Clone()
	liveDirty.Location = LocationLive
	liveDirty.DirtyBuffers = []string{"main.go"}
	liveDirty.LastVerifySnapshot.Mode = VerifyModeTempSnapshot
	if liveDirty.IsTempSnapshotVerified("") || liveDirty.IsTempSnapshotVerified("  ") {
		t.Fatal("IsTempSnapshotVerified must reject empty repoBaseSHA")
	}

	// InvalidateVerification marks VerifyPassed / VerifyVerifying as VerifyStale and clears snapshot.
	passed := spec.Clone()
	passed.InvalidateVerification()
	if passed.VerifyState != VerifyStale || passed.LastVerifySnapshot != nil {
		t.Fatalf("InvalidateVerification on passed: state=%q snap=%v, want stale/nil", passed.VerifyState, passed.LastVerifySnapshot)
	}

	verifying := spec.Clone()
	verifying.VerifyState = VerifyVerifying
	verifying.InvalidateVerification()
	if verifying.VerifyState != VerifyStale || verifying.LastVerifySnapshot != nil {
		t.Fatalf("InvalidateVerification on verifying: state=%q snap=%v, want stale/nil", verifying.VerifyState, verifying.LastVerifySnapshot)
	}

	failed := spec.Clone()
	failed.VerifyState = VerifyFailed
	failed.InvalidateVerification()
	if failed.VerifyState != VerifyFailed || failed.LastVerifySnapshot != nil {
		t.Fatalf("InvalidateVerification on failed: state=%q snap=%v, want failed/nil", failed.VerifyState, failed.LastVerifySnapshot)
	}

	var nilSpec *TargetSpec
	nilSpec.InvalidateVerification() // must not panic
}

func TestValidateDeleteWorktreeLiveRejectsNewIgnoredFileAndIncompleteScan(t *testing.T) {
	s := makeVerifiedWorktreeTarget("base-a1")
	s.WorktreeGitDir = "/repo/demo/.git/worktrees/wt-1"
	s.UncommittedCount = 0
	s.UntrackedCount = 0
	s.UnmergedCommits = 1

	// Verify WorktreeGitDir round-trips through Clone and JSON.
	raw, err := json.Marshal(s.Clone())
	if err != nil {
		t.Fatal(err)
	}
	var decoded TargetSpec
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.WorktreeGitDir != s.WorktreeGitDir {
		t.Fatalf("WorktreeGitDir round-trip = %q, want %q", decoded.WorktreeGitDir, s.WorktreeGitDir)
	}

	live := LiveWorktreeSnapshot{
		Availability:       AvailAvailable,
		WorktreeInstanceID: s.WorktreeInstanceID,
		HeadSHA:            s.HeadCommitSHA,
		Branch:             s.Branch,
		StatusDigest:       s.ChangesDigest,
		UncommittedCount:   s.UncommittedCount,
		UntrackedCount:     s.UntrackedCount,
		UnmergedCommits:    s.UnmergedCommits,
		IgnoredCount:       2,
		IgnoredDigest:      "ign-digest-v1",
		ScanIncomplete:     false,
	}
	confirm := NewDeleteWorktreeConfirmationWithLive(s, false, live)
	if confirm.IgnoredCount != 2 || confirm.IgnoredDigest != "ign-digest-v1" || confirm.ScanIncomplete {
		t.Fatalf("NewDeleteWorktreeConfirmationWithLive did not copy ignored/scan fields: %+v", confirm)
	}
	if err := ValidateDeleteWorktreeLive(s, AccessManage, confirm, live); err != nil {
		t.Fatalf("expected valid ignored-file snapshot to pass, got %v", err)
	}

	// New ignored file (count changed) MUST be rejected with ErrDeleteWorktreeMismatch.
	newIgnored := live
	newIgnored.IgnoredCount = 3
	err = ValidateDeleteWorktreeLive(s, AccessManage, confirm, newIgnored)
	if !errors.Is(err, ErrDeleteWorktreeMismatch) || !strings.Contains(err.Error(), "工作树本地/忽略文件在确认后发生变化，请重新审阅") {
		t.Fatalf("new ignored file count got %v, want ErrDeleteWorktreeMismatch with ignored-change message", err)
	}

	// Modified ignored file content (digest changed with same count) MUST be rejected.
	modIgnored := live
	modIgnored.IgnoredDigest = "ign-digest-v2"
	err = ValidateDeleteWorktreeLive(s, AccessManage, confirm, modIgnored)
	if !errors.Is(err, ErrDeleteWorktreeMismatch) || !strings.Contains(err.Error(), "工作树本地/忽略文件在确认后发生变化，请重新审阅") {
		t.Fatalf("modified ignored file digest got %v, want ErrDeleteWorktreeMismatch with ignored-change message", err)
	}

	// Incomplete live scan MUST be rejected with ErrDeleteWorktreeNotAllowed.
	incompleteLive := live
	incompleteLive.ScanIncomplete = true
	err = ValidateDeleteWorktreeLive(s, AccessManage, confirm, incompleteLive)
	if !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), "工作树文件扫描不完整，禁止删除") {
		t.Fatalf("incomplete live scan got %v, want ErrDeleteWorktreeNotAllowed with incomplete-scan message", err)
	}

	// Confirmation captured from an incomplete scan MUST also be rejected (both live and non-live).
	incompleteConfirm := NewDeleteWorktreeConfirmationWithLive(s, false, incompleteLive)
	err = ValidateDeleteWorktreeLive(s, AccessManage, incompleteConfirm, live)
	if !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), "工作树文件扫描不完整，禁止删除") {
		t.Fatalf("incomplete confirm live got %v, want ErrDeleteWorktreeNotAllowed with incomplete-scan message", err)
	}
	err = ValidateDeleteWorktree(s, AccessManage, incompleteConfirm)
	if !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), "工作树文件扫描不完整，禁止删除") {
		t.Fatalf("incomplete confirm non-live got %v, want ErrDeleteWorktreeNotAllowed with incomplete-scan message", err)
	}
}

func TestEffectiveDeleteAccessChecksBothRepoAndWorkdir(t *testing.T) {
	hub := NewHub("")
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo-a")
	wtDir := filepath.Join(tmp, "wt-a-1")
	for _, d := range []string{repoA, wtDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wtLink := filepath.Join(tmp, "wt-a-1-link")
	if err := os.Symlink(wtDir, wtLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	spec := makeVerifiedWorktreeTarget("base-a1")
	spec.RepoCanonicalID = repoA
	spec.Workdir = wtDir

	// Fail-closed on nil hub or nil spec.
	if got := EffectiveDeleteAccess(nil, spec, "win-1"); got != AccessReadOnlyPreview {
		t.Fatalf("nil hub access = %q, want %q", got, AccessReadOnlyPreview)
	}
	if got := EffectiveDeleteAccess(hub, nil, "win-1"); got != AccessReadOnlyPreview {
		t.Fatalf("nil spec access = %q, want %q", got, AccessReadOnlyPreview)
	}

	// Window 1 owns repoA and nobody else mounts wtDir => AccessManage.
	hub.RegisterWindow("win-1", repoA)
	if got := EffectiveDeleteAccess(hub, spec, "win-1"); got != AccessManage {
		t.Fatalf("win-1 solo access = %q, want %q", got, AccessManage)
	}
	if got := EffectiveDeleteAccess(hub, spec, "win-2"); got != AccessReadOnlyPreview {
		t.Fatalf("win-2 without repoA ownership = %q, want %q", got, AccessReadOnlyPreview)
	}

	// Window 2 opens wtDir directly (via symlink) => BOTH win-1 and win-2 are downgraded to AccessReadOnlyPreview!
	hub.RegisterWindow("win-2", wtLink)
	if got := EffectiveDeleteAccess(hub, spec, "win-1"); got != AccessReadOnlyPreview {
		t.Fatalf("win-1 access while win-2 has workdir open = %q, want %q", got, AccessReadOnlyPreview)
	}
	if got := EffectiveDeleteAccess(hub, spec, "win-2"); got != AccessReadOnlyPreview {
		t.Fatalf("win-2 access while win-1 owns repoA = %q, want %q", got, AccessReadOnlyPreview)
	}

	// Once win-2 closes wtDir, win-1 immediately regains AccessManage.
	hub.UnregisterWindow("win-2")
	if got := EffectiveDeleteAccess(hub, spec, "win-1"); got != AccessManage {
		t.Fatalf("win-1 access after win-2 closed wtDir = %q, want %q", got, AccessManage)
	}
}

func TestCancelAndPromoteQueuedAtomicRollbackOnPersistError(t *testing.T) {
	sched := NewLiveWriteScheduler()
	dir := t.TempDir()

	sched.AcquireOrQueueEntry(dir, LiveWriteEntry{TargetID: "t1", RunID: "r1", Prompt: "p1"})
	sched.AcquireOrQueueEntry(dir, LiveWriteEntry{TargetID: "t2", RunID: "r2", Prompt: "p2"})
	sched.AcquireOrQueueEntry(dir, LiveWriteEntry{TargetID: "t3", RunID: "r3", Prompt: "p3"})
	sched.AcquireOrQueueEntry(dir, LiveWriteEntry{TargetID: "t4", RunID: "r4", Prompt: "p4"})

	commitErr := errors.New("simulated persist failure")

	// 1. CancelQueuedAtomic on active holder returns (false, nil) and does NOT run onCommit.
	called := false
	ok, err := sched.CancelQueuedAtomic(dir, "t1", func() error {
		called = true
		return nil
	})
	if ok || err != nil || called {
		t.Fatalf("CancelQueuedAtomic on holder = (%v, %v, called=%v), want (false, nil, false)", ok, err, called)
	}

	// 2. CancelQueuedAtomic rollback restores t3 at exact original FIFO index 1.
	ok, err = sched.CancelQueuedAtomic(dir, "t3", func() error {
		return commitErr
	})
	if ok || !errors.Is(err, commitErr) {
		t.Fatalf("CancelQueuedAtomic rollback = (%v, %v), want (false, commitErr)", ok, err)
	}
	if want := []string{"t2", "t3", "t4"}; !slices.Equal(sched.Queue(dir), want) {
		t.Fatalf("Queue after CancelQueuedAtomic rollback = %v, want %v", sched.Queue(dir), want)
	}

	// 3. PromoteQueuedAtomic rollback restores t3 at exact original FIFO index 1.
	var seenEntry LiveWriteEntry
	promoted, ok, err := sched.PromoteQueuedAtomic(dir, "t3", func(e LiveWriteEntry) error {
		seenEntry = e
		return commitErr
	})
	if promoted != nil || ok || !errors.Is(err, commitErr) {
		t.Fatalf("PromoteQueuedAtomic rollback = (%+v, %v, %v), want (nil, false, commitErr)", promoted, ok, err)
	}
	if seenEntry.TargetID != "t3" || seenEntry.RunID != "r3" || seenEntry.Prompt != "p3" {
		t.Fatalf("PromoteQueuedAtomic onCommit received %+v, want t3/r3/p3", seenEntry)
	}
	if want := []string{"t2", "t3", "t4"}; !slices.Equal(sched.Queue(dir), want) {
		t.Fatalf("Queue after PromoteQueuedAtomic rollback = %v, want %v", sched.Queue(dir), want)
	}

	// 4. Succeeding CancelQueuedAtomic and PromoteQueuedAtomic remove entries cleanly.
	if ok, err := sched.CancelQueuedAtomic(dir, "t3", func() error { return nil }); !ok || err != nil {
		t.Fatalf("CancelQueuedAtomic success = (%v, %v), want (true, nil)", ok, err)
	}
	if want := []string{"t2", "t4"}; !slices.Equal(sched.Queue(dir), want) {
		t.Fatalf("Queue after cancel t3 = %v, want %v", sched.Queue(dir), want)
	}
	if promoted, ok, err := sched.PromoteQueuedAtomic(dir, "t2", func(e LiveWriteEntry) error { return nil }); !ok || err != nil || promoted == nil || promoted.TargetID != "t2" {
		t.Fatalf("PromoteQueuedAtomic success = (%+v, %v, %v), want t2", promoted, ok, err)
	}
	if want := []string{"t4"}; !slices.Equal(sched.Queue(dir), want) {
		t.Fatalf("Queue after promote t2 = %v, want %v", sched.Queue(dir), want)
	}

	// 5. Concurrent TestEdgeLosingCancel: failing CancelQueuedAtomic racing with CompleteAndTakeNext NEVER loses waiter!
	for range 50 {
		raceDir := t.TempDir()
		sched.AcquireOrQueueEntry(raceDir, LiveWriteEntry{TargetID: "holder"})
		sched.AcquireOrQueueEntry(raceDir, LiveWriteEntry{TargetID: "waiter", Prompt: "work"})
		var woken atomic.Bool
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = sched.CancelQueuedAtomic(raceDir, "waiter", func() error {
				return commitErr
			})
		}()
		go func() {
			defer wg.Done()
			if next, ok := sched.CompleteAndTakeNext(raceDir, "holder"); ok && next != nil && next.TargetID == "waiter" {
				woken.Store(true)
			}
		}()
		wg.Wait()
		if !woken.Load() || sched.Holder(raceDir) != "waiter" {
			t.Fatalf("waiter lost under concurrent failing CancelQueuedAtomic: woken=%v holder=%q queue=%v",
				woken.Load(), sched.Holder(raceDir), sched.Queue(raceDir))
		}
	}
}

func TestValidateDeleteWorktreeLiveRejectsWorktreeInstanceIDMismatch(t *testing.T) {
	s := makeVerifiedWorktreeTarget("base-p01")
	s.WorktreeInstanceID = "wt-inst-001"
	s.UncommittedCount = 0
	s.UntrackedCount = 0
	s.UnmergedCommits = 1

	// WorktreeInstanceID round-trips through Clone and JSON.
	raw, err := json.Marshal(s.Clone())
	if err != nil {
		t.Fatal(err)
	}
	var decoded TargetSpec
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.WorktreeInstanceID != "wt-inst-001" {
		t.Fatalf("WorktreeInstanceID JSON round-trip = %q, want wt-inst-001", decoded.WorktreeInstanceID)
	}

	live := LiveWorktreeSnapshot{
		Availability:       AvailAvailable,
		WorktreeInstanceID: "wt-inst-001",
		HeadSHA:            s.HeadCommitSHA,
		Branch:             s.Branch,
		StatusDigest:       s.ChangesDigest,
		UncommittedCount:   s.UncommittedCount,
		UntrackedCount:     s.UntrackedCount,
		UnmergedCommits:    s.UnmergedCommits,
	}
	confirm := NewDeleteWorktreeConfirmationWithLive(s, false, live)
	if confirm.WorktreeInstanceID != "wt-inst-001" {
		t.Fatalf("confirm.WorktreeInstanceID = %q, want wt-inst-001", confirm.WorktreeInstanceID)
	}
	if err := ValidateDeleteWorktreeLive(s, AccessManage, confirm, live); err != nil {
		t.Fatalf("expected matching WorktreeInstanceID to pass, got %v", err)
	}

	// Fallback to spec.WorktreeInstanceID when live.WorktreeInstanceID is empty at confirmation capture.
	liveEmptyID := live
	liveEmptyID.WorktreeInstanceID = ""
	fallbackConfirm := NewDeleteWorktreeConfirmationWithLive(s, false, liveEmptyID)
	if fallbackConfirm.WorktreeInstanceID != "wt-inst-001" {
		t.Fatalf("fallback confirm.WorktreeInstanceID = %q, want wt-inst-001", fallbackConfirm.WorktreeInstanceID)
	}

	// 1. Live instance ID changed after confirmation (worktree recreated at same path).
	recreatedLive := live
	recreatedLive.WorktreeInstanceID = "wt-inst-002"
	err = ValidateDeleteWorktreeLive(s, AccessManage, confirm, recreatedLive)
	if !errors.Is(err, ErrDeleteWorktreeMismatch) || !strings.Contains(err.Error(), "工作树实例标识已变化，可能已被重建，请重新审阅") {
		t.Fatalf("recreated live WorktreeInstanceID got %v, want ErrDeleteWorktreeMismatch with instance-changed message", err)
	}

	// 2. Live instance ID disappeared on an available worktree (replaced with untracked dir).
	err = ValidateDeleteWorktreeLive(s, AccessManage, confirm, liveEmptyID)
	if !errors.Is(err, ErrDeleteWorktreeMismatch) || !strings.Contains(err.Error(), "工作树实例标识已变化，可能已被重建，请重新审阅") {
		t.Fatalf("empty live WorktreeInstanceID got %v, want ErrDeleteWorktreeMismatch with instance-changed message", err)
	}

	// 3. Confirm matches recreated live, but differs from spec.WorktreeInstanceID -> MUST still reject!
	recreatedConfirm := NewDeleteWorktreeConfirmationWithLive(s, false, recreatedLive)
	if recreatedConfirm.WorktreeInstanceID != "wt-inst-002" {
		t.Fatalf("recreatedConfirm.WorktreeInstanceID = %q, want wt-inst-002", recreatedConfirm.WorktreeInstanceID)
	}
	err = ValidateDeleteWorktreeLive(s, AccessManage, recreatedConfirm, recreatedLive)
	if !errors.Is(err, ErrDeleteWorktreeMismatch) || !strings.Contains(err.Error(), "工作树实例标识已变化，可能已被重建，请重新审阅") {
		t.Fatalf("spec vs live WorktreeInstanceID mismatch got %v, want ErrDeleteWorktreeMismatch", err)
	}

	// 4. Legacy unstamped target (empty spec.WorktreeInstanceID) with AvailAvailable MUST be rejected
	// even if confirm and live both carry a freshly probed WorktreeInstanceID!
	legacy := s.Clone()
	legacy.WorktreeInstanceID = ""
	legacyConfirm := NewDeleteWorktreeConfirmationWithLive(legacy, false, live)
	if legacyConfirm.WorktreeInstanceID != "wt-inst-001" {
		t.Fatalf("legacyConfirm.WorktreeInstanceID = %q, want wt-inst-001", legacyConfirm.WorktreeInstanceID)
	}
	err = ValidateDeleteWorktreeLive(legacy, AccessManage, legacyConfirm, live)
	if !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), legacyUnstampedWorktreeDeleteReason) {
		t.Fatalf("legacy unstamped AvailAvailable got %v, want ErrDeleteWorktreeNotAllowed with legacy reason", err)
	}
	err = ValidateDeleteWorktreeLive(legacy, AccessManage, legacyConfirm, recreatedLive)
	if !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), legacyUnstampedWorktreeDeleteReason) {
		t.Fatalf("legacy unstamped recreated live got %v, want ErrDeleteWorktreeNotAllowed with legacy reason", err)
	}

	// 5. Missing worktree cleanup (DeleteBranch=false) remains allowed when directory no longer exists on disk.
	missing := s.Clone()
	missing.Availability = AvailMissing
	missing.UncommittedCount = 0
	missing.UntrackedCount = 0
	missing.UnmergedCommits = 0
	missingLive := LiveWorktreeSnapshot{Availability: AvailMissing}
	missingConfirm := NewDeleteWorktreeConfirmationWithLive(missing, false, missingLive)
	if err := ValidateDeleteWorktreeLive(missing, AccessManage, missingConfirm, missingLive); err != nil {
		t.Fatalf("missing worktree cleanup should pass when dir is absent, got %v", err)
	}
}

func TestCanVerifyWithRuntimeRejectsRunningSessionAndBlockingRequests(t *testing.T) {
	spec := makeVerifiedWorktreeTarget("base-p04")

	if !CanVerify(spec, AccessManage) {
		t.Fatal("baseline spec should satisfy CanVerify")
	}
	if !CanVerifyWithRuntime(spec, AccessManage, false, 0) {
		t.Fatal("idle session with 0 blocking requests should satisfy CanVerifyWithRuntime")
	}
	if CanVerifyWithRuntime(spec, AccessManage, true, 0) {
		t.Fatal("CanVerifyWithRuntime must reject running session")
	}
	if CanVerifyWithRuntime(spec, AccessManage, false, 1) {
		t.Fatal("CanVerifyWithRuntime must reject blockingRequests > 0")
	}
	if CanVerifyWithRuntime(spec, AccessManage, true, 2) {
		t.Fatal("CanVerifyWithRuntime must reject running session with blockingRequests > 0")
	}

	// Still enforces CanVerify invariants when runtime is idle.
	if CanVerifyWithRuntime(nil, AccessManage, false, 0) {
		t.Fatal("CanVerifyWithRuntime must reject nil spec")
	}
	if CanVerifyWithRuntime(spec, AccessReadOnlyPreview, false, 0) {
		t.Fatal("CanVerifyWithRuntime must reject read-only preview access")
	}
	readOnly := spec.Clone()
	readOnly.Permission = PermReadOnly
	if CanVerifyWithRuntime(readOnly, AccessManage, false, 0) {
		t.Fatal("CanVerifyWithRuntime must reject PermReadOnly")
	}
	verifying := spec.Clone()
	verifying.VerifyState = VerifyVerifying
	if CanVerifyWithRuntime(verifying, AccessManage, false, 0) {
		t.Fatal("CanVerifyWithRuntime must reject VerifyVerifying")
	}
	running := spec.Clone()
	running.ExecState = ExecRunning
	if CanVerifyWithRuntime(running, AccessManage, false, 0) {
		t.Fatal("CanVerifyWithRuntime must reject ExecRunning target")
	}
}

func TestInvalidateVerificationClearsActiveVerifyOpIDAndPreservesOriginBase(t *testing.T) {
	// 1. NewVerifyOpID generates unique, non-empty IDs concurrently under -race.
	const nIDs = 64
	ids := make([]string, nIDs)
	var wg sync.WaitGroup
	wg.Add(nIDs)
	for i := range nIDs {
		go func() {
			defer wg.Done()
			ids[i] = NewVerifyOpID()
		}()
	}
	wg.Wait()
	seen := make(map[string]bool, nIDs)
	for _, id := range ids {
		if !strings.HasPrefix(id, "vop-") {
			t.Fatalf("unexpected VerifyOpID format %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate VerifyOpID %q", id)
		}
		seen[id] = true
	}

	// 2. EffectiveDiffBaseSHA prefers OriginBaseCommitSHA and falls back to BaseCommitSHA.
	var nilSpec *TargetSpec
	if got := nilSpec.EffectiveDiffBaseSHA(); got != "" {
		t.Fatalf("nil EffectiveDiffBaseSHA = %q, want empty", got)
	}
	spec := makeVerifiedWorktreeTarget("integrated-base-sha")
	if got := spec.EffectiveDiffBaseSHA(); got != "integrated-base-sha" {
		t.Fatalf("fallback EffectiveDiffBaseSHA = %q, want integrated-base-sha", got)
	}
	spec.OriginBaseCommitSHA = "origin-base-sha-0"
	spec.ActiveVerifyOpID = NewVerifyOpID()
	spec.LastVerifySnapshot.VerifyOpID = spec.ActiveVerifyOpID
	if got := spec.EffectiveDiffBaseSHA(); got != "origin-base-sha-0" {
		t.Fatalf("OriginBaseCommitSHA EffectiveDiffBaseSHA = %q, want origin-base-sha-0", got)
	}

	// 3. Clone and JSON preserve OriginBaseCommitSHA, ActiveVerifyOpID, and VerificationSnapshot.VerifyOpID.
	cloned := spec.Clone()
	if cloned.OriginBaseCommitSHA != "origin-base-sha-0" || cloned.ActiveVerifyOpID != spec.ActiveVerifyOpID ||
		cloned.LastVerifySnapshot == nil || cloned.LastVerifySnapshot.VerifyOpID != spec.ActiveVerifyOpID {
		t.Fatalf("Clone did not preserve P0-5 fields: %+v", cloned)
	}
	raw, err := json.Marshal(cloned)
	if err != nil {
		t.Fatal(err)
	}
	var decoded TargetSpec
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.OriginBaseCommitSHA != "origin-base-sha-0" || decoded.ActiveVerifyOpID != spec.ActiveVerifyOpID ||
		decoded.LastVerifySnapshot == nil || decoded.LastVerifySnapshot.VerifyOpID != spec.ActiveVerifyOpID {
		t.Fatalf("JSON round-trip did not preserve P0-5 fields: %+v", decoded)
	}

	// 4. CanMerge / HasValidVerifySnapshot require repoBaseSHA to match BaseCommitSHA (moving main blocks merge).
	if !CanMerge(spec, AccessManage, "integrated-base-sha", 0) {
		t.Fatal("expected CanMerge true when repoBaseSHA matches BaseCommitSHA")
	}
	if CanMerge(spec, AccessManage, "main-moved-ahead-sha", 0) {
		t.Fatal("CanMerge must return false when main branch advanced without integration")
	}

	// 5. InvalidateVerification clears ActiveVerifyOpID + LastVerifySnapshot, transitions Verifying/Passed -> Stale,
	//    and preserves OriginBaseCommitSHA & BaseCommitSHA.
	verifying := spec.Clone()
	verifying.VerifyState = VerifyVerifying
	verifying.ActiveVerifyOpID = NewVerifyOpID()
	verifying.InvalidateVerification()
	if verifying.VerifyState != VerifyStale || verifying.ActiveVerifyOpID != "" || verifying.LastVerifySnapshot != nil {
		t.Fatalf("InvalidateVerification(verifying) = (state=%q op=%q snap=%v), want (stale, empty, nil)",
			verifying.VerifyState, verifying.ActiveVerifyOpID, verifying.LastVerifySnapshot)
	}
	if verifying.OriginBaseCommitSHA != "origin-base-sha-0" || verifying.BaseCommitSHA != "integrated-base-sha" {
		t.Fatalf("InvalidateVerification mutated base SHAs: origin=%q base=%q",
			verifying.OriginBaseCommitSHA, verifying.BaseCommitSHA)
	}

	passed := spec.Clone()
	passed.InvalidateVerification()
	if passed.VerifyState != VerifyStale || passed.ActiveVerifyOpID != "" || passed.LastVerifySnapshot != nil || passed.BaseIntegrated != nil {
		t.Fatalf("InvalidateVerification(passed) = (state=%q op=%q snap=%v baseInt=%v), want (stale, empty, nil, nil)",
			passed.VerifyState, passed.ActiveVerifyOpID, passed.LastVerifySnapshot, passed.BaseIntegrated)
	}
	if passed.OriginBaseCommitSHA != "origin-base-sha-0" {
		t.Fatalf("InvalidateVerification(passed) clobbered OriginBaseCommitSHA: %q", passed.OriginBaseCommitSHA)
	}

	failed := spec.Clone()
	failed.VerifyState = VerifyFailed
	failed.ActiveVerifyOpID = NewVerifyOpID()
	failed.InvalidateVerification()
	if failed.VerifyState != VerifyFailed || failed.ActiveVerifyOpID != "" || failed.LastVerifySnapshot != nil || failed.BaseIntegrated != nil {
		t.Fatalf("InvalidateVerification(failed) = (state=%q op=%q snap=%v baseInt=%v), want (failed, empty, nil, nil)",
			failed.VerifyState, failed.ActiveVerifyOpID, failed.LastVerifySnapshot, failed.BaseIntegrated)
	}

	// 6. PromoteQueuedLiveToWorktreeWithBase initializes OriginBaseCommitSHA, nil BaseIntegrated, and empty ActiveVerifyOpID.
	queuedLive := makeVerifiedWorktreeTarget("old-base")
	queuedLive.Location = LocationLive
	queuedLive.ExecState = ExecQueued
	queuedLive.ActiveVerifyOpID = "vop-old"
	_, promoted, err := PromoteQueuedLiveToWorktreeWithBase(queuedLive, "/tmp/wt-promoted-p05", "agent/p05", "fresh-base-p05")
	if err != nil {
		t.Fatalf("PromoteQueuedLiveToWorktreeWithBase failed: %v", err)
	}
	if promoted.OriginBaseCommitSHA != "fresh-base-p05" || promoted.BaseCommitSHA != "fresh-base-p05" ||
		promoted.ActiveVerifyOpID != "" || promoted.BaseIntegrated != nil {
		t.Fatalf("promoted P0-5/P0-6 fields mismatch: origin=%q base=%q op=%q baseInt=%v",
			promoted.OriginBaseCommitSHA, promoted.BaseCommitSHA, promoted.ActiveVerifyOpID, promoted.BaseIntegrated)
	}
}

func TestCancelWindowQueuedOnlyPreservesActiveHolderAndRemovesQueued(t *testing.T) {
	sched := NewLiveWriteScheduler()
	tmp := t.TempDir()
	dir1 := filepath.Join(tmp, "a-dir1")
	dir2 := filepath.Join(tmp, "b-dir2")
	dir3 := filepath.Join(tmp, "c-dir3")
	for _, d := range []string{dir1, dir2, dir3} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// dir1: win-a holds t-a1; queue has [t-a2(win-a), t-b1(win-b), t-a3(win-a), t-b2(win-b)].
	if g, p := sched.AcquireOrQueueEntry(dir1, LiveWriteEntry{TargetID: "t-a1", RunID: "r-a1", SessionID: "s-a1", Prompt: "a1", OwnerWindowID: "win-a"}); !g || p != 0 {
		t.Fatalf("t-a1 acquire = (%v, %d), want (true, 0)", g, p)
	}
	sched.AcquireOrQueueEntry(dir1, LiveWriteEntry{TargetID: "t-a2", RunID: "r-a2", SessionID: "s-a2", Prompt: "a2", OwnerWindowID: "win-a"})
	sched.AcquireOrQueueEntry(dir1, LiveWriteEntry{TargetID: "t-b1", RunID: "r-b1", SessionID: "s-b1", Prompt: "b1", OwnerWindowID: "win-b"})
	sched.AcquireOrQueueEntry(dir1, LiveWriteEntry{TargetID: "t-a3", RunID: "r-a3", SessionID: "s-a3", Prompt: "a3", OwnerWindowID: "win-a"})
	sched.AcquireOrQueueEntry(dir1, LiveWriteEntry{TargetID: "t-b2", RunID: "r-b2", SessionID: "s-b2", Prompt: "b2", OwnerWindowID: "win-b"})

	// dir2: win-b holds t-b0; queue has [t-a4(win-a), t-b3(win-b)].
	if g, p := sched.AcquireOrQueueEntry(dir2, LiveWriteEntry{TargetID: "t-b0", RunID: "r-b0", SessionID: "s-b0", Prompt: "b0", OwnerWindowID: "win-b"}); !g || p != 0 {
		t.Fatalf("t-b0 acquire = (%v, %d), want (true, 0)", g, p)
	}
	sched.AcquireOrQueueEntry(dir2, LiveWriteEntry{TargetID: "t-a4", RunID: "r-a4", SessionID: "s-a4", Prompt: "a4", OwnerWindowID: "win-a"})
	sched.AcquireOrQueueEntry(dir2, LiveWriteEntry{TargetID: "t-b3", RunID: "r-b3", SessionID: "s-b3", Prompt: "b3", OwnerWindowID: "win-b"})

	// dir3: win-a holds t-a5 with no waiters.
	if g, p := sched.AcquireOrQueueEntry(dir3, LiveWriteEntry{TargetID: "t-a5", RunID: "r-a5", SessionID: "s-a5", Prompt: "a5", OwnerWindowID: "win-a"}); !g || p != 0 {
		t.Fatalf("t-a5 acquire = (%v, %d), want (true, 0)", g, p)
	}

	// Empty windowID is a no-op.
	if rem, act := sched.CancelWindowQueuedOnly("   "); len(rem) != 0 || len(act) != 0 {
		t.Fatalf("blank CancelWindowQueuedOnly = (%+v, %+v), want empty", rem, act)
	}

	// CancelWindowQueuedOnly("win-a"): removes ONLY queued entries owned by win-a,
	// preserves win-a active holders (preventing concurrent writes in dir1!),
	// and preserves win-b FIFO queue order.
	removed, active := sched.CancelWindowQueuedOnly("win-a")

	gotRemovedIDs := make([]string, len(removed))
	for i, e := range removed {
		gotRemovedIDs[i] = e.TargetID
	}
	if want := []string{"t-a2", "t-a3", "t-a4"}; !slices.Equal(gotRemovedIDs, want) {
		t.Fatalf("removedQueued = %v, want %v", gotRemovedIDs, want)
	}

	if len(active) != 2 {
		t.Fatalf("activeHolders len = %d, want 2 (%+v)", len(active), active)
	}
	if active[0].Workdir != canonicalDir(dir1) || active[0].Entry.TargetID != "t-a1" || active[0].Entry.SessionID != "s-a1" {
		t.Fatalf("active[0] = %+v, want dir1/t-a1/s-a1", active[0])
	}
	if active[1].Workdir != canonicalDir(dir3) || active[1].Entry.TargetID != "t-a5" || active[1].Entry.SessionID != "s-a5" {
		t.Fatalf("active[1] = %+v, want dir3/t-a5/s-a5", active[1])
	}

	// Mutating returned activeHolders entry must NOT mutate scheduler state.
	active[0].Entry.Prompt = "mutated"
	if sched.HolderEntry(dir1).Prompt != "a1" {
		t.Fatal("CancelWindowQueuedOnly must return a value copy of active holder")
	}

	// Critical P0-4 invariant: win-a STILL holds dir1 & dir3; win-b MUST NOT have been handed off yet!
	if got := sched.Holder(dir1); got != "t-a1" {
		t.Fatalf("dir1 holder = %q, want t-a1 (must NOT evict active holder before backend drains)", got)
	}
	if want := []string{"t-b1", "t-b2"}; !slices.Equal(sched.Queue(dir1), want) {
		t.Fatalf("dir1 queue = %v, want %v", sched.Queue(dir1), want)
	}
	if got := sched.Holder(dir2); got != "t-b0" {
		t.Fatalf("dir2 holder = %q, want t-b0", got)
	}
	if want := []string{"t-b3"}; !slices.Equal(sched.Queue(dir2), want) {
		t.Fatalf("dir2 queue = %v, want %v", sched.Queue(dir2), want)
	}
	if got := sched.Holder(dir3); got != "t-a5" || len(sched.Queue(dir3)) != 0 {
		t.Fatalf("dir3 state = (holder=%q, queue=%v), want (t-a5, nil)", sched.Holder(dir3), sched.Queue(dir3))
	}

	// After backend drains, releasing each active holder via CompleteAndTakeNext(h.Workdir, h.Entry.TargetID)
	// cleanly hands off dir1 to t-b1 (Window B) and frees dir3!
	next1, ok1 := sched.CompleteAndTakeNext(active[0].Workdir, active[0].Entry.TargetID)
	if !ok1 || next1 == nil || next1.TargetID != "t-b1" || next1.OwnerWindowID != "win-b" {
		t.Fatalf("CompleteAndTakeNext(dir1, t-a1) = (%+v, %v), want t-b1/win-b", next1, ok1)
	}
	if got := sched.Holder(dir1); got != "t-b1" {
		t.Fatalf("dir1 holder after drain release = %q, want t-b1", got)
	}
	if want := []string{"t-b2"}; !slices.Equal(sched.Queue(dir1), want) {
		t.Fatalf("dir1 queue after drain release = %v, want %v", sched.Queue(dir1), want)
	}
	next3, ok3 := sched.CompleteAndTakeNext(active[1].Workdir, active[1].Entry.TargetID)
	if ok3 || next3 != nil {
		t.Fatalf("CompleteAndTakeNext(dir3, t-a5) = (%+v, %v), want (nil, false)", next3, ok3)
	}
	if sched.Holder(dir3) != "" || len(sched.Queue(dir3)) != 0 {
		t.Fatalf("dir3 should be idle after release, got holder=%q queue=%v", sched.Holder(dir3), sched.Queue(dir3))
	}

	// Empty slot cleanup: if a slot has holder == nil and only win-a queued entries,
	// CancelWindowQueuedOnly cleans up the empty slot from the map.
	sched.mu.Lock()
	emptyKey := canonicalDir(filepath.Join(tmp, "d-empty"))
	sched.slots[emptyKey] = &liveWriteSlot{
		holder: nil,
		queue:  []LiveWriteEntry{{TargetID: "t-orphan", OwnerWindowID: "win-a"}},
	}
	sched.mu.Unlock()
	remEmpty, actEmpty := sched.CancelWindowQueuedOnly("win-a")
	if len(remEmpty) != 1 || remEmpty[0].TargetID != "t-orphan" || len(actEmpty) != 0 {
		t.Fatalf("orphan slot CancelWindowQueuedOnly = (%+v, %+v), want ([t-orphan], nil)", remEmpty, actEmpty)
	}
	sched.mu.Lock()
	_, stillExists := sched.slots[emptyKey]
	sched.mu.Unlock()
	if stillExists {
		t.Fatal("CancelWindowQueuedOnly must delete empty slot when holder == nil and queue becomes empty")
	}

	// Deterministic barrier check: while win-a is pinned active, CancelWindowQueuedOnly
	// must remove only win-a's queued entries and NEVER hand the lock to win-b before win-a exits.
	{
		pinDir := t.TempDir()
		sched.AcquireOrQueueEntry(pinDir, LiveWriteEntry{TargetID: "a-hold", SessionID: "sa", OwnerWindowID: "win-a"})
		sched.AcquireOrQueueEntry(pinDir, LiveWriteEntry{TargetID: "a-queued", SessionID: "sa2", OwnerWindowID: "win-a"})
		sched.AcquireOrQueueEntry(pinDir, LiveWriteEntry{TargetID: "b-wait", SessionID: "sb", OwnerWindowID: "win-b"})

		remPin, actPin := sched.CancelWindowQueuedOnly("win-a")
		if len(remPin) != 1 || remPin[0].TargetID != "a-queued" {
			t.Fatalf("pinned CancelWindowQueuedOnly removed = %+v, want [a-queued]", remPin)
		}
		if len(actPin) != 1 || actPin[0].Entry.TargetID != "a-hold" {
			t.Fatalf("pinned CancelWindowQueuedOnly active = %+v, want [a-hold]", actPin)
		}
		if got := sched.Holder(pinDir); got != "a-hold" {
			t.Fatalf("holder while win-a still unwinding = %q, want a-hold", got)
		}
		next, ok := sched.CompleteAndTakeNext(pinDir, "a-hold")
		if !ok || next == nil || next.TargetID != "b-wait" || sched.Holder(pinDir) != "b-wait" {
			t.Fatalf("expected clean handoff to b-wait after a-hold exits, got (%+v, %v, holder=%q)", next, ok, sched.Holder(pinDir))
		}
		sched.Release(pinDir, "b-wait")
	}

	// Concurrent -race drain verification: racing CancelWindowQueuedOnly with backend exit + CompleteAndTakeNext
	// MUST NEVER allow Window A and Window B to execute concurrently (inFlight never > 1,
	// and b-wait only starts strictly after win-a exits).
	for range 40 {
		raceDir := t.TempDir()
		sched.AcquireOrQueueEntry(raceDir, LiveWriteEntry{TargetID: "a-hold", SessionID: "sa", OwnerWindowID: "win-a"})
		sched.AcquireOrQueueEntry(raceDir, LiveWriteEntry{TargetID: "a-queued", SessionID: "sa2", OwnerWindowID: "win-a"})
		sched.AcquireOrQueueEntry(raceDir, LiveWriteEntry{TargetID: "b-wait", SessionID: "sb", OwnerWindowID: "win-b"})

		var inFlight atomic.Int32
		inFlight.Store(1) // a-hold is actively executing
		var aHoldExited atomic.Bool
		var overlapDetected atomic.Bool
		var foreignRemoved atomic.Bool
		var foreignHolder atomic.Bool
		var bStarted atomic.Bool

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			removed, holders := sched.CancelWindowQueuedOnly("win-a")
			for _, r := range removed {
				if r.OwnerWindowID != "win-a" {
					foreignRemoved.Store(true)
				}
			}
			for _, h := range holders {
				if h.Entry.OwnerWindowID != "win-a" {
					foreignHolder.Store(true)
				}
			}
		}()
		go func() {
			defer wg.Done()
			// Simulate win-a backend unwinding before releasing.
			time.Sleep(time.Millisecond)
			if inFlight.Add(-1) != 0 {
				overlapDetected.Store(true)
			}
			aHoldExited.Store(true)
			if next, ok := sched.CompleteAndTakeNext(raceDir, "a-hold"); ok && next != nil {
				if next.TargetID == "b-wait" {
					if !aHoldExited.Load() || inFlight.Add(1) != 1 {
						overlapDetected.Store(true)
					}
					bStarted.Store(true)
					inFlight.Add(-1)
				} else if next.TargetID == "a-queued" {
					// If CompleteAndTakeNext won the race before CancelWindowQueuedOnly,
					// run and unwind a-queued before handing off to b-wait.
					if !aHoldExited.Load() || inFlight.Add(1) != 1 {
						overlapDetected.Store(true)
					}
					if inFlight.Add(-1) != 0 {
						overlapDetected.Store(true)
					}
					if n2, ok2 := sched.CompleteAndTakeNext(raceDir, "a-queued"); ok2 && n2 != nil && n2.TargetID == "b-wait" {
						if inFlight.Add(1) != 1 {
							overlapDetected.Store(true)
						}
						bStarted.Store(true)
						inFlight.Add(-1)
					}
				}
			}
		}()
		wg.Wait()
		if overlapDetected.Load() {
			t.Fatal("detected concurrent Window A / Window B live-write overlap during drain")
		}
		if foreignRemoved.Load() || foreignHolder.Load() {
			t.Fatalf("CancelWindowQueuedOnly touched foreign window entries (foreignRemoved=%v foreignHolder=%v)", foreignRemoved.Load(), foreignHolder.Load())
		}
		if !bStarted.Load() || sched.Holder(raceDir) != "b-wait" {
			t.Fatalf("expected clean handoff to b-wait after win-a drained, bStarted=%v holder=%q", bStarted.Load(), sched.Holder(raceDir))
		}
		sched.Release(raceDir, "b-wait")
	}
}

func TestCanMergeRejectsNilOrFalseBaseIntegratedEvenWhenBaseSHAMatches(t *testing.T) {
	const repoBaseSHA = "origin-base-sha-exact-match"

	// Baseline: BaseCommitSHA == repoBaseSHA AND both BaseIntegrated == true => CanMerge is true.
	base := makeVerifiedWorktreeTarget(repoBaseSHA)
	if !base.HasValidVerifySnapshot(repoBaseSHA) {
		t.Fatal("baseline spec should satisfy HasValidVerifySnapshot")
	}
	if !CanMerge(base, AccessManage, repoBaseSHA, 0) {
		t.Fatal("baseline spec with explicit BaseIntegrated=true on both spec and snapshot should satisfy CanMerge")
	}

	// TestFourthAmendedOrigin matrix: even when BaseCommitSHA == repoBaseSHA and VerifyState == VerifyPassed
	// and HasValidVerifySnapshot == true, any nil (unknown) or false (diverged/amended history) MUST block CanMerge!
	cases := []struct {
		name        string
		specInt     *bool
		snapInt     *bool
		wantValid   bool
		wantMergeOK bool
	}{
		{"both_nil_unknown", nil, nil, true, false},
		{"both_false_amended_origin", BoolPtr(false), BoolPtr(false), true, false},
		{"spec_true_snap_nil", BoolPtr(true), nil, true, false},
		{"spec_true_snap_false", BoolPtr(true), BoolPtr(false), true, false},
		{"spec_nil_snap_true", nil, BoolPtr(true), true, false},
		{"spec_false_snap_true", BoolPtr(false), BoolPtr(true), true, false},
		{"both_true_integrated", BoolPtr(true), BoolPtr(true), true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := makeVerifiedWorktreeTarget(repoBaseSHA)
			s.BaseIntegrated = cloneBoolPtr(tc.specInt)
			s.LastVerifySnapshot.BaseIntegrated = cloneBoolPtr(tc.snapInt)

			// HasValidVerifySnapshot remains usable for reporting that the WT's own tests passed.
			if got := s.HasValidVerifySnapshot(repoBaseSHA); got != tc.wantValid {
				t.Fatalf("HasValidVerifySnapshot = %v, want %v", got, tc.wantValid)
			}
			if got := CanMerge(s, AccessManage, repoBaseSHA, 0); got != tc.wantMergeOK {
				t.Fatalf("CanMerge = %v, want %v (spec.BaseIntegrated=%v snap.BaseIntegrated=%v)",
					got, tc.wantMergeOK, s.BaseIntegrated, s.LastVerifySnapshot.BaseIntegrated)
			}
		})
	}

	// Clone deep-copies *bool pointers on BOTH TargetSpec and VerificationSnapshot (no aliasing!).
	orig := makeVerifiedWorktreeTarget(repoBaseSHA)
	cloned := orig.Clone()
	if cloned.BaseIntegrated == orig.BaseIntegrated {
		t.Fatal("TargetSpec.Clone aliased BaseIntegrated pointer")
	}
	if cloned.LastVerifySnapshot.BaseIntegrated == orig.LastVerifySnapshot.BaseIntegrated {
		t.Fatal("VerificationSnapshot.Clone aliased BaseIntegrated pointer")
	}
	*cloned.BaseIntegrated = false
	*cloned.LastVerifySnapshot.BaseIntegrated = false
	if orig.BaseIntegrated == nil || !*orig.BaseIntegrated {
		t.Fatal("mutating cloned TargetSpec.BaseIntegrated mutated original")
	}
	if orig.LastVerifySnapshot.BaseIntegrated == nil || !*orig.LastVerifySnapshot.BaseIntegrated {
		t.Fatal("mutating cloned VerificationSnapshot.BaseIntegrated mutated original")
	}
	if !CanMerge(orig, AccessManage, repoBaseSHA, 0) {
		t.Fatal("original spec should remain mergeable after mutating clone")
	}
	if CanMerge(cloned, AccessManage, repoBaseSHA, 0) {
		t.Fatal("cloned spec mutated to BaseIntegrated=false must not be mergeable")
	}

	// InvalidateVerification clears BaseIntegrated to nil alongside LastVerifySnapshot and ActiveVerifyOpID.
	inv := makeVerifiedWorktreeTarget(repoBaseSHA)
	inv.InvalidateVerification()
	if inv.BaseIntegrated != nil || inv.LastVerifySnapshot != nil || inv.VerifyState != VerifyStale {
		t.Fatalf("InvalidateVerification = (baseInt=%v snap=%v state=%q), want (nil, nil, stale)",
			inv.BaseIntegrated, inv.LastVerifySnapshot, inv.VerifyState)
	}

	// JSON round-trip preserves all 3 states: nil, false, true on both TargetSpec and VerificationSnapshot.
	for _, tc := range []struct {
		name string
		val  *bool
	}{
		{"nil", nil},
		{"false", BoolPtr(false)},
		{"true", BoolPtr(true)},
	} {
		t.Run("json_"+tc.name, func(t *testing.T) {
			s := makeVerifiedWorktreeTarget(repoBaseSHA)
			s.BaseIntegrated = cloneBoolPtr(tc.val)
			s.LastVerifySnapshot.BaseIntegrated = cloneBoolPtr(tc.val)

			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var decoded TargetSpec
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if tc.val == nil {
				if decoded.BaseIntegrated != nil || decoded.LastVerifySnapshot.BaseIntegrated != nil {
					t.Fatalf("nil BaseIntegrated did not round-trip as nil: spec=%v snap=%v",
						decoded.BaseIntegrated, decoded.LastVerifySnapshot.BaseIntegrated)
				}
			} else {
				if decoded.BaseIntegrated == nil || *decoded.BaseIntegrated != *tc.val {
					t.Fatalf("spec BaseIntegrated round-trip mismatch: got %v, want %v", decoded.BaseIntegrated, *tc.val)
				}
				if decoded.LastVerifySnapshot == nil || decoded.LastVerifySnapshot.BaseIntegrated == nil ||
					*decoded.LastVerifySnapshot.BaseIntegrated != *tc.val {
					t.Fatalf("snapshot BaseIntegrated round-trip mismatch: got %v, want %v",
						decoded.LastVerifySnapshot.BaseIntegrated, *tc.val)
				}
			}
		})
	}
}

func TestR5LegacyUnstampedWorktreeTargetBlockedForVerifyAndDeleteExceptMissingMetadata(t *testing.T) {
	// 1. IsLegacyUnstampedWorktreeTarget classification matrix.
	if IsLegacyUnstampedWorktreeTarget(nil) {
		t.Fatal("nil spec must not be classified as legacy unstamped worktree")
	}
	liveSpec := makeVerifiedWorktreeTarget("base-r5")
	liveSpec.Location = LocationLive
	liveSpec.WorktreeInstanceID = ""
	if IsLegacyUnstampedWorktreeTarget(liveSpec) {
		t.Fatal("LocationLive target with empty WorktreeInstanceID must not be classified as legacy unstamped worktree")
	}
	if !CanVerify(liveSpec, AccessManage) {
		t.Fatal("LocationLive target with empty WorktreeInstanceID must remain verifiable")
	}

	stampedWT := makeVerifiedWorktreeTarget("base-r5")
	if IsLegacyUnstampedWorktreeTarget(stampedWT) {
		t.Fatal("stamped worktree target must not be classified as legacy unstamped")
	}
	if !CanVerify(stampedWT, AccessManage) || !CanVerifyWithRuntime(stampedWT, AccessManage, false, 0) {
		t.Fatal("stamped worktree target must allow verification")
	}
	if !CanDeleteWorktree(stampedWT, AccessManage) {
		t.Fatal("stamped worktree target must allow deletion")
	}

	// 2. Legacy unstamped worktree target (empty or whitespace WorktreeInstanceID).
	for _, rawID := range []string{"", "   \t "} {
		legacy := makeVerifiedWorktreeTarget("base-r5")
		legacy.WorktreeInstanceID = rawID
		if !IsLegacyUnstampedWorktreeTarget(legacy) {
			t.Fatalf("expected IsLegacyUnstampedWorktreeTarget=true for id=%q", rawID)
		}
		if CanVerify(legacy, AccessManage) {
			t.Fatalf("CanVerify must block legacy unstamped worktree target (id=%q)", rawID)
		}
		if CanVerifyWithRuntime(legacy, AccessManage, false, 0) {
			t.Fatalf("CanVerifyWithRuntime must block legacy unstamped worktree target (id=%q)", rawID)
		}

		// Non-missing availability states MUST block deletion with the clear legacy reason.
		for _, avail := range []TargetAvailability{AvailAvailable, AvailLocked, AvailIdentityMismatch} {
			cur := legacy.Clone()
			cur.Availability = avail
			if CanDeleteWorktree(cur, AccessManage) {
				t.Fatalf("CanDeleteWorktree must block legacy unstamped target with availability=%q", avail)
			}
			live := LiveWorktreeSnapshot{
				Availability:       avail,
				WorktreeInstanceID: "wt-inst-replacement",
				HeadSHA:            cur.HeadCommitSHA,
				Branch:             cur.Branch,
				StatusDigest:       cur.ChangesDigest,
				UncommittedCount:   cur.UncommittedCount,
				UntrackedCount:     cur.UntrackedCount,
				UnmergedCommits:    cur.UnmergedCommits,
			}
			confirm := NewDeleteWorktreeConfirmationWithLive(cur, false, live)
			if err := ValidateDeleteWorktree(cur, AccessManage, confirm); !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), "历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑") {
				t.Fatalf("ValidateDeleteWorktree(avail=%q) = %v, want ErrDeleteWorktreeNotAllowed with legacy reason", avail, err)
			}
			if err := ValidateDeleteWorktreeLive(cur, AccessManage, confirm, live); !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), "历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑") {
				t.Fatalf("ValidateDeleteWorktreeLive(avail=%q) = %v, want ErrDeleteWorktreeNotAllowed with legacy reason", avail, err)
			}
			if _, err := MarkCleanupPending(cur, cur.Version, cur.RunID, AccessManage); !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), "历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑") {
				t.Fatalf("MarkCleanupPending(avail=%q) = %v, want ErrDeleteWorktreeNotAllowed with legacy reason", avail, err)
			}
		}

		// 3. AvailMissing legacy target: metadata-only cleanup (DeleteBranch=false) IS allowed!
		missing := legacy.Clone()
		missing.Availability = AvailMissing
		missing.UncommittedCount = 0
		missing.UntrackedCount = 0
		missing.UnmergedCommits = 0
		if !CanDeleteWorktree(missing, AccessManage) {
			t.Fatal("CanDeleteWorktree must allow metadata-only cleanup for AvailMissing legacy worktree")
		}
		if CanDeleteWorktree(missing, AccessReadOnlyPreview) {
			t.Fatal("CanDeleteWorktree must still enforce AccessManage on AvailMissing legacy worktree")
		}
		missingLive := LiveWorktreeSnapshot{Availability: AvailMissing}
		missingConfirmKeep := NewDeleteWorktreeConfirmationWithLive(missing, false, missingLive)
		if err := ValidateDeleteWorktree(missing, AccessManage, missingConfirmKeep); err != nil {
			t.Fatalf("ValidateDeleteWorktree(missing metadata-only) failed: %v", err)
		}
		if err := ValidateDeleteWorktreeLive(missing, AccessManage, missingConfirmKeep, missingLive); err != nil {
			t.Fatalf("ValidateDeleteWorktreeLive(missing metadata-only) failed: %v", err)
		}
		// DeleteBranch=true remains strictly forbidden on AvailMissing.
		missingConfirmDelBranch := NewDeleteWorktreeConfirmationWithLive(missing, true, missingLive)
		if err := ValidateDeleteWorktree(missing, AccessManage, missingConfirmDelBranch); !errors.Is(err, ErrDeleteBranchUnavailable) {
			t.Fatalf("ValidateDeleteWorktree(missing + DeleteBranch) = %v, want ErrDeleteBranchUnavailable", err)
		}
		// If a replacement directory appears on disk during live recheck, reject with legacy reason!
		reappearedLive := LiveWorktreeSnapshot{
			Availability:       AvailAvailable,
			WorktreeInstanceID: "wt-inst-replacement",
		}
		if err := ValidateDeleteWorktreeLive(missing, AccessManage, missingConfirmKeep, reappearedLive); !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), "历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑") {
			t.Fatalf("ValidateDeleteWorktreeLive(reappeared dir on missing legacy) = %v, want ErrDeleteWorktreeNotAllowed with legacy reason", err)
		}
		// MarkCleanupPending succeeds for AvailMissing metadata-only cleanup.
		ep, err := MarkCleanupPending(missing, missing.Version, missing.RunID, AccessManage)
		if err != nil || ep == 0 || missing.CleanupState != CleanupPending {
			t.Fatalf("MarkCleanupPending(missing legacy) = (ep=%d, err=%v, state=%q)", ep, err, missing.CleanupState)
		}

		// 4. After explicit rebind stamps WorktreeInstanceID, Verify and Delete work normally.
		rebound := legacy.Clone()
		rebound.WorktreeInstanceID = "wt-inst-rebound"
		if IsLegacyUnstampedWorktreeTarget(rebound) {
			t.Fatal("rebound target must no longer be legacy unstamped")
		}
		if !CanVerify(rebound, AccessManage) || !CanDeleteWorktree(rebound, AccessManage) {
			t.Fatal("rebound target must satisfy CanVerify and CanDeleteWorktree")
		}
	}
}

func TestR5CompleteRunAndTakeNextAndIsActiveHolderRespectRunID(t *testing.T) {
	// Nil scheduler safety.
	var nilSched *LiveWriteScheduler
	if nilSched.IsActiveHolder("/tmp/dir", "t1", "r1") {
		t.Fatal("nil scheduler IsActiveHolder must be false")
	}
	if next, ok := nilSched.CompleteRunAndTakeNext("/tmp/dir", "t1", "r1"); ok || next != nil {
		t.Fatalf("nil scheduler CompleteRunAndTakeNext = (%+v, %v), want (nil, false)", next, ok)
	}

	sched := NewLiveWriteScheduler()
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(tmp, "repo-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	// Empty / blank inputs are no-ops.
	if sched.IsActiveHolder("", "t1", "r1") || sched.IsActiveHolder(realDir, "  ", "r1") {
		t.Fatal("blank workdir or targetID must return false from IsActiveHolder")
	}
	if next, ok := sched.CompleteRunAndTakeNext("", "t1", "r1"); ok || next != nil {
		t.Fatalf("blank workdir CompleteRunAndTakeNext = (%+v, %v), want (nil, false)", next, ok)
	}

	// Acquire t1/run-1 as holder, queue t2/run-2 behind it.
	if g, p := sched.AcquireOrQueueEntry(realDir, LiveWriteEntry{TargetID: "t1", RunID: "run-1", OwnerWindowID: "win-a"}); !g || p != 0 {
		t.Fatalf("acquire t1/run-1 = (%v, %d), want (true, 0)", g, p)
	}
	if g, p := sched.AcquireOrQueueEntry(linkDir, LiveWriteEntry{TargetID: "t2", RunID: "run-2", OwnerWindowID: "win-b"}); g || p != 1 {
		t.Fatalf("queue t2/run-2 = (%v, %d), want (false, 1)", g, p)
	}

	// IsActiveHolder checks canonical workdir, targetID, and runID (empty runID acts as wildcard).
	if !sched.IsActiveHolder(realDir, "t1", "run-1") || !sched.IsActiveHolder(linkDir, " t1 ", " run-1 ") {
		t.Fatal("IsActiveHolder must match active holder across canonical symlink and whitespace")
	}
	if !sched.IsActiveHolder(realDir, "t1", "") {
		t.Fatal("IsActiveHolder with empty runID must match active targetID holder")
	}
	if sched.IsActiveHolder(realDir, "t1", "run-other") {
		t.Fatal("IsActiveHolder must reject mismatched runID")
	}
	if sched.IsActiveHolder(realDir, "t2", "run-2") || sched.IsActiveHolder(realDir, "t2", "") {
		t.Fatal("IsActiveHolder must return false for queued (non-holder) target")
	}

	// CompleteRunAndTakeNext with wrong runID MUST NOT release t1/run-1 or promote t2/run-2.
	if next, ok := sched.CompleteRunAndTakeNext(linkDir, "t1", "run-stale"); ok || next != nil {
		t.Fatalf("wrong runID CompleteRunAndTakeNext = (%+v, %v), want (nil, false)", next, ok)
	}
	if !sched.IsActiveHolder(realDir, "t1", "run-1") || !slices.Equal(sched.Queue(realDir), []string{"t2"}) {
		t.Fatalf("wrong runID release disturbed slot: holder=%+v queue=%v", sched.HolderEntry(realDir), sched.Queue(realDir))
	}

	// CompleteRunAndTakeNext with matching run-1 promotes t2/run-2 atomically.
	next, ok := sched.CompleteRunAndTakeNext(linkDir, "t1", "run-1")
	if !ok || next == nil || next.TargetID != "t2" || next.RunID != "run-2" {
		t.Fatalf("matching CompleteRunAndTakeNext = (%+v, %v), want t2/run-2", next, ok)
	}
	if sched.IsActiveHolder(realDir, "t1", "run-1") || !sched.IsActiveHolder(realDir, "t2", "run-2") {
		t.Fatalf("holder transition failed: %+v", sched.HolderEntry(realDir))
	}

	// Release t2/run-2 (queue empty -> slot removed), then re-acquire SAME targetID t1 with NEW run-3!
	if next, ok := sched.CompleteRunAndTakeNext(realDir, "t2", "run-2"); ok || next != nil {
		t.Fatalf("final release CompleteRunAndTakeNext = (%+v, %v), want (nil, false)", next, ok)
	}
	if sched.HolderEntry(realDir) != nil {
		t.Fatalf("expected empty slot after t2/run-2 release, got %+v", sched.HolderEntry(realDir))
	}

	if g, p := sched.AcquireOrQueueEntry(realDir, LiveWriteEntry{TargetID: "t1", RunID: "run-3", OwnerWindowID: "win-a"}); !g || p != 0 {
		t.Fatalf("acquire t1/run-3 = (%v, %d), want (true, 0)", g, p)
	}
	if g, p := sched.AcquireOrQueueEntry(realDir, LiveWriteEntry{TargetID: "t3", RunID: "run-4", OwnerWindowID: "win-b"}); g || p != 1 {
		t.Fatalf("queue t3/run-4 = (%v, %d), want (false, 1)", g, p)
	}

	// Delayed cleanup from old t1/run-1 MUST NOT release newer t1/run-3 or wake t3!
	if next, ok := sched.CompleteRunAndTakeNext(realDir, "t1", "run-1"); ok || next != nil {
		t.Fatalf("stale run-1 release of t1/run-3 = (%+v, %v), want (nil, false)", next, ok)
	}
	if !sched.IsActiveHolder(realDir, "t1", "run-3") || !slices.Equal(sched.Queue(realDir), []string{"t3"}) {
		t.Fatalf("stale run-1 disturbed newer t1/run-3: holder=%+v queue=%v", sched.HolderEntry(realDir), sched.Queue(realDir))
	}

	// CompleteAndTakeNext (wildcard runID) remains fully backward compatible.
	next, ok = sched.CompleteAndTakeNext(realDir, "t1")
	if !ok || next == nil || next.TargetID != "t3" || next.RunID != "run-4" {
		t.Fatalf("backward-compatible CompleteAndTakeNext = (%+v, %v), want t3/run-4", next, ok)
	}
	sched.CompleteRunAndTakeNext(realDir, "t3", "run-4")

	// Holder with empty RunID rejects non-empty runID, matches empty runID.
	sched.AcquireOrQueue(realDir, "t-legacy")
	if sched.IsActiveHolder(realDir, "t-legacy", "run-1") {
		t.Fatal("holder with empty RunID must not match non-empty runID")
	}
	if !sched.IsActiveHolder(realDir, "t-legacy", "") {
		t.Fatal("holder with empty RunID must match empty runID")
	}
	if next, ok := sched.CompleteRunAndTakeNext(realDir, "t-legacy", "run-1"); ok || next != nil || !sched.IsActiveHolder(realDir, "t-legacy", "") {
		t.Fatalf("non-empty runID must not release holder with empty RunID")
	}
	sched.CompleteAndTakeNext(realDir, "t-legacy")

	// Concurrent -race check: stale run-old release racing with active run-new holder never disturbs run-new.
	var wg sync.WaitGroup
	for range 30 {
		raceDir := t.TempDir()
		sched.AcquireOrQueueEntry(raceDir, LiveWriteEntry{TargetID: "t-same", RunID: "run-new"})
		sched.AcquireOrQueueEntry(raceDir, LiveWriteEntry{TargetID: "t-wait", RunID: "run-wait"})
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 10 {
				_, _ = sched.CompleteRunAndTakeNext(raceDir, "t-same", "run-old")
				_ = sched.IsActiveHolder(raceDir, "t-same", "run-old")
			}
		}()
		go func() {
			defer wg.Done()
			for range 10 {
				if !sched.IsActiveHolder(raceDir, "t-same", "run-new") {
					t.Errorf("active holder t-same/run-new was unexpectedly evicted by stale run-old")
				}
			}
		}()
		wg.Wait()
		if next, ok := sched.CompleteRunAndTakeNext(raceDir, "t-same", "run-new"); !ok || next == nil || next.TargetID != "t-wait" {
			t.Fatalf("expected clean handoff to t-wait after run-new release, got (%+v, %v)", next, ok)
		}
		sched.CompleteRunAndTakeNext(raceDir, "t-wait", "run-wait")
	}
}

func TestR8PendingRebindTxIDBlocksVerifyDeleteAndMerge(t *testing.T) {
	const repoBaseSHA = "base-r8-rebind-tx"
	spec := makeVerifiedWorktreeTarget(repoBaseSHA)
	spec.PendingRebindTxID = "tx-rebind-r8-1"
	spec.WorktreeDetached = true

	// Clone deep-copies PendingRebindTxID and WorktreeDetached.
	cloned := spec.Clone()
	if cloned.PendingRebindTxID != "tx-rebind-r8-1" || !cloned.WorktreeDetached {
		t.Fatalf("Clone lost R8 fields: tx=%q detached=%v", cloned.PendingRebindTxID, cloned.WorktreeDetached)
	}

	// JSON round-trip preserves PendingRebindTxID and WorktreeDetached.
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded TargetSpec
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded.PendingRebindTxID != "tx-rebind-r8-1" || !decoded.WorktreeDetached {
		t.Fatalf("JSON round-trip lost R8 fields: tx=%q detached=%v", decoded.PendingRebindTxID, decoded.WorktreeDetached)
	}

	// While PendingRebindTxID is non-empty, ALL mutating/verification/merge/delete gates fail closed.
	if !HasPendingRebindTx(spec) {
		t.Fatal("expected HasPendingRebindTx(spec) == true")
	}
	if CanSend(spec, AccessManage) {
		t.Fatal("CanSend must return false while PendingRebindTxID is non-empty")
	}
	if CanPush(spec, AccessManage) {
		t.Fatal("CanPush must return false while PendingRebindTxID is non-empty")
	}
	if CanVerify(spec, AccessManage) {
		t.Fatal("CanVerify must return false while PendingRebindTxID is non-empty")
	}
	if CanVerifyWithRuntime(spec, AccessManage, false, 0) {
		t.Fatal("CanVerifyWithRuntime must return false while PendingRebindTxID is non-empty")
	}
	if CanMerge(spec, AccessManage, repoBaseSHA, 0) {
		t.Fatal("CanMerge must return false while PendingRebindTxID is non-empty")
	}
	for _, avail := range []TargetAvailability{AvailAvailable, AvailMissing} {
		cur := spec.Clone()
		cur.Availability = avail
		if CanDeleteWorktree(cur, AccessManage) {
			t.Fatalf("CanDeleteWorktree(avail=%q) must return false while PendingRebindTxID is non-empty", avail)
		}
		live := LiveWorktreeSnapshot{
			Availability:       avail,
			WorktreeInstanceID: cur.WorktreeInstanceID,
			HeadSHA:            cur.HeadCommitSHA,
			Branch:             cur.Branch,
			StatusDigest:       cur.ChangesDigest,
			UncommittedCount:   cur.UncommittedCount,
			UntrackedCount:     cur.UntrackedCount,
			UnmergedCommits:    cur.UnmergedCommits,
		}
		confirm := NewDeleteWorktreeConfirmationWithLive(cur, false, live)
		if err := ValidateDeleteWorktree(cur, AccessManage, confirm); !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), "工作树重绑尚未完成提交，当前仅可只读查看") {
			t.Fatalf("ValidateDeleteWorktree(avail=%q) = %v; want ErrDeleteWorktreeNotAllowed with pending rebind reason", avail, err)
		}
		if err := ValidateDeleteWorktreeLive(cur, AccessManage, confirm, live); !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), "工作树重绑尚未完成提交，当前仅可只读查看") {
			t.Fatalf("ValidateDeleteWorktreeLive(avail=%q) = %v; want ErrDeleteWorktreeNotAllowed with pending rebind reason", avail, err)
		}
		if _, err := MarkCleanupPending(cur, cur.Version, cur.RunID, AccessManage); !errors.Is(err, ErrDeleteWorktreeNotAllowed) || !strings.Contains(err.Error(), "工作树重绑尚未完成提交，当前仅可只读查看") {
			t.Fatalf("MarkCleanupPending(avail=%q) = %v; want ErrDeleteWorktreeNotAllowed with pending rebind reason", avail, err)
		}
	}

	// Once PendingRebindTxID is cleared, normal eligibility is restored.
	spec.PendingRebindTxID = ""
	if HasPendingRebindTx(spec) {
		t.Fatal("expected HasPendingRebindTx(spec) == false after clearing")
	}
	if !CanSend(spec, AccessManage) {
		t.Fatal("CanSend should succeed after clearing PendingRebindTxID")
	}
	if !CanVerify(spec, AccessManage) {
		t.Fatal("CanVerify should succeed after clearing PendingRebindTxID")
	}
	if !CanMerge(spec, AccessManage, repoBaseSHA, 0) {
		t.Fatal("CanMerge should succeed after clearing PendingRebindTxID")
	}
	if !CanDeleteWorktree(spec, AccessManage) {
		t.Fatal("CanDeleteWorktree should succeed after clearing PendingRebindTxID")
	}
	liveOK := LiveWorktreeSnapshot{
		Availability:       AvailAvailable,
		WorktreeInstanceID: spec.WorktreeInstanceID,
		HeadSHA:            spec.HeadCommitSHA,
		Branch:             spec.Branch,
		StatusDigest:       spec.ChangesDigest,
		UncommittedCount:   spec.UncommittedCount,
		UntrackedCount:     spec.UntrackedCount,
		UnmergedCommits:    spec.UnmergedCommits,
	}
	confirmOK := NewDeleteWorktreeConfirmationWithLive(spec, false, liveOK)
	if err := ValidateDeleteWorktreeLive(spec, AccessManage, confirmOK, liveOK); err != nil {
		t.Fatalf("ValidateDeleteWorktreeLive after clearing PendingRebindTxID failed: %v", err)
	}
	if ep, err := MarkCleanupPending(spec, spec.Version, spec.RunID, AccessManage); err != nil || ep == 0 {
		t.Fatalf("MarkCleanupPending after clearing PendingRebindTxID = (ep=%d, err=%v)", ep, err)
	}
}
