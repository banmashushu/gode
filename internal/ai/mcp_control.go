package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gode/internal/mcpconfig"
)

// Unified MCP server runtime status values.
const (
	MCPStatusConnected               = "connected"
	MCPStatusNeedsAuth               = "needs-auth"
	MCPStatusAuthFailed              = "auth-failed"
	MCPStatusForbidden               = "forbidden"
	MCPStatusPending                 = "pending"
	MCPStatusConfiguredUnknown       = "configured-unknown"
	MCPStatusNeedsReload             = "needs-reload"
	MCPStatusAuthorizedPendingReload = "authorized-pending-reload"
	MCPStatusDisabled                = "disabled"
	MCPStatusFailed                  = "failed"
	MCPStatusReservedConflict        = "reserved-conflict"
)

// Unified MCP error classification values.
const (
	MCPErrorOAuthExpired     = "oauth-expired"
	MCPErrorStaticHeader401  = "static-header-401"
	MCPErrorForbidden403     = "forbidden-403"
	MCPErrorReservedConflict = "reserved-conflict"
)

// Unified MCP authentication mode values.
const (
	MCPAuthNone     = "none"
	MCPAuthOAuth    = "oauth"
	MCPAuthHeader   = "header"
	MCPAuthInternal = "internal"
)

// ErrStaleMCPOpBinding is returned when an asynchronous MCP operation callback
// no longer matches the live session, backend, subprocess, node, or config rev.
var ErrStaleMCPOpBinding = errors.New("过期 MCP 操作回调已丢弃")

// ErrMCPAuthAwaitingBrowser is returned when a claude.ai cloud connector opened the
// browser for authorization and polling timed out before authorization completed.
var ErrMCPAuthAwaitingBrowser = errors.New("mcp auth awaiting browser confirmation")

// IsDeferredClaudeAIConnectorAuth reports whether a Claude CLI exit-0 login
// corresponds to a claude.ai cloud connector whose CLI only opens the browser
// and exits immediately without waiting for browser authorization to finish.
func IsDeferredClaudeAIConnectorAuth(serverName, cliOutput string) bool {
	if strings.Contains(strings.ToLower(cliOutput), "once authorized on claude.ai") {
		return true
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(serverName)), "claude.ai ")
}

func isNeedsAuthReconnectErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "needs-auth") || strings.Contains(low, "needs_auth")
}

const (
	maxStaticMCPConfigBytes = 64 << 20
	maxCodexMCPListBytes    = 4 << 20
	maxMCPCommandOutputLen  = 64 << 10
	maxSanitizedDetailBytes = 4096
)

// MCPConfigNodeChange identifies one external MCP config node modified, added,
// deleted, or rolled back on disk. When RawName is empty, every external server
// for ClientID is treated as changed.
type MCPConfigNodeChange struct {
	ClientID       string
	Scope          string
	ConfigPath     string
	ProjectRoot    string
	HomeDir        string // optional explicit home dir override from caller (empty uses Manager/OS default)
	RawName        string
	Deleted        bool
	ReverifySource bool // re-resolve authoritative disk source even when file was restored rather than deleted (H6)
}

// MCPServerStatus describes the live or static state of one MCP server visible
// to an AI session. Raw credentials (env/headers/tokens) are NEVER retained.
type MCPServerStatus struct {
	Name              string        `json:"name"`
	Transport         string        `json:"transport,omitempty"`
	Scope             string        `json:"scope,omitempty"`
	Source            string        `json:"source,omitempty"`
	ConfigPath        string        `json:"config_path,omitempty"`
	ProjectRoot       string        `json:"project_root,omitempty"`
	Status            string        `json:"status"`
	ErrorKind         string        `json:"error_kind,omitempty"`
	ErrorDetail       string        `json:"error_detail,omitempty"`
	MissingScopes     []string      `json:"missing_scopes,omitempty"`
	Tools             []string      `json:"tools,omitempty"`
	AuthMode          string        `json:"auth_mode,omitempty"`
	Builtin           bool          `json:"builtin,omitempty"`
	DisabledInProject bool          `json:"disabled_in_project,omitempty"`
	ReservedConflict  bool          `json:"reserved_conflict,omitempty"`
	ConfigRev         uint64        `json:"config_rev,omitempty"`
	IncidentSeq       uint64        `json:"incident_seq,omitempty"`
	AuthOp            *MCPOpBinding `json:"auth_op,omitempty"`

	// Internal runtime/static provenance flags (copied by clone, never serialized).
	entryDisabled         bool
	projectPolicyDisabled bool
	pendingToggleOpID     uint64
	configSourceRev       uint64 // bumped ONLY on config/node source changes (never on enable/disable flips, I3)
}

// MCPOpBinding anchors an in-flight MCP authentication/recovery operation to
// the exact session, backend, subprocess instance, node key, and config rev
// that initiated it so stale callbacks are always discarded.
type MCPOpBinding struct {
	OpSeq          uint64      `json:"op_seq"`
	BackendID      string      `json:"backend_id"`
	BackendKind    BackendKind `json:"backend_kind"`
	SessionID      string      `json:"session_id"`
	ProcInstanceID string      `json:"proc_instance_id,omitempty"`
	NodeKey        string      `json:"node_key"`
	ConfigRev      uint64      `json:"config_rev"`
	Stage          string      `json:"stage,omitempty"` // "browser", "verifying"
	ViaTerminal    bool        `json:"via_terminal,omitempty"`
	StartedAt      time.Time   `json:"started_at"`
}

// ACPMCPCapabilities records the MCP transport capabilities negotiated during
// an ACP adapter's initialize handshake.
type ACPMCPCapabilities struct {
	Probed       bool   `json:"probed"`
	HTTP         bool   `json:"http"`
	SSE          bool   `json:"sse"`
	AgentName    string `json:"agent_name,omitempty"`
	AgentVersion string `json:"agent_version,omitempty"`
}

// MCPSessionSnapshot is a race-free, session-independent snapshot of all MCP
// servers visible to a session (decoupled from assistant message indices).
type MCPSessionSnapshot struct {
	SessionID      string             `json:"session_id"`
	BackendID      string             `json:"backend_id,omitempty"`
	BackendKind    BackendKind        `json:"backend_kind,omitempty"`
	ProcInstanceID string             `json:"proc_instance_id,omitempty"`
	ActiveProc     bool               `json:"active_proc"`
	UpdatedAt      time.Time          `json:"updated_at,omitempty"`
	SnapshotRev    uint64             `json:"snapshot_rev"`
	LastRefreshSeq uint64             `json:"last_refresh_seq,omitempty"`
	Servers        []MCPServerStatus  `json:"servers,omitempty"`
	ACPCaps        ACPMCPCapabilities `json:"acp_caps"`
	LastError      string             `json:"last_error,omitempty"`
}

