package mcpconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// FileApplyStatus describes the outcome of patching one physical config file.
type FileApplyStatus string

const (
	FileApplySucceeded          FileApplyStatus = "succeeded"
	FileApplyNoOp               FileApplyStatus = "noop"
	FileApplyFailed             FileApplyStatus = "failed"
	FileApplyReplacedUnverified FileApplyStatus = "replaced_unverified"
	FileApplySkipped            FileApplyStatus = "skipped"
)

// AppliedNodeRef identifies one concrete physical MCP server node touched by an apply or rollback.
type AppliedNodeRef struct {
	OpID                           string   `json:"op_id,omitempty"`
	ManagedID                      string   `json:"managed_id,omitempty"`
	ManagedRev                     int64    `json:"managed_rev,omitempty"`
	TargetID                       TargetID `json:"target_id"`
	ClientID                       string   `json:"client_id"`
	Scope                          Scope    `json:"scope"`
	FilePath                       string   `json:"file_path"`
	RawName                        string   `json:"raw_name"`
	Action                         OpAction `json:"action"`
	AllowOverwrite                 bool     `json:"allow_overwrite,omitempty"`
	ExpectedTargetDigest           string   `json:"expected_target_digest,omitempty"`
	ExpectedTargetCredentialDigest string   `json:"expected_target_credential_digest,omitempty"`
	ExpectedRawNodeDigest          string   `json:"expected_raw_node_digest,omitempty"`
}

// FileApplyRecord stores immutable per-file apply and backup metadata for conditional rollback.
type FileApplyRecord struct {
	PlanID          string           `json:"plan_id,omitempty"`
	FilePath        string           `json:"file_path"`
	Format          string           `json:"format"`
	TargetIDs       []TargetID       `json:"target_ids"`
	AllowedRoots    []string         `json:"allowed_roots,omitempty"`
	RejectSymlink   bool             `json:"reject_symlink,omitempty"`
	RowOpIDs        []string         `json:"row_op_ids"`
	FailedOpIDs     []string         `json:"failed_op_ids,omitempty"`
	AppliedNodes    []AppliedNodeRef `json:"applied_nodes,omitempty"`
	Status          FileApplyStatus  `json:"status"`
	Error           string           `json:"error,omitempty"`
	ExistedBefore   bool             `json:"existed_before"`
	BackupPath      string           `json:"backup_path,omitempty"`
	SHA256Before    string           `json:"sha256_before,omitempty"`
	SHA256After     string           `json:"sha256_after,omitempty"`
	CandidateSHA256 string           `json:"candidate_sha256,omitempty"`
	PermBefore      os.FileMode      `json:"perm_before,omitempty"`
}

// ApplyAttempt records one execution pass over a FrozenPreviewPlan.
// Retries append a new ApplyAttempt to ApplyBatch.Attempts without ever overwriting
// earlier attempts' backup snapshots.
type ApplyAttempt struct {
	AttemptIndex int               `json:"attempt_index"`
	PlanID       string            `json:"plan_id,omitempty"`
	StartedAt    time.Time         `json:"started_at"`
	FinishedAt   time.Time         `json:"finished_at"`
	Files        []FileApplyRecord `json:"files"`
}

// ApplyBatch tracks all attempts and per-file backups belonging to one apply operation.
type ApplyBatch struct {
	BatchID      string           `json:"batch_id"`
	PlanID       string           `json:"plan_id"`
	BackupDir    string           `json:"backup_dir"`
	CreatedAt    time.Time        `json:"created_at"`
	FailedOpIDs  []string         `json:"failed_op_ids,omitempty"`
	AppliedNodes []AppliedNodeRef `json:"applied_nodes,omitempty"`
	Attempts     []ApplyAttempt   `json:"attempts"`
}

// ApplyOptions configures ApplyFrozenPlan execution and retries.
type ApplyOptions struct {
	// BackupDir specifies the out-of-repo 0700/0600 backup directory.
	// If empty, DefaultBackupDir() is used.
	BackupDir string
	// ExistingBatch, when non-nil, appends a new ApplyAttempt for retry tracking
	// without overwriting any earlier successful file snapshots.
	ExistingBatch *ApplyBatch
	// OnlyFiles optionally restricts this attempt to specific physical file paths
	// (e.g. retrying only files that failed in an earlier attempt).
	OnlyFiles []string
	// NewFilePerm sets permissions for newly created config files (default 0o600).
	NewFilePerm os.FileMode
}

// RollbackFileStatus reports the per-file outcome of conditional rollback.
type RollbackFileStatus string

const (
	RollbackRestored       RollbackFileStatus = "restored"
	RollbackDeletedNewFile RollbackFileStatus = "deleted_new_file"
	RollbackSkippedChanged RollbackFileStatus = "skipped_externally_modified"
	RollbackSkippedMissing RollbackFileStatus = "skipped_missing_backup"
	RollbackFailed         RollbackFileStatus = "failed"
)

