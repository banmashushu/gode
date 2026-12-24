package ai

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gode/internal/engine"
)

const (
	acpProtocolVersion   = 1
	acpInitTimeout       = 25 * time.Second
	acpCancelGracePeriod = 600 * time.Millisecond
	acpReloadCancelGrace = 500 * time.Millisecond
	acpSteerFinishGrace  = 300 * time.Millisecond
	acpMaxStderrBytes    = 16 * 1024
)

var (
	reACPReloadNoError       = regexp.MustCompile(`(?i)\b(?:0|no|zero|without)\s+(?:mcp\s+)?(?:servers?\s+)?(?:errors?|failures?|failed)\b`)
	reACPReloadZeroCount     = regexp.MustCompile(`(?i)\b(?:failed|errors?|failures?)\s*[:=]\s*0\b`)
	reACPReloadNonZeroFailed = regexp.MustCompile(`(?i)(?:\b[1-9]\d*\s+(?:mcp\s+)?(?:servers?\s+)?(?:failed|errors?|failures?)\b|\b(?:failed|errors?|failures?)\s*[:=]\s*[1-9]\d*\b)`)
	reACPReloadServerStatus  = regexp.MustCompile(`^(?:[-*•]\s+)?` + "`?" + `([A-Za-z0-9._:@/-]+)` + "`?" + `\s*(?::|\s+-\s+|\s+\()\s*(.+)$`)
)

func isACPReloadExplanatoryLine(low string) bool {
	norm := strings.TrimSpace(strings.TrimLeft(low, ">*_` "))
	if strings.HasPrefix(norm, "note:") ||
		strings.HasPrefix(norm, "note*:") ||
		strings.HasPrefix(norm, "note**:") ||
		strings.HasPrefix(norm, "note_:") ||
		strings.HasPrefix(norm, "note__:") ||
		strings.HasPrefix(norm, "note —") ||
		strings.HasPrefix(norm, "note -") ||
		strings.HasPrefix(norm, "tip:") ||
		strings.HasPrefix(norm, "info:") ||
		strings.HasPrefix(norm, "说明:") ||
		strings.HasPrefix(norm, "说明：") ||
		strings.HasPrefix(norm, "提示:") ||
		strings.HasPrefix(norm, "提示：") {
		return true
	}
	if strings.Contains(norm, "servers that failed, stopped, or changed") {
		return true
	}
	if strings.Contains(norm, "only restarts") &&
		(strings.Contains(norm, "failed") || strings.Contains(norm, "stopped") || strings.Contains(norm, "changed")) {
		return true
	}
	return false
}

func acpReloadStatusIndicatesFailure(statusLow string) bool {
	s := strings.TrimSpace(strings.TrimLeft(statusLow, "([: -"))
	for _, prefix := range []string{
		"failed",
		"failure",
		"error",
		"errored",
		"timeout",
		"timed out",
		"unable to ",
		"could not ",
		"cannot ",
		"crashed",
		"失败",
		"错误",
		"超时",
		"无法",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func acpReloadTextIndicatesFailure(text string) (bool, string) {
	if strings.TrimSpace(text) == "" {
		return false, ""
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var failures []string
	inFailedSection := false

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			inFailedSection = false
			continue
		}
		low := strings.ToLower(trimmed)

		// 1. Always ignore explanatory / informational prose (e.g. codex-acp 2.10.0 RELOAD_NOTE).
		if isACPReloadExplanatoryLine(low) {
			inFailedSection = false
			continue
		}

		// Strip lightweight markdown heading/emphasis wrappers for structural matching.
		norm := strings.TrimSpace(strings.Trim(strings.TrimLeft(low, "#> "), "*_`"))
		if norm == "" {
			continue
		}

		// 2. Detect explicit failed-server section headers vs other section headers.
		switch norm {
		case "failed:", "failed servers:", "failed to reconnect:", "errors:", "失败:", "失败：", "失败的服务:", "失败的服务：":
			inFailedSection = true
			continue
		case "ready:", "connected:", "reloaded:", "starting:", "still starting:", "skipped:", "unchanged:", "servers:":
			inFailedSection = false
			continue
		}

		// 3. Explicit failure bullet markers (✗, ✖, ×, ✘, [x], [!]).
		if strings.HasPrefix(trimmed, "✗") || strings.HasPrefix(trimmed, "✖") ||
			strings.HasPrefix(trimmed, "×") || strings.HasPrefix(trimmed, "✘") ||
			strings.HasPrefix(norm, "[x]") || strings.HasPrefix(norm, "[!]") {
			failures = append(failures, trimmed)
			continue
		}

		// 4. Bullets inside an explicit "Failed:" / "Failed servers:" section.
		if inFailedSection {
			if strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "•") {
				item := strings.TrimSpace(strings.TrimLeft(norm, "-*• "))
				if item != "" && item != "none" && item != "(none)" && item != "0" {
					failures = append(failures, trimmed)
				}
				continue
			}
			inFailedSection = false
		}

		// 5. Explicit command-level failure lines (prefixes or unambiguous command failure phrases).
		cleaned := strings.TrimSpace(reACPReloadZeroCount.ReplaceAllString(reACPReloadNoError.ReplaceAllString(norm, ""), ""))
		cmdFailed := false
		for _, prefix := range []string{
			"error:",
			"error -",
			"error (",
			"fatal:",
			"failed to ",
			"failed:",
			"mcp reload failed",
			"mcp reconnect failed",
			"reload failed",
			"reconnect failed",
			"unable to reload",
			"unable to reconnect",
			"could not reload",
			"could not reconnect",
			"cannot reload",
			"cannot reconnect",
			"not supported",
			"unsupported command",
			"command not supported",
			"command failed",
			"invalid command",
			"unknown command",
			"unrecognized command",
			"timed out",
			"timeout:",
			"错误:",
			"错误：",
			"重载失败",
			"重连失败",
			"无法重载",
			"无法重连",
			"不支持",
			"命令失败",
			"未知命令",
			"无效命令",
		} {
			if strings.HasPrefix(cleaned, prefix) {
				cmdFailed = true
				break
			}
		}
		if !cmdFailed {
			for _, phrase := range []string{
				"mcp reload failed",
				"mcp reconnect failed",
				"reload failed",
				"reconnect failed",
				"unable to reload",
				"unable to reconnect",
				"could not reload",
				"could not reconnect",
				"cannot reload",
				"cannot reconnect",
				"command failed",
				"invalid command",
				"unknown command",
				"unrecognized command",
				"not supported",
			} {
				if strings.Contains(cleaned, phrase) {
					cmdFailed = true
					break
				}
			}
		}
		if cmdFailed {
			failures = append(failures, trimmed)
			continue
		}

		// 6. Explicit non-zero failure count summary (e.g. "2 ready, 1 failed", "Failed: 1").
		if reACPReloadNonZeroFailed.MatchString(cleaned) {
			failures = append(failures, trimmed)
			continue
		}

		// 7. Explicit per-server failure line (`- <name>: failed ...`, `<name>: error: ...`, `- <name> (failed ...)`).
		if m := reACPReloadServerStatus.FindStringSubmatch(trimmed); len(m) == 3 {
			statusPart := strings.ToLower(strings.TrimSpace(m[2]))
			if acpReloadStatusIndicatesFailure(statusPart) {
				failures = append(failures, trimmed)
				continue
			}
		}
	}

	if len(failures) == 0 {
		return false, ""
	}
	return true, strings.Join(failures, "; ")
}

// ACPProbeStatus captures the live connectivity and capability state reported
// by an ACP CLI during initialize + session/new probing.
type ACPProbeStatus struct {
	Probed       bool      `json:"probed"`
	Connected    bool      `json:"connected"`
	AgentName    string    `json:"agent_name,omitempty"`
	AgentVersion string    `json:"agent_version,omitempty"`
	ModelCount   int       `json:"model_count,omitempty"`
	CurrentModel string    `json:"current_model,omitempty"`
	MCPAttached  bool      `json:"mcp_attached,omitempty"`
	MCPTransport string    `json:"mcp_transport,omitempty"` // "http", "stdio", or ""
	Error        string    `json:"error,omitempty"`
	ProbedAt     time.Time `json:"probed_at,omitempty"`
}

// ACPBackend bridges Gode's AI sidebar to any Agent Client Protocol (ACP)
// JSON-RPC 2.0 stdio CLI (Antigravity `agy`, Cursor `cursor-agent`,
// `codex-acp`, `opencode`, `gemini`, `goose`, custom `*-acp`, etc.).
type ACPBackend struct {
	Info            DiscoveredACP
	GodeBinaryPath  string
	GatewayURL      string // live local HTTP MCP gateway URL
	InternalToken   string // in-memory shared secret authenticating built-in sidebar callers
	Broker          *ApprovalBroker
	suggestionsOnly bool // isolated, read-only helper with no MCP or permission grants

	mu                  sync.Mutex
	procs               map[string]*acpSessionProc // keyed by Gode sessionID
	warmProc            *acpSessionProc            // pre-warmed session from ProbeCapabilities
	warmGen             uint64                     // monotonic generation incremented on DropWarmProc/Close
	idleTimer           *time.Timer                // pending closeIdleProcs
	cachedModels        []ModelOption
	cachedEfforts       []string
	cachedSlashCommands []string
	currentModel        string
	effortConfigID      string
	fastConfigID        string
	fastOnValue         string
	fastOffValue        string
	collabConfigID      string
	availableModes      map[string]bool
	probeStatus         ACPProbeStatus
	mcpCaps             ACPMCPCapabilities
}

func (b *ACPBackend) ID() string        { return b.Info.ID }
func (b *ACPBackend) Name() string      { return b.Info.Name }
func (b *ACPBackend) Kind() BackendKind { return BackendACP }

// SetGateway updates the live local HTTP MCP gateway credentials thread-safely.
func (b *ACPBackend) SetGateway(url, token string) {
	b.mu.Lock()
	b.GatewayURL = url
	b.InternalToken = token
	b.mu.Unlock()
}

func (b *ACPBackend) gatewayConfig() (string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.GatewayURL, b.InternalToken
}
func (b *ACPBackend) Spec() DiscoveredACP {
	cp := b.Info
	cp.Args = append([]string(nil), b.Info.Args...)
	return cp
}

func (b *ACPBackend) Capabilities() BackendCapabilities {
	b.mu.Lock()
	hasFast := b.fastConfigID != ""
	b.mu.Unlock()
	return BackendCapabilities{
		SupportsTokenCount:   false,
		SupportsNativeResume: true,
		SupportsDirectTools:  false,
		SupportsEffort:       true,
		SupportsServiceTier:  hasFast,
		PermissionModeLabel:  "ACP 协议 + Gode MCP",
	}
}

// AvailableModels returns any clean, deduplicated models reported by the ACP
// server during probe or session initialization.
func (b *ACPBackend) AvailableModels() []ModelOption {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.cachedModels) == 0 {
		return nil
	}
	out := make([]ModelOption, len(b.cachedModels))
	copy(out, b.cachedModels)
	return out
}

// CurrentModel returns the ACP server's default/active model ID reported by session/new.
func (b *ACPBackend) CurrentModel() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.currentModel
}

// CachedSlashCommands returns any slash commands advertised by the ACP server.
func (b *ACPBackend) CachedSlashCommands() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.cachedSlashCommands...)
}

// ProbeStatus returns the most recent live ACP connection & capability probe result.
func (b *ACPBackend) ProbeStatus() ACPProbeStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.probeStatus
}

