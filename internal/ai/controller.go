package ai

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gode/internal/config"
	"gode/internal/engine"
)

// SessionRuntime tracks live execution state for one active or background AI session.
type SessionRuntime struct {
	Session         *Session
	Running         bool
	scheduled       bool
	PendingApproval bool
	queuedPrompts   []QueuedPrompt
	SuggestedPrompt string
	followUps       *followUpJob
	contextChanged  bool // ignore late usage for a previous model selection
	cancel          context.CancelFunc
	thinkStart      time.Time
}

var queuedPromptSeq atomic.Uint64

func (rt *SessionRuntime) enqueue(text string, attachments []ContextAttachment) QueuedPrompt {
	q := QueuedPrompt{
		ID:          fmt.Sprintf("q-%d-%d", time.Now().UnixNano(), queuedPromptSeq.Add(1)),
		Text:        text,
		Attachments: slices.Clone(attachments),
		QueuedAt:    time.Now(),
	}
	rt.queuedPrompts = append(rt.queuedPrompts, q)
	return q
}

// MergeQueuedPrompts folds one or more queued follow-up messages into a single
// combined prompt + deduplicated attachment list in submission order.
func MergeQueuedPrompts(items []QueuedPrompt) (string, []ContextAttachment) {
	if len(items) == 0 {
		return "", nil
	}
	if len(items) == 1 {
		return strings.TrimSpace(items[0].Text), slices.Clone(items[0].Attachments)
	}
	var texts []string
	var atts []ContextAttachment
	seenAtt := make(map[string]bool)
	for _, it := range items {
		if s := strings.TrimSpace(it.Text); s != "" {
			texts = append(texts, s)
		}
		for _, att := range it.Attachments {
			if att.Kind != "image" && att.Path != "" {
				key := fmt.Sprintf("%s:%s:%d:%d", att.Kind, att.Path, att.StartLine, att.EndLine)
				if seenAtt[key] {
					continue
				}
				seenAtt[key] = true
			}
			atts = append(atts, att)
		}
	}
	return strings.Join(texts, "\n\n"), atts
}

// Manager coordinates multiple concurrent AI sessions, Pre-Turn Checkpoint
// lifecycle hooks on Engine, streaming Event folding, Stop/Queue controls,
// and automatic session persistence.
type Manager struct {
	eng      *engine.Engine
	store    *SessionStore
	broker   *ApprovalBroker
	onChange func()

	mu               sync.RWMutex
	sessions         map[string]*SessionRuntime
	selectedFolder   string // project selected without an active document
	backends         map[string]Backend
	backendOrder     []string
	cliSlashCommands []string
	discoveredACP    []DiscoveredACP
	lastCfg          config.AIAgentSettings
	lastGodeBin      string
	mcpGatewayURL    string
	mcpInternalToken string
	hasCfg           bool
}

// NewManager creates an AI session Manager wired to eng and store.
func NewManager(eng *engine.Engine, store *SessionStore, onChange func()) *Manager {
	if store == nil {
		store = NewSessionStore("")
	}
	m := &Manager{
		eng:      eng,
		store:    store,
		onChange: onChange,
		sessions: make(map[string]*SessionRuntime),
		backends: make(map[string]Backend),
	}
	m.broker = NewApprovalBroker(m.notify)
	m.broker.grantAllowed = m.commandGrantAllowed
	return m
}

// SetSelectedFolder supplies a fallback for follow-file conversations
// when the user has explicitly switched to a project with no file to open.
func (m *Manager) SetSelectedFolder(dir string) {
	m.mu.Lock()
	m.selectedFolder = dir
	m.mu.Unlock()
}

// Broker returns the Manager's independent built-in ApprovalBroker.
func (m *Manager) Broker() *ApprovalBroker { return m.broker }

// PendingApproval returns the currently blocked built-in tool approval for sessionID, if any.
func (m *Manager) PendingApproval(sessionID string) *PendingApproval {
	if m == nil || m.broker == nil {
		return nil
	}
	return m.broker.Pending(sessionID)
}

// AnyPendingApproval returns any pending built-in tool approval across sessions.
func (m *Manager) AnyPendingApproval() *PendingApproval {
	if m == nil || m.broker == nil {
		return nil
	}
	return m.broker.AnyPending()
}

// ResolveApproval delivers a user Allow/Deny decision to the Sticky Approval Card for sessionID.
func (m *Manager) ResolveApproval(sessionID string, dec ApprovalDecision) bool {
	if m == nil || m.broker == nil {
		return false
	}
	return m.ResolveApprovalRequest(m.PendingApproval(sessionID), dec)
}

// CommandApprovalPaused checks the current policy independently of the
// immutable target captured when a provider asked for permission.
func (m *Manager) CommandApprovalPaused(sessionID string) bool {
	if m == nil {
		return true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		return true
	}
	s := rt.Session
	return s.Mode == ModeAsk || s.Mode == ModePlan || s.Approval == ApprovalReadOnly
}

// ResolveApprovalRequest answers only the request the user actually saw.
func (m *Manager) ResolveApprovalRequest(req *PendingApproval, dec ApprovalDecision) bool {
	if m == nil || req == nil || dec != DecisionDeny && req.Command != nil && m.CommandApprovalPaused(req.SessionID) {
		return false
	}
	return m.broker.ResolveRequest(req.SessionID, req.ID, dec)
}

// PendingQuestion returns the active interactive question waiting on user input for sessionID.
func (m *Manager) PendingQuestion(sessionID string) *PendingQuestion {
	if m == nil || m.broker == nil {
		return nil
	}
	return m.broker.PendingQuestion(sessionID)
}

// ResolveQuestion delivers the user's answer to an interactive AskUserQuestion card.
func (m *Manager) ResolveQuestion(sessionID, answer string) bool {
	if m == nil || m.broker == nil {
		return false
	}
	return m.broker.ResolveQuestion(sessionID, answer)
}

