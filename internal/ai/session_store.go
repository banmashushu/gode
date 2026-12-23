package ai

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"gode/internal/config"
	"gode/internal/filereplace"
	"gode/internal/fsident"
)

// OriginDocComment marks a conversation that answers a comment on a document.
// It shows there rather than in the conversation list.
const OriginDocComment = "doc_comment"

// Session represents one persisted AI conversation scoped to a workspace root
// (stored under ~/.config/gode/ai_sessions/<wsHash>/<id>.json).
type Session struct {
	ID                      string         `json:"id"`
	WorkspaceRoot           string         `json:"workspace_root"`
	TargetID                string         `json:"target_id,omitempty"`
	BoundWorkdir            string         `json:"bound_workdir,omitempty"`
	BoundRepoRoot           string         `json:"bound_repo_root,omitempty"`
	BoundIsWorktree         bool           `json:"bound_is_worktree,omitempty"`
	BoundWorktreeGitDir     string         `json:"bound_worktree_git_dir,omitempty"`
	BoundWorktreeInstanceID string         `json:"bound_worktree_instance_id,omitempty"`
	BoundWorktreeBranch     string         `json:"bound_worktree_branch,omitempty"`
	BoundWorktreeDetached   bool           `json:"bound_worktree_detached,omitempty"`
	ForceReadOnly           bool           `json:"force_read_only,omitempty"`
	AcceptedDeliveryIDs     []string       `json:"accepted_delivery_ids,omitempty"`
	Title                   string         `json:"title"`
	Pinned                  bool           `json:"pinned,omitempty"`
	ScopeRoot               string         `json:"scope_root,omitempty"`
	FollowActiveFile        bool           `json:"follow_active_file,omitempty"`
	ScopeEpoch              uint64         `json:"scope_epoch,omitempty"`
	BackendID               string         `json:"backend_id,omitempty"`
	BackendKind             BackendKind    `json:"backend_kind,omitempty"`
	Model                   string         `json:"model,omitempty"`
	Effort                  string         `json:"effort,omitempty"`
	ServiceTier             string         `json:"service_tier,omitempty"`
	Mode                    AgentMode      `json:"mode,omitempty"`
	Approval                ApprovalPolicy `json:"approval,omitempty"`
	CLISessionID            string         `json:"cli_session_id,omitempty"`
	CLISessionEpoch         uint64         `json:"cli_session_epoch,omitempty"`
	ContextEpoch            uint64         `json:"context_epoch,omitempty"`
	ImportedFrom            string         `json:"imported_from,omitempty"` // "claude", "codex", etc. when imported from local CLI history
	ExternalID              string         `json:"external_id,omitempty"`   // original external session UUID for idempotent re-import
	Origin                  string         `json:"origin,omitempty"`        // where it was started, "" for the chat sidebar
	InputTokens             int            `json:"input_tokens,omitempty"`
	OutputTokens            int            `json:"output_tokens,omitempty"`
	ContextUsed             int            `json:"context_used,omitempty"`
	ContextWindow           int            `json:"context_window,omitempty"`
	WindowEstimated         bool           `json:"window_estimated"`
	CostUSD                 float64        `json:"cost_usd,omitempty"`
	PlanSteps               []PlanStep     `json:"plan_steps,omitempty"`
	PlanIntro               string         `json:"plan_intro,omitempty"`
	CreatedAt               time.Time      `json:"created_at"`
	UpdatedAt               time.Time      `json:"updated_at"`
	Messages                []Message      `json:"messages"`

	// Unexported disk/coordinator file-version provenance (not serialized to JSON).
	loadedCoordPath string // canonical session file path at Load/Save/Snapshot time
	loadedCommitSeq uint64 // coord.commitSeq observed at Load/Save/Snapshot time
	loadedDeleteSeq uint64 // coord.deleteSeq observed at Load/Save/Snapshot time
	hasLoadedCoord  bool   // true iff snapshot originated from disk Load/Save or mounted Manager snapshot
}

// SessionSummary is lightweight metadata used to render the Conversation List
// Popover cleanly across both "Current Workspace" and "All Projects" scopes.
type SessionSummary struct {
	ID            string      `json:"id"`
	WorkspaceRoot string      `json:"workspace_root"`
	WorkspaceName string      `json:"workspace_name"`
	Title         string      `json:"title"`
	Pinned        bool        `json:"pinned,omitempty"`
	ScopeRoot     string      `json:"scope_root,omitempty"`
	BackendID     string      `json:"backend_id,omitempty"`
	BackendKind   BackendKind `json:"backend_kind,omitempty"`
	Model         string      `json:"model,omitempty"`
	CLISessionID  string      `json:"cli_session_id,omitempty"`
	ImportedFrom  string      `json:"imported_from,omitempty"`
	ExternalID    string      `json:"external_id,omitempty"`
	Origin        string      `json:"origin,omitempty"`
	TurnCount     int         `json:"turn_count"`
	PreviewText   string      `json:"preview_text,omitempty"`
	CreatedAt     time.Time   `json:"created_at"`
	UpdatedAt     time.Time   `json:"updated_at"`
}

// PlainText extracts human-readable text from a Message (useful for search,
// cross-backend handoff summaries, and Markdown export).
func (m Message) PlainText() string {
	if m.Role == "user" {
		return m.Text
	}
	var sb strings.Builder
	for _, b := range m.Blocks {
		if b.Type == "text" && b.Text != "" {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(b.Text)
		}
	}
	if sb.Len() == 0 {
		if m.Text != "" {
			return m.Text
		}
		if m.PlanProposal != nil {
			return m.PlanProposal.Content
		}
		return ""
	}
	return sb.String()
}

var sessionIDSeq atomic.Uint64

// NewSessionID generates a collision-free conversation session identifier.
func NewSessionID() string {
	return fmt.Sprintf("s-%d-%d", time.Now().UnixNano(), sessionIDSeq.Add(1))
}

// NewDraftSession creates an in-memory draft session (NOT persisted to disk
// until its first user message is sent, keeping the Conversation List clean).
func NewDraftSession(workspaceRoot, backendID string, kind BackendKind, model string, mode AgentMode, approval ApprovalPolicy) *Session {
	now := time.Now()
	ws := filepath.Clean(workspaceRoot)
	if !isEmptyFSPath(workspaceRoot) {
		ws = safeCleanFSPath(workspaceRoot)
	}
	return &Session{
		ID:            NewSessionID(),
		WorkspaceRoot: ws,
		Title:         "新对话",
		BackendID:     backendID,
		BackendKind:   kind,
		Model:         model,
		Mode:          mode,
		Approval:      approval,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
}

// Continuation binds an external CLI/ACP session handle atomically to the
// ContextEpoch in which it was created so an external session ID is never
// separated from its epoch across copies, merges, rollbacks, or resumes.
type Continuation struct {
	ID         string
	BoundEpoch uint64
}

// ValidFor reports whether c carries a non-empty external session ID bound to
// the exact given contextEpoch (0/0 is valid legacy same-epoch data; an ID with
// BoundEpoch 0 is rejected whenever contextEpoch > 0).
func (c Continuation) ValidFor(contextEpoch uint64) bool {
	return strings.TrimSpace(c.ID) != "" && c.BoundEpoch == contextEpoch
}

// Continuation returns the session's atomic (CLISessionID, CLISessionEpoch) pair.
func (s *Session) Continuation() Continuation {
	if s == nil {
		return Continuation{}
	}
	return Continuation{
		ID:         strings.TrimSpace(s.CLISessionID),
		BoundEpoch: s.CLISessionEpoch,
	}
}

func (s *Session) bindContinuationOnInit(id string) {
	if s == nil {
		return
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	s.CLISessionID = id
	s.CLISessionEpoch = s.ContextEpoch
}

func (s *Session) clearContinuationOnReset(minEpoch uint64) {
	if s == nil {
		return
	}
	s.CLISessionID = ""
	s.CLISessionEpoch = 0
	if minEpoch > s.ContextEpoch {
		s.ContextEpoch = minEpoch
	}
}

// copyContinuationFromAuthoritative atomically copies ContextEpoch, CLISessionID,
// and CLISessionEpoch as one unit from src without ever fabricating BoundEpoch.
func (s *Session) copyContinuationFromAuthoritative(src *Session) {
	if s == nil || src == nil {
		return
	}
	s.ContextEpoch = src.ContextEpoch
	s.CLISessionID = src.CLISessionID
	s.CLISessionEpoch = src.CLISessionEpoch
}

func (s *Session) validContinuationID() (string, uint64, bool) {
	if s == nil {
		return "", 0, false
	}
	c := s.Continuation()
	if !c.ValidFor(s.ContextEpoch) {
		return "", s.ContextEpoch, false
	}
	return c.ID, c.BoundEpoch, true
}

// IsDraft reports whether s has no messages yet (and therefore should not be persisted).
func (s *Session) IsDraft() bool {
	return s == nil || len(s.Messages) == 0
}

// DeriveTitleFromPrompt generates a crisp instant title from the first user prompt.
func DeriveTitleFromPrompt(prompt string) string {
	line := strings.TrimSpace(prompt)
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = strings.TrimSpace(line[:nl])
	}
	line = strings.Join(strings.Fields(line), " ")
	if line == "" {
		return "新对话"
	}
	runes := []rune(line)
	if len(runes) > 28 {
		return string(runes[:28]) + "…"
	}
	return line
}

// Summary returns the lightweight Conversation List metadata for s.
func (s *Session) Summary() SessionSummary {
	turns := 0
	preview := ""
	for _, m := range s.Messages {
		if m.Role == "user" {
			turns++
			if preview == "" {
				preview = m.Text
			}
		}
	}
	wsName := filepath.Base(filepath.Clean(s.WorkspaceRoot))
	if !isEmptyFSPath(s.WorkspaceRoot) {
		wsName = filepath.Base(safeCleanFSPath(s.WorkspaceRoot))
	}
	return SessionSummary{
		ID:            s.ID,
		WorkspaceRoot: s.WorkspaceRoot,
		WorkspaceName: wsName,
		Title:         s.Title,
		Pinned:        s.Pinned,
		ScopeRoot:     s.ScopeRoot,
		BackendID:     s.BackendID,
		BackendKind:   s.BackendKind,
		Model:         s.Model,
		CLISessionID:  s.CLISessionID,
		ImportedFrom:  s.ImportedFrom,
		ExternalID:    s.ExternalID,
		Origin:        s.Origin,
		TurnCount:     turns,
		PreviewText:   preview,
		CreatedAt:     s.CreatedAt,
		UpdatedAt:     s.UpdatedAt,
	}
}

// ExportMarkdown formats the conversation as clean Markdown for clipboard/export.
func (s *Session) ExportMarkdown() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", s.Title)
	for _, m := range s.Messages {
		if m.Role == "user" {
			sb.WriteString("## User\n\n")
			if len(m.Attachments) > 0 {
				var chips []string
				for _, a := range m.Attachments {
					chips = append(chips, "`"+a.Label+"`")
				}
				fmt.Fprintf(&sb, "_Context: %s_\n\n", strings.Join(chips, ", "))
			}
			sb.WriteString(strings.TrimSpace(m.Text) + "\n\n")
			continue
		}
		sb.WriteString("## Assistant\n\n")
		for _, b := range m.Blocks {
			switch b.Type {
			case "text":
				if strings.TrimSpace(b.Text) != "" {
					sb.WriteString(strings.TrimSpace(b.Text) + "\n\n")
				}
			case "tool":
				if b.Tool != nil {
					status := "ok"
					if b.Tool.IsError {
						status = "error"
					}
					fmt.Fprintf(&sb, "- Tool `%s` (%s) [%s]\n", b.Tool.Name, b.Tool.Target, status)
				}
			}
		}
		if m.Error != "" {
			fmt.Fprintf(&sb, "> Error: %s\n\n", m.Error)
		}
	}
	return strings.TrimSpace(sb.String()) + "\n"
}