// RollbackFileResult describes what RollbackBatch did for one physical config file.
type RollbackFileResult struct {
	FilePath     string             `json:"file_path"`
	Status       RollbackFileStatus `json:"status"`
	Reason       string             `json:"reason,omitempty"`
	AppliedNodes []AppliedNodeRef   `json:"applied_nodes,omitempty"`
}

// RollbackReport summarizes a RollbackBatch run.
type RollbackReport struct {
	BatchID string               `json:"batch_id"`
	Files   []RollbackFileResult `json:"files"`
}

// ApplyFrozenPlan executes an unblocked FrozenPreviewPlan by grouping all ready
// write/remove rows per physical FilePath into ONE atomic commit per file.
// It consumes only frozen payloads and frozen optimistic-lock file versions.
//
// When opts.ExistingBatch is non-nil, ApplyFrozenPlan strictly verifies that plan
// targets ONLY failed operations from opts.ExistingBatch (non-empty intersection)
// and NEVER returns (nil, err) or appends an empty attempt on validation failure.
func ApplyFrozenPlan(plan *FrozenPreviewPlan, opts ApplyOptions) (*ApplyBatch, error) {
	existingBatch := opts.ExistingBatch
	if plan == nil {
		return existingBatch, fmt.Errorf("frozen preview plan is nil")
	}
	if plan.Blocked {
		return existingBatch, fmt.Errorf("cannot apply blocked preview plan (%s)", strings.Join(plan.BlockReasons, "; "))
	}

	backupDir := strings.TrimSpace(opts.BackupDir)
	if backupDir == "" {
		if existingBatch != nil && strings.TrimSpace(existingBatch.BackupDir) != "" {
			backupDir = existingBatch.BackupDir
		} else {
			var err error
			backupDir, err = DefaultBackupDir()
			if err != nil {
				return existingBatch, err
			}
		}
	}

	onlySet := map[string]bool{}
	for _, p := range opts.OnlyFiles {
		res, _ := resolvePathWithSymlinks(filepath.Clean(p))
		if res == "" {
			res = filepath.Clean(p)
		}
		onlySet[res] = true
		onlySet[filepath.Clean(p)] = true
	}

	// Group ready write/remove rows by exact physical FilePath.
	type fileGroup struct {
		filePath      string
		format        string
		rows          []PreviewRow
		targetSet     map[TargetID]bool
		allowedRoots  []string
		rejectSymlink bool
	}
	groups := map[string]*fileGroup{}
	var fileOrder []string
	var candidateRows []PreviewRow
	noOpGroups := map[string]*fileGroup{}
	var noOpFileOrder []string
	var satisfiedNoOpRows []PreviewRow

	for _, row := range plan.Rows {
		if row.Action == ActionPull {
			continue // Pull does not mutate external client files.
		}
		if len(onlySet) > 0 && !onlySet[row.FilePath] {
			continue
		}
		if row.Status == RowNoOp {
			satisfiedNoOpRows = append(satisfiedNoOpRows, row)
			ng, exists := noOpGroups[row.FilePath]
			if !exists {
				ng = &fileGroup{
					filePath:  row.FilePath,
					format:    row.Format,
					targetSet: map[TargetID]bool{},
				}
				noOpGroups[row.FilePath] = ng
				noOpFileOrder = append(noOpFileOrder, row.FilePath)
			}
			ng.rows = append(ng.rows, row)
			ng.targetSet[row.TargetID] = true
			if row.RejectSymlink || row.TargetID == TargetClaudeProject {
				ng.rejectSymlink = true
			}
			ng.allowedRoots = mergeUniqueStrings(ng.allowedRoots, resolveRowAllowedRoots(plan, row))
			continue
		}
		if row.Status != RowReady {
			return existingBatch, fmt.Errorf("preview row %s is not ready (status=%s)", row.OpID, row.Status)
		}
		candidateRows = append(candidateRows, row)
		g, exists := groups[row.FilePath]
		if !exists {
			g = &fileGroup{
				filePath:  row.FilePath,
				format:    row.Format,
				targetSet: map[TargetID]bool{},
			}
			groups[row.FilePath] = g
			fileOrder = append(fileOrder, row.FilePath)
		}
		g.rows = append(g.rows, row)
		g.targetSet[row.TargetID] = true
		if row.RejectSymlink || row.TargetID == TargetClaudeProject {
			g.rejectSymlink = true
		}
		g.allowedRoots = mergeUniqueStrings(g.allowedRoots, resolveRowAllowedRoots(plan, row))
	}
	sort.Strings(fileOrder)
	sort.Strings(noOpFileOrder)

	// P0-6 & R1: strict retry binding validation against ExistingBatch before touching disk or mutating batch.
	if existingBatch != nil {
		if err := validateRetryRowsAgainstBatch(plan, existingBatch, candidateRows, satisfiedNoOpRows); err != nil {
			return existingBatch, err
		}
	}

	batch := existingBatch
	if batch == nil {
		batch = &ApplyBatch{
			BatchID:   newPlanID("batch"),
			PlanID:    plan.PlanID,
			BackupDir: backupDir,
			CreatedAt: time.Now().UTC(),
		}
	} else if batch.BackupDir == "" {
		batch.BackupDir = backupDir
	}

	attempt := ApplyAttempt{
		AttemptIndex: len(batch.Attempts),
		PlanID:       plan.PlanID,
		StartedAt:    time.Now().UTC(),
		Files:        make([]FileApplyRecord, 0, len(fileOrder)),
	}

	var applyErrs []error
	for _, fp := range fileOrder {
		g := groups[fp]
		var targetIDs []TargetID
		for tid := range g.targetSet {
			targetIDs = append(targetIDs, tid)
		}
		sort.Slice(targetIDs, func(i, j int) bool { return targetIDs[i] < targetIDs[j] })

		opIDs := make([]string, 0, len(g.rows))
		appliedNodes := make([]AppliedNodeRef, 0, len(g.rows))
		for _, r := range g.rows {
			opIDs = append(opIDs, r.OpID)
			appliedNodes = append(appliedNodes, nodeRefFromPreviewRow(plan, r))
		}

		expectedVer, hasSnap := plan.FileSnapshots[fp]
		var expectedPtr *FileVersion
		if hasSnap {
			verCopy := expectedVer
			expectedPtr = &verCopy
		}

		patchOpts := PatchOptions{
			ExpectedVersion: expectedPtr,
			BackupDir:       backupDir,
			NewFilePerm:     opts.NewFilePerm,
			AllowedRoots:    append([]string(nil), g.allowedRoots...),
			RejectSymlink:   g.rejectSymlink,
		}

		var (
			res PatchResult
			err error
		)

		// P0-2: For TargetClaudeProject, also verify <projectRoot>/.mcp.json itself is not a symlink.
		if g.rejectSymlink && strings.TrimSpace(plan.ProjectRoot) != "" {
			err = rejectIfSymlink(filepath.Join(plan.ProjectRoot, ".mcp.json"))
		}

		if err == nil {
			switch g.format {
			case "json":
				jsonOps := make([]JSONServerOp, 0, len(g.rows))
				for _, r := range g.rows {
					if r.Action == ActionRemove {
						jsonOps = append(jsonOps, JSONServerOp{Name: r.RawName, Remove: true})
					} else {
						if r.frozenPayload == nil || r.frozenPayload.JSONEntry == nil {
							err = fmt.Errorf("missing frozen JSON payload for row %s", r.OpID)
							break
						}
						jsonOps = append(jsonOps, JSONServerOp{
							Name:          r.RawName,
							Entry:         r.frozenPayload.JSONEntry,
							MergeExisting: true,
							DeleteKeys:    append([]string(nil), r.frozenPayload.DeleteKeys...),
						})
					}
				}
				if err == nil {
					res, err = PatchJSONMCPFile(fp, jsonOps, patchOpts)
				}
			case "toml":
				tomlOps := make([]TOMLServerOp, 0, len(g.rows))
				for _, r := range g.rows {
					if r.Action == ActionRemove {
						tomlOps = append(tomlOps, TOMLServerOp{Name: r.RawName, Remove: true})
					} else {
						if r.frozenPayload == nil || r.frozenPayload.TOMLSpec == nil {
							err = fmt.Errorf("missing frozen TOML payload for row %s", r.OpID)
							break
						}
						specCopy := r.frozenPayload.TOMLSpec.Clone()
						tomlOps = append(tomlOps, TOMLServerOp{Name: r.RawName, Spec: &specCopy})
					}
				}
				if err == nil {
					res, err = PatchCodexTOMLFile(fp, tomlOps, patchOpts)
				}
			default:
				err = fmt.Errorf("unsupported config format %q for %s", g.format, fp)
			}
		}

		rec := FileApplyRecord{
			PlanID:          plan.PlanID,
			FilePath:        fp,
			Format:          g.format,
			TargetIDs:       targetIDs,
			AllowedRoots:    append([]string(nil), g.allowedRoots...),
			RejectSymlink:   g.rejectSymlink,
			RowOpIDs:        opIDs,
			AppliedNodes:    appliedNodes,
			ExistedBefore:   res.Before.Exists,
			SHA256Before:    res.Before.SHA256,
			SHA256After:     res.After.SHA256,
			CandidateSHA256: res.CandidateSHA256,
			PermBefore:      res.Before.Perm,
		}
		if res.Backup != nil {
			rec.BackupPath = res.Backup.BackupPath
			rec.ExistedBefore = res.Backup.ExistedBefore
			rec.SHA256Before = res.Backup.SHA256Before
			rec.PermBefore = res.Backup.PermBefore
		}
		if err != nil {
			rec.FailedOpIDs = append([]string(nil), opIDs...)
			if res.ReplacedUnverified {
				rec.Status = FileApplyReplacedUnverified
				rec.Error = fmt.Sprintf("file replaced on disk but post-write verification failed; verify disk content before retrying or rolling back (do not blindly replay): %v", err)
			} else {
				rec.Status = FileApplyFailed
				rec.Error = err.Error()
			}
			applyErrs = append(applyErrs, fmt.Errorf("%s: %w", fp, err))
		} else if !res.Changed {
			rec.Status = FileApplyNoOp
		} else {
			rec.Status = FileApplySucceeded
		}
		attempt.Files = append(attempt.Files, rec)
	}

	// R1: For retry attempts where all failed ops on a file are now already satisfied (RowNoOp),
	// record FileApplyNoOp without touching disk so refreshBatchSummary closes out FailedOpIDs cleanly.
	if existingBatch != nil {
		for _, fp := range noOpFileOrder {
			if _, handled := groups[fp]; handled {
				continue
			}
			ng := noOpGroups[fp]
			var targetIDs []TargetID
			for tid := range ng.targetSet {
				targetIDs = append(targetIDs, tid)
			}
			sort.Slice(targetIDs, func(i, j int) bool { return targetIDs[i] < targetIDs[j] })

			opIDs := make([]string, 0, len(ng.rows))
			appliedNodes := make([]AppliedNodeRef, 0, len(ng.rows))
			for _, r := range ng.rows {
				opIDs = append(opIDs, r.OpID)
				appliedNodes = append(appliedNodes, nodeRefFromPreviewRow(plan, r))
			}
			attempt.Files = append(attempt.Files, FileApplyRecord{
				PlanID:        plan.PlanID,
				FilePath:      fp,
				Format:        ng.format,
				TargetIDs:     targetIDs,
				AllowedRoots:  append([]string(nil), ng.allowedRoots...),
				RejectSymlink: ng.rejectSymlink,
				RowOpIDs:      opIDs,
				AppliedNodes:  appliedNodes,
				Status:        FileApplyNoOp,
			})
		}
	}

	attempt.FinishedAt = time.Now().UTC()
	batch.Attempts = append(batch.Attempts, attempt)
	refreshBatchSummary(batch)

	if len(applyErrs) > 0 {
		return batch, errors.Join(applyErrs...)
	}
	return batch, nil
}

