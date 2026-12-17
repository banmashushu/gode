package ui

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/mcpconfig"
	"gode/internal/theme"
)

type extMCPWorkspaceBatchState struct {
	createSeq       uint64 // I1: monotonic apply-batch creation order (A1=1, A2=2), never bumped by Retry/Rollback
	eventSeq        uint64 // F2/I1: monotonic per-batch mutation order (Apply, Retry, Rollback)
	lastBatch       *mcpconfig.ApplyBatch
	lastBatchPlan   *mcpconfig.FrozenPreviewPlan
	lastApplyErr    string
	lastRollback    *mcpconfig.RollbackReport
	lastRollbackErr string
	retryReviewPlan *mcpconfig.FrozenPreviewPlan
}

type externalMCPSettingsUI struct {
	// Navigation & filtering
	activeTab         string // "hub" (default) | "local"
	localFilter       string // "all" | target ID string
	focusedServerName string // highlighted when opened via openExternalMCPSettingsForSource
	focusedConfigPath string // optional exact config file path for source-aware deep-links (P2-2)
	focusedScope      string // optional exact scope ("user"|"project"|"local") for source-aware deep-links (P2-2)

	// Workspace & async job guards (P1-3, P1-7, R2, R3, G2, D1)
	workspaceGen        uint64
	discoverSeq         uint64
	discoveryCommitSeq  uint64 // G2: discoverSeq of the latest committed discovery result
	standaloneScanSeq   uint64 // D1: independent sequence for standalone discovery button state
	inFlightScanDiscSeq uint64 // D1: discoverSeq of currently running standalone scan
	opSeq               uint64
	managedCatalogVer   uint64 // global monotonic catalog version from config package (R3)
	managedCatalogRev   uint64 // local catalog mutation revision (R2)
	stagedOpsRev        uint64 // local stagedOps / skippedConflicts mutation revision (R2)
	discovering         bool
	busy                bool
	busyLabel           string

	// Cached read-only local discovery (pure static file parse, zero subprocesses)
	discoveryLoaded      bool
	discoveryHome        string
	discoveryRoot        string
	discoveredNodes      []mcpconfig.DiscoveredNode
	discoveryErrors      []string
	targetResolvedPaths  map[mcpconfig.TargetID]string
	discoveryRefreshedAt time.Time

	// Inline Add / Edit Managed MCP Form
	formOpen         bool
	formSessionSeq   uint64 // F3: incremented on open/edit/close/workspace switch to fence async save callbacks
	editingID        string
	editingRev       int64 // P1-6: verified against live record before saving
	draftName        string
	draftTransport   mcpconfig.Transport
	draftAuthMode    mcpconfig.AuthMode
	draftURL         string
	draftHeadersText string
	draftCommand     string
	draftArgsText    string
	draftEnvText     string
	draftOriginLabel string
	draftProvenance  *mcpconfig.Provenance
	formBanner       string
	formError        string

	// Copy-to-Managed confirmation (explicit confirmation for project/local STDIO)
	pendingCopyNode *mcpconfig.DiscoveredNode

	// Staged distribution ops & conflict skips
	stagedOps        []mcpconfig.StagedOp
	skippedConflicts map[string]bool // conflictKey(managedID, targetID) -> skipped

	// Frozen Diff Preview & Apply (R2 provenance bound)
	previewOpen             bool
	frozenPlan              *mcpconfig.FrozenPreviewPlan
	frozenPlanHomeDir       string
	frozenPlanWorkspaceRoot string
	frozenPlanCatalogRev    uint64
	frozenPlanStagedRev     uint64
	previewSnippetExp       map[string]bool // opID -> expanded snippet
	previewNotice           string
	previewError            string

	// Last apply batch, retry re-confirmation review & per-workspace batch history (R1, R2, F2, H1, I1)
	lastBatch            *mcpconfig.ApplyBatch
	lastBatchPlan        *mcpconfig.FrozenPreviewPlan // P0-6: bound plan for BuildRetryPlanForBatch
	lastApplyErr         string
	lastRollback         *mcpconfig.RollbackReport
	lastRollbackErr      string
	retryReviewPlan      *mcpconfig.FrozenPreviewPlan // R1: blocked retry diff shown for explicit re-confirmation
	batchCreateSeq       uint64                       // I1: monotonic creation sequence for distinct Apply batches
	batchEventSeq        uint64                       // I1: monotonic mutation sequence for Apply/Retry/Rollback events
	activeBatchCreateSeq uint64                       // I1: createSeq of currently displayed workspace batch
	activeBatchEventSeq  uint64                       // I1: eventSeq of currently displayed workspace batch
	activeBatchRoot      string
	batchesByRoot        map[string]*extMCPWorkspaceBatchState
	batchesByID          map[string]*extMCPWorkspaceBatchState // H1: independent archive per BatchID so batches/plans/reports never mix
	inFlightBatchOps     map[string]bool                       // J1: serialized per-BatchID Retry/Rollback guard surviving workspace switches

	// Feedback & test seams
	statusMsg               string
	statusErr               string
	backupDirOverride       string
	cliProbeCount           int
	testCLIProbeHook        func(force bool)
	testBeforeDiskWriteHook func() // optional deterministic synchronization seam for I2 pre-write interleaving tests
}

type extMCPCellStatus int

const (
	extCellUnavailable extMCPCellStatus = iota
	extCellUnsupportedTransport
	extCellUnconfigured
	extCellSynced
	extCellConflict
	extCellStagedUpsert
	extCellStagedRemove
	extCellStagedPull
)

// orderedExternalMCPTargets returns the 5 supported physical distribution targets in UI order.
func orderedExternalMCPTargets(homeDir, projectRoot string) []mcpconfig.TargetMeta {
	all := mcpconfig.AllTargets(homeDir, projectRoot)
	byID := make(map[mcpconfig.TargetID]mcpconfig.TargetMeta, len(all))
	for _, m := range all {
		byID[m.ID] = m
	}
	order := []mcpconfig.TargetID{
		mcpconfig.TargetClaudeUser,
		mcpconfig.TargetCodexUser,
		mcpconfig.TargetCursorUser,
		mcpconfig.TargetAntigravityUser,
		mcpconfig.TargetClaudeProject,
	}
	out := make([]mcpconfig.TargetMeta, 0, len(order))
	for _, id := range order {
		if m, ok := byID[id]; ok {
			out = append(out, m)
		}
	}
	return out
}

func (a *App) externalMCPHomeDir() string {
	return a.mcpHomeDirOverride
}

func (a *App) externalMCPProjectRoot() string {
	return a.activeProjectRoot()
}

// hasExternalMCPAsyncDispatcher reports whether async UI dispatch (live window or
// testPostUIHook) is available so slow disk/subprocess work runs off the UI thread.
func (a *App) hasExternalMCPAsyncDispatcher() bool {
	if a.winClosed.Load() {
		return false
	}
	a.winMu.RLock()
	has := a.win != nil || a.testPostUIHook != nil
	a.winMu.RUnlock()
	return has
}

func (a *App) hasLiveExternalMCPWindow() bool {
	if a.winClosed.Load() {
		return false
	}
	a.winMu.RLock()
	live := a.win != nil
	a.winMu.RUnlock()
	return live
}

func (a *App) isBatchOpInFlight(batchID string) bool {
	return batchID != "" && a.extMCP.inFlightBatchOps[batchID]
}

func (a *App) setBatchOpInFlight(batchID string, active bool) {
	if batchID == "" {
		return
	}
	if active {
		if a.extMCP.inFlightBatchOps == nil {
			a.extMCP.inFlightBatchOps = map[string]bool{}
		}
		a.extMCP.inFlightBatchOps[batchID] = true
		return
	}
	delete(a.extMCP.inFlightBatchOps, batchID)
}

func (a *App) latestBatchSnapshotForID(batchID string) (*mcpconfig.ApplyBatch, *mcpconfig.FrozenPreviewPlan) {
	b := a.extMCP.lastBatch
	plan := a.extMCP.lastBatchPlan
	if batchID != "" {
		if st := a.extMCP.batchesByID[batchID]; st != nil && st.lastBatch != nil {
			if b == nil || b.BatchID != batchID || st.eventSeq > a.extMCP.activeBatchEventSeq {
				b = st.lastBatch
				if st.lastBatchPlan != nil {
					plan = st.lastBatchPlan
				}
			}
		}
	}
	return b, plan
}

func (a *App) triggerSettingsCLIProbe(force bool) {
	a.extMCP.cliProbeCount++
	if a.extMCP.testCLIProbeHook != nil {
		a.extMCP.testCLIProbeHook(force)
		return
	}
	a.probeLocalCLIsAsync(force)
}

func cleanExtMCPPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	clean := filepath.Clean(trimmed)
	if eval, err := filepath.EvalSymlinks(clean); err == nil && eval != "" {
		return filepath.Clean(eval)
	}
	return clean
}

func workspaceBatchKey(projectRoot string) string {
	return cleanExtMCPPath(projectRoot)
}

func (a *App) clearExternalMCPFrozenPreview() {
	a.extMCP.frozenPlan = nil
	a.extMCP.frozenPlanHomeDir = ""
	a.extMCP.frozenPlanWorkspaceRoot = ""
	a.extMCP.frozenPlanCatalogRev = 0
	a.extMCP.frozenPlanStagedRev = 0
	a.extMCP.previewOpen = false
	a.extMCP.previewNotice = ""
	a.extMCP.previewError = ""
}

func (a *App) nextExternalMCPBatchCreateSeq() (uint64, uint64) {
	a.extMCP.batchCreateSeq++
	a.extMCP.batchEventSeq++
	return a.extMCP.batchCreateSeq, a.extMCP.batchEventSeq
}

func (a *App) nextExternalMCPBatchEventSeq() uint64 {
	a.extMCP.batchEventSeq++
	return a.extMCP.batchEventSeq
}

func (a *App) batchCreateSeqForID(batchID string, fallback uint64) uint64 {
	if batchID != "" {
		if st := a.extMCP.batchesByID[batchID]; st != nil && st.createSeq > 0 {
			return st.createSeq
		}
	}
	if fallback > 0 {
		return fallback
	}
	return a.extMCP.activeBatchCreateSeq
}

// batchStateNewerOrEqual orders workspace batches primarily by Apply creation order
// (createSeq: A2 > A1) and within the same batch by eventSeq (I1), so an older batch's
// Retry or Rollback can never block a newer Apply batch from becoming rollbackable!
func batchStateNewerOrEqual(candidate, existing *extMCPWorkspaceBatchState) bool {
	if existing == nil {
		return true
	}
	if candidate.createSeq != existing.createSeq {
		return candidate.createSeq > existing.createSeq
	}
	return candidate.eventSeq >= existing.eventSeq
}

func (a *App) snapshotCurrentBatchState() *extMCPWorkspaceBatchState {
	if a.extMCP.lastBatch == nil && a.extMCP.lastRollback == nil && a.extMCP.retryReviewPlan == nil {
		return nil
	}
	return &extMCPWorkspaceBatchState{
		createSeq:       a.extMCP.activeBatchCreateSeq,
		eventSeq:        a.extMCP.activeBatchEventSeq,
		lastBatch:       a.extMCP.lastBatch,
		lastBatchPlan:   a.extMCP.lastBatchPlan,
		lastApplyErr:    a.extMCP.lastApplyErr,
		lastRollback:    a.extMCP.lastRollback,
		lastRollbackErr: a.extMCP.lastRollbackErr,
		retryReviewPlan: a.extMCP.retryReviewPlan,
	}
}

func (a *App) storeBatchByID(st *extMCPWorkspaceBatchState) {
	if st == nil || st.lastBatch == nil || st.lastBatch.BatchID == "" {
		return
	}
	if a.extMCP.batchesByID == nil {
		a.extMCP.batchesByID = map[string]*extMCPWorkspaceBatchState{}
	}
	if existing := a.extMCP.batchesByID[st.lastBatch.BatchID]; existing != nil && existing.eventSeq > st.eventSeq {
		return
	}
	cp := *st
	a.extMCP.batchesByID[st.lastBatch.BatchID] = &cp
}

func (a *App) storeWorkspaceBatchState(root string, st *extMCPWorkspaceBatchState) bool {
	if st == nil {
		return false
	}
	a.storeBatchByID(st)
	key := workspaceBatchKey(root)
	if a.extMCP.batchesByRoot == nil {
		a.extMCP.batchesByRoot = map[string]*extMCPWorkspaceBatchState{}
	}
	// F2 & I1: Never allow an older Apply batch (lower createSeq) or older event on the
	// same batch to overwrite a newer archived workspace batch.
	if existing := a.extMCP.batchesByRoot[key]; existing != nil && !batchStateNewerOrEqual(st, existing) {
		return false
	}
	cp := *st
	a.extMCP.batchesByRoot[key] = &cp
	return true
}

func (a *App) applyWorkspaceBatchState(st *extMCPWorkspaceBatchState, rootKey string) {
	a.extMCP.activeBatchRoot = rootKey
	if st == nil {
		a.extMCP.activeBatchCreateSeq = 0
		a.extMCP.activeBatchEventSeq = 0
		a.extMCP.lastBatch = nil
		a.extMCP.lastBatchPlan = nil
		a.extMCP.lastApplyErr = ""
		a.extMCP.lastRollback = nil
		a.extMCP.lastRollbackErr = ""
		a.extMCP.retryReviewPlan = nil
		return
	}
	a.extMCP.activeBatchCreateSeq = st.createSeq
	a.extMCP.activeBatchEventSeq = st.eventSeq
	a.extMCP.lastBatch = st.lastBatch
	a.extMCP.lastBatchPlan = st.lastBatchPlan
	a.extMCP.lastApplyErr = st.lastApplyErr
	a.extMCP.lastRollback = st.lastRollback
	a.extMCP.lastRollbackErr = st.lastRollbackErr
	a.extMCP.retryReviewPlan = st.retryReviewPlan
}

// syncWorkspaceBatchIfCurrent updates the visible batch view whenever a background
// apply/retry/rollback finishes for a root that is currently active (e.g. A -> B -> A
// before A2 completes, F2, I1), preventing stale A1 (or an A1 rollback) from hiding A2.
// Returns true iff st was accepted into the archive as the latest batch for root.
func (a *App) syncWorkspaceBatchIfCurrent(root string, st *extMCPWorkspaceBatchState) bool {
	if st == nil {
		return false
	}
	key := workspaceBatchKey(root)
	accepted := a.storeWorkspaceBatchState(key, st)
	if workspaceBatchKey(a.externalMCPProjectRoot()) == key {
		latest := a.extMCP.batchesByRoot[key]
		cur := a.snapshotCurrentBatchState()
		if latest != nil && batchStateNewerOrEqual(latest, cur) {
			a.applyWorkspaceBatchState(latest, key)
		}
	}
	return accepted
}

// externalMCPBatchForWorkspace returns the recorded apply batch and originating plan
// for projectRoot, preserving completed batches across workspace switches (R2).
func (a *App) externalMCPBatchForWorkspace(projectRoot string) (*mcpconfig.ApplyBatch, *mcpconfig.FrozenPreviewPlan) {
	key := workspaceBatchKey(projectRoot)
	curKey := workspaceBatchKey(a.externalMCPProjectRoot())
	if key == curKey && a.extMCP.lastBatch != nil {
		return a.extMCP.lastBatch, a.extMCP.lastBatchPlan
	}
	if st := a.extMCP.batchesByRoot[key]; st != nil {
		return st.lastBatch, st.lastBatchPlan
	}
	return nil, nil
}

// openExternalMCPSettingsForServer opens Settings -> AI & MCP and focuses serverName.
func (a *App) openExternalMCPSettingsForServer(serverName string) {
	a.openExternalMCPSettingsForSource(serverName, "", "")
}

// openExternalMCPSettingsForSource opens Settings -> AI & MCP, closes any AI popover,
// and focuses the exact server source when configPath/scope are provided (P2-2).
// When only serverName is provided, opens the matching managed server edit form on Hub
// if present, or switches to Read-Only Local Discovery otherwise.
func (a *App) openExternalMCPSettingsForSource(serverName, configPath, scope string) {
	a.ai.popover = ""
	target := strings.TrimSpace(serverName)
	wantPath := cleanExtMCPPath(configPath)
	wantScope := strings.ToLower(strings.TrimSpace(scope))
	a.extMCP.focusedServerName = target
	a.extMCP.focusedConfigPath = wantPath
	a.extMCP.focusedScope = wantScope

	// Open Settings -> AI & MCP without calling openSettings first so we can select
	// the right tab before triggering a single async discovery pass.
	a.ai.projectRulesRoot = ""
	a.settingsPage = "mcp"
	a.settingsOpen = true
	a.editingActionID = ""
	a.lspExcludeSynced = false

	if target != "" {
		// P2-2: When an explicit physical source (configPath/scope) was carried from a
		// runtime error or popover row, open Read-Only Local Discovery focused on that
		// exact source so same-name servers across scopes/endpoints are never confused.
		if wantPath != "" || wantScope != "" {
			a.extMCP.activeTab = "local"
			a.extMCP.localFilter = "all"
			a.extMCP.formSessionSeq++
			a.extMCP.formOpen = false
			a.refreshExternalMCPDiscoveryAsync()
			return
		}
		if matched := a.findManagedMCPByName(target); matched != nil {
			a.extMCP.activeTab = "hub"
			a.openEditExternalMCPForm(*matched)
			a.refreshExternalMCPDiscoveryAsync()
			return
		}
		a.extMCP.activeTab = "local"
		a.extMCP.localFilter = "all"
		a.extMCP.formSessionSeq++
		a.extMCP.formOpen = false
		a.refreshExternalMCPDiscoveryAsync()
		return
	}

	if a.extMCP.activeTab == "" {
		a.extMCP.activeTab = "hub"
	}
	a.refreshExternalMCPDiscoveryAsync()
}

func (a *App) findManagedMCPByName(name string) *mcpconfig.ManagedServer {
	target := strings.TrimSpace(name)
	if target == "" {
		return nil
	}
	for i := range a.cfg.AI.ManagedMCPServers {
		if strings.TrimSpace(a.cfg.AI.ManagedMCPServers[i].Name) == target {
			cp := a.cfg.AI.ManagedMCPServers[i].Clone()
			return &cp
		}
	}
	for i := range a.cfg.AI.ManagedMCPServers {
		if strings.EqualFold(strings.TrimSpace(a.cfg.AI.ManagedMCPServers[i].Name), target) {
			cp := a.cfg.AI.ManagedMCPServers[i].Clone()
			return &cp
		}
	}
	return nil
}

func (a *App) discoveredNodeMatchesFocus(node mcpconfig.DiscoveredNode) bool {
	if a.extMCP.focusedServerName == "" {
		return false
	}
	if a.extMCP.focusedScope != "" && !strings.EqualFold(string(node.Scope), a.extMCP.focusedScope) {
		return false
	}
	if a.extMCP.focusedConfigPath != "" {
		if cleanExtMCPPath(node.ConfigPath) != a.extMCP.focusedConfigPath {
			return false
		}
	}
	rawName := strings.TrimSpace(node.RawName)
	if rawName == a.extMCP.focusedServerName {
		return true
	}
	if !strings.EqualFold(rawName, a.extMCP.focusedServerName) {
		return false
	}
	// P2-2: If an exact-case node exists under the same focus scope/path filter, do not
	// also highlight a case-only sibling key.
	for _, other := range a.extMCP.discoveredNodes {
		if strings.TrimSpace(other.RawName) != a.extMCP.focusedServerName {
			continue
		}
		if a.extMCP.focusedScope != "" && !strings.EqualFold(string(other.Scope), a.extMCP.focusedScope) {
			continue
		}
		if a.extMCP.focusedConfigPath != "" && cleanExtMCPPath(other.ConfigPath) != a.extMCP.focusedConfigPath {
			continue
		}
		return false
	}
	return true
}

// invalidateExternalMCPForWorkspaceSwitch increments the workspace generation, archives
// the departing workspace's batch history, clears stale project-scoped discovery caches,
// previews, promotion confirmations, and staged project ops, and restores any saved
// batch history belonging to the destination workspace (P1-7, R2).
func (a *App) invalidateExternalMCPForWorkspaceSwitch() {
	oldKey := a.extMCP.activeBatchRoot
	if oldKey == "" && a.extMCP.discoveryRoot != "" {
		oldKey = workspaceBatchKey(a.extMCP.discoveryRoot)
	}
	if oldKey == "" {
		oldKey = workspaceBatchKey(a.externalMCPProjectRoot())
	}
	if st := a.snapshotCurrentBatchState(); st != nil {
		a.storeWorkspaceBatchState(oldKey, st)
	}

	a.extMCP.workspaceGen++
	a.extMCP.discoverSeq++
	a.extMCP.standaloneScanSeq++
	a.extMCP.inFlightScanDiscSeq = 0
	a.extMCP.opSeq++
	a.extMCP.stagedOpsRev++
	a.extMCP.formSessionSeq++

	a.extMCP.discoveryLoaded = false
	a.extMCP.discovering = false
	a.extMCP.discoveryRoot = ""
	a.extMCP.discoveredNodes = nil
	a.extMCP.discoveryErrors = nil
	a.extMCP.targetResolvedPaths = nil
	a.extMCP.pendingCopyNode = nil
	a.extMCP.busy = false
	a.extMCP.busyLabel = ""

	a.clearExternalMCPFrozenPreview()
	a.extMCP.previewSnippetExp = nil

	// Drop all staged ops targeting project .mcp.json and reset stale promotion
	// confirmations on any remaining ops so nothing carries across workspaces.
	if len(a.extMCP.stagedOps) > 0 {
		kept := make([]mcpconfig.StagedOp, 0, len(a.extMCP.stagedOps))
		for _, op := range a.extMCP.stagedOps {
			if op.TargetID == mcpconfig.TargetClaudeProject {
				continue
			}
			op.PromoteConfirmed = false
			op.PromoteConfirmRev = 0
			op.PromoteConfirmTgt = ""
			kept = append(kept, op)
		}
		a.extMCP.stagedOps = kept
	}
	for k := range a.extMCP.skippedConflicts {
		if strings.HasSuffix(k, "|"+string(mcpconfig.TargetClaudeProject)) {
			delete(a.extMCP.skippedConflicts, k)
		}
	}

	newKey := workspaceBatchKey(a.externalMCPProjectRoot())
	if newKey != oldKey {
		if saved := a.extMCP.batchesByRoot[newKey]; saved != nil {
			a.applyWorkspaceBatchState(saved, newKey)
		} else {
			a.applyWorkspaceBatchState(nil, newKey)
		}
		return
	}
	if batchTouchesProjectScope(a.extMCP.lastBatch, a.extMCP.lastBatchPlan) {
		a.applyWorkspaceBatchState(nil, newKey)
	}
}

func batchTouchesProjectScope(batch *mcpconfig.ApplyBatch, plan *mcpconfig.FrozenPreviewPlan) bool {
	if plan != nil {
		for _, row := range plan.Rows {
			if row.TargetID == mcpconfig.TargetClaudeProject || row.Scope == mcpconfig.ScopeProject || row.RejectSymlink {
				return true
			}
		}
	}
	if batch != nil {
		for _, att := range batch.Attempts {
			for _, f := range att.Files {
				if f.RejectSymlink || strings.EqualFold(filepath.Base(f.FilePath), ".mcp.json") {
					return true
				}
				for _, tid := range f.TargetIDs {
					if tid == mcpconfig.TargetClaudeProject {
						return true
					}
				}
				for _, n := range f.AppliedNodes {
					if n.TargetID == mcpconfig.TargetClaudeProject || n.Scope == mcpconfig.ScopeProject {
						return true
					}
				}
			}
		}
	}
	return false
}

func cloneManagedServers(src []mcpconfig.ManagedServer) []mcpconfig.ManagedServer {
	if len(src) == 0 {
		return nil
	}
	out := make([]mcpconfig.ManagedServer, len(src))
	for i, s := range src {
		out[i] = s.Clone()
	}
	return out
}

func cloneApplyBatch(b *mcpconfig.ApplyBatch) *mcpconfig.ApplyBatch {
	if b == nil {
		return nil
	}
	cp := *b
	cp.FailedOpIDs = append([]string(nil), b.FailedOpIDs...)
	cp.AppliedNodes = append([]mcpconfig.AppliedNodeRef(nil), b.AppliedNodes...)
	if len(b.Attempts) > 0 {
		cp.Attempts = make([]mcpconfig.ApplyAttempt, len(b.Attempts))
		for i, att := range b.Attempts {
			attCopy := att
			if len(att.Files) > 0 {
				attCopy.Files = make([]mcpconfig.FileApplyRecord, len(att.Files))
				for j, f := range att.Files {
					fCopy := f
					fCopy.TargetIDs = append([]mcpconfig.TargetID(nil), f.TargetIDs...)
					fCopy.AllowedRoots = append([]string(nil), f.AllowedRoots...)
					fCopy.RowOpIDs = append([]string(nil), f.RowOpIDs...)
					fCopy.FailedOpIDs = append([]string(nil), f.FailedOpIDs...)
					fCopy.AppliedNodes = append([]mcpconfig.AppliedNodeRef(nil), f.AppliedNodes...)
					attCopy.Files[j] = fCopy
				}
			}
			cp.Attempts[i] = attCopy
		}
	}
	return &cp
}

func normalizeExtMCPSettingsPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return filepath.Clean(config.DefaultPath())
	}
	return filepath.Clean(trimmed)
}

// applyManagedMCPCatalogUpdate installs a newer managed MCP catalog snapshot
// monotonically by catalog version (R3). Stale/out-of-order broadcasts whose
// version <= a.extMCP.managedCatalogVer are silently ignored. When fromBroadcast
// is true, any staged ops targeting deleted or revision-changed servers and any
// active frozen preview are invalidated so old previews can never apply (R2).
func (a *App) applyManagedMCPCatalogUpdate(servers []mcpconfig.ManagedServer, version uint64, fromBroadcast bool) bool {
	if version > 0 && version <= a.extMCP.managedCatalogVer {
		return false
	}
	if version > a.extMCP.managedCatalogVer {
		a.extMCP.managedCatalogVer = version
	}
	a.extMCP.managedCatalogRev++
	a.cfg.AI.ManagedMCPServers = cloneManagedServers(servers)

	if fromBroadcast {
		byID := make(map[string]int64, len(a.cfg.AI.ManagedMCPServers))
		for _, srv := range a.cfg.AI.ManagedMCPServers {
			byID[srv.ID] = srv.ManagedRev
		}
		if len(a.extMCP.stagedOps) > 0 {
			kept := make([]mcpconfig.StagedOp, 0, len(a.extMCP.stagedOps))
			changed := false
			for _, op := range a.extMCP.stagedOps {
				rev, ok := byID[op.ManagedID]
				if !ok || (op.ManagedRev > 0 && rev != op.ManagedRev) {
					changed = true
					delete(a.extMCP.skippedConflicts, extMCPConflictKey(op.ManagedID, op.TargetID))
					continue
				}
				kept = append(kept, op)
			}
			if changed {
				a.extMCP.stagedOps = kept
				a.extMCP.stagedOpsRev++
			}
		}
		a.clearExternalMCPFrozenPreview()
	}
	return true
}

func (a *App) broadcastManagedMCPServers(servers []mcpconfig.ManagedServer, version uint64) {
	myCfg := normalizeExtMCPSettingsPath(a.cfgPath)
	for _, other := range snapshotWindowApps() {
		if other == nil || other == a {
			continue
		}
		if normalizeExtMCPSettingsPath(other.cfgPath) != myCfg {
			continue
		}
		target := other
		broadcast := cloneManagedServers(servers)
		ver := version
		target.postUI(func() {
			target.applyManagedMCPCatalogUpdate(broadcast, ver, true)
		})
	}
}

func cleanExtMCPHomeForCompare(homeDir string) string {
	trimmed := strings.TrimSpace(homeDir)
	if trimmed == "" {
		return ""
	}
	return cleanExtMCPPath(trimmed)
}

// collectMCPNotifyTargets snapshots all unique AI Managers and sibling UI windows
// sharing the same external client home directory so disk mutations invalidate
// runtime MCP state across EVERY affected window, not just the initiator (R7).
func (a *App) collectMCPNotifyTargets(homeDir string) ([]*ai.Manager, []*App) {
	wantHome := cleanExtMCPHomeForCompare(homeDir)
	seenMgr := make(map[*ai.Manager]bool)
	var mgrs []*ai.Manager
	var siblings []*App

	if a != nil && a.ai.mgr != nil {
		seenMgr[a.ai.mgr] = true
		mgrs = append(mgrs, a.ai.mgr)
	}
	for _, other := range snapshotWindowApps() {
		if other == nil {
			continue
		}
		if cleanExtMCPHomeForCompare(other.externalMCPHomeDir()) != wantHome {
			continue
		}
		if other.ai.mgr != nil && !seenMgr[other.ai.mgr] {
			seenMgr[other.ai.mgr] = true
			mgrs = append(mgrs, other.ai.mgr)
		}
		if other != a {
			siblings = append(siblings, other)
		}
	}
	return mgrs, siblings
}

func notifyMCPManagersChanged(mgrs []*ai.Manager, changes []ai.MCPConfigNodeChange) {
	if len(changes) == 0 {
		return
	}
	for _, mgr := range mgrs {
		if mgr != nil {
			mgr.NotifyMCPConfigNodesChanged(changes)
		}
	}
}

func sharedUserMCPChanges(changes []ai.MCPConfigNodeChange) []ai.MCPConfigNodeChange {
	if len(changes) == 0 {
		return nil
	}
	var out []ai.MCPConfigNodeChange
	for _, ch := range changes {
		sc := strings.ToLower(strings.TrimSpace(ch.Scope))
		if sc == string(mcpconfig.ScopeProject) || sc == string(mcpconfig.ScopeLocal) {
			continue
		}
		if strings.EqualFold(filepath.Base(strings.TrimSpace(ch.ConfigPath)), ".mcp.json") {
			continue
		}
		out = append(out, ch)
	}
	return out
}

// notifyRebuiltCurrentManagerIfNeeded delivers applicable node changes to a.ai.mgr
// whenever a mid-flight workspace switch (A -> B OR A -> B -> A) replaced a.ai.mgr
// after origMgrs was snapshotted at launch (H2, I2):
//   - Same root as originating proj: delivers ALL changes (project + shared user).
//   - Different root sharing the same home: delivers ONLY shared user-level changes.
//
// Completely decoupled from discovery publication so returning to A never skips
// invalidating a rebuilt Manager on A!
func (a *App) notifyRebuiltCurrentManagerIfNeeded(
	proj string,
	home string,
	origMgrs []*ai.Manager,
	changes []ai.MCPConfigNodeChange,
) {
	if len(changes) == 0 {
		return
	}
	if cleanExtMCPHomeForCompare(a.externalMCPHomeDir()) != cleanExtMCPHomeForCompare(home) {
		return
	}
	sameRoot := workspaceBatchKey(a.externalMCPProjectRoot()) == workspaceBatchKey(proj)
	applicable := changes
	if !sameRoot {
		applicable = sharedUserMCPChanges(changes)
	}
	if len(applicable) == 0 {
		return
	}
	curMgr := a.ai.mgr
	if curMgr == nil {
		return
	}
	for _, m := range origMgrs {
		if m == curMgr {
			return
		}
	}
	needsDiskRead := false
	for _, ch := range applicable {
		if ch.Deleted || ch.ReverifySource {
			needsDiskRead = true
			break
		}
	}
	if (needsDiskRead && a.hasExternalMCPAsyncDispatcher()) || a.hasLiveExternalMCPWindow() {
		go func(m *ai.Manager, ch []ai.MCPConfigNodeChange) {
			m.NotifyMCPConfigNodesChanged(ch)
		}(curMgr, applicable)
	} else {
		curMgr.NotifyMCPConfigNodesChanged(applicable)
	}
	a.ai.mcp.autoRefreshedSess = nil
}

// reconcileCurrentWindowAfterCrossRootSharedChange refreshes discovery on a different
// destination workspace B when a shared user-level config changed (H2, I2), keeping
// pure project-scoped changes isolated from B.
func (a *App) reconcileCurrentWindowAfterCrossRootSharedChange(
	proj string,
	home string,
	origMgrs []*ai.Manager,
	changes []ai.MCPConfigNodeChange,
) {
	a.notifyRebuiltCurrentManagerIfNeeded(proj, home, origMgrs, changes)
	if len(sharedUserMCPChanges(changes)) == 0 {
		return
	}
	if cleanExtMCPHomeForCompare(a.externalMCPHomeDir()) != cleanExtMCPHomeForCompare(home) {
		return
	}
	a.ai.mcp.autoRefreshedSess = nil
	a.extMCP.discoveryLoaded = false
	a.refreshExternalMCPDiscoveryAsync()
}

// notifySiblingAppsMCPConfigChanged dispatches node-change notifications directly to
// every living sibling window sharing home (union of launch-time siblings and current
// open windows), completely independent of whether the initiator window is still open (J2).
func notifySiblingAppsMCPConfigChanged(initiator *App, initialSiblings []*App, proj, home string, origMgrs []*ai.Manager, changes []ai.MCPConfigNodeChange) {
	if len(changes) == 0 {
		return
	}
	wantHome := cleanExtMCPHomeForCompare(home)
	seen := make(map[*App]bool, len(initialSiblings)+4)
	var targets []*App
	addTarget := func(other *App) {
		if other == nil || other == initiator || seen[other] || other.winClosed.Load() {
			return
		}
		if cleanExtMCPHomeForCompare(other.externalMCPHomeDir()) != wantHome {
			return
		}
		seen[other] = true
		targets = append(targets, other)
	}
	for _, other := range initialSiblings {
		addTarget(other)
	}
	for _, other := range snapshotWindowApps() {
		addTarget(other)
	}
	for _, other := range targets {
		target := other
		target.postUI(func() {
			target.notifyRebuiltCurrentManagerIfNeeded(proj, home, origMgrs, changes)
			target.ai.mcp.autoRefreshedSess = nil
			target.extMCP.discoveryLoaded = false
			if target.settingsOpen && target.settingsPage == "mcp" {
				target.refreshExternalMCPDiscoveryAsync()
			}
		})
	}
}

type extMCPDiscoveryResult struct {
	nodes        []mcpconfig.DiscoveredNode
	errs         []string
	home         string
	root         string
	resolvedPath map[mcpconfig.TargetID]string
	refreshedAt  time.Time
}

func runExternalMCPDiscoveryStatic(home, proj string) extMCPDiscoveryResult {
	nodes, errs := mcpconfig.DiscoverLocalConfigs(home, proj)
	errStrs := make([]string, 0, len(errs))
	for _, err := range errs {
		if err != nil {
			errStrs = append(errStrs, err.Error())
		}
	}
	resolved := make(map[mcpconfig.TargetID]string, 5)
	for _, meta := range orderedExternalMCPTargets(home, proj) {
		if meta.ConfigPath == "" {
			continue
		}
		clean := filepath.Clean(meta.ConfigPath)
		if eval, err := filepath.EvalSymlinks(clean); err == nil && eval != "" {
			clean = filepath.Clean(eval)
		}
		resolved[meta.ID] = clean
	}
	return extMCPDiscoveryResult{
		nodes:        nodes,
		errs:         errStrs,
		home:         home,
		root:         proj,
		resolvedPath: resolved,
		refreshedAt:  time.Now(),
	}
}

func (a *App) applyExternalMCPDiscoveryResult(res extMCPDiscoveryResult, showNotice bool) {
	a.applyExternalMCPDiscoveryResultWithSeq(res, a.extMCP.discoverSeq, showNotice)
}

func (a *App) applyExternalMCPDiscoveryResultWithSeq(res extMCPDiscoveryResult, commitSeq uint64, showNotice bool) {
	if commitSeq > a.extMCP.discoveryCommitSeq {
		a.extMCP.discoveryCommitSeq = commitSeq
	}
	a.extMCP.discoveredNodes = res.nodes
	a.extMCP.discoveryErrors = res.errs
	a.extMCP.discoveryLoaded = true
	if !a.extMCP.discovering || commitSeq >= a.extMCP.inFlightScanDiscSeq {
		a.extMCP.discovering = false
		a.extMCP.inFlightScanDiscSeq = 0
	}
	a.extMCP.discoveryHome = res.home
	a.extMCP.discoveryRoot = res.root
	a.extMCP.targetResolvedPaths = res.resolvedPath
	a.extMCP.discoveryRefreshedAt = res.refreshedAt
	if showNotice {
		a.extMCP.statusMsg = fmt.Sprintf(a.tr("已静态刷新本地发现，共 %d 条记录（零子进程）", "Refreshed static discovery: %d record(s), zero subprocesses"), len(res.nodes))
		a.extMCP.statusErr = ""
	}
}

func rollbackReportTouchedDisk(rep *mcpconfig.RollbackReport) bool {
	if rep == nil {
		return false
	}
	for _, f := range rep.Files {
		if f.Status == mcpconfig.RollbackRestored || f.Status == mcpconfig.RollbackDeletedNewFile {
			return true
		}
	}
	return false
}

// publishExternalMCPDiskOpDiscovery publishes the static discovery result bundled with
// an Apply/Retry/Rollback operation ONLY when it was not superseded by a newer batch
// archive or newer discovery request (G2, D1). If an older/interleaved op actually touched
// disk so final disk state ordering is uncertain, triggers a fresh re-scan of the
// active workspace instead of overwriting with stale scan nodes.
func (a *App) publishExternalMCPDiskOpDiscovery(
	proj string,
	home string,
	opDiscSeq uint64,
	batchAccepted bool,
	diskTouched bool,
	res extMCPDiscoveryResult,
) {
	if workspaceBatchKey(a.externalMCPProjectRoot()) != workspaceBatchKey(proj) || a.externalMCPHomeDir() != home {
		return
	}
	newerScanInFlight := a.extMCP.discovering && a.extMCP.inFlightScanDiscSeq > opDiscSeq
	canApplyDirectly := batchAccepted &&
		!newerScanInFlight &&
		a.extMCP.discoveryCommitSeq < opDiscSeq &&
		(!a.extMCP.discoveryLoaded || a.extMCP.discoverSeq == opDiscSeq)
	if canApplyDirectly {
		a.applyExternalMCPDiscoveryResultWithSeq(res, opDiscSeq, false)
		return
	}
	if diskTouched {
		a.refreshExternalMCPDiscoveryAsync()
	}
}

// refreshExternalMCPDiscovery performs a purely static, read-only scan of local
// external AI client MCP configs synchronously (used by headless unit tests).
// It NEVER invokes probeLocalCLIsAsync or spawns any subprocess.
func (a *App) refreshExternalMCPDiscovery() {
	res := runExternalMCPDiscoveryStatic(a.externalMCPHomeDir(), a.externalMCPProjectRoot())
	a.extMCP.discoverSeq++
	a.extMCP.standaloneScanSeq++
	a.extMCP.discovering = false
	a.extMCP.inFlightScanDiscSeq = 0
	a.applyExternalMCPDiscoveryResultWithSeq(res, a.extMCP.discoverSeq, false)
}

// refreshExternalMCPDiscoveryAsync performs static local config discovery off the
// UI thread (or inline in headless unit tests without an async UI dispatcher),
// guarded by workspaceGen + standaloneScanSeq + discoveryCommitSeq so stale scans
// never overwrite newer state and never leave the Refresh button stuck (G2, D1).
func (a *App) refreshExternalMCPDiscoveryAsync() {
	a.startExternalMCPDiscoveryAsync(false)
}

func (a *App) startExternalMCPDiscoveryAsync(showNotice bool) {
	if a.winClosed.Load() {
		return
	}
	home := a.externalMCPHomeDir()
	proj := a.externalMCPProjectRoot()
	a.extMCP.discoverSeq++
	seq := a.extMCP.discoverSeq
	a.extMCP.standaloneScanSeq++
	scanID := a.extMCP.standaloneScanSeq
	wsGen := a.extMCP.workspaceGen

	if !a.hasExternalMCPAsyncDispatcher() {
		res := runExternalMCPDiscoveryStatic(home, proj)
		a.extMCP.discovering = false
		a.extMCP.inFlightScanDiscSeq = 0
		a.applyExternalMCPDiscoveryResultWithSeq(res, seq, showNotice)
		return
	}

	a.extMCP.discovering = true
	a.extMCP.inFlightScanDiscSeq = seq
	go func() {
		res := runExternalMCPDiscoveryStatic(home, proj)
		a.postUI(func() {
			if a.extMCP.workspaceGen != wsGen {
				return
			}
			// D1: Always settle discovering for the matching standalone scan ID even
			// if an interleaved pull-only apply or blocked retry bumped discoverSeq.
			if a.extMCP.standaloneScanSeq == scanID {
				a.extMCP.discovering = false
				a.extMCP.inFlightScanDiscSeq = 0
			} else {
				return
			}
			if a.extMCP.discoveryCommitSeq >= seq {
				return
			}
			a.applyExternalMCPDiscoveryResultWithSeq(res, seq, showNotice)
		})
	}()
}

func (a *App) externalMCPTargetLabel(id mcpconfig.TargetID) string {
	switch id {
	case mcpconfig.TargetClaudeUser:
		return a.tr("Claude 用户", "Claude User")
	case mcpconfig.TargetClaudeLocal:
		return a.tr("Claude 本地", "Claude Local")
	case mcpconfig.TargetClaudeProject:
		return a.tr("项目 .mcp.json", "Project .mcp.json")
	case mcpconfig.TargetCodexUser:
		return a.tr("Codex 用户", "Codex User")
	case mcpconfig.TargetCursorUser:
		return a.tr("Cursor 用户", "Cursor User")
	case mcpconfig.TargetAntigravityUser:
		return a.tr("Antigravity", "Antigravity")
	default:
		return string(id)
	}
}

func (a *App) externalMCPScopeLabel(scope mcpconfig.Scope) string {
	switch scope {
	case mcpconfig.ScopeLocal:
		return a.tr("local (项目私有)", "local")
	case mcpconfig.ScopeProject:
		return a.tr("project (.mcp.json)", "project")
	case mcpconfig.ScopeUser:
		return a.tr("user (用户级)", "user")
	case mcpconfig.ScopeDynamic:
		return a.tr("dynamic", "dynamic")
	default:
		return string(scope)
	}
}

func (a *App) externalMCPClientLabel(clientID string) string {
	switch strings.ToLower(strings.TrimSpace(clientID)) {
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex"
	case "cursor":
		return "Cursor"
	case "antigravity":
		return "Antigravity"
	default:
		return clientID
	}
}

func newManagedMCPID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "mcp-" + hex.EncodeToString(b)
}

func newStagedOpID(managedID string, targetID mcpconfig.TargetID, action mcpconfig.OpAction) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s:%s:%s:%s", managedID, targetID, action, hex.EncodeToString(b))
}

func extMCPConflictKey(managedID string, targetID mcpconfig.TargetID) string {
	return managedID + "|" + string(targetID)
}

func (a *App) managedMCPMap() map[string]mcpconfig.ManagedServer {
	m := make(map[string]mcpconfig.ManagedServer, len(a.cfg.AI.ManagedMCPServers))
	for _, srv := range a.cfg.AI.ManagedMCPServers {
		m[srv.ID] = srv.Clone()
	}
	return m
}

func (a *App) findManagedMCPIndex(id string) int {
	for i := range a.cfg.AI.ManagedMCPServers {
		if a.cfg.AI.ManagedMCPServers[i].ID == id {
			return i
		}
	}
	return -1
}

func (a *App) frozenPlanReferencesManagedID(managedID string) bool {
	if a.extMCP.frozenPlan == nil || managedID == "" {
		return false
	}
	for _, r := range a.extMCP.frozenPlan.Rows {
		if r.ManagedID == managedID {
			return true
		}
	}
	return false
}

// invalidateExternalMCPStagedFor clears stale staged ops, skipped conflict choices,
// frozen preview plans, and P0-6 promotion confirmations for a managed server
// whenever it is edited, renamed, or deleted (P0-3, R2).
func (a *App) invalidateExternalMCPStagedFor(managedID string) {
	a.invalidateExternalMCPStagedForScoped(managedID, true)
}

// invalidateExternalMCPStagedForScoped removes staged ops targeting managedID and
// clears the active frozen preview ONLY when clearUnrelatedPreview is true or the
// preview / removed staged ops actually referenced managedID (G3).
func (a *App) invalidateExternalMCPStagedForScoped(managedID string, clearUnrelatedPreview bool) {
	removedAny := false
	if managedID == "" {
		if len(a.extMCP.stagedOps) > 0 || len(a.extMCP.skippedConflicts) > 0 {
			removedAny = true
		}
		a.extMCP.stagedOps = nil
		a.extMCP.skippedConflicts = nil
	} else {
		kept := make([]mcpconfig.StagedOp, 0, len(a.extMCP.stagedOps))
		for _, op := range a.extMCP.stagedOps {
			if op.ManagedID != managedID {
				kept = append(kept, op)
			} else {
				removedAny = true
			}
		}
		a.extMCP.stagedOps = kept
		for k := range a.extMCP.skippedConflicts {
			if strings.HasPrefix(k, managedID+"|") {
				delete(a.extMCP.skippedConflicts, k)
				removedAny = true
			}
		}
	}
	if removedAny || clearUnrelatedPreview {
		a.extMCP.stagedOpsRev++
	}
	if clearUnrelatedPreview || removedAny || a.frozenPlanReferencesManagedID(managedID) {
		a.clearExternalMCPFrozenPreview()
	}
}

func (a *App) externalMCPFormDraftFingerprint() string {
	return strings.Join([]string{
		a.extMCP.editingID,
		fmt.Sprintf("%d", a.extMCP.editingRev),
		a.extMCP.draftName,
		string(a.extMCP.draftTransport),
		string(a.extMCP.draftAuthMode),
		a.extMCP.draftURL,
		a.extMCP.draftHeadersText,
		a.extMCP.draftCommand,
		a.extMCP.draftArgsText,
		a.extMCP.draftEnvText,
		a.extMCP.draftOriginLabel,
	}, "\x00")
}

func (a *App) openNewExternalMCPForm() {
	a.extMCP.formSessionSeq++
	a.extMCP.formOpen = true
	a.extMCP.editingID = ""
	a.extMCP.editingRev = 0
	a.extMCP.draftName = ""
	a.extMCP.draftTransport = mcpconfig.TransportHTTP
	a.extMCP.draftAuthMode = mcpconfig.AuthNone
	a.extMCP.draftURL = ""
	a.extMCP.draftHeadersText = ""
	a.extMCP.draftCommand = ""
	a.extMCP.draftArgsText = ""
	a.extMCP.draftEnvText = ""
	a.extMCP.draftOriginLabel = ""
	a.extMCP.draftProvenance = nil
	a.extMCP.formBanner = ""
	a.extMCP.formError = ""
}

func (a *App) openEditExternalMCPForm(srv mcpconfig.ManagedServer) {
	norm := srv.ServerSpec.Normalized()
	a.extMCP.formSessionSeq++
	a.extMCP.formOpen = true
	a.extMCP.editingID = srv.ID
	a.extMCP.editingRev = srv.ManagedRev
	a.extMCP.draftName = norm.Name
	if norm.Transport == "" {
		a.extMCP.draftTransport = mcpconfig.TransportHTTP
	} else {
		a.extMCP.draftTransport = norm.Transport
	}
	if a.extMCP.draftTransport == mcpconfig.TransportStdio {
		a.extMCP.draftAuthMode = mcpconfig.AuthNone
		a.extMCP.draftHeadersText = ""
	} else {
		if norm.AuthMode == "" {
			a.extMCP.draftAuthMode = mcpconfig.AuthNone
		} else {
			a.extMCP.draftAuthMode = norm.AuthMode
		}
		a.extMCP.draftHeadersText = formatExternalMCPHeadersLines(norm.Headers)
	}
	a.extMCP.draftURL = norm.URL
	a.extMCP.draftCommand = norm.Command
	a.extMCP.draftArgsText = formatExternalMCPArgsLines(norm.Args)
	a.extMCP.draftEnvText = formatExternalMCPEnvLines(norm.Env)
	a.extMCP.draftOriginLabel = ""
	a.extMCP.draftProvenance = nil
	a.extMCP.formBanner = ""
	a.extMCP.formError = ""
}

// setExternalMCPDraftTransport updates the draft transport and enforces P1-11:
// STDIO always resets AuthMode to AuthNone and clears HTTP headers.
func (a *App) setExternalMCPDraftTransport(transport mcpconfig.Transport) {
	if transport == "" {
		transport = mcpconfig.TransportHTTP
	}
	a.extMCP.draftTransport = transport
	if transport == mcpconfig.TransportStdio {
		a.extMCP.draftAuthMode = mcpconfig.AuthNone
		a.extMCP.draftHeadersText = ""
	}
}

// setExternalMCPDraftAuthMode updates the draft auth mode and immediately clears
// any header draft when switching to AuthNone (P0-4).
func (a *App) setExternalMCPDraftAuthMode(mode mcpconfig.AuthMode) {
	if a.extMCP.draftTransport == mcpconfig.TransportStdio {
		a.extMCP.draftAuthMode = mcpconfig.AuthNone
		a.extMCP.draftHeadersText = ""
		return
	}
	a.extMCP.draftAuthMode = mode
	if mode == mcpconfig.AuthNone {
		a.extMCP.draftHeadersText = ""
	}
}

func formatExternalMCPHeadersLines(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+": "+headers[k])
	}
	return strings.Join(lines, "\n")
}

func formatExternalMCPArgsLines(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return strings.Join(args, "\n")
}