// SuggestedPrompt returns the latest native CLI next-turn prompt suggestion for sessionID.
func (m *Manager) SuggestedPrompt(sessionID string) string {
	if m == nil || sessionID == "" {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	if rt == nil {
		return ""
	}
	return rt.SuggestedPrompt
}

// RegisterBackend registers or replaces a Backend by its ID.
func (m *Manager) RegisterBackend(b Backend) {
	if b == nil {
		return
	}
	m.mu.Lock()
	if _, exists := m.backends[b.ID()]; !exists {
		m.backendOrder = append(m.backendOrder, b.ID())
	}
	m.backends[b.ID()] = b
	m.mu.Unlock()
}

// SetMCPGateway configures the live local HTTP MCP gateway URL and internal
// token shared with built-in Claude CLI and ACP sidebar backends.
func (m *Manager) SetMCPGateway(gatewayURL, internalToken string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.mcpGatewayURL = strings.TrimSpace(gatewayURL)
	m.mcpInternalToken = strings.TrimSpace(internalToken)
	for _, b := range m.backends {
		switch typed := b.(type) {
		case *ClaudeCLIBackend:
			typed.SetGateway(m.mcpGatewayURL, m.mcpInternalToken)
		case *ACPBackend:
			typed.SetGateway(m.mcpGatewayURL, m.mcpInternalToken)
		}
	}
	m.mu.Unlock()
}

// SyncBackends refreshes the registered backends from persisted AI settings:
// auto-discovered local CLIs (Claude Code + ACP CLIs) + OpenAI-compatible presets.
func (m *Manager) SyncBackends(cfg config.AIAgentSettings, godeBinPath string) {
	// Scheduled turns may discover providers while settings are edited in the UI.
	cfg.DisabledCLIs = maps.Clone(cfg.DisabledCLIs)
	cfg.BackendModels = maps.Clone(cfg.BackendModels)
	cfg.ClaudeAutoCompact = maps.Clone(cfg.ClaudeAutoCompact)
	cfg.Presets = slices.Clone(cfg.Presets)
	for i := range cfg.Presets {
		cfg.Presets[i].Headers = maps.Clone(cfg.Presets[i].Headers)
	}
	cfg.CustomACPs = slices.Clone(cfg.CustomACPs)
	for i := range cfg.CustomACPs {
		cfg.CustomACPs[i].Args = slices.Clone(cfg.CustomACPs[i].Args)
		cfg.CustomACPs[i].Env = maps.Clone(cfg.CustomACPs[i].Env)
	}
	m.mu.Lock()
	if !cfg.GenerateFollowUps {
		for _, rt := range m.sessions {
			rt.cancelFollowUps()
		}
	}
	m.lastCfg = cfg
	m.lastGodeBin = godeBinPath
	m.hasCfg = true
	stale := m.rebuildBackendsLocked()
	m.mu.Unlock()
	for _, b := range stale {
		b.Close()
	}
	m.notify()
}

// SetDiscoveredACP updates the list of auto-discovered ACP CLIs (e.g. Antigravity,
// Cursor Agent, Codex ACP, OpenCode) and refreshes active backends without
// disrupting unchanged running ACP processes.
func (m *Manager) SetDiscoveredACP(list []DiscoveredACP) {
	m.mu.Lock()
	cp := make([]DiscoveredACP, len(list))
	for i, item := range list {
		item.Args = append([]string(nil), item.Args...)
		cp[i] = item
	}
	m.discoveredACP = cp
	stale := m.rebuildBackendsLocked()
	m.mu.Unlock()
	for _, b := range stale {
		b.Close()
	}
	m.notify()
}

// DiscoveredACP returns all auto-discovered and custom ACP CLI entries (both
// enabled and disabled) for rendering in Settings.
func (m *Manager) DiscoveredACP() []DiscoveredACP {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]DiscoveredACP, 0, len(m.discoveredACP))
	seen := make(map[string]bool, len(m.discoveredACP))
	for _, item := range m.discoveredACP {
		if m.hasCfg {
			item.Enabled = !m.lastCfg.DisabledCLIs[item.ID]
		}
		item.Args = append([]string(nil), item.Args...)
		seen[item.ID] = true
		out = append(out, item)
	}
	if m.hasCfg {
		for _, custom := range m.lastCfg.CustomACPs {
			cmdStr := strings.TrimSpace(custom.Command)
			if cmdStr == "" {
				continue
			}
			id := strings.TrimSpace(custom.ID)
			if id == "" {
				id = "acp:custom:" + sanitizeACPID(cmdStr)
			} else if !strings.HasPrefix(id, "acp:") {
				id = "acp:custom:" + sanitizeACPID(id)
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			name := strings.TrimSpace(custom.Name)
			if name == "" {
				name = prettyACPName(cmdStr)
			}
			out = append(out, DiscoveredACP{
				ID:      id,
				Name:    name,
				Binary:  cmdStr,
				Path:    cmdStr,
				Args:    append([]string(nil), custom.Args...),
				Env:     custom.Env,
				Source:  "custom",
				Enabled: !m.lastCfg.DisabledCLIs[id],
			})
		}
	}
	return out
}

func (m *Manager) rebuildBackendsLocked() []*ACPBackend {
	existingACP := make(map[string]*ACPBackend)
	for id, b := range m.backends {
		if ab, ok := b.(*ACPBackend); ok {
			existingACP[id] = ab
		}
	}

	next := make(map[string]Backend)
	var order []string
	add := func(b Backend) {
		if b == nil {
			return
		}
		if _, dup := next[b.ID()]; dup {
			return
		}
		next[b.ID()] = b
		order = append(order, b.ID())
	}

	if m.hasCfg {
		if !m.lastCfg.DisabledCLIs["claude_cli"] {
			if prev, ok := m.backends["claude_cli"].(*ClaudeCLIBackend); ok && prev != nil {
				prev.mu.Lock()
				prev.GodeBinaryPath = m.lastGodeBin
				prev.DefaultModel = m.lastCfg.BackendModels["claude_cli"]
				prev.mu.Unlock()
				prev.SetGateway(m.mcpGatewayURL, m.mcpInternalToken)
				add(prev)
			} else {
				add(&ClaudeCLIBackend{
					Broker:         m.broker,
					GodeBinaryPath: m.lastGodeBin,
					GatewayURL:     m.mcpGatewayURL,
					InternalToken:  m.mcpInternalToken,
					DefaultModel:   m.lastCfg.BackendModels["claude_cli"],
				})
			}
		}
	} else if claude, ok := m.backends["claude_cli"]; ok {
		add(claude)
	}

	// Register enabled discovered + custom ACP backends (reusing unchanged live instances).
	acpEntries := make([]DiscoveredACP, 0, len(m.discoveredACP)+len(m.lastCfg.CustomACPs))
	seenACP := make(map[string]bool)
	for _, item := range m.discoveredACP {
		if m.hasCfg {
			item.Enabled = !m.lastCfg.DisabledCLIs[item.ID]
		}
		if !item.Enabled || seenACP[item.ID] {
			continue
		}
		seenACP[item.ID] = true
		acpEntries = append(acpEntries, item)
	}
	if m.hasCfg {
		for _, custom := range m.lastCfg.CustomACPs {
			cmdStr := strings.TrimSpace(custom.Command)
			if cmdStr == "" {
				continue
			}
			id := strings.TrimSpace(custom.ID)
			if id == "" {
				id = "acp:custom:" + sanitizeACPID(cmdStr)
			} else if !strings.HasPrefix(id, "acp:") {
				id = "acp:custom:" + sanitizeACPID(id)
			}
			if seenACP[id] || m.lastCfg.DisabledCLIs[id] {
				continue
			}
			seenACP[id] = true
			name := strings.TrimSpace(custom.Name)
			if name == "" {
				name = prettyACPName(cmdStr)
			}
			acpEntries = append(acpEntries, DiscoveredACP{
				ID:      id,
				Name:    name,
				Binary:  cmdStr,
				Path:    cmdStr,
				Args:    append([]string(nil), custom.Args...),
				Env:     custom.Env,
				Source:  "custom",
				Enabled: true,
			})
		}
	}

	usedACP := make(map[string]bool)
	for _, entry := range acpEntries {
		if prev, ok := existingACP[entry.ID]; ok && sameACPSpec(prev.Info, entry) && prev.GodeBinaryPath == m.lastGodeBin {
			prev.SetGateway(m.mcpGatewayURL, m.mcpInternalToken)
			usedACP[entry.ID] = true
			add(prev)
			continue
		}
		add(&ACPBackend{
			Info:           entry,
			GodeBinaryPath: m.lastGodeBin,
			GatewayURL:     m.mcpGatewayURL,
			InternalToken:  m.mcpInternalToken,
			Broker:         m.broker,
		})
	}

	if m.hasCfg {
		for _, preset := range m.lastCfg.Presets {
			if strings.TrimSpace(preset.ID) == "" {
				continue
			}
			if preset.Protocol == "" || preset.Protocol == "openai" {
				add(&OpenAICompatBackend{
					Preset:  preset,
					Service: m.eng,
					Broker:  m.broker,
				})
			}
		}
	} else {
		// Preserve non-ACP custom/test backends when SyncBackends wasn't called.
		for _, id := range m.backendOrder {
			if b, ok := m.backends[id]; ok {
				if _, isACP := b.(*ACPBackend); !isACP {
					add(b)
				}
			}
		}
	}

	m.backends = next
	m.backendOrder = order

	var stale []*ACPBackend
	for id, ab := range existingACP {
		if !usedACP[id] {
			stale = append(stale, ab)
		}
	}
	return stale
}