// MCPCapabilities returns the MCP transport capabilities negotiated during
// the ACP adapter's initialize handshake.
func (b *ACPBackend) MCPCapabilities() ACPMCPCapabilities {
	if b == nil {
		return ACPMCPCapabilities{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mcpCaps
}

// SessionProcID returns the unique process instance ID of the active ACP
// subprocess bound to sessionID, or "" if no active subprocess exists.
func (b *ACPBackend) SessionProcID(sessionID string) string {
	if b == nil || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	b.mu.Lock()
	proc := b.procs[sessionID]
	b.mu.Unlock()
	if proc == nil || proc.client == nil || proc.client.isClosed() {
		return ""
	}
	return proc.procID
}

// SessionMCPAttached reports whether sessionID has an active ACP subprocess
// with Gode's built-in MCP server mounted, and returns its actual transport
// ("http" or "stdio") or "" when mounted empty / inactive.
func (b *ACPBackend) SessionMCPAttached(sessionID string) (attached bool, transport string) {
	if b == nil || strings.TrimSpace(sessionID) == "" {
		return false, ""
	}
	b.mu.Lock()
	proc := b.procs[sessionID]
	b.mu.Unlock()
	if proc == nil || proc.client == nil || proc.client.isClosed() {
		return false, ""
	}
	return proc.mcpTransport != "", proc.mcpTransport
}

// SessionMCPCapabilities returns the MCP transport capabilities negotiated by
// the live ACP subprocess bound to sessionID, falling back to backend cached caps.
func (b *ACPBackend) SessionMCPCapabilities(sessionID string) ACPMCPCapabilities {
	if b == nil {
		return ACPMCPCapabilities{}
	}
	b.mu.Lock()
	proc := b.procs[sessionID]
	fallback := b.mcpCaps
	b.mu.Unlock()
	if proc != nil && proc.client != nil && !proc.client.isClosed() && proc.mcpCaps.Probed {
		return proc.mcpCaps
	}
	return fallback
}

func (b *ACPBackend) sessionsSharingProc(procID string) []string {
	if b == nil || strings.TrimSpace(procID) == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for sid, p := range b.procs {
		if p != nil && p.procID == procID && p.client != nil && !p.client.isClosed() {
			ids = append(ids, sid)
		}
	}
	return ids
}

// IsCodexAdapter reports whether this ACP backend targets the Codex ACP adapter
// (`acp:codex-acp` or `codex-acp` binary), which supports native `/mcp reconnect`.
func (b *ACPBackend) IsCodexAdapter() bool {
	if b == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(b.Info.ID), "acp:codex-acp") {
		return true
	}
	bin := strings.ToLower(strings.TrimSuffix(filepath.Base(strings.TrimSpace(b.Info.Binary)), ".exe"))
	if bin == "codex-acp" {
		return true
	}
	pathBase := strings.ToLower(strings.TrimSuffix(filepath.Base(strings.TrimSpace(b.Info.Path)), ".exe"))
	return pathBase == "codex-acp"
}

// ReloadMCP sends a dedicated, raw, un-prefixed, attachment-free `/mcp reconnect`
// control prompt to a live Codex ACP subprocess without entering the chat queue
// or overlapping with an active conversational turn.
func (b *ACPBackend) ReloadMCP(ctx context.Context, sessionID string) (string, error) {
	if !b.IsCodexAdapter() {
		return "", errors.New("当前 ACP 适配器不支持原生 /mcp reconnect 重载")
	}
	if strings.TrimSpace(sessionID) == "" {
		return "", errors.New("缺少目标会话 ID")
	}
	b.mu.Lock()
	proc := b.procs[sessionID]
	b.mu.Unlock()
	if proc == nil || proc.client == nil || proc.client.isClosed() {
		return "", errors.New("当前会话暂无活跃 Codex ACP 进程")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		callCtx, cancel = context.WithTimeout(ctx, 40*time.Second)
		defer cancel()
	}

	var outMu sync.Mutex
	var outText strings.Builder
	reloadTurn := &acpTurnState{
		ctx:          callCtx,
		request:      TurnRequest{DisableTools: true},
		procID:       proc.procID,
		acpSessionID: proc.acpSessionID,
		provider:     "ACP · " + b.Info.Name,
		sessionID:    sessionID,
		mode:         ModeAsk,
		approval:     ApprovalReadOnly,
		emit: func(ev Event) {
			if ev.Kind == EventTextDelta && ev.Text != "" {
				outMu.Lock()
				outText.WriteString(ev.Text)
				outMu.Unlock()
			}
		},
		tools: make(map[string]*acpToolTracker),
	}
	done, acquired := proc.tryBeginMCPReload(reloadTurn)
	if !acquired {
		return "", errors.New("当前 Codex 会话正在执行对话或重载，请等待完成后再重试")
	}
	defer proc.endMCPReload(reloadTurn, done)

	var promptResult struct {
		StopReason string `json:"stopReason"`
	}
	reloadGate := func() error {
		if b.SessionProcID(sessionID) != proc.procID || proc.client.isClosed() {
			return errors.New("当前 Codex ACP 会话进程已变更")
		}
		return nil
	}
	cancelAcked, callErr := proc.client.callWithCancelAndGate(callCtx, "session/prompt", map[string]any{
		"sessionId": proc.acpSessionID,
		"prompt": []map[string]any{
			{
				"type": "text",
				"text": "/mcp reconnect",
			},
		},
	}, &promptResult, func() error {
		cancelWriteCtx, cancelWrite := context.WithTimeout(context.Background(), acpReloadCancelGrace)
		defer cancelWrite()
		return proc.client.notifyCtx(cancelWriteCtx, "session/cancel", map[string]any{
			"sessionId": proc.acpSessionID,
		})
	}, acpReloadCancelGrace, reloadGate)
	if callErr != nil {
		if callCtx.Err() != nil {
			if !cancelAcked || proc.client.isClosed() {
				b.dropSessionProc(sessionID, proc)
			}
			return "", fmt.Errorf("Codex MCP 重载超时或已取消: %w", callErr)
		}
		if proc.client.isClosed() {
			b.dropSessionProc(sessionID, proc)
		}
		return "", fmt.Errorf("Codex MCP 重载失败: %w", callErr)
	}
	outMu.Lock()
	res := sanitizeMCPOutput(outText.String())
	outMu.Unlock()
	stopLow := strings.ToLower(strings.TrimSpace(promptResult.StopReason))
	if stopLow == "cancelled" || stopLow == "canceled" || stopLow == "error" || stopLow == "failed" || stopLow == "refused" || stopLow == "refusal" {
		if res != "" {
			return "", fmt.Errorf("Codex MCP 重载未完成（%s）: %s", promptResult.StopReason, res)
		}
		return "", fmt.Errorf("Codex MCP 重载未完成（%s）", promptResult.StopReason)
	}
	if failed, reason := acpReloadTextIndicatesFailure(res); failed {
		if reason != "" {
			return "", fmt.Errorf("Codex MCP 重载失败: %s", reason)
		}
		return "", fmt.Errorf("Codex MCP 重载失败: %s", res)
	}
	return res, nil
}

// ProbeCapabilities connects to the ACP CLI (`initialize` + `session/new`),
// populates models, efforts, Fast Mode, modes, slash commands, and agent version,
// and keeps the warmed session ready for the next fresh conversation turn.
func (b *ACPBackend) ProbeCapabilities(ctx context.Context, primaryRoot string) error {
	if strings.TrimSpace(b.Info.Path) == "" {
		err := fmt.Errorf("%s 可执行路径为空", b.Info.Name)
		b.recordProbeError(err)
		return err
	}
	b.mu.Lock()
	startWarmGen := b.warmGen
	b.mu.Unlock()

	proc, err := b.spawnAndInitProc(ctx, TurnRequest{
		PrimaryRoot: primaryRoot,
	})
	if err != nil {
		b.mu.Lock()
		if b.warmGen == startWarmGen {
			b.probeStatus = ACPProbeStatus{
				Probed:    true,
				Connected: false,
				Error:     err.Error(),
				ProbedAt:  time.Now(),
			}
		}
		b.mu.Unlock()
		return err
	}

	// Keep the warmed proc ready to be claimed by the next new session in the same root
	// and publish Connected probe status ONLY if DropWarmProc/Close did not invalidate
	// this warm generation mid-flight.
	b.mu.Lock()
	var toClose *acpSessionProc
	if b.warmGen == startWarmGen {
		if b.warmProc != proc {
			toClose = b.warmProc
		}
		b.warmProc = proc
		proc.touch()
		b.scheduleIdleCheckLocked()
		b.probeStatus = ACPProbeStatus{
			Probed:       true,
			Connected:    true,
			AgentName:    proc.agentName,
			AgentVersion: proc.agentVersion,
			ModelCount:   len(b.cachedModels),
			CurrentModel: b.currentModel,
			MCPAttached:  proc.mcpTransport != "",
			MCPTransport: proc.mcpTransport,
			ProbedAt:     time.Now(),
		}
	} else {
		toClose = proc
	}
	b.mu.Unlock()

	if toClose != nil {
		toClose.close()
	}
	return nil
}

func (b *ACPBackend) recordProbeError(err error) {
	b.mu.Lock()
	b.probeStatus = ACPProbeStatus{
		Probed:    true,
		Connected: false,
		Error:     err.Error(),
		ProbedAt:  time.Now(),
	}
	b.mu.Unlock()
}

// CloseSession gracefully terminates the persistent ACP process bound to sessionID.
func (b *ACPBackend) CloseSession(sessionID string) {
	b.mu.Lock()
	proc := b.procs[sessionID]
	delete(b.procs, sessionID)
	b.mu.Unlock()
	if proc != nil {
		proc.close()
	}
}

// DropWarmProc closes and discards any unused pre-warmed ACP subprocess so the
// next new session starts fresh after external MCP configuration changes.
// Active session subprocesses are left untouched.
func (b *ACPBackend) DropWarmProc() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.warmGen++
	warm := b.warmProc
	b.warmProc = nil
	b.mu.Unlock()
	if warm != nil {
		warm.close()
	}
}

// Close terminates every active or warmed ACP subprocess owned by this backend.
func (b *ACPBackend) Close() {
	b.mu.Lock()
	b.warmGen++
	procs := b.procs
	b.procs = nil
	warm := b.warmProc
	b.warmProc = nil
	b.mu.Unlock()
	for _, proc := range procs {
		if proc != nil {
			proc.close()
		}
	}
	if warm != nil {
		warm.close()
	}
}