func formatExternalMCPEnvLines(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+"="+env[k])
	}
	return strings.Join(lines, "\n")
}

// parseExternalMCPArgsLines splits args line-by-line while preserving exact spaces
// inside every line. A single trailing newline from the multiline TextArea is stripped
// so pressing Enter at the end does not append a spurious "" arg (P2-3).
func parseExternalMCPArgsLines(raw string) []string {
	if raw == "" {
		return nil
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	if norm == "" {
		return nil
	}
	return strings.Split(norm, "\n")
}

// parseExternalMCPEnvLines parses KEY=VALUE lines and validates them with
// mcpconfig.ValidateEnvPairs, rejecting duplicate or malformed keys.
func parseExternalMCPEnvLines(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")
	pairs := make([][2]string, 0, len(lines))
	for idx, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("第 %d 行环境变量格式错误，需使用 KEY=VALUE", idx+1)
		}
		pairs = append(pairs, [2]string{line[:eq], line[eq+1:]})
	}
	if len(pairs) == 0 {
		return nil, nil
	}
	return mcpconfig.ValidateEnvPairs(pairs)
}

func parseExternalMCPHeadersLines(raw string, authMode mcpconfig.AuthMode) (map[string]string, error) {
	if authMode == mcpconfig.AuthNone || authMode == mcpconfig.AuthOAuth {
		return nil, nil
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")
	out := make(map[string]string)
	seenLower := make(map[string]bool)
	for idx, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			return nil, fmt.Errorf("第 %d 行 Header 格式错误，需使用 Key: Value", idx+1)
		}
		k := strings.TrimSpace(line[:colon])
		v := strings.TrimSpace(line[colon+1:])
		if k == "" || v == "" {
			return nil, fmt.Errorf("第 %d 行 Header 键或值不能为空", idx+1)
		}
		low := strings.ToLower(k)
		if seenLower[low] {
			return nil, fmt.Errorf("重复的 Header 键 %q", k)
		}
		if authMode == mcpconfig.AuthEnvRef && !mcpconfig.IsPureHeaderVarRef(v) {
			return nil, fmt.Errorf("Header %q 在环境变量引用模式下必须使用纯 ${ENV_VAR} 引用", k)
		}
		seenLower[low] = true
		out[k] = v
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func (a *App) formatManagedCatalogWriteError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, config.ErrManagedMCPVersionConflict) {
		return fmt.Sprintf("%s (%v)", a.tr(
			"托管记录已被其他窗口修改或发生名称冲突（版本冲突），您的当前草稿已保留",
			"Managed server was modified in another window or collided (version conflict); your draft was preserved",
		), err)
	}
	return err.Error()
}

// prepareExternalMCPFormSubmission validates the Add / Edit Managed MCP draft purely
// in memory (zero disk I/O) and produces the single candidate record + expectedRev for
// transactional persistence via config.UpsertManagedMCPServer (P0-1, P1-8, R3).
func (a *App) prepareExternalMCPFormSubmission() (mcpconfig.ManagedServer, int64, bool, error) {
	a.extMCP.formError = ""

	// P1-6: verify original record + ManagedRev still exist before saving an edit.
	editIdx := -1
	if a.extMCP.editingID != "" {
		editIdx = a.findManagedMCPIndex(a.extMCP.editingID)
		if editIdx < 0 {
			err := fmt.Errorf("%s", a.tr("原托管记录已被删除，已中止保存", "Original managed server was deleted; save aborted"))
			a.extMCP.formError = err.Error()
			return mcpconfig.ManagedServer{}, 0, false, err
		}
		if a.cfg.AI.ManagedMCPServers[editIdx].ManagedRev != a.extMCP.editingRev {
			err := fmt.Errorf("%s", a.tr("原托管记录版本已变更，请重新打开编辑", "Original managed server revision changed; reopen to edit"))
			a.extMCP.formError = err.Error()
			return mcpconfig.ManagedServer{}, 0, false, err
		}
	}

	name := strings.TrimSpace(a.extMCP.draftName)
	if name == "" {
		err := fmt.Errorf("%s", a.tr("服务器名称不能为空", "Server name cannot be empty"))
		a.extMCP.formError = err.Error()
		return mcpconfig.ManagedServer{}, 0, false, err
	}
	if strings.EqualFold(name, "gode") {
		err := fmt.Errorf("%s", a.tr(`"gode" 为内置保留名称，禁止作为外部托管 MCP 服务器名`, `"gode" is reserved for the built-in Gode gateway`))
		a.extMCP.formError = err.Error()
		return mcpconfig.ManagedServer{}, 0, false, err
	}
	for i, existing := range a.cfg.AI.ManagedMCPServers {
		if i == editIdx {
			continue
		}
		if strings.TrimSpace(existing.Name) == name {
			err := fmt.Errorf(a.tr("已存在同名托管服务器 %q", "Managed server %q already exists"), name)
			a.extMCP.formError = err.Error()
			return mcpconfig.ManagedServer{}, 0, false, err
		}
	}

	transport := a.extMCP.draftTransport
	if transport == "" {
		transport = mcpconfig.TransportHTTP
	}
	// P1-11: STDIO always resets AuthMode to AuthNone and clears HTTP headers.
	if transport == mcpconfig.TransportStdio {
		a.extMCP.draftAuthMode = mcpconfig.AuthNone
		a.extMCP.draftHeadersText = ""
	}
	authMode := a.extMCP.draftAuthMode
	if authMode == "" {
		authMode = mcpconfig.AuthNone
	}
	if authMode == mcpconfig.AuthNone {
		a.extMCP.draftHeadersText = ""
	}

	spec := mcpconfig.ServerSpec{
		Name:      name,
		Transport: transport,
		AuthMode:  authMode,
	}
	switch transport {
	case mcpconfig.TransportHTTP, mcpconfig.TransportSSE:
		spec.URL = strings.TrimSpace(a.extMCP.draftURL)
		hdrs, err := parseExternalMCPHeadersLines(a.extMCP.draftHeadersText, authMode)
		if err != nil {
			a.extMCP.formError = err.Error()
			return mcpconfig.ManagedServer{}, 0, false, err
		}
		spec.Headers = hdrs
	case mcpconfig.TransportStdio:
		spec.Command = strings.TrimSpace(a.extMCP.draftCommand)
		spec.Args = parseExternalMCPArgsLines(a.extMCP.draftArgsText)
		env, err := parseExternalMCPEnvLines(a.extMCP.draftEnvText)
		if err != nil {
			a.extMCP.formError = err.Error()
			return mcpconfig.ManagedServer{}, 0, false, err
		}
		spec.Env = env
	default:
		err := fmt.Errorf("unsupported transport %q", transport)
		a.extMCP.formError = err.Error()
		return mcpconfig.ManagedServer{}, 0, false, err
	}

	spec = spec.Normalized()
	if err := mcpconfig.ValidateServerSpec(spec); err != nil {
		a.extMCP.formError = err.Error()
		return mcpconfig.ManagedServer{}, 0, false, err
	}
	// P0-1: reject Gode internal gateway references & plaintext secrets up front before persistence.
	if leaks := mcpconfig.IsInternalGatewayLeak(spec); len(leaks) > 0 {
		err := fmt.Errorf(a.tr("禁止将 Gode 内部网关地址或内部令牌写入外部托管库（%s：%s）",
			"Cannot save Gode internal gateway endpoint or token into managed catalog (%s: %s)"),
			leaks[0].Field, leaks[0].Reason)
		a.extMCP.formError = err.Error()
		return mcpconfig.ManagedServer{}, 0, false, err
	}
	if issues := mcpconfig.AuditCredentials(spec); len(issues) > 0 {
		err := fmt.Errorf(a.tr("禁止将明文凭据保存到 settings.json（%s：%s），请改用 ${ENV_VAR} 环境变量引用",
			"Plaintext credentials cannot be saved to settings.json (%s: %s); use ${ENV_VAR} references instead"),
			issues[0].Field, issues[0].Reason)
		a.extMCP.formError = err.Error()
		return mcpconfig.ManagedServer{}, 0, false, err
	}

	if editIdx >= 0 {
		updated := a.cfg.AI.ManagedMCPServers[editIdx].Clone()
		expectedRev := updated.ManagedRev
		updated.ServerSpec = spec
		if updated.Provenance != nil {
			updated.Provenance.ContentVersion = mcpconfig.ComputeConfigDigest(spec) + "/" + mcpconfig.ComputeCredentialDigest(spec)
		}
		return updated, expectedRev, true, nil
	}

	originLabel := strings.TrimSpace(a.extMCP.draftOriginLabel)
	if originLabel == "" {
		originLabel = "Gode"
	}
	prov := a.extMCP.draftProvenance.Clone()
	if prov != nil {
		prov.ContentVersion = mcpconfig.ComputeConfigDigest(spec) + "/" + mcpconfig.ComputeCredentialDigest(spec)
	}
	created := mcpconfig.ManagedServer{
		ID:          newManagedMCPID(),
		ManagedRev:  1,
		OriginLabel: originLabel,
		Provenance:  prov,
		ServerSpec:  spec,
	}
	return created, 0, false, nil
}

func (a *App) commitSavedExternalMCPForm(
	candidate mcpconfig.ManagedServer,
	isEdit bool,
	merged []mcpconfig.ManagedServer,
	ver uint64,
	err error,
	sameFormSession bool,
	draftUnchanged bool,
	uiContextMatches bool,
) error {
	if err != nil {
		// G3: Never bleed a delayed save error into formError or statusErr of a
		// newly opened form or switched workspace.
		if sameFormSession {
			msg := a.formatManagedCatalogWriteError(err)
			a.extMCP.formError = msg
			a.extMCP.statusErr = msg
		}
		return err
	}

	savedRev := candidate.ManagedRev
	for _, s := range merged {
		if s.ID == candidate.ID {
			savedRev = s.ManagedRev
			break
		}
	}
	catalogApplied := a.applyManagedMCPCatalogUpdate(merged, ver, false)
	a.broadcastManagedMCPServers(merged, ver)

	if catalogApplied {
		if isEdit {
			// P0-3 & G3: invalidate staged ops for candidate.ID, without wiping an
			// unrelated preview opened in another workspace after context switch.
			a.invalidateExternalMCPStagedForScoped(candidate.ID, uiContextMatches)
		} else if uiContextMatches {
			a.clearExternalMCPFrozenPreview()
		}
	}

	// F3 & G3:
	//   - Same form session & unchanged draft: close and reset cleanly.
	//   - Same form session & user kept editing mid-flight: keep form open with
	//     user's new draft fields AND re-bind editingID/editingRev when the saved
	//     revision is still current so the next Save updates cleanly without
	//     duplicate-name or stale-rev errors!
	//   - Different form session / workspace switched: leave active form & UI untouched.
	if sameFormSession {
		if draftUnchanged {
			a.extMCP.formSessionSeq++
			a.extMCP.formOpen = false
			a.extMCP.editingID = ""
			a.extMCP.editingRev = 0
			a.extMCP.draftOriginLabel = ""
			a.extMCP.draftProvenance = nil
			a.extMCP.formBanner = ""
			a.extMCP.formError = ""
		} else {
			// H3: Decouple target record re-bind eligibility from global catalogApplied so
			// another window updating an UNRELATED server Y (bumping global catalog ver)
			// never blocks direct re-save of this draft as long as THIS record still matches
			// our saved revision and content!
			idx := a.findManagedMCPIndex(candidate.ID)
			recordMatchesSave := false
			if idx >= 0 {
				live := a.cfg.AI.ManagedMCPServers[idx]
				liveNorm := live.ServerSpec.Normalized()
				candNorm := candidate.ServerSpec.Normalized()
				recordMatchesSave = live.ManagedRev == savedRev &&
					mcpconfig.ComputeConfigDigest(liveNorm) == mcpconfig.ComputeConfigDigest(candNorm) &&
					mcpconfig.ComputeCredentialDigest(liveNorm) == mcpconfig.ComputeCredentialDigest(candNorm)
			}
			if recordMatchesSave {
				a.extMCP.editingID = candidate.ID
				a.extMCP.editingRev = savedRev
				a.extMCP.formError = ""
			} else {
				a.extMCP.formError = a.tr(
					"托管记录在保存期间已被其他窗口更新，当前草稿已保留，请核对后重新保存",
					"Managed server was updated by another window while saving; your draft was preserved—review and save again",
				)
			}
		}
		if isEdit {
			a.extMCP.statusMsg = fmt.Sprintf(a.tr("已更新托管 MCP：%s (rev %d)", "Updated managed MCP: %s (rev %d)"), candidate.Name, savedRev)
		} else {
			a.extMCP.statusMsg = fmt.Sprintf(a.tr("已新增托管 MCP：%s", "Added managed MCP: %s"), candidate.Name)
		}
		a.extMCP.statusErr = ""
	}
	return nil
}

// saveExternalMCPForm validates and transactionally persists the Add / Edit Managed MCP
// form via config.UpsertManagedMCPServer BEFORE mutating in-memory state (P0-1, P1-8, R3).
func (a *App) saveExternalMCPForm() error {
	candidate, expectedRev, isEdit, err := a.prepareExternalMCPFormSubmission()
	if err != nil {
		return err
	}
	merged, ver, err := config.UpsertManagedMCPServer(a.cfgPath, candidate, expectedRev)
	return a.commitSavedExternalMCPForm(candidate, isEdit, merged, ver, err, true, true, true)
}

// triggerSaveExternalMCPForm runs transactional form persistence off the UI thread when
// an async UI dispatcher is active, fencing form/UI side effects on workspaceGen,
// opSeq, formSessionSeq, editingID, and draft fingerprint (P2-3, R2, R3, F3, G3).
func (a *App) triggerSaveExternalMCPForm() {
	if a.extMCP.busy || a.winClosed.Load() {
		return
	}
	if !a.hasExternalMCPAsyncDispatcher() {
		_ = a.saveExternalMCPForm()
		return
	}
	candidate, expectedRev, isEdit, err := a.prepareExternalMCPFormSubmission()
	if err != nil {
		return
	}
	a.extMCP.opSeq++
	opSeq := a.extMCP.opSeq
	wsGen := a.extMCP.workspaceGen
	formSess := a.extMCP.formSessionSeq
	origEditingID := a.extMCP.editingID
	draftFP := a.externalMCPFormDraftFingerprint()
	a.extMCP.busy = true
	a.extMCP.busyLabel = a.tr("正在保存托管配置…", "Saving managed server…")
	cfgPath := a.cfgPath

	go func() {
		merged, ver, saveErr := config.UpsertManagedMCPServer(cfgPath, candidate, expectedRev)
		a.postUI(func() {
			if a.extMCP.opSeq == opSeq {
				a.extMCP.busy = false
				a.extMCP.busyLabel = ""
			}
			uiMatches := a.extMCP.workspaceGen == wsGen && a.extMCP.opSeq == opSeq
			sameFormSession := uiMatches &&
				a.extMCP.formOpen &&
				a.extMCP.formSessionSeq == formSess &&
				a.extMCP.editingID == origEditingID
			draftUnchanged := sameFormSession && a.externalMCPFormDraftFingerprint() == draftFP
			_ = a.commitSavedExternalMCPForm(candidate, isEdit, merged, ver, saveErr, sameFormSession, draftUnchanged, uiMatches)
		})
	}()
}

func (a *App) commitDeletedManagedMCPServer(id, name string, merged []mcpconfig.ManagedServer, ver uint64, err error, uiContextMatches bool) error {
	if err != nil {
		if uiContextMatches {
			a.extMCP.statusErr = a.formatManagedCatalogWriteError(err)
		}
		return err
	}
	catalogApplied := a.applyManagedMCPCatalogUpdate(merged, ver, false)
	a.broadcastManagedMCPServers(merged, ver)
	if catalogApplied {
		a.invalidateExternalMCPStagedForScoped(id, uiContextMatches)
	}
	if uiContextMatches {
		a.extMCP.statusMsg = fmt.Sprintf(a.tr("已从 Gode 托管库移除 %q（外部客户端配置文件保持不变）", "Removed %q from Gode managed catalog (external configs untouched)"), name)
		a.extMCP.statusErr = ""
	}
	return nil
}

func (a *App) deleteManagedMCPServer(id string) error {
	idx := a.findManagedMCPIndex(id)
	if idx < 0 {
		return nil
	}
	srv := a.cfg.AI.ManagedMCPServers[idx]
	merged, ver, err := config.DeleteManagedMCPServer(a.cfgPath, srv.ID, srv.ManagedRev)
	return a.commitDeletedManagedMCPServer(srv.ID, srv.Name, merged, ver, err, true)
}

func (a *App) triggerDeleteManagedMCPServer(id string) {
	if a.extMCP.busy || a.winClosed.Load() {
		return
	}
	if !a.hasExternalMCPAsyncDispatcher() {
		_ = a.deleteManagedMCPServer(id)
		return
	}
	idx := a.findManagedMCPIndex(id)
	if idx < 0 {
		return
	}
	srv := a.cfg.AI.ManagedMCPServers[idx]
	a.extMCP.opSeq++
	opSeq := a.extMCP.opSeq
	wsGen := a.extMCP.workspaceGen
	a.extMCP.busy = true
	a.extMCP.busyLabel = a.tr("正在删除托管记录…", "Deleting managed server…")
	cfgPath := a.cfgPath

	go func() {
		merged, ver, delErr := config.DeleteManagedMCPServer(cfgPath, srv.ID, srv.ManagedRev)
		a.postUI(func() {
			if a.extMCP.opSeq == opSeq {
				a.extMCP.busy = false
				a.extMCP.busyLabel = ""
			}
			uiMatches := a.extMCP.workspaceGen == wsGen && a.extMCP.opSeq == opSeq
			_ = a.commitDeletedManagedMCPServer(srv.ID, srv.Name, merged, ver, delErr, uiMatches)
		})
	}()
}

// prepareCopyDiscoveredNodeToManaged validates a static discovered local node in memory
// (zero disk I/O), preserving complete provenance metadata (P0-6).
// It immediately rejects internal Gode gateway leaks and NEVER writes raw plaintext
// credentials into settings.json (P0-1): if plaintext credentials are detected, it
// opens the Add form pre-filled with the masked draft and a clear guidance banner.
func (a *App) prepareCopyDiscoveredNodeToManaged(node mcpconfig.DiscoveredNode) (mcpconfig.ManagedServer, error) {
	if node.ManagedByGodeGateway {
		err := fmt.Errorf("%s", a.tr(`该条目为 Gode 自身的本地 Passenger 网关，请在下方「外部 Passenger MCP 网关」中管理`, `This entry is Gode's own local Passenger MCP gateway; manage it in the Passenger Gateway section below`))
		a.extMCP.statusErr = err.Error()
		return mcpconfig.ManagedServer{}, err
	}
	if node.ReservedConflict || strings.EqualFold(strings.TrimSpace(node.RawName), "gode") {
		err := fmt.Errorf("%s", a.tr(`保留名 "gode" 已隔离，不能复制到外部托管库`, `Reserved name "gode" is quarantined and cannot be copied`))
		a.extMCP.statusErr = err.Error()
		return mcpconfig.ManagedServer{}, err
	}

	spec := node.ServerSpec.Normalized()
	baseName := strings.TrimSpace(spec.Name)
	if baseName == "" {
		baseName = strings.TrimSpace(node.RawName)
	}
	uniqueName := baseName
	for suffix := 2; ; suffix++ {
		dup := false
		for _, existing := range a.cfg.AI.ManagedMCPServers {
			if strings.TrimSpace(existing.Name) == uniqueName {
				dup = true
				break
			}
		}
		if !dup {
			break
		}
		uniqueName = fmt.Sprintf("%s-%d", baseName, suffix)
	}
	spec.Name = uniqueName

	// P0-1: reject Gode internal gateway leaks immediately.
	if leaks := mcpconfig.IsInternalGatewayLeak(spec); len(leaks) > 0 {
		err := fmt.Errorf(a.tr("禁止复制 Gode 内部网关地址或内部令牌到外部托管库（%s：%s）",
			"Cannot copy Gode internal gateway endpoint or token (%s: %s)"),
			leaks[0].Field, leaks[0].Reason)
		a.extMCP.statusErr = err.Error()
		return mcpconfig.ManagedServer{}, err
	}

	originLabel := a.externalMCPClientLabel(node.ClientID) + " · " + string(node.Scope)
	prov := &mcpconfig.Provenance{
		FromScope:      node.Scope,
		SourceFile:     node.ConfigPath,
		ProjectRoot:    node.ProjectRoot,
		ExecCwd:        node.ExecCwd,
		ContentVersion: node.ConfigDigest + "/" + node.CredentialDigest,
	}

	// P0-1: if the discovered node contains raw plaintext credentials, NEVER persist
	// them to 0644 settings.json. Open the Add form with a masked draft + banner instead.
	if issues := mcpconfig.AuditCredentials(spec); len(issues) > 0 {
		masked := mcpconfig.MaskSpecForDisplay(spec)
		a.openNewExternalMCPForm()
		a.extMCP.activeTab = "hub"
		a.extMCP.draftName = uniqueName
		if masked.Transport == "" {
			a.extMCP.draftTransport = mcpconfig.TransportHTTP
		} else {
			a.extMCP.draftTransport = masked.Transport
		}
		if a.extMCP.draftTransport == mcpconfig.TransportStdio {
			a.extMCP.draftAuthMode = mcpconfig.AuthNone
			a.extMCP.draftHeadersText = ""
		} else if len(masked.Headers) > 0 {
			a.extMCP.draftAuthMode = mcpconfig.AuthEnvRef
			a.extMCP.draftHeadersText = formatExternalMCPHeadersLines(masked.Headers)
		} else {
			a.extMCP.draftAuthMode = masked.AuthMode
			if a.extMCP.draftAuthMode == "" {
				a.extMCP.draftAuthMode = mcpconfig.AuthNone
			}
			a.extMCP.draftHeadersText = ""
		}
		a.extMCP.draftURL = masked.URL
		a.extMCP.draftCommand = masked.Command
		a.extMCP.draftArgsText = formatExternalMCPArgsLines(masked.Args)
		a.extMCP.draftEnvText = formatExternalMCPEnvLines(masked.Env)
		a.extMCP.draftOriginLabel = originLabel
		a.extMCP.draftProvenance = prov

		fields := make([]string, 0, len(issues))
		for _, iss := range issues {
			fields = append(fields, iss.Field)
		}
		banner := a.tr(
			"源配置含明文凭据，无法明文写入 settings.json，请先改为 ${ENV_VAR} 引用后保存",
			"Source config contains plaintext credentials that cannot be written to settings.json; replace with ${ENV_VAR} references before saving",
		)
		if len(fields) > 0 {
			banner += " (" + strings.Join(fields, ", ") + ")"
		}
		a.extMCP.formBanner = banner
		a.extMCP.statusMsg = ""
		a.extMCP.statusErr = ""
		return mcpconfig.ManagedServer{}, fmt.Errorf("%s", banner)
	}

	if err := mcpconfig.ValidateServerSpec(spec); err != nil {
		a.extMCP.statusErr = err.Error()
		return mcpconfig.ManagedServer{}, err
	}

	return mcpconfig.ManagedServer{
		ID:          newManagedMCPID(),
		ManagedRev:  1,
		OriginLabel: originLabel,
		Provenance:  prov,
		ServerSpec:  spec,
	}, nil
}

func (a *App) commitCopiedManagedMCPServer(managed mcpconfig.ManagedServer, merged []mcpconfig.ManagedServer, ver uint64, err error, uiContextMatches bool) (mcpconfig.ManagedServer, error) {
	if err != nil {
		if uiContextMatches {
			a.extMCP.statusErr = a.formatManagedCatalogWriteError(err)
		}
		return mcpconfig.ManagedServer{}, err
	}
	catalogApplied := a.applyManagedMCPCatalogUpdate(merged, ver, false)
	a.broadcastManagedMCPServers(merged, ver)
	if uiContextMatches {
		if catalogApplied {
			a.clearExternalMCPFrozenPreview()
		}
		a.extMCP.statusMsg = fmt.Sprintf(a.tr("已静态复制到托管库：%s（不会自动执行）", "Copied to managed catalog: %s (not executed)"), managed.Name)
		a.extMCP.statusErr = ""
	}
	return managed, nil
}

func (a *App) copyDiscoveredNodeToManaged(node mcpconfig.DiscoveredNode) (mcpconfig.ManagedServer, error) {
	managed, err := a.prepareCopyDiscoveredNodeToManaged(node)
	if err != nil {
		return mcpconfig.ManagedServer{}, err
	}
	merged, ver, err := config.UpsertManagedMCPServer(a.cfgPath, managed, 0)
	return a.commitCopiedManagedMCPServer(managed, merged, ver, err, true)
}