func sameACPSpec(a, b DiscoveredACP) bool {
	if a.ID != b.ID || a.Name != b.Name || a.Path != b.Path || len(a.Args) != len(b.Args) || len(a.Env) != len(b.Env) {
		return false
	}
	for i := range a.Args {
		if a.Args[i] != b.Args[i] {
			return false
		}
	}
	for k, v := range a.Env {
		if b.Env[k] != v {
			return false
		}
	}
	return true
}

// Close terminates any active persistent ACP subprocesses managed by m.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.lastCfg.GenerateFollowUps = false
	var closing []string
	for id, rt := range m.sessions {
		closing = append(closing, id)
		rt.cancelFollowUps()
	}
	var acps []*ACPBackend
	var claudes []*ClaudeCLIBackend
	for _, b := range m.backends {
		switch typed := b.(type) {
		case *ACPBackend:
			acps = append(acps, typed)
		case *ClaudeCLIBackend:
			claudes = append(claudes, typed)
		}
	}
	m.mu.Unlock()
	for _, id := range closing {
		m.broker.ClearSession(id)
	}
	for _, ab := range acps {
		ab.Close()
	}
	for _, cb := range claudes {
		cb.Close()
	}
}

// Backends returns all registered backends in stable display order.
func (m *Manager) Backends() []Backend {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Backend, 0, len(m.backendOrder))
	for _, id := range m.backendOrder {
		if b, ok := m.backends[id]; ok {
			out = append(out, b)
		}
	}
	return out
}

// Backend returns the registered Backend for id.
func (m *Manager) Backend(id string) Backend {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.backends[id]
}

// Store returns the underlying SessionStore.
func (m *Manager) Store() *SessionStore { return m.store }

// PutSession registers an existing or newly drafted Session in memory.
func (m *Manager) PutSession(s *Session) *SessionRuntime {
	if s == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s.attachLegacyPlan()
	if rt, ok := m.sessions[s.ID]; ok {
		rt.cancelFollowUps()
		rt.Session = s
		return rt
	}
	rt := &SessionRuntime{Session: s}
	m.sessions[s.ID] = rt
	return rt
}

// SessionTitle reads a live title without copying the conversation transcript.
func (m *Manager) SessionTitle(id string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if rt := m.sessions[id]; rt != nil && rt.Session != nil {
		return rt.Session.Title
	}
	return ""
}

// GetRuntime returns the live runtime for sessionID (loading from disk if needed).
// Callers reading session state concurrently with active streaming must use
// SessionSnapshot or SnapshotSession instead of dereferencing rt.Session directly.
func (m *Manager) GetRuntime(workspaceRoot, sessionID string) *SessionRuntime {
	m.mu.RLock()
	if rt, ok := m.sessions[sessionID]; ok {
		m.mu.RUnlock()
		return rt
	}
	m.mu.RUnlock()
	if workspaceRoot != "" && sessionID != "" {
		if s, err := m.store.Load(workspaceRoot, sessionID); err == nil && s != nil {
			return m.PutSession(s)
		}
	}
	return nil
}

// IsRunning reports whether sessionID currently has an active turn running.
func (m *Manager) IsRunning(sessionID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	return rt != nil && rt.Running
}

// IsRunningTask distinguishes a scheduler-owned transcript from a
// conversation which accepts queued user messages.
func (m *Manager) IsRunningTask(sessionID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	return rt != nil && rt.Running && rt.scheduled
}

// AnyRunning reports whether ANY session has an active turn running in the background.
func (m *Manager) AnyRunning() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.anyRunningLocked()
}

func (m *Manager) anyRunningLocked() bool {
	for _, rt := range m.sessions {
		if rt.Running {
			return true
		}
	}
	return false
}

// Cancel stops the currently running turn in sessionID cleanly (sending SIGTERM to CLI process group).
func (m *Manager) Cancel(sessionID string) {
	_ = m.CancelAndTakeQueued(sessionID)
}

// CancelAndTakeQueued stops the currently running turn in sessionID and returns
// any unconsumed queued follow-up prompts so the UI can restore them into the
// composer draft rather than discarding user input.
func (m *Manager) CancelAndTakeQueued(sessionID string) []QueuedPrompt {
	m.mu.Lock()
	rt := m.sessions[sessionID]
	var cancel context.CancelFunc
	var taken []QueuedPrompt
	if rt != nil {
		rt.cancelFollowUps()
		if len(rt.queuedPrompts) > 0 {
			taken = make([]QueuedPrompt, len(rt.queuedPrompts))
			for i, q := range rt.queuedPrompts {
				q.Attachments = slices.Clone(q.Attachments)
				taken[i] = q
			}
		}
		rt.queuedPrompts = nil
		rt.SuggestedPrompt = ""
		cancel = rt.cancel
	}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if m.broker != nil {
		m.broker.Resolve(sessionID, DecisionDeny)
		m.broker.ResolveQuestion(sessionID, "")
	}
	m.notify()
	return taken
}

// QueueFollowUp appends a follow-up prompt to be folded into the active
// conversation without interrupting the running turn.
func (m *Manager) QueueFollowUp(sessionID, prompt string, attachments ...ContextAttachment) bool {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return false
	}
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil || !rt.Running || rt.scheduled {
		m.mu.Unlock()
		return false
	}
	rt.enqueue(prompt, attachments)
	m.mu.Unlock()
	m.notify()
	return true
}

