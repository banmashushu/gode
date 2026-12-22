package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/git"
)

const maxStoredCheckpoints = 60

// FileSnapshot captures the exact pre-edit state of a file before an AI edit
// touches it, preserving any unsaved user buffer edits.
type FileSnapshot struct {
	AbsPath       string           `json:"abs_path"`
	RelPath       string           `json:"rel_path"`
	ExistedOnDisk bool             `json:"existed_on_disk"`
	HadOpenBuffer bool             `json:"had_open_buffer"`
	WasModified   bool             `json:"was_modified"`
	PreContent    string           `json:"pre_content"`
	CapturedAt    time.Time        `json:"captured_at"`
	claimPath     string           // stable even if this path is deleted or renamed
	diskBefore    *editor.Snapshot // saved version, distinct from a dirty buffer
	savedHash     *[sha256.Size]byte
	priorReview   *FileSnapshot
	priorSessions []string
	root          RootIdentity
	hasRoot       bool
	docOpenGen    uint64
}

// TurnCheckpoint groups all pre-edit file snapshots taken during one AI turn,
// enabling Cursor-style "Restore Checkpoint" without clobbering user edits.
type TurnCheckpoint struct {
	ID           string                   `json:"id"`
	SessionID    string                   `json:"session_id,omitempty"`
	Label        string                   `json:"label,omitempty"`
	CreatedAt    time.Time                `json:"created_at"`
	Files        map[string]*FileSnapshot `json:"files"` // clean absPath -> first pre-edit snapshot
	running      bool
	reviewSource string // opaque MCP client ID valid only for this running turn
	task         bool
	claims       map[string]struct{} // canonical paths, protected by Engine.mu
}

// AgentHunk represents one contiguous changed block between the pre-AI snapshot
// baseline and the current live buffer, supporting per-hunk Accept (✓) / Reject (✕).
type AgentHunk struct {
	Index    int      `json:"index"`
	OldStart int      `json:"old_start"` // 0-based line index in baseline
	OldCount int      `json:"old_count"`
	NewStart int      `json:"new_start"` // 0-based line index in current buffer
	NewCount int      `json:"new_count"`
	OldLines []string `json:"old_lines,omitempty"`
	NewLines []string `json:"new_lines,omitempty"`
}

// AgentFileReview summarizes one AI-edited file for the Review Tray and Editor Hunk UI.
type AgentFileReview struct {
	SessionIDs []string `json:"session_ids,omitempty"`
	state      *agentReview
	AbsPath    string      `json:"abs_path"`
	RelPath    string      `json:"rel_path"`
	Added      int         `json:"added"`
	Deleted    int         `json:"deleted"`
	Created    bool        `json:"created,omitempty"`
	Hunks      []AgentHunk `json:"hunks,omitempty"`
}

// BeginCheckpointTurn starts a new Pre-Turn Checkpoint scope so every subsequent
// AI file mutation captures its pre-turn buffer/disk state before editing.
func (e *Engine) BeginCheckpointTurn(sessionID, turnID, label string) string {
	return e.beginCheckpoint(sessionID, turnID, label, false)
}

// BeginTaskCheckpoint registers a scheduled turn without making it the
// default target for foreground tools or the editor.
func (e *Engine) BeginTaskCheckpoint(sessionID, turnID, label string) string {
	return e.beginCheckpoint(sessionID, turnID, label, true)
}

func (e *Engine) beginCheckpoint(sessionID, turnID, label string, task bool) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if strings.TrimSpace(turnID) == "" {
		e.checkpointSeq++
		turnID = fmt.Sprintf("cp-%d-%d", time.Now().UnixMilli(), e.checkpointSeq)
	}
	cp := &TurnCheckpoint{
		ID:        turnID,
		SessionID: sessionID,
		Label:     strings.TrimSpace(label),
		CreatedAt: time.Now(),
		Files:     make(map[string]*FileSnapshot),
		running:   true,
		task:      task,
	}
	e.checkpoints = append(e.checkpoints, cp)
	e.trimCheckpointsLocked()
	if !task {
		e.activeTurnID = turnID
	}
	return turnID
}

func (e *Engine) trimCheckpointsLocked() {
	for len(e.checkpoints) > maxStoredCheckpoints {
		i := slices.IndexFunc(e.checkpoints, func(cp *TurnCheckpoint) bool { return !cp.running })
		if i < 0 {
			return
		}
		e.checkpoints = slices.Delete(e.checkpoints, i, i+1)
	}
}