// RunTurn executes one streaming ACP turn over JSON-RPC 2.0 stdio, attaching
// Gode's MCP server and routing `session/request_permission` through ApprovalBroker.
func (b *ACPBackend) RunTurn(ctx context.Context, req TurnRequest, emit func(Event)) error {
	// Opt into exact transport-boundary tracking at the very start of RunTurn
	// (before binary checks, spawn, initialize, or session/new|load) so pre-handoff
	// failures, drift, and stops stay GuaranteedUnsent and roll back cleanly (P0-1/P1-2).
	req.dispatch.MarkTracked()
	checkPreHandoff := func() error {
		if err := ctx.Err(); err != nil {
			req.dispatch.MarkAborted(err)
			return err
		}
		if req.dispatch != nil {
			if err := req.dispatch.CheckAttempt(ctx); err != nil {
				return err
			}
		} else if req.guard != nil {
			if err := req.guard.CheckTransport(); err != nil {
				return err
			}
		}
		return nil
	}
	if err := checkPreHandoff(); err != nil {
		return err
	}
	if err := req.checkScheduledNativeMCP(); err != nil {
		req.dispatch.MarkAborted(err)
		return err
	}
	if strings.TrimSpace(b.Info.Path) == "" {
		err := fmt.Errorf("%s 可执行路径为空", b.Info.Name)
		req.dispatch.MarkAborted(err)
		return err
	}

	var (
		proc          *acpSessionProc
		reusedSession bool
		opDone        chan struct{}
		err           error
	)
	for attempt := 0; attempt < 2; attempt++ {
		if err := checkPreHandoff(); err != nil {
			return err
		}
		proc, reusedSession, err = b.ensureSessionProc(ctx, req)
		if err != nil {
			if !isRouteAbortError(err) {
				b.recordProbeError(err)
			}
			req.dispatch.MarkAborted(err)
			return err
		}
		if gErr := checkPreHandoff(); gErr != nil {
			b.dropSessionProc(req.SessionID, proc)
			return gErr
		}
		opDone, err = proc.acquireTurnOp(ctx)
		if err == nil {
			if gErr := checkPreHandoff(); gErr != nil {
				proc.releaseTurnOp(opDone, nil)
				b.dropSessionProc(req.SessionID, proc)
				return gErr
			}
			if !proc.client.isClosed() {
				break
			}
			proc.releaseTurnOp(opDone, nil)
			err = proc.client.closedError()
		}
		if ctx.Err() != nil || isRouteAbortError(err) || attempt == 1 {
			req.dispatch.MarkAborted(err)
			if isRouteAbortError(err) {
				b.dropSessionProc(req.SessionID, proc)
			}
			return err
		}
		b.dropSessionProc(req.SessionID, proc)
	}

	turnCtx, endTurn := context.WithCancel(ctx)
	var emitMu sync.Mutex
	safeEmit := func(ev Event) {
		emitMu.Lock()
		defer emitMu.Unlock()
		emit(ev)
	}
	var turn *acpTurnState
	defer func() {
		endTurn()
		proc.releaseTurnOp(opDone, turn)
	}()

	if req.bindReviewSource != nil {
		req.bindReviewSource(proc.reviewSource)
	}

	if err := checkPreHandoff(); err != nil {
		b.dropSessionProc(req.SessionID, proc)
		return err
	}
	if err := b.applyTurnConfig(ctx, proc, req); err != nil {
		req.dispatch.MarkAborted(err)
		if isRouteAbortError(err) {
			b.dropSessionProc(req.SessionID, proc)
		}
		return err
	}
	if err := checkPreHandoff(); err != nil {
		b.dropSessionProc(req.SessionID, proc)
		return err
	}

	// Build prompt text. If this is a fresh ACP session (no native session/load
	// and not an already-live multi-turn session), clear CLISessionID on promptReq
	// so buildPromptWithAttachments includes <prior_conversation> handoff cleanly!
	promptReq := req
	if reusedSession {
		promptReq.CLISessionID = proc.acpSessionID
	} else {
		promptReq.CLISessionID = ""
	}
	// Build multimodal ACP prompt content blocks (text + any attached screenshots/images).
	textReq := promptReq
	textReq.Attachments = nil
	var imageBlocks []map[string]any
	for _, att := range req.Attachments {
		if att.Kind == "image" {
			if err := checkPreHandoff(); err != nil {
				b.dropSessionProc(req.SessionID, proc)
				return err
			}
			if mime, b64, err := LoadImageAttachmentBase64(att); err == nil && b64 != "" {
				if err := checkPreHandoff(); err != nil {
					b.dropSessionProc(req.SessionID, proc)
					return err
				}
				imageBlocks = append(imageBlocks, map[string]any{
					"type":     "image",
					"data":     b64,
					"mimeType": mime,
				})
			}
		} else {
			textReq.Attachments = append(textReq.Attachments, att)
		}
	}
	promptText := nativeChatPrompt(textReq)
	var instructions string
	if !reusedSession {
		instructions = buildGodeSystemPrompt(req)
	} else {
		// A persistent session may span midnight or a timezone change.
		instructions = req.scheduleInstructions()
	}
	if req.canDelegate() {
		instructions += "\nFor any multi-step task (2+ steps, including reading or comparing docs, Slack/Jira/log checks, multi-repo investigation, drafting specs/plans, or implementing and testing code), publish a concise 1-sentence intro/explanation and 2-5 concrete checklist items in the user's language via your planning tool (or mcp__gode__update_plan) before starting, keep each step's status current as you progress, and before writing your final response mark every completed item done so finished steps never stay incomplete. When native subagents are available, use them for independent investigations or explicit delegation requests. Wait for their results, verify them and summarize. Preserve the current sandbox and approvals."
		if req.Approval != ApprovalReadOnly {
			instructions += " Assign each editing worker distinct files and serialize dependent edits."
		} else {
			instructions += " Delegate read-only analysis only."
		}
	} else if req.Mode == ModePlan && !req.interactiveAt.IsZero() && !req.DisableTools && req.schedulePermission == "" {
		instructions += "\nFor any multi-step investigation or plan (2+ steps), publish a concise 1-sentence intro/explanation and 2-5 concrete checklist items in the user's language via your planning tool (or mcp__gode__update_plan) before starting, keep their statuses current, and before writing your final response mark every completed item done."
	}
	if req.Mode == ModeAgent && req.wantsPlanProposal() {
		instructions += "\n" + planProposalInstructions()
	}
	if instructions != "" {
		promptText = "<ide_instructions>\n" + instructions + "\n</ide_instructions>\n\n" + promptText
	}
	promptBlocks := make([]map[string]any, 0, 1+len(imageBlocks))
	promptBlocks = append(promptBlocks, map[string]any{
		"type": "text",
		"text": promptText,
	})
	promptBlocks = append(promptBlocks, imageBlocks...)

	if err := checkPreHandoff(); err != nil {
		b.dropSessionProc(req.SessionID, proc)
		return err
	}

	// Emit init metadata (session ID + detected model + any cached commands).
	cmds := proc.takePendingCommands()
	if len(cmds) == 0 {
		cmds = b.CachedSlashCommands()
	}
	safeEmit(Event{
		Kind:          EventSessionInit,
		CLISessionID:  proc.acpSessionID,
		Model:         proc.currentModel,
		SlashCommands: cmds,
		MCPProcID:     proc.procID,
	})

	priorPlanSteps, priorPlanIntro := latestHistoryPlan(req.History)
	turn = &acpTurnState{
		ctx:                turnCtx,
		request:            req,
		procID:             proc.procID,
		acpSessionID:       proc.acpSessionID,
		provider:           "ACP · " + b.Info.Name,
		sessionID:          req.SessionID,
		mode:               req.Mode,
		approval:           req.Approval,
		schedulePermission: req.schedulePermission,
		emit:               safeEmit,
		broker:             b.Broker,
		tools:              make(map[string]*acpToolTracker),
		planSteps:          priorPlanSteps,
		planIntro:          priorPlanIntro,
	}
	proc.setActiveTurn(turn)

	var (
		promptSent  chan struct{}
		stopSteerCh chan struct{}
		steerDone   chan struct{}
		stopSteer   sync.Once
	)
	finishSteer := func() {
		if stopSteerCh != nil {
			stopSteer.Do(func() { close(stopSteerCh) })
			<-steerDone
		}
	}
	defer finishSteer()
	if proc.supportsSteering && req.DrainSteer != nil && !b.suggestionsOnly && req.schedulePermission == "" {
		promptSent = make(chan struct{})
		stopSteerCh = make(chan struct{})
		steerDone = make(chan struct{})
		go func() {
			defer close(steerDone)
			b.runACPSteerLoop(turnCtx, promptSent, stopSteerCh, proc, req, safeEmit)
		}()
	}

	var promptResult struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			InputTokens  int     `json:"inputTokens"`
			OutputTokens int     `json:"outputTokens"`
			CostUSD      float64 `json:"costUsd"`
		} `json:"usage"`
	}

	// Final egress gate executed AFTER writeGate acquisition and JSON marshaling,
	// immediately before writing the user's session/prompt payload to stdin.
	promptBeforeWrite := func() error {
		if req.dispatch != nil {
			if _, err := req.dispatch.TryHandoff(ctx); err != nil {
				return err
			}
		} else if req.guard != nil {
			if err := req.guard.CheckTransport(); err != nil {
				return err
			}
		}
		proc.markUsedTurn()
		return nil
	}

	var sentOnce sync.Once
	onPromptSent := func() {
		if promptSent != nil {
			sentOnce.Do(func() { close(promptSent) })
		}
	}
	_, callErr := proc.client.callWithOptions(ctx, "session/prompt", map[string]any{
		"sessionId": proc.acpSessionID,
		"prompt":    promptBlocks,
	}, &promptResult, onPromptSent, nil, 0, promptBeforeWrite)

	if callErr != nil {
		if req.dispatch != nil && req.dispatch.GuaranteedUnsent() {
			req.dispatch.MarkAborted(callErr)
			b.dropSessionProc(req.SessionID, proc)
			return callErr
		}
		if ctx.Err() != nil {
			endTurn()
			finishSteer()
			cancelWriteCtx, cancelWrite := context.WithTimeout(context.Background(), 200*time.Millisecond)
			_ = proc.client.notifyCtx(cancelWriteCtx, "session/cancel", map[string]any{
				"sessionId": proc.acpSessionID,
			})
			cancelWrite()
			select {
			case <-proc.client.doneCh:
			case <-time.After(acpCancelGracePeriod):
			}
			b.dropSessionProc(req.SessionID, proc)
			return ctx.Err()
		}
		finishSteer()
		if proc.client.isClosed() {
			b.dropSessionProc(req.SessionID, proc)
		}
		return fmt.Errorf("%s 执行失败: %w", b.Info.Name, callErr)
	}
	req.dispatch.MarkConfirmed()

	// Let any in-flight _session/steering settle (either emitting EventUserInjected
	// or requeuing on promptRequired) before finalizing the turn and EventDone.
	finishSteer()
	// No request may outlive its prompt, even on an orderly end_turn.
	endTurn()
	// Finishing a prompt does not confirm an outstanding tool succeeded.
	turn.finalizePendingTools()

	if promptResult.Usage != nil && (promptResult.Usage.InputTokens > 0 || promptResult.Usage.OutputTokens > 0 || promptResult.Usage.CostUSD > 0) {
		safeEmit(Event{
			Kind:         EventUsage,
			InputTokens:  promptResult.Usage.InputTokens,
			OutputTokens: promptResult.Usage.OutputTokens,
			CostUSD:      promptResult.Usage.CostUSD,
		})
	}

	safeEmit(Event{
		Kind:       EventDone,
		StopReason: promptResult.StopReason,
	})
	return nil
}

func buildACPSteerPromptBlocks(text string, attachments []ContextAttachment) []map[string]any {
	var imageBlocks []map[string]any
	var nonImages []ContextAttachment
	for _, att := range attachments {
		if att.Kind == "image" {
			if mime, b64, err := LoadImageAttachmentBase64(att); err == nil && b64 != "" {
				imageBlocks = append(imageBlocks, map[string]any{
					"type":     "image",
					"data":     b64,
					"mimeType": mime,
				})
			}
		} else {
			nonImages = append(nonImages, att)
		}
	}
	promptText := buildPromptWithAttachments(TurnRequest{
		Prompt:       text,
		Attachments:  nonImages,
		CLISessionID: "omit",
	})
	blocks := make([]map[string]any, 0, 1+len(imageBlocks))
	blocks = append(blocks, map[string]any{
		"type": "text",
		"text": promptText,
	})
	blocks = append(blocks, imageBlocks...)
	return blocks
}

func (b *ACPBackend) runACPSteerLoop(
	turnCtx context.Context,
	promptSent <-chan struct{},
	stopSteerCh <-chan struct{},
	proc *acpSessionProc,
	req TurnRequest,
	emitEvent func(Event),
) {
	// Ensure session/prompt has been written to stdio before sending _session/steering
	// so adapters (e.g. codex-acp) always observe the active turn first.
	select {
	case <-promptSent:
	case <-stopSteerCh:
		return
	case <-turnCtx.Done():
		return
	}

	var pollTicker *time.Ticker
	var pollCh <-chan time.Time
	if req.steerNotify == nil {
		pollTicker = time.NewTicker(25 * time.Millisecond)
		defer pollTicker.Stop()
		pollCh = pollTicker.C
	}

	drainAndSteer := func() bool {
		if turnCtx.Err() != nil {
			return false
		}
		select {
		case <-stopSteerCh:
			return false
		default:
		}
		steered := req.DrainSteer()
		if len(steered) == 0 {
			return true
		}
		text, atts := MergeQueuedPrompts(steered)
		if text == "" {
			return true
		}

		callCtx, cancelCall := context.WithCancel(turnCtx)
		stopWatch := make(chan struct{})
		go func() {
			select {
			case <-stopWatch:
				return
			case <-turnCtx.Done():
				return
			case <-stopSteerCh:
				timer := time.NewTimer(acpSteerFinishGrace)
				defer timer.Stop()
				select {
				case <-stopWatch:
				case <-turnCtx.Done():
				case <-timer.C:
					cancelCall()
				}
			}
		}()

		var steerRes struct {
			Outcome string `json:"outcome"`
			Reason  string `json:"reason"`
		}
		var steerBeforeWrite func() error
		if req.guard != nil {
			steerBeforeWrite = func() error {
				return req.guard.CheckTransport()
			}
		}
		_, err := proc.client.callWithCancelAndGate(callCtx, "_session/steering", map[string]any{
			"sessionId": proc.acpSessionID,
			"prompt":    buildACPSteerPromptBlocks(text, atts),
			"_meta": map[string]any{
				"steering": map[string]any{
					"idleBehavior": "promptRequired",
				},
			},
		}, &steerRes, nil, 0, steerBeforeWrite)
		close(stopWatch)
		cancelCall()

		if err == nil && steerRes.Outcome == "injected" {
			ids := make([]string, 0, len(steered))
			for _, it := range steered {
				if it.ID != "" {
					ids = append(ids, it.ID)
				}
			}
			emitEvent(Event{
				Kind:              EventUserInjected,
				Text:              text,
				Attachments:       atts,
				injectedPromptIDs: ids,
			})
			return true
		}

		// Not injected (e.g. promptRequired, failed, or RPC error): restore prompts
		// to the front of the queue so post-turn handoff sends them cleanly without
		// spin-looping inside the current turn.
		if turnCtx.Err() == nil && req.requeueSteer != nil {
			req.requeueSteer(steered)
		}
		return false
	}

	if !drainAndSteer() {
		return
	}

	for {
		select {
		case <-turnCtx.Done():
			return
		case <-stopSteerCh:
			return
		case <-req.steerNotify:
			if !drainAndSteer() {
				return
			}
		case <-pollCh:
			if !drainAndSteer() {
				return
			}
		}
	}
}