// MCPAuthHint summarizes a classified MCP auth/permission error parsed from a
// failing tool invocation without misclassifying static-header 401 or 403 as OAuth.
type MCPAuthHint struct {
	ServerName    string   `json:"server_name"`
	ErrorKind     string   `json:"error_kind"`
	MissingScopes []string `json:"missing_scopes,omitempty"`
	Detail        string   `json:"detail,omitempty"`
}

func (b *MCPOpBinding) clone() *MCPOpBinding {
	if b == nil {
		return nil
	}
	cp := *b
	return &cp
}

func (s MCPServerStatus) clone() MCPServerStatus {
	cp := s
	cp.MissingScopes = slices.Clone(s.MissingScopes)
	cp.Tools = slices.Clone(s.Tools)
	cp.AuthOp = s.AuthOp.clone()
	return cp
}

func (snap MCPSessionSnapshot) clone() MCPSessionSnapshot {
	cp := snap
	if len(snap.Servers) > 0 {
		cp.Servers = make([]MCPServerStatus, len(snap.Servers))
		for i, srv := range snap.Servers {
			cp.Servers[i] = srv.clone()
		}
	}
	return cp
}

// CheckMCPActionCapability is the single capability guard shared by UI buttons,
// menus, and `/mcp` slash commands (actions: "auth", "reconnect", "toggle-disable", "logout").
func CheckMCPActionCapability(srv MCPServerStatus, backendKind BackendKind, action string) (bool, string) {
	act := strings.ToLower(strings.TrimSpace(action))
	authMode := strings.ToLower(strings.TrimSpace(srv.AuthMode))
	errKind := strings.ToLower(strings.TrimSpace(srv.ErrorKind))
	status := strings.ToLower(strings.TrimSpace(srv.Status))
	scope := strings.ToLower(strings.TrimSpace(srv.Scope))
	name := strings.TrimSpace(srv.Name)

	isDisabled := srv.DisabledInProject || status == MCPStatusDisabled
	isConflict := srv.ReservedConflict || status == MCPStatusReservedConflict || errKind == MCPErrorReservedConflict
	isBuiltin := srv.Builtin || authMode == MCPAuthInternal
	isReservedGode := strings.EqualFold(name, "gode")

	switch act {
	case "auth":
		if backendKind == BackendOpenAICompat {
			return false, "直连 API 后端暂不支持外部 MCP OAuth 登录"
		}
		if backendKind != BackendClaudeCLI && backendKind != BackendACP {
			return false, "当前后端不支持外部 MCP 授权操作"
		}
		if isBuiltin {
			return false, "内置 Gode MCP 网关由 IDE 自动认证，无需外部 OAuth 登录"
		}
		if isConflict {
			return false, "外部同名 gode 配置已隔离，禁止执行外部 OAuth 授权"
		}
		if isReservedGode {
			return false, "内置 Gode MCP 网关（gode）受保护，不支持外部 OAuth 授权"
		}
		if isDisabled {
			return false, "该 MCP 服务当前已停用，请先启用后再执行授权"
		}
		if srv.AuthOp != nil {
			return false, "该 MCP 服务已有进行中的授权流程，请等待完成或先取消"
		}
		if authMode == MCPAuthNone {
			return false, "该 MCP 服务无需认证，不支持 OAuth 登录"
		}
		if authMode == MCPAuthHeader || errKind == MCPErrorStaticHeader401 {
			return false, "该 MCP 使用静态 Header/Token 认证（非 OAuth），请更新配置中的凭据后重新应用"
		}
		if errKind == MCPErrorForbidden403 || status == MCPStatusForbidden {
			return false, "当前账号权限不足（HTTP 403），重新登录不会自动授予缺失权限，请核对缺失权限范围"
		}
		if scope == "dynamic" {
			return false, "动态作用域的 MCP 服务不支持独立 CLI OAuth 登录，请通过会话认证能力处理"
		}
		if name == "" {
			return false, "缺少目标 MCP 服务名"
		}
		if authMode == "" && status != MCPStatusNeedsAuth && errKind != MCPErrorOAuthExpired {
			return true, "认证方式待确认，执行登录时将由 CLI 校验是否支持 OAuth"
		}
		return true, ""

	case "reconnect":
		if backendKind == BackendOpenAICompat {
			return false, "直连 API 后端暂不支持外部 MCP 重连"
		}
		if backendKind != BackendClaudeCLI && backendKind != BackendACP {
			return false, "当前后端不支持 MCP 重连操作"
		}
		if backendKind == BackendACP && name != "" {
			return false, "Codex ACP 的 /mcp reconnect 不接收服务名，请使用无参 /mcp reconnect 重载全部 MCP"
		}
		if isConflict {
			return false, "外部同名 gode 配置已隔离，不支持重连"
		}
		if isBuiltin || isReservedGode {
			return false, "内置 Gode MCP 网关由 IDE 自动维护，不支持外部重连操作"
		}
		if isDisabled {
			return false, "该 MCP 服务当前已停用，请先启用后再重连"
		}
		if status == MCPStatusNeedsAuth || errKind == MCPErrorOAuthExpired {
			return false, "该 MCP 服务需要重新授权，请先完成 OAuth 登录"
		}
		if errKind == MCPErrorStaticHeader401 {
			return false, "该 MCP 静态 Header/Token 认证失效（401），请更新配置凭据而非直接重连"
		}
		if errKind == MCPErrorForbidden403 || status == MCPStatusForbidden {
			return false, "该 MCP 权限不足（HTTP 403），请先补充缺失权限范围"
		}
		return true, ""

	case "toggle-disable":
		if backendKind == BackendOpenAICompat {
			return false, "直连 API 后端暂不支持停用外部 MCP"
		}
		if backendKind == BackendACP {
			return false, "Codex 停用需改写 ~/.codex/config.toml，M1 阶段暂不开放写盘停用（待 M2 安全改写器）"
		}
		if backendKind != BackendClaudeCLI {
			return false, "当前后端不支持停用 MCP 服务"
		}
		if isBuiltin {
			return false, "内置 Gode MCP 网关不可在此停用"
		}
		if isConflict {
			return false, "外部同名 gode 配置已隔离，请通过配置文件处理冲突"
		}
		if isReservedGode {
			return false, "内置 Gode MCP 网关（gode）不可停用或切换"
		}
		if name == "" {
			return false, "缺少目标 MCP 服务名"
		}
		return true, ""

	case "logout":
		if backendKind == BackendOpenAICompat {
			return false, "直连 API 后端不支持外部 MCP 注销"
		}
		if backendKind != BackendClaudeCLI && backendKind != BackendACP {
			return false, "当前后端不支持 MCP 注销操作"
		}
		if isBuiltin {
			return false, "内置 Gode MCP 网关不支持外部注销"
		}
		if isConflict {
			return false, "外部同名 gode 配置已隔离，不支持外部注销"
		}
		if isReservedGode {
			return false, "内置 Gode MCP 网关（gode）不支持外部注销"
		}
		if srv.AuthOp != nil {
			return false, "该 MCP 服务正在进行授权，请先等待完成或取消"
		}
		if authMode == MCPAuthNone {
			return false, "该 MCP 服务无需认证，无 OAuth 凭据可注销"
		}
		if authMode == MCPAuthHeader || errKind == MCPErrorStaticHeader401 {
			return false, "静态 Header 凭据配置于配置文件中，不支持 OAuth 注销"
		}
		if scope == "dynamic" {
			return false, "动态作用域的 MCP 服务不支持独立 CLI 注销"
		}
		if name == "" {
			return false, "缺少目标 MCP 服务名"
		}
		if authMode == "" && status != MCPStatusNeedsAuth && errKind != MCPErrorOAuthExpired {
			return true, "认证方式待确认，执行注销时将由 CLI 校验是否存在 OAuth 凭据"
		}
		return true, ""

	default:
		return false, fmt.Sprintf("不支持的 MCP 操作: %s", action)
	}
}

