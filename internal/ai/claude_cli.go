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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gode/internal/engine"
	"gode/internal/ipc"
)

const (
	// Claude native write tools disabled in Agent mode so file mutations route
	// through Gode's MCP server -> live editor.Buffer + Pre-Turn Checkpoint.
	claudeAgentDisallowedTools = "Edit,Write,NotebookEdit"

	claudePlanTrackingTools = "mcp__gode__update_plan,TaskCreate,TaskUpdate,TaskList,TaskGet,TodoWrite,EnterPlanMode,ExitPlanMode"

	// Read-only Gode MCP tools allowed in Plan/Ask mode.
	claudeReadOnlyAllowedTools = "mcp__gode__workspace_roots,mcp__gode__workspace_files,mcp__gode__workspace_search,mcp__gode__editor_context,mcp__gode__editor_read,mcp__gode__lsp_diagnostics,mcp__gode__lsp_hover,mcp__gode__lsp_definition,mcp__gode__lsp_references,mcp__gode__lsp_implementations,mcp__gode__lsp_symbols,mcp__gode__lsp_type_definition,mcp__gode__lsp_workspace_symbols,mcp__gode__lsp_code_actions,mcp__gode__debug_list_breakpoints,mcp__gode__debug_state,mcp__gode__git_status,mcp__gode__git_diff,mcp__gode__git_log,mcp__gode__git_blame,mcp__gode__pr_list,mcp__gode__pr_get"

	// Mutating tools explicitly blocked in Plan/Ask mode.
	claudeReadOnlyDisallowedTools = "Edit,Write,NotebookEdit,Bash,mcp__gode__editor_edit,mcp__gode__editor_save,mcp__gode__workspace_create_file,mcp__gode__workspace_rename_path,mcp__gode__workspace_delete_path,mcp__gode__lsp_format,mcp__gode__lsp_rename,mcp__gode__lsp_apply_code_action,mcp__gode__go_test_run,mcp__gode__go_profile,mcp__gode__go_build,mcp__gode__go_vet,mcp__gode__debug_toggle_breakpoint,mcp__gode__debug_launch,mcp__gode__debug_control,mcp__gode__debug_eval,mcp__gode__git_stage,mcp__gode__git_commit,mcp__gode__pr_add_comment,mcp__gode__pr_add_inline_comment,mcp__gode__pr_submit_review"
)

// DetectClaudeCLI auto-discovers a local `claude` CLI binary and queries its version.
func DetectClaudeCLI() CLIStatus {
	st := CLIStatus{Name: "Claude Code"}
	bin := resolveClaudeBinary("")
	if bin == "" {
		st.Error = "未在 PATH 或 ~/.local/bin 中检测到 claude 命令"
		return st
	}
	st.Installed = true
	st.Path = bin

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
	if err == nil {
		line := strings.TrimSpace(strings.Split(strings.TrimSpace(string(out)), "\n")[0])
		st.Version = line
	}
	return st
}

func resolveClaudeBinary(customPath string) string {
	if p := strings.TrimSpace(customPath); p != "" {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
		if found, err := exec.LookPath(p); err == nil {
			return found
		}
	}
	if found, err := exec.LookPath("claude"); err == nil {
		return found
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, ".local", "bin", "claude"),
		"/opt/homebrew/bin/claude",
		"/usr/local/bin/claude",
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}

// ClaudeCLIBackend bridges Gode's built-in AI sidebar to a locally installed
// `claude` CLI process using `-p --output-format stream-json` with Gode's
// multi-root MCP server injected via `--mcp-config`.
type ClaudeCLIBackend struct {
	Broker           *ApprovalBroker
	BinaryPath       string        // optional override; auto-detected when empty
	GodeBinaryPath   string        // optional override for `gode --mcp`; defaults to os.Executable()
	GatewayURL       string        // live local HTTP MCP gateway URL (e.g. "http://127.0.0.1:64345/mcp")
	InternalToken    string        // in-memory shared secret authenticating built-in sidebar callers
	DefaultModel     string        // optional model alias/ID override
	PersistentStream bool          // force persistent bidirectional stream-json sessions (useful in tests)
	steerGrace       time.Duration // optional override for held steer result timeout in tests

	promptProbeMu       sync.Mutex
	promptProbed        bool
	refreshPrompt       bool
	mu                  sync.Mutex
	cachedModels        []ModelOption
	currentModel        string
	cachedSlashCommands []string
	probed              bool
	probeErr            string
	procs               map[string]*claudeSessionProc
	idleTimer           *time.Timer // pending closeIdleProcs
}

type syncBytesBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBytesBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() >= 64*1024 {
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *syncBytesBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ErrNoActiveClaudeProc is returned when a session-scoped Claude MCP control
// request is attempted without an active persistent Claude CLI process.
var ErrNoActiveClaudeProc = errors.New("当前会话暂无活跃 Claude 进程")

type claudeControlResp struct {
	Subtype   string          `json:"subtype"`
	RequestID string          `json:"request_id"`
	Error     string          `json:"error"`
	Response  json.RawMessage `json:"response"`
}

type claudeSessionProc struct {
	procID       string
	primaryRoot  string
	reviewSource string
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	linesCh      chan string
	stopCh       chan struct{}
	doneCh       chan struct{}
	stderr       *syncBytesBuffer
	mcpCfgPath   string
	configSig    string
	contextEpoch uint64

	turnMu     sync.Mutex
	turnActive bool
	turnEndCh  chan struct{}
	lastUsed   time.Time

	writeGate   chan struct{} // cap-1 cancellable writer serialization gate
	writeMu     sync.Mutex
	stdinMu     sync.Mutex
	stdinClosed bool
	closeOnce   sync.Once

	pendingCtrlMu sync.Mutex
	pendingCtrl   map[string]chan claudeControlResp
	ctrlClosed    bool

	mu            sync.Mutex
	cliSessID     string
	replaySupport bool
	scanErr       error
	waitErr       error
}

func (p *claudeSessionProc) setTurnActive(active bool) {
	if p == nil {
		return
	}
	p.turnMu.Lock()
	defer p.turnMu.Unlock()
	if active {
		if !p.turnActive {
			p.turnActive = true
			p.turnEndCh = make(chan struct{})
		}
		return
	}
	if p.turnActive {
		p.turnActive = false
		p.lastUsed = time.Now()
		if p.turnEndCh != nil {
			close(p.turnEndCh)
			p.turnEndCh = nil
		}
	}
}

func (p *claudeSessionProc) activeTurnSignal() (chan struct{}, bool) {
	p.turnMu.Lock()
	ch := p.turnEndCh
	active := p.turnActive
	p.turnMu.Unlock()
	return ch, active
}

// tryDispatchControlResponse intercepts `control_response` lines on the single
// stdout reader goroutine so they never enter `linesCh` and never require a
// second reader goroutine. Late or unmatched responses are silently discarded.
func (p *claudeSessionProc) tryDispatchControlResponse(line string) bool {
	if !strings.Contains(line, `"control_response"`) {
		return false
	}
	var env struct {
		Type     string             `json:"type"`
		Response *claudeControlResp `json:"response"`
	}
	if json.Unmarshal([]byte(line), &env) != nil || env.Type != "control_response" {
		return false
	}
	if env.Response != nil && env.Response.RequestID != "" {
		p.pendingCtrlMu.Lock()
		ch, ok := p.pendingCtrl[env.Response.RequestID]
		if ok {
			delete(p.pendingCtrl, env.Response.RequestID)
		}
		p.pendingCtrlMu.Unlock()
		if ok && ch != nil {
			select {
			case ch <- *env.Response:
			default:
			}
		}
	}
	return true
}

func (p *claudeSessionProc) closePendingControl() {
	p.pendingCtrlMu.Lock()
	p.ctrlClosed = true
	pending := p.pendingCtrl
	p.pendingCtrl = nil
	p.pendingCtrlMu.Unlock()
	for _, ch := range pending {
		close(ch)
	}
}

func (p *claudeSessionProc) sendControlRequest(ctx context.Context, subtype string, payload map[string]any) (json.RawMessage, error) {
	if p == nil {
		return nil, ErrNoActiveClaudeProc
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reqID := "gode_ctrl_" + rand.Text()
	reqBody := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		reqBody[k] = v
	}
	reqBody["subtype"] = subtype

	raw, err := json.Marshal(map[string]any{
		"type":       "control_request",
		"request_id": reqID,
		"request":    reqBody,
	})
	if err != nil {
		return nil, err
	}

	ch := make(chan claudeControlResp, 1)
	p.pendingCtrlMu.Lock()
	if p.ctrlClosed {
		p.pendingCtrlMu.Unlock()
		return nil, errors.New("Claude CLI 进程已退出")
	}
	if p.pendingCtrl == nil {
		p.pendingCtrl = make(map[string]chan claudeControlResp)
	}
	p.pendingCtrl[reqID] = ch
	p.pendingCtrlMu.Unlock()

	defer func() {
		p.pendingCtrlMu.Lock()
		delete(p.pendingCtrl, reqID)
		p.pendingCtrlMu.Unlock()
	}()

	if err := p.writeLineCtx(ctx, string(raw)+"\n"); err != nil {
		return nil, fmt.Errorf("发送 Claude 控制请求 %s 失败: %w", subtype, err)
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, errors.New("Claude CLI 进程在响应控制请求前已退出")
		}
		if resp.Subtype == "error" || strings.TrimSpace(resp.Error) != "" {
			msg := strings.TrimSpace(resp.Error)
			if msg == "" {
				msg = "unknown control error"
			}
			return nil, fmt.Errorf("Claude 控制请求 %s 返回错误: %s", subtype, sanitizeMCPOutput(msg))
		}
		return resp.Response, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.stopCh:
		return nil, errors.New("Claude CLI 进程已关闭")
	}
}

func (p *claudeSessionProc) isDone() bool {
	if p == nil || p.doneCh == nil {
		return false
	}
	select {
	case <-p.doneCh:
		return true
	default:
		return false
	}
}

func (p *claudeSessionProc) isStopped() bool {
	if p == nil {
		return true
	}
	if p.stopCh != nil {
		select {
		case <-p.stopCh:
			return true
		default:
		}
	}
	p.stdinMu.Lock()
	closed := p.stdinClosed
	p.stdinMu.Unlock()
	return closed
}

func (p *claudeSessionProc) closeStdin() {
	if p == nil {
		return
	}
	p.stdinMu.Lock()
	alreadyClosed := p.stdinClosed
	p.stdinClosed = true
	w := p.stdin
	p.stdinMu.Unlock()
	if !alreadyClosed && w != nil {
		_ = w.Close()
	}
}

func (p *claudeSessionProc) setCLISessionID(id string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	p.cliSessID = id
	p.mu.Unlock()
}

func (p *claudeSessionProc) getCLISessionID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cliSessID
}

func (p *claudeSessionProc) setSupportsReplay(ok bool) {
	if !ok {
		return
	}
	p.mu.Lock()
	p.replaySupport = true
	p.mu.Unlock()
}

func (p *claudeSessionProc) supportsReplay() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.replaySupport
}

func (p *claudeSessionProc) writeLine(line string) error {
	return p.writeLineCtx(context.Background(), line)
}

func (p *claudeSessionProc) writeLineCtx(ctx context.Context, line string) error {
	return p.writeLineCtxWithGate(ctx, line, nil)
}