// EndCheckpointTurn closes the active turn scope while retaining recorded snapshots
// so the user can restore to this checkpoint later.
func (e *Engine) EndCheckpointTurn(turnID string) {
	e.mu.Lock()
	if turnID == "" {
		turnID = e.activeTurnID
	}
	hadFiles := false
	for _, cp := range e.checkpoints {
		if cp.ID == turnID {
			cp.running = false
			cp.reviewSource = ""
			cp.claims = nil
			hadFiles = len(cp.Files) > 0
			break
		}
	}
	if e.activeTurnID == turnID {
		e.activeTurnID = ""
	}
	prevLen := len(e.checkpoints)
	e.trimCheckpointsLocked()
	trimmed := len(e.checkpoints) != prevLen
	e.mu.Unlock()
	if hadFiles || trimmed {
		e.scheduleCheckpointSave()
	}
}

type checkpointTurnKey struct{}

// WithCheckpointTurn binds a tool request to its originating turn. An
// explicit empty ID opts out of the foreground checkpoint, e.g. a worktree.
func WithCheckpointTurn(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, checkpointTurnKey{}, id)
}

func checkpointPath(path string) string {
	key := git.CanonicalPath(path)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		key = strings.ToLower(key)
	}
	return key
}

func pathsOverlap(a, b string) bool {
	sep := string(filepath.Separator)
	return a == b || strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
}

// Reserve the whole write set together so renames and LSP edits cannot
// partially apply before discovering a conflict. Reads never take a claim.
func (e *Engine) reserveCheckpointPaths(ctx context.Context, paths ...string) (*TurnCheckpoint, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.RLock()
	id := e.reviewTurnIDLocked(ctx)
	idle := id == "" && len(e.restoring) == 0 && !slices.ContainsFunc(e.checkpoints, func(cp *TurnCheckpoint) bool { return cp.running })
	e.mu.RUnlock()
	if idle {
		return nil, nil
	}
	keys := make([]string, len(paths))
	for i, path := range paths {
		keys[i] = checkpointPath(path)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for restoring := range e.restoring {
		for i, key := range keys {
			if pathsOverlap(key, restoring) {
				return nil, fmt.Errorf("正在恢复 %s，请稍后重试该文件", filepath.Base(paths[i]))
			}
		}
	}
	var target *TurnCheckpoint
	if id != "" {
		for _, cp := range e.checkpoints {
			if cp.ID == id && cp.running {
				target = cp
				break
			}
		}
		if target == nil {
			return nil, errors.New("编辑检查点已结束，请重试")
		}
	}
	for _, other := range e.checkpoints {
		if !other.running || other == target || (!other.task && (target == nil || !target.task)) {
			continue
		}
		for claimed := range other.claims {
			for i, key := range keys {
				if pathsOverlap(key, claimed) {
					return nil, fmt.Errorf("另一个任务正在修改 %s，请稍后重试该文件", filepath.Base(paths[i]))
				}
			}
		}
	}
	if target != nil {
		if target.claims == nil {
			target.claims = make(map[string]struct{})
		}
		for _, key := range keys {
			target.claims[key] = struct{}{}
		}
	}
	return target, nil
}

// ActiveCheckpointTurnID returns the currently active checkpoint turn ID, if any.
func (e *Engine) ActiveCheckpointTurnID() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.activeTurnID
}

// ListCheckpoints returns copies of recorded turn checkpoints (optionally filtered
// by sessionID when non-empty), in chronological order.
func (e *Engine) ListCheckpoints(sessionID string) []TurnCheckpoint {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]TurnCheckpoint, 0, len(e.checkpoints))
	for _, cp := range e.checkpoints {
		if sessionID != "" && cp.SessionID != sessionID {
			continue
		}
		files := make(map[string]*FileSnapshot, len(cp.Files))
		for k, v := range cp.Files {
			vc := *v
			files[k] = &vc
		}
		out = append(out, TurnCheckpoint{
			ID:        cp.ID,
			SessionID: cp.SessionID,
			Label:     cp.Label,
			CreatedAt: cp.CreatedAt,
			Files:     files,
		})
	}
	return out
}