// QueuedPrompts returns a cloned snapshot of pending follow-up prompts waiting
// to be folded into sessionID.
func (m *Manager) QueuedPrompts(sessionID string) []QueuedPrompt {
	if m == nil || sessionID == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.sessions[sessionID]
	if rt == nil || len(rt.queuedPrompts) == 0 {
		return nil
	}
	out := make([]QueuedPrompt, len(rt.queuedPrompts))
	for i, q := range rt.queuedPrompts {
		q.Attachments = slices.Clone(q.Attachments)
		out[i] = q
	}
	return out
}

// RemoveQueuedFollowUp removes one pending queued prompt by ID before it is
// consumed by the backend, returning the removed item so the UI can recall it
// into the composer for editing.
func (m *Manager) RemoveQueuedFollowUp(sessionID, queueID string) (QueuedPrompt, bool) {
	if m == nil || sessionID == "" || queueID == "" {
		return QueuedPrompt{}, false
	}
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil {
		m.mu.Unlock()
		return QueuedPrompt{}, false
	}
	idx := -1
	for i, q := range rt.queuedPrompts {
		if q.ID == queueID {
			idx = i
			break
		}
	}
	if idx < 0 {
		m.mu.Unlock()
		return QueuedPrompt{}, false
	}
	removed := rt.queuedPrompts[idx]
	removed.Attachments = slices.Clone(removed.Attachments)
	rt.queuedPrompts = slices.Delete(rt.queuedPrompts, idx, idx+1)
	m.mu.Unlock()
	m.notify()
	return removed, true
}

// PopLastQueuedFollowUp removes and returns the most recently queued follow-up
// prompt (supporting Up-arrow draft recall in an empty composer, like Claude Code).
func (m *Manager) PopLastQueuedFollowUp(sessionID string) (QueuedPrompt, bool) {
	if m == nil || sessionID == "" {
		return QueuedPrompt{}, false
	}
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil || len(rt.queuedPrompts) == 0 {
		m.mu.Unlock()
		return QueuedPrompt{}, false
	}
	last := len(rt.queuedPrompts) - 1
	removed := rt.queuedPrompts[last]
	removed.Attachments = slices.Clone(removed.Attachments)
	rt.queuedPrompts = rt.queuedPrompts[:last]
	m.mu.Unlock()
	m.notify()
	return removed, true
}

// SendPrompt appends the user turn + streaming assistant placeholder to session,
// begins an Engine Pre-Turn Checkpoint, and executes backend.RunTurn asynchronously.
func (m *Manager) SendPrompt(session *Session, backendID, prompt string, attachments []ContextAttachment, forkCLI bool) error {
	return m.sendPromptInternal(context.Background(), session, backendID, prompt, attachments, forkCLI, nil, nil, false)
}