func (p *claudeSessionProc) writeLineCtxWithGate(ctx context.Context, line string, beforeWrite func() error) error {
	if p == nil {
		return ErrNoActiveClaudeProc
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.writeGate != nil {
		select {
		case p.writeGate <- struct{}{}:
			defer func() { <-p.writeGate }()
		case <-ctx.Done():
			return ctx.Err()
		case <-p.stopCh:
			return errors.New("Claude CLI 进程已关闭")
		}
	}
	if beforeWrite != nil {
		if p.isStopped() || p.isDone() {
			return errors.New("Claude CLI 进程已关闭")
		}
		if err := beforeWrite(); err != nil {
			return err
		}
	}
	p.writeMu.Lock()
	p.stdinMu.Lock()
	closed := p.stdinClosed || p.stdin == nil
	w := p.stdin
	p.stdinMu.Unlock()
	if closed {
		p.writeMu.Unlock()
		return errors.New("Claude CLI 进程 stdin 已关闭")
	}
	if p.stopCh != nil {
		select {
		case <-p.stopCh:
			p.writeMu.Unlock()
			return errors.New("Claude CLI 进程已关闭")
		default:
		}
	}

	if ctx.Done() == nil {
		_, err := io.WriteString(w, line)
		p.writeMu.Unlock()
		return err
	}

	writeDone := make(chan error, 1)
	go func() {
		_, err := io.WriteString(w, line)
		writeDone <- err
	}()

	select {
	case err := <-writeDone:
		p.writeMu.Unlock()
		return err
	case <-ctx.Done():
		// Child stdin pipe is wedged: close stdin and kill child proc group so
		// the blocked write unblocks immediately and the broken stream is never reused.
		p.closeStdin()
		if p.cmd != nil {
			killChildProcGroup(p.cmd)
		}
		select {
		case <-writeDone:
			p.writeMu.Unlock()
		case <-time.After(20 * time.Millisecond):
			go func() {
				<-writeDone
				p.writeMu.Unlock()
			}()
		}
		go p.close()
		return ctx.Err()
	case <-p.stopCh:
		p.closeStdin()
		select {
		case <-writeDone:
			p.writeMu.Unlock()
		case <-time.After(20 * time.Millisecond):
			go func() {
				<-writeDone
				p.writeMu.Unlock()
			}()
		}
		return errors.New("Claude CLI 进程已关闭")
	}
}

func (p *claudeSessionProc) drainIdleLines() {
	for {
		select {
		case _, ok := <-p.linesCh:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

func (p *claudeSessionProc) close() {
	p.closeOnce.Do(func() {
		if p.stopCh != nil {
			close(p.stopCh)
		}
		p.setTurnActive(false)
		// Kill child process group and close stdin without taking writeMu so any
		// in-flight write blocked on a full pipe unblocks immediately with zero deadlock.
		if p.cmd != nil {
			killChildProcGroup(p.cmd)
		}
		p.closeStdin()
		if p.doneCh != nil {
			select {
			case <-p.doneCh:
			case <-time.After(1500 * time.Millisecond):
			}
		}
		if p.mcpCfgPath != "" {
			_ = os.Remove(p.mcpCfgPath)
		}
	})
}

// CloseSession terminates any persistent Claude CLI subprocess bound to sessionID.
func (b *ClaudeCLIBackend) CloseSession(sessionID string) {
	if b == nil || sessionID == "" {
		return
	}
	b.mu.Lock()
	proc := b.procs[sessionID]
	delete(b.procs, sessionID)
	b.mu.Unlock()
	if proc != nil {
		proc.close()
	}
}

// Close terminates all active persistent Claude CLI subprocesses managed by b.
func (b *ClaudeCLIBackend) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	procs := b.procs
	b.procs = nil
	b.mu.Unlock()
	for _, proc := range procs {
		if proc != nil {
			proc.close()
		}
	}
}

func (b *ClaudeCLIBackend) dropSessionProc(sessionID string, proc *claudeSessionProc) {
	b.mu.Lock()
	if b.procs != nil && b.procs[sessionID] == proc {
		delete(b.procs, sessionID)
	}
	b.mu.Unlock()
	if proc != nil {
		proc.close()
	}
}

func (b *ClaudeCLIBackend) activeSessionProc(sessionID string) *claudeSessionProc {
	if b == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	b.mu.Lock()
	proc := b.procs[sessionID]
	b.mu.Unlock()
	if proc == nil || proc.isDone() || proc.isStopped() {
		return nil
	}
	return proc
}

func (b *ClaudeCLIBackend) customBinaryPath() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	custom := b.BinaryPath
	b.mu.Unlock()
	return custom
}

// ResolvedBinaryPath returns the resolved local `claude` CLI binary path.
func (b *ClaudeCLIBackend) ResolvedBinaryPath() string {
	return ResolveClaudeMCPBinary(b.customBinaryPath())
}

// SessionProcID returns the unique process instance ID of the active persistent
// Claude CLI subprocess bound to sessionID, or "" when no live process exists.
func (b *ClaudeCLIBackend) SessionProcID(sessionID string) string {
	proc := b.activeSessionProc(sessionID)
	if proc == nil {
		return ""
	}
	return proc.procID
}

// QueryMCPStatus queries live MCP server status via the persistent Claude CLI
// control channel (`mcp_status`), returning parsed server statuses and procID.
func (b *ClaudeCLIBackend) QueryMCPStatus(ctx context.Context, sessionID string) ([]MCPServerStatus, string, error) {
	proc := b.activeSessionProc(sessionID)
	if proc == nil {
		return nil, "", ErrNoActiveClaudeProc
	}
	raw, err := proc.sendControlRequest(ctx, "mcp_status", nil)
	if err != nil {
		if proc.isStopped() || proc.isDone() {
			b.dropSessionProc(sessionID, proc)
		}
		return nil, proc.procID, err
	}
	servers, present, parseErr := parseClaudeMCPServerListStrict(raw, "claude_control", proc.primaryRoot)
	if parseErr != nil {
		return nil, proc.procID, fmt.Errorf("解析 Claude mcp_status 响应失败: %w", parseErr)
	}
	if !present {
		return nil, proc.procID, errors.New("Claude mcp_status 响应缺少服务列表")
	}
	return servers, proc.procID, nil
}

// ReconnectMCP asks the active Claude CLI subprocess to reconnect serverName
// via the stream-json `mcp_reconnect` control request.
func (b *ClaudeCLIBackend) ReconnectMCP(ctx context.Context, sessionID, serverName string) error {
	name, err := validateMCPServerName(serverName)
	if err != nil {
		return err
	}
	proc := b.activeSessionProc(sessionID)
	if proc == nil {
		return ErrNoActiveClaudeProc
	}
	_, err = proc.sendControlRequest(ctx, "mcp_reconnect", map[string]any{
		"serverName": name,
	})
	if err != nil && (proc.isStopped() || proc.isDone()) {
		b.dropSessionProc(sessionID, proc)
	}
	return err
}

// ToggleMCP enables or disables serverName for the active Claude CLI project
// via the stream-json `mcp_toggle` control request.
func (b *ClaudeCLIBackend) ToggleMCP(ctx context.Context, sessionID, serverName string, enabled bool) error {
	name, err := validateMCPServerName(serverName)
	if err != nil {
		return err
	}
	proc := b.activeSessionProc(sessionID)
	if proc == nil {
		return ErrNoActiveClaudeProc
	}
	_, err = proc.sendControlRequest(ctx, "mcp_toggle", map[string]any{
		"serverName": name,
		"enabled":    enabled,
	})
	if err != nil && (proc.isStopped() || proc.isDone()) {
		b.dropSessionProc(sessionID, proc)
	}
	return err
}

func (b *ClaudeCLIBackend) usePersistentStream(req TurnRequest) bool {
	if req.schedulePermission != "" || req.DisableTools || strings.TrimSpace(req.SessionID) == "" {
		return false
	}
	if b.PersistentStream || strings.TrimSpace(b.BinaryPath) == "" {
		return true
	}
	b.mu.Lock()
	ok := b.probed && b.probeErr == ""
	b.mu.Unlock()
	return ok
}

func buildClaudePersistentArgs(req TurnRequest, mcpConfigPath, defaultModel string) []string {
	args := BuildClaudeArgs(req, mcpConfigPath, defaultModel)
	hasInputFormat := false
	hasReplay := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--input-format" && i+1 < len(args) && args[i+1] == "stream-json" {
			hasInputFormat = true
		}
		if args[i] == "--replay-user-messages" {
			hasReplay = true
		}
	}
	if !hasInputFormat {
		args = append(args, "--input-format", "stream-json")
	}
	if !hasReplay {
		args = append(args, "--replay-user-messages")
	}
	return args
}

func claudePersistentConfigSig(bin string, req TurnRequest, defaultModel, gwURL, gwTok string) string {
	var sb strings.Builder
	sb.WriteString(bin)
	sb.WriteByte('|')
	sb.WriteString(req.PrimaryRoot)
	sb.WriteByte('|')
	for _, r := range req.WorkspaceRoots {
		sb.WriteString(r.Name)
		sb.WriteByte('=')
		sb.WriteString(r.Dir)
		sb.WriteByte(',')
	}
	sb.WriteByte('|')
	sb.WriteString(req.ScopeRoot)
	sb.WriteByte('|')
	sb.WriteString(string(req.Mode))
	sb.WriteByte('|')
	sb.WriteString(string(req.Approval))
	sb.WriteByte('|')
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(defaultModel)
	}
	sb.WriteString(model)
	sb.WriteByte('|')
	sb.WriteString(strings.TrimSpace(req.Effort))
	sb.WriteByte('|')
	sb.WriteString(strings.TrimSpace(req.ServiceTier))
	sb.WriteByte('|')
	// These settings are supplied at launch, not in the follow-up line.
	// Reuse the process for ordinary follow-ups, but resume with new flags
	// when the IDE context or the compaction policy changes.
	sb.WriteString(req.claudeAutoCompact)
	sb.WriteByte('|')
	sb.WriteString(claudeInstructions(req))
	sb.WriteByte('|')
	sb.WriteString(gwURL)
	sb.WriteByte('|')
	sb.WriteString(gwTok)
	sb.WriteByte('|')
	fmt.Fprintf(&sb, "%d", req.ContextEpoch)
	return sb.String()
}

func (b *ClaudeCLIBackend) ID() string        { return "claude_cli" }
func (b *ClaudeCLIBackend) Name() string      { return "Claude Code" }
func (b *ClaudeCLIBackend) Kind() BackendKind { return BackendClaudeCLI }

// SetGateway updates the live local HTTP MCP gateway credentials thread-safely.
func (b *ClaudeCLIBackend) SetGateway(url, token string) {
	b.mu.Lock()
	b.GatewayURL = url
	b.InternalToken = token
	b.mu.Unlock()
}

func (b *ClaudeCLIBackend) launchConfig() (string, string, string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.GatewayURL, b.InternalToken, b.GodeBinaryPath, b.DefaultModel
}

// AvailableModels returns the live model catalog (with exact versions, effort
// levels, and Fast Mode support) reported by Claude Code's initialize handshake.
func (b *ClaudeCLIBackend) AvailableModels() []ModelOption {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.cachedModels) == 0 {
		return nil
	}
	out := make([]ModelOption, len(b.cachedModels))
	copy(out, b.cachedModels)
	return out
}