// BuildRetryPlanForBatch extracts ONLY the exact failed (FilePath, RawName, Action, ManagedID)
// operations from batch's latest attempt, verifies current disk files and managed server versions,
// and builds a fresh FrozenPreviewPlan bound to batch.
//
// If any file in the latest attempt is in FileApplyReplacedUnverified state, BuildRetryPlanForBatch
// refuses to construct an automatic retry plan until the user verifies disk content.
func BuildRetryPlanForBatch(
	homeDir string,
	projectRoot string,
	managed map[string]ManagedServer,
	batch *ApplyBatch,
	prevPlan *FrozenPreviewPlan,
) (*FrozenPreviewPlan, error) {
	if batch == nil || len(batch.Attempts) == 0 {
		return nil, fmt.Errorf("apply batch has no attempts to retry")
	}
	latest := batch.Attempts[len(batch.Attempts)-1]

	// Build optional lookup from prevPlan for fallback metadata (e.g. promotion confirmation).
	prevByOpID := map[string]PreviewRow{}
	if prevPlan != nil {
		for _, r := range prevPlan.Rows {
			if r.OpID != "" {
				prevByOpID[r.OpID] = r
			}
		}
	}

	var stagedOps []StagedOp
	for _, f := range latest.Files {
		if f.Status == FileApplyReplacedUnverified {
			return nil, fmt.Errorf("file %s is in replaced_unverified state; verify disk content before retrying or rolling back", f.FilePath)
		}
		if f.Status != FileApplyFailed {
			continue
		}
		if len(f.AppliedNodes) > 0 {
			for _, node := range f.AppliedNodes {
				op := StagedOp{
					ID:                             node.OpID,
					Action:                         node.Action,
					ManagedID:                      node.ManagedID,
					ManagedRev:                     node.ManagedRev,
					TargetID:                       node.TargetID,
					FilePath:                       node.FilePath,
					RawName:                        node.RawName,
					AllowOverwrite:                 node.AllowOverwrite,
					ExpectedTargetDigest:           node.ExpectedTargetDigest,
					ExpectedTargetCredentialDigest: node.ExpectedTargetCredentialDigest,
					ExpectedRawNodeDigest:          node.ExpectedRawNodeDigest,
				}
				if prevRow, ok := prevByOpID[node.OpID]; ok {
					if op.ManagedRev == 0 {
						op.ManagedRev = prevRow.ManagedRev
					}
					if prevRow.AllowOverwrite {
						op.AllowOverwrite = true
					}
					if op.ExpectedTargetDigest == "" {
						op.ExpectedTargetDigest = prevRow.ExpectedTargetDigest
					}
					if op.ExpectedTargetCredentialDigest == "" {
						op.ExpectedTargetCredentialDigest = prevRow.ExpectedTargetCredentialDigest
					}
					if op.ExpectedRawNodeDigest == "" {
						op.ExpectedRawNodeDigest = prevRow.ExpectedRawNodeDigest
					}
					if prevRow.PromoteConfirmed {
						op.PromoteConfirmed = true
						op.PromoteConfirmRev = prevRow.ManagedRev
						op.PromoteConfirmTgt = prevRow.TargetID
					}
				}
				if op.Action == ActionUpsert && strings.TrimSpace(op.ExpectedTargetDigest) == "" {
					// Never carry an overwrite decision when no existing target digest was confirmed.
					op.AllowOverwrite = false
				}
				stagedOps = append(stagedOps, op)
			}
			continue
		}
		// Fallback when AppliedNodes was not populated (e.g., deserialized older batch).
		ids := f.FailedOpIDs
		if len(ids) == 0 {
			ids = f.RowOpIDs
		}
		for _, opID := range ids {
			prevRow, ok := prevByOpID[opID]
			if !ok {
				continue
			}
			op := StagedOp{
				ID:                             prevRow.OpID,
				Action:                         prevRow.Action,
				ManagedID:                      prevRow.ManagedID,
				ManagedRev:                     prevRow.ManagedRev,
				TargetID:                       prevRow.TargetID,
				FilePath:                       prevRow.FilePath,
				RawName:                        prevRow.RawName,
				AllowOverwrite:                 prevRow.AllowOverwrite,
				ExpectedTargetDigest:           prevRow.ExpectedTargetDigest,
				ExpectedTargetCredentialDigest: prevRow.ExpectedTargetCredentialDigest,
				ExpectedRawNodeDigest:          prevRow.ExpectedRawNodeDigest,
			}
			if op.Action == ActionUpsert && strings.TrimSpace(op.ExpectedTargetDigest) == "" {
				op.AllowOverwrite = false
			}
			if prevRow.PromoteConfirmed {
				op.PromoteConfirmed = true
				op.PromoteConfirmRev = prevRow.ManagedRev
				op.PromoteConfirmTgt = prevRow.TargetID
			}
			stagedOps = append(stagedOps, op)
		}
	}

	if len(stagedOps) == 0 {
		return nil, fmt.Errorf("batch %s latest attempt has no failed operations to retry", batch.BatchID)
	}

	retryPlan, err := buildFrozenPreviewPlan(homeDir, projectRoot, managed, stagedOps, true)
	if err != nil {
		return nil, err
	}
	retryPlan.RetryOfBatchID = batch.BatchID
	return retryPlan, nil
}