// SendPromptWait executes one interactive AI turn bound to ctx and blocks until
// the turn finishes (or ctx is canceled, which cancels the running backend turn).
func (m *Manager) SendPromptWait(ctx context.Context, session *Session, backendID, prompt string, attachments []ContextAttachment) error {
	done := make(chan error, 1)
	if err := m.sendPromptInternal(ctx, session, backendID, prompt, attachments, false, done, nil, true); err != nil {
		return err
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A scheduled turn receives its terminal result after its transcript has been saved.
// Interactive calls keep their existing queue and notification behavior.
func (m *Manager) sendPrompt(parent context.Context, session *Session, backendID, prompt string, attachments []ContextAttachment, forkCLI bool, finished chan<- error, env *scheduledEnvironment) error {
	return m.sendPromptInternal(parent, session, backendID, prompt, attachments, forkCLI, finished, env, false)
}

func (m *Manager) sendPromptInternal(parent context.Context, session *Session, backendID, prompt string, attachments []ContextAttachment, forkCLI bool, finished chan<- error, env *scheduledEnvironment, allowUnscopedWait bool) error {
	if finished != nil && !allowUnscopedWait && (env == nil || env.service == nil || env.permission == "") {
		return errors.New("scheduled turn requires a guarded task environment")
	}
	prompt = strings.TrimSpace(prompt)
	if session == nil || prompt == "" {
		return fmt.Errorf("prompt cannot be empty")
	}
	m.mu.Lock()
	isolated := env != nil && env.isolated
	if finished != nil && !isolated {
		// Preserve foreground priority when a task is starting. A blocking
		// plugin turn is interactive and can coexist with a running task.
		for id, active := range m.sessions {
			if active.Running && (env != nil || !active.scheduled || id == session.ID) {
				m.mu.Unlock()
				return errScheduledBusy
			}
		}
	}
	backend := m.backends[backendID]
	turnEngine := m.eng
	if env != nil {
		turnEngine = env.service.Engine
		switch b := backend.(type) {
		case scheduledDirectBackend:
			backend = b.withScheduledTools(env.service)
		case *ClaudeCLIBackend, *ACPBackend:
			if env.server == nil {
				m.mu.Unlock()
				return errors.New("scheduled backend changed before its tool endpoint was ready")
			}
		default:
			m.mu.Unlock()
			return fmt.Errorf("AI backend %q cannot execute this guarded task", backendID)
		}
	}
	if backend == nil && finished == nil {
		m.mu.Unlock()
		return fmt.Errorf("未找到 AI 后端 %q", backendID)
	}
	rt, ok := m.sessions[session.ID]
	if !ok {
		rt = &SessionRuntime{Session: session}
		m.sessions[session.ID] = rt
	}
	if rt.Running {
		if rt.scheduled || finished != nil {
			m.mu.Unlock()
			return errScheduledBusy
		}
		rt.enqueue(prompt, attachments)
		m.mu.Unlock()
		m.notify()
		return nil
	}

	now := time.Now()
	if len(session.Messages) == 0 && (session.Title == "" || session.Title == "新对话") {
		session.Title = DeriveTitleFromPrompt(prompt)
	}
	if backend != nil {
		session.BackendID = backend.ID()
		session.BackendKind = backend.Kind()
	}
	session.UpdatedAt = now

	// Snapshot prior history BEFORE appending this turn (for API backends or CLI handoff).
	historyCopy := cloneMessages(session.Messages)

	turnID := fmt.Sprintf("turn-%d", now.UnixNano())
	checkpointID := ""
	writeCapable := session.Mode != ModeAsk && session.Mode != ModePlan
	if !isolated && turnEngine != nil && backend != nil && (finished == nil || writeCapable) {
		if env != nil {
			// The per-run service receives independent IPC contexts for
			// native tools. Bind those to the same turn as direct calls.
			checkpointID = turnEngine.BeginTaskCheckpoint(session.ID, turnID, DeriveTitleFromPrompt(prompt))
			env.service.checkpoint.Store(&checkpointID)
		} else {
			checkpointID = turnEngine.BeginCheckpointTurn(session.ID, turnID, DeriveTitleFromPrompt(prompt))
		}
		parent = engine.WithCheckpointTurn(parent, checkpointID)
	}

	userMsg := Message{
		ID:           "u-" + turnID,
		Role:         "user",
		Text:         prompt,
		Attachments:  append([]ContextAttachment(nil), attachments...),
		CheckpointID: checkpointID,
		Done:         true,
		CreatedAt:    now,
	}
	asstMsg := Message{
		ID:        "a-" + turnID,
		Role:      "assistant",
		CreatedAt: now,
	}
	session.attachLegacyPlan()
	session.PlanSteps = nil
	session.Messages = append(session.Messages, userMsg, asstMsg)
	asstIdx := len(session.Messages) - 1

	ctx, cancel := context.WithCancel(parent)
	rt.Running = true
	rt.scheduled = env != nil
	rt.contextChanged = false
	rt.cancelFollowUps()
	rt.SuggestedPrompt = ""
	rt.cancel = cancel
	rt.thinkStart = time.Time{}

	req := TurnRequest{
		approvalBackendID: backendID,
		SessionID:         session.ID,
		TurnID:            turnID,
		CLISessionID:      session.CLISessionID,
		ForkCLISession:    forkCLI,
		Prompt:            prompt,
		Mode:              session.Mode,
		Approval:          session.Approval,
		Model:             session.Model,
		Effort:            session.Effort,
		ServiceTier:       session.ServiceTier,
		PrimaryRoot:       session.WorkspaceRoot,
		ScopeRoot:         session.ScopeRoot,
		Attachments:       attachments,
		History:           historyCopy,
	}
	if env == nil && checkpointID != "" {
		req.bindReviewSource = func(source string) { turnEngine.BindReviewSource(checkpointID, source) }
	}
	if finished == nil {
		req.interactiveAt = now
		if cli, ok := backend.(*ClaudeCLIBackend); ok {
			model := cli.ResolveContextModel(req.Model)
			req.claudeAutoCompact = m.lastCfg.ClaudeAutoCompact[model]
		}
		req.DrainSteer = func() []QueuedPrompt {
			m.mu.Lock()
			if !rt.Running || len(rt.queuedPrompts) == 0 {
				m.mu.Unlock()
				return nil
			}
			drained := make([]QueuedPrompt, len(rt.queuedPrompts))
			for i, q := range rt.queuedPrompts {
				q.Attachments = slices.Clone(q.Attachments)
				drained[i] = q
			}
			rt.queuedPrompts = nil
			m.mu.Unlock()
			m.notify()
			return drained
		}
	}
	if env != nil {
		req.schedulePermission = env.permission
		req.mcpAttachRoot = env.attachRoot
		req.requireMCPAttach = true
		if isolated {
			req.PrimaryRoot = turnEngine.RootDir()
			req.ScopeRoot = ""
		}
	}
	if turnEngine != nil {
		req.WorkspaceRoots = turnEngine.WorkspaceRoots()
		if finished == nil || env == nil && session.FollowActiveFile {
			if ac, err := turnEngine.ActiveContext(ctx); err == nil && ac != nil {
				req.ActiveFile = ac.ActiveFile
			}
			if session.FollowActiveFile && len(req.WorkspaceRoots) > 1 {
				// Resolve at the start of this turn. A tab switch must not
				// redirect a running tool or a pending permission request.
				req.ScopeRoot = req.WorkspaceRoots[0].Name
				alias, _, _ := strings.Cut(filepath.ToSlash(req.ActiveFile), "/")
				for _, root := range req.WorkspaceRoots {
					if root.Name == alias || req.ActiveFile == "" && root.Dir == m.selectedFolder {
						req.ScopeRoot = root.Name
						break
					}
				}
			}
		}
	}
	var scopeErr error
	if req.ScopeRoot != "" && !slices.ContainsFunc(req.WorkspaceRoots, func(root engine.WorkspaceRoot) bool {
		return root.Name == req.ScopeRoot
	}) {
		if finished != nil {
			scopeErr = scheduleErrorf("scheduled workspace root %q is no longer attached", "定时任务使用的目录 %q 已从工作区移除", req.ScopeRoot)
		} else {
			scopeErr = scheduleErrorf("Project %q is no longer attached. Select a new AI scope.", "AI 作用范围 %q 已从工作区移除，请重新选择项目", req.ScopeRoot)
		}
	}
	initialSnap := cloneSession(session)
	m.mu.Unlock()

	initialSaveErr := m.store.Save(&initialSnap)
	m.notify()

	go func() {
		var turnErr error
		curAsstIdx := asstIdx
		defer cancel()
		defer func() {
			if ab, ok := backend.(*ACPBackend); ok && finished != nil {
				ab.CloseSession(session.ID)
			}
			if turnEngine != nil && checkpointID != "" {
				turnEngine.EndCheckpointTurn(checkpointID)
			}
			var nextQueuedText string
			var nextQueuedAttachments []ContextAttachment
			m.mu.Lock()
			if curAsstIdx < len(session.Messages) {
				session.Messages[curAsstIdx].Done = true
				failed := turnErr != nil || session.Messages[curAsstIdx].Error != ""
				session.Messages[curAsstIdx].finishProgress(ctx.Err() != nil, failed && !errors.Is(turnErr, errClaudeBackgroundDisconnected))
				if curAsstIdx == len(session.Messages)-1 {
					session.PlanSteps = slices.Clone(session.Messages[curAsstIdx].PlanSteps)
				}
				if finished == nil && turnErr == nil && ctx.Err() == nil && session.Messages[curAsstIdx].Error == "" {
					session.Messages[curAsstIdx].captureScheduleProposal(req, backendID)
					session.Messages[curAsstIdx].capturePlanProposal(req)
				}
			}
			session.UpdatedAt = time.Now()
			rt.Running = false
			rt.scheduled = false
			rt.cancel = nil
			stillPresent := m.sessions[session.ID] == rt
			if stillPresent && len(rt.queuedPrompts) > 0 && ctx.Err() == nil {
				nextQueuedText, nextQueuedAttachments = MergeQueuedPrompts(rt.queuedPrompts)
				rt.queuedPrompts = nil
			} else if stillPresent && finished == nil && ctx.Err() == nil && turnErr == nil &&
				m.lastCfg.GenerateFollowUps && curAsstIdx == len(session.Messages)-1 && session.Messages[curAsstIdx].Error == "" {
				m.startFollowUpsLocked(rt, backend, req.Model, prompt, session.Messages[curAsstIdx].PlainText())
			}
			finalSnap := cloneSession(session)
			if ctx.Err() != nil {
				turnErr = ctx.Err()
			} else if finished != nil && turnErr == nil && curAsstIdx < len(finalSnap.Messages) && finalSnap.Messages[curAsstIdx].Error != "" {
				turnErr = errors.New(finalSnap.Messages[curAsstIdx].Error)
			}
			m.mu.Unlock()

			if stillPresent {
				if err := m.store.Save(&finalSnap); err != nil && finished != nil {
					turnErr = errors.Join(turnErr, scheduleErrorf("saving conversation: %w", "保存执行对话失败：%w", err))
				}
			}
			if finished != nil {
				finished <- turnErr
			}
			m.notify()

			if nextQueuedText != "" {
				_ = m.SendPrompt(session, backendID, nextQueuedText, nextQueuedAttachments, false)
			}
		}()

		switch {
		case ctx.Err() != nil:
			turnErr = ctx.Err()
		case initialSaveErr != nil && finished != nil:
			turnErr = scheduleErrorf("saving conversation: %w", "保存执行对话失败：%w", initialSaveErr)
		case scopeErr != nil:
			turnErr = scopeErr
		case backend == nil:
			turnErr = scheduleErrorf("AI backend %q was not found", "未找到 AI 后端 %q", backendID)
		default:
			turnErr = backend.RunTurn(ctx, req, func(ev Event) {
				if ctx.Err() == nil && ev.Kind == EventToolDone {
					ev.blocked = req.blockedCommand(ev)
				}
				curAsstIdx = m.applyEvent(rt, curAsstIdx, ev, turnEngine)
				if ev.Kind == EventDone && (ev.StopReason == "cancelled" || ev.StopReason == "canceled") {
					cancel()
				}
			})
		}
		if turnErr != nil && ctx.Err() == nil {
			m.mu.Lock()
			if curAsstIdx < len(session.Messages) && session.Messages[curAsstIdx].Error == "" {
				session.Messages[curAsstIdx].Error = turnErr.Error()
			}
			m.mu.Unlock()
		}
	}()

	return nil
}

func (m *Manager) applyEvent(rt *SessionRuntime, asstIdx int, ev Event, turnEngine *engine.Engine) int {
	m.mu.Lock()
	s := rt.Session
	if s == nil || asstIdx >= len(s.Messages) {
		m.mu.Unlock()
		return asstIdx
	}
	msg := &s.Messages[asstIdx]

	switch ev.Kind {
	case EventSessionInit:
		if ev.CLISessionID != "" && !rt.contextChanged {
			s.CLISessionID = ev.CLISessionID
		}
		if !rt.contextChanged && s.BackendKind != BackendClaudeCLI && ev.Model != "" && (s.Model == "" || strings.EqualFold(s.Model, "default")) {
			s.Model = ev.Model
		}
		if len(ev.SlashCommands) > 0 || len(ev.Skills) > 0 {
			seen := make(map[string]bool, len(m.cliSlashCommands))
			for _, cmd := range m.cliSlashCommands {
				seen[cmd] = true
			}
			for _, cmd := range append(append([]string(nil), ev.SlashCommands...), ev.Skills...) {
				cmd = strings.TrimPrefix(strings.TrimSpace(cmd), "/")
				if cmd != "" && !seen[cmd] {
					seen[cmd] = true
					m.cliSlashCommands = append(m.cliSlashCommands, cmd)
				}
			}
		}

	case EventThinkingDelta:
		if rt.thinkStart.IsZero() {
			rt.thinkStart = time.Now()
		}
		if n := len(msg.Blocks); n > 0 && msg.Blocks[n-1].Type == "thinking" {
			msg.Blocks[n-1].Text += ev.Text
			msg.Blocks[n-1].Duration = time.Since(rt.thinkStart).Milliseconds()
		} else {
			msg.Blocks = append(msg.Blocks, ContentBlock{
				Type:      "thinking",
				StartedAt: rt.thinkStart,
				Text:      ev.Text,
				Duration:  time.Since(rt.thinkStart).Milliseconds(),
			})
		}

	case EventTextDelta:
		rt.thinkStart = time.Time{}
		msg.applyTextDelta(ev)

	case EventToolStart:
		rt.thinkStart = time.Time{}
		msg.Blocks = append(msg.Blocks, ContentBlock{
			Type:      "tool",
			StartedAt: time.Now(),
			Tool: &ToolCallBlock{
				ID:          ev.ToolCallID,
				Name:        ev.ToolName,
				ToolKind:    ev.toolKind,
				DisplayVerb: ev.DisplayVerb,
				Target:      ev.Target,
				InputJSON:   ev.InputJSON,
				ReadOnly:    ev.ReadOnly,
				Running:     true,
				FilePath:    ev.FilePath,
			},
		})

	case EventToolProgress, EventToolDone:
		for i := len(msg.Blocks) - 1; i >= 0; i-- {
			if msg.Blocks[i].Type == "tool" && msg.Blocks[i].Tool != nil && msg.Blocks[i].Tool.ID == ev.ToolCallID {
				t := msg.Blocks[i].Tool
				if ev.Kind == EventToolProgress && !t.Running {
					break
				}
				if ev.InputJSON != "" {
					t.InputJSON = ev.InputJSON
				}
				if ev.toolKind != "" {
					t.ToolKind = ev.toolKind
				}
				if ev.Kind == EventToolProgress {
					if ev.outputSet || ev.Output != "" {
						t.LiveOutput = ev.Output
					}
					break
				}
				t.DurationMs = ev.DurationMs
				// A fast job's terminal notification can precede its tool's
				// launch acknowledgement. Keep the terminal details in history.
				if t.BackgroundStatus != "" && !ev.IsError {
					if t.BackgroundStatus == "in_progress" {
						t.Output = ev.Output
					}
					break
				}
				t.Output = ev.Output
				// A status-only completion follows the last ACP output snapshot.
				// Keep that output visible without treating the call as still live.
				if !ev.outputSet && t.Output == "" {
					t.Output = t.LiveOutput
				}
				t.finish(ev.toolOutcome, ev.IsError)
				t.BlockedCommand = ev.blocked
				if ev.AddedLines > 0 || ev.DeletedLines > 0 {
					t.AddedLines = ev.AddedLines
					t.DeletedLines = ev.DeletedLines
				} else if !ev.IsError && t.FilePath != "" && !t.ReadOnly && turnEngine != nil {
					if abs, _, err := turnEngine.ResolvePath(t.FilePath); err == nil {
						for _, h := range turnEngine.AgentFileHunks(abs) {
							t.AddedLines += h.NewCount
							t.DeletedLines += h.OldCount
						}
					}
				}
				break
			}
		}

	case EventUsage:
		s.InputTokens += ev.InputTokens
		s.OutputTokens += ev.OutputTokens
		s.CostUSD += ev.CostUSD
		if rt.contextChanged {
			break
		}
		if ev.ContextUsed > 0 {
			s.ContextUsed = ev.ContextUsed
		}
		if ev.ContextWindow > 0 && (!ev.WindowEstimated || s.ContextWindow <= 0 || s.WindowEstimated) {
			s.ContextWindow = ev.ContextWindow
			s.WindowEstimated = ev.WindowEstimated
		}

	case EventPlanUpdate:
		msg.PlanSteps = slices.Clone(ev.PlanSteps)
		if asstIdx == len(s.Messages)-1 {
			s.PlanSteps = slices.Clone(msg.PlanSteps)
		}

	case EventPlanProposal:
		if ev.PlanProposal != nil && strings.TrimSpace(ev.PlanProposal.Content) != "" {
			prop := ev.PlanProposal.clone()
			prop.normalize()
			msg.PlanProposal = prop
		}

	case EventSubagentUpdate:
		if ev.Subagent != nil {
			msg.updateSubagent(*ev.Subagent)
		}

	case EventBackgroundUpdate:
		msg.updateBackgroundTasks(ev.BackgroundTasks)

	case EventAgentRecovery:
		msg.RecoveryReason = ev.Text
		msg.finishJobs("interrupted")
		rt.SuggestedPrompt = ""

	case EventPromptSuggestion:
		rt.SuggestedPrompt = strings.TrimSpace(ev.Text)

	case EventUserInjected:
		// Mid-turn steering message absorbed without interrupting the running turn:
		// close out the current assistant segment cleanly, insert the user bubble
		// in exact chronological order, and open a fresh continuing assistant bubble.
		rt.thinkStart = time.Time{}
		msg.Done = true
		msg.finishTools("interrupted")
		now := time.Now()
		seq := queuedPromptSeq.Add(1)
		// Steering splits the transcript, not the turn. Move the live
		// checklist and agents so later events update the same card.
		steps, agents, planProp := msg.PlanSteps, msg.Subagents, msg.PlanProposal
		msg.PlanSteps, msg.Subagents, msg.PlanProposal = nil, nil, nil
		s.Messages = append(s.Messages,
			Message{
				ID:          fmt.Sprintf("u-steer-%d-%d", now.UnixNano(), seq),
				Role:        "user",
				Text:        strings.TrimSpace(ev.Text),
				Attachments: slices.Clone(ev.Attachments),
				Done:        true,
				CreatedAt:   now,
			},
			Message{
				ID:           fmt.Sprintf("a-steer-%d-%d", now.UnixNano(), seq),
				Role:         "assistant",
				PlanSteps:    steps,
				Subagents:    agents,
				PlanProposal: planProp,
				CreatedAt:    now,
			},
		)
		asstIdx = len(s.Messages) - 1

	case EventError:
		msg.Error = ev.Err

	case EventDone:
		msg.Done = true
	}
	s.UpdatedAt = time.Now()
	m.mu.Unlock()

	m.notify()
	return asstIdx
}

// SessionSnapshot returns a deep, race-free copy of sessionID under m.mu with
// zero shared mutable slices (Messages, PlanSteps, Subagents, Blocks,
// Attachments, PlanProposal) so callers can safely read session metadata and
// transcript state during active streaming without racing with applyEvent.
func (m *Manager) SessionSnapshot(sessionID string) (Session, bool) {
	if m == nil || sessionID == "" {
		return Session{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt, ok := m.sessions[sessionID]
	if !ok || rt == nil || rt.Session == nil {
		return Session{}, false
	}
	return cloneSession(rt.Session), true
}

// SnapshotSession returns a deep, race-free snapshot of sessionID plus its live
// Running flag and queued follow-up prompts for safe rendering on the UI thread.
func (m *Manager) SnapshotSession(sessionID string) (Session, bool, []string, bool) {
	if m == nil || sessionID == "" {
		return Session{}, false, nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt, ok := m.sessions[sessionID]
	if !ok || rt == nil || rt.Session == nil {
		return Session{}, false, nil, false
	}
	cp := cloneSession(rt.Session)
	var queued []string
	if len(rt.queuedPrompts) > 0 {
		queued = make([]string, len(rt.queuedPrompts))
		for i, turn := range rt.queuedPrompts {
			queued[i] = turn.Text
		}
	}
	return cp, rt.Running, queued, true
}

// UpdateSession mutates a session safely under the manager mutex and persists
// it if it already has messages on disk.
func (m *Manager) UpdateSession(sessionID string, fn func(*Session)) {
	if m == nil || fn == nil || sessionID == "" {
		return
	}
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.Unlock()
		return
	}
	previousModel, previousBackend := rt.Session.Model, rt.Session.BackendID
	fn(rt.Session)
	revoke := previousBackend != rt.Session.BackendID || rt.Session.Mode == ModePlan || rt.Session.Mode == ModeAsk || rt.Session.Approval == ApprovalReadOnly
	if previousModel != rt.Session.Model || previousBackend != rt.Session.BackendID {
		rt.Session.ContextUsed, rt.Session.ContextWindow = 0, 0
		rt.Session.WindowEstimated = false
		rt.contextChanged = rt.Running
	}
	shouldSave := len(rt.Session.Messages) > 0
	var snap Session
	if shouldSave {
		snap = cloneSession(rt.Session)
	}
	m.mu.Unlock()
	if revoke {
		m.broker.RevokeCommandGrants(sessionID)
	}
	if shouldSave {
		_ = m.store.Save(&snap)
	}
	m.notify()
}

// SetPlanProposalStatus updates the review status ("approved" or "dismissed")
// of a message's PlanProposal and persists the session cleanly.
func (m *Manager) SetPlanProposalStatus(sessionID, msgID, status string) bool {
	if m == nil || sessionID == "" || msgID == "" {
		return false
	}
	updated := false
	m.UpdateSession(sessionID, func(s *Session) {
		for i := range s.Messages {
			if s.Messages[i].ID == msgID && s.Messages[i].PlanProposal != nil {
				s.Messages[i].PlanProposal.Status = status
				updated = true
				break
			}
		}
	})
	return updated
}

// CLISlashCommands returns any slash commands / skills reported by Claude CLI or ACP init.
func (m *Manager) CLISlashCommands() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]string(nil), m.cliSlashCommands...)
}

// AddCLISlashCommands merges dynamically discovered CLI/ACP slash commands into m.
func (m *Manager) AddCLISlashCommands(cmds []string) {
	if len(cmds) == 0 {
		return
	}
	m.mu.Lock()
	seen := make(map[string]bool, len(m.cliSlashCommands))
	for _, c := range m.cliSlashCommands {
		seen[c] = true
	}
	added := false
	for _, c := range cmds {
		c = strings.TrimPrefix(strings.TrimSpace(c), "/")
		if c != "" && !seen[c] {
			seen[c] = true
			m.cliSlashCommands = append(m.cliSlashCommands, c)
			added = true
		}
	}
	m.mu.Unlock()
	if added {
		m.notify()
	}
}

// AppendLocalNote appends a local assistant Markdown message (for instant IDE
// commands like /help) without invoking a remote LLM turn.
func (m *Manager) AppendLocalNote(sessionID, userText, markdownNote string) {
	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.Unlock()
		return
	}
	rt.cancelFollowUps()
	rt.Session.attachLegacyPlan()
	rt.Session.PlanSteps = nil
	now := time.Now()
	if strings.TrimSpace(userText) != "" {
		rt.Session.Messages = append(rt.Session.Messages, Message{
			ID:        fmt.Sprintf("u-local-%d", now.UnixNano()),
			Role:      "user",
			Text:      userText,
			Done:      true,
			CreatedAt: now,
		})
	}
	rt.Session.Messages = append(rt.Session.Messages, Message{
		ID:   fmt.Sprintf("a-local-%d", now.UnixNano()),
		Role: "assistant",
		Blocks: []ContentBlock{{
			Type: "text",
			Text: markdownNote,
		}},
		Done:      true,
		CreatedAt: now,
	})
	rt.Session.UpdatedAt = now
	m.mu.Unlock()
	m.notify()
}