// Fork creates a new Session branched up to and including messageIndex (0-based).
func (s *Session) Fork(messageIndex int) *Session {
	if s == nil {
		return nil
	}
	if messageIndex < 0 || messageIndex >= len(s.Messages) {
		messageIndex = len(s.Messages) - 1
	}
	now := time.Now()
	cp := cloneSession(s)
	cp.attachLegacyPlan()
	cp.ID = fmt.Sprintf("s-%d", now.UnixNano())
	cp.Title = s.Title + " (分支)"
	cp.Origin = "" // a chat of its own
	cp.Pinned = false
	cp.AcceptedDeliveryIDs = nil
	cp.CreatedAt = now
	cp.UpdatedAt = now
	cp.PlanSteps = nil
	cp.PlanIntro = ""
	cp.loadedCoordPath = ""
	cp.loadedCommitSeq = 0
	cp.loadedDeleteSeq = 0
	cp.hasLoadedCoord = false
	if !cp.Continuation().ValidFor(cp.ContextEpoch) {
		cp.CLISessionID = ""
		cp.CLISessionEpoch = 0
	}
	cp.Messages = cp.Messages[: messageIndex+1 : messageIndex+1]
	if messageIndex >= 0 {
		cp.PlanSteps = slices.Clone(cp.Messages[messageIndex].PlanSteps)
		cp.PlanIntro = cp.Messages[messageIndex].PlanIntro
	}
	return &cp
}

// SessionStore manages persisted AI conversations on disk.
type SessionStore struct {
	baseDir    string
	saveMu     sync.Mutex
	fileSeqMu  sync.Mutex
	fileSeq    map[string]uint64 // fallback per-file sequence when coord is unavailable
	managersMu sync.Mutex
	managers   map[*Manager]struct{} // attached Managers notified on direct Store.Save commits
}

func (st *SessionStore) registerManager(m *Manager) {
	if st == nil || m == nil {
		return
	}
	st.managersMu.Lock()
	if st.managers == nil {
		st.managers = make(map[*Manager]struct{})
	}
	st.managers[m] = struct{}{}
	st.managersMu.Unlock()
}

func (st *SessionStore) unregisterManager(m *Manager) {
	if st == nil || m == nil {
		return
	}
	st.managersMu.Lock()
	delete(st.managers, m)
	st.managersMu.Unlock()
}

// notifyDirectCommit updates the coordinator baseline on any attached Manager
// whose mounted SessionRuntime points to the exact same live *Session pointer s
// (and is not mid-turn), without mutating ANY field of s itself.
// Caller must hold st.saveMu -> coord.mu and MUST NOT hold Manager.mu.
func (st *SessionStore) notifyDirectCommit(s *Session, canonKey string, newCommitSeq, curDeleteSeq, committedScopeEpoch uint64) {
	if st == nil || s == nil || canonKey == "" || newCommitSeq == 0 {
		return
	}
	st.managersMu.Lock()
	if len(st.managers) == 0 {
		st.managersMu.Unlock()
		return
	}
	mgrs := make([]*Manager, 0, len(st.managers))
	for m := range st.managers {
		mgrs = append(mgrs, m)
	}
	st.managersMu.Unlock()

	for _, m := range mgrs {
		if m == nil {
			continue
		}
		m.mu.Lock()
		if !m.closed {
			if rt := m.sessions[s.ID]; rt != nil && rt.Session == s && !rt.Running {
				rt.coordPathKey = canonKey
				rt.coordCommitSeq = newCommitSeq
				rt.coordDelSeq = curDeleteSeq
				rt.hasCoordBase = true
				if committedScopeEpoch > rt.localScopeEpoch {
					rt.localScopeEpoch = committedScopeEpoch
				}
			}
		}
		m.mu.Unlock()
	}
}

// On Windows, os.ReadFile opens a handle without FILE_SHARE_DELETE. A
// concurrent rename over that path can then fail, leaving an unfinished
// reply on disk. Separate windows have separate stores but share session
// files. Guard only the open handle and the final rename/remove, keeping
// JSON processing, directory scans and temporary writes outside the lock.
var windowsSessionFiles sync.RWMutex

func readSessionFile(path string) ([]byte, error) {
	if runtime.GOOS == "windows" {
		windowsSessionFiles.RLock()
		defer windowsSessionFiles.RUnlock()
	}
	return os.ReadFile(path)
}

func replaceSessionFile(tmp, path string) error {
	if runtime.GOOS == "windows" {
		windowsSessionFiles.Lock()
		defer windowsSessionFiles.Unlock()
	}
	return filereplace.Rename(tmp, path)
}

func removeSessionFile(path string) error {
	if runtime.GOOS == "windows" {
		windowsSessionFiles.Lock()
		defer windowsSessionFiles.Unlock()
	}
	return os.Remove(path)
}

// NewSessionStore creates a SessionStore rooted at baseDir (defaults to
// ~/.config/gode/ai_sessions when baseDir is empty).
func NewSessionStore(baseDir string) *SessionStore {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = filepath.Join(filepath.Dir(config.DefaultPath()), "ai_sessions")
	}
	return &SessionStore{baseDir: filepath.Clean(baseDir)}
}

// SessionPolicyState captures the latest committed execution policy,
// workspace/worktree binding, and deletion state of a session shared
// process-wide across Managers and SessionStores pointing at the same
// canonical session file.
type SessionPolicyState struct {
	Initialized         bool
	Deleted             bool
	DeleteSeq           uint64
	CommitSeq           uint64
	Mode                AgentMode
	Approval            ApprovalPolicy
	ForceReadOnly       bool
	BackendID           string
	BackendKind         BackendKind
	Model               string
	ContextEpoch        uint64
	TargetID            string
	WorkspaceRoot       string
	ScopeRoot           string
	FollowActiveFile    bool
	ScopeEpoch          uint64
	BoundWorkdir        string
	BoundRepoRoot       string
	BoundIsWorktree     bool
	BoundWorktreeGitDir string
	BoundWorktreeID     string
	BoundBranch         string
	BoundBranchKnown    bool
	BoundBranchDetached bool
	PendingRebind       bool
}

func sessionPolicyStateFromSession(s *Session, commitSeq, deleteSeq uint64) SessionPolicyState {
	if s == nil {
		return SessionPolicyState{}
	}
	mode, approval, _ := effectiveTurnPolicy(s)
	branch := strings.TrimSpace(s.BoundWorktreeBranch)
	if s.BoundWorktreeDetached {
		branch = ""
	}
	return SessionPolicyState{
		Initialized:         true,
		Deleted:             false,
		DeleteSeq:           deleteSeq,
		CommitSeq:           commitSeq,
		Mode:                mode,
		Approval:            approval,
		ForceReadOnly:       s.ForceReadOnly,
		BackendID:           strings.TrimSpace(s.BackendID),
		BackendKind:         s.BackendKind,
		Model:               strings.TrimSpace(s.Model),
		ContextEpoch:        s.ContextEpoch,
		TargetID:            strings.TrimSpace(s.TargetID),
		WorkspaceRoot:       s.WorkspaceRoot,
		ScopeRoot:           s.ScopeRoot,
		FollowActiveFile:    s.FollowActiveFile,
		ScopeEpoch:          s.ScopeEpoch,
		BoundWorkdir:        s.BoundWorkdir,
		BoundRepoRoot:       s.BoundRepoRoot,
		BoundIsWorktree:     s.BoundIsWorktree,
		BoundWorktreeGitDir: s.BoundWorktreeGitDir,
		BoundWorktreeID:     strings.TrimSpace(s.BoundWorktreeInstanceID),
		BoundBranch:         branch,
		BoundBranchKnown:    s.BoundIsWorktree || branch != "" || s.BoundWorktreeDetached,
		BoundBranchDetached: s.BoundWorktreeDetached,
	}
}

type coordPtrVersion struct {
	commitSeq uint64
	deleteSeq uint64
}

