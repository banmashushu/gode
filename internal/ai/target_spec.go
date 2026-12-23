package ai

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gode/internal/filereplace"
)

// ExecutionState represents the orthogonal execution lifecycle of a TargetSpec.
type ExecutionState string

const (
	ExecQueued      ExecutionState = "queued"
	ExecStarting    ExecutionState = "starting"
	ExecRunning     ExecutionState = "running"
	ExecStopping    ExecutionState = "stopping"
	ExecCompleted   ExecutionState = "completed"
	ExecFailed      ExecutionState = "failed"
	ExecCanceled    ExecutionState = "canceled"
	ExecInterrupted ExecutionState = "interrupted"
	ExecSkipped     ExecutionState = "skipped"
	ExecUnknown     ExecutionState = "unknown"
)

// IsActive reports whether the target currently has live execution in flight.
func (s ExecutionState) IsActive() bool {
	return s == ExecStarting || s == ExecRunning || s == ExecStopping
}

// IsTerminal reports whether the target is neither queued nor active.
func (s ExecutionState) IsTerminal() bool {
	switch s {
	case ExecCompleted, ExecFailed, ExecCanceled, ExecInterrupted, ExecSkipped, ExecUnknown:
		return true
	default:
		return false
	}
}

// IsCleanupSafeTerminal reports whether the target has reached a known terminal
// state safe for worktree cleanup. ExecUnknown is explicitly excluded.
func (s ExecutionState) IsCleanupSafeTerminal() bool {
	switch s {
	case ExecCompleted, ExecFailed, ExecCanceled, ExecInterrupted, ExecSkipped:
		return true
	default:
		return false
	}
}

// TargetLocation identifies whether a target executes in the live workspace or
// an isolated git worktree.
type TargetLocation string

const (
	LocationLive     TargetLocation = "live"
	LocationWorktree TargetLocation = "worktree"
)

// TargetPermission controls the write/approval privilege granted to a target.
type TargetPermission string

const (
	PermReadOnly        TargetPermission = "read_only"
	PermRequireApproval TargetPermission = "require_approval"
	PermAutomatic       TargetPermission = "automatic"
)

// ReviewAccess indicates whether the current IDE window owns management actions
// for a repository or only holds read-only preview access.
type ReviewAccess string

const (
	AccessManage          ReviewAccess = "manage"
	AccessReadOnlyPreview ReviewAccess = "read_only_preview"
)

// TargetAvailability tracks the physical/git integrity of a target's workdir.
type TargetAvailability string

const (
	AvailAvailable        TargetAvailability = "available"
	AvailMissing          TargetAvailability = "missing"
	AvailIdentityMismatch TargetAvailability = "identity_mismatch"
	AvailLocked           TargetAvailability = "locked"
)

// LandState tracks the landing disposition of a target's changes.
type LandState string

const (
	LandNone      LandState = "none"
	LandMerged    LandState = "merged"
	LandAbandoned LandState = "abandoned"
)

// CleanupState tracks the worktree cleanup lifecycle independently from
// TargetAvailability and LandState.
type CleanupState string

const (
	CleanupNone    CleanupState = "none"
	CleanupPending CleanupState = "pending"
	CleanupFailed  CleanupState = "failed"
	CleanupCleaned CleanupState = "cleaned"
)

// VerifyState tracks the verification status of a target.
type VerifyState string

const (
	VerifyUnverified VerifyState = "unverified"
	VerifyVerifying  VerifyState = "verifying"
	VerifyPassed     VerifyState = "passed"
	VerifyFailed     VerifyState = "failed"
	VerifyStale      VerifyState = "stale"
)

const (
	VerifyModeDisk         = "disk"
	VerifyModeTempSnapshot = "temp_snapshot"
)

var (
	// ErrDeleteWorktreeNotAllowed indicates worktree deletion is barred by the
	// target's current eligibility state or review access.
	ErrDeleteWorktreeNotAllowed = errors.New("delete worktree not allowed")
	// ErrDeleteWorktreeMismatch indicates the user confirmation snapshot no
	// longer matches the current target state.
	ErrDeleteWorktreeMismatch = errors.New("delete worktree confirmation mismatch")
	// ErrDeleteBranchUnavailable indicates branch deletion was requested while
	// the worktree is missing and branch safety cannot be verified.
	ErrDeleteBranchUnavailable = errors.New("cannot delete branch when worktree is missing")
	// ErrPromoteRequiresQueuedLive indicates PromoteQueuedLiveToWorktree was
	// called on a target that is not a queued live target or with invalid args.
	ErrPromoteRequiresQueuedLive = errors.New("promote requires a queued live target")
	// ErrCleanupStateConflict indicates a cleanup finalization did not match the
	// expected RunID, CleanupEpoch, or CleanupPending state.
	ErrCleanupStateConflict = errors.New("cleanup state conflict")
)

var (
	targetIDSeq   atomic.Uint64
	runIDSeq      atomic.Uint64
	verifyOpIDSeq atomic.Uint64
)

// NewTargetID generates a collision-free TargetSpec identifier.
func NewTargetID() string {
	return fmt.Sprintf("tgt-%d-%d", time.Now().UnixNano(), targetIDSeq.Add(1))
}

// NewRunID generates a collision-free execution run identifier.
func NewRunID() string {
	return fmt.Sprintf("run-%d-%d", time.Now().UnixNano(), runIDSeq.Add(1))
}

// NewVerifyOpID generates a collision-free, non-reusable verification operation
// identifier.
func NewVerifyOpID() string {
	return fmt.Sprintf("vop-%d-%d", time.Now().UnixNano(), verifyOpIDSeq.Add(1))
}