func (a *App) triggerCopyDiscoveredNodeToManaged(node mcpconfig.DiscoveredNode) {
	if a.extMCP.busy || a.winClosed.Load() {
		return
	}
	if !a.hasExternalMCPAsyncDispatcher() {
		_, _ = a.copyDiscoveredNodeToManaged(node)
		return
	}
	managed, err := a.prepareCopyDiscoveredNodeToManaged(node)
	if err != nil {
		return
	}
	a.extMCP.opSeq++
	opSeq := a.extMCP.opSeq
	wsGen := a.extMCP.workspaceGen
	a.extMCP.busy = true
	a.extMCP.busyLabel = a.tr("正在复制到托管库…", "Copying to managed catalog…")
	cfgPath := a.cfgPath

	go func() {
		merged, ver, saveErr := config.UpsertManagedMCPServer(cfgPath, managed, 0)
		a.postUI(func() {
			if a.extMCP.opSeq == opSeq {
				a.extMCP.busy = false
				a.extMCP.busyLabel = ""
			}
			uiMatches := a.extMCP.workspaceGen == wsGen && a.extMCP.opSeq == opSeq
			_, _ = a.commitCopiedManagedMCPServer(managed, merged, ver, saveErr, uiMatches)
		})
	}()
}

// findPhysicalNodeForTarget locates the exact physical discovered node corresponding
// to (targetMeta, serverName) without performing disk syscalls during render (P2-3).
// For Claude User, strictly matches ScopeUser (never ScopeLocal / TargetClaudeLocal).
func (a *App) findPhysicalNodeForTarget(meta mcpconfig.TargetMeta, serverName string) *mcpconfig.DiscoveredNode {
	var fallback *mcpconfig.DiscoveredNode
	cleanPrimary := ""
	if resolved, ok := a.extMCP.targetResolvedPaths[meta.ID]; ok && resolved != "" {
		cleanPrimary = resolved
	} else if meta.ConfigPath != "" {
		cleanPrimary = filepath.Clean(meta.ConfigPath)
	}
	for i := range a.extMCP.discoveredNodes {
		n := &a.extMCP.discoveredNodes[i]
		if n.TargetID != meta.ID || n.RawName != serverName {
			continue
		}
		if meta.ID == mcpconfig.TargetClaudeUser && n.Scope != mcpconfig.ScopeUser {
			continue
		}
		if meta.ID == mcpconfig.TargetClaudeProject && n.Scope != mcpconfig.ScopeProject {
			continue
		}
		if cleanPrimary != "" && filepath.Clean(n.ConfigPath) == cleanPrimary {
			return n
		}
		if fallback == nil {
			fallback = n
		}
	}
	return fallback
}

func (a *App) findStagedOpIndex(managedID string, targetID mcpconfig.TargetID) int {
	for i, op := range a.extMCP.stagedOps {
		if op.ManagedID == managedID && op.TargetID == targetID {
			return i
		}
	}
	return -1
}

func (a *App) externalMCPTargetCellState(srv mcpconfig.ManagedServer, meta mcpconfig.TargetMeta) (extMCPCellStatus, *mcpconfig.DiscoveredNode) {
	if !meta.Available {
		return extCellUnavailable, nil
	}
	phys := a.findPhysicalNodeForTarget(meta, srv.Name)
	if idx := a.findStagedOpIndex(srv.ID, meta.ID); idx >= 0 {
		switch a.extMCP.stagedOps[idx].Action {
		case mcpconfig.ActionUpsert:
			return extCellStagedUpsert, phys
		case mcpconfig.ActionRemove:
			return extCellStagedRemove, phys
		case mcpconfig.ActionPull:
			return extCellStagedPull, phys
		}
	}
	if !mcpconfig.TargetSupportsTransport(meta.ID, srv.Transport) {
		return extCellUnsupportedTransport, phys
	}
	if phys == nil {
		return extCellUnconfigured, nil
	}
	norm := srv.ServerSpec.Normalized()
	if mcpconfig.ComputeConfigDigest(norm) == phys.ConfigDigest &&
		mcpconfig.ComputeCredentialDigest(norm) == phys.CredentialDigest {
		return extCellSynced, phys
	}
	return extCellConflict, phys
}

func (a *App) toggleExternalMCPMatrixCell(srv mcpconfig.ManagedServer, meta mcpconfig.TargetMeta) {
	status, phys := a.externalMCPTargetCellState(srv, meta)
	a.extMCP.statusErr = ""
	switch status {
	case extCellUnavailable, extCellUnsupportedTransport:
		return
	case extCellStagedUpsert, extCellStagedRemove, extCellStagedPull:
		if idx := a.findStagedOpIndex(srv.ID, meta.ID); idx >= 0 {
			a.extMCP.stagedOps = append(a.extMCP.stagedOps[:idx], a.extMCP.stagedOps[idx+1:]...)
		}
		delete(a.extMCP.skippedConflicts, extMCPConflictKey(srv.ID, meta.ID))
		a.extMCP.stagedOpsRev++
		a.clearExternalMCPFrozenPreview()
	case extCellSynced:
		// Never delete when unchecking a synced target!
		a.extMCP.statusMsg = a.tr(
			"已同步目标取消勾选不会删除配置；如需从该物理文件移除，请点击右侧 × 按钮显式暂存移除。",
			"Unchecking a synced target never deletes it; click the × button to explicitly stage removal.",
		)
	case extCellUnconfigured, extCellConflict:
		filePath := meta.ConfigPath
		if phys != nil && phys.ConfigPath != "" {
			filePath = phys.ConfigPath
		}
		delete(a.extMCP.skippedConflicts, extMCPConflictKey(srv.ID, meta.ID))
		// P0-3: AllowOverwrite defaults strictly to false so conflicts default to SKIP!
		a.extMCP.stagedOps = append(a.extMCP.stagedOps, mcpconfig.StagedOp{
			ID:             newStagedOpID(srv.ID, meta.ID, mcpconfig.ActionUpsert),
			Action:         mcpconfig.ActionUpsert,
			ManagedID:      srv.ID,
			ManagedRev:     srv.ManagedRev,
			TargetID:       meta.ID,
			FilePath:       filePath,
			RawName:        srv.Name,
			AllowOverwrite: false,
		})
		a.extMCP.stagedOpsRev++
		a.clearExternalMCPFrozenPreview()
	}
}

func (a *App) stageExternalMCPRemove(srv mcpconfig.ManagedServer, meta mcpconfig.TargetMeta, phys *mcpconfig.DiscoveredNode) {
	if phys == nil {
		return
	}
	if idx := a.findStagedOpIndex(srv.ID, meta.ID); idx >= 0 {
		a.extMCP.stagedOps = append(a.extMCP.stagedOps[:idx], a.extMCP.stagedOps[idx+1:]...)
	}
	delete(a.extMCP.skippedConflicts, extMCPConflictKey(srv.ID, meta.ID))
	a.extMCP.stagedOps = append(a.extMCP.stagedOps, mcpconfig.StagedOp{
		ID:                             newStagedOpID(srv.ID, meta.ID, mcpconfig.ActionRemove),
		Action:                         mcpconfig.ActionRemove,
		ManagedID:                      srv.ID,
		ManagedRev:                     srv.ManagedRev,
		TargetID:                       meta.ID,
		FilePath:                       phys.ConfigPath,
		RawName:                        phys.RawName,
		SourceNodeUID:                  phys.UID,
		ExpectedTargetDigest:           phys.ConfigDigest,
		ExpectedTargetCredentialDigest: phys.CredentialDigest,
		ExpectedRawNodeDigest:          phys.RawNodeDigest,
	})
	a.extMCP.stagedOpsRev++
	a.clearExternalMCPFrozenPreview()
	a.extMCP.statusMsg = fmt.Sprintf(a.tr("已暂存显式移除：%s → %s", "Staged explicit removal: %s → %s"), phys.RawName, a.externalMCPTargetLabel(meta.ID))
	a.extMCP.statusErr = ""
}

func (a *App) applyBuiltPreviewPlan(plan *mcpconfig.FrozenPreviewPlan, err error, home, proj string, catRev, stgRev uint64) error {
	if err != nil {
		a.extMCP.previewError = err.Error()
		return err
	}
	a.extMCP.frozenPlan = plan
	a.extMCP.frozenPlanHomeDir = home
	a.extMCP.frozenPlanWorkspaceRoot = proj
	a.extMCP.frozenPlanCatalogRev = catRev
	a.extMCP.frozenPlanStagedRev = stgRev
	a.extMCP.previewOpen = true
	if a.extMCP.previewSnippetExp == nil {
		a.extMCP.previewSnippetExp = map[string]bool{}
	}
	if !plan.Blocked && len(plan.Rows) > 0 && !plan.HasChanges {
		a.extMCP.previewNotice = a.tr("已核对 0 差异（幂等）", "Verified 0 diff (idempotent)")
	}
	return nil
}

// buildExternalMCPPreview builds a FrozenPreviewPlan synchronously from currently
// staged operations. Per P2-3, empty staged ops explicitly reports "no pending changes".
func (a *App) buildExternalMCPPreview() error {
	a.extMCP.previewError = ""
	a.extMCP.previewNotice = ""
	a.extMCP.lastRollback = nil
	a.extMCP.lastRollbackErr = ""

	if len(a.extMCP.stagedOps) == 0 {
		a.clearExternalMCPFrozenPreview()
		a.extMCP.previewOpen = true
		if len(a.extMCP.skippedConflicts) > 0 {
			a.extMCP.previewNotice = fmt.Sprintf(a.tr("已跳过 %d 项同名冲突，当前无待办变更", "Skipped %d conflict(s); no pending changes"), len(a.extMCP.skippedConflicts))
		} else {
			a.extMCP.previewNotice = a.tr("当前无待办变更", "No pending changes")
		}
		return nil
	}

	home := a.externalMCPHomeDir()
	proj := a.externalMCPProjectRoot()
	catRev := a.extMCP.managedCatalogRev
	stgRev := a.extMCP.stagedOpsRev
	plan, err := mcpconfig.BuildFrozenPreviewPlan(
		home,
		proj,
		a.managedMCPMap(),
		a.extMCP.stagedOps,
	)
	return a.applyBuiltPreviewPlan(plan, err, home, proj, catRev, stgRev)
}

// triggerBuildExternalMCPPreview builds a FrozenPreviewPlan off the UI thread when
// running with an async UI dispatcher (preventing UI stalls & duplicate submits),
// fenced by (workspaceGen, opSeq, managedCatalogRev, stagedOpsRev, home, proj) so
// revoked or superseded previews can never re-publish (R2).
func (a *App) triggerBuildExternalMCPPreview() {
	if a.extMCP.busy || a.winClosed.Load() {
		return
	}
	if len(a.extMCP.stagedOps) == 0 || !a.hasExternalMCPAsyncDispatcher() {
		_ = a.buildExternalMCPPreview()
		return
	}

	a.extMCP.previewError = ""
	a.extMCP.previewNotice = ""
	a.extMCP.lastRollback = nil
	a.extMCP.lastRollbackErr = ""
	a.extMCP.opSeq++
	opSeq := a.extMCP.opSeq
	wsGen := a.extMCP.workspaceGen
	catRev := a.extMCP.managedCatalogRev
	stgRev := a.extMCP.stagedOpsRev
	a.extMCP.busy = true
	a.extMCP.busyLabel = a.tr("正在生成冻结预览…", "Building frozen preview…")

	home := a.externalMCPHomeDir()
	proj := a.externalMCPProjectRoot()
	managed := a.managedMCPMap()
	ops := append([]mcpconfig.StagedOp(nil), a.extMCP.stagedOps...)

	go func() {
		plan, err := mcpconfig.BuildFrozenPreviewPlan(home, proj, managed, ops)
		a.postUI(func() {
			if a.extMCP.opSeq == opSeq {
				a.extMCP.busy = false
				a.extMCP.busyLabel = ""
			}
			if a.extMCP.workspaceGen != wsGen ||
				a.extMCP.opSeq != opSeq ||
				a.extMCP.managedCatalogRev != catRev ||
				a.extMCP.stagedOpsRev != stgRev ||
				a.externalMCPHomeDir() != home ||
				a.externalMCPProjectRoot() != proj {
				return
			}
			_ = a.applyBuiltPreviewPlan(plan, err, home, proj, catRev, stgRev)
		})
	}()
}

func (a *App) setPreviewRowConflictDecision(row mcpconfig.PreviewRow, decision string) {
	switch decision {
	case "skip":
		if idx := a.findStagedOpIndex(row.ManagedID, row.TargetID); idx >= 0 {
			a.extMCP.stagedOps = append(a.extMCP.stagedOps[:idx], a.extMCP.stagedOps[idx+1:]...)
		}
		if a.extMCP.skippedConflicts == nil {
			a.extMCP.skippedConflicts = map[string]bool{}
		}
		a.extMCP.skippedConflicts[extMCPConflictKey(row.ManagedID, row.TargetID)] = true
		a.extMCP.stagedOpsRev++
		a.clearExternalMCPFrozenPreview()
		a.triggerBuildExternalMCPPreview()
	case "overwrite":
		if idx := a.findStagedOpIndex(row.ManagedID, row.TargetID); idx >= 0 {
			op := &a.extMCP.stagedOps[idx]
			op.Action = mcpconfig.ActionUpsert
			op.AllowOverwrite = true
			// R1: bind the explicit overwrite confirmation to the exact target content
			// version the user reviewed so any later external edit revokes overwrite.
			op.ExpectedTargetDigest = row.ExpectedTargetDigest
			op.ExpectedTargetCredentialDigest = row.ExpectedTargetCredentialDigest
			op.PromoteConfirmed = false
			op.PromoteConfirmRev = 0
			op.PromoteConfirmTgt = ""
		}
		delete(a.extMCP.skippedConflicts, extMCPConflictKey(row.ManagedID, row.TargetID))
		a.extMCP.stagedOpsRev++
		a.clearExternalMCPFrozenPreview()
		a.triggerBuildExternalMCPPreview()
	case "pull":
		if idx := a.findStagedOpIndex(row.ManagedID, row.TargetID); idx >= 0 {
			op := &a.extMCP.stagedOps[idx]
			op.Action = mcpconfig.ActionPull
			op.AllowOverwrite = false
			op.FilePath = row.FilePath
			op.RawName = row.RawName
			op.ExpectedTargetDigest = ""
			op.ExpectedTargetCredentialDigest = ""
			op.PromoteConfirmed = false
			op.PromoteConfirmRev = 0
			op.PromoteConfirmTgt = ""
		}
		delete(a.extMCP.skippedConflicts, extMCPConflictKey(row.ManagedID, row.TargetID))
		a.extMCP.stagedOpsRev++
		a.clearExternalMCPFrozenPreview()
		a.triggerBuildExternalMCPPreview()
	}
}

func (a *App) confirmPreviewRowPromotion(opID string, managedRev int64, targetID mcpconfig.TargetID) error {
	if a.extMCP.frozenPlan == nil {
		return fmt.Errorf("no active frozen preview plan")
	}
	if err := a.extMCP.frozenPlan.ConfirmPromotion(opID, managedRev, targetID); err != nil {
		a.extMCP.previewError = err.Error()
		return err
	}
	for i := range a.extMCP.stagedOps {
		if a.extMCP.stagedOps[i].ID == opID {
			a.extMCP.stagedOps[i].PromoteConfirmed = true
			a.extMCP.stagedOps[i].PromoteConfirmRev = managedRev
			a.extMCP.stagedOps[i].PromoteConfirmTgt = targetID
			break
		}
	}
	a.extMCP.stagedOpsRev++
	a.extMCP.frozenPlanStagedRev = a.extMCP.stagedOpsRev
	a.extMCP.previewError = ""
	return nil
}

type extMCPApplyResult struct {
	hasPull       bool
	hasForward    bool
	pullSucceeded bool
	pullErr       error
	nextManaged   []mcpconfig.ManagedServer
	catalogVer    uint64
	pulledOpIDs   map[string]bool
	pulledKeys    map[string]bool
	batch         *mcpconfig.ApplyBatch
	applyErr      error
	nodeChanges   []ai.MCPConfigNodeChange
	discRes       extMCPDiscoveryResult
}

// prepareAndSaveFrozenPullRows validates ALL ready ActionPull rows strictly against
// their frozen row.PulledSpec / row.PulledProvenance and plan.FileSnapshots, then
// commits them transactionally against fresh on-disk records via
// config.ApplyPulledManagedMCPServers (P0-5, R3). If ANY pull row fails version,
// revision conflict, secret, or spec validation, it aborts with zero memory or disk
// mutation.
func prepareAndSaveFrozenPullRows(
	cfgPath string,
	currentManaged []mcpconfig.ManagedServer,
	plan *mcpconfig.FrozenPreviewPlan,
) ([]mcpconfig.ManagedServer, uint64, map[string]bool, map[string]bool, error) {
	byID := make(map[string]mcpconfig.ManagedServer, len(currentManaged))
	for _, srv := range currentManaged {
		byID[srv.ID] = srv
	}
	pulledOpIDs := make(map[string]bool)
	pulledKeys := make(map[string]bool)
	pulledManaged := make(map[string]bool)
	var updates []config.ManagedMCPPullUpdate

	for _, row := range plan.Rows {
		if row.Action != mcpconfig.ActionPull || row.Status != mcpconfig.RowReady {
			continue
		}
		if row.PulledSpec == nil {
			return nil, 0, nil, nil, fmt.Errorf("pull %s: 缺少冻结来源配置快照，请重新预览", row.RawName)
		}
		expected, hasSnap := plan.FileSnapshots[row.FilePath]
		if !hasSnap {
			return nil, 0, nil, nil, fmt.Errorf("pull %s: 缺少源文件快照版本，请重新预览", row.RawName)
		}
		curVer, err := mcpconfig.ReadFileVersion(row.FilePath)
		if err != nil {
			return nil, 0, nil, nil, fmt.Errorf("pull %s: %w", row.RawName, err)
		}
		if !curVer.Equal(expected) {
			return nil, 0, nil, nil, fmt.Errorf("pull %s: 源文件 %s 在预览后已被外部修改，请重新预览", row.RawName, row.FilePath)
		}

		existing, exists := byID[row.ManagedID]
		if !exists {
			return nil, 0, nil, nil, fmt.Errorf("pull %s: 托管记录 %s 不存在", row.RawName, row.ManagedID)
		}
		if pulledManaged[row.ManagedID] {
			return nil, 0, nil, nil, fmt.Errorf("pull %s: 同一托管记录不能同时从多个来源拉回", row.RawName)
		}
		expectedRev := row.ManagedRev
		if expectedRev <= 0 {
			expectedRev = existing.ManagedRev
		}
		if existing.ManagedRev != expectedRev {
			return nil, 0, nil, nil, fmt.Errorf("pull %s: 托管记录版本已变更（预览 rev %d，当前 rev %d），请重新预览", row.RawName, expectedRev, existing.ManagedRev)
		}

		pulledSpec := row.PulledSpec.Normalized()
		if strings.TrimSpace(pulledSpec.Name) == "" {
			pulledSpec.Name = strings.TrimSpace(row.RawName)
		}
		if strings.EqualFold(pulledSpec.Name, "gode") {
			return nil, 0, nil, nil, fmt.Errorf(`pull %s: 保留名 "gode" 不能拉回外部托管库`, row.RawName)
		}
		if leaks := mcpconfig.IsInternalGatewayLeak(pulledSpec); len(leaks) > 0 {
			return nil, 0, nil, nil, fmt.Errorf("pull %s: 禁止拉回 Gode 内部网关地址或内部令牌（%s：%s）", row.RawName, leaks[0].Field, leaks[0].Reason)
		}
		if issues := mcpconfig.AuditCredentials(pulledSpec); len(issues) > 0 {
			return nil, 0, nil, nil, fmt.Errorf("pull %s: 源配置含明文凭据，无法明文写入 settings.json（%s：%s），请先改为 ${ENV_VAR} 引用", row.RawName, issues[0].Field, issues[0].Reason)
		}
		if err := mcpconfig.ValidateServerSpec(pulledSpec); err != nil {
			return nil, 0, nil, nil, fmt.Errorf("pull %s: %w", row.RawName, err)
		}

		var prov *mcpconfig.Provenance
		if row.PulledProvenance != nil {
			prov = row.PulledProvenance.Clone()
			prov.ContentVersion = mcpconfig.ComputeConfigDigest(pulledSpec) + "/" + mcpconfig.ComputeCredentialDigest(pulledSpec)
		} else {
			prov = &mcpconfig.Provenance{
				FromScope:      row.PulledScope,
				SourceFile:     row.FilePath,
				ContentVersion: mcpconfig.ComputeConfigDigest(pulledSpec) + "/" + mcpconfig.ComputeCredentialDigest(pulledSpec),
			}
		}
		updates = append(updates, config.ManagedMCPPullUpdate{
			ID:          row.ManagedID,
			ExpectedRev: expectedRev,
			Spec:        pulledSpec,
			Provenance:  prov,
		})
		pulledManaged[row.ManagedID] = true
		if row.OpID != "" {
			pulledOpIDs[row.OpID] = true
		}
		pulledKeys[extMCPConflictKey(row.ManagedID, row.TargetID)] = true
	}

	if len(updates) == 0 {
		return nil, 0, nil, nil, nil
	}
	merged, ver, err := config.ApplyPulledManagedMCPServers(cfgPath, updates)
	if err != nil {
		return nil, 0, nil, nil, err
	}
	return merged, ver, pulledOpIDs, pulledKeys, nil
}

func executeFrozenApplyWork(
	cfgPath string,
	home string,
	proj string,
	backupDir string,
	managedSnap []mcpconfig.ManagedServer,
	plan *mcpconfig.FrozenPreviewPlan,
	hasPull bool,
	hasForward bool,
	mgrs []*ai.Manager,
	beforeWriteHook func(),
) extMCPApplyResult {
	res := extMCPApplyResult{
		hasPull:    hasPull,
		hasForward: hasForward,
	}

	// 1. Reverse pull rows: transactional all-or-nothing commit before any forward disk mutation.
	if hasPull {
		nextManaged, ver, pulledOpIDs, pulledKeys, err := prepareAndSaveFrozenPullRows(cfgPath, managedSnap, plan)
		if err != nil {
			res.pullErr = err
			return res
		}
		if nextManaged != nil {
			res.pullSucceeded = true
			res.nextManaged = nextManaged
			res.catalogVer = ver
			res.pulledOpIDs = pulledOpIDs
			res.pulledKeys = pulledKeys
		}
	}

	// 2. Forward file patches via mcpconfig.ApplyFrozenPlan.
	if hasForward {
		if beforeWriteHook != nil {
			beforeWriteHook()
		}
		batch, applyErr := mcpconfig.ApplyFrozenPlan(plan, mcpconfig.ApplyOptions{
			BackupDir: backupDir,
		})
		res.batch = batch
		res.applyErr = applyErr
		res.nodeChanges = buildMCPConfigNodeChanges(batch, nil, home, proj)
		notifyMCPManagersChanged(mgrs, res.nodeChanges)
	}

	res.discRes = runExternalMCPDiscoveryStatic(home, proj)
	return res
}

func (a *App) removeCommittedStagedOps(opIDs map[string]bool, conflictKeys map[string]bool) {
	if len(a.extMCP.stagedOps) > 0 && len(opIDs) > 0 {
		kept := make([]mcpconfig.StagedOp, 0, len(a.extMCP.stagedOps))
		removed := false
		for _, op := range a.extMCP.stagedOps {
			if opIDs[op.ID] {
				removed = true
				continue
			}
			kept = append(kept, op)
		}
		if removed {
			a.extMCP.stagedOps = kept
			a.extMCP.stagedOpsRev++
		}
	}
	for k := range conflictKeys {
		delete(a.extMCP.skippedConflicts, k)
	}
}

func (a *App) commitPulledManagedServers(nextManaged []mcpconfig.ManagedServer, catalogVer uint64, pulledOpIDs, pulledKeys map[string]bool) {
	a.applyManagedMCPCatalogUpdate(nextManaged, catalogVer, false)
	a.broadcastManagedMCPServers(nextManaged, catalogVer)
	// P2-5 / R2: immediately remove ONLY committed ActionPull ops by OpID so newly
	// appended staged ops survive and failed forwards never leave pulled ops staged.
	if len(a.extMCP.stagedOps) > 0 {
		kept := make([]mcpconfig.StagedOp, 0, len(a.extMCP.stagedOps))
		removed := false
		for _, op := range a.extMCP.stagedOps {
			if op.Action == mcpconfig.ActionPull {
				if op.ID != "" {
					if pulledOpIDs[op.ID] {
						removed = true
						continue
					}
				} else if pulledKeys[extMCPConflictKey(op.ManagedID, op.TargetID)] {
					removed = true
					continue
				}
			}
			kept = append(kept, op)
		}
		if removed {
			a.extMCP.stagedOps = kept
			a.extMCP.stagedOpsRev++
		}
	}
	for k := range pulledKeys {
		delete(a.extMCP.skippedConflicts, k)
	}
}

