package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	ExternalSourceClaude = "claude"
	ExternalSourceCodex  = "codex"

	defaultMaxHistoryFilesPerSource = 250
	maxHistoryLineBytes             = 4 * 1024 * 1024 // skip >4MB lines (e.g. embedded images)
)

// ExternalSession summarizes one historical conversation discovered in local
// Claude Code (`~/.claude/projects/*/*.jsonl`) or Codex CLI (`~/.codex/sessions/`).
type ExternalSession struct {
	Source                string    `json:"source"` // "claude" or "codex"
	ExternalID            string    `json:"external_id"`
	Title                 string    `json:"title"`
	PreviewText           string    `json:"preview_text,omitempty"`
	WorkspaceRoot         string    `json:"workspace_root"`
	WorkspaceName         string    `json:"workspace_name"`
	Model                 string    `json:"model,omitempty"`
	FilePath              string    `json:"file_path"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
	TurnCount             int       `json:"turn_count"`
	MatchesCurrentProject bool      `json:"matches_current_project"`
	AlreadyImported       bool      `json:"already_imported"`
	ImportedSessionID     string    `json:"imported_session_id,omitempty"`
}

// ScanHistoryOptions controls local CLI history discovery.
type ScanHistoryOptions struct {
	ClaudeProjectsDir string           // override ~/.claude/projects (for tests)
	CodexHomeDir      string           // override ~/.codex (for tests)
	SkipClaude        bool             // skip scanning Claude projects dir
	SkipCodex         bool             // skip scanning Codex sessions dir
	WorkspaceRoots    []string         // active project roots to flag MatchesCurrentProject
	ExistingSessions  []SessionSummary // already-persisted Gode sessions to mark AlreadyImported
	MaxFilesPerSource int              // cap newest files scanned per source (default 250)
}

// ProjectHistoryGroup groups external sessions by their project directory
// for the "全部项目（按项目分组）" view in the Import History modal.
type ProjectHistoryGroup struct {
	WorkspaceRoot   string
	WorkspaceName   string
	MatchesCurrent  bool
	Sessions        []ExternalSession
	UnimportedCount int
}

// GroupExternalSessionsByProject groups sessions by normalized WorkspaceRoot,
// placing matching current-project groups first and sorting others by most recent activity.
func GroupExternalSessionsByProject(sessions []ExternalSession) []ProjectHistoryGroup {
	byRoot := make(map[string]*ProjectHistoryGroup)
	var order []string
	for _, s := range sessions {
		key := filepath.Clean(strings.TrimSpace(s.WorkspaceRoot))
		if key == "" || key == "." {
			key = "(未知项目)"
		}
		grp, ok := byRoot[key]
		if !ok {
			name := s.WorkspaceName
			if name == "" {
				name = filepath.Base(key)
			}
			grp = &ProjectHistoryGroup{
				WorkspaceRoot:  key,
				WorkspaceName:  name,
				MatchesCurrent: s.MatchesCurrentProject,
			}
			byRoot[key] = grp
			order = append(order, key)
		}
		if s.MatchesCurrentProject {
			grp.MatchesCurrent = true
		}
		if !s.AlreadyImported {
			grp.UnimportedCount++
		}
		grp.Sessions = append(grp.Sessions, s)
	}

	out := make([]ProjectHistoryGroup, 0, len(order))
	for _, k := range order {
		out = append(out, *byRoot[k])
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MatchesCurrent != out[j].MatchesCurrent {
			return out[i].MatchesCurrent
		}
		var ti, tj time.Time
		if len(out[i].Sessions) > 0 {
			ti = out[i].Sessions[0].UpdatedAt
		}
		if len(out[j].Sessions) > 0 {
			tj = out[j].Sessions[0].UpdatedAt
		}
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return out[i].WorkspaceName < out[j].WorkspaceName
	})
	return out
}

// MatchProjectPaths reports whether sessionCwd belongs to any of workspaceRoots
// (exact match, subdirectory, symlink-equivalent path, or git worktree of a root).
func MatchProjectPaths(sessionCwd string, workspaceRoots []string) bool {
	sessionCwd = strings.TrimSpace(sessionCwd)
	if sessionCwd == "" || len(workspaceRoots) == 0 {
		return false
	}
	normSession := normalizeProjectPath(sessionCwd)
	wtParent := resolveGitWorktreeParent(normSession)

	for _, root := range workspaceRoots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		normRoot := normalizeProjectPath(root)
		if pathMatchesRoot(normSession, normRoot) {
			return true
		}
		if wtParent != "" && pathMatchesRoot(wtParent, normRoot) {
			return true
		}
	}
	return false
}

func normalizeProjectPath(p string) string {
	p = filepath.Clean(strings.TrimSpace(p))
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if rp, err := filepath.EvalSymlinks(p); err == nil {
		p = rp
	}
	return filepath.Clean(p)
}

func pathMatchesRoot(candidate, root string) bool {
	if candidate == "" || root == "" {
		return false
	}
	if candidate == root {
		return true
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(candidate, prefix)
}

// resolveGitWorktreeParent inspects `<dir>/.git` when it is a worktree pointer
// file (`gitdir: /path/to/main/.git/worktrees/<name>`) and returns `/path/to/main`.
func resolveGitWorktreeParent(dir string) string {
	dotGit := filepath.Join(dir, ".git")
	info, err := os.Stat(dotGit)
	if err != nil || info.IsDir() || info.Size() > 4096 {
		return ""
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	const prefix = "gitdir:"
	if !strings.HasPrefix(strings.ToLower(line), prefix) {
		return ""
	}
	gitDir := strings.TrimSpace(line[len(prefix):])
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	gitDir = normalizeProjectPath(gitDir)
	// Expected layout: <mainRepo>/.git/worktrees/<name>
	marker := string(filepath.Separator) + ".git" + string(filepath.Separator) + "worktrees" + string(filepath.Separator)
	if idx := strings.Index(gitDir, marker); idx > 0 {
		return normalizeProjectPath(gitDir[:idx])
	}
	return ""
}

// ScanExternalSessions discovers historical conversations from local Claude Code
// and Codex CLI stores, tags project matches and already-imported sessions,
// and returns results sorted by UpdatedAt descending.
func ScanExternalSessions(ctx context.Context, opts ScanHistoryOptions) []ExternalSession {
	if ctx == nil {
		ctx = context.Background()
	}
	maxFiles := opts.MaxFilesPerSource
	if maxFiles <= 0 {
		maxFiles = defaultMaxHistoryFilesPerSource
	}

	home, _ := os.UserHomeDir()
	claudeDir := strings.TrimSpace(opts.ClaudeProjectsDir)
	if claudeDir == "" && !opts.SkipClaude && home != "" {
		claudeDir = filepath.Join(home, ".claude", "projects")
	}
	codexDir := strings.TrimSpace(opts.CodexHomeDir)
	if codexDir == "" && !opts.SkipCodex {
		if env := strings.TrimSpace(os.Getenv("CODEX_HOME")); env != "" {
			codexDir = env
		} else if home != "" {
			codexDir = filepath.Join(home, ".codex")
		}
	}

	importedByKey := make(map[string]string, len(opts.ExistingSessions))
	importedClaudeBySID := make(map[string]string, len(opts.ExistingSessions))
	comments := make(map[string]bool) // conversations that answer document comments
	for _, s := range opts.ExistingSessions {
		if s.Origin == OriginDocComment {
			comments[s.CLISessionID] = s.CLISessionID != ""
			continue
		}
		if s.ImportedFrom != "" && s.ExternalID != "" {
			importedByKey[s.ImportedFrom+":"+s.ExternalID] = s.ID
		}
		if s.CLISessionID != "" {
			importedClaudeBySID[s.CLISessionID] = s.ID
		}
	}

	var out []ExternalSession
	if claudeDir != "" && !opts.SkipClaude {
		out = append(out, scanClaudeExternalSessions(ctx, claudeDir, maxFiles)...)
	}
	if codexDir != "" && !opts.SkipCodex {
		out = append(out, scanCodexExternalSessions(ctx, codexDir, maxFiles)...)
	}

	out = slices.DeleteFunc(out, func(s ExternalSession) bool { return comments[s.ExternalID] })
	for i := range out {
		s := &out[i]
		if s.WorkspaceRoot != "" {
			s.WorkspaceRoot = filepath.Clean(s.WorkspaceRoot)
			s.WorkspaceName = filepath.Base(s.WorkspaceRoot)
		}
		s.MatchesCurrentProject = MatchProjectPaths(s.WorkspaceRoot, opts.WorkspaceRoots)
		if id, ok := importedByKey[s.Source+":"+s.ExternalID]; ok {
			s.AlreadyImported = true
			s.ImportedSessionID = id
		} else if s.Source == ExternalSourceClaude {
			if id, ok := importedClaudeBySID[s.ExternalID]; ok {
				s.AlreadyImported = true
				s.ImportedSessionID = id
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ExternalID < out[j].ExternalID
	})
	return out
}

type datedFile struct {
	path  string
	mtime time.Time
}

func scanClaudeExternalSessions(ctx context.Context, projectsDir string, maxFiles int) []ExternalSession {
	dirs, err := os.ReadDir(projectsDir)
	if err != nil {
		return nil
	}
	var files []datedFile
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		sub := filepath.Join(projectsDir, d.Name())
		entries, err := os.ReadDir(sub)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".jsonl") {
				continue
			}
			stem := strings.TrimSuffix(ent.Name(), ".jsonl")
			// Skip Claude subagent files (`agent-*.jsonl`) and non-UUID scratch files.
			if !isUUIDLike(stem) {
				continue
			}
			info, err := ent.Info()
			if err != nil || info.Size() == 0 {
				continue
			}
			files = append(files, datedFile{
				path:  filepath.Join(sub, ent.Name()),
				mtime: info.ModTime(),
			})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mtime.After(files[j].mtime) })
	if len(files) > maxFiles {
		files = files[:maxFiles]
	}

	var out []ExternalSession
	for _, df := range files {
		if ctx.Err() != nil {
			break
		}
		if ext, ok := summarizeClaudeJSONL(df.path, df.mtime); ok {
			out = append(out, ext)
		}
	}
	return out
}

func summarizeClaudeJSONL(path string, mtime time.Time) (ExternalSession, bool) {
	f, err := os.Open(path)
	if err != nil {
		return ExternalSession{}, false
	}
	defer f.Close()

	stem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	ext := ExternalSession{
		Source:     ExternalSourceClaude,
		ExternalID: stem,
		FilePath:   path,
		UpdatedAt:  mtime,
	}

	br := bufio.NewReaderSize(f, 32*1024)
	linesScanned := 0
	for {
		line, readErr := readBoundedJSONLLine(br, maxHistoryLineBytes)
		if len(line) > 0 {
			linesScanned++
			var rec struct {
				Type        string `json:"type"`
				SessionID   string `json:"sessionId"`
				Cwd         string `json:"cwd"`
				Timestamp   string `json:"timestamp"`
				IsMeta      bool   `json:"isMeta"`
				IsSidechain bool   `json:"isSidechain"`
				Message     struct {
					Role    string          `json:"role"`
					Model   string          `json:"model"`
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &rec) == nil {
				if rec.SessionID != "" {
					ext.ExternalID = rec.SessionID
				}
				if rec.Cwd != "" && ext.WorkspaceRoot == "" {
					ext.WorkspaceRoot = rec.Cwd
				}
				if ts := parseISOTime(rec.Timestamp); !ts.IsZero() {
					if ext.CreatedAt.IsZero() {
						ext.CreatedAt = ts
					}
					if ts.After(ext.UpdatedAt) {
						ext.UpdatedAt = ts
					}
				}
				if rec.Type == "assistant" && rec.Message.Model != "" && !strings.HasPrefix(rec.Message.Model, "<") {
					ext.Model = rec.Message.Model
				}
				if rec.Type == "user" && !rec.IsMeta && !rec.IsSidechain {
					if txt := extractClaudeUserPromptText(rec.Message.Content); txt != "" {
						ext.TurnCount++
						if ext.Title == "" {
							clean := stripPromptWrappers(txt)
							ext.Title = DeriveTitleFromPrompt(clean)
							ext.PreviewText = truncatePreview(clean, 140)
						}
					}
				}
			}
		}
		if readErr != nil || linesScanned >= 800 {
			break
		}
	}

	if ext.TurnCount == 0 || ext.Title == "" {
		return ExternalSession{}, false
	}
	if ext.CreatedAt.IsZero() {
		ext.CreatedAt = ext.UpdatedAt
	}
	return ext, true
}

func scanCodexExternalSessions(ctx context.Context, codexHome string, maxFiles int) []ExternalSession {
	var files []datedFile
	walkDir := func(root string) {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".jsonl") {
				return nil
			}
			info, err := d.Info()
			if err != nil || info.Size() == 0 {
				return nil
			}
			files = append(files, datedFile{path: p, mtime: info.ModTime()})
			return nil
		})
	}
	walkDir(filepath.Join(codexHome, "sessions"))
	walkDir(filepath.Join(codexHome, "archived_sessions"))

	sort.Slice(files, func(i, j int) bool { return files[i].mtime.After(files[j].mtime) })
	if len(files) > maxFiles {
		files = files[:maxFiles]
	}

	var out []ExternalSession
	seenIDs := make(map[string]bool)
	for _, df := range files {
		if ctx.Err() != nil {
			break
		}
		ext, ok := summarizeCodexJSONL(df.path, df.mtime)
		if !ok || seenIDs[ext.ExternalID] {
			continue
		}
		seenIDs[ext.ExternalID] = true
		out = append(out, ext)
	}
	return out
}

func summarizeCodexJSONL(path string, mtime time.Time) (ExternalSession, bool) {
	f, err := os.Open(path)
	if err != nil {
		return ExternalSession{}, false
	}
	defer f.Close()

	ext := ExternalSession{
		Source:    ExternalSourceCodex,
		FilePath:  path,
		UpdatedAt: mtime,
	}

	br := bufio.NewReaderSize(f, 32*1024)
	linesScanned := 0
	hasEventUserMsg := false
	fallbackUserTurns := 0
	fallbackTitle := ""
	fallbackPreview := ""

	for {
		line, readErr := readBoundedJSONLLine(br, maxHistoryLineBytes)
		if len(line) > 0 {
			linesScanned++
			var rec struct {
				Timestamp string          `json:"timestamp"`
				Type      string          `json:"type"`
				Payload   json.RawMessage `json:"payload"`
			}
			if json.Unmarshal(line, &rec) == nil {
				if ts := parseISOTime(rec.Timestamp); !ts.IsZero() {
					if ext.CreatedAt.IsZero() {
						ext.CreatedAt = ts
					}
					if ts.After(ext.UpdatedAt) {
						ext.UpdatedAt = ts
					}
				}
				switch rec.Type {
				case "session_meta":
					var meta struct {
						ID             string          `json:"id"`
						Cwd            string          `json:"cwd"`
						Timestamp      string          `json:"timestamp"`
						ParentThreadID string          `json:"parent_thread_id"`
						Source         json.RawMessage `json:"source"`
					}
					if json.Unmarshal(rec.Payload, &meta) == nil {
						if isCodexSubagentSource(meta.ParentThreadID, meta.Source) {
							return ExternalSession{}, false
						}
						if meta.ID != "" {
							ext.ExternalID = meta.ID
						}
						if meta.Cwd != "" {
							ext.WorkspaceRoot = meta.Cwd
						}
						if ts := parseISOTime(meta.Timestamp); !ts.IsZero() {
							ext.CreatedAt = ts
						}
					}

				case "turn_context":
					var tc struct {
						Cwd   string `json:"cwd"`
						Model string `json:"model"`
					}
					if json.Unmarshal(rec.Payload, &tc) == nil {
						if tc.Cwd != "" && ext.WorkspaceRoot == "" {
							ext.WorkspaceRoot = tc.Cwd
						}
						if tc.Model != "" {
							if strings.Contains(strings.ToLower(tc.Model), "auto-review") {
								return ExternalSession{}, false
							}
							ext.Model = tc.Model
						}
					}

				case "event_msg":
					var ev struct {
						Type    string `json:"type"`
						Message string `json:"message"`
					}
					if json.Unmarshal(rec.Payload, &ev) == nil && ev.Type == "user_message" {
						txt := cleanCodexUserMessage(ev.Message)
						if txt != "" {
							hasEventUserMsg = true
							ext.TurnCount++
							if ext.Title == "" {
								clean := stripPromptWrappers(txt)
								ext.Title = DeriveTitleFromPrompt(clean)
								ext.PreviewText = truncatePreview(clean, 140)
							}
						}
					}

				case "response_item":
					if !hasEventUserMsg {
						var item struct {
							Type    string `json:"type"`
							Role    string `json:"role"`
							Content []struct {
								Type string `json:"type"`
								Text string `json:"text"`
							} `json:"content"`
						}
						if json.Unmarshal(rec.Payload, &item) == nil && item.Type == "message" && item.Role == "user" {
							for _, c := range item.Content {
								if c.Type == "input_text" || c.Type == "text" {
									if txt := cleanCodexUserMessage(c.Text); txt != "" {
										fallbackUserTurns++
										if fallbackTitle == "" {
											clean := stripPromptWrappers(txt)
											fallbackTitle = DeriveTitleFromPrompt(clean)
											fallbackPreview = truncatePreview(clean, 140)
										}
										break
									}
								}
							}
						}
					}
				}
			}
		}
		if readErr != nil || linesScanned >= 800 {
			break
		}
	}

	if !hasEventUserMsg && fallbackUserTurns > 0 {
		ext.TurnCount = fallbackUserTurns
		ext.Title = fallbackTitle
		ext.PreviewText = fallbackPreview
	}
	if ext.ExternalID == "" {
		ext.ExternalID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	if ext.TurnCount == 0 || ext.Title == "" {
		return ExternalSession{}, false
	}
	if ext.CreatedAt.IsZero() {
		ext.CreatedAt = ext.UpdatedAt
	}
	return ext, true
}

// LoadExternalSession parses the full conversation history from ext.FilePath
// into a ready-to-persist Gode Session.
func LoadExternalSession(ext ExternalSession) (*Session, error) {
	if strings.TrimSpace(ext.FilePath) == "" {
		return nil, errors.New("external session file path is empty")
	}
	switch ext.Source {
	case ExternalSourceClaude:
		return loadClaudeExternalSession(ext)
	case ExternalSourceCodex:
		return loadCodexExternalSession(ext)
	default:
		return nil, fmt.Errorf("不支持的历史来源: %q", ext.Source)
	}
}

func loadClaudeExternalSession(ext ExternalSession) (*Session, error) {
	f, err := os.Open(ext.FilePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	now := time.Now()
	sess := &Session{
		ID:            NewSessionID(),
		WorkspaceRoot: filepath.Clean(ext.WorkspaceRoot),
		Title:         ext.Title,
		BackendID:     "claude_cli",
		BackendKind:   BackendClaudeCLI,
		Model:         ext.Model,
		Mode:          ModeAgent,
		Approval:      ApprovalReview,
		CLISessionID:  ext.ExternalID,
		ImportedFrom:  ExternalSourceClaude,
		ExternalID:    ext.ExternalID,
		CreatedAt:     ext.CreatedAt,
		UpdatedAt:     ext.UpdatedAt,
	}

	toolIndex := make(map[string]*ToolCallBlock)
	br := bufio.NewReaderSize(f, 64*1024)
	msgSeq := 0

	appendOrMergeAssistant := func(blocks []ContentBlock, ts time.Time) {
		if len(blocks) == 0 {
			return
		}
		applyImportedPlan := func(msg *Message, added []ContentBlock) {
			for _, b := range added {
				if b.Type == "tool" && b.Tool != nil && IsPlanToolName(b.Tool.Name) && b.Tool.InputJSON != "" {
					baseSteps, baseIntro := msg.PlanSteps, msg.PlanIntro
					if len(baseSteps) == 0 && len(sess.Messages) > 1 {
						baseSteps, baseIntro = latestHistoryPlan(sess.Messages[:len(sess.Messages)-1])
					}
					if steps, intro, ok := ApplyPlanUpdateJSON(baseSteps, baseIntro, []byte(b.Tool.InputJSON)); ok {
						msg.PlanSteps = steps
						msg.PlanIntro = intro
					}
				}
			}
		}
		if n := len(sess.Messages); n > 0 && sess.Messages[n-1].Role == "assistant" {
			sess.Messages[n-1].Blocks = append(sess.Messages[n-1].Blocks, blocks...)
			applyImportedPlan(&sess.Messages[n-1], blocks)
			for i := range sess.Messages[n-1].Blocks {
				if b := &sess.Messages[n-1].Blocks[i]; b.Type == "tool" && b.Tool != nil && b.Tool.ID != "" {
					toolIndex[b.Tool.ID] = b.Tool
				}
			}
			return
		}
		msgSeq++
		if ts.IsZero() {
			ts = now
		}
		sess.Messages = append(sess.Messages, Message{
			ID:        fmt.Sprintf("imp-a-%d", msgSeq),
			Role:      "assistant",
			Blocks:    blocks,
			Done:      true,
			CreatedAt: ts,
		})
		last := &sess.Messages[len(sess.Messages)-1]
		applyImportedPlan(last, blocks)
		for i := range last.Blocks {
			if b := &last.Blocks[i]; b.Type == "tool" && b.Tool != nil && b.Tool.ID != "" {
				toolIndex[b.Tool.ID] = b.Tool
			}
		}
	}

	for {
		line, readErr := readBoundedJSONLLine(br, maxHistoryLineBytes)
		if len(line) > 0 {
			var rec struct {
				Type        string `json:"type"`
				SessionID   string `json:"sessionId"`
				Cwd         string `json:"cwd"`
				Timestamp   string `json:"timestamp"`
				IsMeta      bool   `json:"isMeta"`
				IsSidechain bool   `json:"isSidechain"`
				Message     struct {
					Role    string          `json:"role"`
					Model   string          `json:"model"`
					Content json.RawMessage `json:"content"`
					Usage   *struct {
						InputTokens              int `json:"input_tokens"`
						OutputTokens             int `json:"output_tokens"`
						CacheReadInputTokens     int `json:"cache_read_input_tokens"`
						CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &rec) == nil {
				if rec.SessionID != "" {
					sess.CLISessionID = rec.SessionID
					sess.ExternalID = rec.SessionID
				}
				if rec.Cwd != "" && sess.WorkspaceRoot == "" {
					sess.WorkspaceRoot = filepath.Clean(rec.Cwd)
				}
				ts := parseISOTime(rec.Timestamp)
				if !ts.IsZero() {
					if sess.CreatedAt.IsZero() {
						sess.CreatedAt = ts
					}
					if ts.After(sess.UpdatedAt) {
						sess.UpdatedAt = ts
					}
				}
				if rec.IsMeta || rec.IsSidechain {
					goto nextLine
				}

				switch rec.Type {
				case "user":
					// First attach any tool_result blocks to prior assistant tool calls.
					var blocks []struct {
						Type      string          `json:"type"`
						ToolUseID string          `json:"tool_use_id"`
						IsError   bool            `json:"is_error"`
						Content   json.RawMessage `json:"content"`
					}
					if json.Unmarshal(rec.Message.Content, &blocks) == nil {
						for _, b := range blocks {
							if b.Type == "tool_result" && b.ToolUseID != "" {
								if tc := toolIndex[b.ToolUseID]; tc != nil {
									tc.Output = truncatePreview(extractToolResultText(b.Content), 1500)
									tc.finish("", b.IsError)
								}
							}
						}
					}
					if txt := extractClaudeUserPromptText(rec.Message.Content); txt != "" {
						msgSeq++
						if ts.IsZero() {
							ts = now
						}
						sess.Messages = append(sess.Messages, Message{
							ID:        fmt.Sprintf("imp-u-%d", msgSeq),
							Role:      "user",
							Text:      txt,
							Done:      true,
							CreatedAt: ts,
						})
						if sess.Title == "" || sess.Title == "新对话" {
							sess.Title = DeriveTitleFromPrompt(txt)
						}
					}

				case "assistant":
					if rec.Message.Model != "" && !strings.HasPrefix(rec.Message.Model, "<") {
						sess.Model = rec.Message.Model
					}
					if rec.Message.Usage != nil {
						sess.InputTokens += rec.Message.Usage.InputTokens
						sess.OutputTokens += rec.Message.Usage.OutputTokens
						stepCtx := rec.Message.Usage.InputTokens + rec.Message.Usage.CacheReadInputTokens + rec.Message.Usage.CacheCreationInputTokens
						if stepCtx > 0 {
							sess.ContextUsed = stepCtx
						}
					}
					var rawBlocks []struct {
						Type     string          `json:"type"`
						Text     string          `json:"text"`
						Thinking string          `json:"thinking"`
						ID       string          `json:"id"`
						Name     string          `json:"name"`
						Input    json.RawMessage `json:"input"`
					}
					if json.Unmarshal(rec.Message.Content, &rawBlocks) == nil {
						var parsed []ContentBlock
						for _, b := range rawBlocks {
							switch b.Type {
							case "thinking":
								if strings.TrimSpace(b.Thinking) != "" {
									parsed = append(parsed, ContentBlock{Type: "thinking", Text: b.Thinking})
								}
							case "text":
								if strings.TrimSpace(b.Text) != "" {
									parsed = append(parsed, ContentBlock{Type: "text", Text: b.Text})
								}
							case "tool_use":
								inputStr := ""
								if len(b.Input) > 0 && string(b.Input) != "null" {
									inputStr = string(b.Input)
								}
								meta := ClassifyTool(b.Name, inputStr)
								parsed = append(parsed, ContentBlock{
									Type: "tool",
									Tool: &ToolCallBlock{
										ID:          b.ID,
										Name:        meta.CanonicalName,
										DisplayVerb: meta.Verb,
										Target:      meta.Target,
										InputJSON:   inputStr,
										ReadOnly:    meta.ReadOnly,
										Running:     false,
										FilePath:    meta.FilePath,
									},
								})
							}
						}
						appendOrMergeAssistant(parsed, ts)
					}
				}
			}
		}
	nextLine:
		if readErr != nil {
			break
		}
	}

	if len(sess.Messages) == 0 {
		return nil, errors.New("该 Claude 历史对话不包含有效消息")
	}
	if sess.ContextUsed > 0 && sess.ContextWindow <= 0 {
		sess.ContextWindow = EstimateContextWindow(sess.Model)
		sess.WindowEstimated = true
	}
	if sess.Title == "" {
		sess.Title = "导入的 Claude 对话"
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = sess.CreatedAt
	}
	return sess, nil
}

func loadCodexExternalSession(ext ExternalSession) (*Session, error) {
	f, err := os.Open(ext.FilePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	now := time.Now()
	sess := &Session{
		ID:            NewSessionID(),
		WorkspaceRoot: filepath.Clean(ext.WorkspaceRoot),
		Title:         ext.Title,
		BackendID:     "acp:codex-acp",
		BackendKind:   BackendACP,
		Model:         ext.Model,
		Mode:          ModeAgent,
		Approval:      ApprovalReview,
		CLISessionID:  ext.ExternalID, // enables native session/load on Codex (ACP); falls back to <prior_conversation> on other backends
		ImportedFrom:  ExternalSourceCodex,
		ExternalID:    ext.ExternalID,
		CreatedAt:     ext.CreatedAt,
		UpdatedAt:     ext.UpdatedAt,
	}

	toolIndex := make(map[string]*ToolCallBlock)
	br := bufio.NewReaderSize(f, 64*1024)
	msgSeq := 0
	seenEventUser := false

	appendAssistantBlock := func(blk ContentBlock, ts time.Time) {
		if n := len(sess.Messages); n > 0 && sess.Messages[n-1].Role == "assistant" {
			sess.Messages[n-1].Blocks = append(sess.Messages[n-1].Blocks, blk)
			if blk.Type == "tool" && blk.Tool != nil && blk.Tool.ID != "" {
				toolIndex[blk.Tool.ID] = blk.Tool
			}
			return
		}
		msgSeq++
		if ts.IsZero() {
			ts = now
		}
		sess.Messages = append(sess.Messages, Message{
			ID:        fmt.Sprintf("imp-a-%d", msgSeq),
			Role:      "assistant",
			Blocks:    []ContentBlock{blk},
			Done:      true,
			CreatedAt: ts,
		})
		if blk.Type == "tool" && blk.Tool != nil && blk.Tool.ID != "" {
			last := &sess.Messages[len(sess.Messages)-1]
			toolIndex[blk.Tool.ID] = last.Blocks[len(last.Blocks)-1].Tool
		}
	}

	// Track last emitted user/assistant texts to avoid duplicate emission when
	// Codex emits both event_msg and response_item for the same turn.
	lastUserText := ""
	lastAsstText := ""

	for {
		line, readErr := readBoundedJSONLLine(br, maxHistoryLineBytes)
		if len(line) > 0 {
			var rec struct {
				Timestamp string          `json:"timestamp"`
				Type      string          `json:"type"`
				Payload   json.RawMessage `json:"payload"`
			}
			if json.Unmarshal(line, &rec) == nil {
				ts := parseISOTime(rec.Timestamp)
				if !ts.IsZero() {
					if sess.CreatedAt.IsZero() {
						sess.CreatedAt = ts
					}
					if ts.After(sess.UpdatedAt) {
						sess.UpdatedAt = ts
					}
				}
				switch rec.Type {
				case "session_meta":
					var meta struct {
						ID  string `json:"id"`
						Cwd string `json:"cwd"`
					}
					if json.Unmarshal(rec.Payload, &meta) == nil {
						if meta.ID != "" {
							sess.CLISessionID = meta.ID
							sess.ExternalID = meta.ID
						}
						if meta.Cwd != "" && sess.WorkspaceRoot == "" {
							sess.WorkspaceRoot = filepath.Clean(meta.Cwd)
						}
					}

				case "turn_context":
					var tc struct {
						Model string `json:"model"`
						Cwd   string `json:"cwd"`
					}
					if json.Unmarshal(rec.Payload, &tc) == nil {
						if tc.Model != "" {
							sess.Model = tc.Model
						}
						if tc.Cwd != "" && sess.WorkspaceRoot == "" {
							sess.WorkspaceRoot = filepath.Clean(tc.Cwd)
						}
					}

				case "event_msg":
					var ev struct {
						Type    string `json:"type"`
						Message string `json:"message"`
						Text    string `json:"text"`
						Info    *struct {
							ModelContextWindow int `json:"model_context_window"`
							TotalTokenUsage    *struct {
								InputTokens  int `json:"input_tokens"`
								OutputTokens int `json:"output_tokens"`
								TotalTokens  int `json:"total_tokens"`
							} `json:"total_token_usage"`
							LastTokenUsage *struct {
								InputTokens  int `json:"input_tokens"`
								OutputTokens int `json:"output_tokens"`
								TotalTokens  int `json:"total_tokens"`
							} `json:"last_token_usage"`
						} `json:"info"`
					}
					if json.Unmarshal(rec.Payload, &ev) == nil {
						switch ev.Type {
						case "token_count":
							if ev.Info != nil {
								if ev.Info.ModelContextWindow > 0 {
									sess.ContextWindow = ev.Info.ModelContextWindow
								}
								if ev.Info.LastTokenUsage != nil {
									used := ev.Info.LastTokenUsage.InputTokens
									if used <= 0 {
										used = ev.Info.LastTokenUsage.TotalTokens
									}
									if used > 0 {
										sess.ContextUsed = used
									}
								}
								if ev.Info.TotalTokenUsage != nil {
									if ev.Info.TotalTokenUsage.InputTokens > 0 {
										sess.InputTokens = ev.Info.TotalTokenUsage.InputTokens
									}
									if ev.Info.TotalTokenUsage.OutputTokens > 0 {
										sess.OutputTokens = ev.Info.TotalTokenUsage.OutputTokens
									}
								}
							}
						case "user_message":
							if txt := cleanCodexUserMessage(ev.Message); txt != "" && txt != lastUserText {
								seenEventUser = true
								lastUserText = txt
								lastAsstText = ""
								msgSeq++
								if ts.IsZero() {
									ts = now
								}
								sess.Messages = append(sess.Messages, Message{
									ID:        fmt.Sprintf("imp-u-%d", msgSeq),
									Role:      "user",
									Text:      txt,
									Done:      true,
									CreatedAt: ts,
								})
								if sess.Title == "" || sess.Title == "新对话" {
									sess.Title = DeriveTitleFromPrompt(txt)
								}
							}
						case "agent_message":
							txt := strings.TrimSpace(ev.Message)
							if txt == "" {
								txt = strings.TrimSpace(ev.Text)
							}
							if txt != "" && txt != lastAsstText {
								lastAsstText = txt
								appendAssistantBlock(ContentBlock{Type: "text", Text: txt}, ts)
							}
						case "agent_reasoning":
							txt := strings.TrimSpace(ev.Text)
							if txt != "" {
								appendAssistantBlock(ContentBlock{Type: "thinking", Text: txt}, ts)
							}
						}
					}

				case "response_item":
					var item struct {
						Type      string `json:"type"`
						Role      string `json:"role"`
						Name      string `json:"name"`
						CallID    string `json:"call_id"`
						Arguments string `json:"arguments"`
						Input     string `json:"input"`
						Output    string `json:"output"`
						Content   []struct {
							Type string `json:"type"`
							Text string `json:"text"`
						} `json:"content"`
					}
					if json.Unmarshal(rec.Payload, &item) == nil {
						switch item.Type {
						case "message":
							if item.Role == "user" && !seenEventUser {
								for _, c := range item.Content {
									if c.Type == "input_text" || c.Type == "text" {
										if txt := cleanCodexUserMessage(c.Text); txt != "" && txt != lastUserText {
											lastUserText = txt
											lastAsstText = ""
											msgSeq++
											if ts.IsZero() {
												ts = now
											}
											sess.Messages = append(sess.Messages, Message{
												ID:        fmt.Sprintf("imp-u-%d", msgSeq),
												Role:      "user",
												Text:      txt,
												Done:      true,
												CreatedAt: ts,
											})
											if sess.Title == "" || sess.Title == "新对话" {
												sess.Title = DeriveTitleFromPrompt(txt)
											}
										}
									}
								}
							} else if item.Role == "assistant" {
								var parts []string
								for _, c := range item.Content {
									if (c.Type == "output_text" || c.Type == "text") && strings.TrimSpace(c.Text) != "" {
										parts = append(parts, strings.TrimSpace(c.Text))
									}
								}
								if txt := strings.Join(parts, "\n"); txt != "" && txt != lastAsstText {
									lastAsstText = txt
									appendAssistantBlock(ContentBlock{Type: "text", Text: txt}, ts)
								}
							}

						case "function_call", "custom_tool_call":
							argStr := item.Arguments
							if argStr == "" {
								argStr = item.Input
							}
							meta := ClassifyTool(item.Name, argStr)
							appendAssistantBlock(ContentBlock{
								Type: "tool",
								Tool: &ToolCallBlock{
									ID:          item.CallID,
									Name:        meta.CanonicalName,
									DisplayVerb: meta.Verb,
									Target:      meta.Target,
									InputJSON:   argStr,
									ReadOnly:    meta.ReadOnly,
									Running:     false,
									FilePath:    meta.FilePath,
								},
							}, ts)

						case "function_call_output", "custom_tool_call_output":
							if item.CallID != "" {
								if tc := toolIndex[item.CallID]; tc != nil {
									tc.Output = truncatePreview(item.Output, 1500)
									tc.Running = false
								}
							}
						}
					}
				}
			}
		}
		if readErr != nil {
			break
		}
	}

	if len(sess.Messages) == 0 {
		return nil, errors.New("该 Codex 历史对话不包含有效消息")
	}
	if sess.ContextUsed > 0 && sess.ContextWindow <= 0 {
		sess.ContextWindow = EstimateContextWindow(sess.Model)
		sess.WindowEstimated = true
	}
	if sess.Title == "" {
		sess.Title = "导入的 Codex 对话"
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = sess.CreatedAt
	}
	return sess, nil
}

// ImportExternalSession imports one external Claude/Codex conversation into
// targetWorkspace idempotently. If the external session was already imported
// into targetWorkspace, returns the existing session with alreadyExisted=true.
func (m *Manager) ImportExternalSession(ext ExternalSession, targetWorkspace string) (*Session, bool, error) {
	ws := strings.TrimSpace(targetWorkspace)
	if ws == "" {
		ws = strings.TrimSpace(ext.WorkspaceRoot)
	}
	if ws == "" {
		return nil, false, errors.New("无法确定目标工作区目录")
	}
	ws = filepath.Clean(ws)

	// Check existing persisted sessions for idempotency.
	existing := m.store.List(ws, "")
	for _, sum := range existing {
		match := (sum.ImportedFrom == ext.Source && sum.ExternalID == ext.ExternalID) ||
			(ext.Source == ExternalSourceClaude && sum.CLISessionID != "" && sum.CLISessionID == ext.ExternalID)
		if match {
			if loaded, err := m.store.Load(ws, sum.ID); err == nil && loaded != nil {
				m.PutSession(loaded)
				return loaded, true, nil
			}
		}
	}

	sess, err := LoadExternalSession(ext)
	if err != nil {
		return nil, false, err
	}
	sess.WorkspaceRoot = ws

	// Pick the best registered backend for the imported session.
	if ext.Source == ExternalSourceCodex {
		if b := m.Backend("acp:codex-acp"); b != nil {
			sess.BackendID = b.ID()
			sess.BackendKind = b.Kind()
		} else if b := m.Backend("openai"); b != nil {
			sess.BackendID = b.ID()
			sess.BackendKind = b.Kind()
			sess.CLISessionID = ""
			sess.CLISessionEpoch = 0
		} else if b := m.Backend("claude_cli"); b != nil {
			sess.BackendID = b.ID()
			sess.BackendKind = b.Kind()
			sess.CLISessionID = ""
			sess.CLISessionEpoch = 0
		}
	} else if ext.Source == ExternalSourceClaude {
		sess.BackendID = "claude_cli"
		sess.BackendKind = BackendClaudeCLI
	}

	if err := m.store.Save(sess); err != nil {
		return nil, false, err
	}
	m.PutSession(sess)
	m.notify()
	return sess, false, nil
}

// ImportExternalSessionsBatch imports multiple external sessions into targetWorkspace,
// skipping already-imported duplicates cleanly.
func (m *Manager) ImportExternalSessionsBatch(exts []ExternalSession, targetWorkspace string) (imported int, skipped int, last *Session, firstErr error) {
	for _, ext := range exts {
		s, existed, err := m.ImportExternalSession(ext, targetWorkspace)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		last = s
		if existed {
			skipped++
		} else {
			imported++
		}
	}
	return imported, skipped, last, firstErr
}

// --- JSONL Parsing Helpers ---

func readBoundedJSONLLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	oversized := false
	for {
		chunk, isPrefix, err := br.ReadLine()
		if len(chunk) > 0 && !oversized {
			if buf.Len()+len(chunk) > maxBytes {
				oversized = true
				buf.Reset()
			} else {
				buf.Write(chunk)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) && buf.Len() > 0 && !oversized {
				return bytes.TrimSpace(buf.Bytes()), nil
			}
			if oversized {
				return nil, err
			}
			return bytes.TrimSpace(buf.Bytes()), err
		}
		if !isPrefix {
			if oversized {
				return nil, nil
			}
			return bytes.TrimSpace(buf.Bytes()), nil
		}
	}
}

func extractClaudeUserPromptText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return cleanClaudeUserText(s)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" {
				if t := cleanClaudeUserText(b.Text); t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	}
	return ""
}

func cleanClaudeUserText(s string) string {
	s = stripGodeInstructions(s)
	if s == "" {
		return ""
	}
	// Skip internal Claude Code XML wrappers that are not real user prompts.
	for _, prefix := range []string{
		"<local-command-caveat>",
		"<command-name>",
		"<local-command-stdout>",
		"<system-reminder>",
		"<task-notification>",
		"<gode-subagent-recovery>",
	} {
		if strings.HasPrefix(s, prefix) {
			return ""
		}
	}
	return s
}

func cleanCodexUserMessage(s string) string {
	s = stripGodeInstructions(s)
	if s == "" {
		return ""
	}
	for _, prefix := range []string{
		"# AGENTS.md instructions",
		"<permissions instructions>",
		"<environment_context>",
		"<collaboration_mode>",
		"<INSTRUCTIONS>",
		"<turn_aborted>",
	} {
		if strings.HasPrefix(s, prefix) {
			return ""
		}
	}
	return s
}

// Native transcripts store the IDE preamble alongside the user's request.
// Remove only generated instruction blocks before saving or replaying the
// message. Keep attachment text, prior conversation and user-authored XML.
func stripGodeInstructions(s string) string {
	s = strings.TrimSpace(s)
	for strings.HasPrefix(s, "<ide_instructions>\n") {
		header, rest, ok := strings.Cut(s, "\n</ide_instructions>\n\n")
		if !ok || strings.TrimSpace(rest) == "" {
			break
		}
		header = strings.TrimPrefix(header, "<ide_instructions>\n")
		if !strings.HasPrefix(header, "<project_rules>\n") &&
			!strings.Contains(header, "\n<available_skills>\n") &&
			!strings.HasPrefix(header, "You are running embedded inside the Gode native IDE sidebar.") &&
			!strings.HasPrefix(header, "Local date/time for this turn:") {
			break
		}
		s = strings.TrimSpace(rest)
	}
	return s
}

// stripPromptWrappers removes leading IDE / harness XML instruction blocks
// (such as <project_knowledge>...</project_knowledge> or <ide_instructions>...)
// so conversation titles reflect the user's real request.
func stripPromptWrappers(s string) string {
	cur := strings.TrimSpace(s)
	tags := []string{
		"project_knowledge",
		"ide_instructions",
		"gode_context",
		"prior_conversation",
		"system-reminder",
		"user_context",
	}
	for {
		stripped := false
		for _, tag := range tags {
			openTag := "<" + tag
			closeTag := "</" + tag + ">"
			if strings.HasPrefix(cur, openTag) {
				if end := strings.Index(cur, closeTag); end >= 0 {
					cur = strings.TrimSpace(cur[end+len(closeTag):])
					stripped = true
					break
				}
			}
		}
		if !stripped {
			break
		}
	}
	if cur == "" {
		return strings.TrimSpace(s)
	}
	return cur
}

func isCodexSubagentSource(parentThreadID string, rawSource json.RawMessage) bool {
	if strings.TrimSpace(parentThreadID) != "" {
		return true
	}
	if len(rawSource) == 0 {
		return false
	}
	var s string
	if json.Unmarshal(rawSource, &s) == nil {
		low := strings.ToLower(strings.TrimSpace(s))
		return low == "subagent" || strings.Contains(low, "review")
	}
	var obj map[string]any
	if json.Unmarshal(rawSource, &obj) == nil {
		if _, has := obj["subagent"]; has {
			return true
		}
	}
	return false
}

func isUUIDLike(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
				return false
			}
		}
	}
	return true
}

func parseISOTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func truncatePreview(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	runes := []rune(s)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return s
}