// BoolPtr returns a pointer to a newly allocated copy of v.
func BoolPtr(v bool) *bool {
	return &v
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// VerificationSnapshot binds a passed verification run to target identity,
// branch, git refs, content digest, buffer versions, command, timestamp, mode,
// and completeness flags.
type VerificationSnapshot struct {
	TargetID            string            `json:"target_id"`
	RunID               string            `json:"run_id"`
	VerifyOpID          string            `json:"verify_op_id,omitempty"`
	Branch              string            `json:"branch,omitempty"`
	BaseCommitSHA       string            `json:"base_commit_sha"`
	BaseIntegrated      *bool             `json:"base_integrated,omitempty"`
	HeadCommitSHA       string            `json:"head_commit_sha"`
	ChangesDigest       string            `json:"changes_digest"`
	BufferVersions      map[string]uint64 `json:"buffer_versions,omitempty"`
	VerificationCommand string            `json:"verification_command"`
	VerifiedAt          time.Time         `json:"verified_at"`
	Mode                string            `json:"mode"` // "disk" | "temp_snapshot"
	SnapshotIncomplete  bool              `json:"snapshot_incomplete,omitempty"`
	NoTests             bool              `json:"no_tests,omitempty"`
}

// Clone returns a deep copy of VerificationSnapshot.
func (s *VerificationSnapshot) Clone() *VerificationSnapshot {
	if s == nil {
		return nil
	}
	cp := *s
	cp.BaseIntegrated = cloneBoolPtr(s.BaseIntegrated)
	if s.BufferVersions != nil {
		cp.BufferVersions = maps.Clone(s.BufferVersions)
	}
	return &cp
}

// TargetSpec describes one addressable multi-agent execution target and its
// orthogonal lifecycle state.
type TargetSpec struct {
	TargetID            string                `json:"target_id"`
	RunID               string                `json:"run_id"`
	Version             int64                 `json:"version"`
	SessionID           string                `json:"session_id,omitempty"`
	RepoCanonicalID     string                `json:"repo_canonical_id,omitempty"`
	RepoName            string                `json:"repo_name,omitempty"`
	Workdir             string                `json:"workdir,omitempty"`
	WorktreeGitDir      string                `json:"worktree_git_dir,omitempty"`
	WorktreeInstanceID  string                `json:"worktree_instance_id,omitempty"`
	WorktreeDetached    bool                  `json:"worktree_detached,omitempty"`
	PendingRebindTxID   string                `json:"pending_rebind_tx_id,omitempty"`
	Title               string                `json:"title,omitempty"`
	Provider            string                `json:"provider,omitempty"`
	Location            TargetLocation        `json:"location"`
	Permission          TargetPermission      `json:"permission"`
	ExecState           ExecutionState        `json:"exec_state"`
	Availability        TargetAvailability    `json:"availability"`
	LandState           LandState             `json:"land_state"`
	CleanupState        CleanupState          `json:"cleanup_state"`
	CleanupEpoch        uint64                `json:"cleanup_epoch,omitempty"`
	CleanupErr          string                `json:"cleanup_err,omitempty"`
	Branch              string                `json:"branch,omitempty"`
	OriginBaseCommitSHA string                `json:"origin_base_commit_sha,omitempty"`
	BaseCommitSHA       string                `json:"base_commit_sha,omitempty"`
	BaseIntegrated      *bool                 `json:"base_integrated,omitempty"`
	HeadCommitSHA       string                `json:"head_commit_sha,omitempty"`
	ChangesDigest       string                `json:"changes_digest,omitempty"`
	BufferDirty         bool                  `json:"buffer_dirty,omitempty"`
	DirtyBuffers        []string              `json:"dirty_buffers,omitempty"`
	BufferVersions      map[string]uint64     `json:"buffer_versions,omitempty"`
	VerifyCmd           string                `json:"verify_cmd,omitempty"`
	VerifyState         VerifyState           `json:"verify_state,omitempty"`
	ActiveVerifyOpID    string                `json:"active_verify_op_id,omitempty"`
	LastVerifySnapshot  *VerificationSnapshot `json:"last_verify_snapshot,omitempty"`
	UncommittedCount    int                   `json:"uncommitted_count,omitempty"`
	UntrackedCount      int                   `json:"untracked_count,omitempty"`
	UnmergedCommits     int                   `json:"unmerged_commits,omitempty"`
	TouchedFiles        []string              `json:"touched_files,omitempty"`
	DelegatedBy         string                `json:"delegated_by,omitempty"`
	DerivedFrom         string                `json:"derived_from,omitempty"`
	CreatedAt           time.Time             `json:"created_at"`
	UpdatedAt           time.Time             `json:"updated_at"`
}

// Clone returns a deep copy of TargetSpec so callers never alias internal state.
func (t *TargetSpec) Clone() *TargetSpec {
	if t == nil {
		return nil
	}
	cp := *t
	cp.BaseIntegrated = cloneBoolPtr(t.BaseIntegrated)
	if t.DirtyBuffers != nil {
		cp.DirtyBuffers = slices.Clone(t.DirtyBuffers)
	}
	if t.BufferVersions != nil {
		cp.BufferVersions = maps.Clone(t.BufferVersions)
	}
	if t.LastVerifySnapshot != nil {
		cp.LastVerifySnapshot = t.LastVerifySnapshot.Clone()
	}
	if t.TouchedFiles != nil {
		cp.TouchedFiles = slices.Clone(t.TouchedFiles)
	}
	return &cp
}

// HasDirtyBuffers reports whether the target currently has any unsaved editor
// buffers (either via the legacy BufferDirty flag or DirtyBuffers list).
func (t *TargetSpec) HasDirtyBuffers() bool {
	return t != nil && (t.BufferDirty || len(t.DirtyBuffers) > 0)
}

// EffectiveDiffBaseSHA returns the immutable OriginBaseCommitSHA when present,
// falling back to BaseCommitSHA for legacy targets without an origin baseline.
func (t *TargetSpec) EffectiveDiffBaseSHA() string {
	if t == nil {
		return ""
	}
	if sha := strings.TrimSpace(t.OriginBaseCommitSHA); sha != "" {
		return sha
	}
	return strings.TrimSpace(t.BaseCommitSHA)
}

func (t *TargetSpec) hasMatchingVerifySnapshotCore(repoBaseSHA string) bool {
	if t == nil || t.LastVerifySnapshot == nil {
		return false
	}
	if t.VerifyState != VerifyPassed {
		return false
	}
	snap := t.LastVerifySnapshot
	if snap.SnapshotIncomplete || snap.NoTests {
		return false
	}
	if snap.VerifiedAt.IsZero() {
		return false
	}
	if t.TargetID == "" || snap.TargetID != t.TargetID {
		return false
	}
	if t.RunID == "" || snap.RunID != t.RunID {
		return false
	}
	if snap.Branch != t.Branch {
		return false
	}
	baseSHA := strings.TrimSpace(repoBaseSHA)
	if baseSHA == "" {
		return false
	}
	if strings.TrimSpace(t.BaseCommitSHA) == "" || t.BaseCommitSHA != baseSHA || snap.BaseCommitSHA != baseSHA {
		return false
	}
	if t.HeadCommitSHA == "" || snap.HeadCommitSHA != t.HeadCommitSHA {
		return false
	}
	if t.ChangesDigest == "" || snap.ChangesDigest != t.ChangesDigest {
		return false
	}
	if !maps.Equal(snap.BufferVersions, t.BufferVersions) {
		return false
	}
	if strings.TrimSpace(t.VerifyCmd) == "" || snap.VerificationCommand != t.VerifyCmd {
		return false
	}
	return true
}

// HasValidVerifySnapshot reports whether LastVerifySnapshot is a complete,
// non-empty-test, disk-mode verification matching all target identity/content
// fields (including RunID, Branch, BaseCommitSHA, HeadCommitSHA, ChangesDigest,
// BufferVersions, VerificationCommand, VerifiedAt) and a non-empty repoBaseSHA.
// A live target with unsaved dirty buffers or a temp-snapshot run never
// satisfies HasValidVerifySnapshot.
func (t *TargetSpec) HasValidVerifySnapshot(repoBaseSHA string) bool {
	if !t.hasMatchingVerifySnapshotCore(repoBaseSHA) {
		return false
	}
	if t.LastVerifySnapshot.Mode != VerifyModeDisk {
		return false
	}
	if t.Location == LocationLive && t.HasDirtyBuffers() {
		return false
	}
	return true
}

// InvalidateVerification marks a passed or in-flight verification as stale,
// clears ActiveVerifyOpID, LastVerifySnapshot, and BaseIntegrated whenever
// files, buffers, HEAD, or a new turn change the target state.
func (t *TargetSpec) InvalidateVerification() {
	if t == nil {
		return
	}
	t.ActiveVerifyOpID = ""
	if t.VerifyState == VerifyPassed || t.VerifyState == VerifyVerifying {
		t.VerifyState = VerifyStale
	}
	t.LastVerifySnapshot = nil
	t.BaseIntegrated = nil
}

// IsDiskVerified reports whether the target holds a valid on-disk verification
// snapshot. A live target with unsaved dirty editor buffers is never disk-verified.
func (t *TargetSpec) IsDiskVerified(repoBaseSHA string) bool {
	return t.HasValidVerifySnapshot(repoBaseSHA)
}

// IsTempSnapshotVerified reports whether a dirty live target holds a valid
// temporary-snapshot verification matching all snapshot invariants.
func (t *TargetSpec) IsTempSnapshotVerified(repoBaseSHA string) bool {
	if !t.hasMatchingVerifySnapshotCore(repoBaseSHA) {
		return false
	}
	return t.LastVerifySnapshot.Mode == VerifyModeTempSnapshot && t.Location == LocationLive && t.HasDirtyBuffers()
}

// CanSend reports whether prompts may be sent to spec under access.
func CanSend(spec *TargetSpec, access ReviewAccess) bool {
	if spec == nil || access != AccessManage {
		return false
	}
	if HasPendingRebindTx(spec) {
		return false
	}
	if spec.Availability != AvailAvailable {
		return false
	}
	if spec.CleanupState != CleanupNone || spec.LandState != LandNone {
		return false
	}
	return spec.ExecState != ExecStopping && spec.ExecState != ExecUnknown
}

// HasPendingRebindTx reports whether spec has an uncommitted worktree rebind
// transaction staged on it. Targets with a pending rebind transaction fail
// closed (read-only view only) until the transaction finalizes or rolls back.
func HasPendingRebindTx(spec *TargetSpec) bool {
	return spec != nil && strings.TrimSpace(spec.PendingRebindTxID) != ""
}

// IsLegacyUnstampedWorktreeTarget reports whether spec is a worktree target
// missing its original WorktreeInstanceID stamp. Legacy unstamped worktree
// targets are treated as read-only history until explicitly rebound: they must
// not run verification or delete an on-disk worktree directory (only
// metadata-only cleanup when AvailMissing is permitted).
func IsLegacyUnstampedWorktreeTarget(spec *TargetSpec) bool {
	return spec != nil && spec.Location == LocationWorktree && strings.TrimSpace(spec.WorktreeInstanceID) == ""
}

const (
	legacyUnstampedWorktreeDeleteReason = "历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑"
	pendingRebindTxReason               = "工作树重绑尚未完成提交，当前仅可只读查看"
)

// CanVerify reports whether verification may be started for spec under access.
func CanVerify(spec *TargetSpec, access ReviewAccess) bool {
	if spec == nil || access != AccessManage {
		return false
	}
	if HasPendingRebindTx(spec) {
		return false
	}
	if IsLegacyUnstampedWorktreeTarget(spec) {
		return false
	}
	if spec.Permission == PermReadOnly {
		return false
	}
	if spec.Availability != AvailAvailable {
		return false
	}
	if spec.CleanupState != CleanupNone || spec.LandState != LandNone {
		return false
	}
	if isEmptyFSPath(spec.Workdir) {
		return false
	}
	if spec.ExecState == ExecQueued || spec.ExecState.IsActive() || !spec.ExecState.IsCleanupSafeTerminal() {
		return false
	}
	return spec.VerifyState != VerifyVerifying
}

// CanVerifyWithRuntime reports whether verification may be started for spec
// under access given live runtime session state. It blocks verification while
// the session is actively running or has pending blocking approvals/questions.
func CanVerifyWithRuntime(spec *TargetSpec, access ReviewAccess, sessionRunning bool, blockingRequests int) bool {
	if sessionRunning || blockingRequests > 0 {
		return false
	}
	return CanVerify(spec, access)
}

// CanMerge reports whether a worktree target is eligible to merge into repoBaseSHA.
func CanMerge(spec *TargetSpec, access ReviewAccess, repoBaseSHA string, blockingRequests int) bool {
	if spec == nil || access != AccessManage {
		return false
	}
	if HasPendingRebindTx(spec) {
		return false
	}
	if spec.Location != LocationWorktree {
		return false
	}
	if spec.Permission == PermReadOnly {
		return false
	}
	if spec.Availability != AvailAvailable {
		return false
	}
	if spec.CleanupState != CleanupNone || spec.LandState != LandNone {
		return false
	}
	if spec.ExecState != ExecCompleted {
		return false
	}
	if spec.UncommittedCount != 0 || spec.UntrackedCount != 0 || spec.UnmergedCommits <= 0 {
		return false
	}
	if blockingRequests != 0 {
		return false
	}
	baseSHA := strings.TrimSpace(repoBaseSHA)
	if baseSHA == "" || spec.BaseCommitSHA == "" || spec.BaseCommitSHA != baseSHA {
		return false
	}
	if spec.BaseIntegrated == nil || !*spec.BaseIntegrated {
		return false
	}
	if spec.LastVerifySnapshot == nil || spec.LastVerifySnapshot.BaseIntegrated == nil || !*spec.LastVerifySnapshot.BaseIntegrated {
		return false
	}
	return spec.HasValidVerifySnapshot(baseSHA)
}

// CanPush reports whether spec's branch may be pushed under access.
func CanPush(spec *TargetSpec, access ReviewAccess) bool {
	if spec == nil || access != AccessManage {
		return false
	}
	if HasPendingRebindTx(spec) {
		return false
	}
	if spec.Permission == PermReadOnly {
		return false
	}
	if spec.Availability != AvailAvailable {
		return false
	}
	if spec.CleanupState != CleanupNone || spec.LandState != LandNone {
		return false
	}
	if spec.ExecState != ExecCompleted || spec.VerifyState == VerifyVerifying {
		return false
	}
	if spec.Location == LocationLive && spec.HasDirtyBuffers() {
		return false
	}
	return strings.TrimSpace(spec.Branch) != ""
}

// CanDeleteWorktree reports whether spec's worktree is eligible for cleanup.
// Legacy unstamped worktree targets (missing WorktreeInstanceID) are eligible
// ONLY when Availability == AvailMissing (metadata-only cleanup without
// touching disk).
func CanDeleteWorktree(spec *TargetSpec, access ReviewAccess) bool {
	if spec == nil || access != AccessManage {
		return false
	}
	if HasPendingRebindTx(spec) {
		return false
	}
	if spec.Location != LocationWorktree {
		return false
	}
	if spec.CleanupState != CleanupNone && spec.CleanupState != CleanupFailed {
		return false
	}
	if !spec.ExecState.IsCleanupSafeTerminal() {
		return false
	}
	if spec.VerifyState == VerifyVerifying {
		return false
	}
	if IsLegacyUnstampedWorktreeTarget(spec) {
		return spec.Availability == AvailMissing
	}
	return spec.Availability == AvailAvailable || spec.Availability == AvailMissing
}

// EffectiveDeleteAccess checks Hub ownership on BOTH spec.RepoCanonicalID and
// spec.Workdir. If either is owned by another window (AccessReadOnlyPreview),
// deletion is downgraded to AccessReadOnlyPreview so a worktree currently open
// in another window cannot be deleted out from under it.
func EffectiveDeleteAccess(hub *Hub, spec *TargetSpec, windowID string) ReviewAccess {
	if hub == nil || spec == nil {
		return AccessReadOnlyPreview
	}
	if !isEmptyFSPath(spec.RepoCanonicalID) && hub.EffectiveReviewAccess(spec.RepoCanonicalID, windowID) == AccessReadOnlyPreview {
		return AccessReadOnlyPreview
	}
	if !isEmptyFSPath(spec.Workdir) && hub.EffectiveReviewAccess(spec.Workdir, windowID) == AccessReadOnlyPreview {
		return AccessReadOnlyPreview
	}
	return AccessManage
}

// LiveWorktreeSnapshot captures freshly inspected git/filesystem state for a
// worktree at confirmation or execution time so any drift forces re-confirmation.
type LiveWorktreeSnapshot struct {
	Availability       TargetAvailability `json:"availability"`
	WorktreeInstanceID string             `json:"worktree_instance_id,omitempty"`
	HeadSHA            string             `json:"head_sha"`
	Branch             string             `json:"branch"`
	StatusDigest       string             `json:"status_digest"`
	UncommittedCount   int                `json:"uncommitted_count"`
	UntrackedCount     int                `json:"untracked_count"`
	UnmergedCommits    int                `json:"unmerged_commits"`
	Occupied           bool               `json:"occupied"`
	IgnoredCount       int                `json:"ignored_count,omitempty"`
	IgnoredDigest      string             `json:"ignored_digest,omitempty"`
	ScanIncomplete     bool               `json:"scan_incomplete,omitempty"`
}

// DeleteWorktreeConfirmation captures the exact target and live git state shown
// to the user before confirming worktree deletion so stale confirmations are rejected.
type DeleteWorktreeConfirmation struct {
	TargetID             string             `json:"target_id"`
	RunID                string             `json:"run_id"`
	Version              int64              `json:"version"`
	Availability         TargetAvailability `json:"availability"`
	Workdir              string             `json:"workdir"`
	WorktreeInstanceID   string             `json:"worktree_instance_id,omitempty"`
	Branch               string             `json:"branch"`
	UncommittedCount     int                `json:"uncommitted_count"`
	UntrackedCount       int                `json:"untracked_count"`
	UnmergedCommits      int                `json:"unmerged_commits"`
	DeleteBranch         bool               `json:"delete_branch"`
	CapturedHeadSHA      string             `json:"captured_head_sha,omitempty"`
	CapturedBranch       string             `json:"captured_branch,omitempty"`
	CapturedStatusDigest string             `json:"captured_status_digest,omitempty"`
	CapturedOccupied     bool               `json:"captured_occupied,omitempty"`
	IgnoredCount         int                `json:"ignored_count,omitempty"`
	IgnoredDigest        string             `json:"ignored_digest,omitempty"`
	ScanIncomplete       bool               `json:"scan_incomplete,omitempty"`
}

// NewDeleteWorktreeConfirmation snapshots spec into a DeleteWorktreeConfirmation.
func NewDeleteWorktreeConfirmation(spec *TargetSpec, deleteBranch bool) DeleteWorktreeConfirmation {
	if spec == nil {
		return DeleteWorktreeConfirmation{DeleteBranch: deleteBranch}
	}
	return DeleteWorktreeConfirmation{
		TargetID:             spec.TargetID,
		RunID:                spec.RunID,
		Version:              spec.Version,
		Availability:         spec.Availability,
		Workdir:              spec.Workdir,
		WorktreeInstanceID:   spec.WorktreeInstanceID,
		Branch:               spec.Branch,
		UncommittedCount:     spec.UncommittedCount,
		UntrackedCount:       spec.UntrackedCount,
		UnmergedCommits:      spec.UnmergedCommits,
		DeleteBranch:         deleteBranch,
		CapturedHeadSHA:      spec.HeadCommitSHA,
		CapturedBranch:       spec.Branch,
		CapturedStatusDigest: spec.ChangesDigest,
		CapturedOccupied:     false,
	}
}

// NewDeleteWorktreeConfirmationWithLive snapshots both spec and a freshly probed
// LiveWorktreeSnapshot into a DeleteWorktreeConfirmation.
func NewDeleteWorktreeConfirmationWithLive(spec *TargetSpec, deleteBranch bool, live LiveWorktreeSnapshot) DeleteWorktreeConfirmation {
	c := NewDeleteWorktreeConfirmation(spec, deleteBranch)
	if live.Availability != "" {
		c.Availability = live.Availability
	}
	if live.Branch != "" {
		c.Branch = live.Branch
	}
	if live.WorktreeInstanceID != "" {
		c.WorktreeInstanceID = live.WorktreeInstanceID
	}
	c.UncommittedCount = live.UncommittedCount
	c.UntrackedCount = live.UntrackedCount
	c.UnmergedCommits = live.UnmergedCommits
	c.CapturedHeadSHA = live.HeadSHA
	c.CapturedBranch = live.Branch
	c.CapturedStatusDigest = live.StatusDigest
	c.CapturedOccupied = live.Occupied
	c.IgnoredCount = live.IgnoredCount
	c.IgnoredDigest = live.IgnoredDigest
	c.ScanIncomplete = live.ScanIncomplete
	return c
}

// ValidateDeleteWorktree re-verifies eligibility and all 9 confirmation fields
// before deleting a worktree, and forbids deleting the branch when the worktree
// is AvailMissing.
func ValidateDeleteWorktree(spec *TargetSpec, access ReviewAccess, confirm DeleteWorktreeConfirmation) error {
	if !CanDeleteWorktree(spec, access) {
		if HasPendingRebindTx(spec) {
			return fmt.Errorf("%w: %s", ErrDeleteWorktreeNotAllowed, pendingRebindTxReason)
		}
		if IsLegacyUnstampedWorktreeTarget(spec) && spec.Availability != AvailMissing {
			return fmt.Errorf("%w: %s", ErrDeleteWorktreeNotAllowed, legacyUnstampedWorktreeDeleteReason)
		}
		return fmt.Errorf("%w: target is not eligible for worktree deletion", ErrDeleteWorktreeNotAllowed)
	}
	if confirm.DeleteBranch && spec.Availability == AvailMissing {
		return fmt.Errorf("%w: target %s", ErrDeleteBranchUnavailable, spec.TargetID)
	}
	if confirm.ScanIncomplete {
		return fmt.Errorf("%w: 工作树文件扫描不完整，禁止删除", ErrDeleteWorktreeNotAllowed)
	}
	if confirm.TargetID != spec.TargetID {
		return fmt.Errorf("%w: target_id changed", ErrDeleteWorktreeMismatch)
	}
	if confirm.RunID != spec.RunID {
		return fmt.Errorf("%w: run_id changed", ErrDeleteWorktreeMismatch)
	}
	if confirm.Version != spec.Version {
		return fmt.Errorf("%w: version changed", ErrDeleteWorktreeMismatch)
	}
	if confirm.Availability != spec.Availability {
		return fmt.Errorf("%w: availability changed", ErrDeleteWorktreeMismatch)
	}
	if canonicalDir(confirm.Workdir) != canonicalDir(spec.Workdir) {
		return fmt.Errorf("%w: workdir changed", ErrDeleteWorktreeMismatch)
	}
	if confirm.Branch != spec.Branch {
		return fmt.Errorf("%w: branch changed", ErrDeleteWorktreeMismatch)
	}
	if confirm.UncommittedCount != spec.UncommittedCount {
		return fmt.Errorf("%w: uncommitted_count changed", ErrDeleteWorktreeMismatch)
	}
	if confirm.UntrackedCount != spec.UntrackedCount {
		return fmt.Errorf("%w: untracked_count changed", ErrDeleteWorktreeMismatch)
	}
	if confirm.UnmergedCommits != spec.UnmergedCommits {
		return fmt.Errorf("%w: unmerged_commits changed", ErrDeleteWorktreeMismatch)
	}
	return nil
}

// ValidateDeleteWorktreeLive runs all ValidateDeleteWorktree checks and also
// compares the confirmation snapshot against a freshly probed LiveWorktreeSnapshot.
// Any live drift (availability, occupancy, HEAD, branch, status digest, or file/commit
// counts) fails with a clear error requiring re-confirmation.
func ValidateDeleteWorktreeLive(spec *TargetSpec, access ReviewAccess, confirm DeleteWorktreeConfirmation, live LiveWorktreeSnapshot) error {
	if HasPendingRebindTx(spec) {
		return fmt.Errorf("%w: %s", ErrDeleteWorktreeNotAllowed, pendingRebindTxReason)
	}
	if err := ValidateDeleteWorktree(spec, access, confirm); err != nil {
		return err
	}
	if IsLegacyUnstampedWorktreeTarget(spec) && (live.Availability != AvailMissing || strings.TrimSpace(live.WorktreeInstanceID) != "") {
		return fmt.Errorf("%w: %s", ErrDeleteWorktreeNotAllowed, legacyUnstampedWorktreeDeleteReason)
	}
	if live.ScanIncomplete || confirm.ScanIncomplete {
		return fmt.Errorf("%w: 工作树文件扫描不完整，禁止删除", ErrDeleteWorktreeNotAllowed)
	}
	if live.Occupied {
		return fmt.Errorf("%w: worktree is currently occupied; stop active work and re-confirm", ErrDeleteWorktreeNotAllowed)
	}
	if confirm.CapturedOccupied {
		return fmt.Errorf("%w: confirmation was captured while worktree was occupied; re-confirm required", ErrDeleteWorktreeMismatch)
	}
	if live.Availability != confirm.Availability {
		return fmt.Errorf("%w: live availability changed (%s -> %s); re-confirm required", ErrDeleteWorktreeMismatch, confirm.Availability, live.Availability)
	}
	if confirm.DeleteBranch && live.Availability == AvailMissing {
		return fmt.Errorf("%w: target %s", ErrDeleteBranchUnavailable, spec.TargetID)
	}
	if live.Availability != AvailAvailable && live.Availability != AvailMissing {
		return fmt.Errorf("%w: live worktree availability is %s", ErrDeleteWorktreeNotAllowed, live.Availability)
	}
	if live.Availability != AvailMissing || strings.TrimSpace(live.WorktreeInstanceID) != "" {
		specInstID := strings.TrimSpace(spec.WorktreeInstanceID)
		confirmInstID := strings.TrimSpace(confirm.WorktreeInstanceID)
		liveInstID := strings.TrimSpace(live.WorktreeInstanceID)
		if (confirmInstID != "" && liveInstID != confirmInstID) ||
			(specInstID != "" && liveInstID != specInstID) {
			return fmt.Errorf("%w: 工作树实例标识已变化，可能已被重建，请重新审阅", ErrDeleteWorktreeMismatch)
		}
	}
	if live.HeadSHA != confirm.CapturedHeadSHA {
		return fmt.Errorf("%w: live HEAD changed (%s -> %s); re-confirm required", ErrDeleteWorktreeMismatch, confirm.CapturedHeadSHA, live.HeadSHA)
	}
	if live.Branch != confirm.CapturedBranch {
		return fmt.Errorf("%w: live branch changed (%s -> %s); re-confirm required", ErrDeleteWorktreeMismatch, confirm.CapturedBranch, live.Branch)
	}
	if live.StatusDigest != confirm.CapturedStatusDigest {
		return fmt.Errorf("%w: live status digest changed; re-confirm required", ErrDeleteWorktreeMismatch)
	}
	if live.UncommittedCount != confirm.UncommittedCount {
		return fmt.Errorf("%w: live uncommitted_count changed (%d -> %d); re-confirm required", ErrDeleteWorktreeMismatch, confirm.UncommittedCount, live.UncommittedCount)
	}
	if live.UntrackedCount != confirm.UntrackedCount {
		return fmt.Errorf("%w: live untracked_count changed (%d -> %d); re-confirm required", ErrDeleteWorktreeMismatch, confirm.UntrackedCount, live.UntrackedCount)
	}
	if live.UnmergedCommits != confirm.UnmergedCommits {
		return fmt.Errorf("%w: live unmerged_commits changed (%d -> %d); re-confirm required", ErrDeleteWorktreeMismatch, confirm.UnmergedCommits, live.UnmergedCommits)
	}
	if live.IgnoredCount != confirm.IgnoredCount || live.IgnoredDigest != confirm.IgnoredDigest {
		return fmt.Errorf("%w: 工作树本地/忽略文件在确认后发生变化，请重新审阅", ErrDeleteWorktreeMismatch)
	}
	return nil
}

// MarkCleanupPending atomically validates RunID, Version, and CanDeleteWorktree,
// transitions CleanupState to CleanupPending, increments CleanupEpoch and Version,
// and returns the new CleanupEpoch token for finalizing cleanup.
func MarkCleanupPending(spec *TargetSpec, expectedVersion int64, expectedRunID string, access ReviewAccess) (uint64, error) {
	if spec == nil {
		return 0, fmt.Errorf("%w: nil target spec", ErrDeleteWorktreeNotAllowed)
	}
	if spec.RunID != expectedRunID {
		return 0, fmt.Errorf("%w: run_id mismatch (%q != %q)", ErrDeleteWorktreeMismatch, spec.RunID, expectedRunID)
	}
	if spec.Version != expectedVersion {
		return 0, fmt.Errorf("%w: version mismatch (%d != %d)", ErrDeleteWorktreeMismatch, spec.Version, expectedVersion)
	}
	if !CanDeleteWorktree(spec, access) {
		if HasPendingRebindTx(spec) {
			return 0, fmt.Errorf("%w: %s", ErrDeleteWorktreeNotAllowed, pendingRebindTxReason)
		}
		if IsLegacyUnstampedWorktreeTarget(spec) && spec.Availability != AvailMissing {
			return 0, fmt.Errorf("%w: %s", ErrDeleteWorktreeNotAllowed, legacyUnstampedWorktreeDeleteReason)
		}
		return 0, fmt.Errorf("%w: target is not eligible for worktree cleanup", ErrDeleteWorktreeNotAllowed)
	}
	spec.CleanupState = CleanupPending
	spec.CleanupErr = ""
	spec.CleanupEpoch++
	spec.Version++
	spec.UpdatedAt = time.Now()
	return spec.CleanupEpoch, nil
}

// FinalizeCleanupCleaned completes a CleanupPending transition matching
// expectedRunID and expectedEpoch. It transitions CleanupState to CleanupCleaned,
// bumps Version, and sets LandState = LandAbandoned ONLY when LandState == LandNone
// (preserving LandMerged).
func FinalizeCleanupCleaned(spec *TargetSpec, expectedRunID string, expectedEpoch uint64) error {
	if spec == nil {
		return fmt.Errorf("%w: nil target spec", ErrCleanupStateConflict)
	}
	if spec.RunID != expectedRunID {
		return fmt.Errorf("%w: run_id mismatch (%q != %q)", ErrCleanupStateConflict, spec.RunID, expectedRunID)
	}
	if expectedEpoch == 0 || spec.CleanupEpoch != expectedEpoch {
		return fmt.Errorf("%w: cleanup_epoch mismatch (%d != %d)", ErrCleanupStateConflict, spec.CleanupEpoch, expectedEpoch)
	}
	if spec.CleanupState != CleanupPending {
		return fmt.Errorf("%w: cleanup_state is %q, want %q", ErrCleanupStateConflict, spec.CleanupState, CleanupPending)
	}
	spec.CleanupState = CleanupCleaned
	spec.CleanupErr = ""
	if spec.LandState == LandNone {
		spec.LandState = LandAbandoned
	}
	spec.Version++
	spec.UpdatedAt = time.Now()
	return nil
}

// FinalizeCleanupFailed completes a failed CleanupPending transition matching
// expectedRunID and expectedEpoch. It sets CleanupState = CleanupFailed and
// CleanupErr = reason, bumps Version, and preserves Availability (e.g.
// AvailMissing stays AvailMissing) and LandState.
func FinalizeCleanupFailed(spec *TargetSpec, expectedRunID string, expectedEpoch uint64, reason string) error {
	if spec == nil {
		return fmt.Errorf("%w: nil target spec", ErrCleanupStateConflict)
	}
	if spec.RunID != expectedRunID {
		return fmt.Errorf("%w: run_id mismatch (%q != %q)", ErrCleanupStateConflict, spec.RunID, expectedRunID)
	}
	if expectedEpoch == 0 || spec.CleanupEpoch != expectedEpoch {
		return fmt.Errorf("%w: cleanup_epoch mismatch (%d != %d)", ErrCleanupStateConflict, spec.CleanupEpoch, expectedEpoch)
	}
	if spec.CleanupState != CleanupPending {
		return fmt.Errorf("%w: cleanup_state is %q, want %q", ErrCleanupStateConflict, spec.CleanupState, CleanupPending)
	}
	spec.CleanupState = CleanupFailed
	spec.CleanupErr = strings.TrimSpace(reason)
	spec.Version++
	spec.UpdatedAt = time.Now()
	return nil
}

// MarkCleanupFailed marks worktree cleanup as failed and bumps Version without
// mutating Availability (e.g. AvailMissing stays AvailMissing).
func MarkCleanupFailed(spec *TargetSpec) {
	if spec == nil {
		return
	}
	spec.CleanupState = CleanupFailed
	spec.Version++
	spec.UpdatedAt = time.Now()
}

// MarkAbandonedCleaned marks a cleaned worktree as CleanupCleaned, sets
// LandAbandoned ONLY when LandState == LandNone (preserving LandMerged),
// and bumps Version.
func MarkAbandonedCleaned(spec *TargetSpec) {
	if spec == nil {
		return
	}
	if spec.LandState == LandNone {
		spec.LandState = LandAbandoned
	}
	spec.CleanupState = CleanupCleaned
	spec.CleanupErr = ""
	spec.Version++
	spec.UpdatedAt = time.Now()
}

// PromoteQueuedLiveToWorktreeWithBase derives a brand-new worktree TargetSpec
// from a queued live target and returns both a canceled clone of the old live
// target (history only; oldSpec is never mutated in place) and the fresh
// worktree TargetSpec with a brand-new TargetID, RunID, and SessionID.
func PromoteQueuedLiveToWorktreeWithBase(oldSpec *TargetSpec, worktreeDir, branch, baseHeadSHA string) (canceledOld *TargetSpec, promotedNew *TargetSpec, err error) {
	if oldSpec == nil {
		return nil, nil, fmt.Errorf("%w: nil source target", ErrPromoteRequiresQueuedLive)
	}
	if oldSpec.Location != LocationLive {
		return nil, nil, fmt.Errorf("%w: source location is %q", ErrPromoteRequiresQueuedLive, oldSpec.Location)
	}
	if oldSpec.ExecState != ExecQueued {
		return nil, nil, fmt.Errorf("%w: source exec_state is %q", ErrPromoteRequiresQueuedLive, oldSpec.ExecState)
	}
	br := strings.TrimSpace(branch)
	wd := rawFSPath(worktreeDir)
	baseSHA := strings.TrimSpace(baseHeadSHA)
	if br == "" || wd == "" || baseSHA == "" {
		return nil, nil, fmt.Errorf("%w: branch, worktreeDir, and baseHeadSHA are required", ErrPromoteRequiresQueuedLive)
	}
	now := time.Now()

	canceledOld = oldSpec.Clone()
	canceledOld.ExecState = ExecCanceled
	canceledOld.Version++
	canceledOld.UpdatedAt = now

	newTargetID := NewTargetID()
	promotedNew = &TargetSpec{
		TargetID:            newTargetID,
		RunID:               NewRunID(),
		Version:             1,
		SessionID:           fmt.Sprintf("wt-sess-%s", newTargetID),
		RepoCanonicalID:     oldSpec.RepoCanonicalID,
		RepoName:            oldSpec.RepoName,
		Workdir:             safeCleanFSPath(wd),
		Title:               oldSpec.Title,
		Provider:            oldSpec.Provider,
		Location:            LocationWorktree,
		Permission:          oldSpec.Permission,
		ExecState:           ExecQueued,
		Availability:        AvailAvailable,
		LandState:           LandNone,
		CleanupState:        CleanupNone,
		Branch:              br,
		OriginBaseCommitSHA: baseSHA,
		BaseCommitSHA:       baseSHA,
		BaseIntegrated:      nil,
		HeadCommitSHA:       baseSHA,
		ChangesDigest:       "",
		BufferDirty:         false,
		DirtyBuffers:        nil,
		BufferVersions:      nil,
		VerifyCmd:           oldSpec.VerifyCmd,
		VerifyState:         VerifyUnverified,
		ActiveVerifyOpID:    "",
		LastVerifySnapshot:  nil,
		UncommittedCount:    0,
		UntrackedCount:      0,
		UnmergedCommits:     0,
		TouchedFiles:        nil,
		DelegatedBy:         oldSpec.DelegatedBy,
		DerivedFrom:         oldSpec.TargetID,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	return canceledOld, promotedNew, nil
}

// PromoteQueuedLiveToWorktree creates a brand-new worktree TargetSpec derived
// from a queued live target. It never mutates src and never inherits src's
// TargetID, RunID, SessionID, verification snapshot, diff digest, or dirty buffer state.
func PromoteQueuedLiveToWorktree(src *TargetSpec, newBranch, newWorkdir, repoBaseSHA string) (*TargetSpec, error) {
	_, promoted, err := PromoteQueuedLiveToWorktreeWithBase(src, newWorkdir, newBranch, repoBaseSHA)
	return promoted, err
}

// LiveWriteEntry holds rich per-target metadata for atomic FIFO handoff and
// window-scoped cleanup inside LiveWriteScheduler.
type LiveWriteEntry struct {
	TargetID      string    `json:"target_id"`
	RunID         string    `json:"run_id,omitempty"`
	SessionID     string    `json:"session_id,omitempty"`
	Prompt        string    `json:"prompt,omitempty"`
	OwnerWindowID string    `json:"owner_window_id,omitempty"`
	SlotKey       string    `json:"slot_key,omitempty"`
	EnqueuedAt    time.Time `json:"enqueued_at,omitempty"`
}

// HeldLiveWriteEntry pairs a canonical workdir slot key with a copy of the
// LiveWriteEntry currently holding live-write ownership for that slot.
type HeldLiveWriteEntry struct {
	Workdir string         `json:"workdir"`
	Entry   LiveWriteEntry `json:"entry"`
}

func mergeMissingEntryFields(dst *LiveWriteEntry, src LiveWriteEntry) {
	if dst == nil {
		return
	}
	if dst.RunID == "" && src.RunID != "" {
		dst.RunID = src.RunID
	}
	if dst.SessionID == "" && src.SessionID != "" {
		dst.SessionID = src.SessionID
	}
	if dst.Prompt == "" && src.Prompt != "" {
		dst.Prompt = src.Prompt
	}
	if dst.OwnerWindowID == "" && src.OwnerWindowID != "" {
		dst.OwnerWindowID = src.OwnerWindowID
	}
	if dst.SlotKey == "" && src.SlotKey != "" {
		dst.SlotKey = src.SlotKey
	}
	if dst.EnqueuedAt.IsZero() && !src.EnqueuedAt.IsZero() {
		dst.EnqueuedAt = src.EnqueuedAt
	}
}

type liveWriteSlot struct {
	holder *LiveWriteEntry
	queue  []LiveWriteEntry
}

// LiveWriteScheduler is a thread-safe single-entry FIFO scheduler keyed by
// canonical workdir. At most one live writer may hold a canonical workdir at a
// time, and queued writers are woken strictly in FIFO order without cut-ins.
type LiveWriteScheduler struct {
	mu    sync.Mutex
	slots map[string]*liveWriteSlot
}

// NewLiveWriteScheduler creates an empty LiveWriteScheduler.
func NewLiveWriteScheduler() *LiveWriteScheduler {
	return &LiveWriteScheduler{
		slots: make(map[string]*liveWriteSlot),
	}
}

// SlotKey returns the canonical scheduler slot key for workdir without trimming
// significant whitespace or lexically collapsing "<symlink>/..".
func (s *LiveWriteScheduler) SlotKey(workdir string) string {
	return canonicalDir(workdir)
}

func (s *LiveWriteScheduler) resolveSlotKey(workdir string) (exactKey, canonKey string) {
	if isEmptyFSPath(workdir) {
		return "", ""
	}
	return workdir, canonicalDir(workdir)
}

func slotHolderMatches(slot *liveWriteSlot, tid, rid string) bool {
	if slot == nil || slot.holder == nil || slot.holder.TargetID != tid {
		return false
	}
	return rid == "" || slot.holder.RunID == rid
}

func slotQueueIndex(slot *liveWriteSlot, tid string) int {
	if slot == nil {
		return -1
	}
	for i := range slot.queue {
		if slot.queue[i].TargetID == tid {
			return i
		}
	}
	return -1
}

// findSlotByPathLocked prefers an exact registered slot key before live
// symlink resolution so an already-acquired slot key remains pinned even if
// the original directory is moved away and replaced by a symlink to another
// busy slot.
func (s *LiveWriteScheduler) findSlotByPathLocked(exactKey, canonKey string) (string, *liveWriteSlot) {
	if exactKey != "" {
		if slot := s.slots[exactKey]; slot != nil {
			return exactKey, slot
		}
	}
	if canonKey != "" && canonKey != exactKey {
		if slot := s.slots[canonKey]; slot != nil {
			return canonKey, slot
		}
	}
	return canonKey, nil
}

// findHolderSlotLocked locates the slot held by (tid, rid):
//  1. Literal exactKey in s.slots (never redirected by later symlinks)
//  2. Resolved canonKey in s.slots (supports user alias paths)
//  3. Optional fallback scan across all slots (ONLY for release operations when
//     scanAll is true and an alias path was retargeted or deleted; never
//     operates on another slot held by a different target or overrides a
//     same-target RunID mismatch).
func (s *LiveWriteScheduler) findHolderSlotLocked(exactKey, canonKey, tid, rid string, scanAll bool) (string, *liveWriteSlot) {
	if exactKey != "" {
		if slot := s.slots[exactKey]; slotHolderMatches(slot, tid, rid) {
			return exactKey, slot
		}
	}
	if canonKey != "" && canonKey != exactKey {
		if slot := s.slots[canonKey]; slotHolderMatches(slot, tid, rid) {
			return canonKey, slot
		}
	}
	if !scanAll {
		return "", nil
	}
	// If exactKey or canonKey matched a slot held by the SAME targetID (with a
	// different RunID), do not scan other slots or release a newer run.
	if exactKey != "" {
		if slot := s.slots[exactKey]; slot != nil && slot.holder != nil && slot.holder.TargetID == tid {
			return "", nil
		}
	}
	if canonKey != "" && canonKey != exactKey {
		if slot := s.slots[canonKey]; slot != nil && slot.holder != nil && slot.holder.TargetID == tid {
			return "", nil
		}
	}
	var matchedKey string
	var matchedSlot *liveWriteSlot
	for k, slot := range s.slots {
		if slotHolderMatches(slot, tid, rid) {
			if matchedSlot != nil {
				return "", nil
			}
			matchedKey = k
			matchedSlot = slot
		}
	}
	return matchedKey, matchedSlot
}

// findQueuedSlotLocked locates a queued (non-holder) targetID:
//  1. Literal exactKey in s.slots
//  2. Resolved canonKey in s.slots
//  3. Fallback scan across all slots (when an alias was retargeted/removed),
//     refusing to cancel/promote if tid is already an active holder anywhere.
func (s *LiveWriteScheduler) findQueuedSlotLocked(exactKey, canonKey, tid string) (string, *liveWriteSlot, int) {
	if exactKey != "" {
		if slot := s.slots[exactKey]; slot != nil {
			if slot.holder != nil && slot.holder.TargetID == tid {
				return "", nil, -1
			}
			if idx := slotQueueIndex(slot, tid); idx >= 0 {
				return exactKey, slot, idx
			}
		}
	}
	if canonKey != "" && canonKey != exactKey {
		if slot := s.slots[canonKey]; slot != nil {
			if slot.holder != nil && slot.holder.TargetID == tid {
				return "", nil, -1
			}
			if idx := slotQueueIndex(slot, tid); idx >= 0 {
				return canonKey, slot, idx
			}
		}
	}
	var matchedKey string
	var matchedSlot *liveWriteSlot
	matchedIdx := -1
	for k, slot := range s.slots {
		if slot == nil {
			continue
		}
		if slot.holder != nil && slot.holder.TargetID == tid {
			return "", nil, -1
		}
		if idx := slotQueueIndex(slot, tid); idx >= 0 {
			if matchedSlot != nil {
				return "", nil, -1
			}
			matchedKey = k
			matchedSlot = slot
			matchedIdx = idx
		}
	}
	return matchedKey, matchedSlot, matchedIdx
}

// AcquireOrQueue grants immediate live-write ownership when no writer holds the
// canonical workdir and no earlier writer is queued. Otherwise it appends
// targetID to the FIFO queue (idempotently) and returns its 1-based position.
func (s *LiveWriteScheduler) AcquireOrQueue(workdir, targetID string) (granted bool, queuePos int) {
	return s.AcquireOrQueueEntry(workdir, LiveWriteEntry{TargetID: targetID})
}

// AcquireOrQueueEntry atomically acquires live-write ownership for entry or
// queues it in FIFO order (idempotently by TargetID) and returns its 1-based position.
func (s *LiveWriteScheduler) AcquireOrQueueEntry(workdir string, entry LiveWriteEntry) (granted bool, pos int) {
	_, granted, pos = s.AcquireOrQueueEntryKey(workdir, entry)
	return granted, pos
}

// AcquireOrQueueEntryKey atomically acquires live-write ownership for entry or
// queues it in FIFO order and also returns the exact canonical slot key under
// which the entry was registered so callers can pin and release the exact slot.
func (s *LiveWriteScheduler) AcquireOrQueueEntryKey(workdir string, entry LiveWriteEntry) (slotKey string, granted bool, pos int) {
	key := canonicalDir(workdir)
	entry.TargetID = strings.TrimSpace(entry.TargetID)
	entry.RunID = strings.TrimSpace(entry.RunID)
	entry.SessionID = strings.TrimSpace(entry.SessionID)
	entry.OwnerWindowID = strings.TrimSpace(entry.OwnerWindowID)
	if key == "" || entry.TargetID == "" {
		return "", false, -1
	}
	entry.SlotKey = key
	if entry.EnqueuedAt.IsZero() {
		entry.EnqueuedAt = time.Now()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	slot := s.slots[key]
	if slot == nil {
		cp := entry
		s.slots[key] = &liveWriteSlot{holder: &cp}
		return key, true, 0
	}
	if slot.holder != nil && slot.holder.TargetID == entry.TargetID {
		mergeMissingEntryFields(slot.holder, entry)
		return key, true, 0
	}
	if slot.holder == nil {
		if len(slot.queue) == 0 {
			cp := entry
			slot.holder = &cp
			return key, true, 0
		}
		if slot.queue[0].TargetID == entry.TargetID {
			head := slot.queue[0]
			mergeMissingEntryFields(&head, entry)
			slot.queue = slot.queue[1:]
			slot.holder = &head
			return key, true, 0
		}
		// Queue is non-empty and entry is not the FIFO head: forbid cut-in.
	}
	for i := range slot.queue {
		if slot.queue[i].TargetID == entry.TargetID {
			mergeMissingEntryFields(&slot.queue[i], entry)
			return key, false, i + 1
		}
	}
	slot.queue = append(slot.queue, entry)
	return key, false, len(slot.queue)
}

// CompleteRunAndTakeNext atomically verifies targetID (and runID when
// non-empty) currently holds live-write ownership for canonicalDir(workdir),
// releases it, pops the FIFO head (if any), promotes that head to holder, and
// returns a copy of the promoted LiveWriteEntry with zero handoff gap. When
// runID is non-empty and does not match the current holder's RunID, it returns
// (nil, false) without disturbing the newer run's slot.
func (s *LiveWriteScheduler) CompleteRunAndTakeNext(workdir, targetID, runID string) (*LiveWriteEntry, bool) {
	if s == nil {
		return nil, false
	}
	exactKey, canonKey := s.resolveSlotKey(workdir)
	tid := strings.TrimSpace(targetID)
	rid := strings.TrimSpace(runID)
	if (canonKey == "" && exactKey == "") || tid == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	key, slot := s.findHolderSlotLocked(exactKey, canonKey, tid, rid, true)
	if slot == nil {
		return nil, false
	}
	if len(slot.queue) > 0 {
		head := slot.queue[0]
		if head.SlotKey == "" {
			head.SlotKey = key
		}
		slot.queue = slot.queue[1:]
		// Atomic handoff prevents any newcomer from cutting in before head wakes.
		slot.holder = &head
		cp := head
		return &cp, true
	}
	slot.holder = nil
	delete(s.slots, key)
	return nil, false
}

// IsActiveHolder reports whether targetID (and runID when non-empty) currently
// holds live-write ownership for the exact slotKey or canonicalDir(workdir).
func (s *LiveWriteScheduler) IsActiveHolder(workdir, targetID, runID string) bool {
	if s == nil {
		return false
	}
	exactKey, canonKey := s.resolveSlotKey(workdir)
	tid := strings.TrimSpace(targetID)
	rid := strings.TrimSpace(runID)
	if (canonKey == "" && exactKey == "") || tid == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	_, slot := s.findHolderSlotLocked(exactKey, canonKey, tid, rid, false)
	return slot != nil
}

// CompleteAndTakeNext atomically verifies holderTargetID owns workdir, releases
// it, pops the FIFO head (if any), promotes that head to holder, and returns a
// copy of the promoted LiveWriteEntry with zero handoff gap.
func (s *LiveWriteScheduler) CompleteAndTakeNext(workdir, holderTargetID string) (next *LiveWriteEntry, ok bool) {
	return s.CompleteRunAndTakeNext(workdir, holderTargetID, "")
}

// Release relinquishes live-write ownership held by targetID and atomically
// transfers ownership to the FIFO queue head if one is waiting, returning the
// woken targetID (or "" if the queue was empty or targetID was not the holder).
func (s *LiveWriteScheduler) Release(workdir, targetID string) (wokenTargetID string) {
	if next, ok := s.CompleteAndTakeNext(workdir, targetID); ok && next != nil {
		return next.TargetID
	}
	return ""
}

// CancelQueued atomically removes targetID from workdir's FIFO queue ONLY if it
// is still queued. Returns false if targetID was already promoted to holder or absent.
func (s *LiveWriteScheduler) CancelQueued(workdir, targetID string) bool {
	_, ok := s.PromoteQueued(workdir, targetID)
	return ok
}

// CancelQueuedAtomic atomically checks that targetID is still in workdir's FIFO
// queue (not yet promoted to holder), removes it, and runs onCommit under the
// scheduler lock. If onCommit returns an error, the entry is restored at its
// exact original queue position and (false, err) is returned.
func (s *LiveWriteScheduler) CancelQueuedAtomic(workdir, targetID string, onCommit func() error) (bool, error) {
	var commitFn func(LiveWriteEntry) error
	if onCommit != nil {
		commitFn = func(LiveWriteEntry) error { return onCommit() }
	}
	_, ok, err := s.PromoteQueuedAtomic(workdir, targetID, commitFn)
	return ok, err
}

// PromoteQueued atomically removes targetID from workdir's FIFO queue ONLY if it
// is still queued (not yet promoted to holder), returning a copy of the removed
// entry and true. Returns (nil, false) if targetID was already handed off to
// holder or is absent.
func (s *LiveWriteScheduler) PromoteQueued(workdir, targetID string) (*LiveWriteEntry, bool) {
	entry, ok, _ := s.PromoteQueuedAtomic(workdir, targetID, nil)
	return entry, ok
}

// PromoteQueuedAtomic atomically checks that targetID is still in workdir's
// FIFO queue (not yet promoted to holder), removes it, and invokes onCommit
// under the scheduler lock so no concurrent handoff can cut in or lose the
// entry. If onCommit returns an error, the entry is restored at its exact
// original queue position and (nil, false, err) is returned.
func (s *LiveWriteScheduler) PromoteQueuedAtomic(workdir, targetID string, onCommit func(LiveWriteEntry) error) (*LiveWriteEntry, bool, error) {
	if s == nil {
		return nil, false, nil
	}
	exactKey, canonKey := s.resolveSlotKey(workdir)
	tid := strings.TrimSpace(targetID)
	if (canonKey == "" && exactKey == "") || tid == "" {
		return nil, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	key, slot, idx := s.findQueuedSlotLocked(exactKey, canonKey, tid)
	if slot == nil || idx < 0 {
		return nil, false, nil
	}

	entry := slot.queue[idx]
	if entry.SlotKey == "" {
		entry.SlotKey = key
	}
	slot.queue = slices.Delete(slot.queue, idx, idx+1)
	slotDeleted := false
	if slot.holder == nil && len(slot.queue) == 0 {
		delete(s.slots, key)
		slotDeleted = true
	}

	if onCommit != nil {
		if err := onCommit(entry); err != nil {
			if slotDeleted {
				s.slots[key] = slot
			}
			slot.queue = slices.Insert(slot.queue, idx, entry)
			return nil, false, err
		}
	}
	cp := entry
	return &cp, true, nil
}

// RemoveFromQueue removes a queued targetID from the FIFO queue without
// disturbing the current holder or the relative order of remaining waiters.
func (s *LiveWriteScheduler) RemoveFromQueue(workdir, targetID string) {
	_ = s.CancelQueued(workdir, targetID)
}

// Holder returns the targetID currently holding live-write ownership for workdir.
func (s *LiveWriteScheduler) Holder(workdir string) string {
	if entry := s.HolderEntry(workdir); entry != nil {
		return entry.TargetID
	}
	return ""
}

// HolderEntry returns a copy of the LiveWriteEntry currently holding live-write
// ownership for workdir, or nil if idle.
func (s *LiveWriteScheduler) HolderEntry(workdir string) *LiveWriteEntry {
	if s == nil {
		return nil
	}
	exactKey, canonKey := s.resolveSlotKey(workdir)
	if canonKey == "" && exactKey == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if key, slot := s.findSlotByPathLocked(exactKey, canonKey); slot != nil && slot.holder != nil {
		cp := *slot.holder
		if cp.SlotKey == "" {
			cp.SlotKey = key
		}
		return &cp
	}
	return nil
}

// Queue returns a snapshot copy of queued targetIDs in FIFO order for workdir.
func (s *LiveWriteScheduler) Queue(workdir string) []string {
	entries := s.QueueEntries(workdir)
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.TargetID
	}
	return out
}

// QueueEntries returns a snapshot copy of queued LiveWriteEntries in FIFO order
// for workdir.
func (s *LiveWriteScheduler) QueueEntries(workdir string) []LiveWriteEntry {
	if s == nil {
		return nil
	}
	exactKey, canonKey := s.resolveSlotKey(workdir)
	if canonKey == "" && exactKey == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key, slot := s.findSlotByPathLocked(exactKey, canonKey)
	if slot == nil || len(slot.queue) == 0 {
		return nil
	}
	out := slices.Clone(slot.queue)
	for i := range out {
		if out[i].SlotKey == "" {
			out[i].SlotKey = key
		}
	}
	return out
}

// CancelWindowQueuedOnly removes only queued entries owned by windowID across
// all workdirs without evicting any active holder owned by windowID. Callers
// receive the removed queued entries and a copy of each active holder paired
// with its canonical workdir so they can drain running sessions and release
// holders via CompleteAndTakeNext only after the backend actually exits.
func (s *LiveWriteScheduler) CancelWindowQueuedOnly(windowID string) (removedQueued []LiveWriteEntry, activeHolders []HeldLiveWriteEntry) {
	winID := strings.TrimSpace(windowID)
	if s == nil || winID == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	keys := make([]string, 0, len(s.slots))
	for k := range s.slots {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, key := range keys {
		slot := s.slots[key]
		if slot == nil {
			continue
		}
		if len(slot.queue) > 0 {
			kept := slot.queue[:0]
			for _, e := range slot.queue {
				if e.OwnerWindowID == winID {
					removedQueued = append(removedQueued, e)
				} else {
					kept = append(kept, e)
				}
			}
			if len(kept) == 0 {
				slot.queue = nil
			} else {
				clear(slot.queue[len(kept):])
				slot.queue = kept
			}
		}
		if slot.holder != nil && slot.holder.OwnerWindowID == winID {
			holderCopy := *slot.holder
			if holderCopy.SlotKey == "" {
				holderCopy.SlotKey = key
			}
			activeHolders = append(activeHolders, HeldLiveWriteEntry{
				Workdir: key,
				Entry:   holderCopy,
			})
		}
		if slot.holder == nil && len(slot.queue) == 0 {
			delete(s.slots, key)
		}
	}
	return removedQueued, activeHolders
}

// CleanupWindow removes all queued entries owned by windowID across all workdirs,
// releases any held slots owned by windowID, and atomically promotes the next
// surviving waiter (if any) in each released slot. It returns both the entries
// removed/released for windowID and the surviving entries promoted to holder.
func (s *LiveWriteScheduler) CleanupWindow(windowID string) (removed []LiveWriteEntry, woken []LiveWriteEntry) {
	winID := strings.TrimSpace(windowID)
	if winID == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	keys := make([]string, 0, len(s.slots))
	for k := range s.slots {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, key := range keys {
		slot := s.slots[key]
		if slot == nil {
			continue
		}
		// 1. Strip queued entries belonging to winID first so we never promote
		// another entry owned by the closing/switching window.
		if len(slot.queue) > 0 {
			kept := slot.queue[:0]
			for _, e := range slot.queue {
				if e.OwnerWindowID == winID {
					removed = append(removed, e)
				} else {
					kept = append(kept, e)
				}
			}
			if len(kept) == 0 {
				slot.queue = nil
			} else {
				slot.queue = kept
			}
		}
		// 2. If winID currently holds the slot, release it and promote next surviving waiter.
		if slot.holder != nil && slot.holder.OwnerWindowID == winID {
			removed = append(removed, *slot.holder)
			if len(slot.queue) > 0 {
				head := slot.queue[0]
				if head.SlotKey == "" {
					head.SlotKey = key
				}
				slot.queue = slot.queue[1:]
				slot.holder = &head
				woken = append(woken, head)
			} else {
				slot.holder = nil
			}
		}
		if slot.holder == nil && len(slot.queue) == 0 {
			delete(s.slots, key)
		}
	}
	return removed, woken
}

// ReleaseByWindow removes all queued/held entries owned by a closed or switched
// window, atomically promotes the next surviving FIFO waiter (if any) in each
// released slot, and returns the promoted/woken entries for dispatch.
func (s *LiveWriteScheduler) ReleaseByWindow(windowID string) []LiveWriteEntry {
	_, woken := s.CleanupWindow(windowID)
	return woken
}

// canonicalDir normalizes a directory path preserving raw path bytes (such as
// trailing spaces) and resolving symlinks before folding ".." segments.
func canonicalDir(p string) string {
	if isEmptyFSPath(p) {
		return ""
	}
	return canonicalSchedulePath(p)
}

var windowsHubFileMu sync.RWMutex

func readHubJSONFile(path string, dst any) error {
	if runtime.GOOS == "windows" {
		windowsHubFileMu.RLock()
		defer windowsHubFileMu.RUnlock()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func writeHubJSONAtomic(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmpFile, err := os.CreateTemp(dir, ".hub-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(raw); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if runtime.GOOS == "windows" {
		windowsHubFileMu.Lock()
		defer windowsHubFileMu.Unlock()
	}
	if err := filereplace.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