func batchHasTouchedFiles(b *mcpconfig.ApplyBatch) bool {
	if b == nil {
		return false
	}
	for _, att := range b.Attempts {
		for _, f := range att.Files {
			if f.Status == mcpconfig.FileApplySucceeded || f.Status == mcpconfig.FileApplyReplacedUnverified {
				return true
			}
		}
	}
	return false
}

func batchHasRollbackableFiles(b *mcpconfig.ApplyBatch) bool {
	if b == nil {
		return false
	}
	for _, att := range b.Attempts {
		for _, f := range att.Files {
			if f.Status == mcpconfig.FileApplySucceeded ||
				(f.Status == mcpconfig.FileApplyReplacedUnverified && f.CandidateSHA256 != "") {
				return true
			}
		}
	}
	return false
}

func collectCommittedForwardOpIDs(plan *mcpconfig.FrozenPreviewPlan) (map[string]bool, map[string]bool) {
	opIDs := make(map[string]bool)
	keys := make(map[string]bool)
	if plan == nil {
		return opIDs, keys
	}
	for _, row := range plan.Rows {
		if row.Action == mcpconfig.ActionPull {
			continue
		}
		if row.Status == mcpconfig.RowReady || row.Status == mcpconfig.RowNoOp {
			if row.OpID != "" {
				opIDs[row.OpID] = true
			}
			keys[extMCPConflictKey(row.ManagedID, row.TargetID)] = true
		}
	}
	return opIDs, keys
}

func (a *App) validateFrozenPlanForApply() (*mcpconfig.FrozenPreviewPlan, error) {
	plan := a.extMCP.frozenPlan
	if plan == nil {
		err := fmt.Errorf("%s", a.tr("请先生成冻结预览", "Build a frozen preview plan first"))
		a.extMCP.previewError = err.Error()
		return nil, err
	}
	if plan.Blocked {
		err := fmt.Errorf("%s", a.tr("当前预览包含阻断项或待二次确认项，无法应用", "Preview plan is blocked or awaits promotion confirmation"))
		a.extMCP.previewError = err.Error()
		return nil, err
	}
	if !plan.HasChanges {
		a.extMCP.previewNotice = a.tr("已核对 0 差异（幂等），未修改任何文件", "Verified 0 diff (idempotent); no files changed")
		return plan, nil
	}

	// R2 & D2: Verify preview provenance (home, projectRoot, stagedOpsRev, and every
	// referenced stagedOp + managed record ManagedRev) before executing any write so
	// stale or revoked plans can NEVER be applied, while unaffected previews stay usable
	// when an unrelated server changes in another workspace.
	stale := false
	if a.extMCP.frozenPlanHomeDir != a.externalMCPHomeDir() || a.extMCP.frozenPlanWorkspaceRoot != a.externalMCPProjectRoot() {
		stale = true
	}
	if a.extMCP.frozenPlanStagedRev != a.extMCP.stagedOpsRev {
		stale = true
	}
	if !stale {
		stagedByID := make(map[string]mcpconfig.StagedOp, len(a.extMCP.stagedOps))
		for _, op := range a.extMCP.stagedOps {
			stagedByID[op.ID] = op
		}
		managedByID := make(map[string]mcpconfig.ManagedServer, len(a.cfg.AI.ManagedMCPServers))
		for _, srv := range a.cfg.AI.ManagedMCPServers {
			managedByID[srv.ID] = srv
		}
		for _, row := range plan.Rows {
			if row.Status != mcpconfig.RowReady && row.Status != mcpconfig.RowNoOp {
				continue
			}
			op, ok := stagedByID[row.OpID]
			if !ok || op.Action != row.Action || op.ManagedID != row.ManagedID || op.TargetID != row.TargetID {
				stale = true
				break
			}
			// I5: Verify ManagedID & ManagedRev for ALL rows referencing a managed record —
			// including ActionRemove rows carrying ManagedID — while still permitting pure
			// physical removals with empty ManagedID.
			if row.ManagedID != "" {
				srv, exists := managedByID[row.ManagedID]
				if !exists || srv.ManagedRev != row.ManagedRev {
					stale = true
					break
				}
			}
		}
	}
	if stale {
		a.clearExternalMCPFrozenPreview()
		err := fmt.Errorf("%s", a.tr("冻结预览已过期（待办、托管库或工作区已变更），请重新生成预览后再应用", "Frozen preview is stale (staged ops, managed catalog, or workspace changed); rebuild preview before applying"))
		a.extMCP.previewError = err.Error()
		a.extMCP.statusErr = err.Error()
		return nil, err
	}
	return plan, nil
}

func (a *App) finishExternalMCPApply(proj, home string, plan *mcpconfig.FrozenPreviewPlan, res extMCPApplyResult, origMgrs []*ai.Manager, siblings []*App, createSeq, eventSeq, opDiscSeq uint64) error {
	if res.pullErr != nil {
		msg := a.formatManagedCatalogWriteError(res.pullErr)
		a.extMCP.previewError = msg
		a.extMCP.statusErr = msg
		return res.pullErr
	}

	if res.pullSucceeded {
		a.commitPulledManagedServers(res.nextManaged, res.catalogVer, res.pulledOpIDs, res.pulledKeys)
	}

	batchAccepted := true
	if res.hasForward {
		// P0-6, F2, H1 & I1: Do NOT overwrite an existing rollbackable lastBatch if this new apply
		// failed before touching any file; compare workspace batches by createSeq (and eventSeq
		// within the same batch), publishing (lastBatch, lastBatchPlan, lastRollback, retryReviewPlan) atomically.
		if res.batch != nil {
			if createSeq == 0 {
				createSeq, eventSeq = a.nextExternalMCPBatchCreateSeq()
			}
			st := &extMCPWorkspaceBatchState{
				createSeq:     createSeq,
				eventSeq:      eventSeq,
				lastBatch:     res.batch,
				lastBatchPlan: plan,
			}
			if res.applyErr != nil {
				st.lastApplyErr = res.applyErr.Error()
			}
			a.storeBatchByID(st)
			cur := a.snapshotCurrentBatchState()
			if (!a.lastBatchHasRollbackableFiles() || batchHasTouchedFiles(res.batch) || res.applyErr == nil) &&
				batchStateNewerOrEqual(st, cur) {
				batchAccepted = a.storeWorkspaceBatchState(proj, st)
				if batchAccepted {
					a.applyWorkspaceBatchState(st, workspaceBatchKey(proj))
				}
			} else {
				batchAccepted = false
			}
		}
		if len(res.nodeChanges) > 0 {
			a.notifyRebuiltCurrentManagerIfNeeded(proj, home, origMgrs, res.nodeChanges)
			a.ai.mcp.autoRefreshedSess = nil
		}
		if res.applyErr != nil {
			a.extMCP.previewError = res.applyErr.Error()
			a.extMCP.statusErr = res.applyErr.Error()
		} else {
			a.extMCP.previewError = ""
		}
	}

	a.publishExternalMCPDiskOpDiscovery(proj, home, opDiscSeq, batchAccepted, batchHasTouchedFiles(res.batch), res.discRes)

	if res.applyErr != nil {
		return res.applyErr
	}

	// R2: Remove ONLY committed OpIDs from stagedOps so any newly added ops survive!
	committedIDs, committedKeys := collectCommittedForwardOpIDs(plan)
	a.removeCommittedStagedOps(committedIDs, committedKeys)

	if a.extMCP.frozenPlan == plan || (a.extMCP.frozenPlan != nil && plan != nil && a.extMCP.frozenPlan.PlanID == plan.PlanID) {
		a.clearExternalMCPFrozenPreview()
	}
	a.extMCP.statusMsg = a.tr("已成功应用外部分发变更", "Applied external MCP distribution changes")
	a.extMCP.statusErr = ""
	return nil
}

// applyExternalMCPPreview executes the active FrozenPreviewPlan synchronously
// (used by headless unit tests). Live UI clicks use triggerApplyExternalMCPPreview.
func (a *App) applyExternalMCPPreview() error {
	plan, err := a.validateFrozenPlanForApply()
	if err != nil {
		return err
	}
	if !plan.HasChanges {
		return nil
	}

	var hasPull, hasForward bool
	for _, row := range plan.Rows {
		if row.Status != mcpconfig.RowReady {
			continue
		}
		if row.Action == mcpconfig.ActionPull {
			hasPull = true
		} else {
			hasForward = true
		}
	}

	home := a.externalMCPHomeDir()
	proj := a.externalMCPProjectRoot()
	createSeq, eventSeq := a.nextExternalMCPBatchCreateSeq()
	a.extMCP.discoverSeq++
	opDiscSeq := a.extMCP.discoverSeq
	mgrs, siblings := a.collectMCPNotifyTargets(home)
	res := executeFrozenApplyWork(
		a.cfgPath,
		home,
		proj,
		a.extMCP.backupDirOverride,
		cloneManagedServers(a.cfg.AI.ManagedMCPServers),
		plan,
		hasPull,
		hasForward,
		mgrs,
		a.extMCP.testBeforeDiskWriteHook,
	)
	notifySiblingAppsMCPConfigChanged(a, siblings, proj, home, mgrs, res.nodeChanges)
	return a.finishExternalMCPApply(proj, home, plan, res, mgrs, siblings, createSeq, eventSeq, opDiscSeq)
}

func (a *App) triggerApplyExternalMCPPreview() {
	if a.extMCP.busy || a.winClosed.Load() {
		return
	}
	if !a.hasExternalMCPAsyncDispatcher() {
		_ = a.applyExternalMCPPreview()
		return
	}
	plan, err := a.validateFrozenPlanForApply()
	if err != nil || !plan.HasChanges {
		return
	}
	var hasPull, hasForward bool
	for _, row := range plan.Rows {
		if row.Status != mcpconfig.RowReady {
			continue
		}
		if row.Action == mcpconfig.ActionPull {
			hasPull = true
		} else {
			hasForward = true
		}
	}

	a.extMCP.opSeq++
	opSeq := a.extMCP.opSeq
	wsGen := a.extMCP.workspaceGen
	createSeq, eventSeq := a.nextExternalMCPBatchCreateSeq()
	a.extMCP.discoverSeq++
	opDiscSeq := a.extMCP.discoverSeq
	a.extMCP.busy = true
	a.extMCP.busyLabel = a.tr("正在应用外部分发变更…", "Applying external MCP changes…")

	cfgPath := a.cfgPath
	home := a.externalMCPHomeDir()
	proj := a.externalMCPProjectRoot()
	backupDir := a.extMCP.backupDirOverride
	managedSnap := cloneManagedServers(a.cfg.AI.ManagedMCPServers)
	mgrs, siblings := a.collectMCPNotifyTargets(home)
	beforeWriteHook := a.extMCP.testBeforeDiskWriteHook

	go func() {
		res := executeFrozenApplyWork(cfgPath, home, proj, backupDir, managedSnap, plan, hasPull, hasForward, mgrs, beforeWriteHook)
		// J2: Notify living sibling windows directly from the worker goroutine so
		// closing the initiator window mid-flight never strands rebuilt sibling Managers.
		notifySiblingAppsMCPConfigChanged(a, siblings, proj, home, mgrs, res.nodeChanges)
		a.postUI(func() {
			if a.extMCP.opSeq == opSeq {
				a.extMCP.busy = false
				a.extMCP.busyLabel = ""
			}
			if a.extMCP.workspaceGen != wsGen {
				// R2, F2, G2, I1 & I2: Workspace switched mid-flight (A -> B or A -> B -> A).
				// Archive under originating root by createSeq, notify any rebuilt current Manager
				// regardless of whether we bounced back to A or stayed on B, and publish discovery!
				if res.pullSucceeded {
					a.commitPulledManagedServers(res.nextManaged, res.catalogVer, res.pulledOpIDs, res.pulledKeys)
				}
				batchAccepted := false
				if res.hasForward && res.batch != nil {
					prev := a.extMCP.batchesByRoot[workspaceBatchKey(proj)]
					prevHasRollback := prev != nil && batchHasRollbackableFiles(prev.lastBatch)
					if !prevHasRollback || batchHasTouchedFiles(res.batch) || res.applyErr == nil {
						st := &extMCPWorkspaceBatchState{
							createSeq:     createSeq,
							eventSeq:      eventSeq,
							lastBatch:     res.batch,
							lastBatchPlan: plan,
						}
						if res.applyErr != nil {
							st.lastApplyErr = res.applyErr.Error()
						}
						batchAccepted = a.syncWorkspaceBatchIfCurrent(proj, st)
					}
					if len(res.nodeChanges) > 0 {
						a.ai.mcp.autoRefreshedSess = nil
					}
				}
				if res.pullErr == nil && res.applyErr == nil {
					committedIDs, committedKeys := collectCommittedForwardOpIDs(plan)
					a.removeCommittedStagedOps(committedIDs, committedKeys)
				}
				if workspaceBatchKey(a.externalMCPProjectRoot()) == workspaceBatchKey(proj) {
					a.notifyRebuiltCurrentManagerIfNeeded(proj, home, mgrs, res.nodeChanges)
					a.publishExternalMCPDiskOpDiscovery(proj, home, opDiscSeq, batchAccepted, batchHasTouchedFiles(res.batch), res.discRes)
				} else {
					a.reconcileCurrentWindowAfterCrossRootSharedChange(proj, home, mgrs, res.nodeChanges)
				}
				return
			}
			_ = a.finishExternalMCPApply(proj, home, plan, res, mgrs, siblings, createSeq, eventSeq, opDiscSeq)
		})
	}()
}

func (a *App) failedFilesInLastBatch() []string {
	b := a.extMCP.lastBatch
	if b == nil || len(b.Attempts) == 0 {
		return nil
	}
	last := b.Attempts[len(b.Attempts)-1]
	var failed []string
	for _, f := range last.Files {
		if f.Status == mcpconfig.FileApplyFailed {
			failed = append(failed, f.FilePath)
		}
	}
	return failed
}

func (a *App) lastBatchHasRollbackableFiles() bool {
	return batchHasRollbackableFiles(a.extMCP.lastBatch)
}

type extMCPRetryResult struct {
	preErr      error
	blockedPlan *mcpconfig.FrozenPreviewPlan // R1: presented to user for explicit re-confirmation
	allNoOp     bool
	batch       *mcpconfig.ApplyBatch
	applyErr    error
	nodeChanges []ai.MCPConfigNodeChange
	discRes     extMCPDiscoveryResult
}

func executeRetryFailedWork(
	home string,
	proj string,
	backupDir string,
	managedMap map[string]mcpconfig.ManagedServer,
	batchCopy *mcpconfig.ApplyBatch,
	lastBatchPlan *mcpconfig.FrozenPreviewPlan,
	mgrs []*ai.Manager,
) extMCPRetryResult {
	retryPlan, err := mcpconfig.BuildRetryPlanForBatch(home, proj, managedMap, batchCopy, lastBatchPlan)
	if err != nil {
		return extMCPRetryResult{preErr: err}
	}
	if retryPlan.Blocked {
		return extMCPRetryResult{
			preErr:      fmt.Errorf("重试计划需重新核对并确认（已保留原批次历史）：%s", strings.Join(retryPlan.BlockReasons, "; ")),
			blockedPlan: retryPlan,
		}
	}

	allNoOp := len(retryPlan.Rows) > 0
	for _, r := range retryPlan.Rows {
		if r.Status != mcpconfig.RowNoOp {
			allNoOp = false
			break
		}
	}

	updatedBatch, applyErr := mcpconfig.ApplyFrozenPlan(retryPlan, mcpconfig.ApplyOptions{
		BackupDir:     backupDir,
		ExistingBatch: batchCopy,
	})
	nodeChanges := buildMCPConfigNodeChanges(updatedBatch, nil, home, proj)
	notifyMCPManagersChanged(mgrs, nodeChanges)
	discRes := runExternalMCPDiscoveryStatic(home, proj)
	return extMCPRetryResult{
		allNoOp:     allNoOp,
		batch:       updatedBatch,
		applyErr:    applyErr,
		nodeChanges: nodeChanges,
		discRes:     discRes,
	}
}

func (a *App) finishExternalMCPRetry(proj, home, origBatchID string, origPlan *mcpconfig.FrozenPreviewPlan, res extMCPRetryResult, origMgrs []*ai.Manager, siblings []*App, createSeq, eventSeq, opDiscSeq uint64) error {
	sameVisibleBatch := a.extMCP.lastBatch != nil && a.extMCP.lastBatch.BatchID == origBatchID
	origCreate := a.batchCreateSeqForID(origBatchID, createSeq)
	if res.preErr != nil {
		// P0-6, R1, H1 & I1: always archive retryReviewPlan under origBatchID first,
		// and only display on visible UI when origBatchID is still the visible batch!
		if prev := a.extMCP.batchesByID[origBatchID]; prev != nil && prev.eventSeq <= eventSeq {
			cp := *prev
			cp.createSeq = origCreate
			cp.eventSeq = eventSeq
			cp.retryReviewPlan = res.blockedPlan
			cp.lastApplyErr = res.preErr.Error()
			a.storeBatchByID(&cp)
		}
		if sameVisibleBatch {
			a.extMCP.retryReviewPlan = res.blockedPlan
			a.extMCP.lastApplyErr = res.preErr.Error()
			a.extMCP.statusErr = res.preErr.Error()
			if eventSeq > a.extMCP.activeBatchEventSeq {
				a.extMCP.activeBatchEventSeq = eventSeq
			}
			if st := a.snapshotCurrentBatchState(); st != nil {
				st.createSeq = origCreate
				a.storeWorkspaceBatchState(proj, st)
			}
		}
		return res.preErr
	}
	if len(res.nodeChanges) > 0 {
		a.notifyRebuiltCurrentManagerIfNeeded(proj, home, origMgrs, res.nodeChanges)
		a.ai.mcp.autoRefreshedSess = nil
	}
	batchAccepted := false
	if res.batch != nil {
		if eventSeq == 0 {
			eventSeq = a.nextExternalMCPBatchEventSeq()
		}
		st := &extMCPWorkspaceBatchState{
			createSeq:     origCreate,
			eventSeq:      eventSeq,
			lastBatch:     res.batch,
			lastBatchPlan: origPlan,
		}
		if res.applyErr != nil {
			st.lastApplyErr = res.applyErr.Error()
		}
		a.storeBatchByID(st)
		if sameVisibleBatch {
			batchAccepted = a.storeWorkspaceBatchState(proj, st)
			if batchAccepted {
				a.applyWorkspaceBatchState(st, workspaceBatchKey(proj))
			}
		}
	}
	a.publishExternalMCPDiskOpDiscovery(proj, home, opDiscSeq, batchAccepted, batchHasTouchedFiles(res.batch), res.discRes)
	if res.applyErr != nil {
		if sameVisibleBatch {
			a.extMCP.statusErr = res.applyErr.Error()
		}
		return res.applyErr
	}
	if sameVisibleBatch {
		a.extMCP.statusErr = ""
		// Only clear the active preview/staged ops when it belonged to the retried batch,
		// never wiping an unrelated newer draft/preview (P0-6, R2).
		if a.extMCP.frozenPlan != nil && a.extMCP.lastBatch != nil && a.extMCP.frozenPlan.PlanID == a.extMCP.lastBatch.PlanID {
			committedIDs, committedKeys := collectCommittedForwardOpIDs(a.extMCP.frozenPlan)
			a.removeCommittedStagedOps(committedIDs, committedKeys)
			a.clearExternalMCPFrozenPreview()
		}
		if res.allNoOp {
			a.extMCP.statusMsg = a.tr("失败项目标已满足期望状态，无需重试（已结案）", "Failed target already satisfies desired state; closed out without rewriting")
		} else {
			a.extMCP.statusMsg = a.tr("失败项重试全部成功", "Retried failed files successfully")
		}
	}
	return nil
}

// stageRetryBlockedPlanAsNewPreview stages fresh operations from a blocked R1 retry
// review plan so the user can review the updated disk diff and explicitly confirm a
// new FrozenPreviewPlan without losing the previous batch's rollback history.
func (a *App) stageRetryBlockedPlanAsNewPreview() error {
	rp := a.extMCP.retryReviewPlan
	if rp == nil || len(rp.Rows) == 0 {
		return fmt.Errorf("%s", a.tr("当前没有待复核的重试计划", "No blocked retry plan to review"))
	}
	managedByID := a.managedMCPMap()
	for _, row := range rp.Rows {
		if row.Status == mcpconfig.RowNoOp {
			continue
		}
		if idx := a.findStagedOpIndex(row.ManagedID, row.TargetID); idx >= 0 {
			a.extMCP.stagedOps = append(a.extMCP.stagedOps[:idx], a.extMCP.stagedOps[idx+1:]...)
		}
		delete(a.extMCP.skippedConflicts, extMCPConflictKey(row.ManagedID, row.TargetID))

		managedRev := row.ManagedRev
		if srv, ok := managedByID[row.ManagedID]; ok {
			managedRev = srv.ManagedRev
		}
		op := mcpconfig.StagedOp{
			ID:         newStagedOpID(row.ManagedID, row.TargetID, row.Action),
			Action:     row.Action,
			ManagedID:  row.ManagedID,
			ManagedRev: managedRev,
			TargetID:   row.TargetID,
			FilePath:   row.FilePath,
			RawName:    row.RawName,
		}
		if row.Action == mcpconfig.ActionRemove {
			// Bind removal to the newly observed full raw node & spec digests so user reviews & confirms it (F1).
			op.ExpectedTargetDigest = row.ExpectedTargetDigest
			op.ExpectedTargetCredentialDigest = row.ExpectedTargetCredentialDigest
			op.ExpectedRawNodeDigest = row.ExpectedRawNodeDigest
		} else {
			// Upsert starts with AllowOverwrite=false (default SKIP) until user explicitly re-confirms.
			op.AllowOverwrite = false
		}
		a.extMCP.stagedOps = append(a.extMCP.stagedOps, op)
	}
	a.extMCP.retryReviewPlan = nil
	a.extMCP.stagedOpsRev++
	a.clearExternalMCPFrozenPreview()
	a.triggerBuildExternalMCPPreview()
	return nil
}

// retryFailedExternalMCPBatch builds a dedicated retry plan via BuildRetryPlanForBatch
// from ONLY the exact failed (FilePath, RawName, Action, ManagedID) operations in
// lastBatch, never executing unrelated plans or wiping lastBatch on failure (P0-6, R1).
func (a *App) retryFailedExternalMCPBatch() error {
	if a.extMCP.lastBatch == nil {
		err := fmt.Errorf("%s", a.tr("缺少可重试的应用批次", "No retryable apply batch"))
		a.extMCP.lastApplyErr = err.Error()
		return err
	}
	origBatchID := a.extMCP.lastBatch.BatchID
	if a.isBatchOpInFlight(origBatchID) {
		err := fmt.Errorf("%s", a.tr("该批次仍有进行中的重试/回滚操作，请等待完成后再试", "An operation for this batch is already in progress; wait for it to finish"))
		a.extMCP.lastApplyErr = err.Error()
		a.extMCP.statusErr = err.Error()
		return err
	}
	home := a.externalMCPHomeDir()
	proj := a.externalMCPProjectRoot()
	latestBatch, origPlan := a.latestBatchSnapshotForID(origBatchID)
	origCreate := a.batchCreateSeqForID(origBatchID, a.extMCP.activeBatchCreateSeq)
	eventSeq := a.nextExternalMCPBatchEventSeq()
	a.extMCP.discoverSeq++
	opDiscSeq := a.extMCP.discoverSeq
	mgrs, siblings := a.collectMCPNotifyTargets(home)
	res := executeRetryFailedWork(
		home,
		proj,
		a.extMCP.backupDirOverride,
		a.managedMCPMap(),
		cloneApplyBatch(latestBatch),
		origPlan,
		mgrs,
	)
	notifySiblingAppsMCPConfigChanged(a, siblings, proj, home, mgrs, res.nodeChanges)
	return a.finishExternalMCPRetry(proj, home, origBatchID, origPlan, res, mgrs, siblings, origCreate, eventSeq, opDiscSeq)
}

