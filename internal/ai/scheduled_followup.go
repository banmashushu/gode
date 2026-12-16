package ai

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	priorConvMaxMessages   = 16
	priorConvMaxPerMessage = 12000
	priorConvMaxTotalBytes = 32000
)

// formatPriorConversation formats recent messages for prompt handoff when no native
// CLI session resume is active, prioritizing the newest turns within a generous budget
// and preserving both the beginning and ending of long messages.
func formatPriorConversation(history []Message) string {
	if len(history) == 0 {
		return ""
	}
	start := 0
	if len(history) > priorConvMaxMessages {
		start = len(history) - priorConvMaxMessages
	}
	window := history[start:]
	lines := make([]string, 0, len(window))
	for _, m := range window {
		txt := m.modelHistoryText(0)
		if txt == "" && strings.TrimSpace(m.Error) != "" {
			txt = "[Error] " + strings.TrimSpace(m.Error)
		}
		if txt == "" {
			continue
		}
		txt = clipHeadTailUTF8(txt, priorConvMaxPerMessage)
		lines = append(lines, fmt.Sprintf("%s: %s\n", strings.ToUpper(m.Role), txt))
	}
	if len(lines) == 0 {
		return ""
	}

	// Keep newest messages intact within total budget.
	kept := make([]string, 0, len(lines))
	remaining := priorConvMaxTotalBytes
	for i := len(lines) - 1; i >= 0 && remaining > 0; i-- {
		line := lines[i]
		if len(line) <= remaining {
			kept = append(kept, line)
			remaining -= len(line)
			continue
		}
		if len(kept) == 0 {
			// Always preserve at least the most recent message, clipped cleanly.
			kept = append(kept, clipHeadTailUTF8(strings.TrimSuffix(line, "\n"), remaining)+"\n")
		}
		break
	}
	var sb strings.Builder
	for i := len(kept) - 1; i >= 0; i-- {
		sb.WriteString(kept[i])
	}
	return sb.String()
}

// clipHeadTailUTF8 keeps both head and tail of s within maxBytes without splitting UTF-8 runes.
func clipHeadTailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const marker = "\n…[truncated]…\n"
	if maxBytes <= len(marker)+32 {
		return trimUTF8Prefix(s, maxBytes) + "…"
	}
	avail := maxBytes - len(marker)
	headBytes := avail * 55 / 100
	tailBytes := avail - headBytes
	head := trimUTF8Prefix(s, headBytes)
	tail := trimUTF8Suffix(s, tailBytes)
	return head + marker + tail
}

func trimUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func trimUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	i := len(s) - maxBytes
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

// ScheduledRunFollowUpOptions supplies interactive workspace fallback defaults when
// turning a historical scheduled run transcript into an interactive follow-up chat.
type ScheduledRunFollowUpOptions struct {
	SourceRoot       string
	WorkspaceRoot    string
	FallbackBackend  string
	FallbackModel    string
	FallbackMode     AgentMode
	FallbackApproval ApprovalPolicy
}

// ContinueScheduledRun clones a historical scheduled run conversation into a new
// persisted interactive chat session bound to opts.WorkspaceRoot so the user can
// ask follow-up questions with full historical context without modifying the
// original archived run transcript.
//
// forkCLI is true when the follow-up session can safely use Claude CLI's native
// `--resume <id> --fork-session` in the same canonical workspace directory;
// otherwise CLISessionID is cleared so backends receive the full <prior_conversation>
// transcript handoff cleanly.
func (m *Manager) ContinueScheduledRun(src Session, run ScheduledRun, opts ScheduledRunFollowUpOptions) (*Session, bool, error) {
	if m == nil {
		return nil, false, errors.New("AI manager unavailable")
	}
	wsRoot := strings.TrimSpace(opts.WorkspaceRoot)
	if wsRoot == "" {
		wsRoot = strings.TrimSpace(src.WorkspaceRoot)
	}
	if wsRoot == "" {
		return nil, false, errors.New("workspace root is empty")
	}
	wsRoot = filepath.Clean(wsRoot)

	cp := cloneSession(&src)
	now := time.Now()
	cp.ID = NewSessionID()
	cp.WorkspaceRoot = wsRoot
	cp.ScopeRoot = ""
	cp.FollowActiveFile = false
	cp.CreatedAt = now
	cp.UpdatedAt = now
	cp.Pinned = false
	for i := range cp.Messages {
		cp.Messages[i].Done = true
		cp.Messages[i].finishTools("interrupted")
	}

	title := strings.TrimSpace(run.TaskName)
	if title == "" {
		title = strings.TrimSpace(src.Title)
	}
	if title == "" && len(cp.Messages) > 0 {
		title = DeriveTitleFromPrompt(cp.Messages[0].PlainText())
	}
	if title == "" {
		title = "Scheduled Run"
	}
	cp.Title = title

	// Pick the best available interactive backend.
	backend := m.resolveFollowUpBackend(src, run, opts.FallbackBackend)
	if backend != nil {
		cp.BackendID = backend.ID()
		cp.BackendKind = backend.Kind()
	} else if opts.FallbackBackend != "" {
		cp.BackendID = opts.FallbackBackend
	}
	if cp.BackendID != src.BackendID {
		// Model IDs rarely transfer across distinct providers; let the target backend default apply.
		cp.Model = strings.TrimSpace(opts.FallbackModel)
	} else if strings.TrimSpace(cp.Model) == "" {
		cp.Model = strings.TrimSpace(opts.FallbackModel)
	}

	// Follow-up chats are interactive, so respect interactive defaults instead of
	// locking the user into a scheduled read-only policy.
	if opts.FallbackMode != "" {
		cp.Mode = opts.FallbackMode
	} else if cp.Mode == "" {
		cp.Mode = ModeAgent
	}
	if opts.FallbackApproval != "" {
		cp.Approval = opts.FallbackApproval
	} else if cp.Approval == "" {
		cp.Approval = ApprovalReview
	}

	// Decide whether native CLI session resume + fork is safe.
	// Claude CLI `--resume` only resolves sessions recorded under the matching cwd.
	sourceRoot := strings.TrimSpace(opts.SourceRoot)
	if sourceRoot == "" {
		if strings.TrimSpace(run.ExecutionRoot) != "" {
			sourceRoot = run.ExecutionRoot
		} else {
			sourceRoot = src.WorkspaceRoot
		}
	}
	forkCLI := false
	sameDir := sameCanonicalWorkspaceDir(sourceRoot, wsRoot) &&
		(strings.TrimSpace(run.ExecutionRoot) == "" || sameCanonicalWorkspaceDir(run.ExecutionRoot, wsRoot))
	if backend != nil && backend.Kind() == BackendClaudeCLI && strings.TrimSpace(src.CLISessionID) != "" && sameDir {
		cp.CLISessionID = strings.TrimSpace(src.CLISessionID)
		forkCLI = true
	} else {
		cp.CLISessionID = ""
	}

	if err := m.store.Save(&cp); err != nil {
		return nil, false, err
	}
	m.PutSession(&cp)
	m.notify()
	return &cp, forkCLI, nil
}