// HasCheckpoint reports whether checkpointID exists and has at least one
// captured file snapshot at or after that turn in the same session.
func (e *Engine) HasCheckpoint(checkpointID string) bool {
	if checkpointID == "" {
		return false
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	idx := -1
	sessID := ""
	for i, cp := range e.checkpoints {
		if cp.ID == checkpointID {
			idx = i
			sessID = cp.SessionID
			break
		}
	}
	if idx < 0 {
		return false
	}
	for i := idx; i < len(e.checkpoints); i++ {
		cp := e.checkpoints[i]
		if sessID != "" && cp.SessionID != sessID {
			continue
		}
		if len(cp.Files) > 0 {
			return true
		}
	}
	return false
}

// CapturePreEditSnapshot records the exact pre-AI state of absPath before an AI
// tool mutates it. It populates both the current review baseline (if not already
// captured) and the active TurnCheckpoint (if a turn is in progress).
// Calling this multiple times for the same file in one turn is a no-op so the
// original pre-turn content (including user's unsaved edits) is preserved intact.
func (e *Engine) CapturePreEditSnapshot(absPath string) error {
	_, err := e.captureAgentEdits(context.Background(), absPath)
	return err
}

func (e *Engine) captureAgentEdits(ctx context.Context, paths ...string) (*TurnCheckpoint, error) {
	cp, err := e.reserveCheckpointPaths(ctx, paths...)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		e.captureSnapshot(cp, filepath.Clean(path))
	}
	return cp, nil
}

// Use the same owner before and after reading the buffer. A foreground
// conversation can start or finish while the snapshot is being prepared.
func (e *Engine) captureSnapshot(activeCP *TurnCheckpoint, clean string) {
	e.mu.RLock()
	hasBaseline := e.aiBaselines[clean] != nil
	hasTurnSnap := activeCP == nil || activeCP.Files[clean] != nil
	e.mu.RUnlock()

	if hasBaseline && hasTurnSnap {
		return
	}

	doc, _ := e.verifyCachedDocForPath(clean)
	origin, originErr := e.captureDocumentOrigin(clean)

	snap := FileSnapshot{
		AbsPath:    clean,
		claimPath:  checkpointPath(clean),
		RelPath:    e.VirtualRelPath(clean),
		CapturedAt: time.Now(),
	}
	if originErr == nil && origin.HasRoot {
		snap.root = origin.Root
		snap.hasRoot = true
	}
	if info, err := os.Stat(clean); err == nil && !info.IsDir() {
		snap.ExistedOnDisk = true
	}
	if doc != nil && !doc.Meta().BinaryFile {
		docOrig := doc.Origin()
		if docOrig.HasRoot {
			snap.root = docOrig.Root
			snap.hasRoot = true
		}
		snap.docOpenGen = docOrig.OpenGeneration
		snap.HadOpenBuffer = true
		snap.WasModified = doc.Buffer.Modified()
		snap.PreContent = doc.Buffer.String()
		if snap.ExistedOnDisk && doc.Original != nil && (snap.WasModified || doc.Original.LineEnding() != "\n" || doc.Original.MixedLineEndings()) {
			saved := doc.Original.Snapshot()
			snap.diskBefore = &saved
		}
	} else if snap.ExistedOnDisk {
		if data, err := os.ReadFile(clean); err == nil {
			snap.PreContent = string(data)
		}
	}

	e.mu.Lock()
	if e.aiBaselines == nil {
		e.aiBaselines = make(map[string]*FileSnapshot)
	}
	if e.aiBaselines[clean] == nil {
		bCopy := snap
		e.aiBaselines[clean] = &bCopy
	}
	if activeCP != nil && activeCP.Files[clean] == nil {
		tCopy := snap
		if prev := e.aiEdited[clean]; hasBaseline && prev != nil {
			tCopy.priorReview = e.aiBaselines[clean]
			tCopy.priorSessions = prev.sessions
		}
		activeCP.Files[clean] = &tCopy
	}
	e.mu.Unlock()
	e.scheduleCheckpointSave()
}

func (e *Engine) recordCheckpointSave(cp *TurnCheckpoint, path string, data []byte) {
	if cp == nil {
		return
	}
	sum := sha256.Sum256(data)
	e.mu.Lock()
	recorded := false
	if snap := cp.Files[path]; snap != nil {
		snap.savedHash = &sum
		recorded = true
	}
	e.mu.Unlock()
	if recorded {
		e.scheduleCheckpointSave()
	}
}

