package ai

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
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
	Session          *Session
	Running          bool
	scheduled        bool
	PendingApproval  bool
	queuedPrompts    []QueuedPrompt
	deliveringSteers []QueuedPrompt // drained into a live backend stream, awaiting EventUserInjected
	steerNotify      chan struct{}
	turnStartAsstIdx int
	SuggestedPrompt  string
	followUps        *followUpJob
	contextChanged   bool // ignore late usage/MCP events for a previous backend/model/root selection
	turnBackendID    string
	turnRoot         string
	cancel           context.CancelFunc
	thinkStart       time.Time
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
	if rt.steerNotify != nil {
		select {
		case rt.steerNotify <- struct{}{}:
		default:
		}
	}
	return q
}

func (rt *SessionRuntime) removeDelivering(ids []string) {
	if len(rt.deliveringSteers) == 0 || len(ids) == 0 {
		return
	}
	drop := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			drop[id] = true
		}
	}
	if len(drop) == 0 {
		return
	}
	kept := rt.deliveringSteers[:0]
	for _, q := range rt.deliveringSteers {
		if !drop[q.ID] {
			kept = append(kept, q)
		}
	}
	rt.deliveringSteers = kept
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

	mcpRuntime              map[string]*MCPSessionSnapshot
	mcpSessionInvalidSeq    map[string]uint64 // per-session refresh invalidation floor (even before first snapshot, F4)
	mcpOpSeq                atomic.Uint64
	mcpIncidentSeq          atomic.Uint64
	mcpCfgRev               atomic.Uint64
	mcpSnapshotRev          atomic.Uint64
	mcpRefreshSeq           atomic.Uint64
	mcpHomeDir              string        // optional override for deterministic tests
	mcpCodexBin             string        // optional override for deterministic tests
	mcpStaticReadHook       func()        // optional deterministic synchronization hook for tests
	mcpNotifyPhase0Hook     func()        // optional deterministic synchronization hook inside Phase 0 RLock for tests
	mcpDeferredPollInterval time.Duration // optional override for claude.ai connector browser polling tests
	mcpDeferredPollTimeout  time.Duration // optional override for claude.ai connector browser polling tests
}