// CurrentModel returns the concrete resolved model ID behind Claude CLI's "default".
func (b *ClaudeCLIBackend) CurrentModel() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.currentModel
}

// CachedSlashCommands returns any commands/skills reported by Claude CLI initialize.
func (b *ClaudeCLIBackend) CachedSlashCommands() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.cachedSlashCommands...)
}

// Probed reports whether ProbeCapabilities has completed at least once.
func (b *ClaudeCLIBackend) Probed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.probed
}

// ProbeError returns the last error from ProbeCapabilities, if any.
func (b *ClaudeCLIBackend) ProbeError() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.probeErr
}

// SetProbedModels populates cached models directly (useful for deterministic UI tests).
func (b *ClaudeCLIBackend) SetProbedModels(models []ModelOption, currentModel string) {
	b.mu.Lock()
	b.cachedModels = append([]ModelOption(nil), models...)
	b.currentModel = currentModel
	b.probed = true
	b.probeErr = ""
	b.mu.Unlock()
}

// ProbeCapabilities queries the local `claude` CLI via its stream-json control
// protocol (`initialize` with `--strict-mcp-config` in a temp dir) to obtain
// exact available model versions (e.g. "Opus 5.5" / "claude-opus-5-5"),
// per-model supportedEffortLevels, supportsFastMode, and live slash commands.
func (b *ClaudeCLIBackend) ProbeCapabilities(ctx context.Context) error {
	bin := resolveClaudeBinary(b.BinaryPath)
	if bin == "" {
		err := errors.New("未在 PATH 或 ~/.local/bin 中检测到 claude 命令")
		b.mu.Lock()
		b.probed = true
		b.probeErr = err.Error()
		b.mu.Unlock()
		return err
	}

	probeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	cmd := exec.Command(bin,
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--strict-mcp-config",
	)
	cmd.Dir = os.TempDir()
	configureChildProcGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		b.mu.Lock()
		b.probed = true
		b.probeErr = err.Error()
		b.mu.Unlock()
		return err
	}

	doneWatch := make(chan struct{})
	go func() {
		select {
		case <-probeCtx.Done():
			killChildProcGroup(cmd)
		case <-doneWatch:
		}
	}()

	cleanup := func() {
		close(doneWatch)
		_ = stdin.Close()
		killChildProcGroup(cmd)
		_ = cmd.Wait()
	}

	const reqID = "gode_probe_init_1"
	reqLine, _ := json.Marshal(map[string]any{
		"type":       "control_request",
		"request_id": reqID,
		"request": map[string]any{
			"subtype": "initialize",
			"hooks":   nil,
		},
	})
	if _, err := stdin.Write(append(reqLine, '\n')); err != nil {
		cleanup()
		b.mu.Lock()
		b.probed = true
		b.probeErr = err.Error()
		b.mu.Unlock()
		return err
	}

	br := bufio.NewReaderSize(stdout, 64*1024)
	var models []ModelOption
	var curModel string
	var cmds []string
	var foundResp bool

	for {
		line, readErr := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var env struct {
				Type     string `json:"type"`
				Response *struct {
					Subtype   string          `json:"subtype"`
					RequestID string          `json:"request_id"`
					Error     string          `json:"error"`
					Response  json.RawMessage `json:"response"`
				} `json:"response"`
			}
			if json.Unmarshal(trimmed, &env) == nil && env.Type == "control_response" && env.Response != nil && env.Response.RequestID == reqID {
				foundResp = true
				if env.Response.Subtype == "error" || env.Response.Error != "" {
					cleanup()
					e := fmt.Errorf("claude initialize error: %s", env.Response.Error)
					b.mu.Lock()
					b.probed = true
					b.probeErr = e.Error()
					b.mu.Unlock()
					return e
				}
				models, curModel, cmds = parseClaudeInitPayload(env.Response.Response)
				break
			}
		}
		if readErr != nil {
			break
		}
	}

	cleanup()

	if !foundResp {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			if probeCtx.Err() != nil {
				msg = "拉取 Claude 模型列表超时"
			} else {
				msg = "Claude CLI 未返回模型列表"
			}
		}
		err := errors.New(msg)
		b.mu.Lock()
		b.probed = true
		b.probeErr = err.Error()
		b.mu.Unlock()
		return err
	}

	b.mu.Lock()
	if len(models) > 0 {
		b.cachedModels = models
	}
	if curModel != "" {
		b.currentModel = curModel
	}
	if len(cmds) > 0 {
		b.cachedSlashCommands = cmds
	}
	b.probed = true
	b.probeErr = ""
	b.mu.Unlock()
	return nil
}