// restoreFileSnapshot restores a single file to snap (preserving pre-AI unsaved
// buffer state, removing newly created files, or recreating deleted files).
func (e *Engine) restoreFileSnapshot(snap *FileSnapshot) error {
	if snap == nil {
		return nil
	}
	clean := filepath.Clean(snap.AbsPath)
	if snap.hasRoot {
		if err := e.VerifyRootIdentity(snap.root); err != nil {
			return fmt.Errorf("%w: cannot restore %s across drifted workspace root: %w", ErrDocumentOriginDrifted, snap.RelPath, err)
		}
		if err := e.VerifyLeafPathInRootIdentity(clean, snap.root); err != nil {
			return fmt.Errorf("%w: cannot restore %s outside original workspace root: %w", ErrDocumentOriginDrifted, snap.RelPath, err)
		}
	}

	// Case 1: File did not exist before AI created it -> remove from disk & close open doc.
	if !snap.ExistedOnDisk && !snap.HadOpenBuffer {
		e.CloseDocument(clean)
		if err := os.Remove(clean); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove AI-created file %s: %w", snap.RelPath, err)
		}
		e.clearAgentFileState(clean)
		return nil
	}

	// Case 2: File existed on disk (or was open in editor) -> restore exact PreContent.
	doc, open := e.verifyCachedDocForPath(clean)

	diskText := snap.PreContent
	if snap.diskBefore != nil {
		var disk strings.Builder
		if _, err := snap.diskBefore.WriteTo(&disk); err != nil {
			return err
		}
		diskText = disk.String()
	}
	if snap.ExistedOnDisk {
		if _, err := os.Stat(clean); errors.Is(err, os.ErrNotExist) {
			// AI deleted this file on disk -> recreate parent dirs & file.
			if err := os.MkdirAll(filepath.Dir(clean), 0o755); err != nil {
				return fmt.Errorf("restore dir %s: %w", snap.RelPath, err)
			}
			if err := os.WriteFile(clean, []byte(diskText), 0o644); err != nil {
				return fmt.Errorf("restore file %s: %w", snap.RelPath, err)
			}
		} else if !open || !snap.WasModified || snap.savedHash != nil {
			if err := os.WriteFile(clean, []byte(diskText), 0o644); err != nil {
				return fmt.Errorf("restore disk file %s: %w", snap.RelPath, err)
			}
		}
	}

	if open && doc != nil && !doc.Meta().BinaryFile {
		// A save may have replaced the saved version beneath another
		// turn's pending edit. Re-establish that version before the draft.
		if snap.WasModified && snap.savedHash != nil && snap.diskBefore != nil {
			doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: snap.diskBefore.String()})
			doc.Buffer.MarkSaved()
			doc.Original.Reset(diskText)
		}
		doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: snap.PreContent})
		if !snap.WasModified {
			if doc.Original != nil && doc.Original.String() != snap.PreContent && snap.ExistedOnDisk {
				doc.Original.Reset(diskText)
			}
			if doc.Original != nil && doc.Buffer.String() == doc.Original.String() {
				doc.Buffer.MarkSaved()
			}
		}
		e.syncDocToLSP(doc)
	}
	e.mu.Lock()
	if snap.priorReview != nil && e.aiBaselines[clean] == snap.priorReview && e.aiEdited[clean] != nil {
		if len(snap.priorSessions) > 0 {
			e.aiEdited[clean] = &agentReview{sessions: snap.priorSessions}
		}
	} else {
		e.clearAgentFileStateLocked(clean)
	}
	e.mu.Unlock()
	e.scheduleCheckpointSave()
	return nil
}

func (e *Engine) clearAgentFileState(cleanAbs string) {
	e.mu.Lock()
	changed := e.aiEdited[cleanAbs] != nil || e.aiBaselines[cleanAbs] != nil
	e.clearAgentFileStateLocked(cleanAbs)
	e.mu.Unlock()
	if changed {
		e.scheduleCheckpointSave()
	}
}

func (e *Engine) clearAgentFileStateLocked(cleanAbs string) {
	delete(e.aiEdited, cleanAbs)
	delete(e.aiBaselines, cleanAbs)
	if doc := e.docs[cleanAbs]; doc != nil {
		doc.agentDiff = nil
	}
}