type retryNodeKey struct {
	filePath string
	rawName  string
	action   OpAction
}

func validateRetryRowsAgainstBatch(plan *FrozenPreviewPlan, batch *ApplyBatch, candidateRows []PreviewRow, satisfiedNoOpRows []PreviewRow) error {
	if plan != nil && strings.TrimSpace(plan.RetryOfBatchID) != "" && strings.TrimSpace(plan.RetryOfBatchID) != batch.BatchID {
		return fmt.Errorf("retry plan is bound to batch %s, cannot apply against batch %s", plan.RetryOfBatchID, batch.BatchID)
	}
	if len(batch.Attempts) == 0 {
		return fmt.Errorf("existing batch %s has no prior attempts to retry", batch.BatchID)
	}
	allRows := make([]PreviewRow, 0, len(candidateRows)+len(satisfiedNoOpRows))
	allRows = append(allRows, candidateRows...)
	allRows = append(allRows, satisfiedNoOpRows...)
	if len(allRows) == 0 {
		return fmt.Errorf("retry plan contains no ready or satisfied write/remove operations for batch %s", batch.BatchID)
	}

	// Compute currently unresolved failed nodes & any replaced_unverified files across batch history.
	unverifiedFiles := map[string]bool{}
	failedByFile := map[string]map[retryNodeKey]AppliedNodeRef{}

	for _, att := range batch.Attempts {
		for _, f := range att.Files {
			fp := canonicalRetryPath(f.FilePath)
			switch f.Status {
			case FileApplySucceeded, FileApplyNoOp:
				delete(failedByFile, fp)
				delete(unverifiedFiles, fp)
			case FileApplyReplacedUnverified:
				unverifiedFiles[fp] = true
				delete(failedByFile, fp)
			case FileApplyFailed:
				m := map[retryNodeKey]AppliedNodeRef{}
				for _, n := range f.AppliedNodes {
					k := retryNodeKey{
						filePath: canonicalRetryPath(n.FilePath),
						rawName:  n.RawName,
						action:   n.Action,
					}
					if k.filePath == "" {
						k.filePath = fp
					}
					m[k] = n
				}
				failedByFile[fp] = m
			}
		}
	}

	for _, row := range allRows {
		fp := canonicalRetryPath(row.FilePath)
		if unverifiedFiles[fp] {
			return fmt.Errorf("file %s in batch %s is in replaced_unverified state; verify disk content before retrying", row.FilePath, batch.BatchID)
		}
	}

	totalFailed := 0
	for _, m := range failedByFile {
		totalFailed += len(m)
	}
	if totalFailed == 0 {
		return fmt.Errorf("existing batch %s has no retryable failed operations", batch.BatchID)
	}

	for _, row := range allRows {
		fp := canonicalRetryPath(row.FilePath)
		fileFailed, ok := failedByFile[fp]
		if !ok {
			return fmt.Errorf("retry plan targets file %s which did not fail in batch %s", row.FilePath, batch.BatchID)
		}
		k := retryNodeKey{
			filePath: fp,
			rawName:  row.RawName,
			action:   row.Action,
		}
		origNode, matched := fileFailed[k]
		if !matched {
			return fmt.Errorf("retry plan targets (%s, %s, %s) which did not fail in batch %s", row.FilePath, row.RawName, row.Action, batch.BatchID)
		}
		if origNode.ManagedID != "" && row.ManagedID != "" && origNode.ManagedID != row.ManagedID {
			return fmt.Errorf("retry plan managed server %q does not match failed server %q in batch %s", row.ManagedID, origNode.ManagedID, batch.BatchID)
		}
		if row.Status == RowReady {
			if row.Action == ActionRemove {
				origRaw := strings.TrimSpace(origNode.ExpectedRawNodeDigest)
				rowRaw := strings.TrimSpace(row.ExpectedRawNodeDigest)
				if origRaw == "" || rowRaw == "" || origRaw != rowRaw {
					return fmt.Errorf("retry remove target (%s, %s) raw node content changed or could not be verified since batch %s confirmation; re-preview and confirm as a new plan", row.FilePath, row.RawName, batch.BatchID)
				}
			}
			if targetNodeContentChanged(origNode.ExpectedTargetDigest, origNode.ExpectedTargetCredentialDigest, row.ExpectedTargetDigest, row.ExpectedTargetCredentialDigest) {
				return fmt.Errorf("retry target (%s, %s) content changed since batch %s confirmation; re-preview and confirm as a new plan", row.FilePath, row.RawName, batch.BatchID)
			}
		}
	}
	return nil
}

func canonicalRetryPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	res, err := resolvePathWithSymlinks(filepath.Clean(trimmed))
	if err == nil && res != "" {
		return res
	}
	return filepath.Clean(trimmed)
}

func resolveRowAllowedRoots(plan *FrozenPreviewPlan, row PreviewRow) []string {
	if len(row.AllowedRoots) > 0 {
		return row.AllowedRoots
	}
	if plan != nil {
		if roots, ok := plan.FileAllowedRoots[row.FilePath]; ok && len(roots) > 0 {
			return roots
		}
		if row.TargetID == TargetClaudeProject {
			if strings.TrimSpace(plan.ProjectRoot) != "" {
				return []string{filepath.Clean(plan.ProjectRoot)}
			}
		} else if strings.TrimSpace(plan.HomeDir) != "" {
			return []string{filepath.Clean(plan.HomeDir)}
		}
	}
	return nil
}

func nodeRefFromPreviewRow(plan *FrozenPreviewPlan, row PreviewRow) AppliedNodeRef {
	clientID := row.ClientID
	scope := row.Scope
	if (clientID == "" || scope == "") && plan != nil {
		if meta, ok := LookupTarget(row.TargetID, plan.HomeDir, plan.ProjectRoot); ok {
			if clientID == "" {
				clientID = meta.ClientID
			}
			if scope == "" {
				scope = meta.Scope
			}
		}
	}
	return AppliedNodeRef{
		OpID:                           row.OpID,
		ManagedID:                      row.ManagedID,
		ManagedRev:                     row.ManagedRev,
		TargetID:                       row.TargetID,
		ClientID:                       clientID,
		Scope:                          scope,
		FilePath:                       row.FilePath,
		RawName:                        row.RawName,
		Action:                         row.Action,
		AllowOverwrite:                 row.AllowOverwrite,
		ExpectedTargetDigest:           row.ExpectedTargetDigest,
		ExpectedTargetCredentialDigest: row.ExpectedTargetCredentialDigest,
		ExpectedRawNodeDigest:          row.ExpectedRawNodeDigest,
	}
}