// ResolveClaudeMCPBinary locates the local `claude` executable, honoring customPath when set.
func ResolveClaudeMCPBinary(customPath string) string {
	return resolveClaudeBinary(customPath)
}

// ResolveCodexMCPBinary locates the local `codex` CLI binary from PATH or common user directories.
func ResolveCodexMCPBinary() string {
	if found, err := exec.LookPath("codex"); err == nil {
		return found
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, ".local", "bin", "codex"),
		filepath.Join(home, ".npm-global", "bin", "codex"),
		filepath.Join(home, ".cargo", "bin", "codex"),
		"/opt/homebrew/bin/codex",
		"/usr/local/bin/codex",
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

func validateMCPServerName(serverName string) (string, error) {
	name := strings.TrimSpace(serverName)
	if name == "" {
		return "", errors.New("MCP 服务名不能为空")
	}
	if strings.HasPrefix(name, "-") {
		return "", fmt.Errorf("非法的 MCP 服务名 %q（不能以 '-' 开头）", name)
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == 0 {
			return "", fmt.Errorf("非法的 MCP 服务名 %q（包含控制字符）", name)
		}
	}
	return name, nil
}

// ClaudeMCPLoginCommand builds the direct argv for `claude mcp login <serverName>`
// without invoking a shell or touching any private cache files.
func ClaudeMCPLoginCommand(bin, serverName string) ([]string, error) {
	resolved := strings.TrimSpace(bin)
	if resolved == "" {
		resolved = ResolveClaudeMCPBinary("")
	}
	if resolved == "" {
		return nil, errors.New("未检测到本机 claude CLI，无法发起 MCP 登录")
	}
	name, err := validateMCPServerName(serverName)
	if err != nil {
		return nil, err
	}
	return []string{resolved, "mcp", "login", name}, nil
}

// CodexMCPLoginCommand builds the direct argv for `codex mcp login <serverName>`
// without invoking a shell.
func CodexMCPLoginCommand(bin, serverName string) ([]string, error) {
	resolved := strings.TrimSpace(bin)
	if resolved == "" {
		resolved = ResolveCodexMCPBinary()
	}
	if resolved == "" {
		return nil, errors.New("未检测到本机 codex CLI，无法发起 MCP 登录")
	}
	name, err := validateMCPServerName(serverName)
	if err != nil {
		return nil, err
	}
	return []string{resolved, "mcp", "login", name}, nil
}

// RunMCPLoginCLI executes an MCP login/logout CLI command directly (no shell),
// supporting clean context cancellation/timeout via child process group kill
// and returning exit code + sanitized output. Never touches private caches.
func RunMCPLoginCLI(ctx context.Context, argv []string, workDir string, env []string) (int, string, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return -1, "", errors.New("MCP 命令参数为空")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return -1, "", err
	}

	if code, out, err, usedPTY := runMCPCommandWithPTY(ctx, argv, workDir, env); usedPTY {
		return code, out, err
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	if strings.TrimSpace(workDir) != "" {
		cmd.Dir = workDir
	}
	if len(env) > 0 {
		cmd.Env = slices.Clone(env)
	} else {
		cmd.Env = os.Environ()
	}
	configureChildProcGroup(cmd)

	outBuf := &acpBoundedBuffer{max: maxMCPCommandOutputLen}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	if err := cmd.Start(); err != nil {
		return -1, "", fmt.Errorf("启动 MCP 命令失败: %w", err)
	}

	doneWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			killChildProcGroup(cmd)
		case <-doneWatch:
		}
	}()

	waitErr := cmd.Wait()
	close(doneWatch)

	sanitized := sanitizeMCPOutput(outBuf.String())
	if ctx.Err() != nil {
		return -1, sanitized, ctx.Err()
	}
	if waitErr == nil {
		return 0, sanitized, nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return exitErr.ExitCode(), sanitized, waitErr
	}
	return -1, sanitized, waitErr
}

// RunMCPLogoutCLI executes `claude mcp logout <server>` or `codex mcp logout <server>`.
func RunMCPLogoutCLI(ctx context.Context, bin, cliKind, serverName, workDir string, env []string) error {
	name, err := validateMCPServerName(serverName)
	if err != nil {
		return err
	}
	resolved := strings.TrimSpace(bin)
	switch strings.ToLower(strings.TrimSpace(cliKind)) {
	case "claude", string(BackendClaudeCLI):
		if resolved == "" {
			resolved = ResolveClaudeMCPBinary("")
		}
		if resolved == "" {
			return errors.New("未检测到本机 claude CLI，无法注销 MCP 凭据")
		}
	case "codex", string(BackendACP):
		if resolved == "" {
			resolved = ResolveCodexMCPBinary()
		}
		if resolved == "" {
			return errors.New("未检测到本机 codex CLI，无法注销 MCP 凭据")
		}
	default:
		return fmt.Errorf("不支持的 MCP 注销客户端类型: %q", cliKind)
	}
	argv := []string{resolved, "mcp", "logout", name}
	code, out, runErr := RunMCPLoginCLI(ctx, argv, workDir, env)
	if runErr != nil {
		if out != "" {
			return fmt.Errorf("MCP 注销失败 (exit %d): %s", code, out)
		}
		return fmt.Errorf("MCP 注销失败: %w", runErr)
	}
	if code != 0 {
		if out != "" {
			return fmt.Errorf("MCP 注销失败 (exit %d): %s", code, out)
		}
		return fmt.Errorf("MCP 注销失败 (exit %d)", code)
	}
	return nil
}

// codexMCPListEntry strictly allowlists ONLY non-secret fields from `codex mcp list --json`.
// Any `env`, `headers`, `http_headers`, or token fields are intentionally ignored at decode time.
type codexMCPListEntry struct {
	Name            string `json:"name"`
	Enabled         *bool  `json:"enabled"`
	AuthStatus      string `json:"auth_status"`
	AuthStatusCamel string `json:"authStatus"`
	Transport       struct {
		Type    string `json:"type"`
		URL     string `json:"url"`
		Command string `json:"command"`
	} `json:"transport"`
}