// ReconcileAgentEditsOnDisk inspects paths modified externally on disk (e.g.
// via `git checkout` or `rm`) and clears stale AI review badges when an
// AI-created file was removed or an edited file now matches its pre-AI baseline.
func (e *Engine) ReconcileAgentEditsOnDisk(paths ...string) bool {
	if len(paths) == 0 {
		return false
	}
	type candidate struct {
		clean string
		snap  *FileSnapshot
		doc   *Document
	}
	e.mu.RLock()
	if len(e.aiEdited) == 0 {
		e.mu.RUnlock()
		return false
	}
	seen := make(map[string]bool, len(paths))
	var cands []candidate
	for _, p := range paths {
		clean := filepath.Clean(p)
		if seen[clean] || e.aiEdited[clean] == nil {
			continue
		}
		seen[clean] = true
		snap := e.aiBaselines[clean]
		if snap == nil {
			continue
		}
		cands = append(cands, candidate{clean: clean, snap: snap, doc: e.docs[clean]})
	}
	e.mu.RUnlock()

	var stale []string
	for _, cand := range cands {
		if cand.snap.hasRoot && e.VerifyRootIdentity(cand.snap.root) != nil {
			stale = append(stale, cand.clean)
			continue
		}
		candDoc := cand.doc
		if candDoc != nil {
			verified, ok := e.verifyCachedDocForPath(cand.clean)
			if !ok {
				candDoc = nil
			} else {
				candDoc = verified
			}
		}
		if !cand.snap.ExistedOnDisk && !cand.snap.HadOpenBuffer {
			// AI-created file: clear if deleted on disk and not dirty in an open buffer.
			if _, err := os.Stat(cand.clean); errors.Is(err, os.ErrNotExist) {
				if candDoc == nil || !candDoc.Buffer.Modified() {
					stale = append(stale, cand.clean)
				}
			}
			continue
		}
		var curText string
		var haveCur bool
		if candDoc != nil && !candDoc.Meta().BinaryFile {
			curText = candDoc.Buffer.String()
			haveCur = true
		} else if data, err := os.ReadFile(cand.clean); err == nil {
			curText = string(data)
			haveCur = true
		}
		if haveCur && curText == cand.snap.PreContent {
			stale = append(stale, cand.clean)
		}
	}
	if len(stale) == 0 {
		return false
	}
	for _, clean := range stale {
		e.clearAgentFileState(clean)
	}
	return true
}

// RestoreToCheckpoint rewinds all files modified in checkpointID and any subsequent
// turns in the same session back to their exact pre-turn snapshots.
// Returns the sorted list of virtual relative paths that were restored.
func (e *Engine) RestoreToCheckpoint(checkpointID string) ([]string, error) {
	checkpointID = strings.TrimSpace(checkpointID)
	if checkpointID == "" {
		return nil, errors.New("checkpoint id is required")
	}

	e.mu.Lock()
	idx := -1
	var targetSession string
	for i, cp := range e.checkpoints {
		if cp.ID == checkpointID {
			idx = i
			targetSession = cp.SessionID
			break
		}
	}
	if idx < 0 {
		e.mu.Unlock()
		return nil, fmt.Errorf("checkpoint %q not found", checkpointID)
	}

	// Walk backwards from newest to idx (within same session when scoped) so the
	// earliest pre-turn snapshot wins for any file touched across multiple turns.
	merged := make(map[string]*FileSnapshot)
	kept := make([]*TurnCheckpoint, 0, idx)
	rewound := make(map[*TurnCheckpoint]bool)
	for i := 0; i < len(e.checkpoints); i++ {
		cp := e.checkpoints[i]
		inScope := i >= idx && (targetSession == "" || cp.SessionID == targetSession)
		if inScope && cp.running {
			e.mu.Unlock()
			return nil, errors.New("请先停止当前对话的执行，再回退编辑")
		}
		if !inScope {
			kept = append(kept, cp)
		} else {
			rewound[cp] = true
		}
	}
	for i := len(e.checkpoints) - 1; i >= idx; i-- {
		cp := e.checkpoints[i]
		if targetSession != "" && cp.SessionID != targetSession {
			continue
		}
		for abs, snap := range cp.Files {
			sc := *snap
			// The oldest buffer and the most recent save describe the
			// two ends of a multi-turn rollback.
			if later := merged[abs]; later != nil && later.savedHash != nil {
				sc.savedHash = later.savedHash
			}
			merged[abs] = &sc
		}
	}
	// A checkpoint stores a whole file, not just the lines touched by
	// its owner. Do not erase another session's subsequent edits. Check
	// first so a refused restore leaves every snapshot available.
	for _, cp := range kept {
		if cp.SessionID == targetSession {
			continue
		}
		for _, previous := range merged {
			for claim := range cp.claims {
				if pathsOverlap(claim, previous.claimPath) {
					e.mu.Unlock()
					return nil, fmt.Errorf("另一个任务正在修改 %s，无法回退", previous.RelPath)
				}
			}
			for _, newer := range cp.Files {
				if newer.CapturedAt.After(previous.CapturedAt) && pathsOverlap(newer.claimPath, previous.claimPath) {
					e.mu.Unlock()
					return nil, fmt.Errorf("%s 已被其他会话修改，请先回退较新的改动", previous.RelPath)
				}
			}
		}
	}
	if len(e.restoring) != 0 {
		e.mu.Unlock()
		return nil, errors.New("正在恢复其他检查点，请稍后重试")
	}
	e.restoring = make(map[string]bool, len(merged))
	for _, snap := range merged {
		e.restoring[snap.claimPath] = true
	}
	defer func() { e.mu.Lock(); e.restoring = nil; e.mu.Unlock() }()
	e.mu.Unlock()

	// Reserve every path before checking disk hashes or restoring the
	// first file. Refusal must keep all checkpoints and their saved hashes.
	absList := make([]string, 0, len(merged))
	for abs := range merged {
		absList = append(absList, abs)
	}
	release, err := e.reserveSourceWrite(absList...)
	if err != nil {
		return nil, err
	}
	defer release()
	for abs, snap := range merged {
		if snap.savedHash != nil {
			data, err := os.ReadFile(abs)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			if err == nil && sha256.Sum256(data) != *snap.savedHash {
				return nil, fmt.Errorf("%s 在保存后已变更，无法回退", snap.RelPath)
			}
		}
	}
	sort.Strings(absList)

	restored := make([]string, 0, len(absList))
	var firstErr error
	for _, abs := range absList {
		snap := merged[abs]
		if err := e.restoreFileSnapshot(snap); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		restored = append(restored, snap.RelPath)
	}
	if firstErr == nil {
		e.mu.Lock()
		e.checkpoints = slices.DeleteFunc(e.checkpoints, func(cp *TurnCheckpoint) bool { return rewound[cp] })
		e.mu.Unlock()
		e.scheduleCheckpointSave()
	}
	e.notifyChange()
	return restored, firstErr
}