func (b *ACPBackend) ensureSessionProc(ctx context.Context, req TurnRequest) (*acpSessionProc, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if req.guard != nil {
		if err := req.guard.CheckTransport(); err != nil {
			return nil, false, err
		}
	}
	reqSID := strings.TrimSpace(req.CLISessionID)
	if req.CLISessionEpoch != req.ContextEpoch {
		reqSID = ""
	}
	b.mu.Lock()
	if b.procs == nil {
		b.procs = make(map[string]*acpSessionProc)
	}
	existing := b.procs[req.SessionID]
	var warm *acpSessionProc
	// Claim the pre-warmed proc only if it has never processed a turn and we
	// don't have a live session proc or an explicit external CLISessionID to resume.
	if existing == nil && reqSID == "" && b.warmProc != nil &&
		!b.warmProc.client.isClosed() && !b.warmProc.isUsedTurn() && b.warmProc.matchesWorkspace(req) {
		warm = b.warmProc
		b.warmProc = nil
		warm.setContextEpoch(req.ContextEpoch)
		b.procs[req.SessionID] = warm
		warm.touch()
	}
	if existing != nil {
		existing.touch() // not idle: closeIdleProcs must leave it to this turn
	}
	b.mu.Unlock()

	if warm != nil {
		if req.guard != nil {
			if err := req.guard.CheckTransport(); err != nil {
				b.dropSessionProc(req.SessionID, warm)
				return nil, false, err
			}
		}
		return warm, false, nil
	}

	if existing != nil && !existing.client.isClosed() && existing.matchesWorkspace(req) && !req.ForkCLISession &&
		existing.getContextEpoch() == req.ContextEpoch {
		if (reqSID != "" && reqSID == existing.acpSessionID) || (reqSID == "" && (!existing.isUsedTurn() || req.ContextEpoch == 0)) {
			if req.guard != nil {
				if err := req.guard.CheckTransport(); err != nil {
					b.dropSessionProc(req.SessionID, existing)
					return nil, false, err
				}
			}
			return existing, existing.isUsedTurn(), nil
		}
	}
	if existing != nil {
		b.dropSessionProc(req.SessionID, existing)
	}

	proc, err := b.spawnAndInitProc(ctx, req)
	if err != nil {
		return nil, false, err
	}
	if req.guard != nil {
		if gErr := req.guard.CheckTransport(); gErr != nil {
			proc.close()
			return nil, false, gErr
		}
	}
	if proc.resumedViaLoad {
		proc.markUsedTurn()
	}

	b.mu.Lock()
	if b.procs == nil {
		b.procs = make(map[string]*acpSessionProc)
	}
	b.procs[req.SessionID] = proc
	proc.touch()
	b.scheduleIdleCheckLocked()
	b.probeStatus = ACPProbeStatus{
		Probed:       true,
		Connected:    true,
		AgentName:    proc.agentName,
		AgentVersion: proc.agentVersion,
		ModelCount:   len(b.cachedModels),
		CurrentModel: b.currentModel,
		MCPAttached:  proc.mcpTransport != "",
		MCPTransport: proc.mcpTransport,
		ProbedAt:     time.Now(),
	}
	b.mu.Unlock()
	return proc, proc.resumedViaLoad, nil
}

func (b *ACPBackend) dropSessionProc(sessionID string, proc *acpSessionProc) {
	b.mu.Lock()
	if b.procs != nil {
		if b.procs[sessionID] == proc {
			delete(b.procs, sessionID)
		}
		for sid, p := range b.procs {
			if p == proc {
				delete(b.procs, sid)
			}
		}
	}
	b.mu.Unlock()
	if proc != nil {
		proc.close()
	}
}