// QueryCodexMCPConfigList executes `codex mcp list --json` and parses ONLY strict
// allowlist fields (`name`, `enabled`, `auth_status`, `transport.type`, `transport.url`, `transport.command`).
// Raw `env` and `headers` values are never read or retained. Non-disabled external
// servers without an explicit login failure are honestly reported as "configured-unknown",
// and any external "gode" entry is quarantined with ReservedConflict=true.
func QueryCodexMCPConfigList(ctx context.Context, bin, workDir string, env []string) ([]MCPServerStatus, error) {
	resolved := strings.TrimSpace(bin)
	if resolved == "" {
		resolved = ResolveCodexMCPBinary()
	}
	if resolved == "" {
		return nil, errors.New("未检测到本机 codex CLI，无法读取 Codex MCP 配置列表")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}

	cmd := exec.Command(resolved, "mcp", "list", "--json")
	if strings.TrimSpace(workDir) != "" {
		cmd.Dir = workDir
	}
	if len(env) > 0 {
		cmd.Env = slices.Clone(env)
	} else {
		cmd.Env = os.Environ()
	}
	configureChildProcGroup(cmd)

	stdoutBuf := &acpBoundedBuffer{max: maxCodexMCPListBytes}
	stderrBuf := &acpBoundedBuffer{max: maxMCPCommandOutputLen}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 codex mcp list 失败: %w", err)
	}
	doneWatch := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			killChildProcGroup(cmd)
		case <-doneWatch:
		}
	}()
	waitErr := cmd.Wait()
	close(doneWatch)

	if runCtx.Err() != nil {
		return nil, runCtx.Err()
	}
	if waitErr != nil {
		errOut := sanitizeMCPOutput(stderrBuf.String())
		if errOut != "" {
			return nil, fmt.Errorf("执行 codex mcp list 失败: %s", errOut)
		}
		return nil, fmt.Errorf("执行 codex mcp list 失败: %w", waitErr)
	}

	raw := bytes.TrimSpace([]byte(stdoutBuf.String()))
	if len(raw) == 0 {
		return nil, nil
	}

	var entries []codexMCPListEntry
	if raw[0] == '[' {
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, fmt.Errorf("解析 codex mcp list 输出失败: %w", err)
		}
	} else {
		var wrapper struct {
			Servers    []codexMCPListEntry `json:"servers"`
			MCPServers []codexMCPListEntry `json:"mcp_servers"`
		}
		if err := json.Unmarshal(raw, &wrapper); err != nil {
			return nil, fmt.Errorf("解析 codex mcp list 输出失败: %w", err)
		}
		if len(wrapper.Servers) > 0 {
			entries = wrapper.Servers
		} else {
			entries = wrapper.MCPServers
		}
	}

	home, _ := os.UserHomeDir()
	cfgPath := ""
	if home != "" {
		cfgPath = filepath.Join(home, ".codex", "config.toml")
	}

	out := make([]MCPServerStatus, 0, len(entries))
	for _, e := range entries {
		name := strings.TrimSpace(e.Name)
		if name == "" {
			continue
		}
		transport := normalizeMCPTransport(e.Transport.Type)
		if transport == "" {
			if strings.TrimSpace(e.Transport.URL) != "" {
				transport = "http"
			} else if strings.TrimSpace(e.Transport.Command) != "" {
				transport = "stdio"
			}
		}
		rawAuthStatus := strings.ToLower(strings.TrimSpace(e.AuthStatus))
		if rawAuthStatus == "" {
			rawAuthStatus = strings.ToLower(strings.TrimSpace(e.AuthStatusCamel))
		}
		authMode := ""
		needsOAuthLogin := false
		switch rawAuthStatus {
		case "unsupported", "none", "no_auth":
			authMode = MCPAuthNone
		case "bearer_token", "bearer", "header", "api_key", "static_header":
			authMode = MCPAuthHeader
		case "oauth", "logged_in", "oauth_logged_in":
			authMode = MCPAuthOAuth
		case "not_logged_in", "oauth_not_logged_in":
			authMode = MCPAuthOAuth
			needsOAuthLogin = true
		case "":
			if transport == "stdio" {
				authMode = MCPAuthNone
			}
		}
		enabled := e.Enabled == nil || *e.Enabled

		srv := MCPServerStatus{
			Name:       name,
			Transport:  transport,
			Scope:      "user",
			Source:     "codex_cli",
			ConfigPath: cfgPath,
			AuthMode:   authMode,
		}
		if strings.EqualFold(name, "gode") {
			if strings.TrimSpace(e.Transport.Command) == "" && mcpconfig.IsGodeOwnGatewayURL(e.Transport.URL) {
				// Gode's own Passenger MCP gateway registered in Codex config; built-in
				// gode entry already represents it without raising a red conflict badge.
				continue
			}
			srv.ReservedConflict = true
			srv.Status = MCPStatusReservedConflict
			srv.ErrorKind = MCPErrorReservedConflict
			srv.ErrorDetail = "外部 Codex 配置中存在同名 gode 服务，已隔离且不覆盖内置 Gode MCP 网关"
		} else if !enabled {
			srv.Status = MCPStatusDisabled
		} else if needsOAuthLogin {
			srv.Status = MCPStatusNeedsAuth
			srv.ErrorKind = MCPErrorOAuthExpired
		} else {
			srv.Status = MCPStatusConfiguredUnknown
		}
		out = append(out, srv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

var (
	reMCPServerMention = regexp.MustCompile(`(?i)\bmcp\s+server\s+["']?([A-Za-z0-9._:@/-]+)["']?`)
	reHTTP403          = regexp.MustCompile(`(?i)(?:\b(?:http(?:/[0-9.]+)?|status(?:\s+code|_code)?|response(?:\s+status)?|err(?:or)?(?:\s+code)?)\s*[:=]?\s*403\b|\b403\b\s*[:\-]?\s*(?:forbidden|access\s+denied|permission\s+denied|insufficient[_\s]+scope|missing[_\s]+scope))`)
	reHTTP401          = regexp.MustCompile(`(?i)(?:\b(?:http(?:/[0-9.]+)?|status(?:\s+code|_code)?|response(?:\s+status)?|err(?:or)?(?:\s+code)?)\s*[:=]?\s*401\b|\b401\b\s*[:\-]?\s*(?:unauthorized|unauthenticated|invalid[_\s]+token|oauth|auth))`)
	reQuotedScope      = regexp.MustCompile(`(?i)\bscope\s*=\s*["']([^"']+)["']`)
	reLabeledScopes    = regexp.MustCompile(`(?i)(?:missing|required)\s+scopes?\s*[:=]\s*([^\n.;]+)`)
	reANSI             = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)
	reAuthHeader       = regexp.MustCompile(`(?i)(Authorization\s*:\s*(?:Bearer|Basic|Token)\s+)(\S+)`)
	reBearerToken      = regexp.MustCompile(`(?i)\b(Bearer\s+)([A-Za-z0-9._~+/=-]{8,})`)
	reSecretKV         = regexp.MustCompile(`(?i)\b(x-gode-internal-token|x-api-key|api[-_]?key|access[-_]?token|refresh[-_]?token|client[-_]?secret|password|passwd|pwd|secret|token)\s*([:=])\s*["']?([^\s"'&;,]+)["']?`)
	reURLCreds         = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s:@]+):([^/\s@]+)@`)
	reKnownTokenPrefix = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|xox[baprs]-[A-Za-z0-9-]{10,})\b`)
)