// sessionFileCoord provides process-wide per-canonical-file serialization,
// monotonic commit/delete sequence counters, durable accepted-delivery cache,
// latest committed execution policy/deletion state, and process-wide
// pre-admission delivery reservations shared across all Manager and
// SessionStore instances pointing at the same canonical session file.
//
// Global lock ordering across Manager and SessionStore:
//
//	m.saveMu -> st.saveMu -> coord.mu -> m.mu -> windowsSessionFiles
type sessionFileCoord struct {
	mu                    sync.Mutex
	commitSeq             uint64              // incremented on EVERY committed Save or Delete
	deleteSeq             uint64              // incremented on EVERY committed Delete
	scopeEpoch            uint64              // monotonically incremented on committed ScopeRoot/FollowActiveFile changes (never on title/pin/usage)
	hasScopeBaseline      bool                // true once lastScopeRoot/lastFollowActiveFile is initialized
	lastScopeRoot         string              // last committed ScopeRoot
	lastFollowActiveFile  bool                // last committed FollowActiveFile
	policy                SessionPolicyState  // latest committed policy/binding/deletion state
	acceptedDeliveries    map[string]struct{} // durable accepted DeliveryIDs observed/committed on this file
	diskReceiptsSynced    bool                // true once acceptedDeliveries reflects the latest committed disk state
	lastSyncedInfo        os.FileInfo         // last observed FileInfo for detecting external direct file writes
	lastWrittenHash       [32]byte            // SHA-256 of last committed/loaded JSON payload
	hasWrittenHash        bool                // true once lastWrittenHash reflects the live file
	lastDeletedHash       [32]byte            // SHA-256 of the payload immediately before deletion
	hasLastDeletedHash    bool                // true once lastDeletedHash is recorded on deletion
	sameHashSinceSeq      uint64              // earliest commitSeq since which content continuously equaled lastWrittenHash
	provisionalDeliveries map[string]uint64   // process-wide in-flight pre-admission delivery reservations (deliveryID -> token)
	nextReservationToken  uint64
	pendingRebinds        map[uint64]struct{} // process-wide active worktree rebind tx tokens
	nextRebindToken       uint64
	ptrProvenance         map[weak.Pointer[Session]]coordPtrVersion // last committed version for un-provenanced live *Session pointers (never mutates *Session)
}

// computeNextScopeEpoch is the single-source monotonic ScopeEpoch rule shared
// by SessionStore commits and Manager mutations.
//   - Never downgrades a known non-zero epoch back to 0 or an earlier value.
//   - Advances by +1 over baseEpoch when hasBase is true and
//     (candScopeRoot, candFollow) semantically changed relative to the committed
//     baseline (without double-incrementing if candEpoch is already > baseEpoch).
//   - Leaves ScopeEpoch unchanged on title, pin, usage, message, or repeated
//     identical saves.
func computeNextScopeEpoch(
	hasBase bool,
	baseScopeRoot string,
	baseFollow bool,
	baseEpoch uint64,
	candScopeRoot string,
	candFollow bool,
	candEpoch uint64,
) uint64 {
	floor := baseEpoch
	if candEpoch > floor {
		floor = candEpoch
	}
	if !hasBase {
		return floor
	}
	if candScopeRoot != baseScopeRoot || candFollow != baseFollow {
		if candEpoch > baseEpoch {
			return candEpoch
		}
		return baseEpoch + 1
	}
	return floor
}

var errScopeEpochRetry = errors.New("scope epoch baseline changed during prepare")

func (c *sessionFileCoord) setPolicyFromSessionLocked(s *Session, commitSeq, deleteSeq uint64) {
	if c == nil || s == nil {
		return
	}
	nextEpoch := computeNextScopeEpoch(
		c.hasScopeBaseline,
		c.lastScopeRoot,
		c.lastFollowActiveFile,
		c.scopeEpoch,
		s.ScopeRoot,
		s.FollowActiveFile,
		s.ScopeEpoch,
	)
	c.scopeEpoch = nextEpoch
	c.hasScopeBaseline = true
	c.lastScopeRoot = s.ScopeRoot
	c.lastFollowActiveFile = s.FollowActiveFile
	pol := sessionPolicyStateFromSession(s, commitSeq, deleteSeq)
	pol.ScopeEpoch = c.scopeEpoch
	c.policy = pol
}

func (c *sessionFileCoord) markDeletedLocked(commitSeq, deleteSeq uint64) {
	if c == nil {
		return
	}
	if c.hasWrittenHash {
		c.lastDeletedHash = c.lastWrittenHash
		c.hasLastDeletedHash = true
	}
	c.scopeEpoch++
	c.hasScopeBaseline = false
	c.lastScopeRoot = ""
	c.lastFollowActiveFile = false
	c.policy = SessionPolicyState{
		Initialized: true,
		Deleted:     true,
		DeleteSeq:   deleteSeq,
		CommitSeq:   commitSeq,
		ScopeEpoch:  c.scopeEpoch,
	}
}

func (c *sessionFileCoord) policySnapshot() (SessionPolicyState, bool) {
	if c == nil {
		return SessionPolicyState{}, false
	}
	c.mu.Lock()
	st := c.policy
	pending := len(c.pendingRebinds) > 0
	c.mu.Unlock()
	if !st.Initialized {
		if !pending {
			return SessionPolicyState{}, false
		}
		return SessionPolicyState{
			Initialized:   true,
			PendingRebind: true,
		}, true
	}
	st.PendingRebind = pending
	return st, true
}

func (c *sessionFileCoord) lookupPtrProvenanceLocked(s *Session) (coordPtrVersion, bool) {
	if c == nil || s == nil {
		return coordPtrVersion{}, false
	}
	ver, ok := c.ptrProvenance[weak.Make(s)]
	return ver, ok
}

func (c *sessionFileCoord) lookupPtrProvenance(s *Session) (coordPtrVersion, bool) {
	if c == nil || s == nil {
		return coordPtrVersion{}, false
	}
	wp := weak.Make(s)
	c.mu.Lock()
	ver, ok := c.ptrProvenance[wp]
	c.mu.Unlock()
	return ver, ok
}

func (c *sessionFileCoord) recordPtrProvenanceLocked(s *Session, commitSeq, deleteSeq uint64) {
	if c == nil || s == nil || commitSeq == 0 {
		return
	}
	if c.ptrProvenance == nil {
		c.ptrProvenance = make(map[weak.Pointer[Session]]coordPtrVersion)
	} else if len(c.ptrProvenance) >= 16 {
		for k := range c.ptrProvenance {
			if k.Value() == nil {
				delete(c.ptrProvenance, k)
			}
		}
	}
	c.ptrProvenance[weak.Make(s)] = coordPtrVersion{
		commitSeq: commitSeq,
		deleteSeq: deleteSeq,
	}
}

func (c *sessionFileCoord) snapshot() (commitSeq, deleteSeq uint64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	commitSeq = c.commitSeq
	deleteSeq = c.deleteSeq
	c.mu.Unlock()
	return commitSeq, deleteSeq
}

func (c *sessionFileCoord) recordHashLocked(raw []byte, seq uint64) {
	if c == nil {
		return
	}
	h := sha256.Sum256(raw)
	if !c.hasWrittenHash || c.lastWrittenHash != h {
		c.lastWrittenHash = h
		c.hasWrittenHash = true
		c.sameHashSinceSeq = seq
	}
}

func (c *sessionFileCoord) clearHashLocked(seq uint64) {
	if c == nil {
		return
	}
	c.hasWrittenHash = false
	c.lastWrittenHash = [32]byte{}
	c.sameHashSinceSeq = seq
}

func (c *sessionFileCoord) setAcceptedDeliveriesLocked(ids []string) {
	if c == nil {
		return
	}
	if len(ids) == 0 {
		c.acceptedDeliveries = nil
		c.diskReceiptsSynced = true
		return
	}
	next := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		next[id] = struct{}{}
		if c.provisionalDeliveries != nil {
			delete(c.provisionalDeliveries, id)
		}
	}
	if len(next) == 0 {
		c.acceptedDeliveries = nil
	} else {
		c.acceptedDeliveries = next
	}
	c.diskReceiptsSynced = true
}

func (c *sessionFileCoord) hasAcceptedDeliveryLocked(deliveryID string) bool {
	if c == nil || deliveryID == "" || len(c.acceptedDeliveries) == 0 {
		return false
	}
	_, ok := c.acceptedDeliveries[deliveryID]
	return ok
}

func (c *sessionFileCoord) hasProvisionalDeliveryLocked(deliveryID string) bool {
	if c == nil || deliveryID == "" || len(c.provisionalDeliveries) == 0 {
		return false
	}
	return c.provisionalDeliveries[deliveryID] != 0
}

func (c *sessionFileCoord) reserveProvisionalLocked(deliveryID string) (uint64, bool) {
	if c == nil || deliveryID == "" {
		return 0, false
	}
	if c.provisionalDeliveries[deliveryID] != 0 {
		return 0, false
	}
	c.nextReservationToken++
	tok := c.nextReservationToken
	if c.provisionalDeliveries == nil {
		c.provisionalDeliveries = make(map[string]uint64)
	}
	c.provisionalDeliveries[deliveryID] = tok
	return tok, true
}

func (c *sessionFileCoord) releaseProvisionalLocked(deliveryID string, token uint64) {
	if c == nil || deliveryID == "" || token == 0 || len(c.provisionalDeliveries) == 0 {
		return
	}
	if c.provisionalDeliveries[deliveryID] == token {
		delete(c.provisionalDeliveries, deliveryID)
	}
}

func (c *sessionFileCoord) releaseProvisional(deliveryID string, token uint64) {
	if c == nil || deliveryID == "" || token == 0 {
		return
	}
	c.mu.Lock()
	c.releaseProvisionalLocked(deliveryID, token)
	c.mu.Unlock()
}

type storeSessionKey struct {
	baseDirCanon string
	sessionID    string
}

var (
	sessionFileCoordsMu       sync.Mutex
	sessionFileCoords         = make(map[string]*sessionFileCoord)
	sessionCoordsByStoreAndID = make(map[storeSessionKey]*sessionFileCoord)
)

func sessionFileCoordKey(finalPath string) string {
	if isEmptyFSPath(finalPath) {
		return ""
	}
	if canon := canonicalSchedulePath(finalPath); canon != "" {
		return canon
	}
	return safeCleanFSPath(finalPath)
}