func parseClaudeInitPayload(raw json.RawMessage) ([]ModelOption, string, []string) {
	var payload struct {
		Models []struct {
			Value                 string   `json:"value"`
			DisplayName           string   `json:"displayName"`
			ResolvedModel         string   `json:"resolvedModel"`
			SupportsEffort        bool     `json:"supportsEffort"`
			SupportedEffortLevels []string `json:"supportedEffortLevels"`
			SupportsFastMode      bool     `json:"supportsFastMode"`
		} `json:"models"`
		Commands []struct {
			Name string `json:"name"`
		} `json:"commands"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return nil, "", nil
	}

	defaultResolved := ""
	for _, m := range payload.Models {
		if strings.EqualFold(strings.TrimSpace(m.Value), "default") {
			defaultResolved = strings.TrimSpace(m.ResolvedModel)
			break
		}
	}

	seen := make(map[string]bool)
	var models []ModelOption
	markedDefault := false
	for _, m := range payload.Models {
		val := strings.TrimSpace(m.Value)
		if val == "" || strings.EqualFold(val, "default") || seen[val] {
			continue
		}
		seen[val] = true
		lbl := strings.TrimSpace(m.DisplayName)
		if lbl == "" {
			lbl = val
		}
		resolved := strings.TrimSpace(m.ResolvedModel)
		if resolved == "" {
			resolved = val
		}
		var efforts []string
		if m.SupportsEffort {
			for _, ef := range m.SupportedEffortLevels {
				if ef = strings.TrimSpace(ef); ef != "" {
					efforts = append(efforts, ef)
				}
			}
		}
		fastTier := ""
		if m.SupportsFastMode {
			fastTier = "fast"
		}
		badge := ""
		if !markedDefault && defaultResolved != "" && strings.EqualFold(resolved, defaultResolved) {
			badge = "默认"
			markedDefault = true
		}
		models = append(models, ModelOption{
			ID:         val,
			Label:      lbl,
			ResolvedID: resolved,
			Badge:      badge,
			Efforts:    efforts,
			FastTier:   fastTier,
		})
	}

	var cmds []string
	seenCmd := make(map[string]bool)
	for _, c := range payload.Commands {
		name := strings.TrimPrefix(strings.TrimSpace(c.Name), "/")
		if name != "" && !seenCmd[name] {
			seenCmd[name] = true
			cmds = append(cmds, name)
		}
	}
	return models, defaultResolved, cmds
}

func (b *ClaudeCLIBackend) Capabilities() BackendCapabilities {
	return BackendCapabilities{
		SupportsTokenCount:   false,
		SupportsNativeResume: true,
		SupportsDirectTools:  false,
		SupportsEffort:       true,
		SupportsServiceTier:  true,
		PermissionModeLabel:  "经 Gode MCP 缓冲审阅",
	}
}

// BuildClaudeArgs constructs the exact `claude` CLI arguments for req.
// Exported for deterministic unit testing.
func BuildClaudeArgs(req TurnRequest, mcpConfigPath, defaultModel string) []string {
	args := []string{
		"-p",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
	}
	if req.Mode != ModeAsk {
		args = append(args, "--prompt-suggestions", "true")
	}
	if hasImageAttachments(req.Attachments) {
		args = append(args, "--input-format", "stream-json")
	}

	if req.DisableTools {
		// Pure text single-shot utility call (commit message, PR draft, inline edit):
		// skip MCP config and disable tool/slash-command discovery so claude -p replies quickly.
		args = append(args, "--strict-mcp-config", "--tools", "", "--disable-slash-commands", "--permission-mode", "dontAsk")
		if req.CLISessionID == "" {
			args = append(args, "--no-session-persistence")
		}
	} else {
		if mcpConfigPath != "" {
			args = append(args, "--mcp-config", mcpConfigPath)
			if req.requireMCPAttach || req.schedulePermission != "" {
				args = append(args, "--strict-mcp-config")
			}
		}

		// Pass all attached secondary multi-root folders so even read-only native
		// CLI tools (Read/Glob/Grep) can access every mounted project cleanly.
		for i, r := range req.WorkspaceRoots {
			if i == 0 || strings.TrimSpace(r.Dir) == "" {
				continue
			}
			args = append(args, "--add-dir", r.Dir)
		}

		mode := req.Mode
		if mode == "" {
			mode = ModeAgent
		}
		switch {
		case req.schedulePermission != "":
			// Native tools cannot delegate every mutation to the task's approval
			// broker. Expose only Gode's per-run MCP server; it enforces the policy
			// when performing the operation, including noninteractive executions.
			allowed := "mcp__gode__*"
			if req.schedulePermission == ScheduleReadOnly || mode == ModeAsk || mode == ModePlan {
				allowed = claudeReadOnlyAllowedTools
			}
			args = append(args, "--restricted", "--tools", "", "--disable-slash-commands",
				"--permission-mode", "dontAsk", "--allowedTools", allowed)
		case mode == ModePlan || mode == ModeAsk:
			allowed := claudeReadOnlyAllowedTools
			if mode == ModePlan && !req.interactiveAt.IsZero() {
				allowed += "," + claudePlanTrackingTools
			}
			args = append(args,
				"--permission-mode", "plan",
				"--allowedTools", allowed,
				"--disallowedTools", claudeReadOnlyDisallowedTools,
			)
		default:
			// Agent mode: map Gode's unified ApprovalPolicy to Claude CLI's native
			// --permission-mode AND route file edits through Gode's MCP tools so live
			// buffers, Pre-Turn Checkpoints, and Hunk review work seamlessly.
			cliPermMode := "acceptEdits"
			allowedTools := "mcp__gode__*"
			switch req.Approval {
			case ApprovalAuto:
				cliPermMode = "auto"
			case ApprovalBypass:
				cliPermMode = "bypassPermissions"
			case ApprovalReadOnly:
				cliPermMode = "dontAsk"
				allowedTools = claudeReadOnlyAllowedTools + ",mcp__gode__editor_edit,mcp__gode__lsp_format"
			}
			if req.canDelegate() {
				args = append(args, "--agents", claudeAgents(req))
				if req.Approval != ApprovalReadOnly {
					allowedTools += ",Agent(gode-worker)"
				}
				allowedTools += ",Agent(gode-research)," + claudePlanTrackingTools
			}
			args = append(args,
				"--permission-mode", cliPermMode,
				"--allowedTools", allowedTools,
				"--disallowedTools", claudeAgentDisallowedTools,
			)
		}
	}

	if sid := strings.TrimSpace(req.CLISessionID); sid != "" && req.CLISessionEpoch == req.ContextEpoch {
		args = append(args, "--resume", sid)
		if req.ForkCLISession {
			args = append(args, "--fork-session")
		}
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(defaultModel)
	}
	if model != "" && !strings.EqualFold(model, "default") {
		args = append(args, "--model", model)
	}
	if !req.interactiveAt.IsZero() && req.schedulePermission == "" && !req.DisableTools {
		switch req.claudeAutoCompact {
		case "auto", "200000", "400000", "1000000":
			args = append(args, "--autocompact", req.claudeAutoCompact)
		}
	}

	if effort := strings.TrimSpace(req.Effort); effort != "" && !strings.EqualFold(effort, "default") {
		args = append(args, "--effort", effort)
	}
	if IsFastServiceTier(req.ServiceTier) {
		args = append(args, "--settings", `{"fastMode":true}`)
	}

	sysPrompt := claudeInstructions(req)
	if sysPrompt != "" {
		args = append(args, "--append-system-prompt", sysPrompt)
	}

	return args
}

func buildGodeSystemPrompt(req TurnRequest) string {
	var sb strings.Builder
	sb.WriteString("You are running embedded inside the Gode native IDE sidebar.\n")
	sb.WriteString(req.scheduleInstructions())
	sb.WriteString(req.chatFenceInstructions())
	if req.schedulePermission != "" {
		sb.WriteString("This is a scheduled task. Use the attached Gode MCP tools for workspace operations. Only those tools can apply the task's execution permission or request approval.\n")
	}
	appendWorkspaceContext(&sb, req)
	if req.Mode == ModePlan {
		sb.WriteString("MODE=PLAN: Read-only exploration only. Do not modify files or run mutating commands; produce a concise, actionable implementation plan.\n")
	} else if req.Mode == ModeAsk {
		sb.WriteString("MODE=ASK: Answer concisely based on workspace context without modifying files.\n")
	} else {
		sb.WriteString("Always prefer mcp__gode__editor_edit and mcp__gode__workspace_create_file for file changes (do NOT use shell redirection to edit source files) so edits appear live in the editor with checkpoint undo and hunk review. Use mcp__gode__lsp_* for Go type/reference lookups and mcp__gode__go_test_run to verify tests.\n")
	}
	return strings.TrimSpace(sb.String())
}

func appendWorkspaceContext(sb *strings.Builder, req TurnRequest) {
	if len(req.WorkspaceRoots) > 1 {
		sb.WriteString("This is a MULTI-ROOT workspace with the following mounted roots:\n")
		for i, r := range req.WorkspaceRoots {
			role := "attached"
			if i == 0 {
				role = "primary"
			}
			fmt.Fprintf(sb, "- %s (%s): %s\n", r.Name, role, r.Dir)
		}
		sb.WriteString("Use virtual paths '<rootName>/<relPath>' (or absolute paths) with mcp__gode__* tools, and pass the 'root' parameter when targeting a specific repo/module for go_test_run, go_build, go_vet, or git_* tools.\n")
	}
	if scope := strings.TrimSpace(req.ScopeRoot); scope != "" {
		fmt.Fprintf(sb, "The user scoped this request to workspace root %q; prioritize inspecting and editing files in that root.\n", scope)
	}
	if req.ActiveFile != "" {
		fmt.Fprintf(sb, "Active editor file: %s\n", req.ActiveFile)
	}
}

func hasImageAttachments(atts []ContextAttachment) bool {
	for _, a := range atts {
		if a.Kind == "image" {
			return true
		}
	}
	return false
}

const claudeSteerGrace = 10 * time.Second

func newClaudeUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // UUID version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func buildClaudeStreamJSONUserInput(req TurnRequest) string {
	return buildClaudeStreamJSONUserInputWithUUID(req, "")
}

func buildClaudeStreamJSONUserInputWithUUID(req TurnRequest, uuid string) string {
	blocks := buildClaudeImageBlocks(req.Attachments)
	textReq := req
	textReq.Attachments = nonImageAttachments(req.Attachments)
	blocks = append(blocks, map[string]any{
		"type": "text",
		"text": claudeChatPrompt(textReq),
	})
	return claudeStreamUserLineWithUUID(req.CLISessionID, uuid, blocks)
}

func buildClaudeStreamJSONSteerInput(sessionID, uuid, prompt string, attachments []ContextAttachment) string {
	blocks := buildClaudeImageBlocks(attachments)
	textReq := TurnRequest{
		Prompt:       prompt,
		Attachments:  nonImageAttachments(attachments),
		CLISessionID: "omit", // avoid duplicate <prior_conversation> or <ide_instructions>
	}
	blocks = append(blocks, map[string]any{
		"type": "text",
		"text": buildPromptWithAttachments(textReq),
	})
	return claudeStreamUserLineWithUUID(sessionID, uuid, blocks)
}

func buildClaudeImageBlocks(atts []ContextAttachment) []map[string]any {
	var blocks []map[string]any
	for _, att := range atts {
		if att.Kind != "image" {
			continue
		}
		mime, b64, err := LoadImageAttachmentBase64(att)
		if err != nil || b64 == "" {
			continue
		}
		blocks = append(blocks, map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": mime,
				"data":       b64,
			},
		})
	}
	return blocks
}

func nonImageAttachments(atts []ContextAttachment) []ContextAttachment {
	var out []ContextAttachment
	for _, att := range atts {
		if att.Kind != "image" {
			out = append(out, att)
		}
	}
	return out
}

func claudeStreamUserLine(sessionID string, blocks []map[string]any) string {
	return claudeStreamUserLineWithUUID(sessionID, "", blocks)
}

func claudeStreamUserLineWithUUID(sessionID, uuid string, blocks []map[string]any) string {
	payload := map[string]any{
		"type":               "user",
		"parent_tool_use_id": nil,
		"session_id":         strings.TrimSpace(sessionID),
		"message": map[string]any{
			"role":    "user",
			"content": blocks,
		},
	}
	if u := strings.TrimSpace(uuid); u != "" {
		payload["uuid"] = u
	}
	raw, _ := json.Marshal(payload)
	return string(raw) + "\n"
}

func buildPromptWithAttachments(req TurnRequest) string {
	var sb strings.Builder
	if len(req.Attachments) > 0 {
		sb.WriteString("<gode_context>\n")
		for _, att := range req.Attachments {
			fmt.Fprintf(&sb, "[%s: %s]\n", att.Kind, att.Label)
			if att.PathOnly {
				fmt.Fprintf(&sb, "Local file %q (contents not embedded)\n", att.Path)
				continue
			}
			if strings.TrimSpace(att.Content) != "" {
				sb.WriteString(att.Content)
				if !strings.HasSuffix(att.Content, "\n") {
					sb.WriteByte('\n')
				}
			}
			if att.Truncated {
				sb.WriteString("[file contents truncated]\n")
			}
		}
		sb.WriteString("</gode_context>\n\n")
	}
	// If starting without a native CLI session (e.g. switching backends, continuing
	// a scheduled run from another directory/worktree, or resuming an ACP session),
	// inject a high-fidelity prior conversation transcript so continuity is preserved.
	if strings.TrimSpace(req.CLISessionID) == "" && len(req.History) > 0 {
		if prior := formatPriorConversation(req.History); prior != "" {
			sb.WriteString("<prior_conversation>\n")
			sb.WriteString(prior)
			sb.WriteString("</prior_conversation>\n\n")
		}
	}
	sb.WriteString(strings.TrimSpace(req.Prompt))
	return sb.String()
}

func godeMCPArgs(primaryRoot string, requireAttach bool) []string {
	if requireAttach {
		return []string{"--mcp", "--require-attach", primaryRoot}
	}
	return []string{"--mcp", primaryRoot}
}

// Explicit scheduled permissions depend on the task-owned tool endpoint.
// Ordinary chats do not install a task-owned endpoint.
func (req TurnRequest) checkScheduledNativeMCP() error {
	switch req.schedulePermission {
	case "":
		return nil
	case ScheduleReadOnly, ScheduleRequireApproval, ScheduleAutomatic:
	default:
		return fmt.Errorf("unsupported scheduled task permission %q", req.schedulePermission)
	}
	if !req.requireMCPAttach || strings.TrimSpace(req.mcpAttachRoot) == "" || strings.TrimSpace(req.PrimaryRoot) == "" ||
		ipc.SocketPath(req.mcpAttachRoot) == ipc.SocketPath(req.PrimaryRoot) {
		return errors.New("scheduled task requires its dedicated workspace tool endpoint")
	}
	return nil
}

func buildGatewayWorkspaceURL(gatewayURL, primaryRoot string) string {
	base := strings.TrimSpace(gatewayURL)
	if base == "" {
		return ""
	}
	root := strings.TrimSpace(primaryRoot)
	if root == "" {
		return base
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "workspace=" + url.QueryEscape(root)
}

func writeTempMCPConfig(godeBin string, req TurnRequest, gatewayURL, internalToken string) (string, error) {
	primaryRoot := req.mcpToolRoot()
	if strings.TrimSpace(primaryRoot) == "" {
		if req.requireMCPAttach {
			return "", errors.New("a workspace is required for an attached MCP session")
		}
		primaryRoot = "."
	}
	var godeEntry map[string]any
	if !req.requireMCPAttach && strings.TrimSpace(gatewayURL) != "" && strings.TrimSpace(internalToken) != "" {
		headers := map[string]string{"X-Gode-Internal-Token": internalToken, "X-Gode-Source": "builtin-claude"}
		if req.reviewSource != "" {
			headers[engine.ReviewSourceHeader] = req.reviewSource
		}
		godeEntry = map[string]any{
			"type":    "http",
			"url":     buildGatewayWorkspaceURL(gatewayURL, primaryRoot),
			"headers": headers,
		}
	} else {
		if strings.TrimSpace(godeBin) == "" {
			exe, err := os.Executable()
			if err != nil {
				return "", fmt.Errorf("locate gode executable: %w", err)
			}
			godeBin = exe
		}
		godeEntry = map[string]any{
			"command": godeBin,
			"args":    godeMCPArgs(primaryRoot, req.requireMCPAttach),
		}
		if req.reviewSource != "" && !req.requireMCPAttach {
			godeEntry["env"] = map[string]string{engine.ReviewSourceEnv: req.reviewSource}
		}
	}
	if !req.DisableTools && !req.interactiveAt.IsZero() && req.schedulePermission == "" {
		// Opt the local Gode MCP server into eager Turn-1 connection & loading
		// so `mcp__gode__update_plan` (marked `_meta["anthropic/alwaysLoad"]=true`)
		// is immediately present without ToolSearch while all other Gode tools
		// remain deferred via `_meta["anthropic/alwaysLoad"]=false`.
		godeEntry["alwaysLoad"] = true
	}
	payload := map[string]any{
		"mcpServers": map[string]any{
			"gode": godeEntry,
		},
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "gode-claude-mcp-*.json")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// RunTurn executes one turn against the local `claude` CLI. Interactive
// sessions reuse a persistent bidirectional `--input-format stream-json`
// process so follow-up messages submitted mid-turn flow straight into the same
// live CLI session at the turn boundary without cold-start respawn overhead.
func (b *ClaudeCLIBackend) RunTurn(ctx context.Context, req TurnRequest, emit func(Event)) error {
	// Opt into exact transport-boundary tracking BEFORE capability probes, binary
	// lookup, or spawn so pre-handoff drift/stops stay GuaranteedUnsent (P0-1/P1-2).
	req.dispatch.MarkTracked()
	if err := ctx.Err(); err != nil {
		req.dispatch.MarkAborted(err)
		emit(Event{Kind: EventDone, StopReason: "cancelled"})
		return err
	}
	if req.dispatch != nil {
		if err := req.dispatch.CheckAttempt(ctx); err != nil {
			if errors.Is(err, context.Canceled) {
				emit(Event{Kind: EventDone, StopReason: "cancelled"})
			}
			return err
		}
	} else if req.guard != nil {
		if err := req.guard.CheckTransport(); err != nil {
			if errors.Is(err, context.Canceled) {
				emit(Event{Kind: EventDone, StopReason: "cancelled"})
			}
			return err
		}
	}
	if err := req.checkScheduledNativeMCP(); err != nil {
		req.dispatch.MarkAborted(err)
		return err
	}
	bin := resolveClaudeBinary(b.BinaryPath)
	if bin == "" {
		err := errors.New("未检测到本机 claude CLI，请先安装 Claude Code 或在设置中指定路径")
		req.dispatch.MarkAborted(err)
		emit(Event{Kind: EventError, Err: err.Error()})
		return err
	}

	primaryRoot := strings.TrimSpace(req.PrimaryRoot)
	if primaryRoot == "" && len(req.WorkspaceRoots) > 0 {
		primaryRoot = req.WorkspaceRoots[0].Dir
	}
	req.PrimaryRoot = primaryRoot

	if b.usePersistentStream(req) {
		return b.runPersistentTurn(ctx, bin, req, emit)
	}
	return b.runOneShotTurn(ctx, bin, req, emit)
}

func (b *ClaudeCLIBackend) ensurePersistentProc(ctx context.Context, bin string, req TurnRequest) (*claudeSessionProc, bool, error) {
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
		return nil, false, err
	}
	gwURL, gwTok, godeBinary, defaultModel := b.launchConfig()
	sig := claudePersistentConfigSig(bin, req, defaultModel, gwURL, gwTok)

	b.mu.Lock()
	existing := b.procs[req.SessionID]
	if existing != nil {
		existing.touch() // not idle: closeIdleProcs must leave it to this turn
	}
	b.mu.Unlock()

	if existing != nil && !existing.isDone() && !existing.isStopped() &&
		existing.configSig == sig && existing.contextEpoch == req.ContextEpoch && !req.ForkCLISession {
		existingSID := existing.getCLISessionID()
		reqSID := strings.TrimSpace(req.CLISessionID)
		if req.CLISessionEpoch != req.ContextEpoch {
			reqSID = ""
		}
		if reqSID == "" {
			if existingSID == "" || req.ContextEpoch == 0 {
				if err := checkGuard(); err != nil {
					b.dropSessionProc(req.SessionID, existing)
					return nil, false, err
				}
				return existing, true, nil
			}
		} else if existingSID == "" || reqSID == existingSID {
			if err := checkGuard(); err != nil {
				b.dropSessionProc(req.SessionID, existing)
				return nil, false, err
			}
			return existing, true, nil
		}
	}
	if existing != nil {
		b.dropSessionProc(req.SessionID, existing)
	}

	req.reviewSource = rand.Text()
	mcpCfgPath, err := writeTempMCPConfig(godeBinary, req, gwURL, gwTok)
	if err != nil {
		return nil, false, err
	}
	if err := checkGuard(); err != nil {
		_ = os.Remove(mcpCfgPath)
		return nil, false, err
	}

	args := buildClaudePersistentArgs(req, mcpCfgPath, defaultModel)
	if b.Broker != nil && req.claudeInteractivePermissions() {
		args = append(args, "--permission-prompt-tool", "stdio")
	}
	args = b.withPromptRefresh(ctx, bin, req, args)
	if err := checkGuard(); err != nil {
		_ = os.Remove(mcpCfgPath)
		return nil, false, err
	}
	cmd := exec.Command(bin, args...)
	if req.PrimaryRoot != "" {
		cmd.Dir = req.PrimaryRoot
	}
	cmd.Env = os.Environ()
	configureChildProcGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = os.Remove(mcpCfgPath)
		return nil, false, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		_ = os.Remove(mcpCfgPath)
		return nil, false, err
	}
	stderrBuf := &syncBytesBuffer{}
	cmd.Stderr = stderrBuf

	if err := checkGuard(); err != nil {
		_ = stdin.Close()
		_ = os.Remove(mcpCfgPath)
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = os.Remove(mcpCfgPath)
		return nil, false, fmt.Errorf("启动 claude CLI 失败: %w", err)
	}

	effResumeSID := ""
	if req.CLISessionEpoch == req.ContextEpoch {
		effResumeSID = strings.TrimSpace(req.CLISessionID)
	}
	proc := &claudeSessionProc{
		procID:       rand.Text(),
		primaryRoot:  req.PrimaryRoot,
		reviewSource: req.reviewSource,
		cmd:          cmd,
		stdin:        stdin,
		linesCh:      make(chan string, 128),
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
		stderr:       stderrBuf,
		mcpCfgPath:   mcpCfgPath,
		configSig:    sig,
		contextEpoch: req.ContextEpoch,
		writeGate:    make(chan struct{}, 1),
		cliSessID:    effResumeSID,
		pendingCtrl:  make(map[string]chan claudeControlResp),
	}

	go func() {
		defer func() {
			waitErr := cmd.Wait()
			proc.mu.Lock()
			proc.waitErr = waitErr
			proc.mu.Unlock()
			proc.closePendingControl()
			close(proc.linesCh)
			close(proc.doneCh)
		}()
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			if proc.tryDispatchControlResponse(line) {
				continue
			}
			delivered := false
			if turnEndCh, active := proc.activeTurnSignal(); active {
				select {
				case proc.linesCh <- line:
					delivered = true
				case <-turnEndCh:
					// Turn ended while linesCh was full; switch immediately to idle
					// drop-oldest delivery so control_response dispatch never stalls.
				case <-proc.stopCh:
					return
				}
			}
			if !delivered {
				// While idle between turns, never allow a burst of non-control
				// lines to fill `linesCh` and block upstream `control_response` dispatch.
				select {
				case proc.linesCh <- line:
				case <-proc.stopCh:
					return
				default:
					select {
					case <-proc.linesCh:
					default:
					}
					select {
					case proc.linesCh <- line:
					case <-proc.stopCh:
						return
					default:
					}
				}
			}
		}
		if err := scanner.Err(); err != nil {
			proc.mu.Lock()
			proc.scanErr = err
			proc.mu.Unlock()
		}
	}()

	if err := checkGuard(); err != nil {
		proc.close()
		return nil, false, err
	}

	b.mu.Lock()
	if b.procs == nil {
		b.procs = make(map[string]*claudeSessionProc)
	}
	prev := b.procs[req.SessionID]
	b.procs[req.SessionID] = proc
	proc.touch()
	b.scheduleIdleCheckLocked()
	b.mu.Unlock()
	if prev != nil && prev != proc {
		prev.close()
	}

	return proc, false, nil
}

func (b *ClaudeCLIBackend) runPersistentAttempt(ctx context.Context, bin string, req TurnRequest, parser *claudeStreamParser, recovery bool) error {
	emit := parser.emit
	if err := ctx.Err(); err != nil {
		if !recovery {
			req.dispatch.MarkAborted(err)
		}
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
	proc, reused, err := b.ensurePersistentProc(ctx, bin, req)
	if err != nil {
		if !recovery {
			req.dispatch.MarkAborted(err)
		}
		if !isRouteAbortError(err) {
			emit(Event{Kind: EventError, Err: err.Error()})
		} else if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			emit(Event{Kind: EventDone, StopReason: "cancelled"})
		}
		return err
	}

	var initialUserUUID string
	if !recovery {
		initialUserUUID = newClaudeUUID()
	}
	sendUser := func(p *claudeSessionProc, isReused bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if req.guard != nil {
			if err := req.guard.CheckTransport(); err != nil {
				return err
			}
		}
		if req.bindReviewSource != nil {
			req.bindReviewSource(p.reviewSource)
		}
		var payload string
		if recovery {
			// Continue the same CLI session. Never replay user input, attachments,
			// a command, or a previous approval response.
			payload = claudeStreamUserLine(req.CLISessionID, []map[string]any{{"type": "text", "text": claudeRecoveryPrompt}})
		} else {
			if isReused {
				p.drainIdleLines()
			}
			turnReq := req
			if isReused {
				// Process already holds full in-memory session context; skip re-injecting
				// <prior_conversation> transcript. Never inherit a prior session ID across
				// a context reset epoch.
				if p.contextEpoch == req.ContextEpoch {
					if sid := p.getCLISessionID(); sid != "" && (req.ContextEpoch == 0 || strings.TrimSpace(req.CLISessionID) != "") {
						turnReq.CLISessionID = sid
					} else {
						turnReq.CLISessionID = "reused"
					}
				}
			}
			payload = buildClaudeStreamJSONUserInputWithUUID(turnReq, initialUserUUID)
		}
		beforeWrite := func() error {
			if recovery {
				if req.dispatch != nil {
					return req.dispatch.CheckAttempt(ctx)
				}
				if req.guard != nil {
					return req.guard.CheckTransport()
				}
				return nil
			}
			if req.dispatch != nil {
				_, err := req.dispatch.TryHandoff(ctx)
				return err
			}
			if req.guard != nil {
				return req.guard.CheckTransport()
			}
			return nil
		}
		p.setTurnActive(true)
		if err := p.writeLineCtxWithGate(ctx, payload, beforeWrite); err != nil {
			p.setTurnActive(false)
			return err
		}
		return nil
	}

	if err := sendUser(proc, reused); err != nil {
		// Retry on a dead idle process ONLY when zero bytes were handed off and
		// the failure is not a route drift, replacement, or cancellation.
		if reused && !recovery && ctx.Err() == nil && !req.dispatch.WasHandedOff() && !isRouteAbortError(err) {
			prevSID := proc.getCLISessionID()
			sameEpoch := proc.contextEpoch == req.ContextEpoch
			b.dropSessionProc(req.SessionID, proc)
			if sameEpoch && req.CLISessionID == "" && prevSID != "" && req.ContextEpoch == 0 {
				req.CLISessionID = prevSID
				req.CLISessionEpoch = 0
			}
			proc, _, err = b.ensurePersistentProc(ctx, bin, req)
			if err != nil {
				req.dispatch.MarkAborted(err)
				if !isRouteAbortError(err) {
					emit(Event{Kind: EventError, Err: err.Error()})
				} else if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					emit(Event{Kind: EventDone, StopReason: "cancelled"})
				}
				return err
			}
			err = sendUser(proc, false)
		}
		if err != nil {
			b.dropSessionProc(req.SessionID, proc)
			if !recovery {
				req.dispatch.MarkAborted(err)
			}
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				emit(Event{Kind: EventDone, StopReason: "cancelled"})
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return err
			}
			if !isRouteAbortError(err) {
				emit(Event{Kind: EventError, Err: err.Error()})
			}
			return err
		}
	}
	defer func() { proc.setTurnActive(false) }()

	permissions := &claudePermissions{ctx: ctx, req: req, broker: b.Broker, requests: make(map[string]context.CancelFunc), seen: make(map[string]bool), answers: make(chan claudePermissionAnswer)}
	defer permissions.cancelAll()
	parser.procID = proc.procID
	parser.permissions = permissions
	parser.initialUserUUID = initialUserUUID
	if reused && proc.supportsReplay() {
		parser.replayConfirmed = true
	}
	if !req.interactiveAt.IsZero() {
		parser.background = &claudeBackground{}
	}
	parser.observeModel(b.ResolveContextModel(req.Model))
	var resumeDeadline <-chan time.Time
	if recovery {
		if !reused {
			parser.lastCost = 0
		}
		parser.background.paused = true
		resumeDeadline = time.After(claudeResumeGrace)
	}

	requeuePendingSteers := func() {
		if len(parser.pendingSteers) == 0 {
			return
		}
		var items []QueuedPrompt
		for _, st := range parser.pendingSteers {
			items = append(items, st.items...)
		}
		parser.pendingSteers = nil
		parser.steerHolding = false
		if ctx.Err() == nil && req.requeueSteer != nil && len(items) > 0 {
			req.requeueSteer(items)
		}
	}

	trySteer := func() error {
		if recovery || req.DrainSteer == nil || !parser.replayConfirmed || parser.sawDone || ctx.Err() != nil {
			return nil
		}
		steered := req.DrainSteer()
		if len(steered) == 0 {
			return nil
		}
		text, atts := MergeQueuedPrompts(steered)
		if text == "" {
			return nil
		}
		steerUUID := newClaudeUUID()
		sid := proc.getCLISessionID()
		if sid == "" {
			sid = strings.TrimSpace(req.CLISessionID)
		}
		line := buildClaudeStreamJSONSteerInput(sid, steerUUID, text, atts)
		var steerBeforeWrite func() error
		if req.guard != nil {
			steerBeforeWrite = func() error {
				return req.guard.CheckTransport()
			}
		}
		if err := proc.writeLineCtxWithGate(ctx, line, steerBeforeWrite); err != nil {
			b.dropSessionProc(req.SessionID, proc)
			if ctx.Err() == nil && req.requeueSteer != nil {
				req.requeueSteer(steered)
			}
			return err
		}
		parser.pendingSteers = append(parser.pendingSteers, claudePendingSteer{
			uuid:        steerUUID,
			items:       steered,
			text:        text,
			attachments: atts,
		})
		return nil
	}

	var steerPollTicker *time.Ticker
	if !recovery && req.DrainSteer != nil && req.steerNotify == nil {
		steerPollTicker = time.NewTicker(25 * time.Millisecond)
		defer steerPollTicker.Stop()
	}

	var steerTimer *time.Timer
	var steerDeadline <-chan time.Time
	stopSteerTimer := func() {
		if steerTimer != nil {
			if !steerTimer.Stop() {
				select {
				case <-steerTimer.C:
				default:
				}
			}
			steerTimer = nil
			steerDeadline = nil
		}
	}
	defer stopSteerTimer()

	syncSteerTimer := func() {
		if parser.steerHolding && len(parser.pendingSteers) > 0 {
			if steerTimer == nil {
				grace := b.steerGrace
				if grace <= 0 {
					grace = claudeSteerGrace
				}
				steerTimer = time.NewTimer(grace)
				steerDeadline = steerTimer.C
			}
		} else {
			stopSteerTimer()
		}
	}

	if parser.replayConfirmed {
		if err := trySteer(); err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				emit(Event{Kind: EventDone, StopReason: "cancelled"})
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return err
			}
			if !isRouteAbortError(err) {
				emit(Event{Kind: EventError, Err: err.Error()})
			}
			return err
		}
	}

	for {
		var steerCh <-chan struct{}
		var steerPollCh <-chan time.Time
		if !recovery && req.DrainSteer != nil && parser.replayConfirmed && !parser.sawDone {
			if req.steerNotify != nil {
				steerCh = req.steerNotify
			} else if steerPollTicker != nil {
				steerPollCh = steerPollTicker.C
			}
		}
		select {
		case <-steerDeadline:
			// An interim result arrived while pending steers awaited replay, and
			// Claude did not acknowledge them within the grace window. Drop the
			// subprocess so buffered stdin cannot leak, and requeue cleanly.
			stopSteerTimer()
			b.dropSessionProc(req.SessionID, proc)
			requeuePendingSteers()
			if !parser.sawDone {
				emit(Event{Kind: EventDone, StopReason: "end_turn"})
			}
			return nil
		case <-resumeDeadline:
			// A late answer must not be mistaken for the next user prompt.
			b.dropSessionProc(req.SessionID, proc)
			requeuePendingSteers()
			return errClaudeNoSummary
		case <-ctx.Done():
			// Try bounded graceful stream-json interrupt before terminating the process group.
			intLine, _ := json.Marshal(map[string]any{
				"type":       "control_request",
				"request_id": fmt.Sprintf("gode_int_%d", time.Now().UnixNano()),
				"request":    map[string]any{"subtype": "interrupt"},
			})
			intCtx, intCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			_ = proc.writeLineCtx(intCtx, string(intLine)+"\n")
			intCancel()
			b.dropSessionProc(req.SessionID, proc)
			parser.pendingSteers = nil
			emit(Event{Kind: EventDone, StopReason: "cancelled"})
			return ctx.Err()

		case <-steerCh:
			if err := trySteer(); err != nil {
				if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					emit(Event{Kind: EventDone, StopReason: "cancelled"})
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return err
				}
				if !isRouteAbortError(err) {
					emit(Event{Kind: EventError, Err: err.Error()})
				}
				return err
			}
			syncSteerTimer()

		case <-steerPollCh:
			if err := trySteer(); err != nil {
				if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					emit(Event{Kind: EventDone, StopReason: "cancelled"})
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return err
				}
				if !isRouteAbortError(err) {
					emit(Event{Kind: EventError, Err: err.Error()})
				}
				return err
			}
			syncSteerTimer()

		case answer := <-permissions.answers:
			if err := permissions.reply(proc, answer); err != nil {
				b.dropSessionProc(req.SessionID, proc)
				requeuePendingSteers()
				if ctx.Err() != nil {
					emit(Event{Kind: EventDone, StopReason: "cancelled"})
					return ctx.Err()
				}
				return err
			}
		case line, ok := <-proc.linesCh:
			if !ok {
				<-proc.doneCh
				proc.mu.Lock()
				scanErr := proc.scanErr
				waitErr := proc.waitErr
				proc.mu.Unlock()
				stderrMsg := strings.TrimSpace(proc.stderr.String())
				select {
				case <-proc.stopCh:
					// The owner deliberately closed this session or workspace.
					parser.pendingSteers = nil
					emit(Event{Kind: EventDone, StopReason: "cancelled"})
					return context.Canceled
				default:
				}
				b.dropSessionProc(req.SessionID, proc)
				requeuePendingSteers()

				if ctx.Err() != nil {
					emit(Event{Kind: EventDone, StopReason: "cancelled"})
					return ctx.Err()
				}
				if scanErr != nil && !parser.sawDone {
					emit(Event{Kind: EventError, Err: scanErr.Error()})
					return scanErr
				}
				if bg := parser.background; bg != nil && len(bg.tasks) > 0 {
					if bg.running() {
						return errClaudeBackgroundDisconnected
					}
					if bg.paused {
						return errClaudeNoSummary
					}
				}
				if waitErr != nil && !parser.sawError && !parser.sawDone {
					msg := stderrMsg
					if msg == "" {
						msg = waitErr.Error()
					}
					emit(Event{Kind: EventError, Err: "claude CLI 退出异常: " + msg})
					return fmt.Errorf("claude CLI exited: %s", msg)
				}
				if !parser.sawDone {
					emit(Event{Kind: EventDone, StopReason: "end_turn"})
				}
				return nil
			}
			if !recovery {
				req.dispatch.MarkConfirmed()
			}
			prevReplayConfirmed := parser.replayConfirmed
			parser.FeedLine(line)
			if parser.replayConfirmed {
				proc.setSupportsReplay(true)
			}
			if !prevReplayConfirmed && parser.replayConfirmed {
				if err := trySteer(); err != nil {
					if ctx.Err() != nil || errors.Is(err, context.Canceled) {
						emit(Event{Kind: EventDone, StopReason: "cancelled"})
						if ctx.Err() != nil {
							return ctx.Err()
						}
						return err
					}
					if !isRouteAbortError(err) {
						emit(Event{Kind: EventError, Err: err.Error()})
					}
					return err
				}
			}
			syncSteerTimer()
			if bg := parser.background; bg != nil && bg.paused && !bg.running() {
				if resumeDeadline == nil {
					resumeDeadline = time.After(claudeResumeGrace)
				}
			} else {
				resumeDeadline = nil
			}
			if parser.lastSessionID != "" {
				proc.setCLISessionID(parser.lastSessionID)
			}
			if parser.sawDone {
				if len(parser.pendingSteers) > 0 {
					b.dropSessionProc(req.SessionID, proc)
					requeuePendingSteers()
				}
				if parser.sawError {
					return errors.New("Claude Code reported a failed turn")
				}
				return nil
			}
		}
	}
}

func (b *ClaudeCLIBackend) runOneShotTurn(ctx context.Context, bin string, req TurnRequest, emit func(Event)) error {
	checkGuard := func() error {
		if err := ctx.Err(); err != nil {
			req.dispatch.MarkAborted(err)
			return err
		}
		if req.dispatch != nil {
			return req.dispatch.CheckAttempt(ctx)
		}
		if req.guard != nil {
			return req.guard.CheckTransport()
		}
		return nil
	}
	if err := checkGuard(); err != nil {
		if errors.Is(err, context.Canceled) {
			emit(Event{Kind: EventDone, StopReason: "cancelled"})
		}
		return err
	}
	gwURL, gwTok, godeBinary, defaultModel := b.launchConfig()
	var mcpCfgPath string
	if !req.DisableTools {
		if req.bindReviewSource != nil {
			req.reviewSource = rand.Text()
			req.bindReviewSource(req.reviewSource)
		}
		var err error
		mcpCfgPath, err = writeTempMCPConfig(godeBinary, req, gwURL, gwTok)
		if err != nil {
			req.dispatch.MarkAborted(err)
			emit(Event{Kind: EventError, Err: err.Error()})
			return err
		}
		defer os.Remove(mcpCfgPath)
	}

	args := b.withPromptRefresh(ctx, bin, req, BuildClaudeArgs(req, mcpCfgPath, defaultModel))
	if err := checkGuard(); err != nil {
		if errors.Is(err, context.Canceled) {
			emit(Event{Kind: EventDone, StopReason: "cancelled"})
		}
		return err
	}
	var stdinPayload string
	if hasImageAttachments(req.Attachments) {
		stdinPayload = buildClaudeStreamJSONUserInput(req)
	} else {
		stdinPayload = claudeChatPrompt(req)
	}
	if err := checkGuard(); err != nil {
		if errors.Is(err, context.Canceled) {
			emit(Event{Kind: EventDone, StopReason: "cancelled"})
		}
		return err
	}

	cmd := exec.Command(bin, args...)
	if req.PrimaryRoot != "" {
		cmd.Dir = req.PrimaryRoot
	}
	cmd.Env = os.Environ()
	configureChildProcGroup(cmd)

	// Explicit StdinPipe so no user prompt bytes are ever pumped to the child
	// until the final TryHandoff gate passes after cmd.Start() (A3).
	stdin, err := cmd.StdinPipe()
	if err != nil {
		req.dispatch.MarkAborted(err)
		emit(Event{Kind: EventError, Err: err.Error()})
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		req.dispatch.MarkAborted(err)
		emit(Event{Kind: EventError, Err: err.Error()})
		return err
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := checkGuard(); err != nil {
		_ = stdin.Close()
		if errors.Is(err, context.Canceled) {
			emit(Event{Kind: EventDone, StopReason: "cancelled"})
		}
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		err = fmt.Errorf("启动 claude CLI 失败: %w", err)
		req.dispatch.MarkAborted(err)
		emit(Event{Kind: EventError, Err: err.Error()})
		return err
	}

	if req.dispatch != nil {
		if _, hErr := req.dispatch.TryHandoff(ctx); hErr != nil {
			_ = stdin.Close()
			killChildProcGroup(cmd)
			_ = cmd.Wait()
			if errors.Is(hErr, context.Canceled) {
				emit(Event{Kind: EventDone, StopReason: "cancelled"})
			}
			return hErr
		}
	} else if req.guard != nil {
		if gErr := req.guard.CheckTransport(); gErr != nil {
			_ = stdin.Close()
			killChildProcGroup(cmd)
			_ = cmd.Wait()
			if errors.Is(gErr, context.Canceled) {
				emit(Event{Kind: EventDone, StopReason: "cancelled"})
			}
			return gErr
		}
	}

	// Watch context cancellation so clicking Stop (⌘.) terminates the whole process group.
	doneWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			killChildProcGroup(cmd)
		case <-doneWatch:
		}
	}()

	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		_, _ = io.WriteString(stdin, stdinPayload)
		_ = stdin.Close()
	}()

	parser := newClaudeStreamParser(emit)
	parser.seedPlan(latestHistoryPlan(req.History))
	parser.procID = "oneshot:" + rand.Text()
	parser.observeModel(b.ResolveContextModel(req.Model))
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		req.dispatch.MarkConfirmed()
		parser.FeedLine(line)
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	close(doneWatch)
	<-stdinDone

	if ctx.Err() != nil {
		emit(Event{Kind: EventDone, StopReason: "cancelled"})
		return ctx.Err()
	}
	if scanErr != nil && !parser.sawDone {
		emit(Event{Kind: EventError, Err: scanErr.Error()})
		return scanErr
	}
	if parser.sawError {
		// The detailed provider error was already emitted. Also fail one-shot
		// callers, which must not accept a partial reply as successful.
		return errors.New("Claude Code reported a failed turn")
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		emit(Event{Kind: EventError, Err: "claude CLI 退出异常: " + msg})
		return fmt.Errorf("claude CLI exited: %s", msg)
	}
	if !parser.sawDone {
		emit(Event{Kind: EventDone, StopReason: "end_turn"})
	}
	return nil
}

// --- Claude Code stream-json NDJSON parser ---

type claudePendingSteer struct {
	uuid        string
	items       []QueuedPrompt
	text        string
	attachments []ContextAttachment
}

type claudeStreamParser struct {
	procID        string
	permissions   *claudePermissions
	background    *claudeBackground
	lastCost      float64
	emit          func(Event)
	progress      claudeProgress
	planIntro     string
	seedPlanSteps []PlanStep
	seedPlanIntro string
	answer        claudeAnswer

	initialUserUUID   string
	initialReplaySeen bool
	replayConfirmed   bool
	pendingSteers     []claudePendingSteer
	steerHolding      bool

	streamedThinkingThisMsg bool

	// Active partial content block tracking (by content_block index).
	blockKinds     map[int]string
	blockToolIDs   map[int]string
	blockToolNames map[int]string
	blockToolInput map[int]*strings.Builder

	// Tool call start timestamps and metadata for duration + result matching.
	startedTools      map[string]claudeToolState
	emittedTools      map[string]bool
	lastSessionID     string
	lastModel         string
	lastContextUsed   int
	lastContextWindow int

	sawDone      bool
	sawError     bool
	turnLimit    bool
	systemKilled bool
}

type claudeUsagePayload struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

func (u claudeUsagePayload) contextTokens() int {
	return u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
}

type claudeModelUsagePayload struct {
	ContextWindow      int `json:"contextWindow"`
	ContextWindowSnake int `json:"context_window"`
}

func (m claudeModelUsagePayload) window() int {
	if m.ContextWindow > 0 {
		return m.ContextWindow
	}
	return m.ContextWindowSnake
}

func (p *claudeStreamParser) emitLiveContextUsage(usage *claudeUsagePayload) {
	if usage == nil {
		return
	}
	ctxUsed := usage.contextTokens()
	if ctxUsed <= 0 {
		return
	}
	ctxWin := ClaudeContextEstimate(p.lastModel)
	if ctxUsed == p.lastContextUsed && ctxWin == p.lastContextWindow {
		return
	}
	p.lastContextUsed = ctxUsed
	p.lastContextWindow = ctxWin
	p.emit(Event{
		Kind:            EventUsage,
		ContextUsed:     ctxUsed,
		ContextWindow:   ctxWin,
		WindowEstimated: true,
		ManagedByCLI:    true,
	})
}

type claudeToolState struct {
	name      string
	startedAt time.Time
	inputJSON string
	finished  bool
}

func newClaudeStreamParser(emit func(Event)) *claudeStreamParser {
	return &claudeStreamParser{
		emit:           emit,
		blockKinds:     make(map[int]string),
		blockToolIDs:   make(map[int]string),
		blockToolNames: make(map[int]string),
		blockToolInput: make(map[int]*strings.Builder),
		startedTools:   make(map[string]claudeToolState),
		emittedTools:   make(map[string]bool),
	}
}

func (p *claudeStreamParser) FeedLine(line string) {
	var env struct {
		Type              string            `json:"type"`
		Subtype           string            `json:"subtype"`
		Status            string            `json:"status"`
		UUID              string            `json:"uuid"`
		IsReplay          bool              `json:"isReplay"`
		Supersedes        []string          `json:"supersedes"`
		ParentID          string            `json:"parent_tool_use_id"`
		AgentID           string            `json:"agent_id"`
		ToolUseResult     json.RawMessage   `json:"tool_use_result"`
		Tasks             []claudeTaskEvent `json:"tasks"`
		SessionID         string            `json:"session_id"`
		Model             string            `json:"model"`
		SlashCommands     []string          `json:"slash_commands"`
		Skills            []string          `json:"skills"`
		MCPServers        json.RawMessage   `json:"mcp_servers"`
		IsError           bool              `json:"is_error"`
		PermissionDenials []json.RawMessage `json:"permission_denials"`
		AgentStats        struct {
			Killed struct {
				User   int `json:"user"`
				Parent int `json:"parent"`
				System int `json:"system"`
			} `json:"killed"`
		} `json:"subagent_stats"`
		Result     string                             `json:"result"`
		Errors     []string                           `json:"errors"`
		Suggestion string                             `json:"suggestion"`
		Text       string                             `json:"text"`
		TotalCost  float64                            `json:"total_cost_usd"`
		StopReason string                             `json:"stop_reason"`
		Event      json.RawMessage                    `json:"event"`
		Message    json.RawMessage                    `json:"message"`
		Usage      claudeUsagePayload                 `json:"usage"`
		ModelUsage map[string]claudeModelUsagePayload `json:"modelUsage"`
	}
	if err := json.Unmarshal([]byte(line), &env); err != nil {
		return
	}
	if env.Type == "control_request" || env.Type == "control_cancel_request" {
		if p.permissions != nil && p.permissions.control(line) {
			p.background.resume()
		}
		return
	}
	// Nested content is a separate conversation. Never apply its tool calls,
	// reasoning, usage, or partial-block indices to the parent turn.
	if env.Type == "tool_progress" {
		p.handleClaudeProgress(env.Type, line)
		return
	}
	if env.ParentID != "" || (env.AgentID != "" && env.Type != "system") {
		if env.Type == "assistant" {
			p.childToolActivity(env.ParentID, env.AgentID, env.Message)
		}
		return
	}

	switch env.Type {
	case "system":
		if env.Subtype == "background_tasks_changed" {
			p.backgroundSnapshot(env.Tasks)
			return
		}
		// A resumed process may initialize and then never request a reply.
		// Only an active provider request or real content ends the quiet gap.
		if env.Subtype == "status" && env.Status == "requesting" {
			p.background.resume()
		}
		if strings.HasPrefix(env.Subtype, "task_") {
			p.handleClaudeProgress(env.Subtype, line)
			return
		}
		if env.SessionID != "" {
			p.lastSessionID = env.SessionID
		}
		if env.Model != "" {
			p.observeModel(env.Model)
		}
		if env.Subtype == "init" || (env.Subtype == "" && env.SessionID != "") {
			servers, hasMCP, parseErr := parseClaudeMCPServerListStrict(env.MCPServers, "claude_init", "")
			ev := Event{
				Kind:          EventSessionInit,
				CLISessionID:  env.SessionID,
				Model:         env.Model,
				SlashCommands: env.SlashCommands,
				Skills:        env.Skills,
				MCPProcID:     p.procID,
			}
			if parseErr != nil {
				ev.Err = "解析 Claude MCP 列表失败: " + parseErr.Error()
			} else if hasMCP {
				ev.MCPServers = servers
				ev.HasMCPServers = true
			}
			p.emit(ev)
		}

	case "prompt_suggestion":
		s := strings.TrimSpace(env.Suggestion)
		if s == "" {
			s = strings.TrimSpace(env.Text)
		}
		if s != "" {
			p.emit(Event{Kind: EventPromptSuggestion, Text: s})
		}

	case "stream_event":
		p.handleStreamEvent(env.Event)

	case "assistant":
		if p.beginEnvelope(env.UUID, env.Supersedes) {
			p.handleAssistantMessage(env.Message, env.UUID)
		}

	case "user":
		if p.handleUserReplay(env.UUID, env.IsReplay, env.Message) {
			return
		}
		p.handleUserToolResults(env.Message, env.ToolUseResult)

	case "result":
		if p.sawDone {
			return
		}
		if env.Subtype == "error_max_turns" {
			p.turnLimit = true
		}
		killed := env.AgentStats.Killed
		if killed.System > 0 && killed.User == 0 && killed.Parent == 0 {
			p.systemKilled = true
		}
		if p.permissions != nil && (len(env.PermissionDenials) > 0 || env.AgentStats.Killed.User > 0) {
			p.permissions.denied = true
		}
		if env.SessionID != "" {
			p.lastSessionID = env.SessionID
			p.emit(Event{Kind: EventSessionInit, CLISessionID: env.SessionID, MCPProcID: p.procID})
		}
		ctxWin := reportedClaudeWindow(env.ModelUsage, p.lastModel)
		estimated := ctxWin <= 0
		if estimated {
			ctxWin = ClaudeContextEstimate(p.lastModel)
		}
		// Prefer the latest single-step assistant/message_start context occupancy
		// when observed (Claude CLI's result.usage sums across every tool-loop step,
		// which over-counts actual context window usage in multi-step turns).
		ctxUsed := p.lastContextUsed
		if ctxUsed <= 0 {
			ctxUsed = env.Usage.contextTokens()
		}
		if env.Usage.InputTokens > 0 || env.Usage.OutputTokens > 0 || ctxUsed > 0 || env.TotalCost > 0 || !estimated {
			cost := env.TotalCost
			if cost >= p.lastCost {
				cost -= p.lastCost
			}
			if env.TotalCost > 0 {
				p.lastCost = env.TotalCost
			}
			p.emit(Event{
				Kind:            EventUsage,
				InputTokens:     env.Usage.InputTokens,
				OutputTokens:    env.Usage.OutputTokens,
				ContextUsed:     ctxUsed,
				ContextWindow:   ctxWin,
				WindowEstimated: estimated,
				CostUSD:         cost,
				ManagedByCLI:    true,
			})
		}
		if env.IsError || strings.HasPrefix(env.Subtype, "error_") {
			p.sawError = true
			msg := strings.TrimSpace(env.Result)
			if msg == "" {
				msg = strings.TrimSpace(strings.Join(env.Errors, "\n"))
			}
			if msg == "" {
				msg = "Claude CLI 执行失败"
			}
			p.emit(Event{Kind: EventError, Err: msg})
		} else {
			p.finalAnswer(env.Result)
			if p.holdSteerResult(env.StopReason) {
				return
			}
			if p.holdBackgroundResult(env.StopReason) {
				return
			}
		}
		p.sawDone = true
		reason := env.StopReason
		if reason == "" {
			reason = "end_turn"
		}
		p.emit(Event{Kind: EventDone, StopReason: reason})
	}
}

func (p *claudeStreamParser) handleStreamEvent(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var ev struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			Model string              `json:"model"`
			Usage *claudeUsagePayload `json:"usage"`
		} `json:"message"`
		ContentBlock struct {
			Type string `json:"type"`
			Text string `json:"text"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return
	}

	switch ev.Type {
	case "message_start":
		p.background.resume()
		if ev.Message.Model != "" && !strings.HasPrefix(ev.Message.Model, "<") {
			p.observeModel(ev.Message.Model)
		}
		p.emitLiveContextUsage(ev.Message.Usage)
		p.answer.partial = nil
		p.streamedThinkingThisMsg = false
		p.blockKinds = make(map[int]string)
		p.blockToolIDs = make(map[int]string)
		p.blockToolNames = make(map[int]string)
		p.blockToolInput = make(map[int]*strings.Builder)

	case "content_block_start":
		p.blockKinds[ev.Index] = ev.ContentBlock.Type
		if ev.ContentBlock.Type == "text" {
			delete(p.answer.partial, ev.Index)
			p.streamText(ev.Index, ev.ContentBlock.Text)
		}
		if ev.ContentBlock.Type == "tool_use" {
			p.blockToolIDs[ev.Index] = ev.ContentBlock.ID
			p.blockToolNames[ev.Index] = ev.ContentBlock.Name
			p.blockToolInput[ev.Index] = &strings.Builder{}
			if ev.ContentBlock.ID != "" && !p.emittedTools[ev.ContentBlock.ID] {
				p.background.resume()
				p.startedTools[ev.ContentBlock.ID] = claudeToolState{
					name:      ev.ContentBlock.Name,
					startedAt: time.Now(),
				}
			}
		}

	case "content_block_delta":
		switch ev.Delta.Type {
		case "text_delta":
			p.streamText(ev.Index, ev.Delta.Text)
		case "thinking_delta":
			if ev.Delta.Thinking != "" {
				p.background.resume()
				p.streamedThinkingThisMsg = true
				p.emit(Event{Kind: EventThinkingDelta, Text: ev.Delta.Thinking})
			}
		case "input_json_delta":
			if sb := p.blockToolInput[ev.Index]; sb != nil {
				sb.WriteString(ev.Delta.PartialJSON)
			}
		}

	case "content_block_stop":
		if p.blockKinds[ev.Index] == "tool_use" {
			id := p.blockToolIDs[ev.Index]
			name := p.blockToolNames[ev.Index]
			inputJSON := ""
			if sb := p.blockToolInput[ev.Index]; sb != nil {
				inputJSON = sb.String()
			}
			p.emitToolStartOnce(id, name, inputJSON)
		}
	}
}