func sanitizeMCPOutput(raw string) string {
	s := reANSI.ReplaceAllString(raw, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "")
	s = reAuthHeader.ReplaceAllString(s, "${1}[REDACTED]")
	s = reBearerToken.ReplaceAllString(s, "${1}[REDACTED]")
	s = reSecretKV.ReplaceAllString(s, "${1}${2}[REDACTED]")
	s = reURLCreds.ReplaceAllString(s, "${1}[REDACTED]@")
	s = reKnownTokenPrefix.ReplaceAllString(s, "[REDACTED]")
	s = strings.TrimSpace(s)
	if len(s) > maxSanitizedDetailBytes {
		end := maxSanitizedDetailBytes
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		s = s[:end] + "…"
	}
	return s
}

func extractExternalMCPServerFromTool(toolName, errText string) string {
	t := strings.TrimSpace(toolName)
	lowT := strings.ToLower(t)
	if strings.HasPrefix(lowT, "mcp__") {
		rest := t[len("mcp__"):]
		srv, _, ok := strings.Cut(rest, "__")
		if ok && strings.TrimSpace(srv) != "" {
			if strings.EqualFold(srv, "gode") {
				return ""
			}
			return srv
		}
	} else if t != "" {
		// Never match free-form mentions inside non-MCP tools like Bash, Read, or go test output.
		return ""
	}
	if m := reMCPServerMention.FindStringSubmatch(errText); len(m) == 2 {
		srv := strings.TrimSpace(m[1])
		if srv != "" && !strings.EqualFold(srv, "gode") {
			return srv
		}
	}
	return ""
}

func extractMissingScopes(errText string) []string {
	seen := make(map[string]bool)
	var scopes []string
	addTokens := func(raw string) {
		raw = strings.Trim(raw, " \t\r\n\"'()[]{}")
		fields := strings.FieldsFunc(raw, func(r rune) bool {
			return unicode.IsSpace(r) || r == ',' || r == ';'
		})
		for _, f := range fields {
			f = strings.Trim(f, "\"'()[]{}.")
			if f == "" || seen[f] {
				continue
			}
			seen[f] = true
			scopes = append(scopes, f)
		}
	}
	for _, m := range reQuotedScope.FindAllStringSubmatch(errText, -1) {
		if len(m) == 2 {
			addTokens(m[1])
		}
	}
	for _, m := range reLabeledScopes.FindAllStringSubmatch(errText, -1) {
		if len(m) == 2 {
			addTokens(m[1])
		}
	}
	return scopes
}

func looksLikeLocalOSPermissionError(low string) bool {
	if strings.Contains(low, "eacces") || strings.Contains(low, "eperm") || strings.Contains(low, "operation not permitted") {
		return true
	}
	for _, verb := range []string{"open ", "stat ", "lstat ", "read ", "write ", "mkdir ", "remove ", "unlink ", "chmod ", "chown ", "rename ", "exec ", "fork/exec "} {
		if strings.Contains(low, verb) && (strings.Contains(low, "permission denied") || strings.Contains(low, "access denied")) {
			return true
		}
	}
	return false
}

// ParseClaudeMCPAuthHint inspects a failing external MCP tool call and distinguishes
// HTTP 403 insufficient scope, static-header 401, and OAuth 401/expired errors.
// It prioritizes explicit HTTP status codes and auth errors over generic refusal text,
// excludes local OS/filesystem permission errors, and NEVER blindly classifies a bare
// HTTP 401 as OAuth expired (R9, F7).
func ParseClaudeMCPAuthHint(toolName, errText string) (MCPAuthHint, bool) {
	srv := extractExternalMCPServerFromTool(toolName, errText)
	if srv == "" || strings.TrimSpace(errText) == "" {
		return MCPAuthHint{}, false
	}
	low := strings.ToLower(errText)
	detail := sanitizeMCPOutput(errText)

	has403 := reHTTP403.MatchString(errText)
	hasExplicitScopeErr := strings.Contains(low, "insufficient_scope") ||
		strings.Contains(low, "insufficient scope") ||
		strings.Contains(low, "missing scope") ||
		strings.Contains(low, "missing required scope")
	has401 := reHTTP401.MatchString(errText) ||
		strings.Contains(low, "unauthorized") ||
		strings.Contains(low, "unauthenticated")

	// 1. Explicit HTTP 403 or explicit scope deficiency (not shadowed by an explicit 401).
	if has403 || (hasExplicitScopeErr && !has401) {
		return MCPAuthHint{
			ServerName:    srv,
			ErrorKind:     MCPErrorForbidden403,
			MissingScopes: extractMissingScopes(errText),
			Detail:        detail,
		}, true
	}

	// 2. Explicit static header / API key / PAT credential errors with 401 context.
	// Checked BEFORE generic "access denied" so messages like
	// "HTTP 401 Unauthorized: invalid X-API-Key, access denied" stay static-header-401.
	isStaticHeader := strings.Contains(low, "x-api-key") ||
		strings.Contains(low, "api key") ||
		strings.Contains(low, "api-key") ||
		strings.Contains(low, "api_key") ||
		strings.Contains(low, "static header") ||
		strings.Contains(low, "static token") ||
		strings.Contains(low, "personal access token") ||
		strings.Contains(low, "basic auth") ||
		strings.Contains(low, "authorization header") ||
		strings.Contains(low, "missing header") ||
		strings.Contains(low, "invalid header") ||
		strings.Contains(low, "bearer_token_env_var") ||
		strings.Contains(low, "env_http_headers")
	if isStaticHeader && has401 {
		return MCPAuthHint{
			ServerName: srv,
			ErrorKind:  MCPErrorStaticHeader401,
			Detail:     detail,
		}, true
	}

	// 3. Explicit OAuth / MCP login / token expiration cues.
	// Checked BEFORE generic "access denied" so messages like
	// "HTTP 401 Unauthorized: OAuth token expired, access denied" classify as OAuth expired.
	hasExplicitOAuthPhrase := strings.Contains(low, "oauth token expired") ||
		strings.Contains(low, "oauth login required") ||
		strings.Contains(low, "oauth authentication required") ||
		strings.Contains(low, "oauth authentication failed") ||
		strings.Contains(low, "oauth authorization required") ||
		strings.Contains(low, "oauth session expired") ||
		strings.Contains(low, "needs-auth") ||
		strings.Contains(low, "needs auth") ||
		strings.Contains(low, "needs_auth") ||
		strings.Contains(low, "re-authenticate") ||
		strings.Contains(low, "reauthenticate") ||
		strings.Contains(low, "invalid_token") ||
		strings.Contains(low, "invalid_grant") ||
		strings.Contains(low, "token expired") ||
		strings.Contains(low, "token has expired") ||
		strings.Contains(low, "expired token") ||
		strings.Contains(low, "access token expired") ||
		strings.Contains(low, "refresh token expired") ||
		strings.Contains(low, "refresh_token expired") ||
		strings.Contains(low, "session expired") ||
		strings.Contains(low, "login expired") ||
		strings.Contains(low, "authentication expired") ||
		strings.Contains(low, "mcp login") ||
		strings.Contains(low, "run /mcp") ||
		strings.Contains(low, "www-authenticate: bearer") ||
		strings.Contains(low, "authorization_pending")

	hasOAuthCue := hasExplicitOAuthPhrase ||
		(has401 && (strings.Contains(low, "oauth") ||
			strings.Contains(low, "refresh_token") ||
			strings.Contains(low, "refresh token")))
	if hasOAuthCue {
		return MCPAuthHint{
			ServerName: srv,
			ErrorKind:  MCPErrorOAuthExpired,
			Detail:     detail,
		}, true
	}

	// 4. Uncoded explicit service authorization denial (ONLY when NOT an explicit 401
	// and NOT a local OS/filesystem permission error like "open report.csv: permission denied").
	if !has401 && !looksLikeLocalOSPermissionError(low) {
		isUncodedForbidden := strings.Contains(low, "access denied") ||
			strings.Contains(low, "not authorized") ||
			strings.Contains(low, "forbidden: access") ||
			strings.Contains(low, "forbidden: permission") ||
			strings.Contains(low, "forbidden: insufficient")
		if isUncodedForbidden {
			return MCPAuthHint{
				ServerName:    srv,
				ErrorKind:     MCPErrorForbidden403,
				MissingScopes: extractMissingScopes(errText),
				Detail:        detail,
			}, true
		}
	}

	// Bare 401 without OAuth or static-header evidence is intentionally NOT forced
	// into oauth-expired so callers don't offer a broken OAuth button blindly.
	return MCPAuthHint{}, false
}