func sessionFileCoordFor(finalPath string) *sessionFileCoord {
	key := sessionFileCoordKey(finalPath)
	if key == "" {
		return nil
	}
	sessionFileCoordsMu.Lock()
	defer sessionFileCoordsMu.Unlock()
	c := sessionFileCoords[key]
	if c == nil {
		c = &sessionFileCoord{}
		sessionFileCoords[key] = c
	}
	return c
}

func (st *SessionStore) baseDirCoordKey() string {
	if st == nil || isEmptyFSPath(st.baseDir) {
		return ""
	}
	if canon := canonicalSchedulePath(st.baseDir); canon != "" {
		return canon
	}
	return safeCleanFSPath(st.baseDir)
}

func (st *SessionStore) registerSessionCoord(sessionID string, coord *sessionFileCoord) {
	if st == nil || coord == nil {
		return
	}
	sid := strings.TrimSpace(sessionID)
	baseKey := st.baseDirCoordKey()
	if sid == "" || baseKey == "" {
		return
	}
	sessionFileCoordsMu.Lock()
	sessionCoordsByStoreAndID[storeSessionKey{baseDirCanon: baseKey, sessionID: sid}] = coord
	sessionFileCoordsMu.Unlock()
}

func (st *SessionStore) lookupRegisteredCoord(sessionID string) *sessionFileCoord {
	if st == nil {
		return nil
	}
	sid := strings.TrimSpace(sessionID)
	baseKey := st.baseDirCoordKey()
	if sid == "" || baseKey == "" {
		return nil
	}
	sessionFileCoordsMu.Lock()
	coord := sessionCoordsByStoreAndID[storeSessionKey{baseDirCanon: baseKey, sessionID: sid}]
	sessionFileCoordsMu.Unlock()
	return coord
}

// LatestPolicyStateForWorkspace returns the latest process-wide committed
// execution policy and deletion state for (workspaceRoot, sessionID) observed
// by any Manager or SessionStore targeting the same canonical session file.
// Callers must NOT hold Manager.mu when calling LatestPolicyStateForWorkspace.
func (st *SessionStore) LatestPolicyStateForWorkspace(workspaceRoot, sessionID string) (SessionPolicyState, bool) {
	if st == nil || strings.TrimSpace(sessionID) == "" {
		return SessionPolicyState{}, false
	}
	if !isEmptyFSPath(workspaceRoot) {
		p := st.sessionFilePath(workspaceRoot, sessionID)
		if coord := sessionFileCoordFor(p); coord != nil {
			if pol, ok := coord.policySnapshot(); ok {
				return pol, true
			}
		}
	}
	return st.LatestPolicyState(sessionID)
}

// LatestPolicyState returns the latest process-wide committed execution policy
// and deletion state for sessionID within this SessionStore's base directory.
// Callers must NOT hold Manager.mu when calling LatestPolicyState.
func (st *SessionStore) LatestPolicyState(sessionID string) (SessionPolicyState, bool) {
	if st == nil {
		return SessionPolicyState{}, false
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return SessionPolicyState{}, false
	}
	if coord := st.lookupRegisteredCoord(sid); coord != nil {
		if pol, ok := coord.policySnapshot(); ok {
			return pol, true
		}
	}
	if loaded := st.loadByID(sid); loaded != nil {
		if coord := st.lookupRegisteredCoord(sid); coord != nil {
			if pol, ok := coord.policySnapshot(); ok {
				return pol, true
			}
		}
		return sessionPolicyStateFromSession(loaded, loaded.loadedCommitSeq, loaded.loadedDeleteSeq), true
	}
	return SessionPolicyState{}, false
}

func statSessionFile(path string) (os.FileInfo, error) {
	if runtime.GOOS == "windows" {
		windowsSessionFiles.RLock()
		defer windowsSessionFiles.RUnlock()
	}
	return fsident.Stat(path)
}

func sameSessionFileStat(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// FileCoordSnapshot returns the current process-wide (commitSeq, deleteSeq)
// baseline for the canonical session file backing (workspaceRoot, sessionID).
// Callers must NOT hold Manager.mu when calling FileCoordSnapshot.
func (st *SessionStore) FileCoordSnapshot(workspaceRoot, sessionID string) (commitSeq, deleteSeq uint64) {
	if st == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(sessionID) == "" {
		return 0, 0
	}
	p := st.sessionFilePath(workspaceRoot, sessionID)
	coord := sessionFileCoordFor(p)
	if coord == nil {
		return 0, 0
	}
	coord.mu.Lock()
	commitSeq = coord.commitSeq
	deleteSeq = coord.deleteSeq
	coord.mu.Unlock()
	return commitSeq, deleteSeq
}

// lookupPointerProvenance returns the exact (commitSeq, deleteSeq) recorded in
// coord.ptrProvenance for the live pointer s without mutating or dereferencing s.
// Callers must NOT hold Manager.mu when calling lookupPointerProvenance.
func (st *SessionStore) lookupPointerProvenance(workspaceRoot, id string, s *Session) (commitSeq, deleteSeq uint64, ok bool) {
	if st == nil || s == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(id) == "" {
		return 0, 0, false
	}
	p := st.sessionFilePath(workspaceRoot, id)
	coord := sessionFileCoordFor(p)
	if coord == nil {
		return 0, 0, false
	}
	ver, found := coord.lookupPtrProvenance(s)
	if !found {
		return 0, 0, false
	}
	return ver.commitSeq, ver.deleteSeq, true
}

func canonicalSessionJSONHash(s *Session) ([32]byte, bool) {
	if s == nil || s.IsDraft() {
		return [32]byte{}, false
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return [32]byte{}, false
	}
	raw = append(raw, '\n')
	return sha256.Sum256(raw), true
}

// resolveAttachCoordBaseline determines the safe (coordPathKey, commitSeq,
// deleteSeq, hasBase) baseline when mounting or first-attaching a Session into
// a Manager. It NEVER upgrades a stale un-provenanced Session to a post-delete
// deleteSeq or a newer divergent commitSeq.
//   - livePtr is used ONLY for weak-pointer lookup (never dereferenced).
//   - snapCopy is an isolated copy of the session safe to inspect/marshal.
//
// Callers must NOT hold Manager.mu when calling resolveAttachCoordBaseline.
func (st *SessionStore) resolveAttachCoordBaseline(workspaceRoot, id string, livePtr *Session, snapCopy *Session) (coordPathKey string, commitSeq, deleteSeq uint64, hasBase bool) {
	if st == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(id) == "" {
		return "", 0, 0, false
	}
	p := st.sessionFilePath(workspaceRoot, id)
	coordPathKey = sessionFileCoordKey(p)
	if snapCopy != nil && snapCopy.hasLoadedCoord && snapCopy.loadedCoordPath != "" && coordPathKey != "" && snapCopy.loadedCoordPath == coordPathKey {
		return coordPathKey, snapCopy.loadedCommitSeq, snapCopy.loadedDeleteSeq, true
	}
	coord := sessionFileCoordFor(p)
	if coord == nil {
		return coordPathKey, 0, 0, false
	}
	// If primary file has never been touched and does not exist on disk, check
	// for a legacy alias path with existing history.
	if _, stErr := statSessionFile(p); errors.Is(stErr, os.ErrNotExist) {
		coord.mu.Lock()
		pristine := coord.commitSeq == 0 && coord.deleteSeq == 0 && !coord.policy.Deleted
		var ptrVer coordPtrVersion
		var ptrFound bool
		if livePtr != nil {
			ptrVer, ptrFound = coord.ptrProvenance[weak.Make(livePtr)]
		}
		coord.mu.Unlock()
		if ptrFound {
			return coordPathKey, ptrVer.commitSeq, ptrVer.deleteSeq, true
		}
		if pristine {
			if alias := st.findAliasPath(workspaceRoot, id); alias != "" {
				p = alias
				coordPathKey = sessionFileCoordKey(p)
				if snapCopy != nil && snapCopy.hasLoadedCoord && snapCopy.loadedCoordPath != "" && snapCopy.loadedCoordPath == coordPathKey {
					return coordPathKey, snapCopy.loadedCommitSeq, snapCopy.loadedDeleteSeq, true
				}
				coord = sessionFileCoordFor(p)
				if coord == nil {
					return coordPathKey, 0, 0, false
				}
			}
		}
	}

	// Fast check for pointer provenance or already-deleted state before any JSON marshaling.
	coord.mu.Lock()
	if livePtr != nil {
		if ptrVer, ok := coord.ptrProvenance[weak.Make(livePtr)]; ok {
			coord.mu.Unlock()
			return coordPathKey, ptrVer.commitSeq, ptrVer.deleteSeq, true
		}
	}
	if coord.policy.Deleted || coord.deleteSeq > 0 {
		// NEVER adopt a post-delete deleteSeq for an un-provenanced session:
		// keep deleteSeq = 0 so any save/send fails closed with ErrSessionReplaced.
		coord.mu.Unlock()
		return coordPathKey, 0, 0, true
	}
	needContentMatch := coord.commitSeq > 0
	if !needContentMatch {
		if _, stErr := statSessionFile(p); stErr == nil {
			needContentMatch = true
		}
	}
	if !needContentMatch {
		// Truly never existed on disk or in this process: fresh draft baseline.
		coord.mu.Unlock()
		return coordPathKey, 0, 0, false
	}
	coord.mu.Unlock()

	// Marshal snapCopy OUTSIDE coord.mu, then re-verify under coord.mu.
	snapHash, hasSnapHash := canonicalSessionJSONHash(snapCopy)

	coord.mu.Lock()
	defer coord.mu.Unlock()
	if livePtr != nil {
		if ptrVer, ok := coord.ptrProvenance[weak.Make(livePtr)]; ok {
			return coordPathKey, ptrVer.commitSeq, ptrVer.deleteSeq, true
		}
	}
	if coord.policy.Deleted || coord.deleteSeq > 0 {
		return coordPathKey, 0, 0, true
	}
	curInfo, stErr := statSessionFile(p)
	fileExists := stErr == nil
	if fileExists && (!coord.hasWrittenHash || coord.lastSyncedInfo == nil || !sameSessionFileStat(coord.lastSyncedInfo, curInfo)) {
		if diskRaw, rErr := readSessionFile(p); rErr == nil {
			if coord.commitSeq == 0 && !coord.hasWrittenHash {
				coord.commitSeq = 1
			}
			coord.recordHashLocked(diskRaw, coord.commitSeq)
			coord.lastSyncedInfo = curInfo
			if ds, dErr := decodeStoredSession(diskRaw); dErr == nil && ds != nil {
				coord.setAcceptedDeliveriesLocked(ds.AcceptedDeliveryIDs)
				coord.setPolicyFromSessionLocked(ds, coord.commitSeq, coord.deleteSeq)
			}
		}
	}
	if coord.commitSeq == 0 && !fileExists {
		return coordPathKey, 0, 0, false
	}
	// Only adopt coord.commitSeq if snapCopy's canonical content matches the
	// live committed file on disk and the session is not deleted.
	if fileExists && hasSnapHash && coord.hasWrittenHash && coord.lastWrittenHash == snapHash {
		return coordPathKey, coord.commitSeq, coord.deleteSeq, true
	}
	// Divergent content: pin to commitSeq = 0 so any save/send fails closed
	// with ErrSessionVersionConflict and LatestEffectivePolicy sees newer coord state.
	return coordPathKey, 0, 0, true
}

// beginPendingRebind registers an active worktree rebind transaction on the
// process-wide sessionFileCoord so other Managers and SessionStores observe
// PendingRebind == true until the returned release function is invoked.
// Callers must NOT hold Manager.mu when calling beginPendingRebind or its
// returned release function.
func (st *SessionStore) beginPendingRebind(workspaceRoot, sessionID string) func() {
	if st == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	p := st.resolveExistingOrPrimaryPath(workspaceRoot, sessionID)
	coord := sessionFileCoordFor(p)
	if coord == nil {
		return nil
	}
	st.registerSessionCoord(sessionID, coord)
	coord.mu.Lock()
	coord.nextRebindToken++
	tok := coord.nextRebindToken
	if coord.pendingRebinds == nil {
		coord.pendingRebinds = make(map[uint64]struct{})
	}
	coord.pendingRebinds[tok] = struct{}{}
	coord.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			coord.mu.Lock()
			delete(coord.pendingRebinds, tok)
			coord.mu.Unlock()
		})
	}
}