// AgentBaselineContent returns the pre-AI baseline text for absPath (preferring
// the captured Pre-Edit Snapshot over doc.Original so user unsaved edits stay isolated).
func (e *Engine) AgentBaselineContent(absPath string) (string, bool) {
	clean := filepath.Clean(absPath)
	e.mu.RLock()
	snap := e.aiBaselines[clean]
	e.mu.RUnlock()
	if snap != nil {
		if snap.hasRoot && e.VerifyRootIdentity(snap.root) != nil {
			return "", false
		}
		return snap.PreContent, true
	}
	if doc, ok := e.verifyCachedDocForPath(clean); ok && doc != nil && doc.Original != nil {
		return doc.Original.String(), true
	}
	return "", false
}

// One immutable result per open document. Accepting a hunk replaces the
// baseline without changing the live buffer version.
type agentDiff struct {
	baseline             *FileSnapshot
	openGen              uint64
	version, diskVersion uint64
	hunks                []AgentHunk
	ranges               [][2]int
}

func (e *Engine) agentFileDiff(absPath string, allowDisk bool) *agentDiff {
	clean := filepath.Clean(absPath)
	e.mu.RLock()
	if e.aiEdited[clean] == nil {
		e.mu.RUnlock()
		return nil
	}
	snap := e.aiBaselines[clean]
	doc := e.docs[clean]
	var cached *agentDiff
	var docOpenGen uint64
	if doc != nil {
		cached = doc.agentDiff
		docOpenGen = doc.openGen
	}
	e.mu.RUnlock()

	// Fast path for live open documents: avoid per-frame filesystem syscalls when
	// the document is not detached and buffer/baseline/generation are unchanged.
	if doc != nil && !doc.IsDetached() {
		current := doc.Buffer.Snapshot()
		var disk editor.Snapshot
		if snap == nil {
			if doc.Original == nil {
				return nil
			}
			disk = doc.Original.Snapshot()
		}
		if cached != nil && cached.baseline == snap && cached.openGen == docOpenGen && cached.version == current.Version() && cached.diskVersion == disk.Version() {
			return cached
		}
		if snap != nil && snap.hasRoot && e.VerifyRootIdentity(snap.root) != nil {
			return nil
		}
		if verified, ok := e.verifyCachedDocForPath(clean); !ok || verified != doc {
			return nil
		}
		var oldText string
		if snap != nil {
			oldText = snap.PreContent
		} else {
			oldText = disk.String()
		}
		newText := current.String()
		d := &agentDiff{baseline: snap, openGen: docOpenGen, version: current.Version(), diskVersion: disk.Version()}
		d.hunks = computeAgentHunks(oldText, newText)
		if oldText == "" || newText == "" {
			d.ranges = diffChangedNewLineSpans(strings.Split(oldText, "\n"), strings.Split(newText, "\n"))
		} else {
			d.ranges = agentHunkRanges(d.hunks)
		}
		e.mu.Lock()
		if e.docs[clean] == doc && e.aiEdited[clean] != nil && e.aiBaselines[clean] == snap && doc.agentDiff == cached {
			doc.agentDiff = d
		}
		e.mu.Unlock()
		return d
	}

	// Closed files have no reliable content version. Never cache disk reads.
	if allowDisk && snap != nil {
		if snap.hasRoot && e.VerifyRootIdentity(snap.root) != nil {
			return nil
		}
		if data, err := os.ReadFile(clean); err == nil {
			return &agentDiff{hunks: computeAgentHunks(snap.PreContent, string(data))}
		}
	}
	return nil
}