func (a *App) triggerRetryFailedExternalMCPBatch() {
	if a.extMCP.busy || a.winClosed.Load() {
		return
	}
	if a.extMCP.lastBatch != nil && a.isBatchOpInFlight(a.extMCP.lastBatch.BatchID) {
		msg := a.tr("该批次仍有进行中的重试/回滚操作，请等待完成后再试", "An operation for this batch is already in progress; wait for it to finish")
		a.extMCP.lastApplyErr = msg
		a.extMCP.statusErr = msg
		return
	}
	if !a.hasExternalMCPAsyncDispatcher() || a.extMCP.lastBatch == nil {
		_ = a.retryFailedExternalMCPBatch()
		return
	}

	a.extMCP.opSeq++
	opSeq := a.extMCP.opSeq
	wsGen := a.extMCP.workspaceGen
	origBatchID := a.extMCP.lastBatch.BatchID
	latestBatch, lastBatchPlan := a.latestBatchSnapshotForID(origBatchID)
	batchCopy := cloneApplyBatch(latestBatch)
	origCreate := a.batchCreateSeqForID(origBatchID, a.extMCP.activeBatchCreateSeq)
	eventSeq := a.nextExternalMCPBatchEventSeq()
	a.extMCP.discoverSeq++
	opDiscSeq := a.extMCP.discoverSeq
	a.setBatchOpInFlight(origBatchID, true)
	a.extMCP.busy = true
	a.extMCP.busyLabel = a.tr("正在重试失败项…", "Retrying failed operations…")

	home := a.externalMCPHomeDir()
	proj := a.externalMCPProjectRoot()
	backupDir := a.extMCP.backupDirOverride
	managedMap := a.managedMCPMap()
	mgrs, siblings := a.collectMCPNotifyTargets(home)

	go func() {
		res := executeRetryFailedWork(home, proj, backupDir, managedMap, batchCopy, lastBatchPlan, mgrs)
		// J2: Notify living sibling windows off the initiator's UI callback.
		notifySiblingAppsMCPConfigChanged(a, siblings, proj, home, mgrs, res.nodeChanges)
		a.postUI(func() {
			a.setBatchOpInFlight(origBatchID, false)
			if a.extMCP.opSeq == opSeq {
				a.extMCP.busy = false
				a.extMCP.busyLabel = ""
			}
			if a.extMCP.workspaceGen != wsGen {
				if res.batch != nil {
					st := &extMCPWorkspaceBatchState{
						createSeq:     origCreate,
						eventSeq:      eventSeq,
						lastBatch:     res.batch,
						lastBatchPlan: lastBatchPlan,
					}
					if res.applyErr != nil {
						st.lastApplyErr = res.applyErr.Error()
					}
					a.storeBatchByID(st)
					batchAccepted := false
					if prev := a.extMCP.batchesByRoot[workspaceBatchKey(proj)]; prev == nil ||
						(prev.lastBatch != nil && prev.lastBatch.BatchID == origBatchID) {
						batchAccepted = a.syncWorkspaceBatchIfCurrent(proj, st)
					}
					if len(res.nodeChanges) > 0 {
						a.ai.mcp.autoRefreshedSess = nil
					}
					if workspaceBatchKey(a.externalMCPProjectRoot()) == workspaceBatchKey(proj) {
						a.notifyRebuiltCurrentManagerIfNeeded(proj, home, mgrs, res.nodeChanges)
						a.publishExternalMCPDiskOpDiscovery(proj, home, opDiscSeq, batchAccepted, batchHasTouchedFiles(res.batch), res.discRes)
					} else {
						a.reconcileCurrentWindowAfterCrossRootSharedChange(proj, home, mgrs, res.nodeChanges)
					}
				} else if res.preErr != nil && res.blockedPlan != nil {
					// I1: Always archive blocked retry review under origBatchID first,
					// then sync visible root archive only if origBatchID is still the root's batch.
					if prevID := a.extMCP.batchesByID[origBatchID]; prevID != nil && prevID.eventSeq <= eventSeq {
						cp := *prevID
						cp.createSeq = origCreate
						cp.eventSeq = eventSeq
						cp.retryReviewPlan = res.blockedPlan
						cp.lastApplyErr = res.preErr.Error()
						a.storeBatchByID(&cp)
					}
					if prev := a.extMCP.batchesByRoot[workspaceBatchKey(proj)]; prev != nil &&
						prev.eventSeq <= eventSeq &&
						prev.lastBatch != nil &&
						prev.lastBatch.BatchID == origBatchID {
						cp := *prev
						cp.createSeq = origCreate
						cp.eventSeq = eventSeq
						cp.retryReviewPlan = res.blockedPlan
						cp.lastApplyErr = res.preErr.Error()
						a.syncWorkspaceBatchIfCurrent(proj, &cp)
					}
				}
				return
			}
			_ = a.finishExternalMCPRetry(proj, home, origBatchID, lastBatchPlan, res, mgrs, siblings, origCreate, eventSeq, opDiscSeq)
		})
	}()
}

type extMCPRollbackResult struct {
	report      *mcpconfig.RollbackReport
	err         error
	nodeChanges []ai.MCPConfigNodeChange
	discRes     extMCPDiscoveryResult
}

func executeRollbackWork(
	home string,
	proj string,
	batchCopy *mcpconfig.ApplyBatch,
	mgrs []*ai.Manager,
) extMCPRollbackResult {
	report, err := mcpconfig.RollbackBatch(batchCopy)
	nodeChanges := buildMCPConfigNodeChanges(batchCopy, report, home, proj)
	notifyMCPManagersChanged(mgrs, nodeChanges)
	discRes := runExternalMCPDiscoveryStatic(home, proj)
	return extMCPRollbackResult{
		report:      report,
		err:         err,
		nodeChanges: nodeChanges,
		discRes:     discRes,
	}
}

func (a *App) finishExternalMCPRollback(proj, home, origBatchID string, res extMCPRollbackResult, origMgrs []*ai.Manager, siblings []*App, createSeq, eventSeq, opDiscSeq uint64) (*mcpconfig.RollbackReport, error) {
	sameVisibleBatch := a.extMCP.lastBatch != nil && a.extMCP.lastBatch.BatchID == origBatchID
	origCreate := a.batchCreateSeqForID(origBatchID, createSeq)
	if prev := a.extMCP.batchesByID[origBatchID]; prev != nil && prev.eventSeq <= eventSeq {
		cp := *prev
		cp.createSeq = origCreate
		cp.eventSeq = eventSeq
		cp.lastRollback = res.report
		if res.err != nil {
			cp.lastRollbackErr = res.err.Error()
		} else {
			cp.lastRollbackErr = ""
		}
		a.storeBatchByID(&cp)
	}
	if len(res.nodeChanges) > 0 {
		a.notifyRebuiltCurrentManagerIfNeeded(proj, home, origMgrs, res.nodeChanges)
		a.ai.mcp.autoRefreshedSess = nil
	}
	batchAccepted := false
	if sameVisibleBatch {
		if eventSeq > a.extMCP.activeBatchEventSeq {
			a.extMCP.activeBatchEventSeq = eventSeq
		}
		a.extMCP.lastRollback = res.report
		if res.err != nil {
			a.extMCP.lastRollbackErr = res.err.Error()
			a.extMCP.statusErr = res.err.Error()
		} else {
			a.extMCP.lastRollbackErr = ""
			a.extMCP.previewNotice = ""
			a.extMCP.statusMsg = a.tr("已执行条件回滚（仅作用于配置文件，已跳过外部改动文件）", "Conditional file rollback completed (runtime state untouched)")
			a.extMCP.statusErr = ""
		}
		if st := a.snapshotCurrentBatchState(); st != nil {
			st.createSeq = origCreate
			batchAccepted = a.storeWorkspaceBatchState(proj, st)
		}
	}
	a.publishExternalMCPDiskOpDiscovery(proj, home, opDiscSeq, batchAccepted, rollbackReportTouchedDisk(res.report), res.discRes)
	if res.err != nil {
		return res.report, res.err
	}
	return res.report, nil
}

// rollbackLastExternalMCPBatch conditionally rolls back config files modified by
// lastBatch, skipping any file modified externally and notifying node-granular changes
// across all affected workspace windows (P0-7, R7, H1, I1, J1, J2).
func (a *App) rollbackLastExternalMCPBatch() (*mcpconfig.RollbackReport, error) {
	if a.extMCP.lastBatch == nil {
		err := fmt.Errorf("%s", a.tr("当前没有可回滚的应用批次", "No apply batch available to roll back"))
		a.extMCP.lastRollbackErr = err.Error()
		return nil, err
	}
	origBatchID := a.extMCP.lastBatch.BatchID
	if a.isBatchOpInFlight(origBatchID) {
		err := fmt.Errorf("%s", a.tr("该批次仍有进行中的重试/回滚操作，请等待完成后再试", "An operation for this batch is already in progress; wait for it to finish"))
		a.extMCP.lastRollbackErr = err.Error()
		a.extMCP.statusErr = err.Error()
		return nil, err
	}
	home := a.externalMCPHomeDir()
	proj := a.externalMCPProjectRoot()
	latestBatch, _ := a.latestBatchSnapshotForID(origBatchID)
	origCreate := a.batchCreateSeqForID(origBatchID, a.extMCP.activeBatchCreateSeq)
	eventSeq := a.nextExternalMCPBatchEventSeq()
	a.extMCP.discoverSeq++
	opDiscSeq := a.extMCP.discoverSeq
	mgrs, siblings := a.collectMCPNotifyTargets(home)
	res := executeRollbackWork(
		home,
		proj,
		cloneApplyBatch(latestBatch),
		mgrs,
	)
	notifySiblingAppsMCPConfigChanged(a, siblings, proj, home, mgrs, res.nodeChanges)
	return a.finishExternalMCPRollback(proj, home, origBatchID, res, mgrs, siblings, origCreate, eventSeq, opDiscSeq)
}

func (a *App) triggerRollbackLastExternalMCPBatch() {
	if a.extMCP.busy || a.winClosed.Load() {
		return
	}
	if a.extMCP.lastBatch != nil && a.isBatchOpInFlight(a.extMCP.lastBatch.BatchID) {
		msg := a.tr("该批次仍有进行中的重试/回滚操作，请等待完成后再试", "An operation for this batch is already in progress; wait for it to finish")
		a.extMCP.lastRollbackErr = msg
		a.extMCP.statusErr = msg
		return
	}
	if !a.hasExternalMCPAsyncDispatcher() || a.extMCP.lastBatch == nil {
		_, _ = a.rollbackLastExternalMCPBatch()
		return
	}

	a.extMCP.opSeq++
	opSeq := a.extMCP.opSeq
	wsGen := a.extMCP.workspaceGen
	origBatchID := a.extMCP.lastBatch.BatchID
	latestBatch, _ := a.latestBatchSnapshotForID(origBatchID)
	batchCopy := cloneApplyBatch(latestBatch)
	origCreate := a.batchCreateSeqForID(origBatchID, a.extMCP.activeBatchCreateSeq)
	eventSeq := a.nextExternalMCPBatchEventSeq()
	a.extMCP.discoverSeq++
	opDiscSeq := a.extMCP.discoverSeq
	a.setBatchOpInFlight(origBatchID, true)
	a.extMCP.busy = true
	a.extMCP.busyLabel = a.tr("正在执行条件回滚…", "Rolling back batch files…")

	home := a.externalMCPHomeDir()
	proj := a.externalMCPProjectRoot()
	mgrs, siblings := a.collectMCPNotifyTargets(home)

	go func() {
		res := executeRollbackWork(home, proj, batchCopy, mgrs)
		// J2: Notify living sibling windows off the initiator's UI callback.
		notifySiblingAppsMCPConfigChanged(a, siblings, proj, home, mgrs, res.nodeChanges)
		a.postUI(func() {
			a.setBatchOpInFlight(origBatchID, false)
			if a.extMCP.opSeq == opSeq {
				a.extMCP.busy = false
				a.extMCP.busyLabel = ""
			}
			if a.extMCP.workspaceGen != wsGen {
				if prev := a.extMCP.batchesByID[origBatchID]; prev != nil && prev.eventSeq <= eventSeq {
					cp := *prev
					cp.createSeq = origCreate
					cp.eventSeq = eventSeq
					cp.lastRollback = res.report
					if res.err != nil {
						cp.lastRollbackErr = res.err.Error()
					} else {
						cp.lastRollbackErr = ""
					}
					a.storeBatchByID(&cp)
				}
				batchAccepted := false
				if st := a.extMCP.batchesByRoot[workspaceBatchKey(proj)]; st != nil &&
					st.eventSeq <= eventSeq &&
					st.lastBatch != nil &&
					st.lastBatch.BatchID == origBatchID {
					cp := *st
					cp.createSeq = origCreate
					cp.eventSeq = eventSeq
					cp.lastRollback = res.report
					if res.err != nil {
						cp.lastRollbackErr = res.err.Error()
					} else {
						cp.lastRollbackErr = ""
					}
					batchAccepted = a.syncWorkspaceBatchIfCurrent(proj, &cp)
				}
				if len(res.nodeChanges) > 0 {
					a.ai.mcp.autoRefreshedSess = nil
				}
				if workspaceBatchKey(a.externalMCPProjectRoot()) == workspaceBatchKey(proj) {
					a.notifyRebuiltCurrentManagerIfNeeded(proj, home, mgrs, res.nodeChanges)
					a.publishExternalMCPDiskOpDiscovery(proj, home, opDiscSeq, batchAccepted, rollbackReportTouchedDisk(res.report), res.discRes)
				} else {
					a.reconcileCurrentWindowAfterCrossRootSharedChange(proj, home, mgrs, res.nodeChanges)
				}
				return
			}
			_, _ = a.finishExternalMCPRollback(proj, home, origBatchID, res, mgrs, siblings, origCreate, eventSeq, opDiscSeq)
		})
	}()
}

func inferClientIDFromConfigPath(filePath string) string {
	low := strings.ToLower(filepath.ToSlash(filePath))
	switch {
	case strings.Contains(low, ".claude.json") || strings.HasSuffix(low, "/.mcp.json") || low == ".mcp.json":
		return "claude"
	case strings.Contains(low, ".codex/"):
		return "codex"
	case strings.Contains(low, ".cursor/"):
		return "cursor"
	case strings.Contains(low, ".gemini/"):
		return "antigravity"
	default:
		return ""
	}
}

func inferProjectRootForConfigNode(scope mcpconfig.Scope, cfgPath, projectRoot string) string {
	if scope == mcpconfig.ScopeProject || scope == mcpconfig.ScopeLocal {
		if strings.TrimSpace(projectRoot) != "" {
			return filepath.Clean(projectRoot)
		}
	}
	if strings.EqualFold(filepath.Base(cfgPath), ".mcp.json") {
		return filepath.Clean(filepath.Dir(cfgPath))
	}
	return ""
}

// buildMCPConfigNodeChanges extracts exact node-granular ai.MCPConfigNodeChange items
// from FileApplyRecord.AppliedNodes (on apply/retry) or RollbackFileResult.AppliedNodes
// (on conditional rollback), including ProjectRoot for project/local scopes so
// NotifyMCPConfigNodesChanged can apply effective-source precedence (P0-7, R7).
func buildMCPConfigNodeChanges(batch *mcpconfig.ApplyBatch, rollback *mcpconfig.RollbackReport, homeDir, projectRoot string) []ai.MCPConfigNodeChange {
	type changeKey struct {
		clientID    string
		scope       string
		configPath  string
		projectRoot string
		rawName     string
		deleted     bool
		reverify    bool
	}
	seen := make(map[changeKey]bool)
	var changes []ai.MCPConfigNodeChange

	appendNodes := func(filePath string, nodes []mcpconfig.AppliedNodeRef, forceDeleted *bool, reverify bool) {
		if len(nodes) == 0 {
			cid := inferClientIDFromConfigPath(filePath)
			if cid == "" {
				return
			}
			del := false
			if forceDeleted != nil {
				del = *forceDeleted
			}
			scope := ""
			if strings.EqualFold(filepath.Base(filePath), ".mcp.json") {
				scope = string(mcpconfig.ScopeProject)
			}
			pRoot := inferProjectRootForConfigNode(mcpconfig.Scope(scope), filePath, projectRoot)
			k := changeKey{clientID: cid, scope: scope, configPath: filePath, projectRoot: pRoot, deleted: del, reverify: reverify}
			if !seen[k] {
				seen[k] = true
				changes = append(changes, ai.MCPConfigNodeChange{
					ClientID:       cid,
					Scope:          scope,
					ConfigPath:     filePath,
					ProjectRoot:    pRoot,
					HomeDir:        homeDir,
					Deleted:        del,
					ReverifySource: reverify,
				})
			}
			return
		}
		for _, n := range nodes {
			cid := strings.TrimSpace(n.ClientID)
			if cid == "" {
				cid = inferClientIDFromConfigPath(n.FilePath)
			}
			if cid == "" {
				cid = inferClientIDFromConfigPath(filePath)
			}
			cfgPath := strings.TrimSpace(n.FilePath)
			if cfgPath == "" {
				cfgPath = filePath
			}
			del := n.Action == mcpconfig.ActionRemove
			if forceDeleted != nil {
				del = *forceDeleted
			}
			pRoot := inferProjectRootForConfigNode(n.Scope, cfgPath, projectRoot)
			k := changeKey{
				clientID:    cid,
				scope:       string(n.Scope),
				configPath:  cfgPath,
				projectRoot: pRoot,
				rawName:     strings.TrimSpace(n.RawName),
				deleted:     del,
				reverify:    reverify,
			}
			if seen[k] {
				continue
			}
			seen[k] = true
			changes = append(changes, ai.MCPConfigNodeChange{
				ClientID:       k.clientID,
				Scope:          k.scope,
				ConfigPath:     k.configPath,
				ProjectRoot:    k.projectRoot,
				HomeDir:        homeDir,
				RawName:        k.rawName,
				Deleted:        k.deleted,
				ReverifySource: k.reverify,
			})
		}
	}

	if rollback != nil {
		for _, r := range rollback.Files {
			switch r.Status {
			case mcpconfig.RollbackRestored:
				// H6: Restoring an existing file may remove a newly upserted project node
				// (re-exposing user scope) or revert a modified node's metadata.
				del := false
				appendNodes(r.FilePath, r.AppliedNodes, &del, true)
			case mcpconfig.RollbackDeletedNewFile:
				del := true
				appendNodes(r.FilePath, r.AppliedNodes, &del, true)
			}
		}
	} else if batch != nil && len(batch.Attempts) > 0 {
		last := batch.Attempts[len(batch.Attempts)-1]
		for _, f := range last.Files {
			if f.Status == mcpconfig.FileApplySucceeded || f.Status == mcpconfig.FileApplyReplacedUnverified {
				appendNodes(f.FilePath, f.AppliedNodes, nil, false)
			}
		}
	}
	return changes
}

// notifyInboundMCPConfigMutated notifies all affected AI Managers (off the UI thread
// when running in a live window) that the inbound "gode" entry was installed/uninstalled,
// and triggers an asynchronous local discovery refresh (P0-7, R7).
func (a *App) notifyInboundMCPConfigMutated(clientID, configPath string, deleted bool) {
	changes := []ai.MCPConfigNodeChange{{
		ClientID:   strings.TrimSpace(clientID),
		Scope:      string(mcpconfig.ScopeUser),
		ConfigPath: configPath,
		RawName:    "gode",
		Deleted:    deleted,
	}}
	home := a.externalMCPHomeDir()
	proj := a.externalMCPProjectRoot()
	mgrs, siblings := a.collectMCPNotifyTargets(home)
	if len(mgrs) > 0 {
		a.ai.mcp.autoRefreshedSess = nil
		if a.hasExternalMCPAsyncDispatcher() {
			go func() {
				notifyMCPManagersChanged(mgrs, changes)
			}()
		} else {
			notifyMCPManagersChanged(mgrs, changes)
		}
	}
	notifySiblingAppsMCPConfigChanged(a, siblings, proj, home, mgrs, changes)
	a.extMCP.discoveryLoaded = false
	a.refreshExternalMCPDiscoveryAsync()
}

// maskedSpecSummary builds a single-line masked display summary of spec (ZERO plaintext secrets).
func maskedSpecSummary(spec mcpconfig.ServerSpec) string {
	masked := mcpconfig.MaskSpecForDisplay(spec)
	var parts []string
	switch masked.Transport {
	case mcpconfig.TransportStdio:
		cmd := masked.Command
		if len(masked.Args) > 0 {
			cmd += " " + strings.Join(masked.Args, " ")
		}
		if cmd != "" {
			parts = append(parts, cmd)
		}
		if len(masked.Env) > 0 {
			keys := make([]string, 0, len(masked.Env))
			for k := range masked.Env {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			envParts := make([]string, 0, len(keys))
			for _, k := range keys {
				envParts = append(envParts, k+"="+masked.Env[k])
			}
			parts = append(parts, "env["+strings.Join(envParts, ", ")+"]")
		}
	default:
		if masked.URL != "" {
			parts = append(parts, masked.URL)
		}
		if len(masked.Headers) > 0 {
			keys := make([]string, 0, len(masked.Headers))
			for k := range masked.Headers {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			hdrParts := make([]string, 0, len(keys))
			for _, k := range keys {
				hdrParts = append(hdrParts, k+": "+masked.Headers[k])
			}
			parts = append(parts, "headers["+strings.Join(hdrParts, ", ")+"]")
		}
	}
	return strings.Join(parts, " · ")
}

// settingsExternalMCPSection renders the External MCP Server Management & Distribution card
// inside Settings -> AI & MCP, cleanly separated from the inbound Passenger MCP Gateway.
// P1-3: NEVER performs synchronous disk I/O (DiscoverLocalConfigs / EvalSymlinks) during view build!
func (a *App) settingsExternalMCPSection(c *ui.Context, p theme.Palette) {
	if a.extMCP.activeTab == "" {
		a.extMCP.activeTab = "hub"
	}
	if a.extMCP.localFilter == "" {
		a.extMCP.localFilter = "all"
	}

	settingsCard(c, p, a.tr("外部 MCP 服务器管理与分发（供 AI 调用）", "External MCP Server Management & Distribution (Outbound)"), func() {
		ui.Column(c.Key("extmcp-root")).FillWidth().Padding(10, 14).Gap(8).Children(func() {
			// Subtitle + segmented switcher + static read-only Refresh
			ui.Text(c, a.tr(
				"管理供 AI 客户端调用的外部 MCP 服务器（HTTP / SSE / STDIO），与下方「外部 Passenger MCP 网关（供外部工具调用 Gode）」完全隔离；本地发现仅静态读取配置文件，零子进程执行。",
				"Manage external MCP servers invoked by AI clients (HTTP / SSE / STDIO), separate from the inbound Passenger MCP Gateway below. Local discovery parses static config files only with zero subprocesses.",
			)).FontSize(11).TextColor(p.TextMuted).Wrap()

			ui.Row(c.Key("extmcp-toolbar")).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				wincSegControl(c, p, "extmcp-tab-seg", a.extMCP.activeTab, []wincSegOption{
					{Value: "hub", Label: a.tr("Gode 托管与分发矩阵", "Managed Hub & Matrix")},
					{Value: "local", Label: fmt.Sprintf(a.tr("本地只读发现 (%d)", "Read-Only Local Discovery (%d)"), len(a.extMCP.discoveredNodes))},
				}, func(v string) {
					a.extMCP.activeTab = v
					home := a.externalMCPHomeDir()
					proj := a.externalMCPProjectRoot()
					if !a.extMCP.discoveryLoaded || a.extMCP.discoveryHome != home || a.extMCP.discoveryRoot != proj {
						a.refreshExternalMCPDiscoveryAsync()
					}
				})
				ui.Box(c).Grow(1)
				refreshLbl := a.tr("刷新本地扫描", "Refresh Scan")
				if a.extMCP.discovering {
					refreshLbl = a.tr("扫描中…", "Scanning…")
				}
				if wincPillBtn(c, p, "extmcp-refresh-btn", refreshLbl, false) && !a.extMCP.discovering {
					a.startExternalMCPDiscoveryAsync(true)
				}
			})

			if a.extMCP.busy && a.extMCP.busyLabel != "" {
				ui.Row(c.Key("extmcp-busy")).FillWidth().Padding(6, 9).Radius(theme.RadiusRow).
					Background(p.Accent.Alpha(0.10)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.30)).Children(func() {
					ui.Text(c, a.extMCP.busyLabel).FontSize(10.5).TextColor(p.Accent).Wrap()
				})
			}
			if a.extMCP.statusMsg != "" {
				ui.Row(c.Key("extmcp-status-ok")).FillWidth().Padding(6, 9).Radius(theme.RadiusRow).
					Background(p.Accent.Alpha(0.10)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.30)).Children(func() {
					ui.Text(c, a.extMCP.statusMsg).FontSize(10.5).TextColor(p.Text).Wrap()
				})
			}
			if a.extMCP.statusErr != "" {
				ui.Row(c.Key("extmcp-status-err")).FillWidth().Padding(6, 9).Radius(theme.RadiusRow).
					Background(p.Error.Alpha(0.10)).BorderWidth(1).BorderColor(p.Error.Alpha(0.35)).Children(func() {
					ui.Text(c, a.extMCP.statusErr).FontSize(10.5).TextColor(p.Error).Wrap()
				})
			}

			if a.extMCP.activeTab == "local" {
				a.renderExternalMCPLocalTab(c, p)
			} else {
				a.renderExternalMCPHubTab(c, p)
			}
		})
	})
}