func (st *SessionStore) fileCoordKey(workspaceRoot, sessionID string) string {
	if st == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	return sessionFileCoordKey(st.sessionFilePath(workspaceRoot, sessionID))
}

func (st *SessionStore) resolveExistingOrPrimaryPath(workspaceRoot, sessionID string) string {
	if st == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	p := st.sessionFilePath(workspaceRoot, sessionID)
	if _, err := statSessionFile(p); err == nil {
		return p
	}
	if alias := st.findAliasPath(workspaceRoot, sessionID); alias != "" {
		return alias
	}
	return p
}

func (st *SessionStore) hasAcceptedDeliveryForPath(workspaceRoot, sessionID, deliveryID string, rtHasBase bool, rtCommitSeq uint64) bool {
	if st == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(deliveryID) == "" {
		return false
	}
	p := st.sessionFilePath(workspaceRoot, sessionID)
	coord := sessionFileCoordFor(p)
	if coord == nil {
		return false
	}
	coord.mu.Lock()
	if coord.hasAcceptedDeliveryLocked(deliveryID) {
		coord.mu.Unlock()
		return true
	}
	needRead := !coord.diskReceiptsSynced || !rtHasBase || coord.commitSeq != rtCommitSeq
	if !needRead {
		if curInfo, statErr := statSessionFile(p); statErr == nil && !sameSessionFileStat(coord.lastSyncedInfo, curInfo) {
			needRead = true
		}
	}
	var fileNotExist bool
	if needRead {
		raw, err := readSessionFile(p)
		if err == nil {
			if diskSess, decErr := decodeStoredSession(raw); decErr == nil && diskSess != nil {
				coord.setAcceptedDeliveriesLocked(diskSess.AcceptedDeliveryIDs)
				coord.lastSyncedInfo, _ = statSessionFile(p)
				coord.recordHashLocked(raw, coord.commitSeq)
				if coord.hasAcceptedDeliveryLocked(deliveryID) {
					coord.mu.Unlock()
					return true
				}
			}
		} else if errors.Is(err, os.ErrNotExist) {
			fileNotExist = true
			coord.setAcceptedDeliveriesLocked(nil)
			coord.lastSyncedInfo = nil
			coord.clearHashLocked(coord.commitSeq)
		}
	}
	coord.mu.Unlock()

	if fileNotExist {
		if alt, _ := st.aliasSession(workspaceRoot, sessionID, p); alt != nil {
			return slices.Contains(alt.AcceptedDeliveryIDs, deliveryID)
		}
	}
	return false
}

func (st *SessionStore) hasProvisionalDelivery(workspaceRoot, sessionID, deliveryID string) bool {
	if st == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(deliveryID) == "" {
		return false
	}
	p := st.resolveExistingOrPrimaryPath(workspaceRoot, sessionID)
	coord := sessionFileCoordFor(p)
	if coord == nil {
		return false
	}
	coord.mu.Lock()
	reserved := coord.hasProvisionalDeliveryLocked(deliveryID)
	coord.mu.Unlock()
	return reserved
}

func workspaceHash(rootDir string) string {
	raw := rootDir
	if !isEmptyFSPath(raw) && containsDotDot(raw) {
		raw = safeCleanFSPath(raw)
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		abs = raw
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return hex.EncodeToString(sum[:8])
}

func (st *SessionStore) sessionFilePath(workspaceRoot, sessionID string) string {
	safeID := strings.ReplaceAll(filepath.Base(strings.TrimSpace(sessionID)), "..", "_")
	return filepath.Join(st.baseDir, workspaceHash(workspaceRoot), safeID+".json")
}

// Save atomically persists s to disk while treating s as strictly read-only.
// Draft sessions with zero messages are ignored. Enforces BOTH delete generation
// (ErrSessionReplaced) AND commit version (ErrSessionVersionConflict) sampled
// before temporary-file preparation so stale snapshots and concurrent writers
// never overwrite newer history or accepted delivery receipts.
func (st *SessionStore) Save(s *Session) error {
	_, _, _, _, err := st.saveDirectWithCommitGateProvenance(s, nil)
	return err
}

// SaveReturningProvenance atomically persists s to disk (treating s as
// strictly read-only) and returns a deep clone stamped with the exact committed
// coordinator provenance (loadedCoordPath, loadedCommitSeq, loadedDeleteSeq)
// and committed ScopeEpoch.
// Newly created unmounted sessions (e.g. scheduled follow-ups) should use this
// helper before PutSession so a delete or modification between Save and
// PutSession can never be masked by sampling post-delete coordinator state.
// For draft sessions (0 messages), returns a deep clone of s with nil error.
func (st *SessionStore) SaveReturningProvenance(s *Session) (*Session, error) {
	if s == nil {
		return nil, nil
	}
	cp := cloneSession(s)
	if st == nil || s.IsDraft() {
		return &cp, nil
	}
	canonKey, commitSeq, delSeq, scopeEpoch, err := st.saveDirectWithCommitGateProvenance(s, nil)
	if err != nil {
		return nil, err
	}
	if scopeEpoch > cp.ScopeEpoch {
		cp.ScopeEpoch = scopeEpoch
	}
	if canonKey != "" && commitSeq > 0 {
		cp.hasLoadedCoord = true
		cp.loadedCoordPath = canonKey
		cp.loadedCommitSeq = commitSeq
		cp.loadedDeleteSeq = delSeq
	}
	return &cp, nil
}

// SaveWithCommitGate prepares and writes the serialized temporary file outside
// st.saveMu while treating s as strictly read-only, then acquires
// st.saveMu -> coord.mu, enforces BOTH delete generation (ErrSessionReplaced)
// AND commit version (ErrSessionVersionConflict), and invokes gate with the
// final atomic rename closure. If gate is nil, the rename executes directly
// under st.saveMu -> coord.mu. On any conflict, error, or aborted commit, the
// temporary file is removed and the live session file and coordinator state are
// left completely untouched.
func (st *SessionStore) SaveWithCommitGate(s *Session, gate func(commit func() error) error) error {
	_, _, _, _, err := st.saveDirectWithCommitGateProvenance(s, gate)
	return err
}

func (st *SessionStore) saveDirectWithCommitGateProvenance(s *Session, gate func(commit func() error) error) (committedKey string, committedSeq, committedDelSeq, committedScopeEpoch uint64, err error) {
	if st == nil || s == nil || s.IsDraft() {
		return "", 0, 0, 0, nil
	}
	if strings.TrimSpace(s.ID) == "" || isEmptyFSPath(s.WorkspaceRoot) {
		return "", 0, 0, 0, errors.New("session id and workspace_root are required")
	}
	p := st.sessionFilePath(s.WorkspaceRoot, s.ID)
	canonKey := sessionFileCoordKey(p)
	coord := sessionFileCoordFor(p)

	// Sample expected (commitSeq, deleteSeq) BEFORE JSON marshaling, temp-file
	// preparation, or st.saveMu acquisition. Never adopt a post-delete
	// deleteSeq for an un-provenanced session.
	var expectedCommitSeq, expectedDelSeq uint64
	var hasProvenance bool
	var fromExplicitCoord bool
	if s.hasLoadedCoord && s.loadedCoordPath != "" && canonKey != "" && s.loadedCoordPath == canonKey {
		expectedCommitSeq = s.loadedCommitSeq
		expectedDelSeq = s.loadedDeleteSeq
		hasProvenance = true
		fromExplicitCoord = true
	} else if coord != nil {
		coord.mu.Lock()
		if ptrVer, ok := coord.ptrProvenance[weak.Make(s)]; ok {
			expectedCommitSeq = ptrVer.commitSeq
			expectedDelSeq = ptrVer.deleteSeq
			hasProvenance = true
		} else {
			expectedCommitSeq = coord.commitSeq
			expectedDelSeq = coord.deleteSeq
		}
		coord.mu.Unlock()
	}

	_, _, committedScopeEpoch, _, err = st.saveWithCoordCommitGateInternal(s, false, "", func(
		curCommitSeq, curDeleteSeq, preparedScopeEpoch uint64,
		rawHash [32]byte,
		c *sessionFileCoord,
		cKey string,
		commit func() (uint64, os.FileInfo, error),
	) error {
		if c != nil {
			if curDeleteSeq != expectedDelSeq {
				return ErrSessionReplaced
			}
			if !hasProvenance {
				curInfo, stErr := statSessionFile(p)
				if stErr != nil && !errors.Is(stErr, os.ErrNotExist) {
					return stErr
				}
				fileExists := stErr == nil
				if !fileExists && c.policy.Deleted && c.hasLastDeletedHash && rawHash == c.lastDeletedHash {
					return ErrSessionReplaced
				}
				if fileExists {
					if !c.hasWrittenHash || c.lastSyncedInfo == nil || !sameSessionFileStat(c.lastSyncedInfo, curInfo) {
						diskRaw, rErr := readSessionFile(p)
						if rErr == nil {
							c.recordHashLocked(diskRaw, c.commitSeq)
							c.lastSyncedInfo = curInfo
							if ds, dErr := decodeStoredSession(diskRaw); dErr == nil && ds != nil {
								c.setAcceptedDeliveriesLocked(ds.AcceptedDeliveryIDs)
								c.setPolicyFromSessionLocked(ds, c.commitSeq, c.deleteSeq)
							}
						} else if !errors.Is(rErr, os.ErrNotExist) {
							return rErr
						}
					}
					sameContent := c.hasWrittenHash && c.lastWrittenHash == rawHash &&
						(curCommitSeq == expectedCommitSeq || c.sameHashSinceSeq <= expectedCommitSeq || (expectedCommitSeq == 0 && c.sameHashSinceSeq == 1))
					if !sameContent {
						return ErrSessionVersionConflict
					}
				} else if curCommitSeq != expectedCommitSeq {
					return ErrSessionVersionConflict
				}
			} else if curCommitSeq != expectedCommitSeq {
				sameContent := false
				if c.hasWrittenHash && c.lastWrittenHash == rawHash {
					fileUnchanged := c.lastSyncedInfo == nil
					if !fileUnchanged {
						if curInfo, stErr := statSessionFile(p); stErr == nil && sameSessionFileStat(c.lastSyncedInfo, curInfo) {
							fileUnchanged = true
						}
					}
					if fileUnchanged {
						sameContent = c.sameHashSinceSeq <= expectedCommitSeq
					}
				}
				if !sameContent {
					return ErrSessionVersionConflict
				}
			}
		}
		doCommit := func() error {
			seq, _, cErr := commit()
			if cErr != nil {
				return cErr
			}
			committedKey = cKey
			committedSeq = seq
			committedDelSeq = curDeleteSeq
			committedScopeEpoch = preparedScopeEpoch
			if c != nil && !fromExplicitCoord {
				c.recordPtrProvenanceLocked(s, seq, curDeleteSeq)
			}
			st.notifyDirectCommit(s, cKey, seq, curDeleteSeq, preparedScopeEpoch)
			return nil
		}
		if gate != nil {
			return gate(doCommit)
		}
		return doCommit()
	})
	return committedKey, committedSeq, committedDelSeq, committedScopeEpoch, err
}

// SaveWithCoordCommitGate prepares and writes the serialized temporary file
// outside all locks while treating s as strictly read-only, then acquires
// st.saveMu -> coord.mu and invokes gate with the process-wide
// (curCommitSeq, curDeleteSeq) and atomic commit closure.
func (st *SessionStore) SaveWithCoordCommitGate(
	s *Session,
	gate func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, os.FileInfo, error)) error,
) (newCommitSeq, curDeleteSeq uint64, writtenInfo os.FileInfo, err error) {
	newCommitSeq, curDeleteSeq, _, writtenInfo, err = st.saveWithCoordCommitGateDetailed(s, false, "", gate)
	return newCommitSeq, curDeleteSeq, writtenInfo, err
}