// AgentFileHunks returns caller-owned ordered diff hunks between the pre-AI
// snapshot baseline and the current content of absPath.
func (e *Engine) AgentFileHunks(absPath string) []AgentHunk {
	d := e.agentFileDiff(absPath, true)
	if d == nil {
		return nil
	}
	hunks := slices.Clone(d.hunks)
	for i := range hunks {
		hunks[i].OldLines = slices.Clone(hunks[i].OldLines)
		hunks[i].NewLines = slices.Clone(hunks[i].NewLines)
	}
	return hunks
}

// AcceptAgentHunk accepts a single hunk (0-based index) by advancing the file's
// pre-AI review baseline to include that hunk while keeping remaining hunks pending.
// When the last remaining hunk is accepted, the file's AI review badge clears.
func (e *Engine) AcceptAgentHunk(absPath string, hunkIndex int) error {
	clean := filepath.Clean(absPath)
	if e.IsSharedReview(clean) {
		return ErrReviewChanged
	}
	hunks := e.AgentFileHunks(clean)
	if hunkIndex < 0 || hunkIndex >= len(hunks) {
		return fmt.Errorf("hunk index %d out of range (have %d)", hunkIndex, len(hunks))
	}
	h := hunks[hunkIndex]

	oldText, ok := e.AgentBaselineContent(clean)
	if !ok {
		return errors.New("baseline not found")
	}
	oldLines := splitLinesPreserveEmpty(oldText)
	updatedOld := replaceLineSlice(oldLines, h.OldStart, h.OldCount, h.NewLines)
	newBaseline := strings.Join(updatedOld, "\n")

	e.mu.Lock()
	if e.aiBaselines == nil {
		e.aiBaselines = make(map[string]*FileSnapshot)
	}
	if snap := e.aiBaselines[clean]; snap != nil {
		// Readers may still be computing a diff against the previous snapshot.
		updated := *snap
		updated.PreContent = newBaseline
		e.aiBaselines[clean] = &updated
	} else {
		e.aiBaselines[clean] = &FileSnapshot{
			AbsPath:       clean,
			RelPath:       e.VirtualRelPath(clean),
			ExistedOnDisk: true,
			PreContent:    newBaseline,
			CapturedAt:    time.Now(),
		}
	}
	e.mu.Unlock()

	if len(e.AgentFileHunks(clean)) == 0 {
		e.ClearAgentEdited(clean)
	} else {
		e.scheduleCheckpointSave()
		e.notifyChange()
	}
	return nil
}

// RejectAgentHunk reverts a single hunk (0-based index) in the live buffer back
// to its pre-AI OldLines while preserving all other hunks and user edits.
func (e *Engine) RejectAgentHunk(absPath string, hunkIndex int) error {
	clean := filepath.Clean(absPath)
	release, err := e.reserveSourceWrite(clean)
	if err != nil {
		return err
	}
	defer release()
	if e.IsSharedReview(clean) {
		return ErrReviewChanged
	}
	hunks := e.AgentFileHunks(clean)
	if hunkIndex < 0 || hunkIndex >= len(hunks) {
		return fmt.Errorf("hunk index %d out of range (have %d)", hunkIndex, len(hunks))
	}
	h := hunks[hunkIndex]

	doc, err := e.GetOrOpenDocument(clean)
	if err != nil {
		return err
	}
	curLines := splitLinesPreserveEmpty(doc.Buffer.String())
	updatedCur := replaceLineSlice(curLines, h.NewStart, h.NewCount, h.OldLines)
	newBufText := strings.Join(updatedCur, "\n")

	doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: newBufText})
	if doc.Original != nil && doc.Buffer.String() == doc.Original.String() {
		doc.Buffer.MarkSaved()
	}
	e.syncDocToLSP(doc)

	if len(e.AgentFileHunks(clean)) == 0 {
		e.ClearAgentEdited(clean)
	} else {
		e.scheduleCheckpointSave()
		e.notifyChange()
	}
	return nil
}