func mergeUniqueStrings(dst []string, src []string) []string {
	seen := make(map[string]bool, len(dst))
	for _, s := range dst {
		seen[s] = true
	}
	for _, s := range src {
		if strings.TrimSpace(s) == "" || seen[s] {
			continue
		}
		seen[s] = true
		dst = append(dst, s)
	}
	return dst
}

func refreshBatchSummary(batch *ApplyBatch) {
	if batch == nil {
		return
	}
	failedByFile := map[string][]string{}
	succeededNodeSeen := map[retryNodeKey]bool{}
	var succeededNodes []AppliedNodeRef

	for _, att := range batch.Attempts {
		for _, f := range att.Files {
			fp := canonicalRetryPath(f.FilePath)
			switch f.Status {
			case FileApplySucceeded:
				delete(failedByFile, fp)
				for _, n := range f.AppliedNodes {
					k := retryNodeKey{filePath: canonicalRetryPath(n.FilePath), rawName: n.RawName, action: n.Action}
					if !succeededNodeSeen[k] {
						succeededNodeSeen[k] = true
						succeededNodes = append(succeededNodes, n)
					}
				}
			case FileApplyNoOp:
				delete(failedByFile, fp)
			case FileApplyFailed, FileApplyReplacedUnverified:
				ids := append([]string(nil), f.FailedOpIDs...)
				if len(ids) == 0 {
					ids = append([]string(nil), f.RowOpIDs...)
				}
				failedByFile[fp] = ids
			}
		}
	}

	var failedFiles []string
	for fp := range failedByFile {
		failedFiles = append(failedFiles, fp)
	}
	sort.Strings(failedFiles)
	var failedOps []string
	for _, fp := range failedFiles {
		failedOps = append(failedOps, failedByFile[fp]...)
	}
	batch.FailedOpIDs = failedOps
	batch.AppliedNodes = succeededNodes
}