func (st *SessionStore) saveWithCoordCommitGateDetailed(
	s *Session,
	allowReceiptRetraction bool,
	retractDeliveryID string,
	gate func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, os.FileInfo, error)) error,
) (newCommitSeq, curDeleteSeq, committedScopeEpoch uint64, writtenInfo os.FileInfo, err error) {
	if gate == nil {
		return st.saveWithCoordCommitGateInternal(s, allowReceiptRetraction, retractDeliveryID, nil)
	}
	return st.saveWithCoordCommitGateInternal(s, allowReceiptRetraction, retractDeliveryID, func(
		curCommitSeq, curDel, _ uint64,
		_ [32]byte,
		_ *sessionFileCoord,
		_ string,
		commit func() (uint64, os.FileInfo, error),
	) error {
		return gate(curCommitSeq, curDel, commit)
	})
}

func (st *SessionStore) saveWithCoordCommitGateAllowReceiptRetraction(
	s *Session,
	gate func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, os.FileInfo, error)) error,
) (newCommitSeq, curDeleteSeq uint64, writtenInfo os.FileInfo, err error) {
	newCommitSeq, curDeleteSeq, _, writtenInfo, err = st.saveWithCoordCommitGateDetailed(s, true, "", gate)
	return newCommitSeq, curDeleteSeq, writtenInfo, err
}

func (st *SessionStore) saveWithCoordCommitGateRetractDelivery(
	s *Session,
	retractDeliveryID string,
	gate func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, os.FileInfo, error)) error,
) (newCommitSeq, curDeleteSeq, committedScopeEpoch uint64, writtenInfo os.FileInfo, err error) {
	return st.saveWithCoordCommitGateDetailed(s, false, strings.TrimSpace(retractDeliveryID), gate)
}

func (st *SessionStore) saveWithCoordCommitGateInternal(
	s *Session,
	allowReceiptRetraction bool,
	retractDeliveryID string,
	gate func(curCommitSeq, curDeleteSeq, preparedScopeEpoch uint64, rawHash [32]byte, coord *sessionFileCoord, canonKey string, commit func() (uint64, os.FileInfo, error)) error,
) (newCommitSeq, curDeleteSeq, committedScopeEpoch uint64, writtenInfo os.FileInfo, err error) {
	if st == nil || s == nil || s.IsDraft() {
		return 0, 0, 0, nil, nil
	}
	if strings.TrimSpace(s.ID) == "" || isEmptyFSPath(s.WorkspaceRoot) {
		return 0, 0, 0, nil, errors.New("session id and workspace_root are required")
	}
	p := st.sessionFilePath(s.WorkspaceRoot, s.ID)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, 0, 0, nil, err
	}
	canonKey := sessionFileCoordKey(p)
	coord := sessionFileCoordFor(p)
	st.registerSessionCoord(s.ID, coord)

	retractID := strings.TrimSpace(retractDeliveryID)

	for scopeAttempt := 0; scopeAttempt < 5; scopeAttempt++ {
		// Compute authoritative ScopeEpoch from the committed coordinator/disk
		// baseline BEFORE marshaling JSON so disk JSON, coordinator, and
		// Manager runtimes always publish the exact same monotonic epoch.
		var baseHas bool
		var baseScopeRoot string
		var baseFollow bool
		var baseEpoch uint64
		if coord != nil {
			coord.mu.Lock()
			if coord.hasScopeBaseline {
				baseHas = true
				baseScopeRoot = coord.lastScopeRoot
				baseFollow = coord.lastFollowActiveFile
				baseEpoch = coord.scopeEpoch
			} else {
				baseEpoch = coord.scopeEpoch
				if diskRaw, rErr := readSessionFile(p); rErr == nil {
					if ds, dErr := decodeStoredSession(diskRaw); dErr == nil && ds != nil {
						baseHas = true
						baseScopeRoot = ds.ScopeRoot
						baseFollow = ds.FollowActiveFile
						if ds.ScopeEpoch > baseEpoch {
							baseEpoch = ds.ScopeEpoch
						}
					}
				}
			}
			coord.mu.Unlock()
		}
		preparedScopeEpoch := computeNextScopeEpoch(
			baseHas,
			baseScopeRoot,
			baseFollow,
			baseEpoch,
			s.ScopeRoot,
			s.FollowActiveFile,
			s.ScopeEpoch,
		)
		toWrite := *s
		toWrite.ScopeEpoch = preparedScopeEpoch

		raw, mErr := json.MarshalIndent(&toWrite, "", "  ")
		if mErr != nil {
			return 0, 0, 0, nil, mErr
		}
		raw = append(raw, '\n')
		rawHash := sha256.Sum256(raw)
		tmpFile, tErr := os.CreateTemp(dir, ".sess-*.tmp")
		if tErr != nil {
			return 0, 0, 0, nil, tErr
		}
		tmpPath := tmpFile.Name()
		cleanupTmp := true
		removeTmp := func() {
			if cleanupTmp {
				_ = os.Remove(tmpPath)
			}
		}
		if _, wErr := tmpFile.Write(raw); wErr != nil {
			_ = tmpFile.Close()
			removeTmp()
			return 0, 0, 0, nil, wErr
		}
		if cErr := tmpFile.Close(); cErr != nil {
			removeTmp()
			return 0, 0, 0, nil, cErr
		}
		if chErr := os.Chmod(tmpPath, 0o600); chErr != nil {
			removeTmp()
			return 0, 0, 0, nil, chErr
		}

		attemptErr := func() error {
			defer removeTmp()
			st.saveMu.Lock()
			defer st.saveMu.Unlock()
			if coord != nil {
				coord.mu.Lock()
				defer coord.mu.Unlock()
			}
			var curCommit uint64
			if coord != nil {
				curCommit = coord.commitSeq
				curDeleteSeq = coord.deleteSeq
				// Enforce monotonic non-retraction of committed delivery receipts at
				// every formal commit point unless explicitly authorized for rollback
				// compensation of an unadmitted/guaranteed-unsent delivery batch.
				if !allowReceiptRetraction {
					needSync := !coord.diskReceiptsSynced
					if !needSync && coord.lastSyncedInfo != nil {
						if curInfo, stErr := statSessionFile(p); stErr == nil && !sameSessionFileStat(coord.lastSyncedInfo, curInfo) {
							needSync = true
						}
					}
					if needSync {
						if diskRaw, rErr := readSessionFile(p); rErr == nil {
							if ds, dErr := decodeStoredSession(diskRaw); dErr == nil && ds != nil {
								coord.setAcceptedDeliveriesLocked(ds.AcceptedDeliveryIDs)
								coord.lastSyncedInfo, _ = statSessionFile(p)
								coord.recordHashLocked(diskRaw, coord.commitSeq)
								coord.setPolicyFromSessionLocked(ds, coord.commitSeq, coord.deleteSeq)
							}
						} else if errors.Is(rErr, os.ErrNotExist) {
							coord.setAcceptedDeliveriesLocked(nil)
							coord.lastSyncedInfo = nil
							coord.clearHashLocked(coord.commitSeq)
						}
					}
					for did := range coord.acceptedDeliveries {
						if retractID != "" && did == retractID {
							continue
						}
						if !slices.Contains(toWrite.AcceptedDeliveryIDs, did) {
							return ErrSessionVersionConflict
						}
					}
				}
			} else {
				st.fileSeqMu.Lock()
				curCommit = st.fileSeq[p]
				st.fileSeqMu.Unlock()
			}
			commit := func() (uint64, os.FileInfo, error) {
				if coord != nil {
					liveWant := computeNextScopeEpoch(
						coord.hasScopeBaseline,
						coord.lastScopeRoot,
						coord.lastFollowActiveFile,
						coord.scopeEpoch,
						s.ScopeRoot,
						s.FollowActiveFile,
						s.ScopeEpoch,
					)
					if liveWant != preparedScopeEpoch {
						return 0, nil, errScopeEpochRetry
					}
				}
				if rErr := replaceSessionFile(tmpPath, p); rErr != nil {
					return 0, nil, rErr
				}
				cleanupTmp = false
				info, _ := statSessionFile(p)
				var nextCommit uint64
				if coord != nil {
					coord.commitSeq++
					nextCommit = coord.commitSeq
					coord.setAcceptedDeliveriesLocked(toWrite.AcceptedDeliveryIDs)
					coord.setPolicyFromSessionLocked(&toWrite, nextCommit, curDeleteSeq)
					coord.lastSyncedInfo = info
					if !coord.hasWrittenHash || coord.lastWrittenHash != rawHash {
						coord.lastWrittenHash = rawHash
						coord.hasWrittenHash = true
						coord.sameHashSinceSeq = nextCommit
					}
				} else {
					st.fileSeqMu.Lock()
					if st.fileSeq == nil {
						st.fileSeq = make(map[string]uint64)
					}
					st.fileSeq[p]++
					nextCommit = st.fileSeq[p]
					st.fileSeqMu.Unlock()
				}
				newCommitSeq = nextCommit
				committedScopeEpoch = preparedScopeEpoch
				writtenInfo = info
				return nextCommit, info, nil
			}
			if gate != nil {
				return gate(curCommit, curDeleteSeq, preparedScopeEpoch, rawHash, coord, canonKey, commit)
			}
			_, _, cErr := commit()
			return cErr
		}()
		if errors.Is(attemptErr, errScopeEpochRetry) {
			continue
		}
		if attemptErr != nil {
			return 0, curDeleteSeq, 0, nil, attemptErr
		}
		return newCommitSeq, curDeleteSeq, committedScopeEpoch, writtenInfo, nil
	}
	return 0, curDeleteSeq, 0, nil, ErrSessionVersionConflict
}