func (a *App) renderExternalMCPLocalTab(c *ui.Context, p theme.Palette) {
	// Client / scope filter bar
	filters := []struct {
		id    string
		label string
	}{
		{"all", a.tr("全部", "All")},
		{string(mcpconfig.TargetClaudeUser), a.tr("Claude 用户", "Claude User")},
		{string(mcpconfig.TargetClaudeLocal), a.tr("Claude 本地", "Claude Local")},
		{string(mcpconfig.TargetClaudeProject), a.tr("项目 .mcp.json", "Project .mcp.json")},
		{string(mcpconfig.TargetCodexUser), "Codex"},
		{string(mcpconfig.TargetCursorUser), "Cursor"},
		{string(mcpconfig.TargetAntigravityUser), "Antigravity"},
	}
	ui.Row(c.Key("extmcp-local-filters")).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
		for _, f := range filters {
			flt := f
			active := a.extMCP.localFilter == flt.id
			if wincPillBtn(c, p, "extmcp-lflt-"+flt.id, flt.label, active) {
				a.extMCP.localFilter = flt.id
			}
		}
	})

	if a.extMCP.focusedServerName != "" && (a.extMCP.focusedConfigPath != "" || a.extMCP.focusedScope != "") {
		var openManaged *mcpconfig.ManagedServer
		matchedManaged := a.findManagedMCPByName(a.extMCP.focusedServerName)
		ui.Row(c.Key("extmcp-focus-source")).FillWidth().Wrap().Padding(6, 9).Gap(6).AlignItems(ui.Center).
			Radius(theme.RadiusRow).Background(p.Accent.Alpha(0.10)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.35)).Children(func() {
			info := a.extMCP.focusedServerName
			if a.extMCP.focusedScope != "" {
				info += " · " + a.extMCP.focusedScope
			}
			if a.extMCP.focusedConfigPath != "" {
				info += " · " + a.extMCP.focusedConfigPath
			}
			ui.Text(c, a.tr("当前定位来源：", "Focused source: ")+info).FontSize(10.5).TextColor(p.Text).Grow(1).MinWidth(0).Wrap()
			if matchedManaged != nil && !a.extMCP.busy {
				if wincPillBtn(c, p, "extmcp-focus-open-managed", a.tr("查看同名托管记录", "Open Same-Name Managed"), false) {
					cp := matchedManaged.Clone()
					openManaged = &cp
				}
			}
		})
		if openManaged != nil {
			a.extMCP.activeTab = "hub"
			a.openEditExternalMCPForm(*openManaged)
		}
	}

	if len(a.extMCP.discoveryErrors) > 0 {
		ui.Column(c.Key("extmcp-disc-errs")).FillWidth().Padding(6, 9).Gap(3).Radius(theme.RadiusRow).
			Background(p.Warning.Alpha(0.12)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.4)).Children(func() {
			ui.Text(c, a.tr("部分配置文件解析异常（只读扫描已跳过）：", "Some config files had parse warnings (skipped safely):")).
				FontSize(10.5).Bold().TextColor(p.Warning)
			for i, e := range a.extMCP.discoveryErrors {
				ui.Text(c.Key(fmt.Sprintf("extmcp-derr-%d", i)), e).FontSize(10).TextColor(p.TextMuted).Wrap()
			}
		})
	}

	// Explicit confirmation drawer when copying project/local STDIO into managed catalog
	if a.extMCP.pendingCopyNode != nil {
		node := *a.extMCP.pendingCopyNode
		masked := mcpconfig.MaskSpecForDisplay(node.ServerSpec)
		ui.Column(c.Key("extmcp-copy-confirm")).FillWidth().Padding(9, 11).Gap(5).Radius(theme.RadiusBar).
			Background(p.Warning.Alpha(0.10)).BorderWidth(1.5).BorderColor(p.Warning.Alpha(0.55)).Children(func() {
			ui.Text(c, a.tr("确认静态复制项目/本地 STDIO 服务器到托管库", "Confirm Static Copy of Project/Local STDIO Server")).
				FontSize(11.5).Bold().TextColor(p.Warning)
			ui.Text(c, a.tr(
				"此操作仅将配置静态复制到 Gode 托管库，不会执行该命令；后续如需分发到全局用户目标，仍需在冻结预览中完成二次确认。",
				"This statically copies the configuration into Gode's managed catalog without executing it. Promoting it to any global user target later requires a second confirmation.",
			)).FontSize(10.5).TextColor(p.TextMuted).Wrap()
			ui.Textf(c, "sourceFile: %s", node.ConfigPath).FontSize(10).TextColor(p.Text).Wrap()
			if node.ProjectRoot != "" {
				ui.Textf(c, "projectRoot: %s", node.ProjectRoot).FontSize(10).TextColor(p.Text).Wrap()
			}
			if node.ExecCwd != "" {
				ui.Textf(c, "execCwd: %s", node.ExecCwd).FontSize(10).TextColor(p.Text).Wrap()
			}
			ui.Textf(c, "command: %s", masked.Command).FontSize(10).TextColor(p.Text).Wrap()
			if len(masked.Args) > 0 {
				ui.Textf(c, "args: %s", strings.Join(masked.Args, " | ")).FontSize(10).TextColor(p.Text).Wrap()
			}
			if len(masked.Env) > 0 {
				ui.Textf(c, "env: %s", strings.ReplaceAll(formatExternalMCPEnvLines(masked.Env), "\n", ", ")).
					FontSize(10).TextColor(p.Text).Wrap()
			}
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "extmcp-copy-cancel", a.tr("取消", "Cancel"), false) {
					a.extMCP.pendingCopyNode = nil
				}
				if a.extMCP.busy {
					extMCPDisabledPill(c, p, "extmcp-copy-ok-busy", a.tr("确认复制到托管库", "Confirm Copy to Managed"))
				} else if wincPillBtn(c, p, "extmcp-copy-ok", a.tr("确认复制到托管库", "Confirm Copy to Managed"), true) {
					a.triggerCopyDiscoveredNodeToManaged(node)
					a.extMCP.pendingCopyNode = nil
				}
			})
		})
	}

	if !a.extMCP.discoveryLoaded {
		msg := a.tr("尚未扫描本地配置，点击「刷新本地扫描」静态读取配置文件（零子进程）。",
			"Local discovery has not run yet. Click \"Refresh Scan\" to statically read config files (zero subprocesses).")
		if a.extMCP.discovering {
			msg = a.tr("正在静态读取本地 MCP 配置文件（零子进程）…", "Statically scanning local MCP config files (zero subprocesses)…")
		}
		ui.Text(c, msg).FontSize(11).TextColor(p.TextDim).Padding(6, 2).Wrap()
		return
	}

	// Filtered list
	filtered := make([]mcpconfig.DiscoveredNode, 0, len(a.extMCP.discoveredNodes))
	for _, n := range a.extMCP.discoveredNodes {
		if a.extMCP.localFilter != "all" && string(n.TargetID) != a.extMCP.localFilter {
			continue
		}
		filtered = append(filtered, n)
	}

	if len(filtered) == 0 {
		ui.Text(c, a.tr("当前筛选条件下未发现本地外部 MCP 配置。", "No local external MCP configs found for this filter.")).
			FontSize(11).TextColor(p.TextDim).Padding(6, 2)
		return
	}

	var copyDirect *mcpconfig.DiscoveredNode
	var copyNeedsConfirm *mcpconfig.DiscoveredNode

	for idx, item := range filtered {
		node := item
		isFocused := a.discoveredNodeMatchesFocus(node)
		borderCol := p.Border
		borderW := float32(1)
		if isFocused {
			borderCol = p.Accent
			borderW = 1.5
		}
		ui.Column(c.Key(fmt.Sprintf("extmcp-lnode-%d-%s", idx, node.UID))).FillWidth().Padding(8, 10).Gap(4).
			Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(borderW).BorderColor(borderCol).Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(3).Children(func() {
					ui.Row(c).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
						ui.Text(c, node.RawName).FontSize(12).Bold().TextColor(p.Text)
						if isFocused {
							extMCPBadge(c, p, a.tr("当前定位", "Focused"), p.Accent)
						}
						extMCPBadge(c, p, a.externalMCPClientLabel(node.ClientID)+" · "+a.externalMCPScopeLabel(node.Scope), p.Accent)
						extMCPBadge(c, p, strings.ToUpper(string(node.Transport)), p.TextMuted)
						if node.ManagedByGodeGateway {
							extMCPBadge(c, p, a.tr("Gode 网关(下方管理)", "Gode Gateway (Managed Below)"), p.Accent)
						} else if node.ReservedConflict {
							extMCPBadge(c, p, a.tr("保留名冲突(已隔离)", "Reserved Conflict (Quarantined)"), p.Error)
						} else if node.Effective {
							extMCPBadge(c, p, a.tr("实际生效", "Effective"), p.Success)
						} else {
							extMCPBadge(c, p, a.tr("被覆盖", "Shadowed"), p.Warning)
						}
						if node.DisabledInProject {
							extMCPBadge(c, p, a.tr("项目已停用", "Disabled in Project"), p.Warning)
						}
						if node.Disabled {
							extMCPBadge(c, p, a.tr("已停用", "Disabled"), p.Warning)
						}
					})
					ui.Text(c, node.ConfigPath).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…").Tooltip(node.ConfigPath)
					if sum := maskedSpecSummary(node.ServerSpec); sum != "" {
						ui.Text(c, sum).FontSize(10.5).TextColor(p.TextMuted).Wrap()
					}
				})

				if !node.ReservedConflict && !node.ManagedByGodeGateway {
					if a.extMCP.busy {
						extMCPDisabledPill(c, p, fmt.Sprintf("extmcp-copy-busy-%d", idx), a.tr("复制到托管库", "Copy to Managed"))
					} else if wincPillBtn(c, p, fmt.Sprintf("extmcp-copy-%d", idx), a.tr("复制到托管库", "Copy to Managed"), false) {
						nCopy := node
						if node.Transport == mcpconfig.TransportStdio && (node.Scope == mcpconfig.ScopeProject || node.Scope == mcpconfig.ScopeLocal) {
							copyNeedsConfirm = &nCopy
						} else {
							copyDirect = &nCopy
						}
					}
				}
			})
		})
	}

	if copyNeedsConfirm != nil {
		a.extMCP.pendingCopyNode = copyNeedsConfirm
	} else if copyDirect != nil {
		a.triggerCopyDiscoveredNodeToManaged(*copyDirect)
	}
}

func (a *App) renderExternalMCPHubTab(c *ui.Context, p theme.Palette) {
	// Action bar: Add Managed MCP, Preview & Apply, Clear Staged
	ui.Row(c.Key("extmcp-hub-actions")).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
		if a.extMCP.busy {
			extMCPDisabledPill(c, p, "extmcp-add-busy", a.tr("+ 新增托管 MCP", "+ Add Managed MCP"))
		} else if wincPillBtn(c, p, "extmcp-add-btn", a.tr("+ 新增托管 MCP", "+ Add Managed MCP"), true) {
			if a.extMCP.formOpen && a.extMCP.editingID == "" {
				a.extMCP.formSessionSeq++
				a.extMCP.formOpen = false
			} else {
				a.openNewExternalMCPForm()
			}
		}
		previewLbl := a.tr("预览并应用分发", "Preview & Apply")
		if len(a.extMCP.stagedOps) > 0 {
			previewLbl = fmt.Sprintf(a.tr("预览并应用分发 (%d)", "Preview & Apply (%d)"), len(a.extMCP.stagedOps))
		}
		if a.extMCP.busy {
			extMCPDisabledPill(c, p, "extmcp-preview-busy", previewLbl)
		} else if wincPillBtn(c, p, "extmcp-preview-btn", previewLbl, len(a.extMCP.stagedOps) > 0) {
			a.triggerBuildExternalMCPPreview()
		}
		if len(a.extMCP.stagedOps) > 0 || len(a.extMCP.skippedConflicts) > 0 {
			if !a.extMCP.busy && wincPillBtn(c, p, "extmcp-clear-staged", a.tr("清空待办", "Clear Staged"), false) {
				a.invalidateExternalMCPStagedFor("")
				a.extMCP.statusMsg = a.tr("已清空待办变更及旧确认状态", "Cleared staged operations and prior confirmations")
				a.extMCP.statusErr = ""
			}
		}
	})

	// Inline Add / Edit Managed MCP Form
	if a.extMCP.formOpen {
		a.renderExternalMCPForm(c, p)
	}

	// Managed Server List + Physical Target Matrix (pure in-memory path assembly, zero syscalls)
	targets := orderedExternalMCPTargets(a.externalMCPHomeDir(), a.externalMCPProjectRoot())
	if len(a.cfg.AI.ManagedMCPServers) == 0 {
		ui.Text(c, a.tr(
			"尚未添加 Gode 托管的外部 MCP 服务器。可点击「+ 新增托管 MCP」，或在「本地只读发现」中将现有配置复制到托管库。",
			"No Gode-managed external MCP servers yet. Click + Add Managed MCP or copy an existing server from Read-Only Local Discovery.",
		)).FontSize(11).TextColor(p.TextDim).Wrap().Padding(4, 2)
	} else {
		var (
			editTarget   *mcpconfig.ManagedServer
			deleteID     string
			toggleSrv    *mcpconfig.ManagedServer
			toggleTarget mcpconfig.TargetMeta
			removeSrv    *mcpconfig.ManagedServer
			removeTarget mcpconfig.TargetMeta
			removePhys   *mcpconfig.DiscoveredNode
		)
		for idx, item := range a.cfg.AI.ManagedMCPServers {
			srv := item
			isFocused := a.extMCP.focusedServerName != "" && strings.EqualFold(srv.Name, a.extMCP.focusedServerName)
			borderCol := p.Border
			borderW := float32(1)
			if isFocused {
				borderCol = p.Accent
				borderW = 1.5
			}
			ui.Column(c.Key(fmt.Sprintf("extmcp-srv-%d-%s", idx, srv.ID))).FillWidth().Padding(8, 10).Gap(6).
				Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(borderW).BorderColor(borderCol).Children(func() {
				// Top header row
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Row(c).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
							ui.Text(c, srv.Name).FontSize(12).Bold().TextColor(p.Text)
							if isFocused {
								extMCPBadge(c, p, a.tr("当前定位", "Focused"), p.Accent)
							}
							extMCPBadge(c, p, strings.ToUpper(string(srv.Transport)), p.Accent)
							if srv.Transport != mcpconfig.TransportStdio {
								extMCPBadge(c, p, string(srv.AuthMode), p.TextMuted)
							}
							extMCPBadge(c, p, fmt.Sprintf("rev %d", srv.ManagedRev), p.TextDim)
							if srv.Provenance != nil && (srv.Provenance.FromScope == mcpconfig.ScopeProject || srv.Provenance.FromScope == mcpconfig.ScopeLocal) {
								extMCPBadge(c, p, a.tr("项目来源", "Project Origin"), p.Warning)
							}
						})
						if sum := maskedSpecSummary(srv.ServerSpec); sum != "" {
							ui.Text(c, sum).FontSize(10.5).TextColor(p.TextMuted).Wrap()
						}
					})
					if a.extMCP.busy {
						extMCPDisabledPill(c, p, "extmcp-edit-busy-"+srv.ID, a.tr("编辑", "Edit"))
						extMCPDisabledPill(c, p, "extmcp-del-busy-"+srv.ID, a.tr("删除", "Delete"))
					} else {
						if wincPillBtn(c, p, "extmcp-edit-"+srv.ID, a.tr("编辑", "Edit"), false) {
							cp := srv.Clone()
							editTarget = &cp
						}
						if wincDangerBtn(c, p, "extmcp-del-"+srv.ID, a.tr("删除", "Delete")) {
							deleteID = srv.ID
						}
					}
				})

				// Physical Target Distribution Matrix cells
				ui.Row(c.Key("extmcp-mat-" + srv.ID)).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
					for _, meta := range targets {
						tm := meta
						cellStatus, phys := a.externalMCPTargetCellState(srv, tm)
						a.renderExternalMCPMatrixCell(c, p, srv, tm, cellStatus, phys, func() {
							cp := srv.Clone()
							toggleSrv = &cp
							toggleTarget = tm
						}, func() {
							cp := srv.Clone()
							removeSrv = &cp
							removeTarget = tm
							removePhys = phys
						})
					}
				})
			})
		}

		if editTarget != nil {
			a.openEditExternalMCPForm(*editTarget)
		}
		if deleteID != "" {
			a.triggerDeleteManagedMCPServer(deleteID)
		}
		if toggleSrv != nil {
			a.toggleExternalMCPMatrixCell(*toggleSrv, toggleTarget)
		}
		if removeSrv != nil && removePhys != nil {
			a.stageExternalMCPRemove(*removeSrv, removeTarget, removePhys)
		}
	}

	// Frozen Diff Preview & Apply Drawer
	if a.extMCP.previewOpen {
		a.renderExternalMCPPreviewDrawer(c, p)
	}

	// Last Apply Batch Results, R1 Retry Review & Conditional Rollback
	if a.extMCP.lastBatch != nil || a.extMCP.lastRollback != nil || a.extMCP.retryReviewPlan != nil {
		a.renderExternalMCPBatchSection(c, p)
	}
}

func (a *App) renderExternalMCPMatrixCell(
	c *ui.Context,
	p theme.Palette,
	srv mcpconfig.ManagedServer,
	meta mcpconfig.TargetMeta,
	status extMCPCellStatus,
	phys *mcpconfig.DiscoveredNode,
	onToggle func(),
	onStageRemove func(),
) {
	tLabel := a.externalMCPTargetLabel(meta.ID)
	var stateText string
	var tint ui.Color
	disabled := false
	showRemoveBtn := false

	switch status {
	case extCellUnavailable:
		stateText = a.tr("— 无项目", "— No Project")
		tint = p.TextDim
		disabled = true
	case extCellUnsupportedTransport:
		if srv.Transport == mcpconfig.TransportSSE {
			stateText = a.tr("⊘ 不支持 SSE", "⊘ No SSE")
		} else {
			stateText = a.tr("⊘ 不支持", "⊘ Unsupported")
		}
		tint = p.TextDim
		disabled = true
	case extCellUnconfigured:
		stateText = a.tr("☐ 未配置", "☐ Unset")
		tint = p.TextMuted
	case extCellSynced:
		stateText = a.tr("✓ 已同步", "✓ Synced")
		tint = p.Success
		showRemoveBtn = phys != nil
	case extCellConflict:
		stateText = a.tr("⚠ 同名冲突", "⚠ Conflict")
		tint = p.Warning
		showRemoveBtn = phys != nil
	case extCellStagedUpsert:
		stateText = a.tr("+ 待分发", "+ Upsert")
		tint = p.Accent
	case extCellStagedRemove:
		stateText = a.tr("− 待移除", "− Remove")
		tint = p.Error
	case extCellStagedPull:
		stateText = a.tr("↙ 待拉回", "↙ Pull")
		tint = p.AIViolet
	}

	if a.extMCP.busy {
		disabled = true
	}

	ui.Row(c.Key("extmcp-cell-" + srv.ID + "-" + string(meta.ID))).Gap(2).AlignItems(ui.Center).Children(func() {
		chip := ui.Row(c.Key("extmcp-chip-"+srv.ID+"-"+string(meta.ID))).Height(22).Padding(0, 7).Gap(4).Center().
			Radius(4).Background(tint.Alpha(0.12)).BorderWidth(1).BorderColor(tint.Alpha(0.38))
		if !disabled {
			chip.Cursor(ui.CursorPointer)
			if chip.Hovered() {
				chip.Background(tint.Alpha(0.20))
			}
		}
		if meta.ConfigPath != "" {
			chip.Tooltip(meta.ConfigPath)
		}
		chip.Children(func() {
			ui.Text(c, tLabel+": "+stateText).FontSize(10).Bold().TextColor(tint).SingleLine()
		})
		if !disabled && chip.Clicked() {
			onToggle()
		}

		if showRemoveBtn && !a.extMCP.busy {
			rmBtn := ui.Row(c.Key("extmcp-rm-" + srv.ID + "-" + string(meta.ID))).Height(22).Width(20).Center().
				Radius(4).Background(p.Error.Alpha(0.10)).BorderWidth(1).BorderColor(p.Error.Alpha(0.35)).
				Cursor(ui.CursorPointer).Tooltip(a.tr("显式暂存从此物理文件移除", "Stage explicit removal from this file"))
			if rmBtn.Hovered() {
				rmBtn.Background(p.Error.Alpha(0.22))
			}
			rmBtn.Children(func() {
				ui.Text(c, "×").FontSize(11).Bold().TextColor(p.Error).SingleLine()
			})
			if rmBtn.Clicked() {
				onStageRemove()
			}
		}
	})
}

func (a *App) renderExternalMCPForm(c *ui.Context, p theme.Palette) {
	ui.Column(c.Key("extmcp-form")).FillWidth().Padding(10, 12).Gap(7).Radius(theme.RadiusBar).
		Background(p.CardBg).BorderWidth(1.5).BorderColor(p.Accent.Alpha(0.45)).Children(func() {
		title := a.tr("新增托管外部 MCP 服务器", "Add Managed External MCP Server")
		if a.extMCP.editingID != "" {
			title = fmt.Sprintf(a.tr("编辑托管 MCP 服务器 (rev %d)", "Edit Managed MCP Server (rev %d)"), a.extMCP.editingRev)
		}
		ui.Text(c, title).FontSize(12).Bold().TextColor(p.Accent)

		if a.extMCP.formBanner != "" {
			ui.Row(c.Key("extmcp-form-banner")).FillWidth().Padding(6, 9).Radius(4).
				Background(p.Warning.Alpha(0.12)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.45)).Children(func() {
				ui.Text(c, "⚠ "+a.extMCP.formBanner).FontSize(10.5).TextColor(p.Warning).Wrap()
			})
		}

		// Name
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, a.tr("名称", "Name")).FontSize(11).TextColor(p.TextMuted).Width(78)
			ui.TextInput(c.Key("extmcp-form-name"), &a.extMCP.draftName).Grow(1).
				Placeholder(a.tr("例如 devops / github（禁止使用保留名 gode）", "e.g. devops / github (reserved name 'gode' disallowed)"))
		})

		// Transport
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, a.tr("传输协议", "Transport")).FontSize(11).TextColor(p.TextMuted).Width(78)
			wincSegControl(c, p, "extmcp-form-transport", string(a.extMCP.draftTransport), []wincSegOption{
				{Value: string(mcpconfig.TransportHTTP), Label: "HTTP"},
				{Value: string(mcpconfig.TransportSSE), Label: "SSE"},
				{Value: string(mcpconfig.TransportStdio), Label: "STDIO"},
			}, func(v string) {
				a.setExternalMCPDraftTransport(mcpconfig.Transport(v))
			})
		})

		if a.extMCP.draftTransport == mcpconfig.TransportStdio {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("命令", "Command")).FontSize(11).TextColor(p.TextMuted).Width(78)
				ui.TextInput(c.Key("extmcp-form-cmd"), &a.extMCP.draftCommand).Grow(1).
					Placeholder(a.tr("例如 npx / uvx / /usr/local/bin/my-mcp", "e.g. npx / uvx / /path/to/server"))
			})
			ui.Column(c).FillWidth().Gap(3).Children(func() {
				ui.Text(c, a.tr("参数 Args（每行一项，完整保留空格）", "Args (one per line, spaces preserved)")).
					FontSize(10.5).TextColor(p.TextMuted)
				ui.TextArea(c.Key("extmcp-form-args"), &a.extMCP.draftArgsText).FillWidth().Height(64).
					Placeholder(a.tr("-y\n@modelcontextprotocol/server-filesystem\n/path/with spaces", "-y\n@scope/pkg\n/path/with spaces"))
			})
			ui.Column(c).FillWidth().Gap(3).Children(func() {
				ui.Text(c, a.tr("环境变量 Env（每行 KEY=VALUE，禁止重复键；敏感项须用 ${ENV_VAR} 引用）", "Env (one KEY=VALUE per line, no duplicate keys; use ${ENV_VAR} for secrets)")).
					FontSize(10.5).TextColor(p.TextMuted)
				ui.TextArea(c.Key("extmcp-form-env"), &a.extMCP.draftEnvText).FillWidth().Height(60).
					Placeholder("API_TOKEN=${MY_API_TOKEN}")
			})
		} else {
			// Auth Mode (only applicable to HTTP / SSE transports — P1-11)
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("认证方式", "Auth Mode")).FontSize(11).TextColor(p.TextMuted).Width(78)
				wincSegControl(c, p, "extmcp-form-auth", string(a.extMCP.draftAuthMode), []wincSegOption{
					{Value: string(mcpconfig.AuthNone), Label: a.tr("无认证", "None")},
					{Value: string(mcpconfig.AuthOAuth), Label: "OAuth"},
					{Value: string(mcpconfig.AuthHeader), Label: a.tr("静态 Header", "Header")},
					{Value: string(mcpconfig.AuthEnvRef), Label: a.tr("环境变量引用", "Env Ref")},
				}, func(v string) {
					a.setExternalMCPDraftAuthMode(mcpconfig.AuthMode(v))
				})
			})
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "URL").FontSize(11).TextColor(p.TextMuted).Width(78)
				ui.TextInput(c.Key("extmcp-form-url"), &a.extMCP.draftURL).Grow(1).
					Placeholder("https://mcp.example.com/mcp")
			})
			if a.extMCP.draftAuthMode == mcpconfig.AuthHeader || a.extMCP.draftAuthMode == mcpconfig.AuthEnvRef {
				ui.Column(c).FillWidth().Gap(3).Children(func() {
					ui.Text(c, a.tr("Headers（每行 Key: Value，请使用 ${ENV_VAR} 引用；切回「无认证」将立即清空）", "Headers (one Key: Value per line using ${ENV_VAR}; switching to None clears immediately)")).
						FontSize(10.5).TextColor(p.TextMuted)
					ui.TextArea(c.Key("extmcp-form-headers"), &a.extMCP.draftHeadersText).FillWidth().Height(58).
						Placeholder("Authorization: Bearer ${API_TOKEN}")
				})
			} else if a.extMCP.draftAuthMode == mcpconfig.AuthOAuth {
				ui.Text(c, a.tr("OAuth 令牌由各外部客户端独立完成授权，Gode 永不分发 OAuth 令牌原值。", "OAuth tokens are handled locally by each client; Gode never distributes raw OAuth tokens.")).
					FontSize(10.5).TextColor(p.TextDim).Wrap()
			}
		}

		if a.extMCP.formError != "" {
			ui.Text(c, "✕ "+a.extMCP.formError).FontSize(10.5).TextColor(p.Error).Wrap()
		}

		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Grow(1)
			if wincPillBtn(c, p, "extmcp-form-cancel", a.tr("取消", "Cancel"), false) {
				a.extMCP.formSessionSeq++
				a.extMCP.formOpen = false
				a.extMCP.formBanner = ""
				a.extMCP.formError = ""
				a.extMCP.draftOriginLabel = ""
				a.extMCP.draftProvenance = nil
			}
			if a.extMCP.busy {
				extMCPDisabledPill(c, p, "extmcp-form-save-busy", a.tr("保存托管配置", "Save Managed Server"))
			} else if wincPillBtn(c, p, "extmcp-form-save", a.tr("保存托管配置", "Save Managed Server"), true) {
				a.triggerSaveExternalMCPForm()
			}
		})
	})
}