func (p *claudeStreamParser) handleAssistantMessage(raw json.RawMessage, uuid string) {
	if len(raw) == 0 {
		return
	}
	var msg struct {
		Model   string              `json:"model"`
		Usage   *claudeUsagePayload `json:"usage"`
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}
	if msg.Model != "" && !strings.HasPrefix(msg.Model, "<") {
		p.observeModel(msg.Model)
	}
	p.emitLiveContextUsage(msg.Usage)
	// A replayed UUID or an empty envelope doesn't start a continuation.
	// Only resume after deduplication and accepting actual content.
	for index, blk := range msg.Content {
		switch blk.Type {
		case "thinking":
			if !p.streamedThinkingThisMsg && blk.Thinking != "" {
				p.background.resume()
				p.emit(Event{Kind: EventThinkingDelta, Text: blk.Thinking})
			}
		case "text":
			if blk.Text != "" {
				p.background.resume()
				p.assistantText(uuid, index, len(msg.Content) == 1, blk.Text)
			}
		case "tool_use":
			p.emitToolStartOnce(blk.ID, blk.Name, string(blk.Input))
		}
	}
	// Reset partial flags for the next assistant message in a multi-step tool loop.
	p.streamedThinkingThisMsg = false
}

func (p *claudeStreamParser) emitToolStartOnce(id, name, inputJSON string) {
	if id == "" || p.emittedTools[id] {
		return
	}
	p.background.resume()
	p.emittedTools[id] = true
	p.answer.firstText = 0
	st, ok := p.startedTools[id]
	if !ok {
		st = claudeToolState{name: name, startedAt: time.Now()}
	}
	st.inputJSON = inputJSON
	p.startedTools[id] = st
	if name == "Agent" || name == "Task" {
		p.startClaudeAgent(id, inputJSON)
		return
	}

	meta := ClassifyTool(name, inputJSON)
	p.emit(Event{
		Kind:        EventToolStart,
		ToolCallID:  id,
		ToolName:    meta.CanonicalName,
		DisplayVerb: meta.Verb,
		Target:      meta.Target,
		InputJSON:   inputJSON,
		ReadOnly:    meta.ReadOnly,
		FilePath:    meta.FilePath,
	})
	if IsPlanToolName(name) {
		baseSteps := p.currentPlanSteps()
		baseIntro := p.planIntro
		if len(baseSteps) == 0 && len(p.seedPlanSteps) > 0 {
			baseSteps = p.seedPlanSteps
			baseIntro = p.seedPlanIntro
		}
		if steps, intro, ok := ApplyPlanUpdateJSON(baseSteps, baseIntro, []byte(inputJSON)); ok {
			p.seedPlanSteps = nil
			p.seedPlanIntro = ""
			p.syncTodoSteps(steps)
			p.planIntro = intro
			p.emit(Event{Kind: EventPlanUpdate, PlanSteps: steps, PlanIntro: intro})
		}
	}
	if name == "ExitPlanMode" {
		if prop := ExtractExitPlanProposal(inputJSON, nil, ""); prop != nil {
			p.emit(Event{Kind: EventPlanProposal, PlanProposal: prop})
		}
	}
}