func (st *SessionStore) saveWithCommitGateSeq(s *Session, gate func(currentFileSeq uint64, commit func() (uint64, error)) error) error {
	if gate == nil {
		_, _, _, err := st.SaveWithCoordCommitGate(s, nil)
		return err
	}
	_, _, _, err := st.SaveWithCoordCommitGate(s, func(curCommitSeq, _ uint64, commit func() (uint64, os.FileInfo, error)) error {
		return gate(curCommitSeq, func() (uint64, error) {
			seq, _, err := commit()
			return seq, err
		})
	})
	return err
}

var sessionStageSeq atomic.Uint64

// SaveStaging writes and syncs s to an isolated staging file
// (<sessionFilePath>.rebind-<seq>.tmp) in the same workspace directory without
// touching the live <id>.json file. Draft sessions with zero messages return
// ("", nil).
func (st *SessionStore) SaveStaging(s *Session) (string, error) {
	if st == nil || s == nil || s.IsDraft() {
		return "", nil
	}
	if strings.TrimSpace(s.ID) == "" || isEmptyFSPath(s.WorkspaceRoot) {
		return "", errors.New("session id and workspace_root are required")
	}
	p := st.sessionFilePath(s.WorkspaceRoot, s.ID)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')
	stagePath := fmt.Sprintf("%s.rebind-%d-%d.tmp", p, os.Getpid(), sessionStageSeq.Add(1))
	f, err := os.OpenFile(stagePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(stagePath)
		return "", err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(stagePath)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(stagePath)
		return "", err
	}
	if err := os.Chmod(stagePath, 0o600); err != nil {
		_ = os.Remove(stagePath)
		return "", err
	}
	return stagePath, nil
}

// RemoveStaging deletes an isolated staging file created by SaveStaging,
// ignoring missing files.
func (st *SessionStore) RemoveStaging(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	if err := removeSessionFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = err
	}
}

// loadSessionFileWithCoord reads path inside its canonical sessionFileCoord
// critical section so content, accepted receipts, and (commitSeq, deleteSeq)
// provenance are observed atomically.
func loadSessionFileWithCoord(path string) (*Session, error) {
	canonKey := sessionFileCoordKey(path)
	coord := sessionFileCoordFor(path)
	if coord != nil {
		coord.mu.Lock()
		defer coord.mu.Unlock()
	}
	data, err := readSessionFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && coord != nil {
			coord.setAcceptedDeliveriesLocked(nil)
			coord.lastSyncedInfo = nil
			coord.clearHashLocked(coord.commitSeq)
		}
		return nil, err
	}
	s, err := decodeStoredSession(data)
	if err != nil {
		return nil, err
	}
	if coord != nil {
		if coord.commitSeq == 0 && !coord.hasWrittenHash {
			coord.commitSeq = 1
		}
		coord.setAcceptedDeliveriesLocked(s.AcceptedDeliveryIDs)
		coord.setPolicyFromSessionLocked(s, coord.commitSeq, coord.deleteSeq)
		coord.lastSyncedInfo, _ = statSessionFile(path)
		coord.recordHashLocked(data, coord.commitSeq)
		s.hasLoadedCoord = true
		s.loadedCoordPath = canonKey
		s.loadedCommitSeq = coord.commitSeq
		s.loadedDeleteSeq = coord.deleteSeq
	}
	return s, nil
}

// Load reads a single persisted session by workspaceRoot and sessionID.
func (st *SessionStore) Load(workspaceRoot, sessionID string) (*Session, error) {
	if st == nil {
		return nil, os.ErrNotExist
	}
	p := st.sessionFilePath(workspaceRoot, sessionID)
	s, err := loadSessionFileWithCoord(p)
	if err == nil && s != nil {
		st.registerSessionCoord(s.ID, sessionFileCoordFor(p))
		return s, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		if alternate, altPath := st.aliasSession(workspaceRoot, sessionID, p); alternate != nil {
			st.registerSessionCoord(alternate.ID, sessionFileCoordFor(altPath))
			return alternate, nil
		}
	}
	return s, err
}