func (b *ACPBackend) spawnAndInitProc(ctx context.Context, req TurnRequest) (*acpSessionProc, error) {
	checkGuard := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if req.guard != nil {
			return req.guard.CheckTransport()
		}
		return nil
	}
	if err := checkGuard(); err != nil {
		return nil, err
	}
	if !req.requireMCPAttach && !req.DisableTools && !b.suggestionsOnly {
		req.reviewSource = rand.Text()
	}
	proc := &acpSessionProc{
		procID:           rand.Text(),
		reviewSource:     req.reviewSource,
		backend:          b,
		primaryRoot:      req.PrimaryRoot,
		requireMCPAttach: req.requireMCPAttach,
		mcpRoot:          req.mcpToolRoot(),
		contextEpoch:     req.ContextEpoch,
	}

	client, err := startACPStdioClient(b.Info.Path, b.Info.Args, b.Info.Env, req.PrimaryRoot, proc.handleNotify, proc.bindRequest)
	if err != nil {
		return nil, fmt.Errorf("启动 %s 失败: %w", b.Info.Name, err)
	}
	proc.client = client

	initCtx, cancel := context.WithTimeout(ctx, acpInitTimeout)
	defer cancel()

	var initRes struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession     bool `json:"loadSession"`
			MCPCapabilities *struct {
				HTTP bool `json:"http"`
				SSE  bool `json:"sse"`
			} `json:"mcpCapabilities"`
		} `json:"agentCapabilities"`
		AgentInfo struct {
			Name    string `json:"name"`
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"agentInfo"`
		Meta *struct {
			Steering *struct {
				Supported bool `json:"supported"`
			} `json:"steering"`
		} `json:"_meta"`
	}
	if err := client.call(initCtx, "initialize", map[string]any{
		"protocolVersion":    acpProtocolVersion,
		"clientCapabilities": map[string]any{},
		"clientInfo": map[string]any{
			"name":    "gode",
			"version": "0.5.1",
		},
	}, &initRes); err != nil {
		client.close()
		if isRouteAbortError(err) {
			return nil, err
		}
		return nil, fmt.Errorf("%s ACP initialize 失败: %w", b.Info.Name, err)
	}
	if err := checkGuard(); err != nil {
		client.close()
		return nil, err
	}
	proc.canLoadSession = initRes.AgentCapabilities.LoadSession
	proc.supportsSteering = initRes.Meta != nil && initRes.Meta.Steering != nil && initRes.Meta.Steering.Supported
	proc.agentName = initRes.AgentInfo.Title
	if proc.agentName == "" {
		proc.agentName = initRes.AgentInfo.Name
	}
	proc.agentVersion = initRes.AgentInfo.Version
	caps := ACPMCPCapabilities{
		Probed:       true,
		AgentName:    proc.agentName,
		AgentVersion: proc.agentVersion,
	}
	if initRes.AgentCapabilities.MCPCapabilities != nil {
		caps.HTTP = initRes.AgentCapabilities.MCPCapabilities.HTTP
		caps.SSE = initRes.AgentCapabilities.MCPCapabilities.SSE
	}
	proc.mcpCaps = caps
	b.mu.Lock()
	b.mcpCaps = caps
	b.mu.Unlock()

	gwURL, gwTok := b.gatewayConfig()
	primaryMCP, primaryKind, stdioMCP := buildACPMCPServerCandidates(b.GodeBinaryPath, req, gwURL, gwTok)
	if b.suggestionsOnly {
		primaryMCP, primaryKind, stdioMCP = nil, "", nil
	}
	if !caps.HTTP && primaryKind == "http" {
		// Per ACP session-setup spec, HTTP MCP requires explicit mcpCapabilities.http=true
		// (omitted mcpCapabilities defaults to stdio-only). Skip doomed HTTP and prefer stdio.
		if len(stdioMCP) > 0 {
			primaryMCP, primaryKind = stdioMCP, "stdio"
		} else {
			primaryMCP, primaryKind = nil, ""
		}
	}
	if req.requireMCPAttach && len(primaryMCP) == 0 {
		client.close()
		return nil, fmt.Errorf("%s requires an attached workspace MCP server", b.Info.Name)
	}

	callWithMCPFallback := func(method string, baseParams map[string]any, out *acpSessionCreateResult) (string, error) {
		tryWith := func(servers []map[string]any) error {
			if err := checkGuard(); err != nil {
				return err
			}
			params := make(map[string]any, len(baseParams)+1)
			for k, v := range baseParams {
				params[k] = v
			}
			if len(servers) == 0 {
				params["mcpServers"] = []any{}
			} else {
				params["mcpServers"] = servers
			}
			err := client.call(initCtx, method, params, out)
			if err != nil {
				return err
			}
			return checkGuard()
		}
		if len(primaryMCP) > 0 {
			if err := tryWith(primaryMCP); err == nil || req.requireMCPAttach || isRouteAbortError(err) {
				return primaryKind, err
			}
		}
		if len(stdioMCP) > 0 && primaryKind != "stdio" {
			if err := tryWith(stdioMCP); err == nil || isRouteAbortError(err) {
				return "stdio", err
			}
		}
		err := tryWith(nil)
		return "", err
	}

	// Try session/load if resuming an existing ACP/Codex session belonging to
	// the exact same ContextEpoch and the agent supports it.
	if sid := strings.TrimSpace(req.CLISessionID); sid != "" && req.CLISessionEpoch == req.ContextEpoch && proc.canLoadSession && !req.ForkCLISession {
		if err := checkGuard(); err != nil {
			client.close()
			return nil, err
		}
		var loadRes acpSessionCreateResult
		transport, loadErr := callWithMCPFallback("session/load", map[string]any{
			"sessionId": sid,
			"cwd":       acpEffectiveCwd(req.PrimaryRoot),
		}, &loadRes)
		if loadErr != nil && isRouteAbortError(loadErr) {
			client.close()
			return nil, loadErr
		}
		if loadErr == nil {
			if err := checkGuard(); err != nil {
				client.close()
				return nil, err
			}
			proc.acpSessionID = sid
			if loadRes.SessionID != "" {
				proc.acpSessionID = loadRes.SessionID
			}
			proc.resumedViaLoad = true
			proc.mcpTransport = transport
			b.ingestSessionMetadata(proc, loadRes)
			return proc, nil
		}
	}

	// The same transport policy applies to both a resumed session and a new one.
	if err := checkGuard(); err != nil {
		client.close()
		return nil, err
	}
	var newRes acpSessionCreateResult
	transport, newErr := callWithMCPFallback("session/new", map[string]any{
		"cwd": acpEffectiveCwd(req.PrimaryRoot),
	}, &newRes)
	if newErr != nil {
		client.close()
		if isRouteAbortError(newErr) {
			return nil, newErr
		}
		return nil, fmt.Errorf("%s 创建 ACP 会话失败: %w", b.Info.Name, newErr)
	}
	if err := checkGuard(); err != nil {
		client.close()
		return nil, err
	}
	if strings.TrimSpace(newRes.SessionID) == "" {
		client.close()
		return nil, fmt.Errorf("%s 未返回有效的 ACP sessionId", b.Info.Name)
	}
	proc.acpSessionID = newRes.SessionID
	proc.mcpTransport = transport
	b.ingestSessionMetadata(proc, newRes)
	return proc, nil
}

func (b *ACPBackend) applyTurnConfig(ctx context.Context, proc *acpSessionProc, req TurnRequest) error {
	if req.guard != nil {
		if err := req.guard.CheckTransport(); err != nil {
			return err
		}
	}
	cfgCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	b.mu.Lock()
	availModes := b.availableModes
	collabID := b.collabConfigID
	effortID := b.effortConfigID
	fastID := b.fastConfigID
	fastOnVal := b.fastOnValue
	fastOffVal := b.fastOffValue
	b.mu.Unlock()

	// 1. Mode / permission policy (adapted to the exact mode IDs advertised by this ACP server!).
	desiredMode := acpModeForRequest(req.Mode, req.Approval, availModes)
	if req.schedulePermission != "" || b.suggestionsOnly {
		// ACP mode IDs are provider-specific. "plan" and "accept-edits" do
		// not guarantee that native tools ask before modifying the workspace.
		if !proc.supportsReadOnly && proc.readOnlyOptionID == "" {
			return fmt.Errorf("%s does not advertise a read-only native mode", b.Info.Name)
		}
	} else if desiredMode != "" && desiredMode != proc.lastMode {
		if err := proc.client.call(cfgCtx, "session/set_mode", map[string]any{
			"sessionId": proc.acpSessionID,
			"modeId":    desiredMode,
		}, nil); err == nil {
			proc.lastMode = desiredMode
		}
	}

	// 1b. Orthogonal collaboration_mode (e.g. Codex ACP's Plan mode toggle).
	if collabID != "" {
		collabVal := "default"
		if req.Mode == ModePlan {
			collabVal = "plan"
		}
		if collabVal != proc.lastCollabMode {
			if err := proc.client.call(cfgCtx, "session/set_config_option", map[string]any{
				"sessionId": proc.acpSessionID,
				"configId":  collabID,
				"value":     collabVal,
			}, nil); err == nil {
				proc.lastCollabMode = collabVal
			}
		}
	}

	// 2. Model override.
	model := strings.TrimSpace(req.Model)
	if model != "" && !strings.EqualFold(model, "default") && model != proc.lastModel {
		err := proc.client.call(cfgCtx, "session/set_config_option", map[string]any{
			"sessionId": proc.acpSessionID,
			"configId":  "model",
			"value":     model,
		}, nil)
		if err != nil {
			err = proc.client.call(cfgCtx, "session/set_model", map[string]any{
				"sessionId": proc.acpSessionID,
				"modelId":   model,
			}, nil)
		}
		if err == nil {
			proc.lastModel = model
			proc.currentModel = model
		} else if b.suggestionsOnly && proc.currentModel != model {
			return fmt.Errorf("%s could not select the requested model: %w", b.Info.Name, err)
		}
	}

	// 3. Thinking / reasoning effort.
	effort := strings.TrimSpace(req.Effort)
	if effort != "" && !strings.EqualFold(effort, "default") && effort != proc.lastEffort {
		if effortID == "" {
			effortID = "thought_level"
		}
		if err := proc.client.call(cfgCtx, "session/set_config_option", map[string]any{
			"sessionId": proc.acpSessionID,
			"configId":  effortID,
			"value":     effort,
		}, nil); err == nil {
			proc.lastEffort = effort
		}
	}

	// 4. Optional Fast / Speed mode config option (e.g. Codex ACP's `fast-mode`: "on"/"off").
	if fastID != "" {
		tierVal := fastOffVal
		if tierVal == "" {
			tierVal = "off"
		}
		if IsFastServiceTier(req.ServiceTier) {
			tierVal = fastOnVal
			if tierVal == "" {
				tierVal = "on"
			}
		}
		if tierVal != proc.lastFastTier {
			if err := proc.client.call(cfgCtx, "session/set_config_option", map[string]any{
				"sessionId": proc.acpSessionID,
				"configId":  fastID,
				"value":     tierVal,
			}, nil); err == nil {
				proc.lastFastTier = tierVal
			}
		}
	}
	if req.schedulePermission != "" || b.suggestionsOnly {
		// Apply this last, after model/collaboration settings that can alter
		// agent defaults. Require a positive ACK before sending the prompt.
		method := "session/set_mode"
		params := map[string]any{"sessionId": proc.acpSessionID, "modeId": "read-only"}
		if !proc.supportsReadOnly {
			// Some ACP agents expose the sandbox only through the newer config
			// option API. The exact option and value must have been advertised.
			method = "session/set_config_option"
			params = map[string]any{"sessionId": proc.acpSessionID, "configId": proc.readOnlyOptionID, "value": "read-only"}
		}
		if err := proc.client.call(cfgCtx, method, params, nil); err != nil {
			return fmt.Errorf("%s did not accept read-only native mode: %w", b.Info.Name, err)
		}
		proc.lastMode = "read-only"
	}
	return nil
}

type acpSessionCreateResult struct {
	SessionID string `json:"sessionId"`
	Modes     *struct {
		CurrentModeID  string `json:"currentModeId"`
		AvailableModes []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"availableModes"`
	} `json:"modes"`
	Models *struct {
		CurrentModelID  string `json:"currentModelId"`
		AvailableModels []struct {
			ModelID     string `json:"modelId"`
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"availableModels"`
	} `json:"models"`
	ConfigOptions []acpConfigOption `json:"configOptions"`
}

type acpConfigOption struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Category     string          `json:"category"`
	CurrentValue string          `json:"currentValue"`
	Options      json.RawMessage `json:"options"`
}

type acpConfigChoice struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

func parseACPConfigChoices(raw json.RawMessage) []acpConfigChoice {
	if len(raw) == 0 {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var out []acpConfigChoice
	for _, it := range items {
		var grp struct {
			Group   string            `json:"group"`
			Options []acpConfigChoice `json:"options"`
		}
		if json.Unmarshal(it, &grp) == nil && len(grp.Options) > 0 {
			out = append(out, grp.Options...)
			continue
		}
		var ch acpConfigChoice
		if json.Unmarshal(it, &ch) == nil && strings.TrimSpace(ch.Value) != "" {
			out = append(out, ch)
		}
	}
	return out
}

func (b *ACPBackend) ingestSessionMetadata(proc *acpSessionProc, res acpSessionCreateResult) {
	var (
		models         []ModelOption
		efforts        []string
		effortConfigID string
		fastConfigID   string
		fastOnVal      string
		fastOffVal     string
		collabConfigID string
		availModes     = make(map[string]bool)
		seenModels     = make(map[string]bool)
	)

	if res.Modes != nil {
		for _, m := range res.Modes.AvailableModes {
			if id := strings.TrimSpace(m.ID); id != "" {
				availModes[id] = true
			}
		}
	}
	proc.supportsReadOnly = availModes["read-only"]

	// Prefer clean configOptions (avoids Cartesian-product effort-expanded legacy
	// models.availableModels on Antigravity & Codex ACP!).
	for _, opt := range res.ConfigOptions {
		idLow := strings.ToLower(strings.TrimSpace(opt.ID))
		catLow := strings.ToLower(strings.TrimSpace(opt.Category))
		choices := parseACPConfigChoices(opt.Options)
		switch {
		case catLow == "thought_level" || idLow == "thought_level" || idLow == "reasoning_effort" || idLow == "effort":
			effortConfigID = opt.ID
			for _, c := range choices {
				if v := strings.TrimSpace(c.Value); v != "" {
					efforts = append(efforts, v)
				}
			}
		case catLow == "speed" || idLow == "fast-mode" || idLow == "fast_mode" || idLow == "service_tier" || idLow == "speed":
			fastConfigID = opt.ID
			for _, c := range choices {
				vLow := strings.ToLower(strings.TrimSpace(c.Value))
				switch vLow {
				case "on", "fast", "priority", "true", "enabled":
					if fastOnVal == "" {
						fastOnVal = c.Value
					}
				case "off", "default", "standard", "false", "disabled":
					if fastOffVal == "" {
						fastOffVal = c.Value
					}
				}
			}
		case catLow == "collaboration_mode" || idLow == "collaboration_mode":
			collabConfigID = opt.ID
		case catLow == "mode" || idLow == "mode":
			for _, c := range choices {
				if v := strings.TrimSpace(c.Value); v != "" {
					availModes[v] = true
					if v == "read-only" {
						proc.readOnlyOptionID = opt.ID
					}
				}
			}
		case catLow == "model" || idLow == "model":
			if opt.CurrentValue != "" && proc.currentModel == "" {
				proc.currentModel = opt.CurrentValue
			}
			for _, c := range choices {
				id := strings.TrimSpace(c.Value)
				if id == "" || seenModels[id] {
					continue
				}
				seenModels[id] = true
				lbl := strings.TrimSpace(c.Name)
				if lbl == "" {
					lbl = id
				}
				models = append(models, ModelOption{ID: id, Label: lbl, ResolvedID: id})
			}
		}
	}

	// Fall back to legacy res.Models.AvailableModels ONLY when configOptions had no model list.
	if len(models) == 0 && res.Models != nil {
		if res.Models.CurrentModelID != "" && proc.currentModel == "" {
			proc.currentModel = res.Models.CurrentModelID
		}
		for _, m := range res.Models.AvailableModels {
			id := strings.TrimSpace(m.ModelID)
			if id == "" || seenModels[id] {
				continue
			}
			seenModels[id] = true
			lbl := strings.TrimSpace(m.Name)
			if lbl == "" {
				lbl = id
			}
			models = append(models, ModelOption{ID: id, Label: lbl, ResolvedID: id})
		}
	}

	if len(efforts) == 0 {
		efforts = []string{"low", "medium", "high"}
	}
	fastTier := ""
	if fastConfigID != "" {
		fastTier = "fast"
	}
	for i := range models {
		models[i].Efforts = append([]string(nil), efforts...)
		models[i].FastTier = fastTier
		if proc.currentModel != "" && strings.EqualFold(models[i].ID, proc.currentModel) && models[i].Badge == "" {
			models[i].Badge = "默认"
		}
	}

	b.mu.Lock()
	if len(models) > 0 {
		b.cachedModels = models
	}
	if len(efforts) > 0 {
		b.cachedEfforts = efforts
	}
	if proc.currentModel != "" {
		b.currentModel = proc.currentModel
	}
	if effortConfigID != "" {
		b.effortConfigID = effortConfigID
	}
	if fastConfigID != "" {
		b.fastConfigID = fastConfigID
		b.fastOnValue = fastOnVal
		b.fastOffValue = fastOffVal
	}
	if collabConfigID != "" {
		b.collabConfigID = collabConfigID
	}
	if len(availModes) > 0 {
		b.availableModes = availModes
	}
	b.mu.Unlock()
}

func (b *ACPBackend) recordSlashCommands(cmds []string) {
	if len(cmds) == 0 {
		return
	}
	b.mu.Lock()
	seen := make(map[string]bool, len(b.cachedSlashCommands))
	for _, c := range b.cachedSlashCommands {
		seen[c] = true
	}
	for _, c := range cmds {
		if c != "" && !seen[c] {
			seen[c] = true
			b.cachedSlashCommands = append(b.cachedSlashCommands, c)
		}
	}
	b.mu.Unlock()
}

func acpModeForRequest(mode AgentMode, approval ApprovalPolicy, availModes map[string]bool) string {
	has := func(id string) bool {
		return len(availModes) > 0 && availModes[id]
	}

	// Codex ACP style modes: read-only / workspace-write / agent / agent-full-access
	if has("workspace-write") || has("agent-full-access") || has("read-only") {
		if mode == ModePlan || mode == ModeAsk {
			if has("read-only") {
				return "read-only"
			}
		}
		switch approval {
		case ApprovalBypass:
			if has("agent-full-access") {
				return "agent-full-access"
			}
		case ApprovalAuto:
			if has("agent") {
				return "agent"
			}
		case ApprovalReadOnly:
			if has("read-only") {
				return "read-only"
			}
		default:
			if has("workspace-write") {
				return "workspace-write"
			}
		}
	}

	// Standard ACP / Antigravity style modes: plan / accept-edits / auto / default
	if mode == ModePlan || mode == ModeAsk {
		return "plan"
	}
	switch approval {
	case ApprovalAuto, ApprovalBypass:
		return "auto"
	case ApprovalReadOnly:
		return "default"
	default:
		return "accept-edits"
	}
}

func acpEffectiveCwd(primaryRoot string) string {
	if p := strings.TrimSpace(primaryRoot); p != "" {
		return p
	}
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		return cwd
	}
	return "."
}

func buildACPMCPServers(godeBin, primaryRoot string, requireAttach bool) []map[string]any {
	if strings.TrimSpace(primaryRoot) == "" {
		return []map[string]any{}
	}
	bin := strings.TrimSpace(godeBin)
	if bin == "" {
		if exe, err := os.Executable(); err == nil && exe != "" {
			bin = exe
		}
	}
	if bin == "" {
		return []map[string]any{}
	}
	return []map[string]any{
		{
			"name":    "gode",
			"command": bin,
			"args":    godeMCPArgs(primaryRoot, requireAttach),
			"env":     []any{},
		},
	}
}

func buildACPMCPServerCandidates(godeBin string, req TurnRequest, gatewayURL, internalToken string) (primary []map[string]any, primaryKind string, stdio []map[string]any) {
	primaryRoot := req.mcpToolRoot()
	stdio = buildACPMCPServers(godeBin, primaryRoot, req.requireMCPAttach)
	if req.reviewSource != "" && !req.requireMCPAttach && len(stdio) != 0 {
		stdio[0]["env"] = []map[string]string{{"name": engine.ReviewSourceEnv, "value": req.reviewSource}}
	}
	if !req.requireMCPAttach && strings.TrimSpace(gatewayURL) != "" && strings.TrimSpace(internalToken) != "" {
		headers := []map[string]string{
			{"name": "X-Gode-Internal-Token", "value": internalToken},
			{"name": "X-Gode-Source", "value": "builtin-acp"},
		}
		if req.reviewSource != "" {
			headers = append(headers, map[string]string{"name": engine.ReviewSourceHeader, "value": req.reviewSource})
		}
		httpEntry := []map[string]any{
			{
				"type":    "http",
				"name":    "gode",
				"url":     buildGatewayWorkspaceURL(gatewayURL, primaryRoot),
				"headers": headers,
			},
		}
		return httpEntry, "http", stdio
	}
	if len(stdio) > 0 {
		return stdio, "stdio", stdio
	}
	return nil, "", nil
}

// --- Active Session & Turn State ---

type acpSessionProc struct {
	procID           string
	reviewSource     string
	requireMCPAttach bool
	mcpRoot          string
	supportsReadOnly bool
	readOnlyOptionID string
	backend          *ACPBackend
	client           *acpStdioClient
	primaryRoot      string
	acpSessionID     string
	currentModel     string
	agentName        string
	agentVersion     string
	canLoadSession   bool
	supportsSteering bool
	resumedViaLoad   bool
	mcpCaps          ACPMCPCapabilities
	mcpTransport     string // actual transport attached to this session
	lastMode         string
	lastCollabMode   string
	lastModel        string
	lastEffort       string
	lastFastTier     string

	mu              sync.Mutex
	contextEpoch    uint64
	usedTurn        bool
	opBusy          bool
	opDone          chan struct{}
	activeTurn      *acpTurnState
	lastUsed        time.Time
	pendingCommands []string
}

func (p *acpSessionProc) getContextEpoch() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.contextEpoch
}

func (p *acpSessionProc) setContextEpoch(epoch uint64) {
	p.mu.Lock()
	p.contextEpoch = epoch
	p.mu.Unlock()
}

func (p *acpSessionProc) isUsedTurn() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.usedTurn
}

func (p *acpSessionProc) markUsedTurn() {
	p.mu.Lock()
	p.usedTurn = true
	p.mu.Unlock()
}

func (p *acpSessionProc) matchesWorkspace(req TurnRequest) bool {
	return p.primaryRoot == req.PrimaryRoot && p.requireMCPAttach == req.requireMCPAttach &&
		(!req.requireMCPAttach || p.mcpRoot == req.mcpToolRoot())
}

func (p *acpSessionProc) close() {
	if p.client != nil {
		p.client.close()
	}
}

func (p *acpSessionProc) setActiveTurn(t *acpTurnState) {
	p.mu.Lock()
	// Commands can arrive while RunTurn configures the session, after its
	// initial drain. Deliver them outside the lock, then atomically switch
	// to live delivery once no more notifications are queued.
	for len(p.pendingCommands) > 0 {
		cmds := p.pendingCommands
		p.pendingCommands = nil
		p.mu.Unlock()
		t.emit(Event{Kind: EventSessionInit, SlashCommands: cmds, MCPProcID: p.procID})
		p.mu.Lock()
	}
	p.activeTurn = t
	p.mu.Unlock()
}

func (p *acpSessionProc) clearActiveTurn(t *acpTurnState) {
	p.mu.Lock()
	if p.activeTurn == t {
		p.activeTurn = nil
	}
	p.mu.Unlock()
}

func (p *acpSessionProc) acquireTurnOp(ctx context.Context) (chan struct{}, error) {
	for {
		p.mu.Lock()
		if !p.opBusy {
			done := make(chan struct{})
			p.opBusy = true
			p.opDone = done
			p.mu.Unlock()
			return done, nil
		}
		wait := p.opDone
		p.mu.Unlock()
		select {
		case <-wait:
		case <-p.client.closeCh:
			return nil, p.client.closedError()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (p *acpSessionProc) releaseTurnOp(done chan struct{}, t *acpTurnState) {
	p.mu.Lock()
	if t != nil && p.activeTurn == t {
		p.activeTurn = nil
	}
	if p.opDone == done {
		p.opBusy = false
		p.lastUsed = time.Now()
		p.opDone = nil
		close(done)
	}
	p.mu.Unlock()
}

func (p *acpSessionProc) tryBeginMCPReload(t *acpTurnState) (chan struct{}, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.opBusy || p.activeTurn != nil {
		return nil, false
	}
	done := make(chan struct{})
	p.opBusy = true
	p.opDone = done
	p.activeTurn = t
	return done, true
}

func (p *acpSessionProc) endMCPReload(t *acpTurnState, done chan struct{}) {
	p.mu.Lock()
	if p.activeTurn == t {
		p.activeTurn = nil
	}
	if p.opDone == done {
		p.opBusy = false
		p.lastUsed = time.Now()
		p.opDone = nil
		close(done)
	}
	p.mu.Unlock()
}

func (p *acpSessionProc) takePendingCommands() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.pendingCommands) == 0 {
		return nil
	}
	out := append([]string(nil), p.pendingCommands...)
	p.pendingCommands = nil
	return out
}

func (p *acpSessionProc) handleNotify(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	var env struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &env) != nil || len(env.Update) == 0 {
		return
	}

	var head struct {
		SessionUpdate string `json:"sessionUpdate"`
	}
	if json.Unmarshal(env.Update, &head) != nil {
		return
	}

	// Capture available_commands_update even if it arrives right after session/new
	// before session/prompt starts.
	if head.SessionUpdate == "available_commands_update" {
		var payload struct {
			AvailableCommands []struct {
				Name string `json:"name"`
			} `json:"availableCommands"`
		}
		if json.Unmarshal(env.Update, &payload) == nil && len(payload.AvailableCommands) > 0 {
			cmds := make([]string, 0, len(payload.AvailableCommands))
			for _, c := range payload.AvailableCommands {
				name := strings.TrimPrefix(strings.TrimSpace(c.Name), "/")
				if name != "" {
					cmds = append(cmds, name)
				}
			}
			if p.backend != nil {
				p.backend.recordSlashCommands(cmds)
			}
			p.mu.Lock()
			t := p.activeTurn
			if t == nil {
				p.pendingCommands = append(p.pendingCommands, cmds...)
			}
			p.mu.Unlock()
			if t != nil {
				t.emit(Event{Kind: EventSessionInit, SlashCommands: cmds, MCPProcID: p.procID})
			}
		}
		return
	}

	p.mu.Lock()
	turn := p.activeTurn
	p.mu.Unlock()
	if turn == nil || (env.SessionID != "" && turn.acpSessionID != env.SessionID) {
		return
	}
	turn.handleUpdate(head.SessionUpdate, env.Update)
}

type acpRequestHandler func(context.Context, string, json.RawMessage) (any, *acpRPCError)

// Bind on the reader goroutine, before dispatching a potentially blocking
// approval. A late goroutine must never pick up a newer turn's permissions.
func (p *acpSessionProc) bindRequest() acpRequestHandler {
	p.mu.Lock()
	turn := p.activeTurn
	p.mu.Unlock()
	return func(ctx context.Context, method string, params json.RawMessage) (any, *acpRPCError) {
		if method != "session/request_permission" {
			return nil, &acpRPCError{Code: -32601, Message: "method not supported by gode client: " + method}
		}
		if turn == nil || p.backend != nil && p.backend.suggestionsOnly {
			return acpCancelledOutcome(), nil
		}
		return turn.handlePermissionRequest(ctx, params), nil
	}
}

type acpToolTracker struct {
	cancelPermission context.CancelFunc
	permissionSeen   bool
	subagent, spawn  bool
	name             string
	title            string
	kind             string
	inputJSON        string
	startedAt        time.Time
	started          bool
	done             bool
	planApplied      bool
	planAppliedInput string
	planBaseSteps    []PlanStep
	planBaseIntro    string
}

type acpTurnState struct {
	request                TurnRequest
	procID                 string
	acpSessionID, provider string
	schedulePermission     SchedulePermission
	ctx                    context.Context
	sessionID              string
	mode                   AgentMode
	approval               ApprovalPolicy
	emit                   func(Event)
	broker                 *ApprovalBroker

	mu         sync.Mutex
	tools      map[string]*acpToolTracker
	childCalls map[string]string // provider agent ID -> spawning tool call
	planSteps  []PlanStep
	planIntro  string
}

func (t *acpTurnState) handleUpdate(kind string, raw json.RawMessage) {
	switch kind {
	case "agent_thought_chunk":
		if txt := extractACPChunkText(raw); txt != "" {
			t.emit(Event{Kind: EventThinkingDelta, Text: txt})
		}

	case "agent_message_chunk":
		if txt := extractACPChunkText(raw); txt != "" {
			t.emit(Event{Kind: EventTextDelta, Text: txt})
		}

	case "tool_call", "tool_call_update":
		t.handleToolUpdate(raw)

	case "plan":
		t.mu.Lock()
		steps, intro, ok := ApplyPlanUpdateJSON(t.planSteps, t.planIntro, raw)
		if ok {
			t.planSteps = slices.Clone(steps)
			t.planIntro = intro
		}
		t.mu.Unlock()
		if ok {
			t.emit(Event{Kind: EventPlanUpdate, PlanSteps: steps, PlanIntro: intro})
		}

	case "usage_update":
		var u struct {
			Used         int     `json:"used"`
			Size         int     `json:"size"`
			InputTokens  int     `json:"inputTokens"`
			OutputTokens int     `json:"outputTokens"`
			CostUSD      float64 `json:"costUsd"`
			Cost         *struct {
				Amount   float64 `json:"amount"`
				Currency string  `json:"currency"`
			} `json:"cost"`
		}
		if json.Unmarshal(raw, &u) == nil {
			costUSD := u.CostUSD
			if costUSD == 0 && u.Cost != nil && u.Cost.Amount > 0 {
				costUSD = u.Cost.Amount
			}
			if u.Used > 0 || u.Size > 0 || u.InputTokens > 0 || u.OutputTokens > 0 || costUSD > 0 {
				t.emit(Event{
					Kind:          EventUsage,
					InputTokens:   u.InputTokens,
					OutputTokens:  u.OutputTokens,
					ContextUsed:   u.Used,
					ContextWindow: u.Size,
					CostUSD:       costUSD,
				})
			}
		}
	}
}

func (t *acpTurnState) handleToolUpdate(raw json.RawMessage) {
	var p struct {
		ToolCallID string          `json:"toolCallId"`
		Name       string          `json:"name"`
		Title      string          `json:"title"`
		Kind       string          `json:"kind"`
		Status     string          `json:"status"`
		RawInput   json.RawMessage `json:"rawInput"`
		RawOutput  json.RawMessage `json:"rawOutput"`
		Content    json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &p) != nil || p.ToolCallID == "" {
		return
	}

	t.mu.Lock()
	tr := t.tools[p.ToolCallID]
	if tr == nil {
		tr = &acpToolTracker{startedAt: time.Now()}
		t.tools[p.ToolCallID] = tr
	}
	if p.Name != "" {
		tr.name = p.Name
	}
	if p.Title != "" {
		tr.title = p.Title
	}
	if p.Kind != "" {
		tr.kind = p.Kind
	}
	if len(p.RawInput) > 0 && string(p.RawInput) != "null" {
		input := mergeACPInput(tr.inputJSON, string(p.RawInput))
		if tr.cancelPermission != nil && input != tr.inputJSON {
			// The displayed request applies only to its original arguments.
			tr.cancelPermission()
		}
		tr.inputJSON = input
	}

	toolName := tr.name
	if toolName == "" {
		toolName = tr.title
	}
	if toolName == "" {
		toolName = tr.kind
	}
	statusLow := strings.ToLower(strings.TrimSpace(p.Status))
	updates, child := t.agentEvents(tr, p.ToolCallID, toolName, statusLow, p.RawOutput, p.Content)
	if child {
		t.mu.Unlock()
		for _, event := range updates {
			t.emit(event)
		}
		return
	}
	meta := ClassifyTool(toolName, tr.inputJSON)
	if meta.Target == "" && tr.title != "" && tr.title != meta.CanonicalName {
		meta.Target = tr.title
	}
	if tr.kind == "read" || tr.kind == "search" || tr.kind == "fetch" {
		meta.ReadOnly = true
	}

	hasOutput := p.RawOutput != nil || p.Content != nil
	var startEv, progressEv, doneEv *Event
	if !tr.started {
		tr.started = true
		ev := Event{
			Kind:        EventToolStart,
			ToolCallID:  p.ToolCallID,
			toolKind:    tr.kind,
			ToolName:    meta.CanonicalName,
			DisplayVerb: meta.Verb,
			Target:      meta.Target,
			InputJSON:   tr.inputJSON,
			ReadOnly:    meta.ReadOnly,
			FilePath:    meta.FilePath,
		}
		startEv = &ev
	}

	if !tr.done && (statusLow == "completed" || statusLow == "failed" || statusLow == "error" || statusLow == "cancelled" || statusLow == "canceled") {
		tr.done = true
		if tr.cancelPermission != nil {
			tr.cancelPermission()
		}
		outText := extractACPToolOutput(p.RawOutput, p.Content)
		ev := Event{
			Kind:              EventToolDone,
			MCPProcID:         t.procID,
			ToolCallID:        p.ToolCallID,
			ToolName:          meta.CanonicalName,
			DisplayVerb:       meta.Verb,
			Target:            meta.Target,
			Output:            outText,
			outputSet:         hasOutput,
			InputJSON:         tr.inputJSON,
			toolKind:          tr.kind,
			permissionHandled: tr.permissionSeen || statusLow == "cancelled" || statusLow == "canceled",
			ReadOnly:          meta.ReadOnly,
			IsError:           statusLow != "completed",
			DurationMs:        time.Since(tr.startedAt).Milliseconds(),
			FilePath:          meta.FilePath,
		}
		if statusLow == "cancelled" || statusLow == "canceled" {
			ev.toolOutcome = "cancelled"
		}
		doneEv = &ev
	} else if !tr.done && isCommandTool(toolName, tr.kind) {
		// ACP tool_call_update replaces the previous content. Only expose a
		// provider's own snapshot, never interpret a terminal ID as a file.
		if hasOutput || (startEv == nil && len(p.RawInput) > 0) {
			progressEv = &Event{Kind: EventToolProgress, ToolCallID: p.ToolCallID,
				toolKind: tr.kind, InputJSON: tr.inputJSON, outputSet: hasOutput, Output: extractACPToolOutput(p.RawOutput, p.Content)}
		}
	}
	var planEv *Event
	if IsPlanToolName(toolName) && tr.inputJSON != "" && (doneEv == nil || !doneEv.IsError) {
		if !tr.planApplied || tr.planAppliedInput != tr.inputJSON {
			baseSteps := t.planSteps
			baseIntro := t.planIntro
			if tr.planApplied {
				baseSteps = tr.planBaseSteps
				baseIntro = tr.planBaseIntro
			}
			if steps, intro, ok := ApplyPlanUpdateJSON(baseSteps, baseIntro, []byte(tr.inputJSON)); ok {
				if !tr.planApplied {
					tr.planBaseSteps = slices.Clone(t.planSteps)
					tr.planBaseIntro = t.planIntro
					tr.planApplied = true
				}
				tr.planAppliedInput = tr.inputJSON
				t.planSteps = slices.Clone(steps)
				t.planIntro = intro
				ev := Event{Kind: EventPlanUpdate, PlanSteps: steps, PlanIntro: intro}
				planEv = &ev
			}
		}
	}
	t.mu.Unlock()

	for _, event := range updates {
		t.emit(event)
	}
	if startEv != nil {
		t.emit(*startEv)
	}
	if progressEv != nil {
		t.emit(*progressEv)
	}
	if doneEv != nil {
		t.emit(*doneEv)
	}
	if planEv != nil {
		t.emit(*planEv)
	}
}

func (t *acpTurnState) finalizePendingTools() {
	t.mu.Lock()
	var events []Event
	for id, tr := range t.tools {
		if tr.started && !tr.done && !tr.subagent {
			tr.done = true
			name := tr.name
			if name == "" {
				name = tr.title
			}
			meta := ClassifyTool(name, tr.inputJSON)
			events = append(events, Event{
				Kind:        EventToolDone,
				toolOutcome: "interrupted",
				MCPProcID:   t.procID,
				ToolCallID:  id,
				ToolName:    meta.CanonicalName,
				DisplayVerb: meta.Verb,
				Target:      meta.Target,
				ReadOnly:    meta.ReadOnly,
				DurationMs:  time.Since(tr.startedAt).Milliseconds(),
				FilePath:    meta.FilePath,
			})
		}
	}
	t.mu.Unlock()
	for _, ev := range events {
		t.emit(ev)
	}
}

// ACP tool updates, including the ToolCallUpdate inside request_permission,
// can provide only the newly available fields. Keep the command and cwd of
// this tool ID together, letting the latest spelling of either field win.
func mergeACPInput(previous, next string) string {
	if next == "" || next == "null" || next == "{}" {
		return previous
	}
	if previous == "" || previous == next {
		return next
	}
	var old, fields map[string]json.RawMessage
	if json.Unmarshal([]byte(previous), &old) != nil || json.Unmarshal([]byte(next), &fields) != nil || old == nil || fields == nil {
		return next
	}
	// Repeating the same fields in a status update must not invalidate a
	// live request just because the provider serialized keys in a new order.
	changed := false
	for key, v := range fields {
		if !bytes.Equal(v, old[key]) {
			changed = true
			break
		}
	}
	if !changed {
		return previous
	}
	for _, keys := range [][]string{commandInputKeys, commandDirectoryKeys} {
		for _, key := range keys {
			if _, ok := fields[key]; ok {
				for _, alias := range keys {
					delete(old, alias)
				}
				break
			}
		}
	}
	for key, value := range fields {
		old[key] = value
	}
	data, err := json.Marshal(old)
	if err != nil {
		return next
	}
	return string(data)
}

type acpPermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"` // "allow_once", "allow_always", "reject_once", "reject_always"
}

func (t *acpTurnState) handlePermissionRequest(reqCtx context.Context, raw json.RawMessage) map[string]any {
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string          `json:"toolCallId"`
			Name       string          `json:"name"`
			Title      string          `json:"title"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
		Options []acpPermissionOption `json:"options"`
	}
	if json.Unmarshal(raw, &p) != nil || reqCtx.Err() != nil || t.ctx != nil && t.ctx.Err() != nil ||
		t.acpSessionID != "" && t.acpSessionID != p.SessionID || t.request.DisableTools {
		return acpCancelledOutcome()
	}
	if t.schedulePermission != "" {
		// Only the bound Gode server can ask the user and enforce the policy
		// at the operation itself. A native elevation or an allow-always grant
		// would escape that boundary. Display titles/kinds aren't tool IDs.
		name := p.ToolCall.Name
		if strings.HasPrefix(name, "mcp__gode__") &&
			(t.schedulePermission != ScheduleReadOnly && t.mode != ModeAsk && t.mode != ModePlan || ClassifyTool(name, "").ReadOnly) {
			for _, opt := range p.Options {
				if opt.Kind == "allow_once" && opt.OptionID != "" {
					return acpSelectedOutcome(opt.OptionID)
				}
			}
		}
		if id := pickACPOption(p.Options, false, false); id != "" {
			return acpSelectedOutcome(id)
		}
		return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	}

	tc := p.ToolCall
	if tc.ToolCallID == "" {
		return acpCancelledOutcome()
	}
	input := string(tc.RawInput)
	t.mu.Lock()
	if t.tools == nil {
		t.tools = make(map[string]*acpToolTracker)
	}
	tr := t.tools[tc.ToolCallID]
	if tr == nil {
		tr = &acpToolTracker{startedAt: time.Now(), name: tc.Name, kind: tc.Kind, title: tc.Title, inputJSON: input}
		t.tools[tc.ToolCallID] = tr
	}
	if tr.done {
		t.mu.Unlock()
		return acpCancelledOutcome()
	}
	tr.permissionSeen = true
	if tc.Name == "" {
		tc.Name = tr.name
	}
	if tc.Title == "" {
		tc.Title = tr.title
	}
	if tc.Kind == "" || tr.kind == "execute" {
		tc.Kind = tr.kind
	}
	input = mergeACPInput(tr.inputJSON, input)
	if tr.cancelPermission != nil {
		if input != tr.inputJSON {
			tr.cancelPermission()
		}
		t.mu.Unlock()
		return acpCancelledOutcome()
	}
	tr.inputJSON = input
	t.mu.Unlock()
	name := tc.Name
	if name == "" {
		name = tc.Title
	}
	if name == "" {
		name = tc.Kind
	}
	kind := strings.ToLower(strings.TrimSpace(tc.Kind))
	pending := t.request.nativeApproval(t.provider, name, kind, input, tc.Title)
	pending.SessionID = t.sessionID
	choose := func(allow, always bool) map[string]any {
		if id := pickACPOption(p.Options, allow, always); id != "" {
			return acpSelectedOutcome(id)
		}
		return acpCancelledOutcome()
	}
	// Permission titles are untrusted. In particular, do not treat an
	// executable input as a read just because a provider labelled it so.
	readOnly := pending.Command == nil && kind != "execute" && kind != "edit" && kind != "delete" &&
		(ClassifyTool(tc.Name, input).ReadOnly || tc.Name == "" && (kind == "read" || kind == "search" || kind == "fetch"))
	if readOnly {
		return choose(true, false)
	}
	if t.approval == ApprovalReadOnly || t.mode == ModePlan || t.mode == ModeAsk {
		return choose(false, false)
	}
	if t.approval == ApprovalBypass || t.approval == ApprovalAuto && !pending.Command.needsReview() {
		return choose(true, true)
	}
	if t.broker == nil || pickACPOption(p.Options, true, false) == "" {
		return choose(false, false)
	}
	// A tool may be withdrawn while its permission card is displayed.
	// Register under the same lock as tool completion and reject duplicates.
	t.mu.Lock()
	if tr.done || tr.cancelPermission != nil || tr.inputJSON != input {
		t.mu.Unlock()
		return acpCancelledOutcome()
	}
	waitCtx, cancel := context.WithCancel(reqCtx)
	tr.cancelPermission = cancel
	t.mu.Unlock()
	defer func() {
		cancel()
		t.mu.Lock()
		tr.cancelPermission = nil
		t.mu.Unlock()
	}()
	if t.ctx != nil {
		stop := context.AfterFunc(t.ctx, cancel)
		defer stop()
	}
	dec, err := t.broker.RequestDecision(waitCtx, pending)
	if waitCtx.Err() != nil || t.ctx != nil && t.ctx.Err() != nil {
		return acpCancelledOutcome()
	}
	if err != nil || dec == DecisionDeny {
		return choose(false, false)
	}
	if t.request.guard != nil {
		if live, gErr := t.request.guard.LivePolicySnapshot(false); gErr != nil {
			return acpCancelledOutcome()
		} else if live.Initialized && (live.Deleted || live.ForceReadOnly || live.Mode == ModeAsk || live.Mode == ModePlan || live.Approval == ApprovalReadOnly) {
			return choose(false, false)
		}
	}
	return choose(true, dec == DecisionAllowSession)
}

func acpCancelledOutcome() map[string]any {
	return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
}

func acpSelectedOutcome(optionID string) map[string]any {
	return map[string]any{
		"outcome": map[string]any{
			"outcome":  "selected",
			"optionId": optionID,
		},
	}
}

func pickACPOption(opts []acpPermissionOption, allow, preferAlways bool) string {
	findKind := func(want string) string {
		for _, o := range opts {
			if strings.EqualFold(strings.TrimSpace(o.Kind), want) && o.OptionID != "" {
				return o.OptionID
			}
		}
		return ""
	}
	if !allow {
		return findKind("reject_once")
	}
	if preferAlways {
		if id := findKind("allow_always"); id != "" {
			return id
		}
	}
	// Never turn a one-time decision into a permanent grant or select an
	// option with unknown semantics.
	return findKind("allow_once")
}

func truncateApprovalPreview(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 260 {
		return s[:260] + "…"
	}
	return s
}

func extractACPChunkText(raw json.RawMessage) string {
	var p struct {
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &p) == nil && p.Content.Text != "" {
		return p.Content.Text
	}
	return ""
}

func extractACPToolOutput(rawOutput, content json.RawMessage) string {
	if s := extractToolResultText(rawOutput); strings.TrimSpace(s) != "" {
		return s
	}
	if len(content) > 0 {
		var blocks []struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Content *struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(content, &blocks) == nil {
			var parts []string
			for _, b := range blocks {
				if b.Text != "" {
					parts = append(parts, b.Text)
				} else if b.Content != nil && b.Content.Text != "" {
					parts = append(parts, b.Content.Text)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n")
			}
		}
		return extractToolResultText(content)
	}
	return ""
}

// --- Zero-dependency NDJSON JSON-RPC 2.0 Stdio Client ---

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *acpRPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("ACP error %d: %s", e.Code, e.Message)
}

type acpRPCResult struct {
	result json.RawMessage
	err    error
}

type acpStdioClient struct {
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	onNotify    func(method string, params json.RawMessage)
	bindRequest func() acpRequestHandler

	writeGate   chan struct{} // cap-1 cancellable writer serialization gate
	writeMu     sync.Mutex
	stdinMu     sync.Mutex
	stdinClosed bool
	closeOnce   sync.Once
	mu          sync.Mutex
	nextID      atomic.Int64
	pending     map[int64]chan acpRPCResult
	closed      bool
	closeCh     chan struct{}
	doneCh      chan struct{}
	stderr      *acpBoundedBuffer
	ctx         context.Context
	cancel      context.CancelFunc
}

func startACPStdioClient(
	binPath string,
	args []string,
	extraEnv map[string]string,
	workDir string,
	onNotify func(string, json.RawMessage),
	bindRequest func() acpRequestHandler,
) (*acpStdioClient, error) {
	cmd := exec.Command(binPath, args...)
	if strings.TrimSpace(workDir) != "" {
		cmd.Dir = workDir
	}
	configureChildProcGroup(cmd)
	if len(extraEnv) > 0 {
		env := os.Environ()
		for k, v := range extraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderrBuf := &acpBoundedBuffer{max: acpMaxStderrBytes}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	c := &acpStdioClient{
		cmd:         cmd,
		stdin:       stdin,
		onNotify:    onNotify,
		bindRequest: bindRequest,
		writeGate:   make(chan struct{}, 1),
		pending:     make(map[int64]chan acpRPCResult),
		closeCh:     make(chan struct{}),
		doneCh:      make(chan struct{}),
		stderr:      stderrBuf,
		ctx:         ctx,
		cancel:      cancel,
	}

	go c.readLoop(stdout)
	return c, nil
}

func (c *acpStdioClient) isClosed() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return true
	}
	c.stdinMu.Lock()
	sClosed := c.stdinClosed
	c.stdinMu.Unlock()
	return sClosed
}

func (c *acpStdioClient) closeStdin() {
	if c == nil {
		return
	}
	c.stdinMu.Lock()
	already := c.stdinClosed
	c.stdinClosed = true
	w := c.stdin
	c.stdinMu.Unlock()
	if !already && w != nil {
		_ = w.Close()
	}
}

func (c *acpStdioClient) call(ctx context.Context, method string, params any, out any) error {
	_, err := c.callWithOptions(ctx, method, params, out, nil, nil, 0, nil)
	return err
}

func (c *acpStdioClient) callWithOnSent(ctx context.Context, method string, params any, out any, onSent func()) error {
	_, err := c.callWithOptions(ctx, method, params, out, onSent, nil, 0, nil)
	return err
}

func (c *acpStdioClient) callWithCancel(ctx context.Context, method string, params any, out any, onCancel func() error, cancelGrace time.Duration) (cancelAcked bool, err error) {
	return c.callWithOptions(ctx, method, params, out, nil, onCancel, cancelGrace, nil)
}

func (c *acpStdioClient) callWithCancelAndGate(ctx context.Context, method string, params any, out any, onCancel func() error, cancelGrace time.Duration, beforeWrite func() error) (cancelAcked bool, err error) {
	return c.callWithOptions(ctx, method, params, out, nil, onCancel, cancelGrace, beforeWrite)
}

func (c *acpStdioClient) callWithCancelAndSent(ctx context.Context, method string, params any, out any, onSent func(), onCancel func() error, cancelGrace time.Duration) (cancelAcked bool, err error) {
	return c.callWithOptions(ctx, method, params, out, onSent, onCancel, cancelGrace, nil)
}

func (c *acpStdioClient) callWithOptions(ctx context.Context, method string, params any, out any, onSent func(), onCancel func() error, cancelGrace time.Duration, beforeWrite func() error) (cancelAcked bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	id := c.nextID.Add(1)
	ch := make(chan acpRPCResult, 1)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, errors.New("ACP 连接已关闭")
	}
	if c.pending == nil {
		c.pending = make(map[int64]chan acpRPCResult)
	}
	c.pending[id] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := c.writeJSONCtxWithGate(ctx, req, beforeWrite); err != nil {
		return false, err
	}
	if onSent != nil {
		onSent()
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return false, res.err
		}
		if out != nil && len(res.result) > 0 && string(res.result) != "null" {
			if err := json.Unmarshal(res.result, out); err != nil {
				return false, fmt.Errorf("解析 ACP %s 响应失败: %w", method, err)
			}
		}
		return false, nil
	case <-ctx.Done():
		var cancelErr error
		if onCancel != nil {
			cancelErr = onCancel()
		}
		if cancelErr == nil && cancelGrace > 0 && !c.isClosed() {
			timer := time.NewTimer(cancelGrace)
			defer timer.Stop()
			select {
			case <-ch:
				return !c.isClosed(), ctx.Err()
			case <-c.closeCh:
				return false, ctx.Err()
			case <-timer.C:
			}
		}
		return false, ctx.Err()
	case <-c.closeCh:
		return false, c.closedError()
	}
}

func (c *acpStdioClient) notify(method string, params any) error {
	return c.notifyCtx(c.ctx, method, params)
}

func (c *acpStdioClient) notifyCtx(ctx context.Context, method string, params any) error {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}
	return c.writeJSONCtx(ctx, msg)
}

func (c *acpStdioClient) writeJSON(v any) error {
	return c.writeJSONCtx(c.ctx, v)
}

func (c *acpStdioClient) writeJSONCtx(ctx context.Context, v any) error {
	return c.writeJSONCtxWithGate(ctx, v, nil)
}

func (c *acpStdioClient) writeJSONCtxWithGate(ctx context.Context, v any, beforeWrite func() error) error {
	if c == nil {
		return errors.New("ACP 连接已关闭")
	}
	if ctx == nil {
		ctx = c.ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	if c.writeGate != nil {
		select {
		case c.writeGate <- struct{}{}:
			defer func() { <-c.writeGate }()
		case <-ctx.Done():
			return ctx.Err()
		case <-c.closeCh:
			return c.closedError()
		}
	}

	if beforeWrite != nil {
		if c.isClosed() {
			return c.closedError()
		}
		if err := beforeWrite(); err != nil {
			return err
		}
	}

	c.writeMu.Lock()
	c.stdinMu.Lock()
	closed := c.stdinClosed || c.stdin == nil
	w := c.stdin
	c.stdinMu.Unlock()
	if closed {
		c.writeMu.Unlock()
		return c.closedError()
	}
	if c.closeCh != nil {
		select {
		case <-c.closeCh:
			c.writeMu.Unlock()
			return c.closedError()
		default:
		}
	}

	if ctx.Done() == nil {
		_, err = w.Write(raw)
		c.writeMu.Unlock()
		return err
	}

	writeDone := make(chan error, 1)
	go func() {
		_, wErr := w.Write(raw)
		writeDone <- wErr
	}()

	select {
	case err = <-writeDone:
		c.writeMu.Unlock()
		return err
	case <-ctx.Done():
		// ACP adapter stdin pipe is wedged: close stdin and kill child proc group
		// so the blocked write unblocks immediately and the broken stream is never reused.
		c.closeStdin()
		if c.cmd != nil {
			killChildProcGroup(c.cmd)
		}
		select {
		case <-writeDone:
			c.writeMu.Unlock()
		case <-time.After(20 * time.Millisecond):
			go func() {
				<-writeDone
				c.writeMu.Unlock()
			}()
		}
		go c.close()
		return ctx.Err()
	case <-c.closeCh:
		c.closeStdin()
		select {
		case <-writeDone:
			c.writeMu.Unlock()
		case <-time.After(20 * time.Millisecond):
			go func() {
				<-writeDone
				c.writeMu.Unlock()
			}()
		}
		return c.closedError()
	}
}

func (c *acpStdioClient) readLoop(r io.Reader) {
	defer func() {
		waitErr := c.cmd.Wait()
		c.finish(waitErr)
		close(c.doneCh)
	}()

	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			c.dispatchLine(trimmed)
		}
		if err != nil {
			return
		}
	}
}

func (c *acpStdioClient) dispatchLine(line []byte) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *acpRPCError    `json:"error"`
	}
	if json.Unmarshal(line, &msg) != nil {
		return
	}

	hasID := len(msg.ID) > 0 && string(bytes.TrimSpace(msg.ID)) != "null"

	// Server-to-client RPC request (e.g. session/request_permission).
	if msg.Method != "" && hasID {
		idCopy := append(json.RawMessage(nil), msg.ID...)
		paramsCopy := append(json.RawMessage(nil), msg.Params...)
		var handle acpRequestHandler
		if c.bindRequest != nil {
			handle = c.bindRequest()
		}
		go func() {
			var (
				res    any
				rpcErr *acpRPCError
			)
			if handle != nil {
				res, rpcErr = handle(c.ctx, msg.Method, paramsCopy)
			} else {
				rpcErr = &acpRPCError{Code: -32601, Message: "method not found"}
			}
			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      idCopy,
			}
			if rpcErr != nil {
				resp["error"] = rpcErr
			} else {
				resp["result"] = res
			}
			_ = c.writeJSON(resp)
		}()
		return
	}

	// Server-to-client notification (e.g. session/update).
	if msg.Method != "" {
		if c.onNotify != nil {
			c.onNotify(msg.Method, msg.Params)
		}
		return
	}

	// Response to our outbound request.
	if hasID {
		var id int64
		if json.Unmarshal(msg.ID, &id) != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch != nil {
			if msg.Error != nil {
				ch <- acpRPCResult{err: msg.Error}
			} else {
				ch <- acpRPCResult{result: msg.Result}
			}
		}
	}
}

func (c *acpStdioClient) closedError() error {
	if c != nil && c.stderr != nil {
		if msg := strings.TrimSpace(c.stderr.String()); msg != "" {
			return fmt.Errorf("ACP 进程已退出: %s", msg)
		}
	}
	return errors.New("ACP 进程已退出")
}

func (c *acpStdioClient) finish(waitErr error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	pending := c.pending
	c.pending = make(map[int64]chan acpRPCResult)
	close(c.closeCh)
	c.mu.Unlock()

	if c.cancel != nil {
		c.cancel()
	}
	err := c.closedError()
	if waitErr != nil && (c.stderr == nil || strings.TrimSpace(c.stderr.String()) == "") {
		err = fmt.Errorf("ACP 进程异常退出: %w", waitErr)
	}
	for _, ch := range pending {
		select {
		case ch <- acpRPCResult{err: err}:
		default:
		}
	}
}

func (c *acpStdioClient) close() {
	c.closeOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		// Close stdin without taking writeMu and kill child proc group so any
		// blocked write on a full pipe unblocks immediately with zero deadlock.
		c.closeStdin()
		if c.cmd != nil {
			killChildProcGroup(c.cmd)
		}
		if c.doneCh != nil {
			select {
			case <-c.doneCh:
			case <-time.After(1500 * time.Millisecond):
			}
		}
	})
}

type acpBoundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *acpBoundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.max > 0 && b.buf.Len()+len(p) > b.max {
		combined := append(b.buf.Bytes(), p...)
		if len(combined) > b.max {
			combined = combined[len(combined)-b.max:]
		}
		b.buf.Reset()
		b.buf.Write(combined)
		return n, nil
	}
	b.buf.Write(p)
	return n, nil
}

func (b *acpBoundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