// staticClaudeServerEntry reads ONLY non-secret structural metadata from Claude JSON configs.
// Header/env values are NEVER stored; header presence is checked strictly as a boolean.
type staticClaudeServerEntry struct {
	Type     string                     `json:"type"`
	URL      string                     `json:"url"`
	Command  string                     `json:"command"`
	Disabled bool                       `json:"disabled"`
	Headers  map[string]json.RawMessage `json:"headers"`
}

type staticClaudeRawProjectEntry struct {
	MCPServers             map[string]json.RawMessage `json:"mcpServers"`
	DisabledMCPServers     json.RawMessage            `json:"disabledMcpServers"`
	DisabledMCPJSONServers json.RawMessage            `json:"disabledMcpjsonServers"`
}

type staticClaudeRawConfig struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
	Projects   map[string]json.RawMessage `json:"projects"`
}

type staticProjectRawMCPFile struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
}

func decodeStringSliceRelaxed(raw json.RawMessage) []string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return list
	}
	return nil
}

func resolveEffectiveMCPHomeDir(homeOverride string) string {
	if home := strings.TrimSpace(homeOverride); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return strings.TrimSpace(home)
}

// ReadStaticClaudeMCPServers performs a pure static JSON read of `~/.claude.json`
// and `<projectRoot>/.mcp.json` when no live Claude CLI process exists.
// It NEVER launches any subprocess or stdio command, decodes ONLY the active
// project entry from `projects` (gracefully ignoring malformed historical sibling
// projects), respects precedence (local > project > user), applies
// `projects[projectRoot].disabledMcpServers`, quarantines any external `"gode"`
// entry as ReservedConflict, and returns any oversized/corrupted file warnings.
func ReadStaticClaudeMCPServers(homeDir, projectRoot string) ([]MCPServerStatus, error) {
	out, _, err := readStaticClaudeMCPServersWithMeta(homeDir, projectRoot)
	return out, err
}