func (p *claudeStreamParser) holdSteerResult(reason string) bool {
	if len(p.pendingSteers) == 0 {
		return false
	}
	switch reason {
	case "cancelled", "canceled", "stopped", "aborted", "user_interrupt":
		return false
	}
	p.steerHolding = true
	p.answer = claudeAnswer{sequence: p.answer.sequence, byUUID: p.answer.byUUID}
	return true
}

func (p *claudeStreamParser) handleUserReplay(uuid string, isReplay bool, raw json.RawMessage) bool {
	if uuid != "" && uuid == p.initialUserUUID {
		p.initialReplaySeen = true
		p.replayConfirmed = true
		return true
	}
	if uuid != "" {
		for i, st := range p.pendingSteers {
			if st.uuid == uuid {
				p.ackPendingSteer(i)
				return true
			}
		}
	}
	if isReplay && !isClaudeToolResultMessage(raw) {
		if !p.initialReplaySeen {
			p.initialReplaySeen = true
			p.replayConfirmed = true
			return true
		}
		if len(p.pendingSteers) > 0 {
			p.ackPendingSteer(0)
			return true
		}
	}
	return false
}

func (p *claudeStreamParser) ackPendingSteer(idx int) {
	st := p.pendingSteers[idx]
	p.pendingSteers = slices.Delete(p.pendingSteers, idx, idx+1)
	p.replayConfirmed = true
	p.steerHolding = false
	p.background.resume()
	p.answer = claudeAnswer{sequence: p.answer.sequence, byUUID: p.answer.byUUID}
	p.streamedThinkingThisMsg = false
	ids := make([]string, 0, len(st.items))
	for _, it := range st.items {
		if it.ID != "" {
			ids = append(ids, it.ID)
		}
	}
	p.emit(Event{
		Kind:              EventUserInjected,
		Text:              st.text,
		Attachments:       slices.Clone(st.attachments),
		injectedPromptIDs: ids,
	})
}