func splitLinesPreserveEmpty(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func replaceLineSlice(lines []string, start, count int, replacement []string) []string {
	if start < 0 {
		start = 0
	}
	if start > len(lines) {
		start = len(lines)
	}
	end := start + count
	if end > len(lines) {
		end = len(lines)
	}
	out := make([]string, 0, len(lines)-count+len(replacement))
	out = append(out, lines[:start]...)
	out = append(out, replacement...)
	out = append(out, lines[end:]...)
	return out
}

// computeAgentHunks computes minimal contiguous diff hunks between oldText and newText.
func computeAgentHunks(oldText, newText string) []AgentHunk {
	if oldText == newText {
		return nil
	}
	return computeAgentLineHunks(splitLinesPreserveEmpty(oldText), splitLinesPreserveEmpty(newText))
}

func computeAgentLineHunks(oldLines, newLines []string) []AgentHunk {
	pre := 0
	for pre < len(oldLines) && pre < len(newLines) && oldLines[pre] == newLines[pre] {
		pre++
	}
	suf := 0
	for suf < len(oldLines)-pre && suf < len(newLines)-pre &&
		oldLines[len(oldLines)-1-suf] == newLines[len(newLines)-1-suf] {
		suf++
	}
	oldMid := oldLines[pre : len(oldLines)-suf]
	newMid := newLines[pre : len(newLines)-suf]

	if len(oldMid) == 0 && len(newMid) == 0 {
		return nil
	}
	m, n := len(oldMid), len(newMid)
	if m == 0 || n == 0 || m*n > 250_000 {
		return []AgentHunk{{
			Index:    0,
			OldStart: pre,
			OldCount: m,
			NewStart: pre,
			NewCount: n,
			OldLines: append([]string(nil), oldMid...),
			NewLines: append([]string(nil), newMid...),
		}}
	}

	// Exact LCS to cleanly split scattered edits into independent hunks.
	dp := make([]int, (m+1)*(n+1))
	stride := n + 1
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if oldMid[i] == newMid[j] {
				dp[i*stride+j] = dp[(i+1)*stride+(j+1)] + 1
			} else {
				a, b := dp[(i+1)*stride+j], dp[i*stride+(j+1)]
				if a >= b {
					dp[i*stride+j] = a
				} else {
					dp[i*stride+j] = b
				}
			}
		}
	}

	type editOp struct {
		kind byte // '=' equal, '-' del, '+' add
		oi   int
		ni   int
	}
	var ops []editOp
	i, j := 0, 0
	for i < m && j < n {
		if oldMid[i] == newMid[j] {
			ops = append(ops, editOp{'=', pre + i, pre + j})
			i++
			j++
		} else if dp[(i+1)*stride+j] >= dp[i*stride+(j+1)] {
			ops = append(ops, editOp{'-', pre + i, pre + j})
			i++
		} else {
			ops = append(ops, editOp{'+', pre + i, pre + j})
			j++
		}
	}
	for i < m {
		ops = append(ops, editOp{'-', pre + i, pre + j})
		i++
	}
	for j < n {
		ops = append(ops, editOp{'+', pre + i, pre + j})
		j++
	}

	var hunks []AgentHunk
	k := 0
	for k < len(ops) {
		if ops[k].kind == '=' {
			k++
			continue
		}
		h := AgentHunk{
			Index:    len(hunks),
			OldStart: ops[k].oi,
			NewStart: ops[k].ni,
		}
		for k < len(ops) && ops[k].kind != '=' {
			switch ops[k].kind {
			case '-':
				h.OldLines = append(h.OldLines, oldLines[ops[k].oi])
				h.OldCount++
			case '+':
				h.NewLines = append(h.NewLines, newLines[ops[k].ni])
				h.NewCount++
			}
			k++
		}
		hunks = append(hunks, h)
	}
	return hunks
}