func readStaticClaudeMCPServersWithMeta(homeDir, projectRoot string) ([]MCPServerStatus, bool, error) {
	home := resolveEffectiveMCPHomeDir(homeDir)
	cleanProj := cleanPathForCompare(projectRoot)

	type candidate struct {
		entry       staticClaudeServerEntry
		scope       string
		configPath  string
		projectRoot string
	}
	merged := make(map[string]candidate)
	localOverrides := make(map[string]candidate)
	disabledSet := make(map[string]bool)
	hasClaudeJSON := false
	var warnings []error

	if home != "" {
		claudePath := filepath.Join(home, ".claude.json")
		raw, err := readBoundedFile(claudePath, maxStaticMCPConfigBytes)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				warnings = append(warnings, fmt.Errorf("读取 %s 失败: %w", filepath.Base(claudePath), err))
			}
		} else if len(bytes.TrimSpace(raw)) > 0 {
			var cfg staticClaudeRawConfig
			if uErr := json.Unmarshal(raw, &cfg); uErr != nil {
				warnings = append(warnings, fmt.Errorf("解析 %s 失败: %w", filepath.Base(claudePath), uErr))
			} else {
				hasClaudeJSON = true
				for name, entryRaw := range cfg.MCPServers {
					n := strings.TrimSpace(name)
					if n == "" {
						continue
					}
					var entry staticClaudeServerEntry
					if eErr := json.Unmarshal(entryRaw, &entry); eErr != nil {
						warnings = append(warnings, fmt.Errorf("解析 %s 中的用户级 MCP %q 失败: %w", filepath.Base(claudePath), n, eErr))
						continue
					}
					merged[n] = candidate{
						entry:      entry,
						scope:      "user",
						configPath: claudePath,
					}
				}
				if cleanProj != "" {
					for projKey, projRaw := range cfg.Projects {
						if cleanPathForCompare(projKey) != cleanProj {
							continue
						}
						var projCfg staticClaudeRawProjectEntry
						if pErr := json.Unmarshal(projRaw, &projCfg); pErr != nil {
							warnings = append(warnings, fmt.Errorf("解析 %s 中当前项目配置失败: %w", filepath.Base(claudePath), pErr))
							continue
						}
						for _, d := range decodeStringSliceRelaxed(projCfg.DisabledMCPServers) {
							if dn := strings.TrimSpace(d); dn != "" {
								disabledSet[dn] = true
							}
						}
						for _, d := range decodeStringSliceRelaxed(projCfg.DisabledMCPJSONServers) {
							if dn := strings.TrimSpace(d); dn != "" {
								disabledSet[dn] = true
							}
						}
						for name, entryRaw := range projCfg.MCPServers {
							n := strings.TrimSpace(name)
							if n == "" {
								continue
							}
							var entry staticClaudeServerEntry
							if eErr := json.Unmarshal(entryRaw, &entry); eErr != nil {
								warnings = append(warnings, fmt.Errorf("解析 %s 中项目本地 MCP %q 失败: %w", filepath.Base(claudePath), n, eErr))
								continue
							}
							localOverrides[n] = candidate{
								entry:       entry,
								scope:       "local",
								configPath:  claudePath,
								projectRoot: projectRoot,
							}
						}
					}
				}
			}
		}
	}

	// Project `.mcp.json` overrides user scope.
	if strings.TrimSpace(projectRoot) != "" {
		projMCPPath := filepath.Join(projectRoot, ".mcp.json")
		raw, err := readBoundedFile(projMCPPath, maxStaticMCPConfigBytes)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				warnings = append(warnings, fmt.Errorf("读取 %s 失败: %w", filepath.Base(projMCPPath), err))
			}
		} else if len(bytes.TrimSpace(raw)) > 0 {
			var pf staticProjectRawMCPFile
			if uErr := json.Unmarshal(raw, &pf); uErr != nil {
				warnings = append(warnings, fmt.Errorf("解析 %s 失败: %w", filepath.Base(projMCPPath), uErr))
			} else {
				for name, entryRaw := range pf.MCPServers {
					n := strings.TrimSpace(name)
					if n == "" {
						continue
					}
					var entry staticClaudeServerEntry
					if eErr := json.Unmarshal(entryRaw, &entry); eErr != nil {
						warnings = append(warnings, fmt.Errorf("解析 %s 中的项目 MCP %q 失败: %w", filepath.Base(projMCPPath), n, eErr))
						continue
					}
					merged[n] = candidate{
						entry:       entry,
						scope:       "project",
						configPath:  projMCPPath,
						projectRoot: projectRoot,
					}
				}
			}
		}
	}

	// Local project entry in `~/.claude.json` overrides both project and user scope.
	for name, cand := range localOverrides {
		merged[name] = cand
	}

	out := make([]MCPServerStatus, 0, len(merged))
	for name, cand := range merged {
		transport := normalizeMCPTransport(cand.entry.Type)
		if transport == "" {
			if strings.TrimSpace(cand.entry.URL) != "" {
				transport = "http"
			} else if strings.TrimSpace(cand.entry.Command) != "" {
				transport = "stdio"
			}
		}
		authMode := ""
		if transport == "stdio" {
			authMode = MCPAuthNone
		} else if len(cand.entry.Headers) > 0 {
			authMode = MCPAuthHeader
		}

		srv := MCPServerStatus{
			Name:                  name,
			Transport:             transport,
			Scope:                 cand.scope,
			Source:                "claude_static",
			ConfigPath:            cand.configPath,
			ProjectRoot:           cand.projectRoot,
			AuthMode:              authMode,
			entryDisabled:         cand.entry.Disabled,
			projectPolicyDisabled: disabledSet[name],
		}
		if strings.EqualFold(name, "gode") {
			if strings.TrimSpace(cand.entry.Command) == "" && mcpconfig.IsGodeOwnGatewayURL(cand.entry.URL) {
				// Gode's own local Passenger gateway registered in Claude config.
				continue
			}
			srv.ReservedConflict = true
			srv.Status = MCPStatusReservedConflict
			srv.ErrorKind = MCPErrorReservedConflict
			srv.ErrorDetail = "外部 Claude 配置中存在同名 gode 服务，已隔离且不覆盖内置 Gode MCP 网关"
		} else if cand.entry.Disabled || disabledSet[name] {
			srv.DisabledInProject = true
			srv.Status = MCPStatusDisabled
		} else {
			srv.Status = MCPStatusPending
		}
		out = append(out, srv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, hasClaudeJSON, errors.Join(warnings...)
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s 是目录而非配置文件", filepath.Base(path))
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%s 超过 %d MiB 大小限制", filepath.Base(path), maxBytes>>20)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%s 超过 %d MiB 大小限制", filepath.Base(path), maxBytes>>20)
	}
	return raw, nil
}

func cleanPathForCompare(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != "" {
		p = resolved
	}
	return filepath.Clean(p)
}

func normalizeMCPTransport(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "http", "streamable_http", "streamable-http", "streamablehttp":
		return "http"
	case "sse":
		return "sse"
	case "stdio":
		return "stdio"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizeClaudeMCPStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "connected", "ready", "ok":
		return MCPStatusConnected
	case "needs-auth", "needs_auth", "auth_required", "unauthorized":
		return MCPStatusNeedsAuth
	case "auth-failed", "auth_failed":
		return MCPStatusAuthFailed
	case "forbidden":
		return MCPStatusForbidden
	case "disabled":
		return MCPStatusDisabled
	case "pending", "connecting", "starting":
		return MCPStatusPending
	case "failed", "error":
		return MCPStatusFailed
	case "needs-reload":
		return MCPStatusNeedsReload
	case "authorized-pending-reload":
		return MCPStatusAuthorizedPendingReload
	case "configured-unknown":
		return MCPStatusConfiguredUnknown
	default:
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			return MCPStatusPending
		}
		return s
	}
}

func parseClaudeToolNames(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var names []string
	if json.Unmarshal(raw, &names) == nil {
		out := make([]string, 0, len(names))
		for _, n := range names {
			if n = strings.TrimSpace(n); n != "" {
				out = append(out, n)
			}
		}
		return out
	}
	var objs []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &objs) == nil {
		out := make([]string, 0, len(objs))
		for _, o := range objs {
			if n := strings.TrimSpace(o.Name); n != "" {
				out = append(out, n)
			}
		}
		return out
	}
	return nil
}

