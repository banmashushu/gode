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

	"gode/internal/config"
)

// Session represents one persisted AI conversation scoped to a workspace root
// (stored under ~/.config/gode/ai_sessions/<wsHash>/<id>.json).
type Session struct {
	ID               string         `json:"id"`
	WorkspaceRoot    string         `json:"workspace_root"`
	Title            string         `json:"title"`
	Pinned           bool           `json:"pinned,omitempty"`
	ScopeRoot        string         `json:"scope_root,omitempty"`
	FollowActiveFile bool           `json:"follow_active_file,omitempty"`
	BackendID        string         `json:"backend_id,omitempty"`
	BackendKind      BackendKind    `json:"backend_kind,omitempty"`
	Model            string         `json:"model,omitempty"`
	Effort           string         `json:"effort,omitempty"`
	ServiceTier      string         `json:"service_tier,omitempty"`
	Mode             AgentMode      `json:"mode,omitempty"`
	Approval         ApprovalPolicy `json:"approval,omitempty"`
	CLISessionID     string         `json:"cli_session_id,omitempty"`
	ImportedFrom     string         `json:"imported_from,omitempty"` // "claude", "codex", etc. when imported from local CLI history
	ExternalID       string         `json:"external_id,omitempty"`   // original external session UUID for idempotent re-import
	InputTokens      int            `json:"input_tokens,omitempty"`
	OutputTokens     int            `json:"output_tokens,omitempty"`
	ContextUsed      int            `json:"context_used,omitempty"`
	ContextWindow    int            `json:"context_window,omitempty"`
	WindowEstimated  bool           `json:"window_estimated"`
	CostUSD          float64        `json:"cost_usd,omitempty"`
	PlanSteps        []PlanStep     `json:"plan_steps,omitempty"`
	PlanIntro        string         `json:"plan_intro,omitempty"`
	CreatedAt        time.Time      `json:"created_at"`
	UpdatedAt        time.Time      `json:"updated_at"`
	Messages         []Message      `json:"messages"`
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
	return &Session{
		ID:            NewSessionID(),
		WorkspaceRoot: filepath.Clean(workspaceRoot),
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
	cp.Pinned = false
	cp.CreatedAt = now
	cp.UpdatedAt = now
	cp.PlanSteps = nil
	cp.PlanIntro = ""
	cp.Messages = cp.Messages[: messageIndex+1 : messageIndex+1]
	if messageIndex >= 0 {
		cp.PlanSteps = slices.Clone(cp.Messages[messageIndex].PlanSteps)
		cp.PlanIntro = cp.Messages[messageIndex].PlanIntro
	}
	return &cp
}

// SessionStore manages persisted AI conversations on disk.
type SessionStore struct {
	baseDir string
	saveMu  sync.Mutex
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
	return os.Rename(tmp, path)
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

func workspaceHash(rootDir string) string {
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		abs = rootDir
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return hex.EncodeToString(sum[:8])
}

func (st *SessionStore) sessionFilePath(workspaceRoot, sessionID string) string {
	safeID := strings.ReplaceAll(filepath.Base(strings.TrimSpace(sessionID)), "..", "_")
	return filepath.Join(st.baseDir, workspaceHash(workspaceRoot), safeID+".json")
}

// Save atomically persists s to disk. Draft sessions with zero messages are ignored.
func (st *SessionStore) Save(s *Session) error {
	if s == nil || s.IsDraft() {
		return nil
	}
	if strings.TrimSpace(s.ID) == "" || strings.TrimSpace(s.WorkspaceRoot) == "" {
		return errors.New("session id and workspace_root are required")
	}
	st.saveMu.Lock()
	defer st.saveMu.Unlock()
	p := st.sessionFilePath(s.WorkspaceRoot, s.ID)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmpFile, err := os.CreateTemp(dir, ".sess-*.tmp")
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
	if err := replaceSessionFile(tmpPath, p); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// Load reads a single persisted session by workspaceRoot and sessionID.
func (st *SessionStore) Load(workspaceRoot, sessionID string) (*Session, error) {
	p := st.sessionFilePath(workspaceRoot, sessionID)
	data, err := readSessionFile(p)
	if errors.Is(err, os.ErrNotExist) {
		if alternate, _ := st.aliasSession(workspaceRoot, sessionID, p); alternate != nil {
			return alternate, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return decodeStoredSession(data)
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
		raw, err := readSessionFile(path)
		if err != nil {
			continue
		}
		if s, err := decodeStoredSession(raw); err == nil && s.ID == sessionID && canonicalSchedulePath(s.WorkspaceRoot) == root {
			return s, path
		}
	}
	return nil, ""
}

// Delete removes a persisted session file from disk.
func (st *SessionStore) Delete(workspaceRoot, sessionID string) error {
	p := st.sessionFilePath(workspaceRoot, sessionID)
	err := removeSessionFile(p)
	if errors.Is(err, os.ErrNotExist) {
		if _, alias := st.aliasSession(workspaceRoot, sessionID, p); alias != "" {
			return removeSessionFile(alias)
		}
		return nil
	}
	return err
}

// List returns session summaries sorted by Pinned (true first) then UpdatedAt descending.
// When workspaceRoot is non-empty, only sessions for that workspace are returned;
// when workspaceRoot is empty, sessions across ALL workspaces are returned.
// Optional query performs case-insensitive substring matching on title, preview, or scope root.
func (st *SessionStore) List(workspaceRoot, query string) []SessionSummary {
	var dirs []string
	if strings.TrimSpace(workspaceRoot) != "" {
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
			if json.Unmarshal(data, &s) != nil || s.IsDraft() {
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