// RenameSession updates a session's title and saves it to disk.
func (m *Manager) RenameSession(workspaceRoot, sessionID, newTitle string) error {
	newTitle = strings.TrimSpace(newTitle)
	if newTitle == "" {
		return fmt.Errorf("title cannot be empty")
	}
	rt := m.GetRuntime(workspaceRoot, sessionID)
	if rt == nil || rt.Session == nil {
		return fmt.Errorf("session %q not found", sessionID)
	}
	m.mu.Lock()
	session := rt.Session
	oldTitle, oldTime := session.Title, session.UpdatedAt
	session.Title = newTitle
	session.UpdatedAt = time.Now()
	snap := cloneSession(session)
	m.mu.Unlock()
	err := m.store.Save(&snap)
	if err != nil {
		// Keep any concurrent stream updates. Only undo this rename.
		m.mu.Lock()
		if rt.Session == session && session.Title == newTitle {
			session.Title = oldTitle
			if session.UpdatedAt == snap.UpdatedAt {
				session.UpdatedAt = oldTime
			}
		}
		m.mu.Unlock()
	}
	m.notify()
	return err
}

// TogglePinSession toggles Pinned on a session and persists it.
func (m *Manager) TogglePinSession(workspaceRoot, sessionID string) (bool, error) {
	rt := m.GetRuntime(workspaceRoot, sessionID)
	if rt == nil || rt.Session == nil {
		return false, fmt.Errorf("session %q not found", sessionID)
	}
	m.mu.Lock()
	rt.Session.Pinned = !rt.Session.Pinned
	pinned := rt.Session.Pinned
	snap := cloneSession(rt.Session)
	m.mu.Unlock()
	err := m.store.Save(&snap)
	m.notify()
	return pinned, err
}