// NewManager creates an AI session Manager wired to eng and store.
func NewManager(eng *engine.Engine, store *SessionStore, onChange func()) *Manager {
	if store == nil {
		store = NewSessionStore("")
	}
	m := &Manager{
		eng:        eng,
		store:      store,
		onChange:   onChange,
		sessions:   make(map[string]*SessionRuntime),
		backends:   make(map[string]Backend),
		mcpRuntime: make(map[string]*MCPSessionSnapshot),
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
	if len(m.mcpRuntime) > 0 {
		for sid, snap := range m.mcpRuntime {
			if snap == nil {
				continue
			}
			cur, ok := next[snap.BackendID]
			if !ok {
				delete(m.mcpRuntime, sid)
				continue
			}
			if prevACP, wasACP := existingACP[snap.BackendID]; wasACP && cur != prevACP {
				delete(m.mcpRuntime, sid)
			}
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
	m.mcpRuntime = make(map[string]*MCPSessionSnapshot)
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
		if rt.Session != nil && (rt.Session.BackendID != s.BackendID || cleanPathForCompare(rt.Session.WorkspaceRoot) != cleanPathForCompare(s.WorkspaceRoot)) {
			delete(m.mcpRuntime, s.ID)
		}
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
		if total := len(rt.deliveringSteers) + len(rt.queuedPrompts); total > 0 {
			taken = make([]QueuedPrompt, 0, total)
			for _, q := range rt.deliveringSteers {
				q.Attachments = slices.Clone(q.Attachments)
				q.Delivering = false
				taken = append(taken, q)
			}
			for _, q := range rt.queuedPrompts {
				q.Attachments = slices.Clone(q.Attachments)
				q.Delivering = false
				taken = append(taken, q)
			}
		}
		rt.deliveringSteers = nil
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
	if rt == nil || (len(rt.deliveringSteers) == 0 && len(rt.queuedPrompts) == 0) {
		return nil
	}
	out := make([]QueuedPrompt, 0, len(rt.deliveringSteers)+len(rt.queuedPrompts))
	for _, q := range rt.deliveringSteers {
		q.Attachments = slices.Clone(q.Attachments)
		q.Delivering = true
		out = append(out, q)
	}
	for _, q := range rt.queuedPrompts {
		q.Attachments = slices.Clone(q.Attachments)
		q.Delivering = false
		out = append(out, q)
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
		if session.BackendID != "" && session.BackendID != backend.ID() {
			delete(m.mcpRuntime, session.ID)
		}
		session.BackendID = backend.ID()
		session.BackendKind = backend.Kind()
	}
	session.UpdatedAt = now

	// Snapshot prior history BEFORE appending this turn (for API backends or CLI handoff).
	session.attachLegacyPlan()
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
	session.PlanSteps = nil
	session.PlanIntro = ""
	session.Messages = append(session.Messages, userMsg, asstMsg)
	asstIdx := len(session.Messages) - 1

	ctx, cancel := context.WithCancel(parent)
	rt.Running = true
	rt.scheduled = env != nil
	rt.contextChanged = false
	rt.turnBackendID = session.BackendID
	rt.turnRoot = session.WorkspaceRoot
	rt.turnStartAsstIdx = asstIdx
	rt.deliveringSteers = nil
	rt.steerNotify = nil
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
	if env == nil {
		req.interactiveAt = now
		if cli, ok := backend.(*ClaudeCLIBackend); ok {
			model := cli.ResolveContextModel(req.Model)
			req.claudeAutoCompact = m.lastCfg.ClaudeAutoCompact[model]
		}
		if finished == nil {
			steerCh := make(chan struct{}, 1)
			rt.steerNotify = steerCh
			req.steerNotify = steerCh
			req.DrainSteer = func() []QueuedPrompt {
				m.mu.Lock()
				if !rt.Running || len(rt.queuedPrompts) == 0 {
					m.mu.Unlock()
					return nil
				}
				drained := make([]QueuedPrompt, len(rt.queuedPrompts))
				for i, q := range rt.queuedPrompts {
					q.Attachments = slices.Clone(q.Attachments)
					q.Delivering = false
					drained[i] = q
					inflight := q
					inflight.Attachments = slices.Clone(q.Attachments)
					inflight.Delivering = true
					rt.deliveringSteers = append(rt.deliveringSteers, inflight)
				}
				rt.queuedPrompts = nil
				m.mu.Unlock()
				m.notify()
				return drained
			}
			req.requeueSteer = func(items []QueuedPrompt) {
				if len(items) == 0 {
					return
				}
				m.mu.Lock()
				if !rt.Running || ctx.Err() != nil {
					m.mu.Unlock()
					return
				}
				ids := make([]string, 0, len(items))
				restored := make([]QueuedPrompt, len(items))
				for i, q := range items {
					q.Attachments = slices.Clone(q.Attachments)
					q.Delivering = false
					restored[i] = q
					if q.ID != "" {
						ids = append(ids, q.ID)
					}
				}
				rt.removeDelivering(ids)
				rt.queuedPrompts = append(restored, rt.queuedPrompts...)
				m.mu.Unlock()
				m.notify()
			}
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
		if env == nil {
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
		if env != nil {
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
		var emitMu sync.Mutex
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
			emitMu.Lock()
			finalAsstIdx := curAsstIdx
			emitMu.Unlock()
			m.mu.Lock()
			for mi := asstIdx; mi <= finalAsstIdx && mi < len(session.Messages); mi++ {
				if session.Messages[mi].Role != "assistant" {
					continue
				}
				session.Messages[mi].Done = true
				failed := turnErr != nil || session.Messages[mi].Error != ""
				session.Messages[mi].finishProgress(ctx.Err() != nil, failed && !errors.Is(turnErr, errClaudeBackgroundDisconnected))
			}
			if finalAsstIdx < len(session.Messages) {
				if finalAsstIdx == len(session.Messages)-1 {
					session.PlanSteps = slices.Clone(session.Messages[finalAsstIdx].PlanSteps)
					session.PlanIntro = session.Messages[finalAsstIdx].PlanIntro
				}
				if env == nil && turnErr == nil && ctx.Err() == nil && session.Messages[finalAsstIdx].Error == "" {
					session.Messages[finalAsstIdx].captureScheduleProposal(req, backendID)
					session.Messages[finalAsstIdx].capturePlanProposal(req)
				}
			}
			session.UpdatedAt = time.Now()
			rt.Running = false
			rt.scheduled = false
			rt.turnBackendID = ""
			rt.turnRoot = ""
			rt.turnStartAsstIdx = 0
			rt.deliveringSteers = nil
			rt.steerNotify = nil
			rt.cancel = nil
			stillPresent := m.sessions[session.ID] == rt
			if stillPresent && len(rt.queuedPrompts) > 0 && ctx.Err() == nil {
				nextQueuedText, nextQueuedAttachments = MergeQueuedPrompts(rt.queuedPrompts)
				rt.queuedPrompts = nil
			} else if stillPresent && finished == nil && ctx.Err() == nil && turnErr == nil &&
				m.lastCfg.GenerateFollowUps && finalAsstIdx == len(session.Messages)-1 && session.Messages[finalAsstIdx].Error == "" {
				m.startFollowUpsLocked(rt, backend, req.Model, prompt, session.Messages[finalAsstIdx].PlainText())
			}
			finalSnap := cloneSession(session)
			if ctx.Err() != nil {
				turnErr = ctx.Err()
			} else if finished != nil && turnErr == nil && finalAsstIdx < len(finalSnap.Messages) && finalSnap.Messages[finalAsstIdx].Error != "" {
				turnErr = errors.New(finalSnap.Messages[finalAsstIdx].Error)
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
				emitMu.Lock()
				defer emitMu.Unlock()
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
	if s == nil {
		m.mu.Unlock()
		return asstIdx
	}
	// Session MCP runtime snapshots are independent of assistant message indices.
	if ev.Kind == EventMCPStatus {
		if m.mcpEventOriginValidLocked(rt, s, ev) {
			if ev.HasMCPServers || len(ev.MCPServers) > 0 || ev.Err == "" {
				m.foldMCPServersLocked(s, ev.MCPServers, ev.Err, false, 0)
			} else if snap := m.mcpRuntime[s.ID]; snap != nil && snap.BackendID == s.BackendID {
				snap.LastError = sanitizeMCPOutput(ev.Err)
				m.touchMCPSnapshotLocked(snap)
			}
			m.mu.Unlock()
			m.notify()
		} else {
			m.mu.Unlock()
		}
		return asstIdx
	}
	if asstIdx >= len(s.Messages) {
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
		if m.mcpEventOriginValidLocked(rt, s, ev) {
			if ev.HasMCPServers || len(ev.MCPServers) > 0 {
				m.foldMCPServersLocked(s, ev.MCPServers, "", false, 0)
			} else if ev.Err != "" {
				if snap := m.mcpRuntime[s.ID]; snap != nil && snap.BackendID == s.BackendID {
					snap.LastError = sanitizeMCPOutput(ev.Err)
					m.touchMCPSnapshotLocked(snap)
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
		startIdx := asstIdx
		if rt.Running && rt.turnStartAsstIdx >= 0 && rt.turnStartAsstIdx < startIdx {
			startIdx = rt.turnStartAsstIdx
		}
		found := false
		for mi := asstIdx; mi >= startIdx && !found; mi-- {
			if s.Messages[mi].Role != "assistant" {
				continue
			}
			blocks := s.Messages[mi].Blocks
			for i := len(blocks) - 1; i >= 0; i-- {
				if blocks[i].Type == "tool" && blocks[i].Tool != nil && blocks[i].Tool.ID == ev.ToolCallID {
					t := blocks[i].Tool
					found = true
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
		}
		if ev.IsError && ev.Output != "" && m.mcpEventOriginValidLocked(rt, s, ev) {
			if hint, ok := ParseClaudeMCPAuthHint(ev.ToolName, ev.Output); ok {
				m.recordMCPAuthIncidentLocked(s, hint.ServerName, hint.ErrorKind, hint.Detail, hint.MissingScopes)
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
		msg.PlanIntro = ev.PlanIntro
		if asstIdx == len(s.Messages)-1 {
			s.PlanSteps = slices.Clone(msg.PlanSteps)
			s.PlanIntro = msg.PlanIntro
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
		// Keep still-running tools in the earlier segment live so their EventToolDone
		// updates land cleanly without false "interrupted" markers; end-of-turn
		// teardown finalizes any tool still unfinished across all turn segments.
		rt.thinkStart = time.Time{}
		msg.Done = true
		if len(ev.injectedPromptIDs) > 0 {
			rt.removeDelivering(ev.injectedPromptIDs)
		} else {
			rt.deliveringSteers = nil
		}
		now := time.Now()
		seq := queuedPromptSeq.Add(1)
		// Steering splits the transcript, not the turn. Move the live
		// checklist, agents, and background tasks so later events update the same card.
		steps, intro, agents, planProp, bgTasks := msg.PlanSteps, msg.PlanIntro, msg.Subagents, msg.PlanProposal, msg.BackgroundTasks
		msg.PlanSteps, msg.PlanIntro, msg.Subagents, msg.PlanProposal, msg.BackgroundTasks = nil, "", nil, nil, nil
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
				ID:              fmt.Sprintf("a-steer-%d-%d", now.UnixNano(), seq),
				Role:            "assistant",
				PlanSteps:       steps,
				PlanIntro:       intro,
				Subagents:       agents,
				PlanProposal:    planProp,
				BackgroundTasks: bgTasks,
				CreatedAt:       now,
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
	if total := len(rt.deliveringSteers) + len(rt.queuedPrompts); total > 0 {
		queued = make([]string, 0, total)
		for _, turn := range rt.deliveringSteers {
			queued = append(queued, turn.Text)
		}
		for _, turn := range rt.queuedPrompts {
			queued = append(queued, turn.Text)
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
	previousModel, previousBackend, previousRoot := rt.Session.Model, rt.Session.BackendID, rt.Session.WorkspaceRoot
	fn(rt.Session)
	revoke := previousBackend != rt.Session.BackendID || rt.Session.Mode == ModePlan || rt.Session.Mode == ModeAsk || rt.Session.Approval == ApprovalReadOnly
	if previousModel != rt.Session.Model || previousBackend != rt.Session.BackendID {
		rt.Session.ContextUsed, rt.Session.ContextWindow = 0, 0
		rt.Session.WindowEstimated = false
		rt.contextChanged = rt.Running
	}
	if previousBackend != rt.Session.BackendID || cleanPathForCompare(previousRoot) != cleanPathForCompare(rt.Session.WorkspaceRoot) {
		delete(m.mcpRuntime, sessionID)
		if rt.Running {
			rt.contextChanged = true
		}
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
	rt.Session.PlanIntro = ""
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
	delete(m.mcpRuntime, sessionID)
	delete(m.mcpSessionInvalidSeq, sessionID)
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

// --- Session MCP Runtime Snapshot & Control (M1) ---

func (m *Manager) mcpEventOriginValidLocked(rt *SessionRuntime, s *Session, ev Event) bool {
	if s == nil {
		return false
	}
	if rt != nil {
		if rt.contextChanged {
			return false
		}
		if rt.turnBackendID != "" && rt.turnBackendID != s.BackendID {
			return false
		}
		if rt.turnRoot != "" && cleanPathForCompare(rt.turnRoot) != cleanPathForCompare(s.WorkspaceRoot) {
			return false
		}
	}
	if ev.MCPProcID != "" {
		_, _, liveProcID, _, _, _, _ := m.resolveMCPBackendInfoLocked(s)
		if strings.HasPrefix(ev.MCPProcID, "oneshot:") {
			if liveProcID != "" {
				return false
			}
		} else if liveProcID != ev.MCPProcID {
			return false
		}
	}
	return true
}

func (m *Manager) resolveMCPBackendInfoLocked(s *Session) (Backend, BackendKind, string, bool, ACPMCPCapabilities, bool, string) {
	if s == nil {
		return nil, "", "", false, ACPMCPCapabilities{}, false, ""
	}
	backend := m.backends[s.BackendID]
	kind := s.BackendKind
	if backend != nil {
		kind = backend.Kind()
	}
	switch typed := backend.(type) {
	case *ClaudeCLIBackend:
		pid := typed.SessionProcID(s.ID)
		return backend, kind, pid, pid != "", ACPMCPCapabilities{}, false, ""
	case *ACPBackend:
		pid := typed.SessionProcID(s.ID)
		attached, transport := typed.SessionMCPAttached(s.ID)
		return backend, kind, pid, pid != "", typed.SessionMCPCapabilities(s.ID), attached, transport
	default:
		return backend, kind, "", false, ACPMCPCapabilities{}, false, ""
	}
}

func (m *Manager) codexBinPath() string {
	m.mu.RLock()
	override := m.mcpCodexBin
	m.mu.RUnlock()
	if strings.TrimSpace(override) != "" {
		return override
	}
	return ResolveCodexMCPBinary()
}

func (m *Manager) mcpHomePath() string {
	m.mu.RLock()
	override := m.mcpHomeDir
	m.mu.RUnlock()
	return override
}

// MCPSnapshot returns a deep, race-free snapshot of the session's MCP servers
// and runtime process/capability bindings.
func (m *Manager) MCPSnapshot(sessionID string) MCPSessionSnapshot {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return MCPSessionSnapshot{SessionID: sessionID}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.mcpSnapshotLocked(sessionID)
}

func (m *Manager) mcpSnapshotLocked(sessionID string) MCPSessionSnapshot {
	rt := m.sessions[sessionID]
	var s *Session
	if rt != nil {
		s = rt.Session
	}
	_, kind, procID, activeProc, acpCaps, acpAttached, acpTransport := m.resolveMCPBackendInfoLocked(s)

	if snap := m.mcpRuntime[sessionID]; snap != nil {
		if s == nil || (snap.BackendID == s.BackendID && (kind == "" || snap.BackendKind == kind)) {
			cp := snap.clone()
			cp.ActiveProc = activeProc
			if kind == BackendACP {
				cp.ACPCaps = acpCaps
			}
			if s != nil && snap.ProcInstanceID != procID {
				// Never stamp a new ProcInstanceID onto servers produced by a different proc.
				// Preserve snap.ProcInstanceID as the honest origin and mark stale runtime
				// state accordingly so callers never mistake old proc output for live state.
				for i := range cp.Servers {
					srv := &cp.Servers[i]
					if srv.AuthOp != nil && srv.AuthOp.ProcInstanceID != procID {
						srv.AuthOp = nil
					}
					if srv.Builtin {
						if kind == BackendACP {
							rev := srv.ConfigRev
							*srv = acpBuiltinGodeServerStatus(activeProc, acpAttached, acpTransport)
							srv.ConfigRev = rev
						} else if snap.ProcInstanceID != "" {
							srv.Tools = nil
							srv.Status = MCPStatusPending
						}
						continue
					}
					if snap.ProcInstanceID != "" && !srv.DisabledInProject && !srv.ReservedConflict && srv.Status == MCPStatusConnected {
						srv.Tools = nil
						if !activeProc {
							srv.Status = MCPStatusPending
						} else if kind == BackendACP {
							srv.Status = MCPStatusConfiguredUnknown
						} else {
							srv.Status = MCPStatusNeedsReload
						}
					}
				}
			} else if s != nil && kind == BackendACP {
				for i := range cp.Servers {
					if cp.Servers[i].Builtin {
						rev := cp.Servers[i].ConfigRev
						cp.Servers[i] = acpBuiltinGodeServerStatus(activeProc, acpAttached, acpTransport)
						cp.Servers[i].ConfigRev = rev
						break
					}
				}
			}
			return cp
		}
	}

	out := MCPSessionSnapshot{
		SessionID:      sessionID,
		ProcInstanceID: procID,
		ActiveProc:     activeProc,
		ACPCaps:        acpCaps,
	}
	if s != nil {
		out.BackendID = s.BackendID
		out.BackendKind = kind
		if kind == BackendOpenAICompat {
			out.Servers = []MCPServerStatus{builtinGodeServerStatus(MCPStatusConnected)}
		} else if kind == BackendACP && activeProc {
			out.Servers = []MCPServerStatus{acpBuiltinGodeServerStatus(true, acpAttached, acpTransport)}
		}
	}
	return out
}

type mcpServerMatchKey struct {
	builtin  bool
	conflict bool
	name     string
}

func isMCPErrorStatus(status string) bool {
	switch status {
	case MCPStatusNeedsAuth, MCPStatusAuthFailed, MCPStatusForbidden, MCPStatusFailed:
		return true
	default:
		return false
	}
}

// touchMCPSnapshotLocked stamps every in-place snapshot mutation with a fresh
// SnapshotRev and LastRefreshSeq so any earlier in-flight RefreshMCPStatus or
// control requery cannot overwrite newer config/toggle/auth/incident state (R6, F4).
func (m *Manager) touchMCPSnapshotLocked(snap *MCPSessionSnapshot) {
	if snap == nil {
		return
	}
	snap.UpdatedAt = time.Now()
	snap.SnapshotRev = m.mcpSnapshotRev.Add(1)
	seq := m.mcpRefreshSeq.Add(1)
	snap.LastRefreshSeq = seq
	if snap.SessionID != "" {
		if m.mcpSessionInvalidSeq == nil {
			m.mcpSessionInvalidSeq = make(map[string]uint64)
		}
		if seq > m.mcpSessionInvalidSeq[snap.SessionID] {
			m.mcpSessionInvalidSeq[snap.SessionID] = seq
		}
	}
}

func (m *Manager) advanceMCPSessionInvalidSeqLocked(sessionID string) uint64 {
	seq := m.mcpRefreshSeq.Add(1)
	if sessionID != "" {
		if m.mcpSessionInvalidSeq == nil {
			m.mcpSessionInvalidSeq = make(map[string]uint64)
		}
		if seq > m.mcpSessionInvalidSeq[sessionID] {
			m.mcpSessionInvalidSeq[sessionID] = seq
		}
		if snap := m.mcpRuntime[sessionID]; snap != nil && snap.LastRefreshSeq < seq {
			snap.LastRefreshSeq = seq
		}
	}
	return seq
}

func (m *Manager) mcpRefreshSeqStaleLocked(sessionID, backendID string, reqSeq uint64) bool {
	if reqSeq == 0 {
		return false
	}
	if inv := m.mcpSessionInvalidSeq[sessionID]; inv > reqSeq {
		return true
	}
	if prev := m.mcpRuntime[sessionID]; prev != nil && (backendID == "" || prev.BackendID == backendID) && prev.LastRefreshSeq > reqSeq {
		return true
	}
	return false
}

func (m *Manager) foldMCPServersLocked(s *Session, incoming []MCPServerStatus, lastErr string, preserveAuthPending bool, refreshSeq uint64) *MCPSessionSnapshot {
	if m.mcpRuntime == nil {
		m.mcpRuntime = make(map[string]*MCPSessionSnapshot)
	}
	_, kind, procID, activeProc, acpCaps, acpAttached, acpTransport := m.resolveMCPBackendInfoLocked(s)

	prev := m.mcpRuntime[s.ID]
	if prev != nil && (prev.BackendID != s.BackendID || (kind != "" && prev.BackendKind != kind)) {
		prev = nil
	}
	nextRefreshSeq := refreshSeq
	if nextRefreshSeq == 0 {
		nextRefreshSeq = m.mcpRefreshSeq.Add(1)
	}
	if prev != nil && prev.LastRefreshSeq > nextRefreshSeq {
		nextRefreshSeq = prev.LastRefreshSeq
	}

	prevByKey := make(map[mcpServerMatchKey]MCPServerStatus)
	var prevBuiltin *MCPServerStatus
	if prev != nil {
		for _, srv := range prev.Servers {
			k := mcpServerMatchKey{builtin: srv.Builtin, conflict: srv.ReservedConflict, name: srv.Name}
			prevByKey[k] = srv
			if srv.Builtin {
				cp := srv.clone()
				prevBuiltin = &cp
			}
		}
	}

	nextByKey := make(map[mcpServerMatchKey]MCPServerStatus)
	var hasBuiltin bool

	for _, raw := range incoming {
		srv := raw.clone()
		srv.Name = strings.TrimSpace(srv.Name)
		if srv.Name == "" {
			continue
		}
		if strings.EqualFold(srv.Name, "gode") && !srv.Builtin {
			sc := strings.ToLower(strings.TrimSpace(srv.Scope))
			if srv.ReservedConflict || sc == "user" || sc == "project" || sc == "local" {
				srv.ReservedConflict = true
				srv.Builtin = false
				srv.Status = MCPStatusReservedConflict
				srv.ErrorKind = MCPErrorReservedConflict
				if srv.ErrorDetail == "" {
					srv.ErrorDetail = "外部配置中存在同名 gode 服务，已隔离且不覆盖内置 Gode MCP 网关"
				}
			} else {
				srv.Builtin = true
				srv.Scope = "builtin"
				srv.AuthMode = MCPAuthInternal
			}
		}
		if srv.ProjectRoot == "" && (srv.Scope == "project" || srv.Scope == "local") {
			srv.ProjectRoot = s.WorkspaceRoot
		}
		if srv.Builtin {
			hasBuiltin = true
		}

		k := mcpServerMatchKey{builtin: srv.Builtin, conflict: srv.ReservedConflict, name: srv.Name}
		old, hadOld := prevByKey[k]
		sameNode := hadOld &&
			(old.Scope == "" || srv.Scope == "" || old.Scope == srv.Scope) &&
			(old.ConfigPath == "" || srv.ConfigPath == "" || cleanPathForCompare(old.ConfigPath) == cleanPathForCompare(srv.ConfigPath)) &&
			(old.Transport == "" || srv.Transport == "" || old.Transport == srv.Transport)

		if !sameNode {
			srv.ConfigRev = m.mcpCfgRev.Add(1)
			srv.configSourceRev = m.mcpCfgRev.Add(1)
			srv.AuthOp = nil
			if isMCPErrorStatus(srv.Status) {
				srv.IncidentSeq = m.mcpIncidentSeq.Add(1)
			}
		} else {
			if srv.Scope == "" {
				srv.Scope = old.Scope
			}
			if srv.Transport == "" {
				srv.Transport = old.Transport
			}
			if srv.ConfigPath == "" {
				srv.ConfigPath = old.ConfigPath
			}
			if srv.ProjectRoot == "" {
				srv.ProjectRoot = old.ProjectRoot
			}
			if srv.AuthMode == "" {
				srv.AuthMode = old.AuthMode
			}
			if old.ConfigRev == 0 {
				srv.ConfigRev = m.mcpCfgRev.Add(1)
			} else {
				srv.ConfigRev = old.ConfigRev
			}
			srv.configSourceRev = old.configSourceRev
			if srv.configSourceRev == 0 {
				srv.configSourceRev = m.mcpCfgRev.Add(1)
			}
			srv.IncidentSeq = old.IncidentSeq

			wasDisabled := old.DisabledInProject || old.Status == MCPStatusDisabled
			nowDisabled := srv.DisabledInProject || srv.Status == MCPStatusDisabled
			srv.pendingToggleOpID = 0
			if nowDisabled {
				srv.DisabledInProject = true
				srv.Status = MCPStatusDisabled
				srv.AuthOp = nil
				if !srv.entryDisabled && !srv.projectPolicyDisabled {
					srv.entryDisabled = old.entryDisabled
					srv.projectPolicyDisabled = old.projectPolicyDisabled
				}
				if !wasDisabled {
					srv.ConfigRev = m.mcpCfgRev.Add(1)
				}
			} else {
				srv.entryDisabled = false
				srv.projectPolicyDisabled = false
				if wasDisabled {
					srv.ConfigRev = m.mcpCfgRev.Add(1)
					srv.AuthOp = nil
				} else if old.AuthOp != nil {
					sameOriginOp := old.AuthOp.ProcInstanceID == procID &&
						old.AuthOp.BackendID == s.BackendID &&
						old.AuthOp.ConfigRev == srv.ConfigRev &&
						(old.AuthOp.NodeKey == mcpNodeKey(s.BackendID, srv, s.WorkspaceRoot) || (old.Scope == "" && old.ConfigPath == ""))
					if sameOriginOp {
						srv.AuthOp = old.AuthOp.clone()
					} else {
						srv.AuthOp = nil
					}
				}
				if preserveAuthPending && old.Status == MCPStatusAuthorizedPendingReload &&
					(srv.Status == MCPStatusConfiguredUnknown || srv.Status == MCPStatusPending) {
					srv.Status = MCPStatusAuthorizedPendingReload
				}
				if isMCPErrorStatus(srv.Status) && (old.Status != srv.Status || old.ErrorKind != srv.ErrorKind || srv.IncidentSeq == 0) {
					srv.IncidentSeq = m.mcpIncidentSeq.Add(1)
				}
			}
		}
		nextByKey[k] = srv
	}

	if !hasBuiltin {
		if kind == BackendACP {
			b := acpBuiltinGodeServerStatus(activeProc, acpAttached, acpTransport)
			if prevBuiltin != nil && prevBuiltin.ConfigRev != 0 {
				b.ConfigRev = prevBuiltin.ConfigRev
			} else {
				b.ConfigRev = m.mcpCfgRev.Add(1)
			}
			nextByKey[mcpServerMatchKey{builtin: true, name: b.Name}] = b
		} else if prevBuiltin != nil && (prev == nil || prev.ProcInstanceID == procID) {
			b := prevBuiltin.clone()
			if b.ConfigRev == 0 {
				b.ConfigRev = m.mcpCfgRev.Add(1)
			}
			nextByKey[mcpServerMatchKey{builtin: true, name: b.Name}] = b
		} else {
			status := MCPStatusPending
			if activeProc || kind == BackendOpenAICompat {
				status = MCPStatusConnected
			}
			b := builtinGodeServerStatus(status)
			b.ConfigRev = m.mcpCfgRev.Add(1)
			nextByKey[mcpServerMatchKey{builtin: true, name: b.Name}] = b
		}
	}

	servers := make([]MCPServerStatus, 0, len(nextByKey))
	for _, srv := range nextByKey {
		servers = append(servers, srv)
	}
	slices.SortFunc(servers, func(a, b MCPServerStatus) int {
		if a.Builtin != b.Builtin {
			if a.Builtin {
				return -1
			}
			return 1
		}
		if a.ReservedConflict != b.ReservedConflict {
			if a.ReservedConflict {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Name, b.Name)
	})

	snap := &MCPSessionSnapshot{
		SessionID:      s.ID,
		BackendID:      s.BackendID,
		BackendKind:    kind,
		ProcInstanceID: procID,
		ActiveProc:     activeProc,
		UpdatedAt:      time.Now(),
		SnapshotRev:    m.mcpSnapshotRev.Add(1),
		LastRefreshSeq: nextRefreshSeq,
		Servers:        servers,
		ACPCaps:        acpCaps,
		LastError:      sanitizeMCPOutput(lastErr),
	}
	m.mcpRuntime[s.ID] = snap
	return snap
}

// RefreshMCPStatus refreshes MCP runtime status for sessionID according to its
// active backend:
//   - Claude with active proc: queries live `mcp_status` over the control channel
//   - Claude without active proc: static read-only JSON fallback (zero subprocesses)
//   - Codex ACP: queries `codex mcp list --json` allowlist fields ("configured-unknown")
//   - Direct API / other ACP: reports built-in `gode` without faking Claude `mcp_status`
func (m *Manager) RefreshMCPStatus(ctx context.Context, sessionID string) (MCPSessionSnapshot, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return MCPSessionSnapshot{}, errors.New("缺少会话 ID")
	}
	reqSeq := m.mcpRefreshSeq.Add(1)

	m.mu.RLock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.RUnlock()
		return MCPSessionSnapshot{SessionID: sessionID}, fmt.Errorf("未找到会话 %q", sessionID)
	}
	origBackendID := rt.Session.BackendID
	origRoot := rt.Session.WorkspaceRoot
	origCleanRoot := cleanPathForCompare(origRoot)
	backend, kind, origProcID, origActive, acpCaps, _, _ := m.resolveMCPBackendInfoLocked(rt.Session)
	m.mu.RUnlock()

	refreshStaleLocked := func(curRT *SessionRuntime, curBackend Backend) bool {
		if curRT == nil || curRT.Session == nil {
			return true
		}
		if curRT.Session.BackendID != origBackendID || curBackend != backend {
			return true
		}
		if cleanPathForCompare(curRT.Session.WorkspaceRoot) != origCleanRoot {
			return true
		}
		if m.mcpRefreshSeqStaleLocked(sessionID, origBackendID, reqSeq) {
			return true
		}
		return false
	}

	switch typed := backend.(type) {
	case *ClaudeCLIBackend:
		if origActive && origProcID != "" {
			servers, afterProcID, err := typed.QueryMCPStatus(ctx, sessionID)
			if err == nil {
				m.mu.Lock()
				curRT := m.sessions[sessionID]
				var curSess *Session
				if curRT != nil {
					curSess = curRT.Session
				}
				curBackend, _, curProcID, curActive, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
				if refreshStaleLocked(curRT, curBackend) || !curActive || curProcID != origProcID || (afterProcID != "" && afterProcID != origProcID) {
					snap := m.mcpSnapshotLocked(sessionID)
					m.mu.Unlock()
					return snap, nil
				}
				snap := m.foldMCPServersLocked(curRT.Session, servers, "", false, reqSeq).clone()
				m.mu.Unlock()
				m.notify()
				return snap, nil
			}
			if !errors.Is(err, ErrNoActiveClaudeProc) {
				m.mu.Lock()
				curRT := m.sessions[sessionID]
				var curSess *Session
				if curRT != nil {
					curSess = curRT.Session
				}
				curBackend, _, curProcID, curActive, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
				if refreshStaleLocked(curRT, curBackend) || !curActive || curProcID != origProcID || (afterProcID != "" && afterProcID != origProcID) {
					snap := m.mcpSnapshotLocked(sessionID)
					m.mu.Unlock()
					return snap, err
				}
				if s := m.mcpRuntime[sessionID]; s != nil && s.BackendID == origBackendID {
					s.LastError = sanitizeMCPOutput(err.Error())
					s.UpdatedAt = time.Now()
					s.SnapshotRev = m.mcpSnapshotRev.Add(1)
					s.LastRefreshSeq = reqSeq
				}
				snap := m.mcpSnapshotLocked(sessionID)
				m.mu.Unlock()
				m.notify()
				return snap, err
			}
		}
		// Static read-only fallback when no live Claude process exists.
		staticServers, readErr := ReadStaticClaudeMCPServers(m.mcpHomePath(), origRoot)
		if m.mcpStaticReadHook != nil {
			m.mcpStaticReadHook()
		}
		m.mu.Lock()
		curRT := m.sessions[sessionID]
		var curSess *Session
		if curRT != nil {
			curSess = curRT.Session
		}
		curBackend, _, _, curActive, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
		if refreshStaleLocked(curRT, curBackend) || curActive {
			// Drop static fallback if backend/root/seq changed OR a live proc started concurrently.
			snap := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			return snap, nil
		}
		errStr := ""
		if readErr != nil {
			errStr = readErr.Error()
		}
		snap := m.foldMCPServersLocked(curRT.Session, staticServers, errStr, true, reqSeq).clone()
		m.mu.Unlock()
		m.notify()
		return snap, readErr

	case *ACPBackend:
		if typed.IsCodexAdapter() {
			servers, err := QueryCodexMCPConfigList(ctx, m.codexBinPath(), origRoot, nil)
			m.mu.Lock()
			curRT := m.sessions[sessionID]
			var curSess *Session
			if curRT != nil {
				curSess = curRT.Session
			}
			curBackend, _, _, _, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
			if refreshStaleLocked(curRT, curBackend) {
				snap := m.mcpSnapshotLocked(sessionID)
				m.mu.Unlock()
				return snap, err
			}
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			var snap MCPSessionSnapshot
			if err == nil {
				snap = m.foldMCPServersLocked(curRT.Session, servers, "", true, reqSeq).clone()
			} else {
				var existing []MCPServerStatus
				if prev := m.mcpRuntime[sessionID]; prev != nil && prev.BackendID == origBackendID {
					existing = prev.Servers
				}
				snap = m.foldMCPServersLocked(curRT.Session, existing, errStr, true, reqSeq).clone()
			}
			m.mu.Unlock()
			m.notify()
			return snap, err
		}
		m.mu.Lock()
		curRT := m.sessions[sessionID]
		var curSess *Session
		if curRT != nil {
			curSess = curRT.Session
		}
		curBackend, _, _, _, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
		if refreshStaleLocked(curRT, curBackend) {
			snap := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			if curRT == nil || curRT.Session == nil {
				return MCPSessionSnapshot{SessionID: sessionID, ACPCaps: acpCaps}, nil
			}
			return snap, nil
		}
		snap := m.foldMCPServersLocked(curRT.Session, nil, "", false, reqSeq).clone()
		m.mu.Unlock()
		m.notify()
		return snap, nil

	default:
		// OpenAI-compatible Direct API (or unknown): never fake Claude mcp_status.
		m.mu.Lock()
		curRT := m.sessions[sessionID]
		var curSess *Session
		if curRT != nil {
			curSess = curRT.Session
		}
		curBackend, _, _, _, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
		if refreshStaleLocked(curRT, curBackend) {
			snap := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			if curRT == nil || curRT.Session == nil {
				return MCPSessionSnapshot{SessionID: sessionID, BackendID: origBackendID, BackendKind: kind}, nil
			}
			return snap, nil
		}
		snap := m.foldMCPServersLocked(curRT.Session, []MCPServerStatus{builtinGodeServerStatus(MCPStatusConnected)}, "", false, reqSeq).clone()
		m.mu.Unlock()
		m.notify()
		return snap, nil
	}
}

// ReconnectMCP reconnects an MCP server on Claude (by serverName) or reloads
// all Codex MCP servers on Codex ACP (ONLY when serverName is empty).
// Passing a non-empty serverName on Codex ACP is refused with zero side effects.
func (m *Manager) ReconnectMCP(ctx context.Context, sessionID, serverName string) (MCPSessionSnapshot, string, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return MCPSessionSnapshot{}, "", errors.New("缺少会话 ID")
	}
	target := strings.TrimSpace(serverName)

	m.mu.RLock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.RUnlock()
		return MCPSessionSnapshot{SessionID: sessionID}, "", fmt.Errorf("未找到会话 %q", sessionID)
	}
	backendID := rt.Session.BackendID
	origCleanRoot := cleanPathForCompare(rt.Session.WorkspaceRoot)
	backend, kind, procID, _, _, _, _ := m.resolveMCPBackendInfoLocked(rt.Session)
	snapNow := m.mcpSnapshotLocked(sessionID)
	var targetSrv MCPServerStatus
	var foundSrv bool
	if target != "" {
		for _, srv := range snapNow.Servers {
			if srv.Name == target && !srv.Builtin {
				targetSrv = srv
				foundSrv = true
				break
			}
		}
		if !foundSrv {
			for _, srv := range snapNow.Servers {
				if srv.Name == target {
					targetSrv = srv
					foundSrv = true
					break
				}
			}
		}
		if !foundSrv {
			targetSrv = MCPServerStatus{Name: target}
		}
	}
	origTargetCfgRev := targetSrv.ConfigRev
	reqSeq := m.mcpRefreshSeq.Add(1)
	m.mu.RUnlock()

	if ok, reason := CheckMCPActionCapability(targetSrv, kind, "reconnect"); !ok {
		return snapNow, "", errors.New(reason)
	}

	switch typed := backend.(type) {
	case *ACPBackend:
		if target != "" {
			return snapNow, "", errors.New("Codex ACP 的 /mcp reconnect 不接收服务名，请使用无参 /mcp reconnect 重载全部 MCP")
		}
		if !typed.IsCodexAdapter() {
			return snapNow, "", errors.New("当前 ACP 适配器不支持原生 /mcp reconnect 重载")
		}
		respText, err := typed.ReloadMCP(ctx, sessionID)
		if err != nil {
			m.mu.Lock()
			errApplied := false
			if !m.mcpRefreshSeqStaleLocked(sessionID, backendID, reqSeq) {
				if curRT := m.sessions[sessionID]; curRT != nil && curRT.Session != nil && curRT.Session.BackendID == backendID {
					if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
						curSnap.LastError = sanitizeMCPOutput(err.Error())
						m.touchMCPSnapshotLocked(curSnap)
						errApplied = true
					}
				}
			}
			updated := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			if errApplied {
				m.notify()
			}
			return updated, "", err
		}
		shared := typed.sessionsSharingProc(procID)
		if !slices.Contains(shared, sessionID) {
			shared = append(shared, sessionID)
		}
		m.mu.Lock()
		for _, sid := range shared {
			sSnap := m.mcpRuntime[sid]
			if sSnap == nil || sSnap.BackendID != backendID {
				continue
			}
			// F4: If a config change invalidated sid AFTER this reload started, keep
			// NeedsReload intact rather than clearing it with an older reload response.
			if m.mcpRefreshSeqStaleLocked(sid, backendID, reqSeq) {
				continue
			}
			// Codex /mcp reconnect returns adapter text without structured tool discovery;
			// keep external servers honestly at configured-unknown rather than faking connected.
			for i := range sSnap.Servers {
				st := sSnap.Servers[i].Status
				if st == MCPStatusAuthorizedPendingReload || st == MCPStatusNeedsReload {
					sSnap.Servers[i].Status = MCPStatusConfiguredUnknown
				}
			}
			sSnap.LastError = ""
			m.touchMCPSnapshotLocked(sSnap)
		}
		updated := m.mcpSnapshotLocked(sessionID)
		m.mu.Unlock()
		m.notify()
		note := strings.TrimSpace(respText)
		if note == "" {
			note = "已向 Codex 发送 /mcp reconnect（运行态需后续工具调用确认）"
		}
		return updated, note, nil

	case *ClaudeCLIBackend:
		if target == "" {
			return snapNow, "", errors.New("请指定需要重连的 MCP 服务名")
		}
		if err := typed.ReconnectMCP(ctx, sessionID, target); err != nil {
			return snapNow, "", err
		}
		servers, afterProcID, qErr := typed.QueryMCPStatus(ctx, sessionID)
		m.mu.Lock()
		curRT := m.sessions[sessionID]
		var curSess *Session
		if curRT != nil {
			curSess = curRT.Session
		}
		curBackend, _, curProcID, curActive, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
		originValid := curRT != nil && curRT.Session != nil &&
			curRT.Session.BackendID == backendID &&
			curBackend == backend &&
			cleanPathForCompare(curRT.Session.WorkspaceRoot) == origCleanRoot &&
			curActive &&
			(procID == "" || curProcID == procID) &&
			(afterProcID == "" || procID == "" || afterProcID == procID)
		if !originValid {
			updated := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			return updated, "", errors.New("会话后端或进程已变更，重连结果已过期")
		}
		// F4: Reject folding stale QueryMCPStatus results if config/node revisions advanced mid-flight.
		configStale := m.mcpRefreshSeqStaleLocked(sessionID, backendID, reqSeq)
		if !configStale && foundSrv && origTargetCfgRev > 0 {
			if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
				var foundCur bool
				for _, cs := range curSnap.Servers {
					if cs.Name == target && !cs.Builtin && !cs.ReservedConflict {
						foundCur = true
						if cs.ConfigRev != origTargetCfgRev {
							configStale = true
						}
						break
					}
				}
				if !foundCur {
					configStale = true
				}
			}
		}
		if configStale {
			updated := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			return updated, "", fmt.Errorf("%w: 重连期间 MCP 配置已变更，查询结果已过期", ErrStaleMCPOpBinding)
		}
		if qErr != nil {
			if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
				curSnap.LastError = sanitizeMCPOutput(qErr.Error())
				m.touchMCPSnapshotLocked(curSnap)
			}
			updated := m.mcpSnapshotLocked(sessionID)
			m.mu.Unlock()
			m.notify()
			return updated, "", fmt.Errorf("已发送重连请求，但查询 MCP 状态失败: %w", qErr)
		}
		updated := m.foldMCPServersLocked(curRT.Session, servers, "", false, reqSeq).clone()
		m.mu.Unlock()
		m.notify()

		for _, srv := range updated.Servers {
			if srv.Name == target && !srv.Builtin {
				if srv.Status == MCPStatusConnected {
					return updated, "已重新连接 MCP 服务 " + target, nil
				}
				if srv.ErrorDetail != "" {
					return updated, "", fmt.Errorf("MCP 服务 %s 重连后未恢复连接（当前状态：%s，详情：%s）", target, srv.Status, srv.ErrorDetail)
				}
				return updated, "", fmt.Errorf("MCP 服务 %s 重连后未恢复连接（当前状态：%s）", target, srv.Status)
			}
		}
		return updated, "", fmt.Errorf("重连后状态列表中未找到 MCP 服务 %s", target)

	default:
		return snapNow, "", errors.New("当前后端不支持 MCP 重连操作")
	}
}

// ToggleMCP enables or disables an external MCP server for the session's project.
// On Claude Code, the state change is broadcast to all Claude sessions sharing
// the same WorkspaceRoot (strictly isolating other projects). On Codex ACP,
// toggle-disable is rejected cleanly in M1 (deferred to M2 safe TOML writer).
func (m *Manager) ToggleMCP(ctx context.Context, sessionID, serverName string, enabled bool) (MCPSessionSnapshot, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return MCPSessionSnapshot{}, errors.New("缺少会话 ID")
	}
	target := strings.TrimSpace(serverName)

	m.mu.Lock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.Unlock()
		return MCPSessionSnapshot{SessionID: sessionID}, fmt.Errorf("未找到会话 %q", sessionID)
	}
	backendID := rt.Session.BackendID
	workspaceRoot := rt.Session.WorkspaceRoot
	backend, kind, origProcID, _, _, _, _ := m.resolveMCPBackendInfoLocked(rt.Session)
	snapNow := m.mcpSnapshotLocked(sessionID)
	targetSrv := MCPServerStatus{Name: target}
	for _, srv := range snapNow.Servers {
		if srv.Name == target {
			targetSrv = srv
			if !srv.Builtin {
				break
			}
		}
	}
	if ok, reason := CheckMCPActionCapability(targetSrv, kind, "toggle-disable"); !ok {
		m.mu.Unlock()
		return snapNow, errors.New(reason)
	}

	cb, ok := backend.(*ClaudeCLIBackend)
	if !ok || cb == nil {
		m.mu.Unlock()
		return snapNow, errors.New("当前后端不支持项目级停用/启用 MCP 服务")
	}

	// Before releasing m.mu for the mcp_toggle RPC, immediately mark the target
	// server locally as disabled (when disabling) so concurrent auth/reconnect
	// operations are blocked while the toggle RPC is in flight.
	var (
		preToggleMutated    bool
		preToggleRev        uint64
		origConfigSourceRev uint64
		toggleOpID          uint64
		prevState           MCPServerStatus
	)
	if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
		for i := range curSnap.Servers {
			srv := &curSnap.Servers[i]
			if srv.Name != target || srv.Builtin || srv.ReservedConflict {
				continue
			}
			if srv.configSourceRev == 0 {
				srv.configSourceRev = m.mcpCfgRev.Add(1)
			}
			origConfigSourceRev = srv.configSourceRev
			prevState = srv.clone()
			toggleOpID = m.mcpOpSeq.Add(1)
			srv.pendingToggleOpID = toggleOpID
			if !enabled {
				srv.DisabledInProject = true
				srv.projectPolicyDisabled = true
				srv.Status = MCPStatusDisabled
				srv.AuthOp = nil
				srv.ConfigRev = m.mcpCfgRev.Add(1)
				preToggleRev = srv.ConfigRev
				m.touchMCPSnapshotLocked(curSnap)
				preToggleMutated = true
			} else if srv.AuthOp != nil {
				srv.AuthOp = nil
				m.touchMCPSnapshotLocked(curSnap)
			}
			break
		}
	}
	expectedTargetRev := prevState.ConfigRev
	if preToggleMutated {
		expectedTargetRev = preToggleRev
	}
	reqSeq := m.mcpRefreshSeq.Add(1)
	m.mu.Unlock()
	if preToggleMutated {
		m.notify()
	}

	if err := cb.ToggleMCP(ctx, sessionID, target, enabled); err != nil {
		m.mu.Lock()
		rolledBack := false
		if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
			for i := range curSnap.Servers {
				srv := &curSnap.Servers[i]
				if srv.Name == target && !srv.Builtin && !srv.ReservedConflict && srv.pendingToggleOpID == toggleOpID {
					srv.pendingToggleOpID = 0
					if preToggleMutated && srv.ConfigRev == preToggleRev {
						// Restore visible state on RPC failure while keeping ConfigRev bumped
						// so any AuthOp invalidated during the attempted disable stays invalid.
						srv.DisabledInProject = prevState.DisabledInProject
						srv.entryDisabled = prevState.entryDisabled
						srv.projectPolicyDisabled = prevState.projectPolicyDisabled
						srv.Status = prevState.Status
						srv.ErrorKind = prevState.ErrorKind
						srv.ErrorDetail = prevState.ErrorDetail
						srv.MissingScopes = slices.Clone(prevState.MissingScopes)
						srv.Tools = slices.Clone(prevState.Tools)
						rolledBack = true
					}
					break
				}
			}
			if rolledBack {
				curSnap.LastError = sanitizeMCPOutput(err.Error())
				m.touchMCPSnapshotLocked(curSnap)
			}
		}
		updated := m.mcpSnapshotLocked(sessionID)
		m.mu.Unlock()
		if rolledBack {
			m.notify()
		}
		return updated, err
	}

	servers, afterProcID, qErr := cb.QueryMCPStatus(ctx, sessionID)
	cleanRoot := cleanPathForCompare(workspaceRoot)
	actionLbl := "停用"
	if enabled {
		actionLbl = "启用"
	}

	m.mu.Lock()
	curRT := m.sessions[sessionID]
	var curSess *Session
	if curRT != nil {
		curSess = curRT.Session
	}
	curBackend, _, curProcID, curActive, _, _, _ := m.resolveMCPBackendInfoLocked(curSess)
	originValid := curRT != nil && curRT.Session != nil &&
		curRT.Session.BackendID == backendID &&
		curBackend == backend &&
		cleanPathForCompare(curRT.Session.WorkspaceRoot) == cleanRoot &&
		curActive &&
		(origProcID == "" || curProcID == origProcID) &&
		(afterProcID == "" || origProcID == "" || afterProcID == origProcID)

	configStale := m.mcpRefreshSeqStaleLocked(sessionID, backendID, reqSeq)
	if !configStale && expectedTargetRev > 0 {
		if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
			var foundCur bool
			for _, cs := range curSnap.Servers {
				if cs.Name == target && !cs.Builtin && !cs.ReservedConflict {
					foundCur = true
					if cs.ConfigRev != expectedTargetRev {
						configStale = true
					}
					break
				}
			}
			if !foundCur {
				configStale = true
			}
		}
	}

	if !originValid || configStale {
		// H4 & I3: If origin is still valid and a newer RefreshMCPStatus on this exact live
		// process already confirmed our requested toggle (clearing pendingToggleOpID while
		// configSourceRev is UNCHANGED — proving ZERO config/node mutation occurred!),
		// finish the same-project sibling broadcast and return success instead of stranding
		// sibling sessions or showing a false error. Any config change bumps configSourceRev
		// so both disable AND enable reject stale confirmation and skip broadcast!
		if originValid && configStale {
			if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
				for _, cs := range curSnap.Servers {
					if cs.Name != target || cs.Builtin || cs.ReservedConflict {
						continue
					}
					actualDisabled := cs.DisabledInProject || cs.Status == MCPStatusDisabled
					sameConfigSource := origConfigSourceRev > 0 && cs.configSourceRev == origConfigSourceRev
					confirmedByNewerRefresh := cs.pendingToggleOpID == 0 && sameConfigSource &&
						((!enabled && actualDisabled && (expectedTargetRev == 0 || cs.ConfigRev == expectedTargetRev)) ||
							(enabled && !actualDisabled && cs.Status == MCPStatusConnected))
					if confirmedByNewerRefresh {
						for otherID, otherRT := range m.sessions {
							if otherID == sessionID || otherRT == nil || otherRT.Session == nil {
								continue
							}
							if otherRT.Session.BackendKind != BackendClaudeCLI && otherRT.Session.BackendID != backendID {
								continue
							}
							if cleanPathForCompare(otherRT.Session.WorkspaceRoot) != cleanRoot {
								continue
							}
							if otherSnap := m.mcpRuntime[otherID]; otherSnap != nil {
								m.applyProjectToggleLocked(otherSnap, target, enabled, false)
							}
						}
						updated := m.mcpSnapshotLocked(sessionID)
						m.mu.Unlock()
						m.notify()
						return updated, nil
					}
					break
				}
			}
		}

		// G4: Distinguish RPC-origin invalidation from superseded refreshes.
		// If a newer RefreshMCPStatus already confirmed the disabled state (clearing
		// pendingToggleOpID while keeping the same ConfigRev), NEVER roll back to
		// pre-toggle connected state or stale tools!
		rolledBack := false
		if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
			for i := range curSnap.Servers {
				srv := &curSnap.Servers[i]
				if srv.Name == target && !srv.Builtin && !srv.ReservedConflict && srv.pendingToggleOpID == toggleOpID {
					srv.pendingToggleOpID = 0
					if preToggleMutated && srv.ConfigRev == preToggleRev {
						if !originValid {
							srv.DisabledInProject = prevState.DisabledInProject
							srv.entryDisabled = prevState.entryDisabled
							srv.projectPolicyDisabled = prevState.projectPolicyDisabled
							srv.Status = prevState.Status
							srv.ErrorKind = prevState.ErrorKind
							srv.ErrorDetail = prevState.ErrorDetail
							srv.MissingScopes = slices.Clone(prevState.MissingScopes)
							srv.Tools = slices.Clone(prevState.Tools)
						} else {
							// Toggle RPC succeeded on a live proc, but an unrelated concurrent
							// refresh/incident invalidated this requery before confirmation.
							// Do NOT falsely claim old connected + tools; mark NeedsReload.
							srv.DisabledInProject = prevState.DisabledInProject
							srv.entryDisabled = prevState.entryDisabled
							srv.projectPolicyDisabled = prevState.projectPolicyDisabled
							srv.Status = MCPStatusNeedsReload
							srv.Tools = nil
						}
						rolledBack = true
					}
					break
				}
			}
			if rolledBack {
				m.touchMCPSnapshotLocked(curSnap)
			}
		}
		updated := m.mcpSnapshotLocked(sessionID)
		m.mu.Unlock()
		if rolledBack {
			m.notify()
		}
		if !originValid {
			return updated, fmt.Errorf("%w: 会话后端或进程已变更，MCP %s结果已过期", ErrStaleMCPOpBinding, actionLbl)
		}
		return updated, fmt.Errorf("%w: MCP 状态或配置在%s复查期间已更新，旧复查结果已忽略", ErrStaleMCPOpBinding, actionLbl)
	}

	if qErr != nil {
		if curSnap := m.mcpRuntime[sessionID]; curSnap != nil && curSnap.BackendID == backendID {
			for i := range curSnap.Servers {
				srv := &curSnap.Servers[i]
				if srv.Name == target && !srv.Builtin && !srv.ReservedConflict &&
					srv.pendingToggleOpID == toggleOpID {
					srv.pendingToggleOpID = 0
					if preToggleMutated && srv.ConfigRev == preToggleRev {
						// Do not claim confirmed disabled when post-toggle status query failed.
						srv.DisabledInProject = prevState.DisabledInProject
						srv.entryDisabled = prevState.entryDisabled
						srv.projectPolicyDisabled = prevState.projectPolicyDisabled
						srv.Status = MCPStatusNeedsReload
						srv.Tools = nil
					}
					break
				}
			}
			curSnap.LastError = sanitizeMCPOutput(qErr.Error())
			m.touchMCPSnapshotLocked(curSnap)
		}
		updated := m.mcpSnapshotLocked(sessionID)
		m.mu.Unlock()
		m.notify()
		return updated, fmt.Errorf("已发送 MCP %s 请求，但状态复查失败: %w", actionLbl, qErr)
	}

	// Verify the target server is present in authoritative mcp_status AND its
	// disabled state matches the requested toggle before broadcasting completion.
	var (
		foundTarget      bool
		reportedTarget   MCPServerStatus
		targetMatchesReq bool
	)
	for _, srv := range servers {
		if srv.Name == target && !srv.Builtin && !srv.ReservedConflict {
			foundTarget = true
			reportedTarget = srv
			actualDisabled := srv.DisabledInProject || srv.Status == MCPStatusDisabled
			targetMatchesReq = actualDisabled == !enabled
			break
		}
	}
	if !foundTarget || !targetMatchesReq {
		var mismatchMsg string
		if !foundTarget {
			mismatchMsg = fmt.Sprintf("已发送 MCP %s 请求，但状态复查未返回服务 %s（状态待确认）", actionLbl, target)
		} else {
			mismatchMsg = fmt.Sprintf("已发送 MCP %s 请求，但服务 %s 实际状态仍为 %s（状态待确认）", actionLbl, target, reportedTarget.Status)
		}
		m.foldMCPServersLocked(curRT.Session, servers, mismatchMsg, false, reqSeq)
		updated := m.mcpSnapshotLocked(sessionID)
		m.mu.Unlock()
		m.notify()
		return updated, errors.New(mismatchMsg)
	}

	// Verified: fold authoritative server list directly (for disable, preToggleRev
	// is preserved without a second ConfigRev bump; for enable, fold bumps once)
	// and broadcast to sibling Claude sessions in the exact same WorkspaceRoot.
	m.foldMCPServersLocked(curRT.Session, servers, "", false, reqSeq)
	for otherID, otherRT := range m.sessions {
		if otherID == sessionID || otherRT == nil || otherRT.Session == nil {
			continue
		}
		if otherRT.Session.BackendKind != BackendClaudeCLI && otherRT.Session.BackendID != backendID {
			continue
		}
		if cleanPathForCompare(otherRT.Session.WorkspaceRoot) != cleanRoot {
			continue
		}
		if otherSnap := m.mcpRuntime[otherID]; otherSnap != nil {
			m.applyProjectToggleLocked(otherSnap, target, enabled, false)
		}
	}
	updated := m.mcpSnapshotLocked(sessionID)
	m.mu.Unlock()
	m.notify()
	return updated, nil
}

func (m *Manager) applyProjectToggleLocked(snap *MCPSessionSnapshot, serverName string, enabled bool, isOrigin bool) {
	if snap == nil {
		return
	}
	for i := range snap.Servers {
		srv := &snap.Servers[i]
		if srv.Name != serverName || srv.Builtin || srv.ReservedConflict {
			continue
		}
		if !enabled {
			changed := !srv.DisabledInProject || srv.Status != MCPStatusDisabled || srv.AuthOp != nil
			srv.DisabledInProject = true
			srv.projectPolicyDisabled = true
			srv.pendingToggleOpID = 0
			srv.Status = MCPStatusDisabled
			srv.AuthOp = nil
			if changed {
				srv.ConfigRev = m.mcpCfgRev.Add(1)
			}
		} else {
			changed := srv.DisabledInProject || srv.Status == MCPStatusDisabled
			srv.DisabledInProject = false
			srv.entryDisabled = false
			srv.projectPolicyDisabled = false
			srv.pendingToggleOpID = 0
			if !isOrigin && srv.Status == MCPStatusDisabled {
				if snap.ActiveProc {
					srv.Status = MCPStatusNeedsReload
				} else {
					srv.Status = MCPStatusPending
				}
			} else if srv.Status == MCPStatusDisabled {
				srv.Status = MCPStatusPending
			}
			if changed {
				srv.ConfigRev = m.mcpCfgRev.Add(1)
			}
		}
		m.touchMCPSnapshotLocked(snap)
		break
	}
}

// BeginMCPAuth validates action capability, records an in-flight MCPOpBinding
// anchored to the current session/backend/proc/node/configRev, and returns the
// binding, direct CLI argv (`claude/codex mcp login <name>`), and workDir.
// CLI binary discovery (`exec.LookPath` / `os.Stat`) runs strictly outside m.mu.
func (m *Manager) BeginMCPAuth(sessionID, serverName string, viaTerminal bool) (MCPOpBinding, []string, string, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return MCPOpBinding{}, nil, "", errors.New("缺少会话 ID")
	}
	target := strings.TrimSpace(serverName)
	if target == "" {
		return MCPOpBinding{}, nil, "", errors.New("请指定需要授权的 MCP 服务名")
	}

	// Phase 1: read session/backend metadata and pre-validate under RLock.
	m.mu.RLock()
	rt := m.sessions[sessionID]
	if rt == nil || rt.Session == nil {
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到会话 %q", sessionID)
	}
	s := rt.Session
	backendID := s.BackendID
	backend, kind, _, _, _, _, _ := m.resolveMCPBackendInfoLocked(s)
	if backend == nil {
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到 AI 后端 %q", backendID)
	}
	snap := m.mcpRuntime[sessionID]
	if snap == nil || snap.BackendID != backendID {
		if ok, reason := CheckMCPActionCapability(MCPServerStatus{Name: target}, kind, "auth"); !ok {
			m.mu.RUnlock()
			return MCPOpBinding{}, nil, "", errors.New(reason)
		}
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到名为 %q 的 MCP 服务，请先刷新 MCP 状态", target)
	}
	srvIdx := -1
	for i := range snap.Servers {
		if snap.Servers[i].Name == target {
			srvIdx = i
			if !snap.Servers[i].Builtin {
				break
			}
		}
	}
	if srvIdx < 0 {
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到名为 %q 的 MCP 服务，请先刷新 MCP 状态", target)
	}
	srvSnapshot := snap.Servers[srvIdx]
	if ok, reason := CheckMCPActionCapability(srvSnapshot, kind, "auth"); !ok {
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", errors.New(reason)
	}
	var (
		isClaude        bool
		claudeCustomBin string
		isCodex         bool
		codexOverride   string
	)
	switch typed := backend.(type) {
	case *ClaudeCLIBackend:
		isClaude = true
		claudeCustomBin = typed.customBinaryPath()
	case *ACPBackend:
		if !typed.IsCodexAdapter() {
			m.mu.RUnlock()
			return MCPOpBinding{}, nil, "", errors.New("当前 ACP 适配器不支持 CLI MCP 登录")
		}
		isCodex = true
		codexOverride = m.mcpCodexBin
	default:
		m.mu.RUnlock()
		return MCPOpBinding{}, nil, "", errors.New("当前后端不支持外部 MCP 授权")
	}
	m.mu.RUnlock()

	// Phase 2: resolve CLI binary path and construct argv OUTSIDE m.mu.
	var (
		argv []string
		err  error
	)
	if isClaude {
		bin := ResolveClaudeMCPBinary(claudeCustomBin)
		argv, err = ClaudeMCPLoginCommand(bin, srvSnapshot.Name)
	} else if isCodex {
		bin := strings.TrimSpace(codexOverride)
		if bin == "" {
			bin = ResolveCodexMCPBinary()
		}
		argv, err = CodexMCPLoginCommand(bin, srvSnapshot.Name)
	}
	if err != nil {
		return MCPOpBinding{}, nil, "", err
	}

	// Phase 3: re-validate under m.mu.Lock() and anchor MCPOpBinding atomically.
	m.mu.Lock()
	rt2 := m.sessions[sessionID]
	if rt2 == nil || rt2.Session == nil {
		m.mu.Unlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到会话 %q", sessionID)
	}
	s2 := rt2.Session
	backend2, kind2, procID, _, _, _, _ := m.resolveMCPBackendInfoLocked(s2)
	if backend2 == nil || backend2 != backend || s2.BackendID != backendID {
		m.mu.Unlock()
		return MCPOpBinding{}, nil, "", errors.New("会话后端已变更，请重新发起 MCP 授权")
	}
	snap2 := m.mcpRuntime[sessionID]
	if snap2 == nil || snap2.BackendID != s2.BackendID {
		m.mu.Unlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到名为 %q 的 MCP 服务，请先刷新 MCP 状态", target)
	}
	srvIdx2 := -1
	for i := range snap2.Servers {
		if snap2.Servers[i].Name == target {
			srvIdx2 = i
			if !snap2.Servers[i].Builtin {
				break
			}
		}
	}
	if srvIdx2 < 0 {
		m.mu.Unlock()
		return MCPOpBinding{}, nil, "", fmt.Errorf("未找到名为 %q 的 MCP 服务，请先刷新 MCP 状态", target)
	}
	srv := &snap2.Servers[srvIdx2]
	if ok, reason := CheckMCPActionCapability(*srv, kind2, "auth"); !ok {
		m.mu.Unlock()
		return MCPOpBinding{}, nil, "", errors.New(reason)
	}

	if srv.ConfigRev == 0 {
		srv.ConfigRev = m.mcpCfgRev.Add(1)
	}
	binding := MCPOpBinding{
		OpSeq:          m.mcpOpSeq.Add(1),
		BackendID:      s2.BackendID,
		BackendKind:    kind2,
		SessionID:      sessionID,
		ProcInstanceID: procID,
		NodeKey:        mcpNodeKey(s2.BackendID, *srv, s2.WorkspaceRoot),
		ConfigRev:      srv.ConfigRev,
		Stage:          "browser",
		ViaTerminal:    viaTerminal,
		StartedAt:      time.Now(),
	}
	srv.AuthOp = binding.clone()
	m.touchMCPSnapshotLocked(snap2)
	workDir := s2.WorkspaceRoot
	m.mu.Unlock()

	m.notify()
	return binding, argv, workDir, nil
}

func (m *Manager) validateMCPBindingLocked(binding MCPOpBinding) (*Session, *MCPSessionSnapshot, int, Backend, string, string) {
	if binding.OpSeq == 0 || strings.TrimSpace(binding.SessionID) == "" {
		return nil, nil, -1, nil, "", "无效的 MCP 操作绑定"
	}
	rt := m.sessions[binding.SessionID]
	if rt == nil || rt.Session == nil {
		return nil, nil, -1, nil, "", "会话已删除，忽略过期授权回调"
	}
	s := rt.Session
	backend, kind, liveProcID, _, _, _, _ := m.resolveMCPBackendInfoLocked(s)
	if s.BackendID != binding.BackendID || (kind != "" && kind != binding.BackendKind) {
		return nil, nil, -1, nil, "", "会话后端已切换，忽略过期授权回调"
	}
	if backend == nil {
		return nil, nil, -1, nil, "", "目标后端已移除，忽略过期授权回调"
	}
	if liveProcID != binding.ProcInstanceID {
		return nil, nil, -1, nil, "", "后台 CLI 进程实例已变更，忽略过期授权回调"
	}
	snap := m.mcpRuntime[binding.SessionID]
	if snap == nil || snap.BackendID != binding.BackendID {
		return nil, nil, -1, nil, "", "MCP 运行时快照已失效，忽略过期授权回调"
	}
	for i := range snap.Servers {
		srv := snap.Servers[i]
		keyMatch := mcpNodeKey(binding.BackendID, srv, s.WorkspaceRoot) == binding.NodeKey
		enrichedMatch := srv.AuthOp != nil && srv.AuthOp.OpSeq == binding.OpSeq && srv.AuthOp.NodeKey == binding.NodeKey
		if !keyMatch && !enrichedMatch {
			continue
		}
		if srv.Builtin || srv.ReservedConflict {
			return nil, nil, -1, nil, "", "目标 MCP 节点受保护，忽略过期授权回调"
		}
		if srv.DisabledInProject || srv.Status == MCPStatusDisabled {
			return nil, nil, -1, nil, "", "目标 MCP 服务已停用，忽略过期授权回调"
		}
		if srv.ConfigRev != binding.ConfigRev {
			return nil, nil, -1, nil, "", "目标 MCP 配置版本已变更，忽略过期授权回调"
		}
		if srv.AuthOp == nil || srv.AuthOp.OpSeq != binding.OpSeq {
			return nil, nil, -1, nil, "", "授权操作已取消或被新操作替代，忽略过期回调"
		}
		return s, snap, i, backend, liveProcID, ""
	}
	return nil, nil, -1, nil, "", "目标 MCP 服务已移除，忽略过期授权回调"
}

// CompleteMCPAuth finishes an in-flight MCP login flow bound to binding.
// It validates binding before Step 1 and AGAIN after Step 2 (Claude live reconnect
// + status re-query) so stale callbacks after backend switch, disable, removal &
// re-add, session delete, or proc restart are always discarded cleanly.
func (m *Manager) CompleteMCPAuth(ctx context.Context, binding MCPOpBinding, exitCode int, cliErr error) (MCPSessionSnapshot, string, error) {
	return m.CompleteMCPAuthWithOutput(ctx, binding, exitCode, "", cliErr)
}

// CompleteMCPAuthWithOutput finishes an in-flight MCP login flow bound to binding,
// using sanitized CLI output to recognize claude.ai cloud connectors whose CLI exits 0
// immediately after opening the browser and auto-polling ReconnectMCP until browser
// authorization completes (no second click required).
func (m *Manager) CompleteMCPAuthWithOutput(ctx context.Context, binding MCPOpBinding, exitCode int, cliOutput string, cliErr error) (MCPSessionSnapshot, string, error) {
	if m == nil {
		return MCPSessionSnapshot{}, "", errors.New("AI 管理器未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	_, snap, srvIdx, backend, liveProcID, staleReason := m.validateMCPBindingLocked(binding)
	if staleReason != "" {
		cur := m.mcpSnapshotLocked(binding.SessionID)
		m.mu.Unlock()
		return cur, staleReason, fmt.Errorf("%w: %s", ErrStaleMCPOpBinding, staleReason)
	}

	srv := &snap.Servers[srvIdx]
	serverName := srv.Name

	if cliErr != nil || exitCode != 0 {
		srv.AuthOp = nil
		var note string
		var retErr error
		if errors.Is(cliErr, context.Canceled) {
			note = "已取消 MCP 授权"
			retErr = cliErr
		} else {
			srv.Status = MCPStatusAuthFailed
			if srv.ErrorKind == "" {
				srv.ErrorKind = MCPErrorOAuthExpired
			}
			detail := sanitizeMCPOutput(cliOutput)
			switch {
			case detail != "":
				srv.ErrorDetail = detail
				if exitCode > 0 {
					retErr = fmt.Errorf("MCP 登录失败 (exit %d): %s", exitCode, detail)
				} else {
					retErr = errors.New(detail)
				}
			case cliErr != nil:
				srv.ErrorDetail = sanitizeMCPOutput(cliErr.Error())
				retErr = cliErr
			default:
				srv.ErrorDetail = fmt.Sprintf("MCP 登录命令退出码 %d", exitCode)
				retErr = errors.New(srv.ErrorDetail)
			}
			srv.IncidentSeq = m.mcpIncidentSeq.Add(1)
			note = "MCP 授权失败：" + srv.ErrorDetail
		}
		m.touchMCPSnapshotLocked(snap)
		out := snap.clone()
		m.mu.Unlock()
		m.notify()
		return out, note, retErr
	}

	deferredCloudAuth := binding.BackendKind == BackendClaudeCLI && IsDeferredClaudeAIConnectorAuth(serverName, cliOutput)

	// Exit code 0 & nil cliErr:
	// Codex or Claude without an active subprocess -> mark authorized-pending-reload.
	if binding.BackendKind == BackendACP || liveProcID == "" {
		srv.AuthOp = nil
		srv.Status = MCPStatusAuthorizedPendingReload
		srv.ErrorKind = ""
		srv.ErrorDetail = ""
		srv.MissingScopes = nil
		m.touchMCPSnapshotLocked(snap)
		out := snap.clone()
		m.mu.Unlock()
		m.notify()
		if binding.BackendKind == BackendACP {
			return out, "已完成 Codex MCP 授权，请重载 Codex MCP 以生效", nil
		}
		if deferredCloudAuth {
			return out, "已在浏览器打开 claude.ai 授权页，完成授权后将在下次会话连接时生效", nil
		}
		return out, "已完成 Claude MCP 授权（当前无活跃会话进程，将在下次连接时加载）", nil
	}

	// Claude WITH active subprocess -> Step 2: verify via live ReconnectMCP + QueryMCPStatus.
	cb, ok := backend.(*ClaudeCLIBackend)
	if !ok || cb == nil {
		srv.AuthOp = nil
		srv.Status = MCPStatusAuthorizedPendingReload
		m.touchMCPSnapshotLocked(snap)
		out := snap.clone()
		m.mu.Unlock()
		m.notify()
		return out, "已完成 MCP 授权（待重载）", nil
	}
	srv.AuthOp.Stage = "verifying"
	step2TargetIncidentSeq := srv.IncidentSeq
	m.touchMCPSnapshotLocked(snap)
	step2InitialReqSeq := m.mcpRefreshSeq.Add(1)
	pollInterval := m.mcpDeferredPollInterval
	if pollInterval <= 0 {
		pollInterval = 2500 * time.Millisecond
	}
	pollTimeout := m.mcpDeferredPollTimeout
	if pollTimeout <= 0 {
		pollTimeout = 120 * time.Second
	}
	m.mu.Unlock()
	m.notify()

	recErr := cb.ReconnectMCP(ctx, binding.SessionID, serverName)

	// For claude.ai cloud connectors (`claude.ai Gendo`, `claude.ai Zoom for Claude`, etc.),
	// `claude mcp login` only opens the browser and exits 0 immediately before the user clicks
	// Allow. When the immediate ReconnectMCP returns `needs-auth`, keep AuthOp in stage
	// "awaiting_browser" and poll gently until browser authorization lands (no 2nd click needed!).
	deferredPollTimedOut := false
	if recErr != nil && isNeedsAuthReconnectErr(recErr) && deferredCloudAuth {
		m.mu.Lock()
		_, pSnap, pIdx, _, _, pStale := m.validateMCPBindingLocked(binding)
		canPoll := pStale == "" && pSnap.Servers[pIdx].IncidentSeq == step2TargetIncidentSeq
		if canPoll && pSnap.Servers[pIdx].AuthOp != nil {
			pSnap.Servers[pIdx].AuthOp.Stage = "awaiting_browser"
			m.touchMCPSnapshotLocked(pSnap)
		}
		m.mu.Unlock()
		if canPoll {
			m.notify()
			deadline := time.Now().Add(pollTimeout)
			for {
				wait := pollInterval
				if rem := time.Until(deadline); rem <= 0 {
					deferredPollTimedOut = true
					break
				} else if rem < wait {
					wait = rem
				}
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					m.mu.Lock()
					_, cSnap, cIdx, _, _, cStale := m.validateMCPBindingLocked(binding)
					if cStale == "" {
						cSnap.Servers[cIdx].AuthOp = nil
						m.touchMCPSnapshotLocked(cSnap)
					}
					cur := m.mcpSnapshotLocked(binding.SessionID)
					m.mu.Unlock()
					if cStale == "" {
						m.notify()
					}
					return cur, "已取消 MCP 授权", ctx.Err()
				case <-timer.C:
				}

				m.mu.Lock()
				_, pSnap2, pIdx2, _, _, pStale2 := m.validateMCPBindingLocked(binding)
				if pStale2 != "" {
					cur := m.mcpSnapshotLocked(binding.SessionID)
					m.mu.Unlock()
					return cur, pStale2, fmt.Errorf("%w: %s", ErrStaleMCPOpBinding, pStale2)
				}
				if pSnap2.Servers[pIdx2].IncidentSeq != step2TargetIncidentSeq {
					m.mu.Unlock()
					break
				}
				m.mu.Unlock()

				recErr = cb.ReconnectMCP(ctx, binding.SessionID, serverName)
				if recErr == nil {
					m.mu.Lock()
					if _, vSnap, vIdx, _, _, vStale := m.validateMCPBindingLocked(binding); vStale == "" && vSnap.Servers[vIdx].AuthOp != nil {
						vSnap.Servers[vIdx].AuthOp.Stage = "verifying"
						m.touchMCPSnapshotLocked(vSnap)
					}
					m.mu.Unlock()
					m.notify()
					break
				}
				if !isNeedsAuthReconnectErr(recErr) {
					break
				}
			}
		}
	}

	var (
		servers     []MCPServerStatus
		afterProcID string
		qErr        error
	)
	if recErr == nil {
		servers, afterProcID, qErr = cb.QueryMCPStatus(ctx, binding.SessionID)
	}

	// Step 2 re-validation: discard EVERYTHING if session/backend/proc/node/cfgRev changed mid-flight.
	m.mu.Lock()
	sess2, snap2, srvIdx2, _, _, staleReason2 := m.validateMCPBindingLocked(binding)
	if staleReason2 != "" || (afterProcID != "" && afterProcID != binding.ProcInstanceID) {
		if staleReason2 == "" {
			staleReason2 = "后台 CLI 进程在复查阶段已变更，忽略过期授权回调"
		}
		cur := m.mcpSnapshotLocked(binding.SessionID)
		m.mu.Unlock()
		return cur, staleReason2, fmt.Errorf("%w: %s", ErrStaleMCPOpBinding, staleReason2)
	}

	// G5, H5 & I4: Track whether target server A received a newer incident during Step 2
	// (either during ReconnectMCP/query #1 OR during re-query #2). If recErr==nil && qErr==nil
	// after query #1 and A mutated, run one fresh re-query while preserving step2InitialReqSeq.
	// ALWAYS protect a newer target incident BEFORE handling recErr or qErr so a query error
	// NEVER overwrites a freshly recorded 403/OAuth status back to NeedsReload/AuthFailed!
	requeried := false
	targetMutated := snap2.Servers[srvIdx2].IncidentSeq != step2TargetIncidentSeq
	if recErr == nil && qErr == nil && targetMutated {
		beforeRequeryIncidentSeq := snap2.Servers[srvIdx2].IncidentSeq
		requeried = true
		m.mu.Unlock()
		servers, afterProcID, qErr = cb.QueryMCPStatus(ctx, binding.SessionID)
		m.mu.Lock()
		sess2, snap2, srvIdx2, _, _, staleReason2 = m.validateMCPBindingLocked(binding)
		if staleReason2 != "" || (afterProcID != "" && afterProcID != binding.ProcInstanceID) {
			if staleReason2 == "" {
				staleReason2 = "后台 CLI 进程在复查阶段已变更，忽略过期授权回调"
			}
			cur := m.mcpSnapshotLocked(binding.SessionID)
			m.mu.Unlock()
			return cur, staleReason2, fmt.Errorf("%w: %s", ErrStaleMCPOpBinding, staleReason2)
		}
		if qErr != nil {
			// I4: Re-query #2 failed; keep targetMutated=true because incident(s) since
			// step2TargetIncidentSeq (including one from Query #1) were never superseded
			// by a successful fresh query!
			targetMutated = snap2.Servers[srvIdx2].IncidentSeq != step2TargetIncidentSeq
		} else {
			targetMutated = snap2.Servers[srvIdx2].IncidentSeq != beforeRequeryIncidentSeq
		}
	}

	srv2 := &snap2.Servers[srvIdx2]
	srv2.AuthOp = nil

	if targetMutated {
		// H5 & I4: Target A received a newer incident while Step 2 (or its re-query) was
		// in flight. Preserve A's exact newer Status/ErrorKind/MissingScopes/IncidentSeq
		// and all siblings untouched (even when recErr or qErr is non-nil!).
		diagErr := qErr
		if diagErr == nil {
			diagErr = recErr
		}
		if diagErr != nil {
			snap2.LastError = sanitizeMCPOutput(diagErr.Error())
		}
		m.touchMCPSnapshotLocked(snap2)
		out := snap2.clone()
		curStatus := srv2.Status
		curDetail := srv2.ErrorDetail
		m.mu.Unlock()
		m.notify()
		msg := fmt.Sprintf("CLI 授权已完成，但复查期间服务 %s 出现新的异常（当前状态：%s），连接尚未确认", serverName, curStatus)
		if curDetail != "" {
			msg += "（" + curDetail + "）"
		}
		if diagErr != nil {
			msg += "；复查错误：" + sanitizeMCPOutput(diagErr.Error())
			return out, msg, fmt.Errorf("%s: %w", msg, diagErr)
		}
		return out, msg, errors.New(msg)
	}

	if deferredPollTimedOut && recErr != nil && isNeedsAuthReconnectErr(recErr) {
		srv2.Status = MCPStatusNeedsAuth
		srv2.ErrorDetail = ""
		m.touchMCPSnapshotLocked(snap2)
		note := fmt.Sprintf("已在浏览器打开 %s 的 claude.ai 授权页，暂未检测到授权完成；在网页点完授权后点击重连即可", serverName)
		out := snap2.clone()
		m.mu.Unlock()
		m.notify()
		return out, note, ErrMCPAuthAwaitingBrowser
	}

	if recErr != nil {
		detail := sanitizeMCPOutput(recErr.Error())
		srv2.Status = MCPStatusAuthFailed
		srv2.ErrorDetail = detail
		srv2.IncidentSeq = m.mcpIncidentSeq.Add(1)
		m.touchMCPSnapshotLocked(snap2)
		note := "CLI 授权已完成，但会话重连验证失败：" + detail
		out := snap2.clone()
		m.mu.Unlock()
		m.notify()
		return out, note, recErr
	}

	if qErr != nil {
		lastErr := sanitizeMCPOutput(qErr.Error())
		srv2.Status = MCPStatusNeedsReload
		snap2.LastError = lastErr
		m.touchMCPSnapshotLocked(snap2)
		note := "CLI 授权与重连请求已发送，但状态复查失败：" + lastErr
		out := snap2.clone()
		m.mu.Unlock()
		m.notify()
		return out, note, qErr
	}

	var out MCPSessionSnapshot
	if (requeried || m.mcpRefreshSeqStaleLocked(binding.SessionID, binding.BackendID, step2InitialReqSeq)) && snap2 != nil {
		// G5 & H5: Another event updated the session (or triggered a target re-query) while
		// Step 2 was in flight. Merge ONLY target server A's refreshed status into the latest
		// snapshot so every sibling's status, tools, IncidentSeq, AuthOp, and removals remain
		// strictly untouched!
		foundTarget := false
		for _, inc := range servers {
			if inc.Builtin || inc.ReservedConflict || strings.TrimSpace(inc.Name) != serverName {
				continue
			}
			foundTarget = true
			merged := inc.clone()
			merged.Name = serverName
			if merged.Scope == "" {
				merged.Scope = srv2.Scope
			}
			if merged.Transport == "" {
				merged.Transport = srv2.Transport
			}
			if merged.ConfigPath == "" {
				merged.ConfigPath = srv2.ConfigPath
			}
			if merged.ProjectRoot == "" {
				merged.ProjectRoot = srv2.ProjectRoot
			}
			if merged.AuthMode == "" {
				merged.AuthMode = srv2.AuthMode
			}
			merged.ConfigRev = srv2.ConfigRev
			merged.configSourceRev = srv2.configSourceRev
			merged.AuthOp = nil
			merged.pendingToggleOpID = 0
			merged.IncidentSeq = srv2.IncidentSeq
			if isMCPErrorStatus(merged.Status) && (srv2.Status != merged.Status || srv2.ErrorKind != merged.ErrorKind || merged.IncidentSeq == 0) {
				merged.IncidentSeq = m.mcpIncidentSeq.Add(1)
			}
			snap2.Servers[srvIdx2] = merged
			break
		}
		if !foundTarget {
			srv2.Status = MCPStatusNeedsReload
			srv2.Tools = nil
			srv2.pendingToggleOpID = 0
		}
		m.touchMCPSnapshotLocked(snap2)
		out = snap2.clone()
	} else {
		updatedSnap := m.foldMCPServersLocked(sess2, servers, "", false, step2InitialReqSeq)
		out = updatedSnap.clone()
	}
	m.mu.Unlock()
	m.notify()
	for _, sItem := range out.Servers {
		if sItem.Name == serverName && !sItem.Builtin {
			if sItem.Status == MCPStatusConnected {
				return out, "已完成授权并重新连接 " + serverName, nil
			}
			msg := fmt.Sprintf("CLI 授权已完成，但当前会话未确认恢复连接：服务 %s 当前状态为 %s", serverName, sItem.Status)
			if sItem.ErrorDetail != "" {
				msg += "（" + sItem.ErrorDetail + "）"
			}
			return out, msg, errors.New(msg)
		}
	}
	msg := fmt.Sprintf("CLI 授权已完成，但当前会话未确认恢复连接：状态列表中未找到服务 %s", serverName)
	return out, msg, errors.New(msg)
}

// CancelMCPAuth clears an in-flight auth operation ONLY if the current AuthOp
// still matches binding.OpSeq, ensuring a late cancel never clears a newer op.
func (m *Manager) CancelMCPAuth(binding MCPOpBinding) {
	if m == nil || binding.OpSeq == 0 || strings.TrimSpace(binding.SessionID) == "" {
		return
	}
	changed := false
	m.mu.Lock()
	if snap := m.mcpRuntime[binding.SessionID]; snap != nil {
		for i := range snap.Servers {
			if snap.Servers[i].AuthOp != nil && snap.Servers[i].AuthOp.OpSeq == binding.OpSeq {
				snap.Servers[i].AuthOp = nil
				m.touchMCPSnapshotLocked(snap)
				changed = true
				break
			}
		}
	}
	m.mu.Unlock()
	if changed {
		m.notify()
	}
}

// RecordMCPAuthIncident records a new runtime MCP auth/permission error on
// sessionID, bumping IncidentSeq so new incidents are never swallowed by prior
// UI card dismissals.
func (m *Manager) RecordMCPAuthIncident(sessionID, serverName, errorKind, detail string, missingScopes []string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	changed := false
	m.mu.Lock()
	if rt := m.sessions[sessionID]; rt != nil && rt.Session != nil {
		changed = m.recordMCPAuthIncidentLocked(rt.Session, serverName, errorKind, detail, missingScopes)
	}
	m.mu.Unlock()
	if changed {
		m.notify()
	}
}

// NotifyMCPConfigFilesChanged notifies the AI Manager that external MCP config
// files for the given clients (or all clients when empty) were mutated on disk.
// Prefer NotifyMCPConfigNodesChanged when exact mutated server names are known
// so untouched sibling nodes keep their in-flight AuthOp intact.
func (m *Manager) NotifyMCPConfigFilesChanged(clientIDs ...string) {
	if m == nil {
		return
	}
	if len(clientIDs) == 0 {
		m.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{{}})
		return
	}
	changes := make([]MCPConfigNodeChange, 0, len(clientIDs))
	for _, cid := range clientIDs {
		if c := strings.TrimSpace(cid); c != "" {
			changes = append(changes, MCPConfigNodeChange{ClientID: c})
		}
	}
	if len(changes) == 0 {
		return
	}
	m.NotifyMCPConfigNodesChanged(changes)
}

func mcpScopePrecedence(scope string) int {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "user":
		return 1
	case "project":
		return 2
	case "local":
		return 3
	default:
		return 0
	}
}

func mcpChangeProjectRoot(ch MCPConfigNodeChange) string {
	if p := strings.TrimSpace(ch.ProjectRoot); p != "" {
		return cleanPathForCompare(p)
	}
	chPath := strings.TrimSpace(ch.ConfigPath)
	if chPath == "" {
		return ""
	}
	if strings.EqualFold(filepath.Base(chPath), ".mcp.json") {
		return cleanPathForCompare(filepath.Dir(chPath))
	}
	if strings.EqualFold(strings.TrimSpace(ch.Scope), "project") {
		dir := filepath.Dir(chPath)
		base := strings.ToLower(filepath.Base(dir))
		if base == ".cursor" || base == ".codex" || base == ".claude" {
			return cleanPathForCompare(filepath.Dir(dir))
		}
		return cleanPathForCompare(dir)
	}
	return ""
}

func claudeDiskConfigExists(homeDir, projectRoot string) bool {
	if strings.TrimSpace(homeDir) != "" {
		if _, err := os.Stat(filepath.Join(homeDir, ".claude.json")); err == nil {
			return true
		}
	}
	if strings.TrimSpace(projectRoot) != "" {
		if _, err := os.Stat(filepath.Join(projectRoot, ".mcp.json")); err == nil {
			return true
		}
	}
	return false
}

// NotifyMCPConfigNodesChanged applies node-granular, effective-source-aware
// invalidation to cached MCP runtime snapshots (and pre-snapshot session floors)
// after config edits, deletions, or rollbacks, and drops unused pre-warmed ACP
// procs for affected clients (P0-7, R6, R7, F4, F5).
//   - Lower-precedence user-level edits shadowed by an active project/local override
//     are ignored; matching-scope changes, higher-precedence additions/removals, and
//     unknown-source nodes ALWAYS bump ConfigRev, clear Tools, invalidate AuthOp,
//     and advance LastRefreshSeq + session invalidation floor so stale in-flight
//     refreshes (including a session's first refresh) cannot backfill.
//   - When a higher-precedence Claude config entry is deleted (Deleted=true),
//     the effective on-disk fallback source (e.g. user scope) is re-resolved without
//     falsely claiming the running process already loaded it (Status stays NeedsReload);
//     if real disk configs confirm no fallback exists and no active proc holds it, the
//     deleted server is removed cleanly; if disk cannot confirm, stale scope precedence
//     is cleared so subsequent user-level edits are never shadowed.
//   - DisabledInProject and untouched sibling nodes' AuthOp are strictly preserved.
func (m *Manager) NotifyMCPConfigNodesChanged(changes []MCPConfigNodeChange) {
	if m == nil || len(changes) == 0 {
		return
	}
	matchesClient := func(clientID, backendID string, kind BackendKind) bool {
		c := strings.ToLower(strings.TrimSpace(clientID))
		if c == "" {
			return true
		}
		if kind == BackendClaudeCLI {
			return c == "claude" || c == "claude_cli"
		}
		if kind == BackendACP {
			low := strings.ToLower(backendID)
			switch c {
			case "codex", "codex-acp", "acp:codex-acp":
				return strings.Contains(low, "codex")
			case "cursor", "cursor-agent":
				return strings.Contains(low, "cursor")
			case "antigravity", "agy":
				return strings.Contains(low, "antigravity") || strings.Contains(low, "agy")
			default:
				return strings.Contains(low, c)
			}
		}
		return false
	}

	// Phase 0 (F5, G1, G6, H6): For deleted or rollback-restored Claude entries, collect
	// scan roots and home override under a SINGLE non-reentrant RLock (never calling
	// m.mcpHomePath() inside m.mu.RLock!), then resolve effective homeDir and perform
	// static disk reads strictly OUTSIDE m.mu.
	type staticRootScan struct {
		confirmed     bool
		hasClaudeJSON bool
		byName        map[string]MCPServerStatus
	}
	hasReverifyClaude := false
	for _, ch := range changes {
		if (ch.Deleted || ch.ReverifySource) && matchesClient(ch.ClientID, "claude_cli", BackendClaudeCLI) {
			hasReverifyClaude = true
			break
		}
	}
	staticByRoot := map[string]staticRootScan{}
	if hasReverifyClaude {
		rootsToScan := map[string]string{} // cleanRoot -> rawRoot
		m.mu.RLock()
		if m.mcpNotifyPhase0Hook != nil {
			m.mcpNotifyPhase0Hook()
		}
		homeOverride := m.mcpHomeDir
		for sid, snap := range m.mcpRuntime {
			if snap == nil || snap.BackendKind != BackendClaudeCLI {
				continue
			}
			rawRoot := ""
			if rt := m.sessions[sid]; rt != nil && rt.Session != nil {
				rawRoot = rt.Session.WorkspaceRoot
			}
			cleanRoot := cleanPathForCompare(rawRoot)
			for _, ch := range changes {
				if (!ch.Deleted && !ch.ReverifySource) || !matchesClient(ch.ClientID, snap.BackendID, snap.BackendKind) {
					continue
				}
				if chRoot := mcpChangeProjectRoot(ch); chRoot != "" && cleanRoot != "" && chRoot != cleanRoot {
					continue
				}
				rootsToScan[cleanRoot] = rawRoot
				break
			}
		}
		m.mu.RUnlock()

		// G6 & H6: Resolve effective homeDir ONCE outside the lock so claudeDiskConfigExists
		// and readStaticClaudeMCPServersWithMeta agree even when m.mcpHomeDir == "".
		// Two-pass precedence when m.mcpHomeDir is empty: explicit ch.HomeDir first,
		// then parent directory of any .claude.json config path, then os.UserHomeDir().
		if strings.TrimSpace(homeOverride) == "" {
			for _, ch := range changes {
				if h := strings.TrimSpace(ch.HomeDir); h != "" {
					homeOverride = h
					break
				}
			}
		}
		if strings.TrimSpace(homeOverride) == "" {
			for _, ch := range changes {
				if strings.EqualFold(filepath.Base(strings.TrimSpace(ch.ConfigPath)), ".claude.json") {
					homeOverride = filepath.Dir(strings.TrimSpace(ch.ConfigPath))
					break
				}
			}
		}
		effHome := resolveEffectiveMCPHomeDir(homeOverride)
		for cleanRoot, rawRoot := range rootsToScan {
			if !claudeDiskConfigExists(effHome, rawRoot) {
				continue
			}
			diskServers, hasClaudeJSON, err := readStaticClaudeMCPServersWithMeta(effHome, rawRoot)
			if err != nil {
				continue
			}
			byName := make(map[string]MCPServerStatus, len(diskServers))
			for _, ds := range diskServers {
				if ds.Builtin || ds.ReservedConflict {
					continue
				}
				byName[ds.Name] = ds
			}
			staticByRoot[cleanRoot] = staticRootScan{
				confirmed:     true,
				hasClaudeJSON: hasClaudeJSON,
				byName:        byName,
			}
		}
	}

	var dropWarm []*ACPBackend
	changed := false

	m.mu.Lock()
	for id, b := range m.backends {
		acp, ok := b.(*ACPBackend)
		if !ok {
			continue
		}
		for _, ch := range changes {
			if matchesClient(ch.ClientID, id, BackendACP) {
				dropWarm = append(dropWarm, acp)
				break
			}
		}
	}

	// F4: Also advance per-session invalidation floor for sessions that do NOT yet
	// have an initial MCPSessionSnapshot so an in-flight first refresh cannot backfill.
	for sid, rt := range m.sessions {
		if rt == nil || rt.Session == nil {
			continue
		}
		if m.mcpRuntime[sid] != nil {
			continue
		}
		_, kind, _, _, _, _, _ := m.resolveMCPBackendInfoLocked(rt.Session)
		sessCleanRoot := cleanPathForCompare(rt.Session.WorkspaceRoot)
		for _, ch := range changes {
			if !matchesClient(ch.ClientID, rt.Session.BackendID, kind) {
				continue
			}
			if chCleanRoot := mcpChangeProjectRoot(ch); chCleanRoot != "" && sessCleanRoot != "" && chCleanRoot != sessCleanRoot {
				continue
			}
			m.advanceMCPSessionInvalidSeqLocked(sid)
			break
		}
	}

	for sid, snap := range m.mcpRuntime {
		if snap == nil {
			continue
		}
		sessCleanRoot := ""
		if rt := m.sessions[sid]; rt != nil && rt.Session != nil {
			sessCleanRoot = cleanPathForCompare(rt.Session.WorkspaceRoot)
		}
		snapModified := false
		hasUnshadowedClientChange := false

		// Track highest-precedence existing external server by name so we know whether
		// a client-matching change targeting a new/unseen server should invalidate stale refreshes.
		existingPrecByName := make(map[string]int, len(snap.Servers))
		for _, srv := range snap.Servers {
			if srv.Builtin || srv.ReservedConflict {
				continue
			}
			p := mcpScopePrecedence(srv.Scope)
			if cur, exists := existingPrecByName[srv.Name]; !exists || p > cur {
				existingPrecByName[srv.Name] = p
			}
		}
		for _, ch := range changes {
			if !matchesClient(ch.ClientID, snap.BackendID, snap.BackendKind) {
				continue
			}
			if chCleanRoot := mcpChangeProjectRoot(ch); chCleanRoot != "" && sessCleanRoot != "" && chCleanRoot != sessCleanRoot {
				continue
			}
			rawName := strings.TrimSpace(ch.RawName)
			if rawName == "" {
				hasUnshadowedClientChange = true
				break
			}
			chPrec := mcpScopePrecedence(ch.Scope)
			srvPrec, exists := existingPrecByName[rawName]
			if !exists || chPrec == 0 || srvPrec == 0 || chPrec >= srvPrec {
				hasUnshadowedClientChange = true
				break
			}
		}

		keptServers := make([]MCPServerStatus, 0, len(snap.Servers))
		for i := range snap.Servers {
			srv := snap.Servers[i]
			if srv.Builtin || srv.ReservedConflict {
				keptServers = append(keptServers, srv)
				continue
			}
			srvRoot := cleanPathForCompare(srv.ProjectRoot)
			srvPrec := mcpScopePrecedence(srv.Scope)
			matched := false
			matchedDeleted := false
			matchedReverify := false
			for _, ch := range changes {
				if !matchesClient(ch.ClientID, snap.BackendID, snap.BackendKind) {
					continue
				}
				if chCleanRoot := mcpChangeProjectRoot(ch); chCleanRoot != "" {
					if sessCleanRoot != "" && chCleanRoot != sessCleanRoot {
						continue
					}
					if srvRoot != "" && chCleanRoot != srvRoot {
						continue
					}
				}
				rawName := strings.TrimSpace(ch.RawName)
				if rawName != "" && srv.Name != rawName {
					continue
				}
				// Effective-source comparison: a lower-precedence change (e.g. user-level
				// edit while a project/local override is serving this session) is shadowed
				// and MUST NOT invalidate the active server or its AuthOp.
				chPrec := mcpScopePrecedence(ch.Scope)
				if chPrec > 0 && srvPrec > 0 && chPrec < srvPrec {
					continue
				}
				matched = true
				if ch.Deleted {
					matchedDeleted = true
				}
				if ch.Deleted || ch.ReverifySource {
					matchedReverify = true
				}
			}
			if !matched {
				keptServers = append(keptServers, srv)
				continue
			}

			srv.Tools = nil
			srv.AuthOp = nil
			srv.pendingToggleOpID = 0
			srv.ConfigRev = m.mcpCfgRev.Add(1)
			srv.configSourceRev = m.mcpCfgRev.Add(1)
			srv.ErrorKind = ""
			srv.ErrorDetail = ""
			srv.MissingScopes = nil

			removed := false
			fallbackResolved := false
			if matchedReverify {
				if scan, ok := staticByRoot[sessCleanRoot]; ok && scan.confirmed {
					if fb, hasFallback := scan.byName[srv.Name]; hasFallback {
						// F5, G6 & H6: Re-resolve effective on-disk source (whether a lower-precedence
						// user fallback emerged after delete/rollback or a restored project entry reverted
						// to its prior metadata). Replace ALL source/spec metadata wholesale while
						// keeping process status NeedsReload and separating project disabled policy.
						fallbackResolved = true
						srv.Scope = fb.Scope
						srv.Source = fb.Source
						srv.ConfigPath = fb.ConfigPath
						srv.ProjectRoot = fb.ProjectRoot
						srv.Transport = fb.Transport
						srv.AuthMode = fb.AuthMode
						srv.entryDisabled = fb.entryDisabled
						if scan.hasClaudeJSON {
							srv.projectPolicyDisabled = fb.projectPolicyDisabled
						}
						srv.DisabledInProject = srv.entryDisabled || srv.projectPolicyDisabled
					} else if !snap.ActiveProc {
						// F5 & H6: Confirmed absent on disk and no live process holds it -> remove.
						removed = true
					} else {
						// Live process may still hold the removed server until reloaded; clear
						// stale high-precedence metadata so future changes/errors are never shadowed.
						srv.Scope = ""
						srv.ConfigPath = ""
						srv.ProjectRoot = ""
						srv.Transport = ""
						srv.AuthMode = ""
						srv.entryDisabled = false
					}
				} else if matchedDeleted {
					// Disk state unavailable/unconfirmed on explicit delete -> clear stale
					// high-precedence metadata so subsequent lower-scope changes are never shadowed.
					srv.Scope = ""
					srv.ConfigPath = ""
					srv.ProjectRoot = ""
					srv.Transport = ""
					srv.AuthMode = ""
					srv.entryDisabled = false
				}
			}

			snapModified = true
			if removed {
				continue
			}
			if fallbackResolved {
				if srv.DisabledInProject {
					srv.Status = MCPStatusDisabled
				} else {
					srv.Status = MCPStatusNeedsReload
				}
			} else if srv.DisabledInProject || srv.Status == MCPStatusDisabled {
				srv.DisabledInProject = true
				srv.Status = MCPStatusDisabled
			} else {
				srv.Status = MCPStatusNeedsReload
			}
			keptServers = append(keptServers, srv)
		}
		if snapModified {
			snap.Servers = keptServers
			m.touchMCPSnapshotLocked(snap)
			changed = true
		} else if hasUnshadowedClientChange {
			m.advanceMCPSessionInvalidSeqLocked(sid)
		}
	}
	m.mu.Unlock()

	for _, acp := range dropWarm {
		acp.DropWarmProc()
	}
	if changed {
		m.notify()
	}
}

func (m *Manager) recordMCPAuthIncidentLocked(s *Session, serverName, errorKind, detail string, missingScopes []string) bool {
	name := strings.TrimSpace(serverName)
	if s == nil || name == "" || strings.EqualFold(name, "gode") {
		return false
	}
	if m.mcpRuntime == nil {
		m.mcpRuntime = make(map[string]*MCPSessionSnapshot)
	}
	_, kind, procID, activeProc, acpCaps, _, _ := m.resolveMCPBackendInfoLocked(s)
	snap := m.mcpRuntime[s.ID]
	if snap == nil || snap.BackendID != s.BackendID || (snap.ProcInstanceID != "" && snap.ProcInstanceID != procID) {
		snap = m.foldMCPServersLocked(s, nil, "", false, 0)
	}
	snap.ProcInstanceID = procID
	snap.ActiveProc = activeProc
	if kind == BackendACP {
		snap.ACPCaps = acpCaps
	}

	idx := -1
	for i := range snap.Servers {
		if snap.Servers[i].Name == name && !snap.Servers[i].Builtin && !snap.Servers[i].ReservedConflict {
			idx = i
			break
		}
	}
	if idx < 0 {
		snap.Servers = append(snap.Servers, MCPServerStatus{
			Name:      name,
			Source:    "runtime_incident",
			ConfigRev: m.mcpCfgRev.Add(1),
		})
		idx = len(snap.Servers) - 1
	}

	srv := &snap.Servers[idx]
	if srv.Builtin || srv.ReservedConflict || srv.DisabledInProject || srv.Status == MCPStatusDisabled {
		return false
	}
	ek := strings.ToLower(strings.TrimSpace(errorKind))
	if srv.AuthMode == MCPAuthNone && ek == MCPErrorOAuthExpired {
		return false
	}
	if srv.AuthMode == MCPAuthHeader && ek == MCPErrorOAuthExpired {
		ek = MCPErrorStaticHeader401
	}

	switch ek {
	case MCPErrorForbidden403:
		srv.Status = MCPStatusForbidden
		srv.ErrorKind = MCPErrorForbidden403
		srv.MissingScopes = slices.Clone(missingScopes)
	case MCPErrorStaticHeader401:
		srv.Status = MCPStatusAuthFailed
		srv.ErrorKind = MCPErrorStaticHeader401
		srv.AuthMode = MCPAuthHeader
		srv.MissingScopes = nil
	case MCPErrorOAuthExpired:
		srv.Status = MCPStatusNeedsAuth
		srv.ErrorKind = MCPErrorOAuthExpired
		if srv.AuthMode == "" {
			srv.AuthMode = MCPAuthOAuth
		}
		srv.MissingScopes = nil
	default:
		srv.Status = MCPStatusFailed
		srv.ErrorKind = ek
		srv.MissingScopes = slices.Clone(missingScopes)
	}
	srv.ErrorDetail = sanitizeMCPOutput(detail)
	srv.IncidentSeq = m.mcpIncidentSeq.Add(1)
	m.touchMCPSnapshotLocked(snap)
	return true
}