// parseClaudeMCPServerListStrict parses Claude's `system.init.mcp_servers` or
// `mcp_status` control response payloads using strict allowlist decoding (never
// retains secrets), distinguishing absent/null (`present=false, err=nil`),
// explicit empty array (`present=true, len=0, err=nil`), and malformed payloads
// (`present=true, err!=nil`).
func parseClaudeMCPServerListStrict(raw json.RawMessage, source, projectRoot string) ([]MCPServerStatus, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, false, nil
	}

	type rawClaudeMCPItem struct {
		Name       string          `json:"name"`
		Status     string          `json:"status"`
		Transport  string          `json:"transport"`
		Type       string          `json:"type"`
		Scope      string          `json:"scope"`
		Source     string          `json:"source"`
		ConfigPath string          `json:"configPath"`
		Error      string          `json:"error"`
		ErrorMsg   string          `json:"errorMessage"`
		Tools      json.RawMessage `json:"tools"`
		Config     *struct {
			Type    string                     `json:"type"`
			URL     string                     `json:"url"`
			Command string                     `json:"command"`
			Headers map[string]json.RawMessage `json:"headers"`
		} `json:"config"`
	}

	var items []rawClaudeMCPItem
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, true, err
		}
	case '{':
		var wrap struct {
			MCPServers      json.RawMessage `json:"mcpServers"`
			MCPServersSnake json.RawMessage `json:"mcp_servers"`
			Servers         json.RawMessage `json:"servers"`
		}
		if err := json.Unmarshal(trimmed, &wrap); err != nil {
			return nil, true, err
		}
		var listRaw json.RawMessage
		switch {
		case len(bytes.TrimSpace(wrap.MCPServers)) > 0 && string(bytes.TrimSpace(wrap.MCPServers)) != "null":
			listRaw = bytes.TrimSpace(wrap.MCPServers)
		case len(bytes.TrimSpace(wrap.MCPServersSnake)) > 0 && string(bytes.TrimSpace(wrap.MCPServersSnake)) != "null":
			listRaw = bytes.TrimSpace(wrap.MCPServersSnake)
		case len(bytes.TrimSpace(wrap.Servers)) > 0 && string(bytes.TrimSpace(wrap.Servers)) != "null":
			listRaw = bytes.TrimSpace(wrap.Servers)
		default:
			return nil, false, nil
		}
		if err := json.Unmarshal(listRaw, &items); err != nil {
			return nil, true, err
		}
	default:
		return nil, true, errors.New("mcp_servers 字段格式无效")
	}

	if len(items) == 0 {
		return []MCPServerStatus{}, true, nil
	}

	out := make([]MCPServerStatus, 0, len(items))
	for _, it := range items {
		name := strings.TrimSpace(it.Name)
		if name == "" {
			continue
		}
		transport := normalizeMCPTransport(it.Transport)
		if transport == "" {
			transport = normalizeMCPTransport(it.Type)
		}
		hasStaticHeaders := false
		if it.Config != nil {
			if transport == "" {
				transport = normalizeMCPTransport(it.Config.Type)
			}
			if transport == "" {
				if strings.TrimSpace(it.Config.URL) != "" {
					transport = "http"
				} else if strings.TrimSpace(it.Config.Command) != "" {
					transport = "stdio"
				}
			}
			hasStaticHeaders = len(it.Config.Headers) > 0
		}

		scope := strings.ToLower(strings.TrimSpace(it.Scope))
		itemSource := strings.TrimSpace(it.Source)
		if itemSource == "" {
			itemSource = source
		}
		status := normalizeClaudeMCPStatus(it.Status)
		errDetail := strings.TrimSpace(it.Error)
		if errDetail == "" {
			errDetail = strings.TrimSpace(it.ErrorMsg)
		}
		errDetail = sanitizeMCPOutput(errDetail)

		authMode := ""
		if transport == "stdio" {
			authMode = MCPAuthNone
		} else if hasStaticHeaders {
			authMode = MCPAuthHeader
		}

		srv := MCPServerStatus{
			Name:        name,
			Transport:   transport,
			Scope:       scope,
			Source:      itemSource,
			ConfigPath:  strings.TrimSpace(it.ConfigPath),
			ProjectRoot: projectRoot,
			Status:      status,
			ErrorDetail: errDetail,
			Tools:       parseClaudeToolNames(it.Tools),
			AuthMode:    authMode,
		}

		if strings.EqualFold(name, "gode") {
			if scope == "user" || scope == "project" || scope == "local" {
				if it.Config != nil && strings.TrimSpace(it.Config.Command) == "" && mcpconfig.IsGodeOwnGatewayURL(it.Config.URL) {
					continue
				}
				srv.ReservedConflict = true
				srv.Status = MCPStatusReservedConflict
				srv.ErrorKind = MCPErrorReservedConflict
				if srv.ErrorDetail == "" {
					srv.ErrorDetail = "外部 Claude 配置中存在同名 gode 服务，已隔离且不覆盖内置 Gode MCP 网关"
				}
			} else {
				srv.Builtin = true
				srv.Scope = "builtin"
				srv.AuthMode = MCPAuthInternal
			}
		} else {
			if status == MCPStatusDisabled {
				srv.DisabledInProject = true
			}
			if status == MCPStatusNeedsAuth && srv.AuthMode == "" {
				srv.AuthMode = MCPAuthOAuth
				srv.ErrorKind = MCPErrorOAuthExpired
			}
			if errDetail != "" {
				if hint, ok := ParseClaudeMCPAuthHint("mcp__"+name+"__probe", errDetail); ok {
					srv.ErrorKind = hint.ErrorKind
					if len(hint.MissingScopes) > 0 {
						srv.MissingScopes = hint.MissingScopes
					}
					switch hint.ErrorKind {
					case MCPErrorForbidden403:
						srv.Status = MCPStatusForbidden
					case MCPErrorStaticHeader401:
						srv.AuthMode = MCPAuthHeader
						if srv.Status == MCPStatusNeedsAuth || srv.Status == MCPStatusFailed {
							srv.Status = MCPStatusAuthFailed
						}
					}
				}
			}
		}
		out = append(out, srv)
	}
	return out, true, nil
}

// parseClaudeMCPServerList parses Claude's `system.init.mcp_servers` or `mcp_status`
// control response payloads using strict allowlist decoding (never retains secrets).
func parseClaudeMCPServerList(raw json.RawMessage, source, projectRoot string) []MCPServerStatus {
	servers, _, err := parseClaudeMCPServerListStrict(raw, source, projectRoot)
	if err != nil {
		return nil
	}
	return servers
}

func parseClaudeInitMCPServers(raw json.RawMessage) []MCPServerStatus {
	return parseClaudeMCPServerList(raw, "claude_init", "")
}

func mcpNodeKey(backendID string, srv MCPServerStatus, fallbackProjectRoot string) string {
	proj := strings.TrimSpace(srv.ProjectRoot)
	if proj == "" {
		proj = strings.TrimSpace(fallbackProjectRoot)
	}
	proj = cleanPathForCompare(proj)
	scope := strings.ToLower(strings.TrimSpace(srv.Scope))
	if scope == "" {
		if srv.Builtin {
			scope = "builtin"
		} else {
			scope = "runtime"
		}
	}
	cfgPath := strings.TrimSpace(srv.ConfigPath)
	if cfgPath != "" {
		cfgPath = cleanPathForCompare(cfgPath)
	}
	return fmt.Sprintf("%s|%s|%s|%s|%s", strings.TrimSpace(backendID), cfgPath, scope, proj, strings.TrimSpace(srv.Name))
}

func builtinGodeServerStatus(status string) MCPServerStatus {
	if status == "" {
		status = MCPStatusPending
	}
	return MCPServerStatus{
		Name:      "gode",
		Transport: "http",
		Scope:     "builtin",
		Source:    "builtin",
		Status:    status,
		AuthMode:  MCPAuthInternal,
		Builtin:   true,
	}
}

func acpBuiltinGodeServerStatus(activeProc, attached bool, transport string) MCPServerStatus {
	if !activeProc {
		return builtinGodeServerStatus(MCPStatusPending)
	}
	if attached && strings.TrimSpace(transport) != "" {
		b := builtinGodeServerStatus(MCPStatusConnected)
		b.Transport = normalizeMCPTransport(transport)
		return b
	}
	b := builtinGodeServerStatus(MCPStatusFailed)
	b.Transport = ""
	b.ErrorDetail = "内置 Gode MCP 未挂载（当前 ACP 会话回退为空 MCP 列表）"
	return b
}