// DeleteSession cancels any running turn, removes the session from memory and disk.
func (m *Manager) DeleteSession(workspaceRoot, sessionID string) error {
	m.Cancel(sessionID)
	if m.broker != nil {
		m.broker.ClearSession(sessionID)
	}
	m.mu.Lock()
	delete(m.sessions, sessionID)
	var acps []*ACPBackend
	var claudes []*ClaudeCLIBackend
	for _, b := range m.backends {
		switch typed := b.(type) {
		case *ACPBackend:
			acps = append(acps, typed)
		case *ClaudeCLIBackend:
			claudes = append(claudes, typed)
		}
	}
	m.mu.Unlock()
	for _, ab := range acps {
		ab.CloseSession(sessionID)
	}
	for _, cb := range claudes {
		cb.CloseSession(sessionID)
	}
	err := m.store.Delete(workspaceRoot, sessionID)
	m.notify()
	return err
}

// ForkSession clones an existing session into a brand-new conversation branch
// preserving history (and passing --fork-session on next Claude CLI turn).
func (m *Manager) ForkSession(workspaceRoot, sourceSessionID string) (*Session, error) {
	rt := m.GetRuntime(workspaceRoot, sourceSessionID)
	if rt == nil || rt.Session == nil {
		return nil, fmt.Errorf("session %q not found", sourceSessionID)
	}
	m.mu.RLock()
	src := cloneSession(rt.Session)
	m.mu.RUnlock()

	now := time.Now()
	forked := &src
	forked.ID = NewSessionID()
	forked.Title = src.Title + " (分支)"
	forked.Pinned = false
	forked.CreatedAt = now
	forked.UpdatedAt = now
	// Keep CLISessionID if present; caller passes forkCLI=true on the first turn.
	m.PutSession(forked)
	if err := m.store.Save(forked); err != nil {
		return nil, err
	}
	m.notify()
	return forked, nil
}