func decodeStoredSession(data []byte) (*Session, error) {
	// Older versions also wrote 200K for long-context Claude models when
	// the CLI omitted its capacity. Keep that number until the next usage
	// event, but don't mistake it for a confirmed limit. Newly saved sessions
	// always include the flag, even for a confirmed 200K window.
	var stored struct {
		Session
		Estimated *bool `json:"window_estimated"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, err
	}
	s := &stored.Session
	if stored.Estimated != nil {
		s.WindowEstimated = *stored.Estimated
	} else if s.BackendKind == BackendClaudeCLI && s.ContextWindow == 200_000 && nativeClaudeMillion(strings.ToLower(s.Model)) {
		s.WindowEstimated = true
	}
	return s, nil
}

// Historical sessions were keyed by the user's spelling of the workspace. Look
// up the exact session ID and physical workspace when an old path no longer matches.
func (st *SessionStore) aliasSession(workspaceRoot, sessionID, preferredPath string) (*Session, string) {
	root := canonicalSchedulePath(workspaceRoot)
	dirs, _ := os.ReadDir(st.baseDir)
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		path := filepath.Join(st.baseDir, dir.Name(), filepath.Base(preferredPath))
		if path == preferredPath {
			continue
		}
		if _, statErr := statSessionFile(path); statErr != nil {
			continue
		}
		if s, err := loadSessionFileWithCoord(path); err == nil && s != nil && s.ID == sessionID && canonicalSchedulePath(s.WorkspaceRoot) == root {
			return s, path
		}
	}
	return nil, ""
}

// loadByID locates a persisted session by exact sessionID across workspace
// buckets (used to enforce persisted delivery idempotency after restart even
// before a session is explicitly loaded into Manager memory).
func (st *SessionStore) loadByID(sessionID string) *Session {
	if st == nil {
		return nil
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil
	}
	safeName := strings.ReplaceAll(filepath.Base(sid), "..", "_") + ".json"
	dirs, err := os.ReadDir(st.baseDir)
	if err != nil {
		return nil
	}
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		path := filepath.Join(st.baseDir, dir.Name(), safeName)
		if _, statErr := statSessionFile(path); statErr != nil {
			continue
		}
		if s, err := loadSessionFileWithCoord(path); err == nil && s != nil && s.ID == sid {
			st.registerSessionCoord(s.ID, sessionFileCoordFor(path))
			return s
		}
	}
	return nil
}

// Delete removes a persisted session file from disk.
func (st *SessionStore) Delete(workspaceRoot, sessionID string) error {
	return st.DeleteWithCommitGate(workspaceRoot, sessionID, nil)
}

// DeleteWithCommitGate serializes removal of a persisted session file under
// coord.mu (NEVER acquiring st.saveMu so Delete cannot deadlock with a paused
// Save) and an optional commit gate closure.
func (st *SessionStore) DeleteWithCommitGate(workspaceRoot, sessionID string, gate func(commit func() error) error) error {
	if gate == nil {
		return st.deleteWithCoordCommitGate(workspaceRoot, sessionID, true, nil)
	}
	return st.deleteWithCoordCommitGate(workspaceRoot, sessionID, true, func(_, _ uint64, commit func() (uint64, error)) error {
		return gate(func() error {
			_, err := commit()
			return err
		})
	})
}

func (st *SessionStore) deleteWithCommitGateSeq(workspaceRoot, sessionID string, gate func(currentFileSeq uint64, commit func() (uint64, error)) error) error {
	if gate == nil {
		return st.deleteWithCoordCommitGate(workspaceRoot, sessionID, true, nil)
	}
	return st.deleteWithCoordCommitGate(workspaceRoot, sessionID, true, func(curCommitSeq, _ uint64, commit func() (uint64, error)) error {
		return gate(curCommitSeq, commit)
	})
}

func (st *SessionStore) deleteWithCoordCommitGate(
	workspaceRoot, sessionID string,
	bumpDeleteSeq bool,
	gate func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, error)) error,
) error {
	return st.deleteWithCoordCommitGateInternal(workspaceRoot, sessionID, bumpDeleteSeq, nil, gate)
}

// deleteDraftPreservingPolicyWithCoordCommitGate deletes a 0-message draft
// session file from disk without bumping coord.deleteSeq while preserving the
// authoritative SessionPolicyState (e.g. ForceReadOnly/Mode/Approval set by
// another window) at the newly incremented coord.commitSeq so
// LatestEffectivePolicy across all windows continues to enforce it.
func (st *SessionStore) deleteDraftPreservingPolicyWithCoordCommitGate(
	workspaceRoot, sessionID string,
	policySession *Session,
	gate func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, error)) error,
) error {
	return st.deleteWithCoordCommitGateInternal(workspaceRoot, sessionID, false, policySession, gate)
}

func (st *SessionStore) deleteWithCoordCommitGateInternal(
	workspaceRoot, sessionID string,
	bumpDeleteSeq bool,
	preservePolicy *Session,
	gate func(curCommitSeq, curDeleteSeq uint64, commit func() (uint64, error)) error,
) error {
	if st == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	p := st.sessionFilePath(workspaceRoot, sessionID)
	coord := sessionFileCoordFor(p)
	st.registerSessionCoord(sessionID, coord)

	var notExist bool
	runPrimary := func() error {
		if coord != nil {
			coord.mu.Lock()
			defer coord.mu.Unlock()
		}
		var curCommit, curDel uint64
		if coord != nil {
			curCommit = coord.commitSeq
			curDel = coord.deleteSeq
		} else {
			st.fileSeqMu.Lock()
			curCommit = st.fileSeq[p]
			st.fileSeqMu.Unlock()
		}
		commit := func() (uint64, error) {
			err := removeSessionFile(p)
			if errors.Is(err, os.ErrNotExist) {
				notExist = true
				if bumpDeleteSeq {
					if coord != nil {
						coord.deleteSeq++
						coord.commitSeq++
						coord.markDeletedLocked(coord.commitSeq, coord.deleteSeq)
						coord.setAcceptedDeliveriesLocked(nil)
						coord.lastSyncedInfo = nil
						coord.clearHashLocked(coord.commitSeq)
						return coord.commitSeq, nil
					}
					st.fileSeqMu.Lock()
					if st.fileSeq == nil {
						st.fileSeq = make(map[string]uint64)
					}
					st.fileSeq[p]++
					seq := st.fileSeq[p]
					st.fileSeqMu.Unlock()
					return seq, nil
				}
				if coord != nil && preservePolicy != nil && !coord.policy.Deleted && !coord.policy.Initialized {
					coord.setPolicyFromSessionLocked(preservePolicy, coord.commitSeq, coord.deleteSeq)
				}
				return curCommit, nil
			}
			if err != nil {
				return 0, err
			}
			if coord != nil {
				if bumpDeleteSeq {
					coord.deleteSeq++
				}
				coord.commitSeq++
				if bumpDeleteSeq {
					coord.markDeletedLocked(coord.commitSeq, coord.deleteSeq)
				} else if preservePolicy != nil {
					coord.setPolicyFromSessionLocked(preservePolicy, coord.commitSeq, coord.deleteSeq)
				} else if coord.policy.Initialized && !coord.policy.Deleted {
					coord.policy.CommitSeq = coord.commitSeq
				}
				coord.setAcceptedDeliveriesLocked(nil)
				coord.lastSyncedInfo = nil
				coord.clearHashLocked(coord.commitSeq)
				return coord.commitSeq, nil
			}
			st.fileSeqMu.Lock()
			if st.fileSeq == nil {
				st.fileSeq = make(map[string]uint64)
			}
			st.fileSeq[p]++
			seq := st.fileSeq[p]
			st.fileSeqMu.Unlock()
			return seq, nil
		}
		if gate != nil {
			return gate(curCommit, curDel, commit)
		}
		_, err := commit()
		return err
	}
	if err := runPrimary(); err != nil || !notExist {
		return err
	}
	_, alias := st.aliasSession(workspaceRoot, sessionID, p)
	if alias == "" {
		return nil
	}
	aliasCoord := sessionFileCoordFor(alias)
	st.registerSessionCoord(sessionID, aliasCoord)
	if aliasCoord != nil {
		aliasCoord.mu.Lock()
		defer aliasCoord.mu.Unlock()
	}
	var aliasCurCommit, aliasCurDel uint64
	if aliasCoord != nil {
		aliasCurCommit = aliasCoord.commitSeq
		aliasCurDel = aliasCoord.deleteSeq
	} else {
		st.fileSeqMu.Lock()
		aliasCurCommit = st.fileSeq[p]
		st.fileSeqMu.Unlock()
	}
	aliasCommit := func() (uint64, error) {
		if rmErr := removeSessionFile(alias); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return 0, rmErr
		}
		if aliasCoord != nil {
			if bumpDeleteSeq {
				aliasCoord.deleteSeq++
			}
			aliasCoord.commitSeq++
			if bumpDeleteSeq {
				aliasCoord.markDeletedLocked(aliasCoord.commitSeq, aliasCoord.deleteSeq)
			} else if preservePolicy != nil {
				aliasCoord.setPolicyFromSessionLocked(preservePolicy, aliasCoord.commitSeq, aliasCoord.deleteSeq)
			} else if aliasCoord.policy.Initialized && !aliasCoord.policy.Deleted {
				aliasCoord.policy.CommitSeq = aliasCoord.commitSeq
			}
			aliasCoord.setAcceptedDeliveriesLocked(nil)
			aliasCoord.lastSyncedInfo = nil
			aliasCoord.clearHashLocked(aliasCoord.commitSeq)
			return aliasCoord.commitSeq, nil
		}
		st.fileSeqMu.Lock()
		if st.fileSeq == nil {
			st.fileSeq = make(map[string]uint64)
		}
		st.fileSeq[p]++
		seq := st.fileSeq[p]
		st.fileSeqMu.Unlock()
		return seq, nil
	}
	if gate != nil {
		return gate(aliasCurCommit, aliasCurDel, aliasCommit)
	}
	_, err := aliasCommit()
	return err
}

// deletePrimaryDirect removes only the primary session file path without
// scanning alias directories or acquiring st.saveMu. Callers (such as
// Manager.DeleteSession) serialize it atomically with in-memory session
// invalidation under coord.mu -> Manager.mu.
func (st *SessionStore) deletePrimaryDirect(workspaceRoot, sessionID string) (err error, notExist bool) {
	if st == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(sessionID) == "" {
		return nil, false
	}
	p := st.sessionFilePath(workspaceRoot, sessionID)
	err = removeSessionFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true
	}
	return err, false
}

func (st *SessionStore) findAliasPath(workspaceRoot, sessionID string) string {
	if st == nil || isEmptyFSPath(workspaceRoot) || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	p := st.sessionFilePath(workspaceRoot, sessionID)
	_, alias := st.aliasSession(workspaceRoot, sessionID, p)
	return alias
}

// List returns session summaries sorted by Pinned (true first) then UpdatedAt descending.
// When workspaceRoot is non-empty, only sessions for that workspace are returned;
// when workspaceRoot is empty, sessions across ALL workspaces are returned.
// Optional query performs case-insensitive substring matching on title, preview, or scope root.
// Conversations of document comments aren't listed.
func (st *SessionStore) List(workspaceRoot, query string) []SessionSummary {
	return st.list(workspaceRoot, query, false)
}

// ListAll includes the conversations of document comments.
func (st *SessionStore) ListAll(workspaceRoot string) []SessionSummary {
	return st.list(workspaceRoot, "", true)
}

func (st *SessionStore) list(workspaceRoot, query string, comments bool) []SessionSummary {
	var dirs []string
	if !isEmptyFSPath(workspaceRoot) {
		dirs = []string{filepath.Join(st.baseDir, workspaceHash(workspaceRoot))}
	} else {
		entries, err := os.ReadDir(st.baseDir)
		if err != nil {
			return nil
		}
		for _, ent := range entries {
			if ent.IsDir() {
				dirs = append(dirs, filepath.Join(st.baseDir, ent.Name()))
			}
		}
	}

	q := strings.ToLower(strings.TrimSpace(query))
	var out []SessionSummary
	for _, dir := range dirs {
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			data, err := readSessionFile(filepath.Join(dir, f.Name()))
			if err != nil {
				continue
			}
			var s Session
			if json.Unmarshal(data, &s) != nil || s.IsDraft() || s.Origin == OriginDocComment && !comments {
				continue
			}
			sum := s.Summary()
			if q != "" {
				hay := strings.ToLower(sum.Title + " " + sum.PreviewText + " " + sum.ScopeRoot + " " + sum.WorkspaceName)
				if !strings.Contains(hay, q) {
					continue
				}
			}
			out = append(out, sum)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Pinned != out[j].Pinned {
			return out[i].Pinned
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}