func (m *Manager) resolveFollowUpBackend(src Session, run ScheduledRun, fallbackID string) Backend {
	if id := strings.TrimSpace(src.BackendID); id != "" {
		if b := m.Backend(id); b != nil {
			return b
		}
	}
	switch strings.ToLower(strings.TrimSpace(run.Source)) {
	case ExternalSourceClaude:
		if b := m.Backend("claude_cli"); b != nil {
			return b
		}
	case ExternalSourceCodex:
		if b := m.Backend("acp:codex-acp"); b != nil {
			return b
		}
	}
	if id := strings.TrimSpace(fallbackID); id != "" {
		if b := m.Backend(id); b != nil {
			return b
		}
	}
	for _, id := range []string{"claude_cli", "acp:codex-acp", "openai", "ollama"} {
		if b := m.Backend(id); b != nil {
			return b
		}
	}
	if all := m.Backends(); len(all) > 0 {
		return all[0]
	}
	return nil
}

// BuildScheduledRunContextAttachment creates a structured context chip summarizing
// the originating scheduled run (task name, status, timing, source, and worktree
// location) so the follow-up turn carries complete run context alongside the
// conversation transcript and current editor/workspace context.
func BuildScheduledRunContextAttachment(run ScheduledRun, workspaceRoot string, activeRelPath string) ContextAttachment {
	label := strings.TrimSpace(run.TaskName)
	if label == "" {
		label = "Scheduled run"
	}
	var lines []string
	lines = append(lines, "Follow-up from scheduled task run: "+label)
	if run.Status != "" {
		lines = append(lines, "Run status: "+string(run.Status))
	}
	if run.Source != "" {
		lines = append(lines, "Run source: "+run.Source)
	}
	if !run.StartedAt.IsZero() {
		lines = append(lines, "Started at: "+run.StartedAt.Local().Format("2006-01-02 15:04:05"))
	}
	if !run.FinishedAt.IsZero() {
		lines = append(lines, "Finished at: "+run.FinishedAt.Local().Format("2006-01-02 15:04:05"))
	}
	if execRoot := strings.TrimSpace(run.ExecutionRoot); execRoot != "" {
		lines = append(lines, "Run execution worktree: "+execRoot)
		if ws := strings.TrimSpace(workspaceRoot); ws != "" && !sameCanonicalWorkspaceDir(execRoot, ws) {
			lines = append(lines, "Current IDE workspace: "+ws)
		}
	}
	if active := strings.TrimSpace(activeRelPath); active != "" {
		lines = append(lines, "Current active editor file: "+active)
	}
	if summary := strings.TrimSpace(run.Summary); summary != "" {
		lines = append(lines, "Run summary: "+summary)
	}
	if errTxt := strings.TrimSpace(run.Error); errTxt != "" {
		lines = append(lines, "Run error: "+errTxt)
	}
	return ContextAttachment{
		Kind:    "scheduled_run",
		Label:   label,
		Content: strings.Join(lines, "\n"),
	}
}

func sameCanonicalWorkspaceDir(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	ca := canonicalSchedulePath(a)
	cb := canonicalSchedulePath(b)
	return ca != "" && ca == cb
}