// RollbackBatch performs conditional per-file rollback across ALL attempts in batch.
//
// For every file that succeeded in any attempt of the batch:
//   - It checks whether the current disk file's SHA-256 still equals the batch's last
//     written SHA256After. If externally modified, the file is SKIPPED (external edits
//     are never overwritten and the backup is kept intact).
//   - If the file did not exist before the batch (!ExistedBefore), the newly created
//     file is deleted.
//   - Otherwise, the earliest pre-batch backup snapshot is verified and atomically restored.
//
// RollbackBatch touches ONLY configuration files and never modifies runtime state.
func RollbackBatch(batch *ApplyBatch) (*RollbackReport, error) {
	if batch == nil {
		return nil, fmt.Errorf("apply batch is nil")
	}

	type fileLineage struct {
		filePath      string
		allowedRoots  []string
		rejectSymlink bool
		existedBefore bool
		backupPath    string
		sha256Before  string
		permBefore    os.FileMode
		sha256After   string
		appliedNodes  []AppliedNodeRef
	}
	lineages := map[string]*fileLineage{}
	var order []string

	for _, att := range batch.Attempts {
		for _, f := range att.Files {
			expectedAfter := ""
			switch f.Status {
			case FileApplySucceeded:
				expectedAfter = f.SHA256After
			case FileApplyReplacedUnverified:
				// Only allow conditional rollback if we know the exact candidate hash written before read-back failed.
				if f.CandidateSHA256 == "" {
					continue
				}
				expectedAfter = f.CandidateSHA256
			default:
				continue
			}
			lin, exists := lineages[f.FilePath]
			if !exists {
				lin = &fileLineage{
					filePath:      f.FilePath,
					allowedRoots:  append([]string(nil), f.AllowedRoots...),
					rejectSymlink: f.RejectSymlink,
					existedBefore: f.ExistedBefore,
					backupPath:    f.BackupPath,
					sha256Before:  f.SHA256Before,
					permBefore:    f.PermBefore,
					sha256After:   expectedAfter,
					appliedNodes:  append([]AppliedNodeRef(nil), f.AppliedNodes...),
				}
				for _, tid := range f.TargetIDs {
					if tid == TargetClaudeProject {
						lin.rejectSymlink = true
					}
				}
				lineages[f.FilePath] = lin
				order = append(order, f.FilePath)
			} else {
				// Preserve earliest pre-batch backup/existence, advance latest written SHA-256.
				lin.sha256After = expectedAfter
				lin.allowedRoots = mergeUniqueStrings(lin.allowedRoots, f.AllowedRoots)
				if f.RejectSymlink {
					lin.rejectSymlink = true
				}
				lin.appliedNodes = append(lin.appliedNodes, f.AppliedNodes...)
			}
		}
	}
	sort.Strings(order)

	report := &RollbackReport{
		BatchID: batch.BatchID,
		Files:   make([]RollbackFileResult, 0, len(order)),
	}

	var errs []error
	for _, fp := range order {
		lin := lineages[fp]
		res, err := rollbackOneFile(
			lin.filePath,
			lin.allowedRoots,
			lin.rejectSymlink,
			lin.existedBefore,
			lin.backupPath,
			lin.sha256Before,
			lin.sha256After,
			lin.permBefore,
			lin.appliedNodes,
		)
		report.Files = append(report.Files, res)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", fp, err))
		}
	}

	if len(errs) > 0 {
		return report, errors.Join(errs...)
	}
	return report, nil
}