func isClaudeToolResultMessage(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var msg struct {
		Content []struct {
			Type string `json:"type"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil || len(msg.Content) == 0 {
		return false
	}
	for _, blk := range msg.Content {
		if blk.Type == "tool_result" {
			return true
		}
	}
	return false
}

func (p *claudeStreamParser) handleUserToolResults(raw, result json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var msg struct {
		Content []struct {
			Type      string          `json:"type"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   bool            `json:"is_error"`
			Content   json.RawMessage `json:"content"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}
	// The envelope-level result belongs to a single tool invocation only.
	if len(msg.Content) != 1 {
		result = nil
	}
	for _, blk := range msg.Content {
		if blk.Type != "tool_result" || blk.ToolUseID == "" {
			continue
		}
		st := p.startedTools[blk.ToolUseID]
		if st.finished {
			continue
		}
		st.finished = true
		p.startedTools[blk.ToolUseID] = st
		if !blk.IsError {
			p.backgroundLaunch(blk.ToolUseID, st, result)
		}
		if st.name == "Agent" || st.name == "Task" {
			p.finishClaudeAgent(blk.ToolUseID, blk.Content, result, blk.IsError)
			continue
		}
		outText := extractToolResultText(blk.Content)
		switch st.name {
		case "TaskCreate", "TaskUpdate", "TaskGet", "TaskList":
			var plan claudePlanResult
			_ = json.Unmarshal(result, &plan)
			if plan.Error != "" || (plan.Success != nil && !*plan.Success) {
				blk.IsError = true
				if outText == "" {
					outText = plan.Error
				}
			} else if !blk.IsError {
				p.updateClaudePlan(st, outText, plan)
			}
		case "ExitPlanMode":
			if !blk.IsError {
				if prop := ExtractExitPlanProposal(st.inputJSON, result, outText); prop != nil {
					p.emit(Event{Kind: EventPlanProposal, PlanProposal: prop})
				}
			}
		}
		var durMs int64
		if !st.startedAt.IsZero() {
			durMs = time.Since(st.startedAt).Milliseconds()
		}
		meta := ClassifyTool(st.name, st.inputJSON)
		p.emit(Event{
			Kind:              EventToolDone,
			MCPProcID:         p.procID,
			ToolCallID:        blk.ToolUseID,
			permissionHandled: p.permissions != nil && p.permissions.seen[blk.ToolUseID],
			InputJSON:         st.inputJSON,
			ToolName:          meta.CanonicalName,
			DisplayVerb:       meta.Verb,
			Target:            meta.Target,
			Output:            outText,
			ReadOnly:          meta.ReadOnly,
			IsError:           blk.IsError,
			DurationMs:        durMs,
			FilePath:          meta.FilePath,
		})
	}
}

func extractToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var arr []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &arr); err == nil {
		var parts []string
		for _, item := range arr {
			if item.Text != "" {
				parts = append(parts, item.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(raw)
}