// ExportMarkdown formats a Session into clean Markdown for clipboard/export.
func ExportMarkdown(s *Session) string {
	if s == nil {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", s.Title)
	fmt.Fprintf(&sb, "- 工作区：`%s`\n", s.WorkspaceRoot)
	fmt.Fprintf(&sb, "- 后端：`%s` (%s)\n", s.BackendID, s.Model)
	fmt.Fprintf(&sb, "- 模式：`%s`\n\n", s.Mode)
	for _, msg := range s.Messages {
		if msg.Role == "user" {
			sb.WriteString("## 用户\n\n")
			if len(msg.Attachments) > 0 {
				var chips []string
				for _, a := range msg.Attachments {
					chips = append(chips, "`@"+a.Label+"`")
				}
				sb.WriteString("上下文：" + strings.Join(chips, " ") + "\n\n")
			}
			sb.WriteString(strings.TrimSpace(msg.Text) + "\n\n")
		} else {
			sb.WriteString("## AI 助手\n\n")
			for _, blk := range msg.Blocks {
				switch blk.Type {
				case "tool":
					if blk.Tool != nil {
						fmt.Fprintf(&sb, "> 工具：%s `%s`\n", blk.Tool.DisplayVerb, blk.Tool.Target)
					}
				case "text":
					if strings.TrimSpace(blk.Text) != "" {
						sb.WriteString(strings.TrimSpace(blk.Text) + "\n\n")
					}
				}
			}
			if msg.Error != "" {
				fmt.Fprintf(&sb, "**错误**：%s\n\n", msg.Error)
			}
		}
	}
	return strings.TrimSpace(sb.String()) + "\n"
}

func cloneMessages(src []Message) []Message {
	if len(src) == 0 {
		return nil
	}
	out := make([]Message, len(src))
	for i, msg := range src {
		mc := msg
		mc.PlanSteps = slices.Clone(msg.PlanSteps)
		mc.Subagents = slices.Clone(msg.Subagents)
		mc.BackgroundTasks = slices.Clone(msg.BackgroundTasks)
		if msg.ScheduleProposal != nil {
			proposal := *msg.ScheduleProposal
			mc.ScheduleProposal = &proposal
		}
		if msg.PlanProposal != nil {
			mc.PlanProposal = msg.PlanProposal.clone()
		}
		if len(msg.Attachments) > 0 {
			mc.Attachments = append([]ContextAttachment(nil), msg.Attachments...)
		} else {
			mc.Attachments = nil
		}
		if len(msg.Blocks) > 0 {
			mc.Blocks = make([]ContentBlock, len(msg.Blocks))
			for j, blk := range msg.Blocks {
				bc := blk
				if blk.Tool != nil {
					tc := *blk.Tool
					if tc.BlockedCommand != nil {
						c := *tc.BlockedCommand
						tc.BlockedCommand = &c
					}
					bc.Tool = &tc
				}
				mc.Blocks[j] = bc
			}
		} else {
			mc.Blocks = nil
		}
		out[i] = mc
	}
	return out
}

func cloneSession(s *Session) Session {
	if s == nil {
		return Session{}
	}
	cp := *s
	if len(s.PlanSteps) > 0 {
		cp.PlanSteps = append([]PlanStep(nil), s.PlanSteps...)
	} else {
		cp.PlanSteps = nil
	}
	cp.Messages = cloneMessages(s.Messages)
	return cp
}

func (m *Manager) notify() {
	if m.onChange != nil {
		m.onChange()
	}
}