func rollbackOneFile(
	filePath string,
	allowedRoots []string,
	rejectSymlink bool,
	existedBefore bool,
	backupPath string,
	sha256Before string,
	sha256After string,
	permBefore os.FileMode,
	appliedNodes []AppliedNodeRef,
) (RollbackFileResult, error) {
	if rejectSymlink {
		if err := rejectIfSymlink(filePath); err != nil {
			return RollbackFileResult{
				FilePath:     filePath,
				Status:       RollbackFailed,
				Reason:       err.Error(),
				AppliedNodes: appliedNodes,
			}, err
		}
	}
	resolved, err := ValidateConfigPath(filePath, allowedRoots...)
	if err != nil {
		return RollbackFileResult{
			FilePath:     filePath,
			Status:       RollbackFailed,
			Reason:       err.Error(),
			AppliedNodes: appliedNodes,
		}, err
	}
	unlock := lockFilePath(resolved)
	defer unlock()

	if rejectSymlink {
		if err := rejectIfSymlink(filePath); err != nil {
			return RollbackFileResult{
				FilePath:     filePath,
				Status:       RollbackFailed,
				Reason:       err.Error(),
				AppliedNodes: appliedNodes,
			}, err
		}
	}

	cur, err := ReadFileVersion(resolved)
	if err != nil {
		return RollbackFileResult{
			FilePath:     resolved,
			Status:       RollbackFailed,
			Reason:       err.Error(),
			AppliedNodes: appliedNodes,
		}, err
	}

	// Conditional guard: NEVER overwrite or delete a file modified externally after apply.
	if !cur.Exists || cur.SHA256 != sha256After {
		return RollbackFileResult{
			FilePath:     resolved,
			Status:       RollbackSkippedChanged,
			Reason:       "file was modified or removed externally since apply; skipped to protect external changes",
			AppliedNodes: appliedNodes,
		}, nil
	}

	// File was newly created by this batch -> remove it.
	if !existedBefore {
		if err := os.Remove(resolved); err != nil && !os.IsNotExist(err) {
			return RollbackFileResult{
				FilePath:     resolved,
				Status:       RollbackFailed,
				Reason:       fmt.Sprintf("remove newly created file: %v", err),
				AppliedNodes: appliedNodes,
			}, err
		}
		return RollbackFileResult{
			FilePath:     resolved,
			Status:       RollbackDeletedNewFile,
			AppliedNodes: appliedNodes,
		}, nil
	}

	// File existed before -> verify backup integrity and restore atomically.
	if strings.TrimSpace(backupPath) == "" {
		return RollbackFileResult{
			FilePath:     resolved,
			Status:       RollbackSkippedMissing,
			Reason:       "no backup path recorded",
			AppliedNodes: appliedNodes,
		}, nil
	}
	backupData, err := os.ReadFile(backupPath)
	if err != nil {
		if os.IsNotExist(err) {
			return RollbackFileResult{
				FilePath:     resolved,
				Status:       RollbackSkippedMissing,
				Reason:       "backup file is missing",
				AppliedNodes: appliedNodes,
			}, nil
		}
		return RollbackFileResult{
			FilePath:     resolved,
			Status:       RollbackFailed,
			Reason:       fmt.Sprintf("read backup file: %v", err),
			AppliedNodes: appliedNodes,
		}, err
	}
	if sha256Before != "" && sha256Hex(backupData) != sha256Before {
		err := fmt.Errorf("%w: backup SHA-256 mismatch", ErrVerificationFailed)
		return RollbackFileResult{
			FilePath:     resolved,
			Status:       RollbackFailed,
			Reason:       err.Error(),
			AppliedNodes: appliedNodes,
		}, err
	}

	restorePerm := permBefore
	if restorePerm == 0 {
		restorePerm = cur.Perm
	}
	afterRestore, err := atomicWriteVerified(resolved, backupData, restorePerm, &cur, nil)
	if err != nil {
		return RollbackFileResult{
			FilePath:     resolved,
			Status:       RollbackFailed,
			Reason:       err.Error(),
			AppliedNodes: appliedNodes,
		}, err
	}
	if restorePerm != 0 && afterRestore.Perm != restorePerm {
		_ = os.Chmod(resolved, restorePerm)
	}
	return RollbackFileResult{
		FilePath:     resolved,
		Status:       RollbackRestored,
		AppliedNodes: appliedNodes,
	}, nil
}