func (a *App) renderExternalMCPPreviewDrawer(c *ui.Context, p theme.Palette) {
	plan := a.extMCP.frozenPlan
	ui.Column(c.Key("extmcp-preview-drawer")).FillWidth().Padding(10, 12).Gap(7).Radius(theme.RadiusBar).
		Background(p.CardBg).BorderWidth(1.5).BorderColor(p.Accent.Alpha(0.5)).Children(func() {
		ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, a.tr("冻结差异预览与分发确认", "Frozen Diff Preview & Apply")).
				FontSize(12).Bold().TextColor(p.Text)
			if plan == nil {
				extMCPBadge(c, p, a.tr("当前无待办变更", "No Pending Changes"), p.TextMuted)
			} else if plan.Blocked {
				extMCPBadge(c, p, a.tr("已阻断 / 待确认", "Blocked / Needs Confirm"), p.Error)
			} else if len(plan.Rows) > 0 && !plan.HasChanges {
				extMCPBadge(c, p, a.tr("已核对 0 差异（幂等）", "Verified 0 Diff (Idempotent)"), p.Success)
			} else if plan.HasChanges {
				extMCPBadge(c, p, a.tr("就绪 · 可应用", "Ready to Apply"), p.Success)
			}
			if len(a.extMCP.skippedConflicts) > 0 {
				extMCPBadge(c, p, fmt.Sprintf(a.tr("已跳过冲突 (%d)", "Skipped Conflicts (%d)"), len(a.extMCP.skippedConflicts)), p.Warning)
			}
			ui.Box(c).Grow(1)
			if wincPillBtn(c, p, "extmcp-prev-close", a.tr("关闭", "Close"), false) {
				a.extMCP.previewOpen = false
			}
		})

		if a.extMCP.previewNotice != "" {
			ui.Text(c, a.extMCP.previewNotice).FontSize(11).TextColor(p.TextMuted).Wrap()
		}
		if a.extMCP.previewError != "" {
			ui.Text(c, "✕ "+a.extMCP.previewError).FontSize(10.5).TextColor(p.Error).Wrap()
		}

		if plan == nil || len(plan.Rows) == 0 {
			return
		}

		var (
			conflictRow      *mcpconfig.PreviewRow
			conflictDecision string
			confirmRow       *mcpconfig.PreviewRow
		)

		for idx, item := range plan.Rows {
			row := item
			scope := row.Scope
			if scope == "" {
				if meta, ok := mcpconfig.LookupTarget(row.TargetID, a.externalMCPHomeDir(), a.externalMCPProjectRoot()); ok {
					scope = meta.Scope
				}
			}
			ui.Column(c.Key(fmt.Sprintf("extmcp-prow-%d-%s", idx, row.OpID))).FillWidth().Padding(8, 10).Gap(5).
				Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
				// Row summary header
				ui.Row(c).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
					ui.Text(c, row.RawName).FontSize(11.5).Bold().TextColor(p.Text)
					extMCPBadge(c, p, a.externalMCPTargetLabel(row.TargetID), p.Accent)
					extMCPBadge(c, p, a.externalMCPScopeLabel(scope), p.TextMuted)
					extMCPBadge(c, p, a.previewRowDiffSummary(row), p.TextMuted)
					stLbl, stCol := a.previewRowStatusBadge(row, p)
					extMCPBadge(c, p, stLbl, stCol)
				})
				ui.Text(c, row.FilePath).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…").Tooltip(row.FilePath)

				// P0-3: Conflict resolution controls (default SKIP; explicit overwrite keeps client-only fields)
				showConflictControls := row.Status != mcpconfig.RowNoOp &&
					(row.Conflict || row.DefaultSkipped ||
						(row.BeforeSnippet != "" && (row.Action == mcpconfig.ActionUpsert || row.Action == mcpconfig.ActionPull)))
				if showConflictControls {
					ui.Row(c.Key("extmcp-cdec-" + row.OpID)).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
						ui.Text(c, a.tr("同名冲突处理：", "Conflict Action:")).FontSize(10).TextColor(p.Warning)
						skipLbl := a.tr("跳过", "Skip")
						if row.DefaultSkipped {
							skipLbl = a.tr("跳过（默认）", "Skip (Default)")
						}
						if !a.extMCP.busy && wincPillBtn(c, p, "extmcp-cskip-"+row.OpID, skipLbl, row.DefaultSkipped) {
							cp := row
							conflictRow = &cp
							conflictDecision = "skip"
						}
						ovwActive := row.Action == mcpconfig.ActionUpsert && row.AllowOverwrite
						if !a.extMCP.busy && wincPillBtn(c, p, "extmcp-covw-"+row.OpID, a.tr("显式覆盖（保留客户端专有字段）", "Explicit Overwrite (Keep Client Fields)"), ovwActive) {
							cp := row
							conflictRow = &cp
							conflictDecision = "overwrite"
						}
						if !a.extMCP.busy && wincPillBtn(c, p, "extmcp-cpull-"+row.OpID, a.tr("反向拉回 Gode", "Pull to Gode"), row.Action == mcpconfig.ActionPull) {
							cp := row
							conflictRow = &cp
							conflictDecision = "pull"
						}
					})
				}

				// P0-4 Credential issues (never contain plaintext)
				if len(row.CredentialIssues) > 0 {
					ui.Column(c).FillWidth().Padding(5, 8).Gap(2).Radius(4).
						Background(p.Error.Alpha(0.10)).BorderWidth(1).BorderColor(p.Error.Alpha(0.35)).Children(func() {
						ui.Text(c, a.tr("凭据安全白名单拦截：", "Credential Whitelist Blocked:")).
							FontSize(10).Bold().TextColor(p.Error)
						for ci, iss := range row.CredentialIssues {
							ui.Textf(c.Key(fmt.Sprintf("extmcp-ci-%s-%d", row.OpID, ci)), "• %s: %s", iss.Field, iss.Reason).
								FontSize(10).TextColor(p.Error).Wrap()
						}
					})
				}

				// General block reasons
				if len(row.BlockReasons) > 0 {
					for bi, reason := range row.BlockReasons {
						ui.Text(c.Key(fmt.Sprintf("extmcp-br-%s-%d", row.OpID, bi)), "✕ "+reason).
							FontSize(10).TextColor(p.Error).Wrap()
					}
				}

				// P0-6 Project/Local STDIO -> Global target secondary confirmation
				if row.RequiresPromoteConfirm && row.PromoteSummary != nil {
					sum := row.PromoteSummary
					bg := p.Warning.Alpha(0.11)
					bd := p.Warning.Alpha(0.5)
					if row.PromoteConfirmed {
						bg = p.Success.Alpha(0.10)
						bd = p.Success.Alpha(0.45)
					}
					ui.Column(c.Key("extmcp-prom-"+row.OpID)).FillWidth().Padding(7, 9).Gap(3).Radius(4).
						Background(bg).BorderWidth(1).BorderColor(bd).Children(func() {
						ui.Text(c, a.tr("项目/本地 STDIO 提升至全局目标二次确认 (P0-6)", "Project/Local STDIO → Global Target Confirmation (P0-6)")).
							FontSize(10.5).Bold().TextColor(p.Warning)
						ui.Textf(c, "sourceFile: %s", sum.SourceFile).FontSize(10).TextColor(p.Text).Wrap()
						if sum.ProjectRoot != "" {
							ui.Textf(c, "projectRoot: %s", sum.ProjectRoot).FontSize(10).TextColor(p.Text).Wrap()
						}
						if sum.ExecCwd != "" {
							ui.Textf(c, "execCwd: %s", sum.ExecCwd).FontSize(10).TextColor(p.Text).Wrap()
						}
						ui.Textf(c, "command: %s", sum.Command).FontSize(10).TextColor(p.Text).Wrap()
						if len(sum.Args) > 0 {
							ui.Textf(c, "args: %s", strings.Join(sum.Args, " | ")).FontSize(10).TextColor(p.Text).Wrap()
						}
						if len(sum.Env) > 0 {
							ui.Textf(c, "env: %s", strings.ReplaceAll(formatExternalMCPEnvLines(sum.Env), "\n", ", ")).
								FontSize(10).TextColor(p.Text).Wrap()
						}
						ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
							if row.PromoteConfirmed {
								extMCPBadge(c, p, a.tr("✓ 已二次确认提升", "✓ Promotion Confirmed"), p.Success)
							} else if a.extMCP.busy {
								extMCPDisabledPill(c, p, "extmcp-prom-busy-"+row.OpID, a.tr("确认提升到全局目标", "Confirm Global Promotion"))
							} else {
								if wincPillBtn(c, p, "extmcp-prom-btn-"+row.OpID, a.tr("确认提升到全局目标", "Confirm Global Promotion"), true) {
									cp := row
									confirmRow = &cp
								}
							}
						})
					})
				}

				// Masked serialized snippet toggle (uses frozen merged snippets directly from BuildFrozenPreviewPlan)
				expanded := a.extMCP.previewSnippetExp[row.OpID]
				snipLbl := a.tr("查看脱敏配置", "Show Masked Config")
				if expanded {
					snipLbl = a.tr("收起脱敏配置", "Hide Masked Config")
				}
				if wincPillBtn(c, p, "extmcp-snip-tog-"+row.OpID, snipLbl, false) {
					if a.extMCP.previewSnippetExp == nil {
						a.extMCP.previewSnippetExp = map[string]bool{}
					}
					a.extMCP.previewSnippetExp[row.OpID] = !expanded
				}
				if expanded {
					ui.Column(c.Key("extmcp-snip-body-"+row.OpID)).FillWidth().Padding(6, 8).Gap(4).Radius(4).
						Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
						if row.BeforeSnippet != "" {
							ui.Text(c, a.tr("变更前（已脱敏）：", "Before (masked):")).FontSize(9.5).Bold().TextColor(p.TextDim)
							ui.Text(c, row.BeforeSnippet).FontSize(10).TextColor(p.TextMuted).Wrap()
						}
						ui.Text(c, a.tr("变更后（已脱敏）：", "After (masked):")).FontSize(9.5).Bold().TextColor(p.TextDim)
						if row.AfterSnippet == "" {
							if row.Action == mcpconfig.ActionRemove {
								ui.Text(c, a.tr("（从目标文件中移除此条目）", "(Entry will be removed from target file)")).FontSize(10).TextColor(p.Error)
							} else {
								ui.Text(c, a.tr("（无变更片段）", "(No diff snippet)")).FontSize(10).TextColor(p.TextDim)
							}
						} else {
							ui.Text(c, row.AfterSnippet).FontSize(10).TextColor(p.Text).Wrap()
						}
					})
				}
			})
		}

		if conflictRow != nil {
			a.setPreviewRowConflictDecision(*conflictRow, conflictDecision)
		}
		if confirmRow != nil {
			_ = a.confirmPreviewRowPromotion(confirmRow.OpID, confirmRow.ManagedRev, confirmRow.TargetID)
		}

		// Footer Apply Bar
		ui.Row(c.Key("extmcp-prev-footer")).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			if a.extMCP.busy {
				extMCPDisabledPill(c, p, "extmcp-prev-rebuild-busy", a.tr("重新核对磁盘并预览", "Re-snapshot & Preview"))
			} else if wincPillBtn(c, p, "extmcp-prev-rebuild", a.tr("重新核对磁盘并预览", "Re-snapshot & Preview"), false) {
				a.triggerBuildExternalMCPPreview()
			}
			ui.Box(c).Grow(1)
			canApply := plan != nil && !plan.Blocked && plan.HasChanges && !a.extMCP.busy
			applyLbl := a.tr("应用已选变更", "Apply Selected Changes")
			if a.extMCP.busy {
				applyLbl = a.tr("处理中…", "Working…")
			} else if !canApply {
				if plan != nil && plan.Blocked {
					applyLbl = a.tr("已阻断（请先处理阻断/确认项）", "Blocked (Resolve Issues First)")
				} else if plan != nil && !plan.HasChanges {
					applyLbl = a.tr("0 差异无需写入", "0 Diff — Nothing to Write")
				}
			}
			if canApply {
				if wincPillBtn(c, p, "extmcp-prev-apply", applyLbl, true) {
					a.triggerApplyExternalMCPPreview()
				}
			} else {
				extMCPDisabledPill(c, p, "extmcp-prev-apply-disabled", applyLbl)
			}
		})
	})
}

func (a *App) previewRowDiffSummary(row mcpconfig.PreviewRow) string {
	if row.Status == mcpconfig.RowNoOp {
		if strings.TrimSpace(row.NoOpReason) != "" {
			return row.NoOpReason
		}
		return a.tr("0 差异（幂等）", "0 diff (idempotent)")
	}
	if row.Conflict && row.DefaultSkipped {
		return a.tr("同名冲突 · 默认跳过", "Conflict · Default Skip")
	}
	switch row.Action {
	case mcpconfig.ActionRemove:
		return a.tr("移除现有条目", "Remove existing entry")
	case mcpconfig.ActionPull:
		return a.tr("反向拉回 Gode 托管库", "Pull into Gode catalog")
	case mcpconfig.ActionUpsert:
		if row.BeforeSnippet != "" {
			if row.AllowOverwrite {
				return a.tr("显式覆盖（保留客户端专有字段）", "Explicit overwrite (keeps client fields)")
			}
			return a.tr("覆盖现有同名条目", "Overwrite existing entry")
		}
		return a.tr("新增条目", "Add entry")
	default:
		return string(row.Action)
	}
}

func (a *App) previewRowStatusBadge(row mcpconfig.PreviewRow, p theme.Palette) (string, ui.Color) {
	if row.Conflict && row.DefaultSkipped {
		return a.tr("默认跳过", "Default Skip"), p.Warning
	}
	switch row.Status {
	case mcpconfig.RowReady:
		return a.tr("就绪", "Ready"), p.Success
	case mcpconfig.RowNoOp:
		return a.tr("0 差异", "No-op"), p.TextMuted
	case mcpconfig.RowNeedsConfirm:
		return a.tr("需二次确认", "Needs Confirm"), p.Warning
	case mcpconfig.RowBlocked:
		return a.tr("已阻断", "Blocked"), p.Error
	default:
		return string(row.Status), p.TextMuted
	}
}

func (a *App) renderExternalMCPBatchSection(c *ui.Context, p theme.Palette) {
	ui.Column(c.Key("extmcp-batch-section")).FillWidth().Padding(9, 11).Gap(6).Radius(theme.RadiusBar).
		Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
		if b := a.extMCP.lastBatch; b != nil && len(b.Attempts) > 0 {
			lastAtt := b.Attempts[len(b.Attempts)-1]
			ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Textf(c, a.tr("最近应用批次 %s（第 %d 次尝试）", "Last Apply Batch %s (Attempt #%d)"), b.BatchID, len(b.Attempts)).
					FontSize(11).Bold().TextColor(p.Text)
				ui.Box(c).Grow(1)
				batchInFlight := a.isBatchOpInFlight(b.BatchID)
				if failed := a.failedFilesInLastBatch(); len(failed) > 0 {
					if a.extMCP.busy || batchInFlight {
						extMCPDisabledPill(c, p, "extmcp-retry-busy", a.tr("仅重试失败项", "Retry Failed Only"))
					} else if wincPillBtn(c, p, "extmcp-retry-failed", a.tr("仅重试失败项", "Retry Failed Only"), true) {
						a.triggerRetryFailedExternalMCPBatch()
					}
				}
				if a.lastBatchHasRollbackableFiles() {
					if a.extMCP.busy || batchInFlight {
						extMCPDisabledPill(c, p, "extmcp-rollback-busy", a.tr("条件回滚本批文件", "Conditional Rollback"))
					} else if wincDangerBtn(c, p, "extmcp-rollback-btn", a.tr("条件回滚本批文件", "Conditional Rollback")) {
						a.triggerRollbackLastExternalMCPBatch()
					}
				}
			})

			for i, f := range lastAtt.Files {
				rec := f
				stTxt := string(rec.Status)
				stCol := p.TextMuted
				switch rec.Status {
				case mcpconfig.FileApplySucceeded:
					stTxt = a.tr("已写入", "Written")
					stCol = p.Success
				case mcpconfig.FileApplyNoOp:
					stTxt = a.tr("0 差异(未修改)", "No-op")
					stCol = p.TextMuted
				case mcpconfig.FileApplyFailed:
					stTxt = a.tr("失败", "Failed")
					stCol = p.Error
				case mcpconfig.FileApplyReplacedUnverified:
					stTxt = a.tr("已替换(待核实)", "Replaced (Unverified)")
					stCol = p.Error
				case mcpconfig.FileApplySkipped:
					stTxt = a.tr("跳过", "Skipped")
					stCol = p.Warning
				}
				ui.Row(c.Key(fmt.Sprintf("extmcp-bf-%d", i))).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					extMCPBadge(c, p, stTxt, stCol)
					ui.Text(c, rec.FilePath).FontSize(10).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					if rec.Error != "" {
						ui.Text(c, rec.Error).FontSize(10).TextColor(p.Error).Wrap()
					}
				})
			}
			if a.extMCP.lastApplyErr != "" {
				ui.Text(c, "✕ "+a.extMCP.lastApplyErr).FontSize(10).TextColor(p.Error).Wrap()
			}
		}

		if rp := a.extMCP.retryReviewPlan; rp != nil && len(rp.Rows) > 0 {
			ui.Column(c.Key("extmcp-retry-review")).FillWidth().Padding(8, 10).Gap(5).Radius(4).
				Background(p.Warning.Alpha(0.10)).BorderWidth(1.5).BorderColor(p.Warning.Alpha(0.5)).Children(func() {
				ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, a.tr("重试前需重新确认（目标内容已变更，旧确认决定已撤销，原批次历史已保留）",
						"Re-confirmation Required Before Retry (Target Changed; Old Decision Revoked; Batch Preserved)")).
						FontSize(10.5).Bold().TextColor(p.Warning).Grow(1).MinWidth(0).Wrap()
					if wincPillBtn(c, p, "extmcp-retry-review-close", a.tr("关闭", "Close"), false) {
						a.extMCP.retryReviewPlan = nil
					}
				})
				for ri, rr := range rp.Rows {
					r := rr
					ui.Column(c.Key(fmt.Sprintf("extmcp-rrow-%d-%s", ri, r.OpID))).FillWidth().Padding(6, 8).Gap(3).
						Radius(4).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
						ui.Row(c).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
							ui.Text(c, r.RawName).FontSize(11).Bold().TextColor(p.Text)
							extMCPBadge(c, p, a.externalMCPTargetLabel(r.TargetID), p.Accent)
							extMCPBadge(c, p, a.previewRowDiffSummary(r), p.TextMuted)
							stLbl, stCol := a.previewRowStatusBadge(r, p)
							extMCPBadge(c, p, stLbl, stCol)
						})
						ui.Text(c, r.FilePath).FontSize(9.5).TextColor(p.TextDim).SingleLine().Ellipsis("…").Tooltip(r.FilePath)
						for bi, reason := range r.BlockReasons {
							ui.Text(c.Key(fmt.Sprintf("extmcp-rbr-%d-%d", ri, bi)), "✕ "+reason).FontSize(10).TextColor(p.Error).Wrap()
						}
						if r.BeforeSnippet != "" {
							ui.Text(c, a.tr("当前磁盘内容（已脱敏）：", "Current disk entry (masked):")).FontSize(9.5).Bold().TextColor(p.TextDim)
							ui.Text(c, r.BeforeSnippet).FontSize(10).TextColor(p.TextMuted).Wrap()
						}
						if r.AfterSnippet != "" {
							ui.Text(c, a.tr("期望结果（已脱敏）：", "Desired entry (masked):")).FontSize(9.5).Bold().TextColor(p.TextDim)
							ui.Text(c, r.AfterSnippet).FontSize(10).TextColor(p.Text).Wrap()
						}
					})
				}
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Box(c).Grow(1)
					if a.extMCP.busy {
						extMCPDisabledPill(c, p, "extmcp-retry-newplan-busy", a.tr("按当前磁盘内容生成新预览", "Stage New Preview From Disk"))
					} else if wincPillBtn(c, p, "extmcp-retry-newplan", a.tr("按当前磁盘内容生成新预览", "Stage New Preview From Disk"), true) {
						_ = a.stageRetryBlockedPlanAsNewPreview()
					}
				})
			})
		}

		if rep := a.extMCP.lastRollback; rep != nil {
			ui.Column(c.Key("extmcp-rb-report")).FillWidth().Padding(6, 8).Gap(3).Radius(4).
				Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
				ui.Textf(c, a.tr("条件回滚报告 (%s)：", "Conditional Rollback Report (%s):"), rep.BatchID).
					FontSize(10.5).Bold().TextColor(p.Text)
				for i, rf := range rep.Files {
					lbl := string(rf.Status)
					col := p.TextMuted
					switch rf.Status {
					case mcpconfig.RollbackRestored:
						lbl = a.tr("已恢复原件", "Restored")
						col = p.Success
					case mcpconfig.RollbackDeletedNewFile:
						lbl = a.tr("已删除新建文件", "Deleted New File")
						col = p.Success
					case mcpconfig.RollbackSkippedChanged:
						lbl = a.tr("已跳过(外部已修改)", "Skipped (Modified Externally)")
						col = p.Warning
					case mcpconfig.RollbackSkippedMissing:
						lbl = a.tr("已跳过(无备份)", "Skipped (Missing Backup)")
						col = p.Warning
					case mcpconfig.RollbackFailed:
						lbl = a.tr("回滚失败", "Rollback Failed")
						col = p.Error
					}
					ui.Row(c.Key(fmt.Sprintf("extmcp-rbf-%d", i))).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						extMCPBadge(c, p, lbl, col)
						ui.Text(c, rf.FilePath).FontSize(10).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					})
					if rf.Reason != "" {
						ui.Text(c, rf.Reason).FontSize(9.5).TextColor(p.TextDim).Wrap()
					}
				}
				if a.extMCP.lastRollbackErr != "" {
					ui.Text(c, "✕ "+a.extMCP.lastRollbackErr).FontSize(10).TextColor(p.Error).Wrap()
				}
			})
		}
	})
}

func extMCPBadge(c *ui.Context, p theme.Palette, text string, col ui.Color) {
	ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(col.Alpha(0.14)).Children(func() {
		ui.Text(c, text).FontSize(9.5).Bold().TextColor(col).SingleLine()
	})
}

func extMCPDisabledPill(c *ui.Context, p theme.Palette, key, label string) {
	ui.Row(c.Key(key)).Height(24).Padding(0, 10).Center().Shrink(0).
		Radius(theme.RadiusRow).Background(p.Hover).BorderWidth(1).BorderColor(p.Border).Children(func() {
		ui.Text(c, label).FontSize(11.5).TextColor(p.TextDim).SingleLine()
	})
}
